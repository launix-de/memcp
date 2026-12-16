/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import "sync/atomic"
import "slices"
import "strings"
import "github.com/launix-de/memcp/scm"

// This declaration effect is proven before native input selection and rechecked
// under the original ready schema writer. It changes no physical slot, value,
// comparison, default, computation or constraint dependency. Only a raw nil-T
// caller may select it; explicit original transactions retain strong admission.
func rawCompatibleColumnHeader(t *table, name, operation string, value scm.Scmer) bool {
	if !nativeScalarAppendTarget(t) || !t.committedAt(t.schema.catalogView().version) {
		return false
	}
	for _, c := range t.columnDeclarations() {
		if c.Name != name {
			continue
		}
		if c.IsTemp || isRuntimeComputedColumn(c) || c.ComputorDefinition != nil || atomic.LoadInt64(&c.cacheUsers) != 0 {
			return false
		}
		if operation == "comment" {
			return true
		}
		if operation != "declaration" || !value.IsSlice() || len(value.Slice()) != 2 {
			return false
		}
		after, before := decodeStoredColumnType(value.Slice()[0]), decodeStoredColumnType(value.Slice()[1])
		if after.indexedWidthWidening(before) {
			// A key-normalization scan needs the existing strong input owner,
			// never header-only admission alongside already retained raw writers.
			for _, key := range foreignMetadataValue(t.catalogVisibleMetadata().nativeConstraints(), "Unique").Slice() {
				for _, col := range foreignMetadataValue(key, "Cols").Slice() {
					if col.String() == name {
						return false
					}
				}
			}
		}
		// Compatibility excludes narrowing and comparison changes. NULL tightening
		// still validates existing rows and therefore needs the strong input.
		return after.compatibleWith(before) && (!before.Nullable || after.Nullable)
	}
	return false
}

// This is the existing collision operator's mutation language, shared by
// admission and ordinary/reservation-backed callback constructors.
func collisionMutates(columns []string) bool {
	return scanMutates(columns) || slices.ContainsFunc(columns, func(name string) bool { return strings.HasPrefix(name, "$set:") })
}

// Bind once at raw nil INSERT setup. The existing table owner serializes this
// borrowed immutable value with compatible lease publication/close; no row loop,
// global header rewrite, resource-key inference or row authority is involved.
func (t *table) rawInsertColumnNames() *tableColumnNamesSnapshot {
	t.requireCatalogDataVisibility(nil)
	// Only this exact ordinary local published profile can own a compatible
	// declaration. Runtime/scoped/private/distributed inputs keep their old
	// current-header and lifetime policy, including independent cache work.
	if !nativeScalarAppendTarget(t) || !t.committedAt(t.schema.catalogView().version) {
		return t.columnNamesSnapshot.Load()
	}
	owner := &t.writeAdmission
	owner.mu.Lock()
	defer owner.mu.Unlock()
	if lease := owner.compatibleInput; lease != nil {
		if lease.owner != owner || lease.target != t || lease.transaction == nil || owner.declaration != lease.transaction ||
			!lease.headerOnly || lease.declaration || lease.headerInput == nil {
			panic("raw INSERT requires the actual compatible declaration input")
		}
		return lease.headerInput
	}
	if t.schema != nil && t.schema.schemaRecoveryRequired.Load() {
		panic("schema checkpoint requires recovery of the uncertain original transaction")
	}
	return t.columnNamesSnapshot.Load()
}
