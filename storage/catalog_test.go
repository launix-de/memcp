/*
Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later
*/
package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/google/uuid"
	"github.com/launix-de/memcp/scm"
	"github.com/launix-de/memcp/storage/mosi"
)

// normalizedSchemaJSON decodes a schema document through the legacy loader
// and encodes it again. Empty and absent collections compare equal.
func normalizedSchemaJSON(t *testing.T, document []byte) any {
	t.Helper()
	db := newDatabase()
	if err := json.Unmarshal(document, db); err != nil {
		t.Fatalf("decode schema: %v", err)
	}
	encoded, err := json.Marshal(db)
	if err != nil {
		t.Fatalf("encode schema: %v", err)
	}
	var value any
	if err := json.Unmarshal(encoded, &value); err != nil {
		t.Fatal(err)
	}
	var normalize func(any) any
	normalize = func(value any) any {
		switch typed := value.(type) {
		case []any:
			if len(typed) == 0 {
				return nil
			}
			for i := range typed {
				typed[i] = normalize(typed[i])
			}
		case map[string]any:
			for key, item := range typed {
				typed[key] = normalize(item)
			}
		}
		return value
	}
	return normalize(value)
}

const catalogRoundTripDocument = `{
  "name": "shop",
  "tables": {
    "orders": {
      "Name": "orders",
      "Columns": [
        {"Name": "id", "Typ": "int", "Typdimensions": null, "PartitioningScore": 4, "AutoIncrement": true, "Default": null, "DefaultExpression": "", "OnUpdate": null, "AllowNull": false, "IsTemp": false, "Collation": "", "Comment": "", "OrcFilterFn": null, "OrcMapReduceFn": null, "OrcReduceInit": null},
        {"Name": "state", "Typ": "enum", "EnumValues": ["new", "it's done"], "Typdimensions": null, "PartitioningScore": 0, "AutoIncrement": false, "Default": "new", "DefaultExpression": "", "default_name": "DF_state", "OnUpdate": null, "AllowNull": true, "IsTemp": false, "Collation": "utf8mb4_bin", "Comment": "lifecycle", "OrcFilterFn": null, "OrcMapReduceFn": null, "OrcReduceInit": null},
        {"Name": "total", "Typ": "decimal", "Typdimensions": [12, 2], "PartitioningScore": 0, "AutoIncrement": false, "Default": 1.5, "DefaultExpression": "", "OnUpdate": null, "AllowNull": true, "IsTemp": false, "Collation": "", "Comment": "", "initial_value": 0, "initial_values": {"00000000-0000-0000-0000-000000000001": {"Rows": 3}}, "OrcFilterFn": null, "OrcMapReduceFn": null, "OrcReduceInit": null},
        {"Name": "running", "Typ": "int", "Typdimensions": null, "ComputorInputCols": ["total"], "ComputorDependencies": ["shop", "orders"], "PartitioningScore": 0, "AutoIncrement": false, "Default": null, "DefaultExpression": "", "OnUpdate": null, "AllowNull": true, "IsTemp": true, "Collation": "", "Comment": "", "OrcSortCols": ["id"], "OrcSortDirs": [true], "OrcPartitionCount": 0, "OrcMapCols": ["total"], "OrcFilterFn": null, "OrcMapReduceFn": ["lambda", ["acc", "set", "total"], ["set", ["+", "acc", "total"]]], "OrcReduceInit": 0}
      ],
      "dropped_columns": {"legacy": true},
      "Unique": [{"Id": "PRIMARY", "Cols": ["id"]}, {"Id": "state_total", "Cols": ["state", "total"], "constraint_name": "UQ_state", "nulls_not_distinct": true}],
      "Foreign": [{"Id": "fk_customer", "Tbl1": "orders", "Cols1": ["id"], "Tbl2": "customers", "Cols2": ["order_id"], "Updatemode": 1, "Deletemode": 2}],
      "Triggers": [{"name": "audit", "timing": "after_insert", "func": ["lambda", ["OLD", "NEW"], ["print", "NEW"]], "source": "INSERT INTO log VALUES (NEW.id)", "language": "sql", "priority": 3, "async": true}],
      "PersistencyMode": "logged",
      "oninit": ["lambda", [], true],
      "Auto_increment": 41,
      "Collation": "utf8mb4_general_ci",
      "Charset": "utf8mb4",
      "Comment": "all orders",
      "planner_row_estimate": 1200,
      "ShardMode": "freeshard",
      "Shards": ["00000000-0000-0000-0000-000000000001", "00000000-0000-0000-0000-000000000002"],
      "PShards": null,
      "PDimensions": null,
      "shard_forwards": {"00000000-0000-0000-0000-000000000003": "00000000-0000-0000-0000-000000000001"}
    },
    "customers": {
      "Name": "customers",
      "Columns": [
        {"Name": "order_id", "Typ": "int", "Typdimensions": null, "PartitioningScore": 0, "AutoIncrement": false, "Default": null, "DefaultExpression": "CURRENT_TIMESTAMP", "OnUpdate": "now", "AllowNull": true, "IsTemp": false, "Collation": "", "Comment": "", "OrcFilterFn": null, "OrcMapReduceFn": null, "OrcReduceInit": null}
      ],
      "dropped_columns": {},
      "Unique": null,
      "Foreign": [{"Id": "fk_customer", "Tbl1": "orders", "Cols1": ["id"], "Tbl2": "customers", "Cols2": ["order_id"], "Updatemode": 1, "Deletemode": 2}],
      "Triggers": null,
      "PersistencyMode": "safe",
      "Auto_increment": 0,
      "Collation": "",
      "Charset": "",
      "Comment": "",
      "planner_row_estimate": 0,
      "ShardMode": "partition",
      "Shards": null,
      "PShards": ["00000000-0000-0000-0000-000000000004", "00000000-0000-0000-0000-000000000005"],
      "PDimensions": [{"Column": "order_id", "NumPartitions": 2, "Pivots": [10]}]
    }
  },
  "procedures": [
    {"name": "refill", "source": "SELECT 1", "language": "sql", "parameters": [["amount", "int"]]},
    {"name": "audit", "schema_only": true, "source": "(lambda () 1)", "language": "scm", "parameters": null}
  ]
}`

func TestCatalogNativeProposalsMatchLegacyDefinitions(t *testing.T) {
	db := newDatabase()
	if err := json.Unmarshal([]byte(catalogRoundTripDocument), db); err != nil {
		t.Fatal(err)
	}
	legacy := catalogRowsFromDocument(marshalCatalogValue(db))
	var native catalogRows
	for _, table := range db.tables.GetAll() {
		table.schema = db
		proposal := catalogRowsFromTable(table)
		for i := catalogTables; i < catalogProcedures; i++ {
			native[i] = append(native[i], proposal[i]...)
		}
	}
	for i := catalogTables; i < catalogProcedures; i++ {
		keys := func(rows [][]scm.Scmer) []string {
			result := make([]string, len(rows))
			for j, row := range rows {
				result[j] = catalogRowKey(catalogRelations[i].columns(), row)
			}
			sort.Strings(result)
			return result
		}
		if !reflect.DeepEqual(keys(legacy[i]), keys(native[i])) {
			t.Fatalf("native %s proposals differ from legacy definitions", catalogRelations[i].name)
		}
	}
}

func TestCatalogRuntimeFilteringKeepsChildOrdinalsDense(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "catalog-runtime-ordinals", 0)
	db := tbl.schema
	tbl.Columns = []*column{
		{Name: "runtime_first", IsTemp: true, RuntimeOnly: true},
		{Name: "id", Typ: "INT"},
		{Name: "runtime_middle", IsTemp: true, RuntimeOnly: true},
		{Name: "value", Typ: "INT"},
	}
	tbl.Triggers = []TriggerDescription{
		{Name: ".prejoin:runtime"},
		{Name: "user_first"},
		{Name: ".cache:runtime"},
		{Name: "user_second"},
	}
	rows := catalogRowsFromTable(tbl)
	// Legacy JSON and native reload both require dense child ordinals. Runtime
	// programs can precede durable fields after a query followed by user DDL.
	document := catalogDocumentFromRows(db.Name, &rows)
	var restored catalogDocument
	if err := json.Unmarshal(document, &restored); err != nil {
		t.Fatal(err)
	}
	var definition struct {
		Columns  []struct{ Name string }
		Triggers []struct{ Name string }
	}
	if err := json.Unmarshal(restored.Tables[tbl.Name], &definition); err != nil {
		t.Fatal(err)
	}
	if len(definition.Columns) != 2 || definition.Columns[0].Name != "id" || definition.Columns[1].Name != "value" {
		t.Fatalf("runtime filtering changed durable columns: %+v", definition.Columns)
	}
	if len(definition.Triggers) != 2 || definition.Triggers[0].Name != "user_first" || definition.Triggers[1].Name != "user_second" {
		t.Fatalf("runtime filtering changed durable triggers: %+v", definition.Triggers)
	}
}

func TestCatalogRowsRoundTripLegacyDocument(t *testing.T) {
	rows := catalogRowsFromDocument([]byte(catalogRoundTripDocument))
	counts := map[catalogRelationID]int{
		catalogDatabases: 1, catalogTables: 2, catalogColumns: 5, catalogKeys: 2, catalogKeyColumns: 3,
		catalogForeignKeys: 2, catalogForeignKeyColumns: 2, catalogTriggers: 1, catalogProcedures: 2,
	}
	for relation, want := range counts {
		if got := len(rows[relation]); got != want {
			t.Fatalf("%s has %d rows, want %d", catalogRelations[relation].name, got, want)
		}
	}
	// Reverse the row order: reconstruction places children by ordinal.
	for relation := range rows {
		for i, j := 0, len(rows[relation])-1; i < j; i, j = i+1, j-1 {
			rows[relation][i], rows[relation][j] = rows[relation][j], rows[relation][i]
		}
	}
	restored := catalogDocumentFromRows("shop", &rows)
	want := normalizedSchemaJSON(t, []byte(catalogRoundTripDocument))
	got := normalizedSchemaJSON(t, restored)
	if !reflect.DeepEqual(want, got) {
		wantJSON, _ := json.MarshalIndent(want, "", " ")
		gotJSON, _ := json.MarshalIndent(got, "", " ")
		t.Fatalf("catalog round trip changed the schema\nwant %s\ngot  %s", wantJSON, gotJSON)
	}
}

func TestCatalogAbsentDatabaseIncarnationHasOneDeclarationEpoch(t *testing.T) {
	imported := catalogRowsFromDocument([]byte(`{"name":"identity_epoch","tables":{}}`))
	var empty catalogRows
	empty.add(catalogDatabases, "identity_epoch", nil, nil)
	column := -1
	for i, field := range catalogRelations[catalogDatabases].columns() {
		if field.key == "incarnation" {
			column = i
			break
		}
	}
	if column < 0 {
		t.Fatal("database identity column is missing")
	}
	if !imported[catalogDatabases][0][column].IsNil() {
		t.Error("legacy admission encoded an absent database identity as an empty string")
	}
	legacy := imported
	legacy[catalogDatabases] = [][]scm.Scmer{append([]scm.Scmer(nil), imported[catalogDatabases][0]...)}
	legacy[catalogDatabases][0][column] = scm.NewString("") // format-5 predecessor
	want := catalogDefinitionRevision(&empty)
	if catalogDefinitionRevision(&imported) != want || catalogDefinitionRevision(&legacy) != want {
		t.Error("equivalent absent identities produced different declaration epochs")
	}
	legacy[catalogDatabases][0][column] = scm.NewString(uuid.NewString())
	if catalogDefinitionRevision(&legacy) == want {
		t.Error("a present database incarnation did not change declaration identity")
	}
}

func TestCatalogExportPreservesRawDefaultsAndLiteralJSONText(t *testing.T) {
	document := []byte(`{"name":"shop","tables":{"values":{"Name":"values","Columns":[
		{"Name":"a","Comment":"true","Default":true},
		{"Name":"b","Comment":"[1,\"x\"]","Default":[1,"x"]},
		{"Name":"c","Comment":"true","Default":true}
	]}}}`)
	rows := catalogRowsFromDocument(document)
	var decoded catalogDocument
	if err := json.Unmarshal(catalogDocumentFromRows("shop", &rows), &decoded); err != nil {
		t.Fatal(err)
	}
	var record struct {
		Columns []struct {
			Comment string
			Default any
		}
	}
	if err := json.Unmarshal(decoded.Tables["values"], &record); err != nil {
		t.Fatal(err)
	}
	for i, expected := range []any{true, []any{float64(1), "x"}, true} {
		if !reflect.DeepEqual(record.Columns[i].Default, expected) {
			t.Fatalf("default %d changed JSON type: %v", i, record.Columns[i].Default)
		}
	}
	if record.Columns[0].Comment != "true" || record.Columns[1].Comment != `[1,"x"]` || record.Columns[2].Comment != "true" {
		t.Fatal("literal JSON text was interpreted as a raw default", record.Columns)
	}
}

func TestCatalogRelationsCoverEveryPersistedField(t *testing.T) {
	// Every JSON key of the legacy records is a catalog column or a child
	// relation. A new persisted field automatically becomes a column.
	children := map[string]bool{"Columns": true, "Unique": true, "Foreign": true, "Triggers": true, "Checks": true, "Cols": true, "Cols1": true, "Cols2": true}
	for relation, record := range map[catalogRelationID]any{
		catalogTables: persistedTable{}, catalogColumns: persistedColumn{}, catalogKeys: uniqueKey{},
		catalogForeignKeys: foreignKey{}, catalogTriggers: TriggerDescription{}, catalogProcedures: ProcedureDescription{},
	} {
		columns := map[string]bool{}
		for _, field := range catalogRelations[relation].fields {
			if columns[field.column] {
				t.Fatalf("%s maps two keys to column %s", catalogRelations[relation].name, field.column)
			}
			columns[field.column] = true
		}
		for _, field := range catalogRecordFields(reflect.TypeOf(record), nil) {
			if !children[field.key] && !columns[field.column] {
				t.Fatalf("%s lacks persisted field %s", catalogRelations[relation].name, field.key)
			}
		}
	}
	want := map[string]string{"PersistencyMode": "persistency_mode", "Auto_increment": "auto_increment", "PShards": "p_shards", "Cols1": "cols1", "ComputorInputCols": "computor_input_cols"}
	for key, column := range want {
		if got := catalogColumnName(key); got != column {
			t.Fatalf("catalogColumnName(%q) = %q, want %q", key, got, column)
		}
	}
}

func TestCatalogPersistsAndTakesPrecedenceOverLegacySchema(t *testing.T) {
	previousBasepath := Basepath
	Basepath = t.TempDir()
	defer func() { Basepath = previousBasepath }()
	Init(scm.Globalenv)
	LoadDatabases()
	const schema = "catalog-persistence-test"
	CreateDatabase(schema, false)
	defer DropDatabase(schema, true)
	parent, _ := CreateTable(nil, schema, "parent", Safe, false)
	parent.CreateColumn(nil, "id", "int", nil, []scm.Scmer{scm.NewString("primary"), scm.NewBool(true)})
	parent.CreateColumn(nil, "label", "varchar", []int{20}, []scm.Scmer{scm.NewString("comment"), scm.NewString("shown name")})
	child, _ := CreateTable(nil, schema, "child", Safe, false)
	child.CreateColumn(nil, "id", "int", nil, nil)
	child.CreateColumn(nil, "parent_id", "int", nil, nil)
	scm.Eval(scm.Read("catalog test", `(createforeignkey (table "`+schema+`" false "child" false nil) "fk_child_parent" '("parent_id") (table "`+schema+`" false "parent" false nil) '("id") "cascade" "restrict")`, true), &scm.Globalenv)

	db := GetDatabase(schema)
	stored := db.persistence.ReadSchema()
	root := readCatalogRoot(stored)
	if root == nil || len(root.Shards) != int(catalogRelationCount) {
		t.Fatalf("schema.json has no complete catalog root: %s", stored)
	}
	if !strings.Contains(string(stored), `"tables"`) {
		t.Fatal("schema.json lost the legacy declarations")
	}

	restored := newDatabase()
	restored.Name, restored.persistence, restored.srState = schema, db.persistence, COLD
	restored.ensureLoaded()
	original, _ := json.Marshal(db)
	reloaded, _ := json.Marshal(restored)
	if !reflect.DeepEqual(normalizedSchemaJSON(t, original), normalizedSchemaJSON(t, reloaded)) {
		t.Fatalf("catalog reload differs\noriginal %s\nreloaded %s", original, reloaded)
	}

	// The catalog takes precedence: a legacy part that disagrees is ignored.
	var document map[string]json.RawMessage
	if err := json.Unmarshal(stored, &document); err != nil {
		t.Fatal(err)
	}
	document["tables"] = json.RawMessage(`{}`)
	tampered, _ := json.Marshal(document)
	db.persistence.WriteSchema(tampered)
	preferred := newDatabase()
	preferred.Name, preferred.persistence, preferred.srState = schema, db.persistence, COLD
	preferred.ensureLoaded()
	if preferred.tables.Get("parent") == nil || preferred.tables.Get("child") == nil {
		t.Fatal("the legacy part took precedence over the catalog")
	}

	// Without a root the legacy part is authoritative.
	db.persistence.WriteSchema(stripCatalogRoot(stored))
	legacy := newDatabase()
	legacy.Name, legacy.persistence, legacy.srState = schema, db.persistence, COLD
	legacy.ensureLoaded()
	if legacy.tables.Get("parent") == nil {
		t.Fatal("legacy schema did not load")
	}
	db.persistence.WriteSchema(stored)
}

func TestCatalogReplicaAdmissionChecksNativeDeclarations(t *testing.T) {
	const schema = "catalog-client-admission"
	const language = "catalog-client-source-test"
	compiled := false
	registerTriggerLanguage(language, scm.NewFunc(func(...scm.Scmer) scm.Scmer {
		compiled = true
		return scm.NewNil()
	}), true)
	valid := []byte(`{"name":"catalog-client-admission","tables":{"items":{"Name":"items","Columns":[{"Name":"id","Typ":"INT","Default":7}],"Unique":[{"Name":"primary","Cols":["id"]}],"Foreign":[{"Cols1":["id"],"Cols2":["id"]}],"Triggers":[{"name":"source","timing":"before_insert","source":"SET NEW.id = 7","language":"catalog-client-source-test","schema_only":true}]}},"procedures":[{"name":"source_proc","source":"SELECT 7","language":"catalog-client-source-test","schema_only":true}]}`)
	rows := catalogRowsFromDocument(valid)
	for i := range catalogRelations {
		if i <= int(catalogProcedures) && len(rows[i]) == 0 {
			t.Fatalf("historical fixture lacks relation %s", catalogRelations[i].name)
		}
		if err := validateReplicaCatalogRows(schema, catalogRelationID(i), rows[i]); err != nil {
			t.Fatalf("valid %s: %v", catalogRelations[i].name, err)
		}
	}
	for name, fragment := range map[string]string{
		"initializer": `"oninit":[{"symbol":"lambda"},[],true]`,
		"column-code": `"Columns":[{"Name":"id","Typ":"INT","Default":{"symbol":"shutdown"}}]`,
		"temp-code":   `"Columns":[{"Name":"computed","Typ":"INT","IsTemp":true,"Computor":[{"symbol":"lambda"},[],true]}]`,
		"bad-name":    `"Columns":[{"Name":"../escape","Typ":"INT"}]`,
		"trigger":     `"Triggers":[{"name":"source","timing":"before_insert","source":"SET NEW.id = 7","language":"catalog-client-source-test"}]`,
	} {
		t.Run(name, func(t *testing.T) {
			candidate := catalogRowsFromDocument([]byte(`{"name":"catalog-client-admission","tables":{"items":{"Name":"items",` + fragment + `}}}`))
			rejected := false
			for i := range catalogRelations {
				if err := validateReplicaCatalogRows(schema, catalogRelationID(i), candidate[i]); err != nil {
					rejected = true
				}
			}
			if !rejected {
				t.Fatal("unsafe native declaration was admitted")
			}
		})
	}
	columns := append([]scm.Scmer(nil), rows[catalogColumns][0]...)
	columns[2] = scm.NewInt(1 << 40)
	if err := validateReplicaCatalogRows(schema, catalogColumns, [][]scm.Scmer{columns}); err == nil {
		t.Fatal("unbounded native ordinal was admitted")
	}
	columns[2], columns[0] = scm.NewInt(0), scm.NewString("another-tenant")
	if err := validateReplicaCatalogRows(schema, catalogColumns, [][]scm.Scmer{columns}); err == nil {
		t.Fatal("foreign tenant catalog row was admitted")
	}
	left := append([]scm.Scmer(nil), rows[catalogColumns][0]...)
	right := append([]scm.Scmer(nil), rows[catalogColumns][0]...)
	if err := validateReplicaCatalogRows(schema, catalogColumns, [][]scm.Scmer{left, right}); err == nil {
		t.Fatal("duplicate native ordinal was admitted")
	}
	left[1], left[2], right[1] = scm.NewString("left"), scm.NewInt(1), scm.NewString("right")
	if err := validateReplicaCatalogRows(schema, catalogColumns, [][]scm.Scmer{left, right}); err == nil {
		t.Fatal("native ordinals with a gap in one table were admitted")
	}
	if compiled {
		t.Fatal("client declaration admission executed supplied code")
	}
}

func TestCatalogReplicaImportValidatesBeforePublication(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "catalog-client-import", 0)
	db := tbl.schema
	r := replicaRecoveryFixture()
	source := db.catalog.live[catalogColumns]
	resource := source.replicationResource()
	cell := r.declareShard(source, "client", false)
	previous := cell.current.Load()
	proposal := catalogRowsFromTable(tbl)
	for index, field := range catalogRelations[catalogColumns].columns() {
		if field.key == "Name" {
			proposal[catalogColumns][0][index] = scm.NewString("../escape")
		}
	}
	invalid := buildDiskShard(db, catalogColumns, proposal[catalogColumns], true)
	transfer := &replicaImport{untrusted: true, header: mosiPacket{Resource: resource, Content: invalid.uuid.String()}, engine: invalid.home().persistence, home: invalid.home()}
	if err := r.finishImport("client", transfer); err == nil {
		t.Fatal("unsafe native catalog import was published")
	}
	if cell.current.Load() != previous || r.canonicalResource(resource) != resource {
		t.Fatal("rejected catalog import changed native payload or UUID authority")
	}
	validRows := catalogRowsFromTable(tbl)
	incoming := buildDiskShard(db, catalogColumns, validRows[catalogColumns], true)
	transfer.header.Content = incoming.uuid.String()
	home := incoming.home()
	physical := home.persistence
	barrier := &catalogNamespaceBarrier{PersistenceEngine: physical, before: func() { panic("namespace not durable") }}
	home.persistence = barrier
	defer func() { home.persistence = physical }()
	func() {
		defer func() {
			if failure := recover(); failure != "namespace not durable" {
				t.Errorf("catalog import did not propagate namespace durability failure: %v", failure)
			}
		}()
		if err := r.finishImport("client", transfer); err != nil {
			t.Fatal(err)
		}
	}()
	if cell.current.Load() != previous || r.canonicalResource(resource) != resource {
		t.Fatal("namespace durability failure published catalog payload or UUID authority")
	}
	barrier.before = func() {}
	if err := r.finishImport("client", transfer); err != nil {
		t.Fatal(err)
	}
	published := cell.resolved().current.Load()
	if published == nil || published.uuid != incoming.uuid || published.home() != catalogBackendDatabase() || published.catalogPrivate.Load() {
		t.Fatal("validated import did not publish native system-backend content")
	}
}

func TestCatalogReplicaTransferAdmitsSuccessorBeforePublishingRoutes(t *testing.T) {
	for _, valid := range []bool{false, true} {
		t.Run(fmt.Sprint(valid), func(t *testing.T) {
			tbl, _ := createDurabilityTestTable(t, "catalog-successor-admission", 0)
			db := tbl.schema
			r := replicaRecoveryFixture()
			source := db.catalog.live[catalogColumns]
			historical := source.replicationResource()
			cell := r.declareShard(source, "client", false)
			r.updateRecord(historical, func(record *replicaRecord) bool {
				record.Owner, record.Epoch = "client", 7
				return true
			})
			rows := catalogRowsFromTable(tbl)
			if !valid {
				for index, field := range catalogRelations[catalogColumns].columns() {
					if field.key == "Name" {
						rows[catalogColumns][0][index] = scm.NewString("../escape")
					}
				}
			}
			incoming := buildDiskShard(db, catalogColumns, rows[catalogColumns], true)
			current := incoming.replicationResource()
			packet := mosiPacket{Kind: "begin", ID: "successor", Resource: current, Epoch: 7, Content: current.Shard,
				Forwards: []shardForward{{From: historical, To: current}}}
			r.peers = map[string]*mosiPeer{"client": {outgoing: newMosiMailbox(), done: make(chan struct{})}}
			r.steps.Store(packet.ID, &replicaStep{peer: "client", resource: current, epoch: 7, content: current.Shard, done: make(chan struct{})})
			if err := r.applyResourcePacket("client", &packet); err != nil {
				t.Fatal("current modifier's predecessor proof was rejected", err)
			}
			if r.lookupCell(current) != nil || cell.current.Load() != source {
				t.Fatal("transfer header published an unvalidated catalog route")
			}
			// Follow-up packets do not repeat forwarding declarations. Completion
			// must check the admitted header's proof again, before installing data.
			packet.Kind, packet.Forwards = "end", nil
			err := r.applyResourcePacket("client", &packet)
			if !valid {
				if err == nil || !strings.Contains(err.Error(), "invalid replicated column name") {
					t.Fatalf("unsafe declaration did not reach native admission: %v", err)
				}
				if r.lookupCell(current) != nil || cell.current.Load() != source {
					t.Fatal("rejected successor changed accepted catalog authority")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if r.canonicalResource(historical) != current || cell.resolved().current.Load().uuid != incoming.uuid {
				t.Fatal("admitted successor did not inherit its predecessor's authority")
			}
		})
	}
}

func TestCatalogDefinitionProposalsKeepRuntimeCachesLocal(t *testing.T) {
	for _, mode := range []string{"standalone", "master", "slave"} {
		t.Run(mode, func(t *testing.T) {
			tbl, _ := createDurabilityTestTable(t, "catalog-local-cache-proposals", 0)
			db := tbl.schema
			var r *replicationManager
			if mode != "standalone" {
				r = replicaRecoveryFixture()
				r.master = mode == "master"
				r.schemaShards(db, r.id, true)
			}
			previous := replication.Swap(r)
			defer replication.Store(previous)
			db.schemalock.Lock()
			before := db.catalogRowsLocked(nil)
			db.schemalock.Unlock()
			cache := db.newTable(".grp:local", Cache)
			cache.RuntimeOnly = true
			db.tables.Set(cache.Name, cache)
			compute := &column{Name: "local_compute", Typ: "INT", IsTemp: true, RuntimeOnly: true, Computor: scm.NewSymbol("local_runtime_helper")}
			tbl.Columns = append(tbl.Columns, compute)
			db.schemalock.Lock()
			db.proposeCatalogTablesLocked(nil, tbl, cache)
			rows := db.catalogRowsLocked(nil)
			db.schemalock.Unlock()
			for _, row := range rows[catalogTables] {
				if catalogTableName(row) == cache.Name {
					t.Fatal("node-local cache became a canonical replicated declaration")
				}
			}
			for relation := range rows {
				if catalogFingerprint(catalogRelationID(relation), before[relation]) != catalogFingerprint(catalogRelationID(relation), rows[relation]) {
					t.Fatalf("runtime workspace changed canonical relation %s", catalogRelations[relation].name)
				}
				if err := validateReplicaCatalogRows(db.Name, catalogRelationID(relation), rows[relation]); err != nil {
					t.Fatal("runtime cache code reached native admission", err)
				}
			}
			if tbl.Columns[len(tbl.Columns)-1] != compute || db.tables.Get(cache.Name) != cache {
				t.Fatal("canonical declaration filtering destroyed node-local compute owners")
			}
		})
	}
}

func TestCatalogCacheRebuildLeavesUnrelatedStatisticsUncheckpointed(t *testing.T) {
	source, _ := createDurabilityTestTable(t, "catalog_cache_checkpoint_scope", 0)
	db := source.schema
	cache := db.newTable(".grp:checkpoint_scope", Cache)
	cache.RuntimeOnly = true
	db.tables.Set(cache.Name, cache)
	db.ensureBlobTable()
	before := readCatalogRoot(db.persistence.ReadSchema())
	if before == nil {
		t.Fatal("missing initial native catalog root")
	}
	// Query planning can update advisory statistics without changing a table's
	// physical generation. Rebuilding its query cache does not own that change.
	source.PlannerRowEstimate.value.Store(12345)
	if result := RebuildTable(cache, true, false, nil); result.err != nil {
		t.Fatal(result.err)
	}
	after := readCatalogRoot(db.persistence.ReadSchema())
	if after == nil || !reflect.DeepEqual(before.Shards, after.Shards) {
		t.Fatal("query cache rebuild rewrote native definition partitions")
	}
	// The source's own checkpoint must still record its new statistics.
	db.save(nil, nil, source)
	restored := reloadTableFromPersistence(t, db.Name, db.persistence)
	defer restored.schema.closeTransactionLog()
	if got := restored.PlannerRowEstimate.value.Load(); got != 12345 {
		t.Fatalf("source checkpoint lost its advisory statistics on restart: %d", got)
	}
}

func TestCatalogRuntimeCacheRebuildDoesNotPublishLegacyMigration(t *testing.T) {
	source, engine := createDurabilityTestTable(t, "catalog_runtime_cache_legacy", 0)
	legacy := stripCatalogRoot(engine.ReadSchema())
	engine.WriteSchema(legacy)
	loaded := reloadTableFromPersistence(t, source.schema.Name, engine)
	db := loaded.schema
	databases.Set(db.Name, db)
	defer databases.Set(source.schema.Name, source.schema)
	cache := db.newTable(".grp:legacy", Cache)
	cache.RuntimeOnly = true
	db.tables.Set(cache.Name, cache)
	cache.CreateColumn(nil, "id", "INT", nil, nil)
	counting := &countingSchemaWritePersistence{PersistenceEngine: db.persistence}
	db.persistence = counting
	if result := RebuildTable(cache, true, false, nil); result.err != nil {
		t.Fatal(result.err)
	}
	if !cache.beginManualRepartition() {
		t.Fatal("runtime cache repartition was not admitted")
	}
	cache.repartition([]shardDimension{{Column: "id", NumPartitions: 2, Pivots: []scm.Scmer{scm.NewInt(0)}}})
	if len(cache.activeTopology().shards) != 2 {
		t.Fatal("runtime cache repartition did not publish its local topology")
	}
	DropTable(nil, db.Name, cache.Name, false)
	if counting.calls.Load() != 0 || string(engine.ReadSchema()) != string(legacy) {
		t.Fatal("physical query cache published a durable legacy catalog migration")
	}
	// A real source checkpoint still migrates and dual-writes the native root.
	db.save(nil, nil, loaded)
	if readCatalogRoot(engine.ReadSchema()) == nil {
		t.Fatal("source checkpoint did not persist its native catalog")
	}
}

func TestCatalogReplicaSchemaBackupPreservesRemoteAuthority(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "catalog_passive_schema_backup", 0)
	db := tbl.schema
	data := db.persistence.ReadSchema()
	r := replicaRecoveryFixture()
	owner := uuid.NewString()
	for _, shard := range db.catalog.committed {
		cell := r.declareShard(shard, owner, false)
		cell.ownstate.Publish(mosi.IO)
		cell.clusterstate.Publish(mosi.M)
		r.updateRecord(shard.replicationResource(), func(record *replicaRecord) bool {
			record.State, record.Epoch = "IO", 7
			return true
		})
	}
	previous := replication.Swap(r)
	defer replication.Store(previous)
	// There is deliberately no connection for recalling M. Saving admitted
	// immutable files must not acquire query permissions for a safety copy.
	if err := r.installSchema(owner, db.Name, db.persistence, data, true); err != nil {
		t.Fatal(err)
	}
	for _, shard := range db.catalog.live {
		cell := r.shardCell(shard)
		record := r.directory.Records[r.resourceKey(shard.replicationResource())]
		if cell.ownstate.Phase() != mosi.IO || record.Owner != owner || record.Epoch != 7 {
			t.Fatalf("backup changed native authority: %+v", record)
		}
	}
	if readCatalogRoot(db.persistence.ReadSchema()) == nil {
		t.Fatal("passive backup lost the native root")
	}
}

func TestCatalogDataPublicationDoesNotCheckpointDefinitions(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "catalog_passive_data_publication", 3)
	if result := RebuildTable(tbl, true, false, nil); result.err != nil {
		t.Fatal(result.err)
	}
	original := tbl.ActiveShards()[0]
	received := original.rebuild(true)
	before := string(tbl.schema.persistence.ReadSchema())
	r := replicaRecoveryFixture()
	owner := uuid.NewString()
	r.schemaShards(tbl.schema, owner, false)
	cell := r.shardCell(original)
	cell.ownstate.Publish(mosi.S)
	previous := replication.Swap(r)
	defer replication.Store(previous)
	// Catalog authority is remote and cannot be recalled without a connection.
	// Receiving one data generation is still a legal runtime publication.
	if err := r.replaceShard(original.replicationResource(), original, received); err != nil {
		t.Fatal(err)
	}
	if got := string(tbl.schema.persistence.ReadSchema()); got != before {
		t.Fatal("data receipt changed the independent catalog checkpoint")
	}
	if current := tbl.ActiveShards()[0]; current != received {
		t.Fatal("data receipt did not publish the accepted native generation")
	}
	for _, shard := range tbl.schema.replicationShards() {
		if shard.catalogOwner != "" && r.shardCell(shard).ownstate.Phase() != mosi.IO {
			t.Fatal("data receipt acquired independent catalog rights")
		}
	}
}

func TestCatalogReplicaTablesIntroduceDataAuthority(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "catalog-new-data-authority", 0)
	db := tbl.schema
	r := replicaRecoveryFixture()
	r.schemaShards(db, r.id, true)
	introduced := db.newTable("introduced", Safe)
	rows := db.catalogRowsLocked(nil)
	proposal := catalogRowsFromTable(introduced)
	rows[catalogTables] = append(rows[catalogTables], proposal[catalogTables]...)
	incoming := buildDiskShard(db, catalogTables, rows[catalogTables], true)
	resource := db.catalog.live[catalogTables].replicationResource()
	// Match the production completion cut: retain the actual physical home and
	// its import publication while capturing and consuming the native input.
	importNative := func(incoming *storageShard, untrusted bool, source string) error {
		home := incoming.home()
		home.persistenceLifecycle.RLock()
		defer home.persistenceLifecycle.RUnlock()
		publication := r.resourceCell(mosiResource{Database: home.Name})
		publication.importPublication.Lock()
		defer publication.importPublication.Unlock()
		header := mosiPacket{Resource: resource, Content: incoming.uuid.String()}
		input, err := captureReplicaCatalogInput(header, home.persistence, home, incoming)
		if err != nil {
			return err
		}
		transfer := &replicaImport{header: header, engine: home.persistence, home: home, untrusted: untrusted, catalogInput: input}
		return r.finishImport(source, transfer)
	}
	if err := importNative(incoming, true, "client"); err != nil {
		t.Fatal(err)
	}
	data := introduced.Shards[0].replicationResource()
	record := r.directory.Records[r.resourceKey(data)]
	if record.Owner != "client" || record.Epoch != 1 || r.resourceCell(data).current.Load() != nil {
		t.Fatal("native declaration did not introduce data authority independently of its payload")
	}
	if db.tables.Get(introduced.Name) != nil {
		t.Fatal("catalog publication eagerly constructed a Go table")
	}
	previous := replication.Swap(r)
	defer replication.Store(previous)
	loaded := r.findShard(data)
	if loaded == nil || loaded.uuid != introduced.Shards[0].uuid || loaded.t != db.tables.Get(introduced.Name) {
		t.Fatal("native declaration did not materialize the requested table on demand")
	}
	// A local safety copy contains declarations but no live ownership proof.
	// Restoring it must not turn its previously unknown data UUIDs into rights.
	var backupOnly *table
	func() {
		previous := replication.Swap(nil)
		defer replication.Store(previous)
		backupOnly = db.newTable("backup_only", Safe)
	}()
	if r.lookupCell(backupOnly.Shards[0].replicationResource()) != nil {
		t.Fatal("backup fixture already registered data authority")
	}
	rows = db.catalogRowsLocked(nil)
	proposal = catalogRowsFromTable(backupOnly)
	rows[catalogTables] = append(rows[catalogTables], proposal[catalogTables]...)
	incoming = buildDiskShard(db, catalogTables, rows[catalogTables], true)
	if err := importNative(incoming, false, r.id); err != nil {
		t.Fatal(err)
	}
	if r.lookupCell(backupOnly.Shards[0].replicationResource()) != nil {
		t.Fatal("a restored catalog backup established data authority")
	}
}

func TestCatalogReplicaStagingProtectsPhysicalBackend(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "catalog-client-staging", 0)
	r := replicaRecoveryFixture()
	resource := tbl.schema.catalog.live[catalogColumns].replicationResource()
	content := uuid.NewString()
	transfer, err := r.startImport(mosiPacket{Resource: resource, Content: content})
	if err != nil {
		t.Fatal(err)
	}
	home := catalogBackendDatabase()
	if transfer.home != home || transfer.engine != home.persistence {
		t.Fatal("catalog staging escaped its physical system backend")
	}
	writer := transfer.engine.WriteColumn(content, "staging")
	if _, err := writer.Write([]byte{1}); err != nil {
		t.Fatal(err)
	}
	finishColumnWrite(writer, true)
	r.imports.Store("client/staging", transfer)
	previous := replication.Swap(r)
	defer replication.Store(previous)
	if _, deleted, complete := CleanDatabase(home); complete || deleted != 0 {
		t.Fatal("system cleanup ignored an active tenant catalog import")
	}
	reader := home.persistence.ReadColumn(content, "staging")
	var marker [1]byte
	_, err = io.ReadFull(reader, marker[:])
	reader.Close()
	if err != nil || marker[0] != 1 {
		t.Fatal("cleanup removed a partially received catalog column")
	}
	r.imports.Delete("client/staging")
}

func TestCatalogReplicaExportRetainsSystemFilesAcrossCheckpoint(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "catalog-client-export", 0)
	db := tbl.schema
	r := replicaRecoveryFixture()
	r.schemaShards(db, r.id, true)
	schema := r.resourceCell(mosiResource{Database: db.Name})
	schema.ownstate.Establish(mosi.M)
	source := db.catalog.live[catalogColumns]
	resource := source.replicationResource()
	previous := replication.Swap(r)
	defer replication.Store(previous)
	release, err := replicaPersistenceRead(resource)
	if err != nil {
		t.Fatal(err)
	}
	transfer, err := r.captureResource(resource, resource.Shard)
	release()
	if err != nil {
		t.Fatal(err)
	}
	defer transfer.release()
	if !r.hasTransfers(db.Name) || !r.hasTransfers(source.home().Name) {
		t.Fatal("catalog export did not retain both logical and physical storage owners")
	}
	tbl.CreateColumn(nil, "new_definition", "INT", nil, nil)
	db.save(nil, nil) // force a physical checkpoint while the prior export lives
	if db.catalog.live[catalogColumns].uuid == source.uuid {
		t.Fatal("fixture did not checkpoint a new catalog generation")
	}
	reader := source.home().persistence.ReadColumn(source.uuid.String(), "schema_name")
	var marker [1]byte
	_, err = io.ReadFull(reader, marker[:])
	reader.Close()
	if err != nil {
		t.Fatal("checkpoint removed a catalog column still owned by an export", err)
	}
	transfer.release()
	if r.hasTransfers(db.Name) || r.hasTransfers(source.home().Name) {
		t.Fatal("completed catalog export retained its storage owners")
	}
}

func TestCatalogMaterializationRetainsOnlyMatchingInitializer(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "catalog-initializer-projection", 0)
	db := tbl.schema
	initializer := scm.NewSlice([]scm.Scmer{scm.NewSymbol("list"), scm.NewInt(7)})
	tbl.OnInit.Store(&initializer)
	proposal := catalogRowsFromTable(tbl)
	db.schemalock.Lock()
	defer db.schemalock.Unlock()
	db.editCatalogLocked(nil, &proposal, 1<<catalogTables, []string{tbl.Name}, catalogReplace)
	rows := db.catalogRowsLocked(nil)
	before := catalogDocumentFromRows(db.Name, &rows)
	db.materializeCatalogTableLocked(tbl, &rows, scm.NewNil())
	if tbl.OnInit.Load() != &initializer {
		t.Fatal("equivalent catalog initializer lost its runtime binding")
	}
	if !reflect.DeepEqual(before, catalogDocumentFromRows(db.Name, &rows)) {
		t.Fatal("materialization modified the admitted rows")
	}
	diverged := scm.NewInt(99)
	tbl.OnInit.Store(&diverged)
	db.materializeCatalogTableLocked(tbl, &rows, scm.NewNil())
	if got := string(marshalCatalogValue(tbl.OnInit.Load())); got != string(marshalCatalogValue(initializer)) {
		t.Fatalf("runtime initializer overrode catalog authority: %s", got)
	}
	for _, row := range rows[catalogTables] {
		for index, field := range catalogRelations[catalogTables].columns() {
			if field.key == "oninit" {
				row[index] = scm.NewNil()
			}
		}
	}
	db.editCatalogLocked(nil, &rows, 1<<catalogTables, nil, catalogReplace)
	accepted := db.catalogRowsLocked(nil)
	db.materializeCatalogTableLocked(tbl, &accepted, scm.NewNil())
	if tbl.OnInit.Load() != nil {
		t.Fatal("removed catalog initializer remained in the runtime view")
	}
}

func TestCatalogCacheRebuildDoesNotCreateBlobCatalog(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "catalog-cache-checkpoint", 1)
	db := tbl.schema
	cache, _ := CreateTable(nil, db.Name, ".projection_cache", Cache, false)
	cache.CreateColumn(nil, "value", "INT", nil, nil)
	cache.Insert([]string{"value"}, [][]scm.Scmer{{scm.NewInt(42)}}, nil, scm.NewNil(), false, nil)
	if result := RebuildTable(cache, true, false, nil); result.err != nil {
		t.Fatal(result.err)
	}
	if db.tables.Get(".blobs") != nil {
		t.Fatal("cache compaction created an unused durable blob catalog")
	}
	if db.schemaDirty.Load() {
		t.Fatal("cache rebuild did not publish its schema checkpoint")
	}
	if result := RebuildTable(tbl, true, false, nil); result.err != nil {
		t.Fatal(result.err)
	}
	if db.tables.Get(".blobs") == nil {
		t.Fatal("persistent table rebuild did not prepare its blob catalog")
	}
}

func TestCatalogCheckpointCannotOverwriteDefinitionsFromRuntime(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "catalog-checkpoint-authority", 1)
	db := tbl.schema
	// Deliberately corrupt only the derived runtime view. A maintenance save
	// must export the admitted definition, rather than silently adopting this.
	tbl.Comment = "runtime-only divergence"
	tbl.Columns[1].Comment = "runtime column divergence"
	db.save(nil, nil)
	root := readCatalogRoot(db.persistence.ReadSchema())
	if root == nil || root.Version != catalogFormatVersion {
		t.Fatal("checkpoint did not preserve its catalog root")
	}
	restored := newDatabase()
	restored.Name, restored.persistence, restored.srState = db.Name, db.persistence, COLD
	restored.ensureLoaded()
	definition := restored.tables.Get(tbl.Name)
	if definition.Comment != "" || definition.Columns[1].Comment != "" {
		t.Fatal("checkpoint adopted runtime declarations as catalog authority")
	}
	// Reconstructing a runtime projection repairs it from the tables as well.
	db.schemalock.Lock()
	rows := db.catalogRowsLocked(nil)
	db.materializeCatalogTableLocked(tbl, &rows, scm.NewNil())
	db.schemalock.Unlock()
	if tbl.Comment != "" || tbl.Columns[1].Comment != "" {
		t.Fatal("runtime projection did not follow the catalog")
	}
}

func TestCatalogRejectsRetainedMutationCallback(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "catalog-callback-authority", 0)
	shard := tbl.schema.catalog.live[catalogColumns]
	_, before := catalogShardRecords(nil, shard, catalogRelationColumns(catalogColumns), nil)
	callback := shard.UpdateFunction(0, true, false, nil, nil)
	func() {
		defer func() {
			if recover() == nil {
				t.Error("a retained catalog mutation callback was writable")
			}
		}()
		callback()
	}()
	_, after := catalogShardRecords(nil, shard, catalogRelationColumns(catalogColumns), nil)
	if !reflect.DeepEqual(before, after) {
		t.Fatal("rejected callback changed catalog definitions")
	}
}

func TestCatalogRootNamesTheQueryableShards(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "catalog-queryable-generation", 0)
	db := tbl.schema
	root := readCatalogRoot(db.persistence.ReadSchema())
	for i, relation := range catalogRelations {
		shard := db.catalog.live[i]
		if shard.uuid.String() != root.Shards[relation.name] {
			t.Fatalf("%s query and disk roots name different generations", relation.name)
		}
		if shard.t != systemSchemaTables[i] || shard.home() != catalogBackendDatabase() {
			t.Fatalf("%s is not a native relation in the system backend", relation.name)
		}
	}
}

func TestCatalogScanLeavesRuntimeDefinitionsCold(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "catalog-lazy-runtime", 0)
	db := tbl.schema
	cold := newDatabase()
	cold.Name, cold.persistence, cold.srState = db.Name, db.persistence, COLD
	read := cold.bootstrapCatalog(nil, nil)
	defer read.Close()
	_, rows := catalogShardRecords(nil, cold.catalog.live[catalogColumns], catalogRelationColumns(catalogColumns), nil)
	if len(rows) != 2 {
		t.Fatalf("catalog contains %d columns, want 2", len(rows))
	}
	if cold.srState != COLD || len(cold.tables.GetAll()) != 0 {
		t.Fatal("reading catalog rows materialized the database runtime")
	}
}

func TestCatalogRoutingOpensOnlySelectedAnchor(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "catalog-route-selected", 0)
	db := tbl.schema
	otherName := "catalog-route-unselected"
	CreateDatabase(otherName, false)
	other := GetDatabase(otherName)
	defer DropDatabase(otherName, true)
	selected := newDatabase()
	selected.Name, selected.persistence, selected.srState = db.Name, db.persistence, COLD
	unselected := newDatabase()
	unselected.Name, unselected.persistence, unselected.srState = other.Name, other.persistence, COLD
	databases.Set(db.Name, selected)
	databases.Set(other.Name, unselected)
	defer func() {
		databases.Set(db.Name, db)
		databases.Set(other.Name, other)
	}()
	for _, name := range []string{db.Name, other.Name} {
		publishCatalogShards(name, nil)
		publishCatalogDatabaseName(name)
	}
	value := scm.NewString(db.Name)
	access := runtimeScanAccess(analyzedBoundaries{{col: "schema_name", matcher: EqualMatcher,
		lower: value, upper: value, lowerInclusive: true, upperInclusive: true}})
	tx := NewTxContext(TxACID)
	defer tx.Rollback()
	systemSchemaTables[catalogColumns].scanTopology(tx, access)
	if selected.catalog.live[catalogColumns] == nil {
		t.Fatal("selected catalog partition was not opened")
	}
	if unselected.catalog.live[catalogColumns] != nil || unselected.srState != COLD {
		t.Fatal("a selective catalog scan opened an unrelated tenant")
	}
	if selected.srState != COLD || len(selected.tables.GetAll()) != 0 {
		t.Fatal("catalog routing materialized runtime table definitions")
	}
}

func TestCatalogCleanupRetainsAnchorBeforeSnapshotPublication(t *testing.T) {
	tbl, engine := createDurabilityTestTable(t, "catalog-private-snapshot-cleanup", 0)
	db := tbl.schema
	root := readCatalogRoot(engine.ReadSchema())
	cold := newDatabase()
	cold.Name, cold.persistence, cold.srState = db.Name, engine, COLD
	// Snapshot decoding has consumed the bootstrap slot but has not published
	// its Go descriptors. Only the durable anchor currently owns these files.
	cold.catalogBootstrap.Do(func() {})
	databases.Set(cold.Name, cold)
	publishCatalogShards(db.Name, nil)
	defer func() {
		databases.Set(db.Name, db)
		publishCatalogShards(db.Name, &db.catalog.live)
	}()
	cleanupHome := catalogBackendDatabase()
	cleanShards(cleanupHome, cleanupHome.persistence.StorageIdentity())
	for relation, id := range root.Shards {
		reader := catalogBackendDatabase().persistence.ReadColumn(id, "schema_name")
		missing, ok := reader.(interface{ Missing() bool })
		absent := ok && missing.Missing()
		reader.Close()
		if absent {
			t.Fatalf("cleanup deleted anchored %s before snapshot publication", relation)
		}
	}
}

func TestCatalogCleanupRetainsPinnedGeneration(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "catalog-generation-reader", 0)
	db := tbl.schema
	old := db.catalog.live[catalogColumns]
	topology := systemSchemaTables[catalogColumns].activeTopology()
	if !topology.acquireOperation() {
		t.Fatal("could not retain the current catalog generation")
	}
	released := false
	defer func() {
		if !released {
			topology.releaseOperation()
		}
	}()
	// Finite setup/lifetime witness only: never read or log column values,
	// names or UUIDs, and do not replace any original retention assertion.
	witness := func(phase string) {
		column := old.home().persistence.ReadColumn(old.uuid.String(), "schema_name")
		missing, known := column.(interface{ Missing() bool })
		present := known && !missing.Missing()
		column.Close()
		contains := false
		for _, shard := range topology.shards {
			contains = contains || shard == old
		}
		db.catalogMu.Lock()
		committed := db.catalog.committed[catalogColumns] == old
		db.catalogMu.Unlock()
		_, retiring := retiringCatalogGenerations.Load(old.uuid.String())
		t.Logf("CATALOG_PIN_WITNESS_V1 phase=%s file_known=%t file_present=%t topology_contains_old=%t generation_matches_pin=%t committed_is_old=%t already_retiring=%t",
			phase, known, present, contains, old.generation.Load() == topology, committed, retiring)
	}
	witness("before-other")
	CreateDatabase("catalog-generation-other", false)
	defer DropDatabase("catalog-generation-other", true)
	tbl.CreateColumn(nil, "later", "INT", nil, nil)
	db.save(nil, nil) // compact while the old topology still has its reader
	if db.catalog.live[catalogColumns].uuid == old.uuid {
		t.Fatal("DDL did not publish a new queryable catalog generation")
	}
	witness("after-save")
	CleanDatabase(catalogBackendDatabase())
	witness("after-clean")
	if _, retained := retiringCatalogGenerations.Load(old.uuid.String()); !retained {
		t.Fatal("catalog GC root retired before its pinned native generation drained")
	}
	reader := old.home().persistence.ReadColumn(old.uuid.String(), "schema_name")
	if missing, ok := reader.(interface{ Missing() bool }); ok && missing.Missing() {
		t.Fatal("cleanup removed a catalog file before its reader drained")
	}
	reader.Close()
	topology.releaseOperation()
	released = true
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, retained := retiringCatalogGenerations.Load(old.uuid.String()); !retained {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("retired generation was not released after its reader drained")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestCatalogCleanupAndCheckpointMakeProgress(t *testing.T) {
	if os.Getenv("MEMCP_CATALOG_LOCK_CHILD") != "1" {
		binary, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		command := exec.CommandContext(ctx, binary, "-test.run=^TestCatalogCleanupAndCheckpointMakeProgress$", "-test.count=1")
		command.Env = append(os.Environ(), "MEMCP_CATALOG_LOCK_CHILD=1")
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("cleanup/checkpoint failed to finish: %v (context: %v)\n%s", err, ctx.Err(), output)
		}
		return
	}
	tbl, _ := createDurabilityTestTable(t, "catalog-clean-checkpoint", 0)
	db := tbl.schema
	db.schemalock.Lock()
	done := make(chan struct{})
	go func() { cleanShards(db, db.persistence.StorageIdentity()); close(done) }()
	// Let cleanup reach the held schema boundary. Checkpoint publication must
	// make progress without waiting for a collector holding a global gate.
	for range 256 {
		runtime.Gosched()
	}
	db.commitSchemaLocked(nil, true, true, db.schemalock.Unlock)
	<-done
}

type delayedCatalogCleanupPersistence struct {
	PersistenceEngine
	phase   string
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (p *delayedCatalogCleanupPersistence) wait(phase string) {
	if p.phase == phase {
		p.once.Do(func() { close(p.entered); <-p.release })
	}
}
func (p *delayedCatalogCleanupPersistence) ReadSchema() []byte {
	p.wait("anchor")
	return p.PersistenceEngine.ReadSchema()
}
func (p *delayedCatalogCleanupPersistence) WalkShardFiles(fn func(string)) {
	p.wait("walk")
	p.PersistenceEngine.WalkShardFiles(fn)
}
func (p *delayedCatalogCleanupPersistence) DeleteShardFile(name string) {
	p.wait("delete")
	p.PersistenceEngine.DeleteShardFile(name)
}

func TestCatalogSlowCleanupDoesNotBlockUnrelatedDDL(t *testing.T) {
	for _, phase := range []string{"walk", "anchor", "delete"} {
		t.Run(phase, func(t *testing.T) {
			tbl, _ := createDurabilityTestTable(t, "catalog-slow-cleanup-"+phase, 0)
			home := catalogBackendDatabase()
			target := home
			if phase == "anchor" {
				target = tbl.schema
			}
			physical := target.persistence
			delay := &delayedCatalogCleanupPersistence{PersistenceEngine: physical, phase: phase, entered: make(chan struct{}), release: make(chan struct{})}
			if phase == "delete" {
				writer := home.persistence.WriteColumn(uuid.NewString(), "orphan")
				writer.Write([]byte("unowned"))
				writer.Close()
			}
			target.persistence = delay
			cleanupDone := make(chan struct{})
			go func() { defer close(cleanupDone); cleanShards(home, home.persistence.StorageIdentity()) }()
			release := sync.OnceFunc(func() { close(delay.release) })
			defer func() {
				release()
				<-cleanupDone
				target.persistence = physical
			}()
			select {
			case <-delay.entered:
			case <-time.After(2 * time.Second):
				t.Fatal("cleanup did not reach delayed backend operation")
			}
			done := make(chan struct{})
			go func() { defer close(done); tbl.CreateColumn(nil, "added", "INT", nil, nil) }()
			defer func() { release(); <-done }()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("unrelated DDL waited for cleanup backend I/O")
			}
			root := readCatalogRoot(physical.ReadSchema())
			if target != tbl.schema {
				root = readCatalogRoot(tbl.schema.persistence.ReadSchema())
			}
			if root == nil {
				t.Fatal("DDL failed to publish its durable catalog root")
			}
			release()
			<-cleanupDone
			// The new root was published while cleanup was blocked. Collection
			// must retain its entire payload, including the added column.
			cold := newDatabase()
			cold.Name, cold.persistence, cold.srState = tbl.schema.Name, tbl.schema.persistence, COLD
			defer cold.closeTransactionLog()
			cold.ensureLoaded()
			restored := cold.GetTable(tbl.Name)
			if restored == nil || len(restored.Columns) != 3 || restored.Columns[2].Name != "added" {
				t.Fatal("cleanup removed files from the concurrently published catalog")
			}
		})
	}
}

func TestCatalogRenameUsesOneNativeDecision(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "catalog-rename-decision", 0)
	db := tbl.schema
	oldname := tbl.Name
	before := atomic.LoadUint64(&GlobalCommitEpoch)
	RenameTable(tbl, "renamed", false, tbl.RuntimeIdentity, nil)
	if got := atomic.LoadUint64(&GlobalCommitEpoch); got != before+1 {
		t.Fatalf("rename published %d native decisions, want one", got-before)
	}
	if db.GetTable(oldname) != nil || db.GetTable("renamed") != tbl {
		t.Fatal("RAM directory does not match rename")
	}
	rows := db.catalogRowsLocked(nil)
	for i := catalogTables; i < catalogProcedures; i++ {
		for _, row := range rows[i] {
			if i == catalogTables {
				if catalogTableName(row) != oldname || catalogTestField(row, catalogTables, "visible_name").String() != "renamed" {
					t.Fatal("catalog rename changed physical ownership or lost its visible name")
				}
			} else if row[1].String() != oldname {
				t.Fatal("catalog child was retargeted away from its stable native owner")
			}
		}
	}
}

func TestCatalogSizeEstimateDoesNotAcquireDataLocks(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "catalog-size-estimate", 8192)
	fn := scm.Globalenv.Vars[scm.Symbol("table_size_estimate")]
	for _, statistics := range []*tableStatisticsSnapshot{nil, {rowCount: 8192, sizeBytes: 123456}} {
		snapshot := tbl.buildShowColumnsSnapshot(8192, nil)
		snapshot.metadata.statistics = statistics
		tbl.showColumnsSnapshot.Store(snapshot)
		// A metadata scalar must complete while every data and definition
		// mutex is unavailable. Diagnostic memory accounting cannot do that.
		tbl.schema.schemalock.Lock()
		tbl.mu.Lock()
		shards := tbl.ActiveShards()
		for _, shard := range shards {
			shard.mu.Lock()
		}
		result := make(chan scm.Scmer, 1)
		go func() { result <- scm.Apply(fn, NewTableScmer(tbl)) }()
		var value scm.Scmer
		completed := false
		select {
		case value = <-result:
			completed = true
		case <-time.After(time.Second):
		}
		for _, shard := range shards {
			shard.mu.Unlock()
		}
		tbl.mu.Unlock()
		tbl.schema.schemalock.Unlock()
		if !completed {
			<-result
			t.Fatal("size estimate acquired a data or definition lock")
		}
		if statistics == nil {
			if !value.IsNil() {
				t.Fatalf("unknown size must remain unknown, got %v", value)
			}
		} else if scm.ToInt(value) != 123456 {
			t.Fatalf("size estimate = %v, want published estimate 123456", value)
		}
	}
}

func TestCatalogEditsFollowOriginalTransaction(t *testing.T) {
	for _, mode := range []TxMode{TxACID, TxCursorStability} {
		for _, commit := range []bool{false, true} {
			for _, indexed := range []bool{false, true} {
				t.Run(fmt.Sprintf("mode-%d-commit-%t-indexed-%t", mode, commit, indexed), func(t *testing.T) {
					tbl, _ := createDurabilityTestTable(t, "catalog-original-transaction", 1)
					db := tbl.schema
					before := db.catalogRowsLocked(nil)
					tx := NewTxContext(mode)
					defer func() {
						if tx.State == TxActive {
							tx.Rollback()
						}
					}()
					id, epoch := tx.ID, tx.SnapshotEpoch
					// Catalog admission must join prior native work without resetting
					// its identity, snapshot, overlays or undo journal.
					tbl.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(2), scm.NewString("before-ddl")}}, nil, scm.NewNil(), false, nil, tx)
					comment, name := -1, -1
					for i, field := range catalogRelations[catalogColumns].columns() {
						if field.key == "Comment" {
							comment = i
						}
						if field.column == "storage_name" {
							name = i
						}
					}
					if comment < 0 || name < 0 {
						t.Fatal("column comment is missing from native relation")
					}
					idColumn := func(rows catalogRows) []scm.Scmer {
						for _, row := range rows[catalogColumns] {
							if row[name].String() == "id" {
								return row
							}
						}
						var definitions []string
						for _, row := range rows[catalogColumns] {
							definitions = append(definitions, fmt.Sprintf("%v:%v", row[name], row[comment]))
						}
						t.Fatalf("id column disappeared: %v", definitions)
						return nil
					}
					edit := func(value string) {
						tx.writeSchema(db)
						db.schemalock.Lock()
						defer db.schemalock.Unlock()
						rows := db.catalogRowsLocked(tx)
						idColumn(rows)[comment] = scm.NewString(value)
						var owners []string
						if indexed {
							owners = []string{tbl.Name}
						}
						if !db.editCatalogLocked(tx, &rows, 1<<catalogColumns, owners, catalogReplace) {
							t.Fatal("catalog mutation was not staged")
						}
						if tx.State != TxActive || tx.ID != id || tx.SnapshotEpoch != epoch {
							t.Fatal("catalog editor finalized or replaced the original transaction")
						}
					}
					edit("first")
					sp := tx.CreateSavepoint()
					edit("second")
					edit("third")
					tbl.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(3), scm.NewString("after-savepoint")}}, nil, scm.NewNil(), false, nil, tx)
					tx.RollbackToSavepoint(sp)
					own := db.catalogRowsLocked(tx)
					if got := idColumn(own)[comment].String(); got != "first" || len(own[catalogColumns]) != len(before[catalogColumns]) {
						t.Fatalf("savepoint restored wrong definitions: %q, %d rows", got, len(own[catalogColumns]))
					}
					_, ownData := catalogShardRecords(tx, tbl.ActiveShards()[0], []string{"id", "payload"}, nil)
					wantData := [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001")}, {scm.NewInt(2), scm.NewString("before-ddl")}}
					if !reflect.DeepEqual(ownData, wantData) {
						t.Fatalf("savepoint lost original data journal: %v", ownData)
					}
					if commit {
						if err := tx.Commit(); err != nil {
							t.Fatal(err)
						}
					} else {
						tx.Rollback()
						wantData = wantData[:1]
					}
					accepted := db.catalogRowsLocked(nil)
					want := before
					if commit {
						want = own
					}
					for i := range catalogRelations {
						if catalogFingerprint(catalogRelationID(i), accepted[i]) != catalogFingerprint(catalogRelationID(i), want[i]) {
							t.Fatalf("relation %s did not follow original decision", catalogRelations[i].name)
						}
					}
					_, acceptedData := catalogShardRecords(nil, tbl.ActiveShards()[0], []string{"id", "payload"}, nil)
					if !reflect.DeepEqual(acceptedData, wantData) {
						t.Fatalf("data and catalog followed different decisions: %v", acceptedData)
					}
					// No compatibility export or catalog checkpoint has run since
					// these edits. Both definitions and data must recover through
					// their existing WALs and the same tenant commit authority.
					cold := newDatabase()
					cold.Name, cold.persistence, cold.srState = db.Name, db.persistence, COLD
					previous := databases.Set(db.Name, cold)
					defer func() {
						databases.Set(db.Name, previous)
						publishCatalogShards(db.Name, &db.catalog.live)
						cold.closeTransactionLog()
					}()
					cold.ensureLoaded()
					recovered := cold.catalogRowsLocked(nil)
					for i := range catalogRelations {
						if catalogFingerprint(catalogRelationID(i), recovered[i]) != catalogFingerprint(catalogRelationID(i), want[i]) {
							t.Fatalf("relation %s recovered a different transaction decision", catalogRelations[i].name)
						}
					}
					restored := cold.GetTable(tbl.Name)
					_, recoveredData := catalogShardRecords(nil, restored.ActiveShards()[0], []string{"id", "payload"}, nil)
					if !reflect.DeepEqual(recoveredData, wantData) {
						t.Fatalf("data and catalog recovered different decisions: %v", recoveredData)
					}
				})
			}
		}
	}
}

func TestQueuedDDLAllowsReadersNeededByAnExistingTransaction(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "tqueuedddlreader", 1)
	db := tbl.schema
	owner := NewTxContext(TxACID)
	owner.readSchema(db, schemaReadDefinitions, nil, nil)
	writer := NewTxContext(TxACID)
	writer.autoCommit = true
	writer.readSchema(db, schemaReadDefinitions, nil, nil)
	reader := NewTxContext(TxACID)
	readDone := make(chan struct{})
	readerStarted := false
	finishWriter := make(chan struct{})
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		defer writer.Rollback()
		writer.writeSchema(db)
		<-finishWriter
	}()
	defer func() {
		owner.Rollback()
		close(finishWriter)
		select {
		case <-writerDone:
		case <-time.After(3 * time.Second):
			t.Error("queued DDL did not finish after the original reader")
		}
		if readerStarted {
			<-readDone
		}
		reader.Rollback()
	}()
	deadline := time.Now().Add(3 * time.Second)
	for db.definitionAdmission.TryLock() {
		db.definitionAdmission.Unlock()
		if time.Now().After(deadline) {
			t.Fatal("DDL did not enter its admission wait")
		}
		runtime.Gosched()
	}
	readerStarted = true
	go func() {
		reader.readSchema(db, schemaReadDefinitions, nil, nil)
		close(readDone)
	}()
	select {
	case <-readDone:
		reader.Rollback()
	case <-time.After(time.Second):
		t.Fatal("queued DDL blocked the second reader required before the original transaction can finish")
	}
}

func TestFreshDDLWaitsWithEarlierDefinitionDependencies(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "ordered-definition-wait", 1)
	dependency := newDatabase()
	dependency.Name = "system"
	owner := NewTxContext(TxACID)
	owner.readSchema(tbl.schema, schemaReadDefinitions, nil, nil)
	writer := NewTxContext(TxACID)
	writer.autoCommit = true
	writer.readSchema(dependency, schemaReadDefinitions, nil, nil)
	writer.readSchema(tbl.schema, schemaReadDefinitions, nil, nil)
	done := make(chan struct{})
	var failure any
	go func() {
		defer close(done)
		defer func() { failure = recover() }()
		writer.writeSchema(tbl.schema)
	}()
	defer func() {
		owner.Rollback()
		select {
		case <-done:
			writer.Rollback()
		case <-time.After(3 * time.Second):
			t.Error("declaration did not finish after its reader released")
		}
	}()
	deadline := time.Now().Add(3 * time.Second)
	for tbl.schema.definitionAdmission.TryLock() {
		tbl.schema.definitionAdmission.Unlock()
		select {
		case <-done:
			t.Fatalf("fresh declaration refused to wait: %v", failure)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("declaration did not join definition admission")
		}
		runtime.Gosched()
	}
	if dependency.definitionMu.TryLock() {
		dependency.definitionMu.Unlock()
		t.Fatal("waiting discarded an earlier definition dependency")
	}
	owner.Rollback()
	select {
	case <-done:
		if failure != nil || !writer.hasSchemaWriter(tbl.schema) {
			t.Fatal("declaration failed after admission", failure)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("declaration failed to acquire its released definition")
	}
}

func TestFreshDDLRejectsInvertedDefinitionDependencies(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "a-definition-inversion", 1)
	dependency := newDatabase()
	dependency.Name = "z-definition-inversion"
	owner := NewTxContext(TxACID)
	owner.readSchema(tbl.schema, schemaReadDefinitions, nil, nil)
	defer owner.Rollback()
	writer := NewTxContext(TxACID)
	writer.autoCommit = true
	writer.readSchema(dependency, schemaReadDefinitions, nil, nil)
	writer.readSchema(tbl.schema, schemaReadDefinitions, nil, nil)
	done := make(chan struct{})
	var failure any
	go func() {
		defer close(done)
		defer func() { failure = recover() }()
		writer.writeSchema(tbl.schema)
	}()
	select {
	case <-done:
		defer writer.Rollback()
		if failure == nil {
			t.Fatal("inverted dependencies admitted a conflicting writer")
		}
	case <-time.After(3 * time.Second):
		owner.Rollback()
		<-done
		writer.Rollback()
		t.Fatal("inverted dependencies waited instead of rejecting the cycle")
	}
}

func TestSchemaDefinitionScopeExcludesConflictingDDL(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "schema-definition-scope", 1)
	reader, writer := NewTxContext(TxACID), NewTxContext(TxACID)
	defer func() {
		if reader.State == TxActive {
			reader.Rollback()
		}
		if writer.State == TxActive {
			writer.Rollback()
		}
	}()
	_, before := catalogShardRecords(reader, tbl.ActiveShards()[0], []string{"id", "payload"}, nil)
	var failure any
	func() {
		defer func() { failure = recover() }()
		tbl.CreateColumn(writer, "added", "INT", nil, nil)
	}()
	if failure == nil {
		t.Fatal("DDL changed a definition retained by another transaction")
	}
	writer.Rollback()
	_, after := catalogShardRecords(reader, tbl.ActiveShards()[0], []string{"id", "payload"}, nil)
	if !reflect.DeepEqual(before, after) || len(tbl.Columns) != 2 {
		t.Fatal("rejected DDL changed the reader's data or definition")
	}
	reader.Rollback()
	accepted := NewTxContext(TxACID)
	defer func() {
		if accepted.State == TxActive {
			accepted.Rollback()
		}
	}()
	if !tbl.CreateColumn(accepted, "added", "INT", nil, nil) {
		t.Fatal("released reader continued to exclude DDL")
	}
	if err := accepted.Commit(); err != nil {
		t.Fatal(err)
	}
	if len(tbl.Columns) != 3 {
		t.Fatal("accepted DDL did not publish its definition")
	}
}

func TestParkedSchemaDefinitionAllowsMosiHandoverAndRenewsAuthority(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "schema-parked-mosi", 1)
	db := tbl.schema
	r := replicaRecoveryFixture()
	r.schemaShards(db, r.id, true)
	cell := r.resourceCell(mosiResource{Database: db.Name})
	cell.ownstate.Initialize(mosi.M)
	previous := replication.Swap(r)
	defer replication.Store(previous)
	tx := NewTxContext(TxACID)
	defer tx.Rollback()
	tx.readSchema(db, schemaReadDefinitions, nil, nil)
	if handover := cell.ownstate.TryHandover(cell.writesDrained, true); handover != nil {
		handover.Release()
		t.Fatal("active statement relinquished schema authority")
	}
	tx.endStatement()
	handover := cell.ownstate.TryHandover(cell.writesDrained, true)
	if handover == nil {
		t.Fatal("parked transaction blocked physical schema handover")
	}
	handover.Release()
	if db.definitionMu.TryLock() {
		db.definitionMu.Unlock()
		t.Fatal("parking released the transaction's local definition")
	}
	tx.readSchema(db, schemaReadDefinitions, nil, nil)
	if handover := cell.ownstate.TryHandover(cell.writesDrained, true); handover != nil {
		handover.Release()
		t.Fatal("resumed statement did not renew MOSI authority")
	}
	tx.endStatement()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if !db.definitionMu.TryLock() {
		t.Fatal("commit retained the local definition")
	}
	db.definitionMu.Unlock()
}

func TestSchemaProjectionFollowsOriginalTransaction(t *testing.T) {
	for _, mode := range []TxMode{TxACID, TxCursorStability} {
		for _, commit := range []bool{false, true} {
			for _, savepoint := range []bool{false, true} {
				t.Run(fmt.Sprintf("mode-%d-commit-%t-savepoint-%t", mode, commit, savepoint), func(t *testing.T) {
					tbl, _ := createDurabilityTestTable(t, "schema-original-projection", 1)
					db := tbl.schema
					tx := NewTxContext(mode)
					defer func() {
						if tx.State == TxActive {
							tx.Rollback()
						}
					}()
					tbl.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(2), scm.NewString("prior-dml")}}, nil, scm.NewNil(), false, nil, tx)
					sp := tx.CreateSavepoint()
					if !tbl.CreateColumn(tx, "added", "INT", nil, []scm.Scmer{scm.NewString("default"), scm.NewInt(7)}) {
						t.Fatal("ADD did not create the original transaction's definition")
					}
					own := ordinaryNativeResultRows(tbl, tx, []string{"id", "payload", "added"})
					wantOwn := [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001"), scm.NewInt(7)}, {scm.NewInt(2), scm.NewString("prior-dml"), scm.NewInt(7)}}
					if !reflect.DeepEqual(own, wantOwn) {
						t.Fatalf("data did not use its effective definition: %v", own)
					}
					if savepoint {
						tx.RollbackToSavepoint(sp)
						if len(tbl.Columns) != 2 {
							t.Fatal("savepoint retained the added RAM declaration")
						}
					}
					if commit {
						if err := tx.Commit(); err != nil {
							t.Fatal(err)
						}
					} else {
						tx.Rollback()
					}
					width, count := 2, 1
					if commit {
						count = 2
						if !savepoint {
							width = 3
						}
					}
					if len(tbl.Columns) != width {
						t.Fatalf("RAM has %d columns, want %d", len(tbl.Columns), width)
					}
					cold := newDatabase()
					cold.Name, cold.persistence, cold.srState = db.Name, db.persistence, COLD
					previous := databases.Set(db.Name, cold)
					defer func() {
						databases.Set(db.Name, previous)
						publishCatalogShards(db.Name, &db.catalog.live)
						cold.closeTransactionLog()
					}()
					cold.ensureLoaded()
					restored := cold.GetTable(tbl.Name)
					if len(restored.Columns) != width {
						t.Fatal("restarted definitions disagree with the completed transaction")
					}
					columns := []string{"id", "payload"}
					if width == 3 {
						columns = append(columns, "added")
					}
					recovered := ordinaryNativeResultRows(restored, nil, columns)
					want := make([][]scm.Scmer, count)
					for i := range want {
						want[i] = wantOwn[i][:width]
					}
					if !reflect.DeepEqual(recovered, want) {
						t.Fatalf("restart recovered mismatched data/schema: %v", recovered)
					}
				})
			}
		}
	}
}

func TestSchemaTransactionSurvivesPhysicalShardGrowth(t *testing.T) {
	previousSize := Settings.ShardSize
	Settings.ShardSize = 2
	defer func() { Settings.ShardSize = previousSize }()
	for _, mode := range []TxMode{TxACID, TxCursorStability} {
		for _, commit := range []bool{false, true} {
			t.Run(fmt.Sprintf("mode-%d-commit-%t", mode, commit), func(t *testing.T) {
				tbl, _ := createDurabilityTestTable(t, "schema-growing-transaction", 1)
				tx := NewTxContext(mode)
				defer func() {
					if tx.State == TxActive {
						tx.Rollback()
					}
					tbl.maintenanceMu.Lock()
					tbl.maintenanceMu.Unlock()
				}()
				tbl.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(2), scm.NewString("before-ddl")}}, nil, scm.NewNil(), false, nil, tx)
				tbl.CreateColumn(tx, "added", "INT", nil, []scm.Scmer{scm.NewString("default"), scm.NewInt(7)})
				tbl.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(3), scm.NewString("after-ddl")}, {scm.NewInt(4), scm.NewString("after-ddl")}}, nil, scm.NewNil(), false, nil, tx)
				if commit {
					if err := tx.Commit(); err != nil {
						t.Fatal(err)
					}
				} else {
					tx.Rollback()
				}
				columns := []string{"id", "payload"}
				want := 1
				if commit {
					columns, want = append(columns, "added"), 4
				}
				check := func(current *table) {
					rows := ordinaryNativeResultRows(current, nil, columns)
					sort.Slice(rows, func(i, j int) bool { return scm.ToInt(rows[i][0]) < scm.ToInt(rows[j][0]) })
					if len(rows) != want || len(current.Columns) != len(columns) {
						t.Fatalf("growth lost the accepted transaction: rows=%v columns=%v", rows, current.Columns)
					}
					for i, row := range rows {
						payload := "after-ddl"
						if i == 0 {
							payload = "row-00000001"
						} else if i == 1 {
							payload = "before-ddl"
						}
						expected := []scm.Scmer{scm.NewInt(int64(i + 1)), scm.NewString(payload)}
						if commit {
							expected = append(expected, scm.NewInt(7))
						}
						if !scm.Equal(scm.NewSlice(row), scm.NewSlice(expected)) {
							t.Fatalf("growth recovered an incorrect value: got=%v want=%v", row, expected)
						}
					}
				}
				check(tbl)
				db := tbl.schema
				cold := newDatabase()
				cold.Name, cold.persistence, cold.srState = db.Name, db.persistence, COLD
				databases.Set(db.Name, cold)
				defer func() {
					databases.Set(db.Name, db)
					publishCatalogShards(db.Name, &db.catalog.live)
					cold.closeTransactionLog()
				}()
				cold.ensureLoaded()
				check(cold.GetTable(tbl.Name))
			})
		}
	}
}

func TestSchemaNamespaceFollowsOriginalTransaction(t *testing.T) {
	for _, mode := range []TxMode{TxACID, TxCursorStability} {
		for _, commit := range []bool{false, true} {
			for _, savepoint := range []bool{false, true} {
				for _, drop := range []bool{false, true} {
					t.Run(fmt.Sprintf("mode-%d-commit-%t-savepoint-%t-drop-%t", mode, commit, savepoint, drop), func(t *testing.T) {
						tbl, _ := createDurabilityTestTable(t, "schema-namespace-transaction", 1)
						db, original := tbl.schema, tbl.Name
						tx := NewTxContext(mode)
						defer func() {
							if tx.State == TxActive {
								tx.Rollback()
							}
						}()
						tbl.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(2), scm.NewString("before-ddl")}}, nil, scm.NewNil(), false, nil, tx)
						sp := tx.CreateSavepoint()
						if drop {
							DropTable(tx, db.Name, original, false)
						} else {
							RenameTable(tbl, "renamed", false, tbl.RuntimeIdentity, tx)
						}
						if db.GetTable(original) != nil {
							t.Fatal("original name still resolves inside the schema transaction")
						}
						if savepoint {
							tx.RollbackToSavepoint(sp)
						}
						if commit {
							if err := tx.Commit(); err != nil {
								t.Fatal(err)
							}
						} else {
							tx.Rollback()
						}
						wantName := original
						if commit && !savepoint {
							wantName = "renamed"
							if drop {
								wantName = ""
							}
						}
						cold := newDatabase()
						cold.Name, cold.persistence, cold.srState = db.Name, db.persistence, COLD
						previous := databases.Set(db.Name, cold)
						defer func() {
							databases.Set(db.Name, previous)
							publishCatalogShards(db.Name, &db.catalog.live)
							cold.closeTransactionLog()
						}()
						cold.ensureLoaded()
						for _, current := range []*database{db, cold} {
							for _, name := range []string{original, "renamed"} {
								relation := current.GetTable(name)
								if name != wantName {
									if relation != nil {
										t.Fatalf("unexpected relation %s after transaction/restart", name)
									}
									continue
								}
								if relation == nil {
									t.Fatalf("missing admitted relation %s after transaction/restart", name)
								}
								_, rows := catalogShardRecords(nil, relation.ActiveShards()[0], []string{"id", "payload"}, nil)
								want := [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001")}}
								if commit {
									want = append(want, []scm.Scmer{scm.NewInt(2), scm.NewString("before-ddl")})
								}
								if !reflect.DeepEqual(rows, want) {
									t.Fatalf("data/schema decision mismatch: %v", rows)
								}
							}
						}
					})
				}
			}
		}
	}
}

func TestSchemaEngineFollowsOriginalTransaction(t *testing.T) {
	equalRows := func(a, b [][]scm.Scmer) bool {
		if len(a) != len(b) {
			return false
		}
		for i := range a {
			if !scm.Equal(scm.NewSlice(a[i]), scm.NewSlice(b[i])) {
				return false
			}
		}
		return true
	}
	for _, change := range [][2]PersistencyMode{{Safe, Memory}, {Memory, Safe}, {Sloppy, Safe}, {Safe, Logged}} {
		for _, mode := range []TxMode{TxACID, TxCursorStability} {
			for _, commit := range []bool{false, true} {
				t.Run(fmt.Sprintf("engine-%d-%d-tx-%d-commit-%t", change[0], change[1], mode, commit), func(t *testing.T) {
					tbl, _ := createDurabilityTestTable(t, "schema-engine-original-transaction", 1)
					tbl.ChangeEngine(nil, change[0])
					tx := NewTxContext(mode)
					defer func() {
						if tx.State == TxActive {
							tx.Rollback()
						}
					}()
					tbl.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(2), scm.NewString("prior-dml")}}, nil, scm.NewNil(), false, nil, tx)
					tbl.ChangeEngine(tx, change[1])
					if commit {
						if err := tx.Commit(); err != nil {
							t.Fatal(err)
						}
					} else {
						tx.Rollback()
					}
					wantMode, count := change[0], 1
					if commit {
						wantMode, count = change[1], 2
					}
					_, live := catalogShardRecords(nil, tbl.ActiveShards()[0], []string{"id", "payload"}, nil)
					want := [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001")}}
					if commit {
						want = append(want, []scm.Scmer{scm.NewInt(2), scm.NewString("prior-dml")})
					}
					if tbl.PersistencyMode != wantMode || !equalRows(live, want) {
						t.Fatalf("engine/data rollback disagreement: %v/%v, want %v/%v", tbl.PersistencyMode, live, wantMode, want)
					}
					db := tbl.schema
					cold := newDatabase()
					cold.Name, cold.persistence, cold.srState = db.Name, db.persistence, COLD
					previous := databases.Set(db.Name, cold)
					defer func() {
						databases.Set(db.Name, previous)
						publishCatalogShards(db.Name, &db.catalog.live)
						cold.closeTransactionLog()
					}()
					cold.ensureLoaded()
					restored := cold.GetTable(tbl.Name)
					_, rows := catalogShardRecords(nil, restored.ActiveShards()[0], []string{"id", "payload"}, nil)
					if wantMode != Safe && wantMode != Logged {
						count, want = 0, nil
					}
					if restored.PersistencyMode != wantMode || len(rows) != count || count != 0 && !equalRows(rows, want) {
						t.Fatalf("restarted engine/data disagreement: %v/%v, want %v/%v", restored.PersistencyMode, rows, wantMode, want)
					}
				})
			}
		}
	}
}

type catalogDecisionFailureLog struct {
	PersistenceLogfile
	flush bool
}

func (log *catalogDecisionFailureLog) Write(entry any) {
	if !log.flush {
		panic(&PersistenceFailure{Backend: "test", Operation: "decision.write", Err: fmt.Errorf("injected decision failure")})
	}
	log.PersistenceLogfile.Write(entry)
}

func (log *catalogDecisionFailureLog) Flush(durable bool) {
	if log.flush {
		panic(&PersistenceFailure{Backend: "test", Operation: "wal.flush", Err: fmt.Errorf("injected WAL failure")})
	}
	log.PersistenceLogfile.Flush(durable)
}

func TestSchemaAndDataUseOneCrossDatabaseDecision(t *testing.T) {
	for _, mode := range []TxMode{TxACID, TxCursorStability} {
		for _, failure := range []string{"none", "before-decision", "after-decision"} {
			t.Run(fmt.Sprintf("mode-%d-%s", mode, failure), func(t *testing.T) {
				first, _ := createDurabilityTestTable(t, "schema-decision-first", 1)
				CreateDatabase("schema-decision-second", false)
				second, _ := CreateTable(nil, "schema-decision-second", "items", Safe, false)
				second.CreateColumn(nil, "id", "INT", nil, nil)
				secondDB := second.schema
				defer func() {
					secondDB.closeTransactionLog()
					databases.Remove(secondDB.Name)
					publishCatalogShards(secondDB.Name, nil)
				}()
				tx := NewTxContext(mode)
				defer func() {
					if tx.State == TxActive {
						tx.Rollback()
					}
				}()
				first.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(2), scm.NewString("prior-dml")}}, nil, scm.NewNil(), false, nil, tx)
				second.Insert([]string{"id"}, [][]scm.Scmer{{scm.NewInt(7)}}, nil, scm.NewNil(), false, nil, tx)
				first.CreateColumn(tx, "added", "INT", nil, []scm.Scmer{scm.NewString("default"), scm.NewInt(9)})
				if failure == "before-decision" {
					shard := second.ActiveShards()[0]
					original := shard.logfile
					shard.logfile = &catalogDecisionFailureLog{PersistenceLogfile: original, flush: true}
					defer func() { shard.logfile = original }()
				}
				if failure == "after-decision" {
					secondDB.initializeTransactionLog()
					original := secondDB.transactionLog
					secondDB.transactionLog = &catalogDecisionFailureLog{PersistenceLogfile: original}
					defer func() { secondDB.transactionLog = original }()
				}
				err := tx.Commit()
				accepted := failure != "before-decision"
				if failure == "none" && err != nil || failure != "none" && err == nil {
					t.Fatalf("commit result for %s: %v", failure, err)
				}
				if commitOutcomeUnknown(err) != (failure == "after-decision") {
					t.Fatalf("incorrect native decision certainty: %v", err)
				}
				for _, original := range []*database{first.schema, secondDB} {
					cold := newDatabase()
					cold.Name, cold.persistence, cold.srState = original.Name, original.persistence, COLD
					databases.Set(original.Name, cold)
					func() {
						defer func() {
							databases.Set(original.Name, original)
							publishCatalogShards(original.Name, &original.catalog.live)
							cold.closeTransactionLog()
						}()
						cold.ensureLoaded()
						relation := cold.GetTable("items")
						columns, count := []string{"id"}, 0
						if original == first.schema {
							columns, count = []string{"id", "payload"}, 1
							if accepted {
								columns = append(columns, "added")
							}
						}
						if accepted {
							count++
						}
						_, rows := catalogShardRecords(nil, relation.ActiveShards()[0], columns, nil)
						if len(rows) != count || len(relation.Columns) != len(columns) {
							t.Fatalf("%s recovered rows/columns %v/%d; want %d/%d", original.Name, rows, len(relation.Columns), count, len(columns))
						}
						if accepted && original == first.schema && (rows[1][0].Int() != 2 || rows[1][1].String() != "prior-dml" || rows[0][2].Int() != 9 || rows[1][2].Int() != 9) {
							t.Fatalf("native data and column recovery disagreed: %v", rows)
						}
						if accepted && original == secondDB && rows[0][0].Int() != 7 {
							t.Fatalf("other participant lost the shared decision: %v", rows)
						}
					}()
				}
			})
		}
	}
}

func TestCatalogStableNativeIdentity(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "catalog-native-identity", 1)
	db := tbl.schema
	identity := tbl.NativeIdentity(nil, schemaReadDefinitions, nil)
	if identity.IsNil() {
		t.Fatal("new relation lacks its durable incarnation")
	}
	if _, err := uuid.Parse(identity.String()); err != nil {
		t.Fatal(err)
	}
	tx := NewTxContext(TxACID)
	RenameTable(tbl, "renamed", false, tbl.RuntimeIdentity, tx)
	if !scm.Equal(tbl.NativeIdentity(tx, schemaReadDefinitions, nil), identity) {
		t.Fatal("transactional rename changed the native incarnation")
	}
	tx.Rollback()
	if !scm.Equal(tbl.NativeIdentity(nil, schemaReadDefinitions, nil), identity) {
		t.Fatal("rollback changed the native incarnation")
	}
	RebuildTable(tbl, true, false, nil)
	if !scm.Equal(tbl.NativeIdentity(nil, schemaReadDefinitions, nil), identity) {
		t.Fatal("physical shard rebuild changed the native incarnation")
	}
	cold := newDatabase()
	cold.Name, cold.persistence, cold.srState = db.Name, db.persistence, COLD
	databases.Set(db.Name, cold)
	defer func() {
		databases.Set(db.Name, db)
		publishCatalogShards(db.Name, &db.catalog.live)
		cold.closeTransactionLog()
	}()
	cold.ensureLoaded()
	loaded := cold.GetTable(tbl.Name)
	if !scm.Equal(loaded.NativeIdentity(nil, schemaReadDefinitions, nil), identity) {
		t.Fatal("restart changed the native incarnation")
	}
	DropTable(nil, cold.Name, loaded.Name, false)
	func() {
		defer func() {
			if recover() == nil {
				t.Error("dropped handle supplied an authoritative identity")
			}
		}()
		loaded.NativeIdentity(nil, schemaReadDefinitions, nil)
	}()
	replacement, _ := CreateTable(nil, cold.Name, loaded.Name, Safe, false)
	if value := replacement.NativeIdentity(nil, schemaReadDefinitions, nil); value.IsNil() || scm.Equal(value, identity) {
		t.Fatal("replacement reused its predecessor's incarnation")
	}
}

func TestPersistedNativeTableAddressesSurviveCatalogMigration(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "catalog-predecessor-address", 1)
	db := tbl.schema
	incarnation := uuid.NewString()
	legacy, err := db.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	var document map[string]json.RawMessage
	if err := json.Unmarshal(legacy, &document); err != nil {
		t.Fatal(err)
	}
	document["incarnation"], _ = json.Marshal(incarnation)
	legacy, _ = json.Marshal(document)
	db.persistence.WriteSchema(legacy)
	cold := newDatabase()
	cold.Name, cold.persistence, cold.srState = db.Name, db.persistence, COLD
	databases.Set(db.Name, cold)
	defer func() {
		databases.Set(db.Name, db)
		publishCatalogShards(db.Name, &db.catalog.live)
		cold.closeTransactionLog()
	}()
	cold.ensureLoaded()
	address := scm.NewSlice([]scm.Scmer{scm.NewString("native-table-v1"), scm.NewString(incarnation), scm.NewString(tbl.RuntimeIdentity), scm.NewString(tbl.Name)})
	resolve := func() *table {
		return TableFromScmer(callBuiltin(t, "table", scm.NewString(db.Name), scm.NewBool(false), address, scm.NewBool(false), scm.NewNil()))
	}
	loaded := resolve()
	if loaded.RuntimeIdentity != tbl.RuntimeIdentity || cold.Incarnation != incarnation {
		t.Fatal("legacy import lost its generation identities")
	}
	RenameTable(loaded, "renamed", false, loaded.RuntimeIdentity, nil)
	if resolve() != loaded {
		t.Fatal("rename retargeted the persisted generation address")
	}
	cold.save(nil, nil)
	var exported catalogDocument
	if err := json.Unmarshal(cold.persistence.ReadSchema(), &exported); err != nil || exported.Incarnation != incarnation {
		t.Fatal("catalog export lost the predecessor database incarnation", err)
	}
	restored := newDatabase()
	restored.Name, restored.persistence, restored.srState = cold.Name, cold.persistence, COLD
	databases.Set(db.Name, restored)
	defer restored.closeTransactionLog()
	restored.ensureLoaded()
	if restored.Incarnation != incarnation || resolve().RuntimeIdentity != tbl.RuntimeIdentity {
		t.Fatal("catalog restart lost the persisted address")
	}
	DropTable(nil, db.Name, "renamed", false)
	CreateTable(nil, db.Name, tbl.Name, Safe, false)
	func() {
		defer func() {
			if recover() == nil {
				t.Error("stale generation address resolved a replacement table")
			}
		}()
		resolve()
	}()
}

func TestCatalogVersionFourUpgradesMissingDatabaseIncarnation(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "catalog-v4-incarnation", 1)
	db := tbl.schema
	db.save(nil, nil)
	root := catalogPredecessorPhysicalFixture(t, db, 4)
	previous := root.Shards["databases"]
	cold := newDatabase()
	cold.Name, cold.persistence, cold.srState = db.Name, db.persistence, COLD
	databases.Set(db.Name, cold)
	defer func() {
		databases.Set(db.Name, db)
		publishCatalogShards(db.Name, &db.catalog.live)
		cold.closeTransactionLog()
	}()
	cold.ensureLoaded()
	if cold.Incarnation != "" {
		t.Fatal("v4 reader invented a missing database incarnation")
	}
	cold.save(nil, nil)
	upgraded := readCatalogRoot(cold.persistence.ReadSchema())
	if upgraded.Version != catalogFormatVersion || upgraded.Shards["databases"] == previous {
		t.Fatal("v5 root reused a database base without its incarnation column")
	}
}

func TestCatalogVersionTwoUpgradesMissingNativeIdentity(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "catalog-v2-native-identity", 1)
	db := tbl.schema
	db.save(nil, nil) // the predecessor fixture has no format-3 mutation WAL
	root := catalogPredecessorPhysicalFixture(t, db, 2)
	previous := root.Shards["tables"]
	cold := newDatabase()
	cold.Name, cold.persistence, cold.srState = db.Name, db.persistence, COLD
	databases.Set(db.Name, cold)
	defer func() {
		databases.Set(db.Name, db)
		publishCatalogShards(db.Name, &db.catalog.live)
		cold.closeTransactionLog()
	}()
	cold.ensureLoaded()
	if !cold.GetTable(tbl.Name).NativeIdentity(nil, schemaReadDefinitions, nil).IsNil() {
		t.Fatal("legacy catalog fabricated an incarnation or used the legacy JSON identity")
	}
	cold.save(nil, nil)
	upgraded := readCatalogRoot(cold.persistence.ReadSchema())
	if upgraded.Version != catalogFormatVersion || upgraded.Shards["tables"] == previous {
		t.Fatal("v3 root reused a base without the introduced native column")
	}
	restored := newDatabase()
	restored.Name, restored.persistence, restored.srState = cold.Name, cold.persistence, COLD
	databases.Set(db.Name, restored)
	defer restored.closeTransactionLog()
	restored.ensureLoaded()
	if !restored.GetTable(tbl.Name).NativeIdentity(nil, schemaReadDefinitions, nil).IsNil() {
		t.Fatal("rewriting a legacy declaration assigned an invented identity")
	}
}

func TestCatalogDoesNotFallbackToLegacyAfterMissingShardColumn(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "catalog-missing-column", 0)
	db := tbl.schema
	root := readCatalogRoot(db.persistence.ReadSchema())
	id := root.Shards["tables"]
	backend := catalogBackendDatabase().persistence
	reader := backend.ReadColumn(id, "schema_name")
	contents, err := io.ReadAll(reader)
	reader.Close()
	if err != nil {
		t.Fatal(err)
	}
	backend.RemoveColumn(id, "schema_name")
	defer func() {
		writer := backend.WriteColumn(id, "schema_name")
		writer.Write(contents)
		writer.Close()
	}()
	cold := newDatabase()
	cold.Name, cold.persistence, cold.srState = db.Name, db.persistence, COLD
	defer cold.closeTransactionLog()
	defer func() {
		if recover() == nil {
			t.Fatal("missing authoritative catalog silently fell back to schema.json")
		}
	}()
	cold.ensureLoaded()
}

// Version 1 catalog roots used each tenant's backend. Reading those roots
// must not accidentally resolve their UUIDs on the new system backend.
func TestCatalogReadsTenantBackendRoot(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "catalog-v1-root", 1)
	db := tbl.schema
	root := catalogTenantBackendPredecessorFixture(t, db)
	// A disagreeing compatibility document makes accidental fallback visible.
	db.persistence.WriteSchema(attachCatalogRoot([]byte(`{"name":"`+db.Name+`","tables":{}}`), root))
	restored := newDatabase()
	restored.Name, restored.persistence, restored.srState = db.Name, db.persistence, COLD
	// This phase tests an actual cold boot and durable root rewrite, not a
	// private snapshot decoder. Publish its exact checkpoint owner explicitly,
	// as in the adjacent V2/V4 boot tests; restore both namespace and routing.
	databases.Set(db.Name, restored)
	defer func() {
		databases.Set(db.Name, db)
		publishCatalogShards(db.Name, &db.catalog.live)
		restored.closeTransactionLog()
	}()
	restored.ensureLoaded()
	if restored.tables.Get(tbl.Name) == nil {
		t.Fatal("tenant-backend catalog was not loaded")
	}
	restored.save(nil, nil)
	rewritten := readCatalogRoot(db.persistence.ReadSchema())
	if rewritten == nil || rewritten.Version != catalogFormatVersion {
		t.Fatal("legacy catalog root was not upgraded on save")
	}
}

func TestCatalogMaterializationPreservesTriggerBeforeTargetBinding(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "catalog-trigger-binding", 0)
	called := false
	trigger := TriggerDescription{Name: ".prejoin:catalog-test", Timing: AfterInsert, Hidden: true,
		Func: scm.NewFunc(func(...scm.Scmer) scm.Scmer { called = true; return scm.NewNil() })}
	tbl.AddTrigger(trigger)
	tbl.schema.schemalock.Lock()
	tbl.schema.saveLockedAndUnlock(nil, schemaSaveFsync, tbl)
	tbl.mu.Lock()
	restored := tbl.Triggers[0]
	tbl.mu.Unlock()
	if restored.Acquire != nil || restored.needsRegeneration {
		t.Fatal("materialization replaced a live trigger with a cold recovery stub")
	}
	scm.Apply(restored.Func)
	if !called {
		t.Fatal("materialization lost the live compiled callback")
	}
}

func TestCatalogPeerPublicationInitializesColdForeignAnchor(t *testing.T) {
	tbl, engine := createDurabilityTestTable(t, "catalog-peer-publication", 0)
	r := replicaRecoveryFixture()
	r.cluster = &nodeCluster{manager: r, self: clusterMember{ID: r.id}}
	tbl.schema.save(nil, nil)
	accepted := r.schemaTransferData(tbl.schema)
	anchor := stripCatalogRoot(engine.ReadSchema())
	// A shared tenant anchor may have been checkpointed by another node.
	// Its system-backend generations are intentionally absent on this node.
	root := &catalogRoot{Version: catalogFormatVersion, Shards: make(map[string]string)}
	for _, relation := range catalogRelations {
		root.Shards[relation.name] = uuid.NewString()
	}
	engine.WriteSchema(attachCatalogRoot(anchor, root))
	cold := newDatabase()
	cold.Name, cold.persistence, cold.srState = tbl.schema.Name, engine, COLD
	databases.Set(cold.Name, cold)
	defer databases.Set(tbl.schema.Name, tbl.schema)
	if err := r.installSchema(uuid.NewString(), cold.Name, engine, accepted, false); err != nil {
		t.Fatal(err)
	}
	if cold.GetTable(tbl.Name) == nil {
		t.Fatal("accepted peer schema did not initialize the cold database")
	}
	cold.schemalock.Lock()
	rows := cold.catalogRowsLocked(nil)
	cold.schemalock.Unlock()
	if len(rows[catalogTables]) == 0 {
		t.Fatal("peer publication did not establish canonical catalog rows")
	}
}

func TestCatalogMosiReadUsesPublishedNativeGeneration(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "catalog-native-mosi", 0)
	db := tbl.schema
	db.schemalock.Lock()
	rows := db.catalogRowsLocked(nil)
	db.schemalock.Unlock()
	source := db.catalog.live[catalogColumns]
	nameIndex := -1
	for i, field := range catalogRelations[catalogColumns].columns() {
		if field.column == "storage_name" {
			nameIndex = i
			break
		}
	}
	if nameIndex < 0 {
		t.Fatal("catalog column name field missing")
	}
	catalogTestSetColumnName(rows[catalogColumns][0], "from-peer")
	received := newCatalogShard(db, catalogColumns, rows[catalogColumns])
	received.uuid = source.uuid
	received.catalogPrivate.Store(false)
	received.catalogHome = catalogBackendDatabase()
	r := replicaRecoveryFixture()
	cell := r.declareShard(source, r.id, true)
	if resource := *cell.resource.Load(); resource.Database != db.Name || resource.Table != catalogResourcePrefix+"columns" {
		t.Fatalf("catalog shard was registered outside its logical database: %+v", resource)
	}
	if source.home().Name != "system" {
		t.Fatal("catalog storage moved out of the system backend")
	}
	if err := r.replaceShard(source.replicationResource(), source, received); err != nil {
		t.Fatal(err)
	}
	cell.current.Store(received)
	old := replication.Swap(r)
	defer replication.Store(old)
	_, visible := catalogShardRecords(nil, source, catalogRelationColumns(catalogColumns), nil)
	if len(visible) == 0 || visible[0][nameIndex].String() != "from-peer" {
		t.Fatalf("native catalog scan ignored MOSI generation: private=%v owner=%q manager=%v current=%p wanted=%p visible=%v", source.catalogPrivate.Load(), source.catalogOwner, source.replicationManager() != nil, cell.current.Load(), received, visible)
	}
}

func TestCatalogCheckpointPreservesNativeAuthority(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "catalog-native-checkpoint", 0)
	db := tbl.schema
	r := replicaRecoveryFixture()
	r.schemaShards(db, r.id, true)
	old := replication.Swap(r)
	defer replication.Store(old)
	previous := db.catalog.live[catalogColumns]
	cell := r.shardCell(previous)
	resource := previous.replicationResource()
	historical := append([]byte(nil), db.persistence.ReadSchema()...)
	tbl.CreateColumn(nil, "added", "INT", nil, nil)
	db.save(nil, nil) // explicitly compact the accepted catalog WAL
	current := db.catalog.live[catalogColumns]
	if previous.uuid == current.uuid {
		t.Fatal("checkpoint did not create a new catalog generation")
	}
	if r.resourceCell(current.replicationResource()) != cell.resolved() || cell.resolved().current.Load() != current {
		t.Fatal("checkpoint detached the native shard authority")
	}
	if r.canonicalResource(resource) != current.replicationResource() {
		t.Fatal("old catalog UUID did not forward to its checkpoint")
	}
	root := readCatalogRoot(db.persistence.ReadSchema())
	if root.Forwards[previous.uuid.String()] != current.uuid.String() {
		t.Fatal("checkpoint did not persist the native UUID forwarding edge")
	}
	_, visible := catalogShardRecords(nil, previous, catalogRelationColumns(catalogColumns), nil)
	if len(visible) != len(tbl.Columns) {
		t.Fatal("old catalog stub did not read the new definition")
	}
	cold := newDatabase()
	cold.Name, cold.persistence, cold.srState = db.Name, db.persistence, COLD
	read := cold.bootstrapCatalog(nil, historical)
	defer read.Close()
	if installed := cell.resolved().publishedShard(); installed != current || cold.catalog.live[catalogColumns] != current {
		t.Fatal("historical root republished a predecessor over the acquired catalog generation")
	}
}

type catalogNamespaceBarrier struct {
	PersistenceEngine
	before func()
	calls  int
}

func (engine *catalogNamespaceBarrier) SyncNamespace() {
	engine.calls++
	engine.before()
	engine.PersistenceEngine.SyncNamespace()
}

func TestCatalogNamespaceDurabilityPrecedesTenantRoot(t *testing.T) {
	tbl, engine := createDurabilityTestTable(t, "catalog-system-namespace-durability", 0)
	db, home := tbl.schema, catalogBackendDatabase()
	db.save(nil, nil) // the completed bases have not opened their first WAL yet
	previous := append([]byte(nil), engine.ReadSchema()...)
	physical := home.persistence
	counting := &countingSchemaWritePersistence{PersistenceEngine: engine}
	db.persistence = counting
	defer func() { db.persistence = engine }()
	failure := "injected catalog namespace sync failure"
	barrier := &catalogNamespaceBarrier{PersistenceEngine: physical}
	barrier.before = func() {
		if counting.calls.Load() != 0 || string(engine.ReadSchema()) != string(previous) {
			t.Error("tenant root published before the system namespace durability barrier")
		}
		panic(failure)
	}
	home.persistence = barrier
	defer func() { home.persistence = physical }()
	priorRetired := make(map[string]bool, len(tbl.DroppedColumns))
	for name := range tbl.DroppedColumns {
		priorRetired[name] = true
	}
	func() {
		defer func() {
			if got := nativeFailureOriginalValue(recover()); got != failure {
				t.Errorf("namespace barrier failure was not propagated: %v", got)
			}
		}()
		tbl.CreateColumn(nil, "after_barrier", "INT", nil, nil)
	}()
	if barrier.calls != 1 || counting.calls.Load() != 0 || string(engine.ReadSchema()) != string(previous) {
		t.Fatal("failed system namespace sync replaced the recoverable tenant root")
	}
	if len(tbl.Columns) != 2 {
		t.Fatal("failed namespace admission retained the rejected RAM declaration")
	}
	_, rejected := catalogShardRecords(nil, db.catalog.live[catalogColumns], catalogRelationColumns(catalogColumns), []string{tbl.Name})
	if len(rejected) != 2 {
		t.Fatal("failed namespace admission retained the rejected catalog declaration")
	}
	abandoned := ""
	for name := range tbl.DroppedColumns {
		if !priorRetired[name] {
			if abandoned != "" {
				t.Fatal("one refused ADD retired multiple physical names")
			}
			abandoned = name
		}
	}
	if abandoned == "" {
		t.Fatal("failed ADD did not retain its abandoned physical identity")
	}
	barrier.before = func() {
		if counting.calls.Load() != 0 {
			t.Error("retry published its root before syncing the system namespace")
		}
	}
	tbl.CreateColumn(nil, "after_barrier", "INT", nil, nil)
	// First-use SAFE WALs for the table and column bases need namespace
	// barriers, including retrying the failed table-WAL namespace admission.
	if barrier.calls != 3 || counting.calls.Load() != 1 {
		t.Fatalf("retry did not durably order the native namespace before its tenant root: barriers=%d roots=%d", barrier.calls, counting.calls.Load())
	}
	acceptedStorage := ""
	for _, column := range tbl.Columns {
		if column.displayName() == "after_barrier" {
			if acceptedStorage != "" || column.Name == abandoned || tbl.DroppedColumns[column.Name] {
				t.Fatal("retry reused an abandoned physical identity or duplicated its logical column")
			}
			acceptedStorage = column.Name
		}
	}
	if acceptedStorage == "" || !tbl.DroppedColumns[abandoned] {
		t.Fatal("retry lost its fresh logical/physical identity or abandoned tombstone")
	}
	var accepted database
	if err := json.Unmarshal(engine.ReadSchema(), &accepted); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, column := range accepted.tables.Get(tbl.Name).Columns {
		if column.displayName() == "after_barrier" {
			if found || column.Name != acceptedStorage || column.Name == abandoned {
				t.Fatal("durable retry did not preserve its exact fresh physical identity")
			}
			found = true
		}
	}
	if !found {
		t.Fatal("retry omitted the accepted native column declaration")
	}
}

func TestCatalogPublicationPreservesConcurrentCheckpointIdentity(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "catalog-publication-identity", 0)
	db := tbl.schema
	r := replicaRecoveryFixture()
	rows := db.catalogRowsLocked(nil)
	shard := buildDiskShard(db, catalogColumns, rows[catalogColumns], true)
	resource, home := shard.replicationResource(), shard.home()
	started, done := make(chan struct{}), make(chan bool, 1)
	go func() {
		close(started)
		consistent := true
		for range 10000 {
			consistent = consistent && shard.replicationResource() == resource && shard.home() == home
			_ = shard.replicationManager()
		}
		done <- consistent
	}()
	<-started
	for range 32 {
		if err := r.replaceCatalogShard(resource, nil, shard); err != nil {
			t.Fatal(err)
		}
	}
	if !<-done || shard.catalogPrivate.Load() {
		t.Fatal("native publication changed checkpoint identity or retained private authority")
	}
}

func TestCatalogCheckpointDoesNotReactivateHistoricalUUID(t *testing.T) {
	tbl, engine := createDurabilityTestTable(t, "catalog-historical-checkpoint-uuid", 0)
	db := tbl.schema
	r := replicaRecoveryFixture()
	r.schemaShards(db, r.id, true)
	r.resourceCell(mosiResource{Database: db.Name}).ownstate.Initialize(mosi.M)
	previous := replication.Swap(r)
	defer replication.Store(previous)
	rows := db.catalogRowsLocked(nil)
	initial := db.catalog.live[catalogColumns]
	cell := r.shardCell(initial)
	// A handover can advance immutable storage while retaining exactly the
	// same declarations. The last durable root still names its predecessor.
	successor := buildDiskShard(db, catalogColumns, rows[catalogColumns], true)
	if err := r.replaceCatalogShard(initial.replicationResource(), initial, successor); err != nil {
		t.Fatal(err)
	}
	db.save(nil, nil)
	current := cell.resolved().current.Load()
	canonical := r.canonicalResource(initial.replicationResource())
	if current.uuid.String() != canonical.Shard {
		t.Fatalf("checkpoint reused historical payload %s under newer authority %s", current.uuid, canonical.Shard)
	}
	root := readCatalogRoot(engine.ReadSchema())
	if root.Shards[catalogRelations[catalogColumns].name] != current.uuid.String() {
		t.Fatal("durable root and native current publication disagree")
	}
	_, visible := catalogShardRecords(nil, current, catalogRelationColumns(catalogColumns), nil)
	if catalogFingerprint(catalogColumns, visible) != catalogFingerprint(catalogColumns, rows[catalogColumns]) {
		t.Fatal("checkpoint changed equal declarations while advancing immutable identity")
	}
}

func TestCatalogCheckpointCannotReplaceReceivedGenerationDuringIO(t *testing.T) {
	tbl, engine := createDurabilityTestTable(t, "catalog-received-during-checkpoint", 0)
	db := tbl.schema
	r := replicaRecoveryFixture()
	r.schemaShards(db, r.id, true)
	r.resourceCell(mosiResource{Database: db.Name}).ownstate.Initialize(mosi.M)
	previous := replication.Swap(r)
	defer replication.Store(previous)
	blocking := &blockingSchemaWritePersistence{PersistenceEngine: engine, entered: make(chan struct{}), release: make(chan struct{})}
	db.persistence = blocking
	defer func() { db.persistence = engine }()
	rows := db.catalogRowsLocked(nil)
	catalogTestSetColumnName(rows[catalogColumns][0], "checkpoint_definition")
	db.schemalock.Lock()
	db.editCatalogLocked(nil, &rows, 1<<catalogColumns, nil, catalogReplace)
	done := make(chan struct{})
	go func() {
		defer close(done)
		db.commitSchemaLocked(nil, true, true, db.schemalock.Unlock)
	}()
	defer func() {
		select {
		case <-blocking.release:
		default:
			close(blocking.release)
		}
		<-done
	}()
	<-blocking.entered
	catalogTestSetColumnName(rows[catalogColumns][0], "received_definition")
	received := buildDiskShard(db, catalogColumns, rows[catalogColumns], true)
	live := db.catalog.live[catalogColumns]
	cell := r.shardCell(live)
	if err := r.replaceCatalogShard(live.replicationResource(), live, received); err != nil {
		t.Fatal(err)
	}
	close(blocking.release)
	<-done
	if cell.resolved().current.Load() != received {
		t.Fatal("checkpoint I/O completion replaced the newer received native generation")
	}
	root := readCatalogRoot(engine.ReadSchema())
	snapshot := received.replicationResource()
	snapshot.Shard = root.Shards[catalogRelations[catalogColumns].name]
	if r.canonicalResource(snapshot) != received.replicationResource() {
		t.Fatal("durable historical checkpoint did not resolve to the current native authority")
	}
}

func TestCatalogCheckpointDoesNotPublishDuringNativeHandover(t *testing.T) {
	tbl, engine := createDurabilityTestTable(t, "catalog-checkpoint-during-handover", 0)
	db := tbl.schema
	r := replicaRecoveryFixture()
	r.schemaShards(db, r.id, true)
	r.resourceCell(mosiResource{Database: db.Name}).ownstate.Initialize(mosi.M)
	previous := replication.Swap(r)
	defer replication.Store(previous)
	rows := db.catalogRowsLocked(nil)
	catalogTestSetColumnName(rows[catalogColumns][0], "checkpoint_definition")
	db.schemalock.Lock()
	db.editCatalogLocked(nil, &rows, 1<<catalogColumns, nil, catalogReplace)
	live := db.catalog.live[catalogColumns]
	cell := r.shardCell(live)
	handover, err := cell.ownstate.BeginHandover(context.Background(), cell.drainWrites, true)
	if err != nil {
		db.schemalock.Unlock()
		t.Fatal(err)
	}
	defer handover.Release()
	db.commitSchemaLocked(nil, true, true, db.schemalock.Unlock)
	if cell.resolved().current.Load() != live {
		t.Fatal("checkpoint changed the UUID/payload binding of an active native handover")
	}
	root := readCatalogRoot(engine.ReadSchema())
	if root.Shards[catalogRelations[catalogColumns].name] == live.uuid.String() {
		t.Fatal("fixture did not persist a distinct checkpoint generation")
	}
	transfer, err := r.captureResource(live.replicationResource(), live.uuid.String())
	if err != nil {
		t.Fatal(err)
	}
	defer transfer.release()
	for _, route := range transfer.routes {
		if route.To.Shard != transfer.content {
			t.Fatal("checkpoint changed advertised UUID routes away from the bound handover content")
		}
	}
}

func TestCatalogScopedEditsPreserveUnrelatedDefinitions(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "catalog-scoped-edits", 0)
	db := tbl.schema
	other, _ := CreateTable(nil, db.Name, "unrelated", Safe, false)
	other.CreateColumn(nil, "kept", "TEXT", nil, []scm.Scmer{scm.NewString("default"), scm.NewString("unchanged <&> Gröẞe")})
	read := func() []string {
		var keys []string
		for i := catalogTables; i < catalogProcedures; i++ {
			_, rows := catalogShardRecords(nil, db.catalog.live[i], catalogRelationColumns(i), []string{other.Name})
			for _, row := range rows {
				keys = append(keys, catalogRowKey(catalogRelations[i].columns(), row))
			}
		}
		sort.Strings(keys)
		return keys
	}
	before := read()
	tbl.AlterColumn(nil, "payload", "comment", scm.NewString("changed"))
	tbl.CreateColumn(nil, "temporary", "INT", nil, nil)
	tbl.DropColumn(nil, "temporary", scm.NewNil(), nil)
	if after := read(); len(before) == 0 || !reflect.DeepEqual(before, after) {
		t.Fatal("scoped catalog edits changed another table's authoritative rows")
	}
	_, rows := catalogShardRecords(nil, db.catalog.live[catalogColumns], catalogRelationColumns(catalogColumns), []string{tbl.Name})
	if len(rows) != 2 {
		t.Fatalf("scoped add/drop left %d columns, want 2", len(rows))
	}
}

func TestCatalogWalSurvivesRestartAndDecisionCompaction(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "catalog-wal-decision-compaction", 1)
	db := tbl.schema
	db.save(nil, nil)
	base := db.catalog.live[catalogColumns].uuid
	_, expected := catalogShardRecords(nil, tbl.ActiveShards()[0], []string{"id", "payload"}, nil)
	tbl.AlterColumn(nil, "payload", "comment", scm.NewString("durable catalog WAL"))
	if db.catalog.live[catalogColumns].uuid != base {
		t.Fatal("one metadata edit recompressed its complete catalog base")
	}
	checkCold := func() {
		t.Helper()
		cold := newDatabase()
		cold.Name, cold.persistence, cold.srState = db.Name, db.persistence, COLD
		databases.Set(db.Name, cold)
		defer func() {
			databases.Set(db.Name, db)
			publishCatalogShards(db.Name, &db.catalog.live)
			cold.closeTransactionLog()
		}()
		func() {
			// Metadata guards may read the published scalar while cold loading
			// replays catalog WAL. Their snapshots must remain immutable.
			started, stop := make(chan struct{}), make(chan struct{})
			done := make(chan uint64, 1)
			go func() {
				var observed uint64
				close(started)
				for {
					select {
					case <-stop:
						done <- observed
						return
					default:
						if revision := cold.catalog.revision.Load(); revision != nil {
							observed += uint64(len(*revision))
						}
					}
				}
			}()
			<-started
			defer func() { close(stop); <-done }()
			cold.ensureLoaded()
		}()
		loaded := cold.GetTable(tbl.Name)
		comment := scm.Apply(loaded.ShowColumn("payload", false, nil), scm.NewString("Comment"))
		if !scm.Equal(comment, scm.NewString("durable catalog WAL")) {
			t.Fatal("cold catalog lost its accepted metadata")
		}
		_, actual := catalogShardRecords(nil, loaded.ActiveShards()[0], []string{"id", "payload"}, nil)
		if len(actual) != len(expected) {
			t.Fatal("restart changed user row count")
		}
		for i, row := range expected {
			if !scm.Equal(scm.NewSlice(row), scm.NewSlice(actual[i])) {
				t.Fatal("restart changed user values")
			}
		}
	}
	checkCold()
	// A scoped physical checkpoint already has durable native WAL. Retain
	// its base until database-wide rebuild seals it before decision cleanup.
	db.save(nil, nil, tbl)
	if db.catalog.live[catalogColumns].uuid != base {
		t.Fatal("scoped physical checkpoint recompressed unrelated catalog WAL")
	}
	checkCold()
	if errors, complete := rebuildDatabaseAndCompact(db, true, false, false); len(errors) != 0 || !complete {
		t.Fatalf("physical checkpoint/decision compaction failed: %v, complete=%v", errors, complete)
	}
	if db.catalog.live[catalogColumns].uuid == base || len(db.catalog.live[catalogColumns].deltaRows()) != 0 {
		t.Fatal("decision-log compaction did not seal the catalog WAL first")
	}
	checkCold()
}

func TestCatalogCommentTouchesOnlyItsRelation(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "catalog-comment-write-scope", 0)
	tbl.schema.save(nil, nil)
	tx := NewTxContext(TxACID)
	defer tx.Rollback()
	tbl.AlterColumn(tx, "payload", "comment", scm.NewString("changed"))
	if err := tx.withMutationDecision("catalog preparation test", func(owner *TxContext, finalization *nativeFinalization) error {
		owner.prepareSchemaCommit(finalization)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var relations []string
	tx.touchedShards.Range(func(key, _ any) bool {
		relations = append(relations, key.(*storageShard).t.Name)
		return true
	})
	sort.Strings(relations)
	if !reflect.DeepEqual(relations, []string{"columns"}) {
		t.Fatalf("one column comment changed unrelated catalog relations: %v", relations)
	}
}

func TestCatalogDeclarationEpochIgnoresPhysicalStateAndRowOrder(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "catalog-derived-declaration-epoch", 0)
	rows := tbl.schema.catalogRowsLocked(nil)
	before := catalogDefinitionRevision(&rows)
	for relation := range rows {
		for i, j := 0, len(rows[relation])-1; i < j; i, j = i+1, j-1 {
			rows[relation][i], rows[relation][j] = rows[relation][j], rows[relation][i]
		}
	}
	for i, field := range catalogRelations[catalogTables].columns() {
		if field.key == "Auto_increment" {
			rows[catalogTables][0][i] = scm.NewInt(999)
		}
		if field.key == "Shards" {
			rows[catalogTables][0][i] = scm.NewSlice([]scm.Scmer{scm.NewString(uuid.NewString())})
		}
	}
	if actual := catalogDefinitionRevision(&rows); actual != before {
		t.Fatal("physical checkpoint or row ordering changed the declaration epoch")
	}
	for i, field := range catalogRelations[catalogColumns].columns() {
		if field.key != "Comment" {
			continue
		}
		previous := rows[catalogColumns][0][i]
		rows[catalogColumns][0][i] = scm.NewString("new declaration")
		if catalogDefinitionRevision(&rows) == before {
			t.Fatal("column declaration did not change its epoch")
		}
		rows[catalogColumns][0][i] = previous
	}
	rows[catalogDatabases][0][1] = scm.NewString("frontend-owned-definition")
	if catalogDefinitionRevision(&rows) == before {
		t.Fatal("frontend-owned declaration did not change its epoch")
	}
}

func catalogTestField(row []scm.Scmer, relation catalogRelationID, column string) scm.Scmer {
	for i, field := range catalogRelations[relation].columns() {
		if field.column == column {
			return row[i]
		}
	}
	panic("missing catalogue test field: " + column)
}

func catalogTestSetColumnName(row []scm.Scmer, name string) {
	encoded, err := json.Marshal(name)
	if err != nil {
		panic(err)
	}
	for i, field := range catalogRelations[catalogColumns].columns() {
		switch field.column {
		case "name":
			row[i] = scm.NewString(string(encoded))
		case "storage_name", "visible_name":
			row[i] = scm.NewString(name)
		}
	}
}

func catalogRuntimeDropFixture(t *testing.T, suffix string) (*table, *table, *column, *atomic.Int32) {
	source, _ := createDurabilityTestTable(t, "runtime_drop_"+suffix, 0)
	source.CreateColumn(nil, "value", "INT", nil, nil)
	source.Insert([]string{"id", "payload", "value"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("source"), scm.NewInt(4)}}, nil, scm.NewNil(), false, nil)
	cache, _ := CreateTable(nil, source.schema.Name, ".grp:runtime-drop:"+suffix, Cache, false)
	cache.RuntimeOnly = true
	cache.CreateColumn(nil, "id", "INT", nil, nil)
	cache.Insert([]string{"id"}, [][]scm.Scmer{{scm.NewInt(0)}}, nil, scm.NewNil(), false, nil)
	formula := fmt.Sprintf(`(lambda () (scan nil (table %q false %q false nil) (list) (list) (list) (lambda () true) (list "value") (lambda (acc value) (+ acc value)) 0 +))`, source.schema.Name, source.Name)
	computor := scm.Eval(scm.Read("native runtime retirement fixture", formula, true), &scm.Globalenv)
	nativeCreateColumn(NewTableScmer(cache), scm.NewString("total"), scm.NewString("INT"), scm.NewSlice(nil),
		scm.NewSlice([]scm.Scmer{scm.NewString("temp"), scm.NewBool(true), scm.NewString("runtime_only"), scm.NewBool(true)}), scm.NewSlice(nil), computor, scm.NewNil())
	var computed *column
	for _, col := range cache.Columns {
		if col.Name == "total" {
			computed = col
		}
	}
	if computed == nil {
		t.Fatal("fixture lacks actual computed-column input")
	}
	nativeCleanup := false
	for _, tr := range cache.GetTriggers(AfterDropTable, nil, nativeTriggerProfileFor(nil), nil) {
		nativeCleanup = nativeCleanup || tr.nativeCleanupOwner == cache
	}
	if !nativeCleanup {
		t.Fatal("fixture did not create the native owned dependency cleanup")
	}
	calls := new(atomic.Int32)
	cache.AddTrigger(TriggerDescription{Name: "observe-explicit-runtime-drop", Timing: AfterDropTable, Func: scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
		if !args[3].IsNil() {
			panic("accepted source cleanup fabricated a replacement transaction")
		}
		calls.Add(1)
		return scm.NewNil()
	})})
	// Accepted DROP retires the source topology before fixture cleanup.
	sourceShards := source.ActiveShards()
	t.Cleanup(func() {
		if source.schema.tables.Get(cache.Name) == cache {
			DropTable(nil, source.schema.Name, cache.Name, true)
		}
		GlobalCache.Stat()
		GlobalCache.Remove(source)
		for _, shard := range sourceShards {
			GlobalCache.Remove(shard)
		}
	})
	if got := catalogRuntimeDropTotal(cache); got != 4 {
		t.Fatalf("warm actual aggregate=%d", got)
	}
	return source, cache, computed, calls
}

func catalogRuntimeDropTotal(cache *table) int64 {
	value := cache.scan(nil, scm.NewSlice(nil), nil, nil, scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewBool(true) }), []string{"total"},
		scm.NewFunc(func(args ...scm.Scmer) scm.Scmer { return args[1] }), scm.NewNil(), scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
			if args[0].IsNil() {
				return args[1]
			}
			return args[0]
		}), false)
	return value.Int()
}

func schemaSourcePayload(target *table, tx *TxContext, event nativeMutationEvent, value string) scm.Scmer {
	return withTableMutation([]*table{target}, nativeMutationDescriptor{event: event, columns: []string{"payload"}}, tx, tx.Session,
		scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
			bound := scmerToTxContext(args[0])
			return target.scan(bound, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil, nil,
				scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewBool(true) }), []string{"$update"},
				scm.NewFunc(func(row ...scm.Scmer) scm.Scmer {
					scm.Apply(row[1], scm.NewSlice([]scm.Scmer{scm.NewString("payload"), scm.NewString(value)}))
					return scm.NewInt(row[0].Int() + 1)
				}), scm.NewInt(0), scm.NewFunc(func(a ...scm.Scmer) scm.Scmer { return scm.NewInt(a[0].Int() + a[1].Int()) }), false)
		}))
}

func schemaSourceCaught(body func()) any {
	var failure any
	func() { defer func() { failure = recover() }(); body() }()
	return nativeFailureOriginalValue(failure)
}

func TestRichCatalogRootRequiresEveryCurrentRelation(t *testing.T) {
	for _, version := range []int{1, 2, 3, 4, 5, 6} {
		root := catalogRoot{Version: version, Shards: make(map[string]string)}
		for i, relation := range catalogRelations {
			if version < 6 && i >= int(catalogChecks) {
				continue
			}
			root.Shards[relation.name] = uuid.NewString()
		}
		encoded := marshalCatalogValue(map[string]any{"catalog": root})
		if got := readCatalogRoot(encoded); got == nil || got.Version != version {
			t.Fatalf("lost root version%d", version)
		}
	}
	root := catalogRoot{Version: catalogFormatVersion, Shards: make(map[string]string)}
	for _, relation := range catalogRelations {
		root.Shards[relation.name] = uuid.NewString()
	}
	for _, name := range []string{"checks", "logical_indexes", "logical_index_columns"} {
		missing := root
		missing.Shards = make(map[string]string)
		for key, value := range root.Shards {
			if key != name {
				missing.Shards[key] = value
			}
		}
		requirePanic(t, func() {
			readCatalogRoot(marshalCatalogValue(map[string]any{"catalog": missing, "tables": map[string]any{}}))
		})
	}
	future := root
	future.Version = catalogFormatVersion + 1
	requirePanic(t, func() {
		readCatalogRoot(marshalCatalogValue(map[string]any{"catalog": future, "tables": map[string]any{}}))
	})
	requirePanic(t, func() { readCatalogRoot([]byte(`{"catalog":null,"tables":{}}`)) })
}

func TestRichCatalogPreservesNativeAndVisibleNamesAcrossNameVersions(t *testing.T) {
	for _, version := range []int{1, 2, 3} {
		indexes := []logicalIndexDeclaration(nil)
		if version != 1 {
			indexes = []logicalIndexDeclaration{{Name: "IX_payload", Columns: []string{"physical"}, Descending: []bool{true}}}
		}
		name := tableNameBinding{Version: version, Storage: "physical_table", Visible: "VisibleTable", Indexes: indexes}
		document := marshalCatalogValue(map[string]any{"name": "catalog_names", "tables": map[string]any{
			"physical_table": map[string]any{"Name": name, "Columns": []any{map[string]any{"Name": "physical", "Typ": "INT", "AllowNull": true}}},
		}})
		rows := catalogRowsFromDocument(document)
		if got := catalogTableName(rows[catalogTables][0]); got != "physical_table" {
			t.Fatalf("v%d changed physical table to%q", version, got)
		}
		rebuilt := catalogRecordsFromRows("catalog_names", &rows)
		var restored table
		if err := json.Unmarshal(rebuilt.Tables["physical_table"], &restored); err != nil {
			t.Fatalf("v%d: %v", version, err)
		}
		if restored.Name != "physical_table" || restored.rawVisibleName() != "VisibleTable" || !sameLogicalIndexes(restored.LogicalIndexes, indexes) {
			t.Fatalf("v%d changed name/index contract", version)
		}
		var legacyStringName struct{ Name string }
		if err := json.Unmarshal(rebuilt.Tables["physical_table"], &legacyStringName); err == nil {
			t.Fatal("new legacy export is silently readable as a plain table name")
		}
	}
}

func TestRichCatalogKeepsChecksIndexDetailsAndForeignState(t *testing.T) {
	name := tableNameBinding{Version: 3, Storage: "native", Visible: "Friendly", Indexes: []logicalIndexDeclaration{{Name: "IX_native", Columns: []string{"id"}, Included: []string{"payload"}, Descending: []bool{true}, Placement: "nonclustered"}}}
	if err := validateLogicalIndex(name.Indexes[0]); err != nil {
		t.Fatalf("supported rich index fixture rejected: %v", err)
	}
	unsupported := cloneLogicalIndex(name.Indexes[0])
	unsupported.Placement = "PRIMARY"
	if err := validateLogicalIndex(unsupported); err == nil {
		t.Fatal("unsupported filegroup spelling became a logical placement")
	}
	document := marshalCatalogValue(map[string]any{"name": "rich_catalog", "incarnation": uuid.NewString(), "catalog_version": uint64(7), "tables": map[string]any{
		"native": map[string]any{"Name": name, "Columns": []any{
			map[string]any{"Name": "id", "Typ": "INT", "AllowNull": false},
			map[string]any{"Name": "payload", "Typ": "TEXT", "AllowNull": true, "DefaultDeferred": true, "default_name": "DF_payload", "DefaultExpression": "opaque_recipe"},
		}, "Checks": []any{map[string]any{"Id": "CK_native", "Language": "tsql", "Source": "id > 0", "Columns": []string{"id"}}},
			"Foreign": []foreignKey{{Id: "FK_native", Tbl1: "native", Cols1: []string{"id"}, Tbl2: "parent", Cols2: []string{"id"}, Untrusted: true, Disabled: true}}},
	}})
	rows := catalogRowsFromDocument(document)
	if len(rows[catalogChecks]) != 1 || len(rows[catalogLogicalIndexes]) != 1 || len(rows[catalogLogicalIndexColumns]) != 2 {
		t.Fatal("lost normalized richer catalog declarations")
	}
	rebuilt := catalogRecordsFromRows("rich_catalog", &rows)
	if rebuilt.CatalogVersion != 7 {
		t.Fatal("lost accepted legacy decision watermark")
	}
	var restored table
	if err := json.Unmarshal(rebuilt.Tables["native"], &restored); err != nil {
		t.Fatal(err)
	}
	if len(restored.Checks) != 1 || restored.Checks[0].Source != "id > 0" || !sameLogicalIndexes(restored.LogicalIndexes, name.Indexes) {
		t.Fatal("changed CHECK or index declaration")
	}
	if len(restored.Foreign) != 1 || !restored.Foreign[0].Untrusted || !restored.Foreign[0].Disabled {
		t.Fatal("changed FK validation/enforcement state")
	}
	if !restored.Columns[1].DefaultDeferred || restored.Columns[1].DefaultName != "DF_payload" || restored.Columns[1].DefaultExpression != "opaque_recipe" {
		t.Fatal("changed deferred/named default declaration")
	}
}

func TestCatalogLegacyLayoutAdaptersAreExactAndVersionBound(t *testing.T) {
	for _, relation := range []string{"tables", "columns"} {
		for _, field := range []string{"storage_name", "visible_name"} {
			if source, ok := catalogLegacyFieldSource(relation, field, 5); !ok || source != "name" {
				t.Fatal("lost exact predecessor name adapter")
			}
			if _, ok := catalogLegacyFieldSource(relation, field, 6); ok {
				t.Fatal("current missing name field became a legacy fallback")
			}
		}
	}
	for _, relation := range []string{"tables", "columns", "triggers", "procedures"} {
		if _, ok := catalogLegacyFieldSource(relation, "schema_only", 5); ok {
			t.Fatal("existing predecessor authority field became nullable")
		}
		if _, ok := catalogLegacyFieldSource(relation, "unknown_required_column", 5); ok {
			t.Fatal("unknown predecessor field became a nullable fallback")
		}
	}
}

func TestCatalogNativeScalarValuesKeepTheirExplicitVersion(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "catalog-native-value-version", 0)
	value := scm.NewDateWithZone(1700000000, 17)
	tbl.CreateColumn(nil, "created_at", "DATETIME", nil, []scm.Scmer{scm.NewString("default"), value})
	rows := catalogRowsFromTable(tbl)
	definition := catalogRecordsFromRows(tbl.schema.Name, &rows)
	var restored table
	if err := json.Unmarshal(definition.Tables[tbl.Name], &restored); err != nil {
		t.Fatal(err)
	}
	var actual scm.Scmer
	for _, column := range restored.Columns {
		if column.displayName() == "created_at" {
			actual = column.Default
		}
	}
	if actual.GetTag() != scm.TagDate || actual.Int() != value.Int() || actual.DateZone() != value.DateZone() {
		t.Fatal("catalog round trip changed native default calendar identity")
	}
	encoded, err := scm.MarshalPersistentJSON(scm.NewSlice([]scm.Scmer{value, scm.NewInt(0), scm.NewString("0"), scm.NewNil()}))
	if err != nil {
		t.Fatal(err)
	}
	decode := func(value, version scm.Scmer) scm.Scmer {
		return scm.Eval(scm.NewSlice([]scm.Scmer{scm.NewSymbol("catalog_scalar_value"), value, version}), &scm.Globalenv)
	}
	decoded := decode(scm.NewString(string(encoded)), scm.NewInt(1)).Slice()
	if len(decoded) != 4 || decoded[0].GetTag() != scm.TagDate || decoded[0].DateZone() != value.DateZone() || !decoded[1].IsInt() || !decoded[2].IsString() || !decoded[3].IsNil() {
		t.Fatal("versioned metadata scalar decoder changed nested native values")
	}
	if !decode(scm.NewString(`"legacy"`), scm.NewNil()).IsString() || !decode(scm.NewNil(), scm.NewInt(1)).IsNil() {
		t.Fatal("lost legacy or SQL NULL catalog scalar decoding")
	}
	for _, version := range []scm.Scmer{scm.NewInt(-1), scm.NewInt(2), scm.NewString("1")} {
		requirePanic(t, func() { decode(scm.NewNil(), version) })
	}
}

func TestSchemaAllocatorRewindSelectsBranchesWithoutRewindingCursors(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "schema-native-allocator-branches", 0)
	tbl.AlterColumn(nil, "id", "auto_increment", scm.NewBool(true))
	tx := NewTxContext(TxACID)
	defer tx.Rollback()
	original := tbl.currentTableAllocator(tx)
	if !tbl.resetTableIDs("id", tableAllocatorToken(original), 4, 5, true, tx) {
		t.Fatal("first epoch was not selected")
	}
	first := tbl.transactionAllocator(tx)
	if got := first.reserve(tableIDExplicit{}, 1).First; got != 5 {
		t.Fatalf("first reservation = %d", got)
	}
	point := tx.CreateSavepoint()
	state := tbl.currentTableAllocator(tx)
	if !tbl.resetTableIDs("id", tableAllocatorToken(state), 40, 41, true, tx) {
		t.Fatal("second epoch was not selected")
	}
	second := tbl.transactionAllocator(tx)
	second.reserve(tableIDExplicit{}, 2)
	tx.RollbackToSavepoint(point)
	if tbl.transactionAllocator(tx) != first || first.state.Load().Current != 5 {
		t.Fatal("savepoint failed to reselect the original branch cursor")
	}
	if got := first.reserve(tableIDExplicit{}, 1).First; got != 6 {
		t.Fatalf("surviving epoch cursor was rewound: next=%d", got)
	}
	if second.state.Load().Current != 42 {
		t.Fatal("retired branch cursor was overwritten during rewind")
	}
}

func TestSchemaWriterNativeAccessPublishesBeforeBorrowAndReleasesOnce(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "schema-native-write-borrow", 0)
	db := target.schema
	placeholder := NewTxContext(TxACID)
	pending := &schemaLease{db: db, write: true}
	leases := map[*database]*schemaLease{db: pending}
	placeholder.schemas.leases.Store(&leases)
	// A published declaration placeholder is not yet a native writer. The
	// first acquisition must still own the actual publication mutex.
	initial := db.GetWrite(placeholder)
	if db.catalogPublicationMu.TryLock() {
		db.catalogPublicationMu.Unlock()
		t.Fatal("uninitialized placeholder bypassed native writer acquisition")
	}
	initial.Release()
	placeholder.schemas.leases.Store(nil) // no definition lock was acquired by this inert control
	placeholder.Rollback()

	owner := NewTxContext(TxACID)
	defer owner.Rollback()
	owner.writeSchema(db)
	retained := owner.schemaLease(db)
	if retained == nil || retained.access.Load() == nil {
		t.Fatal("schema writer did not publish its fully acquired native access")
	}
	// Invocation wrappers retain the same original transactionState; lexical
	// wrapper identity must not make them reacquire their own native writer.
	invocation := &TxContext{transactionState: owner.transactionState}
	done := make(chan struct{})
	go func() {
		defer close(done)
		borrow := db.GetWrite(invocation)
		borrow.Release()
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		owner.Rollback()
		<-done
		t.Fatal("nested original-T native access waited on its retained writer")
	}
	if db.catalogPublicationMu.TryLock() {
		db.catalogPublicationMu.Unlock()
		t.Fatal("nested borrow released the original writer capability")
	}
	foreign := NewTxContext(TxACID)
	defer foreign.Rollback()
	started, acquired := make(chan struct{}), make(chan struct{})
	go func() {
		close(started)
		access := db.GetWrite(foreign)
		access.Release()
		close(acquired)
	}()
	<-started
	select {
	case <-acquired:
		t.Fatal("another original transaction borrowed the schema writer")
	case <-time.After(20 * time.Millisecond):
	}
	owner.Rollback()
	select {
	case <-acquired:
	case <-time.After(2 * time.Second):
		t.Fatal("terminal schema release did not release the native writer")
	}
	if retained.access.Load() != nil || owner.schemaLease(db) != nil {
		t.Fatal("terminal release retained published writer readiness")
	}
	if !db.catalogPublicationMu.TryLock() {
		t.Fatal("original native publication capability leaked after release")
	}
	db.catalogPublicationMu.Unlock()
}

func TestSchemaRenameRefusesExactNameKeepsIdentityAndAllowsCaseChange(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "schema-rename-exact-name", 1)
	db, storage, identity := target.schema, target.Name, target.RuntimeIdentity
	if !RenameTable(target, "MixedSchemaName", false, identity, nil) {
		t.Fatal("fixture display rename was refused")
	}
	rows := func() [][]scm.Scmer {
		var result [][]scm.Scmer
		for _, shard := range target.ActiveShards() {
			_, part := catalogShardRecords(nil, shard, []string{"id", "payload"}, nil)
			result = append(result, part...)
		}
		return result
	}
	before := rows()
	if len(before) != 1 || !scm.Equal(scm.NewSlice(before[0]), scm.NewSlice([]scm.Scmer{scm.NewInt(1), scm.NewString("row-00000001")})) {
		t.Fatalf("fixture rows are incomplete: %v", before)
	}
	var refusal any
	func() {
		defer func() { refusal = recover() }()
		RenameTable(target, "MixedSchemaName", true, identity, nil)
	}()
	if fmt.Sprint(refusal) != "table rename target equals its current name" || db.GetTable("MixedSchemaName") != target ||
		target.Name != storage || target.RuntimeIdentity != identity || !reflect.DeepEqual(rows(), before) {
		t.Fatalf("exact self-rename changed the accepted native definition or rows: %v", refusal)
	}
	// Source identity remains mandatory even when the requested spelling is
	// otherwise a legitimate case-only change.
	requirePanic(t, func() { RenameTable(target, "mixedschemaname", true, uuid.NewString(), nil) })
	if db.GetTable("MixedSchemaName") != target || !reflect.DeepEqual(rows(), before) {
		t.Fatal("stale identity changed the accepted source")
	}
	if !RenameTable(target, "mixedschemaname", true, identity, nil) || db.GetTable("mixedschemaname") != target ||
		db.GetTable("MixedSchemaName") != nil || db.GetTable("MixedSchemaName", true) != target ||
		target.Name != storage || target.RuntimeIdentity != identity || !reflect.DeepEqual(rows(), before) {
		t.Fatal("legitimate case-only rename lost its native identity or complete rows")
	}
	catalog := db.catalogRowsLocked(nil)
	found := false
	for _, row := range catalog[catalogTables] {
		if catalogTableName(row) == storage {
			found = true
			if catalogTestField(row, catalogTables, "visible_name").String() != "mixedschemaname" {
				t.Fatal("case-only rename was not published to its authoritative native row")
			}
		}
	}
	if !found {
		t.Fatal("case-only rename lost the authoritative native table row")
	}
}

func TestCursorStabilityRequestFailureReleasesSchemasBeforeSlotReset(t *testing.T) {
	for _, writer := range []bool{false, true} {
		t.Run(fmt.Sprintf("writer-%t", writer), func(t *testing.T) {
			target, _ := createDurabilityTestTable(t, "schema-cs-request-failure", 1)
			db := target.schema
			session := scm.NewSession()
			var failed, successor *transactionState
			run := func(sequence uint64, body func(*TxContext) scm.Scmer) scm.Scmer {
				return WithQueryRequest(session, nil, sequence, "schema failure control", TxCursorStability,
					scm.NewFunc(func(executor ...scm.Scmer) scm.Scmer {
						return scm.Apply(executor[0], scm.NewString("schema failure control"), scm.NewBool(false),
							scm.NewFunc(func(arguments ...scm.Scmer) scm.Scmer { return body(scmerToTxContext(arguments[0])) }))
					}))
			}
			var failure any
			func() {
				defer func() { failure = recover() }()
				run(1, func(current *TxContext) scm.Scmer {
					failed = current.transactionState
					if writer {
						target.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(2), scm.NewString("must-undo")}}, nil, scm.NewNil(), false, nil, current)
						target.AlterColumn(current, "payload", "comment", scm.NewString("must-undo"))
						target.CreateColumn(current, "private_column", "INT", nil, nil)
					} else {
						if db.GetTableForTx("missing_original_table", false, current) != nil {
							t.Fatal("missing-table fixture unexpectedly exists")
						}
					}
					panic("original cursor-stability request failed")
				})
			}()
			if fmt.Sprint(failure) != "original cursor-stability request failed" || failed == nil || failed.State != TxAborted ||
				failed.schemas.leases.Load() != nil || failed.schemas.nativeInputs.Load() != nil || len(failed.schemas.undo) != 0 || len(failed.schemas.memoryBytes) != 0 {
				t.Fatalf("failed original request retained native schema authority: %v", failure)
			}
			if len(target.Columns) != 2 || target.Columns[1].Comment != "" {
				t.Fatal("CS abort retained private schema declarations")
			}
			assertSchemaCompositionRows(t, target, nil, []string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001")}})
			if !db.definitionMu.TryLock() {
				t.Fatal("failed request leaked a definition reader/writer")
			}
			db.definitionMu.Unlock()
			if !db.catalogPublicationMu.TryLock() {
				t.Fatal("failed request leaked native catalog publication")
			}
			db.catalogPublicationMu.Unlock()
			// Reusing the same frontend slot must not abandon a leaked predecessor
			// lease. The next original state can perform and commit ordinary DDL.
			run(2, func(current *TxContext) scm.Scmer {
				successor = current.transactionState
				return scm.NewBool(target.CreateColumn(current, "after_failure", "INT", nil, nil))
			})
			if successor == nil || successor == failed || successor.State != TxCommitted || failed.State != TxAborted ||
				successor.schemas.leases.Load() != nil || len(target.Columns) != 3 || target.Columns[2].displayName() != "after_failure" {
				t.Fatal("same frontend slot did not release/reset/commit its exact successor")
			}
			assertSchemaCompositionRows(t, target, nil, []string{"id", "payload", "after_failure"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001"), scm.NewNil()}})
		})
	}
}

func TestSchemaCatalogCallbackUsesOriginalUndoBeforeConstruction(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "schema_checked_catalog_callback", 0)
	db := target.schema
	source := systemSchemaTables[catalogColumns]
	cache, _ := CreateTable(nil, systemSchemaDB.Name, ".grp:schema_checked_callback", Cache, false)
	cache.RuntimeOnly = true
	cache.CreateColumn(nil, "id", "INT", nil, nil)
	cache.CreateColumn(nil, "value", "INT", nil, nil)
	t.Cleanup(func() { GlobalCache.Remove(cache); systemSchemaDB.tables.Remove(cache.Name) })
	tx := NewTxContext(TxACID) // Deliberately native administration: Session=nil.
	defer tx.Rollback()
	// Prior private work is outside the schema statement's undo boundary.
	target.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(7), scm.NewString("prior-private")}}, nil, scm.NewNil(), false, nil, tx)
	beforeComment := target.Columns[1].Comment
	beforeRows := db.catalogRowsLocked(tx)
	beforeFingerprint := catalogFingerprint(catalogColumns, beforeRows[catalogColumns])
	fail := true
	calls := 0
	trigger := TriggerDescription{Name: "schema_checked_callback", Timing: AfterDelete, Hidden: true, IsSystem: true}
	trigger.Func = scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
		old := args[0].FastDict()
		owner, _ := old.Get(scm.NewString("schema_name"))
		tableName, _ := old.Get(scm.NewString("table_name"))
		if owner.String() != db.Name || tableName.String() != target.Name {
			return scm.NewNil()
		}
		binding := scmerToTxContext(args[3])
		if binding == nil || binding.transactionState != tx.transactionState || !binding.Session.IsNil() || !binding.hasStatementUndo() {
			panic("catalog callback lost its native original-T statement undo")
		}
		operation := binding.mutationOperation
		operation.mu.Lock()
		local := operation.localOrigin
		operation.mu.Unlock()
		if local {
			panic("native nil-session schema owner was forged as localOrigin")
		}
		scope := binding.resourceScope()
		scope.mu.Lock()
		constructing := scope.constructing
		scope.mu.Unlock()
		if constructing == 0 {
			panic("fixture did not cross the actual constructor boundary")
		}
		// The callback's exact typed pinned target joins this same statement Undo.
		operation.admitStatementTable(cache)
		calls++
		cache.Insert([]string{"id", "value"}, [][]scm.Scmer{{scm.NewInt(int64(calls)), scm.NewInt(99)}}, nil, scm.NewNil(), false, nil, binding)
		if fail {
			panic("catalog-cache-failure")
		}
		return scm.NewNil()
	})
	finishBind := trigger.bindCacheTarget(cache)
	source.AddTrigger(trigger)
	finishBind()
	defer source.RemoveTrigger(trigger.Name)
	var failure any
	func() {
		defer func() { failure = recover() }()
		target.AlterColumn(tx, "payload", "comment", scm.NewString("unaccepted"))
	}()
	if failure == nil || !strings.Contains(fmt.Sprint(failure), "catalog-cache-failure") || calls == 0 {
		t.Fatalf("actual checked catalogue callback failure = %v, calls=%d", failure, calls)
	}
	if target.Columns[1].Comment != beforeComment || tx.State != TxActive {
		t.Fatal("failed schema callback left a changed header or ended original T")
	}
	afterRows := db.catalogRowsLocked(tx)
	if catalogFingerprint(catalogColumns, afterRows[catalogColumns]) != beforeFingerprint {
		t.Fatal("failed schema callback left changed catalog rows")
	}
	assertSchemaCompositionRows(t, target, tx, []string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(7), scm.NewString("prior-private")}})
	assertSchemaCompositionRows(t, cache, tx, []string{"id", "value"}, nil)
	tx.mu.Lock()
	busy := tx.checkedMutation != nil || tx.mutationOperations != 0
	tx.mu.Unlock()
	scope := tx.resourceScope()
	scope.mu.Lock()
	constructing := scope.constructing
	scope.mu.Unlock()
	if busy || constructing != 0 {
		t.Fatal("failed schema callback retained checked/construction ownership")
	}
	// Same original T remains usable, with fresh inputs and actual callback effects.
	fail = false
	target.AlterColumn(tx, "payload", "comment", scm.NewString("accepted"))
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if target.Columns[1].Comment != "accepted" {
		t.Fatal("successor DDL failed after restored callback")
	}
	assertSchemaCompositionRows(t, target, nil, []string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(7), scm.NewString("prior-private")}})
	assertSchemaCompositionRows(t, cache, nil, []string{"id", "value"}, [][]scm.Scmer{{scm.NewInt(2), scm.NewInt(99)}})
	if calls != 2 {
		t.Fatalf("catalog callbacks=%d, want one failed and one accepted payload change", calls)
	}

}

func TestSchemaCheckedStatementRejectsPlaceholderAndForeignLease(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "schema_checked_lease_identity", 0)
	db := target.schema
	tx := NewTxContext(TxACID)
	defer tx.Rollback()
	tx.writeSchema(db)
	actual := tx.schemaLease(db)
	if actual == nil || tx.readySchemaLease(db) != actual {
		t.Fatal("fixture lacks actual ready writer")
	}
	for _, lease := range []*schemaLease{{db: db, write: true}, actual} {
		parent := tx
		if lease == actual {
			parent = NewTxContext(TxACID)
			defer parent.Rollback()
		}
		operation, err := newNativeMutationBinding(parent, parent.Session)
		if err != nil {
			t.Fatal(err)
		}
		var failure any
		func() {
			defer func() { failure = recover() }()
			operation.runProducer(func(*TxContext) scm.Scmer { operation.beginSchemaStatement(db, lease); return scm.NewNil() })
		}()
		if failure == nil {
			t.Fatal("placeholder or foreign-T lease admitted schema undo")
		}
	}
	// A real original owner captures its actual Undo before construction.
	withSchemaStatement(tx, []*database{db}, schemaMutationDefinitions, func(binding *TxContext) bool {
		finish := binding.beginCatalogConstruction(catalogValidationConstruction, nil, target)
		defer finish()
		if !binding.hasStatementUndo() {
			panic("schema constructor has no actual checked undo")
		}
		var refused any
		func() { defer func() { refused = recover() }(); binding.CreateSavepoint() }()
		if refused == nil {
			panic("public savepoint bypassed the constructor/checked-owner exclusion")
		}
		return true
	})
}

func TestAbsentVirtualCatalogCacheDropHasNoSchemaWriter(t *testing.T) {
	createDurabilityTestTable(t, "schema_absent_virtual_drop", 0)
	db := systemSchemaDB
	const name = ".grp:absent_schema_cache"
	if db.GetTable(name) != nil {
		t.Fatal("fixture requires an absent cache name")
	}
	DropTable(nil, db.Name, name, true)
	tx := NewTxContext(TxACID)
	defer tx.Rollback()
	DropTable(tx, db.Name, name, true)
	if tx.schemaLease(db) != nil || tx.ownsSchemaDefinitions() {
		t.Fatal("absent DROP acquired a virtual schema writer")
	}
	var failure any
	func() { defer func() { failure = recover() }(); DropTable(tx, db.Name, name, false) }()
	if failure == nil || !strings.Contains(fmt.Sprint(failure), "does not exist") {
		t.Fatalf("absent required DROP result=%v", failure)
	}
}

func TestSchemaAllocatorResetRetainsSignedEpochAcrossActualUndo(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "schema_signed_reset_undo", 0)
	target.AlterColumn(nil, "id", "auto_increment", scm.NewBool(true))
	tx := NewTxContext(TxACID)
	defer tx.Rollback()
	original := target.currentTableAllocator(tx)
	point := tx.CreateSavepoint()
	if !target.resetTableIDs("id", tableAllocatorToken(original), -8, -7, true, tx) {
		t.Fatal("signed reset was refused")
	}
	branch := target.transactionAllocator(tx)
	if branch == nil || branch.state.Load().Current != -8 || branch.state.Load().Next != -7 || branch.state.Load().Table != original.Table {
		t.Fatal("reset changed signed cursor or native allocator identity")
	}
	reserve := scm.Globalenv.Vars["reserve_ids"]
	actual := scm.Apply(reserve, NewTableScmer(target), scm.NewInt(2), txContextScmer(tx)).Slice()
	if len(actual) != 2 || actual[0].Int() != -7 || actual[1].Int() != -6 {
		t.Fatalf("signed reservation=%v", actual)
	}
	tx.RollbackToSavepoint(point)
	if tableAllocatorToken(target.currentTableAllocator(tx)) != tableAllocatorToken(original) || branch.state.Load().Current != -6 {
		t.Fatal("rewind failed to reselect original epoch or rewound a surviving reservation cursor")
	}
	if !target.resetTableIDs("id", tableAllocatorToken(original), -12, -11, true, tx) {
		t.Fatal("successor signed reset was refused")
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	accepted := target.currentTableAllocator(nil)
	if accepted.Current != -12 || accepted.Next != -11 || !accepted.HasNext || accepted.Table != original.Table ||
		accepted.StartKnown != original.StartKnown || accepted.Start != original.Start || accepted.Epoch == "" {
		t.Fatal("accepted reset lost exact signed state or historical allocator provenance")
	}
}

func TestSchemaAllocatorResetRefusesConcurrentReservationAndProducer(t *testing.T) {
	for _, kind := range []string{"reservation", "producer"} {
		t.Run(kind, func(t *testing.T) {
			target, _ := createDurabilityTestTable(t, "schema_reset_exclusion_"+kind, 0)
			target.AlterColumn(nil, "id", "auto_increment", scm.NewBool(true))
			tx := NewTxContext(TxACID)
			defer tx.Rollback()
			original := target.currentTableAllocator(tx)
			var finish func()
			if kind == "reservation" {
				finish = tx.admitAllocatorReservation()
			} else {
				operation, err := newNativeMutationBinding(tx, tx.Session)
				if err != nil {
					t.Fatal(err)
				}
				finish = func() { operation.finishProducer() }
			}
			held := true
			defer func() {
				if held {
					finish()
				}
			}()
			done := make(chan any, 1)
			go func() {
				var failure any
				defer func() { failure = recover(); done <- failure }()
				target.resetTableIDs("id", tableAllocatorToken(original), -4, -3, true, tx)
			}()
			var failure any
			select {
			case failure = <-done:
			case <-time.After(2 * time.Second):
				finish()
				held = false
				select {
				case <-done:
				case <-time.After(2 * time.Second):
					t.Fatal("reset admission did not unwind after actual competing owner drained")
				}
				t.Fatal("reset waited while a reservation/native producer owned the same original T")
			}
			if failure == nil {
				t.Fatal("reset admitted a competing original-T reservation/native producer")
			}
			if tableAllocatorToken(target.currentTableAllocator(tx)) != tableAllocatorToken(original) {
				t.Fatal("refused reset published an allocator epoch")
			}
			finish()
			held = false
			if !target.resetTableIDs("id", tableAllocatorToken(original), -4, -3, true, tx) {
				t.Fatal("reset stayed blocked after actual competing owner retired")
			}
			tx.Rollback()
			if tableAllocatorToken(target.currentTableAllocator(nil)) != tableAllocatorToken(original) {
				t.Fatal("rollback retained the successor reset epoch")
			}
		})
	}
}

func TestAcceptedSourceDropRetiresExactPinnedCacheAndPreservesReplacement(t *testing.T) {
	source, cache, computed, calls := catalogRuntimeDropFixture(t, "accepted")
	if !cache.acquireColumnCacheUse(computed) {
		t.Fatal("cannot retain old actual cache input")
	}
	held := true
	defer func() {
		if held {
			cache.releaseColumnCacheUse(computed)
		}
	}()
	oldShard := cache.ActiveShards()[0]
	tx := NewTxContext(TxACID)
	defer tx.Rollback()
	DropTable(tx, source.schema.Name, source.Name, false)
	if cache.schema.tables.Get(cache.Name) != cache || calls.Load() != 0 {
		t.Fatal("staged source DROP retired a shared cache before acceptance")
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if source.schema.tables.Get(source.Name) != nil || cache.schema.tables.Get(cache.Name) != nil || !cache.cacheRowsInvalidated.Load() || calls.Load() != 1 {
		t.Fatal("accepted source DROP did not detach exact cache and invoke its custom callback once")
	}
	GlobalCache.Stat()
	if atomic.LoadInt64(&cache.cacheUsers) <= 0 || len(oldShard.deltaRows()) != 1 || oldShard.getDelta(0, "id").Int() != 0 {
		t.Fatal("native retirement destroyed an actually pinned old generation")
	}
	if trySharedCachePreparation(nil, scm.NewFunc(func(...scm.Scmer) scm.Scmer {
		cache.awaitCreationInitialization(scm.NewNil())
		return scm.NewBool(true)
	})) {
		t.Fatal("explicitly retired cache admitted new preparation")
	}
	replacement, _ := CreateTable(nil, source.schema.Name, cache.Name, Cache, false)
	replacement.RuntimeOnly = true
	replacement.CreateColumn(nil, "id", "INT", nil, nil)
	replacement.CreateColumn(nil, "value", "INT", nil, nil)
	replacement.Insert([]string{"id", "value"}, [][]scm.Scmer{{scm.NewInt(2), scm.NewInt(9)}}, nil, scm.NewNil(), false, nil)
	t.Cleanup(func() {
		if replacement.schema.tables.Get(replacement.Name) == replacement {
			DropTable(nil, replacement.schema.Name, replacement.Name, true)
		}
		GlobalCache.Stat()
	})
	if replacement == cache {
		t.Fatal("replacement reused retired native identity")
	}
	cache.releaseColumnCacheUse(computed)
	held = false
	GlobalCache.Stat()
	if atomic.LoadInt64(&cache.cacheUsers) >= 0 || replacement.schema.tables.Get(replacement.Name) != replacement || calls.Load() != 1 {
		t.Fatal("old generation cleanup retained its users, repeated custom callback or removed replacement")
	}
	assertSchemaCompositionRows(t, replacement, nil, []string{"id", "value"}, [][]scm.Scmer{{scm.NewInt(2), scm.NewInt(9)}})
}

func TestRolledBackSourceDropKeepsCanonicalAggregateUsable(t *testing.T) {
	source, cache, computed, calls := catalogRuntimeDropFixture(t, "rollback")
	if !cache.acquireColumnCacheUse(computed) {
		t.Fatal("cannot pin canonical cache")
	}
	defer cache.releaseColumnCacheUse(computed)
	tx := NewTxContext(TxACID)
	defer tx.Rollback()
	DropTable(tx, source.schema.Name, source.Name, false)
	if source.schema.tables.Get(cache.Name) != cache || cache.cacheRowsInvalidated.Load() || calls.Load() != 0 {
		t.Fatal("unaccepted source DROP retired canonical aggregate")
	}
	tx.Rollback()
	if source.schema.tables.Get(source.Name) != source || source.schema.tables.Get(cache.Name) != cache || cache.cacheRowsInvalidated.Load() || calls.Load() != 0 || catalogRuntimeDropTotal(cache) != 4 {
		t.Fatal("source rollback lost or invalidated its original reusable cache")
	}
	assertSchemaCompositionRows(t, source, nil, []string{"id", "payload", "value"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("source"), scm.NewInt(4)}})
}

func catalogPublicComputedCleanupFixture(t *testing.T, suffix string, crossSchema bool) (*table, *table, TriggerDescription, *atomic.Int32) {
	t.Helper()
	target, _ := createDurabilityTestTable(t, "public_computed_cleanup_"+suffix, 1)
	sourceSchema := target.schema.Name
	if crossSchema {
		sourceSchema += "_source"
		CreateDatabase(sourceSchema, false)
		t.Cleanup(func() { databases.Remove(sourceSchema) })
	}
	source, _ := CreateTable(nil, sourceSchema, "compute_source", Safe, false)
	source.CreateColumn(nil, "id", "INT", nil, nil)
	source.CreateColumn(nil, "value", "INT", nil, nil)
	source.Insert([]string{"id", "value"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewInt(4)}}, nil, scm.NewNil(), false, nil)
	formula := fmt.Sprintf(`(lambda () (scan nil (table %q false %q false nil) (list) (list) (list) (lambda () true) (list "value") (lambda (acc value) (+ acc value)) 0 +))`, source.schema.Name, source.Name)
	computor := scm.Eval(scm.Read("public computed cleanup fixture", formula, true), &scm.Globalenv)
	nativeCreateColumn(NewTableScmer(target), scm.NewString("total"), scm.NewString("INT"), scm.NewSlice(nil),
		scm.NewSlice([]scm.Scmer{scm.NewString("temp"), scm.NewBool(true)}), scm.NewSlice(nil), computor, scm.NewNil())
	var cleanup TriggerDescription
	for _, header := range target.GetTriggers(AfterDropTable, nil, nativeTriggerProfileFor(nil), nil) {
		if header.nativeCleanupOwner == target {
			cleanup = header
		}
	}
	if cleanup.nativeCleanupOwner != target || target.RuntimeOnly || target.isEphemeralQueryTable() || catalogRuntimeDropTotal(target) != 4 {
		t.Fatal("fixture did not create actual public computed dependency cleanup")
	}
	if len(catalogRowsFromTable(source)[catalogTriggers]) != 0 {
		t.Fatal("actual generated source dependencies entered durable catalog rows")
	}
	calls := new(atomic.Int32)
	marker := scm.Symbol("__public_computed_drop_" + suffix)
	prior, existed := scm.Globalenv.Vars[marker]
	scm.Globalenv.Vars[marker] = scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
		if len(args) != 1 || !args[0].IsNil() {
			panic("accepted public lifecycle callback fabricated a transaction")
		}
		calls.Add(1)
		return scm.NewBool(true)
	})
	t.Cleanup(func() {
		if existed {
			scm.Globalenv.Vars[marker] = prior
		} else {
			delete(scm.Globalenv.Vars, marker)
		}
	})
	target.AddTrigger(TriggerDescription{Name: "custom_public_drop_observer", Timing: AfterDropTable,
		Func: buildFKProc(scm.NewSlice([]scm.Scmer{scm.NewSymbol(string(marker)), scm.NewSymbol("tx")}))})
	return target, source, cleanup, calls
}

func catalogDependencyCount(source, target *table) int {
	source.mu.Lock()
	defer source.mu.Unlock()
	result := 0
	for _, header := range source.Triggers {
		if header.cacheTarget == target {
			result++
		}
	}
	return result
}

func TestAcceptedPublicComputedDropRetiresExactRuntimeHeadersAcrossSchemas(t *testing.T) {
	for _, cross := range []bool{false, true} {
		suffix := "same"
		if cross {
			suffix = "cross"
		}
		t.Run(suffix, func(t *testing.T) {
			target, source, cleanup, calls := catalogPublicComputedCleanupFixture(t, suffix, cross)
			if catalogDependencyCount(source, target) == 0 {
				t.Fatal("fixture has no bound source dependencies")
			}
			tx := NewTxContext(TxACID)
			DropTable(tx, target.schema.Name, target.Name, false)
			if calls.Load() != 0 || catalogDependencyCount(source, target) == 0 {
				t.Fatal("pending DROP executed irreversible lifecycle cleanup")
			}
			done := make(chan error, 1)
			go func() { done <- tx.Commit() }()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("accepted computed DROP waited for its own retained schema writer")
			}
			if calls.Load() != 1 || catalogDependencyCount(source, target) != 0 || target.schema.tables.Get(target.Name) != nil {
				t.Fatal("accepted DROP did not retire exact dependencies and execute custom body once")
			}
			if len(catalogRowsFromTable(source)[catalogTriggers]) != 0 {
				t.Fatal("runtime retirement produced a post-decision catalog declaration")
			}
			assertSchemaCompositionRows(t, source, nil, []string{"id", "value"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewInt(4)}})

			replacement, _ := CreateTable(nil, target.schema.Name, target.Name, Safe, false)
			replacement.CreateColumn(nil, "id", "INT", nil, nil)
			replacement.Insert([]string{"id"}, [][]scm.Scmer{{scm.NewInt(1)}}, nil, scm.NewNil(), false, nil)
			formula := fmt.Sprintf(`(lambda () (scan nil (table %q false %q false nil) (list) (list) (list) (lambda () true) (list "value") (lambda (acc value) (+ acc value)) 0 +))`, source.schema.Name, source.Name)
			computor := scm.Eval(scm.Read("replacement public computed cleanup", formula, true), &scm.Globalenv)
			nativeCreateColumn(NewTableScmer(replacement), scm.NewString("total"), scm.NewString("INT"), scm.NewSlice(nil),
				scm.NewSlice([]scm.Scmer{scm.NewString("temp"), scm.NewBool(true)}), scm.NewSlice(nil), computor, scm.NewNil())
			before := catalogDependencyCount(source, replacement)
			if before == 0 {
				t.Fatal("replacement lacks actual same-named generated dependencies")
			}
			// Preserve an unrelated user header, and a real decoded historical
			// runtime header whose target binding is deliberately unavailable.
			source.AddTrigger(TriggerDescription{Name: "unrelated_source_header", Timing: AfterUpdate,
				Func: buildFKProc(scm.NewBool(true))})
			legacySource, _ := CreateTable(nil, source.schema.Name, "unbound_source", Safe, false)
			legacySource.CreateColumn(nil, "id", "INT", nil, nil)
			removals, recognized := readSystemTriggerRemovals(cleanup.Func)
			if !recognized || len(removals) == 0 {
				t.Fatal("cleanup lacks finite actual dependency removals")
			}
			encoded, err := json.Marshal(TriggerDescription{Name: removals[0].name, Timing: AfterUpdate,
				IsSystem: true, Func: buildFKProc(scm.NewBool(true)), Acquire: unavailableTriggerTarget})
			if err != nil {
				t.Fatal(err)
			}
			var unbound TriggerDescription
			if err := json.Unmarshal(encoded, &unbound); err != nil || unbound.acquireTarget(nil) {
				t.Fatalf("historical runtime fixture became executable without binding: %v", err)
			}
			legacySource.AddTrigger(unbound)
			declared := catalogRowsFromTable(source)[catalogTriggers]
			if len(declared) != 1 || len(catalogRowsFromTable(legacySource)[catalogTriggers]) != 0 {
				t.Fatal("runtime catalog exclusion did not distinguish unrelated logical header")
			}
			// A delayed old native cleanup event cannot consume the new target.
			target.retireComputedDependencyHeaders(cleanup)
			if catalogDependencyCount(source, replacement) != before || calls.Load() != 1 || !reflect.DeepEqual(declared, catalogRowsFromTable(source)[catalogTriggers]) {
				t.Fatal("old cleanup removed replacement dependencies, changed logical metadata or replayed custom callback")
			}
			legacyHeaders := legacySource.GetTriggers(AfterUpdate, nil, nativeTriggerProfileFor(nil), nil)
			if len(legacyHeaders) != 1 || legacyHeaders[0].cacheTarget != nil || legacyHeaders[0].acquireTarget(nil) {
				t.Fatal("unknown historical header was removed or made executable")
			}
			source.Insert([]string{"id", "value"}, [][]scm.Scmer{{scm.NewInt(2), scm.NewInt(3)}}, nil, scm.NewNil(), false, nil)
			if catalogRuntimeDropTotal(replacement) != 7 {
				t.Fatal("replacement dependency no longer invalidated fresh computed values")
			}
		})
	}
}

func TestPublicComputedDropRollbackPreservesNativeDependenciesAndValues(t *testing.T) {
	target, source, _, calls := catalogPublicComputedCleanupFixture(t, "rollback", true)
	before := catalogDependencyCount(source, target)
	tx := NewTxContext(TxACID)
	DropTable(tx, target.schema.Name, target.Name, false)
	tx.Rollback()
	if target.schema.tables.Get(target.Name) != target || catalogDependencyCount(source, target) != before || calls.Load() != 0 || catalogRuntimeDropTotal(target) != 4 {
		t.Fatal("rollback lost its public target, native source dependencies or cached value")
	}
	source.Insert([]string{"id", "value"}, [][]scm.Scmer{{scm.NewInt(2), scm.NewInt(3)}}, nil, scm.NewNil(), false, nil)
	if catalogRuntimeDropTotal(target) != 7 {
		t.Fatal("rolled-back declaration no longer observes actual source changes")
	}
}

func TestLateActualSourceCacheDropPreservesReplacementAndUnboundLegacy(t *testing.T) {
	source, old, computed, oldCalls := catalogRuntimeDropFixture(t, "late-source-event")
	if !old.acquireColumnCacheUse(computed) {
		t.Fatal("cannot retain the actual old native cache generation")
	}
	oldHeld := true
	defer func() {
		if oldHeld {
			old.releaseColumnCacheUse(computed)
		}
	}()
	entered, resume := make(chan struct{}), make(chan struct{})
	resumed := false
	defer func() {
		if !resumed {
			close(resume)
		}
	}()
	var tx *TxContext
	barrier := TriggerDescription{Name: "pause-before-native-source-drop", Timing: AfterDropTable, Hidden: true,
		Func: scm.NewFunc(func(...scm.Scmer) scm.Scmer {
			if tx.hasSchemaWriter(source.schema) {
				panic("source lifecycle ran before original schema authority release")
			}
			close(entered)
			<-resume
			return scm.NewBool(true)
		})}
	release := barrier.bindCacheTarget(old)
	source.AddTrigger(barrier)
	release()
	// Exercise the exact deferred four-slot producer shape emitted by
	// prejoin_deferred_trigger as well as the actual native compute event.
	deferred := TriggerDescription{Name: ".prejoin:deferred|source|after_drop_table", Timing: AfterDropTable, Hidden: true, Priority: 100,
		FuncPlan: scm.NewSlice([]scm.Scmer{scm.NewSymbol("lambda"),
			scm.NewSlice([]scm.Scmer{scm.NewSymbol("OLD"), scm.NewSymbol("NEW"), scm.NewSymbol("session"), scm.NewSymbol("tx")}),
			scm.NewSlice([]scm.Scmer{scm.NewSymbol("droptable"), scm.NewString(old.schema.Name), scm.NewString(old.Name), scm.NewBool(true), fkTxExpr()})})}
	release = deferred.bindCacheTarget(old)
	source.AddTrigger(deferred)
	release()
	// A real decoded legacy runtime body has only a name, but no live binding.
	legacy := TriggerDescription{Name: ".prejoin:unbound|source|after_drop_table", Timing: AfterDropTable, Hidden: true,
		Acquire: unavailableTriggerTarget, Func: buildFKProc(scm.NewSlice([]scm.Scmer{scm.NewSymbol("droptable"),
			scm.NewString(old.schema.Name), scm.NewString(old.Name), scm.NewBool(true), fkTxExpr()}))}
	encoded, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	var restored TriggerDescription
	if err := json.Unmarshal(encoded, &restored); err != nil || restored.acquireTarget(nil) {
		t.Fatalf("legacy source body became executable without its binding: %v", err)
	}
	source.AddTrigger(restored)
	tx = NewTxContext(TxACID)
	DropTable(tx, source.schema.Name, source.Name, false)
	done := make(chan error, 1)
	go func() { done <- tx.Commit() }()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("source decision skipped the actual lifecycle barrier: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("source completion did not reach its ordinary callback phase")
	}
	// The source event list already selected the OLD cache. Detach that cache,
	// keep its actual users pinned, and publish the same canonical name anew.
	DropTable(nil, old.schema.Name, old.Name, false)
	if oldCalls.Load() != 1 || old.schema.tables.Get(old.Name) != nil {
		t.Fatal("actual old runtime DROP did not complete its explicit callbacks")
	}
	definitions := []scm.Scmer{
		scm.NewSlice([]scm.Scmer{scm.NewString("column"), scm.NewString("id"), scm.NewString("INT"), scm.NewSlice(nil), scm.NewSlice(nil)}),
		scm.NewSlice([]scm.Scmer{scm.NewString("column"), scm.NewString("value"), scm.NewString("INT"), scm.NewSlice(nil), scm.NewSlice(nil)}),
	}
	if !nativeCreateTable(scm.NewString(old.schema.Name), scm.NewString(old.Name), scm.NewSlice(definitions),
		scm.NewSlice([]scm.Scmer{scm.NewString("engine"), scm.NewString("cache"), scm.NewString("runtime_only"), scm.NewBool(true)}), scm.NewBool(false), scm.NewNil()).Bool() {
		t.Fatal("canonical replacement constructor did not create a new generation")
	}
	replacement := old.schema.tables.Get(old.Name)
	if replacement == nil || replacement == old || !replacement.RuntimeOnly || !replacement.acquireCacheUse() {
		t.Fatal("replacement did not publish its own native runtime identity")
	}
	defer replacement.releaseCacheUse()
	var replacementCalls atomic.Int32
	replacement.AddTrigger(TriggerDescription{Name: "replacement-must-survive-old-source-event", Timing: AfterDropTable,
		Func: scm.NewFunc(func(...scm.Scmer) scm.Scmer { replacementCalls.Add(1); return scm.NewBool(true) })})
	replacement.Insert([]string{"id", "value"}, [][]scm.Scmer{{scm.NewInt(2), scm.NewInt(9)}}, nil, scm.NewNil(), false, nil)
	t.Cleanup(func() {
		if replacement.schema.tables.Get(replacement.Name) == replacement {
			DropTable(nil, replacement.schema.Name, replacement.Name, true)
		}
		GlobalCache.Stat()
	})
	close(resume)
	resumed = true
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("late actual source event did not drain")
	}
	if old.schema.tables.Get(old.Name) != replacement || oldCalls.Load() != 1 || replacementCalls.Load() != 0 || atomic.LoadInt64(&old.cacheUsers) <= 0 {
		t.Fatal("late source/legacy body removed replacement, replayed callbacks, or destroyed pinned old input")
	}
	assertSchemaCompositionRows(t, replacement, nil, []string{"id", "value"}, [][]scm.Scmer{{scm.NewInt(2), scm.NewInt(9)}})
	old.releaseColumnCacheUse(computed)
	oldHeld = false
	GlobalCache.Stat()
	if atomic.LoadInt64(&old.cacheUsers) >= 0 || replacement.schema.tables.Get(replacement.Name) != replacement || replacementCalls.Load() != 0 {
		t.Fatal("old generation drain failed or erased replacement")
	}
}

func TestCustomCacheTargetBodyRunsFreshDDLAfterOriginalResourceDrain(t *testing.T) {
	source, cache, _, cacheCalls := catalogRuntimeDropFixture(t, "custom-source-event")
	related, _ := CreateTable(nil, source.schema.Name, "related_custom_target", Memory, false)
	related.CreateColumn(nil, "id", "INT", nil, nil)
	related.Insert([]string{"id"}, [][]scm.Scmer{{scm.NewInt(7)}}, nil, scm.NewNil(), false, nil)
	tx := NewTxContext(TxACID)
	related.Insert([]string{"id"}, [][]scm.Scmer{{scm.NewInt(8)}}, nil, scm.NewNil(), false, nil, tx)
	var customCalls atomic.Int32
	custom := TriggerDescription{Name: "arbitrary-cache-target-body", Timing: AfterDropTable, Hidden: true,
		Func: scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
			if !args[3].IsNil() || tx.hasSchemaWriter(source.schema) {
				panic("custom cache body borrowed the original committed schema writer")
			}
			resources := tx.resourceScope()
			resources.mu.Lock()
			closed := resources.closed && len(resources.entries) == 0
			resources.mu.Unlock()
			tx.schemas.memoryMu.Lock()
			tx.schemas.mu.Lock()
			retained := len(tx.schemas.undo) != 0 && tx.schemas.memoryBytes[source.schema] != 0
			tx.schemas.mu.Unlock()
			tx.schemas.memoryMu.Unlock()
			if !closed || !retained {
				panic("custom callback lost resource drain or original retained-schema memory ownership")
			}
			DropTable(nil, related.schema.Name, related.Name, false)
			customCalls.Add(1)
			return scm.NewBool(true)
		})}
	release := custom.bindCacheTarget(cache)
	source.AddTrigger(custom)
	release()
	DropTable(tx, source.schema.Name, source.Name, false)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if customCalls.Load() != 1 || cacheCalls.Load() != 1 || related.schema.tables.Get(related.Name) != nil || source.schema.tables.Get(source.Name) != nil {
		t.Fatal("custom body was rewritten/skipped or could not perform its fresh public DDL")
	}
	tx.schemas.memoryMu.Lock()
	tx.schemas.mu.Lock()
	retained := len(tx.schemas.undo) != 0 || len(tx.schemas.memoryBytes) != 0
	tx.schemas.mu.Unlock()
	tx.schemas.memoryMu.Unlock()
	if retained {
		t.Fatal("completed custom phase retained schema graph memory")
	}
}

func schemaSourceCreate(t *testing.T, tx *TxContext, db *database, name string) *table {
	t.Helper()
	created, ok := CreateTable(tx, db.Name, name, Safe, false)
	if !ok || !created.CreateColumn(tx, "id", "INT", nil, nil) {
		t.Fatal("real original-T CREATE did not produce its complete declaration")
	}
	return created
}
func TestSchemaCreationSourceRejectsRawAfterCheckedAndDropLastSource(t *testing.T) {
	for _, mode := range []TxMode{TxACID, TxCursorStability} {
		t.Run(fmt.Sprint(mode), func(t *testing.T) {
			public, _ := createDurabilityTestTable(t, "schema-create-source-raw", 1)
			tx := NewTxContext(mode)
			tx.Session = scm.NewSession()
			scm.Apply(tx.Session, scm.NewString("username"), scm.NewString("root"))
			defer rollbackStatementAdmissionTransaction(tx)
			CreateDatabase("schema-create-source-foreign", false)
			foreign, _ := CreateTable(nil, "schema-create-source-foreign", "foreign_rows", Safe, false)
			foreign.CreateColumn(nil, "id", "INT", nil, nil)
			t.Cleanup(func() {
				foreign.schema.closeTransactionLog()
				databases.Remove(foreign.schema.Name)
				publishCatalogShards(foreign.schema.Name, nil)
			})
			created := schemaSourceCreate(t, tx, public.schema, "private_rows")
			cut := tx.schemas.creationSource.Load()
			if !cut.restricted() || !tx.ownsSchemaCreatedTable(created) {
				t.Fatal("first CREATE did not freeze its actual restricted source")
			}
			created.Insert([]string{"id"}, [][]scm.Scmer{{scm.NewInt(7)}}, nil, scm.NewNil(), false, nil, tx)
			raw := func() {
				public.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(99), scm.NewString("forbidden")}}, nil, scm.NewNil(), false, nil, tx)
			}
			if schemaSourceCaught(raw) != "catalog transaction mutations require an owned unpublished table" {
				t.Fatal("raw public writer acquired CREATE-first authority")
			}
			if failure := schemaSourceCaught(func() { schemaSourcePayload(public, tx, nativeMutationInsert, "wrong-event") }); failure != "private declaration input requires its checked UPDATE producer" {
				t.Fatalf("declared INSERT issued UPDATE: %v", failure)
			}
			foreignCalls := 0
			foreignFailure := schemaSourceCaught(func() {
				withTableMutation([]*table{foreign}, nativeMutationDescriptor{event: nativeMutationUpdate, columns: []string{"id"}}, tx, tx.Session,
					scm.NewFunc(func(...scm.Scmer) scm.Scmer { foreignCalls++; return scm.NewBool(true) }))
			})
			if foreignFailure != "catalog transaction mutations require an owned unpublished table" || foreignCalls != 0 || tx.Mode != mode || tx.State != TxActive {
				t.Fatal("CREATE-first source admitted a foreign producer callback or converted its actual mode")
			}
			if got := schemaSourcePayload(public, tx, nativeMutationUpdate, "checked"); got.Int() != 1 {
				t.Fatal("actual checked UPDATE did not affect its full input")
			}
			if schemaSourceCaught(raw) != "catalog transaction mutations require an owned unpublished table" {
				t.Fatal("later checked journals laundered a raw writer grant")
			}
			callerStatementScopeRows(t, public, tx, map[int64]string{1: "checked"})
			DropTable(tx, public.schema.Name, created.Name, false)
			if !tx.schemaCreationRowSource(public) || tx.ownsSchemaCreatedTable(created) || tx.schemas.creationSource.Load() != cut {
				t.Fatal("DROP lost introducing source provenance or retained stale created-table rights")
			}
			if got := schemaSourcePayload(public, tx, nativeMutationUpdate, "checked-after-drop"); got.Int() != 1 {
				t.Fatal("DROP last source blocked a proper same-DB checked continuation")
			}
			callerStatementScopeRows(t, public, tx, map[int64]string{1: "checked-after-drop"})
			if schemaSourceCaught(raw) != "catalog transaction mutations require an owned unpublished table" {
				t.Fatal("DROP last source upgraded the raw public profile")
			}
			successor := schemaSourceCreate(t, tx, public.schema, "private_rows")
			if successor == created || successor.RuntimeIdentity == created.RuntimeIdentity || tx.schemas.creationSource.Load() != cut {
				t.Fatal("same spelling rebound an old generation/source")
			}
			if schemaSourceCaught(func() {
				created.Insert([]string{"id"}, [][]scm.Scmer{{scm.NewInt(99)}}, nil, scm.NewNil(), false, nil, tx)
			}) == nil {
				t.Fatal("dropped created generation still admitted rows")
			}
			if got := schemaSourcePayload(public, tx, nativeMutationUpdate, "successor-source"); got.Int() != 1 {
				t.Fatal("new actual created generation lost its valid checked source")
			}
			tx.Rollback()
			callerStatementScopeRows(t, public, nil, map[int64]string{1: "row-00000001"})
			if tx.schemas.creationSource.Load() != nil || created.creator.Load() != nil || successor.creator.Load() != nil || public.schema.tables.Get("private_rows") != nil {
				t.Fatal("original decision retained a source or creator transaction graph")
			}
		})
	}
}

func TestSchemaCreationSourceRewindRequiresRealFreshOrdinaryProducer(t *testing.T) {
	for _, renewal := range []string{"none", "checked", "raw"} {
		t.Run(renewal, func(t *testing.T) {
			public, _ := createDurabilityTestTable(t, "schema-create-source-rewind", 1)
			tx := statementAdmissionTransaction(false)
			defer rollbackStatementAdmissionTransaction(tx)
			before := tx.CreateSavepoint()
			created := schemaSourceCreate(t, tx, public.schema, "reused_name")
			schemaSourcePayload(public, tx, nativeMutationUpdate, "derived-after-create")
			callerStatementScopeRows(t, public, tx, map[int64]string{1: "derived-after-create"})
			tx.RollbackToSavepoint(before)
			if tx.schemas.creationSource.Load() != nil || created.creator.Load() != nil || !created.retired.Load() {
				t.Fatal("schema rewind retained a phantom source/generation")
			}
			callerStatementScopeRows(t, public, tx, map[int64]string{1: "row-00000001"})
			if renewal == "checked" {
				// No row effect at all: the actual target/producer owner, not a mode pin
				// or a pre-existing derived resource, establishes ordinary source rights.
				withTableMutation([]*table{public}, nativeMutationDescriptor{event: nativeMutationUpdate, columns: []string{"payload"}}, tx, tx.Session,
					scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewInt(0) }))
			} else if renewal == "raw" {
				if got := public.Insert([]string{"id", "payload"}, [][]scm.Scmer{}, nil, scm.NewNil(), false, nil, tx); got != 0 {
					t.Fatal("raw zero-row source produced rows")
				}
			}
			successor := schemaSourceCreate(t, tx, public.schema, "reused_name")
			cut := tx.schemas.creationSource.Load()
			if cut == nil || cut.restricted() == (renewal != "none") {
				t.Fatal("source cut confused retained derived lease with a true fresh zero-row producer")
			}
			attempt := func() {
				public.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(16), scm.NewString("ordinary")}}, nil, scm.NewNil(), false, nil, tx)
			}
			failure := schemaSourceCaught(attempt)
			if renewal != "none" {
				if failure != nil {
					t.Fatalf("real prior zero-row producer lost ordinary admission: %v", failure)
				}
				callerStatementScopeRows(t, public, tx, map[int64]string{1: "row-00000001", 16: "ordinary"})
			} else {
				if failure != "catalog transaction mutations require an owned unpublished table" {
					t.Fatalf("retained derived resource became ordinary source: %v", failure)
				}
				callerStatementScopeRows(t, public, tx, map[int64]string{1: "row-00000001"})
			}
			if schemaSourceCaught(func() {
				created.Insert([]string{"id"}, [][]scm.Scmer{{scm.NewInt(99)}}, nil, scm.NewNil(), false, nil, tx)
			}) == nil {
				t.Fatal("rewound stale generation mutated its successor")
			}
			tx.Rollback()
			callerStatementScopeRows(t, public, nil, map[int64]string{1: "row-00000001"})
			if successor.creator.Load() != nil || public.schema.tables.Get("reused_name") != nil {
				t.Fatal("source/creator did not retire with its actual original decision")
			}
		})
	}
}

func TestSchemaCreationSourceSharesOneRetainedProvenanceAndReleases(t *testing.T) {
	public, _ := createDurabilityTestTable(t, "schema-create-source-memory", 1)
	tx := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(tx)
	withTableMutation([]*table{public}, nativeMutationDescriptor{event: nativeMutationUpdate, columns: []string{"payload"}}, tx, tx.Session,
		scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewInt(0) }))
	first := schemaSourceCreate(t, tx, public.schema, "first_created")
	source := tx.schemas.creationSource.Load()
	if source == nil || source.restricted() || len(source.ordinary) != 1 || source.ordinary[0] != public {
		t.Fatal("zero-row actual ordinary owner was not captured exactly")
	}
	first.Insert([]string{"id"}, [][]scm.Scmer{{scm.NewInt(7)}}, nil, scm.NewNil(), false, nil, tx)
	second := schemaSourceCreate(t, tx, public.schema, "second_created")
	if tx.schemas.creationSource.Load() != source {
		t.Fatal("second CREATE recomputed/duplicated its original source cut")
	}
	graph := new(schemaMemoryGraph)
	tx.schemas.mu.Lock()
	for _, projection := range tx.schemas.undo {
		if projection.created {
			graph.projection(projection, true)
		}
	}
	tx.schemas.mu.Unlock()
	sourceObjects := 0
	for key := range graph.objects {
		if key.pointer == unsafe.Pointer(source) {
			sourceObjects++
		}
	}
	if sourceObjects != 1 {
		t.Fatal("shared source provenance was not counted once by actual pointer")
	}
	tx.refreshSchemaMemory()
	if public.schema.metadataMemoryBytes.Load() == 0 {
		t.Fatal("retained source/header owner was not charged")
	}
	tx.Rollback()
	if source.transactionID == 0 || first.creator.Load() != nil || second.creator.Load() != nil || tx.schemas.creationSource.Load() != nil || tx.schemas.memoryBytes != nil {
		t.Fatal("source accounting/public creator retained after original rollback")
	}
	// TestSchemaAndDataUseOneCrossDatabaseDecision remains byte-identical and
	// separately exercises both modes, actual mixed data, acceptance and recovery.
}

// Hosted-only: the live relational projection must retain the CHECK recipe's
// native identity while reconstructing its process-local executable timings.
func TestCatalogCheckProjectionRetainsNativeEnforcementAndPendingRecipe(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "catalog_check_projection", 0)
	language := "catalog-check-projection-test"
	registerTriggerLanguage(language, scm.NewFunc(func(...scm.Scmer) scm.Scmer {
		return scm.Eval(scm.Read(t.Name(), `(lambda (OLD NEW session tx) (if (nil? (NEW "id")) true (>= (NEW "id") 0)))`, false), &scm.Globalenv)
	}), false, true)
	t.Cleanup(func() {
		triggerLanguageCompilers.Lock()
		delete(triggerLanguageCompilers.byName, language)
		triggerLanguageCompilers.Unlock()
	})
	tx := NewTxContext(TxACID)
	tx.Session = scm.NewSession()
	scm.Apply(tx.Session, scm.NewString("username"), scm.NewString("root"))
	defer rollbackStatementAdmissionTransaction(tx)
	tx.stageCatalogCheck(target, ownCheckDeclaration("CK_projected_id", language, "id >= 0", []string{"id"}))
	if len(target.Checks) != 1 || len(target.Triggers) != 2 || !target.hasCheckConstraints.Load() {
		t.Fatal("catalog projection lost the actual CHECK declaration or native timings")
	}
	definition := target.Checks[0]
	if state := tx.schemaCheckStates(target)[definition]; state.definition != definition || !state.enabled || !state.trusted {
		t.Fatal("projection detached pending state from its same immutable CHECK recipe")
	}
	assertPredicate := func() {
		t.Helper()
		for _, timing := range []TriggerTiming{BeforeInsert, BeforeUpdate} {
			programs := target.GetTriggers(timing, nil, nativeTriggerProfileFor(tx), nil)
			if len(programs) != 1 || programs[0].checkDefinition != definition || programs[0].Func.IsNil() ||
				(timing == BeforeInsert && !programs[0].needsFinalInsertValues) || (timing == BeforeUpdate && !programs[0].needsFinalUpdateValues) {
				t.Fatal("projected CHECK is not bound to its exact native final-value timing")
			}
			row := scm.NewFastDictValue(1)
			row.Set(scm.NewString("id"), scm.NewInt(-1), nil)
			failure := schemaSourceCaught(func() {
				scm.Apply(programs[0].Func, scm.NewNil(), scm.NewFastDict(row), tx.Session, txContextScmer(tx))
			})
			diagnostic := scm.FromAny(failure)
			if !diagnostic.IsSlice() || len(diagnostic.Slice()) != 4 || diagnostic.Slice()[0].String() != "constraint-violation" ||
				diagnostic.Slice()[1].String() != "check" || diagnostic.Slice()[2].String() != definition.Id {
				t.Fatalf("negative actual predicate did not retain native CHECK violation: %v", failure)
			}
			row.Set(scm.NewString("id"), scm.NewNil(), nil)
			scm.Apply(programs[0].Func, scm.NewNil(), scm.NewFastDict(row), tx.Session, txContextScmer(tx))
		}
	}
	assertPredicate()
	point := tx.CreateSavepoint()
	tx.stageConstraintState(target, []string{definition.Id}, false, false, false)
	if state := tx.schemaCheckStates(target)[definition]; state.enabled || state.trusted || len(target.Triggers) != 0 || target.Checks[0] != definition {
		t.Fatal("catalog projection changed the pending disabled state or recipe identity")
	}
	projectedRows := catalogRowsFromTable(target, tx)
	if len(projectedRows[catalogChecks]) != 1 || !catalogTestField(projectedRows[catalogChecks][0], catalogChecks, "disabled").Bool() ||
		!catalogTestField(projectedRows[catalogChecks][0], catalogChecks, "not_trusted").Bool() {
		t.Fatal("pending CHECK relation lost its authoritative disabled/trusted flags")
	}
	requirePanic(t, tx.requireSchemaChecksReady)
	tx.RollbackToSavepoint(point)
	if target.Checks[0] != definition || len(target.Triggers) != 2 {
		t.Fatal("savepoint did not restore the original CHECK and its native timings")
	}
	assertPredicate()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// An unrelated declaration reprojects the same CHECK. Its source remains
	// authoritative, and the next use recompiles outside publication locks.
	if !target.CreateColumn(nil, "unrelated", "INT", nil, nil) || target.Checks[0] != definition {
		t.Fatal("ordinary catalog projection replaced the equivalent CHECK recipe")
	}
	tx = NewTxContext(TxACID)
	tx.Session = scm.NewSession()
	defer rollbackStatementAdmissionTransaction(tx)
	scm.Apply(tx.Session, scm.NewString("username"), scm.NewString("root"))
	assertPredicate()
	tx.Rollback()
}

func TestCatalogCheckProjectionUsesAuthoritativeStateAndRefusesForeignHeaders(t *testing.T) {
	current := ownCheckDeclaration("CK_projection_contract", "trusted-check-language", "id >= 0", []string{"id"})
	target := &table{Name: "projection_contract", RuntimeIdentity: "same-generation", Checks: []*checkDeclaration{current}}
	rows := catalogRows{}
	identity := []scm.Scmer{scm.NewString(target.Name), scm.NewInt(0)}
	rows.addRecord(catalogChecks, "projection_test", identity, catalogCheckRecord{checkDeclaration: current})
	projection := &table{RuntimeIdentity: target.RuntimeIdentity, Checks: []*checkDeclaration{
		ownCheckDeclaration(current.Id, current.Language, current.Source, current.Columns),
	}}
	// The authoritative CHECK relation alone owns reconstruction. No stored
	// compiled procedure or forged trigger-name row is needed to enforce it.
	target.projectCatalogCheckHeaders(projection, &rows)
	if projection.Checks[0] != current || len(projection.Triggers) != 2 || !projection.Triggers[0].needsFinalInsertValues || !projection.Triggers[1].needsFinalUpdateValues {
		t.Fatal("native CHECK projection lost its recipe or final-value timing contract")
	}
	for _, trigger := range projection.Triggers {
		if trigger.checkDefinition != current || !trigger.Func.IsNil() {
			t.Fatal("projection decoded or executed an untrusted callback")
		}
	}
	malicious := checkTriggerHeader(current, BeforeUpdate)
	malicious.Source = "arbitrary body with protected CHECK spelling"
	refused := &table{RuntimeIdentity: target.RuntimeIdentity, Checks: []*checkDeclaration{current}, Triggers: []TriggerDescription{malicious}}
	requirePanic(t, func() { target.projectCatalogCheckHeaders(refused, &rows) })
	if target.Checks[0] != current || len(target.Triggers) != 0 {
		t.Fatal("refused CHECK collision partially published runtime metadata")
	}
	disabled := catalogRows{}
	disabled.addRecord(catalogChecks, "projection_test", identity, catalogCheckRecord{checkDeclaration: current, Disabled: true, NotTrusted: true})
	disabledProjection := &table{RuntimeIdentity: target.RuntimeIdentity, Checks: []*checkDeclaration{current}}
	target.projectCatalogCheckHeaders(disabledProjection, &disabled)
	if disabledProjection.Checks[0] != current || len(disabledProjection.Triggers) != 0 {
		t.Fatal("disabled authoritative CHECK row acquired active native headers")
	}
}

// Hosted-only: a descriptive CHECK-state overlay is not a replacement native
// declaration cut. Its actual selector must attest the unchanged canonical base
// BEFORE projection, including after CREATE-first original-T schema changes.
func TestCreationInputBindsPendingCheckOverlayToExactNativeBase(t *testing.T) {
	for _, mode := range []TxMode{TxCursorStability, TxACID} {
		t.Run(fmt.Sprint(mode), func(t *testing.T) {
			public, _ := createDurabilityTestTable(t, "creation_check_overlay_cut", 0)
			language := "creation-check-overlay-cut-test"
			registerTriggerLanguage(language, scm.NewFunc(func(...scm.Scmer) scm.Scmer {
				return scm.Eval(scm.Read(t.Name(), `(lambda (OLD NEW session tx) (if (nil? (NEW "id")) true (>= (NEW "id") 0)))`, false), &scm.Globalenv)
			}), false, true)
			t.Cleanup(func() {
				triggerLanguageCompilers.Lock()
				delete(triggerLanguageCompilers.byName, language)
				triggerLanguageCompilers.Unlock()
			})
			tx := NewTxContext(mode)
			tx.Session = scm.NewSession()
			scm.Apply(tx.Session, scm.NewString("username"), scm.NewString("root"))
			defer rollbackStatementAdmissionTransaction(tx)
			created := schemaSourceCreate(t, tx, public.schema, "pending_checked")
			created.Insert([]string{"id"}, [][]scm.Scmer{{scm.NewInt(1)}}, nil, scm.NewNil(), false, nil, tx)
			tx.stageCatalogCheck(created, ownCheckDeclaration("CK_creation_pending", language, "id >= 0", []string{"id"}))
			definition := created.Checks[0]
			tx.stageConstraintState(created, []string{definition.Id}, false, false, false)
			base := created.showColumnsSnapshot.Load()
			selected := created.declarationMetadataForTx(tx, base)
			if selected == nil || selected == base || selected.metadata.declarations == base.metadata.declarations ||
				selected.metadata.columnNames != base.metadata.columnNames || tx.schemaCheckStates(created)[definition].enabled {
				t.Fatal("original-T CHECK overlay did not retain its exact native column cut")
			}
			requirePanic(t, func() { created.declarationMetadataForTx(tx, public.showColumnsSnapshot.Load()) })
			if !created.CreateColumn(tx, "extra", "INT", nil, nil) {
				t.Fatal("original schema owner could not add its independent declaration")
			}
			requirePanic(t, func() { created.declarationMetadataForTx(tx, base) })
			current := created.showColumnsSnapshot.Load()
			if created.declarationMetadataForTx(tx, current).metadata.columnNames != current.metadata.columnNames {
				t.Fatal("fresh exact base cut did not select its actual columns")
			}
			changed := withTableMutation([]*table{created}, nativeMutationDescriptor{event: nativeMutationUpdate, columns: []string{"id"}}, tx, tx.Session,
				scm.NewFunc(func(a ...scm.Scmer) scm.Scmer {
					binding := scmerToTxContext(a[0])
					return created.scan(binding, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil, nil,
						scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewBool(true) }), []string{"$update"},
						scm.NewFunc(func(row ...scm.Scmer) scm.Scmer {
							scm.Apply(row[1], scm.NewSlice([]scm.Scmer{scm.NewString("id"), scm.NewInt(-1)}))
							return scm.NewInt(row[0].Int() + 1)
						}), scm.NewInt(0), scm.NewFunc(func(v ...scm.Scmer) scm.Scmer { return scm.NewInt(v[0].Int() + v[1].Int()) }), false)
				}))
			if changed.Int() != 1 || tx.State != TxActive || tx.Mode != mode || created.Checks[0] != definition || len(created.Triggers) != 0 {
				t.Fatal("proper checked UPDATE lost pending disabled state, original mode or source ownership")
			}
			var ids []int64
			created.scan(tx, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil, nil,
				scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewBool(true) }), []string{"id"},
				scm.NewFunc(func(row ...scm.Scmer) scm.Scmer { ids = append(ids, row[1].Int()); return scm.NewNil() }),
				scm.NewNil(), scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewNil() }), false)
			if !reflect.DeepEqual(ids, []int64{-1}) {
				t.Fatalf("full native pending rows = %v; want [-1]", ids)
			}
			tx.Rollback()
			if public.schema.tables.Get(created.Name) != nil {
				t.Fatal("original rollback retained the CREATE-first schema generation")
			}
		})
	}
}

func TestCatalogReplicaAdmissionPreservesCompressedBooleans(t *testing.T) {
	const schema = "catalog-boolean-admission"
	rows := catalogRowsFromDocument([]byte(`{"name":"catalog-boolean-admission","tables":{"items":{"Name":"items","Columns":[{"Name":"id","Typ":"INT","AllowNull":false},{"Name":"payload","Typ":"INT","AllowNull":true}]}}}`))[catalogColumns]
	if len(rows) != 2 {
		t.Fatal("fixture must include both Boolean nullability declarations")
	}
	fields := catalogRelations[catalogColumns].columns()
	compressed := make([][]scm.Scmer, len(rows))
	for i := range compressed {
		compressed[i] = make([]scm.Scmer, len(fields))
	}
	allowNull := -1
	for column, field := range fields {
		if field.column == "allow_null" {
			allowNull = column
		}
		storage := buildViaCompression(len(rows), func(i int) scm.Scmer { return rows[i][column] })
		restored := serializeDeserialize(storage)
		if restored == nil {
			t.Fatalf("catalog field %s has no persisted reader", field.column)
		}
		for i := range compressed {
			compressed[i][column] = restored.GetValue(uint32(i))
		}
	}
	if allowNull < 0 || !compressed[0][allowNull].IsBool() || !compressed[1][allowNull].IsBool() || compressed[0][allowNull].Bool() || !compressed[1][allowNull].Bool() {
		t.Fatal("compressed catalog changed declared Boolean values or kinds")
	}
	if err := validateReplicaCatalogRows(schema, catalogColumns, compressed); err != nil {
		t.Fatal("valid compressed declarations were rejected", err)
	}
	for _, invalid := range []scm.Scmer{scm.NewInt(0), scm.NewFloat(0), scm.NewString("false")} {
		compressed[0][allowNull] = invalid
		if err := validateReplicaCatalogRows(schema, catalogColumns, compressed); err == nil {
			t.Fatalf("malformed Boolean catalog value was admitted: %v", invalid)
		}
	}
}

func TestCatalogDeclarationEpochIgnoresAllocatorObservations(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "catalog-allocator-declaration-epoch", 0)
	allocatorObservation := func(rows catalogRows) scm.Scmer {
		for _, row := range rows[catalogTables] {
			if catalogTableName(row) == tbl.Name {
				return catalogTestField(row, catalogTables, "allocator")
			}
		}
		t.Fatal("fixture table missing from its actual catalog")
		return scm.NewNil()
	}
	if tbl.allocatorSnapshot() == nil {
		t.Fatal("fixture did not publish actual allocator provenance")
	}
	// Reservations update the allocator owner; its catalog row is published by
	// the ordinary checkpoint. Observe that real publication, not an old row.
	tbl.schema.save(nil, nil, tbl)
	rows := tbl.schema.catalogRowsLocked(nil)
	before := catalogDefinitionRevision(&rows)
	allocator := allocatorObservation(rows)
	for _, count := range []uint64{1, 8, 4096} {
		tbl.reserveLocalAutoIncrement(tableIDExplicit{}, count)
		tbl.schema.save(nil, nil, tbl)
		rows = tbl.schema.catalogRowsLocked(nil)
		current := allocatorObservation(rows)
		if scm.Equal(allocator, current) {
			t.Fatalf("reservation of %d did not change persisted allocator observations", count)
		}
		allocator = current
		if catalogDefinitionRevision(&rows) != before {
			t.Fatal("row allocator observations invalidated SQL declarations")
		}
	}
	for _, row := range rows[catalogColumns] {
		if catalogTestField(row, catalogColumns, "table_name").String() != tbl.Name {
			continue
		}
		for i, field := range catalogRelations[catalogColumns].columns() {
			if field.key == "Comment" {
				row[i] = scm.NewString("changed declaration")
				if catalogDefinitionRevision(&rows) == before {
					t.Fatal("actual column declaration lost its semantic guard")
				}
				return
			}
		}
	}
	t.Fatal("missing fixture column declaration control")
}

func TestCatalogRowEncodingInDeclarationOrder(t *testing.T) {
	rows := catalogRowsFromDocument([]byte(catalogRoundTripDocument))
	encoder := catalogJSONEncoder{strings: make(map[string]json.RawMessage)}
	for id, group := range rows {
		relation := catalogRelationID(id)
		for _, row := range group {
			record := encoder.record(relation, row)
			var fields []string
			for _, field := range catalogRelations[relation].fields {
				if value, ok := record[field.key]; ok {
					key, err := json.Marshal(field.key)
					if err != nil {
						t.Fatal(err)
					}
					fields = append(fields, string(key)+":"+string(value))
				}
			}
			want := "{" + strings.Join(fields, ",") + "}"
			if got := encoder.appendRow(relation, row); string(got) != want {
				t.Fatalf("%s: got %s, want %s", catalogRelations[relation].name, got, want)
			}
		}
	}
}

func TestCatalogBufferedKeyMatchesLiteralText(t *testing.T) {
	payload := strings.Repeat("Größe <&>\x00", 80)
	texts := []string{"", payload, payload + "a", "b" + payload, payload + payload}
	buffer, offsets := scm.BuildStringConcatBuffer(texts)
	fields := []catalogField{{kind: catalogText}, {kind: catalogJSON}, {kind: catalogInt}}
	for i, text := range texts {
		literal := scm.NewString(text)
		compressed := scm.NewBufferString(buffer, offsets[i])
		want := catalogRowKey(fields, []scm.Scmer{literal, literal, scm.NewInt(-10)})
		for _, capacity := range []int{0, len(want) + 1} {
			prefix := append(make([]byte, 0, capacity), 42)
			got := appendCatalogRowKey(prefix, fields, []scm.Scmer{compressed, compressed, scm.NewInt(-10)})
			if string(got) != "*"+want {
				t.Fatalf("catalog key differs for text %d and initial capacity %d", i, capacity)
			}
		}
	}
}

func TestCatalogListPreservesSnapshotAndKeyBytes(t *testing.T) {
	for _, items := range [][]scm.Scmer{
		{},
		{scm.NewInt(256)},
		{scm.NewInt(-1 << 63), scm.NewInt(0), scm.NewInt(1<<63 - 1)},
		{scm.NewString("<&>Größe"), scm.NewInt(-5), scm.NewNil(), scm.NewFloat(2.5), scm.NewSlice([]scm.Scmer{scm.NewInt(1)})},
	} {
		raw := make([]json.RawMessage, len(items))
		for i, item := range items {
			encoded, err := item.MarshalJSON()
			if err != nil {
				t.Fatal(err)
			}
			raw[i] = encoded
		}
		want := string(marshalCatalogRecords(raw))
		cell := scm.NewSlice(items)
		if got := string(catalogRaw(catalogList, cell)); got != want {
			t.Fatalf("snapshot %q, want %q", got, want)
		}
		got := catalogRowKey([]catalogField{{kind: catalogList}}, []scm.Scmer{cell})
		reference := catalogRowKey([]catalogField{{kind: catalogJSON}}, []scm.Scmer{scm.NewString(want)})
		if got != reference {
			t.Fatalf("catalog key differs for %q", want)
		}
	}
}

func TestCatalogProjectionKeepsUnchangedNameStorage(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "catalog-name-rewind", 0)
	db := tbl.schema
	db.schemalock.Lock()
	defer db.schemalock.Unlock()
	rows := db.catalogRowsLocked(nil)
	original := tbl.publishedName.Load()
	if original == nil || *original != "items" {
		t.Fatal("missing initial table name")
	}
	db.materializeCatalogTableLocked(tbl, &rows, scm.NewNil())
	if tbl.publishedName.Load() != original {
		t.Fatal("re-decoding an unchanged name detached it from its namespace")
	}
	// The catalog must still correct a runtime spelling that differs only in case.
	other := "Items"
	tbl.publishedName.Store(&other)
	db.materializeCatalogTableLocked(tbl, &rows, scm.NewNil())
	if tbl.rawVisibleName() != "items" {
		t.Fatal("catalog spelling did not replace a different runtime name")
	}
}

func TestSchemaRewindRetainsUnchangedColumnCapacity(t *testing.T) {
	current := make([]*column, 3, 4)
	for i, name := range []string{"id", "parent_id", "v"} {
		current[i] = &column{Name: name}
	}
	previous := schemaLogicalColumns(current)
	restored := schemaRestoreColumns(previous, current)
	if len(restored) != len(current) || cap(restored) != cap(current) || &restored[0] != &current[0] {
		t.Fatal("rewinding unchanged declarations replaced their backing storage")
	}
	runtime := &column{Name: "cached", RuntimeOnly: true}
	changed := []*column{current[0], runtime, current[1], {Name: "v"}}
	restored = schemaRestoreColumns(previous, changed)
	if len(restored) != 4 || restored[0] != previous[0] || restored[1] != runtime || restored[2] != previous[1] || restored[3] != previous[2] {
		t.Fatal("rewind lost a live runtime column or retained a replacement declaration")
	}
}
