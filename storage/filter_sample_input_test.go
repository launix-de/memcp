/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"sync/atomic"
	"testing"

	"github.com/launix-de/memcp/scm"
)

type filterSamplingOpaqueStringer struct{ calls *atomic.Int64 }

func (value *filterSamplingOpaqueStringer) String() string { value.calls.Add(1); return "opaque" }

type filterSamplingOpaqueAnalyzer struct {
	IndexAnalyzer
	calls *atomic.Int64
}

func (analyzer *filterSamplingOpaqueAnalyzer) Kind() string { analyzer.calls.Add(1); return "like" }

func filterSamplingFixture(t *testing.T, name string, rows int) *table {
	t.Helper()
	target, _ := createDurabilityTestTable(t, name, rows)
	if result := RebuildTable(target, true, false, nil); result.err != nil || !result.complete {
		t.Fatalf("real rebuild did not complete: %+v", result)
	}
	filterSamplingRows(t, target, rows)
	return target
}

func filterSamplingRows(t *testing.T, target *table, count int) {
	t.Helper()
	rows := ordinaryNativeResultRows(target, nil, []string{"id", "payload"})
	if len(rows) != count {
		t.Fatalf("rows=%d, want %d", len(rows), count)
	}
	seen := make(map[int64]bool, count)
	for _, row := range rows {
		if len(row) != 2 || !row[0].IsInt() || !row[1].IsString() {
			t.Fatal("native rows lost their complete INT/TEXT shape")
		}
		id := row[0].Int()
		if id < 1 || id > int64(count) || seen[id] || row[1].String() != fmt.Sprintf("row-%08d", id) {
			t.Fatal("native rows changed a full typed value or multiplicity")
		}
		seen[id] = true
	}
}

func filterSamplingCondition(t *testing.T, name string, argument scm.Scmer) scm.Scmer {
	t.Helper()
	fn, ok := scm.Globalenv.Lookup(scm.Symbol(name))
	if !ok || scm.DeclarationForValue(fn) == nil {
		t.Fatalf("actual native %s is unavailable", name)
	}
	return scm.NewProcStruct(scm.Proc{Params: scm.NewSlice([]scm.Scmer{scm.NewSymbol("value")}),
		Body: scm.NewSlice([]scm.Scmer{fn, scm.NewSymbol("value"), argument}), En: &scm.Globalenv})
}

func filterSamplingNative(target *table, condition scm.Scmer, schema scm.Scmer, values []scm.Scmer) scm.Scmer {
	return scm.Apply(scm.Globalenv.Vars[scm.Symbol("scan_selectivity_estimate")], scm.NewNil(), NewTableScmer(target), schema,
		scm.NewSlice(values), scm.NewSlice([]scm.Scmer{scm.NewString("payload")}), condition, scm.NewInt(512), scm.NewSymbol("compile_loaded_input"))
}

func filterSamplingMetric(value scm.Scmer, name string) scm.Scmer {
	if !value.IsSlice() {
		return scm.NewNil()
	}
	for _, item := range value.Slice() {
		if item.IsSlice() && len(item.Slice()) == 2 && item.Slice()[0].String() == name {
			return item.Slice()[1]
		}
	}
	return scm.NewNil()
}

func TestFilterSampleLoadedScalarPreservesFullRowsAndReadDrain(t *testing.T) {
	target := filterSamplingFixture(t, "filter_sample_loaded", 2)
	condition := filterSamplingCondition(t, "equal?", scm.NewString("row-00000001"))
	shard := target.ActiveShards()[0]
	before := shard.cacheReaders.Load()
	estimate := filterSamplingNative(target, condition, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil)
	if !estimate.IsSlice() || filterSamplingMetric(estimate, "rows").Int() != 1 || filterSamplingMetric(estimate, "sampled").Int() != 2 ||
		filterSamplingMetric(estimate, "population").String() != "table_rows" || shard.cacheReaders.Load() != before {
		t.Fatal("loaded native scalar estimate lost its full population or retained its reader")
	}
	if !shard.mu.TryLock() {
		t.Fatal("sampling retained its row lock")
	}
	shard.mu.Unlock()
	filterSamplingRows(t, target, 2)

	quote := scm.Globalenv.Vars[scm.Symbol("quote")]
	for _, item := range []struct {
		name string
		body scm.Scmer
		want int64
	}{
		{"quoted INT", scm.NewSlice([]scm.Scmer{scm.NewSymbol(">="), scm.NewSymbol("value"), scm.NewSlice([]scm.Scmer{quote, scm.NewInt(2)})}), 1},
		{"quoted NULL", scm.NewSlice([]scm.Scmer{scm.NewSymbol("equal?"), scm.NewSymbol("value"), scm.NewSlice([]scm.Scmer{quote, scm.NewNil()})}), 0},
	} {
		condition := scm.NewProcStruct(scm.Proc{Params: scm.NewSlice([]scm.Scmer{scm.NewSymbol("value")}), Body: item.body, NumVars: 1, En: &scm.Globalenv})
		if item.name == "quoted INT" {
			// Same public compiler entrance and symbolic/global head plus actual
			// quote special-form shape as the observed planner callback.
			condition = scm.Eval(scm.Optimize(scm.Read(t.Name(), `(lambda (f.id) (>= f.id (quote 2)))`, true), &scm.Globalenv, nil), &scm.Globalenv)
		}
		estimate := scm.Apply(scm.Globalenv.Vars[scm.Symbol("scan_selectivity_estimate")], scm.NewNil(), NewTableScmer(target),
			newScanAccessSchema(scanAccessConsumerScan, nil, -1), scm.NewSlice(nil), scm.NewSlice([]scm.Scmer{scm.NewString("id")}), condition,
			scm.NewInt(512), scm.NewSymbol("compile_loaded_input"))
		if !estimate.IsSlice() || filterSamplingMetric(estimate, "rows").Int() != item.want || filterSamplingMetric(estimate, "sampled").Int() != 2 || shard.cacheReaders.Load() != before {
			t.Fatalf("%s sampling lost its full count or reader drain", item.name)
		}
	}
	filterSamplingRows(t, target, 2)
}

func TestFilterSampleRestoredZeroInputProxyDefersBeforeApply(t *testing.T) {
	target := filterSamplingFixture(t, "filter_sample_hidden_proxy", 2)
	condition := filterSamplingCondition(t, "equal?", scm.NewString("row-00000001"))
	shard := target.ActiveShards()[0]
	declaration := shard.schemaColumn("payload")
	if declaration == nil || !declaration.Computor.IsNil() || declaration.ComputorDefinition != nil {
		t.Fatal("control requires a stored logical declaration without a computor recipe")
	}
	const marker = "zero-input physical computor executed during costing"
	proc := scm.NewProcStruct(scm.Proc{Params: scm.NewSlice(nil), Body: scm.NewSlice([]scm.Scmer{scm.Globalenv.Vars[scm.Symbol("error")], scm.NewString(marker)}), En: &scm.Globalenv})
	physical := &StorageComputeProxy{computor: proc, count: 2, delta: make(map[uint32]scm.Scmer)}
	var wire bytes.Buffer
	physical.Serialize(&wire)
	if wire.Bytes()[0] != 50 {
		t.Fatal("real computor writer did not produce its physical codec")
	}
	restored := new(StorageComputeProxy)
	restored.Deserialize(bytes.NewReader(wire.Bytes()[1:]))
	var observed any
	func() { defer func() { observed = nativeFailureOriginalValue(recover()) }(); restored.GetValue(0) }()
	if observed != marker {
		t.Fatal("restored zero-input computor did not exercise its real callback")
	}
	shard.mu.Lock()
	original := shard.columns["payload"]
	shard.columns["payload"] = shard.attachColumnRuntime("payload", restored)
	shard.mu.Unlock()
	defer func() { shard.mu.Lock(); shard.columns["payload"] = original; shard.mu.Unlock() }()
	if len(restored.inputCols) != 0 || restored.shard != shard {
		t.Fatal("actual legacy runtime attachment did not preserve the hidden zero-input recipe")
	}
	if estimate := filterSamplingNative(target, condition, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil); !estimate.IsNil() {
		t.Fatal("physical computor was sampled or relabeled zero")
	}
	shard.mu.Lock()
	shard.columns["payload"] = original
	shard.mu.Unlock()
	filterSamplingRows(t, target, 2)
}

type filterSamplingBlobBackend struct {
	PersistenceEngine
	shard         string
	frame         []byte
	reads, writes atomic.Int64
}

func (backend *filterSamplingBlobBackend) ReadColumn(shard, column string) io.ReadCloser {
	if shard == backend.shard && column == "payload" {
		backend.reads.Add(1)
		return io.NopCloser(bytes.NewReader(backend.frame))
	}
	return backend.PersistenceEngine.ReadColumn(shard, column)
}
func (backend *filterSamplingBlobBackend) WriteBlob(hash string) io.WriteCloser {
	backend.writes.Add(1)
	return backend.PersistenceEngine.WriteBlob(hash)
}

func TestFilterSampleColdLegacyBlobDefersBeforeDecoderMigration(t *testing.T) {
	target := filterSamplingFixture(t, "filter_sample_cold_blob", 2)
	shard := target.ActiveShards()[0]
	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	if _, err := writer.Write([]byte("legacy-inline-value")); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256([]byte("legacy-inline-value"))
	var frame bytes.Buffer
	frame.Write([]byte{31, '1', 0, 0, 0, 0, 0, 0})
	binary.Write(&frame, binary.LittleEndian, uint64(1))
	frame.Write(hash[:])
	binary.Write(&frame, binary.LittleEndian, uint64(compressed.Len()))
	frame.Write(compressed.Bytes())
	(&StorageConst{value: scm.NewString(fmt.Sprintf("!%x", hash)), count: 2}).Serialize(&frame)
	var decoded OverlayBlob
	decoded.Deserialize(bytes.NewReader(frame.Bytes()[1:]))
	if !decoded.legacy || len(decoded.values) != 1 || decoded.schema != nil {
		t.Fatal("control lacks the actual cold legacy inline-migration obligation")
	}
	backend := &filterSamplingBlobBackend{PersistenceEngine: target.schema.persistence, shard: shard.uuid.String(), frame: frame.Bytes()}
	target.schema.persistenceLifecycle.Lock()
	target.schema.persistence = backend
	target.schema.persistenceLifecycle.Unlock()
	defer func() {
		target.schema.persistenceLifecycle.Lock()
		target.schema.persistence = backend.PersistenceEngine
		target.schema.persistenceLifecycle.Unlock()
	}()
	shard.mu.Lock()
	original := shard.columns["payload"]
	shard.columns["payload"] = nil
	shard.mu.Unlock()
	defer func() { shard.mu.Lock(); shard.columns["payload"] = original; shard.mu.Unlock() }()
	condition := filterSamplingCondition(t, "equal?", scm.NewString("row-00000001"))
	if estimate := filterSamplingNative(target, condition, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil); !estimate.IsNil() || backend.reads.Load() != 0 || backend.writes.Load() != 0 {
		t.Fatal("unknown cold input ran its decoder/migration instead of deferring costing")
	}
	shard.mu.Lock()
	shard.columns["payload"] = original
	shard.mu.Unlock()
	filterSamplingRows(t, target, 2)
}

func TestFilterSampleHiddenSelectedIndexInputAndOpaqueConditionDefer(t *testing.T) {
	target := filterSamplingFixture(t, "filter_sample_hidden_index", 2)
	condition := filterSamplingCondition(t, "strlike", scm.NewString("%00000001%"))
	var invoked atomic.Int64
	opaque := scm.NewFunc(func(...scm.Scmer) scm.Scmer { invoked.Add(1); return scm.NewBool(true) })
	if estimate := filterSamplingNative(target, opaque, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil); !estimate.IsNil() || invoked.Load() != 0 {
		t.Fatal("an opaque native callback ran just to estimate its cost")
	}
	shard := target.ActiveShards()[0]
	schema := scm.NewSlice([]scm.Scmer{newScanAccessHeader(1, scanAccessConsumerScan, 0, -1), newScanBoundarySpec("payload", LikeMatcher, 0, 0, true, true, "", false, -1, nil, nil, "", false)})
	// The complete actual covering key has a suffix not read by the residual.
	// Build its real native state BEFORE the physical suffix becomes opaque.
	index := &StorageIndex{t: shard, Cols: []string{"payload", "id"}, ColMatchers: []IndexAnalyzer{LikeMatcher, nil}}
	shard.indexMutex.Lock()
	before := shard.Indexes
	shard.Indexes = append(shard.Indexes, index)
	shard.indexMutex.Unlock()
	defer func() { shard.indexMutex.Lock(); shard.Indexes = before; shard.indexMutex.Unlock() }()
	t.Cleanup(func() { GlobalCache.Remove(index) })
	_, input, finish := target.readDataContext(nil, scanAccess{})
	defer finish.release()
	lease := shard.GetRead(nil, false)
	defer lease.Release()
	access := runtimeScanAccess(extractBoundaries([]string{"payload"}, condition))
	access.columnInput = input
	var buf [16]uint32
	for range 2 {
		shard.mu.RLock()
		shard.iterateIndex(nil, access, index, len(shard.deltaRows()), buf[:], 100, nil, func([]uint32) bool { return true })
		shard.mu.RUnlock()
	}
	index.mu.Lock()
	active := index.baseState != nil && index.baseState.active
	index.mu.Unlock()
	if !active {
		t.Fatal("actual covering-index builder did not publish its full key")
	}
	// Even analyzer identity checks during directory selection must not invoke
	// an unproved native extension just to discover whether it is eligible.
	unknown := &StorageIndex{t: shard, Cols: []string{"payload"}, ColMatchers: []IndexAnalyzer{&filterSamplingOpaqueAnalyzer{IndexAnalyzer: LikeMatcher, calls: &invoked}}}
	shard.indexMutex.Lock()
	shard.Indexes = append([]*StorageIndex{unknown}, shard.Indexes...)
	shard.indexMutex.Unlock()
	shard.mu.Lock()
	original := shard.columns["id"]
	shard.columns["id"] = &StorageComputeProxy{shard: shard, colName: "id", count: 2, delta: make(map[uint32]scm.Scmer), computor: opaque}
	shard.mu.Unlock()
	defer func() { shard.mu.Lock(); shard.columns["id"] = original; shard.mu.Unlock() }()
	if estimate := filterSamplingNative(target, condition, schema, []scm.Scmer{scm.NewString("%00000001%")}); !estimate.IsNil() || invoked.Load() != 0 {
		t.Fatal("a hidden physical index suffix escaped input admission")
	}
	shard.mu.Lock()
	shard.columns["id"] = original
	shard.mu.Unlock()
	filterSamplingRows(t, target, 2)
}

func TestFilterSampleRetainsExactPreparedIndexStateThroughEviction(t *testing.T) {
	target := filterSamplingFixture(t, "filter_sample_index_state", 512)
	condition := filterSamplingCondition(t, "strlike", scm.NewString("%00000001%"))
	shard := target.ActiveShards()[0]
	_, input, finish := target.readDataContext(nil, scanAccess{})
	defer finish.release()
	columns := []string{"payload"}
	bounds := extractBoundaries(columns, condition)
	access := runtimeScanAccess(bounds)
	access.columnInput = input
	lease := shard.GetRead(nil, false)
	defer func() { lease.Release() }()
	prepared := shard.ensureScanAccessColumns(access, false, nil)
	var buf [64]uint32
	for range 2 {
		shard.mu.RLock()
		shard.iterateIndex(nil, access, prepared, len(shard.deltaRows()), buf[:], 100, nil, func([]uint32) bool { return true })
		shard.mu.RUnlock()
	}
	schema := scm.NewSlice([]scm.Scmer{newScanAccessHeader(1, scanAccessConsumerScan, 0, -1), newScanBoundarySpec("payload", LikeMatcher, 0, 0, true, true, "", false, -1, nil, nil, "", false)})
	values := []scm.Scmer{scm.NewString("%00000001%")}
	sample := newFilterSampleInput(columns, condition, schema, values)
	if sample == nil || !sample.retainLocalSource(target, nil) {
		t.Fatal("actual optimized native condition/source was not admitted")
	}
	defer sample.releaseLocalSource()
	sample.input = input
	read := shard.getRead(nil, shardReadOptions{sampling: sample})
	defer func() { read.Release() }()
	if read.shard == nil || sample.index == nil || sample.indexState == nil {
		t.Fatal("actual active raw index was not captured")
	}
	captured := sample.indexState
	capturedIndex := sample.index
	originalDirectory := shard.indexDirectorySnapshot()
	t.Cleanup(func() {
		GlobalCache.Remove(capturedIndex)
		shard.indexMutex.Lock()
		shard.Indexes = originalDirectory
		shard.indexMutex.Unlock()
	})
	if !sample.index.evict(evictFull, 0, nil).success || sample.index.baseState != nil || !captured.active {
		t.Fatal("actual native index eviction did not detach its owner")
	}
	var invoked atomic.Int64
	future := &StorageIndex{t: shard, Cols: []string{"payload"}, ColMatchers: []IndexAnalyzer{LikeMatcher}, ColMapCols: [][]string{{"id"}}, ColMapFn: []scm.Scmer{scm.NewFunc(func(...scm.Scmer) scm.Scmer { invoked.Add(1); return scm.NewNil() })}}
	shard.indexMutex.Lock()
	shard.Indexes = append(shard.Indexes, future)
	shard.indexMutex.Unlock()
	estimate := shard.EstimateFilteredRows(columns, sample.condition, 512, nil, schema, values, input, sample)
	if estimate.population != "index_hook_candidates" || estimate.examined != 512 || estimate.rows < 1 || estimate.rows > 512 || sample.indexState != captured || invoked.Load() != 0 || sample.index.baseState != nil {
		t.Fatal("sampling reselected/rebuilt an evicted index instead of retaining its proven input")
	}
	read.Release()
	read = ReadAccess{}
	lease.Release()
	lease = ReadAccess{}
	filterSamplingRows(t, target, 512)
}

func TestFilterEstimateOrdinarySevenArgumentContractAndPurposeValidation(t *testing.T) {
	target := filterSamplingFixture(t, "filter_estimate_old_api", 2)
	var calls atomic.Int64
	opaque := scm.NewFunc(func(a ...scm.Scmer) scm.Scmer { calls.Add(1); return scm.NewBool(a[0].String() == "row-00000001") })
	args := []scm.Scmer{scm.NewNil(), NewTableScmer(target), newScanAccessSchema(scanAccessConsumerScan, nil, -1), scm.NewSlice(nil),
		scm.NewSlice([]scm.Scmer{scm.NewString("payload")}), opaque, scm.NewInt(512)}
	fn := scm.Globalenv.Vars[scm.Symbol("scan_selectivity_estimate")]
	ordinary := scm.Apply(fn, args...)
	if calls.Load() != 2 || !ordinary.IsSlice() || filterSamplingMetric(ordinary, "rows").Int() != 1 || filterSamplingMetric(ordinary, "sampled").Int() != 2 {
		t.Fatal("seven-argument native estimator changed its original opaque-callback contract")
	}
	calls.Store(0)
	compileArgs := append(append([]scm.Scmer(nil), args...), scm.NewSymbol("compile_loaded_input"))
	if value := scm.Apply(fn, compileArgs...); !value.IsNil() || calls.Load() != 0 {
		t.Fatal("explicit loaded-only purpose granted an opaque callback")
	}
	// The explicit entrance rejects nested opaque bound/header data before
	// metadata feedback binding can coerce it, even without a row callback.
	opaqueData := scm.NewAny(&filterSamplingOpaqueStringer{calls: &calls})
	for _, header := range []bool{false, true} {
		dataArgs := append([]scm.Scmer(nil), compileArgs...)
		if header {
			dataArgs[2] = scm.NewSlice([]scm.Scmer{scm.NewSlice([]scm.Scmer{newScanAccessHeader(0, scanAccessConsumerScan, 0, -1), opaqueData})})
		} else {
			dataArgs[3] = scm.NewSlice([]scm.Scmer{scm.NewSlice([]scm.Scmer{opaqueData})})
		}
		if value := scm.Apply(fn, dataArgs...); !value.IsNil() || calls.Load() != 0 {
			t.Fatal("compile sampling coerced opaque bound/header data")
		}
	}
	for _, purpose := range []scm.Scmer{scm.NewNil(), scm.NewString("compile_loaded_input"), scm.NewSymbol("unknown_purpose")} {
		var failure any
		func() {
			defer func() { failure = nativeFailureOriginalValue(recover()) }()
			scm.Apply(fn, append(append([]scm.Scmer(nil), args...), purpose)...)
		}()
		if failure != "scan_selectivity_estimate requires seven arguments and optional compile_loaded_input purpose" || calls.Load() != 0 {
			t.Fatal("unknown/wrong-type purpose did not refuse exactly before effects")
		}
	}
	for _, arity := range []int{6, 9} {
		invalid := append(append([]scm.Scmer(nil), compileArgs...), scm.NewNil())[:arity]
		var failure any
		func() { defer func() { failure = nativeFailureOriginalValue(recover()) }(); scm.Apply(fn, invalid...) }()
		if failure != "scan_selectivity_estimate requires seven arguments and optional compile_loaded_input purpose" {
			t.Fatal("invalid native purpose arity was accepted")
		}
	}
	filterSamplingRows(t, target, 2)
}

func TestFilterSampleUsesActualStandalonePinAndDeclinesMaintenance(t *testing.T) {
	target := filterSamplingFixture(t, "filter_sample_mode_pin", 2)
	db := target.schema
	before := db.localCatalogPins.Load()
	condition := filterSamplingCondition(t, "equal?", scm.NewString("row-00000001"))
	sample := newFilterSampleInput([]string{"payload"}, condition, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil)
	if sample == nil || !sample.retainLocalSource(target, nil) || db.localCatalogPins.Load() != before+1 {
		t.Fatal("loaded input did not retain the actual standalone source pin")
	}
	defer sample.releaseLocalSource()
	var failure any
	func() {
		defer func() { failure = nativeFailureOriginalValue(recover()) }()
		unexpected := db.admitLocalCatalog(true)
		unexpected.Close()
	}()
	if failure != "native database has pending declarations; retry maintenance" || db.localCatalogPins.Load() != before+1 {
		t.Fatal("sampler's real read pin did not exclude native backend maintenance")
	}
	sample.releaseLocalSource()
	if db.localCatalogPins.Load() != before {
		t.Fatal("sampling source pin did not drain")
	}
	maintenance := db.admitLocalCatalog(true)
	defer maintenance.Close()
	if result := filterSamplingNative(target, condition, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil); !result.IsNil() || db.localCatalogPins.Load() != before {
		t.Fatal("sampling granted itself access through actual native maintenance")
	}
	maintenance.Close()
	filterSamplingRows(t, target, 2)
}

// A cold LIKE must not build an index, retain its readers, or call through
// an opaque delta payload. Check the same source with and without a checkpoint.
func TestFilterSampleDirectLoadedRows(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "filter_sample_direct", 3)
	condition := filterSamplingCondition(t, "strlike", scm.NewString("%00000001%"))
	schema := scm.NewSlice([]scm.Scmer{newScanAccessHeader(1, scanAccessConsumerScan, 0, -1), newScanBoundarySpec("payload", LikeMatcher, 0, 0, true, true, "", false, -1, nil, nil, "", false)})
	observe := func() scm.Scmer {
		return filterSamplingNative(target, condition, schema, []scm.Scmer{scm.NewString("%00000001%")})
	}
	for phase := 0; phase < 2; phase++ {
		if phase == 1 {
			if result := RebuildTable(target, true, false, nil); result.err != nil || !result.complete {
				t.Fatalf("rebuilding loaded sample: %+v", result)
			}
		}
		filterSamplingRows(t, target, 3)
		shard := target.ActiveShards()[0]
		readers, indexes := shard.cacheReaders.Load(), len(shard.indexDirectorySnapshot())
		if phase == 0 {
			func() {
				shard.mu.Lock()
				values := shard.deltaRows()[2].Slice()
				slot := shard.deltaColumns["payload"]
				before := values[slot]
				values[slot] = scm.NewFunc(func(...scm.Scmer) scm.Scmer { panic("opaque delta invoked") })
				shard.mu.Unlock()
				defer func() { shard.mu.Lock(); values[slot] = before; shard.mu.Unlock() }()
				if !observe().IsNil() {
					t.Fatal("unproved delta entered costing")
				}
			}()
		}
		estimate := observe()
		if !estimate.IsSlice() || filterSamplingMetric(estimate, "rows").Int() != 1 || filterSamplingMetric(estimate, "sampled").Int() != 3 {
			t.Fatalf("phase %d loaded scalar estimate: %v", phase, estimate)
		}
		if len(shard.indexDirectorySnapshot()) != indexes || shard.cacheReaders.Load() != readers {
			t.Fatalf("phase %d changed indexes or retained readers", phase)
		}
		filterSamplingRows(t, target, 3)
	}
}

func TestFilterSampleSkipsComputedOrderingSuffix(t *testing.T) {
	target := filterSamplingFixture(t, "filter_sample_mapped_suffix", 2)
	shard := target.ActiveShards()[0]
	var calls atomic.Int64
	mapped := &StorageIndex{
		t: shard, Cols: []string{"payload", ".rank"},
		ColMatchers: []IndexAnalyzer{LikeMatcher, nil},
		ColMapCols:  [][]string{nil, {"id"}},
		ColMapFn: []scm.Scmer{scm.NewNil(), scm.NewFunc(func(...scm.Scmer) scm.Scmer {
			calls.Add(1)
			return scm.NewNil()
		})},
	}
	shard.indexMutex.Lock()
	before := shard.Indexes
	shard.Indexes = append([]*StorageIndex{mapped}, before...)
	shard.indexMutex.Unlock()
	defer func() { shard.indexMutex.Lock(); shard.Indexes = before; shard.indexMutex.Unlock() }()
	schema := scm.NewSlice([]scm.Scmer{newScanAccessHeader(1, scanAccessConsumerScan, 0, -1), newScanBoundarySpec("payload", LikeMatcher, 0, 0, true, true, "", false, -1, nil, nil, "", false)})
	for pattern, want := range map[string]int64{"%00000001%": 1, "%absent%": 0} {
		value := scm.NewString(pattern)
		estimate := filterSamplingNative(target, filterSamplingCondition(t, "strlike", value), schema, []scm.Scmer{value})
		if !estimate.IsSlice() || filterSamplingMetric(estimate, "rows").Int() != want || filterSamplingMetric(estimate, "sampled").Int() != 2 || filterSamplingMetric(estimate, "coverage").String() != "exact" {
			t.Fatalf("loaded predicate %q lost its exact estimate: %v", pattern, estimate)
		}
	}
	if calls.Load() != 0 || mapped.baseState != nil {
		t.Fatal("sampling invoked or built the execution mapper")
	}
	filterSamplingRows(t, target, 2)
}

func TestFilterSampleResidentBlobDefersWithoutChangingAdmission(t *testing.T) {
	target := filterSamplingFixture(t, "filter_sample_resident_text", 4)
	shard := target.ActiveShards()[0]
	text := "decoded predicate input"
	hash := sha256.Sum256([]byte(text))
	marker := "!b" + string(hash[:])
	entry := blobRAMEntry{value: text, decodeNS: 17, reuses: 2}
	ram := &blobRAMCache{entries: map[[32]byte]blobRAMEntry{hash: entry}}
	blob := &OverlayBlob{Base: buildStringColumn([]string{"inline", marker, "!!escaped", marker}), ram: ram}
	shard.mu.Lock()
	original := shard.columns["payload"]
	shard.columns["payload"] = blob
	shard.mu.Unlock()
	defer func() { shard.mu.Lock(); shard.columns["payload"] = original; shard.mu.Unlock() }()
	sample := func(value string) scm.Scmer {
		return filterSamplingNative(target, filterSamplingCondition(t, "equal?", scm.NewString(value)), newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil)
	}
	before := shard.cacheReaders.Load()
	for _, tc := range []struct {
		value string
		rows  int64
	}{{text, 2}, {"!escaped", 1}, {"inline", 1}, {marker, 0}, {"absent", 0}} {
		estimate := sample(tc.value)
		if !estimate.IsSlice() || filterSamplingMetric(estimate, "rows").Int() != tc.rows || filterSamplingMetric(estimate, "sampled").Int() != 4 {
			t.Fatalf("unexpected resident estimate for %q", tc.value)
		}
	}
	if ram.entries[hash] != entry || ram.savedWork != 0 || ram.lastUsed.Load() != 0 || ram.registered {
		t.Fatal("costing changed blob reuse or cache admission")
	}
	ram.mu.Lock()
	busy := sample("inline")
	ram.mu.Unlock()
	if !busy.IsNil() {
		t.Fatal("busy blob published a partial estimate")
	}
	ram.entries[hash] = blobRAMEntry{decodeNS: 17}
	if !sample("inline").IsNil() || ram.entries[hash] != (blobRAMEntry{decodeNS: 17}) {
		t.Fatal("probation entry was read or promoted")
	}
	delete(ram.entries, hash)
	if !sample("inline").IsNil() || len(ram.entries) != 0 {
		t.Fatal("eviction must discard the whole observation")
	}
	ram.entries[hash] = entry
	blob.legacy = true
	if !sample("inline").IsNil() {
		t.Fatal("legacy blob was admitted")
	}
	if shard.cacheReaders.Load() != before || !shard.mu.TryLock() {
		t.Fatal("reader retained after sampling")
	}
	shard.columns["payload"] = original
	shard.mu.Unlock()
	filterSamplingRows(t, target, 4)
}

func TestFilterSampleSkipsCustomOrderingSuffix(t *testing.T) {
	target := filterSamplingFixture(t, "filter_sample_custom_suffix", 2)
	shard := target.ActiveShards()[0]
	var calls atomic.Int64
	ordered := &StorageIndex{
		t: shard, Cols: []string{"payload", "id"},
		ColMatchers: []IndexAnalyzer{LikeMatcher, nil},
		ColOrder: []func(scm.Scmer, scm.Scmer) bool{nil, func(a, b scm.Scmer) bool {
			calls.Add(1)
			return a.Int() > b.Int()
		}},
	}
	shard.indexMutex.Lock()
	before := shard.Indexes
	shard.Indexes = []*StorageIndex{ordered}
	shard.indexMutex.Unlock()
	defer func() { shard.indexMutex.Lock(); shard.Indexes = before; shard.indexMutex.Unlock() }()
	schema := scm.NewSlice([]scm.Scmer{newScanAccessHeader(1, scanAccessConsumerScan, 0, -1), newScanBoundarySpec("payload", LikeMatcher, 0, 0, true, true, "", false, -1, nil, nil, "", false)})
	value := scm.NewString("%00000001%")
	estimate := filterSamplingNative(target, filterSamplingCondition(t, "strlike", value), schema, []scm.Scmer{value})
	if !estimate.IsSlice() || filterSamplingMetric(estimate, "rows").Int() != 1 || filterSamplingMetric(estimate, "sampled").Int() != 2 || filterSamplingMetric(estimate, "coverage").String() != "exact" {
		t.Fatalf("custom ordering suppressed the raw predicate walk: %v", estimate)
	}
	if calls.Load() != 0 || ordered.baseState != nil {
		t.Fatal("sampling invoked or built the execution ordering")
	}
}
