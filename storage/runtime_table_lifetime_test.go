/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import "fmt"
import "testing"
import "github.com/launix-de/memcp/scm"

func TestRuntimeOnlyTableFlagDoesNotReplaceItsNativeLifetimeOwner(t *testing.T) {
	control, _ := createDurabilityTestTable(t, "truntimeonlyowner", 0)
	create := scm.Globalenv.Vars[scm.Symbol("createtable")]
	for _, engine := range []string{"safe", "logged", "sloppy", "memory"} {
		for _, prefix := range []string{"", "."} {
			t.Run(engine+prefix, func(t *testing.T) {
				name := prefix + "unowned_" + engine
				var failure any
				func() {
					defer func() { failure = recover() }()
					scm.Apply(create, scm.NewString(control.schema.Name), scm.NewString(name), scm.NewSlice(nil),
						scm.NewSlice([]scm.Scmer{scm.NewString("engine"), scm.NewString(engine), scm.NewString("runtime_only"), scm.NewBool(true)}),
						scm.NewBool(false), scm.NewNil())
				}()
				if fmt.Sprint(failure) != "runtime-only tables require an internal cache or scoped memory owner" || control.schema.GetTable(name) != nil {
					t.Fatalf("unowned runtime flag reached table publication: failure=%v table=%v", failure, control.schema.GetTable(name))
				}
			})
		}
	}
	if !scm.Apply(create, scm.NewString(control.schema.Name), scm.NewString(".owned_cache"), scm.NewSlice(nil),
		scm.NewSlice([]scm.Scmer{scm.NewString("engine"), scm.NewString("cache"), scm.NewString("runtime_only"), scm.NewBool(true)}),
		scm.NewBool(false), scm.NewNil()).Bool() {
		t.Fatal("existing canonical cache lifetime was rejected")
	}
	if cache := control.schema.GetTable(".owned_cache"); cache == nil || !cache.RuntimeOnly || cache.PersistencyMode != Cache {
		t.Fatal("canonical cache lost its actual native lifetime")
	}
	if control.CountExact() != 0 {
		t.Fatal("invalid runtime-only construction changed the control rows")
	}
}
