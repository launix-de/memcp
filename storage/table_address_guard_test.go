/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/launix-de/memcp/scm"
)

func TestNativeAddressTextTracksPublicationAndEscapedNames(t *testing.T) {
	db := newDatabase()
	db.Name = "address\n\"schema"
	incarnation := uuid.NewString()
	db.incarnation.Store(&incarnation)
	for _, name := range []string{"items", "a\\b\"\n", strings.Repeat("界", 128)} {
		target := &table{schema: db, Name: name, RuntimeIdentity: uuid.NewString()}
		db.tables.Set(name, target)
		want := fmt.Sprintf("(table %q false (list %q %q %q %q) false nil)", db.Name, nativeTableAddressVersion, incarnation, target.RuntimeIdentity, name)
		if got := target.String(); got != want {
			t.Fatalf("published address = %q, want %q", got, want)
		}
		db.tables.Remove(name)
		want = fmt.Sprintf("(table %q false %q false nil)", db.Name, name)
		if got := target.String(); got != want {
			t.Fatalf("unpublished address = %q, want %q", got, want)
		}
	}
}

func TestNativeAddressGuardDoesNotLoadOrRebind(t *testing.T) {
	db := newDatabase()
	db.Name = "native-address-guard-" + uuid.NewString()
	incarnation := uuid.NewString()
	db.incarnation.Store(&incarnation)
	databases.Set(db.Name, db)
	t.Cleanup(func() { databases.Remove(db.Name) })
	first := &table{schema: db, Name: ".input", RuntimeIdentity: uuid.NewString(), RuntimeOnly: true}
	db.tables.Set(first.Name, first)
	address := scm.NewSlice([]scm.Scmer{scm.NewString(nativeTableAddressVersion), scm.NewString(incarnation), scm.NewString(first.RuntimeIdentity), scm.NewString(first.Name)})
	// A cold descriptor has no backend. Any accidental GetRead/ensureLoaded
	// would panic instead of giving the required conservative cache miss.
	if nativeTableAddressVisible(db.Name, address, nil) {
		t.Fatal("cold namespace was declared applicable")
	}
	db.legacyCatalog.Store(&catalogSnapshot{version: 1})
	if !nativeTableAddressVisible(db.Name, address, nil) {
		t.Fatal("installed original generation was rejected")
	}
	second := &table{schema: db, Name: first.Name, RuntimeIdentity: uuid.NewString(), RuntimeOnly: true}
	db.tables.Set(second.Name, second)
	if nativeTableAddressVisible(db.Name, address, nil) {
		t.Fatal("same-name successor accepted the old address")
	}
	requirePanic(t, func() { db.resolveNativeAddress(address, nil) })
	fresh := scm.NewSlice([]scm.Scmer{scm.NewString(nativeTableAddressVersion), scm.NewString(incarnation), scm.NewString(second.RuntimeIdentity), scm.NewString(second.Name)})
	if !nativeTableAddressVisible(db.Name, fresh, nil) {
		t.Fatal("fresh generation was rejected")
	}
	replacement := newDatabase()
	replacement.Name = db.Name
	newIncarnation := uuid.NewString()
	replacement.incarnation.Store(&newIncarnation)
	databases.Set(db.Name, replacement)
	if nativeTableAddressVisible(db.Name, fresh, nil) {
		t.Fatal("replaced database accepted a predecessor address")
	}
	requirePanic(t, func() { replacement.resolveNativeAddress(fresh, nil) })
	databases.Remove(db.Name)
	if nativeTableAddressVisible(db.Name, fresh, nil) {
		t.Fatal("absent database was declared applicable")
	}
}

func TestNativeAddressGuardKeepsMalformedAddressesAsErrors(t *testing.T) {
	valid := []scm.Scmer{scm.NewString(nativeTableAddressVersion), scm.NewString(uuid.NewString()), scm.NewString(uuid.NewString()), scm.NewString("items")}
	for _, test := range []struct {
		name    string
		address scm.Scmer
	}{
		{"nil", scm.NewNil()},
		{"short", scm.NewSlice(valid[:3])},
		{"field", scm.NewSlice([]scm.Scmer{valid[0], scm.NewInt(1), valid[2], valid[3]})},
		{"version", scm.NewSlice([]scm.Scmer{scm.NewString("unknown"), valid[1], valid[2], valid[3]})},
		{"generation", scm.NewSlice([]scm.Scmer{valid[0], valid[1], scm.NewString("invalid"), valid[3]})},
		{"zero-generation", scm.NewSlice([]scm.Scmer{valid[0], valid[1], scm.NewString(uuid.Nil.String()), valid[3]})},
	} {
		t.Run(test.name, func(t *testing.T) {
			// Malformed input must fail even when no database exists; it cannot
			// be disguised as an ordinary absent-generation cache miss.
			requirePanic(t, func() { nativeTableAddressVisible("missing-native-address-guard-db", test.address, nil) })
		})
	}
}

func TestNativeAddressGuardUsesThePublishedVisibilityCut(t *testing.T) {
	db := newDatabase()
	db.Name = "native-address-cut-" + uuid.NewString()
	incarnation := uuid.NewString()
	db.incarnation.Store(&incarnation)
	databases.Set(db.Name, db)
	t.Cleanup(func() { databases.Remove(db.Name) })
	target := &table{schema: db, Name: "items", RuntimeIdentity: uuid.NewString(), CreatorTxID: "not-published"}
	target.CatalogVersion.Store(4)
	db.tables.Set(target.Name, target)
	address := scm.NewSlice([]scm.Scmer{scm.NewString(nativeTableAddressVersion), scm.NewString(incarnation), scm.NewString(target.RuntimeIdentity), scm.NewString(target.Name)})
	db.legacyCatalog.Store(&catalogSnapshot{version: 3})
	if nativeTableAddressVisible(db.Name, address, nil) {
		t.Fatal("unpublished generation was visible without its original owner")
	}
	db.legacyCatalog.Store(&catalogSnapshot{version: 4})
	if !nativeTableAddressVisible(db.Name, address, nil) {
		t.Fatal("accepted publication was not visible")
	}
	target.dropVersion.Store(5)
	db.legacyCatalog.Store(&catalogSnapshot{version: 5})
	if nativeTableAddressVisible(db.Name, address, nil) {
		t.Fatal("dropped generation remained applicable")
	}
}

func TestNativeAddressGuardDoesNotReplaceTerminalTransactionAdmission(t *testing.T) {
	db := newDatabase()
	db.Name = "native-address-terminal-" + uuid.NewString()
	incarnation := uuid.NewString()
	db.incarnation.Store(&incarnation)
	db.legacyCatalog.Store(&catalogSnapshot{version: 1})
	databases.Set(db.Name, db)
	t.Cleanup(func() { databases.Remove(db.Name) })
	target := &table{schema: db, Name: "items", RuntimeIdentity: uuid.NewString()}
	db.tables.Set(target.Name, target)
	address := scm.NewSlice([]scm.Scmer{scm.NewString(nativeTableAddressVersion), scm.NewString(incarnation), scm.NewString(target.RuntimeIdentity), scm.NewString(target.Name)})
	for _, abort := range []bool{false, true} {
		tx := NewTxContext(TxACID)
		if abort {
			tx.Rollback()
		} else if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		// These are exactly tx_check's two owners. It is cancellation/read
		// validation, not a new grant to start work on a terminal transaction.
		tx.checkQueryCancellation()
		if err := tx.validateSerializableReads(); err != nil {
			t.Fatal(err)
		}
		if !nativeTableAddressVisible(db.Name, address, tx) {
			t.Fatal("metadata applicability invented a terminal-state policy")
		}
		if _, err := newNativeMutationBinding(tx, scm.NewNil()); err == nil {
			t.Fatal("boolean applicability bypassed existing terminal mutation admission")
		}
	}
}
