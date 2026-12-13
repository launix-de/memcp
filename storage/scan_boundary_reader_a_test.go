// Copyright (C) 2026 MemCP Contributors
// SPDX-License-Identifier: GPL-3.0-or-later
package storage

import (
	"encoding/json"
	"math"
	"reflect"
	"strconv"
	"testing"

	"github.com/launix-de/memcp/scm"
)

func readerAAccess(t *testing.T, value scm.Scmer, operand scm.Scmer) scanAccess {
	t.Helper()
	schema := scm.NewSlice([]scm.Scmer{newScanAccessHeader(1, scanAccessConsumerScan, 0, -1), value})
	access, ok := scanAccessFromScheme(schema, []scm.Scmer{operand}, nil)
	if !ok {
		t.Fatal("invalid boundary fixture")
	}
	return access
}

func readerADomain(t *testing.T, access scanAccess) []int {
	t.Helper()
	idx := &StorageIndex{Cols: []string{"key"}}
	bounds := newScanIndexBounds(access)
	_, last, sorted, unbounded := idx.boundKernel(access, 1)
	var ids []int
	for id, value := range []scm.Scmer{scm.NewNil(), scm.NewInt(-1), scm.NewInt(0), scm.NewInt(1)} {
		if ok, _ := idx.rowWithinBounds(access, &bounds, 1, last, sorted, unbounded,
			access.boundaryLowerInclusive(0), access.boundaryUpperInclusive(0), func(int) scm.Scmer { return value }); ok {
			ids = append(ids, id)
		}
	}
	return ids
}

func readerADecodeFixture(t *testing.T, source string) scm.Scmer {
	t.Helper()
	var payload any
	if err := json.Unmarshal([]byte(source), &payload); err != nil {
		t.Fatal(err)
	}
	return scm.NewCustom(TagScanBoundary, scanBoundaryJSONDecode(payload))
}

func readerARequireFailure(t *testing.T, action func()) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Fatal("invalid boundary proof was accepted")
		}
	}()
	action()
}

func TestReaderALegacyBoundaryFramesRetainCandidateDomainAndCanonicalBytes(t *testing.T) {
	for _, source := range []string{
		`["range","key",-1,0,false,true,"",false,-1,[],false]`,
		`["range","key",-1,0,false,true,"",false,-1,[],false,"bin:asc"]`,
		`["range","key",-1,0,false,true,"",true,-1,[],false]`,
	} {
		value := readerADecodeFixture(t, source)
		access := readerAAccess(t, value, scm.NewInt(0))
		if got := readerADomain(t, access); !reflect.DeepEqual(got, []int{0, 1, 2}) {
			t.Fatalf("legacy frame candidate IDs %v", got)
		}
		encoded, err := json.Marshal(scanBoundaryJSONEncode(value.Custom(TagScanBoundary)))
		if err != nil {
			t.Fatal(err)
		}
		if string(encoded) != source {
			t.Fatalf("legacy frame changed: %s -> %s", source, encoded)
		}
	}
}

func TestReaderAStrictBoundaryFrameRoundTripAndUnknownRoleFailure(t *testing.T) {
	source := `["range","key",-1,0,false,true,"",false,-1,[],false,"","strict-comparison-v1"]`
	value := readerADecodeFixture(t, source)
	if got := readerADomain(t, readerAAccess(t, value, scm.NewInt(0))); !reflect.DeepEqual(got, []int{1, 2}) {
		t.Fatalf("strict frame IDs %v", got)
	}
	encoded, err := json.Marshal(scanBoundaryJSONEncode(value.Custom(TagScanBoundary)))
	if err != nil {
		t.Fatal(err)
	}
	if string(encoded) != source {
		t.Fatalf("strict frame changed: %s", encoded)
	}
	for _, invalid := range []string{
		`["range","key",-1,0,false,true,"",false,-1,[],false,"","strict-comparison-v2"]`,
		`["range","key",-1,0,false,true,"",false,-1,[],false,"",false]`,
		`["equal","key",0,0,true,true,"",false,-1,[],false,"","strict-comparison-v1"]`,
		`["range","key",-1,-1,false,true,"",false,-1,[],false,"","strict-comparison-v1"]`,
		`["range","key",-1,0,false,true,"",false,-1,[],false,"","strict-comparison-v1",0]`,
		`["range","key",-1,0.5,false,true,"",false,-1,[],false,"","strict-comparison-v1"]`,
		`["range","key",-1,0,false,true,"",false,-1.5,[],false,"","strict-comparison-v1"]`,
		`["range","key",-1,0,false,true,"",false,-1,[],false,0,"strict-comparison-v1"]`,
		`["range","key",-1,0,false,true,"",false,-1,[0],false,"","strict-comparison-v1"]`,
		`["unknown","key",-1,0,false,true,"",false,-1,[],false,"","strict-comparison-v1"]`,
	} {
		readerARequireFailure(t, func() { readerADecodeFixture(t, invalid) })
	}
}

func TestReaderABoundaryConstructorsAndNativeSerializationKeepDistinctDomains(t *testing.T) {
	Init(scm.Globalenv)
	for _, name := range []string{"scan_boundary", "scan_comparison_boundary"} {
		want := []int{0, 1, 2}
		if name == "scan_comparison_boundary" {
			want = []int{1, 2}
		}
		for _, fields := range []int{8, 10, 13} {
			args := []scm.Scmer{scm.NewString("range"), scm.NewString("key"), scm.NewInt(-1), scm.NewInt(0),
				scm.NewBool(false), scm.NewBool(true), scm.NewString(""), scm.NewBool(false)}
			if fields >= 10 {
				args = append(args, scm.NewInt(-1), scm.NewSlice(nil))
			}
			if fields == 13 {
				args = append(args, scm.NewNil(), scm.NewString(""), scm.NewBool(false))
			}
			value := scm.Apply(scm.Globalenv.Vars[scm.Symbol(name)], args...)
			if got := readerADomain(t, readerAAccess(t, value, scm.NewInt(0))); !reflect.DeepEqual(got, want) {
				t.Fatalf("%s fields%d IDs %v, want %v", name, fields, got, want)
			}
			expression, err := (*scanBoundaryBox)(value.Custom(TagScanBoundary)).Serialize(nil)
			if err != nil {
				t.Fatal(err)
			}
			if !expression.Slice()[0].SymbolEquals(name) {
				t.Fatalf("wrong constructor: %v", expression)
			}
			restored := scm.Eval(expression, &scm.Globalenv)
			if got := readerADomain(t, readerAAccess(t, restored, scm.NewInt(0))); !reflect.DeepEqual(got, want) {
				t.Fatalf("%s serialization IDs %v, want %v", name, got, want)
			}
		}
	}
}

func TestReaderAComparisonProofSurvivesSlotShiftAndRemoteWire(t *testing.T) {
	Init(scm.Globalenv)
	for _, strict := range []bool{false, true} {
		value := readerAExplicitRole(newScanBoundarySpec("key", RangeMatcher, -1, 0, false, true,
			"", false, -1, nil, nil, "", false), strict)
		original := readerAAccess(t, value, scm.NewInt(0))
		shifted := shiftCompiledScanAccessSlots(scm.NewSlice(original.schema), 2)
		access, ok := scanAccessFromScheme(shifted, []scm.Scmer{scm.NewInt(9), scm.NewInt(9), scm.NewInt(0)}, nil)
		if !ok {
			t.Fatal("shifted boundary rejected")
		}
		want := []int{0, 1, 2}
		if strict {
			want = []int{1, 2}
		}
		if got := readerADomain(t, access); !reflect.DeepEqual(got, want) {
			t.Fatalf("shift strict=%v IDs %v, want %v", strict, got, want)
		}
		frozen, err := freezeScanAccess(access)
		if err != nil {
			t.Fatal(err)
		}
		wire, err := json.Marshal(frozen)
		if err != nil {
			t.Fatal(err)
		}
		var received remoteScanAccess
		if err = json.Unmarshal(wire, &received); err != nil {
			t.Fatal(err)
		}
		bound, err := received.bind()
		if err != nil {
			t.Fatal(err)
		}
		if got := readerADomain(t, bound); !reflect.DeepEqual(got, want) {
			t.Fatalf("wire strict=%v IDs %v, want %v", strict, got, want)
		}
	}
	// Negative slots name the batch input; relocation must not change them.
	value := readerAExplicitRole(newScanBoundarySpec("key", RangeMatcher, -1, -2, false, true,
		"", false, -1, nil, nil, "", false), true)
	schema := scm.NewSlice([]scm.Scmer{newScanAccessHeader(1, scanAccessConsumerScan, 0, -1), value})
	access, ok := scanAccessFromScheme(shiftCompiledScanAccessSlots(schema, 2), nil, nil)
	if !ok {
		t.Fatal("batch boundary rejected")
	}
	batch := []scm.Scmer{scm.NewInt(0)}
	access = access.withBatch(1, batch, 0)
	if got := readerADomain(t, access); !reflect.DeepEqual(got, []int{1, 2}) {
		t.Fatalf("batch strict range IDs %v", got)
	}
	if !access.impossibleBatch(1, []scm.Scmer{scm.NewNil()}, 0) {
		t.Fatal("actual NULL batch operand was confused with an unbounded interval")
	}
}

func TestReaderALegacyNativeImplementationDoesNotAcquireComparisonProof(t *testing.T) {
	old := readerADecodeFixture(t, `["range","key",-1,0,false,true,"",false,-1,[],false]`)
	wrapped := NewScanBoundaryScmer(readerALegacyBoundaryImplementation{ScanBoundaryFromScmer(old)})
	if got := readerADomain(t, readerAAccess(t, wrapped, scm.NewInt(0))); !reflect.DeepEqual(got, []int{0, 1, 2}) {
		t.Fatalf("legacy native implementation domain changed: %v", got)
	}
}

func TestReaderAComparisonOperandNullAndUnboundedOrderStayDistinct(t *testing.T) {
	strict := readerAExplicitRole(newScanBoundarySpec("key", RangeMatcher, -1, 0, false, true,
		"", false, -1, nil, nil, "", false), true)
	access := readerAAccess(t, strict, scm.NewNil())
	if !access.impossible() {
		t.Fatal("actual NULL comparison operand was admitted")
	}
	ordered := newScanBoundarySpec("key", RangeMatcher, -1, -1, true, true,
		"", false, -1, nil, nil, "", false)
	access = readerAAccess(t, ordered, scm.NewNil())
	if access.impossible() {
		t.Fatal("unbounded ORDER was confused with NULL operand")
	}
	if got := readerADomain(t, access); !reflect.DeepEqual(got, []int{0, 1, 2, 3}) {
		t.Fatalf("unbounded ORDER dropped values: %v", got)
	}
}

// A legacy native implementation intentionally exposes only the historical interface.
type readerALegacyBoundaryImplementation struct{ ScanBoundary }

// Fixtures opt in explicitly to the new producer-owned role. Normal production
// constructors and compiler/analyzer paths remain legacy in reader A.
func readerAExplicitRole(value scm.Scmer, strict bool) scm.Scmer {
	if !strict {
		return value
	}
	box := *ScanBoundaryFromScmer(value).(*scanBoundaryBox)
	box.strictComparison = true
	return NewScanBoundaryScmer(&box)
}

func TestReaderABatchRewritePreservesEachBoundaryDomainAndOriginal(t *testing.T) {
	Init(scm.Globalenv)
	for _, strict := range []bool{false, true} {
		first := readerAExplicitRole(newScanBoundarySpec("key", RangeMatcher, -1, 0, false, true,
			"", false, -1, nil, nil, "", false), strict)
		second := readerAExplicitRole(newScanBoundarySpec("key", RangeMatcher, -1, 1, false, true,
			"", false, -1, nil, nil, "", false), strict)
		schema := scm.NewSlice([]scm.Scmer{newScanAccessHeader(2, scanAccessConsumerScan, 0, -1), first, second})
		schemaExpr := scm.NewSlice([]scm.Scmer{scm.NewSymbol("quote"), schema})
		valuesExpr := scm.NewSlice([]scm.Scmer{scm.NewSymbol("list"), scm.NewSymbol("outer_key"), scm.NewInt(0)})
		rewrittenSchema, rewrittenValues, ok := rewriteBatchScanAccess(schemaExpr, valuesExpr,
			map[string]string{"outer_key": "#0"}, nil)
		if !ok {
			t.Fatal("native batch rewrite rejected direct outer input")
		}
		items := scm.Eval(rewrittenSchema, &scm.Globalenv).Slice()
		values := scm.Eval(rewrittenValues, &scm.Globalenv).Slice()
		want := []int{0, 1, 2}
		if strict {
			want = []int{1, 2}
		}
		// Exercise BOTH the relocated descriptor and the independent untouched
		// scalar descriptor that the same existing rewrite reconstructs.
		for i, item := range items[scanAccessSchemaHeaderSize:] {
			isolated := scm.NewSlice([]scm.Scmer{newScanAccessHeader(1, scanAccessConsumerScan, 0, -1), item})
			access, valid := scanAccessFromScheme(isolated, values, nil)
			if !valid {
				t.Fatalf("rewritten boundary%d rejected", i)
			}
			access = access.withBatch(1, []scm.Scmer{scm.NewInt(0)}, 0)
			if got := readerADomain(t, access); !reflect.DeepEqual(got, want) {
				t.Fatalf("rewritten boundary%d strict=%v IDs %v, want %v", i, strict, got, want)
			}
		}
		// Rebinding must not mutate the source descriptor still held by readers.
		if got := readerADomain(t, readerAAccess(t, first, scm.NewInt(0))); !reflect.DeepEqual(got, want) {
			t.Fatalf("original descriptor strict=%v IDs %v, want %v", strict, got, want)
		}
	}
}

func TestReaderALegacyNumericSlotCoercionIsNotReinterpreted(t *testing.T) {
	// Preserve the historical11-field decoder's accepted native carrier
	// conversion. Only the NEW explicit-role frame requires lossless slots.
	legacy := readerADecodeFixture(t, `["range","key",-1,0.5,false,true,"",false,-1,[],false]`)
	if got := readerADomain(t, readerAAccess(t, legacy, scm.NewInt(0))); !reflect.DeepEqual(got, []int{0, 1, 2}) {
		t.Fatalf("legacy fractional slot carrier changed IDs: %v", got)
	}
}

func TestReaderAExplicitConstructorRejectsMalformedRoleDomain(t *testing.T) {
	Init(scm.Globalenv)
	for _, args := range [][]scm.Scmer{
		{scm.NewString("equal"), scm.NewString("key"), scm.NewInt(0), scm.NewInt(0),
			scm.NewBool(true), scm.NewBool(true), scm.NewString(""), scm.NewBool(false)},
		{scm.NewString("range"), scm.NewString("key"), scm.NewInt(-1), scm.NewInt(-1),
			scm.NewBool(true), scm.NewBool(true), scm.NewString(""), scm.NewBool(false)},
	} {
		readerARequireFailure(t, func() {
			scm.Apply(scm.Globalenv.Vars[scm.Symbol("scan_comparison_boundary")], args...)
		})
	}
}

func TestReaderAExistingCompilerStillEmitsLegacyCandidateDomain(t *testing.T) {
	Init(scm.Globalenv)
	columns := scm.NewSlice([]scm.Scmer{scm.NewSymbol("quote"), scm.NewSlice([]scm.Scmer{scm.NewString("key")})})
	filter := scm.Read(t.Name(), "(lambda (key) (<= key 0))", false)
	schema, expressions, ok := compileScanAccess(columns, filter)
	if !ok {
		t.Fatal("existing range producer changed admission")
	}
	// The producer owns the complete adjacent value vector, including any
	// costing-feedback values in addition to the physical range endpoint.
	values := make([]scm.Scmer, len(expressions))
	for i, expression := range expressions {
		values[i] = scm.Eval(expression, &scm.Globalenv)
	}
	access, ok := scanAccessFromScheme(schema, values, nil)
	if !ok {
		t.Fatal("existing range producer changed access contract")
	}
	// This is the CANDIDATE domain, not the final SQL result. Reader A must
	// not reinterpret it or silently activate the future strict producer.
	if got := readerADomain(t, access); !reflect.DeepEqual(got, []int{0, 1, 2}) {
		t.Fatalf("existing range candidate IDs changed: %v", got)
	}
	wire := scanBoundaryJSONEncode(schema.Slice()[scanAccessSchemaHeaderSize].Custom(TagScanBoundary)).([]any)
	if len(wire) != 11 {
		t.Fatalf("existing producer emitted a future-role payload: %v", wire)
	}
}

func TestReaderAExplicitConstructorSlotMetadataIsLosslessAndDistinctFromNullValue(t *testing.T) {
	Init(scm.Globalenv)
	base := []scm.Scmer{scm.NewString("range"), scm.NewString("key"), scm.NewInt(-1), scm.NewInt(0),
		scm.NewBool(false), scm.NewBool(true), scm.NewString(""), scm.NewBool(false),
		scm.NewInt(-1), scm.NewSlice(nil)}
	limit := math.Ldexp(1, strconv.IntSize-1)
	invalid := []scm.Scmer{scm.NewNil(), scm.NewString("0"), scm.NewBool(false),
		scm.NewFloat(0.5), scm.NewFloat(math.NaN()), scm.NewFloat(math.Inf(1)), scm.NewFloat(math.Inf(-1)),
		scm.NewFloat(limit), scm.NewFloat(math.Nextafter(-limit, math.Inf(-1)))}
	if strconv.IntSize == 32 {
		invalid = append(invalid, scm.NewInt(1<<32))
	}
	for _, index := range []int{2, 3, 8} {
		for _, bad := range invalid {
			args := append([]scm.Scmer(nil), base...)
			args[index] = bad
			readerARequireFailure(t, func() {
				scm.Apply(scm.Globalenv.Vars[scm.Symbol("scan_comparison_boundary")], args...)
			})
		}
	}
	// Exact finite integral floats are compatible native slot carriers. They
	// must preserve the explicit-role result, not be inferred as SQL types.
	args := append([]scm.Scmer(nil), base...)
	args[2], args[3], args[8] = scm.NewFloat(-1), scm.NewFloat(0), scm.NewFloat(-1)
	value := scm.Apply(scm.Globalenv.Vars[scm.Symbol("scan_comparison_boundary")], args...)
	if got := readerADomain(t, readerAAccess(t, value, scm.NewInt(0))); !reflect.DeepEqual(got, []int{1, 2}) {
		t.Fatalf("integral metadata changed strict IDs: %v", got)
	}
	// A NULL ADJACENT VALUE remains legitimate input to bind; the existing
	// impossible-input owner rejects it. It is not a NULL metadata address.
	access := readerAAccess(t, value, scm.NewNil())
	if !access.impossible() {
		t.Fatal("actual NULL operand was treated as an unbounded interval")
	}
	// Historical public constructor coercion is deliberately unchanged.
	for _, oldCarrier := range []scm.Scmer{scm.NewNil(), scm.NewString("0"), scm.NewBool(false), scm.NewFloat(0.5)} {
		legacyArgs := append([]scm.Scmer(nil), base...)
		legacyArgs[3] = oldCarrier
		legacy := scm.Apply(scm.Globalenv.Vars[scm.Symbol("scan_boundary")], legacyArgs...)
		if got := readerADomain(t, readerAAccess(t, legacy, scm.NewInt(0))); !reflect.DeepEqual(got, []int{0, 1, 2}) {
			t.Fatalf("historical slot coercion changed IDs: %v", got)
		}
	}
}
