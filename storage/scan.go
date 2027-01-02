/*
Copyright (C) 2023-2027  Carl-Philip Hänsch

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

import "context"
import "fmt"
import "sort"
import "slices"
import "sync"
import "github.com/google/uuid"
import "time"
import "strings"
import "sync/atomic"
import "runtime/debug"
import "github.com/launix-de/memcp/scm"

type scanError struct {
	r     interface{}
	stack string
}

// OriginalStack implements scm.stackCarrier so PrintError logs where inside
// the per-shard scan goroutine the panic actually happened, instead of only
// the outer call chain visible after this error has been recovered and
// re-panicked one or more times by its caller. A nested scan can already own
// that origin; source/language decoration must not replace it with this later
// recovery's local rethrow stack.
func (s scanError) OriginalStack() string {
	for cause := s.r; ; {
		if value, ok := cause.(scm.Scmer); ok {
			cause = value.Any()
			continue
		}
		if origin, ok := cause.(interface{ OriginalStack() string }); ok {
			if stack := origin.OriginalStack(); stack != "" {
				return stack
			}
		}
		if origin, ok := cause.(interface{ OriginalFailure() any }); ok {
			cause = origin.OriginalFailure()
			continue
		}
		return s.stack
	}
}

const scanAccessSchemaHeaderSize = 1
const scanAccessBoundaryStride = 1

const scanAccessConsumerScan = "scan"
const scanAccessConsumerCoveredScan = "scan_covered"

const scanAccessHeaderMagic = 0x15 << 44

type scanAccessSchemaMeta struct {
	count, projections, mapperSlot int
	consumer                       string
}

type scanAccessBoundaryMeta struct {
	lowerSlot, upperSlot int
	flags                int64
}

func newScanAccessBoundaryMeta(lowerSlot, upperSlot int, flags int64) scm.Scmer {
	if lowerSlot < -1<<15 || lowerSlot >= 1<<15 || upperSlot < -1<<15 || upperSlot >= 1<<15 || flags < 0 || flags >= 1<<16 {
		panic("scan access boundary metadata exceeds packed limits")
	}
	return scm.NewInt(int64(lowerSlot+1<<15) | int64(upperSlot+1<<15)<<16 | flags<<32)
}

func decodeScanAccessBoundaryMeta(value scm.Scmer) scanAccessBoundaryMeta {
	raw := scm.ToInt(value)
	return scanAccessBoundaryMeta{
		lowerSlot: int(raw&0xffff) - 1<<15,
		upperSlot: int(raw>>16&0xffff) - 1<<15,
		flags:     int64(raw >> 32 & 0xffff),
	}
}

func newScanAccessHeader(count int, consumer string, projections int, mapperSlot int) scm.Scmer {
	consumerID := int64(0)
	switch consumer {
	case scanAccessConsumerScan:
	case scanAccessConsumerCoveredScan:
		consumerID = 1
	case "exists":
		consumerID = 2
	case "value":
		consumerID = 3
	case "map":
		consumerID = 4
	default:
		panic("unknown scan access consumer " + consumer)
	}
	if count < 0 || count >= 1<<12 || projections < 0 || projections >= 1<<12 || mapperSlot < -1 || mapperSlot >= 1<<12-1 {
		panic("scan access header exceeds packed limits")
	}
	return scm.NewInt(int64(scanAccessHeaderMagic) | consumerID<<40 | int64(count)<<28 | int64(projections)<<16 | int64(mapperSlot+1))
}

func decodeScanAccessHeader(value scm.Scmer) (scanAccessSchemaMeta, bool) {
	if value.IsSlice() {
		header := value.Slice()
		if len(header) != 2 && len(header) != 3 {
			return scanAccessSchemaMeta{}, false
		}
		value = header[0]
	}
	raw := scm.ToInt(value)
	if raw&(0xff<<44) != scanAccessHeaderMagic {
		return scanAccessSchemaMeta{}, false
	}
	consumer := scanAccessConsumerScan
	switch raw >> 40 & 0xf {
	case 0:
	case 1:
		consumer = scanAccessConsumerCoveredScan
	case 2:
		consumer = "exists"
	case 3:
		consumer = "value"
	case 4:
		consumer = "map"
	default:
		return scanAccessSchemaMeta{}, false
	}
	return scanAccessSchemaMeta{count: int(raw >> 28 & 0xfff), projections: int(raw >> 16 & 0xfff), mapperSlot: int(raw&0xfff) - 1, consumer: consumer}, true
}

var emptyScanAccessSchema = newScanAccessSchema(scanAccessConsumerScan, nil, -1)

// scanAnalyzeScratch owns invocation-local bindings which must remain valid
// until all shard consumers have completed. Compiled schema and values remain
// borrowed; only optional runtime overlays and batch coordinates live here.
type scanAnalyzeScratch struct {
	runtime scanAccessRuntime
}

var scanAnalyzeScratchPool = sync.Pool{
	New: func() any { return new(scanAnalyzeScratch) },
}

func acquireScanAnalyzeScratch() *scanAnalyzeScratch {
	return scanAnalyzeScratchPool.Get().(*scanAnalyzeScratch)
}

func releaseScanAnalyzeScratch(scratch *scanAnalyzeScratch) {
	scratch.runtime = scanAccessRuntime{}
	scanAnalyzeScratchPool.Put(scratch)
}

func (s scanError) Error() string {
	return fmt.Sprint(s.r)
}

// OriginalFailure preserves callback language values through native scan
// diagnostics. Only a language handler boundary consumes this payload.
func (s scanError) OriginalFailure() any { return s.r }

func (s scanError) Unwrap() error {
	cause, _ := s.r.(error)
	return cause
}

func buildOuterNullCallbackRow(callbackCols []string) []scm.Scmer {
	return make([]scm.Scmer, len(callbackCols))
}

/* TODO: interface Scannable (scan + scan_order) and (table schema tbl) to get a scannable */

// optimizeScanShared propagates the accumulator type through the combined
// (accumulator, column...) callback and then through the shard combiner.
func optimizeScanShared(v []scm.Scmer, oc *scm.OptimizerContext, mapReduceIdx, neutralIdx, combineIdx, outerIdx int) (scm.Scmer, *scm.TypeDescriptor) {
	rawMapReduce := v[mapReduceIdx]
	rawCombine := scm.NewNil()
	if len(v) > combineIdx {
		rawCombine = v[combineIdx]
	}

	// Optimize scalar/operator arguments independently of callback ownership.
	for i := 1; i <= mapReduceIdx && i < len(v); i++ {
		if i != mapReduceIdx {
			v[i], _ = oc.OptimizeSub(v[i], true)
		}
	}
	neutralType := unknownScanType()
	if len(v) > neutralIdx {
		v[neutralIdx], neutralType = oc.OptimizeSub(v[neutralIdx], true)
		neutralType = scm.ReducerInitializerType(v[neutralIdx], neutralType, true)
	}
	oc.Ome.IncrLoopDepth()
	columnTypes := []*scm.TypeDescriptor(nil)
	if params, _, ok := scanLambdaParts(rawMapReduce); ok && len(params) > 1 {
		columnTypes = make([]*scm.TypeDescriptor, len(params)-1)
		for i := range columnTypes {
			columnTypes[i] = unknownScanType()
		}
	}
	optimizedMapReduce, reduceType := oc.OptimizeReducerCallback(rawMapReduce, neutralType, columnTypes...)
	v[mapReduceIdx] = optimizedMapReduce
	if !rawCombine.IsNil() {
		v[combineIdx], reduceType = oc.OptimizeReducerCallback(rawCombine, neutralType, reduceType)
	}
	if len(v) > outerIdx {
		v[outerIdx], _ = oc.OptimizeSub(v[outerIdx], true)
	}
	oc.Ome.DecrLoopDepth()
	reduceType, _ = scm.MergeTypes(neutralType, reduceType)
	return scm.NewSlice(v), reduceType
}

func unknownScanType() *scm.TypeDescriptor {
	return &scm.TypeDescriptor{Kind: "any", Length: scm.UnknownLength}
}

func normalizeScanType(td *scm.TypeDescriptor) *scm.TypeDescriptor {
	if td == nil {
		return unknownScanType()
	}
	return td
}

func optimizeScan(v []scm.Scmer, oc *scm.OptimizerContext, useResult bool) (scm.Scmer, *scm.TypeDescriptor) {
	if rewritten := tryScanInvariantFilterRewrite(v); !rewritten.IsNil() {
		if result, td, accepted := oc.OptimizeRewrite(scm.NewSlice(v), rewritten, useResult, scm.OptimizerRewriteContract{
			Name: "scan-invariant-filter", PreconditionsMet: true, MaxGrowthNodes: 64,
		}); accepted {
			return result, td
		}
	}
	if rewritten := tryScanExistsRewrite(v); !rewritten.IsNil() {
		if result, td, accepted := oc.OptimizeRewrite(scm.NewSlice(v), rewritten, useResult, scm.OptimizerRewriteContract{
			Name: "scan-exists", PreconditionsMet: true, MaxGrowthNodes: 64,
		}); accepted {
			return result, td
		}
	}
	if rewritten := tryScanBatchRewrite(v); !rewritten.IsNil() {
		if result, td, accepted := oc.OptimizeRewrite(scm.NewSlice(v), rewritten, useResult, scm.OptimizerRewriteContract{
			Name: "scan-batch", PreconditionsMet: true, MaxGrowthNodes: 256,
		}); accepted {
			return result, td
		}
	}
	return optimizeScanShared(v, oc, 8, 9, 10, 11)
}

func optimizeScanExists(v []scm.Scmer, oc *scm.OptimizerContext, useResult bool) (scm.Scmer, *scm.TypeDescriptor) {
	return oc.ApplyDefaultOptimization(v, useResult)
}

func optimizeScanSelectivity(v []scm.Scmer, oc *scm.OptimizerContext, useResult bool) (scm.Scmer, *scm.TypeDescriptor) {
	return oc.ApplyDefaultOptimization(v, useResult)
}

func scanStaticListElements(expr scm.Scmer) ([]scm.Scmer, bool) {
	items, ok := scmerSlice(expr)
	if !ok {
		return nil, false
	}
	if len(items) == 2 && scanSymbolIs(items[0], "quote") {
		quoted, quotedOK := scmerSlice(items[1])
		if !quotedOK {
			return nil, false
		}
		return quoted, true
	}
	if len(items) > 0 {
		// Optimized constructors may carry the native callable instead of a
		// symbol. A raw column named "list" remains an ordinary first element.
		head := items[0].WithoutSourceInfo()
		if scanSymbolIs(head, "list") || (head.IsNativeFunc() && callHeadIs(head, "list")) {
			return items[1:], true
		}
	}
	return items, true
}

func scanStaticColumns(expr scm.Scmer) ([]scm.Scmer, bool) {
	items, ok := scanStaticListElements(expr)
	if !ok {
		return nil, false
	}
	columns := make([]scm.Scmer, len(items))
	for i, item := range items {
		item = item.WithoutSourceInfo()
		if !item.IsString() {
			return nil, false
		}
		columns[i] = item
	}
	return columns, true
}

func scanAccessValuesExpr(values []scm.Scmer) scm.Scmer {
	if len(values) == 0 {
		// Empty slices are self-evaluating in SCM. Keeping the canonical empty
		// value vector literal avoids two quote nodes in every access-free scan.
		return scm.NewSlice(nil)
	}
	staticValues := make([]scm.Scmer, len(values))
	for i, value := range values {
		value = value.WithoutSourceInfo()
		if value.IsSymbol() || value.IsNthLocalVar() {
			return scm.NewSlice(append([]scm.Scmer{scm.NewSymbol("list")}, values...))
		}
		if value.IsSlice() {
			items := value.Slice()
			if len(items) != 2 || !scanSymbolIs(items[0], "quote") {
				return scm.NewSlice(append([]scm.Scmer{scm.NewSymbol("list")}, values...))
			}
			value = items[1]
		}
		staticValues[i] = value
	}
	return scm.NewSlice([]scm.Scmer{scm.NewSymbol("quote"), scm.NewSlice(staticValues)})
}

func shiftCompiledScanAccessSlots(schemaValue scm.Scmer, shift int) scm.Scmer {
	schema := schemaValue.Slice()
	if len(schema) == 0 {
		return schemaValue
	}
	shifted := append([]scm.Scmer(nil), schema...)
	meta, valid := decodeScanAccessHeader(shifted[0])
	if !valid {
		panic("invalid scan access header")
	}
	if spec, ok := scmerSlice(scanFeedbackMetadata(shifted)); ok && len(spec) >= 4 {
		clone := append([]scm.Scmer(nil), spec...)
		parts := append([]scm.Scmer(nil), spec[0].Slice()...)
		for i, part := range parts {
			if part.IsInt() {
				parts[i] = scm.NewInt(part.Int() + int64(shift))
			}
		}
		clone[0] = scm.NewSlice(parts)
		if clone[1].Int() >= 0 {
			clone[1] = scm.NewInt(clone[1].Int() + int64(shift))
		}
		header := append([]scm.Scmer(nil), shifted[0].Slice()...)
		header[1] = scm.NewSlice(clone)
		shifted[0] = scm.NewSlice(header)
	}
	for offset, count := scanAccessSchemaHeaderSize, meta.count; count > 0; offset, count = offset+scanAccessBoundaryStride, count-1 {
		boundary := ScanBoundaryFromScmer(shifted[offset])
		lowerSlot, upperSlot, mapperSlot := boundary.LowerSlot(), boundary.UpperSlot(), boundary.MapperSlot()
		if lowerSlot >= 0 {
			lowerSlot += shift
		}
		if upperSlot >= 0 {
			upperSlot += shift
		}
		if mapperSlot >= 0 {
			mapperSlot += shift
		}
		// Slot relocation must preserve every immutable producer fact.
		box := *boundary.(*scanBoundaryBox)
		box.lowerSlot, box.upperSlot, box.mapperSlot = lowerSlot, upperSlot, mapperSlot
		shifted[offset] = NewScanBoundaryScmer(&box)
	}
	return scm.NewSlice(shifted)
}

func markCoveredScanAccessSchema(schema, residual scm.Scmer) scm.Scmer {
	if !schema.IsSlice() || len(schema.Slice()) < scanAccessSchemaHeaderSize {
		return schema
	}
	_, body, lambda := scanLambdaParts(residual)
	if !lambda || !(body.SymbolEquals("true") || (body.IsBool() && body.Bool())) {
		return schema
	}
	items := append([]scm.Scmer(nil), schema.Slice()...)
	meta, valid := decodeScanAccessHeader(items[0])
	if !valid {
		return schema
	}
	items[0] = preserveScanAccessHeaderMetadata(newScanAccessHeader(meta.count, scanAccessConsumerCoveredScan, meta.projections, meta.mapperSlot), items[0])
	return scm.NewSlice(items)
}

func scanAccessCoversResidual(access scanAccess) bool {
	return access.runtime != nil && access.runtime.filterCovered || access.plannerFilterCovered
}

// A zero-argument predicate is row-independent in Scheme's functional model.
// Evaluate it once at scan setup even when an optimizer/JIT wrapper prevents
// PrepareSerialProc from representing it as SerialProcConstant.
func scanConditionAlwaysTrue(program *scm.SerialProc, parameterCount int) bool {
	if program.Kind == scm.SerialProcConstant {
		return scm.ToBool(program.Value)
	}
	return parameterCount == 0 && scm.ToBool(program.Call(nil))
}

// prepareScanCondition consumes the same complete access proof as execution.
// A covered read never calls its predicate, so do not build an interpreter/JIT
// adapter for it. Mutations must still recheck the visible row after forwarding.
func prepareScanCondition(conditionCols []string, condition scm.Scmer, access scanAccess, mutation bool) (scm.SerialProc, bool) {
	if !mutation && len(conditionCols) > 0 && scanAccessProvesCondition(conditionCols, condition, access) {
		return scm.SerialProc{}, true
	}
	program := scm.PrepareSerialProc(condition)
	return program, scanConditionAlwaysTrue(&program, len(conditionCols)) || !mutation && scanAccessCoversResidual(access)
}

func scanParamColumn(expr scm.Scmer, params, columns []scm.Scmer) (string, bool) {
	for i, param := range params {
		if i >= len(columns) {
			break
		}
		name, named := scanSymbolName(param)
		if named && scanExprIsLambdaParam(expr, name, i) {
			column := columns[i].String()
			if _, batch := parseBatchPseudoColName(column); !batch {
				return column, true
			}
		}
	}
	return "", false
}

func scanExprUsesParams(expr scm.Scmer, params []scm.Scmer) bool {
	for i, param := range params {
		name, named := scanSymbolName(param)
		if named && scanExprIsLambdaParam(expr, name, i) {
			return true
		}
	}
	items, ok := scmerSlice(expr)
	if !ok {
		return false
	}
	if len(items) > 0 && scanSymbolIs(items[0], "quote") {
		return false
	}
	for _, item := range items {
		if scanExprUsesParams(item, params) {
			return true
		}
	}
	return false
}

type compiledScanBoundary struct {
	kind           string
	column         string
	lower          scm.Scmer
	upper          scm.Scmer
	lowerSet       bool
	upperSet       bool
	lowerBatch     bool
	upperBatch     bool
	lowerBatchSlot int
	upperBatchSlot int
	lowerInclusive bool
	upperInclusive bool
	nullSafe       bool
	collation      string
	mapCols        []string
	mapFn          scm.Scmer
}

func scanCompiledColumn(expr scm.Scmer, params, columns []scm.Scmer) (string, []string, scm.Scmer, bool) {
	if column, ok := scanParamColumn(expr, params, columns); ok {
		return column, nil, scm.NewNil(), true
	}
	expr = expr.WithoutSourceInfo()
	if !expr.IsSlice() || isIndependent(params, expr) || !scanComputedExpressionSafe(expr, params) {
		return "", nil, scm.NewNil(), false
	}
	mapCols := make([]string, len(columns))
	for i, column := range columns {
		if !column.IsString() {
			return "", nil, scm.NewNil(), false
		}
		mapCols[i] = column.String()
		if isScanPseudoColName(mapCols[i]) && computedExprUsesParameter(expr, params, i) {
			return "", nil, scm.NewNil(), false
		}
	}
	name := canonicalColName(expr, params, mapCols)
	body, projectedParams, projectedCols, valid := projectComputedScanBindings(expr, params, mapCols)
	if !valid {
		return "", nil, scm.NewNil(), false
	}
	mapFn := scm.NewSlice([]scm.Scmer{
		scm.NewSymbol("lambda"), scm.NewSlice(projectedParams), body,
	})
	return name, projectedCols, mapFn, true
}

func scanComputedExpressionSafe(expr scm.Scmer, params []scm.Scmer) bool {
	expr = expr.WithoutSourceInfo()
	if isIndependent(params, expr) {
		return scanExprSafeToHoist(expr, false)
	}
	if expr.IsSymbol() || expr.IsNthLocalVar() {
		return true
	}
	if !expr.IsSlice() {
		return false
	}
	items := expr.Slice()
	if len(items) == 0 || items[0].IsNthLocalVar() {
		return false
	}
	declaration := scm.DeclarationForValue(items[0])
	if declaration == nil || !declaration.IsFoldable() {
		return false
	}
	for _, item := range items[1:] {
		if !scanComputedExpressionSafe(item, params) {
			return false
		}
	}
	return true
}

func compileComputedScanIndex(mapper scm.Scmer, mapCols []string) scm.Scmer {
	ctx, ok := conditionAnalyzeContext(mapCols, mapper)
	if !ok {
		panic("compiled scan index mapper must be a procedure")
	}
	expr := ctx.materializeComputedExpr(ctx.proc.Body)
	if !isRawDataset(ctx.params, expr) {
		panic("compiled scan index mapper contains a runtime-dependent formula")
	}
	// Materialization preserves the body identity only when it replaces no
	// captures. An already numbered mapper with the exact physical input
	// layout can then be used directly, even on repeated inner index probes.
	fn := mapper
	if !mapper.IsProc() || expr != ctx.proc.Body || !ctx.proc.NumberedOnly ||
		ctx.proc.NumVars != len(mapCols) || len(ctx.params) != len(mapCols) ||
		slices.ContainsFunc(mapCols, isScanPseudoColName) {
		var cols []string
		cols, fn = buildComputedFn(expr, ctx.proc.Params, ctx.proc.En, mapCols)
		if fn.IsNil() || len(cols) != len(mapCols) {
			panic("compiled scan index mapper could not be materialized")
		}
	}
	return scm.NewSlice([]scm.Scmer{
		scm.NewString(canonicalColName(expr, ctx.params, mapCols)),
		fn,
	})
}

func scanBatchParamSlot(expr scm.Scmer, params, columns []scm.Scmer) (int, bool) {
	for i, param := range params {
		if i >= len(columns) || !columns[i].IsString() {
			break
		}
		name, named := scanSymbolName(param)
		if !named || !scanExprIsLambdaParam(expr, name, i) {
			continue
		}
		return parseBatchPseudoColName(columns[i].String())
	}
	return 0, false
}

func compileScanComparison(node scm.Scmer, params, columns []scm.Scmer, allowBatch bool) (compiledScanBoundary, bool) {
	items, ok := scmerSlice(node)
	if !ok {
		return compiledScanBoundary{}, false
	}
	if len(items) != 3 {
		return compiledScanBoundary{}, false
	}
	operator, named := scanSymbolName(items[0])
	if !named {
		return compiledScanBoundary{}, false
	}
	leftColumn, leftMapCols, leftMapFn, leftIsColumn := scanCompiledColumn(items[1], params, columns)
	rightColumn, rightMapCols, rightMapFn, rightIsColumn := scanCompiledColumn(items[2], params, columns)
	if leftIsColumn == rightIsColumn {
		return compiledScanBoundary{}, false
	}
	column := leftColumn
	mapCols, mapFn := leftMapCols, leftMapFn
	value := items[2]
	reversed := false
	if rightIsColumn {
		column, value, reversed = rightColumn, items[1], true
		mapCols, mapFn = rightMapCols, rightMapFn
	}
	batchSlot, batchValue := 0, false
	if allowBatch {
		batchSlot, batchValue = scanBatchParamSlot(value, params, columns)
	}
	if !batchValue && scanExprUsesParams(value, params) {
		return compiledScanBoundary{}, false
	}
	value = scanLiftOutOfLambda(value)
	switch operator {
	case "equal?", "equal??":
		collation := ""
		if operator == "equal??" {
			collation = "utf8mb4_general_ci"
		}
		return compiledScanBoundary{kind: "equal", column: column, lower: value, upper: value, lowerSet: true, upperSet: true,
			lowerBatch: batchValue, upperBatch: batchValue, lowerBatchSlot: batchSlot, upperBatchSlot: batchSlot,
			lowerInclusive: true, upperInclusive: true, nullSafe: operator == "equal??", collation: collation, mapCols: mapCols, mapFn: mapFn}, true
	case "<", "<=", ">", ">=":
		inclusive := operator == "<=" || operator == ">="
		lower := operator == ">" || operator == ">="
		if reversed {
			lower = !lower
		}
		boundary := compiledScanBoundary{kind: "range", column: column, mapCols: mapCols, mapFn: mapFn}
		if lower {
			boundary.lower, boundary.lowerSet, boundary.lowerInclusive = value, true, inclusive
			boundary.lowerBatch, boundary.lowerBatchSlot = batchValue, batchSlot
		} else {
			boundary.upper, boundary.upperSet, boundary.upperInclusive = value, true, inclusive
			boundary.upperBatch, boundary.upperBatchSlot = batchValue, batchSlot
		}
		return boundary, true
	default:
		return compiledScanBoundary{}, false
	}
}

func compileScanSpecialBoundary(node scm.Scmer, params, columns []scm.Scmer) (compiledScanBoundary, bool) {
	items, ok := scmerSlice(node)
	if !ok {
		return compiledScanBoundary{}, false
	}
	if len(items) == 2 && scanSymbolIs(items[0], "nil?") {
		if column, ok := scanParamColumn(items[1], params, columns); ok {
			return compiledScanBoundary{kind: "equal", column: column, lower: scm.NewNil(), upper: scm.NewNil(), lowerSet: true, upperSet: true, nullSafe: true,
				lowerInclusive: true, upperInclusive: true}, true
		}
	}
	if len(items) >= 3 && len(items) <= 4 && scanSymbolIs(items[0], "strlike") {
		column, ok := scanParamColumn(items[1], params, columns)
		if !ok || scanExprUsesParams(items[2], params) {
			return compiledScanBoundary{}, false
		}
		collation := "utf8mb4_general_ci"
		if len(items) == 4 {
			collationValue := items[3].WithoutSourceInfo()
			if !collationValue.IsString() {
				return compiledScanBoundary{}, false
			}
			collation = strings.ToLower(collationValue.String())
		}
		pattern := scanLiftOutOfLambda(items[2])
		return compiledScanBoundary{kind: "like", column: column, lower: pattern, upper: pattern,
			lowerSet: true, upperSet: true, lowerInclusive: true, upperInclusive: true, collation: collation}, true
	}
	if len(items) == 2 {
		column, parameter := scanParamColumn(items[0], params, columns)
		if parameter && column == "$recset_contains" && !scanExprUsesParams(items[1], params) {
			value := scanLiftOutOfLambda(items[1])
			return compiledScanBoundary{kind: "recset", column: column, lower: value, upper: value,
				lowerSet: true, upperSet: true, lowerInclusive: true, upperInclusive: true}, true
		}
	}
	return compiledScanBoundary{}, false
}

func collectCompiledScanBoundaries(node scm.Scmer, params, columns []scm.Scmer, result []compiledScanBoundary, allowBatch bool) ([]compiledScanBoundary, bool) {
	if items, sliced := scmerSlice(node); sliced {
		if len(items) > 1 && scanSymbolIs(items[0], "and") {
			for _, child := range items[1:] {
				var valid bool
				result, valid = collectCompiledScanBoundaries(child, params, columns, result, allowBatch)
				if !valid {
					return result, false
				}
			}
			return result, true
		}
	}
	boundary, ok := compileScanComparison(node, params, columns, allowBatch)
	if !ok {
		boundary, ok = compileScanSpecialBoundary(node, params, columns)
	}
	if ok {
		for i, existing := range result {
			if existing.column == boundary.column {
				if existing.kind != "range" || boundary.kind != "range" {
					// One physical index dimension can carry only one matcher. Keep
					// the first useful probe and leave duplicate or conflicting
					// predicates to the residual filter; rejecting the complete
					// access program here would turn correlated point lookups into
					// full scans.
					return result, true
				}
				if (existing.lowerSet || existing.lowerBatch) && (boundary.lowerSet || boundary.lowerBatch) {
					return result, false
				}
				if (existing.upperSet || existing.upperBatch) && (boundary.upperSet || boundary.upperBatch) {
					return result, false
				}
				if boundary.lowerSet || boundary.lowerBatch {
					result[i].lower = boundary.lower
					result[i].lowerSet = boundary.lowerSet
					result[i].lowerBatch = boundary.lowerBatch
					result[i].lowerBatchSlot = boundary.lowerBatchSlot
					result[i].lowerInclusive = boundary.lowerInclusive
				}
				if boundary.upperSet || boundary.upperBatch {
					result[i].upper = boundary.upper
					result[i].upperSet = boundary.upperSet
					result[i].upperBatch = boundary.upperBatch
					result[i].upperBatchSlot = boundary.upperBatchSlot
					result[i].upperInclusive = boundary.upperInclusive
				}
				return result, true
			}
		}
		return append(result, boundary), true
	}
	return result, true
}

func compileScanAccess(columnExpr, filterExpr scm.Scmer) (scm.Scmer, []scm.Scmer, bool) {
	return compileScanAccessMode(columnExpr, filterExpr, false)
}

func scanLiteralDefinitelyNonNil(value scm.Scmer) bool {
	return value.IsBool() || value.IsInt() || value.IsFloat() || value.IsDate() || value.IsString() || value.IsBSON()
}

func compiledScanBoundaryCovers(have, want compiledScanBoundary) bool {
	if have.kind != want.kind || have.column != want.column || have.collation != want.collation || have.nullSafe != want.nullSafe {
		return false
	}
	// An upper-only interval includes NULL-first keys. The original scalar
	// predicate still owns NULL rejection unless a lower bound excludes them.
	if want.kind == "range" && !want.lowerSet && !want.lowerBatch && !have.lowerSet && !have.lowerBatch {
		return false
	}
	if want.lowerSet && (!have.lowerSet || have.lowerInclusive != want.lowerInclusive ||
		!scm.Equal(have.lower.WithoutSourceInfo(), want.lower.WithoutSourceInfo())) {
		return false
	}
	if want.upperSet && (!have.upperSet || have.upperInclusive != want.upperInclusive ||
		!scm.Equal(have.upper.WithoutSourceInfo(), want.upper.WithoutSourceInfo())) {
		return false
	}
	if want.lowerBatch && (!have.lowerBatch || have.lowerInclusive != want.lowerInclusive || have.lowerBatchSlot != want.lowerBatchSlot) {
		return false
	}
	if want.upperBatch && (!have.upperBatch || have.upperInclusive != want.upperInclusive || have.upperBatchSlot != want.upperBatchSlot) {
		return false
	}
	return true
}

// pruneScanResidual removes only predicates which the exact physical
// enumerator guarantees. Candidate hooks such as LIKE and RecSet remain in the
// residual callback, as do expressions the access compiler did not recognize.
// Unused callback parameters are dropped so the scan does not fetch columns
// which were needed only to establish an exact seek or range.
func pruneScanResidual(columnExpr, filterExpr scm.Scmer, allowBatch bool) (scm.Scmer, scm.Scmer) {
	columns, columnsOK := scanStaticColumns(columnExpr)
	params, body, lambdaOK := scanLambdaParts(filterExpr)
	if !columnsOK || !lambdaOK || len(params) != len(columns) {
		return columnExpr, filterExpr
	}
	compiled, valid := collectCompiledScanBoundaries(body, params, columns, nil, allowBatch)
	if !valid {
		return columnExpr, filterExpr
	}
	sort.SliceStable(compiled, func(i, j int) bool {
		iSorted := compiled[i].kind == "equal" || compiled[i].kind == "range"
		jSorted := compiled[j].kind == "equal" || compiled[j].kind == "range"
		if iSorted != jSorted {
			return iSorted
		}
		if (compiled[i].kind == "equal") != (compiled[j].kind == "equal") {
			return compiled[i].kind == "equal"
		}
		return compiled[i].column < compiled[j].column
	})
	covered := make(map[string]compiledScanBoundary, len(compiled))
	for _, boundary := range compiled {
		switch boundary.kind {
		case "equal":
			covered[boundary.column] = boundary
		case "range":
			covered[boundary.column] = boundary
			// A lexicographic index can enforce only one range suffix.
			// Later range columns remain residual predicates.
			goto coverageComplete
		default:
			goto coverageComplete
		}
	}
coverageComplete:
	var prune func(scm.Scmer) scm.Scmer
	prune = func(node scm.Scmer) scm.Scmer {
		if items, ok := scmerSlice(node); ok && len(items) > 1 && scanSymbolIs(items[0], "and") {
			residual := make([]scm.Scmer, 1, len(items))
			residual[0] = items[0]
			for _, child := range items[1:] {
				remaining := prune(child)
				if !remaining.SymbolEquals("true") && !(remaining.IsBool() && remaining.Bool()) {
					residual = append(residual, remaining)
				}
			}
			switch len(residual) {
			case 1:
				return scm.NewBool(true)
			case 2:
				return residual[1]
			default:
				return scm.NewSlice(residual)
			}
		}
		boundary, exact := compileScanComparison(node, params, columns, allowBatch)
		have, physicallyCovered := covered[boundary.column]
		if exact && physicallyCovered && compiledScanBoundaryCovers(have, boundary) &&
			(!boundary.nullSafe || scanLiteralDefinitelyNonNil(boundary.lower)) {
			return scm.NewBool(true)
		}
		return node
	}

	residualBody := prune(body)
	residualParams := make([]scm.Scmer, 0, len(params))
	residualColumns := make([]scm.Scmer, 0, len(columns))
	for i, param := range params {
		if scanExprUsesParams(residualBody, []scm.Scmer{param}) {
			residualParams = append(residualParams, param)
			residualColumns = append(residualColumns, columns[i])
		}
	}
	return scm.NewSlice([]scm.Scmer{scm.NewSymbol("quote"), scm.NewSlice(residualColumns)}),
		scm.NewSlice([]scm.Scmer{scm.NewSymbol("lambda"), scm.NewSlice(residualParams), residualBody})
}

func compileScanAccessMode(columnExpr, filterExpr scm.Scmer, allowBatch bool) (scm.Scmer, []scm.Scmer, bool) {
	columns, columnsOK := scanStaticColumns(columnExpr)
	params, body, lambdaOK := scanLambdaParts(filterExpr)
	if !columnsOK || !lambdaOK || len(params) != len(columns) {
		return newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil, false
	}
	compiled, valid := collectCompiledScanBoundaries(body, params, columns, nil, allowBatch)
	if !valid {
		compiled = nil
	}
	sort.SliceStable(compiled, func(i, j int) bool {
		iSorted := compiled[i].kind == "equal" || compiled[i].kind == "range"
		jSorted := compiled[j].kind == "equal" || compiled[j].kind == "range"
		if iSorted != jSorted {
			return iSorted
		}
		if (compiled[i].kind == "equal") != (compiled[j].kind == "equal") {
			return compiled[i].kind == "equal"
		}
		return compiled[i].column < compiled[j].column
	})
	var mapCols []string
	for _, boundary := range compiled {
		if !boundary.mapFn.IsNil() {
			mapCols = boundary.mapCols
			break
		}
	}
	schema := make([]scm.Scmer, 0, scanAccessSchemaHeaderSize+len(compiled)*scanAccessBoundaryStride+len(mapCols))
	schema = append(schema, newScanAccessHeader(len(compiled), scanAccessConsumerScan, len(mapCols), -1))
	bindings := make([]scm.Scmer, 0, len(compiled)*2)
	for _, boundary := range compiled {
		lowerSlot, upperSlot := int64(-1), int64(-1)
		if boundary.lowerBatch {
			lowerSlot = int64(-2 - boundary.lowerBatchSlot)
		} else if boundary.lowerSet {
			lowerSlot = int64(len(bindings))
			bindings = append(bindings, boundary.lower)
		}
		if boundary.upperBatch {
			upperSlot = int64(-2 - boundary.upperBatchSlot)
		} else if boundary.upperSet {
			if boundary.kind != "range" {
				upperSlot = lowerSlot
			} else {
				upperSlot = int64(len(bindings))
				bindings = append(bindings, boundary.upper)
			}
		}
		flags := int64(0)
		if boundary.lowerInclusive {
			flags |= 1
		}
		if boundary.upperInclusive {
			flags |= 2
		}
		if boundary.nullSafe {
			flags |= 4
		}
		if !boundary.mapFn.IsNil() {
			mapperSlot := len(bindings)
			mapColValues := make([]scm.Scmer, len(boundary.mapCols))
			for i, column := range boundary.mapCols {
				mapColValues[i] = scm.NewString(column)
			}
			bindings = append(bindings, scm.NewSlice([]scm.Scmer{
				scm.NewSymbol("compile_scan_computed_index"),
				boundary.mapFn,
				scm.NewSlice([]scm.Scmer{scm.NewSymbol("quote"), scm.NewSlice(mapColValues)}),
			}))
			flags |= int64(mapperSlot+1) << 3
		}
		matcher := EqualMatcher
		switch boundary.kind {
		case "range":
			matcher = RangeMatcher
		case "like":
			matcher = LikeMatcher
		case "recset":
			matcher = RecSetMatcher
		}
		mapperSlot := int(flags>>3) - 1
		schema = append(schema, newScanBoundarySpec(boundary.column, matcher, int(lowerSlot), int(upperSlot),
			boundary.lowerInclusive, boundary.upperInclusive, boundary.collation, boundary.nullSafe,
			mapperSlot, boundary.mapCols, nil, "", false))
	}
	for _, column := range mapCols {
		schema = append(schema, scm.NewString(column))
	}
	if !allowBatch {
		if feedback := compileFilterFeedback(params, columns, body, &bindings); !feedback.IsNil() {
			schema[0] = scm.NewSlice([]scm.Scmer{schema[0], feedback})
		}
	}
	if len(compiled) == 0 && !schema[0].IsSlice() {
		return newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil, false
	}
	// The boolean reports compiled access boundaries, independently of optional
	// feedback metadata. In particular OR remains a full residual filter.
	return scm.NewSlice(schema), bindings, len(compiled) > 0
}

func newScanAccessSchema(consumer string, projections []scm.Scmer, mapperSlot int) scm.Scmer {
	if consumer == scanAccessConsumerScan && len(projections) == 0 && mapperSlot < 0 {
		return scm.NewSlice(nil)
	}
	schema := make([]scm.Scmer, 0, scanAccessSchemaHeaderSize+len(projections))
	schema = append(schema, newScanAccessHeader(0, consumer, len(projections), mapperSlot))
	schema = append(schema, projections...)
	return scm.NewSlice(schema)
}

// tryScanInvariantFilterRewrite selects a row-independent IF branch once per
// scan invocation instead of evaluating it for every candidate row.
func tryScanInvariantFilterRewrite(v []scm.Scmer) scm.Scmer {
	// Every scan form shares tx/table/access-schema/access-values/filtercols/
	// filterfn at indices 1..6.
	if len(v) < 7 {
		return scm.NewNil()
	}
	lambda, ok := scmerSlice(v[6])
	if !ok || len(lambda) < 3 || !scanSymbolIs(lambda[0], "lambda") {
		return scm.NewNil()
	}
	_, body, ok := scanLambdaParts(v[6])
	if !ok {
		return scm.NewNil()
	}

	wrappedOptimize := false
	if bodyItems, bodyOK := scmerSlice(body); bodyOK && len(bodyItems) == 2 && scanSymbolIs(bodyItems[0], "optimize") {
		wrappedOptimize = true
		body = bodyItems[1]
	}
	conditional, ok := scmerSlice(body)
	if !ok || len(conditional) != 4 || !scanSymbolIs(conditional[0], "if") {
		return scm.NewNil()
	}
	condition := conditional[1]
	if !scanExprSafeToHoist(condition, false) {
		return scm.NewNil()
	}

	makeBranch := func(branch scm.Scmer) scm.Scmer {
		if wrappedOptimize {
			branch = scm.NewSlice([]scm.Scmer{scm.NewSymbol("optimize"), branch})
		}
		branchLambda := append([]scm.Scmer(nil), lambda...)
		branchLambda[2] = branch
		return scm.NewSlice(branchLambda)
	}

	rewritten := append([]scm.Scmer(nil), v...)
	rewritten[6] = scm.NewSlice([]scm.Scmer{
		scm.NewSymbol("if"),
		scanLiftOutOfLambda(condition),
		makeBranch(conditional[2]),
		makeBranch(conditional[3]),
	})
	return scm.NewSlice(rewritten)
}

func scanExprSafeToHoist(expr scm.Scmer, belowOuter bool) bool {
	if expr.IsNthLocalVar() {
		return belowOuter
	}
	if _, ok := scanSymbolName(expr); ok {
		return false
	}
	items, ok := scmerSlice(expr)
	if !ok || len(items) == 0 {
		return true
	}
	if scanSymbolIs(items[0], "quote") {
		return true
	}
	if depth, inner, ok := scanOuterReference(expr); ok {
		return depth > 0 && scanExprSafeToHoist(inner, true)
	}
	name, named := scanSymbolName(items[0])
	if !named {
		return false
	}
	switch name {
	case "session", "equal?", "equal??", "nil?", "not", "sql_not", "and", "or", "coalesceNil", "bool?", "int?", "float?", "string?", "<", "<=", ">", ">=":
	default:
		return false
	}
	for _, item := range items[1:] {
		if !scanExprSafeToHoist(item, belowOuter) {
			return false
		}
	}
	return true
}

func scanLiftOutOfLambda(expr scm.Scmer) scm.Scmer {
	items, ok := scmerSlice(expr)
	if !ok || len(items) == 0 || scanSymbolIs(items[0], "quote") {
		return expr
	}
	if depth, inner, ok := scanOuterReference(expr); ok && depth > 0 {
		if depth == 1 {
			return inner
		}
		return scm.NewSlice([]scm.Scmer{items[0], scm.NewInt(int64(depth - 1)), inner})
	}
	lifted := make([]scm.Scmer, len(items))
	for i, item := range items {
		lifted[i] = scanLiftOutOfLambda(item)
	}
	return scm.NewSlice(lifted)
}

func tryScanExistsRewrite(v []scm.Scmer) scm.Scmer {
	// scan: [fn, tx, table, accessSchema, accessValues, filtercols, filterfn,
	// mapcols, mapreduce, neutral, combine, isOuter]
	if len(v) < 12 {
		return scm.NewNil()
	}
	if scm.ToBool(v[11]) {
		return scm.NewNil()
	}
	if !scanFalseNeutral(v[9]) || !scanExistsMapReduce(v[8]) || !scanExistsOrReducer(v[10]) {
		return scm.NewNil()
	}
	if scanMapColsHaveSideEffects(v[7]) || scanExprMayHaveSideEffects(v[6]) {
		return scm.NewNil()
	}
	return scm.NewSlice([]scm.Scmer{
		scm.NewSymbol("scan_exists"),
		v[1],
		v[2],
		v[3],
		v[4],
		v[5],
		v[6],
	})
}

func scanFalseNeutral(v scm.Scmer) bool {
	if v.IsBool() {
		return !v.Bool()
	}
	return false
}

func scanExistsMapReduce(v scm.Scmer) bool {
	params, body, ok := scanLambdaParts(v)
	if !ok || len(params) == 0 {
		return false
	}
	acc, ok := scanSymbolName(params[0])
	if !ok || !body.IsSlice() {
		return false
	}
	items := body.Slice()
	if len(items) < 3 || !scanSymbolIs(items[0], "or") {
		return false
	}
	seenAcc := false
	seenTrue := false
	for _, item := range items[1:] {
		if item.IsSymbol() && item.String() == acc {
			seenAcc = true
		}
		if scanExprIsTrue(item) {
			seenTrue = true
		}
	}
	return seenAcc && seenTrue
}

func scanExistsOrReducer(v scm.Scmer) bool {
	params, body, ok := scanLambdaParts(v)
	if !ok || len(params) != 2 {
		return false
	}
	left, ok1 := scanSymbolName(params[0])
	right, ok2 := scanSymbolName(params[1])
	if !ok1 || !ok2 {
		return false
	}
	return scanExprIsOrOf(body, left, right)
}

func scanLambdaParts(v scm.Scmer) ([]scm.Scmer, scm.Scmer, bool) {
	items, ok := scmerSlice(v)
	if !ok {
		return nil, scm.NewNil(), false
	}
	if len(items) < 3 || !scanSymbolIs(items[0], "lambda") {
		return nil, scm.NewNil(), false
	}
	paramsExpr := items[1]
	if paramsExpr.IsNil() {
		return []scm.Scmer{}, items[2], true
	}
	params, paramsOK := scmerSlice(paramsExpr)
	if !paramsOK {
		return nil, scm.NewNil(), false
	}
	return params, items[2], true
}

func scanExprIsTrue(v scm.Scmer) bool {
	return v.IsBool() && v.Bool()
}

func scanExprIsOrOf(v scm.Scmer, left, right string) bool {
	if !v.IsSlice() {
		return false
	}
	items := v.Slice()
	if len(items) < 3 || !scanSymbolIs(items[0], "or") {
		return false
	}
	seenLeft := false
	seenRight := false
	for _, item := range items[1:] {
		if item.IsBool() && !item.Bool() {
			continue
		}
		if scanExprIsLambdaParam(item, left, 0) {
			seenLeft = true
			continue
		}
		if scanExprIsLambdaParam(item, right, 1) {
			seenRight = true
			continue
		}
		return false
	}
	return seenLeft && seenRight
}

func scanExprIsLambdaParam(v scm.Scmer, name string, idx int) bool {
	if v.IsNthLocalVar() {
		return int(v.NthLocalVar()) == idx
	}
	s, ok := scanSymbolName(v)
	return ok && s == name
}

func scanSymbolIs(v scm.Scmer, name string) bool {
	s, ok := scanSymbolName(v)
	return ok && s == name
}

func scanOuterReference(v scm.Scmer) (int, scm.Scmer, bool) {
	items, ok := scmerSlice(v)
	if !ok || len(items) != 3 || !scanSymbolIs(items[0], "outer") {
		return 0, scm.NewNil(), false
	}
	depthValue := items[1].WithoutSourceInfo()
	var depth int64
	switch {
	case depthValue.IsInt():
		depth = depthValue.Int()
	case depthValue.IsFloat():
		depth = depthValue.Int()
		if depthValue.Float() != float64(depth) {
			return 0, scm.NewNil(), false
		}
	default:
		return 0, scm.NewNil(), false
	}
	if depth < 0 || int64(int(depth)) != depth {
		return 0, scm.NewNil(), false
	}
	return int(depth), items[2], true
}

func scanSymbolName(v scm.Scmer) (string, bool) {
	v = v.WithoutSourceInfo()
	if v.GetTag() == scm.TagSymbol {
		return v.String(), true
	}
	if declaration := scm.DeclarationForValue(v); declaration != nil && declaration.IsSpecialForm {
		return declaration.Name, true
	}
	if !v.IsSlice() {
		return "", false
	}
	items := v.Slice()
	if len(items) == 2 && items[0].SymbolEquals("quote") && items[1].GetTag() == scm.TagSymbol {
		return items[1].String(), true
	}
	return "", false
}

func scanMapColsHaveSideEffects(v scm.Scmer) bool {
	if v.IsNil() {
		return false
	}
	if !v.IsSlice() {
		return true
	}
	for _, item := range v.Slice() {
		if !item.IsString() {
			return true
		}
		col := item.String()
		if strings.HasPrefix(col, "$") {
			return true
		}
	}
	return false
}

func scanExprMayHaveSideEffects(v scm.Scmer) bool {
	if declaration := scm.DeclarationForValue(v); declaration != nil && declaration.Type != nil && declaration.Type.HasSideEffects {
		return true
	}
	if name, ok := scanSymbolName(v); ok {
		switch name {
		case "set", "define", "insert", "update", "delete", "createcolumn", "dropcolumn", "createtable", "droptable", "createkey", "dropkey", "resultrow", "print", "error", "$update":
			return true
		default:
			return false
		}
	}
	if !v.IsSlice() {
		return false
	}
	for _, item := range v.Slice() {
		if scanExprMayHaveSideEffects(item) {
			return true
		}
	}
	return false
}

func optimizeScanBatch(v []scm.Scmer, oc *scm.OptimizerContext, useResult bool) (scm.Scmer, *scm.TypeDescriptor) {
	if rewritten := tryScanInvariantFilterRewrite(v); !rewritten.IsNil() {
		if result, td, accepted := oc.OptimizeRewrite(scm.NewSlice(v), rewritten, useResult, scm.OptimizerRewriteContract{
			Name: "scan-batch-invariant-filter", PreconditionsMet: true, MaxGrowthNodes: 64,
		}); accepted {
			return result, td
		}
	}
	return optimizeScanShared(v, oc, 8, 11, 12, 13)
}

// scanResult bundles per-shard outputs to minimize allocations and type assertions.
type scanResult struct {
	res            scm.Scmer
	outCount       int64
	inputCount     int64
	candidateCount int64
	err            scanError // err.r != nil indicates an error
}

// scanResultCollector keeps the one-shard path synchronous. Parallel scans
// size their channel from the registered fanout domain; a scan whose
// selected topology contains one shard writes its sole result directly.
type scanResultCollector struct {
	parallel chan scanResult
	solo     scanResult
	soloSet  bool
	soloRead bool
}

func (c *scanResultCollector) prepare(shards int) {
	if shards > 1 {
		c.parallel = make(chan scanResult, shards)
	}
}

func (c *scanResultCollector) send(solo bool, result scanResult) {
	if solo {
		c.solo = result
		c.soloSet = true
		return
	}
	c.parallel <- result
}

func (c *scanResultCollector) finish(done <-chan struct{}) {
	if done != nil {
		<-done
	}
	if c.parallel != nil {
		close(c.parallel)
	}
}

func (c *scanResultCollector) next() (scanResult, bool) {
	if c.parallel != nil {
		result, ok := <-c.parallel
		return result, ok
	}
	if !c.soloSet || c.soloRead {
		return scanResult{}, false
	}
	c.soloRead = true
	return c.solo, true
}

const (
	defaultScanBufferSize     = 1024
	uniquePointScanBufferSize = 8
)

type fullScanIDBuffer struct {
	values [defaultScanBufferSize]uint32
}

type pointScanIDBuffer struct {
	values [uniquePointScanBufferSize]uint32
}

// The index iterator callback makes a dynamically sized []uint32 escape even
// though it is consumed before scan returns. Reuse the two calibrated batch
// sizes instead of paying for a heap allocation on every scan. sync.Pool keeps
// concurrent scans independent and permits the runtime to discard idle memory.
var fullScanIDBufferPool = sync.Pool{
	New: func() any { return new(fullScanIDBuffer) },
}

var pointScanIDBufferPool = sync.Pool{
	New: func() any { return new(pointScanIDBuffer) },
}

func acquireScanIDBuffer(size int) ([]uint32, *fullScanIDBuffer, *pointScanIDBuffer) {
	if size == defaultScanBufferSize {
		buffer := fullScanIDBufferPool.Get().(*fullScanIDBuffer)
		return buffer.values[:], buffer, nil
	}
	if size == uniquePointScanBufferSize {
		buffer := pointScanIDBufferPool.Get().(*pointScanIDBuffer)
		return buffer.values[:], nil, buffer
	}
	return make([]uint32, size), nil, nil
}

func releaseScanIDBuffer(full *fullScanIDBuffer, point *pointScanIDBuffer) {
	if full != nil {
		fullScanIDBufferPool.Put(full)
	}
	if point != nil {
		pointScanIDBufferPool.Put(point)
	}
}

// scanBufferSize keeps full scans batched while avoiding a 4 KiB allocation
// for the common join case where an exact unique key can yield at most one
// currently visible row. A few slots remain for stale index entries left by
// updates; iterateIndex still visits further batches when necessary.
func (t *table) scanBufferSize(access scanAccess) int {
	if t.hasBoundUniquePoint(access) {
		return uniquePointScanBufferSize
	}
	return defaultScanBufferSize
}

func (t *table) hasBoundUniquePoint(access scanAccess) bool {
	for _, unique := range t.Unique {
		if access.exactAdjacent && len(unique.Cols) == access.len() {
			matched := len(unique.Cols) > 0
			for i, column := range unique.Cols {
				if access.boundaryColumn(i) != column || access.values[i].IsNil() {
					matched = false
					break
				}
			}
			if matched {
				return true
			}
			covered := len(unique.Cols) > 0
			for _, column := range unique.Cols {
				matched = false
				for i := 0; i < access.len(); i++ {
					if access.boundaryColumn(i) == column && !access.values[i].IsNil() {
						matched = true
						break
					}
				}
				if !matched {
					covered = false
					break
				}
			}
			if covered {
				return true
			}
			continue
		}
		covered := true
		for _, col := range unique.Cols {
			matched := false
			for i := 0; i < access.len(); i++ {
				spec, _ := access.boundaryParts(i)
				lower := access.boundValue(i, false)
				upper := access.boundValue(i, true)
				if spec.column != col || !matcherKindEqual(spec.analyzer, EqualMatcher) ||
					spec.lowerSlot <= -2 || spec.upperSlot <= -2 || lower.IsNil() || upper.IsNil() ||
					!spec.lowerInclusive || !spec.upperInclusive || !boundaryValueEqual(lower, upper) {
					continue
				}
				matched = true
				break
			}
			if !matched {
				covered = false
				break
			}
		}
		if covered && len(unique.Cols) > 0 {
			return true
		}
	}
	return false
}

func (t *table) hasUniqueColumns(columns []string) bool {
	for _, unique := range t.Unique {
		if len(unique.Cols) != len(columns) {
			continue
		}
		matched := true
		for i, column := range columns {
			if unique.Cols[i] != column {
				matched = false
				break
			}
		}
		if matched && len(columns) > 0 {
			return true
		}
	}
	return false
}

func (t *table) scanExists(currentTx *TxContext, accessSchema scm.Scmer, accessValues []scm.Scmer, conditionCols []string, condition scm.Scmer) bool {
	return t.scanExistsFrom(currentTx, nil, accessSchema, accessValues, conditionCols, condition)
}

func (t *table) scanExistsFrom(currentTx *TxContext, source *recSet, accessSchema scm.Scmer, accessValues []scm.Scmer, conditionCols []string, condition scm.Scmer) bool {
	touchTempColumns(t, conditionCols, nil)
	suffix := scanAccessSegmentFromAnalyzed(appendRecSetBoundary(nil, source))
	access, compiled := scanAccessFromScheme(accessSchema, accessValues, &suffix)
	if !compiled {
		panic("scan_exists received an invalid compiled access schema")
	}
	if access.impossible() {
		return false
	}
	currentTx, columnInput, finishData := t.readDataContext(currentTx, access)
	defer finishData.release()
	ss := SessionStateFromTx(currentTx)
	querySeq := querySeqFromTx(currentTx)
	access.columnInput = columnInput
	executionAccess := access
	for i := 0; i < executionAccess.len(); i++ {
		t.AddPartitioningScore([]string{executionAccess.boundaryColumn(i)}, executionAccess.boundaryAnalyzer(i) != EqualMatcher)
	}
	if topology, shard, single := t.pinSingleShardForScan(executionAccess); single {
		found, scanErr := runDirectSingleShardExists(currentTx, topology, shard, executionAccess, conditionCols, condition, ss, querySeq)
		if scanErr.r != nil {
			panic(scanErr)
		}
		return found
	}

	var values scanResultCollector
	var found atomic.Bool
	done := t.iterateShardsParallel(currentTx, executionAccess, values.prepare, func(s *storageShard, solo bool, acquisitionFailure any) {
		if found.Load() {
			values.send(solo, scanResult{})
			return
		}
		defer func() {
			if r := recover(); r != nil {
				values.send(solo, scanResult{err: scanError{r, string(debug.Stack())}})
			}
		}()
		if acquisitionFailure != nil {
			if delegation, ok := acquisitionFailure.(shardReadDelegation); ok {
				invocation := shardScanInvocation{operator: shardExists, tx: currentTx, access: executionAccess, conditionCols: conditionCols, condition: condition, source: source}
				values.send(solo, invocation.delegate(s, delegation))
				return
			}
			panic(acquisitionFailure)
		}
		// Cancellation contract: check only at the scheduling boundary, before entering
		// the shard. Row execution runs atomically without cancellation checks.
		if ss != nil && ss.IsKilledSeq(querySeq) {
			panic("query killed")
		}
		if s.scanExists(access, conditionCols, condition, currentTx, ss, &found) {
			found.Store(true)
			values.send(solo, scanResult{outCount: 1})
			return
		}
		values.send(solo, scanResult{})
	})
	values.finish(done)

	var scanErr scanError
	for msg, ok := values.next(); ok; msg, ok = values.next() {
		if msg.err.r != nil {
			if scanErr.r == nil {
				scanErr = msg.err
			}
			continue
		}
		if msg.outCount > 0 {
			found.Store(true)
		}
	}
	if scanErr.r != nil {
		panic(scanErr)
	}
	return found.Load()
}

func runDirectSingleShardExists(currentTx *TxContext, topology *tableShardTopology, shard *storageShard, access scanAccess, conditionCols []string, condition scm.Scmer, ss *scm.SessionState, querySeq uint64) (found bool, scanErr scanError) {
	defer topology.releaseOperation()
	defer shard.activeScanners.Add(-1)
	acquiring := true
	defer func() {
		if recovered := recover(); recovered != nil {
			if delegation, ok := recovered.(shardReadDelegation); acquiring && ok {
				invocation := shardScanInvocation{operator: shardExists, tx: currentTx, access: access, conditionCols: conditionCols, condition: condition}
				result := invocation.delegate(shard, delegation)
				found, scanErr = scm.ToBool(result.res), result.err
				return
			}
			scanErr = scanError{recovered, string(debug.Stack())}
		}
	}()
	release := shard.acquireReadForScan(currentTx, topology, nil)
	acquiring = false
	defer release.Release()
	if release.shard != nil {
		shard = release.shard
	}
	if ss != nil && ss.IsKilledSeq(querySeq) {
		panic("query killed")
	}
	if scm.Trace == nil {
		return shard.scanExists(access, conditionCols, condition, currentTx, ss, nil), scanError{}
	}
	scm.Trace.Duration(fmt.Sprintf("%p", shard), "shard", func() {
		found = shard.scanExists(access, conditionCols, condition, currentTx, ss, nil)
	})
	return found, scanError{}
}

// Fused map-reduce implementation based on Scheme callbacks.
func (t *table) scan(currentTx *TxContext, accessSchema scm.Scmer, accessValues []scm.Scmer, conditionCols []string, condition scm.Scmer, callbackCols []string, mapReduce scm.Scmer, neutral scm.Scmer, combine scm.Scmer, isOuter bool) scm.Scmer {
	return t.scanWithBatchFrom(currentTx, nil, accessSchema, accessValues, scanAccess{}, conditionCols, condition, callbackCols, mapReduce, neutral, combine, isOuter, 0, nil)
}

func (t *table) scanWithBatch(currentTx *TxContext, accessSchema scm.Scmer, accessValues []scm.Scmer, conditionCols []string, condition scm.Scmer, callbackCols []string, mapReduce scm.Scmer, neutral scm.Scmer, combine scm.Scmer, isOuter bool, stride int, batchdata []scm.Scmer) scm.Scmer {
	return t.scanWithBatchFrom(currentTx, nil, accessSchema, accessValues, scanAccess{}, conditionCols, condition, callbackCols, mapReduce, neutral, combine, isOuter, stride, batchdata)
}

func runDirectSingleShardScan(currentTx *TxContext, topology *tableShardTopology, shard *storageShard, access scanAccess, conditionCols []string, condition scm.Scmer, callbackCols []string, mapReduce scm.Scmer, neutral scm.Scmer, stride int, batchdata []scm.Scmer, source *recSet, ss *scm.SessionState, querySeq uint64) (result scanResult) {
	acquiring := true
	defer topology.releaseOperation()
	defer shard.activeScanners.Add(-1)
	defer func() {
		if recovered := recover(); recovered != nil {
			if delegation, ok := recovered.(shardReadDelegation); acquiring && ok {
				invocation := shardScanInvocation{tx: currentTx, access: access, conditionCols: conditionCols, condition: condition, callbackCols: callbackCols, mapReduce: mapReduce, neutral: neutral, stride: stride, batchdata: batchdata, source: source}
				result = invocation.delegate(shard, delegation)
			} else {
				result = scanResult{err: scanError{recovered, string(debug.Stack())}}
			}
		}
	}()
	release := shard.acquireReadForScan(currentTx, topology, access.runtime)
	acquiring = false
	defer release.Release()
	if release.shard != nil {
		shard = release.shard
	}
	if ss != nil && ss.IsKilledSeq(querySeq) {
		panic("query killed")
	}
	if scm.Trace == nil {
		result.res, result.outCount, result.candidateCount = shard.scan(access, conditionCols, condition, callbackCols, mapReduce, neutral, stride, batchdata, currentTx, ss, release.mutation != nil)
	} else {
		scm.Trace.Duration(fmt.Sprintf("%p", shard), "shard", func() {
			result.res, result.outCount, result.candidateCount = shard.scan(access, conditionCols, condition, callbackCols, mapReduce, neutral, stride, batchdata, currentTx, ss, release.mutation != nil)
		})
	}
	result.inputCount = int64(shard.main_count) + int64(shard.plannerDeltaRows.Load())
	return result
}

func (t *table) scanWithBatchFrom(currentTx *TxContext, source *recSet, accessSchema scm.Scmer, accessValues []scm.Scmer, requiredAccess scanAccess, conditionCols []string, condition scm.Scmer, callbackCols []string, mapReduce scm.Scmer, neutral scm.Scmer, combine scm.Scmer, isOuter bool, stride int, batchdata []scm.Scmer) scm.Scmer {
	var finishRead nativeTableReadRelease
	var finishWrite func()
	defer func() {
		defer finishRead.release()
		if finishWrite != nil {
			finishWrite()
		}
	}()
	var columnInput nativeTableInput
	if scanMutates(callbackCols) {
		currentTx, finishWrite = t.writeDataContext(currentTx)
		topology := t.pinActiveTopology()
		defer topology.releaseOperation()
		columnInput = t.bindColumnInput(currentTx)
		columnInput.topology = topology
	} else {
		readAccess, compiled := scanAccessFromScheme(accessSchema, accessValues, nil)
		if !compiled {
			panic("scan received an invalid compiled access schema")
		}
		if requiredAccess.len() > 0 || source != nil {
			runtime := readAccess.ensureRuntime()
			runtime.insertAt = 0
			runtime.inserted = scanAccessAsSegment(requiredAccess)
			if source != nil {
				runtime.extra = scanAccessSegmentFromAnalyzed(appendRecSetBoundary(nil, source))
			}
		}
		currentTx, columnInput, finishRead = t.readDataContext(currentTx, readAccess)
	}

	return t.scanWithBatchInput(currentTx, source, accessSchema, accessValues, requiredAccess, conditionCols, condition, callbackCols, mapReduce, neutral, combine, isOuter, stride, batchdata, columnInput)
}

// These coordinates are valid only on the physical generation which
// supplied them. No rows, visibility information or write rights cross here.
type partitionMutationExtent struct {
	Shard       uuid.UUID
	Main, Delta uint32
}

func (s *storageShard) captureMutationExtent(tx *TxContext) partitionMutationExtent {
	locked := s.hasWriteOwnerForTx(tx)
	s.ensureMainCount(locked, tx)
	if !locked {
		s.mu.RLock()
		defer s.mu.RUnlock()
	}
	return partitionMutationExtent{s.uuid, s.main_count, uint32(len(s.deltaRows()))}
}

// Called under the same lock as the scan's fixed row boundary.
func (s *storageShard) mutationUpper(access scanAccess, delta int) uint32 {
	if access.runtime == nil || access.runtime.mutationExtent == nil {
		return s.main_count + uint32(delta)
	}
	bound := access.runtime.mutationExtent
	if bound.Shard != s.uuid || bound.Main != s.main_count || uint32(delta) < bound.Delta {
		panic("partition generation changed during mutation; retry transaction")
	}
	return bound.Main + bound.Delta
}

// Cursor stability must see replacements made before its shard writer was
// acquired. Pinning every partition in an earlier pass can hide both a deleted
// record and its live replacement. Instead the first scan or move to acquire
// each writer registers the boundary, before any of this scan's appends.
// Peers share only this invocation's coordinates, never a writer or row data.
func newCursorExtentOwner(ctx context.Context) scm.Scmer {
	var mu sync.Mutex
	limits := make(map[uuid.UUID]partitionMutationExtent)
	return scm.NewClusterCallback(ctx, func(args ...scm.Scmer) scm.Scmer {
		if len(args) != 3 || !args[0].IsString() || !args[1].IsInt() || !args[2].IsInt() {
			panic("invalid partition writer extent")
		}
		id, err := uuid.Parse(args[0].String())
		main, delta := args[1].Int(), args[2].Int()
		if err != nil || main < 0 || main > int64(^uint32(0)) || delta < 0 || delta > int64(^uint32(0))-main {
			panic("invalid partition writer coordinates")
		}
		mu.Lock()
		defer mu.Unlock()
		if previous, ok := limits[id]; ok {
			if previous.Main != uint32(main) || previous.Delta > uint32(delta) {
				panic("partition generation changed during mutation; retry transaction")
			}
			return scm.NewInt(int64(previous.Delta))
		}
		limits[id] = partitionMutationExtent{id, uint32(main), uint32(delta)}
		return args[2]
	}, nil)
}

// The caller owns M. Never wait for the coordinator under a shard mutex.
func (s *storageShard) registerCursorExtent(tx *TxContext, owner scm.Scmer) *partitionMutationExtent {
	extent := s.captureMutationExtent(tx)
	delta := scm.Apply(owner, scm.NewString(extent.Shard.String()), scm.NewInt(int64(extent.Main)), scm.NewInt(int64(extent.Delta)))
	if !delta.IsInt() || delta.Int() < 0 || delta.Int() > int64(extent.Delta) {
		panic("invalid partition writer boundary")
	}
	extent.Delta = uint32(delta.Int())
	return &extent
}

// A DELETE cannot relocate a row. A complete assignment set also proves
// disjoint writes when no BEFORE program can replace the partition key.
// Unspecified mutation callbacks must allow for a move.
func (t *table) mayMovePartition(tx *TxContext, access scanAccess) bool {
	if access.producerInput.exactEventFor(t, tx, nativeMutationDelete) {
		return false
	}
	if tx == nil || tx.mutationOperation == nil {
		return true
	}
	op := tx.mutationOperation
	op.mu.Lock()
	effect := op.effects[t]
	op.mu.Unlock()
	if effect == nil {
		return true
	}
	if effect.event == nativeMutationDelete {
		return false
	}
	if effect.assignments == nil {
		return true
	}
	for _, dimension := range access.columnInput.topology.dimensions {
		if _, assigned := effect.assignments[dimension.Column]; assigned {
			return true
		}
	}
	return len(t.mutationTriggers(BeforeUpdate, tx.mutationInputFor(t), tx)) != 0
}

// A partition-key UPDATE or a self-insert can append to a shard whose worker
// has not run yet. Capture only the immutable extents before any mapper runs.
// The admitted topology fixes main rows. The normal scan still applies
// visibility, index selection and predicates exactly once on each owner.
func (t *table) partitionMutationLimits(tx *TxContext, access scanAccess) map[uuid.UUID]partitionMutationExtent {
	var mu sync.Mutex
	var failure any
	limits := make(map[uuid.UUID]partitionMutationExtent)
	done := t.iterateShardsParallel(tx, access, nil, func(s *storageShard, _ bool, acquisitionFailure any) {
		defer func() {
			if r := recover(); r != nil {
				mu.Lock()
				if failure == nil {
					failure = r
				}
				mu.Unlock()
			}
		}()
		var extent partitionMutationExtent
		if delegation, ok := acquisitionFailure.(shardReadDelegation); ok {
			result := (shardScanInvocation{operator: shardMutationExtent, tx: tx, access: scanAccess{runtime: &scanAccessRuntime{mutation: true}}}).delegate(s, delegation)
			if result.err.r != nil {
				panic(result.err)
			}
			if !result.res.IsSlice() || len(result.res.Slice()) != 3 {
				panic("missing partition mutation extent")
			}
			fields := result.res.Slice()
			key, err := uuid.Parse(scm.String(fields[0]))
			if err != nil || !fields[1].IsInt() || !fields[2].IsInt() || fields[1].Int() < 0 || fields[2].Int() < 0 || fields[1].Int() > int64(^uint32(0)) || fields[2].Int() > int64(^uint32(0))-fields[1].Int() {
				panic("invalid partition mutation extent")
			}
			extent = partitionMutationExtent{key, uint32(fields[1].Int()), uint32(fields[2].Int())}
		} else if acquisitionFailure != nil {
			panic(acquisitionFailure)
		} else {
			extent = s.captureMutationExtent(tx)
		}
		mu.Lock()
		limits[s.uuid] = extent
		mu.Unlock()
	})
	if done != nil {
		<-done
	}
	if failure != nil {
		panic(failure)
	}
	return limits
}

func (t *table) scanWithBatchInput(currentTx *TxContext, source *recSet, accessSchema scm.Scmer, accessValues []scm.Scmer, requiredAccess scanAccess, conditionCols []string, condition scm.Scmer, callbackCols []string, mapReduce scm.Scmer, neutral scm.Scmer, combine scm.Scmer, isOuter bool, stride int, batchdata []scm.Scmer, columnInput nativeTableInput) scm.Scmer {
	ss := SessionStateFromTx(currentTx)
	querySeq := querySeqFromTx(currentTx)
	hasMutationCallback := false
	for _, c := range callbackCols {
		if c == "$update" || (len(c) > 11 && c[:11] == "$increment:") {
			hasMutationCallback = true
			break
		}
	}
	if hasMutationCallback {
		// Native computed-cache increments do not change a stored base row.
		// Keep their existing admission; CHECK protects the $update sink only.
		for _, column := range callbackCols {
			if column == "$update" {
				t.admitCheckMutation(currentTx, "UPDATE/DELETE")
				break
			}
		}
		releaseAdmission := t.admitNativeMutationCallbacks(currentTx)
		defer releaseAdmission()
		t.beginContributionMutation()
		defer t.endContributionMutation()
		t.mutationMu.Lock()
		defer t.mutationMu.Unlock()
	}
	if t.hasTableLock() {
		t.waitTableLock(ss, querySeqFromTx(currentTx), hasMutationCallback)
	}
	// touch temp columns so CacheManager knows they're still in use
	touchTempColumns(t, conditionCols, callbackCols)
	// Measure analysis time (boundary extraction, sharding hints)
	analyzeStart := time.Now()
	/* analyze query */
	access, compiled := scanAccessFromScheme(accessSchema, accessValues, nil)
	if !compiled {
		panic("scan received an invalid compiled access schema")
	}
	access.columnInput = columnInput
	access.producerInput = requiredAccess.producerInput
	if requiredAccess.runtime != nil && requiredAccess.runtime.initializer != nil {
		access.ensureRuntime().initializer = requiredAccess.runtime.initializer
	}
	if requiredAccess.len() > 0 || source != nil {
		runtime := access.ensureRuntime()
		// Batch join keys are equality seeks, not advisory trailing hooks.
		// Put them before the local access constraints: otherwise a local range
		// can hide the key from the sorted prefix, or a broad local equality
		// index can be scanned afresh for every batch item. Keep every local
		// boundary after the keys; uniqueness never makes its predicate optional.
		runtime.insertAt = 0
		runtime.inserted = scanAccessAsSegment(requiredAccess)
		if source != nil {
			runtime.extra = scanAccessSegmentFromAnalyzed(appendRecSetBoundary(nil, source))
		}
	}
	if access.impossible() {
		if !isOuter {
			return scm.ApplyOnce(neutral, nil)
		}
		nullArgs := make([]scm.Scmer, len(callbackCols)+1)
		nullArgs[0] = scm.ApplyOnce(neutral, nil)
		return scm.Apply(mapReduce, nullArgs...)
	}
	// Unique point probes already have a hard one-row bound. Learning their
	// zero/one outcome adds no useful cardinality class and needlessly invalidates
	// every cached plan on the table after its first lookup.
	if source == nil && requiredAccess.len() == 0 && stride == 0 && !hasMutationCallback && !t.hasBoundUniquePoint(access) &&
		(currentTx == nil || currentTx.Mode != TxACID) && !strings.HasPrefix(t.Name, ".") {
		access.feedback = bindFilterFeedback(access.schema, access.values)
		if access.feedback != nil {
			access.feedback.generation = t.plannerStatsToken.Load()
		}
	}
	executionAccess := access
	if hasMutationCallback && sharedClusterDatabase(t.schema.Name) {
		executionAccess.ensureRuntime().mutation = true
	}
	if Settings.ScanDebugging {
		dbg := fmt.Sprintf("[SCAN] %s.%s", t.schema.Name, t.Name)
		for i := 0; i < executionAccess.len(); i++ {
			dbg += fmt.Sprintf(" %s:[%v..%v]", executionAccess.boundaryColumn(i),
				executionAccess.boundValue(i, false), executionAccess.boundValue(i, true))
		}
		indexBounds := newScanIndexBounds(executionAccess)
		dbg += fmt.Sprintf(" lower-count=%d upper=%v", indexBounds.len(), indexBounds.upperLast())
		fmt.Println(dbg)
	}
	// give sharding hints
	for i := 0; i < executionAccess.len(); i++ {
		t.AddPartitioningScore([]string{executionAccess.boundaryColumn(i)}, executionAccess.boundaryAnalyzer(i) != EqualMatcher)
	}

	analyzeNs := time.Since(analyzeStart).Nanoseconds()
	// Measure execution time (parallel shard scans + collection)
	execStart := time.Now()
	var outCount int64
	var inputCount int64
	var candidateCount int64
	// The initializer is a value or factory. Construct private state here,
	// outside row execution; a worker must never share a mutable neutral with
	// the coordinator or a sibling shard.
	akkumulator := scm.ApplyOnce(neutral, nil)
	hadValue := false
	var scanErr scanError
	if topology, shard, single := t.pinSingleShardForScan(executionAccess); single {
		msg := runDirectSingleShardScan(currentTx, topology, shard, executionAccess, conditionCols, condition, callbackCols, mapReduce, neutral, stride, batchdata, source, ss, querySeq)
		if msg.err.r != nil {
			scanErr = msg.err
		} else {
			inputCount = msg.inputCount
			candidateCount = msg.candidateCount
			outCount = msg.outCount
			if msg.outCount > 0 {
				hadValue = true
				if !combine.IsNil() {
					args := [2]scm.Scmer{akkumulator, msg.res}
					akkumulator = scm.ApplyOnce(combine, args[:])
				}
			}
		}
	} else {
		var limits map[uuid.UUID]partitionMutationExtent
		partitionUpdate := hasMutationCallback && columnInput.topology.mode == ShardModePartition && slices.Contains(callbackCols, "$update")
		distributedUpdate := partitionUpdate && sharedClusterSource(t)
		if distributedUpdate && (currentTx == nil || currentTx.Mode == TxCursorStability) {
			ctx, cancel := context.WithCancel(scanQueryContext(currentTx, context.Background()))
			defer cancel()
			runtime := *executionAccess.runtime
			runtime.cursorExtent = newCursorExtentOwner(ctx)
			executionAccess.runtime = &runtime
		} else if partitionUpdate || executionAccess.producerInput.readsInsertTarget(t, currentTx) {
			limits = t.partitionMutationLimits(currentTx, executionAccess)
		}
		// Serial order prevents local workers from contending for the same
		// destination lock. Distributed updates have no local declaration
		// input to classify assignments. Keep their existing shard fanout,
		// extent ownership and nonblocking destination admission.
		if partitionUpdate && !distributedUpdate && t.mayMovePartition(currentTx, executionAccess) {
			executionAccess.ensureRuntime().partitionMoves = true
		}
		if hasMutationCallback && slices.Contains(callbackCols, "$update") {
			executionAccess.collectDeleteTriggers(t, currentTx)
		}
		var values scanResultCollector
		done := t.iterateShardsParallel(currentTx, executionAccess, values.prepare, func(s *storageShard, solo bool, acquisitionFailure any) {
			defer func() {
				if r := recover(); r != nil {
					values.send(solo, scanResult{err: scanError{r, string(debug.Stack())}})
				}
			}()
			executionAccess := executionAccess
			if limits != nil {
				limit, ok := limits[s.uuid]
				if !ok {
					panic("partition generation changed during mutation")
				}
				var runtime scanAccessRuntime
				if executionAccess.runtime != nil {
					runtime = *executionAccess.runtime
				}
				runtime.mutationExtent = &limit
				executionAccess.runtime = &runtime
			}
			if delegation, ok := acquisitionFailure.(shardReadDelegation); ok {
				invocation := shardScanInvocation{tx: currentTx, access: executionAccess, conditionCols: conditionCols, condition: condition, callbackCols: callbackCols, mapReduce: mapReduce, neutral: neutral, stride: stride, batchdata: batchdata, source: source}
				values.send(solo, invocation.delegate(s, delegation))
				return
			}
			if acquisitionFailure != nil {
				panic(acquisitionFailure)
			}
			// Cancellation contract: check only at the scheduling boundary, before entering
			// the shard. Row execution runs atomically without cancellation checks.
			if ss != nil && ss.IsKilledSeq(querySeq) {
				panic("query killed")
			}
			res, shardOutCount, shardCandidateCount := s.scan(executionAccess, conditionCols, condition, callbackCols, mapReduce, neutral, stride, batchdata, currentTx, ss, executionAccess.runtime != nil && executionAccess.runtime.mutation && sharedClusterSource(s.t))
			inputCount := int64(s.main_count) + int64(s.plannerDeltaRows.Load())
			values.send(solo, scanResult{res: res, outCount: shardOutCount, inputCount: inputCount, candidateCount: shardCandidateCount})
		})
		values.finish(done)
		executionAccess.finishDeleteTriggers()

		if !combine.IsNil() {
			fn := scm.PrepareSerialProc(combine)
			var args [2]scm.Scmer
			for msg, ok := values.next(); ok; msg, ok = values.next() {
				if msg.err.r != nil {
					if scanErr.r == nil {
						scanErr = msg.err
					}
					continue
				}
				if scanErr.r != nil {
					continue
				}
				inputCount += msg.inputCount
				candidateCount += msg.candidateCount
				outCount += msg.outCount
				if msg.outCount > 0 {
					args[0], args[1] = akkumulator, msg.res
					akkumulator = fn.Call(args[:])
					hadValue = true
				}
			}
		} else {
			for msg, ok := values.next(); ok; msg, ok = values.next() {
				if msg.err.r != nil {
					if scanErr.r == nil {
						scanErr = msg.err
					}
					continue
				}
				if scanErr.r != nil {
					continue
				}
				inputCount += msg.inputCount
				candidateCount += msg.candidateCount
				outCount += msg.outCount
				hadValue = hadValue || msg.outCount > 0
			}
		}
	}
	if scanErr.r == nil && !hadValue && isOuter {
		nullArgs := make([]scm.Scmer, len(callbackCols)+1)
		nullArgs[0] = akkumulator
		akkumulator = scm.Apply(mapReduce, nullArgs...)
	}
	if scanErr.r != nil {
		panic(scanErr)
	}
	t.publishFilterFeedback(executionAccess.feedback)
	// log statistics (best-effort, async so it doesn't add latency)
	execNs := time.Since(execStart).Nanoseconds()
	if Settings.ScanDebugging || candidateCount > int64(Settings.AnalyzeMinItems) {
		// Boundaries may live in pooled scan scratch. Encode them before the
		// asynchronous logger starts so no reference outlives this scan.
		indexColsEnc := scanAccessIndexCols(access)
		enqueueScanLog(scanLogEvent{
			schema: t.schema.Name, table: t.Name, indexCols: indexColsEnc,
			inputCount: inputCount, candidateCount: candidateCount, outputCount: outCount,
			analyzeNs: analyzeNs, execNs: execNs, condition: condition,
			conditionCols: conditionCols, encodeCondition: true,
		})
	}
	return akkumulator
}

func (t *storageShard) scanExists(access scanAccess, conditionCols []string, condition scm.Scmer, currentTx *TxContext, ss *scm.SessionState, stop *atomic.Bool) bool {
	_, found := t.scanFirstRecord(access, conditionCols, condition, currentTx, ss, stop)
	return found
}

func (t *storageShard) filterVisibleScanBatch(batch []uint32, visibleUpper uint32, hasMutationCallback bool, currentTx *TxContext, mutationSeen map[uint32]struct{}) int {
	// The visibility policy is uniform across a batch. Keep transaction and
	// mutation dispatch outside the loop that feeds both filter emitters.
	outN := 0
	switch {
	case currentTx != nil && currentTx.Mode == TxACID:
		for _, idx := range batch {
			if idx < visibleUpper && currentTx.IsVisible(t, idx) {
				batch[outN] = idx
				outN++
			}
		}
	case hasMutationCallback:
		// Collection holds the mutation lock. A visible replacement has its
		// own ID. The mapper follows versions changed after collection.
		for _, idx := range batch {
			if idx >= visibleUpper || t.deletions.Get(uint(idx)) {
				continue
			}
			if _, ok := mutationSeen[idx]; ok {
				continue
			}
			mutationSeen[idx] = struct{}{}
			batch[outN] = idx
			outN++
		}
	default:
		for _, idx := range batch {
			if idx < visibleUpper && !t.deletions.Get(uint(idx)) {
				batch[outN] = idx
				outN++
			}
		}
	}
	return outN
}

func (t *storageShard) filterConditionScanBatch(batch []uint32, conditionCols []string, ccols []ColumnStorage, cReaders []ColumnReader, conditionGetters []mapArgGetter, cdataset []scm.Scmer, condition *scm.SerialProc, initializedColumns *nativeColumnInitialInput) int {
	outN := 0
	for _, effectiveIdx := range batch {
		if effectiveIdx < t.main_count {
			for i, reader := range cReaders {
				if getter := conditionGetters[i]; getter != nil {
					cdataset[i] = getter(effectiveIdx, 0)
				} else {
					cdataset[i] = reader.GetValue(effectiveIdx)
				}
			}
		} else {
			for i, col := range conditionCols {
				if getter := conditionGetters[i]; getter != nil {
					cdataset[i] = getter(effectiveIdx, 0)
				} else if _, isProxy := ccols[i].(*StorageComputeProxy); isProxy {
					cdataset[i] = cReaders[i].GetValue(effectiveIdx)
				} else {
					cdataset[i] = t.getDeltaInput(int(effectiveIdx-t.main_count), col, initializedColumns)
				}
			}
		}
		if !scm.ToBool(condition.Call(cdataset)) {
			continue
		}
		batch[outN] = effectiveIdx
		outN++
	}
	return outN
}

func (t *storageShard) filterNativeArgConstantScanBatch(batch []uint32, conditionCols []string, ccols []ColumnStorage, cReaders []ColumnReader, conditionGetters []mapArgGetter, condition *scm.SerialProc, initializedColumns *nativeColumnInitialInput) int {
	argument := int(condition.Argument)
	if argument < 0 || argument >= len(conditionCols) {
		panic("serial filter argument outside condition columns")
	}
	// Passing two interface values directly to an escaping variadic function
	// makes the compiler allocate its argument slice for every row. Keep one
	// caller-owned frame on the stack and overwrite it in the loop instead.
	var call [2]scm.Scmer
	outN := 0
	for _, idx := range batch {
		var value scm.Scmer
		if getter := conditionGetters[argument]; getter != nil {
			value = getter(idx, 0)
		} else if idx < t.main_count {
			value = cReaders[argument].GetValue(idx)
		} else if _, isProxy := ccols[argument].(*StorageComputeProxy); isProxy {
			value = cReaders[argument].GetValue(idx)
		} else {
			value = t.getDeltaInput(int(idx-t.main_count), conditionCols[argument], initializedColumns)
		}
		if condition.ConstantFirst {
			call[0], call[1] = condition.Value, value
		} else {
			call[0], call[1] = value, condition.Value
		}
		if !scm.ToBool(condition.Function(call[:]...)) {
			continue
		}
		batch[outN] = idx
		outN++
	}
	return outN
}

// Estimate accepted main rows still to reduce, including this batch. The
// candidate count precedes visibility and residual filtering. Use the same
// observed selectivity for the unvisited part of the chosen access path.
func remainingScanRows(mainCandidates, visited, accepted int64, batch int) int {
	if visited >= mainCandidates || visited == 0 {
		return batch
	}
	return batch + int(uint64(mainCandidates-visited)*uint64(accepted)/uint64(visited))
}

type typedScanFilter struct {
	columnInput *nativeColumnInitialInput
	shard       *storageShard
	mainCount   uint32
	width       int
	multiFuncs  []scm.JITStorageGetValueMultiFunc
	kernel      scm.JITFilterBufferFunc
	vector      *scm.JITVectorFilter
	mask        []uint64
	values      []scm.Scmer
	pooled      *mapReducerBulkBuffer
}

func (t *storageShard) prepareTypedScanFilter(condition scm.Scmer, ccols []ColumnStorage, cReaders []ColumnReader, estimatedRows int, input *nativeColumnInitialInput, interpreted bool, mapper *ShardMapReducer, acc scm.Scmer) *typedScanFilter {
	if len(ccols) == 0 || estimatedRows <= 0 {
		return nil
	}
	proc := scm.PrepareJITBufferProc(condition, len(ccols))
	if proc == nil {
		return nil
	}
	units, vectorizable := scm.JITVectorExpressionCost(proc.Body)
	costs := scm.CurrentJITCosts()
	minimumRows := costs.FilterBufferBreakEven(units, len(ccols), interpreted)
	if minimumRows > estimatedRows {
		return nil
	}
	if mapper != nil && vectorizable {
		budget := costs.VectorLoopBudget(units, true)
		inputs := vectorColumns(ccols, cReaders)
		if inputs != nil && mapper.prepareVectorReducer(budget, proc, inputs, acc, estimatedRows) {
			return nil
		}
		if kernel := scm.CompileJITVectorFilter(budget, proc, inputs); kernel != nil {
			return &typedScanFilter{columnInput: input, shard: t, mainCount: t.main_count, vector: kernel, mask: make([]uint64, defaultScanBufferSize)}
		}
	}
	valueTypes := make([]uint8, len(ccols))
	multiFuncs := make([]scm.JITStorageGetValueMultiFunc, len(ccols))
	for index, column := range ccols {
		if column == nil || cReaders[index] == nil {
			return nil
		}
		valueType := column.JITValueType()
		if prepared, ok := cReaders[index].(interface{ JITBatchValueType() uint8 }); ok {
			valueType = prepared.JITBatchValueType()
		} else if prepared, ok := cReaders[index].(interface{ JITValueType() uint8 }); ok {
			valueType = prepared.JITValueType()
		}
		if valueType == scm.JITTypeUnknown {
			return nil
		}
		valueTypes[index] = valueType
		multiFuncs[index] = compiledColumnGetValueMulti(cReaders[index])
	}
	kernel := scm.CompileJITFilterBuffer(proc, valueTypes)
	if kernel == nil {
		return nil
	}
	return &typedScanFilter{
		columnInput: input,
		shard:       t, mainCount: t.main_count, width: len(ccols),
		multiFuncs: multiFuncs, kernel: kernel,
	}
}

// A vector load must describe the actual prepared reader. Proxies, overlays
// and nullable encodings must never be bypassed by reading a backing column.
func boundVectorColumn(col ColumnStorage, reader ColumnReader) (scm.JITVectorColumn, bool) {
	owner, ok := col.(interface{ ownsJITReader(ColumnReader) bool })
	if !ok || (reader != col && !owner.ownsJITReader(reader)) || !scm.JITVectorInputType(col.JITValueType()) {
		return nil, false
	}
	return col, true
}

func vectorColumns(cols []ColumnStorage, readers []ColumnReader) []scm.JITVectorColumn {
	var inputs []scm.JITVectorColumn
	for i, col := range cols {
		input, ok := boundVectorColumn(col, readers[i])
		if !ok {
			return nil
		}
		inputs = append(inputs, input)
	}
	return inputs
}

func (filter *typedScanFilter) close() {
	if filter == nil {
		return
	}
	clear(filter.values)
	filter.values = nil
	if filter.pooled != nil {
		clear(filter.pooled.values)
		mapReducerBulkBufferPools[filter.width-1].Put(filter.pooled)
		filter.pooled = nil
	}
	filter.kernel = nil
}

func (filter *typedScanFilter) filterMain(batch []uint32, readers []ColumnReader) int {
	needed := len(batch) * filter.width
	if cap(filter.values) < needed {
		if filter.pooled == nil && filter.width <= inlineMapReducerColumns && needed <= defaultScanBufferSize*filter.width {
			pool := &mapReducerBulkBufferPools[filter.width-1]
			if pooled := pool.Get(); pooled != nil {
				filter.pooled = pooled.(*mapReducerBulkBuffer)
			} else {
				filter.pooled = &mapReducerBulkBuffer{values: make([]scm.Scmer, defaultScanBufferSize*filter.width)}
			}
			filter.values = filter.pooled.values[:needed]
		} else {
			filter.values = make([]scm.Scmer, needed)
		}
	} else {
		filter.values = filter.values[:needed]
	}
	for index, reader := range readers {
		if getValueMulti := filter.multiFuncs[index]; getValueMulti != nil {
			getValueMulti(batch, filter.values[index:], filter.width)
		} else {
			reader.GetValueMulti(batch, filter.values[index:], filter.width)
		}
	}
	return filter.kernel(batch, filter.values)
}

func (filter *typedScanFilter) filterBatch(batch []uint32, visibleUpper uint32, conditionCols []string, ccols []ColumnStorage, cReaders []ColumnReader, conditionGetters []mapArgGetter, cdataset []scm.Scmer, condition *scm.SerialProc) int {
	if filter.vector != nil {
		// Visibility filtering may leave gaps. Never assume that the endpoints
		// alone prove consecutive IDs or that a tail still belongs to main.
		n := consecutiveMainRows(batch[:min(len(batch), len(filter.mask))], filter.mainCount)
		out := 0
		if n > 0 {
			n = filter.vector.Filter(batch[0], filter.mask[:n])
			for i, accepted := range filter.mask[:n] {
				batch[out] = batch[i]
				out += int(accepted & 1)
			}
		}
		if n < len(batch) {
			tail := batch[n:]
			count := filter.shard.filterScanBatchDynamic(tail, conditionCols, ccols, cReaders, conditionGetters, cdataset, condition, filter.columnInput)
			out += copy(batch[out:], tail[:count])
		}
		return out
	}
	// Visibility already checked every ID against this exclusive bound.
	// A main-only snapshot needs no second pass to find delta transitions.
	if visibleUpper <= filter.mainCount {
		return filter.filterMain(batch, cReaders)
	}
	out := 0
	for start := 0; start < len(batch); {
		main := batch[start] < filter.mainCount
		end := start + 1
		for end < len(batch) && (batch[end] < filter.mainCount) == main {
			end++
		}
		selected := 0
		if main {
			selected = filter.filterMain(batch[start:end], cReaders)
		} else {
			selected = filter.shard.filterScanBatchDynamic(batch[start:end], conditionCols, ccols, cReaders, conditionGetters, cdataset, condition, filter.columnInput)
		}
		copy(batch[out:], batch[start:start+selected])
		out += selected
		start = end
	}
	return out
}

func (t *storageShard) filterScanBatchDynamic(batch []uint32, conditionCols []string, ccols []ColumnStorage, cReaders []ColumnReader, conditionGetters []mapArgGetter, cdataset []scm.Scmer, condition *scm.SerialProc, initializedColumns *nativeColumnInitialInput) int {
	if condition.Kind == scm.SerialProcNativeArgConstant {
		return t.filterNativeArgConstantScanBatch(batch, conditionCols, ccols, cReaders, conditionGetters, condition, initializedColumns)
	}
	return t.filterConditionScanBatch(batch, conditionCols, ccols, cReaders, conditionGetters, cdataset, condition, initializedColumns)
}

func (t *storageShard) filterVisibleBatchedScanBatch(batch []uint32, batchIDs []uint32, batchID uint32, visibleUpper uint32, hasMutationCallback bool, currentTx *TxContext, mutationSeen map[uint64]struct{}) int {
	outN := 0
	for _, idx := range batch {
		effectiveIdx := idx
		if effectiveIdx >= visibleUpper {
			continue
		}
		if hasMutationCallback && (currentTx == nil || currentTx.Mode != TxACID) {
			// Candidate collection holds the shard mutation lock. A visible
			// replacement has its own candidate ID; historical tombstones must
			// not trigger a second search of the shard. The callback mapper still
			// follows versions changed after collection (for example by a trigger).
			if t.deletions.Get(uint(effectiveIdx)) {
				continue
			}
			key := uint64(batchID)<<32 | uint64(effectiveIdx)
			if _, ok := mutationSeen[key]; ok {
				continue
			}
			mutationSeen[key] = struct{}{}
		}
		if currentTx != nil && currentTx.Mode == TxACID {
			if !currentTx.IsVisible(t, effectiveIdx) {
				continue
			}
		} else if t.deletions.Get(uint(effectiveIdx)) {
			continue
		}
		batch[outN] = effectiveIdx
		batchIDs[outN] = batchID
		outN++
	}
	return outN
}

func (t *storageShard) scanFirstRecord(access scanAccess, conditionCols []string, condition scm.Scmer, currentTx *TxContext, ss *scm.SessionState, stop *atomic.Bool) (uint32, bool) {
	initializedColumns := t.initializedColumnInput(access.columnInput)
	if ss == nil {
		ss = SessionStateFromTx(currentTx)
	}
	conditionProgram, conditionAlwaysTrue := prepareScanCondition(conditionCols, condition, access, false)

	t.ensureLoaded()
	skipShardReadLock := t.hasWriteOwnerForTx(currentTx)
	t.ensureMainCount(skipShardReadLock, currentTx)
	preparedIndex := t.ensureScanAccessColumns(access, skipShardReadLock, currentTx)

	var ccols []ColumnStorage
	var cReaders []ColumnReader
	var cNeedsCachedReader []bool
	var conditionGetters []mapArgGetter
	var cdataset []scm.Scmer
	if !conditionAlwaysTrue {
		ccols = make([]ColumnStorage, len(conditionCols))
		cReaders = make([]ColumnReader, len(conditionCols))
		cNeedsCachedReader = make([]bool, len(conditionCols))
		conditionGetters = make([]mapArgGetter, len(conditionCols))
		for i, k := range conditionCols {
			if k == "$record_ref" {
				conditionGetters[i] = func(id uint32, _ uint32) scm.Scmer {
					return newRecordRef(t, id)
				}
				continue
			}
			if k == "$recset_contains" {
				fnptr := recSetContainsClosure(t, recSetBoundaryMatch(access, t.t))
				conditionGetters[i] = func(id uint32, _ uint32) scm.Scmer {
					return scm.NewClosure(fnptr, id)
				}
				continue
			}
			ccols[i] = t.getColumnStorageInput(k, skipShardReadLock, initializedColumns, currentTx)
			cReaders[i] = newCachedColumnReaderTx(ccols[i], currentTx, false, ReadAuto|readOperatorOwned, t.t, access.columnInput)
			defer ReleaseColumnReader(cReaders[i])
			cNeedsCachedReader[i] = columnReaderRequiresBinding(ccols[i], cReaders[i])
		}
		cdataset = make([]scm.Scmer, len(conditionCols))
	}
	locked := false
	if !skipShardReadLock {
		t.mu.RLock()
		locked = true
		if t.t.hasTableLock() {
			t.mu.RUnlock()
			locked = false
			t.t.waitTableLock(ss, querySeqFromTx(currentTx), false)
			t.mu.RLock()
			locked = true
		}
	}
	defer func() {
		if locked {
			t.mu.RUnlock()
		}
	}()

	acidMode := currentTx != nil && currentTx.Mode == TxACID
	mainCount := t.main_count
	maxInsertIndex := len(t.deltaRows())
	visibleUpper := mainCount + uint32(maxInsertIndex)
	found := false
	var foundID uint32

	buf, pooledFullBuf, pooledPointBuf := acquireScanIDBuffer(uniquePointScanBufferSize)
	defer releaseScanIDBuffer(pooledFullBuf, pooledPointBuf)
	t.iterateIndex(currentTx, access, preparedIndex, maxInsertIndex, buf, 1, nil, func(batch []uint32) bool {
		if stop != nil && stop.Load() {
			return false
		}
		if conditionAlwaysTrue {
			for _, idx := range batch {
				if idx >= visibleUpper {
					continue
				}
				if acidMode {
					if !currentTx.IsVisible(t, idx) {
						continue
					}
				} else if t.deletions.Get(uint(idx)) {
					continue
				}
				found = true
				foundID = idx
				return false
			}
			return true
		}
		if conditionProgram.Kind == scm.SerialProcNativeArgConstant {
			var candidate [1]uint32
			for _, idx := range batch {
				if idx >= visibleUpper {
					continue
				}
				if acidMode {
					if !currentTx.IsVisible(t, idx) {
						continue
					}
				} else if t.deletions.Get(uint(idx)) {
					continue
				}
				candidate[0] = idx
				if t.filterNativeArgConstantScanBatch(candidate[:], conditionCols, ccols, cReaders, conditionGetters, &conditionProgram, initializedColumns) == 0 {
					continue
				}
				found = true
				foundID = idx
				return false
			}
			return true
		}
		for _, idx := range batch {
			if idx >= visibleUpper {
				continue
			}
			if acidMode {
				if !currentTx.IsVisible(t, idx) {
					continue
				}
			} else if t.deletions.Get(uint(idx)) {
				continue
			}
			if idx < mainCount {
				for i, c := range cReaders {
					if getter := conditionGetters[i]; getter != nil {
						cdataset[i] = getter(idx, 0)
					} else if cNeedsCachedReader[i] {
						cdataset[i] = c.GetValue(idx)
					} else {
						cdataset[i] = ccols[i].GetValue(idx)
					}
				}
			} else {
				for i, col := range conditionCols {
					if getter := conditionGetters[i]; getter != nil {
						cdataset[i] = getter(idx, 0)
					} else if _, isProxy := ccols[i].(*StorageComputeProxy); isProxy {
						cdataset[i] = cReaders[i].GetValue(idx)
					} else {
						cdataset[i] = t.getDeltaInput(int(idx-mainCount), col, initializedColumns)
					}
				}
			}
			if scm.ToBool(conditionProgram.Call(cdataset)) {
				found = true
				foundID = idx
				return false
			}
		}
		return true
	})

	return foundID, found
}

func (t *storageShard) scan(access scanAccess, conditionCols []string, condition scm.Scmer, callbackCols []string, mapReduce scm.Scmer, neutral scm.Scmer, stride int, batchdata []scm.Scmer, currentTx *TxContext, ss *scm.SessionState, writeAcquired bool) (scm.Scmer, int64, int64) {
	initializedColumns := t.initializedColumnInput(access.columnInput)
	if scanMutates(callbackCols) && !writeAcquired {
		writeAccess := t.GetWrite(currentTx)
		defer writeAccess.Release()
		t = writeAccess.shard
	}

	if access.runtime != nil && !access.runtime.cursorExtent.IsNil() {
		runtime := *access.runtime
		runtime.mutationExtent = t.registerCursorExtent(currentTx, runtime.cursorExtent)
		access.runtime = &runtime
	}
	var mutationGuard *uniqueWriteGuard
	input := currentTx.mutationInputFor(t.t)
	programInput := mutationTriggerProgramInput(input)
	if scanMutates(callbackCols) && activeReplication(t.t.schema) == nil &&
		(programInput != nil && len(programInput.beforeUpdate) != 0 ||
			programInput == nil && len(t.t.Triggers) != 0 && len(t.t.GetTriggers(BeforeUpdate, nil, nativeTriggerProfileFor(currentTx), nil)) != 0) {
		mutationGuard = t.mutationGuard(currentTx)
		mutationGuard.input = input
		defer mutationGuard.release()
	}

	if stride > 0 {
		return t.scanBatch(access, conditionCols, condition, callbackCols, mapReduce, neutral, stride, batchdata, currentTx, ss, mutationGuard)
	}
	akkumulator := scm.ApplyOnce(neutral, nil)
	var outCount int64
	var candidateCount int64
	if ss == nil {
		ss = SessionStateFromTx(currentTx)
	}

	hasMutationCallback := false
	for _, c := range callbackCols {
		if c == "$update" || (len(c) > 11 && c[:11] == "$increment:") {
			hasMutationCallback = true
			break
		}
	}
	// An index may return a historical record ID that visibility resolution
	// forwards to a newer primary record whose predicate columns changed. A
	// read may trust its exact access proof, but a mutation must recheck the
	// visible row before applying update/delete pseudo-columns.
	conditionProgram, conditionAlwaysTrue := prepareScanCondition(conditionCols, condition, access, hasMutationCallback)

	// Ensure shard is loaded from disk before accessing columns.
	// ensureLoaded() must run before getColumnStorageInput so that COLD
	// shards have their column map populated by load(t) first.
	// ensureMainCount then loads at least one column to initialize main_count.
	t.ensureLoaded()
	t.ensureMainCount(false, currentTx)
	preparedIndex := t.ensureScanAccessColumns(access, false, currentTx)
	// Most scans do not read an ordered computed column. Keep discovery on the
	// caller's stack and inspect the two existing column slices directly, so the
	// correctness preflight below adds no heap work to an ordinary scan.
	var orderedProxies []*StorageComputeProxy
	if t.hasOrderedScanProxy(conditionCols, currentTx, initializedColumns) || t.hasOrderedScanProxy(callbackCols, currentTx, initializedColumns) {
		var orderedProxyStorage [4]*StorageComputeProxy
		orderedProxies = t.appendOrderedScanProxies(orderedProxyStorage[:0], conditionCols, currentTx, initializedColumns)
		orderedProxies = t.appendOrderedScanProxies(orderedProxies, callbackCols, currentTx, initializedColumns)
	}
	prepareOrdered := func() {
		if len(orderedProxies) == 0 {
			return
		}
		t.mu.RLock()
		upper := t.main_count + uint32(len(t.deltaRows()))
		recids := make([]uint32, 0, upper)
		for id := uint32(0); id < upper; id++ {
			if currentTx != nil && currentTx.Mode == TxACID {
				if !currentTx.IsVisible(t, id) {
					continue
				}
			} else if t.deletions.Get(uint(id)) {
				continue
			}
			recids = append(recids, id)
		}
		t.mu.RUnlock()
		for _, proxy := range orderedProxies {
			for _, id := range recids {
				if !proxy.validMask.AtomicGet(uint(id)) {
					proxy.valueFromInput(currentTx, id, false, ReadAuto, access.columnInput)
				}
			}
		}
	}
	orderedReadyLocked := func() bool {
		if len(orderedProxies) == 0 {
			return true
		}
		upper := t.main_count + uint32(len(t.deltaRows()))
		for id := uint32(0); id < upper; id++ {
			if currentTx != nil && currentTx.Mode == TxACID {
				if !currentTx.IsVisible(t, id) {
					continue
				}
			} else if t.deletions.Get(uint(id)) {
				continue
			}
			for _, proxy := range orderedProxies {
				if !proxy.validMask.AtomicGet(uint(id)) {
					return false
				}
			}
		}
		return true
	}
	ownsWrite := false
	lockMutationExclusively := hasMutationCallback && !ownsWrite
	writeLocked := false
	txWriteOwned := false
	if lockMutationExclusively {
		for {
			prepareOrdered()
			t.lockForMutation(currentTx, nil)
			if orderedReadyLocked() {
				writeLocked = true
				break
			}
			t.mu.Unlock()
		}
		defer func() {
			if txWriteOwned {
				currentTx.ExitShardWrite(t)
			}
			if writeLocked {
				t.mu.Unlock()
			}
		}()
		if currentTx != nil {
			currentTx.EnterShardWrite(t)
			txWriteOwned = true
		}
	}
	skipShardReadLock := ownsWrite || lockMutationExclusively

	// condition column readers
	var ccols []ColumnStorage
	var cReaders []ColumnReader
	var conditionGetters []mapArgGetter
	var cdataset []scm.Scmer
	if !conditionAlwaysTrue {
		ccols = make([]ColumnStorage, len(conditionCols))
		cReaders = make([]ColumnReader, len(conditionCols))
		conditionGetters = make([]mapArgGetter, len(conditionCols))
		for i, k := range conditionCols {
			if k == "$record_ref" {
				conditionGetters[i] = func(id uint32, _ uint32) scm.Scmer {
					return newRecordRef(t, id)
				}
				continue
			}
			if k == "$recset_contains" {
				fnptr := recSetContainsClosure(t, recSetBoundaryMatch(access, t.t))
				getter := func(id uint32, batchid uint32) scm.Scmer {
					return scm.NewClosure(fnptr, id)
				}
				conditionGetters[i] = getter
				continue
			}
			ccols[i] = t.getColumnStorageInput(k, skipShardReadLock, initializedColumns, currentTx)
			cReaders[i] = newCachedColumnReaderTx(ccols[i], currentTx, false, filterColumnReadHints(ccols[i], access, k, t.main_count)|readOperatorOwned, t.t, access.columnInput)
			defer ReleaseColumnReader(cReaders[i])
		}
		cdataset = make([]scm.Scmer, len(conditionCols))
	}
	// MapReducer for the fused callback phase (builds column readers internally)
	var mapperStorage ShardMapReducer
	mapper := &mapperStorage
	if mapReducerCanUseReadWorkspace(callbackCols) {
		mapperWorkspace := acquireShardMapReducerWorkspace()
		defer releaseShardMapReducerWorkspace(mapperWorkspace)
		prepareReadMapReducerStorage(&mapperStorage, mapperWorkspace, len(callbackCols))
		t.initReadMapReducer(&mapperStorage, callbackCols, mapReduce, skipShardReadLock, currentTx, access.columnInput)
	} else {
		mapper = t.OpenMapReducer(callbackCols, mapReduce, skipShardReadLock, 0, nil, currentTx, access.columnInput)
	}
	mapper.uniqueGuard = mutationGuard
	if access.runtime != nil {
		mapper.cursorExtent = access.runtime.cursorExtent
	}
	mapper.exactUpdate = mapper.exactUpdate || access.producerInput.exactEventFor(t.t, currentTx, nativeMutationUpdate)
	defer mapper.Close()
	estimatedFilterRows := int(t.main_count)
	var typedFilter *typedScanFilter
	// Shard population is not an estimate of an index range's candidates.
	// Only full scans can use it to amortize a scan-local compilation.
	if !conditionAlwaysTrue && access.len() == 0 && estimatedFilterRows > defaultScanBufferSize {
		calibration := scm.CurrentJITCosts()
		interpreted := conditionProgram.Kind == scm.SerialProcGeneral
		if calibration.Enabled && (interpreted || estimatedFilterRows >= calibration.FilterBufferMinimumRows) {
			var fusion *ShardMapReducer
			if !hasMutationCallback {
				fusion = mapper
			}
			typedFilter = t.prepareTypedScanFilter(condition, ccols, cReaders, estimatedFilterRows, initializedColumns, interpreted, fusion, akkumulator)
		}
	}
	defer func() { typedFilter.close() }()

	// Use a guarded lock that will always be released on panic to avoid leaked locks.
	locked := false
	if !skipShardReadLock {
		acquireVerifiedReadLock := func() {
			for {
				prepareOrdered()
				t.mu.RLock()
				if orderedReadyLocked() {
					locked = true
					return
				}
				t.mu.RUnlock()
			}
		}
		acquireVerifiedReadLock()
		// Table lock check must happen AFTER shard RLock to close the TOCTOU window:
		// WRITE publication holds every shard write lock, so a scan that gets past
		// RLock observes it. READ locks do not block ordinary scans.
		if t.t.hasTableLock() {
			t.mu.RUnlock()
			locked = false
			t.t.waitTableLock(ss, querySeqFromTx(currentTx), hasMutationCallback)
			// A writer may have invalidated an ordered value while this scan was
			// waiting. Prepare and verify again instead of blindly reacquiring RLock.
			acquireVerifiedReadLock()
		}
	}
	defer func() {
		if locked {
			t.mu.RUnlock()
		}
	}()
	maxInsertIndex := len(t.deltaRows())
	feedbackPopulation := int64(t.main_count) + int64(maxInsertIndex) - int64(t.deletions.Count())
	var feedbackCandidates int64
	visibleUpper := t.mutationUpper(access, maxInsertIndex)
	var pendingRecids []uint32
	var mutationSeen map[uint32]struct{}
	if hasMutationCallback {
		mutationSeen = make(map[uint32]struct{}, 128)
	}

	// filter phase: iterateIndex fills the reusable buffer, callback filters in-place and flushes to MapReducer
	buf, pooledFullBuf, pooledPointBuf := acquireScanIDBuffer(t.t.scanBufferSize(access))
	defer releaseScanIDBuffer(pooledFullBuf, pooledPointBuf)
	hadValue := false

	// A lone sorted range has an exact active-index candidate span. A lone
	// RecSet has its own cardinality. Do not infer a horizon from shard size
	// for restricted scans, composite bounds, cold indexes or candidate hooks.
	type scanHorizon struct {
		span      int64
		active    bool
		attempted bool
	}
	var horizon *scanHorizon
	var candidateSpan *int64
	var selectedIndex func(*StorageIndex, bool)
	mainCandidates := int64(0)
	if access.len() == 0 {
		mainCandidates = int64(mapper.mainCount)
	}
	estimateReducer := mapper.needsScanEstimate()
	if !hasMutationCallback && access.len() == 1 && (estimateReducer || (!conditionAlwaysTrue && scm.CurrentJITCosts().Enabled)) {
		horizon = &scanHorizon{span: -1}
		candidateSpan = &horizon.span
		selectedIndex = func(_ *StorageIndex, active bool) { horizon.active = active }
	}
	t.iterateIndexEx(currentTx, access, preparedIndex, maxInsertIndex, buf, 1, false, nil, nil, candidateSpan,
		selectedIndex, func(batch []uint32) bool {
			if horizon != nil && !horizon.attempted {
				horizon.attempted = true
				if part, found := smallestRecSetBoundary(access, t); found {
					if part != nil {
						mainCandidates = max(int64(0), part.count-int64(maxInsertIndex))
					}
				} else if horizon.active && access.boundaryAnalyzer(0).IsSorted() {
					mainCandidates = max(int64(0), horizon.span-int64(maxInsertIndex))
				}
				if !conditionAlwaysTrue && mainCandidates > defaultScanBufferSize {
					typedFilter = t.prepareTypedScanFilter(condition, ccols, cReaders, int(mainCandidates), initializedColumns, conditionProgram.Kind == scm.SerialProcGeneral, nil, akkumulator)
				}
				if !estimateReducer {
					mainCandidates = 0
				}
			}
			candidateCount += int64(len(batch))
			outN := t.filterVisibleScanBatch(batch, visibleUpper, hasMutationCallback, currentTx, mutationSeen)
			feedbackCandidates += int64(outN)
			// A fused predicate consumes only visible, contiguous main rows.
			// The scalar suffix retains original row order and delta semantics.
			if mapper.filteredVector != nil && outN > 0 {
				var consumed, hits int
				akkumulator, consumed, hits = mapper.reduceVisiblePrefix(akkumulator, batch[:outN])
				outCount += int64(hits)
				hadValue = hadValue || hits != 0
				batch = batch[consumed:]
				outN -= consumed
			}
			if !conditionAlwaysTrue && outN > 0 {
				if typedFilter != nil {
					outN = typedFilter.filterBatch(batch[:outN], visibleUpper, conditionCols, ccols, cReaders, conditionGetters, cdataset, &conditionProgram)
				} else {
					outN = t.filterScanBatchDynamic(batch[:outN], conditionCols, ccols, cReaders, conditionGetters, cdataset, &conditionProgram, initializedColumns)
				}
			}
			if outN > 0 {
				if hasMutationCallback {
					pendingRecids = append(pendingRecids, batch[:outN]...)
					outCount += int64(outN)
					hadValue = true
				} else {
					// release lock for the fused callback (UpdateFunction needs write lock)
					if locked {
						t.mu.RUnlock()
						locked = false
					}
					outCount += int64(outN)
					if mainCandidates > 0 {
						mapper.bufferRemainingRows = remainingScanRows(mainCandidates, candidateCount, outCount, outN)
					}
					akkumulator = mapper.Stream(akkumulator, batch[:outN], nil)
					hadValue = true
					if !skipShardReadLock {
						t.mu.RLock()
						locked = true
					}
				}
			}
			return true
		})

	// finished reading
	if locked {
		t.mu.RUnlock()
		locked = false
	}
	if !hadValue {
		// Release locks before flushing trigger batch
		if locked {
			t.mu.RUnlock()
			locked = false
		}
		access.flushScanEffects(mapper)
		if feedbackCandidates <= feedbackPopulation {
			t.filterFeedback.observe(access.feedback, feedbackPopulation, outCount, feedbackCandidates)
		}
		return scm.NewNil(), outCount, candidateCount
	}
	if hasMutationCallback && len(pendingRecids) > 0 {
		if len(pendingRecids) <= maxInsertIndex {
			mapper.repeatDistance = len(pendingRecids)
		}
		t.retainMutationSource(currentTx, access.producerInput, callbackCols)
		// Release exclusive lock before the fused callback: it may contain
		// nested scans on the same table (e.g. EXISTS inside UPDATE).
		// The mapper re-acquires mu.Lock() per batch internally via
		// processMainBlock/processDeltaBlock when shardWriteLocked=false.
		// Table-level mutationMu still serializes concurrent mutations.
		if writeLocked {
			if txWriteOwned {
				currentTx.ExitShardWrite(t)
				txWriteOwned = false
			}
			t.mu.Unlock()
			writeLocked = false
			mapper.SetShardWriteLocked(false)
		}
		for i := 0; i < len(pendingRecids); i += len(buf) {
			j := i + len(buf)
			if j > len(pendingRecids) {
				j = len(pendingRecids)
			}
			akkumulator = mapper.Stream(akkumulator, pendingRecids[i:j], nil)
		}
	}
	// Release locks before flushing trigger batch to avoid deadlocks
	// (trigger handlers may scan other tables that need locks)
	if locked {
		t.mu.RUnlock()
		locked = false
	}
	if writeLocked {
		if txWriteOwned {
			currentTx.ExitShardWrite(t)
			txWriteOwned = false
		}
		t.mu.Unlock()
		writeLocked = false
	}
	access.flushScanEffects(mapper)
	if feedbackCandidates <= feedbackPopulation {
		t.filterFeedback.observe(access.feedback, feedbackPopulation, outCount, feedbackCandidates)
	}
	return akkumulator, outCount, candidateCount
}

// appendOrderedScanProxies appends the ORC-backed columns that a scan may read.
// They must be made valid before the shard lock is acquired: an on-demand ORC
// repair takes shard write locks and therefore cannot run under a scan-held
// shard read or write lock. The caller supplies stack capacity for the normal
// case; linear deduplication is cheaper than allocating a map for a handful of
// projected columns.
func (t *storageShard) appendOrderedScanProxies(result []*StorageComputeProxy, cols []string, currentTx *TxContext, initializedColumns *nativeColumnInitialInput) []*StorageComputeProxy {
	for _, col := range cols {
		if col == "$recset_contains" || col == "$recmap_call" || col == "$record_ref" || col == "$update" || col == "$break" ||
			strings.HasPrefix(col, "NEW.") || strings.HasPrefix(col, "$invalidate:") ||
			strings.HasPrefix(col, "$increment:") || strings.HasPrefix(col, "$set:") {
			continue
		}
		if _, ok := parseBatchPseudoColName(col); ok {
			continue
		}
		proxy, ok := t.getColumnStorageInput(col, false, initializedColumns, currentTx).(*StorageComputeProxy)
		if !ok || !proxy.isOrdered {
			continue
		}
		seen := false
		for _, existing := range result {
			if existing == proxy {
				seen = true
				break
			}
		}
		if seen {
			continue
		}
		result = append(result, proxy)
	}
	return result
}

// hasOrderedScanProxy keeps the overwhelmingly common non-ORC path free of
// proxy-list storage. It deliberately performs only the same stable column
// lookup appendOrderedScanProxies would perform; ORC scans pay the second pass.
func (t *storageShard) hasOrderedScanProxy(cols []string, currentTx *TxContext, initializedColumns *nativeColumnInitialInput) bool {
	if !t.t.hasOrderedColumns.Load() {
		return false
	}
	for _, col := range cols {
		if col == "$recset_contains" || col == "$recmap_call" || col == "$record_ref" || col == "$update" || col == "$break" ||
			strings.HasPrefix(col, "NEW.") || strings.HasPrefix(col, "$invalidate:") ||
			strings.HasPrefix(col, "$increment:") || strings.HasPrefix(col, "$set:") {
			continue
		}
		if _, ok := parseBatchPseudoColName(col); ok {
			continue
		}
		proxy, ok := t.getColumnStorageInput(col, false, initializedColumns, currentTx).(*StorageComputeProxy)
		if ok && proxy.isOrdered {
			return true
		}
	}
	return false
}

func (t *storageShard) scanBatch(access scanAccess, conditionCols []string, condition scm.Scmer, callbackCols []string, mapReduce scm.Scmer, neutral scm.Scmer, stride int, batchdata []scm.Scmer, currentTx *TxContext, ss *scm.SessionState, mutationGuard *uniqueWriteGuard) (scm.Scmer, int64, int64) {
	initializedColumns := t.initializedColumnInput(access.columnInput)
	akkumulator := scm.ApplyOnce(neutral, nil)
	var outCount int64
	var candidateCount int64
	if ss == nil {
		ss = SessionStateFromTx(currentTx)
	}

	hasMutationCallback := false
	for _, c := range callbackCols {
		if c == "$update" || (len(c) > 11 && c[:11] == "$increment:") {
			hasMutationCallback = true
			break
		}
	}
	conditionProgram, conditionAlwaysTrue := prepareScanCondition(conditionCols, condition, access, hasMutationCallback)

	t.ensureLoaded()
	ownsWrite := false
	lockMutationExclusively := hasMutationCallback && !ownsWrite
	writeLocked := false
	txWriteOwned := false
	if lockMutationExclusively {
		t.lockForMutation(currentTx, nil)
		writeLocked = true
		defer func() {
			if txWriteOwned {
				currentTx.ExitShardWrite(t)
			}
			if writeLocked {
				t.mu.Unlock()
			}
		}()
		if currentTx != nil {
			currentTx.EnterShardWrite(t)
			txWriteOwned = true
		}
	}
	skipShardReadLock := ownsWrite || lockMutationExclusively
	t.ensureMainCount(skipShardReadLock, currentTx)
	preparedIndex := t.ensureScanAccessColumns(access, skipShardReadLock, currentTx)

	var ccols []ColumnStorage
	var cReaders []ColumnReader
	var cNeedsCachedReader []bool
	var conditionBatchSubidx []int
	var conditionGetters []mapArgGetter
	var cdataset []scm.Scmer
	if !conditionAlwaysTrue {
		ccols = make([]ColumnStorage, len(conditionCols))
		cReaders = make([]ColumnReader, len(conditionCols))
		cNeedsCachedReader = make([]bool, len(conditionCols))
		conditionBatchSubidx = make([]int, len(conditionCols))
		conditionGetters = make([]mapArgGetter, len(conditionCols))
		for i, k := range conditionCols {
			if k == "$record_ref" {
				conditionGetters[i] = func(id uint32, _ uint32) scm.Scmer {
					return newRecordRef(t, id)
				}
				continue
			}
			if k == "$recset_contains" {
				fnptr := recSetContainsClosure(t, recSetBoundaryMatch(access, t.t))
				conditionGetters[i] = func(id uint32, _ uint32) scm.Scmer {
					return scm.NewClosure(fnptr, id)
				}
				continue
			}
			if subidx, ok := parseBatchPseudoColName(k); ok {
				conditionBatchSubidx[i] = subidx + 1
				continue
			}
			ccols[i] = t.getColumnStorageInput(k, skipShardReadLock, initializedColumns, currentTx)
			cReaders[i] = newCachedColumnReaderTx(ccols[i], currentTx, false, filterColumnReadHints(ccols[i], access, k, t.main_count)|readOperatorOwned, t.t, access.columnInput)
			defer ReleaseColumnReader(cReaders[i])
			cNeedsCachedReader[i] = columnReaderRequiresBinding(ccols[i], cReaders[i])
		}
		cdataset = make([]scm.Scmer, len(conditionCols))
	}

	var mapperStorage ShardMapReducer
	mapper := &mapperStorage
	if mapReducerCanUseReadWorkspace(callbackCols) {
		mapperWorkspace := acquireShardMapReducerWorkspace()
		defer releaseShardMapReducerWorkspace(mapperWorkspace)
		prepareReadMapReducerStorage(&mapperStorage, mapperWorkspace, len(callbackCols))
		t.initReadMapReducer(&mapperStorage, callbackCols, mapReduce, skipShardReadLock, currentTx, access.columnInput)
	} else {
		mapper = t.OpenMapReducer(callbackCols, mapReduce, skipShardReadLock, stride, batchdata, currentTx, access.columnInput)
	}
	mapper.uniqueGuard = mutationGuard
	if access.runtime != nil {
		mapper.cursorExtent = access.runtime.cursorExtent
	}
	mapper.exactUpdate = mapper.exactUpdate || access.producerInput.exactEventFor(t.t, currentTx, nativeMutationUpdate)
	defer mapper.Close()

	locked := false
	if !skipShardReadLock {
		t.mu.RLock()
		locked = true
		if t.t.hasTableLock() {
			t.mu.RUnlock()
			locked = false
			t.t.waitTableLock(ss, querySeqFromTx(currentTx), hasMutationCallback)
			t.mu.RLock()
			locked = true
		}
	}
	defer func() {
		if locked {
			t.mu.RUnlock()
		}
	}()
	maxInsertIndex := len(t.deltaRows())
	visibleUpper := t.mutationUpper(access, maxInsertIndex)
	var pendingRecids []uint32
	var pendingBatchids []uint32
	var mutationSeen map[uint64]struct{}
	if hasMutationCallback {
		mutationSeen = make(map[uint64]struct{}, 128)
	}

	buf, pooledFullBuf, pooledPointBuf := acquireScanIDBuffer(defaultScanBufferSize)
	defer releaseScanIDBuffer(pooledFullBuf, pooledPointBuf)
	var batchBuf [1024]uint32
	hadValue := false
	batchCount := len(batchdata) / stride
	for batchid := 0; batchid < batchCount; batchid++ {
		if access.impossibleBatch(stride, batchdata, batchid) {
			continue
		}
		currentBoundaries := access.withBatch(stride, batchdata, batchid)

		currentBoundaries.columnInput = access.columnInput
		t.iterateIndex(currentTx, currentBoundaries, preparedIndex, maxInsertIndex, buf, 1, nil, func(batch []uint32) bool {
			candidateCount += int64(len(batch))
			outN := t.filterVisibleBatchedScanBatch(batch, batchBuf[:], uint32(batchid), visibleUpper, hasMutationCallback, currentTx, mutationSeen)
			if !conditionAlwaysTrue {
				filteredN := 0
				for _, effectiveIdx := range batch[:outN] {
					if effectiveIdx < t.main_count {
						for i, k := range ccols {
							if subidx := conditionBatchSubidx[i] - 1; subidx >= 0 {
								cdataset[i] = batchdata[batchid*stride+subidx]
							} else if getter := conditionGetters[i]; getter != nil {
								cdataset[i] = getter(effectiveIdx, uint32(batchid))
							} else if cNeedsCachedReader[i] {
								cdataset[i] = cReaders[i].GetValue(effectiveIdx)
							} else {
								cdataset[i] = k.GetValue(effectiveIdx)
							}
						}
					} else {
						for i, k := range conditionCols {
							if subidx := conditionBatchSubidx[i] - 1; subidx >= 0 {
								cdataset[i] = batchdata[batchid*stride+subidx]
							} else if getter := conditionGetters[i]; getter != nil {
								cdataset[i] = getter(effectiveIdx, uint32(batchid))
							} else if _, isProxy := ccols[i].(*StorageComputeProxy); isProxy {
								cdataset[i] = cReaders[i].GetValue(effectiveIdx)
							} else {
								cdataset[i] = t.getDeltaInput(int(effectiveIdx-t.main_count), k, initializedColumns)
							}
						}
					}
					if !scm.ToBool(conditionProgram.Call(cdataset)) {
						continue
					}
					batch[filteredN] = effectiveIdx
					filteredN++
				}
				outN = filteredN
			}
			if outN > 0 {
				if hasMutationCallback {
					pendingRecids = append(pendingRecids, batch[:outN]...)
					pendingBatchids = append(pendingBatchids, batchBuf[:outN]...)
					outCount += int64(outN)
					hadValue = true
				} else {
					if locked {
						t.mu.RUnlock()
						locked = false
					}
					outCount += int64(outN)
					akkumulator = mapper.Stream(akkumulator, batch[:outN], batchBuf[:outN])
					hadValue = true
					if !skipShardReadLock {
						t.mu.RLock()
						locked = true
					}
				}
			}
			return true
		})
	}

	if locked {
		t.mu.RUnlock()
		locked = false
	}
	if !hadValue {
		access.flushScanEffects(mapper)
		return scm.NewNil(), outCount, candidateCount
	}
	if hasMutationCallback && len(pendingRecids) > 0 {
		if len(pendingRecids) <= maxInsertIndex {
			mapper.repeatDistance = len(pendingRecids)
		}
		t.retainMutationSource(currentTx, access.producerInput, callbackCols)
		if writeLocked {
			if txWriteOwned {
				currentTx.ExitShardWrite(t)
				txWriteOwned = false
			}
			t.mu.Unlock()
			writeLocked = false
			mapper.SetShardWriteLocked(false)
		}
		for i := 0; i < len(pendingRecids); i += len(buf) {
			j := i + len(buf)
			if j > len(pendingRecids) {
				j = len(pendingRecids)
			}
			akkumulator = mapper.Stream(akkumulator, pendingRecids[i:j], pendingBatchids[i:j])
		}
	}
	if locked {
		t.mu.RUnlock()
		locked = false
	}
	if writeLocked {
		if txWriteOwned {
			currentTx.ExitShardWrite(t)
			txWriteOwned = false
		}
		t.mu.Unlock()
		writeLocked = false
	}
	access.flushScanEffects(mapper)
	return akkumulator, outCount, candidateCount
}
