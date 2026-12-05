/*
Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later
*/
package storage

import "github.com/launix-de/memcp/scm"

// The fixed native catalog declaration, not a physical compression class, owns
// this scalar domain. A normal raw rebuild can mix already-numeric main cells
// with new Bool delta cells and keep them in an exact SCMER main carrier.
// Select the main decoder once per prepared column using the actual canonical
// relation and immutable layout; a same-spelled user table supplies no proof.
func catalogBooleanMainColumn(source *table, name string) bool {
	for relation, native := range systemSchemaTables {
		if native == nil || source != native {
			continue
		}
		for _, field := range catalogRelations[relation].columns() {
			if field.column == name {
				return field.kind == catalogBool
			}
		}
		return false
	}
	return false
}

// Reconstruct only the exact binary numeric grammar of an already-proved
// stored MAIN BOOL field. Do not truth-coerce invalid numbers or other tags:
// the unchanged untrusted row validator still rejects them. Logical delta
// cells never enter this decoder; their native value tags remain authoritative.
func catalogStoredBoolean(value scm.Scmer) scm.Scmer {
	if value.IsInt() {
		switch value.Int() {
		case 0:
			return scm.NewBool(false)
		case 1:
			return scm.NewBool(true)
		}
	} else if value.IsFloat() {
		switch value.Float() {
		case 0:
			return scm.NewBool(false)
		case 1:
			return scm.NewBool(true)
		}
	}
	return value
}
