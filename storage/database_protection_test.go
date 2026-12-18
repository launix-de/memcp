/*
Copyright (C) 2026  Carl-Philip Hänsch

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

import "testing"
import "strings"

import "github.com/launix-de/memcp/scm"

import "github.com/launix-de/NonLockingReadMap"

func requirePanic(t *testing.T, action func()) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Fatal("operation did not panic")
		}
	}()
	action()
}

func TestInternalDatabaseProtection(t *testing.T) {
	for _, schema := range []string{"system", "SYSTEM", "system_statistic"} {
		if databaseMaintenanceCapabilities(schema).canDrop {
			t.Errorf("databaseMaintenanceCapabilities(%q).canDrop = true, want false", schema)
		}
	}
	if !databaseMaintenanceCapabilities("application").canDrop {
		t.Fatal("application database must remain droppable")
	}
}

func TestInternalTableProtection(t *testing.T) {
	for _, test := range []struct {
		schema string
		table  string
	}{
		{schema: "system", table: "user"},
		{schema: "system_statistic", table: "logs"},
		{schema: "application", table: ".blobs"},
	} {
		if tableMaintenanceCapabilities(test.schema, test.table).canDrop {
			t.Errorf("tableMaintenanceCapabilities(%q, %q).canDrop = true, want false", test.schema, test.table)
		}
	}
	if !tableMaintenanceCapabilities("application", "logs").canDrop {
		t.Fatal("ordinary application tables must remain droppable")
	}
}

func TestMaintenanceCapabilityMatrix(t *testing.T) {
	catalog := tableMaintenanceCapabilities("system", "user")
	if catalog.canDrop || catalog.canTruncate || catalog.canRename || catalog.canAlter || catalog.canChangeEngine {
		t.Fatalf("system catalog has destructive capability: %+v", catalog)
	}

	telemetry := tableMaintenanceCapabilities("system_statistic", "logs")
	if telemetry.canDrop || !telemetry.canTruncate || telemetry.canRename || telemetry.canAlter || telemetry.canChangeEngine {
		t.Fatalf("telemetry capability matrix is invalid: %+v", telemetry)
	}

	user := tableMaintenanceCapabilities("application", "logs")
	if !user.canDrop || !user.canTruncate || !user.canRename || !user.canAlter || !user.canChangeEngine {
		t.Fatalf("user table capability matrix is unexpectedly restricted: %+v", user)
	}
}

func TestDropRefusesInternalObjectsBeforeMutation(t *testing.T) {
	oldSystem := databases.Get("system")
	db := newDatabase()
	db.Name = "system"
	db.tables = NonLockingReadMap.NewReadMap[string, *table]()
	db.tables.Set("user", &table{schema: db, Name: "user", PersistencyMode: Safe})
	databases.Set(db.Name, db)
	t.Cleanup(func() {
		databases.Remove("system")
		if oldSystem != nil {
			databases.Set(oldSystem.Name, oldSystem)
		}
	})

	requirePanic(t, func() { DropTable(nil, "system", "user", false) })
	if db.tables.Get("user") == nil {
		t.Fatal("protected table was removed")
	}
	requirePanic(t, func() {
		RenameTable(GetDatabase("system").GetTable("user"), "renamed_user", false, GetDatabase("system").GetTable("user").RuntimeIdentity, nil)
	})
	if db.tables.Get("user") == nil || db.tables.Get("renamed_user") != nil {
		t.Fatal("protected table was renamed")
	}
	requirePanic(t, func() { db.tables.Get("user").DropColumn(nil, "admin", scm.NewNil(), nil) })

	requirePanic(t, func() { DropDatabase("system", false) })
	if databases.Get("system") != db {
		t.Fatal("protected database was removed")
	}
}

func TestPublishedFoldedTableNames(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "tfoldednames", 0)
	db := tbl.schema
	before := db.catalogView().folded
	created, _ := CreateTable(nil, db.Name, "MixedName", Safe, false)
	if db.GetTable("mIXEDnAME", true) != created {
		t.Fatal("shared table lookup did not resolve its folded spelling")
	}
	if db.GetTable("mixedname", false) != nil {
		t.Fatal("folded lookup changed exact-case namespace semantics")
	}
	if _, exists := before["mixedname"]; exists {
		t.Fatal("namespace publication mutated a retained snapshot")
	}
	RenameTable(db.GetTable("MixedName"), "Renamed", false, db.GetTable("MixedName").RuntimeIdentity, nil)
	if db.GetTable("MIXEDNAME", true) != nil {
		t.Fatal("rename retained an obsolete name")
	}
	if db.GetTable("renamed", true) != created || *created.publishedName.Load() != "Renamed" {
		t.Fatal("rename did not publish its new spelling")
	}
	CreateTable(nil, db.Name, "RENAMED", Safe, false)
	requirePanic(t, func() { db.GetTable("Renamed", true) })
	if db.GetTable("Renamed", false) != created {
		t.Fatal("ambiguous folded names affected an exact-case caller")
	}
	DropTable(nil, db.Name, "RENAMED", false)
	if db.GetTable("RENAMED", true) != created {
		t.Fatal("DROP did not remove the folded-name ambiguity")
	}
	DropTable(nil, db.Name, "Renamed", false)
	if db.GetTable("renamed", true) != nil {
		t.Fatal("DROP retained a removed table")
	}
	unicodeTable, _ := CreateTable(nil, db.Name, "Key", Safe, false)
	if db.GetTable("KEY", true) != unicodeTable {
		t.Fatal("folded namespace does not match the existing Unicode identifier policy")
	}
}

func TestPublishedDatabaseIdentifierPolicy(t *testing.T) {
	first, second := newDatabase(), newDatabase()
	first.Name, second.Name = "CaseCatalog", "CASECATALOG"
	databases.Set(first.Name, first)
	defer databases.Remove(first.Name)
	if GetDatabase("casecatalog", true) != first || GetDatabase("casecatalog", false) != nil {
		t.Fatal("database comparison policy was not respected")
	}
	before := databases.folded.Load()
	databases.Set(second.Name, second)
	defer databases.Remove(second.Name)
	requirePanic(t, func() { GetDatabase("CaseCatalog", true) })
	if GetDatabase("CaseCatalog", false) != first {
		t.Fatal("folded ambiguity changed the exact catalog")
	}
	databases.Remove(second.Name)
	if GetDatabase("CASECATALOG", true) != first {
		t.Fatal("database removal did not remove folded ambiguity")
	}
	if (*before)["casecatalog"] != first.Name {
		t.Fatal("database publication mutated an existing snapshot")
	}
}

func TestFoldIdentifierPreservesSimpleFoldClasses(t *testing.T) {
	for _, pair := range [][2]string{
		{"Identifier", "IDENTIFIER"},
		{"Key", "KEY"},
		{"ſource", "SOURCE"},
		{"Σ", "ς"},
		{"Å", "å"},
		{"Identifierİ", "identifieri"},
		{"IdentifierI", "identifierı"},
	} {
		if got, want := scm.CaseFoldKey(pair[0]) == scm.CaseFoldKey(pair[1]), strings.EqualFold(pair[0], pair[1]); got != want {
			t.Errorf("scm.CaseFoldKey(%q) == scm.CaseFoldKey(%q) = %t, want %t", pair[0], pair[1], got, want)
		}
	}
	if got := scm.CaseFoldKey("Key"); got != "key" {
		t.Fatalf("ASCII folding convention changed for Kelvin class: %q", got)
	}
}

func TestIdentifierDirectoriesKeepDottedIDistinct(t *testing.T) {
	unicodeDB, asciiDB := newDatabase(), newDatabase()
	unicodeDB.Name, asciiDB.Name = "UnicodeFoldİ", "UnicodeFoldi"
	for _, db := range []*database{unicodeDB, asciiDB} {
		// This fixture owns an already loaded, unpublished directory and needs
		// no persistence or lazy-load work to exercise metadata lookup.
		db.loadOnce.Do(func() {})
		previous := databases.Get(db.Name)
		t.Cleanup(func() {
			databases.Remove(db.Name)
			if previous != nil {
				databases.Set(db.Name, previous)
			}
		})
	}

	databases.Set(unicodeDB.Name, unicodeDB)
	if GetDatabase("unicodefoldi", true) != nil {
		t.Fatal("database lookup merged dotted I with ASCII i")
	}
	databases.Set(asciiDB.Name, asciiDB)
	if GetDatabase("UNICODEFOLDİ", true) != unicodeDB || GetDatabase("UNICODEFOLDI", true) != asciiDB {
		t.Fatal("distinct database fold classes collided")
	}

	unicodeTable := &table{Name: "Identifierİ", schema: unicodeDB}
	unicodeDB.tables.Set(unicodeTable.Name, unicodeTable)
	unicodeDB.publishTableNamesLocked(unicodeDB.catalogView().pendingNames)
	if unicodeDB.GetTable("identifieri", true) != nil {
		t.Fatal("table lookup merged dotted I with ASCII i")
	}
	asciiTable := &table{Name: "Identifieri", schema: unicodeDB}
	unicodeDB.tables.Set(asciiTable.Name, asciiTable)
	unicodeDB.publishTableNamesLocked(unicodeDB.catalogView().pendingNames)
	if unicodeDB.GetTable("IDENTIFIERİ", true) != unicodeTable || unicodeDB.GetTable("IDENTIFIERI", true) != asciiTable {
		t.Fatal("distinct table fold classes collided")
	}

	columns := showColumnsTestTable(1)
	columns.Columns[0].Name = "Identifierİ"
	columns.publishShowColumnsSnapshot(false)
	if !columns.ShowColumn("identifieri", true, nil).IsNil() {
		t.Fatal("column metadata lookup merged dotted I with ASCII i")
	}
	if _, exists := columns.ResolveColumnName("identifieri", true); exists {
		t.Fatal("column-name lookup merged dotted I with ASCII i")
	}
	columns.Columns = append(columns.Columns, &column{Name: "Identifieri", Typ: "VARCHAR", AllowNull: true})
	columns.publishShowColumnsSnapshot(false)
	for _, name := range []string{"Identifierİ", "Identifieri"} {
		if got := showColumnProperty(columns.ShowColumn(strings.ToUpper(name), true, nil), "Field"); got.IsNil() || got.String() != name {
			t.Fatalf("distinct column fold classes collided: lookup %q returned %v", name, got)
		}
		if got, exists := columns.ResolveColumnName(strings.ToUpper(name), true); !exists || got != name {
			t.Fatalf("distinct column-name fold classes collided: lookup %q returned %q, %t", name, got, exists)
		}
	}
}

func TestPersistedTableCallABIUpgradePreservesData(t *testing.T) {
	legacy := scm.NewSlice([]scm.Scmer{scm.NewSymbol("table"),
		scm.NewString("memcp-tests"), scm.NewString("items")})
	quoted := scm.NewSlice([]scm.Scmer{scm.NewSymbol("quote"), legacy})
	if upgradePersistedTableCalls(quoted) != quoted {
		t.Fatal("ABI upgrade rewrote a quoted data value")
	}
	original := scm.NewProcStruct(scm.Proc{Params: scm.NewSlice(nil), Body: legacy, En: &scm.Globalenv})
	restored := upgradePersistedTableCalls(original)
	body := restored.Proc().Body.Slice()
	if len(body) != 6 || body[2].Bool() || body[4].Bool() || !body[5].IsNil() || scm.String(body[3]) != "items" {
		t.Fatal("stored executable table reference did not migrate to explicit policies")
	}
	if len(original.Proc().Body.Slice()) != 3 {
		t.Fatal("ABI upgrade mutated the source definition")
	}
	if upgradePersistedTableCalls(restored) != restored {
		t.Fatal("ABI upgrade did not preserve a current definition")
	}
	shadowed := scm.NewProcStruct(scm.Proc{Params: scm.NewSlice([]scm.Scmer{scm.NewSymbol("table")}),
		Body: legacy, En: &scm.Globalenv})
	if upgradePersistedTableCalls(shadowed) != shadowed {
		t.Fatal("ABI upgrade rewrote an invocation of a lexical parameter")
	}

	definition := &table{Name: "items",
		Triggers: []TriggerDescription{{Language: "scheme", Source: "(lambda () (table \"memcp-tests\" \"items\"))"}}}
	definition.OnInit.Store(&original)
	invalidatePersistedPlannerCodeAfterLoad(definition)
	if len(definition.OnInit.Load().Proc().Body.Slice()) != 6 {
		t.Fatal("load did not upgrade the existing initialization callback")
	}
	source := scm.Read("upgraded trigger", definition.Triggers[0].Source, true).WithoutSourceInfo().Slice()
	if len(source[2].WithoutSourceInfo().Slice()) != 6 {
		t.Fatal("load did not upgrade the authoritative Scheme trigger source")
	}
}

func TestPersistedTableCallABIUpgradeRespectsLocalBindings(t *testing.T) {
	for _, source := range []string{
		`(lambda () (begin (define table (lambda (a b) (+ a b))) (table 1 2)))`,
		`(lambda () (begin (set table (lambda (a b) (+ a b))) (table 1 2)))`,
		`(lambda () (begin (define unused (!begin (define table (lambda (a b) (+ a b))) 0)) (table 1 2)))`,
		`(lambda () (begin (define table (lambda (a b) (if (equal? a 0) b (table (- a 1) (+ b 1))))) (table 1 2)))`,
		`(lambda () (match (lambda (a b) (+ a b)) table (table 1 2)))`,
	} {
		t.Run(source, func(t *testing.T) {
			original := scm.Read("local table binding", source, true)
			restored := upgradePersistedTableCalls(original)
			if value := scm.Apply(scm.Eval(restored, &scm.Globalenv)); value.Int() != 3 {
				t.Fatalf("restored local call = %s, want 3", scm.String(value))
			}
		})
	}
}

func TestPersistedTableCallABIUpgradeRetainsNativeBindings(t *testing.T) {
	en := scm.Env{Vars: scm.Vars{scm.Symbol("table"): scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
		if len(args) != 5 || args[1].Bool() || args[3].Bool() || !args[4].IsNil() {
			t.Fatal("native reference did not receive explicit exact-name policies")
		}
		return scm.NewInt(42)
	})}, Outer: &scm.Globalenv}
	for _, source := range []string{
		`(lambda () (begin (define before (table "memcp-tests" "items")) (define table (lambda (a b) (+ a b))) (+ before (table 1 2))))`,
		`(lambda () (+ (begin (define table (lambda (a b) (+ a b))) (table 1 2)) (table "memcp-tests" "items")))`,
		`(lambda () (begin (define table (table "memcp-tests" "items")) (+ table 3)))`,
		`(lambda () (+ 3 (if false (define table (lambda (a b) (+ a b))) (table "memcp-tests" "items"))))`,
		`(lambda () (+ 3 (match table (eval table) (table "memcp-tests" "items"))))`,
		`(lambda () (match nil (eval (table "memcp-tests" "items")) 3 _ 45))`,
		`(lambda () (match (list 42) (list (eval (table "memcp-tests" "items"))) 45 _ 0))`,
	} {
		t.Run(source, func(t *testing.T) {
			restored := upgradePersistedTableCalls(scm.Read("native table binding", source, true))
			if value := scm.Apply(scm.Eval(restored, &en)); value.Int() != 45 {
				t.Fatalf("restored native/local result = %s, want 45", scm.String(value))
			}
		})
	}
}

func TestPersistedTableCallABIUpgradeRetainsCapturedBinding(t *testing.T) {
	original := scm.Eval(scm.Read("captured table", `(begin
		(define table (lambda (a b) (+ a b)))
		(lambda () (table 1 2)))`, true), &scm.Globalenv)
	if restored := upgradePersistedTableCalls(original); restored != original {
		t.Fatal("restored callback replaced a lexical capture of table")
	}
	if value := scm.Apply(original); value.Int() != 3 {
		t.Fatalf("captured call = %s, want 3", scm.String(value))
	}
}

func TestPersistedTableCallABIUpgradeRejectsAmbiguousRebinding(t *testing.T) {
	// Either arm can run in the same scope. Guessing a callable's ABI here
	// could corrupt an unrelated function; require an explicit source update.
	original := scm.Read("conditional table binding", `(lambda (condition) (begin
		(if condition (define table (lambda (a b) (+ a b))))
		(table 1 2)))`, true)
	requirePanic(t, func() { upgradePersistedTableCalls(original) })
}

// Point lookup must not load database/table contents or freeze a DDL-sensitive
// answer while compiling a constant-name expression.
func TestDatabaseNameBuiltinUsesPublishedDirectory(t *testing.T) {
	Init(scm.Globalenv)
	const name = "DatabaseNameProbe"
	previous := databases.Get(name)
	t.Cleanup(func() {
		databases.Remove(name)
		if previous != nil {
			databases.Set(name, previous)
		}
	})
	databases.Remove(name)
	expression := scm.Optimize(scm.Read(t.Name(), `(database_name "DATABASENAMEPROBE" true)`, true), &scm.Globalenv, nil)
	if !scm.Eval(expression, &scm.Globalenv).IsNil() {
		t.Fatal("missing database did not return nil")
	}
	db := newDatabase()
	db.Name = name
	// No persistence backend: any attempt to load this schema would panic.
	databases.Set(name, db)
	if got := scm.Eval(expression, &scm.Globalenv); got.String() != name {
		t.Fatalf("lookup after publication = %v, want %s", got, name)
	}
	lookup := scm.Globalenv.Vars["database_name"]
	if got := scm.Apply(lookup, scm.NewString(name)); got.String() != name {
		t.Fatalf("exact lookup = %v, want %s", got, name)
	}
	if !scm.Apply(lookup, scm.NewString("DATABASENAMEPROBE")).IsNil() {
		t.Fatal("exact lookup ignored case without being asked")
	}
	databases.Remove(name)
	if !scm.Eval(expression, &scm.Globalenv).IsNil() {
		t.Fatal("compiled lookup retained a dropped database")
	}
}

func TestPersistedNilTransactionTableCallUpgrade(t *testing.T) {
	legacy := scm.NewSlice([]scm.Scmer{scm.NewSymbol("table"), scm.NewString("memcp-tests"), scm.NewBool(false), scm.NewString("items"), scm.NewBool(false)})
	before := scm.String(legacy)
	restored := upgradePersistedTableCalls(legacy)
	if !restored.IsSlice() || len(restored.Slice()) != 6 || len(legacy.Slice()) != 5 || !restored.Slice()[5].IsNil() {
		t.Fatal("old five-item constructor did not migrate to an explicit nil transaction")
	}
	for i, original := range legacy.Slice() {
		if restored.Slice()[i] != original {
			t.Fatal("table ABI migration changed an original constructor operand")
		}
	}
	if scm.String(legacy) != before {
		t.Fatal("table ABI migration mutated its source definition")
	}
	current := scm.NewSlice(append(append([]scm.Scmer(nil), legacy.Slice()...), scm.NewNil()))
	if upgradePersistedTableCalls(current) != current || upgradePersistedTableCalls(restored) != restored {
		t.Fatal("current explicit nil transaction constructor was rewritten")
	}
	quoted := scm.NewSlice([]scm.Scmer{scm.NewSymbol("quote"), legacy})
	if upgradePersistedTableCalls(quoted) != quoted {
		t.Fatal("quoted data was rewritten")
	}
	dynamic := append([]scm.Scmer(nil), current.Slice()...)
	dynamic[5] = scm.NewSymbol("current_tx")
	value := scm.NewSlice(dynamic)
	if upgradePersistedTableCalls(value) != value {
		t.Fatal("dynamic transaction expression was discarded")
	}
	local := scm.NewProcStruct(scm.Proc{Params: scm.NewSlice([]scm.Scmer{scm.NewSymbol("table")}), Body: legacy, En: &scm.Globalenv})
	if upgradePersistedTableCalls(local) != local {
		t.Fatal("local function named table was rewritten")
	}
	if scm.String(legacy) != before {
		t.Fatal("table ABI controls mutated their shared original source")
	}
}

func TestORCSelfTriggersRestoreWithoutRewritingUserCode(t *testing.T) {
	db := newDatabase()
	db.Name = "restore_orc_metadata"
	db.tables = NonLockingReadMap.NewReadMap[string, *table]()
	legacy := scm.NewSymbol("obsolete_generation_attested_code")
	col := &column{Name: "running", OrcSortCols: []string{"id"}, OrcMapReduceFn: lambdaAst([]string{"acc", "set", "value"}, scm.NewSymbol("acc"))}
	owner := &table{schema: db, Name: "items", Columns: []*column{col}}
	oldTarget := scm.NewSlice([]scm.Scmer{scm.NewSymbol("table"), scm.NewString(db.Name), scm.NewBool(false), scm.NewString(owner.Name), scm.NewBool(false)})
	owner.Triggers = []TriggerDescription{
		{Name: ".orc:items:running|AFTER UPDATE", IsSystem: true, Timing: AfterUpdate, Priority: 100, Func: buildFKProc(owner.orcInvalidationTriggerBodyForTarget(col.Name, col, AfterUpdate, oldTarget))},
		{Name: "user_update", Timing: AfterUpdate, Func: legacy},
	}
	retained := owner.Triggers[0].Func
	db.tables.Set(owner.Name, owner)
	rebuildORCSelfTriggersAfterLoad(db)
	generated, user := 0, 0
	for _, trigger := range owner.Triggers {
		if trigger.IsSystem && strings.HasPrefix(trigger.Name, ".orc:") {
			generated++
			if trigger.nativeRecipe == nil || trigger.nativeGeneratedBinding != nil {
				t.Fatal("self declaration lost native recipe or retained an invocation")
			}
			if trigger.Timing == AfterUpdate && trigger.Func != retained {
				t.Fatal("strict decoder replaced retained native codec")
			}
		} else if trigger.Name == "user_update" && trigger.Func == legacy {
			user++
		}
	}
	if generated != 3 || user != 1 {
		t.Fatalf("self invalidation=%d user code=%d", generated, user)
	}
	owner.Triggers[0].Func = legacy
	owner.Triggers[0].nativeRecipe = nil
	generatedExpectRefusal(t, "unsupported persisted native ORC", func() { rebuildORCSelfTriggersAfterLoad(db) })
}
