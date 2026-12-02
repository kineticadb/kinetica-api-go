# Go Load Generator - Performance Results

A high-performance, multi-threaded load generator for benchmarking Kinetica bulk insert performance. It uses the `BulkInserter` with `hamba/avro/v2` encoding.

## Test Environment

- **Date:** 2026-02-25
- **System:** Linux 6.8.0-101-generic
- **Go API:** github.com/kineticadb/kinetica-api-go
- **Server:** Kinetica cluster with 2 worker nodes (multi-head ingest enabled)
- **Network:** Local Docker network
- **Multi-head:** Enabled (direct routing to worker nodes: 9192, 9193)

## Benchmark Results

The following benchmarks were run against a local Kinetica cluster with 2 worker nodes (multi-head ingest enabled). All tests used `BulkInserter` with `hamba/avro/v2` encoding.

### Summary Table

| Test | Records | Threads | Workers | Batch | Payload | Snappy | Schema | Time | Throughput |
|------|---------|---------|---------|-------|---------|--------|--------|------|------------|
| 1 | 1M | 4 | 16 | 50K | 1024B | No | Basic | 5.89s | **169,635 rec/s** |
| 2 | 1M | 4 | 16 | 50K | 1024B | Yes | Basic | 3.34s | **299,133 rec/s** |
| 3 | 1M | 8 | 16 | 50K | 1024B | No | Basic | 5.91s | **169,262 rec/s** |
| 4 | 2M | 4 | 16 | 50K | 1024B | Yes | Basic | 6.18s | **323,782 rec/s** |
| 5 | 4M | 4 | 16 | 50K | 1024B | Yes | Basic | 11.55s | **346,440 rec/s** |
| 6 | 4M | 4 | 16 | 50K | 512B | Yes | Basic | 7.55s | **529,521 rec/s** |
| 7 | 2M | 4 | 16 | 50K | 1024B | Yes | Extended | 6.49s | **307,977 rec/s** |

### Detailed Test Descriptions

#### Test 1: Baseline (No Compression)

```bash
KINETICA_URL="http://localhost:9191" KINETICA_TABLE="load_gen_test" \
TOTAL_RECORDS=1000000 NUM_THREADS=4 NUM_WORKERS=16 \
KINETICA_BATCH_SIZE=50000 MESSAGE_SIZE=1024 SNAPPY=false
```

**Results:**
- Elapsed Time: 5.89 seconds
- Throughput: 169,635 rec/s
- Notes: Baseline test with 1KB payloads, no compression. Establishes reference point for comparison.

#### Test 2: Snappy Compression Enabled

```bash
KINETICA_URL="http://localhost:9191" KINETICA_TABLE="load_gen_test" \
TOTAL_RECORDS=1000000 NUM_THREADS=4 NUM_WORKERS=16 \
KINETICA_BATCH_SIZE=50000 MESSAGE_SIZE=1024 SNAPPY=true
```

**Results:**
- Elapsed Time: 3.34 seconds
- Throughput: 299,133 rec/s
- Improvement: **+76%** over baseline
- Notes: Snappy compression significantly reduces network transfer time for 1KB payloads. The compression CPU cost is offset by reduced network latency.

#### Test 3: Increased Producer Threads

```bash
KINETICA_URL="http://localhost:9191" KINETICA_TABLE="load_gen_test" \
TOTAL_RECORDS=1000000 NUM_THREADS=8 NUM_WORKERS=16 \
KINETICA_BATCH_SIZE=50000 MESSAGE_SIZE=1024 SNAPPY=false
```

**Results:**
- Elapsed Time: 5.91 seconds
- Throughput: 169,262 rec/s
- Improvement: **~0%** over Test 1
- Notes: Doubling producer threads from 4 to 8 provides no improvement without compression. The bottleneck is network/server-side, not record generation.

#### Test 4: Sustained Load (2M Records)

```bash
KINETICA_URL="http://localhost:9191" KINETICA_TABLE="load_gen_test" \
TOTAL_RECORDS=2000000 NUM_THREADS=4 NUM_WORKERS=16 \
KINETICA_BATCH_SIZE=50000 MESSAGE_SIZE=1024 SNAPPY=true
```

**Results:**
- Elapsed Time: 6.18 seconds
- Throughput: 323,782 rec/s
- Notes: Doubling the record count shows improved sustained throughput as startup overhead is amortized. The system reaches steady-state performance.

#### Test 5: High Volume (4M Records)

```bash
KINETICA_URL="http://localhost:9191" KINETICA_TABLE="load_gen_test" \
TOTAL_RECORDS=4000000 NUM_THREADS=4 NUM_WORKERS=16 \
KINETICA_BATCH_SIZE=50000 MESSAGE_SIZE=1024 SNAPPY=true
```

**Results:**
- Elapsed Time: 11.55 seconds
- Throughput: 346,440 rec/s
- Notes: At 4M records, the system achieves near-peak sustained throughput. Larger data volumes better amortize connection setup and batch coordination overhead.

#### Test 6: Small Payloads (512 Bytes)

```bash
KINETICA_URL="http://localhost:9191" KINETICA_TABLE="load_gen_test" \
TOTAL_RECORDS=4000000 NUM_THREADS=4 NUM_WORKERS=16 \
KINETICA_BATCH_SIZE=50000 MESSAGE_SIZE=512 SNAPPY=true
```

**Results:**
- Elapsed Time: 7.55 seconds
- Throughput: 529,521 rec/s
- Improvement: **+53%** over Test 5
- Notes: Halving payload size from 1KB to 512B dramatically increases record throughput. Smaller records mean less encoding time, smaller network packets, and faster server-side processing.

#### Test 7: Extended Schema

```bash
KINETICA_URL="http://localhost:9191" KINETICA_TABLE="load_gen_test_ext" \
TOTAL_RECORDS=2000000 NUM_THREADS=4 NUM_WORKERS=16 \
KINETICA_BATCH_SIZE=50000 MESSAGE_SIZE=1024 SNAPPY=true BETTER_SCHEMA=true
```

**Results:**
- Elapsed Time: 6.49 seconds
- Throughput: 307,977 rec/s
- Overhead: **-5%** compared to Test 4
- Notes: The extended schema adds 3 additional fields (threadId, localCount, nanosecond). This increases encoding time and record size, resulting in ~5% lower throughput.

## Key Observations

1. **Snappy compression is highly beneficial for larger payloads**: With 1KB payloads, enabling Snappy improves throughput by ~76%. The reduced network transfer time significantly outweighs the compression CPU cost.

2. **Throughput scales with data volume**: Larger batch runs achieve higher sustained throughput because startup overhead (connection establishment, schema parsing, worker discovery) is amortized across more records.

3. **Payload size has the largest impact**: Reducing payload size from 1KB to 512B increased throughput by 53%. For maximum record throughput, minimize payload size.

4. **Producer threads have diminishing returns without compression**: Increasing from 4 to 8 threads showed no improvement without Snappy. The bottleneck is typically network I/O and server-side processing, not client-side record generation.

5. **Extended schema adds minimal overhead**: Additional fields increase encoding time and record size, but only by ~5%. Use the schema needed for your use case.

6. **Multi-head ingest distributes load**: Batches were distributed across both worker nodes (172.17.0.2:9192 and 172.17.0.2:9193), demonstrating effective load balancing.

## Per-Batch Metrics

During the tests, individual batch metrics showed:

- **Per-batch throughput**: 10K-87K rec/s depending on batch size, compression, and network conditions
- **Network latency**: 300ms-5s per 50K batch (varies with server load and compression)
- **Best batch rates**: Achieved with Snappy compression and smaller payloads

## Recommendations

### For Maximum Throughput

```bash
NUM_THREADS=4              # Match to CPU cores / 2
KINETICA_BATCH_SIZE=50000  # Larger batches reduce overhead
NUM_WORKERS=16             # 4x thread count
MESSAGE_SIZE=512           # Smaller payloads = more records/sec
SNAPPY=true                # Enable compression for network efficiency
```

### For Balanced Performance

```bash
NUM_THREADS=4
KINETICA_BATCH_SIZE=50000
NUM_WORKERS=16
MESSAGE_SIZE=1024
SNAPPY=true
```

### For Memory-Constrained Environments

```bash
NUM_THREADS=2
KINETICA_BATCH_SIZE=10000
NUM_WORKERS=8
MESSAGE_SIZE=1024
SNAPPY=true
```

## Record Schemas

### Basic Schema (`BETTER_SCHEMA=false`)

```json
{
  "type": "record",
  "name": "IngestRecord",
  "fields": [
    {"name": "timestampMillis", "type": "long"},
    {"name": "source", "type": "int"},
    {"name": "payload", "type": "bytes"}
  ]
}
```

### Extended Schema (`BETTER_SCHEMA=true`)

```json
{
  "type": "record",
  "name": "IngestRecord2",
  "fields": [
    {"name": "timestampMillis", "type": "long"},
    {"name": "source", "type": "int"},
    {"name": "threadId", "type": "int"},
    {"name": "localCount", "type": "long"},
    {"name": "nanosecond", "type": "long"},
    {"name": "payload", "type": "bytes"}
  ]
}
```

## Conclusion

The Go Kinetica API demonstrates excellent performance for high-volume data ingestion:

- **Peak throughput:** 529,521 rec/s (4M records, 512B payload, Snappy)
- **Sustained throughput:** 346,440 rec/s (4M records, 1KB payload, Snappy)
- **Compression benefit:** +76% throughput with Snappy enabled
- **Payload size impact:** +53% throughput with 512B vs 1KB payloads
