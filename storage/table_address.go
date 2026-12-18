/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"strconv"

	"github.com/google/uuid"
	"github.com/launix-de/memcp/scm"
)

// V1 permanently identifies the database incarnation and table UUID; its final
// string is only a historical name hint. V2 additionally binds the physical key.
const nativeTableAddressVersion = "native-table-v2"
const legacyNativeTableAddressVersion = "native-table-v1"

func nativeTableAddressVersionSupported(version string) bool {
	return version == legacyNativeTableAddressVersion || version == nativeTableAddressVersion
}

// This is an inert address, not a retained handle or a visibility grant. The
// table constructor reattests its database, physical key, UUID and actual Tx.
func (t *table) nativeAddress(tx *TxContext) scm.Scmer {
	if t.ScopedSchema {
		return scm.NewNil()
	}
	if t.NativeIdentity(tx, schemaReadDefinitions, nil).IsNil() {
		return scm.NewNil()
	}
	return scm.NewSlice([]scm.Scmer{scm.NewString(nativeTableAddressVersion), scm.NewString(t.schema.incarnationID()), scm.NewString(t.RuntimeIdentity), scm.NewString(t.Name)})
}

func nativeTableAddressFields(address scm.Scmer) []scm.Scmer {
	if !address.IsSlice() || len(address.Slice()) != 4 {
		panic("invalid native table address")
	}
	fields := address.Slice()
	for _, v := range fields {
		if !v.IsString() {
			panic("invalid native table address field")
		}
	}
	if !nativeTableAddressVersionSupported(fields[0].String()) {
		panic("unsupported native table address version")
	}
	if id, err := uuid.Parse(fields[2].String()); err != nil || id == uuid.Nil {
		panic("invalid native table address generation")
	}
	return fields
}

// Select only an installed generation. This does not acquire schema/MOSI rights
// or attest visibility; each caller retains its existing admission and Tx checks.
func (db *database) nativeAddressTable(version, identity, physical string) *table {
	var t *table
	switch version {
	case legacyNativeTableAddressVersion:
		if identities := db.tableIdentities.Load(); identities != nil {
			t = (*identities)[identity]
		}
	case nativeTableAddressVersion:
		t = db.tables.Get(physical)
	}
	if t == nil || t.RuntimeIdentity != identity || t.retired.Load() || db.tables.Get(t.Name) != t {
		return nil
	}
	return t
}

func (db *database) resolveNativeAddress(address scm.Scmer, tx *TxContext) *table {
	fields := nativeTableAddressFields(address)
	if fields[1].String() != db.incarnationID() {
		panic("native table address belongs to a replaced database")
	}
	t := db.nativeAddressTable(fields[0].String(), fields[2].String(), fields[3].String())
	if t == nil || t.RuntimeIdentity != fields[2].String() || !t.visibleIn(tx, db.catalogView().version) {
		panic("native table address generation is not visible")
	}
	return t
}

// This is applicability, never a read grant or a successor lookup. Only the
// already installed namespace and authority are inspected; a cold/stale source
// takes the ordinary compiler path, which owns schema acquisition and loading.
func nativeTableAddressVisible(schema string, address scm.Scmer, tx *TxContext) bool {
	fields := nativeTableAddressFields(address)
	db := databases.Get(schema)
	if isSystemSchemaName(schema, false) {
		db = systemSchemaDB
	}
	if db == nil || db.incarnationID() != fields[1].String() {
		return false
	}
	if lease := tx.schemaLease(db); lease == nil || !lease.write && lease.reader.Load() == nil {
		if r := effectiveSchemaReplication(db); r != nil {
			cell := r.lookupCell(mosiResource{Database: db.Name})
			if cell == nil || !cell.ownstate.Phase().Readable() {
				return false
			}
		}
	}
	view := db.legacyCatalog.Load()
	if view == nil {
		return false
	}
	t := db.nativeAddressTable(fields[0].String(), fields[2].String(), fields[3].String())
	return t != nil && !t.retired.Load() && t.RuntimeIdentity == fields[2].String() && t.visibleIn(tx, view.version)
}

// String emits a table constructor. Build the complete expression in one
// buffer, checking the current publication on every call. AppendQuote grows
// the buffer as needed for escaped identifiers and long physical names.
func (t *table) String() string {
	var scratch [256]byte
	buf := append(scratch[:0], "(table "...)
	buf = strconv.AppendQuote(buf, t.schema.Name)
	buf = append(buf, " false "...)
	if t.RuntimeIdentity == "" || t.ScopedSchema || t.schema.tables.Get(t.Name) != t {
		buf = strconv.AppendQuote(buf, t.clusterPublishedName())
	} else {
		buf = append(buf, "(list "...)
		buf = strconv.AppendQuote(buf, nativeTableAddressVersion)
		buf = strconv.AppendQuote(append(buf, ' '), t.schema.incarnationID())
		buf = strconv.AppendQuote(append(buf, ' '), t.RuntimeIdentity)
		buf = strconv.AppendQuote(append(buf, ' '), t.Name)
		buf = append(buf, ')')
	}
	return string(append(buf, " false nil)"...))
}

// Code-only cold dependency discovery accepts constant list/quote constructors.
// It never evaluates a callback, reads a row, or converts an address to a name.
func staticNativeTableAddress(value scm.Scmer) (scm.Scmer, bool) {
	value = value.WithoutSourceInfo()
	if !value.IsSlice() {
		return scm.Scmer{}, false
	}
	parts := value.Slice()
	if len(parts) == 2 && callHeadIs(parts[0], "quote") {
		value = parts[1].WithoutSourceInfo()
		if !value.IsSlice() {
			return scm.Scmer{}, false
		}
		parts = value.Slice()
	}
	if len(parts) == 5 && callHeadIs(parts[0], "list") {
		parts = parts[1:]
		value = scm.NewSlice(parts)
	}
	if len(parts) != 4 {
		return scm.Scmer{}, false
	}
	for _, field := range parts {
		if !field.IsString() {
			return scm.Scmer{}, false
		}
	}
	if !nativeTableAddressVersionSupported(parts[0].String()) {
		return scm.Scmer{}, false
	}
	return value, true
}

func (ref tableRef) sameSource(other tableRef) bool {
	if ref.schema != other.schema || ref.table != other.table {
		return false
	}
	if ref.identity != "" || other.identity != "" {
		return ref.identity == other.identity && ref.incarnation == other.incarnation
	}
	return true
}

func (ref scanJoinInfo) sourceRef() tableRef {
	return tableRef{schema: ref.schema, table: ref.table, incarnation: ref.incarnation, identity: ref.identity, addressVersion: ref.addressVersion}
}

func (ref tableRef) resolve(tx *TxContext) *table {
	db := GetDatabase(ref.schema)
	if db == nil {
		return nil
	}
	if ref.identity == "" {
		return db.GetTableForTx(ref.table, false, tx)
	}
	db.GetRead(tx).Release()
	return ref.resolveLoaded(db, tx, db.catalogView().version)
}

func (ref tableRef) resolveLoaded(db *database, tx *TxContext, version uint64) *table {
	if db.incarnationID() != ref.incarnation {
		return nil
	}
	t := db.nativeAddressTable(ref.addressVersion, ref.identity, ref.table)
	if t == nil || t.RuntimeIdentity != ref.identity || !t.visibleIn(tx, version) {
		return nil
	}
	return t
}

// Native generated maintenance code retains a versioned generation address,
// never a physical key sent back through the public SQL-name constructor.
func (t *table) nativeAddressExpression() scm.Scmer {
	value := scm.NewSlice([]scm.Scmer{scm.NewString(nativeTableAddressVersion), scm.NewString(t.schema.incarnationID()), scm.NewString(t.RuntimeIdentity), scm.NewString(t.Name)})
	return scm.NewSlice([]scm.Scmer{scm.NewSymbol("quote"), value})
}
