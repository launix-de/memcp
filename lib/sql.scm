/*
Copyright (C) 2023 - 2026  Carl-Philip Hänsch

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

/* Query-plan builders emit session as code before a request-local session is
in scope. Keep the global binding as an inert self-representing symbol; SQL
execution shadows it with the concrete session captured by the frontend. */
(define session (quote session))

(import "sql-parser.scm")
(import "sql-parameters.scm")
(import "psql-parser.scm")
(import "sql-builtins.scm")
(import "sql-metadata.scm")
(import "queryplan.scm")
(import "sql-views.scm")
(import "sql-parameter-cost.scm")

/* Root is the recovery identity for a fresh/local installation. User-facing
maintenance commands may change its password, but may not remove the account
or its administrator capability. */
(define protect_sql_root_admin (lambda (username operation)
	(if (equal?? username "root")
		(error (concat "cannot " operation " protected user root"))
		true)))

(define protected_sql_admin_revoke_value (lambda (username) (begin
	(protect_sql_root_admin username "remove administrator privileges from")
	false)))

/* Native constraint operations return whether a declaration was removed.
Missing-name policy belongs to the SQL spelling, after native authority and
transaction checks have run, including for PostgreSQL IF EXISTS. */
(define sql_constraint_drop_result (lambda (removed name if_exists)
	(if (or removed if_exists) true
		(error (concat "constraint does not exist: " name)))))

/* query plan caches: separate cachemap per parser dialect */
(set sql_queryplan_cache (newcachemap))
(set psql_queryplan_cache (newcachemap))
(set sql_trigger_queryplan_cache (newcachemap))

(set sql_literal_shape_cache (newcachemap))

/* Statistics guards deliberately specialize physical plans, but exact row
counts can change after every small write. Keep only the newest regimes: old
variants remain correct only while their guards match, and can be recompiled
if an old regime returns. Bounding the list prevents large plans from growing
the dispatch formula and retained ASTs without limit. */
(set sql_queryplan_max_variants 4)

(define sql_queryplan_recent_variants (lambda (variants)
	(map (produceN (min sql_queryplan_max_variants (count variants)))
		(lambda (idx) (nth variants idx)))))

/* A parse can mention the same physical table through many aliases. Resolve
and authorize each readable table once, then keep using show's immutable table
snapshot through the stable handle for the rest of this compile only. */
(define sql_compile_table_policy (lambda (policy tx access readonly planning_session)
	(begin
		(define catalog (newsession))
		(lambda (schema tbl write)
			/* Creation has a server-level admission result, not a table handle.
			Retain its immutable actor and syntax so execution can revalidate an
			existing-member no-op or forward an actual creation on a replica. */
			(if (and write (sql_database_create_request? tbl))
				(begin
					(define authorization (sql_database_create_policy_result
						(if policy (policy schema tbl true) nil)))
					(access "write" true)
					(access "database-create" (append (coalesce (access "database-create") '())
						(list schema (cadr tbl) authorization)))
					authorization)
				(begin
					(schema_read tx schema)
					(define schema_key (concat "schema:" schema))
					(if (access schema_key) true (begin
						(access schema_key true)
						(planner_record_guard_condition
							(list (quote !begin) (list (quote schema_read) (quote tx) schema)
								(list (quote equal?) (list (quote schema_version) schema) (schema_version schema)))
							planning_session "semantic")))
					(if write
						(begin
							(if policy (policy schema tbl true) true)
							(access "write" true)
							(if (and (equal? schema "system") (equal? tbl true)) (access "admin" true) true)
							/* Native schema/shard access acquires ownership. Keep write
							intent on cached plans; admin commands route to the master. */
							(if (or readonly (equal? schema "system")) true (replication_write tx)))
						(begin
							(define handle (table schema false tbl false tx))
							(if (and handle (catalog handle))
								true
								(begin
									(if policy (policy schema tbl false) true)
									(if handle
										(begin
											(show handle "columns" tx)
											(catalog handle true))
										true)
									true))))))))))

/* Copy request bindings and catalog context into an isolated planning session.
The request transaction is deliberately excluded: cached plans must obtain
__memcp_tx from the executing session, never retain the transaction which
happened to compile a shared variant. The condition accumulator belongs to
exactly one compile and substitutes for threading guard state through every
functional planner return value. */
(define sql_queryplan_initialize_collector (lambda (planning_session feedback_owner)
	(begin
		(planning_session "__memcp_queryplan_filter_observations"
			(if (nil? feedback_owner) (make_planner_filter_observation_owner) feedback_owner))
		(planning_session "__memcp_queryplan_filter_observation_profile" (newsession))
		(planning_session "__memcp_queryplan_guard_conditions" (newsession))
		(planning_session "__memcp_queryplan_guard_condition_catalog" (make_structural_catalog (quote ast)))
		(planning_session "__memcp_queryplan_guard_bindings" (newsession))
		(planning_session "__memcp_queryplan_guard_binding_catalog" (make_structural_catalog (quote ast)))
		(planning_session "__memcp_queryplan_statistics_dependencies" (newsession))
		(planning_session "__memcp_queryplan_statistics_dependency_catalog"
			(make_structural_catalog (quote ast)))
		(planning_session "__memcp_queryplan_guarded_session_keys" (make_structural_catalog (quote ast)))
		(planning_session "__memcp_queryplan_observed_session_keys" (newsession))
		(planning_session "__memcp_queryplan_preparations" (newsession))
		planning_session)))

(define sql_queryplan_fork_collector (lambda (parent)
	(if (nil? parent) nil
		(begin
			(define branch (newsession))
			(reduce (parent) (lambda (_ key) (branch key (parent key))) nil)
			(sql_queryplan_initialize_collector branch (parent "__memcp_queryplan_filter_observations"))
			(define records (newsession))
			(records "dispatch_owner" (sql_queryplan_input_dispatch_owner parent))
			(branch "__memcp_queryplan_input_alternatives" records)
			branch))))

(define sql_queryplan_compile_session (lambda (source_session tx)
	(begin
		(define planning_session (newsession))
		(define compile_bindings (newsession))
		(define observation_scope (source_session
			"get_or_compute_scoped"
			(tx_query tx)
			"__memcp_queryplan_observations"
			tx
			(lambda (_tx) (newsession))))
		(reduce (source_session) (lambda (_ key)
			(if (match key (regex "^v[0-9]+$" _) true false)
				(begin
					(compile_bindings key (source_session key))
					(planning_session key (source_session key)))
				/* Prepared carriers are opaque native values owned by the executing
				query. Compilation consumes only their scalar observation; copying a
				RecSet here would also make structural guard/catalog code inspect it. */
				(if (or (equal? key "__memcp_tx")
					(match key (regex "^__memcp_queryplan_observation_value_" _) true false))
					nil
					(planning_session key (source_session key))))) nil)
		(planning_session "__memcp_queryplan_compile_bindings" compile_bindings)
		(planning_session "__memcp_queryplan_observation_scope" observation_scope)
		/* All collector arms share this compile's feedback owner. Keep its
		metadata/producer records with the same guard and preparation stores. */
		(sql_queryplan_initialize_collector planning_session nil))))


/* Physical records are compile-only. Existing ordinary declaration eligibility
stays outside source resolution; actual input mode is an immutable execution
parameter, never a Session freshness/authority flag. */
/* Only the actual cache dispatcher supplies this compile-only provenance.
Direct compilers and DML collectors explicitly leave it absent. */
/* Explicit lexical compile view for one builtin frontend's root SELECT.
Every ordinary collector write still reaches the SAME guard/work/record stores.
This view is compile-only; no new registry or runtime Session mode is emitted. */
(define sql_queryplan_read_dispatch_session (lambda (planning parser_owner)
	(if (nil? planning) nil
		(begin
			(define records (planning "__memcp_queryplan_input_alternatives"))
			(define owner (if (nil? records) nil (records "read_parser_owner")))
			(if (or (nil? owner) (not (identical? (records "read_parser") parser_owner))) planning
				(begin
					(define read_records (lambda args (match args
						'(key) (if (equal? key "dispatch_owner") owner (records key))
						_ (apply records args))))
					(lambda args (match args
						'(key) (if (equal? key "__memcp_queryplan_input_alternatives") read_records (planning key))
						_ (apply planning args)))))))))

/* Procedure identity certifies the complete frontend owner, not a SQL prefix.
A custom parser can wrap transaction controls around several SELECT builders;
it deliberately receives no sole-query grant even if it calls a builtin. */


(define sql_queryplan_input_dispatch_owner (lambda (planning)
	(if (nil? planning) nil
		(begin
			(define records (planning "__memcp_queryplan_input_alternatives"))
			(if (nil? records) nil (records "dispatch_owner"))))))
(define sql_queryplan_input_record_dispatched? (lambda (record)
	(and (> (count record) 4) (not (nil? (nth record 4))))))
(define sql_queryplan_input_admission (lambda (records)
	(sql_queryplan_conjoin_guards (map (filter records sql_queryplan_input_record_dispatched?)
		(lambda (record)
			(list 'equal?
				(list 'if (list 'or (list 'tx_requires_query_local_cache 'tx) (car record)) true false)
				(car (nth record 4))))))))

(define sql_queryplan_input_collector_active? (lambda (planning)
	(if (nil? planning) false
		(not (nil? (planning "__memcp_queryplan_guard_conditions"))))))

(define sql_queryplan_input_collector (lambda (planning)
	(if (not (sql_queryplan_input_collector_active? planning)) (list true '() true)
		(begin
			(define guard (sql_queryplan_guard_body planning))
			(list guard (sql_queryplan_preparations_from_session planning)
				(coalesceNil (planning "__memcp_queryplan_source_eligibility") true))))))
(define sql_queryplan_take_input_collector (lambda (planning)
	(begin
		(define result (sql_queryplan_input_collector planning))
		(if (sql_queryplan_input_collector_active? planning) (sql_queryplan_initialize_collector planning (planning "__memcp_queryplan_filter_observations")) true)
		result)))
/* A common dependency may be prepared by the selected physical arm.
Finalize its guard together with that arm, never with the other arm's inputs. */
(define sql_queryplan_finalize_input_arm (lambda (common arm)
	(list
		(sql_queryplan_runtime_guard_expr
			(sql_queryplan_conjoin_guards (list (car common) (car arm)))
			(map (merge (list (cadr common) (cadr arm)))
				(lambda (preparation) (planner_queryplan_observation_metric_key (car preparation)))))
		(cadr arm) (nth arm 2))))
(define sql_queryplan_register_input_alternatives (lambda (planning caller_lifetime common public caller selected_profile)
	(begin
		(define records (planning "__memcp_queryplan_input_alternatives"))
		(define index (coalesceNil (records "count") 0))
		/* A whole-query grant owns one complete cohort. Refuse independent
		mixed regions before publishing any executable variant. Nested result
		consumers inherit the existing catalog, not another grant. */
		(if (and (> index 0)
			(or (not (nil? selected_profile))
				(not (nil? (find (sql_queryplan_input_alternatives planning)
					sql_queryplan_input_record_dispatched? nil)))))
			(error "query plan requires one complete read dispatch region") true)
		(define public (sql_queryplan_finalize_input_arm common public))
		(define caller (sql_queryplan_finalize_input_arm common caller))
		/* Both arms now own the common guard. Keep common preparation order
		and source eligibility in their original tuple fields. */
		(define common (list true (cadr common) (nth common 2)))
		(records (concat "program:" index) (list caller_lifetime common public caller selected_profile))
		(records "count" (+ index 1)))))
(define sql_queryplan_input_alternatives (lambda (planning)
	(begin
		(define records (planning "__memcp_queryplan_input_alternatives"))
		(if (nil? records) '()
			(map (produceN (coalesceNil (records "count") 0))
				(lambda (index) (records (concat "program:" index))))))))
(define sql_queryplan_input_guard (lambda (records ordinary eligibility)
	(begin
		(define conditions (append (merge (map records (lambda (record) (begin
			(define caller (nth (nth record 3) (if eligibility 2 0)))
			(define public (nth (nth record 2) (if eligibility 2 0)))
			(list (nth (nth record 1) (if eligibility 2 0))
				(if (sql_queryplan_input_record_dispatched? record)
					(if (car (nth record 4)) caller public)
					(if (expression_equal? caller public) public
						(list 'if (list 'car '__physical_input_context) caller public)))))))) ordinary))
		/* Re-evaluate the native profile before declaration/header/binding
		producers, independently of the context passed to the selected program. */
		(sql_queryplan_conjoin_guards (cons (sql_queryplan_input_admission records)
			(filter conditions (lambda (condition) (not (expression_equal? condition true)))))))))
/* Keep each original observation ID. Only the chosen producer/metric runs;
request-local native observations retain their existing once semantics. */
(define sql_queryplan_input_preparations (lambda (records ordinary)
	(merge (list
		(merge (map records (lambda (record) (begin
			(define public (nth (nth record 2) 1))
			(define caller (nth (nth record 3) 1))
			(if (sql_queryplan_input_record_dispatched? record)
				(merge (list (nth (nth record 1) 1) (if (car (nth record 4)) caller public)))
				(begin
					(define ids (merge_unique (list (map public car) (map caller car))))
					(merge (list (nth (nth record 1) 1)
						(map ids (lambda (id) (begin
							(define caller_input (find caller (lambda (item) (equal? (car item) id)) nil))
							(define public_input (find public (lambda (item) (equal? (car item) id)) nil))
							(if (expression_equal? caller_input public_input) public_input
								(list id (list 'physical-input-preparation caller_input public_input) nil)))))))))))))
		ordinary))))
(define sql_queryplan_input_profiled? (lambda (variant)
	(qassoc_get (nth variant 3) 'physical_input_profile false)))
/* The public compiled callable still has four request arguments. Guarded entry
execution borrows its explicit fifth-input kernel instead; the direct callable
owns one complete invocation lifetime without retaining runtime objects. */

(define sql_queryplan_program_kernel (lambda (variant)
	(if (sql_queryplan_input_profiled? variant)
		(qassoc_get (nth variant 3) 'input_program nil) (cadr variant))))
(define sql_queryplan_guard_kernel (lambda (variant)
	(if (sql_queryplan_input_profiled? variant)
		(qassoc_get (nth variant 3) 'input_guard true) (car variant))))
(define sql_queryplan_eligibility_kernel (lambda (variant)
	(qassoc_get (nth variant 3) (quote source_eligibility) true)))

(define sql_queryplan_input_context (lambda (variant tx lifetime)
	(if (not (sql_queryplan_input_profiled? variant)) nil
		(list (or (tx_requires_query_local_cache tx)
			(qassoc_get (nth variant 3) 'caller_lifetime false)) (car lifetime) (cadr lifetime) (nth lifetime 2)))))
/* A guard/preparation/program receives the same actual profile and the existing
query-owned registry suppliers. This adds no read permission or native Tx. */
(define sql_queryplan_apply_input (lambda (kernel_fn variant session tx resultrow resultfields context)
	(if (sql_queryplan_input_profiled? variant)
		(kernel_fn session tx resultrow resultfields context)
		(kernel_fn session tx resultrow resultfields))))

(define sql_queryplan_preparations_from_session (lambda (planning_session)
	(begin
		(define preparations (planning_session "__memcp_queryplan_preparations"))
		(if (nil? preparations) '()
			(map (produceN (coalesceNil (preparations "count") 0))
				(lambda (idx) (preparations (concat "preparation:" idx))))))))

/* Bind an already visited call. The compiler combines this with search
preparation so large plans cross one structural walk, preserving quote data
and lambda heads while binding the executing request explicitly. */


(define sql_queryplan_bind_execution_call (lambda (head args)
	(match (cons head args)
		((symbol context) "session") (quote session)
		((quote context) "session") (quote session)
		(cons (symbol session) tail) (cons (quote session) tail)
		(cons (quote session) tail) (cons (quote session) tail)
		(cons (symbol session_globalvar) tail)
		(cons session_globalvar_explicit (cons (quote session) tail))
		(cons (quote session_globalvar) tail)
		(cons session_globalvar_explicit (cons (quote session) tail))
		_ (if (expression_equal? head session_globalvar)
			(cons session_globalvar_explicit (cons (quote session) args))
			(and (expression_equal? head context)
				(and (equal? (count args) 1) (equal? (car args) "session"))) (quote session)
			(sql_queryplan_bind_tx_call head args)))))

(define sql_queryplan_tx_call_arities
	(list (quote droptable) 3 (quote renametable) 4 (quote altercolumn) 4
		(quote altertable) 3 (quote createkey) 4 (quote dropkey) 2
		(quote createforeignkey) 7 (quote dropforeignkey) 2
		(quote dropcolumn) 2 (quote createtrigger) 8 (quote droptrigger) 3))

(define sql_queryplan_bind_tx_call (lambda (head args) (begin
	(define arity (if (symbol? head)
		(get_assoc sql_queryplan_tx_call_arities head) nil))
	(if (or (and (not (nil? arity)) (equal? (count args) arity))
		(and (equal? (count args) 4) (or (expression_equal? head table) (expression_equal? head (quote table)))))
		(append (cons head args) (quote tx))
		(if (or (expression_equal? head connection_id) (expression_equal? head (quote connection_id)))
			(list (quote tx_connection_id) (quote tx))
			(cons head args))))))

(define sql_queryplan_bind_execution_session (lambda (expr)
	(match expr
		((symbol quote) _value) expr
		(cons head args) (sql_queryplan_bind_execution_call
			(sql_queryplan_bind_execution_session head)
			(map args sql_queryplan_bind_execution_session))
		_ expr)))

/* Legacy named SHOW reports missing ordinary relations. Resolving through
native transaction handles must preserve that contract instead of feeding a
nullable handle to SHOW. Unpublished helper names keep their empty description. */
(define sql_show_table_columns (lambda (tx database name) (begin
	(define handle (table database false name false tx))
	(if handle (show handle "columns" tx)
		(and (strlike name ".%") (not (nil? (show database)))) '()
		(error "table " database "." name " does not exist")))))

/* One request-expression visitor owns primitive binding. With a search
catalog it also hoists programs; nil retains the standalone binding contract.
A legacy dynamic SHOW keeps its operand-binding boundary while search programs
inside it may still be prepared. Program arguments bind before key creation,
without hoisting nested programs out of the enclosing program. */
(define sql_queryplan_rewrite_request (lambda (expr search_bindings bind_tx)
	(match expr
		((symbol quote) _value) expr
		((symbol show) db name)
		(if bind_tx
			(if (and (string? db) (string? name))
				(list (quote sql_show_table_columns) (quote tx) db name)
				(if search_bindings (sql_queryplan_rewrite_request expr search_bindings false) expr))
			(cons (car expr) (map (cdr expr) (lambda (part)
				(sql_queryplan_rewrite_request part search_bindings false)))))
		((symbol show) db name "constraints")
		(if bind_tx
			(list (quote show) (list (quote table)
				(sql_queryplan_rewrite_request db search_bindings true) false
				(sql_queryplan_rewrite_request name search_bindings true) false (quote tx)) "constraints")
			(cons (car expr) (map (cdr expr) (lambda (part)
				(sql_queryplan_rewrite_request part search_bindings false)))))
		(cons (symbol connection_id) _tail)
		(if bind_tx (list (quote tx_connection_id) (quote tx))
			(cons (car expr) (map (cdr expr) (lambda (part)
				(sql_queryplan_rewrite_request part search_bindings false)))))
		(cons (quote connection_id) _tail)
		(if bind_tx (list (quote tx_connection_id) (quote tx))
			(cons (car expr) (map (cdr expr) (lambda (part)
				(sql_queryplan_rewrite_request part search_bindings false)))))
		/* Callable recognition is syntactic. Scalar equality can coerce boolean
		heads or render whole lambda/data trees before comparing unlike tags. */
		(cons head tail) (if (and bind_tx (expression_equal? head connection_id))
			(list (quote tx_connection_id) (quote tx))
			(and search_bindings (expression_equal? head sql_text_search_prepare)) (begin
				(define args (if bind_tx (map tail (lambda (part)
					(sql_queryplan_rewrite_request part nil true))) tail))
				(define key (json_encode args))
				(define entry (search_bindings key))
				(if entry (car entry) (begin
					(define name (symbol (concat "search_program_" (sha256 key))))
					(search_bindings key (list name (cons head args)))
					name)))
			/* A callable head owns its lexical parameters. Bind its primitives,
			but keep its search programs inside that callable's scope. */
			(cons (sql_queryplan_rewrite_request head nil bind_tx)
				(map tail (lambda (part) (sql_queryplan_rewrite_request part search_bindings bind_tx)))))
		_ expr)))

/* Exact DML binds request primitives without the SELECT session rewrite. */
(define sql_queryplan_bind_tx_calls (lambda (expr)
	(match expr
		((symbol quote) _value) expr
		(cons head args) (sql_queryplan_bind_tx_call
			(sql_queryplan_bind_tx_calls head) (map args sql_queryplan_bind_tx_calls))
		_ expr)))

(define sql_queryplan_uncovered_binding_conditions (lambda (planning_session)
	(begin
		(define covered (planning_session "__memcp_queryplan_guarded_session_keys"))
		(define structural (planning_session "__memcp_queryplan_guard_condition_catalog"))
		(define observed (planning_session "__memcp_queryplan_observed_session_keys"))
		(define compile_bindings (planning_session "__memcp_queryplan_compile_bindings"))
		(map (filter (observed) (lambda (key)
			(not (covered (if (nil? structural)
				(string (list (quote session) key))
				(list (quote session) key))))))
			(lambda (key)
				(begin
					(define value (compile_bindings key))
					(list (quote equal?)
						(list (quote session) key)
						(if (list? value) (list (quote quote) value) value))))))))

/* Guards execute outside the optimized query lambda. Rewrite the query AST's
session pseudo-call to an explicit context lookup so raw eval observes the
current request bindings. Quoted planner/catalog payloads remain data. */
(define sql_queryplan_runtime_guard_expr (lambda (expr observed_metrics)
	(match expr
		((symbol quote) _value) expr
		((symbol session) key) (if (match key
			(regex "^__memcp_queryplan_observation_(?:value|metric)_" _) true
			_ false)
			(planner_queryplan_observation_current_read_expr key)
			(list (quote session) key))
		((quote session) key) (if (match key
			(regex "^__memcp_queryplan_observation_(?:value|metric)_" _) true
			_ false)
			(planner_queryplan_observation_current_read_expr key)
			(list (quote session) key))
		'(binding key) (if (and (not (nil? observed_metrics))
			(and (string? key) (and (strlike key "__memcp_queryplan_observation_metric_%")
				(and (expression_equal? binding (planner_queryplan_observation_session_expr))
					(not (contains? observed_metrics key))))))
			/* Logical enumeration can mention a metric whose physical prefix was
			not selected. Its guard must use the fallback without creating a session. */
			nil
			(list (sql_queryplan_runtime_guard_expr binding observed_metrics)
				(sql_queryplan_runtime_guard_expr key observed_metrics)))
		(cons head tail) (cons
			(sql_queryplan_runtime_guard_expr head observed_metrics)
			(map tail (lambda (part) (sql_queryplan_runtime_guard_expr part observed_metrics))))
		_ expr)))

(define sql_queryplan_guard_references_symbol? (lambda (expr target)
	(match expr
		((symbol quote) _value) false
		(cons head tail) (or
			(sql_queryplan_guard_references_symbol? head target)
			(reduce tail (lambda (found item)
				(or found (sql_queryplan_guard_references_symbol? item target))) false))
		/* equal? admits truth-value coercion: true compares equal to a symbol.
		Liveness is syntactic, not SQL/SCM value equality. Without this type
		check a literal true keeps every discarded cost binding alive, executing
		unused estimator calls on each cached query. */
		_ (and (symbol? expr) (equal? expr target)))))

/* Avoid degenerate generated `and` forms while retaining normal short-circuit
semantics for multiple independent cache assumptions. */
(define sql_queryplan_conjoin_guards (lambda (guards)
	(match guards
		'() true
		(cons guard '()) guard
		_ (cons (quote and) guards))))

(define sql_queryplan_statistics_guard_from_session (lambda (planning_session)
	(begin
		(define dependency_session
			(planning_session "__memcp_queryplan_statistics_dependencies"))
		(define dependencies (if (nil? dependency_session) '() (map
			(produceN (coalesceNil (dependency_session "count") 0))
			(lambda (idx) (dependency_session (concat "dependency:" idx))))))
		/* EXPLAIN retains displayed estimates, including predicate-local feedback.
		Only metadata guards belong here; executable carrier preparations and cost
		choice guards must never run just to refresh diagnostic output. */
		(define feedback (planning_session "__memcp_queryplan_diagnostic_guards"))
		(define feedback_guards (if (nil? feedback) '()
			(map (feedback) (lambda (key) (feedback key)))))
		(define dependency_guards (map dependencies (lambda (dependency)
			(list (quote equal?)
				(list (quote table_planner_statistics) (car dependency))
				(list (quote quote) (cadr dependency))))))
		(sql_queryplan_conjoin_guards (merge (list dependency_guards feedback_guards))))))

/* Bindings are registered producer-first. Walk backwards from surviving
decision guards to retain their complete dependency closure, not unused cost
enumeration work. A guarded derived estimate covers its session inputs too:
adding a raw value equality would needlessly partition the cache per user. */
(define sql_queryplan_guard_live_bindings (lambda (guard bindings)
	(reduce (reverse bindings) (lambda (live binding)
		(if (or (sql_queryplan_guard_references_symbol? guard (car binding))
			(reduce live (lambda (needed consumer)
				(or needed (sql_queryplan_guard_references_symbol? (cadr consumer) (car binding)))) false))
			(cons binding live) live)) '())))

/* Keep an original leading condition before producers whose lexical values
it does not consume. Later conditions retain their order once a dependency
requires the binding scope; quoted data never creates a dependency. */
(define sql_queryplan_guard_leading_conditions (lambda (conditions bindings)
	(match conditions
		(cons condition rest)
		(if (reduce bindings (lambda (found binding)
			(or found (sql_queryplan_guard_references_symbol? condition (car binding)))) false)
			(list '() conditions)
			(match (sql_queryplan_guard_leading_conditions rest bindings) '(leading remaining)
				(list (cons condition leading) remaining)))
		_ (list '() '()))))

/* These already registered checks are necessary source facts, not cost
assumptions. Literal addresses/declarations and the executing tx are their
only inputs; quoted metadata never depends on a preparation or binding. */
(define sql_queryplan_source_eligibility_condition? (lambda (condition) (match condition
	'(op tx database revision)
	(and (expression_equal? tx 'tx) (string? database)
		(or (and (expression_equal? op 'sql_schema_definition_matches?) (string? revision))
			(and (expression_equal? op 'table_address_visible?)
				(match revision ((symbol quote) address)
					(and (list? address) (equal? (count address) 4)
						(reduce address (lambda (valid field) (and valid (string? field))) true))
					_ false))))
	_ false)))

(define sql_queryplan_guard_conditions_from_session (lambda (planning)
	(begin
		(define accumulator (planning "__memcp_queryplan_guard_conditions"))
		(define catalog (planning "__memcp_queryplan_guard_condition_catalog"))
		(if (nil? catalog)
			(map (accumulator) (lambda (key) (accumulator key)))
			(map (produceN (coalesceNil (accumulator "count") 0))
				(lambda (idx) (accumulator (concat "condition:" idx))))))))

(define sql_queryplan_guard_body (lambda (planning_session)
	(begin
		(planner_filter_observation_check planning_session)
		(define conditions (sql_queryplan_guard_conditions_from_session planning_session))
		(define condition_catalog (planning_session "__memcp_queryplan_guard_condition_catalog"))
		(define statistics_guard (sql_queryplan_statistics_guard_from_session planning_session))
		(define raw_guard (sql_queryplan_conjoin_guards
			(merge (list conditions (list statistics_guard)))))
		(define binding_session (planning_session "__memcp_queryplan_guard_bindings"))
		(define binding_catalog (planning_session "__memcp_queryplan_guard_binding_catalog"))
		(define all_bindings (if (nil? binding_catalog)
			(map (binding_session) (lambda (key) (binding_session key)))
			(map (produceN (coalesceNil (binding_session "count") 0))
				(lambda (idx) (binding_session (concat "binding:" idx))))))
		(planning_session "__memcp_queryplan_source_eligibility"
			(sql_queryplan_conjoin_guards (filter conditions (lambda (condition)
				(and (sql_queryplan_source_eligibility_condition? condition)
					(not (reduce all_bindings (lambda (dependent binding)
						(or dependent (sql_queryplan_guard_references_symbol? condition (car binding)))) false)))))))
		/* Cost enumeration may bind expressions which no surviving guard uses.
		Materializing those lambda arguments would retain the discarded planning
		work on every cached execution. */
		(define bindings (sql_queryplan_guard_live_bindings raw_guard all_bindings))
		(define covered (planning_session "__memcp_queryplan_guarded_session_keys"))
		(reduce bindings (lambda (_ binding)
			(reduce (nth binding 2) (lambda (_ expr)
				(covered (if (nil? condition_catalog) (string expr) expr) true)) nil)) nil)
		(define uncovered_conditions (sql_queryplan_uncovered_binding_conditions planning_session))
		(define complete_guard (sql_queryplan_conjoin_guards (cons raw_guard uncovered_conditions)))
		(define split (if (empty_list? bindings) (list '() conditions)
			(sql_queryplan_guard_leading_conditions conditions bindings)))
		(define leading (car split))
		(define scoped_guard (if (empty_list? leading) complete_guard
			(sql_queryplan_conjoin_guards (cons
				(sql_queryplan_conjoin_guards (merge (list (cadr split) (list statistics_guard))))
				uncovered_conditions))))
		/* Bind producers in dependency order inside one lexical scope. A lambda
		per binding duplicates the remaining guard through nested compilation;
		sequential definitions preserve dependencies without that nesting. The
		binding-free prefix must reject stale source declarations before any
		dependent estimate dereferences its retained generation address. */
		(define guard_body (if (empty_list? bindings) complete_guard
			(list (list (quote lambda) '()
				(cons (quote !begin) (merge (list
					(map bindings (lambda (binding)
						(list (quote define) (car binding) (cadr binding))))
					(list scoped_guard))))))))
		(if (empty_list? leading) guard_body
			(sql_queryplan_conjoin_guards (merge (list leading (list guard_body))))))))
/* Standalone collectors finalize against their own complete preparation set.
Physical alternatives instead retain this body until their full arm is known. */
(define sql_queryplan_ordered_eligibility (lambda (conditions all_bindings introduced)
	(match conditions
		(cons condition rest) (begin
			(define required (filter (sql_queryplan_guard_live_bindings condition all_bindings)
				(lambda (binding) (nil? (find introduced
					(lambda (name) (expression_equal? name (car binding))) nil)))))
			(define tail (sql_queryplan_ordered_eligibility rest all_bindings
				(merge (list introduced (map required car)))))
			(define body (sql_queryplan_conjoin_guards (list condition tail)))
			(if (empty_list? required) body
				(cons (quote begin) (merge (list
					(map required (lambda (binding) (list (quote define) (car binding) (cadr binding))))
					(list body))))))
		_ true)))

(define sql_queryplan_guard_expression (lambda (planning_session phase)
	(begin
		(define condition_accumulator (planning_session "__memcp_queryplan_guard_conditions"))
		(define condition_catalog (planning_session "__memcp_queryplan_guard_condition_catalog"))
		(define conditions (if (nil? condition_catalog)
			(map (condition_accumulator) (lambda (key) (condition_accumulator key)))
			(map (produceN (coalesceNil (condition_accumulator "count") 0))
				(lambda (idx) (condition_accumulator (concat "condition:" idx))))))
		(define statistics_guard (sql_queryplan_statistics_guard_from_session planning_session))
		(define raw_guard (sql_queryplan_conjoin_guards
			(merge (list conditions (list statistics_guard)))))
		(define binding_session (planning_session "__memcp_queryplan_guard_bindings"))
		(define binding_catalog (planning_session "__memcp_queryplan_guard_binding_catalog"))
		(define all_bindings (if (nil? binding_catalog)
			(map (binding_session) (lambda (key) (binding_session key)))
			(map (produceN (coalesceNil (binding_session "count") 0))
				(lambda (idx) (binding_session (concat "binding:" idx))))))
		/* Cost enumeration may bind expressions which no surviving guard uses.
		Materializing those lambda arguments would retain the discarded planning
		work on every cached execution. */
		(define complete_bindings (sql_queryplan_guard_live_bindings raw_guard all_bindings))
		(define covered (planning_session "__memcp_queryplan_guarded_session_keys"))
		(reduce complete_bindings (lambda (_ binding)
			(reduce (nth binding 2) (lambda (_ expr)
				(covered (if (nil? condition_catalog) (string expr) expr) true)) nil)) nil)
		(define uncovered (sql_queryplan_uncovered_binding_conditions planning_session))
		(define selected_conditions (if (nil? phase) conditions
			(filter conditions (lambda (condition) (begin
				(define cost (if (nil? condition_catalog) false
					(expression_equal? (condition_catalog condition) "cost")))
				(if (expression_equal? phase "cost") cost (not cost)))))))
		(define selected_statistics (if (or (nil? phase) (expression_equal? phase "cost")) statistics_guard true))
		(define selected_uncovered (if (expression_equal? phase "cost") '() uncovered))
		(define selected_raw (sql_queryplan_conjoin_guards
			(merge (list selected_conditions (list selected_statistics)))))
		(define bindings (if (nil? phase) complete_bindings
			(sql_queryplan_guard_live_bindings selected_raw all_bindings)))
		(define complete_guard (sql_queryplan_conjoin_guards (cons selected_raw selected_uncovered)))
		/* Bind producers in dependency order inside one lexical scope. A lambda
		per binding duplicates the remaining guard through nested compilation;
		sequential definitions preserve dependencies without that nesting. */
		(sql_queryplan_runtime_guard_expr
			(if (expression_equal? phase "semantic")
				(sql_queryplan_ordered_eligibility
					(merge (list selected_conditions (list true) selected_uncovered)) all_bindings '())
				(if (empty_list? bindings) complete_guard
					(list (list (quote lambda) '()
						(cons (quote !begin) (merge (list
							(map bindings (lambda (binding)
								(list (quote define) (car binding) (cadr binding))))
							(list complete_guard))))))))
			(map (sql_queryplan_preparations_from_session planning_session)
				(lambda (preparation) (planner_queryplan_observation_metric_key (car preparation))))))))

(define sql_queryplan_guard_from_session (lambda (planning_session)
	(sql_queryplan_guard_expression planning_session nil)))

/* A parser envelope is (parser [options]). The optional exact_guards flag
collects generic compile-time dependencies on an exact-cache miss. Guard-free
formulas retain the direct callable path; guarded formulas reuse the existing
variant dispatcher and recompilation. Other parser envelopes are unchanged. */
(define sql_invoke_parse_fn (lambda (parse_fn schema parse_query policy planning_session tx)
	(if (list? parse_fn)
		(begin
			(define options (if (> (count parse_fn) 1) (cadr parse_fn) '()))
			(define profile (options "literal_parameters"))
			/* This lexical view owns ONLY immutable parse input. Every native scoped
			resource protocol and collector access is forwarded to the same planning
			session. A spoofed/stale source-session profile is never inherited. */
			(define parse_session (if (nil? planning_session) nil
				(lambda args (match args
					(cons "__memcp_sql_literal_parameters" tail)
					(if (empty_list? tail) profile (error "SQL literal parameters are immutable compile input"))
					_ (apply planning_session args)))))
			((car parse_fn) schema parse_query policy parse_session tx))
		(parse_fn schema parse_query policy))))

/* Query plans are closed procedures rather than code evaluated in whichever
execution environment happens to call them. Keep every request-local input in
the parameter list: this prevents a cached plan from retaining the compiling
request and makes the complete dispatcher eligible for native compilation.
The Proc retains its optimized Scheme body, so cachemap memory accounting and
serialization still see the complete plan. */
(define sql_queryplan_write_guard (lambda (formula access readonly schema parse_query parse_fn)
	(if (and (not readonly) (not (nil? (access "database-create"))))
		(list (quote if) (list (quote replication_slave))
			(list (quote sql_database_create_replica) (quote tx)
				(list (quote quote) (access "database-create"))
				(quote session) schema parse_query
				(if (list? parse_fn) (equal? (car parse_fn) parse_psql) false)
				(quote resultrow) (quote resultfields))
			formula)
		(if (and (not readonly) (access "write")
			(not (match formula
				(cons head tail) (and (empty_list? tail)
					(or (expression_equal? head shutdown) (expression_equal? head (quote shutdown))))
				_ false)))
			(if (access "admin")
				(list (quote if) (list (quote replication_slave))
					(list (quote replication_admin) (quote session) schema parse_query
						(if (list? parse_fn) (equal? (car parse_fn) parse_psql) false)
						(quote resultrow) (quote resultfields))
					formula)
				(list (quote !begin) (list (quote replication_write) (quote tx)) formula))
			formula))))

/* Search programs depend on statement inputs, never on the scanned row. Bind
identical programs once outside row closures, including parameterized plans. */
/* Search preparation may leave its original position only when its input
symbols are not introduced inside the query formula. Pattern declarations are
syntax, so their quoted symbols participate; quoted expression data does not. */
(define sql_queryplan_expression_symbols (lambda (expr quote_opaque)
	(if (symbol? expr) (list expr)
		(match expr
			((symbol quote) value) (if quote_opaque '()
				(cons (quote quote) (sql_queryplan_expression_symbols value false)))
			(cons head args) (merge (map (cons head args) (lambda (part)
				(sql_queryplan_expression_symbols part quote_opaque))))
			_ '()))))

/* A conservative union of lexical binders is sufficient for lifting: a name
bound anywhere in the formula stays in its original scope. No runtime frame,
SQL value type or captured request object enters the resulting plan. */
(define sql_queryplan_formula_bindings (lambda (expr)
	(match expr
		((symbol quote) _value) '()
		((symbol lambda) params body) (merge (list
			(sql_queryplan_expression_symbols params false)
			(sql_queryplan_formula_bindings body)))
		((symbol define) name value) (cons name (sql_queryplan_formula_bindings value))
		((symbol set) name value) (cons name (sql_queryplan_formula_bindings value))
		(cons (symbol match) args) (merge (list
			(merge (map (produceN (intdiv (count args) 2)) (lambda (index)
				(sql_queryplan_expression_symbols (nth args (+ (* index 2) 1)) false))))
			(merge (map args sql_queryplan_formula_bindings))))
		(cons head args) (merge (map (cons head args) sql_queryplan_formula_bindings))
		_ '())))


(define sql_queryplan_prepare_search (lambda (formula) (begin
	(define bindings (newsession))
	(define ownership (newsession))
	/* Most statements have no text-search program. Derive lexical ownership
	only on the first preparation, keeping their existing single compiler walk. */
	(define local_bindings (lambda () (begin
		(define cached (ownership "bindings"))
		(if cached (car cached)
			(begin
				(define names (merge_unique (list (sql_queryplan_formula_bindings formula))))
				(ownership "bindings" (list names)) names)))))
	/* Generated query-wide names must not capture a parameter or a local
	definition at a use site. Only a collision changes the canonical base name. */
	(define available_symbol (lambda (name)
		(if (contains? (local_bindings) name)
			(available_symbol (symbol (concat name "_"))) name)))
	(define rewrite (lambda (expr) (match expr
		((symbol quote) _value) expr
		(cons head tail) (begin
			(define args (map tail rewrite))
			(define bound (sql_queryplan_bind_execution_call (rewrite head) args))
			(if (and (expression_equal? head sql_text_search_prepare)
				(not (reduce (merge (map args (lambda (arg) (sql_queryplan_expression_symbols arg true))))
					(lambda (local name) (or local (contains? (local_bindings) name))) false))) (begin
					(define key (json_encode args))
					(define entry (bindings key))
					(if entry (car entry) (begin
						(define name (available_symbol (symbol (concat "search_program_" (sha256 key)))))
						(bindings key (list name bound))
						name)))
				bound))
		_ expr)))
	(define rewritten (rewrite formula))
	(cons (quote !begin)
		(merge (list
			(map (bindings) (lambda (key)
				(list (quote define) (car (bindings key)) (cadr (bindings key)))))
			(list rewritten))))
)))

/* This exact existing observation input is part of the physical emitted-code
contract. Only the caller nil-Tx arm borrows the explicit dispatch resource;
public nil-Tx and every original-T native observation keep their old owner. */
(define sql_queryplan_bind_input_observations (lambda (expression)
	(match expression
		((symbol quote) _datum) expression
		(cons head tail)
		(if (and (expression_equal? head 'session)
			(and (equal? (count tail) 5) (equal? (car tail) "get_or_compute_scoped")
				(equal? (nth tail 2) "__memcp_queryplan_observations"))
			(expression_equal? expression (planner_queryplan_observation_session_expr)))
			(list 'if (list 'and (list 'car '__physical_input_context) (list 'nil? 'tx))
				(list (list 'nth '__physical_input_context 3)) expression)
			(map expression sql_queryplan_bind_input_observations))
		_ expression)))

(define sql_queryplan_compile_formula (lambda (compile_tx formula parameters)
	(begin
		/* Final scalar owners must resolve their own typed operation records.
		Quoted metadata remains data; unresolved executable IR cannot publish. */
		(if (sql_typed_operation_present? formula)
			(error "typed scalar operation survived its binding owner") true)
		(jit (close_procedure (eval (optimize (list
			(quote lambda)
			parameters
			(source "SQL Query" 1 1 (sql_queryplan_prepare_search formula)))))) compile_tx))))

/* Preparations remain original (id,producer,metric) records. Bind actual
executable operands after physical profile selection, leaving the profile
container and decision identity under their existing owner. */
(define sql_queryplan_bind_preparation_inputs (lambda (preparation input_binding)
	(if (nil? input_binding) preparation
		(match preparation '(decision_id producer metric_expr)
			(if (match producer ((symbol physical-input-preparation) _caller _public) true _ false)
				(list decision_id (list 'physical-input-preparation
					(if (nil? (cadr producer)) nil (sql_queryplan_bind_preparation_inputs (cadr producer) input_binding))
					(if (nil? (nth producer 2)) nil (sql_queryplan_bind_preparation_inputs (nth producer 2) input_binding))) metric_expr)
				(list decision_id (input_binding producer) (input_binding metric_expr)))))))

(define sql_compile_queryplan_variant (lambda (parse_fn schema parse_query policy source_session tx parameter_mode)
	(begin
		(tx_check tx)
		(define compile_started (nanotime))
		(define compile_account_policy (sql_policy_spec_resolve policy source_session tx))
		(define planning_session (sql_queryplan_compile_session source_session tx))
		(planning_session "__memcp_queryplan_runtime_policy" (quote __sql_runtime_policy))
		(planning_session "__memcp_queryplan_parameter_mode" parameter_mode)
		(define statistics_diagnostic (match (toUpper parse_query)
			(regex "^\\s*EXPLAIN\\b" _) true
			_ false))
		/* EXPLAIN reports metadata, not just a reusable execution decision. Keep
		its table-wide refresh dependency without executing relational guards. */
		(planning_session "__memcp_queryplan_diagnostic_statistics" statistics_diagnostic)
		(if statistics_diagnostic
			(planning_session "__memcp_queryplan_diagnostic_guards" (newsession)) nil)
		(define access (newsession))
		(define compile_policy (sql_compile_table_policy compile_account_policy tx access statistics_diagnostic planning_session))
		(define raw_plan (with_session planning_session (lambda ()
			(sql_invoke_parse_fn parse_fn schema parse_query compile_policy planning_session tx))))
		/* Frontend producers install a pure declaration-to-syntax adapter.
		Apply it to every executable variant component before compilation;
		runtime handles still come from the explicit executing session/tx. */
		(define input_binding (planning_session "__memcp_queryplan_input_binding"))
		(define bind_input (lambda (expression)
			(if (nil? input_binding) expression (input_binding expression))))
		(define raw_plan (bind_input raw_plan))
		/* Parsing includes logical and physical planning. Never spend optimizer
		work or install a variant after its requesting context was cancelled. */
		(tx_check tx)
		(define plan (sql_queryplan_compile_formula tx
			(sql_queryplan_write_guard raw_plan access statistics_diagnostic schema parse_query parse_fn) (list (quote session) (quote tx) (quote resultrow) (quote resultfields) (quote __sql_runtime_policy) (quote __sql_runtime_inputs))))
		(tx_check tx)
		/* Diagnostics must refresh their captured estimates when table statistics
		change, but checking their cache must never execute candidate preparations. */
		(define guard (bind_input (if statistics_diagnostic
			(sql_queryplan_statistics_guard_from_session planning_session)
			(sql_queryplan_guard_from_session planning_session))))
		/* Compile each guard and preparation once. Both the dispatcher and its
		locked miss recheck call these procedures with the executing request;
		installing another variant must not compile old guards again. */
		(define preparations (if statistics_diagnostic '()
			(sql_queryplan_preparations_from_session planning_session)))
		(define eligibility (bind_input (sql_queryplan_guard_expression planning_session "semantic")))
		(define post_guard (if statistics_diagnostic guard
			(bind_input (sql_queryplan_guard_expression planning_session "cost"))))
		(define eligibility_formula (if (expression_equal? eligibility true) true
			(sql_queryplan_compile_formula tx (clone_optimizer_expression eligibility)
				(list (quote session) (quote tx) (quote resultrow) (quote resultfields) (quote __sql_runtime_policy) (quote __sql_runtime_inputs)))))
		(define guard_formula (sql_queryplan_compile_formula tx
			(clone_optimizer_expression post_guard) (list (quote session) (quote tx) (quote resultrow) (quote resultfields) (quote __sql_runtime_policy) (quote __sql_runtime_inputs))))
		(define preparation_formulas (map preparations (lambda (preparation)
			(list (car preparation) (sql_queryplan_compile_formula tx
				(bind_input (sql_queryplan_preparation_expr preparation)) (list (quote session) (quote tx) (quote resultrow) (quote resultfields) (quote __sql_runtime_policy) (quote __sql_runtime_inputs)))))))
		(list
			guard
			plan
			preparation_formulas
			(list
				(list (quote parameter_mode) parameter_mode)
				(list (quote source_eligibility) eligibility_formula)
				(list (quote post_guard) post_guard)
				(list (quote compile_ns) (- (nanotime) compile_started))
				(list (quote execution_cost) (planning_session "__memcp_queryplan_candidate_cost"))
				(list (quote work_profile) (planning_session "__memcp_queryplan_parameter_work"))
				(list (quote parameters) (merge_unique (list
					(query_expr_session_reads raw_plan)
					(query_expr_session_reads guard)))))
			guard_formula))))

(define sql_queryplan_preparation_expr (lambda (preparation)
	(match preparation '(decision_id producer metric_expr) (begin
		(define value_key (planner_queryplan_observation_value_key decision_id))
		(define metric_key (planner_queryplan_observation_metric_key decision_id))
		(define observation_session (symbol "__queryplan_observation_session"))
		(define prepared_value (symbol "__queryplan_prepared_value"))
		(list
			(list (quote lambda) (list observation_session)
				(list (quote if)
					(list (quote number?) (list observation_session metric_key))
					true
					(list (quote !begin)
						(list (quote tx_check) (quote tx))
						(list
							(list (quote lambda) (list prepared_value)
								(list (quote !begin)
									(list observation_session value_key prepared_value)
									(list observation_session metric_key
										(list
											(list (quote lambda) (list (symbol "__queryplan_observed_value")) metric_expr)
											prepared_value))
									true))
							(sql_queryplan_runtime_guard_expr producer nil))
						(list (quote tx_check) (quote tx))
						true)))
			(planner_queryplan_observation_session_expr))))))

/* Walk variants in priority order. A cheap guarded variant can return before
an older expensive observation is prepared. Once a variant needs an
observation, prepare each physical decision at most once and then evaluate its
otherwise side-effect-free guard. */


(define sql_queryplan_formula_dispatch (lambda (variants prepared_catalog miss_expr)
	(match variants
		(cons variant rest) (begin
			(define eligibility (sql_queryplan_eligibility_kernel variant))
			(define unconditional (expression_equal? eligibility true))
			/* A conditional source arm may be skipped. Only guaranteed preparations
			can cover later arms; other wrappers use the existing observation sentinel. */
			(define new_preparations (filter (nth variant 2) (lambda (preparation)
				(if (prepared_catalog (car preparation)) false
					(begin (if unconditional (prepared_catalog (car preparation) true) nil) true)))))
			(define tail_expr (sql_queryplan_formula_dispatch rest prepared_catalog miss_expr))
			(define operands (lambda () (list (quote list) (quote session) (quote tx) (quote resultrow)
				(quote resultfields) (quote __sql_runtime_policy) (quote __sql_runtime_inputs))))
			(define bound_plan (if (sql_parameter_generic? variant)
				(list (quote apply) sql_parameter_execute
					(list (quote list) (list (quote quote) (nth variant 3)) (cadr variant)
						(quote session) (quote tx) (quote resultrow) (quote resultfields)
						(quote __sql_runtime_policy) (quote __sql_runtime_inputs)))
				(list (quote apply) (cadr variant) (operands))))
			(define post_guard (if (expression_equal? (car variant) true) true
				(list (quote apply) (nth variant 4) (operands))))
			(define prepared_guard (if (empty_list? new_preparations) post_guard
				(cons (quote !begin) (merge (list
					(map new_preparations (lambda (preparation) (list (quote apply) (cadr preparation) (operands))))
					(list post_guard))))))
			(define admitted (if unconditional prepared_guard
				(list (quote and) (list (quote apply) eligibility (operands)) prepared_guard)))
			(if (expression_equal? admitted true) bound_plan
				(list (quote if) admitted bound_plan tail_expr)))
		_ miss_expr)))

(define sql_queryplan_miss_expr (lambda (queryplan_cache cache_key entry parse_fn schema parse_query)
	/* The miss arm invokes the Scheme compiler, not query work. Keep that cold
	boundary behind apply so optimizing the hot dispatcher cannot specialize and
	re-optimize the compiler procedure against cache/session literal arguments. */
	(list (quote apply)
		(quote sql_queryplan_variant_miss)
		(cons (quote list) (list
			queryplan_cache cache_key entry
			(if (list? parse_fn) (list (quote quote) parse_fn) parse_fn)
			schema parse_query (quote __sql_runtime_policy)
			(quote session) (quote tx) (quote resultrow) (quote resultfields) (quote __sql_runtime_inputs))))))

/* Reuse the frontend's existing native map placement rule. The returned
bounded tuple keeps the map and its compile-owner decision from ONE native
predicate read; no private Tx is captured in shared routing metadata. */
(define sql_queryplan_cache_selection (lambda (owner_context tx)
	(begin
		(define query_local (tx_requires_query_local_cache tx))
		(list (if query_local
			(tx_get_or_compute_resource tx (concat "sql-query-plans:" (nth owner_context 2))
				(lambda () (newcachemap)))
			(cadr owner_context)) query_local))))

/* Called only after the actual invocation selects a different existing map.
No old-entry guards, preparers, locks or metadata have run at this boundary. */


(define sql_queryplan_execute_owned_cache (lambda (owner_context cache_key parse_fn schema parse_query policy session tx resultrow resultfields runtime_inputs)
	(begin
		(tx_check tx)
		(define selected (sql_queryplan_cache_selection owner_context tx))
		(define target_cache (car selected))
		(define existing (target_cache cache_key))
		(define cached (if (nil? existing)
			(target_cache cache_key tx (lambda ()
				(sql_queryplan_new_entry target_cache cache_key parse_fn schema parse_query
					policy session tx nil owner_context))) existing))
		(define formula (if (list? cached) (cadr cached) cached))
		(formula session tx resultrow resultfields policy runtime_inputs))))

(define sql_queryplan_formula (lambda (queryplan_cache cache_key entry parse_fn schema parse_query variants)
	(begin
		(define miss_expr (sql_queryplan_miss_expr
			queryplan_cache cache_key entry parse_fn schema parse_query))
		(define dispatch (sql_queryplan_formula_dispatch variants
			(make_structural_catalog (quote ast)) miss_expr))
		(define owner_context (entry "cache_owner"))
		(if (nil? owner_context) dispatch
			(list (quote if)
				(list (quote identical?)
					(list (quote car) (list (quote sql_queryplan_cache_selection)
						(list (quote quote) owner_context) (quote tx))) queryplan_cache)
				dispatch
				(list (quote apply) (quote sql_queryplan_execute_owned_cache)
					(cons (quote list) (list (list (quote quote) owner_context) cache_key
						(if (list? parse_fn) (list (quote quote) parse_fn) parse_fn)
						schema parse_query (quote __sql_runtime_policy)
						(quote session) (quote tx) (quote resultrow) (quote resultfields)
						(quote __sql_runtime_inputs)))))))))

(define sql_queryplan_install_variants (lambda (queryplan_cache cache_key entry parse_fn schema parse_query variants tx)
	(begin
		(define recent_variants (sql_queryplan_recent_variants variants))
		(entry "variants" recent_variants)
		(entry "formula" (sql_queryplan_compile_formula tx
			(sql_queryplan_formula queryplan_cache cache_key entry parse_fn schema parse_query recent_variants) (list (quote session) (quote tx) (quote resultrow) (quote resultfields) (quote __sql_runtime_policy) (quote __sql_runtime_inputs))))
		(entry "formula"))))

(define sql_queryplan_new_entry (lambda (queryplan_cache cache_key parse_fn schema parse_query policy source_session tx initial_variant owner_context)
	(begin
		(define entry (newsession))
		(entry "compile_lock" (mutex))
		(entry "cache_owner" owner_context)
		(define formula (sql_queryplan_install_variants queryplan_cache cache_key entry parse_fn schema parse_query
			(list (if (nil? initial_variant) (sql_compile_queryplan_variant parse_fn schema parse_query policy source_session tx "specialized") initial_variant)) tx))
		(list entry formula))))

(define sql_queryplan_matching_variant (lambda (variants session tx resultrow resultfields policy runtime_inputs)
	(match variants
		(cons variant rest) (begin
			(define eligibility (sql_queryplan_eligibility_kernel variant))
			(if (and (if (expression_equal? eligibility true) true
				(eligibility session tx resultrow resultfields policy runtime_inputs))
				(begin
					(map (nth variant 2) (lambda (preparation)
						((cadr preparation) session tx resultrow resultfields policy runtime_inputs)))
					((nth variant 4) session tx resultrow resultfields policy runtime_inputs)))
				variant (sql_queryplan_matching_variant rest session tx resultrow resultfields policy runtime_inputs)))
		_ nil)))

/* Called only by the final else branch of a cached plan. Recheck after taking
the entry lock because another request may already have installed a matching
variant. New variants are prepended so the most recent statistics regime wins
the common guard-dispatch path. */
(define sql_queryplan_variant_miss (lambda (queryplan_cache cache_key entry parse_fn schema parse_query policy session tx resultrow resultfields runtime_inputs)
	(begin
		(tx_check tx)
		(define owner_context (entry "cache_owner"))
		(if (if (nil? owner_context) false
			(not (identical? (car (sql_queryplan_cache_selection owner_context tx)) queryplan_cache)))
			(sql_queryplan_execute_owned_cache owner_context cache_key parse_fn schema parse_query policy
				session tx resultrow resultfields runtime_inputs)
			(begin
				(define chosen_variant ((entry "compile_lock") tx (lambda ()
					(if (if (nil? owner_context) false
						(not (identical? (car (sql_queryplan_cache_selection owner_context tx)) queryplan_cache))) nil
						(begin
							(define current_variants (entry "variants"))
							(define matching (sql_queryplan_matching_variant current_variants
								session tx resultrow resultfields policy runtime_inputs))
							/* Return the chosen variant directly. Re-entering entry.formula would
							re-evaluate the guard which just missed and can recurse indefinitely;
							another request's freshly installed matching variant is already safe to
							execute under the current explicit request arguments. */
							(if (not (nil? matching))
								matching
								(begin
									(define specialized (sql_compile_queryplan_variant parse_fn schema parse_query policy session tx "specialized"))
									(define variant (sql_parameter_choose_candidate specialized entry current_variants
										parse_fn schema parse_query policy session tx))
									/* Matching returns an attested variant. A fresh candidate must
									attest its actual current source once before publication/effects. */
									(define eligibility (sql_queryplan_eligibility_kernel variant))
									(if (or (expression_equal? eligibility true)
										(eligibility session tx resultrow resultfields policy runtime_inputs)) true
										(error "query plan source changed during compilation"))
									(define formula (sql_queryplan_install_variants queryplan_cache cache_key entry parse_fn schema parse_query
										(cons variant current_variants) tx))
									(queryplan_cache cache_key (list entry formula))
									variant)))))))
				(if (or (nil? chosen_variant) (if (nil? owner_context) false
					(not (identical? (car (sql_queryplan_cache_selection owner_context tx)) queryplan_cache))))
					(sql_queryplan_execute_owned_cache owner_context cache_key parse_fn schema parse_query policy
						session tx resultrow resultfields runtime_inputs)
					(begin
						(map (nth chosen_variant 2) (lambda (preparation)
							((cadr preparation) session tx resultrow resultfields policy runtime_inputs)))
						(if (sql_parameter_generic? chosen_variant)
							(sql_parameter_execute (nth chosen_variant 3) (cadr chosen_variant) session tx resultrow resultfields policy runtime_inputs)
							((cadr chosen_variant) session tx resultrow resultfields policy runtime_inputs)))))))))

/* cached_parse: wraps SELECT planning with a lazy polymorphic Scheme plan
cache. DDL, DML and transaction-control formulas retain the original exact
cache path because their AST may intentionally operate on session state.
cache_key = principal:schema:view-generation:hash(query-shape), retaining policy
isolation while sharing safe SELECT plans across literal variants. Each entry
is a compiled callable whose dispatcher contains guarded specialized plans and
one compile-miss arm.
On parse error the result is not cached. */
/* Frontends defer the system.user lookup until a cache producer actually
runs. A warm plan already owns its compiled policy and must not rescan the
user table merely to discard a newly constructed policy closure. */
/* Deferred policies are compile inputs, not cached account/session decisions.
Resolve them from the executing facts only at an actual compile, before the
existing access collector. Entries retain the unresolved immutable producer. */
(define sql_policy_spec_resolve (lambda (policy_spec source_session tx)
	(if (list? policy_spec)
		(match policy_spec
			((symbol sql-policy-for) username) (if (string? username) (sql_policy username) (error "invalid SQL policy account"))
			((symbol sql-policy-for) username principal) (sql_policy (list username principal))
			((symbol sql-compile-policy) constructor) (constructor source_session tx)
			_ (error "invalid SQL policy specification")) policy_spec)))

(define sql_queryplan_cache_key (lambda (username schema query shape_hash literal_contracts)
	(concat username ":" schema ":" shape_hash
		(if (nil? literal_contracts) ""
			(concat ":sql-literal-contracts:" (json_encode literal_contracts))))))

(define sql_runtime_policy (lambda (policy_spec source_session tx)
	(begin (define current (once (lambda () (sql_policy_spec_resolve policy_spec source_session tx))))
		(lambda (database name write) (begin (define policy (current))
			(if policy (policy database name write) true))))))

(define sql_queryplan_bind_policy (lambda (formula policy)
	(lambda (session tx resultrow resultfields runtime_inputs)
		(formula session tx resultrow resultfields (sql_runtime_policy policy session tx) runtime_inputs))))

(define cached_parse (lambda (queryplan_cache cache_domain parse_fn schema query policy username session parameterize_literals tx)
	(begin
		/* The explicit producer namespace owns this native Original's map.
		It is placement data, never a SQL entry-key or parser/type heuristic. */
		(define owner_context (list (quote physical-dispatch-owner) queryplan_cache cache_domain))
		(define cache_selection (sql_queryplan_cache_selection owner_context tx))
		(define queryplan_cache (car cache_selection))
		/* Relation policy, cached declaration guards and native accesses own
		definition reads. Transaction recovery itself must not acquire a catalog:
		ROLLBACK still works after a peer published incompatible declarations. */
		(define explain_query (match (toUpper query)
			(regex "^\\s*EXPLAIN\\b" _) true
			_ false))
		/* The immutable authenticated principal is a declared identity contract.
		It is never the executing request or a callback in the reusable entry. */
		(define builtin_policy (and (list? policy) (equal? (car policy) (quote sql-policy-for))))
		(define actor (if builtin_policy (sql_session_actor session (cadr policy)
			(if (equal? (count policy) 3) (nth policy 2) nil)) nil))
		(if (and (not (nil? actor)) (not (equal? username (car actor))))
			(error "access denied: authenticated login identity changed") true)
		(define policy (if builtin_policy (list (quote sql-policy-for) (car actor) (cadr actor)) policy))
		(define cache_principal (if actor (json_encode actor) username))
		(define cached_shape (if (and parameterize_literals (not explain_query)) (sql_literal_shape_cache query) nil))
		(define parameterized (if cached_shape (sql_parameterized_shape_result cached_shape)
			(begin
				(define exact_shape (list query '() (fnv_hash query) nil))
				/* An exact-only statement already occupies its query-cache entry.
				Reuse that lexical decision without retaining a second cache entry or
				repeating SQL tokenization. Normal policy and plan guards still run. */
				(if (or explain_query (not parameterize_literals)
					(queryplan_cache (sql_queryplan_cache_key cache_principal schema query (nth exact_shape 2) nil)))
					exact_shape (sql_parameterize_select_literals query true)))))
		(match parameterized '(parse_query bindings shape_hash literal_contracts) (begin
			(define cache_key (sql_queryplan_cache_key cache_principal schema parse_query shape_hash literal_contracts))
			(define compile_diagnostic (and explain_query (match (toUpper parse_query)
				(regex "^\\s*EXPLAIN\\s+COMPILE\\b" _) true
				_ false)))
			(if (not (equal? bindings '()))
				(reduce (produceN (count bindings)) (lambda (_ idx)
					(session (concat "v" (string (+ idx 1))) (nth bindings idx))) nil)
				nil)
			/* Compile diagnostics measure true misses and must not turn their own
			previous result into a cache hit. The inspected query is never run. */
			/* A hit needs only the retained dispatcher. Construct miss producers
			after this lookup; the getter still serializes concurrent misses. */
			(define cached_entry (if compile_diagnostic nil (queryplan_cache cache_key)))
			(define formula (if (not (nil? cached_entry))
				/* Guarded entries retain (entry dispatcher); exact entries are
				compiled procedures. Their dispatchers still evaluate every guard. */
				(if (list? cached_entry) (cadr cached_entry) cached_entry)
				(begin
					/* The frontend lexer owns literal SQL declarations. Carry its
					pure contract in the existing parser envelope before planning. */
					(define parse_fn (if (list? parse_fn)
						(list (car parse_fn) (set_assoc (if (> (count parse_fn) 1) (cadr parse_fn) '())
							"literal_parameters" (if (nil? literal_contracts) nil (list parse_query literal_contracts)))) parse_fn))
					/* Only SELECT owns adaptive read-plan guards. Ordinary exact
					misses do not need another lexical pass. Classify the statement
					only when its text can enter the adaptive path; the token pass
					still prevents comments and CREATE TRIGGER bodies from changing
					the statement's kind. EXPLAIN retains diagnostic dependencies. */
					(define guarded_query (or explain_query (match (toUpper parse_query)
						(regex "\\b(?:LIKE|MATCH|JOIN|EXISTS|IN)\\b|\\(\\s*SELECT\\b" _) (begin
							(define tokens (sql_parameter_tokens parse_query))
							(define first_token (sql_parameter_next_significant_index tokens 0))
							(if (< first_token (count tokens))
								(equal?? (nth tokens first_token) "SELECT") false))
						_ false)))
					(if (or compile_diagnostic (not guarded_query))
						/* All relation-bearing plans retain their definition dependencies.
						Scalar plans with no dependencies remain direct procedures. */
						(begin
							(define exact_compile (lambda (compile_tx) (begin
								(define original_policy policy)
								(define variant (sql_compile_queryplan_variant parse_fn schema parse_query original_policy session compile_tx "specialized"))
								(if (and (expression_equal? (car variant) true) (empty_list? (nth variant 2)))
									(cadr variant)
									(sql_queryplan_new_entry queryplan_cache cache_key parse_fn schema parse_query original_policy session compile_tx variant owner_context)))))
							(define compiled (if compile_diagnostic (exact_compile tx)
								(queryplan_cache cache_key tx (lambda () (exact_compile tx)))))
							(if (list? compiled) (cadr compiled) compiled))
						(begin
							(define cached_entry (queryplan_cache cache_key tx
								(lambda () (sql_queryplan_new_entry queryplan_cache cache_key parse_fn schema parse_query
									policy session tx nil owner_context))))
							(cadr cached_entry))))))
			(sql_queryplan_bind_policy formula policy))))))

/* SQL owns named-savepoint policy; storage supplies opaque snapshots of the
actual transaction, including native remote participants. Newest names come
first, so rollback keeps its target and every earlier savepoint. */
(define sql_transaction_begin (lambda (session tx acid)
	(begin
		(if acid (tx_begin_acid session tx) (tx_begin session tx))
		(session "__sql_savepoints" '()) true)))

(define sql_transaction_end (lambda (session commit)
	(begin
		(if commit (tx_commit session) (tx_rollback session))
		(session "__sql_savepoints" '()) true)))

(define sql_savepoint_tail (lambda (saved name)
	(match saved
		(cons entry tail) (if (equal? (car entry) name) saved (sql_savepoint_tail tail name))
		_ (error (concat "savepoint does not exist: " name)))))

(define sql_savepoint (lambda (session tx name)
	(if (nil? (session "transaction")) true
		(begin
			(session "__sql_savepoints" (cons (list name (tx_savepoint tx))
				(filter (coalesceNil (session "__sql_savepoints") '())
					(lambda (entry) (not (equal? (car entry) name))))))
			true))))

(define sql_rollback_to_savepoint (lambda (session tx name)
	(begin
		(define kept (sql_savepoint_tail (coalesceNil (session "__sql_savepoints") '()) name))
		(tx_rollback_to_savepoint tx (cadr (car kept)))
		(session "__sql_savepoints" kept) true)))

(define sql_release_savepoint (lambda (session name)
	(begin
		(define saved (coalesceNil (session "__sql_savepoints") '()))
		(sql_savepoint_tail saved name)
		(session "__sql_savepoints" (filter saved (lambda (entry) (not (equal? (car entry) name)))))
		true)))

/* Frontends supply parsed recovery admission to the generic request executor. */
(define sql_with_statement (lambda (session state sequence text body)
	(with_query_request session state sequence text "cursor-stability" (lambda (statement)
		(statement text (sql_recovery_statement? text) body)))))

(define sql_execute_formula (lambda (session tx formula resultrow resultfields runtime_inputs)
	(formula session tx resultrow resultfields runtime_inputs)))

/* helper: build a policy function for table-level access checks
usage: create a policy by (set policy (sql_policy "username")),
then you can query the policy by
(policy "database" "tablename" false) for read
(policy "database" "tablename" true) for write
(policy "system" true true) to check for admin access like CREATE DATABASE, CREATE USER, DROP DATABASE, SHUTDOWN and so on
if everything is fine, the function call will do nothing.
if the user is not allowed to access this property, the function will throw an error and the query is aborted before it has run
*/
(define sql_private_relation? (lambda (name)
	(and (string? name) (regexp_test name "^\\.[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}#|^\\.##"))))
(define sql_policy (lambda (username) (begin
	(define actor (sql_authority_actor username))
	(close_procedure ((lambda (sql_database_create_request? sql_database_create_actor sql_private_relation? sql_require_authority)
		(lambda (schema tblname write)
			(if (sql_database_create_request? tblname)
				(sql_database_create_actor actor schema (cadr tblname))
				(sql_private_relation? tblname) (error "access denied to private SQL relation")
				(equal?? schema "information_schema") true
				(sql_require_authority actor schema nil "DATABASE ACCESS" nil))))
		sql_database_create_request? sql_database_create_actor sql_private_relation? sql_require_authority)))))

/* create user tables */
(print "Initializing SQL frontend")
(if (has? (show) "system") true (begin
	(print "creating database system")
	(createdatabase "system")
))
(if (has? (show "system") "user") true (begin
	(print "creating table system.user")
	((lambda (tx) (eval (sql_queryplan_bind_tx_calls (parse_sql "system" "CREATE TABLE `user`(username text, password text, admin boolean DEFAULT FALSE) ENGINE=SAFE" (lambda (schema tblname write) true))))) nil)
	(insert (table "system" false "user" false nil) '("username" "password" "admin") '('("root" (password (arg "root-password" "admin")) true)))
))

/* migration: older instances may miss the admin column; add it and mark all existing users as admin */
(try (lambda () (begin
	(if (has? (show "system") "user") (begin
		(if (has? (map (show "system" "user") (lambda (col) (get_assoc col "Field"))) "admin")
			true
			(begin
				(createcolumn (table "system" false "user" false nil) "admin" "boolean" '() '())
				(scan nil (table "system" false "user" false nil) '(369435906932736) '() '() (lambda () true) '("$update") (lambda (acc $update) (begin ($update '("admin" true)) acc)))
			)
		)
	) true)
)) (lambda (e) true))

/* migration: drop legacy id column that caused NOT NULL errors on CREATE USER */
(try (lambda () (begin
	(if (has? (show "system") "user") (begin
		(if (has? (map (show "system" "user") (lambda (col) (get_assoc col "Field"))) "id")
			(migratedropcolumn (table "system" false "user" false nil) "id")
			true)
	) true)
)) (lambda (e) true))

/* migration: ensure root always has admin=true */
(try (lambda () (begin
	(if (has? (show "system") "user")
		(scan nil (table "system" false "user" false nil) (list 369436175368192 (scan_boundary "equal" "username" 0 0 true true "" false)) '("root") '() (lambda () true) '("$update") (lambda (acc $update) (begin ($update '("admin" true)) acc)))
		true)
)) (lambda (e) true))

/* error query log table */
(if (not (has? (show "system_statistic") "errors")) (begin
	(print "creating table system_statistic.errors")
	((lambda (tx) (eval (sql_queryplan_bind_tx_calls (parse_sql "system_statistic" "CREATE TABLE errors(datetime text, database text, user text, query text, error text) ENGINE=SLOPPY" (lambda (schema tblname write) true))))) nil)
))

/* Adaptive cache telemetry has one process bootstrap declaration. Query
execution may already retain this database's definition read while deciding
whether a shared cache has paid for itself; it must only update its rows. */
(createtable "system_statistic" "group_cache_candidates"
	(list
		(list "unique" "PRIMARY" (list "canonical_name"))
		(list "column" "canonical_name" "text" (list) (list))
		(list "column" "accumulated_ns" "int" (list) (list)))
	(list "engine" "sloppy") true)

/* global counter incremented on each logged error — used by dashboard WebSocket to trigger refresh */
(set error_log_counter (newsession))
(error_log_counter "count" 0)

/* error_log: insert a failed query into system_statistic.errors (no-op when ErrorQueryLog is off)
errmsg — error message (required)
db     — database name (pass "" when unknown)
usr    — username (pass "" when unknown)
qry    — query text (pass "" when unknown) */
(define error_log (lambda (errmsg db usr qry) (begin
	/* always print to stdout for system logs */
	(print (if (equal? db "") "" (concat "[" db "] ")) errmsg)
	/* always count errors regardless of ErrorQueryLog setting */
	(error_log_counter "count" (+ (error_log_counter "count") 1))
	(if (settings "ErrorQueryLog") (begin
		(try (lambda () (begin
			(insert (table "system_statistic" false "errors" false nil)
				'("datetime" "database" "user" "query" "error")
				(list (list (now) db usr qry (concat errmsg))))
			/* trimming moved to 15-minute cron in dashboard.scm */
		)) (lambda (e) true)) /* silently ignore logging errors to avoid infinite recursion */
	) true)
)))

/* print log table */
(if (not (has? (show "system_statistic") "logs")) (begin
	(print "creating table system_statistic.logs")
	((lambda (tx) (eval (sql_queryplan_bind_tx_calls (parse_sql "system_statistic" "CREATE TABLE logs(datetime text, message text) ENGINE=SLOPPY" (lambda (schema tblname write) true))))) nil)
))

/* access control: which user can access which database */
(if (has? (show "system") "access") true (begin
	(print "creating table system.access")
	((lambda (tx) (eval (sql_queryplan_bind_tx_calls (parse_sql "system" "CREATE TABLE `access`(username text, database text) ENGINE=SAFE" (lambda (schema tblname write) true))))) nil)
))

/* Logical SQL views. Both the original SELECT and neutral parser IR are kept;
the latter is expanded before logical planning and never materialized. */
(if (has? (show "system") "views") true (begin
	(print "creating table system.views")
	((lambda (tx) (eval (sql_queryplan_bind_tx_calls (parse_sql "system" "CREATE TABLE `views`(`database` text, `name` text, `dialect` text, `sql` text, `ir` text) ENGINE=SAFE" (lambda (schema tblname write) true))))) nil)
))



/* Bootstrap owns these fixed catalog constraints. Do not suppress failures:
without them repeated grants create duplicate accounts and ambiguous authentication. */
(sql_initialize_display_registry)

(sql_initialize_view_definition_columns)

(sql_adopt_view_definition_ids)

(init_sql_catalog_keys)

(import "sql-accounts.scm")

/* http hook for handling SQL */
(import "sql-permissions.scm")

(sql_initialize_permission_declarations)

(define http_handler (begin
	(set old_handler http_handler)
	(define handle_query (lambda (req res schema query) (begin (define account (sql_authenticate_account (req "username") (req "password"))) (if account (begin (try (lambda () (time (begin ((res "header") "Content-Type" "text/event-stream; charset=utf-8") (define resultrow (res "jsonl")) (define session (sql_bind_http_session req account)) (define session_state (req "__session_state")) (define query_seq (req "__query_seq")) (session "username" (account "username")) (session "schema" schema) (sql_http_query_parameters req session) (set resultrow_called false) (set original_resultrow resultrow) (define resultrow (lambda (row) (begin (set resultrow_called true) (original_resultrow row)))) (set query_result (sql_with_statement session session_state query_seq query (lambda (tx) (begin (define formula (cached_parse sql_queryplan_cache "sql" (list parse_sql) schema query (list (quote sql-policy-for) (req "username")) (req "username") session true tx)) (sql_execute_formula session tx formula resultrow (lambda (_fields) true) (list)))))) (if (and (not resultrow_called) (number? query_result)) (begin (original_resultrow (list "affected_rows" query_result))))) query)) (lambda (e) (begin (error_log (concat e) schema (req "username") query) ((res "header") "Content-Type" "text/plain") ((res "status") 500) ((res "print") "SQL Error: " e))))) (begin ((res "header") "Content-Type" "text/plain") ((res "header") "WWW-Authenticate" "Basic realm=\"authorization required\"") ((res "status") 401) ((res "print") "Unauthorized"))))))
	(define handle_query_postgres (lambda (req res schema query) (begin (define account (sql_authenticate_account (req "username") (req "password"))) (if account (begin (try (lambda () (time (begin ((res "header") "Content-Type" "text/plain; charset=utf-8") (define resultrow (res "jsonl")) (define session (sql_bind_http_session req account)) (define session_state (req "__session_state")) (define query_seq (req "__query_seq")) (session "username" (account "username")) (session "schema" schema) (set resultrow_called false) (set original_resultrow resultrow) (define resultrow (lambda (row) (begin (set resultrow_called true) (original_resultrow row)))) (define handled (match query (regex "SELECT\\s+c\\.relname\\s+as\\s+tblname\\s+FROM\\s+pg_catalog\\.pg_class" _) (begin (map (show schema) (lambda (tbl) (resultrow (list "tblname" tbl)))) true) (regex "FROM\\s+pg_attribute" _) (match query (regex "c\\.relname\\s*=\\s*'([^']+)'" _ tbl) (begin (map (show schema tbl) (lambda (line) (resultrow line))) true) true) (regex "FROM\\s+pg_indexes" _) true (regex "FROM\\s+pg_constraint" _) true false)) (define query_result (sql_with_statement session session_state query_seq query (lambda (tx) (if handled nil (begin (sql_http_query_parameters req session) (define formula (cached_parse psql_queryplan_cache "psql" (list parse_psql) schema query (list (quote sql-policy-for) (req "username")) (req "username") session false tx)) (sql_execute_formula session tx formula resultrow (lambda (_fields) true) '())))))) (define command_tag (psql_command_tag query_result)) (if command_tag (original_resultrow (list "command_tag" command_tag)) (and (not resultrow_called) (number? query_result)) (original_resultrow (list "affected_rows" query_result)))) query)) (lambda (e) (begin (error_log (concat e) schema (req "username") query) ((res "header") "Content-Type" "text/plain; charset=utf-8") ((res "status") 500) ((res "print") "SQL Error: " e))))) (begin ((res "header") "Content-Type" "text/plain; charset=utf-8") ((res "header") "WWW-Authenticate" "Basic realm=\"authorization required\"") ((res "status") 401) ((res "print") "Unauthorized"))))))
	/* handler for raw Scheme code execution (global, no schema) */
	(define handle_scm (lambda (req res code) (begin (define account (sql_authenticate_account (req "username") (req "password"))) (if (if account (account "admin") false) (begin (try (lambda () (begin ((res "header") "Content-Type" "application/json") (define session (sql_bind_http_session req account)) (session "username" (account "username")) (session "schema" "") (set result (eval (scheme code))) ((res "print") (json_encode result)))) (lambda (e) (begin (error_log (concat e) "" (req "username") code) ((res "header") "Content-Type" "text/plain") ((res "status") 500) ((res "print") "SCM Error: " e))))) (begin ((res "header") "Content-Type" "text/plain") ((res "header") "WWW-Authenticate" "Basic realm=\"authorization required\"") ((res "status") 401) ((res "print") "Unauthorized (admin required)"))))))
	old_handler old_handler /* workaround for optimizer bug */
	(lambda (req res) (begin
		/* hooked our additional paths to it */
		(match (req "path")
			/* Scheme code execution endpoint (global, admin only) */
			"/scm" (begin
				(set code ((req "body")))
				(handle_scm req res code)
			)
			(regex "^/sql/([^/]+)$" url schema) (begin
				(set query ((req "body")))
				/* tolerate an optional trailing ';' - must be at end of string */
				(set query (match query (regex "^((?s:.*));\\s*$" _ body) body query))
				(handle_query req res schema query)
			)
			(regex "^/sql/([^/]+)/(.*)$" url schema query_un) (begin
				(set query (urldecode query_un))
				/* tolerate an optional trailing ';' - must be at end of string */
				(set query (match query (regex "^((?s:.*));\\s*$" _ body) body query))
				(handle_query req res schema query)
			)
			(regex "^/psql/([^/]+)$" url schema) (begin
				(set query ((req "body")))
				/* tolerate an optional trailing ';' - must be at end of string */
				(set query (match query (regex "^((?s:.*));\\s*$" _ body) body query))
				(handle_query_postgres req res schema query)
			)
			(regex "^/psql/([^/]+)/(.*)$" url schema query_un) (begin
				(set query (urldecode query_un))
				/* tolerate an optional trailing ';' - must be at end of string */
				(set query (match query (regex "^((?s:.*));\\s*$" _ body) body query))
				(handle_query_postgres req res schema query)
			)
			/* default */
			(old_handler req res))
	))
))

/* register SQL frontends in service registry */
(service_registry "SQL Frontend" (list (arg "api-port" (env "PORT" "4321")) "/sql/[database]" "POST, NDJSON"))
(service_registry "PSQL Frontend" (list (arg "api-port" (env "PORT" "4321")) "/psql/[database]" "POST, NDJSON"))
(service_registry "SCM Frontend" (list (arg "api-port" (env "PORT" "4321")) "/scm" "POST, JSON"))

/* shared callbacks for mysql protocol (TCP and Unix socket) */
(set mysql_auth (lambda (username_)
	(scan_lookup nil (table "system" false "user" false nil) (list 372734710317056 (scan_boundary "equal" "username" 0 0 true true "" false) "password") (list username_))))
(set mysql_schema (lambda (username schema) (or (equal?? schema "information_schema") (list? (show schema)))))

/* Top-level so the interpreter compiles this body once instead of rebuilding a
large lambda Proc (and re-walking it via procCanUseNumberedOnly) on every
statement inside the per-query transaction callback. */
(define mysql_run_sql_statement (lambda (tx schema sql session resultrow resultfields_sql) (begin (define sql_parse_input (strtrim sql)) (define sql_parse_input_len (strlen sql_parse_input)) (if (and (> sql_parse_input_len 0) (equal? (substr sql_parse_input (- sql_parse_input_len 1) 1) ";")) (set sql_parse_input (substr sql_parse_input 0 (- sql_parse_input_len 1))) nil) (define mysql_username (coalesce (session "username") "root")) (define formula (if (equal? (session "syntax") "postgresql") (cached_parse psql_queryplan_cache "psql" (list parse_psql) schema sql_parse_input (list (quote sql-policy-for) mysql_username) mysql_username session false tx) (cached_parse sql_queryplan_cache "sql" (list parse_sql) schema sql_parse_input (list (quote sql-policy-for) mysql_username) mysql_username session true tx))) (define result (sql_execute_formula session tx formula resultrow resultfields_sql '())) (if (and (equal? (session "syntax") "postgresql") (psql_command_tag result)) 0 result))))

(set mysql_handler (lambda (schema sql resultrow_sql resultfields_sql session session_state query_seq) (begin
	(session "schema" schema)
	(define resultrow resultrow_sql)
	(try (lambda () (begin
		(if (equal? (session "syntax") "scheme") (begin
			/* Recheck the authenticated user's current privilege for every Scheme
			statement, including sessions switched before an admin revocation. */
			(if (not (scan_lookup nil (table "system" false "user" false nil)
				(list 372734710317056 (scan_boundary "equal" "username" 0 0 true true "" false) "admin")
				(list (session "username"))))
				(error "Scheme execution requires administrator privileges"))
			(set print (lambda args (resultrow '("result" (concat args)))))
			(resultrow '("result" (eval (scheme sql))))
		) (time (sql_with_statement session session_state query_seq sql
				(lambda (tx) (mysql_run_sql_statement tx schema sql session resultrow resultfields_sql))) sql))
	)) (lambda (e) (begin
			(error_log (concat e) schema (coalesce (session "username") "root") sql)
			(error e) /* re-throw so MySQL protocol sends proper error packet */
	)))
)))

/* dedicated mysql protocol listening at specified port */
(try (lambda () (begin
	(if (not (arg "disable-mysql" false)) (begin
		(set port (arg "mysql-port" (env "MYSQL_PORT" "3307")))
		(mysql port mysql_auth mysql_schema mysql_handler)
		(if (not (nil? service_registry)) (service_registry "MySQL Protocol" (list port "" "MySQL Wire Protocol")))
		(print "MySQL server listening on port " port " (connect with `mysql -P " port " -u root -p` using password '" (arg "root-password" "admin") "'), set with --mysql-port")
	)) ; close the if for disable-mysql
)) print)

/* dedicated mysql unix socket */
(try (lambda () (begin
	(set socketpath (arg "mysql-socket" (env "MYSQL_SOCKET" "/tmp/memcp.sock")))
	(if (not (equal? socketpath ""))
		(begin
			(mysql_socket socketpath mysql_auth mysql_schema mysql_handler)
			(if (not (nil? service_registry)) (service_registry "MySQL Socket" (list socketpath "" "MySQL Unix Socket")))
			(print "MySQL socket listening on " socketpath)
	))
)) print)

(import "tsql.scm")
