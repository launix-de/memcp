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
	payload []byte
}

func (f lookupCheckpointFixture) ReadColumn(string, string) io.ReadCloser {
	return io.NopCloser(bytes.NewReader(f.payload))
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
					score.markLookupRecovery([]*storageShard{shard})
					shard.columns["score"] = nil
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
