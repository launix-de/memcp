/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import "github.com/launix-de/memcp/scm"

// Definition consumers bind the namespace through readSchema before inspecting
// its identity. This lookup neither loads a catalog nor allocates a generation.
// In particular, a legacy database without an admitted durable identity stays
// unavailable instead of gaining an identity as a side effect of a read.
func schemaIdentity(tx *TxContext, name string) scm.Scmer {
	if tx == nil || tx.transactionState == nil || tx.State != TxActive {
		panic("schema identity requires an active native transaction")
	}
	// The virtual system-schema resolver may initialize its catalog on first
	// use. Only the already installed durable directory belongs to this read.
	db := databases.Get(name)
	if db == nil {
		return scm.NewNil()
	}
	lease := tx.schemaLease(db)
	if lease == nil || (!lease.write && !lease.readLocked.Load()) {
		panic("schema identity requires the original definition reader or writer")
	}
	identity := db.incarnationID()
	if databases.Get(name) != db {
		panic("schema identity belongs to a replaced database")
	}
	if identity == "" {
		return scm.NewNil()
	}
	return scm.NewString(identity)
}
