// Example: Create a Type in Kinetica
//
// This example demonstrates three ways to create a type (schema) in
// Kinetica. A type defines the structure of data that will be stored in
// tables:
//
//  1. with a TypeBuilder, column by column, then Type.Create;
//  2. from a Go struct whose fields are the columns, described by
//     kinetica tags;
//  3. from an Avro record definition and column properties, sent as they
//     are with CreateTypeRaw.
//
// Each returns the type's ID, the same ID for identical types. The client
// keeps each type it creates among its known types, so records of it decode
// without asking the server.
//
// Build: go build -o bin/create_type example/create_type/main.go
// Run: ./bin/create_type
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

// Employee is a record whose fields are the type's columns.
type Employee struct {
	ID         int32    `kinetica:"id,primary_key"`
	Name       string   `kinetica:"name,char64"`
	Department string   `kinetica:"department,char32"`
	Salary     *float64 `kinetica:"salary"` // a pointer: nullable
	HireDate   int64    `kinetica:"hire_date,timestamp"`
}

func main() {
	fmt.Println("=== Create Type Example ===")
	fmt.Println()

	url, options := common.GetConnectionConfig()
	ctx := context.Background()
	db := kinetica.NewWithOptions(ctx, url, options)

	// 1. A type built column by column
	fmt.Println("1. Building a type column by column...")
	built, err := kinetica.NewTypeBuilder("employee_type").
		AddIntColumn("id").PrimaryKey().
		AddStringColumn("name").
		AddStringColumn("department").
		AddDoubleColumn("salary").Nullable().
		AddTimestampColumn("hire_date").
		Build()
	if err != nil {
		log.Fatalf("✗ Error building the type: %v", err)
	}
	fmt.Printf("  Avro schema:     %s\n", built.SchemaString())
	fmt.Printf("  Base definition: %s\n", built.BaseDefinition())
	typeID, err := built.Create(ctx, db)
	if err != nil {
		log.Fatalf("✗ Error creating the type: %v", err)
	}
	fmt.Printf("✓ Type created, ID %s\n\n", typeID)

	// 2. A type from a struct
	fmt.Println("2. Creating the type of a Go struct...")
	fromStruct, err := kinetica.NewTypeFromStruct[Employee]("employee_type")
	if err != nil {
		log.Fatalf("✗ Error reading the struct: %v", err)
	}
	fmt.Printf("  Full definition: %s\n", fromStruct.FullDefinition())
	typeID, err = fromStruct.Create(ctx, db)
	if err != nil {
		log.Fatalf("✗ Error creating the type: %v", err)
	}
	fmt.Printf("✓ Type created, ID %s\n\n", typeID)

	// 3. A type from an Avro record definition, sent as it is
	fmt.Println("3. Creating a type from an Avro record definition...")
	typeDefinition := `{"type":"record","name":"employee_type","fields":[
		{"name":"id","type":"int"},
		{"name":"name","type":"string"},
		{"name":"department","type":"string"},
		{"name":"salary","type":["double","null"]},
		{"name":"hire_date","type":"long"}]}`
	properties := map[string][]string{
		"id":        {"primary_key"},
		"name":      {"char64"},
		"salary":    {"nullable"},
		"hire_date": {"timestamp"},
	}
	response, err := db.CreateTypeRaw(ctx, typeDefinition, "employee_type", properties)
	if err != nil {
		log.Fatalf("✗ Error creating the type: %v", err)
	}
	fmt.Println("✓ Type created successfully!")
	fmt.Printf("  Type ID:    %s\n", response.TypeId)
	fmt.Printf("  Type Label: %s\n", response.Label)
	fmt.Printf("  As stored:  %s\n", response.TypeDefinition)

	fmt.Println("\nType 'employee_type' is now registered and ready to use!")
	fmt.Println("You can now create tables using this type.")
}
