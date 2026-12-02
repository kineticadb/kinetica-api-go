// Example: BatchingSQLClient - Bulk Loading with SQL INSERTs
//
// This example demonstrates kinetica.BatchingSQLClient, which batches INSERT
// statements run in a loop through the BulkInserter:
//  1. Loading records with plain INSERT statements, batched
//  2. Running other statements among them, which see every record
//  3. Upserting with SQLHints
//  4. Reading the statistics, and handling a flush that fails
//
// Build: go build -o bin/sql_batching ./example/sql_batching
// Run: ./bin/sql_batching
//
// Environment Variables:
//
//	KINETICA_URL      - Server URL (default: http://localhost:9191)
//	KINETICA_USERNAME - Username (default: user)
//	KINETICA_PASSWORD - Password (default: password)
package main

import (
	"context"
	"errors"
	"fmt"
	"log"

	"github.com/kineticadb/kinetica-api-go/v7/example/common"
	"github.com/kineticadb/kinetica-api-go/v7/kinetica"
)

const records = 20000

func main() {
	fmt.Println("=== Kinetica BatchingSQLClient Example ===")
	fmt.Println()

	url, options := common.GetConnectionConfig()
	ctx := context.Background()
	db, err := kinetica.Connect(ctx, []string{url}, options)
	if err != nil {
		log.Fatalf("Failed to connect: %v", err)
	}
	defer db.Close()

	schemaName := "sql_batching_demo"
	table := schemaName + ".events"
	_, _ = db.Execute(ctx, "DROP SCHEMA IF EXISTS "+schemaName+" CASCADE")
	if _, err := db.Execute(ctx, "CREATE SCHEMA "+schemaName); err != nil {
		log.Fatalf("Failed to create schema: %v", err)
	}
	defer func() {
		if _, err := db.Execute(ctx, "DROP SCHEMA IF EXISTS "+schemaName+" CASCADE"); err != nil {
			log.Printf("Failed to drop schema: %v", err)
		}
	}()
	if _, err := db.Execute(ctx, fmt.Sprintf(`CREATE TABLE %s (
		id INT NOT NULL,
		kind VARCHAR(16),
		amount DOUBLE,
		created_at TIMESTAMP,
		PRIMARY KEY (id)
	)`, table)); err != nil {
		log.Fatalf("Failed to create table: %v", err)
	}

	// ========================================
	// Part 1 and 2: Batched INSERTs, and a query among them
	// ========================================
	fmt.Printf("Part 1: Running %d INSERT statements, batched 5000 at a time...\n", records)
	client, err := kinetica.NewBatchingSQLClient(db, 5000, 4)
	if err != nil {
		log.Fatalf("Failed to create the client: %v", err)
	}
	for i := 0; i < records; i++ {
		statement := fmt.Sprintf("INSERT INTO %s (id, kind, amount, created_at) VALUES (%d, 'kind_%d', %d.25, %d)",
			table, i, i%5, i, 1700000000000+int64(i))
		// An INSERT is buffered: no result
		if _, err := client.Execute(ctx, statement); err != nil {
			log.Fatalf("Failed to insert: %v", err)
		}
		if i == records/2 {
			// Any other statement first flushes what is buffered, so it
			// sees every record so far
			result, err := client.Execute(ctx, "SELECT COUNT(*) FROM "+table)
			if err != nil {
				log.Fatalf("Failed to count: %v", err)
			}
			count, _ := kinetica.SQLResultScalar[int64](result)
			fmt.Printf("  Part 2: after %d INSERTs, the table holds %d records\n", i+1, count)
		}
	}
	fmt.Printf("  Records buffered before close: %d\n", client.PendingCount())
	stats, err := client.Close(ctx)
	if err != nil {
		log.Fatalf("Failed to flush: %v", err)
	}
	fmt.Printf("  %d INSERTs: %d inserted in %d flushes, %d ms, %.0f records/s\n",
		stats.InsertCount, stats.RecordsInserted, stats.FlushCount, stats.ElapsedMs, stats.RecordsPerSecond)

	// ========================================
	// Part 3: Upserts
	// ========================================
	fmt.Println("\nPart 3: Upserting with SQLHints...")
	upserts, err := kinetica.NewBatchingSQLClient(db, 1000, 4,
		kinetica.WithBatchingHints(kinetica.NewSQLHints().SetUpdateOnExistingPK(true)))
	if err != nil {
		log.Fatalf("Failed to create the client: %v", err)
	}
	for i := 0; i < 3000; i++ {
		statement := fmt.Sprintf("INSERT INTO %s (id, kind, amount, created_at) VALUES (%d, 'updated', 0, %d)",
			table, i, 1800000000000+int64(i))
		if _, err := upserts.Execute(ctx, statement); err != nil {
			log.Fatalf("Failed to upsert: %v", err)
		}
	}
	stats, err = upserts.Close(ctx)
	if err != nil {
		log.Fatalf("Failed to flush: %v", err)
	}
	fmt.Printf("  %d updated, %d inserted\n", stats.RecordsUpdated, stats.RecordsInserted)

	// ========================================
	// Part 4: A flush that fails
	// ========================================
	fmt.Println("\nPart 4: Handling records the table refuses...")
	failing, err := kinetica.NewBatchingSQLClient(db, 100, 1)
	if err != nil {
		log.Fatalf("Failed to create the client: %v", err)
	}
	// No id: the record cannot be inserted
	if _, err := failing.Execute(ctx, fmt.Sprintf("INSERT INTO %s (kind) VALUES ('no id')", table)); err != nil {
		log.Fatalf("Failed to buffer: %v", err)
	}
	_, err = failing.Close(ctx)
	var flushErr *kinetica.BatchingFlushError
	if errors.As(err, &flushErr) {
		fmt.Printf("  %d records of %s were refused: %s\n", flushErr.FailedRecordCount, flushErr.Table, flushErr.Errors[0].Message)
	}

	fmt.Println("\n=== BatchingSQLClient Example Complete ===")
}
