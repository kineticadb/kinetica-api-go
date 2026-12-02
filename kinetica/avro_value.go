package kinetica

// Avro binary data read against a schema known only at runtime, one that
// comes from the server, such as a table's type or a dynamic (column-wise)
// response. The schema is read by the parser in avro_schema.go.
//
// hamba/avro is not used here: it refuses column names Kinetica allows, and
// unwraps unions differently inside and outside arrays.

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"unicode/utf8"
)

// decodeFailure reports a record that could not be read.
func decodeFailure(detail string) error {
	return NewError(KindAPI, "Could not decode object: "+detail)
}

// errEndOfData is the failure to read past the end of the data, which has
// no message in Avro.
var errEndOfData = errors.New("unexpected end of data")

// readFailure reports a failure of the reader: the end of the data as the
// bare "Could not decode object", anything else with its message.
func readFailure(err error) error {
	if errors.Is(err, errEndOfData) {
		return NewError(KindAPI, "Could not decode object")
	}
	return decodeFailure(err.Error())
}

// avroReader reads Avro binary values from data.
type avroReader struct {
	data []byte
	pos  int
}

func (r *avroReader) take(n int) ([]byte, error) {
	if n < 0 || n > len(r.data)-r.pos {
		return nil, errEndOfData
	}
	b := r.data[r.pos : r.pos+n]
	r.pos += n
	return b, nil
}

// readVarint reads a variable-length integer of at most maxBytes bytes, as
// the Avro decoder reads an int (5) or a long (10): a last byte that
// still has its continuation bit set fails with invalid, which Avro reports
// before finding that the data has ended, as it reads the bytes beyond the
// end as zeros.
func (r *avroReader) readVarint(maxBytes int, invalid string) (uint64, error) {
	var value uint64
	for i := 0; i < maxBytes; i++ {
		var b byte
		if r.pos < len(r.data) {
			b = r.data[r.pos]
		}
		r.pos++
		value |= uint64(b&0x7f) << (7 * i)
		if b&0x80 == 0 {
			if r.pos > len(r.data) {
				return 0, errEndOfData
			}
			return value, nil
		}
	}
	return 0, errors.New(invalid)
}

// readLong reads a zig-zag variable-length long. As in Avro, a tenth byte
// gives only its lowest bit.
func (r *avroReader) readLong() (int64, error) {
	value, err := r.readVarint(10, "Invalid long encoding")
	if err != nil {
		return 0, err
	}
	return int64(value>>1) ^ -int64(value&1), nil
}

// readInt reads a zig-zag variable-length int. Avro keeps the low 32 bits of
// a five-byte int beyond the int range; such an int is refused here.
func (r *avroReader) readInt() (int32, error) {
	value, err := r.readVarint(5, "Invalid int encoding")
	if err != nil {
		return 0, err
	}
	if value > math.MaxUint32 {
		return 0, errors.New("Invalid int encoding")
	}
	return int32(uint32(value>>1) ^ -uint32(value&1)), nil
}

func (r *avroReader) readLength() (int, error) {
	n, err := r.readLong()
	if err != nil {
		return 0, err
	}
	if n < 0 {
		return 0, fmt.Errorf("negative length %d", n)
	}
	if n > int64(len(r.data)-r.pos) {
		return 0, errEndOfData
	}
	return int(n), nil
}

// readBytes reads a length and that many bytes, copied.
func (r *avroReader) readBytes() ([]byte, error) {
	n, err := r.readLength()
	if err != nil {
		return nil, err
	}
	b, err := r.take(n)
	if err != nil {
		return nil, err
	}
	return append([]byte(nil), b...), nil
}

// readString reads a string: bytes that are not UTF-8 are read as
// replacement characters, not refused.
func (r *avroReader) readString() (string, error) {
	n, err := r.readLength()
	if err != nil {
		return "", err
	}
	b, err := r.take(n)
	if err != nil {
		return "", err
	}
	return lossyUTF8String(b), nil
}

func (r *avroReader) readFloat() (float32, error) {
	b, err := r.take(4)
	if err != nil {
		return 0, err
	}
	return math.Float32frombits(binary.LittleEndian.Uint32(b)), nil
}

func (r *avroReader) readDouble() (float64, error) {
	b, err := r.take(8)
	if err != nil {
		return 0, err
	}
	return math.Float64frombits(binary.LittleEndian.Uint64(b)), nil
}

// readBoolean reads a boolean as Avro does: true for a 1, false for any
// other byte.
func (r *avroReader) readBoolean() (bool, error) {
	b, err := r.take(1)
	if err != nil {
		return false, err
	}
	return b[0] == 1, nil
}

// readBlockCount reads the item count of the next block of an array or map,
// 0 at the end. A negative count is followed by the block's size in bytes,
// unused here.
func (r *avroReader) readBlockCount() (int64, error) {
	count, err := r.readLong()
	if err != nil {
		return 0, err
	}
	if count < 0 {
		if _, err := r.readLong(); err != nil {
			return 0, err
		}
		if count == math.MinInt64 {
			return 0, fmt.Errorf("block too large")
		}
		count = -count
	}
	return count, nil
}

// lossyUTF8String decodes UTF-8 bytes: each maximal ill-formed subsequence
// becomes one U+FFFD, except that ED with any continuation byte is taken as
// the start of a three-byte sequence, as the JDK's UTF-8 decoder takes it,
// so that a surrogate encoded in three bytes (as CESU-8 writes one) is a
// single malformed sequence, one U+FFFD.
func lossyUTF8String(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	out := make([]rune, 0, len(b))
	for i := 0; i < len(b); {
		if r, size := utf8.DecodeRune(b[i:]); r != utf8.RuneError || size > 1 {
			out = append(out, r)
			i += size
			continue
		}
		// The longest prefix of a well-formed sequence starting at i
		lead := b[i]
		need, low, high := 0, byte(0x80), byte(0xBF)
		switch {
		case lead >= 0xC2 && lead <= 0xDF:
			need = 1
		case lead == 0xE0:
			need, low = 2, 0xA0
		case lead >= 0xE1 && lead <= 0xEF:
			need = 2
		case lead == 0xF0:
			need, low = 3, 0x90
		case lead >= 0xF1 && lead <= 0xF3:
			need = 3
		case lead == 0xF4:
			need, high = 3, 0x8F
		}
		size := 1
		for k := 0; k < need && i+size < len(b); k++ {
			c := b[i+size]
			if k == 0 && (c < low || c > high) || k > 0 && (c < 0x80 || c > 0xBF) {
				break
			}
			size++
		}
		out = append(out, utf8.RuneError)
		i += size
	}
	return string(out)
}

// avroKind is what an Avro schema node reads.
type avroKind uint8

const (
	avroNull avroKind = iota
	avroBoolean
	avroInt
	avroLong
	avroFloat
	avroDouble
	avroBytes
	avroString
	avroArray
	avroMap
	avroRecord
	avroUnion
	avroEnum
	avroFixed
	// avroRef is a reference to a named type defined after it, which ref
	// points to once the schema is read.
	avroRef
)

// avroNode is an Avro schema, read by parseAvroSchema, compiled for
// reading data.
type avroNode struct {
	kind avroKind
	// name is a named type's full name, or the name an avroRef refers to.
	name string
	// items is an array's item schema, or a map's value schema.
	items *avroNode
	// children are a record's field schemas, or a union's branches.
	children []*avroNode
	// fieldNames are a record's field names; fieldDefaults their defaults as
	// JSON, where hasDefault reports one.
	fieldNames    []string
	fieldDefaults []any
	hasDefault    []bool
	// symbols are an enum's symbols; size is a fixed's size.
	symbols []string
	size    int
	// ref is the named type an avroRef refers to.
	ref *avroNode
}

// resolved returns the node an avroRef refers to, and any other node
// itself.
func (n *avroNode) resolved() *avroNode {
	for n.kind == avroRef && n.ref != nil {
		n = n.ref
	}
	return n
}

// avroDatum is a value read against a runtime schema: a primitive, whose
// value a boolean gives as an Int of 0 or 1, an enum as its symbol and a
// fixed as bytes, or an array, a map or a record, with its items, values or
// fields.
type avroDatum struct {
	value    Value
	compound avroKind
	items    []avroDatum
}

// recordValue is what a record holds for a datum: a boolean as an Int, and
// an array, a map or a record as null.
func (d *avroDatum) recordValue() Value {
	if d.compound != 0 {
		return Value{}
	}
	return d.value
}

// read reads one value of node.
func (r *avroReader) read(node *avroNode) (avroDatum, error) {
	node = node.resolved()
	switch node.kind {
	case avroNull:
		return avroDatum{}, nil
	case avroBoolean:
		b, err := r.readBoolean()
		return avroDatum{value: BoolValue(b)}, err
	case avroInt:
		v, err := r.readInt()
		return avroDatum{value: IntValue(v)}, err
	case avroLong:
		v, err := r.readLong()
		return avroDatum{value: LongValue(v)}, err
	case avroFloat:
		v, err := r.readFloat()
		return avroDatum{value: FloatValue(v)}, err
	case avroDouble:
		v, err := r.readDouble()
		return avroDatum{value: DoubleValue(v)}, err
	case avroBytes:
		v, err := r.readBytes()
		return avroDatum{value: BytesValue(v)}, err
	case avroString:
		v, err := r.readString()
		return avroDatum{value: StringValue(v)}, err
	case avroArray, avroMap:
		datum := avroDatum{compound: node.kind}
		for {
			count, err := r.readBlockCount()
			if err != nil {
				return datum, err
			}
			if count == 0 {
				return datum, nil
			}
			for ; count > 0; count-- {
				if node.kind == avroMap {
					if _, err := r.readString(); err != nil {
						return datum, err
					}
				}
				item, err := r.read(node.items)
				if err != nil {
					return datum, err
				}
				datum.items = append(datum.items, item)
			}
		}
	case avroRecord:
		datum := avroDatum{compound: avroRecord, items: make([]avroDatum, 0, len(node.children))}
		for _, field := range node.children {
			item, err := r.read(field)
			if err != nil {
				return datum, err
			}
			datum.items = append(datum.items, item)
		}
		return datum, nil
	case avroUnion:
		index, err := r.readInt()
		if err != nil {
			return avroDatum{}, err
		}
		if index < 0 || int(index) >= len(node.children) {
			return avroDatum{}, fmt.Errorf("union branch %d out of range", index)
		}
		return r.read(node.children[index])
	case avroEnum:
		index, err := r.readInt()
		if err != nil {
			return avroDatum{}, err
		}
		if index < 0 || int(index) >= len(node.symbols) {
			return avroDatum{}, fmt.Errorf("enum symbol %d out of range", index)
		}
		return avroDatum{value: StringValue(node.symbols[index])}, nil
	case avroFixed:
		b, err := r.take(node.size)
		if err != nil {
			return avroDatum{}, err
		}
		return avroDatum{value: BytesValue(append([]byte(nil), b...))}, nil
	}
	return avroDatum{}, fmt.Errorf("undefined schema %s", node.name)
}

// decodeAvroDatum reads one value of schema from the start of data;
// anything after it is ignored, as Avro's reader ignores it.
func decodeAvroDatum(schema *avroNode, data []byte) (avroDatum, error) {
	r := &avroReader{data: data}
	datum, err := r.read(schema)
	if err != nil {
		return avroDatum{}, readFailure(err)
	}
	return datum, nil
}
