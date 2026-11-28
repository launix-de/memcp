/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"fmt"
	"github.com/launix-de/memcp/scm"
	"testing"
)

func TestTransitionSourcePacketSurvivesLaterTemporaryPreparation(t *testing.T) {
	stored := []*column{{Name: "id", Typ: "INT"}, {Name: "value", Typ: "INT", AllowNull: true}}
	source := &table{Columns: stored}
	transition := &nativeTransitionRelation{sourceSize: len(stored), positions: []int{0, 1}}
	writer := &nativeMutationEventWriter{event: nativeMutationDelete, declarations: stored,
		old: &nativeTransitionWriter{relation: transition}}
	// A window/cache preparation appends auxiliary metadata after the actual
	// completion owner has frozen OLD/NEW. Its value is not a stored OLD field.
	source.Columns = append(append([]*column(nil), stored...), &column{Name: "late_cache", Typ: "INT", IsTemp: true})
	declarations := mutationColumns(source, nil, nil, writer)
	if len(declarations) != 2 || declarations[0] != stored[0] || declarations[1] != stored[1] {
		t.Fatal("mapper abandoned its completion owner's immutable source packet")
	}
	values := map[string]scm.Scmer{"id": scm.NewInt(7), "value": scm.NewNil(), "late_cache": scm.NewInt(99)}
	row := make(dataset, len(declarations))
	for i, declaration := range declarations {
		row[i] = values[declaration.Name]
	}
	writer.capture(nativeMutationDelete, row, nil)
	if len(writer.old.rows) != 1 || len(writer.old.rows[0]) != 2 || writer.old.rows[0][0].Int() != 7 || !writer.old.rows[0][1].IsNil() {
		t.Fatal("transition changed stored values, NULLs or admitted an auxiliary cache column")
	}
	// Ordinary and explicitly bound private inputs retain their original owner.
	if got := mutationColumns(source, nil, nil, nil); len(got) != 3 {
		t.Fatal("ordinary current declaration fallback changed")
	}
	private := &nativeMutationInput{columns: stored}
	if got := mutationColumns(source, nil, private, nil); len(got) != 2 || got[0] != stored[0] {
		t.Fatal("private declaration input changed")
	}
}

func TestTransitionCaptureStillRejectsAnIncorrectSourceRowWidth(t *testing.T) {
	relation := &nativeTransitionRelation{sourceSize: 2, positions: []int{0, 1}}
	writer := &nativeTransitionWriter{relation: relation}
	defer func() {
		if recover() == nil {
			t.Fatal("incorrect physical source width was accepted")
		}
		if len(writer.rows) != 0 {
			t.Fatal("invalid source row was captured before rejection")
		}
	}()
	writer.capture(dataset{scm.NewInt(1), scm.NewNil(), scm.NewInt(99)})
}

// Hosted-only: run the real producer/completion/scope teardown with a retained
// original schema writer, in both supported modes. Empty transitions still
// publish and retire BOTH exact native generations through the actual owner.
func TestTransitionCompletionBorrowsAndRetiresOriginalSchemaWriter(t *testing.T) {
	for _, mode := range []TxMode{TxCursorStability, TxACID} {
		t.Run(fmt.Sprint(mode), func(t *testing.T) {
			source, _ := createDurabilityTestTable(t, "transition-original-schema-owner", 1)
			tx := NewTxContext(mode)
			tx.Session = scm.NewSession()
			scm.Apply(tx.Session, scm.NewString("username"), scm.NewString("root"))
			defer rollbackStatementAdmissionTransaction(tx)
			tx.writeSchema(source.schema)
			retained := tx.readySchemaLease(source.schema)
			operation, err := newNativeMutationBinding(tx, tx.Session)
			if err != nil {
				t.Fatal(err)
			}
			operation.beginSchemaStatement(source.schema, retained)
			operation.prepareSchemaStatement(retained)
			var captured []*nativeTransitionRelation
			calls := 0
			probe := scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
				completion := scmerToTxContext(args[3])
				if completion.transactionState != tx.transactionState {
					panic("transition completion replaced its original transaction")
				}
				for _, value := range args[:2] {
					target := TableFromScmer(value)
					captured = append(captured, target.transitionRelation)
					rows := target.scan(completion, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil, nil,
						scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewBool(true) }), nil,
						scm.NewFunc(func(row ...scm.Scmer) scm.Scmer { return scm.NewInt(row[0].Int() + 1) }),
						scm.NewInt(0), scm.NewFunc(func(a ...scm.Scmer) scm.Scmer { return scm.NewInt(a[0].Int() + a[1].Int()) }), false)
					if rows.Int() != 0 {
						panic("empty event acquired foreign transition rows")
					}
				}
				calls++
				return scm.NewNil()
			})
			operation.declareEffect(source, nativeMutationDescriptor{event: nativeMutationUpdate, columns: []string{"payload"}},
				[]nativeStatementTrigger{{name: "transition_owner_probe", program: probe}})
			operation.runProducer(func(*TxContext) scm.Scmer { return scm.NewNil() })
			if calls != 1 || len(captured) != 2 || tx.State != TxActive || tx.readySchemaLease(source.schema) != retained || retained.access.Load() == nil {
				t.Fatal("completion did not preserve its original schema writer and once-only callback")
			}
			for _, relation := range captured {
				if relation == nil || !relation.retired.Load() || relation.access.Load() != nil || source.schema.tables.Get(relation.table.Name) != nil {
					t.Fatal("completion retained a published transition generation or read capability")
				}
			}
		})
	}
}

func TestTransitionOwnerRejectsForeignEffectsUndrainedProducersAndScopes(t *testing.T) {
	state := NewTxContext(TxACID).transactionState
	invocation := &TxContext{transactionState: state}
	root := &nativeMutationOperation{state: state, invocation: invocation,
		statement: &nativeMutationStatement{ready: true, running: true}}
	invocation.mutationOperation, state.checkedMutation = root, root
	scope := &relationScope{tables: make(map[*table]struct{})}
	relation := newNativeTransitionRelation(&table{}, nil)
	root.effectScope, root.effectOrder = scope, []*nativeMutationEffect{{old: relation}}
	root.closed, root.producerDone, root.workDrained = true, true, true
	if actual, owner := relation.publicationInvocation(scope, root); actual != root || owner != invocation {
		t.Fatal("unit fixture lost its exact original owner")
	}
	foreign := newNativeTransitionRelation(&table{}, nil)
	requirePanic(t, func() { foreign.publicationInvocation(scope, root) })
	root.producerDone = false
	requirePanic(t, func() { relation.publicationInvocation(scope, root) })
	root.producerDone = true
	root.firstChild = &nativeMutationOperation{}
	requirePanic(t, func() { relation.publicationInvocation(scope, root) })
	root.firstChild = nil
	requirePanic(t, func() { relation.publicationInvocation(&relationScope{}, root) })
	relation.published = true
	relation.access.Store(&nativeTransitionReadAccess{scope: scope, root: root, producer: root})
	scope.tables[relation.table] = struct{}{}
	requirePanic(t, func() { relation.retirementInvocation(relation.table) })
	scope.closing, scope.active = true, 1
	requirePanic(t, func() { relation.retirementInvocation(relation.table) })
	scope.active = 0
	if relation.retirementInvocation(relation.table) != invocation {
		t.Fatal("drained exact scope lost its original publication owner")
	}
	other := newNativeTransitionRelation(&table{}, nil)
	requirePanic(t, func() { relation.retirementInvocation(other.table) })
	root.statement.finished = true
	requirePanic(t, func() { relation.retirementInvocation(relation.table) })
}
