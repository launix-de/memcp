/*
Copyright (C) 2025-2026, 2026  Carl-Philip Hänsch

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

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/launix-de/memcp/scm"
)

// TriggerTiming defines when a trigger fires
type TriggerTiming uint8

// Trigger context preserves the actual native or language cause explicitly.
// Frontends may project typed diagnostics through this carrier; opaque/string
// causes remain opaque/string data and gain no completion or recovery right.
type triggerExecutionError struct {
	message string
	cause   any
}

func (failure *triggerExecutionError) Error() string        { return failure.message }
func (failure *triggerExecutionError) OriginalFailure() any { return failure.cause }
func (failure *triggerExecutionError) Unwrap() error {
	cause, _ := failure.cause.(error)
	return cause
}

func triggerExecutionFailure(name string, timing TriggerTiming, tableName string, failure any) any {
	return &triggerExecutionError{
		message: fmt.Sprintf("trigger %s (%s) on %s failed: %v", name, timing, tableName, failure),
		cause:   failure,
	}
}

const (
	BeforeInsert TriggerTiming = iota
	AfterInsert
	BeforeUpdate
	AfterUpdate
	BeforeDelete
	AfterDelete
	AfterDropTable
	AfterDropColumn
	AfterInvalidate // fired when a computed column is invalidated; propagates cache invalidation
	AfterCreateTable
	AfterStatement   // one declaration, with its explicit native statement event mask
	ReplaceStatement // owns candidate transitions in place of the native row operation
)

func (tt TriggerTiming) isStatement() bool {
	return tt == AfterStatement || tt == ReplaceStatement
}

func (tt TriggerTiming) String() string {
	switch tt {
	case BeforeInsert:
		return "BEFORE INSERT"
	case AfterInsert:
		return "AFTER INSERT"
	case BeforeUpdate:
		return "BEFORE UPDATE"
	case AfterUpdate:
		return "AFTER UPDATE"
	case BeforeDelete:
		return "BEFORE DELETE"
	case AfterDelete:
		return "AFTER DELETE"
	case AfterDropTable:
		return "AFTER DROP TABLE"
	case AfterDropColumn:
		return "AFTER DROP COLUMN"
	case AfterInvalidate:
		return "AFTER INVALIDATE"
	case AfterCreateTable:
		return "AFTER CREATE TABLE"
	case AfterStatement:
		return "AFTER STATEMENT"
	case ReplaceStatement:
		return "REPLACE STATEMENT"
	default:
		return "UNKNOWN"
	}
}

func (tt TriggerTiming) sourceName() string {
	switch tt {
	case BeforeInsert:
		return "before_insert"
	case AfterInsert:
		return "after_insert"
	case BeforeUpdate:
		return "before_update"
	case AfterUpdate:
		return "after_update"
	case BeforeDelete:
		return "before_delete"
	case AfterDelete:
		return "after_delete"
	case AfterDropTable:
		return "after_drop_table"
	case AfterDropColumn:
		return "after_drop_column"
	case AfterInvalidate:
		return "after_invalidate"
	case AfterCreateTable:
		return "after_create_table"
	case AfterStatement:
		return "after_statement"
	case ReplaceStatement:
		return "replace_statement"
	default:
		panic("unknown trigger timing")
	}
}

func (tt TriggerTiming) MarshalJSON() ([]byte, error) {
	if tt > ReplaceStatement {
		return nil, errors.New("unknown trigger timing")
	}
	return json.Marshal(tt.sourceName())
}

func (tt *TriggerTiming) UnmarshalJSON(data []byte) error {
	// Try string first (new format)
	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		switch s {
		case "before_insert":
			*tt = BeforeInsert
		case "after_insert":
			*tt = AfterInsert
		case "before_update":
			*tt = BeforeUpdate
		case "after_update":
			*tt = AfterUpdate
		case "before_delete":
			*tt = BeforeDelete
		case "after_delete":
			*tt = AfterDelete
		case "after_drop_table":
			*tt = AfterDropTable
		case "after_drop_column":
			*tt = AfterDropColumn
		case "after_invalidate":
			*tt = AfterInvalidate
		case "after_create_table":
			*tt = AfterCreateTable
		case "after_statement":
			*tt = AfterStatement
		case "replace_statement":
			*tt = ReplaceStatement
		default:
			return errors.New("unknown trigger timing: " + s)
		}
		return nil
	}
	// Fall back to numeric (legacy format)
	var n uint8
	if err := json.Unmarshal(data, &n); err != nil {
		return errors.New("trigger timing must be string or number")
	}
	if n > uint8(ReplaceStatement) {
		return fmt.Errorf("unknown trigger timing number: %d", n)
	}
	*tt = TriggerTiming(n)
	return nil
}

// TriggerDescription holds all information about a trigger
type TriggerDescription struct {
	scopedForeignLifetime *scopedForeignLifetime
	undoSlot              *schemaTriggerSlot // cold undo SLOT identity only; never serialized/authority

	Name            string                `json:"name"`                       // Trigger name (user-defined or auto-generated)
	Timing          TriggerTiming         `json:"timing"`                     // BEFORE/AFTER INSERT/UPDATE/DELETE
	Func            scm.Scmer             `json:"func"`                       // The compiled trigger procedure; omitted when source is authoritative
	FuncPlan        scm.Scmer             `json:"-"`                          // Unevaluated lambda AST, compiled lazily on first use
	Source          string                `json:"source,omitempty"`           // Authoritative source code for persistent language-defined triggers
	SchemaOnly      bool                  `json:"schema_only,omitempty"`      // Imported source may access only its owning database
	Language        string                `json:"language,omitempty"`         // Name resolved through the process-local trigger compiler registry
	StatementEvents []string              `json:"statement_events,omitempty"` // One logical declaration, not one header per event
	Disabled        bool                  `json:"disabled,omitempty"`         // Durable declaration state, not deletion of its source
	IsSystem        bool                  `json:"is_system,omitempty"`        // True for Go-internal triggers (FK etc.) — not persisted via createtrigger
	Hidden          bool                  `json:"hidden,omitempty"`           // True for Scheme-internal triggers — persisted but hidden from SHOW TRIGGERS
	Priority        int                   `json:"priority,omitempty"`         // Execution order (lower = earlier)
	Async           bool                  `json:"async,omitempty"`            // Run trigger in background goroutine (fire-and-forget, no transaction context)
	VectorFunc      scm.Scmer             `json:"-"`                          // Vectorized trigger: (lambda (OLD_batch NEW_batch) ...) for batch execution
	Acquire         func(*TxContext) bool `json:"-"`                          // Optional lock-free pin for an ephemeral trigger target
	Release         func()                `json:"-"`                          // Releases a successful Acquire
	// Guarded by table.mu after publication. Generated dependency code restored
	// from a previous binary must be regenerated before its target is rebound.
	cacheMembership        bool                           // registered keytable maintenance, never a user row program
	cacheTarget            *table                         // runtime identity, protected by the source table mutex
	nativeRecipe           *nativeGeneratedTriggerRecipe  // native producer metadata only
	nativeGeneratedOwner   *transactionState              // selected input only, never a target grant
	nativeGeneratedBinding *nativeGeneratedTriggerBinding // input/event copy only
	// Event-owned proof produced only from GetTriggers' existing actual native
	// column-cleanup owner. Never persisted or installed on the source header.
	nativeCleanupOwner *table
	needsRegeneration  bool
	initialFKFootprint *initialFKProgramFootprint // optional finite producer estimate, never persisted
	// Authoritative native producers alone may require final INSERT values.
	// This validation capability is regenerated, never a durable/user option.
	needsFinalInsertValues bool `json:"-"`
	needsFinalUpdateValues bool `json:"-"`
	// Only an authoritative native program producer may prove that a BEFORE
	// UPDATE program preserves NEW values. Unknown/restored callbacks cannot
	// supply this capability; it does not change callback execution or timing.
	preservesUpdateValues bool `json:"-"`
	checkDefinition       *checkDeclaration
	statementDefinition   *statementTriggerDefinition
	// Filled only in a selected header copy by the native AFTER dispatcher.
	// Published definitions and persisted headers never retain invocations.
	invocation *TxContext
}

// cacheTriggerSource is an immutable reverse edge for a runtime cache target.
// Trigger registration already runs outside row loops. Publishing an edge must
// not lock the target while the source table mutex is held.
type cacheTriggerSource struct {
	table *table
	next  *cacheTriggerSource
}

func (t *table) rememberCacheTriggerSource(source *table) {
	if t == nil || !t.isEphemeralQueryTable() || source == t {
		return
	}
	for {
		head := t.cacheTriggerSources.Load()
		for edge := head; edge != nil; edge = edge.next {
			if edge.table == source {
				return
			}
		}
		if t.cacheTriggerSources.CompareAndSwap(head, &cacheTriggerSource{source, head}) {
			return
		}
	}
}

func acquireCacheUse(users *int64) bool {
	for {
		current := atomic.LoadInt64(users)
		if current < 0 {
			return false
		}
		if atomic.CompareAndSwapInt64(users, current, current+1) {
			return true
		}
	}
}

func beginCacheEviction(users *int64) bool {
	return atomic.CompareAndSwapInt64(users, 0, -1)
}

func (t *table) acquireCacheUse() bool                       { return acquireCacheUse(&t.cacheUsers) }
func (t *table) acquireCacheUseForTrigger(_ *TxContext) bool { return t.acquireCacheUse() }
func (t *table) releaseCacheUse()                            { atomic.AddInt64(&t.cacheUsers, -1) }
func (t *table) beginCacheEviction() bool {
	return beginCacheEviction(&t.cacheUsers)
}
func (c *column) acquireCacheUse() bool { return acquireCacheUse(&c.cacheUsers) }
func (c *column) releaseCacheUse()      { atomic.AddInt64(&c.cacheUsers, -1) }
func (c *column) beginCacheEviction() bool {
	return beginCacheEviction(&c.cacheUsers)
}

func (t *table) acquireColumnCacheUse(c *column) bool {
	if !t.acquireCacheUse() {
		return false
	}
	if !c.acquireCacheUse() {
		t.releaseCacheUse()
		return false
	}
	return true
}

func (t *table) releaseColumnCacheUse(c *column) {
	c.releaseCacheUse()
	t.releaseCacheUse()
}

func (tr TriggerDescription) acquireTarget(tx *TxContext) bool {
	return tr.Acquire == nil || tr.Acquire(tx)
}

func (tr TriggerDescription) releaseTarget() {
	if tr.nativeGeneratedBinding != nil {
		tr.nativeGeneratedBinding.closed.Store(true)
	}
	if tr.Release != nil {
		tr.Release()
	}
}

type persistedTriggerDescription struct {
	Name            string        `json:"name"`
	Timing          TriggerTiming `json:"timing"`
	Func            *scm.Scmer    `json:"func,omitempty"`
	Source          string        `json:"source,omitempty"`
	Language        string        `json:"language,omitempty"`
	StatementEvents []string      `json:"statement_events,omitempty"`
	Disabled        bool          `json:"disabled,omitempty"`
	SchemaOnly      bool          `json:"schema_only,omitempty"`
	LegacySourceSQL string        `json:"source_sql,omitempty"`
	IsSystem        bool          `json:"is_system,omitempty"`
	Hidden          bool          `json:"hidden,omitempty"`
	Priority        int           `json:"priority,omitempty"`
	Async           bool          `json:"async,omitempty"`
	RequiresTarget  bool          `json:"requires_target,omitempty"`
}

func (tr TriggerDescription) MarshalJSON() ([]byte, error) {
	if tr.scopedForeignLifetime != nil {
		return nil, errors.New("scoped foreign program cannot be persisted")
	}
	if tr.nativeGeneratedBinding != nil || tr.nativeGeneratedOwner != nil {
		return nil, errors.New("native generated event binding cannot be persisted")
	}
	persist := persistedTriggerDescription{
		Name:            tr.Name,
		Timing:          tr.Timing,
		Source:          tr.Source,
		Language:        tr.Language,
		StatementEvents: tr.StatementEvents,
		Disabled:        tr.Disabled,
		SchemaOnly:      tr.SchemaOnly,
		IsSystem:        tr.IsSystem,
		Hidden:          tr.Hidden,
		Priority:        tr.Priority,
		Async:           tr.Async,
		RequiresTarget:  tr.Acquire != nil,
	}
	// Source plus language is the durable definition. Compiled Scheme is a
	// process-local artifact and is persisted only for legacy/internal triggers
	// without source. FK callbacks are generated from FK metadata instead.
	regeneratedFK := tr.IsSystem && strings.HasPrefix(tr.Name, "__fk_")
	if tr.Language == "" && !regeneratedFK && tr.checkDefinition == nil {
		fn := tr.Func
		persist.Func = &fn
	}
	return json.Marshal(persist)
}

func (tr *TriggerDescription) UnmarshalJSON(data []byte) error {
	tr.scopedForeignLifetime = nil
	// A reused decode destination must not carry a previous event/target grant.
	tr.nativeRecipe, tr.nativeGeneratedBinding = nil, nil
	tr.nativeGeneratedOwner = nil
	tr.cacheTarget, tr.Acquire, tr.Release, tr.invocation = nil, nil, nil, nil
	var persist persistedTriggerDescription
	if err := json.Unmarshal(data, &persist); err != nil {
		return err
	}
	tr.initialFKFootprint = nil
	tr.Name = persist.Name
	tr.Timing = persist.Timing
	tr.Source = persist.Source
	tr.Language = persist.Language
	tr.StatementEvents = persist.StatementEvents
	tr.Disabled = persist.Disabled
	tr.SchemaOnly = persist.SchemaOnly
	// Schemas written before trigger-language registration stored SQL source in
	// source_sql. Import it into the generic representation; new saves emit only
	// source and language.
	if tr.Source == "" && persist.LegacySourceSQL != "" {
		tr.Source = persist.LegacySourceSQL
		tr.Language = "sql"
	}
	tr.IsSystem = persist.IsSystem
	tr.Hidden = persist.Hidden
	tr.Priority = persist.Priority
	tr.needsRegeneration = strings.HasPrefix(tr.Name, ".cache:") || strings.HasPrefix(tr.Name, ".orcdep:")
	tr.Async = persist.Async
	tr.FuncPlan = scm.NewNil()
	tr.VectorFunc = scm.NewNil()
	tr.needsFinalInsertValues = false
	tr.needsFinalUpdateValues = false
	tr.preservesUpdateValues = false
	tr.checkDefinition = nil
	tr.statementDefinition = nil
	// Cache-maintenance triggers carry a process-local target pin. The function
	// cannot be serialized, and its table or column may no longer exist after a
	// restart. Keep the trigger inert until cache preparation finds/recreates the
	// canonical target and rebinds it with SetTriggerTarget.
	if persist.RequiresTarget || restoredTriggerRequiresRuntimeTarget(tr.Name) {
		tr.Acquire = unavailableTriggerTarget
	}
	if persist.Func != nil {
		tr.Func = *persist.Func
	} else {
		tr.Func = scm.NewNil()
	}
	if tr.Timing.isStatement() {
		if err := validateStatementTrigger(*tr); err != nil {
			return err
		}
		*tr = newStatementTriggerDefinition(*tr).triggerHeader()
	} else if len(tr.StatementEvents) != 0 {
		return errors.New("row trigger cannot declare statement events")
	}
	return nil
}

func unavailableTriggerTarget(_ *TxContext) bool { return false }

func restoredTriggerRequiresRuntimeTarget(name string) bool {
	// Older schema files predate requires_target. These are all current
	// internal trigger families whose bodies address an evictable cache target.
	return strings.HasPrefix(name, ".kt_cleanup:") ||
		strings.HasPrefix(name, ".cache:") ||
		strings.HasPrefix(name, ".orcdep:") ||
		strings.HasPrefix(name, ".prejoin:")
}

func triggerScmerMissing(v scm.Scmer) bool {
	return v.IsNil()
}

// Source roles belong to the trusted compiler registration, never persisted
// schema/user options. A row predicate is a closed, row-local scalar routine;
// its four invocation inputs and BOOL/NIL result do not permit trigger DML.
type triggerLanguageDefinition struct {
	compiler        scm.Scmer
	replicationSafe bool
	rowPredicate    bool
	statementBody   bool
}

var triggerLanguageCompilers = struct {
	sync.RWMutex
	byName map[string]triggerLanguageDefinition
}{byName: make(map[string]triggerLanguageDefinition)}

func registerTriggerLanguage(language string, compiler scm.Scmer, roles ...bool) {
	if language == "" {
		panic("trigger language must not be empty")
	}
	if compiler.IsNil() {
		panic("trigger language compiler must not be empty")
	}
	definition := triggerLanguageDefinition{compiler: compiler,
		replicationSafe: len(roles) > 0 && roles[0], rowPredicate: len(roles) > 1 && roles[1], statementBody: len(roles) > 2 && roles[2]}
	triggerLanguageCompilers.Lock()
	triggerLanguageCompilers.byName[language] = definition
	triggerLanguageCompilers.Unlock()
}

func triggerLanguageDefinitionFor(language string) (triggerLanguageDefinition, bool) {
	triggerLanguageCompilers.RLock()
	definition, ok := triggerLanguageCompilers.byName[language]
	triggerLanguageCompilers.RUnlock()
	return definition, ok
}

// Only trusted startup code may opt a compiler into slave uploads. Such
// compilers must honor schema_only on imported definitions.
func replicationSafeLanguage(language string) bool {
	definition, _ := triggerLanguageDefinitionFor(language)
	return definition.replicationSafe
}

func triggerLanguageCompiler(language string) (scm.Scmer, bool) {
	definition, ok := triggerLanguageDefinitionFor(language)
	return definition.compiler, ok
}

func checkLanguageCompiler(language string) scm.Scmer {
	// Role and callable are copied from ONE registry publication. A concurrent
	// administrative replacement cannot pair a prior role with a different body.
	definition, ok := triggerLanguageDefinitionFor(language)
	if !ok || !definition.rowPredicate {
		panic("check requires a registered row-predicate source language: " + language)
	}
	return definition.compiler
}

func triggerCompilerContext(schemaName, tableName string, trigger *TriggerDescription, columns []*column) scm.Scmer {
	context := scm.NewFastDictValue(7)
	context.Set(scm.NewString("schema"), scm.NewString(schemaName), nil)
	context.Set(scm.NewString("table"), scm.NewString(tableName), nil)
	context.Set(scm.NewString("name"), scm.NewString(trigger.Name), nil)
	context.Set(scm.NewString("timing"), scm.NewString(trigger.Timing.sourceName()), nil)
	context.Set(scm.NewString("hidden"), scm.NewBool(trigger.Hidden), nil)
	context.Set(scm.NewString("schema_only"), scm.NewBool(trigger.SchemaOnly), nil)
	if columns != nil {
		rows := make([]scm.Scmer, len(columns))
		for i, c := range columns {
			rows[i] = c.show("", 0, 0, nil)
		}
		context.Set(scm.NewString("columns"), scm.NewSlice(rows), nil)
	}
	return scm.NewFastDict(context)
}

func loadPersistedTriggerPlan(schemaName, tableName string, trigger *TriggerDescription, columns []*column) {
	if trigger.Timing.isStatement() {
		return // event-specific programs belong to the immutable statement definition
	}
	if !triggerScmerMissing(trigger.Func) || !triggerScmerMissing(trigger.FuncPlan) || trigger.Language == "" {
		return
	}
	compiler, ok := triggerLanguageCompiler(trigger.Language)
	if !ok {
		panic(fmt.Sprintf("trigger %s.%s:%s requires unregistered language %q", schemaName, tableName, trigger.Name, trigger.Language))
	}
	compiled := scm.Apply(compiler, scm.NewString(trigger.Source), triggerCompilerContext(schemaName, tableName, trigger, columns))
	trigger.Func, trigger.FuncPlan = unwrapDeferredTriggerBody(compiled)
	if triggerScmerMissing(trigger.Func) && triggerScmerMissing(trigger.FuncPlan) {
		panic(fmt.Sprintf("trigger language %q returned an empty trigger for %s.%s:%s", trigger.Language, schemaName, tableName, trigger.Name))
	}
}

func unwrapDeferredTriggerBody(body scm.Scmer) (scm.Scmer, scm.Scmer) {
	if !body.IsSlice() {
		return body, scm.NewNil()
	}
	items := body.Slice()
	if len(items) == 2 && scm.String(items[0]) == "quote" {
		return unwrapDeferredTriggerBody(items[1])
	}
	if len(items) != 2 || scm.String(items[0]) != "deferred_trigger" {
		return body, scm.NewNil()
	}
	return scm.NewNil(), items[1]
}

func finalizeTriggerCompilation(trigger *TriggerDescription) {
	// Generated headers retain only their durable inert producer form. Native
	// target binding and vector/native code belong to an actual event copy.
	if trigger.nativeRecipe != nil && trigger.nativeGeneratedBinding == nil {
		return
	}
	if triggerScmerMissing(trigger.Func) {
		return
	}
	// Vectorization inspects the retained Scheme body, so it must run before
	// native compilation. Recursive compilation is intentional: maintenance
	// triggers spend their time in filter/map/reduce callbacks, while the outer
	// procedure is only orchestration. Apply dispatches directly to native code;
	// unsupported bodies and non-JIT builds retain the interpreter fallback.
	if (trigger.IsSystem || trigger.Hidden || trigger.Language == "") && trigger.VectorFunc.IsNil() {
		if vf := VectorizeTrigger(trigger.Func); !vf.IsNil() {
			trigger.VectorFunc = vf
		}
	}
	trigger.Func = scm.CompileJIT(scm.CloseProcedure(trigger.Func), true)
}

func evaluateTriggerPlan(plan scm.Scmer) scm.Scmer {
	// JIT consumes optimizer-normalized procedures. This is the same phase order
	// used for cached SQL query plans and is required for numbered mutable locals
	// in trigger sequences such as SET followed by a conditional SET. Optimize
	// rewrites AST containers in place, while CREATE TRIGGER plans are cacheable
	// and may install the same source repeatedly. Transfer a private copy so one
	// trigger's local-variable numbering never corrupts the cached plan.
	ownedPlan := scm.CloneOptimizerExpression(plan)
	return scm.Eval(scm.Optimize(ownedPlan, &scm.Globalenv, nil), &scm.Globalenv)
}

func compileTriggerForUse(schemaName, tableName string, trigger *TriggerDescription, columns []*column) {
	if !triggerScmerMissing(trigger.Func) {
		finalizeTriggerCompilation(trigger)
		return
	}
	if !triggerScmerMissing(trigger.FuncPlan) {
		trigger.Func = evaluateTriggerPlan(trigger.FuncPlan)
		trigger.FuncPlan = scm.NewNil()
		finalizeTriggerCompilation(trigger)
		return
	}
	loadPersistedTriggerPlan(schemaName, tableName, trigger, columns)
	if !triggerScmerMissing(trigger.FuncPlan) {
		trigger.Func = evaluateTriggerPlan(trigger.FuncPlan)
		trigger.FuncPlan = scm.NewNil()
	}
	finalizeTriggerCompilation(trigger)
}

// Source row programs are bound to the selected declaration's visible names.
// Native FK/CHECK programs retain their authoritative physical definitions.
func (tr TriggerDescription) hasSourceRowBinding() bool {
	return !tr.Timing.isStatement() && tr.Language != "" && tr.Source != "" && tr.checkDefinition == nil
}

func sameTriggerColumns(left, right []*column) bool {
	if len(left) != len(right) {
		return false
	}
	for i, col := range left {
		if col != right[i] {
			return false
		}
	}
	return true
}

// The existing DDL publication owner has drained row producers before replacing
// a public name binding. Source remains authoritative for the next cold use.
func (t *table) invalidateSourceTriggerBindings() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for i := range t.Triggers {
		trigger := &t.Triggers[i]
		if trigger.hasSourceRowBinding() {
			trigger.Func, trigger.FuncPlan, trigger.VectorFunc = scm.NewNil(), scm.NewNil(), scm.NewNil()
		}
	}
	t.refreshTriggerMemoryLocked()
}

// GetTriggers returns all triggers for a specific timing
func (t *table) GetTriggers(timing TriggerTiming, retired map[nativeTriggerSlot]struct{}, profile nativeTriggerProfile, input *nativeMutationInput) []TriggerDescription {
	var columns []*column
	compileName := t.clusterPublishedName()
	if input != nil {
		if input.target != t || input.owner == nil || input.columns == nil {
			panic("trigger input belongs to another native target")
		}
		columns = input.columns
		if input.source != nil {
			if names := input.source.names; names != nil {
				if name, present := names.names[t]; present {
					compileName = name
				}
			}
		}
	}
	t.mu.Lock()
	// A table can have many cache callbacks but no trigger for this
	// event. Size the snapshot for this timing under the same lock.
	capacity := 0
	for i := range t.Triggers {
		if t.Triggers[i].Timing == timing {
			capacity++
		}
	}
	result := make([]TriggerDescription, 0, capacity)
	if capacity == 0 {
		t.mu.Unlock()
		return result
	}
	type lazyTrigger struct {
		triggerIndex   int
		resultIndex    int
		cleanupColumn  *column
		orderedCleanup bool
	}
	lazy := make([]lazyTrigger, 0)
	for i := range t.Triggers {
		if t.Triggers[i].Timing != timing {
			continue
		}
		tr := t.Triggers[i]
		if profile == nativeMembershipTriggers && (!tr.cacheMembership || tr.cacheTarget == nil || !tr.IsSystem) {
			continue
		}
		if profile == nativeInternalTriggers && isUserTrigger(tr) {
			continue
		}
		if _, removed := retired[nativeTriggerSlot{tr.Name, tr.Timing}]; removed {
			continue
		}
		// A private declaration may rebind the same source spelling to another
		// immutable storage column. Its program belongs to this input, including
		// when the public header already has a compiled function.
		if input != nil && tr.hasSourceRowBinding() {
			tr.Func, tr.FuncPlan, tr.VectorFunc = scm.NewNil(), scm.NewNil(), scm.NewNil()
		}
		result = append(result, tr)
		if tr.nativeRecipe != nil {
			continue // fresh binding is compiled outside the header lock below
		}
		if col, ordered := t.dependencyCleanupColumn(tr); col != nil {
			lazy = append(lazy, lazyTrigger{triggerIndex: i, resultIndex: len(result) - 1,
				cleanupColumn: col, orderedCleanup: ordered})
			continue
		}
		if triggerScmerMissing(tr.Func) && (tr.checkDefinition != nil || !triggerScmerMissing(tr.FuncPlan) || tr.Language != "") {
			lazy = append(lazy, lazyTrigger{triggerIndex: i, resultIndex: len(result) - 1})
		}
	}
	t.mu.Unlock()
	if len(lazy) != 0 && columns == nil {
		columns = t.columnDeclarations()
	}
	for _, item := range lazy {
		tr := result[item.resultIndex]
		if tr.checkDefinition != nil {
			result[item.resultIndex] = t.compileCheckForUse(tr)
			continue
		}
		if item.cleanupColumn != nil {
			definition := item.cleanupColumn.Computor
			if item.orderedCleanup {
				definition = item.cleanupColumn.OrcMapReduceFn
			}
			if !definition.IsNil() {
				refs := extractScanJoinInfo(definition)
				if !item.orderedCleanup {
					for i := 0; i+1 < len(item.cleanupColumn.ComputorDependencies); i += 2 {
						refs = append(refs, scanJoinInfo{schema: item.cleanupColumn.ComputorDependencies[i],
							table: item.cleanupColumn.ComputorDependencies[i+1], unknownReads: true})
					}
				}
				tr.Func = t.dependencyCleanupProgram(item.cleanupColumn.Name, refs, item.orderedCleanup)
			} else {
				removals, recognized := readSystemTriggerRemovals(tr.Func)
				if !recognized {
					panic("unsupported persisted native dependency cleanup format")
				}
				tr.Func = compileSystemTriggerRemovals(removals)
			}
			tr.FuncPlan, tr.VectorFunc = scm.NewNil(), scm.NewNil()
			// Both branches above derive the finite native cleanup from the actual
			// column owner (or its validated predecessor ABI), never from a prefix or
			// an arbitrary body. Carry that existing proof with this event snapshot.
			tr.nativeCleanupOwner = t
		} else {
			compileTriggerForUse(t.schema.Name, compileName, &tr, columns)
		}
		tr.initialFKFootprint = nil
		tr.preservesUpdateValues = false
		result[item.resultIndex] = tr
		if input != nil && tr.hasSourceRowBinding() {
			// New code is retained until this actual producer drains. Borrowed
			// source/declaration strings keep their existing metadata owners.
			for _, value := range []scm.Scmer{tr.Func, tr.FuncPlan, tr.VectorFunc} {
				if !triggerScmerMissing(value) {
					input.bytes += uint64(scm.ComputeSize(value) - uint(unsafe.Sizeof(scm.Scmer{})))
				}
			}
			continue
		}

		t.mu.Lock()
		if item.triggerIndex < len(t.Triggers) {
			current := &t.Triggers[item.triggerIndex]
			if current.Name == tr.Name && current.Timing == tr.Timing && current.Source == tr.Source && current.Language == tr.Language && triggerScmerMissing(current.Func) && sameTriggerColumns(columns, t.columnDeclarations()) && compileName == t.clusterPublishedName() {
				current.Func = tr.Func
				current.FuncPlan = tr.FuncPlan
				current.VectorFunc = tr.VectorFunc
				// A lazy replacement is not the finite FK producer described by
				// an old optional descriptor. Ordinary callback sizes stay unknown.
				current.initialFKFootprint = nil
				current.preservesUpdateValues = false
				t.refreshTriggerMemoryLocked()
			}
		}
		t.mu.Unlock()
	}
	for i := range result {
		if result[i].nativeRecipe != nil {
			result[i] = t.selectGeneratedTriggerForInput(result[i], input)
		}
	}
	return result
}

// AddTrigger adds a trigger to the table. Automatically attempts to vectorize
// the trigger for batch execution (DELETE/INSERT patterns on prejoin tables).
func (t *table) AddTrigger(trigger TriggerDescription) {
	if trigger.nativeGeneratedBinding != nil || trigger.nativeGeneratedOwner != nil {
		panic("native generated event binding cannot be published")
	}
	if trigger.Timing.isStatement() {
		panic("statement trigger definitions require their native catalog owner")
	}
	// Auto-vectorize: try to produce a batch-aware version of the trigger
	// Contract: only internal/system triggers participate in automatic
	// vectorization. User-facing SQL triggers may have very large bodies;
	// walking their full AST during CREATE TRIGGER would make schema setup
	// disproportionately expensive without improving correctness.
	finalizeTriggerCompilation(&trigger)
	var refresh *transactionState
	t.mu.Lock()
	defer func() { t.mu.Unlock(); refreshIndependentLifecycleUndoMemory(refresh) }()
	// A new Add is a new slot, even if a caller copied an older header.
	trigger.undoSlot = newSchemaTriggerSlot()
	t.validateIndependentLifecycleUndoLocked(&trigger)
	for _, old := range t.Triggers {
		if old.Name == trigger.Name && old.IsSystem != trigger.IsSystem {
			panic("user and system trigger definitions cannot replace one another")
		}
	}
	t.addTriggerLocked(trigger)
	refresh = t.reconcileIndependentLifecycleUndoLocked(nil, &trigger)
}

// replaceTrigger publishes one already-compiled definition atomically. A
// conflicting reader must not observe removal of the preceding definition.
func (t *table) replaceTrigger(trigger TriggerDescription, transactions ...*TxContext) {
	if trigger.nativeGeneratedBinding != nil || trigger.nativeGeneratedOwner != nil {
		panic("native generated event binding cannot be published")
	}
	var refresh *transactionState
	t.mu.Lock()
	defer func() { t.mu.Unlock(); refreshIndependentLifecycleUndoMemory(refresh) }()
	t.ensureSchemaTriggerSlotsLocked()
	trigger.undoSlot = nil
	owned := len(transactions) != 0 && transactions[0].hasSchemaWriter(t.schema) && transactions[0].ownsSchemaNativeInput(t)
	userDefinition := !trigger.IsSystem
	for _, old := range t.Triggers {
		if old.Name == trigger.Name && (old.Timing.isStatement() || trigger.Timing.isStatement()) {
			panic("statement trigger definitions require their native catalog owner")
		}
		if old.Name == trigger.Name && old.IsSystem && !trigger.IsSystem {
			panic("system trigger definitions are owned by the storage engine")
		}
		if old.Name == trigger.Name && !old.IsSystem {
			userDefinition = true
		}
	}
	if owned {
		t.requireTriggerDeclarationMutationLocked(transactions[0])
	} else {
		t.validateIndependentLifecycleUndoLocked(&trigger)
		release := t.admitTriggerMutationLocked(trigger.Name, !userDefinition, trigger.Timing)
		defer release()
	}
	var previous *TriggerDescription
	for i, old := range t.Triggers {
		if old.Name == trigger.Name {
			copyHeader := old
			previous = &copyHeader
			trigger.undoSlot = old.undoSlot
			copy(t.Triggers[i:], t.Triggers[i+1:])
			clear(t.Triggers[len(t.Triggers)-1:])
			t.Triggers = t.Triggers[:len(t.Triggers)-1]
			break
		}
	}
	if trigger.undoSlot == nil {
		trigger.undoSlot = newSchemaTriggerSlot()
	}
	t.insertTriggerLocked(trigger)
	if !owned {
		refresh = t.reconcileIndependentLifecycleUndoLocked(previous, &trigger)
	}
}

// addTriggerLocked inserts a compiled trigger while the caller holds t.mu.
func (t *table) addTriggerLocked(trigger TriggerDescription) {
	release := t.admitTriggerMutationLocked(trigger.Name, trigger.IsSystem, trigger.Timing)
	defer release()
	t.insertTriggerLocked(trigger)
}

// insertTriggerLocked is the non-failing list publication primitive. Ordinary
// publishers admit the mutation first; an accepted FK decision already owns
// its exact names through the native declaration lease.
func (t *table) insertTriggerLocked(trigger TriggerDescription) {
	if trigger.undoSlot == nil {
		trigger.undoSlot = newSchemaTriggerSlot()
	}
	trigger.invocation = nil
	trigger.cacheTarget.rememberCacheTriggerSource(t)
	if t.cacheRetirementPending.Load() {
		GlobalCache.retireTable(trigger.cacheTarget)
	}
	// Keep trigger list ordered by priority (lower = earlier). For equal
	// priorities preserve registration order by inserting after existing ties.
	insertAt := len(t.Triggers)
	for i, tr := range t.Triggers {
		if tr.Priority > trigger.Priority {
			insertAt = i
			break
		}
	}
	t.Triggers = append(t.Triggers, TriggerDescription{})
	copy(t.Triggers[insertAt+1:], t.Triggers[insertAt:])
	t.Triggers[insertAt] = trigger
	t.refreshTriggerMemoryLocked()
}

// RemoveTrigger removes a trigger by name
func (t *table) RemoveTrigger(name string) bool {
	var refresh *transactionState
	t.mu.Lock()
	defer func() { t.mu.Unlock(); refreshIndependentLifecycleUndoMemory(refresh) }()
	removed, owner := t.removeTriggerLocked(name, nil)
	refresh = owner
	return removed
}

// A nil kind is trusted native cleanup. Public and generated-code entrypoints
// select their actual declaration owner while holding the same table mutex.
func (t *table) removeTriggerLocked(name string, system *bool, transactions ...*TxContext) (bool, *transactionState) {
	t.ensureSchemaTriggerSlotsLocked()
	for i, tr := range t.Triggers {
		if tr.Name == name {
			if tr.Timing.isStatement() {
				panic("statement trigger definitions require their native catalog owner")
			}
			if system != nil && tr.IsSystem != *system {
				if !*system {
					panic("system trigger definitions are owned by the storage engine")
				}
				return false, nil
			}
			owned := len(transactions) != 0 && transactions[0].hasSchemaWriter(t.schema) && transactions[0].ownsSchemaNativeInput(t)
			if owned {
				t.requireTriggerDeclarationMutationLocked(transactions[0])
			} else {
				release := t.admitTriggerMutationLocked(name, tr.IsSystem, tr.Timing)
				defer release()
			}
			copy(t.Triggers[i:], t.Triggers[i+1:])
			clear(t.Triggers[len(t.Triggers)-1:])
			t.Triggers = t.Triggers[:len(t.Triggers)-1]
			t.refreshTriggerMemoryLocked()
			var refresh *transactionState
			if !owned {
				refresh = t.reconcileIndependentLifecycleUndoLocked(&tr, nil)
			}
			return true, refresh
		}
	}
	return false, nil
}

// A name-only request selects one ACTUAL native header before writer setup.
// The packed callable/source identity is only a revalidation witness; it grants
// no authority and never follows a replacement by its public spelling. The
// existing cold slot identity only refuses an ABA replacement; it grants no
// native lifetime/schema/input authority and is not a warm-read requirement.
type triggerDeclarationSelection struct {
	table  *table
	header TriggerDescription
}

func (selected *triggerDeclarationSelection) matches(header TriggerDescription) bool {
	before := selected.header
	return before.undoSlot != nil && header.undoSlot == before.undoSlot &&
		header.Name == before.Name && header.Timing == before.Timing && header.Func == before.Func &&
		header.FuncPlan == before.FuncPlan && header.VectorFunc == before.VectorFunc &&
		header.Source == before.Source && header.Language == before.Language && header.SchemaOnly == before.SchemaOnly &&
		header.Hidden == before.Hidden && header.Disabled == before.Disabled && header.IsSystem == before.IsSystem &&
		header.Priority == before.Priority && header.Async == before.Async && slices.Equal(header.StatementEvents, before.StatementEvents) &&
		header.statementDefinition == before.statementDefinition && header.checkDefinition == before.checkDefinition &&
		header.cacheTarget == before.cacheTarget
}

// dropTrigger follows the same table-DDL-before-schema lock order as trigger
// creation. Tables may disappear between the catalog snapshot and locking, so
// each candidate is revalidated under schemalock before it is modified.
func (db *database) dropTrigger(tx *TxContext, name string) bool {
	defer func() {
		if tx != nil {
			tx.refreshSchemaMemory()
		}
	}()

	if tx == nil {
		var result bool
		schemaAutocommit(func(current *TxContext) { result = db.dropTrigger(current, name) })
		return result
	}
	// Accepted read admission resolves an endpoint, not writer authority.
	tx.readSchema(db, schemaReadDefinitions, nil, nil)
	db.GetRead(tx).Release()
	db.schemalock.RLock()
	tables := db.tables.GetAll()
	db.schemalock.RUnlock()
	var selected *triggerDeclarationSelection
	for _, target := range tables {
		func() {
			target.mu.Lock()
			defer target.mu.Unlock()
			target.ensureSchemaTriggerSlotsLocked()
			for _, header := range target.Triggers {
				if header.Name == name {
					copyHeader := header
					copyHeader.StatementEvents = slices.Clone(header.StatementEvents)
					selected = &triggerDeclarationSelection{table: target, header: copyHeader}
					return
				}
			}
		}()
		if selected != nil {
			break
		}
	}
	if selected == nil {
		return false
	}
	if selected.header.Timing.isStatement() {
		panic("statement trigger definitions require their native catalog owner")
	}
	if selected.header.IsSystem {
		panic("system trigger definitions are owned by the storage engine")
	}
	finish := tx.beginTriggerDeclarationPublication([]*table{selected.table})
	defer finish()
	return withSchemaStatement(tx, []*database{db}, schemaMutationTriggerDefinitions, func(binding *TxContext) bool {
		return db.removeTriggerDefinition(binding, name, false, selected)
	})
}

func (db *database) removeSystemTrigger(name string) bool {
	return db.removeTriggerDefinition(nil, name, true)
}

func (db *database) removeTriggerDefinition(tx *TxContext, name string, system bool, expected ...*triggerDeclarationSelection) bool {
	var refresh *transactionState
	defer func() { refreshIndependentLifecycleUndoMemory(refresh) }()
	defer db.GetWrite(tx).Release()
	db.schemalock.RLock()
	tables := db.tables.GetAll()
	db.schemalock.RUnlock()
	var selected *triggerDeclarationSelection
	if len(expected) != 0 {
		selected = expected[0]
		if selected == nil || selected.table == nil || selected.header.Name != name {
			panic("trigger DROP lost its actual selected declaration")
		}
		tables = []*table{selected.table}
	}

	for _, t := range tables {
		// Explicit DROP TRIGGER must not wait for unrelated table maintenance.
		// Cache eviction uses runtime dependency identities instead of this DDL
		// path, so no manager callback can wait on the owner's rebuild lock.
		// Revalidate below under the usual DDL/schema locks; this snapshot only
		// excludes non-owners and does not authorize removing a stale trigger.
		t.mu.Lock()
		ownsTrigger := false
		for _, tr := range t.Triggers {
			if tr.Name == name {
				ownsTrigger = true
				break
			}
		}
		t.mu.Unlock()
		if !ownsTrigger {
			if selected != nil {
				panic("trigger declaration changed during writer admission")
			}
			continue
		}
		if tx != nil {
			tx.recordSchema(t, false, nil)
			tx.claimSchemaNativeInput(t)
		}
		removed := func() bool {
			t.ddlMu.Lock()
			defer t.ddlMu.Unlock()
			db.schemalock.Lock()
			locked := true
			defer func() {
				if locked {
					db.schemalock.Unlock()
				}
			}()
			if db.tables.Get(t.Name) != t {
				if selected != nil {
					panic("trigger DROP endpoint was replaced during writer admission")
				}
				return false
			}
			if !system && !tableMaintenanceCapabilities(db.Name, t.Name).canAlter {
				requireTableMaintenance(db.Name, t.Name, maintenanceAlter)
			}
			removed := func() bool {
				t.mu.Lock()
				defer t.mu.Unlock()
				if selected != nil {
					matched := false
					for _, header := range t.Triggers {
						if header.Name == name && selected.matches(header) {
							matched = true
							break
						}
					}
					if !matched {
						panic("trigger declaration changed during writer admission")
					}
				}
				removed, owner := t.removeTriggerLocked(name, &system, tx)
				refresh = owner
				return removed
			}()
			if !removed {
				return false
			}
			// The persistence owner releases schemalock even on failure.
			locked = false
			db.saveLockedAndUnlock(tx, t.schemaSaveMode(), t)
			return true
		}()
		if removed {
			return true
		}
	}
	return false
}

// SetTriggerTarget refreshes only a runtime cache pin, including for hidden
// native callbacks. It does not replace a trigger's definition or grant system
// declaration ownership. Generated-definition callers validate that separately.
func (t *table) SetTriggerTarget(name string, target *table, acquire func(*TxContext) bool, release func()) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	for i := range t.Triggers {
		if t.Triggers[i].Name == name {
			target.rememberCacheTriggerSource(t)
			t.Triggers[i].cacheTarget = target
			t.Triggers[i].Acquire = acquire
			t.Triggers[i].Release = release
			return true
		}
	}
	return false
}

// rowToDict converts a dataset to a dict with column names
func (t *table) rowToDict(row dataset, input *nativeMutationInput) scm.Scmer {
	if row == nil {
		return scm.NewNil()
	}
	var columns []*column
	if input != nil {
		columns = input.columns
	} else {
		columns = t.Columns
	}
	fd := scm.NewFastDictValue(len(columns))
	for i, col := range columns {
		if i < len(row) {
			fd.Set(scm.NewString(col.Name), row[i], nil)
		}
	}
	return scm.NewFastDict(fd)
}

// dictToRow converts a dict back to a dataset using column order
func (t *table) dictToRow(dict scm.Scmer, columns []string) dataset {
	if dict.IsNil() {
		return nil
	}
	row := make(dataset, len(columns))
	if dict.IsFastDict() {
		fd := dict.FastDict()
		for i, col := range columns {
			if v, ok := fd.Get(scm.NewString(col)); ok {
				row[i] = v
			} else {
				row[i] = scm.NewNil()
			}
		}
	}
	return row
}

func stringSlicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func (t *table) beforeInsertOutputColumns(dict scm.Scmer, columns []string, declarations []*column) []string {
	result := make([]string, 0, len(declarations))
	seen := make(map[string]struct{}, len(columns))
	for _, col := range columns {
		result = append(result, col)
		seen[col] = struct{}{}
	}
	if !dict.IsFastDict() {
		return result
	}
	fd := dict.FastDict()
	for _, col := range declarations {
		if _, ok := seen[col.Name]; ok {
			continue
		}
		if _, ok := fd.Get(scm.NewString(col.Name)); ok {
			result = append(result, col.Name)
		}
	}
	return result
}

// A catalog checkpoint runs inside prepareSchemaCommit on the private
// decision binding. Admission is already closed and commitLocked rolls back
// the entire preparation on failure. Opening a public savepoint here would
// re-enter the decision. Ordinary catalog edits still need their own undo.
func (t *table) needsAfterTriggerSavepoint(tx *TxContext) bool {
	return tx != nil && !tx.hasStatementUndo() && !(tx.decisionExecutor != nil && nativeCatalogRelation(t))
}

// A bound unconditional column invalidation still fires once per event,
// including its own rollback boundary and dependent invalidation wave.
func (tr *TriggerDescription) needsTriggerRow() bool {
	return tr.nativeGeneratedBinding == nil || !tr.nativeGeneratedBinding.recipe.rowIndependent
}

// ExecuteTriggers executes all triggers for a specific timing (AFTER triggers).
// oldRow is nil for INSERT, newRow is nil for DELETE.
// Unless the statement or commit preparation owns rollback, create a savepoint;
// on panic the savepoint is rolled back before re-panicking.
// Triggers with Async=true are launched in a background goroutine (fire-and-forget).
func (t *table) ExecuteTriggers(timing TriggerTiming, oldRow, newRow dataset, tx *TxContext, input *nativeMutationInput) {
	triggers, release := nativeRowTriggerInvocations(tx, t.mutationTriggers(timing, input, tx), input != nil)
	defer release()
	session := txSessionScmer(tx)
	for _, tr := range triggers {
		if tr.Func.IsNil() {
			continue
		}
		// Build arguments: pass OLD and NEW as dicts with column names
		var oldDict, newDict scm.Scmer = scm.NewNil(), scm.NewNil()
		unchanged := timing == AfterUpdate && tr.unchangedCacheInputs(t, input, oldRow, newRow)
		if !unchanged && tr.needsTriggerRow() {
			switch timing {
			case BeforeInsert, AfterInsert:
				newDict = t.rowToDict(newRow, input)
			case BeforeDelete, AfterDelete:
				oldDict = t.rowToDict(oldRow, input)
			case BeforeUpdate, AfterUpdate:
				oldDict = t.rowToDict(oldRow, input)
				newDict = t.rowToDict(newRow, input)
			case AfterInvalidate:
				// no row data — column-level invalidation propagation
			}
		}
		if tr.Async && tx.hasStatementUndo() {
			panic("asynchronous triggers cannot participate in checked statement undo")
		}
		if tr.Async {
			// Fire-and-forget: run in background goroutine, no transaction context
			trFunc := tr.Func
			trName := tr.Name
			tName := t.Name
			go func() {
				defer func() {
					recover() // async triggers must not crash the process
					_ = trName
					_ = tName
				}()
				if !tr.acquireTarget(nil) {
					return
				}
				defer tr.releaseTarget()
				scm.Apply(trFunc, oldDict, newDict, session, scm.NewNil())
			}()
			continue
		}
		// Execute trigger with savepoint for proper rollback
		func() {
			tx := tr.invocation
			var sp Savepoint
			hasSavepoint := false
			if t.needsAfterTriggerSavepoint(tx) {
				sp = tx.CreateSavepoint()
				hasSavepoint = true
			}
			defer func() {
				if r := recover(); r != nil {
					if hasSavepoint {
						tx.RollbackToSavepoint(sp)
					}
					panic(triggerExecutionFailure(tr.Name, timing, t.Name, r))
				}
			}()
			if unchanged {
				return
			}
			scm.Apply(tr.Func, oldDict, newDict, session, txContextScmer(tx))
		}()
	}
}

// ExecuteTriggersBatch fires triggers once per trigger with a batch of rows.
// For triggers that have a vectorized form (VectorFunc), the batch is passed
// as a single call. For non-vectorized triggers, falls back to per-row execution.
func (t *table) ExecuteTriggersBatch(timing TriggerTiming, rows []dataset, isOld bool, tx *TxContext, input *nativeMutationInput) {
	if len(rows) == 0 {
		return
	}
	if len(rows) == 1 {
		// Single row: use the normal path
		if isOld {
			t.ExecuteTriggers(timing, rows[0], nil, tx, input)
		} else {
			t.ExecuteTriggers(timing, nil, rows[0], tx, input)
		}
		return
	}
	t.executeTriggerProgramsBatch(timing, rows, isOld, tx, input, t.mutationTriggers(timing, input, tx))
}

func (t *table) executeTriggerProgramsBatch(timing TriggerTiming, rows []dataset, isOld bool, tx *TxContext, input *nativeMutationInput, programs []TriggerDescription) {
	session := txSessionScmer(tx)
	triggers, release := nativeRowTriggerInvocations(tx, programs, input != nil)
	defer release()
	for _, tr := range triggers {
		if tr.Func.IsNil() {
			continue
		}
		if tr.Async && tx.hasStatementUndo() {
			panic("asynchronous triggers cannot participate in checked statement undo")
		}
		if tr.Async {
			// Each queued invocation acquires its own target pin. Holding one only
			// while launching goroutines would let eviction race their execution.
			for _, row := range rows {
				var oldDict, newDict scm.Scmer = scm.NewNil(), scm.NewNil()
				if isOld {
					oldDict = t.rowToDict(row, input)
				} else {
					newDict = t.rowToDict(row, input)
				}
				tr := tr
				go func() {
					defer func() { recover() }()
					if !tr.acquireTarget(nil) {
						return
					}
					defer tr.releaseTarget()
					scm.Apply(tr.Func, oldDict, newDict, session, scm.NewNil())
				}()
			}
			continue
		}
		func() {
			tx := tr.invocation
			// Check for vectorized trigger (VectorFunc set)
			if !tr.VectorFunc.IsNil() && !tx.hasStatementUndo() {
				// Build columnar dict-of-lists: {"col1": [v1,v2,...], "col2": [v1,v2,...]}
				colBatch := t.rowsToColumnar(rows)
				func() {
					var sp Savepoint
					hasSavepoint := false
					if t.needsAfterTriggerSavepoint(tx) {
						sp = tx.CreateSavepoint()
						hasSavepoint = true
					}
					defer func() {
						if r := recover(); r != nil {
							if hasSavepoint {
								tx.RollbackToSavepoint(sp)
							}
							// Vectorization failed: fall back to per-row
							for _, row := range rows {
								var oldDict, newDict scm.Scmer = scm.NewNil(), scm.NewNil()
								if isOld {
									oldDict = t.rowToDict(row, input)
								} else {
									newDict = t.rowToDict(row, input)
								}
								scm.Apply(tr.Func, oldDict, newDict, session, txContextScmer(tx))
							}
						}
					}()
					if isOld {
						scm.Apply(tr.VectorFunc, colBatch, scm.NewNil(), session, txContextScmer(tx))
					} else {
						scm.Apply(tr.VectorFunc, scm.NewNil(), colBatch, session, txContextScmer(tx))
					}
				}()
				return
			}
			// Fallback: per-row execution
			for _, row := range rows {
				var oldDict, newDict scm.Scmer = scm.NewNil(), scm.NewNil()
				if tr.needsTriggerRow() {
					if isOld {
						oldDict = t.rowToDict(row, input)
					} else {
						newDict = t.rowToDict(row, input)
					}
				}
				func() {
					var sp Savepoint
					hasSavepoint := false
					if t.needsAfterTriggerSavepoint(tx) {
						sp = tx.CreateSavepoint()
						hasSavepoint = true
					}
					defer func() {
						if r := recover(); r != nil {
							if hasSavepoint {
								tx.RollbackToSavepoint(sp)
							}
							panic(triggerExecutionFailure(tr.Name, timing, t.Name, r))
						}
					}()
					scm.Apply(tr.Func, oldDict, newDict, session, txContextScmer(tx))
				}()
			}
		}()
	}
}

// rowsToColumnar converts a batch of rows into columnar dict-of-lists format.
// Result: FastDict{"col1": [v1,v2,...], "col2": [v1,v2,...], ...}
// This is the optimal format for vectorized trigger bodies: get_assoc returns
// the entire column as a list, enabling batch operations like has?.
func (t *table) rowsToColumnar(rows []dataset) scm.Scmer {
	if len(rows) == 0 {
		return scm.NewNil()
	}
	cols := t.Columns
	// Build flat assoc: (col1 [v1,v2,...] col2 [v1,v2,...] ...)
	result := make([]scm.Scmer, 0, len(cols)*2)
	for ci, col := range cols {
		vals := make([]scm.Scmer, len(rows))
		for i, row := range rows {
			if row != nil && ci < len(row) {
				vals[i] = row[ci]
			} else {
				vals[i] = scm.NewNil()
			}
		}
		result = append(result, scm.NewString(col.Name), scm.NewSlice(vals))
	}
	return scm.NewSlice(result)
}

// rowToDictWithColumns converts a dataset to a dict using explicit column names
func (t *table) rowToDictWithColumns(row dataset, columns []string) scm.Scmer {
	if row == nil {
		return scm.NewNil()
	}
	fd := scm.NewFastDictValue(len(columns))
	for i, col := range columns {
		if i < len(row) {
			fd.Set(scm.NewString(col), row[i], nil)
		}
	}
	return scm.NewFastDict(fd)
}

// ExecuteTableLifecycleTriggers executes non-row-level table lifecycle triggers.
// These are non-row-level triggers: OLD and NEW are both nil.
// A cache retirement delegates only proved native column cleanup to the
// existing exact-target reverse-edge owner. Custom/source callbacks retain
// their actual caller's transaction; ordinary callers pass nil retirement.
func (t *table) ExecuteTableLifecycleTriggers(timing TriggerTiming, tx *TxContext, cacheRetirement *table) {
	if cacheRetirement != nil && (cacheRetirement != t || timing != AfterDropTable || !t.RuntimeOnly || !t.isEphemeralQueryTable()) {
		panic("native cleanup delegation requires its actual runtime cache retirement")
	}
	triggers := t.GetTriggers(timing, nil, nativeTriggerProfileFor(tx), nil)
	session := txSessionScmer(tx)
	for _, tr := range triggers {
		if cacheRetirement != nil && tr.nativeCleanupOwner == cacheRetirement {
			// keytableCleanup removes only source headers whose cacheTarget is this
			// exact generation. Name-based SCM removal could instead acquire a user
			// schema writer or erase a same-named replacement's dependencies.
			continue
		}
		if tr.nativeCleanupOwner == t && !t.RuntimeOnly && t.retired.Load() {
			// Accepted public DROP already exported its logical schema. These
			// generated edges are reconstructible runtime headers, not another
			// declaration transaction or arbitrary lifecycle callback.
			t.retireComputedDependencyHeaders(tr)
			continue
		}
		if tr.Func.IsNil() {
			continue
		}
		if !tr.acquireTarget(tx) {
			continue
		}
		tr.bindGeneratedTriggerAfterAcquire(tx)
		func() {
			defer tr.releaseTarget()
			defer func() {
				if r := recover(); r != nil {
					// lifecycle triggers are best-effort; log but don't propagate
					scm.PrintError(r)
				}
			}()
			if target := tr.nativeCacheDropTarget(); target != nil {
				// The existing acquired cache pin still owns this exact target.
				// A retired source's name-based body must not drop a replacement.
				dropRuntimeCacheIdentity(target, tx)
			} else {
				scm.Apply(tr.Func, scm.NewNil(), scm.NewNil(), session, txContextScmer(tx))
			}
		}()
	}
}

// retireComputedDependencyHeaders consumes only the existing finite cleanup
// event derived from this dropped generation's actual computed column. Source
// headers with a cacheTarget are already excluded from the durable catalog and
// restored through native registration. Retire them under the same publication
// locks as cache cleanup, without entering a post-decision schema transaction.
func (t *table) retireComputedDependencyHeaders(event TriggerDescription) {
	if event.nativeCleanupOwner != t || !event.IsSystem || event.Timing != AfterDropTable || t.RuntimeOnly || !t.retired.Load() {
		panic("native dependency cleanup requires its accepted dropped generation")
	}
	removals, recognized := readSystemTriggerRemovals(event.Func)
	if !recognized {
		panic("unsupported native dependency cleanup event")
	}
	bySchema := make(map[string]map[string]bool)
	for _, removal := range removals {
		if bySchema[removal.schema] == nil {
			bySchema[removal.schema] = make(map[string]bool)
		}
		bySchema[removal.schema][removal.name] = true
	}
	for schema, names := range bySchema {
		db := GetDatabase(schema)
		if db == nil {
			continue
		}
		func() {
			// Never retain a source lock while acquiring another schema. These
			// are runtime dependencies, like native cache registration/eviction;
			// no logical declaration, backend load or MOSI writer is acquired.
			db.schemalock.Lock()
			defer db.schemalock.Unlock()
			for _, source := range db.tables.GetAll() {
				func() {
					source.mu.Lock()
					defer source.mu.Unlock()
					kept := source.Triggers[:0]
					for _, header := range source.Triggers {
						// A same-name replacement, a custom header, or an unbound
						// historical program is not this generation's runtime edge.
						if header.IsSystem && header.cacheTarget == t && names[header.Name] {
							continue
						}
						kept = append(kept, header)
					}
					if len(kept) != len(source.Triggers) {
						clear(source.Triggers[len(kept):])
						source.Triggers = kept
						source.refreshTriggerMemoryLocked()
						db.schemaDirty.Store(true)
					}
				}()
			}
		}()
	}
}

// A finite source-cache lifecycle program carries an actual target binding.
// Current native compute and prejoin producers emit this sole DROP effect. An
// arbitrary/custom cache-target body retains ordinary callback execution; no
// prefix, target spelling or bound cache alone certifies its effects.
func (tr TriggerDescription) nativeCacheDropTarget() *table {
	target := tr.cacheTarget
	if tr.Timing != AfterDropTable || tr.Async || tr.Source != "" || tr.Language != "" ||
		(!tr.IsSystem && !tr.Hidden) || target == nil || !target.RuntimeOnly || !target.isEphemeralQueryTable() {
		return nil
	}
	value := tr.Func.WithoutSourceInfo()
	if !value.IsProc() {
		return nil
	}
	proc := value.Proc()
	params := proc.Params.WithoutSourceInfo()
	if proc.En != nil && proc.En != &scm.Globalenv || !params.IsSlice() || len(params.Slice()) != 4 ||
		(proc.NumVars != 0 && proc.NumVars != 4) {
		return nil
	}
	for i, name := range []string{"OLD", "NEW", "session"} {
		if !params.Slice()[i].WithoutSourceInfo().SymbolEquals(name) {
			return nil
		}
	}
	txParam := params.Slice()[3].WithoutSourceInfo()
	if !txParam.IsSymbol() {
		return nil
	}
	body := proc.Body.WithoutSourceInfo()
	// Optimizer-normalized single-expression sequences have no other effects.
	for body.IsSlice() && len(body.Slice()) == 2 && callHeadIs(body.Slice()[0], "begin", "!begin", "begin_mut") {
		body = body.Slice()[1].WithoutSourceInfo()
	}
	if !body.IsSlice() || len(body.Slice()) != 5 {
		return nil
	}
	call := body.Slice()
	head := call[0].WithoutSourceInfo()
	if head.IsSymbol() {
		if !head.SymbolEquals("droptable") {
			return nil
		}
		// The closed global frame must still select the native builtin, not
		// an administrator's deliberate replacement of that global symbol.
		head = scm.Globalenv.Vars["droptable"]
	}
	declaration := scm.DeclarationForValue(head)
	if declaration == nil || declaration.Name != "droptable" {
		return nil
	}
	schema, name, absent := call[1].WithoutSourceInfo(), call[2].WithoutSourceInfo(), call[3].WithoutSourceInfo()
	if !schema.IsString() || schema.String() != target.schema.Name || !name.IsString() || name.String() != target.Name ||
		!absent.IsBool() || !absent.Bool() {
		return nil
	}
	argument := call[4].WithoutSourceInfo()
	if proc.NumberedOnly {
		if !argument.IsNthLocalVar() || argument.NthLocalVar() != 3 {
			return nil
		}
	} else if !argument.IsSymbol() || argument.Symbol() != txParam.Symbol() {
		return nil
	}
	return target
}

// Finish only native dependency retirement while accepted schema publication
// still owns its capabilities. Consume those completed generated headers on
// the retired object; arbitrary bodies retain their original order for the
// existing finalizer after capabilities/resource admission have been released.
func (t *table) finishComputedDependencyHeaders() {
	finished := make(map[string]bool)
	for _, event := range t.GetTriggers(AfterDropTable, nil, nativeInternalTriggers, nil) {
		if event.nativeCleanupOwner == t {
			t.retireComputedDependencyHeaders(event)
			finished[event.Name] = true
		}
	}
	if len(finished) == 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	kept := t.Triggers[:0]
	for _, header := range t.Triggers {
		if finished[header.Name] {
			if column, _ := t.dependencyCleanupColumn(header); column != nil {
				continue
			}
		}
		kept = append(kept, header)
	}
	clear(t.Triggers[len(kept):])
	t.Triggers = kept
	t.refreshTriggerMemoryLocked()
}

func executeRegisteredCreateTableTriggers(t *table, tx *TxContext) {
	registrations := getCreateTableTriggers(t.schema.Name, t.Name)
	if len(registrations) == 0 {
		return
	}
	session := txSessionScmer(tx)
	for _, reg := range registrations {
		trigger := reg.triggerDescription()
		compileTriggerForUse(t.schema.Name, t.clusterPublishedName(), &trigger, t.columnDeclarations())
		if triggerScmerMissing(trigger.Func) {
			continue
		}
		scm.Apply(trigger.Func, scm.NewNil(), scm.NewNil(), session, txContextScmer(tx))
	}
}

// splitBeforeInsertTriggers consumes one published list. Final validators keep
// their producer's native capability; public callbacks remain in the early phase.
func splitBeforeInsertTriggers(triggers []TriggerDescription) (early, final []TriggerDescription) {
	for _, trigger := range triggers {
		if trigger.needsFinalInsertValues {
			final = append(final, trigger)
		} else {
			early = append(early, trigger)
		}
	}
	return
}

// Retain the existing per-callback savepoint and IGNORE recovery boundary. It
// does not rewind user callbacks that completed before this invocation.
func (t *table) invokeBeforeInsertTrigger(trigger TriggerDescription, newDict scm.Scmer, isIgnore bool, tx *TxContext) (returned scm.Scmer, ok bool) {
	ok = true
	var sp Savepoint
	hasSavepoint := tx != nil && !tx.hasStatementUndo()
	if hasSavepoint {
		sp = tx.CreateSavepoint()
	}
	defer func() {
		if failure := recover(); failure != nil {
			if hasSavepoint {
				tx.RollbackToSavepoint(sp)
			}
			if isIgnore {
				ok = false
				return
			}
			panic(triggerExecutionFailure(trigger.Name, BeforeInsert, t.Name, failure))
		}
	}()
	returned = scm.Apply(trigger.Func, scm.NewNil(), newDict, txSessionScmer(tx), txContextScmer(tx))
	return
}

// Ordinary BEFORE callbacks may modify NEW, before sanitization/ID allocation.
// Trigger selection and declarations belong to the same admitted native input;
// a private column must not be normalized through the public table header.
func (t *table) executeBeforeInsertTriggerRow(columns []string, row dataset, triggers []TriggerDescription, isIgnore bool, tx *TxContext, declarations []*column) ([]string, dataset, bool) {
	tx = nativeRowTriggerInvocation(tx, nil)
	if len(triggers) == 0 {
		return columns, row, true
	}
	newDict := t.rowToDictWithColumns(row, columns)
	triggerOk := true
	for _, trigger := range triggers {
		if trigger.Func.IsNil() {
			continue
		}
		returned, ok := t.invokeBeforeInsertTrigger(trigger, newDict, isIgnore, tx)
		if !ok {
			triggerOk = false
			break
		}
		if !returned.IsNil() && returned.IsFastDict() {
			newDict = returned
		}
	}
	if !triggerOk {
		return nil, nil, false
	}
	rowColumns := t.beforeInsertOutputColumns(newDict, columns, declarations)
	return rowColumns, t.dictToRow(newDict, rowColumns), true
}

func (t *table) ExecuteBeforeInsertTriggers(columns []string, values [][]scm.Scmer, triggers []TriggerDescription, isIgnore bool, tx *TxContext, declarations []*column) ([]string, [][]scm.Scmer) {
	if len(triggers) == 0 {
		return columns, values
	}

	resultColumns := append([]string(nil), columns...)
	rowColumns := make([][]string, 0, len(values))
	result := make([][]scm.Scmer, 0, len(values))
	for _, row := range values {
		newColumns, newRow, ok := t.executeBeforeInsertTriggerRow(columns, row, triggers, isIgnore, tx, declarations)
		if !ok {
			continue
		}
		if len(result) == 0 {
			resultColumns = append([]string(nil), newColumns...)
		}
		rowColumns = append(rowColumns, newColumns)
		result = append(result, newRow)
	}
	if len(result) == 0 {
		return resultColumns, result
	}
	for _, cols := range rowColumns[1:] {
		if !stringSlicesEqual(resultColumns, cols) {
			allColumns := make([]string, len(declarations))
			for i, col := range declarations {
				allColumns[i] = col.Name
			}
			for i, row := range result {
				result[i] = t.dictToRow(t.rowToDictWithColumns(row, rowColumns[i]), allColumns)
			}
			return allColumns, result
		}
	}
	return resultColumns, result
}

// validateFinalInsertRows invokes only the native producer's finite scalar
// validators after sanitization and outer ID preparation, before routing/locks.
// Return values cannot modify the prepared row or add unsanitized output cells.
func (t *table) validateFinalInsertRows(columns []string, values [][]scm.Scmer, validators []TriggerDescription, isIgnore bool, tx *TxContext) [][]scm.Scmer {
	if len(validators) == 0 {
		return values
	}
	accepted := make([][]scm.Scmer, 0, len(values))
	for _, row := range values {
		newDict := t.rowToDictWithColumns(row, columns)
		valid := true
		for _, validator := range validators {
			if !validator.needsFinalInsertValues || validator.Func.IsNil() {
				panic("native final INSERT validator is unavailable")
			}
			if _, ok := t.invokeBeforeInsertTrigger(validator, newDict, isIgnore, tx); !ok {
				valid = false
				break
			}
		}
		if valid {
			accepted = append(accepted, row)
		}
	}
	return accepted
}

// ExecuteBeforeUpdateTriggers executes BEFORE UPDATE triggers.
// oldRow: the current row values (all columns in table order)
// newRow: the row with changes applied (all columns in table order)
// Returns the modified newRow. Panics from triggers propagate to the caller.
func (t *table) ExecuteBeforeUpdateTriggers(oldRow, newRow dataset, tx *TxContext, input *nativeMutationInput, declarations []*column) (dataset, []TriggerDescription) {
	triggers := t.mutationTriggers(BeforeUpdate, input, tx)
	tx = nativeRowTriggerInvocation(tx, nil)
	if len(triggers) == 0 {
		return newRow, nil
	}
	var final []TriggerDescription

	// Consume the same immutable declaration vector as the admitted row input.
	columns := make([]string, len(declarations))
	for i, col := range declarations {
		columns[i] = col.Name
	}

	oldDict := t.rowToDictWithColumns(oldRow, columns)
	newDict := t.rowToDictWithColumns(newRow, columns)

	// Execute ordinary BEFORE callbacks; final predicates cannot modify NEW.
	for _, tr := range triggers {
		if tr.needsFinalUpdateValues {
			final = append(final, tr)
			continue
		}
		if tr.Func.IsNil() {
			continue
		}
		func() {
			var sp Savepoint
			hasSavepoint := false
			if tx != nil && !tx.hasStatementUndo() {
				sp = tx.CreateSavepoint()
				hasSavepoint = true
			}
			defer func() {
				if r := recover(); r != nil {
					if hasSavepoint {
						tx.RollbackToSavepoint(sp)
					}
					panic(triggerExecutionFailure(tr.Name, BeforeUpdate, t.Name, r))
				}
			}()
			returned := scm.Apply(tr.Func, oldDict, newDict, txSessionScmer(tx), txContextScmer(tx))
			if !returned.IsNil() && (returned.IsFastDict() || returned.IsSlice()) {
				newDict = returned
			}
		}()
	}

	// Convert modified dict back to row
	return t.dictToRow(newDict, columns), final
}

// ExecuteBeforeDeleteTriggers executes BEFORE DELETE triggers.
// oldRow: the row being deleted (all columns in table order)
// Returns true if delete should proceed, false to abort.
// Panics from triggers propagate to the caller.
func (t *table) ExecuteBeforeDeleteTriggers(oldRow dataset, tx *TxContext, input *nativeMutationInput, declarations []*column) bool {
	tx = nativeRowTriggerInvocation(tx, nil)
	triggers := t.mutationTriggers(BeforeDelete, input, tx)
	if len(triggers) == 0 {
		return true
	}

	// Build column names from table
	columns := make([]string, len(declarations))
	for i, col := range declarations {
		columns[i] = col.Name
	}

	oldDict := t.rowToDictWithColumns(oldRow, columns)

	// Execute all BEFORE DELETE triggers
	for _, tr := range triggers {
		if tr.Func.IsNil() {
			continue
		}
		var returned scm.Scmer
		func() {
			var sp Savepoint
			hasSavepoint := false
			if tx != nil && !tx.hasStatementUndo() {
				sp = tx.CreateSavepoint()
				hasSavepoint = true
			}
			defer func() {
				if r := recover(); r != nil {
					if hasSavepoint {
						tx.RollbackToSavepoint(sp)
					}
					panic(triggerExecutionFailure(tr.Name, BeforeDelete, t.Name, r))
				}
			}()
			returned = scm.Apply(tr.Func, oldDict, scm.NewNil(), txSessionScmer(tx), txContextScmer(tx))
		}()
		// If trigger explicitly returns false, abort delete.
		// nil return (side-effect-only triggers) does NOT abort.
		if returned.IsBool() && !scm.ToBool(returned) {
			return false
		}
	}

	return true
}
