# Kinetica Load Generator

A configurable multi-threaded load generator for benchmarking Kinetica bulk insert performance.

## Usage

### Build

```bash
go build -o load_generator ./example/load_generator
```

### Run

```bash
KINETICA_URL="http://localhost:9191" \
KINETICA_TABLE="test_load" \
TOTAL_RECORDS=1000000 \
NUM_THREADS=4 \
MESSAGE_SIZE=1024 \
./load_generator
```

Or run directly with `go run`:

```bash
KINETICA_URL="http://localhost:9191" \
KINETICA_TABLE="test_load" \
TOTAL_RECORDS=1000000 \
NUM_THREADS=4 \
go run ./example/load_generator
```

## Environment Variables

### Required

| Variable | Description |
|----------|-------------|
| `KINETICA_URL` | Kinetica server URL (e.g., `http://localhost:9191`) |
| `KINETICA_TABLE` | Target table name (will be created if not exists) |
| `TOTAL_RECORDS` | Total number of records to insert |

### Optional

| Variable | Default | Description |
|----------|---------|-------------|
| `KINETICA_USER` | `user` | Username for authentication |
| `KINETICA_PASSWORD` | `password` | Password for authentication |
| `KINETICA_BATCH_SIZE` | `10000` | Records per batch |
| `KINETICA_MULTIHEAD` | `true` | Enable multi-head ingest |
| `SNAPPY` | `true` | Enable Snappy compression |
| `NUM_THREADS` | `1` | Number of producer threads |
| `NUM_WORKERS` | `16` | Number of flush workers |
| `MESSAGE_SIZE` | `1024` | Payload size in bytes |
| `PAYLOAD_RANDOM` | `false` | Randomize payload for each record |
| `BETTER_SCHEMA` | `false` | Use extended schema with threadId/localCount/nanosecond |
| `PROGRESS_INTERVAL_MS` | `1000` | Progress report interval in milliseconds |
| `LOG_EVERY_N` | `0` | Log every N records (0 = disabled) |
| `CSV_OUTPUT` | `true` | Output CSV summary line to stderr |
| `TRUNCATE_TABLE` | `false` | Truncate table and exit |

## Record Schemas

### Basic Schema (default)

When `BETTER_SCHEMA=false`:

```
timestampMillis: long (timestamp)
source: int
payload: bytes
```

### Extended Schema

When `BETTER_SCHEMA=true`:

```
timestampMillis: long (timestamp)
source: int
threadId: int
localCount: long
nanosecond: long
payload: bytes
```

## Output

### Progress Output

When `CSV_OUTPUT=false`, progress is reported to stdout:

```
[PROGRESS] 2024-01-15 10:30:45 elapsed=5s total=500000 rate=100000.00 rec/s
```

### CSV Output

When `CSV_OUTPUT=true` (default), a CSV summary line is written to stderr:

```
start_time,hostname,url,table,api,total_records,message_size,num_threads,batch_size,elapsed_sec,avg_rate
2024-01-15 10:30:40,myhost,http://localhost:9191,test_load,GoAPI,1000000,1024,4,10000,10.50,95238.10
```

### Summary Output

Always written to stdout:

```
----------------------------------------------------
[SUMMARY] Start: 2024-01-15 10:30:40
[SUMMARY] End: 2024-01-15 10:30:50
[SUMMARY] Go URL: http://localhost:9191
[SUMMARY] Total Records: 1000000
[SUMMARY] Batch Size: 10000
[SUMMARY] Payload Size: 1024
[SUMMARY] Number of Threads: 4
[SUMMARY] Elapsed Time: 10.50 sec
[SUMMARY] Average Rate: 95238.10 rec/s
----------------------------------------------------
Done.
```

## Examples

### Basic benchmark

```bash
KINETICA_URL="http://localhost:9191" \
KINETICA_TABLE="benchmark.load_test" \
TOTAL_RECORDS=1000000 \
go run ./example/load_generator
```

### High-throughput benchmark with 8 threads

```bash
KINETICA_URL="http://localhost:9191" \
KINETICA_TABLE="benchmark.load_test" \
TOTAL_RECORDS=10000000 \
NUM_THREADS=8 \
KINETICA_BATCH_SIZE=20000 \
NUM_WORKERS=32 \
MESSAGE_SIZE=512 \
go run ./example/load_generator
```

### Truncate table

```bash
KINETICA_URL="http://localhost:9191" \
KINETICA_TABLE="benchmark.load_test" \
TOTAL_RECORDS=0 \
TRUNCATE_TABLE=true \
go run ./example/load_generator
```

### Extended schema with detailed logging

```bash
KINETICA_URL="http://localhost:9191" \
KINETICA_TABLE="benchmark.load_test" \
TOTAL_RECORDS=100000 \
NUM_THREADS=2 \
BETTER_SCHEMA=true \
CSV_OUTPUT=false \
LOG_EVERY_N=10000 \
go run ./example/load_generator
```
