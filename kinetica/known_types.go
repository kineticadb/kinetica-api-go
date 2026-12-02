package kinetica

// The record types a connection knows by type ID, and the decode helpers
// that use them.
//
// A data endpoint called without a record type decodes by the type ID the
// server returns, looking the type up here and, failing that, asking the
// server for it with /show/types. The endpoints that describe types
// (/create/type, /show/table, /show/types) add the types they describe.
//
// The cache holds the *Type alone; what records are decoded into is the Go
// type the caller asks for.

import (
	"context"
	"fmt"
)

// collectionTypeID is the type ID the server gives a collection, which has
// no record type.
const collectionTypeID = "<collection>"

// AddKnownType makes t the type records of typeID are decoded by when a
// data endpoint is called without one; a nil t forgets the type.
func (kinetica *Kinetica) AddKnownType(typeID string, t *Type) {
	if t == nil {
		kinetica.knownTypes.Delete(typeID)
		return
	}
	kinetica.knownTypes.Store(typeID, t)
}

// AddKnownTypeFromTable makes t the type records of table's type are decoded
// by, as AddKnownType does for a type ID. It fails if the table does not
// exist or holds records of more than one type.
func (kinetica *Kinetica) AddKnownTypeFromTable(ctx context.Context, table string, t *Type) error {
	// Sent as it is, not through ShowTable, which would keep the table's
	// own type as well
	resp := &ShowTableResponse{}
	req := &ShowTableRequest{TableName: table, Options: map[string]string{}}
	if err := kinetica.submit(ctx, &showTableEndpoint, req, resp); err != nil {
		return err
	}
	if len(resp.TypeIds) == 0 {
		return NewError(KindAPI, fmt.Sprintf("Table %s does not exist.", table))
	}
	for _, typeID := range resp.TypeIds[1:] {
		if typeID != resp.TypeIds[0] {
			return NewError(KindAPI, fmt.Sprintf("Table %s is not homogeneous.", table))
		}
	}
	kinetica.AddKnownType(resp.TypeIds[0], t)
	return nil
}

// knownType returns the type kept for typeID, if any.
func (kinetica *Kinetica) knownType(typeID string) (*Type, bool) {
	t, ok := kinetica.knownTypes.Load(typeID)
	if !ok {
		return nil, false
	}
	return t.(*Type), true
}

// typeDescriptor returns the type of records of typeID, from those known,
// or else from the server's /show/types, which is then kept.
func (kinetica *Kinetica) typeDescriptor(ctx context.Context, typeID string) (*Type, error) {
	if t, ok := kinetica.knownType(typeID); ok {
		return t, nil
	}
	resp := &ShowTypesResponse{}
	req := &ShowTypesRequest{TypeId: typeID, Label: "", Options: map[string]string{}}
	if err := kinetica.submit(ctx, &showTypesEndpoint, req, resp); err != nil {
		return nil, err
	}
	if len(resp.Labels) == 0 || len(resp.TypeSchemas) == 0 || len(resp.Properties) == 0 {
		return nil, NewError(KindAPI, fmt.Sprintf("Unable to obtain type information for type %s.", typeID))
	}
	t, err := NewTypeFromSchema(resp.Labels[0], resp.TypeSchemas[0], resp.Properties[0])
	if err != nil {
		return nil, err
	}
	kinetica.knownTypes.LoadOrStore(typeID, t)
	return t, nil
}

// setTypeDescriptorIfMissing keeps the type a response describes, unless
// one is known for its ID already or it is a collection's. A schema it cannot
// read is logged at debug level and skipped: the response that described it
// is still good, and a type not kept is looked up when its records are
// decoded.
func (kinetica *Kinetica) setTypeDescriptorIfMissing(typeID, label, typeSchema string, properties map[string][]string) {
	if typeID == collectionTypeID {
		return
	}
	if _, ok := kinetica.knownType(typeID); ok {
		return
	}
	t, err := NewTypeFromSchema(label, typeSchema, properties)
	if err != nil {
		kinetica.log().Sugar().Debugf("Not keeping the type %s: %s", typeID, ErrorMessage(err))
		return
	}
	kinetica.knownTypes.LoadOrStore(typeID, t)
}

// setTypeDescriptorsIfMissing keeps the types a response describes, one per
// entry, as setTypeDescriptorIfMissing keeps one, skipping those with no
// schema. Lists of unequal lengths are logged at debug level, and the
// entries past the shortest list are skipped.
func (kinetica *Kinetica) setTypeDescriptorsIfMissing(typeIDs, labels, typeSchemas []string, properties []map[string][]string) {
	for i, typeID := range typeIDs {
		if i >= len(labels) || i >= len(typeSchemas) || i >= len(properties) {
			kinetica.log().Sugar().Debugf("Not keeping the types from %s on: the response's type lists are of unequal lengths", typeID)
			return
		}
		if typeSchemas[i] == "" {
			// No schema to keep a type from
			continue
		}
		kinetica.setTypeDescriptorIfMissing(typeID, labels[i], typeSchemas[i], properties[i])
	}
}

// decodeRecordsOfType decodes records of the type typeID names, looked up
// as typeDescriptor looks it up. The type is looked up even when there are
// no records.
func decodeRecordsOfType[T any](ctx context.Context, kinetica *Kinetica, typeID string, data [][]byte) ([]T, error) {
	t, err := kinetica.typeDescriptor(ctx, typeID)
	if err != nil {
		return nil, err
	}
	return decodeRecords[T](t, data)
}

// decodeRecordsOfTypes decodes records each of the type its entry in
// typeIDs names, a run of records of one type at a time.
func decodeRecordsOfTypes[T any](ctx context.Context, kinetica *Kinetica, typeIDs []string, data [][]byte) ([]T, error) {
	result := make([]T, 0, len(data))
	if len(data) == 0 {
		return result, nil
	}
	lastTypeID, err := listEntry(typeIDs, 0)
	if err != nil {
		return nil, err
	}
	start := 0
	for i := 1; i <= len(data); i++ {
		var typeID string
		if i < len(data) {
			if typeID, err = listEntry(typeIDs, i); err != nil {
				return nil, err
			}
			if typeID == lastTypeID {
				continue
			}
		}
		records, err := decodeRecordsOfType[T](ctx, kinetica, lastTypeID, data[start:i])
		if err != nil {
			return nil, err
		}
		result = append(result, records...)
		lastTypeID, start = typeID, i
	}
	return result, nil
}

// decodeRecordListsOfTypes decodes lists of records, each of the type its
// entry in typeIDs names.
func decodeRecordListsOfTypes[T any](ctx context.Context, kinetica *Kinetica, typeIDs []string, lists [][][]byte) ([][]T, error) {
	result := make([][]T, 0, len(lists))
	for i, records := range lists {
		typeID, err := listEntry(typeIDs, i)
		if err != nil {
			return nil, err
		}
		decoded, err := decodeRecordsOfType[T](ctx, kinetica, typeID, records)
		if err != nil {
			return nil, err
		}
		result = append(result, decoded)
	}
	return result, nil
}
