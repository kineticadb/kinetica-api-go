// Example: shard-aware bulk insert of records holding every data type a
// shard key can have.
//
// The records are plain structs: the BulkInserter reads their columns, and
// their shard key, from their kinetica tags, once per type, and routes each
// record to the worker rank owning its shard. The table is sharded on id;
// its other columns show how each of the 18 key types is held in a Go
// struct (see example/shard_key_computation for how each is keyed):
//
//   - int, long, float, double, boolean, int8 and int16 as Go numbers;
//   - string and charN as strings;
//   - date, datetime and time as text, and timestamp as milliseconds;
//   - ipv4, uuid, ulong and decimal (of the default precision) as text.
//
// Run with: go run ./example/insert_all_sharded_types
//
// Environment variables:
//
//	KINETICA_URL       server URL (default http://localhost:9191)
//	KINETICA_USERNAME  user name (default user)
//	KINETICA_PASSWORD  password (default password)
//	TOTAL_RECORDS      records to insert (default 1000000)
//	NUM_THREADS        producer goroutines (default 4)
//	BATCH_SIZE         records per batch (default 50000)
//	NUM_WORKERS        flush workers (default 16)
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/kineticadb/kinetica-api-go/v7/example/common"
	"github.com/kineticadb/kinetica-api-go/v7/kinetica"
)

// AllTypesRecord holds a value of each of the 18 shardable types.
type AllTypesRecord struct {
	// Primitive types
	ID        int32   `kinetica:"id,primary_key,shard_key"`
	LongVal   int64   `kinetica:"long_val"`
	FloatVal  float32 `kinetica:"float_val"`
	DoubleVal float64 `kinetica:"double_val"`
	BoolVal   bool    `kinetica:"bool_val,boolean"`
	Int8Val   int8    `kinetica:"int8_val,int8"`
	Int16Val  int16   `kinetica:"int16_val,int16"`
	// String types
	StringVal string `kinetica:"string_val"`
	CharVal   string `kinetica:"char_val,char16"`
	// Date and time types
	DateVal      string `kinetica:"date_val,date"`
	DatetimeVal  string `kinetica:"datetime_val,datetime"`
	TimeVal      string `kinetica:"time_val,time"`
	TimestampVal int64  `kinetica:"timestamp_val,timestamp"`
	// Special types
	IPv4Val      string `kinetica:"ipv4_val,ipv4"`
	UUIDVal      string `kinetica:"uuid_val,uuid"`
	UlongVal     string `kinetica:"ulong_val,ulong"`
	DecimalSmall string `kinetica:"decimal_small,decimal"`
	// A tag cannot give a decimal's precision and scale, which hold a comma:
	// a wider decimal is held as text
	DecimalLarge string `kinetica:"decimal_large,char64"`
	// Not a key type
	Payload string `kinetica:"payload,char64"`
}

// generateRecord returns record idx of a producer, with deterministic
// values.
func generateRecord(idx, producer, recordsPerProducer int) AllTypesRecord {
	id := int32(producer*recordsPerProducer + idx)
	year, month, day := 2020+idx%5, 1+idx%12, 1+idx%28
	hour, minute, second, millis := idx%24, idx%60, (idx*7)%60, (idx*13)%1000
	return AllTypesRecord{
		ID:           id,
		LongVal:      int64(id)*1_000_000 + int64(producer),
		FloatVal:     float32(idx)*0.5 + float32(producer)*100,
		DoubleVal:    float64(idx)*0.123456789 + float64(producer)*1000,
		BoolVal:      idx%2 == 0,
		Int8Val:      int8(idx%256 - 128),
		Int16Val:     int16(idx%65536 - 32768),
		StringVal:    fmt.Sprintf("str_%d_%d", producer, idx),
		CharVal:      fmt.Sprintf("c%06d", id),
		DateVal:      fmt.Sprintf("%04d-%02d-%02d", year, month, day),
		DatetimeVal:  fmt.Sprintf("%04d-%02d-%02d %02d:%02d:%02d.%03d", year, month, day, hour, minute, second, millis),
		TimeVal:      fmt.Sprintf("%02d:%02d:%02d.%03d", hour, minute, second, millis),
		TimestampVal: time.Now().UnixMilli(),
		IPv4Val:      fmt.Sprintf("%d.%d.%d.%d", 10+idx%240, (idx/240)%256, producer%256, idx%256),
		UUIDVal: fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", uint32(id), uint16(idx%65536), uint16((idx*7)%65536),
			uint16((idx*13)%65536), (uint64(idx)*123456789)%0xFFFFFFFFFFFF),
		UlongVal:     strconv.FormatUint(uint64(idx)*1_000_000_000_000, 10),
		DecimalSmall: fmt.Sprintf("%d.%04d", idx%10000, (idx*7)%10000),
		DecimalLarge: fmt.Sprintf("%d.%010d", (uint64(idx)*1_000_000_000)%10_000_000_000_000_000, (uint64(idx)*123456789)%10_000_000_000),
		Payload:      fmt.Sprintf("payload_t%d_r%d", producer, idx),
	}
}

func envInt(name string, fallback int) int {
	if value, err := strconv.Atoi(os.Getenv(name)); err == nil {
		return value
	}
	return fallback
}

func main() {
	totalRecords := envInt("TOTAL_RECORDS", 1_000_000)
	numThreads := envInt("NUM_THREADS", 4)
	batchSize := envInt("BATCH_SIZE", 50_000)
	numWorkers := envInt("NUM_WORKERS", 16)
	recordsPerThread := totalRecords / numThreads

	const schemaName = "all_types_test"
	table := schemaName + ".all_sharded_types"
	url, options := common.GetConnectionConfig()

	fmt.Println("==============================================")
	fmt.Println(" Bulk Insert - All Sharded Data Types")
	fmt.Println("==============================================")
	fmt.Printf("  Kinetica URL:    %s\n  Table:           %s\n  Total Records:   %d\n", url, table, totalRecords)
	fmt.Printf("  Threads:         %d\n  Batch Size:      %d\n  Flush Workers:   %d\n\n", numThreads, batchSize, numWorkers)

	ctx := context.Background()
	db, err := kinetica.Connect(ctx, []string{url}, options)
	if err != nil {
		log.Fatalf("Connect: %v", err)
	}
	defer db.Close()

	fmt.Println("Setting up schema and table...")
	_, _ = db.ExecuteSqlRaw(ctx, "DROP SCHEMA IF EXISTS "+schemaName+" CASCADE", 0, -9999, "", nil)
	_, _ = db.CreateSchema(ctx, &kinetica.CreateSchemaRequest{SchemaName: schemaName, Options: map[string]string{}})
	recordType, err := kinetica.NewTypeFromStruct[AllTypesRecord]("all_types_record")
	if err != nil {
		log.Fatal(err)
	}
	typeID, err := recordType.Create(ctx, db)
	if err != nil {
		log.Fatalf("Create type: %v", err)
	}
	if _, err := db.CreateTableRawWithOpts(ctx, table, typeID, nil); err != nil {
		log.Fatalf("Create table: %v", err)
	}
	fmt.Printf("  Type ID: %s\n  Table created\n\n", typeID)

	inserter, err := kinetica.NewBulkInserterWithOptions(db, table, batchSize, numWorkers, nil)
	if err != nil {
		log.Fatalf("NewBulkInserterWithOptions: %v", err)
	}
	fmt.Printf("Routed by %v over %d shards and %d worker ranks\n\n",
		inserter.GetShardColumnNames(), inserter.GetRoutingTableSize(), inserter.GetWorkerCount())

	fmt.Println("Starting bulk insert...")
	start := time.Now()
	var wg sync.WaitGroup
	for producer := 0; producer < numThreads; producer++ {
		wg.Add(1)
		go func(producer int) {
			defer wg.Done()
			for i := 0; i < recordsPerThread; i++ {
				// The struct's tags give its columns and its shard key
				if err := inserter.Insert(generateRecord(i, producer, recordsPerThread)); err != nil {
					log.Fatalf("Insert: %v", err)
				}
			}
		}(producer)
	}
	wg.Wait()

	fmt.Println("All producers done, flushing...")
	// Close returns an *InsertErrors when batches failed since the last flush;
	// the error queue holds them too
	if err := inserter.Close(); err != nil {
		var failed *kinetica.InsertErrors
		if !errors.As(err, &failed) {
			log.Fatalf("Close: %v", err)
		}
		log.Printf("%d record(s) failed: %v", len(failed.Records), failed)
	}
	for _, e := range inserter.DrainErrors() {
		log.Printf("FAILED: %v", &e)
	}
	elapsed := time.Since(start)
	inserted := inserter.GetCountInserted()
	count, err := db.ExecuteSqlMap(ctx, "SELECT COUNT(*) AS n FROM "+table, 0, 1)
	if err != nil {
		log.Fatalf("SELECT COUNT(*): %v", err)
	}

	fmt.Println()
	fmt.Println("==============================================")
	fmt.Println(" BULK INSERT COMPLETE")
	fmt.Println("==============================================")
	fmt.Printf("Total Records Inserted: %d\n", inserted)
	fmt.Printf("Table Row Count:        %v\n", (*count.ResultsMap)[0]["n"])
	fmt.Printf("Time Elapsed:           %.2f seconds\n", elapsed.Seconds())
	fmt.Printf("Throughput:             %.2f rec/s\n", float64(inserted)/elapsed.Seconds())
	fmt.Println("==============================================")
	fmt.Println(`
All 18 shardable types in the record:
  Primitive types:  id (int, the shard key), long_val (long), float_val (float),
                    double_val (double), bool_val (boolean), int8_val (int8), int16_val (int16)
  String types:     string_val (string), char_val (char16)
  Date/time types:  date_val (date), datetime_val (datetime), time_val (time),
                    timestamp_val (timestamp)
  Special types:    ipv4_val (ipv4), uuid_val (uuid), ulong_val (ulong),
                    decimal_small (decimal), decimal_large (char64)`)
}
