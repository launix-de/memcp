/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */
/* A UNION source owns its complete tuple and window before its parent can
project/filter/join it. The carrier is a physical lexical native relation;
logical UNION nodes and declaration facts contain no native identity. */
(define lower_native_union_carrier (lambda (source fill_condition consume)
	(begin
		(define relation (source_relation source))
		(define names (queryplan_result_titles relation))
		(if (equal? (count names) (count (merge_unique (list names)))) true
			(neumann_fail "build_queryplan" "derived UNION output names must be unambiguous"))
		(define columns (mapIndex names (lambda (index name)
			(begin
				(define info (sql_projection_info_at relation index '()))
				(list (quote list) "column" name "any" (quoted_runtime_list '())
					(list (quote list) "collate" (coalesceNil (sql_collation_name info) "bin")))))))
		(define scope (symbol (concat "__union_scope:" (source_alias source))))
		(define name (symbol (concat "__union_name:" (source_alias source))))
		(define table (symbol (concat "__union_table:" (source_alias source))))
		(define tx (physical_query_tx_symbol))
		(define row (quote __union_source_row))
		/* The scoped target belongs to this invocation. Delegated branches
		emit complete rows to the native stream callback. Keep the table and
		its mutation binding on the owner, outside the serialized producer. */
		(define sink (list 'lambda (list '__previous_insert row)
			(runtime_group_insert_expr table names
				(mapIndex names (lambda (index _name) (list 'nth row (+ (* index 2) 1))))
				'() (list 'lambda '() nil) '() tx)))
		(define fill (physical_mutation_producer (list table) (list "insert" '())
			(list 'stream_window_reduce 0 -1 sink 0
				(list 'lambda (list 'resultrow) (lower_union_block relation nil)) nil)))
		(define close (list (quote if) (list (quote nil?) tx)
			(list (quote close_relation_scope) scope) true))
		(define program (list (quote begin)
			(list 'define table (list 'new_relation_input tx (source_schema source) scope (cons 'list columns)))
			(list 'if fill_condition fill 0) (consume table)))
		(define outcome (quote __union_outcome))
		(list (list (quote lambda) (list name)
			(list (list (quote lambda) (list scope)
				(list (list (quote lambda) (list outcome)
					(list (quote begin) close
						(list (quote if) (list (quote car) outcome) (list (quote cadr) outcome)
							(list (quote error) (list (quote cadr) outcome)))))
					(list (quote try) (list (quote lambda) '() (list (quote list) true program))
						(list (quote lambda) (list (quote __union_failure))
							(list (quote list) false (quote __union_failure))))))
				(list (quote if) (list (quote nil?) tx)
					(list (quote new_relation_scope) (physical_query_session_symbol))
					(list (quote tx_get_or_compute_resource) tx name
						(list (quote lambda) '() (list (quote new_relation_scope) (physical_query_session_symbol)))))))
			(list (quote concat) ".union-source:" (list (quote uuid)))))))

(define physical_union_source_binding (lambda (source table)
	(source_with_relation source
		(make_local_relation_reference table (source_columns source)))))
(define physical_query_with_union_binding (lambda (block source table)
	(make_query_block (qb_schema block)
		(map (qb_sources block) (lambda (candidate)
			(if (equal? (source_alias candidate) (source_alias source))
				(physical_union_source_binding candidate table) candidate)))
		(qb_fields block) (qb_where block) (qb_group block) (qb_having block)
		(qb_order block) (qb_limit block) (qb_offset block) (qb_hidden block)
		(qb_stages block) (qb_facts block))))

/* Moving a required set carrier before row callbacks must not move volatile,
opaque or potentially failing scalar work ahead of its original invocation.
This small profile consists of declared columns, stable invocation values and
total comparisons. Every other producer retains its existing leaf boundary. */
(define union_source_total_scalar? (lambda (sources expression)
	(if (query_session_read? expression)
		(begin
			(define read (query_session_read_expr expression))
			(or (identical? (car read) relational_iteration_parameter)
				(string? (cadr read))))
		(logical_sql_null_literal? expression) true
		(match expression
			((symbol get_column) alias alias_ic column column_ic) (begin
				(define source (source_for_alias sources nil alias alias_ic))
				(define declaration (if (nil? source) nil
					(source_column_declaration source column column_ic)))
				(and (not (nil? declaration)) (not (declaration "Computed"))
					(not (equal? (sql_info_type (sql_expr_info sources expression)) "any"))))
			((symbol sql_type_expr) value _type _collation) (union_source_total_scalar? sources value)
			((symbol quote) datum) (logical_literal_value? datum)
			(cons head arguments) (and
				(reduce (list 'and 'or 'not not 'sql_not sql_not 'nil? nil?
					'equal? equal? 'equal?? equal?? '< < '<= <= '> > '>= >=)
					(lambda (known operator) (or known (expression_equal? head operator))) false)
				(reduce arguments (lambda (total argument)
					(and total (union_source_total_scalar? sources argument))) true))
			_ (logical_literal_value? expression)))))

/* Local binding exposes the existing semantic key to physical consumers.
Move only a complete exact lookup: coercing equality can match several
distinct text tuples and must retain the producer's existing plan boundary. */
(define union_source_exact_lookup? (lambda (block source) (begin
	(define columns (source_columns source))
	(define constraints (source_constraints source))
	(define sources (qb_sources block))
	(define default_alias (source_alias (car sources)))
	(define terms (split_and_terms (combine_where_terms (source_join_exprs sources)
		(coalesceNil (qb_where block) true))))
	(reduce (coalesceNil (constraints "Unique") '()) (lambda (proven key) (or proven (begin
		(define keys (key "Cols"))
		(and (not (empty_list? keys))
			(expression_equal? keys (queryplan_result_titles (source_relation source)))
			(reduce keys (lambda (complete column) (and complete
				(reduce terms (lambda (bound term) (or bound
					(and (unique_lookup_join_term? default_alias source column term)
						(mutation_lookup_binding_equivalent? sources (query_block_stage_catalog block)
							source columns column term nil
							(qassoc_get (qb_facts block) 'comparison-contracts '()))))) false))) true))))) false))))

(define union_source_invocation_preparable? (lambda (block source consumer_proof) (begin
	(define relation (source_relation source))
	(and (union_block? relation) (not (source_lateral? source))
		(equal? (canonical_union_mode (union_mode relation)) 'union_distinct)
		/* The ordinary window owner binds dynamic limits exactly once and
		owns the LIMIT 0 shortcut before any source work. */
		(or (nil? (qb_limit block))
			(and (number? (qb_limit block)) (not (equal? (qb_limit block) 0))))
		(correlation_source_pairs_admitted? block)
		(consumer_proof block source)
		(empty_list? (btw2025_relation_outer_column_refs relation (qb_sources block)))
		(query_result_reusable_using_stages? (query_block_stage_catalog block) relation)
		(empty_list? (union_order relation)) (nil? (union_limit relation)) (nil? (union_offset relation))
		(reduce (union_branches relation) (lambda (valid branch)
			(and valid (query_block? branch)
				/* Repeatability alone says nothing about errors hidden in a
				nested producer. Keep this profile on native data sources. */
				(reduce (qb_sources branch) (lambda (native input)
					(and native (source_is_native_table? input)
						(not (physical_helper_relation? (source_relation input))))) true)
				(empty_list? (qb_group branch)) (nil? (qb_having branch))
				(empty_list? (qb_stages branch)) (empty_list? (qb_hidden branch))
				(empty_list? (qb_order branch)) (nil? (qb_limit branch)) (nil? (qb_offset branch))
				(reduce (merge (list (projection_exprs (qb_fields branch))
					(list (coalesceNil (qb_where branch) true)) (source_join_exprs (qb_sources branch))))
					(lambda (total expression) (and total
						(union_source_total_scalar? (qb_sources branch) expression))) true))) true)))))

/* The selected join tree still owns traversal. Only the already required set
producer moves to this invocation's lexical preparation/lifetime boundary.
An empty selected native driver leaves an empty carrier for the ordinary
consumer, preserving empty global aggregates as well as zero-row mutations. */
(define lower_query_block_with_union_sources (lambda (block consume) (begin
	(define source (find (qb_sources block) (lambda (candidate)
		(union_source_invocation_preparable? block candidate union_source_exact_lookup?)) nil))
	(if (nil? source) (consume block)
		(lower_bound_union_source block source (lambda (bound)
			(lower_query_block_with_union_sources bound consume)))))))

(define lower_bound_union_source (lambda (block source consume) (begin
	(define driver (join_optimizer_source_by_alias (qb_sources block)
		(join_optimizer_tree_first_alias (query_block_join_plan block (qb_sources block)))))
	(define needed (if (and (not (nil? driver)) (source_is_native_table? driver))
		(compile_scan_plan 'scan_exists (physical_query_tx_symbol)
			(source_table_expr driver) '(list) (list 'lambda '() true)) true))
	(define needed (list 'and
		(list 'not (list 'equal? (coalesceNil (qb_limit block) -1) 0)) needed))
	/* Explicit invocation coordinates in assignments/conditions share the
	statement boundary too. Ordinary session reads outside this producer
	retain their existing evaluation semantics. */
	(define reads (merge_unique (list
		(query_expr_session_reads (source_relation source))
		(filter (query_expr_session_reads block) (lambda (read)
			(identical? (car read) relational_iteration_parameter))))))
	(bind_invocation_scalar_reads reads
		(lower_native_union_carrier source needed (lambda (table)
			(consume (physical_query_with_union_binding block source table))))
		(concat "__union_input:" (source_alias source) "_")))))
/* A strictly increasing integer coordinate proves that all complete tuples
are distinct. Record only that relation between the live parameters. The
ordinary set carrier remains available for every other binding. */
(define union_parameter_key? (lambda (branches planning)
	(if (nil? planning) false
		(or (not (equal? (planning "__memcp_queryplan_parameter_mode") "specialized"))
			(nil? (planning "__memcp_queryplan_guard_conditions"))) false
		(begin
			(define keys (map branches query_block_first_expr))
			(define positions (produceN (- (count keys) 1)))
			(define values (map keys (lambda (key)
				(match key ((symbol session) name) (planning name) _ key))))
			(if (and (reduce values (lambda (ok value) (and ok (int? value))) true)
				(reduce positions (lambda (ok i) (and ok (< (nth values i) (nth values (+ i 1))))) true))
				(begin
					(planner_record_guard_condition
						(cons 'and (merge (list (map keys (lambda (key) (list 'int? key)))
							(map positions (lambda (i) (list '< (nth keys i) (nth keys (+ 1 i)))))))) planning "semantic")
					true)
				false)))))

/* The syntax-bounded VALUES input already supports the enclosing native
scan window. Keep compound expressions, local windows and hidden exports on
their original producer. No scanned relation is converted into row data. */
(define union_window_parameter_rows (lambda (relation planning)
	(begin
		(define branches (union_branches relation))
		(if (and (equal? (canonical_union_mode (union_mode relation)) 'union_distinct)
			(> (count branches) 1) (<= (count branches) 16)
			(empty_list? (union_hidden_output relation))
			(parameter_row_union? relation)
			(reduce branches (lambda (ok branch)
				(and ok (not (empty_list? (qb_fields branch)))
					(reduce (projection_exprs (qb_fields branch)) (lambda (ok cell)
						(and ok (or (int? cell) (query_session_read? cell)))) true))) true)
			(union_parameter_key? branches planning))
			(parameter_row_union_relation (make_union_block 'all branches '() nil nil (union_facts relation)))
			nil))))

/* Bind the caller's row window once before constructing an input carrier.
An empty consumer never invokes its UNION producer; the ordinary native scan
continues to own actual ordering, offset and row-limit enforcement. */
(define lower_query_block_union_window (lambda (block source result_consumer)
	(begin
		(define offset (quote __union_window_offset))
		(define limit (quote __union_window_limit))
		(define rows (union_window_parameter_rows (source_relation source) (planner_context_session (qb_facts block))))
		(define sources (if (nil? rows) (qb_sources block)
			(map (qb_sources block) (lambda (candidate)
				(if (equal? (source_alias candidate) (source_alias source))
					(source_with_relation candidate rows) candidate)))))
		(define bounded (make_query_block (qb_schema block) sources (qb_fields block)
			(qb_where block) (qb_group block) (qb_having block) (qb_order block)
			limit offset (qb_hidden block) (qb_stages block) (qb_facts block)))
		(list (list (quote lambda) (list offset limit)
			(list (quote if) (list (quote equal?) limit 0) (result_consumer_initialize result_consumer)
				(if (nil? rows)
					(lower_native_union_carrier source true (lambda (table)
						(lower_query_block_core (physical_query_with_union_binding bounded source table) result_consumer)))
					(lower_query_block_core bounded result_consumer))))
			(coalesceNil (qb_offset block) 0) (coalesceNil (qb_limit block) -1)))))

/* An unordered ALL relation streams its branch reducers directly. A set or
window boundary requires the native complete-tuple carrier before a caller can
consume its result. Both choices run at the actual operand invocation. */
(define lower_union_as_dataset_reduce (lambda (block fields mapper reducer neutral shard_reducer)
	(if (and (equal? (union_mode block) (quote all))
		(empty_list? (union_order block)) (nil? (union_limit block)) (nil? (union_offset block))
		(reduce (union_branches block) (lambda (streamable branch)
			(and streamable (query_block? branch) (empty_list? (qb_group branch))
				(nil? (qb_having branch)) (not (query_block_has_aggregates? branch)))) true))
		(begin
			/* Branches own their rows, not copies of the downstream join program.
			Bind the same ordinary callback once at this UNION invocation; APPLY keeps
			its formal opaque during optimization and preserves the caller's lexical
			bindings. No relation, result bag or transaction is cached here. */
			(define titles (projection_titles fields))
			(define branches (map (union_branches block) (lambda (branch)
				(union_align_branch_fields branch titles (count fields)))))
			/* A streaming ALL consumer can omit unreferenced direct column
			reads and literals. Retain every computed expression even when the
			mapper ignores it. Set comparison and branch preparation still see
			the complete aligned fields. */
			(define slots (match mapper
				((symbol lambda) params body)
				(if (equal? (count params) (count titles))
					(begin
						(define used (make_structural_index (queryplan_code_symbols body) '()))
						(filter (produceN (count params)) (lambda (i)
							(or (not (nil? (used (nth params i))))
								(reduce branches (lambda (needed branch) (begin
									(define value (nth (qb_fields branch) (+ 1 (* 2 i))))
									(or needed (not (or (direct_column_ref? value) (string? value)
										(number? value) (nil? value)))))) false)))))
					'())
				_ '()))
			(define project (and (not (empty_list? slots)) (< (count slots) (count titles))))
			(define mapper (if project
				(list 'lambda (map slots (lambda (i) (nth (cadr mapper) i))) (nth mapper 2)) mapper))
			(define mapper_parameter (queryplan_callable_parameter
				(queryplan_code_symbols (list mapper reducer neutral shard_reducer)) 0))
			(define branches (reduce branches (lambda (acc aligned)
				(begin
					(define prepared (prepare_simple_query_block_physical_core aligned))
					(define core (nth prepared 1))
					(define outputs (if project (merge (map slots (lambda (i)
						(list (nth (qb_fields core) (* 2 i)) (nth (qb_fields core) (+ 1 (* 2 i)))))))
						(qb_fields core)))
					(define result (lower_query_block_as_dataset_reduce core outputs mapper_parameter reducer neutral shard_reducer))
					(define saved (quote __union_branch_reduced))
					/* Only a postlude needs to retain the branch result across cleanup. */
					(define result (if (empty_list? (nth prepared 2)) result
						(list (list 'lambda (list saved)
							(cons '!begin (append (nth prepared 2) saved))) result)))
					(define result (if (empty_list? (nth prepared 0)) result
						(cons '!begin (append (nth prepared 0) result))))
					(list shard_reducer acc result))) neutral))
			(list 'apply (list 'lambda (list mapper_parameter) branches) (list 'list mapper)))
		(begin
			(define wrapper (logical_relation_projection_query block '()))
			(define source (car (qb_sources wrapper)))
			(lower_native_union_carrier source true (lambda (table)
				(lower_query_block_as_dataset_reduce
					(physical_query_with_union_binding wrapper source table)
					(qb_fields wrapper) mapper reducer neutral shard_reducer)))))))

/* A retained set is not a maintained native base table. When it feeds an
ordinary group boundary, use the existing native query-local group recipe;
this is a physical capability boundary, not a semantic freshness claim. */
(define physical_union_group_stage_for_block (lambda (block) (begin
	(define direct (if (and (or (not (empty_list? (qb_group block))) (not (nil? (qb_having block)))
		(query_block_has_aggregates? block))
		(not (nil? (find (qb_sources block) (lambda (source)
			(union_block? (source_relation source))) nil))))
		(make_group_stage_for_query_block block '()) nil))
	/* Normalization may already have made the complete UNION grouping an
	explicit stage. This terminal consumer can keep native NULL-safe group
	identity through emission without publishing an intermediate cache. */
	/* The stage directory also retains dependencies used inside the UNION
	branches. Select this consumer's actual output producer by its source ID;
	the complete consumer check below still owns projection and barriers. */
	(define staged (if (and (nil? direct) (single_source? (qb_sources block))
		(stage_output_relation? (source_relation (car (qb_sources block)))))
		(stage_by_id (qb_stages block)
			(stage_output_relation_id (source_relation (car (qb_sources block))))) nil))
	(define terminal (if (and (not (nil? staged)) (group_stage? staged)
		(union_block? (gs_input staged)) (not (scoped_relational_program_stage? staged))
		(stage_output_relation? (source_relation (car (qb_sources block))))
		(equal? (stage_output_relation_id (source_relation (car (qb_sources block)))) (gs_id staged))
		(runtime_union_group_consumer_matches? block staged)) staged nil))
	(define stage (coalesceNil direct terminal))
	(if (and (not (nil? stage))
		(reduce (gs_aggregates stage) (lambda (valid aggregate)
			(and valid (or (count_distinct_descriptor? aggregate) (native_distinct_aggregate? aggregate) (bounded_scalar_aggregate? aggregate)
				(equal? (cadr aggregate) (scalar_once_reduce_first))))) true)) stage nil))))

/* A grouped branch publishes its completed SQL rows before a surrounding
set can inspect tuple coordinates. Bind that semantic barrier to one native
carrier and run the downstream reducer before retiring its reader scope. */
(define lower_grouped_union_branch_reduce (lambda (alias branch keys key_names ags value_cols mapper reducer neutral shard_reducer)
	(begin
		(define database (logical_relation_schema branch))
		(define relation (make_union_block (quote all) (list branch) '() nil nil '()))
		(define source (list alias database relation false nil (logical_relation_declarations relation '())))
		(define fields (merge (map (queryplan_result_titles relation) (lambda (name)
			(list name (list (quote get_column) alias false name false))))))
		(define wrapper (make_query_block database (list source) fields true '() nil '() nil nil '() '()
			(list (list (quote default_alias) alias))))
		(lower_native_union_carrier source true (lambda (table)
			(begin
				(define input (physical_query_with_union_binding wrapper source table))
				(lower_query_block_as_dataset_reduce input
					(union_branch_group_row_fields alias input keys key_names ags value_cols)
					mapper reducer neutral shard_reducer)))))))
