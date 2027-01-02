/*
Copyright (C) 2026-2027  Carl-Philip Hänsch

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

package scm

import (
	"math"
	"testing"
)

func TestJITCalibrationRobustLinearFitIgnoresTimingOutlier(t *testing.T) {
	x := []float64{0, 1, 2, 3, 4, 5, 6}
	y := []float64{7, 10, 13, 16, 19, 22, 1000}
	intercept, slope := robustLinearFit(x, y)
	if math.Abs(intercept-7) > 0.001 || math.Abs(slope-3) > 0.001 {
		t.Fatalf("robust fit = %g + %g*x, want 7 + 3*x", intercept, slope)
	}
}

func TestJITCalibrationBreakEvenHasNoHiddenSafetyFactor(t *testing.T) {
	calibration := JITCostCalibration{
		EmitFixedNS:     100,
		EmitUnitNS:      2,
		PublishFixedNS:  50,
		DirectCallNS:    20,
		PredicateUnitNS: 5,
	}
	// Compile: 100 + 10*2 + 50 = 170ns. Saving: (20 + 2*5) - 13 =
	// 17ns/candidate. The exact break-even is therefore ten candidates.
	if got := calibration.BreakEvenCandidates(10, 2, 13, 1); got != 10 {
		t.Fatalf("break-even candidates = %d, want 10", got)
	}
	if got := calibration.BreakEvenCandidates(10, 2, 30, 1); got != math.MaxInt {
		t.Fatalf("non-profitable fusion break-even = %d, want MaxInt", got)
	}
}

func TestJITCalibrationMapReduceBufferBestOf(t *testing.T) {
	calibration := JITCostCalibration{
		Enabled:              true,
		BufferCompileNS:      100,
		BufferCompileUnitNS:  4,
		BufferCurrentNS:      10,
		BufferFusedNS:        5,
		BufferSavedNS:        2,
		BufferProbeCurrentNS: 7,
		BufferProbeFusedNS:   5,
		BufferMaxUnits:       40,
	}
	if got := calibration.MapReduceBufferBreakEven(40, 1); got != 100 {
		t.Fatalf("buffer break-even rows = %d, want 100", got)
	}
	for _, test := range []struct {
		units, columns int
	}{
		{units: 41, columns: 1},
		{units: 40, columns: 2},
	} {
		if got := calibration.MapReduceBufferBreakEven(test.units, test.columns); got != math.MaxInt {
			t.Fatalf("ineligible buffer shape (%d units, %d columns) break-even = %d, want MaxInt", test.units, test.columns, got)
		}
	}
	if got := calibration.MapReduceBufferProbeBreakEven(80, 3, 1024); got == math.MaxInt {
		t.Fatal("arbitrary-arity expression was not admitted for an adaptive probe")
	}
	// 260ns compilation + 5120ns duplicate execution, twice amortized at
	// 2ns/row, plus the probe rows themselves. No hidden >60k floor.
	if got := calibration.MapReduceBufferProbeBreakEven(80, 3, 1024); got != 6404 {
		t.Fatalf("probe break-even = %d, want 6404", got)
	}
	calibration.BufferProbeFusedNS = 9
	if got := calibration.MapReduceBufferProbeBreakEven(80, 3, 1024); got != math.MaxInt {
		t.Fatal("a losing probe with no measured call saving was admitted")
	}
	calibration.DirectCallNS = 2
	if got := calibration.MapReduceBufferProbeBreakEven(80, 3, 1024); got != 10500 {
		t.Fatalf("call-boundary trial break-even = %d, want 10500", got)
	}
}

func TestDirectReducerBreakEven(t *testing.T) {
	costs := JITCostCalibration{
		Enabled: true, BufferCompileNS: 100, BufferFusedNS: 5,
		BufferDirectNativeNS: 4, BufferDirectJITNS: 8,
	}
	if got := costs.DirectReducerBreakEven(SerialProcJIT); got != 67 {
		t.Fatalf("JIT threshold = %d, want 67 rows", got)
	}
	for _, nativeNS := range []float64{0, 4, 5} {
		costs.BufferDirectNativeNS = nativeNS
		if got := costs.DirectReducerBreakEven(SerialProcNative); got != math.MaxInt {
			t.Fatalf("native cost %g ns admitted fusion at %d rows", nativeNS, got)
		}
	}
	costs.BufferDirectNativeNS = 6
	if got := costs.DirectReducerBreakEven(SerialProcNative); got != 200 {
		t.Fatalf("native threshold = %d, want 200 rows", got)
	}
	costs.Enabled = false
	if costs.DirectReducerBreakEven(SerialProcJIT) != math.MaxInt {
		t.Fatal("disabled calibration admitted a direct reducer")
	}
}

func TestJITBufferProbeRequiresPureNumericExpression(t *testing.T) {
	for _, test := range []struct {
		source string
		arity  int
		want   bool
	}{
		{"(lambda (acc a b c) (+ acc (+ a (* b c))))", 4, true},
		{"(lambda (acc a) (sql_sum_reduce acc a))", 2, true},
		{"(lambda (acc a) (set_assoc acc a true))", 2, false},
		{"(lambda (acc a) (begin (print a) (+ acc a)))", 2, false},
		{"(lambda (acc a) (a acc))", 2, false},
	} {
		proc := calibrationProcedure(test.source)
		if got := JITBufferProbeSafe(proc, test.arity); got != test.want {
			t.Errorf("probe safety %s = %v, want %v; body=%s", test.source, got, test.want, String(proc.Body))
		}
	}
}

func TestJITCalibrationFilterBufferBestOf(t *testing.T) {
	calibration := JITCostCalibration{
		Enabled:                   true,
		FilterBufferCompileNS:     100,
		FilterBufferCompileUnitNS: 4,
		FilterBufferSavedNS:       5,
		FilterBufferMaxUnits:      20,
	}
	if got := calibration.FilterBufferBreakEven(20, 3, false); got != 40 {
		t.Fatalf("filter buffer break-even rows = %d, want 40", got)
	}
	if got := calibration.FilterBufferBreakEven(30, 3, false); got != 56 {
		t.Fatalf("complex filter buffer break-even rows = %d, want 56", got)
	}
	if got := calibration.FilterBufferBreakEven(20, 0, false); got != math.MaxInt {
		t.Fatalf("zero-column filter break-even = %d, want MaxInt", got)
	}
	calibration.FilterBufferCompileUnitNS = 0
	if got := calibration.FilterBufferBreakEven(100, 16, false); got != 40 {
		t.Fatalf("a measured flat compile slope disabled wide filters: %d", got)
	}
	calibration.FilterBufferCompileUnitNS = -1
	if got := calibration.FilterBufferBreakEven(100, 16, false); got != math.MaxInt {
		t.Fatalf("an unavailable compile slope admitted wide filters: %d", got)
	}
}

func TestJITCalibrationPricesTheActualFilterCallbackMode(t *testing.T) {
	calibration := JITCostCalibration{
		Enabled: true, FilterBufferCompileNS: 100, FilterBufferCompileUnitNS: 4,
		FilterBufferMaxUnits: 20, FilterBufferSavedNS: 5,
		FilterBufferInterpretedUnits: 40, FilterBufferInterpretedSavedNS: 40,
	}
	if got := calibration.FilterBufferBreakEven(40, 16, false); got != 72 {
		t.Fatalf("compiled callback changed its existing admission: %d", got)
	}
	if got := calibration.FilterBufferBreakEven(40, 16, true); got != 9 {
		t.Fatalf("interpreter work was priced as an already compiled callback: %d", got)
	}
	calibration.FilterBufferInterpretedSavedNS = 0
	if got := calibration.FilterBufferBreakEven(40, 16, true); got != 72 {
		t.Fatalf("unmeasured interpreter work bypassed the conservative estimate: %d", got)
	}
	calibration.FilterBufferSavedNS = 0
	calibration.FilterBufferInterpretedSavedNS = 40
	if got := calibration.FilterBufferBreakEven(40, 16, false); got != math.MaxInt {
		t.Fatalf("an unprofitable compiled callback was admitted: %d", got)
	}
	if got := calibration.FilterBufferBreakEven(40, 16, true); got != 9 {
		t.Fatalf("measured interpreter saving was hidden by the native-call estimate: %d", got)
	}
}

func TestJITCalibrationAnchorsCallBoundaryToTrivialShapes(t *testing.T) {
	observations := []jitCalibrationObservation{
		{workUnits: 0, callNS: 4},
		{workUnits: 0, callNS: 6},
		{workUnits: 10, callNS: 25},
		{workUnits: 20, callNS: 45},
		{workUnits: 30, callNS: 1000}, // scheduler outlier
	}
	boundary := calibrationCallBoundary(observations)
	if boundary != 5 {
		t.Fatalf("call boundary = %g, want median trivial-call cost 5", boundary)
	}
	if unit := calibrationPredicateUnit(observations, boundary); math.Abs(unit-2) > 0.001 {
		t.Fatalf("predicate unit = %g, want robust median 2", unit)
	}
}

func TestJITExpressionCostUsesDeclarationMetadata(t *testing.T) {
	procedure := calibrationProcedure(`(lambda (value) (> (+ value 3) 50))`)
	got := JITExpressionCost(procedure.Body)
	if got <= 2 {
		t.Fatalf("expression cost = %d, expected generated declaration costs", got)
	}
	if got != JITExpressionCost(procedure.Body) {
		t.Fatal("expression cost is not deterministic")
	}
}

func TestJITExpressionCostDoesNotInterpretQuotedData(t *testing.T) {
	quoted := Read("jit calibration quoted data", `(quote ((+ 1 2) (> 3 2)))`, true)
	for quoted.GetTag() == tagSourceInfo {
		quoted = quoted.SourceInfo().value
	}
	declaration := DeclarationForValue(quoted.Slice()[0])
	want := 1
	if declaration != nil && declaration.Type != nil && declaration.Type.JITInlineCost != 0 {
		want = int(declaration.Type.JITInlineCost)
	}
	if got := JITExpressionCost(quoted); got != want {
		t.Fatalf("quoted expression cost = %d, want only quote emitter cost %d", got, want)
	}
}

func TestJITStartupCalibrationPublishesImmutableCostModel(t *testing.T) {
	first := CalibrateJITCosts()
	second := CurrentJITCosts()
	if first != second {
		t.Fatalf("calibration changed after publication: first=%+v second=%+v", first, second)
	}
	if !jitEnabled {
		if first.Enabled {
			t.Fatal("calibration is enabled in a build without the JIT experiment")
		}
		return
	}
	if !first.Enabled || first.ShapeCount != len(jitCalibrationShapes()) {
		t.Fatalf("unexpected calibrated shape set: %+v", first)
	}
	if first.SamplesPerShape != jitCalibrationSamples || first.CalibrationNS <= 0 {
		t.Fatalf("invalid calibration sampling metadata: %+v", first)
	}
	if first.EmitFixedNS < 0 || first.EmitUnitNS < 0 || first.PublishFixedNS < 0 ||
		first.DirectCallNS < 0 || first.PredicateUnitNS < 0 || first.BufferCompileNS < 0 || first.BufferSavedNS < 0 {
		t.Fatalf("calibration published a negative cost: %+v", first)
	}
	t.Logf("JIT startup calibration: %+v", first)
}

func TestVectorReducerBreakEven(t *testing.T) {
	c := JITCostCalibration{Enabled: true, VectorCompileNS: 100, VectorRowNS: 2, BufferDirectNativeNS: 2, BufferDirectJITNS: 7, BufferMaxUnits: 2, BufferCompileUnitNS: 5, FilterBufferInterpretedSavedNS: 12}
	for _, tc := range []struct {
		kind        SerialProcKind
		units, want int
	}{
		{SerialProcNative, 1, math.MaxInt}, {SerialProcJIT, 2, 40}, {SerialProcGeneral, 4, 22}, {SerialProcConstant, 0, math.MaxInt},
	} {
		if got := c.VectorReducerBreakEven(tc.kind, tc.units); got != tc.want {
			t.Fatalf("%v cost %d got %d want %d", tc.kind, tc.units, got, tc.want)
		}
	}
	c.VectorRowNS = 0
	if c.VectorReducerBreakEven(SerialProcJIT, 1) != math.MaxInt {
		t.Fatal("missing vector calibration admitted")
	}
}

func TestVectorLoopBudget(t *testing.T) {
	c := JITCostCalibration{Enabled: true, VectorRowNS: 0.25, BufferFusedNS: 4, BufferMaxUnits: 2, FilterBufferFusedNS: 15, FilterBufferMaxUnits: 5}
	if c.VectorLoopBudget(2, false) != 8 || c.VectorLoopBudget(10, true) != 60 {
		t.Fatal("masked getter budget must use calibrated work for the selected expression")
	}
	c.VectorRowNS = 0
	if c.VectorLoopBudget(10, true) != 0 {
		t.Fatal("admitted a masked loop without calibration")
	}
}
