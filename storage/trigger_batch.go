/*
Copyright (C) 2023-2026  Carl-Philip Hänsch

	This program is free software: you can redistribute it and/or modify
	it under the terms of the GNU General Public License as published by
	the Free Software Foundation, either version 3 of the License, or
	(at your option) any later version.

	This program is distributed in the hope that it will be useful,
	but WITHOUT ANY WARRANTY; without even the implied warranty of
	MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
	GNU General Public License for more details.

	You should have received a copy of the GNU General Public License
	along with this program.  If not, see <https://www.gnu.org/licenses/>.
*/
package storage

import "sync"

// triggerBatch collects rows for deferred batch trigger execution.
// Used by DML operations to avoid firing triggers per-row.
type triggerBatch struct {
	mu             sync.Mutex
	timing         TriggerTiming
	rows           []dataset
	table          *table
	isOld          bool // true for DELETE (rows are OLD), false for INSERT (rows are NEW)
	input          *nativeMutationInput
	membershipOnly bool
	tx             *TxContext
}

// BeginTriggerBatch starts collecting trigger rows for the given timing.
// Returns a batch handle. Call Flush() when the DML operation is complete.
func (t *table) BeginTriggerBatch(timing TriggerTiming, isOld bool, tx *TxContext) *triggerBatch {
	return &triggerBatch{
		timing: timing,
		table:  t,
		isOld:  isOld,
		tx:     tx,
		input:  tx.mutationInputFor(t),
	}
}

// Add appends a row to the batch. Thread-safe.
func (b *triggerBatch) Add(row dataset) {
	b.mu.Lock()
	b.rows = append(b.rows, row)
	b.mu.Unlock()
}

// Flush fires all collected triggers as a batch.
// If vectorized triggers exist, they receive the entire batch at once.
// Otherwise falls back to per-row execution.
func (b *triggerBatch) Flush() {
	b.mu.Lock()
	rows := b.rows
	b.rows = nil
	b.mu.Unlock()

	if len(rows) == 0 {
		return
	}
	if b.membershipOnly {
		// Only runtime key maintenance receives removed values on a clear.
		// Never dispatch through the ordinary single-row DELETE path.
		programs := b.table.GetTriggers(AfterDelete, nil, nativeMembershipTriggers, nil)
		b.table.executeTriggerProgramsBatch(AfterDelete, rows, true, b.tx, b.input, programs)
		return
	}
	b.table.ExecuteTriggersBatch(b.timing, rows, b.isOld, b.tx, b.input)
}

// Len returns the current batch size.
func (b *triggerBatch) Len() int {
	b.mu.Lock()
	n := len(b.rows)
	b.mu.Unlock()
	return n
}

// A trigger savepoint belongs to the whole transaction. Opening it inside a
// shard worker can race a sibling constructing a transaction resource, or
// rewind that sibling's work. Keep each shard's original vector batch, but
// run these callbacks on the scan owner after all workers have returned.
type deleteTriggerDrain struct {
	mu      sync.Mutex
	batches []*triggerBatch
}

func (a *scanAccess) collectDeleteTriggers(t *table, tx *TxContext) {
	if tx == nil || tx.mutationOperation != nil || sharedClusterSource(t) || activeReplication(t.schema) != nil || !t.needsAfterTriggerSavepoint(tx) {
		return
	}
	var local scanAccessRuntime
	if a.runtime != nil {
		local = *a.runtime
	}
	local.deleteDrain = &deleteTriggerDrain{}
	a.runtime = &local
}

func (a *scanAccess) flushScanEffects(m *ShardMapReducer) {
	if m.deleteBatch == nil || a.runtime == nil || a.runtime.deleteDrain == nil {
		m.FlushSideEffects()
		return
	}
	batch := m.deleteBatch
	m.deleteBatch = nil
	m.FlushSideEffects()
	if batch.Len() != 0 {
		d := a.runtime.deleteDrain
		d.mu.Lock()
		d.batches = append(d.batches, batch)
		d.mu.Unlock()
	}
}

func (a *scanAccess) finishDeleteTriggers() {
	if a.runtime == nil || a.runtime.deleteDrain == nil {
		return
	}
	// A failed shard must not discard the other shards' maintenance events.
	var failure any
	for _, batch := range a.runtime.deleteDrain.batches {
		func() {
			defer func() {
				if r := recover(); r != nil && failure == nil {
					failure = r
				}
			}()
			batch.Flush()
		}()
	}
	if failure != nil {
		panic(failure)
	}
}
