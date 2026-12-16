/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"sync/atomic"
	"testing"

	"github.com/launix-de/memcp/scm"
)

func TestFilterSamplePreparedConditionRetainsOnlyCanonicalHeads(t *testing.T) {
	Init(scm.Globalenv)
	quote := scm.Globalenv.Vars[scm.Symbol("quote")]
	greater := scm.Globalenv.Vars[scm.Symbol(">=")]
	vars := scm.Vars{scm.Symbol("ge"): greater, scm.Symbol("q"): quote, scm.Symbol("unused"): scm.NewAny(t)}
	env := &scm.Env{Vars: vars, Outer: &scm.Globalenv}
	params := scm.NewSlice([]scm.Scmer{scm.NewSymbol("value")})
	body := scm.NewSlice([]scm.Scmer{scm.NewSymbol("ge"), scm.NewSymbol("value"), scm.NewSlice([]scm.Scmer{scm.NewSymbol("q"), scm.NewInt(2)})})
	original := scm.NewProcStruct(scm.Proc{Params: params, Body: body, NumVars: 1, En: env})
	prepared, ok := prepareFilterSampleCondition(original, 1)
	if !ok || !prepared.IsProc() || prepared == original {
		t.Fatal("actual canonical lexical heads did not mint a fresh sampling procedure")
	}
	p := prepared.Proc().Snapshot()
	if p.Params != params || p.Body != body || p.NumVars != 1 || p.NumberedOnly || p.Compiled != nil || p.JITCode != 0 ||
		p.En == env || p.En == &scm.Globalenv || p.En.Outer != nil || len(p.En.Vars) != 2 || p.En.Vars["ge"] != greater || p.En.Vars["q"] != quote {
		t.Fatal("prepared condition changed code/frame or retained ambient/compiled ownership")
	}
	if _, found := p.En.Lookup("unused"); found {
		t.Fatal("prepared condition retained an unused ambient object")
	}
	program := scm.PrepareSerialProc(prepared)
	if !program.Call([]scm.Scmer{scm.NewInt(2)}).Bool() || program.Call([]scm.Scmer{scm.NewInt(1)}).Bool() {
		t.Fatal("prepared alias/quote changed complete scalar results")
	}
	numberedBody := scm.NewSlice([]scm.Scmer{scm.NewSymbol("ge"), scm.NewNthLocalVar(scm.NthLocalVar(0)), scm.NewSlice([]scm.Scmer{quote, scm.NewInt(2)})})
	numbered := scm.NewProcStruct(scm.Proc{Params: params, Body: numberedBody, NumVars: 1, NumberedOnly: true, En: env})
	closedNumbered, ok := prepareFilterSampleCondition(numbered, 1)
	if !ok || closedNumbered.Proc().Body != numberedBody || !closedNumbered.Proc().NumberedOnly || closedNumbered.Proc().NumVars != 1 {
		t.Fatal("prepared numbered callback changed its exact frame")
	}
	numberedProgram := scm.PrepareSerialProc(closedNumbered)
	if !numberedProgram.Call([]scm.Scmer{scm.NewInt(2)}).Bool() || numberedProgram.Call([]scm.Scmer{scm.NewInt(1)}).Bool() {
		t.Fatal("prepared numbered callback lost its original argument values")
	}
}

func TestFilterSamplePreparedConditionRefusesOpaqueQuotesAndFrames(t *testing.T) {
	Init(scm.Globalenv)
	quote := scm.Globalenv.Vars[scm.Symbol("quote")]
	var invoked atomic.Int64
	opaque := scm.NewFunc(func(...scm.Scmer) scm.Scmer { invoked.Add(1); return scm.NewInt(2) })
	located := scm.Apply(scm.Globalenv.Vars[scm.Symbol("source")], scm.NewString(t.Name()), scm.NewInt(1), scm.NewInt(1), scm.NewInt(2))
	if !located.IsSourceInfo() {
		t.Fatal("actual source constructor did not make a located payload")
	}
	makeProc := func(body scm.Scmer, env *scm.Env) scm.Scmer {
		return scm.NewProcStruct(scm.Proc{Params: scm.NewSlice([]scm.Scmer{scm.NewSymbol("value")}), Body: body, NumVars: 1, En: env})
	}
	for _, value := range []scm.Scmer{scm.NewSlice([]scm.Scmer{scm.NewInt(2)}), scm.NewAny(&filterSamplingOpaqueStringer{calls: &invoked}), opaque, located, scm.NewSymbol("ambient")} {
		body := scm.NewSlice([]scm.Scmer{scm.NewSymbol(">="), scm.NewSymbol("value"), scm.NewSlice([]scm.Scmer{quote, value})})
		if _, ok := prepareFilterSampleCondition(makeProc(body, &scm.Globalenv), 1); ok {
			t.Fatal("quoted list/opaque/callable/source/symbol entered the scalar profile")
		}
	}
	for _, body := range []scm.Scmer{
		scm.NewSlice([]scm.Scmer{scm.NewSymbol(">="), scm.NewSymbol("value"), scm.NewSlice([]scm.Scmer{quote})}),
		scm.NewSlice([]scm.Scmer{scm.NewSymbol(">="), scm.NewSymbol("value"), scm.NewSlice([]scm.Scmer{quote, scm.NewInt(2), scm.NewInt(3)})}),
		scm.NewSlice([]scm.Scmer{scm.NewSymbol(">="), scm.NewSymbol("value"), scm.NewSymbol("ambient")}),
		scm.NewSlice([]scm.Scmer{scm.NewSymbol("outer"), scm.NewInt(1), scm.NewSymbol("ambient")}),
		scm.NewNthLocalVar(scm.NthLocalVar(1)),
	} {
		if _, ok := prepareFilterSampleCondition(makeProc(body, &scm.Env{Vars: scm.Vars{"ambient": scm.NewInt(2)}, Outer: &scm.Globalenv}), 1); ok {
			t.Fatal("malformed quote/free/outer/captured-slot reference entered the profile")
		}
	}
	shadow := &scm.Env{Vars: scm.Vars{"quote": opaque}, Outer: &scm.Globalenv}
	body := scm.NewSlice([]scm.Scmer{scm.NewSymbol(">="), scm.NewSymbol("value"), scm.NewSlice([]scm.Scmer{scm.NewSymbol("quote"), scm.NewInt(2)})})
	if _, ok := prepareFilterSampleCondition(makeProc(body, shadow), 1); ok {
		t.Fatal("same-spelled shadowed quote gained special-form admission")
	}
	parameter := scm.NewProcStruct(scm.Proc{Params: scm.NewSlice([]scm.Scmer{scm.NewSymbol(">=")}), Body: scm.NewSlice([]scm.Scmer{scm.NewSymbol(">="), scm.NewInt(2), scm.NewInt(1)}), NumVars: 1, En: &scm.Globalenv})
	if _, ok := prepareFilterSampleCondition(parameter, 1); ok {
		t.Fatal("a formal parameter gained ambient native call authority")
	}
	inconsistent := makeProc(scm.NewSymbol("value"), &scm.Globalenv)
	inconsistent.Proc().NumberedOnly = true
	if _, ok := prepareFilterSampleCondition(inconsistent, 1); ok {
		t.Fatal("numbered-only metadata admitted an unbound named argument")
	}
	compiled := makeProc(scm.NewBool(true), &scm.Globalenv)
	compiled.Proc().Compiled = &scm.JITEntryPoint{Native: func(...scm.Scmer) scm.Scmer { invoked.Add(1); return scm.NewBool(false) }}
	if _, ok := prepareFilterSampleCondition(compiled, 1); ok {
		t.Fatal("authoritative compiled code was rebuilt from diagnostic source")
	}
	if invoked.Load() != 0 {
		t.Fatal("condition admission invoked or coerced an opaque input")
	}
}

func TestFilterSamplePreparedConditionSurvivesLexicalRebindAcrossActualRead(t *testing.T) {
	target := filterSamplingFixture(t, "filter_sample_closed_heads", 2)
	var invoked atomic.Int64
	opaque := scm.NewFunc(func(...scm.Scmer) scm.Scmer { invoked.Add(1); return scm.NewBool(false) })
	vars := scm.Vars{">=": scm.Globalenv.Vars[">="]}
	env := &scm.Env{Vars: vars, Outer: &scm.Globalenv}
	original := scm.NewProcStruct(scm.Proc{Params: scm.NewSlice([]scm.Scmer{scm.NewSymbol("value")}),
		Body: scm.NewSlice([]scm.Scmer{scm.NewSymbol(">="), scm.NewSymbol("value"), scm.NewSlice([]scm.Scmer{scm.Globalenv.Vars["quote"], scm.NewInt(2)})}), NumVars: 1, En: env})
	schema := newScanAccessSchema(scanAccessConsumerScan, nil, -1)
	sample := newFilterSampleInput([]string{"id"}, original, schema, nil)
	if sample == nil || !sample.retainLocalSource(target, nil) {
		t.Fatal("actual original lexical native callback was not prepared")
	}
	defer sample.releaseLocalSource()
	// Change the caller after preparation, BEFORE shard binding. Both the
	// input proof and execution must consume the same private prepared Proc.
	vars[">="] = opaque
	if _, ok := prepareFilterSampleCondition(original, 1); ok || invoked.Load() != 0 {
		t.Fatal("a fresh admission accepted or invoked the rebound opaque head")
	}
	_, input, finish := target.readDataContext(nil, scanAccess{})
	defer finish.release()
	sample.input = input
	shard := input.topology.shards[0]
	before := shard.cacheReaders.Load()
	read := shard.getRead(nil, shardReadOptions{sampling: sample})
	defer func() { read.Release() }()
	if read.shard == nil {
		t.Fatal("shard binding reselected mutable source call heads")
	}
	estimate := shard.EstimateFilteredRows([]string{"id"}, sample.condition, 512, nil, schema, nil, input, sample)
	if estimate.rows != 1 || estimate.examined != 2 || invoked.Load() != 0 {
		t.Fatal("actual sampling changed count or invoked a rebound source callback")
	}
	read.Release()
	read = ReadAccess{}
	if shard.cacheReaders.Load() != before || !shard.mu.TryLock() {
		t.Fatal("prepared sampling retained its cache reader/row lock")
	}
	shard.mu.Unlock()
	filterSamplingRows(t, target, 2)
	if scm.Apply(original, scm.NewInt(2)).Bool() || invoked.Load() != 1 {
		t.Fatal("negative control did not exercise the original rebound callable")
	}
}
