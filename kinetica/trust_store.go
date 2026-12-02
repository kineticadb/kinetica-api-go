package kinetica

// A trust store for HTTPS connections: the file and password the options'
// SetTrustStoreFilePath and SetTrustStorePassword give.
//
// A server is trusted whose own certificate is in the store, or, failing
// that, whose chain leads to a certificate in it, without checking the
// server's name.
//
// The store may be a JKS file or a PKCS#12 one. Of either, every entry is
// read: each trusted certificate entry, and the first certificate of each
// key entry, the key's own (see jksCertificates and pkcs12Certificates). A
// PEM file of certificates is taken too.

import (
	"bytes"
	"crypto/sha1"
	"crypto/x509"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"syscall"
	"unicode/utf16"

	"go.uber.org/zap"
	"software.sslmate.com/src/go-pkcs12"
)

// trustStore holds the certificates of a trust store.
type trustStore struct {
	// path is the file the store was read from.
	path string
	// certificates holds each certificate it trusts, as DER.
	certificates [][]byte
	// roots holds the certificates that parse, as the roots of a chain.
	roots *x509.CertPool
}

// newTrustStore returns a store of the given DER certificates.
func newTrustStore(path string, certificates [][]byte) *trustStore {
	roots := x509.NewCertPool()
	for _, der := range certificates {
		if certificate, err := x509.ParseCertificate(der); err == nil {
			roots.AddCert(certificate)
		}
	}
	return &trustStore{path: path, certificates: certificates, roots: roots}
}

// trustStoreFromOptions returns the trust store the options name, if they
// name one: it is used when both its file and its password are given and
// server certificates are checked. A store that cannot be read fails with
// KindConfig and the message of loadTrustStore's error. Either way the
// choice is logged at debug.
func trustStoreFromOptions(options *KineticaOptions, logger *zap.Logger) (*trustStore, error) {
	if options.ByPassSslCertCheck {
		logger.Debug("Bypassing SSL certificate check for HTTPS connections")
		return nil, nil
	}
	path := options.trustStoreFilePath
	shown := path
	if shown == "" {
		shown = "null"
	}
	logger.Sugar().Debugf("Using %s trust store for HTTPS connections: ", shown)
	if path == "" || options.trustStorePassword == "" {
		return nil, nil
	}
	store, err := loadTrustStore(path, options.trustStorePassword)
	if err != nil {
		logger.Sugar().Errorf("Error: %s", err.Error())
		return nil, NewError(KindConfig, err.Error())
	}
	return store, nil
}

// loadTrustStore reads the trust store at path, opened with password: a JKS
// store, a PEM file, or else a PKCS#12 store.
func loadTrustStore(path, password string) (*trustStore, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("%s (%s)", path, osErrorReason(err))
	}
	var certificates [][]byte
	switch {
	case bytes.HasPrefix(data, jksMagic):
		certificates, err = jksCertificates(data, password)
	case isPEM(data):
		certificates, err = pemCertificates(data, path)
	default:
		certificates, err = pkcs12Certificates(data, password)
	}
	if err != nil {
		return nil, err
	}
	return newTrustStore(path, certificates), nil
}

// osErrorReason returns the reason for a failed file read, such as "No such
// file or directory": an operating system error's message with its first
// letter capitalized, or any other error's message as it is.
func osErrorReason(err error) string {
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		err = pathErr.Err
	}
	reason := err.Error()
	var errno syscall.Errno
	if errors.As(err, &errno) && reason != "" {
		reason = string(bytes.ToUpper([]byte(reason[:1]))) + reason[1:]
	}
	return reason
}

// isPEM reports whether the data is PEM text.
func isPEM(data []byte) bool {
	return bytes.HasPrefix(bytes.TrimLeft(data, " \t\r\n\f\v"), []byte("-----BEGIN"))
}

// pemCertificates returns each CERTIFICATE section of PEM data.
func pemCertificates(data []byte, path string) ([][]byte, error) {
	var certificates [][]byte
	rest := data
	for {
		at := bytes.Index(rest, []byte("-----BEGIN"))
		if at < 0 {
			return certificates, nil
		}
		block, remaining := pem.Decode(rest[at:])
		if block == nil {
			return nil, fmt.Errorf("Invalid PEM certificate in %s: %s", path, "malformed PEM section")
		}
		if block.Type == "CERTIFICATE" {
			certificates = append(certificates, block.Bytes)
		}
		rest = remaining
	}
}

// errStorePassword is the failure of a PKCS#12 store whose password is
// not the one given.
var errStorePassword = errors.New("keystore password was incorrect")

// pkcs12Certificates returns the certificates a PKCS#12 store trusts: the
// certificate of each of its entries, whatever the store holds beside them.
//
//   - Each certificate marked as trusted.
//   - The certificate of each key entry: the key's own, not the certificates
//     of its chain, which sign it and are written beside it.
//
// A certificate that is neither, such as those of a store of certificates
// that are not marked as trusted, is not trusted, and a store of nothing
// else gives none.
//
// A store of trusted certificates alone is read by go-pkcs12, which also
// checks the store's integrity with the password; a store of any other shape
// is read entry by entry (see pkcs12EntryCertificates).
func pkcs12Certificates(data []byte, password string) ([][]byte, error) {
	trusted, err := pkcs12.DecodeTrustStore(data, password)
	if err == nil {
		certificates := make([][]byte, len(trusted))
		for i, certificate := range trusted {
			certificates[i] = certificate.Raw
		}
		return certificates, nil
	}
	if errors.Is(err, pkcs12.ErrIncorrectPassword) {
		return nil, errStorePassword
	}

	bags, err := readPKCS12Bags(data, password)
	switch {
	case errors.Is(err, errPKCS12Decryption):
		return nil, errStorePassword
	case err != nil:
		return nil, err
	}
	return pkcs12EntryCertificates(bags), nil
}

// jksMagic is the start of a JKS file.
var jksMagic = []byte{0xFE, 0xED, 0xFE, 0xED}

// jksCertificates returns the certificates a JKS store trusts: each trusted
// certificate entry, and the first certificate of each key entry. The
// store's integrity is checked with the password.
func jksCertificates(data []byte, password string) ([][]byte, error) {
	invalid := errors.New("Invalid keystore format")
	r := &jksReader{data: data, at: 4}
	version, ok := r.u32()
	if !ok || (version != 1 && version != 2) {
		return nil, invalid
	}
	count, ok := r.u32()
	if !ok {
		return nil, invalid
	}
	var certificates [][]byte
	for i := uint32(0); i < count; i++ {
		tag, ok := r.u32()
		if !ok {
			return nil, invalid
		}
		if _, ok := r.utf(); !ok { // alias
			return nil, invalid
		}
		if _, ok := r.take(8); !ok { // date
			return nil, invalid
		}
		switch tag {
		case 1:
			// A private key, then its certificate chain
			keyLength, ok := r.u32()
			if !ok {
				return nil, invalid
			}
			if _, ok := r.take(int(keyLength)); !ok {
				return nil, invalid
			}
			chainLength, ok := r.u32()
			if !ok {
				return nil, invalid
			}
			for j := uint32(0); j < chainLength; j++ {
				certificate, ok := r.certificate(version)
				if !ok {
					return nil, invalid
				}
				if j == 0 {
					certificates = append(certificates, certificate)
				}
			}
		case 2:
			// A trusted certificate
			certificate, ok := r.certificate(version)
			if !ok {
				return nil, invalid
			}
			certificates = append(certificates, certificate)
		default:
			return nil, errors.New("Unrecognized keystore entry: " + strconv.FormatUint(uint64(tag), 10))
		}
	}

	// SHA-1 over the password as UTF-16 code units, "Mighty Aphrodite" and
	// the store itself
	digestAt := r.at
	stored, ok := r.take(20)
	if !ok {
		return nil, invalid
	}
	digest := sha1.New()
	for _, unit := range utf16.Encode([]rune(password)) {
		digest.Write([]byte{byte(unit >> 8), byte(unit)})
	}
	digest.Write([]byte("Mighty Aphrodite"))
	digest.Write(data[:digestAt])
	if !bytes.Equal(digest.Sum(nil), stored) {
		return nil, errors.New("Keystore was tampered with, or password was incorrect")
	}
	return certificates, nil
}

// jksReader reads a JKS file's big-endian fields.
type jksReader struct {
	data []byte
	at   int
}

func (r *jksReader) take(length int) ([]byte, bool) {
	if length < 0 || r.at+length > len(r.data) || r.at+length < r.at {
		return nil, false
	}
	b := r.data[r.at : r.at+length]
	r.at += length
	return b, true
}

func (r *jksReader) u32() (uint32, bool) {
	b, ok := r.take(4)
	if !ok {
		return 0, false
	}
	return binary.BigEndian.Uint32(b), true
}

// utf reads a string as JKS stores it, in modified UTF-8: its length
// in two bytes, then its bytes.
func (r *jksReader) utf() ([]byte, bool) {
	b, ok := r.take(2)
	if !ok {
		return nil, false
	}
	return r.take(int(binary.BigEndian.Uint16(b)))
}

// certificate reads a certificate: in version 2 its type, then its length
// and encoding.
func (r *jksReader) certificate(version uint32) ([]byte, bool) {
	if version == 2 {
		if _, ok := r.utf(); !ok {
			return nil, false
		}
	}
	length, ok := r.u32()
	if !ok {
		return nil, false
	}
	b, ok := r.take(int(length))
	if !ok {
		return nil, false
	}
	return append([]byte(nil), b...), true
}

// trustStoreVerifyError is a server certificate the trust store does not
// trust, so that the transport reports it as a TLS failure.
type trustStoreVerifyError struct {
	err error
}

// Error returns the reason the certificate is not trusted.
func (e *trustStoreVerifyError) Error() string { return e.err.Error() }

// Unwrap returns the reason the certificate is not trusted.
func (e *trustStoreVerifyError) Unwrap() error { return e.err }

// errNoTrustAnchors is the failure for a trust store with no certificates.
var errNoTrustAnchors = errors.New("the trustAnchors parameter must be non-empty")

// verify checks a server's certificate chain against the store: a server
// whose own certificate is in the store, or whose chain leads to a
// certificate in it, is trusted. The server's name is not checked.
func (s *trustStore) verify(chain []*x509.Certificate, logger *zap.Logger) error {
	if len(s.certificates) == 0 {
		logger.Sugar().Errorf("User supplied truststore %s contains no certificates", s.path)
	}
	if len(chain) == 0 {
		return &trustStoreVerifyError{errors.New("the server presented no certificate")}
	}
	leaf := chain[0]
	// The server's own certificate, in the store
	for _, certificate := range s.certificates {
		if bytes.Equal(certificate, leaf.Raw) {
			return nil
		}
	}
	// Else its chain, leading to one, whatever the server's name
	if len(s.certificates) == 0 {
		return &trustStoreVerifyError{errNoTrustAnchors}
	}
	intermediates := x509.NewCertPool()
	for _, certificate := range chain[1:] {
		intermediates.AddCert(certificate)
	}
	_, err := leaf.Verify(x509.VerifyOptions{
		Roots:         s.roots,
		Intermediates: intermediates,
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	})
	if err != nil {
		return &trustStoreVerifyError{err}
	}
	return nil
}
