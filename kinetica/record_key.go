package kinetica

import (
	"encoding/binary"
	"fmt"
	"math"
	"math/big"
	"regexp"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/spaolacci/murmur3"
)

// minSupportedYear and maxSupportedYear bound the years the server can encode
// into a shard key. A date, datetime or timestamp outside them is encoded as
// zero and makes the key invalid; it is also what a column with the
// init_with_now property is given, so the server substitutes its own value.
const (
	minSupportedYear = 1000
	maxSupportedYear = 2900
)

// shardKeyHashSeed is the MurmurHash3 seed for a key's routing hash and for
// the hash a string value is keyed by.
const shardKeyHashSeed = 10

// decimal8MaxPrecision is the largest precision of an 8-byte decimal: a
// decimal column of up to this precision is keyed in 8 bytes, a wider one in
// 12.
const decimal8MaxPrecision = 18

// The patterns that the text of a date, datetime, time, IPv4 or UUID key
// value must match. Each must match the whole text, and a digit is an ASCII
// digit only.
var (
	dateRegex     = regexp.MustCompile(`^([0-9]{4})-([0-9]{2})-([0-9]{2})$`)
	dateTimeRegex = regexp.MustCompile(`^([0-9]{4})-([0-9]{2})-([0-9]{2}) ([0-9]{1,2}):([0-9]{2}):([0-9]{2})(?:\.([0-9]{3}))?$`)
	timeRegex     = regexp.MustCompile(`^([0-9]{1,2}):([0-9]{2}):([0-9]{2})(?:\.([0-9]{3}))?$`)
	ipv4Regex     = regexp.MustCompile(`^([0-9]{1,3})\.([0-9]{1,3})\.([0-9]{1,3})\.([0-9]{1,3})$`)
	// Each dash is optional, so a dashless UUID is accepted, and the final
	// group of 12 is captured as 4 + 8, which is how it is packed.
	uuidRegex = regexp.MustCompile(`^([0-9a-fA-F]{8})-?([0-9a-fA-F]{4})-?([0-9a-fA-F]{4})-?([0-9a-fA-F]{4})-?([0-9a-fA-F]{4})([0-9a-fA-F]{8})$`)
)

// RecordKey is the shard key of one record, encoded so that the record goes
// to the rank the server shards it to: each key column's value is appended in
// its column's encoding, the bytes are hashed with MurmurHash3, and the hash
// selects an entry of the table's routing table.
//
// A value that does not parse as its type is encoded as zeros and, unless it
// is a decimal, makes the key invalid (IsValid), as it may be a placeholder
// for a column the server fills in. A malformed UUID also records why
// (InvalidReason), which a key lookup reports. A value the key refuses, such
// as an unsigned long that is not one, is recorded as the key's error (Err),
// and the key must not be used.
type RecordKey struct {
	buf           []byte
	routingHash   uint64
	isValid       bool
	invalidReason string
	err           error
}

// NewRecordKey returns an empty key with room for size bytes, the sum of the
// encoded sizes of the key columns.
func NewRecordKey(size int) *RecordKey {
	return &RecordKey{
		buf:     make([]byte, 0, max(size, 0)),
		isValid: true,
	}
}

// Bytes returns the encoded key. The slice is the key's own and must not be
// modified.
func (rk *RecordKey) Bytes() []byte {
	return rk.buf
}

// RoutingHash returns the hash that selects the shard, set by ComputeHashes:
// the low 64 bits of the 128-bit MurmurHash3 of the key's bytes.
func (rk *RecordKey) RoutingHash() uint64 {
	return rk.routingHash
}

// IsValid reports whether every value encoded into the key was usable.
func (rk *RecordKey) IsValid() bool {
	return rk.isValid
}

// InvalidReason returns why the key is unusable when that is worth reporting,
// or "". Only a malformed UUID gives a reason: other unparseable values may
// be deliberate placeholders an ingest has to tolerate, while a lookup given
// a malformed UUID reports it.
func (rk *RecordKey) InvalidReason() string {
	return rk.invalidReason
}

// Err returns the error of the first value the key refused, or nil: an
// unsigned long that is not one, or a decimal column whose precision or scale
// is impossible. The value is encoded as zeros so the key
// keeps its size, but the key must not be routed on.
func (rk *RecordKey) Err() error {
	return rk.err
}

// markInvalid flags the key as unusable, keeping the first reason given, as
// it is the one closest to the actual problem.
func (rk *RecordKey) markInvalid(reason string) {
	rk.isValid = false
	if rk.invalidReason == "" {
		rk.invalidReason = reason
	}
}

// fail records err as the key's error, keeping the first one, and flags the
// key as unusable.
func (rk *RecordKey) fail(err error) {
	rk.isValid = false
	if rk.err == nil {
		rk.err = err
	}
}

// Route returns the rank the key routes to by routingTable, less one (so the
// index of a worker rank among ranks 1..n, and -1 for rank 0), or 0 for an
// empty table. The entry is picked by the signed routing hash modulo the
// table's length, made non-negative.
func (rk *RecordKey) Route(routingTable []int32) int {
	if len(routingTable) == 0 {
		return 0
	}
	index := int64(rk.routingHash) % int64(len(routingTable))
	if index < 0 {
		index = -index
	}
	return int(routingTable[index]) - 1
}

// ComputeHashes sets the routing hash from the key's bytes; call it once all
// the values have been added.
func (rk *RecordKey) ComputeHashes() {
	rk.routingHash, _ = murmur3.Sum128WithSeed(rk.buf, shardKeyHashSeed)
}

// AddNull adds a null of a type whose encoding is width bytes wide: that many
// zero bytes, for a null of any type.
// A null string is a zero long, not the hash of "".
func (rk *RecordKey) AddNull(width int) {
	if width > 0 {
		rk.buf = append(rk.buf, make([]byte, width)...)
	}
}

// AddInt adds an int (4 bytes, little-endian).
func (rk *RecordKey) AddInt(val int32) {
	rk.buf = binary.LittleEndian.AppendUint32(rk.buf, uint32(val))
}

// AddLong adds a long (8 bytes, little-endian).
func (rk *RecordKey) AddLong(val int64) {
	rk.buf = binary.LittleEndian.AppendUint64(rk.buf, uint64(val))
}

// AddFloat adds a float (4 bytes, little-endian). -0.0 is keyed as +0.0 and
// every NaN as the one NaN 0x7fc00000, as the server keys them: two
// values that compare equal must produce the same bytes.
func (rk *RecordKey) AddFloat(val float32) {
	rk.buf = binary.LittleEndian.AppendUint32(rk.buf, math.Float32bits(canonicalKeyFloat32(val)))
}

// AddDouble adds a double (8 bytes, little-endian). -0.0 is keyed as +0.0 and
// every NaN as the one NaN 0x7ff8000000000000; note that Go's math.NaN() is
// a different NaN.
func (rk *RecordKey) AddDouble(val float64) {
	rk.buf = binary.LittleEndian.AppendUint64(rk.buf, math.Float64bits(canonicalKeyFloat64(val)))
}

// canonicalKeyFloat64 maps every encoding of a value to one: -0.0 to +0.0 and
// every NaN to 0x7ff8000000000000. Infinities are kept.
func canonicalKeyFloat64(val float64) float64 {
	if val == 0 {
		return 0
	}
	if val != val {
		return math.Float64frombits(0x7ff8000000000000)
	}
	return val
}

// canonicalKeyFloat32 is the float32 counterpart of canonicalKeyFloat64, with
// the NaN 0x7fc00000.
func canonicalKeyFloat32(val float32) float32 {
	if val == 0 {
		return 0
	}
	if val != val {
		return math.Float32frombits(0x7fc00000)
	}
	return val
}

// AddBoolean adds a boolean (1 byte: 1 for true, 0 for false).
func (rk *RecordKey) AddBoolean(val bool) {
	if val {
		rk.buf = append(rk.buf, 1)
	} else {
		rk.buf = append(rk.buf, 0)
	}
}

// AddInt8 adds an int8 (1 byte).
func (rk *RecordKey) AddInt8(val int8) {
	rk.buf = append(rk.buf, byte(val))
}

// AddInt16 adds an int16 (2 bytes, little-endian).
func (rk *RecordKey) AddInt16(val int16) {
	rk.buf = binary.LittleEndian.AppendUint16(rk.buf, uint16(val))
}

// AddChar adds a charN value (length bytes): its UTF-8 bytes cut to the first
// length, preceded by zeros up to length, and written in reverse order.
func (rk *RecordKey) AddChar(val string, length int) {
	count := min(len(val), max(length, 0))
	rk.AddNull(length - count)
	for i := count - 1; i >= 0; i-- {
		rk.buf = append(rk.buf, val[i])
	}
}

// AddString adds a string, or any other value keyed by its text (8 bytes):
// the low 64 bits of the 128-bit MurmurHash3 of its UTF-8 bytes.
func (rk *RecordKey) AddString(val string) {
	h1, _ := murmur3.Sum128WithSeed([]byte(val), shardKeyHashSeed)
	rk.AddLong(int64(h1))
}

// AddDate adds a date given as "YYYY-MM-DD" (4 bytes): year-1900, month, day,
// day of year and day of week (Sunday is 1), bit-packed.
//
// The date is lenient: the month and day are packed as given, while the day
// of year and day of week come from the date they roll over to (2020-02-30 is
// 2020-03-01). Text that does not match the pattern, or a year outside
// 1000-2900, is encoded as zero and makes the key invalid.
func (rk *RecordKey) AddDate(val string) {
	m := dateRegex.FindStringSubmatch(val)
	if m == nil {
		rk.addInvalid(4)
		return
	}
	year, month, day := atoiDigits(m[1]), atoiDigits(m[2]), atoiDigits(m[3])
	if year < minSupportedYear || year > maxSupportedYear {
		rk.addInvalid(4)
		return
	}
	date := time.Date(year, time.Month(month), day, 0, 0, 0, 0, time.UTC)
	rk.AddInt(int32((year-1900)<<21 | month<<17 | day<<12 | date.YearDay()<<3 | (int(date.Weekday()) + 1)))
}

// AddDateTime adds a datetime given as "YYYY-MM-DD HH:MM:SS[.mmm]" (8 bytes),
// with a one- or two-digit hour and exactly three millisecond digits:
// year-1900, month, day, hour, minute, second, millisecond, day of year and
// day of week, bit-packed.
//
// Every field is lenient: it is packed as given, while the day of year and
// day of week come from the moment it rolls over to (25:00:00 is the next
// day). Text that does not match the pattern, or a year outside 1000-2900, is
// encoded as zero and makes the key invalid.
func (rk *RecordKey) AddDateTime(val string) {
	m := dateTimeRegex.FindStringSubmatch(val)
	if m == nil {
		rk.addInvalid(8)
		return
	}
	year, month, day := atoiDigits(m[1]), atoiDigits(m[2]), atoiDigits(m[3])
	hour, minute, second := atoiDigits(m[4]), atoiDigits(m[5]), atoiDigits(m[6])
	millisecond := atoiDigits(m[7])
	if year < minSupportedYear || year > maxSupportedYear {
		rk.addInvalid(8)
		return
	}
	moment := time.Date(year, time.Month(month), day, hour, minute, second, 0, time.UTC)
	rk.AddLong(packDateTime(year, month, day, hour, minute, second, millisecond, moment.YearDay(), int(moment.Weekday())+1))
}

// AddTime adds a time of day given as "HH:MM:SS[.mmm]" (4 bytes), with a one-
// or two-digit hour and exactly three millisecond digits: hour, minute,
// second and millisecond, bit-packed. Text that does not match the pattern,
// or an hour above 23 or a minute or second above 59, is encoded as zero and
// makes the key invalid.
func (rk *RecordKey) AddTime(val string) {
	m := timeRegex.FindStringSubmatch(val)
	if m == nil {
		rk.addInvalid(4)
		return
	}
	hour, minute, second := atoiDigits(m[1]), atoiDigits(m[2]), atoiDigits(m[3])
	millisecond := atoiDigits(m[4])
	if hour > 23 || minute > 59 || second > 59 {
		rk.addInvalid(4)
		return
	}
	rk.AddInt(int32(hour<<26 | minute<<20 | second<<14 | millisecond<<4))
}

// AddTimestamp adds a timestamp given in milliseconds since the epoch (8
// bytes), packed as a datetime of its UTC moment in the proleptic Gregorian
// calendar (not as the raw milliseconds). A moment whose year is outside
// 1000-2900 is encoded as zero and makes the key invalid; that includes the
// init_with_now placeholder, which falls in 1200 BC.
func (rk *RecordKey) AddTimestamp(val int64) {
	moment := time.UnixMilli(val).UTC()
	year := moment.Year() // astronomical, so 1200 BC is -1199, not 1200
	if year < minSupportedYear || year > maxSupportedYear {
		rk.addInvalid(8)
		return
	}
	rk.AddLong(packDateTime(year, int(moment.Month()), moment.Day(), moment.Hour(), moment.Minute(),
		moment.Second(), moment.Nanosecond()/int(time.Millisecond), moment.YearDay(), int(moment.Weekday())+1))
}

// packDateTime packs a datetime's fields into the 8-byte key encoding.
func packDateTime(year, month, day, hour, minute, second, millisecond, dayOfYear, dayOfWeek int) int64 {
	return int64(year-1900)<<53 |
		int64(month)<<49 |
		int64(day)<<44 |
		int64(hour)<<39 |
		int64(minute)<<33 |
		int64(second)<<27 |
		int64(millisecond)<<17 |
		int64(dayOfYear)<<8 |
		int64(dayOfWeek)<<5
}

// AddIPv4 adds an IPv4 address given as a dotted quad (4 bytes), packed as
// the int (a<<24)|(b<<16)|(c<<8)|d. Text that does not match, or an octet
// above 255, is encoded as zero and makes the key invalid.
func (rk *RecordKey) AddIPv4(val string) {
	m := ipv4Regex.FindStringSubmatch(val)
	if m == nil {
		rk.addInvalid(4)
		return
	}
	a, b, c, d := atoiDigits(m[1]), atoiDigits(m[2]), atoiDigits(m[3]), atoiDigits(m[4])
	if a > 255 || b > 255 || c > 255 || d > 255 {
		rk.addInvalid(4)
		return
	}
	rk.AddInt(int32(uint32(a)<<24 | uint32(b)<<16 | uint32(c)<<8 | uint32(d)))
}

// AddUUID adds a UUID (16 bytes), given as 32 hex digits with or without the
// dashes of the 8-4-4-4-12 form. Its groups are written in reverse order,
// each little-endian, with the last group split as 4 + 8: the 16 big-endian
// bytes of the UUID reversed. Text that does not parse is encoded as zeros
// and makes the key invalid, with the reason
// "Value '<val>' could not be parsed as a UUID!".
func (rk *RecordKey) AddUUID(val string) {
	m := uuidRegex.FindStringSubmatch(val)
	if m == nil {
		rk.AddNull(16)
		rk.markInvalid("Value '" + val + "' could not be parsed as a UUID!")
		return
	}
	var groups [6]uint64
	for i := range groups {
		groups[i], _ = strconv.ParseUint(m[i+1], 16, 32) // validated by the pattern
	}
	rk.buf = binary.LittleEndian.AppendUint32(rk.buf, uint32(groups[5])) // last 8 hex digits
	rk.buf = binary.LittleEndian.AppendUint16(rk.buf, uint16(groups[4])) // first 4 of the last group
	rk.buf = binary.LittleEndian.AppendUint16(rk.buf, uint16(groups[3]))
	rk.buf = binary.LittleEndian.AppendUint16(rk.buf, uint16(groups[2]))
	rk.buf = binary.LittleEndian.AppendUint16(rk.buf, uint16(groups[1]))
	rk.buf = binary.LittleEndian.AppendUint32(rk.buf, uint32(groups[0]))
}

// AddUlong adds an unsigned long given as text (8 bytes): its value's low 64
// bits, little-endian.
//
// The text must pass isUnsignedLong: one to twenty digits, so a twenty-digit
// value above the largest unsigned long is accepted and keeps its low 64 bits.
// Anything else ("", "-1", "+1", "1.5") is refused: it is encoded as zeros
// and recorded as the key's error.
func (rk *RecordKey) AddUlong(val string) {
	digits, ok := unsignedLongDigits(val)
	if !ok {
		rk.AddNull(8)
		rk.fail(NewError(KindConfig, fmt.Sprintf(
			"Value must be a positive integer less than or equal to the maximum unsigned long value, got %s", val)))
		return
	}
	// Arithmetic modulo 2^64 leaves exactly the low 64 bits of the value.
	var value uint64
	for i := 0; i < len(digits); i++ {
		value = value*10 + uint64(digits[i]-'0')
	}
	rk.buf = binary.LittleEndian.AppendUint64(rk.buf, value)
}

// isUnsignedLong reports whether value is one to twenty characters, every one
// a digit. It checks the form, not the range, so a twenty-digit value above
// the largest unsigned long passes.
func isUnsignedLong(value string) bool {
	_, ok := unsignedLongDigits(value)
	return ok
}

// unsignedLongDigits returns value as ASCII digits when it passes
// isUnsignedLong. It takes any decimal digit of the Basic Multilingual Plane,
// not only the ASCII ones; a digit outside that plane is not a digit here.
func unsignedLongDigits(value string) (string, bool) {
	if count := utf8.RuneCountInString(value); count == 0 || count > 20 {
		return "", false
	}
	return asciiDigits(value)
}

// AddDecimal adds a decimal(precision, scale) value given as text: 8 bytes for
// a precision of up to 18 and 12 for a wider one, the value's unscaled
// integer at the column's scale in two's complement, little-endian.
//
// The text is parsed as an arbitrary-precision decimal (an optional sign,
// digits with at most one decimal point, and an optional exponent) and
// rounded half up to scale. Text that is not such a number, or that has more
// than precision digits at that scale, is encoded as zero, and the key stays
// valid. A decimal(18,4) value keeps the 19-digit range such a column had in
// 8 bytes. A precision below 1, or a scale outside 0 to precision, is
// refused: it is encoded as zeros and recorded as the key's error.
func (rk *RecordKey) AddDecimal(val string, precision int, scale int) {
	if err := checkDecimalColumn(precision, scale); err != nil {
		rk.AddNull(decimalKeySize(precision))
		rk.fail(err)
		return
	}
	unscaled, ok := parseDecimalValue(val, precision, scale)
	if !ok {
		unscaled = new(big.Int)
	}
	if precision <= decimal8MaxPrecision {
		low, _ := lowBits(unscaled, 64)
		rk.buf = binary.LittleEndian.AppendUint64(rk.buf, low)
		return
	}
	low, high := lowBits(unscaled, 96)
	rk.buf = binary.LittleEndian.AppendUint64(rk.buf, low)
	rk.buf = binary.LittleEndian.AppendUint32(rk.buf, high)
}

// AddNullDecimal adds a null decimal(precision, scale) value: zeros of the
// column's width, after the same check of the column's precision and scale
// that AddDecimal makes.
func (rk *RecordKey) AddNullDecimal(precision int, scale int) {
	rk.AddNull(decimalKeySize(precision))
	if err := checkDecimalColumn(precision, scale); err != nil {
		rk.fail(err)
	}
}

// checkDecimalColumn checks a decimal column's precision and scale: the
// precision must be at least 1, and the scale from 0 to the precision.
func checkDecimalColumn(precision, scale int) error {
	if precision < 1 {
		return NewError(KindConfig, fmt.Sprintf("Precision must be a positive integer, got %d", precision))
	}
	if scale < 0 || scale > precision {
		return NewError(KindConfig, fmt.Sprintf("Scale must be an integer between 0 and %d, got %d", precision, scale))
	}
	return nil
}

// decimalKeySize returns the encoded size of a decimal of the given precision.
func decimalKeySize(precision int) int {
	if precision > decimal8MaxPrecision {
		return 12
	}
	return 8
}

// addInvalid adds width zero bytes for a value that does not parse as its
// type, and flags the key as invalid without a reason.
func (rk *RecordKey) addInvalid(width int) {
	rk.AddNull(width)
	rk.isValid = false
}

// atoiDigits converts a run of ASCII digits matched by one of the patterns
// (at most four) to its value; an empty run, an absent optional group, is 0.
func atoiDigits(digits string) int {
	value := 0
	for i := 0; i < len(digits); i++ {
		value = value*10 + int(digits[i]-'0')
	}
	return value
}
