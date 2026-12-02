// Example: multi-threaded bulk insert of JSON records.
//
// Producer goroutines hand JSON objects, as text, to a JSON BulkInserter:
// each record goes to the rank of a random shard, and each batch is sent as
// one JSON array to the rank's /insert/records/json. The inserter, not the
// producers, batches, routes and sends the records.
//
// Run with: go run ./example/bulk_insert_mt_json
//
// Environment variables:
//
//	KINETICA_URL       server URL (default http://localhost:9191)
//	KINETICA_USERNAME  user name (default user)
//	KINETICA_PASSWORD  password (default password)
//	RECORDS_PER_THREAD records per producer (default 1000000)
//	NUM_THREADS        producer goroutines (default 4)
//	BATCH_SIZE         records per batch (default 10000)
//	NUM_WORKERS        flush workers (default 8)
package main

import (
	"context"
	"encoding/json"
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

// BenchmarkRecord is the table's record, written as JSON.
type BenchmarkRecord struct {
	ID        int32   `json:"id" kinetica:"id,primary_key"`
	ThreadID  int32   `json:"thread_id" kinetica:"thread_id"`
	Timestamp int64   `json:"timestamp" kinetica:"timestamp"`
	Name      string  `json:"name" kinetica:"name,char32"`
	Score     float64 `json:"score" kinetica:"score"`
}

func envInt(name string, fallback int) int {
	if value, err := strconv.Atoi(os.Getenv(name)); err == nil {
		return value
	}
	return fallback
}

func main() {
	recordsPerThread := envInt("RECORDS_PER_THREAD", 1_000_000)
	threads := envInt("NUM_THREADS", 4)
	batchSize := envInt("BATCH_SIZE", 10_000)
	workers := envInt("NUM_WORKERS", 8)
	const schemaName = "bulk_insert_mt_json"
	table := schemaName + ".mt_bench_go_json"

	url, options := common.GetConnectionConfig()
	ctx := context.Background()
	db, err := kinetica.Connect(ctx, []string{url}, options)
	if err != nil {
		log.Fatalf("Connect: %v", err)
	}
	defer db.Close()

	fmt.Printf("--- Initializing Schema and Table '%s' (JSON Encoding) ---\n", table)
	_, _ = db.ExecuteSqlRaw(ctx, "DROP SCHEMA IF EXISTS "+schemaName+" CASCADE", 0, -9999, "", nil)
	_, _ = db.CreateSchema(ctx, &kinetica.CreateSchemaRequest{SchemaName: schemaName, Options: map[string]string{}})
	recordType, err := kinetica.NewTypeFromStruct[BenchmarkRecord]("bench_type_json")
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

	inserter, err := kinetica.NewBulkInserterJSON(ctx, db, table, batchSize, workers, nil, kinetica.DefaultJSONOptions())
	if err != nil {
		log.Fatalf("NewBulkInserterJSON: %v", err)
	}

	fmt.Printf("Starting %d goroutines to insert %d records each (%d total) using JSON encoding...\n",
		threads, recordsPerThread, threads*recordsPerThread)
	start := time.Now()
	var wg sync.WaitGroup
	for t := 0; t < threads; t++ {
		wg.Add(1)
		go func(t int) {
			defer wg.Done()
			for i := 0; i < recordsPerThread; i++ {
				id := int32(t*recordsPerThread + i)
				text, err := json.Marshal(BenchmarkRecord{
					ID: id, ThreadID: int32(t), Timestamp: time.Now().UnixMilli(), Name: fmt.Sprintf("u_%d", id), Score: 1,
				})
				if err != nil {
					log.Fatal(err)
				}
				// The text as it is: []byte, string and json.RawMessage
				// are all taken
				if err := inserter.Insert(text); err != nil {
					log.Fatalf("Goroutine %d insert error: %v", t, err)
				}
			}
		}(t)
	}
	wg.Wait()
	// Close returns an *InsertErrors when batches failed since the last flush;
	// the error queue holds them too
	if err := inserter.Close(); err != nil {
		var failedBatches *kinetica.InsertErrors
		if !errors.As(err, &failedBatches) {
			log.Fatalf("Close: %v", err)
		}
		log.Printf("%d record(s) failed: %v", len(failedBatches.Records), failedBatches)
	}
	failed := inserter.DrainErrors()
	for _, e := range failed {
		log.Printf("FAILED: %v", &e)
	}

	elapsed := time.Since(start)
	inserted := inserter.GetCountInserted()
	attempted := threads * recordsPerThread
	fmt.Println("\n========================================")
	fmt.Println("  GO JSON BULK INSERT BENCHMARK        ")
	fmt.Println("========================================")
	fmt.Printf("Total Records Attempted : %d\n", attempted)
	fmt.Printf("Total Records Inserted  : %d\n", inserted)
	fmt.Printf("Success Rate            : %.2f%%\n", float64(inserted)/float64(attempted)*100)
	fmt.Printf("Total Time Elapsed      : %.2f seconds\n", elapsed.Seconds())
	fmt.Printf("Overall Throughput      : %.2f rec/s\n", float64(inserted)/elapsed.Seconds())
	fmt.Println("Encoding                : JSON")
	fmt.Println("========================================")
}
