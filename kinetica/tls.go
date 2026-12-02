package kinetica

// TLS for HTTPS connections: the system's roots by default, a trust store
// in their place when one is given, or no verification at all when the
// check is bypassed.

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"time"

	"go.uber.org/zap"
)

// tlsSettings says how the server of an HTTPS connection is verified. It is
// fixed when the transport is built, so requests never change it.
type tlsSettings struct {
	// bypass accepts any server certificate.
	bypass bool
	// store, if any, replaces the system's roots, and the server's name is
	// not checked.
	store *trustStore
	// handshakeTimeout bounds the handshake; 0 is no limit.
	handshakeTimeout time.Duration
	logger           *zap.Logger
}

// newTLSSettings returns the TLS settings of a transport. A bypass is logged
// once per connection, at debug (see trustStoreFromOptions).
func newTLSSettings(config transportConfig, logger *zap.Logger) tlsSettings {
	if config.bypassSSLCertCheck {
		return tlsSettings{bypass: true, logger: logger}
	}
	return tlsSettings{store: config.trustStore, logger: logger}
}

// clientConfig returns the TLS configuration of a connection to host.
//
// Without a trust store, the server's chain is verified against the
// system's roots before its name is checked, so that a certificate from no
// trusted issuer is reported as such rather than as one for another name.
func (s tlsSettings) clientConfig(host string) *tls.Config {
	config := &tls.Config{ServerName: host, InsecureSkipVerify: true}
	switch {
	case s.bypass:
	case s.store != nil:
		config.VerifyConnection = func(state tls.ConnectionState) error {
			return s.store.verify(state.PeerCertificates, s.logger)
		}
	default:
		config.VerifyConnection = func(state tls.ConnectionState) error {
			return verifyWithSystemRoots(state.PeerCertificates, host)
		}
	}
	return config
}

// verifyWithSystemRoots verifies a server's chain against the system's
// roots, then its name.
func verifyWithSystemRoots(chain []*x509.Certificate, host string) error {
	if len(chain) == 0 {
		return &tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}
	}
	intermediates := x509.NewCertPool()
	for _, certificate := range chain[1:] {
		intermediates.AddCert(certificate)
	}
	if _, err := chain[0].Verify(x509.VerifyOptions{Intermediates: intermediates}); err != nil {
		return &tls.CertificateVerificationError{UnverifiedCertificates: chain, Err: err}
	}
	if err := chain[0].VerifyHostname(host); err != nil {
		return &tls.CertificateVerificationError{UnverifiedCertificates: chain, Err: err}
	}
	return nil
}

// dialTLS connects to address and completes the TLS handshake with its
// server, verified as the settings say, within the handshake timeout, or the
// dial timeout ctx carries (see withDialTimeout).
func (s tlsSettings) dialTLS(ctx context.Context, dialer *connector, network, address string) (net.Conn, error) {
	handshakeTimeout := dialTimeoutFor(ctx, s.handshakeTimeout)
	raw, err := dialer.dialContext(ctx, network, address)
	if err != nil {
		return nil, err
	}
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		raw.Close()
		return nil, err
	}
	conn := tls.Client(raw, s.clientConfig(host))
	if handshakeTimeout > 0 {
		raw.SetDeadline(time.Now().Add(handshakeTimeout))
	}
	if err := conn.HandshakeContext(ctx); err != nil {
		raw.Close()
		// A handshake that times out is a timeout, which is retried; one that
		// is abandoned is the caller's
		var netErr net.Error
		if ctx.Err() != nil || errors.As(err, &netErr) && netErr.Timeout() {
			return nil, err
		}
		return nil, &tlsHandshakeError{err: err}
	}
	raw.SetDeadline(time.Time{})
	return conn, nil
}

// tlsHandshakeError is a TLS handshake that failed other than by timing
// out. A certificate, trust or protocol failure is an SSL error, neither
// retried nor failed over; a server that closed or reset the connection during
// the handshake is a connection that could not be made, re-sent and then
// failed over (see isHandshakeCutOff). A server that hangs up is reported as
// having terminated the handshake.
type tlsHandshakeError struct {
	err error
}

// Error returns "Remote host terminated the handshake" for a server that
// hung up, and the failure itself otherwise.
func (e *tlsHandshakeError) Error() string {
	if errors.Is(e.err, io.EOF) || errors.Is(e.err, io.ErrUnexpectedEOF) {
		return "Remote host terminated the handshake"
	}
	return e.err.Error()
}

// Unwrap returns the failure.
func (e *tlsHandshakeError) Unwrap() error { return e.err }
