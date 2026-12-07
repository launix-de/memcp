/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import "fmt"
import "testing"
import "sync"
import "github.com/launix-de/memcp/scm"

func TestNativeTriggerTrailingCapabilityUnion(t *testing.T) {
	source, _ := createDurabilityTestTable(t, "trigger_capability_union", 0)
	tx := NewTxContext(TxACID)
	defer tx.Rollback()
	cache, _ := CreateTable(nil, source.schema.Name, ".prejoin:union", Cache, false)
	cache.RuntimeOnly = true
	t.Cleanup(func() { GlobalCache.Remove(cache); source.schema.tables.Remove(cache.Name) })
	transaction, target := scm.NewAny(tx), NewTableScmer(cache)
	typedNil := scm.NewAny((*TxContext)(nil))
	state := scm.NewAny(tx.transactionState)
	remote := scm.NewAny(&remoteShardObject{source: cache})
	cases := []struct {
		operands        []scm.Scmer
		cache, original scm.Scmer
	}{
		{nil, scm.NewNil(), scm.NewNil()},
		{[]scm.Scmer{scm.NewNil()}, scm.NewNil(), scm.NewNil()},
		{[]scm.Scmer{scm.NewNil(), scm.NewNil()}, scm.NewNil(), scm.NewNil()},
		{[]scm.Scmer{transaction}, scm.NewNil(), transaction},
		{[]scm.Scmer{target}, target, scm.NewNil()},
		{[]scm.Scmer{transaction, target}, target, transaction},
		{[]scm.Scmer{target, transaction}, target, transaction},
		{[]scm.Scmer{transaction, scm.NewNil()}, scm.NewNil(), transaction},
		{[]scm.Scmer{scm.NewNil(), transaction}, scm.NewNil(), transaction},
		{[]scm.Scmer{target, scm.NewNil()}, target, scm.NewNil()},
		{[]scm.Scmer{scm.NewNil(), target}, target, scm.NewNil()},
		{[]scm.Scmer{typedNil}, scm.NewNil(), scm.NewNil()},
		{[]scm.Scmer{typedNil, target}, target, scm.NewNil()},
		{[]scm.Scmer{target, typedNil}, target, scm.NewNil()},
		{[]scm.Scmer{state, target}, target, state},
		{[]scm.Scmer{target, state}, target, state},
		{[]scm.Scmer{remote, transaction}, remote, transaction},
		{[]scm.Scmer{transaction, remote}, remote, transaction},
	}
	for i, test := range cases {
		cache, original := normalizeNativeTriggerOperands(test.operands)
		if cache != test.cache || original != test.original {
			t.Fatalf("case%d changed native capability identity or nil semantics", i)
		}
	}
}

func TestNativeTriggerRejectsWrongCapabilityTuplesBeforeEffects(t *testing.T) {
	source, _ := createDurabilityTestTable(t, "trigger_capability_invalid", 1)
	tx := NewTxContext(TxACID)
	defer tx.Rollback()
	transaction, target := scm.NewAny(tx), NewTableScmer(source)
	typedNil := scm.NewAny((*TxContext)(nil))
	invalid := [][]scm.Scmer{
		{transaction, transaction}, {target, target}, {typedNil, transaction}, {transaction, typedNil},
		{scm.NewString("transaction")}, {scm.NewBool(true)}, {scm.NewInt(1)}, {scm.NewAny(&struct{}{})},
		{scm.NewAny((*nativeMutationInput)(nil))}, {scm.NewAny((*transactionState)(nil))},
		{scm.NewAny((*remoteShardObject)(nil))}, {scm.NewAny(&remoteShardObject{})},
		{scm.NewCustom(TagTable, nil)}, {scm.NewNil(), scm.NewNil(), scm.NewNil()},
	}
	before, dirty := len(source.Triggers), source.schema.schemaDirty.Load()
	for i, operands := range invalid {
		arguments := []scm.Scmer{target, scm.NewString(fmt.Sprintf("must-not-register-%d", i)), scm.NewString("after_insert"),
			scm.NewString(""), scm.NewString(""), scm.NewFunc(func(...scm.Scmer) scm.Scmer { t.Error("invalid tuple invoked a body"); return scm.NewNil() }), scm.NewBool(false)}
		arguments = append(arguments, operands...)
		failure := schemaSourceCaught(func() { scm.Apply(scm.Globalenv.Vars["createtrigger"], arguments...) })
		if failure == nil || len(source.Triggers) != before || source.schema.schemaDirty.Load() != dirty {
			t.Fatalf("invalid tuple%d was accepted or changed native declaration state: %v", i, failure)
		}
	}
	nativeTriggerAssertCompleteRows(t, source, nil, map[int64]string{1: "row-00000001"})
}

func TestNativeTriggerInputRolesRetainActualOriginalConsumption(t *testing.T) {
	source, _ := createDurabilityTestTable(t, "trigger_capability_inputs", 0)
	left, right := NewTxContext(TxCursorStability), NewTxContext(TxCursorStability)
	defer left.Rollback()
	defer right.Rollback()
	capture := func(owner *TxContext) scm.Scmer {
		return withTableMutation([]*table{source}, nativeMutationDescriptor{event: nativeMutationUpdate}, owner, scm.NewNil(),
			scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
				if _, ok := args[0].Any().(*nativeMutationInput); !ok {
					t.Fatal("fixture did not obtain an actual native input")
				}
				return args[0]
			}))
	}
	first, second := capture(left), capture(right)
	for i, input := range []scm.Scmer{first, second} {
		cache, original := normalizeNativeTriggerOperands([]scm.Scmer{scm.NewNil(), input})
		if !cache.IsNil() || original != input {
			t.Fatal("normalization replaced an input or its original")
		}
		want := left
		if i == 1 {
			want = right
		}
		if scmerToTxContext(original) != want {
			t.Fatal("input resolved to another original executor")
		}
	}
	left.Rollback()
	if failure := schemaSourceCaught(func() { scmerToTxContext(first) }); failure != "native mutation input original transaction has finished" {
		t.Fatalf("finished original lost its existing input refusal: %v", failure)
	}
	if scmerToTxContext(second) != right {
		t.Fatal("one decision invalidated another actual original")
	}
	nativeTriggerAssertCompleteRows(t, source, nil, map[int64]string{})
}

func TestNativeTriggerBothABIsRetainCanonicalCacheLifetime(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprint(legacy), func(t *testing.T) {
			source, _ := createDurabilityTestTable(t, "trigger_capability_cache", 0)
			db := source.schema
			cache, _ := CreateTable(nil, db.Name, ".prejoin:capability", Cache, false)
			cache.RuntimeOnly = true
			owner, observer := NewTxContext(TxACID), NewTxContext(TxACID)
			defer owner.Rollback()
			defer observer.Rollback()
			owner.readSchema(db, schemaReadDefinitions, nil, nil)
			observer.readSchema(db, schemaReadDefinitions, nil, nil)
			calls := 0
			register := func() {
				arguments := []scm.Scmer{NewTableScmer(source), scm.NewString(".prejoin:capability|items|after_insert"), scm.NewString("after_insert"),
					scm.NewString(""), scm.NewString(""), scm.NewFunc(func(...scm.Scmer) scm.Scmer { calls++; return scm.NewBool(true) }), scm.NewBool(false)}
				if legacy {
					arguments = append(arguments, scm.NewAny(owner), NewTableScmer(cache))
				} else {
					arguments = append(arguments, NewTableScmer(cache), scm.NewAny(owner))
				}
				scm.Apply(scm.Globalenv.Vars["createtrigger"], arguments...)
			}
			cache.initializeCache(nil, func(*scm.SessionState) { register() })
			if owner.hasSchemaWriter(db) {
				t.Fatal("cache dependency became user declaration DDL")
			}
			owner.Rollback()
			if db.GetTable(cache.Name) != cache || !cache.cacheInitialized {
				t.Fatal("using rollback discarded canonical cache")
			}
			source.ExecuteTriggers(AfterInsert, nil, dataset{scm.NewInt(1), scm.NewString("committed")}, nil, nil)
			if calls != 1 || cache.cacheTriggerSources.Load() == nil {
				t.Fatal("rollback lost maintenance or reverse dependency")
			}
			GlobalCache.Stop()
			defer resumeOwnershipTestCache()
			if !keytableCleanup(cache, nil) || len(source.GetTriggers(AfterInsert, nil, nativeAllTriggers, nil)) != 0 {
				t.Fatal("eviction left stale maintenance")
			}
			if cache.acquireCacheUse() {
				t.Fatal("evicted cache remained available")
			}
		})
	}
}

func nativeTriggerAssertCompleteRows(t *testing.T, target *table, tx *TxContext, want map[int64]string) {
	t.Helper()
	var mu sync.Mutex
	actual := make(map[int64]string)
	target.scan(tx, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil, nil,
		scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewBool(true) }), []string{"id", "payload"},
		scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
			mu.Lock()
			defer mu.Unlock()
			if _, exists := actual[args[1].Int()]; exists {
				t.Error("duplicate source row")
			}
			actual[args[1].Int()] = args[2].String()
			return scm.NewNil()
		}), scm.NewNil(), scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewNil() }), false)
	if len(actual) != len(want) {
		t.Fatalf("complete rows = %v, want %v", actual, want)
	}
	for id, payload := range want {
		if value, exists := actual[id]; !exists || value != payload {
			t.Fatalf("complete rows = %v, want %v", actual, want)
		}
	}
}
