package kinetica

// Hand-written helpers for /create/type, /create/table and /clear/table,
// built on the generated methods.

import "context"

// CreateTypeRaw creates a type from its definition, label and column
// properties, with no options.
func (kinetica *Kinetica) CreateTypeRaw(ctx context.Context, typeDefinition string, label string, properties map[string][]string) (*CreateTypeResponse, error) {
	req := &CreateTypeRequest{TypeDefinition: typeDefinition, Label: label, Properties: properties, Options: make(map[string]string)}
	return kinetica.CreateType(ctx, req)
}

// CreateTableRawWithOpts creates table of the type typeId, with options (the
// default options when nil).
func (kinetica *Kinetica) CreateTableRawWithOpts(ctx context.Context, table string, typeId string, options *CreateTableOptions) (*CreateTableResponse, error) {
	if options == nil {
		options = NewDefaultCreateTableOptions()
	}
	return kinetica.CreateTable(ctx, &CreateTableRequest{TableName: table, TypeId: typeId, Options: options.ToMap()})
}

// CreateTableWithType creates tableName of the type typeId, first creating
// the type from typeDefinition, typeLabel and typeProperties when typeId is
// empty.
func (kinetica *Kinetica) CreateTableWithType(ctx context.Context, tableName string, typeId string, typeDefinition string, typeLabel string, typeProperties map[string][]string, tableOptions *CreateTableOptions) (*CreateTableResponse, error) {
	resolvedTypeId := typeId
	if resolvedTypeId == "" {
		if typeProperties == nil {
			typeProperties = make(map[string][]string)
		}
		createTypeResp, err := kinetica.CreateTypeRaw(ctx, typeDefinition, typeLabel, typeProperties)
		if err != nil {
			return nil, err
		}
		resolvedTypeId = createTypeResp.TypeId
	}
	return kinetica.CreateTableRawWithOpts(ctx, tableName, resolvedTypeId, tableOptions)
}

// ClearTableRawWithOpts drops table, with options (the default options when
// nil). dummyAuthorization is not sent: the server no longer uses it.
func (kinetica *Kinetica) ClearTableRawWithOpts(ctx context.Context, table string, dummyAuthorization string, options *ClearTableOptions) (*ClearTableResponse, error) {
	if options == nil {
		options = NewDefaultClearTableOptions()
	}
	return kinetica.ClearTable(ctx, &ClearTableRequest{TableName: table, Options: options.ToMap()})
}
