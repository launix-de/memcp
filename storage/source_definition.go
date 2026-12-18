/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"unicode/utf8"
	"unsafe"

	"github.com/launix-de/memcp/scm"
)

// sourceDefinitionReceipt is a refusal witness, not schema authority. The
// transaction still acquires the normal writer before comparing its actual
// installed slot. A receipt never enters Parameters, persisted code or a plan.
type sourceDefinitionReceipt struct {
	mu           sync.Mutex
	database     *database
	transaction  *transactionState
	name         string
	before       *ProcedureDescription
	visible      *ProcedureDescription
	beforeHeld   bool
	visibleHeld  bool
	chargedBytes uint
	closed       bool
}

func (*sourceDefinitionReceipt) MarshalJSON() ([]byte, error) {
	return nil, errors.New("native source predecessor receipt is local and cannot be serialized")
}

func (*sourceDefinitionReceipt) String() string { return "<native source predecessor receipt>" }

func (receipt *sourceDefinitionReceipt) Close() error {
	receipt.mu.Lock()
	if receipt.closed {
		receipt.mu.Unlock()
		return nil
	}
	receipt.closed = true
	db, before, visible := receipt.database, receipt.before, receipt.visible
	beforeHeld, visibleHeld, bytes := receipt.beforeHeld, receipt.visibleHeld, receipt.chargedBytes
	receipt.database, receipt.transaction = nil, nil
	receipt.before, receipt.visible, receipt.name = nil, nil, ""
	receipt.beforeHeld, receipt.visibleHeld, receipt.chargedBytes = false, false, 0
	receipt.mu.Unlock()
	if beforeHeld {
		before.releaseSourceMemory(db)
	}
	if visibleHeld {
		visible.releaseSourceMemory(db)
	}
	if bytes != 0 {
		db.adjustMetadataMemory(bytes, 0)
	}
	return nil
}

func (receipt *sourceDefinitionReceipt) requireInvocationLocked(tx *TxContext, db *database, name string) {
	if receipt.closed || tx == nil || tx.transactionState == nil || tx.State != TxActive || tx.decisionStarted || tx.coordinator != nil || tx.remoteObject != nil || tx.remoteInvocation ||
		receipt.transaction != tx.transactionState || receipt.database != db || receipt.name != name || databases.Get(db.Name) != db {
		panic("source predecessor receipt does not belong to this active original declaration")
	}
}

func (receipt *sourceDefinitionReceipt) requireInvocation(tx *TxContext, db *database, name string) {
	receipt.mu.Lock()
	defer receipt.mu.Unlock()
	receipt.requireInvocationLocked(tx, db, name)
}

// Caller holds the actual publication writer and db.schemalock. The receipt
// does not replace name-presence, native writer, catalog or decision checks.
func (receipt *sourceDefinitionReceipt) requirePredecessor(tx *TxContext, db *database, name string, previous *ProcedureDescription) {
	receipt.mu.Lock()
	defer receipt.mu.Unlock()
	receipt.requireInvocationLocked(tx, db, name)
	if receipt.before != previous || previous != nil && previous.sourceReservation {
		panic("source declaration predecessor changed before publication")
	}
}

func requireSourceDefinitionReader(tx *TxContext, db *database) {
	if tx == nil || tx.transactionState == nil || tx.State != TxActive || tx.decisionStarted || tx.coordinator != nil || tx.remoteObject != nil || tx.remoteInvocation ||
		db == nil || db == systemSchemaDB || databases.Get(db.Name) != db {
		panic("source_definition requires its active original transaction and installed database")
	}
	lease := tx.schemaLease(db)
	if lease == nil || lease.db != db || !(lease.write && lease.access.Load() != nil || lease.readLocked.Load()) {
		panic("source_definition requires an already owned full definition lease")
	}
}

// SourceDefinition returns the portable metadata and exact predecessor from
// ONE native observation. GetRead uses the already admitted definition owner;
// an unmaterialized COLD map must never be treated as an absent source slot.
func SourceDefinition(tx *TxContext, schema, name string) scm.Scmer {
	if name == "" || !utf8.ValidString(name) {
		panic("source_definition requires a nonempty UTF-8 source name")
	}
	db := databases.Get(schema)
	requireSourceDefinitionReader(tx, db)
	receipt := &sourceDefinitionReceipt{}
	// The existing resource constructor pins the original decision lifetime.
	// Its private producer starts outside every publication/schema lock.
	key := fmt.Sprintf("native-source-predecessor:%p", receipt)
	value := tx.getOrComputeResource(key, scm.NewFunc(func(...scm.Scmer) scm.Scmer {
		ready := false
		defer func() {
			if !ready {
				receipt.Close()
			}
		}()
		requireSourceDefinitionReader(tx, db)
		db.GetRead(tx)
		requireSourceDefinitionReader(tx, db)
		func() {
			db.schemalock.RLock()
			defer db.schemalock.RUnlock()
			requireSourceDefinitionReader(tx, db)
			before, visible := db.observeSourceDefinition(name, tx)
			if before != nil && before.sourceReservation {
				panic("source_definition cannot retain an in-progress source reservation")
			}
			receipt.database, receipt.transaction = db, tx.transactionState
			receipt.before, receipt.visible = before, visible
			if before != nil {
				before.retainSourceMemory(db)
				receipt.beforeHeld = true
			}
			if visible != nil && visible != before {
				visible.retainSourceMemory(db)
				receipt.visibleHeld = true
			}
		}()
		// No parameter graph, compiler or size callback is visited beneath the
		// schema lock. Only this owned fixed container is charged here.
		receipt.name = strings.Clone(name)
		bytes := uint(unsafe.Sizeof(*receipt)) + uint(len(receipt.name))
		db.adjustMetadataMemory(0, bytes)
		receipt.chargedBytes = bytes
		ready = true
		return scm.NewAny(receipt)
	}))
	actual, ok := value.Any().(*sourceDefinitionReceipt)
	if !ok || actual != receipt {
		panic("source_definition resource requires its actual native receipt")
	}
	receipt.mu.Lock()
	defer receipt.mu.Unlock()
	receipt.requireInvocationLocked(tx, db, name)
	declaration := scm.NewNil()
	if receipt.visible != nil {
		declaration = procedureDeclaration(receipt.visible)
	}
	return scm.NewSlice([]scm.Scmer{value, declaration})
}
