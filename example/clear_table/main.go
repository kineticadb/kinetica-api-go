// Example: Clear (Drop) a Table
//
// This example demonstrates /clear/table, which drops a table: the table
// and all of its records are removed.
//
// ⚠️  WARNING: This operation is IRREVERSIBLE!
//
// Build: go build -o bin/clear_table example/clear_table/main.go
// Run: ./bin/clear_table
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
	"time"

	"github.com/kineticadb/kinetica-api-go/v7/example/common"
	"github.com/kineticadb/kinetica-api-go/v7/kinetica"
)

func main() {
	fmt.Println("=== Clear Table Example ===")
	fmt.Println()

	// Load configuration from environment variables
	url, options := common.GetConnectionConfig()

	ctx := context.Background()
	db := kinetica.NewWithOptions(ctx, url, options)

	tableName := "employees"

	fmt.Printf("⚠ WARNING: This will delete ALL data from table '%s'\n", tableName)
	fmt.Println("This operation is IRREVERSIBLE!")
	fmt.Println()

	fmt.Println("Waiting 3 seconds... (Press Ctrl+C to cancel)")
	for i := 3; i > 0; i-- {
		fmt.Printf("%d...\n", i)
		time.Sleep(1 * time.Second)
	}

	fmt.Printf("\nClearing table '%s'...\n", tableName)

	response, err := db.ClearTable(ctx, &kinetica.ClearTableRequest{
		TableName:     tableName,
		Authorization: "",
		Options:       make(map[string]string),
	})
	if err != nil {
		log.Fatalf("✗ Error clearing table: %v", err)
	}

	fmt.Println("✓ Table cleared successfully!")
	fmt.Printf("  Table Name: %s\n", response.TableName)
	if recordsAffected, ok := response.Info["records_affected"]; ok {
		fmt.Printf("  Records Deleted: %s\n", recordsAffected)
	}

	fmt.Printf("\nAll data has been removed from '%s'\n", tableName)
}
