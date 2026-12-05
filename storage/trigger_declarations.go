/*
Copyright (C) 2026 Carl-Philip Hänsch

SPDX-License-Identifier: GPL-3.0-or-later
*/
package storage

import "fmt"
import "sync"
import "sort"
import "errors"
import "unsafe"
import "github.com/launix-de/memcp/scm"

type systemTriggerRemoval struct{ schema, name string }

// The predecessor public producer persisted its FK helpers as hidden,
// non-system symbolic procedures. Recognize that finite old ABI only under an
// actual Foreign declaration; a name or builtin reference alone grants nothing.
// This reader does not execute, optimize or rewrite the retained procedure.
func legacyForeignTrigger(db *database, owner *table, fk foreignKey, trigger TriggerDescription) bool {
	if trigger.IsSystem || !trigger.Hidden || trigger.Priority != 0 || trigger.Async || trigger.SchemaOnly ||
		trigger.Source != "" || trigger.Language != "" || trigger.Acquire != nil || trigger.Release != nil || trigger.cacheTarget != nil ||
		!trigger.FuncPlan.IsNil() || !trigger.VectorFunc.IsNil() || fk.Updatemode > SETNULL || fk.Deletemode > SETNULL ||
		fk.Id == "" || len(fk.Cols1) == 0 || len(fk.Cols1) != len(fk.Cols2) {
		return false
	}
	value := trigger.Func.WithoutSourceInfo()
	if !value.IsProc() {
		return false
	}
	proc := value.Proc()
	params := proc.Params.WithoutSourceInfo()
	if (proc.En != nil && proc.En != &scm.Globalenv) || proc.NumberedOnly || (proc.NumVars != 0 && proc.NumVars != 4) ||
		!params.IsSlice() || len(params.Slice()) != 4 || proc.JITCode != 0 || proc.Compiled != nil {
		return false
	}
	for i, name := range []string{"OLD", "NEW", "session", "tx"} {
		if !params.Slice()[i].WithoutSourceInfo().SymbolEquals(name) {
			return false
		}
	}
	columns := fkQuotedList
	call := func(name string, arguments ...scm.Scmer) scm.Scmer {
		return scm.NewSlice(append([]scm.Scmer{scm.NewSymbol(name)}, arguments...))
	}
	prefix := "__fk_" + fk.Id + "_"
	var expected scm.Scmer
	switch {
	case owner.Name == fk.Tbl1 && ((trigger.Name == prefix+"child_insert" && trigger.Timing == BeforeInsert) ||
		(trigger.Name == prefix+"child_update" && trigger.Timing == BeforeUpdate)):
		expected = call("begin", call("__fk_check_ref", scm.NewString(db.Name), scm.NewString(fk.Tbl2),
			columns(fk.Cols2), fkValListExpr("NEW", fk.Cols1), scm.NewString(fk.Id)), scm.NewSymbol("NEW"))
	case owner.Name == fk.Tbl2 && trigger.Name == prefix+"parent_delete" && trigger.Timing == BeforeDelete:
		expected = call("__fk_on_parent_delete", scm.NewString(db.Name), scm.NewString(fk.Tbl1),
			columns(fk.Cols1), fkValListExpr("OLD", fk.Cols2), scm.NewString(fk.Id), scm.NewString(legacyForeignMode(fk.Deletemode)))
	case owner.Name == fk.Tbl2 && trigger.Name == prefix+"parent_update":
		timing := BeforeUpdate
		if fk.Updatemode != RESTRICT {
			timing = AfterUpdate
		}
		if trigger.Timing != timing {
			return false
		}
		expected = call("__fk_on_parent_update", scm.NewString(db.Name), scm.NewString(fk.Tbl1),
			columns(fk.Cols1), fkValListExpr("OLD", fk.Cols2), fkValListExpr("NEW", fk.Cols2),
			scm.NewString(fk.Id), scm.NewString(legacyForeignMode(fk.Updatemode)))
	default:
		return false
	}
	return matchLegacyForeignBody(proc.Body, expected)
}

// A role belongs to an actual native declaration and its exact endpoint, never
// to arbitrary trigger names which merely share a generated-looking prefix.
func foreignTriggerRole(owner *table, fk foreignKey, name string) bool {
	prefix := "__fk_" + fk.Id + "_"
	return (owner.Name == fk.Tbl1 && (name == prefix+"child_insert" || name == prefix+"child_update")) ||
		(owner.Name == fk.Tbl2 && (name == prefix+"parent_delete" || name == prefix+"parent_update"))
}

// Loader-only: all endpoint collisions are proved before any derived program
// is retired. Unknown user bodies remain untouched and block regeneration.
func (t *table) validateLoadedForeignTriggers(db *database, fk foreignKey) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, trigger := range t.Triggers {
		if foreignTriggerRole(t, fk, trigger.Name) && !trigger.IsSystem && !legacyForeignTrigger(db, t, fk, trigger) {
			panic("foreign declaration trigger name already exists: " + trigger.Name)
		}
	}
}

func (t *table) retireLoadedForeignTriggers(db *database, fk foreignKey) {
	t.mu.Lock()
	defer t.mu.Unlock()
	kept := t.Triggers[:0]
	for _, trigger := range t.Triggers {
		if foreignTriggerRole(t, fk, trigger.Name) && (trigger.IsSystem || legacyForeignTrigger(db, t, fk, trigger)) {
			continue
		}
		kept = append(kept, trigger)
	}
	clear(t.Triggers[len(kept):])
	t.Triggers = kept
	t.refreshTriggerMemoryLocked()
}

func legacyForeignMode(mode foreignKeyMode) string {
	switch mode {
	case CASCADE:
		return "CASCADE"
	case SETNULL:
		return "SETNULL"
	default:
		return "RESTRICT"
	}
}

// The expected finite grammar contains only literal strings, symbols and exact
// lists constructed above. Traverse that grammar, never arbitrary executable
// forms or callable values; extra expressions and numbered/captured values fail.
func matchLegacyForeignBody(actual, expected scm.Scmer) bool {
	actual, expected = actual.WithoutSourceInfo(), expected.WithoutSourceInfo()
	// Historical column arguments used both quoted literal lists and list
	// constructors. Admit only the exact strings from the native declaration;
	// this is a finite data spelling, never evaluation of retained syntax.
	if expected.IsSlice() && len(expected.Slice()) == 2 && expected.Slice()[0].SymbolEquals("quote") &&
		expected.Slice()[1].IsSlice() && actual.IsSlice() && len(actual.Slice()) > 0 && actual.Slice()[0].WithoutSourceInfo().SymbolEquals("list") {
		return matchLegacyForeignBody(scm.NewSlice(actual.Slice()[1:]), expected.Slice()[1])
	}
	if expected.IsString() {
		return actual.IsString() && actual.String() == expected.String()
	}
	if expected.IsSymbol() {
		return actual.IsSymbol() && actual.Symbol() == expected.Symbol()
	}
	if !expected.IsSlice() || !actual.IsSlice() || len(actual.Slice()) != len(expected.Slice()) {
		return false
	}
	for i, value := range expected.Slice() {
		if !matchLegacyForeignBody(actual.Slice()[i], value) {
			return false
		}
	}
	return true
}

// Canonical names identify a native column's generated recipe only after its
// actual system/timing owner is proved. A user name never grants this authority.
func (t *table) dependencyCleanupColumn(trigger TriggerDescription) (*column, bool) {
	if !trigger.IsSystem || trigger.Timing != AfterDropTable {
		return nil, false
	}
	for _, col := range t.Columns {
		ordered := trigger.Name == ".orcdep_cleanup:"+t.Name+":"+col.Name
		if ordered || trigger.Name == ".self_cleanup:"+t.Name+":"+col.Name {
			return col, ordered
		}
	}
	return nil, false
}

// Validate unpublished storage metadata, before a malformed historical program
// can be reached by an irreversible lifecycle operation. Value recipes remain
// authoritative when present; runtime-only caches admit only the finite format.
func (t *table) validateSystemCleanupFormats() error {
	for _, trigger := range t.Triggers {
		col, ordered := t.dependencyCleanupColumn(trigger)
		if col == nil {
			continue
		}
		definition := col.Computor
		if ordered {
			definition = col.OrcMapReduceFn
		}
		if !definition.IsNil() {
			continue
		}
		if trigger.Language != "" || trigger.Source != "" {
			return fmt.Errorf("native dependency cleanup cannot use a user trigger language")
		}
		if _, recognized := readSystemTriggerRemovals(trigger.Func); !recognized {
			reportRejectedSystemCleanupFormat(trigger.Func)
			return fmt.Errorf("unsupported persisted native dependency cleanup format")
		}
	}
	return nil
}

// FAILURE-ONLY diagnostic: inert shape metadata, never callable evaluation,
// names, strings, bodies, SQL, values or encoded payloads. Admission is unchanged.
func reportRejectedSystemCleanupFormat(value scm.Scmer) {
	value = value.WithoutSourceInfo()
	paramsTag, paramsLen, vars, bodyTag, bodyLen := -1, -1, -1, -1, -1
	envNil, envGlobal, paramsExact, numbered, begin := false, false, false, false, false
	jit, compiled := false, false
	calls, nonLists, badArity, badLiterals, legacy, native := 0, 0, 0, 0, 0, 0
	len3, len4, len5, lenOther, headDropTrigger, headDropTable, headDropColumn, headRemove, headOther, flagTrue3, txSymbol4, txNth4 := 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0
	if value.IsProc() {
		proc := value.Proc()
		envNil, envGlobal = proc.En == nil, proc.En == &scm.Globalenv
		vars, numbered = proc.NumVars, proc.NumberedOnly
		jit, compiled = proc.JITCode != 0, proc.Compiled != nil
		params := proc.Params.WithoutSourceInfo()
		paramsTag = int(params.GetTag())
		if params.IsSlice() {
			paramsLen = len(params.Slice())
			paramsExact = paramsLen == 4
			if paramsExact {
				for i, name := range []string{"OLD", "NEW", "session", "tx"} {
					paramsExact = paramsExact && params.Slice()[i].WithoutSourceInfo().SymbolEquals(name)
				}
			}
		}
		body := proc.Body.WithoutSourceInfo()
		bodyTag = int(body.GetTag())
		if body.IsSlice() {
			bodyLen = len(body.Slice())
			begin = bodyLen > 0 && callHeadIs(body.Slice()[0], "begin")
			if begin {
				for _, raw := range body.Slice()[1:] {
					calls++
					call := raw.WithoutSourceInfo()
					if !call.IsSlice() {
						nonLists++
						continue
					}
					parts := call.Slice()
					switch len(parts) {
					case 3:
						len3++
					case 4:
						len4++
					case 5:
						len5++
					default:
						lenOther++
					}
					switch {
					case len(parts) > 0 && callHeadIs(parts[0], "droptrigger"):
						headDropTrigger++
					case len(parts) > 0 && callHeadIs(parts[0], "droptable"):
						headDropTable++
					case len(parts) > 0 && callHeadIs(parts[0], "dropcolumn"):
						headDropColumn++
					case len(parts) > 0 && callHeadIs(parts[0], "remove_system_trigger"):
						headRemove++
					default:
						headOther++
					}
					if len(parts) > 3 && parts[3].IsBool() && parts[3].Bool() {
						flagTrue3++
					}
					if len(parts) > 4 {
						argument := parts[4].WithoutSourceInfo()
						if paramsExact && argument.SymbolEquals("tx") {
							txSymbol4++
						}
						if argument.IsNthLocalVar() && argument.NthLocalVar() == 3 {
							txNth4++
						}
					}
					if len(parts) == 4 && callHeadIs(parts[0], "droptrigger") && parts[3].IsBool() && parts[3].Bool() {
						legacy++
					} else if len(parts) == 3 && callHeadIs(parts[0], "remove_system_trigger") {
						native++
					} else {
						badArity++
						continue
					}
					if !parts[1].IsString() || !parts[2].IsString() {
						badLiterals++
					}
				}
			}
		}
	}
	fmt.Printf("CATALOG_CLEANUP_REJECT_V1 value_tag=%d env_nil=%t env_global=%t params_tag=%d params_len=%d params_exact=%t num_vars=%d numbered_only=%t jit=%t compiled=%t body_tag=%d body_len=%d begin=%t calls=%d nonlists=%d unsupported_calls=%d bad_literals=%d legacy_calls=%d native_calls=%d len3=%d len4=%d len5=%d len_other=%d head_droptrigger=%d head_droptable=%d head_dropcolumn=%d head_remove=%d head_other=%d flag_true3=%d tx_symbol4=%d tx_nth4=%d\n", int(value.GetTag()), envNil, envGlobal, paramsTag, paramsLen, paramsExact, vars, numbered, jit, compiled, bodyTag, bodyLen, begin, calls, nonLists, badArity, badLiterals, legacy, native, len3, len4, len5, lenOther, headDropTrigger, headDropTable, headDropColumn, headRemove, headOther, flagTrue3, txSymbol4, txNth4)
}

func compileSystemTriggerRemovals(removals []systemTriggerRemoval) scm.Scmer {
	calls := []scm.Scmer{scm.NewSymbol("begin")}
	for _, removal := range removals {
		calls = append(calls, scm.NewSlice([]scm.Scmer{
			scm.NewSymbol("remove_system_trigger"), scm.NewString(removal.schema), scm.NewString(removal.name),
		}))
	}
	return buildFKProc(scm.NewSlice(calls))
}

// Read the finite native cleanup formats. Some historical runtime caches
// intentionally persisted no value recipe, so their closed cleanup procedure
// is the only remaining ownership record. This reader never executes, rewrites
// or recursively walks arbitrary code/data. Its caller proves the actual
// IsSystem flag and canonical column cleanup owner before admitting this format.
func readSystemTriggerRemovals(value scm.Scmer) ([]systemTriggerRemoval, bool) {
	value = value.WithoutSourceInfo()
	if !value.IsProc() {
		return nil, false
	}
	proc := value.Proc()
	if proc.En != nil && proc.En != &scm.Globalenv {
		return nil, false
	}
	params := proc.Params.WithoutSourceInfo()
	if !params.IsSlice() || len(params.Slice()) != 4 || proc.NumberedOnly || (proc.NumVars != 0 && proc.NumVars != 4) {
		return nil, false
	}
	for i, name := range []string{"OLD", "NEW", "session", "tx"} {
		if !params.Slice()[i].WithoutSourceInfo().SymbolEquals(name) {
			return nil, false
		}
	}
	body := proc.Body.WithoutSourceInfo()
	if !body.IsSlice() || len(body.Slice()) == 0 || !callHeadIs(body.Slice()[0], "begin") {
		return nil, false
	}
	removals := make([]systemTriggerRemoval, 0, len(body.Slice())-1)
	format := ""
	for _, raw := range body.Slice()[1:] {
		call := raw.WithoutSourceInfo()
		if !call.IsSlice() {
			return nil, false
		}
		parts := call.Slice()
		kind := ""
		// The loader ports the old three-argument DROP to the SAME four-slot
		// trigger's actual transaction before a later checkpoint. Both stored
		// forms name only these literal removals; a computed/foreign argument
		// is not that closed predecessor contract.
		legacyDrop := len(parts) == 4 || len(parts) == 5 && parts[4].WithoutSourceInfo().SymbolEquals("tx")
		if legacyDrop && callHeadIs(parts[0], "droptrigger") && parts[3].IsBool() && parts[3].Bool() {
			kind = "legacy-public-drop"
		} else if len(parts) == 3 && callHeadIs(parts[0], "remove_system_trigger") {
			kind = "native-system-remove"
		}
		if kind == "" || (format != "" && format != kind) || !parts[1].IsString() || !parts[2].IsString() {
			return nil, false
		}
		format = kind
		removals = append(removals, systemTriggerRemoval{parts[1].String(), parts[2].String()})
	}
	return removals, true
}

// This cold exclusion belongs to the actual original native transaction.
// It grants no schema/MOSI/data authority and has no serialized representation.
// Factory/decision lifetime is the existing transaction resource owner.
type triggerDeclarationWriterLease struct {
	table       *table
	transaction *transactionState
	publishing  uint64 // cold setup/body cohort, protected by table.mu
	once        sync.Once
}

func (*triggerDeclarationWriterLease) MarshalJSON() ([]byte, error) {
	return nil, errors.New("native trigger declaration writer is local and cannot be serialized")
}

func (lease *triggerDeclarationWriterLease) Close() error {
	lease.once.Do(func() {
		t := lease.table
		t.mu.Lock()
		defer t.mu.Unlock()
		if t.triggerDeclarationWriter != lease {
			panic("native trigger declaration writer lost its endpoint")
		}
		t.triggerDeclarationWriter = nil
	})
	return nil
}

// Refuse this endpoint's already pending foreign declaration BEFORE a strong
// identity read can wait for its owner. This grants no read/write authority;
// NativeIdentity and the actual declaration owners still reattest afterwards.
func (t *table) refusePendingTriggerDeclaration(tx *TxContext) {
	t.requireVisibleNativeIdentity(tx)
	var original *transactionState
	if tx != nil {
		original = tx.transactionState
	}
	conflict := t.writeAdmission.hasForeignDeclaration(original)
	t.mu.Lock()
	writer := t.triggerDeclarationWriter
	conflict = conflict || writer != nil && writer.transaction != original
	t.mu.Unlock()
	t.requireVisibleNativeIdentity(tx)
	if conflict {
		panic("native declaration conflict: table has a pending declaration; retry maintenance")
	}
}

// Acquire before the definition writer. A retained reader, including one still
// preparing its native definition proof, refuses without waiting for itself.
func (tx *TxContext) claimTriggerDeclarationWriter(t *table) *triggerDeclarationWriterLease {
	if tx == nil || tx.transactionState == nil || tx.State != TxActive || tx.decisionStarted || t == nil || t.schema == nil {
		panic("trigger declaration writer requires its active original transaction and endpoint")
	}
	if t.RuntimeOnly || t.isEphemeralQueryTable() {
		return nil // actual maintained cache lifetime is independent
	}
	key := fmt.Sprintf("native-trigger-declaration-writer:%p", t)
	value := tx.getOrComputeResource(key, scm.NewFunc(func(...scm.Scmer) scm.Scmer {
		lease := &triggerDeclarationWriterLease{table: t, transaction: tx.transactionState}
		t.mu.Lock()
		defer t.mu.Unlock()
		if GetDatabase(t.schema.Name) != t.schema || t.schema.tables.Get(t.Name) != t || t.retired.Load() {
			panic("trigger declaration writer requires its current native endpoint")
		}
		if t.triggerDeclarationReaders != 0 || t.triggerDeclarationWriter != nil {
			panic("native trigger declarations are in use; retry after the transaction finishes")
		}
		t.triggerDeclarationWriter = lease
		return scm.NewAny(lease)
	}))
	lease, ok := value.Any().(*triggerDeclarationWriterLease)
	if !ok || lease == nil {
		panic("trigger declaration writer resource requires its actual native lease")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if lease.table != t || lease.transaction != tx.transactionState || t.triggerDeclarationWriter != lease ||
		GetDatabase(t.schema.Name) != t.schema || t.schema.tables.Get(t.Name) != t || t.retired.Load() {
		panic("trigger declaration writer resource belongs to another native endpoint")
	}
	if t.triggerDeclarationReaders != 0 {
		panic("native trigger declarations are in use; retry after the transaction finishes")
	}
	return lease
}

// The exclusion persists until decision; the active body is narrower. Its
// own ready transaction may retain a descriptive snapshot BETWEEN declarations,
// never while this cohort is preparing or publishing several endpoint headers.
func (tx *TxContext) beginTriggerDeclarationPublication(tables []*table) func() {
	// Remote acquisition may install the incoming declarations. Complete it
	// before taking the local header exclusion, while preserving that header
	// exclusion BEFORE the later local definition-writer wait.
	seenDatabases := make(map[*database]bool)
	type nativeEndpoint struct {
		database *database
		identity string
	}
	endpoints := make(map[*table]nativeEndpoint)
	for _, t := range tables {
		if t == nil {
			continue
		}
		t.mu.Lock()
		if !t.RuntimeOnly && !t.Ephemeral && !t.isEphemeralQueryTable() {
			endpoints[t] = nativeEndpoint{t.schema, t.RuntimeIdentity}
		}
		t.mu.Unlock()
	}
	var orderedDatabases []*database
	for _, t := range tables {
		if endpoint, ordinary := endpoints[t]; ordinary && !seenDatabases[endpoint.database] {
			seenDatabases[endpoint.database] = true
			orderedDatabases = append(orderedDatabases, endpoint.database)
		}
	}
	// Match the existing later schemaMutation definition order, before ANY
	// endpoint header reservation or local definition writer/read is taken.
	sort.Slice(orderedDatabases, func(i, j int) bool {
		return definitionPrecedes(orderedDatabases[i], orderedDatabases[j])
	})
	for _, db := range orderedDatabases {
		tx.retainSchemaMutationMOSI(db)
	}
	for target, endpoint := range endpoints {
		valid := func() bool {
			target.mu.Lock()
			defer target.mu.Unlock()
			return endpoint.database != nil && target.schema == endpoint.database && databases.Get(endpoint.database.Name) == endpoint.database && endpoint.database.tables.Get(target.Name) == target && target.RuntimeIdentity == endpoint.identity && !target.retired.Load()
		}()
		if !valid {
			panic("trigger declaration acquisition belongs to another native endpoint")
		}
		tx.requireSchemaMutationMOSIAdapter(endpoint.database, effectiveSchemaReplication(endpoint.database))
	}
	var leases []*triggerDeclarationWriterLease
	seen := make(map[*table]bool, len(tables))
	for _, t := range tables {
		if t != nil && !seen[t] {
			seen[t] = true
			if lease := tx.claimTriggerDeclarationWriter(t); lease != nil {
				leases = append(leases, lease)
			}
		}
	}
	entered := 0
	var once sync.Once
	finish := func() {
		once.Do(func() {
			for i := entered - 1; i >= 0; i-- {
				lease := leases[i]
				lease.table.mu.Lock()
				if lease.publishing == 0 {
					lease.table.mu.Unlock()
					panic("trigger declaration publication lost its setup reservation")
				}
				lease.publishing--
				lease.table.mu.Unlock()
			}
		})
	}
	ready := false
	defer func() {
		if !ready {
			finish()
		}
	}()
	for _, lease := range leases {
		t := lease.table
		t.mu.Lock()
		if t.triggerDeclarationWriter != lease || lease.transaction != tx.transactionState || t.triggerDeclarationReaders != 0 {
			t.mu.Unlock()
			panic("native trigger declarations are in use; retry after the transaction finishes")
		}
		lease.publishing++
		entered++
		t.mu.Unlock()
	}
	ready = true
	return finish
}

// A declaration consumer retains definitions through the existing transaction
// resource owner. No mutex is held while callbacks, rows or cache DDL execute.
type triggerDeclarationLease struct {
	table       *table
	transaction *transactionState
	rows        scm.Scmer
	namespace   *databaseLocalDeclarationLease // same resource; protected by table.mu
	memoryBytes uint                           // immutable retained payload charge
	closed      bool                           // protected by table.mu
	once        sync.Once
}

// Header-only schema admission belongs to this SAME counted original resource.
// This setup check never runs under schemas.mu or a retained table row lock.
func (lease *triggerDeclarationLease) requireSchemaRead(tx *TxContext, db *database) {
	if lease == nil || lease.table == nil || db == nil || lease.table.schema != db ||
		tx == nil || tx.transactionState == nil || tx.State != TxActive ||
		lease.transaction != tx.transactionState || tx.remoteObject != nil ||
		tx.remoteInvocation || tx.coordinator != nil || activeReplication(db) != nil || sharedClusterDatabase(db.Name) {
		panic("native header read requires its actual local original borrower")
	}
	switch tx.Mode {
	case TxCursorStability, TxACID:
	default:
		panic("unsupported native header read isolation")
	}
	if ctx := scanQueryContext(tx, nil); ctx != nil && ctx.Err() != nil {
		panic(ctx.Err())
	}
	t := lease.table
	t.mu.Lock()
	defer t.mu.Unlock()
	// The fixed synthetic catalog has no directory entry, backend or mode role.
	// Preserve its existing exact-singleton authority; a same-name clone is not it.
	namespaceValid := db == systemSchemaDB && lease.namespace == nil
	if lease.namespace != nil {
		namespaceValid = db != systemSchemaDB && lease.namespace.db == db && !lease.namespace.maintenance
	}
	if lease.closed || !namespaceValid || t.triggerDeclarationReaders == 0 || t.isEphemeralQueryTable() ||
		GetDatabase(db.Name) != db || db.tables.Get(t.Name) != t || t.retired.Load() {
		panic("native header read lost its counted current endpoint")
	}
}

func (lease *triggerDeclarationLease) Close() error {
	lease.once.Do(func() {
		t := lease.table
		t.mu.Lock()
		if lease.closed || t.triggerDeclarationReaders == 0 {
			t.mu.Unlock()
			panic("native trigger declaration reader lost its setup reservation")
		}
		t.triggerDeclarationReaders--
		lease.closed = true
		namespace, bytes := lease.namespace, lease.memoryBytes
		lease.namespace, lease.memoryBytes = nil, 0
		lease.rows = scm.NewNil()
		t.mu.Unlock()
		// Keep namespace/mode maintenance excluded through endpoint release.
		// Neither namespace admission nor its Close runs under the table mutex.
		if namespace != nil {
			_ = namespace.Close()
		}
		t.schema.adjustMetadataMemory(bytes, 0)
	})
	return nil
}

// Callers hold t.mu. User-definition changes conflict before effects rather
// than waiting: a trigger callback may itself request DDL on the same table.
func (t *table) requireTriggerDeclarationMutationLocked(transactions ...*TxContext) {
	var original *transactionState
	if len(transactions) != 0 && transactions[0] != nil {
		original = transactions[0].transactionState
	}
	if t.triggerDeclarationReaders != 0 || t.triggerDeclarationWriter != nil && t.triggerDeclarationWriter.transaction != original {
		panic("native trigger declarations are in use; retry after the transaction finishes")
	}
}

func (t *table) requireUnleasedTriggerDeclarations(transactions ...*TxContext) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.requireTriggerDeclarationMutationLocked(transactions...)
}

func (t *table) triggerDeclarationsInUse() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.triggerDeclarationReaders != 0 || t.triggerDeclarationWriter != nil
}

// retainTriggerDeclarations returns metadata, never executable programs. The
// explicit transaction owns one lease per table; reader and ordinary DML paths
// do not register. A local counter cannot represent distributed authority.
func (t *table) retainTriggerDeclarations(tx *TxContext) scm.Scmer {
	if tx == nil || tx.transactionState == nil {
		panic("trigger declaration retention requires a native transaction")
	}
	if tx.State != TxActive {
		panic("trigger declaration retention requires an active native transaction")
	}
	key := fmt.Sprintf("native-trigger-declarations:%p", t)
	value := tx.getOrComputeResource(key, scm.NewFunc(func(...scm.Scmer) scm.Scmer {
		return scm.NewAny(t.borrowTriggerDeclarations(tx))
	}))
	lease, ok := value.Any().(*triggerDeclarationLease)
	if !ok || lease == nil {
		panic("trigger declaration reader resource requires its actual native lease")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if lease.table != t || lease.transaction != tx.transactionState || lease.closed || t.triggerDeclarationReaders == 0 {
		panic("trigger declaration reader resource belongs to another native endpoint")
	}
	return lease.rows
}

// Ordinary producer admission borrows this SAME declaration counter only until
// its producer/drain/undo returns. It does not install a transaction resource
// that could block the caller's later, independent DDL statements.
func (t *table) borrowTriggerDeclarations(tx *TxContext) *triggerDeclarationLease {
	if tx == nil || tx.transactionState == nil || tx.State != TxActive {
		panic("trigger declaration retention requires an active native transaction")
	}
	db := t.schema
	if db == nil || activeReplication(db) != nil || sharedClusterDatabase(db.Name) {
		panic("distributed trigger declaration retention is not supported")
	}
	if t.isEphemeralQueryTable() {
		panic("planner-owned cache trigger declarations cannot be retained")
	}
	if tx.remoteObject != nil || tx.remoteInvocation || tx.coordinator != nil {
		panic("native header read requires its actual local original borrower")
	}
	switch tx.Mode {
	case TxCursorStability, TxACID:
	default:
		panic("unsupported native header read isolation")
	}
	if ctx := scanQueryContext(tx, nil); ctx != nil && ctx.Err() != nil {
		panic(ctx.Err())
	}
	// Match the common identity refusal before namespace acquisition. This
	// checks an actual current endpoint, without granting definition authority.
	t.requireVisibleNativeIdentity(tx)
	// Count setup before any definition wait. Writers reserve under this same
	// table mutex before asking for a definition writer; neither can slip past.
	ownWriter := tx.readySchemaLease(db) != nil
	t.mu.Lock()
	if writer := t.triggerDeclarationWriter; writer != nil && (writer.transaction != tx.transactionState || !ownWriter || writer.publishing != 0) {
		t.mu.Unlock()
		panic("native trigger declarations are in use; retry after the transaction finishes")
	}
	t.triggerDeclarationReaders++
	t.mu.Unlock()
	lease := &triggerDeclarationLease{table: t, transaction: tx.transactionState}
	ready := false
	defer func() {
		if !ready {
			_ = lease.Close()
		}
	}()
	// Retain the existing local namespace/mode owner, independently of the
	// narrower per-table header exclusion. No table mutex spans admission.
	var namespace *databaseLocalDeclarationLease
	if db != systemSchemaDB {
		namespace = db.admitLocalCatalog(false)
		t.mu.Lock()
		lease.namespace = namespace
		t.mu.Unlock()
	}
	// The common schema owner reattests the actual receipt and exact generation.
	t.NativeIdentity(tx, schemaReadNativeHeaders, lease)
	db.persistenceLifecycle.RLock()
	defer db.persistenceLifecycle.RUnlock()
	db.schemalock.RLock()
	defer db.schemalock.RUnlock()
	// A cancellation/current-owner change during either existing snapshot
	// lock wait cannot expose a completed metadata packet afterward.
	lease.requireSchemaRead(tx, db)
	if GetDatabase(db.Name) != db || db.tables.Get(t.Name) != t || t.retired.Load() {
		panic("trigger declarations belong to a retired native relation")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	rows := make([]scm.Scmer, 0, len(t.Triggers))
	for _, trigger := range t.visibleTriggerDescriptionsLocked(tx) {
		if trigger.IsSystem {
			continue
		}
		rows = append(rows, scm.NewSlice([]scm.Scmer{
			scm.NewString("name"), scm.NewString(trigger.Name),
			scm.NewString("timing"), scm.NewString(trigger.Timing.sourceName()),
			scm.NewString("events"), statementTriggerEventNames(trigger.StatementEvents),
			scm.NewString("hidden"), scm.NewBool(trigger.Hidden),
		}))
	}
	lease.rows = scm.NewSlice(rows)
	// Charge only this resource's immutable owned payload, once at publication.
	// Shared database/transaction/table graphs remain with their actual owners.
	lease.memoryBytes = uint(unsafe.Sizeof(*lease)) + scm.ComputeSize(lease.rows) - uint(unsafe.Sizeof(lease.rows))
	if namespace != nil {
		lease.memoryBytes += uint(unsafe.Sizeof(*namespace))
	}
	db.adjustMetadataMemory(0, lease.memoryBytes)
	ready = true
	return lease
}

func initTriggerDeclarations(en *scm.Env) {
	initStatementTriggerDeclarations(en)
	scm.Declare(en, &scm.Declaration{
		Name: "remove_system_trigger",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			db := GetDatabase(scm.String(a[0]))
			return scm.NewBool(db != nil && db.removeSystemTrigger(scm.String(a[1])))
		},
		Type: &scm.TypeDescriptor{Kind: "func", HasSideEffects: true,
			Description: "Removes only an engine-generated system trigger through its native declaration owner. Used by trusted generated dependency cleanup; ordinary droptrigger never removes system definitions.",
			Params:      []*scm.TypeDescriptor{{Kind: "string", Label: "schema"}, {Kind: "string", Label: "name"}},
			Return:      &scm.TypeDescriptor{Kind: "bool"},
		},
	})
	scm.Declare(en, &scm.Declaration{
		Name: "retain_table_trigger_declarations",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			return TableFromScmer(a[0]).retainTriggerDeclarations(scmerToTxContext(a[1]))
		},
		Type: &scm.TypeDescriptor{Kind: "func", HasSideEffects: true,
			Description: "Retains the current non-system trigger definitions until the native transaction finishes and returns descriptive rows, including hidden definitions. Conflicting definition changes fail before effects. Local tables only; native row/system-trigger execution is unchanged.",
			Params: []*scm.TypeDescriptor{
				{Kind: "table", Label: "table"},
				{Kind: "any", Label: "transaction"},
			},
			Return: &scm.TypeDescriptor{Kind: "list"},
		},
	})
}
