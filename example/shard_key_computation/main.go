// Example: shard key computation for every data type a key can have.
//
// It shows how a RecordKeyBuilder computes the routing key of a record whose
// shard key has all 18 key types, how such keys spread over 4, 8, 16 and 32
// shards, and how each type is encoded into the key. It needs no server.
//
// The key types and their encodings, as the server computes them:
//
//   - int 4 bytes, long 8, float 4, double 8, all little-endian; boolean 1
//     byte (0 or 1); int8 1 byte; int16 2 bytes, little-endian
//   - string: 8 bytes, the MurmurHash3 of its UTF-8 bytes; charN: N bytes,
//     the text's bytes reversed and zero-padded
//   - date 4 bytes, datetime 8, time 4: their fields bit-packed; timestamp:
//     8 bytes, packed as the datetime of its UTC moment
//   - ipv4: 4 bytes, the packed octets; uuid: 16 bytes, its bytes reversed
//   - ulong: 8 bytes, little-endian
//   - decimal: 8 bytes, the value scaled to an integer, for a precision of
//     up to 18; 12 bytes beyond that
//
// Run with: go run ./example/shard_key_computation
package main

import (
	"fmt"
	"log"
	"strings"

	"github.com/kineticadb/kinetica-api-go/v7/kinetica"
)

// allTypesRecord has a value of each of the 18 key types, as text.
type allTypesRecord struct {
	id, longVal, floatVal, doubleVal, boolVal, int8Val, int16Val string
	stringVal, charVal                                           string
	dateVal, datetimeVal, timeVal, timestampVal                  string
	ipv4Val, uuidVal, ulongVal, decimalSmall, decimalLarge       string
}

// values returns the record's key values in key order.
func (r allTypesRecord) values() []string {
	return []string{r.id, r.longVal, r.floatVal, r.doubleVal, r.boolVal, r.int8Val, r.int16Val, r.stringVal,
		r.charVal, r.dateVal, r.datetimeVal, r.timeVal, r.timestampVal, r.ipv4Val, r.uuidVal, r.ulongVal,
		r.decimalSmall, r.decimalLarge}
}

// allTypesType is a type whose shard key has a column of each key type.
func allTypesType() *kinetica.Type {
	columns := []struct {
		name       string
		columnType kinetica.ColumnType
		properties []string
	}{
		{"id", kinetica.ColumnTypeInteger, []string{"primary_key"}},
		{"long_val", kinetica.ColumnTypeLong, nil},
		{"float_val", kinetica.ColumnTypeFloat, nil},
		{"double_val", kinetica.ColumnTypeDouble, nil},
		{"bool_val", kinetica.ColumnTypeBoolean, nil},
		{"int8_val", kinetica.ColumnTypeInt8, nil},
		{"int16_val", kinetica.ColumnTypeInt16, nil},
		{"string_val", kinetica.ColumnTypeString, nil},
		{"char_val", kinetica.ColumnTypeChar16, nil},
		{"date_val", kinetica.ColumnTypeDate, nil},
		{"datetime_val", kinetica.ColumnTypeDateTime, nil},
		{"time_val", kinetica.ColumnTypeTime, nil},
		{"timestamp_val", kinetica.ColumnTypeTimestamp, nil},
		{"ipv4_val", kinetica.ColumnTypeIPv4, nil},
		{"uuid_val", kinetica.ColumnTypeUUID, nil},
		{"ulong_val", kinetica.ColumnTypeULong, nil},
		{"decimal_small", kinetica.ColumnTypeDecimal, []string{"decimal(18,4)"}},
		{"decimal_large", kinetica.ColumnTypeDecimal, []string{"decimal(38,10)"}},
	}
	built := make([]*kinetica.Column, len(columns))
	for i, c := range columns {
		column, err := kinetica.NewColumn(c.name, c.columnType, append(c.properties, "shard_key")...)
		if err != nil {
			log.Fatal(err)
		}
		built[i] = column
	}
	recordType, err := kinetica.NewType("all_types", built...)
	if err != nil {
		log.Fatal(err)
	}
	return recordType
}

// sampleRecords returns count records of varied values.
func sampleRecords(count int) []allTypesRecord {
	records := make([]allTypesRecord, count)
	for i := range records {
		day, month, year := 1+i%28, 1+i%12, 2020+i%5
		hour, minute, second, millis := i%24, i%60, (i*7)%60, (i*13)%1000
		records[i] = allTypesRecord{
			id:           fmt.Sprint(i),
			longVal:      fmt.Sprint(int64(i) * 1_000_000),
			floatVal:     fmt.Sprint(float32(i) * 0.5),
			doubleVal:    fmt.Sprint(float64(i) * 0.123456789),
			boolVal:      fmt.Sprint(i%2 == 0),
			int8Val:      fmt.Sprint(int8(i%256 - 128)),
			int16Val:     fmt.Sprint(int16(i%65536 - 32768)),
			stringVal:    fmt.Sprintf("str_%d", i),
			charVal:      fmt.Sprintf("c%06d", i),
			dateVal:      fmt.Sprintf("%04d-%02d-%02d", year, month, day),
			datetimeVal:  fmt.Sprintf("%04d-%02d-%02d %02d:%02d:%02d.%03d", year, month, day, hour, minute, second, millis),
			timeVal:      fmt.Sprintf("%02d:%02d:%02d.%03d", hour, minute, second, millis),
			timestampVal: fmt.Sprint(1_700_000_000_000 + int64(i)*1000),
			ipv4Val:      fmt.Sprintf("%d.%d.%d.%d", 10+i%240, (i/240)%256, (i/61440)%256, i%256),
			uuidVal: fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", uint32(i), uint16(i), uint16(i*7), uint16(i*13),
				(uint64(i)*123456789)%0xFFFFFFFFFFFF),
			ulongVal:     fmt.Sprint(uint64(i) * 1_000_000_000_000),
			decimalSmall: fmt.Sprintf("%d.%04d", i%10000, (i*7)%10000),
			decimalLarge: fmt.Sprintf("%d.%010d", (uint64(i)*1_000_000_000)%10_000_000_000_000_000,
				(uint64(i)*123456789)%10_000_000_000),
		}
	}
	return records
}

func main() {
	fmt.Println("==============================================")
	fmt.Println(" Shard Key Computation - All Data Types")
	fmt.Println("==============================================")
	fmt.Println()

	builder, err := kinetica.NewRecordKeyBuilder(allTypesType())
	if err != nil {
		log.Fatalf("Every column of the type can be a key: %v", err)
	}
	fmt.Println("=== RecordKeyBuilder Configuration ===")
	fmt.Println()
	fmt.Printf("Number of shard columns: %d\n", len(builder.ColumnNames()))
	fmt.Printf("Shard column names: %v\n", builder.ColumnNames())
	fmt.Println()

	records := sampleRecords(1000)

	fmt.Println("=== Sample Record Key Computations ===")
	fmt.Println()
	for i, record := range records[:3] {
		key, err := builder.BuildFromStrings(record.values())
		if err != nil {
			log.Fatalf("Record %d: %v", i, err)
		}
		fmt.Printf("Record %d:\n", i)
		fmt.Printf("  Input values: %s\n", strings.Join(record.values(), ", "))
		fmt.Printf("  Routing hash: 0x%016X\n", key.RoutingHash())
		fmt.Printf("  Buffer (%d bytes):\n", len(key.Bytes()))
		for offset := 0; offset < len(key.Bytes()); offset += 16 {
			chunk := key.Bytes()[offset:min(offset+16, len(key.Bytes()))]
			fmt.Printf("    %3d: % X\n", offset, chunk)
		}
		fmt.Printf("  Is valid: %v\n\n", key.IsValid())
	}

	fmt.Println("=== Routing Distribution Test ===")
	fmt.Println()
	for _, shards := range []int{4, 8, 16, 32} {
		routingTable := make([]int32, shards)
		for i := range routingTable {
			routingTable[i] = int32(i + 1)
		}
		distribution := make([]int, shards)
		for _, record := range records {
			key, err := builder.BuildFromStrings(record.values())
			if err != nil {
				log.Fatal(err)
			}
			distribution[key.Route(routingTable)]++
		}
		expected := len(records) / shards
		lowest, highest := slicesMin(distribution), slicesMax(distribution)
		fmt.Printf("Distribution across %d shards (%d records):\n", shards, len(records))
		fmt.Printf("  Expected per shard: ~%d\n", expected)
		fmt.Printf("  Actual range: %d - %d (variance: %.1f%%)\n", lowest, highest,
			float64(highest-lowest)/float64(expected)*100)
		if shards <= 8 {
			for shard, count := range distribution {
				percent := float64(count) / float64(len(records)) * 100
				fmt.Printf("    Shard %d: %4d (%5.2f%%) %s\n", shard, count, percent, strings.Repeat("#", int(percent/2)))
			}
		}
		fmt.Println()
	}

	fmt.Println("=== Individual Type Encoding Examples ===")
	fmt.Println()
	for _, demo := range []struct {
		title string
		value string
		note  string
		add   func(k *kinetica.RecordKey)
	}{
		{"INT (4 bytes, little-endian)", "12345", "", func(k *kinetica.RecordKey) { k.AddInt(12345) }},
		{"LONG (8 bytes, little-endian)", "1234567890123", "", func(k *kinetica.RecordKey) { k.AddLong(1234567890123) }},
		{"FLOAT (4 bytes, IEEE 754 little-endian)", "3.1415927", "",
			func(k *kinetica.RecordKey) { k.AddFloat(3.1415927) }},
		{"DOUBLE (8 bytes, IEEE 754 little-endian)", "3.141592653589793", "",
			func(k *kinetica.RecordKey) { k.AddDouble(3.141592653589793) }},
		{"BOOLEAN (1 byte)", "true", "", func(k *kinetica.RecordKey) { k.AddBoolean(true) }},
		{"INT8 (1 byte, signed)", "-42", "two's complement", func(k *kinetica.RecordKey) { k.AddInt8(-42) }},
		{"INT16 (2 bytes, little-endian)", "12345", "", func(k *kinetica.RecordKey) { k.AddInt16(12345) }},
		{"STRING (8 bytes, MurmurHash3 of the UTF-8 bytes)", `"hello world"`, "",
			func(k *kinetica.RecordKey) { k.AddString("hello world") }},
		{"CHAR(16) (16 bytes, reversed)", `"ABCDEF"`, "'F'(46) 'E'(45) 'D'(44) 'C'(43) 'B'(42) 'A'(41), zero-padded",
			func(k *kinetica.RecordKey) { k.AddChar("ABCDEF", 16) }},
		{"DATE (4 bytes, packed)", `"2024-06-15"`, "(year-1900)<<21 | month<<17 | day<<12 | day_of_year<<3 | weekday",
			func(k *kinetica.RecordKey) { k.AddDate("2024-06-15") }},
		{"DATETIME (8 bytes, packed)", `"2024-06-15 14:30:45.123"`,
			"(y-1900)<<53 | m<<49 | d<<44 | h<<39 | min<<33 | s<<27 | ms<<17 | day_of_year<<8 | weekday<<5",
			func(k *kinetica.RecordKey) { k.AddDateTime("2024-06-15 14:30:45.123") }},
		{"TIME (4 bytes, packed)", `"14:30:45.123"`, "hour<<26 | min<<20 | sec<<14 | ms<<4",
			func(k *kinetica.RecordKey) { k.AddTime("14:30:45.123") }},
		{"TIMESTAMP (8 bytes, packed as its UTC datetime)", "1718456645123 (2024-06-15 13:04:05.123 UTC)", "",
			func(k *kinetica.RecordKey) { k.AddTimestamp(1718456645123) }},
		{"IPV4 (4 bytes, packed)", `"192.168.1.100"`, "oct1<<24 | oct2<<16 | oct3<<8 | oct4",
			func(k *kinetica.RecordKey) { k.AddIPv4("192.168.1.100") }},
		{"UUID (16 bytes, reversed)", `"550e8400-e29b-41d4-a716-446655440000"`, "the 16 bytes of the UUID, reversed",
			func(k *kinetica.RecordKey) { k.AddUUID("550e8400-e29b-41d4-a716-446655440000") }},
		{"ULONG (8 bytes, little-endian)", `"42"`, "little-endian, as the server keys it",
			func(k *kinetica.RecordKey) { k.AddUlong("42") }},
		{"DECIMAL(18,4) (8 bytes, scaled)", `"12345.6789"`, "12345.6789 * 10^4 = 123456789",
			func(k *kinetica.RecordKey) { k.AddDecimal("12345.6789", 18, 4) }},
		{"DECIMAL(38,10) (12 bytes, scaled)", `"12345678901234567890.1234567890"`,
			"value * 10^10, its low 96 bits little-endian",
			func(k *kinetica.RecordKey) { k.AddDecimal("12345678901234567890.1234567890", 38, 10) }},
	} {
		key := kinetica.NewRecordKey(16)
		demo.add(key)
		key.ComputeHashes()
		fmt.Printf("%s:\n", demo.title)
		fmt.Printf("  Value: %s\n", demo.value)
		if demo.note != "" {
			fmt.Printf("  Note:  %s\n", demo.note)
		}
		fmt.Printf("  Bytes: % X\n", key.Bytes())
		fmt.Printf("  Hash:  0x%016X\n\n", key.RoutingHash())
	}

	fmt.Println("=== Summary ===")
	fmt.Println()
	fmt.Println("All shard key bytes are concatenated in column order and then")
	fmt.Println("hashed using MurmurHash3 x64 128 (seed 10) to produce the routing hash.")
	fmt.Println("The routing hash selects the rank that receives the record:")
	fmt.Println("  rank = routing_table[|hash % table_len|], shard index = rank - 1")
}

func slicesMin(values []int) int {
	lowest := values[0]
	for _, v := range values[1:] {
		lowest = min(lowest, v)
	}
	return lowest
}

func slicesMax(values []int) int {
	highest := values[0]
	for _, v := range values[1:] {
		highest = max(highest, v)
	}
	return highest
}
