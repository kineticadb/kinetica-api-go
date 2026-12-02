// Example: SQLClient - SQL with Parsed Results
//
// This example demonstrates kinetica.SQLClient, which runs SQL through the
// /execute/sql endpoint and returns kinetica.SQLResults:
//  1. Running DDL and DML, and reading count_affected
//  2. Reading a scalar, a column, rows and structs from a query
//  3. Reading columns by the server's column names
//  4. Upserting with SQLHints
//  5. Paging through a large result: page by page, all at once, and with a
//     paging table that is cleared when done
//  6. Handling errors
//
// Build: go build -o bin/sql_client ./example/sql_client
// Run: ./bin/sql_client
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
	"strings"

	"github.com/kineticadb/kinetica-api-go/v7/example/common"
	"github.com/kineticadb/kinetica-api-go/v7/kinetica"
)

// employee is a row of the query of Part 2, decoded by column number.
type employee struct {
	ID     int64   `json:"column_1"`
	Name   string  `json:"column_2"`
	Salary float64 `json:"column_3"`
}

func main() {
	fmt.Println("=== Kinetica SQLClient Example ===")
	fmt.Println()

	url, options := common.GetConnectionConfig()
	ctx := context.Background()
	db, err := kinetica.Connect(ctx, []string{url}, options)
	if err != nil {
		log.Fatalf("Failed to connect: %v", err)
	}
	defer db.Close()

	client, err := kinetica.NewSQLClient(db)
	if err != nil {
		log.Fatalf("Failed to create the SQL client: %v", err)
	}

	schemaName := "sql_client_demo"
	table := schemaName + ".employees"
	_, _ = client.Execute(ctx, "DROP SCHEMA IF EXISTS "+schemaName+" CASCADE")
	if _, err := client.Execute(ctx, "CREATE SCHEMA "+schemaName); err != nil {
		log.Fatalf("Failed to create schema: %v", err)
	}
	defer func() {
		if _, err := client.Execute(ctx, "DROP SCHEMA IF EXISTS "+schemaName+" CASCADE"); err != nil {
			log.Printf("Failed to drop schema: %v", err)
		}
	}()

	// ========================================
	// Part 1: DDL and DML
	// ========================================
	fmt.Println("Part 1: Creating and filling a table...")
	result, err := client.Execute(ctx, fmt.Sprintf(`CREATE TABLE %s (
		id INT NOT NULL,
		name VARCHAR(32),
		department VARCHAR(16),
		salary DOUBLE,
		PRIMARY KEY (id)
	)`, table))
	if err != nil {
		log.Fatalf("Failed to create table: %v", err)
	}
	fmt.Printf("  CREATE TABLE count affected: %d\n", result.CountAffected())

	var values []string
	for i := 1; i <= 120; i++ {
		department := []string{"Engineering", "Sales", "Marketing"}[i%3]
		values = append(values, fmt.Sprintf("(%d, 'Employee %d', '%s', %d.0)", i, i, department, 50000+i*500))
	}
	result, err = client.Execute(ctx, fmt.Sprintf("INSERT INTO %s (id, name, department, salary) VALUES %s", table, strings.Join(values, ", ")))
	if err != nil {
		log.Fatalf("Failed to insert: %v", err)
	}
	fmt.Printf("  INSERT count affected: %d\n", result.CountAffected())

	// ========================================
	// Part 2: Reading results
	// ========================================
	fmt.Println("\nPart 2: Reading a query's results...")
	result, err = client.Execute(ctx, "SELECT COUNT(*) FROM "+table)
	if err != nil {
		log.Fatalf("Failed to count: %v", err)
	}
	count, err := kinetica.SQLResultScalar[int64](result)
	if err != nil {
		log.Fatalf("Failed to read the count: %v", err)
	}
	fmt.Printf("  Employees: %d\n", count)

	query := fmt.Sprintf("SELECT id, name, salary FROM %s WHERE department = 'Engineering' ORDER BY salary DESC LIMIT 3", table)
	result, err = client.Execute(ctx, query)
	if err != nil {
		log.Fatalf("Failed to query: %v", err)
	}
	// Columns are named column_1, column_2, ... by default
	names, err := kinetica.SQLResultColumn[string](result, "column_2")
	if err != nil {
		log.Fatalf("Failed to read a column: %v", err)
	}
	fmt.Printf("  Best paid engineers: %s\n", strings.Join(names, ", "))

	rows, err := result.Rows()
	if err != nil {
		log.Fatalf("Failed to read rows: %v", err)
	}
	for _, row := range rows {
		id, _ := kinetica.SQLRowValue[int64](row, "column_1")
		salary, _ := kinetica.SQLRowValue[float64](row, "column_3")
		fmt.Printf("    id=%d salary=%.0f\n", id, salary)
	}

	employees, err := kinetica.SQLResultDecode[employee](result)
	if err != nil {
		log.Fatalf("Failed to decode: %v", err)
	}
	fmt.Printf("  Decoded: %+v\n", employees)

	// ========================================
	// Part 3: The server's column names
	// ========================================
	fmt.Println("\nPart 3: Reading columns by the server's names...")
	result, err = client.Execute(ctx, fmt.Sprintf("SELECT department, COUNT(*) AS staff, AVG(salary) AS average FROM %s GROUP BY department ORDER BY department", table))
	if err != nil {
		log.Fatalf("Failed to aggregate: %v", err)
	}
	headers, err := result.Headers()
	if err != nil {
		log.Fatalf("Failed to read headers: %v", err)
	}
	types, _ := result.DataTypes()
	fmt.Printf("  Columns: %v, types: %v\n", headers, types)
	named := kinetica.NewSQLResultWithColumnNames(result.Response(), headers...)
	rows, err = named.Rows()
	if err != nil {
		log.Fatalf("Failed to read rows: %v", err)
	}
	for _, row := range rows {
		department, _ := kinetica.SQLRowValue[string](row, "department")
		staff, _ := kinetica.SQLRowValue[int64](row, "staff")
		average, _ := kinetica.SQLRowValue[float64](row, "average")
		fmt.Printf("    %-12s staff=%d average=%.0f\n", department, staff, average)
	}

	// ========================================
	// Part 4: Upserting with hints
	// ========================================
	fmt.Println("\nPart 4: Upserting with SQLHints...")
	hints := kinetica.NewSQLHints().SetUpdateOnExistingPK(true)
	// The hints can be written into the statement, or sent as options
	upsert := fmt.Sprintf("INSERT INTO %s %s (id, name, department, salary) VALUES (1, 'Employee 1', 'Management', 150000.0)",
		table, hints.ToInlineHint())
	fmt.Printf("  Statement: %s\n", upsert)
	if _, err := client.ExecuteWithOptions(ctx, upsert, 0, kinetica.EndOfSet, hints.ToOptionsMap()); err != nil {
		log.Fatalf("Failed to upsert: %v", err)
	}
	result, err = client.Execute(ctx, "SELECT department FROM "+table+" WHERE id = 1")
	if err != nil {
		log.Fatalf("Failed to query: %v", err)
	}
	department, _ := kinetica.SQLResultScalar[string](result)
	fmt.Printf("  Employee 1 is now in: %s\n", department)

	// ========================================
	// Part 5: Paging
	// ========================================
	fmt.Println("\nPart 5: Paging through a result...")
	pageQuery := fmt.Sprintf("SELECT id, name FROM %s ORDER BY id", table)
	stats, err := client.ExecutePaginated(ctx, pageQuery, 50, func(page *kinetica.SQLResult, pageNum uint64) (bool, error) {
		rowCount, err := page.RowCount()
		fmt.Printf("  Page %d: %d rows\n", pageNum, rowCount)
		return true, err // false stops early
	})
	if err != nil {
		log.Fatalf("Failed to page: %v", err)
	}
	fmt.Printf("  Pages: %d, rows: %d of %d\n", stats.PagesFetched, stats.RowsFetched, stats.TotalRecords)

	all, err := client.ExecuteAll(ctx, pageQuery, 50)
	if err != nil {
		log.Fatalf("Failed to read all: %v", err)
	}
	rowCount, _ := all.RowCount()
	fmt.Printf("  ExecuteAll read %d rows\n", rowCount)

	// A paging table holds a materialized result between pages
	pagingHints := kinetica.NewSQLHints().SetPagingTable(schemaName + ".paging").SetPagingTableTTL(5)
	groupQuery := fmt.Sprintf("SELECT salary, COUNT(*) FROM %s GROUP BY salary ORDER BY salary", table)
	first, err := client.ExecuteWithOptions(ctx, groupQuery, 0, 40, pagingHints.ToOptionsMap())
	if err != nil {
		log.Fatalf("Failed to query: %v", err)
	}
	if pagingTable, ok := first.PagingTable(); ok {
		fmt.Printf("  Paging table: %s (%d records)\n", pagingTable, first.TotalRecords())
		// Sending the query again with the same paging_table reads the next
		// page from the paging table, in the query's order
		next, err := client.ExecuteWithOptions(ctx, groupQuery, 40, 40, pagingHints.ToOptionsMap())
		if err != nil {
			log.Fatalf("Failed to read the next page: %v", err)
		}
		nextCount, _ := next.RowCount()
		fmt.Printf("  Next page: %d rows\n", nextCount)
		// The caller owns the paging table: clear it when done
		if err := client.ClearResultTables(ctx, first); err != nil {
			log.Printf("Failed to clear the paging table: %v", err)
		}
		fmt.Println("  Paging table cleared")
	}

	// ========================================
	// Part 6: Errors
	// ========================================
	fmt.Println("\nPart 6: Handling errors...")
	_, err = client.Execute(ctx, "SELECT * FROM "+schemaName+".missing")
	var sqlErr *kinetica.SQLError
	if errors.As(err, &sqlErr) && errors.Is(err, kinetica.KindAPI) {
		fmt.Printf("  The server refused the query: %s\n", kinetica.ErrorMessage(sqlErr.Cause))
	}
	if _, err := kinetica.SQLResultValue[int64](result, 0, "no_such_column"); errors.Is(err, kinetica.SQLErrorColumnNotFound) {
		fmt.Printf("  %v\n", err)
	}

	fmt.Println("\n=== SQLClient Example Complete ===")
}
