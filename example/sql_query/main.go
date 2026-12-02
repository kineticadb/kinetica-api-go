// Example: SQL Statements and Queries - Execute, Query and SQLIterator
//
// This example demonstrates running SQL statements and queries:
//  1. Running statements with Kinetica.Execute, with and without parameters
//  2. Reading a query's records with Kinetica.Query and a range loop
//  3. Reading a large result a batch at a time with an SQLIterator
//  4. Turning an INSERT statement into records with ParseInsertStatement and
//     ParseSQLValue
//
// Build: go build -o bin/sql_query ./example/sql_query
// Run: ./bin/sql_query
//
// Environment Variables:
//
//	KINETICA_URL      - Server URL (default: http://localhost:9191)
//	KINETICA_USERNAME - Username (default: user)
//	KINETICA_PASSWORD - Password (default: password)
package main

import (
	"context"
	"fmt"
	"log"
	"strings"

	"github.com/kineticadb/kinetica-api-go/v7/example/common"
	"github.com/kineticadb/kinetica-api-go/v7/kinetica"
)

func main() {
	fmt.Println("=== Kinetica SQL Statements and Queries Example ===")
	fmt.Println()

	url, options := common.GetConnectionConfig()
	ctx := context.Background()
	db, err := kinetica.Connect(ctx, []string{url}, options)
	if err != nil {
		log.Fatalf("Failed to connect: %v", err)
	}
	defer db.Close()

	schemaName := "sql_query_demo"
	table := schemaName + ".readings"
	_, _ = db.Execute(ctx, "DROP SCHEMA IF EXISTS "+schemaName+" CASCADE")
	if _, err := db.Execute(ctx, "CREATE SCHEMA "+schemaName); err != nil {
		log.Fatalf("Failed to create schema: %v", err)
	}
	defer func() {
		if _, err := db.Execute(ctx, "DROP SCHEMA IF EXISTS "+schemaName+" CASCADE"); err != nil {
			log.Printf("Failed to drop schema: %v", err)
		}
	}()

	// ========================================
	// Part 1: Execute
	// ========================================
	fmt.Println("Part 1: Running statements with Execute...")
	count, err := db.Execute(ctx, fmt.Sprintf(`CREATE TABLE %s (
		id INT NOT NULL,
		sensor VARCHAR(16),
		reading DOUBLE,
		healthy BOOLEAN,
		PRIMARY KEY (id)
	)`, table))
	if err != nil {
		log.Fatalf("Failed to create table: %v", err)
	}
	fmt.Printf("  CREATE TABLE affected %d\n", count)

	// Parameters as text: a JSON array of rows
	var rows []string
	for i := 1; i <= 60; i++ {
		rows = append(rows, fmt.Sprintf(`[%d, "sensor%d", %d.5, %t]`, i, i%4, i, i%5 != 0))
	}
	count, err = db.ExecuteWithParameters(ctx, fmt.Sprintf("INSERT INTO %s (id, sensor, reading, healthy) VALUES (?, ?, ?, ?)", table),
		kinetica.SQLParametersText("["+strings.Join(rows, ",")+"]"), nil)
	if err != nil {
		log.Fatalf("Failed to insert: %v", err)
	}
	fmt.Printf("  INSERT affected %d\n", count)

	// Parameters as values: sent as a JSON array of strings
	count, err = db.ExecuteWithParameters(ctx, fmt.Sprintf("UPDATE %s SET reading = reading * 2 WHERE sensor = ?", table),
		kinetica.SQLParametersValues("sensor0"), nil)
	if err != nil {
		log.Fatalf("Failed to update: %v", err)
	}
	fmt.Printf("  UPDATE affected %d\n", count)

	// ========================================
	// Part 2: Query
	// ========================================
	fmt.Println("\nPart 2: Reading a query's records with Query...")
	records, err := db.QueryWithParameters(ctx, fmt.Sprintf("SELECT id, reading FROM %s WHERE sensor = ? ORDER BY id LIMIT 5", table),
		kinetica.SQLParametersValues("sensor1"), nil)
	if err != nil {
		log.Fatalf("Failed to query: %v", err)
	}
	fmt.Printf("  %d records\n", records.Size())
	for record, err := range records.All(ctx) {
		if err != nil {
			log.Fatalf("Failed to read: %v", err)
		}
		id, _ := record.IntByName("id")
		reading, _ := record.DoubleByName("reading")
		fmt.Printf("    id=%d reading=%.1f\n", id, reading)
	}
	// Close drops the tables the query made on the server
	if err := records.Close(ctx); err != nil {
		log.Printf("Failed to close: %v", err)
	}

	// ========================================
	// Part 3: SQLIterator
	// ========================================
	fmt.Println("\nPart 3: Reading a result a batch at a time...")
	iterator, err := kinetica.NewSQLIterator(ctx, db,
		fmt.Sprintf("SELECT sensor, COUNT(*) AS readings, AVG(reading) AS average FROM %s GROUP BY sensor ORDER BY sensor", table),
		kinetica.WithSQLIteratorBatchSize(2))
	if err != nil {
		log.Fatalf("Failed to query: %v", err)
	}
	for iterator.HasNext() {
		record, err := iterator.Next(ctx)
		if err != nil {
			log.Fatalf("Failed to read: %v", err)
		}
		fmt.Printf("    %s\n", record)
	}
	if err := iterator.Close(ctx); err != nil {
		log.Printf("Failed to close: %v", err)
	}

	// ========================================
	// Part 4: INSERT statements as records
	// ========================================
	fmt.Println("\nPart 4: Turning an INSERT statement into records...")
	recordType, err := kinetica.NewTypeFromTable(ctx, db, table)
	if err != nil {
		log.Fatalf("Failed to read the table's type: %v", err)
	}
	statement := fmt.Sprintf("INSERT INTO %s (id, sensor, reading, healthy) VALUES (100, 'sensor9', 1.25, true), (101, NULL, 2.5, 'FALSE')", table)
	parsed, err := kinetica.ParseInsertStatement(statement)
	if err != nil {
		log.Fatalf("Failed to parse: %v", err)
	}
	var inserts []*kinetica.GenericRecord
	for _, row := range parsed.ValueRows {
		record := recordType.NewRecord()
		for i, column := range parsed.Columns {
			value, err := kinetica.ParseSQLValue(row[i], recordType.ColumnByName(column))
			if err != nil {
				log.Fatalf("Failed to convert %s: %v", column, err)
			}
			if err := record.PutByName(column, value); err != nil {
				log.Fatalf("Failed to set %s: %v", column, err)
			}
		}
		fmt.Printf("    %s\n", record)
		inserts = append(inserts, record)
	}
	response, err := kinetica.InsertRecordsTyped(ctx, db, table, inserts, nil)
	if err != nil {
		log.Fatalf("Failed to insert: %v", err)
	}
	fmt.Printf("  Inserted %d records\n", response.CountInserted)

	fmt.Println("\n=== SQL Statements and Queries Example Complete ===")
}
