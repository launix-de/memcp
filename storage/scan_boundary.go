/*
Copyright (C) 2026  Carl-Philip Hänsch

	This program is free software: you can redistribute it and/or modify
	it under the terms of the GNU General Public License as published by
	the Free Software Foundation, either version 3 of the License, or
	(at your option) any later version.

	This program is distributed in the hope that it will be useful,
	but WITHOUT ANY WARRANTY; without even the implied warranty of
	MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
	GNU General Public License for more details.

	You should have received a copy of the GNU General Public License
	along with this program.  If not, see <https://www.gnu.org/licenses/>.
*/
package storage

import "fmt"
import "unsafe"
import "strings"
import "encoding/json"

import "github.com/launix-de/memcp/scm"

// TagScanBoundary identifies immutable physical scan constraints. Boundary
// objects belong to the cached plan; invocation-specific data stays in the
// adjacent values array.
const TagScanBoundary = 103

// ScanBoundary is the immutable, Scheme-visible description of one physical
// access dimension. Slots address the scan's flat runtime values array. A
// negative slot means unbounded; slots <= -2 address a scan_batch input column.
// Implementations must be immutable because cached plans share them across
// concurrent executions.
type ScanBoundary interface {
	ColumnName() string
	Analyzer() IndexAnalyzer
	LowerSlot() int
	UpperSlot() int
	LowerInclusive() bool
	UpperInclusive() bool
	Collation() string
	NullSafe() bool
	MapperSlot() int
	MapColumns() []string
	Order() func(...scm.Scmer) scm.Scmer
	OrderMetadata() string
	Mandatory() bool
}

// A strict comparison is an explicit producer fact. Legacy ScanBoundary
// implementations do not implement this optional interface and retain their
// original candidate/ordering domain.
type strictComparisonBoundary interface {
	StrictComparison() bool
}

const strictComparisonBoundaryRole = "strict-comparison-v1"

type scanBoundarySpec struct {
	column           string
	analyzer         IndexAnalyzer
	lowerSlot        int
	upperSlot        int
	lowerInclusive   bool
	upperInclusive   bool
	collation        string
	nullSafe         bool
	mapperSlot       int
	mapColumns       []string
	order            func(...scm.Scmer) scm.Scmer
	orderMetadata    string
	mandatory        bool
	strictComparison bool
}

func (b *scanBoundarySpec) ColumnName() string                  { return b.column }
func (b *scanBoundarySpec) Analyzer() IndexAnalyzer             { return b.analyzer }
func (b *scanBoundarySpec) LowerSlot() int                      { return b.lowerSlot }
func (b *scanBoundarySpec) UpperSlot() int                      { return b.upperSlot }
func (b *scanBoundarySpec) LowerInclusive() bool                { return b.lowerInclusive }
func (b *scanBoundarySpec) UpperInclusive() bool                { return b.upperInclusive }
func (b *scanBoundarySpec) Collation() string                   { return b.collation }
func (b *scanBoundarySpec) NullSafe() bool                      { return b.nullSafe }
func (b *scanBoundarySpec) MapperSlot() int                     { return b.mapperSlot }
func (b *scanBoundarySpec) MapColumns() []string                { return b.mapColumns }
func (b *scanBoundarySpec) Order() func(...scm.Scmer) scm.Scmer { return b.order }
func (b *scanBoundarySpec) OrderMetadata() string               { return b.orderMetadata }
func (b *scanBoundarySpec) Mandatory() bool                     { return b.mandatory }
func (b *scanBoundarySpec) StrictComparison() bool              { return b.strictComparison }

// scanBoundaryBox keeps the extensible interface behind one custom SCM tag.
// The box is allocated once while constructing a cached plan, never while a
// scan is executing.
type scanBoundaryBox struct {
	column           string
	analyzer         IndexAnalyzer
	lowerSlot        int
	upperSlot        int
	lowerInclusive   bool
	upperInclusive   bool
	collation        string
	nullSafe         bool
	mapperSlot       int
	mapColumns       []string
	order            func(...scm.Scmer) scm.Scmer
	orderMetadata    string
	mandatory        bool
	strictComparison bool
}

func (b *scanBoundaryBox) ColumnName() string                  { return b.column }
func (b *scanBoundaryBox) Analyzer() IndexAnalyzer             { return b.analyzer }
func (b *scanBoundaryBox) LowerSlot() int                      { return b.lowerSlot }
func (b *scanBoundaryBox) UpperSlot() int                      { return b.upperSlot }
func (b *scanBoundaryBox) LowerInclusive() bool                { return b.lowerInclusive }
func (b *scanBoundaryBox) UpperInclusive() bool                { return b.upperInclusive }
func (b *scanBoundaryBox) Collation() string                   { return b.collation }
func (b *scanBoundaryBox) NullSafe() bool                      { return b.nullSafe }
func (b *scanBoundaryBox) MapperSlot() int                     { return b.mapperSlot }
func (b *scanBoundaryBox) MapColumns() []string                { return b.mapColumns }
func (b *scanBoundaryBox) Order() func(...scm.Scmer) scm.Scmer { return b.order }
func (b *scanBoundaryBox) OrderMetadata() string               { return b.orderMetadata }
func (b *scanBoundaryBox) Mandatory() bool                     { return b.mandatory }
func (b *scanBoundaryBox) StrictComparison() bool              { return b.strictComparison }

func (*scanBoundaryBox) ClusterObjectType() string { return "scan-boundary" }

// Boundaries are immutable plan values. Reconstruct them once on the worker;
// adjacent invocation values and native reader/transaction rights stay separate.
func (boundary *scanBoundaryBox) Serialize(*scm.SerializationContext) (scm.Scmer, error) {
	order := scm.NewNil()
	if boundary.order != nil {
		var err error
		order, err = scanDirectionExpression(boundary.order)
		if err != nil {
			return scm.NewNil(), err
		}
	}
	columns := make([]scm.Scmer, len(boundary.mapColumns))
	for i, column := range boundary.mapColumns {
		columns[i] = scm.NewString(column)
	}
	constructor := "scan_boundary"
	if boundary.strictComparison {
		constructor = "scan_comparison_boundary"
	}
	return scm.NewSlice([]scm.Scmer{scm.NewSymbol(constructor),
		scm.NewString(boundary.analyzer.Kind()), scm.NewString(boundary.column),
		scm.NewInt(int64(boundary.lowerSlot)), scm.NewInt(int64(boundary.upperSlot)),
		scm.NewBool(boundary.lowerInclusive), scm.NewBool(boundary.upperInclusive),
		scm.NewString(boundary.collation), scm.NewBool(boundary.nullSafe),
		scm.NewInt(int64(boundary.mapperSlot)), scm.NewSlice([]scm.Scmer{scm.NewSymbol("quote"), scm.NewSlice(columns)}),
		order, scm.NewString(boundary.orderMetadata), scm.NewBool(boundary.mandatory),
	}), nil
}

func NewScanBoundaryScmer(boundary ScanBoundary) scm.Scmer {
	if boundary == nil || boundary.Analyzer() == nil {
		panic("scan boundary requires an analyzer")
	}
	box := &scanBoundaryBox{
		column: boundary.ColumnName(), analyzer: boundary.Analyzer(),
		lowerSlot: boundary.LowerSlot(), upperSlot: boundary.UpperSlot(),
		lowerInclusive: boundary.LowerInclusive(), upperInclusive: boundary.UpperInclusive(),
		collation: boundary.Collation(), nullSafe: boundary.NullSafe(), mapperSlot: boundary.MapperSlot(),
		mapColumns: boundary.MapColumns(), order: boundary.Order(), orderMetadata: boundary.OrderMetadata(),
		mandatory: boundary.Mandatory(),
	}
	if proof, ok := boundary.(strictComparisonBoundary); ok {
		box.strictComparison = proof.StrictComparison()
	}
	validateStrictComparisonBoundary(box)
	return scm.NewCustom(TagScanBoundary, unsafe.Pointer(box))
}

func validateStrictComparisonBoundary(box *scanBoundaryBox) {
	if box.strictComparison && (box.analyzer != RangeMatcher ||
		box.lowerSlot == -1 && box.upperSlot == -1) {
		panic("strict comparison boundary requires a native range and an operand slot")
	}
}

func ScanBoundaryFromScmer(value scm.Scmer) ScanBoundary {
	box := (*scanBoundaryBox)(value.Custom(TagScanBoundary))
	if box == nil || box.analyzer == nil {
		panic("invalid scan boundary")
	}
	return box
}

func scanBoundaryAnalyzer(kind string) IndexAnalyzer {
	switch kind {
	case "equal":
		return EqualMatcher
	case "range":
		return RangeMatcher
	case "like":
		return LikeMatcher
	case "in":
		return InMatcher
	case "recset":
		return RecSetMatcher
	default:
		panic("unknown scan boundary kind " + kind)
	}
}

func scanBoundaryString(pointer unsafe.Pointer) string {
	box := (*scanBoundaryBox)(pointer)
	constructor := "scan_boundary"
	if box.strictComparison {
		constructor = "scan_comparison_boundary"
	}
	// The historical eight-field constructor is lossless only for its exact
	// default extension fields. Rich boundaries retain their existing portable
	// constructor; discarding a mapper makes its logical name a physical column.
	if box.mapperSlot == -1 && len(box.mapColumns) == 0 && box.order == nil && box.orderMetadata == "" && !box.mandatory {
		return fmt.Sprintf("(%s %q %q %d %d %t %t %q %t)",
			constructor, box.analyzer.Kind(), box.column, box.lowerSlot, box.upperSlot,
			box.lowerInclusive, box.upperInclusive, box.collation, box.nullSafe)
	}
	expression, err := box.Serialize(nil)
	if err != nil {
		panic(err)
	}
	return scm.SerializeToString(expression, &scm.Globalenv)
}

func scanBoundaryJSONEncode(pointer unsafe.Pointer) any {
	box := (*scanBoundaryBox)(pointer)
	orderMetadata := box.orderMetadata
	if box.order != nil {
		collation, reverse, ok := scm.LookupCollate(box.order)
		if !ok {
			panic("non-collation ordered scan boundaries cannot be persisted")
		}
		direction := ":asc"
		if reverse {
			direction = ":desc"
		}
		persisted := collation + direction
		if orderMetadata != "" && orderMetadata != persisted {
			panic("ordered scan boundary metadata does not match its relation")
		}
		orderMetadata = persisted
	} else if orderMetadata != "" {
		panic("ordered scan boundary metadata has no relation")
	}
	mapColumns := box.mapColumns
	if mapColumns == nil {
		mapColumns = []string{}
	}
	items := []any{
		box.analyzer.Kind(), box.column, box.lowerSlot, box.upperSlot,
		box.lowerInclusive, box.upperInclusive, box.collation, box.nullSafe,
		box.mapperSlot, mapColumns, box.mandatory,
	}
	if box.strictComparison {
		return append(items, orderMetadata, strictComparisonBoundaryRole)
	}
	if orderMetadata == "" {
		return items
	}
	return append(items, orderMetadata)
}

func scanBoundaryOrderFromMetadata(metadata string) func(...scm.Scmer) scm.Scmer {
	separator := strings.LastIndexByte(metadata, ':')
	if separator <= 0 {
		return nil
	}
	direction := metadata[separator:]
	if direction != ":asc" && direction != ":desc" {
		return nil
	}
	value := scm.Collate(
		scm.NewString(metadata[:separator]), scm.NewBool(direction == ":desc"))
	return value.Func() // the collation factory already returns the native relation
}

func scanBoundaryJSONInt(value any) int {
	switch number := value.(type) {
	case json.Number:
		result, err := number.Int64()
		if err == nil {
			return int(result)
		}
	case float64:
		return int(number)
	case int:
		return number
	}
	panic("invalid persisted scan boundary slot")
}

// Only the new explicit role requires lossless slot metadata. Historical
// frames keep their existing decoder and coercion contract unchanged.
func strictScanBoundaryJSONInt(value any) int {
	result := scanBoundaryJSONInt(value)
	switch number := value.(type) {
	case json.Number:
		integer, err := number.Int64()
		if err != nil || int64(result) != integer {
			panic("invalid strict scan boundary slot")
		}
	case float64:
		if float64(result) != number {
			panic("invalid strict scan boundary slot")
		}
	}
	return result
}

func scanBoundaryJSONDecode(value any) unsafe.Pointer {
	items, ok := value.([]any)
	if !ok || (len(items) != 11 && len(items) != 12 && len(items) != 13) {
		panic("invalid persisted scan boundary")
	}
	kind, kindOK := items[0].(string)
	column, columnOK := items[1].(string)
	lowerInclusive, lowerOK := items[4].(bool)
	upperInclusive, upperOK := items[5].(bool)
	collation, collationOK := items[6].(string)
	nullSafe, nullSafeOK := items[7].(bool)
	mandatory, mandatoryOK := items[10].(bool)
	mapItems, mapOK := items[9].([]any)
	if !kindOK || !columnOK || !lowerOK || !upperOK || !collationOK || !nullSafeOK || !mandatoryOK || !mapOK {
		panic("invalid persisted scan boundary fields")
	}
	mapColumns := make([]string, len(mapItems))
	for i, item := range mapItems {
		column, ok := item.(string)
		if !ok {
			panic("invalid persisted scan boundary map column")
		}
		mapColumns[i] = column
	}
	strictComparison := false
	if len(items) == 13 {
		role, valid := items[12].(string)
		if !valid || role != strictComparisonBoundaryRole {
			panic("unknown persisted scan boundary role/version")
		}
		strictComparison = true
	}
	orderMetadata := ""
	var order func(...scm.Scmer) scm.Scmer
	if len(items) >= 12 {
		var metadataOK bool
		orderMetadata, metadataOK = items[11].(string)
		if !metadataOK {
			panic("invalid persisted scan boundary order metadata")
		}
		if orderMetadata != "" {
			order = scanBoundaryOrderFromMetadata(orderMetadata)
			if order == nil {
				panic("invalid persisted scan boundary order relation")
			}
		}
	}
	box := &scanBoundaryBox{
		column: column, analyzer: scanBoundaryAnalyzer(kind),
		lowerSlot: scanBoundaryJSONInt(items[2]), upperSlot: scanBoundaryJSONInt(items[3]),
		lowerInclusive: lowerInclusive, upperInclusive: upperInclusive,
		collation: collation, nullSafe: nullSafe,
		mapperSlot: scanBoundaryJSONInt(items[8]), mapColumns: mapColumns,
		order: order, orderMetadata: orderMetadata,
		mandatory: mandatory, strictComparison: strictComparison,
	}
	if strictComparison {
		box.lowerSlot, box.upperSlot = strictScanBoundaryJSONInt(items[2]), strictScanBoundaryJSONInt(items[3])
		box.mapperSlot = strictScanBoundaryJSONInt(items[8])
	}
	validateStrictComparisonBoundary(box)
	return unsafe.Pointer(box)
}

func registerScanBoundaryFormats() {
	scm.RegisterClusterValueExtractor(TagScanBoundary, func(value scm.Scmer) scm.ClusterObject {
		return (*scanBoundaryBox)(value.Custom(TagScanBoundary))
	})
	scm.CustomStringer[TagScanBoundary] = scanBoundaryString
	scm.CustomJSONCodecs[TagScanBoundary] = scm.CustomJSONCodec{
		Encode: scanBoundaryJSONEncode,
		Decode: scanBoundaryJSONDecode,
	}
}

func newScanBoundarySpec(column string, analyzer IndexAnalyzer, lowerSlot, upperSlot int,
	lowerInclusive, upperInclusive bool, collation string, nullSafe bool, mapperSlot int,
	mapColumns []string, order func(...scm.Scmer) scm.Scmer, orderMetadata string, mandatory bool,
) scm.Scmer {
	return NewScanBoundaryScmer(&scanBoundarySpec{
		column: column, analyzer: analyzer, lowerSlot: lowerSlot, upperSlot: upperSlot,
		lowerInclusive: lowerInclusive, upperInclusive: upperInclusive,
		collation: collation, nullSafe: nullSafe, mapperSlot: mapperSlot,
		mapColumns: mapColumns, order: order, orderMetadata: orderMetadata, mandatory: mandatory,
	})
}

func newExactScanAccessSchema(columns []string) []scm.Scmer {
	schema := make([]scm.Scmer, scanAccessSchemaHeaderSize+len(columns))
	schema[0] = newScanAccessHeader(len(columns), scanAccessConsumerScan, 0, -1)
	for i, column := range columns {
		schema[scanAccessSchemaHeaderSize+i] = newScanBoundarySpec(
			column, EqualMatcher, i, i, true, true, "", false, -1, nil, nil, "", false)
	}
	return schema
}

func exactScanAccess(schema []scm.Scmer, values []scm.Scmer) scanAccess {
	count := len(schema) - scanAccessSchemaHeaderSize
	access := scanAccess{schema: schema, values: values, compiledCount: uint16(count), exactAdjacent: true}
	if count > 0 {
		access.firstBoundary = (*scanBoundaryBox)(schema[scanAccessSchemaHeaderSize].Custom(TagScanBoundary))
	}
	return access
}

// scanAccessSegmentFromAnalyzed is the phase boundary for the few storage
// constraints that are still synthesized by Go (ORDER drivers, RecSets, and
// maintenance probes). The analyzer-only structs never enter scanAccess:
// execution receives the same Scheme boundary objects and adjacent values as a
// planner-compiled SQL scan.
func scanAccessSegmentFromAnalyzed(analyzed analyzedBoundaries) scanAccessSegment {
	if len(analyzed) == 0 {
		return scanAccessSegment{}
	}
	boxes := make([]scanBoundaryBox, len(analyzed))
	items := make([]scm.Scmer, len(analyzed))
	values := make([]scm.Scmer, 0, len(analyzed)*2)
	for i, boundary := range analyzed {
		lowerSlot := -1
		if boundary.lowerBatch {
			lowerSlot = -2 - boundary.lowerBatchSubidx
		} else if boundary.matcher != RangeMatcher || !boundary.lower.IsNil() {
			lowerSlot = len(values)
			values = append(values, boundary.lower)
		}
		upperSlot := -1
		if boundary.upperBatch {
			upperSlot = -2 - boundary.upperBatchSubidx
		} else if boundary.matcher != RangeMatcher || !boundary.upper.IsNil() {
			if lowerSlot >= 0 && boundaryValueEqual(boundary.lower, boundary.upper) {
				upperSlot = lowerSlot
			} else {
				upperSlot = len(values)
				values = append(values, boundary.upper)
			}
		}
		mapperSlot := -1
		if !boundary.mapFn.IsNil() {
			mapperSlot = len(values)
			values = append(values, scm.NewSlice([]scm.Scmer{scm.NewString(boundary.col), boundary.mapFn}))
		}
		boxes[i] = scanBoundaryBox{
			column: boundary.col, analyzer: boundary.matcher,
			lowerSlot: lowerSlot, upperSlot: upperSlot,
			lowerInclusive: boundary.lowerInclusive, upperInclusive: boundary.upperInclusive,
			collation: boundary.collation, nullSafe: boundary.nullSafe,
			mapperSlot: mapperSlot, mapColumns: boundary.mapCols,
			order: boundary.order, orderMetadata: boundary.orderMeta,
			mandatory: boundary.mandatory,
		}
		items[i] = scm.NewCustom(TagScanBoundary, unsafe.Pointer(&boxes[i]))
	}
	return scanAccessSegment{items: items, values: values}
}

func scanAccessFromAnalyzed(analyzed analyzedBoundaries) scanAccess {
	segment := scanAccessSegmentFromAnalyzed(analyzed)
	if len(segment.items) == 0 {
		return scanAccess{}
	}
	schema := make([]scm.Scmer, scanAccessSchemaHeaderSize+len(segment.items))
	schema[0] = newScanAccessHeader(len(segment.items), scanAccessConsumerScan, 0, -1)
	copy(schema[scanAccessSchemaHeaderSize:], segment.items)
	return scanAccess{
		schema: schema, values: segment.values, compiledCount: uint16(len(segment.items)),
		firstBoundary: (*scanBoundaryBox)(segment.items[0].Custom(TagScanBoundary)),
	}
}

func scanAccessAsSegment(access scanAccess) scanAccessSegment {
	if access.runtime != nil {
		panic("nested runtime scan access cannot be embedded")
	}
	if access.compiledCount == 0 {
		return scanAccessSegment{}
	}
	return scanAccessSegment{
		items:  access.schema[scanAccessSchemaHeaderSize : scanAccessSchemaHeaderSize+int(access.compiledCount)],
		values: access.values,
	}
}
