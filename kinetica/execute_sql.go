package kinetica

// Hand-written helpers for /execute/sql, released before the generated
// layer, built on the generated ExecuteSql. The records are read as the
// generated ExecuteSqlTyped reads them.

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/mitchellh/mapstructure"
)

// sqlChunkSize is how many records ExecuteSQLStructs reads at a time.
const sqlChunkSize = 10000

// errBinaryOnly is the error for a request whose encoding is not binary,
// returned before the request is sent.
func errBinaryOnly() error {
	return NewError(KindAPI, "This method only supports binary encoding.")
}

// legacyValue returns a value as hamba/avro's generic decoding gives it,
// which the map helpers have always returned: an Avro int as a Go int.
func legacyValue(v Value) any {
	if v.kind == ValueInt {
		return int(v.i)
	}
	return v.Interface()
}

// legacyRecordMap returns a record's values by column name, as legacyValue
// gives them.
func legacyRecordMap(r *GenericRecord) map[string]interface{} {
	m := make(map[string]interface{}, len(r.values))
	for i, column := range r.recordType.columns {
		m[column.name] = legacyValue(r.values[i])
	}
	return m
}

// ExecuteSqlMapResult is an /execute/sql response with its records decoded
// into maps, one per row, keyed by column name.
type ExecuteSqlMapResult struct {
	*ExecuteSqlResponse
	ResultsMap *[]map[string]interface{}
}

// ExecuteSqlMapReq sends req to /execute/sql and decodes the records of the
// response into maps, one per row, keyed by column name, with the values of
// the Go types hamba/avro decodes them to: int, int64, float32, float64,
// string, []byte or nil.
//
// A column is named as NewTypeFromDynamicSchema names a dynamic response's:
// by its header, with _2, _3, ... added where a header repeats. The request's
// encoding must be binary; anything else fails before it is sent.
func (kinetica *Kinetica) ExecuteSqlMapReq(ctx context.Context, req *ExecuteSqlRequest) (_ *ExecuteSqlMapResult, err error) {
	ctx, span := kinetica.tracer.Start(ctx, "kinetica.ExecuteSqlMapReq()")
	defer endSpan(span, &err)
	if req.Encoding != "binary" {
		return nil, errBinaryOnly()
	}
	rawResp, err := kinetica.ExecuteSql(ctx, req)
	if err != nil {
		return nil, err
	}
	_, records, err := decodeDynamicResponse(rawResp.ResponseSchemaStr, rawResp.BinaryEncodedResponse)
	if err != nil {
		return nil, err
	}
	resultList := make([]map[string]interface{}, len(records))
	for i, record := range records {
		resultList[i] = legacyRecordMap(record)
	}
	return &ExecuteSqlMapResult{rawResp, &resultList}, nil
}

// ExecuteSqlStructResult is an /execute/sql response with its records decoded
// into the values newInstance makes.
type ExecuteSqlStructResult struct {
	*ExecuteSqlResponse
	ResultsStruct *[]interface{}
}

// ExecuteSqlStructReq sends req to /execute/sql and decodes the records of
// the response, as ExecuteSqlMapReq does, into values made by newInstance,
// with mapstructure.
func (kinetica *Kinetica) ExecuteSqlStructReq(ctx context.Context, req *ExecuteSqlRequest, newInstance func() interface{}) (_ *ExecuteSqlStructResult, err error) {
	ctx, span := kinetica.tracer.Start(ctx, "kinetica.ExecuteSqlStructReq()")
	defer endSpan(span, &err)
	result, err := kinetica.ExecuteSqlMapReq(ctx, req)
	if err != nil {
		return nil, err
	}
	resultList := make([]interface{}, len(*result.ResultsMap))
	for i, valueMap := range *result.ResultsMap {
		resultList[i] = newInstance()
		if err := mapstructure.Decode(valueMap, &resultList[i]); err != nil {
			return nil, err
		}
	}
	return &ExecuteSqlStructResult{result.ExecuteSqlResponse, &resultList}, nil
}

// releasedExecuteSqlOptions returns the options the SQL helpers send when
// given none: the server's defaults, except that distributed joins and
// distributed operations are on and a paging table expires after 5 minutes,
// as these helpers have always sent them. A query needing a distributed join
// then succeeds, and a paging table a helper leaves behind does not outlive
// it by long.
func releasedExecuteSqlOptions() *ExecuteSqlOptions {
	options := NewDefaultExecuteSqlOptions()
	options.DistributedJoins = true
	options.DistributedOperations = true
	options.PagingTableTtl = 5
	return options
}

// executeSqlRequest builds the request the helpers send, in the encoding
// options name; nil options are releasedExecuteSqlOptions.
func executeSqlRequest(statement string, offset, limit int64, options *ExecuteSqlOptions) *ExecuteSqlRequest {
	if options == nil {
		options = releasedExecuteSqlOptions()
	}
	return &ExecuteSqlRequest{Statement: statement, Offset: offset, Limit: limit, Encoding: options.Encoding,
		Options: options.ToMap()}
}

// ExecuteSqlRawWithOpts runs statement with options (releasedExecuteSqlOptions
// when nil), passing data (if not nil) as its single parameter record, and
// returns the raw response.
func (kinetica *Kinetica) ExecuteSqlRawWithOpts(ctx context.Context, statement string, offset int64, limit int64, requestSchemaStr string, data []byte, options *ExecuteSqlOptions) (*ExecuteSqlResponse, error) {
	req := executeSqlRequest(statement, offset, limit, options)
	req.RequestSchemaStr = requestSchemaStr
	if data != nil {
		req.Data = [][]byte{data}
	}
	return kinetica.ExecuteSql(ctx, req)
}

// ExecuteSqlRaw runs statement with releasedExecuteSqlOptions and returns the
// raw response.
func (kinetica *Kinetica) ExecuteSqlRaw(ctx context.Context, statement string, offset int64, limit int64, requestSchemaStr string, data []byte) (*ExecuteSqlResponse, error) {
	return kinetica.ExecuteSqlRawWithOpts(ctx, statement, offset, limit, requestSchemaStr, data, releasedExecuteSqlOptions())
}

// ExecuteSqlMapWithOpts runs statement with options (releasedExecuteSqlOptions
// when nil) and decodes its records into maps, as ExecuteSqlMapReq does.
func (kinetica *Kinetica) ExecuteSqlMapWithOpts(ctx context.Context, statement string, offset int64, limit int64, options *ExecuteSqlOptions) (*ExecuteSqlMapResult, error) {
	return kinetica.ExecuteSqlMapReq(ctx, executeSqlRequest(statement, offset, limit, options))
}

// ExecuteSqlMap runs sql with releasedExecuteSqlOptions and decodes its
// records into maps, as ExecuteSqlMapReq does.
func (kinetica *Kinetica) ExecuteSqlMap(ctx context.Context, sql string, offset int64, limit int64) (*ExecuteSqlMapResult, error) {
	return kinetica.ExecuteSqlMapWithOpts(ctx, sql, offset, limit, releasedExecuteSqlOptions())
}

// ExecuteSQLStructWithOpts runs statement with options and decodes all of
// its records from offset on into values of type T, as ExecuteSQLStructs
// does.
//
// Deprecated: it takes the connection by value, as released; a copy shares
// the connection's state, so this is safe, but use ExecuteSQLStructs, which
// takes a *Kinetica.
func ExecuteSQLStructWithOpts[T any](ctx context.Context, kinetica Kinetica, statement string, offset int64, limit int64, options *ExecuteSqlOptions) ([]T, error) {
	return ExecuteSQLStructs[T](ctx, &kinetica, statement, offset, limit, options)
}

// ExecuteSQLStructs runs statement with options (releasedExecuteSqlOptions
// when nil) and decodes all of its records from offset on, whatever limit
// says, into values of type T, with mapstructure from the maps
// ExecuteSqlMapReq makes.
//
// It first counts the records, running the statement with a limit of 0,
// then reads them sqlChunkSize at a time: from the paging table the server
// names, if it names one, and otherwise by running the statement again for
// each chunk, as the /execute/sql documentation describes paging. A paging
// table, and the other result tables the server lists with it, are dropped
// once the records are read, or once reading them fails.
func ExecuteSQLStructs[T any](ctx context.Context, kinetica *Kinetica, statement string, offset int64, limit int64, options *ExecuteSqlOptions) ([]T, error) {
	counted, err := kinetica.ExecuteSqlMapReq(ctx, executeSqlRequest(statement, offset, 0, options))
	if err != nil {
		return nil, err
	}
	pagingTable := counted.PagingTable
	numRecords := counted.TotalNumberOfRecords
	resultList := []T{}

	if pagingTable != "" {
		defer clearPagingTables(ctx, kinetica, counted.ExecuteSqlResponse)
		for start := offset; start < numRecords; start += sqlChunkSize {
			getReq := &GetRecordsRequest{TableName: pagingTable, Offset: start, Limit: min(sqlChunkSize, numRecords-start),
				Encoding: "binary", Options: map[string]string{}}
			_, chunk, err := GetRecordsStructGeneric[T](ctx, kinetica, getReq)
			if err != nil {
				return nil, err
			}
			resultList = append(resultList, chunk...)
		}
		return resultList, nil
	}

	for start := offset; start < numRecords; start += sqlChunkSize {
		page, err := kinetica.ExecuteSqlMapReq(ctx, executeSqlRequest(statement, start, min(sqlChunkSize, numRecords-start), options))
		if err != nil {
			return nil, err
		}
		for _, valueMap := range *page.ResultsMap {
			var item T
			if err := mapstructure.Decode(valueMap, &item); err != nil {
				return nil, err
			}
			resultList = append(resultList, item)
		}
		if len(*page.ResultsMap) == 0 {
			break
		}
	}
	return resultList, nil
}

// ExecuteSqlStructWithOpts runs statement with options
// (releasedExecuteSqlOptions when nil) and decodes its records into values made by newInstance, as
// ExecuteSqlStructReq does.
func (kinetica *Kinetica) ExecuteSqlStructWithOpts(ctx context.Context, statement string, offset int64, limit int64, options *ExecuteSqlOptions, newInstance func() interface{}) (*ExecuteSqlStructResult, error) {
	return kinetica.ExecuteSqlStructReq(ctx, executeSqlRequest(statement, offset, limit, options), newInstance)
}

// ExecuteSqlStruct runs statement with releasedExecuteSqlOptions and decodes
// its records into values made by newInstance.
func (kinetica *Kinetica) ExecuteSqlStruct(ctx context.Context, statement string, offset int64, limit int64, newInstance func() interface{}) (*ExecuteSqlStructResult, error) {
	return kinetica.ExecuteSqlStructWithOpts(ctx, statement, offset, limit, releasedExecuteSqlOptions(), newInstance)
}

// firstStringColumn returns the named string value of the first record of
// a result, failing with message when there is none.
func firstStringColumn(result *ExecuteSqlMapResult, column, message string) (string, error) {
	if len(*result.ResultsMap) == 0 {
		return "", NewError(KindAPI, message)
	}
	value, ok := (*result.ResultsMap)[0][column].(string)
	if !ok {
		return "", NewError(KindAPI, fmt.Sprintf("%s: the result has no %s column", message, column))
	}
	return value, nil
}

// ShowTableDDL returns the DDL of table, from SHOW.
func (kinetica *Kinetica) ShowTableDDL(ctx context.Context, table string) (*string, error) {
	result, err := kinetica.ExecuteSqlMap(ctx, "SHOW "+table, 0, 10)
	if err != nil {
		return nil, err
	}
	ddl, err := firstStringColumn(result, "DDL", "No DDL returned by query. Result set size is 0")
	if err != nil {
		return nil, err
	}
	return &ddl, nil
}

// ShowStoredProcedureDDL returns the definition of the SQL procedure proc,
// from SHOW PROCEDURE.
func (kinetica *Kinetica) ShowStoredProcedureDDL(ctx context.Context, proc string) (*string, error) {
	result, err := kinetica.ExecuteSqlMap(ctx, "SHOW PROCEDURE "+proc, 0, 10)
	if err != nil {
		return nil, err
	}
	ddl, err := firstStringColumn(result, "PROCEDURE_DEFINITION", "No DDL returned by query. Result set size is 0")
	if err != nil {
		return nil, err
	}
	ddl = strings.TrimSpace(ddl)
	return &ddl, nil
}

// ShowExplainVerboseSqlPlan is one plan of an EXPLAIN VERBOSE result.
type ShowExplainVerboseSqlPlan struct {
	Id                 int     `json:"ID,string"`
	AdditionalInfo     string  `json:"ADDITIONAL_INFO"`
	Columns            string  `json:"COLUMNS"`
	Options            string  `json:"OPTIONS"`
	RunTime            float64 `json:"RUN_TIME,string"`
	TableDefinitions   string  `json:"TABLE_DEFINITIONS"`
	Dependencies       string  `json:"DEPENDENCIES"`
	Endpoint           string  `json:"ENDPOINT"`
	JsonRequest        string  `json:"JSON_REQUEST"`
	LastUseTables      string  `json:"LAST_USE_TABLES"`
	Expressions        string  `json:"EXPRESSIONS"`
	ResultDistribution string  `json:"RESULT_DISTRIBUTION"`
	ResultRows         int64   `json:"RESULT_ROWS,string"`
	Parent             *ShowExplainVerboseSqlResult
}

// ShowExplainVerboseSqlResult is the result of EXPLAIN VERBOSE.
type ShowExplainVerboseSqlResult struct {
	Plans *[]ShowExplainVerboseSqlPlan `json:"PLAN"`
}

// ShowExplainVerboseSqlStatement returns the plans of statement, from
// EXPLAIN VERBOSE.
func (kinetica *Kinetica) ShowExplainVerboseSqlStatement(ctx context.Context, statement string) (*ShowExplainVerboseSqlResult, error) {
	return kinetica.parseExplainVerboseSqlStatement(ctx, "EXPLAIN VERBOSE FORMAT JSON "+statement)
}

// ShowExplainVerboseAnalyzeSqlStatement returns the plans of statement, run,
// from EXPLAIN VERBOSE ANALYZE.
func (kinetica *Kinetica) ShowExplainVerboseAnalyzeSqlStatement(ctx context.Context, statement string) (*ShowExplainVerboseSqlResult, error) {
	return kinetica.parseExplainVerboseSqlStatement(ctx, "EXPLAIN VERBOSE ANALYZE FORMAT JSON "+statement)
}

// ShowExplainVerboseAnalyseSqlStatement returns the plans of statement, run,
// from EXPLAIN VERBOSE ANALYZE.
//
// Deprecated: use ShowExplainVerboseAnalyzeSqlStatement, the same method under
// its US spelling.
func (kinetica *Kinetica) ShowExplainVerboseAnalyseSqlStatement(ctx context.Context, statement string) (*ShowExplainVerboseSqlResult, error) {
	return kinetica.ShowExplainVerboseAnalyzeSqlStatement(ctx, statement)
}

func (kinetica *Kinetica) parseExplainVerboseSqlStatement(ctx context.Context, explainStatement string) (*ShowExplainVerboseSqlResult, error) {
	result, err := kinetica.ExecuteSqlMap(ctx, explainStatement, 0, 10)
	if err != nil {
		return nil, err
	}
	explain, err := firstStringColumn(result, "EXPLAIN", "No explain returned by query. Result set size is 0")
	if err != nil {
		return nil, err
	}
	resultStruct := ShowExplainVerboseSqlResult{}
	if err := json.Unmarshal([]byte(strings.TrimSpace(explain)), &resultStruct); err != nil {
		return nil, err
	}
	if resultStruct.Plans == nil {
		return nil, NewError(KindAPI, "No explain returned by query: the result has no PLAN")
	}
	for i := range *resultStruct.Plans {
		(*resultStruct.Plans)[i].Parent = &resultStruct
	}
	return &resultStruct, nil
}

// JsonRequestMap decodes the plan's JSON request.
func (plan *ShowExplainVerboseSqlPlan) JsonRequestMap() (*map[string]interface{}, error) {
	resultMap := make(map[string]interface{})
	if plan.JsonRequest == "" {
		return &resultMap, nil
	}
	err := json.Unmarshal([]byte(plan.JsonRequest), &resultMap)
	return &resultMap, err
}

// FindDependentPlans returns the plans of the same result the plan depends
// on.
func (plan *ShowExplainVerboseSqlPlan) FindDependentPlans() (*[]ShowExplainVerboseSqlPlan, error) {
	result := []ShowExplainVerboseSqlPlan{}
	if plan.Dependencies == "" {
		return &result, nil
	}
	split := strings.Split(plan.Dependencies, ",")
	for _, dependencyStr := range split {
		dependency, err := strconv.Atoi(dependencyStr)
		if err != nil {
			return nil, err
		}
		for _, p := range *plan.Parent.Plans {
			if dependency == p.Id {
				result = append(result, p)
			}
		}
	}
	return &result, nil
}
