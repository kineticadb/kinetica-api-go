// Example: Insert and Get Records (Binary/Avro Encoding)
//
// This example demonstrates working with records in binary (Avro) encoding:
// 1. Creating a type from a Go struct, and a table of it
// 2. Inserting records as Go structs (InsertRecordsTyped)
// 3. Retrieving records decoded into Go structs (GetRecordsTyped)
// 4. Filtering, sorting and paginating results
// 5. Working with records whose type is known only at runtime
//    (GenericRecord), and with SQL results (ExecuteSqlTyped)
//
// Records are Go structs whose fields are the columns, described by
// kinetica tags. They are encoded by the struct's type, and decoded by the
// type the server names for them, which the client looks up once and keeps.
//
// Build: go build -o bin/insert_and_get_records_binary ./insert_and_get_records_binary
// Run: ./bin/insert_and_get_records_binary
//
// Environment Variables:
//   KINETICA_URL      - Server URL (default: http://localhost:9191)
//   KINETICA_USERNAME - Username (default: user)
//   KINETICA_PASSWORD - Password (default: password)

package main

import (
	"context"
	"fmt"
	"log"

	"github.com/kineticadb/kinetica-api-go/v7/example/common"
	"github.com/kineticadb/kinetica-api-go/v7/kinetica"
)

// Employee is a record of the table: each field is a column, named and
// given its properties by its kinetica tag.
type Employee struct {
	ID         int32   `kinetica:"id,primary_key"`
	Name       string  `kinetica:"name"`
	Department string  `kinetica:"department"`
	Salary     float64 `kinetica:"salary"`
	HireDate   int64   `kinetica:"hire_date,timestamp"`
}

func main() {
	fmt.Println("=== Insert and Get Records (Binary/Avro Encoding) Example ===")
	fmt.Println()

	url, options := common.GetConnectionConfig()
	ctx := context.Background()
	db := kinetica.NewWithOptions(ctx, url, options)

	schemaName := "insert_get_binary"
	tableName := fmt.Sprintf("%s.employees_binary_example", schemaName)

	// ========================================
	// Step 1: Drop and Create Schema
	// ========================================
	fmt.Printf("Step 1: Setting up schema '%s'...\n", schemaName)
	_, _ = db.ExecuteSqlTyped(ctx, fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", schemaName), 0, -9999, "", nil, nil)
	if _, err := db.CreateSchema(ctx, &kinetica.CreateSchemaRequest{SchemaName: schemaName, Options: map[string]string{}}); err != nil {
		log.Fatalf("Failed to create schema: %v", err)
	}
	fmt.Println("  ✓ Schema created")
	fmt.Println()

	// ========================================
	// Step 2: Create Type and Table
	// ========================================
	fmt.Println("Step 2: Creating the type of the Employee struct, and a table of it...")
	employeeType, err := kinetica.NewTypeFromStruct[Employee]("employee_type_binary")
	if err != nil {
		log.Fatalf("Failed to read the struct: %v", err)
	}
	typeID, err := employeeType.Create(ctx, db)
	if err != nil {
		log.Fatalf("Failed to create the type: %v", err)
	}
	tableOpts := kinetica.NewDefaultCreateTableOptions()
	tableOpts.NoErrorIfExists = true
	if _, err := db.CreateTableRawWithOpts(ctx, tableName, typeID, tableOpts); err != nil {
		log.Fatalf("Failed to create table: %v", err)
	}
	fmt.Printf("  ✓ Table '%s' created, of type %s\n\n", tableName, typeID)

	// ========================================
	// Step 3: Insert Records as Go Structs
	// ========================================
	fmt.Println("Step 3: Inserting records as Go structs (binary/Avro encoding)...")
	employees := []Employee{
		{ID: 1, Name: "Alice Johnson", Department: "Engineering", Salary: 95000.0, HireDate: 1609459200000},
		{ID: 2, Name: "Bob Smith", Department: "Sales", Salary: 75000.0, HireDate: 1617235200000},
		{ID: 3, Name: "Carol Williams", Department: "Engineering", Salary: 105000.0, HireDate: 1625097600000},
		{ID: 4, Name: "David Brown", Department: "Marketing", Salary: 68000.0, HireDate: 1633046400000},
		{ID: 5, Name: "Eve Davis", Department: "Engineering", Salary: 98000.0, HireDate: 1640995200000},
	}
	insertOpts := kinetica.NewDefaultInsertRecordsOptions()
	insertOpts.UpdateOnExistingPk = true
	insertResp, err := kinetica.InsertRecordsTyped(ctx, db, tableName, employees, insertOpts)
	if err != nil {
		log.Fatalf("Failed to insert records: %v", err)
	}
	fmt.Printf("  ✓ Records inserted\n")
	fmt.Printf("    Inserted: %d\n", insertResp.CountInserted)
	fmt.Printf("    Updated: %d\n\n", insertResp.CountUpdated)

	// ========================================
	// Step 4: Get All Records as Go Structs
	// ========================================
	fmt.Println("Step 4: Retrieving all records as Go structs...")
	all, err := kinetica.GetRecordsTyped[Employee](ctx, db, tableName, 0, -9999, nil)
	if err != nil {
		log.Fatalf("Failed to get records: %v", err)
	}
	fmt.Printf("  ✓ Retrieved %d of %d records\n", len(all.Data), all.TotalNumberOfRecords)
	for i, emp := range all.Data {
		fmt.Printf("    %d. ID=%d, Name=%s, Dept=%s, Salary=$%.2f\n", i+1, emp.ID, emp.Name, emp.Department, emp.Salary)
	}

	// ========================================
	// Step 5: Get Records with Filtering
	// ========================================
	fmt.Println("\nStep 5: Getting Engineering employees (filtered)...")
	filter := kinetica.NewDefaultGetRecordsOptions()
	filter.Expression = "department = 'Engineering'"
	engineers, err := kinetica.GetRecordsTyped[Employee](ctx, db, tableName, 0, -9999, filter)
	if err != nil {
		log.Fatalf("Failed to get filtered records: %v", err)
	}
	fmt.Printf("  ✓ Retrieved %d Engineering employees\n", len(engineers.Data))
	for i, emp := range engineers.Data {
		fmt.Printf("    %d. %s - $%.2f\n", i+1, emp.Name, emp.Salary)
	}

	// ========================================
	// Step 6: Get Records Sorted by Salary, as GenericRecords
	// ========================================
	fmt.Println("\nStep 6: Getting records sorted by salary (descending), as GenericRecords...")
	sorted := kinetica.NewDefaultGetRecordsOptions()
	sorted.SortBy = "salary"
	sorted.SortOrder = "descending"
	generic, err := kinetica.GetRecordsTyped[*kinetica.GenericRecord](ctx, db, tableName, 0, -9999, sorted)
	if err != nil {
		log.Fatalf("Failed to get sorted records: %v", err)
	}
	for i, record := range generic.Data {
		name, _ := record.StrByName("name")
		salary, _ := record.DoubleByName("salary")
		fmt.Printf("    #%d: %s - $%.2f\n", i+1, name, salary)
	}

	// ========================================
	// Step 7: Batch Insert GenericRecords
	// ========================================
	fmt.Println("\nStep 7: Batch inserting 100 more records as GenericRecords...")
	tableType, err := kinetica.NewTypeFromTable(ctx, db, tableName)
	if err != nil {
		log.Fatalf("Failed to read the table's type: %v", err)
	}
	var batch []*kinetica.GenericRecord
	for i := 6; i <= 105; i++ {
		dept := "Engineering"
		if i%3 == 0 {
			dept = "Sales"
		} else if i%3 == 1 {
			dept = "Marketing"
		}
		record := tableType.NewRecord()
		for _, put := range []struct {
			column string
			value  any
		}{
			{"id", i}, // a Go int is an Avro int where it fits
			{"name", fmt.Sprintf("Employee_%d", i)},
			{"department", dept},
			{"salary", 50000.0 + float64(i*500)},
			{"hire_date", int64(1609459200000 + i*86400000)},
		} {
			if err := record.PutByName(put.column, put.value); err != nil {
				log.Fatalf("Failed to set %s: %v", put.column, err)
			}
		}
		batch = append(batch, record)
	}
	batchResp, err := kinetica.InsertRecordsTyped(ctx, db, tableName, batch, insertOpts)
	if err != nil {
		log.Fatalf("Failed to batch insert records: %v", err)
	}
	fmt.Printf("  ✓ Batch insert complete!\n")
	fmt.Printf("    Inserted: %d\n", batchResp.CountInserted)
	fmt.Printf("    Updated: %d\n\n", batchResp.CountUpdated)

	// ========================================
	// Step 8: SQL Results, Typed by the Response
	// ========================================
	fmt.Println("Step 8: Averaging salaries by department with SQL...")
	result, err := db.ExecuteSqlTyped(ctx, fmt.Sprintf(
		"SELECT department, COUNT(*) AS n, AVG(salary) AS average FROM %s GROUP BY department ORDER BY department", tableName),
		0, -9999, "", nil, nil)
	if err != nil {
		log.Fatalf("Failed to run the query: %v", err)
	}
	fmt.Printf("  Result type: %v\n", result.DataType)
	for _, record := range result.Data {
		fmt.Printf("    %v\n", record)
	}

	fmt.Println("\n=== Example Complete ===")
	fmt.Println("✓ Successfully demonstrated:")
	fmt.Println("  - Creating a type from a Go struct, and a table of it")
	fmt.Println("  - Inserting Go structs and GenericRecords in binary encoding")
	fmt.Println("  - Retrieving records decoded into Go structs and GenericRecords")
	fmt.Println("  - Filtering and sorting records")
	fmt.Println("  - Reading SQL results typed by the response")
}
