/*
Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later
*/
package storage

import (
	"encoding/json"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/launix-de/memcp/scm"
)

// These tests call the CURRENT native API, not a SQL parser or a mirror of
// ValidString. The deliberately permissive neutral compiler makes malformed
// source/language observable unless the declaration owner rejects it first.
func sourceUTF8Fixture(t *testing.T, suffix string) (*database, string, *atomic.Int64) {
	t.Helper()
	target, _ := createDurabilityTestTable(t, "source_utf8_"+suffix, 0)
	language := "source-utf8-λ-test-" + suffix
	calls := new(atomic.Int64)
	compiler := scm.NewFunc(func(a ...scm.Scmer) scm.Scmer {
		calls.Add(1)
		source := a[0]
		return scm.NewFunc(func(...scm.Scmer) scm.Scmer { return source })
	})
	for _, name := range []string{language, language + "\xff", language + "\xc0\xaf", language + "\xed\xa0\x80", language + "\xe2\x82"} {
		triggerLanguageCompilers.Lock()
		previous, existed := triggerLanguageCompilers.byName[name]
		triggerLanguageCompilers.Unlock()
		registerTriggerLanguage(name, compiler)
		key, prior, had := name, previous, existed
		t.Cleanup(func() {
			triggerLanguageCompilers.Lock()
			defer triggerLanguageCompilers.Unlock()
			if had {
				triggerLanguageCompilers.byName[key] = prior
			} else {
				delete(triggerLanguageCompilers.byName, key)
			}
		})
	}
	return target.schema, language, calls
}

func requireSourceUTF8Failure(t *testing.T, expected string, body func()) {
	t.Helper()
	var failure any
	func() {
		defer func() { failure = recover() }()
		body()
	}()
	if failure == nil || fmt.Sprint(failure) != expected {
		t.Fatal("native source admission did not return the fixed expected refusal")
	}
}

func TestSourceUTF8RejectsCreateAndReplaceBeforeCompilerOrSchemaAdmission(t *testing.T) {
	for _, mode := range []string{"implicit", "cs", "acid"} {
		t.Run(mode, func(t *testing.T) {
			db, language, calls := sourceUTF8Fixture(t, "admission_"+mode)
			if !CreateProcedure(db.Name, "baseline", language, "original", scm.NewNil(), false) {
				t.Fatal("baseline source creation failed")
			}
			original := db.procedures.Get("baseline")
			var tx *TxContext
			if mode != "implicit" {
				kind := TxCursorStability
				if mode == "acid" {
					kind = TxACID
				}
				tx = NewTxContext(kind)
				defer tx.Rollback()
			}
			for _, replace := range []bool{false, true} {
				for _, field := range []string{"name", "source", "language"} {
					for _, invalid := range []string{"\xff", "\xc0\xaf", "\xed\xa0\x80", "\xe2\x82"} {
						name, body, dialect := "new_source", "body", language
						if replace {
							name = "baseline"
						}
						expected := "source declaration requires UTF-8 source and language"
						switch field {
						case "name":
							name += invalid
							expected = "source declaration requires a nonempty UTF-8 name"
						case "source":
							body += invalid
						case "language":
							// This exact malformed language is registered; its refusal
							// cannot be mistaken for unknown-compiler rejection.
							dialect = language + invalid
						}
						beforeCalls, beforeCount := calls.Load(), len(db.procedures.GetAll())
						boundary := 0
						var depth uint32
						if tx != nil {
							boundary, depth = tx.schemaBoundary(), tx.Depth
						}
						requireSourceUTF8Failure(t, expected, func() {
							CreateProcedure(db.Name, name, dialect, body, scm.NewNil(), replace,
								sourceProcedureOptions{transaction: tx, mustExist: replace})
						})
						if calls.Load() != beforeCalls || len(db.procedures.GetAll()) != beforeCount ||
							db.procedures.Get("baseline") != original || db.procedures.Get(name) != nil && name != "baseline" {
							t.Fatal("malformed source reached compiler or changed declaration directory")
						}
						if tx != nil && (tx.State != TxActive || tx.Depth != depth || tx.schemaBoundary() != boundary || tx.schemas.leases.Load() != nil) {
							t.Fatal("malformed source changed original transaction state or acquired schema ownership")
						}
					}
				}
			}
			if !CreateProcedure(db.Name, "after_refusal", language, "still valid", scm.NewNil(), false,
				sourceProcedureOptions{transaction: tx}) {
				t.Fatal("refused input poisoned later valid declaration")
			}
			if tx != nil {
				tx.Rollback()
				if db.procedures.Get("after_refusal") != nil || db.procedures.Get("baseline") != original {
					t.Fatal("original rollback failed after malformed input refusal")
				}
			}
		})
	}
}

func TestSourceUTF8RejectsDropBeforeWriterIncludingIfExists(t *testing.T) {
	for _, mode := range []TxMode{TxCursorStability, TxACID} {
		t.Run(fmt.Sprint(mode), func(t *testing.T) {
			db, language, calls := sourceUTF8Fixture(t, "drop_"+fmt.Sprint(mode))
			CreateProcedure(db.Name, "baseline", language, "original", scm.NewNil(), false)
			original := db.procedures.Get("baseline")
			for _, explicit := range []bool{false, true} {
				var tx *TxContext
				if explicit {
					tx = NewTxContext(mode)
					defer tx.Rollback()
				}
				for _, ignored := range []bool{false, true} {
					beforeCalls := calls.Load()
					requireSourceUTF8Failure(t, "source declaration requires a nonempty UTF-8 name", func() {
						DropProcedure(db.Name, "baseline\xff", ignored, tx)
					})
					if calls.Load() != beforeCalls || db.procedures.Get("baseline") != original || len(db.procedures.GetAll()) != 1 {
						t.Fatal("malformed DROP changed an existing source")
					}
					if tx != nil && (tx.State != TxActive || tx.schemaBoundary() != 0 || tx.schemas.leases.Load() != nil) {
						t.Fatal("malformed DROP acquired original-T schema ownership")
					}
				}
				if tx != nil {
					tx.Rollback()
				}
			}
		})
	}
}

func TestSourceUTF8ValidUnicodeRetainsOriginalTransactionSavepointAndParameters(t *testing.T) {
	for _, mode := range []TxMode{TxCursorStability, TxACID} {
		t.Run(fmt.Sprint(mode), func(t *testing.T) {
			db, language, calls := sourceUTF8Fixture(t, "unicode_"+fmt.Sprint(mode))
			name := "résumé_\ufffd"
			parameters := scm.NewSlice([]scm.Scmer{scm.NewString("opaque bytes"), scm.NewString("\xff"), scm.NewNil(), scm.NewInt(-7)})
			CreateProcedure(db.Name, name, language, "λ original \ufffd", parameters, false)
			baseline := db.procedures.Get(name)
			tx := NewTxContext(mode)
			defer tx.Rollback()
			state := tx.transactionState
			CreateProcedure(db.Name, name, language, "λ private", parameters, true,
				sourceProcedureOptions{transaction: tx, mustExist: true})
			private := db.procedures.Get(name)
			point := tx.CreateSavepoint()
			beforeCalls := calls.Load()
			requireSourceUTF8Failure(t, "source declaration requires UTF-8 source and language", func() {
				CreateProcedure(db.Name, name, language, "bad\xff", parameters, true,
					sourceProcedureOptions{transaction: tx, mustExist: true})
			})
			if calls.Load() != beforeCalls || db.procedures.Get(name) != private || tx.transactionState != state || tx.Mode != mode || tx.State != TxActive {
				t.Fatal("malformed replacement changed private definition or original transaction")
			}
			CreateProcedure(db.Name, name, language, "λ second", parameters, true,
				sourceProcedureOptions{transaction: tx, mustExist: true})
			tx.RollbackToSavepoint(point)
			if db.procedures.Get(name) != private || scm.Apply(Procedure(db.Name, name, false, tx)).String() != "λ private" {
				t.Fatal("savepoint did not restore exact original-T source declaration")
			}
			if tx.transactionState != state || tx.Mode != mode {
				t.Fatal("source validation changed original transaction identity or mode")
			}
			tx.Rollback()
			if db.procedures.Get(name) != baseline || scm.Apply(Procedure(db.Name, name, false)).String() != "λ original \ufffd" {
				t.Fatal("rollback lost exact valid Unicode predecessor")
			}
			encoded, err := json.Marshal(db.procedures.Get(name).Parameters)
			if err != nil {
				t.Fatal(err)
			}
			want, err := json.Marshal(parameters)
			if err != nil || string(encoded) != string(want) {
				t.Fatal("native source UTF-8 validation altered portable parameter bytes")
			}
			accepted := NewTxContext(mode)
			defer accepted.Rollback()
			acceptedState := accepted.transactionState
			CreateProcedure(db.Name, name, language, "λ committed", parameters, true,
				sourceProcedureOptions{transaction: accepted, mustExist: true})
			if err := accepted.Commit(); err != nil {
				t.Fatal(err)
			}
			if accepted.transactionState != acceptedState || accepted.Mode != mode || accepted.State != TxCommitted ||
				scm.Apply(Procedure(db.Name, name, false)).String() != "λ committed" {
				t.Fatal("accepted Unicode source changed transaction owner or committed result")
			}
		})
	}
}

func TestSourceUTF8ValidCommittedDefinitionSurvivesPortableRecovery(t *testing.T) {
	db, language, _ := sourceUTF8Fixture(t, "recovery")
	const name = "über_\ufffd"
	const body = "valid 日本語 \ufffd"
	parameters := scm.NewSlice([]scm.Scmer{scm.NewString("\xff"), scm.NewNil(), scm.NewInt(19)})
	tx := NewTxContext(TxACID)
	defer tx.Rollback()
	CreateProcedure(db.Name, name, language, body, parameters, false, sourceProcedureOptions{transaction: tx})
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(db)
	if err != nil {
		t.Fatal(err)
	}
	var restored database
	if err := json.Unmarshal(encoded, &restored); err != nil {
		t.Fatal(err)
	}
	definition := restored.procedures.Get(name)
	if definition == nil || definition.Name != name || definition.Language != language || definition.Source != body || definition.compiled.Load() != nil {
		t.Fatal("portable recovery changed Unicode declaration or retained runtime callable")
	}
	gotParameters, err := json.Marshal(definition.Parameters)
	if err != nil {
		t.Fatal(err)
	}
	wantParameters, err := json.Marshal(parameters)
	if err != nil || string(gotParameters) != string(wantParameters) || scm.Apply(definition.callable(restored.Name)).String() != body {
		t.Fatal("portable recovered declaration changed source result or parameter data")
	}
}
