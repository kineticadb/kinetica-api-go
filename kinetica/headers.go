package kinetica

import (
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
)

// HASynchronicityMode is the high availability synchronicity override sent
// with each request. Anything but HASyncModeDefault is sent as the
// X-Kinetica-Group header.
type HASynchronicityMode int

const (
	// HASyncModeDefault: no override; the HA process decides which endpoints
	// are synchronous.
	HASyncModeDefault HASynchronicityMode = iota
	// HASyncModeNone: do not replicate the endpoint calls.
	HASyncModeNone
	// HASyncModeSynchronous: execute the query locally, then send it to each
	// cluster in turn.
	HASyncModeSynchronous
	// HASyncModeSynchronousParallel: send the query to each cluster and
	// execute it locally, at once.
	HASyncModeSynchronousParallel
	// HASyncModeAsynchronous: execute the query locally, then queue it for
	// each cluster.
	HASyncModeAsynchronous
	// HASyncModeAsynchronousParallel: queue the query for each cluster and
	// execute it locally, at once.
	HASyncModeAsynchronousParallel
)

var haSyncModes = [...]HASynchronicityMode{
	HASyncModeDefault, HASyncModeNone, HASyncModeSynchronous,
	HASyncModeSynchronousParallel, HASyncModeAsynchronous, HASyncModeAsynchronousParallel,
}

// Mode returns the mode as the server names it, such as "REPL_SYNC".
func (m HASynchronicityMode) Mode() string {
	switch m {
	case HASyncModeNone:
		return "REPL_NONE"
	case HASyncModeSynchronous:
		return "REPL_SYNC"
	case HASyncModeSynchronousParallel:
		return "REPL_SYNC_PARALLEL"
	case HASyncModeAsynchronous:
		return "REPL_ASYNC"
	case HASyncModeAsynchronousParallel:
		return "REPL_ASYNC_PARALLEL"
	}
	return "default"
}

// String returns the mode's constant name, such as "SYNCHRONOUS".
func (m HASynchronicityMode) String() string {
	switch m {
	case HASyncModeNone:
		return "NONE"
	case HASyncModeSynchronous:
		return "SYNCHRONOUS"
	case HASyncModeSynchronousParallel:
		return "SYNCHRONOUS_PARALLEL"
	case HASyncModeAsynchronous:
		return "ASYNCHRONOUS"
	case HASyncModeAsynchronousParallel:
		return "ASYNCHRONOUS_PARALLEL"
	}
	return "DEFAULT"
}

// HASynchronicityModeFromValue returns the mode named by value, in any case,
// as a mode, as a constant name, or as a mode without its REPL_ prefix. The
// second result is false for an unknown value.
func HASynchronicityModeFromValue(value string) (HASynchronicityMode, bool) {
	upper := strings.ToUpper(value)
	upperPlus := "REPL_" + upper
	for _, mode := range haSyncModes {
		if mode.Mode() == upper || mode.String() == upper || mode.Mode() == upperPlus {
			return mode, true
		}
	}
	return HASyncModeDefault, false
}

// HASynchronicityModeValues returns the modes as the server names them.
func HASynchronicityModeValues() []string {
	values := make([]string, len(haSyncModes))
	for i, mode := range haSyncModes {
		values[i] = mode.Mode()
	}
	return values
}

// haSyncModeFromHeader returns the mode an X-Kinetica-Group header in the
// options names, read as HASynchronicityModeFromValue reads a mode: the value
// the header carries on the wire (REPL_SYNC) as well as the constant name
// (SYNCHRONOUS), in any case. A value neither reads is a configuration error
// naming the Go type and the value.
func haSyncModeFromHeader(value string) (HASynchronicityMode, error) {
	if mode, ok := HASynchronicityModeFromValue(value); ok {
		return mode, nil
	}
	return HASyncModeDefault, NewError(KindConfig, fmt.Sprintf("invalid kinetica.HASynchronicityMode %q", value))
}

// The headers the client sets itself, which a caller cannot set, change or
// remove; headerSession is among them.
const (
	headerHASyncMode    = "X-Kinetica-Group"
	headerAuthorization = "Authorization"
	headerContentType   = "Content-type"
	headerClient        = "X-Kinetica-Client"
)

var protectedHeaders = [...]string{headerHASyncMode, headerAuthorization, headerContentType, headerClient,
	headerSession}

// isProtectedHeader reports whether name is one of the protected headers,
// in any case: Go's HTTP stack treats header names without regard to case,
// so "x-kinetica-client" would replace the X-Kinetica-Client the client
// sends.
func isProtectedHeader(name string) bool {
	for _, protected := range protectedHeaders {
		if strings.EqualFold(name, protected) {
			return true
		}
	}
	return false
}

// headerValue returns the value of the header named name among headers, in
// any case.
func headerValue(headers map[string]string, name string) (string, bool) {
	if value, ok := headers[name]; ok {
		return value, true
	}
	for key, value := range headers {
		if strings.EqualFold(key, name) {
			return value, true
		}
	}
	return "", false
}

// UserAgentProgramName is the program name reported in the X-Kinetica-Client
// header sent with every request, naming this client to the server.
const UserAgentProgramName = "kinetica-api-go"

// sanitizeUserAgentToken replaces every character an HTTP User-Agent token
// cannot hold (RFC 7230 tchar) with an underscore.
func sanitizeUserAgentToken(value string) string {
	if value == "" {
		return "unknown"
	}
	var b strings.Builder
	for _, c := range value {
		if c < 0x80 && (c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
			strings.ContainsRune("!#$%&'*+.^_`|~-", c)) {
			b.WriteRune(c)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

// userAgentOSName is the operating system's name for the X-Kinetica-Client
// header, such as "Linux" for linux; a GOOS it does not list is returned as
// it is.
func userAgentOSName(goos string) string {
	switch goos {
	case "linux":
		return "Linux"
	case "darwin":
		return "Mac OS X"
	case "windows":
		return "Windows"
	case "freebsd":
		return "FreeBSD"
	}
	return goos
}

// userAgentOSArch is the architecture's name for the X-Kinetica-Client
// header: aarch64 for arm64, x86 for 386, and any other GOARCH as it is.
func userAgentOSArch(goarch string) string {
	switch goarch {
	case "arm64":
		return "aarch64"
	case "386":
		return "x86"
	}
	return goarch
}

// userAgentOSVersion is the kernel release, read from
// /proc/sys/kernel/osrelease, or "unknown".
func userAgentOSVersion() string {
	data, err := os.ReadFile("/proc/sys/kernel/osrelease")
	if err != nil {
		return "unknown"
	}
	if version := strings.TrimSpace(string(data)); version != "" {
		return version
	}
	return "unknown"
}

// buildClientHeader returns the X-Kinetica-Client header sent with every
// request, identifying the client to the server: the client program, this
// client, the Go runtime and the platform, the operating system and the
// architecture named as servers commonly see them (aarch64 for arm64, x86
// for 386):
//
//	MyApp/1.0 kinetica-api-go/7.2.3 (Go/1.23.4; Linux/6.8.0-146-generic; amd64)
//
// The client program's name and version, if given, come first.
func buildClientHeader(clientName, clientVersion string) string {
	var b strings.Builder
	if clientName != "" {
		b.WriteString(sanitizeUserAgentToken(clientName))
		if clientVersion != "" {
			b.WriteByte('/')
			b.WriteString(sanitizeUserAgentToken(clientVersion))
		}
		b.WriteByte(' ')
	}
	fmt.Fprintf(&b, "%s/%s (Go/%s; %s/%s; %s)", UserAgentProgramName, sanitizeUserAgentToken(APIVersion),
		strings.TrimPrefix(runtime.Version(), "go"), userAgentOSName(runtime.GOOS), userAgentOSVersion(),
		userAgentOSArch(runtime.GOARCH))
	return b.String()
}

// credentialsFromHTTPHeaders returns the credentials to use: those of a
// Basic Authorization header among the caller's headers, if there is one,
// else the options'. A Bearer header there is not used: the Authorization
// header sent is the one authorizationHeader builds. Credentials with no
// colon fail with Go's index wording.
func credentialsFromHTTPHeaders(headers map[string]string, username, password string) (string, string, error) {
	header, ok := headerValue(headers, headerAuthorization)
	if ok && strings.HasPrefix(header, "Basic") {
		splits := splitDroppingTrailingEmpty(header, " ")
		if len(splits) == 2 && splits[1] != "" {
			decoded, err := decodeMIMEBase64(splits[1])
			if err != nil {
				return "", "", NewError(KindConfig, err.Error())
			}
			userPassword := splitDroppingTrailingEmpty(strings.ToValidUTF8(string(decoded), "�"), ":")
			if len(userPassword) < 2 {
				return "", "", NewError(KindConfig, fmt.Sprintf("index out of range [1] with length %d", len(userPassword)))
			}
			return userPassword[0], userPassword[1], nil
		}
	}
	return username, password, nil
}

// authorizationHeader returns the Authorization header to send:
// "Bearer <token>" when an OAuth token is set, otherwise Basic with the
// credentials when the username or the password is set, and "" (no header
// at all) when neither is. The credentials are encoded as UTF-8.
func authorizationHeader(oauthToken, username, password string) string {
	if oauthToken != "" {
		return "Bearer " + oauthToken
	}
	if username != "" || password != "" {
		return "Basic " + base64.StdEncoding.EncodeToString([]byte(username+":"+password))
	}
	return ""
}

// decodeMIMEBase64 decodes MIME base64: characters outside the alphabet are
// skipped, decoding stops at padding, and a malformed ending is an error.
func decodeMIMEBase64(input string) ([]byte, error) {
	value := func(c byte) (uint32, bool) {
		switch {
		case c >= 'A' && c <= 'Z':
			return uint32(c - 'A'), true
		case c >= 'a' && c <= 'z':
			return uint32(c-'a') + 26, true
		case c >= '0' && c <= '9':
			return uint32(c-'0') + 52, true
		case c == '+':
			return 62, true
		case c == '/':
			return 63, true
		}
		return 0, false
	}
	wrongEnding := errors.New("Input byte array has wrong 4-byte ending unit")

	src := []byte(input)
	var out []byte
	bits, shiftTo, sp := uint32(0), 18, 0
	for sp < len(src) {
		c := src[sp]
		sp++
		if c == '=' {
			// Padding after a whole unit ends nothing
			if shiftTo == 18 {
				return nil, wrongEnding
			}
			// "xx=" must be followed by a second "="
			if shiftTo == 6 {
				if sp >= len(src) || src[sp] != '=' {
					return nil, wrongEnding
				}
				sp++
			}
			break
		}
		v, ok := value(c)
		if !ok {
			continue
		}
		bits |= v << shiftTo
		shiftTo -= 6
		if shiftTo < 0 {
			out = append(out, byte(bits>>16), byte(bits>>8), byte(bits))
			shiftTo = 18
			bits = 0
		}
	}
	switch shiftTo {
	case 6:
		out = append(out, byte(bits>>16))
	case 0:
		out = append(out, byte(bits>>16), byte(bits>>8))
	case 12:
		return nil, errors.New("Last unit does not have enough valid bits")
	}
	for sp < len(src) {
		sp++
		if _, ok := value(src[sp-1]); ok {
			return nil, fmt.Errorf("Input byte array has incorrect ending byte at %d", sp)
		}
	}
	return out, nil
}

// requestHeaders are the headers sent with a request besides its content
// type.
type requestHeaders struct {
	// user holds the caller's headers, the User-Agent among them.
	user [][2]string
	// session is sent as X-Kinetica-Session when it is not empty.
	session string
	// haSyncMode is sent as X-Kinetica-Group when it is not empty.
	haSyncMode string
	// authorization is sent as Authorization when it is not empty.
	authorization string
}

// headerState holds the headers every request carries: the caller's, the
// User-Agent among them, the session ID, the HA synchronicity override, and
// the authorization. It is shared with the fail-back poller, which pings with
// them.
type headerState struct {
	authorization string
	session       string
	mu            sync.RWMutex
	user          map[string]string
	haSyncMode    atomic.Int32
}

// newHeaderState returns the headers of a connection whose session ID is
// session.
func newHeaderState(authorization, session string, user map[string]string, mode HASynchronicityMode) *headerState {
	if user == nil {
		user = map[string]string{}
	}
	h := &headerState{authorization: authorization, session: session, user: user}
	h.haSyncMode.Store(int32(mode))
	return h
}

// requestHeaders returns the headers to send with a request now.
func (h *headerState) requestHeaders() requestHeaders {
	h.mu.RLock()
	names := make([]string, 0, len(h.user))
	for name := range h.user {
		names = append(names, name)
	}
	sort.Strings(names)
	user := make([][2]string, len(names))
	for i, name := range names {
		user[i] = [2]string{name, h.user[name]}
	}
	h.mu.RUnlock()

	headers := requestHeaders{user: user, session: h.session, authorization: h.authorization}
	if mode := h.getHASyncMode(); mode != HASyncModeDefault {
		headers.haSyncMode = mode.Mode()
	}
	return headers
}

func (h *headerState) getHASyncMode() HASynchronicityMode {
	return HASynchronicityMode(h.haSyncMode.Load())
}

func (h *headerState) setHASyncMode(mode HASynchronicityMode) {
	h.haSyncMode.Store(int32(mode))
}
