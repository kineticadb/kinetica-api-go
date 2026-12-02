// Example: Complete Workflow - Type, Table, and Data Management
//
// This example demonstrates a complete workflow that includes:
// 1. Creating a type (schema)
// 2. Checking if the type exists
// 3. Creating a table based on the type
// 4. Checking if the table exists
// 5. Clearing the table (if needed)
//
// Build: go build -o bin/complete_workflow example/complete_workflow/main.go
// Run: ./bin/complete_workflow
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
	"strings"

	"github.com/kineticadb/kinetica-api-go/v7/example/common"
	"github.com/kineticadb/kinetica-api-go/v7/kinetica"
)

func main() {
	fmt.Println("=== Kinetica Complete Workflow Example ===")
	fmt.Println()

	// Load configuration from environment variables
	url, options := common.GetConnectionConfig()

	ctx := context.Background()
	db := kinetica.NewWithOptions(ctx, url, options)

	// Configuration
	schemaName := "complete_workflow"
	typeLabel := "sensor_data_type"
	tableName := fmt.Sprintf("%s.sensor_readings", schemaName)

	// ========================================
	// Step 1: Drop Schema if Exists
	// ========================================
	fmt.Printf("Step 1: Dropping schema '%s' if exists...\n", schemaName)
	dropSchemaSQL := fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", schemaName)
	_, _ = db.ExecuteSql(ctx, &kinetica.ExecuteSqlRequest{
		Statement: dropSchemaSQL,
		Offset:    0,
		Limit:     -9999,
		Encoding:  "json",
		Options:   make(map[string]string),
	})
	fmt.Println("  ✓ Schema dropped if it existed")
	fmt.Println()

	// ========================================
	// Step 2: Create Schema
	// ========================================
	fmt.Printf("Step 2: Creating schema '%s'...\n", schemaName)
	_, err := db.CreateSchema(ctx, &kinetica.CreateSchemaRequest{
		SchemaName: schemaName,
		Options:    make(map[string]string),
	})
	if err != nil {
		// If schema already exists, that's okay - we'll use it
		if strings.Contains(err.Error(), "already exists") {
			fmt.Println("  ℹ Schema already exists, using existing schema")
			fmt.Println()
		} else {
			log.Fatalf("Failed to create schema: %v", err)
		}
	} else {
		fmt.Println("  ✓ Schema created")
		fmt.Println()
	}

	// ========================================
	// Step 3: Create Type
	// ========================================
	fmt.Printf("Step 3: Creating type '%s'...\n", typeLabel)

	typeDefinition := `[
		["sensor_id", "int", "primary_key"],
		["timestamp", "long"],
		["temperature", "double"],
		["humidity", "double"],
		["location", "string"]
	]`

	properties := map[string][]string{
		"sensor_id": {"int", "primary_key"},
	}

	typeResp, err := db.CreateTypeRaw(ctx, typeDefinition, typeLabel, properties)
	if err != nil {
		log.Fatalf("  ✗ Failed to create type: %v", err)
	}

	fmt.Println("  ✓ Type created successfully")
	fmt.Printf("    Type ID: %s\n", typeResp.TypeId)

	// ========================================
	// Step 4: Verify Type Exists
	// ========================================
	fmt.Println("\nStep 4: Verifying type exists...")

	hasTypeResp, err := db.HasType(ctx, &kinetica.HasTypeRequest{
		TypeId:  typeResp.TypeId, // Use actual type ID, not label
		Options: make(map[string]string),
	})
	if err != nil {
		log.Fatalf("  ✗ Error verifying type: %v", err)
	}

	if hasTypeResp.TypeExists {
		fmt.Printf("  ✓ Type '%s' confirmed to exist\n", typeLabel)
	} else {
		log.Fatalf("  ✗ Type verification failed!")
	}

	// ========================================
	// Step 5: Create Table
	// ========================================
	fmt.Printf("\nStep 5: Creating table '%s'...\n", tableName)

	tableOpts := kinetica.NewDefaultCreateTableOptions()
	tableOpts.NoErrorIfExists = true

	tableResp, err := db.CreateTableRawWithOpts(ctx, tableName, typeResp.TypeId, tableOpts)
	if err != nil {
		log.Fatalf("  ✗ Failed to create table: %v", err)
	}

	fmt.Println("  ✓ Table created successfully")
	fmt.Printf("    Table: %s\n", tableResp.TableName)
	fmt.Printf("    Type: %s\n", tableResp.TypeId)

	// ========================================
	// Step 6: Verify Table Exists
	// ========================================
	fmt.Println("\nStep 6: Verifying table exists...")

	hasTableResp, err := db.HasTable(ctx, &kinetica.HasTableRequest{
		TableName: tableName,
		Options:   make(map[string]string),
	})
	if err != nil {
		log.Fatalf("  ✗ Error verifying table: %v", err)
	}

	if hasTableResp.TableExists {
		fmt.Printf("  ✓ Table '%s' confirmed to exist\n", tableName)
	} else {
		log.Fatalf("  ✗ Table verification failed!")
	}

	// ========================================
	// Step 7: Clear Table (Optional)
	// ========================================
	fmt.Println("\nStep 7: Clearing table data...")

	clearResp, err := db.ClearTable(ctx, &kinetica.ClearTableRequest{
		TableName:     tableName,
		Authorization: "",
		Options:       make(map[string]string),
	})
	if err != nil {
		fmt.Printf("  ⚠ Clear table note: %v\n", err)
	} else {
		fmt.Println("  ✓ Table cleared successfully")
		if recordsAffected, ok := clearResp.Info["records_affected"]; ok {
			fmt.Printf("    Records deleted: %s\n", recordsAffected)
		}
	}

	// ========================================
	// Summary
	// ========================================
	fmt.Println("\n=== Workflow Complete ===")
	fmt.Printf("✓ Type '%s' is ready\n", typeLabel)
	fmt.Printf("✓ Table '%s' is ready for data\n", tableName)
	fmt.Println("\nNext steps:")
	fmt.Println("  - Insert data using BulkInserter or insert_records")
	fmt.Println("  - Query data using get_records or execute_sql")
	fmt.Println("  - See README.md for more examples")
}
