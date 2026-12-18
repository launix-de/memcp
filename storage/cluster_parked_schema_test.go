/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/launix-de/memcp/scm"
	"github.com/launix-de/memcp/storage/mosi"
)

func TestParkedClusterReaderAcceptsOnlyPhysicalSchemaHandover(t *testing.T) {
	tbl, engine := createDurabilityTestTable(t, "cluster_parked_schema_reader", 3)
	db := tbl.schema
	sourceReceiptLanguage("parked-cluster-source")
	CreateProcedure(db.Name, "observed", "parked-cluster-source", "original", scm.NewNil(), false)
	source := db.procedures.Get("observed")
	shard := tbl.ActiveShards()[0]
	r := replicaRecoveryFixture()
	r.cluster = &nodeCluster{manager: r, self: clusterMember{ID: r.id}}
	r.schemaShards(db, r.id, true)
	packet := r.schemaTransferData(db)
	if readCatalogRoot(packet) != nil || db.incarnationID() == "" || tbl.RuntimeIdentity == "" || source == nil {
		t.Fatal("expected the live cluster transfer of an identified database, table and source")
	}
	checkOwners := func(t *testing.T) {
		t.Helper()
		if db.tables.Get(tbl.Name) != tbl || tbl.ActiveShards()[0] != shard || db.procedures.Get("observed") != source {
			t.Fatal("handover detached a borrowed table, shard or source")
		}
		if db.definitionMu.TryLock() {
			db.definitionMu.Unlock()
			t.Fatal("handover released the parked transaction's definition")
		}
	}
	for _, mode := range []TxMode{TxCursorStability, TxACID} {
		reader := NewTxContext(mode)
		defer func() {
			if reader.State == TxActive {
				reader.Rollback()
			}
		}()
		reader.readSchema(db, schemaReadDefinitions, nil, nil)
		reader.endStatement()
		if err := r.installSchema("peer", db.Name, engine, packet, false); err != nil {
			t.Fatal(err)
		}
		checkOwners(t)
		reader.readSchema(db, schemaReadDefinitions, nil, nil)
		if got := scm.Apply(Procedure(db.Name, "observed", false, reader)).String(); got != "original" {
			t.Fatalf("resumed reader saw %q", got)
		}
		reader.endStatement()
		reader.Rollback()
	}
	reader := NewTxContext(TxACID)
	defer func() {
		if reader.State == TxActive {
			reader.Rollback()
		}
	}()
	reader.readSchema(db, schemaReadDefinitions, nil, nil)
	reader.endStatement()
	for _, change := range []string{"missing table", "changed source", "changed table version", "changed column"} {
		t.Run(change, func(t *testing.T) {
			var doc struct {
				catalogDocument
				Partitions json.RawMessage `json:"live_catalog_shards"`
			}
			if err := json.Unmarshal(packet, &doc); err != nil {
				t.Fatal(err)
			}
			switch change {
			case "missing table":
				delete(doc.Tables, tbl.Name)
			case "changed source":
				var source map[string]json.RawMessage
				if err := json.Unmarshal(doc.Procedures[0], &source); err != nil {
					t.Fatal(err)
				}
				source["source"] = marshalCatalogValue("replacement")
				doc.Procedures[0] = marshalCatalogValue(source)
			default:
				var record map[string]json.RawMessage
				if err := json.Unmarshal(doc.Tables[tbl.Name], &record); err != nil {
					t.Fatal(err)
				}
				if change == "changed table version" {
					// Excluded from the packet digest. The loaded declaration
					// must independently refuse the version change.
					record["catalog_version"] = marshalCatalogValue(tbl.CatalogVersion.Load() + 1)
				} else {
					columns := decodeCatalogRecords(record["Columns"])
					columns[0]["Comment"] = marshalCatalogValue("changed")
					record["Columns"] = marshalCatalogValue(columns)
				}
				doc.Tables[tbl.Name] = marshalCatalogValue(record)
			}
			err := r.installSchema("peer", db.Name, engine, marshalCatalogValue(doc), false)
			if err == nil || !strings.Contains(err.Error(), "retained transaction definition") {
				t.Fatalf("incompatible transfer returned %v", err)
			}
			checkOwners(t)
		})
	}
	reader.Rollback()
	writer := NewTxContext(TxACID)
	defer writer.Rollback()
	writer.writeSchema(db)
	if err := r.installSchema("peer", db.Name, engine, packet, false); err == nil {
		t.Fatal("live schema writer admitted a competing handover")
	}
}

// A schema refresh is independent of the later authenticated data flight.
// Even a matching wire edge must never grant the receiver an alias or payload.
func TestParkedClusterRebuildDefersDataAuthority(t *testing.T) {
	tbl, engine := createDurabilityTestTable(t, "cluster_parked_rebuild", 3)
	db := tbl.schema
	r := replicaRecoveryFixture()
	r.cluster = &nodeCluster{manager: r, self: clusterMember{ID: r.id}}
	r.schemaShards(db, r.id, true)
	old := tbl.ActiveShards()[0]
	from := r.shardResource(old)
	to := from
	to.Shard = uuid.NewString()
	cell := r.lookupCell(from)
	if cell == nil || cell.current.Load() != old {
		t.Fatal("missing local shard")
	}
	packet := r.schemaTransferData(db)
	var doc struct {
		catalogDocument
		Partitions json.RawMessage `json:"live_catalog_shards"`
	}
	if err := json.Unmarshal(packet, &doc); err != nil {
		t.Fatal(err)
	}
	var record map[string]json.RawMessage
	if err := json.Unmarshal(doc.Tables[tbl.Name], &record); err != nil {
		t.Fatal(err)
	}
	var ids []string
	if json.Unmarshal(record["Shards"], &ids) != nil || len(ids) != 1 || ids[0] != from.Shard {
		t.Fatal("expected one free shard")
	}
	record["Shards"] = marshalCatalogValue([]string{to.Shard})
	reader := NewTxContext(TxACID)
	defer reader.Rollback()
	reader.readSchema(db, schemaReadDefinitions, nil, nil)
	reader.endStatement()
	check := func(edges map[string]string, expected mosi.Phase, wantErr string) {
		t.Helper()
		record["shard_forwards"] = marshalCatalogValue(edges)
		doc.Tables[tbl.Name] = marshalCatalogValue(record)
		err := r.installSchema("peer", db.Name, engine, marshalCatalogValue(doc), false)
		if (wantErr == "" && err != nil) || (wantErr != "" && (err == nil || !strings.Contains(err.Error(), wantErr))) {
			t.Fatalf("edges %v expected %q, got %v", edges, wantErr, err)
		}
		if db.tables.Get(tbl.Name) != tbl || tbl.ActiveShards()[0] != old || r.lookupCell(from) != cell ||
			cell.current.Load() != old || cell.ownstate.Phase() != expected || cell.clusterstate.Phase() != expected ||
			r.canonicalResource(from) != from || r.lookupCell(to) != nil {
			t.Fatal("schema description redirected a data route or changed rights")
		}
		if db.definitionMu.TryLock() {
			db.definitionMu.Unlock()
			t.Fatal("lost retained definition")
		}
	}
	direct := map[string]string{from.Shard: to.Shard}
	check(direct, mosi.M, "loaded definitions")
	cell.ownstate.Publish(mosi.IO)
	cell.clusterstate.Publish(mosi.IO)
	check(nil, mosi.IO, "loaded definitions")
	check(map[string]string{to.Shard: from.Shard}, mosi.IO, "loaded definitions")
	check(map[string]string{from.Shard: to.Shard, to.Shard: from.Shard}, mosi.IO, "loaded definitions")
	check(direct, mosi.IO, "")
	record["catalog_version"] = marshalCatalogValue(tbl.CatalogVersion.Load() + 1)
	check(direct, mosi.IO, "loaded definitions")
	record["catalog_version"] = marshalCatalogValue(tbl.CatalogVersion.Load())
	columns := decodeCatalogRecords(record["Columns"])
	columns[0]["Comment"] = marshalCatalogValue("changed")
	record["Columns"] = marshalCatalogValue(columns)
	check(direct, mosi.IO, "declaration digest")
}
