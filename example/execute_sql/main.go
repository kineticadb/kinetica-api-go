// Example: Execute SQL - Query and Insert Operations
//
// This example demonstrates the /execute/sql endpoint:
//  1. Creating tables with SQL DDL
//  2. Inserting data with parameterized SQL (single and batch inserts)
//  3. Inserting with an update on primary key collision (upsert)
//  4. Retrieving query results, filtered and aggregated
//  5. Paging through results with offset and limit, and with a paging table
//  6. Updating and deleting with SQL
//
// Responses are JSON-encoded. See example/sql_client for the SQLClient,
// which parses them.
//
// Build: go build -o bin/execute_sql ./example/execute_sql
// Run: ./bin/execute_sql
//
// Environment Variables:
//
//	KINETICA_URL      - Server URL (default: http://localhost:9191)
//	KINETICA_USERNAME - Username (default: user)
//	KINETICA_PASSWORD - Password (default: password)
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"

	"github.com/kineticadb/kinetica-api-go/v7/example/common"
	"github.com/kineticadb/kinetica-api-go/v7/kinetica"
)

// executeSQL runs statement for at most limit records from offset, with
// options, asking for a JSON-encoded response.
func executeSQL(ctx context.Context, db *kinetica.Kinetica, statement string, offset, limit int64, options map[string]string) (*kinetica.ExecuteSqlResponse, error) {
	if options == nil {
		options = map[string]string{}
	}
	return db.ExecuteSql(ctx, &kinetica.ExecuteSqlRequest{
		Statement: statement,
		Offset:    offset,
		Limit:     limit,
		Encoding:  "json",
		Options:   options,
	})
}

// printJSON prints a JSON-encoded response, indented.
func printJSON(title, text string) {
	if text == "" {
		return
	}
	var indented bytes.Buffer
	if err := json.Indent(&indented, []byte(text), "    ", "  "); err != nil {
		return
	}
	fmt.Printf("\n  %s:\n    %s\n", title, indented.String())
}

func main() {
	fmt.Println("=== Kinetica Execute SQL Example ===")
	fmt.Println()

	// Load configuration from environment variables
	url, options := common.GetConnectionConfig()
	ctx := context.Background()
	db, err := kinetica.Connect(ctx, []string{url}, options)
	if err != nil {
		log.Fatalf("Failed to connect: %v", err)
	}
	defer db.Close()

	schemaName := "execute_sql_demo"
	tableName := schemaName + ".employee_data"

	// ========================================
	// Setup: Drop and recreate the schema for a clean state
	// ========================================
	fmt.Printf("Setting up schema '%s'...\n", schemaName)
	_, _ = executeSQL(ctx, db, "DROP SCHEMA IF EXISTS "+schemaName+" CASCADE", 0, kinetica.EndOfSet, nil)
	if _, err := executeSQL(ctx, db, "CREATE SCHEMA "+schemaName, 0, kinetica.EndOfSet, nil); err != nil {
		log.Fatalf("Failed to create schema: %v", err)
	}
	fmt.Printf("  Schema '%s' created\n\n", schemaName)
	// Drop the schema, and every table in it, when done
	defer func() {
		if _, err := executeSQL(ctx, db, "DROP SCHEMA IF EXISTS "+schemaName+" CASCADE", 0, kinetica.EndOfSet, nil); err != nil {
			log.Printf("Failed to drop schema: %v", err)
		}
	}()

	// ========================================
	// Part 1: CREATE TABLE using DDL
	// ========================================
	fmt.Println("Part 1: Creating table with SQL DDL...")
	createTableSQL := fmt.Sprintf(`CREATE OR REPLACE TABLE %s (
		employee_id INT NOT NULL,
		first_name VARCHAR(50),
		last_name VARCHAR(50),
		department VARCHAR(50),
		salary DOUBLE,
		hire_date LONG,
		PRIMARY KEY (employee_id)
	)`, tableName)
	if response, err := executeSQL(ctx, db, createTableSQL, 0, kinetica.EndOfSet, nil); err != nil {
		fmt.Printf("  Table creation note: %v\n", err)
	} else {
		fmt.Println("  Table created successfully")
		fmt.Printf("    Count affected: %d\n", response.CountAffected)
	}

	// ========================================
	// Part 2: INSERT - Single Row with Parameters
	// ========================================
	fmt.Println("\nPart 2: Inserting single row with parameterized SQL...")
	insertSQL := fmt.Sprintf(`INSERT INTO %s (employee_id, first_name, last_name, department, salary, hire_date)
		VALUES (?, ?, ?, ?, ?, ?)`, tableName)
	// The parameters as a JSON array of rows, rather than binary-encoded data
	singleRow := map[string]string{
		"query_parameters": `[[1, "John", "Doe", "Engineering", 95000.0, 1609459200000]]`,
	}
	if response, err := executeSQL(ctx, db, insertSQL, 0, kinetica.EndOfSet, singleRow); err != nil {
		log.Printf("  Insert failed: %v", err)
	} else {
		fmt.Println("  Single row inserted successfully")
		fmt.Printf("    Rows inserted: %d\n", response.CountAffected)
	}

	// ========================================
	// Part 3: INSERT - Multiple Rows (Batch Insert)
	// ========================================
	fmt.Println("\nPart 3: Inserting multiple rows (batch insert)...")
	batch := map[string]string{
		"query_parameters": `[
			[2, "Jane", "Smith", "Sales", 85000.0, 1612137600000],
			[3, "Mike", "Johnson", "Engineering", 98000.0, 1614556800000],
			[4, "Sarah", "Williams", "Marketing", 78000.0, 1617235200000],
			[5, "Tom", "Brown", "Engineering", 92000.0, 1619827200000],
			[6, "Emily", "Davis", "Sales", 88000.0, 1622505600000],
			[7, "David", "Miller", "HR", 72000.0, 1625097600000],
			[8, "Lisa", "Wilson", "Engineering", 105000.0, 1627776000000],
			[9, "James", "Moore", "Marketing", 81000.0, 1630454400000],
			[10, "Anna", "Taylor", "Sales", 90000.0, 1633046400000]
		]`,
	}
	if response, err := executeSQL(ctx, db, insertSQL, 0, kinetica.EndOfSet, batch); err != nil {
		log.Printf("  Batch insert failed: %v", err)
	} else {
		fmt.Println("  Batch insert completed successfully")
		fmt.Printf("    Rows inserted: %d\n", response.CountAffected)
	}

	// ========================================
	// Part 4: INSERT with UPDATE on Primary Key Collision
	// ========================================
	fmt.Println("\nPart 4: Insert with update on primary key collision...")
	upsert := map[string]string{
		"query_parameters": `[[1, "John", "Doe", "Management", 105000.0, 1609459200000]]`,
		// Update the existing record when the primary key collides
		"update_on_existing_pk": "true",
	}
	// With query_parameters, the server (7.2.3) applies the upsert from the
	// statement's inline hint: with the option alone, it refuses the
	// collision ("Primary Key already exists and update_on_existing_pk not
	// specified"). kinetica.SQLHints writes both.
	upsertSQL := fmt.Sprintf(`INSERT INTO %s /* KI_HINT_UPDATE_ON_EXISTING_PK */
		(employee_id, first_name, last_name, department, salary, hire_date)
		VALUES (?, ?, ?, ?, ?, ?)`, tableName)
	if response, err := executeSQL(ctx, db, upsertSQL, 0, kinetica.EndOfSet, upsert); err != nil {
		log.Printf("  Insert/Update failed: %v", err)
	} else {
		fmt.Println("  Insert/Update completed successfully")
		fmt.Printf("    Rows affected: %d\n", response.CountAffected)
	}

	// ========================================
	// Part 5: QUERY - Simple SELECT
	// ========================================
	fmt.Println("\nPart 5: Retrieving all records...")
	selectSQL := fmt.Sprintf("SELECT * FROM %s ORDER BY employee_id", tableName)
	// END_OF_SET returns as many records as the server allows at once
	if response, err := executeSQL(ctx, db, selectSQL, 0, kinetica.EndOfSet, nil); err != nil {
		log.Printf("  Query failed: %v", err)
	} else {
		fmt.Println("  Query executed successfully")
		fmt.Printf("    Total records: %d\n", response.TotalNumberOfRecords)
		fmt.Printf("    Has more records: %v\n", response.HasMoreRecords)
		printJSON("Records (JSON)", response.JsonEncodedResponse)
	}

	// ========================================
	// Part 6: QUERY - SELECT with WHERE clause
	// ========================================
	fmt.Println("\nPart 6: Querying with WHERE clause (Engineering department)...")
	whereSQL := fmt.Sprintf(`SELECT employee_id, first_name, last_name, salary
		FROM %s
		WHERE department = 'Engineering'
		ORDER BY salary DESC`, tableName)
	if response, err := executeSQL(ctx, db, whereSQL, 0, kinetica.EndOfSet, nil); err != nil {
		log.Printf("  Filtered query failed: %v", err)
	} else {
		fmt.Println("  Filtered query executed successfully")
		fmt.Printf("    Matching records: %d\n", response.TotalNumberOfRecords)
		printJSON("Engineering Employees", response.JsonEncodedResponse)
	}

	// ========================================
	// Part 7: QUERY - Aggregate Functions
	// ========================================
	fmt.Println("\nPart 7: Using aggregate functions...")
	aggregateSQL := fmt.Sprintf(`SELECT department,
		COUNT(*) as employee_count,
		AVG(salary) as avg_salary,
		MIN(salary) as min_salary,
		MAX(salary) as max_salary
		FROM %s
		GROUP BY department
		ORDER BY avg_salary DESC`, tableName)
	if response, err := executeSQL(ctx, db, aggregateSQL, 0, kinetica.EndOfSet, nil); err != nil {
		log.Printf("  Aggregate query failed: %v", err)
	} else {
		fmt.Println("  Aggregate query executed successfully")
		fmt.Printf("    Result groups: %d\n", response.TotalNumberOfRecords)
		printJSON("Department Statistics", response.JsonEncodedResponse)
	}

	// ========================================
	// Part 8: QUERY - Paging with Limit and Offset
	// ========================================
	fmt.Println("\nPart 8: Demonstrating paging with limit and offset...")
	const pageSize = 3
	pagingSQL := fmt.Sprintf(`SELECT employee_id, first_name, last_name, department, salary
		FROM %s
		ORDER BY employee_id`, tableName)
	for offset, pageNumber := int64(0), 1; ; pageNumber++ {
		fmt.Printf("\n  Page %d:\n", pageNumber)
		response, err := executeSQL(ctx, db, pagingSQL, offset, pageSize, nil)
		if err != nil {
			log.Printf("  Paging query failed: %v", err)
			break
		}
		printJSON("Records", response.JsonEncodedResponse)
		fmt.Printf("  Total records available: %d\n", response.TotalNumberOfRecords)
		fmt.Printf("  Has more records: %v\n", response.HasMoreRecords)
		if !response.HasMoreRecords {
			fmt.Println("\n  Reached end of results")
			break
		}
		offset += pageSize
		if pageNumber == 3 {
			fmt.Println("\n  (Stopping after 3 pages for demonstration)")
			break
		}
	}

	// ========================================
	// Part 9: QUERY - Using a Paging Table for Large Results
	// ========================================
	fmt.Println("\nPart 9: Using a paging table for efficient result retrieval...")
	pagingTableName := tableName + "_paging_temp"
	pagingOptions := map[string]string{
		"paging_table":     pagingTableName,
		"paging_table_ttl": "300", // minutes
	}
	// The server keeps the results in the paging table when it materializes
	// them, as for this GROUP BY, and more remain than the response holds.
	groupSQL := fmt.Sprintf("SELECT department, COUNT(*) AS employees FROM %s GROUP BY department ORDER BY department", tableName)
	response, err := executeSQL(ctx, db, groupSQL, 0, 2, pagingOptions)
	if err != nil {
		log.Printf("  Paging table query failed: %v", err)
	} else {
		fmt.Println("  First page retrieved with a paging table")
		fmt.Printf("    Total available: %d\n", response.TotalNumberOfRecords)
		fmt.Printf("    Has more: %v\n", response.HasMoreRecords)
		printJSON("Page 1", response.JsonEncodedResponse)
		if response.PagingTable != "" {
			fmt.Printf("    Paging table: %s\n", response.PagingTable)
			// The same statement and paging_table read the next pages from
			// the paging table, in the query's order, without running the
			// query again.
			if next, err := executeSQL(ctx, db, groupSQL, 2, 2, pagingOptions); err == nil {
				printJSON("Page 2", next.JsonEncodedResponse)
			}
			// The caller owns the paging table and the tables of
			// result_table_list: clear them when done.
			tables := []string{response.PagingTable}
			if list := response.Info["result_table_list"]; list != "" {
				tables = append(tables, strings.Split(list, ",")...)
			}
			for _, table := range tables {
				_, err := db.ClearTable(ctx, &kinetica.ClearTableRequest{
					TableName: table,
					Options:   (&kinetica.ClearTableOptions{NoErrorIfNotExists: true}).ToMap(),
				})
				if err != nil {
					log.Printf("  Failed to clear %s: %v", table, err)
				}
			}
			fmt.Println("    Paging table cleared")
		}
	}

	// ========================================
	// Part 10: UPDATE Statement
	// ========================================
	fmt.Println("\nPart 10: Updating records with SQL...")
	updateSQL := fmt.Sprintf("UPDATE %s SET salary = salary * 1.10 WHERE department = 'Engineering'", tableName)
	if response, err := executeSQL(ctx, db, updateSQL, 0, kinetica.EndOfSet, nil); err != nil {
		log.Printf("  Update failed: %v", err)
	} else {
		fmt.Println("  Update completed successfully")
		fmt.Printf("    Rows updated: %d\n", response.CountAffected)
	}

	// ========================================
	// Part 11: DELETE Statement
	// ========================================
	fmt.Println("\nPart 11: Deleting records with SQL...")
	deleteSQL := fmt.Sprintf("DELETE FROM %s WHERE employee_id > 8", tableName)
	if response, err := executeSQL(ctx, db, deleteSQL, 0, kinetica.EndOfSet, nil); err != nil {
		log.Printf("  Delete failed: %v", err)
	} else {
		fmt.Println("  Delete completed successfully")
		fmt.Printf("    Rows deleted: %d\n", response.CountAffected)
	}

	fmt.Println("\n=== Execute SQL Example Complete ===")
	fmt.Println("\nKey Capabilities Demonstrated:")
	fmt.Println("  - DDL: CREATE TABLE")
	fmt.Println("  - DML: INSERT (single and batch, with query_parameters)")
	fmt.Println("  - DML: INSERT with UPDATE on PK collision")
	fmt.Println("  - DML: UPDATE and DELETE")
	fmt.Println("  - Query: SELECT with WHERE, ORDER BY")
	fmt.Println("  - Query: Aggregate functions (COUNT, AVG, MIN, MAX)")
	fmt.Println("  - Paging: Using offset and limit")
	fmt.Println("  - Paging: Using a paging table, and clearing it")
	fmt.Println("  - JSON-encoded response handling")
	fmt.Println("\nImportant Options:")
	fmt.Println("  - query_parameters: Pass data as JSON instead of binary")
	fmt.Println("  - update_on_existing_pk: Update on primary key collision")
	fmt.Println("  - paging_table: Keep results for efficient paging")
	fmt.Println("  - paging_table_ttl: Clear the paging table after a timeout")
	fmt.Println("  - encoding: 'json' or 'binary' for the response format")
}
