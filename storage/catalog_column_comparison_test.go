/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import "encoding/base64"
import "encoding/json"
import "strings"
import "testing"
import "github.com/launix-de/memcp/scm"

func TestColumnComparisonRequiredJournalDomain(t *testing.T) {
	const id = "11111111-1111-4111-8111-111111111111"
	before := storedColumnType{Type: "VARCHAR", Dimensions: []int{8}, Nullable: true, Collation: "utf8mb4_bin"}
	after := before
	after.Collation = "utf8mb4_general_ci"
	d := catalogColumnDeclaration{"items", id, "value", before, after}
	record := catalogDecisionRecord{Format: 33, Kind: "prepare", Database: "comparison_state", Incarnation: id,
		Transaction: id + "/1", Decision: id, Installation: id, Boot: id, Version: 1, Distributed: true,
		NativeDeclarations: []catalogNativeDeclaration{{Operation: "column_comparison", Declaration: &d}}}
	encoded := encodeCatalogDecision(&record)
	decoded, err := decodeCatalogDecision(encoded)
	if err != nil || decoded == nil || !strings.HasPrefix(encoded, catalogColumnComparisonJournalPrefix) ||
		!decoded.NativeDeclarations[0].Declaration.After.equal(after) {
		t.Fatalf("required comparison declaration roundtrip: %v", err)
	}
	wrongPrefix := strings.Replace(encoded, catalogColumnComparisonJournalPrefix, catalogValidatedDeclarationJournalPrefix, 1)
	if _, err := decodeCatalogDecision(wrongPrefix); err == nil {
		t.Fatal("comparison authority accepted under V26 required submagic")
	}
	raw, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	unknown := append([]byte(`{"unknown_comparison_authority":true,`), raw[1:]...)
	if _, err := decodeCatalogDecision(catalogColumnComparisonJournalPrefix + base64.RawURLEncoding.EncodeToString(unknown)); err == nil {
		t.Fatal("required V33 reader ignored unknown authority")
	}
	for _, version := range []int{14, 15, 23, 24, 25, 26, 28, 29, 30, 31, 32} {
		legacy := record
		legacy.Format = version
		if _, err := decodeCatalogDecision(encodeCatalogDecision(&legacy)); err == nil {
			t.Errorf("V%d accepted new comparison authority", version)
		}
	}
	// A genuine earlier profile remains accepted: same comparison, wider
	// VARCHAR. Negative authority checks cannot merely disable old domains.
	ordinary := d
	ordinary.After = ordinary.Before
	ordinary.After.Dimensions = []int{16}
	oldRecord := record
	oldRecord.Format = 26
	oldRecord.NativeDeclarations = []catalogNativeDeclaration{{Operation: "column_declaration", Declaration: &ordinary}}
	if _, err := decodeCatalogDecision(encodeCatalogDecision(&oldRecord)); err != nil {
		t.Fatalf("historical V26 value-preserving declaration changed: %v", err)
	}
	if err := validateStoredDeclarationShape(&d); err == nil {
		t.Fatal("historical V26 shape acquired comparison authority")
	}
	for _, mutate := range []func(*catalogColumnDeclaration){
		func(d *catalogColumnDeclaration) { d.After.Type = "NVARCHAR" },
		func(d *catalogColumnDeclaration) { d.After.Dimensions = []int{16} },
		func(d *catalogColumnDeclaration) { d.After.Nullable = false },
		func(d *catalogColumnDeclaration) { d.After.Collation = d.Before.Collation },
		func(d *catalogColumnDeclaration) { d.Identity = "invalid" },
	} {
		trial := d
		mutate(&trial)
		if err := validateColumnComparisonShape(&trial); err == nil {
			t.Fatalf("comparison action accepted a different native value/identity contract: %+v", trial)
		}
	}
	for _, defaultFirst := range []bool{false, true} {
		trial := record
		defaultAction := catalogNativeDeclaration{Operation: "column_default", Default: &catalogColumnDefaultDeclaration{
			Table: "items", Identity: id, Column: "other", Value: scm.NewString("default")}}
		trial.NativeDeclarations = []catalogNativeDeclaration{record.NativeDeclarations[0], defaultAction}
		if defaultFirst {
			trial.NativeDeclarations[0], trial.NativeDeclarations[1] = trial.NativeDeclarations[1], trial.NativeDeclarations[0]
		}
		if _, err := decodeCatalogDecision(encodeCatalogDecision(&trial)); err == nil {
			t.Fatal("comparison decision accepted unowned ordered default mixing")
		}
	}
}

func TestColumnComparisonUsesCapturedOrderForIndexReuse(t *testing.T) {
	old := &column{Name: "value", Collation: "utf8mb4_bin"}
	target := &column{Name: "value", Collation: "utf8mb4_general_ci"}
	tbl := &table{Name: "items", Columns: []*column{old}}
	capture := func(c *column) nativeTableInput {
		return nativeTableInput{table: tbl, names: &tableColumnNamesSnapshot{
			declarations: []*column{c}, exact: map[string]tableColumnName{"value": {name: "value", ordinal: 0}}}}
	}
	oldInput, targetInput := capture(old), capture(target)
	index := &StorageIndex{Cols: []string{"value"}, ColOrderMeta: []string{"utf8mb4_bin:asc"}}
	boundary := analyzedBoundary{col: "value", lower: scm.NewString("a")}
	if !indexOrderMatchesBoundary(oldInput, index, 0, boundary) || indexOrderMatchesBoundary(targetInput, index, 0, boundary) {
		t.Fatal("private comparison reused a committed predecessor's index order")
	}
	// Publishing a new header must not reinterpret an already admitted old
	// reader. Conversely the target input must not depend on public mutation.
	tbl.Columns = []*column{target}
	if !indexOrderMatchesBoundary(oldInput, index, 0, boundary) || columnInputCollation(targetInput, "value") != target.Collation {
		t.Fatal("captured native comparison input followed the mutable public header")
	}
}

func TestColumnComparisonReplacementKeepsPhysicalInputs(t *testing.T) {
	previous := &column{Name: "physical_value", visibleName: "value", Typ: "VARCHAR", Typdimensions: []int{8},
		AllowNull: true, Collation: "utf8mb4_bin", Default: scm.NewString("AbC"), DefaultName: "DF_value",
		InitialValue: scm.NewString("old"), InitialValues: map[string]columnInitialExtent{}, Comment: "retained"}
	previous.PlannerStats.Store(&columnPlannerStatistics{Source: "old-comparison", MinEstimate: scm.NewString("A"), MaxEstimate: scm.NewString("z")})
	declared := storedColumnTypeOf(previous)
	declared.Collation = "utf8mb4_general_ci"
	target := declared.replaceComparison(previous)
	if target == previous || target.Name != previous.Name || target.visibleName != previous.visibleName ||
		target.Typ != previous.Typ || !sameStoredScalar(target.Default, previous.Default) ||
		target.DefaultName != previous.DefaultName || !sameStoredScalar(target.InitialValue, previous.InitialValue) ||
		target.Comment != previous.Comment || target.Collation != declared.Collation || previous.Collation != "utf8mb4_bin" {
		t.Fatal("comparison replacement changed physical/input authority or its predecessor")
	}
	if target.PlannerStats.Load() != nil || target.DistinctEstimate != 0 {
		t.Fatal("target comparison retained predecessor-dependent advisory facts")
	}
}

func TestLiveComparisonWideningKeepsHistoricalActionStrict(t *testing.T) {
	before := storedColumnType{Type: "VARCHAR", Dimensions: []int{12}, Nullable: true, Collation: "utf8mb4_bin"}
	after := before
	after.Collation = "utf8mb4_general_ci"
	after.Dimensions = []int{16}
	d := catalogColumnDeclaration{"items", "11111111-1111-4111-8111-111111111111", "label", before, after}
	if err := validateLiveColumnComparison(d); err != nil {
		t.Fatal(err)
	}
	if validateColumnComparisonShape(&d) == nil {
		t.Fatal("historical comparison actions must retain their original width")
	}
	for _, invalid := range []storedColumnType{
		{"VARCHAR", []int{11}, true, after.Collation},
		{"VARCHAR", []int{16}, false, after.Collation},
		{"NVARCHAR", []int{16}, true, after.Collation},
		{"VARCHAR", []int{16}, true, before.Collation},
	} {
		d.After = invalid
		if validateLiveColumnComparison(d) == nil {
			t.Fatalf("admitted incompatible comparison %#v", invalid)
		}
	}
}
