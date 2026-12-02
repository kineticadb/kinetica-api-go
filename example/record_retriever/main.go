// Example demonstrating the use of RecordRetriever for efficient record retrieval.
//
// This example:
//  1. Creates a table with shard key columns
//  2. Inserts data through the head node, which shards it
//  3. Uses a RecordRetriever to fetch the records by shard key, each from the
//     worker rank that holds it
//
// Run with:
//
//	KINETICA_URL="http://localhost:9191" go run ./example/record_retriever
package main

import (
	"context"
	"fmt"
	"log"

	"github.com/kineticadb/kinetica-api-go/v7/example/common"
	"github.com/kineticadb/kinetica-api-go/v7/kinetica"
)

// TestRecord is a record with shard key columns.
type TestRecord struct {
	I8Val int8    `kinetica:"i8_val,int8"`
	I16Sk int16   `kinetica:"i16_sk,int16,shard_key"`
	S1    string  `kinetica:"s1,shard_key"`
	I162  int16   `kinetica:"i16_2,int16"`
	I1Sk  int32   `kinetica:"i1_sk,shard_key"`
	DSk   float64 `kinetica:"d_sk,shard_key"`
	FSk   float32 `kinetica:"f_sk,shard_key"`
}

// shardKeyValues returns the record's shard key values, in key order, each
// of its column's type: an int16 column takes an Int16.
func (r TestRecord) shardKeyValues() []kinetica.ShardKeyValue {
	return []kinetica.ShardKeyValue{
		kinetica.NewShardKeyInt16(r.I16Sk),
		kinetica.NewShardKeyString(r.S1),
		kinetica.NewShardKeyInt(r.I1Sk),
		kinetica.NewShardKeyDouble(r.DSk),
		kinetica.NewShardKeyFloat(r.FSk),
	}
}

const tableName = "test_shard_key_go"

func main() {
	fmt.Println("=== RecordRetriever Example (Go) ===")

	url, options := common.GetConnectionConfig()
	fmt.Printf("Connecting to Kinetica at: %s\n", url)
	fmt.Printf("Table name: %s\n\n", tableName)

	ctx := context.Background()
	db, err := kinetica.Connect(ctx, []string{url}, options)
	if err != nil {
		log.Fatalf("Failed to connect: %v", err)
	}
	defer db.Close()
	fmt.Println("Connected to Kinetica successfully!")

	// Clear any existing table
	_, err = db.ClearTable(ctx, &kinetica.ClearTableRequest{
		TableName: tableName,
		Options:   map[string]string{"no_error_if_not_exists": "true"},
	})
	if err != nil {
		log.Printf("Warning: Failed to clear table: %v", err)
	}

	// Create the type and the table
	recordType, err := kinetica.NewTypeFromStruct[TestRecord]("test_shard_key_type")
	if err != nil {
		log.Fatalf("Failed to describe the type: %v", err)
	}
	typeID, err := recordType.Create(ctx, db)
	if err != nil {
		log.Fatalf("Failed to create type: %v", err)
	}
	fmt.Printf("Created type: %s\n", typeID)
	if _, err := db.CreateTable(ctx, &kinetica.CreateTableRequest{TableName: tableName, TypeId: typeID,
		Options: map[string]string{}}); err != nil {
		log.Fatalf("Failed to create table: %v", err)
	}
	fmt.Printf("Created table: %s\n", tableName)

	// Indices on the shard key columns, for the key lookups, and on i8_val
	fmt.Println("Creating indices on shard key columns and i8_val...")
	for _, column := range []string{"i16_sk", "s1", "i1_sk", "d_sk", "f_sk", "i8_val"} {
		if _, err := db.AlterTable(ctx, &kinetica.AlterTableRequest{TableName: tableName, Action: "create_index",
			Value: column, Options: map[string]string{}}); err != nil {
			log.Printf("Warning: Failed to create index on %s: %v", column, err)
		}
	}
	fmt.Println("Indices created")

	testData := []TestRecord{
		{I8Val: 1, I16Sk: 100, S1: "A", I162: 200, I1Sk: 1000, DSk: 123.45, FSk: 67.89},
		{I8Val: 2, I16Sk: 101, S1: "Hello World", I162: 201, I1Sk: 2000, DSk: 234.56, FSk: 78.90},
		{I8Val: 3, I16Sk: 102, S1: "The quick brown fox", I162: 202, I1Sk: 3000, DSk: 345.67, FSk: 89.01},
		{I8Val: 4, I16Sk: 103, S1: "Java programming", I162: 203, I1Sk: 4000, DSk: 456.78, FSk: 90.12},
		{I8Val: 5, I16Sk: 104, S1: "Rust programming", I162: 204, I1Sk: 5000, DSk: 567.89, FSk: 1.23},
		{I8Val: 6, I16Sk: 105, S1: "Data structures", I162: 205, I1Sk: 6000, DSk: 678.90, FSk: 12.34},
		{I8Val: 7, I16Sk: 106, S1: "Object-oriented design", I162: 206, I1Sk: 7000, DSk: 789.01, FSk: 23.45},
		{I8Val: 8, I16Sk: 107, S1: "Big Data", I162: 207, I1Sk: 8000, DSk: 890.12, FSk: 34.56},
		{I8Val: 9, I16Sk: 108, S1: "Machine Learning", I162: 208, I1Sk: 9000, DSk: 901.23, FSk: 45.67},
		{I8Val: 10, I16Sk: 109, S1: "Cloud computing", I162: 209, I1Sk: 10000, DSk: 112.34, FSk: 56.78},
	}

	// Insert through the head node, which puts each record on the rank its
	// key shards to
	fmt.Printf("\nInserting %d records...\n", len(testData))
	inserted, err := kinetica.InsertRecordsTyped(ctx, db, tableName, testData, nil)
	if err != nil {
		log.Fatalf("Failed to insert: %v", err)
	}
	fmt.Printf("Inserted %d records\n", inserted.CountInserted)

	// A retriever returning the records as TestRecord values, by the table's
	// own type
	fmt.Println("\n--- Creating RecordRetriever ---")
	tableType, err := kinetica.NewTypeFromTable(ctx, db, tableName)
	if err != nil {
		log.Fatalf("Failed to read the table's type: %v", err)
	}
	retriever, err := kinetica.NewTypedRecordRetriever[TestRecord](ctx, db, tableName, tableType, nil, nil)
	if err != nil {
		log.Fatalf("Failed to create RecordRetriever: %v", err)
	}
	fmt.Println("RecordRetriever created")
	fmt.Printf("  - Using head rank: %v\n", retriever.IsUsingHeadRank())
	fmt.Printf("  - Worker lookup supported: %v\n", retriever.IsDoingWorkerLookup())
	fmt.Printf("  - Shard columns: %v\n", retriever.GetShardColumnNames())

	// Each record looked up by its key
	fmt.Println("\n--- Verifying Key Lookups ---")
	var recordsFound, lookupErrors int64
	for _, record := range testData {
		keyValues := record.shardKeyValues()
		response, err := retriever.GetByKey(ctx, keyValues, "")
		if err != nil {
			fmt.Printf("Key lookup error for %v: %v\n", keyValues, err)
			lookupErrors++
			continue
		}
		recordsFound += response.TotalNumberOfRecords
		if len(response.Data) == 1 && response.Data[0] != record {
			fmt.Printf("Key %v found %+v\n", keyValues, response.Data[0])
		}
	}

	fmt.Println("\n=== Results ===")
	fmt.Printf("Total Records:          %5d\n", len(testData))
	fmt.Printf("Total Records Found:    %5d\n", recordsFound)
	fmt.Printf("Total Lookup Successes: %5d\n", int64(len(testData))-lookupErrors)
	fmt.Printf("Total Lookup Failures:  %5d\n", lookupErrors)

	fmt.Println("\n--- Test: Retrieve with Expression Filter ---")
	response, err := retriever.GetByKey(ctx, nil, "i1_sk > 5000")
	if err != nil {
		log.Fatalf("Error retrieving with expression filter: %v", err)
	}
	fmt.Printf("Records with i1_sk > 5000: %d records\n", response.TotalNumberOfRecords)

	fmt.Println("\n--- Test: Retrieve All Records ---")
	response, err = retriever.GetByKey(ctx, nil, "")
	if err != nil {
		log.Fatalf("Error retrieving all records: %v", err)
	}
	fmt.Printf("All records in table: %d records\n", response.TotalNumberOfRecords)

	fmt.Println("\n--- Test: Retrieve Specific Columns ---")
	columns, err := retriever.GetColumnsByKey(ctx, []string{"i8_val", "s1", "d_sk"}, nil, "i8_val <= 5")
	if err != nil {
		log.Fatalf("Error retrieving columns: %v", err)
	}
	fmt.Printf("Retrieved %d records with specific columns\n", columns.TotalNumberOfRecords)

	fmt.Println("\n--- Test: Key Values + Expression Filter ---")
	response, err = retriever.GetByKey(ctx, testData[0].shardKeyValues(), "i8_val = 1")
	if err != nil {
		log.Fatalf("Error retrieving with key + expression: %v", err)
	}
	fmt.Printf("Records matching key + expression: %d records\n", response.TotalNumberOfRecords)

	fmt.Println("\n=== RecordRetriever Example Complete ===")
}
