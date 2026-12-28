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
package scm

import (
	"strings"
	"sync"
	"sync/atomic"
)

type sourceCoverageLocation struct {
	line int
	col  int
}

// The registry owns the label and coordinates. Compiled code needs only the
// shared execution flag, which must never retain an AST or environment.
type sourceCoveragePoint struct {
	interpreted atomic.Uint32
}

func (point *sourceCoveragePoint) wasInterpreted() bool {
	return point.interpreted.Load() != 0
}

var (
	sourceCoverageMu    sync.RWMutex
	sourceCoverageFiles = make(map[string]map[sourceCoverageLocation]*sourceCoveragePoint)
)

func sourceCoveragePointFor(source string, line, col int) *sourceCoveragePoint {
	sourceCoverageMu.Lock()
	defer sourceCoverageMu.Unlock()
	points := sourceCoverageFiles[source]
	if points == nil {
		points = make(map[sourceCoverageLocation]*sourceCoveragePoint)
		sourceCoverageFiles[strings.Clone(source)] = points
	}
	location := sourceCoverageLocation{line, col}
	if point := points[location]; point != nil {
		return point
	}
	point := new(sourceCoveragePoint)
	points[location] = point
	return point
}

type sourceCoverageEntry struct {
	source string
	sourceCoverageLocation
	*sourceCoveragePoint
}

// Materialize coordinates only for reporting. Keep the live flags shared
// with the interpreter, including marks made after the snapshot.
func sourceCoverageSnapshot() []*sourceCoverageEntry {
	sourceCoverageMu.RLock()
	defer sourceCoverageMu.RUnlock()
	count := 0
	for _, points := range sourceCoverageFiles {
		count += len(points)
	}
	entries := make([]sourceCoverageEntry, count)
	snapshot := make([]*sourceCoverageEntry, 0, count)
	for source, points := range sourceCoverageFiles {
		for location, point := range points {
			entry := &entries[len(snapshot)]
			*entry = sourceCoverageEntry{source, location, point}
			snapshot = append(snapshot, entry)
		}
	}
	return snapshot
}

func sourceCoverageMatchesPrefix(source string, prefix string) bool {
	if prefix == "" || strings.HasPrefix(source, prefix) {
		return true
	}
	if strings.HasSuffix(prefix, "/") {
		return strings.Contains(source, "/"+prefix)
	}
	return false
}

func sourceCoverageReport(a ...Scmer) Scmer {
	prefix := ""
	if len(a) > 0 {
		prefix = String(a[0])
	}

	type fileStats struct {
		total        int
		covered      int
		coveredLines map[int]bool
		allLines     map[int]bool
	}

	stats := map[string]*fileStats{}
	for _, point := range sourceCoverageSnapshot() {
		if point.source == "" || !sourceCoverageMatchesPrefix(point.source, prefix) {
			continue
		}
		fs := stats[point.source]
		if fs == nil {
			fs = &fileStats{
				coveredLines: map[int]bool{},
				allLines:     map[int]bool{},
			}
			stats[point.source] = fs
		}
		fs.total++
		fs.allLines[point.line] = true
		if point.wasInterpreted() {
			fs.covered++
			fs.coveredLines[point.line] = true
		}
	}

	total := 0
	covered := 0
	fileRows := make([]Scmer, 0, len(stats))
	for source, fs := range stats {
		total += fs.total
		covered += fs.covered

		uncoveredLines := make([]Scmer, 0)
		for line := range fs.allLines {
			if !fs.coveredLines[line] {
				uncoveredLines = append(uncoveredLines, NewInt(int64(line)))
			}
		}

		percent := 100.0
		if fs.total > 0 {
			percent = float64(fs.covered) * 100.0 / float64(fs.total)
		}
		fileRows = append(fileRows, NewSlice([]Scmer{
			NewString("source"), NewString(source),
			NewString("total"), NewInt(int64(fs.total)),
			NewString("covered"), NewInt(int64(fs.covered)),
			NewString("percent"), NewFloat(percent),
			NewString("uncovered_lines"), NewSlice(uncoveredLines),
		}))
	}

	percent := 100.0
	if total > 0 {
		percent = float64(covered) * 100.0 / float64(total)
	}
	return NewSlice([]Scmer{
		NewString("total"), NewInt(int64(total)),
		NewString("covered"), NewInt(int64(covered)),
		NewString("percent"), NewFloat(percent),
		NewString("files"), NewSlice(fileRows),
	})
}
