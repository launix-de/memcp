/*
Copyright (C) 2026  Carl-Philip Haensch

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
	"strings"
	"sync"
	"testing"
	"unsafe"
)

func sourceCoverageCounts(source string) (covered, total int) {
	type point struct {
		line int
		col  int
	}
	points := make(map[point]bool)
	for _, info := range sourceCoverageSnapshot() {
		if info != nil && info.source == source {
			key := point{line: info.line, col: info.col}
			points[key] = points[key] || info.wasInterpreted()
		}
	}
	for _, executed := range points {
		total++
		if executed {
			covered++
		}
	}
	return covered, total
}

func TestSourceCoverageRegistrySupportsConcurrentCompilation(t *testing.T) {
	const source = "coverage-concurrent-registration.scm"
	const workers = 8
	const registrations = 100
	var done sync.WaitGroup
	done.Add(workers)
	for worker := range workers {
		go func() {
			defer done.Done()
			for index := range registrations {
				first := NewSourceInfo(SourceInfo{source: source, line: index + 1, col: worker + 1, value: NewNil()})
				repeated := NewSourceInfo(SourceInfo{source: source, line: index + 1, col: worker + 1, value: NewInt(1)})
				if first.SourceInfo().coverage == nil || first.SourceInfo().coverage != repeated.SourceInfo().coverage {
					t.Errorf("coordinate (%d, %d) did not retain a single coverage point", index+1, worker+1)
				}
				_ = sourceCoverageSnapshot()
			}
		}()
	}
	done.Wait()
	count := 0
	for _, info := range sourceCoverageSnapshot() {
		if info != nil && info.source == source {
			count++
		}
	}
	if count != workers*registrations {
		t.Fatalf("unique registered coverage points = %d, want %d", count, workers*registrations)
	}
}

func TestSourceCoverageTracksInterpreterExecutionOnly(t *testing.T) {
	env := newOptimizerTestEnv()
	optimizedSource := "coverage-optimizer-only.scm"
	Optimize(Read(optimizedSource, `(if true (+ 1 2) (+ 3 4))`, true), env, nil)
	if covered, total := sourceCoverageCounts(optimizedSource); total != 3 || covered != 0 {
		t.Fatalf("optimizer marked source coverage: covered=%d total=%d", covered, total)
	}

	runtimeSource := "coverage-interpreter.scm"
	Eval(Read(runtimeSource, `(if true (+ 1 2) (+ 3 4))`, true), env)
	if covered, total := sourceCoverageCounts(runtimeSource); total != 3 || covered != 2 {
		t.Fatalf("interpreter coverage = %d/%d, want selected branch plus root = 2/3", covered, total)
	}

	previous := SettingsTrackSourceCoverage
	SettingsTrackSourceCoverage = true
	defer func() { SettingsTrackSourceCoverage = previous }()
	preservedSource := "coverage-optimized-runtime.scm"
	optimized := Optimize(Read(preservedSource, `(lambda (x) (+ x 1))`, true), env, nil)
	if covered, total := sourceCoverageCounts(preservedSource); total != 3 || covered != 0 {
		t.Fatalf("coverage-preserving optimizer marked source coverage: covered=%d total=%d", covered, total)
	}
	proc := Eval(optimized, env)
	Apply(proc, NewInt(2))
	if covered, total := sourceCoverageCounts(preservedSource); total != 3 || covered != 2 {
		t.Fatalf("optimized interpreter coverage = %d/%d, want lambda and body but not parameter syntax = 2/3", covered, total)
	}
}

func TestSourceCoverageSharesOwnedLabelsAcrossCoordinates(t *testing.T) {
	const label = "coverage-owned-source.scm"
	request := label + strings.Repeat("x", 4096)
	borrowed := request[:len(label)]
	first := sourceCoveragePointFor(borrowed, 3, 5)
	second := sourceCoveragePointFor(strings.Clone(label), 3, 6)
	var a, b *sourceCoverageEntry
	for _, entry := range sourceCoverageSnapshot() {
		switch entry.sourceCoveragePoint {
		case first:
			a = entry
		case second:
			b = entry
		}
	}
	if a == nil || b == nil || a.source != label || b.source != label || a.line != 3 || a.col != 5 || b.line != 3 || b.col != 6 {
		t.Fatal("snapshot lost source coordinates")
	}
	if unsafe.StringData(a.source) == unsafe.StringData(borrowed) {
		t.Fatal("coverage must own the source name independently of the request")
	}
	if unsafe.StringData(a.source) != unsafe.StringData(b.source) {
		t.Fatal("positions in the same source retained separate copies of the name")
	}
	info := SourceInfo{coverage: first}
	info.markInterpreted()
	if !a.wasInterpreted() || b.wasInterpreted() {
		t.Fatal("snapshot must retain independent live execution flags")
	}
	if first == second || first != sourceCoveragePointFor(label, 3, 5) ||
		first == sourceCoveragePointFor(label, 4, 5) || first == sourceCoveragePointFor("other-"+label, 3, 5) {
		t.Fatal("coverage identity must include source, line and column")
	}
}
