package main

import (
	"context"
	"fmt"
	"log"
	"os"

	"github.com/kineticadb/kinetica-api-go/v7/kinetica" // Update to your actual package path if different
)

// getEnvOrDefault looks up an environment variable by key.
// If it exists and is set, it returns the value; otherwise, it returns the fallback.
func getEnvOrDefault(key, fallback string) string {
	if value, exists := os.LookupEnv(key); exists {
		return value
	}
	return fallback
}

func main() {
	// Read connection parameters from environment variables, using defaults if not set
	url := getEnvOrDefault("KINETICA_URL", "http://127.0.0.1:9191")
	username := getEnvOrDefault("KINETICA_USERNAME", "user")
	password := getEnvOrDefault("KINETICA_PASSWORD", "password")

	fmt.Printf("Connecting to Kinetica at %s as user '%s'...\n", url, username)

	// 1. Initialize Kinetica Client Connection
	options := &kinetica.KineticaOptions{
		Username:           username,
		Password:           password,
		ByPassSslCertCheck: true,
	}

	ctx := context.Background()
	db := kinetica.NewWithOptions(ctx, url, options)

	// ---------------------------------------------------------
	// 2. Define and Create the Type (Manual approach)
	// ---------------------------------------------------------
	typeDef := `[
		["id", "int", "primary_key"],
		["name", "char32"],
		["age", "int"],
		["score", "double"]
	]`

	fmt.Println("\n--- Manual Type & Table Creation ---")
	fmt.Println("Registering new Type...")

	typeResp, err := db.CreateTypeRaw(ctx, typeDef, "sample_user_type", nil)
	if err != nil {
		log.Fatalf("Failed to create type: %v", err)
	}

	typeId := typeResp.TypeId
	fmt.Printf("Success! Registered Type ID: %s\n", typeId)

	// ---------------------------------------------------------
	// 3. Create the Table (Manual approach)
	// ---------------------------------------------------------
	tableName := "my_sample_table"
	fmt.Printf("Creating table '%s' using Type ID '%s'...\n", tableName, typeId)

	tableOpts := kinetica.NewDefaultCreateTableOptions()
	tableOpts.NoErrorIfExists = true
	tableOpts.IsReplicated = false

	tableResp, err := db.CreateTableRawWithOpts(ctx, tableName, typeId, tableOpts)
	if err != nil {
		log.Fatalf("Failed to create table: %v", err)
	}

	fmt.Printf("Success! Created table: %s\n", tableResp.TableName)

	// ---------------------------------------------------------
	// 4. Create Table using the new Helper Method
	// ---------------------------------------------------------
	fmt.Println("\n--- Demonstrating CreateTableWithType Helper ---")

	helperTableName := "my_device_table"

	// Define a new schema
	helperTypeDef := `[
		["device_id", "char32", "primary_key"],
		["temperature", "double"],
		["is_active", "boolean"]
	]`

	helperTableOpts := kinetica.NewDefaultCreateTableOptions()
	helperTableOpts.NoErrorIfExists = true

	fmt.Printf("Creating table '%s' (resolving/creating type implicitly)...\n", helperTableName)

	// We pass an empty string "" for typeId so the helper creates the type from helperTypeDef automatically.
	// If we passed an existing typeId, it would verify it with HasTypeRaw first.
	helperResp, err := db.CreateTableWithType(
		ctx,
		helperTableName,
		"", // <--- Empty typeId forces creation
		helperTypeDef,
		"device_reading_type", // Label
		nil,                   // Properties map
		helperTableOpts,
	)

	if err != nil {
		log.Fatalf("Failed to create table via helper: %v", err)
	}

	fmt.Printf("Success! Created table '%s' using auto-resolved Type ID: '%s'\n", helperResp.TableName, helperResp.TypeId)
}
