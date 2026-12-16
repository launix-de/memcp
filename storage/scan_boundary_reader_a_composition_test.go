/* Copyright (C) 2026 MemCP Contributors
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/launix-de/memcp/scm"
)

// Rich native diagnostic source is also a reconstruction format. Preserve its
// mapper/readset/mandatory fields and the independent strict comparison role.
func TestReaderAComposedRichNativeTextRetainsCompleteBoundaryAndDomain(t *testing.T) {
	Init(scm.Globalenv)
	for _, source := range []string{
		`["range","key",-1,0,false,true,"",false,1,["key"],true]`,
		`["range","key",-1,0,false,true,"",false,1,["key"],true,"","strict-comparison-v1"]`,
	} {
		value := readerADecodeFixture(t, source)
		text := scanBoundaryString(value.Custom(TagScanBoundary))
		restored := scm.Eval(scm.Read(t.Name(), text, true), &scm.Globalenv)
		encoded, err := json.Marshal(scanBoundaryJSONEncode(restored.Custom(TagScanBoundary)))
		if err != nil {
			t.Fatal(err)
		}
		if string(encoded) != source {
			t.Fatalf("rich native reconstruction changed complete boundary: %s -> %s -> %s", source, text, encoded)
		}
	}
	for _, fixture := range []struct {
		source string
		want   []int
	}{
		{`["range","key",-1,0,false,true,"",false,-1,[],true]`, []int{0, 1, 2}},
		{`["range","key",-1,0,false,true,"",false,-1,[],true,"","strict-comparison-v1"]`, []int{1, 2}},
	} {
		value := readerADecodeFixture(t, fixture.source)
		restored := scm.Eval(scm.Read(t.Name(), scanBoundaryString(value.Custom(TagScanBoundary)), true), &scm.Globalenv)
		if got := readerADomain(t, readerAAccess(t, restored, scm.NewInt(0))); !reflect.DeepEqual(got, fixture.want) {
			t.Fatalf("native reconstruction changed complete candidate IDs: %v, want %v", got, fixture.want)
		}
	}
}
