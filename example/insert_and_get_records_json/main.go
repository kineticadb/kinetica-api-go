// Example: Insert and Get Records (JSON)
//
// This example demonstrates working with records as JSON text:
// 1. Creating a type and a table
// 2. Inserting records given as a JSON array (/insert/records/json)
// 3. Retrieving records as a JSON array (/get/records/json)
// 4. Filtering, sorting, and paginating results
//
// The records travel as JSON text: the client neither encodes nor decodes
// them, and reads only the server's answer.
//
// Build: go build -o bin/insert_and_get_records_json example/insert_and_get_records_json/main.go
// Run: ./bin/insert_and_get_records_json
//
// Environment Variables:
//   KINETICA_URL      - Server URL (default: http://localhost:9191)
//   KINETICA_USERNAME - Username (default: user)
//   KINETICA_PASSWORD - Password (default: password)

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"

	"github.com/kineticadb/kinetica-api-go/v7/example/common"
	"github.com/kineticadb/kinetica-api-go/v7/kinetica"
)

// Employee is a record, as JSON writes and reads it.
type Employee struct {
	ID         int32   `json:"id"`
	Name       string  `json:"name"`
	Department string  `json:"department"`
	Salary     float64 `json:"salary"`
	HireDate   int64   `json:"hire_date"`
}

func main() {
	fmt.Println("=== Insert and Get Records (JSON) Example ===")
	fmt.Println()

	url, options := common.GetConnectionConfig()
	ctx := context.Background()
	db := kinetica.NewWithOptions(ctx, url, options)

	schemaName := "insert_get_json"
	tableName := fmt.Sprintf("%s.employees_json_example", schemaName)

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
	fmt.Println("Step 2: Creating type and table...")
	employeeType, err := kinetica.NewTypeBuilder("employee_type_json").
		AddIntColumn("id").PrimaryKey().
		AddStringColumn("name").
		AddStringColumn("department").
		AddDoubleColumn("salary").
		AddTimestampColumn("hire_date").
		Build()
	if err != nil {
		log.Fatalf("Failed to build the type: %v", err)
	}
	typeID, err := employeeType.Create(ctx, db)
	if err != nil {
		log.Fatalf("Failed to create the type: %v", err)
	}
	if _, err := db.CreateTableRawWithOpts(ctx, tableName, typeID, nil); err != nil {
		log.Fatalf("Failed to create table: %v", err)
	}
	fmt.Printf("  ✓ Table '%s' created\n\n", tableName)

	// ========================================
	// Step 3: Insert Records as JSON
	// ========================================
	fmt.Println("Step 3: Inserting records as JSON...")
	employees := []Employee{
		{ID: 1, Name: "Alice Johnson", Department: "Engineering", Salary: 95000.0, HireDate: 1609459200000},
		{ID: 2, Name: "Bob Smith", Department: "Sales", Salary: 75000.0, HireDate: 1617235200000},
		{ID: 3, Name: "Carol Williams", Department: "Engineering", Salary: 105000.0, HireDate: 1625097600000},
		{ID: 4, Name: "David Brown", Department: "Marketing", Salary: 68000.0, HireDate: 1633046400000},
		{ID: 5, Name: "Eve Davis", Department: "Engineering", Salary: 98000.0, HireDate: 1640995200000},
	}
	records, err := json.Marshal(employees)
	if err != nil {
		log.Fatalf("Failed to write the records: %v", err)
	}
	fmt.Printf("  JSON: %s\n", records)
	answer, err := db.InsertRecordsFromJSONWithOptions(ctx, string(records), tableName, nil, nil,
		map[string]string{"update_on_existing_pk": "true"})
	if err != nil {
		log.Fatalf("Failed to insert records: %v", err)
	}
	// The answer is the server's, whole: its status says whether it worked
	if answer["status"] != "OK" {
		log.Fatalf("Failed to insert records: %v", answer["message"])
	}
	data := answer["data"].(map[string]any)
	fmt.Printf("  ✓ Records inserted\n")
	fmt.Printf("    Inserted: %v\n", data["count_inserted"])
	fmt.Printf("    Updated: %v\n\n", data["count_updated"])

	// ========================================
	// Step 4: Get All Records as JSON
	// ========================================
	fmt.Println("Step 4: Retrieving all records as JSON...")
	all, err := db.GetRecordsJSON(ctx, tableName, nil, 0, -1)
	if err != nil {
		log.Fatalf("Failed to get records: %v", err)
	}
	fmt.Printf("  ✓ Total records in table: %d\n", all.TotalRecords())
	fmt.Printf("  JSON: %s\n", all.JSONRecords())
	var decoded []Employee
	if err := json.Unmarshal([]byte(all.JSONRecords()), &decoded); err != nil {
		log.Fatalf("Failed to read the records: %v", err)
	}
	for i, emp := range decoded {
		fmt.Printf("    %d. ID=%d, Name=%s, Dept=%s, Salary=$%.2f\n", i+1, emp.ID, emp.Name, emp.Department, emp.Salary)
	}

	// ========================================
	// Step 5: Filter, Choose Columns and Sort
	// ========================================
	fmt.Println("\nStep 5: Getting Engineering employees' names and salaries, highest paid first...")
	engineers, err := db.GetRecordsJSONWithOptions(ctx, tableName, []string{"name", "salary"}, 0, -1,
		"department = 'Engineering'", []string{"salary desc"}, "")
	if err != nil {
		log.Fatalf("Failed to get filtered records: %v", err)
	}
	fmt.Printf("  ✓ %d records: %s\n", engineers.TotalRecords(), engineers.JSONRecords())

	// ========================================
	// Step 6: Paginate
	// ========================================
	fmt.Println("\nStep 6: Paginating, two records a page...")
	for offset := int64(0); ; offset += 2 {
		page, err := db.GetRecordsJSONWithOptions(ctx, tableName, []string{"id", "name"}, offset, 2, "", []string{"id"}, "")
		if err != nil {
			log.Fatalf("Failed to get a page: %v", err)
		}
		fmt.Printf("    Page at %d: %s\n", offset, page.JSONRecords())
		if !page.HasMoreRecords() {
			break
		}
	}

	fmt.Println("\n=== Example Complete ===")
	fmt.Println("✓ Successfully demonstrated:")
	fmt.Println("  - Inserting records given as JSON")
	fmt.Println("  - Retrieving records as JSON, filtered, sorted and paginated")
}
