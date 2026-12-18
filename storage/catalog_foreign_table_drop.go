/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Caller holds changes.mu and the registered schema view. This recognizes an
// already accepted committed FK retirement; it grants no new endpoint rights.
// Its parent effects must remain in the final ordered native program.
func (changes *publicCatalogChanges) retiresForeignChildLocked(tx *TxContext, child *table, history []catalogDeclarationAmendment) bool {
	if tx == nil || tx.transactionState == nil || changes.owner != tx.transactionState || child == nil || child.schema != changes.db {
		return false
	}
	found, cuts := false, 0
	for _, entry := range history {
		if entry.source != nil && entry.allocator == nil && entry.table == nil && entry.check == nil && entry.checkDrop == nil &&
			entry.publicKey == nil && entry.foreignDrop == nil && entry.foreign == nil && entry.constraintState == nil &&
			entry.statementTrigger == nil && entry.column == nil && entry.tableDrop == nil && entry.tableRename == nil {
			continue // SOURCE keeps its own existing name reservation/rights owner
		}
		if entry.retiresKeyWithTable(child) {
			continue
		}
		if column := entry.column; column != nil && column.table == child &&
			column.declaration == nil && column.propertyRemoval == nil && column.propertyChange == nil &&
			column.appendDeclaration == nil && column.allocator == nil && column.rename == nil && column.drop == nil && !column.nameMetadataOnly &&
			column.defaultDeclaration.Table == child.Name && column.defaultDeclaration.Identity == child.RuntimeIdentity {
			continue // the existing table cut already owns dead child defaults
		}
		if cut := entry.tableDrop; cut != nil && cut.table == child && cut.declaration.Name == child.Name && cut.declaration.Identity == child.RuntimeIdentity {
			cuts++
			if cuts > 1 {
				return false
			}
			continue
		}
		drop := entry.foreignDrop
		if drop == nil || drop.addition != nil || entry.publicKey != nil || entry.foreign != nil || entry.constraintState != nil ||
			entry.allocator != nil || entry.table != nil || entry.source != nil || entry.check != nil || entry.checkDrop != nil ||
			entry.statementTrigger != nil || entry.column != nil || entry.tableDrop != nil || entry.tableRename != nil {
			return false
		}
		d := drop.declaration
		parent := changes.db.tables.Get(d.Foreign.Tbl2)
		if d.Foreign.Tbl1 != child.Name || d.ChildIdentity != child.RuntimeIdentity || parent == nil || parent == child ||
			parent.RuntimeIdentity != d.ParentIdentity || parent.RuntimeIdentity == child.RuntimeIdentity || tx.ownsTableDrop(parent) {
			return false
		}
		seenChild, seenParent := false, false
		for _, endpoint := range drop.endpoints {
			if endpoint != child && endpoint != parent || endpoint == nil || endpoint.schema != changes.db ||
				changes.db.tables.Get(endpoint.Name) != endpoint || !endpoint.committedAt(changes.db.catalogView().version) {
				return false
			}
			lease := changes.leases[endpoint]
			if lease == nil || lease.owner != &endpoint.writeAdmission || lease.transaction != tx.transactionState || !lease.declaration {
				return false
			}
			seenChild = seenChild || endpoint == child
			seenParent = seenParent || endpoint == parent
		}
		if !seenChild || !seenParent {
			return false
		}
		// Enabled predecessors own four exact headers. Disabled predecessors
		// correctly own none; the ordinary FK owner validates that absence/state.
		expected := foreignDropPrograms(child, parent, d.Foreign)
		if len(drop.programs) != len(expected) || len(drop.reservations) != len(expected) {
			return false
		}
		for i, program := range expected {
			for _, actual := range []foreignKeyTrigger{drop.programs[i], drop.reservations[i]} {
				if actual.table != program.table || actual.trigger.Name != program.trigger.Name || actual.trigger.Timing != program.trigger.Timing || !actual.trigger.IsSystem {
					return false
				}
			}
		}
		found = true
	}
	return found
}

// V34 is deliberately not a general successor of every previous operation.
// It owns one retired child and the committed FK removals still affecting its
// surviving parent(s). Child key/default removals are already dead at this cut.
func (record *catalogDecisionRecord) validateForeignTableRetirementProfile() error {
	if record.Namespace != "" || len(record.Tables) != 0 || len(record.TableDrops) != 1 || len(record.NativeDeclarations) == 0 ||
		len(record.ForeignKeys) != 0 || len(record.ForeignDrops) != 0 || len(record.ForeignHistory) != 0 ||
		len(record.Checks) != 0 || len(record.CheckDrops) != 0 || len(record.StatementTriggers) != 0 ||
		len(record.ColumnDefaults) != 0 || len(record.ColumnDeclarations) != 0 || len(record.ColumnAppends) != 0 ||
		len(record.AllocatorResets) != 0 || len(record.ColumnPropertyRemovals) != 0 {
		return fmt.Errorf("foreign table retirement requires its exact standalone child program")
	}
	cut := record.TableDrops[0]
	for _, action := range record.NativeDeclarations {
		d := action.Foreign
		if action.Operation != "foreign_drop" || d == nil || d.Foreign.Tbl1 != cut.Name || d.ChildIdentity != cut.Identity ||
			d.Foreign.Tbl2 == cut.Name || d.ParentIdentity == cut.Identity {
			return fmt.Errorf("foreign table retirement lost its retired child or surviving parent")
		}
	}
	return validateNativeDeclarationShape(record.NativeDeclarations)
}

// Known but unowned fields fail even when spelled as explicit NULL/empty data.
// Common authority/header and participant validation remains in the one decoder.
func validateForeignTableRetirementFields(fields map[string]json.RawMessage) error {
	for field := range fields {
		switch strings.ToLower(field) {
		case "format", "kind", "database", "incarnation", "transaction", "decision", "installation", "boot", "namespace", "version", "distributed", "authority_storage", "participants", "tables", "table_drops", "native_declarations", "sources":
		default:
			return fmt.Errorf("field %s is outside foreign table retirement authority", field)
		}
	}
	return nil
}

func (record *catalogDecisionRecord) hasForeignTableRetirement() bool {
	if len(record.TableDrops) == 0 || len(record.Tables) != 0 || record.hasNameDeclarationActions() || record.hasOwnedKeyDeclarationActions() {
		return false
	}
	for _, action := range record.NativeDeclarations {
		if action.Operation == "foreign_drop" {
			return true
		}
	}
	return false
}
