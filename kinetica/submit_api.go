package kinetica

// The generic request API, for calling an endpoint the generated layer does
// not cover, such as a host manager endpoint with no generated method or one
// added to a newer server, with the caller's own schemas.

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/hamba/avro/v2"
)

// Endpoint describes an endpoint for the generic request API (SubmitRequest
// and the methods beside it): its path, and the Avro schemas its request is
// encoded with and its response's data decoded with. NewEndpoint builds one
// from the schemas' JSON text; a literal with schemas parsed otherwise does
// as well. An Endpoint is not changed by use, and may be shared.
type Endpoint struct {
	// Path is the endpoint's URL path, such as "/admin/show/configuration".
	Path string
	// RequestSchema is the schema the request is encoded with.
	RequestSchema avro.Schema
	// ResponseSchema is the schema of the response's data, which the
	// response is decoded with: the data inside Kinetica's response
	// envelope, as the generated responses are.
	ResponseSchema avro.Schema
	// Compress Snappy-compresses the request when the connection's UseSnappy
	// is set and the request is small enough. The server takes a compressed
	// request on /insert/records and /update/records only.
	Compress bool
}

// NewEndpoint returns the endpoint at path whose request and response have
// the Avro schemas given as JSON text, as Kinetica's endpoint schemas give
// them. As for the generated endpoints, raw line breaks in the text and the
// fields' defaults are ignored: a request is always sent whole, and some
// schema defaults do not match their field's type. Each endpoint's
// schemas are parsed apart, so their names may be any, the client's own
// included. A schema that does not parse is a KindAvro error.
func NewEndpoint(path, requestSchema, responseSchema string) (*Endpoint, error) {
	request, err := parseEndpointSchema(requestSchema)
	if err != nil {
		return nil, newErrorWithCause(KindAvro, "Invalid request schema: "+err.Error(), err)
	}
	response, err := parseEndpointSchema(responseSchema)
	if err != nil {
		return nil, newErrorWithCause(KindAvro, "Invalid response schema: "+err.Error(), err)
	}
	return &Endpoint{Path: path, RequestSchema: request, ResponseSchema: response}, nil
}

// parseEndpointSchema parses an endpoint schema as the embedded ones are
// parsed (see mustParseEmbeddedSchema), in a cache of its own.
func parseEndpointSchema(text string) (avro.Schema, error) {
	var value any
	cleaned := strings.NewReplacer("\n", "", "\r", "").Replace(text)
	if err := json.Unmarshal([]byte(cleaned), &value); err != nil {
		return nil, err
	}
	stripKey(value, "default")
	stripped, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return avro.ParseWithCache(string(stripped), "", &avro.SchemaCache{})
}

// checkEndpoint refuses an endpoint the generic request API cannot send.
func checkEndpoint(endpoint *Endpoint) error {
	if endpoint == nil || endpoint.RequestSchema == nil || endpoint.ResponseSchema == nil {
		return NewError(KindConfig, "An endpoint with a request and a response schema is required")
	}
	return nil
}

// SubmitRequest sends request to endpoint on the cluster in use and decodes
// the response's data into response, failing over through the HA ring as
// the generated endpoint methods do.
//
// request is encoded with the endpoint's request schema; it may be a struct
// with avro tags, or a map[string]any. response is a pointer to a struct
// with avro tags, or to a map[string]any, and is decoded with the response
// schema. The errors, and what is failed over for, are those of any request:
// an API error goes back at once, an exit, connection or submit failure
// switches to the next usable cluster, and a request that does not fit its
// schema is a KindAvro error.
func (kinetica *Kinetica) SubmitRequest(ctx context.Context, endpoint *Endpoint, request, response any) error {
	if err := checkEndpoint(endpoint); err != nil {
		return err
	}
	return kinetica.submitRequest(ctx, endpoint.Path, endpoint.RequestSchema, endpoint.ResponseSchema, request, response,
		endpoint.Compress)
}

// SubmitRequestToHM sends request to endpoint on the host manager of the
// cluster in use, once, with no failover, and decodes the response into
// response. Host manager endpoints name hosts and ranks within the cluster
// they are sent to, so a failure goes back to the caller rather than
// replaying the operation on another cluster.
// request and response are as for SubmitRequest.
func (kinetica *Kinetica) SubmitRequestToHM(ctx context.Context, endpoint *Endpoint, request, response any) error {
	if err := checkEndpoint(endpoint); err != nil {
		return err
	}
	hostManagerURL := kinetica.getHmURL()
	if hostManagerURL == nil {
		return NewError(KindConnection, "No URL available")
	}
	return kinetica.submitRequestRaw(ctx, trimmedURL(hostManagerURL)+endpoint.Path, endpoint.RequestSchema,
		endpoint.ResponseSchema, request, response, endpoint.Compress)
}

// SubmitRequestRaw sends request to endpoint at url, the URL of a head node
// or a worker rank, the endpoint's path appended to it as the generated
// FromURL methods append it, once, with no failover, and decodes the
// response into response. As every request URL is, it is built from url's
// scheme, host, port and path alone. request and response are as for
// SubmitRequest. A url that does not parse is a KindAPI error.
func (kinetica *Kinetica) SubmitRequestRaw(ctx context.Context, url string, endpoint *Endpoint, request, response any) error {
	if err := checkEndpoint(endpoint); err != nil {
		return err
	}
	target, err := parseGivenURL(url)
	if err != nil {
		return newErrorWithCause(KindAPI, err.Error(), err)
	}
	return kinetica.submitRequestRaw(ctx, trimmedURL(target)+endpoint.Path, endpoint.RequestSchema,
		endpoint.ResponseSchema, request, response, endpoint.Compress)
}

// SubmitJSONRequest posts payload, a JSON document, to endpoint on the
// cluster in use, failing over through the HA ring, and returns the
// server's answer, a JSON object, as a map, its numbers as json.Number. The
// payload is sent uncompressed, as the server does not take compression for
// JSON. An empty payload is a request with no body, and no content type.
// endpoint may carry a query. The answer is returned whatever its
// status: a failure the server reports in it ("status": "ERROR", with a
// "message") is for the caller to read.
//
// The context's deadline is the request's timeout: once it passes, the
// request is abandoned wherever it is, waiting for a connection, for the
// response or for its body, with a KindConnection error in which errors.Is
// finds context.DeadlineExceeded, and is neither re-sent nor failed over.
func (kinetica *Kinetica) SubmitJSONRequest(ctx context.Context, endpoint, payload string) (_ map[string]any, err error) {
	ctx, span := kinetica.tracer.Start(ctx, "kinetica.SubmitJSONRequest()")
	defer endSpan(span, &err)
	answer, sentTo, err := kinetica.submitJSONRequest(ctx, endpoint, jsonBody(payload))
	if err != nil {
		return nil, err
	}
	return decodeJSONObject(answer, sentTo)
}

// SubmitJSONRequestToURL posts payload, a JSON document, to url, and returns
// the server's answer as SubmitJSONRequest does. The request goes to exactly
// that URL, its path and query included, such as an endpoint of a worker
// rank: it is re-sent there as any request is re-sent to the same server,
// and is never failed over to another cluster, so a failure goes back to
// the caller. An empty payload is a request with no body, and no content
// type. A url that does not parse is a KindAPI error.
//
// The context's deadline is the request's timeout, as for
// SubmitJSONRequest.
func (kinetica *Kinetica) SubmitJSONRequestToURL(ctx context.Context, url, payload string) (_ map[string]any, err error) {
	ctx, span := kinetica.tracer.Start(ctx, "kinetica.SubmitJSONRequestToURL()")
	defer endSpan(span, &err)
	target, err := parseGivenURL(url)
	if err != nil {
		return nil, newErrorWithCause(KindAPI, err.Error(), err)
	}
	fullURL := target.String()
	answer, err := kinetica.submitJSONRequestRaw(ctx, fullURL, jsonBody(payload))
	if err != nil {
		return nil, err
	}
	return decodeJSONObject(answer, fullURL)
}

// jsonBody returns the body a JSON request is sent with: payload, or none
// for an empty one.
func jsonBody(payload string) *string {
	if payload == "" {
		return nil
	}
	return &payload
}
