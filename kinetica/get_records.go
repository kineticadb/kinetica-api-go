package kinetica

// Hand-written helpers for /get/records, released before the generated
// layer, built on the generated GetRecords. They decode the records with
// hamba/avro by the schema the response carries, into maps and then, with
// mapstructure, into structs; GetRecordsTyped decodes them instead by the
// record type the server names for them.

import (
	"context"

	"github.com/hamba/avro/v2"
	"github.com/mitchellh/mapstructure"
)

// decodeRecordMaps decodes the binary records of a /get/records response
// into maps, by the schema the response carries.
func decodeRecordMaps(rawResp *GetRecordsResponse) ([]map[string]interface{}, error) {
	recordSchema, err := avro.Parse(rawResp.TypeSchema)
	if err != nil {
		return nil, newErrorWithCause(KindAvro, "Could not decode object: "+err.Error(), err)
	}
	resultList := make([]map[string]interface{}, 0, len(rawResp.RecordsBinary))
	for _, b := range rawResp.RecordsBinary {
		var m map[string]interface{}
		if err := avroAPI.Unmarshal(recordSchema, b, &m); err != nil {
			return nil, newErrorWithCause(KindAPI, "Could not decode object: "+err.Error(), err)
		}
		resultList = append(resultList, m)
	}
	return resultList, nil
}

// GetRecordsMapReq sends req to /get/records and decodes the binary records
// of the response into maps, with the values of the Go types hamba/avro
// decodes them to. The request's encoding must be binary; anything else
// fails before it is sent.
func (kinetica *Kinetica) GetRecordsMapReq(ctx context.Context, req *GetRecordsRequest) (_ []map[string]interface{}, err error) {
	ctx, span := kinetica.tracer.Start(ctx, "kinetica.GetRecordsMapReq()")
	defer endSpan(span, &err)
	if req.Encoding != "binary" {
		return nil, errBinaryOnly()
	}
	rawResp, err := kinetica.GetRecords(ctx, req)
	if err != nil {
		return nil, err
	}
	return decodeRecordMaps(rawResp)
}

// GetRecordsStructReq sends req to /get/records and decodes the binary
// records of the response, as GetRecordsMapReq does, into values made by
// newInstance, with mapstructure.
func (kinetica *Kinetica) GetRecordsStructReq(ctx context.Context, req *GetRecordsRequest, newInstance func() interface{}) (_ []interface{}, err error) {
	ctx, span := kinetica.tracer.Start(ctx, "kinetica.GetRecordsStructReq()")
	defer endSpan(span, &err)
	mapResult, err := kinetica.GetRecordsMapReq(ctx, req)
	if err != nil {
		return nil, err
	}
	structList := make([]interface{}, len(mapResult))
	for i, valueMap := range mapResult {
		structList[i] = newInstance()
		if err := mapstructure.Decode(valueMap, &structList[i]); err != nil {
			return nil, err
		}
	}
	return structList, nil
}

// GetRecordsStructGeneric sends req to /get/records and decodes the binary
// records of the response, as GetRecordsMapReq does, into values of type T,
// with mapstructure.
func GetRecordsStructGeneric[T any](ctx context.Context, kinetica *Kinetica, req *GetRecordsRequest) (_ *GetRecordsResponse, _ []T, err error) {
	ctx, span := kinetica.tracer.Start(ctx, "kinetica.GetRecordsStructGeneric()")
	defer endSpan(span, &err)
	return getRecordsStructs[T](ctx, kinetica, req, nil)
}

// getRecordsStructs sends req to /get/records and decodes the binary records
// of the response into values of type T, each starting as newInstance makes
// it (the zero T when nil).
func getRecordsStructs[T any](ctx context.Context, kinetica *Kinetica, req *GetRecordsRequest, newInstance func() T) (*GetRecordsResponse, []T, error) {
	if req.Encoding != "binary" {
		return nil, nil, errBinaryOnly()
	}
	rawResp, err := kinetica.GetRecords(ctx, req)
	if err != nil {
		return nil, nil, err
	}
	maps, err := decodeRecordMaps(rawResp)
	if err != nil {
		return nil, nil, err
	}
	structList := make([]T, len(maps))
	for i, m := range maps {
		if newInstance != nil {
			structList[i] = newInstance()
		}
		if err := mapstructure.Decode(m, &structList[i]); err != nil {
			return nil, nil, err
		}
	}
	return rawResp, structList, nil
}

// getRecordsRequest builds the request the helpers send, in the encoding
// options name.
func getRecordsRequest(table string, offset, limit int64, options *GetRecordsOptions) *GetRecordsRequest {
	if options == nil {
		options = NewDefaultGetRecordsOptions()
	}
	return &GetRecordsRequest{TableName: table, Offset: offset, Limit: limit, Encoding: options.Encoding,
		Options: options.ToMap()}
}

// GetRecordsRawWithOpts gets records of table with options (the default
// options when nil) and returns the raw response.
func (kinetica *Kinetica) GetRecordsRawWithOpts(ctx context.Context, table string, offset int64, limit int64, options *GetRecordsOptions) (*GetRecordsResponse, error) {
	return kinetica.GetRecords(ctx, getRecordsRequest(table, offset, limit, options))
}

// GetRecordsRaw gets records of table with the default options and returns
// the raw response.
func (kinetica *Kinetica) GetRecordsRaw(ctx context.Context, table string, offset int64, limit int64) (*GetRecordsResponse, error) {
	return kinetica.GetRecordsRawWithOpts(ctx, table, offset, limit, NewDefaultGetRecordsOptions())
}

// GetRecordsMapWithOpts gets records of table with options (the default
// options when nil), decoded into maps as GetRecordsMapReq decodes them.
func (kinetica *Kinetica) GetRecordsMapWithOpts(ctx context.Context, table string, offset int64, limit int64, options *GetRecordsOptions) (*[]map[string]interface{}, error) {
	res, err := kinetica.GetRecordsMapReq(ctx, getRecordsRequest(table, offset, limit, options))
	if err != nil {
		return nil, err
	}
	return &res, nil
}

// GetRecordsMap gets records of table with the default options, decoded into
// maps.
func (kinetica *Kinetica) GetRecordsMap(ctx context.Context, table string, offset int64, limit int64) (*[]map[string]interface{}, error) {
	return kinetica.GetRecordsMapWithOpts(ctx, table, offset, limit, NewDefaultGetRecordsOptions())
}

// GetRecordsStructWithOpts gets records of table with options (the default
// options when nil), each decoded as GetRecordsStructs decodes it into a
// value newInstance makes.
//
// Deprecated: it takes the connection by value, as released; a copy shares
// the connection's state, so this is safe, but use GetRecordsStructs, which
// takes a *Kinetica.
func GetRecordsStructWithOpts[T any](ctx context.Context, kinetica Kinetica, table string, offset int64, limit int64, options *GetRecordsOptions, newInstance func() T) ([]T, error) {
	_, res, err := getRecordsStructs(ctx, &kinetica, getRecordsRequest(table, offset, limit, options), newInstance)
	return res, err
}

// GetRecordsStructs gets records of table with options (the default options
// when nil), decoded into values of type T with mapstructure from the maps
// GetRecordsMapReq makes.
func GetRecordsStructs[T any](ctx context.Context, kinetica *Kinetica, table string, offset int64, limit int64, options *GetRecordsOptions) ([]T, error) {
	_, res, err := GetRecordsStructGeneric[T](ctx, kinetica, getRecordsRequest(table, offset, limit, options))
	return res, err
}

// GetRecordsStructWithOpts gets records of table with options (the default
// options when nil), decoded into values made by newInstance.
func (kinetica *Kinetica) GetRecordsStructWithOpts(ctx context.Context, table string, offset int64, limit int64, options *GetRecordsOptions, newInstance func() interface{}) (*[]interface{}, error) {
	res, err := kinetica.GetRecordsStructReq(ctx, getRecordsRequest(table, offset, limit, options), newInstance)
	if err != nil {
		return nil, err
	}
	return &res, nil
}

// GetRecordsStruct gets records of table with the default options, decoded
// into values made by newInstance.
func (kinetica *Kinetica) GetRecordsStruct(ctx context.Context, table string, offset int64, limit int64, newInstance func() interface{}) (*[]interface{}, error) {
	return kinetica.GetRecordsStructWithOpts(ctx, table, offset, limit, NewDefaultGetRecordsOptions(), newInstance)
}

// GetRecordsStructSendChannelWithOpts gets records of table with options
// (the default options when nil), decodes each into a value made by
// newInstance, and sends them in order on resultChannel, which it closes
// once all are sent. A record that does not decode fails the call before
// any is sent; the channel is closed then too, as it is on any failure.
func (gpudb *Kinetica) GetRecordsStructSendChannelWithOpts(ctx context.Context, table string, offset int64, limit int64, options *GetRecordsOptions, resultChannel chan interface{}, newInstance func() interface{}) (*GetRecordsResponse, error) {
	req := getRecordsRequest(table, offset, limit, options)
	if req.Encoding != "binary" {
		close(resultChannel)
		return nil, errBinaryOnly()
	}
	raw, err := gpudb.GetRecords(ctx, req)
	if err != nil {
		close(resultChannel)
		return nil, err
	}
	maps, err := decodeRecordMaps(raw)
	if err != nil {
		close(resultChannel)
		return nil, err
	}
	records := make([]interface{}, len(maps))
	for i, m := range maps {
		records[i] = newInstance()
		if err := mapstructure.Decode(m, &records[i]); err != nil {
			close(resultChannel)
			return nil, err
		}
	}
	go func() {
		defer close(resultChannel)
		for _, record := range records {
			resultChannel <- record
		}
	}()
	return raw, nil
}

// GetRecordsStructSendChannel gets records of table with the default
// options and sends each, decoded into a value made by newInstance, on
// resultChannel, as GetRecordsStructSendChannelWithOpts does.
func (gpudb *Kinetica) GetRecordsStructSendChannel(ctx context.Context, table string, offset int64, limit int64, resultChannel chan interface{}, newInstance func() interface{}) (*GetRecordsResponse, error) {
	return gpudb.GetRecordsStructSendChannelWithOpts(ctx, table, offset, limit, NewDefaultGetRecordsOptions(), resultChannel, newInstance)
}
