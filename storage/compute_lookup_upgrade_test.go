// Copyright (C) 2026 Carl-Philip Hänsch
// SPDX-License-Identifier: GPL-3.0-or-later

package storage

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"testing"

	"github.com/launix-de/memcp/scm"
)

type lookupCheckpointFixture struct {
	PersistenceEngine
	payload      []byte
	changedShard string
	hiddenShard  string
}

func (f lookupCheckpointFixture) ReadColumn(string, string) io.ReadCloser {
	return io.NopCloser(bytes.NewReader(f.payload))
}

func (f lookupCheckpointFixture) ReplayLog(shard string, readOnly bool) (map[string]struct{}, chan interface{}, PersistenceLogfile) {
	if !readOnly {
		panic("lookup recovery must not consume the source log")
	}
	entries := make(chan interface{}, 2)
	if shard == f.changedShard {
		entries <- LogEntryInsert{txID: "committed", cols: []string{"id"}, values: [][]scm.Scmer{{scm.NewInt(1)}}}
	} else if shard == f.hiddenShard {
		entries <- LogEntryInsertHidden{txID: "committed", cols: []string{"id"}, values: [][]scm.Scmer{{scm.NewInt(2)}}}
		entries <- LogEntryCommit{txID: "committed"}
	}
	close(entries)
	return map[string]struct{}{"committed": {}}, entries, nil
}

// Use independent wire fixtures so a writer regression cannot silently
// change the historical inputs. The constant body is a sentinel for execution.
// Dependency registration itself is exercised by stored-lookup-restart.yaml.
func TestComputedLookupCheckpointUpgrade(t *testing.T) {
	for version := uint8(0); version <= 4; version++ {
		for _, dependent := range []bool{false, true} {
			t.Run(fmt.Sprintf("v%d/dependent=%t", version, dependent), func(t *testing.T) {
				var wire bytes.Buffer
				put := func(v any) {
					t.Helper()
					if err := binary.Write(&wire, binary.LittleEndian, v); err != nil {
						t.Fatal(err)
					}
				}
				value := func(text string) {
					if version < 3 {
						put(uint32(len(text)))
					} else {
						put(uint64(len(text)))
					}
					wire.WriteString(text)
				}
				put(uint8(50))
				put(version)
				put(uint32(1)) // one stored row
				put(uint16(0)) // no input columns
				value(`[{"symbol":"lambda"},[],1128]`)
				put(uint16(0)) // uncompressed, no main
				put(uint32(1)) // one delta value
				put(uint32(0))
				value("128")
				put(uint32(1)) // valid row 0
				put(uint32(0))
				if version > 0 {
					put(uint8(0))
				}
				db := newDatabase()
				db.Name = "lookup_upgrade"
				db.persistence = lookupCheckpointFixture{payload: wire.Bytes()}
				score := &column{Name: "score"}
				score.storedLookup.Store(dependent)
				target := &table{schema: db, Name: "items", PersistencyMode: Safe, Columns: []*column{score}}
				shard := &storageShard{t: target, main_count: 1, columns: map[string]ColumnStorage{"score": nil}}
				proxy := shard.ensureColumnLoaded("score", false, nil).(*StorageComputeProxy)
				want := int64(128)
				repair := dependent && version < 4
				if repair {
					want = 1128
				}
				if _, cached := proxy.delta[0]; cached == repair {
					t.Fatalf("cached before first lookup = %t, want %t", cached, !repair)
				}
				if got := proxy.GetValue(0); !scm.Equal(got, scm.NewInt(want)) {
					t.Fatalf("first read %v, want %d", got, want)
				}
				if got := shard.hasPendingComputedWritesLocked(); got != repair {
					t.Fatalf("pending checkpoint = %t, want %t", got, repair)
				}
				var saved bytes.Buffer
				proxy.Serialize(&saved)
				expectedVersion := byte(3)
				if dependent {
					expectedVersion = 4
				}
				if saved.Bytes()[1] != expectedVersion {
					t.Fatalf("wrote version %d, want %d", saved.Bytes()[1], expectedVersion)
				}
				db.persistence = lookupCheckpointFixture{payload: saved.Bytes()}
				shard.columns["score"] = nil
				reopened := shard.ensureColumnLoaded("score", false, nil).(*StorageComputeProxy)
				if got, cached := reopened.delta[0]; !cached || !scm.Equal(got, scm.NewInt(want)) {
					t.Fatalf("missing saved value before second read, got %v, want %d", got, want)
				}
				if got := reopened.GetValue(0); !scm.Equal(got, scm.NewInt(want)) || shard.hasPendingComputedWritesLocked() {
					t.Fatalf("reopened %v, want a clean checkpoint with %d", got, want)
				}
				if dependent && version == 4 {
					// Even a v4 file needs repair when its source had committed
					// WAL, but the next generation must reuse its own values.
					// An independent lookup on the very same shard must still
					// use its checkpoint. Both proxies have the same sentinel.
					other := &column{Name: "other"}
					other.storedLookup.Store(true)
					mixed := &table{schema: db, Name: "mixed", PersistencyMode: Safe, Columns: []*column{score, other}}
					shard = &storageShard{t: mixed, main_count: 1, columns: map[string]ColumnStorage{"score": nil, "other": nil}}
					mixed.Shards = []*storageShard{shard}
					source := func(name string, id byte) *table {
						tbl := &table{schema: db, Name: name, PersistencyMode: Safe}
						input := &storageShard{t: tbl}
						input.uuid[0] = id
						tbl.Shards = []*storageShard{input}
						return tbl
					}
					changed, unchanged := source("changed", 2), source("unchanged", 3)
					// Include both an empty log and a committed, still hidden row.
					// Neither changes the visible input for the other lookup.
					hidden := source("hidden", 4)
					db.persistence = lookupCheckpointFixture{payload: saved.Bytes(), changedShard: changed.Shards[0].uuid.String(), hiddenShard: hidden.Shards[0].uuid.String()}
					sources := computeSources{loading: db, dependents: map[*table][]storedLookupTarget{
						changed:   {{mixed, score}},
						unchanged: {{mixed, other}},
						hidden:    {{mixed, other}},
					}}
					sources.markReplayedLookups()
					untouched := shard.ensureColumnLoaded("other", false, nil).(*StorageComputeProxy)
					if got := untouched.GetValue(0); !scm.Equal(got, scm.NewInt(128)) || shard.hasPendingComputedWritesLocked() {
						t.Fatalf("unrelated source replay discarded a clean lookup: %v", got)
					}
					recovered := shard.ensureColumnLoaded("score", false, nil).(*StorageComputeProxy)
					if got := recovered.GetValue(0); !scm.Equal(got, scm.NewInt(1128)) {
						t.Fatalf("replayed source left a stale lookup %v", got)
					}
					next := &storageShard{t: target, main_count: 1, columns: map[string]ColumnStorage{"score": nil}}
					next.uuid[0] = 1
					fresh := next.ensureColumnLoaded("score", false, nil).(*StorageComputeProxy)
					if got := fresh.GetValue(0); !scm.Equal(got, scm.NewInt(128)) || next.hasPendingComputedWritesLocked() {
						t.Fatalf("recovery marker leaked into another generation: %v", got)
					}
				}
			})
		}
	}
}
