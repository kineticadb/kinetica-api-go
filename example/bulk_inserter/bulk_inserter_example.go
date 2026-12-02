package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"sync/atomic"
	"time"

	"github.com/kineticadb/kinetica-api-go/v7/kinetica" // Update to your actual package path if different
)

const (
	tableName    = "bulk_inserter_benchmark"
	totalRecords = 1000000 // 1 Million records
	batchSize    = 10000   // Records per batch
	workers      = 8       // Number of concurrent background flushes
)

// getEnvOrDefault looks up an environment variable by key.
// If it exists and is set, it returns the value; otherwise, it returns the fallback.
func getEnvOrDefault(key, fallback string) string {
	if value, exists := os.LookupEnv(key); exists {
		return value
	}
	return fallback
}

func main() {
	// Read connection parameters from environment variables, using defaults if not set
	url := getEnvOrDefault("KINETICA_URL", "http://127.0.0.1:9191")
	username := getEnvOrDefault("KINETICA_USERNAME", "user")
	password := getEnvOrDefault("KINETICA_PASSWORD", "password")

	fmt.Printf("Connecting to Kinetica at %s as user '%s'...\n", url, username)

	// 1. Initialize Kinetica Client Connection
	options := &kinetica.KineticaOptions{
		Username:           username,
		Password:           password,
		ByPassSslCertCheck: true,
	}

	ctx := context.Background()
	db := kinetica.NewWithOptions(ctx, url, options)

	// ---------------------------------------------------------
	// 2. Clear existing table (if any) to ensure fresh data
	// ---------------------------------------------------------
	fmt.Printf("\n--- Cleaning up existing table '%s' ---\n", tableName)
	clearOpts := kinetica.NewDefaultClearTableOptions()
	clearOpts.NoErrorIfNotExists = true
	if _, err := db.ClearTableRawWithOpts(ctx, tableName, "", clearOpts); err != nil {
		log.Fatalf("Failed to clear table: %v", err)
	}
	fmt.Println("Cleanup complete.")

	// ---------------------------------------------------------
	// 3. Create the Table (and implicitly the Type)
	// ---------------------------------------------------------
	fmt.Printf("\n--- Initializing Table '%s' ---\n", tableName)

	// A type definition is a JSON string of arrays describing:
	// ["column_name", "data_type", "optional_properties..."]
	typeDef := `[
		["id", "int", "primary_key"],
		["timestamp", "long"],
		["name", "char32"],
		["score", "double"]
	]`

	// Set up table options
	tableOpts := kinetica.NewDefaultCreateTableOptions()

	// Use the helper method to ensure the type exists and create the table.
	// By passing an empty string "" for typeId, the SDK will automatically
	// hash the definition, check existence, and create it if necessary.
	tableResp, err := db.CreateTableWithType(
		ctx,
		tableName,
		"", // <--- Empty typeId forces the SDK to resolve or create it
		typeDef,
		"benchmark_type_label", // Label for the new type
		nil,                    // Additional properties map
		tableOpts,
	)
	if err != nil {
		log.Fatalf("Failed to create table via helper: %v", err)
	}

	fmt.Printf("Success! Table '%s' is ready. Resolved Type ID: '%s'\n", tableResp.TableName, tableResp.TypeId)

	// ---------------------------------------------------------
	// 4. Initialize the BulkInserter
	// ---------------------------------------------------------
	fmt.Println("\n--- Starting Bulk Inserter Benchmark ---")

	// Every buffered record is flushed every 2 seconds; each finished batch is
	// reported to the listener
	var batches atomic.Int64
	inserterOptions := kinetica.NewBulkInserterOptions().
		SetFlushOptions(kinetica.NewFlushOptions(false, 2)).
		SetBatchListener(kinetica.BatchListenerFunc(func(result *kinetica.BatchInsertionResult) {
			batches.Add(1)
		}))
	inserter, err := kinetica.NewBulkInserterWithOptions(db, tableName, batchSize, workers, inserterOptions)
	if err != nil {
		log.Fatalf("Failed to initialize BulkInserter: %v", err)
	}
	fmt.Printf("Multi-head: %t, worker queues: %d, routed by %v\n",
		inserter.IsMultiHeadEnabled(), inserter.GetWorkerCount(), inserter.GetShardColumnNames())

	// ---------------------------------------------------------
	// 5. Generate and Queue Records
	// ---------------------------------------------------------
	fmt.Printf("Queuing %d records into memory...\n", totalRecords)
	globalStartTime := time.Now()

	for i := 0; i < totalRecords; i++ {
		// Construct the record map matching our Type Definition
		record := map[string]interface{}{
			"id":        int32(i),
			"timestamp": time.Now().UnixNano() / int64(time.Millisecond),
			"name":      fmt.Sprintf("user_%d", i),
			"score":     100.5 + float64(i%100),
		}

		// Insert routes the record to the rank owning its shard and queues
		// it; the background workers encode and send the batches.
		if err := inserter.Insert(record); err != nil {
			log.Fatalf("Fatal insert error at record %d: %v", i, err)
		}

		if (i+1)%100000 == 0 {
			metrics := inserter.GetBackpressureMetrics()
			fmt.Printf("Queued %d / %d records (%d batches in flight)...\n", i+1, totalRecords, metrics.InFlightBatches)
		}
	}

	fmt.Println("All records queued. Waiting for background workers to finish flushing to Kinetica...")

	// 6. Close the inserter (Blocks until all background flushes are complete)
	// It returns an *InsertErrors when batches failed since the last flush,
	// with the first failure's message and URL, and the failed records
	if err := inserter.Close(); err != nil {
		var failed *kinetica.InsertErrors
		if !errors.As(err, &failed) {
			log.Fatalf("Failed to close BulkInserter safely: %v", err)
		}
		log.Printf("%d record(s) failed: %v", len(failed.Records), failed)
	}

	// Every failure, record errors included, is in the error queue
	for _, e := range inserter.DrainErrors() {
		log.Printf("FAILED: %d record(s) at %s: %s", e.RecordCount, e.WorkerURL, e.Message)
	}

	// ---------------------------------------------------------
	// 7. Print Overall Metrics
	// ---------------------------------------------------------
	durationSecs := time.Since(globalStartTime).Seconds()
	actualInserted := inserter.GetCountInserted()
	throughput := float64(actualInserted) / durationSecs

	fmt.Println("\n========================================")
	fmt.Println("          BENCHMARK RESULTS             ")
	fmt.Println("========================================")
	fmt.Printf("Total Records Attempted : %d\n", totalRecords)
	fmt.Printf("Total Records Inserted  : %d\n", actualInserted)
	fmt.Printf("Batches Sent            : %d\n", batches.Load())
	fmt.Printf("Total Time Elapsed      : %.2f seconds\n", durationSecs)
	fmt.Printf("Overall Throughput      : %.2f records/sec\n", throughput)
	fmt.Println("========================================")
}
