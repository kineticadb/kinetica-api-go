package kinetica

// What the BulkInserter sends: the /insert/records body with its records
// encoded straight into it, JSON batches, and how their answers and failures
// are read.

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"math/big"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"github.com/hamba/avro/v2"
)

// ============================================================================
// The /insert/records body
// ============================================================================

// oneBlockAvroAPI encodes an array or a map as one block with its count, and
// no size in bytes, which hamba/avro writes by default.
var oneBlockAvroAPI = avro.Config{MaxByteSliceSize: -1, DisableBlockSizeHeader: true, BlockLength: math.MaxInt32}.Freeze()

// encodeInsertRequestFrame returns the parts of a table's /insert/records
// body before and after its records: the request with no records encoded
// once, split where its empty list of records is. The
// table name comes first and the records second, so the empty list, a
// single 0, follows the name.
func encodeInsertRequestFrame(tableName string, options map[string]string) (head, tail []byte, err error) {
	if options == nil {
		options = map[string]string{}
	}
	request, err := oneBlockAvroAPI.Marshal(insertRecordsRequestSchema(), &InsertRecordsRequest{
		TableName:    tableName,
		List:         [][]byte{},
		ListString:   []string{},
		ListEncoding: "binary",
		Options:      options,
	})
	if err != nil {
		return nil, nil, newErrorWithCause(KindAvro, "Request encode failed: "+err.Error(), err)
	}
	head = append(appendAvroLong(nil, int64(len(tableName))), tableName...)
	if !bytes.HasPrefix(request, head) || len(request) <= len(head) || request[len(head)] != 0 {
		return nil, nil, NewError(KindAvro,
			"Request encode failed: the /insert/records request does not begin with its table name and records")
	}
	return head, request[len(head)+1:], nil
}

// encodeFailure is a record that did not encode: its index in the batch, and
// the message reported for it.
type encodeFailure struct {
	index   int
	message string
}

// encodeInsertBody returns the /insert/records body carrying records: the
// bytes serializing an InsertRecordsRequest of them would give, with each
// record encoded straight into it, so that the batch is held once.
//
// A record that does not encode is sent empty in its place and returned
// among the failures with its message: the rest of the batch is still sent,
// the server reports the empty record, and the client's message replaces the
// server's for it.
func (bi *bulkInserter) encodeInsertBody(records []queuedRecord) ([]byte, []encodeFailure) {
	hint := max(bi.recordSizeHint.Load(), 16)
	body := make([]byte, 0, len(bi.requestHead)+len(records)*int(hint+2)+len(bi.requestTail)+16)
	body = append(body, bi.requestHead...)
	var failures []encodeFailure
	if len(records) > 0 {
		// One block of bytes items: each one's length, then the record
		body = appendAvroLong(body, int64(len(records)))
		recordsStart := len(body)
		scratch := make([]byte, 0, 2*hint)
		var structs structScratch
		for i := range records {
			var err error
			scratch, err = bi.appendRecordWith(scratch[:0], records[i].record, &structs)
			if err != nil {
				body = appendAvroLong(body, 0)
				message := encodeFailureMessage(err)
				failures = append(failures, encodeFailure{i, message})
				bi.logger().Sugar().Debugf("%d:%s", i, message)
				continue
			}
			body = appendAvroLong(body, int64(len(scratch)))
			body = append(body, scratch...)
		}
		bi.recordSizeHint.Store(int64((len(body) - recordsStart) / len(records)))
	}
	// The end of the list, and the fields after it
	body = append(body, 0)
	body = append(body, bi.requestTail...)
	return body, failures
}

// appendRecord appends a record in Avro binary form as a record of the
// table: a *GenericRecord by its own type, and a map or a struct in the
// table's column order.
func (bi *bulkInserter) appendRecord(dst []byte, record any) ([]byte, error) {
	return bi.appendRecordWith(dst, record, &structScratch{})
}

// structScratch is what encoding a batch's struct records reuses: the
// layout of the last record's type.
type structScratch struct {
	goType reflect.Type
	layout *structLayout
}

// appendRecordWith is appendRecord, reusing scratch for a struct record: a
// struct's columns are written from its fields by name, each converted to
// its column's type and refused if it does not fit (structEncoding).
func (bi *bulkInserter) appendRecordWith(dst []byte, record any, scratch *structScratch) ([]byte, error) {
	switch r := record.(type) {
	case *GenericRecord:
		if r == nil {
			return dst, NewError(KindAvro, encodeFailurePrefix+"record :: null")
		}
		return r.appendAvro(dst)
	case map[string]any:
		return bi.appendMapRecord(dst, r)
	}
	if goType := reflect.TypeOf(record); goType != scratch.goType || scratch.layout == nil {
		layout, err := bi.structLayoutOf(goType)
		if err != nil {
			return dst, err
		}
		scratch.goType, scratch.layout = goType, layout
	}
	return scratch.layout.encoding.appendRecord(dst, reflect.ValueOf(record))
}

// appendMapRecord appends a record given as a map, a column's value by its
// name, a column it lacks taken as null: as a GenericRecord of the table's
// type with each value put by name would be written.
func (bi *bulkInserter) appendMapRecord(dst []byte, record map[string]any) ([]byte, error) {
	start := len(dst)
	t := bi.recordType
	for i, column := range t.columns {
		raw := record[column.name]
		v, ok := ValueOf(raw)
		if !ok {
			return dst[:start], NewError(KindAvro, fmt.Sprintf("%srecord :: value %v (a %T) of column %s is of no type a "+
				"column holds", encodeFailurePrefix, raw, raw, column.name))
		}
		if column.nullable {
			v = fitColumnValue(v, column)
		}
		var err error
		if dst, err = appendColumnValue(dst, column, t.fieldNames[i], v); err != nil {
			return dst[:start], NewError(KindAvro, err.Error())
		}
	}
	return dst, nil
}

// fitColumnValue converts a map's value to its nullable
// column's type where that loses nothing: an int to a long, a long that fits
// to an int, a float to a double. appendColumnValue writes a nullable
// column's value unconverted, as the member of the union its own type names,
// so a Go int would otherwise fail a nullable long column. Other values are
// left to the writer.
func fitColumnValue(v Value, column *Column) Value {
	if !column.nullable || v.kind == ValueNull || v.kind == valueKindOfBase[column.baseType] {
		return v
	}
	switch column.baseType {
	case BaseTypeLong:
		if v.kind == ValueInt {
			return LongValue(v.i)
		}
	case BaseTypeInteger:
		if v.kind == ValueLong && v.i >= math.MinInt32 && v.i <= math.MaxInt32 {
			return IntValue(int32(v.i))
		}
	case BaseTypeDouble:
		if v.kind == ValueFloat {
			return DoubleValue(v.f)
		}
	}
	return v
}

// ============================================================================
// JSON batches
// ============================================================================

// jsonPayload returns a JSON batch: the records' texts as one JSON array.
func jsonPayload(records []queuedRecord) string {
	size := 2
	for i := range records {
		text, _ := jsonRecordText(records[i].record)
		size += len(text) + 1
	}
	var b strings.Builder
	b.Grow(size)
	b.WriteByte('[')
	for i := range records {
		if i > 0 {
			b.WriteByte(',')
		}
		text, _ := jsonRecordText(records[i].record)
		b.WriteString(text)
	}
	b.WriteByte(']')
	return b.String()
}

// insertJSONBatch sends a JSON batch to the /insert/records/json beside a
// rank's insertURL, with the insert options and the table's name in the
// query, and returns the answer's text. It does not fail over.
func (bi *bulkInserter) insertJSONBatch(ctx context.Context, insertURL, payload string) (string, error) {
	keys := make([]string, 0, len(bi.options)+1)
	for key := range bi.options {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	params := make([]queryParam, 0, len(keys)+1)
	replaced := false
	for _, key := range keys {
		value := bi.options[key]
		if key == "table_name" {
			value, replaced = bi.tableName, true
		}
		params = append(params, queryParam{key, value})
	}
	if !replaced {
		params = append(params, queryParam{"table_name", bi.tableName})
	}
	fullURL := strings.TrimRight(insertURL, "/") + endpointURL("/json", params)
	return bi.kinetica.submitJSONRequestRaw(ctx, fullURL, &payload)
}

// The messages for a JSON answer that lacks a field it needs.
const (
	insertAnswerNoStatus = `JSON response has no "status"`
	insertAnswerNoData   = `JSON response has no "data"`
)

// insertAnswerType is the Go type a value of a JSON answer is read as, for
// the message of a value of the wrong type: an integer as int32, int64 or
// *big.Int by its size, any other number as float64, an array as
// []interface {} and an object as map[string]interface {}.
func insertAnswerType(v orderedJSON) string {
	switch v.kind {
	case ojsonBool:
		return "bool"
	case ojsonNumber:
		if !v.isInteger() {
			return "float64"
		}
		n, _ := new(big.Int).SetString(v.s, 10)
		switch {
		case n.IsInt64() && n.Int64() >= math.MinInt32 && n.Int64() <= math.MaxInt32:
			return "int32"
		case n.IsInt64():
			return "int64"
		}
		return "*big.Int"
	case ojsonString:
		return "string"
	case ojsonArray:
		return "[]interface {}"
	case ojsonObject:
		return "map[string]interface {}"
	}
	return "nil"
}

// insertAnswerConversion is the message of a JSON answer's value of Go type
// from where one of Go type to is needed, in the words of Go's failed type
// assertion.
func insertAnswerConversion(from, to string) string {
	return fmt.Sprintf("interface conversion: interface {} is %s, not %s", from, to)
}

// jsonInsertCounts reads the answer to a JSON batch of recordCount records: a
// status of OK, in any case, is success, with the counts in its data; any
// other status fails the batch with the server's message. Every failure is an
// API error, so the batch is not retried.
func jsonInsertCounts(answer string, recordCount int) (inserted, updated int64, err error) {
	response, parseErr := parseOrderedJSON(answer)
	if parseErr != nil {
		return 0, 0, newErrorWithCause(KindAPI, parseErr.Error(), parseErr)
	}
	present := func(object orderedJSON, key string) (orderedJSON, bool) {
		value, ok := object.get(key)
		return value, ok && value.kind != ojsonNull
	}
	status, ok := present(response, "status")
	if !ok {
		return 0, 0, NewError(KindAPI, insertAnswerNoStatus)
	}
	if !strings.EqualFold(status.displayText(), "OK") {
		message := "null"
		if m, ok := response.get("message"); ok {
			message = m.displayText()
		}
		return 0, 0, NewError(KindAPI, fmt.Sprintf("Error inserting <%d> JSON objects: %s", recordCount, message))
	}
	data, ok := present(response, "data")
	switch {
	case !ok:
		return 0, 0, NewError(KindAPI, insertAnswerNoData)
	case data.kind != ojsonObject:
		return 0, 0, NewError(KindAPI, insertAnswerConversion(insertAnswerType(data), "map[string]interface {}"))
	}
	count := func(key string) (int64, error) {
		value, ok := present(data, key)
		switch {
		case !ok:
			return 0, NewError(KindAPI, fmt.Sprintf("JSON response data has no %q", key))
		case insertAnswerType(value) != "int32":
			return 0, NewError(KindAPI, insertAnswerConversion(insertAnswerType(value), "int32"))
		}
		n, _ := strconv.ParseInt(value.s, 10, 32)
		return n, nil
	}
	if inserted, err = count("count_inserted"); err != nil {
		return 0, 0, err
	}
	if updated, err = count("count_updated"); err != nil {
		return 0, 0, err
	}
	return inserted, updated, nil
}

// jsonInsertWarnings returns the batch warnings of a JSON insert's answer:
// the values of the "warning_" keys, in any case, of its data's info map, in
// the answer's order. An answer with no such map has none.
func jsonInsertWarnings(answer string) []string {
	response, err := parseOrderedJSON(answer)
	if err != nil || response.kind != ojsonObject {
		return nil
	}
	data, ok := response.get("data")
	if !ok || data.kind != ojsonObject {
		return nil
	}
	info, ok := data.get("info")
	if !ok || info.kind != ojsonObject {
		return nil
	}
	var warnings []string
	for i, key := range info.keys {
		if strings.HasPrefix(strings.ToLower(key), "warning_") {
			warnings = append(warnings, info.items[i].displayText())
		}
	}
	return warnings
}

// ============================================================================
// Answers and failures
// ============================================================================

// recordError is an error a batch's response reported for one of its
// records.
type recordError struct {
	index   int
	message string
}

// recordErrorsFromInfo splits an insert's info map into its record errors,
// in record order, and its warnings: keys starting "error_" and "warning_",
// in any case. The records of
// the batch that did not encode are among the errors, the client's message
// replacing the server's for the record it sent empty. Warnings are in the
// order of their keys.
//
// An "error_" key whose rest is not an index of the batch fails the batch:
// with a "For input string" message for text that is not a number, and with
// Go's runtime words for an index out of range.
func recordErrorsFromInfo(info map[string]string, failures []encodeFailure, recordCount int) (errs []recordError, warnings []string, err error) {
	keys := make([]string, 0, len(info))
	for key := range info {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	byIndex := map[int]string{}
	for _, key := range keys {
		lower := strings.ToLower(key)
		switch {
		case strings.HasPrefix(lower, "error_"):
			text := key[len("error_"):]
			index, ok := parseInt32Text(text)
			if !ok {
				return nil, nil, NewError(KindAPI, fmt.Sprintf("For input string: %q", text))
			}
			if index < 0 || index >= recordCount {
				return nil, nil, NewError(KindAPI, fmt.Sprintf("index out of range [%d] with length %d", index, recordCount))
			}
			byIndex[index] = info[key]
		case strings.HasPrefix(lower, "warning_"):
			warnings = append(warnings, info[key])
		}
	}
	for _, failure := range failures {
		byIndex[failure.index] = failure.message
	}
	indices := make([]int, 0, len(byIndex))
	for index := range byIndex {
		indices = append(indices, index)
	}
	sort.Ints(indices)
	for _, index := range indices {
		errs = append(errs, recordError{index, byIndex[index]})
	}
	return errs, warnings, nil
}

// parseInt32Text parses text as a record's index: an optional sign and
// ASCII digits, within an int32's range.
func parseInt32Text(text string) (int, bool) {
	digits := strings.TrimPrefix(strings.TrimPrefix(text, "+"), "-")
	if digits == "" || len(text)-len(digits) > 1 {
		return 0, false
	}
	for _, c := range digits {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	n, err := strconv.ParseInt(text, 10, 32)
	if err != nil {
		return 0, false
	}
	return int(n), true
}

// isBulkConnectionError reports whether a batch's failure is retried, and
// can trigger a failover: a server exit or a connection failure. An HTTP
// (submit) failure is not, as the server may have applied the batch.
func isBulkConnectionError(err error) bool {
	switch KindOf(err) {
	case KindConnection, KindExit:
		return true
	}
	return false
}

// describeFailure describes a failure in a message that reports it: the
// error's own text, its kind before its message. A caused error is described
// by its cause.
func describeFailure(err error) string {
	if KindOf(err) == KindCaused {
		if cause := errorCause(err); cause != nil {
			return describeFailure(cause)
		}
	}
	return err.Error()
}

// errorCause returns the cause of the outermost *Error in err's chain.
func errorCause(err error) error {
	for err != nil {
		if e, ok := err.(*Error); ok {
			return e.Cause
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return nil
		}
		err = u.Unwrap()
	}
	return nil
}

// originalCauses is the account of why a batch's worker failed, added to the
// message of a batch that gives up, for the one worker the batch went to.
func originalCauses(workerURL string, err error) string {
	return "[ worker URL " + workerURL + ": " + describeFailure(err) + ";  ]"
}
