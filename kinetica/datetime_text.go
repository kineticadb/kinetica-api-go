package kinetica

// Putting a date, time or datetime column's text: read with the accepted
// date and time patterns, and written in Kinetica's forms. This reproduces
// the parts of the JDK's date and time library (JDK 21) those patterns use:
// its pattern parsers in strict mode, with optional sections, and its smart
// resolution of the parsed fields. The first pattern that parses is taken.
//
// Text is handled as UTF-16 units, and the indices in the messages count
// them.

import (
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
)

// dtField is a field the parsers set.
type dtField int

const (
	dtYearOfEra dtField = iota
	dtMonth
	dtDay
	dtHour
	dtMinute
	dtSecond
	dtMicro
	dtOffset
	dtFieldCount
)

// dtZone is a zone a text names: a region, with its rules; an offset; or a
// region of a fixed offset named by a prefix and an offset (UTC+05:30).
type dtZone struct {
	id string
	// loc holds a region's rules.
	loc *time.Location
	// offset is an offset zone's or a fixed region's offset, in seconds.
	offset   int
	isOffset bool
	fixed    bool
}

// dtParsed is what a parse has set, before resolution.
type dtParsed struct {
	set    [dtFieldCount]bool
	values [dtFieldCount]int64
	zone   *dtZone
}

// dtContext is a parse in progress: the text, and a stack of what is
// parsed, a copy for each optional section being parsed.
type dtContext struct {
	text   []uint16
	parsed []dtParsed
}

func (c *dtContext) current() *dtParsed { return &c.parsed[len(c.parsed)-1] }

// setField sets a parsed field: a value set before differently fails.
func (c *dtContext) setField(field dtField, value int64, errorPos, successPos int) int {
	p := c.current()
	old, wasSet := p.values[field], p.set[field]
	p.values[field], p.set[field] = value, true
	if wasSet && old != value {
		return ^errorPos
	}
	return successPos
}

// dtFailure is a failure a parser panics with, which ends the parse.
type dtFailure struct{ message string }

// dtElement is one parser of a pattern: it parses at pos and returns where
// it ended, or the complement of where it failed.
type dtElement interface {
	parse(c *dtContext, pos int) int
}

// dtNumber parses a number in strict mode, of no subsequent width: min to
// max digits, with a sign only when exceedsPad, where a "+" must, and may
// only, come before more than min digits.
type dtNumber struct {
	field      dtField
	min, max   int
	exceedsPad bool
}

func (n dtNumber) parse(c *dtContext, pos int) int {
	length := len(c.text)
	if pos == length {
		return ^pos
	}
	negative, positive := false, false
	switch c.text[pos] {
	case '+':
		if !n.exceedsPad {
			return ^pos
		}
		positive = true
		pos++
	case '-':
		if !n.exceedsPad {
			return ^pos
		}
		negative = true
		pos++
	}
	minEnd := pos + n.min
	if minEnd > length {
		return ^pos
	}
	end := min(pos+n.max, length)
	digits := pos
	for digits < end {
		if ch := c.text[digits]; ch < '0' || ch > '9' {
			if digits < minEnd {
				return ^pos
			}
			break
		}
		digits++
	}
	total, _ := new(big.Int).SetString(utf16Text(c.text[pos:digits]), 10)
	if negative {
		if total.Sign() == 0 {
			return ^(pos - 1)
		}
		total.Neg(total)
	} else if n.exceedsPad {
		parseLen := digits - pos
		if positive && parseLen <= n.min {
			return ^(pos - 1)
		}
		if !positive && parseLen > n.min {
			return ^pos
		}
	}
	if total.BitLen() > 63 {
		// Too large for a long: one digit less
		total.Quo(total, big.NewInt(10))
		digits--
	}
	return c.setField(n.field, total.Int64(), pos, digits)
}

// dtLiteral parses one character, case sensitive.
type dtLiteral uint16

func (l dtLiteral) parse(c *dtContext, pos int) int {
	if pos == len(c.text) || c.text[pos] != uint16(l) {
		return ^pos
	}
	return pos + 1
}

// dtSequence parses its elements in order; an optional one is skipped,
// whatever it set undone, when it does not parse.
type dtSequence struct {
	optional bool
	elements []dtElement
}

func (s dtSequence) parse(c *dtContext, pos int) int {
	if !s.optional {
		for _, e := range s.elements {
			if pos = e.parse(c, pos); pos < 0 {
				break
			}
		}
		return pos
	}
	c.parsed = append(c.parsed, *c.current())
	start := pos
	for _, e := range s.elements {
		if pos = e.parse(c, pos); pos < 0 {
			c.parsed = c.parsed[:len(c.parsed)-1]
			return start
		}
	}
	c.parsed[len(c.parsed)-2] = c.parsed[len(c.parsed)-1]
	c.parsed = c.parsed[:len(c.parsed)-1]
	return pos
}

func dtOptional(elements ...dtElement) dtSequence {
	return dtSequence{optional: true, elements: elements}
}

// dtFraction parses a fraction of a second as microseconds: a decimal
// point, then up to six digits.
type dtFraction struct{}

func (dtFraction) parse(c *dtContext, pos int) int {
	if pos == len(c.text) || c.text[pos] != '.' {
		return pos
	}
	pos++
	digits := pos
	for digits < min(pos+6, len(c.text)) && c.text[digits] >= '0' && c.text[digits] <= '9' {
		digits++
	}
	micros := int64(0)
	if digits > pos {
		micros, _ = strconv.ParseInt(utf16Text(c.text[pos:digits]), 10, 64)
		for i := digits - pos; i < 6; i++ {
			micros *= 10
		}
	}
	return c.setField(dtMicro, micros, pos, digits)
}

// dtOffsetParser parses an offset in strict mode, of the patterns +HHmm
// (1), +HHMM (3), +HH:MM (4) and +HH:MM:ss (6), with the text of no
// offset.
type dtOffsetParser struct {
	pattern  int
	noOffset string
}

var (
	dtOffsetIDZ    = dtOffsetParser{6, "Z"}
	dtOffsetIDZero = dtOffsetParser{6, "0"}
)

func (o dtOffsetParser) parse(c *dtContext, pos int) int {
	text := c.text
	if pos == len(text) {
		return ^pos
	}
	if n := len(o.noOffset); pos+n <= len(text) && utf16Text(text[pos:pos+n]) == o.noOffset {
		return c.setField(dtOffset, 0, pos, pos+n)
	}
	sign := text[pos]
	if sign != '+' && sign != '-' {
		return ^pos
	}
	colon := o.pattern == 4 || o.pattern == 6
	array := [4]int{pos + 1}
	digits := func(index int) bool {
		at := array[0]
		if at < 0 {
			return true
		}
		if colon && index != 1 {
			if at+1 > len(text) || text[at] != ':' {
				return false
			}
			at++
		}
		if at+2 > len(text) {
			return false
		}
		ch1, ch2 := text[at], text[at+1]
		if ch1 < '0' || ch1 > '9' || ch2 < '0' || ch2 > '9' {
			return false
		}
		value := int(ch1-'0')*10 + int(ch2-'0')
		if value > 59 {
			return false
		}
		array[index], array[0] = value, at+2
		return true
	}
	if !digits(1) {
		array[0] = ^array[0]
	}
	if !digits(2) && o.pattern != 1 {
		array[0] = ^array[0]
	}
	if o.pattern == 6 {
		digits(3)
	}
	if array[0] > 0 {
		if array[1] > 23 || array[2] > 59 || array[3] > 59 {
			panic(dtFailure{"Value out of range: Hour[0-23], Minute[0-59], Second[0-59]"})
		}
		seconds := int64(array[1]*3600 + array[2]*60 + array[3])
		if sign == '-' {
			seconds = -seconds
		}
		return c.setField(dtOffset, seconds, pos, array[0])
	}
	return ^pos
}

// dtZoneParser parses a zone ID (the pattern VV), or, with text, a zone
// name (z), which reads the region IDs too. It reads no zone name that
// depends on locale data, such as "IST" or "PST".
type dtZoneParser struct{ text bool }

func (z dtZoneParser) parse(c *dtContext, pos int) int {
	text := c.text
	length := len(text)
	if pos == length {
		return ^pos
	}
	next := text[pos]
	switch {
	case next == '+' || next == '-':
		return dtParseOffsetBased(c, pos, pos, dtOffsetIDZ)
	case length >= pos+2 && next == 'U' && text[pos+1] == 'T':
		if length >= pos+3 && text[pos+2] == 'C' {
			return dtParseOffsetBased(c, pos, pos+3, dtOffsetIDZero)
		}
		return dtParseOffsetBased(c, pos, pos+2, dtOffsetIDZero)
	case length >= pos+3 && next == 'G' && text[pos+1] == 'M' && text[pos+2] == 'T':
		if length >= pos+4 && text[pos+3] == '0' {
			c.current().zone = dtRegion("GMT0")
			return pos + 4
		}
		return dtParseOffsetBased(c, pos, pos+3, dtOffsetIDZero)
	}
	id := zoneIDPrefix(text[pos:], z.text)
	if id == "" {
		if next == 'Z' {
			c.current().zone = &dtZone{id: "Z", isOffset: true}
			return pos + 1
		}
		return ^pos
	}
	c.current().zone = dtRegion(id)
	return pos + len(id)
}

// dtParseOffsetBased parses a zone given by a prefix (UT, UTC or GMT, or
// none) and an offset after it.
func dtParseOffsetBased(c *dtContext, prefixPos, pos int, parser dtOffsetParser) int {
	prefix := strings.ToUpper(utf16Text(c.text[prefixPos:pos]))
	if pos >= len(c.text) || c.text[pos] == '0' || c.text[pos] == 'Z' {
		c.current().zone = dtRegion(prefix)
		return pos
	}
	scratch := &dtContext{text: c.text, parsed: []dtParsed{{}}}
	end := parser.parse(scratch, pos)
	if end < 0 {
		if parser == dtOffsetIDZ {
			return ^prefixPos
		}
		c.current().zone = dtRegion(prefix)
		return pos
	}
	offset := int(scratch.current().values[dtOffset])
	if !dtOffsetInRange(offset) {
		return ^prefixPos
	}
	if prefix == "" {
		c.current().zone = &dtZone{offset: offset, isOffset: true}
	} else {
		c.current().zone = &dtZone{id: prefix, offset: offset, fixed: true}
	}
	return end
}

// dtRegion is the region of a zone ID: its rules are read when needed.
func dtRegion(id string) *dtZone { return &dtZone{id: id} }

var (
	zoneIDsOnce sync.Once
	zoneIDs     map[string]bool
	zoneIDMax   int
)

// zoneIDPrefix returns the longest zone ID of zoneIDList at the start of
// text, or "". The zone-text parser (z) reads Etc/GMT for Etc/GMT0 and
// the Etc/GMT+N and Etc/GMT-N zones, whose IDs its tree does not hold.
func zoneIDPrefix(text []uint16, zoneText bool) string {
	zoneIDsOnce.Do(func() {
		zoneIDs = map[string]bool{}
		for _, id := range strings.Fields(zoneIDList) {
			zoneIDs[id] = true
			zoneIDMax = max(zoneIDMax, len(id))
		}
	})
	for n := min(len(text), zoneIDMax); n > 0; n-- {
		id := utf16Text(text[:n])
		if !zoneIDs[id] {
			continue
		}
		if zoneText && strings.HasPrefix(id, "Etc/GMT") && len(id) > len("Etc/GMT") {
			continue
		}
		return id
	}
	return ""
}

// utf16Text is the text of UTF-16 units.
func utf16Text(units []uint16) string { return string(utf16.Decode(units)) }

// dtFormatter is a pattern: its elements, as one sequence.
type dtFormatter []dtElement

// dtTimeElements are the accepted time pattern: HH:mm[:ss],
// then an optional fraction of a second, then an optional zone:
// [ ][XXX][Z][z][VV][x].
var dtTimeElements = []dtElement{
	dtNumber{field: dtHour, min: 2, max: 2}, dtLiteral(':'), dtNumber{field: dtMinute, min: 2, max: 2},
	dtOptional(dtLiteral(':'), dtNumber{field: dtSecond, min: 2, max: 2}),
	dtOptional(dtFraction{}),
	dtOptional(dtOptional(dtLiteral(' ')), dtOptional(dtOffsetParser{4, "Z"}), dtOptional(dtOffsetParser{3, "+0000"}),
		dtOptional(dtZoneParser{text: true}), dtOptional(dtZoneParser{}), dtOptional(dtOffsetParser{1, "+00"})),
}

// dtDateFormatters are the accepted datetime patterns: a date,
// year, month and day (yyyy MM dd), month, day and year, or day, month and
// year, each part followed by any of -, / and ., then [ ]['T'], then an
// optional time.
var dtDateFormatters = func() []dtFormatter {
	year := dtNumber{field: dtYearOfEra, min: 4, max: 19, exceedsPad: true}
	month := dtNumber{field: dtMonth, min: 2, max: 2}
	day := dtNumber{field: dtDay, min: 2, max: 2}
	separators := []dtElement{dtOptional(dtLiteral('-')), dtOptional(dtLiteral('/')), dtOptional(dtLiteral('.'))}
	formatter := func(a, b, c dtElement) dtFormatter {
		f := dtFormatter{a}
		f = append(f, separators...)
		f = append(f, b)
		f = append(f, separators...)
		f = append(f, c, dtOptional(dtLiteral(' ')), dtOptional(dtLiteral('T')), dtOptional(dtTimeElements...))
		return f
	}
	return []dtFormatter{formatter(year, month, day), formatter(month, day, year), formatter(day, month, year)}
}()

// dtResolved is a parse resolved by smart resolution (see dtResolve): a
// date, a time (with a day to add for 24:00), an offset, a zone.
type dtResolved struct {
	hasDate          bool
	year, month, day int64
	hasTime          bool
	nanoOfDay        int64
	excessDays       int64
	hasOffset        bool
	offset           int
	zone             *dtZone
}

// dtParseError is the failure of a parse, with its message.
type dtParseError struct{ message string }

func (e *dtParseError) Error() string { return e.message }

// dtAbbreviation is how a parse failure's message quotes a text: up to 64
// UTF-16 units, then "...".
func dtAbbreviation(text []uint16) string {
	if len(text) > 64 {
		return utf16Text(text[:64]) + "..."
	}
	return utf16Text(text)
}

// parse parses the text whole, then resolves it.
func (f dtFormatter) parse(text []uint16) (resolved *dtResolved, err error) {
	defer func() {
		if p := recover(); p != nil {
			failure, ok := p.(dtFailure)
			if !ok {
				panic(p)
			}
			resolved, err = nil, &dtParseError{"Text '" + dtAbbreviation(text) + "' could not be parsed: " + failure.message}
		}
	}()
	c := &dtContext{text: text, parsed: []dtParsed{{}}}
	pos := dtSequence{elements: f}.parse(c, 0)
	if pos < 0 {
		return nil, &dtParseError{fmt.Sprintf("Text '%s' could not be parsed at index %d", dtAbbreviation(text), ^pos)}
	}
	if pos < len(text) {
		return nil, &dtParseError{fmt.Sprintf("Text '%s' could not be parsed, unparsed text found at index %d",
			dtAbbreviation(text), pos)}
	}
	resolved, message := dtResolve(c.current())
	if message != "" {
		return nil, &dtParseError{"Text '" + dtAbbreviation(text) + "' could not be parsed: " + message}
	}
	return resolved, nil
}

// dtInvalid is the message for a value out of a field's range.
func dtInvalid(field, valid string, value int64) string {
	return fmt.Sprintf("Invalid value for %s (valid values %s): %d", field, valid, value)
}

// dtResolve resolves what a parse set as the JDK's date and time library
// does in its smart resolution, returning the failure's message.
func dtResolve(p *dtParsed) (*dtResolved, string) {
	r := &dtResolved{zone: p.zone}
	if p.set[dtOffset] {
		r.hasOffset, r.offset = true, int(p.values[dtOffset])
	}
	if p.set[dtYearOfEra] {
		yoe := p.values[dtYearOfEra]
		if yoe < 1 || yoe > 1_000_000_000 {
			return nil, dtInvalid("YearOfEra", "1 - 999999999/1000000000", yoe)
		}
		if yoe > 999_999_999 {
			return nil, dtInvalid("Year", "-999999999 - 999999999", yoe)
		}
		month, day := p.values[dtMonth], p.values[dtDay]
		if month < 1 || month > 12 {
			return nil, dtInvalid("MonthOfYear", "1 - 12", month)
		}
		if day < 1 || day > 31 {
			return nil, dtInvalid("DayOfMonth", "1 - 28/31", day)
		}
		day = min(day, int64(dtMonthLength(yoe, month)))
		r.hasDate, r.year, r.month, r.day = true, yoe, month, day
	}
	if p.set[dtHour] {
		hour, minute := p.values[dtHour], p.values[dtMinute]
		second, hasSecond := p.values[dtSecond], p.set[dtSecond]
		nano, hasNano := p.values[dtMicro]*1000, p.set[dtMicro]
		// A minute and a fraction with no second are left unresolved
		if !(hasNano && !hasSecond) {
			if minute < 0 || minute > 59 {
				return nil, dtInvalid("MinuteOfHour", "0 - 59", minute)
			}
			if hour == 24 && minute == 0 && second == 0 && nano == 0 {
				r.hasTime, r.excessDays = true, 1
			} else {
				if hour < 0 || hour > 23 {
					return nil, dtInvalid("HourOfDay", "0 - 23", hour)
				}
				if second < 0 || second > 59 {
					return nil, dtInvalid("SecondOfMinute", "0 - 59", second)
				}
				r.hasTime = true
				r.nanoOfDay = ((hour*60+minute)*60+second)*1_000_000_000 + nano
			}
		}
	}
	if r.hasDate && r.hasTime && r.excessDays != 0 {
		r.year, r.month, r.day = dtAddDays(r.year, r.month, r.day, r.excessDays)
		r.excessDays = 0
	}
	// A date and a time are made an instant by the offset, which must be one
	// an offset zone may have
	if r.hasDate && r.hasTime && r.hasOffset && !dtOffsetInRange(r.offset) {
		return nil, "Zone offset not in valid range: -18:00 to +18:00"
	}
	return r, ""
}

// dtOffsetInRange reports whether an offset is one an offset zone may
// have, at most 18 hours either way.
func dtOffsetInRange(seconds int) bool { return seconds >= -18*3600 && seconds <= 18*3600 }

// dtMonthLength is the length of a month of an ISO year.
func dtMonthLength(year, month int64) int {
	switch month {
	case 4, 6, 9, 11:
		return 30
	case 2:
		if year%4 == 0 && (year%100 != 0 || year%400 == 0) {
			return 29
		}
		return 28
	}
	return 31
}

// dtEpochDay is the day of a proleptic ISO date counted from 1970-01-01.
func dtEpochDay(year, month, day int64) int64 {
	y, m := year, month
	total := 365 * y
	if y >= 0 {
		total += (y+3)/4 - (y+99)/100 + (y+399)/400
	} else {
		total -= y/-4 - y/-100 + y/-400
	}
	total += (367*m - 362) / 12
	total += day - 1
	if m > 2 {
		total--
		if !(y%4 == 0 && (y%100 != 0 || y%400 == 0)) {
			total--
		}
	}
	return total - 719528
}

// dtDate is the proleptic ISO date of an epoch day.
func dtDate(epochDay int64) (int64, int64, int64) {
	zeroDay := epochDay + 719528 - 60
	adjust := int64(0)
	if zeroDay < 0 {
		adjustCycles := (zeroDay+1)/146097 - 1
		adjust = adjustCycles * 400
		zeroDay += -adjustCycles * 146097
	}
	yearEst := (400*zeroDay + 591) / 146097
	doyEst := zeroDay - (365*yearEst + yearEst/4 - yearEst/100 + yearEst/400)
	if doyEst < 0 {
		yearEst--
		doyEst = zeroDay - (365*yearEst + yearEst/4 - yearEst/100 + yearEst/400)
	}
	yearEst += adjust
	marchDoy0 := doyEst
	marchMonth0 := (marchDoy0*5 + 2) / 153
	month := (marchMonth0+2)%12 + 1
	day := marchDoy0 - (marchMonth0*306+5)/10 + 1
	yearEst += marchMonth0 / 10
	return yearEst, month, day
}

func dtAddDays(year, month, day, days int64) (int64, int64, int64) {
	return dtDate(dtEpochDay(year, month, day) + days)
}

// dtInstant is the epoch second of a date and time in the parsed offset,
// or else in the parsed zone: in a region's gap or overlap, at the offset
// before the transition.
func (r *dtResolved) dtInstant() (int64, error) {
	local := dtEpochDay(r.year, r.month, r.day)*86400 + r.nanoOfDay/1_000_000_000
	if r.hasOffset {
		return local - int64(r.offset), nil
	}
	z := r.zone
	if z.isOffset || z.fixed {
		return local - int64(z.offset), nil
	}
	loc, err := dtLocation(z.id)
	if err != nil {
		return 0, err
	}
	before, after := dtOffsetAt(loc, local-86400), dtOffsetAt(loc, local+86400)
	valid := func(offset int64) bool { return dtOffsetAt(loc, local-offset) == offset }
	switch {
	case valid(before):
		return local - before, nil
	case valid(after):
		return local - after, nil
	}
	return local - before, nil
}

// dtLocation is the rules of a region a text names: GMT0, UT, UTC and GMT
// being UTC.
func dtLocation(id string) (*time.Location, error) {
	switch id {
	case "", "GMT0", "UT", "UTC", "GMT", "Z":
		return time.UTC, nil
	}
	loc, err := time.LoadLocation(id)
	if err != nil {
		return nil, NewError(KindConfig, fmt.Sprintf("Unknown time-zone ID: %s", id))
	}
	return loc, nil
}

// dtOffsetAt is the offset of a region at an epoch second, in seconds,
// daylight saving included.
func dtOffsetAt(loc *time.Location, epochSecond int64) int64 {
	_, offset := time.Unix(epochSecond, 0).In(loc).Zone()
	return int64(offset)
}

// dtTimeZoneOffset is the offset of a region for a time of day (nanoOfDay)
// at an offset, which has no date of its own: the region's offset at the
// instant the time names on the date it is at that offset now.
func dtTimeZoneOffset(loc *time.Location, nanoOfDay, offset int64, now time.Time) int64 {
	year, month, day := now.In(time.FixedZone("", int(offset))).Date()
	local := dtEpochDay(int64(year), int64(month), int64(day))*86400 + nanoOfDay/1_000_000_000
	return dtOffsetAt(loc, local-offset)
}

// dtDateText writes a date as yyyy-MM-dd: the year of era, of at least
// four digits, "+" before more.
func dtDateText(year, month, day int64) string {
	yoe := year
	if yoe <= 0 {
		yoe = 1 - yoe
	}
	y := fmt.Sprintf("%04d", yoe)
	if yoe > 9999 {
		y = "+" + y
	}
	return fmt.Sprintf("%s-%02d-%02d", y, month, day)
}

// dtTimeText writes a time of day as HH:mm:ss.SSS, the fraction cut.
func dtTimeText(nanoOfDay int64) string {
	seconds := nanoOfDay / 1_000_000_000
	return fmt.Sprintf("%02d:%02d:%02d.%03d", seconds/3600, seconds/60%60, seconds%60, nanoOfDay%1_000_000_000/1_000_000)
}

// PutDateTime sets a date, time or datetime column's value from text in
// any of the forms below, converted to Kinetica's form (yyyy-MM-dd,
// HH:mm:ss.SSS or yyyy-MM-dd HH:mm:ss.SSS):
//
//   - a date as yyyy MM dd, MM dd yyyy or dd MM yyyy, each part followed by
//     any of -, / and . (a month and a day of two digits, a year of four,
//     or of more after a "+"), then an optional space and T;
//   - then, or for a time column alone, a time HH:mm[:ss], an optional
//     fraction of up to six digits, an optional space, and an optional
//     offset (Z, +05:30, +0530, +05) or zone ID (Europe/Paris, UTC,
//     UTC+05:30, GMT0);
//   - a text with an offset, or with a zone and a date, is converted to the
//     offset in effect in loc (time.Local when nil) at the instant it
//     names, daylight saving included; a time, which has no date, at the
//     instant it names on today's date. Any other is kept as it reads. A
//     day past the end of its month is its month's last; 24:00 is the next
//     day's midnight.
//
// The offset is the one in effect at that instant, not loc's standard one,
// so that 2024-07-15T10:30:00Z in America/New_York is 06:30, as its clocks
// read, and not 05:30.
//
// A text no form reads fails: "Value 'x' for column 'dt'
// with sub-type 'datetime' did not match any pattern", or for a time
// column "Failed to parse value 'x' to a date/time/datetime value: Text 'x'
// could not be parsed at index 0", the parse's failure in its own words. A
// column that is not a string fails with "Need a string-type column; got
// int32", naming the Go type of the column's values. Any other string column
// takes the value as Put does; nil is null.
//
// Zone names other than IDs ("CET", "IST"), whose meaning depends on a
// locale, are not read, nor IDs Go's time-zone database lacks
// (SystemV/...).
func (r *GenericRecord) PutDateTime(index int, value any, loc *time.Location) error {
	column, err := r.columnAt(index)
	if err != nil {
		return err
	}
	if value == nil {
		r.values[index] = Value{}
		return nil
	}
	if column.baseType != BaseTypeString {
		return NewError(KindAPI, "Need a string-type column; got "+baseTypeGoNames[column.baseType])
	}
	if loc == nil {
		loc = time.Local
	}
	var subType string
	switch column.columnType {
	case ColumnTypeDate:
		subType = "date"
	case ColumnTypeDateTime:
		subType = "datetime"
	case ColumnTypeTime:
		subType = "time"
	default:
		return r.Put(index, value)
	}
	text, ok := value.(string)
	if !ok {
		return NewError(KindAPI, fmt.Sprintf("Value %v for column '%s' with sub-type '%s' is a %T, not a string",
			value, column.name, subType, value))
	}
	units := utf16.Encode([]rune(text))

	if subType == "time" {
		resolved, err := dtFormatter(dtTimeElements).parse(units)
		if err == nil && !resolved.hasTime {
			err = &dtParseError{"Text '" + dtAbbreviation(units) +
				"' could not be parsed: Unable to convert parsed text using any of the specified queries"}
		}
		if err != nil {
			return NewError(KindAPI, fmt.Sprintf("Failed to parse value '%s' to a date/time/datetime value: %s",
				text, err.Error()))
		}
		nano := resolved.nanoOfDay
		offset, hasOffset := int64(0), false
		switch {
		case resolved.hasOffset:
			// An offset beyond 18 hours either way makes no time with an
			// offset
			offset, hasOffset = int64(resolved.offset), dtOffsetInRange(resolved.offset)
		case resolved.zone != nil && resolved.zone.isOffset:
			offset, hasOffset = int64(resolved.zone.offset), true
		}
		if hasOffset {
			const day = 86400 * 1_000_000_000
			zoneOffset := dtTimeZoneOffset(loc, nano, offset, time.Now())
			nano = ((nano+(zoneOffset-offset)*1_000_000_000)%day + day) % day
		}
		r.values[index] = StringValue(dtTimeText(nano))
		return nil
	}

	for _, formatter := range dtDateFormatters {
		resolved, err := formatter.parse(units)
		if err != nil || !resolved.hasDate {
			continue
		}
		year, month, day, nano := resolved.year, resolved.month, resolved.day, int64(0)
		if resolved.hasTime && (resolved.hasOffset || resolved.zone != nil) {
			// A date and time in a zone, moved to loc's offset at that
			// instant
			instant, err := resolved.dtInstant()
			if err != nil {
				return err
			}
			local := instant + dtOffsetAt(loc, instant)
			epochDay := local / 86400
			if local%86400 < 0 {
				epochDay--
			}
			year, month, day = dtDate(epochDay)
			if year < -999_999_999 || year > 999_999_999 {
				return NewError(KindAPI, dtInvalid("Year", "-999999999 - 999999999", year))
			}
			nano = (local-epochDay*86400)*1_000_000_000 + resolved.nanoOfDay%1_000_000_000
		} else if resolved.hasTime {
			nano = resolved.nanoOfDay
		}
		date := dtDateText(year, month, day)
		switch {
		case subType == "date":
			r.values[index] = StringValue(date)
		case resolved.hasTime:
			r.values[index] = StringValue(date + " " + dtTimeText(nano))
		default:
			r.values[index] = StringValue(date + " 00:00:00.000")
		}
		return nil
	}
	return NewError(KindAPI, fmt.Sprintf("Value '%s' for column '%s' with sub-type '%s' did not match any pattern",
		text, column.name, subType))
}

// PutDateTimeByName sets the named column's value, as PutDateTime does.
func (r *GenericRecord) PutDateTimeByName(name string, value any, loc *time.Location) error {
	index, err := r.indexOf(name)
	if err != nil {
		return err
	}
	return r.PutDateTime(index, value, loc)
}
