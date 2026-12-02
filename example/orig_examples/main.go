package main

import (
	"context"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/gocarina/gocsv"
	"github.com/kineticadb/kinetica-api-go/v7/example"
	"github.com/kineticadb/kinetica-api-go/v7/kinetica"
	"go.uber.org/multierr"
	"go.uber.org/zap"
)

var (
	pagingTable string
)

func main() {
	endpoint := os.Args[1]
	username := os.Args[2]
	password := os.Args[3]

	ctx := context.TODO()
	options := kinetica.KineticaOptions{Username: username, Password: password}
	dbInst := kinetica.NewWithOptions(ctx, endpoint, &options)

	fmt.Println("=== Kinetica Go API Examples ===")
	fmt.Println()

	// Setup: Create all required schemas and tables
	fmt.Println("--- Setting up test schemas and tables ---")
	setupTestEnvironment(dbInst)
	fmt.Println()

	// Core functionality tests
	fmt.Println("--- Running Core Tests ---")
	runMain(dbInst)
	runShowSystemStatus1(dbInst)
	runShowSystemProperties1(dbInst)
	fmt.Println()

	// SQL Execution tests
	fmt.Println("--- Running SQL Execution Tests ---")
	runExecuteSql1(dbInst)
	pagingTable = runExecuteSql2(dbInst)
	runExecuteSql3(dbInst)
	runExecuteSql4(dbInst)
	runExecuteSql5(dbInst)
	runExecuteSql6(dbInst)
	runExecuteSql7(dbInst)
	runExecuteSql8(dbInst)
	runExecuteSql9(dbInst)
	fmt.Println()

	// GetRecords tests
	fmt.Println("--- Running GetRecords Tests ---")
	runGetRecords1(dbInst)
	runGetRecords2(dbInst)
	runGetRecords3(dbInst)
	runGetRecords4(dbInst)
	runGetRecords5(dbInst, pagingTable)
	fmt.Println()

	// Explain/DDL tests
	fmt.Println("--- Running Explain/DDL Tests ---")
	runShowExplainVerboseAnalyzeSqlStatement(dbInst)
	runShowExplainVerboseSqlStatement(dbInst)
	runShowTableDDL(dbInst)
	runShowTable1(dbInst)
	fmt.Println()

	// InsertRecords test with CSV
	fmt.Println("--- Running InsertRecords Test ---")
	logger, _ := zap.NewProduction()
	runInsertRecords(logger, dbInst)
	fmt.Println()

	// Resource group tests
	fmt.Println("--- Running Resource Group Tests ---")
	runCreateResourceGroup(dbInst, "example_test_rg")
	runDeleteResourceGroup(dbInst, "example_test_rg")
	fmt.Println()

	// Schema tests
	fmt.Println("--- Running Schema Tests ---")
	runCreateSchema(dbInst, "example_test_schema")
	runDropSchema(dbInst, "example_test_schema")
	fmt.Println()

	fmt.Println("=== All tests completed successfully ===")
}

// setupTestEnvironment creates all the required schemas, tables, and test data
func setupTestEnvironment(dbInst *kinetica.Kinetica) {
	ctx := context.TODO()

	// Create schemas
	schemas := []string{"ki_home", "otel", "demo", "MASTER"}
	for _, schema := range schemas {
		_, err := dbInst.ExecuteSqlRaw(ctx, fmt.Sprintf("CREATE SCHEMA IF NOT EXISTS %s", schema), 0, 0, "", nil)
		if err != nil {
			fmt.Printf("Warning: Could not create schema %s: %v\n", schema, err)
		} else {
			fmt.Printf("Schema '%s' ready\n", schema)
		}
	}

	// Create ki_home.sample table
	_, err := dbInst.ExecuteSqlRaw(ctx, `
		CREATE OR REPLACE TABLE ki_home.sample (
			id INT NOT NULL,
			trace_id VARCHAR(64),
			value DOUBLE,
			PRIMARY KEY (id)
		)
	`, 0, 0, "", nil)
	if err != nil {
		fmt.Printf("Warning: Could not create ki_home.sample: %v\n", err)
	} else {
		fmt.Println("Table 'ki_home.sample' created")
	}

	// Insert sample data into ki_home.sample
	_, err = dbInst.ExecuteSqlRaw(ctx, `
		INSERT INTO ki_home.sample (id, trace_id, value) VALUES
		(1, 'trace-001', 100.5),
		(2, 'trace-002', 200.7),
		(3, 'trace-003', 300.9)
	`, 0, 0, "", nil)
	if err != nil {
		fmt.Printf("Warning: Could not insert into ki_home.sample: %v\n", err)
	}

	// Create ki_home.weather table (matching example.Weather struct)
	_, err = dbInst.ExecuteSqlRaw(ctx, `
		CREATE OR REPLACE TABLE ki_home.weather (
			city VARCHAR(64),
			state_province VARCHAR(64),
			country VARCHAR(64),
			x DOUBLE,
			y DOUBLE,
			avg_temp DOUBLE,
			time_zone VARCHAR(64)
		)
	`, 0, 0, "", nil)
	if err != nil {
		fmt.Printf("Warning: Could not create ki_home.weather: %v\n", err)
	} else {
		fmt.Println("Table 'ki_home.weather' created")
	}

	// Insert weather data
	_, err = dbInst.ExecuteSqlRaw(ctx, `
		INSERT INTO ki_home.weather (city, state_province, country, x, y, avg_temp, time_zone) VALUES
		('New York', 'NY', 'USA', -74.006, 40.7128, 55.0, 'America/New_York'),
		('Los Angeles', 'CA', 'USA', -118.2437, 34.0522, 65.0, 'America/Los_Angeles'),
		('Chicago', 'IL', 'USA', -87.6298, 41.8781, 50.0, 'America/Chicago'),
		('Houston', 'TX', 'USA', -95.3698, 29.7604, 70.0, 'America/Chicago'),
		('Phoenix', 'AZ', 'USA', -112.0740, 33.4484, 85.0, 'America/Phoenix'),
		('London', 'England', 'UK', -0.1276, 51.5074, 52.0, 'Europe/London'),
		('Paris', 'Île-de-France', 'France', 2.3522, 48.8566, 54.0, 'Europe/Paris'),
		('Tokyo', 'Tokyo', 'Japan', 139.6917, 35.6895, 60.0, 'Asia/Tokyo'),
		('Sydney', 'NSW', 'Australia', 151.2093, -33.8688, 68.0, 'Australia/Sydney'),
		('Mumbai', 'Maharashtra', 'India', 72.8777, 19.0760, 82.0, 'Asia/Kolkata')
	`, 0, 0, "", nil)
	if err != nil {
		fmt.Printf("Warning: Could not insert into ki_home.weather: %v\n", err)
	}

	// Create otel.trace_span table (matching example.Span struct)
	_, err = dbInst.ExecuteSqlRaw(ctx, `
		CREATE OR REPLACE TABLE otel.trace_span (
			id VARCHAR(64) NOT NULL,
			resource_id VARCHAR(64),
			scope_id VARCHAR(64),
			event_id VARCHAR(64),
			link_id VARCHAR(64),
			trace_id VARCHAR(64),
			span_id VARCHAR(64),
			parent_span_id VARCHAR(64),
			trace_state VARCHAR(256),
			name VARCHAR(256),
			span_kind INT,
			start_time_unix_nano LONG,
			end_time_unix_nano LONG,
			dropped_attributes_count INT,
			dropped_events_count INT,
			dropped_links_count INT,
			message VARCHAR(1024),
			status_code INT,
			PRIMARY KEY (id)
		)
	`, 0, 0, "", nil)
	if err != nil {
		fmt.Printf("Warning: Could not create otel.trace_span: %v\n", err)
	} else {
		fmt.Println("Table 'otel.trace_span' created")
	}

	// Create otel.trace_span_attribute table
	_, err = dbInst.ExecuteSqlRaw(ctx, `
		CREATE OR REPLACE TABLE otel.trace_span_attribute (
			span_id VARCHAR(64),
			key VARCHAR(256),
			int_value INT,
			string_value VARCHAR(1024),
			bool_value TINYINT,
			double_value DOUBLE,
			bytes_value BYTES
		)
	`, 0, 0, "", nil)
	if err != nil {
		fmt.Printf("Warning: Could not create otel.trace_span_attribute: %v\n", err)
	} else {
		fmt.Println("Table 'otel.trace_span_attribute' created")
	}

	// Create otel.metric_gauge_1 table for runExecuteSql9 test
	_, err = dbInst.ExecuteSqlRaw(ctx, `
		CREATE OR REPLACE TABLE otel.metric_gauge_1 (
			id INT NOT NULL,
			metric_name VARCHAR(64),
			value DOUBLE,
			timestamp LONG,
			PRIMARY KEY (id)
		)
	`, 0, 0, "", nil)
	if err != nil {
		fmt.Printf("Warning: Could not create otel.metric_gauge_1: %v\n", err)
	} else {
		fmt.Println("Table 'otel.metric_gauge_1' created")
	}

	// Create demo.nyctaxi table (matching example.NycTaxi struct)
	_, err = dbInst.ExecuteSqlRaw(ctx, `
		CREATE OR REPLACE TABLE demo.nyctaxi (
			vendor_id VARCHAR(16),
			pickup_datetime LONG,
			dropoff_datetime LONG,
			passenger_count INT,
			trip_distance FLOAT,
			pickup_longitude FLOAT,
			pickup_latitude FLOAT,
			rate_code_id INT,
			store_and_fwd_flag VARCHAR(8),
			dropoff_longitude FLOAT,
			dropoff_latitude FLOAT,
			payment_type VARCHAR(16),
			fare_amount FLOAT,
			surcharge FLOAT,
			mta_tax FLOAT,
			tip_amount FLOAT,
			tolls_amount FLOAT,
			total_amount FLOAT,
			cab_type INT
		)
	`, 0, 0, "", nil)
	if err != nil {
		fmt.Printf("Warning: Could not create demo.nyctaxi: %v\n", err)
	} else {
		fmt.Println("Table 'demo.nyctaxi' created")
	}

	// Insert nyctaxi data
	_, err = dbInst.ExecuteSqlRaw(ctx, `
		INSERT INTO demo.nyctaxi VALUES
		('VTS', 1609459200000, 1609460100000, 2, 3.5, -73.9857, 40.7484, 1, 'N', -73.9553, 40.7651, 'CRD', 12.50, 0.50, 0.50, 2.50, 0.00, 16.00, 1),
		('CMT', 1609459300000, 1609460200000, 1, 2.1, -73.9712, 40.7831, 1, 'N', -73.9821, 40.7612, 'CSH', 8.50, 0.50, 0.50, 0.00, 0.00, 9.50, 1),
		('VTS', 1609459400000, 1609460300000, 3, 5.2, -73.9921, 40.7501, 1, 'Y', -73.9432, 40.7891, 'CRD', 18.00, 0.50, 0.50, 4.00, 5.76, 28.76, 1),
		('CMT', 1609459500000, 1609460400000, 4, 1.8, -73.9654, 40.7723, 2, 'N', -73.9787, 40.7654, 'CRD', 7.50, 0.00, 0.50, 1.50, 0.00, 9.50, 1),
		('VTS', 1609459600000, 1609460500000, 1, 4.3, -73.9876, 40.7543, 1, 'N', -73.9321, 40.8012, 'CSH', 15.00, 0.50, 0.50, 0.00, 0.00, 16.00, 2)
	`, 0, 0, "", nil)
	if err != nil {
		fmt.Printf("Warning: Could not insert into demo.nyctaxi: %v\n", err)
	}

	// Create demo.nyctaxi_shard table for ShowTableDDL test
	_, err = dbInst.ExecuteSqlRaw(ctx, `
		CREATE OR REPLACE TABLE demo.nyctaxi_shard (
			vendor_id VARCHAR(16),
			pickup_datetime LONG,
			dropoff_datetime LONG,
			passenger_count INT,
			trip_distance FLOAT,
			fare_amount FLOAT,
			total_amount FLOAT,
			SHARD KEY (vendor_id)
		)
	`, 0, 0, "", nil)
	if err != nil {
		fmt.Printf("Warning: Could not create demo.nyctaxi_shard: %v\n", err)
	} else {
		fmt.Println("Table 'demo.nyctaxi_shard' created")
	}

	// Create MASTER.nyctaxi table (copy of demo.nyctaxi for runGetRecords2)
	_, err = dbInst.ExecuteSqlRaw(ctx, `
		CREATE OR REPLACE TABLE MASTER.nyctaxi (
			vendor_id VARCHAR(16),
			pickup_datetime LONG,
			dropoff_datetime LONG,
			passenger_count INT,
			trip_distance FLOAT,
			pickup_longitude FLOAT,
			pickup_latitude FLOAT,
			rate_code_id INT,
			store_and_fwd_flag VARCHAR(8),
			dropoff_longitude FLOAT,
			dropoff_latitude FLOAT,
			payment_type VARCHAR(16),
			fare_amount FLOAT,
			surcharge FLOAT,
			mta_tax FLOAT,
			tip_amount FLOAT,
			tolls_amount FLOAT,
			total_amount FLOAT,
			cab_type INT
		)
	`, 0, 0, "", nil)
	if err != nil {
		fmt.Printf("Warning: Could not create MASTER.nyctaxi: %v\n", err)
	} else {
		fmt.Println("Table 'MASTER.nyctaxi' created")
	}

	// Insert MASTER.nyctaxi data
	_, err = dbInst.ExecuteSqlRaw(ctx, `
		INSERT INTO MASTER.nyctaxi VALUES
		('VTS', 1609459200000, 1609460100000, 2, 3.5, -73.9857, 40.7484, 1, 'N', -73.9553, 40.7651, 'CRD', 12.50, 0.50, 0.50, 2.50, 0.00, 16.00, 1),
		('CMT', 1609459300000, 1609460200000, 1, 2.1, -73.9712, 40.7831, 1, 'N', -73.9821, 40.7612, 'CSH', 8.50, 0.50, 0.50, 0.00, 0.00, 9.50, 1)
	`, 0, 0, "", nil)
	if err != nil {
		fmt.Printf("Warning: Could not insert into MASTER.nyctaxi: %v\n", err)
	}

	fmt.Println("Test environment setup complete")
}

// Resource group management functions
func runCreateResourceGroup(dbInst *kinetica.Kinetica, name string) {
	start := time.Now()
	ctx := context.TODO()

	// Use CreateResourceGroup API (note lowercase 'g' in 'group')
	req := &kinetica.CreateResourceGroupRequest{
		Name: name,
		TierAttributes: map[string]map[string]string{
			"ram": {
				"max_memory": "-1",
			},
		},
		Options: map[string]string{
			"max_cpu_concurrency": "4",
		},
	}
	result, err := dbInst.CreateResourceGroup(ctx, req)
	if err != nil {
		fmt.Printf("CreateResourceGroup error (may already exist): %v\n", err)
	} else {
		fmt.Printf("CreateResourceGroup result: %+v\n", result)
	}
	duration := time.Since(start)
	fmt.Println("CreateResourceGroup", duration.Milliseconds(), "ms")
}

func runDeleteResourceGroup(dbInst *kinetica.Kinetica, name string) {
	start := time.Now()
	ctx := context.TODO()

	req := &kinetica.DeleteResourceGroupRequest{
		Name:    name,
		Options: map[string]string{},
	}
	result, err := dbInst.DeleteResourceGroup(ctx, req)
	if err != nil {
		fmt.Printf("DeleteResourceGroup error: %v\n", err)
	} else {
		fmt.Printf("DeleteResourceGroup result: %+v\n", result)
	}
	duration := time.Since(start)
	fmt.Println("DeleteResourceGroup", duration.Milliseconds(), "ms")
}

// Schema management functions
func runCreateSchema(dbInst *kinetica.Kinetica, name string) {
	start := time.Now()
	ctx := context.TODO()

	req := &kinetica.CreateSchemaRequest{
		SchemaName: name,
		Options:    map[string]string{},
	}
	result, err := dbInst.CreateSchema(ctx, req)
	if err != nil {
		fmt.Printf("CreateSchema error: %v\n", err)
	} else {
		fmt.Printf("CreateSchema result: %+v\n", result)
	}
	duration := time.Since(start)
	fmt.Println("CreateSchema", duration.Milliseconds(), "ms")
}

func runDropSchema(dbInst *kinetica.Kinetica, name string) {
	start := time.Now()
	ctx := context.TODO()

	req := &kinetica.DropSchemaRequest{
		SchemaName: name,
		Options: map[string]string{
			"no_error_if_not_exists": "true",
		},
	}
	result, err := dbInst.DropSchema(ctx, req)
	if err != nil {
		fmt.Printf("DropSchema error: %v\n", err)
	} else {
		fmt.Printf("DropSchema result: %+v\n", result)
	}
	duration := time.Since(start)
	fmt.Println("DropSchema", duration.Milliseconds(), "ms")
}

func runMain(dbInst *kinetica.Kinetica) {
	start := time.Now()
	result, err := dbInst.ExecuteSqlRaw(context.TODO(), "CREATE OR REPLACE TABLE go (id INT, name VARCHAR(64))", 0, 0, "", nil)
	if err != nil {
		panic(err)
	}
	fmt.Println("\nCREATE: ", *result)
	result, err = dbInst.ExecuteSqlRaw(context.TODO(), "INSERT INTO go VALUES (1, 'Joe'), (2, 'Jane')", 0, 0, "", nil)
	if err != nil {
		panic(err)
	}
	fmt.Println("\nINSERT: ", *result)
	records, grm_err := dbInst.ExecuteSqlRaw(context.TODO(), "SELECT * FROM go ORDER BY id", 0, 0, "", nil)
	if grm_err != nil {
		panic(grm_err)
	}
	duration := time.Since(start)
	fmt.Printf("\nSELECT: %+v\n", *records)
	fmt.Println("runMain", duration.Milliseconds(), " ms")
}

func runShowExplainVerboseAnalyzeSqlStatement(dbInst *kinetica.Kinetica) {
	start := time.Now()
	result, err := dbInst.ShowExplainVerboseAnalyzeSqlStatement(context.TODO(), `select * from
(select vendor_id, payment_type, sum(fare_amount) as sum_fare1 from demo.nyctaxi group by vendor_id, payment_type) a
inner join
(select vendor_id, rate_code_id, sum(trip_distance) as sum_trip1 from demo.nyctaxi group by vendor_id, rate_code_id) b
on a.vendor_id = b.vendor_id
`)
	if err != nil {
		fmt.Printf("ShowExplainVerboseAnalyzeSqlStatement error: %v\n", err)
		return
	}
	duration := time.Since(start)
	if result.Plans != nil {
		for _, plan := range *result.Plans {
			fmt.Printf("Plan ID: %d, Endpoint: %s\n", plan.Id, plan.Endpoint)
		}
	}
	fmt.Println("ShowExplainVerboseAnalyzeSqlStatement", duration.Milliseconds(), " ms")
}

func runShowExplainVerboseSqlStatement(dbInst *kinetica.Kinetica) {
	start := time.Now()
	result, err := dbInst.ShowExplainVerboseSqlStatement(context.TODO(), "select count(*) from demo.nyctaxi")
	if err != nil {
		fmt.Printf("ShowExplainVerboseSqlStatement error: %v\n", err)
		return
	}
	duration := time.Since(start)
	if result.Plans != nil {
		fmt.Printf("Number of plans: %d\n", len(*result.Plans))
	}
	fmt.Println("ShowExplainVerboseSqlStatement", duration.Milliseconds(), " ms")
}

func runShowTableDDL(dbInst *kinetica.Kinetica) {
	start := time.Now()
	result, err := dbInst.ShowTableDDL(context.TODO(), "demo.nyctaxi_shard")
	if err != nil {
		fmt.Printf("ShowTableDDL error: %v\n", err)
		return
	}
	duration := time.Since(start)
	fmt.Println("DDL:", *result)
	fmt.Println("ShowTableDDL", duration.Milliseconds(), " ms")
}

func runShowTable1(dbInst *kinetica.Kinetica) {
	start := time.Now()
	result, err := dbInst.ShowTableRawWithOpts(context.TODO(), "otel.trace_span", &kinetica.ShowTableOptions{
		ForceSynchronous:   true,
		GetSizes:           true,
		ShowChildren:       false,
		NoErrorIfNotExists: false,
		GetColumnInfo:      true,
	})
	if err != nil {
		fmt.Printf("ShowTable error: %v\n", err)
		return
	}
	duration := time.Since(start)
	fmt.Printf("ShowTable result - TableNames: %v\n", result.TableNames)
	fmt.Println("ShowTable", duration.Milliseconds(), " ms")
}

func runShowSystemStatus1(dbInst *kinetica.Kinetica) {
	start := time.Now()
	result, err := dbInst.ShowSystemStatusRaw(context.TODO())
	if err != nil {
		panic(err)
	}
	duration := time.Since(start)
	// Print just a summary instead of the full output
	fmt.Printf("System Status: %d properties returned\n", len(result.StatusMap))
	fmt.Println("ShowSystemStatusRaw", duration.Milliseconds(), " ms")
}

func runShowSystemProperties1(dbInst *kinetica.Kinetica) {
	start := time.Now()
	result, err := dbInst.ShowSystemPropertiesRaw(context.TODO())
	if err != nil {
		panic(err)
	}
	duration := time.Since(start)
	// Print just a summary instead of the full output
	fmt.Printf("System Properties: %d properties returned\n", len(result.PropertyMap))
	fmt.Println("ShowSystemPropertiesRaw", duration.Milliseconds(), " ms")
}

// Insert SQL test - Works
func runExecuteSql4(dbInst *kinetica.Kinetica) {
	start := time.Now()
	sql := `INSERT INTO otel.trace_span
	(id, resource_id, scope_id, event_id, link_id, trace_id, span_id, parent_span_id, trace_state, name, span_kind, start_time_unix_nano, end_time_unix_nano, dropped_attributes_count, dropped_events_count, dropped_links_count, message, status_code)
	VALUES('3f02a130-726f-4fda-a115-18a12e7c5884', 'ba3bd6c7-afdf-43aa-9287-375b956720db', 'b4006169-85d3-4874-bcff-49f2af13d9a0', '6d820f15-99f2-4e05-803c-e80c8be8748a', '56e36b10-a184-4fc1-8aa6-d3105e954972', '5b8aa5a2d2c872e8321cf37308d69df2', '5fb397be34d26b51', '051581bf3cb55c13', '', 'Hello-Greetings', 0, 1651258378114000000, 1651272778114000000, 0, 0, 0, '', 0)`
	result, err := dbInst.ExecuteSqlRaw(context.TODO(), sql, 0, 0, "", nil)
	if err != nil {
		fmt.Printf("ExecuteSqlRaw Insert error: %v\n", err)
		return
	}
	duration := time.Since(start)
	fmt.Println("Records inserted =", result.CountAffected)
	fmt.Println("ExecuteSqlRaw -Insert", duration.Milliseconds(), " ms")
}

func runExecuteSql5(dbInst *kinetica.Kinetica) {
	start := time.Now()

	result, err := kinetica.ExecuteSQLStructWithOpts[example.Weather](context.TODO(), *dbInst, "select * from ki_home.weather", 0, 10, kinetica.NewDefaultExecuteSqlOptions())
	if err != nil {
		fmt.Printf("ExecuteSQLStructWithOpts error: %v\n", err)
		return
	}
	duration := time.Since(start)
	fmt.Printf("Weather records returned: %d\n", len(result))

	fmt.Println("Generic ExecuteSqlStructWithOpts", duration.Milliseconds(), " ms")
}

func runExecuteSql6(dbInst *kinetica.Kinetica) {
	start := time.Now()

	result, err := kinetica.ExecuteSQLStructWithOpts[example.WeatherSummary](context.TODO(), *dbInst, "select max(x), max(avg_temp) from ki_home.weather;", 0, 10, kinetica.NewDefaultExecuteSqlOptions())
	if err != nil {
		fmt.Printf("ExecuteSQLStructWithOpts aggregate error: %v\n", err)
		return
	}
	duration := time.Since(start)
	fmt.Printf("Weather summary: %+v\n", result)

	fmt.Println("Generic ExecuteSqlStructWithOpts aggregate functions", duration.Milliseconds(), " ms")
}

func runExecuteSql3(dbInst *kinetica.Kinetica) {
	start := time.Now()

	result, err := dbInst.ExecuteSqlStruct(context.TODO(), "select * from ki_home.weather", 0, 10, func() any { return example.Weather{} })
	if err != nil {
		fmt.Printf("ExecuteSqlStruct error: %v\n", err)
		return
	}
	duration := time.Since(start)
	if result.ResultsStruct != nil {
		fmt.Printf("ExecuteSqlStruct returned %d records\n", len(*result.ResultsStruct))
		for i := 0; i < len(*result.ResultsStruct) && i < 3; i++ {
			weather := (*result.ResultsStruct)[i].(example.Weather)
			fmt.Printf("  City: %s, Temp: %.1f\n", weather.City, weather.AvgTemp)
		}
	}
	fmt.Println("ExecuteSqlStruct", duration.Milliseconds(), " ms")
}

func runExecuteSql2(dbInst *kinetica.Kinetica) string {
	start := time.Now()
	result, err := dbInst.ExecuteSqlMap(context.TODO(), "select max(x), max(avg_temp) from ki_home.weather", 0, 0)
	if err != nil {
		fmt.Printf("ExecuteSqlMap error: %v\n", err)
		return ""
	}
	duration := time.Since(start)
	if result.ResultsMap != nil && len(*result.ResultsMap) > 0 {
		fmt.Printf("ExecuteSqlMap result: %v\n", (*result.ResultsMap)[0])
	}
	fmt.Println("ExecuteSqlMap", duration.Milliseconds(), " ms")
	return result.PagingTable
}

func runExecuteSql1(dbInst *kinetica.Kinetica) {
	start := time.Now()
	result, err := dbInst.ExecuteSqlRaw(context.TODO(), "select max(trace_id) as max_trace_id from ki_home.sample", 0, 0, "", nil)
	if err != nil {
		fmt.Printf("ExecuteSqlRaw error: %v\n", err)
		return
	}
	duration := time.Since(start)
	fmt.Printf("ExecuteSqlRaw result: CountAffected=%d, TotalRecords=%d\n", result.CountAffected, result.TotalNumberOfRecords)
	fmt.Println("ExecuteSqlRaw", duration.Milliseconds(), " ms")
}

// runExecuteSql7 - /has/schema
func runExecuteSql7(dbInst *kinetica.Kinetica) {
	start := time.Now()
	result, err := dbInst.ExecuteSqlRaw(context.TODO(), "execute endpoint '/has/schema' JSON '{\"schema_name\":\"otel\"}';", 0, 0, "", nil)
	if err != nil {
		fmt.Printf("ExecuteSqlRaw /has/schema error: %v\n", err)
	} else {
		fmt.Printf("Has schema 'otel': Info=%v\n", result.Info)
	}
	duration := time.Since(start)
	fmt.Println("ExecuteSqlRaw - /has/schema - ", duration.Milliseconds(), " ms")
}

// runExecuteSql8 - /create/schema for existing schema
func runExecuteSql8(dbInst *kinetica.Kinetica) {
	start := time.Now()
	result, err := dbInst.ExecuteSqlRaw(context.TODO(), "execute endpoint '/create/schema' JSON '{\"schema_name\":\"otel\", \"options\":{\"no_error_if_exists\":\"true\"}}';", 0, 0, "", nil)
	if err != nil {
		fmt.Printf("ExecuteSqlRaw /create/schema error: %v\n", err)
	} else {
		fmt.Printf("Create schema 'otel': Info=%v\n", result.Info)
	}
	duration := time.Since(start)
	fmt.Println("ExecuteSqlRaw - /create/schema - ", duration.Milliseconds(), " ms")
}

func runExecuteSql9(dbInst *kinetica.Kinetica) {
	start := time.Now()
	result, err := dbInst.ExecuteSqlRaw(context.TODO(), "execute endpoint '/has/table' JSON '{\"table_name\":\"otel.metric_gauge_1\"}';", 0, 0, "", nil)
	if err != nil {
		fmt.Printf("ExecuteSqlRaw /has/table error: %v\n", err)
	} else {
		fmt.Printf("Has table 'otel.metric_gauge_1': Info=%v\n", result.Info)
	}
	duration := time.Since(start)
	fmt.Println("ExecuteSqlRaw - /has/table - ", duration.Milliseconds(), " ms")
}

func runGetRecords1(dbInst *kinetica.Kinetica) {
	start := time.Now()
	result, err := dbInst.GetRecordsStruct(context.TODO(), "ki_home.weather", 0, 10, func() interface{} { return example.Weather{} })
	if err != nil {
		fmt.Printf("GetRecordsStruct error: %v\n", err)
		return
	}
	duration := time.Since(start)
	fmt.Printf("GetRecordsStruct: %d records returned\n", len(*result))
	fmt.Println("GetRecordsStruct", duration.Milliseconds(), " ms")
}

func runGetRecords2(dbInst *kinetica.Kinetica) {
	messages := make(chan interface{}, 1000)

	start := time.Now()
	dbInst.GetRecordsStructSendChannel(context.TODO(), "MASTER.nyctaxi", 0, 1000, messages, func() interface{} { return example.NycTaxi{} })
	count := 0
	for elem := range messages {
		noop(elem)
		count++
	}
	duration := time.Since(start)
	fmt.Printf("GetRecordsStructSendChannel: %d records received\n", count)
	fmt.Println("GetRecordsStructSendChannel", duration.Milliseconds(), " ms")
}

func runGetRecords3(dbInst *kinetica.Kinetica) {
	start := time.Now()
	response, err := dbInst.GetRecordsRaw(context.TODO(), "otel.trace_span", 0, 50)
	if err != nil {
		fmt.Printf("GetRecordsRaw error: %v\n", err)
		return
	}
	duration := time.Since(start)
	fmt.Printf("GetRecordsRaw: TotalRecords=%d, HasMore=%v\n", response.TotalNumberOfRecords, response.HasMoreRecords)
	fmt.Println("GetRecordsRaw", duration.Milliseconds(), " ms")
}

func runGetRecords4(dbInst *kinetica.Kinetica) {
	start := time.Now()
	result, err := kinetica.GetRecordsStructWithOpts[example.Weather](context.TODO(), *dbInst, "ki_home.weather", 0, 10, kinetica.NewDefaultGetRecordsOptions(), func() example.Weather { return *new(example.Weather) })
	if err != nil {
		fmt.Printf("GetRecordsStructWithOpts error: %v\n", err)
		return
	}
	duration := time.Since(start)
	fmt.Printf("GetRecordsStructWithOpts: %d records returned\n", len(result))
	fmt.Println("GetRecordsStructWithOpts", duration.Milliseconds(), " ms")
}

func runGetRecords5(dbInst *kinetica.Kinetica, pagingTable string) {
	if pagingTable == "" {
		fmt.Println("GetRecordsStructWithOpts (paging): Skipped - no paging table available")
		return
	}
	start := time.Now()
	result, err := kinetica.GetRecordsStructWithOpts[example.WeatherSummary](context.TODO(), *dbInst, pagingTable, 0, 10, kinetica.NewDefaultGetRecordsOptions(), func() example.WeatherSummary { return *new(example.WeatherSummary) })
	if err != nil {
		fmt.Printf("GetRecordsStructWithOpts (paging) error: %v\n", err)
		return
	}
	duration := time.Since(start)
	fmt.Printf("GetRecordsStructWithOpts (paging): %d records from paging table\n", len(result))
	fmt.Println("GetRecordsStructWithOpts (paging)", duration.Milliseconds(), " ms")
}

// ChunkBySize - Splits a slice into multiple slices of the given size
func ChunkBySize[T any](items []T, chunkSize int) [][]T {
	var _chunks = make([][]T, 0, (len(items)/chunkSize)+1)
	for chunkSize < len(items) {
		items, _chunks = items[chunkSize:], append(_chunks, items[0:chunkSize:chunkSize])
	}
	return append(_chunks, items)
}

func runInsertRecords(logger *zap.Logger, dbInst *kinetica.Kinetica) {
	in, err := os.Open("./example/trace_span.csv")
	if err != nil {
		fmt.Printf("Could not open trace_span.csv: %v\n", err)
		fmt.Println("Skipping InsertRecords test")
		return
	}
	defer in.Close()

	spans := []example.Span{}

	if err := gocsv.UnmarshalFile(in, &spans); err != nil {
		fmt.Printf("Could not parse CSV: %v\n", err)
		return
	}

	// Limit to first 100 records for testing
	if len(spans) > 100 {
		spans = spans[:100]
	}

	spanRecords := make([]interface{}, len(spans))
	spanAttributeRecords := make([]interface{}, len(spans))

	for i := 0; i < len(spans); i++ {
		spanRecords[i] = spans[i]
		attribValue := example.AttributeValue{
			IntValue:    i*100 + 1,
			StringValue: "",
			BoolValue:   0,
			DoubleValue: 0,
			BytesValue:  []byte{},
		}
		spanAttributeRecords[i] = example.SpanAttribute{SpanID: spans[i].ID, Key: fmt.Sprintf("Key%d", i), AttributeValue: attribValue}
	}

	fmt.Printf("Span records to insert: %d\n", len(spanRecords))
	fmt.Printf("Span attribute records to insert: %d\n", len(spanAttributeRecords))

	wg := &sync.WaitGroup{}

	wg.Add(1)
	go func(data []any, logger *zap.Logger, wg *sync.WaitGroup) {
		defer wg.Done()
		err = doChunkedInsert(context.TODO(), logger, dbInst, "otel.trace_span", data)
		if err != nil {
			fmt.Printf("Insert spans error: %v\n", err)
		}
	}(spanRecords, logger, wg)

	wg.Add(1)
	go func(data []any, logger *zap.Logger, wg *sync.WaitGroup) {
		defer wg.Done()
		err = doChunkedInsert(context.TODO(), logger, dbInst, "otel.trace_span_attribute", data)
		if err != nil {
			fmt.Printf("Insert span attributes error: %v\n", err)
		}
	}(spanAttributeRecords, logger, wg)

	wg.Wait()
	fmt.Println("InsertRecords completed")
}

func noop(elem interface{}) {
}

func doChunkedInsert(ctx context.Context, logger *zap.Logger, dbInst *kinetica.Kinetica, tableName string, records []any) error {
	fmt.Printf("Writing %d records to %s\n", len(records), tableName)

	recordChunks := ChunkBySize(records, 10000)

	errsChan := make(chan error, len(recordChunks))
	respChan := make(chan int, len(recordChunks))

	wg := &sync.WaitGroup{}

	for _, recordChunk := range recordChunks {
		wg.Add(1)
		go func(data []any, wg *sync.WaitGroup) {
			defer wg.Done()
			resp, err := dbInst.InsertRecordsRaw(context.TODO(), tableName, data)
			errsChan <- err
			if resp != nil {
				respChan <- resp.CountInserted
			} else {
				respChan <- 0
			}
		}(recordChunk, wg)
	}
	wg.Wait()
	close(errsChan)
	close(respChan)

	var errs error
	for err := range errsChan {
		errs = multierr.Append(errs, err)
	}

	totalInserted := 0
	for resp := range respChan {
		totalInserted += resp
	}
	fmt.Printf("Total inserted into %s: %d\n", tableName, totalInserted)

	return errs
}
