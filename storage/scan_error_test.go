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
import "errors"
import "strings"
import "testing"
import "github.com/launix-de/go-mysqlstack/sqldb"
import "github.com/launix-de/memcp/scm"

func TestScanErrorOmitsStackFromClientError(t *testing.T) {
	err := scanError{
		r:     "Column does not exist: `test`.`tbl`.`col`",
		stack: "goroutine 1 [running]:\nexample stack",
	}

	want := "Column does not exist: `test`.`tbl`.`col`"
	if got := err.Error(); got != want {
		t.Fatalf("scanError.Error() = %q, want %q", got, want)
	}
}

// A scan may overlap the schema owner's eviction/publication work. Access-time
// accounting must use the retained declaration generation, never Columns' mutable
// slice header or backing array.
func TestTouchTempColumnsDuringDeclarationPublication(t *testing.T) {
	retained := &column{Name: "retained", IsTemp: true}
	retired := &column{Name: "retired", IsTemp: true}
	tbl := &table{Columns: []*column{retained, retired}}
	tbl.columnNamesSnapshot.Store(&tableColumnNamesSnapshot{declarations: append([]*column(nil), tbl.Columns...)})
	start, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		<-start
		for i := 0; i < 10000; i++ {
			tbl.Columns = tbl.Columns[:1]
			if i%2 == 0 {
				tbl.Columns = append(tbl.Columns, retired)
			}
			tbl.columnNamesSnapshot.Store(&tableColumnNamesSnapshot{declarations: append([]*column(nil), tbl.Columns...)})
		}
	}()
	close(start)
	for i := 0; i < 10000; i++ {
		touchTempColumns(tbl)
	}
	<-done
	if retained.lastAccessed == 0 {
		t.Fatal("scan did not touch its retained temporary column")
	}
}

func TestScanErrorPreservesEarliestNestedOrigin(t *testing.T) {
	cause := errors.New("native callback rejected")
	original := scanError{r: cause, stack: "original shard panic"}
	for _, test := range []struct {
		name  string
		cause any
		want  string
	}{
		{name: "direct native cause", cause: cause, want: "outer shard rethrow"},
		{name: "nested scan", cause: original, want: original.stack},
		{name: "empty intermediate capture", cause: scanError{r: original}, want: original.stack},
		{name: "multiple nested rethrows", cause: scanError{r: original, stack: "intermediate shard rethrow"}, want: original.stack},
		{name: "SCM opaque value", cause: scm.NewAny(original), want: original.stack},
		{name: "empty inherited origin", cause: scanError{r: cause}, want: "outer shard rethrow"},
	} {
		t.Run(test.name, func(t *testing.T) {
			failure := scanError{r: test.cause, stack: "outer shard rethrow"}
			if got := failure.OriginalStack(); got != test.want {
				t.Fatalf("OriginalStack() = %q, want %q", got, test.want)
			}
			if failure.OriginalFailure() != test.cause || nativeFailureOriginalValue(failure) != cause {
				t.Fatal("stack projection changed the original opaque failure chain")
			}
			if got, want := failure.Error(), fmt.Sprint(test.cause); got != want {
				t.Fatalf("Error() = %q, want unchanged %q", got, want)
			}
			if strings.Contains(failure.Error(), failure.stack) || strings.Contains(failure.Error(), original.stack) {
				t.Fatal("the diagnostic stack leaked into the client message")
			}
		})
	}
	if got := (scanError{r: cause}).OriginalStack(); got != "" {
		t.Fatalf("absent stack was fabricated: %q", got)
	}
	if got := (scanError{r: scm.NewInt(17), stack: "scalar fallback"}).OriginalStack(); got != "scalar fallback" {
		t.Fatalf("language scalar lost local fallback: %q", got)
	}
}

func TestScanErrorPreservesSourceAnnotatedOriginAndNativeAuthority(t *testing.T) {
	previousBacktraces := scm.SettingsHaveGoodBacktraces
	scm.SettingsHaveGoodBacktraces = true
	defer func() { scm.SettingsHaveGoodBacktraces = previousBacktraces }()

	cause := errors.New("original native callback failure")
	original := scanError{r: cause, stack: "original inner native scan callback"}
	restored := &nativeStatementRestoredError{cause: original, transactionID: 37, statementGeneration: 11}
	environment := &scm.Env{Vars: scm.Vars{
		scm.Symbol("raise_original_scan_failure"): scm.NewFunc(func(...scm.Scmer) scm.Scmer { panic(restored) }),
	}, Outer: &scm.Globalenv}
	var decorated any
	func() {
		defer func() { decorated = recover() }()
		scm.Eval(scm.Read("nested-scan-origin.scm", "(raise_original_scan_failure)", true), environment)
	}()
	if decorated == nil {
		t.Fatal("actual SCM source callback did not fail")
	}
	if _, ok := decorated.(interface{ OriginalFailure() any }); !ok || !strings.Contains(fmt.Sprint(decorated), "in nested-scan-origin.scm:") {
		t.Fatalf("actual SCM sourceFailure decoration was not retained: %v", decorated)
	}
	environment.Vars[scm.Symbol("source_failure")] = scm.NewAny(decorated)
	annotated := scm.Eval(scm.Read(t.Name(), `(failure_annotate source_failure "language" "retained-provenance")`, false), environment)
	failure := scanError{r: annotated.Any(), stack: "outer ordered scan rethrow"}
	if got := failure.OriginalStack(); got != original.stack {
		t.Fatalf("SCM annotation/source/native chain returned %q, want %q", got, original.stack)
	}
	if failure.OriginalFailure() != annotated.Any() || nativeFailureOriginalValue(failure) != cause {
		t.Fatal("stack lookup changed native/language failure identity")
	}
	var observed *nativeStatementRestoredError
	if !errors.As(failure, &observed) || observed != restored || !observed.restoredBy(37, 11) || observed.restoredBy(37, 12) || observed.restoredBy(38, 11) {
		t.Fatal("stack lookup replaced or broadened the exact native restored-statement authority")
	}
	if got, want := failure.Error(), fmt.Sprint(annotated.Any()); got != want || !strings.Contains(got, "in nested-scan-origin.scm:") || strings.Contains(got, original.stack) {
		t.Fatalf("source/client diagnostic changed: got %q, want %q", got, want)
	}
	environment.Vars[scm.Symbol("outer_failure")] = scm.NewAny(failure)
	provenance := scm.Eval(scm.Read(t.Name(), `(failure_annotation outer_failure "language")`, false), environment)
	if !provenance.IsString() || provenance.String() != "retained-provenance" {
		t.Fatalf("original language provenance changed: %v", provenance)
	}
}

func TestIndependentMutationRequiresExactDecoratedDataFailure(t *testing.T) {
	original := &sqldb.SQLError{Num: 1062, State: "23000", Message: "duplicate"}
	other := *original
	completion := independentMutationOutcome{
		failure:     &independentMutationProducerFailure{cause: scm.NewAny(original)},
		dataFailure: original, transactionID: 37, statementGeneration: 11,
	}
	decorate := func(cause any) any {
		env := &scm.Env{Vars: scm.Vars{"cause": scm.NewAny(cause)}, Outer: &scm.Globalenv}
		return scm.Eval(scm.Read(t.Name(), `(failure_annotate cause "language" "test")`, false), env).Any()
	}
	restored := &nativeStatementRestoredError{cause: decorate(original), transactionID: 37, statementGeneration: 11}
	if !completion.ownsFailure(restored) {
		t.Fatal("lost the admitted writer failure")
	}
	for _, different := range []any{&other, decorate(&other), decorate(fmt.Errorf("cleanup: %w", original))} {
		restored.cause = different
		if completion.ownsFailure(restored) {
			t.Fatal("accepted a different failure or a cleanup error")
		}
	}
	restored.cause = decorate(original)
	restored.statementGeneration++
	if completion.ownsFailure(restored) {
		t.Fatal("accepted another statement")
	}
	restored.statementGeneration--
	restored.transactionID++
	if completion.ownsFailure(restored) {
		t.Fatal("accepted another transaction")
	}
}
