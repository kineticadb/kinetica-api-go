package kinetica

import (
	"embed"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/hamba/avro/v2"
)

// schemaFS holds the endpoint schemas the generated code parses: Kinetica's
// schemas of the generated endpoints, unchanged.
//
//go:embed avsc/*.json
var schemaFS embed.FS

// mustParseEmbeddedSchema parses an embedded endpoint schema, panicking on
// failure: the schemas are compiled in, and a test parses every one.
//
// It first removes the raw newlines of the schema's multi-line doc strings
// and every "default" attribute. The defaults are irrelevant here, since
// requests are always fully populated and responses are decoded with the
// schema they were written with, and several schemas carry defaults that do
// not match their field's type, which Avro parsers reject.
func mustParseEmbeddedSchema(file string) avro.Schema {
	data, err := schemaFS.ReadFile(file)
	if err != nil {
		panic(fmt.Sprintf("embedded schema %s: %v", file, err))
	}
	var value any
	cleaned := strings.NewReplacer("\n", "", "\r", "").Replace(string(data))
	if err := json.Unmarshal([]byte(cleaned), &value); err != nil {
		panic(fmt.Sprintf("embedded schema %s is not valid JSON: %v", file, err))
	}
	stripKey(value, "default")
	stripped, err := json.Marshal(value)
	if err != nil {
		panic(fmt.Sprintf("embedded schema %s: %v", file, err))
	}
	schema, err := avro.Parse(string(stripped))
	if err != nil {
		panic(fmt.Sprintf("embedded schema %s is not a valid Avro schema: %v", file, err))
	}
	return schema
}

// stripKey removes every object entry named key from a decoded JSON value.
func stripKey(value any, key string) {
	switch v := value.(type) {
	case map[string]any:
		delete(v, key)
		for _, child := range v {
			stripKey(child, key)
		}
	case []any:
		for _, child := range v {
			stripKey(child, key)
		}
	}
}

// parseSchema parses an embedded endpoint schema, panicking on failure.
//
// Deprecated: the generated code parses the schemas through the endpoint
// descriptors. parseSchema remains for hand-written code.
func parseSchema(asset string) *avro.Schema {
	schema := mustParseEmbeddedSchema(asset)
	return &schema
}
