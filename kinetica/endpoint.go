package kinetica

import (
	"context"
	"strings"

	"github.com/hamba/avro/v2"
)

// endpoint describes how a generated endpoint method sends its request. The
// code generator emits one per endpoint; the transport reads it.
type endpoint struct {
	// path is the endpoint's URL path, such as "/show/table".
	path string
	// requestSchema and responseSchema return the endpoint's parsed Avro
	// schemas.
	requestSchema  func() avro.Schema
	responseSchema func() avro.Schema
	// compress opts the endpoint into Snappy compression of its request body
	// when the client's UseSnappy is set. Only /insert/records and
	// /update/records opt in.
	compress bool
	// hostManager sends the request once to the host manager of the cluster
	// in use, with no failover.
	hostManager bool
}

// submit sends req to ep on the cluster in use and decodes the response into
// resp. A failed request fails over through the HA ring, except for a host
// manager endpoint, which is sent once to the host manager.
func (kinetica *Kinetica) submit(ctx context.Context, ep *endpoint, req, resp any) error {
	if ep.hostManager {
		return kinetica.submitRequestToHM(ctx, ep.path, ep.requestSchema(), ep.responseSchema(), req, resp)
	}
	return kinetica.submitRequest(ctx, ep.path, ep.requestSchema(), ep.responseSchema(), req, resp, ep.compress)
}

// submitToURL sends req to ep at baseURL, a head node or worker rank URL
// without the endpoint path, with no failover, and decodes the response into
// resp.
func (kinetica *Kinetica) submitToURL(ctx context.Context, baseURL string, ep *endpoint, req, resp any) error {
	return kinetica.submitRequestRaw(ctx, strings.TrimSuffix(baseURL, "/")+ep.path,
		ep.requestSchema(), ep.responseSchema(), req, resp, ep.compress)
}
