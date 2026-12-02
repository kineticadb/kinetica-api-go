package kinetica

// Hand-written helpers for /show/system/properties and /show/system/status,
// built on the generated methods.

import "context"

// ShowSystemPropertiesRaw returns the server's configuration and properties,
// with no options.
func (kinetica *Kinetica) ShowSystemPropertiesRaw(ctx context.Context) (*ShowSystemPropertiesResponse, error) {
	return kinetica.ShowSystemProperties(ctx, &ShowSystemPropertiesRequest{Options: make(map[string]string)})
}

// ShowSystemPropertiesRawWithOpts returns the server's configuration and
// properties, with options (the default options when nil).
func (kinetica *Kinetica) ShowSystemPropertiesRawWithOpts(ctx context.Context, options *ShowSystemPropertiesOptions) (*ShowSystemPropertiesResponse, error) {
	if options == nil {
		options = NewDefaultShowSystemPropertiesOptions()
	}
	return kinetica.ShowSystemProperties(ctx, &ShowSystemPropertiesRequest{Options: options.ToMap()})
}

// ShowSystemStatusRaw returns the server's status, with no options.
func (kinetica *Kinetica) ShowSystemStatusRaw(ctx context.Context) (*ShowSystemStatusResponse, error) {
	return kinetica.ShowSystemStatus(ctx, &ShowSystemStatusRequest{Options: make(map[string]string)})
}

// ShowSystemStatusRawWithOpts returns the server's status, with options (the
// default options when nil).
func (kinetica *Kinetica) ShowSystemStatusRawWithOpts(ctx context.Context, options *ShowSystemStatusOptions) (*ShowSystemStatusResponse, error) {
	if options == nil {
		options = NewDefaultShowSystemStatusOptions()
	}
	return kinetica.ShowSystemStatus(ctx, &ShowSystemStatusRequest{Options: options.ToMap()})
}
