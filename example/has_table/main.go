// Example: Check if a Table Exists in Kinetica
//
// This example demonstrates how to check whether a specific table exists
// in the Kinetica database.
//
// Build: go build -o bin/has_table example/has_table/main.go
// Run: ./bin/has_table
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

func main() {
	fmt.Println("=== Check if Table Exists Example ===")
	fmt.Println()

	// Load configuration from environment variables
	url, options := common.GetConnectionConfig()

	ctx := context.Background()
	db := kinetica.NewWithOptions(ctx, url, options)

	// Table name to check
	tableName := "employees"

	fmt.Printf("Checking if table '%s' exists...\n", tableName)

	response, err := db.HasTable(ctx, &kinetica.HasTableRequest{
		TableName: tableName,
		Options:   make(map[string]string),
	})
	if err != nil {
		log.Fatalf("✗ Error checking table: %v", err)
	}

	if response.TableExists {
		fmt.Printf("✓ Table '%s' EXISTS in the database\n", tableName)
		fmt.Printf("  Table Name: %s\n", response.TableName)
	} else {
		fmt.Printf("✗ Table '%s' DOES NOT EXIST in the database\n", tableName)
	}

	// Example: Check multiple tables
	fmt.Println("\nChecking multiple tables:")
	tablesToCheck := []string{"employees", "customers", "orders"}

	for _, table := range tablesToCheck {
		response, err := db.HasTable(ctx, &kinetica.HasTableRequest{
			TableName: table,
			Options:   make(map[string]string),
		})
		if err != nil {
			fmt.Printf("  Checking '%s'... ERROR: %v\n", table, err)
			continue
		}

		status := "✗ DOES NOT EXIST"
		if response.TableExists {
			status = "✓ EXISTS"
		}
		fmt.Printf("  Checking '%s'... %s\n", table, status)
	}
}
