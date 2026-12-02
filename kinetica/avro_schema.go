package kinetica

// Avro schemas read as the Apache Avro Java library's schema parser (Avro
// 1.12) reads them: a schema that parser refuses is refused here too, and a
// dynamic response with such a schema fails with "Schema is invalid."
//
// The text is JSON as Avro's Jackson reader reads it (Jackson's default
// read limits, comments allowed, nothing after the schema). Avro then checks
// that every name is one (a letter or "_", then letters, digits or "_"),
// that the attributes each kind of schema needs are there, that no record
// has two fields of one name, no enum two symbols, no union two members of
// one type or a union member, that no named type is named after a
// primitive or defined twice differently, that every name referred to is
// defined, and that every field's default suits the field's type.

import (
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"sort"
	"strings"
	"unicode"
)

// errAvroSchema is a schema the Avro schema parser refuses.
var errAvroSchema = errors.New("invalid Avro schema")

// avroSchemaParser reads one schema, as the Avro schema parser does, with
// the named types it has read so far.
type avroSchemaParser struct {
	// named are the named types defined so far, by full name, with the JSON
	// of their definitions.
	named     map[string]*avroNode
	namedJSON map[string]map[string]any
	// references are the references to names not defined when read.
	references []*avroNode
	// unions are the unions with references to names not defined when
	// read, checked again once every reference is resolved, as Avro builds
	// them again then.
	unions []*avroNode
	// defaults are the fields' defaults with their types, checked again once
	// every reference is resolved, as Avro checks a field again when it
	// resolves its type.
	defaults []fieldDefault
}

// fieldDefault is a field's default, the field's type, and its record.
type fieldDefault struct {
	schema *avroNode
	value  any
	record *avroNode
}

// parseAvroSchema reads a schema's text as the Avro schema parser does,
// returning its JSON and the schema compiled for reading, or errAvroSchema
// where Avro fails.
func parseAvroSchema(text string) (any, *avroNode, error) {
	root, present, end, err := readJacksonTree(text, true)
	if err != nil || !present {
		return nil, nil, errAvroSchema
	}
	// Avro refuses anything but white space after the schema, comments
	// included
	if strings.TrimFunc(text[end:], func(r rune) bool { return r <= ' ' }) != "" {
		return nil, nil, errAvroSchema
	}
	p := &avroSchemaParser{named: map[string]*avroNode{}, namedJSON: map[string]map[string]any{}}
	node, err := p.parse(root, "")
	if err != nil {
		return nil, nil, err
	}
	for _, reference := range p.references {
		target, ok := p.named[reference.name]
		if !ok {
			return nil, nil, errAvroSchema
		}
		reference.ref = target
	}
	for _, union := range p.unions {
		if !distinctUnionMembers(union.children) {
			return nil, nil, errAvroSchema
		}
	}
	for _, d := range p.defaults {
		if !(&defaultCheck{building: d.record}).check(d.schema, d.value) {
			return nil, nil, errAvroSchema
		}
	}
	return root, node, nil
}

// avroPrimitiveKinds are the primitive types, by name.
var avroPrimitiveKinds = map[string]avroKind{
	"null": avroNull, "boolean": avroBoolean, "int": avroInt, "long": avroLong,
	"float": avroFloat, "double": avroDouble, "bytes": avroBytes, "string": avroString,
}

// parse reads a schema in namespace: a name, an object naming its type, or
// a union.
func (p *avroSchemaParser) parse(schema any, namespace string) (*avroNode, error) {
	switch s := schema.(type) {
	case string:
		return p.find(s, namespace), nil
	case []any:
		return p.parseUnion(s, namespace)
	case map[string]any:
		typeName, ok := s["type"].(string)
		if !ok {
			return nil, errAvroSchema
		}
		if kind, ok := avroPrimitiveKinds[typeName]; ok {
			return &avroNode{kind: kind}, nil
		}
		switch typeName {
		case "record", "error":
			return p.parseRecord(s, namespace)
		case "enum":
			return p.parseEnum(s, namespace)
		case "fixed":
			return p.parseFixed(s, namespace)
		case "array", "map":
			attribute, kind := "items", avroArray
			if typeName == "map" {
				attribute, kind = "values", avroMap
			}
			itemSchema, ok := s[attribute]
			if !ok {
				return nil, errAvroSchema
			}
			items, err := p.parse(itemSchema, namespace)
			if err != nil {
				return nil, err
			}
			return &avroNode{kind: kind, items: items}, nil
		}
		// A named type, given as the type of an object
		return p.find(typeName, namespace), nil
	}
	return nil, errAvroSchema
}

// find returns the type a name refers to: a primitive, a named type defined
// already, by its full name in namespace or else by the name as it is, or
// else a reference to the full name, which must be defined by the end of the
// schema.
func (p *avroSchemaParser) find(name, namespace string) *avroNode {
	if kind, ok := avroPrimitiveKinds[name]; ok {
		return &avroNode{kind: kind}
	}
	fullName := name
	if namespace != "" && !strings.Contains(name, ".") {
		fullName = namespace + "." + name
	}
	if node, ok := p.named[fullName]; ok {
		return node
	}
	if node, ok := p.named[name]; ok {
		return node
	}
	reference := &avroNode{kind: avroRef, name: fullName}
	p.references = append(p.references, reference)
	return reference
}

// parseUnion reads a union: no member may be a union, nor have the type (or
// for a named type, the full name) of another. A reference to a type not
// yet defined is a type of its own until it is resolved, as in Avro.
func (p *avroSchemaParser) parseUnion(members []any, namespace string) (*avroNode, error) {
	node := &avroNode{kind: avroUnion}
	for _, member := range members {
		child, err := p.parse(member, namespace)
		if err != nil {
			return nil, err
		}
		if child.kind == avroUnion {
			return nil, errAvroSchema
		}
		if child.kind == avroRef {
			p.unions = append(p.unions, node)
		}
		node.children = append(node.children, child)
	}
	if !distinctUnionMembers(node.children) {
		return nil, errAvroSchema
	}
	return node, nil
}

// distinctUnionMembers reports whether no two members of a union have one
// type, or for named types one full name, a reference not yet resolved
// being a type of its own.
func distinctUnionMembers(members []*avroNode) bool {
	seen := make(map[string]bool, len(members))
	for _, member := range members {
		if member.kind == avroRef && member.ref == nil {
			continue
		}
		member = member.resolved()
		name := member.name
		if name == "" {
			name = avroKindNames[member.kind]
		}
		if seen[name] {
			return false
		}
		seen[name] = true
	}
	return true
}

// avroKindNames are the type names of the unnamed kinds.
var avroKindNames = map[avroKind]string{
	avroNull: "null", avroBoolean: "boolean", avroInt: "int", avroLong: "long", avroFloat: "float",
	avroDouble: "double", avroBytes: "bytes", avroString: "string", avroArray: "array", avroMap: "map",
}

// parseName reads a named type's name and namespace: a dotted name gives its
// own namespace, else the namespace attribute, else the enclosing one. It
// returns the full name and the namespace, refusing a name Avro's name
// validator refuses, or one of a primitive type.
func parseName(schema map[string]any, namespace string) (string, string, error) {
	name, ok := schema["name"].(string)
	if !ok {
		return "", "", errAvroSchema
	}
	if space, ok := schema["namespace"].(string); ok {
		namespace = space
	}
	if dot := strings.LastIndexByte(name, '.'); dot >= 0 {
		namespace, name = name[:dot], name[dot+1:]
	}
	if !isAvroName(name) {
		return "", "", errAvroSchema
	}
	fullName := name
	if namespace != "" {
		fullName = namespace + "." + name
	}
	if _, primitive := avroPrimitiveKinds[fullName]; primitive {
		return "", "", errAvroSchema
	}
	return fullName, namespace, nil
}

// isAvroName reports whether Avro's default name validator takes name: a
// letter or "_", then letters, digits or "_", each a single UTF-16 code
// unit, so that a character beyond the Basic Multilingual Plane, which takes
// two, is neither.
func isAvroName(name string) bool {
	if name == "" {
		return false
	}
	for i, r := range name {
		if r > 0xFFFF {
			return false
		}
		if !(unicode.IsLetter(r) || r == '_' || i > 0 && unicode.IsDigit(r)) {
			return false
		}
	}
	return true
}

// define adds a named type: every part of its full name must be a name, and
// a type defined already under it must be the same.
func (p *avroSchemaParser) define(node *avroNode, definition map[string]any) (*avroNode, error) {
	for _, part := range strings.Split(node.name, ".") {
		if !isAvroName(part) {
			return nil, errAvroSchema
		}
	}
	if existing, ok := p.named[node.name]; ok {
		if !sameAvroDefinition(p.namedJSON[node.name], definition) {
			return nil, errAvroSchema
		}
		return existing, nil
	}
	p.named[node.name] = node
	p.namedJSON[node.name] = definition
	return node, nil
}

// sameAvroDefinition reports whether two definitions of a named type, of
// one full name, are the same, as Avro compares schemas:
// everything but how they give the name, their docs and aliases, and an
// enum's default.
func sameAvroDefinition(a, b map[string]any) bool {
	strip := func(definition map[string]any) map[string]any {
		stripped := make(map[string]any, len(definition))
		for key, value := range definition {
			switch key {
			case "name", "namespace":
			case "default":
				if definition["type"] != "enum" {
					stripped[key] = value
				}
			default:
				stripped[key] = value
			}
		}
		return stripped
	}
	return canonicalAvroJSON(strip(a)) == canonicalAvroJSON(strip(b))
}

func canonicalAvroJSON(v any) string {
	var b strings.Builder
	var write func(v any)
	write = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			keys := make([]string, 0, len(x))
			for key := range x {
				if key != "doc" && key != "aliases" {
					keys = append(keys, key)
				}
			}
			sort.Strings(keys)
			b.WriteByte('{')
			for i, key := range keys {
				if i > 0 {
					b.WriteByte(',')
				}
				text, _ := json.Marshal(key)
				b.Write(text)
				b.WriteByte(':')
				write(x[key])
			}
			b.WriteByte('}')
		case []any:
			b.WriteByte('[')
			for i, item := range x {
				if i > 0 {
					b.WriteByte(',')
				}
				write(item)
			}
			b.WriteByte(']')
		default:
			text, _ := json.Marshal(x)
			b.Write(text)
		}
	}
	write(v)
	return b.String()
}

// parseAliases checks the aliases of a named type or a field: if any, an
// array of strings; for a named type, the last part of each, after any
// namespace, must be a name.
func parseAliases(schema map[string]any, named bool) error {
	value, ok := schema["aliases"]
	if !ok {
		return nil
	}
	aliases, ok := value.([]any)
	if !ok {
		return errAvroSchema
	}
	for _, alias := range aliases {
		text, ok := alias.(string)
		if !ok {
			return errAvroSchema
		}
		if named && !isAvroName(text[strings.LastIndexByte(text, '.')+1:]) {
			return errAvroSchema
		}
	}
	return nil
}

// parseRecord reads a record (or an error): its name, and its fields, each
// with a name, a type, and optionally an order, aliases and a default that
// suits its type; no two fields of one name.
func (p *avroSchemaParser) parseRecord(schema map[string]any, namespace string) (*avroNode, error) {
	fullName, space, err := parseName(schema, namespace)
	if err != nil {
		return nil, err
	}
	fields, ok := schema["fields"].([]any)
	if !ok {
		return nil, errAvroSchema
	}
	node := &avroNode{kind: avroRecord, name: fullName}
	seen := make(map[string]bool, len(fields))
	for _, f := range fields {
		field, _ := f.(map[string]any)
		name, ok := field["name"].(string)
		if !ok {
			return nil, errAvroSchema
		}
		fieldSchema, ok := field["type"]
		if !ok {
			return nil, errAvroSchema
		}
		child, err := p.parse(fieldSchema, space)
		if err != nil {
			return nil, err
		}
		if order, ok := field["order"]; ok {
			text, _ := order.(string)
			switch strings.ToUpper(text) {
			case "ASCENDING", "DESCENDING", "IGNORE":
			default:
				return nil, errAvroSchema
			}
		}
		defaultValue, hasDefault := field["default"]
		if hasDefault {
			// A float or double field's default may be a number's text
			if text, ok := defaultValue.(string); ok {
				if child.kind == avroFloat || child.kind == avroDouble {
					if !isDoubleText(text) {
						return nil, errAvroSchema
					}
					defaultValue = doubleDefault{}
				}
			}
			if !(&defaultCheck{}).check(child, defaultValue) {
				return nil, errAvroSchema
			}
			p.defaults = append(p.defaults, fieldDefault{child, defaultValue, node})
		}
		if !isAvroName(name) || seen[name] {
			return nil, errAvroSchema
		}
		seen[name] = true
		if err := parseAliases(field, false); err != nil {
			return nil, err
		}
		node.children = append(node.children, child)
		node.fieldNames = append(node.fieldNames, name)
		node.fieldDefaults = append(node.fieldDefaults, defaultValue)
		node.hasDefault = append(node.hasDefault, hasDefault)
	}
	if err := parseAliases(schema, true); err != nil {
		return nil, err
	}
	return p.define(node, schema)
}

// parseEnum reads an enum: its name, and its symbols, names all different;
// a default that is a string must be one of them.
func (p *avroSchemaParser) parseEnum(schema map[string]any, namespace string) (*avroNode, error) {
	fullName, _, err := parseName(schema, namespace)
	if err != nil {
		return nil, err
	}
	symbols, ok := schema["symbols"].([]any)
	if !ok {
		return nil, errAvroSchema
	}
	node := &avroNode{kind: avroEnum, name: fullName}
	seen := make(map[string]bool, len(symbols))
	for _, s := range symbols {
		symbol, ok := s.(string)
		if !ok || !isAvroName(symbol) || seen[symbol] {
			return nil, errAvroSchema
		}
		seen[symbol] = true
		node.symbols = append(node.symbols, symbol)
	}
	if symbol, ok := schema["default"].(string); ok && !seen[symbol] {
		return nil, errAvroSchema
	}
	if err := parseAliases(schema, true); err != nil {
		return nil, err
	}
	return p.define(node, schema)
}

// parseFixed reads a fixed: its name, and its size, an int no less than 0
// and no more than math.MaxInt32 - 8.
func (p *avroSchemaParser) parseFixed(schema map[string]any, namespace string) (*avroNode, error) {
	fullName, _, err := parseName(schema, namespace)
	if err != nil {
		return nil, err
	}
	size, ok := schema["size"].(json.Number)
	if !ok || !isIntegralJSON(size) {
		return nil, errAvroSchema
	}
	n, ok := new(big.Int).SetString(string(size), 10)
	if !ok || !n.IsInt64() || n.Int64() < 0 || n.Int64() > math.MaxInt32-8 {
		return nil, errAvroSchema
	}
	if err := parseAliases(schema, true); err != nil {
		return nil, err
	}
	return p.define(&avroNode{kind: avroFixed, name: fullName, size: int(n.Int64())}, schema)
}

// doubleDefault is a float or double field's default given as text,
// which Avro turns into the double the text parses as (isDoubleText).
type doubleDefault struct{}

// isDoubleText reports whether text parses as a double: with any
// characters up to a space trimmed, a sign, then NaN, Infinity, or a decimal
// or hexadecimal number with an optional f, F, d or D.
func isDoubleText(text string) bool {
	_, ok := parseFloating(text, 64)
	return ok
}

// isIntegralJSON reports whether a JSON number is an integer token, as
// Jackson reads one: no point and no exponent.
func isIntegralJSON(number json.Number) bool {
	return !strings.ContainsAny(string(number), ".eE")
}

// fitsJSONInteger reports whether an integer token fits in bits bits.
func fitsJSONInteger(number json.Number, bits uint) bool {
	n, ok := new(big.Int).SetString(string(number), 10)
	if !ok {
		return false
	}
	limit := new(big.Int).Lsh(big.NewInt(1), bits-1)
	return n.Cmp(new(big.Int).Neg(limit)) >= 0 && n.Cmp(limit) < 0
}

// defaultCheck checks a field's default as Avro checks that a default is
// valid.
type defaultCheck struct {
	// building is the record whose field's default is checked once its
	// references are resolved: Avro then checks it while making the record
	// anew, so that a default reaching into the record itself fails ("Schema
	// fields not set yet").
	building *avroNode
	// failed reports a check Avro abandons with a failure, whatever the
	// union members still to check.
	failed bool
	depth  int
}

// check reports whether value suits schema as a field's default.
func (c *defaultCheck) check(schema *avroNode, value any) bool {
	return c.valid(schema, value) && !c.failed
}

// maxDefaultDepth bounds a check that follows fields' own defaults round a
// recursive type.
const maxDefaultDepth = 10000

// valid reports whether value suits schema as a default: a string for a
// string, bytes, enum or fixed; an integer in range for an int or a long;
// any number for a float or a double; a boolean, null, an array, a map (an
// object) or a record (an object, each field's value, or else its own
// default, suiting it) of the type; for a union, a value suiting any member.
// A reference to a type not yet defined is a record of no fields, as Avro
// holds it.
func (c *defaultCheck) valid(schema *avroNode, value any) bool {
	if c.depth++; c.depth > maxDefaultDepth || c.failed {
		c.failed = true
		return false
	}
	defer func() { c.depth-- }()
	if schema.kind == avroRef && schema.ref == nil {
		_, ok := value.(map[string]any)
		return ok
	}
	schema = schema.resolved()
	switch schema.kind {
	case avroString, avroBytes, avroEnum, avroFixed:
		_, ok := value.(string)
		return ok
	case avroInt, avroLong:
		number, ok := value.(json.Number)
		bits := uint(32)
		if schema.kind == avroLong {
			bits = 64
		}
		return ok && isIntegralJSON(number) && fitsJSONInteger(number, bits)
	case avroFloat, avroDouble:
		switch value.(type) {
		case json.Number, doubleDefault:
			return true
		}
		return false
	case avroBoolean:
		_, ok := value.(bool)
		return ok
	case avroNull:
		return value == nil
	case avroArray:
		items, ok := value.([]any)
		if !ok {
			return false
		}
		for _, item := range items {
			if !c.valid(schema.items, item) {
				return false
			}
		}
		return true
	case avroMap:
		values, ok := value.(map[string]any)
		if !ok {
			return false
		}
		for _, item := range values {
			if !c.valid(schema.items, item) {
				return false
			}
		}
		return true
	case avroUnion:
		for _, member := range schema.children {
			if c.valid(member, value) {
				return true
			}
		}
		return false
	case avroRecord:
		object, ok := value.(map[string]any)
		if !ok {
			return false
		}
		if schema == c.building {
			c.failed = true
			return false
		}
		for i, name := range schema.fieldNames {
			fieldValue, present := object[name]
			if !present {
				if !schema.hasDefault[i] {
					return false
				}
				fieldValue = schema.fieldDefaults[i]
			}
			if !c.valid(schema.children[i], fieldValue) {
				return false
			}
		}
		return true
	}
	return false
}
