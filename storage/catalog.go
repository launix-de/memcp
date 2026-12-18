/*
Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later
*/
package storage

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/launix-de/memcp/scm"
)

// system_schema is the relational form of every database's declarations.
// Each catalog relation is one table, partitioned by database with the
// "database-v1" method: partition i is database Pivots[i]. Catalog files
// use the system backend. There is no central shard list; a
// database's schema.json root names its own catalog shards.
//
// Catalog rows are authoritative. Legacy schema.json records are imported
// once and exported for old readers. Scalars keep their native
// type, scalar lists become list cells and everything else, including code,
// is one JSON value per cell. A database document reconstructed from the rows
// is decoded by the same loader as a legacy schema.json.
const systemSchemaName = "system_schema"

// catalogFormatVersion is stored in the schema.json root. A reader accepts
// every supported predecessor version; recognized newer roots fail closed.
// Version 5 adds the predecessor database incarnation to the database relation;
// versions 1-4 read an absent incarnation as NULL without inventing an identity.
const catalogFormatVersion = 6

type catalogKind uint8

const (
	catalogText catalogKind = iota
	catalogInt
	catalogBool
	catalogFloat
	catalogList
	catalogJSON
)

func (kind catalogKind) sqlType() string {
	switch kind {
	case catalogInt:
		return "BIGINT"
	case catalogBool:
		return "BOOLEAN"
	case catalogFloat:
		return "DOUBLE"
	}
	return "TEXT"
}

// catalogField maps one key of a legacy JSON record to a catalog column.
type catalogField struct {
	key       string
	column    string
	kind      catalogKind
	index     []int
	omitEmpty bool
}

type catalogRelationID int

const (
	catalogDatabases catalogRelationID = iota
	catalogTables
	catalogColumns
	catalogKeys
	catalogKeyColumns
	catalogForeignKeys
	catalogForeignKeyColumns
	catalogTriggers
	catalogProcedures
	catalogChecks
	catalogLogicalIndexes
	catalogLogicalIndexColumns
	catalogRelationCount
)

// Existing relation IDs stay stable for versions1–5; richer children append.
var catalogTableRelations = []catalogRelationID{catalogTables, catalogColumns, catalogKeys, catalogKeyColumns, catalogForeignKeys, catalogForeignKeyColumns, catalogTriggers, catalogChecks, catalogLogicalIndexes, catalogLogicalIndexColumns}

const catalogAllRelations uint16 = (1 << catalogRelationCount) - 1

// catalogRelation describes one system_schema table. Identity columns follow
// schema_name; they order child records and are not part of the record.
type catalogRelation struct {
	name     string
	identity []catalogField
	fields   []catalogField
	jsonKeys []string       // quoted field names with a trailing colon, in declaration order
	layout   []catalogField // immutable fixed definition, shared by every row
}

func (r *catalogRelation) columns() []catalogField {
	return r.layout
}

var catalogRelations = func() [catalogRelationCount]catalogRelation {
	text := func(name string) catalogField { return catalogField{column: name, kind: catalogText} }
	ordinal := func(name string) catalogField { return catalogField{column: name, kind: catalogInt} }
	owner := []catalogField{text("table_name"), ordinal("ordinal")}
	relations := [catalogRelationCount]catalogRelation{
		catalogDatabases: {name: "databases", fields: []catalogField{
			{key: "revision", column: "revision", kind: catalogText, omitEmpty: true},
			{key: "incarnation", column: "incarnation", kind: catalogText, omitEmpty: true},
			{key: "catalog_version", column: "legacy_catalog_version", kind: catalogInt, omitEmpty: true}}},
		catalogTables: {name: "tables", fields: catalogRecordFields(reflect.TypeOf(persistedTable{}),
			map[string]catalogKind{"Shards": catalogList, "PShards": catalogList, "Name": catalogJSON, "Auto_increment": catalogJSON},
			"Columns", "Unique", "Foreign", "Triggers", "Checks")},
		catalogColumns: {name: "columns", identity: owner, fields: catalogRecordFields(reflect.TypeOf(persistedColumn{}), map[string]catalogKind{"Name": catalogJSON})},
		catalogKeys:    {name: "keys", identity: owner, fields: catalogRecordFields(reflect.TypeOf(uniqueKey{}), nil, "Cols")},
		catalogKeyColumns: {name: "key_columns", identity: []catalogField{
			text("table_name"), ordinal("key_ordinal"), ordinal("ordinal"), text("column_name")}},
		catalogForeignKeys: {name: "foreign_keys", identity: owner, fields: catalogRecordFields(reflect.TypeOf(foreignKey{}), nil, "Cols1", "Cols2")},
		catalogForeignKeyColumns: {name: "foreign_key_columns", identity: []catalogField{
			text("table_name"), ordinal("foreign_key_ordinal"), ordinal("ordinal"), text("column1"), text("column2")}},
		catalogTriggers:            {name: "triggers", identity: owner, fields: catalogRecordFields(reflect.TypeOf(TriggerDescription{}), nil)},
		catalogChecks:              {name: "checks", identity: owner, fields: catalogRecordFields(reflect.TypeOf(catalogCheckRecord{}), nil)},
		catalogLogicalIndexes:      {name: "logical_indexes", identity: owner, fields: catalogRecordFields(reflect.TypeOf(logicalIndexDeclaration{}), nil, "columns", "included", "descending")},
		catalogLogicalIndexColumns: {name: "logical_index_columns", identity: []catalogField{text("table_name"), ordinal("index_ordinal"), ordinal("ordinal"), text("column_name"), {column: "descending", kind: catalogBool}, {column: "included", kind: catalogBool}}},
		catalogProcedures:          {name: "procedures", identity: []catalogField{ordinal("ordinal")}, fields: catalogRecordFields(reflect.TypeOf(ProcedureDescription{}), nil)},
	}
	for i := range relations {
		relation := &relations[i]
		relation.jsonKeys = make([]string, len(relation.fields))
		for j, field := range relation.fields {
			relation.jsonKeys[j] = string(marshalCatalogValue(field.key)) + ":"
		}
		relation.layout = make([]catalogField, 0, 1+len(relation.identity)+len(relation.fields))
		relation.layout = append(relation.layout, catalogField{column: "schema_name", kind: catalogText})
		relation.layout = append(relation.layout, relation.identity...)
		relation.layout = append(relation.layout, relation.fields...)
	}
	return relations
}()

// catalogRecordFields lists the JSON keys encoding/json writes for record,
// with the same embedding and shadowing rules. Fields named in children are
// stored in their own relation.
func catalogRecordFields(record reflect.Type, kinds map[string]catalogKind, children ...string) []catalogField {
	skip := make(map[string]bool, len(children))
	for _, child := range children {
		skip[child] = true
	}
	var result []catalogField
	seen := make(map[string]bool)
	var visit func(reflect.Type, []int)
	visit = func(record reflect.Type, prefix []int) {
		type embeddedRecord struct {
			typ   reflect.Type
			index []int
		}
		var nested []embeddedRecord
		for i := 0; i < record.NumField(); i++ {
			field := record.Field(i)
			index := append(append([]int(nil), prefix...), i)
			tag := field.Tag.Get("json")
			name, _, _ := strings.Cut(tag, ",")
			if tag == "-" {
				continue
			}
			if field.Anonymous && name == "" {
				embeddedType := field.Type
				if embeddedType.Kind() == reflect.Pointer {
					embeddedType = embeddedType.Elem()
				}
				if embeddedType.Kind() == reflect.Struct {
					nested = append(nested, embeddedRecord{embeddedType, index})
					continue
				}
			}
			if !field.IsExported() {
				continue
			}
			if name == "" {
				name = field.Name
			}
			if seen[name] {
				continue
			}
			seen[name] = true
			if skip[name] {
				continue
			}
			kind, overridden := kinds[name]
			if !overridden {
				kind = catalogKindOf(field.Type)
			}
			result = append(result, catalogField{key: name, column: catalogColumnName(name), kind: kind, index: index, omitEmpty: strings.Contains(tag, ",omitempty")})
		}
		// encoding/json gives shallower fields precedence over embedded ones.
		for _, embedded := range nested {
			visit(embedded.typ, embedded.index)
		}
	}
	visit(record, nil)
	return result
}

var scmerType = reflect.TypeOf(scm.Scmer{})

func catalogKindOf(typ reflect.Type) catalogKind {
	if typ == scmerType {
		return catalogJSON
	}
	if _, custom := reflect.New(typ).Interface().(json.Marshaler); custom {
		// Enumerations such as TriggerTiming encode as names: keep them text.
		if encoded, err := json.Marshal(reflect.New(typ).Interface()); err == nil && len(encoded) > 0 && encoded[0] == '"' {
			return catalogText
		}
		return catalogJSON
	}
	switch typ.Kind() {
	case reflect.String:
		return catalogText
	case reflect.Bool:
		return catalogBool
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return catalogInt
	case reflect.Float32, reflect.Float64:
		return catalogFloat
	case reflect.Slice:
		switch kind := catalogKindOf(typ.Elem()); kind {
		case catalogText, catalogBool, catalogInt, catalogFloat:
			return catalogList
		}
	}
	return catalogJSON
}

// catalogColumnName turns JSON keys such as "PersistencyMode" or
// "Auto_increment" into snake_case SQL identifiers.
func catalogColumnName(key string) string {
	var b strings.Builder
	runes := []rune(key)
	for i, r := range runes {
		if unicode.IsUpper(r) && i > 0 && runes[i-1] != '_' {
			previousLower := unicode.IsLower(runes[i-1]) || unicode.IsDigit(runes[i-1])
			nextLower := i+1 < len(runes) && unicode.IsLower(runes[i+1])
			if previousLower || (unicode.IsUpper(runes[i-1]) && nextLower) {
				b.WriteByte('_')
			}
		}
		b.WriteRune(unicode.ToLower(r))
	}
	return b.String()
}

// catalogCell decodes one JSON value into the cell representation of kind.
// JSON null and absent keys are NULL.
func catalogCell(kind catalogKind, raw json.RawMessage) scm.Scmer {
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return scm.NewNil()
	}
	switch kind {
	case catalogText:
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			panic(err)
		}
		return scm.NewString(value)
	case catalogInt:
		var value json.Number
		if err := json.Unmarshal(raw, &value); err != nil {
			panic(err)
		}
		n, err := value.Int64()
		if err != nil {
			panic(err)
		}
		return scm.NewInt(n)
	case catalogBool:
		var value bool
		if err := json.Unmarshal(raw, &value); err != nil {
			panic(err)
		}
		return scm.NewBool(value)
	case catalogFloat:
		var value float64
		if err := json.Unmarshal(raw, &value); err != nil {
			panic(err)
		}
		return scm.NewFloat(value)
	case catalogList:
		var items []json.RawMessage
		if err := json.Unmarshal(raw, &items); err != nil {
			panic(err)
		}
		values := make([]scm.Scmer, len(items))
		for i, item := range items {
			var value any
			decoder := json.NewDecoder(bytes.NewReader(item))
			decoder.UseNumber()
			if err := decoder.Decode(&value); err != nil {
				panic(err)
			}
			values[i] = scm.TransformFromJSON(value)
		}
		return scm.NewSlice(values)
	}
	return scm.NewString(string(raw))
}

// Append the same JSON array to snapshot cells and canonical row keys.
// Integer dimensions use the decimal encoding of Scmer.MarshalJSON directly.
func appendCatalogList(dst []byte, items []scm.Scmer) []byte {
	dst = append(dst, '[')
	for i, item := range items {
		if i != 0 {
			dst = append(dst, ',')
		}
		if item.IsInt() {
			dst = strconv.AppendInt(dst, item.Int(), 10)
			continue
		}
		encoded, err := item.MarshalJSON()
		if err != nil {
			panic(err)
		}
		dst = append(dst, encoded...)
	}
	return append(dst, ']')
}

// catalogRaw is the inverse of catalogCell. It encodes by the field kind, not
// by the storage representation a column happened to compress into.
func catalogRaw(kind catalogKind, cell scm.Scmer) json.RawMessage {
	if cell.IsNil() {
		return nil
	}
	var value any
	switch kind {
	case catalogText:
		value = cell.String()
	case catalogInt:
		return strconv.AppendInt(nil, cell.Int(), 10)
	case catalogBool:
		if scm.ToBool(cell) {
			return json.RawMessage("true")
		}
		return json.RawMessage("false")
	case catalogFloat:
		value = cell.Float()
	case catalogList:
		return appendCatalogList(nil, cell.Slice())
	default:
		return json.RawMessage(cell.String())
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return encoded
}

// catalogRows holds one database's rows of every relation, in canonical order.
// Only original-T row versions can carry a pending CHECK state. Accepted
// catalog roots require both flags false; the legacy CHECK codec stays intact.
type catalogCheckRecord struct {
	*checkDeclaration
	Disabled   bool `json:"disabled"`
	NotTrusted bool `json:"not_trusted"`
}

type catalogRows [catalogRelationCount][][]scm.Scmer

func (rows *catalogRows) add(relation catalogRelationID, schema string, identity []scm.Scmer, record map[string]json.RawMessage) {
	r := &catalogRelations[relation]
	row := make([]scm.Scmer, 0, 1+len(r.identity)+len(r.fields))
	row = append(row, scm.NewString(schema))
	row = append(row, identity...)
	for _, field := range r.fields {
		row = append(row, catalogCell(field.kind, record[field.key]))
	}
	rows[relation] = append(rows[relation], row)
}

// Native DDL proposals encode scalar fields directly. Only complex cells use
// their existing JSON codec; importing an old schema remains a separate path.
func catalogFieldValue(field catalogField, record reflect.Value) scm.Scmer {
	value := record
	for _, index := range field.index {
		if value.Kind() == reflect.Pointer {
			if value.IsNil() {
				return scm.NewNil()
			}
			value = value.Elem()
		}
		value = value.Field(index)
	}
	if field.omitEmpty {
		switch value.Kind() {
		case reflect.Array, reflect.Map, reflect.Slice, reflect.String:
			if value.Len() == 0 {
				return scm.NewNil()
			}
		case reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
			reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
			reflect.Float32, reflect.Float64, reflect.Pointer, reflect.Interface:
			if value.IsZero() {
				return scm.NewNil()
			}
		}
	}
	switch {
	case field.kind == catalogText && value.Kind() == reflect.String:
		return scm.NewString(value.String())
	case field.kind == catalogInt && value.Kind() >= reflect.Int && value.Kind() <= reflect.Int64:
		return scm.NewInt(value.Int())
	case field.kind == catalogBool && value.Kind() == reflect.Bool:
		return scm.NewBool(value.Bool())
	case field.kind == catalogFloat && (value.Kind() == reflect.Float32 || value.Kind() == reflect.Float64):
		return scm.NewFloat(value.Float())
	}
	if _, custom := reflect.New(value.Type()).Interface().(json.Marshaler); custom {
		copy := reflect.New(value.Type())
		copy.Elem().Set(value)
		return catalogCell(field.kind, marshalCatalogValue(copy.Interface()))
	}
	return catalogCell(field.kind, marshalCatalogValue(value.Interface()))
}

func (rows *catalogRows) addRecord(relation catalogRelationID, schema string, identity []scm.Scmer, record any) {
	r := &catalogRelations[relation]
	row := append([]scm.Scmer{scm.NewString(schema)}, identity...)
	value := reflect.ValueOf(record)
	for _, field := range r.fields {
		row = append(row, catalogFieldValue(field, value))
	}
	rows[relation] = append(rows[relation], row)
}

func catalogRowsFromTable(t *table, transactions ...*TxContext) (rows catalogRows) {
	definition := t.persistedDeclaration()
	if len(transactions) != 0 && transactions[0] != nil {
		if branch := transactions[0].schemaAllocator(t); branch != nil {
			definition.Allocator = branch.state.Load()
			definition.AutoIncrement = definition.Allocator.High
		}
	}
	schema, owner := t.schema.Name, scm.NewString(t.Name)
	rows.addRecord(catalogTables, schema, nil, definition)
	identity := func(i int) []scm.Scmer { return []scm.Scmer{owner, scm.NewInt(int64(i))} }
	for _, column := range definition.Columns {
		if column.RuntimeOnly {
			continue
		}
		rows.addRecord(catalogColumns, schema, identity(len(rows[catalogColumns])), column)
	}
	for i, key := range definition.Unique {
		rows.addRecord(catalogKeys, schema, identity(i), key)
		for j, column := range key.Cols {
			rows.add(catalogKeyColumns, schema, []scm.Scmer{owner, scm.NewInt(int64(i)), scm.NewInt(int64(j)), scm.NewString(column)}, nil)
		}
	}
	for i, key := range definition.Foreign {
		rows.addRecord(catalogForeignKeys, schema, identity(i), key)
		for j := 0; j < max(len(key.Cols1), len(key.Cols2)); j++ {
			local, remote := scm.NewNil(), scm.NewNil()
			if j < len(key.Cols1) {
				local = scm.NewString(key.Cols1[j])
			}
			if j < len(key.Cols2) {
				remote = scm.NewString(key.Cols2[j])
			}
			rows.add(catalogForeignKeyColumns, schema, []scm.Scmer{owner, scm.NewInt(int64(i)), scm.NewInt(int64(j)), local, remote}, nil)
		}
	}
	var checkStates map[*checkDeclaration]schemaCheckState
	if len(transactions) != 0 && transactions[0] != nil {
		checkStates = transactions[0].schemaCheckStates(t)
	}
	for i, check := range definition.Checks {
		record := catalogCheckRecord{checkDeclaration: check}
		if state, present := checkStates[check]; present {
			record.Disabled, record.NotTrusted = !state.enabled, !state.trusted
		}
		rows.addRecord(catalogChecks, schema, identity(i), record)
	}
	for i, index := range t.LogicalIndexes {
		rows.addRecord(catalogLogicalIndexes, schema, identity(i), index)
		for j, name := range index.Columns {
			descending := j < len(index.Descending) && index.Descending[j]
			rows.add(catalogLogicalIndexColumns, schema, []scm.Scmer{owner, scm.NewInt(int64(i)), scm.NewInt(int64(j)), scm.NewString(name), scm.NewBool(descending), scm.NewBool(false)}, nil)
		}
		for j, name := range index.Included {
			rows.add(catalogLogicalIndexColumns, schema, []scm.Scmer{owner, scm.NewInt(int64(i)), scm.NewInt(int64(j)), scm.NewString(name), scm.NewBool(false), scm.NewBool(true)}, nil)
		}
	}
	for _, trigger := range definition.Triggers {
		if trigger.cacheTarget != nil || trigger.Acquire != nil || restoredTriggerRequiresRuntimeTarget(trigger.Name) || trigger.nativeRecipe.runtimeOnly() {
			continue
		}
		// Trigger persistence chooses source or compiled code and restores its
		// lifecycle pin. Keep that existing codec at this record boundary.
		var record map[string]json.RawMessage
		if err := json.Unmarshal(marshalCatalogValue(trigger), &record); err != nil {
			panic(err)
		}
		rows.add(catalogTriggers, schema, identity(len(rows[catalogTriggers])), record)
	}
	return rows
}

type catalogDocument struct {
	Name           string                     `json:"name"`
	Incarnation    string                     `json:"incarnation,omitempty"`
	CatalogVersion uint64                     `json:"catalog_version,omitempty"`
	Tables         map[string]json.RawMessage `json:"tables"`
	Procedures     []json.RawMessage          `json:"procedures,omitempty"`
}

func decodeCatalogRecords(raw json.RawMessage) []map[string]json.RawMessage {
	var records []map[string]json.RawMessage
	if len(raw) != 0 {
		if err := json.Unmarshal(raw, &records); err != nil {
			panic(err)
		}
	}
	return records
}

func decodeCatalogStrings(raw json.RawMessage) []string {
	var values []string
	if len(raw) != 0 {
		if err := json.Unmarshal(raw, &values); err != nil {
			panic(err)
		}
	}
	return values
}

// catalogRowsFromDocument splits a legacy schema.json document into rows.
func catalogRowsFromDocument(document []byte) (rows catalogRows) {
	var doc catalogDocument
	if err := json.Unmarshal(document, &doc); err != nil {
		panic(err)
	}
	schema := doc.Name
	var declaration map[string]json.RawMessage
	if doc.Incarnation != "" {
		declaration = map[string]json.RawMessage{"incarnation": marshalCatalogValue(doc.Incarnation)}
	}
	if declaration == nil {
		declaration = make(map[string]json.RawMessage)
	}
	if doc.CatalogVersion != 0 {
		declaration["catalog_version"] = marshalCatalogValue(doc.CatalogVersion)
	}
	rows.add(catalogDatabases, schema, nil, declaration)
	names := make([]string, 0, len(doc.Tables))
	for name := range doc.Tables {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		var record map[string]json.RawMessage
		if err := json.Unmarshal(doc.Tables[name], &record); err != nil {
			panic(err)
		}
		if record["Name"] == nil {
			record["Name"], _ = json.Marshal(name)
		}
		storage, visible := catalogNativeNameParts(record["Name"])
		if storage != name {
			panic("catalog table name does not match its physical directory")
		}
		record["storage_name"], record["visible_name"] = marshalCatalogValue(storage), marshalCatalogValue(visible)
		rows.add(catalogTables, schema, nil, record)
		owner := scm.NewString(name)
		for i, column := range decodeCatalogRecords(record["Columns"]) {
			storage, visible := catalogNativeNameParts(column["Name"])
			column["storage_name"], column["visible_name"] = marshalCatalogValue(storage), marshalCatalogValue(visible)
			rows.add(catalogColumns, schema, []scm.Scmer{owner, scm.NewInt(int64(i))}, column)
		}
		for i, key := range decodeCatalogRecords(record["Unique"]) {
			rows.add(catalogKeys, schema, []scm.Scmer{owner, scm.NewInt(int64(i))}, key)
			for j, column := range decodeCatalogStrings(key["Cols"]) {
				rows.add(catalogKeyColumns, schema, []scm.Scmer{owner, scm.NewInt(int64(i)), scm.NewInt(int64(j)), scm.NewString(column)}, nil)
			}
		}
		for i, record := range decodeCatalogRecords(record["Foreign"]) {
			// Decode the complete native wire contract before projecting typed
			// catalog fields. Disabled enforcement carries a required string
			// discriminator on the wire, not a string-valued SQL update mode.
			var key foreignKey
			if err := json.Unmarshal(marshalCatalogValue(record), &key); err != nil {
				panic(err)
			}
			rows.addRecord(catalogForeignKeys, schema, []scm.Scmer{owner, scm.NewInt(int64(i))}, key)
			local, remote := key.Cols1, key.Cols2
			for j := 0; j < max(len(local), len(remote)); j++ {
				column1, column2 := scm.NewNil(), scm.NewNil()
				if j < len(local) {
					column1 = scm.NewString(local[j])
				}
				if j < len(remote) {
					column2 = scm.NewString(remote[j])
				}
				rows.add(catalogForeignKeyColumns, schema, []scm.Scmer{owner, scm.NewInt(int64(i)), scm.NewInt(int64(j)), column1, column2}, nil)
			}
		}
		for i, check := range decodeCatalogRecords(record["Checks"]) {
			check["disabled"], check["not_trusted"] = json.RawMessage("false"), json.RawMessage("false")
			rows.add(catalogChecks, schema, []scm.Scmer{owner, scm.NewInt(int64(i))}, check)
		}
		var binding tableNameBinding
		if raw := bytes.TrimSpace(record["Name"]); len(raw) > 0 && raw[0] == '{' {
			if err := json.Unmarshal(raw, &binding); err != nil {
				panic(err)
			}
		}
		for i, index := range binding.Indexes {
			rows.addRecord(catalogLogicalIndexes, schema, []scm.Scmer{owner, scm.NewInt(int64(i))}, index)
			for j, name := range index.Columns {
				descending := j < len(index.Descending) && index.Descending[j]
				rows.add(catalogLogicalIndexColumns, schema, []scm.Scmer{owner, scm.NewInt(int64(i)), scm.NewInt(int64(j)), scm.NewString(name), scm.NewBool(descending), scm.NewBool(false)}, nil)
			}
			for j, name := range index.Included {
				rows.add(catalogLogicalIndexColumns, schema, []scm.Scmer{owner, scm.NewInt(int64(i)), scm.NewInt(int64(j)), scm.NewString(name), scm.NewBool(false), scm.NewBool(true)}, nil)
			}
		}
		for i, trigger := range decodeCatalogRecords(record["Triggers"]) {
			rows.add(catalogTriggers, schema, []scm.Scmer{owner, scm.NewInt(int64(i))}, trigger)
		}
	}
	for i, procedure := range doc.Procedures {
		var record map[string]json.RawMessage
		if err := json.Unmarshal(procedure, &record); err != nil {
			panic(err)
		}
		rows.add(catalogProcedures, schema, []scm.Scmer{scm.NewInt(int64(i))}, record)
	}
	return rows
}

// catalogNativeNameParts preserves physical coordinates independently of their
// visible spelling. Full descriptor decoding retains the version/type proof.
func catalogNativeNameParts(raw json.RawMessage) (string, string) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		panic("catalog declaration has no native name")
	}
	if raw[0] == '"' {
		var name string
		if err := json.Unmarshal(raw, &name); err != nil {
			panic(err)
		}
		return name, name
	}
	var binding struct {
		Version int    `json:"version"`
		Storage string `json:"storage"`
		Visible string `json:"visible"`
	}
	if err := json.Unmarshal(raw, &binding); err != nil {
		panic(err)
	}
	if binding.Version < 1 || binding.Version > 3 || binding.Storage == "" || binding.Visible == "" {
		panic("invalid required catalog name binding")
	}
	return binding.Storage, binding.Visible
}

// catalogRecord rebuilds the JSON record of one row.
type catalogJSONEncoder struct {
	strings map[string]json.RawMessage
	json    map[string]json.RawMessage
	values  map[catalogEncodedCell]json.RawMessage
	row     []json.RawMessage
}

type catalogEncodedCell struct {
	kind  catalogKind
	value scm.Scmer
}

func (encoder *catalogJSONEncoder) string(value string) json.RawMessage {
	if raw, present := encoder.strings[value]; present {
		return raw
	}
	raw := marshalCatalogValue(value)
	encoder.strings[value] = raw
	return raw
}

func (encoder *catalogJSONEncoder) cell(kind catalogKind, value scm.Scmer) json.RawMessage {
	if value.IsNil() {
		return nil
	}
	if kind == catalogText {
		return encoder.string(value.String())
	}
	if kind == catalogJSON {
		text := value.String()
		if raw, present := encoder.json[text]; present {
			return raw
		}
		if encoder.json == nil {
			encoder.json = make(map[string]json.RawMessage)
		}
		raw := json.RawMessage(text)
		encoder.json[text] = raw
		return raw
	}
	if kind != catalogFloat && kind != catalogList {
		return catalogRaw(kind, value)
	}
	key := catalogEncodedCell{kind, value}
	if raw, present := encoder.values[key]; present {
		return raw
	}
	if encoder.values == nil {
		encoder.values = make(map[catalogEncodedCell]json.RawMessage)
	}
	raw := catalogRaw(kind, value)
	encoder.values[key] = raw
	return raw
}

func (encoder *catalogJSONEncoder) record(relation catalogRelationID, row []scm.Scmer) map[string]json.RawMessage {
	r := &catalogRelations[relation]
	record := make(map[string]json.RawMessage, len(r.fields))
	offset := 1 + len(r.identity)
	for i, field := range r.fields {
		if raw := encoder.cell(field.kind, row[offset+i]); raw != nil {
			record[field.key] = raw
		}
	}
	return record
}

// catalogForeignWireRecord exports already typed native catalog cells through
// the authoritative whole-record foreign-key codec. The alias decodes native
// numeric modes and state bits, not an untrusted wire declaration. Callers at
// untrusted row admission propagate the codec error before publication.
func catalogForeignWireRecord(record map[string]json.RawMessage) (map[string]json.RawMessage, error) {
	type nativeFields foreignKey
	var fields nativeFields
	if err := json.Unmarshal(marshalCatalogValue(record), &fields); err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(foreignKey(fields))
	if err != nil {
		return nil, err
	}
	var wire map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &wire); err != nil {
		return nil, err
	}
	return wire, nil
}

func catalogOrdinal(row []scm.Scmer, column int) int {
	return int(scm.ToInt(row[column]))
}

func marshalCatalogValue(value any) json.RawMessage {
	encoded, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return encoded
}

// Each cell is already encoded JSON. Compose those values without sending
// every enclosing record through encoding/json again. This keeps the legacy
// export from repeatedly validating and escaping strings and code cells.
func (encoder *catalogJSONEncoder) appendRecord(dst []byte, record map[string]json.RawMessage) []byte {
	if record == nil {
		return append(dst, "null"...)
	}
	keys := make([]string, 0, len(record))
	size := 2
	for key, value := range record {
		keys = append(keys, key)
		size += len(encoder.string(key)) + 2 + len(value)
		if len(value) == 0 {
			size += 4 // null
		}
	}
	sort.Strings(keys)
	dst = slices.Grow(dst, size)
	dst = append(dst, '{')
	for i, key := range keys {
		if i != 0 {
			dst = append(dst, ',')
		}
		dst = append(dst, encoder.string(key)...)
		dst = append(dst, ':')
		if value := record[key]; len(value) != 0 {
			dst = append(dst, value...)
		} else {
			dst = append(dst, "null"...)
		}
	}
	return append(dst, '}')
}

func (encoder *catalogJSONEncoder) records(records []map[string]json.RawMessage) json.RawMessage {
	if records == nil {
		return json.RawMessage("null")
	}
	result := []byte{'['}
	for i, record := range records {
		if i != 0 {
			result = append(result, ',')
		}
		result = encoder.appendRecord(result, record)
	}
	return append(result, ']')
}

func (encoder *catalogJSONEncoder) appendRow(relation catalogRelationID, row []scm.Scmer) json.RawMessage {
	r := &catalogRelations[relation]
	offset := 1 + len(r.identity)
	values := encoder.row
	if cap(values) < len(r.fields) {
		values = make([]json.RawMessage, len(r.fields))
	} else {
		values = values[:len(r.fields)]
	}
	encoder.row = values
	size := 2
	for i, field := range r.fields {
		raw := encoder.cell(field.kind, row[offset+i])
		values[i] = raw
		if raw != nil {
			size += len(r.jsonKeys[i]) + 1 + len(raw)
		}
	}
	result := make([]byte, 0, size)
	result = append(result, '{')
	for i, key := range r.jsonKeys {
		if raw := values[i]; raw != nil {
			if len(result) != 1 {
				result = append(result, ',')
			}
			result = append(result, key...)
			result = append(result, raw...)
		}
	}
	return append(result, '}')
}

func marshalCatalogRecords(records []json.RawMessage) json.RawMessage {
	if records == nil {
		return json.RawMessage("null")
	}
	size := 2 + len(records)
	for _, record := range records {
		if record == nil {
			panic("catalog misses a child record")
		}
		size += len(record)
	}
	result := make([]byte, 0, size)
	result = append(result, '[')
	for i, record := range records {
		if i != 0 {
			result = append(result, ',')
		}
		result = append(result, record...)
	}
	return append(result, ']')
}

// catalogRecordsFromRows is the inverse of catalogRowsFromDocument. Child
// records are placed by their ordinals, independent of row order.
func catalogRecordsFromRows(schema string, rows *catalogRows) catalogDocument {
	encoder := catalogJSONEncoder{strings: make(map[string]json.RawMessage)}
	type tableRecords struct {
		diagnosticRow *scm.Scmer // temporary input-vector token only, never a row value
		record        map[string]json.RawMessage
		children      [4][]map[string]json.RawMessage
		encoded       [4][]json.RawMessage
		keyCols       map[int][]string
		fkCols        map[int][2][]string
		checks        []map[string]json.RawMessage
		indexes       []map[string]json.RawMessage
		indexCols     map[int][2][]string
		indexDirs     map[int][]bool
	}
	tables := make(map[string]*tableRecords)
	lookup := func(name string) *tableRecords {
		entry := tables[name]
		if entry == nil {
			panic("catalog row references unknown table " + schema + "." + name)
		}
		return entry
	}
	for _, row := range rows[catalogTables] {
		record := encoder.record(catalogTables, row)
		name := catalogTableName(row)
		tables[name] = &tableRecords{diagnosticRow: &row[0], record: record, keyCols: map[int][]string{}, fkCols: map[int][2][]string{}, indexCols: map[int][2][]string{}, indexDirs: map[int][]bool{}}
	}
	place := func(list *[]map[string]json.RawMessage, ordinal int, record map[string]json.RawMessage) {
		for len(*list) <= ordinal {
			*list = append(*list, nil)
		}
		(*list)[ordinal] = record
	}
	children := []catalogRelationID{catalogColumns, catalogKeys, catalogForeignKeys, catalogTriggers}
	for slot, relation := range children {
		for _, row := range rows[relation] {
			entry := lookup(row[1].String())
			if slot == 0 || slot == 3 {
				ordinal := catalogOrdinal(row, 2)
				for len(entry.encoded[slot]) <= ordinal {
					entry.encoded[slot] = append(entry.encoded[slot], nil)
				}
				entry.encoded[slot][ordinal] = encoder.appendRow(relation, row)
			} else {
				place(&entry.children[slot], catalogOrdinal(row, 2), encoder.record(relation, row))
			}
		}
	}
	setList := func(cols []string, ordinal int, value string) []string {
		for len(cols) <= ordinal {
			cols = append(cols, "")
		}
		cols[ordinal] = value
		return cols
	}
	for _, row := range rows[catalogKeyColumns] {
		entry := lookup(row[1].String())
		key := catalogOrdinal(row, 2)
		entry.keyCols[key] = setList(entry.keyCols[key], catalogOrdinal(row, 3), row[4].String())
	}
	for _, row := range rows[catalogForeignKeyColumns] {
		entry := lookup(row[1].String())
		key, ordinal := catalogOrdinal(row, 2), catalogOrdinal(row, 3)
		pair := entry.fkCols[key]
		if !row[4].IsNil() {
			pair[0] = setList(pair[0], ordinal, row[4].String())
		}
		if !row[5].IsNil() {
			pair[1] = setList(pair[1], ordinal, row[5].String())
		}
		entry.fkCols[key] = pair
	}
	for _, row := range rows[catalogChecks] {
		entry := lookup(row[1].String())
		place(&entry.checks, catalogOrdinal(row, 2), encoder.record(catalogChecks, row))
	}
	for _, row := range rows[catalogLogicalIndexes] {
		entry := lookup(row[1].String())
		place(&entry.indexes, catalogOrdinal(row, 2), encoder.record(catalogLogicalIndexes, row))
	}
	for _, row := range rows[catalogLogicalIndexColumns] {
		entry := lookup(row[1].String())
		index, ordinal := catalogOrdinal(row, 2), catalogOrdinal(row, 3)
		pair := entry.indexCols[index]
		if scm.ToBool(row[6]) {
			pair[1] = setList(pair[1], ordinal, row[4].String())
		} else {
			pair[0] = setList(pair[0], ordinal, row[4].String())
			dirs := entry.indexDirs[index]
			for len(dirs) <= ordinal {
				dirs = append(dirs, false)
			}
			dirs[ordinal] = scm.ToBool(row[5])
			entry.indexDirs[index] = dirs
		}
		entry.indexCols[index] = pair
	}
	childKeys := []string{"Columns", "Unique", "Foreign", "Triggers"}
	doc := catalogDocument{Name: schema, Tables: make(map[string]json.RawMessage, len(tables))}
	if len(rows[catalogDatabases]) == 1 {
		record := encoder.record(catalogDatabases, rows[catalogDatabases][0])
		if raw := record["catalog_version"]; len(raw) != 0 {
			if err := json.Unmarshal(raw, &doc.CatalogVersion); err != nil {
				panic(err)
			}
		}
		if raw := record["incarnation"]; len(raw) != 0 {
			if err := json.Unmarshal(raw, &doc.Incarnation); err != nil {
				panic(err)
			}
		}
	}
	for name, entry := range tables {
		entry.record["Checks"] = encoder.records(entry.checks)
		for i, index := range entry.indexes {
			if index == nil {
				panic("catalog logical index ordinal is missing")
			}
			index["columns"], index["included"], index["descending"] = marshalCatalogValue(entry.indexCols[i][0]), marshalCatalogValue(entry.indexCols[i][1]), marshalCatalogValue(entry.indexDirs[i])
		}
		var indexes []logicalIndexDeclaration
		if entry.indexes != nil {
			if err := json.Unmarshal(encoder.records(entry.indexes), &indexes); err != nil {
				panic(err)
			}
		}
		storage, visible := catalogNativeNameParts(entry.record["Name"])
		if storage != name {
			diagnosticCatalogNameDirectory("catalog_records", entry.diagnosticRow, entry.record, storage, visible, name)
			panic("catalog native name binding changed its physical directory")
		}
		entry.record["Name"] = marshalCatalogValue(tableNameBinding{Version: 3, Storage: storage, Visible: visible, Indexes: indexes})
		for i, key := range entry.children[1] {
			if key != nil {
				key["Cols"] = marshalCatalogValue(entry.keyCols[i])
			}
		}
		for i, key := range entry.children[2] {
			if key != nil {
				pair := entry.fkCols[i]
				key["Cols1"], key["Cols2"] = marshalCatalogValue(pair[0]), marshalCatalogValue(pair[1])
				encoded, err := catalogForeignWireRecord(key)
				if err != nil {
					panic(err)
				}
				entry.children[2][i] = encoded
			}
		}
		for slot, key := range childKeys {
			if slot == 0 || slot == 3 {
				entry.record[key] = marshalCatalogRecords(entry.encoded[slot])
				continue
			}
			for i, child := range entry.children[slot] {
				if child == nil {
					panic(fmt.Sprintf("catalog of %s.%s misses %s record %d", schema, name, key, i))
				}
			}
			entry.record[key] = encoder.records(entry.children[slot])
		}
		doc.Tables[name] = encoder.appendRecord(nil, entry.record)
	}
	procedures := make([]map[string]json.RawMessage, 0)
	for _, row := range rows[catalogProcedures] {
		place(&procedures, catalogOrdinal(row, 1), encoder.record(catalogProcedures, row))
	}
	for _, procedure := range procedures {
		if procedure == nil {
			panic("catalog of " + schema + " misses a procedure record")
		}
		doc.Procedures = append(doc.Procedures, encoder.appendRecord(nil, procedure))
	}
	return doc
}

func catalogDocumentFromRows(schema string, rows *catalogRows) []byte {
	doc := catalogRecordsFromRows(schema, rows)
	encoder := catalogJSONEncoder{strings: make(map[string]json.RawMessage)}
	document := map[string]json.RawMessage{
		"name":   marshalCatalogValue(doc.Name),
		"tables": encoder.appendRecord(nil, doc.Tables),
	}
	if doc.CatalogVersion != 0 {
		document["catalog_version"] = marshalCatalogValue(doc.CatalogVersion)
	}
	if doc.Incarnation != "" {
		document["incarnation"] = marshalCatalogValue(doc.Incarnation)
	}
	if len(doc.Procedures) != 0 {
		result := []byte{'['}
		for i, procedure := range doc.Procedures {
			if i != 0 {
				result = append(result, ',')
			}
			result = append(result, procedure...)
		}
		document["procedures"] = append(result, ']')
	}
	return encoder.appendRecord(nil, document)
}
