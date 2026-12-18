/*
	Copyright (C) 2026 Carl-Philip Hänsch

SPDX-License-Identifier: GPL-3.0-or-later
*/
package storage

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/launix-de/memcp/scm"
)

func TestColumnDeclarationValueFramePreservesHistoricalAndNativeCalendarDefaults(t *testing.T) {
	// Literal predecessor JSON, independent of the current writer.
	var legacy column
	if err := json.Unmarshal([]byte(`{"Name":"legacy","Default":"2026-11-27","initial_value":17}`), &legacy); err != nil {
		t.Fatal(err)
	}
	if !legacy.Default.IsString() || legacy.Default.String() != "2026-11-27" || !scm.Equal(legacy.InitialValue, scm.NewInt(17)) {
		t.Fatal("legacy declaration values changed representation")
	}
	var current column
	payload := `{"Name":"calendar","scmer_value_version":1,"Default":{"scmer_date_v1":[1700000000,100000001,17]},"initial_value":{"scmer_date_v1":[-1,999999999,2047]}}`
	if err := json.Unmarshal([]byte(payload), &current); err != nil {
		t.Fatal(err)
	}
	for i, pair := range []struct {
		value   scm.Scmer
		encoded string
	}{
		{current.Default, `{"scmer_date_v1":[1700000000,100000001,17]}`},
		{current.InitialValue, `{"scmer_date_v1":[-1,999999999,2047]}`},
	} {
		encoded, err := scm.MarshalPersistentJSON(pair.value)
		if err != nil || string(encoded) != pair.encoded {
			t.Fatalf("field %d lost exact native calendar identity: %s (%v)", i, encoded, err)
		}
	}
	for _, payload := range []string{
		`{"Name":"future","scmer_value_version":2,"Default":7}`,
		`{"Name":"negative","scmer_value_version":-1,"Default":7}`,
		`{"Name":"broken","scmer_value_version":1,"Default":{"scmer_date_v1":[1700000000,1000000000,17]}}`,
	} {
		var rejected column
		if err := json.Unmarshal([]byte(payload), &rejected); err == nil {
			t.Fatal("invalid required value frame was accepted:", payload)
		}
	}
	// The same JSON object is ordinary legacy data without the required frame;
	// it must not be reinterpreted as a native scalar by a later reader.
	var unframed column
	if err := json.Unmarshal([]byte(strings.Replace(payload, `"scmer_value_version":1,`, "", 1)), &unframed); err != nil {
		t.Fatal(err)
	}
	if !unframed.Default.IsSlice() || unframed.Default.GetTag() == current.Default.GetTag() ||
		!unframed.InitialValue.IsSlice() || unframed.InitialValue.GetTag() == current.InitialValue.GetTag() {
		t.Fatal("historical object data was reinterpreted as a native calendar scalar")
	}
}
