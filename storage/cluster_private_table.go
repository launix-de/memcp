/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"context"
	"fmt"
	"strings"

	"github.com/launix-de/memcp/scm"
)

// This handle is lexical to the captured executor. It is never registered
// as a public table, nor materialized in a peer's catalog.
type privateTableInput struct {
	tx      *TxContext
	address []scm.Scmer
}

func (tx *TxContext) privateTable(db *database, name scm.Scmer, fold bool) (scm.Scmer, bool) {
	if tx == nil || tx.coordinator == nil {
		return scm.NewNil(), false
	}
	ctx := scanQueryContext(tx, context.Background())
	scope := definitionScope(ctx)
	if scope == nil || db.Name != scope.database || !scope.matches(tx) {
		return scm.NewNil(), false
	}
	if !name.IsString() {
		panic("private table requires a name")
	}
	args := []scm.Scmer{scm.NewString(db.Name), scm.NewString(scope.incarnation), name, scm.NewBool(fold)}
	address, err := tx.coordinator.Call(ctx, scm.ClusterRequest{Method: "private_table", Arguments: args})
	if err != nil {
		panic(err)
	}
	if address.IsNil() {
		return address, true
	}
	if !address.IsSlice() || len(address.Slice()) != 4 {
		panic("invalid private table address")
	}
	return scm.NewAny(&privateTableInput{tx, address.Slice()}), true
}

func (target *privateTableInput) call(tx *TxContext, method string, arguments ...scm.Scmer) scm.Scmer {
	if tx == nil || tx.transactionState != target.tx.transactionState || !tx.queryActive.Load() || !target.tx.queryActive.Load() {
		panic("private table requires its capturing invocation")
	}
	ctx := scanQueryContext(tx, context.Background())
	scope := definitionScope(ctx)
	if scope == nil || !scope.matches(tx) || scope != definitionScope(scanQueryContext(target.tx, context.Background())) {
		panic("private table capture has expired")
	}
	args := append(target.address[:4:4], arguments...)
	result, err := tx.coordinator.Call(ctx, scm.ClusterRequest{Method: method, Arguments: args})
	if err != nil {
		panic(err)
	}
	return result
}

// Resolve each use against the original writer, including after a savepoint
// rewind or name reuse. The worker has no schema writer and cannot decide T.
func (state *transactionState) privateDefinitionRequest(ctx context.Context, r scm.ClusterRequest) (scm.Scmer, error) {
	a := r.Arguments
	if state.coordinator != nil || len(a) < 4 || !a[0].IsString() || !a[1].IsString() || !a[2].IsString() {
		return scm.NewNil(), fmt.Errorf("invalid captured table request")
	}
	tx := &TxContext{transactionState: state, invocationContext: ctx}
	db := GetDatabase(a[0].String())
	lease := tx.readySchemaLease(db)
	if lease == nil {
		return scm.NewNil(), fmt.Errorf("private schema is unavailable")
	}
	lease.delegated.Lock()
	locked := true
	defer func() {
		if locked {
			lease.delegated.Unlock()
		}
	}()
	// Waiting behind another participant can outlive the requesting scan.
	// An existing declaration lease need not enter another cancellable wait.
	if err := ctx.Err(); err != nil {
		return scm.NewNil(), err
	}
	session, _ := ctx.Value(clusterObjectSessionKey{}).(*scanRPCSession)
	if session == nil || session.peer == nil || lease.lends[session.peer.objectPeer] == 0 {
		return scm.NewNil(), fmt.Errorf("private scan has finished")
	}
	release := state.retainPrivateDataOrigin()
	defer release()
	if tx.readySchemaLease(db) != lease || !sharedClusterDatabase(db.Name) || a[1].String() == "" || db.incarnationID() != a[1].String() {
		return scm.NewNil(), fmt.Errorf("captured schema writer is unavailable")
	}
	if r.Method == "private_table" {
		if len(a) != 4 || !a[3].IsBool() {
			return scm.NewNil(), fmt.Errorf("invalid private lookup")
		}
		t := db.loadedTableForTx(a[2].String(), a[3].Bool(), tx)
		if t == nil {
			return scm.NewNil(), nil
		}
		if !tx.ownsSchemaCreatedTable(t) || t.RuntimeIdentity == "" {
			return scm.NewNil(), fmt.Errorf("capture requires a private constructor")
		}
		return scm.NewSlice([]scm.Scmer{a[0], a[1], scm.NewString(t.Name), scm.NewString(t.RuntimeIdentity)}), nil
	}
	t := db.tables.Get(a[2].String())
	if !a[3].IsString() || !tx.ownsSchemaCreatedTable(t) || t.RuntimeIdentity == "" || t.RuntimeIdentity != a[3].String() || !t.visibleIn(tx, db.catalogVersion) {
		return scm.NewNil(), fmt.Errorf("captured table generation changed")
	}
	switch r.Method {
	case "private_column":
		if len(a) == 6 && a[4].IsString() && a[5].IsBool() {
			return t.ShowColumn(a[4].String(), a[5].Bool(), tx), nil
		}
	case "private_default":
		if len(a) == 7 && a[4].IsString() && a[5].IsString() && columnDefaultOperation(a[5].String()) {
			return tx.alterCatalogColumn(t, a[4].String(), a[5].String(), a[6]), nil
		}
	case "private_reduce":
		if len(a) == 13 && a[5].IsSlice() && a[6].IsSlice() && a[8].IsSlice() && a[12].IsBool() {
			columns := scmerSliceToStrings(a[8].Slice())
			filters := scmerSliceToStrings(a[6].Slice())
			if !privateReductionColumns(filters, columns) {
				return scm.NewNil(), fmt.Errorf("private reduction requires stored input columns")
			}
			finish := tx.beginCatalogConstruction(catalogValidationConstruction, nil)
			defer finish()
			locked = false
			lease.delegated.Unlock()
			executor, _ := ctx.Value(clusterObjectQueryKey{}).(*TxContext)
			if executor == nil || executor.transactionState != state || !executor.queryActive.Load() {
				return scm.NewNil(), fmt.Errorf("private reduction requires its active query")
			}
			return t.scanWithBatchFrom(executor, nil, a[4], a[5].Slice(), scanAccess{}, filters, a[7], columns, a[9], a[10], a[11], a[12].Bool(), 0, nil), nil
		}
	}
	return scm.NewNil(), fmt.Errorf("invalid private table operation")
}

func privateReductionColumns(groups ...[]string) bool {
	for _, cols := range groups {
		for _, name := range cols {
			if strings.HasPrefix(name, "$") {
				return false
			}
		}
	}
	return true
}
