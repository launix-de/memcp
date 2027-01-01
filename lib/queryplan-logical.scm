/*
Copyright (C) 2023, 2024, 2026  Carl-Philip Haensch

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

/*
Neumann compiler rebuild
------------------------

This file is the clean query compiler pipeline:

parser AST -> normalize_sql_syntax -> decorrelate_logical_query
-> optimize_logical_query -> build_queryplan

The logical IR deliberately uses a small set of combined operators instead of
textbook one-operation nodes:

query-block  SELECT/FROM/JOIN/WHERE/project/ORDER/LIMIT work unit
group-stage  domain-D/keytable/aggregate/EXISTS/HAVING work unit
union-block  set operator work unit
orc-stage    ordered-reduced computed column barrier for incompatible windows

There is no logical scan operator.  scan, scan_order, scan_order_multi, index
bounds, update callbacks, temp tables and fused loops are physical choices made
by build_queryplan after the logical program is decorrelated and optimized.

The Neumann/top-down invariant is strict: untangle_query must remove logical
subquery expressions.  Correlated scalar/EXISTS/IN forms become explicit domain
and keytable work; they must not survive as scalar fallback calls hidden inside
expression lowering.  Unsupported forms should fail early and loudly until a
relational rewrite exists.

Logical trees may be deep.  That depth is compiler structure, not a license to
materialize.  The lowering goal is to fuse filter, projection, joins, ordering,
limits and DML sinks into the strongest physical scan available.  Materialization
is reserved for real barriers: keytables/groups, ORC columns, unions with global
ordering/deduplication, deduplicated domains and once-limit/scalar caches.
Group stages are referenced from query-block sources through logical
stage-output relations.  Those aliases are stable enough for expression rewrites
such as SUM(x) -> stage_alias.agg, but they are not physical table names.
build_queryplan resolves a stage-output through a group-cache decision.  The
default group cache is a generated keytable; later optimizers may choose an existing
referenced table when the final group/domain keys match a foreign-key entity.
Window functions are not ORCs by default.  If the query is unordered and has a
single window domain, build_queryplan should run the main scan in that window
order and compute the value in the scan accumulator.  ORCs are only needed when
multiple window domains need incompatible orders, or when the final query order
conflicts with the window order.  Pure partition aggregates use group-stage /
keytable lookup, not ORC.  In hot paths, avoid using runtime row lists as a
general adapter; prefer emitting a single fused scan/keytable builder once the
logical rules are clear.

Keep the code small and explicit.  Do not reintroduce legacy fallback branches,
parser-specific operator variants, or early subselect recompilation.  SQL and
PostgreSQL parsers should both lower to the same combined operators.
*/

/* ------------------------------------------------------------------------- */
/* Small assoc helpers                                                        */

(define get_schema (lambda (schema tbl tx)
	(if (equal?? schema "information_schema")
		(information_schema_column_catalog schema tbl)
		(begin
			(schema_read tx schema)
			(define handle (table schema false tbl false tx))
			(if handle (show handle "columns" tx) '())))))

/* Runtime proof guards ask for one declared column, not a new logical source.
Native reads borrow one immutable publication; virtual catalogs own their fixed
column directory. Missing relations/columns return nil, owner errors propagate. */
(define get_column_schema (lambda (schema tbl column tx)
	(if (equal?? schema "information_schema")
		(find (information_schema_column_catalog schema tbl)
			(lambda (declaration) (equal?? (declaration "Field") column)) nil)
		(begin
			(define handle (table schema false tbl false tx))
			(if handle (show handle "column" column true tx) nil)))))

/* Runtime-only helper columns (window-function row-number caches, correlated
lookup carriers) share the naming conventions already used elsewhere to keep
them out of filter feedback and plan serialization: a "." or "$" prefix, or
the "__orc_" family. Implicit INSERT/UPSERT column lists must skip them too,
since get_schema surfaces them alongside real columns. */
(define orc_column_name? (lambda (col)
	(and (string? col) (and (>= (strlen col) 6) (equal? (substr col 0 6) "__orc_")))))
(define internal_column_name? (close_procedure ((lambda (orc_column_name?)
	(lambda (name)
		(and (string? name) (or
			(orc_column_name? name)
			(and (> (strlen name) 0) (or
				(equal? (substr name 0 1) ".")
				(equal? (substr name 0 1) "$"))))))) orc_column_name?)))

/* The emitted metadata/filter programs reuse this immutable predicate value.
Its argument is the complete input; no invocation context is captured. */
(register_queryplan_callables (list internal_column_name?))

(define table_insertable_columns (lambda (schema tbl tx)
	(filter (map (get_schema schema tbl tx) (lambda (col) (col "Field")))
		(lambda (name) (not (internal_column_name? name))))))

(define qassoc_get (lambda (xs key default)
	(get_assoc_pairlist (coalesceNil xs '()) key default)))

(define qassoc_set (lambda (xs key value)
	(cons (list key value)
		(filter (coalesceNil xs '()) (lambda (entry) (match entry
			(cons k _) (not (equal? k key))
			true))))))

(define qassoc_set_without (lambda (xs key value removed_key)
	(cons (list key value)
		(filter (coalesceNil xs '()) (lambda (entry) (match entry
			(cons k _) (and (not (equal? k key)) (not (equal? k removed_key)))
			true))))))

(define planner_effective_session (lambda (planning_session)
	planning_session))

/* Physical lowering carries the compile-only request handles in query-block
facts. They are native values and disappear with the logical IR when the
runtime recipe is emitted. */
(define planner_context_session (lambda (facts)
	(qassoc_get facts (quote physical_planning_session) nil)))

(define planner_context_tx (lambda (facts)
	(qassoc_get facts (quote physical_planning_tx) nil)))

/* Logical result-source names identify values, not the physical request which
happened to prepare them. Share this exact compile-fact boundary with aggregate
recipes. A UNION's frozen identity is another derived compiler receipt; its
actual branches, multiplicity and window remain in the value recipe. */
(define query_value_recipe_facts (lambda (facts)
	(filter (coalesceNil facts '()) (lambda (fact)
		(not (has? (list 'physical_planning_session 'physical_planning_tx
			'lowering_catalog 'stage_catalog 'physical_union_identity) (car fact)))))))

/* Strip compiler facts only at recognized relation constructors. Every actual
operator field and semantic fact remains; quoted data and opaque callables keep
all of their original data/captures, including invalid request captures. This
recipe is identity data only: execution retains the original relation. */
(define logical_relation_identity_recipe (lambda (expr)
	(match expr
		((symbol quote) _datum) expr
		((quote quote) _datum) expr
		((symbol query-block) schema sources fields condition grouping having ordering limit offset hidden stages facts)
		(make_query_block schema
			(logical_relation_identity_recipe sources) (logical_relation_identity_recipe fields)
			(logical_relation_identity_recipe condition) (logical_relation_identity_recipe grouping)
			(logical_relation_identity_recipe having) (logical_relation_identity_recipe ordering)
			(logical_relation_identity_recipe limit) (logical_relation_identity_recipe offset)
			(logical_relation_identity_recipe hidden) (logical_relation_identity_recipe stages)
			(logical_relation_identity_recipe (query_value_recipe_facts facts)))
		((symbol union-block) mode branches ordering limit offset facts)
		(make_union_block mode (logical_relation_identity_recipe branches)
			(logical_relation_identity_recipe ordering) (logical_relation_identity_recipe limit)
			(logical_relation_identity_recipe offset)
			(logical_relation_identity_recipe (query_value_recipe_facts facts)))
		((symbol group-stage) id input domain keys aggregates having output ordering limit offset facts)
		(make_group_stage id (logical_relation_identity_recipe input)
			(logical_relation_identity_recipe domain) (logical_relation_identity_recipe keys)
			(logical_relation_identity_recipe aggregates) (logical_relation_identity_recipe having)
			(logical_relation_identity_recipe output) (logical_relation_identity_recipe ordering)
			(logical_relation_identity_recipe limit) (logical_relation_identity_recipe offset)
			(logical_relation_identity_recipe (query_value_recipe_facts facts)))
		(cons head tail) (cons (logical_relation_identity_recipe head)
			(map tail logical_relation_identity_recipe))
		_ expr)))

/* Cost-model decisions register the condition which keeps their chosen branch
valid in a compile-local newsession. cached_parse installs the accumulator;
direct planner users deliberately remain unaffected. The structural catalogs
deduplicate immutable ASTs without serializing the growing expressions. */
(define planner_record_guard_condition (lambda (condition planning_session phase)
	(begin
		(define planning_session (planner_effective_session planning_session))
		(define condition_accumulator (if (nil? planning_session) nil
			(planning_session "__memcp_queryplan_guard_conditions")))
		(if (nil? condition_accumulator)
			condition
			(begin
				(define condition_catalog (planning_session "__memcp_queryplan_guard_condition_catalog"))
				/* The constructor declares observational work. Unknown/legacy tags are
				semantic; a semantic duplicate always dominates a prior cost tag. */
				(define guard_phase (if (expression_equal? phase "cost") "cost" "semantic"))
				(if (nil? condition_catalog) nil
					(and (condition_catalog condition) (not (expression_equal? guard_phase "cost")))
					(condition_catalog condition "semantic") nil)
				(if (nil? condition_catalog)
					(condition_accumulator (string condition) condition)
					(if (condition_catalog condition)
						nil
						(begin
							(define count (coalesceNil (condition_accumulator "count") 0))
							(condition_catalog condition guard_phase)
							(condition_accumulator (concat "condition:" count) condition)
							(condition_accumulator "count" (+ count 1)))))
				(define covered_bindings (planning_session "__memcp_queryplan_guarded_session_keys"))
				(if (nil? covered_bindings)
					nil
					(reduce (planner_guard_runtime_session_reads condition) (lambda (_ expr)
						(covered_bindings (if (nil? condition_catalog) (string expr) expr) true)) nil))
				condition)))))

/* Retain concrete cost inputs. Storage generations and hashes are not
statistics and must never decide whether a physical plan remains applicable. */
(define planner_record_statistics_dependency (lambda (table_expr statistics planning_session)
	(begin
		(define planning_session (planner_effective_session planning_session))
		(define dependencies (if (nil? planning_session) nil
			(planning_session "__memcp_queryplan_statistics_dependencies")))
		(if (nil? dependencies)
			nil
			(begin
				(define catalog
					(planning_session "__memcp_queryplan_statistics_dependency_catalog"))
				(if (catalog table_expr)
					nil
					(begin
						(define count (coalesceNil (dependencies "count") 0))
						(catalog table_expr true)
						(dependencies (concat "dependency:" count)
							(list table_expr statistics))
						(dependencies "count" (+ count 1)))))))))

(define planner_guarded_choice (lambda (chosen condition planning_session phase)
	(begin
		(planner_record_guard_condition
			(if chosen condition (list (quote not) condition)) planning_session phase)
		chosen)))

/* EXPLAIN PHYSICAL installs this compile-local event sink. Physical lowering
records only decisions it actually makes; ordinary compilation has no sink and
therefore keeps the same plan and cache behavior. Numeric cost records retain
their calibrated nanosecond/memory components so rejected alternatives can be
compared without reverse-engineering the generated Scheme plan. */
(define planner_physical_explain_accumulator (lambda (planning_session)
	(begin
		(define planning_session (planner_effective_session planning_session))
		(if (nil? planning_session) nil (planning_session "__memcp_explain_physical")))))

(define planner_record_physical_decision (lambda (decision planning_session)
	(begin
		(define accumulator (planner_physical_explain_accumulator planning_session))
		(if (nil? accumulator)
			decision
			(begin
				(define decision_id (qassoc_get decision "decision_id" nil))
				(define seen_key (if (nil? decision_id) nil (concat "seen:" decision_id)))
				(if (and (not (nil? seen_key)) (accumulator seen_key))
					nil
					(begin
						(define count (coalesceNil (accumulator "count") 0))
						(accumulator (concat "decision:" count) decision)
						(accumulator "count" (+ count 1))
						(if (nil? seen_key) nil (accumulator seen_key true))))
				decision)))))

(define planner_physical_explain_decisions (lambda (accumulator)
	(map (produceN (coalesceNil (accumulator "count") 0)) (lambda (idx)
		(accumulator (concat "decision:" idx))))))

/* CALIBRATE compiles the same logical query repeatedly with one explicitly
forced physical alternative. Overrides are compile-local and keyed by the
stable logical stage identity, so nested decisions cannot accidentally consume
an override intended for a sibling edge. */
(define planner_physical_override (lambda (decision_id planning_session)
	(begin
		(define planning_session (planner_effective_session planning_session))
		(define overrides (if (nil? planning_session) nil (planning_session "__memcp_physical_overrides")))
		(if (nil? overrides) nil (qassoc_get overrides decision_id nil)))))

(define planner_physical_choice (lambda (decision_id normal_choice alternatives planning_session)
	(begin
		(define forced (planner_physical_override decision_id planning_session))
		(if (nil? forced)
			normal_choice
			(if (contains? alternatives forced)
				forced
				(error (concat "Unknown physical alternative `" forced "` for " decision_id)))))))

(define planner_cost_explain (lambda (cost)
	(list
		(list "startup_ns" (qassoc_get cost (quote startup_ns) 0))
		(list "row_ns" (qassoc_get cost (quote row_ns) 0))
		(list "probe_ns" (qassoc_get cost (quote probe_ns) 0))
		(list "batch_startup_ns" (qassoc_get cost (quote batch_startup_ns) 0))
		(list "batch_row_ns" (qassoc_get cost (quote batch_row_ns) 0))
		(list "build_ns" (qassoc_get cost (quote build_ns) 0))
		(list "memory_bytes" (qassoc_get cost (quote memory_bytes) 0))
		(list "compile_ns" (qassoc_get cost (quote compile_ns) 0))
		(list "expected_rows" (qassoc_get cost (quote expected_rows) nil))
		(list "confidence" (qassoc_get cost (quote confidence) nil))
		(list "execution_ns" (qassoc_get cost (quote execution_ns) 0))
		(list "total_ns" (qassoc_get cost (quote total_ns) 0)))))

/* Domain keys are expressions. Truth coercion would conflate a boolean
key with an unrelated nonempty name. Keep the first occurrence in
operator/argument order, indexing only the completed dependency list. */
(define distinct_binding_expressions (lambda (items)
	(if (< (count items) 2) items (begin
		(define seen (make_structural_catalog 'ast))
		(filter items (lambda (item)
			(if (seen item) false (begin (seen item true) true))))))))

(define group_key_expr_index (lambda (keys expr)
	(find (produceN (count keys)) (lambda (i) (expression_equal? expr (nth keys i))) nil)))

/* Preserve explicit GROUP BY positions, including repeated expressions. */
(define group_keys_with_session_bindings (lambda (explicit_keys session_keys)
	(merge (list explicit_keys (filter session_keys (lambda (expr)
		(nil? (group_key_expr_index explicit_keys expr))))))))

/* A scoped program binds feedback and iteration inputs internally.
Only its external domain contributes to the logical caller. */
(define collect_session_reads (lambda (expr executable)
	(match expr
		((symbol quote) _datum) '()
		((quote quote) _datum) '()
		(cons head tail) (begin
			(define read (if (equal? (count tail) 1) (query_session_read_expr expr) nil))
			(if (not (nil? read)) (list read)
				(and (not executable) (group_stage? expr) (scoped_relational_program_stage? expr))
				(collect_session_reads (gs_domain expr) false)
				(merge (cons (collect_session_reads head executable)
					(map tail (lambda (child) (collect_session_reads child executable)))))))
		_ '())))

(define planner_guard_runtime_session_reads (lambda (expr)
	(distinct_binding_expressions (collect_session_reads expr true))))

/* Runtime statistic expressions recur throughout dynamic-programming costs.
Bind each unique expression once in the final guard instead of rereading the
catalog for every comparison. The binding catalog is compile-local as well. */
(define planner_guard_runtime_binding (lambda (expr planning_session dependencies)
	(begin
		(define planning_session (planner_effective_session planning_session))
		(define bindings (if (nil? planning_session) nil (planning_session "__memcp_queryplan_guard_bindings")))
		(if (nil? bindings)
			expr
			(begin
				(define binding_catalog (planning_session "__memcp_queryplan_guard_binding_catalog"))
				(define key (if (nil? binding_catalog) (string expr) expr))
				(define existing (if (nil? binding_catalog) (bindings key) (binding_catalog key)))
				(if (nil? existing)
					(begin
						(define binding (list
							(symbol (concat "__queryplan_guard_value_" (stable_structural_hash expr false)))
							expr
							/* Opaque metadata consumers declare their interpreted inputs;
							ordinary quoted data must not count as a runtime session read. */
							(distinct_binding_expressions (merge (list (planner_guard_runtime_session_reads expr)
								(coalesceNil dependencies '()))))))
						(if (nil? binding_catalog)
							(bindings key binding)
							(begin
								(define count (coalesceNil (bindings "count") 0))
								(binding_catalog key binding)
								(bindings (concat "binding:" count) binding)
								(bindings "count" (+ count 1))))
						(car binding))
					(car existing)))))))

/* Expensive physical choices may depend on a cardinality which is unknowable
from source-local statistics (for example after projecting a selective RHS
through a heavily skewed foreign key). Register one request-local preparation
instead of guessing that correlation. cached_parse executes the producer once
before its side-effect-free guards, stores both the reusable value and its
metric, and makes them visible to a recompilation of the same request. */
(define planner_queryplan_observation_value_key (lambda (decision_id)
	(concat "__memcp_queryplan_observation_value_" (fnv_hash decision_id))))

(define planner_queryplan_observation_metric_key (lambda (decision_id)
	(concat "__memcp_queryplan_observation_metric_" (fnv_hash decision_id))))

/* Adaptive values are executable request-local objects (often RecSets), not
connection state. The outer session owns their concurrent flight, while the
query generation is the scope that releases them after execution. */
(define planner_queryplan_observation_session_expr (lambda ()
	(list
		(quote session)
		"get_or_compute_scoped"
		(list (quote tx_query) (quote tx))
		"__memcp_queryplan_observations"
		(quote tx)
		(list (quote lambda) (list (quote tx)) (list (quote newsession))))))

(define planner_queryplan_observation_read_expr (lambda (key)
	(list
		(list
			(physical_query_session_symbol)
			"get_or_compute_scoped"
			(physical_query_scope_symbol)
			"__memcp_queryplan_observations"
			(quote tx)
			(list (quote lambda) (list (quote tx)) (list (quote newsession))))
		key)))

(define planner_queryplan_observation_current_read_expr (lambda (key)
	(list (planner_queryplan_observation_session_expr) key)))

(define planner_register_queryplan_observation (lambda (decision_id producer metric_expr planning_session)
	(begin
		(define planning_session (planner_effective_session planning_session))
		(define preparations (if (nil? planning_session) nil (planning_session "__memcp_queryplan_preparations")))
		(if (nil? preparations)
			nil
			(begin
				(define key (concat "observation:" decision_id))
				(if (preparations key)
					nil
					(begin
						(define count (coalesceNil (preparations "count") 0))
						(preparations key true)
						(preparations (concat "preparation:" count)
							(list decision_id producer metric_expr))
						(preparations "count" (+ count 1))))
				(list
					(planner_queryplan_observation_value_key decision_id)
					(planner_queryplan_observation_metric_key decision_id)))))))

(define planner_queryplan_observation_registered? (lambda (decision_id planning_session)
	(begin
		(define planning_session (planner_effective_session planning_session))
		(define preparations (if (nil? planning_session) nil (planning_session "__memcp_queryplan_preparations")))
		(and (not (nil? preparations))
			(preparations (concat "observation:" decision_id))))))

(define planner_queryplan_observed_metric (lambda (decision_id planning_session)
	(begin
		(define planning_session (planner_effective_session planning_session))
		(if (nil? planning_session)
			nil
			(begin
				(define compile_observations (planning_session "__memcp_queryplan_observation_scope"))
				(if (nil? compile_observations)
					nil
					(compile_observations (planner_queryplan_observation_metric_key decision_id))))))))

(define empty_list? (lambda (xs)
	(or (nil? xs) (equal? xs '()))))

(define qp_any (lambda (x) x))

/* ------------------------------------------------------------------------- */
/* Combined logical operators                                                 */

(define make_query_block (lambda (schema sources fields where group having order limit offset hidden stages facts)
	(list (quote query-block)
		schema
		(coalesceNil sources '())
		(coalesceNil fields '())
		(coalesceNil where true)
		group
		having
		order
		limit
		offset
		(coalesceNil hidden '())
		(coalesceNil stages '())
		(coalesceNil facts '()))))

(define make_group_stage (lambda (id input domain keys aggregates having output order limit offset facts)
	(list (quote group-stage)
		id input
		(coalesceNil domain '())
		(coalesceNil keys '())
		(coalesceNil aggregates '())
		having
		(coalesceNil output '())
		(coalesceNil order '())
		limit
		offset
		(coalesceNil facts '()))))

(define make_union_block (lambda (mode branches order limit offset facts)
	(list (quote union-block)
		mode
		(coalesceNil branches '())
		order limit offset
		(coalesceNil facts '()))))

/* UNION is left associative. Flatten only an adjacent union with the same
mode and no intervening result window; every branch keeps its own window. */
(define append_union_branch (lambda (mode left right order limit offset) (begin
	(define branches (match left
		((symbol union-block) previous branches order limit offset facts)
		(if (and (equal? previous mode) (nil? order) (nil? limit) (nil? offset)
			(empty_list? facts)) (append branches right)
			(list left right))
		_ (list left right)))
	(make_union_block mode branches order limit offset '()))))

/* A bare right SELECT carries the set's suffix. With parentheses the
suffix is parsed separately and the operand's own window stays inside.
The T-SQL grammar binds its TOP and final window separately. */
(define compose_select_union (lambda (left terms)
	(reduce terms (lambda (query term) (match term
		'(mode right suffix)
		(if (nil? suffix)
			(match right
				((symbol query-block) db sources fields condition group having order limit offset hidden stages facts)
				(append_union_branch mode query
					(make_query_block db sources fields condition group having nil nil nil hidden stages facts)
					order limit offset))
			(append_union_branch mode query right (car suffix) (cadr suffix) (nth suffix 2))))) left)))


(define make_stage_output_relation (lambda (stage_id)
	(list (quote stage-output) stage_id)))

/* Operator tags are symbols. Generic value equality also compares Boolean
truth, so a data tuple headed by TRUE must never become a logical operator. */
(define logical_op (lambda (node)
	(if (and (list? node) (not (empty_list? node)) (symbol? (car node))) (car node) nil)))
(define query_block? (lambda (node) (equal? (logical_op node) (quote query-block))))
(define group_stage? (lambda (node) (equal? (logical_op node) (quote group-stage))))
(define union_block? (lambda (node) (equal? (logical_op node) (quote union-block))))
(define orc_stage? (lambda (node) (equal? (logical_op node) (quote orc-stage))))
(define window_stage? (lambda (node) (equal? (logical_op node) (quote window-stage))))
(define stage_output_relation? (lambda (relation) (equal? (logical_op relation) (quote stage-output))))
(define table_function_relation? (lambda (relation) (equal? (logical_op relation) (quote table-function))))
(define table_function_columns (lambda (relation)
	(match relation
		((symbol table-function) _kind _args columns) columns
		_ '())))
/* A literal-rows relation is a FROM source built entirely from compile-time
constants (a "SELECT <literal>, <literal> UNION SELECT <literal>, <literal>
..." derived table, the common shape for a dashboard/KPI period table). Unlike
a general union-block, it never needs decorrelating against concrete per-
branch values -- there is nothing to decorrelate, the values already ARE
concrete -- so it can be treated exactly like a base table: compiled once and
scanned via the ordinary list-scan path (scan/scan_order already accept a
plain list in place of a table), instead of the general union machinery
recompiling the whole containing query once per branch. rows is already the
flat-assoc row format scan's list branch expects: ("col1" val1 "col2" val2 ...)
per row, so source_table_expr can hand it to scan/scan_order unchanged. */
(define literal_rows_relation? (lambda (relation) (equal? (logical_op relation) (quote literal-rows))))
(define literal_rows_columns (lambda (relation)
	(match relation
		((symbol literal-rows) columns _rows) columns
		_ '())))
(define literal_rows_data (lambda (relation)
	(match relation
		((symbol literal-rows) _columns rows) rows
		_ '())))

/* Parameter rows are a logical VALUES domain. Cells are row-independent
literal parameters, resolved by physical lowering in the current request.
Unlike literal rows, they must never be substituted as compile-time values. */
(define parameter_rows_relation? (lambda (relation) (equal? (logical_op relation) (quote parameter-rows))))
(define row_domain_relation? (lambda (relation)
	(or (literal_rows_relation? relation) (parameter_rows_relation? relation))))
(define row_domain_columns (lambda (relation) (nth relation 1)))
(define row_domain_data (lambda (relation) (nth relation 2)))

/* An invocation-local relation has a declared SQL schema, but no physical
identity until its owning scoped program runs. The symbol names a lexical
native table handle, never an SQL name or a semantic cache coordinate. */
(define local_relation_reference? (lambda (relation)
	(expression_equal? (logical_op relation) 'local-relation)))
(define make_local_relation_reference (lambda (name columns)
	(list 'local-relation name columns)))
(define local_relation_symbol (lambda (relation) (nth relation 1)))
(define local_relation_columns (lambda (relation) (nth relation 2)))

/* A one-row literal CROSS JOIN is a compile-time binding, not a relational
cardinality choice. Substitute its qualified columns before decorrelation so
dead CASE/OR branches do not manufacture scalar stages that can never run.
Keep multi-row literal relations intact: their values are genuine per-row
domains (for example dashboard time windows). */
(define single_literal_cross_source? (lambda (src)
	(and (literal_rows_relation? (source_relation src))
		(and (equal? (count (literal_rows_data (source_relation src))) 1)
			(and (not (source_outer? src))
				(or (nil? (source_join_expr src)) (equal? (source_join_expr src) true)))))))

/* Grouping and invocation-volatile producers need a relational input even when
constant CROSS bindings have been substituted. Dropping a volatile producer's
last unit would inline its expression into every consumer row, changing its
evaluation multiplicity. Preserve one existing unit if possible; an implicit
FROM uses the canonical one-row literal relation after SQL name binding. */
(define group_input_unit_sources (lambda (block sources original_sources ctx)
	(if (or (not (empty_list? sources))
		(not (or (not (empty_list? (qb_group block))) (not (nil? (qb_having block)))
			(query_block_has_local_aggregates? block)
			(query_requires_fresh_invocation? block nil false))))
		sources
		(not (empty_list? original_sources)) (list (car original_sources))
		(begin
			(define names (binding_collect_string_catalog (list block (uctx_get ctx 'outer-sources '())) '()))
			(define folded (merge (extract_assoc names (lambda (name _present) (list (toLower name) true)))))
			(define alias (binding_fresh_alias folded "__aggregate_unit"))
			(list (list alias (qb_schema block)
				(list 'literal-rows '("unit") (list '("unit" 1))) false nil nil))))))

(define single_literal_source_binding (lambda (src)
	(list (source_alias src) (car (literal_rows_data (source_relation src))))))

(define literal_binding_value (lambda (bindings alias column fallback)
	(reduce bindings (lambda (found binding)
		(if (not (equal? found fallback)) found
			(if (and (equal?? alias (car binding)) (has_assoc? (cadr binding) column))
				(get_assoc (cadr binding) column)
				fallback))) fallback)))

/* Bare symbols may be lambda parameters in generated aggregate reducers. */
(define logical_literal_value? (lambda (expr)
	(and (not (symbol? expr))
		(not (and (list? expr) (not (empty_list? expr)))))))

/* Lists are syntax/data containers, not scalar operator or boolean names.
Use structural scalar equality: SQL UNKNOWN must not compare as FALSE through
Scheme truth coercion. Do not render whole nested logical inputs. */
(define logical_scalar_equal? (lambda (value literal)
	(and (not (list? value)) (expression_equal? value literal))))

(define logical_sql_null_literal? (lambda (expr)
	(and (list? expr)
		(and (equal? (count expr) 1)
			(if (list? (car expr))
				/* A literal lambda AST is also a supported zero-argument thunk.
				Do not serialize unrelated relation/source/quoted data here. */
				(match (car expr)
					((symbol lambda) '() body)
					(or (expression_equal? body nil) (expression_equal? body (quote nil)))
					_ false)
				(or (equal? (car expr) (sql_builtins "SQL_NULL"))
					(equal? (serialize (car expr)) "(lambda () nil)")))))))

(define logical_expr_contains_null_literal? (lambda (expr)
	(or (logical_sql_null_literal? expr)
		(match expr
			(cons head tail) (or (logical_expr_contains_null_literal? head)
				(reduce tail (lambda (found item)
					(or found (logical_expr_contains_null_literal? item))) false))
			_ false))))

/* These connective kernels consume operands already folded bottom-up by
fold_single_literal_expr. Re-entering that traversal on a folded child visits
nested AND/OR operands twice per level and makes long predicates exponential.
Folded UNKNOWN must regain its SQL node inside syntax: raw nil is absence. */
(define fold_literal_and (lambda (folded_items)
	(match folded_items
		(cons folded_item rest) (begin
			(define folded_rest (fold_literal_and rest))
			(if (or (logical_scalar_equal? folded_item false) (logical_scalar_equal? folded_rest false)) false
				(if (logical_scalar_equal? folded_item true) folded_rest
					(if (logical_scalar_equal? folded_rest true) folded_item
						(list (quote and)
							(if (nil? folded_item) (sql_null_literal) folded_item)
							(if (nil? folded_rest) (sql_null_literal) folded_rest))))))
		_ true)))

(define fold_literal_or (lambda (folded_items)
	(match folded_items
		(cons folded_item rest) (begin
			(define folded_rest (fold_literal_or rest))
			(if (or (logical_scalar_equal? folded_item true) (logical_scalar_equal? folded_rest true)) true
				(if (logical_scalar_equal? folded_item false) folded_rest
					(if (logical_scalar_equal? folded_rest false) folded_item
						(list (quote or)
							(if (nil? folded_item) (sql_null_literal) folded_item)
							(if (nil? folded_rest) (sql_null_literal) folded_rest))))))
		_ false)))

/* A pure conditional with literal arms has a finite scalar result domain.
If both arms compare alike, its predicate cannot change this equality. */
(define fold_literal_conditional_equality (lambda (value literal original)
	(match value
		((symbol if) condition then_value else_value)
		(if (and (logical_literal_value? literal) (logical_literal_value? then_value)
			(logical_literal_value? else_value) (contribution_pure_expr? condition)
			(expression_equal? (equal?? then_value literal) (equal?? else_value literal)))
			(equal?? then_value literal) original)
		_ original)))

/* Frontends may select closed, typed scalar comparators rather than the
generic equality spelling. Ask the SCM purity owner about a complete raw call;
an unsuccessful proof retains the original logical expression, never a partly
optimized runtime program. No procedure body is walked by this logical pass. */
(define fold_literal_call_value (lambda (head arguments)
	(if (reduce arguments (lambda (literal argument)
		(and literal (logical_literal_value? argument))) true)
		(try (lambda () (begin
			(define value (tryfold (cons head arguments)))
			/* Folding returns data. Lists and symbols must remain literals when
			the value re-enters logical expression syntax. */
			(list true (if (or (list? value) (symbol? value))
				(planner_quoted_value value) value))))
			(lambda (_not_constant) nil)) nil)))

(define fold_literal_call (lambda (head arguments original) (begin
	(define constant (fold_literal_call_value head arguments))
	(if constant (cadr constant)
		(begin
			/* Reuse the finite-domain proof above for the selected comparator.
			All remaining operands must be literal; the condition must be pure.
			Both calls must independently fold to the same complete value. */
			(define conditional (find (produceN (count arguments)) (lambda (index)
				(match (nth arguments index)
					((symbol if) condition left right)
					(and (logical_literal_value? left) (logical_literal_value? right)
						(contribution_pure_expr? condition))
					_ false)) nil))
			(if (nil? conditional) original
				(match (nth arguments conditional) '(_if _condition left right) (begin
					(define with_arm (lambda (value) (mapIndex arguments (lambda (index argument)
						(if (equal? index conditional) value argument)))))
					(define left_value (fold_literal_call_value head (with_arm left)))
					(define right_value (fold_literal_call_value head (with_arm right)))
					(if (and (not (nil? left_value)) (not (nil? right_value))
						(expression_equal? (cadr left_value) (cadr right_value)))
						(cadr left_value) original)))))))))

(define fold_single_literal_expr (lambda (bindings expr)
	/* SQL NULL is represented by a zero-argument thunk so ordinary Scheme
	code cannot confuse it with an absent optional argument. Once the thunk
	is the projected value of a flattened constant row, it is safe to recover
	the literal before simplifying its consumers. */
	(if (logical_sql_null_literal? expr)
		nil
		(match expr
			((symbol quote) _literal) expr
			((symbol get_column) alias _alias_ic column _column_ic)
			(literal_binding_value bindings alias column expr)
			((quote get_column) alias alias_ic column column_ic)
			(fold_single_literal_expr bindings
				(list (symbol "get_column") alias alias_ic column column_ic))
			((symbol if) condition then_expr else_expr) (begin
				(define folded_condition (fold_single_literal_expr bindings condition))
				(if (logical_literal_value? folded_condition)
					(fold_single_literal_expr bindings
						(if folded_condition then_expr else_expr))
					(list (quote if) folded_condition
						(fold_single_literal_expr bindings then_expr)
						(fold_single_literal_expr bindings else_expr))))
			((quote if) condition then_expr else_expr)
			(fold_single_literal_expr bindings (list (symbol "if") condition then_expr else_expr))
			((symbol nil?) value) (begin
				(define folded (fold_single_literal_expr bindings value))
				(if (logical_literal_value? folded) (nil? folded)
					(list (quote nil?) folded)))
			((quote nil?) value)
			(fold_single_literal_expr bindings (list (symbol "nil?") value))
			((symbol equal??) left right) (begin
				(define folded_left (fold_single_literal_expr bindings left))
				(define folded_right (fold_single_literal_expr bindings right))
				(if (and (logical_literal_value? folded_left) (logical_literal_value? folded_right))
					(equal?? folded_left folded_right)
					(begin
						/* A typed or row-dependent operand still needs binding.
						Keep the other operand's SQL NULL explicit until then. */
						(define original (list (quote equal??)
							(if (nil? folded_left) (sql_null_literal) folded_left)
							(if (nil? folded_right) (sql_null_literal) folded_right)))
						(fold_literal_conditional_equality folded_left folded_right
							(fold_literal_conditional_equality folded_right folded_left original)))))
			((quote equal??) left right)
			(fold_single_literal_expr bindings (list (symbol "equal??") left right))
			((symbol hex2bin) value) (if (string? value) (hex2bin value) expr)
			((quote hex2bin) value) (if (string? value) (hex2bin value) expr)
			(cons head tail) (begin
				(define folded_tail (map tail (lambda (item)
					(fold_single_literal_expr bindings item))))
				(if (or (logical_scalar_equal? head (quote and)) (logical_scalar_equal? head (symbol "and")))
					(fold_literal_and folded_tail)
					(if (or (logical_scalar_equal? head (quote or)) (logical_scalar_equal? head (symbol "or")))
						(fold_literal_or folded_tail)
						(fold_literal_call head folded_tail (cons head folded_tail)))))
			_ expr))))

/* At syntax boundaries UNKNOWN is an explicit expression, never the nil
sentinel used for an absent projection, clause, group key or order expression. */
(define fold_single_literal_ast (lambda (bindings expr) (begin
	(define folded (fold_single_literal_expr bindings expr))
	(if (and (not (nil? expr)) (nil? folded)) (sql_null_literal) folded))))

(define fold_single_literal_fields (lambda (bindings fields)
	(map_assoc fields (lambda (_title expr)
		/* Keep NULL projected as its explicit parser node. A raw nil in an
		assoc projection means "missing" to field_expr_by_title and therefore
		cannot be propagated into correlated consumers. */
		(if (logical_sql_null_literal? expr) expr
			(fold_single_literal_ast bindings expr))))))

(define fold_single_literal_order (lambda (bindings order_items)
	(map order_items (lambda (item)
		(match item
			'(expr dir) (list (fold_single_literal_ast bindings expr) dir)
			_ item)))))

(define fold_single_literal_source_join (lambda (bindings src) (list (source_alias src) (source_schema src) (source_relation src) (source_outer? src) (fold_single_literal_ast bindings (source_join_expr src)) (source_declarations src))))

/* A derived projection can mix a literal guard with bound session values.
Fold after rewriting its references even when the other projected fields are
dynamic. Leave unrelated query blocks alone so their plan keys stay stable.
A present expression folded to UNKNOWN remains present; optional nil inputs
retain their original absence convention. */
(define apply_single_literal_expr (lambda (bindings literal_rewrite expr)
	(if (and (empty_list? bindings) (not literal_rewrite)) expr
		(fold_single_literal_ast bindings expr))))

(define apply_single_literal_fields (lambda (bindings literal_rewrite fields)
	(if (and (empty_list? bindings) (not literal_rewrite)) fields
		(fold_single_literal_fields bindings fields))))

(define apply_single_literal_order (lambda (bindings literal_rewrite order_items)
	(if (and (empty_list? bindings) (not literal_rewrite)) order_items
		(fold_single_literal_order bindings order_items))))

(define apply_single_literal_source_join (lambda (bindings src)
	(if (empty_list? bindings) src (fold_single_literal_source_join bindings src))))

(define projection_has_literal_field? (lambda (projection)
	(reduce (map_assoc projection (lambda (_title expr)
		(logical_literal_value? (fold_single_literal_expr '() expr))))
		(lambda (has_literal item) (or has_literal item)) false)))

(define literal_derived_rewrite? (lambda (rewrite)
	(match rewrite
		'(_alias projection) (projection_has_literal_field? projection)
		_ false)))
(define stage_output_relation_id (lambda (relation)
	(match relation
		'(_ stage_id) stage_id
		_ nil)))

(define logical_stage_key (lambda (stage)
	(if (group_stage? stage)
		(concat "group:" (gs_id stage))
		(if (orc_stage? stage)
			(concat "orc:" (nth stage 1))
			(if (window_stage? stage)
				(concat "window:" (nth stage 1))
				nil)))))

(define logical_append_unique (lambda (items item)
	(if (contains? (coalesceNil items '()) item)
		(coalesceNil items '())
		(merge (coalesceNil items '()) (list item)))))

(define logical_merge_unique (lambda (parts)
	(reduce (merge (coalesceNil parts '())) (lambda (items item)
		(logical_append_unique items item)) '())))

(define logical_contains_all? (lambda (items required)
	(reduce (coalesceNil required '()) (lambda (contains_all item)
		(and contains_all (contains? (coalesceNil items '()) item))) true)))

/* Same-ID aggregate extensions preserve one invocation and its output ABI.
Freshness prevents sharing distinct occurrences, not collecting the declared
columns of this already identified carrier. */
(define same_group_carrier_backbone? (lambda (left right)
	(and (equal? (gs_input left) (gs_input right))
		(equal? (gs_domain left) (gs_domain right))
		(equal? (gs_keys left) (gs_keys right))
		(equal? (gs_having left) (gs_having right))
		(equal? (gs_order left) (gs_order right))
		(equal? (gs_limit left) (gs_limit right))
		(equal? (gs_offset left) (gs_offset right)))))

(define group_stage_merges_aggregate_extensions? (lambda (stage)
	(equal? (qassoc_get (gs_facts stage) (quote merge-aggregate-extensions) false) true)))

/* A shared group-stage ID denotes one logical carrier which may be discovered
through several consumers. Later consumers can extend that carrier with more
aggregate columns. Preserve the first stage's domain and output contract and add
only aggregates from a compatible superset variant which explicitly declares
this extension contract. Same-ID scalar carriers remain independent. Dropping
true extensions leaves physical readers pointing at columns which no retained
prepare stage creates. */
(define merge_same_id_stage_variants (lambda (retained candidate)
	(if (and (group_stage? retained) (group_stage? candidate)
		(group_stage_merges_aggregate_extensions? retained)
		(group_stage_merges_aggregate_extensions? candidate)
		(same_group_carrier_backbone? retained candidate)
		(logical_contains_all? (gs_aggregates candidate) (gs_aggregates retained)))
		(make_group_stage
			(gs_id retained)
			(gs_input retained)
			(gs_domain retained)
			(gs_keys retained)
			(logical_merge_unique (list (gs_aggregates retained) (gs_aggregates candidate)))
			(gs_having retained)
			(gs_output retained)
			(gs_order retained)
			(gs_limit retained)
			(gs_offset retained)
			(gs_facts retained))
		retained)))

/* set_assoc preserves the position of the first occurrence and calls
the merger with the current value and each later variant. Unkeyed entries
must retain their own positions even when they are identical. */
(define unique_stages_by_id (lambda (stages)
	(if (nil? stages) (list)
		(< (count stages) 2) stages
		(extract_assoc (reduce stages (lambda (variants stage) (begin
			(define key (logical_stage_key stage))
			(if (nil? key)
				(set_assoc variants (concat "unkeyed:" (count variants)) stage)
				(set_assoc variants key stage merge_same_id_stage_variants)))) '())
			(lambda (_key stage) stage)))))

(define qb_schema (lambda (node) (nth node 1)))
(define qb_sources (lambda (node) (nth node 2)))
(define qb_fields (lambda (node) (nth node 3)))
(define qb_where (lambda (node) (nth node 4)))
(define qb_group (lambda (node) (nth node 5)))
(define qb_having (lambda (node) (nth node 6)))
(define qb_order (lambda (node) (nth node 7)))
(define qb_limit (lambda (node) (nth node 8)))
(define qb_offset (lambda (node) (nth node 9)))
(define qb_hidden (lambda (node) (nth node 10)))
(define qb_stages (lambda (node) (nth node 11)))
(define qb_facts (lambda (node) (nth node 12)))

(define union_mode (lambda (node) (nth node 1)))
(define union_branches (lambda (node) (nth node 2)))
(define union_order (lambda (node) (nth node 3)))
(define union_limit (lambda (node) (nth node 4)))
(define union_offset (lambda (node) (nth node 5)))
(define union_facts (lambda (node) (nth node 6)))

(define gs_id (lambda (node) (nth node 1)))
(define gs_input (lambda (node) (nth node 2)))
(define gs_domain (lambda (node) (nth node 3)))
(define gs_keys (lambda (node) (nth node 4)))
(define gs_aggregates (lambda (node) (nth node 5)))
(define gs_having (lambda (node) (nth node 6)))
(define gs_output (lambda (node) (nth node 7)))
(define gs_order (lambda (node) (nth node 8)))
(define gs_limit (lambda (node) (nth node 9)))
(define gs_offset (lambda (node) (nth node 10)))
(define gs_facts (lambda (node) (nth node 11)))

(define make_orc_stage (lambda (id source column sortcols sortdirs partitioncount mapcols mapfn reducefn reduceinit)
	(list (quote orc-stage)
		id source column
		(coalesceNil sortcols '())
		(coalesceNil sortdirs '())
		(coalesceNil partitioncount 0)
		(coalesceNil mapcols '())
		mapfn
		reducefn
		reduceinit)))

(define os_source (lambda (node) (nth node 2)))
(define os_column (lambda (node) (nth node 3)))
(define os_sortcols (lambda (node) (nth node 4)))
(define os_sortdirs (lambda (node) (nth node 5)))
(define os_partitioncount (lambda (node) (nth node 6)))
(define os_mapcols (lambda (node) (nth node 7)))
(define os_mapfn (lambda (node) (nth node 8)))
(define os_reducefn (lambda (node) (nth node 9)))
(define os_reduceinit (lambda (node) (nth node 10)))
(define os_facts (lambda (node) (if (window_stage? node) (nth node 11) '())))

/* Window reducers receive (acc mapped partition_equivalent order_equivalent).
The physical owner supplies both relations from the bound column declarations. */
(define make_window_stage (lambda (id source column sortcols sortdirs partitioncount mapcols mapfn reducefn reduceinit facts)
	(list (quote window-stage)
		id source column
		(coalesceNil sortcols '())
		(coalesceNil sortdirs '())
		(coalesceNil partitioncount 0)
		(coalesceNil mapcols '())
		mapfn
		reducefn
		reduceinit
		(coalesceNil facts '()))))

(define source_alias (lambda (src)
	(match src '(alias _schema _relation _outer _join _declarations) alias _ nil)))
(define source_schema (lambda (src)
	(match src '(_alias schema _relation _outer _join _declarations) schema _ nil)))
(define source_relation (lambda (src)
	(match src '(_alias _schema relation _outer _join _declarations) relation _ nil)))
(define source_outer? (lambda (src)
	(match src '(_alias _schema _relation outer _join _declarations) outer _ nil)))
(define source_join_expr (lambda (src)
	(match src '(_alias _schema _relation _outer join _declarations) join _ nil)))

/* A source carries pure declaration facts and its immutable native generation
address. Transactions, handles, row estimates and physical helpers stay outside. */
(define source_declarations (lambda (src)
	(match src '(_alias _schema _relation _outer _join declarations) declarations _ nil)))
/* These builtin relations read the current metadata publication, not rows
of a native table with DML maintenance hooks. Their snapshot belongs to one
query invocation even when their column declarations remain unchanged. */
(define information_schema_source? (lambda (schema relation)
	(and (string? schema) (string? relation) (equal?? schema "information_schema"))))
/* Invocation-owned sources publish a semantic lifetime, not their native
identity or controller capability. Builtin catalog lifetime remains known when
late frontend expansion has not attached a native column declaration packet. */
(define source_invocation_lifetime? (lambda (src)
	(or (information_schema_source? (source_schema src) (source_relation src))
		(table_function_relation? (source_relation src))
		/* A logical producer's input lifetime is not a native header fact.
		Keep both contracts: guards still attest the actual native lifetime. */
		(equal? (get_assoc (coalesceNil (source_declarations src) '()) "input_lifetime" nil) "invocation")
		(equal? (get_assoc (coalesceNil (source_declarations src) '()) "lifetime" nil) "invocation"))))

/* Frontends may preserve a declared SQL object name through view expansion.
These binding-only facts are pure names, never native declaration authority. */

(define qualified_relation_ref? (lambda (value) (match value
	((symbol qualified-relation) database namespace relation)
	(and (or (nil? database) (string? database)) (string? namespace) (string? relation))
	_ false)))
(define source_binding_name (lambda (src)
	(get_assoc (coalesceNil (source_declarations src) '()) "binding_name" nil)))
(define source_native_declarations (lambda (declarations)
	(if (has_assoc? (coalesceNil declarations '()) "columns")
		/* Accepted association input is a plain list or FastDict. Snapshot the
		latter before it enters immutable AST catalogs; retain all other facts. */
		(if (or (has_assoc? declarations "binding_name") (not (list? declarations)))
			(filter_assoc declarations (lambda (key _value) (not (equal? key "binding_name")))) declarations)
		nil)))
(define source_binding_name_matches? (lambda (src selector ignorecase) (begin
	(define declared (source_binding_name src))
	(if (nil? declared) false (not (nth declared 3)) false
		(begin
			(define same (if ignorecase equal?? equal?))
			(and (if (nil? (nth selector 1)) true (same (nth declared 0) (nth selector 1)))
				(same (nth declared 1) (nth selector 2)) (same (nth declared 2) (nth selector 3))))))))

/* Native ANY declarations may contain opaque values. SQL metadata has a
pure data contract: copy scalar/list values recursively and reject capabilities
before a native declaration enters logical binding or a query-plan key. */
(define sql_declaration_data (lambda (value)
	(if (list? value) (map value sql_declaration_data)
		(or (nil? value) (number? value) (string? value)
			(identical? value true) (identical? value false)) value
		(error "opaque native value cannot be bound as a SQL declaration"))))
(define sql_semantic_column_fields '("Field" "StorageField" "Type" "RawType" "Dimensions" "Null" "Key" "Collation"
	"Extra" "Computed" "Default" "DefaultExpression" "DefaultDeferred" "DefaultName" "EnumValues" "Properties" "Comment"))
(define sql_column_declaration (lambda (column)
	(merge (map sql_semantic_column_fields
		(lambda (key) (list key (sql_declaration_data (column key))))))))
/* Native definition leases protect all declarations consumed by one database.
The reusable guard retains only its immutable revision, never copied columns,
constraints, routine bodies or a transaction from the compile request. */
(define sql_schema_definition_matches? (lambda (tx database expected) (begin
	(schema_read tx database)
	(expression_equal? (schema_version database) expected))))
(define sql_guard_schema_definition (lambda (database tx planning) (begin
	(schema_read tx database)
	(if (nil? planning) true
		(planner_record_guard_condition (list 'sql_schema_definition_matches? 'tx database (schema_version database)) planning "semantic")))))

(define sql_source_column_fields '("Field" "StorageField" "Type" "RawType" "Dimensions" "Null" "Key"
	"Collation" "Extra" "Computed" "EnumValues"))

(define sql_source_column_declaration (lambda (column)
	(begin
		(define fields (merge (map sql_source_column_fields (lambda (key) (list key (column key))))))
		(define properties (column "Properties"))
		(if (empty_list? (coalesceNil properties '())) fields
			(append fields "Properties" (sql_declaration_data properties))))))

(define sql_relation_local_declarations (lambda (database name tx)
	(if (equal?? database "information_schema")
		(list "columns" (map (information_schema_column_catalog database name) sql_source_column_declaration)
			"constraints" '("Unique" () "ForeignKeys" ()) "storage_address" nil "generation" nil)
		(begin
			(schema_read tx database)
			(define handle (table database false name false tx))
			(if (nil? handle) nil
				(begin
					(define declarations (show handle "declarations" tx))
					(list "columns" (map (declarations "columns") sql_source_column_declaration)
						"constraints" (declarations "constraints")
						/* Committing the schema clears visibility, but a caller-owned
						relation still requires its invocation for every row read. */
						"lifetime" (declarations "lifetime")
						"generation" (show handle "identity" tx)
						"storage_address" (table_address handle tx))))))))
/* Referenced uniqueness is a consumed declaration too. Acquire direct FK
targets at the catalog boundary, without recursively following the FK graph.
Their pure local facts let costing prove keys without late catalog lookups. */
(define sql_relation_declarations (lambda (database name tx)
	(begin
		(define declarations (sql_relation_local_declarations database name tx))
		(if (nil? declarations) nil
			(begin
				(define constraints (declarations "constraints"))
				(define targets (merge_unique (list (map (filter (coalesceNil (constraints "ForeignKeys") '())
					(lambda (foreign) (equal? (foreign "Role") "referencing")))
					(lambda (foreign) (foreign "OtherTable"))))))
				(merge (list declarations (list "references" (merge (map targets (lambda (target)
					(list target (sql_relation_local_declarations database target tx)))))))))))))
/* Dynamic cursor OPEN/FETCH compatibility is narrower than plan reuse:
compare its exact retained column/constraint interface and immutable address.
Ordinary reusable query plans use the database definition revision instead. */
(define sql_relation_local_declarations_match? (lambda (database name tx expected fields) (begin
	/* OPEN and FETCH compare the same consumed declaration profile. Native
	SHOW contains additional default/metadata fields which a read cursor did
	not bind; comparing that full header would reject an unchanged source. */
	(define actual (sql_relation_local_declarations database name tx))
	(if (nil? actual) false
		(and (expression_equal? (expected "storage_address") (actual "storage_address"))
			(reduce fields (lambda (same field)
				(and same (expression_equal? (expected field) (actual field)))) true))))))


(define source_columns (lambda (src) (begin
	(define columns (if (nil? (source_declarations src)) nil ((source_declarations src) "columns")))
	(if (nil? columns)
		(if (local_relation_reference? (source_relation src))
			(local_relation_columns (source_relation src))
			(table_function_relation? (source_relation src))
			(map (table_function_columns (source_relation src)) (lambda (name)
				(list "Field" name "RawType" "any" "Null" true))) '()) columns))))
(define source_constraints (lambda (src)
	(if (nil? (source_declarations src)) '("Unique" () "ForeignKeys" ())
		((source_declarations src) "constraints"))))
(define source_referenced_declarations (lambda (src target)
	(if (nil? (source_declarations src)) nil
		(get_assoc ((source_declarations src) "references") target nil))))
/* The visible relation remains the SQL/ACL binding. Physical constructors use
its already selected generation; the inert address is quoted into emitted code. */
(define source_storage_relation (lambda (src)
	(coalesceNil (get_assoc (coalesceNil (source_declarations src) '()) "storage_address" nil)
		(source_relation src))))
(define source_native_table_expr (lambda (src tx)
	(list 'table (source_schema src) false
		(if (list? (source_storage_relation src))
			(list 'quote (source_storage_relation src)) (source_storage_relation src)) false tx)))

(define source_column_declaration (lambda (src name ignorecase)
	(begin
		(define exact (find (source_columns src) (lambda (column) (equal? (column "Field") name)) nil))
		(if (nil? exact)
			(if ignorecase (find (source_columns src) (lambda (column) (equal?? (column "Field") name)) nil) nil)
			exact))))

/* SQL binds only visible names. The immutable storage coordinate is consumed
after that binding, never as an alternative SQL spelling. Legacy declarations
and logical producer exports use the same name for both coordinates. */
(define sql_column_storage_name (lambda (column)
	(coalesceNil (column "StorageField") (column "Field"))))
(define sql_bound_column (lambda (declarations name ignorecase) (begin
	/* The same exact-first rule as ordinary source-column resolution applies
	to writes; folding must never redirect an exact SQL spelling. */
	(define exact (find declarations (lambda (column) (equal? (column "Field") name)) nil))
	(define declaration (if exact exact
		(if ignorecase (find declarations (lambda (column) (equal?? (column "Field") name)) nil) nil)))
	(if declaration declaration (sql_binding_error "missing-column" (concat "Column does not exist: " name))))))
(define sql_storage_column_names (lambda (declarations names ignorecase)
	(map names (lambda (name)
		(sql_column_storage_name (sql_bound_column declarations name ignorecase))))))
/* Writes also need to discover omitted columns with caller-evaluated
defaults. Read their declarations before projecting to the SELECT profile.
The frontend binds the actual default only for a consumed column. */
(define sql_write_column_fields (merge (list sql_source_column_fields '("DefaultExpression" "DefaultDeferred"))))
(define sql_write_column_declarations (lambda (database name planning_session tx)
	(if (local_relation_reference? name) (local_relation_columns name) (begin
		(sql_guard_schema_definition database tx planning_session)
		(map (get_schema database name tx) (lambda (column)
			(merge (map sql_write_column_fields (lambda (key) (list key (column key)))))))))))
(define sql_bind_storage_column (lambda (database name column ignorecase planning_session tx)
	(sql_column_storage_name (sql_bound_column
		(sql_write_column_declarations database name planning_session tx) column ignorecase))))
(define sql_drop_column_expr (lambda (database name column ignorecase ifexists)
	(list 'altertable (list 'table database false name false 'tx)
		(if ifexists "drop_if_exists" "drop") column 'tx nil ignorecase)))
/* INSERT collision callbacks use native old/NEW column arguments. Translate
their already typed references once while constructing the callback, retaining
the alias and every scalar operation. Quoted data remains opaque. */
(define sql_storage_column_references (lambda (declarations expression) (match expression
	((symbol quote) _literal) expression
	((symbol get_column) alias alias_ic name column_ic)
	(list 'get_column alias alias_ic
		(sql_column_storage_name (sql_bound_column declarations name column_ic)) false)
	(cons head arguments) (cons head (map arguments (lambda (argument)
		(sql_storage_column_references declarations argument))))
	_ expression)))
(define sql_storage_assignments (lambda (declarations assignments ignorecase)
	(merge (extract_assoc (coalesceNil assignments '()) (lambda (name expression)
		(list (sql_column_storage_name (sql_bound_column declarations name ignorecase))
			(sql_storage_column_references declarations expression)))))))
(define sql_canonical_assignments (lambda (declarations assignments ignorecase)
	(merge (extract_assoc assignments (lambda (name expression)
		(list ((sql_bound_column declarations name ignorecase) "Field") expression))))))

(define source_with_declarations (lambda (src declarations)
	(list (source_alias src) (source_schema src) (source_relation src)
		(source_outer? src) (source_join_expr src) declarations)))

(define source_with_binding_name (lambda (src database namespace relation visible)
	(source_with_declarations src (set_assoc (coalesceNil (source_declarations src) '())
		"binding_name" (list database namespace relation visible)))))
(define source_without_binding_name (lambda (src)
	(if (nil? (source_binding_name src)) src
		(source_with_declarations src (source_native_declarations (source_declarations src))))))

/* This boundary owns native catalog acquisition. All nested logical sources
are resolved before SQL wildcard, name, type and key binding. The transaction
is an explicit compile input and is discarded after facts have been copied. */
(define sql_relation_identity_matches? (lambda (database name tx expected_generation expected_address)
	(if (equal?? database "information_schema") (and (nil? expected_generation) (nil? expected_address))
		(begin
			(schema_read tx database)
			(define handle (table database false name false tx))
			(if (nil? handle) (and (nil? expected_generation) (nil? expected_address))
				(if (nil? expected_generation)
					/* A legacy or intrinsic relation reports real identity absence.
					Its compiler records the namespace's existing definition revision;
					this read still attests the actual native input under Original. */
					(and (nil? expected_address)
						(nil? (show handle "identity" tx)) (nil? (table_address handle tx)))
					(and (expression_equal? (show handle "identity" tx) expected_generation)
						(expression_equal? (table_address handle tx) expected_address))))))))

(define sql_source_constraints_match? (lambda (database name tx expected) (begin
	(schema_read tx database)
	(define handle (table database false name false tx))
	(if (nil? handle) false (expression_equal? (show handle "constraints" tx) expected)))))

(define sql_guard_source_declarations (lambda (database name declarations planning_session)
	(if (nil? planning_session) true
		(begin
			/* Do not invent a durable identity for old catalog formats or native
			intrinsic sources. The published logical definition revision detects
			DROP/replacement while per-column and constraint guards keep their
			existing selected declaration checks. Actual absence stays distinct. */
			(if (and (not (nil? declarations))
				(nil? (declarations "generation")) (nil? (declarations "storage_address"))
				(not (equal?? database "information_schema")))
				(planner_record_guard_condition
					(list 'sql_schema_definition_matches? 'tx database (schema_version database))
					planning_session "semantic") true)
			(planner_record_guard_condition
				(list 'sql_relation_identity_matches? database name 'tx
					(list 'quote (if (nil? declarations) nil (declarations "generation")))
					(list 'quote (if (nil? declarations) nil (declarations "storage_address")))) planning_session "semantic")
			(if (nil? declarations) true
				(begin
					(if (equal?? database "information_schema") true
						(planner_record_guard_condition
							(list 'sql_source_constraints_match? database name 'tx
								(list 'quote (declarations "constraints"))) planning_session "semantic"))
					(extract_assoc (coalesceNil (declarations "references") '()) (lambda (target expected)
						(sql_guard_source_declarations database target expected planning_session)))))
			true))))

(define sql_source_view_metadata (lambda (declarations bindings)
	(begin
		(define fields (extract_assoc
			(coalesceNil declarations (list "columns" '()
				"constraints" (list "Unique" '() "ForeignKeys" '()) "references" '()))
			(lambda (key value) (if (equal? key "view-bindings") '() (list key value)))))
		(merge (list (merge fields) (list "view-bindings" bindings))))))

(define sql_capture_source_declarations (lambda (source tx planning_session required captured_declarations)
	(begin
		(define original_declarations (source_declarations source))
		(define binding_name (source_binding_name source))
		(define view_bindings (if (nil? original_declarations) '()
			(coalesceNil (original_declarations "view-bindings") '())))
		/* Expansion happens before direct DML creates its private collector.
		Retain the pure receipt in the source until this actual collector exists. */
		(if (nil? planning_session) true
			(map view_bindings (lambda (binding)
				(planner_record_guard_condition
					(list 'sql_view_binding_matches? (car binding) (cadr binding) 'tx
						(list 'quote (nth binding 2))) planning_session "semantic"))))
		(if (string? (source_relation source))
			(begin
				/* The optional directory belongs to this one catalog-binding walk.
				Keys are declaration names, never executable AST or mutable facts. */
				(define key (list (source_schema source) (source_relation source)))
				(define known (if (nil? captured_declarations) nil (captured_declarations key)))
				(define declarations (if (not (nil? known)) (car known)
					(sql_relation_declarations (source_schema source) (source_relation source) tx)))
				/* Passive metadata can retain actual absence. Required compilation
				raises the native name error before the empty directory reaches binding;
				cold CREATE TRIGGER retains its existing deferred-validation catch. */
				(if required (if (nil? declarations) (error "table does not exist") true) true)
				(if (not (nil? known)) true (begin
					(sql_guard_source_declarations (source_schema source) (source_relation source) declarations planning_session)
					/* Preserve genuine absence separately from an unfilled slot. */
					(if (nil? captured_declarations) true
						(captured_declarations key (list declarations)))))
				/* An actual acquisition of an absent relation has a known empty
				column directory. Keep that distinct from an unacquired nil slot;
				the native identity guard above still records real absence. */
				(define captured (if (nil? declarations)
					(list "columns" '() "constraints" (list "Unique" '() "ForeignKeys" '()) "references" '())
					declarations))
				(source_with_declarations source
					(begin (define selected (if (empty_list? view_bindings) captured
						(sql_source_view_metadata captured view_bindings)))
						(if (nil? binding_name) selected (set_assoc selected "binding_name" binding_name)))))
			source))))

/* One catalog walk selects declarations under one actual transaction and
collector. Repeated physical names share that captured header and its guards;
lexical aliases, view receipts and output formulas still keep their own sources.
The directory is discarded with compilation, never retained by an SQL plan. */
(define sql_bind_catalog_declarations (lambda (node tx planning_session)
	(begin
		(define captured_declarations (make_structural_catalog 'ast))
		(define bind_node (lambda (node) (match node
			((symbol quote) _datum) node
			((symbol group-stage) id input domain keys aggregates having output ordering limit offset facts)
			(begin
				(define selected (bind_node input))
				(make_group_stage id
					(if (source_is_base_table? selected) (sql_capture_source_declarations selected tx planning_session true captured_declarations) selected)
					(bind_node domain)
					(bind_node keys)
					(bind_node aggregates)
					(bind_node having)
					(bind_node output)
					(bind_node ordering) limit offset facts))
			((symbol window-stage) id input column sortcols sortdirs partitioncount mapcols mapfn reducefn reduceinit facts)
			(begin
				(define selected (bind_node input))
				(make_window_stage id
					(if (source_is_base_table? selected) (sql_capture_source_declarations selected tx planning_session true captured_declarations) selected)
					column sortcols sortdirs partitioncount mapcols mapfn reducefn reduceinit facts))
			((symbol query-block) database sources fields condition grouping having ordering limit offset hidden stages facts)
			(make_query_block database
				(map sources (lambda (source)
					(sql_capture_source_declarations
						(source_with_join_expr (source_with_relation source
							(bind_node (source_relation source)))
							(bind_node (source_join_expr source))) tx planning_session true captured_declarations)))
				(bind_node fields)
				(bind_node condition)
				(bind_node grouping)
				(bind_node having)
				(bind_node ordering)
				limit offset
				(bind_node hidden)
				(bind_node stages) facts)
			(cons head tail) (cons (bind_node head)
				(map tail (lambda (child) (bind_node child))))
			_ node)))
		(bind_node node))))

(define source_lateral? (lambda (src)
	(begin
		(define relation (source_relation src))
		(or (and (query_block? relation) (qassoc_get (qb_facts relation) (quote lateral) false))
			(and (union_block? relation) (qassoc_get (union_facts relation) (quote lateral) false))))))

(define source_prefix_for_alias (lambda (sources alias)
	(match (coalesceNil sources '())
		(cons src rest) (if (equal? (source_alias src) alias) '()
			(cons src (source_prefix_for_alias rest alias)))
		_ '())))

(define source_with_relation (lambda (src relation)
	(match src
		'(alias schema _relation outer join declarations) (list alias schema relation outer join declarations)
		_ src)))

(define source_with_join_expr (lambda (src join_expr)
	(match src
		'(alias schema relation outer _join declarations) (list alias schema relation outer join_expr declarations)
		_ src)))

(define source_with_schema_relation (lambda (src schema relation)
	(match src
		'(alias _schema _relation outer join declarations) (list alias schema relation outer join declarations)
		_ src)))

/* ------------------------------------------------------------------------- */
/* IR envelope                                                                */

(define make_uctx (lambda (parent attrs)
	(list (quote uctx) parent (coalesceNil attrs '()))))

(define uctx_get (lambda (ctx key default)
	(match ctx
		((symbol uctx) parent attrs) (coalesceNil (qassoc_get attrs key nil)
			(if (nil? parent) default (uctx_get parent key default)))
		_ default)))

(define make_ir (lambda (kind root stages context return_mode)
	(list (quote neumann-ir)
		kind
		root
		(coalesceNil stages '())
		context
		(coalesceNil return_mode (quote rows)))))

(define ir_kind (lambda (ir) (nth ir 1)))
(define ir_root (lambda (ir) (nth ir 2)))
(define ir_stages (lambda (ir) (nth ir 3)))
(define ir_context_of (lambda (ir) (nth ir 4)))
(define ir_return (lambda (ir) (nth ir 5)))
(define ir_context_get uctx_get)
(define ir_output_fields (lambda (ir)
	(if (query_block? (ir_root ir)) (qb_fields (ir_root ir)) '())))
(define ir_hidden_fields (lambda (ir)
	(if (query_block? (ir_root ir)) (qb_hidden (ir_root ir)) '())))

(define ir_with_return (lambda (ir return_mode)
	(make_ir (ir_kind ir) (ir_root ir) (ir_stages ir) (ir_context_of ir) return_mode)))

(define make_dependent_subquery_marker (lambda (kind probe subquery outer_sources)
	(list
		(quote dependent-subquery)
		kind
		probe
		subquery
		(coalesceNil outer_sources '()))))

(define dependent_subquery_marker? (lambda (expr)
	(match expr
		((symbol dependent-subquery) _kind _probe _subquery _outer_sources) true
		((quote dependent-subquery) _kind _probe _subquery _outer_sources) true
		_ false)))

(define expr_contains_dependent_subquery_marker? (lambda (expr)
	(if (dependent_subquery_marker? expr)
		true
		(match expr
			(cons _head tail) (reduce tail (lambda (found item)
				(or found (expr_contains_dependent_subquery_marker? item))) false)
			_ false))))

(define dep_subquery_kind (lambda (expr) (nth expr 1)))
(define dep_subquery_probe (lambda (expr) (nth expr 2)))
(define dep_subquery_query (lambda (expr) (nth expr 3)))
(define dep_subquery_outer_sources (lambda (expr) (nth expr 4)))

/* A scalar subquery's projection is a value demand on its relational scope,
not part of that scope's identity. Nested dependent stages use this identity as
their parent handle, so independently written projections over the same FROM /
WHERE / grouping / ordering backbone can share those dependencies before the
parent stages are merged into a multi-output stage. */
(define dependent_subquery_scope_backbone (lambda (kind subquery)
	(begin
		(define normalized (normalize_query_ast subquery))
		(if (and (equal? kind (quote scalar)) (query_block? normalized))
			(begin
				(define backbone (make_query_block
					(qb_schema normalized)
					(qb_sources normalized)
					'()
					(qb_where normalized)
					(qb_group normalized)
					(qb_having normalized)
					(qb_order normalized)
					(qb_limit normalized)
					(qb_offset normalized)
					(qb_hidden normalized)
					(qb_stages normalized)
					(qb_facts normalized)))
				(define alias_map (stage_semantic_alias_entries
					(source_aliases (qb_sources normalized)) "__subquery_local_"))
				(stage_semantic_canonical_node alias_map '() backbone))
			normalized))))

/* ------------------------------------------------------------------------- */
/* Normalisation                                                              */

(define normalize_query_ast (lambda (query)
	(match query
		((symbol query-block) _ _ _ _ _ _ _ _ _ _ _ _)
		query
		((symbol union-block) _ _ _ _ _ _)
		query
		((symbol union_all) branches order limit offset)
		(make_union_block (quote all) branches order limit offset '())
		((quote union_all) branches order limit offset)
		(make_union_block (quote all) branches order limit offset '())
		((symbol union_distinct) branches order limit offset)
		(make_union_block (quote union_distinct) branches order limit offset '())
		((quote union_distinct) branches order limit offset)
		(make_union_block (quote union_distinct) branches order limit offset '())
		'(schema sources fields where group having order limit offset)
		(make_query_block schema sources fields where group having order limit offset '() '() '())
		_ query)))

/* Binding must still validate every referenced column, even below a constant
truth guard. Once binding has succeeded, an absorbing AND FALSE / OR TRUE can
discard its siblings before decorrelation constructs stages for them. Inspect
only the connective's immediate children: this keeps the check proportional to
the shallow guard instead of walking the wide expression it is about to drop. */
(define fold_bound_truth_guard (lambda (expr)
	(match expr
		(cons head tail) (if (expr_head_and? head)
			(if (reduce tail (lambda (found term)
				(or found (literal_false? term))) false)
				false
				expr)
			(if (expr_head_or? head)
				(if (reduce tail (lambda (found term)
					(or found (literal_true? term))) false)
					true
					expr)
				expr))
		_ expr)))

/* Expose shared predicates to join planning, retaining the complete OR as a
residual. SQL three-valued AND/OR are distributive, including UNKNOWN. Do not
move arbitrary calls or subqueries across short-circuit guards. */
(define factorable_predicate? (lambda (expr)
	(match expr
		((symbol get_column) _alias _case _column _colcase) true
		((quote get_column) _alias _case _column _colcase) true
		(cons head tail)
		(and (contains? (list (quote and) (quote or) (quote equal?) (quote equal??)
			(quote =) (quote <) (quote >) (quote <=) (quote >=) (quote sql_in) (quote list)) head)
			(reduce tail (lambda (safe term) (and safe (factorable_predicate? term))) true))
		_ (not (symbol? expr)))))

(define predicate_boolean_terms (lambda (expr conjunction)
	(match expr
		(cons head tail)
		(if (if conjunction (expr_head_and? head) (expr_head_or? head))
			(merge (map tail (lambda (term) (predicate_boolean_terms term conjunction))))
			(list expr))
		_ (list expr))))

(define factor_predicate_disjunction (lambda (expr)
	(match expr
		(cons head tail)
		(if (expr_head_and? head)
			(cons head (map tail factor_predicate_disjunction))
			(if (and (expr_head_or? head) (factorable_predicate? expr))
				(begin
					(define branches (map (predicate_boolean_terms expr false)
						(lambda (term) (predicate_boolean_terms term true))))
					(define indexes (map branches (lambda (branch)
						(make_structural_index branch (list expr)))))
					(define aliases (query_expr_alias_set nil expr '()))
					/* A single-relation OR already is a local filter. */
					(define local_guards (filter (extract_assoc (if (> (count (extract_assoc aliases (lambda (alias _value) alias))) 1) aliases '())
						(lambda (alias _present)
							(begin
								(define local_branches (map branches (lambda (branch)
									(filter branch (lambda (term)
										(equal? (extract_assoc (query_expr_alias_set nil term '())
											(lambda (name _value) name)) (list alias)))))))
								/* A branch with no local restriction permits every row. */
								(if (reduce local_branches (lambda (missing terms)
									(or missing (empty_list? terms))) false) nil
									(cons (quote or) (map local_branches (lambda (terms)
										(cons (quote and) terms))))))))
						(lambda (guard) (not (nil? guard)))))
					(define common (if (empty_list? branches) '()
						(filter (car branches) (lambda (term)
							(reduce (cdr indexes) (lambda (present index)
								(and present (not (nil? (index term))))) true)))))
					(if (and (empty_list? common) (empty_list? local_guards)) expr
						(cons (quote and) (merge (list common local_guards (list expr))))))
				expr))
		_ expr)))

(define fold_bound_query_truth_guards (lambda (query)
	(begin
		(define normalized (normalize_query_ast query))
		(if (query_block? normalized)
			(make_query_block
				(qb_schema normalized)
				(map (qb_sources normalized) (lambda (src)
					(source_with_join_expr src (factor_predicate_disjunction (source_join_expr src)))))
				(qb_fields normalized)
				(factor_predicate_disjunction (fold_bound_truth_guard (qb_where normalized)))
				(qb_group normalized)
				(if (nil? (qb_having normalized)) nil
					(fold_bound_truth_guard (qb_having normalized)))
				(qb_order normalized) (qb_limit normalized) (qb_offset normalized)
				(qb_hidden normalized) (qb_stages normalized) (qb_facts normalized))
			normalized))))

(define query_block_no_from? (lambda (node)
	(and (query_block? node)
		(empty_list? (qb_sources node))
		(empty_list? (qb_group node))
		(nil? (qb_having node))
		(empty_list? (qb_order node))
		(nil? (qb_limit node))
		(nil? (qb_offset node)))))

(define query_block_first_expr (lambda (node)
	(match (qb_fields node)
		(cons _title (cons expr _rest)) expr
		_ nil)))

(define split_and_terms (lambda (expr)
	(match (coalesceNil expr true)
		((symbol and) a b) (merge (list (split_and_terms a) (split_and_terms b)))
		((quote and) a b) (merge (list (split_and_terms a) (split_and_terms b)))
		(cons head tail) (if (or (equal? head (quote and)) (equal? head (symbol "and")))
			(merge (map tail split_and_terms))
			(list expr))
		_ (list expr))))

(define neumann_fail (lambda (phase msg)
	(error (concat phase ": " msg))))

/* ------------------------------------------------------------------------- */
/* Subquery detection and zero-domain rewrites                                */

(define subquery_head? (lambda (head)
	(if (and (symbol? head) (contains? (list
		(quote inner_select)
		(quote inner_select_in)
		(quote inner_select_exists)
		(quote neumann_scalar)
		(quote neumann_exists)
		(quote neumann_in)
		(quote dependent-subquery)
		(quote exists_probe)) head))
		true
		(match head
			((quote quote) sym) (subquery_head? sym)
			_ false))))

(define expr_contains_subquery? (lambda (expr)
	(match expr
		(cons head tail) (or
			(subquery_head? head)
			(reduce tail (lambda (a b) (or a (expr_contains_subquery? b))) false))
		_ false)))

(define expr_contains_window? (lambda (expr)
	(match expr
		((symbol window_func) _fn _args _over) true
		((quote window_func) _fn _args _over) true
		(cons _head tail) (reduce tail (lambda (a b) (or a (expr_contains_window? b))) false)
		_ false)))

(define expr_contains_orc_column? (lambda (expr)
	(match expr
		((symbol get_column) _tblvar _ignorecase col _json_path) (orc_column_name? col)
		((quote get_column) _tblvar _ignorecase col _json_path) (orc_column_name? col)
		(cons _head tail) (reduce tail (lambda (a b) (or a (expr_contains_orc_column? b))) false)
		_ false)))

(define fields_contains_subquery? (lambda (fields)
	(reduce (coalesceNil fields '()) (lambda (found item)
		(or found (expr_contains_subquery? item))) false)))

(define query_contains_subquery? (lambda (node)
	(if (query_block? node)
		(or (fields_contains_subquery? (qb_fields node))
			(or (expr_contains_subquery? (qb_where node))
				(or (fields_contains_subquery? (qb_hidden node))
					(or (fields_contains_subquery? (qb_group node))
						(or (expr_contains_subquery? (qb_having node))
							(or (fields_contains_subquery? (qb_order node))
								(or (reduce (qb_sources node) (lambda (found src)
									(or found
										(or (expr_contains_subquery? (source_join_expr src))
											(expr_contains_subquery? (source_relation src)))))
									false)
									(reduce (qb_stages node) (lambda (found stage)
										(or found (query_contains_subquery? stage)))
										false))))))))
		(if (union_block? node)
			(reduce (union_branches node) (lambda (a b) (or a (query_contains_subquery? b))) false)
			(if (group_stage? node)
				(or (query_contains_subquery? (gs_input node))
					(or (fields_contains_subquery? (gs_domain node))
						(or (fields_contains_subquery? (gs_keys node))
							(or (expr_contains_subquery? (gs_having node))
								(or (fields_contains_subquery? (gs_output node))
									(fields_contains_subquery? (gs_order node)))))))
				false)))))

(define physical_helper_relation? (lambda (relation)
	(and (string? relation)
		(or (strlike relation ".grp:%") (strlike relation ".prejoin:%")))))

(define node_contains_physical_helper? (lambda (node)
	(if (query_block? node)
		(or (reduce (qb_sources node) (lambda (found src)
			(or found
				(or (physical_helper_relation? (source_relation src))
					(node_contains_physical_helper? (source_relation src)))))
			false)
			(reduce (qb_stages node) (lambda (found stage)
				(or found (node_contains_physical_helper? stage)))
				false))
		(if (union_block? node)
			(reduce (union_branches node) (lambda (found branch)
				(or found (node_contains_physical_helper? branch)))
				false)
			(if (group_stage? node)
				(node_contains_physical_helper? (gs_input node))
				false)))))

/* Presence of an already validated scalar branch ignores its projection and
normalizes a NULL WHERE result to absence. No stages or windows are consumed. */
(define zero_domain_exists_truth (lambda (inner)
	(if (and (query_block_no_from? inner) (empty_list? (qb_stages inner)))
		(begin (define condition (coalesceNil (qb_where inner) true))
			(if (literal_true? condition) true (literal_false? condition) false
				(list 'if condition true false)))
		(neumann_fail "untangle_query" "scalar EXISTS requires an unstaged row without a window"))))

(define untangle_zero_domain_subquery (lambda (kind probe subquery ctx)
	(begin
		(define normalized (normalize_query_ast subquery))
		(define inner (untangle_query normalized ctx))
		(if (not (query_block_no_from? inner))
			(neumann_fail "untangle_query" "table-backed subquery unnesting must become group-stage(D) before lowering")
			(begin
				(define where (coalesceNil (qb_where inner) true))
				(match kind
					(symbol inner_select) (if (equal? where true)
						(query_block_first_expr inner)
						(list (quote if) where (query_block_first_expr inner) nil))
					(symbol inner_select_exists) (zero_domain_exists_truth inner)
					(symbol inner_select_in) (begin
						(define rhs (query_block_first_expr inner))
						(define compare
							(list (quote if)
								(list (quote nil?) probe)
								nil
								(list (quote if)
									(list (quote nil?) rhs)
									nil
									(list (quote equal??) probe rhs))))
						(if (equal? where true)
							compare
							(list (quote if) where compare false)))
					_ (neumann_fail "untangle_query" "unknown subquery expression")))))))

(define untangle_zero_domain_not_in_subquery (lambda (probe subquery ctx)
	(begin
		(define normalized (normalize_query_ast subquery))
		(define inner (untangle_query normalized ctx))
		(if (not (query_block_no_from? inner))
			(neumann_fail "untangle_query" "table-backed NOT IN subquery unnesting must become group-stage(D) before lowering")
			(begin
				(define where (coalesceNil (qb_where inner) true))
				(define rhs (query_block_first_expr inner))
				(define compare
					(list (quote if)
						(list (quote nil?) probe)
						nil
						(list (quote if)
							(list (quote nil?) rhs)
							nil
							(list (quote not) (list (quote equal??) probe rhs)))))
				(if (equal? where true)
					compare
					(list (quote if) where compare true)))))))

(define source_aliases (lambda (sources)
	(map (coalesceNil sources '()) source_alias)))

/* Reservations need stored rows with their physical identity intact. */
(define query_preserves_stored_rows? (lambda (block tx)
	(and (query_block? block) (not (empty_list? (qb_sources block)))
		(empty_list? (qb_stages block)) (not (query_contains_subquery? block))
		(empty_list? (qb_group block)) (not (query_block_has_aggregates? block))
		(not (expr_contains_window? (cons 'list (qb_fields block))))
		(not (qassoc_get (qb_facts block) 'select_distinct false))
		(empty_list? (qassoc_get (qb_facts block) 'join_operand_scopes '()))
		(reduce (qb_sources block) (lambda (valid src)
			(and valid (not (source_outer? src)) (string? (source_relation src))
				(not (nil? (table (source_schema src) false (source_relation src) false tx))))) true))))

/* A locking read requires one physical row per result. Reject unsupported
shapes before any result is emitted. The executing session chooses whether
a dialect with transaction-only locking actually holds a reservation. */
(define query_block_with_row_reservation (lambda (block immediate explicit_only lock_offset tx)
	(if (and (single_source? (qb_sources block))
		(query_preserves_stored_rows? block tx)
		(nil? (qb_having block)))
		(query_block_with_reorder_facts block
			(list (list 'row_reservation (list immediate explicit_only lock_offset))))
		(error "locking reads require a single stored base table"))))

(define window_stage_sources (lambda (sources)
	(filter (coalesceNil sources '()) (lambda (src)
		(and (not (source_outer? src)) (source_is_base_table? src))))))

/* Canonical membership reads both its probe and the helper stage result. The
helper alias is a named operand, not a get_column node; retain that dependency
when classifying filters for join placement and base-table selectivity. */
(define expr_refs_alias? (lambda (default_alias alias expr)
	(match expr
		((symbol membership_truth) probe stage_alias _count_col)
		(or (equal?? stage_alias alias) (expr_refs_alias? default_alias alias probe))
		((quote membership_truth) probe stage_alias _count_col)
		(or (equal?? stage_alias alias) (expr_refs_alias? default_alias alias probe))
		((symbol get_column) tblvar _ _ _) (equal?? (resolve_column_alias tblvar default_alias) alias)
		((quote get_column) tblvar _ _ _) (equal?? (resolve_column_alias tblvar default_alias) alias)
		(cons _head tail) (reduce tail (lambda (found item) (or found (expr_refs_alias? default_alias alias item))) false)
		_ false)))

(define expr_only_refs_alias? (lambda (default_alias alias expr)
	(match expr
		((symbol membership_truth) probe stage_alias _count_col)
		(and (equal?? stage_alias alias) (expr_only_refs_alias? default_alias alias probe))
		((quote membership_truth) probe stage_alias _count_col)
		(and (equal?? stage_alias alias) (expr_only_refs_alias? default_alias alias probe))
		((symbol get_column) tblvar _ _ _) (equal?? (resolve_column_alias tblvar default_alias) alias)
		((quote get_column) tblvar _ _ _) (equal?? (resolve_column_alias tblvar default_alias) alias)
		(cons _head tail) (reduce tail (lambda (ok item) (and ok (expr_only_refs_alias? default_alias alias item))) true)
		_ true)))

(define expr_refs_any_alias? (lambda (default_alias aliases expr)
	(reduce (coalesceNil aliases '()) (lambda (found alias)
		(or found (expr_refs_alias? default_alias alias expr))) false)))

/* These facts are immutable lookup directories, not additional relational
producers. Executable operators remain in the canonical query/stage graph. */
(define logical_stage_catalog_fact? (lambda (key)
	(or (equal? key (quote stage_catalog)) (equal? key (quote lowering_catalog))
		(equal? key (quote probe_catalog)))))

/* Keep the semantic operator walk compiled once. Only the small mapper
captures this analysis's catalog/graph; no recursive local visitor is rebuilt
for each ordinary SQL compilation. Declaration packets and saved directories
are data, whereas unknown semantic fact operands remain traversable. */
(define map_logical_group_stage_facts (lambda (facts transform)
	(map (coalesceNil facts '()) (lambda (entry)
		(match entry
			(cons key values) (if (logical_stage_catalog_fact? key) entry
				(cons key (map values (lambda (value) (map_logical_group_stages value transform)))))
			_ entry)))))

(define map_logical_group_stage_source (lambda (src transform)
	(source_with_join_expr
		(source_with_relation src (map_logical_group_stages (source_relation src) transform))
		(map_logical_group_stages (source_join_expr src) transform))))

(define map_logical_group_stages (lambda (node transform)
	(match node
		((symbol quote) _literal) node
		((symbol query-block) schema sources fields condition group having ordering limit offset hidden stages facts)
		(make_query_block schema
			(map sources (lambda (source) (map_logical_group_stage_source source transform)))
			(map_logical_group_stages fields transform) (map_logical_group_stages condition transform)
			(map_logical_group_stages group transform) (map_logical_group_stages having transform)
			(map_logical_group_stages ordering transform) (map_logical_group_stages limit transform)
			(map_logical_group_stages offset transform) (map_logical_group_stages hidden transform)
			(map stages (lambda (stage) (map_logical_group_stages stage transform)))
			(map_logical_group_stage_facts facts transform))
		((symbol group-stage) id input domain keys aggregates having output ordering limit offset facts)
		(transform (make_group_stage id (if (source_is_base_table? input)
			(map_logical_group_stage_source input transform) (map_logical_group_stages input transform))
			(map_logical_group_stages domain transform) (map_logical_group_stages keys transform)
			(map_logical_group_stages aggregates transform) (map_logical_group_stages having transform)
			(map_logical_group_stages output transform) (map_logical_group_stages ordering transform)
			(map_logical_group_stages limit transform) (map_logical_group_stages offset transform)
			(map_logical_group_stage_facts facts transform)))
		((symbol union-block) mode branches ordering limit offset facts)
		(make_union_block mode (map branches (lambda (branch) (map_logical_group_stages branch transform)))
			(map_logical_group_stages ordering transform) (map_logical_group_stages limit transform)
			(map_logical_group_stages offset transform) (map_logical_group_stage_facts facts transform))
		(cons head tail) (cons (map_logical_group_stages head transform)
			(map tail (lambda (item) (map_logical_group_stages item transform))))
		_ node)))


/* Collect bound source aliases once. Join pruning must not rescan a wide
projection for every source; that turns read-model queries into O(N^2) planner
work before decorrelation has even started. */
(define query_expr_alias_set (lambda (default_alias expr aliases)
	(match expr
		((symbol quote) _literal) aliases
		(cons (symbol query-block) _parts)
		(query_expr_alias_set default_alias (derived_operator_reference_exprs expr) aliases)
		(cons (symbol group-stage) _parts)
		/* Alias discovery consumes this stage's live references, not the producers
		in its lookup directories. Project only this analysis value: the original
		stage, every other semantic fact and actual lowering catalogs stay intact. */
		(query_expr_alias_set default_alias
			(match (derived_operator_reference_exprs expr)
				'(input_references domain keys aggregates having output ordering limit offset facts)
				(list input_references domain keys aggregates having output ordering limit offset
					(filter facts (lambda (entry) (match entry
						(cons key _value) (not (logical_stage_catalog_fact? key))
						_ true))))
				_ '())
			aliases)
		((symbol membership_truth) probe stage_alias _count_col)
		(query_expr_alias_set default_alias probe (set_assoc aliases stage_alias true))
		((quote membership_truth) probe stage_alias _count_col)
		(query_expr_alias_set default_alias probe (set_assoc aliases stage_alias true))
		((symbol get_column) tblvar _ _ _)
		(set_assoc aliases (resolve_column_alias tblvar default_alias) true)
		((quote get_column) tblvar _ _ _)
		(set_assoc aliases (resolve_column_alias tblvar default_alias) true)
		(cons head tail) (reduce tail (lambda (found item)
			(query_expr_alias_set default_alias item found))
			(query_expr_alias_set default_alias head aliases))
		_ aliases)))

(define query_exprs_alias_set (lambda (default_alias exprs)
	(reduce (coalesceNil exprs '()) (lambda (aliases expr)
		(query_expr_alias_set default_alias expr aliases)) '())))

(define source_primary_key_columns (lambda (src)
	(if (not (source_is_base_table? src))
		'()
		(map (filter (source_columns src) (lambda (col)
			(equal?? (col "Key") "PRI"))) (lambda (col) (col "Field"))))))

/* Physical consumers use native coordinates after the visible SQL key has
been bound. Logical key proofs continue to consume the visible key helpers. */
(define source_storage_primary_key_columns (lambda (src)
	(source_storage_column_names src (source_primary_key_columns src))))
(define source_storage_unique_key_sets (lambda (src)
	(map (source_unique_key_sets src) (lambda (names) (source_storage_column_names src names)))))
(define source_storage_column_declaration (lambda (src name)
	(find (source_columns src) (lambda (column)
		(equal? (sql_column_storage_name column) name)) nil)))
(define source_storage_column_guaranteed_nonnull? (lambda (src name)
	(begin
		(define column (source_storage_column_declaration src name))
		(if (nil? column) false (not (column "Null"))))))
(define source_storage_column_visible_name (lambda (src name)
	(begin
		(define column (source_storage_column_declaration src name))
		(if (nil? column) name (column "Field")))))

(define source_storage_column_names (lambda (src names)
	(map names (lambda (name)
		(sql_column_storage_name (source_column_declaration src name false))))))

(define source_unique_key_sets (lambda (src)
	(if (not (source_is_base_table? src))
		'()
		(begin
			(define primary_key (source_primary_key_columns src))
			(define unique_keys (try
				(lambda ()
					(begin
						(define info (source_constraints src))
						(map (info "Unique") (lambda (unique_key)
							(unique_key "Cols")))))
				(lambda (_e) '())))
			(merge_unique (list
				(if (empty_list? primary_key) '() (list primary_key))
				unique_keys))))))

/* NOT IN can use the much cheaper anti-presence plan in positive WHERE truth
context only when SQL UNKNOWN is impossible. Use the schema contract here,
not sampled null statistics: observed zero NULLs would stop being a proof as
soon as a nullable column receives a new NULL row. Keep the proof deliberately
small. Derived expressions and non-table sources remain on the general 3VL
membership path until their nullability is represented in logical metadata. */
(define source_column_guaranteed_nonnull? (lambda (src col)
	(if (nil? src) false (if (not (source_is_base_table? src)) false
		(begin
			(define declaration (source_column_declaration src col false))
			(if (nil? declaration) false (not (declaration "Null"))))))))

(define expr_guaranteed_nonnull_from_sources? (lambda (expr sources default_alias)
	(match expr
		((symbol get_column) tblvar tbl_ignorecase col col_ignorecase) (begin
			(define src (source_for_alias sources default_alias tblvar tbl_ignorecase))
			(define resolved_col (if (nil? src) nil (source_column_name src col col_ignorecase)))
			(and (not (nil? resolved_col))
				(source_column_guaranteed_nonnull? src resolved_col)))
		((quote get_column) tblvar tbl_ignorecase col col_ignorecase)
		(expr_guaranteed_nonnull_from_sources?
			(list (symbol "get_column") tblvar tbl_ignorecase col col_ignorecase)
			sources default_alias)
		_ false)))

(define logical_direct_column_name_for_alias (lambda (src expr)
	(match expr
		((symbol get_column) alias alias_ic column column_ic)
		(if (source_alias_matches? src (source_alias src) alias alias_ic)
			(source_column_name src column column_ic) nil)
		((quote get_column) alias alias_ic column column_ic)
		(logical_direct_column_name_for_alias src (list (symbol "get_column") alias alias_ic column column_ic))
		_ nil)))

(define unique_lookup_column_name (lambda (src expr)
	(match expr
		((symbol if) ((symbol nil?) probe) fallback value)
		(if (and (nil? fallback) (equal? probe value))
			(logical_direct_column_name_for_alias src probe)
			nil)
		((quote if) ((quote nil?) probe) fallback value)
		(if (and (nil? fallback) (equal? probe value))
			(logical_direct_column_name_for_alias src probe)
			nil)
		_ (logical_direct_column_name_for_alias src expr))))

/* make_exists_stage_join_condition wraps a session-variable domain equality as
(or (equal?? A B) (and (nil? A) (nil? B))) so it stays true when the session
value is legitimately unset. That null-safe form proves exactly the same
key-to-value tie as a plain equality -- the extra nil-nil branch is mutually
exclusive with it and adds no multiplicity -- so it must be recognized here
too, or every unique-lookup/ordered-driver proof involving such a domain
silently stops seeing the join as a keyed lookup at all. */
(define equality_term_operands (lambda (term)
	(match term
		'(op left right) (if (or (equal? op (quote equal?)) (equal? op (quote equal??)))
			(list left right)
			nil)
		_ nil)))

(define null_check_operand (lambda (expr)
	(match expr
		'(op arg) (if (equal? op (quote nil?)) arg nil)
		_ nil)))

(define null_safe_equality_operands (lambda (term)
	(match term
		'(op a b) (if (equal? op (quote or))
			(begin
				(define eq_operands (equality_term_operands a))
				(define nil_operands (match b
					'(bop bl br) (if (equal? bop (quote and))
						(list (null_check_operand bl) (null_check_operand br))
						nil)
					_ nil))
				(if (and (not (nil? eq_operands)) (not (nil? nil_operands))
					(equal? (nth nil_operands 0) (nth eq_operands 0))
					(equal? (nth nil_operands 1) (nth eq_operands 1)))
					eq_operands
					nil))
			nil)
		_ nil)))

/* A positive, directly typed NULL-aware comparison can bind a DISTINCT
tuple. It cannot prove general uniqueness on nullable native columns. */
(define distinct_key_operands (lambda (term)
	(match term
		'((quote sql_not_distinct) left right)
		(if (and (simple_column_expr? left) (simple_column_expr? right)) (list left right) nil)
		_ nil)))

(define unique_left_join_key_term? (lambda (default_alias src key_col term)
	(unique_key_operands? default_alias src key_col
		(coalesceNil (equality_term_operands term) (null_safe_equality_operands term)))))

(define unique_key_operands? (lambda (default_alias src key_col operands)
	(if (nil? operands)
		false
		(begin
			(define left (nth operands 0))
			(define right (nth operands 1))
			(or
				(and (equal? (unique_lookup_column_name src left) key_col)
					(not (expr_refs_alias? default_alias (source_alias src) right)))
				(and (equal? (unique_lookup_column_name src right) key_col)
					(not (expr_refs_alias? default_alias (source_alias src) left))))))))

(define unused_left_join? (lambda (default_alias referenced_aliases src duplicate_insensitive)
	(and (source_outer? src)
		(and (source_is_base_table? src)
			(and (not (has_assoc? referenced_aliases (source_alias src)))
				(or duplicate_insensitive (begin
					/* Only a retained bag multiplicity needs a uniqueness proof.
					Do not read key metadata for drivers or referenced sources. */
					(define primary_key (source_primary_key_columns src))
					(define unique_keys (merge_unique (list
						(source_unique_key_sets src)
						(if (empty_list? primary_key) '() (list primary_key)))))
					(define terms (split_and_terms (coalesceNil (source_join_expr src) true)))
					(reduce unique_keys (lambda (found key_cols)
						(or found
							(and (not (empty_list? key_cols))
								(reduce key_cols (lambda (bound key_col)
									(and bound (reduce terms (lambda (matched term)
										(or matched (unique_left_join_key_term?
											default_alias src key_col term))) false)))
									true))))
						false))))))))

(define prune_unused_left_joins_reversed (lambda (reversed_sources default_alias referenced_aliases duplicate_insensitive)
	(match (coalesceNil reversed_sources '())
		(cons src rest) (if (unused_left_join? default_alias referenced_aliases src duplicate_insensitive)
			(prune_unused_left_joins_reversed rest default_alias referenced_aliases duplicate_insensitive)
			(begin
				/* A retained producer consumes its lexical caller columns even when
				its JOIN is TRUE. Preserve those actual free inputs before pruning
				earlier nullable sources; local binders and quoted data stay private. */
				(define live_references (reduce
					(logical_relation_free_column_refs (source_relation src))
					(lambda (live reference) (query_expr_alias_set default_alias reference live))
					(query_expr_alias_set default_alias (source_join_expr src) referenced_aliases)))
				(define tail (prune_unused_left_joins_reversed rest default_alias
					live_references duplicate_insensitive))
				(cons src tail)))
		_ '())))

(define prune_unused_left_joins (lambda (sources default_alias consumers duplicate_insensitive)
	(reverse (prune_unused_left_joins_reversed
		(reverse (coalesceNil sources '()))
		default_alias
		(query_exprs_alias_set default_alias consumers)
		duplicate_insensitive))))


/* A logical source carries a pure native declaration beside its expressions.
Reference discovery must inspect relation/join positions without interpreting
that descriptor (or quoted values) as code. Stage facts remain semantic input. */
(define derived_source_reference_exprs (lambda (src)
	(list (source_relation src) (source_join_expr src))))

(define derived_operator_reference_exprs (lambda (node)
	(match node
		((symbol query-block) _database sources fields condition grouping having ordering limit offset hidden stages facts)
		(list (map sources derived_source_reference_exprs)
			fields condition grouping having ordering limit offset hidden stages facts)
		((symbol group-stage) _id input domain keys aggregates having output ordering limit offset facts)
		(list (if (source_alias input) (derived_source_reference_exprs input) input)
			domain keys aggregates having output ordering limit offset facts)
		_ '())))

/* Walk an expression tree and collect every column name referenced from a
specific derived-table alias. The result is a flat assoc-list col_name->true. */
(define collect_alias_col_refs_deep (lambda (alias expr acc)
	(match expr
		((symbol quote) _literal) acc
		(cons (symbol query-block) _parts)
		(collect_alias_col_refs_deep alias (derived_operator_reference_exprs expr) acc)
		(cons (symbol group-stage) _parts)
		(collect_alias_col_refs_deep alias (derived_operator_reference_exprs expr) acc)
		((symbol get_column) tblvar _ col _) (if (equal? tblvar alias)
			(set_assoc acc col true)
			acc)
		((quote get_column) tblvar _ col _) (if (equal? tblvar alias)
			(set_assoc acc col true)
			acc)
		(cons head tail) (reduce tail
			(lambda (acc2 item) (collect_alias_col_refs_deep alias item acc2))
			(collect_alias_col_refs_deep alias head acc))
		_ acc)))

(define collect_alias_col_refs_from_exprs (lambda (alias exprs)
	(reduce (coalesceNil exprs '())
		(lambda (acc expr) (collect_alias_col_refs_deep alias expr acc))
		'())))

/* True if expr is or contains t.* or * for the given alias. */
(define expr_derived_star_ref (lambda (alias expr)
	(match expr
		((symbol quote) _literal) false
		(cons (symbol query-block) _parts)
		(expr_derived_star_ref alias (derived_operator_reference_exprs expr))
		(cons (symbol group-stage) _parts)
		(expr_derived_star_ref alias (derived_operator_reference_exprs expr))
		((symbol get_column) tblvar _ "*" _) (or (nil? tblvar) (equal? tblvar alias))
		((quote get_column) tblvar _ "*" _) (or (nil? tblvar) (equal? tblvar alias))
		(cons head tail) (or (expr_derived_star_ref alias head)
			(reduce tail
				(lambda (found item) (or found (expr_derived_star_ref alias item)))
				false))
		_ false)))

(define has_derived_star_ref (lambda (alias exprs)
	(reduce (coalesceNil exprs '())
		(lambda (found expr) (or found (expr_derived_star_ref alias expr)))
		false)))

/* Filter a stride-2 field list (title1 expr1 ...) to entries in needed. */
(define filter_fields_by_needed (lambda (fields needed)
	(match (coalesceNil fields '())
		(cons title (cons expr rest))
		(begin
			(define tail (filter_fields_by_needed rest needed))
			(if (has_assoc? needed title)
				(cons title (cons expr tail))
				tail))
		_ '())))

/* Build pruned replacement source when inner projection can be trimmed. */
(define prune_derived_src_apply (lambda (src relation alias needed)
	(begin
		(define orig_fields (coalesceNil (qb_fields relation) (list)))
		(define pruned_fields (filter_fields_by_needed orig_fields needed))
		(if (equal? (count pruned_fields) (count orig_fields))
			src
			(list
				alias
				(source_schema src)
				(make_query_block
					(qb_schema relation)
					(qb_sources relation)
					pruned_fields
					(qb_where relation)
					(qb_group relation)
					(qb_having relation) (qb_order relation)
					(qb_limit relation) (qb_offset relation) (qb_hidden relation)
					(qb_stages relation)
					(qb_facts relation))
				(source_outer? src)
				(source_join_expr src) nil)))))

/* Pre-prune one derived-table source: drop inner fields not in needed.
outer_direct_consumers already includes all outer ON conditions. */
(define prune_derived_src (lambda (src outer_direct_consumers)
	(begin
		(define relation (normalize_query_ast (source_relation src)))
		(if (not (query_block? relation))
			src
			(begin
				(define alias (source_alias src))
				(if (has_derived_star_ref alias outer_direct_consumers)
					src
					(begin
						(define needed (collect_alias_col_refs_from_exprs alias outer_direct_consumers))
						(if (empty_list? needed)
							src
							(prune_derived_src_apply src relation alias needed)))))))))

/* For each derived-table source, drop inner projected columns not referenced
by the outer block's direct consumers (fields/where/group/having/order/hidden). */
(define prune_unreferenced_derived_fields (lambda (sources outer_direct_consumers)
	(map (coalesceNil sources '())
		(lambda (src) (prune_derived_src src outer_direct_consumers)))))

(define btw2025_expr_accessing_aliases (lambda (expr outer_aliases)
	(merge_unique (map (coalesceNil outer_aliases '()) (lambda (alias)
		(if (expr_refs_any_alias? nil (list alias) expr)
			(list alias)
			'()))))))

(define btw2025_fields_accessing_aliases (lambda (fields outer_aliases)
	(merge_unique (extract_assoc (coalesceNil fields '()) (lambda (_title expr)
		(btw2025_expr_accessing_aliases expr outer_aliases))))))

(define btw2025_order_accessing_aliases (lambda (order_items outer_aliases)
	(merge_unique (map (coalesceNil order_items '()) (lambda (item)
		(match item
			'(expr _dir) (btw2025_expr_accessing_aliases expr outer_aliases)
			_ '()))))))

(define btw2025_sources_accessing_aliases (lambda (sources outer_aliases)
	(merge_unique (map (coalesceNil sources '()) (lambda (src)
		(btw2025_expr_accessing_aliases (coalesceNil (source_join_expr src) true) outer_aliases))))))

(define btw2025_terms_accessing_aliases (lambda (terms outer_aliases)
	(merge_unique (map (coalesceNil terms '()) (lambda (term)
		(btw2025_expr_accessing_aliases term outer_aliases))))))

(define btw2025_expr_outer_column_refs (lambda (expr inner_sources outer_sources)
	(match expr
		((symbol get_column) tblvar tbl_ignorecase col col_ignorecase) (begin
			(define src (if (nil? tblvar)
				(if (nil? (source_for_unqualified_column inner_sources nil col col_ignorecase))
					(source_for_unqualified_column outer_sources nil col col_ignorecase)
					nil)
				/* A local qualifier shadows the caller even when both scopes
				reuse the same generated stage alias. */
				(if (nil? (source_for_alias inner_sources nil tblvar tbl_ignorecase))
					(source_for_alias outer_sources nil tblvar tbl_ignorecase)
					nil)))
			(if (nil? src)
				'()
				(list (list
					(quote get_column)
					(if (nil? tblvar) (source_alias src) tblvar)
					(if (nil? tblvar) false tbl_ignorecase)
					col
					col_ignorecase))))
		((quote get_column) tblvar tbl_ignorecase col col_ignorecase)
		(btw2025_expr_outer_column_refs
			(list (quote get_column) tblvar tbl_ignorecase col col_ignorecase)
			inner_sources
			outer_sources)
		(cons _head tail) (merge_unique (map tail (lambda (item)
			(btw2025_expr_outer_column_refs item inner_sources outer_sources))))
		_ '())))

(define btw2025_terms_outer_column_refs (lambda (terms inner_sources outer_sources)
	(merge_unique (map (coalesceNil terms '()) (lambda (term)
		(btw2025_expr_outer_column_refs term inner_sources outer_sources))))))

(define btw2025_sources_outer_column_refs (lambda (sources inner_sources outer_sources)
	(merge_unique (map (coalesceNil sources '()) (lambda (src)
		(btw2025_expr_outer_column_refs
			(coalesceNil (source_join_expr src) true)
			inner_sources
			outer_sources))))))

/* A retained relation source introduces its own name scope. Collect only its
free caller coordinates; a same-named branch alias shadows the caller just as
it does during ordinary SQL binding. Stage domains already declare their free
inputs and do not authorize walking their internal sources as caller data. */
(define btw2025_relation_outer_column_refs (lambda (relation outer_sources)
	(if (union_block? relation)
		(merge_unique (map (union_branches relation) (lambda (branch)
			(btw2025_relation_outer_column_refs branch outer_sources))))
		(query_block? relation) (begin
			(define local_sources (qb_sources relation))
			(define visible_outer (filter outer_sources (lambda (candidate)
				(not (reduce local_sources (lambda (shadowed local)
					(or shadowed (equal?? (source_alias local) (source_alias candidate)))) false)))))
			(merge_unique (list
				/* Each slot supplies expressions, not a call whose first item
				is an operator. Retain the first GROUP/ORDER/domain coordinate too. */
				(btw2025_terms_outer_column_refs (merge (list
					(extract_assoc (qb_fields relation) (lambda (_title expr) expr))
					(extract_assoc (qb_hidden relation) (lambda (_title expr) expr))
					(list (qb_where relation) (qb_having relation) (qb_limit relation) (qb_offset relation))
					(qb_group relation) (map (qb_order relation) car)
					(merge (map (filter (qb_stages relation) group_stage?) gs_domain)))) local_sources visible_outer)
				(btw2025_sources_outer_column_refs local_sources local_sources visible_outer)
				(merge (map local_sources (lambda (source)
					(btw2025_relation_outer_column_refs (source_relation source) visible_outer)))))))
		'())))

/* Session reads affect a dependent helper like outer-column reads do. Keep
their expressions in Domain D so reusable group caches are keyed by the binding
instead of capturing whichever session populated the cache first. Match syntax
without coercion, and check the operator before examining a possibly large key
expression: ordinary unary calls are not session reads. */
(define query_session_read_expr (lambda (expr)
	(match expr
		((symbol session) key) (if (expression_equal? key "__memcp_tx") nil (list (quote session) key))
		((quote session) key) (if (expression_equal? key "__memcp_tx") nil (list (quote session) key))
		((symbol session_globalvar) key) (list (quote session_globalvar) key)
		((quote session_globalvar) key) (list (quote session_globalvar) key)
		(cons head tail) (if (equal? (count tail) 1)
			/* Executable heads require identity, not SQL truth coercion. Apply
			the reserved session-key rule only after its actual owner matched;
			global/iteration keys retain the same contract as symbolic reads. */
			(if (expression_equal? head session)
				(if (expression_equal? (car tail) "__memcp_tx") nil (list (quote session) (car tail)))
				(if (identical? head session_globalvar)
					(list (quote session_globalvar) (car tail))
					(if (identical? head relational_iteration_parameter) expr nil)))
			nil)
		_ nil)))

(define query_expr_session_reads (lambda (expr)
	(distinct_binding_expressions (collect_session_reads expr false))))

(define query_session_read? (lambda (expr)
	(not (nil? (query_session_read_expr expr)))))

(define session_domain_pairs (lambda (node)
	(map (query_expr_session_reads node) (lambda (expr) (list expr expr)))))

(define presence_session_domain_pairs (lambda (block)
	(session_domain_pairs (list
		(qb_sources block)
		(qb_where block)
		(qb_group block)
		(qb_having block)
		(qb_order block)
		(qb_limit block)
		(qb_offset block)
		(qb_stages block)))))

(define btw2025_query_block_accessing_aliases (lambda (block outer_sources)
	(if (not (query_block? block))
		'()
		(begin
			/* SQL name resolution binds the innermost source first. A local
			alias that repeats an outer alias therefore shadows it rather than
			turning its qualified column references into correlations. */
			(define local_aliases (source_aliases (qb_sources block)))
			(define outer_aliases (filter (source_aliases outer_sources) (lambda (outer_alias)
				(not (reduce local_aliases (lambda (shadowed local_alias)
					(or shadowed (equal?? local_alias outer_alias))) false)))))
			(merge_unique (list
				(btw2025_sources_accessing_aliases (qb_sources block) outer_aliases)
				(btw2025_fields_accessing_aliases (qb_fields block) outer_aliases)
				(btw2025_fields_accessing_aliases (qb_hidden block) outer_aliases)
				(btw2025_expr_accessing_aliases (qb_where block) outer_aliases)
				(btw2025_expr_accessing_aliases (coalesceNil (qb_having block) true) outer_aliases)
				(btw2025_order_accessing_aliases (qb_order block) outer_aliases)))))))

(define expr_refs_alias_after_group? (lambda (default_alias alias expr key_index)
	(if (and (not (nil? key_index)) (not (nil? (key_index expr)))) false
		(match expr
			((symbol quote) _datum) false
			((symbol aggregate) _agg_expr _agg_reduce _agg_neutral) false
			((quote aggregate) _agg_expr _agg_reduce _agg_neutral) false
			((symbol aggregate) _agg_expr _agg_reduce _agg_neutral _agg_finalize) false
			((quote aggregate) _agg_expr _agg_reduce _agg_neutral _agg_finalize) false
			((symbol count_distinct) _agg_expr) false
			((quote count_distinct) _agg_expr) false
			((symbol group_concat_distinct) _agg_expr _separator) false
			((quote group_concat_distinct) _agg_expr _separator) false
			((symbol get_column) tblvar ignorecase _ _)
			((if ignorecase equal?? expression_equal?) (resolve_column_alias tblvar default_alias) alias)
			((quote get_column) tblvar ignorecase _ _)
			((if ignorecase equal?? expression_equal?) (resolve_column_alias tblvar default_alias) alias)
			(cons head tail)
			(if (and (symbol? head) (has? (list 'scalar_first_probe 'scalar_aggregate_probe 'scalar_cardinality_probe) head)
				(not (empty_list? tail)) (group_stage? (car tail)))
				(begin
					(define dependencies (if (and (equal? head 'scalar_first_probe) (equal? (count tail) 3))
						(coalesceNil (nth tail 2) '()) '()))
					(reduce (cons (car tail) (filter dependencies group_stage?)) (lambda (found stage)
						(or found (reduce (qassoc_get (gs_facts stage) 'lookup-keys '()) (lambda (inside key)
							(or inside (expr_refs_alias_after_group? default_alias alias key key_index))) false))) false))
				(reduce tail (lambda (found item)
					(or found (expr_refs_alias_after_group? default_alias alias item key_index))) false))
			_ false))))

/* Complete group-key expressions are stored values after aggregation. Their
source references must not retain a second lookup on a key that no longer exists.
Canonicalize once: structural indexes borrow their exact expression roots. */
(define source_needed_after_group? (lambda (default_alias keys expressions src)
	(and (stage_output_relation? (source_relation src))
		(begin
			(define canonical (lambda (expr) (canonical_column_expr_for_alias default_alias expr)))
			(define roots (map expressions canonical))
			(define key_index (make_structural_index (map keys canonical) roots))
			(reduce roots (lambda (needed expr)
				(or needed (expr_refs_alias_after_group? default_alias (source_alias src) expr key_index))) false)))))

(define source_needed_after_group_stage? (lambda (default_alias stage src)
	(source_needed_after_group? default_alias (gs_keys stage)
		(merge (list (projection_exprs (gs_output stage))
			(list (coalesceNil (gs_having stage) true)) (order_item_exprs (gs_order stage)))) src)))

(define direct_column_ref? (lambda (expr)
	(match expr
		((symbol get_column) _ _ _ _) true
		((quote get_column) _ _ _ _) true
		_ false)))

(define expr_refs_sources? (lambda (default_alias sources expr)
	(match expr
		((symbol get_column) tblvar tbl_ignorecase col col_ignorecase) (if (nil? tblvar)
			(not (nil? (source_for_unqualified_column sources default_alias col col_ignorecase)))
			(not (nil? (source_for_alias sources default_alias tblvar tbl_ignorecase))))
		((quote get_column) tblvar tbl_ignorecase col col_ignorecase)
		(expr_refs_sources? default_alias sources (list (quote get_column) tblvar tbl_ignorecase col col_ignorecase))
		(cons _head tail) (reduce tail (lambda (found item)
			(or found (expr_refs_sources? default_alias sources item)))
			false)
		_ false)))

(define session_dependency_expr? (lambda (expr)
	(match expr
		((symbol session) key) (not (equal? key "__memcp_tx"))
		((quote session) key) (not (equal? key "__memcp_tx"))
		_ false)))

(define expr_contains_session_dependency? (lambda (expr)
	(if (session_dependency_expr? expr)
		true
		(match expr
			(cons head tail) (or
				(expr_contains_session_dependency? head)
				(reduce tail (lambda (found item)
					(or found (expr_contains_session_dependency? item)))
					false))
			_ false))))

(define correlation_pair_using (lambda (inner_default inner_sources outer_sources term include_session)
	(match term
		((symbol equal??) a b) (begin
			(define a_inner (expr_refs_sources? inner_default inner_sources a))
			(define b_inner (expr_refs_sources? inner_default inner_sources b))
			(define a_outer (and (not a_inner) (or
				(expr_refs_sources? nil outer_sources a)
				(and include_session (session_dependency_expr? a)))))
			(define b_outer (and (not b_inner) (or
				(expr_refs_sources? nil outer_sources b)
				(and include_session (session_dependency_expr? b)))))
			(if (and a_inner b_outer)
				(list a b)
				(if (and b_inner a_outer)
					(list b a)
					nil)))
		((quote equal??) a b) (correlation_pair_using inner_default inner_sources outer_sources (list (quote equal??) a b) include_session)
		((symbol equal?) a b) (correlation_pair_using inner_default inner_sources outer_sources (list (quote equal??) a b) include_session)
		((quote equal?) a b) (correlation_pair_using inner_default inner_sources outer_sources (list (quote equal??) a b) include_session)
		_ nil)))

(define exists_correlation_pair (lambda (inner_default inner_sources outer_sources term)
	(correlation_pair_using inner_default inner_sources outer_sources term false)))

(define presence_correlation_pair (lambda (inner_default inner_sources outer_sources term)
	(correlation_pair_using inner_default inner_sources outer_sources term true)))

/* Range domains are deliberately narrower than arbitrary inequality
correlation. A reusable cell axis needs one inclusive lower and one exclusive
upper bound over the same ordered inner expression. Reversed spellings are
accepted, but inclusive upper / exclusive lower bounds stay residual until a
type-aware successor operation can prove an exact half-open rewrite. */
(define range_correlation_bound_sides (lambda (inner_default inner_sources outer_sources inner outer kind cut_kind term)
	(begin
		(define inner_refs (expr_refs_sources? inner_default inner_sources inner))
		(define outer_inner_refs (expr_refs_sources? inner_default
			(filter inner_sources source_is_base_table?) outer))
		/* A typed placeholder denotes the same coordinate as its session
		domain pair. Keep the typed SQL predicate intact and match only
		direct session reads, never computations or conversions. */
		(define coordinate (logical_window_literal_value outer))
		(define parameter (and (not (empty_list? outer_sources))
			(session_dependency_expr? coordinate)))
		(define outer_refs (and (not outer_inner_refs) (or
			(expr_refs_sources? nil outer_sources outer)
			(expr_refs_sources? nil (filter inner_sources (lambda (source)
				(stage_output_relation? (source_relation source)))) outer)
			parameter)))
		(if (and inner_refs outer_refs)
			(list (quote range-bound)
				(canonical_column_expr_for_alias inner_default inner)
				(if parameter coordinate outer) kind cut_kind term)
			nil))))

(define range_correlation_bound_or (lambda (inner_default inner_sources outer_sources
	left right left_kind left_cut right_kind right_cut term)
	(begin
		(define direct (range_correlation_bound_sides inner_default inner_sources
			outer_sources left right left_kind left_cut term))
		(if (nil? direct)
			(range_correlation_bound_sides inner_default inner_sources
				outer_sources right left right_kind right_cut term)
			direct))))

(define range_comparison_head? (lambda (head name quoted)
	(or (equal? (string head) name)
		(or (equal? head quoted)
			(or (equal? head (symbol name))
				(or (equal? head (list (quote quote) quoted))
					(equal? head (list (quote symbol) name))))))))

(define range_correlation_bound_using (lambda (inner_default inner_sources outer_sources term)
	(if (and (list? term) (equal? (count term) 3))
		(begin
			(define head (nth term 0))
			(define left (nth term 1))
			(define right (nth term 2))
			(if (range_comparison_head? head ">=" (quote >=))
				(range_correlation_bound_or inner_default inner_sources outer_sources
					left right (quote from) 0 (quote to) 1 term)
				(if (range_comparison_head? head "<=" (quote <=))
					(range_correlation_bound_or inner_default inner_sources outer_sources
						left right (quote to) 1 (quote from) 0 term)
					(if (range_comparison_head? head "<" (quote <))
						(range_correlation_bound_or inner_default inner_sources outer_sources
							left right (quote to) 0 (quote from) 1 term)
						(if (range_comparison_head? head ">" (quote >))
							(range_correlation_bound_or inner_default inner_sources outer_sources
								left right (quote from) 1 (quote to) 0 term)
							nil)))))
		nil)))

(define range_bound_inner (lambda (bound) (nth bound 1)))
(define range_bound_outer (lambda (bound) (nth bound 2)))
(define range_bound_kind (lambda (bound) (nth bound 3)))
(define range_bound_cut_kind (lambda (bound) (nth bound 4)))
(define range_bound_term (lambda (bound) (nth bound 5)))

/* A range boundary may be a session/constant expression or a column of any
outer driver. Base-table drivers can batch-prepare all cuts; derived and stage
drivers use the same cache through the row-local preparation fallback. */
(define range_bound_has_preparable_outer_source? (lambda (bound inner_sources outer_sources)
	(reduce (btw2025_expr_outer_column_refs
		(range_bound_outer bound) inner_sources outer_sources) (lambda (supported ref)
			(and supported
				(begin
					(define src (source_for_alias outer_sources nil (nth ref 1) (nth ref 2)))
					(not (nil? src))))) true)))

(define range_outer_context_preparable? (lambda (outer_sources)
	(not (empty_list? (coalesceNil outer_sources '())))))

(define range_correlation_domains (lambda (bounds)
	(begin
		(define axes (merge_unique (list (map bounds range_bound_inner))))
		(define domains (filter (map axes (lambda (axis)
			(begin
				(define axis_hash (stable_structural_hash axis true))
				(define froms (filter bounds (lambda (bound)
					(and (equal? (string (range_bound_kind bound)) "from")
						(equal? (stable_structural_hash (range_bound_inner bound) true)
							axis_hash)))))
				(define tos (filter bounds (lambda (bound)
					(and (equal? (string (range_bound_kind bound)) "to")
						(equal? (stable_structural_hash (range_bound_inner bound) true)
							axis_hash)))))
				(if (and (<= (count froms) 1) (<= (count tos) 1))
					(list (quote range-domain) axis
						(if (empty_list? froms) (quote range-unbounded-from)
							(range_bound_outer (car froms)))
						(if (empty_list? froms) -1 (range_bound_cut_kind (car froms)))
						(if (empty_list? tos) (quote range-unbounded-to)
							(range_bound_outer (car tos)))
						(if (empty_list? tos) 2 (range_bound_cut_kind (car tos))))
					nil))))
			(lambda (domain) (not (nil? domain)))))
		(merge_unique (list domains)))))

(define range_domain_consumes_bound? (lambda (domains bound)
	(reduce domains (lambda (found domain)
		(or found (match domain
			'(tag inner from from_kind to to_kind)
			(and (or (equal? tag (quote range-domain))
				(equal? tag (symbol "range-domain")))
				(and (equal? inner (range_bound_inner bound))
					(if (equal? (string (range_bound_kind bound)) "from")
						(and (equal? from (range_bound_outer bound))
							(equal? from_kind (range_bound_cut_kind bound)))
						(and (equal? to (range_bound_outer bound))
							(equal? to_kind (range_bound_cut_kind bound))))))
			_ false))) false)))

(define correlation_pair_domain_key (lambda (pair)
	(nth pair 1)))

(define correlation_pair_preferred? (lambda (current candidate)
	/* An identity pair records an inherited domain read, not a local
	representative. It must never replace an equality that already maps that
	domain coordinate to this query's input, including another stage's key. */
	(if (equal? (car current) (cadr current))
		(not (equal? (car candidate) (cadr candidate)))
		(equal? (car candidate) (cadr candidate)) false
		(and
			(expr_refs_stage_output_alias? (car current))
			(not (expr_refs_stage_output_alias? (car candidate)))))))
(define upsert_domain_correlation_pair (lambda (pairs pair)
	(begin
		(define domain_key (correlation_pair_domain_key pair))
		(define result (reduce pairs (lambda (acc current)
			(begin
				(define replaced (nth acc 0))
				(define rewritten (nth acc 1))
				(if (expression_equal? (correlation_pair_domain_key current) domain_key)
					(list true (merge rewritten (list
						(if (correlation_pair_preferred? current pair) pair current))))
					(list replaced (merge rewritten (list current))))))
			(list false '())))
		(if (nth result 0)
			(nth result 1)
			(merge (nth result 1) (list pair))))))

(define domain_correlation_pairs (lambda (pairs)
	(reduce (distinct_binding_expressions (coalesceNil pairs '())) upsert_domain_correlation_pair '())))

/* Residual caller columns are input bindings even when no SQL equality can
replace them with an inner key. Preserve the same complete domain contract
for scalar aggregates and scalar cardinality consumers. */
(define domain_correlation_pairs_with_outer_refs (lambda (pairs outer_refs)
	(domain_correlation_pairs (merge (list pairs
		(map outer_refs (lambda (expr) (list expr expr))))))))

(define correlation_inner_keys (lambda (inner_default pairs)
	(map (coalesceNil pairs '()) (lambda (pair)
		(canonical_column_expr_for_alias inner_default (nth pair 0))))))

(define simple_column_expr? (lambda (expr)
	(match expr
		((symbol get_column) _tblvar _tbl_ignorecase _col _col_ignorecase) true
		((quote get_column) _tblvar _tbl_ignorecase _col _col_ignorecase) true
		_ false)))

(define membership_stage_source_alias? (lambda (stages sources alias)
	(begin
		(define src (source_for_alias sources nil alias false))
		(if (or (nil? src) (not (stage_output_relation? (source_relation src))))
			false
			(begin
				(define stage (stage_by_id stages (stage_output_relation_id (source_relation src))))
				(or
					(equal? (qassoc_get (gs_facts stage) (quote purpose) nil) (quote in_membership))
					(equal? (qassoc_get (gs_facts stage) (quote purpose) nil) (quote in_rhs_nulls))))))))

(define scalar_stage_inner_keys_for_correlations (lambda (inner_default stages sources pairs)
	(map (coalesceNil pairs '()) (lambda (pair)
		(begin
			(define inner_expr (nth pair 0))
			(define domain_expr (nth pair 1))
			(define inner_alias (expr_source_alias inner_expr))
			(if (and
				(simple_column_expr? domain_expr)
				(and (not (nil? inner_alias))
					(membership_stage_source_alias? stages sources inner_alias)))
				domain_expr
				(canonical_column_expr_for_alias inner_default inner_expr)))))))

(define correlation_lookup_keys (lambda (pairs)
	(map (coalesceNil pairs '()) (lambda (pair) (nth pair 1)))))

(define correlation_domain (lambda (pairs)
	(distinct_binding_expressions (correlation_lookup_keys pairs))))

/* Equality decorrelation makes each outer lookup expression equivalent to its
inner key. Rewrite later scalar expressions to that local representative before
they enter a group-stage, so physical lowering never receives a free outer
binding. The structural index hashes the complete root once; each AST node is
then matched without repeated deep comparisons. */
(define decorrelate_expr_with_pairs (lambda (inner_default pairs expr)
	(begin
		(define pair_list (coalesceNil pairs '()))
		(if (empty_list? pair_list)
			expr
			(begin
				(define replacements (correlation_inner_keys inner_default pair_list))
				(define index (make_structural_index (correlation_lookup_keys pair_list) (list expr)))
				(define rewrite (lambda (node)
					(begin
						(define idx (index node))
						(if (nil? idx)
							(match node
								(cons head tail) (cons head (map tail rewrite))
								_ node)
							(nth replacements idx)))))
				(rewrite expr))))))

(define btw2025_cclasses_for_pairs (lambda (pairs)
	(map (coalesceNil pairs '()) (lambda (pair)
		(list (nth pair 0) (nth pair 1))))))

(define btw2025_repr_for_pairs (lambda (inner_default pairs)
	(map (coalesceNil pairs '()) (lambda (pair)
		(list
			(nth pair 1)
			(canonical_column_expr_for_alias inner_default (nth pair 0)))))))

(define make_btw2025_unnesting_info (lambda (handle parent ancestors outer_refs domain accessing accessing_after_simple cclasses repr)
	(list
		(quote btw2025-unnesting-info)
		handle
		parent
		(coalesceNil ancestors '())
		(coalesceNil outer_refs '())
		(coalesceNil domain '())
		(coalesceNil accessing '())
		(coalesceNil accessing_after_simple '())
		(coalesceNil cclasses '())
		(coalesceNil repr '()))))

(define btw2025_info_handle (lambda (info) (nth info 1)))
(define btw2025_info_parent (lambda (info) (nth info 2)))
(define btw2025_info_ancestors (lambda (info) (nth info 3)))
(define btw2025_info_accessing (lambda (info) (nth info 6)))
(define btw2025_info_accessing_after_simple (lambda (info) (nth info 7)))
(define group_keys_for_correlations (lambda (inner_default pairs explicit_group_keys)
	(begin
		(define corr_keys (correlation_inner_keys inner_default pairs))
		(if (and (empty_list? corr_keys) (empty_list? explicit_group_keys))
			'(1)
			(reduce explicit_group_keys (lambda (acc key)
				(if (not (nil? (group_key_expr_index acc key)))
					acc
					(merge acc (list key))))
				corr_keys)))))

(define source_join_correlation_pairs (lambda (inner_default inner_sources outer_sources sources pair_fn)
	(merge
		(map
			(coalesceNil sources '())
			(lambda (src)
				(filter
					(map
						(split_and_terms (coalesceNil (source_join_expr src) true))
						(lambda (term)
							(pair_fn inner_default inner_sources outer_sources term)))
					(lambda (pair)
						(not (nil? pair)))))))))

(define source_without_outer_join_terms (lambda (inner_default inner_sources outer_sources src)
	(begin
		(define terms (split_and_terms (coalesceNil (source_join_expr src) true)))
		(define local_terms (filter terms (lambda (term)
			(nil? (exists_correlation_pair inner_default inner_sources outer_sources term)))))
		(list
			(source_alias src)
			(source_schema src)
			(source_relation src)
			(source_outer? src)
			(combine_where_terms local_terms true) (source_declarations src)))))

(define sources_without_outer_join_terms (lambda (inner_default inner_sources outer_sources sources)
	(map (coalesceNil sources '()) (lambda (src)
		(source_without_outer_join_terms inner_default inner_sources outer_sources src)))))

/* Eliminating D chooses one local representative per outer key. Other
correlations to that same outer key remain equalities between local sources;
dropping them would turn a dependent lookup into a Cartesian product. Keep
these predicates at their original WHERE or source-ON boundary. */
(define local_correlation_term (lambda (inner_default pairs pair term)
	(if (nil? pair) term
		(begin
			(define representative (reduce pairs (lambda (found candidate)
				(if (equal? (cadr candidate) (cadr pair)) (car candidate) found)) nil))
			(if (or (nil? representative)
				(equal? (canonical_column_expr_for_alias inner_default (car pair))
					(canonical_column_expr_for_alias inner_default representative)))
				nil
				(decorrelate_expr_with_pairs inner_default pairs term))))))

/* Compute the Neumann dependent-join inputs once. EXISTS, IN and scalar
builders differ in result semantics, not in how they partition correlated and
local predicates. Keeping this analysis central prevents the six builders from
drifting on source-join pairs or residual outer references. */
(define analyze_query_correlations (lambda (inner outer_sources pair_fn extra_pairs include_source_pairs)
	(begin
		(define inner_sources (qb_sources inner))
		(define inner_src (if (empty_list? inner_sources) nil (car inner_sources)))
		(define inner_default (if (nil? inner_src) nil (source_alias inner_src)))
		(define terms (split_and_terms (coalesceNil (qb_where inner) true)))
		(define term_pairs (filter (map terms (lambda (term)
			(pair_fn inner_default inner_sources outer_sources term)))
			(lambda (pair) (not (nil? pair)))))
		/* ON selects matches at a nullable boundary; it does not select the
		preserved D rows. All consumers share the same existing boundary proof
		before turning source equalities into mandatory lookup coordinates. */
		(define source_pairs_admitted (and include_source_pairs
			(correlation_source_pairs_admitted? inner)))
		(define source_pair_fn (lambda (inner_default inner_sources outer_sources term)
			(if (and source_pairs_admitted
				(exists_correlation_pair inner_default inner_sources outer_sources term))
				(pair_fn inner_default inner_sources outer_sources term) nil)))
		(define source_pairs (if source_pairs_admitted
			(source_join_correlation_pairs inner_default inner_sources outer_sources inner_sources source_pair_fn)
			'()))
		(define range_bounds (filter (map terms (lambda (term)
			(range_correlation_bound_using inner_default inner_sources outer_sources term)))
			(lambda (bound) (and (not (nil? bound))
				(range_bound_has_preparable_outer_source?
					bound inner_sources outer_sources)))))
		(define range_domains (range_correlation_domains range_bounds))
		/* Grouping, ordering and attached operator domains consume caller
		coordinates even when the visible projection does not read them. */
		(define input_domain_refs (merge_unique (list
			(btw2025_terms_outer_column_refs
				(merge (list (qb_group inner) (map (qb_order inner) car)
					(merge (map (filter (qb_stages inner) group_stage?) gs_domain))))
				inner_sources (filter outer_sources (lambda (source)
					(not (contains? (source_aliases inner_sources) (source_alias source))))))
			(merge (map inner_sources (lambda (source)
				(btw2025_relation_outer_column_refs (source_relation source) outer_sources)))))))
		(define input_domain_pairs (map input_domain_refs (lambda (ref) (list ref ref))))
		(define raw_lookup_pairs (domain_correlation_pairs
			(merge (list term_pairs source_pairs input_domain_pairs (coalesceNil extra_pairs '())))))
		/* A synthetic session-domain pair whose value already cuts a range axis
		is not also a point key. Keep real equality correlations even when they
		happen to reuse that outer expression for another inner column. */
		(define range_lookup_pairs (filter raw_lookup_pairs (lambda (pair)
			(not (and (equal? (car pair) (cadr pair))
				(reduce range_domains (lambda (matched domain)
					(or matched
						(and (not (range_domain_unbounded_from? domain))
							(equal? (cadr pair) (range_domain_from domain)))
						(and (not (range_domain_unbounded_to? domain))
							(equal? (cadr pair) (range_domain_to domain))))) false))))))
		(define lookup_pairs raw_lookup_pairs)
		(define local_terms (filter (map terms (lambda (term)
			(local_correlation_term inner_default lookup_pairs
				(pair_fn inner_default inner_sources outer_sources term) term)))
			(lambda (term) (not (nil? term)))))
		(define local_sources (map inner_sources (lambda (src)
			(list (source_alias src) (source_schema src) (source_relation src) (source_outer? src)
				(combine_where_terms
					(filter (map (split_and_terms (coalesceNil (source_join_expr src) true)) (lambda (term)
						(local_correlation_term inner_default lookup_pairs
							(source_pair_fn inner_default inner_sources outer_sources term) term)))
						(lambda (term) (not (nil? term)))) true) (source_declarations src)))))
		(define residual_outer_refs (merge_unique (list
			(btw2025_terms_outer_column_refs local_terms inner_sources outer_sources)
			(btw2025_sources_outer_column_refs local_sources inner_sources outer_sources))))
		(define range_invariant_terms (filter local_terms (lambda (term)
			(begin
				(define bound (range_correlation_bound_using
					inner_default inner_sources outer_sources term))
				(or (nil? bound)
					(not (range_domain_consumes_bound? range_domains bound)))))))
		/* Residual predicates are functions of their caller coordinates as well
		as inner rows. Range cuts remove only the consumed bound; caller reads
		remaining in the invariant identify independent point partitions. */
		(define range_residual_refs (btw2025_terms_outer_column_refs
			range_invariant_terms inner_sources outer_sources))
		(define range_lookup_pairs (domain_correlation_pairs (merge (list
			range_lookup_pairs
			(map range_residual_refs (lambda (expr) (list expr expr)))))))
		(list
			(list (quote inner_src) inner_src)
			(list (quote inner_sources) inner_sources)
			(list (quote inner_default) inner_default)
			(list (quote lookup_pairs) lookup_pairs)
			(list (quote range_lookup_pairs) range_lookup_pairs)
			(list (quote local_terms) local_terms)
			(list (quote local_sources) local_sources)
			(list (quote residual_outer_refs) residual_outer_refs)
			(list (quote range_domains) range_domains)
			(list (quote range_invariant_terms) range_invariant_terms)))))

(define btw2025_local_where_terms_after_simple (lambda (inner_default inner_sources outer_sources block)
	(filter
		(split_and_terms (coalesceNil (qb_where block) true))
		(lambda (term)
			(nil? (exists_correlation_pair inner_default inner_sources outer_sources term))))))

(define btw2025_accessing_after_simple (lambda (block outer_sources)
	(if (not (query_block? block))
		'()
		(begin
			(define inner_default (if (empty_list? (qb_sources block)) nil (source_alias (car (qb_sources block)))))
			(define inner_sources (qb_sources block))
			/* An inner relation binds its alias locally, including reused generated
			stage outputs. Such references are not residual outer-domain reads. */
			(define outer_aliases (filter (source_aliases outer_sources) (lambda (alias)
				(not (contains? (source_aliases inner_sources) alias)))))
			(define local_terms (btw2025_local_where_terms_after_simple inner_default inner_sources outer_sources block))
			(define local_sources (sources_without_outer_join_terms inner_default inner_sources outer_sources (qb_sources block)))
			(merge_unique (list
				(btw2025_sources_accessing_aliases local_sources outer_aliases)
				(btw2025_fields_accessing_aliases (qb_fields block) outer_aliases)
				(btw2025_fields_accessing_aliases (qb_hidden block) outer_aliases)
				(btw2025_terms_accessing_aliases local_terms outer_aliases)
				(btw2025_expr_accessing_aliases (coalesceNil (qb_having block) true) outer_aliases)
				(btw2025_order_accessing_aliases (qb_order block) outer_aliases)))))))

(define btw2025_stage_facts (lambda (block outer_sources lookup_pairs residual_outer_refs pending_info)
	(begin
		(define inner_default (if (or (not (query_block? block)) (empty_list? (qb_sources block))) nil (source_alias (car (qb_sources block)))))
		(define outer_aliases (filter (source_aliases outer_sources) (lambda (alias)
			(not (contains? (source_aliases (if (query_block? block) (qb_sources block) (quote ()))) alias)))))
		(define accessing (btw2025_query_block_accessing_aliases block outer_sources))
		(define accessing_after_simple (merge_unique (list
			(btw2025_accessing_after_simple block outer_sources)
			(merge (map residual_outer_refs (lambda (expr)
				(btw2025_expr_accessing_aliases expr outer_aliases)))))))
		(define domain (distinct_binding_expressions (merge (list
			(correlation_lookup_keys lookup_pairs)
			residual_outer_refs))))
		(define key_accessing_after_simple (merge_unique (map (correlation_inner_keys inner_default lookup_pairs) (lambda (key)
			(btw2025_expr_accessing_aliases key outer_aliases)))))
		(define residual_accessing_after_simple (merge_unique (list accessing_after_simple key_accessing_after_simple)))
		(define cclasses (btw2025_cclasses_for_pairs lookup_pairs))
		(define repr (btw2025_repr_for_pairs inner_default lookup_pairs))
		(define handle (if (nil? pending_info) nil (btw2025_info_handle pending_info)))
		(define parent (if (nil? pending_info) nil (btw2025_info_parent pending_info)))
		(define ancestors (if (nil? pending_info) '() (btw2025_info_ancestors pending_info)))
		(define info (make_btw2025_unnesting_info handle parent ancestors domain domain accessing residual_accessing_after_simple cclasses repr))
		(list
			(list (quote btw2025_accessing) accessing)
			(list (quote btw2025_input_accessing_after_simple) accessing_after_simple)
			(list (quote btw2025_accessing_after_simple) residual_accessing_after_simple)
			(list (quote btw2025_simple_d_eliminated) (and (not (empty_list? accessing)) (empty_list? residual_accessing_after_simple)))
			(list (quote btw2025_domain) domain)
			(list (quote btw2025_cclasses) cclasses)
			(list (quote btw2025_repr) repr)
			(list (quote btw2025_handle) handle)
			(list (quote btw2025_parent) parent)
			(list (quote btw2025_ancestors) ancestors)
			(list (quote btw2025_info) info)
			(list (quote btw2025_lookup_keys) (merge_unique (list
				(correlation_lookup_keys lookup_pairs)
				residual_outer_refs)))))))

(define exists_stage_alias (lambda (stage_id)
	(concat "__exists_" (fnv_hash stage_id))))

(define stage_source_outer? (lambda (outer_sources)
	(not (empty_list? outer_sources))))

/* A session-variable domain is the stage's own binding, so its rejoin is a
NULL-safe identity even when unset. Genuine row correlations keep SQL equality:
NULL = NULL is UNKNOWN. Window partitions instead request nulls_not_distinct
because their keys identify GROUP BY partitions, including NULL components.
The canonical OR form retains the keyed-lookup proof without changing ordinary
correlation, IN or EXISTS semantics. */
(define stage_binding_comparison (lambda (key_expr domain_value nulls_not_distinct)
	(begin
		(define equality (list (quote equal??) key_expr domain_value))
		(if (or nulls_not_distinct (query_session_read? domain_value))
			(list (quote or) equality
				(list (quote and) (list (quote nil?) key_expr) (list (quote nil?) domain_value)))
			equality))))

(define make_exists_stage_join_condition (lambda (stage_alias key_names outer_domain nulls_not_distinct)
	(combine_where_terms
		(map (produceN (count outer_domain)) (lambda (i)
			(stage_binding_comparison (list (quote get_column) stage_alias false (nth key_names i) false)
				(nth outer_domain i) nulls_not_distinct)))
		true)))

(define make_positive_in_join_condition (lambda (input stage_alias key_names lookup_keys probe match_ag)
	(combine_where_terms
		(list
			(make_exists_stage_join_condition stage_alias key_names lookup_keys false)
			(list (quote not) (list (quote nil?) probe))
			(list (quote >) (membership_count_expr input stage_alias match_ag) 0))
		true)))

/* One aggregate encodes empty=0, nonempty=1, and contains-NULL=2. */
(define in_rhs_state_descriptor (lambda (rhs_expr)
	(list (list (quote if) (list (quote nil?) rhs_expr) 2 1) (quote max) nil)))

(define membership_count_expr (lambda (input stage_alias ag)
	(list (quote coalesceNil)
		(list (quote get_column) stage_alias false (aggregate_col_name_using input ag) false)
		0)))

/* Canonical positive-WHERE membership primitive. Its stage-output source
provides the lookup relation; UNKNOWN and FALSE are intentionally equivalent in
this truth context. Reordering may later replace this semantic primitive with a
physical membership probe. */
(define in_membership_truth_expr (lambda (input probe stage_alias match_ag)
	(list (quote membership_truth) probe stage_alias (aggregate_col_name_using input match_ag))))

(define expand_in_membership_truth_expr (lambda (probe stage_alias count_col)
	(list (quote and)
		(list (quote not) (list (quote nil?) probe))
		(list (quote >)
			(list (quote coalesceNil)
				(list (quote get_column) stage_alias false count_col false)
				0)
			0))))

(define in_membership_expr (lambda (match_input null_input probe match_alias match_ag null_alias rhs_state_ag)
	(begin
		(define match_count (membership_count_expr match_input match_alias match_ag))
		(define rhs_state (membership_count_expr null_input null_alias rhs_state_ag))
		(list (quote if)
			(list (quote nil?) probe)
			(list (quote if) (list (quote >) rhs_state 0) nil false)
			(list (quote if)
				(list (quote >) match_count 0)
				true
				(list (quote if)
					(list (quote equal??) rhs_state 2)
					nil
					false))))))

(define not_in_membership_expr (lambda (match_input null_input probe match_alias match_ag null_alias rhs_state_ag)
	(begin
		(define match_count (membership_count_expr match_input match_alias match_ag))
		(define rhs_state (membership_count_expr null_input null_alias rhs_state_ag))
		(list (quote if)
			(list (quote nil?) probe)
			(list (quote if) (list (quote >) rhs_state 0) nil true)
			(list (quote if)
				(list (quote >) match_count 0)
				false
				(list (quote if)
					(list (quote equal??) rhs_state 2)
					nil
					true))))))

(define scalar_first_probe_expr (lambda (stage col stages)
	(list (quote scalar_first_probe) stage col stages)))

(define scalar_aggregate_probe_expr (lambda (stage col)
	(list (quote scalar_aggregate_probe) stage col)))

(define scalar_cardinality_probe_expr (lambda (stage col)
	(list (quote scalar_cardinality_probe) stage col)))

(define scalar_aggregate_probe_outer_exprs (lambda (stage)
	(merge (list
		(qassoc_get (gs_facts stage) (quote lookup-keys) '())
		/* Query-input aggregates retain range cuts outside their point lookup
		keys. Scan callbacks must bind those columns even if not projected. */
		(merge (map (qassoc_get (gs_facts stage) (quote range-domains) '())
			(lambda (domain) (list (nth domain 2) (nth domain 4)))))
		(if (nil? (qassoc_get (gs_facts stage) (quote stable-aggregate-domain) nil)) '()
			(nth (qassoc_get (gs_facts stage) (quote stable-aggregate-domain) nil) 1))
		(list (coalesceNil (qassoc_get (gs_facts stage) (quote condition) true) true))
		(if (nil? (qassoc_get (gs_facts stage) (quote contribution-domain) nil)) '()
			(cons (nth (qassoc_get (gs_facts stage) (quote contribution-domain) nil) 2)
				(nth (qassoc_get (gs_facts stage) (quote contribution-domain) nil) 4)))))))

/* A self-pair labels an outer binding, including NULL; it is not an SQL
equality predicate between an inner row and its caller. */
(define correlation_binding_identity? (lambda (key value)
	(expression_equal? (canonical_column_expr_for_alias nil key)
		(canonical_column_expr_for_alias nil value))))

(define make_stage_lookup_condition (lambda (stage_alias key_names outer_domain post_condition)
	(combine_where
		(make_exists_stage_join_condition stage_alias key_names outer_domain false)
		post_condition)))

(define source_is_stage_output? (lambda (src)
	(stage_output_relation? (source_relation src))))

(define scalar_source_shape_supported? (lambda (sources)
	(match (coalesceNil sources '())
		(cons base helpers)
		(and (source_is_base_table? base)
			(reduce helpers (lambda (ok src)
				(and ok (source_is_stage_output? src)))
				true))
		_ false)))

/* Type contracts annotate SQL syntax without changing its formula. Inspect
only their enclosed static terminal for row-window proofs; retain the original
AST in query/stage fields for normal frontend typing, conversion and lowering.
This does not fold parameters, casts or executable scalar expressions. */
(define logical_window_literal_value (lambda (expr)
	(match expr
		((symbol sql_type_expr) formula _type _collation) (logical_window_literal_value formula)
		((quote sql_type_expr) formula _type _collation) (logical_window_literal_value formula)
		_ expr)))

(define exists_inner_supported? (lambda (inner)
	(and (query_block? inner)
		(and (not (empty_list? (qb_sources inner)))
			(and (empty_list? (qb_group inner))
				(and (nil? (qb_having inner))
					(and (empty_list? (qb_order inner))
						(and (or (nil? (qb_limit inner)) (equal? (logical_window_literal_value (qb_limit inner)) 1))
							(nil? (qb_offset inner))))))))))

(define grouped_exists_inner_supported? (lambda (inner)
	(and (query_block? inner)
		(and (not (empty_list? (qb_sources inner)))
			(and (not (empty_list? (qb_group inner)))
				(and (empty_list? (qb_order inner))
					(and (nil? (qb_limit inner))
						(nil? (qb_offset inner)))))))))

/* An unused LEFT JOIN changes only multiplicity: every left row survives at
least once, even when the right key is not unique. IN and NOT IN observe the
set of RHS values (including NULL), not their counts. This proof stops at any
LIMIT/OFFSET, aggregate or window boundary. Include complete stage expressions
as consumers so correlated helper domains cannot lose a referenced binding. */
(define prune_membership_left_joins (lambda (inner)
	(if (and (query_block? inner)
		(and (empty_list? (qb_group inner))
			(and (nil? (qb_having inner))
				(and (nil? (qb_limit inner))
					(and (nil? (qb_offset inner))
						(and (not (query_block_has_local_aggregates? inner))
							(not (expr_contains_window? (list (qb_fields inner) (qb_hidden inner))))))))))
		(make_query_block
			(qb_schema inner)
			(prune_unused_left_joins (qb_sources inner)
				(qassoc_get (qb_facts inner) (quote default_alias)
					(source_alias (car (qb_sources inner))))
				(list (qb_fields inner) (qb_where inner) (qb_hidden inner)
					(qb_order inner) (qb_stages inner)) true)
			(qb_fields inner) (qb_where inner) (qb_group inner) (qb_having inner)
			(qb_order inner) (qb_limit inner) (qb_offset inner)
			(qb_hidden inner) (qb_stages inner) (qb_facts inner))
		inner)))

(define grouped_membership_inner_supported? (lambda (inner outer_sources)
	(and (query_block? inner)
		(and (not (empty_list? (qb_sources inner)))
			(and (not (empty_list? (qb_group inner)))
				(and (empty_list? (qb_order inner))
					(and (nil? (qb_limit inner))
						(and (nil? (qb_offset inner))
							(empty_list? (btw2025_query_block_accessing_aliases inner outer_sources))))))))))

/* A single direct column grouped by itself exposes exactly the same set of
values, including NULL, as its input. Keep HAVING and bounded or correlated
groups on the grouped path. The plain membership stage owns three-valued
logic for an empty input, NULL probes and NULL right-hand values. */
(define membership_key_only_group? (lambda (inner outer_sources)
	(and (equal? (count (coalesceNil (qb_group inner) '())) 1)
		(equal? (count (qb_fields inner)) 2)
		(nil? (qb_having inner))
		(direct_column_ref? (query_block_first_expr inner))
		(expression_equal? (query_block_first_expr inner) (car (qb_group inner)))
		(grouped_membership_inner_supported? inner outer_sources))))

(define normalize_membership_query_block (lambda (inner outer_sources)
	(begin
		(define normalized_order (if (and (query_block? inner)
			(and (not (empty_list? (qb_order inner)))
				(and (nil? (qb_limit inner)) (nil? (qb_offset inner)))))
			(make_query_block
				(qb_schema inner)
				(qb_sources inner)
				(qb_fields inner)
				(qb_where inner)
				(qb_group inner)
				(qb_having inner)
				'()
				(qb_limit inner)
				(qb_offset inner)
				(qb_hidden inner)
				(qb_stages inner)
				(qb_facts inner))
			inner))
		/* Duplicate elimination does not change IN/NOT IN membership. Remove the
		duplicate-only group before choosing the plain membership lowering. */
		(prune_membership_left_joins (if (and (query_block? normalized_order)
			(or (qassoc_get (qb_facts normalized_order) (quote select_distinct) false)
				(membership_key_only_group? normalized_order outer_sources)))
			(make_query_block
				(qb_schema normalized_order)
				(qb_sources normalized_order)
				(qb_fields normalized_order)
				(qb_where normalized_order)
				'()
				(qb_having normalized_order)
				(qb_order normalized_order)
				(qb_limit normalized_order)
				(qb_offset normalized_order)
				(qb_hidden normalized_order)
				(qb_stages normalized_order)
				(qb_facts normalized_order))
			normalized_order)))))

(define membership_inner_supported? (lambda (inner)
	(and (query_block? inner)
		(and (not (empty_list? (qb_sources inner)))
			(and (empty_list? (qb_group inner))
				(nil? (qb_having inner)))))))

(define scalar_once_supported? (lambda (inner)
	(and (query_block? inner)
		(and (not (empty_list? (qb_sources inner)))
			(and (or (scalar_source_shape_supported? (qb_sources inner)) (nil? (qb_offset inner)))
				(and (empty_list? (qb_group inner))
					(and (nil? (qb_having inner))
						(and (or (nil? (qb_offset inner)) (not (empty_list? (qb_order inner))))
							(equal? (logical_window_literal_value (qb_limit inner)) 1)))))))))

(define single_row_derived_supported? (lambda (inner)
	(and (query_block? inner)
		(and (not (empty_list? (qb_sources inner)))
			(and (empty_list? (qb_group inner))
				(and (nil? (qb_having inner))
					(and (not (query_block_has_aggregates? inner))
						(and (or (nil? (qb_offset inner)) (not (empty_list? (qb_order inner))))
							(equal? (logical_window_literal_value (qb_limit inner)) 1)))))))))

(define scalar_aggregate_supported? (lambda (inner)
	(and (query_block? inner)
		(and (not (empty_list? (qb_sources inner)))
			(and (empty_list? (qb_order inner))
				(and (or (nil? (qb_limit inner))
					(or (equal? (logical_window_literal_value (qb_limit inner)) 1)
						(and (empty_list? (qb_group inner))
							(query_block_has_aggregates? inner))))
					(or (nil? (qb_offset inner)) (empty_list? (qb_group inner)))))))))

/* An ungrouped aggregate produces at most one row, even on empty input.
Apply the window after aggregation and HAVING. Keep parameter reads in
the caller expression so the same plan can serve different bounds.
A literal one-row window starting at zero preserves the scalar exactly.
Leave it exposed for canonical sharing of equivalent closed aggregates. */
(define scalar_aggregate_output (lambda (inner value)
	(if (and (or (nil? (qb_limit inner)) (equal? (logical_window_literal_value (qb_limit inner)) 1))
		(or (nil? (qb_offset inner)) (equal? (logical_window_literal_value (qb_offset inner)) 0)))
		value
		(list 'if (list 'and
			(if (nil? (qb_limit inner)) true (list '> (qb_limit inner) 0))
			(if (nil? (qb_offset inner)) true (list 'equal? (qb_offset inner) 0)))
			value nil))))

(define scalar_single_supported? (lambda (inner)
	(and (query_block? inner)
		(and (not (empty_list? (qb_sources inner)))
			(and (empty_list? (qb_group inner))
				(and (nil? (qb_having inner))
					(and (empty_list? (qb_order inner))
						(and (nil? (qb_limit inner))
							(nil? (qb_offset inner))))))))))

(define grouped_scalar_top_supported? (lambda (inner outer_sources)
	(and (empty_list? outer_sources)
		(and (query_block? inner)
			(and (scalar_source_shape_supported? (qb_sources inner))
				(and (not (empty_list? (qb_group inner)))
					(and (nil? (qb_having inner))
						(and (not (empty_list? (qb_order inner)))
							(and (equal? (logical_window_literal_value (qb_limit inner)) 1)
								(nil? (qb_offset inner)))))))))))

(define scalar_once_reduce_first (lambda ()
	(list (quote lambda)
		(list (quote a) (quote b))
		(list (quote if) (list (quote nil?) (quote a)) (quote b) (quote a)))))

(define scalar_query_probe_empty (quote __scalar_query_probe_empty))
(define scalar_query_probe_reduce_first (lambda ()
	(list (quote lambda)
		(list (quote a) (quote b))
		(list (quote if)
			(list (quote and)
				(list (quote symbol?) (quote a))
				(list (quote equal?) (quote a) (list (quote quote) scalar_query_probe_empty)))
			(quote b)
			(quote a)))))

/* Scalar cardinality is a common relational fact. Frontends map its typed
failure to their own diagnostics. Accept the finite old reducer spelling when
reading persisted derived programs; runtime classification never guesses from
message text. Both spellings preserve the same cardinality proof. */
(define scalar_cardinality_failure_expr (lambda ()
	(list 'quote (cardinality_failure "scalar subselect returned more than one row"))))
(define scalar_cardinality_failure_expr? (lambda (expression)
	(or (equal? expression "scalar subselect returned more than one row")
		(match expression
			((symbol quote) value) (expression_equal? (failure_value value)
				(list "cardinality-error" "scalar subselect returned more than one row"))
			_ false))))

(define scalar_query_probe_reduce_cardinality (lambda ()
	(begin
		(define unset (list (quote quote) scalar_query_probe_empty))
		(list (quote lambda)
			(list (quote a) (quote b))
			(list (quote if)
				(list (quote and)
					(list (quote symbol?) (quote a))
					(list (quote equal?) (quote a) unset))
				(quote b)
				(list (quote error) (scalar_cardinality_failure_expr)))))))

(define scalar_first_payload (lambda (order_key value)
	(list order_key value)))

(define scalar_once_ordered_payload? (lambda (ag)
	(match ag
		'(((symbol scalar_first_payload) _order_expr _value_expr) _reduce _neutral) true
		'(((quote scalar_first_payload) _order_expr _value_expr) _reduce _neutral) true
		_ false)))

(define scalar_once_value_expr (lambda (input stage_alias ag)
	(begin
		(define stored (list (quote get_column) stage_alias false (aggregate_col_name_using input ag) false))
		(if (scalar_once_ordered_payload? ag)
			(list (quote if)
				(list (quote or)
					(list (quote nil?) stored)
					(list (quote nil?) (list (quote car) stored)))
				nil
				(list (quote cadr) stored))
			stored))))

(define scalar_single_value_expr (lambda (input stage_alias value_ag count_ag)
	(begin
		(define count_expr (list (quote coalesceNil)
			(list (quote get_column) stage_alias false (aggregate_col_name_using input count_ag) false)
			0))
		(define value_expr (list (quote get_column) stage_alias false (aggregate_col_name_using input value_ag) false))
		(list (quote if)
			(list (quote >) count_expr 1)
			(list (quote error) (scalar_cardinality_failure_expr))
			value_expr))))

(define scalar_single_aggregates (lambda (value_expr)
	(list
		(scalar_once_descriptor value_expr '() nil)
		aggregate_count_descriptor)))

/* A scalar projection over at most one row need not execute inside the scan.
Read its one raw input column and apply a NULL-propagating calculation to the
scalar result afterwards. This is a general materialization rule: every
physical scan can expose the narrower raw-column boundary, while a complete
indexed leaf may lower that boundary further to scan_lookup. Expressions such
as COALESCE are intentionally excluded because a missing row and a matching
row containing NULL must remain distinguishable for non-strict functions. */
(define scalar_projection_input_columns (lambda (alias expr)
	(match expr
		((symbol get_column) tblvar _tbl_ignorecase _col _col_ignorecase)
		(if (or (nil? tblvar) (equal? tblvar alias)) (list expr) '())
		((quote get_column) tblvar tbl_ignorecase col col_ignorecase)
		(scalar_projection_input_columns alias
			(list (quote get_column) tblvar tbl_ignorecase col col_ignorecase))
		(cons _head tail) (merge_unique (map tail (lambda (item)
			(scalar_projection_input_columns alias item))))
		_ '())))

(define scalar_projection_null_propagating_operator? (lambda (head)
	(begin
		(define name (string head))
		(or (contains? (list json_extract json_unquote json_type
			json_depth json_length json_keys) head)
			(contains? '("+" "-" "*" "/" "sql_div" "mod"
				"json_extract" "json_unquote" "json_type"
				"json_depth" "json_length" "json_keys") name)))))

(define scalar_projection_null_propagating? (lambda (alias expr)
	(match expr
		((symbol get_column) tblvar _tbl_ignorecase _col _col_ignorecase)
		(or (nil? tblvar) (equal? tblvar alias))
		((quote get_column) tblvar tbl_ignorecase col col_ignorecase)
		(scalar_projection_null_propagating? alias
			(list (quote get_column) tblvar tbl_ignorecase col col_ignorecase))
		(cons head tail) (and
			(scalar_projection_null_propagating_operator? head)
			(reduce tail (lambda (valid item)
				(if (empty_list? (scalar_projection_input_columns alias item))
					valid
					(and valid (scalar_projection_null_propagating? alias item)))) true))
		_ false)))

/* A projection depending only on the outer row is evaluated in that row's
scope, after the scalar stage has proved that an inner row exists. A stored 1
keeps a missing row distinct from a matching row whose outer value is NULL. */
(define scalar_projection_outer_only? (lambda (inner_sources outer_sources expr)
	(and (expr_refs_sources? nil outer_sources expr)
		(not (expr_refs_sources? nil inner_sources expr)))))

(define scalar_projection_lifted_input (lambda (alias local_sources expr)
	(begin
		(define inputs (scalar_projection_input_columns alias expr))
		/* Other local stage outputs belong to the scalar's input scope too.
		Lifting only the raw column would leave those operands in the caller
		without their relational producers. Keep that complete value inside. */
		(define other_sources (filter local_sources (lambda (src)
			(not (equal? (source_alias src) alias)))))
		(if (and (single_source? inputs)
			(not (expr_refs_any_alias? alias (source_aliases other_sources) expr))
			(scalar_projection_null_propagating? alias expr))
			(car inputs)
			nil))))

(define replace_scalar_projection_input (lambda (alias input replacement expr)
	(match expr
		((symbol get_column) tblvar _tbl_ignorecase _col _col_ignorecase)
		(if (and (or (nil? tblvar) (equal? tblvar alias)) (equal? expr input))
			replacement expr)
		((quote get_column) tblvar tbl_ignorecase col col_ignorecase)
		(replace_scalar_projection_input alias input replacement
			(list (quote get_column) tblvar tbl_ignorecase col col_ignorecase))
		(cons head tail) (cons head (map tail (lambda (item)
			(replace_scalar_projection_input alias input replacement item))))
		_ expr)))

(define expr_refs_stage_output_alias? (lambda (expr)
	(match expr
		((symbol get_column) tblvar _tbl_ignorecase _col _col_ignorecase)
		(and (string? tblvar) (strlike tblvar "__exists_%"))
		((quote get_column) tblvar _tbl_ignorecase _col _col_ignorecase)
		(and (string? tblvar) (strlike tblvar "__exists_%"))
		(cons _head tail) (reduce tail (lambda (found item)
			(or found (expr_refs_stage_output_alias? item)))
			false)
		_ false)))

(define expr_refs_one_of_aliases? (lambda (expr aliases)
	(match expr
		((symbol membership_truth) probe stage_alias _count_col)
		(or (contains? aliases stage_alias) (expr_refs_one_of_aliases? probe aliases))
		((quote membership_truth) probe stage_alias _count_col)
		(or (contains? aliases stage_alias) (expr_refs_one_of_aliases? probe aliases))
		((symbol get_column) tblvar _tbl_ignorecase _col _col_ignorecase) (contains? aliases tblvar)
		((quote get_column) tblvar _tbl_ignorecase _col _col_ignorecase) (contains? aliases tblvar)
		(cons _head tail) (reduce tail (lambda (found item)
			(or found (expr_refs_one_of_aliases? item aliases)))
			false)
		_ false)))

(define scalar_first_query_stage_output_key? (lambda (stage)
	(and (query_block? (gs_input stage))
		(reduce (gs_keys stage) (lambda (found key)
			(or found (expr_refs_stage_output_alias? key)))
			false))))

/* A merged projected FIRST tuple has the same bounded input as each original
scalar value. Only the original first/NIL descriptors qualify; this is a caller
contract, never a proof that a residual producer is globally closed. */
(define scalar_first_merged_projection_contract? (lambda (stage)
	(if (not (group_stage? stage)) false (begin
		(define aggregates (gs_aggregates stage))
		(and (scalar_value_stage? stage)
			(expression_equal? (qassoc_get (gs_facts stage) 'partition_limit nil) 1)
			(expression_equal? (qassoc_get (gs_facts stage) 'on_overflow nil) 'ignore)
			(query_block? (gs_input stage))
			(> (count aggregates) 1)
			(not (empty_list? (qassoc_get (gs_facts stage) 'lookup-keys '())))
			(reduce aggregates (lambda (valid aggregate)
				(and valid (list? aggregate) (equal? (count aggregate) 3)
					(expression_equal? (nth aggregate 1) (scalar_once_reduce_first))
					(nil? (nth aggregate 2))
					(not (scalar_once_ordered_payload? aggregate)))) true)
			(not (expr_refs_stage_output_alias? (nth (car aggregates) 0)))
			(not (scalar_first_query_stage_output_key? stage)))))))

(define scalar_first_probe_stage_with_accessing? (lambda (stage accessing_key allow_residual)
	(if (not (group_stage? stage))
		false
		(begin
			(define facts (gs_facts stage))
			(define lookup_keys (qassoc_get facts (quote lookup-keys) '()))
			/* A moving range is a caller domain even without point correlations.
			Its implicit unit key is removed by the existing range probe lowerer. */
			/* A unit FIRST has no caller coordinate to invent. Admit it only
			through the complete-binding contract, never the old physical shortcut:
			the ordinary supported/bindings owners must prove actual lexical closure. */
			(define unit_binding_contract (and allow_residual
				(empty_list? lookup_keys) (empty_list? (gs_domain stage))
				(or (empty_list? (gs_keys stage)) (expression_equal? (gs_keys stage) '(1)))
				(equal? (coalesceNil (gs_having stage) true) true)
				(empty_list? (gs_output stage)) (empty_list? (gs_order stage))
				(nil? (gs_limit stage)) (nil? (gs_offset stage))
				(equal? (count (gs_aggregates stage)) 1)
				(equal? (count (car (gs_aggregates stage))) 3)
				(equal? (nth (car (gs_aggregates stage)) 1) (scalar_once_reduce_first))
				(nil? (nth (car (gs_aggregates stage)) 2))
				(not (scalar_once_ordered_payload? (car (gs_aggregates stage))))))
			(define range_without_point_keys (and (empty_list? lookup_keys)
				(not (empty_list? (qassoc_get facts 'range-domains '())))
				(or (empty_list? (gs_keys stage)) (expression_equal? (gs_keys stage) '(1)))))
			(define residual_accessing
				(qassoc_get facts accessing_key
					(qassoc_get facts (quote btw2025_accessing_after_simple) '())))
			(and (scalar_value_stage? stage)
				(and (equal? (qassoc_get facts (quote partition_limit) nil) 1)
					(and (equal? (qassoc_get facts (quote on_overflow) nil) (quote ignore))
						(and (or (not (empty_list? lookup_keys)) range_without_point_keys unit_binding_contract)
							(and (or allow_residual (empty_list? residual_accessing))
								/* Scope admission validates dependency resolution. Alias
								spelling cannot determine whether a key is bindable. */
								(and (or range_without_point_keys unit_binding_contract (equal? (count lookup_keys) (count (gs_keys stage))))
									(or
										(source_is_base_table? (gs_input stage))
										(and (query_block? (gs_input stage))
											(or
												(expr_refs_stage_output_alias? (nth (car (gs_aggregates stage)) 0))
												(scalar_first_query_stage_output_key? stage)))
										(or (and (equal? (count (gs_aggregates stage)) 1)
											(and (equal? (nth (car (gs_aggregates stage)) 1) (scalar_once_reduce_first))
												(not (scalar_once_ordered_payload? (car (gs_aggregates stage))))))
											(and allow_residual (scalar_first_merged_projection_contract? stage))))))))))))))

(define scalar_first_probe_stage? (lambda (stage)
	(scalar_first_probe_stage_with_accessing? stage (quote btw2025_accessing_after_simple) false)))

(define scalar_first_range_probe_stage? (lambda (stage)
	(and (not (empty_list? (qassoc_get (gs_facts stage) (quote range-domains) '())))
		(scalar_first_probe_stage_with_accessing? stage (quote range-accessing-after-simple) false))))

/* Shape and closed-input admission are distinct. Physical lowering may bind
the complete caller tuple before entering the same bounded native operator. */
(define scalar_first_probe_contract? (lambda (stage)
	(scalar_first_probe_stage_with_accessing? stage 'btw2025_accessing_after_simple true)))

(define scalar_first_physical_probe_stage? (lambda (stage)
	(or (scalar_first_probe_stage? stage) (scalar_first_range_probe_stage? stage))))

/* A fully keyed reduction can answer one aggregate independently of its SQL
consumer. Post-group projection, ordering and partition windows need their own
row producer and cannot be skipped by a direct aggregate fold. */
(define keyed_group_fold_shape? (lambda (stage)
	(and (empty_list? (gs_output stage)) (empty_list? (gs_order stage))
		(nil? (gs_limit stage)) (nil? (gs_offset stage))
		(nil? (qassoc_get (gs_facts stage) 'partition_limit nil))
		(equal? (coalesceNil (qassoc_get (gs_facts stage) 'partition_offset nil) 0) 0)
		(empty_list? (qassoc_get (gs_facts stage) 'partition_order '()))
		/* Probe restrictions cannot cross a bounded input's row selection. */
		(or (not (query_block? (gs_input stage)))
			(and (nil? (qb_limit (gs_input stage))) (nil? (qb_offset (gs_input stage))))))))

(define scalar_aggregate_probe_stage? (lambda (stage)
	(if (scoped_relational_program_stage? stage) true
		(if (not (group_stage? stage))
			false
			(begin
				(define lookup_keys (qassoc_get (gs_facts stage) (quote lookup-keys) '()))
				(define range_domains (qassoc_get (gs_facts stage) (quote range-domains) '()))
				(define keys (if (empty_list? lookup_keys) '() (gs_keys stage)))
				(if (not (empty_list? range_domains))
					(and (equal? (qassoc_get (gs_facts stage) (quote null_semantics) nil) (quote aggregate))
						(and (equal? (stage_result_max_rows_per_partition stage) 1)
							(and (equal? (count keys) (count lookup_keys))
								(and (equal? (coalesceNil (gs_having stage) true) true)
									(or (source_is_base_table? (gs_input stage))
										/* Query inputs retain their complete range predicate and
										nested aggregate sources. The existing query-probe lowerer
										binds the caller domain before native dataset reduction;
										it never narrows this input to a base range-cache source. */
										(query_block? (gs_input stage))
										(not (nil? (qassoc_get (gs_facts stage) (quote contribution-domain) nil)))
										(not (nil? (qassoc_get (gs_facts stage) (quote invariant-property-cover) nil)))
										(and (not (qassoc_get (gs_facts stage) (quote aggregate-payload-dependency) false))
											(not (nil? (qassoc_get (gs_facts stage) (quote stable-aggregate-domain) nil)))))))))
					(and (or (equal? (qassoc_get (gs_facts stage) 'null_semantics nil) 'aggregate)
						(and (not (empty_list? lookup_keys)) (keyed_group_fold_shape? stage)))
						(and (equal? (stage_result_max_rows_per_partition stage) 1)
							(and (equal? (count keys) (count lookup_keys))
								(and (or
									(not (empty_list? lookup_keys))
									(and (empty_list? (gs_domain stage))
										(not (stage_has_residual_outer_refs? stage))))
									(and (equal? (coalesceNil (gs_having stage) true) true)
										(or (source_is_base_table? (gs_input stage))
											(query_block? (gs_input stage))))))))))))))

(define scalar_cardinality_probe_contract? (lambda (stage)
	(if (not (group_stage? stage))
		false
		(begin
			(define lookup_keys (qassoc_get (gs_facts stage) (quote lookup-keys) '()))
			(define ags (gs_aggregates stage))
			(and (scalar_value_stage? stage)
				(and (equal? (qassoc_get (gs_facts stage) (quote partition_limit) nil) 2)
					(and (equal? (qassoc_get (gs_facts stage) (quote on_overflow) nil) (quote error))
						(and (not (empty_list? lookup_keys))
							(and (equal? (count (gs_keys stage)) (count lookup_keys))
								(and (equal? (coalesceNil (gs_having stage) true) true)
									(and (or (source_is_base_table? (gs_input stage))
										(query_block? (gs_input stage)))
										(and (equal? (count ags) 2)
											(equal? (nth ags 1) aggregate_count_descriptor)))))))))))))

/* The closed-input classifier remains independent of the physical capability
that explicitly binds a complete caller tuple before entering its scan. */

(define scalar_cardinality_probe_stage? (lambda (stage)
	(if (not (scalar_cardinality_probe_contract? stage)) false
		(empty_list? (qassoc_get (gs_facts stage)
			(if (query_block? (gs_input stage)) 'btw2025_input_accessing_after_simple 'btw2025_accessing_after_simple)
			(qassoc_get (gs_facts stage) 'btw2025_accessing_after_simple '()))))))

/* Scalar row bounds belong to the decorrelated LEFT JOIN helper. Physical
lowering consumes this contract instead of reconstructing scalar semantics from
the original SQL shape after join reorder and stage rewrites. */

(define stage_partition_by (lambda (stage)
	(qassoc_get (gs_facts stage) (quote partition_by) '())))

(define stage_partition_order (lambda (stage)
	(qassoc_get (gs_facts stage) (quote partition_order) '())))

(define stage_partition_offset (lambda (stage)
	(qassoc_get (gs_facts stage) (quote partition_offset) 0)))

(define stage_partition_limit (lambda (stage)
	(begin
		(define facts (gs_facts stage))
		(define partition_by (stage_partition_by stage))
		(define partition_order (stage_partition_order stage))
		(define partition_offset (stage_partition_offset stage))
		(define max_rows (qassoc_get facts (quote partition_limit) nil))
		(define on_overflow (qassoc_get facts (quote on_overflow) nil))
		(if (and (list? partition_by)
			(and (list? partition_order)
				(and (number? partition_offset)
					(and (>= partition_offset 0)
						(and (number? max_rows)
							(and (> max_rows 0)
								(or (equal? on_overflow (quote ignore)) (equal? on_overflow (quote error)))))))))
			max_rows
			(neumann_fail "build_queryplan" "bounded relation is missing a valid partition limit contract")))))

(define presence_probe_stage? (lambda (stage)
	(and (group_stage? stage)
		(and (equal? (qassoc_get (gs_facts stage) (quote null_semantics) nil) (quote exists))
			(and (not (and (query_block? (gs_input stage))
				(empty_list? (qb_sources (gs_input stage)))))
				(and (equal? (qassoc_get (gs_facts stage) (quote presence_only) false) true)
					(equal? (coalesceNil (gs_having stage) true) true)))))))

(define stage_has_residual_outer_refs? (lambda (stage)
	(not (empty_list? (qassoc_get (gs_facts stage) (quote btw2025_accessing_after_simple) '())))))

/* Cardinality is a relational property, independent of why a stage was
introduced. partition_by and partition_order describe a window over the
stage's local input relation. domain and lookup-keys describe the later join
edge to the outer relation; outer expressions must never become partition
columns. A value of one means every local partition contributes at most one
output tuple. */
(define stage_result_max_rows_per_partition (lambda (stage)
	(if (group_stage? stage)
		(qassoc_get (gs_facts stage) (quote result_max_rows_per_partition) nil)
		nil)))

(define scalar_value_stage? (lambda (stage)
	(and (group_stage? stage)
		(and (equal? (qassoc_get (gs_facts stage) (quote null_semantics) nil) (quote scalar))
			(equal? (stage_result_max_rows_per_partition stage) 1)))))

(define stage_keys_are_input_local? (lambda (stage)
	(begin
		(define alias (group_stage_input_alias stage))
		(reduce (gs_keys stage) (lambda (ok key)
			(and ok (expr_only_refs_alias? alias alias key)))
			true))))

(define scalar_or_presence_probe_stage? (lambda (stage)
	(or (scalar_first_probe_stage? stage) (presence_probe_stage? stage))))

/* graph is the assoc built by stage_dependency_graph (logical_stage_key ->
list of direct-dependency stages); a stage with no entry has none. */
(define stage_direct_deps (lambda (graph stage)
	(if (has_assoc? graph (logical_stage_key stage)) (graph (logical_stage_key stage)) '())))

(define boolean_expr_comparison_head? (lambda (head)
	(reduce (list
		(quote equal??) (symbol "equal??")
		(quote equal?) (symbol "equal?")
		(quote <) (symbol "<")
		(quote >) (symbol ">")
		(quote <=) (symbol "<=")
		(quote >=) (symbol ">=")
		(quote nil?) (symbol "nil?"))
		(lambda (found candidate) (or found (equal? head candidate)))
		false)))

/* CASE is encoded as (if condition result ... else). Conditions determine
which branch wins; only the result slots determine whether its value is
boolean-shaped. A missing ELSE is the implicit nullable boolean result. */
(define boolean_case_results_shaped? (lambda (graph stage items)
	(if (empty_list? items)
		true
		(if (empty_list? (cdr items))
			(boolean_typed_expr_shaped? graph stage (car items))
			(and (boolean_typed_expr_shaped? graph stage (nth items 1))
				(boolean_case_results_shaped? graph stage (cdr (cdr items))))))))

(define stage_dependency_for_output_alias (lambda (graph stage alias)
	(begin
		(define src (source_for_alias (stage_value_sources stage) nil alias false))
		(define target_id (if (and (not (nil? src))
			(stage_output_relation? (source_relation src)))
			(stage_output_relation_id (source_relation src))
			nil))
		(define indexed (if (nil? target_id)
			nil
			(reduce (stage_direct_deps graph stage) (lambda (found dep)
				(if (or (not (nil? found)) (not (equal? target_id (gs_id dep)))) found dep))
				nil)))
		(if (not (nil? indexed))
			indexed
			(reduce (stage_direct_deps graph stage) (lambda (found dep)
				(if (not (nil? found))
					found
					(if (or (and (not (nil? target_id)) (equal? target_id (gs_id dep)))
						(equal? alias (exists_stage_alias (gs_id dep))))
						dep
						nil)))
				nil)))))

(define stage_value_sources (lambda (stage)
	(if (query_block? (gs_input stage))
		(qb_sources (gs_input stage))
		(if (source_is_base_table? (gs_input stage))
			(list (gs_input stage))
			'()))))

(define source_boolean_column? (lambda (src col)
	(if (not (source_is_base_table? src))
		false
		(begin
			(define info (find (source_columns src)
				(lambda (candidate) (equal?? (candidate "Field") col)) nil))
			(define raw_type (toLower
				(if (nil? info) "" (coalesceNil (info "RawType") ""))))
			(or (equal? raw_type "bool") (equal? raw_type "boolean"))))))

(define stage_base_boolean_column? (lambda (stage tblvar col)
	(begin
		(define src (source_for_alias (stage_value_sources stage) nil tblvar false))
		(and (not (nil? src)) (source_boolean_column? src col)))))

(define boolean_stage_dependency_leaf? (lambda (graph stage expr)
	(match expr
		((symbol get_column) tblvar _ignorecase col _col_ignorecase) (begin
			(define dep (stage_dependency_for_output_alias graph stage tblvar))
			(if (nil? dep)
				(stage_base_boolean_column? stage tblvar col)
				(stage_boolean_shaped? graph dep col)))
		((quote get_column) tblvar _ignorecase col _col_ignorecase)
		(boolean_stage_dependency_leaf? graph stage
			(list (symbol "get_column") tblvar false col false))
		_ false)))

/* Recognize boolean values structurally, independent of the SQL spelling
which produced them. Nested stage-output columns remain conservative leaves:
their generated alias selects the exact direct dependency and their column
selects that dependency's exact aggregate. Base-table leaves use the declared
column type instead of borrowing a sibling dependency's shape. */
(define boolean_typed_expr_shaped? (lambda (graph stage expr)
	(if (or (equal?? expr true) (equal?? expr false))
		true
		(if (presence_bool_stage_output_expr? expr)
			true
			(match expr
				(cons head tail)
				(if (or (equal? head (quote and))
					(or (equal? head (symbol "and"))
						(or (equal? head (quote or)) (equal? head (symbol "or")))))
					(reduce tail (lambda (shaped item)
						(and shaped (boolean_typed_expr_shaped? graph stage item)))
						true)
					(if (or (equal? head (quote not))
						(or (equal? head (symbol "not"))
							(or (equal? head (quote sql_not)) (equal? head (symbol "sql_not")))))
						(and (equal? (count tail) 1)
							(boolean_typed_expr_shaped? graph stage (car tail)))
						(if (or (equal? head (quote if)) (equal? head (symbol "if")))
							(boolean_case_results_shaped? graph stage tail)
							(if (or (equal? head (quote coalesceNil)) (equal? head (symbol "coalesceNil")))
								(and (equal? (count tail) 2)
									(and (or (equal?? (nth tail 1) false) (equal?? (nth tail 1) true))
										(boolean_typed_expr_shaped? graph stage (car tail))))
								(if (boolean_expr_comparison_head? head)
									true
									(boolean_stage_dependency_leaf? graph stage expr))))))
				_ false)))))

/* Whether stage's own realized value is boolean-shaped, considering both the
count>0 encoding (presence_probe_stage? itself, or a passthrough of one) and a
plain/coalesced passthrough of another boolean-shaped nested stage --
recursively, so a chain of "just forwards the inner stage's boolean" wrappers
(exactly what COALESCE-wrapped nested EXISTS chains compile into) is still
recognized as boolean many levels down, not just at the first one.

requested_col picks which of stage's (possibly several) aggregates to inspect
at the top of the recursion, matching scalar_first_probe_aggregate's lookup;
nil deliberately selects the stage's primary aggregate for callers which
validate the stage as a whole rather than a particular output column. */
(define stage_boolean_shaped? (lambda (graph stage requested_col)
	(or (presence_probe_stage? stage)
		(begin
			(define ag (if (nil? requested_col)
				(if (empty_list? (gs_aggregates stage)) nil (car (gs_aggregates stage)))
				(scalar_first_probe_aggregate stage requested_col)))
			(and (not (nil? ag))
				(begin
					(define value_expr (car (scalar_first_probe_parts ag)))
					(boolean_typed_expr_shaped? graph stage value_expr)))))))

(define driver_membership_boolean_passthrough? (lambda (graph stage expr)
	(if (presence_bool_stage_output_expr? expr)
		true
		(match expr
			((symbol coalesceNil) inner default)
			(and (or (equal?? default false) (equal?? default true))
				(driver_membership_boolean_passthrough? graph stage inner))
			((quote coalesceNil) inner default)
			(driver_membership_boolean_passthrough? graph stage
				(list (symbol "coalesceNil") inner default))
			((symbol get_column) tblvar _ignorecase col _col_ignorecase) (begin
				(define dep (stage_dependency_for_output_alias graph stage tblvar))
				(and (not (nil? dep))
					(driver_membership_stage_boolean_shaped? graph dep col)))
			((quote get_column) tblvar _ignorecase col _col_ignorecase)
			(driver_membership_boolean_passthrough? graph stage
				(list (symbol "get_column") tblvar false col false))
			_ false))))

/* Driver-membership RecSets have a separate, deliberately conservative
consumer whose value-embedding fallback is not valid for every join shape.
Keep its historic passthrough-only proof while scalar probe lowering uses the
general recursive boolean proof above. */
(define driver_membership_stage_boolean_shaped? (lambda (graph stage requested_col)
	(or (presence_probe_stage? stage)
		(begin
			(define ag (if (nil? requested_col)
				(if (empty_list? (gs_aggregates stage)) nil (car (gs_aggregates stage)))
				(scalar_first_probe_aggregate stage requested_col)))
			(and (not (nil? ag))
				(begin
					(define value_expr (car (scalar_first_probe_parts ag)))
					(driver_membership_boolean_passthrough?
						graph stage value_expr)))))))

(define scalar_once_descriptor (lambda (value_expr order_items offset_value)
	(if (empty_list? order_items)
		(list value_expr (scalar_once_reduce_first) nil)
		(begin
			(define order_exprs (map order_items (lambda (item)
				(match item
					'(order_expr _dir) order_expr
					_ (neumann_fail "untangle_query" "malformed scalar once_limit ORDER BY")))))
			(define dirs (map order_items (lambda (item)
				(match item
					'(_order_expr dir) dir
					_ (neumann_fail "untangle_query" "malformed scalar once_limit ORDER BY")))))
			(list
				(list (quote scalar_order_value) value_expr order_exprs dirs (coalesceNil offset_value 0))
				(scalar_once_reduce_first)
				nil)))))

(define order_item_exprs (lambda (order_items)
	(map (coalesceNil order_items '()) (lambda (item)
		(match item
			'(expr _dir) expr
			_ true)))))

(define make_grouped_scalar_top_rewrite (lambda (inner subquery)
	(begin
		(define inner_src (car (qb_sources inner)))
		(define inner_default (source_alias inner_src))
		(define visible_ags (stage_aggregates_for_fields (qb_fields inner)))
		(define order_ags (dedupe_aggregates_by_col
			(merge (map (order_item_exprs (qb_order inner)) extract_aggregates))))
		(define ags (dedupe_aggregates_by_col
			(merge (list visible_ags order_ags (list aggregate_count_descriptor)))))
		(define session_keys (query_expr_session_reads inner))
		(define explicit_keys (map (coalesceNil (qb_group inner) '()) (lambda (expr)
			(canonical_column_expr_for_alias inner_default expr))))
		(define keys (group_keys_with_session_bindings explicit_keys session_keys))
		(define stage_id (concat "scalar-group-top:" (stable_structural_hash (list subquery keys ags (qb_order inner)) true)))
		(define stage (make_group_stage
			stage_id
			inner_src
			session_keys
			keys
			ags
			nil
			(qb_fields inner)
			(qb_order inner)
			1
			nil
			(list
				(list (quote condition) (coalesceNil (qb_where inner) true))
				(list (quote domain) session_keys)
				(list (quote lookup-keys) session_keys)
				(list (quote preserve_empty_domain) false)
				(list (quote null_semantics) (quote scalar))
				(list (quote partition_by) keys)
				(list (quote result_max_rows_per_partition) 1))))
		(list
			(list (quote grouped_scalar_top) stage)
			(list stage)
			'()))))

(define make_plain_exists_stage_rewrite (lambda (inner args)
	(begin
		(define outer_sources (nth args 0))
		(define subquery (nth args 1))
		(define pending_info (if (>= (count args) 3) (nth args 2) nil))
		(if (not (exists_inner_supported? inner))
			(neumann_fail "untangle_query" "EXISTS group-stage(D) currently supports one plain inner query-block")
			true)
		(define analysis (analyze_query_correlations inner outer_sources
			presence_correlation_pair (presence_session_domain_pairs inner) true))
		(define inner_src (qassoc_get analysis (quote inner_src) nil))
		(define inner_default (qassoc_get analysis (quote inner_default) nil))
		(define lookup_pairs (qassoc_get analysis (quote lookup_pairs) '()))
		(define local_terms (qassoc_get analysis (quote local_terms) '()))
		(define local_sources (qassoc_get analysis (quote local_sources) '()))
		(define residual_outer_refs (qassoc_get analysis (quote residual_outer_refs) '()))
		(define keys (if (and (empty_list? lookup_pairs) (empty_list? residual_outer_refs))
			'(1)
			(merge (list
				(correlation_inner_keys inner_default lookup_pairs)
				residual_outer_refs))))
		(define outer_domain (merge_unique (list
			(correlation_domain lookup_pairs)
			residual_outer_refs)))
		/* Each correlation binding needs its own key slot, even when two
		inner expressions or two outer expressions are equal. Independent
		deduplication would lose an equality or misalign the probe vector. */
		(define lookup_keys (merge (list
			(correlation_lookup_keys lookup_pairs)
			residual_outer_refs)))
		(define condition (combine_where_terms local_terms true))
		(define stage_input (if (and (single_source? (qb_sources inner)) (source_is_base_table? inner_src) (empty_list? (qb_stages inner)))
			inner_src
			(make_query_block
				(qb_schema inner)
				local_sources
				'()
				condition
				'() nil '() nil nil
				'()
				(qb_stages inner)
				(qb_facts inner))))
		(define stage_condition (if (query_block? stage_input) true condition))
		(define stage_id (concat "exists:" (stable_structural_hash (list subquery keys outer_domain condition) false)))
		(define stage (make_group_stage
			stage_id
			stage_input
			outer_domain
			keys
			(list aggregate_count_descriptor)
			nil
			'()
			'()
			nil nil
			(merge (list
				(list
					(list (quote condition) stage_condition)
					(list (quote purpose) (quote exists))
					(list (quote presence_only) true)
					(list (quote max_needed_per_domain) 1)
					(list (quote partition_limit) 1)
					(list (quote on_overflow) (quote ignore))
					(list (quote partition_by) outer_domain)
					(list (quote partition_order) '())
					(list (quote partition_offset) 0)
					(list (quote result_max_rows_per_partition) 1)
					(list (quote domain) outer_domain)
					(list (quote lookup-keys) lookup_keys)
					(list (quote preserve_empty_domain) (not (empty_list? outer_domain)))
					(list (quote null_semantics) (quote exists)))
				(btw2025_stage_facts inner outer_sources lookup_pairs residual_outer_refs pending_info)))))
		(define stage_alias (exists_stage_alias stage_id))
		(define key_names (group_key_cols keys))
		(define source (list
			stage_alias
			(group_stage_schema stage)
			(make_stage_output_relation stage_id)
			(stage_source_outer? outer_sources)
			/* An already bound outer helper may be absent. Its NULL
			coordinates still name this caller. Actual inner-to-outer
			equalities retain their SQL NULL rejection. */
			(make_stage_binding_join_condition stage_alias key_names keys lookup_keys) nil))
		(define count_col (aggregate_col_name aggregate_count_descriptor))
		(list
			(list (quote >)
				(list (quote coalesceNil)
					(list (quote get_column) stage_alias false count_col false)
					0)
				0)
			(list stage)
			(list source)))))

(define make_grouped_exists_stage_rewrite (lambda (inner args)
	(begin
		(define outer_sources (nth args 0))
		(define subquery (nth args 1))
		(define pending_info (if (>= (count args) 3) (nth args 2) nil))
		(if (not (grouped_exists_inner_supported? inner))
			(neumann_fail "untangle_query" "grouped EXISTS requires an unordered, unlimited query-block")
			true)
		(define analysis (analyze_query_correlations inner outer_sources
			presence_correlation_pair (presence_session_domain_pairs inner) true))
		(define inner_default (qassoc_get analysis (quote inner_default) nil))
		(define lookup_pairs (qassoc_get analysis (quote lookup_pairs) '()))
		(define local_terms (qassoc_get analysis (quote local_terms) '()))
		(define local_sources (qassoc_get analysis (quote local_sources) '()))
		(define explicit_keys (map (qb_group inner) (lambda (expr)
			(canonical_column_expr_for_alias inner_default expr))))
		(define keys (group_keys_for_correlations inner_default lookup_pairs explicit_keys))
		(define outer_domain (correlation_domain lookup_pairs))
		(define lookup_keys (correlation_lookup_keys lookup_pairs))
		(define condition (combine_where_terms local_terms true))
		(define ags (dedupe_aggregates_by_col (merge
			(list (extract_aggregates (coalesceNil (qb_having inner) true))
				(list aggregate_count_descriptor)))))
		(define stage_input (make_query_block
			(qb_schema inner)
			local_sources
			'()
			condition
			'() nil '() nil nil
			'()
			(qb_stages inner)
			(qb_facts inner)))
		(define stage_id (concat "exists-group:" (stable_structural_hash
			(list subquery keys outer_domain condition (qb_having inner)) false)))
		(define stage (make_group_stage
			stage_id
			stage_input
			outer_domain
			keys
			ags
			(qb_having inner)
			'()
			'()
			nil nil
			(merge (list
				(list
					(list (quote condition) true)
					(list (quote purpose) (quote exists))
					(list (quote presence_only) true)
					(list (quote max_needed_per_domain) 1)
					(list (quote partition_limit) 1)
					(list (quote on_overflow) (quote ignore))
					(list (quote partition_by) outer_domain)
					(list (quote partition_order) '())
					(list (quote partition_offset) 0)
					(list (quote result_max_rows_per_partition) 1)
					(list (quote domain) outer_domain)
					(list (quote lookup-keys) lookup_keys)
					(list (quote preserve_empty_domain) (not (empty_list? outer_domain)))
					(list (quote null_semantics) (quote exists)))
				(btw2025_stage_facts inner outer_sources lookup_pairs '() pending_info)))))
		(define stage_alias (exists_stage_alias stage_id))
		(define key_names (group_key_cols keys))
		(define having_expr (replace_group_expr
			(gs_input stage) inner_default stage_alias keys key_names stage (coalesceNil (qb_having inner) true)))
		(define source (list
			stage_alias
			(group_stage_schema stage)
			(make_stage_output_relation stage_id)
			(stage_source_outer? outer_sources)
			(make_stage_lookup_condition stage_alias key_names lookup_keys having_expr) nil))
		(define count_col (aggregate_col_name aggregate_count_descriptor))
		(list
			(list (quote >)
				(list (quote coalesceNil)
					(list (quote get_column) stage_alias false count_col false)
					0)
				0)
			(list stage)
			(list source)))))

/* A nonaggregating order and proven positive cap cannot change emptiness.
Keep every offset and dynamic/zero cap with its original owner. Inspect the
original order scope: an aggregate appearing only there changes cardinality,
whereas an aggregate inside a scalar subquery belongs to that other query. */
(define exists_positive_window_without_offset? (lambda (inner)
	(and (nil? (qb_offset inner))
		(or (nil? (qb_limit inner))
			(and (number? (logical_window_literal_value (qb_limit inner))) (>= (logical_window_literal_value (qb_limit inner)) 1))))))
(define exists_order_has_local_aggregates? (lambda (block)
	(reduce (coalesceNil (qb_order block) '()) (lambda (found item)
		(or found (expr_has_local_aggregates? (car item)))) false)))
(define exists_query_has_window? (lambda (block)
	(reduce (merge (list (qb_fields block) (qb_hidden block)
		(map (coalesceNil (qb_order block) '()) car))) (lambda (found expr)
			(or found (expr_contains_window? expr))) false)))
/* An aggregate projection already owns completed group rows. Additional
aggregate ORDER BY expressions cannot change their presence; an aggregate
appearing only in ORDER BY must retain its cardinality effect. Original names
are validated before this presence-only rewrite. */
(define exists_query_presence_input (lambda (inner original)
	(begin
		(define original (if (query_block? original) original inner))
		(if (and (query_block? inner) (exists_positive_window_without_offset? inner)
			(or (not (exists_order_has_local_aggregates? original))
				(query_block_has_local_aggregates? original))
			(not (exists_query_has_window? original)))
			(begin
				(define candidate (make_query_block (qb_schema inner) (qb_sources inner)
					(qb_fields inner) (qb_where inner) (qb_group inner) (qb_having inner)
					'() nil (qb_offset inner) (qb_hidden inner) (qb_stages inner) (qb_facts inner)))
				(if (exists_inner_supported? candidate) candidate inner))
			inner))))

/* After binding, an empty cap admits no row. For an ordered offset,
one surviving row proves presence. Use the existing per-partition scalar
window with a non-NULL witness rather than testing a nullable SQL value.
Replacing the projection cannot cross a grouping or duplicate boundary. */
(define make_exists_stage_rewrite (lambda (inner args) (begin
	(define inner (exists_query_presence_input inner (nth args 1)))
	(define cap (logical_window_literal_value (qb_limit inner)))
	(define skip (logical_window_literal_value (qb_offset inner)))
	/* A global aggregate produces at most one row, even with HAVING.
	An aggregate in a nested SELECT or OVER does not give that bound. */
	(if (or (and (int? cap) (equal? cap 0))
		(and (int? skip) (> skip 0) (empty_list? (qb_group inner))
			(query_block_has_local_aggregates? inner) (not (exists_query_has_window? inner))))
		(list false '() '())
		(and (not (nil? (qb_offset inner))) (int? cap) (> cap 0)
			(not (empty_list? (qb_order inner))) (scalar_source_shape_supported? (qb_sources inner))
			(empty_list? (qb_group inner)) (nil? (qb_having inner))
			(not (qassoc_get (qb_facts inner) 'select_distinct false))
			(not (query_block_has_local_aggregates? inner)) (not (exists_order_has_local_aggregates? inner))
			(not (exists_query_has_window? inner)))
		(begin
			(define window (make_query_block (qb_schema inner) (qb_sources inner)
				(list "present" 1) (qb_where inner) '() nil (qb_order inner)
				1 (qb_offset inner) (qb_hidden inner) (qb_stages inner) (qb_facts inner)))
			(define witness (make_scalar_once_stage_rewrite window args))
			(list (list 'not (list 'nil? (car witness))) (cadr witness) (nth witness 2)))
		(empty_list? (qb_group inner))
		(make_plain_exists_stage_rewrite inner args)
		/* A closed grouped producer may have many surviving rows. Expose one
		presence value to the caller, never the individual group counts. */
		(and (grouped_exists_inner_supported? inner)
			(not (nil? (qb_having inner)))
			(not (exists_query_has_window? inner))
			(empty_list? (qb_stages inner))
			(in_union_candidate_scope_closed? inner '() (if (>= (count args) 3) (nth args 2) nil))
			(not (query_requires_fresh_invocation? inner (lambda (_id) nil) false)))
		(begin
			(define rows (make_scalar_aggregate_stage_rewrite_using inner args true))
			(define count_query (make_query_block (qb_schema rows) (qb_sources rows)
				(list "present" (cons 'aggregate aggregate_count_descriptor))
				(qb_where rows) '() nil '() nil nil '() (qb_stages rows) (qb_facts rows)))
			(define witness (make_scalar_aggregate_stage_rewrite count_query
				(list (car args) count_query nil)))
			(list (list '> (car witness) 0) (cadr witness) (nth witness 2)))
		(make_grouped_exists_stage_rewrite inner args)))))

(define combine_exists_union_results (lambda (results)
	(begin
		(define items (coalesceNil results '()))
		(if (empty_list? items)
			(list false '() '())
			(list
				(cons (quote or) (map items (lambda (item) (nth item 0))))
				(merge (map items (lambda (item) (nth item 1))))
				(merge (map items (lambda (item) (nth item 2)))))))))

(define exists_union_branch_stage (lambda (result)
	(match (nth result 1)
		'(stage) (if (and (group_stage? stage)
			(equal? (qassoc_get (gs_facts stage) (quote purpose) nil) (quote exists)))
			stage
			nil)
		_ nil)))

(define exists_union_stage_contract (lambda (stage)
	(if (nil? stage)
		nil
		(begin
			(define keys (gs_keys stage))
			(define input (gs_input stage))
			(define lookup_keys (qassoc_get (gs_facts stage) (quote lookup-keys) '()))
			(if (or (not (equal? (count keys) 1))
				(or (not (equal? (count lookup_keys) 1))
					(or (not (if (query_block? input)
						(scalar_source_shape_supported? (qb_sources input))
						(source_is_base_table? input)))
						(or (stage_has_residual_outer_refs? stage)
							(not (stage_keys_are_input_local? stage))))))
				nil
				(list
					1
					(gs_domain stage)
					lookup_keys
					(qassoc_get (gs_facts stage) (quote null_semantics) nil)
					(qassoc_get (gs_facts stage) (quote partition_by) '())
					(stage_result_max_rows_per_partition stage)))))))

(define exists_union_results_compatible? (lambda (results)
	(match (coalesceNil results '())
		(cons first rest) (begin
			(define first_contract (exists_union_stage_contract (exists_union_branch_stage first)))
			(and (not (nil? first_contract))
				(reduce rest (lambda (compatible result)
					(and compatible
						(equal? first_contract
							(exists_union_stage_contract (exists_union_branch_stage result)))))
					true)))
		_ false)))

(define exists_union_candidate_fields (lambda (keys)
	(merge (mapIndex keys (lambda (i key)
		(list (concat "k" (string i)) key))))))

(define exists_union_candidate_branch (lambda (stage)
	(begin
		(define input (gs_input stage))
		(define condition (coalesceNil (qassoc_get (gs_facts stage) (quote condition) true) true))
		(define fields (exists_union_candidate_fields (gs_keys stage)))
		(if (query_block? input)
			(make_query_block
				(qb_schema input)
				(qb_sources input)
				fields
				(combine_where (qb_where input) condition)
				'() nil '() nil nil '()
				(qb_stages input)
				(qb_facts input))
			(make_query_block
				(source_schema input)
				(list input)
				fields
				condition
				'() nil '() nil nil '() '() '())))))

(define make_combined_exists_union_stage_rewrite (lambda (inner results args)
	(begin
		(define first_stage (exists_union_branch_stage (car results)))
		(define outer_sources (nth args 0))
		(define lookup_keys (qassoc_get (gs_facts first_stage) (quote lookup-keys) '()))
		(define outer_domain (gs_domain first_stage))
		/* The UNION subtree can contain many already-decorrelated stages. Hash its
		serialization once and reuse the compact identity below; serializing that
		large immutable tree twice made canonicalization scale with an avoidable
		second full traversal. */
		(define inner_hash (stable_structural_hash inner true))
		(define candidate_alias (concat "__exists_union_" inner_hash))
		(define union_input (make_union_block
			(union_mode inner)
			(map results (lambda (result)
				(exists_union_candidate_branch (exists_union_branch_stage result))))
			'() nil nil
			(list
				(list (quote purpose) (quote exists_candidate_union))
				(list (quote alias) candidate_alias))))
		(define keys (mapIndex (gs_keys first_stage) (lambda (i _key)
			(list (quote get_column) candidate_alias false (concat "k" (string i)) false))))
		(define stage_id (concat "exists-union:"
			(stable_structural_hash (list inner_hash outer_domain lookup_keys) true)))
		(define stage (make_group_stage
			stage_id
			union_input
			outer_domain
			keys
			(list aggregate_count_descriptor)
			nil '() '() nil nil
			(list
				(list (quote condition) true)
				(list (quote purpose) (quote exists))
				(list (quote presence_only) true)
				(list (quote max_needed_per_domain) 1)
				(list (quote partition_limit) 1)
				(list (quote on_overflow) (quote ignore))
				(list (quote partition_by) outer_domain)
				(list (quote partition_order) '())
				(list (quote partition_offset) 0)
				(list (quote result_max_rows_per_partition) 1)
				(list (quote domain) outer_domain)
				(list (quote lookup-keys) lookup_keys)
				(list (quote preserve_empty_domain) (not (empty_list? outer_domain)))
				(list (quote null_semantics) (quote exists)))))
		(define stage_alias (exists_stage_alias stage_id))
		(define source (list
			stage_alias
			(group_stage_schema stage)
			(make_stage_output_relation stage_id)
			(stage_source_outer? outer_sources)
			(make_exists_stage_join_condition stage_alias (group_key_cols keys) lookup_keys false) nil))
		(list
			(list (quote >)
				(list (quote coalesceNil)
					(list (quote get_column) stage_alias false
						(aggregate_col_name aggregate_count_descriptor) false)
					0)
				0)
			(list stage)
			(list source)))))

/* EXISTS consumes presence only: a proven positive literal cap without
OFFSET cannot change whether a UNION emits a row. Keep zero, dynamic limits
and every OFFSET outside this normalization; their cardinality matters.
Binding/type validation precedes this logical owner. Branch windows remain
untouched and UNION ALL/DISTINCT retain their ordinary branch semantics. */
(define exists_union_presence_input (lambda (inner)
	(if (and (union_block? inner) (nil? (union_offset inner))
		(or (nil? (union_limit inner))
			(and (number? (union_limit inner)) (> (union_limit inner) 0))))
		(make_union_block (union_mode inner) (union_branches inner) '() nil nil (union_facts inner))
		inner)))

(define make_exists_union_stage_rewrite (lambda (original_inner args)
	(begin
		(define inner (exists_union_presence_input original_inner))
		(if (not (union_block? inner))
			(neumann_fail "untangle_query" "EXISTS UNION lowering expects union-block")
			(if (or (not (empty_list? (union_order inner)))
				(or (not (nil? (union_limit inner))) (not (nil? (union_offset inner)))))
				(neumann_fail "untangle_query" "EXISTS over UNION currently supports plain unordered branches")
				(begin
					(define results (map (union_branches inner) (lambda (branch)
						(if (and (query_block_no_from? branch) (empty_list? (qb_stages branch)))
							/* A scalar SELECT contributes its one row exactly when its
							WHERE is true; projected NULL still establishes presence. */
							(list (zero_domain_exists_truth branch) '() '())
							(make_exists_stage_rewrite branch (list
								(nth args 0)
								branch
								(if (>= (count args) 3) (nth args 2) nil)))))))
					(if (and (equal? (union_mode inner) (quote all))
						(exists_union_results_compatible? results))
						(make_combined_exists_union_stage_rewrite inner results args)
						(combine_exists_union_results results))))))))

/* Canonicalization is the only layer that should know IN was written over a
UNION. In positive WHERE truth context, each branch becomes one membership
alternative and the result is a flat n-ary OR. This gives naive lowering the
short-circuit behavior of OR(EXISTS ...) while exposing one application of the
general RecSet algebra documented in INVARIANTS.md:

T_R(p OR q) = T_R(p) union T_R(q).

The useful invariant is the general algebra and its proof obligations, not an
IN/UNION special-case identity. A later optimizer may associate, distribute,
factor, project, or fuse RecSet formulas and cost the equivalent plans without
recovering the original SQL spelling. This particular canonicalizer merely
makes the membership branches visible to that common machinery. NOT IN and
scalar/CASE consumers stay on the 3VL path and cannot use complement laws
without separately proving two-valued semantics. */
(define combine_in_union_results (lambda (results negate)
	(begin
		(define items (coalesceNil results '()))
		(if (empty_list? items)
			(list false '() '())
			(list
				(if (single_source? items)
					(nth (car items) 0)
					(cons (if negate (quote and) (quote or))
						(map items (lambda (item) (nth item 0)))))
				(merge_unique (map items (lambda (item) (nth item 1))))
				(merge_unique (map items (lambda (item) (nth item 2)))))))))

(define make_in_union_stage_rewrite (lambda (probe inner args)
	(if (not (union_block? inner))
		(neumann_fail "untangle_query" "IN UNION lowering expects union-block")
		(if (or (not (empty_list? (union_order inner)))
			(or (not (nil? (union_limit inner))) (not (nil? (union_offset inner)))))
			(neumann_fail "untangle_query" "IN over UNION currently supports plain unordered branches")
			(if (not (in_union_single_column? inner))
				(neumann_fail "untangle_query" "IN UNION subquery branches must expose exactly one column")
				(begin
					(define where_mode (if (>= (count args) 4) (nth args 3) false))
					(define truth_mode (string? where_mode))
					(define negate (if (>= (count args) 3) (nth args 2) false))
					(define pending_info (if (>= (count args) 5) (nth args 4) nil))
					/* The canonical truth path shares the candidate's closure proof.
					Inspect branch shape only after that proof, and only for truth. */
					(if (and (not negate)
						(in_union_candidate_supported? inner (nth args 0) (query_expr_session_reads inner) pending_info)
						(or (not truth_mode) (not (in_union_simple_truth_branches? inner))))
						(make_in_union_candidate_stage_rewrite probe inner args)
						(begin
							/* The UNION alternatives own one WHERE disjunction. Making
							each branch a mandatory semijoin would require every branch
							to match, turning that disjunction into an intersection.
							Expose each branch's truth through its nullable helper, then
							let the completed OR select rows. Scalar and NOT IN callers
							retain their full three-valued membership contracts. */
							(define branch_args (if (and (not negate) where_mode
								(not (single_source? (union_branches inner))))
								(list (nth args 0) (nth args 1) false "truth" pending_info)
								args))
							(combine_in_union_results
								(map (union_branches inner) (lambda (branch)
									(make_in_stage_rewrite probe branch branch_args)))
								negate)))))))))

(define in_union_single_column? (lambda (inner)
	(reduce (union_branches inner) (lambda (ok branch)
		(and ok
			(and (query_block? branch)
				(equal? (count (qb_fields branch)) 2))))
		true)))

/* Collect free SQL columns against the producer's own lexical scopes, not a
possibly incomplete caller catalog. Nested sources shadow enclosing producers;
retained group stages publish their free inputs through D. Quoted values and
compile-only fact catalogs are not executable column reads. */
(define logical_relation_free_column_refs (lambda (relation) (begin
	(define bound (lambda (reference scopes)
		(match scopes
			(cons sources outer) (begin
				(define alias (nth reference 1))
				(define owner (if (nil? alias)
					(find sources (lambda (source)
						(not (nil? (binding_column_name (binding_source_columns source)
							(nth reference 3) (nth reference 4))))) nil)
					(source_for_alias sources nil alias (nth reference 2))))
				(or (not (nil? owner)) (bound reference outer)))
			_ false)))
	(define visit (lambda (node scopes)
		(match node
			((symbol get_column) _alias _alias_ci _column _column_ci)
			(if (bound node scopes) '() (list node))
			((quote get_column) alias alias_ci column column_ci)
			(visit (list 'get_column alias alias_ci column column_ci) scopes)
			((symbol membership_truth) probe owner column)
			(visit (list probe (list 'get_column owner false column false)) scopes)
			((quote membership_truth) probe owner column)
			(visit (list 'membership_truth probe owner column) scopes)
			((symbol quote) _datum) '()
			((symbol query-block) _database sources fields condition grouping having ordering limit offset hidden stages _facts)
			(begin
				(define visible (cons sources scopes))
				(merge (list
					(visit (merge (list (extract_assoc fields (lambda (_title expr) expr))
						(extract_assoc hidden (lambda (_title expr) expr))
						(list condition having limit offset) grouping (map ordering car))) visible)
					(merge (map sources (lambda (source)
						(merge (list (visit (source_join_expr source) visible)
							(visit (source_relation source) visible))))))
					(merge (map stages (lambda (stage) (visit stage visible)))))))
			((symbol union-block) _mode branches _ordering limit offset _facts)
			/* UNION ORDER has only its bound output namespace; ordinary SQL
			binding rejects caller columns there. Windows remain semantic data. */
			(merge (list (merge (map branches (lambda (branch) (visit branch scopes))))
				(visit (list limit offset) scopes)))
			((symbol group-stage) _id _input domain _keys _aggregates _having _output _order _limit _offset _facts)
			(visit domain scopes)
			((symbol literal-rows) _columns _rows) '()
			((symbol parameter-rows) _columns rows _mode) (visit rows scopes)
			((symbol table-function) producer arguments _columns)
			(visit (list producer arguments) scopes)
			(cons head tail)
			(if (or (orc_stage? node) (window_stage? node))
				(begin
					(define source (os_source node))
					(define visible (cons (list source) scopes))
					(merge (list (visit (source_relation source) visible)
						/* Sorting and partitioning are normally bound column names,
						but they still belong to the semantic input contract. Window
						facts also retain the executable pre-filter and offset. */
						(visit (list (source_join_expr source) (os_sortcols node)
							(os_sortdirs node) (os_partitioncount node) (os_mapcols node)
							(os_mapfn node) (os_reducefn node) (os_reduceinit node)
							(os_facts node)) visible))))
				(merge (cons (visit head scopes) (map tail (lambda (item) (visit item scopes))))))
			_ '())))
	(visit relation '()))))

/* Candidate producers may bind session inputs through explicit D coordinates.
Actual free caller columns and unresolved ancestor provenance remain forbidden;
every executable session read must be represented in the published domain. */
(define in_union_candidate_scope_closed? (lambda (inner domain pending_info)
	(and (or (nil? pending_info)
		(and (empty_list? (btw2025_info_accessing pending_info))
			(empty_list? (btw2025_info_accessing_after_simple pending_info))))
		(reduce (query_expr_session_reads inner) (lambda (closed read)
			(and closed (reduce domain (lambda (found key)
				(or found (expression_equal? read key))) false))) true)
		(empty_list? (logical_relation_free_column_refs inner)))))

(define in_union_candidate_supported? (lambda (inner outer_sources domain pending_info)
	(and (union_block? inner)
		(or (equal? (union_mode inner) (quote all))
			(or (equal? (union_mode inner) (quote distinct))
				(equal? (union_mode inner) (quote union_distinct))))
		(in_union_candidate_scope_closed? inner domain pending_info)
		(reduce (union_branches inner) (lambda (ok branch)
			(and ok
				(and (exists_inner_supported? branch)
					(and (equal? (count (qb_fields branch)) 2)
						(empty_list? (btw2025_query_block_accessing_aliases branch outer_sources))))))
			true))))

(define in_union_simple_truth_branches? (lambda (inner)
	(reduce (union_branches inner) (lambda (ok branch)
		(and ok
			(and (single_source? (qb_sources branch))
				(and (source_is_base_table? (car (qb_sources branch)))
					(empty_list? (qb_stages branch))))))
		true)))

(define make_in_union_candidate_branch (lambda (branch)
	(begin
		(define inner_src (car (qb_sources branch)))
		(define inner_default (source_alias inner_src))
		(define rhs_expr (canonical_column_expr_for_alias inner_default (query_block_first_expr branch)))
		(make_query_block
			(qb_schema branch)
			(qb_sources branch)
			(list "v" rhs_expr)
			(qb_where branch)
			'() nil '() nil nil
			'()
			(qb_stages branch)
			(qb_facts branch)))))

(define make_in_union_candidate_stage_rewrite (lambda (probe inner args)
	(begin
		(define where_mode (if (>= (count args) 4) (nth args 3) false))
		/* One candidate output edge serves both positive filters and scalar
		value consumers. WHERE truth stays explicit until logical membership
		normalization can prove whether that shared edge may be consumed. */
		(define truth_membership (or (string? where_mode) (equal? where_mode true)))
		(define semijoin_where (and (not truth_membership) where_mode))
		(define candidate_hash (stable_structural_hash (list probe inner) false))
		(define candidate_alias (concat "__in_candidate_" candidate_hash))
		(define union_input (make_union_block
			(union_mode inner)
			(map (union_branches inner) make_in_union_candidate_branch)
			'() nil nil
			(list
				(list (quote purpose) (quote in_candidate_union))
				(list (quote alias) candidate_alias))))
		(define candidate_key (list (quote get_column) candidate_alias false "v" false))
		(define domain (query_expr_session_reads union_input))
		(define keys (cons candidate_key domain))
		(define lookup_keys (cons probe domain))
		(define stage_id (concat "in-candidate:" candidate_hash))
		(define stage (make_group_stage
			stage_id
			union_input
			domain
			keys
			(list aggregate_count_descriptor)
			nil
			'()
			'()
			nil nil
			(list
				(list (quote condition) true)
				(list (quote purpose) (quote in_candidate))
				(list (quote candidate) true)
				(list (quote domain) domain)
				(list (quote lookup-keys) lookup_keys)
				(list (quote preserve_empty_domain) false)
				(list (quote null_semantics) (quote in))
				(list (quote partition_by) keys)
				(list (quote result_max_rows_per_partition) 1))))
		(define stage_alias (exists_stage_alias stage_id))
		(define key_names (group_key_cols keys))
		(define source (list
			stage_alias
			(group_stage_schema stage)
			(make_stage_output_relation stage_id)
			(or truth_membership (not semijoin_where))
			(combine_where_terms (list
				(make_exists_stage_join_condition stage_alias (list (car key_names)) (list probe) false)
				(make_stage_binding_join_condition stage_alias (cdr key_names) domain domain)
				(if semijoin_where
					(list (quote and) (list (quote not) (list (quote nil?) probe))
						(list (quote >) (membership_count_expr (gs_input stage) stage_alias aggregate_count_descriptor) 0))
					true)) true) nil))
		(if semijoin_where
			(list true (list stage) (list source))
			(if truth_membership
				(list
					(in_membership_truth_expr (gs_input stage) probe stage_alias aggregate_count_descriptor)
					(list stage)
					(list source))
				(begin
					/* Only a scalar consumer distinguishes FALSE from UNKNOWN.
					Build its RHS null summary over the same rewritten input. */
					(define null_keys (if (empty_list? domain) '(1) domain))
					(define null_stage_id (concat "in-candidate-null:" (stable_structural_hash inner false)))
					(define null_ag (in_rhs_state_descriptor candidate_key))
					(define null_stage (make_group_stage
						null_stage_id
						union_input
						domain
						null_keys
						(list null_ag)
						nil
						'()
						'()
						nil nil
						(list
							(list (quote condition) true)
							(list (quote purpose) (quote in_candidate_rhs_nulls))
							(list (quote candidate) true)
							(list (quote domain) domain)
							(list (quote lookup-keys) domain)
							(list (quote preserve_empty_domain) false)
							(list (quote null_semantics) (quote in))
							(list (quote partition_by) null_keys)
							(list (quote result_max_rows_per_partition) 1))))
					(define null_stage_alias (exists_stage_alias null_stage_id))
					(define null_source (list
						null_stage_alias
						(group_stage_schema null_stage)
						(make_stage_output_relation null_stage_id)
						true
						(make_stage_binding_join_condition null_stage_alias
							(group_key_cols null_keys) null_keys domain) nil))
					(list
						(in_membership_expr (gs_input stage) (gs_input null_stage)
							probe stage_alias aggregate_count_descriptor null_stage_alias null_ag)
						(list stage null_stage)
						(list source null_source))))))))

/* Only mandatory INNER edges admit source-ON equality substitution. Under a
nullable/full boundary ON selects matching rows, rather than the preserved
producer domain, so those predicates retain their complete caller binding. */
(define correlation_scopes_unrestricted? (lambda (block)
	(and (empty_list? (qassoc_get (qb_facts block) 'full_join_scopes '()))
		(empty_list? (qassoc_get (qb_facts block) 'nullable_join_scopes '()))
		(empty_list? (qassoc_get (qb_facts block) 'join_operand_scopes '())))))

(define correlation_source_pairs_admitted? (lambda (block)
	(and (reduce (qb_sources block) (lambda (mandatory source)
		(and mandatory (not (source_outer? source)))) true)
		(correlation_scopes_unrestricted? block))))

/* A self coordinate labels D, including NULL. A substituted inner expression
still represents the original SQL equality and must keep its NULL rejection. */
(define make_stage_binding_join_condition (lambda (alias names keys values)
	(combine_where_terms (map (produceN (count values)) (lambda (index)
		(make_exists_stage_join_condition alias (list (nth names index))
			(list (nth values index))
			(correlation_binding_identity? (nth keys index) (nth values index))))) true)))

(define make_plain_in_stage_rewrite (lambda (probe inner args)
	(begin
		(define outer_sources (nth args 0))
		(define negate (if (>= (count args) 3) (nth args 2) false))
		(define where_mode (if (>= (count args) 4) (nth args 3) false))
		(define truth_membership (and (not negate) (string? where_mode)))
		(define semijoin_where (and (not negate) (and (not (string? where_mode)) where_mode)))
		(define pending_info (if (>= (count args) 5) (nth args 4) nil))
		(define membership_inner (normalize_membership_query_block inner outer_sources))
		(if (not (membership_inner_supported? membership_inner))
			(neumann_fail "untangle_query" "IN group-stage(D) requires an ungrouped membership query-block")
			true)
		(if (not (equal? (count (qb_fields membership_inner)) 2))
			(neumann_fail "untangle_query" "IN subquery must expose exactly one column")
			true)
		(define analysis (analyze_query_correlations membership_inner outer_sources
			exists_correlation_pair (session_domain_pairs membership_inner)
			(correlation_source_pairs_admitted? membership_inner)))
		(define inner_src (qassoc_get analysis (quote inner_src) nil))
		(define inner_sources (qassoc_get analysis (quote inner_sources) '()))
		(define inner_default (qassoc_get analysis (quote inner_default) nil))
		(define local_terms (qassoc_get analysis (quote local_terms) '()))
		(define local_sources (qassoc_get analysis (quote local_sources) '()))
		(define rhs_expr (canonical_column_expr_for_alias inner_default (query_block_first_expr membership_inner)))
		(define residual_refs (merge_unique (list
			(qassoc_get analysis 'residual_outer_refs '())
			(btw2025_expr_outer_column_refs rhs_expr inner_sources outer_sources))))
		(define lookup_pairs (domain_correlation_pairs_with_outer_refs
			(qassoc_get analysis 'lookup_pairs '()) residual_refs))
		(define keys (cons rhs_expr
			(correlation_inner_keys inner_default lookup_pairs)))
		(define outer_domain (correlation_domain lookup_pairs))
		(define null_keys (if (empty_list? (correlation_inner_keys inner_default lookup_pairs))
			'(1)
			(correlation_inner_keys inner_default lookup_pairs)))
		(define domain_lookup_keys (correlation_lookup_keys lookup_pairs))
		(define lookup_keys (cons probe domain_lookup_keys))
		(define condition (combine_where_terms local_terms true))
		(define stage_input (if (and (equal? (count inner_sources) 1)
			(and (source_is_base_table? inner_src)
				(and (empty_list? (qb_stages membership_inner))
					(and (empty_list? (qb_order membership_inner))
						(nil? (qb_limit membership_inner))))))
			inner_src
			(make_query_block
				(qb_schema membership_inner)
				local_sources
				'()
				condition
				'() nil
				(qb_order membership_inner)
				(qb_limit membership_inner)
				(qb_offset membership_inner)
				'()
				(qb_stages membership_inner)
				(qb_facts membership_inner))))
		(define stage_condition (if (query_block? stage_input) true condition))
		/* Logical producers and key bindings identify the calculation. Preserve
		native comparator identity; display rendering merges distinct functions. */
		(define stage_id (concat "in:" (stable_structural_hash (list stage_input probe keys lookup_keys condition) true)))
		(define null_ag (in_rhs_state_descriptor rhs_expr))
		(define null_stage_id (concat "in-null:" (stable_structural_hash
			(list stage_input outer_domain null_keys domain_lookup_keys condition rhs_expr) true)))
		(define stage (make_group_stage
			stage_id
			stage_input
			outer_domain
			keys
			(list aggregate_count_descriptor)
			nil
			'()
			'()
			nil nil
			(merge (list
				(list
					(list (quote condition) stage_condition)
					(list (quote purpose) (quote in_membership))
					(list (quote domain) outer_domain)
					(list (quote lookup-keys) lookup_keys)
					(list (quote preserve_empty_domain) false)
					(list (quote null_semantics) (quote in))
					(list (quote partition_by) keys)
					(list (quote result_max_rows_per_partition) 1))
				(btw2025_stage_facts membership_inner outer_sources lookup_pairs residual_refs pending_info)))))
		(define null_stage (make_group_stage
			null_stage_id
			stage_input
			outer_domain
			null_keys
			(list null_ag)
			nil
			'()
			'()
			nil nil
			(merge (list
				(list
					(list (quote condition) stage_condition)
					(list (quote purpose) (quote in_rhs_nulls))
					(list (quote domain) outer_domain)
					(list (quote lookup-keys) domain_lookup_keys)
					(list (quote preserve_empty_domain) false)
					(list (quote null_semantics) (quote in))
					(list (quote partition_by) null_keys)
					(list (quote result_max_rows_per_partition) 1))
				(btw2025_stage_facts membership_inner outer_sources lookup_pairs residual_refs pending_info)))))
		(define stage_alias (exists_stage_alias stage_id))
		(define null_stage_alias (exists_stage_alias null_stage_id))
		(define key_names (group_key_cols keys))
		(define null_key_names (group_key_cols null_keys))
		(define source (list
			stage_alias
			(group_stage_schema stage)
			(make_stage_output_relation stage_id)
			(or truth_membership (not semijoin_where))
			(combine_where_terms (list
				(make_exists_stage_join_condition stage_alias (list (car key_names)) (list probe) false)
				(make_stage_binding_join_condition stage_alias (cdr key_names) (cdr keys) (cdr lookup_keys))
				(if semijoin_where (list (quote and)
					(list (quote not) (list (quote nil?) probe))
					(list (quote >) (membership_count_expr (gs_input stage) stage_alias aggregate_count_descriptor) 0)) true)) true) nil))
		(define null_source (list null_stage_alias (group_stage_schema null_stage) (make_stage_output_relation null_stage_id) true (make_stage_binding_join_condition null_stage_alias null_key_names null_keys domain_lookup_keys) nil))
		(define count_col (aggregate_col_name aggregate_count_descriptor))
		(if semijoin_where
			(list true (list stage) (list source))
			(if truth_membership
				(list
					(in_membership_truth_expr (gs_input stage) probe stage_alias aggregate_count_descriptor)
					(list stage)
					(list source))
				(list
					(if negate
						(not_in_membership_expr (gs_input stage) (gs_input null_stage)
							probe stage_alias aggregate_count_descriptor null_stage_alias null_ag)
						(in_membership_expr (gs_input stage) (gs_input null_stage)
							probe stage_alias aggregate_count_descriptor null_stage_alias null_ag))
					(list stage null_stage)
					(list source null_source)))))))

(define make_grouped_in_semijoin_rewrite (lambda (probe inner outer_sources)
	(begin
		(if (not (grouped_membership_inner_supported? inner outer_sources))
			(neumann_fail "untangle_query" "grouped IN currently requires an uncorrelated unordered query-block")
			true)
		(if (not (equal? (count (qb_fields inner)) 2))
			(neumann_fail "untangle_query" "IN subquery must expose exactly one column")
			true)
		(define stage (make_group_stage_for_query_block inner '()))
		(define input_alias (group_stage_input_alias stage))
		(define keys (gs_keys stage))
		(define ags (gs_aggregates stage))
		(define rhs_expr (canonical_column_expr_for_alias input_alias (query_block_first_expr inner)))
		(define key_idx (group_key_index input_alias keys rhs_expr))
		(if (nil? key_idx)
			(neumann_fail "untangle_query" "grouped IN currently requires the selected value to be a GROUP BY key")
			true)
		(define stage_alias (exists_stage_alias (gs_id stage)))
		(define key_names (group_key_cols keys))
		(define having_expr (replace_group_expr
			(gs_input stage) input_alias stage_alias keys key_names stage (coalesceNil (gs_having stage) true)))
		(define join_condition (combine_where_terms
			(list
				(make_exists_stage_join_condition stage_alias (list (nth key_names key_idx)) (list probe) false)
				(list (quote not) (list (quote nil?) probe))
				having_expr)
			true))
		(define source (list
			stage_alias
			(group_stage_schema stage)
			(make_stage_output_relation (gs_id stage))
			false
			join_condition nil))
		(list true (list stage) (list source)))))

/* Inspect the operand through type annotations for scope only. Keep the
original typed formula and its collation in the equality itself. */
(define membership_probe_visible_inside? (lambda (probe sources outer_sources)
	(match probe
		((symbol sql_type_expr) value _type _collation)
		(membership_probe_visible_inside? value sources outer_sources)
		((symbol get_column) alias _ _ _)
		(and (not (nil? alias)) (not (contains? (source_aliases sources) alias))
			(contains? (source_aliases outer_sources) alias))
		_ (or (plain_literal_expr? probe) (query_session_read? probe)))))

/* A positive filter needs only a TRUE match. A caller-dependent LEFT
join cannot prepare a global set before its ON inputs exist. Keep that ON
inside the bound presence producer and compare the projected value after
null extension. Do not move a window, a volatile probe or a shadowed name. */
(define membership_needs_bound_presence? (lambda (inner probe outer_sources)
	(and (empty_list? (qb_group inner)) (nil? (qb_having inner))
		(nil? (qb_limit inner)) (nil? (qb_offset inner)) (empty_list? (qb_order inner))
		(equal? (count (qb_fields inner)) 2)
		(not (nil? (find (qb_sources inner) source_outer? nil)))
		(not (query_block_has_local_aggregates? inner)) (not (exists_query_has_window? inner))
		(membership_probe_visible_inside? probe (qb_sources inner) outer_sources)
		(not (empty_list? (btw2025_sources_outer_column_refs
			(qb_sources inner) (qb_sources inner) outer_sources))))))

(define membership_equality_input (lambda (inner probe)
	(make_query_block (qb_schema inner) (qb_sources inner) (qb_fields inner)
		(combine_where (qb_where inner) (list 'equal?? (query_block_first_expr inner) probe))
		'() nil '() nil nil (qb_hidden inner) (qb_stages inner) (qb_facts inner))))

(define make_in_stage_rewrite (lambda (probe inner args)
	(begin
		(define outer_sources (nth args 0))
		(define negate (if (>= (count args) 3) (nth args 2) false))
		(define semijoin_where (and (not negate) (if (>= (count args) 4) (nth args 3) false)))
		(define membership_inner (normalize_membership_query_block inner outer_sources))
		(if (and (expression_equal? semijoin_where true)
			(membership_needs_bound_presence? membership_inner probe outer_sources))
			(make_plain_exists_stage_rewrite (membership_equality_input membership_inner probe)
				(list outer_sources (list 'positive-in probe (nth args 1))
					(if (>= (count args) 5) (nth args 4) nil)))
			(empty_list? (qb_group membership_inner))
			(make_plain_in_stage_rewrite probe membership_inner args)
			(if semijoin_where
				(make_grouped_in_semijoin_rewrite probe membership_inner outer_sources)
				(neumann_fail "untangle_query" "grouped IN is currently supported only as a positive WHERE predicate"))))))

/* A caller-domain identity is not a row predicate. Syntactic equality
alone is insufficient when a local/shadowed input can bind either operand. */
(define correlation_domain_binding_identity? (lambda (key value domain input_sources)
	(and (correlation_binding_identity? key value)
		(not (nil? (find domain (lambda (coordinate) (expression_equal? key coordinate)) nil)))
		(not (expr_refs_sources? (if (empty_list? input_sources) nil (source_alias (car input_sources)))
			input_sources key)))))
(define make_scalar_aggregate_stage_rewrite_using (lambda (inner args result_rows)
	(begin
		(define outer_sources (nth args 0))
		(define subquery (nth args 1))
		(define pending_info (if (>= (count args) 3) (nth args 2) nil))
		(if (not (if result_rows (and (query_block? inner) (not (empty_list? (qb_sources inner))))
			(scalar_aggregate_supported? inner)))
			(neumann_fail "untangle_query" "scalar aggregate group-stage(D) currently supports one plain inner query-block")
			true)
		/* Scalar metadata resolves bound inner/ancestor declarations before
		aggregate identity; grouped row producers retain their whole expression set. */
		(define value_expr (if result_rows
			/* These are expression roots, not function applications. ORDER items
			are (expression,direction) records: passing them through a scalar walker
			would skip each expression as the apparent application head. */
			(cons 'list (merge (list (projection_exprs (qb_fields inner))
				(projection_exprs (qb_hidden inner)) (qb_group inner)
				(list (qb_having inner)) (order_item_exprs (qb_order inner)))))
			(sql_type_formula (merge (list (qb_sources inner) outer_sources)) (query_block_first_expr inner))))
		/* A global group keeps its completed-row input and absent-domain semantics. */
		(define complete_global_domain (and result_rows (empty_list? (qb_group inner))))
		(define analysis (analyze_query_correlations inner outer_sources
			(if complete_global_domain (lambda (_default _inner _outer _term) nil) exists_correlation_pair)
			(session_domain_pairs inner) true))
		(define inner_src (qassoc_get analysis (quote inner_src) nil))
		(define inner_sources (qassoc_get analysis (quote inner_sources) '()))
		(define inner_default (qassoc_get analysis (quote inner_default) nil))
		(define raw_where_corr_pairs (qassoc_get analysis (quote lookup_pairs) '()))
		(define candidate_range_where_corr_pairs
			(qassoc_get analysis (quote range_lookup_pairs) raw_where_corr_pairs))
		(define local_terms (qassoc_get analysis (quote local_terms) '()))
		(define local_sources (qassoc_get analysis (quote local_sources) '()))
		(define range_enabled (and (not result_rows) (range_outer_context_preparable? outer_sources)))
		(define range_domains (if range_enabled
			(qassoc_get analysis (quote range_domains) '()) '()))
		(define where_corr_pairs raw_where_corr_pairs)
		(define range_where_corr_pairs (if (empty_list? range_domains)
			raw_where_corr_pairs candidate_range_where_corr_pairs))
		(define range_invariant_terms
			(qassoc_get analysis (quote range_invariant_terms) local_terms))
		(define outer_aliases (source_aliases outer_sources))
		(define range_residual_accessing (merge_unique (list
			(btw2025_sources_accessing_aliases local_sources outer_aliases)
			(btw2025_terms_accessing_aliases range_invariant_terms outer_aliases))))
		(define having_terms (split_and_terms (coalesceNil (qb_having inner) true)))
		(define having_pair (lambda (term) (begin
			(define pair (exists_correlation_pair inner_default inner_sources outer_sources term))
			/* A HAVING aggregate is a completed payload, not an input group key. */
			(if result_rows
				(if pair (if (expr_has_local_aggregates? (car pair)) nil pair) nil) pair))))
		(define having_corr_pairs (filter (map having_terms having_pair)
			(lambda (pair) (not (nil? pair)))))
		(define local_having_terms (filter having_terms (lambda (term)
			(nil? (having_pair term)))))
		/* A residual predicate such as a nullable OR still reads its caller's
		binding even when it cannot supply an equality correlation. Retain that
		coordinate in D, just as EXISTS does; otherwise preparing the aggregate
		before its caller row silently reads an unbound outer value as NULL. */
		(define residual_refs (qassoc_get analysis (quote residual_outer_refs) '()))
		(define all_corr_pairs (domain_correlation_pairs_with_outer_refs
			(merge (list where_corr_pairs having_corr_pairs)) residual_refs))
		/* Aggregate operands can read caller columns without filtering an inner
		row. Keep those remaining reads in D after equality substitution too;
		the payload must not become one shared value for all caller bindings. */
		(define payload_refs (btw2025_expr_outer_column_refs
			(decorrelate_expr_with_pairs inner_default all_corr_pairs value_expr)
			inner_sources outer_sources))
		(define payload_pairs (map payload_refs (lambda (expr) (list expr expr))))
		(define all_corr_pairs (domain_correlation_pairs (merge (list all_corr_pairs payload_pairs))))
		/* Simple equality elimination may close the predicate but leave an
		aggregate operand in the caller namespace. A global aggregate still
		returns one row for every complete D, including an empty/NULL domain.
		Keep its original SQL predicate and operands in the existing bound
		query reducer; inner equality keys cannot enumerate a caller payload.
		Range cuts also consume caller coordinates. Their physical point keys
		remain separate from these complete NULL-preserving caller labels. */
		(define bound_aggregate_domain (and (not result_rows)
			(empty_list? (qb_group inner)) (nil? (qb_having inner))
			(or (nil? (qb_limit inner)) (equal? (logical_window_literal_value (qb_limit inner)) 1))
			/* Every joined input remains inside the same bound query reducer.
			A residual ON reads D just like WHERE or an aggregate operand. */
			(reduce (qb_sources inner) (lambda (native source)
				(and native (source_is_native_table? source))) true)
			(empty_list? (qb_stages inner))
			(or (not (empty_list? payload_refs)) (not (empty_list? residual_refs)))
			(not (reduce (extract_aggregates value_expr) (lambda (found aggregate)
				(or found (distinct_aggregate_descriptor? aggregate))) false))))
		(define all_corr_pairs (if bound_aggregate_domain
			(map (correlation_domain all_corr_pairs) (lambda (coordinate) (list coordinate coordinate)))
			all_corr_pairs))
		(define range_where_corr_pairs (domain_correlation_pairs
			(merge (list range_where_corr_pairs payload_pairs))))
		(define local_value_expr (if bound_aggregate_domain value_expr
			(decorrelate_expr_with_pairs inner_default all_corr_pairs value_expr)))
		(define ags (dedupe_aggregates_by_col (merge (list (extract_aggregates local_value_expr) (list aggregate_count_descriptor)))))
		/* COUNT(DISTINCT)/GROUP_CONCAT(DISTINCT) lower to a merge_unique LIST
		accumulator whose empty-group row the physical group cache does not emit, so
		`preserve_empty_domain` cannot make an INNER join safe here. Keep the stage
		source as a real LEFT join; a no-match outer row then reads NULL and
		count_distinct_read_expr / group_concat_distinct_read_expr coalesce it to
		0 / NULL. Neumann NK15 3.2: outer joins keep unmatched tuples. */
		(define ags_have_list_accumulator (reduce ags (lambda (found ag)
			(or found (count_distinct_descriptor? ag))) false))
		(if (empty_list? ags)
			(neumann_fail "untangle_query" "table-backed scalar subquery without aggregate needs partition_limit=2 and overflow checking")
			true)
		(define explicit_group_keys (map (coalesceNil (qb_group inner) '()) (lambda (expr)
			(canonical_column_expr_for_alias inner_default
				(if result_rows (decorrelate_expr_with_pairs inner_default all_corr_pairs expr) expr)))))
		(define keys (group_keys_for_correlations inner_default all_corr_pairs explicit_group_keys))
		/* The ordinary aggregate stage needs the synthetic (1) key for a
		global aggregate. A range cache does not: its boundary columns already
		identify cells, and an empty point domain must stay genuinely empty. */
		(define range_keys (if (and (empty_list? range_where_corr_pairs)
			(empty_list? explicit_group_keys))
			'()
			(group_keys_for_correlations
				inner_default range_where_corr_pairs explicit_group_keys)))
		(define outer_domain (correlation_domain all_corr_pairs))
		(define lookup_keys (correlation_lookup_keys all_corr_pairs))
		(define range_outer_domain (correlation_domain range_where_corr_pairs))
		(define range_lookup_keys (correlation_lookup_keys range_where_corr_pairs))
		(define condition (if bound_aggregate_domain (coalesceNil (qb_where inner) true)
			(combine_where_terms local_terms true)))
		(define local_having (decorrelate_expr_with_pairs inner_default all_corr_pairs
			(combine_where_terms local_having_terms true)))
		/* A six-field source is the native base-table shortcut. Logical row
		domains keep their complete query block, including its filter and scope. */
		(define stage_input (if bound_aggregate_domain
			(make_query_block (qb_schema inner) (qb_sources inner) '() condition
				'() nil '() nil nil '() (qb_stages inner) (qb_facts inner))
			(if (and (single_source? (qb_sources inner)) (source_is_base_table? inner_src) (empty_list? (qb_stages inner)))
				inner_src
				(make_query_block
					(qb_schema inner)
					local_sources
					'()
					condition
					'() nil '() nil nil
					'()
					(qb_stages inner)
					(qb_facts inner)))))
		(define stage_condition (if (query_block? stage_input) true condition))
		(define stage_id (concat (if result_rows "scalar-groups:" "scalar-agg:")
			(stable_structural_hash (if result_rows
				(list subquery keys outer_domain condition ags (qb_order inner) (qb_limit inner) (qb_offset inner))
				(list subquery keys outer_domain condition ags)) false)))
		(define stage (make_group_stage
			stage_id
			stage_input
			outer_domain
			keys
			ags
			local_having
			(if result_rows (map_assoc (qb_fields inner) (lambda (_title expr)
				(decorrelate_expr_with_pairs inner_default all_corr_pairs expr))) '())
			'()
			nil nil
			(merge (list
				(list
					(list (quote condition) stage_condition)
					(list (quote range-domains) range_domains)
					(list (quote range-point-keys) range_keys)
					(list (quote range-point-domain) range_outer_domain)
					(list (quote range-lookup-keys) range_lookup_keys)
					(list (quote domain-keys) (if (or (empty_list? range_domains)
						(not (equal? (count range_keys) (count range_lookup_keys))))
						'()
						(merge (list
							(map (zip range_keys range_lookup_keys) (lambda (binding)
								(list (quote point) (car binding) (cadr binding))))
							range_domains))))
					(list (quote range-invariant-condition)
						(combine_where_terms range_invariant_terms true))
					(list (quote range-accessing-after-simple) range_residual_accessing)
					(list (quote domain) outer_domain)
					(list (quote lookup-keys) lookup_keys)
					(list (quote preserve_empty_domain) (if result_rows
						(empty_list? (qb_group inner)) (not ags_have_list_accumulator)))
					(list (quote null_semantics) (if result_rows (quote grouped-result) (quote aggregate)))
					(list (quote partition_by) keys))
				(if bound_aggregate_domain (list (list 'caller_bound_aggregate_domain true)) '())
				(if result_rows (list (list 'purpose 'grouped_scalar_rows))
					(list (list (quote result_max_rows_per_partition) 1)))
				(btw2025_stage_facts inner outer_sources all_corr_pairs residual_refs pending_info)))))
		(define stage_alias (exists_stage_alias stage_id))
		(define key_names (group_key_cols keys))
		(define post_condition (replace_group_expr stage_input inner_default stage_alias keys key_names stage local_having))
		(define source (list
			stage_alias
			(group_stage_schema stage)
			(make_stage_output_relation stage_id)
			(if result_rows false
				(or (stage_source_outer? outer_sources) (not (equal? local_having true)) ags_have_list_accumulator))
			(if result_rows
				(combine_where_terms (append (merge (mapIndex all_corr_pairs (lambda (index pair)
					/* The invocation producer already binds its complete self-D.
					It is an input coordinate, not a new SQL WHERE predicate.
					Retain real equality predicates and maintained-carrier joins. */
					(if (and (stage_has_residual_outer_refs? stage)
						(correlation_binding_identity? (car pair) (cadr pair))) '()
						(list (make_exists_stage_join_condition stage_alias (list (nth key_names index))
							(list (nth lookup_keys index)) (correlation_binding_identity? (car pair) (cadr pair))))))))
					post_condition) true)
				/* Rejoin only an actual outer D label through its NULL-preserving
				binding owner. Local/shadowed expressions remain ordinary SQL equalities. */
				(combine_where (combine_where_terms
					(map (produceN (count lookup_keys)) (lambda (index) (begin
						(define key (nth keys index))
						(define value (nth lookup_keys index))
						(if (correlation_domain_binding_identity? key value outer_domain local_sources)
							(make_stage_binding_join_condition stage_alias (list (nth key_names index)) (list key) (list value))
							(make_exists_stage_join_condition stage_alias (list (nth key_names index)) (list value) false))))) true) post_condition)) nil))
		(define presence_expr (list (quote get_column) stage_alias false (aggregate_col_name aggregate_count_descriptor) false))
		(define scalar_value_expr (if result_rows nil
			(replace_group_expr stage_input inner_default stage_alias keys key_names stage local_value_expr)))
		(if result_rows
			(begin
				(define result (make_query_block (qb_schema inner) (list source) (grouped_derived_projection stage stage_alias)
					true '() nil
					(map (coalesceNil (qb_order inner) '()) (lambda (item)
						(list (replace_group_order_expr stage_input inner_default stage_alias keys key_names stage
							(decorrelate_expr_with_pairs inner_default all_corr_pairs (car item))) (cadr item))))
					(qb_limit inner) (qb_offset inner) '() (merge (list (qb_stages inner) (list stage)))
					(list (list 'default_alias stage_alias))))
				(if (or (not (empty_list? (qb_order result))) (not (nil? (qb_limit result))) (not (nil? (qb_offset result))))
					(logical_relation_projection_query result outer_sources) result))
			(list
				/* A preserved domain cell is not evidence of an SQL group. With
				explicit grouping, zero input rows mean no scalar result row,
				even when the projected expression has a non-NULL empty value. */
				(if (not (empty_list? explicit_group_keys))
					(list (quote if) (list (quote >) (list (quote coalesceNil) presence_expr 0) 0)
						scalar_value_expr nil)
					(scalar_aggregate_output inner
						(if (equal? local_having true)
							scalar_value_expr
							(list (quote if) (list (quote nil?) presence_expr) nil scalar_value_expr))))
				(list stage)
				(list source))))))

/* Both consumers share the existing contextual correlation analysis. The
row producer publishes every real group; only the outer scalar stage owns
0/1/many cardinality and its empty NULL result. */
(define make_scalar_aggregate_stage_rewrite (lambda (inner args)
	(make_scalar_aggregate_stage_rewrite_using inner args false)))
(define grouped_scalar_rows_stage? (lambda (stage)
	(if (group_stage? stage) (equal? (qassoc_get (gs_facts stage) 'purpose nil) 'grouped_scalar_rows) false)))

(define make_scalar_once_stage_rewrite (lambda (inner args)
	(begin
		(define outer_sources (nth args 0))
		(define subquery (nth args 1))
		(define pending_info (if (>= (count args) 3) (nth args 2) nil))
		(define output_index (if (>= (count args) 4) (nth args 3) 0))
		(if (not (scalar_once_supported? inner))
			(neumann_fail "untangle_query" "table-backed scalar subquery without explicit LIMIT 1 needs partition_limit=2 and overflow checking")
			true)
		(define value_exprs (extract_assoc (qb_fields inner) (lambda (_title expr) expr)))
		(if (>= output_index (count value_exprs))
			(neumann_fail "untangle_query" "scalar output index exceeds the bundled projection")
			true)
		(define analysis (analyze_query_correlations inner outer_sources
			exists_correlation_pair (session_domain_pairs inner) true))
		(define inner_src (qassoc_get analysis (quote inner_src) nil))
		(define inner_default (qassoc_get analysis (quote inner_default) nil))
		(define raw_lookup_pairs (qassoc_get analysis (quote lookup_pairs) '()))
		(define candidate_range_lookup_pairs
			(qassoc_get analysis (quote range_lookup_pairs) raw_lookup_pairs))
		(define local_terms (qassoc_get analysis (quote local_terms) '()))
		(define local_sources (qassoc_get analysis (quote local_sources) '()))
		(define range_enabled (range_outer_context_preparable? outer_sources))
		(define range_domains (if range_enabled
			(qassoc_get analysis (quote range_domains) '()) '()))
		/* A range bound consumes a caller coordinate without replacing it
		with an inner equality key. Keep that coordinate in the complete D
		seen by enclosing dependent joins; the range point domain below
		continues to exclude the consumed bound. */
		(define predicate_refs (qassoc_get analysis (quote residual_outer_refs) '()))
		(define predicate_pairs (domain_correlation_pairs_with_outer_refs
			raw_lookup_pairs predicate_refs))
		(define values_for_inner (map value_exprs (lambda (value_expr)
			(canonical_column_expr_for_alias inner_default
				(decorrelate_expr_with_pairs inner_default predicate_pairs value_expr)))))
		(define outer_values (map values_for_inner (lambda (value_expr)
			(scalar_projection_outer_only? local_sources outer_sources value_expr))))
		(define values_for_stage (mapIndex values_for_inner (lambda (i value_expr)
			(if (nth outer_values i) 1 value_expr))))
		/* A LIMIT 1 payload has the same complete caller domain as an unbounded
		scalar projection. Outer-only values remain lifted after row existence;
		any caller value still evaluated inside belongs to D, including a
		sibling stage output which predicate analysis does not consume. */
		(define payload_refs (btw2025_terms_outer_column_refs
			values_for_stage (qb_sources inner) outer_sources))
		(define residual_refs (merge_unique (list predicate_refs payload_refs)))
		(define lookup_pairs (domain_correlation_pairs_with_outer_refs predicate_pairs payload_refs))
		/* A consumed predicate bound is not a point key. A caller coordinate
		also read by the payload is a value parameter, including that same bound;
		range-carrier lowering must not discard its complete payload binding. */
		(define range_lookup_pairs (domain_correlation_pairs_with_outer_refs
			(if (empty_list? range_domains) raw_lookup_pairs candidate_range_lookup_pairs)
			payload_refs))
		(define range_invariant_terms
			(qassoc_get analysis (quote range_invariant_terms) local_terms))
		(define outer_aliases (source_aliases outer_sources))
		(define range_residual_accessing (merge_unique (list
			(btw2025_sources_accessing_aliases local_sources outer_aliases)
			(btw2025_terms_accessing_aliases range_invariant_terms outer_aliases))))
		(define keys (if (empty_list? lookup_pairs)
			'(1)
			(scalar_stage_inner_keys_for_correlations inner_default (qb_stages inner) (qb_sources inner) lookup_pairs)))
		(define range_keys (if (empty_list? range_lookup_pairs)
			'()
			(scalar_stage_inner_keys_for_correlations inner_default
				(qb_stages inner) (qb_sources inner) range_lookup_pairs)))
		(define outer_domain (correlation_domain lookup_pairs))
		(define lookup_keys (correlation_lookup_keys lookup_pairs))
		(define range_outer_domain (correlation_domain range_lookup_pairs))
		(define range_lookup_keys (correlation_lookup_keys range_lookup_pairs))
		(define condition (combine_where_terms local_terms true))
		(define order_for_inner (map (coalesceNil (qb_order inner) '()) (lambda (item)
			(match item '(expr dir) (list (canonical_column_expr_for_alias inner_default
				(decorrelate_expr_with_pairs inner_default lookup_pairs expr)) dir)))))
		(define ags (dedupe_aggregates_by_col (map values_for_stage (lambda (value_for_inner)
			(scalar_once_descriptor value_for_inner order_for_inner (qb_offset inner))))))
		(define stage_input (if (and (single_source? local_sources) (source_is_base_table? inner_src) (empty_list? (qb_stages inner)))
			inner_src
			(make_query_block
				(qb_schema inner)
				local_sources
				'()
				condition
				'() nil '() nil nil
				'()
				(qb_stages inner)
				(qb_facts inner))))
		(define stage_condition (if (query_block? stage_input) true condition))
		(define stage_id (concat "scalar-once:" (stable_structural_hash (list subquery keys outer_domain condition ags) true)))
		(define stage (make_group_stage
			stage_id
			stage_input
			outer_domain
			keys
			ags
			nil
			'()
			'()
			nil nil
			(merge (list
				(list
					(list (quote condition) stage_condition)
					(list (quote range-domains) range_domains)
					(list (quote range-point-keys) range_keys)
					(list (quote range-point-domain) range_outer_domain)
					(list (quote range-lookup-keys) range_lookup_keys)
					(list (quote domain-keys) (if (or (empty_list? range_domains)
						(not (equal? (count range_keys) (count range_lookup_keys))))
						'()
						(merge (list
							(map (zip range_keys range_lookup_keys) (lambda (binding)
								(list (quote point) (car binding) (cadr binding))))
							range_domains))))
					(list (quote range-invariant-condition)
						(combine_where_terms range_invariant_terms true))
					(list (quote range-accessing-after-simple) range_residual_accessing)
					(list (quote domain) outer_domain)
					(list (quote lookup-keys) lookup_keys)
					(list (quote preserve_empty_domain) true)
					(list (quote null_semantics) (quote scalar))
					(list (quote partition_by) keys)
					(list (quote partition_order) order_for_inner)
					(list (quote partition_offset) (coalesceNil (qb_offset inner) 0))
					(list (quote partition_limit) 1)
					(list (quote result_max_rows_per_partition) 1)
					(list (quote on_overflow) (quote ignore)))
				(btw2025_stage_facts inner outer_sources lookup_pairs residual_refs pending_info)))))
		(define stage_alias (exists_stage_alias stage_id))
		(define key_names (group_key_cols keys))
		(define source (list stage_alias (group_stage_schema stage) (make_stage_output_relation stage_id) (stage_source_outer? outer_sources) (make_stage_binding_join_condition stage_alias key_names keys lookup_keys) nil))
		(define output_exprs (mapIndex values_for_stage (lambda (i value_for_stage) (begin
			(define stored (scalar_once_value_expr stage_input stage_alias
				(scalar_once_descriptor value_for_stage order_for_inner (qb_offset inner))))
			(if (nth outer_values i)
				(list (quote if) (list (quote nil?) stored) nil (nth values_for_inner i))
				stored)))))
		(list
			(nth output_exprs output_index)
			(list stage)
			(list source)
			output_exprs))))

(define grouped_derived_relation? (lambda (inner)
	(and (query_block? inner)
		(or (not (empty_list? (qb_group inner)))
			(or (not (nil? (qb_having inner)))
				(query_block_has_aggregates? inner))))))

(define grouped_derived_projection (lambda (stage alias)
	(begin
		(define input_alias (group_stage_input_alias stage))
		(define keys (if (empty_list? (gs_keys stage)) '(1) (gs_keys stage)))
		(define key_names (group_key_cols keys))
		(define ags (gs_aggregates stage))
		(map_assoc (gs_output stage) (lambda (_title expr)
			(replace_group_projection_expr (gs_input stage) input_alias alias keys key_names stage expr))))))

/* A generated scalar packet may be consumed after this explicit group only
when no pre-group operation observes it and the original complete D is fixed
by the actual group keys. Unknown/nested/shared producers keep their old path. */
(define grouped_derived_scalar_delivery_supported? (lambda (inner catalog graph source) (begin
	(define scalar (if (source_is_stage_output? source) (source_stage_output_stage catalog source) nil))
	(if (not (group_stage? scalar)) false (begin
		(define sources (qb_sources inner))
		(define alias (source_alias (car sources)))
		(define scalar_alias (source_alias source))
		(define group_keys (map (qb_group inner) (lambda (key) (canonical_column_expr_for_alias alias key))))
		/* These are roots/records, not one application expression. Preserve the
		actual SQL scopes and quote barrier while visiting every first operand. */
		(define references? (lambda (roots)
			(reduce roots (lambda (found expression)
				(or found (reduce (logical_relation_free_column_refs expression)
					(lambda (read reference)
						(or read (equal?? (resolve_column_alias (nth reference 1) alias) scalar_alias))) false))) false)))
		(define other_references? (lambda (other) (begin
			(define original (gs_input other))
			(define input (if (query_block? original) original
				(if (nil? (source_alias original)) nil
					(make_query_block (source_schema original) (list original) '() true
						'() nil '() nil nil '() '() '()))))
			/* Unknown input owners retain the old path. A six-field source is
			wrapped as an input, never walked through its declaration metadata. */
			(if (nil? input) true (begin
				(define operands (merge (list
					(list (qassoc_get (gs_facts other) 'condition true)
						(qassoc_get (gs_facts other) 'range-invariant-condition true) (gs_having other)
						(gs_limit other) (gs_offset other) (qassoc_get (gs_facts other) 'partition_limit nil) (qassoc_get (gs_facts other) 'partition_offset 0))
					(gs_keys other) (gs_aggregates other) (projection_exprs (gs_output other))
					(order_item_exprs (gs_order other)) (qassoc_get (gs_facts other) 'partition_by '())
					(order_item_exprs (qassoc_get (gs_facts other) 'partition_order '())))))
				(define inspected (make_query_block (qb_schema input) (qb_sources input)
					(merge (list (qb_fields input) (list "__grouped_delivery_inputs" (cons 'list operands))))
					(qb_where input) (qb_group input) (qb_having input) (qb_order input)
					(qb_limit input) (qb_offset input) (qb_hidden input) (qb_stages input) (qb_facts input)))
				/* D and lookup expressions belong to the caller, not the inner
				input scope: a same-named inner source cannot hide those reads. */
				(define caller_view (group_stage_with_facts other
					(qassoc_set (gs_facts other) 'condition true)))
				(or (references? (merge (list (gs_domain other) (scalar_aggregate_probe_outer_exprs caller_view))))
					(references? (list inspected))))))))
		(define nonprojection (merge (list (list (qb_where inner) (qb_having inner) (qb_limit inner) (qb_offset inner))
			(qb_group inner) (projection_exprs (qb_hidden inner)) (order_item_exprs (qb_order inner))
			(extract_assoc (qb_fields inner) (lambda (_title value) (extract_aggregates value)))
			(merge (map (filter sources (lambda (other) (not (expression_equal? other source))))
				(lambda (other) (list (source_join_expr other) (source_relation other))))))))
		(and (not (empty_list? (qb_group inner)))
			(nil? (query_block_lowering_catalog inner))
			(expression_equal? catalog (qb_stages inner))
			(source_outer? source)
			(empty_list? (qassoc_get (qb_facts inner) 'full_join_scopes '()))
			(empty_list? (qassoc_get (qb_facts inner) 'nullable_join_scopes '()))
			(empty_list? (qassoc_get (qb_facts inner) 'join_operand_scopes '()))
			(reduce sources (lambda (mandatory other)
				(and mandatory (or (expression_equal? source other) (not (source_outer? other))))) true)
			(scalar_cardinality_probe_stage? scalar)
			(source_is_base_table? (gs_input scalar))
			(scalar_probe_input_closed? scalar)
			(query_result_reusable_using_stages? catalog scalar)
			(empty_list? (stage_direct_deps graph scalar))
			(nil? (qassoc_get (gs_facts scalar) 'stage_catalog nil))
			(nil? (qassoc_get (gs_facts scalar) 'probe_catalog nil))
			(nil? (qassoc_get (gs_facts scalar) 'lowering_catalog nil))
			(nil? (qassoc_get (gs_facts scalar) 'group_cache nil))
			(not (expr_contains_window? (list (qb_fields inner) (qb_hidden inner) (qb_order inner))))
			(equal? (count (filter catalog (lambda (other)
				(and (group_stage? other) (expression_equal? (gs_id other) (gs_id scalar)))))) 1)
			(probe_source_owns_lookup_condition? scalar source)
			(group_source_fixed? catalog sources source group_keys)
			(source_needed_after_group? alias group_keys (projection_exprs (qb_fields inner)) source)
			(not (references? nonprojection))
			(reduce catalog (lambda (isolated other)
				(and isolated (or (expression_equal? other scalar)
					(and (group_stage? other)
						(not (other_references? other))
						(not (contains? (map (stage_direct_deps graph other) logical_stage_key) (logical_stage_key scalar))))))) true)))))))

/* Remove only explicitly delivered sources and their prepare entries. Keep the
original projection/CASE as semantic output data, with a separate child catalog
returned to the actual parent factory caller. No physical probe marker is made. */
(define grouped_derived_stage_delivery_input (lambda (stage sources children) (begin
	(define input (gs_input stage))
	(define aliases (source_aliases sources))
	(define ids (map sources (lambda (source) (stage_output_relation_id (source_relation source)))))
	(define retained (filter children (lambda (child) (not (contains? ids (gs_id child))))))
	(define clean_input (make_query_block (qb_schema input)
		(filter (qb_sources input) (lambda (source) (not (contains? aliases (source_alias source)))))
		(qb_fields input) (qb_where input) (qb_group input) (qb_having input) (qb_order input)
		(qb_limit input) (qb_offset input) (qb_hidden input)
		(filter (qb_stages input) (lambda (child) (not (contains? ids (gs_id child)))))
		(qassoc_set (qb_facts input) 'stage_catalog retained)))
	(make_group_stage (gs_id stage) clean_input (gs_domain stage) (gs_keys stage) (gs_aggregates stage)
		(gs_having stage) (gs_output stage) (gs_order stage) (gs_limit stage) (gs_offset stage)
		(qassoc_set (gs_facts stage) 'stage_catalog retained)))))

(define make_grouped_derived_stage_source (lambda (src alias inner)
	(begin
		(define children (query_block_stage_catalog inner))
		(define graph (stage_dependency_graph children))
		(define delivered (if (source_outer? src) '()
			(filter (cdr (qb_sources inner)) (lambda (source)
				(and (not (equal?? alias (source_alias source)))
					(grouped_derived_scalar_delivery_supported? inner children graph source))))))
		(define initial_stage (make_group_stage_for_query_block inner delivered))
		(define stage (if (empty_list? delivered) initial_stage
			(grouped_derived_stage_delivery_input initial_stage delivered children)))
		(define projection (grouped_derived_projection stage alias))
		(define input_alias (group_stage_input_alias stage))
		(define keys (if (empty_list? (gs_keys stage)) '(1) (gs_keys stage)))
		(define key_names (group_key_cols keys))
		(define ags (gs_aggregates stage))
		(define derived_having (if (nil? (gs_having stage))
			nil
			(replace_group_expr
				(gs_input stage) input_alias alias keys key_names stage (gs_having stage))))
		(define derived_join (rewrite_derived_ref alias projection (source_join_expr src)))
		(define source_condition (if (nil? derived_having)
			derived_join
			(if (nil? derived_join) derived_having (combine_where derived_having derived_join))))
		(define rebound (map delivered (lambda (source) (begin
			(define child (source_stage_output_stage children source))
			(replace_group_probe_stage_lookup_keys (gs_input stage) input_alias alias keys key_names stage
				(make_group_key_index keys '()) child
				(group_projection_contract (gs_input stage) stage group_aggregate_read_expr))))))
		/* Each unique actual child slot is replaced once, rather than appended
		beside its stale predecessor and selected by duplicate-ID precedence. */
		(define fresh_children (if (empty_list? delivered) (qb_stages inner)
			(map children (lambda (child)
				(coalesceNil (find rebound (lambda (replacement) (expression_equal? (gs_id child) (gs_id replacement))) nil) child)))))
		(define logical_extra_sources (if (query_block? (gs_input stage))
			(map
				(filter (cdr (qb_sources (gs_input stage))) (lambda (extra)
					(source_needed_after_group_stage? input_alias stage extra)))
				(lambda (extra)
					(rewrite_source_for_group_domain (gs_input stage) input_alias alias keys key_names stage extra)))
			'()))
		(define logical_extra_sources (if (empty_list? delivered) logical_extra_sources
			(merge (list logical_extra_sources
				(map delivered (lambda (extra)
					(rewrite_source_for_group_domain (gs_input stage) input_alias alias keys key_names stage extra)))))))
		(define source (list
			alias
			(group_stage_schema stage)
			(make_stage_output_relation (gs_id stage))
			(source_outer? src)
			source_condition nil))
		(list (cons source logical_extra_sources) projection stage fresh_children))))

/* A lateral aggregate without GROUP/HAVING returns one row per complete
outer binding, including empty input. Bundle its bounded scalar projection so
the existing aggregate-domain rewrite collects all payloads into one stage. */
(define make_lateral_aggregate_stage_source (lambda (alias inner outer_sources ctx)
	(begin
		(if (or (not (empty_list? (qb_group inner))) (not (nil? (qb_having inner))))
			(neumann_fail "untangle_query" "lateral GROUP BY/HAVING needs relational domain lifting") true)
		(define values (extract_assoc (qb_fields inner) (lambda (_title expr) expr)))
		(define bundled (make_query_block (qb_schema inner) (qb_sources inner)
			(list "values" (cons (quote list) values)) (qb_where inner)
			'() nil '() nil nil (qb_hidden inner) (qb_stages inner) (qb_facts inner)))
		(define rewritten (btw2025_resolve_dependent_subquery
			(make_dependent_subquery_marker (quote scalar) nil bundled outer_sources) ctx))
		(define projection (merge (map
			(zip (binding_field_titles (qb_fields inner)) (cdr (nth rewritten 0)))
			(lambda (pair) (list (car pair) (cadr pair))))))
		(list (nth rewritten 2) projection (car (nth rewritten 1))))))

/* A lateral TOP(1) produces zero or one complete row per Domain D. Reuse
its existing ordered scalar-once stage, with one bounded tuple whose leading
unit witnesses a real selected row independently of nullable SQL payloads.
CROSS APPLY selects that witness; OUTER APPLY preserves the missing domain.
No physical relation, row evaluation or implicit limit enters this phase. */
(define make_lateral_once_stage_source (lambda (src inner outer_sources ctx) (begin
	(if (and (single_row_derived_supported? inner)
		(not (expr_contains_window? (list (qb_fields inner) (qb_hidden inner))))) true
		(neumann_fail "untangle_query" "lateral row stage requires a non-grouped TOP 1 producer"))
	(define values (extract_assoc (qb_fields inner) (lambda (_title value) value)))
	(define bundled (make_query_block (qb_schema inner) (qb_sources inner)
		(list "row" (cons 'list (cons 1 values))) (qb_where inner)
		'() nil (qb_order inner) (qb_limit inner) (qb_offset inner)
		(qb_hidden inner) (qb_stages inner) (qb_facts inner)))
	(define rewritten (btw2025_resolve_dependent_subquery
		(make_dependent_subquery_marker 'scalar nil bundled outer_sources) ctx))
	(define packet (nth rewritten 0))
	(define present (list 'not (list 'nil? packet)))
	(define projection (merge (mapIndex (binding_field_titles (qb_fields inner)) (lambda (index name) (begin
		(define info (sql_bound_expr_info (merge (list (qb_sources inner) outer_sources)) (nth values index)))
		(list name (list 'sql_type_expr
			(list 'if present (list 'nth packet (+ index 1)) (sql_null_literal))
			(sql_info_datatype info) (sql_info_collation info))))))))
	(define on (coalesceNil (rewrite_derived_ref (source_alias src) projection (source_join_expr src)) true))
	(define sources (map (nth rewritten 2) (lambda (source)
		(list (source_alias source) (source_schema source) (source_relation source)
			(or (source_outer? src) (source_outer? source))
			(combine_where (source_join_expr source) on) (source_declarations source)))))
	(list sources projection (nth rewritten 1) present))))

(define direct_source_order_item? (lambda (src item)
	(match item
		'(expr _dir) (match expr
			((symbol get_column) tblvar tbl_ignorecase _col _col_ignorecase)
			(source_alias_matches? src (source_alias src) tblvar tbl_ignorecase)
			((quote get_column) tblvar tbl_ignorecase _col _col_ignorecase)
			(source_alias_matches? src (source_alias src) tblvar tbl_ignorecase)
			_ false)
		_ false)))

(define direct_source_order_items? (lambda (src items)
	(reduce (coalesceNil items '()) (lambda (direct item)
		(and direct (direct_source_order_item? src item))) true)))

(define ordered_limited_derived_supported? (lambda (inner src)
	(and (query_block? inner)
		(and (not (empty_list? (qb_order inner)))
			(and (not (nil? (qb_limit inner)))
				(and (not (source_outer? src))
					(and (empty_list? (qb_group inner))
						(and (nil? (qb_having inner))
							(and (not (query_block_has_aggregates? inner))
								(and (scalar_source_shape_supported? (qb_sources inner))
									/* Keep the complete ORDER/LIMIT query-block and its owned helpers.
									The existing dataset lowerer applies the window before its
									consumer join. A helper-produced order expression keeps the
									existing general limited-derived admission below. */
									(direct_source_order_items?
										(car (qb_sources inner)) (qb_order inner))))))))))))



(define make_ordered_limited_derived_rewrite (lambda (src alias inner)
	(begin
		(if (not (ordered_limited_derived_supported? inner src))
			(neumann_fail "untangle_query" "derived relation stage currently supports grouped relations or single-source ORDER/LIMIT")
			true)
		(define inner_src (car (qb_sources inner)))
		(if (not (source_is_base_table? inner_src))
			(neumann_fail "untangle_query" "ordered derived relation requires a base inner source")
			true)
		(define inner_alias (source_alias inner_src))
		(define derived_src (list alias (source_schema inner_src) (source_relation inner_src) false nil (source_declarations inner_src)))
		(define helper_sources (requalify_source_join_exprs inner_alias alias (cdr (qb_sources inner))))
		(define order_items (map (qb_order inner) (lambda (item)
			(match item '(expr dir) (list (requalify_single_source_expr inner_alias alias expr) dir)))))
		(define sortcols (order_cols_for_alias derived_src order_items))
		(define sortdirs (window_order_dirs_for_orc order_items))
		(define inner_where (requalify_single_source_expr inner_alias alias (qb_where inner)))
		(define filtercols (extract_columns_for_alias derived_src inner_where))
		/* LIMIT/OFFSET only bound readers of this complete row-number column. They
		do not alter the stored window and therefore must not fragment its cache. */
		(define rn_col (canonical_orc_column_name "derived_row_number" derived_src
			(list sortcols sortdirs (canonical_helper_expr_using derived_src inner_where))))
		(define rn_stage (make_window_stage
			(concat "window-row-number:" rn_col)
			derived_src
			rn_col
			sortcols
			sortdirs
			0
			filtercols
			(list (quote lambda)
				(cons (quote $set) (map filtercols (lambda (col) (symbol (concat alias "." col)))))
				(runtime_cons_list_expr (list (quote $set)
					(lower_column_expr_for_alias derived_src inner_where))))
			(list (quote lambda) (list (quote acc) (quote mapped) (quote partition_equivalent) (quote order_equivalent))
				(list (quote if) (list (quote cadr) (quote mapped))
					(list (quote begin)
						(list (list (quote car) (quote mapped)) (list (quote +) (quote acc) 1))
						(list (quote +) (quote acc) 1))
					(list (quote begin)
						(list (list (quote car) (quote mapped)) 0)
						(quote acc))))
			0
			(list (list (quote kind) (quote ordered-window)) (list (quote condition) inner_where))))
		(define rn_expr (list (quote get_column) alias false rn_col false))
		(define offset_value (coalesceNil (logical_window_literal_value (qb_offset inner)) 0))
		(define upper_bound (+ offset_value (logical_window_literal_value (qb_limit inner))))
		(define lower_filter (if (> offset_value 0) (list (quote >) rn_expr offset_value) true))
		(define limit_filter (combine_where lower_filter (list (quote <=) rn_expr upper_bound)))
		(define derived_filter (combine_where inner_where limit_filter))
		/* An INNER JOIN predicate belongs above the complete ordered/limited
		derived relation. Keeping it on the rewritten source preserves the
		subquery boundary while avoiding a scalar/correlated fallback. */
		(define joined_filter (combine_where derived_filter (coalesceNil (source_join_expr src) true)))
		(list
			(cons (source_with_join_expr derived_src joined_filter) helper_sources)
			(requalify_single_source_fields inner_alias alias (qb_fields inner))
			true
			rn_stage))))

(define requalify_stage_fact_for_derived (lambda (old_alias new_alias fact)
	(match fact
		((symbol condition) expr)
		(list (quote condition) (requalify_single_source_expr old_alias new_alias expr))
		((quote condition) expr)
		(list (quote condition) (requalify_single_source_expr old_alias new_alias expr))
		((symbol domain) exprs)
		(list (quote domain) (map (coalesceNil exprs '()) (lambda (expr)
			(requalify_single_source_expr old_alias new_alias expr))))
		((quote domain) exprs)
		(list (quote domain) (map (coalesceNil exprs '()) (lambda (expr)
			(requalify_single_source_expr old_alias new_alias expr))))
		((symbol lookup-keys) exprs)
		(list (quote lookup-keys) (map (coalesceNil exprs '()) (lambda (expr)
			(requalify_single_source_expr old_alias new_alias expr))))
		((quote lookup-keys) exprs)
		(list (quote lookup-keys) (map (coalesceNil exprs '()) (lambda (expr)
			(requalify_single_source_expr old_alias new_alias expr))))
		_ fact)))

(define requalify_stage_for_derived (lambda (old_alias new_alias stage)
	(if (window_stage? stage)
		(make_window_stage (nth stage 1)
			(if (expression_equal? (source_alias (os_source stage)) old_alias)
				(cons new_alias (cdr (os_source stage))) (os_source stage))
			(os_column stage) (os_sortcols stage) (os_sortdirs stage)
			(os_partitioncount stage) (os_mapcols stage) (os_mapfn stage)
			(os_reducefn stage) (os_reduceinit stage)
			(map (os_facts stage) (lambda (fact)
				(requalify_stage_fact_for_derived old_alias new_alias fact))))
		(group_stage? stage)
		/* Flattening changes the helper's free caller coordinates in every
		executable position, including retained child JOINs and their domains.
		The existing lexical renamer preserves local shadows, quoted data and
		published aggregate output names. */
		(rename_derived_capture_reference old_alias new_alias stage)
		stage)))

(define requalify_stages_for_derived (lambda (old_alias new_alias stages)
	(map (coalesceNil stages '()) (lambda (stage)
		(requalify_stage_for_derived old_alias new_alias stage)))))

(define derived_stage_rebind_id_map (lambda (alias stages)
	(map (coalesceNil stages '()) (lambda (stage)
		(list (gs_id stage) (concat (gs_id stage) ":derived:" (stable_structural_hash alias false)))))))

(define derived_stage_rebind_alias_map (lambda (id_map stages)
	(begin
		(define base_alias_map (map (coalesceNil id_map '()) (lambda (entry)
			(list (exists_stage_alias (nth entry 0)) (exists_stage_alias (nth entry 1))))))
		(define aggregate_col_map (merge (map (coalesceNil stages '()) (lambda (stage)
			(begin
				(define old_alias (exists_stage_alias (gs_id stage)))
				(merge (map (gs_aggregates stage) (lambda (ag)
					(begin
						(define rewritten_input (rewrite_stage_graph_expr base_alias_map id_map (gs_input stage)))
						(define rewritten_ag (rewrite_stage_graph_expr base_alias_map id_map ag))
						/* Logical probes from older rewrites may still carry raw descriptor
						hashes. Accept both forms while every physical writer uses the
						canonical source-aware name. */
						(list
							(list old_alias
								(aggregate_col_name ag)
								(aggregate_col_name rewritten_ag))
							(list old_alias
								(aggregate_col_name_using (gs_input stage) ag)
								(aggregate_col_name_using rewritten_input rewritten_ag))))))))))))
		(merge (list base_alias_map aggregate_col_map)))))

/* Derived clones rebind their root ID. Stage merges keep the surviving root ID,
while both modes rebind every reference and nested stage descriptor below it. */
(define rewrite_stage_graph_stage (lambda (alias_map id_map rebind_id stage)
	(if (not (group_stage? stage))
		stage
		(make_group_stage
			(if rebind_id (stage_merge_lookup id_map (gs_id stage) (gs_id stage)) (gs_id stage))
			(rewrite_stage_graph_expr alias_map id_map (gs_input stage))
			(rewrite_stage_graph_expr alias_map id_map (gs_domain stage))
			(rewrite_stage_graph_expr alias_map id_map (gs_keys stage))
			(rewrite_stage_graph_expr alias_map id_map (gs_aggregates stage))
			(rewrite_stage_graph_expr alias_map id_map (gs_having stage))
			(rewrite_stage_graph_expr alias_map id_map (gs_output stage))
			(rewrite_stage_graph_expr alias_map id_map (gs_order stage))
			(gs_limit stage)
			(gs_offset stage)
			/* Rebinding a dependency changes executable operands, not the output
			columns which this stage has already published to its consumers. */
			(rewrite_stage_graph_expr alias_map id_map
				(gs_facts (freeze_group_stage_aggregate_outputs stage)))))))

(define rewrite_stage_graph_stages (lambda (alias_map id_map stages)
	(map (coalesceNil stages '()) (lambda (stage)
		(rewrite_stage_graph_stage alias_map id_map true stage)))))

/* Independently flattened instances may start with identical generated stage
IDs. Give each instance its own IDs and source aliases before their plans meet. */
(define rebind_derived_stages (lambda (alias stages)
	(begin
		(define id_map (derived_stage_rebind_id_map alias stages))
		(define alias_map (derived_stage_rebind_alias_map id_map stages))
		(list
			(map (coalesceNil stages '()) (lambda (stage)
				(rewrite_stage_graph_stage alias_map id_map true stage)))
			alias_map
			id_map))))

(define rebind_derived_stage_expr (lambda (rebinding expr)
	(rewrite_stage_graph_expr (nth rebinding 1) (nth rebinding 2) expr)))

(define rebind_derived_stage_sources (lambda (rebinding sources)
	(map (coalesceNil sources '()) (lambda (src)
		(rewrite_stage_graph_source (nth rebinding 1) (nth rebinding 2) src)))))

(define make_scalar_single_stage_rewrite (lambda (inner args)
	(begin
		(define outer_sources (nth args 0))
		(define subquery (nth args 1))
		(define pending_info (if (>= (count args) 3) (nth args 2) nil))
		(define output_index (if (>= (count args) 4) (nth args 3) 0))
		(if (not (scalar_single_supported? inner))
			(neumann_fail "untangle_query" "table-backed scalar subquery without explicit LIMIT 1 needs partition_limit=2 and overflow checking")
			true)
		/* A strict WHERE edge can make a generated helper mandatory. Prove
		that before choosing correlation keys so its local key can replace
		the caller read. Keep user join scopes and nullable helpers intact. */
		(define inner (if (and (scalar_source_shape_supported? (qb_sources inner))
			(not (empty_list? (cdr (qb_sources inner))))
			(not (source_outer? (car (qb_sources inner))))
			(correlation_scopes_unrestricted? inner))
			(expose_null_rejected_join_edges inner false)
			inner))
		(define value_exprs (extract_assoc (qb_fields inner) (lambda (_title expr) expr)))
		(if (>= output_index (count value_exprs))
			(neumann_fail "untangle_query" "scalar output index exceeds the bundled projection")
			true)
		(define analysis (analyze_query_correlations inner outer_sources
			exists_correlation_pair (session_domain_pairs inner) true))
		(define inner_src (qassoc_get analysis (quote inner_src) nil))
		(define inner_default (qassoc_get analysis (quote inner_default) nil))
		(define predicate_refs (qassoc_get analysis (quote residual_outer_refs) '()))
		(define predicate_pairs (domain_correlation_pairs_with_outer_refs
			(qassoc_get analysis (quote lookup_pairs) '()) predicate_refs))
		(define local_terms (qassoc_get analysis (quote local_terms) '()))
		(define local_sources (qassoc_get analysis (quote local_sources) '()))
		(define values_for_inner (map value_exprs (lambda (value_expr)
			(canonical_column_expr_for_alias inner_default
				(decorrelate_expr_with_pairs inner_default predicate_pairs value_expr)))))
		(define outer_values (map values_for_inner (lambda (value_expr)
			(scalar_projection_outer_only? local_sources outer_sources value_expr))))
		(define lifted_inputs (map values_for_inner (lambda (value_for_inner)
			(scalar_projection_lifted_input inner_default local_sources value_for_inner))))
		(define values_for_stage (map (produceN (count values_for_inner)) (lambda (i)
			(begin
				(define lifted_input (nth lifted_inputs i))
				(if (nth outer_values i) 1
					(if (nil? lifted_input) (nth values_for_inner i) lifted_input))))))
		/* Only payloads evaluated inside this stage require caller coordinates
		in its D. The existing lifting owner evaluates outer-only expressions and
		safe projection remainders in their caller, after proving row existence.
		Remaining payload reads add identity pairs, not another substitution. */
		(define payload_refs (btw2025_terms_outer_column_refs
			values_for_stage (qb_sources inner) outer_sources))
		(define residual_refs (merge_unique (list predicate_refs payload_refs)))
		(define lookup_pairs (domain_correlation_pairs_with_outer_refs predicate_pairs payload_refs))
		(define keys (if (empty_list? lookup_pairs)
			'(1)
			(correlation_inner_keys inner_default lookup_pairs)))
		(define outer_domain (correlation_domain lookup_pairs))
		(define lookup_keys (correlation_lookup_keys lookup_pairs))
		(define condition (combine_where_terms local_terms true))
		(define value_ags (map values_for_stage (lambda (value_for_inner)
			(car (scalar_single_aggregates value_for_inner)))))
		(define count_ag aggregate_count_descriptor)
		(define ags (dedupe_aggregates_by_col (merge (list value_ags (list count_ag)))))
		(define stage_input (if (and (single_source? (qb_sources inner)) (source_is_base_table? inner_src) (empty_list? (qb_stages inner)))
			inner_src
			(make_query_block
				(qb_schema inner)
				local_sources
				'()
				condition
				'() nil '() nil nil
				'()
				(qb_stages inner)
				(qb_facts inner))))
		(define stage_condition (if (query_block? stage_input) true condition))
		(define stage_id (concat "scalar-single:" (stable_structural_hash (list subquery keys outer_domain condition ags) false)))
		(define stage (make_group_stage
			stage_id
			stage_input
			outer_domain
			keys
			ags
			nil
			'()
			'()
			nil nil
			(merge (list
				(list
					(list (quote condition) stage_condition)
					(list (quote domain) outer_domain)
					(list (quote lookup-keys) lookup_keys)
					(list (quote preserve_empty_domain) true)
					(list (quote null_semantics) (quote scalar))
					(list (quote partition_by) keys)
					(list (quote partition_order) '())
					(list (quote partition_offset) 0)
					(list (quote partition_limit) 2)
					(list (quote result_max_rows_per_partition) 1)
					(list (quote on_overflow) (quote error)))
				(btw2025_stage_facts inner outer_sources lookup_pairs residual_refs pending_info)))))
		(define stage_alias (exists_stage_alias stage_id))
		(define key_names (group_key_cols keys))
		(define source (list stage_alias (group_stage_schema stage) (make_stage_output_relation stage_id) (stage_source_outer? outer_sources) (combine_where_terms (mapIndex lookup_pairs (lambda (index pair) (make_exists_stage_join_condition stage_alias (list (nth key_names index)) (list (nth lookup_keys index)) (correlation_binding_identity? (car pair) (cadr pair))))) true) nil))
		(define output_exprs (map (produceN (count value_ags)) (lambda (i)
			(begin
				(define output_ag (nth value_ags i))
				(define stored (scalar_single_value_expr stage_input stage_alias output_ag count_ag))
				(define lifted_input (nth lifted_inputs i))
				(if (nth outer_values i)
					(list (quote if) (list (quote nil?) stored) nil (nth values_for_inner i))
					(nil? lifted_input)
					stored
					(replace_scalar_projection_input inner_default lifted_input stored
						(nth values_for_inner i)))))))
		(list
			(nth output_exprs output_index)
			(list stage)
			(list source)
			output_exprs))))

(define window_aggregate_descriptor (lambda (fn args)
	(match fn
		"COUNT" (if (empty_list? args)
			(list aggregate_count_descriptor)
			(list (list (sql_nonnull_count_expr (car args)) (quote +) 0)))
		"SUM" (match (car args)
			((symbol aggregate) agg_expr agg_reduce agg_neutral)
			(list (list agg_expr agg_reduce agg_neutral))
			((quote aggregate) agg_expr agg_reduce agg_neutral)
			(list (list agg_expr agg_reduce agg_neutral))
			((symbol aggregate) agg_expr agg_reduce agg_neutral agg_finalize)
			(list (list agg_expr agg_reduce agg_neutral agg_finalize))
			((quote aggregate) agg_expr agg_reduce agg_neutral agg_finalize)
			(list (list agg_expr agg_reduce agg_neutral agg_finalize))
			_ (begin
				(define descriptor (sql_aggregates "SUM"))
				(list (list (car args) (car descriptor) (cadr descriptor)))))
		"AVG" (begin
			(define sum_descriptor (sql_aggregates "SUM"))
			(list
				(list (car args) (car sum_descriptor) (cadr sum_descriptor))
				(list (sql_nonnull_count_expr (car args)) (quote +) 0)))
		"MAX" (list (list (car args) (quote max) nil))
		"MIN" (list (list (car args) (quote min) nil))
		"GROUP_CONCAT" (list (list
			(list (quote concat) (car args))
			(list (quote lambda) (list (quote a) (quote b))
				(list (quote if) (list (quote nil?) (quote a))
					(quote b)
					(list (quote concat) (quote a) (nth args 1) (quote b))))
			nil))
		_ (neumann_fail "untangle_query" "window function needs ORC stage"))))

(define window_aggregate_value_expr (lambda (input fn args ags stage_alias)
	(match fn
		"COUNT" (list (quote get_column) stage_alias false (aggregate_col_name_using input (car ags)) false)
		"SUM" (list (quote get_column) stage_alias false (aggregate_col_name_using input (car ags)) false)
		"AVG" (list (quote sql_avg_divide)
			(list (quote get_column) stage_alias false (aggregate_col_name_using input (car ags)) false)
			(list (quote get_column) stage_alias false (aggregate_col_name_using input (cadr ags)) false))
		"MAX" (list (quote get_column) stage_alias false (aggregate_col_name_using input (car ags)) false)
		"MIN" (list (quote get_column) stage_alias false (aggregate_col_name_using input (car ags)) false)
		"GROUP_CONCAT" (list (quote get_column) stage_alias false (aggregate_col_name_using input (car ags)) false)
		_ (neumann_fail "untangle_query" "window function needs ORC stage"))))

(define window_order_sort_dir (lambda (dir)
	(if (equal? dir >) true false)))

(define window_order_exprs (lambda (order_items)
	(map (coalesceNil order_items '()) (lambda (item)
		(match item
			'(expr _dir) expr
			_ (neumann_fail "untangle_query" "malformed window ORDER BY item"))))))

(define window_order_dirs_for_orc (lambda (order_items)
	(map (coalesceNil order_items '()) (lambda (item)
		(match item
			'(_expr dir) (window_order_sort_dir dir)
			_ (neumann_fail "untangle_query" "malformed window ORDER BY item"))))))

(define invert_window_order_dirs (lambda (dirs)
	(map (coalesceNil dirs '()) (lambda (dir) (not dir)))))

(define window_offset_arg (lambda (args)
	(begin
		(if (> (count args) 2)
			(neumann_fail "untangle_query" "window offset function accepts at most two arguments")
			true)
		(define offset (if (> (count args) 1) (nth args 1) 1))
		(if (not (number? offset))
			(neumann_fail "untangle_query" "window offset must be a numeric literal")
			true)
		(if (< offset 1)
			(neumann_fail "untangle_query" "window offset must be positive")
			true)
		offset)))

(define make_window_offset_mapfn (lambda (partition_cols value_col)
	(if (empty_list? partition_cols)
		(list (quote lambda)
			(list (quote $set) (quote $value))
			(runtime_cons_list_expr (list (quote $set) (quote $value))))
		(list (quote lambda)
			(merge (list (list (quote $set)) (map partition_cols (lambda (colname) (symbol colname))) (list (quote $value))))
			(list (quote cons)
				(if (single_source? partition_cols)
					(symbol (car partition_cols))
					(cons (quote list) (map partition_cols (lambda (colname) (symbol colname)))))
				(runtime_cons_list_expr (list (quote $set) (quote $value))))))))

(define make_window_offset_reducefn (lambda (offset partitioned)
	(if partitioned
		(list (quote lambda) (list (quote acc) (quote mapped) (quote partition_equivalent) (quote order_equivalent))
			(list (quote begin)
				(list (quote define) (quote row_partition) (list (quote car) (quote mapped)))
				(list (quote define) (quote payload) (list (quote cdr) (quote mapped)))
				(list (quote define) (quote writer) (list (quote car) (quote payload)))
				(list (quote define) (quote value) (list (quote cadr) (quote payload)))
				(list (quote define) (quote old_queue) (list (quote car) (quote acc)))
				(list (quote define) (quote prev_partition) (list (quote cadr) (quote acc)))
				(list (quote define) (quote same_partition)
					(list (quote and) (list (quote >) (list (quote count) (quote old_queue)) 0)
						(list (quote partition_equivalent) (quote row_partition) (quote prev_partition))))
				(list (quote define) (quote queue) (list (quote if) (quote same_partition) (quote old_queue) (list (quote list))))
				(list (quote define) (quote shifted) (list (quote if) (list (quote <) (list (quote count) (quote queue)) offset) nil (list (quote car) (quote queue))))
				(list (quote writer) (quote shifted))
				(list (quote define) (quote next_queue) (list (quote append) (quote queue) (quote value)))
				(list (quote define) (quote trimmed) (list (quote if) (list (quote >) (list (quote count) (quote next_queue)) offset) (list (quote cdr) (quote next_queue)) (quote next_queue)))
				(list (quote list) (quote trimmed) (quote row_partition))))
		(list (quote lambda) (list (quote acc) (quote mapped) (quote partition_equivalent) (quote order_equivalent))
			(list (quote begin)
				(list (quote define) (quote writer) (list (quote car) (quote mapped)))
				(list (quote define) (quote value) (list (quote cadr) (quote mapped)))
				(list (quote define) (quote shifted) (list (quote if) (list (quote <) (list (quote count) (quote acc)) offset) nil (list (quote car) (quote acc))))
				(list (quote writer) (quote shifted))
				(list (quote define) (quote next_queue) (list (quote append) (quote acc) (quote value)))
				(list (quote if) (list (quote >) (list (quote count) (quote next_queue)) offset) (list (quote cdr) (quote next_queue)) (quote next_queue)))))))

(define make_window_offset_orc_stage_rewrite (lambda (fn args over outer_sources ctx)
	(begin
		(if (or (not (equal? fn "LAG")) (empty_list? args))
			(if (or (not (equal? fn "LEAD")) (empty_list? args))
				(neumann_fail "untangle_query" "window offset function requires a value argument")
				true)
			true)
		(define condition (coalesceNil (uctx_get ctx (quote window-row-condition) true) true))
		(define local_sources (window_stage_sources outer_sources))
		(if (not (single_source? local_sources))
			(neumann_fail "untangle_query" "window offset ORC stage currently supports one base source")
			true)
		(match local_sources
			(cons src _rest) (match src (list alias _schema relation _outer _join declarations)
				(if (not (string? relation))
					(neumann_fail "untangle_query" "window offset ORC stage requires a base source")
					(match over (list partition_exprs order_items) (begin
						(if (empty_list? order_items)
							(neumann_fail "untangle_query" "window offset function requires ORDER BY")
							true)
						(define offset (window_offset_arg args))
						(define value_col (order_column_for_alias src (car args)))
						(define partition_cols (map partition_exprs (lambda (expr)
							(order_column_for_alias src expr))))
						(if (contains? partition_cols value_col)
							(neumann_fail "untangle_query" "window offset value column must not duplicate partition columns yet")
							true)
						(define order_cols (map (window_order_exprs order_items) (lambda (expr)
							(order_column_for_alias src expr))))
						(define order_dirs (window_order_dirs_for_orc order_items))
						(define sortdirs (merge (list
							(map partition_exprs (lambda (_expr) false))
							(if (equal? fn "LEAD") (invert_window_order_dirs order_dirs) order_dirs))))
						(define sortcols (merge (list partition_cols order_cols)))
						(define col (canonical_orc_column_name (toLower fn) src
							(list value_col sortcols sortdirs offset (count partition_exprs) (canonical_helper_expr_using src condition))))
						(define stage (make_window_stage
							(concat "window-" (toLower fn) ":" col)
							src
							col
							sortcols
							sortdirs
							(count partition_exprs)
							(merge (list partition_cols (list value_col)))
							(make_window_offset_mapfn partition_cols value_col)
							(make_window_offset_reducefn offset (not (empty_list? partition_exprs)))
							(if (empty_list? partition_exprs) (list (quote list)) (list (quote list) (list (quote list)) nil))
							(list
								(list (quote kind) (quote ordered-window))
								(list (quote condition) condition)
								(list (quote window_function) fn)
								(list (quote window_offset) offset)
								(list (quote window_value_column) value_col)
								(list (quote window_stream_sortdirs)
									(merge (list
										(map partition_exprs (lambda (_expr) false))
										order_dirs))))))
						(qp_any (list
							(list (quote get_column) alias false col false)
							(list stage)
							(list))))))
				_ (neumann_fail "untangle_query" "window offset ORC stage requires one source"))))))

(define window_rank_initial_state (lambda (fn)
	(if (equal? fn "DENSE_RANK")
		(list (quote list) 0 nil)
		(list (quote list) 0 0 nil))))

(define make_window_rank_mapfn (lambda (partition_cols order_cols)
	(begin
		(define order_key (if (single_source? order_cols)
			(symbol (car order_cols))
			(cons (quote list) (map order_cols (lambda (colname) (symbol colname))))))
		(if (empty_list? partition_cols)
			(list (quote lambda)
				(cons (quote $set) (map order_cols (lambda (colname) (symbol colname))))
				(runtime_cons_list_expr (list (quote $set) order_key)))
			(list (quote lambda)
				(merge (list
					(list (quote $set))
					(map partition_cols (lambda (colname) (symbol colname)))
					(map order_cols (lambda (colname) (symbol colname)))))
				(list (quote cons)
					(if (single_source? partition_cols)
						(symbol (car partition_cols))
						(cons (quote list) (map partition_cols (lambda (colname) (symbol colname)))))
					(runtime_cons_list_expr (list (quote $set) order_key))))))))

(define make_window_rank_inner_body (lambda (fn inner_state_expr order_key_expr writer_expr)
	(if (equal? fn "DENSE_RANK")
		(list
			(list (quote define) (quote dense_rank) (list (quote car) inner_state_expr))
			(list (quote define) (quote prev_key) (list (quote cadr) inner_state_expr))
			(list (quote define) (quote same_key) (list (quote and)
				(list (quote >) (quote dense_rank) 0)
				(list (quote order_equivalent) order_key_expr (quote prev_key))))
			(list (quote define) (quote new_rank) (list (quote if) (quote same_key) (quote dense_rank) (list (quote +) (quote dense_rank) 1)))
			(list writer_expr (quote new_rank))
			(list (quote list) (quote new_rank) order_key_expr))
		(list
			(list (quote define) (quote rank_value) (list (quote car) inner_state_expr))
			(list (quote define) (quote rownum) (list (quote cadr) inner_state_expr))
			(list (quote define) (quote prev_key) (list (quote car) (list (quote cdr) (list (quote cdr) inner_state_expr))))
			(list (quote define) (quote same_key) (list (quote and)
				(list (quote >) (quote rownum) 0)
				(list (quote order_equivalent) order_key_expr (quote prev_key))))
			(list (quote define) (quote new_rownum) (list (quote +) (quote rownum) 1))
			(list (quote define) (quote new_rank) (list (quote if) (quote same_key) (quote rank_value) (quote new_rownum)))
			(list writer_expr (quote new_rank))
			(list (quote list) (quote new_rank) (quote new_rownum) order_key_expr)))))

(define make_window_rank_reducefn (lambda (fn partitioned)
	(begin
		(define init (window_rank_initial_state fn))
		(if partitioned
			(list (quote lambda) (list (quote acc) (quote mapped) (quote partition_equivalent) (quote order_equivalent))
				(cons (quote begin)
					(merge (list
						(list
							(list (quote define) (quote row_partition) (list (quote car) (quote mapped)))
							(list (quote define) (quote payload) (list (quote cdr) (quote mapped)))
							(list (quote define) (quote writer) (list (quote car) (quote payload)))
							(list (quote define) (quote order_key) (list (quote cadr) (quote payload)))
							(list (quote define) (quote old_inner) (list (quote car) (quote acc)))
							(list (quote define) (quote prev_partition) (list (quote cadr) (quote acc)))
							(list (quote define) (quote same_partition)
								(list (quote and) (list (quote >) (list (quote car) (quote old_inner)) 0)
									(list (quote partition_equivalent) (quote row_partition) (quote prev_partition))))
							(list (quote define) (quote inner_state) (list (quote if) (quote same_partition) (quote old_inner) init)))
						(make_window_rank_inner_body fn (quote inner_state) (quote order_key) (quote writer))
						(list (list (quote list)
							(if (equal? fn "DENSE_RANK")
								(list (quote list) (quote new_rank) (quote order_key))
								(list (quote list) (quote new_rank) (quote new_rownum) (quote order_key)))
							(quote row_partition)))))))
			(list (quote lambda) (list (quote acc) (quote mapped) (quote partition_equivalent) (quote order_equivalent))
				(cons (quote begin)
					(merge (list
						(list
							(list (quote define) (quote writer) (list (quote car) (quote mapped)))
							(list (quote define) (quote order_key) (list (quote cadr) (quote mapped))))
						(make_window_rank_inner_body fn (quote acc) (quote order_key) (quote writer))))))))))

(define make_window_rank_orc_stage_rewrite (lambda (fn args over outer_sources ctx)
	(begin
		(if (not (empty_list? args))
			(neumann_fail "untangle_query" "rank window function does not accept arguments")
			true)
		(define condition (coalesceNil (uctx_get ctx (quote window-row-condition) true) true))
		(define local_sources (window_stage_sources outer_sources))
		(if (not (single_source? local_sources))
			(neumann_fail "untangle_query" "rank ORC stage currently supports one base source")
			true)
		(match local_sources
			(cons src _rest) (match src (list alias _schema relation _outer _join declarations)
				(if (not (string? relation))
					(neumann_fail "untangle_query" "rank ORC stage requires a base source")
					(match over (list partition_exprs order_items) (begin
						(if (empty_list? order_items)
							(neumann_fail "untangle_query" "rank window function requires ORDER BY")
							true)
						(define partition_cols (map partition_exprs (lambda (expr)
							(order_column_for_alias src expr))))
						(define order_cols (map (window_order_exprs order_items) (lambda (expr)
							(order_column_for_alias src expr))))
						(define sortcols (merge (list partition_cols order_cols)))
						(define sortdirs (merge (list
							(map partition_exprs (lambda (_expr) false))
							(window_order_dirs_for_orc order_items))))
						(define col (canonical_orc_column_name (toLower fn) src
							(list sortcols sortdirs (count partition_exprs) (canonical_helper_expr_using src condition))))
						(define stage (make_window_stage
							(concat "window-" (toLower fn) ":" col)
							src
							col
							sortcols
							sortdirs
							(count partition_exprs)
							(merge (list partition_cols order_cols))
							(make_window_rank_mapfn partition_cols order_cols)
							(make_window_rank_reducefn fn (not (empty_list? partition_exprs)))
							(if (empty_list? partition_exprs)
								(window_rank_initial_state fn)
								(list (quote list) (window_rank_initial_state fn) nil))
							(list (list (quote kind) (quote ordered-window))
								(list (quote condition) condition))))
						(qp_any (list
							(list (quote get_column) alias false col false)
							(list stage)
							(list))))))
				_ (neumann_fail "untangle_query" "rank ORC stage requires one source"))))))

/* A scalar literal SELECT with no source/filter/stage owns exactly one
row and one nonvolatile value. Every window row therefore has the same order
key. This is distinct from SQL's forbidden bare ORDER BY ordinal spelling. */
(define row_number_invariant_scalar_order? (lambda (expr)
	(match expr
		((symbol sql_type_expr) value _type _collation)
		(row_number_invariant_scalar_order? value)
		((symbol inner_select) query) (begin
			(define block (normalize_query_ast query))
			(and (query_block? block)
				(empty_list? (qb_sources block))
				(literal_true? (coalesceNil (qb_where block) true))
				(empty_list? (qb_group block)) (nil? (qb_having block))
				(empty_list? (qb_order block)) (nil? (qb_limit block)) (nil? (qb_offset block))
				(empty_list? (qb_hidden block)) (empty_list? (qb_stages block))
				(not (query_block_invocation_scope? block))
				(equal? (count (qb_fields block)) 2)
				(begin
					/* Type contracts describe the literal, not an evaluation step. */
					(define value (sql_type_formula '() (cadr (qb_fields block))))
					(or (number? value) (string? value) (nil? value)
						(expression_equal? value true) (expression_equal? value false)
						(logical_sql_null_literal? value)))))
		_ false)))

(define make_row_number_orc_stage_rewrite (lambda (args over outer_sources ctx)
	(begin
		(if (not (empty_list? args))
			(neumann_fail "untangle_query" "ROW_NUMBER does not accept arguments")
			true)
		(define condition (coalesceNil (uctx_get ctx (quote window-row-condition) true) true))
		(define local_sources (window_stage_sources outer_sources))
		(if (not (single_source? local_sources))
			(neumann_fail "untangle_query" "ROW_NUMBER ORC stage currently supports one base source")
			true)
		(match local_sources
			(cons src _rest) (match src (list alias _schema relation _outer _join declarations)
				(if (not (string? relation))
					(neumann_fail "untangle_query" "ROW_NUMBER ORC stage requires a base source")
					(match over (list partition_exprs order_items) (begin
						(if (empty_list? order_items)
							(neumann_fail "untangle_query" "ROW_NUMBER requires ORDER BY for ORC lowering")
							true)
						(define effective_orders (filter order_items (lambda (item)
							(not (row_number_invariant_scalar_order?
								(sql_type_formula outer_sources (car item)))))))
						(define partition_cols (map partition_exprs (lambda (expr)
							(order_column_for_alias src expr))))
						(define order_cols (map (window_order_exprs effective_orders) (lambda (expr)
							(order_column_for_alias src expr))))
						(define sortcols (merge (list partition_cols order_cols)))
						(if (empty_list? sortcols)
							(neumann_fail "untangle_query" "ROW_NUMBER invariant order needs a native partition key") true)
						(define sortdirs (merge (list
							(map partition_exprs (lambda (_expr) false))
							(window_order_dirs_for_orc effective_orders))))
						(define col (canonical_orc_column_name "row_number" src
							(list sortcols sortdirs (count partition_exprs) (canonical_helper_expr_using src condition))))
						(define stage (make_window_stage
							(concat "window-row-number:" col)
							src
							col
							sortcols
							sortdirs
							(count partition_exprs)
							partition_cols
							(if (empty_list? partition_exprs)
								(list (quote lambda) (list (quote $set))
									(list (quote cons) (symbol "$set") (list (quote list))))
								(list (quote lambda)
									(cons (quote $set) (map partition_cols (lambda (colname) (symbol colname))))
									(list (quote cons)
										(if (single_source? partition_cols)
											(symbol (car partition_cols))
											(cons (quote list) (map partition_cols (lambda (colname) (symbol colname)))))
										(list (quote cons) (symbol "$set") (list (quote list))))))
							(if (empty_list? partition_exprs)
								(list (quote lambda) (list (quote acc) (quote mapped) (quote partition_equivalent) (quote order_equivalent))
									(list (quote begin)
										(list (list (quote car) (quote mapped)) (list (quote +) (quote acc) 1))
										(list (quote +) (quote acc) 1)))
								(list (quote lambda) (list (quote acc) (quote mapped) (quote partition_equivalent) (quote order_equivalent))
									(list (quote begin)
										(list (quote define) (quote row_partition) (list (quote car) (quote mapped)))
										(list (quote define) (quote writer) (list (quote car) (list (quote cdr) (quote mapped))))
										(list (quote define) (quote prev_partition) (list (quote cadr) (quote acc)))
										(list (quote define) (quote inner_acc) (list (quote car) (quote acc)))
										(list (quote define) (quote eff_acc) (list (quote if)
											(list (quote and) (list (quote >) (quote inner_acc) 0)
												(list (quote partition_equivalent) (quote row_partition) (quote prev_partition)))
											(quote inner_acc)
											0))
										(list (quote writer) (list (quote +) (quote eff_acc) 1))
										(list (quote cons)
											(list (quote +) (quote eff_acc) 1)
											(list (quote cons) (quote row_partition) (list (quote list)))))))
							(if (empty_list? partition_exprs) 0 (list (quote list) 0 nil))
							(list (list (quote kind) (quote ordered-window))
								(list (quote condition) condition))))
						(list
							(list (quote get_column) alias false col false)
							(list stage)
							(list))))))
			_ (neumann_fail "untangle_query" "ROW_NUMBER ORC stage requires one source")))))

(define make_window_aggregate_stage_rewrite (lambda (fn args over ctx)
	(begin
		/* The owning query supplies its complete pre-window row relation.
		Joins affect multiplicity and membership even when the argument reads
		only one side; they cannot be reconstructed from column references. */
		(define row_input (uctx_get ctx 'window-row-input nil))
		(if (query_block? row_input) true
			(neumann_fail "untangle_query" "window aggregate requires its row input context"))
		(define local_sources (qb_sources row_input))
		(define src (if (empty_list? local_sources) nil (car local_sources)))
		(define schema (qb_schema row_input))
		(define alias (if (nil? src) nil (source_alias src)))
		(define derived_rewrites (uctx_get ctx 'derived-rewrites '()))
		(define rewrite_window_expr (lambda (expr)
			(sql_type_formula local_sources (canonical_column_expr_for_alias alias
				(rewrite_derived_ref_chain derived_rewrites expr)))))
		(define partition_exprs (map (nth over 0) rewrite_window_expr))
		(define canonical_args (map (coalesceNil args '()) rewrite_window_expr))
		(define condition (qb_where row_input))
		(define stages (qb_stages row_input))
		(define input_facts (qb_facts row_input))
		(define dependency_exprs (merge (list partition_exprs canonical_args (list condition))))
		(define dependency_hidden (merge (mapIndex dependency_exprs
			(lambda (index expr) (list (concat "__window_dependency_" index) expr)))))
		/* A bare native source retains its existing direct reduction. Every
		other input uses the same combined query/group reducer, with all source
		bindings, joins, predicates and stage declarations kept together. */
		(define stage_input (if (and (single_source? local_sources) (source_is_base_table? src)
			(not (source_outer? src)) (nil? (source_join_expr src))
			(expression_equal? condition true) (empty_list? stages))
			src
			(btw2025_decorrelate_query_block (make_query_block schema local_sources '() condition
				'() nil '() nil nil dependency_hidden stages input_facts) ctx)))
		(define ags (dedupe_aggregates_by_col (window_aggregate_descriptor fn canonical_args)))
		(define keys (if (empty_list? partition_exprs)
			'(1)
			(map partition_exprs (lambda (expr) (canonical_column_expr_for_alias alias expr)))))
		(define outer_domain (if (empty_list? partition_exprs)
			'()
			partition_exprs))
		(define stage_id (concat "window-agg:" (stable_structural_hash (list fn canonical_args keys stage_input) false)))
		(define stage (make_group_stage
			stage_id
			stage_input
			outer_domain
			keys
			ags
			nil
			'()
			'()
			nil nil
			(list
				(list (quote condition) true)
				(list (quote purpose) (quote window_partition_aggregate))
				(list (quote nulls_not_distinct) true)
				(list (quote merge-aggregate-extensions) true)
				(list (quote domain) outer_domain)
				(list (quote lookup-keys) outer_domain)
				(list (quote preserve_empty_domain) false)
				(list (quote null_semantics) (quote aggregate))
				(list (quote partition_by) keys)
				(list (quote result_max_rows_per_partition) 1))))
		(define stage_alias (exists_stage_alias stage_id))
		(define key_names (group_key_cols keys))
		(define source (list
			stage_alias
			schema
			(make_stage_output_relation stage_id)
			(stage_source_outer? local_sources)
			(make_exists_stage_join_condition stage_alias key_names outer_domain true) nil))
		(list
			(window_aggregate_value_expr stage_input fn canonical_args ags stage_alias)
			(list stage)
			(list source)))))

/* Binding has validated the complete expression before stage rewriting.
SCM decides whether the raw expression is constant, including lazy evaluation
and declared function foldability. Keep the original AST on failure; never feed
partially optimized runtime code back into logical IR. Stage lists remain intact
until the existing dependency-demand pass removes unused work. */
(define fold_bound_boolean_constants (lambda (head args)
	(begin
		(define expr (cons head args))
		(if (and
			(or (expr_head_and? head) (expr_head_or? head) (expr_head_not? head) (expr_head_sql_not? head))
			(reduce args (lambda (found arg) (or found (boolean_fold_true_literal? arg) (boolean_fold_false_literal? arg))) false))
			(try (lambda () (tryfold expr)) (lambda (_error) expr))
			expr))))

(define combine_stage_rewrite_results (lambda (head rewritten_args)
	(begin
		(define expr (fold_bound_boolean_constants head (map rewritten_args (lambda (item) (nth item 0)))))
		(define stages (unique_stages_by_id (merge (map rewritten_args (lambda (item) (nth item 1))))))
		(define sources (merge_unique (map rewritten_args (lambda (item) (nth item 2)))))
		(list expr stages sources))))

(define scalar_aggregate_without_neutral_cap (lambda (block)
	(if (and (query_block? block)
		(not (empty_list? (qb_sources block)))
		(empty_list? (qb_group block)) (nil? (qb_having block))
		(empty_list? (qb_order block)) (nil? (qb_offset block))
		(not (nil? (qb_limit block)))
		(int? (logical_window_literal_value (qb_limit block))) (>= (logical_window_literal_value (qb_limit block)) 1)
		(query_block_has_local_aggregates? block)
		(not (exists_query_has_window? block))
		(not (reduce (coalesceNil (qb_stages block) '()) (lambda (found stage)
			(or found (window_stage? stage))) false)))
		(make_query_block (qb_schema block) (qb_sources block)
			(qb_fields block) (qb_where block) (qb_group block) (qb_having block)
			(qb_order block) nil (qb_offset block) (qb_hidden block) (qb_stages block) (qb_facts block))
		block)))

(define untangle_scalar_subquery_with_stages (lambda (subquery outer_sources ctx output_index)
	(begin
		(define normalized (scalar_aggregate_without_neutral_cap (normalize_query_ast subquery)))
		(define sub_ctx (make_uctx ctx (list (list (quote outer-sources) outer_sources))))
		(define pending_info (uctx_get ctx (quote btw2025-current-info) nil))
		(define producer (untangle_query normalized sub_ctx))
		(define inner (if (union_block? producer)
			(logical_relation_projection_query producer outer_sources)
			/* Explicit groups and HAVING describe completed result rows, not a
			single global-aggregate default row. Count those rows only after the
			producer's grouping, filtering and window; retain the existing TOP1
			proof which already selects at most one complete grouped result. */
			(and (not (empty_list? (qb_group producer)))
				(not (empty_list? (btw2025_relation_outer_column_refs producer outer_sources))))
			(make_scalar_aggregate_stage_rewrite_using producer
				(list outer_sources subquery pending_info) true)
			(and (or (not (empty_list? (qb_group producer))) (not (nil? (qb_having producer))))
				(not (grouped_scalar_top_supported? producer outer_sources)))
			/* The new source must pass through ordinary derived-source
			production too: GROUP/HAVING becomes its normal typed stage output
			before the scalar consumer sees those completed result rows. */
			(untangle_query (logical_relation_projection_query producer outer_sources) sub_ctx)
			(and (empty_list? (qb_group producer)) (nil? (qb_having producer))
				(not (scalar_once_supported? producer))
				(or (not (empty_list? (qb_order producer)))
					(not (nil? (qb_limit producer))) (not (nil? (qb_offset producer)))))
			(logical_relation_projection_query producer outer_sources)
			producer))
		(if (query_block_no_from? inner)
			(list (untangle_zero_domain_subquery (quote inner_select) nil subquery ctx) '() '())
			(if (grouped_scalar_top_supported? inner outer_sources)
				(make_grouped_scalar_top_rewrite inner subquery)
				(if (empty_list? (extract_aggregates (query_block_first_expr inner)))
					(if (scalar_once_supported? inner)
						(make_scalar_once_stage_rewrite inner (list outer_sources subquery pending_info output_index))
						(make_scalar_single_stage_rewrite inner (list outer_sources subquery pending_info output_index)))
					(make_scalar_aggregate_stage_rewrite inner (list outer_sources subquery pending_info))))))))

(define untangle_exists_subquery_with_stages (lambda (subquery outer_sources ctx)
	(begin
		(define normalized (normalize_query_ast subquery))
		(define sub_ctx (make_uctx ctx (list (list (quote outer-sources) outer_sources))))
		(define pending_info (uctx_get ctx (quote btw2025-current-info) nil))
		(define producer (untangle_query normalized sub_ctx))
		/* Observe the scalar aggregate's completed row, including empty input.
		Only presence-neutral windows enter this profile. HAVING consumes the
		completed groups produced by the existing contextual row-domain owner;
		offsets and window functions retain their existing semantic boundary.
		Ordinary derived-source production adds no materialization boundary. */
		(define inner (if (and (query_block? normalized)
			(empty_list? (qb_group normalized))
			(or (nil? (qb_having normalized))
				(and (query_block? producer) (not (empty_list? (qb_sources producer))) (empty_list? (qb_group producer))))
			(exists_positive_window_without_offset? normalized)
			(not (exists_query_has_window? normalized))
			(query_block_has_local_aggregates? normalized))
			(begin
				(define completed (if (nil? (qb_having normalized)) producer
					(begin
						/* This global group publishes at most one completed row per
						caller, so a proven positive cap and order do not change
						presence. Keep HAVING on that completed row's own producer. */
						(define presence_input (make_query_block (qb_schema producer) (qb_sources producer)
							(qb_fields producer) (qb_where producer) (qb_group producer) (qb_having producer)
							'() nil (qb_offset producer) (qb_hidden producer) (qb_stages producer) (qb_facts producer)))
						(make_scalar_aggregate_stage_rewrite_using presence_input
							(list outer_sources subquery pending_info) true))))
				(if (nil? (qb_having normalized))
					(untangle_query (logical_relation_projection_query completed outer_sources) sub_ctx)
					completed))
			producer))
		(if (union_block? inner)
			(make_exists_union_stage_rewrite inner (list outer_sources subquery pending_info))
			(if (query_block_no_from? inner)
				(list (untangle_zero_domain_subquery (quote inner_select_exists) nil subquery ctx) '() '())
				(make_exists_stage_rewrite inner (list outer_sources subquery pending_info)))))))

(define untangle_not_exists_subquery_with_stages (lambda (subquery outer_sources ctx)
	(if (btw2025_defer_subquery_rewrite? subquery outer_sources ctx)
		(list
			(list (quote not) (make_dependent_subquery_marker (quote exists) nil subquery outer_sources))
			'()
			'())
		(begin
			(define rewritten (untangle_exists_subquery_with_stages subquery outer_sources ctx))
			(list
				(list (quote not) (nth rewritten 0))
				(nth rewritten 1)
				(nth rewritten 2))))))

(define untangle_in_subquery_with_stages (lambda (probe subquery outer_sources ctx)
	(begin
		(define rewritten_probe (nth (untangle_expr_with_stages probe outer_sources ctx) 0))
		(resolve_in_subquery_with_stages rewritten_probe subquery outer_sources ctx false))))

(define resolve_in_subquery_with_stages (lambda (rewritten_probe subquery outer_sources ctx semijoin_where)
	(begin
		(define normalized (normalize_query_ast subquery))
		(define sub_ctx (make_uctx ctx (list (list (quote outer-sources) outer_sources))))
		(define pending_info (uctx_get ctx (quote btw2025-current-info) nil))
		(define producer (untangle_query normalized sub_ctx))
		(define inner (if (and (union_block? producer)
			(or (not (empty_list? (union_order producer))) (not (nil? (union_limit producer)))
				(not (nil? (union_offset producer)))))
			(logical_relation_projection_query producer outer_sources) producer))
		(if (union_block? inner)
			(make_in_union_stage_rewrite rewritten_probe inner (list outer_sources subquery false semijoin_where pending_info))
			(if (query_block_no_from? inner)
				(list (untangle_zero_domain_subquery (quote inner_select_in) rewritten_probe subquery ctx) '() '())
				(make_in_stage_rewrite rewritten_probe inner (list outer_sources subquery false semijoin_where pending_info)))))))

(define resolve_not_in_subquery_with_stages (lambda (probe subquery outer_sources ctx)
	(begin
		(define normalized (normalize_query_ast subquery))
		(define sub_ctx (make_uctx ctx (list (list (quote outer-sources) outer_sources))))
		(define pending_info (uctx_get ctx (quote btw2025-current-info) nil))
		(define producer (untangle_query normalized sub_ctx))
		(define inner (if (and (union_block? producer)
			(or (not (empty_list? (union_order producer))) (not (nil? (union_limit producer)))
				(not (nil? (union_offset producer)))))
			(logical_relation_projection_query producer outer_sources) producer))
		(define rewritten_probe (nth (untangle_expr_with_stages probe outer_sources ctx) 0))
		(if (union_block? inner)
			(make_in_union_stage_rewrite rewritten_probe inner (list outer_sources subquery true false pending_info))
			(if (query_block_no_from? inner)
				(list (untangle_zero_domain_not_in_subquery rewritten_probe subquery ctx) '() '())
				(make_in_stage_rewrite rewritten_probe inner (list outer_sources subquery true false pending_info)))))))

/* In a positive WHERE predicate, NOT IN and NOT EXISTS are equivalent when
both compared values are guaranteed non-NULL. Expose that equivalence before
physical lowering so the existing presence-probe machinery can select
scan_exists instead of building both match and RHS-NULL group tables. ORDER,
LIMIT, OFFSET, grouping, and UNION are semantic barriers: pushing the equality
below any of them could change which membership rows the subquery returns. */
(define resolve_nonnull_not_in_where_with_stages (lambda (probe subquery outer_sources ctx)
	(begin
		(define normalized (normalize_query_ast subquery))
		(define sub_ctx (make_uctx ctx (list (list (quote outer-sources) outer_sources))))
		(define pending_info (uctx_get ctx (quote btw2025-current-info) nil))
		(define inner (untangle_query normalized sub_ctx))
		(define rewritten_probe (nth (untangle_expr_with_stages probe outer_sources ctx) 0))
		(if (and (query_block? inner)
			(and (empty_list? (qb_group inner))
				(and (nil? (qb_having inner))
					(and (empty_list? (qb_order inner))
						(and (nil? (qb_limit inner))
							(and (nil? (qb_offset inner))
								(equal? (count (qb_fields inner)) 2)))))))
			(begin
				(define inner_default (if (empty_list? (qb_sources inner)) nil
					(source_alias (car (qb_sources inner)))))
				(define rhs (query_block_first_expr inner))
				(if (and
					(expr_guaranteed_nonnull_from_sources? rewritten_probe outer_sources nil)
					(expr_guaranteed_nonnull_from_sources? rhs (qb_sources inner) inner_default))
					(begin
						(define exists_inner (membership_equality_input inner rewritten_probe))
						(define rewritten (make_exists_stage_rewrite exists_inner
							(list outer_sources (list (quote nonnull-not-in) subquery) pending_info)))
						(list (list (quote not) (nth rewritten 0))
							(nth rewritten 1) (nth rewritten 2)))
					nil))
			nil))))

(define direct_nonnull_not_in_where_rewrite (lambda (expr outer_sources ctx)
	(match expr
		((symbol not) ((symbol inner_select_in) probe subquery))
		(resolve_nonnull_not_in_where_with_stages probe subquery outer_sources ctx)
		((quote not) ((quote inner_select_in) probe subquery))
		(resolve_nonnull_not_in_where_with_stages probe subquery outer_sources ctx)
		((symbol not) ((quote inner_select_in) probe subquery))
		(resolve_nonnull_not_in_where_with_stages probe subquery outer_sources ctx)
		((quote not) ((symbol inner_select_in) probe subquery))
		(resolve_nonnull_not_in_where_with_stages probe subquery outer_sources ctx)
		_ nil)))

(define untangle_not_in_subquery_with_stages (lambda (probe subquery outer_sources ctx)
	(if (btw2025_defer_subquery_rewrite? subquery outer_sources ctx)
		(list (make_dependent_subquery_marker (quote not-in) probe subquery outer_sources) '() '())
		(resolve_not_in_subquery_with_stages probe subquery outer_sources ctx))))

(define direct_positive_in_term_rewrite_using (lambda (expr outer_sources ctx mode)
	(match expr
		((symbol sql_type_expr) formula type collation)
		/* The annotation does not change BOOLEAN truth, but is still part of
		the SQL result contract. Cross it only for this proven positive conjunct;
		OR truth-cloud, NOT, CASE and value consumers keep their existing owner. */
		(if (and (expression_equal? mode true)
			(equal? (sql_datatype_name type) "BOOLEAN"))
			(begin
				(define rewritten (direct_positive_in_term_rewrite_using
					formula outer_sources ctx mode))
				(if (nil? rewritten) nil
					(list (list 'sql_type_expr (nth rewritten 0) type collation)
						(nth rewritten 1) (nth rewritten 2))))
			nil)
		((quote sql_type_expr) formula type collation)
		(direct_positive_in_term_rewrite_using
			(list 'sql_type_expr formula type collation) outer_sources ctx mode)
		((symbol inner_select_in) probe subquery)
		(if (uctx_get ctx (quote defer-subquery-rewrites) false)
			(list (make_dependent_subquery_marker
				(if (string? mode) (quote in-where-truth) (quote in-where))
				probe subquery outer_sources) '() '())
			(begin
				(define rewritten_probe (nth (untangle_expr_with_stages probe outer_sources ctx) 0))
				(resolve_in_subquery_with_stages rewritten_probe subquery outer_sources ctx mode)))
		((quote inner_select_in) probe subquery)
		(if (uctx_get ctx (quote defer-subquery-rewrites) false)
			(list (make_dependent_subquery_marker
				(if (string? mode) (quote in-where-truth) (quote in-where))
				probe subquery outer_sources) '() '())
			(begin
				(define rewritten_probe (nth (untangle_expr_with_stages probe outer_sources ctx) 0))
				(resolve_in_subquery_with_stages rewritten_probe subquery outer_sources ctx mode)))
		_ nil)))

(define direct_positive_in_term_rewrite (lambda (expr outer_sources ctx)
	(direct_positive_in_term_rewrite_using expr outer_sources ctx true)))

(define where_conjunct_with_stages (lambda (expr outer_sources ctx)
	(begin
		(define direct_not_in (direct_nonnull_not_in_where_rewrite expr outer_sources ctx))
		(define direct_in (if (nil? direct_not_in)
			(direct_positive_in_term_rewrite expr outer_sources ctx)
			direct_not_in))
		(if (nil? direct_in)
			(positive_where_expr_with_stages expr outer_sources ctx)
			direct_in))))

/* AND and OR preserve positive WHERE truth context: SQL UNKNOWN rejects a row
just like FALSE. Descending only through this boolean cloud ensures NOT, CASE,
projection, and arbitrary scalar functions retain full IN/NOT IN null
semantics. New syntactic membership shapes should canonicalize here and reuse
membership_truth rather than adding another physical lowering path. */
(define positive_where_items_with_stages (lambda (items outer_sources ctx)
	(match items
		(cons item rest) (begin
			(define rewritten (positive_where_expr_with_stages item outer_sources ctx))
			(define tail (positive_where_items_with_stages rest outer_sources ctx))
			(list
				(cons (nth rewritten 0) (nth tail 0))
				(merge_unique (list (nth rewritten 1) (nth tail 1)))
				(merge_unique (list (nth rewritten 2) (nth tail 2)))))
		_ (list '() '() '()))))

(define positive_where_expr_with_stages (lambda (expr outer_sources ctx)
	(match expr
		/* This marker carries compile-time type/collation only. It must not turn
		a positive WHERE predicate into a projected three-valued expression.
		Preserve the annotation for the normal post-binding type compiler. */
		((symbol sql_type_expr) value datatype collation)
		(begin
			(define rewritten (positive_where_expr_with_stages value outer_sources ctx))
			(list (list (quote sql_type_expr) (nth rewritten 0) datatype collation)
				(nth rewritten 1) (nth rewritten 2)))
		_ (begin
			(define direct_in (direct_positive_in_term_rewrite_using
				expr outer_sources ctx "truth"))
			(if (not (nil? direct_in))
				direct_in
				(if (and (list? expr)
					(or
						(or (equal? (car expr) (quote and)) (equal? (car expr) (symbol "and")))
						(or (equal? (car expr) (quote or)) (equal? (car expr) (symbol "or")))))
					(begin
						(define rewritten (positive_where_items_with_stages (cdr expr) outer_sources ctx))
						(list
							(cons (car expr) (nth rewritten 0))
							(nth rewritten 1)
							(nth rewritten 2)))
					(untangle_expr_with_stages expr outer_sources ctx)))))))

(define untangle_where_with_stages (lambda (expr outer_sources ctx)
	(begin
		(define condition (coalesceNil expr true))
		(define terms (split_and_terms condition))
		(define rewritten_terms (map terms (lambda (term)
			(where_conjunct_with_stages term outer_sources ctx))))
		(list
			(combine_where_terms (map rewritten_terms (lambda (item) (nth item 0))) true)
			(merge_unique (map rewritten_terms (lambda (item) (nth item 1))))
			(merge_unique (map rewritten_terms (lambda (item) (nth item 2))))))))

(define btw2025_normalized_subquery_accessing_aliases (lambda (subquery outer_sources)
	(if (query_block? subquery)
		(btw2025_query_block_accessing_aliases subquery outer_sources)
		(if (union_block? subquery)
			(merge_unique (map (union_branches subquery) (lambda (branch)
				(btw2025_subquery_accessing_aliases branch outer_sources))))
			'()))))

(define btw2025_subquery_accessing_aliases (lambda (subquery outer_sources)
	(if (empty_list? outer_sources)
		'()
		(if (or (query_block? subquery) (union_block? subquery))
			(btw2025_normalized_subquery_accessing_aliases subquery outer_sources)
			(btw2025_normalized_subquery_accessing_aliases (normalize_query_ast subquery) outer_sources)))))

(define btw2025_defer_subquery_rewrite? (lambda (_subquery _outer_sources ctx)
	(uctx_get ctx (quote defer-subquery-rewrites) false)))

(define btw2025_pending_unnesting_info (lambda (subquery outer_sources handle parent ancestors)
	(begin
		(define normalized (if (or (query_block? subquery) (union_block? subquery))
			subquery
			(normalize_query_ast subquery)))
		(define accessing (btw2025_normalized_subquery_accessing_aliases normalized outer_sources))
		(make_btw2025_unnesting_info handle parent ancestors accessing '() accessing accessing '() '()))))

(define untangle_if_expr_with_stages (lambda (head args outer_sources ctx)
	(match args
		(cons condition (cons branch rest))
		(if (and (not (list? condition)) (equal? condition true))
			(untangle_expr_with_stages branch outer_sources ctx)
			(if (or (and (not (list? condition)) (equal? condition false)) (nil? condition))
				(match rest
					(cons fallback '()) (untangle_expr_with_stages fallback outer_sources ctx)
					_ (untangle_if_expr_with_stages head rest outer_sources ctx))
				(combine_stage_rewrite_results head
					(map args (lambda (item) (untangle_expr_with_stages item outer_sources ctx))))))
		_ (combine_stage_rewrite_results head
			(map args (lambda (item) (untangle_expr_with_stages item outer_sources ctx)))))))

(define rewrite_context_literals (lambda (expr ctx)
	(rewrite_derived_ref_chain
		(uctx_get ctx (quote derived-rewrites) '()) expr)))

(define untangle_expr_with_stages (lambda (expr outer_sources ctx)
	(match expr
		((symbol inner_select) subquery)
		(if (btw2025_defer_subquery_rewrite? subquery outer_sources ctx)
			(list (make_dependent_subquery_marker (quote scalar) nil
				(rewrite_context_literals subquery ctx) outer_sources) '() '())
			(untangle_scalar_subquery_with_stages subquery outer_sources ctx 0))
		((quote inner_select) subquery)
		(if (btw2025_defer_subquery_rewrite? subquery outer_sources ctx)
			(list (make_dependent_subquery_marker (quote scalar) nil
				(rewrite_context_literals subquery ctx) outer_sources) '() '())
			(untangle_scalar_subquery_with_stages subquery outer_sources ctx 0))
		((symbol inner_select_exists) subquery)
		(if (btw2025_defer_subquery_rewrite? subquery outer_sources ctx)
			(list (make_dependent_subquery_marker (quote exists) nil
				(rewrite_context_literals subquery ctx) outer_sources) '() '())
			(untangle_exists_subquery_with_stages subquery outer_sources ctx))
		((quote inner_select_exists) subquery)
		(if (btw2025_defer_subquery_rewrite? subquery outer_sources ctx)
			(list (make_dependent_subquery_marker (quote exists) nil
				(rewrite_context_literals subquery ctx) outer_sources) '() '())
			(untangle_exists_subquery_with_stages subquery outer_sources ctx))
		((symbol inner_select_in) probe subquery)
		(if (btw2025_defer_subquery_rewrite? subquery outer_sources ctx)
			(list (make_dependent_subquery_marker (quote in)
				(rewrite_context_literals probe ctx)
				(rewrite_context_literals subquery ctx) outer_sources) '() '())
			(untangle_in_subquery_with_stages probe subquery outer_sources ctx))
		((quote inner_select_in) probe subquery)
		(if (btw2025_defer_subquery_rewrite? subquery outer_sources ctx)
			(list (make_dependent_subquery_marker (quote in)
				(rewrite_context_literals probe ctx)
				(rewrite_context_literals subquery ctx) outer_sources) '() '())
			(untangle_in_subquery_with_stages probe subquery outer_sources ctx))
		((symbol not) ((symbol inner_select_exists) subquery))
		(untangle_not_exists_subquery_with_stages subquery outer_sources ctx)
		((quote not) ((quote inner_select_exists) subquery))
		(untangle_not_exists_subquery_with_stages subquery outer_sources ctx)
		((symbol not) ((quote inner_select_exists) subquery))
		(untangle_not_exists_subquery_with_stages subquery outer_sources ctx)
		((quote not) ((symbol inner_select_exists) subquery))
		(untangle_not_exists_subquery_with_stages subquery outer_sources ctx)
		((symbol not) ((symbol inner_select_in) probe subquery))
		(untangle_not_in_subquery_with_stages probe subquery outer_sources ctx)
		((quote not) ((quote inner_select_in) probe subquery))
		(untangle_not_in_subquery_with_stages probe subquery outer_sources ctx)
		((symbol not) ((quote inner_select_in) probe subquery))
		(untangle_not_in_subquery_with_stages probe subquery outer_sources ctx)
		((quote not) ((symbol inner_select_in) probe subquery))
		(untangle_not_in_subquery_with_stages probe subquery outer_sources ctx)
		((symbol window_func) fn args over)
		(begin
			(define window_sources (uctx_get ctx (quote local-sources) outer_sources))
			(if (equal? fn "ROW_NUMBER")
				(make_row_number_orc_stage_rewrite args over window_sources ctx)
				(if (or (equal? fn "LAG") (equal? fn "LEAD"))
					(make_window_offset_orc_stage_rewrite fn args over window_sources ctx)
					(if (or (equal? fn "RANK") (equal? fn "DENSE_RANK"))
						(make_window_rank_orc_stage_rewrite fn args over window_sources ctx)
						(make_window_aggregate_stage_rewrite fn args over ctx)))))
		(cons head tail) (if (equal? head (quote if))
			(untangle_if_expr_with_stages head tail outer_sources ctx)
			(combine_stage_rewrite_results head (map tail (lambda (item) (untangle_expr_with_stages item outer_sources ctx)))))
		_ (list expr '() '()))))

(define untangle_expr (lambda (expr ctx)
	(nth (untangle_expr_with_stages expr '() ctx) 0)))

(define untangle_fields_with_stages (lambda (fields outer_sources ctx)
	(match (coalesceNil fields '())
		(cons title (cons expr rest)) (begin
			(define rewritten (untangle_expr_with_stages expr outer_sources ctx))
			(define tail (untangle_fields_with_stages rest outer_sources ctx))
			(list
				(cons title (cons (nth rewritten 0) (nth tail 0)))
				(merge (list (nth rewritten 1) (nth tail 1)))
				(merge (list (nth rewritten 2) (nth tail 2)))))
		_ (list '() '() '()))))

(define untangle_expr_list_with_stages (lambda (exprs outer_sources ctx)
	(match (coalesceNil exprs '())
		(cons expr rest) (begin
			(define rewritten (untangle_expr_with_stages expr outer_sources ctx))
			(define tail (untangle_expr_list_with_stages rest outer_sources ctx))
			(list
				(cons (nth rewritten 0) (nth tail 0))
				(merge (list (nth rewritten 1) (nth tail 1)))
				(merge (list (nth rewritten 2) (nth tail 2)))))
		_ (list '() '() '()))))

(define untangle_order_with_stages (lambda (order_items outer_sources ctx)
	(match (coalesceNil order_items '())
		(cons item rest) (begin
			(define rewritten_item (match item
				'(expr dir) (begin
					(define rewritten_expr (untangle_expr_with_stages expr outer_sources ctx))
					(list (list (nth rewritten_expr 0) dir) (nth rewritten_expr 1) (nth rewritten_expr 2)))
				_ (list item '() '())))
			(define tail (untangle_order_with_stages rest outer_sources ctx))
			(list
				(cons (nth rewritten_item 0) (nth tail 0))
				(merge (list (nth rewritten_item 1) (nth tail 1)))
				(merge (list (nth rewritten_item 2) (nth tail 2)))))
		_ (list '() '() '()))))

(define untangle_fields (lambda (fields ctx)
	(match (coalesceNil fields '())
		(cons title (cons expr rest))
		(cons title (cons (untangle_expr expr ctx) (untangle_fields rest ctx)))
		_ '())))

/* SQL must repeat a scalar subquery when callers need several values from the
same correlated row. Preserve that syntax at the boundary, but represent the
shared relational work once: equivalent scalar LIMIT 1 backbones become one
logical stage with one aggregate output per demanded projection. Physical
carrier selection remains a later, per-stage cost decision. */
(define btw2025_scalar_bundle_candidate? (lambda (marker)
	(and (dependent_subquery_marker? marker)
		(and (equal? (dep_subquery_kind marker) (quote scalar))
			(begin
				(define subquery (normalize_query_ast (dep_subquery_query marker)))
				(and (query_block? subquery)
					(and (not (empty_list? (qb_sources subquery)))
						(and (equal? (count (qb_fields subquery)) 2)
							(and (equal? (logical_window_literal_value (qb_limit subquery)) 1)
								/* Bundled outputs are computed on the selected row before
								joining it to the caller. A projection that additionally
								reads the caller needs its own bound scalar probe. */
								(and (empty_list? (btw2025_expr_outer_column_refs (query_block_first_expr subquery)
									(qb_sources subquery) (dep_subquery_outer_sources marker)))
									(empty_list? (extract_aggregates (query_block_first_expr subquery)))
									/* A fresh nested predicate introduces invocation inputs
									before row selection. A merged FIRST projection cannot
									bind those inputs. Keep the individual caller probes. */
									(not (and (expr_contains_subquery? (qb_where subquery))
										(query_requires_fresh_invocation? (qb_where subquery) nil false)))))))))))))

(define btw2025_scalar_bundle_key (lambda (marker)
	(concat "scalar-bundle:"
		(serialize (list
			(dependent_subquery_scope_backbone (quote scalar) (dep_subquery_query marker))
			(dep_subquery_outer_sources marker))))))

(define btw2025_scalar_bundle_output_budget 16)

(define btw2025_scalar_markers_in_expr (lambda (expr)
	(match expr
		((symbol dependent-subquery) _kind _probe _subquery _outer_sources)
		(if (btw2025_scalar_bundle_candidate? expr) (list expr) '())
		((quote dependent-subquery) _kind _probe _subquery _outer_sources)
		(if (btw2025_scalar_bundle_candidate? expr) (list expr) '())
		(cons _head tail) (merge (map tail btw2025_scalar_markers_in_expr))
		_ '())))

(define btw2025_scalar_bundle_groups (lambda (markers)
	(reduce markers (lambda (groups marker)
		(begin
			(define key (btw2025_scalar_bundle_key marker))
			(define entries (qassoc_get groups key '()))
			(qassoc_set groups key
				(if (contains? entries marker) entries (merge entries (list marker))))))
		'())))

(define btw2025_scalar_bundle_alias_map (lambda (target candidate)
	(begin
		(define target_aliases (source_aliases (qb_sources target)))
		(define candidate_aliases (source_aliases (qb_sources candidate)))
		(if (not (equal? (count target_aliases) (count candidate_aliases)))
			(neumann_fail "untangle_query" "scalar bundle backbones expose different source arity")
			(map (produceN (count candidate_aliases)) (lambda (i)
				(list (nth candidate_aliases i) (nth target_aliases i))))))))

(define btw2025_scalar_bundle_fields (lambda (markers)
	(begin
		(define target (normalize_query_ast (dep_subquery_query (car markers))))
		(merge (mapIndex markers (lambda (i marker)
			(begin
				(define candidate (normalize_query_ast (dep_subquery_query marker)))
				(list
					(concat "__scalar_bundle_" i)
					(rewrite_stage_graph_expr
						(btw2025_scalar_bundle_alias_map target candidate)
						'()
						(query_block_first_expr candidate))))))))))

(define btw2025_scalar_bundle_query (lambda (markers)
	(begin
		(define target (normalize_query_ast (dep_subquery_query (car markers))))
		(make_query_block
			(qb_schema target)
			(qb_sources target)
			(btw2025_scalar_bundle_fields markers)
			(qb_where target)
			(qb_group target)
			(qb_having target)
			(qb_order target)
			(qb_limit target)
			(qb_offset target)
			(qb_hidden target)
			(qb_stages target)
			(qassoc_set (qb_facts target) 'scalar_bundle true)))))

(define btw2025_scalar_bundle_marker_index (lambda (markers marker index)
	(match markers
		(cons current rest) (if (equal? current marker)
			index
			(btw2025_scalar_bundle_marker_index rest marker (+ index 1)))
		_ 0)))

(define btw2025_bundle_scalar_marker (lambda (marker groups)
	(if (not (btw2025_scalar_bundle_candidate? marker))
		marker
		(begin
			(define markers (qassoc_get groups (btw2025_scalar_bundle_key marker) '()))
			/* Very wide demand sets are cheaper through the existing canonical
			stage merger: it deduplicates equivalent outputs before recipe emission.
			Keep bundling focused on the compact multi-column row lookups for which it
			removes relational work without inflating the generated program. */
			(if (or (<= (count markers) 1)
				(> (count markers) btw2025_scalar_bundle_output_budget))
				marker
				(make_dependent_subquery_marker
					(quote scalar-output)
					(btw2025_scalar_bundle_marker_index markers marker 0)
					(btw2025_scalar_bundle_query markers)
					(dep_subquery_outer_sources marker)))))))

(define btw2025_bundle_scalar_markers_in_expr (lambda (expr groups)
	(match expr
		((symbol dependent-subquery) _kind _probe _subquery _outer_sources)
		(btw2025_bundle_scalar_marker expr groups)
		((quote dependent-subquery) _kind _probe _subquery _outer_sources)
		(btw2025_bundle_scalar_marker expr groups)
		(cons head tail) (cons head
			(map tail (lambda (item) (btw2025_bundle_scalar_markers_in_expr item groups))))
		_ expr)))

(define btw2025_bundle_scalar_markers_in_block (lambda (block)
	(begin
		(define marker_scope (list
			(map (qb_sources block) source_join_expr)
			(qb_fields block)
			(qb_where block)
			(qb_group block)
			(qb_having block)
			(qb_order block)
			(qb_hidden block)))
		(define groups (btw2025_scalar_bundle_groups
			(btw2025_scalar_markers_in_expr marker_scope)))
		(define rewrite (lambda (expr) (btw2025_bundle_scalar_markers_in_expr expr groups)))
		(define rewritten_sources (map (qb_sources block) (lambda (src)
			(source_with_join_expr src (rewrite (source_join_expr src))))))
		(define rewritten_fields (rewrite (qb_fields block)))
		(make_query_block
			(qb_schema block)
			rewritten_sources
			rewritten_fields
			(rewrite (qb_where block))
			(rewrite (qb_group block))
			(rewrite (qb_having block))
			(rewrite (qb_order block))
			(qb_limit block)
			(qb_offset block)
			(rewrite (qb_hidden block))
			(qb_stages block)
			(qb_facts block)))))

(define btw2025_resolve_dependent_subquery (lambda (marker ctx)
	(begin
		(define kind (dep_subquery_kind marker))
		(define probe (dep_subquery_probe marker))
		(define subquery (dep_subquery_query marker))
		/* Derived projection substitution can introduce a reference to an output
		already produced in this caller block after the marker captured SQL names.
		Use those actual source entries, never arbitrary stages from a catalog. */
		(define outer_sources (merge_unique (list
			(dep_subquery_outer_sources marker)
			(filter (uctx_get ctx (quote local-sources) '()) source_is_stage_output?))))
		(define parent (uctx_get ctx (quote btw2025-current-handle) nil))
		(define parent_ancestors (uctx_get ctx (quote btw2025-ancestor-handles) '()))
		(define current_ancestors (if (nil? parent) '() (cons parent parent_ancestors)))
		(define current_handle (concat "djoin:" (stable_structural_hash (list
			kind
			(dependent_subquery_scope_backbone kind subquery)
			outer_sources) false)))
		(define current_info (btw2025_pending_unnesting_info subquery outer_sources current_handle parent current_ancestors))
		(define resolve_ctx (make_uctx ctx (list
			(list (quote defer-subquery-rewrites) true)
			(list (quote btw2025-current-handle) current_handle)
			(list (quote btw2025-ancestor-handles) current_ancestors)
			(list (quote btw2025-current-info) current_info))))
		(match kind
			(symbol scalar)
			(untangle_scalar_subquery_with_stages subquery outer_sources resolve_ctx 0)
			(symbol scalar-output)
			(untangle_scalar_subquery_with_stages subquery outer_sources resolve_ctx probe)
			(symbol exists)
			(untangle_exists_subquery_with_stages subquery outer_sources resolve_ctx)
			(symbol in)
			(begin
				(define probe_result (btw2025_decorrelate_expr_with_stages probe ctx))
				(define in_result (resolve_in_subquery_with_stages (nth probe_result 0) subquery outer_sources resolve_ctx false))
				(list
					(nth in_result 0)
					(unique_stages_by_id (merge (list (nth probe_result 1) (nth in_result 1))))
					(merge_unique (list (nth probe_result 2) (nth in_result 2)))))
			(symbol in-where)
			(begin
				(define probe_result (btw2025_decorrelate_expr_with_stages probe ctx))
				(define in_result (resolve_in_subquery_with_stages (nth probe_result 0) subquery outer_sources resolve_ctx true))
				(list
					(nth in_result 0)
					(unique_stages_by_id (merge (list (nth probe_result 1) (nth in_result 1))))
					(merge_unique (list (nth probe_result 2) (nth in_result 2)))))
			(symbol in-where-truth)
			(begin
				(define probe_result (btw2025_decorrelate_expr_with_stages probe ctx))
				(define in_result (resolve_in_subquery_with_stages (nth probe_result 0) subquery outer_sources resolve_ctx "truth"))
				(list
					(nth in_result 0)
					(unique_stages_by_id (merge (list (nth probe_result 1) (nth in_result 1))))
					(merge_unique (list (nth probe_result 2) (nth in_result 2)))))
			(symbol not-in)
			(begin
				(define probe_result (btw2025_decorrelate_expr_with_stages probe ctx))
				(define in_result (resolve_not_in_subquery_with_stages (nth probe_result 0) subquery outer_sources resolve_ctx))
				(list
					(nth in_result 0)
					(unique_stages_by_id (merge (list (nth probe_result 1) (nth in_result 1))))
					(merge_unique (list (nth probe_result 2) (nth in_result 2)))))
			_ (neumann_fail "untangle_query" "unknown dependent subquery marker")))))

(define btw2025_dependent_marker_key (lambda (expr)
	/* This compile-local memo distinguishes actual operator values too. */
	(if (dependent_subquery_marker? expr)
		(if (equal? (dep_subquery_kind expr) (quote scalar-output))
			(concat "dependent-bundle:" (stable_structural_hash (list
				(dep_subquery_kind expr)
				(dep_subquery_query expr)
				(dep_subquery_outer_sources expr)) true))
			(concat "dependent:" (stable_structural_hash expr true)))
		nil)))

(define btw2025_cached_dependent_rewrite (lambda (marker rewritten)
	(if (and (equal? (dep_subquery_kind marker) (quote scalar-output))
		(>= (count rewritten) 4))
		(list
			(nth (nth rewritten 3) (dep_subquery_probe marker))
			(nth rewritten 1)
			(nth rewritten 2)
			(nth rewritten 3))
		rewritten)))

(define btw2025_decorrelate_marked_exprs_using (lambda (exprs ctx resolved)
	(match exprs
		(cons expr rest) (begin
			(define current (btw2025_decorrelate_marked_expr_using expr ctx resolved))
			(define tail (btw2025_decorrelate_marked_exprs_using rest ctx (nth current 1)))
			(list (cons (nth current 0) (nth tail 0)) (nth tail 1)))
		_ (list '() resolved))))

(define btw2025_decorrelate_marked_expr_using (lambda (expr ctx resolved)
	(begin
		(define key (btw2025_dependent_marker_key expr))
		(if (and (not (nil? key)) (has_assoc? resolved key))
			(list (btw2025_cached_dependent_rewrite expr (resolved key)) resolved)
			(match expr
				((symbol dependent-subquery) _kind _probe _subquery _outer_sources) (begin
					(define rewritten (btw2025_resolve_dependent_subquery expr ctx))
					(list rewritten (set_assoc resolved key rewritten)))
				((quote dependent-subquery) _kind _probe _subquery _outer_sources) (begin
					(define rewritten (btw2025_resolve_dependent_subquery expr ctx))
					(list rewritten (set_assoc resolved key rewritten)))
				(cons head tail) (begin
					(define rewritten_tail (btw2025_decorrelate_marked_exprs_using tail ctx resolved))
					(list
						(combine_stage_rewrite_results head (nth rewritten_tail 0))
						(nth rewritten_tail 1)))
				_ (list (list expr '() '()) resolved))))))

(define btw2025_decorrelate_expr_using (lambda (expr ctx resolved)
	(if (expr_contains_dependent_subquery_marker? expr)
		(btw2025_decorrelate_marked_expr_using expr ctx resolved)
		(list (list expr '() '()) resolved))))

(define btw2025_decorrelate_expr_with_stages (lambda (expr ctx)
	(nth (btw2025_decorrelate_expr_using expr ctx '()) 0)))

(define btw2025_decorrelate_field_expr_using (lambda (expr ctx resolved)
	(btw2025_decorrelate_expr_using expr ctx resolved)))

(define btw2025_decorrelate_fields_with_stages_using (lambda (fields ctx resolved)
	(match (coalesceNil fields '())
		(cons title (cons expr rest)) (begin
			(define current (btw2025_decorrelate_field_expr_using expr ctx resolved))
			(define rewritten (nth current 0))
			(define tail (btw2025_decorrelate_fields_with_stages_using rest ctx (nth current 1)))
			(list
				(cons title (cons (nth rewritten 0) (nth tail 0)))
				(merge (list (nth rewritten 1) (nth tail 1)))
				(merge (list (nth rewritten 2) (nth tail 2)))
				(nth tail 3)))
		_ (list '() '() '() resolved))))

(define btw2025_decorrelate_order_with_stages_using (lambda (order_items ctx resolved)
	(match (coalesceNil order_items '())
		(cons item rest) (begin
			(define rewritten_item (match item
				'(expr dir) (begin
					(define current (btw2025_decorrelate_expr_using expr ctx resolved))
					(define rewritten_expr (nth current 0))
					(list (list (nth rewritten_expr 0) dir)
						(nth rewritten_expr 1) (nth rewritten_expr 2) (nth current 1)))
				_ (list item '() '() resolved)))
			(define tail (btw2025_decorrelate_order_with_stages_using
				rest ctx (nth rewritten_item 3)))
			(list
				(cons (nth rewritten_item 0) (nth tail 0))
				(merge (list (nth rewritten_item 1) (nth tail 1)))
				(merge (list (nth rewritten_item 2) (nth tail 2)))
				(nth tail 3)))
		_ (list '() '() '() resolved))))

(define btw2025_decorrelate_expr_list_with_stages_using (lambda (exprs ctx resolved)
	(match (coalesceNil exprs '())
		(cons expr rest) (begin
			(define current (btw2025_decorrelate_expr_using expr ctx resolved))
			(define rewritten (nth current 0))
			(define tail (btw2025_decorrelate_expr_list_with_stages_using rest ctx (nth current 1)))
			(list
				(cons (nth rewritten 0) (nth tail 0))
				(merge (list (nth rewritten 1) (nth tail 1)))
				(merge (list (nth rewritten 2) (nth tail 2)))
				(nth tail 3)))
		_ (list '() '() '() resolved))))

(define btw2025_decorrelate_source_with_stages_using (lambda (src ctx resolved)
	(begin
		(define current (btw2025_decorrelate_expr_using (source_join_expr src) ctx resolved))
		(define rewritten_join (nth current 0))
		(define generated_sources (nth rewritten_join 2))
		(define nested_sources (filter generated_sources (lambda (generated)
			(expr_refs_alias? (source_alias src) (source_alias src)
				(source_join_expr generated)))))
		(list
			(merge_unique (list generated_sources (list (source_with_join_expr src (nth rewritten_join 0)))))
			(nth rewritten_join 1)
			'()
			(nth current 1)
			(if (empty_list? nested_sources)
				'()
				(list (list
					(list (quote parent) (source_alias src))
					(list (quote children) (source_aliases nested_sources)))))))))

(define btw2025_decorrelate_sources_with_stages_using (lambda (sources ctx resolved)
	(match (coalesceNil sources '())
		(cons src rest) (begin
			(define rewritten_src (btw2025_decorrelate_source_with_stages_using src ctx resolved))
			(define tail (btw2025_decorrelate_sources_with_stages_using rest ctx (nth rewritten_src 3)))
			(list
				(merge (list (nth rewritten_src 0) (nth tail 0)))
				(merge (list (nth rewritten_src 1) (nth tail 1)))
				(merge (list (nth rewritten_src 2) (nth tail 2)))
				(nth tail 3)
				(merge (list (nth rewritten_src 4) (nth tail 4)))))
		_ (list '() '() '() resolved '()))))

/* MySQL permits a non-grouped output column to select a representative row.
Joined aliases are local row bindings, not extra correlation dimensions. Turn
such values into first-value aggregates while the complete logical source
scope is available, before inlining can replace their projection references
with correlated lookup outputs. Actual outer references remain external
dependencies. Keep the existing rejection of loose base-row and scalar-stage
outputs: this normalization covers joined and derived projection values. */
(define group_representative_expr (lambda (sources alias key_index expr resolved)
	(if (not (nil? (lookup_group_key_index key_index resolved)))
		expr
		(match expr
			((symbol aggregate) _value _reduce _neutral) expr
			((quote aggregate) _value _reduce _neutral) expr
			((symbol aggregate) _value _reduce _neutral _finalize) expr
			((quote aggregate) _value _reduce _neutral _finalize) expr
			((symbol count_distinct) _value) expr
			((quote count_distinct) _value) expr
			((symbol group_concat_distinct) _value _separator) expr
			((quote group_concat_distinct) _value _separator) expr
			((quote quote) _value) expr
			(cons (symbol inner_select) _query) expr
			(cons (quote inner_select) _query) expr
			((symbol get_column) tblvar _ col _) (if
				(not (nil? (find sources (lambda (src)
					(equal? (source_alias src) (resolve_column_alias tblvar alias))) nil)))
				(list (quote aggregate) expr (scalar_once_reduce_first) nil)
				expr)
			((quote get_column) tblvar _ col _) (if
				(not (nil? (find sources (lambda (src)
					(equal? (source_alias src) (resolve_column_alias tblvar alias))) nil)))
				(list (quote aggregate) expr (scalar_once_reduce_first) nil)
				expr)
			(cons head tail) (cons head (map (zip tail (cdr resolved)) (lambda (pair)
				(group_representative_expr sources alias key_index (car pair) (cadr pair)))))
			_ expr))))

(define normalize_group_representatives (lambda (raw_block)
	(if (not (equal? (qassoc_get (qb_facts raw_block) (quote group_projection_mode) nil)
		(quote representative)))
		raw_block
		(begin
			/* This phase owns the marker. Do not copy it into generated domains
			or helper identities after its semantics have become aggregates. */
			(define facts (filter (qb_facts raw_block) (lambda (entry)
				(not (equal? (car entry) (quote group_projection_mode))))))
			(define block (append (slice raw_block 0 12) facts))
			(if (empty_list? (qb_sources block)) block (begin
				(define alias (source_alias (car (qb_sources block))))
				(define sources (filter (qb_sources block) (lambda (src)
					(and (or (not (equal? (source_alias src) alias))
						(query_block? (source_relation src)))
						(not (source_is_stage_output? src))))))
				/* A base-only aggregate has no eligible representative. Avoid
				canonical trees and structural indexes on this common no-op path. */
				(if (or (empty_list? sources)
					(not (or (not (empty_list? (qb_group block)))
						(query_block_has_local_aggregates? block)))) block (begin
						(define canonical (lambda (expr) (canonical_column_expr_for_alias alias expr)))
						(define fields (extract_assoc (qb_fields block) (lambda (title expr) (list title expr))))
						(define hidden (extract_assoc (qb_hidden block) (lambda (title expr) (list title expr))))
						(define field_roots (map fields (lambda (field) (canonical (cadr field)))))
						(define hidden_roots (map hidden (lambda (field) (canonical (cadr field)))))
						(define having_root (canonical (qb_having block)))
						(define key_index (make_group_key_index (map (qb_group block) canonical)
							(merge (list field_roots hidden_roots (list having_root)))))
						(define rewrite_fields (lambda (original resolved)
							(merge (map (zip original resolved) (lambda (pair)
								(list (car (car pair)) (group_representative_expr sources alias key_index
									(cadr (car pair)) (cadr pair))))))))
						(make_query_block (qb_schema block) (qb_sources block)
							(rewrite_fields fields field_roots)
							(qb_where block) (qb_group block)
							(group_representative_expr sources alias key_index (qb_having block) having_root)
							(qb_order block) (qb_limit block) (qb_offset block)
							(rewrite_fields hidden hidden_roots)
							(qb_stages block) (qb_facts block))))))))))

(define btw2025_decorrelate_query_block (lambda (block ctx)
	(begin
		(define bundled (btw2025_bundle_scalar_markers_in_block block))
		/* This completed local source cut owns the marker consumers below.
		Nested query blocks install their own cut before resolving their markers. */
		(define ctx (make_uctx ctx (list (list (quote local-sources) (qb_sources bundled)))))
		(define source_result (btw2025_decorrelate_sources_with_stages_using (qb_sources bundled) ctx '()))
		(define sources (nth source_result 0))
		(define source_stages (nth source_result 1))
		(define source_stage_sources (nth source_result 2))
		(define where_state (btw2025_decorrelate_expr_using
			(qb_where bundled) ctx (nth source_result 3)))
		(define where_result (nth where_state 0))
		(define field_result (btw2025_decorrelate_fields_with_stages_using
			(qb_fields bundled) ctx (nth where_state 1)))
		(define group_result (btw2025_decorrelate_expr_list_with_stages_using
			(qb_group bundled) ctx (nth field_result 3)))
		(define having_state (btw2025_decorrelate_expr_using
			(qb_having bundled) ctx (nth group_result 3)))
		(define having_result (nth having_state 0))
		(define order_result (btw2025_decorrelate_order_with_stages_using
			(qb_order bundled) ctx (nth having_state 1)))
		(define hidden_result (btw2025_decorrelate_fields_with_stages_using
			(qb_hidden bundled) ctx (nth order_result 3)))
		(make_query_block
			(qb_schema bundled)
			(merge_unique (list sources source_stage_sources (nth where_result 2) (nth field_result 2) (nth group_result 2) (nth having_result 2) (nth order_result 2) (nth hidden_result 2)))
			(nth field_result 0)
			(nth where_result 0)
			(nth group_result 0)
			(nth having_result 0)
			(nth order_result 0)
			(qb_limit bundled)
			(qb_offset bundled)
			(nth hidden_result 0)
			(unique_stages_by_id (merge (list (qb_stages bundled) source_stages (nth where_result 1) (nth field_result 1) (nth group_result 1) (nth having_result 1) (nth order_result 1) (nth hidden_result 1))))
			(qassoc_set (qb_facts bundled)
				(quote join_relation_units)
				(merge_unique (list
					(qassoc_get (qb_facts bundled) (quote join_relation_units) '())
					(nth source_result 4))))))))

(define field_expr_by_title (lambda (fields title ignorecase)
	(match (coalesceNil fields '())
		(cons current_title (cons expr rest)) (if (if ignorecase (equal?? current_title title) (equal? current_title title))
			/* A present NULL is an expression, not the missing-field sentinel. */
			(if (nil? expr) (sql_null_literal) expr)
			(field_expr_by_title rest title ignorecase))
		_ nil)))

/* Star qualifiers carry the same exact/folded identifier contract as ordinary
column references. Resolve that contract before a derived export catalog loses
its original source scope; never infer it from the alias spelling. */
(define star_expr_matches_source? (lambda (expr src)
	(match expr
		((symbol sql_compile_column) _compiler column) (star_expr_matches_source? column src)
		((symbol get_column) alias ignorecase "*" _)
		(or (nil? alias) (source_alias_matches? src (source_alias src) alias ignorecase))
		((quote get_column) alias ignorecase "*" _)
		(or (nil? alias) (source_alias_matches? src (source_alias src) alias ignorecase))
		_ false)))

(define star_expr? (lambda (expr)
	(match expr
		((symbol sql_compile_column) _compiler column) (star_expr? column)
		((symbol get_column) _ _ "*" _) true
		((quote get_column) _ _ "*" _) true
		_ false)))

/* Star expansion must use each source's SQL-visible exported columns. A source
may be a base table, table function, query block, or union; consulting only the
base-table schema silently produces empty result metadata for derived.*. */
(define public_native_star_column_names (lambda (names)
	(filter names (lambda (name) (not (internal_column_name? name))))))

(define source_star_column_names (lambda (src)
	(begin
		(define names (binding_source_columns src))
		(if (string? (normalize_query_ast (source_relation src)))
			(public_native_star_column_names names) names))))

(define expand_star_for_sources (lambda (sources expr)
	(match expr
		((symbol sql_compile_column) compiler column)
		(map_assoc (expand_star_for_sources sources column) (lambda (_title reference)
			(list (quote sql_compile_column) compiler reference)))
		_ (merge (map (coalesceNil sources '()) (lambda (src)
			(if (star_expr_matches_source? expr src)
				(merge (map (source_star_column_names src) (lambda (col)
					(list col (list (quote get_column) (source_alias src) false col false)))))
				'())))))))

/* A qualified wildcard follows its nearest lexical source. An unqualified
star never adds an enclosing query's columns to this block's export directory. */
(define star_expr_qualified? (lambda (expression) (match expression
	((symbol sql_compile_column) _compiler column) (star_expr_qualified? column)
	((symbol get_column) alias _case "*" _column_case) (not (nil? alias))
	_ false)))
(define star_sources_in_scope (lambda (sources outer_sources expression)
	(if (or (not (star_expr_qualified? expression))
		(not (empty_list? (filter sources (lambda (source) (star_expr_matches_source? expression source))))))
		sources outer_sources)))

/* Keep an explicit projection intact. If it contains stars, expand
them in export order and concatenate once, preserving duplicate titles. */
(define expand_query_block_fields (lambda (sources fields outer_sources)
	(begin
		(define projection (coalesceNil fields '()))
		(if (nil? (find_assoc projection (lambda (_title expr) (star_expr? expr))))
			projection
			(merge (extract_assoc projection (lambda (title expr)
				(if (star_expr? expr)
					(expand_star_for_sources (star_sources_in_scope sources outer_sources expr) expr)
					(list title expr)))))))))

/* Hidden UNION exports carry ordering inputs between its native branch
producers and merge. They are logical columns, never part of the SQL schema. */
(define union_hidden_output (lambda (block)
	(qassoc_get (union_facts block) (quote hidden-output) '())))
(define union_visible_fields (lambda (block fields)
	(merge (extract_assoc fields (lambda (title expression)
		(if (has? (union_hidden_output block) title) '() (list title expression)))))))

/* Derived relations expose their projection, not every column of the base
sources that replace them during logical flattening. Expand stars before the
parent builds its binding catalog: the star marker is not an exported column.
Keep that SQL scope available while nested queries are decorrelated. */
(define query_block_export_sources (lambda (block)
	(begin
		(define order (qassoc_get (qb_facts block) 'source_export_order nil))
		(if (nil? order) (qb_sources block)
			(map order (lambda (name)
				(find (qb_sources block) (lambda (src) (equal? (source_alias src) name)) nil)))))))

/* Set expressions inherit their execution database through their first
branch, including nested sets with an independent row window. A set mode is
never a database identifier. All callers consume this canonical shape owner. */
(define logical_relation_schema (lambda (relation)
	(if (query_block? relation) (qb_schema relation)
		(union_block? relation) (match (union_branches relation)
			(cons branch _rest) (logical_relation_schema branch)
			_ (neumann_fail "query_schema" "UNION requires a branch to identify its database"))
		(neumann_fail "query_schema" "expected a canonical query-block or union-block"))))

(define logical_relation_fields (lambda (relation outer_sources)
	(begin
		(define normalized (normalize_query_ast relation))
		(if (query_block? normalized)
			(expand_query_block_fields (query_block_export_sources normalized) (qb_fields normalized) outer_sources)
			(if (union_block? normalized)
				(match (union_branches normalized)
					(cons branch _rest) (union_visible_fields normalized (logical_relation_fields branch outer_sources))
					_ '())
				'())))))

/* Bind SQL names while query-block scopes and derived projections are still
logical relations. Later rewrites may flatten those relations, but must no
longer decide which scope an unqualified name belongs to. Scope lists are
ordered from the innermost query block to the outermost one.

Each entry stores the SQL-visible alias, its alpha-renamed logical source, and
a precomputed export catalog. The SQL alias is only a scoped spelling; the
source alias is the stable identity consumed by all later planner phases. */
(define binding_field_titles (lambda (fields)
	(extract_assoc (coalesceNil fields '()) (lambda (title _expr) title))))

(define binding_source_columns (lambda (src)
	(begin
		(define relation (normalize_query_ast (source_relation src)))
		(if (or (string? relation) (local_relation_reference? relation)
			(stage_output_relation? relation))
			(map (source_columns src) (lambda (column) (column "Field")))
			(if (table_function_relation? relation)
				(table_function_columns relation)
				(if (row_domain_relation? relation)
					(row_domain_columns relation)
					(binding_field_titles (logical_relation_fields relation '()))))))))

/* A wildcard consumes the ordered public column directory, including columns
which do not exist yet. Guard that declaration through the ordinary compile
accumulator: point-column guards cannot detect a later ADD. Neither shard
topology nor statistics participate in this contract. */
(define planner_star_column_names (lambda (schema tbl tx) (public_native_star_column_names (map (get_schema schema tbl tx) (lambda (column) (column "Field"))))))

(define planner_guard_star_columns (lambda (query planning_session)
	(begin
		(define node (normalize_query_ast query))
		(if (query_block? node)
			(begin
				(reduce (qb_sources node) (lambda (_ src)
					(begin
						(if (and (string? (source_relation src))
							(reduce (extract_assoc (qb_fields node) (lambda (_title expr) expr))
								(lambda (found expr) (or found (star_expr_matches_source? expr src))) false))
							(planner_record_guard_condition
								(list (quote expression_equal?)
									(list (quote planner_star_column_names) (source_schema src) (source_relation src) (quote tx))
									(list (quote quote) (source_star_column_names src))) planning_session "semantic") nil)
						(if (string? (source_relation src)) nil
							(planner_guard_star_columns (source_relation src) planning_session)))) nil))
			(if (union_block? node)
				(reduce (union_branches node) (lambda (_ branch)
					(planner_guard_star_columns branch planning_session)) nil)
				nil)))))

(define binding_column_name (lambda (columns col col_ignorecase)
	(reduce (coalesceNil columns '()) (lambda (found candidate)
		(if (not (nil? found))
			found
			(if (if col_ignorecase (equal?? candidate col) (equal? candidate col)) candidate nil))) nil)))

/* Match declaration lookup: exact spelling wins before a SimpleFold fallback.
Only a nonexact ignorecase lookup constructs the compile-local folded directory;
its first source ordinal and the complete Unicode equivalence stay unchanged. */
(define binding_column_catalog (lambda (columns)
	(list
		(reduce (coalesceNil columns '()) (lambda (catalog column)
			(if (has_assoc? catalog column) catalog
				(set_assoc catalog column column))) '())
		(once (lambda () (begin
			(define entries (mapIndex (coalesceNil columns '()) (lambda (position column)
				(list column position))))
			(define less (collate "unicode-simple-fold" false))
			(define ordered (sort entries (lambda (left right)
				(if (equal?? (car left) (car right))
					(< (cadr left) (cadr right))
					(less (car left) (car right))))))
			(define classes (reduce ordered (lambda (classes entry)
				(match classes
					(cons current _rest) (if (equal?? current (car entry)) classes
						(cons (car entry) classes))
					_ (list (car entry)))) '()))
			(reverse classes)))))))

(define binding_folded_column_name (lambda (classes col low high)
	(if (>= low high) nil
		(begin
			(define middle (floor (/ (+ low high) 2)))
			(define current (nth classes middle))
			(if (equal?? col current) current
				((collate "unicode-simple-fold" false) col current)
				(binding_folded_column_name classes col low middle)
				(binding_folded_column_name classes col (+ middle 1) high))))))

(define binding_catalog_column_name (lambda (catalog col col_ignorecase)
	(begin
		(define exact (get_assoc (nth catalog 0) col nil))
		(if (nil? exact)
			(if col_ignorecase
				(begin
					(define classes ((nth catalog 1)))
					(binding_folded_column_name classes col 0 (count classes)))
				nil)
			exact))))

(define sql_source_lookup_matches? (lambda (database name column ignorecase tx expected)
	(begin
		(schema_read tx database)
		(define handle (table database false name false tx))
		(define current (if (nil? handle) nil (show handle "column" column ignorecase tx)))
		(if (nil? current) (nil? expected)
			(if (nil? expected) false
				(reduce sql_source_column_fields (lambda (same field)
					(and same (expression_equal? (current field) (expected field)))) true))))))

(define binding_entry_planning (lambda (entry) (nth entry 4)))

(define binding_resolve_column (lambda (entry column ignorecase)
	(begin
		(define canonical (binding_catalog_column_name (binding_entry_columns entry) column ignorecase))
		(define source (binding_entry_source entry))
		(define planning (binding_entry_planning entry))
		(if (nil? planning) true
			(if (not (string? (source_relation source))) true
				(if (equal?? (source_schema source) "information_schema") true
					(planner_record_guard_condition
						(list 'sql_source_lookup_matches? (source_schema source) (source_relation source)
							column ignorecase 'tx (list 'quote
								(if (nil? canonical) nil (source_column_declaration source canonical false))))
						planning "semantic"))))
		canonical)))

(define binding_entry_name (lambda (entry) (nth entry 0)))
(define binding_entry_source (lambda (entry) (nth entry 1)))
(define binding_entry_columns (lambda (entry) (nth entry 2)))
(define binding_entry_catalog_known? (lambda (entry) (nth entry 3)))

(define binding_entries_for_alias (lambda (entries tblvar tbl_ignorecase)
	(filter (coalesceNil entries '()) (lambda (entry)
		(if (qualified_relation_ref? tblvar)
			(source_binding_name_matches? (binding_entry_source entry) tblvar tbl_ignorecase)
			(if tbl_ignorecase (equal?? (binding_entry_name entry) tblvar)
				(or (equal? (binding_entry_name entry) tblvar)
					/* Expanded output aliases already contain bound references. */
					(equal? (source_alias (binding_entry_source entry)) tblvar))))))))

(define binding_entries_for_column (lambda (entries col col_ignorecase)
	(filter (coalesceNil entries '()) (lambda (entry)
		(or
			(not (binding_entry_catalog_known? entry))
			(not (nil? (binding_resolve_column entry col col_ignorecase))))))))

/* Name binding is shared by SQL frontends. Retain its semantic category so
compile-only clients can report dialect diagnostics without matching text. */
(define sql_binding_error (lambda (kind message)
	(error (list "sql-binding-error" kind message))))
(define try_bind_qualified_column_in_scopes (lambda (scopes tblvar tbl_ignorecase col col_ignorecase)
	(match (coalesceNil scopes '())
		(cons entries outer_scopes) (begin
			(define matches (binding_entries_for_alias entries tblvar tbl_ignorecase))
			(if (empty_list? matches)
				(try_bind_qualified_column_in_scopes outer_scopes tblvar tbl_ignorecase col col_ignorecase)
				(if (single_source? matches)
					(begin
						(define entry (car matches))
						(define src (binding_entry_source entry))
						(if (equal? col "*")
							(list (quote get_column) (source_alias src) false "*" false)
							(begin
								(define resolved_col (binding_catalog_column_name (binding_entry_columns entry) col col_ignorecase))
								(if (nil? resolved_col)
									(if (binding_entry_catalog_known? entry)
										(sql_binding_error "missing-column" (concat "Column does not exist: " (concat (string tblvar) (concat "." col))))
										(list (quote get_column) (source_alias src) false col col_ignorecase))
									(list (quote get_column) (source_alias src) false resolved_col false)))))
					(sql_binding_error "ambiguous-relation" (concat "ambiguous relation alias: " (string tblvar))))))
		_ nil)))

(define bind_qualified_column_in_scopes (lambda (scopes tblvar tbl_ignorecase col col_ignorecase)
	(coalesceNil (try_bind_qualified_column_in_scopes scopes tblvar tbl_ignorecase col col_ignorecase)
		(sql_binding_error "missing-relation" (concat "unknown relation alias: " (string tblvar))))))

(define bind_unqualified_column_in_scopes (lambda (scopes col col_ignorecase)
	(match (coalesceNil scopes '())
		(cons entries outer_scopes) (begin
			(define matches (binding_entries_for_column entries col col_ignorecase))
			(if (empty_list? matches)
				(bind_unqualified_column_in_scopes outer_scopes col col_ignorecase)
				(if (single_source? matches)
					(begin
						(define entry (car matches))
						(list (quote get_column)
							(source_alias (binding_entry_source entry))
							false
							(coalesceNil (binding_resolve_column entry col col_ignorecase) col)
							(if (binding_entry_catalog_known? entry) false col_ignorecase)))
					(sql_binding_error "ambiguous-column" (concat "ambiguous unqualified column: " col)))))
		_ (sql_binding_error "missing-column" (concat "Column does not exist: " col)))))

(define try_bind_unqualified_column_in_scopes (lambda (scopes col col_ignorecase)
	(match (coalesceNil scopes '())
		(cons entries outer_scopes) (begin
			(define matches (binding_entries_for_column entries col col_ignorecase))
			(if (empty_list? matches)
				(try_bind_unqualified_column_in_scopes outer_scopes col col_ignorecase)
				(if (single_source? matches)
					(begin
						(define entry (car matches))
						(list (quote get_column)
							(source_alias (binding_entry_source entry)) false
							(coalesceNil (binding_resolve_column entry col col_ignorecase) col)
							(if (binding_entry_catalog_known? entry) false col_ignorecase)))
					(sql_binding_error "ambiguous-column" (concat "ambiguous unqualified column: " col)))))
		_ nil)))

/* Count aliases only within one flattening region. UNION branches, scalar
subqueries and operator stages keep separate namespaces and canonical names. */
(define binding_collect_query_aliases (lambda (query catalog)
	(begin
		(define block (normalize_query_ast query))
		(if (query_block? block)
			(begin
				(define sources (qb_sources block))
				(define with_sources (reduce sources (lambda (acc src)
					(begin
						(define alias (source_alias src))
						(set_assoc acc alias (+ 1 (get_assoc acc alias 0))))) catalog))
				(reduce sources (lambda (acc src)
					(begin
						(define relation (normalize_query_ast (source_relation src)))
						(if (and (query_block? relation) (not (derived_block_needs_operator? relation)))
							(binding_collect_query_aliases relation acc)
							acc))) with_sources))
			catalog))))

(define binding_path (lambda (parent kind index)
	(concat parent (concat "/" (concat kind (concat ":" (string index)))))))

(define binding_fresh_alias (lambda (string_catalog candidate)
	(if (has_assoc? string_catalog candidate)
		(binding_fresh_alias string_catalog (concat candidate ":"))
		candidate)))

/* A source's declaration is data, not a namespace containing expressions.
Retain its public column names without another catalog read or star/type
planning pass. Derived exports are already visible through their projections
and the recursively visited sources supplying wildcard columns. */
(define binding_source_string_inputs (lambda (src)
	(begin
		(define declarations (source_declarations src))
		(list (source_alias src) (source_schema src)
			(source_relation src) (source_join_expr src)
			(map (if (nil? declarations) '() (coalesceNil (declarations "columns") '()))
				(lambda (column) (column "Field")))))))

(define binding_collect_string_catalog (lambda (value catalog)
	(if (string? value)
		(if (has_assoc? catalog value) catalog (set_assoc catalog value true))
		(match value
			((symbol quote) _datum) catalog
			((symbol query-block) database sources fields condition grouping having ordering limit offset hidden stages facts)
			(binding_collect_string_catalog
				(list database (map sources binding_source_string_inputs)
					fields condition grouping having ordering limit offset hidden stages facts) catalog)
			((symbol group-stage) id input domain keys aggregates having output ordering limit offset facts)
			(binding_collect_string_catalog
				(list id (if (source_alias input) (binding_source_string_inputs input) input)
					domain keys aggregates having output ordering limit offset facts) catalog)
			((symbol union-block) mode branches ordering limit offset facts)
			(binding_collect_string_catalog (list mode branches ordering limit offset facts) catalog)
			(cons head tail) (reduce tail (lambda (current item)
				(binding_collect_string_catalog item current))
				(binding_collect_string_catalog head catalog))
			_ catalog))))

(define bind_query_expr_tail (lambda (scopes items path all_strings index)
	(match (coalesceNil items '())
		(cons item rest) (cons
			(bind_query_expr scopes item (binding_path path "expr" index) all_strings)
			(bind_query_expr_tail scopes rest path all_strings (+ index 1)))
		_ '())))

/* Expression contracts belong to their producing SQL scope. GROUP BY has
its own alias precedence, but consumes the same compiler/result contract as
other expressions before decorrelation can move a key into a group-stage. */
(define bind_sql_expression_contract (lambda (sources compiler arguments) (begin
	(define info ((sql_expression_compiler compiler)
		(map arguments (lambda (argument) (sql_bound_expr_info sources argument)))))
	(define formula (sql_info_formula info))
	/* Fixed BOOLEAN operators remain visible to logical predicate analysis. */
	(if (and (equal? (sql_info_type info) "BOOLEAN")
		(match formula
			(cons head _arguments) (match (sql_function_rule head)
				'(_ "BOOLEAN" "fixed") true _ false)
			_ false))
		formula
		(list (quote sql_type_expr) formula (sql_info_datatype info) (sql_info_collation info))))))

/* A dialect can select a column by a declaration property. Resolve it
in the nearest visible scope before applying the ordinary column compiler.
A qualified name shadows outer aliases even when its marker is absent. */
(define bind_property_column (lambda (scopes alias property title)
	(match (coalesceNil scopes '())
		(cons entries outer) (begin
			(define sources (if (nil? alias) entries (binding_entries_for_alias entries alias true)))
			(define matches (merge (map sources (lambda (entry) (begin
				(define src (binding_entry_source entry))
				(map (filter (source_columns src) (lambda (column)
					(identical? (get_assoc (coalesceNil (column "Properties") '()) property nil) true)))
					(lambda (column) (list 'get_column (source_alias src) false (column "Field") false))))))))
			(if (single_source? matches) (car matches)
				(not (empty_list? matches)) (sql_binding_error "ambiguous-column" (concat "ambiguous column: " title))
				(and (not (nil? alias)) (not (empty_list? sources)))
				(sql_binding_error "missing-column" (concat "Column does not exist: " alias "." title))
				(bind_property_column outer alias property title)))
		_ (sql_binding_error "missing-column" (concat "Column does not exist: " title)))))

(define bind_query_expr (lambda (scopes expr path all_strings)
	(match expr
		((symbol sql_property_column) alias property title)
		(bind_property_column scopes alias property title)
		((symbol quote) _datum) expr
		((symbol sql_compile_column) compiler expression) (begin
			(define bound (bind_query_expr scopes expression path all_strings))
			(define sources (map (merge scopes) binding_entry_source))
			(define base_info (sql_bound_expr_info sources bound))
			(define info (sql_resolve_column_info sources compiler base_info))
			(if (expression_equal? info base_info) bound
				(list (quote sql_type_expr) (sql_info_formula info) (sql_info_datatype info) (sql_info_collation info))))
		(cons (symbol sql_compile_expr) (cons compiler arguments))
		(bind_sql_expression_contract (map (merge scopes) binding_entry_source) compiler
			(bind_query_expr_tail scopes arguments path all_strings 0))
		/* A window owns expression lists, not application tails. Bind every
		argument, partition expression and order value in this SQL scope. */
		((symbol window_func) fn arguments over)
		(list (quote window_func) fn
			(bind_query_expr_tail scopes arguments (binding_path path "window-argument" 0) all_strings 0)
			(list
				(bind_query_expr_tail scopes (car over) (binding_path path "window-partition" 0) all_strings 0)
				(mapIndex (cadr over) (lambda (index item)
					(list (bind_query_expr scopes (car item) (binding_path path "window-order" index) all_strings)
						(cadr item))))))
		((symbol inner_select) subquery)
		(list (quote inner_select) (bind_query_names_at subquery scopes (binding_path path "subquery" 0) all_strings))
		((quote inner_select) subquery)
		(list (quote inner_select) (bind_query_names_at subquery scopes (binding_path path "subquery" 0) all_strings))
		((symbol inner_select_exists) subquery)
		(list (quote inner_select_exists) (bind_query_names_at subquery scopes (binding_path path "exists" 0) all_strings))
		((quote inner_select_exists) subquery)
		(list (quote inner_select_exists) (bind_query_names_at subquery scopes (binding_path path "exists" 0) all_strings))
		((symbol inner_select_in) probe subquery)
		(list (quote inner_select_in)
			(bind_query_expr scopes probe (binding_path path "probe" 0) all_strings)
			(bind_query_names_at subquery scopes (binding_path path "in" 0) all_strings))
		((quote inner_select_in) probe subquery)
		(list (quote inner_select_in)
			(bind_query_expr scopes probe (binding_path path "probe" 0) all_strings)
			(bind_query_names_at subquery scopes (binding_path path "in" 0) all_strings))
		((symbol get_column) tblvar tbl_ignorecase "*" col_ignorecase)
		(if (nil? tblvar)
			expr
			(bind_qualified_column_in_scopes scopes tblvar tbl_ignorecase "*" col_ignorecase))
		((quote get_column) tblvar tbl_ignorecase "*" col_ignorecase)
		(bind_query_expr scopes (list (quote get_column) tblvar tbl_ignorecase "*" col_ignorecase) path all_strings)
		((symbol get_column) tblvar tbl_ignorecase col col_ignorecase)
		(if (nil? tblvar)
			(bind_unqualified_column_in_scopes scopes col col_ignorecase)
			(bind_qualified_column_in_scopes scopes tblvar tbl_ignorecase col col_ignorecase))
		((quote get_column) tblvar tbl_ignorecase col col_ignorecase)
		(bind_query_expr scopes (list (quote get_column) tblvar tbl_ignorecase col col_ignorecase) path all_strings)
		(cons head tail) (cons head (bind_query_expr_tail scopes tail path all_strings 0))
		_ expr)))

(define bind_group_expr_tail (lambda (scopes fields items path all_strings index)
	(match (coalesceNil items '())
		(cons item rest) (cons
			(bind_group_expr scopes fields item (binding_path path "expr" index) all_strings)
			(bind_group_expr_tail scopes fields rest path all_strings (+ index 1)))
		_ '())))

(define bind_group_expr (lambda (scopes fields expr path all_strings)
	(match expr
		((symbol sql_property_column) alias property title)
		(bind_property_column scopes alias property title)
		((symbol sql_compile_column) compiler expression) (begin
			(define bound (bind_group_expr scopes fields expression path all_strings))
			(define sources (map (merge scopes) binding_entry_source))
			(define base_info (sql_bound_expr_info sources bound))
			(define info (sql_resolve_column_info sources compiler base_info))
			(if (expression_equal? info base_info) bound
				(list (quote sql_type_expr) (sql_info_formula info) (sql_info_datatype info) (sql_info_collation info))))
		(cons (symbol sql_compile_expr) (cons compiler arguments))
		(bind_sql_expression_contract (map (merge scopes) binding_entry_source) compiler
			(bind_group_expr_tail scopes fields arguments path all_strings 0))
		((symbol inner_select) _subquery) (bind_query_expr scopes expr path all_strings)
		((quote inner_select) _subquery) (bind_query_expr scopes expr path all_strings)
		((symbol inner_select_exists) _subquery) (bind_query_expr scopes expr path all_strings)
		((quote inner_select_exists) _subquery) (bind_query_expr scopes expr path all_strings)
		((symbol inner_select_in) _probe _subquery) (bind_query_expr scopes expr path all_strings)
		((quote inner_select_in) _probe _subquery) (bind_query_expr scopes expr path all_strings)
		((symbol get_column) nil _tbl_ignorecase "*" _col_ignorecase) expr
		((quote get_column) nil _tbl_ignorecase "*" _col_ignorecase) expr
		((symbol get_column) nil _tbl_ignorecase col col_ignorecase) (begin
			(define input_ref (try_bind_unqualified_column_in_scopes scopes col col_ignorecase))
			(if (nil? input_ref)
				(begin
					(define output_ref (field_expr_by_title fields col col_ignorecase))
					(if (nil? output_ref)
						(sql_binding_error "missing-column" (concat "Column does not exist: " col))
						output_ref))
				input_ref))
		((quote get_column) nil _tbl_ignorecase col col_ignorecase)
		(bind_group_expr scopes fields (list (quote get_column) nil false col col_ignorecase) path all_strings)
		((symbol get_column) _tblvar _tbl_ignorecase _col _col_ignorecase)
		(bind_query_expr scopes expr path all_strings)
		((quote get_column) _tblvar _tbl_ignorecase _col _col_ignorecase)
		(bind_query_expr scopes expr path all_strings)
		(cons head tail) (cons head (bind_group_expr_tail scopes fields tail path all_strings 0))
		_ expr)))

(define bind_query_source_relations (lambda (entries outer_scopes visible_entries path all_strings index)
	(match (coalesceNil entries '())
		(cons entry rest) (begin
			(define src (binding_entry_source entry))
			(define relation (normalize_query_ast (source_relation src)))
			/* Ordinary derived inputs can correlate to ancestor query blocks,
			but cannot see siblings in this FROM clause. Lateral inputs also see
			preceding siblings, never themselves or later sources. */
			(define scopes (if (source_lateral? src) (cons visible_entries outer_scopes) outer_scopes))
			(define bound_relation (if (or (query_block? relation) (union_block? relation))
				(if (and (query_block? relation) (not (derived_block_needs_operator? relation)))
					(bind_query_block_names relation scopes (binding_path path "derived" index) all_strings)
					(bind_query_names_at relation scopes (binding_path path "derived" index) all_strings))
				relation))
			/* A closed derived producer can publish its contract now, before
			parent expression compilers repeatedly request the same column types.
			Lateral inputs retain their explicit outer typing scope. */
			(define bound_source (source_with_relation src
				(if (and (empty_list? scopes)
					(or (query_block? bound_relation) (union_block? bound_relation)))
					(sql_annotate_query_outputs bound_relation false) bound_relation)))
			(define bound_entry (list (binding_entry_name entry) bound_source
				(if (or (query_block? bound_relation) (union_block? bound_relation))
					(binding_column_catalog (binding_source_columns bound_source)) (binding_entry_columns entry))
				(binding_entry_catalog_known? entry) (binding_entry_planning entry)))
			(cons
				bound_entry
				(bind_query_source_relations rest outer_scopes
					(if (nil? visible_entries) nil (append visible_entries bound_entry))
					path all_strings (+ index 1))))
		_ '())))

/* Frontend expression expansion and ordinary name binding use the same ON
boundary. An enclosing joined operand sees both complete children; predicates
inside it see only that operand's preceding sources and their current source. */
(define join_predicate_scope_aliases (lambda (name visible units) (begin
	(define head (lambda (unit) (if (equal? (car unit) 'full_join) (car (nth unit 2)) (car unit))))
	(define members (lambda (unit) (if (equal? (car unit) 'full_join)
		(merge (list (cadr unit) (nth unit 2))) (cons (car unit) (cadr unit)))))
	(define headed (find (reverse units) (lambda (unit) (equal? name (head unit))) nil))
	(define unit (if headed headed (find units (lambda (unit) (has? (members unit) name)) nil)))
	(if (nil? unit) visible
		(if (equal? (car unit) 'full_join)
			(if (equal? name (head unit)) (members unit)
				(filter visible (lambda (alias) (has? (members unit) alias))))
			(match unit '(head children left)
				(if (equal? name head) (merge (list left (cons head children)))
					(filter visible (lambda (alias) (has? (cons head children) alias))))))))))

/* The guard rewrite is optional. Certify the complete, already bound unit
before adding any guards; otherwise retain its ordinary nullable query-block.
Opaque frontend helpers need no common-planner purity whitelist. */
(define nullable_join_flatten_certificate (lambda (sources entries unit)
	(match unit '(head children _left) (begin
		(define members (map (cons head children) (lambda (name) (begin
			(define alias (source_alias (binding_entry_source (find entries (lambda (entry)
				(equal? (binding_entry_name entry) name)) nil))))
			(find sources (lambda (src) (equal? (source_alias src) alias)) nil)))))
		(if (reduce members (lambda (valid src) (and valid (source_is_base_table? src))) true)
			(begin
				(define producer (car members))
				(define child_aliases (source_aliases (cdr members)))
				(define presence (find (source_columns producer) (lambda (column) (not (column "Null"))) nil))
				(if (and (not (nil? presence))
					(reduce members (lambda (valid src)
						(and valid (contribution_pure_expr? (sql_type_lower_annotations sources (source_join_expr src))))) true)
					(not (expr_refs_any_alias? nil child_aliases (source_join_expr producer))))
					(list (source_alias producer) (presence "Field") child_aliases) nil)) nil)))))

(define guard_flattened_nullable_source (lambda (src certificates)
	(begin
		(define certificate (find certificates (lambda (candidate)
			(has? (nth candidate 2) (source_alias src))) nil))
		(if (nil? certificate) src
			(source_with_join_expr src (combine_where
				(list 'not (list 'nil? (list 'get_column (car certificate) false (cadr certificate) false)))
				(source_join_expr src)))))))

(define bind_query_source_joins (lambda (entries all_entries outer_scopes visible_entries nullable_units operand_units path all_strings index)
	(match (coalesceNil entries '())
		(cons entry rest) (begin
			(define src (binding_entry_source entry))
			(define visible (merge (list visible_entries (list entry))))
			(define join_path (binding_path path "join" index))
			(define aliases (join_predicate_scope_aliases (binding_entry_name entry)
				(map visible binding_entry_name) (merge (list nullable_units operand_units))))
			(define scoped (filter all_entries (lambda (candidate)
				(has? aliases (binding_entry_name candidate)))))
			(cons
				(source_with_join_expr src
					(bind_query_expr (cons scoped outer_scopes) (source_join_expr src) join_path all_strings))
				(bind_query_source_joins rest all_entries outer_scopes visible nullable_units operand_units path all_strings (+ index 1))))
		_ '())))
(define binding_scope_has_alias? (lambda (entries alias)
	(reduce (coalesceNil entries '()) (lambda (found entry)
		(or found (equal? (binding_entry_name entry) alias))) false)))

(define binding_scopes_have_alias? (lambda (scopes alias)
	(reduce (coalesceNil scopes '()) (lambda (found entries)
		(or found (binding_scope_has_alias? entries alias))) false)))

(define binding_scope_entries (lambda (sources outer_scopes path all_strings index)
	(match (coalesceNil sources '())
		(cons src rest) (begin
			(define sql_alias (source_alias src))
			/* Nested blocks can later merge into their parent or a sibling.
			Non-lateral derived blocks have no visible outer scope, but still
			need distinct source identities before flattening. Operator barriers
			keep their own scope and retain canonical names for stage reuse. */
			(define internal_alias (if (or (and (not (equal? path (nth all_strings 2)))
				(> (get_assoc (nth all_strings 1) sql_alias 0) 1))
				(binding_scopes_have_alias? outer_scopes sql_alias))
				(binding_fresh_alias ((nth all_strings 0))
					(concat "__binding:" (concat (binding_path path "source" index) (concat ":" sql_alias))))
				sql_alias))
			/* A runtime producer is one logical source invocation. Keep its pure
			binding path through UNION distribution and repeated physical scans.
			Rebinding a stored/view tree assigns the current instance path anew;
			separate aliases/branches must not merge volatile function calls. */
			(define declarations (source_declarations src))
			(define declarations (if (table_function_relation? (source_relation src))
				(set_assoc (coalesceNil declarations (list "columns" (source_columns src)
					"constraints" '("Unique" () "ForeignKeys" ()))) "invocation_source_identity"
					(binding_path path "source" index)) declarations))
			(define internal_source (list internal_alias (source_schema src) (source_relation src) (source_outer? src) (source_join_expr src) declarations))
			(cons
				(begin
					(define columns (binding_source_columns internal_source))
					(define declarations (source_declarations internal_source))
					(list sql_alias internal_source (binding_column_catalog columns) (or
						(query_block? (normalize_query_ast (source_relation internal_source)))
						(or
							(union_block? (normalize_query_ast (source_relation internal_source)))
							(or (if (nil? declarations) false (has_assoc? declarations "columns"))
								(not (empty_list? columns))))) (nth all_strings 3)))
				(binding_scope_entries rest outer_scopes path all_strings (+ index 1))))
		_ '())))

(define duplicate_source_alias (lambda (sources)
	(match (coalesceNil sources '())
		(cons src rest) (if (reduce rest (lambda (found candidate)
			(or found (equal? (source_alias src) (source_alias candidate)))) false)
			(source_alias src)
			(duplicate_source_alias rest))
		_ nil)))

(define bind_output_alias_refs (lambda (fields expr)
	(match expr
		((symbol inner_select) _subquery) expr
		((quote inner_select) _subquery) expr
		((symbol inner_select_exists) _subquery) expr
		((quote inner_select_exists) _subquery) expr
		((symbol inner_select_in) probe subquery)
		(list (quote inner_select_in) (bind_output_alias_refs fields probe) subquery)
		((quote inner_select_in) probe subquery)
		(list (quote inner_select_in) (bind_output_alias_refs fields probe) subquery)
		((symbol get_column) nil _tbl_ignorecase col col_ignorecase)
		(coalesceNil (field_expr_by_title fields col col_ignorecase) expr)
		((quote get_column) nil _tbl_ignorecase col col_ignorecase)
		(coalesceNil (field_expr_by_title fields col col_ignorecase) expr)
		/* An aggregate consumes input rows, not this SELECT's output aliases.
		Replacing its operand can manufacture a nested aggregate when an
		output title happens to be the input column's name. */
		((symbol aggregate) _value _reducer _neutral) expr
		((quote aggregate) _value _reducer _neutral) expr
		((symbol count_distinct) _value) expr
		((quote count_distinct) _value) expr
		(cons head tail) (cons head (map tail (lambda (item) (bind_output_alias_refs fields item))))
		_ expr)))

/* Some frontends permit an output alias only as the complete ORDER item.
Column compiler wrappers preserve that syntactic coordinate; other expressions
remain in the input scope. */
(define bind_standalone_output_alias (lambda (fields expr)
	(match expr
		((symbol sql_compile_column) compiler column)
		(list 'sql_compile_column compiler (bind_standalone_output_alias fields column))
		((quote sql_compile_column) compiler column)
		(list 'sql_compile_column compiler (bind_standalone_output_alias fields column))
		((symbol get_column) nil _tbl_ignorecase col col_ignorecase)
		(coalesceNil (field_expr_by_title fields col col_ignorecase) expr)
		((quote get_column) nil _tbl_ignorecase col col_ignorecase)
		(coalesceNil (field_expr_by_title fields col col_ignorecase) expr)
		_ expr)))

/* Unqualified * exports only this block's local sources, in FROM order.
A qualified wildcard has already resolved its lexical source identity; APPLY
can therefore export a preceding source without exposing unrelated ancestors. */
(define binding_star_sources (lambda (scopes exports expression)
	(match expression
		((symbol get_column) nil _case "*" _column_case) (map exports binding_entry_source)
		_ (map (merge scopes) binding_entry_source))))

/* Field binding returns (visible-fields expanded-star-values). The latter is
one-use lexical provenance for actual wildcard slots, not an alias heuristic or
a query fact that can outlive this scope. Both lists reuse the same bound values. */
(define bind_query_fields (lambda (fields scopes exports path all_strings index)
	(match (coalesceNil fields '())
		(cons title (cons ((symbol sql_compile_column) compiler column) rest))
		(if (star_expr? column) (begin
			(define bound (bind_query_expr scopes column path all_strings))
			(define expanded (expand_star_for_sources (binding_star_sources scopes exports bound)
				(list (quote sql_compile_column) compiler bound)))
			(define head (bind_query_fields expanded scopes exports path all_strings index))
			(define tail (bind_query_fields rest scopes exports path all_strings (+ index 1)))
			(list (merge (list (car head) (car tail)))
				(merge (list (extract_assoc (car head) (lambda (_title value) value)) (cadr tail)))))
			(begin
				(define bound_head (bind_query_expr scopes (list (quote sql_compile_column) compiler column)
					(binding_path path "field" index) all_strings))
				(define tail (bind_query_fields rest scopes exports path all_strings (+ index 1)))
				(list (cons title (cons bound_head (car tail))) (cadr tail))))
		(cons title (cons expr rest))
		(if (star_expr? expr) (begin
			(define bound (bind_query_expr scopes expr path all_strings))
			(define expanded (expand_star_for_sources (binding_star_sources scopes exports bound) bound))
			(define head (bind_query_fields expanded scopes exports path all_strings index))
			(define tail (bind_query_fields rest scopes exports path all_strings (+ index 1)))
			(list (merge (list (car head) (car tail)))
				(merge (list (extract_assoc (car head) (lambda (_title value) value)) (cadr tail)))))
			(begin
				(define bound_head (bind_query_expr scopes expr (binding_path path "field" index) all_strings))
				(define tail (bind_query_fields rest scopes exports path all_strings (+ index 1)))
				(list (cons title (cons bound_head (car tail))) (cadr tail))))
		_ (list '() '()))))

/* Validate only columns actually introduced by a visible wildcard. The bound
producer still owns every local join operand here, before stage construction
adds caller-domain/passthrough coordinates. An ancestor expression is not a
local wildcard export; nested binders keep their ordinary scope ownership. */
(define validate_grouped_wildcard_exports (lambda (block expanded_values)
	(if (or (empty_list? expanded_values) (empty_list? (qb_group block))
		(equal? (qassoc_get (qb_facts block) 'group_projection_mode nil) 'representative)) block
		(begin
			(define sources (qb_sources block))
			(define alias (if (empty_list? sources) nil (source_alias (car sources))))
			(define canonical (lambda (value)
				(canonical_column_expr_for_alias alias (sql_type_lower_annotations sources value))))
			(define keys (map (qb_group block) canonical))
			/* The existing PK proof consumes plain canonical formulas, as it does
			after SQL annotation lowering. Keep type-only wrappers out of that proof. */
			(define group_scope (make_query_block (qb_schema block) sources (qb_fields block)
				(qb_where block) keys (qb_having block) (qb_order block) (qb_limit block) (qb_offset block)
				(qb_hidden block) (qb_stages block) (qb_facts block)))
			(define invalid (find expanded_values (lambda (value) (begin
				(define column (canonical value))
				(define owner (match column
					((symbol get_column) source source_ic _column _column_ic)
					(source_for_alias sources alias source source_ic)
					_ nil))
				(not (or (contains? keys column)
					(and (not (nil? owner)) (source_primary_key_grouped? group_scope owner)))))) nil))
			(if (nil? invalid) block
				(neumann_fail "bind_query_names" (concat
					"non-aggregate output must be a GROUP BY key: " (serialize (canonical invalid)))))))))

(define bind_query_order (lambda (items scopes fields alias_first standalone_alias path all_strings index)
	(match (coalesceNil items '())
		(cons item rest) (cons
			(match item
				'(expr dir) (begin
					(define prepared (if alias_first
						(if standalone_alias (bind_standalone_output_alias fields expr)
							(bind_output_alias_refs fields expr)) expr))
					(list (bind_query_expr scopes prepared (binding_path path "order" index) all_strings) dir))
				_ item)
			(bind_query_order rest scopes fields alias_first standalone_alias path all_strings (+ index 1)))
		_ '())))

/* Result formatting does not change the value of a SELECT-list alias used
by ORDER BY. In particular a session timezone can reverse displayed clock
strings across a DST transition. Resolve names against the underlying SQL
values; retain the formatters in the emitted fields. Explicit DATE_FORMAT
expressions are values in their own right and stay untouched. */
(define order_value_fields (lambda (fields)
	(map_assoc fields (lambda (_title expr)
		(match expr
			((symbol sql_temporal_output) value _type _timezone) value
			((quote sql_temporal_output) value _type _timezone) value
			_ expr)))))

(define bind_union_output_expr (lambda (fields carrier_alias expr)
	(match expr
		((symbol get_column) nil _tbl_ignorecase col col_ignorecase) (begin
			(define title (binding_column_name (binding_field_titles fields) col col_ignorecase))
			(if (nil? title)
				(neumann_fail "bind_query_names" (concat "UNION ORDER BY column does not exist: " col))
				(list (quote get_column) carrier_alias false title false)))
		((quote get_column) nil _tbl_ignorecase col col_ignorecase)
		(bind_union_output_expr fields carrier_alias (list (quote get_column) nil false col col_ignorecase))
		((symbol get_column) tblvar _tbl_ignorecase _col _col_ignorecase)
		(neumann_fail "bind_query_names" (concat "UNION ORDER BY cannot reference relation alias: " tblvar))
		((quote get_column) tblvar _tbl_ignorecase _col _col_ignorecase)
		(neumann_fail "bind_query_names" (concat "UNION ORDER BY cannot reference relation alias: " tblvar))
		(cons head tail) (cons head (map tail (lambda (item)
			(bind_union_output_expr fields carrier_alias item))))
		_ expr)))

(define bind_union_order (lambda (items fields carrier_alias)
	(map (coalesceNil items '()) (lambda (item)
		(match item
			'(expr dir) (begin
				(if (and (number? expr) (or (<= expr 0) (> expr (/ (count fields) 2))))
					(neumann_fail "bind_query_names" "UNION ORDER BY position is out of range")
					true)
				(list (bind_union_output_expr fields carrier_alias expr) dir))
			_ (neumann_fail "bind_query_names" "malformed UNION ORDER BY item"))))))

/* Only input-scoped HAVING can use an identical aggregate from the same
projection. Keep the ordinary binder for nested scopes and everything except
boolean connectives and typed expressions. Reuse never evaluates a row. */
(define bind_input_having (lambda (scopes having raw bound positions path all_strings)
	(if (or (nil? having) (not positions) (empty_list? raw))
		(bind_query_expr scopes having path all_strings)
		(begin
			/* Nested queries carry catalog declarations and their own bindings.
			Only index scalar aggregate syntax, never a containing query tree. */
			(define eligible (lambda (expr) (match expr
				((symbol sql_compile_expr) _compiler ((symbol aggregate) value _reducer _neutral))
				(not (or (expr_contains_subquery? value) (expr_contains_window? value)))
				_ false)))
			(define catalog (make_structural_catalog (quote ast)))
			(mapIndex raw (lambda (i expr) (if (eligible expr) (catalog expr (nth bound i)) nil)))
			(define lookup (catalog))
			(define sources (map (merge scopes) binding_entry_source))
			(define bind_arguments (lambda (arguments parent)
				(mapIndex arguments (lambda (i item) (bind_value item (binding_path parent "expr" i))))))
			(define bind_value (lambda (expr path) (match expr
				(cons (symbol sql_compile_expr) (cons compiler arguments))
				(begin
					(define projection (if (eligible expr) (lookup expr) nil))
					(if (and (not (nil? projection))
						(not (query_requires_fresh_invocation? projection (lambda (_id) nil) false)))
						projection
						(bind_sql_expression_contract sources compiler (bind_arguments arguments path))))
				(cons head tail) (if (has? '(and or not) head)
					(cons head (bind_arguments tail path))
					(bind_query_expr scopes expr path all_strings))
				_ expr)))
			(bind_value having path)))))

(define bind_query_block_names (lambda (block outer_scopes path all_strings)
	(begin
		(define duplicate_alias (duplicate_source_alias (qb_sources block)))
		(if (nil? duplicate_alias)
			true
			(neumann_fail "bind_query_names" (concat "duplicate relation alias: " duplicate_alias)))
		(define entries (bind_query_source_relations
			(binding_scope_entries (qb_sources block) outer_scopes path all_strings 0)
			outer_scopes (if (reduce (qb_sources block) (lambda (found src)
				(or found (source_lateral? src))) false) '() nil) path all_strings 0))
		(define nullable_units (qassoc_get (qb_facts block) 'nullable_join_scopes '()))
		(define operand_units (qassoc_get (qb_facts block) 'join_operand_scopes '()))
		(define full_units (qassoc_get (qb_facts block) 'full_join_scopes '()))
		(define scope_order (qassoc_get (qb_facts block) 'join_scope_order '()))
		(define sources (bind_query_source_joins entries entries outer_scopes '() nullable_units
			(merge (list operand_units full_units)) path all_strings 0))
		(define decisions (map nullable_units (lambda (unit)
			(list unit (nullable_join_flatten_certificate sources entries unit)))))
		(define certificates (map (filter decisions (lambda (decision) (not (nil? (cadr decision))))) cadr))
		(define retained_units (merge (list
			(map (filter decisions (lambda (decision) (nil? (cadr decision)))) car) operand_units full_units)))
		(define retained_units (if (empty_list? scope_order) retained_units
			(filter scope_order (lambda (unit) (contains? retained_units unit)))))
		(define sources (map sources (lambda (src) (guard_flattened_nullable_source src certificates))))
		(define scopes (cons entries outer_scopes))
		(define export_order (qassoc_get (qb_facts block) 'source_export_order nil))
		(define exports (if (nil? export_order) entries (map export_order (lambda (name)
			(find entries (lambda (entry) (equal? (binding_entry_name entry) name)) nil)))))
		(define field_binding (bind_query_fields (qb_fields block) scopes exports path all_strings 0))
		(define fields (car field_binding))
		/* A repeated typed relational GROUP expression consumes the SELECT
		value bound in this same scope. Preserve its complete child binding;
		independent alpha-renaming would invent a different producer identity. */
		(define raw_group_fields (if (empty_list? (qb_group block)) '()
			(extract_assoc (qb_fields block) (lambda (_title expression) expression))))
		(define bound_group_fields (if (empty_list? (qb_group block)) '()
			(extract_assoc fields (lambda (_title expression) expression))))
		/* Positions remain exact only without star expansion. Output titles
		may repeat, so they cannot identify the corresponding bound field. */
		(define group_field_positions (and (equal? (count raw_group_fields) (count bound_group_fields))
			(nil? (find raw_group_fields star_expr? nil))))
		(define bind_group_value (lambda (expr) (begin
			(define index (if (and group_field_positions (expr_contains_subquery? expr))
				(find (produceN (count raw_group_fields)) (lambda (i)
					(expression_equal? expr (nth raw_group_fields i))) nil) nil))
			(if (and (not (nil? index)) (not (query_requires_fresh_invocation?
				(nth bound_group_fields index) (lambda (_id) nil) false)))
				(nth bound_group_fields index)
				(bind_group_expr scopes fields expr (binding_path path "group" 0) all_strings)))))
		/* Parser-certified projection DISTINCT owns the complete bound visible
		output tuple. Reuse these exact expressions after star/name expansion;
		hidden ORDER fields and explicit GROUP/HAVING never enter this path. */
		(define distinct_projection_group (qassoc_get (qb_facts block) 'distinct_projection_group false))
		(define validate_order_only (qassoc_get (qb_facts block) 'validate_order_only false))
		(define bind_alias_first_expr (lambda (expr)
			(bind_query_expr scopes (bind_output_alias_refs fields expr)
				(binding_path path "output" 0) all_strings)))
		(define bound (make_query_block
			(qb_schema block)
			(map sources source_without_binding_name)
			fields
			(bind_query_expr scopes (qb_where block) (binding_path path "where" 0) all_strings)
			/* MariaDB resolves GROUP BY against input columns first, while
			HAVING defaults to SELECT-list aliases unless the frontend declares
			input-scope ownership; ORDER BY prefers SELECT-list aliases. */
			(if distinct_projection_group bound_group_fields
				(map (coalesceNil (qb_group block) '()) bind_group_value))
			/* Name ownership is a frontend fact, not a separate planner. */
			(if (qassoc_get (qb_facts block) (quote having_input_scope) false)
				(bind_input_having scopes (qb_having block) raw_group_fields bound_group_fields group_field_positions
					(binding_path path "having" 0) all_strings)
				(bind_alias_first_expr (qb_having block)))
			(begin
				(define order (bind_query_order (qb_order block) scopes
					(if (empty_list? (qb_order block)) fields (order_value_fields fields)) true
					(qassoc_get (qb_facts block) 'order_alias_standalone false) path all_strings 0))
				/* A nested ORDER can be valid syntax without selecting a row
				window. Bind its names and positions before discarding it. */
				(if validate_order_only (begin
					(define width (intdiv (count fields) 2))
					(if (find order (lambda (item) (begin
						(define position (car item))
						(and (number? position) (or (<= position 0) (> position width))))) nil)
						(neumann_fail "bind_query_names" "ORDER BY position is out of range") nil)) order))
			(qb_limit block)
			(qb_offset block)
			(car (bind_query_fields (qb_hidden block) scopes entries (binding_path path "hidden" 0) all_strings 0))
			(mapIndex (qb_stages block) (lambda (index stage)
				(if (scoped_relational_program_stage? stage)
					(bind_scoped_relational_program_stage stage scopes (binding_path path "iteration" index) all_strings) stage)))
			(if (or distinct_projection_group validate_order_only (not (nil? export_order)) (not (empty_list? nullable_units))
				(not (empty_list? operand_units)) (not (empty_list? full_units)))
				(filter (qb_facts block) (lambda (fact)
					(not (has? (list 'distinct_projection_group 'validate_order_only 'nullable_join_scopes 'join_operand_scopes
						'full_join_scopes 'join_scope_order 'source_export_order) (car fact))))) (qb_facts block))))
		/* Synthetic projection DISTINCT already groups the same visible tuple.
		Explicit groups must certify wildcard exports in their original scope. */
		(define bound (if distinct_projection_group bound
			(validate_grouped_wildcard_exports bound (cadr field_binding))))
		/* One lexical source instance owns initialization even when physical
		join execution re-enters its scan. This is query-local identity data,
		not a canonical cache/helper name or a request capability. */
		(define bound (if (query_block_invocation_scope? bound)
			(append (slice bound 0 12) (qassoc_set (qb_facts bound) 'invocation_scope_identity path)) bound))
		/* The binding-only directory distinguishes generated transparent
		operands from ordinary derived aliases. It never enters query facts,
		stored views, helper identities or physical execution. */
		/* Every nested operand owns a lexical identity, even when several
		groups preserve the same head alias. An enclosing export must never
		shadow the child relation it reads. */
		(car (reduce (mapIndex retained_units (lambda (index unit)
			(list (binding_path path "operand" index) unit))) (lambda (state item)
				((if (equal? (car (cadr item)) 'full_join) bind_full_join_operand bind_join_operand)
					(car state) entries (cadr item) (car item) all_strings (cadr state)))
			(list bound '()))))))
/* Transparent SQL operand aliases bind once in their original scope. The
complete nullable input then becomes an ordinary logical producer whose
export slots retain those columns without leaking the inner alias scope. */
(define join_operand_source_aliases (lambda (src transparent)
	(coalesceNil (get_assoc transparent (source_alias src) nil) (list (source_alias src)))))

(define join_operand_source_has_nullable_input? (lambda (src)
	(or (source_outer? src)
		(if (query_block? (source_relation src))
			(not (nil? (find (qb_sources (source_relation src)) join_operand_source_has_nullable_input? nil))) false))))

/* A complete nullable operand may own dependent stages without becoming a
row bag or a grouped result. Every stage-output leaf must resolve in that
producer's own declaration catalog; nested producers keep their own catalog. */
(define join_operand_source_supported? (lambda (src stages)
	(if (or (source_is_base_table? src) (row_domain_relation? (source_relation src))
		(union_block? (source_relation src))) true
		(query_block_invocation_scope? (source_relation src)) true
		(source_is_stage_output? src)
		(not (nil? (stage_by_id stages (stage_output_relation_id (source_relation src)))))
		(and (query_block? (source_relation src))
			(begin
				(define inner (source_relation src))
				/* A FROM-less ungrouped producer owns at most one candidate.
				Its WHERE still selects that candidate inside the operand reducer. */
				(and (not (derived_block_needs_operator? inner))
					(reduce (qb_sources inner) (lambda (valid member)
						(and valid (join_operand_source_supported? member (query_block_stage_catalog inner)))) true)))))))

/* FULL is a complete joined operand, not a nullable flag on a flat source.
This logical producer prototype consumes two already bound operand sources
and the binder's direct export slots. Arbitrary consumer expressions, WHERE,
grouping and row windows remain outside the returned UNION boundary.

L FULL JOIN R = (L LEFT JOIN R) UNION ALL (R ANTI JOIN L).
The anti branch asks for ON presence, never tests a nullable data column. Its
EXISTS marker belongs before untangle_query; ordinary Neumann decorrelation
must remove it before physical lowering. All rows stay in native operators.

Repeated volatile programs need a genuine shared evaluation boundary and are
outside this prototype. Repeated native reads use the caller's ordinary scan
visibility/bounds; this constructor introduces no snapshot or locking policy.
The frontend/binder integration must establish complete lexical operands before
calling this constructor, including transparent exports from nested joins. */
(define make_full_outer_join_union (lambda (database left right predicate exports) (begin
	(define input (lambda (source outer condition)
		(list (source_alias source) (source_schema source) (source_relation source)
			outer condition (source_declarations source))))
	(define left (input left false true))
	(define right (input right false true))
	(define sources (list left right))
	(if (equal? (source_alias left) (source_alias right))
		(neumann_fail "full outer join" "operands require distinct bound aliases") true)
	(define left_branch (make_query_block database
		(list left (input right true predicate)) exports true '() nil '() nil nil '() '() '()))
	/* An unresolved external stage cannot establish repeatable evaluation.
	Locally declared stages are resolved by the existing freshness owner. */
	(if (query_requires_fresh_invocation? left_branch (lambda (_id) nil) false)
		(neumann_fail "full outer join" "volatile operands require a shared evaluation contract") true)
	(define anti_exports (map_assoc exports (lambda (_title expression) (begin
		(define info (sql_expr_info sources expression))
		/* The bound export is logical IR. Its scalar compiler may already
		lower the formula, while its SQL type/collation remain authoritative. */
		(match expression
			((symbol get_column) alias _alias_ic _column _column_ic)
			(if (equal? alias (source_alias left))
				(list 'sql_type_expr nil (sql_info_datatype info) (sql_info_collation info))
				(equal? alias (source_alias right)) expression
				(neumann_fail "full outer join" "export reads outside its complete operands"))
			_ (neumann_fail "full outer join" "export slots must be direct bound columns"))))))
	(define presence (make_query_block database (list left) (list "__full_join_present" 1)
		predicate '() nil '() nil nil '() '() '()))
	(define anti_branch (make_query_block database (list right) anti_exports
		(list 'not (list 'inner_select_exists presence)) '() nil '() nil nil '() '() '()))
	(make_union_block 'all (list left_branch anti_branch) '() nil nil
		(list (list 'full_join_expansion true))))))

(define joined_operand_export_directory (lambda (sources alias) (begin
	(define columns (mapIndex sources (lambda (index src)
		(map (binding_source_columns src) (lambda (column)
			(list column (concat "__join:" index ":" column)))))))
	(list
		(merge (mapIndex sources (lambda (index src)
			(merge (map (nth columns index) (lambda (column)
				(list (cadr column) (list 'get_column (source_alias src) false (car column) false))))))))
		(mapIndex sources (lambda (index src)
			(list (source_alias src) (merge (map (nth columns index) (lambda (column)
				(list (car column) (list 'get_column alias false (cadr column) false))))))))))))

(define bound_complete_join_operand (lambda (database sources alias) (begin
	(define exports (joined_operand_export_directory sources alias))
	(define first (car sources))
	(define producer (make_query_block database
		(cons (list (source_alias first) (source_schema first) (source_relation first) false true
			(source_declarations first)) (cdr sources))
		(car exports) true '() nil '() nil nil '() '() '()))
	(list (list alias database producer false true nil) (cadr exports)))))

/* Joined scopes are processed inside-out. The transparent directory resolves
an original member to its complete current producer without flattening that
producer's nullable boundaries. Incoming parent ON belongs outside this FULL;
the right input's incoming ON is this FULL boundary's matching condition. */
(define bind_full_join_operand (lambda (block entries unit path all_strings transparent) (begin
	(define bound_names (lambda (names) (map names (lambda (name)
		(source_alias (binding_entry_source (find entries (lambda (entry)
			(equal? (binding_entry_name entry) name)) nil)))))))
	(define left_names (bound_names (cadr unit)))
	(define right_names (bound_names (nth unit 2)))
	(define select_members (lambda (names)
		(filter (qb_sources block) (lambda (src) (begin
			(define members (join_operand_source_aliases src transparent))
			(define intersects (reduce members (lambda (found name) (or found (has? names name))) false))
			(if intersects
				(if (reduce members (lambda (inside name) (and inside (has? names name))) true) true
					(neumann_fail "bind_query_names" "FULL joined operand boundaries overlap without nesting")) false))))))
	(define left_sources (select_members left_names))
	(define right_sources (select_members right_names))
	(if (or (empty_list? left_sources) (empty_list? right_sources))
		(neumann_fail "bind_query_names" "FULL join requires two complete operands") true)
	(define sources (filter (qb_sources block) (lambda (src)
		(or (contains? left_sources src) (contains? right_sources src)))))
	(define alias (binding_fresh_alias ((nth all_strings 0)) (concat "__full_join:" path)))
	(define left_alias (binding_fresh_alias ((nth all_strings 0)) (concat "__full_left:" path)))
	(define right_alias (binding_fresh_alias ((nth all_strings 0)) (concat "__full_right:" path)))
	(define left (bound_complete_join_operand (qb_schema block) left_sources left_alias))
	(define right (bound_complete_join_operand (qb_schema block) right_sources right_alias))
	(define inner_rewrites (merge (list (cadr left) (cadr right))))
	(define exports (joined_operand_export_directory sources alias))
	(define fields (rewrite_derived_fields_chain inner_rewrites (car exports)))
	(define predicate (rewrite_derived_ref_chain inner_rewrites (source_join_expr (car right_sources))))
	(define producer (make_full_outer_join_union (qb_schema block) (car left) (car right) predicate fields))
	(define first (car left_sources))
	(define grouped (list alias (qb_schema block) producer (source_outer? first) (source_join_expr first) nil))
	(define remaining (merge (map (qb_sources block) (lambda (src)
		(if (equal? (source_alias src) (source_alias first)) (list grouped)
			(contains? sources src) '() (list src))))))
	(define rewritten (reduce (cadr exports) (lambda (current rewrite)
		(rewrite_derived_block_body (car rewrite) (cadr rewrite) current))
		(make_query_block (qb_schema block) remaining (qb_fields block) (qb_where block)
			(qb_group block) (qb_having block) (qb_order block) (qb_limit block) (qb_offset block)
			(qb_hidden block) (qb_stages block) (qb_facts block))))
	(list rewritten (set_assoc transparent alias (merge (map sources (lambda (source)
		(join_operand_source_aliases source transparent)))))))))

(define bind_join_operand (lambda (block entries unit path all_strings transparent)
	(match unit '(head children _left) (begin
		(define names (cons head children))
		(define members (map names (lambda (name)
			(source_alias (binding_entry_source (find entries (lambda (entry)
				(equal? (binding_entry_name entry) name)) nil))))))
		(define sources (filter (qb_sources block) (lambda (src)
			(reduce (join_operand_source_aliases src transparent) (lambda (found alias)
				(or found (has? members alias))) false))))
		(if (empty_list? sources)
			(neumann_fail "bind_query_names" "joined operand has no complete native input") true)
		(if (reduce sources (lambda (valid src)
			(and valid (reduce (join_operand_source_aliases src transparent) (lambda (inside alias)
				(and inside (has? members alias))) true))) true) true
			(neumann_fail "bind_query_names" "joined operand boundaries overlap without nesting"))
		/* Binding owns lexical membership. Operator eligibility belongs after
		untangle_query, when grouped derived inputs have become group stages. */
		(define first (car sources))
		(define alias (binding_fresh_alias ((nth all_strings 0)) (concat "__join_operand:" path ":" head)))
		(define exports (mapIndex sources (lambda (src_index src)
			(map (binding_source_columns src) (lambda (column)
				(list column (concat "__join:" src_index ":" column)))))))
		(define fields (merge (mapIndex sources (lambda (src_index src)
			(merge (map (nth exports src_index) (lambda (export)
				(list (cadr export) (list 'get_column (source_alias src) false (car export) false)))))))))
		(define rewrites (mapIndex sources (lambda (src_index src)
			(list (source_alias src) (merge (map (nth exports src_index) (lambda (export)
				(list (car export) (list 'get_column alias false (cadr export) false)))))))))
		(define producer (make_query_block (qb_schema block)
			(cons (list (source_alias first) (source_schema first) (source_relation first) false true
				(source_declarations first)) (cdr sources)) fields true '() nil '() nil nil '() '() '()))
		(define grouped (list alias (qb_schema block) producer (source_outer? first) (source_join_expr first) nil))
		(define remaining (merge (map (qb_sources block) (lambda (src)
			(if (equal? (source_alias src) (source_alias first)) (list grouped)
				(contains? sources src) '() (list src))))))
		/* This binder installed the projection's destination source above.
		Rewrite its owned body, keeping that source as the intended owner;
		only a nested lexical binder can capture the inserted coordinate. */
		(list (reduce rewrites (lambda (current rewrite)
			(rewrite_derived_block_body (car rewrite) (cadr rewrite) current))
			(make_query_block (qb_schema block) remaining (qb_fields block) (qb_where block)
				(qb_group block) (qb_having block) (qb_order block) (qb_limit block) (qb_offset block)
				(qb_hidden block) (qb_stages block) (qb_facts block)))
			(set_assoc transparent alias (merge (map sources (lambda (source)
				(join_operand_source_aliases source transparent))))))))))

(define bind_query_branches (lambda (branches outer_scopes path all_strings index)
	(match (coalesceNil branches '())
		(cons branch rest) (cons
			(bind_query_names_at branch outer_scopes (binding_path path "branch" index) all_strings)
			(bind_query_branches rest outer_scopes path all_strings (+ index 1)))
		_ '())))

/* Binding context: collision-safe string catalog, region alias counts, root path.
Only flattenable FROM relations share the latter two with their parent. */
(define binding_root_context (lambda (tree path planning_session)
	(list (once (lambda () (binding_collect_string_catalog tree '()))) '() path planning_session)))

(define bind_query_names_at (lambda (query outer_scopes path all_strings)
	(begin
		(define normalized (normalize_query_ast query))
		(if (query_block? normalized)
			(bind_query_block_names normalized outer_scopes path
				(list (nth all_strings 0) (binding_collect_query_aliases normalized '()) path (nth all_strings 3)))
			(if (union_block? normalized)
				(begin
					(define branches (bind_query_branches (union_branches normalized) outer_scopes path all_strings 0))
					(define fields (match branches
						(cons branch _rest) (logical_relation_fields branch '())
						_ '()))
					(make_union_block
						(union_mode normalized)
						branches
						(bind_union_order (union_order normalized) fields
							(concat "__binding:" (concat path ":union-output")))
						(union_limit normalized)
						(union_offset normalized)
						(union_facts normalized)))
				normalized)))))

/* Keep the public binding phase in diagnostics without erasing the
semantic category used by dialect-specific error numbering. */
(define bind_query_names (lambda (query outer_scopes planning_session)
	(try (lambda () (begin
		(define normalized (normalize_query_ast query))
		(bind_query_names_at normalized outer_scopes "query"
			(binding_root_context normalized "query" planning_session))))
		(lambda (failure)
			(match (failure_value failure)
				'("sql-binding-error" kind message)
				(sql_binding_error kind (concat "bind_query_names: " message))
				_ (error failure))))))

(define derived_star_ref? (lambda (alias expr)
	(match expr
		((symbol get_column) tblvar _ "*" _) (or (nil? tblvar) (equal? tblvar alias))
		((quote get_column) tblvar _ "*" _) (or (nil? tblvar) (equal? tblvar alias))
		_ false)))

/* A derived projection may introduce free aliases below another lexical
binder. Rename only those local binders before substitution, so the inserted
coordinate keeps its original owner. Quoted data and relation declarations
are not executable scopes; nested rebinding shadows the renamed coordinate. */
(define derived_projection_reads_alias? (lambda (alias expr)
	(match expr
		((symbol quote) _literal) false
		((symbol query-block) _database sources _fields _condition _grouping _having _ordering _limit _offset _hidden _stages _facts)
		(and (not (has? (source_aliases sources) alias))
			(derived_projection_reads_alias? alias (derived_operator_reference_exprs expr)))
		((symbol group-stage) _id input _domain _keys _aggregates _having _output _ordering _limit _offset _facts)
		(and (not (has? (source_aliases (if (query_block? input) (qb_sources input) (list input))) alias))
			(derived_projection_reads_alias? alias (derived_operator_reference_exprs expr)))
		((symbol get_column) owner _owner_ic _column _column_ic) (equal? owner alias)
		((quote get_column) owner _owner_ic _column _column_ic) (equal? owner alias)
		((symbol membership_truth) probe owner _column)
		(or (equal? owner alias) (derived_projection_reads_alias? alias probe))
		((quote membership_truth) probe owner _column)
		(or (equal? owner alias) (derived_projection_reads_alias? alias probe))
		(cons head tail) (or (derived_projection_reads_alias? alias head)
			(reduce tail (lambda (found child) (or found (derived_projection_reads_alias? alias child))) false))
		_ false)))
(define rename_derived_capture_source (lambda (old_alias new_alias source)
	(source_with_join_expr
		(source_with_relation source (rename_derived_capture_reference old_alias new_alias (source_relation source)))
		(rename_derived_capture_reference old_alias new_alias (source_join_expr source)))))
(define rename_derived_capture_reference (lambda (old_alias new_alias expr) (begin
	(define rename (lambda (child) (rename_derived_capture_reference old_alias new_alias child)))
	(match expr
		((symbol quote) _literal) expr
		((symbol get_column) owner owner_ic column column_ic)
		(list 'get_column (if (equal? owner old_alias) new_alias owner) owner_ic column column_ic)
		((quote get_column) owner owner_ic column column_ic)
		(rename (list (symbol "get_column") owner owner_ic column column_ic))
		((symbol membership_truth) probe owner column)
		(list 'membership_truth (rename probe) (if (equal? owner old_alias) new_alias owner) column)
		((quote membership_truth) probe owner column)
		(rename (list (symbol "membership_truth") probe owner column))
		((symbol query-block) database sources fields condition grouping having ordering limit offset hidden stages facts)
		(if (has? (source_aliases sources) old_alias) expr
			(make_query_block database
				(map sources (lambda (src) (rename_derived_capture_source old_alias new_alias src)))
				(rename fields) (rename condition) (rename grouping) (rename having)
				(rename ordering) (rename limit) (rename offset) (rename hidden) (rename stages)
				(map facts (lambda (fact) (match fact
					((symbol default_alias) name) (list 'default_alias (if (equal? name old_alias) new_alias name))
					_ (rename fact))))))
		((symbol group-stage) _id _input _domain _keys _aggregates _having _output _ordering _limit _offset _facts)
		(if (has? (source_aliases (if (query_block? (gs_input expr)) (qb_sources (gs_input expr))
			(list (gs_input expr)))) old_alias) expr
			(begin
				(define stage (freeze_group_stage_aggregate_outputs expr))
				(make_group_stage (gs_id stage)
					(if (source_alias (gs_input stage))
						(rename_derived_capture_source old_alias new_alias (gs_input stage)) (rename (gs_input stage)))
					(rename (gs_domain stage)) (rename (gs_keys stage)) (rename (gs_aggregates stage))
					(rename (gs_having stage)) (rename (gs_output stage)) (rename (gs_order stage))
					(rename (gs_limit stage)) (rename (gs_offset stage)) (rename (gs_facts stage)))))
		(cons head tail) (cons (rename head) (map tail rename))
		_ expr))))
(define avoid_derived_projection_capture (lambda (alias projection block)
	(reduce (filter (qb_sources block) (lambda (src)
		(derived_projection_reads_alias? (source_alias src) projection)))
		(lambda (current source) (begin
			(define old_alias (source_alias source))
			(define new_alias (binding_fresh_alias
				(binding_collect_string_catalog (list projection current) '())
				(concat "__binding:derived:" alias ":" old_alias)))
			(define renamed (make_query_block (qb_schema current)
				(map (qb_sources current) (lambda (src)
					(if (equal? (source_alias src) old_alias)
						(list new_alias (source_schema src) (source_relation src) (source_outer? src)
							(source_join_expr src) (source_declarations src)) src)))
				(qb_fields current) (qb_where current) (qb_group current) (qb_having current)
				(qb_order current) (qb_limit current) (qb_offset current) (qb_hidden current)
				(qb_stages current) (qb_facts current)))
			(rename_derived_capture_reference old_alias new_alias renamed))) block)))

/* A binding owner may install projection destinations in this very block.
Its own sources deliberately bind those coordinates. Rewrite executable body
positions through the ordinary capture-aware walker, which still protects
every nested query/group scope before substitution. */
(define rewrite_derived_block_body (lambda (alias projection block)
	(make_query_block (qb_schema block)
		(map (qb_sources block) (lambda (src) (rewrite_derived_source alias projection src)))
		(rewrite_derived_ref alias projection (qb_fields block)) (rewrite_derived_ref alias projection (qb_where block))
		(rewrite_derived_ref alias projection (qb_group block)) (rewrite_derived_ref alias projection (qb_having block))
		(rewrite_derived_ref alias projection (qb_order block)) (rewrite_derived_ref alias projection (qb_limit block))
		(rewrite_derived_ref alias projection (qb_offset block)) (rewrite_derived_ref alias projection (qb_hidden block))
		(rewrite_derived_ref alias projection (qb_stages block)) (rewrite_derived_ref alias projection (qb_facts block)))))

(define rewrite_derived_ref (lambda (alias projection expr)
	/* Operator barriers keep their own binding namespace. A derived alias in
	the enclosing block may have the same spelling as a stage's local input;
	substituting there would turn base columns into that stage's own outputs. */
	(if (match expr
		(cons (symbol query-block) _parts)
		(contains? (source_aliases (qb_sources expr)) alias)
		(cons (symbol group-stage) _parts)
		(contains? (source_aliases
			(if (query_block? (gs_input expr)) (qb_sources (gs_input expr))
				(match (gs_input expr)
					'(_alias _schema _relation _outer _join _declarations) (list (gs_input expr))
					_ '()))) alias)
		_ false)
		expr
		/* Flattening installs the projection's free aliases in the enclosing
		scope. Protect nested local binders even when this child has no direct
		read of the eliminated alias: later correlation analysis sees both scopes. */
		(and (query_block? expr)
			(not (identical? (avoid_derived_projection_capture alias projection expr) expr)))
		(rewrite_derived_ref alias projection (avoid_derived_projection_capture alias projection expr))
		(match expr
			((symbol quote) _literal) expr
			((symbol query-block) database sources fields condition grouping having ordering limit offset hidden stages facts)
			(rewrite_derived_block_body alias projection expr)
			((symbol group-stage) id input domain keys aggregates having output ordering limit offset facts)
			/* With no free read anywhere in this stage, substitution cannot
			introduce capture. In particular, do not alpha-rename an input QB
			separately from its aggregate/key consumers in the enclosing stage. */
			(if (not (derived_projection_reads_alias? alias expr))
				(freeze_group_stage_aggregate_outputs expr)
				(make_group_stage id
					(if (source_alias input) (rewrite_derived_source alias projection input)
						(rewrite_derived_ref alias projection input))
					(rewrite_derived_ref alias projection domain) (rewrite_derived_ref alias projection keys)
					(rewrite_derived_ref alias projection aggregates) (rewrite_derived_ref alias projection having)
					(rewrite_derived_ref alias projection output) (rewrite_derived_ref alias projection ordering)
					(rewrite_derived_ref alias projection limit) (rewrite_derived_ref alias projection offset)
					/* Consumers already address this stage's output columns. Closing a
					caller coordinate over a derived projection changes executable
					operands, not the published aggregate interface. */
					(rewrite_derived_ref alias projection
						(gs_facts (freeze_group_stage_aggregate_outputs expr)))))
			((symbol get_column) tblvar _tbl_ignorecase col col_ignorecase) (if (equal? tblvar alias)
				(coalesceNil (field_expr_by_title projection col col_ignorecase) expr)
				expr)
			((quote get_column) tblvar _tbl_ignorecase col col_ignorecase) (if (equal? tblvar alias)
				(coalesceNil (field_expr_by_title projection col col_ignorecase) expr)
				expr)
			(cons head tail) (cons
				(rewrite_derived_ref alias projection head)
				(map tail (lambda (item) (rewrite_derived_ref alias projection item))))
			_ expr))))

/* Declaration payloads describe a relation; they are not expressions in the
eliminated derived alias. Rewrite only executable relation/join positions. */
(define rewrite_derived_source (lambda (alias projection src)
	(source_with_join_expr
		(source_with_relation src (rewrite_derived_ref alias projection (source_relation src)))
		(rewrite_derived_ref alias projection (source_join_expr src)))))

(define rewrite_derived_fields (lambda (alias projection fields)
	(match (coalesceNil fields '())
		(cons title (cons expr rest)) (if (derived_star_ref? alias expr)
			(merge (list projection (rewrite_derived_fields alias projection rest)))
			(cons title (cons (rewrite_derived_ref alias projection expr) (rewrite_derived_fields alias projection rest))))
		_ '())))

(define rewrite_derived_order (lambda (alias projection order_items)
	(map (coalesceNil order_items '()) (lambda (item)
		(match item
			'(expr dir) (list (rewrite_derived_ref alias projection expr) dir)
			_ item)))))


/* Flattening removes the exported relation alias. Every later retained
source body and JOIN predicate consumes that same projection; declaration
packets remain data, while nested local binders use rewrite_derived_ref's
existing capture/shadow protection. */
(define rewrite_sources_for_derived (lambda (alias projection sources)
	(map (coalesceNil sources '()) (lambda (src)
		(rewrite_derived_source alias projection src)))))

(define requalify_source_join_expr (lambda (old_alias new_alias src)
	(source_with_join_expr src
		(requalify_single_source_expr old_alias new_alias (source_join_expr src)))))

(define requalify_source_join_exprs (lambda (old_alias new_alias sources)
	(map (coalesceNil sources '()) (lambda (src)
		(requalify_source_join_expr old_alias new_alias src)))))

/* Predicates already produced inside a derived input refer to its native
column namespace. Close only later predicates which consume this projection;
reapplying the export mapping to its own input would overwrite those columns. */
(define rewrite_derived_where_terms (lambda (alias projection terms)
	(map terms (lambda (term) (rewrite_derived_ref alias projection term)))))

(define rewrite_derived_ref_chain (lambda (rewrites expr)
	(reduce (coalesceNil rewrites '()) (lambda (acc rewrite)
		(match rewrite
			'(alias projection) (rewrite_derived_ref alias projection acc)
			_ acc))
		expr)))

/* Flattening visits the right suffix first, but consumers apply its rewrites
left to right. Close every later projection over an eliminated alias now:
otherwise a later substitution can reintroduce a reference whose rule has
already been consumed. Bound alias identities keep nested scopes separate. */
(define prepend_derived_rewrite (lambda (alias projection rewrites)
	(cons (list alias projection)
		(map rewrites (lambda (rewrite) (rewrite_derived_ref alias projection rewrite))))))

(define rewrite_derived_fields_chain (lambda (rewrites fields)
	(reduce (coalesceNil rewrites '()) (lambda (acc rewrite)
		(match rewrite
			'(alias projection) (rewrite_derived_fields alias projection acc)
			_ acc))
		fields)))

(define rewrite_derived_order_chain (lambda (rewrites order_items)
	(reduce (coalesceNil rewrites '()) (lambda (acc rewrite)
		(match rewrite
			'(alias projection) (rewrite_derived_order alias projection acc)
			_ acc))
		order_items)))

(define requalify_single_source_expr (lambda (old_alias new_alias expr)
	(match expr
		((symbol get_column) tblvar ignorecase col json_path)
		(list (quote get_column) (if (or (nil? tblvar) (equal? tblvar old_alias)) new_alias tblvar) ignorecase col json_path)
		((quote get_column) tblvar ignorecase col json_path)
		(list (quote get_column) (if (or (nil? tblvar) (equal? tblvar old_alias)) new_alias tblvar) ignorecase col json_path)
		(cons head tail) (cons head (map tail (lambda (item) (requalify_single_source_expr old_alias new_alias item))))
		_ expr)))

(define requalify_single_source_fields (lambda (old_alias new_alias fields)
	(map_assoc (coalesceNil fields '()) (lambda (_title expr)
		(requalify_single_source_expr old_alias new_alias expr)))))

(define first_projection_expr (lambda (fields)
	(match (coalesceNil fields '())
		(cons _title (cons expr _rest)) expr
		_ nil)))

(define null_extend_projection_fields (lambda (fields presence)
	(begin
		(if (nil? presence)
			fields
			(map_assoc (coalesceNil fields '()) (lambda (_title expr)
				(list (quote if) (list (quote nil?) presence) nil expr)))))))

/* NULL extension needs a declaration-proven row witness. Neither a nullable
value nor a constant projection distinguishes a real row from a missing one.
When no witness exists, the caller keeps the complete relational operand. */
(define derived_projection_presence (lambda (src alias lateral) (begin
	(define column (if (source_outer? src) nil
		(find (source_columns src) (lambda (column) (not (column "Null"))) nil)))
	(if column (list 'get_column alias false (column "Field") false)
		lateral (neumann_fail "untangle_query" "lateral outer projection needs a non-null row-presence key")
		nil))))

/* A strict conjunct in ON can also prove presence: a matched row satisfying
column = value cannot have NULL in column. Inspect the substituted projection,
not its output name; COALESCE, null-safe equality and OR do not prove this.
Only a direct column of the preserved base input is a reusable witness. */
(define derived_join_projection_presence (lambda (src inner lateral) (begin
	(define base (car (qb_sources inner)))
	(define alias (source_alias src))
	(define declared (derived_projection_presence base alias false))
	(define witness (if (or declared (source_outer? base)) nil
		(reduce (split_and_terms (source_join_expr src)) (lambda (found term)
			(if found found
				(match term
					((symbol equal??) left right)
					(find (map (list left right) (lambda (operand)
						(match operand
							((symbol get_column) owner _ci _column false)
							(if (equal? owner alias)
								(begin
									(define projected (rewrite_derived_ref alias (qb_fields inner) operand))
									(match projected
										((symbol get_column) input _input_ci _input_column false)
										(if (equal? input (source_alias base)) projected nil)
										_ nil)) nil)
							_ nil))) (lambda (column) (not (nil? column))) nil)
					_ nil))) nil)))
	(if declared declared
		witness (requalify_single_source_expr (source_alias base) alias witness)
		lateral (neumann_fail "untangle_query" "lateral outer projection needs a non-null row-presence key")
		nil))))
/* A helper-dependent filter belongs to the complete right operand, before
LEFT JOIN null extension. Flattening it onto the base source would require that
source to read a later helper which in turn reads the base: a dependency cycle.
The ordinary relation-operand lowerer streams this semantic boundary. */
(define derived_join_requires_operand? (lambda (src inner lateral)
	(begin
		(define sources (qb_sources inner))
		(if (and (source_outer? src) (not (empty_list? sources)))
			(if (or (equal? (count sources) 1) (scalar_source_shape_supported? sources))
				(if (derived_block_needs_operator? inner) false
					(begin
						(define base (car sources))
						(define predicate_aliases (query_exprs_alias_set (source_alias base)
							(list (qb_where inner) (source_join_expr base)
								(rewrite_derived_ref (source_alias src) (qb_fields inner) (source_join_expr src)))))
						/* A mandatory helper filters the right operand even without
						an explicit predicate above it. Moving it outside the LEFT
						join would discard unmatched callers after null extension. */
						(or (nil? (derived_join_projection_presence src inner lateral))
							(reduce (cdr sources) (lambda (needed helper)
								(or needed (not (source_outer? helper))
									(has_assoc? predicate_aliases (source_alias helper)))) false))))
				false)
			false))))

(define literal_true? (lambda (expr)
	(match expr
		true true
		_ false)))

(define literal_false? (lambda (expr)
	(match expr
		false true
		_ false)))

(define build_and_terms (lambda (terms)
	(begin
		(define filtered (filter (coalesceNil terms '()) (lambda (term) (not (literal_true? (coalesceNil term true))))))
		(if (empty_list? filtered)
			true
			(if (single_source? filtered)
				(car filtered)
				(cons (quote and) filtered))))))

(define combine_where (lambda (a b)
	(combine_where_terms (list a b) true)))

/* DELETE may consume a transparent single-input projection without its SQL
values identifying a row. Prove only its logical target occurrence here; normal
binding/decorrelation still owns every field, predicate and window stage. The
physical mutation sink later captures the actual native row references. */
(define logical_projection_mutation_target (lambda (query)
	(if (not (query_block? query)) nil
		(or (not (single_source? (qb_sources query)))
			(not (empty_list? (qb_group query))) (not (nil? (qb_having query)))
			(query_block_has_aggregates? query) (qassoc_get (qb_facts query) 'select_distinct false)
			(not (empty_list? (qb_order query))) (not (nil? (qb_limit query)))
			(not (nil? (qb_offset query))) (not (empty_list? (qb_stages query)))
			(query_block_invocation_scope? query)) nil
		(begin
			(define input (car (qb_sources query)))
			(if (or (source_outer? input) (source_lateral? input)) nil
				(source_is_native_table? input) input
				(query_block? (source_relation input))
				(logical_projection_mutation_target (source_relation input)) nil)))))

/* Structural upper bound per actual caller binding, never a row-count estimate.
A source-free projection/filter owns at most one candidate. Joining only such
query producers cannot multiply that bound. Native/function/set/stage sources
and invocation/group owners keep their existing cardinality contracts. */
(define query_block_at_most_one_candidate? (lambda (block)
	(and (query_block? block)
		(empty_list? (qb_group block)) (nil? (qb_having block))
		(not (query_block_has_aggregates? block))
		(empty_list? (qb_stages block)) (not (query_block_invocation_scope? block))
		(not (qassoc_get (qb_facts block) 'fresh_invocation false))
		(reduce (qb_sources block) (lambda (bounded source)
			(and bounded (query_block_at_most_one_candidate? (source_relation source)))) true))))

/* Called only after the existing child binding/untangle owner. A positive
literal window cannot reject the sole possible candidate. Preserve every
other query field and all validation, source and invocation boundaries. */
(define derived_query_without_neutral_single_row_limit (lambda (block)
	(if (and (query_block? block) (int? (logical_window_literal_value (qb_limit block)))
		(>= (logical_window_literal_value (qb_limit block)) 1) (nil? (qb_offset block))
		(query_block_at_most_one_candidate? block))
		(make_query_block (qb_schema block) (qb_sources block) (qb_fields block)
			(qb_where block) (qb_group block) (qb_having block) (qb_order block)
			nil (qb_offset block) (qb_hidden block) (qb_stages block) (qb_facts block))
		block)))

(define derived_block_needs_operator? (lambda (block)
	(or (query_block_invocation_scope? block) (not (empty_list? (qb_group block)))
		(or (not (nil? (qb_having block)))
			(or (not (nil? (qb_limit block)))
				(or (not (nil? (qb_offset block)))
					(query_block_has_local_aggregates? block)))))))

(define untangle_flattened_base_source (lambda (src ctx)
	(list
		(source_alias src)
		(source_schema src)
		(normalize_query_ast (source_relation src))
		(source_outer? src)
		(source_join_expr src) (source_declarations src))))

/* Closed scalar whitelist: volatile/UDF evaluation is not a reusable
contribution. More expression families require an explicit purity contract. */

(define contribution_pure_expr? (lambda (expr)
	(if (query_session_read? expr)
		(string? (cadr (query_session_read_expr expr)))
		(match expr
			((symbol get_column) _alias _ci _column _cci) true
			/* SQL builtin resolution may retain either its symbol or procedure.
			The zero-argument timestamp overload reads the clock and stays out. */
			((symbol unix_timestamp) value) (contribution_pure_expr? value)
			(cons head tail) (and
				(or (and (symbol? head)
					(contains? '("and" "or" "not" "equal?" "equal??" "<" "<=" ">" ">="
						"coalesceNil" "if" "nil?" "+" "-" "*" "/" "min" "max" "sql_in" "list"
						"sql_not" "date_add" "str_to_date" "format_date" "from_unixtime") (string head)))
					(contains? (list + - * / min max equal? equal?? < <= > >= coalesceNil nil? sql_in sql_not not list
						date_add str_to_date format_date from_unixtime) head)
					(and (equal? head unix_timestamp) (equal? (count tail) 1)))
				(reduce tail (lambda (ok item) (and ok (contribution_pure_expr? item))) true))
			_ (or (nil? expr) (number? expr) (string? expr) (expression_equal? expr true) (expression_equal? expr false))))))

/* Eliminating a zero-source JOIN is safe only when its projection is a
constant or positional-parameter row. Recognize typed literals without losing
their SQL contracts, and keep parameter reads invocation-bound. Clocks, mutable
SQL variables and arbitrary executable expressions still need a relation operator.
This proof is separate from the literal-rows optimization, whose correlation
domain contract is narrower. */
(define constant_derived_projection_expr? (lambda (expr)
	(match expr
		((symbol sql_type_expr) value _type _collation) (constant_derived_projection_expr? value)
		((quote sql_type_expr) value _type _collation) (constant_derived_projection_expr? value)
		((symbol session) key) (and (string? key) (regexp_test key "^v[0-9]+$"))
		((quote session) key) (and (string? key) (regexp_test key "^v[0-9]+$"))
		_ (or (logical_literal_value? expr) (logical_sql_null_literal? expr)))))

/* LEFT projection substitution repeats ON for its exported values. Reuse
the common closed purity proof on a separate expression-only copy; the actual
projection keeps all frontend type/collation annotations. Only positional input
bindings are stable here, unlike mutable SQL session variables. */
(define constant_derived_join_predicate? (lambda (expr)
	(and (reduce (query_expr_session_reads expr) (lambda (valid read)
		(and valid (match read ((symbol session) key)
			(and (string? key) (regexp_test key "^v[0-9]+$")) _ false))) true)
		(contribution_pure_expr? (fold_single_literal_expr '() (sql_type_lower_annotations '() expr))))))

(define constant_derived_join_substitution? (lambda (src inner)
	(and (literal_true? (coalesceNil (qb_where inner) true))
		(empty_list? (qb_order inner)) (empty_list? (qb_hidden inner))
		(empty_list? (qb_stages inner))
		(reduce (extract_assoc (qb_fields inner) (lambda (_name expr) expr))
			(lambda (valid expr) (and valid (constant_derived_projection_expr? expr))) true)
		(or (not (source_outer? src))
			(constant_derived_join_predicate? (coalesceNil
				(rewrite_derived_ref (source_alias src) (qb_fields inner) (source_join_expr src)) true))))))

/* Only reconsider an already-untangled lateral constant row after an earlier
constant projection has been substituted. Native declaration headers and
unknown query facts retain their original operand owner. The existing purity
and literal-fold owners inspect the actual scalar syntax; executable fields
keep their original type/NULL contracts in the returned query. */
(define reconsidered_constant_derived_relation (lambda (src) (begin
	(define relation (source_relation src))
	(if (not (query_block? relation)) nil
		(if (and (source_lateral? src)
			(expression_equal? (source_schema src) (qb_schema relation))
			(empty_list? (coalesceNil (source_declarations src) '()))
			(empty_list? (qb_sources relation))
			(empty_list? (qb_group relation)) (nil? (qb_having relation))
			(empty_list? (qb_order relation)) (nil? (qb_limit relation))
			(nil? (qb_offset relation)) (empty_list? (qb_hidden relation))
			(empty_list? (qb_stages relation))
			(literal_true? (coalesceNil (qb_where relation) true))
			(not (query_block_invocation_scope? relation))
			(reduce (qb_facts relation) (lambda (valid fact) (and valid
				(match fact
					((symbol lateral) value) (expression_equal? value true)
					((symbol join_relation_units) units) (empty_list? units)
					_ false))) true)
			(reduce (extract_assoc (qb_fields relation) (lambda (_name expr) expr))
				(lambda (pure expr) (and pure (or (expression_equal? expr (sql_null_literal))
					(contribution_pure_expr? expr)))) true)
			/* This raw proof must precede the predicate owner: annotation
			lowering inside that owner can invoke a supplied compiler. */
			(or (expression_equal? (coalesceNil (source_join_expr src) true) (sql_null_literal))
				(expression_equal? (contribution_pure_expr?
					(coalesceNil (source_join_expr src) true)) true))
			(constant_derived_join_predicate? (coalesceNil (source_join_expr src) true)))
			(begin
				(define folded (make_query_block (qb_schema relation) (qb_sources relation)
					(fold_single_literal_fields '() (qb_fields relation)) (qb_where relation)
					(qb_group relation) (qb_having relation) (qb_order relation)
					(qb_limit relation) (qb_offset relation) (qb_hidden relation)
					(qb_stages relation) (qb_facts relation)))
				(if (constant_derived_join_substitution? src folded) folded nil))
			nil)))))

/* No untangle pass or global fixed point: each recursive step consumes one
remaining suffix source. A successful substitution uses the same JOIN/NULL,
projection, predicate and stage owners as the original constant elimination. */
(define reconsider_constant_derived_tail (lambda (tail) (begin
	(define sources (nth tail 0))
	(if (empty_list? sources) tail
		(begin
			(define src (car sources))
			(define remaining (list (cdr sources) (nth tail 1) (nth tail 2) (nth tail 3)))
			(define folded (reconsidered_constant_derived_relation src))
			(if (nil? folded)
				(begin
					(define rest (reconsider_constant_derived_tail remaining))
					(list (cons src (nth rest 0)) (nth rest 1) (nth rest 2) (nth rest 3)))
				(flatten_constant_derived_join src folded remaining)))))))

(define flatten_constant_derived_join (lambda (src inner tail) (begin
	(define alias (source_alias src))
	(define projection (qb_fields inner))
	(define matched (coalesceNil (rewrite_derived_ref alias projection (source_join_expr src)) true))
	/* The right row exists independently of its nullable payload. ON selects
	that one candidate; a LEFT JOIN keeps every left row and NULL-extends only
	its exported values. No filter may cross that outer-join boundary. */
	(define effective_projection (if (source_outer? src)
		(map_assoc projection (lambda (_name expr) (list (quote if) matched expr (sql_null_literal))))
		projection))
	(reconsider_constant_derived_tail (list
		(rewrite_sources_for_derived alias effective_projection (nth tail 0))
		(prepend_derived_rewrite alias effective_projection (nth tail 1))
		(if (source_outer? src)
			(rewrite_derived_where_terms alias effective_projection (nth tail 2))
			(cons matched (rewrite_derived_where_terms alias effective_projection (nth tail 2))))
		(rewrite_derived_ref alias effective_projection (nth tail 3)))))))

(define first_partition_row_stage? (lambda (stage)
	(and (group_stage? stage)
		(equal? (qassoc_get (gs_facts stage) 'null_semantics nil) 'rows)
		(equal? (stage_result_max_rows_per_partition stage) 1)
		(equal? (qassoc_get (gs_facts stage) 'partition_limit nil) 1)
		(equal? (qassoc_get (gs_facts stage) 'partition_offset 0) 0)
		(equal? (qassoc_get (gs_facts stage) 'on_overflow nil) 'ignore)
		(not (qassoc_get (gs_facts stage) 'preserve_empty_domain true))
		(source_is_native_table? (gs_input stage))
		(single_source? (gs_aggregates stage))
		(empty_list? (gs_output stage)) (empty_list? (gs_order stage))
		(nil? (gs_having stage)) (nil? (gs_limit stage)) (nil? (gs_offset stage))
		(not (empty_list? (qassoc_get (gs_facts stage) 'lookup-keys '())))
		(equal? (count (gs_keys stage)) (count (qassoc_get (gs_facts stage) 'lookup-keys '())))
		(begin
			(define aggregate (car (gs_aggregates stage)))
			(define payload (match (car aggregate)
				((symbol scalar_order_value) value _order _directions _offset) value
				_ (car aggregate)))
			(and (expression_equal? (nth aggregate 1) (scalar_once_reduce_first))
				(nil? (nth aggregate 2))
				(match payload (cons (symbol list) (cons 1 values)) (not (empty_list? values)) _ false))))))

(define logical_source_input_exprs (lambda (stages source)
	(if (stage_output_relation? (source_relation source))
		(begin
			(define stage (stage_by_id stages (stage_output_relation_id (source_relation source))))
			(if (first_partition_row_stage? stage) (gs_domain stage) '()))
		(logical_relation_free_column_refs (source_relation source)))))

(define lateral_single_row_relation_supported? (lambda (relation outer_sources)
	(and (query_block? relation)
		(single_source? outer_sources)
		(source_is_native_table? (car outer_sources))
		(single_source? (qb_sources relation))
		(source_is_native_table? (car (qb_sources relation)))
		(scalar_once_supported? relation)
		(not (empty_list? (qb_fields relation)))
		(not (query_block_has_aggregates? relation))
		(empty_list? (qb_stages relation))
		(not (query_block_invocation_scope? relation))
		(nil? (qb_offset relation))
		(not (empty_list? (logical_relation_free_column_refs relation)))
		(reduce (logical_relation_free_column_refs relation) (lambda (complete reference) (begin
			(define owner (source_for_alias outer_sources nil (nth reference 1) (nth reference 2)))
			(and complete (not (nil? owner)) (source_is_native_table? owner)
				(not (nil? (source_column_declaration owner (nth reference 3) (nth reference 4))))))) true)
		(not (scalar_projection_outer_only? (qb_sources relation) outer_sources
			(cons 'list (extract_assoc (qb_fields relation) (lambda (_title value) value)))))
		(not (expr_contains_window? (list (qb_fields relation) (qb_hidden relation) (qb_order relation))))
		(not (expr_contains_subquery? (list (qb_fields relation) (qb_hidden relation)
			(qb_where relation) (qb_order relation))))
		(empty_list? (btw2025_terms_outer_column_refs (map (qb_order relation) car)
			(qb_sources relation) outer_sources))
		(not (query_requires_fresh_invocation? relation nil false)))))

(define make_lateral_single_row_source (lambda (src relation outer_sources ctx)
	(begin
		(define titles (binding_field_titles (qb_fields relation)))
		(define infos (map (produceN (count titles)) (lambda (index)
			(sql_projection_info_at relation index outer_sources))))
		(define values (extract_assoc (qb_fields relation) (lambda (_title value) value)))
		(define bundled (make_query_block (qb_schema relation) (qb_sources relation)
			(list "row" (cons 'list (cons 1 values))) (qb_where relation)
			(qb_group relation) (qb_having relation) (qb_order relation)
			(qb_limit relation) (qb_offset relation) (qb_hidden relation)
			(qb_stages relation) (qb_facts relation)))
		/* This existing owner performs contextual correlation analysis and
		complete predicate/payload/session D substitution before physical work. */
		(define rewritten (btw2025_resolve_dependent_subquery
			(make_dependent_subquery_marker 'scalar nil bundled outer_sources) ctx))
		(if (and (single_source? (nth rewritten 1)) (single_source? (nth rewritten 2))) true
			(neumann_fail "untangle_query" "bounded lateral row requires one complete first partition"))
		(define scalar (car (nth rewritten 1)))
		(define stage_id (concat "row-first:" (stable_structural_hash (list (gs_id scalar) 'rows) true)))
		/* Preserve the actual bound reducer/input/domain, but publish a row
		contract: no synthetic empty scalar row escapes the relational boundary. */
		(define stage (make_group_stage stage_id (gs_input scalar) (gs_domain scalar)
			(gs_keys scalar) (gs_aggregates scalar) nil '() '() nil nil
			(qassoc_set (qassoc_set (gs_facts scalar) 'null_semantics 'rows) 'preserve_empty_domain false)))
		(if (first_partition_row_stage? stage) true
			(neumann_fail "untangle_query" "bounded lateral row lost its complete ordered tuple"))
		(define alias (exists_stage_alias stage_id))
		(define tuple (list 'get_column alias false
			(aggregate_col_name_using (gs_input stage) (car (gs_aggregates stage))) false))
		(define projection (merge (mapIndex titles (lambda (index title) (begin
			(define info (nth infos index))
			(list title (list 'sql_type_expr
				(list 'if (list 'nil? tuple) nil (list 'nth tuple (+ index 1)))
				(sql_info_datatype info) (sql_info_collation info))))))))
		(define source (list alias (group_stage_schema stage) (make_stage_output_relation stage_id)
			(source_outer? src)
			(combine_where (make_stage_binding_join_condition alias (group_key_cols (gs_keys stage))
				(gs_keys stage) (qassoc_get (gs_facts stage) 'lookup-keys '()))
				(combine_where (list 'not (list 'nil? tuple))
					(rewrite_derived_ref (source_alias src) projection (source_join_expr src)))) nil))
		(list source projection stage))))

/* A grouped read of the writer's own temporary relation belongs to the
same invocation. Preserve its native declaration on the group input so the
physical preparation still reads fresh rows. Only the flattening decision
may treat that exact source as bound, including through a join operand. */
(define grouped_mutation_input (lambda (inner target) (begin
	(define matching_input (lambda (query)
		(if (and (query_block? query) (not (empty_list? (qb_sources query))))
			(begin
				(define input (car (qb_sources query)))
				(if (and (source_is_native_table? input) (source_invocation_lifetime? input)
					(equal? (source_schema input) (source_schema target))
					(expression_equal? (source_storage_relation input) (source_storage_relation target))
					(not (nil? ((source_declarations target) "generation")))
					(expression_equal? ((source_declarations input) "generation")
						((source_declarations target) "generation")))
					input nil)) nil)))
	(if (or (nil? target) (not target)) false
		(not (empty_list? (qb_group inner))) (matching_input inner)
		(reduce (qb_stages inner) (lambda (found stage)
			(if found found (group_stage? stage) (matching_input (gs_input stage)) false)) false)))))

/* A complete invocation producer is a semantic relation boundary before
limited/grouped-derived rewrites. The existing freshness owner walks its real
nested sources and local stage scopes as well as scalar fields; an expression-
only projection would lose a catalog input hidden below ORDER/LIMIT. */
(define flatten_source_list (lambda (sources ctx preceding rank_projection projection_target) (if (empty_list? sources)
	(list (list) (list) (list) (list))
	(begin
		(define src (car sources))
		(define rest (cdr sources))
		(define raw_relation (normalize_query_ast (source_relation src)))
		(define relation (if (literal_only_union_block? raw_relation)
			(literal_union_relation raw_relation) raw_relation))
		(define tail (flatten_source_list rest ctx
			(if (nil? preceding) nil (append preceding src)) rank_projection false)) (define tail_sources (nth tail 0))
		(define tail_rewrites (nth tail 1))
		(define tail_wheres (nth tail 2))
		(define tail_stages (nth tail 3))
		(if (and (source_lateral? src) (query_block? relation)
			(lateral_single_row_relation_supported? relation preceding))
			(begin
				(define row (make_lateral_single_row_source src relation preceding ctx))
				(list (cons (car row) (rewrite_sources_for_derived (source_alias src) (cadr row) tail_sources))
					(prepend_derived_rewrite (source_alias src) (cadr row) tail_rewrites)
					(rewrite_derived_where_terms (source_alias src) (cadr row) tail_wheres)
					(cons (nth row 2) tail_stages)))
			(if (or (stage_output_relation? relation)
				(or (or (string? relation) (local_relation_reference? relation)) (or (table_function_relation? relation) (row_domain_relation? relation))))
				(begin
					(list
						(cons (list (source_alias src) (source_schema src) relation (source_outer? src) (source_join_expr src)
							(if (or (string? relation) (local_relation_reference? relation)
								(table_function_relation? relation)) (source_declarations src) nil))
							tail_sources)
						tail_rewrites
						tail_wheres
						tail_stages))
				(if (union_block? relation)
					(begin
						(if (and (source_lateral? src)
							(or (not (empty_list? (union_order relation))) (not (nil? (union_limit relation))) (not (nil? (union_offset relation)))))
							(neumann_fail "untangle_query" "lateral UNION ORDER/LIMIT needs partitioned domain lowering") true)
						(define producer_ctx (if (source_lateral? src)
							(make_uctx ctx (list (list (quote outer-sources)
								(merge (list preceding (uctx_get ctx (quote outer-sources) (list))))))) ctx))
						(define producer (untangle_union_block relation producer_ctx))
						(define bound (source_with_declarations (source_with_relation src producer)
							(logical_relation_declarations producer (uctx_get ctx (quote outer-sources) (list)))))
						(list (cons bound tail_sources) tail_rewrites tail_wheres tail_stages))
					(begin
						(define alias (source_alias src))
						(define lateral (source_lateral? src))
						(define lateral_sources (if lateral (merge (list preceding
							(uctx_get ctx (quote outer-sources) (list)))) (list)))
						(define lateral_once (and lateral (single_row_derived_supported? relation)
							(not (expr_contains_window? (list (qb_fields relation) (qb_hidden relation))))))
						(if (and lateral (not lateral_once) (or (not (nil? (qb_limit relation)))
							(not (nil? (qb_offset relation)))
							(expr_contains_window? (list (qb_fields relation) (qb_hidden relation)))))
							(neumann_fail "untangle_query" "lateral ORDER/LIMIT or windows need partitioned domain lowering") true)
						(define inner (untangle_query relation (if lateral
							(make_uctx ctx (list (list (quote outer-sources) lateral_sources))) ctx)))
						(define inner (derived_query_without_neutral_single_row_limit inner))
						(define ancestor_sources (uctx_get ctx (quote outer-sources) (list)))
						(define inner (if (and (not lateral) (grouped_derived_relation? inner)
							(not (empty_list? (btw2025_relation_outer_column_refs inner ancestor_sources))))
							(make_scalar_aggregate_stage_rewrite_using inner
								(list ancestor_sources relation (uctx_get ctx (quote btw2025-current-info) nil)) true)
							inner))
						(if (union_block? inner)
							(begin
								(if (and lateral
									(or (not (empty_list? (union_order inner)))
										(not (nil? (union_limit inner))) (not (nil? (union_offset inner)))))
									(neumann_fail "untangle_query" "lateral UNION ORDER/LIMIT needs partitioned domain lowering") true)
								(define producer (if lateral
									(make_union_block (union_mode inner) (union_branches inner)
										(union_order inner) (union_limit inner) (union_offset inner)
										(qassoc_set (union_facts inner) (quote lateral) true)) inner))
								(list (cons (source_with_declarations (source_with_relation src producer)
									(logical_relation_declarations producer (uctx_get ctx (quote outer-sources) (list)))) tail_sources)
									tail_rewrites tail_wheres tail_stages))
							(and lateral_once (single_row_derived_supported? inner))
							(begin
								(define staged (make_lateral_once_stage_source src inner lateral_sources ctx))
								(define projection (nth staged 1))
								(list
									(merge (list (nth staged 0) (map tail_sources (lambda (source)
										(rewrite_derived_source alias projection source)))))
									(prepend_derived_rewrite alias projection tail_rewrites)
									(if (source_outer? src) (rewrite_derived_where_terms alias projection tail_wheres)
										(cons (nth staged 3) (rewrite_derived_where_terms alias projection tail_wheres)))
									(merge (list (nth staged 2) (qb_stages inner)
										(map tail_stages (lambda (stage) (rewrite_derived_ref alias projection stage)))))))
							(or (query_block_invocation_scope? inner) (query_requires_fresh_invocation? inner nil
								/* In a projected DELETE the target remains the input of the
								same native scan. Its own lifetime need not force a derived
								table, which would discard the physical row references. */
								(if (and projection_target (single_source? (qb_sources inner))
									(source_is_native_table? (car (qb_sources inner)))) (car (qb_sources inner)) (grouped_mutation_input inner (uctx_get ctx
										'mutation_input false)))))
							(list (cons (source_with_relation src inner) tail_sources)
								tail_rewrites tail_wheres tail_stages) (derived_join_requires_operand? src inner lateral)
							(list (cons (source_with_relation src inner) tail_sources)
								tail_rewrites tail_wheres tail_stages)
							(derived_block_needs_operator? inner)
							(if (grouped_derived_relation? inner)
								(begin
									(define staged (if lateral
										(make_lateral_aggregate_stage_source alias inner lateral_sources ctx)
										(make_grouped_derived_stage_source src alias inner)))
									(list
										(merge (list (nth staged 0)
											(rewrite_sources_for_derived alias (nth staged 1) tail_sources)))
										(prepend_derived_rewrite alias (nth staged 1) tail_rewrites)
										(rewrite_derived_where_terms alias (nth staged 1) tail_wheres)
										(cons (nth staged 2) (merge (list (if lateral (qb_stages inner) (nth staged 3))
											(rewrite_derived_ref alias (nth staged 1) tail_stages))))))
								(if (ordered_limited_derived_supported? inner src)
									/* Only literal bounds admit compile-time rank arithmetic. Executable
									bounds and owned helpers stay on the complete ordered producer. */
									(if (and rank_projection (source_is_native_table? (car (qb_sources inner)))
										(empty_list? (query_expr_session_reads (qb_where inner)))
										(empty_list? (qb_stages inner)) (single_source? (qb_sources inner))
										(number? (logical_window_literal_value (qb_limit inner)))
										(or (nil? (qb_offset inner)) (number? (logical_window_literal_value (qb_offset inner)))))
										(begin
											(define staged (make_ordered_limited_derived_rewrite src alias inner))
											(define requalified_inner_stages (requalify_stages_for_derived (source_alias (car (qb_sources inner))) alias (qb_stages inner)))
											(list
												(merge (list (nth staged 0) tail_sources))
												(prepend_derived_rewrite alias (nth staged 1) tail_rewrites)
												(cons (nth staged 2) tail_wheres)
												(cons (nth staged 3) (merge (list requalified_inner_stages tail_stages)))))
										(list (cons (source_with_relation src inner) tail_sources) tail_rewrites tail_wheres tail_stages))
									/* Keep LIMIT 1 on the same complete relation path as other windows.
									The bounded producer owns ordering before outer filtering/null extension. */
									(list (cons (source_with_relation src inner) tail_sources)
										tail_rewrites tail_wheres tail_stages)))
							(begin
								(define inner_sources (coalesceNil (qb_sources inner) (list)))
								(if (empty_list? inner_sources)
									(if (constant_derived_join_substitution? src inner)
										(flatten_constant_derived_join src inner tail)
										(list (cons (source_with_relation src inner) tail_sources)
											tail_rewrites tail_wheres tail_stages))
									(if (equal? (count inner_sources) 1)
										(begin
											(define only_inner (car inner_sources))
											(define inner_alias (source_alias only_inner))
											(define requalified_inner_stages (requalify_stages_for_derived inner_alias alias (qb_stages inner)))
											(define stage_rebinding (rebind_derived_stages alias requalified_inner_stages))
											(define projection (rebind_derived_stage_expr stage_rebinding
												(requalify_single_source_fields inner_alias alias (qb_fields inner))))
											(define effective_projection (if (source_outer? src)
												(null_extend_projection_fields projection
													(derived_join_projection_presence src inner lateral))
												projection))
											(define inner_where (rebind_derived_stage_expr stage_rebinding (requalify_single_source_expr inner_alias alias
												(combine_where (qb_where inner) (source_join_expr only_inner)))))
											(define outer_join (rewrite_derived_ref alias projection (source_join_expr src)))
											(define joined_condition (if (or (source_outer? src) (not (nil? outer_join)))
												(combine_where inner_where outer_join)
												nil))
											(define parent_condition (if (nil? joined_condition) inner_where nil))
											(list
												(cons
													(list
														alias
														(source_schema only_inner)
														(rebind_derived_stage_expr stage_rebinding (source_relation only_inner))
														(source_outer? src)
														joined_condition (source_declarations only_inner))
													(rewrite_sources_for_derived alias effective_projection tail_sources))
												(prepend_derived_rewrite alias effective_projection tail_rewrites)
												(if (nil? parent_condition)
													(rewrite_derived_where_terms alias effective_projection tail_wheres)
													(cons parent_condition (rewrite_derived_where_terms alias effective_projection tail_wheres)))
												(merge (list (nth stage_rebinding 0)
													(rewrite_derived_ref alias effective_projection tail_stages)))))
										(if (or (source_outer? src)
											(and (not (nil? (source_join_expr src)))
												(or lateral (scalar_source_shape_supported? inner_sources)
													(not (reduce (qb_fields inner) (lambda (ok field)
														(and ok (contribution_pure_expr? field))) true)))))
											(if (scalar_source_shape_supported? inner_sources)
												(begin
													(define only_inner (car inner_sources))
													(define inner_alias (source_alias only_inner))
													(define requalified_inner_stages (requalify_stages_for_derived inner_alias alias (qb_stages inner)))
													(define stage_rebinding (rebind_derived_stages alias requalified_inner_stages))
													(define projection (rebind_derived_stage_expr stage_rebinding
														(requalify_single_source_fields inner_alias alias (qb_fields inner))))
													(define effective_projection (if (source_outer? src)
														(null_extend_projection_fields projection
															(derived_join_projection_presence src inner lateral))
														projection))
													(define inner_where (rebind_derived_stage_expr stage_rebinding (requalify_single_source_expr inner_alias alias
														(combine_where (qb_where inner) (source_join_expr only_inner)))))
													(define outer_join (rewrite_derived_ref alias projection (source_join_expr src)))
													(define joined_condition (combine_where inner_where outer_join))
													(define derived_base_source (list
														alias
														(source_schema only_inner)
														(rebind_derived_stage_expr stage_rebinding (source_relation only_inner))
														(source_outer? src)
														joined_condition (source_declarations only_inner)))
													(define derived_stage_sources (rebind_derived_stage_sources stage_rebinding
														(requalify_source_join_exprs inner_alias alias (cdr inner_sources))))
													(list
														(merge (list
															(list derived_base_source)
															derived_stage_sources
															(rewrite_sources_for_derived alias effective_projection tail_sources)))
														(prepend_derived_rewrite alias effective_projection tail_rewrites)
														(rewrite_derived_where_terms alias effective_projection tail_wheres)
														(merge (list (nth stage_rebinding 0)
															(rewrite_derived_ref alias effective_projection tail_stages)))))
												(if (reduce inner_sources (lambda (valid member)
													(and valid (join_operand_source_supported? member (query_block_stage_catalog inner)))) true)
													(list (cons (source_with_relation src inner) tail_sources)
														tail_rewrites tail_wheres tail_stages)
													(neumann_fail "untangle_query" "joined operand streaming requires supported native or bounded relation inputs")))
											(list
												(merge (list inner_sources (rewrite_sources_for_derived alias (qb_fields inner) tail_sources)))
												(prepend_derived_rewrite alias (qb_fields inner) tail_rewrites)
												(cons (combine_where (qb_where inner)
													(rewrite_derived_ref alias (qb_fields inner) (source_join_expr src)))
													(rewrite_derived_where_terms alias (qb_fields inner) tail_wheres))
												(merge (list (qb_stages inner)
													(rewrite_derived_ref alias (qb_fields inner) tail_stages)))))))))))))))))

(define combine_where_terms (lambda (terms seed)
	(build_and_terms (merge (list
		(split_and_terms (coalesceNil seed true))
		(merge (map (coalesceNil terms '()) (lambda (term) (split_and_terms (coalesceNil term true))))))))))

(define untangle_source_join_expr_with_stages (lambda (src outer_sources ctx)
	(match (source_join_expr src)
		nil (list src '() '())
		join_expr (begin
			(define rewritten (untangle_expr_with_stages join_expr outer_sources ctx))
			(list
				(source_with_join_expr src (nth rewritten 0))
				(nth rewritten 1)
				(nth rewritten 2))))))

(define untangle_source_join_exprs_with_stages (lambda (sources outer_sources ctx)
	(match (coalesceNil sources '())
		(cons src rest) (begin
			(define head (untangle_source_join_expr_with_stages src outer_sources ctx))
			(define tail (untangle_source_join_exprs_with_stages rest outer_sources ctx))
			(define generated_sources (nth head 2))
			(define nested_sources (filter generated_sources (lambda (generated)
				(expr_refs_alias? (source_alias src) (source_alias src)
					(source_join_expr generated)))))
			/* Relations introduced while rewriting an ON expression belong to the
			nullable relation of that JOIN. Preserve this logical nesting explicitly:
			a later join reorder may move the complete relation unit, but must perform
			NULL extension at the original LEFT boundary. This is expression provenance,
			not a scalar/EXISTS or physical-operator classification. */
			(define relation_units (if (empty_list? nested_sources)
				(nth tail 3)
				(cons
					(list
						(list (quote parent) (source_alias src))
						(list (quote children) (source_aliases nested_sources)))
					(nth tail 3))))
			(list
				(merge (list generated_sources (list (nth head 0)) (nth tail 0)))
				(merge_unique (list (nth head 1) (nth tail 1)))
				(merge_unique (list generated_sources (nth tail 2)))
				relation_units))
		_ (list '() '() '() '()))))

/* ------------------------------------------------------------------------- */
/* Literal-only UNION-as-FROM-source: compile once, scan a plain list         */

/* A non-empty list/cons is always a compound expression in this AST (a
get_column reference, a function call, an operator, a subquery marker); a
plain literal (number, string, bool, nil) is never represented as one. NULL
literals fold in here too (nil is the empty list), which is correct: a NULL
constant is exactly the value we want baked into the row.

NOTE: (session "vN") bind-placeholders (real prepared-statement parameters,
or PR #883's own constant-projection-row literal parameterizer) are
deliberately NOT accepted here. Tried accepting them: it compiles and quotes
cleanly (see git history for the source_table_expr counterpart), but produces
WRONG results for correlated-subquery shapes, because source_is_base_table?
(= (string? (source_relation src))) gates group-stage/domain scoping
decisions at ~70 call sites across queryplan-logical.scm,
queryplan-optimize.scm and queryplan-physical-plan.scm, and a literal-rows
relation (a list, not a string) fails all of them. Concretely: a correlated
aggregate that depends on drv.bound gets computed as a single ungrouped
constant (k0=1) instead of being scoped inside the per-drv-row loop, once drv
is a literal-rows source instead of being pre-split by the old distribute
mechanism -- silently returning NULL, not erroring. This is NOT a narrow
extension; it needs the same domain-scoping treatment as a real joined table
would get, project-wide. Until that is designed and reviewed, this predicate
stays literal-only, so the optimization only fires for
EXPLAIN/literal-text queries, not real cached/parameterized production
traffic -- known, tracked gap, not an oversight. */
(define plain_literal_expr? (lambda (expr)
	(not (and (list? expr) (not (empty_list? expr))))))

(define literal_only_fields? (lambda (fields)
	(match fields
		(cons _title (cons expr rest)) (and (plain_literal_expr? expr) (literal_only_fields? rest))
		_ true)))

/* No FROM, no filtering/grouping/ordering of its own, every projected value a
plain literal -- this is exactly one "SELECT <lit> AS a, <lit> AS b" branch of
a constant-row UNION, the shape PR #883's lexical parameterizer already
recognizes at the SQL-text level (const_row_ok in lib/sql-parameters.scm).
Checked here at the AST level instead, once per branch. */
(define literal_only_query_block? (lambda (block)
	(and
		(empty_list? (qb_sources block))
		(equal? (coalesceNil (qb_where block) true) true)
		(empty_list? (qb_group block))
		(nil? (qb_having block))
		(empty_list? (qb_order block))
		(nil? (qb_limit block))
		(nil? (qb_offset block))
		(empty_list? (qb_hidden block))
		(literal_only_fields? (qb_fields block)))))

(define literal_only_union_block? (lambda (relation)
	(and (union_block? relation)
		(empty_list? (union_order relation)) (nil? (union_limit relation)) (nil? (union_offset relation))
		(reduce (coalesceNil (union_branches relation) '()) (lambda (all_literal branch)
			(and all_literal (begin
				(define normalized (normalize_query_ast branch))
				(and (query_block? normalized) (literal_only_query_block? normalized)))))
			true))))

(define union_branch_field_names (lambda (fields)
	(match fields
		(cons title (cons _expr rest)) (cons title (union_branch_field_names rest))
		_ '())))

(define union_branch_field_values (lambda (fields)
	(match fields
		(cons _title (cons expr rest)) (cons expr (union_branch_field_values rest))
		_ '())))

/* scan's list branch reads each row through Go's `dataset`, a flat
key/value-interleaved slice (storage/table.go: dataset.GetI walks it two at a
time), not a positional tuple -- so each row must carry its own column names. */
(define literal_rows_assoc_row (lambda (columns values)
	(match columns
		(cons col rest_cols) (match values
			(cons val rest_vals) (cons col (cons val (literal_rows_assoc_row rest_cols rest_vals)))
			_ '())
		_ '())))

/* merge_unique concatenates its argument lists into ONE flat list and dedupes
the flattened ELEMENTS -- it is for merging several independently-produced
lists of items, not for deduping a list of ROWS while keeping each row intact
(that flattens (0 100) and (1 200) into (0 100 1 200), destroying the row
boundaries). A plain recursive contains?-based fold, comparing whole rows,
is what UNION DISTINCT actually needs here. contains? requires its first
argument to be a genuine list value, not nil -- (list) rather than '() as
the base case. */
(define literal_union_dedupe_rows (lambda (rows)
	(match rows
		(cons row rest) (begin
			(define deduped_rest (literal_union_dedupe_rows rest))
			/* Use the same row identity as the general UNION DISTINCT carrier.
			Scheme equality coerces NULL and zero and cannot deduplicate SQL rows. */
			(define key (serialize row))
			(if (reduce deduped_rest (lambda (found candidate)
				(or found (equal? key (serialize candidate)))) false)
				deduped_rest (cons row deduped_rest)))
		_ (list))))

(define literal_union_relation (lambda (relation)
	(begin
		(define branches (union_branches relation))
		(define first_fields (qb_fields (normalize_query_ast (car branches))))
		(define columns (union_branch_field_names first_fields))
		(define value_rows (map branches (lambda (branch)
			(union_branch_field_values (qb_fields (normalize_query_ast branch))))))
		/* All values are already known literals, so UNION (as opposed to UNION
		ALL) can dedupe right here at compile time instead of needing any
		runtime distinct machinery. */
		(define deduped_rows (if (equal? (canonical_union_mode (union_mode relation)) (quote union_distinct))
			(literal_union_dedupe_rows value_rows) value_rows))
		(list (quote literal-rows) columns
			(map deduped_rows (lambda (values) (literal_rows_assoc_row columns values)))))))

/* ------------------------------------------------------------------------- */
/* Top-down untangle                                                          */

(define single_union_source (lambda (block)
	(match (coalesceNil (qb_sources block) '())
		'(src) (begin
			(define relation (normalize_query_ast (source_relation src)))
			/* A literal-only union skips the distribute-and-recompile-per-branch
			rewrite entirely: flatten_source_list below turns it straight into a
			literal-rows relation, compiled once. */
			(if (and (union_block? relation) (not (literal_only_union_block? relation)))
				(if (or (source_outer? src) (not (nil? (source_join_expr src))))
					nil
					src)
				nil))
		_ nil)))

(define first_embedded_union_source (lambda (sources)
	/* Distributing one operand also copies every remaining producer. Retained
	query blocks own their complete input just as UNION operands do; keep these
	independent relation units for the existing streaming/set lowerer. */
	(if (> (count (filter (coalesceNil sources '()) (lambda (source) (begin
		(define relation (normalize_query_ast (source_relation source)))
		(or (query_block? relation) (union_block? relation)))))) 1) nil
		(reduce (coalesceNil sources '()) (lambda (found src)
			(if (not (nil? found))
				found
				(begin
					(define relation (normalize_query_ast (source_relation src)))
					(if (and (union_block? relation) (not (literal_only_union_block? relation))
						(and (not (source_outer? src))
							/* An inner join distributes over UNION ALL with its ON
							predicate intact. DISTINCT needs its own input boundary;
							the nullable side of an outer join cannot distribute. */
							(or (nil? (source_join_expr src)) (equal? (union_mode relation) (quote all)))))
						src
						nil))))
			nil))))

(define expr_has_local_aggregates? (lambda (expr)
	(match expr
		/* Quoted DATA owns no executable aggregate in this expression scope. */
		((symbol quote) _datum) false
		((quote quote) _datum) false
		((symbol inner_select) _subquery) false
		((quote inner_select) _subquery) false
		((symbol inner_select_exists) _subquery) false
		((quote inner_select_exists) _subquery) false
		((symbol inner_select_in) _probe _subquery) false
		((quote inner_select_in) _probe _subquery) false
		((symbol dependent-subquery) _kind _probe _subquery _outer_sources) false
		((quote dependent-subquery) _kind _probe _subquery _outer_sources) false
		((symbol count_distinct) _agg_expr) true
		((quote count_distinct) _agg_expr) true
		((symbol group_concat_distinct) _agg_expr _separator) true
		((quote group_concat_distinct) _agg_expr _separator) true
		((symbol aggregate) _agg_expr _agg_reduce _agg_neutral) true
		((quote aggregate) _agg_expr _agg_reduce _agg_neutral) true
		((symbol aggregate) _agg_expr _agg_reduce _agg_neutral _agg_finalize) true
		((quote aggregate) _agg_expr _agg_reduce _agg_neutral _agg_finalize) true
		(cons _head tail) (reduce tail (lambda (found item)
			(or found (expr_has_local_aggregates? item))) false)
		_ false)))

/* Aggregates owned by scalar subqueries do not aggregate their containing
query block. */
(define query_block_has_local_aggregates? (lambda (block)
	(reduce (coalesceNil (qb_fields block) '()) (lambda (found item)
		(or found (expr_has_local_aggregates? item))) false)))

(define union_input_distribution_allowed? (lambda (block src)
	/* Distribution would copy the entire subquery and its binding domain
	into each arm. Keep a single input for the ordinary decorrelation pass. */
	(and (not (expr_contains_subquery? (qb_where block)))
		/* Only plain query branches can absorb the outer projection.
		A nested set owns its own deduplication and row window. */
		(reduce (union_branches (source_relation src)) (lambda (plain branch)
			(and plain (query_block? (normalize_query_ast branch)))) true))))

(define union_wrapper_rewrite_allowed? (lambda (block src)
	(and (empty_list? (qb_group block))
		(nil? (qb_having block))
		(empty_list? (qb_hidden block))
		(not (query_block_has_local_aggregates? block))
		(not (fields_contains_subquery? (qb_fields block)))
		/* A multi-output scalar reads one complete row per caller.
		Its group producer runs before the caller scan, unlike a direct
		scalar probe. Keep the predicate above UNION so decorrelation
		can bind the caller keys before the row is selected. */
		(not (qassoc_get (qb_facts block) 'scalar_bundle false))
		(union_input_distribution_allowed? block src))))

(define union_count_projection_title (lambda (fields)
	(match (coalesceNil fields '())
		'(title expr) (match expr
			'(fn seed reduce init) (if (and (equal? fn (quote aggregate))
				(and (equal? seed 1)
					(and (equal? reduce (quote +)) (equal? init 0))))
				title
				nil)
			_ nil)
		_ nil)))

/* Group the complete UNION ALL bag, rather than independently grouping its
branches. The existing union-input group-stage reducer merges branch-local
states; no rows are materialized by the frontend. DISTINCT and bounded UNION
inputs retain their explicit unsupported-shape error until their input boundary
can be represented by the same reducer. */
(define rewrite_query_block_union_group (lambda (block src ctx)
	(begin
		(define relation (normalize_query_ast (source_relation src)))
		/* Only this SELECT's aggregates own its group boundary. Nested scalar
		queries keep their own groups and are decorrelated by the ordinary walk. */
		(if (and (or (not (empty_list? (qb_group block)))
			(or (not (nil? (qb_having block))) (query_block_has_local_aggregates? block)))
			/* A standalone grouped UNION has no caller binding yet. Leave
			free coordinates for ordinary correlation analysis before grouping. */
			(union_input_distribution_allowed? block src)
			(empty_list? (logical_relation_free_column_refs block))
			(and (equal? (union_mode relation) (quote all))
				(and (empty_list? (union_order relation))
					(and (nil? (union_limit relation)) (nil? (union_offset relation))))))
			(begin
				(define alias (source_alias src))
				(define canonical_fields (union_canonical_fields relation))
				(define input_fields (map_assoc canonical_fields (lambda (title _expr)
					(list (quote get_column) alias false title false))))
				(define input_wrapper (make_query_block (qb_schema block) (list src)
					input_fields (qb_where block) '() nil '() nil nil '() '() '()))
				(define input (untangle_union_block (make_union_block (quote all)
					(map (union_branches relation) (lambda (branch)
						(wrap_embedded_union_branch_query input_wrapper src branch canonical_fields)))
					'() nil nil (qassoc_set (union_facts relation) (quote alias) alias)) ctx))
				/* This rewrite projects group outputs before the ordinary IR type
				pass. Compile the bound keys and consumers together so a declared
				value reader has the same formula on both sides of the lookup. */
				(define typed (sql_type_query_block block '()))
				(define template (make_group_stage_for_query_block typed '()))
				(define stage (make_group_stage (gs_id template) input
					(gs_domain template) (gs_keys template) (gs_aggregates template)
					(gs_having template) (gs_output template) (gs_order template)
					(gs_limit template) (gs_offset template) (gs_facts template)))
				(define output_alias (concat "__union_group:" (gs_id stage)))
				(define replace_expr (lambda (expr)
					(replace_group_expr input alias output_alias
						(gs_keys stage) (group_key_cols (gs_keys stage)) stage expr)))
				(make_query_block (qb_schema typed)
					(list (list output_alias (qb_schema typed) (make_stage_output_relation (gs_id stage)) false nil nil))
					(map_assoc (qb_fields typed) (lambda (_title expr) (replace_expr expr)))
					(replace_expr (coalesceNil (qb_having typed) true))
					'() nil
					(map (coalesceNil (qb_order typed) '()) (lambda (item)
						(match item '(expr direction) (list (replace_expr expr) direction) _ item)))
					(qb_limit typed) (qb_offset typed)
					(map_assoc (qb_hidden typed) (lambda (_name expr) (replace_expr expr)))
					(cons stage (qb_stages typed)) (qb_facts typed)))
			nil))))

/* A direct UNION ALL count consumes each complete simple branch through the
existing generic scan/source owner. Native ordered-index admission is a
separate capability and must not exclude virtual metadata cardinality. */
(define union_count_branch_supported? (lambda (branch)
	(and (query_block? branch)
		(single_source? (qb_sources branch))
		(string? (source_relation (car (qb_sources branch))))
		(not (source_outer? (car (qb_sources branch))))
		(empty_list? (qb_stages branch))
		(empty_list? (qb_group branch))
		(nil? (qb_having branch))
		(not (query_block_has_local_aggregates? branch))
		(empty_list? (qb_order branch))
		(nil? (qb_limit branch))
		(nil? (qb_offset branch)))))

(define rewrite_query_block_union_count (lambda (block src ctx)
	(begin
		(define title (union_count_projection_title (qb_fields block)))
		(if (or (nil? title)
			(not (equal? (canonical_union_mode (union_mode (source_relation src))) 'all))
			(or (not (equal? (coalesceNil (qb_where block) true) true))
				(or (not (empty_list? (qb_order block)))
					(or (not (nil? (qb_limit block)))
						(or (not (nil? (qb_offset block)))
							(not (empty_list? (qb_hidden block))))))))
			nil
			(begin
				(define input (untangle_union_block (normalize_query_ast (source_relation src)) ctx))
				/* This direct count expression describes independent base scans.
				Joined/grouped/windowed branches keep their existing group-stage
				boundary, where the complete UNION bag is already supported. */
				(define direct (and (empty_list? (qb_group block)) (nil? (qb_having block))
					(empty_list? (union_order input)) (nil? (union_limit input)) (nil? (union_offset input))
					(reduce (union_branches input) (lambda (valid branch)
						(and valid (union_count_branch_supported? branch))) true)))
				(if direct (make_query_block (qb_schema block) '()
					(list title (list 'union_count input)) true '() nil '() nil nil '() '() '()) nil))))))

(define logical_union_projection_with_titles (lambda (canonical_fields branch_fields)
	(match (coalesceNil canonical_fields '())
		(cons title (cons _canonical_expr canonical_rest))
		(match (coalesceNil branch_fields '())
			(cons _branch_title (cons branch_expr branch_rest))
			(cons title (cons branch_expr
				(logical_union_projection_with_titles canonical_rest branch_rest)))
			_ (neumann_fail "untangle_query" "UNION branch column count mismatch"))
		_ (if (empty_list? (coalesceNil branch_fields '()))
			'()
			(neumann_fail "untangle_query" "UNION branch column count mismatch")))))

/* SQL derives the output column names of a UNION from its first branch. Apply
that schema before a derived UNION is distributed; later branches commonly use
unnamed literals, but outer references must still bind to the first branch's
names in projections, predicates, and correlated subqueries. */
(define logical_union_align_branch (lambda (branch canonical_fields)
	(begin
		(define inner (normalize_query_ast branch))
		(if (not (query_block? inner))
			(neumann_fail "untangle_query" "FROM UNION wrapper expects query-block branches")
			true)
		(make_query_block
			(qb_schema inner)
			(qb_sources inner)
			(logical_union_projection_with_titles canonical_fields (logical_relation_fields inner '()))
			(qb_where inner)
			(qb_group inner)
			(qb_having inner)
			(qb_order inner)
			(qb_limit inner)
			(qb_offset inner)
			(qb_hidden inner)
			(qb_stages inner)
			(qb_facts inner)))))

(define union_canonical_fields (lambda (relation)
	(match (coalesceNil (union_branches relation) '())
		(cons first_branch _rest) (begin
			(define normalized (normalize_query_ast first_branch))
			(if (or (query_block? normalized) (union_block? normalized))
				(logical_relation_fields normalized '())
				(neumann_fail "untangle_query" "FROM UNION wrapper expects canonical relation branches")))
		_ '())))

(define wrap_union_branch_query (lambda (outer source branch canonical_fields)
	(begin
		(define inner (logical_union_align_branch branch canonical_fields))
		/* Aggregate/group/HAVING and the branch's row window precede the
		enclosing projection/filter. In particular FALSE input to a scalar
		aggregate still produces its neutral row; an outer filter applies to
		that completed row. Keep the existing derived-relation boundary. */
		(if (or (not (nil? (qb_limit inner))) (not (nil? (qb_offset inner)))
			(not (empty_list? (qb_group inner))) (not (nil? (qb_having inner)))
			(query_block_has_local_aggregates? inner))
			(make_query_block (qb_schema outer) (list (source_with_relation source inner))
				(qb_fields outer) (qb_where outer) (qb_group outer) (qb_having outer)
				'() nil nil (qb_hidden outer) (qb_stages outer) (qb_facts outer))
			(begin
				(define alias (source_alias source))
				/* Only the projection and predicate move into this branch.
				Protect their free references without walking the UNION source
				and all its siblings again for each branch. */
				(define inner (avoid_derived_projection_capture alias
					(list (qb_fields outer) (qb_where outer)) inner))
				(define projection (qb_fields inner))
				(make_query_block (qb_schema inner) (qb_sources inner)
					(rewrite_derived_fields alias projection (qb_fields outer))
					(combine_where (qb_where inner) (rewrite_derived_ref alias projection (qb_where outer)))
					(qb_group inner) (qb_having inner) '() nil nil
					(qb_hidden inner) (qb_stages inner) (qb_facts inner)))))))

/* Name binding has expanded output aliases to expressions. Retain actual
sort inputs as hidden branch exports when the projection does not expose them.
The root UNION owns the complete bag's ORDER/window; only its final sink drops
these syntax-sized extra fields. Compare original syntax before lowering type
contracts, whose frontend compilers may create fresh equivalent procedures. */
(define union_wrapper_order_title (lambda (fields expression)
	(find (extract_assoc fields (lambda (title projected)
		(if (or (expression_equal? expression projected)
			(expression_equal? (sql_type_lower_annotations '() expression)
				(sql_type_lower_annotations '() projected))) title nil)))
		(lambda (title) (not (nil? title))) nil)))
(define union_wrapper_hidden_title (lambda (fields index) (begin
	(define title (concat "__union_order:" index))
	(if (find (extract_assoc fields (lambda (name _expression) name))
		(lambda (name) (equal?? name title)) nil)
		(union_wrapper_hidden_title fields (+ index 1)) title))))
/* Resolve aliases/positions against SQL values, not presentation formatters.
UNION owns a shared merge relation, so its type compiler selects a comparator
from the declared contract even for a direct input column. */
(define union_wrapper_projection (lambda (block) (begin
	(define fields (expand_query_block_fields (qb_sources block) (qb_fields block) '()))
	(define values (order_value_fields fields))
	(reduce (coalesceNil (qb_order block) '()) (lambda (state item) (match item
		'(original direction) (begin
			(if (and (number? original) (not (and (> original 0)
				(<= original (intdiv (count fields) 2)) (equal? original (floor original)))))
				(neumann_fail "untangle_query" "ORDER BY position is outside the UNION output") true)
			(define expression (if (number? original) (nth values (- (* original 2) 1)) original))
			(define ordering (sql_type_order_item (qb_sources block) (list expression direction) false))
			(define title (union_wrapper_order_title (car state) expression))
			(define hidden (nil? title))
			(define title (if hidden (union_wrapper_hidden_title (car state)
				(intdiv (count (car state)) 2)) title))
			(list (if hidden (merge (list (car state) (list title expression))) (car state))
				(append (cadr state) (list (list (quote get_column) nil false title false) (cadr ordering)))
				(if hidden (append (nth state 2) title) (nth state 2))))
		_ (list (car state) (append (cadr state) item) (nth state 2))))
		(list fields '() '())))))

(define union_wrapper_with_fields (lambda (block fields)
	(make_query_block (qb_schema block) (qb_sources block) fields
		(qb_where block) (qb_group block) (qb_having block) (qb_order block)
		(qb_limit block) (qb_offset block) (qb_hidden block) (qb_stages block) (qb_facts block))))
(define union_wrapper_order_facts (lambda (relation projection) (begin
	(if (empty_list? (union_hidden_output relation)) true
		(neumann_fail "untangle_query" "nested hidden UNION ordering requires its own input boundary"))
	(define hidden (nth projection 2))
	/* Each branch completes its own window before the wrapper projects
	hidden sort inputs. A window on the set itself still needs a distinct
	boundary before the enclosing ORDER BY can consume those inputs. */
	(if (and (not (empty_list? hidden))
		(or (not (empty_list? (union_order relation))) (not (nil? (union_limit relation)))
			(not (nil? (union_offset relation)))))
		(neumann_fail "untangle_query" "hidden UNION ordering over a bounded input is not supported") true)
	(if (empty_list? hidden) (union_facts relation)
		(qassoc_set (union_facts relation) (quote hidden-output) hidden)))))



(define rewrite_query_block_over_union_source (lambda (block src)
	(begin
		(if (or (not (union_wrapper_rewrite_allowed? block src))
			(not (equal? (canonical_union_mode (union_mode (source_relation src))) 'all))
			(not (empty_list? (union_order (source_relation src))))
			(not (nil? (union_limit (source_relation src))))
			(not (nil? (union_offset (source_relation src)))))
			nil
			(begin
				(define relation (normalize_query_ast (source_relation src)))
				(define canonical_fields (union_canonical_fields relation))
				(define all (equal? (union_mode relation) (quote all)))
				(define projection (if all (union_wrapper_projection block) nil))
				(define wrapper (if all (union_wrapper_with_fields block (car projection)) block))
				(make_union_block
					(union_mode relation)
					(map (union_branches relation) (lambda (branch)
						(wrap_union_branch_query wrapper src branch canonical_fields)))
					(if (empty_list? (qb_order block)) (union_order relation)
						all (cadr projection)
						/* DISTINCT lowering does not yet preserve these computed output
						order slots. Retain its explicit unsupported-shape rejection. */
						(qb_order block))
					(coalesceNil (qb_limit block) (union_limit relation))
					(coalesceNil (qb_offset block) (union_offset relation))
					(if all (union_wrapper_order_facts relation projection) (union_facts relation))))))))

(define replace_union_source_branch (lambda (sources union_src branch)
	(map (coalesceNil sources '()) (lambda (src)
		(if (equal?? (source_alias src) (source_alias union_src))
			(source_with_relation src branch)
			src)))))

(define wrap_embedded_union_branch_query (lambda (outer union_src branch canonical_fields)
	(begin
		(define all (equal? (union_mode (source_relation union_src)) (quote all)))
		(make_query_block
			(qb_schema outer)
			(replace_union_source_branch (qb_sources outer) union_src
				(logical_union_align_branch branch canonical_fields))
			(qb_fields outer)
			(qb_where outer)
			(qb_group outer)
			(qb_having outer)
			(if all '() (qb_order outer))
			(if all nil (qb_limit outer))
			(if all nil (qb_offset outer))
			(qb_hidden outer)
			(qb_stages outer)
			(qb_facts outer)))))

(define mutation_integral_type? (lambda (type)
	(contains? '("INT" "INTEGER" "BIGINT" "SMALLINT" "TINYINT" "MEDIUMINT") type)))
/* Distributing a mutation would run its writer once per UNION arm.
For an unwindowed inner input of exact integers, equal complete tuples
supply identical values. Collapse those copies at the input boundary.
The joined mutation must still prove that every key slot is bound. */
(define mutation_union_input (lambda (src relation)
	(if (and (union_block? relation) (equal? (canonical_union_mode (union_mode relation)) 'all)
		(not (source_outer? src)) (not (source_lateral? src))
		(empty_list? (union_order relation)) (nil? (union_limit relation)) (nil? (union_offset relation))
		(not (literal_only_union_block? relation))
		(reduce (mapIndex (queryplan_result_titles relation) (lambda (index _name)
			(mutation_integral_type? (sql_info_type (sql_projection_info_at relation index '())))))
			(lambda (exact slot) (and exact slot)) true))
		(make_union_block 'union_distinct (union_branches relation) '() nil nil (union_facts relation))
		relation)))

(define rewrite_query_block_over_embedded_union_source (lambda (block src)
	(begin
		(if (or (not (union_wrapper_rewrite_allowed? block src))
			(not (equal? (canonical_union_mode (union_mode (source_relation src))) 'all)))
			nil
			(begin
				(define relation (normalize_query_ast (source_relation src)))
				(define canonical_fields (union_canonical_fields relation))
				(define all (equal? (union_mode relation) (quote all)))
				(define projection (if all (union_wrapper_projection block) nil))
				(define wrapper (if all (union_wrapper_with_fields block (car projection)) block))
				/* The inner input window precedes the join and requires a
				relation-unit operator. The enclosing window belongs once to the
				complete joined bag, never to its distributed branches. */
				(if (and all (or (not (empty_list? (union_order relation)))
					(not (nil? (union_limit relation))) (not (nil? (union_offset relation))))) nil
					(make_union_block
						(union_mode relation)
						(map (union_branches relation) (lambda (branch)
							(wrap_embedded_union_branch_query wrapper src branch canonical_fields)))
						(if all (cadr projection) (union_order relation))
						(if all (qb_limit block) (union_limit relation))
						(if all (qb_offset block) (union_offset relation))
						(if all (union_wrapper_order_facts relation projection) (union_facts relation)))))))))

/* Projection/filter wrappers over a derived UNION are the same relational
rewrite at every nesting depth. Lift those wrappers before the source flattener
expects ordinary query blocks; aggregation keeps its existing whole-bag owner. */
(define normalize_derived_union_projections (lambda (node)
	(if (union_block? node)
		(begin
			(define mode (canonical_union_mode (union_mode node)))
			(define normalized (make_union_block mode
				(flatten_untangled_union_branches mode
					(map (union_branches node) normalize_derived_union_projections))
				(union_order node) (union_limit node) (union_offset node) (union_facts node)))
			/* Set mode and its complete visible tuple remain a logical UNION
			boundary. Native duplicate elimination belongs to physical lowering;
			membership and later rewrites must still see these branch producers. */
			normalized)
		(if (not (query_block? node)) node (begin
			(define block (make_query_block (qb_schema node)
				(map (qb_sources node) (lambda (source)
					(source_with_relation source (normalize_derived_union_projections (source_relation source)))))
				(qb_fields node) (qb_where node) (qb_group node) (qb_having node) (qb_order node)
				(qb_limit node) (qb_offset node) (qb_hidden node) (qb_stages node) (qb_facts node)))
			(define union_source (single_union_source block))
			(if union_source (begin
				(define relation (source_relation union_source))
				/* A window belongs to its input bag. It cannot move through a
				parent filter/projection without a separate relation-unit operator. */
				(if (and (empty_list? (qb_order block)) (nil? (qb_limit block)) (nil? (qb_offset block))
					(empty_list? (union_order relation)) (nil? (union_limit relation)) (nil? (union_offset relation)))
					(coalesceNil (rewrite_query_block_over_union_source block union_source) block) block)) block))))))

/* Window evaluation consumes completed groups, including HAVING. Keep that
SQL phase as an ordinary logical relation: window-free grouped expressions
become its declared exports; projection, windows and row selection consume
those exports. Quoted data and nested query scopes own their own windows. */
(define query_expr_has_local_window? (lambda (expr)
	(match expr
		((symbol quote) _datum) false
		((quote quote) _datum) false
		(cons head tail) (if (subquery_head? head) false
			(or (equal? head 'window_func)
				(reduce tail (lambda (found item) (or found (query_expr_has_local_window? item))) false)))
		_ false)))

/* Visit executable operands only. Window argument/partition/order lists are
records, not function applications; SQL type and collation records stay data. */
(define map_group_window_operands (lambda (expr rewrite)
	(match expr
		((symbol window_func) fn args over)
		(list 'window_func fn (map args rewrite)
			(list (map (car over) rewrite)
				(map (cadr over) (lambda (item) (list (rewrite (car item)) (cadr item))))))
		((symbol sql_type_expr) value datatype collation)
		(list 'sql_type_expr (rewrite value) datatype collation)
		(cons head tail) (cons head (map tail rewrite))
		_ expr)))

(define grouped_window_projection_roots (lambda (expr)
	(if (not (query_expr_has_local_window? expr)) (list expr)
		(match expr
			((symbol window_func) _fn args over)
			(merge (map (merge (list args (car over) (map (cadr over) car))) grouped_window_projection_roots))
			((symbol sql_type_expr) value _datatype _collation)
			(grouped_window_projection_roots value)
			(cons _head tail) (merge (map tail grouped_window_projection_roots))
			_ '()))))

(define normalize_grouped_window_block (lambda (block outer_sources)
	(if (and (grouped_derived_relation? block)
		(reduce (merge (list (projection_exprs (qb_fields block))
			(projection_exprs (qb_hidden block)) (order_item_exprs (qb_order block))))
			(lambda (found expr) (or found (query_expr_has_local_window? expr))) false))
		(begin
			(define expressions (merge (list (projection_exprs (qb_fields block))
				(projection_exprs (qb_hidden block)) (order_item_exprs (qb_order block)))))
			(define roots (merge (map expressions grouped_window_projection_roots)))
			(define seen (make_structural_catalog 'ast))
			(define inputs (filter roots (lambda (expr)
				(if (seen expr) false (begin (seen expr true) true)))))
			(define input_names (mapIndex inputs (lambda (index _expr) (concat "__grouped_window_value_" index))))
			(define input_fields (merge (mapIndex inputs (lambda (index expr) (list (nth input_names index) expr)))))
			(define facts (filter (qb_facts block) (lambda (entry)
				(not (has? (list 'select_distinct 'sql_calc_found_rows 'tsql_select_assignments 'tsql_parser_top_all) (car entry))))))
			(define producer (make_query_block (qb_schema block) (qb_sources block) input_fields
				(qb_where block) (qb_group block) (qb_having block) '() nil nil '() (qb_stages block) facts))
			(define projection (logical_relation_projection_query producer outer_sources))
			(define alias (source_alias (car (qb_sources projection))))
			(define index (make_structural_index inputs expressions))
			(define rewrite (lambda (expr)
				(if (query_expr_has_local_window? expr)
					(map_group_window_operands expr rewrite)
					(list 'get_column alias false (nth input_names (index expr)) false))))
			(make_query_block (qb_schema block) (qb_sources projection)
				(map_assoc (qb_fields block) (lambda (_title expr) (rewrite expr))) true '() nil
				(map (coalesceNil (qb_order block) '()) (lambda (item) (list (rewrite (car item)) (cadr item))))
				(qb_limit block) (qb_offset block)
				(map_assoc (qb_hidden block) (lambda (_title expr) (rewrite expr))) '()
				(qassoc_set (qb_facts block) 'default_alias alias)))
		block)))

(define untangle_query_block (lambda (raw_block ctx)
	(begin
		(if (reduce (merge (list (list (qb_where raw_block) (qb_having raw_block))
			(coalesceNil (qb_group raw_block) '()) (map (qb_sources raw_block) source_join_expr)))
			(lambda (found expr) (or found (query_expr_has_local_window? expr))) false)
			(neumann_fail "untangle_query" "window function is not allowed in WHERE, JOIN, GROUP BY or HAVING") true)
		(define raw_block (normalize_grouped_window_block raw_block
			(uctx_get ctx (quote outer-sources) '())))
		(define mutation (qassoc_get (qb_facts raw_block) 'dml false))
		(define block (normalize_group_representatives
			(make_query_block (qb_schema raw_block)
				(map (qb_sources raw_block) (lambda (source)
					(begin
						(define relation (normalize_derived_union_projections (source_relation source)))
						(source_with_relation source (if mutation
							(mutation_union_input source relation) relation)))))
				(qb_fields raw_block) (qb_where raw_block) (qb_group raw_block) (qb_having raw_block) (qb_order raw_block)
				(qb_limit raw_block) (qb_offset raw_block) (qb_hidden raw_block) (qb_stages raw_block) (qb_facts raw_block))))
		(define child_ctx (make_uctx ctx
			(list
				(list (quote compile-budget-ms) 1000)
				(list (quote operator-model) (quote combined))
				(list (quote defer-subquery-rewrites) true))))
		(define union_src (single_union_source block))
		(define union_rewrite (if (nil? union_src) nil (rewrite_query_block_over_union_source block union_src)))
		(define union_count_rewrite (if (nil? union_src) nil (rewrite_query_block_union_count block union_src child_ctx)))
		(define union_group (if (or (nil? union_src) (not (nil? union_count_rewrite))) nil
			(rewrite_query_block_union_group block union_src child_ctx)))
		(if (not (nil? union_group))
			(untangle_query_block union_group child_ctx)
			(not (nil? union_rewrite))
			(untangle_union_block union_rewrite child_ctx)
			(begin
				(if (not (nil? union_count_rewrite))
					union_count_rewrite
					(begin
						(define embedded_union_src (if mutation nil
							(first_embedded_union_source (qb_sources block))))
						(define embedded_union_rewrite (if (nil? embedded_union_src) nil (rewrite_query_block_over_embedded_union_source block embedded_union_src)))
						(if (not (nil? embedded_union_rewrite))
							(untangle_union_block embedded_union_rewrite child_ctx)
							(begin
								/* Drop projected columns from derived tables that are not
								referenced by this block's own fields/where/group/having/order
								or by any outer source ON condition. The outer ON conditions
								must be included so that join-key columns of non-pruneable
								sources are never dropped. prune_unused_left_joins
								handles removing sorter-style joins whose output is unused. */
								(define outer_direct_consumers (reduce
									(coalesceNil (qb_sources block) '())
									(lambda (acc src) (begin
										(define with_join (if (nil? (source_join_expr src)) acc
											(cons (source_join_expr src) acc)))
										/* A lateral relation reads its prefix even without ON.
										Keep those exports until their dependency is eliminated. */
										(if (source_lateral? src) (cons (source_relation src) with_join) with_join)))
									(filter
										(list (qb_fields block) (qb_where block) (qb_group block)
											(qb_having block) (qb_order block) (qb_hidden block))
										(lambda (x) (not (nil? x))))))
								(define prepruned_sources (prune_unreferenced_derived_fields
									(qb_sources block) outer_direct_consumers))
								(define flatten_ctx (if mutation (begin
									(define target_alias (qassoc_get (qb_facts block) 'dml_target_alias nil))
									(define target (find prepruned_sources (lambda (src)
										(and (equal? (source_alias src) target_alias)
											(source_is_native_table? src) (source_invocation_lifetime? src))) nil))
									(if target (make_uctx child_ctx (list (list 'mutation_input target))) child_ctx))
									child_ctx))
								(define flattened_sources (flatten_source_list prepruned_sources flatten_ctx
									(if (reduce prepruned_sources (lambda (found src)
										(or found (source_lateral? src))) false) '() nil)
									/* Only a projection can share the input rank directly.
									Independent consumer windows must retain their own bounds. */
									(and (single_source? prepruned_sources)
										(empty_list? (qb_order block)) (nil? (qb_limit block)) (nil? (qb_offset block))
										(empty_list? (qb_group block)) (nil? (qb_having block))
										(literal_true? (coalesceNil (qb_where block) true))
										(empty_list? (qb_stages block)) (not (query_block_has_aggregates? block)))
									(qassoc_get (qb_facts block) 'dml_projection_target false)))
								(define raw_flattened_source_list (nth flattened_sources 0))
								/* Existing logical stages may already retain the source as a
								correlation domain. Only eliminate bindings before any stages
								have been introduced. */
								(define literal_sources (if (empty_list? (qb_stages block))
									(filter raw_flattened_source_list single_literal_cross_source?)
									'()))
								(define literal_bindings (map literal_sources single_literal_source_binding))
								(define flattened_source_list (map
									(group_input_unit_sources block
										(if (empty_list? (qb_stages block))
											(filter raw_flattened_source_list (lambda (src)
												(not (single_literal_cross_source? src))))
											raw_flattened_source_list)
										raw_flattened_source_list child_ctx)
									(lambda (src) (apply_single_literal_source_join literal_bindings src))))
								(define rewrites (nth flattened_sources 1))
								(define inherited_literal_rewrites (filter
									(uctx_get child_ctx (quote derived-rewrites) '())
									literal_derived_rewrite?))
								(define carried_literal_rewrites (merge (list
									(filter rewrites literal_derived_rewrite?) inherited_literal_rewrites)))
								(define fold_literal_rewrites (not (empty_list? carried_literal_rewrites)))
								(define active_rewrites (merge (list rewrites inherited_literal_rewrites)))
								/* Flattening already closes local source predicates. Their native
								namespace can share the eliminated SQL alias; replaying its export
								projection here would replace input columns with output values. */
								(define source_where_terms (rewrite_derived_ref_chain inherited_literal_rewrites (nth flattened_sources 2)))
								/* Flattening closes each eliminated projection over later
								stage operands once, at its binding owner. Replaying those local
								exports here could substitute a same-spelled native input again.
								Only inherited literal coordinates remain external to that pass. */
								(define source_stages (rewrite_derived_ref_chain inherited_literal_rewrites (nth flattened_sources 3)))
								/* Derived references are already bound. Rewrite them once, then
								prune unused row-preserving lookups before their join expressions
								can create decorrelation stages. */
								(define rewritten_where (apply_single_literal_expr literal_bindings fold_literal_rewrites
									(combine_where_terms source_where_terms
										(rewrite_derived_ref_chain active_rewrites (qb_where block)))))
								(define rewritten_fields (apply_single_literal_fields literal_bindings fold_literal_rewrites
									(rewrite_derived_fields_chain active_rewrites (qb_fields block))))
								/* Group keys and DISTINCT operands carry their comparison
								contract across exactly the same eliminated source projections. */
								(define rewrite_operand (lambda (item)
									(apply_single_literal_expr literal_bindings fold_literal_rewrites
										(rewrite_derived_ref_chain active_rewrites item))))
								(define rewritten_group (map (coalesceNil (qb_group block) '()) rewrite_operand))
								(define comparisons (qassoc_get (qb_facts block) 'group-value-collations '()))
								(define mapped_facts (if (empty_list? comparisons) (qb_facts block)
									(qassoc_set (qb_facts block) 'group-value-collations
										(map comparisons (lambda (entry) (cons (rewrite_operand (car entry)) (cdr entry)))))))
								(define rewritten_having (apply_single_literal_expr literal_bindings fold_literal_rewrites
									(rewrite_derived_ref_chain active_rewrites (qb_having block))))
								(define rewritten_order (apply_single_literal_order literal_bindings fold_literal_rewrites
									(rewrite_derived_order_chain active_rewrites (qb_order block))))
								(define rewritten_hidden (apply_single_literal_fields literal_bindings fold_literal_rewrites
									(rewrite_derived_fields_chain active_rewrites (qb_hidden block))))
								(define default_alias (qassoc_get (qb_facts block) (quote default_alias)
									(if (empty_list? flattened_source_list) nil (source_alias (car flattened_source_list)))))
								(define sources (prune_unused_left_joins flattened_source_list default_alias
									(list rewritten_fields rewritten_where rewritten_group rewritten_having rewritten_order rewritten_hidden) false))
								(define inherited_outer_sources (uctx_get child_ctx (quote outer-sources) '()))
								(define inherited_outer_resolution_sources (uctx_get child_ctx (quote outer-resolution-sources) '()))
								(define nested_outer_resolution_sources (merge (list inherited_outer_resolution_sources (qb_sources block))))
								(define expr_outer_sources (merge (list inherited_outer_sources sources)))
								(define expr_ctx (make_uctx child_ctx (list
									(list (quote outer-sources) expr_outer_sources)
									(list (quote outer-resolution-sources) nested_outer_resolution_sources)
									(list (quote local-sources) sources)
									(list (quote derived-rewrites) active_rewrites))))
								(define source_join_result (untangle_source_join_exprs_with_stages sources expr_outer_sources expr_ctx))
								(define untangled_sources (nth source_join_result 0))
								(define source_join_stage_sources (nth source_join_result 2))
								(define joined_expr_outer_sources (merge (list inherited_outer_sources untangled_sources source_join_stage_sources)))
								(define joined_expr_ctx (make_uctx child_ctx (list
									(list (quote outer-sources) joined_expr_outer_sources)
									(list (quote outer-resolution-sources) nested_outer_resolution_sources)
									(list (quote local-sources) (merge_unique (list untangled_sources source_join_stage_sources)))
									(list (quote derived-rewrites) active_rewrites))))
								/* SQL name ownership ends in bind_query_names. Derived flattening
								only rewrites references carrying an explicit bound alias. */
								(define where_result (untangle_where_with_stages rewritten_where joined_expr_outer_sources joined_expr_ctx))
								/* Queries without window expressions do not need the additional
								row-domain context or its stage/source unions. */
								(define has_window_expr (or
									(expr_contains_window? rewritten_fields)
									(reduce rewritten_order (lambda (found item)
										(or found (expr_contains_window? (car item)))) false)
									(expr_contains_window? rewritten_hidden)))
								(define window_expr_ctx (if has_window_expr (make_uctx joined_expr_ctx (list
									(list 'window-row-input (make_query_block (qb_schema block)
										(merge_unique (list untangled_sources source_join_stage_sources (nth where_result 2)))
										'() (nth where_result 0) '() nil '() nil nil '()
										(merge_unique (list source_stages (qb_stages block) (nth source_join_result 1) (nth where_result 1)))
										(qassoc_set (qb_facts block) 'join_relation_units (nth source_join_result 3))))
									(list (quote window-row-condition) (nth where_result 0))
									(list (quote window-row-stages) (merge_unique (list
										source_stages (qb_stages block) (nth source_join_result 1) (nth where_result 1))))
									(list (quote local-sources) (merge_unique (list
										untangled_sources source_join_stage_sources (nth where_result 2))))))
									joined_expr_ctx))
								(define field_result (untangle_fields_with_stages
									rewritten_fields
									joined_expr_outer_sources window_expr_ctx))
								(define having_result (untangle_expr_with_stages
									rewritten_having
									joined_expr_outer_sources joined_expr_ctx))
								(define stage_sources (merge_unique (list (nth where_result 2) (nth field_result 2) (nth having_result 2))))
								(define group_result (untangle_expr_list_with_stages
									rewritten_group
									joined_expr_outer_sources
									joined_expr_ctx))
								(define order_result (untangle_order_with_stages
									rewritten_order
									joined_expr_outer_sources
									window_expr_ctx))
								(define hidden_result (untangle_fields_with_stages
									rewritten_hidden
									joined_expr_outer_sources window_expr_ctx))
								(define delayed_block (make_query_block
									(qb_schema block)
									(merge_unique (list untangled_sources source_join_stage_sources stage_sources (nth group_result 2) (nth order_result 2) (nth hidden_result 2)))
									(nth field_result 0)
									(nth where_result 0)
									(nth group_result 0)
									(nth having_result 0)
									(nth order_result 0)
									(qb_limit block)
									(qb_offset block)
									(nth hidden_result 0)
									(merge_unique (list source_stages (qb_stages block) (nth source_join_result 1) (nth where_result 1) (nth field_result 1) (nth group_result 1) (nth having_result 1) (nth order_result 1) (nth hidden_result 1)))
									(qassoc_set mapped_facts
										(quote join_relation_units) (nth source_join_result 3))))
								(btw2025_decorrelate_query_block delayed_block
									(make_uctx child_ctx (list
										(list (quote outer-resolution-sources) nested_outer_resolution_sources)
										(list (quote derived-rewrites) active_rewrites)))))))))))))

(define canonical_union_mode (lambda (mode)
	(if (equal? mode (quote distinct)) (quote union_distinct) mode)))

(define flattenable_nested_union? (lambda (outer_mode branch)
	(and (union_block? branch)
		/* A branch-local invocation declaration survives with that relation. */
		(not (qassoc_get (union_facts branch) 'fresh_invocation false))
		(and (empty_list? (union_hidden_output branch))
			(and (empty_list? (union_order branch))
				(and (nil? (union_limit branch))
					(and (nil? (union_offset branch))
						(or (equal? outer_mode (quote union_distinct))
							(equal? (canonical_union_mode (union_mode branch)) (quote all))))))))))

(define flatten_untangled_union_branches (lambda (outer_mode branches)
	(merge (map branches (lambda (branch)
		(if (flattenable_nested_union? outer_mode branch)
			(union_branches branch)
			(list branch)))))))

/* A bound UNION ORDER references its output namespace. Rebind that logical
namespace to the ordinary grouping input, never to a branch's input aliases. */
(define union_group_output_expr (lambda (fields expr)
	(match expr
		((symbol quote) _datum) expr
		((symbol get_column) _alias _alias_ic column column_ic)
		(coalesceNil (field_expr_by_title fields column column_ic)
			(neumann_fail "untangle_query" "UNION ORDER BY requires an output column"))
		(cons head tail) (cons head (map tail (lambda (item) (union_group_output_expr fields item))))
		_ expr)))

/* A consumer of completed result rows keeps the original relational producer
as one logical source. Its GROUP/HAVING/ORDER/LIMIT remain inside that source;
this identity QB adds neither materialization nor a second row-window owner.
Column declarations are compile-time SQL facts, never sampled row values. */
(define logical_relation_projection_query (lambda (relation outer_sources)
	(begin
		(define alias (binding_fresh_alias (binding_collect_string_catalog (list relation (map outer_sources source_alias)) '())
			(concat (if (union_block? relation) "__union_relation:" "__result_relation:")
				(stable_structural_hash (logical_relation_identity_recipe relation) true))))
		(define database (logical_relation_schema relation))
		(define declarations (logical_relation_declarations relation outer_sources))
		(define source (list alias database relation false nil declarations))
		(define fields (merge (map (queryplan_result_titles relation) (lambda (title)
			(list title (list (quote get_column) alias false title false))))))
		(make_query_block database (list source) fields true '() nil '() nil nil '() '()
			(list (list (quote default_alias) alias))))))

(define logical_relation_declarations (lambda (relation outer_sources)
	(begin
		(define names (queryplan_result_titles relation))
		(define columns (mapIndex names (lambda (index name)
			(begin
				(define info (sql_projection_info_at relation index outer_sources))
				(list "Field" name "RawType" (sql_info_type info) "Type" (sql_info_type info)
					"Dimensions" (sql_info_dimensions info) "Null" true "Key" ""
					"Collation" (sql_collation_name info))))))
		(list "columns" columns "constraints" (list "Unique"
			(if (union_block? relation)
				(if (equal? (canonical_union_mode (union_mode relation)) (quote union_distinct))
					(list (list "Name" "union_tuple" "Cols" names "NullsNotDistinct" true)) '()) '())
			"ForeignKeys" '()) "references" '()))))

/* A global aggregate already returns at most one row. An explicit
group is unique in the output only if every key survives projection.
Otherwise DISTINCT needs its own boundary after the original HAVING. */
(define projection_distinct_mode (lambda (group projected)
	(if (empty_list? group)
		(if (reduce projected (lambda (found expr)
			(or found (expr_has_local_aggregates? expr))) false)
			nil 'distinct_projection_group)
		(if (reduce group (lambda (preserved expr)
			(and preserved (contains? projected expr))) true)
			nil 'distinct_after_group))))

(define projection_distinct_facts (lambda (mode)
	(if (nil? mode) (list (list 'select_distinct true))
		(list (list 'select_distinct true) (list mode true)))))

/* DISTINCT applies to completed visible tuples after explicit GROUP/HAVING.
The parsers retain that original group; this bound logical owner introduces the
ordinary outer group boundary. ORDER and its row window belong after dedup,
while the producer keeps its own input scope and aggregate expressions. */
(define normalize_grouped_distinct_result (lambda (block outer_sources)
	(if (if (query_block? block) (qassoc_get (qb_facts block) 'distinct_after_group false) false)
		(begin
			(define facts (filter (qb_facts block) (lambda (entry)
				(not (equal? (car entry) 'distinct_after_group)))))
			(define inner_facts (filter facts (lambda (entry)
				(not (has? (list 'select_distinct 'sql_calc_found_rows 'tsql_select_assignments 'tsql_parser_top_all) (car entry))))))
			(define producer (make_query_block (qb_schema block) (qb_sources block)
				(qb_fields block) (qb_where block) (qb_group block) (qb_having block)
				'() nil nil (qb_hidden block) (qb_stages block) inner_facts))
			(define projection (logical_relation_projection_query producer outer_sources))
			(define alias (source_alias (car (qb_sources projection))))
			(define input_alias (if (empty_list? (qb_sources block)) nil (source_alias (car (qb_sources block)))))
			(define original_fields (extract_assoc (qb_fields block) (lambda (_title expr)
				(canonical_column_expr_for_alias input_alias (sql_type_formula (qb_sources block) expr)))))
			(define titles (queryplan_result_titles block))
			(define rewrite (lambda (expr)
				/* Fields retain their complete declared type above. Match order
				values through the same SQL formula owner, so a typed projection
				and its bare aggregate ORDER expression address one output slot. */
				(replace_group_order_expr block input_alias alias original_fields titles nil
					(sql_type_formula (qb_sources block) expr))))
			(make_query_block (qb_schema block) (qb_sources projection) (qb_fields projection) true
				(extract_assoc (qb_fields projection) (lambda (_title expr) expr)) nil
				(map (coalesceNil (qb_order block) '()) (lambda (item) (list (rewrite (car item)) (cadr item))))
				(qb_limit block) (qb_offset block)
				(map_assoc (qb_hidden block) (lambda (_title expr) (rewrite expr))) '()
				(qassoc_set facts 'default_alias alias)))
		block)))

(define untangle_union_block (lambda (block ctx)
	(begin
		(define mode (canonical_union_mode (union_mode block)))
		(define raw_branches (map (union_branches block) (lambda (branch)
			(untangle_query (normalize_query_ast branch) ctx))))
		(define branches (map (flatten_untangled_union_branches mode raw_branches) (lambda (branch)
			(if (union_block? branch) (logical_relation_projection_query branch (uctx_get ctx 'outer-sources '())) branch))))
		(make_union_block mode
			branches
			(union_order block) (union_limit block) (union_offset block) (union_facts block)))))

/* A projection grouped by its sole base source's complete primary key has
exactly one row per group. With no aggregates or HAVING, grouping is an
identity, not a competing physical operator. Remove it before decorrelation
so a surrounding COUNT (including FOUND_ROWS) sees the same row relation and
membership remains available to the ordinary costed scan alternatives.
Do not generalize this proof to joins, nullable UNIQUE keys or partial PKs. */

(define remove_identity_primary_key_group (lambda (block)
	(if (and (query_block? block)
		(and (single_source? (qb_sources block))
			(and (not (empty_list? (qb_group block)))
				(and (nil? (qb_having block))
					(and (empty_list? (qb_stages block))
						(not (or (expr_has_local_aggregates? (qb_fields block))
							(or (reduce (qb_order block) (lambda (found item)
								(or found (expr_has_local_aggregates? (car item)))) false)
								(expr_has_local_aggregates? (qb_hidden block))))))))))
		(begin
			(define src (car (qb_sources block)))
			(define pk (source_primary_key_columns src))
			(define cols (map (qb_group block) (lambda (expr)
				(match expr
					'(op alias alias_ic col col_ic)
					(if (and (or (equal? op (symbol "get_column")) (equal? op (quote get_column)))
						(equal? (source_for_alias (list src) (source_alias src) alias alias_ic) src))
						(source_column_name src col col_ic) nil)
					_ nil))))
			(if (and (not (empty_list? pk))
				(and (not (contains? cols nil))
					(reduce pk (lambda (complete col)
						(and complete (and (contains? cols col)
							(source_column_guaranteed_nonnull? src col)))) true)))
				(make_query_block (qb_schema block) (qb_sources block) (qb_fields block)
					(qb_where block) '() nil (qb_order block) (qb_limit block) (qb_offset block)
					(qb_hidden block) (qb_stages block) (qb_facts block))
				block))
		block)))

(define untangle_query (lambda (query ctx)
	(begin
		(define normalized (remove_identity_primary_key_group
			(normalize_grouped_distinct_result (normalize_query_ast query)
				(uctx_get ctx (quote outer-sources) '()))))
		(define normalized (if (query_block? normalized)
			(make_query_block (qb_schema normalized) (qb_sources normalized) (qb_fields normalized)
				(qb_where normalized) (qb_group normalized) (qb_having normalized) (qb_order normalized)
				(qb_limit normalized) (qb_offset normalized) (qb_hidden normalized)
				(map (qb_stages normalized) (lambda (stage) (if (scoped_relational_program_stage? stage)
					(untangle_scoped_relational_program_stage stage ctx) stage))) (qb_facts normalized)) normalized))
		(match (logical_op normalized)
			(symbol query-block) (untangle_query_block normalized ctx)
			(symbol union-block) (untangle_union_block normalized ctx)
			_ (neumann_fail "untangle_query" "expected query-block or union-block")))))

(define require_unnested_node (lambda (phase node)
	(begin
		(if (query_contains_subquery? node)
			(neumann_fail phase "subquery marker survived untangle_query")
			true)
		(if (node_contains_physical_helper? node)
			(neumann_fail phase "physical helper relation survived before build_queryplan")
			true)
		node)))

(define untangle_query_term (lambda (query ctx planning_session)
	(begin
		(define bound_query (annotate_sql_outputs (bind_query_names query '() planning_session)))
		(define guarded_query (fold_bound_query_truth_guards bound_query))
		(define root (require_unnested_node "untangle_query" (untangle_query guarded_query ctx)))
		(define ir (make_ir (if (union_block? root) (quote union) (quote select))
			root
			(if (query_block? root) (qb_stages root) '())
			(make_uctx ctx (list
				(list (quote compile-budget-ms) 1000)
				(list (quote operator-model) (quote combined))))
			(quote rows)))
		(require_flat_stage_dependencies "untangle_query" (normalize_stage_dependencies ir)))))

/* ------------------------------------------------------------------------- */
