/*
Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later
*/
package storage

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"
	"unsafe"

	"github.com/launix-de/memcp/scm"
)

// ProcedureDescription owns one immutable source definition. Parameters are
// language-owned declaration data; storage neither interprets them nor derives
// types from their values. Only source and declarations survive a restart.
// compiled is a process-local artifact published once, outside catalog locks.
// An invocation owns its session, transaction and result callbacks separately.
type ProcedureDescription struct {
	Name               string    `json:"name"`
	SchemaOnly         bool      `json:"schema_only,omitempty"`
	Source             string    `json:"source"`
	Language           string    `json:"language"`
	Parameters         scm.Scmer `json:"parameters"`
	compile            sync.Once
	compiled           atomic.Pointer[scm.Scmer]
	compileErr         any
	memory             sourceDefinitionMemory
	pendingDecision    string
	publicationVersion atomic.Uint64
	previousCommitted  atomic.Pointer[ProcedureDescription]
	removed            bool
	sourceReservation  bool
}

// ComputeSize includes the retained declaration and its transient callable.
// Catalog diagnostics own this traversal; query and metadata lookup do not.
func (p *ProcedureDescription) ComputeSize() uint {
	size := uint(unsafe.Sizeof(*p)) + uint(len(p.Name)+len(p.Source)+len(p.Language))
	size += scm.ComputeSize(p.Parameters) - uint(unsafe.Sizeof(p.Parameters))
	if fn := p.compiled.Load(); fn != nil {
		size += scm.ComputeSize(*fn)
	}
	return size
}

func (p *ProcedureDescription) callable(schema string) scm.Scmer {
	if fn := p.compiled.Load(); fn != nil {
		return *fn
	}
	compiler, ok := triggerLanguageCompiler(p.Language)
	if !ok {
		panic(fmt.Sprintf("procedure %s.%s requires unregistered language %q", schema, p.Name, p.Language))
	}
	p.compile.Do(func() {
		defer func() { p.compileErr = recover() }()
		context := scm.NewFastDictValue(3)
		context.Set(scm.NewString("schema"), scm.NewString(schema), nil)
		context.Set(scm.NewString("name"), scm.NewString(p.Name), nil)
		context.Set(scm.NewString("parameters"), scm.CloneOptimizerExpression(p.Parameters), nil)
		context.Set(scm.NewString("schema_only"), scm.NewBool(p.SchemaOnly), nil)
		fn := scm.Apply(compiler, scm.NewString(p.Source), scm.NewFastDict(context))
		if !fn.IsNativeFunc() && !fn.IsProc() && !fn.IsJIT() {
			panic("procedure source compiler must return a callable")
		}
		// The same closure and native compilation boundary as source triggers.
		// Compiler-generated callables must use the ordinary plan/schema guards;
		// they may retain source, never request-owned bindings or physical rows.
		fn = scm.CompileJIT(scm.CloseProcedure(fn), true)
		p.publishInitialCallableMemory(fn)
		p.compiled.Store(&fn)
	})
	if p.compileErr != nil {
		panic(p.compileErr)
	}
	return *p.compiled.Load()
}

// Procedure contracts are portable declaration data, never executable values
// or request-owned handles. This validation runs only at catalog admission.
func freezeProcedureParameters(value scm.Scmer) scm.Scmer {
	var plain func(scm.Scmer) bool
	plain = func(value scm.Scmer) bool {
		if value.IsNil() || value.IsBool() || value.IsInt() || value.IsFloat() || value.IsString() {
			return true
		}
		var children []scm.Scmer
		if value.IsSlice() {
			children = value.Slice()
		} else if value.IsFastDict() {
			if value.FastDict() != nil {
				children = value.FastDict().ToList()
			}
		} else {
			return false
		}
		for _, child := range children {
			if !plain(child) {
				return false
			}
		}
		return true
	}
	if !plain(value) {
		panic("procedure parameters must contain only portable declaration data")
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		panic("procedure parameters cannot be persisted: " + err.Error())
	}
	var frozen scm.Scmer
	// Scmer's decoder uses json.Number and retains exact signed integers.
	if err := json.Unmarshal(encoded, &frozen); err != nil {
		panic(err)
	}
	return frozen
}

// Native autocommit cannot wait for an open replacement of this same
// name from its caller. The ordinary writer still rechecks the predecessor.
func (db *database) checkProcedureReservation(name string) {
	db.schemalock.RLock()
	defer db.schemalock.RUnlock()
	if lease := db.procedureWriter.Load(); lease != nil {
		if _, ok := lease.procedureBefore[name]; ok {
			panic("procedure is reserved by a native transaction: " + name)
		}
	}
}

// The admitted catalog row is authoritative. Index only the first undo
// value per name, including absence, before altering the working projection.
// Caller owns the database writer and schemalock.
func (db *database) rememberProcedure(tx *TxContext, name string, before *ProcedureDescription) {
	lease := tx.schemaLease(db)
	if lease == nil || !lease.write {
		panic("procedure requires the original schema writer")
	}
	if _, ok := lease.procedureBefore[name]; ok {
		return
	}
	if lease.procedureBefore == nil {
		lease.procedureBefore = make(map[string]*ProcedureDescription)
	}
	n := len(lease.procedureBefore)
	lease.procedureBefore[strings.Clone(name)] = before
	lease.procedureBytes.Add(uint64(len(name)) + uint64(publicCatalogMapFootprint(n+1)-publicCatalogMapFootprint(n)))
	db.procedureWriter.Store(lease)
}

// Transactional callers already hold definition admission. Only a native
// reader with no transaction needs the writer's committed predecessor.
// Internal publication and recovery continue to use the working slots.
func (db *database) procedureInput(name string, tx *TxContext) *ProcedureDescription {
	if tx != nil {
		return db.visibleProcedure(name, tx)
	}
	return db.acceptedProcedure(name)
}

// Point readers without definition authority must take the same committed
// predecessor, including the case of a removed working slot.
func (db *database) acceptedProcedure(name string) *ProcedureDescription {
	db.schemalock.RLock()
	defer db.schemalock.RUnlock()
	if db.schemaRecoveryRequired.Load() {
		panic("procedure lookup requires schema recovery")
	}
	if lease := db.procedureWriter.Load(); lease != nil {
		if prior, ok := lease.procedureBefore[name]; ok {
			return prior
		}
	}
	return db.visibleProcedure(name, nil)
}

func (db *database) procedureInputs(tx *TxContext) []*ProcedureDescription {
	var prior map[string]*ProcedureDescription
	if tx == nil {
		db.schemalock.RLock()
		defer db.schemalock.RUnlock()
		if db.schemaRecoveryRequired.Load() {
			panic("procedure lookup requires schema recovery")
		}
		if lease := db.procedureWriter.Load(); lease != nil {
			prior = lease.procedureBefore
		}
	}
	var definitions []*ProcedureDescription
	for _, stored := range db.procedures.GetAll() {
		if _, changed := prior[stored.Name]; changed {
			continue
		}
		if visible := db.visibleProcedure(stored.Name, tx); visible != nil {
			definitions = append(definitions, visible)
		}
	}
	// Include committed names whose working slot was dropped.
	for _, previous := range prior {
		if previous != nil {
			definitions = append(definitions, previous)
		}
	}
	return definitions
}

func CreateProcedure(schema, name, language, source string, parameters scm.Scmer, replace bool, options ...sourceProcedureOptions) bool {
	option := sourceCreationOptions(options)
	if option.mustExist && !replace {
		panic("must-exist source update requires replacement")
	}
	if isSystemSchemaName(schema, true) {
		panic("schema catalog namespace is read-only")
	}
	db := GetDatabase(schema)
	if db == nil {
		panic("database does not exist: " + schema)
	}
	db.ensureLoaded()
	if name == "" || language == "" || source == "" {
		panic("procedure name, language and source must not be empty")
	}
	// These are native declaration identifiers/source bytes, not SQL values.
	// Reject before compiler callbacks or original-T schema admission, as the
	// predecessor staged source owner required before catalog publication.
	if !utf8.ValidString(name) {
		panic("source declaration requires a nonempty UTF-8 name")
	}
	if !utf8.ValidString(source) || !utf8.ValidString(language) {
		panic("source declaration requires UTF-8 source and language")
	}
	tx := option.transaction
	defer func() {
		if tx != nil {
			tx.refreshSchemaMemory()
		}
	}()

	if tx == nil {
		var result bool
		schemaAutocommit(func(current *TxContext) {
			result = CreateProcedure(schema, name, language, source, parameters, replace, sourceProcedureOptions{transaction: current, mustExist: option.mustExist, expected: option.expected})
		})
		return result
	}
	if option.expected != nil {
		option.expected.requireInvocation(tx, db, name)
	}
	definition := &ProcedureDescription{Name: name, Language: language, Source: source, Parameters: freezeProcedureParameters(parameters)}
	if err := definition.initializeSourceMemory(); err != nil {
		panic(err)
	}
	// Syntax/source compilation runs outside the definition writer; publication
	// reattests the actual generation under the original transaction afterwards.
	definition.callable(schema)
	if GetDatabase(schema) != db {
		panic("database was replaced before procedure publication: " + schema)
	}
	if tx.autoCommit && !tx.hasSchemaWriter(db) {
		db.checkProcedureReservation(name)
	}
	return withSchemaStatement(tx, []*database{db}, schemaMutationDefinitions, func(tx *TxContext) bool {
		tx.recordProcedure(db, name)
		defer db.GetWrite(tx).Release()
		db.persistenceLifecycle.RLock()
		defer db.persistenceLifecycle.RUnlock()
		if GetDatabase(schema) != db {
			panic("database was replaced before procedure publication: " + schema)
		}
		db.schemalock.Lock()
		locked := true
		defer func() {
			if locked {
				db.schemalock.Unlock()
			}
		}()
		previous := db.procedures.Get(name)
		if option.expected != nil {
			option.expected.requirePredecessor(tx, db, name, previous)
		}
		if option.mustExist && previous == nil {
			panic("procedure does not exist: " + name)
		}
		if previous != nil && !replace {
			panic("procedure already exists: " + name)
		}
		definition = db.editCatalogProcedureLocked(tx, name, definition)
		db.rememberProcedure(tx, name, previous)
		definition.retainSourceMemory(db)
		db.procedures.Set(name, definition)
		if previous != nil {
			previous.releaseSourceMemory(db)
		}
		locked = false
		db.saveLockedAndUnlock(tx, schemaSaveFsync)
		return true
	})
}

func DropProcedure(schema, name string, ifexists bool, transactions ...*TxContext) bool {
	db := GetDatabase(schema)
	if db == nil {
		panic("database does not exist: " + schema)
	}
	tx := sourceTransaction(transactions)
	// A missing/ignored DROP must not admit a malformed native endpoint name.
	// Existing empty-name and IF EXISTS behavior remains unchanged.
	if !utf8.ValidString(name) {
		panic("source declaration requires a nonempty UTF-8 name")
	}
	defer func() {
		if tx != nil {
			tx.refreshSchemaMemory()
		}
	}()

	if tx == nil {
		db.checkProcedureReservation(name)
		var result bool
		schemaAutocommit(func(current *TxContext) { result = DropProcedure(schema, name, ifexists, current) })
		return result
	}
	return withSchemaStatement(tx, []*database{db}, schemaMutationDefinitions, func(tx *TxContext) bool {
		tx.recordProcedure(db, name)
		defer db.GetWrite(tx).Release()
		db.persistenceLifecycle.RLock()
		defer db.persistenceLifecycle.RUnlock()
		if GetDatabase(schema) != db {
			panic("database was replaced before procedure publication: " + schema)
		}
		db.schemalock.Lock()
		locked := true
		defer func() {
			if locked {
				db.schemalock.Unlock()
			}
		}()
		previous := db.procedures.Get(name)
		if previous == nil {
			if ifexists {
				return false
			}
			panic("procedure does not exist: " + name)
		}
		db.editCatalogProcedureLocked(tx, name, nil)
		db.rememberProcedure(tx, name, previous)
		db.procedures.Remove(name)
		previous.releaseSourceMemory(db)
		locked = false
		db.saveLockedAndUnlock(tx, schemaSaveFsync)
		return true
	})
}

// procedureDeclaration returns invocation-owned data from one immutable entry.
// It never performs another catalog lookup or retains request bindings.
func procedureDeclaration(definition *ProcedureDescription) scm.Scmer {
	return scm.NewSlice([]scm.Scmer{
		scm.NewString("name"), scm.NewString(definition.Name),
		scm.NewString("language"), scm.NewString(definition.Language),
		scm.NewString("source"), scm.NewString(definition.Source),
		scm.NewString("parameters"), scm.CloneOptimizerExpression(definition.Parameters),
	})
}

// A reusable call needs definition admission. An already published name
// lets a fresh statement go straight to that admission without first taking
// a descriptive lease and turning its first read into a checked upgrade.
// The directory only selects the read path. It never supplies the callable
// or proves absence, and existing transaction leases keep their own rules.
func (tx *TxContext) directProcedureRead(db *database, name string) bool {
	if !tx.autoCommit || tx.schemas.leases.Load() != nil || tx.shards.Load() != nil || tx.readViews.Load() != nil {
		return false
	}
	directory := db.catalogView().descriptions.Load()
	if directory == nil {
		return false
	}
	_, present := directory.procedures[name]
	return present
}

// A single EXEC consumes the chosen callable and its parameters together.
// Reusable expressions instead require the full definition lease, because
// they guard subsequent executions with a separately sampled schema version.
func procedureDefinition(schema, name string, tx *TxContext, invocation bool) *ProcedureDescription {
	db := GetDatabase(schema)
	if db == nil {
		panic("database does not exist: " + schema)
	}
	if tx != nil && tx.State == TxActive && !tx.decisionStarted && tx.canDescribeLocally(db) &&
		(invocation || !tx.directProcedureRead(db, name)) {
		// An actual descriptive namespace admission may establish absence in
		// this original catalog cut. It never grants a callable/source input.
		// Serializable, remote and cold readers retain the full native path.
		tx.admitSchemaDescription(db)
		if tx.readySchemaLease(db) == nil {
			if invocation && tx.autoCommit && tx.Mode == TxCursorStability {
				if lease := tx.schemaLease(db); lease != nil && !lease.write && !lease.readLocked.Load() {
					if pin := lease.description.Load(); pin != nil {
						// The pin protects the initialized namespace only. Observe the
						// actual immutable committed source under its publication lock.
						pin.requireSchemaRead(tx, db)
						definition := db.acceptedProcedure(name)
						pin.requireSchemaRead(tx, db)
						return definition
					}
				}
			}
			directory := db.catalogView().descriptions.Load()
			if _, present := directory.procedures[name]; !present {
				panic("procedure does not exist: " + name)
			}
		} else if db.visibleProcedure(name, tx) == nil {
			panic("procedure does not exist: " + name)
		}
	}
	tx.readSchema(db, schemaReadDefinitions, nil, nil)
	db.GetRead(tx)
	db.ensureLoaded()
	// Positive lookup is repeated only after the actual definition admission;
	// a descriptive sample cannot authorize a different/replaced callable.
	return db.procedureInput(name, tx)
}

func Procedure(schema, name string, withDeclaration bool, transactions ...*TxContext) scm.Scmer {
	return procedureValue(schema, name, withDeclaration, procedureDefinition(schema, name, sourceTransaction(transactions), false))
}

func procedureValue(schema, name string, withDeclaration bool, definition *ProcedureDescription) scm.Scmer {
	if definition == nil {
		panic("procedure does not exist: " + name)
	}
	callable := definition.callable(schema)
	if withDeclaration {
		// Binding and execution must consume the same immutable definition even
		// if concurrent DDL replaces or drops its name after this lookup.
		return scm.NewSlice([]scm.Scmer{scm.NewString("callable"), callable,
			scm.NewString("declaration"), procedureDeclaration(definition)})
	}
	return callable
}

// describeProcedure projects only the public declaration header. Nothing
// returned here authorizes invocation, source access or replacement.
func describeProcedure(tx *TxContext, schema, name string) scm.Scmer {
	db := GetDatabase(schema)
	if db == nil {
		panic("database does not exist: " + schema)
	}
	var definition *ProcedureDescription
	if tx != nil && tx.canDescribeLocally(db) {
		tx.admitSchemaDescription(db)
		if tx.readySchemaLease(db) != nil {
			definition = db.visibleProcedure(name, tx)
		} else {
			definition = db.acceptedProcedure(name)
		}
	} else {
		tx.readSchema(db, schemaReadDefinitions, nil, nil)
		db.GetRead(tx)
		db.ensureLoaded()
		definition = db.procedureInput(name, tx)
	}
	if definition == nil {
		return scm.NewNil()
	}
	return scm.NewSlice([]scm.Scmer{
		scm.NewString("name"), scm.NewString(definition.Name),
		scm.NewString("language"), scm.NewString(definition.Language),
		scm.NewString("parameters"), scm.CloneOptimizerExpression(definition.Parameters),
	})
}

func ShowProcedures(schema, name string, transactions ...*TxContext) scm.Scmer {
	db := GetDatabase(schema)
	if db == nil {
		panic("database does not exist: " + schema)
	}
	tx := sourceTransaction(transactions)
	tx.readSchema(db, schemaReadDefinitions, nil, nil)
	db.GetRead(tx)
	db.ensureLoaded()
	var definitions []*ProcedureDescription
	if name == "" {
		definitions = db.procedureInputs(tx)
	} else if definition := db.procedureInput(name, tx); definition != nil {
		definitions = []*ProcedureDescription{definition}
	}
	rows := make([]scm.Scmer, 0, len(definitions))
	for _, definition := range definitions {
		rows = append(rows, procedureDeclaration(definition))
	}
	sort.Slice(rows, func(i, j int) bool { return scm.String(rows[i].Slice()[1]) < scm.String(rows[j].Slice()[1]) })
	return scm.NewSlice(rows)
}

func initProcedureBuiltins(en *scm.Env) {

	scm.Declare(en, &scm.Declaration{Name: "source_definition", Fn: func(a ...scm.Scmer) scm.Scmer {
		if len(a) != 3 || !a[1].IsString() || !a[2].IsString() {
			panic("source_definition requires an original transaction, database and source name")
		}
		return SourceDefinition(scmerToTxContext(a[0]), a[1].String(), a[2].String())
	}, Type: &scm.TypeDescriptor{Kind: "func", Description: "retains one native source predecessor and its portable declaration under an owned definition lease", HasSideEffects: true,
		Params: []*scm.TypeDescriptor{{Kind: "any", Label: "transaction"}, {Kind: "string", Label: "schema"}, {Kind: "string", Label: "name"}}, Return: &scm.TypeDescriptor{Kind: "list"}}})
	scm.Declare(en, &scm.Declaration{Name: "registerprocedurelanguage", Fn: func(a ...scm.Scmer) scm.Scmer {
		// Source triggers and procedures share one language compiler registry.
		registerTriggerLanguage(a[0].String(), a[1])
		return scm.NewBool(true)
	}, Type: &scm.TypeDescriptor{Kind: "func", Description: "registers a source compiler (source context) for stored procedures", HasSideEffects: true,
		Params: []*scm.TypeDescriptor{{Kind: "string", Label: "language"}, {Kind: "func", Label: "compiler"}}, Return: &scm.TypeDescriptor{Kind: "bool"}}})
	scm.Declare(en, &scm.Declaration{Name: "createprocedure", Fn: func(a ...scm.Scmer) scm.Scmer {
		return scm.NewBool(CreateProcedure(a[0].String(), a[1].String(), a[2].String(), a[3].String(), a[4], len(a) > 5 && a[5].Bool(), sourceSCMCreationOptions(a)))
	}, Type: &scm.TypeDescriptor{Kind: "func", Description: "persists a language-owned procedure source definition", HasSideEffects: true,
		Params: []*scm.TypeDescriptor{{Kind: "string", Label: "schema"}, {Kind: "string", Label: "name"}, {Kind: "string", Label: "language"}, {Kind: "string", Label: "source"}, {Kind: "any", Label: "parameters"}, {Kind: "bool", Label: "replace", Optional: true}, {Kind: "any", Label: "transaction", Optional: true}, {Kind: "bool", Label: "must_exist", Optional: true}, {Kind: "any", Label: "expected_source", Optional: true}}, Return: &scm.TypeDescriptor{Kind: "bool"}}})
	scm.Declare(en, &scm.Declaration{Name: "dropprocedure", Fn: func(a ...scm.Scmer) scm.Scmer {
		return scm.NewBool(DropProcedure(a[0].String(), a[1].String(), len(a) > 2 && a[2].Bool(), sourceSCMTransaction(a, 3)))
	}, Type: &scm.TypeDescriptor{Kind: "func", Description: "drops a stored procedure definition", HasSideEffects: true,
		Params: []*scm.TypeDescriptor{{Kind: "string", Label: "schema"}, {Kind: "string", Label: "name"}, {Kind: "bool", Label: "if_exists", Optional: true}, {Kind: "any", Label: "transaction", Optional: true}}, Return: &scm.TypeDescriptor{Kind: "bool"}}})
	scm.Declare(en, &scm.Declaration{Name: "procedure", Fn: func(a ...scm.Scmer) scm.Scmer {
		return Procedure(a[0].String(), a[1].String(), len(a) > 2 && a[2].Bool(), sourceSCMTransaction(a, 3))
	}, Type: &scm.TypeDescriptor{Kind: "func", Description: "resolves and regenerates a stored source procedure", HasSideEffects: true,
		Params: []*scm.TypeDescriptor{{Kind: "string", Label: "schema"}, {Kind: "string", Label: "name"}, {Kind: "bool", Label: "with_declaration", Optional: true}, {Kind: "any", Label: "transaction", Optional: true}}, Return: &scm.TypeDescriptor{Kind: "any"}}})
	scm.Declare(en, &scm.Declaration{Name: "procedure_invocation", Fn: func(a ...scm.Scmer) scm.Scmer {
		tx, schema, name := scmerToTxContext(a[0]), a[1].String(), a[2].String()
		if tx == nil || tx.State != TxActive || tx.decisionStarted {
			panic("procedure invocation requires an active transaction")
		}
		return procedureValue(schema, name, true, procedureDefinition(schema, name, tx, true))
	}, Type: &scm.TypeDescriptor{Kind: "func", Description: "binds one immediate invocation to its immutable declaration and callable", HasSideEffects: true,
		Params: []*scm.TypeDescriptor{{Kind: "any", Label: "transaction"}, {Kind: "string", Label: "database"}, {Kind: "string", Label: "name"}}, Return: &scm.TypeDescriptor{Kind: "list"}}})
	scm.Declare(en, &scm.Declaration{Name: "describe_procedure", Fn: func(a ...scm.Scmer) scm.Scmer {
		if len(a) != 3 || !a[1].IsString() || !a[2].IsString() {
			panic("describe_procedure requires transaction, database and name")
		}
		return describeProcedure(scmerToTxContext(a[0]), a[1].String(), a[2].String())
	}, Type: &scm.TypeDescriptor{Kind: "func", Description: "capture the visible procedure header without source or invocation authority", HasSideEffects: true,
		Params: []*scm.TypeDescriptor{{Kind: "any", Label: "transaction"}, {Kind: "string", Label: "database"}, {Kind: "string", Label: "name"}}, Return: &scm.TypeDescriptor{Kind: "any"}}})
	scm.Declare(en, &scm.Declaration{Name: "showprocedures", Fn: func(a ...scm.Scmer) scm.Scmer {
		name := ""
		if len(a) > 1 {
			name = a[1].String()
		}
		return ShowProcedures(a[0].String(), name, sourceSCMTransaction(a, 2))
	}, Type: &scm.TypeDescriptor{Kind: "func", Description: "lists native source declarations or looks up one named definition",
		Params: []*scm.TypeDescriptor{{Kind: "string", Label: "schema"}, {Kind: "string", Label: "name", Optional: true}, {Kind: "any", Label: "transaction", Optional: true}}, Return: &scm.TypeDescriptor{Kind: "list"}}})
}
