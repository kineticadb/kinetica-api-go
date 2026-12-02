// Example: shard-aware bulk insert into a table with a composite shard key.
//
// The BulkInserter routes each record straight to the worker rank that owns
// its shard, so the server need not redistribute it:
//
//  1. at construction it fetches the shard mapping (/admin/show/shards) and
//     the table's type (/show/table), whose shard key columns it reads;
//  2. for each record it builds the key from the record's shard key values,
//     here given by the record itself as a ShardKeyExtractor;
//  3. the key's hash picks a shard, and the shard mapping its rank.
//
// Run with: go run ./example/insert_sharded_aware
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
	"sync/atomic"
	"time"

	"github.com/kineticadb/kinetica-api-go/v7/example/common"
	"github.com/kineticadb/kinetica-api-go/v7/kinetica"
)

// ShardedRecord is a record of a table whose shard key is (id, region,
// category).
type ShardedRecord struct {
	ID        int32   `kinetica:"id,primary_key,shard_key"`
	Region    string  `kinetica:"region,char32,primary_key,shard_key"`
	Category  string  `kinetica:"category,char32,primary_key,shard_key"`
	Value     float64 `kinetica:"value"`
	Timestamp int64   `kinetica:"timestamp,timestamp"`
	Payload   string  `kinetica:"payload,char64"`
}

// GetShardKeyValues gives the record's shard key values, typed, so that the
// inserter need not read them from its fields.
func (r *ShardedRecord) GetShardKeyValues() kinetica.ShardKeyValues {
	return kinetica.ShardKeyValues{
		{Column: "id", Value: kinetica.NewShardKeyInt(r.ID)},
		{Column: "region", Value: kinetica.NewShardKeyString(r.Region)},
		{Column: "category", Value: kinetica.NewShardKeyString(r.Category)},
	}
}

var (
	regions    = []string{"us-east", "us-west", "eu-west", "eu-central", "ap-south", "ap-east"}
	categories = []string{"electronics", "clothing", "food", "home", "sports", "toys", "books", "auto"}
)

// generateRecord returns record idx of a producer, with varied regions and
// categories.
func generateRecord(idx, producer, recordsPerProducer int) *ShardedRecord {
	return &ShardedRecord{
		ID:        int32(producer*recordsPerProducer + idx),
		Region:    regions[idx%len(regions)],
		Category:  categories[(idx/len(regions))%len(categories)],
		Value:     float64(idx)*0.99 + float64(producer)*100,
		Timestamp: time.Now().UnixMilli(),
		Payload:   fmt.Sprintf("data_t%d_r%d", producer, idx),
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

	const schemaName = "sharded_test"
	table := schemaName + ".sharded_aware"
	url, options := common.GetConnectionConfig()

	fmt.Println("==============================================")
	fmt.Println(" Shard-Aware Bulk Insert - Composite Shard Key")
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
	recordType, err := kinetica.NewTypeFromStruct[ShardedRecord]("sharded_record")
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
	fmt.Printf("  Type ID: %s\n  Table created with composite shard key: (id, region, category)\n\n", typeID)

	// The inserter fetches the shard mapping and the table's type itself
	inserter, err := kinetica.NewBulkInserterWithOptions(db, table, batchSize, numWorkers, nil)
	if err != nil {
		log.Fatalf("NewBulkInserterWithOptions: %v", err)
	}
	fmt.Println("Shard Configuration:")
	fmt.Printf("  Shard columns: %v\n  Routing table size: %d shards\n  Worker ranks: %d\n\n",
		inserter.GetShardColumnNames(), inserter.GetRoutingTableSize(), inserter.GetWorkerCount())

	fmt.Println("Starting shard-aware bulk insert...")
	start := time.Now()
	var queued atomic.Int64
	var wg sync.WaitGroup
	for producer := 0; producer < numThreads; producer++ {
		wg.Add(1)
		go func(producer int) {
			defer wg.Done()
			for i := 0; i < recordsPerThread; i++ {
				// No routing key is given: the inserter takes it from the
				// record's GetShardKeyValues
				if err := inserter.Insert(generateRecord(i, producer, recordsPerThread)); err != nil {
					log.Fatalf("Insert: %v", err)
				}
			}
			queued.Add(int64(recordsPerThread))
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
	distribution, err := db.ExecuteSqlMap(ctx,
		"SELECT region, COUNT(*) AS cnt FROM "+table+" GROUP BY region ORDER BY region", 0, 100)
	if err != nil {
		log.Fatalf("SELECT ... GROUP BY region: %v", err)
	}

	fmt.Println()
	fmt.Println("==============================================")
	fmt.Println(" SHARD-AWARE BULK INSERT COMPLETE")
	fmt.Println("==============================================")
	fmt.Printf("Total Records Queued:   %d\n", queued.Load())
	fmt.Printf("Total Records Inserted: %d\n", inserted)
	fmt.Printf("Table Row Count:        %v\n", (*count.ResultsMap)[0]["n"])
	fmt.Printf("Time Elapsed:           %.2f seconds\n", elapsed.Seconds())
	fmt.Printf("Throughput:             %.2f rec/s\n", float64(inserted)/elapsed.Seconds())
	fmt.Println("==============================================")

	fmt.Println("\nDistribution by Region:")
	for _, row := range *distribution.ResultsMap {
		fmt.Printf("  %-12v %v\n", row["region"], row["cnt"])
	}
	fmt.Println("\nEach record went straight to the rank owning its shard, sparing the server")
	fmt.Println("the redistribution of records.")
}
