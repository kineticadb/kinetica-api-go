package kinetica

// The TCP connections the HTTP client makes.
//
// Each address of the host is tried in turn, each with the full connect
// timeout, rather than raced or given a share of one deadline. The socket
// has TCP_NODELAY set, and SO_KEEPALIVE as the options say (on by default).
// With keep-alive on, the idle time, interval and probe count given are set
// on the socket, and those not given are the operating system's. Any of the
// three that the platform does not support is skipped, with a debug log.

import (
	"context"
	"errors"
	"fmt"
	"net"
	"syscall"
	"time"

	"go.uber.org/zap"
)

// tcpSettings says how connections are made.
type tcpSettings struct {
	// connectTimeout limits waiting for each address to accept; 0 waits as
	// long as the operating system does.
	connectTimeout time.Duration
	// keepAlive is the options' TCPKeepAlive: whether SO_KEEPALIVE is set.
	keepAlive bool
	// keepIdle, keepInterval and keepCount are the options' TCPKeepIdle,
	// TCPKeepInterval and TCPKeepCount; one that is 0 leaves the system's.
	keepIdle     time.Duration
	keepInterval time.Duration
	keepCount    int
}

// connectTimeoutError is a connection that was not established in time,
// within the connect timeout or the operating system's: a connect timeout.
// Nothing of the request was written, so post re-sends it within its retry
// budget, as it does a request whose connection was refused or reset.
type connectTimeoutError struct {
	address string
	// cause is the operating system's timeout, or nil for the connect
	// timeout's.
	cause error
}

// Error returns the operating system's timeout, or the address that did not
// accept within the connect timeout.
func (e *connectTimeoutError) Error() string {
	if e.cause != nil {
		return e.cause.Error()
	}
	return "Connect to " + e.address + " timed out"
}

// Unwrap returns the operating system's timeout, if it was that.
func (e *connectTimeoutError) Unwrap() error { return e.cause }

// Timeout reports that the error is a timeout, as net.Error does.
func (e *connectTimeoutError) Timeout() bool { return true }

// Temporary reports that the error is not temporary, as net.Error does.
func (e *connectTimeoutError) Temporary() bool { return false }

// dialTimeoutKey is the context key of a dial timeout that replaces a
// client's own for the connections made for one request: see
// withDialTimeout.
type dialTimeoutKey struct{}

// withDialTimeout returns ctx carrying timeout (0 for none) as the limit of
// each address's connect, and of the TLS handshake, for the connections made
// for the request ctx is given to, in place of the client's connect and
// handshake timeouts. A ping is made so, bounded by its own timeout (see
// transport.get).
func withDialTimeout(ctx context.Context, timeout time.Duration) context.Context {
	return context.WithValue(ctx, dialTimeoutKey{}, timeout)
}

// dialTimeoutFor returns the dial timeout ctx carries, or fallback if none.
func dialTimeoutFor(ctx context.Context, fallback time.Duration) time.Duration {
	if timeout, ok := ctx.Value(dialTimeoutKey{}).(time.Duration); ok {
		return timeout
	}
	return fallback
}

// connector makes the TCP connections of one HTTP client.
type connector struct {
	settings tcpSettings
	logger   *zap.Logger
}

// dialContext connects to the first address of the host in address that
// accepts, trying each in turn, each within the connect timeout, or the dial
// timeout ctx carries (see withDialTimeout).
func (c *connector) dialContext(ctx context.Context, network, address string) (net.Conn, error) {
	connectTimeout := dialTimeoutFor(ctx, c.settings.connectTimeout)
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	addresses, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}

	var lastErr error
	for _, ip := range addresses {
		target := net.JoinHostPort(ip.String(), port)
		attemptCtx, cancel := ctx, context.CancelFunc(func() {})
		if connectTimeout > 0 {
			attemptCtx, cancel = context.WithTimeout(ctx, connectTimeout)
		}
		dialer := net.Dialer{KeepAlive: -1}
		conn, err := dialer.DialContext(attemptCtx, network, target)
		cancel()
		if err == nil {
			if err := c.configure(conn); err != nil {
				conn.Close()
				return nil, err
			}
			return conn, nil
		}
		if ctx.Err() != nil {
			return nil, err
		}
		var netErr net.Error
		switch {
		case errors.Is(err, syscall.ETIMEDOUT):
			err = &connectTimeoutError{address: target, cause: err}
		case connectTimeout > 0 && (errors.Is(err, context.DeadlineExceeded) ||
			errors.As(err, &netErr) && netErr.Timeout()):
			err = &connectTimeoutError{address: target}
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("No address found for %s", host)
	}
	return nil, lastErr
}

// configure sets the socket's options: TCP_NODELAY, SO_KEEPALIVE as the
// settings say, and the keep-alive idle time, interval and probe count, each
// where the settings give it, and skipped, with a debug log, where the
// platform does not support it.
func (c *connector) configure(conn net.Conn) error {
	tcp, ok := conn.(*net.TCPConn)
	if !ok {
		return nil
	}
	if err := tcp.SetNoDelay(true); err != nil {
		return err
	}
	if err := tcp.SetKeepAliveConfig(net.KeepAliveConfig{
		Enable: c.settings.keepAlive, Idle: -1, Interval: -1, Count: -1,
	}); err != nil {
		return err
	}
	if !c.settings.keepAlive {
		return nil
	}

	log := c.logger.Sugar()
	keepIdle, keepInterval, keepCount := c.settings.keepIdle, c.settings.keepInterval, c.settings.keepCount
	if keepIdle > 0 {
		err := tcp.SetKeepAliveConfig(net.KeepAliveConfig{Enable: true, Idle: keepIdle, Interval: -1, Count: -1})
		if err == nil {
			log.Debugf("Set TCP_KEEPIDLE to %d seconds", wholeSeconds(keepIdle))
		} else {
			log.Debugf("TCP_KEEPIDLE not supported on this platform: %v", unwrapOpError(err))
		}
	}
	if keepInterval > 0 {
		err := tcp.SetKeepAliveConfig(net.KeepAliveConfig{Enable: true, Idle: -1, Interval: keepInterval, Count: -1})
		if err == nil {
			log.Debugf("Set TCP_KEEPINTERVAL to %d seconds", wholeSeconds(keepInterval))
		} else {
			log.Debugf("TCP_KEEPINTERVAL not supported on this platform: %v", unwrapOpError(err))
		}
	}
	if keepCount > 0 {
		err := tcp.SetKeepAliveConfig(net.KeepAliveConfig{Enable: true, Idle: -1, Interval: -1, Count: keepCount})
		if err == nil {
			log.Debugf("Set TCP_KEEPCOUNT to %d", keepCount)
		} else {
			log.Debugf("TCP_KEEPCOUNT not supported on this platform: %v", unwrapOpError(err))
		}
	}
	return nil
}

// wholeSeconds rounds d up to whole seconds, as the kernel takes it.
func wholeSeconds(d time.Duration) int64 {
	return int64((d + time.Second - 1) / time.Second)
}

// unwrapOpError returns what a *net.OpError wraps, for a shorter message.
func unwrapOpError(err error) error {
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Err != nil {
		return opErr.Err
	}
	return err
}
