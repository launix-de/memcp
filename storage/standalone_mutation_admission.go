/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"sync"
	"unsafe"

	"github.com/launix-de/memcp/scm"
)

// A standalone mutation borrows the existing database mode authority. Its
// transaction resource owns the pin until the SAME native decision/finisher
// retires resources. This is not a second mode registry or catalog phase.
type standaloneMutationAdmission struct {
	database    *database
	transaction *transactionState
	mode        *databaseLocalDeclarationLease
	bytes       uint
	closeMu     sync.Mutex
	retainer    *schemaMutationMOSILease
	closeAsked  bool
	closed      bool
	once        sync.Once
}

func (admission *standaloneMutationAdmission) Close() error {
	admission.closeMu.Lock()
	defer admission.closeMu.Unlock()
	admission.closeAsked = true
	if admission.retainer != nil {
		return nil // the SAME charged owner now retires after native inputs
	}
	return admission.closeLocked()
}

// Caller owns closeMu. No callbacks or native admission are run during close.
func (admission *standaloneMutationAdmission) closeLocked() error {
	admission.once.Do(func() {
		_ = admission.mode.Close()
		admission.database.adjustMetadataMemory(admission.bytes, 0)
		admission.closed = true
	})
	return nil
}

// Lookup only the one actual original resource. A pending factory is resolved
// OUTSIDE schemas.mu by its caller; never wait for a sibling needing that lock.
func (tx *TxContext) standaloneMutationForSchema(db *database) (*standaloneMutationAdmission, <-chan struct{}) {
	scope := tx.resourceScope()
	scope.mu.Lock()
	entry := scope.entries["native-standalone-mutation/"+db.Name]
	scope.mu.Unlock()
	if entry == nil {
		return nil, nil
	}
	select {
	case <-entry.done:
	default:
		return nil, entry.done
	}
	if entry.failure != nil {
		panic(entry.failure)
	}
	admission, ok := entry.value.Any().(*standaloneMutationAdmission)
	if !ok || admission == nil {
		panic("standalone mutation resource belongs to another native owner")
	}
	admission.closeMu.Lock()
	defer admission.closeMu.Unlock()
	if admission.closed || admission.database != db || admission.transaction != tx.transactionState ||
		admission.mode == nil || admission.mode.db != db || admission.mode.maintenance || GetDatabase(db.Name) != db {
		panic("standalone mutation resource belongs to another native owner")
	}
	return admission, nil
}

// Resolve only at native operator setup, before shard/schema/UNIQUE locks or
// callbacks/defaults. A captured row callback must BORROW that operation's
// lifetime; it cannot construct a fresh admission after the operation ended.
// Closing that callback lifetime is an independent native owner prerequisite.
func (tx *TxContext) admitStandaloneMutation(db *database) *standaloneMutationAdmission {
	if tx == nil || tx.transactionState == nil {
		panic("standalone mutation requires an active native transaction")
	}
	state := tx.transactionState
	key := "native-standalone-mutation/" + db.Name
	value := tx.getOrComputeResource(key, scm.NewFunc(func(...scm.Scmer) scm.Scmer {
		// The existing factory construction count excludes decision/reset until
		// this producer either publishes its value or unwinds every prefix.
		mode := db.admitLocalCatalog(false)
		accepted := false
		charged := false
		bytes := uint(unsafe.Sizeof(standaloneMutationAdmission{})) + uint(unsafe.Sizeof(*mode))
		// Existing resource/header/key and map/channel bookkeeping estimate;
		// readers consume only the database's producer-updated numeric scalar.
		bytes += uint(unsafe.Sizeof(transactionResource{})) + uint(len(key)) + 128
		defer func() {
			if !accepted {
				_ = mode.Close()
				if charged {
					db.adjustMetadataMemory(bytes, 0)
				}
			}
		}()
		admission := &standaloneMutationAdmission{database: db, transaction: state, mode: mode, bytes: bytes}
		db.adjustMetadataMemory(0, bytes)
		charged = true
		result := scm.NewAny(admission)
		// The ORIGINAL standalone locality/namespace admission above is still
		// mandatory, including for role-excluded effective-native absence.
		// Only after it succeeds may an existing schema original transfer its
		// one selected-local pin into this same newly charged admission.
		func() {
			tx.schemas.mu.Lock()
			defer tx.schemas.mu.Unlock()
			if schema := tx.schemaMutationMOSI(db); schema != nil {
				schema.adoptStandaloneMutation(admission)
			}
		}()
		// No fallible work follows the exact-owner handoff. The factory has
		// already constructed/charged its value, and decision is excluded.
		accepted = true
		return result
	}))
	// A string key is lookup, never authority. Attest the actual native owner,
	// including an old same-name database or a different transaction resource.
	admission, ok := value.Any().(*standaloneMutationAdmission)
	if !ok || admission.database != db || admission.transaction != state || GetDatabase(db.Name) != db {
		panic("standalone mutation resource belongs to another native owner")
	}
	return admission
}
