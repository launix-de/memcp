/*
	Copyright (C) 2026 Carl-Philip Hänsch

SPDX-License-Identifier: GPL-3.0-or-later
*/
package storage

import (
	"context"
	"fmt"
	"github.com/launix-de/memcp/scm"
	"github.com/launix-de/memcp/storage/mosi"
	"strconv"
)

// The legacy decoder and a canonical physical producer share this exact cell
// conversion. A raw rebuild must not select it or change its source version.
func canonicalCatalogStoredCell(version int, relation, column string, value scm.Scmer) scm.Scmer {
	if version >= 6 || value.IsNil() {
		return value
	}
	if (relation == "tables" || relation == "columns") && column == "name" {
		return scm.NewString(string(marshalCatalogValue(value.String())))
	}
	if relation == "tables" && column == "auto_increment" {
		if value.IsInt() {
			return scm.NewString(strconv.FormatInt(value.Int(), 10))
		}
		if _, err := strconv.ParseUint(value.String(), 10, 64); err != nil {
			panic("invalid legacy catalog allocator highwater")
		}
	}
	return value
}

// A finite capability of the EXISTING source owner, not a layout/permission
// inferred from its name. The initialized form exists only for the actual
// registered standalone exclusive loader, with no native transaction/writer.
type catalogEncodingRebuild struct {
	source       *storageShard
	cell         *replicaCell
	initializing *database
}

func admitCanonicalCatalogRebuild(cell *replicaCell, source *storageShard) (*catalogEncodingRebuild, error) {
	if source == nil || source.catalogOwner == "" || source.catalogVersion < 1 || source.catalogVersion >= catalogFormatVersion ||
		cell == nil || !cell.ownstate.ClosingWrites() || !cell.writesDrained() || cell.current.Load() != source {
		return nil, fmt.Errorf("canonical catalog encoding requires its drained native handover")
	}
	relation, valid := catalogResourceRelation(source.replicationResource())
	if !valid || source.t != systemSchemaTables[relation] || source.catalogHome == nil {
		return nil, fmt.Errorf("canonical catalog encoding lost its native relation")
	}
	return &catalogEncodingRebuild{source: source, cell: cell}, nil
}

func initializedCanonicalSource(db *database, source *storageShard) bool {
	if db == nil || GetDatabase(db.Name) != db || !db.schemaInitializing.Load() || db.srState != COLD ||
		source == nil || source.catalogOwner != db.Name || source.catalogHome == nil || source.catalogPrivate.Load() ||
		source.catalogVersion < 1 || source.catalogVersion >= catalogFormatVersion || source.coherence.Load() != nil ||
		source.replicationManager() != nil || source.activeTransactions.Load() != 0 {
		return false
	}
	relation, ok := catalogResourceRelation(source.replicationResource())
	return ok && source.t == systemSchemaTables[relation] && db.catalog.live[relation] == source
}

func (admission *catalogEncodingRebuild) validate(source *storageShard) {
	if admission == nil || admission.source != source {
		panic("canonical catalog encoding lost its actual source")
	}
	if admission.initializing != nil {
		if admission.cell != nil || !initializedCanonicalSource(admission.initializing, source) {
			panic("canonical catalog encoding lost its registered loader")
		}
		return
	}
	if admission.cell == nil || !admission.cell.ownstate.ClosingWrites() || !admission.cell.writesDrained() || admission.cell.current.Load() != source {
		panic("canonical catalog encoding lost its drained native handover")
	}
}

// Called ONLY by the actual registered loader before it inserts recovered
// CURRENT declarations into an old-format native partition. The committed
// predecessor/root remains unchanged until the ordinary durable checkpoint.
func (db *database) prepareInitializedCanonicalCatalog(root *catalogRoot, snapshot bool, publication catalogNamespacePublication) {
	if root == nil || root.Version < 1 || root.Version >= catalogFormatVersion {
		panic("canonical catalog initialization requires a predecessor root")
	}
	if snapshot || publication != catalogNamespaceCurrent || GetDatabase(db.Name) != db || !db.schemaInitializing.Load() || db.srState != COLD {
		panic("canonical catalog initialization requires its registered checkpoint owner")
	}
	for relation, source := range db.catalog.live {
		if source == nil || source.catalogVersion >= catalogFormatVersion {
			continue
		}
		if source.catalogOwner != db.Name || source.t != systemSchemaTables[relation] || source.catalogHome == nil || db.catalog.committed[relation] != source {
			panic("canonical catalog initialization lost its admitted predecessor")
		}
		func() {
			// Generation construction joins the ACTUAL backend lifecycle before
			// MOSI, matching ordinary prepare/capture and blocking backend GC.
			// Old layout1 can still use the tenant backend; codec is not placement.
			source.catalogHome.persistenceLifecycle.RLock()
			defer source.catalogHome.persistenceLifecycle.RUnlock()
			manager := source.replicationManager()
			var cell *replicaCell
			if manager != nil {
				cell = manager.obtain(source.replicationResource(), mosi.M, "", nil)
				// Reuse the existing native transition/publication serializer,
				// after obtaining M and before sealing this actual source.
				cell.acquire.Lock()
				defer cell.acquire.Unlock()
				if cell.publishedShard() != source {
					panic("canonical catalog initialization changed its admitted source")
				}
				handover, err := cell.ownstate.BeginHandover(context.Background(), cell.drainWrites, false)
				if err != nil {
					panic(err)
				}
				defer handover.Release()
				if !cell.writesDrained() {
					panic("canonical catalog initialization has an active original transaction")
				}
			}
			source.t.maintenanceMu.Lock()
			defer source.t.maintenanceMu.Unlock()
			for source.catalogVersion < catalogFormatVersion {
				var encoding *catalogEncodingRebuild
				if manager != nil {
					var err error
					encoding, err = admitCanonicalCatalogRebuild(cell, source)
					if err != nil {
						panic(err)
					}
				} else {
					if !initializedCanonicalSource(db, source) {
						panic("canonical catalog initialization lost its registered standalone source")
					}
					encoding = &catalogEncodingRebuild{source: source, initializing: db}
				}
				next := source.rebuild(true, shardRebuildOptions{catalogEncoding: encoding})
				if next == source || (next.catalogVersion != source.catalogVersion && next.catalogVersion != catalogFormatVersion) {
					panic("canonical catalog initialization did not produce an admitted successor")
				}
				source.flushRebuildSuccessor(next)
				if manager != nil {
					if err := manager.replaceCatalogShard(source.replicationResource(), source, next); err != nil {
						panic(err)
					}
					cell = cell.resolved()
				} else {
					// Inherit an actual standalone public source; never declare fresh M on
					// an unowned constructor. The source mode rejects any coherence owner.
					next.catalogPrivate.Store(false)
				}
				db.catalog.live[relation] = next
				db.catalog.liveFP[relation] = [32]byte{}
				db.catalog.liveVersion.Add(1)
				if manager == nil {
					var current [catalogRelationCount]*storageShard
					current[relation] = next
					publishCatalogShards(db.Name, &current)
				}
				source = next // completed raw-next5 is re-admitted, never re-labelled6
			}
		}()
	}
}
