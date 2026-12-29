/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */


/* Generated relation inputs use the same scoped MEMORY owner and native
indexes as other execution-local carriers. The source producer has already
computed their immutable positional cells with its actual transaction; no SQL
datatype is inferred here. Filling the source borrows the actual caller's
native mutation owner, so a failed consuming statement restores its private
rows together with its public effects. The native resource retains the scope
until that caller's decision; a nil-transaction invocation closes it directly. */
(define runtime_generated_source (lambda (database names collations rows session tx scopes) (begin
	(tx_check tx)
	(if (equal? (count names) (count collations)) true
		(error "generated source names and collations must have the same length"))
	(define name (concat "." (uuid) "#generated-source"))
	(define scope (if (nil? tx) (new_relation_scope session)
		(tx_get_or_compute_resource tx (concat "generated-source/" name)
			(lambda () (new_relation_scope session)))))
	(try (lambda () (begin
		(createtable database name
			(mapIndex names (lambda (index column)
				(list "column" column "any" '()
					(if (string? (nth collations index))
						(list "collate" (nth collations index)) '()))))
			(list "engine" "memory" "ephemeral" true "scope" scope) false tx)
		(define source (table database false name false tx))
		(if (empty_list? rows) true
			(with_table_mutation (list source) (list "insert" names) tx session
				(lambda (sink) (insert source names rows '() (lambda () true) false nil sink))))
		(tx_check tx)
		(if (nil? tx) (scopes name scope) true)
		source))
		(lambda (failure) (begin
			(if (nil? tx) (close_relation_scope scope) true)
			(error failure)))))))

(define bind_invocation_group_lifetimes (lambda (plan)
	(if (not (physical_plan_uses_invocation_groups? plan)) plan (begin
		/* Generated handles belong to this invocation. Ordinary plans have
		already returned above and retain their existing table binding pass. */
		(define bound (bind_invocation_scan_sources plan))
		/* A zero-argument session call returns its keys, never assoc pairs. */
		(define cleanup (list 'map (list '__invocation_group_scopes)
			(list 'lambda (list '_key)
				(list 'close_relation_scope (list '__invocation_group_scopes '_key)))))
		(list (list 'lambda (list '__invocation_group_scopes '__invocation_relation_initializers)
			(list 'try (list 'lambda '()
				(list (list 'lambda (list 'result) (list 'begin cleanup 'result)) bound))
				(list 'lambda (list 'failure) (list 'begin cleanup (list 'error 'failure)))))
			(list 'newsession) (list 'newsession))))))


(define physical_plan_uses_invocation_groups? (lambda (node) (match node
	((symbol quote) _datum) false
	(cons head tail) (not (nil? (find node physical_plan_uses_invocation_groups? nil)))
	_ (or (expression_equal? node '__invocation_group_scopes)
		(expression_equal? node '__invocation_relation_initializers)))))


(define invocation_group_source_declarations (lambda (stage computed_order_exprs) (begin
	(define declarations (group_carrier_source_declarations stage))
	(merge (list
		(set_assoc declarations "columns" (merge (list (declarations "columns")
			(map computed_order_exprs (lambda (expr)
				(physical_helper_column_declaration
					(group_computed_order_col_name expr) "utf8mb4" false true))))))
		(list "lifetime" "invocation"))))))


(define group_carrier_source_declarations (lambda (stage) (begin
	(define input (gs_input stage))
	(define keys (if (empty_list? (gs_keys stage)) '(1) (gs_keys stage)))
	(define names (group_key_cols keys))
	(define aggregates (group_stage_source_aggregates stage))
	(physical_helper_declarations (merge (list
		(map (zip names keys) (lambda (entry)
			(physical_helper_column_declaration (car entry)
				(physical_expr_collation input (cadr entry)) true false)))
		(map aggregates (lambda (aggregate)
			(physical_helper_column_declaration (aggregate_col_name_using input aggregate)
				(physical_expr_collation input (car aggregate)) false false))))) "group" names))))





(define group_stage_table_expr (lambda (catalog stage)
	(if (invocation_group_stage? catalog stage)
		(invocation_group_table_expr stage)
		(list 'table (group_stage_cache_schema stage) false (group_stage_cache_relation stage) false (physical_query_tx_symbol)))))


(define invocation_group_table_expr (lambda (stage)
	(list 'cadr (invocation_group_packet_symbol (gs_id stage)))))


(define invocation_group_packet_symbol (lambda (id)
	(symbol (concat "__invocation_group_" (fnv_hash id)))))


(define invocation_group_stage? (lambda (stages stage)
	(and (group_stage? stage)
		(or (expression_equal? (coalesceNil (lowering_catalog_input_profile stages)
			(lowering_catalog_input_profile (group_stage_lowering_catalog stage))) 'caller)
			(not (lowering_catalog_result_reusable? stages stage true))))))

(define invocation_group_catalog (lambda (stages stage)
	(lowering_catalog_rebind stages
		(unique_stages_by_id (merge (list (nested_stage_catalog stage)
			(lowering_catalog_stages (qassoc_get (gs_facts stage) 'stage_catalog nil))
			(lowering_catalog_stages (qassoc_get (gs_facts stage) 'lowering_catalog nil))
			(lowering_catalog_stages (qassoc_get (gs_facts stage) 'probe_catalog nil))
			(lowering_catalog_stages stages)))))))


(define lower_runtime_group_carrier (lambda (catalog stage) (begin
	(define stage (group_prepare_stage_with_aggregates stage (group_stage_source_aggregates stage)))
	(define value (lower_runtime_group_relation catalog (group_stage_schema stage) stage
		(invocation_group_computed_order_exprs stage)
		(lambda (table scope) (list 'list scope table)) true))
	(define packet '__created_invocation_group)
	(list (list 'lambda (list packet)
		(list 'begin
			(list 'if (list 'nil? (physical_query_tx_symbol))
				(list '__invocation_group_scopes (list 'uuid) (list 'car packet)) true)
			packet)) value))))


(define invocation_group_output_alias (lambda (stage)
	(concat "__invocation_group_output:" (gs_id stage))))


(define lower_runtime_group_relation (lambda (catalog database stage computed_order_exprs consume retain)
	(begin
		(define src (gs_input stage))
		(define union_input (union_block? src))
		(define query_input (query_block? src))
		(define relation_input (or union_input query_input))
		(define alias (group_stage_input_alias stage))
		(define keys (if (empty_list? (gs_keys stage)) '(1) (gs_keys stage)))
		(define key_names (group_key_cols keys))
		(define ags (group_stage_source_aggregates stage))
		(if (runtime_group_reducers_supported? ags)
			true (neumann_fail "build_queryplan" "native grouping requires aggregate state descriptors"))
		(define value_names (map ags (lambda (ag) (aggregate_col_name_using src ag))))
		(define group_names (merge (list key_names value_names)))
		(define distinct_indices (filter (produceN (count ags)) (lambda (i) (runtime_distinct_aggregate? (nth ags i)))))
		(define group_table '__runtime_group_table)
		(define scope '__runtime_group_scope)
		(define name '__runtime_group_name)
		(define distinct_vars (map distinct_indices (lambda (i) (symbol (concat "__runtime_distinct_" i)))))
		(define key_params (map key_names (lambda (column) (symbol (concat "__runtime_key_" column)))))
		(define value_params (mapIndex ags (lambda (i _ag) (symbol (concat "__runtime_value_" i)))))
		(define key_values (if relation_input key_params (map keys (lambda (expr) (lower_column_expr_for_alias src expr)))))
		(define condition (coalesceNil (qassoc_get (gs_facts stage) 'condition true) true))
		(define input_columns (if relation_input '() (merge_unique (list (extract_columns_for_alias src condition)
			(merge (map keys (lambda (expr) (extract_columns_for_alias src expr))))
			(merge (map ags (lambda (ag) (extract_columns_for_alias src (car ag)))))))))
		(define input_params (map input_columns (lambda (col) (scan_callback_symbol_for_alias alias col))))
		(define row_values (mapIndex ags (lambda (i ag)
			(if (runtime_distinct_aggregate? ag) (runtime_distinct_neutral ag)
				(and union_input (equal? ag aggregate_count_descriptor)) 1
				(nth value_params i)))))
		(define old_params (mapIndex ags (lambda (i _ag) (symbol (concat "__old_" i)))))
		(define new_params (mapIndex ags (lambda (i _ag) (symbol (concat "__new_" i)))))
		(define collision (list 'lambda (cons '$update (merge (list old_params new_params)))
			(list '$update (runtime_cons_list_expr (merge (mapIndex ags (lambda (i ag)
				(list (nth value_names i) (if (runtime_distinct_aggregate? ag) (nth old_params i)
					(list (cadr ag) (nth old_params i) (nth new_params i)))))))))))
		(define insert_group (runtime_group_insert_expr group_table group_names
			(merge (list key_params row_values))
			(merge (list '("$update") value_names (map value_names (lambda (col) (concat "NEW." col))))) collision key_names nil))
		(define fill_distinct (mapIndex distinct_indices (lambda (j i) (begin
			(define value (nth value_params i))
			(list 'if (list 'nil? value) nil
				(runtime_group_insert_expr (nth distinct_vars j) (merge (list key_names '("value")))
					(merge (list key_params (list value))) '() (list 'lambda '() nil)
					(merge (list key_names '("value"))) nil))))))
		(define fill_row (cons 'begin (merge (list (list insert_group) fill_distinct (list nil)))))
		/* Each branch emits a bounded key/operand tuple straight into the native
		scope-owned relations. Scalar nil reduction carries no accumulated row bag. */
		(define fill_params (merge (list key_params value_params)))
		(define fill_consumer (list 'lambda fill_params fill_row))
		(define emit_tuple (list 'lambda fill_params (cons '__emit_group_tuple fill_params)))
		(define fill_at_owner (lambda (producer)
			(list 'with_relation_output (physical_query_tx_symbol) fill_consumer
				(list 'lambda (list '__emit_group_tuple) producer))))
		(define fill (if union_input
			(fill_at_owner (lower_union_block_as_dataset_reduce src keys key_names ags
				(mapIndex ags (lambda (i _ag) (concat "__runtime_operand_" i)))
				emit_tuple
				(list 'lambda (list 'acc 'row) nil) nil (list 'lambda (list 'left 'right) nil)))
			query_input (begin
				(define input_fields (merge (list
					(merge (mapIndex keys (lambda (i expression) (list (nth key_names i) expression))))
					(merge (mapIndex ags (lambda (i ag) (list (concat "__runtime_operand_" i) (car ag))))))))
				(define catalog (invocation_group_catalog catalog stage))
				/* A source may already name its invocation carrier rather than its
				logical stage-output. Recover its producer from the same catalog before
				consumption, unless the enclosing preparation already owns that packet. */
				(define input_stages (unique_stages_by_id (merge (list (qb_stages src)
					(stage_outputs_from_sources_using catalog (qb_sources src))
					(filter (group_cache_stages_from_sources catalog (qb_sources src))
						(lambda (dependency) (and (invocation_group_stage? catalog dependency)
							(not (qassoc_get (gs_facts dependency) 'eager_prepared false)))))))))
				(define input (make_query_block (qb_schema src) (qb_sources src) input_fields
					(combine_where (qb_where src) condition) (qb_group src) (qb_having src)
					(qb_order src) (qb_limit src) (qb_offset src) (qb_hidden src) input_stages
					(query_block_facts_with_lowering_catalog src (lowering_catalog_stages catalog)
						(lowering_catalog_with_planning_session catalog
							(planner_context_session (qb_facts src))))))
				(define prepared (prepare_simple_query_block_physical_core input))
				(cons '!begin (merge (list (nth prepared 0)
					(list (if (query_group_cardinality_domain? keys ags)
						/* One invocation has one constant key tuple. Keep the complete
						chosen input, reduce its cardinality as a scalar, then insert the
						completed state once instead of updating a native row per input. */
						(list 'reduce_assoc
							(build_query_grouped_assoc_plan (nth prepared 1) keys key_names ags false)
							(list 'lambda (list '__count_acc '__count_keys '__count_values)
								(list 'apply fill_consumer
									(list 'merge (list 'list '__count_keys '__count_values)))) nil)
						(fill_at_owner (lower_query_block_as_dataset_reduce (nth prepared 1) (qb_fields (nth prepared 1))
							emit_tuple
							(list 'lambda (list 'acc 'row) nil) nil (list 'lambda (list 'left 'right) nil)))))
					(nth prepared 2)))))
			(fill_at_owner (compile_scan_plan 'scan (physical_query_tx_symbol) '__runtime_group_input
				(quoted_runtime_list input_columns) (list 'lambda input_params (lower_column_expr_for_alias src condition))
				(quoted_runtime_list input_columns) (list 'lambda (cons '__acc input_params)
					(cons '__emit_group_tuple (merge (list key_values
						(map ags (lambda (ag) (lower_column_expr_for_alias src (car ag))))))))
					nil nil false))))
		/* Native keys deduplicate complete (group,value) tuples. Fold each surviving
		value once through the original aggregate state reducer; ordinary bag aggregates
		have already consumed their full input and are not touched by this pass. */
		(define fold_distinct (mapIndex distinct_indices (lambda (j i) (begin
			(define ag (nth ags i))
			(define value_set (count_distinct_descriptor? ag))
			(define reducer (if value_set (count_distinct_reduce) (cadr (distinct_aggregate_underlying ag))))
			(define contribution '__distinct_value)
			(define initial (list reducer (runtime_distinct_neutral ag) contribution))
			(define params (map key_names (lambda (col) (symbol (concat "__distinct_" col)))))
			(define payload (mapIndex ags (lambda (k other)
				(if (equal? i k) initial (runtime_distinct_neutral other)))))
			(define update (list 'lambda (list '$update 'old)
				(list '$update (list 'list (nth value_names i) (list reducer 'old contribution)))))
			(compile_scan_plan 'scan (physical_query_tx_symbol) (nth distinct_vars j)
				(quoted_runtime_list '()) (list 'lambda '() true)
				(quoted_runtime_list (append key_names "value"))
				(list 'lambda (cons '__acc (append params '__distinct_value))
					(list 'begin (runtime_group_insert_expr group_table group_names (merge (list params payload))
						(list "$update" (nth value_names i)) update key_names nil) nil)) nil nil false)))))
		(define emit (consume group_table scope))
		(define initialize (if (and (qassoc_get (gs_facts stage) 'preserve_empty_domain false)
			(not (reduce keys (lambda (columns key) (or columns (expr_contains_column_ref? key))) false)))
			(list (runtime_group_insert_expr group_table group_names
				(merge (list (if relation_input keys key_values) (map ags runtime_distinct_neutral)))
				'() (list 'lambda '() nil) key_names nil)) '()))
		(define execution (cons 'begin (merge (list
			(list (list 'define group_table (runtime_group_create_expr database name group_names
				(merge (list keys (map ags car))) key_names src scope)))
			(mapIndex distinct_indices (lambda (j i)
				(list 'define (nth distinct_vars j)
					(runtime_group_create_expr database (list 'concat name ":distinct:" i)
						(merge (list key_names '("value"))) (merge (list keys (list (car (nth ags i)))))
						(merge (list key_names '("value"))) src scope))))
			initialize (list fill) fold_distinct
			(list (runtime_group_finalize_expr group_table ags value_names))
			/* Publish the final consumer's demanded values only after reducers have
			completed. Computed columns never enter the reducer row layout.
			Their preparation hint stays empty: only the final HAVING/condition
			consumer may demand ORDER values, including checked arithmetic. */
			(map computed_order_exprs (lambda (expr)
				(build_group_computed_order_column group_table database
					(invocation_group_output_alias stage) expr (physical_query_tx_symbol) (list 'lambda '() false))))
			(list emit)))))
		(runtime_group_bind_domain stage
			(list 'begin (if relation_input nil (list 'define '__runtime_group_input (source_scan_table_expr src condition)))
				(list 'define name (list 'concat "." (list 'uuid) "#query-group"))
				/* Scratch rows have their own ordinary nil-writer visibility. The
				original query still retains this exact scope through its decision, so
				readers and any prepared carrier keep their existing native lifetime. */
				(list 'define scope (list 'if (list 'nil? (physical_query_tx_symbol))
					(list 'new_relation_scope (physical_query_session_symbol))
					(list 'tx_get_or_compute_resource (physical_query_tx_symbol)
						(list 'concat "query-group/" name)
						(list 'lambda '() (list 'new_relation_scope (physical_query_session_symbol))))))
				(list 'try (list 'lambda '()
					(list (list 'lambda (list 'result)
						(list 'begin (if retain true
							(list 'if (list 'nil? (physical_query_tx_symbol)) (list 'close_relation_scope scope) true))
							'result)) execution))
					(list 'lambda (list 'failure) (list 'begin
						(list 'if (list 'nil? (physical_query_tx_symbol)) (list 'close_relation_scope scope) true)
						(list 'error 'failure)))))))))


/* Invocation carriers store reducer state during fill and DISTINCT folding.
Finalize optional descriptor states exactly once before any consumer or computed
ORDER column reads the carrier. Three-slot states retain their existing contract. */
(define runtime_group_finalize_expr (lambda (target aggregates names) (begin
	(define indices (filter (produceN (count aggregates))
		(lambda (i) (equal? (count (nth aggregates i)) 4))))
	(define columns (map indices (lambda (i) (nth names i))))
	/* Opaque procedures retain their own lexical environment. For source AST
	finalizers reserve every symbol, including quoted names conservatively. */
	(define reserve (lambda (expr symbols) (match expr
		(cons head tail) (reduce tail (lambda (symbols item) (reserve item symbols))
			(reserve head symbols))
		_ (if (symbol? expr) (set_assoc symbols (string expr) true) symbols))))
	(define symbols (reduce indices (lambda (symbols i)
		(reserve (nth (nth aggregates i) 3) symbols)) '()))
	(define params (map indices (lambda (i)
		(symbol (binding_fresh_alias symbols (concat "__runtime_finalize_" i))))))
	(define acc (symbol (binding_fresh_alias symbols "__runtime_finalize_acc")))
	(define update (symbol (binding_fresh_alias symbols "__runtime_finalize_update")))
	(if (empty_list? indices) nil
		/* Final state publication mutates this actual invocation carrier. Use
		the same native producer so nested trigger execution borrows its real
		scope input and keeps the executing Original and drain boundary. */
		(physical_mutation_producer (list target) (list "update" columns)
			(compile_scan_plan 'scan (physical_query_tx_symbol) target
				(quoted_runtime_list '()) (list 'lambda '() true)
				(quoted_runtime_list (cons "$update" columns))
				(list 'lambda (cons acc (cons update params))
					(list 'begin
						(list update
							(runtime_cons_list_expr (merge (mapIndex indices (lambda (j i)
								(list (nth names i) (aggregate_finalize_expr (nth aggregates i) (nth params j))))))))
						nil)) nil nil false))))))


(define runtime_group_bind_domain (lambda (stage formula)
	(bind_invocation_scalar_reads (group_stage_session_domain_keys stage)
		formula "__runtime_group_binding_")))


(define bind_invocation_scalar_reads (lambda (reads formula prefix) (begin
	(define names (mapIndex reads (lambda (i _read) (symbol (concat prefix i)))))
	(define rewrite (lambda (expr) (match expr
		((symbol quote) _datum) expr
		(cons head tail) (begin
			(define read (query_session_read_expr expr))
			(define index (if read (find (produceN (count reads))
				(lambda (i) (expression_equal? read (nth reads i))) nil) nil))
			(if (nil? index) (cons (rewrite head) (map tail rewrite)) (nth names index)))
		_ expr)))
	(if (empty_list? reads) formula
		(cons (list 'lambda names (rewrite formula)) reads)))))


(define runtime_group_create_expr (lambda (database name names expressions unique_names src scope)
	(list 'begin
		(list 'createtable database name
			(cons 'list (cons (list 'list "unique" "group"
				(quoted_runtime_list (merge (list unique_names (map unique_names runtime_group_null_column)))))
				(merge (list
					(mapIndex names (lambda (i column)
						(list 'list "column" column "any" (quoted_runtime_list '())
							(list 'list "collate" (physical_column_collation_expr src (nth expressions i))))))
					(map unique_names (lambda (column)
						(list 'list "column" (runtime_group_null_column column) "INT" (quoted_runtime_list '())
							(quoted_runtime_list '()))))))))
			(list 'list "engine" "memory" "ephemeral" true "scope" scope) false (physical_query_tx_symbol))
		(list 'table database false name false (physical_query_tx_symbol)))))


(define runtime_group_null_column (lambda (name) (concat "__group_null:" name)))


(define runtime_distinct_neutral (lambda (ag) (nth ag 2)))


(define runtime_group_insert_expr (lambda (target names values collision_columns collision null_keys mutation_input)
	(begin
		(define parameters (mapIndex names (lambda (index _name)
			(symbol (concat "__group_cell_" index)))))
		(define row_values (if (empty_list? null_keys) values parameters))
		(define null_values (map null_keys (lambda (key)
			(begin
				(define position (find (produceN (count names)) (lambda (index)
					(equal? key (nth names index))) nil))
				(if (nil? position) (neumann_fail "build_queryplan" "native group null key is outside its row declaration")
					(list (quote if) (list (quote nil?) (nth parameters position)) 1 0))))))
		(define insert (list 'insert target
			(quoted_runtime_list (merge (list names (map null_keys runtime_group_null_column))))
			(list 'list (runtime_cons_list_expr (merge (list row_values null_values))))
			(quoted_runtime_list collision_columns) collision true nil mutation_input))
		(if (empty_list? null_keys) insert (cons (list 'lambda parameters insert) values)))))


(define runtime_distinct_aggregate? (lambda (ag)
	(or (count_distinct_descriptor? ag) (distinct_aggregate_descriptor? ag))))


(define runtime_group_reducers_supported? (lambda (aggregates)
	(reduce aggregates (lambda (valid aggregate)
		(and valid (and (list? aggregate) (or (equal? (count aggregate) 3)
			(equal? (count aggregate) 4))))) true)))





(define scoped_stage_table_relation? (lambda (relation) (match relation
	((symbol scoped-stage-table) _id) true _ false)))
(define scoped_stage_table_id cadr)
(define source_is_native_table? (lambda (source)
	(and (source_is_base_table? source)
		(not (scoped_stage_table_relation? (source_relation source))))))
