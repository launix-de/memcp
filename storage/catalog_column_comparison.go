/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import "fmt"
import "slices"
import "strings"
import "github.com/launix-de/memcp/scm"

// Comparison declarations use the existing inert column payload and ordered
// interpreter, but a distinct operation and required V33 recovery domain.
// They never acquire V26's meaning by loosening its shape/compatibility rules.
func validateColumnComparisonShape(d *catalogColumnDeclaration) error {
	if d == nil {
		return fmt.Errorf("missing native column comparison declaration")
	}
	shape := *d
	shape.After.Collation = shape.Before.Collation
	if err := validateStoredDeclarationShape(&shape); err != nil {
		return err
	}
	if d.Before.Type != d.After.Type || d.Before.Nullable != d.After.Nullable ||
		!slices.Equal(d.Before.Dimensions, d.After.Dimensions) || d.After.Collation == "" ||
		d.Before.Collation == d.After.Collation {
		return fmt.Errorf("column comparison requires an unchanged native value declaration and a new comparison policy")
	}
	// Validate the target string through the same portable shape domain too.
	shape.Before.Collation = d.After.Collation
	shape.After.Collation = d.After.Collation
	return validateStoredDeclarationShape(&shape)
}

// A live schema mutation publishes one complete header under the writer.
// Prove a variable text widening and the comparison change separately, then
// validate values against the final header. Legacy V33 actions remain strict.
func validateLiveColumnComparison(d catalogColumnDeclaration) error {
	if !slices.Equal(d.Before.Dimensions, d.After.Dimensions) {
		width := d.After
		width.Collation = d.Before.Collation
		switch strings.ToUpper(width.Type) {
		case "VARCHAR", "NVARCHAR":
			if !width.indexedWidthWidening(d.Before) {
				return fmt.Errorf("column comparison requires value-preserving width widening")
			}
			d.Before = width
		}
	}
	return validateColumnComparisonShape(&d)
}

func (d storedColumnType) replaceComparison(previous *column) *column {
	replacement := cloneStoredColumnDeclaration(previous)
	replacement.Typdimensions = slices.Clone(d.Dimensions)
	replacement.Collation = strings.Clone(d.Collation)
	replacement.sanitizer = nil
	replacement.UpdateSanitizer()
	// These estimates were produced under the predecessor comparison. Unknown
	// is valid; a metadata getter must never rescan to recreate them.
	replacement.PlannerStats.Store(nil)
	replacement.DistinctEstimate = 0
	return replacement
}

func (record *catalogDecisionRecord) hasColumnComparisons() bool {
	for _, action := range record.NativeDeclarations {
		if action.Operation == "column_comparison" {
			return true
		}
	}
	return false
}

func columnDefaultAmendment(a *catalogStoredColumnAmendment) bool {
	return a != nil && a.rename == nil && a.drop == nil && !a.nameMetadataOnly &&
		a.declaration == nil && a.propertyRemoval == nil && a.propertyChange == nil && a.appendDeclaration == nil
}

// Independent DEFAULT frames are not an ordered input recipe. Reject mixing
// in BOTH directions under the same amendment mutex, before accepting effects.
func (tx *TxContext) requireColumnComparisonDefaultProfile(t *table, operation string) {
	if operation != "comparison_declaration" && !columnDefaultOperation(operation) {
		return
	}
	for _, entry := range tx.publicForeignAmendments() {
		a := entry.column
		if a == nil || a.table != t {
			continue
		}
		if operation == "comparison_declaration" && columnDefaultAmendment(a) ||
			columnDefaultOperation(operation) && a.comparisonDeclaration {
			panic(newCatalogDeclarationProfileConflict("comparison-default-order", "column comparison and default changes require ordered input recipe admission"))
		}
	}
}

func requireColumnComparisonInputs(columns []*column, name string) {
	for _, c := range columns {
		if slices.Contains(c.ComputorInputCols, name) || slices.Contains(c.OrcSortCols, name) ||
			slices.Contains(c.OrcFilterCols, name) || slices.Contains(c.OrcMapCols, name) {
			panic(newCatalogDeclarationProfileConflict("column-input-dependency", "column comparison is required by a native computation: "+name))
		}
	}
}

func requireColumnComparisonIndexes(indexes []logicalIndexDeclaration, name string) {
	for _, index := range indexes {
		if slices.Contains(index.Columns, name) || slices.Contains(index.Included, name) {
			panic(newCatalogDeclarationProfileConflict("column-input-dependency", "column comparison is required by a declared index: "+name))
		}
	}
}

func requireColumnComparisonDependencies(t *table, tx *TxContext, name string) {
	requireColumnComparisonInputs(t.columnDeclarationsForTx(tx), name)
	requireColumnComparisonIndexes(t.logicalIndexesForTx(tx), name)
}

func (record *catalogDecisionRecord) validateColumnComparisonProfile() error {
	endpoints := make(map[string]bool)
	for _, action := range record.NativeDeclarations {
		if action.Operation == "column_comparison" {
			if err := validateColumnComparisonShape(action.Declaration); err != nil {
				return err
			}
			endpoints[action.Declaration.Table] = true
		}
	}
	for _, d := range record.ColumnDefaults {
		if endpoints[d.Table] {
			return fmt.Errorf("column comparison cannot share an independent default stream")
		}
	}
	for _, action := range record.NativeDeclarations {
		if action.Default != nil && endpoints[action.Default.Table] {
			return fmt.Errorf("column comparison cannot share default replacement")
		}
	}
	return record.validateValidatedDeclarationProfile()
}

// These boundaries are outside amendment/schema locks and outside row loops.
// Even a metadata-only endpoint must retire old semantic cache publications.
func columnComparisonTables(history []catalogDeclarationAmendment) map[*table]bool {
	var tables map[*table]bool
	for _, entry := range history {
		if a := entry.column; a != nil && a.comparisonDeclaration {
			if tables == nil {
				tables = make(map[*table]bool)
			}
			tables[a.table] = true
		}
	}
	return tables
}

func invalidateColumnComparisonCaches(tables map[*table]bool) {
	for t := range tables {
		invalidateDependentCaches(t, true)
	}
}

// A replacement's declaration has already been re-attested under its lease.
// No language-owned proof or callable is retained in its accepted payload.
func validateColumnComparisonValues(tx *TxContext, t *table, previous, target *column, projection scm.Scmer) {
	if !previous.OnUpdate.IsNil() {
		panic("column comparison requires an unchanged scalar input recipe")
	}
	validateStoredColumnValues(tx, t, previous, target, projection)
}
