package kifs

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/kineticadb/kinetica-api-go/v7/kinetica"
	"go.uber.org/zap"
)

// ============================================================================
// Enumerations
// ============================================================================

// FileType is the type of the files ingested. The server takes the value as
// is.
type FileType string

const (
	// FileTypeDelimitedText is delimited text, such as CSV: what the server
	// assumes when no type is given and none can be told from a file's
	// extension.
	FileTypeDelimitedText FileType = "delimited_text"
	// FileTypeParquet is Parquet.
	FileTypeParquet FileType = "parquet"
	// FileTypeJSON is JSON.
	FileTypeJSON FileType = "json"
	// FileTypeORC is ORC.
	FileTypeORC FileType = "orc"
	// FileTypeAvro is Avro.
	FileTypeAvro FileType = "avro"
	// FileTypeShapefile is a shapefile.
	FileTypeShapefile FileType = "shapefile"
	// FileTypeGeoJSON is GeoJSON.
	FileTypeGeoJSON FileType = "geojson"
	// FileTypeGDB is the Esri GDB format.
	FileTypeGDB FileType = "gdb"
)

// ErrorHandlingMode is how the server handles a record it cannot insert.
// The server takes the value as is.
type ErrorHandlingMode string

const (
	// ErrorHandlingPermissive inserts what can be, setting what cannot to
	// null.
	ErrorHandlingPermissive ErrorHandlingMode = "permissive"
	// ErrorHandlingIgnoreBadRecords skips a record that cannot be inserted.
	// The server deprecates it: it is another name for ErrorHandlingSkip.
	ErrorHandlingIgnoreBadRecords ErrorHandlingMode = "ignore_bad_records"
	// ErrorHandlingAbort stops at the first record that cannot be inserted:
	// what the server does when no mode is given.
	ErrorHandlingAbort ErrorHandlingMode = "abort"
	// ErrorHandlingSkip skips a record that cannot be inserted.
	ErrorHandlingSkip ErrorHandlingMode = "skip"
)

// TypeInferenceMode is how the server infers the types of the columns of a
// table it creates.
type TypeInferenceMode string

const (
	// TypeInferenceSpeed infers from a sample, quickly.
	TypeInferenceSpeed TypeInferenceMode = "speed"
	// TypeInferenceAccuracy scans all the data for the best types: what the
	// server does when no mode is given.
	TypeInferenceAccuracy TypeInferenceMode = "accuracy"
)

// What the server uses for an ingest option that is not set. An option left
// unset is not sent, so these are for a caller that wants to show or compare
// the value in effect.
const (
	// DefaultFileType is the file type the server assumes when none is given
	// and none can be told from a file's extension.
	DefaultFileType = FileTypeDelimitedText
	// DefaultErrorHandlingMode is the error handling mode the server uses
	// when none is given.
	DefaultErrorHandlingMode = ErrorHandlingAbort
	// DefaultTypeInferenceMode is the type inference mode the server uses
	// when none is given.
	DefaultTypeInferenceMode = TypeInferenceAccuracy
)

// IngestionMode is the ingestion_mode option.
type IngestionMode string

const (
	// IngestionModeFull performs a full ingestion.
	IngestionModeFull IngestionMode = "full"
	// IngestionModeDryRun performs a dry run without actually ingesting.
	IngestionModeDryRun IngestionMode = "dry_run"
	// IngestionModeTypeInferenceOnly only performs type inference.
	IngestionModeTypeInferenceOnly IngestionMode = "type_inference_only"
)

// TableInsertMode is the table_insert_mode option.
type TableInsertMode string

const (
	// TableInsertModeSingle inserts every file into the one table.
	TableInsertModeSingle TableInsertMode = "single"
	// TableInsertModeBatch inserts the files in batches.
	TableInsertModeBatch TableInsertMode = "batch"
)

// PartitionType is how a table created for the ingest is partitioned. Its
// value is the type's name in lowercase; the server documents the names in
// uppercase, which is how TableCreationOptions.SetPartitionType sends them.
type PartitionType string

const (
	// PartitionTypeNone leaves the table unpartitioned.
	PartitionTypeNone PartitionType = ""
	// PartitionTypeRange partitions by ranges of values: the default.
	PartitionTypeRange PartitionType = "range"
	// PartitionTypeInterval partitions by intervals of values.
	PartitionTypeInterval PartitionType = "interval"
	// PartitionTypeList partitions by lists of values.
	PartitionTypeList PartitionType = "list"
	// PartitionTypeHash partitions by hash.
	PartitionTypeHash PartitionType = "hash"
	// PartitionTypeSeries partitions by series.
	PartitionTypeSeries PartitionType = "series"
)

// String returns the type's name, in lowercase.
func (p PartitionType) String() string {
	return string(p)
}

// ============================================================================
// Option names
// ============================================================================

// Names of the ingest options.
const (
	IngestOptionBadRecordTableName          = "bad_record_table_name"
	IngestOptionBadRecordTableLimit         = "bad_record_table_limit"
	IngestOptionBatchSize                   = "batch_size"
	IngestOptionColumnFormats               = "column_formats"
	IngestOptionColumnsToLoad               = "columns_to_load"
	IngestOptionColumnsToSkip               = "columns_to_skip"
	IngestOptionDatasourceName              = "datasource_name"
	IngestOptionDefaultColumnFormats        = "default_column_formats"
	IngestOptionErrorHandling               = "error_handling"
	IngestOptionFileType                    = "file_type"
	IngestOptionIngestionMode               = "ingestion_mode"
	IngestOptionLoadingMode                 = "loading_mode"
	IngestOptionPrimaryKeys                 = "primary_keys"
	IngestOptionShardKeys                   = "shard_keys"
	IngestOptionSubscribe                   = "subscribe"
	IngestOptionPollInterval                = "poll_interval"
	IngestOptionTextCommentString           = "text_comment_string"
	IngestOptionTextDelimiter               = "text_delimiter"
	IngestOptionTextEscapeCharacter         = "text_escape_character"
	IngestOptionTextHasHeader               = "text_has_header"
	IngestOptionTextHeaderPropertyDelimiter = "text_header_property_delimiter"
	IngestOptionTextNullString              = "text_null_string"
	IngestOptionTextQuoteCharacter          = "text_quote_character"
	IngestOptionTruncateTable               = "truncate_table"
	IngestOptionNumTasksPerRank             = "num_tasks_per_rank"
	IngestOptionTypeInferenceMode           = "type_inference_mode"
	IngestOptionTableInsertMode             = "table_insert_mode"
	// Text inference, load limit, filter and point storage options.
	IngestOptionInferTextDelimiter = "infer_text_delimiter"
	IngestOptionInferTextHasHeader = "infer_text_has_header"
	IngestOptionMaxRecordsToLoad   = "max_records_to_load"
	IngestOptionExpression         = "expression"
	IngestOptionStorePointsAsXY    = "store_points_as_xy"
	IngestOptionStorePointsAsXYZ   = "store_points_as_xyz"
)

// Names of the table creation options.
const (
	TableCreationOptionTypeID               = "type_id"
	TableCreationOptionNoErrorIfExists      = "no_error_if_exists"
	TableCreationOptionIsReplicated         = "is_replicated"
	TableCreationOptionForeignKeys          = "foreign_keys"
	TableCreationOptionForeignShardKey      = "foreign_shard_key"
	TableCreationOptionPartitionType        = "partition_type"
	TableCreationOptionPartitionKeys        = "partition_keys"
	TableCreationOptionPartitionDefinitions = "partition_definitions"
	TableCreationOptionIsAutomaticPartition = "is_automatic_partition"
	TableCreationOptionTTL                  = "ttl"
	TableCreationOptionChunkSize            = "chunk_size"
	TableCreationOptionChunkBytes           = "chunk_bytes"
	TableCreationOptionIsResultTable        = "is_result_table"
	TableCreationOptionStrategyDefinition   = "strategy_definition"
)

// optionSet holds options by name, a name set again taking the new value.
// A Go map has no order, so the options reach the request, and the wire, in
// no particular order. The server reads them by name.
type optionSet struct {
	values map[string]string
}

func (s *optionSet) put(key, value string) {
	if s.values == nil {
		s.values = make(map[string]string)
	}
	s.values[key] = value
}

// warnOption logs a warning about an option value ignored. The options
// belong to no client, so the warning goes to zap's global logger; it is
// silent unless the application installs one with zap.ReplaceGlobals. The
// caller a logger reports for it is the setter that refused the value.
func warnOption(message string) {
	zap.L().WithOptions(zap.AddCallerSkip(1)).Warn(message)
}

// mergedOptions returns options with additional over them.
func mergedOptions(options, additional optionSet) map[string]string {
	merged := make(map[string]string, len(options.values)+len(additional.values))
	for key, value := range options.values {
		merged[key] = value
	}
	for key, value := range additional.values {
		merged[key] = value
	}
	return merged
}

// distinct returns the names, each once, in the order first given.
func distinct(names []string) []string {
	seen := make(map[string]bool, len(names))
	result := make([]string, 0, len(names))
	for _, name := range names {
		if !seen[name] {
			seen[name] = true
			result = append(result, name)
		}
	}
	return result
}

// toJSON writes v as JSON, nothing HTML-escaped.
//
// A Go map has no order to keep, so encoding/json writes its keys sorted,
// whatever order the map was filled in; the server reads the entries alike
// in any order. A list keeps its order.
func toJSON(v any) string {
	var b bytes.Buffer
	encoder := json.NewEncoder(&b)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(v)
	return strings.TrimSuffix(b.String(), "\n")
}

func containsAny(names, others []string) bool {
	for _, name := range names {
		for _, other := range others {
			if name == other {
				return true
			}
		}
	}
	return false
}

// ============================================================================
// IngestOptions - Options for file ingestion into tables
// ============================================================================

// ColumnFormat is the format of a column's values: the kind of value and
// its format, such as {"date", "%Y-%m-%d"}.
type ColumnFormat struct {
	Kind   string
	Format string
}

// IngestOptions are the options of the /insert/records/fromfiles request an
// ingest makes.
//
// Nothing is sent unless set. Each setter sets its option as well as its
// value; an option without a setter can be given with Put, which wins over
// the setters.
type IngestOptions struct {
	badRecordTableName          string
	badRecordTableLimit         int64
	columnFormats               map[string]ColumnFormat
	columnsToLoad               []string
	columnsToSkip               []string
	defaultColumnFormats        map[string]string
	errorHandlingMode           ErrorHandlingMode
	fileType                    FileType
	primaryKeys                 []string
	shardKeys                   []string
	textCommentString           string
	textDelimiter               string
	textEscapeCharacter         string
	textHasHeader               bool
	textHeaderPropertyDelimiter string
	textNullString              string
	textQuoteCharacter          string
	truncateTable               bool
	typeInferenceMode           TypeInferenceMode

	inferTextDelimiter bool
	inferTextHasHeader bool
	ingestionMode      IngestionMode
	tableInsertMode    TableInsertMode
	batchSize          int64
	maxRecordsToLoad   int64
	loadingMode        string
	numTasksPerRank    int
	expression         string
	datasourceName     string
	storePointsAsXY    bool
	storePointsAsXYZ   bool

	options    optionSet
	additional optionSet
}

// NewDefaultIngestOptions creates IngestOptions with nothing set. The
// server's defaults then apply.
func NewDefaultIngestOptions() *IngestOptions {
	return &IngestOptions{}
}

// GetBadRecordTableName returns the table bad records go to.
func (o *IngestOptions) GetBadRecordTableName() string { return o.badRecordTableName }

// SetBadRecordTableName sets the table bad records go to; an empty name is
// ignored, with a warning.
func (o *IngestOptions) SetBadRecordTableName(tableName string) *IngestOptions {
	if tableName == "" {
		warnOption("BAD_RECORD_TABLE_NAME is either null or empty, value not set")
		return o
	}
	o.badRecordTableName = tableName
	o.options.put(IngestOptionBadRecordTableName, tableName)
	return o
}

// GetBadRecordTableLimit returns the most bad records kept.
func (o *IngestOptions) GetBadRecordTableLimit() int64 { return o.badRecordTableLimit }

// SetBadRecordTableLimit sets the most bad records kept.
func (o *IngestOptions) SetBadRecordTableLimit(limit int64) *IngestOptions {
	o.badRecordTableLimit = limit
	o.options.put(IngestOptionBadRecordTableLimit, strconv.FormatInt(limit, 10))
	return o
}

// GetColumnFormats returns the format of each column named.
func (o *IngestOptions) GetColumnFormats() map[string]ColumnFormat { return o.columnFormats }

// SetColumnFormats sets the format of each column named, sent as
// {"column":{"date":"%Y-%m-%d"}}; an empty map is ignored, with a warning.
// The columns are written sorted by name; see toJSON.
func (o *IngestOptions) SetColumnFormats(formats map[string]ColumnFormat) *IngestOptions {
	if len(formats) == 0 {
		warnOption("COLUMN_FORMATS is either null or empty; value not set")
		return o
	}
	value := make(map[string]map[string]string, len(formats))
	for column, format := range formats {
		value[column] = map[string]string{format.Kind: format.Format}
	}
	o.options.put(IngestOptionColumnFormats, toJSON(value))
	o.columnFormats = formats
	return o
}

// GetColumnsToLoad returns the columns to load.
func (o *IngestOptions) GetColumnsToLoad() []string { return o.columnsToLoad }

// SetColumnsToLoad sets the columns to load, sent joined by commas, in the
// order given. The list is positional: its entry i feeds column i of the
// table. So a column given twice is refused, not dropped, which would move
// every entry after it. It fails with a kinetica.KindConfig error, leaving
// the option as it was, if a column is given more than once or is also one
// to skip.
func (o *IngestOptions) SetColumnsToLoad(columns []string) (*IngestOptions, error) {
	if len(distinct(columns)) != len(columns) {
		return o, kinetica.NewError(kinetica.KindConfig, fmt.Sprintf(
			"Columns to load must not contain a name more than once: [%s]", strings.Join(columns, ", ")))
	}
	if o.columnsToSkip != nil && containsAny(columns, o.columnsToSkip) {
		return o, kinetica.NewError(kinetica.KindConfig, " Columns to load and columns to skip are mutually exclusive ..")
	}
	columns = slices.Clone(columns)
	if columns == nil {
		columns = []string{}
	}
	o.options.put(IngestOptionColumnsToLoad, strings.Join(columns, ","))
	o.columnsToLoad = columns
	return o, nil
}

// GetColumnsToSkip returns the columns to skip.
func (o *IngestOptions) GetColumnsToSkip() []string { return o.columnsToSkip }

// SetColumnsToSkip sets the columns to skip, sent joined by commas, each
// once: a column given again is dropped. It fails with a kinetica.KindConfig
// error, leaving the option as it was, if a column is also one to load.
func (o *IngestOptions) SetColumnsToSkip(columns []string) (*IngestOptions, error) {
	columns = distinct(columns)
	if o.columnsToLoad != nil && containsAny(columns, o.columnsToLoad) {
		return o, kinetica.NewError(kinetica.KindConfig, " Columns to load and columns to skip are mutually exclusive ..")
	}
	o.options.put(IngestOptionColumnsToSkip, strings.Join(columns, ","))
	o.columnsToSkip = columns
	return o, nil
}

// GetDefaultColumnFormats returns the default format of each kind of column.
func (o *IngestOptions) GetDefaultColumnFormats() map[string]string { return o.defaultColumnFormats }

// SetDefaultColumnFormats sets the default format of each kind of column,
// sent as a JSON object; an empty map is ignored, with a warning. The kinds
// are written sorted; see toJSON.
func (o *IngestOptions) SetDefaultColumnFormats(formats map[string]string) *IngestOptions {
	if len(formats) == 0 {
		warnOption("DEFAULT_COLUMN_FORMATS cannot be null or empty; value not set")
		return o
	}
	o.options.put(IngestOptionDefaultColumnFormats, toJSON(formats))
	o.defaultColumnFormats = formats
	return o
}

// GetErrorHandlingMode returns how bad records are handled.
func (o *IngestOptions) GetErrorHandlingMode() ErrorHandlingMode { return o.errorHandlingMode }

// SetErrorHandlingMode sets how bad records are handled.
func (o *IngestOptions) SetErrorHandlingMode(mode ErrorHandlingMode) *IngestOptions {
	o.errorHandlingMode = mode
	o.options.put(IngestOptionErrorHandling, string(mode))
	return o
}

// GetFileType returns the type of the files.
func (o *IngestOptions) GetFileType() FileType { return o.fileType }

// SetFileType sets the type of the files.
func (o *IngestOptions) SetFileType(fileType FileType) *IngestOptions {
	o.fileType = fileType
	o.options.put(IngestOptionFileType, string(fileType))
	return o
}

// GetPrimaryKeys returns the primary key columns.
func (o *IngestOptions) GetPrimaryKeys() []string { return o.primaryKeys }

// SetPrimaryKeys sets the primary key columns, sent joined by commas; an
// empty list is ignored, with a warning.
func (o *IngestOptions) SetPrimaryKeys(keys []string) *IngestOptions {
	if len(keys) == 0 {
		warnOption("PRIMARY_KEYS cannot be null or empty; value not set")
		return o
	}
	o.options.put(IngestOptionPrimaryKeys, strings.Join(keys, ","))
	o.primaryKeys = keys
	return o
}

// GetShardKeys returns the shard key columns.
func (o *IngestOptions) GetShardKeys() []string { return o.shardKeys }

// SetShardKeys sets the shard key columns, sent joined by commas; an empty
// list is ignored, with a warning.
func (o *IngestOptions) SetShardKeys(keys []string) *IngestOptions {
	if len(keys) == 0 {
		warnOption("SHARD_KEYS cannot be null or empty; value not set")
		return o
	}
	o.options.put(IngestOptionShardKeys, strings.Join(keys, ","))
	o.shardKeys = keys
	return o
}

// GetTextCommentString returns the comment marker of text files.
func (o *IngestOptions) GetTextCommentString() string { return o.textCommentString }

// SetTextCommentString sets the comment marker of text files.
func (o *IngestOptions) SetTextCommentString(comment string) *IngestOptions {
	o.textCommentString = comment
	o.options.put(IngestOptionTextCommentString, comment)
	return o
}

// GetTextDelimiter returns the field delimiter of text files.
func (o *IngestOptions) GetTextDelimiter() string { return o.textDelimiter }

// SetTextDelimiter sets the field delimiter of text files.
func (o *IngestOptions) SetTextDelimiter(delimiter string) *IngestOptions {
	o.textDelimiter = delimiter
	o.options.put(IngestOptionTextDelimiter, delimiter)
	return o
}

// GetTextEscapeCharacter returns the escape character of text files.
func (o *IngestOptions) GetTextEscapeCharacter() string { return o.textEscapeCharacter }

// SetTextEscapeCharacter sets the escape character of text files.
func (o *IngestOptions) SetTextEscapeCharacter(escape string) *IngestOptions {
	o.textEscapeCharacter = escape
	o.options.put(IngestOptionTextEscapeCharacter, escape)
	return o
}

// IsTextHasHeader returns whether text files have a header row.
func (o *IngestOptions) IsTextHasHeader() bool { return o.textHasHeader }

// SetTextHasHeader sets whether text files have a header row.
func (o *IngestOptions) SetTextHasHeader(hasHeader bool) *IngestOptions {
	o.textHasHeader = hasHeader
	o.options.put(IngestOptionTextHasHeader, strconv.FormatBool(hasHeader))
	return o
}

// GetTextHeaderPropertyDelimiter returns the delimiter of column properties
// in a text file's header.
func (o *IngestOptions) GetTextHeaderPropertyDelimiter() string { return o.textHeaderPropertyDelimiter }

// SetTextHeaderPropertyDelimiter sets the delimiter of column properties in
// a text file's header.
func (o *IngestOptions) SetTextHeaderPropertyDelimiter(delimiter string) *IngestOptions {
	o.textHeaderPropertyDelimiter = delimiter
	o.options.put(IngestOptionTextHeaderPropertyDelimiter, delimiter)
	return o
}

// GetTextNullString returns the text standing for null in text files.
func (o *IngestOptions) GetTextNullString() string { return o.textNullString }

// SetTextNullString sets the text standing for null in text files.
func (o *IngestOptions) SetTextNullString(null string) *IngestOptions {
	o.textNullString = null
	o.options.put(IngestOptionTextNullString, null)
	return o
}

// GetTextQuoteCharacter returns the quote character of text files.
func (o *IngestOptions) GetTextQuoteCharacter() string { return o.textQuoteCharacter }

// SetTextQuoteCharacter sets the quote character of text files.
func (o *IngestOptions) SetTextQuoteCharacter(quote string) *IngestOptions {
	o.textQuoteCharacter = quote
	o.options.put(IngestOptionTextQuoteCharacter, quote)
	return o
}

// IsTruncateTable returns whether the table is truncated first.
func (o *IngestOptions) IsTruncateTable() bool { return o.truncateTable }

// SetTruncateTable sets whether the table is truncated first.
func (o *IngestOptions) SetTruncateTable(truncate bool) *IngestOptions {
	o.truncateTable = truncate
	o.options.put(IngestOptionTruncateTable, strconv.FormatBool(truncate))
	return o
}

// GetTypeInferenceMode returns how column types are inferred.
func (o *IngestOptions) GetTypeInferenceMode() TypeInferenceMode { return o.typeInferenceMode }

// SetTypeInferenceMode sets how column types are inferred.
func (o *IngestOptions) SetTypeInferenceMode(mode TypeInferenceMode) *IngestOptions {
	o.typeInferenceMode = mode
	o.options.put(IngestOptionTypeInferenceMode, string(mode))
	return o
}

// IsInferTextDelimiter returns whether the delimiter of text files is
// inferred.
func (o *IngestOptions) IsInferTextDelimiter() bool { return o.inferTextDelimiter }

// SetInferTextDelimiter sets whether the delimiter of text files is
// inferred.
func (o *IngestOptions) SetInferTextDelimiter(infer bool) *IngestOptions {
	o.inferTextDelimiter = infer
	o.options.put(IngestOptionInferTextDelimiter, strconv.FormatBool(infer))
	return o
}

// IsInferTextHasHeader returns whether a header row is detected in text
// files.
func (o *IngestOptions) IsInferTextHasHeader() bool { return o.inferTextHasHeader }

// SetInferTextHasHeader sets whether a header row is detected in text files.
func (o *IngestOptions) SetInferTextHasHeader(infer bool) *IngestOptions {
	o.inferTextHasHeader = infer
	o.options.put(IngestOptionInferTextHasHeader, strconv.FormatBool(infer))
	return o
}

// GetIngestionMode returns the ingestion mode.
func (o *IngestOptions) GetIngestionMode() IngestionMode { return o.ingestionMode }

// SetIngestionMode sets the ingestion mode.
func (o *IngestOptions) SetIngestionMode(mode IngestionMode) *IngestOptions {
	o.ingestionMode = mode
	o.options.put(IngestOptionIngestionMode, string(mode))
	return o
}

// GetTableInsertMode returns the table insert mode.
func (o *IngestOptions) GetTableInsertMode() TableInsertMode { return o.tableInsertMode }

// SetTableInsertMode sets the table insert mode.
func (o *IngestOptions) SetTableInsertMode(mode TableInsertMode) *IngestOptions {
	o.tableInsertMode = mode
	o.options.put(IngestOptionTableInsertMode, string(mode))
	return o
}

// GetBatchSize returns the number of records inserted at a time.
func (o *IngestOptions) GetBatchSize() int64 { return o.batchSize }

// SetBatchSize sets the number of records inserted at a time.
func (o *IngestOptions) SetBatchSize(size int64) *IngestOptions {
	o.batchSize = size
	o.options.put(IngestOptionBatchSize, strconv.FormatInt(size, 10))
	return o
}

// GetMaxRecordsToLoad returns the most records loaded.
func (o *IngestOptions) GetMaxRecordsToLoad() int64 { return o.maxRecordsToLoad }

// SetMaxRecordsToLoad sets the most records loaded.
func (o *IngestOptions) SetMaxRecordsToLoad(limit int64) *IngestOptions {
	o.maxRecordsToLoad = limit
	o.options.put(IngestOptionMaxRecordsToLoad, strconv.FormatInt(limit, 10))
	return o
}

// GetLoadingMode returns the loading mode.
func (o *IngestOptions) GetLoadingMode() string { return o.loadingMode }

// SetLoadingMode sets the loading mode.
func (o *IngestOptions) SetLoadingMode(mode string) *IngestOptions {
	o.loadingMode = mode
	o.options.put(IngestOptionLoadingMode, mode)
	return o
}

// GetNumTasksPerRank returns the number of tasks per rank.
func (o *IngestOptions) GetNumTasksPerRank() int { return o.numTasksPerRank }

// SetNumTasksPerRank sets the number of tasks per rank.
func (o *IngestOptions) SetNumTasksPerRank(tasks int) *IngestOptions {
	o.numTasksPerRank = tasks
	o.options.put(IngestOptionNumTasksPerRank, strconv.Itoa(tasks))
	return o
}

// GetExpression returns the filter expression.
func (o *IngestOptions) GetExpression() string { return o.expression }

// SetExpression sets the filter expression.
func (o *IngestOptions) SetExpression(expression string) *IngestOptions {
	o.expression = expression
	o.options.put(IngestOptionExpression, expression)
	return o
}

// GetDatasourceName returns the data source name.
func (o *IngestOptions) GetDatasourceName() string { return o.datasourceName }

// SetDatasourceName sets the data source name.
func (o *IngestOptions) SetDatasourceName(name string) *IngestOptions {
	o.datasourceName = name
	o.options.put(IngestOptionDatasourceName, name)
	return o
}

// IsStorePointsAsXY returns whether points are stored as x and y columns.
func (o *IngestOptions) IsStorePointsAsXY() bool { return o.storePointsAsXY }

// SetStorePointsAsXY sets whether points are stored as x and y columns.
func (o *IngestOptions) SetStorePointsAsXY(store bool) *IngestOptions {
	o.storePointsAsXY = store
	o.options.put(IngestOptionStorePointsAsXY, strconv.FormatBool(store))
	return o
}

// IsStorePointsAsXYZ returns whether points are stored as x, y and z
// columns.
func (o *IngestOptions) IsStorePointsAsXYZ() bool { return o.storePointsAsXYZ }

// SetStorePointsAsXYZ sets whether points are stored as x, y and z columns.
func (o *IngestOptions) SetStorePointsAsXYZ(store bool) *IngestOptions {
	o.storePointsAsXYZ = store
	o.options.put(IngestOptionStorePointsAsXYZ, strconv.FormatBool(store))
	return o
}

// Put sets any option, by name, over what the setters set.
func (o *IngestOptions) Put(key, value string) *IngestOptions {
	o.additional.put(key, value)
	return o
}

// PutInt sets any option, by name, to an int value.
func (o *IngestOptions) PutInt(key string, value int) *IngestOptions {
	return o.Put(key, strconv.Itoa(value))
}

// PutInt64 sets any option, by name, to an int64 value.
func (o *IngestOptions) PutInt64(key string, value int64) *IngestOptions {
	return o.Put(key, strconv.FormatInt(value, 10))
}

// PutBool sets any option, by name, to a bool value.
func (o *IngestOptions) PutBool(key string, value bool) *IngestOptions {
	return o.Put(key, strconv.FormatBool(value))
}

// ToMap returns the options to send: those set, with those Put over them.
func (o *IngestOptions) ToMap() map[string]string {
	if o == nil {
		return map[string]string{}
	}
	return mergedOptions(o.options, o.additional)
}

// ============================================================================
// TableCreationOptions - Options for creating tables during ingestion
// ============================================================================

// TableCreationOptions are the options for the table an ingest creates, the
// create_table_options of /insert/records/fromfiles.
//
// Nothing is sent unless set. Each setter sets its option as well as its
// value; an option without a setter can be given with Put, which wins over
// the setters.
type TableCreationOptions struct {
	typeID               string
	noErrorIfExists      bool
	replicated           bool
	foreignKeys          []string
	foreignShardKey      string
	partitionType        PartitionType
	partitionKeys        []string
	partitionDefinitions []string
	automaticPartition   bool
	ttl                  int64
	resultTable          bool

	chunkSize          int64
	chunkBytes         int64
	strategyDefinition string

	options    optionSet
	additional optionSet
}

// NewDefaultTableCreationOptions creates TableCreationOptions with nothing
// set. The server's defaults then apply.
func NewDefaultTableCreationOptions() *TableCreationOptions {
	return &TableCreationOptions{}
}

// GetTypeID returns the ID of the type of the table.
func (o *TableCreationOptions) GetTypeID() string { return o.typeID }

// SetTypeID sets the ID of the type of the table.
func (o *TableCreationOptions) SetTypeID(typeID string) *TableCreationOptions {
	o.typeID = typeID
	o.options.put(TableCreationOptionTypeID, typeID)
	return o
}

// IsNoErrorIfExists returns whether an existing table is not an error.
func (o *TableCreationOptions) IsNoErrorIfExists() bool { return o.noErrorIfExists }

// SetNoErrorIfExists sets whether an existing table is not an error.
func (o *TableCreationOptions) SetNoErrorIfExists(noError bool) *TableCreationOptions {
	o.noErrorIfExists = noError
	o.options.put(TableCreationOptionNoErrorIfExists, strconv.FormatBool(noError))
	return o
}

// IsReplicated returns whether the table is replicated.
func (o *TableCreationOptions) IsReplicated() bool { return o.replicated }

// SetReplicated sets whether the table is replicated.
func (o *TableCreationOptions) SetReplicated(replicated bool) *TableCreationOptions {
	o.replicated = replicated
	o.options.put(TableCreationOptionIsReplicated, strconv.FormatBool(replicated))
	return o
}

// GetForeignKeys returns the foreign keys.
func (o *TableCreationOptions) GetForeignKeys() []string { return o.foreignKeys }

// SetForeignKeys sets the foreign keys, sent joined by semicolons, as a
// foreign key's own column lists hold commas; an empty list is ignored, with
// a warning.
func (o *TableCreationOptions) SetForeignKeys(keys []string) *TableCreationOptions {
	if len(keys) == 0 {
		warnOption("FOREIGN_KEYS cannot be null or empty; value not set")
		return o
	}
	o.options.put(TableCreationOptionForeignKeys, strings.Join(keys, ";"))
	o.foreignKeys = keys
	return o
}

// GetForeignShardKey returns the foreign shard key.
func (o *TableCreationOptions) GetForeignShardKey() string { return o.foreignShardKey }

// SetForeignShardKey sets the foreign shard key; an empty one is ignored,
// with a warning.
func (o *TableCreationOptions) SetForeignShardKey(key string) *TableCreationOptions {
	if key == "" {
		warnOption("FOREIGN_SHARD_KEY cannot be null or empty; value not set")
		return o
	}
	o.foreignShardKey = key
	o.options.put(TableCreationOptionForeignShardKey, key)
	return o
}

// GetPartitionType returns how the table is partitioned.
func (o *TableCreationOptions) GetPartitionType() PartitionType { return o.partitionType }

// SetPartitionType sets how the table is partitioned. The type's name is
// sent in uppercase (RANGE, INTERVAL, ...), as the server documents it.
func (o *TableCreationOptions) SetPartitionType(partitionType PartitionType) *TableCreationOptions {
	o.partitionType = partitionType
	o.options.put(TableCreationOptionPartitionType, strings.ToUpper(string(partitionType)))
	return o
}

// GetPartitionKeys returns the partition keys.
func (o *TableCreationOptions) GetPartitionKeys() []string { return o.partitionKeys }

// SetPartitionKeys sets the partition keys, sent joined by commas; an empty
// list is ignored, with a warning.
func (o *TableCreationOptions) SetPartitionKeys(keys []string) *TableCreationOptions {
	if len(keys) == 0 {
		warnOption("PARTITION_KEYS list cannot be null or empty; value not set")
		return o
	}
	o.options.put(TableCreationOptionPartitionKeys, strings.Join(keys, ","))
	o.partitionKeys = keys
	return o
}

// GetPartitionDefinitions returns the partition definitions.
func (o *TableCreationOptions) GetPartitionDefinitions() []string { return o.partitionDefinitions }

// SetPartitionDefinitions sets the partition definitions, sent joined by
// commas; an empty list is ignored, with a warning.
func (o *TableCreationOptions) SetPartitionDefinitions(definitions []string) *TableCreationOptions {
	if len(definitions) == 0 {
		warnOption("PARTITION_DEFINITIONS list cannot be null or empty; value not set")
		return o
	}
	o.options.put(TableCreationOptionPartitionDefinitions, strings.Join(definitions, ","))
	o.partitionDefinitions = definitions
	return o
}

// IsAutomaticPartition returns whether partitions are created as needed.
func (o *TableCreationOptions) IsAutomaticPartition() bool { return o.automaticPartition }

// SetAutomaticPartition sets whether partitions are created as needed.
func (o *TableCreationOptions) SetAutomaticPartition(automatic bool) *TableCreationOptions {
	o.automaticPartition = automatic
	o.options.put(TableCreationOptionIsAutomaticPartition, strconv.FormatBool(automatic))
	return o
}

// GetTTL returns the table's time-to-live, in minutes.
func (o *TableCreationOptions) GetTTL() int64 { return o.ttl }

// SetTTL sets the table's time-to-live, in minutes.
func (o *TableCreationOptions) SetTTL(ttl int64) *TableCreationOptions {
	o.ttl = ttl
	o.options.put(TableCreationOptionTTL, strconv.FormatInt(ttl, 10))
	return o
}

// IsResultTable returns whether the table is a result table.
func (o *TableCreationOptions) IsResultTable() bool { return o.resultTable }

// SetResultTable sets whether the table is a result table.
func (o *TableCreationOptions) SetResultTable(resultTable bool) *TableCreationOptions {
	o.resultTable = resultTable
	o.options.put(TableCreationOptionIsResultTable, strconv.FormatBool(resultTable))
	return o
}

// GetChunkSize returns the table's chunk size.
func (o *TableCreationOptions) GetChunkSize() int64 { return o.chunkSize }

// SetChunkSize sets the table's chunk size.
func (o *TableCreationOptions) SetChunkSize(size int64) *TableCreationOptions {
	o.chunkSize = size
	o.options.put(TableCreationOptionChunkSize, strconv.FormatInt(size, 10))
	return o
}

// GetChunkBytes returns the table's chunk size in bytes.
func (o *TableCreationOptions) GetChunkBytes() int64 { return o.chunkBytes }

// SetChunkBytes sets the table's chunk size in bytes.
func (o *TableCreationOptions) SetChunkBytes(size int64) *TableCreationOptions {
	o.chunkBytes = size
	o.options.put(TableCreationOptionChunkBytes, strconv.FormatInt(size, 10))
	return o
}

// GetStrategyDefinition returns the table's tier strategy.
func (o *TableCreationOptions) GetStrategyDefinition() string { return o.strategyDefinition }

// SetStrategyDefinition sets the table's tier strategy.
func (o *TableCreationOptions) SetStrategyDefinition(strategy string) *TableCreationOptions {
	o.strategyDefinition = strategy
	o.options.put(TableCreationOptionStrategyDefinition, strategy)
	return o
}

// Put sets any option, by name, over what the setters set.
func (o *TableCreationOptions) Put(key, value string) *TableCreationOptions {
	o.additional.put(key, value)
	return o
}

// PutInt sets any option, by name, to an int value.
func (o *TableCreationOptions) PutInt(key string, value int) *TableCreationOptions {
	return o.Put(key, strconv.Itoa(value))
}

// PutInt64 sets any option, by name, to an int64 value.
func (o *TableCreationOptions) PutInt64(key string, value int64) *TableCreationOptions {
	return o.Put(key, strconv.FormatInt(value, 10))
}

// PutBool sets any option, by name, to a bool value.
func (o *TableCreationOptions) PutBool(key string, value bool) *TableCreationOptions {
	return o.Put(key, strconv.FormatBool(value))
}

// ToMap returns the options to send: those set, with those Put over them.
func (o *TableCreationOptions) ToMap() map[string]string {
	if o == nil {
		return map[string]string{}
	}
	return mergedOptions(o.options, o.additional)
}

// ============================================================================
// IngestResult - Result of an ingestion operation
// ============================================================================

// IngestResult is what an ingest did.
type IngestResult struct {
	// Successful is whether the ingest succeeded.
	Successful bool
	// Err is why it failed, if it did.
	Err error
	// ErrorMessage is Err's message, without its kind.
	ErrorMessage string
	// TableName is the name of the table data was ingested into.
	TableName string
	// TypeID is the ID of the table's type.
	TypeID string
	// TypeDefinition is the type definition.
	TypeDefinition string
	// TypeLabel is the label of the type.
	TypeLabel string
	// CountInserted is the number of records inserted.
	CountInserted int64
	// CountSkipped is the number of records skipped.
	CountSkipped int64
	// CountUpdated is the number of records updated.
	CountUpdated int64
	// Files is the list of files the server ingested.
	Files []string
	// Info contains additional information.
	Info map[string]string
}

// newIngestResult builds an IngestResult from the server's response, or
// from the error that prevented one.
func newIngestResult(response *kinetica.InsertRecordsFromFilesResponse, err error) *IngestResult {
	result := &IngestResult{Successful: err == nil}
	if err != nil {
		result.Err = err
		result.ErrorMessage = kinetica.ErrorMessage(err)
	}
	if response != nil {
		result.Files = response.Files
		result.TableName = response.TableName
		result.TypeID = response.TypeId
		result.TypeDefinition = response.TypeDefinition
		result.TypeLabel = response.TypeLabel
		result.CountInserted = response.CountInserted
		result.CountSkipped = response.CountSkipped
		result.CountUpdated = response.CountUpdated
		result.Info = response.Info
	}
	return result
}

// ingestJob uploads files and inserts their records into a table.
type ingestJob struct {
	db                   *kinetica.Kinetica
	log                  *zap.Logger
	tableName            string
	fileNames            []string
	ingestOptions        *IngestOptions
	tableCreationOptions *TableCreationOptions
}

// ingestFromFiles uploads the files to a directory of their own under the
// user's KiFS home directory, ~/<uuid>, inserts their records from there,
// and deletes every file staged there.
//
// The directory is not created first: the server creates it on upload. The
// files are uploaded with the default upload and file handler options, and
// each is inserted from the path it was uploaded to (see ingestPaths).
//
// The names are resolved as an upload's are, and refused as an upload's
// are, before anything is staged: nothing is then uploaded, inserted or
// deleted.
func (i *ingestJob) ingestFromFiles(ctx context.Context) *IngestResult {
	stagingDir := RemoteUserHomeDirPrefix + KifsPathSeparator + uuid.NewString()
	uploader := newUploadJob(i.db, *NewDefaultFileHandlerOptions(), stagingDir, NewDefaultUploadOptions(), nil)

	locals, remotes, err := uploader.resolve(i.fileNames)
	if err != nil {
		i.log.Error(kinetica.ErrorMessage(err))
		return newIngestResult(nil, err)
	}

	response, err := func() (*kinetica.InsertRecordsFromFilesResponse, error) {
		if _, err := uploader.uploadResolved(ctx, locals, remotes); err != nil {
			return nil, err
		}
		return i.db.InsertRecordsFromFiles(ctx, &kinetica.InsertRecordsFromFilesRequest{
			TableName:          i.tableName,
			Filepaths:          ingestPaths(remotes),
			ModifyColumns:      map[string]map[string]string{},
			CreateTableOptions: i.tableCreationOptions.ToMap(),
			Options:            i.ingestOptions.ToMap(),
		})
	}()

	if err != nil {
		i.log.Error(kinetica.ErrorMessage(err))
	}
	i.deleteStagingDir(ctx, stagingDir)
	if err != nil {
		return newIngestResult(nil, err)
	}
	return newIngestResult(response, nil)
}

// ingestPaths returns the kifs:// paths an ingest inserts its staged files
// from: the KiFS path each was uploaded to, in the order resolved. A file
// given by name is kifs://<staging>/<its name>; one found by a glob
// pattern, or in a directory given by name, kifs://<staging>/<path below
// the directory searched>, so a file found by a recursive search keeps its
// subdirectory. The resolution gives each path once.
func ingestPaths(remotes []string) []string {
	paths := make([]string, 0, len(remotes))
	for _, remote := range remotes {
		paths = append(paths, KifsPathPrefix+remote)
	}
	return paths
}

// deleteStagingDir deletes every file uploaded to the staging directory,
// with a /delete/files request for <staging>/*, logging a failure. The
// deletion is attempted even when ctx has been cancelled.
//
// KiFS has no directory ~/<uuid> to delete: the files are stored in the
// user's home directory, with <uuid>/... as part of their names, and
// /delete/directory refuses the name ("'~/<uuid>' is not a valid directory
// name"). So the files are deleted by wildcard, which takes those in
// subdirectories too, and nothing is left.
func (i *ingestJob) deleteStagingDir(ctx context.Context, stagingDir string) {
	_, err := i.db.DeleteFiles(detachedIfDone(ctx), &kinetica.DeleteFilesRequest{
		FileNames: []string{stagingDir + KifsPathSeparator + "*"},
		Options:   map[string]string{"no_error_if_not_exists": "true"},
	})
	if err != nil {
		i.log.Error(kinetica.ErrorMessage(err))
	}
}
