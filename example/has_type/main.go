// Example: Check if a Type Exists in Kinetica
//
// This example demonstrates how to check whether a specific type exists
// in the Kinetica database.
//
// Build: go build -o bin/has_type example/has_type/main.go
// Run: ./bin/has_type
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
	fmt.Println("=== Check if Type Exists Example ===")
	fmt.Println()

	// Load configuration from environment variables
	url, options := common.GetConnectionConfig()

	ctx := context.Background()
	db := kinetica.NewWithOptions(ctx, url, options)

	// Type ID to check
	typeID := "employee_type"

	fmt.Printf("Checking if type '%s' exists...\n", typeID)

	response, err := db.HasType(ctx, &kinetica.HasTypeRequest{
		TypeId:  typeID,
		Options: make(map[string]string),
	})
	if err != nil {
		log.Fatalf("✗ Error checking type: %v", err)
	}

	if response.TypeExists {
		fmt.Printf("✓ Type '%s' EXISTS in the database\n", typeID)
		fmt.Printf("  Type ID: %s\n", response.TypeId)
	} else {
		fmt.Printf("✗ Type '%s' DOES NOT EXIST in the database\n", typeID)
	}

	// Example: Check multiple types
	fmt.Println("\nChecking multiple types:")
	typesToCheck := []string{"employee_type", "customer_type", "order_type"}

	for _, typeName := range typesToCheck {
		response, err := db.HasType(ctx, &kinetica.HasTypeRequest{
			TypeId:  typeName,
			Options: make(map[string]string),
		})
		if err != nil {
			fmt.Printf("  Checking '%s'... ERROR: %v\n", typeName, err)
			continue
		}

		status := "✗ DOES NOT EXIST"
		if response.TypeExists {
			status = "✓ EXISTS"
		}
		fmt.Printf("  Checking '%s'... %s\n", typeName, status)
	}
}
