/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import "fmt"
import "context"
import "github.com/launix-de/memcp/scm"

// Default declarations amend a constructor-owned stored column. No row has
// consumed its default yet; later mutation phases need a separate native DDL
// contract and must not reuse this private-construction capability.
func (tx *TxContext) alterCatalogColumn(t *table, name, operation string, value scm.Scmer) scm.Scmer {
	return tx.alterPublicStoredColumn(t, name, operation, value)
}

func (tx *transactionState) applyCatalogColumn(ctx context.Context, arguments []scm.Scmer) (scm.Scmer, error) {
	if len(arguments) != 6 {
		return scm.NewNil(), fmt.Errorf("invalid native catalog column declaration")
	}
	for _, argument := range arguments[:5] {
		if !argument.IsString() {
			return scm.NewNil(), fmt.Errorf("invalid native catalog column identity")
		}
	}
	invocation := &TxContext{transactionState: tx, invocationContext: ctx}
	db := GetDatabase(arguments[0].String())
	if db == nil {
		return scm.NewNil(), fmt.Errorf("catalog database was removed")
	}
	target := db.GetTableForTx(arguments[1].String(), false, invocation)
	if target == nil || target.RuntimeIdentity != arguments[2].String() {
		return scm.NewNil(), fmt.Errorf("catalog column generation was replaced")
	}
	return invocation.alterCatalogColumn(target, arguments[3].String(), arguments[4].String(), arguments[5]), nil
}
