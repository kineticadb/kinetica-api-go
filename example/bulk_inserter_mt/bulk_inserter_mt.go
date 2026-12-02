// Multi-threaded BulkInserter benchmark: producer goroutines insert struct
// records concurrently, and the inserter routes each to the rank owning its
// shard.
//
// Run with: go run ./example/bulk_inserter_mt -threads 4 -workers 8 -batch 20000
//
// Environment variables: KINETICA_URL, KINETICA_USERNAME, KINETICA_PASSWORD.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"sync"
	"time"

	"net/http"
	_ "net/http/pprof"

	"github.com/kineticadb/kinetica-api-go/v7/kinetica"
)

const recordsPerThread = 1000000 // 1 Million records per thread

// BenchmarkRecord is a record of the benchmark's table; its fields are the
// table's columns, read from their avro tags.
type BenchmarkRecord struct {
	ID        int32   `avro:"id"`
	ThreadID  int32   `avro:"thread_id"`
	Timestamp int64   `avro:"timestamp"`
	Name      string  `avro:"name"`
	Score     float64 `avro:"score"`
}

func getEnvOrDefault(key, fallback string) string {
	if value, exists := os.LookupEnv(key); exists {
		return value
	}
	return fallback
}

func main() {
	numThreads := flag.Int("threads", 4, "Number of concurrent producer goroutines")
	flushWorkers := flag.Int("workers", 8, "Number of background flush workers")
	batchSize := flag.Int("batch", 20000, "Records per batch")
	tableName := flag.String("table", "bulk_inserter_multithread_struct", "Table to (re)create and fill")
	pprofAddress := flag.String("pprof", "localhost:6060", "Address of the pprof server; empty for none")
	mode := flag.String("mode", "routing-map", "How records are routed: routing-map (InsertStruct with the key "+
		"in a map), tags (Insert, the key read from the struct) or batch (InsertBatchOf of each producer's records)")
	parallelSends := flag.Bool("parallel-sends", false, "Send batches sharing a key at once (ParallelSendsPerRank); "+
		"by default a batch waits for the earlier ones holding one of its keys, so that they apply in order")
	noPrimaryKey := flag.Bool("no-pk", false, "Create the table without a primary key, so that it is randomly sharded "+
		"and its batches have no order to keep")
	flag.Parse()

	if *pprofAddress != "" {
		go func() {
			log.Printf("Starting pprof profiling server on http://%s", *pprofAddress)
			if err := http.ListenAndServe(*pprofAddress, nil); err != nil {
				log.Printf("pprof server failed: %v", err)
			}
		}()
	}

	url := getEnvOrDefault("KINETICA_URL", "http://127.0.0.1:9191")
	username := getEnvOrDefault("KINETICA_USERNAME", "user")
	password := getEnvOrDefault("KINETICA_PASSWORD", "password")

	fmt.Printf("Connecting to Kinetica at %s as user '%s'...\n", url, username)
	fmt.Printf("Configured for %d producer goroutines (%d records total), mode %s.\n",
		*numThreads, *numThreads*recordsPerThread, *mode)

	options := &kinetica.KineticaOptions{
		Username:           username,
		Password:           password,
		ByPassSslCertCheck: true,
	}

	ctx := context.Background()
	db := kinetica.NewWithOptions(ctx, url, options)

	fmt.Printf("\n--- Cleaning up existing table '%s' ---\n", *tableName)
	clearOpts := kinetica.NewDefaultClearTableOptions()
	clearOpts.NoErrorIfNotExists = true // Don't crash if it's the first time running

	if _, err := db.ClearTableRawWithOpts(ctx, *tableName, "", clearOpts); err != nil {
		log.Fatalf("Failed to clear existing table: %v", err)
	}

	// ---------------------------------------------------------
	// Table Creation
	// ---------------------------------------------------------
	fmt.Printf("\n--- Initializing Table '%s' ---\n", *tableName)

	idColumn := `["id", "int", "primary_key"]`
	if *noPrimaryKey {
		idColumn = `["id", "int"]`
	}
	typeDef := `[
		` + idColumn + `,
		["thread_id", "int"],
		["timestamp", "long"],
		["name", "char32"],
		["score", "double"]
	]`

	tableOpts := kinetica.NewDefaultCreateTableOptions()
	tableOpts.NoErrorIfExists = true

	tableResp, err := db.CreateTableWithType(
		ctx, *tableName, "", typeDef, "multithread_struct_benchmark_type", nil, tableOpts,
	)
	if err != nil {
		log.Fatalf("Failed to create table via helper: %v", err)
	}

	fmt.Printf("Success! Table '%s' is ready. Resolved Type ID: '%s'\n", tableResp.TableName, tableResp.TypeId)

	// ---------------------------------------------------------
	// Initialize the BulkInserter, flushing every buffered record every 2
	// seconds
	// ---------------------------------------------------------
	fmt.Printf("\n--- Starting Multi-threaded Bulk Inserter (STRUCT MODE) ---\n")

	inserterOptions := kinetica.NewBulkInserterOptions().SetFlushOptions(kinetica.NewFlushOptions(false, 2)).
		SetParallelSendsPerRank(*parallelSends)
	inserter, err := kinetica.NewBulkInserterWithOptions(db, *tableName, *batchSize, *flushWorkers, inserterOptions)
	if err != nil {
		log.Fatalf("Failed to initialize BulkInserter: %v", err)
	}
	fmt.Printf("Multi-head: %t, worker queues: %d, shard columns: %v\n",
		inserter.IsMultiHeadEnabled(), inserter.GetWorkerCount(), inserter.GetShardColumnNames())

	// ---------------------------------------------------------
	// Generate and Queue Records Concurrently
	// ---------------------------------------------------------
	var wg sync.WaitGroup
	totalExpected := *numThreads * recordsPerThread
	globalStartTime := time.Now()

	for t := 0; t < *numThreads; t++ {
		wg.Add(1)
		go func(threadID int) {
			defer wg.Done()
			idOffset := int32(threadID * recordsPerThread)

			// Pre-allocate the records of this producer
			records := make([]BenchmarkRecord, recordsPerThread)

			// Reuse a single map to give the router each record's key
			routingMap := make(map[string]any)

			for i := 0; i < recordsPerThread; i++ {
				id := idOffset + int32(i)

				records[i] = BenchmarkRecord{
					ID:        id,
					ThreadID:  int32(threadID),
					Timestamp: time.Now().UnixNano() / int64(time.Millisecond),
					Name:      fmt.Sprintf("user_%d_%d", threadID, i),
					Score:     100.5 + float64(i%100),
				}

				var err error
				switch *mode {
				case "routing-map":
					routingMap["id"] = id
					err = inserter.InsertStruct(&records[i], routingMap)
				case "tags":
					err = inserter.Insert(&records[i])
				default:
					continue
				}
				if err != nil {
					log.Printf("Thread %d fatal insert error at record %d: %v", threadID, i, err)
					return
				}

				if (i+1)%250000 == 0 {
					fmt.Printf("[Thread %d] Queued %d / %d records...\n", threadID, i+1, recordsPerThread)
				}
			}
			if *mode == "batch" {
				if err := kinetica.InsertBatchOf(inserter, records); err != nil {
					log.Printf("Thread %d fatal insert error: %v", threadID, err)
				}
			}
		}(t)
	}

	wg.Wait()
	fmt.Println("\nAll producer goroutines have finished queueing.")
	fmt.Println("Closing inserter to block and await final background flushes to Kinetica...")

	// Close returns an *InsertErrors when batches failed since the last flush;
	// the error queue holds them too
	if err := inserter.Close(); err != nil {
		var failed *kinetica.InsertErrors
		if !errors.As(err, &failed) {
			log.Fatalf("Failed to close BulkInserter safely: %v", err)
		}
		log.Printf("%d record(s) failed: %v", len(failed.Records), failed)
	}
	for _, e := range inserter.DrainErrors() {
		log.Printf("FAILED: %v", &e)
	}

	durationSecs := time.Since(globalStartTime).Seconds()
	actualInserted := inserter.GetCountInserted()
	throughput := float64(actualInserted) / durationSecs

	fmt.Println("\n========================================")
	fmt.Println("    STRUCT MULTI-THREAD BENCHMARK       ")
	fmt.Println("========================================")
	fmt.Printf("Configured Threads      : %d\n", *numThreads)
	fmt.Printf("Total Records Attempted : %d\n", totalExpected)
	fmt.Printf("Total Records Inserted  : %d\n", actualInserted)
	fmt.Printf("Total Time Elapsed      : %.2f seconds\n", durationSecs)
	fmt.Printf("Overall Throughput      : %.2f records/sec\n", throughput)
	fmt.Println("========================================")
}
