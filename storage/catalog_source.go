/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"fmt"
	"sort"
	"unsafe"

	"github.com/launix-de/memcp/scm"
)

// Native source metadata uses the existing catalog decision, not a row table or
// a second transaction registry. Nil Definition is an actual name deletion.
type catalogSourceDeclaration struct {
	Name       string                `json:"name"`
	Definition *ProcedureDescription `json:"definition,omitempty"`
}

type catalogSourceAmendment struct {
	name    string
	before  *ProcedureDescription
	current *ProcedureDescription
}

// One point lookup selects the caller's pending definition or the committed
// predecessor. Repeated replacements never form a row-time predecessor chain.
func (db *database) visibleProcedure(name string, tx *TxContext) *ProcedureDescription {
	_, visible := db.observeSourceDefinition(name, tx)
	return visible
}

// The metadata and predecessor receipt consume this SAME slot observation.
func (db *database) observeSourceDefinition(name string, tx *TxContext) (*ProcedureDescription, *ProcedureDescription) {
	for {
		view := db.catalogView()
		definition := db.procedures.Get(name)
		if definition == nil {
			return definition, nil
		}
		version := definition.publicationVersion.Load()
		visible := definition.pendingDecision == "" || version != 0 && version <= view.version
		own := tx != nil && tx.State == TxActive && tx.pendingCatalogKey() == definition.pendingDecision
		if own && definition.sourceReservation {
			return definition, definition.previousCommitted.Load()
		}
		if visible || own {
			if definition.removed {
				return definition, nil
			}
			return definition, definition
		}
		if previous := definition.previousCommitted.Load(); previous != nil {
			return definition, previous
		}
		// Close may have retired the predecessor after catalog publication.
		// Do not turn an earlier sampled version into a false missing result.
		if db.catalogView().version == view.version {
			return definition, nil
		}
	}
}

func (definition *ProcedureDescription) pendingSource(version uint64) bool {
	return definition != nil && definition.pendingDecision != "" &&
		(definition.publicationVersion.Load() == 0 || definition.publicationVersion.Load() > version)
}

// The shared declaration owner has excluded another same-transaction producer.
// Schema publication checks retain the same concrete committed roots, not names.
func (changes *publicCatalogChanges) validateSourcesLocked() error {
	for name, baseline := range changes.sourceBaselines {
		current := changes.db.procedures.Get(name)
		expected := changes.sourceHeads[name]
		if expected == nil {
			expected = changes.sourceReservations[name]
		}
		if current != expected {
			return fmt.Errorf("source declaration reservation changed: %s", name)
		}
		if current != nil && current.previousCommitted.Load() != baseline {
			return fmt.Errorf("source declaration predecessor changed: %s", name)
		}
	}
	return nil
}

func (tx *TxContext) publicSourceDeclarations() []catalogSourceDeclaration {
	changes := tx.publicCatalogChanges()
	if changes == nil {
		return nil
	}
	changes.mu.Lock()
	defer changes.mu.Unlock()
	result := make([]catalogSourceDeclaration, 0, len(changes.sourceHeads))
	for name, definition := range changes.sourceHeads {
		var payload *ProcedureDescription
		if !definition.removed {
			payload = definition
		}
		result = append(result, catalogSourceDeclaration{Name: name, Definition: payload})
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Name < result[j].Name })
	return result
}

// Catalog version publication is the single visibility boundary for all names.
// No compiler or program graph is evaluated/sized beneath this schema owner.
func (changes *publicCatalogChanges) publishSourcesLocked(version uint64) {
	for name, definition := range changes.sourceHeads {
		if !definition.removed {
			definition.retainSourceMemory(changes.db) // the public name now owns it
		}
		definition.publicationVersion.Store(version)
		if baseline := changes.sourceBaselines[name]; baseline != nil {
			baseline.releaseSourceMemory(changes.db) // private baseline still retains it
		}
	}
}

func (changes *publicCatalogChanges) finishSourcePublicationLocked() {
	for name, definition := range changes.sourceHeads {
		if definition.removed {
			changes.db.procedures.Remove(name)
		}
	}
}

// Restore one source amendment before releasing its private payload. The first
// name reservation remains until Close even at SP0, just like endpoint gates.
func (changes *publicCatalogChanges) restoreSourceLocked(amendment *catalogSourceAmendment) {
	if amendment.before != nil {
		changes.sourceHeads[amendment.name] = amendment.before
		changes.db.procedures.Set(amendment.name, amendment.before)
	} else {
		delete(changes.sourceHeads, amendment.name)
		changes.db.procedures.Set(amendment.name, changes.sourceReservations[amendment.name])
	}
	amendment.current.releaseSourceMemory(changes.db)
	changes.sourceHistoryBytes -= uint(unsafe.Sizeof(*amendment))
}

func (changes *publicCatalogChanges) closeSourcesLocked() {
	if len(changes.sourceBaselines) == 0 {
		return
	}
	access := changes.db.GetWrite(nil)
	defer access.Release()
	changes.db.schemalock.Lock()
	defer changes.db.schemalock.Unlock()
	committed := changes.owner.State == TxCommitted
	for name, baseline := range changes.sourceBaselines {
		head := changes.db.procedures.Get(name)
		if head != nil && head.pendingDecision == changes.owner.pendingCatalogKey() && (!committed || head.sourceReservation) {
			if baseline == nil {
				changes.db.procedures.Remove(name)
			} else {
				changes.db.procedures.Set(name, baseline)
			}
		}
		if committed && head != nil && !head.sourceReservation && head.pendingDecision == changes.owner.pendingCatalogKey() && head.publicationVersion.Load() != 0 {
			head.previousCommitted.Store(nil)
		}
		if baseline != nil {
			baseline.releaseSourceMemory(changes.db)
		}
		changes.sourceReservations[name].releaseSourceMemory(changes.db)
	}
	if history := changes.owner.catalogAmendments.Load(); history != nil {
		for _, amendment := range *history {
			if amendment.source != nil {
				amendment.source.current.releaseSourceMemory(changes.db)
			}
		}
	}
	changes.sourceHeads = nil
	changes.sourceReservations = nil
	changes.sourceBaselines = nil
}

func sourceTransaction(transactions []*TxContext) *TxContext {
	if len(transactions) == 0 {
		return nil
	}
	if len(transactions) != 1 {
		panic("source declaration expects one native transaction")
	}
	return transactions[0]
}

func sourceSCMTransaction(arguments []scm.Scmer, index int) *TxContext {
	if len(arguments) <= index {
		return nil
	}
	if len(arguments) != index+1 {
		panic("too many source declaration arguments")
	}
	return scmerToTxContext(arguments[index])
}

// Recovery owns a private decoded schema; source callables are regenerated only
// at the ordinary outside-lock language compiler boundary on later invocation.
func (db *database) recoverSourceDeclarations(declarations []catalogSourceDeclaration) {
	for _, source := range declarations {
		if previous := db.procedures.Get(source.Name); previous != nil {
			previous.releaseSourceMemory(db)
		}
		if source.Definition == nil {
			db.procedures.Remove(source.Name)
		} else {
			source.Definition.retainSourceMemory(db)
			db.procedures.Set(source.Name, source.Definition)
		}
	}
}

// Native declaration replacement is distinct from upsert. SQL frontends choose
// the mode, while the actual name-presence proof remains atomic with admission.
type sourceProcedureOptions struct {
	transaction *TxContext
	mustExist   bool
	expected    *sourceDefinitionReceipt
}

func sourceCreationOptions(options []sourceProcedureOptions) sourceProcedureOptions {
	if len(options) == 0 {
		return sourceProcedureOptions{}
	}
	if len(options) != 1 {
		panic("source declaration expects one option set")
	}
	return options[0]
}

func sourceSCMCreationOptions(arguments []scm.Scmer) sourceProcedureOptions {
	if len(arguments) > 9 {
		panic("too many source declaration arguments")
	}
	var result sourceProcedureOptions
	if len(arguments) > 6 {
		result.transaction = scmerToTxContext(arguments[6])
	}
	if len(arguments) > 7 {
		result.mustExist = scm.ToBool(arguments[7])
	}
	if len(arguments) > 8 {
		var ok bool
		result.expected, ok = arguments[8].Any().(*sourceDefinitionReceipt)
		if !ok || result.expected == nil {
			panic("source declaration requires its native predecessor receipt")
		}
	}
	return result
}
