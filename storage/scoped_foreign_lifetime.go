/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import "unsafe"

// Native-only provenance, minted when the actual relation scope has adopted
// this exact child generation. It is not a persisted flag or a name policy.
// A surviving parent borrows the same lifetime through its FK and programs.
type scopedForeignLifetime struct {
	child      *table
	scope      *relationScope
	generation string
	mode       *databaseLocalDeclarationLease
}

func newScopedForeignLifetime(child *table, mode *databaseLocalDeclarationLease) *scopedForeignLifetime {
	if !scopedForeignChild(child) || !child.relationLifetime.owns(child) || mode == nil || mode.db != child.schema || !child.schema.catalog.rootReady.Load() {
		panic("scoped foreign lifetime requires its actual adopted child")
	}
	return &scopedForeignLifetime{child: child, scope: child.relationLifetime, generation: child.RuntimeIdentity, mode: mode}
}

func (lifetime *scopedForeignLifetime) require() {
	if lifetime == nil || lifetime.child == nil || lifetime.mode == nil || lifetime.mode.db != lifetime.child.schema || !scopedForeignChild(lifetime.child) || lifetime.scope != lifetime.child.relationLifetime ||
		lifetime.generation == "" || lifetime.generation != lifetime.child.RuntimeIdentity {
		panic("scoped foreign lifetime lost its exact native child")
	}
}

func durableForeignDeclarations(current []foreignKey) []foreignKey {
	result := make([]foreignKey, 0, len(current))
	for _, key := range current {
		if key.scopedLifetime != nil {
			key.scopedLifetime.require()
			continue
		}
		result = append(result, key)
	}
	return result
}

func durableScopedForeignTriggers(current []TriggerDescription) []TriggerDescription {
	result := make([]TriggerDescription, 0, len(current))
	for _, trigger := range current {
		if trigger.scopedForeignLifetime != nil {
			trigger.scopedForeignLifetime.require()
			continue
		}
		result = append(result, trigger)
	}
	return result
}

// Durable catalog projection replaces only durable declarations. Current
// native scoped obligations keep their actual scope and full enforcement.
func restoreScopedForeignDeclarations(durable, current []foreignKey) []foreignKey {
	result := append([]foreignKey(nil), durable...)
	for _, key := range current {
		if key.scopedLifetime != nil {
			key.scopedLifetime.require()
			result = append(result, key)
		}
	}
	return result
}

func scopedForeignLifetimeBytes() uint {
	return uint(unsafe.Sizeof(scopedForeignLifetime{})) + uint(unsafe.Sizeof(databaseLocalDeclarationLease{}))
}

// Release only after the actual runtime identity has been physically retired,
// or after the original undo restored ALL public endpoint preimages.
func (t *table) releaseScopedForeignLifetime() {
	if lifetime := t.scopedForeignLifetime.Swap(nil); lifetime != nil {
		_ = lifetime.mode.Close()
	}
}
