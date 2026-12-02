package kinetica

// Inserting and reading records as JSON.
//
// These go to /insert/records/json and /get/records/json, with their
// parameters in the URL's query, the records to insert as the request body,
// and the answer as JSON. They fail over on an exit, a connection failure or
// a submit failure.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"go.uber.org/zap"
)

// JSONOptions are how records are sent as JSON.
//
// CompressionOn changes nothing: JSON requests are not compressed.
// ValidateJSON has a JSON BulkInserter check each record it is given;
// InsertRecordsFromJSON leaves the checking to the server.
type JSONOptions struct {
	validateJSON  bool
	compressionOn bool
}

// NewJSONOptions returns JSON options that validate records or not and ask
// for compression or not.
func NewJSONOptions(validateJSON, compressionOn bool) JSONOptions {
	return JSONOptions{validateJSON: validateJSON, compressionOn: compressionOn}
}

// DefaultJSONOptions returns the default JSON options, no validation and
// compression on.
func DefaultJSONOptions() JSONOptions {
	return JSONOptions{compressionOn: true}
}

// IsValidateJSON reports whether records are checked.
func (o JSONOptions) IsValidateJSON() bool { return o.validateJSON }

// IsCompressionOn reports whether compression is asked for.
func (o JSONOptions) IsCompressionOn() bool { return o.compressionOn }

// String describes the options, naming the Go type and its fields:
// JSONOptions{validateJSON=false, compressionOn=true}.
func (o JSONOptions) String() string {
	return fmt.Sprintf("JSONOptions{validateJSON=%t, compressionOn=%t}", o.validateJSON, o.compressionOn)
}

// InsertRecordsJSONRequest is a request to insert JSON records.
type InsertRecordsJSONRequest struct {
	// TableName is the table to insert into.
	TableName string
	// DataText are the records, as JSON text.
	DataText string
	// CreateTableOptions are the options of the table to create, if it does
	// not exist.
	CreateTableOptions map[string]string
	// Options are the insertion options.
	Options map[string]string
}

// GetRecordsJSONResponse are the records /get/records/json returned.
type GetRecordsJSONResponse struct {
	totalRecords   int32
	hasMoreRecords bool
	jsonRecords    string
}

// TotalRecords returns the total number of records.
func (r *GetRecordsJSONResponse) TotalRecords() int32 { return r.totalRecords }

// HasMoreRecords reports whether there are more records.
func (r *GetRecordsJSONResponse) HasMoreRecords() bool { return r.hasMoreRecords }

// JSONRecords returns the records, as a JSON array written as Jackson
// writes it.
func (r *GetRecordsJSONResponse) JSONRecords() string { return r.jsonRecords }

// String describes the response, naming the Go type:
// GetRecordsJSONResponse [totalRecords=3, hasMoreRecords=true,
// jsonRecords=[{"a":1}]], the records null when there are none.
func (r *GetRecordsJSONResponse) String() string {
	records := r.jsonRecords
	if records == "" {
		records = "null"
	}
	return fmt.Sprintf("GetRecordsJSONResponse [totalRecords=%d, hasMoreRecords=%t, jsonRecords=%s]",
		r.totalRecords, r.hasMoreRecords, records)
}

// InsertRecordsFromJSON inserts JSON records into table.
func (kinetica *Kinetica) InsertRecordsFromJSON(ctx context.Context, jsonRecords, table string) (map[string]any, error) {
	return kinetica.InsertRecordsFromJSONWithOptions(ctx, jsonRecords, table, nil, nil, nil)
}

// InsertRecordsFromJSONRequest inserts the records of request. A nil
// request fails with "Request object is null".
func (kinetica *Kinetica) InsertRecordsFromJSONRequest(ctx context.Context, request *InsertRecordsJSONRequest, options *JSONOptions) (map[string]any, error) {
	if request == nil {
		return nil, NewError(KindAPI, "Request object is null")
	}
	return kinetica.InsertRecordsFromJSONWithOptions(ctx, request.DataText, request.TableName, options,
		request.CreateTableOptions, request.Options)
}

// InsertRecordsFromJSONWithOptions inserts JSON records into table, creating
// it with createTableOptions if need be. The table name is sent as the
// insertion option table_name, which a table_name among createTableOptions
// overrides.
//
// It returns the server's whole answer, numbers as json.Number, without
// checking its status: a failure the server reports in it is for the caller
// to read.
func (kinetica *Kinetica) InsertRecordsFromJSONWithOptions(ctx context.Context, jsonRecords, table string, options *JSONOptions,
	createTableOptions, insertRecordsOptions map[string]string) (map[string]any, error) {
	// The options change nothing that is sent
	_ = options
	if jsonRecords == "" {
		return nil, NewError(KindAPI, "No records to insert")
	}
	if table == "" {
		return nil, NewError(KindAPI, "Table name not given, cannot insert")
	}

	// A key in both keeps the table creation option's value
	combined := make(map[string]string, len(createTableOptions)+len(insertRecordsOptions)+1)
	for key, value := range insertRecordsOptions {
		combined[key] = value
	}
	combined["table_name"] = table
	for key, value := range createTableOptions {
		combined[key] = value
	}
	params := make([]queryParam, 0, len(combined))
	for key, value := range combined {
		params = append(params, queryParam{key, value})
	}
	// They are sent sorted by key
	sort.Slice(params, func(i, j int) bool { return params[i].key < params[j].key })

	answer, sentTo, err := kinetica.submitJSONRequest(ctx, endpointURL("/insert/records/json", params), &jsonRecords)
	if err != nil {
		return nil, err
	}
	return decodeJSONObject(answer, sentTo)
}

// insertRecordsFromJSONAt inserts JSON records through insertURL, a rank's
// /insert/records, to /insert/records/json beside it. The table name given
// replaces one among the options. It does not fail over.
func (kinetica *Kinetica) insertRecordsFromJSONAt(ctx context.Context, insertURL, jsonRecords, table string, options []queryParam) (map[string]any, error) {
	if jsonRecords == "" {
		return nil, NewError(KindAPI, "No records to insert")
	}
	if table == "" {
		return nil, NewError(KindAPI, "Table name not given, cannot insert")
	}
	params := append([]queryParam(nil), options...)
	replaced := false
	for i := range params {
		if params[i].key == "table_name" {
			params[i].value, replaced = table, true
		}
	}
	if !replaced {
		params = append(params, queryParam{"table_name", table})
	}
	fullURL := strings.TrimRight(insertURL, "/") + endpointURL("/json", params)
	answer, err := kinetica.submitJSONRequestRaw(ctx, fullURL, &jsonRecords)
	if err != nil {
		return nil, err
	}
	return decodeJSONObject(answer, fullURL)
}

// decodeJSONObject decodes the answer of the request sent to fullURL as a
// JSON object. One that is not is a KindHTTP error carrying that URL.
func decodeJSONObject(text, fullURL string) (map[string]any, error) {
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	var m map[string]any
	if err := decoder.Decode(&m); err != nil {
		return nil, withRequestURL(newErrorWithCause(KindHTTP, err.Error(), err), fullURL)
	}
	return m, nil
}

// GetRecordsJSON reads records of table as JSON.
func (kinetica *Kinetica) GetRecordsJSON(ctx context.Context, table string, columnNames []string, offset, limit int64) (*GetRecordsJSONResponse, error) {
	return kinetica.GetRecordsJSONWithOptions(ctx, table, columnNames, offset, limit, "", nil, "")
}

// GetRecordsJSONWithOptions reads records of table as JSON, filtered by
// expression, ordered by orderByColumns and filtered after grouping by
// havingClause, each where given. A negative offset is 0, and a negative
// limit is END_OF_SET (-9999).
func (kinetica *Kinetica) GetRecordsJSONWithOptions(ctx context.Context, table string, columnNames []string, offset, limit int64,
	expression string, orderByColumns []string, havingClause string) (*GetRecordsJSONResponse, error) {
	if table == "" {
		return nil, NewError(KindAPI, "Table name not given, cannot retrieve records")
	}
	params := []queryParam{{"table_name", table}}
	if len(columnNames) > 0 {
		params = append(params, queryParam{"column_names", strings.Join(columnNames, ",")})
	}
	params = append(params, queryParam{"offset", strconv.FormatInt(max(offset, 0), 10)})
	if limit < 0 {
		limit = EndOfSet
	}
	params = append(params, queryParam{"limit", strconv.FormatInt(limit, 10)})
	if expression != "" {
		params = append(params, queryParam{"expression", expression})
	}
	if len(orderByColumns) > 0 {
		params = append(params, queryParam{"order_by", strings.Join(orderByColumns, ",")})
	}
	if havingClause != "" {
		params = append(params, queryParam{"having", havingClause})
	}

	answer, sentTo, err := kinetica.submitJSONRequest(ctx, endpointURL("/get/records/json", params), nil)
	if err != nil {
		return nil, err
	}
	response, err := recordsJSONResponse(answer)
	return response, withRequestURL(err, sentTo)
}

// submitJSONRequest sends a JSON request to the head node, failing over as
// submitRequest does for a binary one: an exit, connection or submit (HTTP)
// failure switches to the next usable cluster, or goes to the cluster the
// poller failed the connection back to during the attempt (see
// failedBackSince); anything else goes back to the caller. With the answer
// it returns the full URL of the request that was answered.
func (kinetica *Kinetica) submitJSONRequest(ctx context.Context, endpoint string, payload *string) (answer, sentTo string, err error) {
	log := kinetica.log().Sugar()

	current := kinetica.getURL()
	if current == nil {
		return "", "", NewError(KindConnection, "No URL available")
	}
	originalURL := current
	// The clusters the request has failed on
	var failed []*url.URL
	for {
		// Where the connection is before this attempt: its switch count is
		// the baseline for switchURL's arithmetic
		start := clusterPositionOf(kinetica)
		fullURL := trimmedURL(current) + endpoint
		answer, err := kinetica.submitJSONRequestRaw(ctx, fullURL, payload)
		if err == nil {
			return answer, fullURL, nil
		}
		switch KindOf(err) {
		case KindExit, KindConnection:
			log.Warnf("Got a server exit when trying endpoint %s at %s: %s; switch URL...", endpoint, current, ErrorMessage(err))
		case KindHTTP:
			log.Warnf("Got an HTTP error when trying endpoint %s at %s: %s; switch URL...", endpoint, current, ErrorMessage(err))
		default:
			log.Debugf("Got Kinetica error, so propagating: %s", ErrorMessage(err))
			return "", "", err
		}
		// A caller that has given up is not failed over for
		if ctx.Err() != nil {
			return "", "", err
		}
		failed = append(failed, current)
		if back := kinetica.failedBackSince(start, failed); back != nil {
			log.Debugf("Failed back to %s while the request was at %s; sending it there", back, current)
			current, originalURL = back, back
			continue
		}
		switched, switchErr := kinetica.switchURL(ctx, originalURL, start.switches)
		if switchErr != nil {
			if kind := KindOf(switchErr); kind == KindHAUnavailable || kind == KindFailoverDisabled {
				switchErr = failedEverywhere(ErrorMessage(err)+"; "+ErrorMessage(switchErr), err)
			}
			return "", "", switchErr
		}
		log.Debugf("Switched to %s", switched)
		current = switched
	}
}

// submitJSONRequestRaw sends one JSON request to fullURL, without failing
// over. A nil payload is sent as an empty body with no content type.
func (kinetica *Kinetica) submitJSONRequestRaw(ctx context.Context, fullURL string, payload *string) (string, error) {
	logTrace(kinetica.log(), "Sending request to %s", fullURL)
	raw, err := kinetica.postJSONRaw(ctx, fullURL, payload)
	if err != nil {
		return "", err
	}
	kinetica.traceResponse(ctx, raw)
	return interpretJSONResponse(fullURL, raw, payload != nil, kinetica.log())
}

// Jackson's message for a JSON value that is not an object, by kind, naming
// the Go type an object is read into.
const jacksonNotAMap = "Cannot deserialize value of type `map[string]interface {}` from "

// interpretJSONResponse interprets a JSON answer, in this order:
//
//   - a text content type (an HTML page from a proxy, say) is never an answer:
//     it is decided as any failure below is, with the start of its body as
//     its message, and one that does not fail over is reported, whatever its
//     status;
//   - with a payload, an answer with no body is decided by its status, and
//     one that does not fail over is reported;
//   - with a payload, the answer must be a JSON object, or it is a submit
//     failure;
//   - a failure is decided by the answer's message, then its status: a server
//     state, a rank that failed while handling the request, any 500, and a
//     502, 503 or 504 the transport's re-sends did not get past, are exits. A
//     raw JSON ingest is answered 400 for every error, so there only the
//     message shows a server state;
//   - any other 401 or 403 is unauthorized;
//   - any other status of 500 or above is reported, with the answer's
//     message, or its reason phrase where it has none.
//
// A reply that is reported is unauthorized with a 401 or a 403, and an API
// error otherwise. Anything else is returned as it is: a rejection the answer
// reports with a status below 500, with or without a message, is the caller's
// to read.
//
// Every error carries fullURL as its URL.
func interpretJSONResponse(fullURL string, raw *rawResponse, posted bool, logger *zap.Logger) (_ string, err error) {
	defer func() { err = withRequestURL(err, fullURL) }()
	status, reason := raw.status, raw.reason
	text := lossyUTF8String(raw.body)
	logTrace(logger, "<Status|Message|Type|Response>: <%d|%s|%s|%s>", status, reason, raw.contentType, text)

	// decided returns the error for a reply that is not an answer: an exit
	// where its message or its status fails over, and a report otherwise
	decided := func(message, description string) error {
		if classifyReply(status, reason, message) != replyReport {
			logger.Sugar().Debugf("Returning a server exit from %s; response_code: %d; content type %s; response message: %s",
				fullURL, status, raw.contentType, message)
			return NewError(KindExit, description)
		}
		return reportedReply(status, reason, description)
	}
	if isTextReply(raw) {
		return "", decided(textReplyMessage(raw.body), textReplyDescription(status, reason))
	}
	if posted {
		if text == "" {
			return "", decided("", noBodyDescription(status, reason))
		}
		value, err := parseOrderedJSON(text)
		switch {
		case err != nil:
			return "", newErrorWithCause(KindHTTP, err.Error(), err)
		case value.kind != ojsonObject:
			return "", NewError(KindHTTP, jacksonNotAMap+value.jacksonKind())
		}
	}
	if status < 200 || status >= 300 {
		message := replyMessage(raw)
		if classifyReply(status, reason, message) != replyReport {
			logger.Sugar().Debugf("Returning a server exit from %s; response_code: %d; content type %s; response message: %s",
				fullURL, status, raw.contentType, message)
			switch {
			case status == 400 && strings.Contains(message, dbShuttingDownErrorMessage):
				return "", NewError(KindExit, "Kinetica shutting down")
			case status >= 500 || message == "":
				return "", NewError(KindExit, reason)
			}
			return "", NewError(KindExit, message)
		}
		if isUnauthorizedStatus(status) {
			logger.Sugar().Debugf("Got status code: %d", status)
			return "", reportedReply(status, reason, "")
		}
		// A server error is never an answer, even one whose status does not
		// fail over, such as a 501
		if status >= 500 {
			if message == "" {
				message = reason
			}
			return "", reportedReply(status, reason, message)
		}
	}
	return text, nil
}

// The messages for a /get/records/json answer that lacks a field it needs:
// its data, or one of its fields. A field of another type fails with
// typeAssertionMessage.
const (
	jsonNoData         = `JSON response has no "data"`
	jsonNoTotalRecords = `JSON response data has no "total_number_of_records"`
	jsonNoMoreRecords  = `JSON response data has no "has_more_records"`
)

// typeAssertionMessage is the message of a JSON value of Go type from where
// one of Go type to is needed, in the words of Go's failed type assertion.
func typeAssertionMessage(from, to string) string {
	return fmt.Sprintf("interface conversion: interface {} is %s, not %s", from, to)
}

// recordsJSONResponse reads /get/records/json's answer.
func recordsJSONResponse(text string) (*GetRecordsJSONResponse, error) {
	response, err := parseOrderedJSON(text)
	if err == nil && response.kind != ojsonObject && response.kind != ojsonNull {
		err = fmt.Errorf("%s%s", jacksonNotAMap, response.jacksonKind())
	}
	if err != nil {
		return nil, NewCausedError("Error reading JSON response", NewError(KindAPI, err.Error()))
	}
	if response.kind == ojsonNull || len(response.keys) == 0 {
		return nil, NewError(KindAPI, "Empty response from server getting JSON records")
	}
	if status, _ := response.get("status"); status.kind != ojsonString || status.s != "OK" {
		message := "null"
		if m, ok := response.get("message"); ok {
			message = m.displayText()
		}
		return nil, NewError(KindAPI, "Error getting JSON records: "+message)
	}

	data, _ := response.get("data")
	field := func(name, goType, missing string) (orderedJSON, error) {
		switch {
		case data.kind == ojsonNull:
			return orderedJSON{}, NewError(KindConfig, jsonNoData)
		case data.kind != ojsonObject:
			return orderedJSON{}, NewError(KindConfig, typeAssertionMessage(data.goType(), "map[string]interface {}"))
		}
		value, _ := data.get(name)
		switch {
		case value.kind == ojsonNull && missing != "":
			return value, NewError(KindConfig, missing)
		case value.kind != ojsonNull && value.goType() != goType:
			return value, NewError(KindConfig, typeAssertionMessage(value.goType(), goType))
		}
		return value, nil
	}
	total, err := field("total_number_of_records", "int32", jsonNoTotalRecords)
	if err != nil {
		return nil, err
	}
	hasMore, err := field("has_more_records", "bool", jsonNoMoreRecords)
	if err != nil {
		return nil, err
	}
	// The records are written back as Jackson writes them; none is "null"
	jsonRecords := "null"
	switch records, _ := data.get("records"); records.kind {
	case ojsonArray:
		jsonRecords = string(records.appendJackson(nil))
	case ojsonNull:
	default:
		return nil, NewError(KindConfig, typeAssertionMessage(records.goType(), "[]interface {}"))
	}
	totalRecords, _ := strconv.ParseInt(total.s, 10, 32)
	return &GetRecordsJSONResponse{
		totalRecords:   int32(totalRecords),
		hasMoreRecords: hasMore.b,
		jsonRecords:    jsonRecords,
	}, nil
}

// queryParam is one parameter of a JSON endpoint's query.
type queryParam struct {
	key, value string
}

// endpointURL returns root with params as its query, each name and value
// encoded by formURLEncode.
func endpointURL(root string, params []queryParam) string {
	pairs := make([]string, len(params))
	for i, p := range params {
		pairs[i] = formURLEncode(p.key) + "=" + formURLEncode(p.value)
	}
	return root + "?" + strings.Join(pairs, "&")
}

// formURLEncode encodes s as form data (application/x-www-form-urlencoded):
// letters, digits and ".-*_" as they are, a space as "+", and every other
// byte of the UTF-8 as %XX, in upper-case hex. url.QueryEscape differs on
// "*" and "~".
func formURLEncode(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '.', c == '-', c == '*', c == '_':
			b.WriteByte(c)
		case c == ' ':
			b.WriteByte('+')
		default:
			b.WriteString("%" + string(jacksonHexDigits[c>>4]) + string(jacksonHexDigits[c&0xF]))
		}
	}
	return b.String()
}

// jsonKind is the kind of a JSON value.
type jsonKind uint8

const (
	ojsonNull jsonKind = iota
	ojsonBool
	ojsonNumber
	ojsonString
	ojsonArray
	ojsonObject
)

// orderedJSON is a JSON value as Jackson reads it: an object keeps its keys
// in order, a repeated key keeping its first place and its last value.
type orderedJSON struct {
	kind jsonKind
	b    bool
	// s is a string's value, or a number's literal.
	s string
	// items are an array's items, or an object's values, by keys.
	items []orderedJSON
	keys  []string
}

// parseOrderedJSON reads the first JSON value of text, as Jackson reads a
// value from the answer's bytes, leaving whatever follows it, and
// within Jackson's default read constraints (see readOrderedJSON).
func parseOrderedJSON(text string) (orderedJSON, error) {
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	value, err := readOrderedJSON(decoder, 0)
	if err == io.EOF {
		return orderedJSON{}, fmt.Errorf("No content to map due to end-of-input")
	}
	return value, err
}

// readOrderedJSON reads a JSON value at depth arrays and objects deep,
// refusing what Jackson's default read constraints refuse when it reads
// UTF-8 bytes: an array or object deeper than jacksonMaxNestingDepth; a
// number of more than jacksonMaxNumberLength digits, its signs and point
// not counted; a string of more than jacksonMaxStringLength UTF-16 units;
// and a name of more than jacksonMaxNameLength bytes of UTF-8. The lengths
// are those of the text the escapes stand for.
func readOrderedJSON(decoder *json.Decoder, depth int) (orderedJSON, error) {
	token, err := decoder.Token()
	if err != nil {
		return orderedJSON{}, err
	}
	switch t := token.(type) {
	case nil:
		return orderedJSON{}, nil
	case bool:
		return orderedJSON{kind: ojsonBool, b: t}, nil
	case json.Number:
		if digits := jsonDigitCount(string(t)); digits > jacksonMaxNumberLength {
			return orderedJSON{}, fmt.Errorf("Number value length (%d) exceeds the maximum allowed (%d)", digits, jacksonMaxNumberLength)
		}
		return orderedJSON{kind: ojsonNumber, s: string(t)}, nil
	case string:
		if len(t) > jacksonMaxStringLength {
			if length := utf16Len(t); length > jacksonMaxStringLength {
				return orderedJSON{}, fmt.Errorf("String value length (%d) exceeds the maximum allowed (%d)", length, jacksonMaxStringLength)
			}
		}
		return orderedJSON{kind: ojsonString, s: t}, nil
	case json.Delim:
		if depth++; depth > jacksonMaxNestingDepth {
			return orderedJSON{}, fmt.Errorf("Document nesting depth (%d) exceeds the maximum allowed (%d)", depth, jacksonMaxNestingDepth)
		}
		if t == '[' {
			value := orderedJSON{kind: ojsonArray}
			for decoder.More() {
				item, err := readOrderedJSON(decoder, depth)
				if err != nil {
					return orderedJSON{}, err
				}
				value.items = append(value.items, item)
			}
			_, err := decoder.Token()
			return value, err
		}
		value := orderedJSON{kind: ojsonObject}
		for decoder.More() {
			keyToken, err := decoder.Token()
			if err != nil {
				return orderedJSON{}, err
			}
			key, _ := keyToken.(string)
			if len(key) > jacksonMaxNameLength {
				return orderedJSON{}, fmt.Errorf("Name length (%d) exceeds the maximum allowed (%d)", len(key), jacksonMaxNameLength)
			}
			item, err := readOrderedJSON(decoder, depth)
			if err != nil {
				return orderedJSON{}, err
			}
			if i := indexOf(value.keys, key); i >= 0 {
				value.items[i] = item
			} else {
				value.keys = append(value.keys, key)
				value.items = append(value.items, item)
			}
		}
		_, err := decoder.Token()
		return value, err
	}
	return orderedJSON{}, fmt.Errorf("unexpected JSON token %v", token)
}

// jsonDigitCount is the number of digits of a JSON number: of its integer
// part, its fraction and its exponent, as Jackson's UTF-8 parser counts
// them against its limit.
func jsonDigitCount(number string) int {
	n := 0
	for i := 0; i < len(number); i++ {
		if number[i] >= '0' && number[i] <= '9' {
			n++
		}
	}
	return n
}

func indexOf(keys []string, key string) int {
	for i, k := range keys {
		if k == key {
			return i
		}
	}
	return -1
}

// get returns an object's value of key.
func (v *orderedJSON) get(key string) (orderedJSON, bool) {
	if i := indexOf(v.keys, key); i >= 0 {
		return v.items[i], true
	}
	return orderedJSON{}, false
}

// isInteger reports whether a number is one Jackson reads as an integer.
func (v *orderedJSON) isInteger() bool {
	return v.kind == ojsonNumber && !strings.ContainsAny(v.s, ".eE")
}

// goType is the Go type of the value Jackson reads a JSON value into, as an
// untyped map holds it: a bool; an integer as an int32, an int64 or a
// *big.Int, the first that holds it, and any other number as a float64; a
// string; an array as []interface {} and an object as map[string]interface
// {}; null as nil.
func (v *orderedJSON) goType() string {
	switch v.kind {
	case ojsonBool:
		return "bool"
	case ojsonNumber:
		if !v.isInteger() {
			return "float64"
		}
		n, _ := new(big.Int).SetString(v.s, 10)
		switch {
		case n.IsInt64() && n.Int64() >= math.MinInt32 && n.Int64() <= math.MaxInt32:
			return "int32"
		case n.IsInt64():
			return "int64"
		}
		return "*big.Int"
	case ojsonString:
		return "string"
	case ojsonArray:
		return "[]interface {}"
	case ojsonObject:
		return "map[string]interface {}"
	}
	return "nil"
}

// jacksonKind is how Jackson names a value it cannot read as a map.
func (v *orderedJSON) jacksonKind() string {
	switch v.kind {
	case ojsonArray:
		return "Array value"
	case ojsonString:
		return "String value"
	case ojsonNumber:
		return "Number value"
	case ojsonBool:
		return "Boolean value"
	}
	return "Null value"
}

// double is a decimal number's value as the nearest float64.
func (v *orderedJSON) double() float64 {
	f, _ := strconv.ParseFloat(v.s, 64)
	return f
}

// appendJackson appends the value as Jackson writes it: compact, keys in
// order, an integer as its digits and a decimal as formatDouble writes it
// (an infinite one as a string).
func (v *orderedJSON) appendJackson(b []byte) []byte {
	switch v.kind {
	case ojsonNull:
		return append(b, "null"...)
	case ojsonBool:
		return strconv.AppendBool(b, v.b)
	case ojsonNumber:
		if v.isInteger() {
			n, _ := new(big.Int).SetString(v.s, 10)
			return n.Append(b, 10)
		}
		if f := v.double(); math.IsInf(f, 0) || math.IsNaN(f) {
			return appendJacksonString(b, formatDouble(f))
		}
		return append(b, formatDouble(v.double())...)
	case ojsonString:
		return appendJacksonString(b, v.s)
	case ojsonArray:
		b = append(b, '[')
		for i := range v.items {
			if i > 0 {
				b = append(b, ',')
			}
			b = v.items[i].appendJackson(b)
		}
		return append(b, ']')
	}
	b = append(b, '{')
	for i, key := range v.keys {
		if i > 0 {
			b = append(b, ',')
		}
		b = appendJacksonString(b, key)
		b = append(b, ':')
		b = v.items[i].appendJackson(b)
	}
	return append(b, '}')
}

// displayText is a JSON value's display text: null, a boolean, an integer
// as its digits and any other number as formatDouble writes it, a string as
// it is, an array as [a, b] and an object as {k=v}.
func (v *orderedJSON) displayText() string {
	switch v.kind {
	case ojsonNull:
		return "null"
	case ojsonBool:
		return strconv.FormatBool(v.b)
	case ojsonNumber:
		if v.isInteger() {
			n, _ := new(big.Int).SetString(v.s, 10)
			return n.String()
		}
		return formatDouble(v.double())
	case ojsonString:
		return v.s
	case ojsonArray:
		items := make([]string, len(v.items))
		for i := range v.items {
			items[i] = v.items[i].displayText()
		}
		return "[" + strings.Join(items, ", ") + "]"
	}
	entries := make([]string, len(v.keys))
	for i, key := range v.keys {
		entries[i] = key + "=" + v.items[i].displayText()
	}
	return "{" + strings.Join(entries, ", ") + "}"
}
