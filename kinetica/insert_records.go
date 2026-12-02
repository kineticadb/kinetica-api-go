package kinetica

// Hand-written helpers for /insert/records, built on the generated
// InsertRecords.

import (
	"context"
	"fmt"

	"github.com/hamba/avro/v2"
)

// InsertRecordsStructWithOptsReq inserts data into table with the options
// map opts, encoding each record with hamba/avro by the table's type schema,
// which it gets from /show/table, writing any array or map as one block.
// Records are structs with avro tags or maps. A record that does not encode
// fails the call before the records are sent; InsertRecordsTyped sends it
// empty instead.
func (kinetica *Kinetica) InsertRecordsStructWithOptsReq(ctx context.Context, table string, data []interface{}, opts map[string]string) (_ *InsertRecordsResponse, err error) {
	ctx, span := kinetica.tracer.Start(ctx, "kinetica.InsertRecordsStructWithOptsReq()")
	defer endSpan(span, &err)
	if opts == nil {
		opts = make(map[string]string)
	}
	showTableResp, err := kinetica.ShowTable(withOwnRead(ctx), &ShowTableRequest{TableName: table, Options: map[string]string{"get_column_info": "true"}})
	if err != nil {
		return nil, err
	}
	if len(showTableResp.TypeSchemas) == 0 || showTableResp.TypeSchemas[0] == "" {
		return nil, NewError(KindAPI, fmt.Sprintf("Table %s does not exist.", table))
	}
	recordSchema, err := avro.Parse(showTableResp.TypeSchemas[0])
	if err != nil {
		return nil, newErrorWithCause(KindAvro, encodeFailurePrefix+err.Error(), err)
	}

	buffer := make([][]byte, len(data))
	for i, item := range data {
		buf, err := oneBlockAvroAPI.Marshal(recordSchema, item)
		if err != nil {
			return nil, newErrorWithCause(KindAvro, fmt.Sprintf("%srecord %d :: %v", encodeFailurePrefix, i, err), err)
		}
		buffer[i] = buf
	}
	req := &InsertRecordsRequest{TableName: table, List: buffer, ListEncoding: "binary", Options: opts}
	return kinetica.InsertRecords(ctx, req)
}

// InsertRecordsRawWithOpts inserts data into table with options.
func (kinetica *Kinetica) InsertRecordsRawWithOpts(ctx context.Context, table string, data []interface{}, options *InsertRecordsOptions) (*InsertRecordsResponse, error) {
	return kinetica.InsertRecordsStructWithOptsReq(ctx, table, data, options.ToMap())
}

// InsertRecordsRaw inserts data into table with no options.
func (kinetica *Kinetica) InsertRecordsRaw(ctx context.Context, table string, data []interface{}) (*InsertRecordsResponse, error) {
	return kinetica.InsertRecordsStructWithOptsReq(ctx, table, data, nil)
}

// InsertRecordsMapWithOpts inserts data into table with options.
func (kinetica *Kinetica) InsertRecordsMapWithOpts(ctx context.Context, table string, data []interface{}, options *InsertRecordsOptions) (*InsertRecordsResponse, error) {
	return kinetica.InsertRecordsRawWithOpts(ctx, table, data, options)
}

// InsertRecordsMap inserts data into table with no options.
func (kinetica *Kinetica) InsertRecordsMap(ctx context.Context, table string, data []interface{}) (*InsertRecordsResponse, error) {
	return kinetica.InsertRecordsRawWithOpts(ctx, table, data, nil)
}

// InsertRecordsStructWithOpts inserts data into table with options.
func (kinetica *Kinetica) InsertRecordsStructWithOpts(ctx context.Context, table string, data []interface{}, options *InsertRecordsOptions) (*InsertRecordsResponse, error) {
	return kinetica.InsertRecordsRawWithOpts(ctx, table, data, options)
}

// InsertRecordsStruct inserts data into table with no options.
func (kinetica *Kinetica) InsertRecordsStruct(ctx context.Context, table string, data []interface{}) (*InsertRecordsResponse, error) {
	return kinetica.InsertRecordsRawWithOpts(ctx, table, data, nil)
}
