package kinetica

// BatchingSQLClient, which turns INSERT statements into records for a
// BulkInserter.

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync"
	"time"
	"unicode"
)

// BatchingStats sums up what a BatchingSQLClient has done.
type BatchingStats struct {
	// InsertCount is the number of INSERT statements buffered.
	InsertCount uint64
	// RecordsInserted and RecordsUpdated are the records the server
	// inserted, and updated (upserts), in the flushes.
	RecordsInserted int64
	RecordsUpdated  int64
	// FlushCount is the number of flushes: of a table's buffered records
	// through a BulkInserter.
	FlushCount uint64
	// ElapsedMs is the time, in milliseconds, since the first statement.
	ElapsedMs uint64
	// RecordsPerSecond is the records inserted and updated per second since
	// the first statement; their number when less than a millisecond has
	// passed.
	RecordsPerSecond float64
}

// BatchingFlushError reports a flush of a table's buffered records that did
// not insert them all. It is the cause of the Kinetica SQLError a flush
// returns.
type BatchingFlushError struct {
	// Table is the table flushed.
	Table string
	// Records are the records of the flush the BulkInserter was not given:
	// every one when it could not be made, the rest after one it refused
	// otherwise. They are not buffered again.
	Records []*GenericRecord
	// Errors are the failures the BulkInserter queued: the batches, or the
	// records, the server refused. FailedRecordCount is the number of
	// records they count.
	Errors            []InsertError
	FailedRecordCount int
	// Cause is what ended the flush early, if anything: the BulkInserter
	// could not be made, refused a record, or failed to close.
	Cause error
}

// Error describes the records that are not in the table, and why.
func (e *BatchingFlushError) Error() string {
	var reasons []string
	if e.Cause != nil {
		reasons = append(reasons, ErrorMessage(e.Cause))
	}
	if len(e.Errors) > 0 {
		reasons = append(reasons, e.Errors[0].Message)
	}
	return fmt.Sprintf("Flush of table %s failed: %d records not given to the BulkInserter, %d records refused: %s",
		e.Table, len(e.Records), e.FailedRecordCount, strings.Join(reasons, "; "))
}

// Unwrap returns the cause and the BulkInserter's errors, so that errors.Is
// and errors.As reach them.
func (e *BatchingFlushError) Unwrap() []error {
	var errs []error
	if e.Cause != nil {
		errs = append(errs, e.Cause)
	}
	for i := range e.Errors {
		errs = append(errs, &e.Errors[i])
	}
	return errs
}

// batchingConfig holds what the BatchingSQLClientOptions set.
type batchingConfig struct {
	inserterOptions *BulkInserterOptions
	hints           *SQLHints
}

// BatchingSQLClientOption sets how a BatchingSQLClient inserts and runs
// statements.
type BatchingSQLClientOption func(*batchingConfig)

// WithBatchingInserterOptions sets the options of the BulkInserters the
// INSERT statements are flushed through, such as upserts. They are copied.
func WithBatchingInserterOptions(options *BulkInserterOptions) BatchingSQLClientOption {
	return func(c *batchingConfig) {
		c.inserterOptions = options
	}
}

// WithBatchingHints sets the SQL hints, as SetHints does.
func WithBatchingHints(hints *SQLHints) BatchingSQLClientOption {
	return func(c *batchingConfig) {
		c.hints = hints
	}
}

// BatchingSQLClient runs SQL statements, batching INSERT INTO ... VALUES
// statements for a bulk load.
//
// The rows of an INSERT statement become records of the table's type
// (NewTypeFromTable, read once per table), buffered per table. When a
// table's buffer reaches the batch size, its records are flushed through the
// table's BulkInserter, which sends them in batches of the batch size to the
// table's worker ranks. Every other statement is first preceded by a flush of
// every buffer, so that it sees the records, then run through an SQLClient
// with the hints' options.
//
// A table's BulkInserter is made at its first flush and serves the flushes
// after it, which wait for their records to land, so that it holds no record
// between flushes. It is closed, and made again at the table's next flush,
// when SetHints changes the options or a flush fails; Close closes them all.
//
// An INSERT is batched when the statement starts with INSERT INTO (one space,
// any case), names its columns, has VALUES rows, and carries no inline hints
// (a comment holding KI_HINT); every other INSERT, such as one without a
// column list, an INSERT INTO ... SELECT, or one with a comment before it, is
// run as it is. ParseInsertStatement reads it, and ParseSQLValue its values.
// An INSERT with inline hints is run as it is, as any other statement, so
// that its hints apply: the BulkInserter would not apply them.
//
// The identifiers of a batched INSERT are read as the server reads them: a
// quoted one, "...", is unquoted, a doubled " standing for one. A quoted
// column name matches the column of exactly that name; an unquoted one, the
// column of that name or else the first whose name matches it ignoring case.
// The table name, [schema.]table, is unquoted part by part.
//
// A BatchingSQLClient is safe for concurrent use; its methods run one at a
// time.
type BatchingSQLClient struct {
	mu sync.Mutex

	db          *Kinetica
	sqlClient   *SQLClient
	batchSize   int
	numWorkers  int
	baseOptions *BulkInserterOptions
	options     *BulkInserterOptions
	hints       *SQLHints

	// tables are the tables INSERT statements have named, unquoted, in the
	// order first seen, and buffers their types, records and BulkInserters.
	tables  []string
	buffers map[string]*batchingBuffer

	start           time.Time
	insertCount     uint64
	recordsInserted int64
	recordsUpdated  int64
	flushCount      uint64
	closed          bool
}

// batchingBuffer holds the type of a table, its records not yet flushed and
// the BulkInserter that flushes them.
type batchingBuffer struct {
	recordType *Type
	records    []*GenericRecord
	// columns are the table's columns by the names INSERT statements have
	// written for them.
	columns map[string]*Column

	// inserter is the table's BulkInserter, nil until the next flush makes
	// one. inserted and updated are its counts already added to the
	// client's.
	inserter          *BulkInserter
	inserted, updated int64
}

// NewBatchingSQLClient returns a client that flushes a table's INSERT
// records when batchSize of them are buffered, through BulkInserters of
// numWorkers flush workers (one per CPU when below 1). The options set the
// BulkInserter options and the hints.
//
// The hints' update_on_existing_pk and ignore_existing_pk, when set, are
// applied to the BulkInserter options, whether or not BulkInserter options
// are given. A batch size below 1 is refused, with a Kinetica error whose
// cause is a KindConfig *Error.
func NewBatchingSQLClient(db *Kinetica, batchSize, numWorkers int, options ...BatchingSQLClientOption) (*BatchingSQLClient, error) {
	if batchSize < 1 {
		return nil, newSQLKineticaError(NewError(KindConfig, fmt.Sprintf("The batch size must be positive, got %d.", batchSize)))
	}
	var config batchingConfig
	for _, option := range options {
		option(&config)
	}
	sqlClient, err := NewSQLClient(db)
	if err != nil {
		return nil, err
	}
	client := &BatchingSQLClient{
		db:          db,
		sqlClient:   sqlClient,
		batchSize:   batchSize,
		numWorkers:  numWorkers,
		baseOptions: cloneBulkInserterOptions(config.inserterOptions),
		buffers:     map[string]*batchingBuffer{},
	}
	client.setHints(config.hints)
	return client, nil
}

// cloneBulkInserterOptions returns a copy of options that changes to either
// do not affect, or nil for nil.
func cloneBulkInserterOptions(options *BulkInserterOptions) *BulkInserterOptions {
	if options == nil {
		return nil
	}
	clone := *options
	clone.InsertOptions = maps.Clone(options.InsertOptions)
	if options.FlushOptions != nil {
		flushOptions := *options.FlushOptions
		clone.FlushOptions = &flushOptions
	}
	return &clone
}

// SetHints replaces the hints. Their options are sent with every statement
// run as it is, and their update_on_existing_pk and ignore_existing_pk, when
// set, replace those of the BulkInserter options given, for the flushes to
// come: a hint set to true turns its option on, and one set to false turns
// it off. The tables' BulkInserters are closed, to be made again with the
// new options at the next flush.
func (c *BatchingSQLClient) SetHints(hints *SQLHints) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.setHints(hints)
	if !c.closed {
		for _, table := range c.tables {
			// A flush leaves its inserter holding no record and no failure,
			// so its close has nothing to report but the unexpected
			if err := c.closeInserter(table); err != nil {
				c.db.Logger().Sugar().Warnf("Closing the BulkInserter of table '%s' failed: %s", table, ErrorMessage(err))
			}
		}
	}
}

// setHints is SetHints, with the lock held.
func (c *BatchingSQLClient) setHints(hints *SQLHints) {
	c.hints = hints.Clone()
	options := cloneBulkInserterOptions(c.baseOptions)
	update, updateSet := c.hints.UpdateOnExistingPK()
	ignore, ignoreSet := c.hints.IgnoreExistingPK()
	if (updateSet || ignoreSet) && options == nil {
		options = NewBulkInserterOptions()
	}
	if updateSet {
		options.SetUpdateOnExistingPK(update)
	}
	if ignoreSet {
		options.SetIgnoreExistingPK(ignore)
	}
	c.options = options
}

// Hints returns a copy of the hints.
func (c *BatchingSQLClient) Hints() *SQLHints {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hints.Clone()
}

// Kinetica returns the connection the client runs statements on.
func (c *BatchingSQLClient) Kinetica() *Kinetica {
	return c.db
}

// Execute runs sql. An INSERT INTO ... VALUES statement is buffered, and nil
// returned; its table's records are flushed when they reach the batch size.
// Any other statement is run once every buffer is flushed, and its result
// returned.
//
// An INSERT that cannot be read, names a column the table does not have, or
// has a value its column cannot take fails with a Parse or ColumnNotFound
// SQLError, buffering none of its rows and not counted; one whose table's
// type cannot be read fails with a Kinetica error. A flush that fails is a
// Kinetica error whose cause is a *BatchingFlushError.
//
// ctx bounds the requests a statement and its flushes send, but not the wait
// for a BulkInserter's batches to land, which has no limit.
func (c *BatchingSQLClient) Execute(ctx context.Context, sql string) (*SQLResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, errBatchingClosed()
	}
	if c.start.IsZero() {
		c.start = time.Now()
	}
	if isBatchedInsert(sql) {
		return nil, c.bufferInsert(ctx, sql)
	}
	if err := c.flushAll(ctx); err != nil {
		return nil, err
	}
	if c.hints.IsEmpty() {
		return c.sqlClient.Execute(ctx, sql)
	}
	return c.sqlClient.ExecuteWithOptions(ctx, sql, 0, EndOfSet, c.hints.ToOptionsMap())
}

// errBatchingClosed is the error of a closed client's Execute and Flush.
func errBatchingClosed() error {
	return newSQLKineticaError(NewError(KindConfig, "The BatchingSQLClient is closed."))
}

// isBatchedInsert reports whether sql is an INSERT the client buffers: one
// that starts with INSERT INTO, carries no inline hints, and is laid out as
// ParseInsertStatement reads it, so that the parser reads what the server
// would. Any other INSERT, such as one without a column list or an INSERT
// INTO ... SELECT, is run as it is.
//
// The layout is: the table name, [schema.]table, each part an identifier
// (see parseSQLIdentifier), then the column list, after white space and
// comments, holding the statement's first '(', and identifiers separated by
// commas; then, after white space only, VALUES and rows (see isValueRows).
func isBatchedInsert(sql string) bool {
	const insertInto = "INSERT INTO"
	statement := strings.TrimSpace(sql)
	if !hasPrefixFoldASCII(statement, insertInto) || hasInlineHint(statement) {
		return false
	}
	// The table name, as ParseInsertStatement reads it: to the first '(' or
	// white space after INTO
	afterInto := strings.TrimLeftFunc(statement[len(insertInto):], unicode.IsSpace)
	tableEnd := strings.IndexFunc(afterInto, func(r rune) bool { return r == '(' || unicode.IsSpace(r) })
	if tableEnd < 0 {
		return false
	}
	if _, ok := parseSQLTableName(afterInto[:tableEnd]); !ok {
		return false
	}
	// The column list, which ParseInsertStatement takes from the statement's
	// first '(' to the first ')' after it
	rest := skipSpaceAndComments(afterInto[tableEnd:])
	if !strings.HasPrefix(rest, "(") || strings.IndexByte(statement, '(') != len(statement)-len(rest) {
		return false
	}
	columnsEnd := strings.IndexByte(rest, ')')
	if columnsEnd < 0 {
		return false
	}
	for _, column := range strings.Split(rest[1:columnsEnd], ",") {
		if _, _, ok := parseSQLIdentifier(strings.TrimSpace(column)); !ok {
			return false
		}
	}
	const values = "VALUES"
	rest = strings.TrimLeftFunc(rest[columnsEnd+1:], unicode.IsSpace)
	if !hasPrefixFoldASCII(rest, values) || len(rest) > len(values) && isIdentifierByte(rest[len(values)]) {
		return false
	}
	return isValueRows(rest[len(values):])
}

// isValueRows reports whether s, the text after VALUES, holds rows only,
// which ParseInsertStatement reads as the server does: rows in parentheses
// separated by commas, with white space between them and no comment in them,
// then an optional semicolon and comments without parentheses. The parser
// would take a row from a comment, and a comment in a row as part of a
// value.
func isValueRows(s string) bool {
	for {
		s = strings.TrimLeftFunc(s, unicode.IsSpace)
		if !strings.HasPrefix(s, "(") {
			return false
		}
		end := closingParenthesis(s)
		if end < 0 || hasComment(s[:end]) {
			return false
		}
		s = strings.TrimLeftFunc(s[end+1:], unicode.IsSpace)
		if !strings.HasPrefix(s, ",") {
			break
		}
		s = s[1:]
	}
	s = strings.TrimPrefix(s, ";")
	return skipSpaceAndComments(s) == "" && !strings.Contains(s, "(")
}

// hasComment reports whether s holds the start of a comment, /* or --,
// outside quoted strings.
func hasComment(s string) bool {
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '\'' || c == '"':
			quote = c
		case strings.HasPrefix(s[i:], "--") || strings.HasPrefix(s[i:], "/*"):
			return true
		}
	}
	return false
}

// parseSQLIdentifier reads name, an identifier as an INSERT statement writes
// it, and reports whether it is one. A quoted identifier, "...", in which a
// doubled " stands for one and any other " is refused, is the text between
// its quotes, which may not be empty. An unquoted one is ASCII letters,
// digits, '_' and non-ASCII characters, taken as they are.
func parseSQLIdentifier(name string) (identifier string, quoted, ok bool) {
	if !strings.HasPrefix(name, `"`) {
		if name == "" {
			return "", false, false
		}
		for i := 0; i < len(name); i++ {
			if !isIdentifierByte(name[i]) {
				return "", false, false
			}
		}
		return name, false, true
	}
	if len(name) < 3 || !strings.HasSuffix(name, `"`) {
		return "", false, false
	}
	inner := name[1 : len(name)-1]
	var unquoted strings.Builder
	for i := 0; i < len(inner); i++ {
		if inner[i] == '"' {
			if i+1 == len(inner) || inner[i+1] != '"' {
				return "", false, false
			}
			i++
		}
		unquoted.WriteByte(inner[i])
	}
	return unquoted.String(), true, true
}

// parseSQLTableName reads table, a table name as an INSERT statement writes
// it, [schema.]table with each part an identifier, and returns it with each
// part unquoted, as /show/table and the BulkInserter take it, or false if it
// is not one. A quoted part holding a '.' is refused: unquoted, it would
// read as two parts.
func parseSQLTableName(table string) (string, bool) {
	var parts []string
	inQuotes, start := false, 0
	for i := 0; i <= len(table); i++ {
		switch {
		case i == len(table) || table[i] == '.' && !inQuotes:
			part, _, ok := parseSQLIdentifier(table[start:i])
			if !ok || strings.Contains(part, ".") {
				return "", false
			}
			parts = append(parts, part)
			start = i + 1
		case table[i] == '"':
			inQuotes = !inQuotes
		}
	}
	if len(parts) > 2 {
		return "", false
	}
	return strings.Join(parts, "."), true
}

// hasInlineHint reports whether statement carries a Kinetica hint: a
// comment, /* ... */ or -- to the end of the line, outside quoted strings,
// that holds KI_HINT in any case.
func hasInlineHint(statement string) bool {
	const hint = "KI_HINT"
	var quote byte
	for i := 0; i < len(statement); i++ {
		c := statement[i]
		var comment string
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
			}
			continue
		case c == '\'' || c == '"':
			quote = c
			continue
		case strings.HasPrefix(statement[i:], "/*"):
			end := strings.Index(statement[i+2:], "*/")
			if end < 0 {
				end = len(statement) - i - 2
			}
			comment = statement[i+2 : i+2+end]
			i += 2 + end + 1
		case strings.HasPrefix(statement[i:], "--"):
			end := strings.IndexByte(statement[i:], '\n')
			if end < 0 {
				end = len(statement) - i
			}
			comment = statement[i+2 : i+end]
			i += end
		default:
			continue
		}
		if indexFoldASCII(comment, hint) >= 0 {
			return true
		}
	}
	return false
}

// skipSpaceAndComments returns s without the white space and the SQL
// comments, /* ... */ and -- to the end of the line, it starts with.
func skipSpaceAndComments(s string) string {
	for {
		s = strings.TrimLeftFunc(s, unicode.IsSpace)
		switch {
		case strings.HasPrefix(s, "/*"):
			end := strings.Index(s[2:], "*/")
			if end < 0 {
				return ""
			}
			s = s[2+end+2:]
		case strings.HasPrefix(s, "--"):
			end := strings.IndexByte(s, '\n')
			if end < 0 {
				return ""
			}
			s = s[end+1:]
		default:
			return s
		}
	}
}

// isIdentifierByte reports whether c may continue an unquoted identifier.
func isIdentifierByte(c byte) bool {
	return c == '_' || '0' <= c && c <= '9' || 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || c >= 0x80
}

// closingParenthesis returns the index of the parenthesis that closes the
// one s starts with, outside quoted strings, or -1.
func closingParenthesis(s string) int {
	depth := 0
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '\'' || c == '"':
			quote = c
		case c == '(':
			depth++
		case c == ')':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// bufferInsert parses an INSERT and buffers its rows as records of its
// table's type, then flushes the table if its buffer has reached the batch
// size. Nothing is buffered or counted unless every row converts.
func (c *BatchingSQLClient) bufferInsert(ctx context.Context, sql string) error {
	parsed, err := ParseInsertStatement(sql)
	if err != nil {
		return err
	}
	table, ok := parseSQLTableName(parsed.TableName)
	if !ok {
		return newSQLParseError("Could not find table name", nil)
	}
	buffer, ok := c.buffers[table]
	if !ok {
		recordType, err := NewTypeFromTable(ctx, c.db, table)
		if err != nil {
			return newSQLKineticaError(err)
		}
		buffer = &batchingBuffer{recordType: recordType, columns: map[string]*Column{}}
		c.buffers[table] = buffer
		c.tables = append(c.tables, table)
	}

	columns := make([]*Column, len(parsed.Columns))
	for i, name := range parsed.Columns {
		if columns[i] = buffer.column(name); columns[i] == nil {
			return newSQLColumnNotFoundError(name)
		}
	}
	records := make([]*GenericRecord, 0, len(parsed.ValueRows))
	for _, row := range parsed.ValueRows {
		record := buffer.recordType.NewRecord()
		for i, column := range columns {
			value, err := ParseSQLValue(row[i], column)
			if err != nil {
				return err
			}
			if err := record.PutByName(column.Name(), value); err != nil {
				return err
			}
		}
		records = append(records, record)
	}
	buffer.records = append(buffer.records, records...)
	c.insertCount++

	if len(buffer.records) >= c.batchSize {
		return c.flushTable(ctx, table)
	}
	return nil
}

// column returns the column an INSERT's column list names as written, or nil
// if there is none: for a quoted name, the column of exactly that name,
// unquoted; for an unquoted one, the column of that name, or else the first,
// in order, whose name matches it ignoring case.
func (b *batchingBuffer) column(written string) *Column {
	if column, ok := b.columns[written]; ok {
		return column
	}
	name, quoted, ok := parseSQLIdentifier(written)
	if !ok {
		return nil
	}
	column := b.recordType.ColumnByName(name)
	if column == nil && !quoted {
		for _, candidate := range b.recordType.Columns() {
			if strings.EqualFold(candidate.Name(), name) {
				column = candidate
				break
			}
		}
	}
	if column != nil {
		b.columns[written] = column
	}
	return column
}

// flushTable sends the buffered records of table through its BulkInserter,
// made first if it has none, waits for them to land and adds the counts. The
// records leave the buffer: those not inserted are reported in a
// *BatchingFlushError. A flush that fails closes the inserter, so that the
// next one starts afresh: one whose records the server refused may have
// stopped taking records.
func (c *BatchingSQLClient) flushTable(ctx context.Context, table string) error {
	buffer := c.buffers[table]
	if buffer == nil || len(buffer.records) == 0 {
		return nil
	}
	records := buffer.records
	buffer.records = nil

	failure := &BatchingFlushError{Table: table}
	if buffer.inserter == nil {
		inserter, err := NewBulkInserterContext(ctx, c.db, table, c.batchSize, c.numWorkers, cloneBulkInserterOptions(c.options))
		if err != nil {
			failure.Records, failure.Cause = records, err
			return newSQLKineticaError(failure)
		}
		buffer.inserter, buffer.inserted, buffer.updated = inserter, 0, 0
	}
	inserter := buffer.inserter
	for i, record := range records {
		if err := inserter.Insert(record); err != nil {
			failure.Records, failure.Cause = records[i:], err
			break
		}
	}
	// The batches that failed come back from Flush as an *InsertErrors; they
	// are in the error queue, read below, and are not its cause
	var failed *InsertErrors
	if err := inserter.Flush(); err != nil && failure.Cause == nil && !errors.As(err, &failed) {
		failure.Cause = err
	}
	c.addCounts(buffer)
	failure.Errors = inserter.DrainErrors()
	if failure.Cause != nil || len(failure.Errors) > 0 {
		if err := c.closeInserter(table); err != nil {
			var closeFailure *BatchingFlushError
			if errors.As(err, &closeFailure) {
				failure.Errors = append(failure.Errors, closeFailure.Errors...)
				if failure.Cause == nil {
					failure.Cause = closeFailure.Cause
				}
			}
		}
	}
	for i := range failure.Errors {
		failure.FailedRecordCount += failure.Errors[i].RecordCount
	}
	if failure.Cause == nil {
		c.flushCount++
	}
	if failure.Cause != nil || len(failure.Errors) > 0 {
		return newSQLKineticaError(failure)
	}
	return nil
}

// addCounts adds the counts of the buffer's inserter since they were last
// added.
func (c *BatchingSQLClient) addCounts(buffer *batchingBuffer) {
	inserted, updated := buffer.inserter.GetCountInserted(), buffer.inserter.GetCountUpdated()
	c.recordsInserted += inserted - buffer.inserted
	c.recordsUpdated += updated - buffer.updated
	buffer.inserted, buffer.updated = inserted, updated
}

// closeInserter closes the inserter of table, if it has one, adds its last
// counts and drops it. A close that fails, or that leaves failures in the
// inserter's error queue, is a Kinetica error whose cause is a
// *BatchingFlushError with no records.
func (c *BatchingSQLClient) closeInserter(table string) error {
	buffer := c.buffers[table]
	if buffer == nil || buffer.inserter == nil {
		return nil
	}
	inserter := buffer.inserter
	failure := &BatchingFlushError{Table: table}
	// The failed batches the *InsertErrors reports are in the error queue
	var failed *InsertErrors
	if err := inserter.Close(); err != nil && !errors.As(err, &failed) {
		failure.Cause = err
	}
	c.addCounts(buffer)
	buffer.inserter, buffer.inserted, buffer.updated = nil, 0, 0
	failure.Errors = inserter.DrainErrors()
	if failure.Cause == nil && len(failure.Errors) == 0 {
		return nil
	}
	for i := range failure.Errors {
		failure.FailedRecordCount += failure.Errors[i].RecordCount
	}
	return newSQLKineticaError(failure)
}

// flushAll flushes every table, in the order first seen, and returns the
// failures joined.
func (c *BatchingSQLClient) flushAll(ctx context.Context) error {
	var failures []error
	for _, table := range c.tables {
		if err := c.flushTable(ctx, table); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

// Flush flushes every table's buffered records, in the order the tables
// were first seen, trying each even when one fails. It returns the failures
// joined, each a Kinetica error whose cause is a *BatchingFlushError.
func (c *BatchingSQLClient) Flush(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return errBatchingClosed()
	}
	return c.flushAll(ctx)
}

// Close flushes every table's buffered records, as Flush does, closes the
// tables' BulkInserters, and returns the statistics. The client is closed
// even when a flush fails: Execute and Flush then fail, and Close returns the
// statistics again. A BulkInserter that fails to close adds a Kinetica error
// whose cause is a *BatchingFlushError with no records.
func (c *BatchingSQLClient) Close(ctx context.Context) (BatchingStats, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return c.stats(), nil
	}
	err := c.flushAll(ctx)
	var closeFailures []error
	for _, table := range c.tables {
		if closeErr := c.closeInserter(table); closeErr != nil {
			closeFailures = append(closeFailures, closeErr)
		}
	}
	if len(closeFailures) > 0 {
		err = errors.Join(append([]error{err}, closeFailures...)...)
	}
	c.closed = true
	return c.stats(), err
}

// Stats returns the statistics so far.
func (c *BatchingSQLClient) Stats() BatchingStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stats()
}

// stats is Stats, with the lock held.
func (c *BatchingSQLClient) stats() BatchingStats {
	var elapsedMs uint64
	if !c.start.IsZero() {
		elapsedMs = uint64(time.Since(c.start).Milliseconds())
	}
	records := float64(c.recordsInserted + c.recordsUpdated)
	perSecond := records
	if elapsedMs > 0 {
		perSecond = records / (float64(elapsedMs) / 1000)
	}
	return BatchingStats{
		InsertCount:      c.insertCount,
		RecordsInserted:  c.recordsInserted,
		RecordsUpdated:   c.recordsUpdated,
		FlushCount:       c.flushCount,
		ElapsedMs:        elapsedMs,
		RecordsPerSecond: perSecond,
	}
}

// PendingCount returns the number of records buffered, of every table.
func (c *BatchingSQLClient) PendingCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, buffer := range c.buffers {
		n += len(buffer.records)
	}
	return n
}
