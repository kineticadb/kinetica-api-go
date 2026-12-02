// Example: the BulkInserter with every feature at work together.
//
//   - several producers inserting at once;
//   - a monitor reporting throughput, queue depth and errors as they change;
//   - in-flight permits bounding the batches in flight;
//   - a batch listener gathering timings;
//   - the error and warning queues, and an account of every record: each
//     one generated is inserted, updated or counted as failed;
//   - a graceful shutdown on Ctrl+C.
//
// Run with: go run ./example/bulk_inserter_full_integration
//
// Environment variables (connection: KINETICA_URL, KINETICA_USERNAME,
// KINETICA_PASSWORD):
//
//	RECORDS_PER_PRODUCER  records each producer generates (default 1000000)
//	NUM_PRODUCERS         producer goroutines (default 3)
//	BATCH_SIZE            BulkInserter batch size (default 10000)
//	NUM_WORKERS           flush workers (default 8)
//	MAX_IN_FLIGHT         in-flight permits (default 50)
//	MONITOR_INTERVAL_MS   monitor interval in ms (default 500)
//
// It exits with 2 if a record is unaccounted for, and 1 if records failed.
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kineticadb/kinetica-api-go/v7/example/common"
	"github.com/kineticadb/kinetica-api-go/v7/kinetica"
)

// config is the example's configuration.
type config struct {
	recordsPerProducer, producers, batchSize, workers, maxInFlight int
	monitorInterval                                                time.Duration
}

func envInt(name string, fallback int) int {
	if value, err := strconv.Atoi(os.Getenv(name)); err == nil {
		return value
	}
	return fallback
}

func configFromEnv() config {
	return config{
		recordsPerProducer: envInt("RECORDS_PER_PRODUCER", 1_000_000),
		producers:          envInt("NUM_PRODUCERS", 3),
		batchSize:          envInt("BATCH_SIZE", 10_000),
		workers:            envInt("NUM_WORKERS", 8),
		maxInFlight:        envInt("MAX_IN_FLIGHT", 50),
		monitorInterval:    time.Duration(envInt("MONITOR_INTERVAL_MS", 500)) * time.Millisecond,
	}
}

// SensorReading is a reading from an IoT device, sharded on (sensor_id,
// location), which it gives itself.
type SensorReading struct {
	SensorID    int32   `kinetica:"sensor_id,shard_key"`
	Location    string  `kinetica:"location,shard_key"`
	Temperature float64 `kinetica:"temperature"`
	Humidity    float64 `kinetica:"humidity"`
	Timestamp   int64   `kinetica:"timestamp"`
}

// GetShardKeyValues gives the reading's shard key values.
func (r *SensorReading) GetShardKeyValues() kinetica.ShardKeyValues {
	return kinetica.ShardKeyValues{
		{Column: "sensor_id", Value: kinetica.NewShardKeyInt(r.SensorID)},
		{Column: "location", Value: kinetica.NewShardKeyString(r.Location)},
	}
}

// batchStats is a BatchInsertionListener gathering batch timings.
type batchStats struct {
	batches, records, failed atomic.Int64
	encode, network          atomic.Int64 // nanoseconds
}

func (s *batchStats) OnBatchInserted(result *kinetica.BatchInsertionResult) {
	s.batches.Add(1)
	s.records.Add(int64(result.BatchSize))
	s.encode.Add(int64(result.EncodeTime))
	s.network.Add(int64(result.NetworkTime))
	if !result.Success {
		s.failed.Add(1)
	}
}

func (s *batchStats) average(total *atomic.Int64) time.Duration {
	if n := s.batches.Load(); n > 0 {
		return time.Duration(total.Load() / n)
	}
	return 0
}

var locations = []string{"warehouse-a", "warehouse-b", "factory-1", "factory-2", "office-hq", "office-branch",
	"datacenter-1", "datacenter-2"}

// produce inserts n readings, a thousand at a time, until done or ctx ends,
// and returns how many it generated.
func produce(ctx context.Context, producer int, inserter *kinetica.BulkInserter, n int) (int, error) {
	const chunk = 1000
	sensorID := int32(producer * 10000)
	sent := 0
	for sent < n && ctx.Err() == nil {
		readings := make([]*SensorReading, min(chunk, n-sent))
		for i := range readings {
			sensorID++
			readings[i] = &SensorReading{
				SensorID:    sensorID,
				Location:    locations[i%len(locations)],
				Temperature: 20 + float64(sensorID%15),
				Humidity:    40 + float64(sensorID%30),
				Timestamp:   time.Now().UnixMilli(),
			}
		}
		if err := kinetica.InsertBatchOf(inserter, readings); err != nil {
			return sent, err
		}
		sent += len(readings)
	}
	return sent, nil
}

func main() {
	cfg := configFromEnv()
	url, options := common.GetConnectionConfig()
	fmt.Println("BULKINSERTER FULL INTEGRATION EXAMPLE")
	fmt.Printf("  Kinetica URL: %s\n  Producers: %d\n  Records per producer: %d\n  Total records: %d\n",
		url, cfg.producers, cfg.recordsPerProducer, cfg.producers*cfg.recordsPerProducer)
	fmt.Printf("  Batch size: %d\n  Flush workers: %d\n  Max in-flight batches: %d\n\n", cfg.batchSize, cfg.workers, cfg.maxInFlight)

	ctx := context.Background()
	db, err := kinetica.Connect(ctx, []string{url}, options)
	if err != nil {
		log.Fatalf("Connect: %v", err)
	}
	defer db.Close()

	const schemaName = "test_schema"
	table := schemaName + ".integration_test"
	_, _ = db.CreateSchema(ctx, &kinetica.CreateSchemaRequest{SchemaName: schemaName, Options: map[string]string{}})
	_, _ = db.ExecuteSqlRaw(ctx, "DROP TABLE IF EXISTS "+table, 0, -9999, "", nil)
	recordType, err := kinetica.NewTypeFromStruct[SensorReading]("integration_test_type")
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
	fmt.Println("Table created:", table)

	// The inserter, with every feature on
	stats := &batchStats{}
	inserter, err := kinetica.NewBulkInserterWithOptions(db, table, cfg.batchSize, cfg.workers,
		kinetica.NewBulkInserterOptions().
			SetMaxInFlightBatches(cfg.maxInFlight).
			SetMaxRetries(3).
			SetReturnIndividualErrors(true).
			SetAllowPartialBatch(true).
			SetFlushOptions(kinetica.NewFlushOptions(false, 30)).
			SetBatchListener(stats))
	if err != nil {
		log.Fatalf("NewBulkInserterWithOptions: %v", err)
	}
	fmt.Printf("BulkInserter created: %d worker queues, multi-head %t, %d shard columns\n\n",
		inserter.GetWorkerCount(), inserter.IsMultiHeadEnabled(), inserter.GetShardColumnCount())

	// Shutdown on Ctrl+C
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt)
	defer stop()

	// The monitor
	monitorDone := make(chan struct{})
	monitorStopped := make(chan struct{})
	start := time.Now()
	go func() {
		defer close(monitorStopped)
		ticker := time.NewTicker(cfg.monitorInterval)
		defer ticker.Stop()
		previous, previousTime := int64(0), time.Now()
		for {
			select {
			case <-monitorDone:
				return
			case now := <-ticker.C:
				inserted := inserter.GetCountInserted()
				rate := float64(inserted-previous) / now.Sub(previousTime).Seconds()
				previous, previousTime = inserted, now
				metrics := inserter.GetBackpressureMetrics()
				fmt.Printf("\r[%6.1fs] Inserted: %10s | Rate: %10.0f/s | Queue: %3d (%5.1f%%) | Errors: %d   ",
					time.Since(start).Seconds(), formatNumber(inserted), rate, metrics.PendingBatches, metrics.UtilizationPct,
					inserter.GetErrorCount())
			}
		}
	}()

	// The producers
	fmt.Printf("Starting %d producers...\n", cfg.producers)
	var produced atomic.Int64
	var wg sync.WaitGroup
	for p := 0; p < cfg.producers; p++ {
		wg.Add(1)
		go func(p int) {
			defer wg.Done()
			n, err := produce(ctx, p, inserter, cfg.recordsPerProducer)
			produced.Add(int64(n))
			if err != nil {
				log.Printf("\nProducer %d error: %v", p, err)
			}
		}(p)
	}
	wg.Wait()
	produceTime := time.Since(start)
	close(monitorDone)
	<-monitorStopped

	fmt.Println("\n\nProducers complete. Flushing remaining batches...")
	fmt.Printf("Pre-flush state:\n  Buffered records (not yet sent): %d\n  Pending batches: %d\n  Estimated in-flight records: %d\n",
		inserter.GetBufferedRecordCount(), inserter.GetPendingBatches(), inserter.GetInFlightRecordEstimate())
	flushStart := time.Now()
	// Close waits for every batch, however long it takes: each record is
	// then inserted, updated or in the error queue
	if err := inserter.Close(); err != nil {
		log.Printf("Close: %v", err)
	}
	flushTime, totalTime := time.Since(flushStart), time.Since(start)

	failed := int64(inserter.GetFailedRecordCount())
	inserted, updated := inserter.GetCountInserted(), inserter.GetCountUpdated()
	accounted := inserted + updated + failed
	errs, warnings := inserter.DrainErrors(), inserter.DrainWarnings()

	fmt.Println("\nFINAL RESULTS")
	fmt.Printf("  Records:  generated %s, inserted %s, updated %s, failed %s, accounted %s\n",
		formatNumber(produced.Load()), formatNumber(inserted), formatNumber(updated), formatNumber(failed), formatNumber(accounted))
	fmt.Printf("  Timing:   produce %.2fs, flush %.2fs, total %.2fs\n", produceTime.Seconds(), flushTime.Seconds(),
		totalTime.Seconds())
	fmt.Printf("  Throughput: %.0f rec/s\n", float64(inserted+updated)/totalTime.Seconds())
	fmt.Printf("  Batches:  %d sent, %d failed, encode %v and network %v on average\n", stats.batches.Load(),
		stats.failed.Load(), stats.average(&stats.encode), stats.average(&stats.network))
	fmt.Printf("  Errors:   %d, warnings: %d\n", len(errs), len(warnings))
	for i, e := range errs {
		if i == 5 {
			break
		}
		fmt.Printf("    %d. %s (%d records)\n", i+1, e.Message, e.RecordCount)
	}

	_, _ = db.ExecuteSqlRaw(context.Background(), "DROP TABLE IF EXISTS "+table, 0, -9999, "", nil)

	switch unaccounted := produced.Load() - accounted; {
	case unaccounted > 0:
		fmt.Printf("\nCRITICAL: %d records were neither inserted nor reported as failed\n", unaccounted)
		os.Exit(2)
	case failed > 0:
		fmt.Printf("\nFAILED: %d records failed to insert; each is in the error queue\n", failed)
		os.Exit(1)
	}
	fmt.Printf("\nDATA INTEGRITY CHECK PASSED: all %s records inserted.\n", formatNumber(produced.Load()))
}

func formatNumber(n int64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.2fM", float64(n)/1e6)
	case n >= 1_000:
		return fmt.Sprintf("%.2fK", float64(n)/1e3)
	}
	return strconv.FormatInt(n, 10)
}
