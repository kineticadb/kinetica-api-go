package kinetica

// Encoding and decoding batches of records of a Go type: *GenericRecord, or
// a struct whose fields are columns (see NewTypeFromStruct).

import (
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"sync"
)

// parallelThreshold is the number of records from which a batch is encoded
// or decoded on several goroutines, in contiguous partitions, keeping the
// records' order.
const parallelThreshold = 500

// partitionBounds returns partition i of n items split into parts
// contiguous partitions, the first n%parts of them one item longer.
func partitionBounds(n, parts, i int) (int, int) {
	size, extras := n/parts, n%parts
	start := i*size + min(i, extras)
	end := start + size
	if i < extras {
		end++
	}
	return start, end
}

// forEachPartitioned calls f for each index of [0, n): in order when n is
// below parallelThreshold, and otherwise on GOMAXPROCS goroutines, each
// taking a contiguous partition in order.
func forEachPartitioned(n int, f func(i int)) {
	parts := runtime.GOMAXPROCS(0)
	if n < parallelThreshold || parts < 2 {
		for i := 0; i < n; i++ {
			f(i)
		}
		return
	}
	var wg sync.WaitGroup
	for p := 0; p < parts; p++ {
		start, end := partitionBounds(n, parts, p)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := start; i < end; i++ {
				f(i)
			}
		}()
	}
	wg.Wait()
}

// decodeAll decodes each of data with decode, failing with the error of the
// first record (by index) that fails.
func decodeAll[T any](data [][]byte, decode func([]byte) (T, error)) ([]T, error) {
	result := make([]T, len(data))
	errs := make([]error, len(data))
	forEachPartitioned(len(data), func(i int) {
		result[i], errs[i] = decode(data[i])
	})
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	return result, nil
}

// recordKindOf tells how records of Go type T are encoded and decoded: as
// *GenericRecord, or by the struct plan of T (a struct or a pointer to one).
func recordKindOf[T any]() (generic bool, plan *structPlan, err error) {
	var zero T
	if _, ok := any(zero).(*GenericRecord); ok {
		return true, nil, nil
	}
	plan, err = structPlanOf(reflect.TypeOf((*T)(nil)).Elem())
	return false, plan, err
}

// decodeRecords decodes records of t into values of T: *GenericRecord as
// DecodeGenericRecords does, and a struct by setting each field from the
// column bound to it (structPlan.bind). Failures read "Could not decode
// object: ..." or "Column x has no match in T.".
func decodeRecords[T any](t *Type, data [][]byte) ([]T, error) {
	if t == nil {
		return nil, decodeFailure("no record type given")
	}
	generic, plan, err := recordKindOf[T]()
	if err != nil {
		return nil, decodeFailure(err.Error())
	}
	if generic {
		return decodeAll(data, func(b []byte) (T, error) {
			record, err := DecodeGenericRecord(t, b)
			if err != nil {
				var zero T
				return zero, err
			}
			return any(record).(T), nil
		})
	}
	binding, err := plan.bind(t)
	if err != nil {
		return nil, err
	}
	return decodeAll(data, func(b []byte) (T, error) {
		var item T
		record, err := DecodeGenericRecord(t, b)
		if err == nil {
			err = binding.set(reflect.ValueOf(&item).Elem(), record.values)
		}
		return item, err
	})
}

// decodeRecordLists decodes lists of records, all of t.
func decodeRecordLists[T any](t *Type, lists [][][]byte) ([][]T, error) {
	result := make([][]T, len(lists))
	for i, list := range lists {
		records, err := decodeRecords[T](t, list)
		if err != nil {
			return nil, err
		}
		result[i] = records
	}
	return result, nil
}

// encodeRecordsForRequest encodes records for a data endpoint: all by the
// type of the first, written by position, and a record that does not encode
// as an empty buffer for the server to report, logged at debug level as
// "<index>:<message>". It fails only for records of a Go type it cannot
// encode.
func encodeRecordsForRequest[T any](kinetica *Kinetica, data []T) ([][]byte, error) {
	encoded, failures, err := encodeRecordList(data)
	if err != nil {
		return nil, err
	}
	for i, failure := range failures {
		if failure != nil {
			kinetica.Logger().Debug(fmt.Sprintf("%d:%s", i, encodeFailureMessage(failure)))
		}
	}
	return encoded, nil
}

// encodeRecordList encodes a list of records: all by the type of the first,
// written by position, a record that does not encode as an empty buffer, its
// failure at its index. It fails only for records of a Go type it cannot
// encode.
func encodeRecordList[T any](data []T) ([][]byte, []error, error) {
	if len(data) == 0 {
		return [][]byte{}, nil, nil
	}
	encode, err := recordEncoder(data)
	if err != nil {
		return nil, nil, err
	}
	encoded, failures := encodeEach(len(data), encode)
	return encoded, failures, nil
}

// encodeEach encodes n records with encode: a record that does not encode
// is an empty buffer, its failure at its index.
func encodeEach(n int, encode func(i int) ([]byte, error)) ([][]byte, []error) {
	encoded := make([][]byte, n)
	failures := make([]error, n)
	forEachPartitioned(n, func(i int) {
		encoded[i], failures[i] = encode(i)
		if failures[i] != nil {
			encoded[i] = []byte{}
		}
	})
	return encoded, failures
}

// encodeFailuresError is the error of the records that did not encode: each
// by its index, with its message, one per line; nil if every record encoded.
func encodeFailuresError(failures []error) error {
	var messages []string
	for i, failure := range failures {
		if failure != nil {
			messages = append(messages, fmt.Sprintf("%d:%s", i, encodeFailureMessage(failure)))
		}
	}
	if len(messages) == 0 {
		return nil
	}
	return NewError(KindAvro, strings.Join(messages, "\n"))
}

// EncodeRecords returns the Avro binary forms of records: *GenericRecord
// values all by the type of the first, written by position; struct values
// by the struct's type (see NewTypeFromStruct), so a struct's fields must
// be the table's columns, in order and of their types
// (EncodeRecordsWithType writes them by column name instead). The forms are
// what an ExecuteSqlRequest's Data, or a request's list of records, takes.
//
// A record that cannot be encoded is an empty buffer in the result, for the
// server to refuse; the error then names each such record by its index,
// with its message, "<index>:Could not encode object: ...", one per line.
// Records of a Go type that cannot be encoded fail with no result.
func EncodeRecords[T any](records []T) ([][]byte, error) {
	encoded, failures, err := encodeRecordList(records)
	if err != nil {
		return nil, err
	}
	if err := encodeFailuresError(failures); err != nil {
		return encoded, err
	}
	return encoded, nil
}

// EncodeRecordsWithType returns the Avro binary forms of records as records
// of recordType, a table's type say: what a request's list of records takes
// when the table's columns are not the struct's fields in order.
//
// Each column of a struct record is written from the field of its name, as
// records are decoded: the field of the column's exact name, else the first
// whose name is the same in another case, else the one named after the
// column's Avro field. The fields may be in any order. A number is
// converted to its column's type, and a value that does not fit fails its
// record, never wrapping around: a whole number beyond an int column's
// range, a floating point number beyond an int or long column's once its
// fraction is dropped (or a NaN), a finite float64 beyond a float column's.
// A bool is 1 or 0; a nil pointer is null. A column no field matches fails
// the call with no result ("Column x has no match in T."), a nullable
// column included; a field no column matches is not written.
//
// *GenericRecord values are written as records of recordType by position.
//
// A record that cannot be encoded is an empty buffer in the result, and the
// error names each such record, as EncodeRecords does.
func EncodeRecordsWithType[T any](recordType *Type, records []T) ([][]byte, error) {
	if recordType == nil {
		return nil, NewError(KindAPI, encodeFailurePrefix+"no record type given")
	}
	if len(records) == 0 {
		return [][]byte{}, nil
	}
	generic, plan, err := recordKindOf[T]()
	if err != nil {
		return nil, NewError(KindAPI, encodeFailurePrefix+err.Error())
	}
	var encode func(i int) ([]byte, error)
	if generic {
		encode = func(i int) ([]byte, error) {
			record := any(records[i]).(*GenericRecord)
			if record == nil {
				return nil, NewError(KindAvro, encodeFailurePrefix+"record :: null")
			}
			return appendRecordValues(nil, recordType, record.values)
		}
	} else {
		encoding, err := plan.encoding(recordType)
		if err != nil {
			return nil, err
		}
		encode = func(i int) ([]byte, error) {
			return encoding.appendRecord(nil, reflect.ValueOf(&records[i]).Elem())
		}
	}
	encoded, failures := encodeEach(len(records), encode)
	if err := encodeFailuresError(failures); err != nil {
		return encoded, err
	}
	return encoded, nil
}

// EncodeGenericRecords returns the Avro binary forms of records, all by the
// type of the first: EncodeRecords for GenericRecords.
func EncodeGenericRecords(records []*GenericRecord) ([][]byte, error) {
	return EncodeRecords(records)
}

// EncodeGenericRecord returns the Avro binary form of a record, by its own
// type. A record that cannot be encoded fails with a message naming a
// value's Go type: "Could not encode object: value q (a string) cannot be
// cast to expected type int at type_name.i", or "Could not encode object:
// null value for (non-nullable) int at type_name.i"; for a value a nullable
// column's union refuses, the union failure's own message, with no prefix,
// "Not in union [\"string\",\"null\"]: 5 (field=s)".
func EncodeGenericRecord(record *GenericRecord) ([]byte, error) {
	if record == nil {
		return nil, NewError(KindAvro, encodeFailurePrefix+"null")
	}
	encoded, err := record.appendAvro(nil)
	if err != nil {
		message := strings.TrimPrefix(encodeFailureMessage(err), encodeFailurePrefix)
		message = strings.TrimPrefix(message, "record :: ")
		if rest, ok := strings.CutPrefix(message, "Field has incorrect data type in record :: "); ok {
			if strings.HasPrefix(rest, "Not in union ") {
				return nil, NewError(KindAvro, rest)
			}
			message = rest
		}
		return nil, NewError(KindAvro, encodeFailurePrefix+message)
	}
	return encoded, nil
}

// recordEncoder returns the function that encodes record i of data by the
// type of the first, failing only for a Go type it cannot encode.
func recordEncoder[T any](data []T) (func(i int) ([]byte, error), error) {
	generic, plan, err := recordKindOf[T]()
	if err != nil {
		return nil, NewError(KindAPI, encodeFailurePrefix+err.Error())
	}
	if generic {
		first := any(data[0]).(*GenericRecord)
		if first == nil {
			return nil, NewError(KindAPI, encodeFailurePrefix+"the first record is nil")
		}
		return func(i int) ([]byte, error) {
			record := any(data[i]).(*GenericRecord)
			if record == nil {
				return nil, NewError(KindAvro, encodeFailurePrefix+"record :: null")
			}
			return appendRecordValues(nil, first.recordType, record.values)
		}, nil
	}
	t, err := plan.recordType()
	if err != nil {
		return nil, NewError(KindAPI, encodeFailurePrefix+err.Error())
	}
	return func(i int) ([]byte, error) {
		values, err := plan.values(reflect.ValueOf(&data[i]).Elem())
		if err != nil {
			return nil, err
		}
		return appendRecordValues(nil, t, values)
	}, nil
}

// appendRecordValues appends values in Avro binary form as a record of t,
// by position. Too few values fail with Go's index wording for the first one
// missing.
func appendRecordValues(dst []byte, t *Type, values []Value) ([]byte, error) {
	if len(values) < len(t.columns) {
		return dst, NewError(KindAvro, fmt.Sprintf("%srecord :: index out of range [%d] with length %d",
			encodeFailurePrefix, len(values), len(values)))
	}
	record := GenericRecord{recordType: t, values: values}
	return record.appendAvro(dst)
}
