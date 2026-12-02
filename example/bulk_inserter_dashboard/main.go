// Example: a live monitoring dashboard for a BulkInserter in use.
//
// A MetricsCollector holds the same *BulkInserter the producer inserts
// through, and reads its counters, backpressure metrics and errors without
// getting in the producer's way; a ConsoleDashboard draws them. Both can be
// copied into an application to watch its own inserter.
//
//	inserter, _ := kinetica.NewBulkInserterWithOptions(db, table, 50000, 16, nil)
//	collector := NewMetricsCollector(inserter) // the same inserter, shared
//	go produce(inserter)                       // inserts as usual
//	metrics := collector.Collect()             // reads while it inserts
//
// Run with: go run ./example/bulk_inserter_dashboard
//
// It runs until Ctrl+C, or for DURATION seconds when set. Connection:
// KINETICA_URL, KINETICA_USERNAME, KINETICA_PASSWORD.
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kineticadb/kinetica-api-go/v7/example/common"
	"github.com/kineticadb/kinetica-api-go/v7/kinetica"
)

// ============================================================================
// Reusable dashboard components
// ============================================================================

// DashboardMetrics is a snapshot of an inserter's metrics.
type DashboardMetrics struct {
	Uptime time.Duration

	TotalInserted, TotalUpdated, TotalProcessed int64
	InsertRate, UpdateRate, ThroughputRate      float64

	PendingBatches   int64
	InFlightBatches  int
	AvailablePermits int
	MaxInFlight      int
	UtilizationPct   float64

	ErrorCount, WarningCount int
	ErrorRate                float64
	RecentErrors             []ErrorSummary

	WorkerCount      int
	BatchSize        int
	MultiHeadEnabled bool
	ShardColumns     int

	EstimatedQueueDrain time.Duration // negative when there is no throughput yet
}

// ErrorSummary is an error drained from the inserter.
type ErrorSummary struct {
	WorkerURL   string
	Message     string
	RecordCount int
	Age         time.Duration
}

// MetricsCollector reads the metrics of an inserter it does not own: the
// inserter goes on being used as usual while it is watched.
type MetricsCollector struct {
	inserter *kinetica.BulkInserter
	start    time.Time

	mu         sync.Mutex
	lastTime   time.Time
	lastCounts [3]int64 // inserted, updated, errors
}

// NewMetricsCollector watches inserter.
func NewMetricsCollector(inserter *kinetica.BulkInserter) *MetricsCollector {
	now := time.Now()
	return &MetricsCollector{inserter: inserter, start: now, lastTime: now}
}

// Collect takes a snapshot of the inserter's metrics, its rates measured
// since the last snapshot.
func (c *MetricsCollector) Collect() DashboardMetrics {
	bi := c.inserter
	backpressure := bi.GetBackpressureMetrics()
	m := DashboardMetrics{
		Uptime:           time.Since(c.start),
		TotalInserted:    bi.GetCountInserted(),
		TotalUpdated:     bi.GetCountUpdated(),
		PendingBatches:   backpressure.PendingBatches,
		InFlightBatches:  backpressure.InFlightBatches,
		AvailablePermits: backpressure.AvailablePermits,
		MaxInFlight:      backpressure.MaxInFlightBatches,
		UtilizationPct:   backpressure.UtilizationPct,
		ErrorCount:       bi.GetErrorCount(),
		WarningCount:     bi.GetWarningCount(),
		WorkerCount:      bi.GetWorkerCount(),
		BatchSize:        bi.GetBatchSize(),
		MultiHeadEnabled: bi.IsMultiHeadEnabled(),
		ShardColumns:     bi.GetShardColumnCount(),
	}
	m.TotalProcessed = m.TotalInserted + m.TotalUpdated

	c.mu.Lock()
	now := time.Now()
	if seconds := now.Sub(c.lastTime).Seconds(); seconds > 0 {
		m.InsertRate = float64(m.TotalInserted-c.lastCounts[0]) / seconds
		m.UpdateRate = float64(m.TotalUpdated-c.lastCounts[1]) / seconds
		m.ErrorRate = float64(int64(m.ErrorCount)-c.lastCounts[2]) / seconds
	}
	m.ThroughputRate = m.InsertRate + m.UpdateRate
	c.lastTime, c.lastCounts = now, [3]int64{m.TotalInserted, m.TotalUpdated, int64(m.ErrorCount)}
	c.mu.Unlock()

	m.EstimatedQueueDrain = -1
	if m.ThroughputRate > 0 {
		inFlight := float64(bi.GetInFlightRecordEstimate() + int64(bi.GetBufferedRecordCount()))
		m.EstimatedQueueDrain = time.Duration(inFlight / m.ThroughputRate * float64(time.Second))
	}
	return m
}

// DrainErrorSummaries takes the inserter's queued errors.
func (c *MetricsCollector) DrainErrorSummaries() []ErrorSummary {
	errs := c.inserter.DrainErrors()
	summaries := make([]ErrorSummary, len(errs))
	for i, e := range errs {
		summaries[i] = ErrorSummary{WorkerURL: e.WorkerURL, Message: e.Message, RecordCount: e.RecordCount,
			Age: time.Since(e.Timestamp)}
	}
	return summaries
}

// ConsoleDashboard draws metrics on a terminal.
type ConsoleDashboard struct {
	// MaxRate is the rate a full rate bar stands for.
	MaxRate float64
}

// Render clears the terminal and draws m.
func (d *ConsoleDashboard) Render(m DashboardMetrics) {
	const width = 78
	line := func(format string, args ...any) {
		text := fmt.Sprintf(format, args...)
		if n := len([]rune(text)); n < width {
			text += strings.Repeat(" ", width-n)
		}
		fmt.Printf("║ %s ║\n", text)
	}
	rule := func(left, right string) { fmt.Println(left + strings.Repeat("═", width+2) + right) }

	fmt.Print("\033[2J\033[H")
	rule("╔", "╗")
	line("BULKINSERTER MONITORING DASHBOARD                    uptime %s", m.Uptime.Round(time.Second))
	rule("╠", "╣")
	line("THROUGHPUT")
	line("Inserted: %10s   Updated: %10s   Total: %10s",
		formatNumber(m.TotalInserted), formatNumber(m.TotalUpdated), formatNumber(m.TotalProcessed))
	line("Rate: %10.0f rec/s  [%s]", m.ThroughputRate, bar(m.ThroughputRate/d.MaxRate, 40, "█"))
	rule("╠", "╣")
	line("QUEUE & BACKPRESSURE")
	line("Pending Batches: %6d   In-Flight: %6d   Available Permits: %6d",
		m.PendingBatches, m.InFlightBatches, m.AvailablePermits)
	status, fill := "LOW", "█"
	switch {
	case m.UtilizationPct > 90:
		status, fill = "BACKPRESSURE", "▓"
	case m.UtilizationPct > 70:
		status, fill = "HIGH", "▒"
	case m.UtilizationPct > 30:
		status = "NORMAL"
	}
	line("Utilization: %5.1f%%  [%s]  %s", m.UtilizationPct, bar(m.UtilizationPct/100, 40, fill), status)
	if m.EstimatedQueueDrain >= 0 {
		line("Est. Queue Drain: %v", m.EstimatedQueueDrain.Round(100*time.Millisecond))
	} else {
		line("Est. Queue Drain: N/A (no throughput)")
	}
	rule("╠", "╣")
	line("ERRORS & WARNINGS")
	line("Errors: %6d   Warnings: %6d   Error Rate: %8.2f/s", m.ErrorCount, m.WarningCount, m.ErrorRate)
	for i, e := range m.RecentErrors {
		if i == 3 {
			break
		}
		message := e.Message
		if len(message) > 50 {
			message = message[:47] + "..."
		}
		line("  %d. %s (%d recs)", i+1, message, e.RecordCount)
	}
	rule("╠", "╣")
	line("CONFIGURATION")
	line("Workers: %3d   Batch Size: %6d   Multi-Head: %-5t   Shard Columns: %d",
		m.WorkerCount, m.BatchSize, m.MultiHeadEnabled, m.ShardColumns)
	line("Max In-Flight: %3d", m.MaxInFlight)
	rule("╚", "╝")
	fmt.Println("Press Ctrl+C to stop")
}

func formatNumber(n int64) string {
	switch {
	case n >= 1_000_000_000:
		return fmt.Sprintf("%.2fB", float64(n)/1e9)
	case n >= 1_000_000:
		return fmt.Sprintf("%.2fM", float64(n)/1e6)
	case n >= 1_000:
		return fmt.Sprintf("%.2fK", float64(n)/1e3)
	}
	return strconv.FormatInt(n, 10)
}

// bar draws a fraction of width.
func bar(fraction float64, width int, fill string) string {
	filled := min(max(int(fraction*float64(width)), 0), width)
	return strings.Repeat(fill, filled) + strings.Repeat("░", width-filled)
}

// ============================================================================
// The example: a producer inserting, and the dashboard watching
// ============================================================================

// DashboardTestRecord is a record of the example's table, sharded on id.
type DashboardTestRecord struct {
	ID        int32   `kinetica:"id,shard_key"`
	Category  string  `kinetica:"category"`
	Value     float64 `kinetica:"value"`
	Timestamp int64   `kinetica:"timestamp"`
}

func main() {
	url, options := common.GetConnectionConfig()
	fmt.Println("BulkInserter Monitoring Dashboard Example")
	fmt.Println("Connecting to Kinetica at:", url)
	ctx := context.Background()
	db, err := kinetica.Connect(ctx, []string{url}, options)
	if err != nil {
		log.Fatalf("Connect: %v", err)
	}
	defer db.Close()

	const schemaName = "test_schema"
	table := schemaName + ".dashboard_test"
	_, _ = db.CreateSchema(ctx, &kinetica.CreateSchemaRequest{SchemaName: schemaName, Options: map[string]string{}})
	_, _ = db.ExecuteSqlRaw(ctx, "DROP TABLE IF EXISTS "+table, 0, -9999, "", nil)
	defer db.ExecuteSqlRaw(ctx, "DROP TABLE IF EXISTS "+table, 0, -9999, "", nil)
	recordType, err := kinetica.NewTypeFromStruct[DashboardTestRecord]("dashboard_test_type")
	if err != nil {
		log.Fatal(err)
	}
	typeID, err := recordType.Create(ctx, db)
	if err != nil {
		log.Fatalf("Create type: %v", err)
	}
	if _, err := db.CreateTableRawWithOpts(ctx, table, typeID, nil); err != nil {
		log.Fatalf("Create table: %v", err)
	}
	fmt.Println("Created table:", table)

	// STEP 1: the inserter, shared by the producer and the collector
	inserter, err := kinetica.NewBulkInserterWithOptions(db, table, 10_000, 8, kinetica.NewBulkInserterOptions().
		SetMaxInFlightBatches(50).
		SetFlushOptions(kinetica.NewFlushOptions(false, 10)))
	if err != nil {
		log.Fatalf("NewBulkInserterWithOptions: %v", err)
	}

	// STEP 2: the collector holds the same inserter; it does not own it
	collector := NewMetricsCollector(inserter)
	dashboard := &ConsoleDashboard{MaxRate: 2_000_000}

	// Stop on Ctrl+C, or after DURATION seconds
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt)
	defer stop()
	if seconds, err := strconv.Atoi(os.Getenv("DURATION")); err == nil && seconds > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(seconds)*time.Second)
		defer cancel()
	}

	// STEP 3: the producer, inserting through the shared inserter
	var producer sync.WaitGroup
	producer.Add(1)
	go func() {
		defer producer.Done()
		categories := []string{"A", "B", "C", "D", "E"}
		id := int32(0)
		for ctx.Err() == nil {
			batch := make([]DashboardTestRecord, 1000)
			for i := range batch {
				id++
				batch[i] = DashboardTestRecord{ID: id, Category: categories[i%len(categories)], Value: float64(id) * 0.01,
					Timestamp: time.Now().UnixMilli()}
			}
			if err := kinetica.InsertBatchOf(inserter, batch); err != nil {
				log.Printf("Insert error: %v", err)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()

	// STEP 4: the dashboard, reading while the producer inserts
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for running := true; running; {
		select {
		case <-ctx.Done():
			running = false
		case <-ticker.C:
			metrics := collector.Collect()
			metrics.RecentErrors = collector.DrainErrorSummaries()
			dashboard.Render(metrics)
		}
	}

	// STEP 5: stop the producer, then close: Close waits for every batch
	fmt.Println("\nShutting down...")
	producer.Wait()
	if err := inserter.Close(); err != nil {
		log.Printf("Close: %v", err)
	}
	fmt.Println("Final stats:")
	fmt.Println("  Inserted:", inserter.GetCountInserted())
	fmt.Println("  Updated: ", inserter.GetCountUpdated())
	fmt.Println("  Errors:  ", inserter.GetErrorCount())
	fmt.Println("Done!")
}
