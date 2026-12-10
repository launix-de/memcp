/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import "errors"
import "sync"
import "sync/atomic"

import "github.com/launix-de/memcp/storage/mosi"

// Actual native schema admission, separate from local definition/publication.
// A nil selected adapter records actual absence. Only this package's existing
// schema/maintenance owners construct it; it has no Scheme or wire constructor.
type schemaMOSIWriteAccess struct {
	db      *database
	name    string
	owner   *transactionState
	adapter *replicationManager
	cell    *replicaCell
	release func()
	closed  atomic.Bool
	closeMu sync.Mutex
}

func (*schemaMOSIWriteAccess) MarshalJSON() ([]byte, error) {
	return nil, errors.New("native schema MOSI access is local and cannot be serialized")
}

func (access *schemaMOSIWriteAccess) Close() error {
	access.closeMu.Lock()
	defer access.closeMu.Unlock()
	if access.closed.Load() {
		return nil
	}
	if access.release != nil {
		access.release()
	}
	access.closed.Store(true)
	return nil
}

// selected is the actual effective adapter already sampled by the calling
// owner, just as GetWrite sampled it before native acquisition. No local mutex
// is retained here. The later publication boundary reattests this SAME choice.
func (db *database) acquireSchemaMOSI(tx *TxContext, selected *replicationManager, readProof *mosi.ReadLease, blocking bool) *schemaMOSIWriteAccess {
	access := &schemaMOSIWriteAccess{db: db, name: db.Name, adapter: selected}
	if tx != nil {
		access.owner = tx.transactionState
	}
	accepted := false
	defer func() {
		if !accepted {
			_ = access.Close()
		}
	}()
	if selected != nil {
		var admitted bool
		access.cell, access.release, admitted = selected.writeResource(mosiResource{Database: access.name}, tx, blocking, readProof)
		if !admitted || access.cell == nil || access.release == nil {
			if !blocking {
				panic("schema access conflicts with another schema transaction; retry transaction")
			}
			panic("schema mutation native writer was not admitted")
		}
	}
	accepted = true
	return access
}

// Consume the exact operation's native access into the existing publication
// lifetime. In particular a nil-Tx operation must NOT acquire a second nil-owner
// writer: native MOSI deliberately does not treat nil as a nested owner.
// A false result has released both owners and never reacquires another mode.
func (db *database) publishSchemaMOSI(tx *TxContext, native *schemaMOSIWriteAccess) (WriteAccess, bool) {
	var owner *transactionState
	if tx != nil {
		owner = tx.transactionState
	}
	if native == nil || native.db != db || native.owner != owner || native.closed.Load() {
		panic("native schema publication requires its actual admitted operation")
	}
	locked, accepted := false, false
	defer func() {
		if !accepted {
			if locked {
				db.catalogPublicationMu.Unlock()
			}
			_ = native.Close()
		}
	}()
	db.catalogPublicationMu.Lock()
	locked = true
	if db.Name != native.name || effectiveSchemaReplication(db) != native.adapter {
		return WriteAccess{}, false
	}
	tx.requireSchemaMutationMOSIAdapter(db, native.adapter)
	db.ensureLoaded()
	accepted = true
	return WriteAccess{release: func() {
		db.catalogPublicationMu.Unlock()
		_ = native.Close()
	}}, true
}
