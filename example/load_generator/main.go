/// Kinetica Load Generator
///
/// A configurable multi-threaded load generator for benchmarking Kinetica bulk insert
/// performance.
///
/// # Environment Variables
///
/// Required:
/// - `KINETICA_URL` - Kinetica server URL
/// - `KINETICA_TABLE` - Target table name (will be created if not exists)
/// - `TOTAL_RECORDS` - Total number of records to insert
///
/// Optional:
/// - `KINETICA_USER` - Username (default: "user")
/// - `KINETICA_PASSWORD` - Password (default: "password")
/// - `KINETICA_BATCH_SIZE` - Records per batch (default: 10000)
/// - `KINETICA_MULTIHEAD` - Enable multi-head ingest (default: true)
/// - `SNAPPY` - Enable Snappy compression (default: true)
/// - `NUM_THREADS` - Number of producer threads (default: 1)
/// - `NUM_WORKERS` - Number of flush workers (default: 16)
/// - `MESSAGE_SIZE` - Payload size in bytes (default: 1024)
/// - `PAYLOAD_RANDOM` - Randomize payload each record (default: false)
/// - `BETTER_SCHEMA` - Use extended schema with threadId/localCount/nanosecond (default: false)
/// - `PROGRESS_INTERVAL_MS` - Progress report interval (default: 1000)
/// - `LOG_EVERY_N` - Log every N records (default: 0 = disabled)
/// - `CSV_OUTPUT` - Output CSV summary line (default: true)
/// - `TRUNCATE_TABLE` - Truncate table and exit (default: false)
///
/// # Example
///
/// ```bash
/// KINETICA_URL="http://localhost:9191" \
/// KINETICA_TABLE="test_load" \
/// TOTAL_RECORDS=1000000 \
/// NUM_THREADS=4 \
/// MESSAGE_SIZE=1024 \
/// go run main.go
/// ```

package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kineticadb/kinetica-api-go/v7/kinetica"
)

// ============================================================================
// Record Schemas
// ============================================================================

// IngestRecord is the basic ingest record schema:
//   - timestampMillis: long (TIMESTAMP property)
//   - source: int (DATA property)
//   - payload: bytes (DATA property)
type IngestRecord struct {
	TimestampMillis int64  `avro:"timestampMillis"`
	Source          int32  `avro:"source"`
	Payload         []byte `avro:"payload"`
}

// IngestRecord2 is the extended ingest record schema:
//   - timestampMillis: long (TIMESTAMP property)
//   - source: int (DATA property)
//   - threadId: int (DATA property)
//   - localCount: long (DATA property)
//   - nanosecond: long (DATA property)
//   - payload: bytes (DATA property)
type IngestRecord2 struct {
	TimestampMillis int64  `avro:"timestampMillis"`
	Source          int32  `avro:"source"`
	ThreadID        int32  `avro:"threadId"`
	LocalCount      int64  `avro:"localCount"`
	Nanosecond      int64  `avro:"nanosecond"`
	Payload         []byte `avro:"payload"`
}

// ============================================================================
// Configuration
// ============================================================================

type Config struct {
	URL                string
	Username           string
	Password           string
	TableName          string
	TotalRecords       int64
	BatchSize          int
	NumThreads         int
	NumWorkers         int
	MessageSize        int
	PayloadRandom      bool
	BetterSchema       bool
	UseMultihead       bool
	UseSnappy          bool
	ProgressIntervalMs int64
	LogEveryN          int64
	CSVOutput          bool
	TruncateTable      bool
}

func loadConfig() (*Config, error) {
	url, err := requireEnv("KINETICA_URL")
	if err != nil {
		return nil, err
	}

	tableName, err := requireEnv("KINETICA_TABLE")
	if err != nil {
		return nil, err
	}

	totalRecords, err := requireEnvInt64("TOTAL_RECORDS")
	if err != nil {
		return nil, err
	}

	return &Config{
		URL:                url,
		Username:           getEnvOrDefault("KINETICA_USER", "user"),
		Password:           getEnvOrDefault("KINETICA_PASSWORD", "password"),
		TableName:          tableName,
		TotalRecords:       totalRecords,
		BatchSize:          getEnvOrDefaultInt("KINETICA_BATCH_SIZE", 10000),
		NumThreads:         getEnvOrDefaultInt("NUM_THREADS", 1),
		NumWorkers:         getEnvOrDefaultInt("NUM_WORKERS", 16),
		MessageSize:        getEnvOrDefaultInt("MESSAGE_SIZE", 1024),
		PayloadRandom:      getEnvOrDefaultBool("PAYLOAD_RANDOM", false),
		BetterSchema:       getEnvOrDefaultBool("BETTER_SCHEMA", false),
		UseMultihead:       getEnvOrDefaultBool("KINETICA_MULTIHEAD", true),
		UseSnappy:          getEnvOrDefaultBool("SNAPPY", true),
		ProgressIntervalMs: getEnvOrDefaultInt64("PROGRESS_INTERVAL_MS", 1000),
		LogEveryN:          getEnvOrDefaultInt64("LOG_EVERY_N", 0),
		CSVOutput:          getEnvOrDefaultBool("CSV_OUTPUT", true),
		TruncateTable:      getEnvOrDefaultBool("TRUNCATE_TABLE", false),
	}, nil
}

// ============================================================================
// Environment Variable Helpers
// ============================================================================

func requireEnv(name string) (string, error) {
	value := os.Getenv(name)
	if value == "" {
		return "", fmt.Errorf("missing required environment variable: %s", name)
	}
	return value, nil
}

func requireEnvInt64(name string) (int64, error) {
	value, err := requireEnv(name)
	if err != nil {
		return 0, err
	}
	intVal, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("environment variable %s must be a valid long, but was: %s", name, value)
	}
	return intVal, nil
}

func getEnvOrDefault(name, defaultVal string) string {
	value := os.Getenv(name)
	if value == "" {
		return defaultVal
	}
	return value
}

func getEnvOrDefaultInt(name string, defaultVal int) int {
	value := os.Getenv(name)
	if value == "" {
		return defaultVal
	}
	intVal, err := strconv.Atoi(value)
	if err != nil {
		return defaultVal
	}
	return intVal
}

func getEnvOrDefaultInt64(name string, defaultVal int64) int64 {
	value := os.Getenv(name)
	if value == "" {
		return defaultVal
	}
	intVal, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return defaultVal
	}
	return intVal
}

func getEnvOrDefaultBool(name string, defaultVal bool) bool {
	value := os.Getenv(name)
	if value == "" {
		return defaultVal
	}
	v := strings.ToLower(value)
	return v == "true" || v == "t" || v == "yes" || v == "y" || v == "1"
}

// ============================================================================
// Timestamp formatting
// ============================================================================

func formatTimestamp() string {
	return time.Now().Format("2006-01-02 15:04:05")
}

// ============================================================================
// Random payload generation
// ============================================================================

func generateRandomPayload(size int) []byte {
	payload := make([]byte, size)
	rand.Read(payload)
	return payload
}

// ============================================================================
// Main
// ============================================================================

func main() {
	config, err := loadConfig()
	if err != nil {
		log.Fatalf("Configuration error: %v", err)
	}

	// Print startup info (unless CSV output mode)
	if !config.CSVOutput {
		fmt.Printf("Starting KineticaLoadGenerator (Go)\n"+
			"url=%s\n"+
			"table=%s\n"+
			"totalRecords=%d\n"+
			"messageSize=%d\n"+
			"payloadRandom=%v\n"+
			"numThreads=%d\n"+
			"batchSize=%d\n"+
			"progressIntervalMs=%d\n"+
			"logEveryN=%d\n"+
			"multihead=%v\n"+
			"snappy=%v\n"+
			"betterSchema=%v\n",
			config.URL, config.TableName, config.TotalRecords, config.MessageSize,
			config.PayloadRandom, config.NumThreads, config.BatchSize,
			config.ProgressIntervalMs, config.LogEveryN, config.UseMultihead,
			config.UseSnappy, config.BetterSchema)
	}

	// Connect to Kinetica
	ctx := context.Background()
	options := &kinetica.KineticaOptions{
		Username:           config.Username,
		Password:           config.Password,
		UseSnappy:          config.UseSnappy,
		ByPassSslCertCheck: true,
	}

	db := kinetica.NewWithOptions(ctx, config.URL, options)

	// Handle truncate table mode
	if config.TruncateTable {
		truncateSQL := fmt.Sprintf("TRUNCATE TABLE %s", config.TableName)
		_, err := db.ExecuteSqlMap(ctx, truncateSQL, 0, -9999)
		if err != nil {
			log.Fatalf("Failed to truncate table: %v", err)
		}
		fmt.Printf("Table %s truncated\n", config.TableName)
		os.Exit(0)
	}

	// Check if table exists, create if needed
	hasTableResp, err := db.HasTable(ctx, &kinetica.HasTableRequest{
		TableName: config.TableName,
		Options:   make(map[string]string),
	})
	if err != nil {
		log.Fatalf("Failed to check if table exists: %v", err)
	}

	if !hasTableResp.TableExists {
		// Extract schema name if qualified table name
		if dotPos := strings.Index(config.TableName, "."); dotPos != -1 {
			schemaName := config.TableName[:dotPos]
			fmt.Printf("Creating schema '%s'...\n", schemaName)
			_, _ = db.CreateSchema(ctx, &kinetica.CreateSchemaRequest{
				SchemaName: schemaName,
				Options:    make(map[string]string),
			})
		}

		// Create type based on schema choice
		var typeDef string
		var typeLabel string

		if config.BetterSchema {
			// Extended schema with threadId, localCount, nanosecond
			typeDef = `[
				["timestampMillis", "long"],
				["source", "int"],
				["threadId", "int"],
				["localCount", "long"],
				["nanosecond", "long"],
				["payload", "bytes"]
			]`
			typeLabel = "IngestRecord2"
		} else {
			// Basic schema
			typeDef = `[
				["timestampMillis", "long"],
				["source", "int"],
				["payload", "bytes"]
			]`
			typeLabel = "IngestRecord"
		}

		// Create table
		fmt.Printf("Creating table '%s'...\n", config.TableName)
		tableOpts := kinetica.NewDefaultCreateTableOptions()
		tableOpts.NoErrorIfExists = true

		_, err = db.CreateTableWithType(
			ctx, config.TableName, "", typeDef, typeLabel, nil, tableOpts,
		)
		if err != nil {
			log.Fatalf("Failed to create table: %v", err)
		}
	}

	// Global progress counter
	var globalInserted atomic.Int64

	// Start timestamp
	startTs := formatTimestamp()
	startTime := time.Now()

	// Progress reporter goroutine
	var progressDone chan struct{}
	if config.ProgressIntervalMs > 0 {
		progressDone = make(chan struct{})
		go func() {
			ticker := time.NewTicker(time.Duration(config.ProgressIntervalMs) * time.Millisecond)
			defer ticker.Stop()

			var lastCount int64 = 0
			for {
				select {
				case <-progressDone:
					return
				case <-ticker.C:
					total := globalInserted.Load()
					delta := total - lastCount
					lastCount = total

					rate := float64(delta) / (float64(config.ProgressIntervalMs) / 1000.0)
					elapsedSec := int64(time.Since(startTime).Seconds())

					if !config.CSVOutput {
						fmt.Printf("[PROGRESS] %s elapsed=%ds total=%d rate=%.2f rec/s\n",
							formatTimestamp(), elapsedSec, total, rate)
					}
				}
			}
		}()
	}

	// Initialize the BulkInserter: every buffered record is flushed every 2
	// seconds, and KINETICA_MULTIHEAD=false sends everything to the head node
	inserterOptions := kinetica.NewBulkInserterOptions().SetFlushOptions(kinetica.NewFlushOptions(false, 2))
	if !config.UseMultihead {
		inserterOptions.SetWorkerList(kinetica.NewWorkerListEmpty())
	}
	inserter, err := kinetica.NewBulkInserterWithOptions(
		db, config.TableName, config.BatchSize, config.NumWorkers, inserterOptions,
	)
	if err != nil {
		log.Fatalf("Failed to initialize BulkInserter: %v", err)
	}

	// Compute per-thread work slices
	basePerThread := config.TotalRecords / int64(config.NumThreads)
	remainder := config.TotalRecords % int64(config.NumThreads)

	// Barrier to synchronize thread start
	var startBarrier sync.WaitGroup
	startBarrier.Add(1)

	var wg sync.WaitGroup

	// How often threads update the global progress counter
	const progressBatch int64 = 10

	for t := 0; t < config.NumThreads; t++ {
		wg.Add(1)
		go func(threadID int) {
			defer wg.Done()

			// Wait for all threads to be ready
			startBarrier.Wait()

			// First 'remainder' threads get +1 record
			threadRecords := basePerThread
			if int64(threadID) < remainder {
				threadRecords++
			}

			// Pre-generate payload (reused unless payloadRandom is true)
			payload := generateRandomPayload(config.MessageSize)

			var localCount int64 = 0
			var lastReported int64 = 0

			for j := int64(0); j < threadRecords; j++ {
				now := time.Now().UnixMilli()
				nano := time.Now().UnixNano()

				// Optionally randomize payload each record
				if config.PayloadRandom {
					payload = generateRandomPayload(config.MessageSize)
				}

				var err error
				if config.BetterSchema {
					record := &IngestRecord2{
						TimestampMillis: now,
						Source:          int32(config.MessageSize),
						ThreadID:        int32(threadID),
						LocalCount:      localCount,
						Nanosecond:      nano,
						Payload:         payload,
					}
					// The table has no shard key: each record goes to a random shard
					err = inserter.Insert(record)
				} else {
					record := &IngestRecord{
						TimestampMillis: now,
						Source:          int32(config.MessageSize),
						Payload:         payload,
					}
					err = inserter.Insert(record)
				}

				if err != nil {
					log.Printf("Thread %d insert error: %v", threadID, err)
				}

				localCount++

				// Periodically bump the global progress counter in batches
				if localCount-lastReported >= progressBatch {
					delta := localCount - lastReported
					globalInserted.Add(delta)
					lastReported = localCount
				}

				// Optional logging for every N global records
				if config.LogEveryN > 0 {
					globalSoFar := globalInserted.Load()
					if globalSoFar > 0 && globalSoFar%config.LogEveryN == 0 {
						if !config.CSVOutput {
							fmt.Printf("[LOG] %s - approx %d records inserted so far (thread %d)\n",
								formatTimestamp(), globalSoFar, threadID)
						}
					}
				}
			}

			// Final progress update for any leftover below batch size
			leftover := localCount - lastReported
			if leftover > 0 {
				globalInserted.Add(leftover)
			}
		}(t)
	}

	// Release all threads to start
	startBarrier.Done()

	// Wait for all threads to finish
	wg.Wait()

	if !config.CSVOutput {
		fmt.Println("All threads finished; flushing BulkInserter...")
	}

	// Stop progress reporter
	if progressDone != nil {
		close(progressDone)
	}

	// Close the inserter (blocks until all background flushes complete)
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

	// Final summary
	elapsedMs := float64(time.Since(startTime).Milliseconds())
	elapsedSec := elapsedMs / 1000.0
	finalTotal := globalInserted.Load()
	avgRate := float64(0)
	if elapsedSec > 0 {
		avgRate = float64(finalTotal) / elapsedSec
	}
	endTs := formatTimestamp()

	// CSV output
	if config.CSVOutput {
		hostname, _ := os.Hostname()
		if hostname == "" {
			hostname = "Unknown"
		}

		fmt.Fprintf(os.Stderr,
			"%s,%s,%s,%s,GoAPI,%d,%d,%d,%d,%.2f,%.2f\n",
			startTs, hostname, config.URL, config.TableName,
			config.TotalRecords, config.MessageSize, config.NumThreads, config.BatchSize,
			elapsedSec, avgRate)
	}

	fmt.Println("----------------------------------------------------")
	fmt.Printf("[SUMMARY] Start: %s\n", startTs)
	fmt.Printf("[SUMMARY] End: %s\n", endTs)
	fmt.Printf("[SUMMARY] Go URL: %s\n", config.URL)
	fmt.Printf("[SUMMARY] Total Records: %d\n", finalTotal)
	fmt.Printf("[SUMMARY] Batch Size: %d\n", config.BatchSize)
	fmt.Printf("[SUMMARY] Payload Size: %d\n", config.MessageSize)
	fmt.Printf("[SUMMARY] Number of Threads: %d\n", config.NumThreads)
	fmt.Printf("[SUMMARY] Elapsed Time: %.2f sec\n", elapsedSec)
	fmt.Printf("[SUMMARY] Average Rate: %.2f rec/s\n", avgRate)
	fmt.Println("----------------------------------------------------")
	fmt.Println("Done.")
}
