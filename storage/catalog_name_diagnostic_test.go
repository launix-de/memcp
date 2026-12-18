/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestCatalogNameDiagnosticShapeIsBoundedAndDoesNotExportValues(t *testing.T) {
	binding := []byte(`{"version":3,"storage":"private-storage","visible":"private-visible"}`)
	quoted, err := json.Marshal(string(binding))
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		raw            []byte
		kind           string
		direct, quoted bool
	}{
		{nil, "empty", false, false},
		{[]byte("{"), "not_json", false, false},
		{[]byte("plain-old-table-name"), "not_json", false, false},
		{[]byte(`"plain-old-table-name"`), "scalar_json", false, false},
		{binding, "binding", true, false},
		{quoted, "quoted_binding", false, true},
		{bytes.Repeat([]byte{'x'}, catalogNameDiagnosticBytes+1), "oversize", false, false},
	}
	for _, test := range tests {
		got := diagnosticCatalogNameShape(test.raw)
		if got.Kind != test.kind || got.DirectValid != test.direct || got.QuotedValid != test.quoted {
			t.Fatalf("diagnostic shape=%s/%t/%t want %s/%t/%t", got.Kind, got.DirectValid, got.QuotedValid, test.kind, test.direct, test.quoted)
		}
		wire, err := json.Marshal(got)
		if err != nil || bytes.Contains(wire, []byte("private-storage")) || bytes.Contains(wire, []byte("private-visible")) || bytes.Contains(wire, []byte("plain-old-table-name")) {
			t.Fatal("diagnostic leaked a data value or failed its bounded encoding")
		}
	}
}
