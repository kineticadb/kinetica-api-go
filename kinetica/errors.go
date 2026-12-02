package kinetica

import "errors"

// ErrorKind classifies an *Error. The kind decides what the client does
// with a failed request: Exit, Connection and HTTP errors fail over to the
// next cluster in the HA ring, every other kind goes back to the caller.
//
// ErrorKind implements error, so a caller can test for a kind anywhere in an
// error chain with errors.Is:
//
//	if errors.Is(err, kinetica.KindUnauthorized) { ... }
//
// Code that decides on failover must look at the outermost error only, with
// KindOf, as only the outermost kind says what happened to the request.
type ErrorKind int

const (
	// KindHTTP: the response broke off or could not be read. Fails over.
	KindHTTP ErrorKind = iota + 1
	// KindAvro: a request or record could not be encoded.
	KindAvro
	// KindAPI: the server answered with an ERROR status. Never retried.
	KindAPI
	// KindUnauthorized: the server answered 401 or 403. Never retried.
	KindUnauthorized
	// KindHostnameRegexFailure: the hostname regex matched none of a
	// cluster's advertised addresses.
	KindHostnameRegexFailure
	// KindConnection: the request was not sent, or no response came in time.
	// Fails over.
	KindConnection
	// KindConfig: invalid parameters, missing permissions, TLS and trust
	// store failures.
	KindConfig
	// KindFailoverDisabled: a cluster switch was needed but failover is
	// disabled.
	KindFailoverDisabled
	// KindHAUnavailable: every cluster in the HA ring has been tried.
	KindHAUnavailable
	// KindExit: the server is exiting, offline or draining, or answered with
	// a 5xx status. Fails over.
	KindExit
	// KindInternal: an internal client error.
	KindInternal
	// KindCaused: an error reported in terms of the one that caused it. Its
	// message is its whole text, and Unwrap returns the cause.
	KindCaused
)

var errorKindPrefixes = map[ErrorKind]string{
	KindHTTP:                 "HTTP error: ",
	KindAvro:                 "Avro error: ",
	KindAPI:                  "API error: ",
	KindUnauthorized:         "Unauthorized: ",
	KindHostnameRegexFailure: "Hostname regex failure: ",
	KindConnection:           "Connection error: ",
	KindConfig:               "Configuration error: ",
	KindFailoverDisabled:     "Failover disabled: ",
	KindHAUnavailable:        "HA unavailable: ",
	KindExit:                 "Server exit: ",
}

var errorKindNames = map[ErrorKind]string{
	KindHTTP:                 "HTTP",
	KindAvro:                 "Avro",
	KindAPI:                  "API",
	KindUnauthorized:         "Unauthorized",
	KindHostnameRegexFailure: "HostnameRegexFailure",
	KindConnection:           "Connection",
	KindConfig:               "Config",
	KindFailoverDisabled:     "FailoverDisabled",
	KindHAUnavailable:        "HAUnavailable",
	KindExit:                 "Exit",
	KindInternal:             "Internal",
	KindCaused:               "Caused",
}

// String returns the kind's name, such as "API" or "Exit".
func (k ErrorKind) String() string {
	if name, ok := errorKindNames[k]; ok {
		return name
	}
	return "Unknown"
}

// Error makes an ErrorKind usable as an errors.Is target.
func (k ErrorKind) Error() string {
	return "kinetica " + k.String() + " error"
}

// Error is the error the client returns.
type Error struct {
	// Kind classifies the error.
	Kind ErrorKind
	// Msg is the error's message without the kind.
	Msg string
	// Cause is the error underneath this one: the *Error a KindCaused error
	// reports in terms of, or the Go error (net.OpError, x509, context, ...)
	// a failure came from. It may be nil.
	Cause error
	// URL is the full URL of the request that failed, or "" when the error
	// is not about a request sent to one URL. An error that reports another
	// in terms of itself keeps the URL of the one it reports. A request that
	// failed on every cluster it could be sent to, or that failed with
	// failover disabled, is about no single URL, and its error has none;
	// the failure of the last attempt, with its URL, is the error's cause.
	// Read it from any error the client returns with errors.As:
	//
	//	var e *kinetica.Error
	//	if errors.As(err, &e) && e.URL != "" { ... }
	URL string
	// noURL marks an error that is about no single URL though its cause
	// is: an error reporting it has no URL either.
	noURL bool
}

// NewError returns an *Error of the given kind and message.
func NewError(kind ErrorKind, msg string) *Error {
	return &Error{Kind: kind, Msg: msg}
}

// newErrorWithCause returns an *Error of the given kind and message that
// keeps the Go error it came from reachable through Unwrap.
func newErrorWithCause(kind ErrorKind, msg string, cause error) *Error {
	return &Error{Kind: kind, Msg: msg, Cause: cause, URL: requestURLOf(cause)}
}

// NewCausedError reports msg, keeping cause as the underlying error, and
// the URL of the request cause is about, if any.
func NewCausedError(msg string, cause error) *Error {
	return &Error{Kind: KindCaused, Msg: msg, Cause: cause, URL: requestURLOf(cause)}
}

// requestURLOf returns the URL of the request err is about: that of the
// first *Error in its chain that has one, or "".
func requestURLOf(err error) string {
	for ; err != nil; err = errors.Unwrap(err) {
		if e, ok := err.(*Error); ok && e != nil {
			if e.noURL {
				return ""
			}
			if e.URL != "" {
				return e.URL
			}
		}
	}
	return ""
}

// failedEverywhere returns the error of a request that could be sent to no
// further cluster: msg, with cause, the failure of its last attempt,
// underneath. It is about no single URL, so it carries none.
func failedEverywhere(msg string, cause error) *Error {
	return &Error{Kind: KindConnection, Msg: msg, Cause: cause, noURL: true}
}

// withRequestURL marks err, a failure of the request sent to requestURL, with
// that URL, unless it already carries one. Only an *Error is marked, and it
// must be one made for this failure, as it is changed in place.
func withRequestURL(err error, requestURL string) error {
	if e, ok := err.(*Error); ok && e != nil && e.URL == "" {
		e.URL = requestURL
	}
	return err
}

// Error returns the message with its kind before it: "API error: Table 't'
// does not exist". A KindCaused error gives its message alone, and a
// KindInternal one "Internal error".
func (e *Error) Error() string {
	switch e.Kind {
	case KindCaused:
		return e.Msg
	case KindInternal:
		if e.Msg == "" {
			return "Internal error"
		}
		return "Internal error: " + e.Msg
	}
	return errorKindPrefixes[e.Kind] + e.Msg
}

// Message returns the message without the kind before it.
func (e *Error) Message() string {
	if e.Kind == KindInternal && e.Msg == "" {
		return e.Error()
	}
	return e.Msg
}

// Unwrap returns the cause, if any.
func (e *Error) Unwrap() error {
	return e.Cause
}

// Is reports whether target is this error's kind, so errors.Is(err,
// KindExit) holds for an Exit error anywhere in a chain.
func (e *Error) Is(target error) bool {
	if k, ok := target.(ErrorKind); ok {
		return e.Kind == k
	}
	return false
}

// KindOf returns the kind of the outermost *Error in err's chain, or 0 when
// err holds none. Failover decisions use it, because only the outermost kind
// says what happened to the request: a KindCaused error that wraps an Exit is
// not itself an Exit.
func KindOf(err error) ErrorKind {
	var e *Error
	if errors.As(err, &e) {
		return e.Kind
	}
	return 0
}

// ErrorMessage returns the message of err without a kind before it: Message()
// when err is an *Error, and Error() for any other error.
func ErrorMessage(err error) string {
	if err == nil {
		return ""
	}
	if e, ok := err.(*Error); ok {
		return e.Message()
	}
	return err.Error()
}

// RootCause follows the KindCaused chain of err to the error that actually
// failed. It returns err itself when err is not a KindCaused *Error.
func RootCause(err error) error {
	current := err
	for {
		e, ok := current.(*Error)
		if !ok || e.Kind != KindCaused || e.Cause == nil {
			return current
		}
		current = e.Cause
	}
}
