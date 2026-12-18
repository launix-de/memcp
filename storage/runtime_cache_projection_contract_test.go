/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import "testing"
import "context"
import "github.com/launix-de/memcp/scm"

func TestKernelNativeCacheProjectionUsesActualReadDemandsOnly(t *testing.T) {
	value := NewCacheMap()
	object, ok := scm.ClusterObjectOf(value)
	if !ok {
		t.Fatal("actual cache constructor did not publish its native object")
	}
	cache, ok := object.(*cacheMap)
	if !ok {
		t.Fatal("wrong native cache object")
	}
	defer cache.Close()
	opaque := scm.NewAny(make(chan int))
	scm.Apply(value, scm.NewString("selected"), scm.NewInt(7))
	scm.Apply(value, scm.NewString("unrelated"), opaque)
	view, err := cache.ClusterView(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	projected, err := cache.ProjectClusterView(view, []scm.ClusterCallDemand{
		{Arity: 1, Key: scm.NewString("selected")}, {Arity: 2, Key: scm.NewString("unrelated")},
	})
	if err != nil || len(projected.Slice()) != 2 || projected.Slice()[0].String() != "selected" || projected.Slice()[1].Int() != 7 {
		t.Fatal("native cache projected an unrelated write payload or lost its actual read", err)
	}
	writes, err := cache.ProjectClusterView(view, []scm.ClusterCallDemand{{Arity: 3}})
	if err != nil || len(writes.Slice()) != 0 {
		t.Fatal("native factory demand borrowed unrelated read values", err)
	}
	full, err := cache.ProjectClusterView(view, []scm.ClusterCallDemand{{Arity: -1}})
	if err != nil || len(full.Slice()) != 4 || scm.Apply(value, scm.NewString("unrelated")) != opaque || scm.Apply(value, scm.NewString("selected")).Int() != 7 {
		t.Fatal("unknown native read lost values or projection changed the owner", err)
	}
}
