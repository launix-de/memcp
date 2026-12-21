/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"context"
	"github.com/launix-de/memcp/scm"
)

// The optional purpose is a request for a narrower native cost entrance,
// never a permission. Existing seven-argument callers keep their old entrance.
type filterEstimatePurpose uint8

const (
	filterEstimateOrdinary filterEstimatePurpose = iota
	filterEstimateCompileLoaded
)

func filterEstimateCallPurpose(args []scm.Scmer) filterEstimatePurpose {
	if len(args) == 7 {
		return filterEstimateOrdinary
	}
	if len(args) == 8 && args[7].IsSymbol() && args[7].SymbolEquals("compile_loaded_input") {
		return filterEstimateCompileLoaded
	}
	panic("scan_selectivity_estimate requires seven arguments and optional compile_loaded_input purpose")
}

// filterSampleInput is one positive-budget operator's prepared input. It is
// constructed only by the estimator, never serialized or inferred from a
// declaration flag. Its existing shard read owns the one row lock through use.
// Unknown input defers costing; it never substitutes an empty/zero relation.
type filterSampleInput struct {
	local         *databaseLocalDeclarationLease // exact existing standalone source lifetime; never a data grant
	input         nativeTableInput
	conditionCols []string
	condition     scm.Scmer
	access        scanAccess
	shard         *storageShard
	columns       []ColumnStorage
	index         *StorageIndex
	indexState    *storageIndexState
	blob          *OverlayBlob
	locked        bool
}

func newFilterSampleInput(columns []string, condition, schema scm.Scmer, values []scm.Scmer) *filterSampleInput {
	prepared, valid := prepareFilterSampleCondition(condition, len(columns))
	if !valid {
		return nil
	}
	access, compiled := scanAccessFromScheme(schema, values, nil)
	if !compiled || access.runtime != nil || access.producerInput != nil || access.batchValues != nil {
		return nil
	}
	// Calling an unknown analyzer/order/mapper merely to ask whether it is
	// safe would already cross the effect boundary. Only actual native owners
	// enter this first finite profile. No Kind/name/profile-string grant.
	for i := 0; i < access.len(); i++ {
		analyzer := access.boundaryAnalyzer(i)
		if analyzer != EqualMatcher && analyzer != RangeMatcher && analyzer != LikeMatcher && analyzer != InMatcher {
			return nil
		}
		if order, _ := access.boundaryOrder(i); order != nil {
			return nil
		}
		if cols, mapper := access.boundaryMap(i); len(cols) != 0 || !mapper.IsNil() {
			return nil
		}
	}
	return &filterSampleInput{conditionCols: columns, condition: prepared, access: access}
}

// A cost probe may decline a source, but cannot bootstrap mode/recovery or
// backend movement merely to learn an estimate. The same existing namespace
// owner mints this read pin; every check is under its real admission locks.
func (sample *filterSampleInput) retainLocalSource(target *table, tx *TxContext) bool {
	if err := scanQueryContext(tx, context.Background()).Err(); err != nil {
		panic(err)
	}
	if sample == nil || sample.local != nil || target == nil || target.schema == nil || target.schema == systemSchemaDB || target.RuntimeOnly || target.Ephemeral || target.ScopedSchema || target.OnInit.Load() != nil || target.dataOwner != nil || target.relationLifetime != nil || target.transitionRelation != nil ||
		tx != nil && (tx.relationData != nil || tx.coordinator != nil) {
		return false
	}
	db := target.schema
	if !db.schemalock.TryLock() {
		return false
	}
	defer db.schemalock.Unlock()
	if !databases.namespaceMu.TryLock() {
		return false
	}
	defer databases.namespaceMu.Unlock()
	if databases.ReadMap.Get(db.Name) != db || db.tables.Get(target.Name) != target || target.retired.Load() ||
		replicationStarting.Load() || replication.Load() != nil || sharedClusterDatabase(db.Name) || db.localCatalogMaintenance.Load() != 0 {
		return false
	}
	sample.local = db.admitLocalCatalogLocked(false)
	return true
}

func (sample *filterSampleInput) releaseLocalSource() {
	if sample != nil && sample.local != nil {
		held := sample.local
		sample.local = nil
		held.Close()
	}
}

func (sample *filterSampleInput) hasLocalSource(target *table) bool {
	return sample != nil && sample.local != nil && target != nil && sample.local.db == target.schema && !sample.local.maintenance
}

// Prepare one closed, finite sampling callable. Resolve actual lexical heads
// once, then retain only those approved native values in a fresh environment.
// No ambient frame, compiled entry, AST rewrite or expression evaluation escapes
// into the loaded-input capability. Ordinary seven-argument readers are unchanged.
func prepareFilterSampleCondition(value scm.Scmer, arity int) (scm.Scmer, bool) {
	value = value.WithoutSourceInfo()
	if value.IsBool() || value.IsNil() {
		return value, true
	}
	if arity < 0 {
		return scm.NewNil(), false
	}
	var proc *scm.Proc
	if value.IsProc() {
		proc = value.Proc()
	} else if value.IsNativeFunc() {
		if fn, ok := value.Any().(func(...scm.Scmer) scm.Scmer); ok {
			proc = scm.JITProcForFunction(fn)
		}
	}
	if proc == nil {
		return scm.NewNil(), false
	}
	p := proc.Snapshot()
	// Compiled is authoritative: source metadata alone cannot attest an
	// arbitrary existing entry. This finite entrance declines it rather than
	// rebuilding different code or copying a JIT/capture owner into the sample.
	if p.Compiled != nil || p.JITCode != 0 || p.NumVars < 0 {
		return scm.NewNil(), false
	}
	params, ok := scmerSlice(p.Params.WithoutSourceInfo())
	if !ok || len(params) != arity {
		return scm.NewNil(), false
	}
	names := make(map[scm.Symbol]bool, arity)
	for _, param := range params {
		param = param.WithoutSourceInfo()
		if !param.IsSymbol() || names[param.Symbol()] {
			return scm.NewNil(), false
		}
		names[param.Symbol()] = true
	}
	source := p.En
	if source == nil {
		source = &scm.Globalenv
	}
	bindings := make(scm.Vars)
	resolveHead := func(head scm.Scmer) (scm.Scmer, bool) {
		head = head.WithoutSourceInfo()
		if !head.IsSymbol() {
			return head, true
		}
		symbol := head.Symbol()
		if names[symbol] {
			return scm.NewNil(), false
		}
		if closed, found := bindings[symbol]; found {
			return closed, true
		}
		closed, found := source.Lookup(symbol)
		if !found {
			return scm.NewNil(), false
		}
		// Record only after the caller proves the actual canonical declaration.
		return closed, true
	}
	remaining := 128
	var pure func(scm.Scmer) bool
	pure = func(expr scm.Scmer) bool {
		remaining--
		if remaining < 0 {
			return false
		}
		expr = expr.WithoutSourceInfo()
		if filterSampleScalarValue(expr) {
			return true
		}
		if expr.IsNthLocalVar() {
			return int(expr.NthLocalVar()) < arity
		}
		if expr.IsSymbol() {
			return names[expr.Symbol()] && (!p.NumberedOnly || p.NumVars == 0)
		}
		items, ok := scmerSlice(expr)
		if !ok || len(items) == 0 {
			return false
		}
		head, found := resolveHead(items[0])
		if !found || head.IsSymbol() || head.IsString() || head.GetTag() == scm.TagFastDict {
			return false
		}
		decl := scm.DeclarationForValue(head)
		if decl == nil || decl.Type == nil || !decl.Type.Const || decl.Type.HasSideEffects || decl.RetainsCallArgs {
			return false
		}
		canonical, present := scm.Globalenv.Lookup(scm.Symbol(decl.Name))
		if !present || canonical != head {
			return false
		}
		if original := items[0].WithoutSourceInfo(); original.IsSymbol() {
			bindings[original.Symbol()] = head
		}
		if decl.IsSpecialForm && decl.Name == "quote" {
			// Data only. Do not recurse, evaluate or unwrap an opaque located
			// payload. Lists, handles, callables and source objects stay unknown.
			if len(items) != 2 || !filterSampleScalarValue(items[1]) {
				return false
			}
		} else {
			switch decl.Name {
			case "equal?", "equal??", "=", "<", "<=", ">", ">=", "strlike", "nil?", "not", "and", "or", "if", "mod", "+", "-", "*", "/", "concat", "strlen", "coalesceNil", "floor", "ceil":
			default:
				return false
			}
			for _, child := range items[1:] {
				if !pure(child) {
					return false
				}
			}
		}
		return true
	}
	if !pure(p.Body) {
		return scm.NewNil(), false
	}
	// Never copy source-environment/optimizer/JIT identity. The SAME immutable
	// code and frame declaration now execute only against proved head values.
	return scm.NewProcStruct(scm.Proc{Params: p.Params, Body: p.Body,
		NumVars: p.NumVars, NumberedOnly: p.NumberedOnly,
		En: &scm.Env{Vars: bindings}}), true
}

// These actual physical readers do not evaluate a stored procedure. Wrapper
// children are inspected, including a legacy proxy invisible in logical schema.
// This is setup work only; no per-row lock or metadata-getter traversal.
func filterSamplePureStorage(value ColumnStorage, visiting map[ColumnStorage]bool) bool {
	switch v := value.(type) {
	case *StorageInt, *StorageSeq, *StorageFloat, *StorageDecimal, *StorageDate, *StorageString:
		return true
	case *StorageConst:
		return filterSampleScalarValue(v.value)
	case *StorageEnum:
		if v.k == 0 {
			return false
		}
		for i := uint8(0); i < v.k; i++ {
			if !filterSampleScalarValue(v.values[i]) {
				return false
			}
		}
		return true
	case *StorageSparse:
		return v.i == 0 // actual all-NULL physical representation; no arbitrary payload

	case *storageSCMERExact:
		if visiting[value] {
			return false
		}
		visiting[value] = true
		defer delete(visiting, value)
		if v.nativeDates == nil {
			return false
		}
		if v.nativeDates != nil {
			for _, part := range v.nativeDates.parts {
				if !filterSamplePureStorage(part, visiting) {
					return false
				}
			}
		}
		return true
	case *OverlayBlob:
		// Even loaded wrappers can perform backend/blob-cache work. The first
		// finite sampler does not borrow that additional effect/lifetime owner.
		// In particular it never runs SetSchema's cold legacy migration.
		return false

	default:
		// Includes every StorageComputeProxy, even constant/zero-input/cached
		// proxies, arbitrary ColumnReaderFunc and unrecognized future wrappers.
		return false
	}
}

func filterSampleScalarValue(value scm.Scmer) bool {
	switch value.GetTag() {
	case scm.TagNil, scm.TagBool, scm.TagInt, scm.TagFloat, scm.TagDate, scm.TagString, scm.TagCString, scm.TagBString:
		return true
	default:
		return false
	}
}

// Bound scalar data can be inspected without invoking Stringer/comparison or
// retained callback objects. The finite list budget applies only at this
// explicit positive-budget entrance, never to metadata-only/runtime callers.
func filterSamplePureValues(values []scm.Scmer) bool {
	remaining := 512
	var pure func(scm.Scmer) bool
	pure = func(value scm.Scmer) bool {
		remaining--
		if remaining < 0 {
			return false
		}
		value = value.WithoutSourceInfo()
		if filterSampleScalarValue(value) {
			return true
		}
		if !value.IsSlice() {
			return false
		}
		for _, item := range value.Slice() {
			if !pure(item) {
				return false
			}
		}
		return true
	}
	for _, value := range values {
		if !pure(value) {
			return false
		}
	}
	return true
}

// Inspect only the immutable header data before feedback binding. Arbitrary
// graph objects may have user coercions; native boundary boxes themselves are
// decoded by scanAccessFromScheme and checked against actual native owners.
func filterSamplePureSchema(schema scm.Scmer) bool {
	if !schema.IsSlice() {
		return false
	}
	parts := schema.Slice()
	if len(parts) == 0 {
		return true
	}
	if !filterSamplePureValues(parts[:1]) {
		return false
	}
	for _, part := range parts[1:] {
		if !part.IsCustom(TagScanBoundary) {
			return false
		}
	}
	return true
}

// A single-input predicate is pure after prepareFilterSampleCondition.
// Within a batch evaluate it once per external value, retaining only truth
// bits. A cold or busy entry defers the whole estimate before any I/O,
// admission or cache accounting. Inline values follow the same v1 encoding.
func (s *OverlayBlob) sampleMatch(row uint32, matches map[[32]byte]bool, test func(scm.Scmer) bool) (bool, bool) {
	v := s.Base.GetValue(row)
	if v.IsBufferString() {
		value, inline := s.resolveInlineBuffer(v)
		if inline {
			return test(value), true
		}
		v = value
	}
	if !v.IsString() {
		return test(v), true
	}
	raw := v.String()
	if raw == "" || raw[0] != '!' {
		return test(v), true
	}
	if len(raw) > 1 && raw[1] == '!' {
		return test(scm.NewString(raw[1:])), true
	}
	hash, ref, ambiguous := s.blobReference(raw)
	if !ref || ambiguous {
		return false, false
	}
	if hit, ok := matches[hash]; ok {
		return hit, true
	}
	if s.ram == nil || !s.ram.mu.TryLock() {
		return false, false
	}
	value := s.ram.entries[hash].value
	s.ram.mu.Unlock()
	if value == "" {
		return false, false
	}
	hit := test(scm.NewString(value))
	matches[hash] = hit
	return hit, true
}

func (sample *filterSampleInput) bindLoaded(shard *storageShard) bool {
	if sample == nil || sample.locked || shard == nil || !sample.hasLocalSource(shard.t) || shard.t != sample.input.table {
		return false
	}
	shard.mu.RLock()
	keep := false
	defer func() {
		if !keep {
			shard.mu.RUnlock()
		}
	}()
	if shard.state() == COLD {
		return false
	}
	initial := shard.initializedColumnInput(sample.input)
	// Initialized-prefix recipes have another reader owner. This first finite
	// entrance does not infer that receipt from the current scalar slot.
	if initial != nil {
		return false
	}
	// The same read lock covers both this proof and the native matchers.
	// Missing or short rows may dispatch to a computed reader. Only direct
	// physical scalar slots are valid for every possible delta read.
	var resident *OverlayBlob
	verified := make(map[string]bool)
	check := func(name string) bool {
		if verified[name] {
			return true
		}
		input := shard.columns[name]
		if blob, ok := input.(*OverlayBlob); ok {
			if blob.legacy || len(sample.conditionCols) != 1 || sample.conditionCols[0] != name {
				return false
			}
			input = blob.Base
			resident = blob
		}
		if !filterSamplePureStorage(input, make(map[ColumnStorage]bool)) {
			return false
		}
		if rows := shard.deltaRows(); len(rows) != 0 {
			slot, ok := shard.deltaColumns[name]
			if !ok || slot < 0 {
				return false
			}
			for _, row := range rows {
				values := row.Slice()
				if slot >= len(values) || !filterSampleScalarValue(values[slot]) {
					return false
				}
			}
		}
		verified[name] = true
		return true
	}
	sample.access.columnInput = sample.input
	for i := 0; i < sample.access.len(); i++ {
		if !check(sample.access.boundaryColumn(i)) {
			return false
		}
	}
	columns := make([]ColumnStorage, len(sample.conditionCols))
	for i, name := range sample.conditionCols {
		columns[i] = shard.columns[name]
		if !check(name) {
			return false
		}
	}
	// Comparators could resolve a blob through an ordinary execution reader.
	// Use the full prepared condition and the existing index-free sampler.
	var selected *StorageIndex
	if resident == nil && sample.access.len() != 0 {
		_, prefix := shard.indexAccess(sample.access)
		var missing int
		// coversAccessPrefix itself asks analyzer methods. Exclude opaque
		// directory entries BEFORE calling that existing selector, not afterward.
		var nativeIndexes []*StorageIndex
	candidates:
		for _, candidate := range shard.indexDirectorySnapshot() {
			if candidate == nil {
				continue
			}
			// An execution index can include a computed ORDER BY suffix.
			// Skip it before ranking prefixes so an unusable mapper cannot
			// hide a raw index or suppress the loaded predicate walk.
			for _, cols := range candidate.ColMapCols {
				if len(cols) != 0 {
					continue candidates
				}
			}
			for _, mapper := range candidate.ColMapFn {
				if !mapper.IsNil() {
					continue candidates
				}
			}
			// A custom ordering also belongs to execution. Even a suffix
			// outside the requested prefix must not suppress a raw scan.
			for _, order := range candidate.ColOrder {
				if order != nil {
					continue candidates
				}
			}
			known := true
			for _, analyzer := range candidate.ColMatchers {
				if analyzer != nil && analyzer != EqualMatcher && analyzer != RangeMatcher && analyzer != LikeMatcher && analyzer != InMatcher {
					known = false
					break
				}
			}
			if known {
				nativeIndexes = append(nativeIndexes, candidate)
			}
		}
		selected, missing = shard.leastColdIndex(sample.access, prefix, nativeIndexes)
		if selected == nil || missing != 0 {
			// A cost observation already has the complete, proved predicate.
			// It needs neither a comparator factory nor a new index.
			sample.shard, sample.columns, sample.locked = shard, columns, true
			keep = true
			return true
		}
		if selected.columnInput != nil {
			return false
		}
		for _, analyzer := range selected.ColMatchers {
			if analyzer != nil && analyzer != LikeMatcher && analyzer != InMatcher {
				return false
			}
		}
		for _, name := range selected.Cols {
			if !check(name) {
				return false
			}
		}
		selected.mu.Lock()
		state := selected.baseState
		valid := state != nil && state.active
		if valid {
			for _, hook := range state.indexHooks {
				switch hook.(type) {
				case nil, *noopIndexHook, *bigramIndex, *textSearchIndex, *inIndexHook:
				default:
					valid = false
				}
			}
		}
		if valid {
			sample.indexState = state
		}
		selected.mu.Unlock()
		if !valid {
			if state != nil && state.active {
				return false
			}
			selected = nil
		}
	}
	sample.blob = resident
	sample.shard, sample.columns, sample.index, sample.locked = shard, columns, selected, true
	keep = true
	return true
}

func (sample *filterSampleInput) release() {
	if sample != nil && sample.locked {
		sample.locked = false
		sample.shard.mu.RUnlock()
		sample.shard = nil
		sample.columns = nil
		sample.index = nil
		sample.indexState = nil
		sample.blob = nil
	}
}
