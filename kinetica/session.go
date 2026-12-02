package kinetica

// A connection's session for SQL #name temp tables, and its drop when the
// connection is closed or collected, or a session the caller names to share,
// which is the caller's to drop.

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"reflect"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
)

// headerSession is the header every request carries this connection's
// session ID in. It is a protected header.
const headerSession = "X-Kinetica-Session"

// responseInfoSessionIDUsed is the key of the response info entry the server
// sets to "true" once this connection's session owns objects (SQL #name temp
// tables) that must be dropped.
const responseInfoSessionIDUsed = "session_id_used"

// sessionDropTimeout bounds the drop sent when a connection is collected
// without being closed.
const sessionDropTimeout = 10 * time.Second

// session is a connection's session for SQL #name temp tables. Every request
// carries its ID, so the temp tables a connection creates are its own. Once
// a response reports a session of the connection's own used, Close drops it;
// a connection that is collected without being closed has it dropped then,
// on a best-effort basis. A session the caller gave
// (KineticaOptions.SetSessionID) is never dropped here: it is the caller's to
// drop.
//
// It never refers to its Kinetica, so that it can carry the finalizer that
// drops the session at collection: it becomes unreachable when its Kinetica
// does, whatever that is part of, and its finalizer resurrects nothing but
// itself.
type session struct {
	id string
	// owned reports whether the session is the connection's own, rather than
	// the caller's.
	owned bool
	// config and logger build the collection-time drop's own HTTP client,
	// with the connection's trust settings.
	config transportConfig
	logger *zap.Logger
	// drop is the request the collection-time drop sends, taken when the
	// server first reports the session used; nil until then. Whichever of
	// Close and the finalizer takes it first sends a drop.
	drop atomic.Pointer[sessionDrop]
}

// sessionDrop is a snapshot of what dropping a session at collection needs:
// the /drop/session URL of the cluster in use when the session was first
// reported used, the headers requests carried then, and the encoded request.
type sessionDrop struct {
	url     string
	headers requestHeaders
	body    []byte
}

// newSession returns the session named by id, the caller's; or, given an
// empty id, a new session of the connection's own, with a random ID. Its
// finalizer drops a session of the connection's own if it was used and is
// collected without having been closed.
func newSession(id string, config transportConfig, logger *zap.Logger) *session {
	s := &session{id: id, config: config, logger: logger}
	if id == "" {
		s.id, s.owned = uuid.NewString(), true
	}
	runtime.SetFinalizer(s, (*session).dropAtCollection)
	return s
}

// isArmed reports whether the session has been reported used and not yet
// dropped.
func (s *session) isArmed() bool {
	return s.drop.Load() != nil
}

// disarm takes the drop, reporting whether there was one to take.
func (s *session) disarm() bool {
	return s.drop.Swap(nil) != nil
}

// dropAtCollection sends the drop, if the session was used and Close has not
// dropped it: one best-effort POST with a short timeout and no failover,
// through a client of its own. It runs as the session's finalizer, so the
// request is sent from a goroutine of its own rather than holding up other
// finalizers.
func (s *session) dropAtCollection() {
	drop := s.drop.Swap(nil)
	if drop == nil {
		return
	}
	go s.sendDrop(drop)
}

// sendDrop sends a collection-time drop.
func (s *session) sendDrop(drop *sessionDrop) {
	trust := tlsSettings{bypass: s.config.bypassSSLCertCheck, store: s.config.trustStore, logger: s.logger}
	client := buildHTTPClient(s.config, sessionDropTimeout, trust, s.logger)
	defer client.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(context.Background(), sessionDropTimeout)
	defer cancel()
	err := func() error {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, drop.url, bytes.NewReader(drop.body))
		if err != nil {
			return err
		}
		setRequestHeaders(req, drop.headers)
		req.Header[headerContentType] = []string{contentTypeAvro}
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		_, err = io.Copy(io.Discard, resp.Body)
		return err
	}()
	if err != nil {
		// Best effort: the server reclaims the session on its own
		s.logger.Sugar().Debugf("Unable to drop session <%s> at collection: %v", s.id, err)
	}
}

// noteSessionUsed arms the session's drop if response, a decoded response,
// reports the session used. Once armed it stays so until the drop is sent:
// a needless drop costs one request, a missed one strands tables until the
// server reclaims them. A connection used after Close can be armed again,
// for the drop at collection. A session the caller gave is never armed, as
// it is the caller's to drop.
//
// The drop names the session by its X-Kinetica-Session header, which the
// snapshot of the headers carries.
func (kinetica *Kinetica) noteSessionUsed(response any) {
	s := kinetica.session
	if s == nil || !s.owned || s.isArmed() || responseInfo(response)[responseInfoSessionIDUsed] != "true" {
		return
	}
	current := kinetica.getURL()
	if current == nil {
		return
	}
	body, err := oneBlockAvroAPI.Marshal(dropSessionEndpoint.requestSchema(),
		&DropSessionRequest{Options: map[string]string{}})
	if err != nil {
		kinetica.log().Sugar().Warnf("Unable to prepare the drop of session <%s>: %v", s.id, err)
		return
	}
	s.drop.CompareAndSwap(nil, &sessionDrop{url: trimmedURL(current) + dropSessionEndpoint.path,
		headers: kinetica.headers.requestHeaders(), body: body})
}

// dropSession drops the connection's own session if a response reported it
// used, through the HA ring as any request, logging a failure. Close sends
// it. A session the caller gave is never armed, so it is not dropped here.
func (kinetica *Kinetica) dropSession(ctx context.Context) {
	s := kinetica.session
	if s == nil || !s.disarm() {
		return
	}
	if _, err := kinetica.DropSession(ctx, &DropSessionRequest{Options: map[string]string{}}); err != nil {
		kinetica.log().Sugar().Warnf("Unable to drop session <%s>: %s", s.id, ErrorMessage(err))
	}
}

// infoFieldIndexes caches, by struct type, the index of the field a response
// carries its info map in, or -1.
var infoFieldIndexes sync.Map

// responseInfo returns the info map of a decoded response: the
// map[string]string field of a response struct that Avro calls "info", or
// the "info" entry of a response decoded into a map; nil if there is none.
func responseInfo(response any) map[string]string {
	v := reflect.ValueOf(response)
	for v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface {
		if v.IsNil() {
			return nil
		}
		v = v.Elem()
	}
	switch v.Kind() {
	case reflect.Struct:
		index, ok := infoFieldIndexes.Load(v.Type())
		if !ok {
			index = infoFieldIndex(v.Type())
			infoFieldIndexes.Store(v.Type(), index)
		}
		if index.(int) < 0 {
			return nil
		}
		info, _ := v.Field(index.(int)).Interface().(map[string]string)
		return info
	case reflect.Map:
		if v.Type().Key().Kind() != reflect.String {
			return nil
		}
		entry := v.MapIndex(reflect.ValueOf("info").Convert(v.Type().Key()))
		if !entry.IsValid() {
			return nil
		}
		switch info := entry.Interface().(type) {
		case map[string]string:
			return info
		case map[string]any:
			converted := make(map[string]string, len(info))
			for key, value := range info {
				if text, ok := value.(string); ok {
					converted[key] = text
				}
			}
			return converted
		}
	}
	return nil
}

// infoFieldIndex returns the index of the exported map[string]string field
// of a struct type that Avro reads "info" into, or -1.
func infoFieldIndex(t reflect.Type) int {
	stringMap := reflect.TypeOf(map[string]string(nil))
	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		if field.IsExported() && field.Type == stringMap && field.Tag.Get("avro") == "info" {
			return i
		}
	}
	return -1
}
