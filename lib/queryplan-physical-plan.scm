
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

(define planner_direct_presence_probe_preferred? (lambda (probe_rows input_rows)
	(and (number? probe_rows)
		(and (> probe_rows 0)
			(and (number? input_rows)
				(planner_cost_better?
					(planner_direct_presence_probe_cost probe_rows)
					(planner_presence_carrier_cost input_rows probe_rows)))))))

/* Emit the existing cardinality kernel's scalar metadata reads, not a quoted
logical input carrying native compile catalogs/sessions. This mirrors
planner_source_row_count / planner_stage_input_rows exactly: no rows are read,
and all stage identities, predicates and dynamic cost inequalities stay put. */




(define stage_direct_probe_cost_preferred? (lambda (stage probe_rows_value planning_session)
	(begin
		(define probe_width (max 1 (count (gs_aggregates stage))))
		(define raw_probe_rows (planner_literal_value probe_rows_value planning_session))
		(define probe_rows (if (number? raw_probe_rows)
			(* raw_probe_rows probe_width)
			raw_probe_rows))
		(define input_rows (planner_stage_input_rows (gs_input stage)))
		(define chosen (planner_direct_presence_probe_preferred? probe_rows input_rows))
		(if (and (number? probe_rows) (number? input_rows))
			(planner_guarded_choice chosen
				(list (quote planner_direct_presence_probe_preferred?)
					(list (quote *) probe_rows_value probe_width)
					(planner_stage_input_rows_expr (gs_input stage))) planning_session "cost") chosen))))

(define stage_direct_probe_cost_preferred_for_limit? (lambda (stage limit_value planning_session)
	(begin
		(define work_rows (probe_limit_work_rows limit_value planning_session))
		(and (not (nil? work_rows))
			(stage_direct_probe_cost_preferred? stage limit_value planning_session)))))

(define source_column_bound_by_equality? (lambda (src col condition)
	(reduce (split_and_terms (coalesceNil condition true)) (lambda (found term)
		(if found
			true
			(match term
				'(op left right) (if (or (equal? op (quote equal?)) (equal? op (quote equal??)))
					(or
						(and (equal? (direct_column_name_for_alias src left) col)
							(not (expr_contains_column_ref? right)))
						(and (equal? (direct_column_name_for_alias src right) col)
							(not (expr_contains_column_ref? left))))
					false)
				_ false)))
		false)))

/* Return (found expression), rather than the expression alone, because SQL NULL
is itself a valid equality binding. The opposite side must be independent of
the source row; otherwise this is a join equality, not a query-local value. */
(define source_column_equality_binding (lambda (src col condition)
	(reduce
		(split_and_terms (coalesceNil condition true))
		(lambda (found term)
			(if (car found)
				found
				(match term
					'(op left right)
					(if (or (equal? op (quote equal?)) (equal? op (quote equal??)))
						(if (and (equal? (direct_column_name_for_alias src left) col)
							(not (expr_contains_column_ref? right)))
							(list true right)
							(if (and (equal? (direct_column_name_for_alias src right) col)
								(not (expr_contains_column_ref? left)))
								(list true left)
								found))
						found)
					_ found)))
		(list false nil))))

(define source_unique_point_condition? (lambda (src condition)
	(if (not (source_is_base_table? src))
		false
		(reduce (source_storage_unique_key_sets src) (lambda (found key_cols)
			(or found
				(reduce key_cols (lambda (complete col)
					(and complete (source_column_bound_by_equality? src col condition)))
					true)))
			false))))

(define probe_context_unique_point? (lambda (sources default_alias condition)
	(if (not (single_source? sources))
		false
		(begin
			(define src (car sources))
			(define combined (combine_where condition (source_join_expr src)))
			(and
				(stage_lookup_expr_resolves_in_sources? sources default_alias combined)
				(source_unique_point_condition? src combined))))))

/* Equality fixes a probe domain without proving that its driver row is unique.
Keep the actual typed row keys: substituting a SQL literal here could change
numeric coercion or the child's collation semantics. Text keys stay out because
one collation equality can admit several byte-distinct values. The ordinary
cost comparison still decides whether one memoized probe beats a carrier. */
(define stage_fixed_lookup_domain? (lambda (stages stage sources default_alias condition)
	(begin
		(define drivers (range_probe_driver_sources sources))
		(define lookups (qassoc_get (gs_facts stage) (quote lookup-keys) '()))
		(define fixed (and (single_source? drivers)
			(and (source_is_base_table? (car drivers))
				(and (not (source_outer? (car drivers)))
					(and (not (empty_list? lookups))
						(reduce lookups (lambda (ok key)
							(and ok
								(if (not (expr_contains_column_ref? key))
									(contribution_pure_expr? key)
									(begin
										(define driver (car drivers))
										(define col (direct_column_name_for_alias driver key))
										(define binding (if (nil? col) (list false nil)
											(source_column_equality_binding driver col
												(combine_where condition (source_join_expr driver)))))
										(and (not (nil? col))
											(and (recmap_direct_key_column? driver col)
												(and (car binding) (contribution_pure_expr? (cadr binding)))))))))
							true))))))
		(and fixed
			(query_result_reusable_using_stages? stages stage)
			(reduce (stage_dependency_closure_using_graph (stage_dependency_graph stages) stage) (lambda (ok dependency)
				(and ok (reduce (contribution_stage_exprs dependency)
					(lambda (pure expr) (and pure (contribution_pure_expr? expr))) true))) true)))))

(define scalar_aggregate_probe_aggregate_safe? (lambda (ag)
	(or
		(aggregate_count_like? ag)
		(nil? (nth ag 2)))))

(define scalar_aggregate_probe_stage_safe? (lambda (stage)
	(and (empty_list? (expr_probe_stages (list
		(qassoc_get (gs_facts stage) (quote condition) true)
		(gs_aggregates stage))))
		/* The bound distinct consumer builds a native set and reads its
		cardinality. Its initial set is never a scalar reduction seed. */
		(or (caller_bound_count_distinct_stage? stage)
			(reduce (gs_aggregates stage) (lambda (ok ag)
				(and ok (scalar_aggregate_probe_aggregate_safe? ag)))
				true)))))

(define constant_scalar_aggregate_probe_sources? (lambda (stages sources)
	(and (not (empty_list? sources))
		(reduce sources (lambda (constant_only src)
			(if (not constant_only)
				false
				(begin
					(define stage (source_stage_output_stage stages src))
					(and (query_result_reusable_using_stages? stages stage)
						(scalar_aggregate_probe_supported? stage)
						(and (empty_list? (qassoc_get (gs_facts stage) (quote lookup-keys) (list)))
							(scalar_aggregate_probe_stage_safe? stage)))))) true))))

/* A nested aggregate scan cannot be entered from a filter callback of an
already active scan over the same storage relation. Keep that stage relational
so the consuming join node can prepare/probe its carrier outside the callback. */
(define probe_input_overlaps_sources? (lambda (input sources)
	(reduce (coalesceNil sources '()) (lambda (found other)
		(or found
			(and (source_is_base_table? other)
				(equal? (source_schema input) (source_schema other))
				(equal? (source_relation input) (source_relation other))))) false)))

(define scalar_probe_input_overlaps_sources? (lambda (stage sources)
	(begin
		(define input (gs_input stage))
		(and (query_block? input)
			(reduce (qb_sources input) (lambda (overlaps inner_src)
				(or overlaps (and (source_is_base_table? inner_src)
					(probe_input_overlaps_sources? inner_src sources)))) false)))))

(define stage_probe_dependencies_resolve_in_catalog? (lambda (stages stage)
	(begin
		(define input (gs_input stage))
		(if (not (query_block? input))
			true
			(reduce (qb_sources input) (lambda (resolved dependency_source)
				(and resolved
					(or (not (stage_output_relation? (source_relation dependency_source)))
						(not (nil? (source_stage_output_stage stages dependency_source))))))
				true)))))

(define query_block_structurally_refs_stage_id? (lambda (block target_id)
	(or
		(reduce (qb_sources block) (lambda (found src)
			(or found
				(and (stage_output_relation? (source_relation src))
					(equal? (stage_output_relation_id (source_relation src)) target_id))))
			false)
		(reduce (qb_stages block) (lambda (found nested_stage)
			(or found
				(or (equal? (gs_id nested_stage) target_id)
					(and (query_block? (gs_input nested_stage))
						(query_block_structurally_refs_stage_id? (gs_input nested_stage) target_id)))))
			false))))

(define stage_consumed_by_presence_stage? (lambda (stages target_stage)
	(reduce (lowering_catalog_stages stages) (lambda (found candidate)
		(or found
			(and (presence_probe_stage? candidate)
				(and (query_block? (gs_input candidate))
					(query_block_structurally_refs_stage_id?
						(gs_input candidate) (gs_id target_stage))))))
		false)))

/* Bare presence terms still feed the older driver-membership RecSet route,
whose nested-join correctness is deliberately narrower than scalar-first
carrier lowering. Preserve its established bounded-context gate until that
separate route can represent arbitrary dependency shapes safely. */
(define presence_stage_probe_allowed_in_context? (lambda (stage sources)
	(if (or (stage_has_residual_outer_refs? stage)
		(not (stage_keys_are_input_local? stage)))
		true
		(begin
			(define input_rows (planner_stage_input_rows (gs_input stage)))
			(or
				(and (number? input_rows) (< input_rows 1000))
				(probe_context_small_enough? sources))))))

/* Scalar-first stages enter the generic cost-based carrier chain whenever
their lookup is valid. Presence stages retain their established bounded/small
context gates because bare EXISTS also has a separate membership lowerer. */
(define range_probe_driver_sources (lambda (sources)
	(filter (coalesceNil sources '()) (lambda (src)
		(not (stage_output_relation? (source_relation src)))))))

/* A retained projection/filter over native relations remains a native row
producer. Its explicit invocation lifetime is not maintained-cache authority:
the existing caller-bound mapper consumes it afresh, after driver filtering.
Do not admit local programs, table functions, sets, grouping or row windows here. */
(define scalar_probe_native_query_operand? (lambda (relation)
	(and (query_block? relation)
		(not (empty_list? (qb_sources relation)))
		(not (derived_block_needs_operator? relation))
		(not (qassoc_get (qb_facts relation) 'select_distinct false))
		(empty_list? (qb_order relation)) (empty_list? (qb_stages relation))
		(not (reduce (list (qb_fields relation) (qb_hidden relation))
			(lambda (window expression) (or window (expr_contains_window? expression))) false))
		(reduce (qb_sources relation) (lambda (native source)
			(and native (or (source_is_native_table? source)
				(scalar_probe_native_query_operand? (source_relation source))))) true))))

/* Residual bounded inputs require a caller mapper. A retained native query
operand evaluates its outer WHERE on the exported tuple in
build_join_operand_leaf_using_recipe. A base scan's filter runs earlier and
cannot enter another producer under its input locks. */
(define bounded_scalar_qb_projection_consumer? (lambda (stages block src stage probe_sources)
	(if (not (query_block? block)) false (begin
		(define input (gs_input stage))
		(if (not (query_block? input)) false (begin
			(define alias (source_alias src))
			(define actual (find (qb_sources block) (lambda (candidate) (expression_equal? candidate src)) nil))
			(define default_alias (qassoc_get (qb_facts block) 'default_alias
				(if (empty_list? (qb_sources block)) nil (source_alias (car (qb_sources block))))))
			(define fields (extract_assoc (qb_fields block) (lambda (_name expression) expression)))
			(define blocked (merge (list
				(list (qb_having block) (qb_limit block) (qb_offset block))
				(qb_group block) (map (qb_order block) car)
				(extract_assoc (qb_hidden block) (lambda (_name expression) expression))
				(map probe_sources source_join_expr))))
			(define reads_alias? (lambda (expressions)
				(reduce (extract_assoc (query_exprs_alias_set default_alias expressions)
					(lambda (name _present) name)) (lambda (found name)
						(or found (and (string? name) (equal? (toLower name) (toLower alias))))) false)))
			(and (not (nil? actual))
				(stage_output_relation? (source_relation src))
				(expression_equal? (stage_output_relation_id (source_relation src)) (gs_id stage))
				(empty_list? (qb_group block)) (nil? (qb_having block))
				(not (query_block_has_aggregates? block))
				(not (qassoc_get (qb_facts block) 'dml false))
				(not (reduce fields (lambda (window expression) (or window (expr_contains_window? expression))) false))
				(not (reduce (qb_stages block) (lambda (window candidate)
					(or window (window_stage? candidate) (orc_stage? candidate))) false))
				(empty_list? (qb_fields input)) (empty_list? (qb_hidden input))
				(empty_list? (qb_group input)) (nil? (qb_having input))
				(empty_list? (qb_order input)) (nil? (qb_limit input)) (nil? (qb_offset input))
				/* A scoped program already owns its native invocation and effects.
				A cardinality wrapper retains that capability; it is not a shared cache. */
				(or (scoped_program_probe_stage? stages stage)
					(query_result_reusable_using_stages? stages stage)
					/* This profile owns one complete retained native query operand. Fresh
					metadata is read for this caller, never published as a reusable cache. */
					(and (single_source? (qb_sources input))
						(scalar_probe_native_query_operand? (source_relation (car (qb_sources input))))))
				(stage_probe_dependencies_resolve_in_catalog? stages stage)
				(reduce (stage_dependency_closure_using_graph (stage_dependency_graph stages) stage)
					(lambda (native dependency) (and native (begin
						(define sources (if (query_block? (gs_input dependency)) (qb_sources (gs_input dependency)) (list (gs_input dependency))))
						(or (scoped_relational_program_stage? dependency)
							(reduce sources (lambda (known source) (and known
								(or (source_is_native_table? source)
									(scalar_probe_native_query_operand? (source_relation source))
									(and (stage_output_relation? (source_relation source))
										(group_stage? (source_stage_output_stage stages source)))))) true))))) true)
				(scalar_probe_bindings_supported? stage)
				(scalar_probe_bindings_complete? stage probe_sources)
				(probe_source_owns_lookup_condition? stage src)
				(not (scalar_probe_source_has_dependent? stages src (qb_sources block)))
				(if (reads_alias? (list (qb_where block)))
					(and (not (reads_alias? fields)) (single_source? probe_sources)
						(not (source_outer? (car probe_sources)))
						(not (source_lateral? (car probe_sources)))
						(scalar_probe_native_query_operand? (source_relation (car probe_sources))))
					(reads_alias? fields))
				(not (reads_alias? blocked))
				(not (reduce (merge_unique (map (cons (qb_where block) blocked) expr_probe_stages)) (lambda (used candidate)
					(or used (and (group_stage? candidate) (expression_equal? (gs_id candidate) (gs_id stage))))) false)))))))))

(define probeable_stage_output_source_for_block? (lambda (stages sources default_alias limit_value driver_condition src planning_session block)
	(if (scalar_first_stage_output_source? stages src)
		(begin
			(define stage (stage_by_id stages (stage_output_relation_id (source_relation src))))
			(define probe_sources (filter sources (lambda (candidate)
				(not (equal? (source_alias candidate) (source_alias src))))))
			(and
				(if (scalar_first_merged_projection_contract? stage)
					(bounded_scalar_qb_projection_consumer? stages block src stage probe_sources) true)
				(not (stage_consumed_by_presence_stage? stages stage))
				(stage_probe_dependencies_resolve_in_catalog? stages stage)
				(scalar_first_probe_bindings_complete? stage probe_sources)
				/* A query producer binds its complete D before its local joins.
				Bounds that read those local outputs belong there; only a base range
				cache requires every bound in the outer consumer already. */
				(if (or (query_block? (gs_input stage))
					(empty_list? (range_stage_domains stage)))
					(stage_lookup_keys_resolve_in_sources? stage probe_sources default_alias)
					/* Direct probes bind ranges from the current relational row too.
					Cache selection is a later physical choice, not scope admission. */
					(range_stage_inputs_resolve_in_sources? stage
						probe_sources default_alias))))
		(if (not (presence_stage_output_source? stages src))
			false
			(begin
				(define stage (stage_by_id stages (stage_output_relation_id (source_relation src))))
				(define probe_sources (filter sources (lambda (candidate)
					(not (equal? (source_alias candidate) (source_alias src))))))
				(define cardinality_sources (filter probe_sources (lambda (candidate)
					(not (presence_stage_output_source? stages candidate)))))
				(and (stage_probe_dependencies_resolve_in_catalog? stages stage)
					(and (stage_lookup_keys_resolve_in_sources? stage probe_sources default_alias)
						(or (stage_direct_probe_cost_preferred_for_limit? stage limit_value planning_session)
							(or (presence_stage_probe_allowed_in_context? stage probe_sources)
								(or (probe_context_unique_point?
									cardinality_sources default_alias driver_condition)
									(and (stage_fixed_lookup_domain? stages stage cardinality_sources default_alias driver_condition)
										(stage_direct_probe_cost_preferred? stage 1 planning_session))))))))))))

/* Projected scalar callbacks run outside the driver's shard filter lock.
Independent zero-source blocks and their UNIONs own no storage reader. Keep
runtime casts, session inputs and UNION multiplicity in their normal owner;
only certify that these drivers introduce no unresolved relational producer. */
(define scalar_projection_driver_ready? (lambda (source) (begin
	(define scalar_block_ready? (lambda (branch)
		(and (query_block? branch) (empty_list? (qb_sources branch))
			(empty_list? (qb_stages branch)) (empty_list? (qb_hidden branch))
			(empty_list? (qb_group branch)) (nil? (qb_having branch))
			(empty_list? (qb_order branch)) (nil? (qb_limit branch)) (nil? (qb_offset branch))
			(literal_true? (qb_where branch)) (not (query_block_has_aggregates? branch))
			(empty_list? (logical_relation_free_column_refs branch))
			(reduce (extract_assoc (qb_fields branch) (lambda (_name expr) expr))
				(lambda (plain expr) (and plain (not (expr_contains_window? expr))
					(empty_list? (expr_probe_stages expr)))) true))))
	(define relation (source_relation source))
	(or (source_is_native_table? source) (row_domain_relation? relation)
		(scalar_block_ready? relation)
		(and (union_block? relation) (empty_list? (union_order relation))
			(nil? (union_limit relation)) (nil? (union_offset relation))
			(reduce (union_branches relation) (lambda (ready branch)
				(and ready (scalar_block_ready? branch))) true))))))

/* A projected scalar owns its LEFT/empty-input result independently of a
bound-domain factory spelling. Bind the complete D in proof data, then let the
existing consumer admission select residual native FIRST dependencies. Closed
children retain their ordinary relational preparation. The emitted plan
uses that same binding owner; no unbound producer preparation is authorized. */
(define scalar_aggregate_projection_dependencies_safe? (lambda (stages block src stage probe_sources)
	(if (not (and (query_block? block) (group_stage? stage) (query_block? (gs_input stage)))) false
		(begin
			(define input (gs_input stage))
			(define bases (filter (qb_sources input) source_is_native_table?))
			(define children (filter (qb_sources input) (lambda (source) (not (source_is_native_table? source)))))
			(and
				(scalar_aggregate_projection_source_preserves_rows? stages block src)
				(single_source? bases) (not (source_outer? (car bases)))
				(not (empty_list? children)) (reduce children (lambda (ok source) (and ok (source_is_stage_output? source))) true)
				(empty_list? (qb_fields input)) (empty_list? (qb_hidden input))
				(empty_list? (qb_group input)) (nil? (qb_having input))
				(empty_list? (qb_order input)) (nil? (qb_limit input)) (nil? (qb_offset input))
				(empty_list? (qb_stages input))
				(not (scalar_probe_source_has_dependent? stages src (qb_sources block)))
				(scalar_probe_bindings_supported? stage) (scalar_probe_bindings_complete? stage probe_sources)
				(reduce probe_sources (lambda (ok source) (and ok (scalar_projection_driver_ready? source))) true)
				(reduce (gs_aggregates stage) (lambda (ok aggregate)
					(and ok (scalar_aggregate_probe_aggregate_safe? aggregate))) true)
				(reduce children (lambda (ok source) (begin
					(define child (source_stage_output_stage stages source))
					(and ok (group_stage? child) (source_is_native_table? (gs_input child))
						(scalar_first_probe_contract? child) (equal? (count (gs_aggregates child)) 1)
						(begin
							(define parts (scalar_first_probe_parts (car (gs_aggregates child))))
							(define roots (merge (list (list (car parts) (nth parts 3)
								(qassoc_get (gs_facts child) 'condition true)) (nth parts 1) (gs_keys child))))
							(reduce roots (lambda (closed expr) (and closed (empty_list? (expr_probe_stages expr)))) true))))) true)
				(begin
					(define lookup (qassoc_get (gs_facts stage) 'lookup-keys '()))
					(define parameters (scoped_program_parameters (gs_id stage) lookup))
					(define bind (scalar_query_probe_param_projector (scalar_query_probe_param_index lookup
						(qassoc_get (gs_facts stage) 'btw2025_lookup_keys lookup) parameters)))
					(define catalog (lowering_catalog_rebind stages (map (lowering_catalog_stages stages) bind)))
					(define input (gs_input (bind stage)))
					(define admitted (caller_bound_probe_sources_for_block catalog input
						(lowering_catalog_planning_session catalog)))
					(reduce children (lambda (ok source) (begin
						(define child (source_stage_output_stage catalog source))
						(and ok (stage_probe_dependencies_resolve_in_catalog? catalog child)
							(or (scalar_probe_input_closed? child)
								(contains? (source_aliases admitted) (source_alias source)))))) true)))))))




(define scalar_aggregate_projection_overlap_safe? (lambda (stages block src stage probe_sources)
	(or (if (not (query_block? block)) false
		(begin
			(define input (gs_input stage))
			(if (not (query_block? input)) false
				(begin
					(define alias (source_alias src))
					(define default_alias (qassoc_get (qb_facts block) 'default_alias
						(if (empty_list? (qb_sources block)) nil (source_alias (car (qb_sources block))))))
					(define projects (extract_assoc (qb_fields block) (lambda (_name expression) expression)))
					(define blocked (merge (list
						(list (qb_where block) (qb_having block) (qb_limit block) (qb_offset block))
						(qb_group block) (map (qb_order block) car)
						(extract_assoc (qb_hidden block) (lambda (_name expression) expression))
						(map probe_sources source_join_expr))))
					(define reads_alias? (lambda (expressions)
						(reduce (extract_assoc (query_exprs_alias_set default_alias expressions)
							(lambda (name _present) name)) (lambda (found name)
								(or found (and (string? name) (equal? (toLower name) (toLower alias))))) false)))
					(and
						(expression_equal? (qassoc_get (gs_facts stage) 'caller_bound_aggregate_domain false) true)
						(empty_list? (qb_group block)) (nil? (qb_having block))
						(not (query_block_has_aggregates? block))
						(not (qassoc_get (qb_facts block) 'dml false))
						(not (reduce projects (lambda (window expression)
							(or window (expr_contains_window? expression))) false))
						(not (reduce (qb_stages block) (lambda (window candidate)
							(or window (window_stage? candidate) (orc_stage? candidate))) false))
						(single_source? (qb_sources input))
						(source_is_native_table? (car (qb_sources input)))
						(not (source_outer? (car (qb_sources input))))
						(empty_list? (qb_fields input)) (empty_list? (qb_hidden input))
						(empty_list? (qb_group input)) (nil? (qb_having input))
						(empty_list? (qb_order input)) (nil? (qb_limit input)) (nil? (qb_offset input))
						(empty_list? (qb_stages input))
						/* Each item is an expression root, including the first predicate
						and first aggregate. A raw root-list is not a call expression. */
						(empty_list? (merge_unique (map (merge (list
							(list (qb_where input) (source_join_expr (car (qb_sources input)))
								(qassoc_get (gs_facts stage) 'condition true))
							(gs_keys stage) (merge (gs_aggregates stage)))) expr_probe_stages)))
						(reduce probe_sources (lambda (native source)
							(and native (or (source_is_native_table? source)
								(and (scalar_aggregate_probe_stage_output_source? stages source)
									(source_is_native_table? (gs_input (source_stage_output_stage stages source))))))) true)
						(not (empty_list? probe_sources))
						(scalar_probe_bindings_supported? stage)
						(scalar_probe_bindings_complete? stage probe_sources)
						(scalar_aggregate_probe_stage_safe? stage)
						(probe_source_consumption_preserves_rows? stages src)
						(not (scalar_probe_source_has_dependent? stages src (qb_sources block)))
						(reads_alias? projects) (not (reads_alias? blocked))
						/* Successive rewrites may already carry the physical stage
						marker instead of its exported alias. It still owns a callback. */
						(not (reduce (merge_unique (map blocked expr_probe_stages))
							(lambda (used candidate) (or used (and (group_stage? candidate)
								(expression_equal? (gs_id candidate) (gs_id stage))))) false)))))))
		(scalar_aggregate_projection_dependencies_safe? stages block src stage probe_sources))))

(define scalar_aggregate_probe_output_source_for_block? (lambda (stages sources default_alias limit_value src planning_session block all_constant?)
	(if (and (stage_output_relation? (source_relation src))
		(scoped_relational_program_stage? (stage_by_id stages (stage_output_relation_id (source_relation src)))))
		(begin
			(define stage (stage_by_id stages (stage_output_relation_id (source_relation src))))
			(define drivers (filter sources (lambda (candidate)
				(not (equal? (source_alias candidate) (source_alias src))))))
			(stage_lookup_keys_resolve_in_sources? stage drivers default_alias))
		(if (not (scalar_aggregate_probe_stage_output_source? stages src))
			false
			(begin
				(define stage (stage_by_id stages (stage_output_relation_id (source_relation src))))
				(define probe_sources (filter sources (lambda (candidate) (not (equal? (source_alias candidate) (source_alias src))))))
				(if (not (empty_list? (range_stage_domains stage)))
					(and
						(or (not (scalar_probe_input_overlaps_sources? stage probe_sources))
							(expression_equal? (scalar_aggregate_projection_overlap_safe? stages block src stage probe_sources) true))
						(stage_lookup_keys_resolve_in_sources? stage probe_sources default_alias))
					(and
						(or (not (scalar_probe_input_overlaps_sources? stage probe_sources))
							(expression_equal? (scalar_aggregate_projection_overlap_safe? stages block src stage probe_sources) true))
						(and
							(and (scalar_aggregate_probe_stage_safe? stage)
								(if (qassoc_get (gs_facts stage) 'caller_bound_aggregate_domain false)
									(and (scalar_probe_bindings_supported? stage)
										(scalar_probe_bindings_complete? stage probe_sources)) true))
							(and
								/* A fresh scalar result cannot use a maintained carrier.
								The direct consumer remains subject to the same binding,
								reducer and active-scan overlap checks as reusable probes. */
								(or (scalar_aggregate_projection_source_requires_demand? stages block src)
									(not (query_result_reusable_using_stages? stages stage))
									(if (empty_list? (qassoc_get (gs_facts stage) (quote lookup-keys) '()))
										(all_constant?)
										(or
											(or (group_value_cache_selected? stage) (not (nil? (qassoc_get (gs_facts stage) (quote invariant-property-cover) nil))) (stage_has_residual_outer_refs? stage))
											(or
												(stage_direct_probe_cost_preferred_for_limit? stage limit_value planning_session)
												(probe_context_small_enough? probe_sources)))))
								(stage_lookup_keys_resolve_in_sources? stage probe_sources default_alias))))))))))

/* A multi-group residual producer has no closed maintained carrier. Its
cardinality consumer must bind the complete caller tuple before preparing the
native group relation. Only immediate, actually catalogued producers qualify. */
(define scalar_cardinality_has_bound_group_rows? (lambda (stages stage)
	(if (query_block? (gs_input stage))
		(reduce (qb_sources (gs_input stage)) (lambda (found source) (begin
			(define producer (source_stage_output_stage stages source))
			(or found (if (grouped_scalar_rows_stage? producer)
				(stage_has_residual_outer_refs? producer) false)))) false)
		false)))

(define scalar_cardinality_probe_output_source_for_block? (lambda (stages sources default_alias limit_value driver_condition src planning_session block)
	(if (not (scalar_cardinality_probe_stage_output_source? stages src))
		false
		(begin
			(define stage (stage_by_id stages (stage_output_relation_id (source_relation src))))
			(define probe_sources (filter sources (lambda (candidate)
				(not (equal? (source_alias candidate) (source_alias src))))))
			(and (if (and (query_block? (gs_input stage)) (not (scalar_cardinality_probe_stage? stage)))
				(bounded_scalar_qb_projection_consumer? stages block src stage probe_sources) true)
				(scalar_cardinality_probe_bindings_complete? stage probe_sources)
				(stage_lookup_keys_resolve_in_sources? stage probe_sources default_alias)
				/* A query-block probe already binds its full caller tuple. A
				closed relational-input fact does not close its executable keys
				or retained sources; their binding cannot be a cost alternative. */
				(or (not (scalar_probe_input_closed? stage))
					(or (or (scoped_program_probe_stage? stages stage)
						(scalar_cardinality_has_bound_group_rows? stages stage))
						(or (stage_direct_probe_cost_preferred_for_limit? stage limit_value planning_session)
							(or (probe_context_small_enough? probe_sources)
								(probe_context_unique_point? probe_sources default_alias driver_condition))))))))))

(define direct_group_probe_output_source_for_block? (lambda (stages sources default_alias limit_value driver_condition consumers src planning_session)
	(begin
		(define stage (direct_group_probe_stage_for_block_source stages sources src consumers))
		(if (nil? stage)
			false
			(begin
				(define probe_sources (filter sources (lambda (candidate)
					(not (equal? (source_alias candidate) (source_alias src))))))
				(and
					(stage_lookup_keys_resolve_in_sources? stage probe_sources default_alias)
					(or (stage_direct_probe_cost_preferred_for_limit? stage limit_value planning_session)
						(or (probe_context_small_enough? probe_sources)
							(probe_context_unique_point? probe_sources default_alias driver_condition)))))))))

(define probe_output_sources_for_block (lambda (stages sources default_alias limit_value driver_condition consumers planning_session block) (begin
	/* Every uncorrelated output needs the same proof over the whole source
	list. Compute it once, only if a candidate reaches this decision. */
	(define all_constant? (once (lambda () (constant_scalar_aggregate_probe_sources? stages sources))))
	(filter (coalesceNil sources '()) (lambda (src)
		(or
			(probeable_stage_output_source_for_block?
				stages sources default_alias limit_value driver_condition src planning_session block)
			(or
				(scalar_aggregate_probe_output_source_for_block?
					stages sources default_alias limit_value src planning_session block all_constant?)
				(scalar_cardinality_probe_output_source_for_block?
					stages sources default_alias limit_value driver_condition src planning_session block))))))))

/* Select only dependencies that cannot be prepared before their caller row.
The ordinary admission owner still proves scope, complete D/lookup bindings,
dependency availability and row-preserving consumption. Closed helpers retain
their existing preparation and physical cost choices. */
(define caller_bound_probe_sources_for_block (lambda (stages block planning_session)
	(if (not (query_block? block)) '()
		(begin
			(define sources (qb_sources block))
			(define required_aliases (source_aliases (filter sources (lambda (source)
				(and (source_is_stage_output? source)
					(scalar_probe_requires_caller_binding?
						(source_stage_output_stage stages source)))))))
			(if (empty_list? required_aliases) '()
				(begin
					(define default_alias (qassoc_get (qb_facts block) 'default_alias
						(if (empty_list? sources) nil (source_alias (car sources)))))
					(filter (probe_output_sources_for_block stages sources default_alias
						(qb_limit block) (qb_where block) (query_block_probe_consumers block)
						planning_session block)
						(lambda (source) (contains? required_aliases (source_alias source))))))))))

(define sources_without_probe_outputs (lambda (sources probe_sources)
	(begin
		(define probe_aliases (reduce (coalesceNil probe_sources '()) (lambda (aliases src)
			(set_assoc aliases (source_alias src) true)) '()))
		(filter (coalesceNil sources '()) (lambda (src)
			(not (has_assoc? probe_aliases (source_alias src))))))))

/* A physical probe is a lookup from a relational driver row. Consuming the
only partitioned FROM source would erase the block's row multiplicity
(including empty-input semantics) and leave grouped lowering without a driver. */
(define probe_sources_with_relational_driver (lambda (sources probe_sources relational_sources)
	(if (and (not (empty_list? sources))
		(and (single_source? sources)
			(and (not (empty_list? relational_sources))
				(equal? (count sources) (count probe_sources)))))
		'()
		probe_sources)))

(define partitioned_stage_output_sources (lambda (stages sources)
	(filter (coalesceNil sources '()) (lambda (src)
		(if (not (stage_output_relation? (source_relation src)))
			false
			(begin
				(define stage (stage_by_id stages
					(stage_output_relation_id (source_relation src))))
				(and (not (nil? stage))
					(not (empty_list? (qassoc_get (gs_facts stage) (quote partition_by) '()))))))))))

(define grouped_probe_consumer? (lambda (block)
	(or (not (empty_list? (qb_group block)))
		(or (not (nil? (qb_having block)))
			(query_block_has_aggregates? block)))))

(define presence_probe_output_sources (lambda (stages sources default_alias allow_unbounded)
	(filter (coalesceNil sources '()) (lambda (src)
		(if (not (presence_stage_output_source? stages src))
			false
			(begin
				(define stage (stage_by_id stages (stage_output_relation_id (source_relation src))))
				(define probe_sources (filter sources (lambda (candidate) (not (equal? (source_alias candidate) (source_alias src))))))
				(and
					(or allow_unbounded
						(presence_stage_probe_allowed_in_context? stage probe_sources))
					(or
						(stage_has_residual_outer_refs? stage)
						(or
							(literal_true? (coalesceNil (source_join_expr src) true))
							(or
								(not (stage_keys_are_input_local? stage))
								(stage_lookup_keys_resolve_in_sources?
									stage
									probe_sources
									default_alias)))))))))))

(define stage_output_source_ids (lambda (sources)
	(filter (map (coalesceNil sources '()) (lambda (src)
		(if (stage_output_relation? (source_relation src))
			(stage_output_relation_id (source_relation src))
			nil)))
		(lambda (stage_id) (not (nil? stage_id))))))

/* Invocation-local producers have a scoped ID, never a named cache.
A matching physical name alone cannot authorize adding their aggregates
to a maintained carrier. Resolve lifetime in the whole declaring scope. */
(define named_group_cache_source (lambda (catalog candidates src)
	(reduce (coalesceNil candidates '()) (lambda (found stage)
		(if (not (group_stage? stage)) found
			(begin
				(define cache (group_stage_cache stage))
				(if (and (equal? (group_cache_schema cache) (source_schema src))
					(equal? (group_cache_relation cache) (source_relation src))
					(not (invocation_group_stage? catalog stage)))
					(if (nil? found) stage (merge_group_prepare_stage found stage))
					found)))) nil)))

(define stage_for_group_cache_source (lambda (stages src)
	(if (scoped_stage_table_relation? (source_relation src))
		(stage_by_id stages (scoped_stage_table_id (source_relation src)))
		(not (physical_helper_relation? (source_relation src))) nil
		(not (lowering_catalog? stages)) (named_group_cache_source stages stages src)
		(expression_equal? (lowering_catalog_input_profile stages) 'caller) nil
		(begin
			(define local (if (lowering_catalog_linear_count? (count (nth stages 1)))
				(named_group_cache_source stages (nth stages 1) src)
				(get_assoc (lowering_catalog_group_cache_index stages)
					(stage_dependency_group_cache_key (source_schema src) (source_relation src)))))
			(if (not (nil? local)) local
				(begin
					(define parent (lowering_catalog_parent stages))
					(if (lowering_catalog? parent) (stage_for_group_cache_source parent src) nil)))))))

(define group_cache_stages_from_sources (lambda (stages sources)
	(filter (map (coalesceNil sources '()) (lambda (src)
		(stage_for_group_cache_source stages src)))
		(lambda (stage) (not (nil? stage))))))

/* Eager preparation removes work, not declarations. A remaining consumer
may still depend on an eager stage when proving that its output is reusable.
Resolve scoped IDs only among the remaining candidates, and classify named
carriers in the same complete scope used for the eager selection. */
(define lazy_group_cache_stages (lambda (catalog candidates sources) (begin
	(define index (once (lambda () (named_group_cache_index catalog candidates))))
	(filter (map sources (lambda (src) (begin
		(define relation (source_relation src))
		(if (scoped_stage_table_relation? relation)
			(stage_by_id candidates (scoped_stage_table_id relation))
			(not (physical_helper_relation? relation)) nil
			(lowering_catalog_linear_count? (count candidates))
			(named_group_cache_source catalog candidates src)
			(get_assoc (index) (stage_dependency_group_cache_key (source_schema src) relation))))))
		(lambda (stage) (not (nil? stage)))))))

(define stage_dependency_id_index (lambda (stages)
	(if (lowering_catalog? stages)
		(if (lowering_catalog? (lowering_catalog_parent stages))
			(stage_dependency_id_index (lowering_catalog_stages stages))
			(lowering_catalog_id_index stages))
		(reduce (coalesceNil stages '()) (lambda (index stage)
			(if (group_stage? stage)
				(set_assoc index (gs_id stage) stage)
				index)) '()))))

(define stage_dependency_group_cache_key (lambda (schema relation)
	(list schema relation)))

(define named_group_cache_index (lambda (catalog candidates)
	(reduce (coalesceNil candidates '()) (lambda (index stage)
		(if (or (not (group_stage? stage)) (invocation_group_stage? catalog stage))
			index
			(begin
				(define cache (group_stage_cache stage))
				(define key (stage_dependency_group_cache_key
					(group_cache_schema cache) (group_cache_relation cache)))
				(define previous (get_assoc index key))
				/* A physical source no longer names an individual logical
				consumer. Its prepare must retain every aggregate extension. */
				(set_assoc index key (if (nil? previous) stage
					(merge_group_prepare_stage previous stage)))))) '())))

(define stage_dependency_group_cache_index (lambda (stages)
	(if (not (lowering_catalog? stages)) (named_group_cache_index stages stages)
		(lowering_catalog? (lowering_catalog_parent stages))
		(named_group_cache_index stages (lowering_catalog_stages stages))
		(lowering_catalog_group_cache_index stages))))

(define stage_dependencies_from_output_sources (lambda (id_index sources)
	(unique_stages_by_id (filter (map (coalesceNil sources '()) (lambda (src)
		(begin
			(define relation (source_relation src))
			(if (stage_output_relation? relation)
				(get_assoc id_index (stage_output_relation_id relation))
				nil))))
		(lambda (stage) (not (nil? stage)))))))

(define group_stage_direct_dependencies_using_indexes (lambda (id_index group_cache_index stage)
	(begin
		(define input (gs_input stage))
		(if (query_block? input)
			(unique_stages_by_id (merge (list
				(qb_stages input)
				(stage_dependencies_from_output_sources id_index (qb_sources input)))))
			(if (source_is_base_table? input)
				(begin
					(define group_cache_key (stage_dependency_group_cache_key
						(source_schema input)
						(source_relation input)))
					(define group_cache_stage (get_assoc group_cache_index group_cache_key))
					(if (not (nil? group_cache_stage))
						(list group_cache_stage)
						'()))
				'())))))

(define stage_dependency_graph (lambda (stages)
	(begin
		(define available_stages (unique_stages_by_id (lowering_catalog_stages stages)))
		(define id_index (stage_dependency_id_index stages))
		/* Logical dependencies use stage-output IDs. Physical carrier names
		are relevant only after a stage input has actually been lowered. */
		(define needs_group_cache_index (reduce available_stages (lambda (found stage)
			(or found (and (group_stage? stage)
				(source_is_base_table? (gs_input stage))
				(physical_helper_relation? (source_relation (gs_input stage)))))) false))
		(define group_cache_index (if needs_group_cache_index
			(stage_dependency_group_cache_index stages) '()))
		(reduce available_stages (lambda (graph stage)
			(set_assoc graph (logical_stage_key stage)
				(if (group_stage? stage)
					(group_stage_direct_dependencies_using_indexes id_index group_cache_index stage)
					'()))) '()))))

(define stage_dependency_closure_index_visit (lambda (graph stage states closures)
	(begin
		(define key (logical_stage_key stage))
		(define state (if (has_assoc? states key) (states key) nil))
		(if (equal? state (quote visiting))
			(neumann_fail "build_queryplan" (concat "cyclic physical stage dependency " key))
			true)
		(if (has_assoc? closures key)
			(list (closures key) states closures)
			(begin
				(define nested (reduce (if (has_assoc? graph key) (graph key) '()) (lambda (acc dependency)
					(begin
						(define result (stage_dependency_closure_index_visit
							graph dependency (nth acc 1) (nth acc 2)))
						(list
							(merge (list (nth acc 0) (nth result 0)))
							(nth result 1)
							(nth result 2))))
					(list '() (set_assoc states key (quote visiting)) closures)))
				(define closure (unique_stages_by_id (cons stage (nth nested 0))))
				(list
					closure
					(set_assoc (nth nested 1) key (quote done))
					(set_assoc (nth nested 2) key closure)))))))

(define stage_dependency_closure_index_using_graph (lambda (graph stages)
	(nth (reduce (coalesceNil stages '()) (lambda (acc stage)
		(begin
			(define result (stage_dependency_closure_index_visit graph stage (nth acc 0) (nth acc 1)))
			(list (nth result 1) (nth result 2))))
		(list '() '())) 1)))

(define stage_dependency_closure_using_graph (lambda (graph stage)
	(nth (stage_dependency_closure_index_visit graph stage '() '()) 0)))

/* Resolve executable stage-output leaves without changing the prepare graph.
Choice and iteration children retain their own lazy execution boundaries. */
(define query_result_reusable_using_stages? (lambda (stages node)
	(lowering_catalog_result_reusable? stages node false)))

/* Some leaf eligibility owners receive a stage rather than its surrounding
catalog. Its explicitly published lowering/probe catalogs supply that scope;
unresolved executable references remain non-reusable in the common visitor. */
(define stage_result_reusable? (lambda (stage)
	(and (group_stage? stage) (begin
		/* Retain the actual directory's lexical owners and lazy metadata.
		Discovery/probe receipts only complete missing dependencies; flattening
		them together could overwrite the selected same-ID declaration. */
		(define catalog (reduce (list
			(qassoc_get (gs_facts stage) 'stage_catalog nil)
			(qassoc_get (gs_facts stage) 'probe_catalog nil))
			(lambda (catalog extra)
				(if (or (nil? extra) (identical? extra catalog)) catalog (begin
					(define missing (filter (coalesceNil (lowering_catalog_stages extra) '())
						(lambda (dependency) (if (group_stage? dependency)
							(and (not (equal? (gs_id dependency) (gs_id stage)))
								(nil? (stage_by_id catalog (gs_id dependency)))) true))))
					(if (empty_list? missing) catalog
						(lowering_catalog_with_local_stages catalog missing)))))
			(group_stage_lowering_catalog stage)))
		(query_result_reusable_using_stages? catalog stage)))))

(define stage_dependency_closure_many_using_graph (lambda (graph stages)
	(begin
		(define roots (coalesceNil stages '()))
		(define closures (stage_dependency_closure_index_using_graph graph roots))
		(unique_stages_by_id (merge (map roots (lambda (stage)
			(get_assoc closures (logical_stage_key stage)))))))))

(define expr_probe_stages (lambda (expr)
	(match expr
		((symbol scalar_first_probe) stage _requested_col)
		(list stage)
		((quote scalar_first_probe) stage _requested_col)
		(list stage)
		((symbol scalar_first_probe) stage _requested_col stages)
		(merge_unique (list (list stage) stages))
		((quote scalar_first_probe) stage _requested_col stages)
		(merge_unique (list (list stage) stages))
		((symbol scalar_aggregate_probe) stage _requested_col)
		(list stage)
		((quote scalar_aggregate_probe) stage _requested_col)
		(list stage)
		((symbol scalar_cardinality_probe) stage _requested_col)
		(list stage)
		((quote scalar_cardinality_probe) stage _requested_col)
		(list stage)
		((symbol grouped_scalar_top) stage)
		(list stage)
		((quote grouped_scalar_top) stage)
		(list stage)
		(cons _head tail)
		(merge_unique (map tail expr_probe_stages))
		_ '())))

(define physical_scalar_truth_plan_stages (lambda (plan)
	(if (nil? plan)
		'()
		(begin
			(define probe (physical_scalar_truth_plan_probe plan))
			(if (nil? probe) '() (list (car probe)))))))

(define query_block_probe_expr_stages (lambda (block)
	(merge_unique (list
		(expr_probe_stages (qb_sources block))
		(expr_probe_stages (qb_fields block))
		(expr_probe_stages (qb_where block))
		(expr_probe_stages (qb_having block))
		(expr_probe_stages (qb_order block))
		(expr_probe_stages (qb_hidden block))))))

(define query_block_stage_catalog (lambda (block)
	(qassoc_get (qb_facts block) (quote stage_catalog) (qb_stages block))))

(define query_block_lowering_catalog (lambda (block)
	(qassoc_get (qb_facts block) (quote lowering_catalog) nil)))

(define query_block_stage_lookup (lambda (block)
	(coalesceNil (query_block_lowering_catalog block) (query_block_stage_catalog block))))

(define query_block_facts_with_stage_catalog (lambda (block stages)
	(qassoc_set (qb_facts block) (quote stage_catalog) stages)))

(define query_block_facts_with_lowering_catalog (lambda (block stages catalog)
	(if (lowering_catalog? catalog)
		(qassoc_set
			(query_block_facts_with_stage_catalog block stages)
			(quote lowering_catalog)
			catalog)
		/* A plain selected list supersedes an older indexed view too. */
		(qassoc_set_without (qb_facts block) (quote stage_catalog) stages (quote lowering_catalog)))))

(define query_block_with_stage_catalog (lambda (block stages catalog)
	(make_query_block
		(qb_schema block)
		(qb_sources block)
		(qb_fields block)
		(qb_where block)
		(qb_group block)
		(qb_having block)
		(qb_order block)
		(qb_limit block)
		(qb_offset block)
		(qb_hidden block)
		(qb_stages block)
		(query_block_facts_with_lowering_catalog block stages catalog))))

(define group_stage_with_lowering_catalog (lambda (stage catalog)
	(if (not (group_stage? stage))
		stage
		(begin
			/* Do not derive a carrier while merely cataloging logical alternatives.
			The cost model may lower only a small subset to group keytables; their
			canonical physical names are computed lazily by group_stage_cache. */
			(group_stage_with_facts stage
				(if (lowering_catalog? catalog)
					(qassoc_set_without (gs_facts stage) (quote lowering_catalog) catalog (quote stage_catalog))
					(qassoc_set (gs_facts stage) (quote stage_catalog) catalog)))))))

/* Synthetic groups are built after the block's stages were catalogued.
Preparation and the final scan must see the same caller transaction. */
(define physical_group_for_block (lambda (block stage)
	(begin
		(define catalog (query_block_lowering_catalog block))
		(if (lowering_catalog_caller_input? catalog)
			(group_stage_with_lowering_catalog stage catalog)
			stage))))

(define stages_with_canonical_group_caches (lambda (stages signatures)
	/* A shared physical name does not authorize sharing the descriptor's
	query-local dimension expressions. Bind each use in its own source scope. */
	(map stages (lambda (stage)
		(if (not (group_stage? stage)) stage
			(group_stage_with_facts stage
				(qassoc_set (qassoc_set (gs_facts stage) (quote group_cache)
					(get_assoc signatures (concat (gs_id stage) ":cache")))
					/* Keep compile-only dictionaries behind a handle: probes are also
					immutable expression keys and must not embed mutable FastDicts. */
					(quote cache_identity_index) (lambda () signatures))))))))

(define stage_shared_prepare? (lambda (stage)
	(and (group_stage? stage)
		(qassoc_get (gs_facts stage) (quote shared_prepare) false)
		(not (invocation_group_stage? (group_stage_lowering_catalog stage) stage))
		(stage_result_reusable? stage))))

(define stages_with_shared_prepare_facts (lambda (stages)
	(begin
		(define catalog (make_indexed_lowering_catalog stages nil))
		(define dependency_graph (stage_dependency_graph catalog))
		/* Preserve declaration order and distinguish same-ID variants.
		Only a closed, maintained producer contributes a carrier key. */
		(define keys (map stages (lambda (stage)
			(if (closed_group_prepare_stage? catalog dependency_graph stage)
				(maintained_group_prepare_signature stage) nil))))
		(define counts (reduce keys (lambda (found key)
			(if (nil? key) found
				(set_assoc found key (+ 1 (coalesceNil (get_assoc found key) 0))))) '()))
		(mapIndex stages (lambda (i stage) (begin
			(define key (nth keys i))
			(if (nil? key) stage
				(if (> (get_assoc counts key) 1)
					(group_stage_with_facts stage
						(qassoc_set (gs_facts stage) (quote shared_prepare) true))
					stage))))))))

/* Collections which predate a query-block lookup still carry the existing
physical handle on each selected stage. A selected cohort must never mix
input owners; the first actual handle owns the complete immutable directory. */
(define group_stages_lowering_catalog (lambda (stages)
	(reduce (lowering_catalog_stages stages) (lambda (catalog stage)
		(if (not (nil? catalog)) catalog
			(if (group_stage? stage) (group_stage_lowering_catalog stage) nil))) nil)))

(define group_stage_lowering_catalog (lambda (stage)
	(coalesceNil (qassoc_get (gs_facts stage) 'lowering_catalog nil)
		(begin (define catalog (qassoc_get (gs_facts stage) 'stage_catalog nil))
			(if (lowering_catalog? catalog) catalog nil)))))

/* A closed single-table group can use either the query-local group builder
or the existing maintained keytable. Keep this physical choice out of logical
IR and make it before canonical cache identities are assigned to consumers. */
(define group_relation_input_choice (lambda (stage block planning_session)
	(begin
		(define input (if (group_stage? stage) (direct_group_probe_input stage) nil))
		(define src (if (nil? input) nil (car (qb_sources input))))
		(define consumer (find (qb_sources block) (lambda (candidate)
			(and (stage_output_relation? (source_relation candidate))
				(equal? (stage_output_relation_id (source_relation candidate)) (gs_id stage)))) nil))
		(if (or (nil? src) (or (nil? consumer) (or (source_outer? consumer)
			(or (source_outer? src) (or (not (nil? (source_join_expr src)))
				(or (empty_list? (gs_keys stage)) (or (not (empty_list? (gs_domain stage)))
					(or (not (empty_list? (expr_probe_stages stage)))
						(or (not (empty_list? (query_expr_session_reads stage)))
							(not (expr_only_refs_alias? nil (source_alias src) input))))))))))) stage
			(begin
				(define rows (planner_source_row_count src))
				(define width (count (gs_aggregates stage)))
				(define candidate (make_group_stage (gs_id stage) src (gs_domain stage) (gs_keys stage)
					(gs_aggregates stage) (gs_having stage) (gs_output stage) (gs_order stage) (gs_limit stage) (gs_offset stage)
					(qassoc_set_without (gs_facts stage) (quote condition)
						(combine_where (qassoc_get (gs_facts stage) (quote condition) true) (qb_where input)) (quote group_cache))))
				(define work (* (coalesceNil rows 0) (+ planner_membership_scan_row_ns
					(* width planner_membership_map_column_row_ns))))
				(define query_ns (+ planner_group_relation_startup_ns work
					(* (coalesceNil rows 0) planner_group_relation_build_row_ns)))
				(define cache_ns (+ planner_membership_group_cache_startup_ns work
					(* (coalesceNil rows 0) planner_membership_group_cache_build_row_ns)))
				(define normal (if (and (number? rows) (< cache_ns query_ns)) "base_group_cache" "query_group"))
				(define decision (concat "group_relation_input:" (gs_id stage)))
				(define chosen (planner_physical_choice decision normal '("query_group" "base_group_cache") planning_session))
				(planner_record_physical_decision (list
					(list "decision" "group_relation_input") (list "decision_id" decision)
					(list "chosen" chosen) (list "normally_chosen" normal)
					(list "selection" (if (nil? (planner_physical_override decision planning_session)) "cost" "calibration_override"))
					(list "cache_relation" (group_stage_cache_relation candidate))
					(list "reason" "closed_group_lowest_build_cost")
					(list "inputs" (list (list "input_rows" rows) (list "aggregate_width" width)))
					(list "alternatives" (map (list (list "query_group" query_ns) (list "base_group_cache" cache_ns))
						(lambda (entry) (list (list "plan" (car entry))
							(list "cost" (planner_cost_explain (planner_cost (cadr entry) 0 0 0 0 0 0 0 0 0.5)))))))) planning_session)
				(if (equal? chosen "base_group_cache") candidate stage))))))

/* The grouped relation is already a required prefix of every carrier plan.
Observe its filtered cardinality only when avoiding repeated probes can pay
for that scan. The same prepared table is reused by every guarded variant. */
(define group_join_observation_stage (lambda (stage block stages graph planning_session)
	(begin
		(define src (find (qb_sources block) (lambda (src)
			(and (stage_output_relation? (source_relation src))
				(equal? (stage_output_relation_id (source_relation src)) (gs_id stage)))) nil))
		(define raw_input (if (group_stage? stage) (gs_input stage) nil))
		(define input (if (and (not (nil? raw_input)) (source_is_base_table? raw_input))
			(make_query_block (source_schema raw_input) (list raw_input) '() true '() nil '() nil nil '() '() '()) raw_input))
		(define eligible (and (not (nil? src)) (and (group_stage? stage)
			(and (empty_list? (gs_domain stage)) (and (not (empty_list? (gs_keys stage)))
				(and (nil? (gs_limit stage)) (and (nil? (gs_offset stage))
					(and (query_block? input) (and (single_source? (qb_sources input))
						(and (source_is_base_table? (car (qb_sources input)))
							(and (empty_list? (qb_stages input)) (empty_list? (expr_probe_stages input)))))))))))))
		(if (not eligible) stage
			(begin
				(define predicates (join_optimizer_local_predicates graph (source_alias src)))
				(define decision (join_group_observation_id stages src predicates))
				(define input_rows (planner_stage_input_rows input))
				(define probe_rows (direct_group_join_tree_invocations
					(query_block_join_plan block (qb_sources block)) (source_alias src) (qb_sources block) stages 1))
				/* A learned variant must keep producing its own observation even after
				that observation has moved the group to the first leaf. Otherwise the
				next request would lose the evidence on which its order depends. */
				(define observed (and (not (nil? decision))
					(number? (planner_queryplan_observed_metric decision planning_session))))
				(define scan_ns (+ planner_membership_scan_invocation_ns
					(* (coalesceNil input_rows 0) planner_membership_scan_row_ns)))
				(define probe_ns (* (coalesceNil probe_rows 0) planner_group_relation_probe_ns))
				(if (or (nil? decision) (or (empty_list? predicates)
					(or (not (number? input_rows)) (and (not observed) (or (<= (coalesceNil probe_rows 0) 1)
						(>= scan_ns probe_ns)))))) stage
					(begin
						(define carrier (list (source_alias src) (group_stage_cache_schema stage) (group_stage_cache_relation stage) false nil nil))
						(define condition (reduce predicates (lambda (condition entry)
							(combine_where condition (qassoc_get entry (quote predicate) true))) true))
						(define cols (extract_columns_for_alias carrier condition))
						(define metric (compile_scan_plan (quote scan) (quote tx)
							(quote __queryplan_observed_value) (list (quote quote) cols)
							(list (quote lambda) (map cols (lambda (col) (symbol (concat (source_alias carrier) "." col))))
								(lower_column_expr_for_alias carrier condition))
							(list (quote quote) '())
							(scan_mapreduce_expr '() (quote +) 1) 0 (quote +) false))
						(define observation_catalog (lowering_catalog_rebind (group_stage_lowering_catalog stage) stages))
						(define producer (list (quote !begin)
							(lower_group_stage_prepare_using observation_catalog observation_catalog stage true nil)
							(group_stage_table_expr observation_catalog stage)))
						(define keys (planner_register_queryplan_observation decision producer metric planning_session))
						(planner_record_physical_decision (list (list "decision" "group_join_observation")
							(list "decision_id" decision) (list "chosen" "shared_group_cardinality")
							(list "selection" "cost") (list "scan_ns" scan_ns) (list "probe_ns" probe_ns)
							(list "reason" "required_group_prefix_reused_before_guard_dispatch")) planning_session)
						(if (nil? keys) stage (group_stage_with_facts stage
							(qassoc_set (gs_facts stage) (quote group_join_observation) (car keys)))))))))))

(define query_block_with_full_stage_catalog_using (lambda (block stages)
	(begin
		(define planning_session (planner_context_session (qb_facts block)))
		(define inherited (query_block_lowering_catalog block))
		(define stages (map stages (lambda (stage)
			(group_relation_input_choice
				(if (nil? (lowering_catalog_input_profile inherited)) stage
					(group_stage_with_lowering_catalog stage inherited)) block planning_session))))
		(define signatures (group_cache_identity_index stages))
		/* Catalog lookups must return the same annotated immutable stage instances
		that root lowering sees; otherwise nested probe copies derive old names. */
		(define canonical_stages (stages_with_shared_prepare_facts
			(stages_with_canonical_group_caches stages signatures)))
		/* Attach the compile-only handle after semantic signatures and canonical
		cache names are complete. Physical expression decisions nested in a stage
		can then participate in EXPLAIN CALIBRATE without changing its identity. */
		(define graph (extract_join_hypergraph block))
		(define observed_stages (map canonical_stages (lambda (stage)
			(group_join_observation_stage stage block canonical_stages graph planning_session))))
		(define signature_stages (map observed_stages (lambda (stage)
			(begin
				(define prepared (if (or (scalar_cardinality_probe_stage? stage)
					(not (nil? (qassoc_get (gs_facts stage) (quote stable-aggregate-domain) nil)))
					(not (nil? (qassoc_get (gs_facts stage) (quote invariant-property-cover) nil)))
					(not (nil? (qassoc_get (gs_facts stage) (quote contribution-domain) nil))))
					(group_stage_with_physical_planning_session stage planning_session) stage))
				(if (nil? (qassoc_get (gs_facts stage) (quote contribution-domain) nil)) prepared
					(group_stage_with_facts prepared (qassoc_set (gs_facts prepared)
						(quote contribution_context_sources) (qb_sources block))))))))
		(define catalog (if (nil? (lowering_catalog_input_profile inherited))
			(make_lowering_catalog signature_stages)
			(begin
				(define input_catalog (lowering_catalog_rebind inherited signature_stages))
				(lowering_catalog_rebind input_catalog
					(map signature_stages (lambda (stage)
						(group_stage_with_lowering_catalog stage input_catalog)))))))
		(define cataloged_stages (map (qb_stages block) (lambda (stage)
			(begin
				(define cached (if (group_stage? stage) (stage_by_id catalog (gs_id stage)) nil))
				(group_stage_with_lowering_catalog
					(if (nil? cached) stage cached)
					catalog)))))
		(make_query_block
			(qb_schema block)
			(qb_sources block)
			(qb_fields block)
			(qb_where block)
			(qb_group block)
			(qb_having block)
			(qb_order block)
			(qb_limit block)
			(qb_offset block)
			(qb_hidden block)
			cataloged_stages
			(query_block_facts_with_lowering_catalog block signature_stages catalog)))))

(define query_block_with_full_stage_catalog (lambda (block)
	(begin
		(define stages (stage_catalog_with_nested (query_block_stage_catalog block)))
		/* Empty selections retire previous lookup entries. A physical caller
		still owns its input profile and materializer contracts without a local stage. */
		(if (and (empty_list? stages) (empty_list? (qb_stages block))) (begin
			(define inherited (query_block_lowering_catalog block))
			(query_block_with_stage_catalog block stages
				(if (and (nil? (lowering_catalog_input_profile inherited))
					(nil? (lowering_catalog_input_contracts inherited))) stages
					(lowering_catalog_rebind inherited stages))))
			(query_block_with_full_stage_catalog_using block stages)))))

(define stages_without_ids (lambda (stages ids)
	(filter (coalesceNil stages '()) (lambda (stage)
		(not (contains? ids (gs_id stage)))))))

(define scalar_probe_consumed_stages_many_using_graph (lambda (graph stages)
	(unique_stages_by_id (merge (list
		(filter (coalesceNil stages '()) (lambda (stage)
			(or (scalar_aggregate_probe_supported? stage) (scalar_cardinality_probe_supported? stage))))
		(stage_dependency_closure_many_using_graph graph
			(filter (coalesceNil stages '()) scalar_or_presence_probe_stage?)))))))

(define stage_id_set (lambda (stages)
	(reduce (coalesceNil stages '()) (lambda (ids stage)
		(set_assoc ids (gs_id stage) true)) '())))

(define stages_without_consumed_probes_using_graph (lambda (graph stages probe_stages)
	(begin
		(define consumed_ids (stage_id_set
			(scalar_probe_consumed_stages_many_using_graph graph probe_stages)))
		(filter (coalesceNil stages '()) (lambda (stage)
			(not (has_assoc? consumed_ids (gs_id stage))))))))

(define stages_without_probe_sources_using_graph (lambda (dependency_graph stage_lookup stages probe_sources)
	(begin
		(define consumed (stages_without_consumed_probes_using_graph dependency_graph stages
			(stage_outputs_from_sources_using stage_lookup probe_sources)))
		(define direct_ids (stage_output_source_ids (filter probe_sources (lambda (src)
			(not (nil? (direct_group_probe_stage_for_source stage_lookup src (list true))))))))
		(stages_without_ids consumed direct_ids))))

/* Consuming a scalar source must also close retained relational operands
which read its exports. Their actual free-column contract, rather than their
local declarations or saved catalogs, identifies those caller reads. The
existing derived substitution protects quotes and nested SQL alias binders. */
(define rewrite_retained_probe_source_relations (lambda (stages index default_alias sources)
	(if (empty_list? index) sources (map sources (lambda (source) (begin
		(define relation (source_relation source))
		(if (not (or (query_block? relation) (union_block? relation))) source
			(source_with_relation source (reduce (merge_unique (list (logical_relation_free_column_refs relation)))
				(lambda (current reference) (begin
					(define value (rewrite_scalar_first_probe_expr_using_index stages index default_alias reference))
					(if (expression_equal? value reference) current
						(rewrite_derived_ref (nth reference 1) (list (nth reference 3) value) current)))) relation)))))))))

(define query_block_probe_consumers (lambda (block)
	(list
		(qb_fields block)
		(qb_where block)
		(qb_group block)
		(qb_having block)
		(qb_order block)
		(qb_hidden block))))

/* A one-row aggregate over one unconditional parameter row is itself a
binding row. Keep that row when another selected probe reads its columns;
replacing both sources with independent expressions would lose the binding. */
(define scalar_probe_binding_row_stage? (lambda (stage) (begin
	(define input (if (group_stage? stage) (gs_input stage) nil))
	(define lookup (if (group_stage? stage) (qassoc_get (gs_facts stage) 'lookup-keys '()) '()))
	(and (scalar_aggregate_probe_supported? stage) (query_block? input)
		(if (empty_list? lookup)
			(or (empty_list? (gs_keys stage)) (expression_equal? (gs_keys stage) '(1)))
			(and (equal? (count lookup) (count (gs_keys stage)))
				(reduce (zip (gs_keys stage) lookup) (lambda (identity pair)
					(and identity (correlation_binding_identity? (car pair) (cadr pair)))) true)))
		(single_source? (qb_sources input)) (empty_list? (qb_stages input))
		(row_domain_relation? (source_relation (car (qb_sources input))))
		(or (literal_rows_relation? (source_relation (car (qb_sources input))))
			(single_source? (gs_aggregates stage)))
		(equal? (count (row_domain_data (source_relation (car (qb_sources input))))) 1)
		(literal_true? (coalesceNil (qb_where input) true))
		(literal_true? (coalesceNil (source_join_expr (car (qb_sources input))) true))
		(literal_true? (coalesceNil (gs_having stage) true))
		(nil? (gs_limit stage)) (nil? (gs_offset stage))
		(not (aggregates_need_finalize? (gs_aggregates stage)))
		(empty_list? (expr_probe_stages (gs_aggregates stage)))))))
(define scalar_probe_source_has_dependent? (lambda (stages source candidates)
	(not (nil? (find candidates (lambda (candidate)
		(and (not (equal? (source_alias source) (source_alias candidate)))
			(begin
				(define stage (source_stage_output_stage stages candidate))
				(and (group_stage? stage)
					(reduce (scalar_aggregate_probe_outer_exprs stage) (lambda (found expression)
						(or found (expr_refs_one_of_aliases? expression (list (source_alias source))))) false))))) nil)))))

/* A selected presence probe contributes one nullable scalar binding to its
LEFT-joined caller. Residual coordinates belong to that actual driver row;
they cannot be enumerated while preparing an independent group carrier. */
(define scalar_probe_caller_presence_source? (lambda (stages sources selected consumers default_alias source) (begin
	(define stage (source_stage_output_stage stages source))
	(if (not (and (presence_probe_stage? stage) (source_outer? source)
		(stage_has_residual_outer_refs? stage) (source_is_base_table? (gs_input stage))
		(equal? (gs_aggregates stage) (list aggregate_count_descriptor))
		(equal? (stage_result_max_rows_per_partition stage) 1)
		(equal? (count (gs_keys stage)) (count (qassoc_get (gs_facts stage) 'lookup-keys '()))))) false
		(begin
			(define selected_aliases (source_aliases selected))
			(define drivers (filter sources (lambda (candidate)
				(not (contains? selected_aliases (source_alias candidate))))))
			/* Key labels on an absent LEFT row are not scalar payloads. This binding
			profile is valid only when actual consumers observe the presence count. */
			(define others (filter sources (lambda (candidate)
				(not (equal? (source_alias source) (source_alias candidate))))))
			(define observed (collect_alias_col_refs_from_exprs (source_alias source)
				(merge (list consumers (map others source_join_expr)
					(merge (map selected (lambda (candidate) (begin
						(define consumer_stage (source_stage_output_stage stages candidate))
						(if (or (equal? (source_alias source) (source_alias candidate))
							(not (group_stage? consumer_stage))) '()
							(scalar_aggregate_probe_outer_exprs consumer_stage))))))))))
			(define count_col (group_stage_aggregate_column stage aggregate_count_descriptor))
			(and (scalar_probe_bindings_supported? stage)
				(scalar_probe_bindings_complete? stage drivers)
				(stage_lookup_keys_resolve_in_sources? stage drivers default_alias)
				(has_assoc? observed count_col)
				(reduce (extract_assoc observed (lambda (column _used) column))
					(lambda (valid column) (and valid (equal? column count_col))) true)))))))

/* Probe consumers still need the real relational row that supplies their
explicit domain coordinates. Preserve that source across successive rewrite
passes too: an already emitted marker owns the same caller dependency. */
/* Scalar substitution consumes values, not a mandatory join's filtering
authority. Compare only BOOLEAN predicate syntax against the complete lookup
condition already owned by the scalar probe. Unknown/residual ON predicates
retain their existing relation and null-extension boundary. */
(define probe_lookup_condition_terms (lambda (expression)
	(match expression
		((symbol sql_type_expr) body type _collation)
		(if (equal? (sql_datatype_name type) "BOOLEAN") (probe_lookup_condition_terms body) (list expression))
		(cons head tail)
		(if (expression_equal? head 'and)
			(merge (map tail probe_lookup_condition_terms)) (list expression))
		_ (if (literal_true? expression) '() (list expression)))))
/* Project this stage's actual input sources into the shared logical
D-label proof; no caller value or mutable physical handle is consulted. */
(define probe_stage_caller_identity_coordinate? (lambda (stage key value)
	(correlation_domain_binding_identity? key value (gs_domain stage)
		(stage_semantic_input_sources (gs_input stage)))))
(define probe_source_owns_lookup_condition? (lambda (stage source) (begin
	(define actual (probe_lookup_condition_terms (coalesceNil (source_join_expr source) true)))
	(define lookup (qassoc_get (gs_facts stage) 'lookup-keys '()))
	(define names (group_key_cols (gs_keys stage)))
	(define expected (probe_lookup_condition_terms
		(combine_where_terms (map (produceN (count lookup)) (lambda (index)
			(make_exists_stage_join_condition (source_alias source) (list (nth names index)) (list (nth lookup index))
				(or (expression_equal? (qassoc_get (gs_facts stage) 'nulls_not_distinct false) true)
					(probe_stage_caller_identity_coordinate? stage (nth (gs_keys stage) index) (nth lookup index)))))) true)))
	(and (equal? (count actual) (count expected))
		(reduce actual (lambda (owned term)
			(and owned (equal?
				(count (filter actual (lambda (candidate) (expression_equal? term candidate))))
				(count (filter expected (lambda (canonical) (expression_equal? term canonical))))))) true)))))
(define probe_source_consumption_preserves_rows? (lambda (stages source) (begin
	(define stage (coalesceNil (source_stage_output_stage stages source)
		(stage_for_group_cache_source stages source)))
	(if (not (group_stage? stage)) false
		/* Scoped/FIRST/presence producers keep their existing independent input,
		cardinality and complete-binding admission. This additional proof owns the
		generic keyed-aggregate fold, which is not by itself row-preserving. */
		(scoped_relational_program_stage? stage) true
		(not (scalar_aggregate_probe_supported? stage)) true
		(if (and
			(expression_equal? (qassoc_get (gs_facts stage) 'preserve_empty_domain false) true)
			/* Ordinary SQL equality does not rejoin a NULL coordinate. Only an
			actual NULL-safe lookup (including session identity) is total here. */
			(or (expression_equal? (qassoc_get (gs_facts stage) 'nulls_not_distinct false) true)
				(reduce (produceN (count (qassoc_get (gs_facts stage) 'lookup-keys '())))
					(lambda (total index) (begin
						(define key (nth (qassoc_get (gs_facts stage) 'lookup-keys '()) index))
						(and total (or (query_session_read? key)
							(probe_stage_caller_identity_coordinate? stage (nth (gs_keys stage) index) key))))) true)))
			(probe_source_owns_lookup_condition? stage source) false)))))

/* Copyright (C) 2026 Carl-Philip Hänsch
The global scalar aggregate owns an empty-input value; an ordinary keyed group
owns a possibly absent row. Projected consumption may erase only the former's
LEFT carrier, and only when its observed values have the same empty result.
COUNT's zero belongs to its existing coalesce read, not a raw nullable export. */
(define scalar_aggregate_projection_expr_preserves_empty? (lambda (stage source default_alias expr)
	(begin
		(define distinct_read (canonical_count_distinct_read_parts stage expr))
		(if (and (not (nil? distinct_read))
			(source_alias_matches? source default_alias (nth (car distinct_read) 1) (nth (car distinct_read) 2)))
			true
			(match expr
				((symbol quote) _datum) true
				((quote quote) _datum) true
				((symbol coalesceNil) ((symbol get_column) alias alias_ic column column_ic) default)
				(if (source_alias_matches? source default_alias alias alias_ic)
					(begin
						(define aggregate (scalar_first_probe_aggregate stage column))
						(and (not (nil? aggregate))
							(or (and (aggregate_count_like? aggregate)
								(expression_equal? (nth aggregate 2) 0) (expression_equal? default 0))
								(and (equal? (count aggregate) 3) (nil? (nth aggregate 2))))))
					true)
				((quote coalesceNil) ((quote get_column) alias alias_ic column column_ic) default)
				(scalar_aggregate_projection_expr_preserves_empty? stage source default_alias
					(list 'coalesceNil (list 'get_column alias alias_ic column column_ic) default))
				((symbol get_column) alias alias_ic column column_ic)
				(if (source_alias_matches? source default_alias alias alias_ic)
					(begin
						(define aggregate (scalar_first_probe_aggregate stage column))
						(and (not (nil? aggregate)) (equal? (count aggregate) 3)
							(nil? (nth aggregate 2))))
					true)
				((quote get_column) alias alias_ic column column_ic)
				(scalar_aggregate_projection_expr_preserves_empty? stage source default_alias
					(list 'get_column alias alias_ic column column_ic))
				(cons head tail)
				(if (and (symbol? head) (has? (list 'lambda 'query-block 'group-stage 'union-block
					'scalar_first_probe 'scalar_aggregate_probe 'scalar_cardinality_probe) head))
					(not (expr_refs_alias? default_alias (source_alias source) expr))
					(and (scalar_aggregate_projection_expr_preserves_empty? stage source default_alias head)
						(reduce tail (lambda (valid item)
							(and valid (scalar_aggregate_projection_expr_preserves_empty? stage source default_alias item))) true)))
				_ true)))))

(define scalar_aggregate_projection_source_preserves_rows? (lambda (stages block source)
	(scalar_aggregate_consumer_preserves_rows? stages block source false)))

/* A projected value can share its scalar aggregate stage with a WHERE read.
Only admit the filter after probe selection. Projection demand and overlap
checks still require an exclusively projected read. A direct scan in the
predicate must be independent of all active inputs and return the same
value on empty input as the nullable carrier it replaces. */
(define scalar_aggregate_consumer_preserves_rows? (lambda (stages block source allow_filter)
	(if (not (query_block? block)) false (begin
		(define stage (coalesceNil (source_stage_output_stage stages source)
			(stage_for_group_cache_source stages source)))
		(if (not (and (group_stage? stage) (scalar_aggregate_probe_supported? stage))) false (begin
			(define sources (qb_sources block))
			(define default_alias (qassoc_get (qb_facts block) 'default_alias
				(if (empty_list? sources) nil (source_alias (car sources)))))
			(define projected (extract_assoc (qb_fields block) (lambda (_name expression) expression)))
			(define blocked (merge (list
				(list (qb_having block) (qb_limit block) (qb_offset block))
				(qb_group block) (map (qb_order block) car)
				(extract_assoc (qb_hidden block) (lambda (_name expression) expression))
				(map (filter sources (lambda (other)
					(not (equal? (source_alias other) (source_alias source))))) source_join_expr))))
			(and
				(not (nil? (find sources (lambda (actual) (expression_equal? actual source)) nil)))
				(source_outer? source)
				(expression_equal? (qassoc_get (gs_facts stage) 'null_semantics nil) 'aggregate)
				(or (expression_equal? (qassoc_get (gs_facts stage) 'preserve_empty_domain false) true)
					(caller_bound_count_distinct_stage? stage))
				(expression_equal? (stage_result_max_rows_per_partition stage) 1)
				(empty_list? (gs_output stage)) (empty_list? (gs_order stage))
				(nil? (gs_limit stage)) (nil? (gs_offset stage))
				(probe_source_owns_lookup_condition? stage source)
				(empty_list? (qb_group block)) (nil? (qb_having block))
				(not (query_block_has_aggregates? block))
				(not (qassoc_get (qb_facts block) 'dml false))
				(not (reduce projected (lambda (window expression)
					(or window (expr_contains_window? expression))) false))
				(not (reduce (qb_stages block) (lambda (window candidate)
					(or window (window_stage? candidate) (orc_stage? candidate))) false))
				(reduce projected (lambda (valid expression)
					(and valid (scalar_aggregate_projection_expr_preserves_empty? stage source default_alias expression))) true)
				(reduce projected (lambda (used expression)
					(or used (expr_refs_alias? default_alias (source_alias source) expression))) false)
				(or (not (expr_refs_alias? default_alias (source_alias source) (qb_where block)))
					(and allow_filter
						(not (query_block? (gs_input stage)))
						(not (union_block? (gs_input stage)))
						(source_is_native_table? (gs_input stage))
						(not (probe_input_overlaps_sources? (gs_input stage) sources))
						(query_result_reusable_using_stages? stages stage)
						(scalar_aggregate_projection_expr_preserves_empty? stage source default_alias (qb_where block))))
				(not (reduce blocked (lambda (used expression)
					(or used (expr_refs_alias? default_alias (source_alias source) expression))) false)))))))))

/* Copyright (C) 2026 Carl-Philip Hänsch
Demand belongs to executable lexical operands, not embedded producer metadata.
0 means no read, 1 means conditional reads only, 2 means an eager read exists.
Only the first operand of a lazy selector is guaranteed at its value site;
its later conditions/arms/arguments retain their native short-circuit scope. */
(define scalar_aggregate_projection_expr_demand (lambda (source default_alias expr)
	(match expr
		((symbol quote) _datum) 0
		((quote quote) _datum) 0
		((symbol get_column) alias alias_ic _column _column_ic)
		(if (source_alias_matches? source default_alias alias alias_ic) 2 0)
		((quote get_column) alias alias_ic column column_ic)
		(scalar_aggregate_projection_expr_demand source default_alias
			(list 'get_column alias alias_ic column column_ic))
		((symbol sql_type_expr) expression _type _collation)
		(scalar_aggregate_projection_expr_demand source default_alias expression)
		(cons head tail)
		(if (and (symbol? head) (has? (list 'if 'and 'or 'coalesce 'coalesceNil) head))
			(if (empty_list? tail) 0
				(max (scalar_aggregate_projection_expr_demand source default_alias (car tail))
					(if (reduce (cdr tail) (lambda (read expression)
						(or read (> (scalar_aggregate_projection_expr_demand source default_alias expression) 0))) false) 1 0)))
			/* Opaque callable/producer bodies cannot establish a lazy value-site
			proof. Conservatively keep their reads eager in this classifier. */
			(and (symbol? head) (has? (list 'lambda 'query-block 'group-stage 'union-block
				'scalar_first_probe 'scalar_aggregate_probe 'scalar_cardinality_probe) head))
			(if (reduce tail (lambda (read expression)
				(or read (> (scalar_aggregate_projection_expr_demand source default_alias expression) 0))) false) 2 0)
			(reduce tail (lambda (demand expression)
				(max demand (scalar_aggregate_projection_expr_demand source default_alias expression)))
				(scalar_aggregate_projection_expr_demand source default_alias head)))
		_ 0)))

(define scalar_aggregate_projection_source_requires_demand? (lambda (stages block source)
	(if (not (scalar_aggregate_projection_source_preserves_rows? stages block source)) false (begin
		(define sources (qb_sources block))
		(define default_alias (qassoc_get (qb_facts block) 'default_alias
			(if (empty_list? sources) nil (source_alias (car sources)))))
		(expression_equal? (reduce (extract_assoc (qb_fields block) (lambda (_name expression) expression))
			(lambda (demand expression)
				(max demand (scalar_aggregate_projection_expr_demand source default_alias expression))) 0) 1)))))

(define probe_sources_without_caller_bindings (lambda (stages candidates block) (begin
	(define sources (qb_sources block))
	(define consumers (merge (list (query_block_probe_consumers block) (map sources source_join_expr))))
	(define emitted (merge_unique (map consumers expr_probe_stages)))
	(filter candidates (lambda (source)
		(if (or (probe_source_consumption_preserves_rows? stages source)
			(scalar_aggregate_consumer_preserves_rows? stages block source true))
			(not (or (scalar_probe_source_has_dependent? stages source candidates)
				(reduce emitted (lambda (needed stage)
					(or needed (and (group_stage? stage)
						(reduce (scalar_aggregate_probe_outer_exprs stage) (lambda (found expression)
							(or found (expr_refs_one_of_aliases? expression (list (source_alias source))))) false)))) false))) false))))))

(define scalar_probe_binding_row_source (lambda (stages sources default_alias source) (begin
	(define stage (source_stage_output_stage stages source))
	(define lookup (qassoc_get (gs_facts stage) 'lookup-keys '()))
	(define keys (if (empty_list? (gs_keys stage)) '(1) (gs_keys stage)))
	(define key_values (if (empty_list? lookup) '(1)
		(map lookup (lambda (key) (lower_column_expr_for_join sources default_alias key)))))
	(define aggregates (gs_aggregates stage))
	(define names (merge (list (group_key_cols keys) (group_stage_aggregate_columns stage))))
	(define values (merge (list key_values (map aggregates (lambda (aggregate)
		(if (presence_probe_stage? stage)
			/* Keep the existing presence producer in the driver callback. The
			logical LEFT JOIN's absent value is nil, rather than a count row. */
			(list 'if (lower_driver_membership_probe_expr sources default_alias stage
				(if (empty_list? lookup) nil (car lookup))) 1 nil)
			(lower_scalar_aggregate_probe_expr sources default_alias stage
				(group_stage_aggregate_column stage aggregate) (physical_query_tx_symbol))))))))
	(define row (merge (mapIndex names (lambda (index name) (list name (nth values index))))))
	(list (source_alias source) (source_schema source)
		(list 'parameter-rows names (list row) 'all)
		(source_outer? source) (source_join_expr source) (source_declarations source)))))

/* A stage-ID receipt is coarse: it may exclude preparation only after
all of that ID's actual stage-output sources have been consumed. Another alias
of the same canonical producer remains a genuine relational consumer. */
(define fully_consumed_probe_stage_ids (lambda (probe_sources retained_sources)
	(begin
		(define retained_ids (stage_output_source_ids retained_sources))
		(filter (stage_output_source_ids probe_sources) (lambda (id)
			(not (contains? retained_ids id)))))))


(define query_block_with_scalar_first_probes_using_graph (lambda (stages dependency_graph block)
	(begin
		(define stage_list (lowering_catalog_stages stages))
		(define sources (qb_sources block))
		(define default_alias (qassoc_get (qb_facts block) (quote default_alias) (if (empty_list? sources) nil (source_alias (car sources)))))
		(define consumers (query_block_probe_consumers block))
		(define prelimit_sources (prelimit_sources_for sources default_alias
			(coalesceNil (qb_where block) true) (coalesceNil (qb_order block) '())))
		(define prelimit_aliases (map prelimit_sources source_alias))
		(define dml_block (qassoc_get (qb_facts block) (quote dml) false))
		(define planning_session (planner_context_session (qb_facts block)))
		(define range_driver_sources (range_probe_driver_sources sources))
		(define range_probe_sources (filter sources (lambda (src)
			(and
				(stage_output_relation? (source_relation src))
				(begin
					(define stage (stage_by_id stages
						(stage_output_relation_id (source_relation src))))
					(and
						(or (scalar_aggregate_probe_supported? stage)
							(scalar_first_range_probe_stage? stage))
						(not (empty_list? (range_stage_domains stage)))
						(range_stage_has_cacheable_aggregate? stage)
						(range_stage_inputs_resolve_in_sources?
							stage range_driver_sources default_alias)
						(equal? (car (range_group_cache_selection
							range_driver_sources stage)) "range_group_cache")))))))
		(define eligible_probe_sources (lambda (limit_value)
			(filter (merge_unique (list
				(probe_output_sources_for_block
					stages sources default_alias limit_value (qb_where block) consumers planning_session block)
				range_probe_sources))
				(lambda (src)
					(or (not dml_block)
						(not (scalar_first_stage_output_source? stages src)))))))
		(define unbounded_probe_candidates (eligible_probe_sources nil))
		(define unbounded_probe_aliases (map unbounded_probe_candidates source_alias))
		(define probe_candidates (filter
			/* An absent LIMIT gives both consumers the same complete selection.
			The first pass already recorded its guards in this collector; retain
			the consumer filter without repeating that whole selection. */
			(if (nil? (qb_limit block)) unbounded_probe_candidates
				(eligible_probe_sources (qb_limit block)))
			(lambda (src)
				(or (not (contains? prelimit_aliases (source_alias src)))
					(contains? unbounded_probe_aliases (source_alias src))))))
		(define order_lookup (if (late_projection_candidate_block? block)
			(scalar_order_lookup_source stages sources default_alias (coalesceNil (qb_order block) '()))
			nil))
		(define retained_order_alias (if (or (nil? order_lookup) (nil? (nth order_lookup 0)))
			nil
			(source_alias (nth order_lookup 0))))
		(define selected_probe_sources (if (nil? retained_order_alias)
			probe_candidates
			(merge_unique (list probe_candidates (list (nth order_lookup 0))))))
		(define binding_sources (filter selected_probe_sources (lambda (source)
			(and (or (scalar_probe_binding_row_stage? (source_stage_output_stage stages source))
				(scalar_probe_caller_presence_source? stages sources selected_probe_sources
					consumers default_alias source))
				(scalar_probe_source_has_dependent? stages source selected_probe_sources)))))
		/* Lowered binding expressions no longer carry their logical stage leaf.
		Preserve its invocation effect on the resulting executable query. */
		(define binding_requires_fresh (reduce binding_sources (lambda (fresh source)
			(or fresh (not (query_result_reusable_using_stages? stages
				(source_stage_output_stage stages source))))) false))
		(define binding_aliases (source_aliases binding_sources))
		(define selected_probe_sources (filter selected_probe_sources (lambda (source)
			(not (contains? binding_aliases (source_alias source))))))
		(define selected_probe_sources
			(probe_sources_without_caller_bindings stages selected_probe_sources block))
		(define probe_sources
			(probe_sources_with_relational_driver sources selected_probe_sources
				(if (and (single_source? sources)
					(and (single_source? selected_probe_sources) (grouped_probe_consumer? block)))
					(partitioned_stage_output_sources stages selected_probe_sources)
					'())))
		(define probe_index (probe_stage_alias_index_using_graph
			stages dependency_graph probe_sources consumers sources default_alias (qb_where block) planning_session))
		(define rewritten_sources (rewrite_retained_probe_source_relations stages probe_index default_alias
			(rewrite_scalar_first_probe_sources_using_index stages
				(map sources (lambda (source) (if (contains? binding_aliases (source_alias source))
					(scalar_probe_binding_row_source stages sources default_alias source) source)))
				probe_index default_alias)))
		(define retained_sources (sources_without_probe_outputs rewritten_sources probe_sources))
		(define consumed_ids (fully_consumed_probe_stage_ids probe_sources retained_sources))
		(make_query_block
			(qb_schema block)
			retained_sources
			(rewrite_scalar_first_probe_fields_using_index stages probe_index default_alias (qb_fields block))
			(rewrite_scalar_first_probe_expr_using_index stages probe_index default_alias (qb_where block))
			(map (qb_group block) (lambda (key)
				(rewrite_scalar_first_probe_expr_using_index stages probe_index default_alias key)))
			(rewrite_scalar_first_probe_expr_using_index stages probe_index default_alias (qb_having block))
			(rewrite_scalar_first_probe_order_using_index stages probe_index default_alias (qb_order block))
			(qb_limit block)
			(qb_offset block)
			(rewrite_scalar_first_probe_fields_using_index stages probe_index default_alias (qb_hidden block))
			(stages_without_ids (stages_without_probe_sources_using_graph
				dependency_graph stages (qb_stages block) probe_sources)
				(stage_output_source_ids binding_sources))
			(join_optimizer_facts_without_aliases
				(qassoc_set
					(if binding_requires_fresh
						(qassoc_set (query_block_facts_with_stage_catalog block stage_list) 'fresh_invocation true)
						(query_block_facts_with_stage_catalog block stage_list))
					'consumed_probe_stage_ids (merge_unique (list
						(qassoc_get (qb_facts block) 'consumed_probe_stage_ids '()) consumed_ids)))
				(map probe_sources source_alias))))))

(define query_block_with_scalar_first_probes_using (lambda (stages block)
	(query_block_with_scalar_first_probes_using_graph
		stages (stage_dependency_graph stages) block)))

/* This rewrite only consumes the probe sources selected by its caller. Selection
is deliberately separate: dominance may choose a bounded owned probe immediately,
while cardinality-dependent alternatives must arrive through their cost decision
and recompile guard. Keeping this helper policy-free prevents a local query shape
from silently overriding the physical planner. */
(define query_block_with_selected_probe_sources_using (lambda (stages probe_sources block)
	(begin
		(define sources (qb_sources block))
		/* Shape support does not attest a caller-selected consumer. These new
		QB layouts need the same actual projected-row proof even when a nested
		producer selected them explicitly. Refuse before rewriting or retiring
		prepare IDs; silently dropping a requested source would lose its owner. */
		(map probe_sources (lambda (source) (begin
			(define stage (coalesceNil (source_stage_output_stage stages source)
				(stage_for_group_cache_source stages source)))
			(if (and (group_stage? stage)
				(or (scalar_first_merged_projection_contract? stage)
					(and (query_block? (gs_input stage))
						(scalar_cardinality_probe_contract? stage)
						(not (scalar_cardinality_probe_stage? stage)))))
				(if (bounded_scalar_qb_projection_consumer? stages block source stage
					(filter sources (lambda (candidate)
						(not (equal? (source_alias candidate) (source_alias source)))))) true
					(neumann_fail "build_queryplan"
						"bounded scalar QB source requires its projected caller consumer")) true))))
		(define probe_sources (probe_sources_without_caller_bindings
			stages probe_sources block))
		(define selected_probe_sources
			(probe_sources_with_relational_driver sources probe_sources
				(if (and (single_source? sources)
					(and (single_source? probe_sources) (grouped_probe_consumer? block)))
					(partitioned_stage_output_sources stages probe_sources)
					'())))
		(define default_alias (qassoc_get (qb_facts block) (quote default_alias) (if (empty_list? sources) nil (source_alias (car sources)))))
		/* One selected-probe directory owns every rewritten consumer, including
		its compile context. Rebuilding per expression would lose that owner. */
		(define probe_index (probe_stage_alias_index stages selected_probe_sources
			(query_block_probe_consumers block) (planner_context_session (qb_facts block))))
		(define rewritten_sources (rewrite_retained_probe_source_relations stages probe_index default_alias
			(rewrite_scalar_first_probe_sources_using_index stages sources probe_index default_alias)))
		(make_query_block
			(qb_schema block)
			/* probe_sources is the caller's already costed and semantics-checked
			selection. Do not rerun the unbounded cache heuristic while removing it. */
			(sources_without_probe_outputs rewritten_sources selected_probe_sources)
			(rewrite_scalar_first_probe_fields_using_index stages probe_index default_alias (qb_fields block))
			(rewrite_scalar_first_probe_expr_using_index stages probe_index default_alias (qb_where block))
			(map (qb_group block) (lambda (key)
				(rewrite_scalar_first_probe_expr_using_index stages probe_index default_alias key)))
			(rewrite_scalar_first_probe_expr_using_index stages probe_index default_alias (qb_having block))
			(rewrite_scalar_first_probe_order_using_index stages probe_index default_alias (qb_order block))
			(qb_limit block)
			(qb_offset block)
			(rewrite_scalar_first_probe_fields_using_index stages probe_index default_alias (qb_hidden block))
			(qb_stages block)
			(join_optimizer_facts_without_aliases
				(qassoc_set
					(qb_facts block)
					(quote consumed_probe_stage_ids)
					(merge_unique (list
						(qassoc_get (qb_facts block) (quote consumed_probe_stage_ids) '())
						(stage_output_source_ids selected_probe_sources))))
				(map selected_probe_sources source_alias))))))

/* Consumption facts retain earlier stage IDs too. A particular source was
consumed only when its actual alias also disappeared from this block. */

(define consumed_probe_sources_for_block (lambda (block sources)
	(begin
		(define consumed (qassoc_get (qb_facts block) 'consumed_probe_stage_ids '()))
		(define retained (source_aliases (qb_sources block)))
		(filter sources (lambda (src)
			(and (not (contains? retained (source_alias src)))
				(contains? consumed (stage_output_relation_id (source_relation src)))))))))

(define query_block_with_presence_probes_using (lambda (stages block allow_unbounded)
	(begin
		(define sources (qb_sources block))
		(define default_alias (qassoc_get (qb_facts block) (quote default_alias) (if (empty_list? sources) nil (source_alias (car sources)))))
		(query_block_with_selected_probe_sources_using
			stages
			(presence_probe_output_sources stages sources default_alias allow_unbounded)
			block))))

(define query_block_without_stages_after_prepare_using (lambda (stages block)
	(begin
		(define available_stages (if (lowering_catalog? stages)
			(lowering_catalog_stages stages)
			(unique_stages_by_id (merge (list stages (qb_stages block))))))
		(define stage_lookup (if (lowering_catalog? stages) stages available_stages))
		(define rewritten (query_block_with_scalar_first_probes_using stage_lookup block))
		/* Membership has one physical-choice owner, before preparation. Repeating
		that choice here can turn nested scalar dependencies into a second carrier
		graph. Predicate placement is synchronized when the original choice is made,
		so any surviving canonical marker is an invariant violation. */
		(if (expr_contains_membership_truth? (qb_where rewritten))
			(neumann_fail "build_queryplan"
				"logical membership marker survived physical choice") true)
		(make_query_block
			(qb_schema rewritten)
			(physicalize_stage_output_sources stage_lookup (qb_sources rewritten))
			(qb_fields rewritten)
			(qb_where rewritten)
			(qb_group rewritten)
			(qb_having rewritten)
			(qb_order rewritten)
			(qb_limit rewritten)
			(qb_offset rewritten)
			(qb_hidden rewritten)
			'()
			(query_block_facts_with_stage_catalog rewritten available_stages)))))

(define group_stage_with_eager_prepared_metadata (lambda (stage)
	(if (not (group_stage? stage))
		stage
		(make_group_stage
			(gs_id stage)
			(gs_input stage)
			(gs_domain stage)
			(gs_keys stage)
			(gs_aggregates stage)
			(gs_having stage)
			(gs_output stage)
			(gs_order stage)
			(gs_limit stage)
			(gs_offset stage)
			(qassoc_set (gs_facts stage) (quote eager_prepared) true)))))

(define query_block_without_stages_after_eager_prepare_using (lambda (stages block)
	(begin
		(define available_stages (if (lowering_catalog? stages)
			(lowering_catalog_stages stages)
			(unique_stages_by_id (merge (list stages (qb_stages block))))))
		(define stage_lookup (if (lowering_catalog? stages) stages available_stages))
		(define source_stages (unique_stages_by_id (merge (list
			(available_stage_outputs_from_sources_using stage_lookup (qb_sources block))
			(group_cache_stages_from_sources stage_lookup (qb_sources block))))))
		(make_query_block
			(qb_schema block)
			(physicalize_stage_output_sources stage_lookup (qb_sources block))
			(qb_fields block)
			(qb_where block)
			(qb_group block)
			(qb_having block)
			(qb_order block)
			(qb_limit block)
			(qb_offset block)
			(qb_hidden block)
			'()
			(query_block_facts_with_stage_catalog block
				(map source_stages group_stage_with_eager_prepared_metadata))))))

(define query_block_without_stages_after_eager_prepare_with_constant_scalars_first (lambda (stages block)
	(begin
		(define available_stages (if (lowering_catalog? stages)
			(lowering_catalog_stages stages)
			(unique_stages_by_id (merge (list stages (qb_stages block))))))
		(define stage_lookup (if (lowering_catalog? stages) stages available_stages))
		(make_query_block
			(qb_schema block)
			(physicalize_stage_output_sources stage_lookup (qb_sources block))
			(qb_fields block)
			(qb_where block)
			(qb_group block)
			(qb_having block)
			(qb_order block)
			(qb_limit block)
			(qb_offset block)
			(qb_hidden block)
			'()
			(qb_facts block)))))

(define query_block_with_probe_markers_using_graph (lambda (stages dependency_graph block allow_unbounded_presence)
	(begin
		(define available_stages (if (lowering_catalog? stages)
			(lowering_catalog_stages stages)
			(unique_stages_by_id (merge (list stages (qb_stages block))))))
		(define stage_lookup (if (lowering_catalog? stages) stages available_stages))
		(define scalar_rewritten
			(query_block_with_scalar_first_probes_using_graph stage_lookup dependency_graph block))
		(define membership_rewritten
			(query_block_with_physical_membership_using stage_lookup scalar_rewritten))
		(define sources (qb_sources membership_rewritten))
		(define default_alias (qassoc_get (qb_facts membership_rewritten) (quote default_alias) (if (empty_list? sources) nil (source_alias (car sources)))))
		(define presence_probe_sources (presence_probe_output_sources
			stage_lookup sources default_alias allow_unbounded_presence))
		(define rewritten (query_block_with_selected_probe_sources_using
			stage_lookup presence_probe_sources membership_rewritten))
		(define consumed_presence_sources
			(consumed_probe_sources_for_block rewritten presence_probe_sources))
		(make_query_block
			(qb_schema rewritten)
			(qb_sources rewritten)
			(qb_fields rewritten)
			(qb_where rewritten)
			(qb_group rewritten)
			(qb_having rewritten)
			(qb_order rewritten)
			(qb_limit rewritten)
			(qb_offset rewritten)
			(qb_hidden rewritten)
			(stages_without_probe_sources_using_graph
				dependency_graph stage_lookup (qb_stages rewritten) consumed_presence_sources)
			(query_block_facts_with_stage_catalog rewritten available_stages)))))

(define query_block_with_prepared_sources_using_graph (lambda (stages dependency_graph block)
	(begin
		(define rewritten
			(query_block_with_probe_markers_using_graph stages dependency_graph block false))
		(define stage_lookup (if (lowering_catalog? stages)
			stages
			(query_block_stage_catalog rewritten)))
		(define direct_group_selections
			(direct_group_join_selections_for_block stage_lookup rewritten))
		(define direct_group_sources (map direct_group_selections car))
		(define direct_group_stages (map direct_group_selections cadr))
		(define direct_group_stage_ids (stage_output_source_ids direct_group_sources))
		(make_query_block
			(qb_schema rewritten)
			(physicalize_stage_output_sources_except
				stage_lookup (qb_sources rewritten) direct_group_stage_ids)
			(qb_fields rewritten)
			(qb_where rewritten)
			(qb_group rewritten)
			(qb_having rewritten)
			(qb_order rewritten)
			(qb_limit rewritten)
			(qb_offset rewritten)
			(qb_hidden rewritten)
			(qb_stages rewritten)
			(qassoc_set
				(qassoc_set (qb_facts rewritten) (quote direct_group_join_stage_ids)
					direct_group_stage_ids)
				(quote direct_group_join_stages)
				direct_group_stages)))))

(define query_block_with_prepared_sources_using (lambda (stages block)
	(query_block_with_prepared_sources_using_graph
		stages (stage_dependency_graph stages) block)))

(define range_cache_batch_preparable? (lambda (sources default_alias stage)
	(and (stage_result_reusable? stage)
		(and (or (scalar_aggregate_probe_supported? stage)
			(scalar_first_range_probe_stage? stage))
			(and (not (empty_list? (range_stage_domains stage)))
				(and (single_source? sources)
					(and (range_stage_inputs_resolve_in_sources? stage sources default_alias)
						(equal? (car (range_group_cache_selection sources stage))
							"range_group_cache"))))))))

/* Preparation recipes are emitted in one actual query-block scope. Retain
first occurrence order and compare the complete typed AST: a shared carrier
name alone cannot discard a different caller cut or aggregate state. */
(define range_unique_prepare_exprs (lambda (exprs seen)
	(reduce exprs (lambda (prepared expr)
		(if (seen expr) prepared
			(begin (seen expr true) (merge (list prepared (list expr)))))) (list))))

(define range_cache_prepare_exprs_for_block (lambda (stages block)
	(begin
		(define stage_list (lowering_catalog_stages stages))
		(define sources (filter (qb_sources block) source_is_base_table?))
		(define default_alias (qassoc_get (qb_facts block) (quote default_alias)
			(if (empty_list? sources) nil (source_alias (car sources)))))
		(range_unique_prepare_exprs
			(map (filter stage_list (lambda (stage)
				(range_cache_batch_preparable? sources default_alias stage)))
				(lambda (stage)
					(lower_range_cache_prepare_all_expr sources default_alias stage
						(physical_query_tx_symbol))))
			(make_structural_catalog (quote ast))))))

/* A row-local range aggregate is a pure function of the driver's point keys
and boundaries. Store that function as a canonical temporary column on the
driver: the storage dependency graph then invalidates it after base DML or a
cache split, while repeated KPI queries read one column instead of invoking a
cache scan for every output row. */
(define range_lookup_probe_entry_add (lambda (state stage requested_col)
	(begin
		(define key (concat (gs_id stage) ":" requested_col))
		(if (or (empty_list? (range_stage_domains stage))
			(has_assoc? (nth state 1) key))
			state
			(list (cons (list stage requested_col) (nth state 0))
				(set_assoc (nth state 1) key true))))))

(define collect_range_lookup_probe_entries_acc (lambda (expr state)
	(match expr
		((symbol scalar_first_probe) stage requested_col)
		(range_lookup_probe_entry_add state stage requested_col)
		((quote scalar_first_probe) stage requested_col)
		(range_lookup_probe_entry_add state stage requested_col)
		((symbol scalar_first_probe) stage requested_col _dependencies)
		(range_lookup_probe_entry_add state stage requested_col)
		((quote scalar_first_probe) stage requested_col _dependencies)
		(range_lookup_probe_entry_add state stage requested_col)
		((symbol scalar_aggregate_probe) stage requested_col)
		(range_lookup_probe_entry_add state stage requested_col)
		((quote scalar_aggregate_probe) stage requested_col)
		(range_lookup_probe_entry_add state stage requested_col)
		(cons _head tail) (reduce tail (lambda (acc item)
			(collect_range_lookup_probe_entries_acc item acc)) state)
		_ state)))

(define query_block_range_lookup_probe_entries (lambda (block)
	(nth (collect_range_lookup_probe_entries_acc
		(list (qb_sources block) (qb_fields block) (qb_where block)
			(qb_group block) (qb_having block) (qb_order block) (qb_hidden block))
		(list '() '())) 0)))

(define range_lookup_cache_candidate (lambda (block driver_block entry)
	(match entry
		'(stage requested_col) (begin
			/* A lookup-only column relies on the batch preparation scheduled from
			the original driver. Physicalizing a stage output into a table handle
			does not establish that preparation; such rows retain the probe which
			prepares its own current binding before reading the range cache. */
			(define sources (filter (qb_sources driver_block) source_is_base_table?))
			(define default_alias (qassoc_get (qb_facts driver_block) (quote default_alias)
				(if (empty_list? sources) nil (source_alias (car sources)))))
			(define domains (range_stage_domains stage))
			(define ag (scalar_first_probe_aggregate stage requested_col))
			(if (or (not (range_cache_batch_preparable? sources default_alias stage))
				(or (empty_list? domains) (or (nil? ag)
					(not (range_cache_aggregate_supported? ag)))))
				nil
				(begin
					/* Match cache preparation. Only point coordinates belong in the
					lookup key, even when the logical group has a global key. */
					(define stage (range_stage_for_base_cache stage))
					(define target (car sources))
					(define lookup_keys (qassoc_get (gs_facts stage) (quote lookup-keys) '()))
					(define input_exprs (merge (list lookup_keys (merge (map domains (lambda (domain)
						(merge (list
							(if (range_domain_unbounded_from? domain) '()
								(list (range_domain_from domain)))
							(if (range_domain_unbounded_to? domain) '()
								(list (range_domain_to domain)))))))))))
					(define raw_input_cols (map input_exprs (lambda (expr)
						(direct_column_name_for_alias target expr))))
					(define input_cols (merge_unique (list raw_input_cols)))
					(if (contains? raw_input_cols nil)
						nil
						(begin
							(define default_alias (qassoc_get (qb_facts block)
								(quote default_alias) (source_alias target)))
							(define cache_name (range_group_cache_name stage))
							(define point_values (map lookup_keys (lambda (expr)
								(lower_column_expr_for_join sources default_alias expr))))
							(define bounds (map domains (lambda (domain)
								(list
									(range_domain_from_kind domain)
									(if (range_domain_unbounded_from? domain) nil
										(lower_column_expr_for_join sources default_alias (range_domain_from domain)))
									(range_domain_to_kind domain)
									(if (range_domain_unbounded_to? domain) nil
										(lower_column_expr_for_join sources default_alias (range_domain_to domain)))))))
							(define invalid_terms (map (produceN (count domains)) (lambda (axis)
								(begin
									(define domain (nth domains axis))
									(define bound (nth bounds axis))
									(list (quote or)
										(if (range_domain_unbounded_from? domain) false (list (quote nil?) (nth bound 1)))
										(list (quote or)
											(if (range_domain_unbounded_to? domain) false (list (quote nil?) (nth bound 3)))
											(list (quote not) (range_cache_cut_less_expr
												(nth bound 0) (nth bound 1) (nth bound 2) (nth bound 3)))))))))
							(define value_expr (list (quote if)
								(cons (quote or) invalid_terms)
								(aggregate_finalize_expr ag (nth ag 2))
								(range_cache_merge_expr stage cache_name ag point_values
									bounds nil)))
							(define column_name (concat ".range-lookup:"
								(stable_structural_hash (list cache_name requested_col input_cols) true)))
							(list target stage requested_col column_name
								(list
									(range_cache_create_columns_expr stage cache_name)
									(build_range_group_state_column stage cache_name aggregate_count_descriptor)
									(build_range_group_state_column stage cache_name ag))
								(list (quote createcolumn) (source_table_expr target)
									column_name "any" (quoted_runtime_list '())
									(quoted_runtime_list '("temp" true "runtime_only" true))
									(cons (quote list) input_cols)
									(list (quote lambda)
										(map input_cols (lambda (col)
											(symbol (concat (source_alias target) "." col))))
										value_expr))))))))
		_ nil)))

(define range_lookup_cache_candidates (lambda (block driver_block)
	(filter (map (query_block_range_lookup_probe_entries block) (lambda (entry)
		(range_lookup_cache_candidate block driver_block entry))) (lambda (candidate)
			(not (nil? candidate))))))

/* The sole candidate owner publishes state declarations separately from its
lookup column. Retain first declaration occurrence at that same boundary and
every lookup column; do not move future state ahead of an earlier lookup. */
(define range_lookup_cache_prepare_exprs (lambda (candidates)
	(begin
		(define seen (make_structural_catalog (quote ast)))
		(reduce candidates (lambda (prepared candidate)
			(merge (list prepared
				(range_unique_prepare_exprs (nth candidate 4) seen)
				(list (nth candidate 5))))) (list)))))

(define replace_range_lookup_with_cache (lambda (candidates expr)
	(match expr
		((symbol scalar_first_probe) stage requested_col) (begin
			(define candidate (reduce candidates (lambda (found item)
				(if (not (nil? found)) found
					(if (and (equal? (gs_id stage) (gs_id (nth item 1)))
						(equal? requested_col (nth item 2))) item nil))) nil))
			(if (nil? candidate) expr
				(list (quote get_column) (source_alias (nth candidate 0)) false
					(nth candidate 3) false)))
		((quote scalar_first_probe) stage requested_col)
		(replace_range_lookup_with_cache candidates
			(list (symbol "scalar_first_probe") stage requested_col))
		((symbol scalar_first_probe) stage requested_col _dependencies)
		(replace_range_lookup_with_cache candidates
			(list (symbol "scalar_first_probe") stage requested_col))
		((quote scalar_first_probe) stage requested_col _dependencies)
		(replace_range_lookup_with_cache candidates
			(list (symbol "scalar_first_probe") stage requested_col))
		((symbol scalar_aggregate_probe) stage requested_col) (begin
			(define candidate (reduce candidates (lambda (found item)
				(if (not (nil? found)) found
					(if (and (equal? (gs_id stage) (gs_id (nth item 1)))
						(equal? requested_col (nth item 2))) item nil))) nil))
			(if (nil? candidate) expr
				(list (quote get_column) (source_alias (nth candidate 0)) false
					(nth candidate 3) false)))
		((quote scalar_aggregate_probe) stage requested_col)
		(replace_range_lookup_with_cache candidates
			(list (symbol "scalar_aggregate_probe") stage requested_col))
		(cons head tail) (cons head (map tail (lambda (item)
			(replace_range_lookup_with_cache candidates item))))
		_ expr)))

(define query_block_with_range_lookup_caches (lambda (block candidates)
	(if (empty_list? candidates) block
		(make_query_block
			(qb_schema block)
			(map (qb_sources block) (lambda (src)
				(list (source_alias src) (source_schema src) (source_relation src)
					(source_outer? src)
					(replace_range_lookup_with_cache candidates (source_join_expr src)) (source_declarations src))))
			(replace_range_lookup_with_cache candidates (qb_fields block))
			(replace_range_lookup_with_cache candidates (qb_where block))
			(replace_range_lookup_with_cache candidates (qb_group block))
			(replace_range_lookup_with_cache candidates (qb_having block))
			(map (qb_order block) (lambda (item)
				(match item '(expr dir)
					(list (replace_range_lookup_with_cache candidates expr) dir)
					_ item)))
			(qb_limit block) (qb_offset block)
			(replace_range_lookup_with_cache candidates (qb_hidden block))
			(qb_stages block) (qb_facts block)))))

(define group_stage_final_block (lambda (catalog stage extra_sources)
	(begin
		(define src (gs_input stage))
		(define alias (group_stage_input_alias stage))
		(define keys (if (empty_list? (gs_keys stage)) (list 1) (gs_keys stage)))
		(define condition (coalesceNil (qassoc_get (gs_facts stage) (quote condition) true) true))
		(define needs_count_filter (and
			(not (qassoc_get (gs_facts stage) (quote preserve_empty_domain) false))
			(not (scalar_value_stage? stage))
			(and (not (equal? keys (list 1))) (not (equal? condition true)))))
		(define ags (if needs_count_filter
			(dedupe_aggregates_by_col (merge (list (gs_aggregates stage) (list aggregate_count_descriptor))))
			(gs_aggregates stage)))
		(define key_names (group_key_cols keys))
		(define invocation (invocation_group_stage? catalog stage))
		(define cache (if invocation nil (group_stage_cache stage)))
		(define schema (if invocation (group_stage_schema stage) (group_cache_schema cache)))
		(define grouptbl (if invocation (invocation_group_output_alias stage)
			(group_cache_relation cache)))
		(define original_output (gs_output stage))
		(define resolved_output (map_assoc original_output (lambda (_title expr)
			(canonical_column_expr_for_alias alias expr))))
		(define original_having (coalesceNil (gs_having stage) true))
		(define resolved_having (canonical_column_expr_for_alias alias original_having))
		(define order_items (coalesceNil (gs_order stage) (list)))
		(define resolved_order_exprs (map order_items (lambda (item)
			(match item (list expr _dir) (canonical_column_expr_for_alias alias expr)))))
		(define extras (coalesceNil extra_sources (list)))
		(define resolved_extra_joins (map extras (lambda (extra)
			(canonical_column_expr_for_alias alias (source_join_expr extra)))))
		(define key_index (make_group_key_index keys (merge (list
			(extract_assoc resolved_output (lambda (_title expr) expr))
			(list resolved_having)
			resolved_order_exprs
			resolved_extra_joins))))
		(define output_fields (replace_group_fields_indexed
			src alias grouptbl keys key_names stage key_index original_output resolved_output (group_projection_contract src stage group_aggregate_read_expr)))
		(define replaced_having (replace_group_expr_indexed src alias grouptbl keys key_names stage key_index
			original_having resolved_having (group_projection_contract src stage group_aggregate_read_expr)))
		(define count_col_name (group_stage_aggregate_column stage aggregate_count_descriptor))
		(define count_check (list (quote >) (list (quote get_column) grouptbl false count_col_name false) 0))
		(define aggregate_having_expr (if (not needs_count_filter)
			replaced_having
			(if (or (nil? replaced_having) (equal? replaced_having true))
				count_check
				(list (quote and) replaced_having count_check))))
		(define session_filter (group_stage_session_filter_expr stage grouptbl keys key_names))
		(define having_expr (combine_where_terms (list aggregate_having_expr session_filter) true))
		(define order_exprs (group_order_exprs_indexed src alias grouptbl keys key_names stage key_index
			order_items resolved_order_exprs))
		(make_query_block
			schema
			(cons
				(if invocation
					(list grouptbl schema (list (quote scoped-stage-table) (gs_id stage)) false nil
						(invocation_group_source_declarations stage (group_computed_order_exprs order_exprs)))
					(list grouptbl schema grouptbl false nil nil))
				(map (produceN (count extras)) (lambda (i)
					(rewrite_source_for_group_domain_indexed src alias grouptbl keys key_names stage key_index
						(nth extras i) (nth resolved_extra_joins i)))))
			output_fields
			having_expr
			nil nil
			(map (produceN (count order_items)) (lambda (i)
				(match (nth order_items i) (list expr dir) (begin
					(define replaced_order_expr (nth order_exprs i))
					(list (group_order_physical_expr grouptbl replaced_order_expr) (canonical_order_relation dir (physical_expr_collation src expr)))))))
			(gs_limit stage)
			(gs_offset stage)
			(list) (list) (list)))))

(define group_stage_final_extra_source_refs (lambda (stage)
	(begin
		(define src (gs_input stage))
		(if (query_block? src)
			(filter (cdr (qb_sources src)) (lambda (extra)
				(source_needed_after_group_stage? (group_stage_input_alias stage) stage extra)))
			'()))))

(define group_stage_final_extra_sources_using (lambda (stages stage)
	(physicalize_stage_output_sources stages (group_stage_final_extra_source_refs stage))))

(define group_stage_final_extra_sources (lambda (stage)
	(group_stage_final_extra_sources_using (if (query_block? (gs_input stage)) (qb_stages (gs_input stage)) '()) stage)))

/* A canonical carrier describes keys and input semantics, while aggregate
columns are independent extensions of that carrier. Collect all compatible
extensions before emitting DDL/fill code so one query has one creator and one
key-fill recipe per carrier. */
(define maintained_group_prepare_signature (lambda (stage)
	(begin
		(define cache (group_stage_cache stage))
		/* Canonical carrier naming includes complete key and condition semantics. */
		(concat "stage-prepare:" (stable_structural_hash
			(list (group_cache_schema cache) (group_cache_relation cache)) true)))))

/* Preparation ownership is resolved in the current complete catalog. A saved
stage receipt may omit a dependency that this caller has already resolved.
Use one context for eager selection, lazy exclusion and carrier identity. */
(define stage_prepare_backbone_signature (lambda (catalog stage)
	(if (not (group_stage? stage))
		(logical_stage_key stage)
		(if (invocation_group_stage? catalog stage)
			(concat "invocation-prepare:" (gs_id stage))
			(maintained_group_prepare_signature stage)))))

(define group_prepare_stage_with_aggregates (lambda (stage outputs) (begin
	/* A shared carrier merges column extensions. Keep each executable recipe
	paired with the immutable output name selected by its original stage. */
	(define seen (make_structural_catalog))
	(define unique (filter outputs (lambda (output)
		(if (seen (cadr output)) false (begin (seen (cadr output) true) true)))))
	(make_group_stage
		(gs_id stage)
		(gs_input stage)
		(gs_domain stage)
		(gs_keys stage)
		(map unique car)
		(gs_having stage)
		(gs_output stage)
		(gs_order stage)
		(gs_limit stage)
		(gs_offset stage)
		(qassoc_set (gs_facts stage) 'aggregate_output_columns (map unique cadr))))))

(define group_prepare_variants (lambda (stage)
	(qassoc_get (gs_facts stage) (quote keytable_prepare_variants) (list stage))))

(define merge_group_prepare_stage (lambda (target stage)
	(begin
		(define merged (group_prepare_stage_with_aggregates target
			(merge (list (zip (gs_aggregates target) (group_stage_aggregate_columns target))
				(zip (stage_output_left_join_aligned_aggregates target stage)
					(group_stage_aggregate_columns stage))))))
		/* A physical carrier can be shared while its callers bind different
		session-key values. Keep those invocations; merging only their aggregate
		columns would populate the first key domain and silently lose the rest. */
		(if (and (nil? (qassoc_get (gs_facts target) (quote keytable_prepare_variants) nil))
			(nil? (qassoc_get (gs_facts stage) (quote keytable_prepare_variants) nil))
			(equal? (filter (gs_domain target) query_session_read?)
				(filter (gs_domain stage) query_session_read?))) merged
			(group_stage_with_facts merged (qassoc_set (gs_facts merged)
				(quote keytable_prepare_variants)
				(unique_stages_by_id (merge (list (group_prepare_variants target) (group_prepare_variants stage))))))))))

(define collect_stage_prepares (lambda (catalog stages)
	(begin
		(define collected (reduce (coalesceNil stages '()) (lambda (state stage)
			(begin
				(define index (nth state 0))
				(define keys (nth state 1))
				(define key (if (group_stage? stage)
					(stage_prepare_backbone_signature catalog stage)
					(concat "logical-prepare:" (logical_stage_key stage))))
				(define previous (if (has_assoc? index key) (index key) nil))
				(list
					(set_assoc index key (if (nil? previous)
						stage
						(if (and (group_stage? previous) (group_stage? stage))
							(merge_group_prepare_stage previous stage)
							previous)))
					(if (nil? previous) (cons key keys) keys))))
			(list '() '())))
		(define index (nth collected 0))
		(map (reverse (nth collected 1)) (lambda (key) (index key))))))

(define stage_prepare_backbone_set (lambda (catalog stages)
	(reduce (coalesceNil stages '()) (lambda (keys stage)
		(set_assoc keys (stage_prepare_backbone_signature catalog stage) true)) '())))

(define stages_without_prepare_backbones (lambda (catalog stages prepared)
	(if (empty_list? prepared) (coalesceNil stages '())
		(begin
			(define prepared_backbones (stage_prepare_backbone_set catalog prepared))
			(filter (coalesceNil stages '()) (lambda (stage)
				(not (has_assoc? prepared_backbones (stage_prepare_backbone_signature catalog stage)))))))))

(define stage_prepare_identity (lambda (invocation stage)
	(if (not (group_stage? stage))
		(logical_stage_key stage)
		(if invocation
			(list 'invocation (gs_id stage))
			(begin
				(define cache (group_stage_cache stage))
				(list
					(quote group)
					(group_cache_schema cache)
					(group_cache_relation cache)
					(filter (gs_domain stage) query_session_read?)
					(map (gs_aggregates stage) (lambda (ag)
						(aggregate_col_name_using (gs_input stage) ag)))
					(map (gs_order stage) (lambda (item) (stable_structural_hash item true)))
					(if (source_is_base_table? (gs_input stage))
						nil
						(list
							(qassoc_get (gs_facts stage) (quote null_semantics) nil)
							(qassoc_get (gs_facts stage) (quote partition_by) '())
							(qassoc_get (gs_facts stage) (quote partition_limit) nil)
							(qassoc_get (gs_facts stage) (quote on_overflow) nil)))))))))

(define lower_unique_stage_prepares_acc (lambda (catalog stages seen initialized_group_caches prepare)
	(match (coalesceNil stages '())
		(cons stage rest) (begin
			(define invocation (if (group_stage? stage)
				(invocation_group_stage? catalog stage) false))
			(define shared_group_cache (and (not invocation) (and (group_stage? stage) (source_is_base_table? (gs_input stage)))))
			/* This is a selected physical prepare, not a catalog alternative. Keep
			the canonical carrier on its immutable stage copy so all lowering readers
			share one derivation without introducing global planner state. */
			(define cache (if (and (not invocation) (group_stage? stage)) (group_stage_cache stage) nil))
			(define group_cache_key (if shared_group_cache
				(concat (group_cache_schema cache) "\n" (group_cache_relation cache))
				nil))
			(define initializer_owner (or (not shared_group_cache) (not (has_assoc? initialized_group_caches group_cache_key))))
			(define prepared_stage (if (and (not invocation) (group_stage? stage))
				(group_stage_with_initializer_owner stage initializer_owner cache)
				stage))
			(define identity (stage_prepare_identity invocation prepared_stage))
			(define next_group_caches (if (and shared_group_cache initializer_owner)
				(set_assoc initialized_group_caches group_cache_key true)
				initialized_group_caches))
			(if (has_assoc? seen identity)
				(lower_unique_stage_prepares_acc catalog rest seen next_group_caches prepare)
				(cons (prepare prepared_stage)
					(lower_unique_stage_prepares_acc catalog rest (set_assoc seen identity true) next_group_caches prepare))))
		_ '())))

(define lower_unique_stage_prepares (lambda (catalog stages prepare)
	(lower_unique_stage_prepares_acc catalog (collect_stage_prepares catalog stages) '() '() prepare)))

(define lower_unique_stage_prepares_using (lambda (all_stages lookup_stages stages)
	(lower_unique_stage_prepares lookup_stages stages (lambda (stage)
		(lower_stage_prepare_using all_stages lookup_stages stage true)))))

(define lower_unique_stage_prepares_with_graph (lambda (dependency_graph stage_lookup stages)
	(lower_unique_stage_prepares stage_lookup stages (lambda (stage)
		(lower_stage_prepare_using
			(stage_dependency_closure_using_graph dependency_graph stage)
			stage_lookup
			stage
			true)))))

/* lower_unique_stage_prepares_acc dedupes eager stage prepares by identity,
and include_nested_prepares (true, above) embeds each stage's own dependency
chain inline into its own expression -- so the resulting list has no data
dependency between its elements (e.g. one materialized group-cache per KPI
metric, each keyed by its own literal time window over the same source
table). Splicing them as N separate !begin operands runs them strictly
sequentially. newsession is documented thread-safe, CreateTable serializes
catalog mutation under db.schemalock while the actual per-table population
work runs outside that lock, so folding independent stage preparations into
one parallel_map call is safe and turns per-metric group-cache rebuilds into
a worker-pool fan-out bounded by NumCPU instead of one metric at a time. */
(define parallel_stage_prepare_exprs (lambda (exprs)
	(if (or (empty_list? exprs) (equal? (count exprs) 1))
		exprs
		(begin
			(define value_prepares (filter exprs (lambda (expr) (match expr
				((symbol define) _name _value) true _ false))))
			(if (empty_list? value_prepares)
				(list (list (quote parallel_map)
					(cons (quote list) (map exprs (lambda (expr) (list (quote lambda) '() expr))))
					(list (quote lambda) (list (quote __prepare_thunk)) (list (quote __prepare_thunk)))))
				(begin
					/* Workers own a lexical frame. Return declaration values instead
					of publishing their DEFINE bindings in that disappearing frame. */
					(define reserve (lambda (expr symbols) (match expr
						(cons head tail) (reduce tail (lambda (symbols item) (reserve item symbols))
							(reserve head symbols))
						_ (if (symbol? expr) (set_assoc symbols (string expr) true) symbols))))
					(define symbols (reserve exprs '()))
					(define results (symbol (binding_fresh_alias symbols "__parallel_prepare_results")))
					(define thunk (symbol (binding_fresh_alias
						(set_assoc symbols (string results) true) "__prepare_thunk")))
					(define workers (map exprs (lambda (expr)
						(list (quote lambda) '() (match expr
							((symbol define) _name value) value _ expr)))))
					(define values (list (quote parallel_map) (cons (quote list) workers)
						(list (quote lambda) (list thunk) (list thunk))))
					(cons (list (quote define) results values)
						(merge (map (produceN (count exprs)) (lambda (i) (match (nth exprs i)
							((symbol define) name _value)
							(list (list (quote define) name (list (quote nth) results i)))
							_ '())))))))))))

(define lower_presence_stage_prepares_with_graph (lambda (dependency_graph stage_lookup stages)
	(begin
		/* Pure presence chains have complete logical dependency edges. Emit their
		closure once, dependency-first; every local body then consumes the already
		prepared relational output instead of copying the remaining probe suffix. */
		(define ordered (reverse (stage_dependency_closure_many_using_graph
			dependency_graph (collect_stage_prepares (group_stages_lowering_catalog stages) stages))))
		(define plans (lower_unique_stage_prepares stage_lookup ordered (lambda (stage)
			(lower_stage_prepare_using
				(stage_dependency_closure_using_graph dependency_graph stage)
				stage_lookup
				stage
				false))))
		(if (empty_list? plans) '() (list (cons (quote !begin) plans))))))

/* Restores the group-cache partitioning hint that existed in the pre-Neumann
planner (see df66a5831, "Queryplan: add table repartitioning hint in GROUP
BY") and was dropped during the logical-operator rewrite. Real pivots are
sampled from the live source column via the existing shardcolumn/
partitiontable primitives. partitiontable receives the source table so all group keys share one
row-count budget, weighted by their sampled partition counts. Independent
per-key budgets would multiply into an oversized Cartesian topology.
Small source tables naturally collapse to a single partition and partitiontable skips them; only direct column references to the
scanned base table qualify, so session/constant-key groups (never plain
get_column refs to the source) are excluded automatically too. */
(define group_cache_partition_hint (lambda (src alias key col_name)
	(match key
		((symbol get_column) tblvar _tbl_ignorecase col _col_ignorecase) (if (equal? tblvar alias)
			(list col_name (list (quote shardcolumn) (source_native_table_expr src (quote tx))
				(resolve_physical_column_name src col _col_ignorecase)))
			'())
		((quote get_column) tblvar _tbl_ignorecase col _col_ignorecase) (if (equal? tblvar alias)
			(list col_name (list (quote shardcolumn) (source_native_table_expr src (quote tx))
				(resolve_physical_column_name src col _col_ignorecase)))
			'())
		_ '())))

(define group_cache_partition_plan (lambda (schema tbl alias src grouptbl keys key_names)
	(begin
		(define hints (merge (map (produceN (count keys)) (lambda (i)
			(group_cache_partition_hint src alias (nth keys i) (nth key_names i))))))
		(if (or (not (source_is_base_table? src)) (empty_list? hints))
			nil
			(list (quote partitiontable) (list (quote table) schema false grouptbl false (quote tx)) (cons (quote list) hints)
				(source_native_table_expr src (quote tx)))))))

(define boolean_recset_domain_source (lambda (input keys)
	(if (not (query_block? input))
		nil
		(reduce (qb_sources input) (lambda (found candidate)
			(if (not (nil? found))
				found
				(if (not (source_is_base_table? candidate))
					nil
					(begin
						(define cols (map keys (lambda (key)
							(direct_column_name_for_alias candidate key))))
						(if (and (not (empty_list? cols))
							(and (not (reduce cols (lambda (missing col)
								(or missing (nil? col))) false))
								(planner_columns_unique? candidate cols)))
							candidate
							nil))))) nil))))

/* A decorrelated stage input is represented as a LEFT-JOIN chain, including
the domain source because it was nullable relative to the former outer row.
When the stage is evaluated as an independent relation, that first domain is
the driver and must be scanned normally; only its dependent sources remain
outer joins. */
(define query_block_with_inner_domain_source (lambda (input domain_src)
	(make_query_block
		(qb_schema input)
		(map (qb_sources input) (lambda (src)
			(if (equal? (source_alias src) (source_alias domain_src))
				(list (source_alias src) (source_schema src) (source_relation src)
					false (source_join_expr src) (source_declarations src))
				src)))
		(qb_fields input) (qb_where input) (qb_group input) (qb_having input)
		(qb_order input) (qb_limit input) (qb_offset input) (qb_hidden input)
		(qb_stages input)
		(filter (qb_facts input) (lambda (entry)
			(match entry
				(cons key _value) (not (equal? key (quote join_plan)))
				_ true))))))

/* Query-input groups can extend an existing cache. Keep one ordered
createcolumn per aggregate on every preparation. When only the names differ,
emit the declaration once and supply the names as data. */
(define query_group_column_declarations (lambda (src schema grouptbl names ags)
	(begin
		(define collations (map ags (lambda (ag) (physical_column_collation_expr src (car ag)))))
		(define declare (lambda (name collation)
			(list (quote createcolumn) (list (quote table) schema false grouptbl false (quote tx))
				name "any" (quoted_runtime_list (list)) (quoted_runtime_list (list "collate" collation)))))
		(if (and (> (count collations) 1)
			(reduce collations (lambda (same collation) (and same (equal? collation (car collations)))) true))
			(list (list (quote map) (quoted_runtime_list names)
				(list (quote lambda) (list (quote __group_column))
					(declare (quote __group_column) (car collations)))))
			(mapIndex collations (lambda (i collation) (declare (nth names i) collation)))))))

(define lower_group_stage_prepare_using (lambda (all_stages lookup_stages stage include_nested_prepares result_sink)
	(begin
		(define lookup_stages (if (lowering_catalog? lookup_stages) lookup_stages
			(lowering_catalog_rebind (group_stage_lowering_catalog stage) lookup_stages)))
		(if (scalar_probe_requires_caller_binding? stage) (neumann_fail "build_queryplan" "residual bounded scalar input requires caller-bound probing")
			(and (qassoc_get (gs_facts stage) (quote caller_bound_aggregate_domain) false)
				(not (scalar_probe_input_closed? stage)))
			(neumann_fail "build_queryplan" "aggregate domain requires its bound caller consumer")
			(scoped_relational_program_stage? stage)
			true
			(and (invocation_group_stage? lookup_stages stage) (not (equal? result_sink (quote boolean-recset))))
			(list (quote define) (invocation_group_packet_symbol (gs_id stage)) (lower_runtime_group_carrier lookup_stages stage))
			(if (not (nil? (qassoc_get (gs_facts stage) (quote keytable_prepare_variants) nil)))
				(cons (quote !begin) (map (group_prepare_variants stage) (lambda (variant)
					(lower_group_stage_prepare_using all_stages lookup_stages variant include_nested_prepares result_sink))))
				(begin
					(define observed_key (qassoc_get (gs_facts stage) (quote group_join_observation) nil))
					(define logical_src (gs_input stage))
					(define prepare_catalog (unique_stages_by_id (merge (list (list stage) (lowering_catalog_stages all_stages) (nested_stage_catalog stage)))))
					(define range_recmap_candidates (if (query_block? logical_src)
						(select_group_range_recmap_candidate prepare_catalog stage logical_src
							(lowering_catalog_planning_session lookup_stages)) (list)))
					(define src (reduce range_recmap_candidates
						(lambda (block candidate) (query_block_with_group_range_recmap block candidate))
						logical_src))
					(define prepare_dependency_graph (stage_dependency_graph prepare_catalog))
					(define prepare_dependencies
						(stage_dependency_closure_using_graph prepare_dependency_graph stage))
					(define relational_presence_chain (and (> (count prepare_dependencies) 2)
						(reduce prepare_dependencies (lambda (eligible dependency)
							(and eligible (and (group_stage? dependency)
								(presence_probe_stage? dependency)))) true)))
					(define fact_lookup (group_stage_lowering_catalog stage))
					(define raw_stage_lookup (if (lowering_catalog? lookup_stages)
						lookup_stages
						(if (lowering_catalog? fact_lookup)
							fact_lookup
							(unique_stages_by_id
								(merge (list
									prepare_catalog
									lookup_stages
									(qassoc_get (gs_facts stage) (quote stage_catalog) (list)))))))) /* An indexed directory may contain only direct producers. Discovery
					receipts can complete missing dependencies, but cannot replace a declaration
					already selected in that immutable lexical directory. The legacy list branch
					above is already complete and retains its existing cheap preparation path. */
					(define raw_stage_lookup (if (not (lowering_catalog? raw_stage_lookup)) raw_stage_lookup
						(begin
							(define missing_dependencies (filter
								(merge_stage_catalogs (list prepare_catalog fact_lookup
									(qassoc_get (gs_facts stage) (quote stage_catalog) '())))
								(lambda (dependency) (and (group_stage? dependency)
									(nil? (stage_by_id raw_stage_lookup (gs_id dependency)))))))
							(lowering_catalog_with_local_stages raw_stage_lookup missing_dependencies))))
					(define closed_boolean_sink (equal? result_sink (quote boolean-recset)))
					(define invariant_probe_entries (if closed_boolean_sink '()
						(query_invariant_probe_entries_for_stages raw_stage_lookup)))
					(define stage_lookup (if closed_boolean_sink
						(stage_lookup_with_inline_query_invariant_probes raw_stage_lookup)
						(stage_lookup_with_query_invariant_probe_bindings
							raw_stage_lookup invariant_probe_entries)))
					(define invariant_probe_bindings (if closed_boolean_sink (list)
						(query_invariant_probe_bindings invariant_probe_entries)))
					(define recmap_candidate (if (empty_list? range_recmap_candidates)
						(select_nested_scalar_recmap_candidate
							(group_stage_nested_scalar_recmap_candidate stage_lookup stage)
							(lowering_catalog_planning_session lookup_stages)) nil))
					(if (and (not (union_block? src)) (and (not (query_block? src)) (not (source_is_base_table? src))))
						(neumann_fail "build_queryplan" "group-stage lowering expects a base table, query-block, or union-block input")
						true)
					(define cache (group_stage_cache stage))
					(define schema (group_cache_schema cache))
					(define tbl (group_stage_input_name stage))
					(define alias (group_stage_input_alias stage))
					(define query_input (or (query_block? src) (union_block? src)))
					(define membership_src (if (query_block? src)
						(query_block_with_physical_membership_using stage_lookup src)
						src))
					(define rewritten_src (if (query_block? membership_src)
						(if (equal? result_sink (quote boolean-recset))
							(query_block_with_probe_markers_using_graph
								stage_lookup prepare_dependency_graph membership_src true)
							(if relational_presence_chain
								membership_src
								(query_block_with_presence_probes_using stage_lookup membership_src false)))
						membership_src))
					(define scalar_order_cache (if (query_block? rewritten_src)
						(scalar_order_lookup_cache_candidate stage_lookup rewritten_src) nil))
					(define carrier_src (if (query_block? rewritten_src)
						(query_block_with_scalar_order_lookup_cache
							(query_block_with_scalar_order_lookup_cache_input
								stage_lookup rewritten_src scalar_order_cache)
							scalar_order_cache)
						rewritten_src)) (define required_probe_sources (caller_bound_probe_sources_for_block stage_lookup carrier_src
						(lowering_catalog_planning_session lookup_stages))) (define bound_carrier_src (if (empty_list? required_probe_sources) carrier_src
						(query_block_with_selected_probe_sources_using stage_lookup required_probe_sources carrier_src)))
					(define optimized_src (if (and (query_block? carrier_src)
						(or (not (nil? scalar_order_cache))
							(and (not relational_presence_chain)
								(or (query_limit_active? (qb_offset carrier_src) (qb_limit carrier_src))
									(not (nil? (find (qb_sources carrier_src) (lambda (candidate)
										(scoped_program_probe_stage? stage_lookup
											(source_stage_output_stage stage_lookup candidate))) nil)))))))
						(query_block_with_scalar_first_probes_using stage_lookup bound_carrier_src) bound_carrier_src))
					(define rewrite_catalog_src (if (nil? scalar_order_cache) membership_src optimized_src))
					(define rewrite_sources (if (query_block? rewrite_catalog_src) (qb_sources rewrite_catalog_src) (list)))
					(define rewrite_default_alias (if (query_block? src)
						(qassoc_get (qb_facts rewrite_catalog_src) (quote default_alias) (if (empty_list? rewrite_sources) nil (source_alias
							(car rewrite_sources))))
						nil))
					(define retained_input_aliases (if (query_block? optimized_src)
						(source_aliases (qb_sources optimized_src)) (list)))
					(define input_probe_sources (if (and (query_block? carrier_src) (query_block? optimized_src))
						(filter (qb_sources carrier_src) (lambda (candidate)
							(not (contains? retained_input_aliases (source_alias candidate)))))
						(list)))
					(define input_probe_column_map (if (empty_list? input_probe_sources) (list)
						(stage_output_single_aggregate_columns
							(stage_output_stage_index (lowering_catalog_stages stage_lookup)) input_probe_sources)))
					(define stage_probe_sources_for_rewrite (if (query_block? src)
						(merge_unique (list input_probe_sources
							(presence_probe_output_sources stage_lookup rewrite_sources rewrite_default_alias
								(equal? result_sink (quote boolean-recset)))))
						(list)))
					(define stage_probe_index (probe_stage_alias_index stage_lookup stage_probe_sources_for_rewrite
						nil (lowering_catalog_planning_session stage_lookup)))
					(define keys (if (empty_list? (gs_keys stage))
						(list 1)
						(if (query_block? src)
							(map (gs_keys stage) (lambda (key) (rewrite_scalar_first_probe_expr_using_index stage_lookup stage_probe_index rewrite_default_alias
								(rewrite_stage_graph_expr input_probe_column_map (list)
									(rewrite_group_range_recmaps_expr range_recmap_candidates key)))))
							(gs_keys stage))))
					(define prepare_order_items (coalesceNil (gs_order stage) (list)))
					(define prepare_resolved_order_exprs (map prepare_order_items (lambda (item)
						(match item (list expr _dir) (canonical_column_expr_for_alias alias expr)))))
					(define key_index (make_group_key_index keys prepare_resolved_order_exprs))
					(define condition (if (query_block? src) (rewrite_scalar_first_probe_expr_using_index stage_lookup stage_probe_index rewrite_default_alias
						(rewrite_group_range_recmaps_expr range_recmap_candidates
							(rewrite_stage_graph_expr input_probe_column_map (list)
								(coalesceNil (qassoc_get (gs_facts stage) (quote condition) true) true))))
						(coalesceNil (qassoc_get (gs_facts stage) (quote condition) true) true)))
					(define needs_count_filter (and
						(not (qassoc_get (gs_facts stage) (quote preserve_empty_domain) false))
						(not (scalar_value_stage? stage))
						(and (not (equal? keys (list 1))) (not (equal? condition true)))))
					(define ags (if needs_count_filter
						(dedupe_aggregates_by_col (merge (list (gs_aggregates stage) (list aggregate_count_descriptor))))
						(gs_aggregates stage)))
					(define recmap_ags
						(rewrite_group_range_recmaps_expr range_recmap_candidates
							(rewrite_nested_scalar_recmap_expr recmap_candidate ags)))
					(define lowering_ags (if (query_block? src) (rewrite_scalar_first_probe_aggregates_using_index stage_lookup stage_probe_index rewrite_default_alias
						(rewrite_stage_graph_expr input_probe_column_map (list) recmap_ags))
						recmap_ags))
					(define result_sink_ags (if (and (equal? result_sink (quote boolean-recset))
						(query_block? src)) (rewrite_scalar_first_probe_aggregates_using_index stage_lookup
							(probe_stage_alias_index stage_lookup
								(filter rewrite_sources (lambda (candidate) (stage_output_relation? (source_relation candidate))))
								nil (lowering_catalog_planning_session stage_lookup))
							rewrite_default_alias ags)
						lowering_ags))
					(define key_names (group_key_cols keys))
					(define aggregate_condition (replace_group_session_expr stage keys key_names condition))
					(define aggregate_probe_bindings
						(coalesceNil (qassoc_get (gs_facts stage) (quote aggregate_probe_bindings) (list)) (list)))
					(define grouptbl (group_cache_relation cache))
					(define initializer_owner (qassoc_get (gs_facts stage) (quote keytable_initializer_owner) true))
					(define scalar_single_stage (scalar_value_stage? stage))
					(define scalar_query_stage (and (query_block? src)
						(and scalar_single_stage
							(and (equal? (qassoc_get (gs_facts stage) (quote partition_limit) nil) 2)
								(and (equal? (qassoc_get (gs_facts stage) (quote on_overflow) nil) (quote error))
									(and (equal? (count ags) 2)
										(equal? (cadr ags) aggregate_count_descriptor)))))))
					(define scalar_order_base_stage (and (not query_input)
						(compatible_scalar_order_aggregates? ags)))
					(define aggregate_cols (if (or query_input scalar_order_base_stage)
						(map ags (lambda (ag) (group_stage_aggregate_column stage ag)))
						(list)))
					(define scalar_aggregate_stage (scalar_aggregate_probe_supported? stage))
					(define prepared_src (if (query_block? optimized_src)
						(if (equal? result_sink (quote boolean-recset))
							optimized_src
							(if scalar_aggregate_stage
								(begin
									(define constant_reorder_stages (if (lowering_catalog? stage_lookup)
										stage_lookup
										(unique_stages_by_id (merge (list stage_lookup (qb_stages rewritten_src))))))
									(if (not (empty_list? (filter (qb_sources optimized_src) (lambda (src)
										(constant_scalar_or_presence_stage_output_source? constant_reorder_stages src)))))
										(query_block_without_stages_after_eager_prepare_with_constant_scalars_first constant_reorder_stages optimized_src)
										(query_block_without_stages_after_eager_prepare_using stage_lookup optimized_src)))
								(query_block_without_stages_after_eager_prepare_using stage_lookup optimized_src)))
						optimized_src))
					(define direct_nested_stages (if (query_block? optimized_src)
						(merge_unique (list
							(query_block_stages_to_prepare_using stage_lookup optimized_src)
							(available_stage_outputs_from_sources_using stage_lookup (qb_sources optimized_src))
							(available_stage_outputs_from_sources_using stage_lookup (group_stage_final_extra_source_refs stage))
							(group_cache_stages_from_sources stage_lookup (qb_sources optimized_src))
							(group_cache_stages_from_sources stage_lookup (group_stage_final_extra_source_refs stage)) /* Expression markers own their bound callbacks, not another unbound
							prepare root. Closed recipes may still be hoisted; retained relational sources
							above keep their independent preparation and the existing closure refusal. */ (filter (query_block_probe_expr_stages optimized_src) (lambda (candidate)
								(and (not (scalar_first_inline_only_stage? candidate))
									(not (scalar_probe_requires_caller_binding? candidate))))))) (list)))
					(define owner_handle (qassoc_get (gs_facts stage) (quote btw2025_handle) nil))
					(define owner_ancestors (qassoc_get (gs_facts stage) (quote btw2025_ancestors) (list)))
					(define nested_stages (if (nil? owner_handle)
						direct_nested_stages
						(filter direct_nested_stages (lambda (candidate)
							(begin
								(define candidate_handle (qassoc_get (gs_facts candidate) (quote btw2025_handle) nil))
								(define candidate_parent (qassoc_get (gs_facts candidate) (quote btw2025_parent) nil))
								(or
									(nil? candidate_handle)
									(equal? candidate_parent owner_handle)
									(and
										(nil? candidate_parent)
										(and
											(not (equal? candidate_handle owner_handle))
											(not (contains? owner_ancestors candidate_handle))))))))))
					(define nested_prepare (if (and include_nested_prepares (query_block? optimized_src))
						(if relational_presence_chain
							(lower_presence_stage_prepares_with_graph
								prepare_dependency_graph stage_lookup nested_stages)
							(lower_unique_stage_prepares_using prepare_catalog stage_lookup nested_stages))
						(list)))
					(define nested_materialize (if (and include_nested_prepares (query_block? optimized_src))
						(lower_stage_materialize_all nested_stages) (list)))
					(define nested_prepare_expr (if (empty_list? nested_prepare)
						nil
						(cons (quote !begin) (merge (list nested_prepare nested_materialize)))))
					(define key_columns (map (zip key_names keys) (lambda (binding)
						(list (quote list) "column" (car binding) (if (group_text_key? stage (cadr binding)) "TEXT" "any") (quoted_runtime_list
							(list))
							(list (quote list) "collate" (group_operand_collation stage (cadr binding)))))))
					(define create_cols (cons (quote list)
						(cons (cons (quote list) (cons "unique" (cons "group" (list (cons (quote list) key_names)))))
							key_columns)))
					(define ensure_agg_columns (if scalar_order_base_stage
						(map ags (lambda (ag)
							(build_group_aggregate_column stage schema tbl alias grouptbl
								keys key_names aggregate_condition ag)))
						(if query_input (query_group_column_declarations src schema grouptbl aggregate_cols ags) (list))))
					(define base_group_into_plan (if (or query_input
						(or scalar_order_base_stage (expr_refs_stage_output_alias? condition)))
						nil
						(build_base_group_into_plan stage grouptbl keys key_names condition
							(if (empty_list? aggregate_probe_bindings)
								(non_scalar_order_aggregates ags)
								(list)))))
					(define cleanup_plan (if (query_block? src)
						nil
						(build_group_keytable_cleanup src schema alias grouptbl keys key_names)))
					(define agg_plans (if query_input
						(if (empty_list? ags)
							(list)
							(list (if (union_block? src)
								(build_union_group_aggregates_insert_plan prepared_src stage grouptbl keys key_names ags)
								(build_query_group_aggregates_insert_plan prepared_src grouptbl keys key_names lowering_ags aggregate_cols
									(lowering_catalog_planning_session raw_stage_lookup)
									(qassoc_get (gs_facts stage) 'preserve_empty_domain false)))))
						(if scalar_order_base_stage
							(list (build_group_ordered_scalar_columns_insert_plan stage grouptbl keys key_names condition ags))
							(map ags (lambda (ag)
								(build_group_aggregate_column stage schema tbl alias grouptbl keys key_names aggregate_condition ag))))))
					(define empty_aggregate_seed_plans (if (and query_input
						(and initializer_owner
							(and (or (not scalar_single_stage)
								(and (not scalar_query_stage)
									(qassoc_get (gs_facts stage) (quote preserve_empty_domain) false)))
								(not (empty_list? ags)))))
						(if (equal? keys (list 1))
							(list (build_group_constant_key_insert_plan schema grouptbl "k0" (physical_query_tx_symbol)))
							(if (reduce keys (lambda (session_only key)
								(and session_only (query_session_read? key))) true)
								(list (build_group_session_key_insert_plan schema grouptbl key_names keys))
								(list)))
						(list)))
					(define computed_order_exprs (group_computed_order_exprs
						(group_order_exprs_indexed src alias grouptbl keys key_names stage key_index
							prepare_order_items prepare_resolved_order_exprs)))
					(define computed_order_plans (map computed_order_exprs (lambda (expr)
						(build_group_computed_order_column (list (quote table) schema false grouptbl false (physical_query_tx_symbol))
							schema grouptbl expr (physical_query_tx_symbol) nil))))
					(define ensure_agg_expr (if (empty_list? ensure_agg_columns)
						nil
						(cons (quote !begin) ensure_agg_columns)))
					(define aggregate_prepare_expr (cons
						(quote !begin)
						(merge (list ensure_agg_columns agg_plans computed_order_plans))))
					(define base_group_fill (symbol "__group_base_fill"))
					(define base_group_fill_call (list base_group_fill (physical_query_tx_symbol)))
					(define finalize_group_fill (list (quote rebuild) (list (quote table) schema false grouptbl false (symbol "__group_finalize_tx")) true false))
					(define partition_plan (group_cache_partition_plan schema tbl alias src grouptbl keys key_names)) /* The initializer and the cache hit path prepare the same columns.
					Bind code once after nested preparation, passing the transaction of
					the executing path on each call. */
					(define share_prepare (and initializer_owner (not (nil? base_group_into_plan))))
					(define prepare_columns (symbol "__group_prepare_columns"))
					(define prepare_call (if share_prepare (list prepare_columns (physical_query_tx_symbol)) aggregate_prepare_expr))
					(define initial_fill_expr (if (nil? base_group_into_plan)
						nil
						(list (quote initialize_cache_table)
							(physical_query_tx_symbol)
							(list (quote table) schema false grouptbl false (quote tx))
							(list (quote list) (source_table_expr src))
							(list (quote lambda) (list (physical_query_tx_symbol))
								(cons (quote !begin) (filter (list partition_plan prepare_call cleanup_plan) (lambda (expr) (not (nil? expr))))))
							base_group_fill
							(list (quote lambda) (list (symbol "__group_finalize_tx")) finalize_group_fill))))
					(define create_options (if (nil? initial_fill_expr)
						(quoted_runtime_list (list "engine" "cache" "runtime_only" true))
						(list (quote list)
							"engine" "cache" "runtime_only" true "oninit" (list (quote lambda) (list (quote tx)) initial_fill_expr))))
					(define missing_binding (group_stage_session_binding_missing_expr stage schema grouptbl keys key_names))
					/* Without session coordinates the initializer already owns the fill.
					A literal false cannot request a refill, even for an empty cache. */
					(define prepare_bound_group (if (expression_equal? missing_binding false)
						prepare_call
						(list (quote if) missing_binding
							(list (quote !begin) prepare_call base_group_fill_call)
							prepare_call))) (define group_cache_created (symbol "__group_cache_created"))
					(define keytable_init
						(list (quote group_cache_create) schema grouptbl create_cols create_options true (quote tx)))
					(define init_or_prepare (if initializer_owner
						(list
							(list (quote lambda) (list group_cache_created)
								(list (quote if) group_cache_created
									nil
									prepare_bound_group))
							keytable_init)
						prepare_bound_group)) (define boolean_row_keys (if (equal? result_sink (quote boolean-recset))
						(scalar_first_probe_recset_row_keys stage
							(scalar_first_probe_carrier_source prepared_src)) (list)))
					(define boolean_domain_src (if (equal? result_sink (quote boolean-recset))
						(boolean_recset_domain_source prepared_src boolean_row_keys) nil))
					(define boolean_input (if (nil? boolean_domain_src) prepared_src
						(query_block_with_inner_domain_source prepared_src boolean_domain_src)))
					(if (and (equal? result_sink (quote boolean-recset)) (nil? boolean_domain_src))
						(neumann_fail "build_queryplan" "boolean RecSet sink requires a unique base-table domain")
						true)
					(define lowered_plan_core (if (equal? result_sink (quote boolean-recset))
						(build_query_boolean_recset_plan
							stage_lookup boolean_input boolean_domain_src boolean_row_keys result_sink_ags)
						(if scalar_query_stage
							(list (quote !begin)
								nested_prepare_expr
								(if initializer_owner keytable_init nil)
								ensure_agg_expr
								(build_scalar_single_query_stage_fill_plan
									prepared_src stage grouptbl keys key_names
									(car lowering_ags) (cadr lowering_ags)
									(car aggregate_cols) (cadr aggregate_cols)))
							(if query_input
								(cons (quote !begin)
									(merge (list
										nested_prepare
										nested_materialize
										(if initializer_owner (list keytable_init) (list)) ensure_agg_columns computed_order_plans
										/* Aggregates already emit their group keys. Lower a key-only
										collector only for the initializer that consumes it. */
										(if (and initializer_owner (empty_list? ags))
											(list (if (union_block? src)
												(build_union_group_aggregates_insert_plan prepared_src stage grouptbl keys key_names (list aggregate_count_descriptor))
												(build_query_group_collect_plan prepared_src grouptbl keys key_names)))
											(list)) agg_plans empty_aggregate_seed_plans))) (if scalar_order_base_stage (list (quote !begin) nested_prepare_expr (if initializer_owner keytable_init nil) aggregate_prepare_expr) (list (quote !begin) nested_prepare_expr (if share_prepare
									(list (list (quote lambda) (list prepare_columns) init_or_prepare)
										(list (quote lambda) (list (physical_query_tx_symbol)) aggregate_prepare_expr))
									init_or_prepare)))))))
					(define recmap_plan (if (and (empty_list? range_recmap_candidates)
						(nil? recmap_candidate)) lowered_plan_core
						(cons (quote !begin)
							(merge (list
								(map range_recmap_candidates group_range_recmap_binding)
								(if (nil? recmap_candidate) (list)
									(list (nested_scalar_recmap_binding recmap_candidate)))
								(list lowered_plan_core))))))
					(define lookup_cached_plan (if (nil? scalar_order_cache)
						recmap_plan
						(list (quote !begin) (nth scalar_order_cache 4) recmap_plan)))
					(define lowered_plan (if (empty_list? invariant_probe_bindings)
						lookup_cached_plan
						(cons (quote begin) (merge (list invariant_probe_bindings (list lookup_cached_plan))))))
					(if (not (nil? observed_key)) (planner_queryplan_observation_read_expr observed_key)
						(if (nil? base_group_into_plan)
							lowered_plan
							(list
								(list (quote lambda) (list base_group_fill) lowered_plan)
								(list (quote lambda) (list (physical_query_tx_symbol)) base_group_into_plan))))))))))

(define lower_orc_stage_prepare (lambda (stage)
	(begin
		(define src (os_source stage))
		(if (not (source_is_base_table? src))
			(neumann_fail "build_queryplan" "ORC stage lowering only supports base tables")
			true)
		(define map_params (cons (quote $set)
			(map (os_mapcols stage) (lambda (col) (symbol col)))))
		(define mapped_expr (cons (os_mapfn stage) map_params))
		(define mapreduce_expr
			(list (quote lambda)
				(cons (quote __orc_acc) map_params)
				(list (os_reducefn stage) (quote __orc_acc) mapped_expr)))
		(list (quote createcolumn)
			(source_table_expr src)
			(os_column stage)
			"any"
			(quoted_runtime_list '())
			(list (quote list)
				"temp" true "runtime_only" true
				"sortcols" (quoted_runtime_list (os_sortcols stage))
				"sortdirs" (cons (quote list) (os_sortdirs stage))
				"partitioncount" (os_partitioncount stage)
				"mapcols" (quoted_runtime_list (os_mapcols stage))
				"mapreducefn" mapreduce_expr
				"reduceinit" (os_reduceinit stage))))))

/* A window owns its original pre-projection row domain. ORC filters only
prewarm a subset; the generated reducer itself must skip nonmembers. */
(define lower_window_stage_prepare (lambda (stage)
	(match stage
		'(_ _id source column sortcols sortdirs partitioncount mapcols mapfn reducefn reduceinit facts)
		(begin
			(if (not (source_is_base_table? source))
				(neumann_fail "build_queryplan" "window-stage lowering only supports base tables")
				true)
			(define condition (qassoc_get facts (quote condition) true))
			(if (or (not (empty_list? (query_expr_session_reads condition)))
				(not (expr_only_refs_alias? (source_alias source) (source_alias source) condition))
				(query_requires_fresh_invocation? condition (lambda (_id) nil) false))
				(neumann_fail "build_queryplan"
					"ordered window with invocation-dependent input needs a query-local carrier")
				true)
			(define filtercols (extract_columns_for_alias source condition))
			(define inputcols (merge_unique (list mapcols filtercols)))
			(define map_params (cons (quote $set) (map inputcols symbol)))
			(define mapped_expr (cons mapfn (cons '$set (map mapcols symbol))))
			(define member_expr (scan_order_sort_callback_symbols inputcols '()
				(lower_column_expr_for_alias source condition)))
			(if (not (empty_list? (expression_referenced_bindings
				(list (quote lambda) map_params member_expr)
				(list (symbol "tx") (symbol "session") (symbol "$tx")))))
				(neumann_fail "build_queryplan"
					"ordered window input requires caller context outside its row columns")
				true)
			/* Window reducers accept declared key equivalence explicitly. The
			physical owner binds row-only callbacks; no source snapshot is captured. */
			(define partition_equivalent (window_key_equivalence_callback source (slice sortcols 0 partitioncount)))
			(define order_equivalent (window_key_equivalence_callback source (slice sortcols partitioncount (count sortcols))))
			(define reduce_expr (list reducefn '__orc_acc mapped_expr partition_equivalent order_equivalent))
			(define mapreduce_expr
				(list (quote lambda)
					(cons (quote __orc_acc) map_params)
					(if (expression_equal? condition true) reduce_expr
						(list 'if member_expr reduce_expr
							(list 'begin (list '$set nil) '__orc_acc)))))
			(list (quote createcolumn)
				(source_table_expr source)
				column
				"any"
				(quoted_runtime_list '())
				(list (quote list)
					"temp" true "runtime_only" true
					"sortcols" (quoted_runtime_list sortcols)
					"sortdirs" (cons (quote list) sortdirs)
					"partitioncount" partitioncount
					"mapcols" (quoted_runtime_list inputcols)
					"mapreducefn" mapreduce_expr
					"reduceinit" reduceinit)))
		_ (neumann_fail "build_queryplan" "malformed window-stage"))))

(define lower_orc_stage_materialize (lambda (stage)
	(match stage
		'(_ _id src col _sortcols _sortdirs _partitioncount _mapcols _mapfn _reducefn _reduceinit _facts)
		(if (not (source_is_base_table? src))
			(neumann_fail "build_queryplan" "ORC materialization expects base table source")
			(compile_scan_plan (quote scan)
				(physical_query_tx_symbol)
				(source_table_expr src)
				(quoted_runtime_list '())
				(list (quote lambda) '() true)
				(quoted_runtime_list (list col))
				(scan_mapreduce_expr (list (quote __orc_value)) (quote +)
					(list (quote if) (list (quote nil?) (quote __orc_value)) 0 1))
				0
				(quote +)
				false))
		_ nil)))

(define lower_window_stage_materialize (lambda (stage)
	(match stage
		'(_ _id src col _sortcols _sortdirs _partitioncount _mapcols _mapfn _reducefn _reduceinit facts)
		(if (not (source_is_base_table? src))
			(neumann_fail "build_queryplan" "window materialization expects base table source")
			(begin
				(define filtercols (qassoc_get facts (quote physical_filtercols) '()))
				(define filterfn (qassoc_get facts (quote physical_filterfn)
					(list (quote lambda) '() true)))
				(compile_scan_plan (quote scan)
					(physical_query_tx_symbol)
					(source_table_expr src)
					(quoted_runtime_list filtercols)
					filterfn
					(quoted_runtime_list (list col))
					(scan_mapreduce_expr (list (quote __orc_value)) (quote +)
						(list (quote if) (list (quote nil?) (quote __orc_value)) 0 1))
					0
					(quote +)
					false)))
		_ nil)))

(define lower_stage_materialize (lambda (stage)
	(if (orc_stage? stage)
		(lower_orc_stage_materialize stage)
		(if (window_stage? stage)
			(lower_window_stage_materialize stage)
			nil))))

(define lower_stage_materialize_all (lambda (stages)
	(filter (map (coalesceNil stages '()) lower_stage_materialize)
		(lambda (plan) (not (nil? plan))))))

(define lower_stage_prepare_using (lambda (all_stages lookup_stages stage include_nested_prepares)
	(if (group_stage? stage)
		(lower_group_stage_prepare_using all_stages lookup_stages stage include_nested_prepares nil)
		(if (orc_stage? stage)
			(lower_orc_stage_prepare stage)
			(if (window_stage? stage)
				(lower_window_stage_prepare stage)
				(neumann_fail "build_queryplan" "unknown logical stage"))))))
(define nested_stage_catalog (lambda (stage)
	(begin
		(define input (if (group_stage? stage) (gs_input stage) nil))
		(define catalog (if (query_block? input)
			(merge_unique (list
				(lowering_catalog_stages (qassoc_get (gs_facts stage) (quote stage_catalog) '()))
				(query_block_stage_catalog input)))
			'()))
		(define nested (if (query_block? input)
			(merge_unique (list
				(qb_stages input)
				(query_block_probe_expr_stages input)))
			'()))
		(unique_stages_by_id
			(merge (list
				(list stage)
				catalog
				(merge (map nested nested_stage_catalog))))))))

(define stage_catalog_entries (lambda (stages)
	(if (lowering_catalog? stages)
		(lowering_catalog_stages stages)
		(merge (map (coalesceNil stages '()) (lambda (stage)
			(if (lowering_catalog? stage)
				(lowering_catalog_stages stage)
				(list stage))))))))

(define merge_stage_catalogs (lambda (catalogs)
	(unique_stages_by_id
		(merge (map (coalesceNil catalogs '()) lowering_catalog_stages)))))

(define stage_catalog_with_nested (lambda (stages)
	(unique_stages_by_id
		(merge (map (stage_catalog_entries stages) nested_stage_catalog)))))

(define lower_group_stage (lambda (stage result_consumer)
	(begin
		(define src (gs_input stage))
		(if (and (not (query_block? src)) (not (source_is_base_table? src)))
			(neumann_fail "build_queryplan" "group-stage lowering expects a base table or query-block input")
			true)
		(define tbl (group_stage_input_name stage))
		(define alias (group_stage_input_alias stage))
		(define keys (if (empty_list? (gs_keys stage)) '(1) (gs_keys stage)))
		(define ags (gs_aggregates stage))
		(define condition (coalesceNil (qassoc_get (gs_facts stage) (quote condition) true) true))
		(define key_names (group_key_cols keys))
		(define stage_catalog (lowering_catalog_rebind (group_stage_lowering_catalog stage)
			(stage_catalog_with_nested
				(merge (list
					(nested_stage_catalog stage)
					(if (query_block? src) (query_block_stage_catalog src) '()))))))
		(list (quote begin)
			(lower_group_stage_prepare_using stage_catalog stage_catalog stage true nil)
			(lower_query_block_core
				(group_stage_final_block stage_catalog stage (group_stage_final_extra_sources_using stage_catalog stage)) result_consumer)))))

(define row_number_get_column? (lambda (col expr)
	(match expr
		'(fn _tblvar _ignore column _json_path)
		(and (equal? fn (quote get_column)) (equal? column col))
		_ false)))

(define row_number_stage_filter_from_condition (lambda (col condition)
	(match condition
		'(op expr limit) (if (row_number_get_column? col expr)
			(if (equal? op (quote <=))
				(list (quote le) limit)
				(if (or (equal? op (quote equal??)) (equal? op (quote equal?)))
					(list (quote eq) limit)
					nil))
			nil)
		_ nil)))

/* Ordered scans need total ordering relations, not SQL predicates which return
UNKNOWN for NULL. Resolve collation exactly as the ordinary ORDER BY lowerer. */
(define window_scan_dirs (lambda (src sortcols sortdirs)
	(map (zip sortcols sortdirs) (lambda (item)
		(collate (source_column_order_collation src (car item)) (cadr item))))))

/* Partitions are equivalence classes of their declared total ordering.
This keeps NULL distinct from zero and text keys in their SQL collation class. */
(define window_partition_equal_expr (lambda (src columns left right)
	(combine_where_terms (mapIndex columns (lambda (index column)
		(begin
			(define left_value (if (single_source? columns) left (list 'nth left index)))
			(define right_value (if (single_source? columns) right (list 'nth right index)))
			(define less (collate (source_column_order_collation src column) false))
			(list 'and (list 'not (list less left_value right_value))
				(list 'not (list less right_value left_value)))))) true)))

(define window_key_equivalence_callback (lambda (src columns)
	(list 'lambda (list 'left_key 'right_key)
		(window_partition_equal_expr src columns 'left_key 'right_key))))

(define count_star_field_title (lambda (fields)
	(match (coalesceNil fields '())
		'(title expr) (match expr
			'(fn seed reduce init) (if (and (equal? fn (quote aggregate))
				(and (equal? seed 1)
					(and (equal? reduce (quote +)) (equal? init 0))))
				title
				nil)
			_ nil)
		_ nil)))

(define row_number_count_match_expr (lambda (mode rownum limit)
	(if (equal? mode (quote eq))
		(list (quote equal?) rownum limit)
		(list (quote <=) rownum limit))))

(define row_number_count_mapfn (lambda (mapcols)
	(list (quote lambda)
		(map (coalesceNil mapcols '()) (lambda (col) (symbol col)))
		(if (empty_list? mapcols)
			true
			(if (single_source? mapcols)
				(symbol (car mapcols))
				(cons (quote list) (map mapcols (lambda (col) (symbol col)))))))))

(define row_number_count_reducefn (lambda (src columns mode limit)
	(list (quote lambda) (list (quote state) (quote partition_key))
		(list (quote begin)
			(list (quote define) (quote cnt) (list (quote car) (quote state)))
			(list (quote define) (quote prev_partition) (list (quote cadr) (quote state)))
			(list (quote define) (quote prev_rownum) (list (quote car) (list (quote cdr) (list (quote cdr) (quote state)))))
			(list (quote define) (quote same_partition) (list (quote and)
				(list (quote not) (list (quote equal?) (quote prev_rownum) 0))
				(window_partition_equal_expr src columns (quote partition_key) (quote prev_partition))))
			(list (quote define) (quote next_rownum) (list (quote if) (quote same_partition) (list (quote +) (quote prev_rownum) 1) 1))
			(list (quote define) (quote include_row) (row_number_count_match_expr mode (quote next_rownum) limit))
			(list (quote list)
				(list (quote +) (quote cnt) (list (quote if) (quote include_row) 1 0))
				(quote partition_key)
				(quote next_rownum))))))

/* A fused scan may filter before the window only for the defining input.
Outer consumer predicates remain above that boundary. */
(define window_stage_input_matches? (lambda (stage condition)
	(expression_equal? (coalesceNil condition true)
		(qassoc_get (os_facts stage) 'condition true))))

(define row_number_stage? (lambda (stage)
	(match stage
		'(_ id _source _column _sortcols _sortdirs _partitioncount _mapcols _mapfn _reducefn _reduceinit _facts)
		(and (window_stage? stage)
			(and (string? id)
				(equal? (substr id 0 18) "window-row-number:")))
		_ false)))

(define replace_row_number_expr (lambda (src col expr)
	(match expr
		((symbol if) presence nil_expr inner) (list (quote if) presence nil_expr (replace_row_number_expr src col inner))
		((quote if) presence nil_expr inner) (list (quote if) presence nil_expr (replace_row_number_expr src col inner))
		((symbol get_column) tblvar tbl_ignorecase column col_ignorecase) (if (and (equal? column col) (source_alias_matches? src (source_alias src) tblvar tbl_ignorecase))
			(quote __row_number)
			expr)
		((quote get_column) tblvar tbl_ignorecase column col_ignorecase) (if (and (equal? column col) (source_alias_matches? src (source_alias src) tblvar tbl_ignorecase))
			(quote __row_number)
			expr)
		(cons head tail) (cons head (map tail (lambda (item) (replace_row_number_expr src col item))))
		_ expr)))

(define lower_row_number_result_fields (lambda (src col fields)
	(map_assoc fields (lambda (_title expr)
		(lower_column_expr_for_alias src (replace_row_number_expr src col expr))))))

/* The ordered window scan also satisfies every leading prefix of its
partition/order keys. Additional native keys only order consumer ties. */
(define row_number_order_compatible? (lambda (src order_items sortcols sortdirs)
	(if (empty_list? order_items)
		true
		(and
			(<= (count order_items) (count sortcols))
			(equal? (order_cols_for_alias src order_items) (slice sortcols 0 (count order_items)))
			(equal? (serialize (order_relations_for_source src order_items))
				(serialize (slice (window_scan_dirs src sortcols sortdirs) 0 (count order_items))))))))

/* Offset windows are streamable when the result has no requested order or its
order is exactly the semantic PARTITION BY + window ORDER BY sequence. Only an
incompatible consumer order needs the ORC materialization barrier. This is a
physical decision: the logical window-stage remains independent of scan/ORC. */
(define window_offset_stage? (lambda (stage)
	(and (window_stage? stage)
		(equal? (qassoc_get (os_facts stage) (quote kind) nil) (quote ordered-window))
		(or
			(equal? (qassoc_get (os_facts stage) (quote window_function) nil) "LAG")
			(equal? (qassoc_get (os_facts stage) (quote window_function) nil) "LEAD")))))

(define window_offset_order_compatible? (lambda (src order_items stage)
	(if (empty_list? order_items)
		true
		(and
			(equal? (order_cols_for_alias src order_items) (os_sortcols stage))
			(equal?
				(serialize (order_relations_for_source src order_items))
				(serialize (window_scan_dirs src (os_sortcols stage)
					(qassoc_get (os_facts stage) (quote window_stream_sortdirs) (os_sortdirs stage)))))))))

(define window_offset_column_position (lambda (columns target position)
	(match columns
		(cons col rest) (if (equal? col target) position
			(window_offset_column_position rest target (+ position 1)))
		_ (neumann_fail "build_queryplan" (concat "window input column not found: " target)))))

(define window_offset_slot_symbol (lambda (slot column)
	(symbol (concat "__window_slot_" slot "_" column))))

(define window_offset_emit_params (lambda (window_size stride selected_slot alias mapcols)
	(merge (map (produceN window_size) (lambda (slot)
		(map (produceN stride) (lambda (column)
			(if (equal? slot selected_slot)
				(symbol (concat alias "." (nth mapcols column)))
				(window_offset_slot_symbol slot column)))))))))

(define replace_window_offset_expr (lambda (src replacements expr)
	(match expr
		((symbol get_column) tblvar tbl_ignorecase column col_ignorecase)
		(if (source_alias_matches? src (source_alias src) tblvar tbl_ignorecase)
			(qassoc_get replacements column expr) expr)
		((quote get_column) tblvar tbl_ignorecase column col_ignorecase)
		(if (source_alias_matches? src (source_alias src) tblvar tbl_ignorecase)
			(qassoc_get replacements column expr) expr)
		(cons head tail) (cons head (map tail (lambda (item)
			(replace_window_offset_expr src replacements item))))
		_ expr)))

(define window_offset_fresh_state_expr (lambda (skip window_size stride)
	(cons (quote list) (merge (list
		(list skip 0 stride)
		(map (produceN (* window_size stride)) (lambda (_index) nil)))))))

(define window_offset_stage_stream_dirs (lambda (stage)
	(qassoc_get (os_facts stage) (quote window_stream_sortdirs) (os_sortdirs stage))))

(define window_offset_stages_compatible? (lambda (stages reference)
	(reduce stages (lambda (compatible stage)
		(and compatible
			(and (window_offset_stage? stage)
				(and (equal? (source_schema (os_source stage)) (source_schema (os_source reference)))
					(and (equal? (source_relation (os_source stage)) (source_relation (os_source reference)))
						(and (equal? (os_sortcols stage) (os_sortcols reference))
							(and (equal? (os_partitioncount stage) (os_partitioncount reference))
								(and (window_stage_input_matches? stage
									(qassoc_get (os_facts reference) 'condition true))
									(equal? (serialize (window_offset_stage_stream_dirs stage))
										(serialize (window_offset_stage_stream_dirs reference))))))))))) true)))

(define window_offset_max_for_function (lambda (stages fn)
	(reduce stages (lambda (largest stage)
		(if (equal? (qassoc_get (os_facts stage) (quote window_function) nil) fn)
			(max largest (qassoc_get (os_facts stage) (quote window_offset) 1))
			largest)) 0)))

(define lower_fused_window_offset_block (lambda (block result_consumer)
	(match (qb_stages block)
		(cons stage rest) (if (not (window_offset_stages_compatible? (cons stage rest) stage))
			nil
			(match (qb_sources block)
				(cons src src_rest) (if (or (not (empty_list? src_rest))
					(or (not (source_is_base_table? src))
						(or (not (nil? (qb_limit block))) (not (nil? (qb_offset block))))))
					nil
					(if (or
						(not (equal? (source_schema (os_source stage)) (source_schema src)))
						(not (equal? (source_relation (os_source stage)) (source_relation src))))
						nil
						(if (not (window_offset_order_compatible? src (coalesceNil (qb_order block) '()) stage))
							nil
							(begin
								(define stages (cons stage rest))
								(define facts (os_facts stage))
								(define max_lag (window_offset_max_for_function stages "LAG"))
								(define max_lead (window_offset_max_for_function stages "LEAD"))
								(define fields (expand_query_block_fields (list src) (qb_fields block) '()))
								(define condition (combine_where (qb_where block) (source_join_expr src)))
								(define pre_condition (qassoc_get facts 'condition true))
								(define post_filter (not (window_stage_input_matches? stage condition)))
								(define filtercols (merge_unique (list (extract_columns_for_alias src pre_condition))))
								(define fieldcols (merge_unique (extract_assoc fields (lambda (_title expr)
									(extract_columns_for_alias src expr)))))
								(define outputcols (if post_filter
									(merge_unique (list fieldcols (extract_columns_for_alias src condition))) fieldcols))
								(define mapcols (merge_unique (list
									(filter outputcols (lambda (column) (not (contains? (map stages os_column) column))))
									(merge (map stages os_mapcols)))))
								(define stride (count mapcols))
								(define window_size (+ max_lag max_lead 1))
								(define selected_slot max_lag)
								(define emit_params (window_offset_emit_params
									window_size stride selected_slot (source_alias src) mapcols))
								(define replacements (map stages (lambda (window_stage)
									(begin
										(define stage_facts (os_facts window_stage))
										(define stage_fn (qassoc_get stage_facts (quote window_function) nil))
										(define stage_offset (qassoc_get stage_facts (quote window_offset) 1))
										(define value_col (qassoc_get stage_facts (quote window_value_column) nil))
										(define value_slot (if (equal? stage_fn "LAG")
											(- selected_slot stage_offset) (+ selected_slot stage_offset)))
										(list (os_column window_stage)
											(window_offset_slot_symbol value_slot
												(window_offset_column_position mapcols value_col 0)))))))
								/* The selected row receives its ordinary alias.column parameter
								names. Only the logical window column is replaced, so the standard
								expression lowerer still owns SQL value semantics. */
								(define row_expr (list (quote resultrow) (cons (quote list)
									(map_assoc fields (lambda (_title expr)
										(lower_column_expr_for_alias src
											(replace_window_offset_expr src replacements expr)))))))
								/* Post-window predicates see the selected row and its completed
								LAG/LEAD slots. A reducing consumer receives an explicit admission
								bit so a rejected row cannot contribute even a NULL value. */
								(define emit_expr (list (quote lambda) emit_params
									(if post_filter
										(list 'if (lower_column_expr_for_alias src
											(replace_window_offset_expr src replacements condition))
											(if (nil? result_consumer) row_expr (list 'list true row_expr))
											(if (nil? result_consumer) nil (list 'list false nil)))
										row_expr)))
								(define emit_reducer (if (and post_filter (not (nil? result_consumer)))
									(list 'lambda (list 'acc 'packet)
										(list 'if (list 'car 'packet)
											(result_consumer_fold result_consumer 'acc (list 'cadr 'packet)) 'acc))
									(result_consumer_reducer result_consumer)))
								(define filter_expr (list (quote lambda)
									(map filtercols (lambda (column)
										(scan_callback_symbol_for_alias (source_alias src) column)))
									(lower_column_expr_for_alias src pre_condition)))
								(define map_params (map mapcols (lambda (column) (symbol (concat (source_alias src) "." column)))))
								(define mapped_expr (cons (quote list) map_params))
								(define fresh_window (window_offset_fresh_state_expr
									max_lead window_size stride))
								(define partition_cols (slice (os_sortcols stage) 0 (os_partitioncount stage)))
								(define row_partition (if (empty_list? partition_cols)
									nil
									(if (single_source? partition_cols)
										(list (quote nth) (quote mapped)
											(window_offset_column_position mapcols (car partition_cols) 0))
										(cons (quote list) (map partition_cols (lambda (column)
											(list (quote nth) (quote mapped)
												(window_offset_column_position mapcols column 0))))))))
								(define common_bindings (list
									(list 'define 'initialized (list 'car 'state))
									(list 'define 'previous_partition (list 'cadr 'state))
									(list 'define 'old_window (list 'nth 'state 2))
									(list 'define 'current_partition row_partition)
									(list 'define 'same_partition (list 'and 'initialized
										(window_partition_equal_expr src partition_cols 'previous_partition 'current_partition)))))
								(define reduce_expr (if (nil? result_consumer)
									(list (quote lambda) (list (quote state) (quote mapped))
										(cons 'begin (merge (list common_bindings (list
											(list (quote define) (quote active_window) (list (quote if)
												(quote same_partition)
												(quote old_window)
												(list (quote begin)
													(list (quote if) (list (quote and) (quote initialized) (> max_lead 0))
														(list (quote window_flush) (quote old_window) emit_expr max_lead)
														nil)
													fresh_window)))
											(list (quote window_mut) (quote active_window) emit_expr (quote mapped))
											(list (quote list) true (quote current_partition) (quote active_window)))))))
									(begin
										(define consumer_value (result_consumer_temporary (list emit_expr row_partition fresh_window) 0))
										(define window_packet (result_consumer_temporary
											(list emit_expr row_partition fresh_window consumer_value) 0))
										(define flush_previous (list 'if (list 'and 'initialized (> max_lead 0))
											(list 'cadr (list 'window_flush_reduce 'old_window emit_expr max_lead
												emit_reducer (list 'nth 'state 3)))
											(list 'nth 'state 3)))
										(define active_window (list 'if 'same_partition 'old_window fresh_window))
										/* State transitions consume functional window results. Only the
										generic optimizer may select an in-place implementation after
										proving that the input window has no surviving borrower. */
										(list 'lambda (list 'state 'mapped)
											(cons 'begin (merge (list common_bindings (list
												(list 'define consumer_value (list 'if 'same_partition (list 'nth 'state 3) flush_previous))
												(list 'define 'active_window active_window)
												(list 'define window_packet (list 'window_reduce 'active_window emit_expr 'mapped
													emit_reducer consumer_value))
												(list 'list true 'current_partition (list 'car window_packet) (list 'cadr window_packet))))))))))
								(define mapreduce_expr (list (quote lambda)
									(cons (quote state) map_params)
									(list reduce_expr (quote state) mapped_expr)))
								(define scan_expr (compile_scan_plan (quote scan_order)
									(physical_query_tx_symbol)
									(source_table_expr src)
									(cons (quote list) filtercols)
									filter_expr
									(quoted_runtime_list (os_sortcols stage))
									(cons (quote list) (window_scan_dirs src (os_sortcols stage)
										(window_offset_stage_stream_dirs stage)))
									0 0 -1
									(cons (quote list) mapcols)
									mapreduce_expr
									(if (nil? result_consumer)
										(list (quote list) false nil fresh_window)
										(list 'list false nil fresh_window (result_consumer_initialize result_consumer)))
									(source_outer? src)))
								(if (nil? result_consumer)
									(if (> max_lead 0)
										(list
											(list (quote lambda) (list (quote final_state))
												(list (quote if) (list (quote car) (quote final_state))
													(list (quote window_flush) (list (quote nth) (quote final_state) 2) emit_expr max_lead)
													nil))
											scan_expr)
										scan_expr)
									(begin
										(define final_flush (list 'window_flush_reduce (list 'nth 'final_state 2) emit_expr max_lead
											emit_reducer (list 'nth 'final_state 3)))
										(define completion (if (> max_lead 0)
											(list 'if (list 'car 'final_state) (list 'cadr final_flush) (list 'nth 'final_state 3))
											(list 'nth 'final_state 3)))
										(list (list 'lambda (list 'final_state) completion) scan_expr)))))))
				_ nil))
		_ nil)))
/* Only a single, unpartitioned rank has a global upper bound. The
ordered scan counts accepted inputs, so it may stop at that bound. Keep
the lower bound in the continuation to preserve the original numbering. */
(define row_number_scan_limit (lambda (block partitioncount rank_filter)
	(if (or (nil? rank_filter) (not (equal? partitioncount 0))
		(not (nil? (qb_limit block))) (not (nil? (qb_offset block))))
		(coalesceNil (qb_limit block) -1)
		(reduce (car rank_filter) (lambda (limit bound)
			(begin
				(define value (cadr bound))
				(if (and (equal? (car bound) (quote <=))
					(> value 0) (equal? value (floor value))
					(or (< limit 0) (< value limit)))
					value
					limit))) -1))))

(define lower_fused_row_number_block (lambda (block result_consumer)
	(match (qb_stages block)
		(cons stage rest) (if (or (not (empty_list? rest)) (not (row_number_stage? stage)))
			nil
			(match (qb_sources block)
				(cons src src_rest) (if (or (not (empty_list? src_rest)) (not (source_is_base_table? src)))
					nil
					(match stage
						'(_ _id stage_src col sortcols sortdirs partitioncount mapcols _mapfn _reducefn _reduceinit _facts)
						(if (or (not (equal? (source_schema stage_src) (source_schema src)))
							(not (equal? (source_relation stage_src) (source_relation src))))
							nil
							(begin
								(define fields (expand_query_block_fields (qb_sources block) (qb_fields block) '()))
								(define condition (combine_where (qb_where block) (source_join_expr src)))
								/* A continuation may reject a numbered row. Only a
								fully matching input can take LIMIT in the producer. */
								(if (or (expr_contains_driver_membership? condition)
									(not (nil? (qb_offset block))))
									nil
									(if (or
										(and (not (nil? (qb_limit block)))
											(not (window_stage_input_matches? stage condition)))
										(not (row_number_order_compatible? src (coalesceNil (qb_order block) '()) sortcols sortdirs)))
										nil
										(begin
											(define pre_condition (qassoc_get (os_facts stage) 'condition true))
											(define membership (driver_membership_for_source src pre_condition))
											(define membership_table_expr (if (nil? membership) nil (recset_project_join_expr_for_membership src membership)))
											(define effective_membership (if (nil? membership_table_expr) nil membership))
											(define effective_pre_condition (strip_driver_membership_for_source src pre_condition effective_membership))
											(define effective_condition (strip_driver_membership_for_source src condition effective_membership))
											(define membership_var (symbol "__membership_recset"))
											(define membership_filter_expr (if (nil? membership_table_expr)
												true
												(recset_contains_call_expr membership_var)))
											(define filter_condition (combine_where membership_filter_expr effective_pre_condition))
											(define rewritten_condition (replace_row_number_expr src col effective_condition))
											(define filtercols (merge_unique (list
												(if (nil? membership_table_expr) '() (list "$recset_contains"))
												(extract_columns_for_alias src effective_pre_condition))))
											(define fieldcols (merge_unique (extract_assoc fields (lambda (_title expr)
												(extract_columns_for_alias src expr)))))
											(define scan_mapcols (merge_unique (list (without_col fieldcols col) mapcols
												(without_col (extract_columns_for_alias src effective_condition) col))))
											(define filter_expr (list (quote lambda)
												(map filtercols (lambda (filter_col) (scan_callback_symbol_for_alias (source_alias src) filter_col)))
												(lower_column_expr_for_alias src filter_condition)))
											(define row_expr (list (quote resultrow)
												(cons (quote list) (lower_row_number_result_fields src col fields))))
											(define consumer_value (if (nil? result_consumer) nil
												(result_consumer_temporary (list row_expr rewritten_condition) 0)))
											(define continuation_expr (list 'lambda
												(if (nil? result_consumer) (list '__row_number) (list '__row_number consumer_value))
												(list 'if (lower_column_expr_for_alias src rewritten_condition)
													(if (nil? result_consumer) row_expr
														(result_consumer_fold result_consumer consumer_value row_expr))
													(if (nil? result_consumer) nil consumer_value))))
											(define map_params (map scan_mapcols (lambda (map_col) (symbol (concat (source_alias src) "." map_col)))))
											(define mapped_expr (list (quote list)
												(row_number_scan_partition_expr (source_alias src) partitioncount mapcols)
												continuation_expr))
											(define reduce_expr (list (quote lambda) (list (quote state) (quote mapped))
												(list (quote begin)
													(list (quote define) (quote prev_partition) (list (quote car) (quote state)))
													(list (quote define) (quote prev_rownum) (list (quote cadr) (quote state)))
													(list (quote define) (quote row_partition) (list (quote car) (quote mapped)))
													(list (quote define) (quote continuation) (list (quote cadr) (quote mapped)))
													(list (quote define) (quote same_partition) (list (quote and)
														(list (quote not) (list (quote equal?) (quote prev_rownum) 0))
														(window_partition_equal_expr src (slice sortcols 0 partitioncount)
															(quote row_partition) (quote prev_partition))))
													(list (quote define) (quote next_rownum) (list (quote if) (quote same_partition) (list (quote +) (quote prev_rownum) 1) 1))
													(if (nil? result_consumer) (list 'continuation 'next_rownum) true)
													(if (nil? result_consumer) (list 'list 'row_partition 'next_rownum)
														(list 'list 'row_partition 'next_rownum
															(list 'continuation 'next_rownum (list 'nth 'state 2)))))))
											(define mapreduce_expr (list (quote lambda)
												(cons (quote state) map_params)
												(list reduce_expr (quote state) mapped_expr)))
											(define scan_expr (compile_scan_plan (quote scan_order)
												(physical_query_tx_symbol)
												(source_table_expr src)
												(cons (quote list) filtercols)
												filter_expr
												(quoted_runtime_list sortcols)
												(cons (quote list) (window_scan_dirs src sortcols sortdirs))
												0
												(coalesceNil (qb_offset block) 0)
												(row_number_scan_limit block partitioncount (extract_row_number_filter src col condition))
												(cons (quote list) scan_mapcols)
												mapreduce_expr
												(if (nil? result_consumer) (list 'list nil 0)
													(list 'list nil 0 (result_consumer_initialize result_consumer)))
												(source_outer? src)))
											(define scan_expr (if (nil? result_consumer) scan_expr
												(list (list 'lambda (list 'final_state) (list 'nth 'final_state 2)) scan_expr)))
											(if (nil? membership_table_expr)
												scan_expr
												(list
													(list (quote lambda) (list membership_var) scan_expr)
													membership_table_expr)))))))
						_ nil))
				_ nil))
		_ nil)))
(define lower_row_number_count_scan (lambda (title src sortcols sortdirs mapcols filter result_consumer)
	(match filter '(mode limit)
		(result_consumer_single result_consumer (list (quote resultrow)
			(list (quote list) title
				(list (quote car)
					(compile_scan_plan (quote scan_order)
						(physical_query_tx_symbol)
						(source_table_expr src)
						(quoted_runtime_list '())
						(list (quote lambda) '() true)
						(quoted_runtime_list sortcols)
						(cons (quote list) (window_scan_dirs src sortcols sortdirs))
						0
						0
						-1
						(quoted_runtime_list mapcols)
						(list (quote lambda)
							(cons (quote __scan_acc) (map mapcols symbol))
							(list (row_number_count_reducefn src mapcols mode limit)
								(quote __scan_acc)
								(cons (row_number_count_mapfn mapcols) (map mapcols symbol))))
						(list (quote list) 0 nil 0)
						false)))))
		_ nil)))
(define lower_row_number_top_count_block (lambda (block result_consumer)
	(match (qb_stages block)
		(list stage) (if (or (not (row_number_stage? stage))
			(not (window_stage_input_matches? stage true)))
			nil
			(match stage
				(list _ _id src col sortcols sortdirs _partitioncount mapcols _mapfn _reducefn _reduceinit _facts)
				(match src (list alias schema relation _outer _join declarations)
					(begin
						(define title (count_star_field_title (qb_fields block)))
						(define filter (row_number_stage_filter_from_condition col (qb_where block)))
						(if (or (nil? title) (or (nil? filter) (not (number? (cadr filter)))))
							nil
							(lower_row_number_count_scan title src sortcols sortdirs mapcols filter result_consumer)))
					_ nil)
				_ nil))
		_ nil)))

(define global_membership_row_count_block? (lambda (block)
	(and (empty_list? (qb_group block))
		(and (nil? (qb_having block))
			(and (empty_list? (coalesceNil (qb_order block) '()))
				(aggregate_pushdown_count_fields? (qb_fields block)))))))

/* A selected predicate-RecSet is already the exact input relation consumed by
the count scan. Building a one-row query group on top cannot reduce any work;
it only materializes the same rows again. This capability check deliberately
uses the common access-path enumerator and cost comparator, so new descriptor
kinds inherit the global aggregate consumer without expression-specific code. */
(define global_row_count_access_path_selected? (lambda (block)
	(begin
		(define sources (qb_sources block))
		(define plan (if (empty_list? sources) nil
			(query_block_join_plan block sources)))
		(define driver (if (nil? plan) nil
			(join_optimizer_source_by_alias sources
				(join_optimizer_tree_first_alias plan))))
		(if (or (nil? driver)
			(or (not (source_is_base_table? driver))
				(source_unique_point_condition? driver (qb_where block))))
			false
			(begin
				(define default_alias (qassoc_get (qb_facts block) (quote default_alias)
					(source_alias driver)))
				(define candidates (scan_access_path_candidates
					driver sources default_alias (qb_where block) nil
					(planner_context_session (qb_facts block))
					(planner_context_tx (qb_facts block))))
				(not (nil? (scan_access_path_preferred_candidate driver candidates))))))))

(define lower_grouped_query_block_with_stages (lambda (block result_consumer)
	(begin
		(define fused_top_count (lower_row_number_top_count_block block result_consumer))
		(if (not (nil? fused_top_count))
			fused_top_count
			(begin
				(define stage_lookup (query_block_stage_lookup block))
				(define rewritten (query_block_with_scalar_first_probes_using stage_lookup block))
				(define probe_rewritten (if (expr_contains_session_dependency? (qb_where rewritten))
					(query_block_with_prepared_sources_using stage_lookup rewritten)
					rewritten))
				(define direct_prepared (if (global_membership_row_count_block? probe_rewritten)
					(prepare_simple_query_block_physical_core probe_rewritten) nil))
				(define direct_core (if (nil? direct_prepared) nil (nth direct_prepared 1)))
				/* Physical membership preparation is shared with ordinary SELECT
				lowering. Once it exposes an exact driver carrier, a global row count
				has no reusable grouping dimension: the fused join reducer dominates a
				predicate-specific one-row group table. Selectivity-dependent choices
				remain inside the ordinary membership and join cost models. */
				/* A joined invocation-filtered rank has no shared ORC declaration.
				Its selected native leaf already folds the complete ranked input;
				COUNT consumes that same reducer with one scalar accumulator. The
				prepared core retains the actual window owner in its catalog facts. */
				(define invocation_rank_count (and (not (nil? direct_core))
					(> (count (qb_sources direct_core)) 1)
					(not (nil? (find (query_block_stage_catalog direct_core) (lambda (stage)
						(and (row_number_stage_consumed_by_join? stage
							(query_block_stage_catalog direct_core) (qb_sources direct_core) (qb_where direct_core))
							(not (empty_list? (query_expr_session_reads
								(qassoc_get (os_facts stage) 'condition true)))))) nil)))))
				(define direct_row_count (and (not (nil? direct_core))
					(or invocation_rank_count
						(expr_contains_driver_membership? (qb_where direct_core))
						(global_row_count_access_path_selected? direct_core))))
				(if direct_row_count
					(begin
						(define direct_stage (make_group_stage_for_query_block direct_core '()))
						(define direct_prelude (nth direct_prepared 0))
						(define direct_postlude (nth direct_prepared 2))
						(planner_record_physical_decision
							(list
								(list "decision" (if invocation_rank_count
									"global_invocation_rank_row_count" "global_membership_row_count"))
								(list "chosen" "fused_reduce")
								(list "selection" (if invocation_rank_count "semantic" "dominance"))
								(list "reason" (if invocation_rank_count
									"invocation_rank_has_no_shared_window_carrier"
									"exact_membership_already_owns_reusable_carriers"))
								(list "alternatives" (list
									(list (list "plan" "fused_reduce") (list "status" "chosen"))
									(list (list "plan" "query_group_cache") (list "status" "rejected")
										(list "reason" (if invocation_rank_count
											"invocation_rank_requires_its_native_consumer"
											"redundant_single_group_materialization"))))))
							(planner_context_session (qb_facts direct_core)))
						(if (nil? result_consumer)
							(cons (quote !begin) (merge (list direct_prelude
								(list (lower_direct_query_row_count_stage direct_stage
									(expand_query_block_fields (qb_sources direct_core) (qb_fields direct_core) '())
									(qb_offset direct_core) (qb_limit direct_core) nil))
								direct_postlude (if (empty_list? direct_postlude) '() (list nil)))))
							(result_consumer_with_cleanup direct_prelude
								(lower_direct_query_row_count_stage direct_stage
									(expand_query_block_fields (qb_sources direct_core) (qb_fields direct_core) '())
									(qb_offset direct_core) (qb_limit direct_core) result_consumer)
								direct_postlude)))
					(begin
						(define sources (qb_sources probe_rewritten))
						(define stage_catalog (query_block_stage_catalog rewritten))
						(define dependency_graph (stage_dependency_graph stage_lookup))
						(define outer_prepare_stages (filter (qb_stages rewritten) (lambda (stage)
							(not (group_stage? stage)))))
						(define physical_sources (physicalize_stage_output_sources stage_lookup sources))
						(define driver_src (car physical_sources))
						/* Probe/source preparation is complete. A row-domain driver has
						no maintained table group owner; fold its bound input and dependent
						stages through the existing native query-scope group relation. */
						(if (not (source_is_base_table? driver_src))
							/* A retained query/UNION owns its complete producer, not a
							native table group declaration. Its finished rows use the same
							invocation reducer; inner reusable carriers keep their owners. */
							(if (or (runtime_rows_source? driver_src)
								(query_block? (source_relation driver_src))
								(union_block? (source_relation driver_src)))
								(begin
									(define invocation_group (make_group_stage_for_query_block
										(expand_grouped_query_block probe_rewritten) '()))
									(lower_runtime_rows_group_stage stage_lookup (qb_schema probe_rewritten) invocation_group
										(gs_output invocation_group) (gs_order invocation_group)
										(qb_offset probe_rewritten) (qb_limit probe_rewritten) result_consumer))
								(neumann_fail "build_queryplan" "group-stage source did not lower to a physical driver"))
							(begin
								(define stage_sources (cdr physical_sources))
								(define direct_probe_group (and
									(empty_list? stage_sources)
									(empty_list? (qb_stages probe_rewritten))
									(source_is_base_table? driver_src)
									/* Session-dependent memberships are query-local domains. A base-table
									group cache uses persistent computed columns and cannot represent that
									domain as an immutable column recipe; keep the general query-group
									carrier, whose grouped insert is evaluated inside the query session. */
									(empty_list? (query_expr_session_reads probe_rewritten))
									(expr_contains_driver_membership? (qb_where probe_rewritten))))
								(define post_group_sources
									(filter (cdr sources) (lambda (src)
										(source_needed_after_group? (source_alias driver_src) (qb_group probe_rewritten)
											(merge (list (projection_exprs (qb_fields probe_rewritten))
												(projection_exprs (qb_hidden probe_rewritten))
												(list (coalesceNil (qb_having probe_rewritten) true))
												(order_item_exprs (qb_order probe_rewritten)))) src))))
								/* A fixed one-row scalar partition, including an aggregate with
								HAVING, can supply its value after an empty global aggregate.
								Keep its input/WHERE work; only the projection is consumed later. */
								(define post_group_scalars (filter post_group_sources (lambda (source) (begin
									(define scalar (source_stage_output_stage stage_lookup source))
									(and (group_source_fixed? stage_lookup sources source (qb_group probe_rewritten))
										(reduce (qassoc_get (gs_facts scalar) 'lookup-keys '()) (lambda (closed key)
											(and closed (empty_list? (sql_column_refs key)))) true))))))
								(define final_stage_sources (physicalize_stage_output_sources stage_lookup post_group_sources))
								(define grouped_input_block (make_query_block
									(qb_schema probe_rewritten)
									(cons driver_src stage_sources)
									(qb_fields probe_rewritten)
									(qb_where probe_rewritten)
									(qb_group probe_rewritten)
									(qb_having probe_rewritten)
									(qb_order probe_rewritten)
									(qb_limit probe_rewritten)
									(qb_offset probe_rewritten)
									(qb_hidden probe_rewritten)
									'()
									(qb_facts probe_rewritten)))
								(define main_stage (physical_group_for_block grouped_input_block
									(make_group_stage_for_query_block grouped_input_block post_group_scalars)))
								(define main_stage_lookup (lowering_catalog_with_planning_session
									(lowering_catalog_with_local_stages stage_lookup (list main_stage))
									(planner_context_session (qb_facts block))))
								(if direct_probe_group
									(lower_query_block_core grouped_input_block result_consumer)
									(cons (quote !begin)
										(merge (list
											/* The main group prepare owns nested group stages used by its input.
											Window and ORC stages still require their explicit materialization. */
											(lower_unique_stage_prepares_with_graph dependency_graph stage_lookup outer_prepare_stages)
											(lower_stage_materialize_all outer_prepare_stages)
											(if (invocation_group_stage? main_stage_lookup main_stage)
												/* Final scalar/HAVING sources can read packets prepared by the fill.
												Keep their complete consumer in that SAME native group frame; a
												packet does not escape merely because its table outlives the fill. */
												(list (lower_runtime_group_relation main_stage_lookup (group_stage_schema main_stage) main_stage
													(invocation_group_computed_order_exprs main_stage)
													(lambda (table scope) (list '!begin
														(list 'define (invocation_group_packet_symbol (gs_id main_stage)) (list 'list scope table))
														(lower_query_block_core (group_stage_final_block main_stage_lookup main_stage final_stage_sources) result_consumer))) false))
												(list
													(lower_group_stage_prepare_using (cons main_stage stage_catalog) main_stage_lookup main_stage true nil)
													(lower_query_block_core (group_stage_final_block main_stage_lookup main_stage final_stage_sources) result_consumer))))))))))))))))

(define query_block_without_stages (lambda (block)
	(make_query_block
		(qb_schema block)
		(qb_sources block)
		(qb_fields block)
		(qb_where block)
		(qb_group block)
		(qb_having block)
		(qb_order block)
		(qb_limit block)
		(qb_offset block)
		(qb_hidden block)
		'()
		(qb_facts block))))

/* The logical descriptor is shared by every frontend. String kinds retain
PostgreSQL JSON's tuple contract; callable kinds are explicit SCM producers.
SQL column declarations remain on the source, independently of row values. */
(define table_function_runtime_rows (lambda (producer arguments _source_identity)
	(if (string? producer)
		(apply pg_json_table_rows (cons producer arguments))
		(apply producer arguments))))

(define table_function_source_expr (lambda (src)
	(match (source_relation src)
		((symbol table-function) producer arguments columns) (begin
			(define identity (get_assoc (coalesceNil (source_declarations src) '()) "invocation_source_identity" nil))
			(if (nil? identity) (neumann_fail "build_queryplan" "table-function source requires a bound invocation identity") true)
			(if (empty_list? (sql_column_refs arguments)) true
				(neumann_fail "build_queryplan" "correlated table-function arguments require a decorrelated invocation domain"))
			(list 'runtime_generated_source (source_schema src)
				(list 'quote columns)
				(list 'quote (map columns (lambda (name) (begin
					(define column (source_column_declaration src name false))
					(if (nil? column) nil (column "Collation"))))))
				(list 'table_function_runtime_rows producer
					(cons 'list (map arguments (lambda (argument)
						(lower_column_expr_for_join '() nil argument)))) identity)
				(physical_query_session_symbol) (physical_query_tx_symbol) '__invocation_group_scopes))
		_ (neumann_fail "build_queryplan" "invalid table-function relation"))))

(define lower_query_block_core (lambda (block result_consumer)
	(begin
		/* An enclosing order/window consumes completed UNION tuples. Keep a
		lateral operand at its actual leaf; independent operands can bind one
		native packet around this complete consumer without an alias memo. */
		(if (and (or (not (empty_list? (qb_order block)))
			(query_limit_active? (qb_offset block) (qb_limit block)))
			(not (nil? (find (qb_sources block) (lambda (source)
				(and (union_block? (source_relation source)) (source_lateral? source))) nil))))
			(neumann_fail "build_queryplan" "lateral UNION enclosing window needs a completed-row window owner") true)
		(define window_source (if (or (not (empty_list? (qb_order block)))
			(query_limit_active? (qb_offset block) (qb_limit block)))
			(find (qb_sources block) (lambda (source)
				(and (union_block? (source_relation source))
					(or (single_source? (qb_sources block)) (not (source_lateral? source))))) nil) nil))
		(if window_source
			(lower_query_block_union_window block window_source result_consumer)
			(empty_list? (qb_sources block)) (lower_zero_source_query_block block result_consumer)
			(single_source? (qb_sources block))
			/* Optional leaves own an ON match followed by NULL extension and
			then WHERE. A scan combining ON and WHERE cannot preserve that
			boundary; use the existing join producer even for a sole leaf. */
			(if (or (source_outer? (car (qb_sources block)))
				(query_block? (source_relation (car (qb_sources block))))
				(union_block? (source_relation (car (qb_sources block)))))
				(lower_multi_source_query_block block result_consumer)
				(lower_single_source_query_block block result_consumer))
			(lower_multi_source_query_block block result_consumer)))))

/* The selected native source owns the original window population. A rank
predicate selects this consumer; it never replaces ON or moves WHERE before
ranking. Match the exact alias as well as the native relation. */
(define row_number_stage_source_filter (lambda (stages stage src condition)
	(if (and (row_number_stage? stage) (source_is_native_table? src)
		/* One native scan owns exactly one virtual rank. Multiple independent
		source aliases remain independent scans; extra windows on this same
		source must retain their ordinary refusal/preparation boundary. */
		(equal? (count (filter stages (lambda (other)
			(and (window_stage? other)
				(equal? (source_schema (os_source other)) (source_schema src))
				(equal? (source_relation (os_source other)) (source_relation src))
				(equal? (source_alias (os_source other)) (source_alias src)))))) 1)
		(equal? (qassoc_get (os_facts stage) 'kind nil) 'ordered-window)
		(equal? (source_schema (os_source stage)) (source_schema src))
		(equal? (source_relation (os_source stage)) (source_relation src))
		(equal? (source_alias (os_source stage)) (source_alias src))
		(expr_only_refs_alias? (source_alias src) (source_alias src)
			(qassoc_get (os_facts stage) 'condition true))
		(not (query_requires_fresh_invocation?
			(qassoc_get (os_facts stage) 'condition true) nil false)))
		(begin
			(define rank_filter (extract_row_number_filter src (os_column stage) condition))
			(if (nil? rank_filter) nil (list stage rank_filter))) nil)))

(define row_number_stage_consumed_by_source? (lambda (stage stages src condition)
	(not (nil? (row_number_stage_source_filter stages stage src
		(combine_where (source_join_expr src) condition))))))

(define row_number_stage_consumed_by_join? (lambda (stage stages sources condition)
	(reduce (coalesceNil sources '()) (lambda (found src)
		(or found (row_number_stage_consumed_by_source? stage stages src condition))) false)))

(define stage_consumed_by_probe_source? (lambda (stage stages sources default_alias limit_value driver_condition planning_session block)
	(reduce (coalesceNil sources '()) (lambda (found src)
		(or found
			(and (stage_output_relation? (source_relation src))
				(and (equal? (stage_output_relation_id (source_relation src)) (gs_id stage))
					(and
						(probeable_stage_output_source? stages src)
						(probeable_stage_output_source_for_block?
							stages sources default_alias limit_value driver_condition src planning_session block))))))
		false)))

(define scalar_first_inline_only_stage? (lambda (stage)
	(or (first_partition_row_stage? stage) (and
		(scalar_first_probe_supported? stage)
		(not (query_block? (gs_input stage)))))))

(define stages_consumed_by_sources_with_closure_using_graph (lambda (dependency_graph stages sources)
	(merge_unique (map (stage_outputs_from_sources_using stages sources) (lambda (stage)
		(stage_dependency_closure_using_graph dependency_graph stage))))))

(define stages_consumed_by_sources_with_closure (lambda (stages sources)
	(stages_consumed_by_sources_with_closure_using_graph (stage_dependency_graph stages) stages sources)))

(define stage_id_in? (lambda (stage ids)
	(contains? (coalesceNil ids '()) (gs_id stage))))

(define stage_ids_for_sources_with_closure (lambda (stages sources)
	(map (stages_consumed_by_sources_with_closure stages sources) gs_id)))

(define prelimit_sources_for (lambda (sources default_alias where_expr order_items)
	(begin
		(define required_columns (join_column_recipe sources default_alias
			(merge (list (list where_expr) (order_exprs order_items)))))
		(if (empty_list? sources)
			'()
			(cons (car sources)
				(filter (cdr sources) (lambda (src)
					(not (empty_list? (qassoc_get required_columns (source_alias src) '()))))))))))

(define query_block_prelimit_sources (lambda (block)
	(begin
		(define sources (qb_sources block))
		(define first_alias (qassoc_get (qb_facts block) (quote default_alias) (if (empty_list? sources) nil (source_alias (car sources)))))
		(define where_expr (coalesceNil (qb_where block) true))
		(prelimit_sources_for sources first_alias where_expr (coalesceNil (qb_order block) '())))))

(define late_projection_candidate_block? (lambda (block)
	(begin
		(define sources (qb_sources block))
		(define prelimit_sources (query_block_prelimit_sources block))
		(define default_alias (qassoc_get (qb_facts block) (quote default_alias)
			(if (empty_list? sources) nil (source_alias (car sources)))))
		(define order_items (coalesceNil (qb_order block) '()))
		(define membership_candidate (and
			(equal? (qassoc_get (qb_facts block) (quote membership_plan_strategy) nil) (quote candidate_keyset))
			(and (not (empty_list? sources))
				(order_items_belong_to_source? (car sources) order_items))))
		(define scalar_lookup_candidate (and
			(query_limit_active? (qb_offset block) (qb_limit block))
			(not (nil? (scalar_order_lookup_source
				(query_block_stage_lookup block) sources default_alias order_items)))))
		(define unordered_limit_candidate (and
			(empty_list? order_items)
			(query_limit_active? (qb_offset block) (qb_limit block))))
		(and (not (single_source? sources))
			(and (or unordered_limit_candidate
				(and (not (empty_list? order_items)) (or membership_candidate scalar_lookup_candidate)))
				(late_projection_sources_preserve_rows?
					(query_block_stage_lookup block) sources prelimit_sources default_alias
					(coalesceNil (qb_where block) true)))))))

(define stage_direct_prepare_source_visible? (lambda (block sources default_alias stage)
	(if (single_source? sources)
		true
		(not (or
			(row_number_stage_consumed_by_join? stage (query_block_stage_catalog block) sources (qb_where block))
			(stage_consumed_by_membership_source? stage (qb_facts block))
			(stage_consumed_by_probe_source?
				stage (qb_stages block) sources default_alias (qb_limit block) (qb_where block)
				(planner_context_session (qb_facts block)) block))))))

(define stage_direct_prepare_semantic_candidate? (lambda (consumed_probe_ids consumed_source_probe_ids stage_output_ids stage)
	(and
		(nil? (qassoc_get (gs_facts stage) (quote btw2025_parent) nil))
		(and
			(not (contains? consumed_probe_ids (gs_id stage)))
			(and (not (contains? consumed_source_probe_ids (gs_id stage)))
				(and
					(not (scalar_first_inline_only_stage? stage))
					(and
						/* New merged QB outputs may have been refused by the actual consumer.
						Retained outputs still enter the common closure guard; only an
						actually consumed source can omit its preparation. */
						(not (and (scalar_first_probe_supported? stage)
							(not (scalar_first_merged_projection_contract? stage))))
						/* A nested scalar producer belongs to its consuming block.
						Only its own FROM reference admits a root preparation. */
						(or
							(not (or (scalar_aggregate_probe_stage? stage)
								(scalar_cardinality_probe_stage? stage)
								(grouped_scalar_rows_stage? stage)))
							(contains? stage_output_ids (gs_id stage))))))))))

/* A physical membership marker is the exclusive owner of its carrier. Stop at
the marker instead of walking into the embedded logical stage; cache-backed
alternatives prepare themselves, while raw RecSet and direct-probe alternatives
must not pay for an unused group cache. */
(define physical_membership_probe_stage_ids (lambda (expr)
	(match expr
		((symbol driver_membership_probe) stage _probe) (list (gs_id stage))
		((quote driver_membership_probe) stage _probe) (list (gs_id stage))
		((symbol driver_membership_subscan_probe) stage _probe) (list (gs_id stage))
		((quote driver_membership_subscan_probe) stage _probe) (list (gs_id stage))
		(cons _head tail) (merge_unique (map tail physical_membership_probe_stage_ids))
		_ '())))

(define query_block_stages_to_prepare_base_using (lambda (all_stages block)
	(begin
		(define sources (qb_sources block))
		(define default_alias (qassoc_get (qb_facts block) (quote default_alias) (if (empty_list? sources) nil (source_alias (car sources)))))
		(define consumed_probe_ids (qassoc_get (qb_facts block) (quote consumed_probe_stage_ids) '()))
		(define consumed_source_probe_ids (stage_output_source_ids (probe_output_sources_for_block
			all_stages sources default_alias (qb_limit block) (qb_where block)
			(query_block_probe_consumers block) (planner_context_session (qb_facts block)) block)))
		(define stage_output_ids (stage_output_source_ids sources))
		(define physical_membership_stage_ids
			(physical_membership_probe_stage_ids (query_block_probe_consumers block)))
		(define direct (filter (qb_stages block) (lambda (stage)
			(and
				(not (contains? physical_membership_stage_ids (gs_id stage)))
				(and
					(stage_direct_prepare_semantic_candidate? consumed_probe_ids consumed_source_probe_ids stage_output_ids stage)
					(stage_direct_prepare_source_visible? block sources default_alias stage))))))
		direct)))

(define selected_group_cache_keys (lambda (stages)
	(reduce (coalesceNil stages '()) (lambda (keys stage)
		(if (and (group_stage? stage) (source_is_base_table? (gs_input stage)))
			(set_assoc keys (group_stage_cache_owner_key stage) true)
			keys))
		'())))

(define include_shared_group_cache_stages (lambda (block_stages selected)
	(begin
		(define selected_group_caches (selected_group_cache_keys selected))
		(define selected_ids (reduce (coalesceNil selected '()) (lambda (ids stage)
			(set_assoc ids (gs_id stage) true)) '()))
		(if (empty_list? selected_group_caches)
			selected
			(filter (coalesceNil block_stages '()) (lambda (stage)
				(or
					(has_assoc? selected_ids (gs_id stage))
					(and
						(group_stage? stage)
						(and
							(source_is_base_table? (gs_input stage))
							(has_assoc? selected_group_caches (group_stage_cache_owner_key stage)))))))))))

(define query_block_stages_to_prepare_using (lambda (all_stages block)
	(begin
		(define late_projection (late_projection_candidate_block? block))
		(define prelimit_stage_ids (if late_projection
			(stage_ids_for_sources_with_closure all_stages (query_block_prelimit_sources block))
			'()))
		(include_shared_group_cache_stages
			(qb_stages block)
			(filter (query_block_stages_to_prepare_base_using all_stages block) (lambda (stage)
				(or
					(not late_projection)
					(stage_id_in? stage prelimit_stage_ids))))))))

(define query_block_bounded_scalar_probe_recipe_context? (lambda (block)
	(begin
		(define sources (qb_sources block))
		(define default_alias (qassoc_get (qb_facts block) (quote default_alias)
			(if (empty_list? sources) nil (source_alias (car sources)))))
		(or
			(probe_limit_bounded? (qb_limit block)
				(planner_context_session (qb_facts block)))
			(probe_context_unique_point? sources default_alias (qb_where block))))))

(define query_block_bounded_scalar_probe_recipe_keys (lambda (block entries)
	(if (not (query_block_bounded_scalar_probe_recipe_context? block))
		'()
		(begin
			(define prelimit_keys (scalar_query_probe_recipe_keys
				(query_block_prelimit_scalar_query_probe_recipe_entries block)))
			(reduce entries (lambda (keys entry)
				(match entry
					'(stage requested_col) (begin
						(define key (scalar_query_probe_recipe_key stage requested_col))
						(if (has_assoc? prelimit_keys key) keys (set_assoc keys key true)))
					_ keys)) '())))))

/* A filter probe must retain its marker until scan lowering knows the number
of pre-limit rows it will evaluate. Turning it into a bounded direct recipe
here would incorrectly apply the output LIMIT to filter work. Projection-only
probes remain recipes and still execute after root braking. */
(define query_block_bounded_scalar_probe_recipe_entries (lambda (block entries)
	(begin
		(define prelimit_keys (scalar_query_probe_recipe_keys
			(query_block_prelimit_scalar_query_probe_recipe_entries block)))
		(filter entries (lambda (entry)
			(match entry
				'(stage requested_col)
				(not (has_assoc? prelimit_keys
					(scalar_query_probe_recipe_key stage requested_col)))
				_ false))))))

/* A scalar lookup used as the leading ORDER key otherwise becomes a callback
inside the driving scan: every outer row performs the lookup, then the complete
outer relation is sorted before LIMIT can brake. A canonical computed column on
the outer base table is the same total scalar value (including SQL NULL), but it
also gives the storage layer a native ordered carrier. createcolumn is lazy and
the storage dependency graph invalidates exactly the affected outer rows.

This is a physical carrier choice after decorrelation and join reordering. It
does not alter the logical group stage or assume referential completeness; a
missing lookup row computes NULL, preserving LEFT JOIN scalar semantics. Keep
the eligibility proof deliberately narrow: a session-independent, unordered
base-table lookup with direct outer key columns. Other scalar shapes retain the
ordinary costed probe path. */
(define scalar_order_lookup_cache_marker (lambda (expr found)
	(if (not (nil? found))
		found
		(match expr
			((symbol scalar_first_probe) stage requested_col) (list stage requested_col)
			((quote scalar_first_probe) stage requested_col) (list stage requested_col)
			((symbol scalar_first_probe) stage requested_col _dependencies) (list stage requested_col)
			((quote scalar_first_probe) stage requested_col _dependencies) (list stage requested_col)
			(cons _head tail) (reduce tail (lambda (nested item)
				(scalar_order_lookup_cache_marker item nested)) nil)
			_ nil))))

(define scalar_order_relational_cache_marker (lambda (stages sources expr)
	(match expr
		((symbol get_column) tblvar tbl_ignorecase col _col_ignorecase)
		(begin
			(define src (reduce sources (lambda (found candidate)
				(if (not (nil? found)) found
					(if (source_alias_matches? candidate (source_alias candidate) tblvar tbl_ignorecase)
						candidate nil))) nil))
			(define stage (if (and (not (nil? src)) (stage_output_relation? (source_relation src)))
				(stage_for_output_relation stages (source_relation src)) nil))
			(if (nil? stage) nil (list stage col src)))
		((quote get_column) tblvar tbl_ignorecase col col_ignorecase)
		(scalar_order_relational_cache_marker stages sources
			(list (symbol "get_column") tblvar tbl_ignorecase col col_ignorecase))
		_ nil)))

/* ORDER expressions may wrap a relational value in direction/null handling or
scalar functions. Keep recursive discovery local to ORDER planning: recursively
searching general value expressions can cross CASE/EXISTS stage boundaries. */
(define scalar_order_relational_cache_marker_nested (lambda (stages sources expr)
	(if (not (list? expr)) nil
		(begin
			(define direct (scalar_order_relational_cache_marker stages sources expr))
			(if (not (nil? direct)) direct
				(reduce expr (lambda (found item)
					(if (not (nil? found)) found
						(scalar_order_relational_cache_marker_nested stages sources item))) nil))))))

(define scalar_order_lookup_cache_target (lambda (block stage)
	(begin
		(define lookup_keys (qassoc_get (gs_facts stage) (quote lookup-keys) '()))
		(define aliases (merge_unique (map lookup_keys (lambda (key)
			(list (expr_source_alias key))))))
		(define target (if (single_source? aliases)
			(join_optimizer_source_by_alias (qb_sources block) (car aliases)) nil))
		(define input_cols (if (nil? target) '()
			(map lookup_keys (lambda (key) (direct_column_name_for_alias target key)))))
		(list target input_cols lookup_keys))))

/* This proof is intentionally structural. Cardinality may choose how the
remaining predicates consume the ordered carrier, but it cannot make a
callback-sorted lookup capable of braking before all outer rows were visited.
The canonical temp column memoizes exactly those same row-local lookups and is
shared by every equivalent query until the cache manager evicts it. A complete
unique source key is part of the proof: without it, the scalar LIMIT may inspect
or order several source rows and the ordinary late-projection path can be
strictly cheaper. */
(define scalar_order_lookup_cache_unique_input? (lambda (stage)
	(begin
		(define input (gs_input stage))
		(define key_cols (map (gs_keys stage) (lambda (key)
			(direct_column_name_for_alias input key))))
		(and (not (empty_list? key_cols))
			(and (not (reduce key_cols (lambda (missing col)
				(or missing (nil? col))) false))
				(contains? (source_storage_unique_key_sets input) key_cols))))))

(define scalar_order_lookup_cache_eligible? (lambda (stage target input_cols parts)
	(and (stage_result_reusable? stage)
		(scalar_value_stage? stage)
		(and (source_is_base_table? (gs_input stage))
			(and (scalar_order_lookup_cache_unique_input? stage)
				(and (not (nil? target))
					(and (source_is_base_table? target)
						(and (not (empty_list? input_cols))
							(and (equal? (count input_cols) 1)
								(and (not (reduce input_cols (lambda (missing col)
									(or missing (nil? col))) false))
									(and (equal? (qassoc_get (gs_facts stage) (quote condition) true) true)
										(and (empty_list? (query_expr_session_reads stage))
											(and (not (nil? parts))
												(empty_list? (nth parts 1)))))))))))))))

(define scalar_order_lookup_carrier_cost (lambda (input_rows driver_rows aggregate_width)
	(begin
		(if (and (number? input_rows) (number? driver_rows))
			(planner_cost
				planner_membership_group_cache_startup_ns
				(* input_rows (+ planner_membership_scan_row_ns
					(* aggregate_width planner_membership_map_column_row_ns)))
				(* driver_rows planner_membership_group_cache_probe_row_ns)
				0 0
				(+ (* input_rows planner_membership_group_cache_build_row_ns)
					(* driver_rows planner_membership_map_column_row_ns))
				(+ (* input_rows (+ 8 (* aggregate_width 8)))
					(* driver_rows 8))
				0 input_rows 0.7)
			(planner_cost planner_adaptive_observation_budget_ns
				0 0 0 0 0 0 0 driver_rows 0.5)))))

(define scalar_order_lookup_cache_worthwhile? (lambda (input_rows driver_rows aggregate_width)
	(and (number? driver_rows)
		(and (> driver_rows 0)
			(planner_cost_better?
				(scalar_order_lookup_carrier_cost input_rows driver_rows aggregate_width)
				(planner_direct_presence_probe_cost driver_rows))))))

/* Compare the reusable group carrier plus computed-column population with the
direct lookup work. This is deliberately distinct from the request-local
keytable cost: createcolumn persists across queries, participates in native
ORDER braking, and is maintained through dependency invalidation. The emitted
guard repeats the generated-cost inequality against live cardinalities, so a
cached plan is recompiled when data growth crosses the carrier boundary. */
(define select_scalar_order_lookup_cache_candidate (lambda (candidate planning_session)
	(if (nil? candidate)
		nil
		(begin
			(define target (nth candidate 0))
			(define stage (nth candidate 1))
			(define driver_rows (planner_source_row_count target))
			(define input_rows (planner_stage_input_rows (gs_input stage)))
			(define aggregate_width (max 1 (count (gs_aggregates stage))))
			(define cache_cost (scalar_order_lookup_carrier_cost input_rows driver_rows aggregate_width))
			(define normal_choice (if (planner_guarded_choice (scalar_order_lookup_cache_worthwhile? input_rows driver_rows aggregate_width) (list (quote scalar_order_lookup_cache_worthwhile?) (planner_stage_input_rows_expr (gs_input stage)) (planner_source_row_count_expr target) aggregate_width) planning_session "cost") "canonical_computed_column" "direct_scalar_lookup"))
			(define decision_id (concat "scalar_order_lookup_cache:" (gs_id stage)))
			(define alternative_names (list "canonical_computed_column" "direct_scalar_lookup"))
			(define chosen (planner_physical_choice decision_id normal_choice alternative_names planning_session))
			(define forced (planner_physical_override decision_id planning_session))
			(planner_record_physical_decision (list
				(list "decision_id" decision_id)
				(list "decision" "scalar_order_lookup_carrier")
				(list "chosen" chosen)
				(list "normally_chosen" normal_choice)
				(list "selection" (if (nil? forced) "generated_cost" "forced"))
				(list "reason" (if (nil? forced)
					"lowest_total_ns_with_native_order_carrier"
					"calibration_override"))
				(list "inputs" (list
					(list "lookup_rows" input_rows)
					(list "driver_rows" driver_rows)
					(list "risk_budget_ns" planner_adaptive_observation_budget_ns)))
				(list "alternatives" (list
					(list (list "plan" "canonical_computed_column")
						(list "cost" (planner_cost_explain cache_cost)))
					(list (list "plan" "direct_scalar_lookup")
						(list "cost" (planner_cost_explain
							(planner_direct_presence_probe_cost driver_rows))))))) planning_session)
			(if (equal? chosen "canonical_computed_column") candidate nil)))))

(define scalar_order_lookup_cache_candidate (lambda (stages block)
	(begin
		(define planning_session (planner_context_session (qb_facts block)))
		(if (or (lowering_catalog_caller_input? stages)
			(not (query_limit_active? (qb_offset block) (qb_limit block))))
			nil
			(begin
				(define sources (qb_sources block))
				(define relational (if (empty_list? (qb_order block)) nil
					(scalar_order_relational_cache_marker_nested
						stages sources (car (order_exprs (qb_order block))))))
				(define marker (if (not (nil? relational))
					relational
					(begin
						(define probe (if (empty_list? (qb_order block)) nil
							(scalar_order_lookup_cache_marker (car (order_exprs (qb_order block))) nil)))
						(if (nil? probe) nil (list (nth probe 0) (nth probe 1) nil)))))
				(if (nil? marker)
					nil
					(begin
						(define stage (nth marker 0))
						(define requested_col (nth marker 1))
						(define stage_source (nth marker 2))
						(define target_parts (scalar_order_lookup_cache_target block stage))
						(define target (nth target_parts 0))
						(define input_cols (nth target_parts 1))
						(define lookup_keys (nth target_parts 2))
						(define ag (scalar_first_probe_aggregate stage requested_col))
						(define parts (if (nil? ag) nil (scalar_first_probe_parts ag)))
						(if (not (scalar_order_lookup_cache_eligible?
							stage target input_cols parts))
							nil
							(begin
								(define cache (group_stage_cache stage))
								(define column_name (concat ".lookup:"
									(stable_structural_hash
										(list (group_cache_relation cache) requested_col) true)))
								(define params (map input_cols symbol))
								(define cache_stage (group_stage_with_facts stage
									(qassoc_set
										(qassoc_set
											(qassoc_set (gs_facts stage) (quote stage_catalog) '())
											(quote probe_catalog) '())
										(quote query_cache_lease) true)))
								/* The stage's canonical keytable projects each lookup key once.
								Prepare that carrier before populating the row-local ORDER
								column. Row callbacks only read the prepared keytable; repeating
								preparation there re-enters DDL and scans ownership on every row. */
								(define lookup_expr (lower_keytable_scalar_first_probe_expr
									(list cache_stage) cache_stage requested_col (car params) 1 true))
								(select_scalar_order_lookup_cache_candidate
									(list target stage requested_col column_name
										(list (quote !begin)
											(lower_group_stage_prepare_using (list cache_stage) (list cache_stage) cache_stage true nil)
											(list (quote createcolumn)
												(source_table_expr target)
												column_name "any"
												(quoted_runtime_list '())
												(quoted_runtime_list '("temp" true "runtime_only" true))
												(cons (quote list) input_cols)
												(list (quote lambda) params lookup_expr)
												(physical_query_tx_symbol)))
										stage_source)
									planning_session))))))))))

(define replace_scalar_order_lookup_with_cache (lambda (candidate expr)
	(if (nil? candidate)
		expr
		(match expr
			((symbol scalar_first_probe) stage requested_col)
			(if (and (equal? (gs_id stage) (gs_id (nth candidate 1)))
				(equal? requested_col (nth candidate 2)))
				(list (quote get_column) (source_alias (nth candidate 0)) false (nth candidate 3) false)
				expr)
			((quote scalar_first_probe) stage requested_col)
			(replace_scalar_order_lookup_with_cache candidate
				(list (symbol "scalar_first_probe") stage requested_col))
			((symbol scalar_first_probe) stage requested_col _dependencies)
			(replace_scalar_order_lookup_with_cache candidate
				(list (symbol "scalar_first_probe") stage requested_col))
			((quote scalar_first_probe) stage requested_col _dependencies)
			(replace_scalar_order_lookup_with_cache candidate
				(list (symbol "scalar_first_probe") stage requested_col))
			(cons head tail) (cons head (map tail (lambda (item)
				(replace_scalar_order_lookup_with_cache candidate item))))
			_ expr))))

(define query_block_with_scalar_order_lookup_cache (lambda (block candidate)
	(if (nil? candidate)
		block
		(make_query_block
			(qb_schema block) (qb_sources block) (qb_fields block) (qb_where block)
			(qb_group block) (qb_having block)
			(map (qb_order block) (lambda (item)
				(match item
					'(expr dir) (list (replace_scalar_order_lookup_with_cache candidate expr) dir)
					_ item)))
			(qb_limit block) (qb_offset block) (qb_hidden block) (qb_stages block) (qb_facts block)))))

(define query_block_with_scalar_order_lookup_cache_input (lambda (stages block candidate)
	(if (or (nil? candidate) (nil? (nth candidate 5)))
		block
		(query_block_with_selected_probe_sources_using
			stages (list (nth candidate 5)) block))))

/* RecMap is a physical carrier for a decorrelated scalar-first chain. Keep the
logical group stages unchanged through join reorder, then recognize only the
closed two-edge shape which can be represented as row identities:

driver row -> intermediate row -> target row

scan_recmap applies the ordinary source access/filter interface directly. Its
image is the complete and only domain of the second map; composing both maps
brings the selected target identity back to the original scan row without a
per-row nested probe. */
(define recmap_projection_parts_in_context (lambda (src exprs probe_work_rows)
	(begin
		(define cols (merge_unique (map exprs (lambda (expr)
			(extract_columns_for_alias src expr)))))
		(define params (map cols (lambda (col)
			(scan_callback_symbol_for_alias (source_alias src) col))))
		(define direct_cols (map exprs (lambda (expr)
			(direct_column_name_for_alias src expr))))
		(define direct (and (equal? cols direct_cols)
			(not (reduce direct_cols (lambda (missing col)
				(or missing (nil? col))) false))))
		(list cols
			(if direct nil
				(list (quote lambda) params
					(cons (quote list) (map exprs (lambda (expr)
						(lower_column_expr_for_alias_in_context
							src expr probe_work_rows))))))))))

(define recmap_projection_parts (lambda (src exprs)
	(recmap_projection_parts_in_context src exprs nil)))

(define recmap_value_projection_parts (lambda (src expr)
	(begin
		(define cols (extract_columns_for_alias src expr))
		(list cols
			(list (quote lambda)
				(map cols (lambda (col)
					(scan_callback_symbol_for_alias (source_alias src) col)))
				(lower_column_expr_for_alias src expr))))))

/* The storage projection currently compares physical scalar keys directly.
Text equality must retain SQL collation semantics and therefore stays on the
ordinary probe path until RecMap carries explicit equality relations. */
(define recmap_direct_key_declaration? (lambda (meta)
	(begin
		(define rawtype (if (nil? meta) nil (toLower (meta "RawType"))))
		(contains? (list "tinyint" "smallint" "mediumint" "int" "integer" "bigint"
			"decimal" "float" "double" "bool" "boolean" "date" "datetime"
			"timestamp" "time" "year") rawtype))))

(define recmap_direct_key_column? (lambda (src col)
	(and (source_is_base_table? src)
		(recmap_direct_key_declaration? (source_storage_column_declaration src col)))))

/* An already selected source window reads prepared query-local payload by
record identity. Keep its storage acquisition out of the callback; the existing
mapper handles source-generation translation without changing logical stages. */
(define nested_scalar_recmap_call_expr (lambda (candidate)
	(if (not (nested_scalar_recmap_prepared_window? candidate))
		(list recmap_call_callback_symbol
			(nested_scalar_recmap_var candidate)
			(quoted_runtime_list (nth candidate 13))
			(nth candidate 14)
			(list (quote lambda) '() nil))
		(list (symbol (concat (string (nested_scalar_recmap_var candidate)) "_value"))
			(list (quote get_column) (source_alias (nth candidate 0)) false "$record_ref" false)))))

(define nested_scalar_recmap_scalar_marker (lambda (expr)
	(if (not (list? expr)) nil
		(match expr
			((symbol quote) _datum) nil
			(cons (symbol scalar_first_probe) (cons stage (cons column _rest)))
			(if (group_stage? stage) (list stage column) nil)
			_ (reduce expr (lambda (found item)
				(if (not (nil? found)) found
					(nested_scalar_recmap_scalar_marker item))) nil)))))

(define nested_scalar_recmap_marker (lambda (stages block)
	(begin
		(define exprs (list (qb_fields block) (qb_where block) (qb_group block)
			(qb_having block) (qb_order block) (qb_hidden block)))
		(define scalar_marker (nested_scalar_recmap_scalar_marker exprs))
		(define relational_marker (if (not (nil? scalar_marker)) nil
			(scalar_order_relational_cache_marker stages (qb_sources block) exprs)))
		(if (not (nil? scalar_marker))
			scalar_marker
			(if (nil? relational_marker) nil
				(list (nth relational_marker 0) (nth relational_marker 1)))))))

(define nested_scalar_recmap_candidate_eligible (lambda (stages block)
	(begin
		(define marker (nested_scalar_recmap_marker stages block))
		(define driver_sources (filter (qb_sources block) source_is_base_table?))
		(if (or (not (query_result_reusable_using_stages? stages block))
			(or (nil? marker)
				(or (not (single_source? driver_sources))
					(or (not (equal? (qb_where block) true))
						(or (not (empty_list? (qb_order block)))
							(query_limit_active? (qb_offset block) (qb_limit block)))))))
			nil
			(begin
				(define outer_stage (nth marker 0))
				(define requested_col (nth marker 1))
				(define driver (car driver_sources))
				(define middle_input (gs_input outer_stage))
				(define outer_ag (scalar_first_probe_aggregate outer_stage requested_col))
				(define outer_value (if (nil? outer_ag) nil
					(nth (scalar_first_probe_parts outer_ag) 0)))
				(define scalar_inner_marker (if (nil? outer_value) nil
					(scalar_order_lookup_cache_marker outer_value nil)))
				(define inner_stage_lookup (lowering_catalog_rebind stages
					(make_lowering_catalog (merge_unique (list
						(lowering_catalog_stages stages)
						(qassoc_get (gs_facts outer_stage) (quote probe_catalog) '()))))))
				(define relational_inner_marker (if (or (not (nil? scalar_inner_marker))
					(not (query_block? middle_input))) nil
					(scalar_order_relational_cache_marker inner_stage_lookup
						(qb_sources middle_input) outer_value)))
				(define inner_marker (if (not (nil? scalar_inner_marker))
					scalar_inner_marker
					(if (nil? relational_inner_marker) nil
						(list (nth relational_inner_marker 0)
							(nth relational_inner_marker 1)))))
				(define middle_sources (if (query_block? middle_input)
					(filter (qb_sources middle_input) source_is_base_table?) '()))
				(if (or (nil? inner_marker)
					(or (not (single_source? middle_sources))
						(or (not (scalar_value_stage? outer_stage))
							(or (not (empty_list? (coalesceNil (gs_order outer_stage) '())))
								(not (equal? (stage_partition_limit outer_stage) 1))))))
					nil
					(begin
						(define inner_stage (nth inner_marker 0))
						(define inner_requested_col (nth inner_marker 1))
						(define middle (car middle_sources))
						(define target (gs_input inner_stage))
						(define inner_ag (scalar_first_probe_aggregate inner_stage inner_requested_col))
						(define target_value (if (nil? inner_ag) nil
							(nth (scalar_first_probe_parts inner_ag) 0)))
						(define outer_lookup (qassoc_get (gs_facts outer_stage) (quote lookup-keys) '()))
						(define inner_lookup (qassoc_get (gs_facts inner_stage) (quote lookup-keys) '()))
						(define outer_target_cols (map (gs_keys outer_stage) (lambda (expr)
							(direct_column_name_for_alias middle expr))))
						(define inner_target_cols (if (source_is_base_table? target)
							(map (gs_keys inner_stage) (lambda (expr)
								(direct_column_name_for_alias target expr))) '()))
						(define driver_parts (recmap_projection_parts driver outer_lookup))
						(define middle_parts (recmap_projection_parts middle inner_lookup))
						(define value_parts (if (nil? target_value) nil
							(recmap_value_projection_parts target target_value)))
						(if (or (not (equal? (gs_id inner_stage)
							(gs_id (coalesceNil (stage_by_id stages (gs_id inner_stage)) inner_stage))))
							(or (not (source_is_base_table? target))
								(or (nil? value_parts)
									(or (empty_list? (car driver_parts))
										(or (empty_list? (car middle_parts))
											(or (reduce outer_target_cols (lambda (missing col)
												(or missing (nil? col))) false)
												(reduce inner_target_cols (lambda (missing col)
													(or missing (nil? col))) false)))))))
							nil
							(list driver outer_stage requested_col middle inner_stage
								inner_requested_col target
								(car driver_parts) (cadr driver_parts) outer_target_cols
								(car middle_parts) (cadr middle_parts) inner_target_cols
								(car value_parts) (cadr value_parts))))))))))

/* Reject ineligible blocks before walking their (possibly huge) expression
trees for nested scalar markers. Large SELECT lists can otherwise repeat that
recursive walk at every physical recipe boundary. */
(define nested_scalar_recmap_candidate (lambda (stages block)
	(begin
		(define driver_sources (filter (qb_sources block) source_is_base_table?))
		(if (or (not (single_source? driver_sources))
			(or (not (equal? (qb_where block) true))
				(or (not (empty_list? (qb_order block)))
					(query_limit_active? (qb_offset block) (qb_limit block)))))
			nil
			(nested_scalar_recmap_candidate_eligible stages block)))))

(define nested_scalar_recmap_var (lambda (candidate)
	(symbol (concat "__nested_scalar_recmap_"
		(fnv_hash (concat (gs_id (nth candidate 1)) "\n" (nth candidate 2)))))))

/* A direct source ORDER/LIMIT can first select an exact physical window.
The candidate's extra slot is private to physical lowering, never logical IR. */
(define nested_scalar_recmap_window (lambda (candidate)
	(if (> (count candidate) 15) (nth candidate 15) nil)))

/* Eager payload projection is valid only when the containing expressions
always demand their inputs. Do not descend into a scalar probe's stage data:
its own projection runs only after the native selected-row mapping. A guarded
outer CASE/short-circuit expression must keep its existing row-bound probe. */
(define recmap_projection_deferred_heads (begin
	(define names '(if and or coalesce coalesceNil match match_mut lambda quote try
		eval parser outer begin begin_mut !begin define set setN parallel))
	/* Frontends may emit either a symbol or the actual builtin procedure. */
	(merge (list names (map names (lambda (name) (eval name)))))))

(define recmap_projection_strict? (lambda (expr)
	(match expr
		(cons (symbol scalar_first_probe) _arguments) true
		(cons head _tail) (and (not (contains? recmap_projection_deferred_heads head))
			(reduce expr (lambda (strict item)
				(and strict (recmap_projection_strict? item))) true))
		_ true)))

(define nested_scalar_recmap_prepared_window? (lambda (candidate)
	(begin
		(define window (nested_scalar_recmap_window candidate))
		(and (not (nil? window)) (nth window 5)))))

(define nested_scalar_recmap_window_candidate (lambda (stages block)
	(begin
		(define sources (qb_sources block))
		(define src (if (single_source? sources) (car sources) nil))
		(define order_items (coalesceNil (qb_order block) '()))
		(define limit_rows (if (or (nil? src) (empty_list? order_items)) nil
			(probe_limit_work_rows (qb_limit block)
				(planner_context_session (qb_facts block)))))
		(if (or (nil? limit_rows)
			(or (not (source_is_base_table? src))
				(or (not (empty_list? (qb_group block)))
					(or (not (nil? (qb_having block)))
						(or (not (equal? (qb_where block) true))
							(or (not (equal? (coalesceNil (source_join_expr src) true) true))
								(or (not (order_items_belong_to_source? src order_items))
									(query_block_has_aggregates? block))))))))
			nil
			(begin
				(define sortcols (scan_order_sort_columns_for_alias src order_items))
				(define unbounded (make_query_block
					(qb_schema block) sources (qb_fields block) (qb_where block)
					(qb_group block) (qb_having block) '() nil nil
					(qb_hidden block) (qb_stages block) (qb_facts block)))
				(define candidate (if (reduce sortcols
					(lambda (bad col) (or bad (not (string? col)))) false)
					nil (nested_scalar_recmap_candidate stages unbounded)))
				(if (nil? candidate) nil
					(merge (list candidate (list (list sortcols
						(order_relations_for_source src order_items)
						(coalesceNil (qb_offset block) 0) (qb_limit block)
						limit_rows (recmap_projection_strict?
							(list (qb_fields block) (qb_hidden block)))))))))))))

(define nested_scalar_recmap_window_source_expr (lambda (candidate)
	(begin
		(define window (nested_scalar_recmap_window candidate))
		(list (quote scan_order_recset)
			(physical_query_tx_symbol)
			(source_table_expr (nth candidate 0))
			(list (quote quote) (list 369435906932736))
			(list (quote list))
			(cons (quote list) (nth window 0))
			(cons (quote list) (nth window 1))
			(nth window 2) (nth window 3)))))

(define query_block_without_window_limit (lambda (block)
	(make_query_block
		(qb_schema block) (qb_sources block) (qb_fields block) (qb_where block)
		(qb_group block) (qb_having block) (qb_order block) nil nil
		(qb_hidden block) (qb_stages block) (qb_facts block))))

(define query_block_without_consumed_window (lambda (block)
	(make_query_block
		(qb_schema block) (qb_sources block) (qb_fields block) (qb_where block)
		(qb_group block) (qb_having block) '() nil nil
		(qb_hidden block) (qb_stages block) (qb_facts block))))

(define query_block_with_recmap_source_domain (lambda (block domain_var)
	(make_query_block
		(qb_schema block) (qb_sources block) (qb_fields block) (qb_where block)
		(qb_group block) (qb_having block) (qb_order block)
		(qb_limit block) (qb_offset block) (qb_hidden block) (qb_stages block)
		(cons (list (quote recmap_source_domain_alias)
			(if (empty_list? (qb_sources block)) nil
				(source_alias (car (qb_sources block)))))
			(cons (list (quote recmap_source_domain) domain_var) (qb_facts block))))))

(define nested_scalar_recmap_row_counts (lambda (candidate)
	(begin
		(define driver (nth candidate 0))
		(define middle (nth candidate 3))
		(define target (nth candidate 6))
		(define driver_rows (coalesceNil (planner_source_row_count driver) (scan_estimate (table (source_schema driver) false (source_storage_relation driver) false nil))))
		(define window (nested_scalar_recmap_window candidate))
		(define selected_rows (if (nil? window) driver_rows
			(min driver_rows (nth window 4))))
		(define middle_rows (min selected_rows (coalesceNil (planner_source_row_count middle) (scan_estimate (table (source_schema middle) false (source_storage_relation middle) false nil)))))
		(define target_rows (min middle_rows (coalesceNil (planner_source_row_count target) (scan_estimate (table (source_schema target) false (source_storage_relation target) false nil)))))
		(list selected_rows middle_rows target_rows))))

(define nested_scalar_recmap_costs_for_rows (lambda (driver_rows middle_rows target_rows windowed)
	(begin
		/* Both projections, the intermediate image, composition, and the final
		row-bound read are query-local. A window adds one startup and one bounded
		rescan; price both with Costgen's calibrated RecMap coefficients. The
		initial full-table Top-K is common to direct probes and RecMap. */
		(define startups (if windowed 3 2))
		(define recmap_work_rows (+ (* driver_rows (if windowed 5 4))
			(* middle_rows 2) target_rows))
		(list
			(planner_direct_presence_probe_cost (* driver_rows 2))
			(planner_nested_scalar_recmap_cost startups recmap_work_rows)
			driver_rows middle_rows target_rows recmap_work_rows startups))))

(define nested_scalar_recmap_runtime_wins? (lambda (driver middle target limit_rows)
	(begin
		(define driver_rows (if (nil? limit_rows) (scan_estimate driver)
			(min limit_rows (scan_estimate driver))))
		(define middle_rows (min driver_rows (scan_estimate middle)))
		(define target_rows (min middle_rows (scan_estimate target)))
		(define costs (nested_scalar_recmap_costs_for_rows
			driver_rows middle_rows target_rows (not (nil? limit_rows))))
		(planner_cost_better? (nth costs 1) (nth costs 0)))))

(define nested_scalar_recmap_costs (lambda (candidate)
	(begin
		(define rows (nested_scalar_recmap_row_counts candidate))
		(nested_scalar_recmap_costs_for_rows
			(nth rows 0) (nth rows 1) (nth rows 2)
			(not (nil? (nested_scalar_recmap_window candidate)))))))

(define select_nested_scalar_recmap_candidate (lambda (candidate planning_session)
	(if (nil? candidate)
		nil
		(begin
			(define costs (nested_scalar_recmap_costs candidate))
			(define direct_cost (nth costs 0))
			(define recmap_cost (nth costs 1))
			(define decision_id (concat "nested_scalar_recmap:"
				(gs_id (nth candidate 1))))
			(define normal_choice (if (planner_guarded_choice
				(planner_cost_better? recmap_cost direct_cost)
				(list (quote nested_scalar_recmap_runtime_wins?)
					(source_table_expr (nth candidate 0))
					(source_table_expr (nth candidate 3))
					(source_table_expr (nth candidate 6))
					(if (nil? (nested_scalar_recmap_window candidate)) nil
						(nth (nested_scalar_recmap_window candidate) 4)))
				planning_session "cost")
				"query_recmap" "direct_scalar_chain"))
			(define alternatives '("direct_scalar_chain" "query_recmap"))
			(define chosen (planner_physical_choice decision_id normal_choice
				alternatives planning_session))
			(define forced (planner_physical_override decision_id planning_session))
			(planner_record_physical_decision (list
				(list "decision_id" decision_id)
				(list "decision" "nested_scalar_recmap")
				(list "decision_site" "decorrelated_scalar_chain")
				(list "chosen" chosen)
				(list "normally_chosen" normal_choice)
				(list "selection" (if (nil? forced) "cost" "calibration_override"))
				(list "inputs" (list
					(list "driver_rows" (nth costs 2))
					(list "recmap_intermediate_rows" (nth costs 3))
					(list "recmap_target_rows" (nth costs 4))
					(list "recmap_startups" (nth costs 6))
					(list "recmap_work_rows" (nth costs 5))))
				(list "alternatives" (list
					(list (list "plan" "direct_scalar_chain")
						(list "cost" (planner_cost_explain direct_cost)))
					(list (list "plan" "query_recmap")
						(list "cost" (planner_cost_explain recmap_cost)))))) planning_session)
			(if (equal? chosen "query_recmap") candidate nil)))))

(define group_stage_nested_scalar_recmap_candidate (lambda (stages stage)
	(begin
		(define src (gs_input stage))
		(define condition (coalesceNil
			(qassoc_get (gs_facts stage) (quote condition) true) true))
		(if (not (equal? condition true))
			nil
			(begin
				(define fields (reduce (gs_aggregates stage) (lambda (result ag)
					(match ag
						(cons value_expr _rest) (merge (list result (list "recmap" value_expr)))
						_ result)) '()))
				(define candidate_block (if (source_is_base_table? src)
					(make_query_block (source_schema src) (list src) fields true
						'() nil '() nil nil '() '() (gs_facts stage))
					(if (query_block? src)
						(make_query_block (qb_schema src) (qb_sources src) fields (qb_where src)
							'() nil '() nil nil '() (qb_stages src) (qb_facts src))
						nil)))
				(define candidate (if (nil? candidate_block) nil
					(nested_scalar_recmap_candidate stages candidate_block)))
				(if (and (not (nil? candidate)) (stage_result_reusable? stage)) candidate nil))))))

(define rewrite_nested_scalar_recmap_expr (lambda (candidate expr)
	(if (nil? candidate)
		expr
		(if (and (list? expr)
			(and (>= (count expr) 3)
				(and (symbol? (car expr))
					(and (equal? (string (car expr)) "scalar_first_probe")
						(and (equal? (gs_id (nth expr 1)) (gs_id (nth candidate 1)))
							(equal? (nth expr 2) (nth candidate 2)))))))
			(nested_scalar_recmap_call_expr candidate)
			(match expr
				((symbol scalar_first_probe) stage requested_col)
				(if (and (equal? (gs_id stage) (gs_id (nth candidate 1)))
					(equal? requested_col (nth candidate 2)))
					(nested_scalar_recmap_call_expr candidate) expr)
				((quote scalar_first_probe) stage requested_col)
				(rewrite_nested_scalar_recmap_expr candidate
					(list (symbol "scalar_first_probe") stage requested_col))
				((symbol scalar_first_probe) stage requested_col _dependencies)
				(rewrite_nested_scalar_recmap_expr candidate
					(list (symbol "scalar_first_probe") stage requested_col))
				((quote scalar_first_probe) stage requested_col _dependencies)
				(rewrite_nested_scalar_recmap_expr candidate
					(list (symbol "scalar_first_probe") stage requested_col))
				(cons head tail) (cons
					(rewrite_nested_scalar_recmap_expr candidate head)
					(map tail (lambda (item)
						(rewrite_nested_scalar_recmap_expr candidate item))))
				_ expr)))))

(define query_block_with_nested_scalar_recmap (lambda (block candidate)
	(if (nil? candidate)
		block
		(make_query_block
			(qb_schema block) (qb_sources block)
			(rewrite_nested_scalar_recmap_expr candidate (qb_fields block))
			(rewrite_nested_scalar_recmap_expr candidate (qb_where block))
			(rewrite_nested_scalar_recmap_expr candidate (qb_group block))
			(rewrite_nested_scalar_recmap_expr candidate (qb_having block))
			(rewrite_nested_scalar_recmap_expr candidate (qb_order block))
			(qb_limit block) (qb_offset block)
			(rewrite_nested_scalar_recmap_expr candidate (qb_hidden block))
			(qb_stages block) (qb_facts block)))))

(define nested_scalar_recmap_binding (lambda (candidate source_domain)
	(begin
		(define driver (nth candidate 0))
		(define middle (nth candidate 3))
		(define target (nth candidate 6))
		(define left_var (symbol "__recmap_left"))
		(define left_expr (compile_scan_plan (quote scan_recmap)
			(physical_query_tx_symbol) (coalesceNil source_domain (source_table_expr driver))
			(quoted_runtime_list '()) (list (quote lambda) '() true)
			(quoted_runtime_list (nth candidate 7))
			(list (quote recmap_equi_first_mapper)
				(physical_query_tx_symbol) (source_table_expr middle)
				(quoted_runtime_list (nth candidate 9)) (nth candidate 8))
			(source_table_expr middle)))
		(define right_expr (compile_scan_plan (quote scan_recmap)
			(physical_query_tx_symbol) (list (quote recmap_image) left_var)
			(quoted_runtime_list '()) (list (quote lambda) '() true)
			(quoted_runtime_list (nth candidate 10))
			(list (quote recmap_equi_first_mapper)
				(physical_query_tx_symbol) (source_table_expr target)
				(quoted_runtime_list (nth candidate 12)) (nth candidate 11))
			(source_table_expr target)))
		(define map_binding (list (quote define) (nested_scalar_recmap_var candidate)
			(list
				(list (quote lambda) (list left_var)
					(list (quote recmap_compose) left_var right_expr))
				left_expr)))
		/* Only an exact source window with unconditional payload demand is safe
		to project here. Other paths can still precede root filtering/LIMIT or
		contain inactivated CASE branches. The native mapper retains once per
		target shard; row probes only read immutable query-local values. */
		(if (not (nested_scalar_recmap_prepared_window? candidate)) map_binding
			(list (quote !begin) map_binding
				(list (quote define) (symbol (concat (string (nested_scalar_recmap_var candidate)) "_value"))
					(list (quote recmap_value_mapper) (physical_query_tx_symbol)
						(nested_scalar_recmap_var candidate) (quoted_runtime_list (nth candidate 13))
						(nth candidate 14) (list (quote lambda) '() nil))))))))

/* A decorrelated scalar FK chain can be a sequence of stage-output LEFT
joins rather than nested scalar_first_probe expressions. Each stage must be
a scalar-first equality lookup into a unique base-table key. In that case its
row identity is the image domain for the next lookup, regardless of how many
stages the parser produced. Keep this recognition in physical lowering: the
logical stage graph and its nullable joins remain unchanged until here. */
(define relational_recmap_stage_value (lambda (stage requested_col target)
	(begin
		(define ag (scalar_first_probe_aggregate stage requested_col))
		(define parts (if (nil? ag) nil (scalar_first_probe_parts ag)))
		(if (or (nil? parts)
			(or (not (empty_list? (nth parts 1)))
				(not (equal? (nth parts 3) 0)))) nil
			(direct_column_name_for_alias target (nth parts 0))))))

(define relational_recmap_join_columns (lambda (target previous condition)
	(match condition
		'(op left right)
		(if (or (equal? op (quote equal??)) (equal? op (quote equal?)))
			(begin
				(define left_target (direct_column_name_for_alias target left))
				(define right_previous (direct_column_name_for_alias previous right))
				(define right_target (direct_column_name_for_alias target right))
				(define left_previous (direct_column_name_for_alias previous left))
				(if (and (not (nil? left_target)) (not (nil? right_previous)))
					(list left_target right_previous)
					(if (and (not (nil? right_target)) (not (nil? left_previous)))
						(list right_target left_previous) nil))) nil)
		_ nil)))

(define relational_recmap_or_join_columns (lambda (target previous condition)
	(match condition
		(cons op terms) (if (and (equal? op (quote or)) (>= (count terms) 2))
			(begin
				(define pairs (map terms (lambda (term)
					(relational_recmap_join_columns target previous term))))
				(define first_pair (if (empty_list? pairs) nil (car pairs)))
				(define first_previous (if (nil? first_pair) nil (nth first_pair 1)))
				(if (or (nil? first_previous)
					(reduce pairs (lambda (invalid pair)
						(or invalid (or (nil? pair)
							(not (equal? (nth pair 1) first_previous))))) false))
					nil pairs))
			nil)
		_ nil)))

/* Return (target-expression previous-column) pairs for an equality OR. The
target side may contain a decorrelated scalar probe; the previous side must be
the same direct column in every arm so it can be appended to a RecMap batch. */
(define relational_recmap_or_join_values (lambda (previous condition)
	(match condition
		(cons op terms) (if (and (equal? op (quote or)) (>= (count terms) 2))
			(begin
				(define pairs (map terms (lambda (term)
					(match term
						'(cmp left right) (if (or (equal? cmp (quote equal??))
							(equal? cmp (quote equal?)))
							(begin
								(define left_previous (direct_column_name_for_alias previous left))
								(define right_previous (direct_column_name_for_alias previous right))
								(if (and (not (nil? right_previous))
									(empty_list? (extract_columns_for_alias previous left)))
									(list left right_previous)
									(if (and (not (nil? left_previous))
										(empty_list? (extract_columns_for_alias previous right)))
										(list right left_previous) nil))) nil)
						_ nil))))
				(define first_pair (if (empty_list? pairs) nil (car pairs)))
				(define first_previous (if (nil? first_pair) nil (nth first_pair 1)))
				(if (or (nil? first_previous)
					(reduce pairs (lambda (invalid pair)
						(or invalid (or (nil? pair)
							(not (equal? (nth pair 1) first_previous))))) false))
					nil pairs))
			nil)
		_ nil)))

(define relational_recmap_join_column_pairs (lambda (target previous condition)
	(match condition
		(cons op terms) (if (equal? op (quote and))
			(begin
				(define pairs (map terms (lambda (term)
					(relational_recmap_join_columns target previous term))))
				(if (reduce pairs (lambda (invalid pair) (or invalid (nil? pair))) false)
					nil pairs))
			(begin
				(define pair (relational_recmap_join_columns target previous condition))
				(if (nil? pair) nil (list pair))))
		_ nil)))

(define relational_recmap_output_invariant_join_term? (lambda (stage driver output term)
	(begin
		(define output_cols (extract_columns_for_alias output term))
		(define driver_cols (extract_columns_for_alias driver term))
		(define key_names (group_key_cols (gs_keys stage)))
		(if (or (not (single_source? output_cols)) (not (empty_list? driver_cols))) false
			(begin
				(define index (list_index_of key_names (car output_cols)))
				(if (or (< index 0)
					(>= index (count (qassoc_get (gs_facts stage) (quote lookup-keys) '())))) false
					(begin
						(define lookup (nth (qassoc_get (gs_facts stage) (quote lookup-keys) '()) index))
						(match term
							(cons op terms) (if (equal? op (quote or))
								/* One guaranteed-true arm makes the complete OR true. */
								(reduce terms (lambda (found branch)
									(or found (relational_recmap_output_invariant_join_term?
										stage driver output branch))) false)
								(if (or (equal? op (quote equal??)) (equal? op (quote equal?)))
									(begin
										(define left_col (direct_column_name_for_alias output (car terms)))
										(define right_col (direct_column_name_for_alias output (cadr terms)))
										(or (and (equal? left_col (car output_cols))
											(equal? (cadr terms) lookup))
											(and (equal? right_col (car output_cols))
												(equal? (car terms) lookup)))) false))
							_ false))))))))

(define relational_recmap_output_join_column_pairs (lambda (stage driver output condition)
	(begin
		/* A domain binding can retain the canonical NULL-safe OR spelling.
		Reuse its exact operand proof; arbitrary OR terms still fail. This copy
		is only a binding proof, not an SQL predicate rewrite. */
		(define binding_pair (lambda (term) (begin
			(define operands (null_safe_equality_operands term))
			(relational_recmap_join_columns driver output
				(if (nil? operands) term (cons 'equal?? operands))))))
		(match condition
			(cons op terms) (if (equal? op (quote and))
				(begin
					(define pairs (map terms binding_pair))
					(define invalid (reduce (produceN (count terms)) (lambda (bad i)
						(or bad (and (nil? (nth pairs i))
							(not (relational_recmap_output_invariant_join_term?
								stage driver output (nth terms i)))))) false))
					(if invalid nil (filter pairs (lambda (pair) (not (nil? pair))))))
				(begin
					(define pair (binding_pair condition))
					(if (nil? pair) nil (list pair))))
			_ nil))))

/* RecMap lowering already selected the physical carrier. Rewrite only the
stage-output columns embedded in its target expressions; invoking the generic
probe selector here would cost and select a second, competing carrier while a
physical recipe is being emitted. */
(define relational_recmap_rewrite_stage_expr (lambda (stages dependency_graph sources default_alias expr)
	(match expr
		((symbol get_column) tblvar tbl_ignorecase col col_ignorecase) (begin
			(define src (find sources (lambda (candidate)
				(source_alias_matches? candidate default_alias tblvar tbl_ignorecase)) nil))
			(define stage (if (or (nil? src)
				(not (stage_output_relation? (source_relation src)))) nil
				(stage_for_output_relation stages (source_relation src))))
			(if (or (nil? stage) (nil? (scalar_first_probe_aggregate stage col)))
				expr
				(begin
					(define closure (stage_dependency_closure_using_graph dependency_graph stage))
					(define marker_stage (group_stage_with_facts stage
						(qassoc_set
							(qassoc_set (gs_facts stage)
								(quote probe_catalog) (cdr closure))
							(quote promoted_probe) true)))
					(scalar_first_probe_expr marker_stage col closure))))
		((quote get_column) tblvar tbl_ignorecase col col_ignorecase)
		(relational_recmap_rewrite_stage_expr stages dependency_graph sources default_alias
			(list (symbol "get_column") tblvar tbl_ignorecase col col_ignorecase))
		(cons head tail) (cons head (map tail (lambda (item)
			(relational_recmap_rewrite_stage_expr
				stages dependency_graph sources default_alias item))))
		_ expr)))

(define relational_recmap_replace_scalar_stage (lambda (expr stage replacement)
	(match expr
		((symbol scalar_first_probe) candidate _requested_col)
		(if (equal? (gs_id candidate) (gs_id stage)) replacement expr)
		((quote scalar_first_probe) candidate _requested_col)
		(if (equal? (gs_id candidate) (gs_id stage)) replacement expr)
		((symbol scalar_first_probe) candidate _requested_col _dependencies)
		(if (equal? (gs_id candidate) (gs_id stage)) replacement expr)
		((quote scalar_first_probe) candidate _requested_col _dependencies)
		(if (equal? (gs_id candidate) (gs_id stage)) replacement expr)
		(cons head tail) (cons head (map tail (lambda (item)
			(relational_recmap_replace_scalar_stage item stage replacement))))
		_ expr)))

/* An ordered range dependency on the hash target must be built as one RecMap,
not as one range-cache cell per target row. Return
(stage binding-symbol binding-expression replacement-expression). */
(define range_recmap_point_pairs (lambda (stage)
	(filter (zip (range_stage_point_keys stage) (range_stage_point_domain stage))
		(lambda (pair) (not (equal? (car pair) (cadr pair)))))))

(define range_recmap_base_source (lambda (stage)
	(begin
		(define input (gs_input stage))
		(if (query_block? input)
			(begin
				(define bases (filter (qb_sources input) source_is_base_table?))
				(if (single_source? bases) (car bases) nil))
			(range_stage_base_source stage)))))

(define relational_recmap_range_dependency (lambda (target rewritten_values range_target_override bound_override)
	(begin
		(define markers (filter (map rewritten_values nested_scalar_recmap_scalar_marker)
			(lambda (marker) (not (nil? marker)))))
		(define range_markers (filter markers (lambda (marker)
			(and (equal? (count (range_stage_domains (car marker))) 1)
				(not (nil? (if (nil? range_target_override)
					(range_stage_base_source (car marker)) range_target_override)))))))
		(define marker (if (single_source? range_markers) (car range_markers) nil))
		(if (nil? marker) nil
			(begin
				(define stage (car marker))
				(define requested_col (cadr marker))
				(define range_target (if (nil? range_target_override)
					(range_stage_base_source stage) range_target_override))
				(define domain (car (range_stage_domains stage)))
				(define upper (range_domain_unbounded_from? domain))
				(define bounded (if upper
					(not (range_domain_unbounded_to? domain))
					(range_domain_unbounded_to? domain)))
				(define bound (if (nil? bound_override)
					(if upper (range_domain_to domain) (range_domain_from domain))
					bound_override))
				(define bound_kind (if upper (range_domain_to_kind domain) (range_domain_from_kind domain)))
				(define relation (if upper
					(if (equal? bound_kind 1) "<=" "<")
					(if (equal? bound_kind 0) ">=" ">")))
				(define point_pairs (range_recmap_point_pairs stage))
				(define source_exprs (merge (list (map point_pairs cadr) (list bound))))
				(define source_projection (recmap_projection_parts target source_exprs))
				(define target_point_cols (map point_pairs (lambda (pair)
					(direct_column_name_for_alias range_target (car pair)))))
				(define target_range_col
					(direct_column_name_for_alias range_target (range_domain_inner domain)))
				(define ag (scalar_first_probe_aggregate stage requested_col))
				(define parts (if (nil? ag) nil (scalar_first_probe_parts ag)))
				(define value_expr (group_range_recmap_stage_projection stage requested_col range_target domain))
				(define value_projection (if (nil? value_expr) nil (recmap_value_projection_parts range_target value_expr)))
				(define binding (symbol (concat "__relational_recmap_range_"
					(fnv_hash (serialize (list (gs_id stage) requested_col))))))
				(if (or (not bounded)
					(or (empty_list? (car source_projection))
						(or (nil? target_range_col)
							(or (nil? value_projection)
								(reduce target_point_cols (lambda (bad col)
									(or bad (nil? col))) false)))))
					nil
					(begin
						(define map_expr (compile_scan_plan (quote scan_recmap)
							(physical_query_tx_symbol) (source_table_expr target)
							(quoted_runtime_list '()) (list (quote lambda) '() true)
							(quoted_runtime_list (car source_projection))
							(list (quote recmap_range_first_mapper)
								(physical_query_tx_symbol) (source_table_expr range_target)
								(quoted_runtime_list target_point_cols) target_range_col relation
								(cadr source_projection))
							(source_table_expr range_target)))
						(define record_ref (list (quote get_column)
							(source_alias target) false "$record_ref" false))
						(define range_map_var (symbol "__range_recmap"))
						(define value_mapper_expr (list
							(list (quote lambda) (list range_map_var)
								(list (quote recmap_value_mapper)
									(physical_query_tx_symbol) range_map_var
									(quoted_runtime_list (car value_projection))
									(cadr value_projection)
									(list (quote lambda) '() nil)))
							map_expr))
						(define replacement (list binding record_ref))
						(list stage binding value_mapper_expr replacement))))))))

/* A grouped query can consume a scalar range stage once per driving row. Keep
the logical stage intact and compare its direct probe with a physical RecMap
that projects the selected value back by the driver's record identity. */
(define group_literal_nil_thunk? (lambda (expr)
	(and (list? expr) (equal? (count expr) 1)
		(or (equal? (serialize (car expr)) "(lambda () nil)")
			(and (list? (car expr)) (equal? (count (car expr)) 3)
				(and (equal? (car (car expr)) (symbol "lambda"))
					(and (empty_list? (cadr (car expr)))
						(nil? (nth (car expr) 2)))))))))

(define group_literal_value? (lambda (expr)
	(and (not (list? expr)) (not (symbol? expr)))))

/* Fold only pure literal boolean expressions. In particular, a column or
session read is never evaluated while building the plan. Preserve explicit SQL
NULL nodes so later conjunction splitting cannot interpret UNKNOWN as absence. */
(define group_simplify_literal_expr (lambda (expr)
	(if (group_literal_nil_thunk? expr) expr
		(if (not (list? expr)) expr
			(begin
				(define rewritten (map expr group_simplify_literal_expr))
				(match rewritten
					((symbol if) condition then_expr else_expr)
					(if (literal_true? condition) then_expr
						(if (literal_false? condition) else_expr rewritten))
					((symbol equal??) left right)
					(if (and (group_literal_value? left) (group_literal_value? right))
						(equal?? left right) rewritten)
					((symbol equal?) left right)
					(if (and (group_literal_value? left) (group_literal_value? right))
						(equal? left right) rewritten)
					((symbol nil?) value)
					(if (group_literal_value? value) (nil? value) rewritten)
					((symbol not) value)
					(if (or (literal_true? value) (literal_false? value)) (not value) rewritten)
					(cons (symbol and) terms)
					(if (reduce terms (lambda (found item) (or found (literal_false? item))) false) false
						(begin
							(define kept (filter terms (lambda (item) (not (literal_true? item)))))
							(if (empty_list? kept) true
								(if (single_source? kept) (car kept) (cons (symbol "and") kept)))))
					(cons (symbol or) terms)
					(if (reduce terms (lambda (found item) (or found (literal_true? item))) false) true
						(begin
							(define kept (filter terms (lambda (item) (not (literal_false? item)))))
							(if (empty_list? kept) false
								(if (single_source? kept) (car kept) (cons (symbol "or") kept)))))
					_ rewritten))))))

(define group_input_without_dead_scalar_sources (lambda (stage block planning_session)
	(if (empty_list? (filter (qb_sources block) (lambda (src)
		(stage_output_relation? (source_relation src))))) block
		(begin
			(define observed_where (planner_bind_session_values (qb_where block) planning_session))
			(define simplified_where (constant_domain_truth_clause observed_where
				(group_simplify_literal_expr observed_where)))
			(if (equal? simplified_where (qb_where block)) nil
				(planner_record_session_value_guards (qb_where block) planning_session))
			(define sources (qb_sources block))
			(define catalog (query_block_stage_lookup block))
			(define default_alias (qassoc_get (qb_facts block) 'default_alias
				(if (empty_list? sources) nil (source_alias (car sources)))))
			(define referenced (list (qb_fields block) simplified_where
				(qb_group block) (qb_having block) (qb_order block) (qb_hidden block)
				(gs_keys stage) (gs_aggregates stage)
				(qassoc_get (gs_facts stage) (quote condition) true)))
			(define unused (filter sources (lambda (src)
				(and (stage_output_relation? (source_relation src))
					/* Unused payload does not make a row domain irrelevant. Only
					an optional, at-most-one lookup preserves the caller's bag when
					removed; an INNER source can still filter or multiply rows. */
					(source_outer? src)
					(not (equal? (source_alias src) (source_alias (car sources))))
					(empty_list? (group_range_recmap_columns (source_alias src)
						(list referenced
							(map (filter sources (lambda (other)
								(not (equal? (source_alias other) (source_alias src)))))
								source_join_expr))))
					(source_is_unique_lookup_from_sources? sources default_alias
						(filter sources (lambda (other) (not (equal? (source_alias other) (source_alias src)))))
						src catalog simplified_where planning_session false '())))))
			(define aliases (map unused source_alias))
			(make_query_block (qb_schema block)
				(filter sources (lambda (src)
					(not (contains? aliases (source_alias src)))))
				(qb_fields block) simplified_where (qb_group block) (qb_having block)
				(qb_order block) (qb_limit block) (qb_offset block)
				(qb_hidden block) (qb_stages block)
				(join_optimizer_facts_without_aliases
					(qassoc_set (qb_facts block) (quote consumed_probe_stage_ids)
						(merge_unique (list (map unused (lambda (src)
							(stage_output_relation_id (source_relation src))))
							(qassoc_get (qb_facts block) (quote consumed_probe_stage_ids) '()))))
					aliases))))))

(define group_range_recmap_columns (lambda (alias expr)
	(match expr
		((symbol get_column) tblvar _ignorecase col _col_ignorecase)
		(if (equal?? alias tblvar) (list col) '())
		((quote get_column) tblvar _ignorecase col _col_ignorecase)
		(if (equal?? alias tblvar) (list col) '())
		(cons head tail) (merge_unique (list
			(group_range_recmap_columns alias head)
			(merge_unique (map tail (lambda (item)
				(group_range_recmap_columns alias item))))))
		_ '())))

/* Row selection and value projection are independent. A pure expression over
selected-row columns can use the same RecMap as a raw column; absent rows must
still produce NULL without evaluating the projection. */
(define group_range_recmap_stage_projection (lambda (stage requested target domain)
	(begin
		(define ag (scalar_first_probe_aggregate stage requested))
		(define parts (if (nil? ag) nil (scalar_first_probe_parts ag)))
		(define wanted_dir (if (range_domain_unbounded_from? domain) > <))
		(if (nil? parts) nil
			(if (and (equal? (nth parts 3) 0)
				(equal? (nth parts 1) (list (range_domain_inner domain)))
				(equal? (nth parts 2) (list wanted_dir))
				(contribution_pure_expr? (car parts))
				(empty_list? (contribution_outer_inputs (car parts) (list (source_alias target)))))
				(car parts) nil)))))

/* Dimension-lookup chains additionally need a direct key column. */
(define group_range_recmap_stage_value (lambda (stage requested target domain)
	(direct_column_name_for_alias target (group_range_recmap_stage_projection stage requested target domain))))

(define group_range_recmap_shared_value (lambda (shared driver)
	(begin
		(define candidate (car shared))
		(define record_ref (list (quote get_column)
			(source_alias driver) false "$record_ref" false))
		(define outer_bound (group_range_recmap_outer_bound candidate))
		(list (quote nth)
			(if (nil? outer_bound)
				(list (group_range_recmap_var candidate) record_ref)
				(list (group_range_recmap_var candidate) outer_bound record_ref))
			(cadr shared)))))

/* A selected value can bound a second ordered lookup. Use only a map
already selected for this contribution, with its final projection slots.
The nullable helper must have precisely its generated correlation predicate.
Any other source or residual condition still needs the ordinary scalar path. */
(define group_range_recmap_bound_from_prior (lambda (stages prior_specs driver stage target bound axis)
	(begin
		(define sources (qb_sources (gs_input stage)))
		(define helper (if (equal? 2 (count sources)) (cadr sources) nil))
		(if (or (nil? helper) (empty_list? prior_specs)) nil
			(if (not (and (source_is_base_table? (car sources)) (not (source_outer? target))
				(source_outer? helper) (stage_output_relation? (source_relation helper))
				(nil? (source_join_expr target)))) nil
				(begin
					(define producer (stage_for_output_relation stages (source_relation helper)))
					(define cols (group_range_recmap_columns (source_alias helper) bound))
					(define local_bound (contribution_without_axis axis bound))
					(if (not (and (single_source? cols) (group_stage? producer)
						(contribution_pure_expr? local_bound)
						(empty_list? (contribution_outer_inputs local_bound (list (source_alias helper)))))) nil
						(begin
							(define keys (gs_keys producer))
							(define domain (gs_domain producer))
							(define shared (if (and (equal? (count keys) (count domain))
								(scalar_value_stage? producer) (equal? (stage_partition_limit producer) 1)
								(equal? (range_stage_invariant_condition producer) true)
								(expression_equal? domain (qassoc_get (gs_facts producer) 'lookup-keys nil))
								(expression_equal? (source_join_expr helper)
									(make_stage_binding_join_condition (source_alias helper) (group_key_cols keys) keys domain)))
								(group_range_recmap_shared_bound_candidate prior_specs producer (car cols) driver) nil))
							(if (nil? shared) nil
								(group_range_recmap_replace_column (source_alias helper) (car cols)
									(group_range_recmap_shared_value shared driver) bound))))))))))

(define group_range_recmap_candidate_for_column (lambda (stages prior_specs driver output requested axis)
	(begin
		(define range_stage (stage_for_output_relation stages (source_relation output)))
		(define simple (if (nil? range_stage) nil (range_stage_base_source range_stage)))
		(define target (if (or (nil? axis) (nil? range_stage)) simple
			(range_recmap_base_source range_stage)))
		(define domains (if (nil? range_stage) '() (range_stage_domains range_stage)))
		(define domain (if (single_source? domains) (car domains) nil))
		(if (or (nil? requested) (or (nil? target) (nil? domain))) nil
			(begin
				(define point_pairs (range_recmap_point_pairs range_stage))
				(define point_keys (map point_pairs car))
				(define point_exprs (map point_pairs cadr))
				(define upper (range_domain_unbounded_from? domain))
				(define bounded (if upper (not (range_domain_unbounded_to? domain))
					(range_domain_unbounded_to? domain)))
				(define bound (if upper (range_domain_to domain) (range_domain_from domain)))
				(define kind (if upper (range_domain_to_kind domain) (range_domain_from_kind domain)))
				(define relation (if upper
					(if (equal? kind 1) "<=" "<")
					(if (equal? kind 0) ">=" ">")))
				(define point_col (if (single_source? point_keys)
					(direct_column_name_for_alias target (car point_keys)) nil))
				(define driver_col (if (single_source? point_exprs)
					(direct_column_name_for_alias driver (car point_exprs)) nil))
				(define value_projection (group_range_recmap_stage_projection
					range_stage requested target domain))
				(define joins (relational_recmap_output_join_column_pairs
					range_stage driver output (source_join_expr output)))
				(define valid (and bounded
					(and (single_source? point_keys) (single_source? point_exprs))
					(and (not (nil? point_col)) (not (nil? driver_col)))
					(and (recmap_direct_key_column? target point_col)
						(not (nil? (find joins (lambda (pair)
							(equal? (car pair) driver_col)) nil))))
					(and (not (nil? value_projection)) (scalar_value_stage? range_stage))
					(and (equal? (stage_partition_limit range_stage) 1)
						(equal? (range_stage_invariant_condition range_stage) true))
					(equal? (range_stage_raw_condition range_stage)
						(list (symbol relation) (range_domain_inner domain) bound))))
				(if (not valid) nil
					(begin
						(define adjusted (if (nil? simple)
							(group_range_recmap_bound_from_prior stages prior_specs driver range_stage target bound axis) nil))
						(define recipe (if (and (nil? simple) (nil? adjusted)) nil
							(relational_recmap_range_dependency driver
								(list (list (quote scalar_first_probe) range_stage requested)) target adjusted)))
						(if (nil? recipe) nil
							(list driver output range_stage target requested recipe)))))))))

(define group_range_recmap_range_signature_expr (lambda (target expr)
	(match expr
		((symbol get_column) alias _ignorecase col _col_ignorecase)
		(if (equal? alias (source_alias target))
			(list (quote get_column) "__range_target" false col false) expr)
		((quote get_column) alias ignorecase col col_ignorecase)
		(group_range_recmap_range_signature_expr target
			(list (symbol "get_column") alias ignorecase col col_ignorecase))
		(cons head tail) (cons (group_range_recmap_range_signature_expr target head)
			(map tail (lambda (item)
				(group_range_recmap_range_signature_expr target item))))
		_ expr)))

(define group_range_recmap_shared_bound_candidate (lambda (prior_specs bound_stage requested driver)
	(begin
		(define bound_target (range_stage_base_source bound_stage))
		(define bound_domains (range_stage_domains bound_stage))
		(define bound_value (if (or (nil? bound_target) (not (single_source? bound_domains))) nil
			(group_range_recmap_stage_value bound_stage requested bound_target (car bound_domains))))
		(define matches (filter prior_specs (lambda (spec)
			(and (not (nil? bound_value))
				(and (equal? (source_table_expr (nth spec 3)) (source_table_expr bound_target))
					(and (equal? (group_range_recmap_range_signature_expr (nth spec 3)
						(range_stage_raw_condition (nth spec 2)))
						(group_range_recmap_range_signature_expr bound_target
							(range_stage_raw_condition bound_stage)))
						(and (equal? (group_range_recmap_range_signature_expr (nth spec 3)
							(range_recmap_point_pairs (nth spec 2)))
							(group_range_recmap_range_signature_expr bound_target
								(range_recmap_point_pairs bound_stage)))
							(equal? (group_range_recmap_stage_value (nth spec 2)
								(nth spec 4) (nth spec 3) (car (range_stage_domains (nth spec 2))))
								bound_value))))))))
		(if (not (single_source? matches)) nil
			(begin
				(define matched (car matches))
				(define map_expr (cadr (nth (nth matched 5) 2)))
				(define specs (filter prior_specs (lambda (spec)
					(equal? map_expr (cadr (nth (nth spec 5) 2))))))
				(list (list driver (nth matched 3) specs map_expr)
					(list_index_of specs matched)))))))

(define group_range_recmap_invariant_join? (lambda (stage driver output expr)
	(match expr
		(cons op terms) (if (equal? op (quote and))
			(reduce terms (lambda (valid term)
				(and valid (relational_recmap_output_invariant_join_term?
					stage driver output term))) true)
			(relational_recmap_output_invariant_join_term? stage driver output expr))
		_ (relational_recmap_output_invariant_join_term?
			stage driver output expr))))

/* Inner-join normalization can move a stage coordinate guard from ON into
WHERE. It is still owned by the selected range lookup, not another value to
fetch from its output. Apply the same coordinate proof at both locations so
this candidate remains available to costing after null rejection. */
/* A selected range row already matches its declared point coordinates.
The same key equality can move from the nullable output's ON into WHERE during
logical normalization. Certify the selected producer's complete coordinate,
not an arbitrary equality on a similarly named output, before omitting it from
the subsequent dimension probe. SQL predicates and logical stages stay intact. */
(define group_range_recmap_mapped_point_term? (lambda (stage driver output term)
	(if (not (group_stage? stage)) false
		(begin
			(define pair (relational_recmap_join_columns driver output term))
			(define names (group_key_cols (gs_keys stage)))
			(define index (if (nil? pair) -1 (list_index_of names (cadr pair))))
			(define lookup (qassoc_get (gs_facts stage) 'lookup-keys '()))
			(if (or (< index 0) (>= index (count lookup)) (>= index (count (gs_domain stage)))) false
				(reduce (range_recmap_point_pairs stage) (lambda (matched point)
					(or matched (and
						(correlation_binding_identity? (nth (gs_keys stage) index) (car point))
						(correlation_binding_identity? (nth (gs_domain stage) index) (cadr point))
						(correlation_binding_identity? (nth lookup index) (cadr point))
						(equal? (direct_column_name_for_alias driver (cadr point)) (car pair))))) false))))))

(define group_range_recmap_dimension_condition (lambda (stage range_stage driver previous)
	(reduce (split_and_terms (coalesceNil (qb_where (gs_input stage)) true))
		(lambda (condition term)
			(if (or (relational_recmap_output_invariant_join_term? stage driver previous term)
				(group_range_recmap_mapped_point_term? range_stage driver previous term))
				condition (combine_where condition term))) true)))

(define group_range_recmap_chain_candidate (lambda (stages stage block driver output requested prior_specs)
	(begin
		(define dimension_stage (stage_for_output_relation stages (source_relation output)))
		(define input (if (nil? dimension_stage) nil (gs_input dimension_stage)))
		(define inputs (if (query_block? input) (qb_sources input) '()))
		(define dimensions (filter inputs source_is_base_table?))
		(define previous_outputs (filter inputs (lambda (src)
			(stage_output_relation? (source_relation src)))))
		(if (or (not (single_source? dimensions))
			(or (not (single_source? previous_outputs)) (not (equal? (count inputs) 2)))) nil
			(begin
				(define dimension (car dimensions))
				(define previous (car previous_outputs))
				(define range_stage (stage_for_output_relation stages (source_relation previous)))
				(define target (if (nil? range_stage) nil (range_recmap_base_source range_stage)))
				(define domains (if (nil? range_stage) '() (range_stage_domains range_stage)))
				(define domain (if (single_source? domains) (car domains) nil))
				(define dimension_condition (group_range_recmap_dimension_condition
					dimension_stage range_stage driver previous))
				(define previous_cols (group_range_recmap_columns
					(source_alias previous) dimension_condition))
				(define previous_col (if (single_source? previous_cols) (car previous_cols) nil))
				(define dimension_value (relational_recmap_stage_value
					dimension_stage requested dimension))
				(define dimension_join (relational_recmap_join_columns
					dimension previous dimension_condition))
				(if (or (nil? domain) (or (nil? target) (nil? previous_col))) nil
					(begin
						(define point_pairs (range_recmap_point_pairs range_stage))
						(define point_keys (map point_pairs car))
						(define point_exprs (map point_pairs cadr))
						(define upper (range_domain_unbounded_from? domain))
						(define bounded (if upper (not (range_domain_unbounded_to? domain))
							(range_domain_unbounded_to? domain)))
						(define bound (if upper (range_domain_to domain) (range_domain_from domain)))
						(define kind (if upper (range_domain_to_kind domain) (range_domain_from_kind domain)))
						(define relation (if upper
							(if (equal? kind 1) "<=" "<")
							(if (equal? kind 0) ">=" ">")))
						(define point_col (if (single_source? point_keys)
							(direct_column_name_for_alias target (car point_keys)) nil))
						(define driver_col (if (single_source? point_exprs)
							(direct_column_name_for_alias driver (car point_exprs)) nil))
						(define range_value (group_range_recmap_stage_value
							range_stage previous_col target domain))
						(define joins (relational_recmap_output_join_column_pairs
							dimension_stage driver output (source_join_expr output)))
						(define bound_join_pairs (relational_recmap_output_join_column_pairs
							range_stage target previous (source_join_expr previous)))
						(define valid (and bounded
							(and (single_source? point_keys) (single_source? point_exprs))
							(and (not (nil? point_col)) (not (nil? driver_col)))
							(and (recmap_direct_key_column? target point_col)
								(not (nil? (find joins (lambda (pair)
									(equal? (car pair) driver_col)) nil))))
							(and (not (nil? range_value)) (not (nil? dimension_value)))
							(and (scalar_value_stage? range_stage) (scalar_value_stage? dimension_stage))
							(and (equal? (stage_partition_limit range_stage) 1)
								(equal? (stage_partition_limit dimension_stage) 1))
							(and (equal? (range_stage_invariant_condition range_stage) true)
								(equal? (qassoc_get (gs_facts dimension_stage) (quote condition) true) true))
							(and (or (equal? (coalesceNil (source_join_expr previous) true) true)
								(group_range_recmap_invariant_join?
									dimension_stage driver previous (source_join_expr previous))
								(not (nil? (find bound_join_pairs (lambda (pair)
									(equal? (car pair) point_col)) nil))))
								(equal? (coalesceNil (source_join_expr dimension) true) true))
							(equal? (range_stage_raw_condition range_stage)
								(list (symbol relation) (range_domain_inner domain) bound))))
						(if (not valid) nil
							(begin
								(define bound_sources (if (query_block? (gs_input range_stage))
									(filter (qb_sources (gs_input range_stage))
										(lambda (src)
											(and (stage_output_relation? (source_relation src))
												(not (empty_list? (group_range_recmap_columns
													(source_alias src) bound))))))
									'()))
								(define bound_source (if (single_source? bound_sources) (car bound_sources) nil))
								(define bound_cols (if (nil? bound_source) '()
									(group_range_recmap_columns (source_alias bound_source) bound)))
								(define bound_stage (if (or (nil? bound_source)
									(not (single_source? bound_cols))) nil
									(stage_for_output_relation stages (source_relation bound_source))))
								(define shared (if (nil? bound_stage) nil
									(group_range_recmap_shared_bound_candidate prior_specs bound_stage
										(car bound_cols) driver)))
								(define rewritten_bound (relational_recmap_rewrite_stage_expr
									stages (stage_dependency_graph stages)
									(if (query_block? (gs_input range_stage))
										(qb_sources (gs_input range_stage)) (list target))
									(source_alias target) bound))
								(define shared_bound (if (nil? shared) rewritten_bound
									(begin
										(define value (group_range_recmap_shared_value shared driver))
										(relational_recmap_replace_scalar_stage rewritten_bound bound_stage value))))
								(define recipe (relational_recmap_range_dependency driver
									(list (list (quote scalar_first_probe) range_stage previous_col))
									target shared_bound))
								(if (nil? recipe) nil
									(list driver output range_stage target requested recipe previous_col
										dimension_stage dimension previous
										(if (nil? shared) nil (car shared))
										(if (nil? dimension_join) nil (car dimension_join)))))))))))))

(define group_range_recmap_replace_column (lambda (alias col replacement expr)
	(match expr
		((symbol get_column) tblvar _ignorecase requested _col_ignorecase)
		(if (and (equal?? alias tblvar) (equal? col requested)) replacement expr)
		((quote get_column) tblvar ignorecase requested col_ignorecase)
		(group_range_recmap_replace_column alias col replacement
			(list (symbol "get_column") tblvar ignorecase requested col_ignorecase))
		(cons head tail) (cons head (map tail (lambda (item)
			(group_range_recmap_replace_column alias col replacement item))))
		_ expr)))

(define group_range_recmap_dimension_probe (lambda (spec value_expr)
	(begin
		(define dimension (nth spec 8))
		(define previous (nth spec 9))
		(define condition (group_range_recmap_replace_column
			(source_alias previous) (nth spec 6) value_expr
			(group_range_recmap_dimension_condition (nth spec 7) (nth spec 2) (nth spec 0) previous)))
		(define cols (extract_columns_for_alias dimension condition))
		(define value_col (relational_recmap_stage_value (nth spec 7)
			(nth spec 4) dimension))
		(compile_scan_plan (quote scan_order)
			(physical_query_tx_symbol) (source_table_expr dimension)
			(cons (quote list) cols)
			(list (quote lambda)
				(map cols (lambda (col)
					(scan_callback_symbol_for_alias (source_alias dimension) col)))
				(lower_column_expr_for_alias dimension condition))
			(quoted_runtime_list '()) (quoted_runtime_list '())
			0 0 1 (quoted_runtime_list (list value_col))
			(scan_mapreduce_expr
				(list (scan_callback_symbol_for_alias (source_alias dimension) value_col))
				(scalar_once_reduce_first)
				(scan_callback_symbol_for_alias (source_alias dimension) value_col))
			nil false))))

(define group_range_recmap_candidates_for_output (lambda (stages stage block driver output prior_specs axis)
	(begin
		(define cols (group_range_recmap_columns (source_alias output)
			(list (qb_fields block) (qb_where block) (qb_hidden block)
				(gs_keys stage) (gs_aggregates stage)
				(qassoc_get (gs_facts stage) (quote condition) true)
				(map (filter (qb_sources block) (lambda (src)
					(not (equal? (source_alias src) (source_alias output)))))
					source_join_expr))))
		(define candidates (map cols (lambda (requested)
			(group_range_recmap_candidate_for_column stages prior_specs driver output requested axis))))
		(if (reduce candidates (lambda (invalid item) (or invalid (nil? item))) false)
			(if (and (nil? axis) (single_source? cols))
				(begin
					(define chain (group_range_recmap_chain_candidate
						stages stage block driver output (car cols) prior_specs))
					(if (nil? chain) '() (list chain)))
				'())
			candidates))))

(define group_range_recmap_candidate (lambda (stages stage block)
	(begin
		(define drivers (filter (qb_sources block) source_is_base_table?))
		(define outputs (filter (qb_sources block) (lambda (src)
			(stage_output_relation? (source_relation src)))))
		(if (or (not (single_source? drivers)) (empty_list? outputs)) '()
			(begin
				(define candidates (reduce outputs (lambda (found output)
					(merge (list found (group_range_recmap_candidates_for_output
						stages stage block (car drivers) output found nil)))) '()))
				(define eligible (if (and (not (empty_list? candidates)) (stage_result_reusable? stage))
					candidates '()))
				(group_range_recmap_grouped (car drivers) eligible))))))

(define group_range_recmap_grouped (lambda (driver eligible)
	(begin
		(define map_exprs (reduce eligible (lambda (found item)
			(begin
				(define expr (cadr (nth (nth item 5) 2)))
				(if (nil? (find found (lambda (prior) (equal? prior expr)) nil))
					(merge (list found (list expr))) found))) '()))
		(map map_exprs (lambda (map_expr)
			(begin
				(define compatible (filter eligible (lambda (item)
					(equal? map_expr (cadr (nth (nth item 5) 2))))))
				(list driver (nth (car compatible) 3) compatible map_expr)))))))

/* Only contribution lowering binds the complete set of maps. Costed
alternatives elsewhere can be declined independently of their consumers. */
(define contribution_range_recmaps (lambda (stages stage block)
	(begin
		(define maps (group_range_recmap_candidate stages stage block))
		(if (empty_list? maps) maps
			(begin
				(define driver (car (car maps)))
				(define specs (merge (map maps (lambda (candidate) (nth candidate 2)))))
				(define aliases (map specs (lambda (item) (source_alias (cadr item)))))
				(define axis (nth (qassoc_get (gs_facts stage) 'contribution-domain nil) 2))
				(define dependent (merge (map (filter (qb_sources block) (lambda (src)
					(and (stage_output_relation? (source_relation src)) (not (contains? aliases (source_alias src))))))
					(lambda (output)
						(group_range_recmap_candidates_for_output stages stage block driver output specs axis)))))
				(merge (list maps (group_range_recmap_grouped driver dependent))))))))

(define group_range_recmap_var (lambda (candidate)
	(symbol (concat "__group_range_recmap_"
		(fnv_hash (serialize (map (nth candidate 2) (lambda (item)
			(gs_id (nth item 2))))))))))

(define group_range_recmap_replace_symbol (lambda (expr old replacement)
	(if (expression_equal? expr old) replacement
		(match expr
			(cons head tail) (cons (group_range_recmap_replace_symbol head old replacement)
				(map tail (lambda (item)
					(group_range_recmap_replace_symbol item old replacement))))
			_ expr))))

/* An expression over outer-row columns is an outer bound just like a column.
Keep it as a recipe argument so query-local mappings cannot capture the first
row's coordinate when a derived parameter changes in the driving relation. */
(define group_range_recmap_outer_bound (lambda (candidate)
	(begin
		(define stage (nth (car (nth candidate 2)) 2))
		(define domain (car (range_stage_domains stage)))
		(define bound (if (range_domain_unbounded_from? domain)
			(range_domain_to domain) (range_domain_from domain)))
		(define driver (nth candidate 0))
		(define inputs (contribution_outer_inputs bound '()))
		/* Session-only bounds are already fixed for this query. A bound using
		a local dependency output belongs inside the per-record mapping recipe,
		not in a memo key rebuilt for every driver row. Only genuine outer-row
		coordinates need the explicit argument that distinguishes sibling cuts. */
		(define outer_columns (filter inputs (lambda (input)
			(match input ((symbol get_column) _alias _ci _column _cci) true _ false))))
		(define local_aliases (cons (source_alias driver)
			(map (contribution_stage_sources stage) source_alias)))
		(if (and (not (empty_list? outer_columns)) (contribution_pure_expr? bound)
			(expression_equal? inputs (contribution_outer_inputs bound local_aliases)))
			(lower_column_expr_for_alias driver bound) nil))))

(define group_range_recmap_batch_dimension_value_mapper (lambda (candidate range_map_expr)
	(begin
		(define spec (car (nth candidate 2)))
		(define driver (nth candidate 0))
		(define dimension (nth spec 8))
		(define category_col (group_range_recmap_stage_value
			(nth spec 2) (nth spec 6) (nth spec 3)
			(car (range_stage_domains (nth spec 2)))))
		(define value_col (relational_recmap_stage_value
			(nth spec 7) (nth spec 4) dimension))
		(define category_lookup (symbol "__range_category_lookup"))
		(define dimension_map (symbol "__range_dimension_map"))
		(define source_ref (symbol "__range_source_ref"))
		(define target_value (symbol "__range_dimension_value"))
		(define category_expr (list (quote recmap_value_mapper)
			(physical_query_tx_symbol) range_map_expr
			(quoted_runtime_list (list category_col))
			(list (quote lambda) (list (symbol "__range_category"))
				(symbol "__range_category"))
			(list (quote lambda) '() nil)))
		(define dimension_expr (compile_scan_plan (quote scan_recmap)
			(physical_query_tx_symbol) (source_table_expr driver)
			(quoted_runtime_list '()) (list (quote lambda) '() true)
			(quoted_runtime_list '("$record_ref"))
			(list (quote recmap_equi_first_mapper)
				(physical_query_tx_symbol) (source_table_expr dimension)
				(quoted_runtime_list (list (nth spec 11)))
				(list (quote lambda) (list source_ref)
					(list (quote list) (list category_lookup source_ref))))
			(source_table_expr dimension)))
		(list
			(list (quote lambda) (list category_lookup)
				(list
					(list (quote lambda) (list dimension_map)
						(list (quote recmap_value_mapper)
							(physical_query_tx_symbol) dimension_map
							(quoted_runtime_list (list value_col))
							(list (quote lambda) (list target_value)
								(list (quote list) target_value))
							(list (quote lambda) '() (list (quote list) nil))))
					dimension_expr))
			category_expr))))

/* Contribution candidates add a mode and, for full maps, a source-version
expression. A delta map is built once per correction invocation. Full maps may
share through the query cache only with the same output projection, bounds
and source versions. A shared row-identity recipe alone does not identify its
value mapper. */
(define group_range_recmap_binding (lambda (candidate)
	(begin
		(define specs (nth candidate 2))
		(define map_var (symbol "__group_range_recmap_map"))
		(define outer_bound (group_range_recmap_outer_bound candidate))
		(define bound_param (symbol "__group_range_bound"))
		(define ref_param (symbol "__group_range_ref"))
		(define target (list "__range_target" (source_schema (nth candidate 1)) (source_relation (nth candidate 1)) false nil (source_declarations (nth candidate 1))))
		(define projections (map specs (lambda (item)
			(group_range_recmap_range_signature_expr (nth item 3)
				(group_range_recmap_stage_projection (nth item 2)
					(if (> (count item) 6) (nth item 6) (nth item 4))
					(nth item 3) (car (range_stage_domains (nth item 2))))))))
		(define value_cols (merge_unique (map projections (lambda (expr) (extract_columns_for_alias target expr)))))
		(define params (map value_cols (lambda (col) (scan_callback_symbol_for_alias (source_alias target) col))))
		(define value_exprs (mapIndex specs (lambda (i spec)
			(begin
				(define value (lower_column_expr_for_alias target (nth projections i)))
				(if (<= (count spec) 6) value
					(list (physical_query_session_symbol)
						"get_or_compute_scoped" (physical_query_scope_symbol)
						(list (quote concat)
							(concat "__group_range_dimension_" (gs_id (nth spec 7)) ":")
							(list (quote serialize) value))
						(physical_query_tx_symbol)
						(list (quote lambda) (list (physical_query_tx_symbol))
							(group_range_recmap_dimension_probe spec value))))))))
		(define map_expr (if (or (nil? outer_bound) (and (> (count candidate) 4) (equal? (nth candidate 4) (quote delta)))) (nth candidate 3)
			(group_range_recmap_replace_symbol
				(nth candidate 3) outer_bound bound_param)))
		(define value_mapper (if (and (single_source? specs)
			(and (> (count (car specs)) 11) (not (nil? (nth (car specs) 11)))))
			(group_range_recmap_batch_dimension_value_mapper candidate map_expr)
			(list
				(list (quote lambda) (list map_var)
					(list (quote recmap_value_mapper)
						(physical_query_tx_symbol) map_var
						(quoted_runtime_list value_cols)
						(list (quote lambda) params (cons (quote list) value_exprs))
						(list (quote lambda) '()
							(cons (quote list) (map specs (lambda (_item) nil))))))
				map_expr)))
		/* A direct range read at a literal cut has the same source and
		projection contract across the full snapshot's coordinates. The
		existing scoped lookup also keys the physical recipe and versions.
		A missing outer column alone does not prove a fixed cut. */
		(define fixed_full (and (> (count candidate) 5) (equal? (nth candidate 4) 'full)
			(reduce specs (lambda (valid spec) (and valid (equal? (count spec) 6)
				(begin
					(define domain (car (range_stage_domains (nth spec 2))))
					(and (not (nil? (range_stage_base_source (nth spec 2))))
						(number? (if (range_domain_unbounded_from? domain)
							(range_domain_to domain) (range_domain_from domain))))))) true)))
		/* The complete scan maps every driver row to the target before
		the enclosing aggregate applies its group predicate. A literal cut
		and direct base key cannot read that predicate's caller values. */
		(define mapper_inputs (if (> (count candidate) 5)
			(if fixed_full (cadr (nth candidate 5)) (nth candidate 5)) nil))
		(define mapper_lookup (lambda (key) (list (physical_query_session_symbol)
			"get_or_compute_scoped" (physical_query_scope_symbol)
			(list (quote concat) (concat "__group_range_recmap_"
				(fnv_hash (serialize (list (nth candidate 3) value_cols value_exprs))) ":")
				(list (quote serialize) (if (> (count candidate) 5)
					(list (quote list) key mapper_inputs) key)))
			(physical_query_tx_symbol)
			(list (quote lambda) (list (physical_query_tx_symbol))
				value_mapper))))
		(list (quote define) (group_range_recmap_var candidate)
			(if (nil? outer_bound) (if fixed_full (mapper_lookup nil) value_mapper)
				(if (and (> (count candidate) 4) (equal? (nth candidate 4) (quote delta)))
					(list (list (quote lambda) (list map_var)
						(list (quote lambda) (list bound_param ref_param) (list map_var ref_param))) value_mapper)
					(begin
						(define lookup (mapper_lookup bound_param))
						/* Full contribution bindings are local to one invocation
						of the outer coordinate. Resolve its versioned mapper
						lazily once there. Ordinary mappings can span coordinates
						and must still key each lookup by the supplied bound. */
						(if (and (> (count candidate) 5) (equal? (nth candidate 4) (quote full)))
							(list (list (quote lambda) (list map_var)
								(list (quote lambda) (list bound_param ref_param)
									(list (list map_var bound_param) ref_param)))
								(list (quote once) (list (quote lambda) (list bound_param) lookup)))
							(list (quote lambda) (list bound_param ref_param)
								(list lookup ref_param))))))))))

(define rewrite_group_range_recmap_expr (lambda (candidate expr)
	(if (nil? candidate) expr
		(match expr
			((symbol get_column) tblvar _ignorecase col _col_ignorecase)
			(begin
				(define specs (nth candidate 2))
				(define indices (filter (produceN (count specs)) (lambda (i)
					(and (equal?? tblvar (source_alias (nth (nth specs i) 1)))
						(equal? col (nth (nth specs i) 4))))))
				(if (empty_list? indices) expr
					(list (quote nth)
						(if (nil? (group_range_recmap_outer_bound candidate))
							(list (group_range_recmap_var candidate)
								(list (quote get_column) (source_alias (nth candidate 0))
									false "$record_ref" false))
							(list (group_range_recmap_var candidate)
								(group_range_recmap_outer_bound candidate)
								(list (quote get_column) (source_alias (nth candidate 0))
									false "$record_ref" false)))
						(car indices))))
			((quote get_column) tblvar ignorecase col col_ignorecase)
			(rewrite_group_range_recmap_expr candidate
				(list (symbol "get_column") tblvar ignorecase col col_ignorecase))
			(cons head tail) (cons (rewrite_group_range_recmap_expr candidate head)
				(map tail (lambda (item)
					(rewrite_group_range_recmap_expr candidate item))))
			_ expr))))

(define rewrite_group_range_recmaps_expr (lambda (candidates expr)
	(reduce candidates (lambda (rewritten candidate)
		(rewrite_group_range_recmap_expr candidate rewritten)) expr)))

(define query_block_with_group_range_recmap (lambda (block candidate)
	(begin
		(define specs (nth candidate 2))
		(define aliases (map specs (lambda (item) (source_alias (nth item 1)))))
		/* The chained value mapper owns the dimension lookup as well as its
		range input. Neither scalar stage needs a separate eager preparation. */
		(define consumed_stages (merge_unique (list
			(map specs (lambda (item) (gs_id (nth item 2))))
			(map (filter specs (lambda (item) (> (count item) 7)))
				(lambda (item) (gs_id (nth item 7)))))))
		(define retained (filter (qb_sources block) (lambda (src)
			(not (contains? aliases (source_alias src))))))
		(make_query_block (qb_schema block) retained
			(rewrite_group_range_recmap_expr candidate (qb_fields block))
			(rewrite_group_range_recmap_expr candidate (qb_where block))
			(rewrite_group_range_recmap_expr candidate (qb_group block))
			(rewrite_group_range_recmap_expr candidate (qb_having block))
			(rewrite_group_range_recmap_expr candidate (qb_order block))
			(qb_limit block) (qb_offset block)
			(rewrite_group_range_recmap_expr candidate (qb_hidden block))
			(qb_stages block)
			(join_optimizer_facts_without_aliases
				(qassoc_set (qb_facts block) (quote consumed_probe_stage_ids)
					(merge_unique (list consumed_stages
						(qassoc_get (qb_facts block) (quote consumed_probe_stage_ids) '()))))
				aliases)))))

(define group_range_recmap_costs (lambda (driver_rows target_rows lookup_count)
	(list
		(planner_cost 0 0 (* driver_rows lookup_count 14000) 0 0 0 0 0 driver_rows 0.7)
		(planner_cost (* 2 planner_recmap_startup_ns) 0 0 0 0
			(+ (* driver_rows 16000) (* target_rows 1000)
				(* driver_rows lookup_count 500))
			(* driver_rows lookup_count 40) 0 driver_rows 0.75))))

(define group_range_recmap_runtime_wins? (lambda (driver target lookup_count)
	(begin
		(define costs (group_range_recmap_costs
			(scan_estimate driver) (scan_estimate target) lookup_count))
		(planner_cost_clear_winner? (cadr costs) (car costs)))))

(define select_group_range_recmap_one (lambda (candidate stage planning_session)
	(begin
		(define driver_rows (planner_source_row_count (nth candidate 0)))
		(define target_rows (planner_source_row_count (nth candidate 1)))
		(define lookup_count (reduce (nth candidate 2) (lambda (total item)
			(+ total (if (> (count item) 6) 2 1))) 0))
		(define costs (group_range_recmap_costs driver_rows target_rows lookup_count))
		(define decision_id (concat "group_range_recmap:" (gs_id stage) ":"
			(fnv_hash (serialize (nth candidate 3)))))
		(define normal (if (planner_guarded_choice
			(planner_cost_clear_winner? (cadr costs) (car costs))
			(list (quote group_range_recmap_runtime_wins?)
				(source_table_expr (nth candidate 0))
				(source_table_expr (nth candidate 1)) lookup_count)
			planning_session "cost") "range_recmap" "scalar_probe"))
		(define chosen (planner_physical_choice decision_id normal
			'("scalar_probe" "range_recmap") planning_session))
		(planner_record_physical_decision (list
			(list "decision_id" decision_id)
			(list "decision" "group_range_recmap")
			(list "chosen" chosen) (list "normally_chosen" normal)
			(list "inputs" (list (list "driver_rows" driver_rows)
				(list "target_rows" target_rows) (list "lookups" lookup_count)))
			(list "alternatives" (list
				(list (list "plan" "scalar_probe")
					(list "cost" (planner_cost_explain (car costs))))
				(list (list "plan" "range_recmap")
					(list "cost" (planner_cost_explain (cadr costs)))))))
			planning_session)
		(if (equal? chosen "range_recmap") candidate nil))))

(define select_group_range_recmap_candidate (lambda (stages stage block planning_session)
	(filter (map (group_range_recmap_candidate stages stage block)
		(lambda (candidate)
			(select_group_range_recmap_one candidate stage planning_session)))
		(lambda (candidate) (not (nil? candidate))))))

/* An earlier RecMap edge already looks up its scalar by the driver's
key. Match only that stage's complete generated binding. An outer helper
keeps it in ON; a null-rejected helper may carry it in WHERE. The direct
edge mapper rejects NULL lookup keys. Leave all user predicates intact. */
(define relational_recmap_edge_predicate (lambda (stages driver previous input)
	(begin
		(define condition (qb_where input))
		(define join (coalesceNil (source_join_expr previous) true))
		(define producer (stage_for_output_relation stages (source_relation previous)))
		(define lookup (if (nil? producer) '() (qassoc_get (gs_facts producer) 'lookup-keys '())))
		(define binding (if (and (single_source? lookup)
			(scalar_value_stage? producer)
			(single_source? (gs_keys producer))
			(not (nil? (direct_column_name_for_alias driver (car lookup))))
			(expression_equal? (gs_domain producer) lookup))
			(make_stage_binding_join_condition (source_alias previous)
				(group_key_cols (gs_keys producer)) (gs_keys producer) lookup) nil))
		(if (not (expression_equal? join true))
			(if (expression_equal? join binding) condition nil)
			(if (or (nil? binding) (source_outer? previous)) condition
				(combine_where_terms (filter (split_and_terms condition)
					(lambda (term) (not (expression_equal? term binding)))) true))))))

/* An extended edge retains columns from the original driver while adding a
value reached through the previous RecMap. This represents composite keys such
as (type, customer) after customer itself came from a multi-stage FK chain. */
(define relational_recmap_extended_stage_edges (lambda (stages stage requested_col driver
	target previous_sources input_sources value_col input predicate)
	(if (or (not (query_block? input))
		(or (not (single_source? previous_sources))
			(or (not (equal? (count input_sources) 2))
				(or (not (empty_list? (qb_group input)))
					(or (not (nil? (qb_having input)))
						(or (not (empty_list? (qb_order input)))
							(query_limit_active? (qb_offset input) (qb_limit input))))))))
		nil
		(begin
			(define previous (car previous_sources))
			(define alternatives
				(relational_recmap_or_join_columns target previous predicate))
			(define previous_col (if (empty_list? alternatives) nil
				(nth (car alternatives) 1)))
			(define previous_stage (if (nil? previous_col) nil
				(stage_for_output_relation stages (source_relation previous))))
			(define earlier (if (nil? previous_stage) nil
				(relational_recmap_stage_edges stages previous_stage previous_col driver)))
			(define previous_edge (if (empty_list? earlier) nil
				(nth earlier (- (count earlier) 1))))
			(define previous_value (if (nil? previous_edge) nil (nth previous_edge 4)))
			(define lookup (qassoc_get (gs_facts stage) (quote lookup-keys) '()))
			(define direct_pairs (reduce (produceN (min (count (gs_keys stage)) (count lookup)))
				(lambda (pairs i)
					(begin
						(define target_col (direct_column_name_for_alias target (nth (gs_keys stage) i)))
						(define source_col (direct_column_name_for_alias driver (nth lookup i)))
						(if (or (nil? target_col) (nil? source_col)) pairs
							(cons (list target_col source_col) pairs)))) '()))
			(define target_prefix (map direct_pairs car))
			(define source_prefix (map direct_pairs cadr))
			(define target_alternatives (map alternatives (lambda (pair)
				(merge (list target_prefix (list (car pair)))))))
			(define all_target_cols (merge target_alternatives))
			(if (or (empty_list? alternatives)
				(or (nil? previous_value)
					(or (not (equal? (nth previous_edge 6) previous_col))
						(or (empty_list? direct_pairs)
							(or (reduce all_target_cols (lambda (unsupported col)
								(or unsupported (not (recmap_direct_key_column? target col)))) false)
								(not (equal? (coalesceNil (source_join_expr target) true) true)))))))
				nil
				(merge (list earlier (list (list target source_prefix nil
					(car target_alternatives) value_col stage requested_col
					"extend" (list previous_value) target_alternatives)))))))))

/* A target expression reached through another stage-output source cannot be
projected as a physical column list. Build its alternative keys once while
scanning the target and retain that query-local hash image for every source
batch. This is intentionally separate from the direct-column fast path above. */
(define relational_recmap_hash_root_stage_edge (lambda (stages stage requested_col driver target
	input_sources value_col previous previous_stage previous_col alternatives)
	(begin
		(define stage_list (lowering_catalog_stages stages))
		(define lookup (qassoc_get (gs_facts stage) (quote lookup-keys) '()))
		(define direct_pairs (reduce (produceN (min (count (gs_keys stage)) (count lookup)))
			(lambda (pairs i)
				(begin
					(define target_col (direct_column_name_for_alias target (nth (gs_keys stage) i)))
					(define source_col (direct_column_name_for_alias driver (nth lookup i)))
					(if (or (nil? target_col) (nil? source_col)) pairs
						(cons (list target_col source_col (nth (gs_keys stage) i) (nth lookup i)) pairs)))) '()))
		(define previous_lookup (qassoc_get (gs_facts previous_stage) (quote lookup-keys) '()))
		(define previous_lookup_expr (if (single_source? previous_lookup) (car previous_lookup) nil))
		(define previous_source_col (if (nil? previous_lookup_expr) nil
			(direct_column_name_for_alias driver previous_lookup_expr)))
		(define previous_ag (scalar_first_probe_aggregate previous_stage previous_col))
		(define previous_parts (if (nil? previous_ag) nil (scalar_first_probe_parts previous_ag)))
		(define dependency_graph (stage_dependency_graph stage_list))
		(define previous_closure (if (nil? previous_stage) '()
			(stage_dependency_closure_using_graph dependency_graph previous_stage)))
		(define marker_stage (if (nil? previous_stage) nil
			(group_stage_with_facts previous_stage
				(qassoc_set
					(qassoc_set (gs_facts previous_stage)
						(quote probe_catalog) (cdr previous_closure))
					(quote promoted_probe) true))))
		(define source_exprs (if (nil? previous_source_col) '()
			(merge (list (map direct_pairs (lambda (pair) (nth pair 3)))
				(list (scalar_first_probe_expr marker_stage previous_col previous_closure))))))
		(define source_cols (merge_unique (list (map direct_pairs cadr)
			(if (nil? previous_source_col) '() (list previous_source_col)))))
		(define source_params (map source_cols (lambda (col)
			(scan_callback_symbol_for_alias (source_alias driver) col))))
		(define direct_previous_stages (if (nil? marker_stage) '()
			(scalar_first_query_probe_direct_nested_stages previous_closure marker_stage stage_catalog_with_nested)))
		(define bounded_previous_value (if (or (nil? previous_parts)
			(nil? previous_source_col)) nil
			(lower_scalar_first_query_probe_expr_using marker_stage
				(car previous_parts) (gs_keys marker_stage)
				(list (scan_callback_symbol_for_alias
					(source_alias driver) previous_source_col))
				previous_closure '() previous_closure
				(stage_partition_limit marker_stage))))
		(define source_key_fn (if (nil? bounded_previous_value) nil
			(list (quote lambda) source_params
				(cons (quote list) (merge (list
					(map direct_pairs (lambda (pair)
						(scan_callback_symbol_for_alias (source_alias driver) (cadr pair))))
					(list bounded_previous_value)))))))
		(define target_prefix_exprs (map direct_pairs (lambda (pair) (nth pair 2))))
		(define rewritten_values (map alternatives (lambda (pair)
			(relational_recmap_rewrite_stage_expr stage_list dependency_graph input_sources
				(source_alias target) (car pair)))))
		(define range_dependency (relational_recmap_range_dependency target rewritten_values nil nil))
		(define batched_values (if (nil? range_dependency) rewritten_values
			(map rewritten_values (lambda (expr)
				(relational_recmap_replace_scalar_stage expr
					(nth range_dependency 0) (nth range_dependency 3))))))
		(define target_alternative_exprs (map batched_values (lambda (expr)
			(merge (list target_prefix_exprs (list expr))))))
		(define target_callback_cols (merge_unique (map target_alternative_exprs (lambda (exprs)
			(merge_unique (map exprs (lambda (expr) (extract_columns_for_alias target expr))))))))
		(define target_key_fn (list (quote lambda)
			(map target_callback_cols (lambda (col)
				(scan_callback_symbol_for_alias (source_alias target) col)))
			(cons (quote list) (map target_alternative_exprs (lambda (exprs)
				(cons (quote list) (map exprs (lambda (expr)
					(lower_column_expr_for_alias target expr)))))))))
		(if (or (empty_list? direct_pairs)
			(or (nil? previous_parts)
				(or (empty_list? source_cols)
					(or (not (equal? (coalesceNil (source_join_expr previous) true) true))
						(not (equal? (coalesceNil (source_join_expr target) true) true)))))) nil
			(list (list target source_cols source_key_fn '()
				value_col stage requested_col "hash" '() target_callback_cols target_key_fn
				(if (nil? range_dependency) nil (nth range_dependency 2))
				(if (nil? range_dependency) nil (nth range_dependency 1))
				source_exprs))))))

(define relational_recmap_hash_extended_stage_edges (lambda (stages stage requested_col driver
	target previous_sources input_sources value_col input)
	(if (or (not (query_block? input))
		(or (< (count input_sources) 3)
			(or (not (empty_list? (qb_group input)))
				(or (not (nil? (qb_having input)))
					(or (not (empty_list? (qb_order input)))
						(query_limit_active? (qb_offset input) (qb_limit input)))))))
		nil
		(begin
			(define previous_entries (filter (map previous_sources (lambda (candidate)
				(begin
					(define alternatives (relational_recmap_or_join_values candidate (qb_where input)))
					(if (empty_list? alternatives) nil (list candidate alternatives)))))
				(lambda (entry) (not (nil? entry)))))
			(define selected (if (single_source? previous_entries) (car previous_entries) nil))
			(if (nil? selected) nil
				(begin
					(define previous (car selected))
					(define alternatives (cadr selected))
					(define previous_col (nth (car alternatives) 1))
					(define previous_stage
						(stage_for_output_relation stages (source_relation previous)))
					(define earlier (if (nil? previous_stage) nil
						(relational_recmap_stage_edges stages previous_stage previous_col driver)))
					(if (empty_list? earlier)
						(relational_recmap_hash_root_stage_edge stages stage requested_col driver target
							input_sources value_col previous previous_stage previous_col alternatives)
						(begin
							(define previous_edge (nth earlier (- (count earlier) 1)))
							(define previous_value (nth previous_edge 4))
							(if (not (equal? (nth previous_edge 6) previous_col)) nil
								(begin
									(define lookup (qassoc_get (gs_facts stage) (quote lookup-keys) '()))
									(define direct_pairs (reduce
										(produceN (min (count (gs_keys stage)) (count lookup)))
										(lambda (pairs i)
											(begin
												(define target_col (direct_column_name_for_alias target
													(nth (gs_keys stage) i)))
												(define source_col (direct_column_name_for_alias driver
													(nth lookup i)))
												(if (or (nil? target_col) (nil? source_col)) pairs
													(cons (list target_col source_col (nth (gs_keys stage) i)) pairs)))) '()))
									(define target_prefix (map direct_pairs car))
									(define source_prefix (map direct_pairs cadr))
									(define target_prefix_exprs (map direct_pairs
										(lambda (pair) (nth pair 2))))
									(define input_index (probe_stage_alias_index stages input_sources nil
										(lowering_catalog_planning_session stages)))
									(define rewritten_values (map alternatives (lambda (pair)
										(rewrite_scalar_first_probe_expr_using_index stages input_index
											(source_alias target) (car pair)))))
									(define target_alternative_exprs (map rewritten_values (lambda (expr)
										(merge (list target_prefix_exprs (list expr))))))
									(define target_callback_cols (merge_unique
										(map target_alternative_exprs (lambda (exprs)
											(merge_unique (map exprs (lambda (expr)
												(extract_columns_for_alias target expr))))))))
									(define target_key_fn (list (quote lambda)
										(map target_callback_cols (lambda (col)
											(scan_callback_symbol_for_alias (source_alias target) col)))
										(cons (quote list) (map target_alternative_exprs (lambda (exprs)
											(cons (quote list) (map exprs (lambda (expr)
												(lower_column_expr_for_alias target expr)))))))))
									(if (or (empty_list? direct_pairs)
										(or (reduce target_prefix (lambda (unsupported col)
											(or unsupported (not (recmap_direct_key_column? target col)))) false)
											(or (not (equal? (coalesceNil (source_join_expr previous) true) true))
												(not (equal? (coalesceNil (source_join_expr target) true) true)))))
										nil
										(merge (list earlier (list (list target source_prefix nil '()
											value_col stage requested_col "hash-extend" (list previous_value)
											target_callback_cols target_key_fn)))))))))))))))

/* Edge: target source-columns source-key-mapper target-key-columns value-column
stage requested-column. The recursive result is ordered driver -> final. */
(define relational_recmap_scalar_stage? (lambda (stage)
	(and (scalar_value_stage? stage)
		(equal? (qassoc_get (gs_facts stage) 'condition true) true)
		(nil? (gs_having stage))
		(empty_list? (coalesceNil (gs_order stage) '()))
		(equal? (stage_partition_limit stage) 1)
		(equal? (qassoc_get (gs_facts stage) 'partition_offset 0) 0))))

(define relational_recmap_stage_edges (lambda (stages stage requested_col driver)
	(begin
		(define input (gs_input stage))
		(define input_sources (if (query_block? input) (qb_sources input) '()))
		(define targets (if (source_is_base_table? input) (list input)
			(filter input_sources source_is_base_table?)))
		(define previous_sources (if (query_block? input)
			(filter input_sources (lambda (src) (stage_output_relation? (source_relation src)))) '()))
		(define target (if (single_source? targets) (car targets) nil))
		(define value_col (if (nil? target) nil
			(relational_recmap_stage_value stage requested_col target)))
		(if (or (nil? value_col) (not (relational_recmap_scalar_stage? stage)))
			nil
			(if (source_is_base_table? input)
				(begin
					(define lookup (qassoc_get (gs_facts stage) (quote lookup-keys) '()))
					(define projection (recmap_projection_parts driver lookup))
					(define target_cols (map (gs_keys stage) (lambda (expr)
						(direct_column_name_for_alias target expr))))
					(if (or (empty_list? lookup)
						(or (reduce target_cols (lambda (bad col) (or bad (nil? col))) false)
							(reduce target_cols (lambda (unsupported col)
								(or unsupported (not (recmap_direct_key_column? target col)))) false)))
						nil
						(list (list target (car projection) (cadr projection)
							target_cols value_col stage requested_col))))
				(begin
					(define hash_extended (relational_recmap_hash_extended_stage_edges
						stages stage requested_col driver target previous_sources
						input_sources value_col input))
					(if (not (nil? hash_extended)) hash_extended
						(if (or (not (query_block? input))
							(or (not (single_source? previous_sources))
								(or (not (equal? (count input_sources) 2))
									(or (not (empty_list? (qb_group input)))
										(or (not (nil? (qb_having input)))
											(or (not (empty_list? (qb_order input)))
												(query_limit_active? (qb_offset input) (qb_limit input))))))))
							nil
							(begin
								(define previous (car previous_sources))
								(define predicate (relational_recmap_edge_predicate stages driver previous input))
								(define extended (relational_recmap_extended_stage_edges
									stages stage requested_col driver target previous_sources
									input_sources value_col input predicate))
								(if (not (nil? extended)) extended
									(begin
										(define join_cols (relational_recmap_join_columns target previous predicate))
										(define previous_stage (stage_for_output_relation stages (source_relation previous)))
										(define previous_col (if (nil? join_cols) nil (nth join_cols 1)))
										(define earlier (if (or (nil? previous_stage) (nil? previous_col)) nil
											(relational_recmap_stage_edges stages previous_stage previous_col driver)))
										(define previous_edge (if (nil? earlier) nil
											(nth earlier (- (count earlier) 1))))
										(define previous_target (if (nil? previous_edge) nil (nth previous_edge 0)))
										(define previous_value (if (nil? previous_edge) nil (nth previous_edge 4)))
										(define target_cols (if (nil? join_cols) '() (list (car join_cols))))
										(if (or (nil? previous_value)
											(or (not (equal? (nth previous_edge 6) previous_col))
												(or (reduce target_cols (lambda (unsupported col)
													(or unsupported (not (recmap_direct_key_column? target col)))) false)
													(not (equal? (coalesceNil (source_join_expr target) true) true)))))
											nil
											(merge (list earlier (list (list target (list previous_value) nil
												target_cols value_col stage requested_col))))))))))))))))

(define relational_recmap_candidates (lambda (stages block)
	(begin
		(define sources (qb_sources block))
		(define driver (if (empty_list? sources) nil (car sources)))
		(define outputs (filter sources (lambda (src)
			/* Eliminate ineligible stages before walking every sibling JOIN
			and projection for each output. Recursive edges use the same test. */
			(and (stage_output_relation? (source_relation src))
				(begin
					(define stage (stage_for_output_relation stages (source_relation src)))
					(and (not (nil? stage)) (relational_recmap_scalar_stage? stage)))))))
		(if (or (nil? driver)
			(or (not (source_is_base_table? driver))
				(or (not (equal? (qb_where block) true))
					(or (not (empty_list? (qb_group block)))
						(or (not (nil? (qb_having block)))
							(query_block_has_aggregates? block))))))
			'()
			(reduce outputs (lambda (result output)
				(begin
					(define used_cols (extract_columns_for_alias output (qb_fields block)))
					(define order_uses (merge_unique (map
						(order_exprs (qb_order block))
						(lambda (expr) (extract_columns_for_alias output expr)))))
					(define hidden_uses
						(extract_columns_for_alias output (qb_hidden block)))
					(define sibling_uses (merge_unique (map sources (lambda (src)
						(if (equal? (source_alias src) (source_alias output)) '()
							(extract_columns_for_alias output (source_join_expr src)))))))
					(define requested_cols
						(merge_unique (list used_cols order_uses hidden_uses sibling_uses)))
					(define stage (stage_for_output_relation stages (source_relation output)))
					(define requested (if (empty_list? requested_cols) nil
						(car requested_cols)))
					(define edges (if (or (nil? stage) (nil? requested)
						(not (query_result_reusable_using_stages? stages stage))) nil
						(relational_recmap_stage_edges stages stage requested driver)))
					(define first_edge (if (nil? edges) nil (car edges)))
					(define first_source_cols (if (nil? first_edge) '() (nth first_edge 1)))
					(define final_edge (if (nil? edges) nil
						(nth edges (- (count edges) 1))))
					(define unmapped_requested (if (nil? final_edge) true
						(reduce requested_cols (lambda (missing col)
							(or missing (nil? (relational_recmap_stage_value
								(nth final_edge 5) col (nth final_edge 0))))) false)))
					(define output_joins (if (nil? stage) nil
						(relational_recmap_output_join_column_pairs stage driver output
							(source_join_expr output))))
					(define linked_join (if (nil? first_edge) nil
						(find output_joins (lambda (pair)
							(contains? first_source_cols (car pair))) nil)))
					(define all_source_cols_linked (if (empty_list? first_source_cols) false
						(reduce first_source_cols (lambda (linked col)
							(and linked (not (nil? (find output_joins (lambda (pair)
								(equal? (car pair) col)) nil))))) true)))
					(if (or unmapped_requested
						(or (nil? first_edge)
							(or (nil? linked_join) (not all_source_cols_linked))))
						result
						(begin
							(define candidate (list driver output requested_cols edges))
							/* An ordered RecMap replaces its scalar source only when its
							window owns every ORDER key. Other keys keep the ordinary
							producer available to the existing sortable-column choice. */
							(if (and (not (empty_list? order_uses))
								(nil? (relational_recmap_order_window candidate block)))
								result
								(merge (list result (list candidate)))))))) '())))))

(define relational_recmap_var (lambda (candidate)
	(begin
		(define edges (nth candidate 3))
		(define final_edge (nth edges (- (count edges) 1)))
		(symbol (concat "__relational_recmap_"
			(fnv_hash (gs_id (nth final_edge 5))))))))

(define relational_recmap_call_expr (lambda (candidate requested_col)
	(begin
		(define final_edge (nth (nth candidate 3) (- (count (nth candidate 3)) 1)))
		(define value_col (relational_recmap_stage_value
			(nth final_edge 5) requested_col (nth final_edge 0)))
		(list (symbol "__recmap_call_for_alias") (source_alias (nth candidate 0))
			(relational_recmap_var candidate)
			(quoted_runtime_list (list value_col))
			(list (quote lambda) (list (scan_callback_symbol_for_alias
				(source_alias (nth final_edge 0)) value_col))
				(scan_callback_symbol_for_alias
					(source_alias (nth final_edge 0)) value_col))
			(list (quote lambda) '() nil)))))

(define rewrite_relational_recmap_expr (lambda (candidate expr)
	(if (nil? candidate) expr
		(match expr
			((symbol get_column) tblvar tbl_ignorecase col _col_ignorecase)
			(if (and (contains? (nth candidate 2) col)
				(source_alias_matches? (nth candidate 1)
					(source_alias (nth candidate 1)) tblvar tbl_ignorecase))
				(relational_recmap_call_expr candidate col) expr)
			((quote get_column) tblvar tbl_ignorecase col col_ignorecase)
			(rewrite_relational_recmap_expr candidate
				(list (symbol "get_column") tblvar tbl_ignorecase col col_ignorecase))
			(cons head tail) (cons head (map tail (lambda (item)
				(rewrite_relational_recmap_expr candidate item))))
			_ expr))))

(define query_block_with_relational_recmap_candidate (lambda (block candidate)
	(begin
		(define output (nth candidate 1))
		(define retained (filter (qb_sources block) (lambda (src)
			(not (equal? (source_alias src) (source_alias output))))))
		(define sources (map retained (lambda (src)
			(source_with_join_expr src
				(rewrite_relational_recmap_expr candidate (source_join_expr src))))))
		(define consumed (map (nth candidate 3) (lambda (edge)
			(gs_id (nth edge 5)))))
		(make_query_block (qb_schema block) sources
			(rewrite_relational_recmap_expr candidate (qb_fields block))
			(rewrite_relational_recmap_expr candidate (qb_where block))
			(qb_group block)
			(rewrite_relational_recmap_expr candidate (qb_having block))
			/* ORDER items are expression/direction pairs, not one expression tree.
			Rewrite every key before removing the replaced stage-output source. */
			(map (qb_order block) (lambda (item)
				(match item '(expr direction)
					(list (rewrite_relational_recmap_expr candidate expr) direction)
					_ item)))
			(qb_limit block) (qb_offset block)
			(rewrite_relational_recmap_expr candidate (qb_hidden block))
			(qb_stages block)
			(join_optimizer_facts_without_aliases
				(qassoc_set (qb_facts block) (quote consumed_probe_stage_ids)
					(merge_unique (list consumed
						(qassoc_get (qb_facts block) (quote consumed_probe_stage_ids) '()))))
				(list (source_alias output)))))))

(define query_block_with_relational_recmaps (lambda (block candidates)
	(reduce candidates (lambda (rewritten candidate)
		(query_block_with_relational_recmap_candidate rewritten candidate)) block)))

(define relational_recmap_binding (lambda (candidate source_domain source_work_rows)
	(begin
		(define edges (nth candidate 3))
		(define first (car edges))
		(define bounded_source_projection (if (and (not (nil? source_domain))
			(and (> (count first) 13) (not (nil? source_work_rows))))
			(recmap_projection_parts_in_context
				(nth candidate 0) (nth first 13) source_work_rows)
			nil))
		(define source_columns (if (nil? bounded_source_projection)
			(nth first 1) (car bounded_source_projection)))
		(define source_mapper (if (nil? bounded_source_projection)
			(nth first 2) (cadr bounded_source_projection)))
		(define first_map (compile_scan_plan (quote scan_recmap)
			(physical_query_tx_symbol) (coalesceNil source_domain
				(source_table_expr (nth candidate 0)))
			(quoted_runtime_list '()) (list (quote lambda) '() true)
			(quoted_runtime_list source_columns)
			(if (and (> (count first) 7) (equal? (nth first 7) "hash"))
				(list (quote recmap_hash_first_of_mapper) (physical_query_tx_symbol)
					(source_table_expr (nth first 0)) (quoted_runtime_list (nth first 9))
					(nth first 10) source_mapper)
				(list (quote recmap_equi_first_mapper) (physical_query_tx_symbol)
					(source_table_expr (nth first 0)) (quoted_runtime_list (nth first 3))
					(nth first 2)))
			(source_table_expr (nth first 0))))
		(define first_with_dependencies (if (and (> (count first) 12)
			(not (nil? (nth first 11))))
			(list
				(list (quote lambda) (list (nth first 12)) first_map)
				(nth first 11))
			first_map))
		(define composed (reduce (cdr edges) (lambda (previous edge)
			(begin
				(define prev_var (symbol "__recmap_prev"))
				(list (list (quote lambda) (list prev_var)
					(if (and (> (count edge) 7) (or (equal? (nth edge 7) "extend")
						(equal? (nth edge 7) "hash-extend")))
						(list (quote recmap_extend)
							(physical_query_tx_symbol) prev_var
							(quoted_runtime_list (nth edge 1))
							(quoted_runtime_list (nth edge 8))
							(if (equal? (nth edge 7) "extend")
								(list (quote recmap_equi_first_of_mapper)
									(physical_query_tx_symbol)
									(source_table_expr (nth edge 0))
									(list (quote quote) (nth edge 9)) (nth edge 2))
								(list (quote recmap_hash_first_of_mapper)
									(physical_query_tx_symbol)
									(source_table_expr (nth edge 0))
									(quoted_runtime_list (nth edge 9)) (nth edge 10) (nth edge 2)))
							(source_table_expr (nth edge 0)))
						(list (quote recmap_compose) prev_var
							(compile_scan_plan (quote scan_recmap)
								(physical_query_tx_symbol) (list (quote recmap_image) prev_var)
								(quoted_runtime_list '()) (list (quote lambda) '() true)
								(quoted_runtime_list (nth edge 1))
								(list (quote recmap_equi_first_mapper) (physical_query_tx_symbol)
									(source_table_expr (nth edge 0))
									(quoted_runtime_list (nth edge 3)) (nth edge 2))
								(source_table_expr (nth edge 0)))))) previous))) first_with_dependencies))
		(list (quote define) (relational_recmap_var candidate) composed))))

(define relational_recmap_order_entry (lambda (candidate item)
	(begin
		(define expr (car item))
		(define direction (cadr item))
		(define driver (nth candidate 0))
		(define final_edge (nth (nth candidate 3) (- (count (nth candidate 3)) 1)))
		(define target (nth final_edge 0))
		(define requested_col (direct_column_name_for_alias (nth candidate 1) expr))
		(define value_col (if (or (nil? requested_col)
			(not (contains? (nth candidate 2) requested_col))) nil
			(relational_recmap_stage_value
				(nth final_edge 5) requested_col target)))
		(define source_col (direct_column_name_for_alias driver expr))
		(if (not (nil? value_col))
			(list "target" value_col
				(canonical_order_relation direction
					(source_column_order_collation target value_col)))
			(if (nil? source_col) nil
				(list "source" source_col
					(canonical_order_relation direction
						(source_column_order_collation driver source_col))))))))

(define relational_recmap_order_window (lambda (candidate block)
	(if (or (nil? candidate)
		(or (not (query_limit_active? (qb_offset block) (qb_limit block)))
			(empty_list? (qb_order block))))
		nil
		(begin
			(define entries (map (qb_order block) (lambda (item)
				(relational_recmap_order_entry candidate item))))
			(define unsupported (reduce entries (lambda (found entry)
				(or found (nil? entry))) false))
			(define target_order (reduce entries (lambda (found entry)
				(or found (and (not (nil? entry)) (equal? (car entry) "target")))) false))
			(if (or unsupported (not target_order)) nil
				(list (map entries car) (map entries cadr)
					(map entries (lambda (entry) (nth entry 2)))
					(coalesceNil (qb_offset block) 0) (qb_limit block)))))))

(define relational_recmap_order_window_expr (lambda (candidate window)
	(list (quote recmap_order_recset) (physical_query_tx_symbol)
		(relational_recmap_var candidate)
		(quoted_runtime_list (nth window 0))
		(quoted_runtime_list (nth window 1))
		(cons (quote list) (nth window 2))
		(nth window 3) (nth window 4))))

(define relational_recmap_bindings (lambda (candidates window_candidate window domain_var)
	(if (nil? window)
		(map candidates (lambda (candidate) (relational_recmap_binding candidate nil nil)))
		(merge (list
			(list (relational_recmap_binding window_candidate nil nil))
			(list (list (quote define) domain_var
				(relational_recmap_order_window_expr window_candidate window)))
			(map (filter candidates (lambda (candidate)
				(not (equal? candidate window_candidate))))
				(lambda (candidate) (relational_recmap_binding candidate domain_var
					nil))))))))

(define scalar_probe_entries_without_lookup_cache (lambda (entries candidate)
	(if (nil? candidate)
		entries
		(filter entries (lambda (entry)
			(match entry
				'(stage requested_col) (not (and
					(equal? (gs_id stage) (gs_id (nth candidate 1)))
					(equal? requested_col (nth candidate 2))))
				_ true))))))

(define scalar_probe_entries_without_recmap (lambda (entries candidate)
	(if (nil? candidate)
		entries
		(filter entries (lambda (entry)
			(match entry
				'(stage requested_col) (not (and
					(equal? (gs_id stage) (gs_id (nth candidate 1)))
					(equal? requested_col (nth candidate 2))))
				_ true))))))

(define prepare_simple_query_block_physical_core_chosen (lambda (raw_block)
	(begin
		(define raw_stage_lookup (query_block_stage_lookup raw_block))
		(define row_source_owner_ids (first_partition_row_owned_stage_ids raw_block raw_stage_lookup))
		(define invariant_probe_entries
			(query_invariant_probe_entries_for_stages raw_stage_lookup))
		(define stage_lookup
			(stage_lookup_with_query_invariant_probe_bindings
				raw_stage_lookup invariant_probe_entries))
		(define caller_invariant_symbols
			(query_invariant_probe_symbol_index stage_lookup (qb_sources raw_block)))
		(define range_cache_prepares
			(range_cache_prepare_exprs_for_block stage_lookup raw_block))
		(define relational_candidates
			(relational_recmap_candidates stage_lookup raw_block))
		(define relational_window_candidate (find relational_candidates
			(lambda (candidate) (not (nil?
				(relational_recmap_order_window candidate raw_block)))) nil))
		(define relational_window (if (nil? relational_window_candidate) nil
			(relational_recmap_order_window relational_window_candidate raw_block)))
		(define relational_domain_var (symbol "__relational_recmap_source_window"))
		(define rewritten_block
			(query_block_with_relational_recmaps raw_block relational_candidates))
		(define block (if (nil? relational_window) rewritten_block
			(query_block_with_recmap_source_domain
				(query_block_without_consumed_window rewritten_block)
				relational_domain_var)))
		(define invariant_probe_bindings
			(query_invariant_probe_bindings invariant_probe_entries))
		(if (empty_list? (qb_stages block))
			(begin
				(define raw_probe_recipe_entries (query_block_scalar_query_probe_recipe_entries block))
				(define probe_recipe_entries (if (query_block_bounded_scalar_probe_recipe_context? block)
					(query_block_bounded_scalar_probe_recipe_entries block raw_probe_recipe_entries)
					(list)))
				(define bounded_probe_recipe_keys
					(query_block_bounded_scalar_probe_recipe_keys block probe_recipe_entries))
				(define probe_recipe_plans
					(scalar_query_probe_recipe_plans stage_lookup probe_recipe_entries bounded_probe_recipe_keys))
				(define recipe_block (query_block_with_scalar_query_probe_recipes block probe_recipe_entries))
				(define probe_recipe_bindings
					(scalar_query_probe_recipe_bindings probe_recipe_plans caller_invariant_symbols))
				(define probe_recipe_prepares
					(scalar_query_probe_recipe_prepare_exprs probe_recipe_plans))
				(list
					(merge (list
						invariant_probe_bindings
						range_cache_prepares
						(relational_recmap_bindings relational_candidates
							relational_window_candidate relational_window relational_domain_var)
						probe_recipe_prepares
						probe_recipe_bindings))
					recipe_block
					(list)
					caller_invariant_symbols))
			(begin
				(define stage_catalog (query_block_stage_catalog block))
				(define scalar_order_cache
					(scalar_order_lookup_cache_candidate stage_lookup block))
				(define cache_input_block
					(query_block_with_scalar_order_lookup_cache_input
						stage_lookup block scalar_order_cache))
				(define candidate_eager_stages (filter
					(query_block_stages_to_prepare_using stage_lookup cache_input_block)
					(lambda (stage) (not (stage_shared_prepare? stage)))))
				(define dependency_graph (stage_dependency_graph stage_lookup))
				(define raw_prepared_block (if (single_source? (qb_sources cache_input_block))
					(query_block_without_stages_after_prepare_using stage_lookup cache_input_block)
					(query_block_with_prepared_sources_using stage_lookup cache_input_block)))
				(define range_lookup_caches (range_lookup_cache_candidates raw_prepared_block raw_block))
				(define range_lookup_prepares
					(range_lookup_cache_prepare_exprs range_lookup_caches))
				(define range_cached_block
					(query_block_with_range_lookup_caches raw_prepared_block range_lookup_caches))
				(define ordered_carrier_block
					(query_block_with_scalar_order_lookup_cache range_cached_block scalar_order_cache))
				(define raw_probe_recipe_entries
					(query_block_scalar_query_probe_recipe_entries range_cached_block))
				(define recmap_candidate
					(select_nested_scalar_recmap_candidate
						(coalesceNil
							(nested_scalar_recmap_window_candidate stage_lookup ordered_carrier_block)
							(nested_scalar_recmap_candidate stage_lookup range_cached_block))
						(planner_context_session (qb_facts block))))
				(define recmap_window (if (nil? recmap_candidate) nil
					(nested_scalar_recmap_window recmap_candidate)))
				(define recmap_domain_var (symbol "__recmap_source_window"))
				(define carrier_block
					(query_block_with_nested_scalar_recmap
						ordered_carrier_block
						recmap_candidate))
				(define carrier_probe_recipe_entries
					(scalar_probe_entries_without_recmap
						(scalar_probe_entries_without_lookup_cache raw_probe_recipe_entries scalar_order_cache)
						recmap_candidate))
				(define probe_recipe_entries
					(if (query_block_bounded_scalar_probe_recipe_context? carrier_block)
						(query_block_bounded_scalar_probe_recipe_entries
							carrier_block carrier_probe_recipe_entries)
						(list)))
				(define probe_marker_stage_ids (stage_id_set
					(map raw_probe_recipe_entries (lambda (entry) (car entry)))))
				(define direct_group_join_stage_ids
					(merge_unique (list
						(qassoc_get (qb_facts raw_prepared_block)
							(quote direct_group_join_stage_ids) (list))
						(qassoc_get (qb_facts raw_prepared_block)
							(quote consumed_probe_stage_ids) (list)))))
				(define direct_group_join_stages
					(qassoc_get (qb_facts raw_prepared_block)
						(quote direct_group_join_stages) (list)))
				(define physical_stage_catalog (lowering_catalog_rebind stage_lookup
					(if (empty_list? direct_group_join_stages)
						stage_catalog
						(make_lowering_catalog
							(map (lowering_catalog_stages stage_catalog) (lambda (stage)
								(begin
									(define selected (if (group_stage? stage)
										(stage_by_id direct_group_join_stages (gs_id stage)) nil))
									(if (nil? selected) stage selected))))))))
				(define invocation_memberships (query_block_invocation_membership_stages raw_prepared_block false))
				(define eager_stages (filter (unique_stages_by_id (merge (list candidate_eager_stages invocation_memberships
					(filter (group_cache_stages_from_sources stage_lookup (qb_sources raw_prepared_block))
						(lambda (stage) (invocation_group_stage? stage_lookup stage)))))) (lambda (stage)
						(and (not (contains? row_source_owner_ids (gs_id stage))) (not (has_assoc? probe_marker_stage_ids (gs_id stage)))
							(not (contains? direct_group_join_stage_ids (gs_id stage)))))))
				(define eager_stage_lookup (lowering_catalog_rebind stage_lookup
					(stages_without_ids
						(lowering_catalog_stages stage_lookup)
						(merge_unique (list
							(extract_assoc probe_marker_stage_ids (lambda (id _owned) id))
							direct_group_join_stage_ids)))))
				(define eager_dependency_graph (stage_dependency_graph eager_stage_lookup))
				(define bounded_probe_recipe_keys
					(query_block_bounded_scalar_probe_recipe_keys carrier_block probe_recipe_entries))
				(define probe_recipe_plans
					(scalar_query_probe_recipe_plans_using_graph
						stage_lookup dependency_graph probe_recipe_entries bounded_probe_recipe_keys))
				(define prepared_block
					(query_block_with_scalar_query_probe_recipes carrier_block probe_recipe_entries))
				(define probe_recipe_bindings
					(scalar_query_probe_recipe_bindings probe_recipe_plans caller_invariant_symbols))
				(define probe_recipe_prepares
					(scalar_query_probe_recipe_prepare_exprs probe_recipe_plans))
				(define retained_aliases (source_aliases (qb_sources raw_prepared_block)))
				(define retained_stage_ids (stage_output_source_ids
					(filter (qb_sources cache_input_block) (lambda (source)
						(contains? retained_aliases (source_alias source))))))
				(define consumed_lazy_ids (filter
					(qassoc_get (qb_facts raw_prepared_block)
						(quote consumed_probe_stage_ids) (list))
					(lambda (id) (not (contains? retained_stage_ids id))))) (define lazy_candidates (stages_without_ids (stages_without_prepare_backbones stage_lookup stage_catalog
					eager_stages)
					(merge_unique (list
						(qassoc_get (qb_facts raw_prepared_block)
							(quote direct_group_join_stage_ids) (list))
						consumed_lazy_ids))))
				(define core_block (query_block_without_stages
					(query_block_with_stage_catalog
						(if (nil? recmap_window) prepared_block
							(query_block_with_recmap_source_domain
								(query_block_without_window_limit prepared_block)
								recmap_domain_var)) (lowering_catalog_stages physical_stage_catalog) physical_stage_catalog)))
				(define lazy_stages (lazy_group_cache_stages stage_lookup lazy_candidates (qb_sources core_block)))
				(list
					(merge (list
						invariant_probe_bindings
						range_cache_prepares
						(relational_recmap_bindings relational_candidates
							relational_window_candidate relational_window relational_domain_var)
						range_lookup_prepares
						(if (empty_list? direct_group_join_stages) (list)
							(list (list (quote define) (quote __direct_group_usage)
								(list (quote newsession)))))
						(direct_group_join_prepare_recipe_exprs direct_group_join_stages)
						(direct_group_join_warm_prepare_exprs direct_group_join_stages)
						(if (nil? scalar_order_cache) (list) (list (nth scalar_order_cache 4)))
						(if (nil? recmap_window) (list)
							(list (list (quote define) recmap_domain_var
								(nested_scalar_recmap_window_source_expr recmap_candidate))))
						(if (nil? recmap_candidate) (list)
							(list (nested_scalar_recmap_binding recmap_candidate
								(if (nil? recmap_window) nil recmap_domain_var))))
						probe_recipe_prepares
						probe_recipe_bindings
						(lazy_stage_prepare_bindings stage_lookup lazy_stages)
						(prepared_stage_bindings eager_stages)
						(parallel_stage_prepare_exprs
							(lower_unique_stage_prepares_with_graph eager_dependency_graph
								(lowering_catalog_with_planning_session eager_stage_lookup
									(planner_context_session (qb_facts block))) eager_stages))
						(lower_stage_materialize_all eager_stages)))
					core_block
					(direct_group_join_usage_flush_exprs direct_group_join_stages)
					caller_invariant_symbols))))))

/* A positive IN group contributes presence, never payload or multiplicity.
After consuming its complete domain join, the ordinary membership cost search
chooses the producer/driver implementation from canonical stage facts. */
(define query_block_with_presence_projection_choices (lambda (block)
	(reduce (qb_sources block) (lambda (current output)
		(begin
			(define catalog (query_block_stage_lookup current))
			(define stage (if (stage_output_relation? (source_relation output))
				(stage_by_id catalog (stage_output_relation_id (source_relation output))) nil))
			(define lookup (if (nil? stage) '() (qassoc_get (gs_facts stage) (quote lookup-keys) '())))
			(define probe (if (empty_list? lookup) nil (car lookup)))
			(define target (find (filter (qb_sources current) source_is_base_table?) (lambda (source)
				(not (nil? (direct_column_name_for_alias source probe)))) nil))
			(define stamped (if (nil? stage) nil (group_stage_with_lowering_catalog stage catalog)))
			(define membership (if (nil? target) nil
				(list stamped probe (direct_column_name_for_alias target probe) true)))
			(define parts (if (nil? membership) nil (direct_query_presence_projection_parts target membership)))
			(if (or (nil? parts) (source_outer? output)) current
				(begin
					(define expected (split_and_terms (make_positive_in_join_condition
						(gs_input stage) (source_alias output) (group_key_cols (gs_keys stage)) lookup probe aggregate_count_descriptor)))
					(define terms (split_and_terms (qb_where current)))
					(define remaining (filter terms (lambda (term) (not (contains? expected term)))))
					(define other_sources (without_source_alias (qb_sources current) (source_alias output)))
					(define other_exprs (list remaining (qb_fields current) (qb_group current) (qb_having current)
						(qb_order current) (qb_hidden current) (map other_sources source_join_expr)))
					(if (or (not (reduce expected (lambda (ok term) (and ok (contains? terms term))) true))
						(expr_refs_alias? nil (source_alias output) other_exprs)) current
						(make_query_block (qb_schema current) other_sources (qb_fields current)
							(combine_where_terms (cons (driver_membership_probe_expr stamped probe) remaining) true)
							(qb_group current) (qb_having current) (qb_order current) (qb_limit current) (qb_offset current)
							(qb_hidden current) (qb_stages current)
							(join_optimizer_facts_without_aliases (qb_facts current) (list (source_alias output))))))))) block)))

(define prepare_simple_query_block_physical_core (lambda (block)
	(if (query_block_invocation_scope? block)
		(begin
			(define scoped (invocation_relation_prepare block))
			(define prepared (prepare_simple_query_block_physical_core (cadr scoped)))
			(list (merge (list (car scoped) (car prepared))) (cadr prepared) (nth prepared 2)
				(nth prepared 3)))
		(prepare_simple_query_block_physical_core_chosen
			(query_block_with_physical_membership_using
				(query_block_stage_lookup block) (query_block_with_presence_projection_choices block))))))

(define query_block_proven_empty_selection? (lambda (block)
	(and (empty_list? (qb_group block)) (nil? (qb_having block))
		(not (query_block_has_aggregates? block))
		(expression_equal? (fold_single_literal_expr '() (sql_type_lower_annotations (qb_sources block) (qb_where block))) false))))

(define lower_simple_query_block_with_cataloged_stages (lambda (block result_consumer)
	/* Name/type binding has already checked the whole query. An ungrouped
	branch with a provably false selection emits nothing; do not construct
	scans and stage preparations which can never produce a row. Scalar
	aggregates retain their empty-input result through their existing owner. */
	(if (query_block_proven_empty_selection? block)
		/* Use the existing empty SELECT return, not a DML row count. UNION
		branches consume their emitted rows and treat this value as empty. */
		(if (nil? result_consumer) (list (quote list)) (result_consumer_initialize result_consumer))
		(lower_query_block_with_union_sources block (lambda (block) (begin
			(define prepared (prepare_simple_query_block_physical_core block))
			(define prelude (nth prepared 0))
			(define core_block (nth prepared 1))
			(define postlude (nth prepared 2))
			(define emitted (if (and (empty_list? prelude) (empty_list? postlude))
				(lower_query_block_core core_block result_consumer)
				(if (nil? result_consumer)
					(cons (quote !begin) (merge (list prelude
						(list (lower_query_block_core core_block nil)) postlude
						(if (empty_list? postlude) '() (list nil)))))
					(result_consumer_with_cleanup prelude
						(lower_query_block_core core_block result_consumer) postlude))))
			/* Inline probes and named recipes share this caller's invariant prelude.
			Bind free stage coordinates after every inline callback has been emitted;
			the existing walker preserves quoted data and actual local lambda binders. */
			(rewrite_query_invariant_probe_symbols (nth prepared 3) emitted)))))))
/* Invocation-dependent predicates cannot populate a shared ordered column.
An outer OFFSET also has to count ranks assigned to skipped rows. */
(define lower_completed_rank_window (lambda (block result_consumer)
	(match (qb_stages block)
		'(stage)
		(if (and (row_number_stage? stage)
			(or (not (nil? (qb_offset block)))
				(not (empty_list? (query_expr_session_reads (qassoc_get (os_facts stage) 'condition true))))))
			(lower_completed_order_window (qb_schema block) (qb_sources block)
				(expand_query_block_fields (qb_sources block) (qb_fields block) '())
				(coalesceNil (qb_order block) '()) (qb_offset block) (qb_limit block) (qb_facts block) result_consumer
				(lambda (fields _bounded)
					(lower_fused_row_number_block (make_query_block
						(qb_schema block) (qb_sources block) fields (qb_where block)
						'() nil '() nil nil (qb_hidden block) (qb_stages block) (qb_facts block)) nil)))
			nil)
		_ nil)))

(define lower_query_block_with_cataloged_stages (lambda (block result_consumer) (begin
	(define retained_set_group (physical_union_group_stage_for_block block))
	(define runtime_stage (if retained_set_group nil (runtime_union_group_stage_for_block block)))
	(if retained_set_group
		(if (not (nil? (stage_by_id (qb_stages block) (gs_id retained_set_group))))
			(lower_runtime_rows_group_stage (query_block_stage_lookup block) (qb_schema block) retained_set_group (gs_output retained_set_group)
				(runtime_union_group_order retained_set_group) (gs_offset retained_set_group) (gs_limit retained_set_group) result_consumer)
			(lower_runtime_rows_group_stage (query_block_stage_lookup block) (qb_schema block) retained_set_group (qb_fields block)
				(gs_order retained_set_group) (qb_offset block) (qb_limit block) result_consumer))
		runtime_stage
		(lower_runtime_rows_group_stage (query_block_stage_lookup block) (qb_schema block) runtime_stage (gs_output runtime_stage)
			(runtime_union_group_order runtime_stage) (gs_offset runtime_stage) (gs_limit runtime_stage) result_consumer)
		(empty_list? (qb_stages block))
		(lower_simple_query_block_with_cataloged_stages block result_consumer)
		(if (or (not (empty_list? (qb_group block))) (or (not (nil? (qb_having block))) (query_block_has_aggregates? block)))
			(lower_grouped_query_block_with_stages block result_consumer)
			(begin
				(define fused_window_offset (lower_fused_window_offset_block block result_consumer))
				(if (not (nil? fused_window_offset))
					fused_window_offset
					(begin
						(define fused_row_number (coalesceNil (lower_fused_row_number_block block result_consumer)
							(lower_completed_rank_window block result_consumer)))
						(if (not (nil? fused_row_number))
							fused_row_number
							(lower_simple_query_block_with_cataloged_stages
								block result_consumer))))))))))

(define lower_query_block_with_stages (lambda (block result_consumer)
	(lower_query_block_with_cataloged_stages (query_block_with_full_stage_catalog block) result_consumer)))

(define source_is_base_table? (lambda (src) (or (string? (source_relation src)) (local_relation_reference? (source_relation src)) (table_function_relation? (source_relation src)) (scoped_stage_table_relation? (source_relation src)))))


/* Runtime row domains have no native table or maintenance-trigger owner.
Their scalar reductions are invocation-local, with one bounded state per
aggregate. Reusing a maintained cache would retain a stale catalog snapshot. */
(define runtime_rows_source? (lambda (src)
	(or (source_invocation_lifetime? src)
		(scoped_stage_table_relation? (source_relation src))
		(or (row_domain_relation? (source_relation src)) (local_relation_reference? (source_relation src))))))

(define bounded_scalar_aggregate? (lambda (ag)
	/* This declared LAST keeps one existing operand, including a fixed state
	tuple. Its symbolic contract survives normalization and worker serialization. */
	(has? (list 'relational_iteration_last_reduce (quote +) + (quote sql_sum_reduce) sql_sum_reduce
		(quote min) min (quote max) max) (cadr ag))))
/* Virtual catalogs are named logical relations but produce runtime rows,
not native table handles. Native statistics, feedback and packed multi-table
scans require a native owner; generic scans and ordered branch producers also
accept row domains. This capability is independent of logical source shape. */


/* A literal-rows source (see lib/queryplan-logical.scm) is compiled once and
scanned via the plain-list branch scan/scan_order already support -- no
per-branch recompilation, no temporary storage table. Its rows are already
in scan's expected flat-assoc row format, so this just quotes them. */
/* literal-rows values are, for now, always raw compile-time literals (see
plain_literal_expr? in lib/queryplan-logical.scm), so quoting the whole
row-list as static data is correct and cheap. Session-var placeholder values
are not yet accepted into a literal-rows relation at all -- see the NOTE on
plain_literal_expr? for why (group-stage/domain scoping gap, not a narrow
fix). */
(define source_table_expr (lambda (src)
	(if (table_function_relation? (source_relation src))
		(table_function_source_expr src)
		(scoped_stage_table_relation? (source_relation src))
		(list (quote cadr) (invocation_group_packet_symbol (scoped_stage_table_id (source_relation src))))
		(local_relation_reference? (source_relation src))
		(local_relation_symbol (source_relation src))
		(if (literal_rows_relation? (source_relation src))
			(list (quote quote) (literal_rows_data (source_relation src)))
			(if (parameter_rows_relation? (source_relation src))
				(begin
					(define rows (cons (quote list) (map (row_domain_data (source_relation src))
						(lambda (row) (cons (quote list) row)))))
					(if (equal? (nth (source_relation src) 3) (quote distinct))
						(list (quote literal_union_dedupe_rows) rows) rows))
				(if (information_schema_source? (source_schema src) (source_relation src))
					(neumann_fail "physical_source" "catalog relation must be expanded before physical lowering")
					(source_native_table_expr src (quote tx))))))))

/* A virtual catalog can avoid constructing unrelated metadata rows when a
positive conjunct already restricts its native names. These access requirements
are physical invocation arguments; the immutable source declaration stays pure.
Only direct name/string equalities qualify. In particular, SQL case-insensitive
value equality is not native identifier lookup: multiple native names may match. */








/* These physical source constructors have fixed names and one invocation's
transaction. Reuse their existing handle/list, never a filtered relational
result. Nonliteral selectors and runtime parameter rows keep their own owner. */


(define scan_source_invocation_argument? (lambda (expression)
	(if (symbol? expression) (has? (list 'session 'tx '__invocation_group_scopes) expression)
		(match expression
			((symbol quote) _datum) true
			((symbol session) key) (string? key)
			(cons head arguments)
			(and (or (not (symbol? head)) (has? (list 'list 'table_function_runtime_rows) head))
				(reduce arguments (lambda (independent value)
					(and independent (scan_source_invocation_argument? value))) true))
			_ true))))
/* Only classify immutable constructor syntax here. The native TABLE owner
still validates version, UUID, incarnation and visibility under the original Tx.
Addressed user sources use the existing lazy invocation binder, not an eager
handle definition: a source which no scan enters remains unresolved. Cache
addresses retain their original preparation ordering and are never admitted by
this new arm. Legacy string constructors keep their existing binder contract. */
(define invocation_literal_table_argument? (lambda (argument)
	(if (string? argument) true
		(match argument
			((symbol quote) address)
			(and (list? address) (equal? (count address) 4)
				(reduce address (lambda (literal field) (and literal (string? field))) true)
				(or (equal? (car address) "native-table-v1") (equal? (car address) "native-table-v2"))
				(not (equal? (substr (nth address 3) 0 1) ".")))
			_ false))))

(define invocation_scan_source? (lambda (expr)
	(match expr
		((symbol table) database database_ic name name_ic tx)
		(and (string? database) (invocation_literal_table_argument? name)
			(or (expression_equal? database_ic true) (expression_equal? database_ic false))
			(or (expression_equal? name_ic true) (expression_equal? name_ic false))
			(expression_equal? tx (physical_query_tx_symbol)))
		((symbol runtime_generated_source) database names collations rows session tx scopes)
		(and (string? database) (expression_equal? session (physical_query_session_symbol))
			(expression_equal? tx (physical_query_tx_symbol))
			(expression_equal? scopes '__invocation_group_scopes)
			(scan_source_invocation_argument? rows))
		_ false)))
/* Check all declarations of the current frame, including later bindings
visible to its closures. Nested lambdas own separate frames; their parameters
and declarations are checked before crossing each individual callback. */
(define scan_source_quote_head? (lambda (head)
	(or (expression_equal? head (quote quote)) (expression_equal? head quote))))
(define scan_source_lambda_head? (lambda (head)
	(or (expression_equal? head (quote lambda)) (expression_equal? head lambda))))
(define scan_source_free_binding? (lambda (name)
	(has? (list 'tx 'table 'runtime_generated_source 'table_function_runtime_rows '__invocation_group_scopes 'session 'once 'list 'quote 'lambda 'define '!begin) name)))
(define scan_source_match_head? (lambda (head)
	(has? (list 'match match 'match_mut match_mut) head)))
(define scan_source_match_pattern_index? (lambda (index size)
	(and (> index 0) (< index (- size 1)) (equal? (mod index 2) 1))))
(define scan_source_pattern_binds? (lambda (pattern)
	(if (symbol? pattern) (scan_source_free_binding? pattern)
		(match pattern
			(cons head tail) (reduce (if (scan_source_quote_head? head) tail pattern)
				(lambda (found item) (or found (scan_source_pattern_binds? item))) false)
			_ false))))
(define scan_source_binding_barrier? (lambda (expr)
	(match expr
		(cons head tail)
		(if (not (list? expr)) true
			(scan_source_quote_head? head) false
			(scan_source_lambda_head? head) false
			(or (has? (list 'eval eval 'parser parser 'import import 'scheme scheme 'setN setN) head)
				(and (has? (list 'define define 'set set) head)
					(not (nil? (find (queryplan_code_symbols (car tail)) scan_source_free_binding? nil))))
				(reduce expr (lambda (blocked item)
					(or blocked (scan_source_binding_barrier? item))) false)))
		_ false)))
/* A nested binder cannot shadow sibling sources. Stop only at the lexical
owner which binds a constructor input; never walk parameters or match data. */
(define scan_source_child_blocked? (lambda (expr index)
	(begin
		(define head (car expr))
		(define tail (cdr expr))
		(if (scan_source_lambda_head? head)
			(or (not (equal? index 2))
				(not (nil? (find (queryplan_code_symbols (car tail)) scan_source_free_binding? nil)))
				(scan_source_binding_barrier? (cadr tail)))
			(scan_source_match_head? head)
			(or (and (> index 0) (scan_source_match_pattern_index? (- index 1) (count tail)))
				(and (> index 1) (scan_source_match_pattern_index? (- index 2) (count tail))
					(scan_source_pattern_binds? (nth expr (- index 1)))))
			false))))
/* Track only direct-lambda inputs already proved invocation-local. The native
variadic ONCE receives original captured VALUES; provenance is never reread. */
(define scan_source_frame_declarations (lambda (expr)
	(match expr
		(cons head tail)
		(if (or (scan_source_quote_head? head) (scan_source_lambda_head? head)) '()
			(and (has? (list 'define define 'set set) head) (not (empty_list? tail)) (symbol? (car tail)))
			(cons (car tail) (merge (map (cdr tail) scan_source_frame_declarations)))
			(merge (map expr scan_source_frame_declarations)))
		_ '())))
(define scan_source_mask_bindings (lambda (environment names)
	(reduce (if (symbol? names) (list names) names)
		(lambda (scope name) (qassoc_set scope name nil)) environment)))
(define scan_source_resolve_argument (lambda (expression environment)
	(if (symbol? expression) (begin
		(define binding (qassoc_get environment expression nil))
		(if (nil? binding) expression (car binding)))
		(match expression
			(cons head tail) (if (scan_source_quote_head? head) expression
				(map expression (lambda (item) (scan_source_resolve_argument item environment))))
			_ expression))))
/* Constructor helpers may contain declared native calls, but an actual
lambda input is invariant only when its own value is a literal, a retained
invocation binding, or a literal-key session read. An arbitrary call can be
volatile even when all its operands are constant. */
(define scan_source_domain_binding (lambda (expression environment)
	(if (symbol? expression)
		(coalesceNil (qassoc_get environment expression nil)
			(if (has? (list 'session 'tx '__invocation_group_scopes) expression) (list expression) nil))
		(match expression
			((symbol quote) _datum) (list expression)
			((symbol session) key) (if (string? key) (list expression) nil)
			(cons (symbol list) arguments) (begin
				(define values (map arguments (lambda (argument) (scan_source_domain_binding argument environment))))
				(if (reduce values (lambda (valid value) (and valid (not (nil? value)))) true)
					(list (cons 'list (map values car))) nil))
			/* Do not traverse an unrelated producer program only to discover its
			head cannot prove invocation invariance. */
			(cons _head _arguments) nil
			_ (list expression)))))
/* Declarations only mask known invocation values. With no inherited or
supplied values there is nothing to shadow. The lexical barrier check still
rejects bindings of the constructor or its implicit inputs. */
(define scan_source_lambda_environment (lambda (parameters body arguments environment)
	(if (and (empty_list? environment) (empty_list? arguments)) '()
		(begin
			(define masked (scan_source_mask_bindings environment parameters))
			(define bound (if (nil? arguments) masked
				(reduce (zip parameters arguments) (lambda (scope item)
					(qassoc_set scope (car item) (scan_source_domain_binding (cadr item) environment))) masked)))
			/* Only frame declarations can mask an existing input. Nested
			callback scopes are checked independently by the lexical walk. */
			(if (or (empty_list? bound)
				(equal? (expression_call_depth body (list 'define define 'set set) 1) 0))
				bound (scan_source_mask_bindings bound (scan_source_frame_declarations body)))))))
(define scan_source_direct_lambda? (lambda (expr)
	(and (list? expr) (not (empty_list? expr)) (list? (car expr))
		(equal? (count (car expr)) 3) (scan_source_lambda_head? (car (car expr)))
		(list? (cadr (car expr))) (equal? (count (cadr (car expr))) (count (cdr expr)))
		(reduce (cadr (car expr)) (lambda (valid parameter) (and valid (symbol? parameter))) true)
		(equal? (count (merge_unique (list (cadr (car expr))))) (count (cadr (car expr)))))))
(define invocation_scan_source_recipe (lambda (expr environment)
	(if (and (list? expr) (not (empty_list? expr))
		(has? (list 'table 'runtime_generated_source) (car expr)))
		(begin
			/* Without inherited bindings the constructor already is its
			resolved form and its capture vector is empty. */
			(define closed (empty_list? environment))
			(define resolved (if closed expr (scan_source_resolve_argument expr environment)))
			(if (invocation_scan_source? resolved) (begin
				(define names (if closed '() (filter (merge_unique (list (queryplan_code_symbols expr)))
					(lambda (name) (not (nil? (qassoc_get environment name nil)))))))
				/* Keep capture positions as well as provenance: distinct earlier
				reads cannot collapse merely because their expressions match. */
				(list (serialize (list expr (map names (lambda (name) (qassoc_get environment name nil))))) expr names)) nil)) nil)))
/* Both visitors only transform calls to these constructors. Rule out
source-free subtrees before inspecting callback frames or copying code.
A positive match still needs the full lexical and lifetime proof. */
(define invocation_scan_source_heads (list 'table 'runtime_generated_source))
(define contains_scan_constructor? (lambda (expr)
	(and (list? expr) (> (expression_call_depth expr invocation_scan_source_heads 1) 0))))

/* Discover source uses and their lexical operands together. Keep the
rewriter local to this compilation so publication never has to resolve a
callback frame a second time. An absent edit retains the original subtree. */
(define apply_scan_source_edit (lambda (edit expr bindings)
	(if (nil? edit) expr ((cadr edit) bindings))))

(define scan_source_children_edit (lambda (expr edits)
	(begin
		(define uses (merge (map edits (lambda (edit) (if (nil? edit) '() (car edit))))))
		(if (empty_list? uses) nil
			(list uses (lambda (bindings)
				(mapIndex expr (lambda (index item)
					(apply_scan_source_edit (nth edits index) item bindings)))))))))

(define scan_source_lambda_edit (lambda (expr arguments environment)
	(if (or (< (count expr) 3) (not (contains_scan_constructor? (nth expr 2)))
		(scan_source_child_blocked? expr 2)) nil
		(begin
			(define body (nth expr 2))
			(define edit (plan_invocation_scan_sources body true
				(scan_source_lambda_environment (cadr expr) body arguments environment)))
			(if (nil? edit) nil (list (car edit) (lambda (bindings)
				(cons (car expr) (cons (cadr expr) (cons
					((cadr edit) bindings) (cdr (cdr (cdr expr)))))))))))))

(define plan_invocation_scan_sources (lambda (expr nested environment)
	(if (not (contains_scan_constructor? expr)) nil (begin
		(define recipe (invocation_scan_source_recipe expr environment))
		(if recipe
			(list (list (list recipe nested))
				(lambda (bindings) (begin
					(define binding (get_assoc bindings (car recipe) nil))
					(if (nil? binding) expr (cons binding (nth recipe 2))))))
			(match expr
				(cons head tail) (if (scan_source_quote_head? head) nil
					(scan_source_direct_lambda? expr)
					(begin
						(define arguments (map tail (lambda (item)
							(plan_invocation_scan_sources item nested environment))))
						(define body (scan_source_lambda_edit head tail environment))
						/* Direct arguments precede their consumer in binding order. */
						(define parts (scan_source_children_edit tail arguments))
						(if (and (nil? body) (nil? parts)) nil
							(list (merge (list (if (nil? parts) '() (car parts)) (if (nil? body) '() (car body))))
								(lambda (bindings)
									(cons (apply_scan_source_edit body head bindings)
										(apply_scan_source_edit parts tail bindings))))))
					(scan_source_lambda_head? head) (scan_source_lambda_edit expr nil environment)
					(scan_source_match_head? head)
					(scan_source_children_edit expr (mapIndex expr (lambda (index item)
						(if (scan_source_child_blocked? expr index) nil
							(plan_invocation_scan_sources item nested '())))))
					(scan_source_children_edit expr (map expr (lambda (item)
						(plan_invocation_scan_sources item nested environment)))))
				_ nil))))))

(define scan_source_record_use (lambda (entries occurrence) (begin
	(define recipe (car occurrence))
	(define key (car recipe))
	(define prior (get_assoc entries key nil))
	(set_assoc entries key (list (cadr recipe) (nth recipe 2)
		(+ 1 (if (nil? prior) 0 (nth prior 2)))
		(or (cadr occurrence) (if (nil? prior) false (nth prior 3))))))))

(define bind_invocation_scan_sources (lambda (plan)
	(if (or (not (contains_scan_constructor? plan)) (scan_source_binding_barrier? plan)) plan (begin
		(define edit (plan_invocation_scan_sources plan false '()))
		(define entries (filter (extract_assoc
			(reduce (if (nil? edit) '() (car edit)) scan_source_record_use '())
			(lambda (key entry) (if (or (> (nth entry 2) 1) (nth entry 3))
				(list key (car entry) (cadr entry)) nil))) (lambda (entry) (not (nil? entry)))))
		(if (empty_list? entries) plan (begin
			(define allocation (reduce entries (lambda (state entry) (begin
				(define helper (queryplan_callable_parameter (nth state 1) 0))
				(list (set_assoc (car state) (car entry) helper)
					(cons helper (nth state 1))
					(append (nth state 2) (list 'define helper
						(list 'once (list 'lambda (nth entry 2) (cadr entry))))))))
				(list '() (queryplan_code_symbols plan) '())))
			/* Every helper remains lazy and belongs to this query invocation. */
			(cons '!begin (append (nth allocation 2)
				((cadr edit) (car allocation))))))))))
/* Metadata row construction consumes the scan's necessary source predicate.
Keep relation identity/cache dependency expressions separate: selectors are
invocation arguments and never replace the residual filter or join keys. */
(define source_scan_table_expr (lambda (src _condition)
	(source_table_expr src)))

(define source_table_expr_using (lambda (stages src condition)
	(begin
		(define table_expr (source_scan_table_expr src condition))
		(define group_cache_stage (stage_for_group_cache_source stages src))
		/* Eager preparation removes executable stages but retains their metadata so
		physical lowering can still prove group-key uniqueness and cardinality. */
		(if (or (nil? group_cache_stage)
			(qassoc_get (gs_facts group_cache_stage) (quote eager_prepared) false))
			table_expr
			(list (quote !begin)
				(stage_prepare_call_expr group_cache_stage)
				table_expr)))))

(define stage_prepare_key (lambda (stage)
	(concat "__prepare_stage_" (fnv_hash (gs_id stage)))))

(define stage_prepare_call_expr (lambda (stage)
	(list (quote apply)
		(list (physical_query_session_symbol) (stage_prepare_key stage))
		(quoted_runtime_list '()))))

(define lazy_stage_prepare_binding (lambda (dependency_graph stage stage_catalog)
	(begin
		(define dependencies (stage_dependency_closure_using_graph dependency_graph stage))
		/* Caller-bound probes are prepared inside their consuming row scope.
		Their descriptors remain in the catalog for binding, but cannot name
		a shared unbound once-call before that scope exists. */
		(define direct_dependencies (filter
			(coalesceNil (get_assoc dependency_graph (logical_stage_key stage)) '())
			(lambda (dependency) (not (scalar_probe_requires_caller_binding? dependency)))))
		(list
			(physical_query_session_symbol)
			(stage_prepare_key stage)
			(list (quote once)
				(list (quote lambda)
					'()
					(list (quote !begin)
						/* No dependencies is a literal no-op, not an executable empty block. */
						(if (empty_list? direct_dependencies) nil
							(cons (quote !begin) (map direct_dependencies stage_prepare_call_expr)))
						(lower_stage_prepare_using dependencies stage_catalog stage true)
						true)))))))

(define lazy_stage_prepare_bindings (lambda (stages selected)
	(if (empty_list? selected) '()
		(begin
			(define dependency_graph (stage_dependency_graph stages))
			(define roots (collect_stage_prepares stages selected))
			(define root_keys (map roots logical_stage_key))
			/* A retained root still needs its own producer and closure validation.
			Only nested callback descriptors leave shared unbound preparation. */
			(define lazy_stages (filter (stage_dependency_closure_many_using_graph
				dependency_graph roots)
				(lambda (stage) (or (contains? root_keys (logical_stage_key stage))
					(not (scalar_probe_requires_caller_binding? stage))))))
			(define groups (reduce lazy_stages (lambda (groups stage)
				(if (invocation_group_stage? stages stage)
					(list (cons stage (car groups)) (cadr groups))
					(list (car groups) (cons stage (cadr groups))))) (list '() '())))
			(define invocation (reverse (car groups)))
			(merge (list
				(lower_unique_stage_prepares_with_graph dependency_graph stages invocation)
				(map invocation prepared_stage_binding)
				(map (reverse (cadr groups)) (lambda (stage)
					(lazy_stage_prepare_binding dependency_graph stage stages)))))))))

(define prepared_stage_binding (lambda (stage)
	(list
		(physical_query_session_symbol)
		(stage_prepare_key stage)
		(list (quote once) (list (quote lambda) '() true)))))

(define prepared_stage_bindings (lambda (stages)
	(map (collect_stage_prepares (group_stages_lowering_catalog stages) stages) prepared_stage_binding)))

(define query_block_has_aggregates? (lambda (block)
	(not (empty_list? (stage_aggregates_for_fields (qb_fields block))))))

/* SQL permits columns functionally dependent on a grouped primary key. Expand
qualified stars before group lowering and carry the selected source columns as
keys when that source's complete primary key is already grouped. Adding those
columns cannot change group cardinality because the primary key is unique. */
(define fields_request_star_for_source? (lambda (fields src)
	(reduce (coalesceNil fields '()) (lambda (requested title_or_expr)
		(if requested
			true
			(if (string? title_or_expr)
				false
				(star_expr_matches_source? title_or_expr src)))) false)))

(define source_primary_key_grouped? (lambda (block src)
	(begin
		(define primary_key (source_primary_key_columns src))
		(define default_alias (source_alias (car (qb_sources block))))
		(define grouped (map (coalesceNil (qb_group block) '()) (lambda (expr)
			(canonical_column_expr_for_alias default_alias expr))))
		(and (not (empty_list? primary_key))
			(reduce primary_key (lambda (complete col)
				(and complete (contains? grouped
					(canonical_column_expr_for_alias default_alias
						(list (quote get_column) (source_alias src) false col false))))) true)))))

(define functional_dependency_star_group_keys (lambda (block)
	(merge (map (qb_sources block) (lambda (src)
		(if (and (fields_request_star_for_source? (qb_fields block) src)
			(source_primary_key_grouped? block src))
			(map (binding_source_columns src) (lambda (col)
				(list (quote get_column) (source_alias src) false col false)))
			'()))))))

(define expand_grouped_query_block (lambda (block)
	(begin
		(define dependency_keys (functional_dependency_star_group_keys block))
		(if (empty_list? dependency_keys)
			block
			(make_query_block
				(qb_schema block)
				(qb_sources block)
				(expand_query_block_fields (qb_sources block) (qb_fields block) '())
				(qb_where block)
				(merge_unique (list (qb_group block) dependency_keys))
				(qb_having block)
				(qb_order block)
				(qb_limit block)
				(qb_offset block)
				(qb_hidden block)
				(qb_stages block)
				(qb_facts block))))))

(define query_limit_active? (lambda (offset_value limit_value)
	(or (and (not (nil? offset_value)) (not (equal? offset_value 0)))
		(and (not (nil? limit_value)) (not (equal? limit_value -1))))))

(define physical_expr_refs_any_alias? (lambda (sources default_alias aliases expr)
	(reduce (coalesceNil aliases '()) (lambda (found alias)
		(or found (not (empty_list?
			(extract_columns_for_join_alias sources default_alias alias expr))))) false)))

(define downstream_sources_preserve_driver_rows? (lambda (sources default_alias final_condition stages)
	(begin
		(define rest_sources (cdr sources))
		/* A driver membership marker embeds its complete logical stage as data.
		Those internal aliases are not downstream row predicates: the marker is
		lowered and evaluated on the driver itself before its native LIMIT. */
		(define driver_membership (driver_membership_for_source (car sources) final_condition))
		(define downstream_condition (strip_driver_membership_for_source
			(car sources) final_condition driver_membership))
		(and
			(reduce rest_sources (lambda (ok src) (and ok (source_outer? src))) true)
			/* A 0:1 nullable lookup preserves cardinality by itself, but a WHERE
			predicate reading its value can still reject the driver row. Only pure
			projection lookups may stay behind the native driver LIMIT. */
			(and (not (physical_expr_refs_any_alias?
				sources default_alias (source_aliases rest_sources) downstream_condition))
				(ordered_join_sources_are_unique_lookups_acc
					sources default_alias stages final_condition (list (car sources)) rest_sources nil false '() '()))))))

(define source_alias_in_sources? (lambda (alias sources)
	(reduce (coalesceNil sources '()) (lambda (found src)
		(or found (equal? alias (source_alias src))))
		false)))

(define symbol_expr? (lambda (expr)
	(equal? expr (symbol (string expr)))))

(define join_outer_symbol? (lambda (sources current_alias expr)
	(if (not (symbol_expr? expr))
		false
		(match (string expr)
			(concat alias "." _col)
			(and
				(not (equal? alias current_alias))
				(source_alias_in_sources? alias sources))
			_ false))))

(define mark_outer_join_symbols (lambda (sources current_alias expr)
	(if (join_outer_symbol? sources current_alias expr)
		(list (quote outer) 1 expr)
		(match expr
			((symbol quote) _value) expr
			((symbol lambda) _params _body) expr
			((symbol lambda) _params _body _numvars) expr
			(cons head tail) (cons head (map tail (lambda (item)
				(mark_outer_join_symbols sources current_alias item))))
			_ expr))))

(define late_projection_sources_preserve_rows_acc (lambda (stages sources remaining prelimit_sources default_alias final_condition bound_sources)
	(match (coalesceNil remaining '())
		(cons src rest) (if (source_alias_in_sources? (source_alias src) prelimit_sources)
			(late_projection_sources_preserve_rows_acc stages sources rest prelimit_sources default_alias final_condition
				(cons src bound_sources))
			(if (and (source_outer? src)
				(source_is_unique_lookup_from_sources? sources default_alias bound_sources src stages final_condition nil false '()))
				(late_projection_sources_preserve_rows_acc stages sources rest prelimit_sources default_alias final_condition
					(cons src bound_sources))
				false))
		_ true)))

(define late_projection_sources_preserve_rows? (lambda (stages sources prelimit_sources default_alias final_condition)
	(late_projection_sources_preserve_rows_acc
		stages sources sources prelimit_sources default_alias final_condition '())))

/* Key uniqueness may be established through several mandatory equalities,
not only a direct edge to an already bound relation. Restrict this proof to
exact integral SQL columns: coercing text/approximate comparisons do not form
transitive equality classes. Optional ON terms cannot constrain preserved rows.
The graph is compile-local; inferred terms are consumed only by cardinality
admission, while the chosen logical tree and executable predicates stay intact. */
(define mutation_equality_lookup_proof (lambda (sources default_alias stages condition planning_session scope_facts) (begin
	/* Retained operand scopes can make an apparently INNER leaf optional.
	The complete bound QB owns those barriers; no cross-boundary inference. */
	(define scoped (not (and
		(empty_list? (qassoc_get scope_facts 'full_join_scopes '()))
		(empty_list? (qassoc_get scope_facts 'nullable_join_scopes '()))
		(empty_list? (qassoc_get scope_facts 'join_operand_scopes '())))))
	(define optional_terms (merge (map (filter sources source_outer?) (lambda (source)
		(split_and_terms (source_join_expr source))))))
	(define optional_index (make_structural_index optional_terms (list condition)))
	(define edges (filter (map (if scoped '() (split_and_terms condition)) (lambda (term) (begin
		(define pair (equality_term_operands term))
		(if (or (not (nil? (optional_index term))) (nil? pair)) nil
			(if (and (simple_column_expr? (car pair)) (simple_column_expr? (cadr pair))) (begin
				(define left_source (source_for_alias sources default_alias (nth (car pair) 1) (nth (car pair) 2)))
				(define right_source (source_for_alias sources default_alias (nth (cadr pair) 1) (nth (cadr pair) 2)))
				(if (and left_source right_source (not (source_outer? left_source)) (not (source_outer? right_source))) (begin
					(define infos (map pair (lambda (value) (mutation_native_probe_info sources stages value planning_session))))
					(if (reduce infos (lambda (exact info) (and exact (not (nil? info))
						(mutation_integral_type? (sql_info_type info)))) true)
						(map pair (lambda (value) (canonical_column_expr_for_alias default_alias value))) nil)) nil)) nil)))))
		(lambda (pair) (not (nil? pair)))))
	(if (empty_list? edges) nil (begin
		(define adjacency (make_structural_catalog 'ast))
		(define vertices (reverse (reduce edges (lambda (vertices pair) (begin
			(define left (car pair))
			(define right (cadr pair))
			(define fresh (filter pair (lambda (value) (nil? (adjacency value)))))
			(adjacency left (cons right (coalesceNil (adjacency left) '())))
			(adjacency right (cons left (coalesceNil (adjacency right) '())))
			(reduce fresh (lambda (result value) (cons value result)) vertices))) '())))
		(define components (make_structural_catalog 'ast))
		(define visit (lambda (value root) (if (nil? (components value)) (begin
			(components value root)
			(map (adjacency value) (lambda (next) (visit next root))) true) true)))
		(map vertices (lambda (value) (visit value value)))
		(define component (components))
		(lambda (bound_sources) (begin
			(define bound_aliases (source_aliases bound_sources))
			(define representatives (make_structural_catalog 'ast))
			(map vertices (lambda (value) (if (contains? bound_aliases (expr_source_alias value))
				(representatives (component value) value) nil)))
			(filter (map vertices (lambda (value) (begin
				(define representative (representatives (component value)))
				(if (or (nil? representative) (expression_equal? value representative)) nil
					(list 'equal?? value representative))))) (lambda (term) (not (nil? term)))))))))))

(define ordered_join_sources_are_unique_lookups_acc (lambda (sources default_alias stages condition bound_sources remaining_sources planning_session membership_equivalent comparison_contracts scope_facts) (begin
	(define propagate (if membership_equivalent
		(mutation_equality_lookup_proof sources default_alias stages condition planning_session scope_facts) nil))
	(define advance (lambda (bound remaining)
		(if (empty_list? remaining) true (begin
			(define proof_condition (if (nil? propagate) condition
				(combine_where_terms (propagate bound) condition)))
			/* This is a dependency proof, independent of physical scan order. */
			(define source (if membership_equivalent
				(find remaining (lambda (candidate)
					/* A closed derived LIMIT 1 bounds the complete relation, not
					just a partition. No key comparison can multiply its one row. */
					(or (and (single_row_derived_supported? (source_relation candidate))
						(not (source_lateral? candidate))
						(empty_list? (logical_relation_free_column_refs (source_relation candidate))))
						(source_is_unique_lookup_from_sources? sources default_alias bound candidate stages proof_condition
							planning_session true comparison_contracts))) nil) (car remaining)))
			(and (not (nil? source))
				(or membership_equivalent (source_is_unique_lookup_from_sources? sources default_alias bound source stages
					proof_condition planning_session false comparison_contracts))
				(advance (cons source bound) (filter remaining (lambda (candidate) (not (equal? candidate source))))))))))
	(advance bound_sources remaining_sources))))

(define downstream_sources_at_most_one_driver_row? (lambda (sources default_alias final_condition stages)
	(if (empty_list? sources)
		true
		(ordered_join_sources_are_unique_lookups_acc
			sources default_alias stages final_condition (list (car sources)) (cdr sources) nil false '() '()))))

(define driver_limit_cannot_brake? (lambda (sources default_alias final_condition offset_value limit_value stages planning_session)
	(begin
		(define compile_offset (planner_literal_value offset_value planning_session))
		(define compile_limit (planner_literal_value limit_value planning_session))
		/* Row-count statistics are estimates, not upper bounds, and may lag
		concurrent inserts. They can rank plans but cannot prove that LIMIT covers
		the complete driver. A unique point predicate is the available structural
		upper bound; every wider scan must let the completed-row consumer own the
		window. */
		(define rows (if (and (not (empty_list? sources))
			(source_unique_point_condition? (car sources) final_condition)) 1 nil))
		(and (or (nil? compile_offset) (equal? compile_offset 0))
			(and (number? compile_limit)
				(and (>= compile_limit 0)
					(and (number? rows)
						(and (<= rows compile_limit)
							(downstream_sources_at_most_one_driver_row?
								sources default_alias final_condition stages)))))))))

(define ordered_join_limit_requires_complete_rows? (lambda (sources default_alias final_condition offset_value limit_value stages planning_session)
	(and
		(query_limit_active? offset_value limit_value)
		/* A complete query/UNION producer has no native scan window. Its rows
		must reach the existing completed-row window even without a later join. */
		(or (and (not (empty_list? sources))
			(or (query_block? (source_relation (car sources)))
				(union_block? (source_relation (car sources)))))
			(and (not (driver_limit_cannot_brake?
				sources default_alias final_condition offset_value limit_value stages planning_session))
				(and (not (empty_list? (cdr sources)))
					(not (downstream_sources_preserve_driver_rows? sources default_alias final_condition stages))))))))

(define driver_memberships_for_source (lambda (src expr)
	(begin
		(define marker (driver_membership_probe_term expr))
		(if (not (nil? marker))
			(begin
				(define probe_col (direct_column_name_for_alias src (nth marker 1)))
				(if (nil? probe_col)
					'()
					(list (list (nth marker 0) (nth marker 1) probe_col expr))))
			(match expr
				(cons _head tail) (merge_unique (map tail (lambda (item)
					(driver_memberships_for_source src item))))
				_ '())))))

/* A scan may contain several branch-local membership predicates. Each RecSet is
bound once, but every marker remains at its original AND/OR position and calls
the shared $recset_contains row callback with its own RecSet argument. Do not
collapse guarded alternatives into one driver RecSet: that would discard rows
accepted by non-membership branches. The storage analyzer may use a RecSet as a
scan boundary only when the complete predicate implies it. */

(define membership_recset_var (lambda (src membership)
	(symbol (concat "__membership_recset_" (stable_structural_hash (list
		(source_schema src)
		(source_relation src)
		(gs_id (nth membership 0))
		(nth membership 1)
		(nth membership 2)) true)))))

(define replace_driver_membership_markers (lambda (src expr memberships)
	(begin
		/* Match the marker structurally, but never recurse into its embedded
		group-stage. A stage is IR data containing booleans and expressions of its
		own; treating that payload as part of the surrounding predicate would
		corrupt stage facts while replacing a row-level membership marker. */
		(define marker (driver_membership_probe_term expr))
		(define membership (if (nil? marker)
			nil
			(reduce memberships (lambda (found item)
				(if (not (nil? found))
					found
					(if (and (equal? (gs_id (nth marker 0)) (gs_id (nth item 0)))
						(equal? (nth marker 1) (nth item 1)))
						item
						nil))) nil)))
		(if (not (nil? membership))
			(recset_contains_call_expr (membership_recset_var src membership))
			(if (not (nil? marker))
				expr
				(match expr
					(cons head tail) (cons head (map tail (lambda (item)
						(replace_driver_membership_markers src item memberships))))
					_ expr))))))

(define membership_recset_bindings_using (lambda (src memberships consumer driver_rows_override allow_ordered_batch)
	(filter (map memberships (lambda (membership)
		(begin
			(define expr (recset_project_join_expr_for_membership_using
				src membership consumer driver_rows_override allow_ordered_batch))
			(if (nil? expr) nil (list membership (membership_recset_var src membership) expr)))))
		(lambda (binding) (not (nil? binding))))))

(define membership_recset_bindings (lambda (src memberships)
	(membership_recset_bindings_using src memberships nil nil false)))

(define wrap_membership_recset_bindings (lambda (bindings body)
	(if (empty_list? bindings)
		body
		/* The projections are independent. Bind them in one application instead
		of emitting a depth-proportional lambda tower; this keeps compilation and
		generated-plan size linear with a small constant for large OR clouds. */
		(cons
			(list (quote lambda)
				(map bindings (lambda (binding) (nth binding 1)))
				body)
			(map bindings (lambda (binding) (nth binding 2)))))))

(define expr_contains_driver_membership? (lambda (expr)
	(if (not (nil? (driver_membership_probe_term expr)))
		true
		(match expr
			(cons _head tail) (reduce tail (lambda (found item)
				(or found (expr_contains_driver_membership? item))) false)
			_ false))))

(define membership_guard_or_expr (lambda (expr)
	(if (not (nil? (driver_membership_probe_term expr)))
		nil
		(match expr
			(cons head tail)
			(if (or (equal? head (quote or)) (equal? head (symbol "or")))
				(if (reduce tail (lambda (found item)
					(or found (expr_contains_driver_membership? item))) false)
					expr
					(reduce tail (lambda (found item)
						(if (not (nil? found)) found (membership_guard_or_expr item))) nil))
				(reduce tail (lambda (found item)
					(if (not (nil? found)) found (membership_guard_or_expr item))) nil))
			_ nil))))

(define membership_binding_for_marker (lambda (bindings marker)
	(reduce bindings (lambda (found binding)
		(if (not (nil? found))
			found
			(begin
				(define membership (nth binding 0))
				(if (and (equal? (gs_id (nth marker 0)) (gs_id (nth membership 0)))
					(equal? (nth marker 1) (nth membership 1)))
					binding
					nil)))) nil)))

/* Build an exact RecSet formula only when every membership marker in the
predicate is a top-level AND term and at least one is a two-valued NOT EXISTS.
This lets NOT EXISTS drive a complement and EXISTS ... AND NOT EXISTS drive a
difference, while guarded OR branches keep the established residual-filter
path. */
(define driver_membership_recset_formula (lambda (src condition bindings)
	(begin
		(define terms (driver_membership_formula_terms_for_source src condition))
		(define has_negative (reduce terms (lambda (found term)
			(or found (nth term 4))) false))
		(define term_bindings (map terms (lambda (term)
			(membership_binding_for_marker bindings (list (nth term 0) (nth term 1))))))
		(if (or (not has_negative)
			(or (not (equal? (count terms) (count bindings)))
				(reduce term_bindings (lambda (missing binding)
					(or missing (nil? binding))) false)))
			nil
			(begin
				(define positive_exprs (merge (map (produceN (count terms)) (lambda (i)
					(if (nth (nth terms i) 4) '() (list (nth (nth term_bindings i) 2)))))))
				(define negative_exprs (merge (map (produceN (count terms)) (lambda (i)
					(if (nth (nth terms i) 4) (list (nth (nth term_bindings i) 2)) '())))))
				(define negative_union (if (single_source? negative_exprs)
					(car negative_exprs)
					(list (quote recset_union)
						(physical_query_tx_symbol)
						(cons (quote list) negative_exprs))))
				(define formula (if (empty_list? positive_exprs)
					(list (quote recset_not) (physical_query_tx_symbol) negative_union)
					(begin
						(define positive_intersection (if (single_source? positive_exprs)
							(car positive_exprs)
							(list (quote recset_intersect)
								(physical_query_tx_symbol)
								(cons (quote list) positive_exprs))))
						(list (quote recset_difference)
							(physical_query_tx_symbol)
							(cons (quote list) (cons positive_intersection negative_exprs))))))
				(list terms formula negative_exprs positive_exprs))))))

(define membership_keyset_descriptor (lambda (membership)
	(begin
		(define stage (nth membership 0))
		(define input (gs_input stage))
		(define input_src (if (query_block? input)
			(if (single_source? (qb_sources input)) (car (qb_sources input)) nil)
			input))
		(define keys (gs_keys stage))
		(define condition (if (query_block? input)
			(combine_where (qb_where input) (source_join_expr input_src))
			(coalesceNil (qassoc_get (gs_facts stage) (quote condition) true) true)))
		(define source_col (if (or (nil? input_src) (empty_list? keys))
			nil
			(direct_column_name_for_alias input_src (car keys))))
		/* A one-column key index or forward/reverse batch projection can consume
		only a complete one-key domain. Additional decorrelated lookup keys still
		constrain membership; reading car(keys) would silently drop them. Composite
		domains retain the ordinary exact probe/cache projection alternatives. */
		(if (or (not (equal? (count keys) 1))
			(or (nil? source_col) (not (source_is_base_table? input_src))))
			nil
			(list input_src source_col condition)))))

(define membership_keysets_supported? (lambda (memberships)
	(begin
		(define descriptors (map memberships membership_keyset_descriptor))
		(define supported (and (not (empty_list? descriptors))
			(not (reduce descriptors (lambda (missing descriptor)
				(or missing (nil? descriptor))) false))))
		(if (not supported)
			false
			(begin
				(define first_descriptor (car descriptors))
				(reduce (cdr descriptors) (lambda (same descriptor)
					(and same
						(and (equal? (source_table_expr (nth descriptor 0))
							(source_table_expr (nth first_descriptor 0)))
							(equal? (nth descriptor 1) (nth first_descriptor 1))))) true))))))

/* Computed membership keys are already stored canonically as k0 in the group
cache. Probing that keytable is cheaper than first copying its rows into a
query-local RecSet index. This selected carrier prepares its cache once before
returning the closure; the closure then performs only the indexed presence
lookup for each ordered driver candidate. */
(define membership_cache_key_probe_expr (lambda (stage)
	(begin
		(define probe_var (symbol "__membership_probe"))
		(define key_name "k0")
		(define value_col (group_stage_aggregate_column stage (car (gs_aggregates stage))))
		(define filtercols (list key_name value_col))
		(prepared_group_cache_expr stage
			(list (quote lambda) (list probe_var)
				(compile_scan_plan (quote scan_exists)
					(physical_query_tx_symbol)
					(group_stage_table_expr (group_stage_lowering_catalog stage) stage)
					(cons (quote list) filtercols)
					(list (quote lambda) (map filtercols symbol)
						(list (quote and)
							(list (quote equal??) (symbol key_name)
								(list (quote outer) 1 probe_var))
							(stage_recset_value_filter_term stage value_col)))))))))

(define membership_keyset_parts (lambda (membership)
	(begin
		(define descriptor (membership_keyset_descriptor membership))
		(if (nil? descriptor)
			(begin
				(define stage (nth membership 0))
				(define input (gs_input stage))
				(if (not (union_block? input))
					(if (and (group_stage? stage)
						(equal? (count (gs_keys stage)) 1))
						(begin
							(list
								(group_stage_table_expr (group_stage_lowering_catalog stage) stage)
								"k0"
								(membership_cache_key_probe_expr stage)
								(quote group_cache_probe)))
						nil)
					(begin
						(define carriers (union_candidate_carriers input))
						(if (nil? carriers) nil (candidate_recset_union_parts carriers)))))
			(begin
				(define input_src (nth descriptor 0))
				(define source_col (nth descriptor 1))
				(define condition (nth descriptor 2))
				(define alias (source_alias input_src))
				(define filtercols (extract_columns_for_alias input_src condition))
				(list
					(source_scan_table_expr input_src condition)
					source_col
					(compile_scan_plan (quote scan_recset)
						(physical_query_tx_symbol)
						(source_scan_table_expr input_src condition)
						(cons (quote list) filtercols)
						(list (quote lambda)
							(map filtercols (lambda (col) (symbol (concat alias "." col))))
							(lower_column_expr_for_alias input_src condition))
						(quoted_runtime_list (list source_col)))))))))

(define membership_keyset_bindings (lambda (memberships)
	(begin
		(define parts (map memberships membership_keyset_parts))
		(define supported (and (not (empty_list? parts))
			(not (reduce parts (lambda (missing item) (or missing (nil? item))) false))))
		(define compatible (and supported
			(reduce (cdr parts) (lambda (same item)
				(and same
					(and (equal? (nth item 0) (nth (car parts) 0))
						(equal? (nth item 1) (nth (car parts) 1))))) true)))
		(if (not supported)
			'()
			(if (not compatible)
				(merge (map memberships (lambda (membership)
					(membership_keyset_bindings (list membership)))))
				(begin
					(define keyset_var (symbol (concat "__membership_keyset_"
						(stable_structural_hash (map memberships (lambda (membership)
							(gs_id (nth membership 0)))) true))))
					(define group_cache_probe (and (single_source? parts)
						(equal? (count (car parts)) 4)))
					(define candidate_recsets (map parts (lambda (item) (nth item 2))))
					(define candidate_recset (if (single_source? candidate_recsets)
						(car candidate_recsets)
						(list (quote recset_union)
							(physical_query_tx_symbol)
							(cons (quote list) candidate_recsets))))
					(define keyset_expr (if group_cache_probe
						(nth (car parts) 2)
						(list (quote recset_key_index)
							(physical_query_tx_symbol)
							candidate_recset
							(quoted_runtime_list (list (nth (car parts) 1))) "join")))
					(map memberships (lambda (membership)
						(list membership keyset_var keyset_expr)))))))))

(define unique_membership_keyset_bindings (lambda (bindings)
	(reduce bindings (lambda (unique binding)
		(if (reduce unique (lambda (found existing)
			(or found (equal? (nth existing 1) (nth binding 1)))) false)
			unique
			(cons binding unique))) '())))

(define wrap_membership_keyset_bindings (lambda (bindings body)
	(if (empty_list? bindings)
		body
		(begin
			(define unique (reverse (unique_membership_keyset_bindings bindings)))
			(cons
				(list (quote lambda) (map unique (lambda (binding) (nth binding 1))) body)
				(map unique (lambda (binding) (nth binding 2))))))))

(define replace_driver_membership_keyset_markers (lambda (expr bindings)
	(begin
		(define marker (driver_membership_probe_term expr))
		(define binding (if (nil? marker) nil (membership_binding_for_marker bindings marker)))
		(if (not (nil? binding))
			(list (nth binding 1) (nth marker 1))
			(if (not (nil? marker))
				expr
				(match expr
					(cons head tail) (cons head (map tail (lambda (item)
						(replace_driver_membership_keyset_markers item bindings))))
					_ expr))))))

/* An OR branch has no independent LIMIT: rejected driver rows can span the
whole relation. Cost each executable projection at that consumer scope. */
(define membership_or_recset_bindings (lambda (src condition planning_session planning_tx)
	(if (nil? (membership_guard_or_expr condition)) '()
		(filter (map (driver_memberships_for_source src condition) (lambda (item)
			(begin
				(define choice (recset_project_join_plan_for_membership_using src item
					(quote filter) nil false false nil 0 0 true
					(quote or_driver) planning_session planning_tx))
				(if (and (not (nil? choice)) (equal? (car choice) "candidate_keyset"))
					(list item (membership_recset_var src item) (cadr choice)) nil))))
			(lambda (binding) (not (nil? binding)))))))

(define membership_branch_candidate_recset (lambda (src source_table branch bindings)
	(begin
		(define marker (driver_membership_probe_term branch))
		(if (not (nil? marker))
			(begin
				(define binding (membership_binding_for_marker bindings marker))
				(if (nil? binding) nil (nth binding 1)))
			(if (not (expr_contains_driver_membership? branch))
				(if (not (expr_only_refs_alias? (source_alias src) (source_alias src) branch)) nil
					(begin
						(define cols (extract_columns_for_alias src branch))
						/* A branch without driver columns cannot discriminate rows.
						Keep it in the residual instead of materializing an all-or-none
						set. OR needs every candidate, AND can still use the others. */
						(if (empty_list? cols) nil
							(compile_scan_plan (quote scan_recset)
								(physical_query_tx_symbol) source_table (cons (quote list) cols)
								(list (quote lambda)
									(map cols (lambda (col) (scan_callback_symbol_for_alias (source_alias src) col)))
									(lower_column_expr_for_alias src branch))))))
				(match branch
					(cons head terms) (if (or (equal? head (quote and)) (equal? head (quote or)))
						(begin
							(define candidates (map terms (lambda (term)
								(membership_branch_candidate_recset src source_table term bindings))))
							(define available (filter candidates (lambda (candidate) (not (nil? candidate)))))
							(if (or (empty_list? available)
								(and (equal? head (quote or)) (not (equal? (count candidates) (count available)))))
								nil
								(boolean_recset_combine (if (equal? head (quote or)) (quote recset_union) (quote recset_intersect)) available)))
						nil)
					_ nil))))))

/* When every OR alternative has a target-table candidate RecSet, the general
truth-set law T_R(p OR q) = T_R(p) union T_R(q) provides a safe scan boundary.
Membership alternatives contribute projected supersets and ordinary
alternatives contribute filtered base RecSets. Because some inputs may be
candidate supersets rather than exact truth sets, the unchanged full predicate
still runs on the union and enforces branch-local guards. Keep this code phrased
in terms of boolean RecSet formulas: future optimizers can add intersection,
factoring, or other proven set transformations without adding SQL-shape cases. */
(define membership_or_candidate_recset (lambda (src source_table condition bindings)
	(begin
		(define or_expr (membership_guard_or_expr condition))
		(if (nil? or_expr)
			nil
			(begin
				(define candidates (map (cdr or_expr) (lambda (branch)
					(membership_branch_candidate_recset src source_table branch bindings))))
				(if (reduce candidates (lambda (missing candidate)
					(or missing (nil? candidate))) false)
					nil
					(list (quote recset_union)
						(physical_query_tx_symbol)
						(cons (quote list) candidates))))))))

(define ordered_batch_membership_terms (lambda (src condition)
	(filter (map (split_and_terms (coalesceNil condition true)) (lambda (term)
		(begin
			(define marker (driver_membership_probe_term term))
			(if (nil? marker)
				nil
				(begin
					(define target_col (direct_column_name_for_alias src (nth marker 1)))
					(if (nil? target_col)
						nil
						(list (nth marker 0) (nth marker 1) target_col term)))))))
		(lambda (membership) (not (nil? membership))))))

(define scan_input_recset_for_condition (lambda (sources default_alias src input condition probe_work_rows)
	(if (equal? condition true)
		input
		(begin
			(define cols (extract_columns_for_alias src condition))
			(compile_scan_plan (quote scan_recset)
				(physical_query_tx_symbol)
				input
				(cons (quote list) cols)
				(list (quote lambda)
					(map cols (lambda (col)
						(scan_callback_symbol_for_alias (source_alias src) col)))
					(lower_column_expr_for_join_truth_context
						sources default_alias condition probe_work_rows)))))))

/* Estimate the rows which reach the residual predicate from the exact same
membership facts used to choose the outer carrier. The residual lowerer can
therefore choose RecSet, keytable, or direct probes for the smaller batch just
as it would for an ordinary scan input. */
(define batch_membership_survivor_rows (lambda (memberships probe_work_rows planning_session)
	(reduce memberships (lambda (rows membership)
		(if (not (number? (planner_literal_value rows planning_session)))
			rows
			(begin
				(define stage (nth membership 0))
				(define facts (merge (list
					/* qassoc_get takes the first match in concatenated pair lists.
					Stage statistics therefore precede the late-consumer fallback. */
					(gs_facts stage)
					(membership_candidate_work_facts stage planning_session))))
				(define candidate_input_rows (coalesceNil
					(qassoc_get facts (quote membership_candidate_input_rows) nil)
					(planner_stage_input_rows (gs_input stage))))
				(define candidate_rows (qassoc_get facts
					(quote membership_candidate_estimated_rows) candidate_input_rows))
				(if (or (not (number? candidate_input_rows))
					(not (number? candidate_rows)))
					rows
					(begin
						/* For an ordered LIMIT, rows is the requested survivor count,
						not the number of driver rows visited. Use the same adaptive
						visit estimate as ordered_batch_accept_cost before applying the
						candidate density. Otherwise a 10%-dense candidate for LIMIT 72
						would incorrectly lower the residual as seven probes even though
						the batch expands to roughly 720 driver rows and 72 survivors. */
						(define visited_rows (membership_expected_driver_rows_visited
							candidate_input_rows candidate_rows
							(planner_literal_value rows planning_session) facts))
						(* visited_rows
							(membership_candidate_density
								candidate_input_rows candidate_rows facts)))))))
		probe_work_rows)))

/* Compile one exact predicate pipeline over an arbitrary RecSet input. The
ordered_batch_accept alternative specifically represents candidate-first
execution; the separately costed prefiltered_candidate_keyset alternative owns
driver-predicate-first execution. Keeping those alternatives distinct makes
the emitted work agree with the cost comparison. All residual conditions then
re-enter the ordinary expression lowerer with the candidate-reduced row count,
so complex ACL trees receive the same per-node physical choices as any scan. */
(define ordered_batch_filter_expr (lambda (sources default_alias src condition memberships required_recsets probe_work_rows acceptance_cols acceptance_probe planning_session)
	(begin
		(define input_batch (symbol "__ordered_input_batch"))
		(define residual (reduce memberships (lambda (remaining membership)
			(strip_driver_membership_for_source src remaining membership)) condition))
		(define membership_batch (symbol "__ordered_membership_batch"))
		(define late_batch (symbol "__ordered_late_batch"))
		(define membership_exprs (map memberships (lambda (membership)
			(batch_membership_expr src membership input_batch false))))
		(if (reduce membership_exprs (lambda (unsupported expr)
			(or unsupported (nil? expr))) false)
			nil
			(begin
				/* Exact carriers selected for independent conjuncts are part of the
				batch input, not row callbacks. Intersecting them here preserves the same
				AND semantics as the ordinary scan while retaining ordered braking. */
				(define batch_inputs (merge (list
					(list input_batch)
					required_recsets
					membership_exprs)))
				(define membership_expr (if (equal? (count batch_inputs) 1)
					input_batch
					(list (quote recset_intersect)
						(physical_query_tx_symbol)
						(cons (quote list) batch_inputs))))
				(define residual_probe_work_rows
					(batch_membership_survivor_rows memberships probe_work_rows planning_session))
				(planner_record_physical_decision (list
					(list "decision" "batch_predicate_lowering")
					(list "chosen" "candidate_then_residual")
					(list "reason" "selected_ordered_batch_carrier_cost")
					(list "inputs" (list
						(list "input_rows" (planner_literal_value probe_work_rows planning_session))
						(list "residual_probe_rows"
							(planner_literal_value residual_probe_work_rows planning_session))
						(list "membership_count" (count memberships))
						(list "residual_probe_count" (count (expr_probe_stages residual)))))) planning_session)
				(define late_expr (scan_input_recset_for_condition
					sources default_alias src membership_batch residual
					residual_probe_work_rows))
				(define accepted_expr (if (equal? acceptance_probe true)
					late_batch
					(compile_scan_plan (quote scan_recset)
						(physical_query_tx_symbol)
						late_batch
						(cons (quote list) acceptance_cols)
						(list (quote lambda)
							(map acceptance_cols (lambda (col)
								(scan_callback_symbol_for_alias (source_alias src) col)))
							acceptance_probe))))
				(list (quote lambda) (list input_batch)
					(list
						(list (quote lambda) (list membership_batch)
							(list
								(list (quote lambda) (list late_batch) accepted_expr)
								late_expr))
						membership_expr)))))))

/* Produce the exact driver subset shared by a prefiltered membership tree.
Every remaining top-level conjunct is evaluated once while building the driver
RecSet; membership edges retain their own physical operators. */
(define prefiltered_driver_recset_expr_for_membership (lambda (src source_table condition membership)
	(begin
		(define residual_condition (strip_driver_membership_for_source src condition membership))
		(define driver_condition (combine_where_terms
			(filter (split_and_terms (coalesceNil residual_condition true)) (lambda (term)
				(not (expr_contains_driver_membership? term))))
			true))
		/* When the only restriction is an outer equality on exactly the
		projected key, the leaf already performs that lookup. Rebuilding
		the same key subset per caller adds no independent filter. */
		(define alias (source_alias src))
		(define pair (equality_term_operands driver_condition))
		(define bound_key (and (not (nil? pair))
			(not (expr_only_refs_alias? alias alias driver_condition))
			(if (equal? (direct_column_name_for_alias src (car pair)) (nth membership 2))
				(not (expr_refs_alias? alias alias (cadr pair)))
				(and (equal? (direct_column_name_for_alias src (cadr pair)) (nth membership 2))
					(not (expr_refs_alias? alias alias (car pair)))))))
		(if (or (equal? driver_condition true) bound_key)
			nil
			(begin
				(define cols (extract_columns_for_alias src driver_condition))
				(compile_scan_plan (quote scan_recset)
					(physical_query_tx_symbol)
					source_table
					(cons (quote list) cols)
					(list (quote lambda)
						(map cols (lambda (col) (scan_callback_symbol_for_alias alias col)))
						(lower_column_expr_for_alias src driver_condition))))))))

(define ordered_batch_count_estimate (lambda (first_batch visited_rows)
	(if (or (not (number? first_batch)) (or (<= first_batch 0) (not (number? visited_rows))))
		1
		(if (<= visited_rows first_batch)
			1
			(+ 1 (ordered_batch_count_estimate (* first_batch 2) (- visited_rows first_batch)))))))

(define ordered_batch_accept_cost (lambda (facts)
	(begin
		(define candidate_input_rows (qassoc_get facts (quote membership_candidate_input_rows) nil))
		/* Physical consumers use the one cardinality produced by logical costing.
		They may compare operators, but must not reinterpret statistics. */
		(define candidate_rows (qassoc_get facts
			(quote membership_candidate_estimated_rows) candidate_input_rows))
		(define driver_rows (qassoc_get facts (quote membership_driver_rows) nil))
		(define driver_input_rows (membership_driver_input_rows driver_rows facts))
		(define visited_rows (membership_expected_driver_rows_visited
			candidate_input_rows candidate_rows driver_rows facts))
		(define first_batch (+
			(coalesceNil (qassoc_get facts (quote membership_order_offset) nil) 0)
			(coalesceNil (qassoc_get facts (quote membership_order_limit) nil) 0)))
		(define batches (ordered_batch_count_estimate first_batch visited_rows))
		(define probe_branches (max 1
			(qassoc_get facts (quote membership_candidate_probe_branches) 1)))
		(define candidate_scan_invocations (max 1
			(qassoc_get facts (quote membership_candidate_scan_invocations) probe_branches)))
		(define driver_scan_invocations (max 1
			(qassoc_get facts (quote membership_driver_scan_invocations) 1)))
		/* Cost the ordered access without consulting physical shard layout.
		Storage may subsequently optimize the layout for this access pattern. */
		(define ordered_driver_work_units
			(* batches (/ (* driver_input_rows driver_input_rows) 1000000)))
		(define candidate_fraction (if (and (number? driver_input_rows) (> driver_input_rows 0))
			(min 1 (/ visited_rows driver_input_rows)) 1))
		/* Disjoint driver batches may contain the same foreign-key value. In the
		absence of key-frequency statistics, charge every batch for its projected
		fraction instead of assuming candidate source rows are globally disjoint. */
		(define candidate_repeat_fraction (min batches (* candidate_fraction batches)))
		(define candidate_work_rows (* candidate_input_rows candidate_repeat_fraction))
		(define candidate_match_rows (* candidate_rows candidate_repeat_fraction))
		(define projection_rows (* probe_branches
			(+ (* visited_rows 2) candidate_work_rows candidate_match_rows)))
		(define broad_text_rows (*
			(qassoc_get facts (quote membership_candidate_broad_text_match_rows) 0)
			candidate_repeat_fraction))
		(define broad_text_bytes (*
			(qassoc_get facts (quote membership_candidate_broad_text_match_bytes) 0)
			candidate_repeat_fraction))
		(planner_cost_add (planner_cost
			(+ (* 2 planner_membership_recset_startup_ns)
				(* (+ driver_scan_invocations (* batches candidate_scan_invocations))
					planner_membership_scan_invocation_ns)
				(* batches driver_scan_invocations
					planner_membership_ordered_scan_invocation_ns))
			(+
				(* ordered_driver_work_units planner_membership_ordered_driver_input_row_ns)
				(* (+ visited_rows candidate_work_rows projection_rows)
					planner_membership_scan_row_ns)
				(* candidate_work_rows
					(qassoc_get facts (quote membership_candidate_filter_columns) 0)
					planner_membership_filter_column_row_ns)
				(* candidate_work_rows
					(qassoc_get facts (quote membership_candidate_expression_operations) 0)
					planner_membership_expression_operation_row_ns)
				(* broad_text_rows planner_membership_broad_text_match_row_ns)
				(* broad_text_bytes planner_membership_broad_text_match_byte_ns))
			0 0 0
			(* projection_rows
				planner_membership_recset_build_row_ns)
			(* projection_rows 8)
			0 visited_rows 0.55)
			(planner_membership_downstream_probe_cost
				(* visited_rows
					(membership_candidate_density candidate_input_rows candidate_rows facts)
					(qassoc_get facts (quote membership_downstream_probe_branches) 0)))
			visited_rows 0.55))))

(define membership_row_number_consumer? (lambda (membership direct_order_limit)
	(and (not (nil? membership))
		(and (not direct_order_limit)
			(equal? (qassoc_get (gs_facts (nth membership 0))
				(quote membership_consumer) nil)
				(quote order_limit))))))

/* Both trees implement exactly residual AND NOT EXISTS. Eager difference
filters the entire driver before ordering; a complement boundary leaves the
same residual inside scan_order so LIMIT can brake. Do not push the residual
eagerly merely because it is present: cost the work at its actual consumer.
Only scalar estimates and Costgen coefficients are used here, never alternative
plan construction or timing during compilation. */
(define anti_membership_prefilter_preferred? (lambda (src residual formula block)
	(if (not (and (query_limit_active? (qb_offset block) (qb_limit block))
		(order_items_belong_to_source? src (qb_order block))))
		true
		(begin
			(define planning_session (planner_context_session (qb_facts block)))
			(define tx (planner_context_tx (qb_facts block)))
			(define rows (planner_source_row_count src))
			(define target (probe_limit_work_rows (qb_limit block) planning_session))
			(define offset (planner_literal_value (coalesceNil (qb_offset block) 0) planning_session))
			(define estimate (planner_source_filter_estimate src residual 512 tx planning_session))
			(define matches (planner_estimated_matching_rows estimate rows rows))
			/* The excluded set's density must be complemented. Treating a zero-row
			EXISTS domain as zero surviving NOT EXISTS rows destroys the LIMIT estimate.
			Unknown domains conservatively deny an early-stop benefit. */
			(define retained_fraction (reduce (car formula) (lambda (fraction term)
				(begin
					(define stage (car term))
					(define input (gs_input stage))
					(define input_rows (if (source_is_base_table? input) (planner_source_row_count input) nil))
					(define candidate_estimate (if (source_is_base_table? input)
						(planner_source_filter_estimate input
							(coalesceNil (qassoc_get (gs_facts stage) (quote condition) true) true)
							512 tx planning_session) nil))
					(define candidate_rows (planner_estimated_matching_rows candidate_estimate input_rows input_rows))
					(planner_record_table_statistics_guards (list input) planning_session tx)
					(if (and (number? input_rows) (number? candidate_rows))
						(* fraction (if (> input_rows 0) (- 1 (min 1 (/ candidate_rows input_rows))) 1))
						0))) 1))
			(if (not (and (number? rows) (and (number? matches) (and (number? target) (number? offset)))))
				true
				(begin
					(define accepted (* matches retained_fraction))
					(define visited (if (> accepted 0) (min rows (/ (* (+ target offset) rows) accepted)) rows))
					(define work (membership_source_work_profile src residual '() planning_session))
					(define row_ns (+ planner_membership_scan_row_ns
						(* (qassoc_get work (quote filter_columns) 0) planner_membership_filter_column_row_ns)
						(* (qassoc_get work (quote expression_operations) 0) planner_membership_expression_operation_row_ns)))
					(define eager_ns (+ planner_membership_scan_invocation_ns (* rows row_ns)
						(* matches planner_membership_recset_build_row_ns)
						(* (membership_ordered_recset_sort_work accepted) planner_membership_ordered_recset_sort_unit_ns)))
					(define lazy_ns (+ (* visited row_ns)
						(* rows planner_membership_recset_build_row_ns)
						(* visited planner_membership_ordered_driver_input_row_ns)))
					(define decision_id (concat "anti_membership_filter:" (source_alias src) ":"
						(stable_structural_hash residual true)))
					(define normal (if (< lazy_ns eager_ns) "ordered_complement_filter" "prefiltered_difference"))
					(define chosen (planner_physical_choice decision_id normal
						(list "ordered_complement_filter" "prefiltered_difference") planning_session))
					(planner_record_table_statistics_guards (list src) planning_session tx)
					(planner_record_session_value_guards (list residual (qb_limit block) (qb_offset block)) planning_session)
					(planner_record_physical_decision (list
						(list "decision_id" decision_id) (list "decision" "anti_membership_filter")
						(list "chosen" chosen) (list "reason" "lowest_total_ns")
						(list "inputs" (list (list "input_rows" rows) (list "residual_rows" matches)
							(list "retained_fraction" retained_fraction) (list "visited_rows" visited)
							(list "limit" target) (list "offset" offset)))
						(list "alternatives" (list
							(list (list "plan" "ordered_complement_filter") (list "total_ns" lazy_ns))
							(list (list "plan" "prefiltered_difference") (list "total_ns" eager_ns))))) planning_session)
					(equal? chosen "prefiltered_difference")))))))

/* A WHERE disjunction is a physical access alternative, not a UNION in the
logical IR. Split one conjunct only (never expand a Cartesian DNF). Distinct
constant equality guards on the same column prove disjoint truth sets, so the
ordered merge preserves SQL bag multiplicity without a deduplication buffer.
Use SQL equality for the proof: case/accent-equivalent strings are not disjoint.
NULL never proves disjointness. Parameter values observed at compilation are
protected by session-value guards before a split plan can enter the cache. */
(define ordered_or_literal_point (lambda (src expr planning_session)
	(match (expression_syntax expr)
		'(op left right) (if (has? (list (quote equal?) (quote equal??)) op)
			(begin
				(define left_col (direct_column_name_for_alias src left))
				(define right_col (direct_column_name_for_alias src right))
				(define col (if (nil? left_col) right_col left_col))
				(define value (planner_literal_value (if (nil? left_col) left right) planning_session))
				(define meta (if (or (nil? col) (not (source_is_base_table? src))) nil
					(find (source_columns src)
						(lambda (candidate) (equal?? (candidate "Field") col)) nil)))
				(define typ (if (nil? meta) "" (toLower (meta "RawType"))))
				/* Cross-type SQL coercion is not transitive: e.g. numeric 1
				matches both string '1' and '01'. Prove within a typed domain. */
				(if (or
					(and (string? value) (has? '("char" "varchar" "text" "tinytext" "mediumtext" "longtext") typ))
					(and (number? value) (> value -9007199254740992) (< value 9007199254740992)
						(has? '("int" "integer" "bigint" "smallint" "tinyint" "mediumint" "float" "double" "decimal" "numeric") typ)))
					(list col value) nil)) nil)
		_ nil)))

(define ordered_or_disjoint? (lambda (src left right planning_session)
	(reduce (split_and_terms left) (lambda (proven term)
		(or proven (begin
			(define a (ordered_or_literal_point src term planning_session))
			(if (nil? a) false
				(reduce (split_and_terms right) (lambda (different other)
					(or different (begin
						(define b (ordered_or_literal_point src other planning_session))
						(and (not (nil? b)) (equal? (car a) (car b))
							(or (and (string? (cadr a)) (string? (cadr b)))
								(and (number? (cadr a)) (number? (cadr b))))
							(equal? (equal?? (cadr a) (cadr b)) false))))) false))))) false)))

(define ordered_or_pairwise_disjoint? (lambda (src branches planning_session)
	(match branches
		(cons first rest) (and
			(reduce rest (lambda (safe branch) (and safe (ordered_or_disjoint? src first branch planning_session))) true)
			(ordered_or_pairwise_disjoint? src rest planning_session))
		_ true)))

(define ordered_or_branches (lambda (src condition planning_session)
	(begin
		(define terms (split_and_terms condition))
		(reduce terms (lambda (found term)
			(if (not (nil? found)) found
				(match (expression_syntax term)
					(cons (quote or) branches)
					(if (and (> (count branches) 1) (ordered_or_pairwise_disjoint? src branches planning_session))
						(map branches (lambda (branch)
							(combine_where_terms (map terms (lambda (other)
								(if (expression_equal? other term) branch other))) true))) nil)
					_ nil))) nil))))

/* Cost the same sorted prefix which compile_scan_plan can enforce. Remaining
OR/LIKE terms stay residual; sampling their total selectivity must never be
mistaken for an index's candidate population. */
(define ordered_or_scan_work (lambda (block condition)
	(begin
		(define src (car (qb_sources block)))
		(define planning_session (planner_context_session (qb_facts block)))
		(define tx (planner_context_tx (qb_facts block)))
		(define columns (extract_columns_for_alias src condition))
		(define params (map columns (lambda (col) (scan_callback_symbol_for_alias (source_alias src) col))))
		(define lowered (expression_syntax (lower_column_expr_for_alias src condition)))
		(define bounds (sort (coalesceNil (scan_plan_collect lowered params columns '()) '()) scan_plan_boundary_order))
		(define prefix (scan_plan_exact_prefix bounds))
		(define covered? (lambda (term)
			(begin
				(define boundary (scan_plan_comparison (expression_syntax (lower_column_expr_for_alias src term)) params columns))
				(and (not (nil? boundary))
					(reduce prefix (lambda (found have)
						(or found (scan_plan_boundary_covers have boundary))) false)))))
		(define terms (split_and_terms condition))
		(define indexed (combine_where_terms (filter terms covered?) true))
		(define residual (combine_where_terms (filter terms (lambda (term) (not (covered? term)))) true))
		(define total (planner_source_row_count src))
		(define work (physical_expression_work_profile src residual planning_session))
		/* The sampling budget caps matches, not visits. Sampling a broad
		text residual or its access prefix can scan every row per alternative
		before execution. Price those alternatives from guarded metadata. */
		(define budget (if (> (qassoc_get work 'broad_text_matches 0) 0) 0 512))
		(define candidates (if (equal? indexed true) total
			(coalesceNil (qassoc_get (planner_source_filter_estimate src indexed budget tx planning_session)
				(quote estimated_rows) nil) total)))
		(define estimate (if (equal? residual true) nil
			(planner_source_filter_estimate src condition budget tx planning_session)))
		(define matches (coalesceNil (qassoc_get estimate 'estimated_rows nil) candidates))
		(define limit_value (planner_literal_value (qb_limit block) planning_session))
		(define offset_value (planner_literal_value (coalesceNil (qb_offset block) 0) planning_session))
		(define window (if (and (number? limit_value) (>= limit_value 0) (number? offset_value))
			(+ limit_value offset_value) nil))
		(define ordered (reduce bounds (lambda (ok boundary) (and ok (equal? (boundary "kind") "equal"))) true))
		/* An unknown residual uses the input population as its cost ceiling.
		That fallback is not evidence that every visited row passes LIMIT. */
		(define known (or (equal? residual true) (number? (qassoc_get estimate 'rows nil))))
		(define visited (if (and ordered known (number? window) (> matches 0))
			(min candidates (* candidates (min 1 (/ window matches)))) candidates))
		(define output_rows (if (number? window) (min window matches) matches))
		(define sort_width (count (coalesceNil (qb_order block) '())))
		(define sort_units (if ordered 0 (* sort_width (membership_ordered_recset_sort_work matches))))
		(list (if (and ordered (not known) (equal? visited total)) indexed nil)
			(list 1 visited
				(* visited (count (extract_columns_for_alias src residual)))
				(* output_rows (count (merge_unique (map (projection_exprs (expand_query_block_fields (qb_sources block) (qb_fields block) '()))
					(lambda (expr) (extract_columns_for_alias src expr))))))
				(+ (* visited (qassoc_get work (quote operations) 0)) sort_units)
				(* visited (qassoc_get work (quote broad_text_matches) 0))
				(* visited (qassoc_get work (quote broad_text_average_bytes) 0))
				output_rows)))))

/* Work vector: ordered invocations, visited rows, filter values, mapped
values, scalar/comparison operations, text matches, text bytes, output rows.
All prices are existing costgen-calibrated primitives; merge comparisons use
scalar comparison work rather than an uncalibrated multiplier. */
(define ordered_or_work_cost (lambda (work)
	(planner_cost (* (nth work 0) planner_membership_ordered_scan_invocation_ns)
		(+ (* (nth work 1) planner_membership_scan_row_ns)
			(* (nth work 2) planner_membership_filter_column_row_ns)
			(* (nth work 3) planner_membership_map_column_row_ns)
			(* (nth work 4) planner_membership_expression_operation_row_ns)
			(* (nth work 5) planner_membership_broad_text_match_row_ns)
			(* (nth work 6) planner_membership_broad_text_match_byte_ns))
		0 0 0 0 0 0 (nth work 7) 0.65)))

(define ordered_or_merge_work (lambda (block inputs)
	(begin
		(define works (map inputs cadr))
		/* If every branch priced the complete population, disjoint access
		prefixes bound their combined visits to one population. Use the most
		expensive branch for each visit cost. A disjoint residual alone is
		insufficient. Invocations, mapped rows and merge work remain additive. */
		(define bounded (and (reduce inputs (lambda (ok entry) (and ok (not (nil? (car entry))))) true)
			(ordered_or_pairwise_disjoint? (car (qb_sources block)) (map inputs car)
				(planner_context_session (qb_facts block)))))
		(define combined (map (produceN 8) (lambda (i)
			(if (and bounded (has? (list 1 2 4 5 6) i))
				(reduce works (lambda (peak work) (max peak (nth work i))) 0)
				(reduce works (lambda (total work) (+ total (nth work i))) 0)))))
		(define comparisons (* (nth combined 7)
			(count (coalesceNil (qb_order block) '()))
			(membership_integer_log2_ceil_from (count works) 1 0)))
		(map (produceN 8) (lambda (i) (+ (nth combined i) (if (equal? i 4) comparisons 0)))))))

(define ordered_or_multi_plan (lambda (block branches result_consumer)
	(begin
		(define src (car (qb_sources block)))
		(define alias (source_alias src))
		(define fields (expand_query_block_fields (qb_sources block) (qb_fields block) '()))
		(define orders (coalesceNil (qb_order block) '()))
		(define sortcols (scan_order_sort_columns_for_alias src orders))
		(define mapcols (merge_unique (map (projection_exprs fields) (lambda (expr) (extract_columns_for_alias src expr)))))
		(define filtercols (map branches (lambda (branch) (extract_columns_for_alias src branch))))
		(define callbacks (mapIndex branches (lambda (i branch)
			(list (quote lambda) (map (nth filtercols i) (lambda (col) (scan_callback_symbol_for_alias alias col)))
				(lower_column_expr_for_alias src branch)))))
		(define mapper (list (quote lambda)
			(cons (quote __scan_acc) (map mapcols (lambda (col) (scan_callback_symbol_for_alias alias col))))
			(list (quote resultrow) (cons (quote list) (map_assoc fields (lambda (_title expr) (lower_column_expr_for_alias src expr)))))))
		(compile_result_scan_plan result_consumer (list (quote scan_order_multi) (physical_query_tx_symbol)
			(cons (quote list) (map branches (lambda (_) (source_table_expr src))))
			(cons (quote list) (map filtercols (lambda (cols) (cons (quote list) cols))))
			(cons (quote list) callbacks)
			(cons (quote list) (map branches (lambda (_) (cons (quote list) sortcols))))
			(cons (quote list) (order_relations_for_source src orders))
			nil nil 0 (coalesceNil (qb_offset block) 0) (coalesceNil (qb_limit block) -1)
			(cons (quote list) (map branches (lambda (_) (cons (quote list) mapcols))))
			(cons (quote list) (map branches (lambda (_) mapper))) nil false)))))
(define lower_single_source_query_block (lambda (block result_consumer)
	(begin
		(define src (car (qb_sources block)))
		(define condition (combine_where (qb_where block) (source_join_expr src)))
		(define candidates (if (qassoc_get (qb_facts block) 'row_reservation nil) nil
			(ordered_or_branches src condition (planner_context_session (qb_facts block)))))
		(define branches (if (and
			(not (nil? candidates))
			(source_is_base_table? src) (not (source_outer? src))
			(empty_list? (qb_group block)) (nil? (qb_having block))
			(not (query_block_has_aggregates? block)) (empty_list? (qb_stages block))
			(empty_list? (expr_probe_stages (list condition (qb_fields block) (qb_order block))))
			(or (not (empty_list? (qb_order block))) (query_limit_active? (qb_offset block) (qb_limit block)))
			(order_items_belong_to_source? src (coalesceNil (qb_order block) '()))
			(number? (planner_source_row_count src))
			(reduce (merge (list (list condition) (projection_exprs (qb_fields block))
				(order_exprs (qb_order block))))
				(lambda (safe expr) (and safe (begin
					(define cols (extract_columns_for_alias src expr))
					(scan_plan_computed_safe (expression_syntax (lower_column_expr_for_alias src expr))
						(map cols (lambda (col) (scan_callback_symbol_for_alias (source_alias src) col))))))) true))
			candidates nil))
		(if (nil? branches) (lower_single_source_scan_plan block result_consumer)
			(begin
				(define planning_session (planner_context_session (qb_facts block)))
				(planner_record_table_statistics_guards (list src) planning_session (planner_context_tx (qb_facts block)))
				(planner_record_session_value_guards (list condition (qb_limit block) (qb_offset block)) planning_session)
				(define filter_work (cadr (ordered_or_scan_work block condition)))
				(define multi_work (ordered_or_merge_work block (map branches (lambda (branch) (ordered_or_scan_work block branch)))))
				(define filter_cost (ordered_or_work_cost filter_work))
				(define multi_cost (ordered_or_work_cost multi_work))
				(define normal (if (planner_cost_better? multi_cost filter_cost) "scan_order_multi" "scan_order"))
				(define id (concat "ordered_or:" (source_alias src) ":" (stable_structural_hash condition true)))
				(define chosen (planner_physical_choice id normal '("scan_order" "scan_order_multi") planning_session))
				(planner_record_physical_decision (list
					(list "decision_id" id) (list "decision" "ordered_or")
					(list "decision_site" "single_source") (list "chosen" chosen)
					(list "normally_chosen" normal) (list "reason" "disjoint_constant_guards_cost")
					(list "inputs" (list (list "branch_count" (count branches))
						(list "ordered_or_work" (if (equal? chosen "scan_order_multi") multi_work filter_work))))
					(list "alternatives" (list
						(list (list "plan" "scan_order") (list "cost" (planner_cost_explain filter_cost)))
						(list (list "plan" "scan_order_multi") (list "cost" (planner_cost_explain multi_cost)))))) planning_session)
				(if (equal? chosen "scan_order_multi") (ordered_or_multi_plan block branches result_consumer)
					(lower_single_source_scan_plan block result_consumer)))))))
/* Only the native scan callback binds a shard-local record reference.
An ordered page cannot project the row address used by a RecMap. */
(define scan_requires_record_reference? (lambda (filtercols mapcols)
	(or (contains? filtercols "$record_ref") (contains? mapcols "$record_ref"))))

/* A reservation below OFFSET consumes the ordered prefix as well as the
returned rows. Count skipped records in the ordered reducer. Projection and
the real result consumer run only for rows in the requested page. */
(define ordered_reservation_page (lambda (block consumer source columns predicate keys directions mapcols params acquire project)
	(begin
		(define skip '__reservation_skip)
		(define take '__reservation_take)
		(define state '__reservation_state)
		(define rest (list 'car state))
		(define output (list 'cadr state))
		(define emit (list 'if (list '> rest 0)
			(list 'list (list '- rest 1) output)
			(list 'list 0 (result_consumer_fold consumer output project))))
		(define mapper (list 'lambda (cons state params) (list '!begin acquire emit)))
		(define bound (list 'if (list '<= take 0) take (list '+ skip take)))
		(define scan_expr (compile_scan_plan 'scan_order (physical_query_tx_symbol)
			source columns predicate keys directions 0 0 bound
			(cons 'list mapcols) mapper
			(list 'list skip (result_consumer_initialize consumer)) false))
		(list (list 'lambda (list skip take) (list 'cadr scan_expr))
			(qb_offset block) (coalesceNil (qb_limit block) -1)))))

(define lower_single_source_scan_plan_core (lambda (block source_domain result_consumer)
	(begin
		(define src (car (qb_sources block)))
		(define fields (expand_query_block_fields (qb_sources block) (qb_fields block) '()))
		(define grouped_block (expand_grouped_query_block block))
		(if (not (or (source_is_base_table? src) (row_domain_relation? (source_relation src))))
			(neumann_fail "build_queryplan" "single-source query-block lowering only supports base tables")
			true)
		(if (not (empty_list? (qb_stages block)))
			(neumann_fail "build_queryplan" "pre-existing stages are not implemented yet")
			true)
		(if (or (not (empty_list? (qb_group block))) (or (not (nil? (qb_having block))) (query_block_has_aggregates? block)))
			(begin
				(define group_stage (physical_group_for_block grouped_block (make_group_stage_for_block grouped_block src nil)))
				(if (or (runtime_rows_source? src) (native_distinct_group_stage? group_stage))
					(if (and (empty_list? (gs_keys group_stage))
						(reduce (gs_aggregates group_stage) (lambda (bounded ag)
							(and bounded (bounded_scalar_aggregate? ag))) true))
						(lower_query_local_base_scalar_stage group_stage fields (qb_offset block) (qb_limit block) result_consumer)
						(lower_runtime_rows_group_stage (query_block_stage_lookup block) (qb_schema block) group_stage fields
							(gs_order group_stage) (qb_offset block) (qb_limit block) result_consumer))
					(direct_base_group_plan_preferred? group_stage)
					(lower_direct_base_group_stage group_stage fields (qb_order block) (qb_offset block) (qb_limit block) result_consumer)
					/* Cache visibility is required independently of ORDER eligibility.
					The existing native owner selects a query-local group when this
					transaction cannot consume the maintained source cache. */
					(lowering_catalog_caller_input? (query_block_lowering_catalog block))
					(lower_query_local_base_group_stage group_stage fields (qb_offset block) (qb_limit block) result_consumer)
					(list (quote with_cache_sources) (physical_query_tx_symbol)
						(list (quote list) (source_table_expr src))
						(list (quote lambda) '() (lower_group_stage group_stage result_consumer))
						(list (quote lambda) '()
							(lower_query_local_base_group_stage group_stage fields (qb_offset block) (qb_limit block) result_consumer)))))
			(begin
				(define alias (source_alias src))
				(define raw_condition (combine_where (qb_where block) (source_join_expr src)))
				(define order_items (coalesceNil (qb_order block) '()))
				(define scan_order_supported (order_items_belong_to_source? src order_items))
				(define bounded (query_limit_active? (qb_offset block) (qb_limit block)))
				(define source_table (coalesceNil source_domain
					(source_table_expr_using (query_block_stage_catalog block) src nil)))
				(define memberships (driver_memberships_for_source src raw_condition))
				(define implied_membership (if (empty_list? memberships) nil
					(driver_membership_for_source src raw_condition)))
				/* Select the outer membership topology before attaching an independent
				scalar carrier. A winning ordered batch consumes that carrier as a mandatory
				batch boundary; it must not silently turn the carrier into the scan table and
				make the selected batch physically unreachable. */
				(define row_number_membership_consumer
					(membership_row_number_consumer? (if (empty_list? memberships)
						nil (car memberships)) (and scan_order_supported bounded)))
				(define batch_keys (if (and scan_order_supported bounded
					(not (empty_list? memberships)) (not (empty_list? order_items)))
					(source_storage_primary_key_columns src) '()))
				(define allow_ordered_batch_binding (and scan_order_supported bounded
					(or (empty_list? order_items) (not (empty_list? batch_keys)))))
				(define membership_plans (filter (map memberships (lambda (membership)
					(begin
						(define plan (recset_project_join_plan_for_membership_using
							src membership
							(if bounded (quote order_limit) (quote filter))
							(if (and scan_order_supported bounded)
								(probe_limit_work_rows (qb_limit block)
									(planner_context_session (qb_facts block))) nil)
							/* The batch emitter can intersect an implied membership.
							Below OR it must retain the membership in its scalar residual,
							whose current emitter requires single-source branches. Joined
							branches there use the complete projected-carrier alternative.
							This is executability, not a cardinality preference. */
							(and allow_ordered_batch_binding
								(or (equal? membership implied_membership)
									(membership_driver_subscan_supported? (nth membership 0))))
							/* An implied membership becomes batch_membership_table_expr
							below. Its complete preparation is shared with observation;
							branch-local OR memberships remain window-local instead. */
							(equal? membership implied_membership)
							(prefiltered_driver_recset_expr_for_membership
								src source_table raw_condition membership)
							(+ (count (acceptance_required_sources
								(membership_downstream_sources (qb_sources block) src membership)
								alias raw_condition))
								(count (expr_probe_stages raw_condition)))
							(count (expr_probe_stages raw_condition))
							(not row_number_membership_consumer)
							(quote single_source)
							(planner_context_session (qb_facts block))
							(planner_context_tx (qb_facts block))))
						(if (nil? plan) nil (list membership plan)))))
					(lambda (entry) (not (nil? entry)))))
				(define batch_membership_entries (filter membership_plans (lambda (entry)
					(equal? (car (nth entry 1)) "ordered_batch_accept"))))
				(define batch_membership_selected (not (empty_list? batch_membership_entries)))
				/* A branch-local membership may select batch evaluation, but cannot be
				the batch's table: sibling OR branches do not imply it. Only a membership
				implied by the whole predicate is an exact candidate driver. */
				(define batch_driver_entries (filter batch_membership_entries (lambda (entry)
					(and (not (nil? implied_membership))
						(equal? (nth entry 0) implied_membership)))))
				(define batch_driver_selected (not (empty_list? batch_driver_entries)))
				(define batch_membership (if batch_driver_selected
					(nth (car batch_driver_entries) 0) nil))
				/* A batch choice must compile scalar truth inside the candidate batch.
				Building its full-table carrier first is semantically valid, but defeats
				the selected topology by evaluating every ACL row before LIMIT can brake. */
				/* Only an actual scalar probe needs a source estimate. The carrier
				consumes the full source, while its competing probe can stop at an
				ordered LIMIT. Both costs use the same source observation. */
				(define scalar_plan (if (or batch_membership_selected
					(nil? (physical_scalar_truth_probe raw_condition))) nil
					(begin
						(define carrier_rows (probe_context_row_count (list src)))
						(define probe_rows (if (and scan_order_supported bounded)
							(coalesceNil (probe_limit_work_rows (qb_limit block)
								(planner_context_session (qb_facts block))) carrier_rows)
							carrier_rows))
						(physical_scalar_truth_plan (list src) src alias raw_condition
							probe_rows carrier_rows (query_block_stage_catalog block)
							(planner_context_session (qb_facts block))))))
				(define scalar_carrier (physical_scalar_truth_plan_carrier scalar_plan))
				/* An exact scalar truth carrier is always attached as a scan boundary.
				Storage chooses the ordered base-membership or inverse-RecSet kernel from
				the exact runtime cardinality and index span; representing that kernel
				choice as a second planner alternative would duplicate one operator. */
				(define effective_scalar_carrier scalar_carrier)
				/* RecSet scan sources now preserve the ordinary ORDER access path and
				become mandatory boundaries inside storage. The exact scalar carrier can
				therefore drive batch_accept directly; converting it back into a callback
				would hide its cardinality from the adaptive scan kernel. */
				(define scalar_membership_filter false)
				(define scalar_membership_var (symbol (concat "__ordered_scalar_recset_"
					(if (nil? (physical_scalar_truth_plan_probe scalar_plan))
						(source_alias src)
						(gs_id (car (physical_scalar_truth_plan_probe scalar_plan)))))))
				(define condition (rewrite_physical_scalar_truth_plan scalar_plan raw_condition))
				(define effective_fields (rewrite_physical_scalar_truth_plan scalar_plan fields))
				(define projection_bundle (physical_scalar_projection_bundle
					(list src) alias effective_fields))
				(define bundled_fields (if (nil? projection_bundle)
					effective_fields
					(nth projection_bundle 1)))
				(define driver_memberships (map (filter membership_plans (lambda (entry)
					(equal? (car (nth entry 1)) "driver_order_membership_probe")))
					(lambda (entry) (nth entry 0))))
				/* For a bounded ordered driver, union branch-local candidates into one
				immutable key index. The chosen physical plans, not a logical fact or
				expression-shape heuristic, are the authority for this binding. */
				(define membership_keysets (membership_keyset_bindings driver_memberships))
				(define use_membership_keysets (and (not (empty_list? driver_memberships))
					(equal? (count membership_keysets) (count driver_memberships))))
				(define membership_bindings (filter (map membership_plans (lambda (entry)
					(begin
						(define membership (nth entry 0))
						(define plan (nth entry 1))
						(if (or (equal? (car plan) "candidate_keyset")
							(equal? (car plan) "prefiltered_candidate_keyset"))
							(list membership (membership_recset_var src membership) (cadr plan))
							nil))))
					(lambda (binding) (not (nil? binding)))))
				(define bound_memberships (map membership_bindings (lambda (binding) (nth binding 0))))
				(define membership_formula
					(if (empty_list? membership_bindings) nil
						(driver_membership_recset_formula src condition membership_bindings)))
				/* A membership predicate which is implied by the whole WHERE clause is
				eligible to become the scan driver. A branch-local predicate below OR is
				not: its RecSet must remain a probe or rows accepted by sibling branches
				would disappear. This distinction also preserves the established fast
				single-IN path while allowing several guarded RecSets in one scan. */
				(define direct_membership (if (empty_list? bound_memberships) nil
					(driver_membership_for_source src condition)))
				(define membership_formula_driver (not (nil? membership_formula)))
				(define membership_formula_residual (if membership_formula_driver
					(strip_driver_membership_formula_terms condition (car membership_formula))
					condition))
				/* If ordinary conjuncts already define a narrower exact base set,
				subtract NOT EXISTS matches from that set instead of complementing the
				whole visible table. This is both exact and the useful Difference case. */
				(define membership_formula_difference_driver (and membership_formula_driver
					(and (empty_list? (nth membership_formula 3))
						(and (not (equal? membership_formula_residual true))
							(anti_membership_prefilter_preferred? src membership_formula_residual membership_formula block)))))
				(define membership_formula_expr (if membership_formula_difference_driver
					(begin
						(define base_cols (extract_columns_for_alias src membership_formula_residual))
						(define base_recset (compile_scan_plan (quote scan_recset)
							(physical_query_tx_symbol)
							source_table
							(cons (quote list) base_cols)
							(list (quote lambda)
								(map base_cols (lambda (col) (scan_callback_symbol_for_alias alias col)))
								(lower_column_expr_for_alias src membership_formula_residual))))
						(list (quote recset_difference)
							(physical_query_tx_symbol)
							(cons (quote list) (cons base_recset (nth membership_formula 2)))))
					(if membership_formula_driver (nth membership_formula 1) nil)))
				(define membership_driver (and
					(not membership_formula_driver)
					(and (not (nil? direct_membership))
						(and (not (empty_list? membership_bindings))
							(and (empty_list? (cdr membership_bindings))
								(equal? direct_membership (car bound_memberships)))))))
				(define membership_filter (and
					(not (or membership_driver membership_formula_driver))
					(not (empty_list? membership_bindings))))
				(define candidate_filter_condition (if membership_formula_driver
					(if membership_formula_difference_driver true membership_formula_residual)
					(if membership_driver
						(strip_driver_membership_for_source src condition direct_membership)
						(empty_list? bound_memberships) condition
						(replace_driver_membership_markers src condition bound_memberships))))
				(define filter_condition (physical_numeric_in_intervals src
					(physical_order_filter_terms src
						(if use_membership_keysets
							(replace_driver_membership_keyset_markers
								candidate_filter_condition membership_keysets)
							candidate_filter_condition)
						(planner_context_session (qb_facts block)))
					(planner_context_session (qb_facts block))))
				(define filtercols (merge_unique (list
					(if (or membership_filter scalar_membership_filter)
						(list "$recset_contains") '())
					(extract_columns_for_alias src filter_condition))))
				/* Bundling replaces probe markers by result slots, but their caller
				coordinates still belong to the scan's ordinary read set. */
				(define fieldcols (merge_unique (extract_assoc effective_fields (lambda (_title expr)
					(extract_columns_for_alias src expr)))))
				(define ordercols (if (empty_list? order_items) '() (scan_order_sort_columns_for_alias src order_items)))
				(define orderdirs (if (empty_list? order_items) '() (order_relations_for_source src order_items)))
				(define reservation (qassoc_get (qb_facts block) 'row_reservation nil))
				(define mapcols (if reservation (merge_unique (list fieldcols (list "$record_ref"))) fieldcols))
				(define membership_candidates (if membership_filter
					(membership_or_candidate_recset src source_table condition membership_bindings)
					nil))
				/* ordered_batch_accept consumes the selected cheap membership as its
				candidate table. The remaining predicate is lowered inside each batch.
				Leaving this membership in the callback would repeat the complete ordered
				driver scan for every growing window and discard the chosen topology. */
				(define batch_membership_table_expr (if batch_driver_selected
					(cadr (nth (car batch_driver_entries) 1)) nil))
				(define membership_table_expr (if batch_driver_selected
					batch_membership_table_expr
					(if membership_formula_driver
						membership_formula_expr
						(if membership_driver
							(nth (car membership_bindings) 2)
							(coalesceNil membership_candidates source_table)))))
				/* Independent scalar and membership edges may both select RecSet scan
				sources. Their conjunction is the exact physical intersection; replacing
				one with the other after either predicate was stripped would lose a WHERE
				term. */
				(define table_expr (if (or (nil? effective_scalar_carrier)
					scalar_membership_filter)
					membership_table_expr
					(if (equal? membership_table_expr source_table)
						effective_scalar_carrier
						(list (quote recset_intersect)
							(physical_query_tx_symbol)
							(cons (quote list) (list
								effective_scalar_carrier
								membership_table_expr))))))
				/* Emit only the selected consumer. Batch membership can project joined
				UNION branches that the scalar callback cannot probe. Eagerly lowering
				that unused callback would reject a valid batch plan (and duplicate
				physical decisions even for shapes supported by both consumers). */
				(define filter_expr (if batch_membership_selected nil (list (quote lambda)
					(map filtercols (lambda (col) (scan_callback_symbol_for_alias alias col)))
					(if scalar_membership_filter
						(list (quote and)
							(recset_contains_call_expr scalar_membership_var)
							(lower_column_expr_for_alias src filter_condition))
						(lower_column_expr_for_alias src filter_condition)))))
				(define batch_residual_condition (if batch_driver_selected
					(strip_driver_membership_for_source src filter_condition batch_membership)
					filter_condition))
				(define remaining_batch_memberships (if batch_membership_selected
					(filter (ordered_batch_membership_terms src batch_residual_condition)
						(lambda (membership) (ordered_batch_stage_supported? (nth membership 0))))
					'()))
				/* Membership markers which cannot project a batch RecSet remain in the
				residual expression and lower through the ordinary probe machinery. This
				makes adaptive ordered batching a property of the consuming scan, not of
				one privileged predicate shape. */
				(define use_batch_accept batch_membership_selected)
				(define batch_filter (if use_batch_accept
					(ordered_batch_filter_expr (list src) alias src batch_residual_condition
						remaining_batch_memberships
						(if scalar_membership_filter (list scalar_membership_var) '())
						(probe_context_row_count (list src)) '() true
						(planner_context_session (qb_facts block)))
					nil))
				(define raw_map_row (list (quote resultrow)
					(cons (quote list) (map_assoc bundled_fields (lambda (title expr)
						(lower_column_expr_for_alias src expr))))))
				(define map_row (if (nil? projection_bundle)
					raw_map_row
					(list
						(list (quote lambda) (list (nth projection_bundle 0)) raw_map_row)
						(nth projection_bundle 2))))
				(define acquire (if reservation (begin
					(define lock_row (list 'row_lock (physical_query_tx_symbol)
						(scan_callback_symbol_for_alias alias "$record_ref") (car reservation)))
					(if (cadr reservation)
						(list 'if (list 'session "transaction") lock_row true) lock_row)) nil))
				(define map_params (map mapcols (lambda (col) (scan_callback_symbol_for_alias alias col))))
				(define mapreduce_expr (list (quote lambda)
					(cons (symbol "__scan_acc") map_params)
					(if reservation (list '!begin acquire map_row) map_row)))
				/* A RecMap window has already consumed ORDER/LIMIT logically, but its
				ordered RecSet still needs the ordered storage consumer to expose the
				query-local ranks. */
				(define scan_plan (if (and (empty_list? order_items)
					(not (qassoc_get (qb_facts block) 'mutation_sink false))
					(and (not bounded) (nil? source_domain))
					(or (scan_requires_record_reference? filtercols mapcols)
						(not (queryplan_origin_projection? map_row))))
					(compile_result_scan_plan result_consumer (list (quote scan)
						(physical_query_tx_symbol)
						table_expr
						(cons (quote list) filtercols)
						filter_expr
						(cons (quote list) mapcols)
						mapreduce_expr
						nil
						nil
						(source_outer? src)))
					(if scan_order_supported
						(begin
							(define scan_expr (if (and (not (nil? reservation)) (nth reservation 2) (not (nil? (qb_offset block))))
								(ordered_reservation_page block result_consumer table_expr
									(cons 'list filtercols) filter_expr (cons 'list ordercols)
									(cons 'list orderdirs)
									mapcols map_params acquire map_row)
								use_batch_accept
								(begin
									(define tiebreakers (filter batch_keys (lambda (col) (not (contains? ordercols col)))))
									(define batch_ordercols (merge (list ordercols tiebreakers)))
									(define batch_orderdirs (merge (list orderdirs
										(map tiebreakers (lambda (col)
											(canonical_order_relation < (source_column_order_collation src col)))))))
									(compile_result_scan_plan result_consumer (list (quote scan_order_batch_accept)
										(physical_query_tx_symbol)
										table_expr
										(cons (quote list) filtercols)
										filter_expr
										batch_filter
										(cons (quote list) batch_ordercols)
										(cons (quote list) batch_orderdirs)
										0
										(coalesceNil (qb_offset block) 0)
										(coalesceNil (qb_limit block) -1)
										(cons (quote list) mapcols)
										mapreduce_expr
										nil
										(source_outer? src))))
								(compile_result_scan_plan result_consumer (list (quote scan_order)
									(physical_query_tx_symbol)
									table_expr
									(cons (quote list) filtercols)
									filter_expr
									(cons (quote list) ordercols)
									(cons (quote list) orderdirs)
									0
									(coalesceNil (qb_offset block) 0)
									(coalesceNil (qb_limit block) -1)
									(cons (quote list) mapcols)
									mapreduce_expr
									nil
									(source_outer? src)))))
							scan_expr)
						(neumann_fail "build_queryplan" "single-source ORDER BY requires a storage carrier"))))
				(define wrapped_scan_plan (if use_membership_keysets
					(wrap_membership_keyset_bindings membership_keysets scan_plan)
					(if membership_filter
						(wrap_membership_recset_bindings membership_bindings scan_plan)
						scan_plan)))
				(if scalar_membership_filter
					(list
						(list (quote lambda) (list scalar_membership_var) wrapped_scan_plan)
						effective_scalar_carrier)
					wrapped_scan_plan))))))
(define lower_single_source_scan_plan (lambda (block result_consumer)
	(begin
		(define window_candidate (nested_scalar_recmap_window_candidate
			(query_block_stage_catalog block) block))
		(define candidate (select_nested_scalar_recmap_candidate
			(coalesceNil window_candidate
				(nested_scalar_recmap_candidate
					(query_block_stage_catalog block) block))
			(planner_context_session (qb_facts block))))
		(define window (if (nil? candidate) nil
			(nested_scalar_recmap_window candidate)))
		(define source_domain_var (symbol "__recmap_source_window"))
		(define source_domain_expr (if (nil? window) nil
			(nested_scalar_recmap_window_source_expr candidate)))
		(define scan_block (if (nil? window) block
			(query_block_without_window_limit block)))
		(define inherited_domain (qassoc_get (qb_facts block)
			(quote recmap_source_domain) nil))
		(define plan (lower_single_source_scan_plan_core
			(query_block_with_nested_scalar_recmap scan_block candidate)
			(if (nil? window) inherited_domain source_domain_var) result_consumer))
		(if (nil? candidate)
			plan
			(list (quote !begin)
				(if (nil? window) true
					(list (quote define) source_domain_var source_domain_expr))
				(nested_scalar_recmap_binding candidate
					(if (nil? window) nil source_domain_var))
				plan)))))

(define order_exprs (lambda (order_items)
	(map (coalesceNil order_items '()) (lambda (item)
		(match item
			'(expr _dir) expr
			_ true)))))

(define source_join_exprs (lambda (sources)
	(map (coalesceNil sources '()) (lambda (src) (coalesceNil (source_join_expr src) true)))))

(define join_cols_for_alias (lambda (all_sources default_alias alias needed_exprs)
	(merge_unique (map (coalesceNil needed_exprs '()) (lambda (expr)
		(extract_columns_for_join_alias all_sources default_alias alias expr))))))

(define join_column_recipe (lambda (sources default_alias needed_exprs)
	(reduce (coalesceNil needed_exprs '()) (lambda (columns_by_alias expr)
		(collect_join_columns_acc sources default_alias nil expr columns_by_alias)) '())))

(define join_recipe_mapcols (lambda (recipe alias)
	(if (nil? recipe) nil (qassoc_get recipe alias '()))))

(define join_filter_cols_for_alias (lambda (all_sources default_alias alias condition)
	(extract_columns_for_join_alias all_sources default_alias alias condition)))

/* Partition WHERE conjuncts without changing the logical join order. Terms
that touch the current nullable source run in its map callback, after scan has
either bound a real row or supplied the synthetic NULL row. */
/* Physical probe domains can bind an alias in the head of a key tuple. Use
the physical read set so a predicate never runs before that source is bound. */
(define physical_partition_condition_terms (lambda (default_alias current_source future_sources terms scan_ready post_outer pending)
	(match (coalesceNil terms '())
		(cons term rest) (if (or
			(expr_contains_orc_column? term)
			(physical_expr_refs_any_alias? (cons current_source future_sources)
				default_alias (source_aliases future_sources) term))
			(physical_partition_condition_terms default_alias current_source future_sources rest scan_ready post_outer (cons term pending))
			(if (and
				(source_outer? current_source)
				(physical_expr_refs_any_alias? (cons current_source future_sources)
					default_alias (list (source_alias current_source)) term))
				(physical_partition_condition_terms default_alias current_source future_sources rest scan_ready (cons term post_outer) pending)
				(physical_partition_condition_terms default_alias current_source future_sources rest (cons term scan_ready) post_outer pending)))
		_ (list
			(combine_where_terms (reverse scan_ready) true)
			(combine_where_terms (reverse post_outer) true)
			(combine_where_terms (reverse pending) true)))))

(define physical_partition_condition (lambda (default_alias current_source future_sources condition)
	(physical_partition_condition_terms
		default_alias
		current_source
		future_sources
		(split_and_terms (coalesceNil condition true))
		'()
		'()
		'())))

(define row_number_condition_expr? (lambda (src col expr)
	(match expr
		((symbol if) _presence nil_expr inner) (if (nil? nil_expr) (row_number_condition_expr? src col inner) false)
		((quote if) _presence nil_expr inner) (if (nil? nil_expr) (row_number_condition_expr? src col inner) false)
		((symbol get_column) tblvar tbl_ignorecase column _col_ignorecase) (and (equal? column col) (source_alias_matches? src (source_alias src) tblvar tbl_ignorecase))
		((quote get_column) tblvar tbl_ignorecase column _col_ignorecase) (and (equal? column col) (source_alias_matches? src (source_alias src) tblvar tbl_ignorecase))
		_ false)))

/* OFFSET and LIMIT can contribute two bounds to one rank. Keep every
matching conjunct on the rank consumer. The source scan may only evaluate
the remaining input predicates, before the row number exists. */
(define extract_row_number_filter (lambda (src col condition)
	(begin
		(define parts (reduce (split_and_terms condition) (lambda (acc term)
			(begin
				(define bound (match term
					'(op expr limit)
					(if (and (number? limit) (row_number_condition_expr? src col expr))
						(if (or (equal? op (quote <=)) (equal? op (quote >)))
							(list op limit)
							(if (or (equal? op (quote equal??)) (equal? op (quote equal?)))
								(list (quote equal?) limit)
								nil))
						nil)
					_ nil))
				(if (nil? bound)
					(list (car acc) (cons term (cadr acc)))
					(list (cons bound (car acc)) (cadr acc)))))
			(list '() '())))
		(if (empty_list? (car parts))
			nil
			(list (reverse (car parts)) (build_and_terms (reverse (cadr parts))))))))

(define row_number_stage_for_source (lambda (stages src condition)
	(reduce (coalesceNil stages '()) (lambda (found stage)
		(if (nil? found) (row_number_stage_source_filter stages stage src condition) found)) nil)))

(define lower_join_result_fields (lambda (all_sources default_alias fields probe_work_rows)
	(map_assoc fields (lambda (_title expr)
		(lower_column_expr_for_join_in_context
			all_sources default_alias expr probe_work_rows)))))

(define scalar_projection_probe_entries_acc (lambda (expr state)
	(match expr
		((symbol scalar_first_probe) stage requested_col)
		(if (source_is_base_table? (gs_input stage))
			(begin
				(define key (concat (gs_id stage) "\n" requested_col))
				(if (has_assoc? (nth state 1) key)
					state
					(list
						(append (nth state 0) (list stage requested_col))
						(set_assoc (nth state 1) key true))))
			state)
		((quote scalar_first_probe) stage requested_col)
		(scalar_projection_probe_entries_acc
			(list (quote scalar_first_probe) stage requested_col) state)
		((symbol scalar_first_probe) stage requested_col _dependencies)
		(scalar_projection_probe_entries_acc
			(list (quote scalar_first_probe) stage requested_col) state)
		((quote scalar_first_probe) stage requested_col _dependencies)
		(scalar_projection_probe_entries_acc
			(list (quote scalar_first_probe) stage requested_col) state)
		(cons _head tail) (reduce tail (lambda (acc item)
			(scalar_projection_probe_entries_acc item acc)) state)
		_ state)))

(define scalar_projection_probe_entries (lambda (fields)
	(nth (scalar_projection_probe_entries_acc fields (list '() '())) 0)))

(define scalar_projection_bundle_index (lambda (entries stage requested_col)
	(reduce (produceN (count entries)) (lambda (found i)
		(if (not (nil? found)) found
			(begin
				(define entry (nth entries i))
				(if (and (equal? (gs_id (car entry)) (gs_id stage))
					(equal? (cadr entry) requested_col)) i nil)))) nil)))

(define rewrite_scalar_projection_bundle_expr (lambda (entries bundle_symbol expr)
	(match expr
		((symbol scalar_first_probe) stage requested_col) (begin
			(define i (scalar_projection_bundle_index entries stage requested_col))
			(if (nil? i) expr
				(list (quote if) (list (quote nil?) bundle_symbol) nil
					(list (quote nth) bundle_symbol i))))
		((quote scalar_first_probe) stage requested_col)
		(rewrite_scalar_projection_bundle_expr entries bundle_symbol
			(list (quote scalar_first_probe) stage requested_col))
		((symbol scalar_first_probe) stage requested_col _dependencies)
		(rewrite_scalar_projection_bundle_expr entries bundle_symbol
			(list (quote scalar_first_probe) stage requested_col))
		((quote scalar_first_probe) stage requested_col _dependencies)
		(rewrite_scalar_projection_bundle_expr entries bundle_symbol
			(list (quote scalar_first_probe) stage requested_col))
		(cons head tail) (cons head (map tail (lambda (item)
			(rewrite_scalar_projection_bundle_expr entries bundle_symbol item))))
		_ expr)))

(define physical_scalar_projection_bundle (lambda (sources default_alias fields)
	(begin
		(define entries (scalar_projection_probe_entries fields))
		(if (< (count entries) 2)
			nil
			(begin
				(define stage (car (car entries)))
				(define same_stage (reduce entries (lambda (same entry)
					(and same (equal? (gs_id (car entry)) (gs_id stage)))) true))
				(define ags (map entries (lambda (entry)
					(scalar_first_probe_aggregate (car entry) (cadr entry)))))
				(define parts (if (or (not same_stage)
					(reduce ags (lambda (missing ag) (or missing (nil? ag))) false))
					nil
					(map ags scalar_first_probe_parts)))
				(if (or (nil? parts)
					(not (compatible_scalar_order_aggregates? ags)))
					nil
					(begin
						(define src (gs_input stage))
						(define keys (gs_keys stage))
						(define lookup_keys (qassoc_get (gs_facts stage) (quote lookup-keys) '()))
						(define condition (coalesceNil
							(qassoc_get (gs_facts stage) (quote condition) true) true))
						(define order_exprs (nth (car parts) 1))
						(define dirs (nth (car parts) 2))
						(define order_offset (nth (car parts) 3))
						(define value_exprs (map parts car))
						(define key_cols (merge_unique (map keys (lambda (expr)
							(extract_columns_for_alias src expr)))))
						(define order_cols (merge_unique (map order_exprs (lambda (expr)
							(extract_columns_for_alias src expr)))))
						(define filtercols (merge_unique (list
							(extract_columns_for_alias src condition)
							key_cols
							order_cols)))
						(define mapcols (merge_unique (map value_exprs (lambda (expr)
							(extract_columns_for_alias src expr)))))
						(define bundle_symbol (symbol "__scalar_projection_bundle"))
						(list
							bundle_symbol
							(rewrite_scalar_projection_bundle_expr entries bundle_symbol fields)
							(compile_scan_plan (quote scan_order)
								(physical_query_tx_symbol)
								(source_table_expr src)
								(cons (quote list) filtercols)
								(list (quote lambda)
									(map filtercols (lambda (col) (symbol (concat (source_alias src) "." col))))
									(cons (quote and) (cons
										(lower_column_expr_for_alias src condition)
										(scalar_first_probe_key_terms sources default_alias src keys lookup_keys false))))
								(cons (quote list) order_cols)
								(cons (quote list) dirs)
								0 order_offset 1
								(cons (quote list) mapcols)
								(scan_mapreduce_expr
									(map mapcols (lambda (col) (symbol (concat (source_alias src) "." col))))
									(scalar_once_reduce_first)
									(cons (quote list) (map value_exprs (lambda (expr)
										(lower_column_expr_for_alias src expr)))))
								nil false)))))))))

(define recset_contains_callback_symbol (symbol "__recset_contains"))
(define recmap_call_callback_symbol (symbol "__recmap_call"))

(define scan_callback_symbol_for_alias (lambda (alias col)
	(if (equal? col "$tx")
		(symbol col)
		(if (equal? col "$recset_contains")
			recset_contains_callback_symbol
			(if (equal? col "$recmap_call")
				recmap_call_callback_symbol
				(symbol (concat alias "." col)))))))

(define recset_contains_call_expr (lambda (recset_expr)
	(list recset_contains_callback_symbol recset_expr)))

/* A carrier selected for one conjunct changes the work seen by every later
conjunct. Exact query-local observations are the strongest fact; otherwise the
ordinary probe context remains the conservative input. This keeps AND
short-circuit ordering in the physical tree instead of encoding SQL shapes. */
(define membership_plan_residual_work_rows (lambda (src membership plan fallback)
	(if (nil? plan)
		fallback
		(begin
			(define strategy (car plan))
			(define decision_id (concat "membership_carrier:" (gs_id (nth membership 0))))
			(define observed_rows (planner_queryplan_observed_metric decision_id))
			(if (and (number? observed_rows)
				(or (equal? strategy "candidate_keyset")
					(equal? strategy "prefiltered_candidate_keyset")))
				observed_rows
				(if (equal? strategy "ordered_batch_accept")
					(batch_membership_survivor_rows (list membership) fallback)
					fallback))))))

(define special_scan_col_expr? (lambda (expr)
	(or (equal? expr recset_contains_callback_symbol)
		(or (equal? expr (symbol "$recset_contains"))
			(or (equal? expr recmap_call_callback_symbol)
				(equal? expr (symbol "$recmap_call")))))))

(define lower_special_scan_col_exprs (lambda (expr)
	(match expr
		((symbol __recmap_call_for_alias) _alias recmap cols mapper if_null)
		(list recmap_call_callback_symbol recmap
			(lower_special_scan_col_exprs cols)
			(lower_special_scan_col_exprs mapper)
			(lower_special_scan_col_exprs if_null))
		(cons head tail) (cons
			(if (special_scan_col_expr? head)
				(if (or (equal? head recmap_call_callback_symbol)
					(equal? head (symbol "$recmap_call")))
					recmap_call_callback_symbol
					recset_contains_callback_symbol)
				head)
			(map tail lower_special_scan_col_exprs))
		_ (if (special_scan_col_expr? expr)
			(if (or (equal? expr recmap_call_callback_symbol)
				(equal? expr (symbol "$recmap_call")))
				recmap_call_callback_symbol
				recset_contains_callback_symbol)
			expr))))

(define acceptance_expr_source_aliases (lambda (sources default_alias expr)
	(map
		(filter (coalesceNil sources '()) (lambda (src)
			(expr_refs_alias? default_alias (source_alias src) expr)))
		source_alias)))

(define acceptance_required_aliases_expand (lambda (sources default_alias required)
	(merge_unique (list required
		(merge (map (filter (coalesceNil sources '()) (lambda (src)
			(contains? required (source_alias src)))) (lambda (src)
				(acceptance_expr_source_aliases sources default_alias
					(coalesceNil (source_join_expr src) true)))))))))

(define acceptance_required_aliases_closure (lambda (sources default_alias required)
	(begin
		(define expanded (acceptance_required_aliases_expand sources default_alias required))
		(if (equal? (count expanded) (count required))
			expanded
			(acceptance_required_aliases_closure sources default_alias expanded)))))

(define acceptance_required_sources (lambda (sources default_alias condition)
	(begin
		(define seeds (map (filter (coalesceNil sources '()) (lambda (src)
			(or
				(not (source_outer? src))
				(expr_refs_alias? default_alias (source_alias src) condition))))
			source_alias))
		(define required (acceptance_required_aliases_closure sources default_alias seeds))
		(filter (coalesceNil sources '()) (lambda (src)
			(contains? required (source_alias src)))))))

/* A rejected match is different from a unique lookup. A top-level IS NULL
test of a declared NOT NULL RHS column rejects every matched LEFT row, even
when the lookup has duplicates or its SQL relation is coarser than its key.
Only the single NULL-extended row can survive. Retain the complete ON/WHERE
probe: neither partial key matches nor additional residuals are removed.
The declaration remains a query guard; samples cannot prove non-nullability. */
(define ordered_join_antipresence_marker (lambda (src remaining_sources condition tx)
	(if (or (not (single_source? remaining_sources))
		(source_outer? src) (not (source_is_native_table? src))) nil
		(begin
			(define lookup (car remaining_sources))
			(if (or (not (source_outer? lookup)) (not (source_is_native_table? lookup))) nil
				(begin
					(define marker (find (split_and_terms condition) (lambda (term)
						(match term
							(cons head args) (and (equal? (count args) 1)
								(or (expression_equal? head (quote nil?)) (identical? head nil?)
									(expression_equal? head (quote sql_is_null)))
								(not (nil? (direct_column_name_for_alias lookup (car args)))))
							_ false)) nil))
					(define column (if (nil? marker) nil (direct_column_name_for_alias lookup (cadr marker))))
					(if (or (nil? column) (not (expression_equal? (get_assoc (coalesceNil (source_column_declaration lookup column false) '()) "Null" nil) false))) nil marker)))))))

/* Surviving anti rows are 0:1, but a residual ON predicate can still inspect
an entire duplicate bucket. Only a COMPLETE conjunction of native text point
comparisons supports the first-match probe below. No key uniqueness or raw
collation injectivity is inferred. Every other ON shape keeps unknown access
work and the established full join consumer. */
(define ordered_join_antipresence_points (lambda (sources default_alias driver lookup)
	(begin
		(define on (coalesceNil (source_join_expr lookup) true))
		(define columns (join_cols_for_alias sources default_alias (source_alias lookup) (list on)))
		(define params (map columns (lambda (column) (scan_callback_symbol_for_alias (source_alias lookup) column))))
		(define points (map (split_and_terms on) (lambda (term) (begin
			/* Reuse the common computed-text equality mapper. Its literal-pattern
			validation, native equality relation and retained residual are unchanged. */
			(define lowered (mark_outer_join_symbols sources (source_alias lookup)
				(lower_column_expr_for_join_truth_context sources default_alias term nil)))
			(define computed (scan_plan_comparison lowered params columns))
			(if (and (not (nil? computed)) (equal? (computed "kind") "equal")
				(not (nil? (computed "order"))) (expression_equal? (computed "retain_residual") true)
				(not (empty_list? (join_cols_for_alias sources default_alias (source_alias driver) (list term))))
				(empty_list? (query_expr_session_reads term))) computed
				(match term
					(cons head args) (if (and
						(or (expression_equal? head (quote sql_compare)) (identical? head sql_compare))
						(equal? (count args) 4) (has? '("equal?" "equal??") (nth args 3)))
						(begin
							(define left (car args))
							(define right (cadr args))
							(define lookup_left (direct_column_name_for_alias lookup left))
							(define driver_right (direct_column_name_for_alias driver right))
							(define swapped (or (nil? lookup_left) (nil? driver_right)))
							(define column (if swapped (direct_column_name_for_alias lookup right) lookup_left))
							(define value (if swapped left right))
							(define driver_column (if swapped (direct_column_name_for_alias driver left) driver_right))
							(define left_info (sql_expr_info sources left))
							(define right_info (sql_expr_info sources right))
							(define collation (sql_merge_collation (sql_info_collation left_info) (sql_info_collation right_info)))
							(define name (if (nil? collation) "bin" (car collation)))
							(if (and (not (nil? column)) (not (nil? driver_column))
								(has? '("CHAR" "VARCHAR") (sql_info_type left_info))
								(has? '("CHAR" "VARCHAR") (sql_info_type right_info))
								(parameter_access_native_relation? (nth args 2) left right sources))
								(begin
									(define binding (lower_column_expr_for_join_in_context sources default_alias value nil))
									(append (scan_plan_boundary "equal" (list column '() nil) binding binding true true true true name true)
										"order" (collate name false) "order_metadata" (concat name ":asc") "retain_residual" true)) nil)) nil)
					_ nil))))))
		(if (or (empty_list? points) (not (reduce points (lambda (known point) (and known (not (nil? point)))) true)))
			nil (if (equal? (count points) (count (merge_unique (list (map points (lambda (point) (point "column"))))))) points nil)))))

/* The complete ON has exactly the point comparisons described above. Native
presence stops at its first visible complete match, including duplicate keys;
original SQL comparisons remain residuals. NULL operands cannot match. The
nontext branch preserves the original dynamic comparison without an unsafe
lexical restriction; declared SQL text storage is what prices the point lane.
WHERE consumes the ordinary single NULL-extended RHS tuple only after absence. */
(define ordered_join_antipresence_probe (lambda (sources default_alias lookup points condition probe_rows)
	(begin
		(define on (coalesceNil (source_join_expr lookup) true))
		(define columns (join_cols_for_alias sources default_alias (source_alias lookup) (list on)))
		(define callback (list (quote lambda) (map columns (lambda (column)
			(scan_callback_symbol_for_alias (source_alias lookup) column)))
			(mark_outer_join_symbols sources (source_alias lookup)
				(lower_column_expr_for_join_truth_context sources default_alias on probe_rows))))
		(define values (map points (lambda (point) (point "lower"))))
		(define packed (scan_plan_pack points '()))
		(define mapped (filter points (lambda (point) (not (nil? (point "mapper"))))))
		(define access (scan_access_schema (car packed) (if (empty_list? mapped) '() ((car mapped) "map_columns")) nil false columns))
		(define exists (list (quote if)
			(cons (quote or) (map values (lambda (value) (list (quote nil?) value)))) false
			(cons (quote and) (map values (lambda (value) (list (quote string?) value))))
			(list (quote scan_exists) (physical_query_tx_symbol) (source_table_expr lookup)
				(list (quote quote) access) (scan_plan_values (cadr packed)) (quoted_runtime_list columns) callback)
			(compile_scan_plan (quote scan_exists) (physical_query_tx_symbol) (source_table_expr lookup)
				(quoted_runtime_list columns) callback)))
		(define null_columns (join_cols_for_alias sources default_alias (source_alias lookup) (list condition)))
		(define null_test (cons (list (quote lambda) (map null_columns (lambda (column)
			(scan_callback_symbol_for_alias (source_alias lookup) column)))
			(lower_column_expr_for_join_truth_context sources default_alias condition probe_rows))
			(map null_columns (lambda (_column) nil))))
		(list (quote and) (list (quote not) exists) null_test))))

/* Compare the existing eager ordered queue with the existing disjoint-batch
consumer. NULL extension has no base-table null frequency: use the common
unknown-predicate prior for its acceptance ESTIMATE, not RHS null statistics
or the ratio of unrelated table populations. This is never a row-count proof.
The full predicate/probe remains in the chosen consumer and can exhaust the
complete input. No index/shard readiness participates in the choice. */
/* Reuse evaluates this same selected-access formula with current published
row counts and actual scalar input bytes. Count changes alone are not a cache
invalidation certificate; only the existing cost/observation budget decides. */
(define ordered_join_antipresence_batch_work (lambda (driver_rows lookup_rows target density row_ns seek_row_ns input_bytes)
	(begin
		(define visited (min driver_rows (/ target density)))
		(define batches (ordered_batch_count_estimate target visited))
		(define steps (membership_integer_log2_ceil_from (max 1 lookup_rows) 1 0))
		(+ (* batches (+ planner_membership_ordered_scan_invocation_ns
			planner_membership_scan_invocation_ns planner_membership_recset_startup_ns))
			(* visited (+ row_ns (* 3 planner_membership_recset_build_row_ns)
				planner_scalar_presence_probe_row_ns (* steps seek_row_ns)
				(* input_bytes planner_membership_broad_text_match_byte_ns)))))))

(define ordered_join_antipresence_choice (lambda (sources default_alias src remaining_sources condition output_exprs order_items offset limit planning_session tx)
	(if (or (nil? planning_session) (not (number? limit)) (<= limit 0)
		(not (number? offset)) (< offset 0)
		(ordered_join_lookup_values_required? remaining_sources default_alias output_exprs order_items)) nil
		(begin
			(define marker (ordered_join_antipresence_marker src remaining_sources condition tx))
			(define points (if (nil? marker) nil (ordered_join_antipresence_points sources default_alias src (car remaining_sources))))
			(define scalar (if (nil? points) nil (parameter_access_merge_work
				/* Driver-local WHERE terms run in the batch prefilter and again
				in the complete NULL-extended test. Charging the full WHERE twice
				covers that repeated work without weakening either boundary. */
				(map (merge (list output_exprs (list condition condition) (map sources source_join_expr) (map order_items car)))
					(lambda (expr) (parameter_access_scalar_work expr sources))))))
			(define statistics (if (nil? scalar) '() (map sources (lambda (source)
				(table_planner_statistics (table (source_schema source) false (source_storage_relation source) false tx))))))
			(define rows (map statistics (lambda (stats) (stats "row_count"))))
			(if (or (nil? scalar) (not (equal? (count rows) 2))
				(not (reduce statistics (lambda (known stats)
					(and known (expression_equal? (stats "has_read_program") false))) true))
				(not (reduce rows (lambda (known value) (and known (number? value) (>= value 0))) true))) nil
				(begin
					(define driver_rows (car rows))
					/* sql_bind_catalog_declarations already owns the actual original-T
					declaration guard. Do not add a public/nil-T metadata proof. */
					(define density (planner_estimate_planning_value (planner_unknown_selectivity_estimate) 0.1))
					(define visited (min driver_rows (/ (+ offset limit) density)))
					(define batches (ordered_batch_count_estimate (+ offset limit) visited))
					(define input_terms (parameter_access_input_terms (nth scalar 2)))
					(define input_bytes (parameter_access_input_bytes input_terms planning_session))
					(define row_ns (+ planner_membership_scan_row_ns
						(* (car scalar) planner_membership_expression_operation_row_ns)
						(* (nth scalar 1) planner_membership_broad_text_match_byte_ns)))
					(define on_work (parameter_access_scalar_work (source_join_expr (car remaining_sources)) sources))
					/* The native point search still compares keys along the RHS tree.
					Charge its actual population, declared byte work and the existing
					calibrated invocation overhead; do not equate output with visits. */
					(define seek_steps (membership_integer_log2_ceil_from (max 1 (cadr rows)) 1 0))
					(define seek_row_ns (+ (* (car on_work) planner_membership_expression_operation_row_ns)
						(* (nth on_work 1) planner_membership_broad_text_match_byte_ns)))
					/* The batch emits one direct scan_exists per visited key. Only the
					eager alternative runs the downstream LEFT reduction. Price the same
					operator here and when reconsidering the compiled access. */
					(define probe_cost (planner_cost_add (planner_direct_presence_probe_cost visited)
						(planner_cost 0 (* visited seek_steps seek_row_ns) 0 0 0 0 0 0 visited 0.35) visited 0.35))
					(define eager_probe_cost (planner_cost_add (planner_membership_downstream_probe_cost visited)
						/* The old complete LEFT reduction has no early anti-presence
						brake: an unknown duplicate class can require the entire RHS. */
						(planner_cost 0 (* visited (cadr rows) seek_row_ns) 0 0 0 0 0 0 visited 0.35) visited 0.35))
					(define eager (planner_cost_add eager_probe_cost
						(planner_cost planner_membership_ordered_scan_invocation_ns (* driver_rows row_ns)
							0 0 0 (* driver_rows planner_membership_recset_build_row_ns) (* driver_rows 4) 0 visited 0.35)
						visited 0.35))
					(define batch (planner_cost_add probe_cost
						(planner_cost (* batches (+ planner_membership_ordered_scan_invocation_ns
							planner_membership_scan_invocation_ns planner_membership_recset_startup_ns))
							(* visited row_ns) 0 0 0 (* visited 3 planner_membership_recset_build_row_ns)
							(* visited 12) 0 visited 0.35) visited 0.35))
					(define chosen (if (planner_cost_better? batch eager) "ordered_batch_accept" "ordered_postfilter"))
					(define cost (if (equal? chosen "ordered_batch_accept") batch eager))
					(define scalar_rows (if (equal? chosen "ordered_batch_accept") visited driver_rows))
					(planner_record_physical_decision (list
						(list "decision_id" (concat "ordered_antipresence:" (source_alias src)))
						(list "decision" "ordered_antipresence") (list "chosen" chosen)
						(list "reason" "complete_queue_vs_disjoint_acceptance_work")
						(list "inputs" (list (list "driver_rows" driver_rows) (list "lookup_rows" (cadr rows))
							(list "estimated_visited_rows" visited) (list "estimated_acceptance_source" "unknown_predicate_prior")
							(list "estimated_batches" batches)))
						(list "alternatives" (list
							(list (list "plan" "ordered_postfilter") (list "cost" (planner_cost_explain eager)))
							(list (list "plan" "ordered_batch_accept") (list "cost" (planner_cost_explain batch)))))) planning_session)
					(if (or (nil? input_bytes) (not (equal? chosen "ordered_batch_accept"))) nil
						(list chosen cost scalar_rows input_terms rows
							(* scalar_rows input_bytes planner_membership_broad_text_match_byte_ns) points
							(list (+ offset limit) density row_ns seek_row_ns)))))))))



/* Carrier costing happens at one scan-tree edge, but rejecting LEFT JOIN
sources may already sit in its continuation. Derive them from the complete
source catalog; exclude only the driver and the membership stage whose carrier
is being compared. acceptance_required_sources retains SQL NULL-extension
semantics and drops projection-only nullable lookups. */
(define membership_downstream_sources (lambda (sources driver_src membership)
	(filter (coalesceNil sources '()) (lambda (candidate)
		(and (not (equal? (source_alias candidate) (source_alias driver_src)))
			(not (and (stage_output_relation? (source_relation candidate))
				(equal? (stage_output_relation_id (source_relation candidate))
					(gs_id (nth membership 0))))))))))

/* Enumerate the exact semijoin carrier for an ordered two-source join whose
downstream lookup cannot multiply driver rows. This is a physical access-path
candidate: logical join order remains unchanged, while the filtered lookup is
projected back onto the ordered driver before scan_order applies Top-K. */
(define ordered_join_lookup_values_required? (lambda (remaining_sources default_alias output_exprs order_items)
	(if (empty_list? remaining_sources)
		false
		(begin
			(define lookup_alias (source_alias (car remaining_sources)))
			(or (reduce output_exprs (lambda (found expr)
				(or found (expr_refs_alias? default_alias lookup_alias expr))) false)
				(reduce order_items (lambda (found item)
					(or found (expr_refs_alias? default_alias lookup_alias item))) false))))))

/* scan_join_order owns its join-cost order, while the legacy Top-K lowerer is
driven by the source that supplies ORDER BY. Cost each alternative in its own
physical source order; reusing the scan operator's order here can turn a point
carrier into thousands of fictional downstream probes. */
(define ordered_join_legacy_cost_sources (lambda (sources order_items)
	(begin
		(define drivers (filter sources (lambda (src)
			(order_items_belong_to_source? src order_items))))
		(if (not (single_source? drivers))
			nil
			(begin
				(define driver (car drivers))
				(cons driver (filter sources (lambda (src)
					(not (equal? (source_alias src) (source_alias driver)))))))))))

(define ordered_join_projected_candidate_exact? (lambda (sources default_alias src lookup terms)
	(begin
		(define lookup_alias (source_alias lookup))
		(define driver_alias (source_alias src))
		(reduce terms (lambda (supported term)
			(begin
				(define aliases (join_hypergraph_expr_aliases
					default_alias (source_aliases sources) term))
				(and supported
					(or (empty_list? aliases)
						(or (and (single_source? aliases)
							(or (equal? (car aliases) lookup_alias)
								(equal? (car aliases) driver_alias)))
							(and (equal? (count aliases) 2)
								(and (contains? aliases lookup_alias)
									(and (contains? aliases driver_alias)
										(not (nil? (union_semijoin_equal_parts src lookup term))))))))))) true))))

(define ordered_join_projected_candidate (lambda (sources default_alias src remaining_sources condition order_items offset limit planning_session tx)
	(if (or (not (single_source? remaining_sources))
		(or (source_outer? src)
			(or (source_outer? (car remaining_sources))
				(source_unique_point_condition? src condition))))
		nil
		(begin
			(define lookup (car remaining_sources))
			(define terms (merge (list
				(split_and_terms (coalesceNil condition true))
				(split_and_terms (coalesceNil (source_join_expr src) true))
				(split_and_terms (coalesceNil (source_join_expr lookup) true)))))
			(define edge_columns (candidate_recset_edge_columns
				sources default_alias lookup src terms))
			(define exact (ordered_join_projected_candidate_exact?
				sources default_alias src lookup terms))
			(define lookup_input_rows (planner_source_row_count lookup))
			(define driver_input_rows (planner_source_row_count src))
			(define lookup_condition (candidate_recset_local_condition
				sources default_alias (source_alias lookup) terms true))
			(define lookup_estimate (if (and (number? lookup_input_rows)
				(not (empty_list? (car edge_columns))))
				(planner_source_filter_estimate lookup lookup_condition 512 tx planning_session)
				nil))
			(define lookup_rows (if (nil? lookup_estimate) nil
				(planner_estimated_matching_rows lookup_estimate
					lookup_input_rows lookup_input_rows)))
			(define requested_rows (if (number? (planner_literal_value limit planning_session))
				(+ (coalesceNil (planner_literal_value offset planning_session) 0)
					(planner_literal_value limit planning_session)) nil))
			(if (or (empty_list? (car edge_columns))
				(or (not (number? lookup_rows))
					(or (not (number? driver_input_rows))
						(or (not (number? requested_rows)) (<= requested_rows 0)))))
				nil
				(begin
					(define lookup_work (membership_source_work_profile
						lookup lookup_condition true planning_session))
					(define work (merge (list lookup_work (list
						(list (quote membership_candidate_input_rows) lookup_input_rows)
						(list (quote membership_candidate_estimated_rows) lookup_rows)
						(list (quote membership_candidate_probe_branches) 1)
						(list (quote membership_candidate_cache_backed) false)
						(list (quote membership_driver_input_rows) driver_input_rows)
						(list (quote membership_driver_rows) requested_rows)
						(list (quote membership_driver_scan_invocations) 1)
						(list (quote membership_driver_filter_columns) 0)
						(list (quote membership_driver_map_columns) 0)
						(list (quote membership_driver_expression_operations) 0)
						(list (quote membership_order_limit_driver) true)
						(list (quote membership_ordered_scan_invocations) 0)
						(list (quote membership_order_limit) (planner_literal_value limit planning_session))
						(list (quote membership_order_offset) (coalesceNil (planner_literal_value offset planning_session) 0))
						(list (quote membership_downstream_probe_branches) 0)))))
					/* membership_projection_cost owns scans and row work. This join
					carrier additionally constructs a recset_project_join boundary;
					charge its Costgen-calibrated fixed startup exactly once. */
					(define candidate_cost (planner_cost_add
						(membership_projection_cost
							lookup_input_rows lookup_rows requested_rows work)
						(planner_recset_carrier_cost 0 0) requested_rows 0.65))
					(define driver_cost (membership_ordered_driver_probe_cost
						lookup_input_rows lookup_rows requested_rows work))
					(define batch_cost (ordered_batch_accept_cost work))
					(define lookup_cols (extract_columns_for_alias lookup lookup_condition))
					/* The ordered consumer needs keys only. A shared lookup must
					project them on its workers instead of exporting row addresses. */
					(define lookup_keys (quoted_runtime_list (car edge_columns)))
					(define lookup_recset (compile_scan_plan (quote scan_recset)
						(physical_query_tx_symbol)
						(source_table_expr lookup)
						(cons (quote list) lookup_cols)
						(list (quote lambda)
							(map lookup_cols (lambda (col)
								(scan_callback_symbol_for_alias (source_alias lookup) col)))
							(lower_column_expr_for_alias lookup lookup_condition))
						lookup_keys))
					(define carrier (list (quote recset_project_join)
						(physical_query_tx_symbol) lookup_recset lookup_keys
						(source_table_expr src)
						(quoted_runtime_list (cadr edge_columns))))
					(list carrier candidate_cost driver_cost lookup_rows
						(membership_projected_driver_rows lookup_input_rows lookup_rows
							driver_input_rows work)
						lookup_condition lookup_estimate exact batch_cost)))))))

(define choose_ordered_join_projected_candidate (lambda (sources default_alias src remaining_sources condition order_items offset limit planning_session tx)
	(begin
		(define candidate (ordered_join_projected_candidate
			sources default_alias src remaining_sources condition order_items offset limit
			planning_session tx))
		(if (nil? candidate)
			nil
			(begin
				(define decision_id (concat "ordered_join_carrier:"
					(source_alias src) ":" (source_alias (car remaining_sources))))
				(define normal_choice (car (reduce (list
					(list "ordered_postfilter" (nth candidate 2))
					(list "ordered_batch_accept" (nth candidate 8)))
					(lambda (best alternative)
						(if (planner_cost_better? (cadr alternative) (cadr best))
							alternative best))
					(list "projected_candidate_keyset" (nth candidate 1)))))
				(define chosen (planner_physical_choice decision_id normal_choice
					(list "projected_candidate_keyset" "ordered_postfilter" "ordered_batch_accept")
					planning_session))
				(define forced (planner_physical_override decision_id planning_session))
				(define lookup (car remaining_sources))
				(define lookup_input_rows (planner_source_row_count lookup))
				/* Cache guards execute outside the optimized query lambda. Sampling a
				large unindexed lookup there can cost more than either physical path, so
				follow the membership planner's value-of-information budget and guard only
				choices whose worst alternative is itself expensive enough to justify it. */
				(define runtime_choice_risky (> (max
					(qassoc_get (nth candidate 1) (quote total_ns) 0)
					(qassoc_get (nth candidate 2) (quote total_ns) 0))
					planner_adaptive_observation_budget_ns))
				(if runtime_choice_risky
					(begin
						(define runtime_rows (query_scoped_source_filter_estimate_expr
							lookup (nth candidate 5) 512 (nth candidate 6)))
						(planner_record_guard_condition (list (quote equal?)
							(list (quote planner_estimated_matching_rows)
								runtime_rows lookup_input_rows lookup_input_rows)
							(nth candidate 3)) planning_session "cost"))
					nil)
				(planner_record_physical_decision (list
					(list "decision_id" decision_id)
					(list "decision" "ordered_join_carrier")
					(list "decision_site" "ordered_join_stream")
					(list "chosen" chosen)
					(list "normally_chosen" normal_choice)
					(list "selection" (if (nil? forced) "cost" "calibration_override"))
					(list "reason" (if (nil? forced) "lowest_total_ns" "calibration_override"))
					(list "inputs" (list
						(list "candidate_input_rows" lookup_input_rows)
						(list "candidate_rows" (nth candidate 3))
						(list "projected_driver_rows" (nth candidate 4))
						(list "driver_input_rows" (planner_source_row_count src))
						(list "carrier_exact" (nth candidate 7))))
					(list "alternatives" (list
						(list (list "plan" "projected_candidate_keyset")
							(list "cost" (planner_cost_explain (nth candidate 1))))
						(list (list "plan" "ordered_postfilter")
							(list "cost" (planner_cost_explain (nth candidate 2))))
						(list (list "plan" "ordered_batch_accept")
							(list "cost" (planner_cost_explain (nth candidate 8)))))))
					planning_session)
				(if (equal? chosen "projected_candidate_keyset")
					(list (car candidate) (nth candidate 7)) nil))))))

/* The ordered root remains the storage driver while its continuation may emit
zero, one, or many complete values. stream_window_reduce owns SQL OFFSET/LIMIT
over those values, so neither driver cardinality nor a scalar-purpose tag can
move the window to the wrong tree level. */
(define scan_join_order_column_ref_using (lambda (sources default_alias expr)
	(reduce (produceN (count sources)) (lambda (found index)
		(if (not (nil? found))
			found
			(begin
				(define src (nth sources index))
				(define col (direct_column_name_for_alias src expr))
				(if (nil? col) nil (list index col))))) nil)))

(define scan_join_order_join_clause (lambda (sources current_index term)
	(begin
		(define current (nth sources current_index))
		(reduce (produceN current_index) (lambda (found previous_index)
			(if (not (nil? found))
				found
				(begin
					(define parts (scan_join_order_equal_parts
						(nth sources previous_index) current term))
					(if (nil? parts) nil
						(if (equal? (count parts) 3)
							(list previous_index (cadr parts) (car parts) (nth parts 2))
							(list previous_index (cadr parts) (car parts))))))) nil))))

(define scan_join_order_terms (lambda (sources plan final_condition)
	(merge_unique (list
		(split_and_terms (coalesceNil final_condition true))
		(merge (map sources (lambda (src)
			(split_and_terms (coalesceNil (source_join_expr src) true)))))
		(map (join_optimizer_tree_predicates plan) join_order_pred_expr)))))

/* Resolve the aliases of each predicate once for this join order.
Predicates without aliases belong to the driver. Multi-source predicates
remain available to the join and residual checks below. */
(define scan_join_order_local_terms (lambda (sources default_alias terms) (begin
	(define aliases (join_hypergraph_alias_index (source_aliases sources)))
	(define owners (map terms (lambda (term)
		(list term (join_hypergraph_expr_aliases_using default_alias aliases term)))))
	(mapIndex sources (lambda (index src)
		(map (filter owners (lambda (pair) (begin
			(define refs (cadr pair))
			(or (and (empty_list? refs) (equal? index 0))
				(and (single_source? refs) (equal? (car refs) (source_alias src)))))))
			car))))))

(define scan_join_order_refs_for_exprs (lambda (sources default_alias exprs)
	(merge (map (produceN (count sources)) (lambda (index)
		(begin
			(define src (nth sources index))
			(map (join_cols_for_alias sources default_alias (source_alias src) exprs)
				(lambda (col) (list index col)))))))))

/* scan_join_order is a left-deep physical pipeline. It may consume a logical
tree only when that tree already has the same structure; the lowerer must never
flatten or reorder a bushy plan to make the operator applicable. */
(define scan_join_order_tree_compatible? (lambda (tree)
	(match tree
		((symbol join-leaf) _alias _predicates) true
		((quote join-leaf) _alias _predicates) true
		((symbol join-leaf) _alias) true
		((quote join-leaf) _alias) true
		((symbol join-node) kind left right _predicates)
		(and (equal? kind (quote inner))
			(and (scan_join_order_tree_compatible? left)
				(single_source? (join_optimizer_tree_aliases right))))
		((quote join-node) kind left right predicates)
		(scan_join_order_tree_compatible?
			(list (symbol "join-node") kind left right predicates))
		_ false)))

(define scan_join_order_ref_params (lambda (sources refs)
	(map refs (lambda (ref)
		(symbol (concat (source_alias (nth sources (car ref))) "." (cadr ref)))))))

(define scan_join_order_order_entry (lambda (sources default_alias terms item)
	(match item
		'(expr _dir) (begin
			(define driver (car sources))
			(define direct_ref (scan_join_order_column_ref_using sources default_alias expr))
			(define equivalent (if (and (not (nil? direct_ref))
				(equal? (car direct_ref) 0)) nil
				(reduce terms (lambda (found term)
					(coalesceNil found (join_term_driver_equivalent driver expr term))) nil)))
			(define ref (if (nil? equivalent) direct_ref
				(scan_join_order_column_ref_using sources default_alias equivalent)))
			(if (nil? ref)
				nil
				(list ref (car (order_relations_for_source
					(nth sources (car ref)) (list item))))))
		_ nil)))

/* Cost the established two-table carrier without constructing its RecSet AST.
This keeps physical enumeration side-effect free until the outer cost decision
has selected a lowerer. */
(define ordered_join_projected_candidate_cost (lambda (sources default_alias src remaining_sources condition order_items offset limit planning_session tx)
	(if (or (not (single_source? remaining_sources))
		(or (source_outer? src)
			(or (source_outer? (car remaining_sources))
				(source_unique_point_condition? src condition))))
		nil
		(begin
			(define lookup (car remaining_sources))
			(define terms (merge (list
				(split_and_terms (coalesceNil condition true))
				(split_and_terms (coalesceNil (source_join_expr src) true))
				(split_and_terms (coalesceNil (source_join_expr lookup) true)))))
			(define edge_columns (candidate_recset_edge_columns
				sources default_alias lookup src terms))
			(define exact (ordered_join_projected_candidate_exact?
				sources default_alias src lookup terms))
			(define lookup_input_rows (planner_source_row_count lookup))
			(define driver_input_rows (planner_source_row_count src))
			(define lookup_condition (candidate_recset_local_condition
				sources default_alias (source_alias lookup) terms true))
			(define lookup_estimate (if (and (number? lookup_input_rows)
				(not (empty_list? (car edge_columns))))
				(planner_source_filter_estimate lookup lookup_condition 512 tx planning_session)
				nil))
			(define lookup_rows (if (nil? lookup_estimate) nil
				(planner_estimated_matching_rows lookup_estimate
					lookup_input_rows lookup_input_rows)))
			(define requested_rows (if (number? (planner_literal_value limit planning_session))
				(+ (coalesceNil (planner_literal_value offset planning_session) 0)
					(planner_literal_value limit planning_session)) nil))
			(if (or (empty_list? (car edge_columns))
				(or (not (number? lookup_rows))
					(or (not (number? driver_input_rows))
						(or (not (number? requested_rows)) (<= requested_rows 0)))))
				nil
				(begin
					(define lookup_work (membership_source_work_profile
						lookup lookup_condition true planning_session))
					(define work (merge (list lookup_work (list
						(list (quote membership_candidate_input_rows) lookup_input_rows)
						(list (quote membership_candidate_estimated_rows) lookup_rows)
						(list (quote membership_candidate_probe_branches) 1)
						(list (quote membership_candidate_cache_backed) false)
						(list (quote membership_driver_input_rows) driver_input_rows)
						(list (quote membership_driver_rows) requested_rows)
						(list (quote membership_driver_scan_invocations) 1)
						(list (quote membership_driver_filter_columns) 0)
						(list (quote membership_driver_map_columns) 0)
						(list (quote membership_driver_expression_operations) 0)
						(list (quote membership_order_limit_driver) true)
						(list (quote membership_ordered_scan_invocations) 0)
						(list (quote membership_order_limit) (planner_literal_value limit planning_session))
						(list (quote membership_order_offset) (coalesceNil (planner_literal_value offset planning_session) 0))
						(list (quote membership_downstream_probe_branches) 0)))))
					/* Match ordered_join_projected_candidate: the projected join owns
					a physical RecSet-carrier startup beyond its scan and row work. */
					(define candidate_cost (planner_cost_add
						(membership_projection_cost
							lookup_input_rows lookup_rows requested_rows work)
						(planner_recset_carrier_cost 0 0) requested_rows 0.65))
					(define driver_cost (membership_ordered_driver_probe_cost
						lookup_input_rows lookup_rows requested_rows work))
					(define batch_cost (ordered_batch_accept_cost work))
					(define projected_rows (membership_projected_driver_rows
						lookup_input_rows lookup_rows driver_input_rows work))
					/* Keep the probe cardinality aligned with the selected legacy carrier.
					The projected candidate touches projected_rows driver records. The
					ordered post-filter must instead visit enough driver rows to find the
					requested hits; cross-table anti-correlation can make that the complete
					driver even when the final join cardinality is tiny. */
					(define ordered_visited_rows (membership_expected_driver_rows_visited
						lookup_input_rows lookup_rows requested_rows work))
					(define best (reduce (list
						(list batch_cost ordered_visited_rows)
						(list driver_cost ordered_visited_rows))
						(lambda (current alternative)
							(if (planner_cost_better? (car alternative) (car current))
								alternative current))
						(list candidate_cost projected_rows)))
					(list (car best) (cadr best)
						(and exact (equal? (car best) candidate_cost)))))))))

/* Enumerate metadata only. No scan, RecSet, keytable or callback AST is built
until the caller has selected this physical alternative. */
(define scan_join_order_spec (lambda (all_sources plan default_alias consumer_exprs final_condition order_items offset_value limit_value stages facts unordered_reduce)
	/* A retained stage or a non-left-deep plan excludes this operator
	before costing. Do not sample filters for an ineligible join tree. */
	(if (or (not (empty_list? stages)) (not (scan_join_order_tree_compatible? plan))) nil (begin
		(define sources (join_optimizer_sources_for_order all_sources
			(join_optimizer_tree_aliases plan)))
		(define planning_session (planner_context_session facts))
		(define planning_tx (planner_context_tx facts))
		(define offset (coalesceNil
			(qassoc_get facts (quote join_order_planning_offset) nil)
			(coalesceNil (planner_literal_value offset_value) 0)))
		(define limit (coalesceNil
			(qassoc_get facts (quote join_order_planning_limit) nil)
			(coalesceNil (planner_literal_value limit_value) -1)))
		(define limit_partition_columns
			(qassoc_get facts (quote limit_partition_columns) 0))
		(define terms (scan_join_order_terms sources plan final_condition))
		/* Keep the original predicate beside each recognized clause. The
		residual proof must use the exact same matches as the scan. */
		(define matches (map (produceN (- (count sources) 1)) (lambda (raw_index)
			(filter (map terms (lambda (term)
				(list term (scan_join_order_join_clause sources (+ raw_index 1) term))))
				(lambda (pair) (not (nil? (cadr pair))))))))
		(define joins (map matches (lambda (group) (map group cadr))))
		/* Batch projections compare raw keys. A compiled key order must
		stay on the sorted stream, including during calibration. */
		(define raw_keys (reduce joins (lambda (raw group)
			(and raw (reduce group (lambda (ok clause)
				(and ok (equal? (count clause) 3))) true))) true))
		(define consumed_join_terms (map (merge matches) car))
		(define local_terms (scan_join_order_local_terms sources default_alias terms))
		(define all_local_terms (merge local_terms))
		/* Consuming a predicate requires structural expression identity. SQL
		truth coercion would let a local TRUE consume any nonempty expression. */
		(define consumed_terms (make_structural_index
			(merge (list consumed_join_terms all_local_terms)) (list terms)))
		(define residual_terms (filter terms (lambda (term)
			(nil? (consumed_terms term)))))
		(define order_entries (map order_items (lambda (item)
			(scan_join_order_order_entry sources default_alias terms item))))
		/* Some partitioned inputs publish a cold scan estimate before the
		first statistics snapshot. Use that lock-free estimate for both
		physical alternatives, without changing logical plan cache guards. */
		(define source_rows (map sources (if (nil? (qassoc_get facts 'count_run_arm nil))
			planner_source_row_count
			(lambda (src) (begin
				(define rows (planner_source_row_count src))
				(if (and (number? rows) (equal? rows 0) (source_is_native_table? src))
					(scan_estimate (table (source_schema src) false (source_storage_relation src) false nil))
					rows))))))
		(define known_rows (reduce source_rows (lambda (known rows)
			(and known (number? rows))) true))
		(define input_rows (if known_rows (reduce source_rows + 0) nil))
		/* Driver selectivity is only an ORDER/LIMIT property. In particular, do
		not inspect session-dependent predicates while costing unordered joined
		aggregation: those plans are cached before an execution session exists. */
		(define ordered_window (and (>= limit 0) (not (empty_list? order_items))))
		(define filtered_rows (if (and ordered_window known_rows)
			(map (produceN (count sources)) (lambda (index)
				(begin
					(define src (nth sources index))
					(define base_rows (nth source_rows index))
					(define local_condition
						(combine_where_terms (nth local_terms index) true))
					(if (equal? local_condition true)
						base_rows
						/* The clamped estimate is identically one for a population
						of at most one row. Sampling cannot affect this cost, so do
						not introduce a dependency on an irrelevant session value.
						Table-statistics guards still protect against data growth. */
						(if (<= base_rows 1) 1
							(begin
								(define estimate
									(planner_source_filter_estimate src local_condition 512
										planning_tx planning_session))
								(max 1 (planner_estimated_matching_rows estimate
									base_rows base_rows)))))))) nil))
		/* A local driver predicate is only the first acceptance stage. Every
		later input may reject the driver row as well, so price ordered braking
		from the product of the independently estimated inner selectivities.
		This keeps a selective exact carrier competitive when join matches are
		rare, while an almost-unfiltered FK lookup remains a cheap batch probe. */
		(define inner_acceptance (if (and ordered_window
			(not (empty_list? filtered_rows)))
			(reduce (produceN (- (count sources) 1)) (lambda (acceptance offset_index)
				(begin
					(define index (+ offset_index 1))
					(define base_rows (nth source_rows index))
					(define matching_rows (nth filtered_rows index))
					/* A lookup row can cover at most one driver row when the
					equality spans a unique driver key. Bound acceptance by
					that coverage as well as by local lookup selectivity. */
					(define driver_keys (map (filter (nth joins offset_index)
						(lambda (clause) (equal? (car clause) 0))) cadr))
					(define population (if (and (> (car filtered_rows) base_rows)
						(not (empty_list? driver_keys))
						(planner_columns_unique? (car sources) driver_keys))
						(car filtered_rows) base_rows))
					(* acceptance (if (<= population 0) 0
						(min 1 (/ matching_rows population)))))) 1)
			nil))
		(define accepted_driver_target (if (and (number? inner_acceptance)
			(> inner_acceptance 0))
			(/ (+ offset limit) inner_acceptance)
			(if (number? inner_acceptance) (car source_rows) nil)))
		(define driver_rows (if (and ordered_window (not (empty_list? filtered_rows)))
			(planner_ordered_driver_rows_visited (car source_rows) (car filtered_rows)
				accepted_driver_target) nil))
		(define inner_rows (if (and ordered_window (not (empty_list? source_rows)))
			(reduce (cdr source_rows) + 0) nil))
		(define joined_rows (qassoc_get facts (quote join_estimated_rows) nil))
		(define scan_invocations (physical_join_tree_scan_invocations plan all_sources 1))
		(define probe_rows (if (number? scan_invocations)
			(max 0 (- scan_invocations 1)) nil))
		(define output_rows (if (and (equal? limit_partition_columns 0)
			(and (number? limit) (>= limit 0)))
			(min (coalesceNil joined_rows limit) (+ offset limit)) joined_rows))
		/* Local filters, join keys and order expressions are consumed inside
		scan_join_order. Keep only values read by the downstream mapper live in its
		tuples; carrying the complete scan recipe defeats late materialization. */
		(define map_refs (scan_join_order_refs_for_exprs sources default_alias consumer_exprs))
		(define map_width (count map_refs))
		(define window_supported (and ordered_window
			(and (number? limit_partition_columns)
				(and (>= limit_partition_columns 0)
					(<= limit_partition_columns (count order_entries))))))
		(define reduce_supported (and unordered_reduce
			(and (equal? offset 0) (and (equal? limit -1) (empty_list? order_items)))))
		(define supported (and (>= (count sources) 2)
			(number? input_rows) (number? joined_rows) (number? probe_rows) (number? offset)
			(or window_supported reduce_supported)
			(reduce sources (lambda (ok src)
				(and ok (source_is_base_table? src) (not (source_outer? src)))) true)
			(reduce joins (lambda (ok clauses)
				(and ok (not (empty_list? clauses)))) true)
			(reduce order_entries (lambda (ok entry)
				(and ok (not (nil? entry)))) true)))
		(if (not supported)
			nil
			(list
				(list (quote sources) sources)
				(list (quote joins) joins)
				(list (quote local_terms) local_terms)
				(list (quote residual) (combine_where_terms residual_terms true))
				(list (quote order_entries) order_entries)
				(list (quote map_refs) map_refs)
				(list 'source_rows source_rows)
				(list (quote input_rows) input_rows)
				(list (quote driver_rows) driver_rows)
				(list (quote inner_rows) inner_rows)
				(list (quote probe_rows) probe_rows)
				(list (quote joined_rows) joined_rows)
				(list (quote output_rows) output_rows)
				(list (quote map_width) map_width)
				(list (quote table_count) (count sources))
				(list (quote offset) (coalesceNil offset_value 0))
				(list (quote limit) (coalesceNil limit_value -1))
				(list (quote limit_partition_columns) limit_partition_columns)
				(list (quote cost) (planner_scan_join_order_cost
					input_rows probe_rows joined_rows (count sources)
					output_rows map_width))
				(list (quote batched_probe_cost) (if (and raw_keys (number? driver_rows))
					(planner_scan_join_order_batched_probe_cost driver_rows
						(count sources) (+ offset limit) map_width) nil))))))))


(define join_ordered_streaming_limit_legacy_plan (lambda (schema all_sources plan default_alias output_exprs needed_exprs final_condition order_items offset_value limit_value stages facts value_builder reduce_expr neutral_expr)
	(begin
		(define ordered_aliases (join_optimizer_tree_aliases plan))
		(define ordered_sources (join_optimizer_sources_for_order all_sources ordered_aliases))
		(define src (car ordered_sources))
		(define remaining_sources (cdr ordered_sources))
		(define alias (source_alias src))
		(define planning_session
			(qassoc_get facts (quote physical_planning_session) nil))
		/* Invocation controls remain executable even when costing observes their
		current values. Unknown observations must not become an unlimited scan. */
		(define offset (coalesceNil offset_value 0))
		(define limit (coalesceNil limit_value -1))
		(define planning_offset (planner_literal_value offset planning_session))
		(define planning_limit (planner_literal_value limit planning_session))
		(define target (if (and (number? planning_offset) (number? planning_limit))
			(if (< planning_limit 0) -1 (+ planning_offset planning_limit)) nil))
		(define runtime_target
			(list (quote if) (list (quote <) limit 0) -1
				(list (quote +) offset limit)))
		(define acceptance_probe_work_rows (coalesceNil
			(probe_limit_work_rows limit planning_session)
			(if (and (number? target) (>= target 0)) target nil)))
		/* The ordered driver is consumed here. Preserve the optimizer's remaining
		subtree instead of rebuilding a left-deep tree from the source catalog. */
		(define remaining_plan (join_optimizer_tree_without_aliases
			plan (list (source_alias src))))
		(define raw_condition_parts (physical_partition_condition
			default_alias src remaining_sources final_condition))
		(define raw_condition (combine_where
			(source_join_expr src) (nth raw_condition_parts 0)))
		(define order_parts (split_order_items_for_join_driver
			ordered_sources default_alias src order_items stages final_condition '()))
		(define driver_order_items (nth order_parts 0))
		(define remaining_order_items (nth order_parts 1))
		(define projected_join_choice (if (and (number? target) (>= target 0)
			(downstream_sources_at_most_one_driver_row?
				ordered_sources default_alias final_condition stages))
			(choose_ordered_join_projected_candidate all_sources default_alias src
				remaining_sources final_condition driver_order_items offset_value limit_value
				planning_session (planner_context_tx facts))
			nil))
		(define projected_join_carrier (if (nil? projected_join_choice)
			nil (car projected_join_choice)))
		(define projected_join_exact (if (nil? projected_join_choice)
			false (cadr projected_join_choice)))
		(define membership (driver_membership_for_source src raw_condition))
		/* A RecSet batch represents driver membership, not join multiplicity. The
		consumer is therefore available exactly when the remaining join tree is a
		chain of 0:1/1:1 lookups. Predicate complexity is deliberately not a gate:
		the ordinary expression and probe lowerers run inside the smaller batch. */
		(define allow_ordered_batch (and (not (nil? membership))
			(and (number? target) (>= target 0)
				(and (not (empty_list? driver_order_items))
					(and (ordered_batch_stage_supported? (nth membership 0))
						(and (not (expr_refs_stage_output_alias? final_condition))
							(downstream_sources_at_most_one_driver_row?
								ordered_sources default_alias final_condition stages)))))))
		(define membership_plan (if (nil? membership) nil
			(recset_project_join_plan_for_membership_using src membership
				(if (query_limit_active? offset_value limit_value) (quote order_limit) (quote filter))
				(if (query_limit_active? offset_value limit_value)
					(probe_limit_work_rows limit_value planning_session) nil)
				allow_ordered_batch
				false
				(prefiltered_driver_recset_expr_for_membership
					src (source_table_expr_using stages src nil) raw_condition membership)
				(+ (count (acceptance_required_sources
					remaining_sources default_alias final_condition))
					(count (expr_probe_stages final_condition)))
				(count (expr_probe_stages final_condition))
				true
				(quote ordered_join_stream) planning_session (planner_context_tx facts))))
		(define membership_strategy (if (nil? membership_plan) nil (car membership_plan)))
		(define antipresence_conditions (merge (list (split_and_terms final_condition)
			(merge (map ordered_sources (lambda (source) (split_and_terms (coalesceNil (source_join_expr source) true))))))))
		(define antipresence (if (and (nil? membership) (empty_list? stages)
			(not (empty_list? driver_order_items)) (empty_list? remaining_order_items)
			/* A physical tree may retain additional predicates. This descriptor
			cannot omit a condition that its original ON/WHERE does not own. */
			(reduce (split_and_terms (join_optimizer_node_condition (join_optimizer_tree_predicates plan)))
				(lambda (covered term) (and covered (or (expression_equal? term true)
					(not (nil? (find antipresence_conditions (lambda (candidate) (expression_equal? term candidate)) nil)))))) true))
			(ordered_join_antipresence_choice ordered_sources default_alias src remaining_sources
				final_condition output_exprs order_items offset limit planning_session (planner_context_tx facts)) nil))
		(define antipresence_batch (and (not (nil? antipresence))
			(equal? (car antipresence) "ordered_batch_accept")))
		(define use_batch_accept (or antipresence_batch (equal? membership_strategy "ordered_batch_accept")))

		/* A scalar truth carrier over the complete driver would defeat adaptive
		batching. When the batch alternative wins, keep the scalar marker in the
		predicate and lower it with the batch cardinality inside scan_recset. */
		(define scalar_plan (if use_batch_accept nil
			(physical_scalar_truth_plan
				all_sources src default_alias final_condition acceptance_probe_work_rows
				(planner_source_row_count src) stages planning_session)))
		(define scalar_carrier (physical_scalar_truth_plan_carrier scalar_plan))
		(define scalar_probe (physical_scalar_truth_plan_probe scalar_plan))
		(define carrier_condition (rewrite_physical_scalar_truth_plan scalar_plan final_condition))
		(define carrier_needed_exprs (rewrite_physical_scalar_truth_plan scalar_plan needed_exprs))
		/* If the exact carrier already proves every lookup predicate and no lookup
		column reaches projection, the lookup is semantically dead after the carrier
		is built. Keeping it would repeat the filtered relation scan for each Top-K
		row even though the projected RecSet already proved existence. */
		(define projected_join_lookup_output_required
			(ordered_join_lookup_values_required?
				remaining_sources default_alias output_exprs remaining_order_items))
		(define projected_join_projection_elidable (and projected_join_exact
			(and (empty_list? remaining_order_items)
				(not projected_join_lookup_output_required))))
		(if (nil? projected_join_choice)
			true
			(planner_record_physical_decision (list
				(list "decision_id" (concat "ordered_join_projection:" alias))
				(list "decision" "ordered_join_projection")
				(list "decision_site" "ordered_join_stream")
				(list "chosen" (if projected_join_projection_elidable
					"carrier_only" "lookup_projection"))
				(list "reason" (if projected_join_projection_elidable
					"carrier_proves_lookup" "lookup_values_or_order_required"))
				(list "inputs" (list
					(list "carrier_exact" projected_join_exact)
					(list "lookup_output_required" projected_join_lookup_output_required)
					(list "remaining_order_items" (count remaining_order_items)))))
				planning_session))
		(define condition_parts (physical_partition_condition
			default_alias src remaining_sources carrier_condition))
		(define local_condition (nth condition_parts 0))
		(define condition (combine_where (source_join_expr src) local_condition))
		(define membership_table_expr (if (and
			(not (nil? membership_plan))
			(or (equal? membership_strategy "candidate_keyset")
				(equal? membership_strategy "prefiltered_candidate_keyset")))
			(cadr membership_plan)
			nil))
		/* An ordered driver probe owns one immutable RHS key index. Reuse the
		same carrier representation as the single-source lowerer so join reordering
		cannot turn this alternative into one relational subscan per driver row. */
		(define membership_keysets (if (and (not (nil? membership))
			(equal? membership_strategy "driver_order_membership_probe"))
			(membership_keyset_bindings (list membership))
			'()))
		(define use_membership_keyset (not (empty_list? membership_keysets)))
		(define effective_membership (if (or use_batch_accept
			(not (nil? membership_table_expr))) membership nil))
		/* The join tree can also carry the driver's membership term. Once its
		projected keys select the driver, a second copy would probe the same
		producer inside every downstream join. Keep all other tree predicates. */
		(define remaining_condition (combine_where
			(nth condition_parts 2)
			(strip_driver_membership_for_source src
				(join_optimizer_node_condition (join_optimizer_tree_predicates plan))
				(if (nil? membership_table_expr) nil membership))))
		(define effective_condition (if use_membership_keyset
			(replace_driver_membership_keyset_markers condition membership_keysets)
			(strip_driver_membership_for_source src condition effective_membership)))
		/* The node-local physical choice is final. A full or driver-prefiltered
		candidate keyset becomes the ordered carrier. A driver-probe choice keeps the
		base table ordered and replaces a supported direct-column marker with the
		query-scoped key index; unsupported computed keys retain the established probe
		fallback and its separately calibrated cost. */
		(define filter_condition (physical_numeric_in_intervals src effective_condition planning_session))
		/* Stage-output column references require a relational source and cannot be
		read directly from the driver callback. Scalar/EXISTS probe markers are not
		deferred: lowering them at batch cardinality is the purpose of this path. */
		(define defer_complex_acceptance
			(expr_refs_stage_output_alias? remaining_condition))
		/* Acceptance runs before OFFSET/LIMIT and therefore contains only joins
		which can reject a driver row. Projection-only nullable lookups belong to
		the map callback after the native window and must not be probed twice. */
		(define acceptance_sources (if defer_complex_acceptance '()
			(acceptance_required_sources remaining_sources default_alias remaining_condition)))
		(define acceptance_aliases (map acceptance_sources source_alias))
		(define removed_acceptance_aliases (filter (map remaining_sources source_alias)
			(lambda (candidate) (not (contains? acceptance_aliases candidate)))))
		(define acceptance_plan (join_optimizer_tree_without_aliases
			remaining_plan removed_acceptance_aliases))
		(define acceptance_needed_exprs (merge (list
			(list (if antipresence_batch final_condition remaining_condition))
			(source_join_exprs acceptance_sources))))
		(define acceptance_probe (if antipresence_batch
			(ordered_join_antipresence_probe all_sources default_alias (car remaining_sources)
				(nth antipresence 6) final_condition acceptance_probe_work_rows)
			defer_complex_acceptance true
			(if (empty_list? acceptance_sources)
				(lower_column_expr_for_join_truth_context
					all_sources default_alias remaining_condition acceptance_probe_work_rows)
				(build_join_scan_reduce_using_recipe
					schema all_sources acceptance_plan default_alias acceptance_needed_exprs remaining_condition true
					/* This is EXISTS over complete rows, not LIMIT 1 on the first
					scan node. A driver candidate may have an early rejecting child and
					a later accepting child; only the outer ordered scan is allowed to
					brake after enough candidates have passed this complete reduction. */
					'() 0 -1 true acceptance_probe_work_rows nil stages
					(list (quote lambda) (list (quote _accepted) (quote _row)) true)
					false
					(list (quote lambda) (list (quote accepted) (quote shard_accepted))
						(list (quote or) (quote accepted) (quote shard_accepted)))
					nil facts))))
		(define filtercols (merge_unique (list
			(join_cols_for_alias all_sources default_alias alias (list effective_condition)))))
		(define filter_expr (list (quote lambda)
			(map filtercols (lambda (col) (scan_callback_symbol_for_alias alias col)))
			(lower_column_expr_for_join_truth_context
				all_sources default_alias filter_condition acceptance_probe_work_rows)))
		(define acceptance_cols (join_cols_for_alias all_sources default_alias alias acceptance_needed_exprs))
		(define acceptance_expr (list (quote lambda)
			(map acceptance_cols (lambda (col) (scan_callback_symbol_for_alias alias col)))
			acceptance_probe))
		(define batch_filter (if use_batch_accept
			(ordered_batch_filter_expr all_sources default_alias src condition
				(if (nil? membership) '() (list membership)) '() acceptance_probe_work_rows acceptance_cols acceptance_probe
				planning_session)
			nil))
		(if (and use_batch_accept (nil? batch_filter))
			(neumann_fail "build_queryplan" "chosen ordered batch membership has no executable filter")
			true)
		(define projection_probe_work_rows (coalesceNil
			(probe_limit_work_rows limit_value planning_session)
			acceptance_probe_work_rows))
		(define value (value_builder projection_probe_work_rows scalar_probe))
		/* The value may already emit to an enclosing window. Reuse the common
		collision-free parameter owner so this window cannot capture that input. */
		(define emit_value (queryplan_callable_parameter (queryplan_code_symbols value) 0))
		(define row_expr (list (quote stream_emit) emit_value value))
		(define mapcols (join_cols_for_alias all_sources default_alias alias carrier_needed_exprs))
		(define projection (if (or projected_join_projection_elidable antipresence_batch)
			row_expr
			(build_join_scan_pipeline_using_recipe
				schema all_sources remaining_plan default_alias carrier_needed_exprs
				(if use_batch_accept true remaining_condition) row_expr
				remaining_order_items 0 -1 true projection_probe_work_rows nil stages nil facts)))
		(define map_expr (list (quote lambda)
			(cons (quote __scan_acc) (map mapcols (lambda (col) (scan_callback_symbol_for_alias alias col))))
			projection))
		(define ordercols (scan_order_sort_columns_for_join_driver
			ordered_sources default_alias src driver_order_items stages carrier_condition))
		(define tiebreaker_cols (if use_batch_accept
			(filter (source_storage_primary_key_columns src)
				(lambda (col) (not (contains? ordercols col)))) '()))
		(define physical_ordercols (merge (list ordercols tiebreaker_cols)))
		(define physical_orderdirs (merge (list
			(order_relations_for_source src driver_order_items)
			(map tiebreaker_cols (lambda (col)
				(canonical_order_relation < (source_column_order_collation src col)))))))
		(define branch_bindings (if use_batch_accept '()
			(membership_or_recset_bindings src condition planning_session (planner_context_tx facts))))
		(define branch_candidates (if (empty_list? branch_bindings) nil
			(membership_or_candidate_recset src (source_table_expr_using stages src nil)
				condition branch_bindings)))
		/* Every consumed predicate contributes its exact carrier. Choosing only
		one would discard the other predicate after its marker was removed. */
		(define exact_carriers (filter (list scalar_carrier membership_table_expr projected_join_carrier)
			(lambda (carrier) (not (nil? carrier)))))
		(define base_table_expr (if (empty_list? exact_carriers)
			(source_table_expr_using stages src nil)
			(if (single_source? exact_carriers) (car exact_carriers)
				(list (quote recset_intersect) (physical_query_tx_symbol)
					(cons (quote list) exact_carriers)))))
		(define table_expr (if (nil? branch_candidates) base_table_expr
			(if (equal? base_table_expr (source_table_expr_using stages src nil)) branch_candidates
				(list (quote recset_intersect) (physical_query_tx_symbol)
					(cons (quote list) (list base_table_expr branch_candidates))))))
		(define scan_expr (if use_batch_accept
			(compile_scan_plan (quote scan_order_batch_accept)
				(physical_query_tx_symbol) table_expr
				(cons (quote list) filtercols)
				filter_expr batch_filter
				(cons (quote list) physical_ordercols)
				(cons (quote list) physical_orderdirs)
				0 offset limit
				(cons (quote list) mapcols) map_expr nil false nil)
			(compile_scan_plan (quote scan_order)
				(physical_query_tx_symbol) table_expr
				(cons (quote list) filtercols) filter_expr
				(cons (quote list) physical_ordercols)
				(cons (quote list) physical_orderdirs)
				0 0 (if defer_complex_acceptance -1 runtime_target)
				(cons (quote list) mapcols)
				map_expr nil false nil
				(cons (quote list) (if projected_join_exact '() acceptance_cols))
				(if projected_join_exact nil acceptance_expr))))
		(define window_expr (list (quote stream_window_reduce)
			(if use_batch_accept 0 offset) (if use_batch_accept -1 limit)
			reduce_expr neutral_expr
			(list (quote lambda) (list emit_value) scan_expr)))
		/* This is a compile-local cost result from the branch actually emitted,
		not a semantic permission or a persistent plan certificate. The root recorder
		accepts it only for the same complete flat source/predicate/projection/window.
		Nested probes cannot overwrite an unrelated outer query's work model. */
		(if (nil? antipresence) nil
			(planning_session "__memcp_queryplan_selected_access_work"
				(cons (list ordered_sources final_condition output_exprs order_items offset_value limit_value antipresence)
					(coalesceNil (planning_session "__memcp_queryplan_selected_access_work") '()))))
		(wrap_membership_recset_bindings
			(if (nil? branch_candidates) '() branch_bindings)
			(if use_membership_keyset
				(wrap_membership_keyset_bindings membership_keysets window_expr)
				window_expr)))))

(define scan_join_order_emit_plan (lambda (spec default_alias value_builder reduce_expr neutral_expr shard_reduce_expr stages batched_probe)
	(begin
		(define sources (qassoc_get spec (quote sources) '()))
		(define local_terms (qassoc_get spec (quote local_terms) '()))
		(define residual (qassoc_get spec (quote residual) true))
		(define order_entries (qassoc_get spec (quote order_entries) '()))
		(define map_refs (qassoc_get spec (quote map_refs) '()))
		(define filtercols (map (produceN (count sources)) (lambda (index)
			(begin
				(define src (nth sources index))
				(join_cols_for_alias sources default_alias (source_alias src)
					(list (combine_where_terms (nth local_terms index) true)))))))
		(define filterfns (map (produceN (count sources)) (lambda (index)
			(begin
				(define src (nth sources index))
				(define cols (nth filtercols index))
				(list (quote lambda)
					(map cols (lambda (col)
						(scan_callback_symbol_for_alias (source_alias src) col)))
					(lower_column_expr_for_alias src
						(combine_where_terms (nth local_terms index) true)))))))
		(define residual_refs (scan_join_order_refs_for_exprs
			sources default_alias (list residual)))
		(define join_filter (if (equal? residual true)
			nil
			(list (quote lambda)
				(scan_join_order_ref_params sources residual_refs)
				(lower_column_expr_for_join_truth_context
					sources default_alias residual
					(qassoc_get spec (quote output_rows) nil)))))
		(define map_body (value_builder
			(qassoc_get spec (quote output_rows) nil) nil))
		(define map_params (scan_join_order_ref_params sources map_refs))
		(define mapreduce_expr (match (list reduce_expr map_params map_body)
			'(nil params body) (list (quote lambda)
				(cons (quote __scan_acc) params) body)
			'(reducer params body) (scan_mapreduce_expr params reducer body)))
		(compile_scan_plan (quote scan_join_order)
			(physical_query_tx_symbol)
			(cons (quote list) (map sources (lambda (src)
				(source_table_expr_using stages src nil))))
			(quoted_runtime_list filtercols)
			(cons (quote list) filterfns)
			(quoted_runtime_list (qassoc_get spec (quote joins) '()))
			(quoted_runtime_list residual_refs)
			join_filter
			(quoted_runtime_list (map order_entries car))
			(cons (quote list) (map order_entries cadr))
			(qassoc_get spec (quote limit_partition_columns) 0)
			(qassoc_get spec (quote offset) 0)
			(qassoc_get spec (quote limit) -1)
			(quoted_runtime_list map_refs)
			mapreduce_expr
			neutral_expr shard_reduce_expr false neutral_expr batched_probe))))

(define join_ordered_streaming_limit_plan (lambda (schema all_sources plan default_alias output_exprs needed_exprs final_condition order_items offset_value limit_value stages facts value_builder reduce_expr neutral_expr)
	(begin
		(define driver (join_optimizer_source_by_alias all_sources (join_optimizer_tree_first_alias plan)))
		(define complete_driver (or (query_block? (source_relation driver)) (union_block? (source_relation driver))))
		(define spec (scan_join_order_spec all_sources plan default_alias output_exprs
			final_condition order_items offset_value limit_value stages facts false))
		(if (and (empty_list? order_items) complete_driver)
			/* A complete producer is not a native ordered-scan handle. With no
			ORDER requirement, its existing join pipeline emits accepted tuples;
			the enclosing window alone owns OFFSET/LIMIT and scalar cardinality. */
			(begin
				(define work_rows (probe_limit_work_rows limit_value (planner_context_session facts)))
				(define value (value_builder work_rows nil))
				(define emit (queryplan_callable_parameter (queryplan_code_symbols value) 0))
				(list 'stream_window_reduce (coalesceNil offset_value 0) (coalesceNil limit_value -1)
					reduce_expr neutral_expr
					(list 'lambda (list emit)
						(build_join_scan_pipeline_using_recipe schema all_sources plan default_alias
							needed_exprs final_condition (list 'stream_emit emit value)
							'() 0 -1 true work_rows nil stages nil facts))))
			(nil? spec)
			(join_ordered_streaming_limit_legacy_plan schema all_sources plan default_alias
				output_exprs needed_exprs final_condition order_items offset_value limit_value
				stages facts value_builder reduce_expr neutral_expr)
			(begin
				(define joined_rows (qassoc_get spec (quote joined_rows) 0))
				(define input_rows (qassoc_get spec (quote input_rows) 0))
				(define output_rows (qassoc_get spec (quote output_rows) 0))
				(define scan_cost (qassoc_get spec (quote cost) nil))
				(define batched_probe_cost (qassoc_get spec (quote batched_probe_cost) nil))
				/* join_estimated_cost is the optimizer's scalar DP rank. Physical
				alternatives compare the calibrated cost-domain record instead. */
				(define estimated_legacy_cost (qassoc_get facts (quote join_cost) nil))
				(define sources (qassoc_get spec (quote sources) '()))
				(define legacy_sources
					(ordered_join_legacy_cost_sources sources order_items))
				/* Mirror the legacy lowerer's cardinality guard: a projected RecSet is
				a semijoin carrier and cannot represent a multiplying lookup. */
				(define projected_legacy_cost (if (and (not (nil? legacy_sources))
					(downstream_sources_at_most_one_driver_row?
						legacy_sources default_alias final_condition stages))
					(ordered_join_projected_candidate_cost
						all_sources default_alias (car legacy_sources) (cdr legacy_sources)
						final_condition order_items offset_value limit_value
						(planner_context_session facts) (planner_context_tx facts))
					nil))
				(define driver_input_rows (planner_source_row_count
					(car (if (nil? legacy_sources) sources legacy_sources))))
				(define logical_legacy_cost (if (nil? estimated_legacy_cost)
					(planner_cost_add
						(planner_scan_cost input_rows 0.5)
						(planner_join_work_cost joined_rows 0.5)
						joined_rows 0.5)
					estimated_legacy_cost))
				/* The legacy ordered tree performs one downstream lookup per driver
				row. A projected carrier reduces that work to its exact projected
				driver cardinality; otherwise the complete ordered input remains live. */
				(define legacy_probe_rows (if (nil? projected_legacy_cost)
					driver_input_rows (cadr projected_legacy_cost)))
				(define legacy_lookup_values_required
					(ordered_join_lookup_values_required?
						(if (nil? legacy_sources) '() (cdr legacy_sources))
						default_alias output_exprs order_items))
				(define legacy_base_cost (if (nil? projected_legacy_cost)
					/* The DP join cost does not include the ordered root scan that this
					lowerer adds. Use Costgen's scan_order invocation calibration; a
					projected carrier already includes its complete scan startup. */
					(planner_cost_add logical_legacy_cost
						(planner_cost planner_membership_ordered_scan_invocation_ns
							0 0 0 0 0 0 0 0 0.65)
						legacy_probe_rows 0.65)
					(car projected_legacy_cost)))
				(define legacy_cost (planner_cost_add legacy_base_cost
					/* Each surviving ordered-driver row starts the complete downstream
					lookup pipeline. Price that physical scan boundary with Costgen's
					generated probe coefficient only when lookup values remain live.
					An exact carrier-only projection has no downstream scan to charge. */
					(if (or (nil? projected_legacy_cost) legacy_lookup_values_required)
						(planner_membership_downstream_probe_cost legacy_probe_rows)
						(planner_cost 0 0 0 0 0 0 0 0 0 0.65))
					(coalesceNil joined_rows legacy_probe_rows) 0.65))
				/* Both alternatives are fully costed in the same generated cost domain.
				Do not override a close comparison with an operator-specific preference. */
				/* Nested ordered scans require distinguishing prefixes. The native
				join operator orders complete tuples and does not need that proof. */
				(define legacy_order_supported (order_items_follow_join_tree?
					sources default_alias order_items stages final_condition))
				(define materialized_choice (if (or (not legacy_order_supported)
					(planner_cost_better? scan_cost legacy_cost))
					"scan_join_order" "nested_scan_tree"))
				(define materialized_cost (if (equal? materialized_choice "scan_join_order")
					scan_cost legacy_cost))
				(define normal_choice (if (and (not (nil? batched_probe_cost))
					(planner_cost_better? batched_probe_cost materialized_cost))
					"scan_join_order_batched_probe" materialized_choice))
				(define decision_id (concat "scan_join_order:"
					(stable_structural_hash (join_optimizer_tree_aliases plan) true)))
				(define alternatives (merge (list
					(if legacy_order_supported (list "nested_scan_tree") '())
					(if (nil? batched_probe_cost) (list "scan_join_order")
						(list "scan_join_order" "scan_join_order_batched_probe")))))
				(define physical_planning_session
					(qassoc_get facts (quote physical_planning_session) nil))
				(define chosen (planner_physical_choice decision_id normal_choice alternatives
					physical_planning_session))
				(define forced (planner_physical_override decision_id physical_planning_session))
				(planner_record_physical_decision (list
					(list "decision_id" decision_id)
					(list "decision" "scan_join_order")
					(list "decision_site" "ordered_join_stream")
					(list "chosen" chosen)
					(list "normally_chosen" normal_choice)
					(list "selection" (if (nil? forced) "cost" "calibration_override"))
					(list "reason" (if (nil? forced)
						"lowest_total_ns"
						"calibration_override"))
					(list "inputs" (list
						(list "join_input_rows" input_rows)
						(list "join_driver_rows" (qassoc_get spec (quote driver_rows) nil))
						(list "join_inner_rows" (qassoc_get spec (quote inner_rows) nil))
						(list "join_probe_rows" (qassoc_get spec (quote probe_rows) 0))
						(list "join_estimated_rows" joined_rows)
						(list "join_output_rows" output_rows)
						(list "join_map_width" (qassoc_get spec (quote map_width) 0))
						(list "join_table_count" (qassoc_get spec (quote table_count) 0))
						(list "join_nested_probe_rows" legacy_probe_rows)
						(list "limit" (qassoc_get spec (quote limit) -1))
						(list "offset" (qassoc_get spec (quote offset) 0))))
					(list "alternatives" (list
						(list (list "plan" "nested_scan_tree")
							(list "cost" (if legacy_order_supported (planner_cost_explain legacy_cost) nil)))
						(list (list "plan" "scan_join_order")
							(list "cost" (planner_cost_explain scan_cost)))
						(list (list "plan" "scan_join_order_batched_probe")
							(list "cost" (if (nil? batched_probe_cost) nil (planner_cost_explain batched_probe_cost)))))))
					physical_planning_session)
				(if (or (equal? chosen "scan_join_order")
					(equal? chosen "scan_join_order_batched_probe"))
					(scan_join_order_emit_plan spec default_alias
						value_builder reduce_expr neutral_expr nil stages
						(equal? chosen "scan_join_order_batched_probe"))
					(join_ordered_streaming_limit_legacy_plan schema all_sources plan default_alias
						output_exprs needed_exprs final_condition order_items offset_value limit_value
						stages facts value_builder reduce_expr neutral_expr)))))))

/* Unordered reductions have no Top-K window, so scan_join_order may use both
reducers: the first combines shard-tuple results locally and the second merges
those local states globally. The physical choice deliberately shares the
ordered operator's Costgen-owned scan, map and expression coefficients. */
(define join_unordered_reduce_plan (lambda (all_sources plan default_alias consumer_exprs
	final_condition pending stages facts value_builder reduce_expr neutral_expr shard_reduce_expr nested_plan)
	(begin
		/* Prepared COUNT arms have no remaining stages. The enclosing
		catalog is retained for expression lowering, including ACL probes. */
		(define arm (qassoc_get facts 'count_run_arm nil))
		(define spec (scan_join_order_spec all_sources plan default_alias consumer_exprs
			final_condition '() 0 -1 (if (nil? arm) stages pending) facts true))
		(if (nil? spec)
			nested_plan
			(begin
				(define scan_cost (qassoc_get spec (quote cost) nil))
				(define joined_rows (qassoc_get spec (quote joined_rows) 0))
				(define estimated_nested_cost (qassoc_get facts (quote join_cost) nil))
				(define logical_nested_cost (if (nil? estimated_nested_cost)
					(planner_cost_add
						(planner_scan_cost (qassoc_get spec (quote input_rows) 0) 0.5)
						(planner_join_work_cost joined_rows 0.5)
						joined_rows 0.5)
					estimated_nested_cost))
				(define nested_scan_invocations
					(physical_join_tree_scan_invocations plan all_sources 1))
				/* The compatible tree is a nested pipeline. Cost its bound lookups,
				not the DP memo's full-input work: a complete unique key visits at
				most one row per binding. Keep the chosen tree and all predicates;
				this is physical costing, not another join-order decision. */
				(define predicates (map (scan_join_order_terms all_sources plan final_condition)
					(lambda (term)
						(make_join_hypergraph_predicate
							(join_hypergraph_expr_aliases default_alias (source_aliases all_sources) term)
							(quote where) nil term))))
				(define nested_scan_cost (join_optimizer_nested_scan_cost stages all_sources default_alias
					predicates (list (list (quote tree) plan)
						(list 'source_rows (if (nil? arm) nil (qassoc_get spec 'source_rows nil)))
						(list (quote cost_components) logical_nested_cost))
					(planner_context_session facts) (planner_context_tx facts)))
				/* Each nested scan combines its produced rows into the parent
				accumulator. Price that work at every level, not just the final
				aggregate cardinality, using Costgen's scalar-operation unit. */
				(define nested_reduce_rows (qassoc_get nested_scan_cost (quote nested_reduce_rows) 0))
				(define nested_cost (planner_cost_add nested_scan_cost
					(planner_cost 0 (* nested_reduce_rows planner_membership_expression_operation_row_ns)
						0 0 0 0 0 0 joined_rows 0.75) joined_rows 0.75))
				(define normal_choice (if (planner_cost_better? scan_cost nested_cost)
					"scan_join_order" "nested_scan_tree"))
				(define decision_id (concat "scan_join_order:reduce:"
					(if (nil? arm) "" (concat "arm:" arm ":"))
					(stable_structural_hash (join_optimizer_tree_aliases plan) true)))
				(define alternatives (list "nested_scan_tree" "scan_join_order"))
				(define physical_planning_session
					(qassoc_get facts (quote physical_planning_session) nil))
				(define chosen (planner_physical_choice decision_id normal_choice alternatives
					physical_planning_session))
				(define forced (planner_physical_override decision_id physical_planning_session))
				(planner_record_physical_decision (list
					(list "decision_id" decision_id)
					(list "decision" "scan_join_order")
					(list "decision_site" "unordered_join_reduce")
					(list "chosen" chosen)
					(list "normally_chosen" normal_choice)
					(list "selection" (if (nil? forced) "cost" "calibration_override"))
					(list "reason" (if (nil? forced) "lowest_total_ns" "calibration_override"))
					(list "inputs" (list
						(list "join_input_rows" (qassoc_get spec (quote input_rows) 0))
						(list "join_probe_rows" (qassoc_get spec (quote probe_rows) 0))
						(list "join_estimated_rows" joined_rows)
						(list "join_output_rows" (qassoc_get spec (quote output_rows) 0))
						(list "join_map_width" (qassoc_get spec (quote map_width) 0))
						(list "join_table_count" (qassoc_get spec (quote table_count) 0))
						(list "join_nested_probe_rows"
							(coalesceNil nested_scan_invocations joined_rows))
						(list "join_nested_work" (append
							(qassoc_get nested_scan_cost (quote nested_scan_work) '()) nested_reduce_rows))
						(list "join_nested_fixed_ns" (+ (qassoc_get nested_cost (quote build_ns) 0)
							(qassoc_get nested_cost (quote compile_ns) 0)))
						(list "limit" -1)
						(list "offset" 0)))
					(list "alternatives" (list
						(list (list "plan" "nested_scan_tree")
							(list "cost" (planner_cost_explain nested_cost)))
						(list (list "plan" "scan_join_order")
							(list "cost" (planner_cost_explain scan_cost))))))
					physical_planning_session)
				(if (equal? chosen "scan_join_order")
					(scan_join_order_emit_plan spec default_alias value_builder
						reduce_expr neutral_expr shard_reduce_expr stages false)
					nested_plan))))))

/* A partition-local window is semantic, not a cost alternative: replacing it
with the legacy global LIMIT path changes the result. Its logical query-block
keeps the complete join reorderable, while scan_join_order consumes the leading
partition order columns as one fused physical operator. */
(define join_partitioned_order_reduce_plan (lambda (all_sources plan default_alias
	consumer_exprs final_condition order_items offset_value limit_value stages facts
	value_builder reduce_expr neutral_expr fallback_builder)
	(begin
		(define spec (scan_join_order_spec all_sources plan default_alias consumer_exprs
			final_condition order_items offset_value limit_value stages facts false))
		(if (nil? spec)
			(if (nil? fallback_builder)
				(neumann_fail "build_queryplan"
					"partition-local joined LIMIT has no scan_join_order implementation")
				(fallback_builder))
			(scan_join_order_emit_plan spec default_alias value_builder
				reduce_expr neutral_expr nil stages false)))))

(define without_col (lambda (cols col)
	(filter (coalesceNil cols '()) (lambda (item) (not (equal? item col))))))

(define row_number_scan_partition_expr (lambda (alias partitioncount mapcols)
	(begin
		(define partitioncols (slice mapcols 0 partitioncount))
		(if (empty_list? partitioncols)
			true
			(if (single_source? partitioncols)
				(symbol (concat alias "." (car partitioncols)))
				(cons (quote list) (map partitioncols (lambda (col) (symbol (concat alias "." col))))))))))

(define build_join_row_number_scan_pipeline (lambda (all_sources src default_alias needed_exprs local_condition post_outer_condition remaining_condition row_expr current_order_items remaining_order_items offset_value limit_value stage_filter column_recipe stages result_mode probe_context combines_state continuation outer_scan)
	(begin
		(define alias (source_alias src))
		(define stage (car stage_filter))
		(if (and (row_number_order_compatible? src current_order_items (os_sortcols stage) (os_sortdirs stage))
			(not (query_limit_active? offset_value limit_value))) true
			(neumann_fail "build_queryplan" "joined ROW_NUMBER requires compatible consumer order without a direct limit"))
		(define col (os_column stage))
		(define input_condition (qassoc_get (os_facts stage) 'condition true))
		(define filtercols (join_filter_cols_for_alias all_sources default_alias alias input_condition))
		(define raw_mapcols (if (nil? column_recipe)
			(join_cols_for_alias all_sources default_alias alias needed_exprs)
			(join_recipe_mapcols column_recipe alias)))
		/* Native filter-only columns become mapper inputs when their predicates
		belong after ranking. Include pending predicates as well as local WHERE. */
		(define scan_mapcols (without_col (merge_unique (list raw_mapcols (os_mapcols stage)
			(join_cols_for_alias all_sources default_alias alias
				(list (source_join_expr src) local_condition post_outer_condition remaining_condition)))) col))
		(define params (map scan_mapcols (lambda (name) (scan_callback_symbol_for_alias alias name))))
		(define rank_param (scan_callback_symbol_for_alias alias col))
		(define consumer (continuation remaining_condition row_expr remaining_order_items))
		(define accepted (combine_where local_condition post_outer_condition))
		(define consumer (if (equal? accepted true) consumer
			(list 'if (lower_column_expr_for_join_truth_context all_sources default_alias accepted
				(probe_work_context_rows_for_alias probe_context alias)) consumer (join_scan_skip_expr result_mode))))
		(define candidate (mark_outer_join_symbols all_sources alias
			(lower_column_expr_for_join_truth_context all_sources default_alias
				(coalesceNil (source_join_expr src) true) (probe_work_context_rows_for_alias probe_context alias))))
		(define reduces (join_scan_reduce? result_mode))
		(define row_reduce (join_scan_reduce_expr result_mode combines_state))
		(define neutral (join_scan_neutral_expr result_mode))
		/* The real ON candidate runs for every ranked row. In particular, an
		outer-WHERE rank bound must not turn an ON match into a missing row. */
		(define mapped (list 'if candidate (list 'list true consumer) (list 'list false nil)))
		(define mapreduce_expr (list 'lambda (cons '__row_number_state params)
			(list 'begin
				(list 'define '__row_number_partition
					(row_number_scan_partition_expr alias (os_partitioncount stage) (os_mapcols stage)))
				(list 'define '__row_number_same_partition
					(list 'and (list 'not (list 'equal? (list 'nth '__row_number_state 1) 0))
						(window_partition_equal_expr src (slice (os_sortcols stage) 0 (os_partitioncount stage))
							'__row_number_partition (list 'nth '__row_number_state 0))))
				/* Bind the original virtual symbol around the WHOLE continuation,
				including future leaves and pending WHERE. No quoted AST is rewritten. */
				(list 'define rank_param (list 'if '__row_number_same_partition
					(list '+ (list 'nth '__row_number_state 1) 1) 1))
				(list 'define '__row_number_match_state
					(list (join_operand_tuple_reduce_expr row_reduce reduces)
						(list 'list (list 'nth '__row_number_state 2) (list 'nth '__row_number_state 3)) mapped))
				(list 'list '__row_number_partition rank_param
					(list 'car '__row_number_match_state) (list 'cadr '__row_number_match_state)))))
		(define filter_expr (list 'lambda
			(map filtercols (lambda (name) (scan_callback_symbol_for_alias alias name)))
			(lower_column_expr_for_join_truth_context all_sources default_alias input_condition
				(probe_work_context_rows_for_alias probe_context alias))))
		(define scan (compile_scan_plan 'scan_order (physical_query_tx_symbol)
			(source_table_expr_using stages src nil) (cons 'list filtercols) filter_expr
			(quoted_runtime_list (os_sortcols stage))
			(cons 'list (window_scan_dirs src (os_sortcols stage) (os_sortdirs stage)))
			0 0 -1 (cons 'list scan_mapcols) mapreduce_expr (list 'list nil 0 false neutral) false))
		/* Native outer=false never invents an rn=1 row. NULL extension belongs
		to the complete operand's ON match, independent of WHERE acceptance. */
		(define missing (cons (list 'lambda (cons rank_param params) consumer)
			(map (cons col scan_mapcols) (lambda (_name) nil))))
		(define missing (if reduces (list row_reduce neutral missing) missing))
		(list (list 'lambda (list '__row_number_result)
			(list 'if (list 'nth '__row_number_result 2) (list 'nth '__row_number_result 3)
				(if (or outer_scan (source_outer? src)) missing neutral))) scan))))

(define join_scan_native_reducer? (lambda (filtercols mapcols future_sources map_body)
	/* Lazy group handles and point/range preparation require the caller.
	Delegate projected pages and fold their values on the coordinator. */
	(or (scan_requires_record_reference? filtercols mapcols)
		(and (not (queryplan_origin_projection? map_body))
			(and (nil? (find future_sources (lambda (source)
				(or (scoped_stage_table_relation? (source_relation source))
					(not (nil? (get_assoc (coalesceNil (source_declarations source) '())
						"group_stage_id" nil))))) nil))
				(equal? (expression_call_depth map_body (list 'group_cache_point 'range_group_cache) 1) 0))))))

(define join_scan_reduce? (lambda (result_mode)
	(and (list? result_mode)
		(and (not (empty_list? result_mode))
			(equal? (car result_mode) (quote reduce))))))

(define join_scan_reduce_skip (quote __join_scan_reduce_skip))

/* Physical scalar reducers share immutable operator values. Keep the logical
recipe intact: only its exact current spelling selects this implementation;
custom reducers and persisted older recipes keep their original expressions. */

(define join_scalar_cardinality_recipe (scalar_query_probe_reduce_cardinality))

(define join_scalar_cardinality_reduce (close_procedure
	((lambda (empty skip failure)
		(lambda (acc value)
			(if (and (symbol? value) (equal? value skip)) acc
				(if (and (symbol? acc) (equal? acc empty)) value
					(error failure)))))
		scalar_query_probe_empty join_scan_reduce_skip
		(cardinality_failure "scalar subselect returned more than one row"))))

/* A native group fill emits through its mapper. Neither row reduction
nor shard combination accumulates a value. Keep the join skip sentinel
separate from a real match whose payload is NULL. */
(define group_fill_reduce (close_procedure (lambda (_acc _row) nil)))
(define join_group_fill_reduce (close_procedure
	((lambda (skip) (lambda (acc value)
		(if (and (symbol? value) (equal? value skip)) acc nil))) join_scan_reduce_skip)))

(define join_matched_tuple_reducer (lambda (reduce_value)
	(close_procedure (lambda (acc value)
		(if (car value) (list true (reduce_value (cadr acc) (cadr value))) acc)))))
(define join_scalar_cardinality_tuple_reduce (join_matched_tuple_reducer join_scalar_cardinality_reduce))
(define join_group_fill_tuple_reduce (join_matched_tuple_reducer join_group_fill_reduce))

/* Both empty folds are tiny closed reducers. Keep them directly in
the scan, so their presence alone cannot hide the surrounding scan
accumulators from the optimizer behind a closed publication frame. */
(register_queryplan_callables
	(list join_scalar_cardinality_reduce join_scalar_cardinality_tuple_reduce
		join_group_fill_tuple_reduce))

/* Match state records ON matches independently from consumer acceptance. */
(define join_operand_tuple_reduce_expr (lambda (reduce_expr reduces)
	(if (and reduces (identical? reduce_expr join_scalar_cardinality_reduce))
		join_scalar_cardinality_tuple_reduce
		(and reduces (identical? reduce_expr join_group_fill_reduce))
		join_group_fill_tuple_reduce
		(list 'lambda (list 'acc 'value)
			(list 'if (list 'car 'value)
				(list 'list true (if reduces (list reduce_expr (list 'cadr 'acc) (list 'cadr 'value)) nil))
				'acc)))))

(define join_scan_skip_expr (lambda (result_mode)
	(if (join_scan_reduce? result_mode)
		(list (quote quote) join_scan_reduce_skip)
		nil)))

/* A binary lambda already owns exactly the two inputs of the fold.
Keep its parameters and body in the same frame and guard that body directly.
Opaque callables and compiled frames keep the ordinary application. */
(define join_scan_guarded_reduce (lambda (acc value body)
	(list 'lambda (list acc value)
		(list 'if (list 'and (list 'symbol? value)
			(list 'equal? value (list 'quote join_scan_reduce_skip))) acc body))))

(define join_scan_reduce_expr (lambda (result_mode combines_state)
	(if (join_scan_reduce? result_mode)
		(begin
			(define raw_reduce (if combines_state
				(coalesceNil (nth result_mode 3) (nth result_mode 1))
				(nth result_mode 1)))
			(if (identical? raw_reduce group_fill_reduce) join_group_fill_reduce
				(expression_equal? raw_reduce join_scalar_cardinality_recipe)
				join_scalar_cardinality_reduce
				(match raw_reduce
					((symbol lambda) (list acc value) body)
					(if (and (symbol? acc) (symbol? value) (not (equal? acc value))
						(not (has? '(symbol? equal? if and quote) acc))
						(not (has? '(symbol? equal? if and quote) value)))
						(join_scan_guarded_reduce acc value body)
						(join_scan_guarded_reduce 'acc 'value (list raw_reduce 'acc 'value)))
					_ (join_scan_guarded_reduce 'acc 'value (list raw_reduce 'acc 'value)))))
		nil)))

(define join_scan_neutral_expr (lambda (result_mode)
	(if (join_scan_reduce? result_mode) (nth result_mode 2) nil)))

(define join_scan_shard_reduce_expr (lambda (result_mode)
	(if (join_scan_reduce? result_mode) (join_scan_reduce_expr result_mode true) nil)))

(define probe_work_context? (lambda (value)
	(match value
		(cons ((symbol probe_work_context) true) _rest) true
		(cons ((quote probe_work_context) true) _rest) true
		_ false)))

(define probe_work_context_default_rows (lambda (context)
	(if (probe_work_context? context)
		(qassoc_get context (quote default) nil)
		nil)))

(define probe_work_context_driver_alias (lambda (context)
	(if (probe_work_context? context)
		(qassoc_get context (quote driver_alias) nil)
		nil)))

(define probe_work_context_rows_for_alias (lambda (context alias)
	(if (probe_work_context? context)
		(qassoc_get (qassoc_get context (quote by_alias) '()) alias
			(qassoc_get context (quote default) nil))
		nil)))

(define physical_probe_predicate_selectivity (lambda (predicates)
	(reduce (coalesceNil predicates '()) (lambda (product predicate)
		(* product (join_order_pred_selectivity predicate))) 1)))

(define physical_probe_work_index_scaled (lambda (index factor)
	(map (coalesceNil index '()) (lambda (entry)
		(list (car entry)
			(if (and (number? (cadr entry)) (number? factor))
				(* (cadr entry) factor)
				nil))))))

/* Return (rows-per-invocation, alias->scan-work) for a fixed physical join
tree. Right subtrees are continuations of every surviving left row, so their
probe count must be scaled at that node rather than inherited from the root
driver. This is physical costing metadata only; it never enters logical IR. */
(define physical_join_tree_probe_work (lambda (tree sources stages)
	(match tree
		((symbol join-leaf) alias predicates) (begin
			(define src (join_optimizer_source_by_alias sources alias))
			/* A cold canonical cache has no count, or only its allocated empty
			count. Prefer an observed populated cache; otherwise recover the stage
			input estimate instead of poisoning downstream probe work with nil.
			Zero alone cannot prove initialization has completed. */
			(define measured_rows (if (nil? src) nil (planner_source_row_count src)))
			(define stage (if (nil? src) nil (stage_for_group_cache_source stages src)))
			(define logical_src (if (nil? stage) src
				(source_with_relation src (make_stage_output_relation (gs_id stage)))))
			(define source_rows (if (or (nil? stage)
				(and (number? measured_rows) (> measured_rows 0))) measured_rows
				(planner_estimate_planning_value
					(planner_source_row_estimate_using_stages stages logical_src) nil)))
			(define rows (if (number? source_rows)
				(max 1 (* source_rows (physical_probe_predicate_selectivity predicates)))
				nil))
			(list rows (list (list alias rows))))
		((quote join-leaf) alias predicates)
		(physical_join_tree_probe_work
			(list (symbol "join-leaf") alias predicates) sources stages)
		((symbol join-leaf) alias)
		(physical_join_tree_probe_work
			(list (symbol "join-leaf") alias '()) sources stages)
		((quote join-leaf) alias)
		(physical_join_tree_probe_work
			(list (symbol "join-leaf") alias '()) sources stages)
		((symbol join-node) kind left right predicates) (begin
			(define left_work (physical_join_tree_probe_work left sources stages))
			(define right_work (physical_join_tree_probe_work right sources stages))
			(define left_rows (car left_work))
			(define right_rows (car right_work))
			(define selectivity (physical_probe_predicate_selectivity predicates))
			(define right_invocations (if (number? left_rows)
				(* left_rows selectivity)
				nil))
			(define joined_rows (if (and (number? left_rows) (number? right_rows))
				(max 1 (* left_rows right_rows selectivity))
				nil))
			(define output_rows (if (and (equal? kind (quote left-outer)) (number? left_rows))
				(max left_rows (coalesceNil joined_rows left_rows))
				joined_rows))
			(list output_rows (merge (list
				(cadr left_work)
				(physical_probe_work_index_scaled (cadr right_work) right_invocations)))))
		((quote join-node) kind left right predicates)
		(physical_join_tree_probe_work
			(list (symbol "join-node") kind left right predicates) sources stages)
		_ (list nil '()))))

/* Count physical scan boundaries in the nested legacy tree. A right subtree is
started once for every row produced by its left sibling; join selectivity
controls matches, not whether the keyed lookup is attempted. */
(define physical_join_tree_scan_invocations (lambda (tree sources multiplier)
	(match tree
		((symbol join-leaf) _alias _predicates) multiplier
		((quote join-leaf) alias predicates)
		(physical_join_tree_scan_invocations
			(list (symbol "join-leaf") alias predicates) sources multiplier)
		((symbol join-leaf) alias)
		(physical_join_tree_scan_invocations
			(list (symbol "join-leaf") alias '()) sources multiplier)
		((quote join-leaf) alias)
		(physical_join_tree_scan_invocations
			(list (symbol "join-leaf") alias '()) sources multiplier)
		((symbol join-node) _kind left right _predicates) (begin
			(define left_work (physical_join_tree_probe_work left sources nil))
			(define left_rows (car left_work))
			(define left_invocations
				(physical_join_tree_scan_invocations left sources multiplier))
			(define right_multiplier (if (and (number? multiplier) (number? left_rows))
				(* multiplier left_rows) nil))
			(define right_invocations
				(physical_join_tree_scan_invocations right sources right_multiplier))
			(if (and (number? left_invocations) (number? right_invocations))
				(+ left_invocations right_invocations) nil))
		((quote join-node) kind left right predicates)
		(physical_join_tree_scan_invocations
			(list (symbol "join-node") kind left right predicates) sources multiplier)
		_ nil)))

/* Record exactly the base cardinality inputs read by planner_stage_input_rows.
Logical UNION inputs sum branch counts; query blocks read their own sources. */
(define physical_probe_stage_input_statistics_guards (lambda (input planning_session tx)
	(if (union_block? input)
		(map (union_branches input) (lambda (branch)
			(physical_probe_stage_input_statistics_guards branch planning_session tx)))
		(planner_record_table_statistics_guards
			(if (query_block? input) (qb_sources input) (list input)) planning_session tx))))

(define join_scan_probe_context (lambda (tree sources default_rows stages planning_session tx)
	(begin
		/* Costing and leaf emission resolve the same physical groups.
		Share lifetime proofs only within this join. Keep the original stage
		list for consumers that enumerate logical declarations. */
		(define stages (if (or (empty_list? stages) (lowering_catalog? stages))
			stages (make_indexed_lowering_catalog stages nil)))
		(map sources (lambda (src)
			(begin
				(define stage (stage_for_group_cache_source stages src))
				(if (nil? stage) nil
					(begin
						(define measured_rows (planner_source_row_count src))
						(if (and (number? measured_rows) (> measured_rows 0))
							(planner_record_source_row_count_guard src measured_rows planning_session)
							(physical_probe_stage_input_statistics_guards (gs_input stage) planning_session tx)))))))
		(define work (if (nil? tree) (list nil '())
			(physical_join_tree_probe_work tree sources stages)))
		(list
			(list (quote probe_work_context) true)
			(list 'group_lookup stages)
			(list (quote driver_alias) (if (nil? tree) nil
				(join_optimizer_tree_first_alias tree)))
			(list (quote default) (coalesceNil (car work) default_rows))
			(list (quote by_alias) (cadr work))))))

/* Access-path enumerators describe executable alternatives; they do not pick
an operator, change join order, or remove a predicate. Adding a leaf-local
"if this expression then use that scan" below the common selector is a code
smell: add a descriptor here and let choose_scan_access_path compare it with
every other carrier instead. Logical join order remains owned by join_plan. */
(define scan_access_path_text_candidates (lambda (src all_sources default_alias condition ordered_window_rows planning_session tx)
	(begin
		(define alias (source_alias src))
		(define aliases (source_aliases all_sources))
		(define input_rows (planner_source_row_count src))
		(define downstream_probe_branches (count (expr_probe_stages condition)))
		(if (not (text_access_candidate_size? input_rows))
			'()
			(filter
				(map (split_and_terms (coalesceNil condition true)) (lambda (term)
					(if (or (not (expr_contains_text_match? term))
						(not (equal? (join_hypergraph_expr_aliases default_alias aliases term)
							(list alias))))
						nil
						(begin
							(define estimate (planner_source_filter_estimate src term 512 tx planning_session))
							(define rows (qassoc_get estimate (quote estimated_rows) nil))
							(define work (membership_source_work_profile src term true planning_session))
							(if (number? rows)
								(list
									(list (quote kind) (quote predicate_recset))
									(list (quote plan) "scan_recset")
									(list (quote predicate) term)
									(list (quote rows) rows)
									(list (quote input_rows) input_rows)
									(list (quote ordered_window_rows) ordered_window_rows)
									(list (quote downstream_probe_branches)
										downstream_probe_branches)
									(list (quote work) work)
									(list (quote estimate) estimate))
								nil)))))
				(lambda (item) (not (nil? item))))))))

(define scan_access_path_candidates (lambda (src all_sources default_alias condition ordered_window_rows planning_session tx)
	/* Text-backed exact RecSets are the first descriptor kind. Index ranges,
	persisted RecSets, or future scan primitives belong in this same list. */
	(scan_access_path_text_candidates src all_sources default_alias condition ordered_window_rows planning_session tx)))

/* The text predicate itself is common work. The carrier decision determines
whether the downstream join continuation is entered for every driver row or
only for exact matches after a parallel RecSet-producing pass. Reuse the
calibrated physical primitives; do not hide another selectivity threshold in
this lowering boundary. */
(define scan_access_path_scan_cost (lambda (src candidate)
	(begin
		(define input_rows (qassoc_get candidate (quote input_rows) 0))
		(define work (qassoc_get candidate (quote work) '()))
		(planner_cost
			(* (qassoc_get work (quote scan_invocations) 1)
				planner_membership_scan_invocation_ns)
			(+
				(* input_rows planner_membership_scan_row_ns)
				(* (qassoc_get work (quote filter_value_rows) 0)
					planner_membership_filter_column_row_ns)
				(* (qassoc_get work (quote expression_operation_rows) 0)
					planner_membership_expression_operation_row_ns)
				(* (qassoc_get work (quote broad_text_match_rows) 0)
					planner_membership_broad_text_match_row_ns)
				(* (qassoc_get work (quote broad_text_match_bytes) 0)
					planner_membership_broad_text_match_byte_ns))
			0 0 0 0 0 0 input_rows 0.75))))

(define scan_access_path_base_cost (lambda (src candidate)
	(begin
		(define input_rows (qassoc_get candidate (quote input_rows) 0))
		(planner_cost_add
			(planner_cost_add
				(scan_access_path_scan_cost src candidate)
				(planner_membership_downstream_probe_cost (* input_rows
					(qassoc_get candidate (quote downstream_probe_branches) 0)))
				input_rows 0.65)
			(planner_join_work_cost input_rows 0.65)
			(qassoc_get candidate (quote rows) input_rows) 0.65))))

(define scan_access_path_adaptive_consumer (lambda (candidate)
	(begin
		(define input_rows (qassoc_get candidate (quote input_rows) 0))
		(define rows (qassoc_get candidate (quote rows) input_rows))
		(define window_rows (qassoc_get candidate (quote ordered_window_rows) nil))
		(if (or (not (number? window_rows)) (<= window_rows 0))
			(list rows 0 0 (quote unordered_recset))
			(begin
				(define visited_rows (if (<= rows 0)
					input_rows
					(min input_rows (max window_rows
						(/ (* window_rows input_rows) rows)))))
				(define sort_work (membership_ordered_recset_sort_work rows))
				(define inverse_cost (* sort_work
					planner_membership_ordered_recset_sort_unit_ns))
				(define base_cost (* visited_rows (+
					planner_membership_scan_row_ns
					planner_membership_recset_probe_row_ns)))
				(if (< inverse_cost base_cost)
					(list rows sort_work 0 (quote ordered_inverse_recset))
					(list visited_rows 0 visited_rows (quote ordered_base_membership))))))))

(define scan_access_path_recset_cost (lambda (src candidate)
	(begin
		(define input_rows (qassoc_get candidate (quote input_rows) 0))
		(define rows (qassoc_get candidate (quote rows) input_rows))
		(define consumer (scan_access_path_adaptive_consumer candidate))
		(planner_cost_add
			(planner_cost_add
				(planner_cost_add
					(scan_access_path_scan_cost src candidate)
					(planner_cost planner_membership_recset_startup_ns
						(+ (* (nth consumer 0) planner_membership_scan_row_ns)
							(* (nth consumer 1)
								planner_membership_ordered_recset_sort_unit_ns))
						(* (nth consumer 2) planner_membership_recset_probe_row_ns) 0 0
						(* rows planner_membership_recset_build_row_ns)
						(* rows 8) 0 rows 0.65)
					rows 0.65)
				(planner_join_work_cost rows 0.65)
				rows 0.65)
			(planner_membership_downstream_probe_cost (* rows
				(qassoc_get candidate (quote downstream_probe_branches) 0)))
			rows 0.65))))

(define scan_access_path_candidate_cost (lambda (src candidate)
	(match (qassoc_get candidate (quote kind) nil)
		(quote predicate_recset) (scan_access_path_recset_cost src candidate)
		_ (neumann_fail "build_queryplan" "unsupported physical scan access-path descriptor"))))

(define best_scan_access_path_candidate (lambda (src candidates)
	(reduce candidates (lambda (best item)
		(if (or (nil? best)
			(planner_cost_better?
				(scan_access_path_candidate_cost src item)
				(scan_access_path_candidate_cost src best)))
			item best)) nil)))

(define scan_access_path_preferred_candidate (lambda (src candidates)
	(if (empty_list? candidates)
		nil
		(begin
			(define candidate (best_scan_access_path_candidate src candidates))
			(if (planner_cost_better?
				(scan_access_path_candidate_cost src candidate)
				(scan_access_path_base_cost src candidate))
				candidate nil)))))

(define scan_access_path_crossover_search (lambda (src candidate base_cost low high remaining)
	(if (or (<= remaining 0) (>= low high))
		low
		(begin
			(define mid (/ (+ low high) 2))
			(define mid_candidate (qassoc_set candidate (quote rows) mid))
			(if (planner_cost_better?
				(scan_access_path_recset_cost src mid_candidate) base_cost)
				(scan_access_path_crossover_search src candidate base_cost
					(+ mid 1) high (- remaining 1))
				(scan_access_path_crossover_search src candidate base_cost
					low mid (- remaining 1)))))))

/* Both alternatives contain the same text scan. The adaptive RecSet consumer
makes its remaining cost piecewise rather than linear, so solve the outer
topology inequality by bounded binary search and guard that crossover. */
(define scan_access_path_crossover_rows (lambda (src candidate)
	(begin
		(define input_rows (qassoc_get candidate (quote input_rows) 0))
		(scan_access_path_crossover_search src candidate
			(scan_access_path_base_cost src candidate) 0 input_rows 32))))

(define scan_access_path_runtime_rows_expr (lambda (src candidate)
	(begin
		(define predicate (qassoc_get candidate (quote predicate) true))
		(define pattern_expr (expr_text_pattern_expr predicate))
		(define estimate_expr (query_scoped_source_filter_estimate_expr src predicate 512
			(qassoc_get candidate 'estimate nil)))
		(list (quote planner_estimated_matching_rows)
			(if (nil? pattern_expr)
				estimate_expr
				(list (quote qassoc_set)
					estimate_expr
					(list (quote quote) (quote fallback_selectivity))
					(list (quote text_pattern_selectivity_prior) pattern_expr)))
			(qassoc_get candidate (quote input_rows) nil)
			(qassoc_get candidate (quote input_rows) nil)))))

(define choose_scan_access_path (lambda (src candidates planning_session)
	(if (empty_list? candidates)
		(list "fused_base_scan" nil)
		(begin
			(define candidate (best_scan_access_path_candidate src candidates))
			(define alias (source_alias src))
			(define decision_id (concat "scan_access_path:" alias))
			(define candidate_plan (qassoc_get candidate (quote plan) nil))
			(define candidate_cost (scan_access_path_candidate_cost src candidate))
			(define base_cost (scan_access_path_base_cost src candidate))
			(define work (qassoc_get candidate (quote work) '()))
			(define normal_choice (if (planner_cost_better? candidate_cost base_cost)
				candidate_plan "fused_base_scan"))
			(define crossover_rows (scan_access_path_crossover_rows src candidate))
			/* Guard the cost crossover even for a literal predicate. Auto-index
			construction can improve the same query's estimate after compilation;
			the cached variant must then be rejected if the winning path changes. */
			(planner_record_guard_condition
				(if (equal? normal_choice candidate_plan)
					(list (quote <)
						(scan_access_path_runtime_rows_expr src candidate)
						crossover_rows)
					(list (quote >=)
						(scan_access_path_runtime_rows_expr src candidate)
						crossover_rows)) planning_session "cost")
			(define alternatives (list candidate_plan "fused_base_scan"))
			(define chosen (planner_physical_choice decision_id normal_choice alternatives planning_session))
			(define forced (planner_physical_override decision_id planning_session))
			(planner_record_physical_decision (list
				(list "decision_id" decision_id)
				(list "decision" "scan_access_path")
				(list "decision_site" "join_scan_leaf")
				(list "source" alias)
				(list "chosen" chosen)
				(list "normally_chosen" normal_choice)
				(list "selection" (if (nil? forced) "cost" "forced"))
				(list "reason" (if (nil? forced) "lowest_total_ns" "calibration_override"))
				(list "inputs" (list
					(list "candidate_rows" (qassoc_get candidate (quote rows) nil))
					(list "candidate_input_rows" (qassoc_get candidate (quote input_rows) nil))
					(list "candidate_scan_invocations" (qassoc_get work (quote scan_invocations) 1))
					(list "candidate_filter_columns" (qassoc_get work (quote filter_columns) 0))
					(list "candidate_expression_operations" (qassoc_get work (quote expression_operations) 0))
					(list "candidate_expression_depth" (qassoc_get work (quote expression_depth) 0))
					(list "candidate_broad_text_match_rows" (qassoc_get work (quote broad_text_match_rows) 0))
					(list "candidate_broad_text_match_bytes" (qassoc_get work (quote broad_text_match_bytes) 0))
					(list "candidate_filter_value_rows" (qassoc_get work (quote filter_value_rows) 0))
					(list "candidate_expression_operation_rows" (qassoc_get work (quote expression_operation_rows) 0))
					(list "downstream_probe_branches"
						(qassoc_get candidate (quote downstream_probe_branches) 0))
					(list "driver_rows" (qassoc_get candidate (quote rows) nil))
					(list "driver_input_rows" (qassoc_get candidate (quote input_rows) nil))
					(list "density" (div_null (qassoc_get candidate (quote rows) 0)
						(qassoc_get candidate (quote input_rows) 1)))
					(list "crossover_rows" crossover_rows)))
				(list "alternatives" (list
					(list
						(list "plan" candidate_plan)
						(list "status" (if (equal? chosen candidate_plan) "chosen" "rejected"))
						(list "reason" (if (equal? chosen candidate_plan) "selected" "higher_total_ns_or_forced_alternative"))
						(list "cost" (planner_cost_explain candidate_cost)))
					(list
						(list "plan" "fused_base_scan")
						(list "status" (if (equal? chosen "fused_base_scan") "chosen" "rejected"))
						(list "reason" (if (equal? chosen "fused_base_scan") "selected" "higher_total_ns_or_forced_alternative"))
						(list "cost" (planner_cost_explain base_cost))))))
				planning_session)
			(list chosen candidate)))))

(define scan_access_path_recset_expr (lambda (stages src candidate)
	(begin
		(define alias (source_alias src))
		(define predicate (qassoc_get candidate (quote predicate) true))
		(define cols (extract_columns_for_alias src predicate))
		(compile_scan_plan (quote scan_recset)
			(physical_query_tx_symbol)
			(source_table_expr_using stages src nil)
			(cons (quote list) cols)
			(list (quote lambda)
				(map cols (lambda (col) (scan_callback_symbol_for_alias alias col)))
				(lower_column_expr_for_alias src predicate))))))

(define scan_access_path_table_expr (lambda (stages src candidate)
	(match (qassoc_get candidate (quote kind) nil)
		(quote predicate_recset) (scan_access_path_recset_expr stages src candidate)
		_ (neumann_fail "build_queryplan" "unsupported physical scan access-path descriptor"))))


(define direct_group_join_key_column (lambda (stage key)
	(begin
		(define input (gs_input stage))
		(define direct (direct_column_name_for_alias input key))
		(if (not (nil? direct)) direct
			(match key
				((symbol get_column) _alias _alias_ignorecase column column_ignorecase)
				(resolve_physical_column_name input column column_ignorecase)
				((quote get_column) _alias alias_ignorecase column column_ignorecase)
				(direct_group_join_key_column stage
					(list (symbol "get_column") _alias alias_ignorecase column column_ignorecase))
				_ nil)))))

(define direct_group_join_group_rows (lambda (stage input_rows)
	(begin
		(define input (gs_input stage))
		(define key_columns (map (gs_keys stage) (lambda (key)
			(direct_group_join_key_column stage key))))
		(coalesceNil (reduce key_columns (lambda (estimate column)
			(if (nil? estimate)
				nil
				(begin
					(define distinct (planner_column_distinct_estimate input column))
					(if (nil? distinct) nil
						(min input_rows (* estimate distinct)))))) 1)
			input_rows))))

(define direct_group_join_source_rows (lambda (stages src)
	(if (source_is_base_table? src)
		(planner_source_row_count src)
		(begin
			(define stage (source_stage_output_stage stages src))
			(if (not (group_stage? stage))
				nil
				(begin
					(define input (gs_input stage))
					(define input_rows (planner_source_row_count input))
					(if (not (number? input_rows)) nil
						(direct_group_join_group_rows stage input_rows))))))))

(define direct_group_join_leaf_rows (lambda (stages sources src predicates)
	(begin
		(define condition (combine_where (source_join_expr src)
			(join_optimizer_node_condition predicates)))
		(if (and (source_is_base_table? src)
			(join_optimizer_source_constant_unique_point?
				sources
				(if (empty_list? sources) (source_alias src) (source_alias (car sources)))
				src condition))
			1
			(begin
				(define source_rows (direct_group_join_source_rows stages src))
				(if (and (source_is_base_table? src)
					(and (number? source_rows) (not (equal? condition true))))
					(begin
						(define estimate (planner_source_filter_estimate src condition 512))
						(max 1 (planner_estimated_matching_rows estimate source_rows
							(* source_rows (physical_probe_predicate_selectivity predicates)))))
					source_rows))))))

(define direct_group_join_tree_single_source (lambda (tree sources)
	(match tree
		((symbol join-leaf) alias _predicates) (join_optimizer_source_by_alias sources alias)
		((quote join-leaf) alias predicates)
		(direct_group_join_tree_single_source
			(list (symbol "join-leaf") alias predicates) sources)
		((symbol join-leaf) alias) (join_optimizer_source_by_alias sources alias)
		((quote join-leaf) alias)
		(direct_group_join_tree_single_source (list (symbol "join-leaf") alias) sources)
		_ nil)))

(define direct_group_join_tree_is_functional_lookup? (lambda (tree sources stages)
	(begin
		(define src (direct_group_join_tree_single_source tree sources))
		(and (not (nil? src))
			(not (nil? (direct_group_probe_stage_for_source stages src (list true))))))))

(define direct_group_join_tree_rows (lambda (tree sources stages)
	(match tree
		((symbol join-leaf) alias predicates)
		(direct_group_join_leaf_rows stages sources
			(join_optimizer_source_by_alias sources alias) predicates)
		((quote join-leaf) alias predicates)
		(direct_group_join_tree_rows
			(list (symbol "join-leaf") alias predicates) sources stages)
		((symbol join-leaf) alias)
		(direct_group_join_tree_rows
			(list (symbol "join-leaf") alias '()) sources stages)
		((quote join-leaf) alias)
		(direct_group_join_tree_rows
			(list (symbol "join-leaf") alias '()) sources stages)
		((symbol join-node) kind left right predicates) (begin
			(define left_rows (direct_group_join_tree_rows left sources stages))
			(define right_rows (direct_group_join_tree_rows right sources stages))
			(define selectivity (physical_probe_predicate_selectivity predicates))
			(if (and (number? left_rows)
				(direct_group_join_tree_is_functional_lookup? right sources stages))
				/* A complete group-key lookup contributes at most one row. LEFT JOIN
				preserves every left row; INNER JOIN can only remove rows. */
				left_rows
				(begin
					(define joined (if (and (number? left_rows) (number? right_rows))
						(max 1 (* left_rows right_rows selectivity)) nil))
					(if (and (equal? kind (quote left-outer)) (number? left_rows))
						(max left_rows (coalesceNil joined left_rows)) joined))))
		((quote join-node) kind left right predicates)
		(direct_group_join_tree_rows
			(list (symbol "join-node") kind left right predicates) sources stages)
		_ nil)))

(define direct_group_join_tree_invocations (lambda (tree target_alias sources stages multiplier)
	(if (not (contains? (join_optimizer_tree_aliases tree) target_alias))
		nil
		(match tree
			((symbol join-leaf) _alias _predicates) multiplier
			((quote join-leaf) alias predicates)
			(direct_group_join_tree_invocations
				(list (symbol "join-leaf") alias predicates) target_alias sources stages multiplier)
			((symbol join-leaf) alias)
			(direct_group_join_tree_invocations
				(list (symbol "join-leaf") alias '()) target_alias sources stages multiplier)
			((quote join-leaf) alias)
			(direct_group_join_tree_invocations
				(list (symbol "join-leaf") alias '()) target_alias sources stages multiplier)
			((symbol join-node) _kind left right predicates)
			(if (contains? (join_optimizer_tree_aliases left) target_alias)
				(direct_group_join_tree_invocations left target_alias sources stages multiplier)
				(begin
					(define left_rows (direct_group_join_tree_rows left sources stages))
					(define right_multiplier (if (number? left_rows)
						/* Every left row executes the keyed group probe. Join
						selectivity controls matched output rows, not lookup count. */
						(* multiplier left_rows) nil))
					(direct_group_join_tree_invocations
						right target_alias sources stages right_multiplier)))
			((quote join-node) kind left right predicates)
			(direct_group_join_tree_invocations
				(list (symbol "join-node") kind left right predicates)
				target_alias sources stages multiplier)
			_ nil))))

/* A direct grouped join probes the grouped input by its complete key and
reduces all requested aggregates together. Its coefficients are the same
Costgen-owned scan/group work units used by the carrier and scan_join_order;
only the structural work counts are specific to this operator. */
(define direct_group_join_costs (lambda (stage invocations)
	(begin
		(define input (gs_input stage))
		(define input_rows (planner_source_row_count input))
		(if (or (not (number? input_rows)) (not (number? invocations)))
			nil
			(begin
				(define group_rows (direct_group_join_group_rows stage input_rows))
				(define rows_per_probe (if (<= group_rows 0) 0
					(max 1 (/ input_rows group_rows))))
				(define probed_rows (* invocations rows_per_probe))
				(define aggregate_width (count (gs_aggregates stage)))
				(define direct_cost (planner_cost
					(* invocations planner_membership_scan_invocation_ns)
					(* probed_rows (+ planner_membership_scan_row_ns
						(* aggregate_width planner_membership_map_column_row_ns)))
					(* probed_rows planner_membership_expression_operation_row_ns)
					0 0 0 (* aggregate_width 8) 0 invocations 0.7))
				(define carrier_cost (planner_cost
					(+ planner_group_relation_startup_ns
						planner_membership_scan_invocation_ns)
					(* input_rows (+ planner_membership_scan_row_ns
						(* aggregate_width planner_membership_map_column_row_ns)))
					(* invocations planner_group_relation_probe_ns)
					0 0
					(* input_rows planner_group_relation_build_row_ns)
					(* group_rows (+ 8 (* aggregate_width 8)))
					0 group_rows 0.7))
				(list direct_cost carrier_cost input_rows group_rows rows_per_probe))))))

(define group_stage_with_physical_planning_session (lambda (stage planning_session)
	(if (nil? planning_session)
		stage
		(make_group_stage
			(gs_id stage) (gs_input stage) (gs_domain stage) (gs_keys stage)
			(gs_aggregates stage) (gs_having stage) (gs_output stage)
			(gs_order stage) (gs_limit stage) (gs_offset stage)
			(qassoc_set (gs_facts stage) (quote physical_planning_session)
				planning_session)))))

(define direct_group_join_source_selection (lambda (stages sources tree consumers src planning_session)
	(begin
		(define stage (direct_group_probe_stage_for_block_source
			stages sources src consumers))
		(if (nil? stage)
			nil
			(begin
				(define invocations (direct_group_join_tree_invocations
					tree (source_alias src) sources stages 1))
				(define costs (direct_group_join_costs stage invocations))
				(define normal_choice (if (and (not (nil? costs))
					(planner_cost_better? (car costs) (cadr costs)))
					"direct_group_join" "group_carrier"))
				(define decision_id (concat "direct_group_join:" (gs_id stage) ":" (source_alias src)))
				(define chosen (planner_physical_choice decision_id normal_choice
					(list "group_carrier" "direct_group_join") planning_session))
				(define forced (planner_physical_override decision_id planning_session))
				(planner_record_physical_decision (list
					(list "decision_id" decision_id)
					(list "decision" "direct_group_join")
					(list "decision_site" "stage_preparation")
					(list "chosen" chosen)
					(list "normally_chosen" normal_choice)
					(list "selection" (if (nil? forced) (if (nil? costs) "fallback" "cost") "calibration_override"))
					(list "reason" (if (nil? forced) (if (nil? costs) "unknown_statistics_carrier_fallback" "lowest_total_ns") "calibration_override"))
					(list "inputs" (list
						(list "probe_invocations" invocations)
						(list "input_rows" (if (nil? costs) nil (nth costs 2)))
						(list "group_rows" (if (nil? costs) nil (nth costs 3)))
						(list "rows_per_probe" (if (nil? costs) nil (nth costs 4)))
						(list "aggregate_width" (count (gs_aggregates stage)))))
					(list "alternatives" (if (nil? costs) '() (list
						(list (list "plan" "group_carrier") (list "cost" (planner_cost_explain (cadr costs))))
						(list (list "plan" "direct_group_join") (list "cost" (planner_cost_explain (car costs))))))))
					planning_session)
				(if (equal? chosen "direct_group_join")
					(list src (group_stage_with_physical_planning_session stage planning_session))
					nil))))))

(define direct_group_join_selections_for_block (lambda (stages block)
	(begin
		(define sources (qb_sources block))
		(define tree (query_block_join_plan block sources))
		(define consumers (query_block_probe_consumers block))
		(define planning_session
			(qassoc_get (qb_facts block) (quote physical_planning_session) nil))
		(filter (map sources (lambda (src)
			(direct_group_join_source_selection
				stages sources tree consumers src planning_session)))
			(lambda (selection) (not (nil? selection)))))))

(define direct_group_join_canonical_name (lambda (stage)
	(concat (group_stage_cache_schema stage) "\n" (group_stage_cache_relation stage))))

(define direct_group_join_calibration_active? (lambda (planning_session)
	(and (not (nil? planning_session))
		(not (nil? (planning_session "__memcp_physical_overrides"))))))

(define direct_group_join_stage_planning_session (lambda (stage)
	(qassoc_get (gs_facts stage) (quote physical_planning_session) nil)))

(define direct_group_join_stages_calibration_active? (lambda (stages)
	(reduce (coalesceNil stages '()) (lambda (active stage)
		(or active (direct_group_join_calibration_active?
			(direct_group_join_stage_planning_session stage)))) false)))

(define direct_group_join_raw_scan_expr (lambda (all_sources default_alias stage tx_depth)
	(begin
		(define src (gs_input stage))
		(define keys (gs_keys stage))
		(define lookup_keys (qassoc_get (gs_facts stage) (quote lookup-keys) '()))
		(define condition (coalesceNil
			(qassoc_get (gs_facts stage) (quote condition) true) true))
		(define condition_cols (extract_columns_for_alias src condition))
		(define key_cols (merge_unique (map keys (lambda (expr)
			(extract_columns_for_alias src expr)))))
		(define ags (gs_aggregates stage))
		(define value_cols (merge_unique (map ags (lambda (ag)
			(if (equal? ag aggregate_count_descriptor)
				'()
				(extract_columns_for_alias src (nth ag 0)))))))
		(define filtercols (merge_unique (list condition_cols key_cols)))
		(define key_terms (scalar_first_probe_key_terms
			all_sources default_alias src keys lookup_keys
			(qassoc_get (gs_facts stage) (quote nulls_not_distinct) false)))
		(define payload_expr (runtime_cons_list_expr (map ags (lambda (ag)
			(if (equal? ag aggregate_count_descriptor)
				1
				(aggregate_map_value_expr ag
					(lower_column_expr_for_alias src (nth ag 0))))))))
		(define merge_payload (list (quote lambda) (list (quote old) (quote new))
			(aggregate_payload_merge_expr ags 0)))
		(define neutral_payload
			(runtime_cons_list_expr (map ags (lambda (ag) (nth ag 2)))))
		(if (not (empty_list? (range_stage_domains stage)))
			(runtime_cons_list_expr (map ags (lambda (ag)
				(lower_scalar_aggregate_probe_expr all_sources default_alias stage
					(group_stage_aggregate_column stage ag)
					(physical_query_tx_at_depth tx_depth)))))
			(if (single_source? ags)
				(runtime_cons_list_expr (list
					(lower_scalar_aggregate_probe_expr all_sources default_alias stage
						(group_stage_aggregate_column stage (car ags))
						(physical_query_tx_at_depth tx_depth))))
				(compile_scan_plan (quote scan)
					(physical_query_tx_at_depth tx_depth)
					(source_table_expr src)
					(cons (quote list) filtercols)
					(list (quote lambda)
						(map filtercols (lambda (col)
							(symbol (concat (source_alias src) "." col))))
						(cons (quote and)
							(cons (lower_column_expr_for_alias src condition) key_terms)))
					(cons (quote list) value_cols)
					(scan_mapreduce_expr
						(map value_cols (lambda (col)
							(symbol (concat (source_alias src) "." col))))
						merge_payload payload_expr)
					neutral_payload
					merge_payload
					false))))))

(define direct_group_join_cache_scan_expr (lambda (all_sources default_alias stage table_expr tx_depth)
	(begin
		(define ags (gs_aggregates stage))
		(define key_names (group_key_cols (gs_keys stage)))
		(define lookup_values (map (qassoc_get (gs_facts stage) (quote lookup-keys) '())
			(lambda (expr) (lower_column_expr_for_join all_sources default_alias expr))))
		(define aggregate_cols (map ags (lambda (ag)
			(group_stage_aggregate_column stage ag))))
		(define neutral_payload
			(runtime_cons_list_expr (map ags (lambda (ag) (nth ag 2)))))
		(compile_scan_plan (quote scan)
			(physical_query_tx_at_depth tx_depth)
			table_expr
			(cons (quote list) key_names)
			(list (quote lambda) (map key_names symbol)
				(combine_where_terms (map (produceN (count key_names)) (lambda (i)
					(list (quote equal??) (symbol (nth key_names i)) (nth lookup_values i))))
					true))
			(cons (quote list) aggregate_cols)
			(list (quote lambda) (cons (quote __old_group_values) (map aggregate_cols symbol))
				(runtime_cons_list_expr (map aggregate_cols symbol)))
			neutral_payload
			(list (quote lambda) (list (quote __old_group_values) (quote __new_group_values))
				(quote __new_group_values))
			false))))

/* Direct grouped probes execute inside an outer join scan. Accumulate their
measured time in a query-local session and flush it once after the complete
query, rather than writing planner telemetry once per joined row. Forced
Costgen alternatives remain uninstrumented so their timings contain only the
operator being calibrated. */
(define direct_group_join_scan_expr (lambda (all_sources default_alias stage scope_depth)
	(begin
		(define calibration_active (direct_group_join_calibration_active?
			(direct_group_join_stage_planning_session stage)))
		(define cache_profile (and (not calibration_active)
			(not (invocation_group_stage? (nested_stage_catalog stage) stage))))
		(define direct_values
			(direct_group_join_raw_scan_expr all_sources default_alias stage
				(if cache_profile (+ scope_depth 1) scope_depth)))
		(if (not cache_profile)
			direct_values
			(begin
				(define canonical_name (direct_group_join_canonical_name stage))
				(define cold_values (list
					(list (quote lambda) (list (quote __direct_group_started_ns))
						(list
							(list (quote lambda) (list (quote __direct_group_result))
								(list (quote !begin)
									(list (quote __direct_group_usage)
										canonical_name
										(list (quote +)
											(list (quote coalesceNil)
												(list (quote __direct_group_usage) canonical_name)
												0)
											(list (quote -) (list (quote nanotime))
												(quote __direct_group_started_ns))))
									(quote __direct_group_result)))
							direct_values))
					(list (quote nanotime))))
				(define cache_schema (group_stage_cache_schema stage))
				(define cache_relation (group_stage_cache_relation stage))
				(define cache_promise (quote __direct_group_cache_lookup))
				(list
					(list (quote lambda) (list cache_promise)
						(list (quote !begin)
							(list (quote try)
								(list (quote lambda) '()
									(list cache_promise "value"
										(list (quote table) cache_schema false cache_relation false (quote tx))))
								(list (quote lambda) (list (quote __direct_group_cache_error))
									(list cache_promise "fail" (quote __direct_group_cache_error))))
							(list (quote if)
								(list (quote equal?) (list cache_promise "state") false)
								(list (quote error) (list cache_promise "value"))
								(list (quote if) (list (quote nil?) (list cache_promise "value"))
									cold_values
									(direct_group_join_cache_scan_expr all_sources default_alias stage
										(list cache_promise "value") (+ scope_depth 1))))))
					(list (quote newpromise)
						(list (quote append_mut) (list (symbol "!!list") 2) nil nil))))))))

/* Cold group-cache telemetry lives entirely in SCM. The UNIQUE collision path
is the lookup and update: one storage access atomically adds this query's
measured direct-probe time and resets the counter for the query that crosses
the costgen threshold. */
/* The SQL bootstrap owns this telemetry sink before any query can
retain a schema read. Runtime accumulation must never attempt public DDL
beneath a source read callback; missing definitions are not row-local work. */


(define group_cache_candidate_accumulate (lambda (canonical_name elapsed_ns threshold_ns)
	(begin
		(define claim (newsession))
		(claim "build" (and (number? threshold_ns) (>= elapsed_ns threshold_ns)))
		(insert (table "system_statistic" false "group_cache_candidates" false nil)
			'("canonical_name" "accumulated_ns")
			(list (list canonical_name (if (and (number? threshold_ns) (>= elapsed_ns threshold_ns)) 0 elapsed_ns)))
			'("accumulated_ns" "NEW.accumulated_ns" "$update")
			(lambda (old_accumulated_ns new_elapsed_ns $update)
				(begin
					(define next_accumulated_ns (+ old_accumulated_ns new_elapsed_ns))
					(define build (and (number? threshold_ns) (>= next_accumulated_ns threshold_ns)))
					(claim "build" build)
					($update (list "accumulated_ns"
						(if build 0 next_accumulated_ns)))
					true))
			false nil nil)
		(claim "build"))))

/* Accumulation and retirement both own standalone telemetry writes.
A caller-owned delete would reserve the unique key until caller completion,
blocking the next observation of the same candidate within that query.
The caller still controls cancellation and the actual group-cache work. */
(define group_cache_candidate_delete (lambda (current_tx canonical_name)
	(begin
		(if (nil? current_tx) true (tx_check current_tx))
		(define candidates (table "system_statistic" false "group_cache_candidates" false nil))
		(if (nil? candidates)
			0
			(scan nil candidates
				(list 369436175368192 (scan_boundary "equal" "canonical_name" 0 0 true true "" false)) (list canonical_name)
				'() (lambda () true)
				'("$update")
				(lambda (acc $update) (begin ($update) (+ acc 1)))
				0 + false)))))

(define direct_group_join_cache_threshold_ns (lambda (stage)
	(begin
		(define costs (direct_group_join_costs stage 1))
		(if (nil? costs)
			planner_membership_group_cache_startup_ns
			(max 1 (qassoc_get (cadr costs) (quote total_ns)
				planner_membership_group_cache_startup_ns))))))

(define direct_group_join_prepare_recipe_symbol (lambda (stage)
	(symbol (concat "__direct_group_prepare_recipe_"
		(stable_structural_hash (direct_group_join_canonical_name stage) true)))))

(define direct_group_join_prepare_recipe_binding (lambda (stage)
	(begin
		(define prepare_expr
			(lower_group_stage_prepare_using (list stage) (list stage) stage true nil))
		(list (quote define)
			(direct_group_join_prepare_recipe_symbol stage)
			(list (quote quote) (sql_queryplan_bind_execution_session prepare_expr))))))

(define direct_group_join_prepare_recipe_exprs (lambda (stages)
	(if (direct_group_join_stages_calibration_active? stages)
		'()
		(begin
			(define unique_stages (extract_assoc
				(reduce (filter (coalesceNil stages '()) (lambda (stage)
					(not (invocation_group_stage? stages stage)))) (lambda (by_name stage)
						(set_assoc by_name (direct_group_join_canonical_name stage) stage)) '())
				(lambda (_name stage) stage)))
			(map unique_stages direct_group_join_prepare_recipe_binding)))))

/* Deferred work still belongs to the ordinary SQL execution boundary. Keep
compilation cold without resolving request symbols against the global builder
environment or retaining the request which happened to create this plan.
Preparation produces no protocol rows, so asynchronous builds capture neither
result callback from their requesting connection. */
(define direct_group_join_eval_prepare_recipe_expr (lambda (stage)
	(list
		(list (quote apply) (quote sql_queryplan_compile_formula)
			(list (quote list) (quote tx) (direct_group_join_prepare_recipe_symbol stage)
				(list (quote quote) (list (quote session) (quote tx) (quote resultrow) (quote resultfields)))))
		(quote session) (quote tx) nil nil)))

(define direct_group_join_async_build_expr (lambda (stage canonical_name)
	(begin
		(list (quote setTimeout)
			(list (quote lambda) '()
				(list (quote try)
					(list (quote lambda) '()
						(list
							(list (quote lambda) (list (quote session))
								(list (quote with_autocommit) (quote session) nil 0 "group cache build"
									(list (quote lambda) (list (quote tx))
										(list (quote !begin)
											(direct_group_join_eval_prepare_recipe_expr stage)
											(list (quote group_cache_candidate_delete)
												(quote tx) canonical_name)))))
							(list (quote newsession))))
					(list (quote lambda) (list (quote __group_cache_build_error))
						(list (quote !begin)
							(list (quote try)
								(list (quote lambda) '()
									(list (quote droptable)
										(group_stage_cache_schema stage)
										(group_stage_cache_relation stage) true))
								(list (quote lambda) (list (quote __group_cache_cleanup_error)) nil))
							(list (quote error) (quote __group_cache_build_error)))))))
		0)))

(define direct_group_join_usage_flush_expr (lambda (stage)
	(begin
		(define canonical_name (direct_group_join_canonical_name stage))
		(define elapsed_ns (list (quote __direct_group_usage) canonical_name))
		(define cache_lookup (list (quote try)
			(list (quote lambda) '()
				(list (quote table) (group_stage_cache_schema stage) false
					(group_stage_cache_relation stage) false (quote tx)))
			(list (quote lambda) (list (quote __group_cache_lookup_error))
				(list (quote error) (quote __group_cache_lookup_error)))))
		(list (quote if) (list (quote nil?) cache_lookup)
			(list (quote if)
				(list (quote >) (list (quote coalesceNil) elapsed_ns 0) 0)
				(list (quote if)
					(list (quote group_cache_candidate_accumulate)
						canonical_name elapsed_ns
						(direct_group_join_cache_threshold_ns stage))
					(direct_group_join_async_build_expr stage canonical_name)
					nil)
				nil)
			(list (quote group_cache_candidate_delete) (physical_query_tx_symbol) canonical_name)))))

(define direct_group_join_usage_flush_exprs (lambda (stages)
	(if (direct_group_join_stages_calibration_active? stages)
		'()
		(begin
			(define unique_stages (extract_assoc
				(reduce (filter (coalesceNil stages '()) (lambda (stage)
					(not (invocation_group_stage? stages stage)))) (lambda (by_name stage)
						(set_assoc by_name (direct_group_join_canonical_name stage) stage)) '())
				(lambda (_name stage) stage)))
			(map unique_stages direct_group_join_usage_flush_expr)))))

/* A cache can predate aggregate columns first requested by this query. Extend
an existing carrier once at query scope before joined probes use it; a missing
carrier remains on the measured direct path and is never built eagerly. */
(define direct_group_join_warm_prepare_expr (lambda (stage)
	(begin
		(define cache_promise (quote __direct_group_warm_cache_lookup))
		(list
			(list (quote lambda) (list cache_promise)
				(list (quote !begin)
					(list (quote try)
						(list (quote lambda) '()
							(list cache_promise "value"
								(list (quote table)
									(group_stage_cache_schema stage) false
									(group_stage_cache_relation stage) false (quote tx))))
						(list (quote lambda) (list (quote __direct_group_warm_cache_error))
							(list cache_promise "fail" (quote __direct_group_warm_cache_error))))
					(list (quote if)
						(list (quote equal?) (list cache_promise "state") false)
						(list (quote error) (list cache_promise "value"))
						(list (quote if) (list (quote nil?) (list cache_promise "value"))
							nil (direct_group_join_eval_prepare_recipe_expr stage)))))
			(list (quote newpromise)
				(list (quote append_mut) (list (symbol "!!list") 2) nil nil))))))

(define direct_group_join_warm_prepare_exprs (lambda (stages)
	(if (direct_group_join_stages_calibration_active? stages)
		'()
		(begin
			(define unique_stages (extract_assoc
				(reduce (filter (coalesceNil stages '()) (lambda (stage)
					(not (invocation_group_stage? stages stage)))) (lambda (by_name stage)
						(set_assoc by_name (direct_group_join_canonical_name stage) stage)) '())
				(lambda (_name stage) stage)))
			(map unique_stages direct_group_join_warm_prepare_expr)))))

(define direct_group_join_presence_index (lambda (ags)
	(reduce (produceN (count ags)) (lambda (found index)
		(if (>= found 0)
			found
			(if (expression_equal? (nth ags index) aggregate_count_descriptor) index -1))) -1)))

(define build_direct_group_join_leaf_using_recipe (lambda (schema all_sources leaf future_aliases default_alias needed_exprs final_condition row_expr order_items offset_value limit_value allow_membership_recset column_recipe stages result_mode probe_context scalar_plan continuation outer_scan stage facts)
	(begin
		(define src (physical_join_leaf_source all_sources leaf))
		(define alias (source_alias src))
		(define scope_depth (- (count all_sources) (+ (count future_aliases) 1)))
		(define future_sources (join_optimizer_sources_for_order all_sources future_aliases))
		(define condition_parts (physical_partition_condition
			default_alias src future_sources final_condition))
		(define post_outer_condition (nth condition_parts 1))
		(define remaining_condition (nth condition_parts 2))
		(define continuation_expr (continuation remaining_condition row_expr order_items))
		(define ags (gs_aggregates stage))
		(define count_index (direct_group_join_presence_index ags))
		/* query_group_final_payload_expr intentionally addresses its canonical
		payload parameter by name so the same finalizer is shared with grouped
		carriers. Bind that exact symbol here. */
		(define payload_symbol (quote payload))
		(define matched (if (< count_index 0) true
			(list (quote >) (list (quote nth) payload_symbol count_index) 0)))
		(define final_payload (query_group_final_payload_expr ags 0))
		(define key_params (map (group_key_cols (gs_keys stage)) (lambda (col)
			(symbol (concat alias "." col)))))
		(define aggregate_params (map ags (lambda (ag)
			(symbol (concat alias "." (group_stage_aggregate_column stage ag))))))
		(define lookup_values (map (qassoc_get (gs_facts stage) (quote lookup-keys) '())
			(lambda (expr) (lower_column_expr_for_join all_sources default_alias expr))))
		(define aggregate_values (map (produceN (count ags)) (lambda (i)
			(list (quote nth) (quote __direct_group_final_payload) i))))
		(define bound_continuation (cons
			(list (quote lambda) (merge (list key_params aggregate_params))
				(if (equal? post_outer_condition true)
					continuation_expr
					(list (quote if)
						(lower_column_expr_for_join_truth_context all_sources default_alias
							post_outer_condition (probe_work_context_rows_for_alias probe_context alias))
						continuation_expr
						(join_scan_skip_expr result_mode))))
			(map (merge (list lookup_values aggregate_values)) (lambda (value)
				(list (quote if) matched value nil)))))
		(list
			(list (quote lambda) (list payload_symbol)
				(list
					(list (quote lambda) (list (quote __direct_group_final_payload)) bound_continuation)
					final_payload))
			(direct_group_join_scan_expr all_sources default_alias stage scope_depth)))))

(define strip_scan_access_path_predicate (lambda (condition candidate)
	(if (nil? candidate)
		condition
		(begin
			(define predicate (qassoc_get candidate (quote predicate) true))
			(combine_where_terms
				(filter (split_and_terms (coalesceNil condition true)) (lambda (term)
					(not (equal? term predicate))))
				true)))))

/* A predicate on a scalar value from a unique lookup can restrict its outer
source before unrelated membership probes. The original predicate remains in
its ordinary join continuation, including missing-row and NULL semantics. */
(define unique_scalar_filter_column (lambda (stages sources expr)
	(match expr
		((symbol get_column) alias ic col _col_ic)
		(begin
			(define src (find sources (lambda (source)
				(source_alias_matches? source (source_alias source) alias ic)) nil))
			(define stage (if (nil? src) nil
				(if (stage_output_relation? (source_relation src))
					(stage_for_output_relation stages (source_relation src))
					(stage_for_group_cache_source stages src))))
			(if (nil? stage) nil (list stage col src)))
		_ nil)))

(define unique_scalar_filter_value (lambda (stages sources expr)
	(match expr
		((symbol scalar_cardinality_probe) stage col) (list stage col nil)
		((quote scalar_cardinality_probe) stage col) (list stage col nil)
		((symbol scalar_first_probe) stage col) (list stage col nil)
		((quote scalar_first_probe) stage col) (list stage col nil)
		((symbol scalar_first_probe) stage col _dependencies) (list stage col nil)
		((quote scalar_first_probe) stage col _dependencies) (list stage col nil)
		((symbol if)
			((symbol >) ((symbol coalesceNil) ((symbol get_column) count_alias count_ic count_col _count_col_ic) 0) 1)
			((symbol error) message)
			((symbol get_column) value_alias value_ic value_col value_col_ic))
		(if (and (equal? count_alias value_alias)
			(and (scalar_cardinality_failure_expr? message)
				(equal? count_col (aggregate_col_name aggregate_count_descriptor))))
			(unique_scalar_filter_column stages sources
				(list (quote get_column) value_alias value_ic value_col value_col_ic)) nil)
		_ (unique_scalar_filter_column stages sources expr))))

(define unique_scalar_filter_candidate (lambda (stages sources src future_sources term)
	(match term
		'(op left right)
		(if (not (equal? op (quote equal??))) nil
			(begin
				(define left_marker (unique_scalar_filter_value stages sources left))
				(define marker (if (nil? left_marker)
					(unique_scalar_filter_value stages sources right) left_marker))
				(define other (if (nil? left_marker) left right))
				(if (nil? marker) nil
					(begin
						(define stage (car marker))
						(define input (gs_input stage))
						(define lookup (qassoc_get (gs_facts stage) (quote lookup-keys) '()))
						(define target_col (if (equal? (count lookup) 1)
							(direct_column_name_for_alias src (car lookup)) nil))
						(define source_col (if (equal? (count (gs_keys stage)) 1)
							(direct_column_name_for_alias input (car (gs_keys stage))) nil))
						(define value_col (if (source_is_base_table? input)
							(relational_recmap_stage_value stage (cadr marker) input) nil))
						(define cache_source (nth marker 2))
						(define cache_has_count (contains? (map (gs_aggregates stage) aggregate_col_name)
							(aggregate_col_name aggregate_count_descriptor)))
						(define unique_input (scalar_order_lookup_cache_unique_input? stage))
						(define cache_available (and (not (nil? cache_source))
							(physical_helper_relation? (source_relation cache_source))))
						(if (and (scalar_value_stage? stage)
							(and (source_is_base_table? input)
								(and (or unique_input cache_available)
									(and (not (nil? target_col)) (not (nil? source_col))
										(recmap_direct_key_column? src target_col)
										(recmap_direct_key_column? input source_col)
										(not (nil? value_col))
										(equal? (qassoc_get (gs_facts stage) (quote condition) true) true)
										(not (physical_expr_refs_any_alias? sources (source_alias src)
											(source_aliases (cons src future_sources)) other))))))
							(if unique_input
								(list input source_col target_col
									(list (quote equal??)
										(list (quote get_column) (source_alias input) false value_col false) other)
									(planner_source_row_count input) input
									(list (quote equal??) (list (quote get_column) (source_alias input) false value_col false) other))
								/* A materialized scalar stage has unique group keys even without
								a declared base-table key. Keep overflowing groups as candidates:
								only the original row-local guard may raise their scalar error. */
								(list cache_source "k0" target_col
									(list (quote or)
										(if cache_has_count
											(list (quote >)
												(list (quote coalesceNil)
													(list (quote get_column) (source_alias cache_source) false
														(aggregate_col_name aggregate_count_descriptor) false) 0) 1) false)
										(list (quote equal??)
											(list (quote get_column) (source_alias cache_source) false (cadr marker) false) other))
									(planner_source_row_count input) input
									(list (quote equal??) (list (quote get_column) (source_alias input) false value_col false) other)))
							nil)))))
		_ nil)))

/* A not-yet-bound comparison relation can supply a query-local semijoin
population. This is a conservative candidate filter; the original scalar
predicate and cardinality guard still own their ordinary row-local evaluation. */
(define scalar_future_binder_carrier (lambda (stages sources src future_sources condition driver_condition planning_session)
	(begin
		(define descriptor (find (map (split_and_terms condition) (lambda (term)
			(match term
				'(op left right)
				(if (not (equal? op (quote equal??))) nil
					(begin
						(define left_marker (unique_scalar_filter_value stages sources left))
						(define marker (if (nil? left_marker) (unique_scalar_filter_value stages sources right) left_marker))
						(define other (if (nil? left_marker) left right))
						(define binder (find future_sources (lambda (source)
							(and (source_is_base_table? source) (and (not (source_outer? source))
								(not (nil? (direct_column_name_for_alias source other)))))) nil))
						(if (or (nil? marker) (nil? binder)) nil
							(begin
								(define stage (car marker))
								(define input (gs_input stage))
								(define lookup (qassoc_get (gs_facts stage) (quote lookup-keys) '()))
								(define target_col (if (equal? (count lookup) 1) (direct_column_name_for_alias src (car lookup)) nil))
								(define key_col (if (equal? (count (gs_keys stage)) 1) (direct_column_name_for_alias input (car (gs_keys stage))) nil))
								(define value_col (if (source_is_base_table? input) (relational_recmap_stage_value stage (cadr marker) input) nil))
								(define cache_source (nth marker 2))
								(define unique_input (scalar_order_lookup_cache_unique_input? stage))
								(if (and (scalar_value_stage? stage) (and (not (nil? target_col)) (and (not (nil? key_col))
									(and (not (nil? value_col)) (and (recmap_direct_key_column? src target_col)
										(recmap_direct_key_column? input key_col)
										(recmap_direct_key_column? input value_col)
										(recmap_direct_key_column? binder (direct_column_name_for_alias binder other))
										(equal? (qassoc_get (gs_facts stage) (quote condition) true) true)
										(or unique_input (and (not (nil? cache_source)) (physical_helper_relation? (source_relation cache_source)))))))))
									(list stage input key_col value_col target_col binder (direct_column_name_for_alias binder other) cache_source unique_input) nil)))))
				_ nil))) (lambda (item) (not (nil? item))) nil))
		(if (nil? descriptor) nil
			(begin
				(define input (nth descriptor 1))
				(define binder (nth descriptor 5))
				(define binder_condition (car (physical_partition_condition (source_alias binder) binder
					(filter sources (lambda (source) (not (equal? (source_alias source) (source_alias binder))))) condition)))
				(define binder_rows (planner_source_row_count binder))
				(define selected_binder_rows (planner_row_count_after_selectivity binder sources (source_alias binder) binder_condition binder_rows planning_session))
				(define input_rows (planner_source_row_count input))
				(define driver_input_rows (planner_source_row_count src))
				(define driver_rows (planner_row_count_after_selectivity src sources (source_alias src) driver_condition driver_input_rows planning_session))
				(define selected_input_rows (* input_rows (div_null selected_binder_rows (max 1 binder_rows))))
				(define matching_rows (* driver_rows (div_null selected_input_rows (max 1 input_rows))))
				(define has_overflow (and (not (nth descriptor 8))
					(contains? (map (gs_aggregates (car descriptor)) aggregate_col_name) (aggregate_col_name aggregate_count_descriptor))))
				/* The binder RecSet evaluates its complete local predicate before
				projection. Charge row-local membership/scalar probes over that
				input population, including physical membership markers which no
				longer appear in expr_probe_stages. */
				(define binder_probe_branches (count (merge_unique (list
					(map (expr_probe_stages binder_condition) gs_id)
					(physical_membership_probe_stage_ids binder_condition)))))
				/* The later relation is scanned once for every surviving driver row.
				A scalar lookup alone misses these repeated scan startups. The
				semijoin only removes driver rows: its residual scalar comparison,
				binder predicate and cardinality guard still run normally. Charge
				the same continuation startup to both alternatives, with each
				alternative's estimated driver population. */
				(define continuation_cost (lambda (rows)
					(planner_cost (* rows planner_membership_scan_invocation_ns)
						0 0 0 0 0 0 0 rows 0.65)))
				(define baseline_cost (planner_cost_add
					(planner_membership_direct_probe_cost driver_rows)
					(continuation_cost driver_rows) driver_rows 0.65))
				(define candidate_cost (planner_cost_add
					(planner_cost_add (planner_cost_add
						(membership_projection_cost binder_rows selected_binder_rows input_rows '())
						(planner_membership_direct_probe_cost (* binder_rows binder_probe_branches)) selected_binder_rows 0.5)
						(membership_projection_cost input_rows selected_input_rows driver_input_rows '()) matching_rows 0.5)
					(planner_cost_add (planner_cost_add (planner_membership_direct_probe_cost matching_rows)
						(continuation_cost matching_rows) matching_rows 0.65)
						(if has_overflow (planner_membership_direct_probe_cost input_rows) (planner_zero_cost 0 0.5)) matching_rows 0.5)
					matching_rows 0.5))
				(define id (concat "scalar_binder_semijoin:" (source_alias src) ":" (fnv_hash descriptor)))
				(define choice (planner_physical_choice id (if (planner_cost_better? candidate_cost baseline_cost) "projected_recset" "late_lookup") '("projected_recset" "late_lookup") planning_session))
				(planner_record_physical_decision (list (list "decision_id" id) (list "decision" "scalar_binder_semijoin") (list "chosen" choice)
					(list "inputs" (list (list "binder_rows" binder_rows) (list "selected_binder_rows" selected_binder_rows) (list "binder_probe_branches" binder_probe_branches) (list "driver_rows" driver_rows) (list "binder_scan_invocations" driver_rows)
						(list "retained_binder_scan_invocations" matching_rows)))
					(list "alternatives" (list (list (list "plan" "projected_recset") (list "cost" (planner_cost_explain candidate_cost))) (list (list "plan" "late_lookup") (list "cost" (planner_cost_explain baseline_cost)))))) planning_session)
				(if (not (equal? choice "projected_recset")) nil
					(begin
						(define cols (extract_columns_for_alias binder binder_condition))
						(define binder_recset (compile_scan_plan (quote scan_recset) (physical_query_tx_symbol) (source_table_expr binder)
							(cons (quote list) cols) (list (quote lambda) (map cols (lambda (col) (scan_callback_symbol_for_alias (source_alias binder) col)))
								(lower_column_expr_for_join_truth_context sources (source_alias binder) binder_condition binder_rows))))
						(define matching_input (list (quote recset_project_join) (physical_query_tx_symbol) binder_recset
							(quoted_runtime_list (list (nth descriptor 6))) (source_table_expr input) (quoted_runtime_list (list (nth descriptor 3)))))
						(define target (list (quote recset_project_join) (physical_query_tx_symbol) matching_input
							(quoted_runtime_list (list (nth descriptor 2))) (source_table_expr src) (quoted_runtime_list (list (nth descriptor 4)))))
						(define overflow_source (nth descriptor 7))
						(define overflow_col (aggregate_col_name aggregate_count_descriptor))
						(define overflow (if (not has_overflow) nil
							(list (quote recset_project_join) (physical_query_tx_symbol)
								(compile_scan_plan (quote scan_recset) (physical_query_tx_symbol) (source_table_expr overflow_source)
									(quoted_runtime_list (list overflow_col))
									(list (quote lambda) (list (quote __scalar_group_count))
										(list (quote >) (list (quote coalesceNil) (quote __scalar_group_count) 0) 1)))
								(quoted_runtime_list '("k0")) (source_table_expr src) (quoted_runtime_list (list (nth descriptor 4))))))
						(define producer (if (nil? overflow) target
							(list (quote recset_union) (physical_query_tx_symbol) (cons (quote list) (list target overflow)))))
						(list (physical_query_session_symbol) "get_or_compute_scoped" (physical_query_scope_symbol) id
							(physical_query_tx_symbol) (list (quote lambda) (list (physical_query_tx_symbol)) producer)))))))))

(define unique_scalar_filter_carrier (lambda (stages sources src future_sources condition driver_condition planning_session)
	(begin
		(define driver_input_rows (planner_source_row_count src))
		(define driver_rows (planner_row_count_after_selectivity src sources
			(source_alias src) driver_condition driver_input_rows planning_session))
		/* Even an empty projection pays its calibrated scan/RecSet startup. A
		point probe below that lower bound cannot benefit from either carrier;
		avoid discovering and estimating lookup populations for this case. */
		(if (not (planner_cost_better? (membership_projection_cost 0 0 0 '())
			(planner_membership_direct_probe_cost driver_rows))) nil
			(begin
				(define candidate (find (map (split_and_terms (coalesceNil condition true)) (lambda (term)
					(unique_scalar_filter_candidate stages sources src future_sources term)))
					(lambda (item) (not (nil? item))) nil))
				(if (nil? candidate) (scalar_future_binder_carrier stages sources src future_sources condition driver_condition planning_session)
					(begin
						(define input (car candidate))
						(define predicate (nth candidate 3))
						(define input_rows (nth candidate 4))
						/* Projection visits the complete target; late lookup only visits rows
						accepted by this leaf, including its owned primary-key predicates. */
						(define estimate_input (nth candidate 5))
						(define selected_rows (planner_row_count_after_selectivity estimate_input (list estimate_input)
							(source_alias estimate_input) (nth candidate 6) input_rows planning_session))
						(define matching_rows (* driver_rows (div_null selected_rows (max 1 input_rows))))
						(define base_cost (planner_membership_direct_probe_cost driver_rows))
						(define projected_cost (planner_cost_add
							(membership_projection_cost input_rows selected_rows driver_rows
								(list (list (quote membership_driver_input_rows) driver_input_rows)))
							(planner_membership_direct_probe_cost matching_rows) matching_rows 0.55))
						(define id (concat "unique_scalar_filter:" (source_alias src) ":" (fnv_hash predicate)))
						(define normal (if (planner_cost_better? projected_cost base_cost) "projected_recset" "late_lookup"))
						(define chosen (planner_physical_choice id normal '("projected_recset" "late_lookup") planning_session))
						(planner_record_physical_decision (list (list "decision_id" id)
							(list "decision" "unique_scalar_filter") (list "chosen" chosen)
							(list "inputs" (list (list "source_rows" input_rows) (list "driver_rows" driver_rows)
								(list "selected_rows" selected_rows) (list "matching_rows" matching_rows)))
							(list "alternatives" (list
								(list (list "plan" "projected_recset") (list "cost" (planner_cost_explain projected_cost)))
								(list (list "plan" "late_lookup") (list "cost" (planner_cost_explain base_cost)))))) planning_session)
						(if (not (equal? chosen "projected_recset")) nil
							(begin
								(define cols (extract_columns_for_alias input predicate))
								(list (quote recset_project_join) (physical_query_tx_symbol)
									(compile_scan_plan (quote scan_recset) (physical_query_tx_symbol) (source_table_expr input)
										(cons (quote list) cols)
										(list (quote lambda) (map cols (lambda (col) (scan_callback_symbol_for_alias (source_alias input) col)))
											(lower_column_expr_for_join sources (source_alias input) predicate)))
									(quoted_runtime_list (list (nth candidate 1)))
									(source_table_expr src) (quoted_runtime_list (list (nth candidate 2)))))))))))))

/* A necessary inner-join truth condition may restrict an inner scan
before its ordered traversal. Retain every join and residual: this is an identity
prefilter, never a replacement for multiplicity or nullable-side evaluation.
Only direct numeric keys are eligible; physical projections do not implement
SQL text collations. Group keys inherit that proof from their base input. */
(define join_truth_key_source (lambda (stages src col)
	(begin
		(define stage (stage_for_group_cache_source stages src))
		(if (not (group_stage? stage)) (list src col)
			(reduce (produceN (count (gs_keys stage))) (lambda (found i)
				(coalesceNil found (if (equal? col (group_key_col_name i))
					(begin
						(define input (gs_input stage))
						(define input_col (direct_column_name_for_alias input (nth (gs_keys stage) i)))
						(if (nil? input_col) nil (list input input_col))) nil))) nil)))))

(define join_truth_direct_key_column? (lambda (stages src col)
	(begin
		(define key (join_truth_key_source stages src col))
		(and (not (nil? key)) (recmap_direct_key_column? (car key) (cadr key))))))

/* Guard the proof actually used, not helper aggregate columns published by
preparation. Group coordinates refer to their immutable logical base key. */
(define join_truth_record_key_guards (lambda (stages src columns planning_session)
	(reduce columns (lambda (_ col)
		(begin
			(define key (join_truth_key_source stages src col))
			(define input (car key))
			/* Named native/virtual sources have a current column owner. Lexical
			inputs retain their immutable declaration contract from input binding. */
			(define condition (if (string? (source_relation input))
				(list 'recmap_direct_key_declaration?
					(list 'get_column_schema (source_schema input) (source_relation input)
						((source_storage_column_declaration input (cadr key)) "Field") 'tx))
				(list 'recmap_direct_key_column? (list 'quote input) (cadr key))))
			(planner_record_guard_condition condition planning_session "semantic"))) nil)))

(define join_truth_projection_costs (lambda (driver_rows driver_shards lookup_rows matching_rows key_width probe_rows)
	(begin
		(define accepted_rows (if (<= lookup_rows 0) 0
			(min probe_rows (* probe_rows (/ matching_rows lookup_rows)))))
		(list
			(planner_cost 0 0 (* probe_rows planner_membership_direct_probe_row_ns) 0 0 0 0 0 probe_rows 0.65)
			(planner_cost
				(+ planner_membership_recset_startup_ns (* driver_shards planner_membership_scan_invocation_ns))
				(+ (* matching_rows key_width planner_membership_map_column_row_ns)
					(* driver_rows (+ planner_membership_scan_row_ns
						(* key_width planner_membership_filter_column_row_ns)
						planner_membership_expression_operation_row_ns)))
				(* accepted_rows planner_membership_direct_probe_row_ns) 0 0
				(* accepted_rows planner_membership_recset_build_row_ns)
				(* accepted_rows 8) 0 accepted_rows 0.65)))))

(define join_truth_project_if_cheaper (lambda (tx producer lookup lookup_keys driver driver_keys probe_work_rows)
	(begin
		(define rows (scan_estimate driver))
		(define work (min rows probe_work_rows))
		(define shards (table_shard_count driver))
		(define lookup_rows (scan_estimate lookup))
		/* Do not even build the truth carrier when a zero-match projection
		cannot recover its full-table setup through the active probe workload. */
		(define minimum (join_truth_projection_costs rows shards lookup_rows 0 (count driver_keys) work))
		(if (not (planner_cost_better? (cadr minimum) (car minimum))) nil
			(begin
				(define carrier (producer))
				(define costs (join_truth_projection_costs rows shards lookup_rows (recset_count carrier) (count driver_keys) work))
				(if (planner_cost_better? (cadr costs) (car costs))
					(recset_project_join tx carrier lookup_keys driver driver_keys) nil))))))

/* The memo owns a physical projection, so its identity includes both aligned
key lists as well as the optional-access workload that selects its producer. */
(define join_truth_projection_key (lambda (src lookup predicate lookup_keys driver_keys work)
	(concat "join_truth_projection:" (stable_structural_hash
		(list src lookup predicate lookup_keys driver_keys work) true))))

(define join_truth_access_candidates (lambda (stages sources src future_sources default_alias condition bound_condition probe_work_rows planning_session tx)
	(begin
		/* Nullable ON predicates constrain matches, not the preserved rows.
		Only WHERE and mandatory inner edges may prove a necessary prefilter. */
		(define terms (split_and_terms condition))
		(filter (map future_sources (lambda (lookup)
			(begin
				(define edge (candidate_recset_edge_columns sources default_alias lookup src terms))
				(define predicate (candidate_recset_local_condition sources default_alias (source_alias lookup) terms false))
				(define lookup_stage (stage_for_group_cache_source stages lookup))
				(if (or (source_outer? lookup)
					(or (and (group_stage? lookup_stage) (stage_has_residual_outer_refs? lookup_stage))
						(or (not (query_result_reusable_using_stages? stages predicate))
							(or (empty_list? (car edge)) (equal? predicate true))))) nil
					(if (not (and
						(reduce (car edge) (lambda (ok col) (and ok (join_truth_direct_key_column? stages lookup col))) true)
						(reduce (cadr edge) (lambda (ok col) (and ok (join_truth_direct_key_column? stages src col))) true))) nil
						(begin
							(join_truth_record_key_guards stages lookup (car edge) planning_session)
							(join_truth_record_key_guards stages src (cadr edge) planning_session)
							(define rows (planner_source_row_count lookup))
							(if (and (not (nil? rows)) (or (> rows 0) (not (group_stage? lookup_stage))))
								(planner_record_source_row_count_guard lookup rows planning_session) nil)
							(define driver_stage (stage_for_group_cache_source stages src))
							(define probe_rows (if (group_stage? driver_stage)
								(coalesceNil (planner_stage_input_rows (gs_input driver_stage)) rows)
								(planner_estimate_planning_value
									(planner_source_row_estimate_using_stages stages src) rows)))
							(define key_sets (unique_lookup_key_sets src (join_optimizer_source_stage stages src)))
							(define bound_keys (filter (if (empty_list? key_sets) '() (car key_sets)) (lambda (col)
								(reduce (split_and_terms bound_condition) (lambda (found term)
									(or found (unique_lookup_join_term? default_alias src col term))) false))))
							/* The existing probe context counts invocations of a whole leaf.
							A bound index visits only its segment per invocation. Use the same
							strongest-key NDV as nested-scan costing; correlated keys do not
							justify multiplying their distinct counts. The projection still
							pays for the complete target relation, not this segment. */
							(define bound_distinct (reduce bound_keys (lambda (distinct col)
								(max distinct (join_optimizer_bound_key_distinct stages sources default_alias
									src col bound_condition planning_session tx))) 1))
							(define work (/ (coalesceNil (planner_literal_value probe_work_rows planning_session) probe_rows) bound_distinct))
							(define measured_rows (planner_source_row_count src))
							(if (and (not (nil? measured_rows)) (or (> measured_rows 0) (not (group_stage? driver_stage))))
								(planner_record_source_row_count_guard src measured_rows planning_session) nil)
							(define driver_rows (if (and (group_stage? driver_stage)
								(or (nil? measured_rows) (<= measured_rows 0))) probe_rows
								(planner_estimate_planning_value
									(planner_source_row_estimate_using_stages stages src) probe_rows)))
							(define minimum (join_truth_projection_costs driver_rows 1 rows 0 (count (cadr edge)) work))
							(define truth (if (planner_cost_better? (cadr minimum) (car minimum))
								(physical_scalar_truth_plan sources lookup default_alias predicate probe_rows rows stages planning_session) nil))
							(define carrier (physical_scalar_truth_plan_carrier truth))
							(if (nil? carrier) nil
								(list (physical_query_session_symbol) "get_or_compute_scoped"
									(physical_query_scope_symbol)
									(join_truth_projection_key src lookup predicate (car edge) (cadr edge) work)
									(physical_query_tx_symbol)
									(list (quote lambda) (list (physical_query_tx_symbol))
										(list (quote join_truth_project_if_cheaper) (physical_query_tx_symbol)
											(list (quote lambda) '() carrier)
											(source_table_expr_using stages lookup nil) (quoted_runtime_list (car edge))
											(source_table_expr_using stages src nil) (quoted_runtime_list (cadr edge)) work))))))))))
			(lambda (item) (not (nil? item)))))))

(define join_truth_access_source (lambda (stages src input candidates)
	(if (empty_list? candidates) input
		(list (quote begin)
			(list (quote define) (quote __join_truth_carriers)
				(list (quote filter) (cons (quote list) candidates)
					(list (quote lambda) (list (quote carrier)) (list (quote not) (list (quote nil?) (quote carrier))))))
			(list (quote if) (list (quote empty_list?) (quote __join_truth_carriers)) input
				(list (quote recset_intersect) (physical_query_tx_symbol)
					(if (equal? input (source_table_expr_using stages src nil))
						(quote __join_truth_carriers)
						(list (quote cons) (candidate_recset_filter_source src input true)
							(quote __join_truth_carriers)))))))))

/* A logical joined operand is an uncorrelated producer, not a stored row bag.
Its fixed state records ON matches before applying the consumer's WHERE.
Row and shard merges retain the caller's existing reducer algebra. */
(define build_join_operand_leaf_using_recipe (lambda (all_sources src leaf future_aliases default_alias final_condition row_expr order_items result_mode probe_context continuation outer_scan)
	(begin
		(define producer (source_relation src))
		(define grouped (grouped_derived_relation? producer))
		/* Its dependent stages belong to the complete producer. The shared
		prepare/core/postlude contract below preserves their scope while the
		match-state reducer performs NULL extension at the enclosing boundary. */
		(define alias (source_alias src))
		(define prepared (if (or (union_block? producer) grouped) (list '() producer '())
			(prepare_simple_query_block_physical_core producer)))
		(define core (nth prepared 1))
		(define fields (if (union_block? core) (union_canonical_fields core) (qb_fields core)))
		(define names (binding_field_titles fields))
		(define params (map names (lambda (column) (scan_callback_symbol_for_alias alias column))))
		(define condition (combine_where final_condition
			(join_optimizer_node_condition (join_optimizer_leaf_predicates leaf))))
		(define parts (physical_partition_condition default_alias src
			(join_optimizer_sources_for_order all_sources future_aliases) condition))
		(define consumer (continuation (nth parts 2) row_expr order_items))
		(define accepted (combine_where (car parts) (cadr parts)))
		(define consumer (if (logical_scalar_equal? accepted true) consumer
			(list 'if (lower_column_expr_for_join_truth_context all_sources default_alias accepted
				(probe_work_context_rows_for_alias probe_context alias)) consumer (join_scan_skip_expr result_mode))))
		(define candidate (mark_outer_join_symbols all_sources alias
			(lower_column_expr_for_join_truth_context all_sources default_alias
				(coalesceNil (source_join_expr src) true)
				(probe_work_context_rows_for_alias probe_context alias))))
		(define reduces (join_scan_reduce? result_mode))
		(define row_reduce (join_scan_reduce_expr result_mode (not (empty_list? future_aliases))))
		(define shard_reduce (join_scan_shard_reduce_expr result_mode))
		(define neutral (join_scan_neutral_expr result_mode))
		/* The matched and NULL-extended rows run the same continuation.
		Bind its code once in the caller, preserving the original row parameters.
		Only a real ON match sets the flag, regardless of the following WHERE. */
		(define optional (or outer_scan (source_outer? src)))
		(define emit (symbol (concat "__join_operand_emit:" alias)))
		/* Only an optional operand needs a separate ON-match flag. For an
		unconditional required operand every input reaches the continuation.
		Its row and shard reducers already handle WHERE skips and real NULLs.
		Keep the flag for conditional folds to distinguish an empty shard. */
		(define direct (and (not optional) (or (not reduces) (logical_scalar_equal? candidate true))))
		(define mapper (if direct (list 'lambda params (if reduces consumer (list 'if candidate consumer nil)))
			(list 'lambda params
				(list 'if candidate (list 'list true (if optional (cons emit params) consumer))
					(list 'list false nil)))))
		(define initial (if direct neutral (list 'list false neutral)))
		(define fold (if direct (if reduces row_reduce group_fill_reduce) (join_operand_tuple_reduce_expr row_reduce reduces)))
		(define combine (if direct (if reduces shard_reduce group_fill_reduce) (join_operand_tuple_reduce_expr shard_reduce reduces)))
		(define scan (if (and (query_block? core) (empty_list? (qb_sources core)))
			/* This one implicit row executes inside the actual join caller.
			Keep its scalar evaluation once, but lower free reads in that frame. */
			(lower_zero_source_query_block_as_dataset_reduce core fields mapper
				fold initial
				(lambda (expression) (lower_column_expr_for_join all_sources default_alias expression)))
			((if (union_block? core) lower_union_as_dataset_reduce lower_query_block_as_dataset_reduce)
				core fields mapper fold initial combine)))
		(define state (symbol (concat "__join_operand_state:" alias)))
		/* The consumer already binds the result exactly once. Only cleanup
		needs a local copy across its effects. Never publish that temporary
		in the surrounding invocation from an argument expression. */
		(define scan (if (empty_list? (nth prepared 2))
			(if (empty_list? (nth prepared 0)) scan
				(cons 'begin (merge (nth prepared 0) (list scan))))
			(cons 'begin (merge (list (nth prepared 0)
				(list (list 'define state scan)) (nth prepared 2) (list state))))))
		(define missing (cons emit (map names (lambda (_name) nil))))
		(define missing (if reduces (list row_reduce neutral missing) missing))
		(define result (list (list 'lambda (list state)
			(list 'if (list 'car state) (list 'cadr state)
				(if optional missing neutral))) scan))
		(if direct scan optional (list '!begin (list 'define emit (list 'lambda params consumer)) result) result))))

(define build_first_partition_join_leaf_using_recipe (lambda (all_sources src leaf future_aliases default_alias final_condition row_expr order_items stages result_mode probe_context continuation outer_scan stage)
	(begin
		(define alias (source_alias src))
		(define bound_sources (filter all_sources (lambda (source)
			(not (contains? (cons alias future_aliases) (source_alias source))))))
		(if (and (first_partition_probe_supported? stage)
			(scalar_probe_bindings_complete? stage bound_sources)) true
			(neumann_fail "build_queryplan" "bounded row partition requires its complete bound caller prefix"))
		(define condition (combine_where final_condition
			(join_optimizer_node_condition (join_optimizer_leaf_predicates leaf))))
		(define parts (physical_partition_condition default_alias src
			(join_optimizer_sources_for_order all_sources future_aliases) condition))
		(define consumer (continuation (nth parts 2) row_expr order_items))
		(define accepted (combine_where (car parts) (cadr parts)))
		(define consumer (if (equal? accepted true) consumer
			(list 'if (lower_column_expr_for_join_truth_context all_sources default_alias accepted
				(probe_work_context_rows_for_alias probe_context alias)) consumer (join_scan_skip_expr result_mode))))
		(define candidate (mark_outer_join_symbols all_sources alias
			(lower_column_expr_for_join_truth_context all_sources default_alias
				(coalesceNil (source_join_expr src) true) (probe_work_context_rows_for_alias probe_context alias))))
		(define aggregate (car (gs_aggregates stage)))
		(define column (group_stage_aggregate_column stage aggregate))
		(define names (merge (list (group_key_cols (gs_keys stage)) (list column))))
		(define params (map names (lambda (name) (scan_callback_symbol_for_alias alias name))))
		(define lookup_values (map (qassoc_get (gs_facts stage) 'lookup-keys '())
			(lambda (value) (lower_column_expr_for_join bound_sources default_alias value))))
		(define tuple (symbol (concat "__first_partition_tuple:" alias)))
		(define neutral (join_scan_neutral_expr result_mode))
		(define mapper (list 'lambda params (list 'if candidate (list 'list true consumer) (list 'list false nil))))
		(define produced (list (list 'lambda (list tuple)
			(list 'if (list 'nil? tuple) (list 'list false neutral)
				(cons mapper (merge (list lookup_values (list tuple))))))
			(lower_scalar_first_probe_expr bound_sources default_alias stage column stages
				(probe_work_context_rows_for_alias probe_context alias) 'value)))
		(define state (symbol (concat "__first_partition_state:" alias)))
		(define missing (cons (list 'lambda params consumer) (map names (lambda (_name) nil))))
		(define missing (if (join_scan_reduce? result_mode)
			(list (join_scan_reduce_expr result_mode (not (empty_list? future_aliases))) neutral missing) missing))
		(list (list 'lambda (list state)
			(list 'if (list 'car state) (list 'cadr state)
				(if (or outer_scan (source_outer? src)) missing neutral))) produced))))

(define build_join_scan_leaf_using_recipe (lambda (schema all_sources leaf future_aliases default_alias needed_exprs final_condition row_expr order_items offset_value limit_value allow_membership_recset column_recipe stages result_mode probe_context scalar_plan continuation outer_scan facts)
	(begin
		(define src (physical_join_leaf_source all_sources leaf))
		(if (or (query_block? (source_relation src)) (union_block? (source_relation src)))
			(build_join_operand_leaf_using_recipe all_sources src leaf future_aliases default_alias
				final_condition row_expr order_items result_mode probe_context continuation outer_scan)
			(begin
				(define partition (source_stage_output_stage stages src))
				(if (first_partition_row_stage? partition)
					(build_first_partition_join_leaf_using_recipe all_sources src leaf future_aliases default_alias
						final_condition row_expr order_items stages result_mode probe_context continuation outer_scan partition)

					(begin
						(define planning_session (planner_context_session facts))
						(define planning_tx (planner_context_tx facts))
						(define direct_group_stage
							(direct_group_probe_stage_for_block_source stages all_sources src needed_exprs))
						(if (not (nil? direct_group_stage))
							(build_direct_group_join_leaf_using_recipe
								schema all_sources leaf future_aliases default_alias needed_exprs final_condition
								row_expr order_items offset_value limit_value allow_membership_recset column_recipe
								stages result_mode probe_context scalar_plan continuation outer_scan direct_group_stage facts)
							(begin
								(define future_sources (join_optimizer_sources_for_order all_sources future_aliases))
								(if (not (or (source_is_base_table? src) (row_domain_relation? (source_relation src))))
									(neumann_fail "build_queryplan" "multi-source query-block lowering only supports base tables after untangle")
									true)
								(define group_lookup (qassoc_get probe_context 'group_lookup stages))
								(define alias (source_alias src))
								(define condition_parts (physical_partition_condition default_alias src future_sources final_condition))
								(define local_condition (nth condition_parts 0))
								(define post_outer_condition (nth condition_parts 1))
								(define remaining_condition (nth condition_parts 2))
								(define owned_condition (join_optimizer_node_condition
									(join_optimizer_leaf_predicates leaf)))
								(define condition (combine_where
									(source_join_expr src)
									(combine_where owned_condition local_condition)))
								(define ordered_sources (cons src future_sources))
								(define order_parts (split_order_items_for_join_driver
									ordered_sources default_alias src order_items stages final_condition '()))
								(define current_order_items (nth order_parts 0))
								(define remaining_order_items (nth order_parts 1))
								(define ranked_stage (row_number_stage_for_source stages src
									(combine_where (source_join_expr src) (combine_where owned_condition final_condition))))
								(if (not (nil? ranked_stage))
									(build_join_row_number_scan_pipeline all_sources src default_alias needed_exprs
										(combine_where owned_condition local_condition) post_outer_condition remaining_condition
										row_expr current_order_items remaining_order_items offset_value limit_value ranked_stage
										column_recipe stages result_mode probe_context (not (empty_list? future_aliases)) continuation outer_scan)
									(begin
										(define membership (driver_membership_for_source src condition))
										(define delay_limit_after_join (ordered_join_limit_requires_complete_rows?
											(join_optimizer_sources_for_order all_sources (cons alias future_aliases))
											default_alias final_condition offset_value limit_value stages planning_session))
										(define allow_ordered_batch (and (not (nil? membership))
											(and (not delay_limit_after_join)
												(and (not (empty_list? current_order_items))
													(and (query_limit_active? offset_value limit_value)
														(and (ordered_batch_stage_supported? (nth membership 0))
															(downstream_sources_at_most_one_driver_row?
																ordered_sources default_alias final_condition stages)))))))
										/* A row-number pipeline owns the order/limit continuation itself. Its
										logical requirement survives ORC/window lowering, whereas the stage may no
										longer be present in this leaf's local catalog. It can consume a projected
										RecSet but cannot execute a separate ordered-driver membership probe without
										first materializing the derived window. */
										(define direct_order_limit (and (not (empty_list? current_order_items))
											(query_limit_active? offset_value limit_value)))
										(define row_number_membership_consumer
											(membership_row_number_consumer? membership direct_order_limit))
										/* A unique point condition already bounds the driver to one row. Building
										a projected membership carrier cannot reduce that bound and would only add
										a second scan of the joined source. */
										/* Reduce transports rows to the caller; a local ORDER/LIMIT still owns
										a bounded consumer. Classify that window before the callback shape. */
										(define membership_plan (if (or (nil? membership)
											(or (source_unique_point_condition? src condition)
												(or delay_limit_after_join (not allow_membership_recset))))
											nil
											(recset_project_join_plan_for_membership_using src membership
												(if (or direct_order_limit row_number_membership_consumer)
													(quote order_limit)
													(if (join_scan_reduce? result_mode) (quote aggregate) (quote filter)))
												(if (and (not (empty_list? current_order_items))
													(query_limit_active? offset_value limit_value))
													(probe_limit_work_rows limit_value planning_session) nil)
												allow_ordered_batch
												false
												(prefiltered_driver_recset_expr_for_membership
													src (source_table_expr_using group_lookup src condition) condition membership)
												(+ (count (acceptance_required_sources
													(membership_downstream_sources all_sources src membership)
													default_alias final_condition))
													(count (merge_unique (list
														(expr_probe_stages final_condition)
														(physical_scalar_truth_plan_stages scalar_plan)))))
												(count (merge_unique (list
													(expr_probe_stages final_condition)
													(physical_scalar_truth_plan_stages scalar_plan))))
												(not row_number_membership_consumer)
												(quote join_leaf) planning_session planning_tx)))
										(define membership_strategy (if (nil? membership_plan) nil (car membership_plan)))
										(define use_batch_accept (equal? membership_strategy "ordered_batch_accept"))
										(define residual_probe_work_rows (membership_plan_residual_work_rows
											src membership membership_plan
											(probe_work_context_rows_for_alias probe_context alias)))
										/* A preceding membership carrier may radically reduce this leaf. Choose
										the scalar/EXISTS carrier only now, with that node-local cardinality. An
										adaptive batch keeps the marker inside its batch predicate so each batch
										runs the same lowerer with its own work estimate. */
										(define effective_scalar_plan (if (not (nil? scalar_plan))
											scalar_plan
											/* Inner leaves own their positive local truth filters, including when
											a preceding relational group drives them without a membership RecSet.
											Nullable LEFT-JOIN leaves retain the established condition lowering. */
											(if (or (and (nil? membership_plan) (or outer_scan (source_outer? src))) use_batch_accept) nil
												(physical_scalar_truth_plan all_sources src default_alias condition
													residual_probe_work_rows residual_probe_work_rows stages planning_session))))
										(define effective_scalar_carrier
											(physical_scalar_truth_plan_carrier effective_scalar_plan))
										(define scalar_carrier_driver (and (not (nil? effective_scalar_carrier))
											(equal? alias (car effective_scalar_plan))))
										/* A truth carrier attached to this leaf is one exact scan boundary. The
										join tree still decides whether the carrier is built at this node; storage
										decides how that already-built boundary is traversed. Keeping the latter out
										of physical lowering prevents a duplicate cardinality observation, guard and
										plan-cache variant for two representations of the same adaptive operator. */
										(define consumed_scalar_carrier effective_scalar_carrier)
										(define scalar_membership_filter false)
										(define scalar_membership_var (symbol (concat "__ordered_scalar_recset_"
											(if (nil? (physical_scalar_truth_plan_probe effective_scalar_plan))
												alias
												(gs_id (car (physical_scalar_truth_plan_probe effective_scalar_plan)))))))
										(define carrier_condition
											(rewrite_physical_scalar_truth_plan effective_scalar_plan condition))
										(define membership_table_expr (if (and
											(not (nil? membership_plan))
											(or (equal? membership_strategy "candidate_keyset")
												(equal? membership_strategy "prefiltered_candidate_keyset")))
											(cadr membership_plan)
											nil))
										/* Join-tree leaves consume the same ordered RHS key-index alternative as
										the top-level ordered lowerer. The index is bound outside the scan callback
										and is therefore built once per query, irrespective of tree depth. */
										(define membership_keysets (if (and (not (nil? membership))
											(equal? membership_strategy "driver_order_membership_probe"))
											(membership_keyset_bindings (list membership))
											'()))
										(define use_membership_keyset (not (empty_list? membership_keysets)))
										(if (expr_contains_driver_membership? condition)
											(planner_record_physical_decision (list
												(list "decision" "join_leaf_membership_consumer")
												(list "chosen" (if (nil? membership_table_expr)
													"per_row_probe" "projected_recset"))
												(list "inputs" (list
													(list "marker_resolved_to_driver" (not (nil? membership)))
													(list "marker_resolved_to_any_source"
														(reduce all_sources (lambda (found candidate_src)
															(or found (not (nil? (driver_membership_for_source candidate_src condition)))))
															false))
													(list "keyset_binding_count" (count membership_keysets))
													(list "carrier_allowed" allow_membership_recset)
													(list "limit_delayed" delay_limit_after_join)
													(list "projection_built" (not (nil? membership_table_expr))))))
												planning_session)
											nil)
										(define effective_membership (if (or use_batch_accept
											(not (nil? membership_table_expr))) membership nil))
										(define effective_condition (if use_membership_keyset
											(replace_driver_membership_keyset_markers carrier_condition membership_keysets)
											(strip_driver_membership_for_source src carrier_condition effective_membership)))
										(define row_number_stage_filter nil)
										/* A candidate-keyset choice makes the projected row positions this leaf's
										scan carrier even when later join leaves are continuations. A supported
										driver-probe choice instead keeps the base table and binds one RHS key index
										outside every continuation. The row-number pipeline still owns a base-table
										carrier, so it consumes a chosen candidate RecSet as a membership filter until
										it accepts an explicit source. */
										(define membership_driver (and
											(not (nil? membership_table_expr))
											(nil? row_number_stage_filter)))
										(define membership_filter (and (not (nil? membership_table_expr)) (not membership_driver)))
										/* Query-local access-path construction is safe only at the selected driver:
										inside a continuation it would rebuild the carrier once per outer row. This
										is an execution-scope capability, not a predicate- or text-specific rule.
										Join reorder has already selected the driver before this boundary. */
										(define access_path_build_allowed (and
											(not membership_driver)
											(nil? row_number_stage_filter)
											(equal? alias (probe_work_context_driver_alias probe_context))))
										(define access_path_order_window (if (and
											(not (empty_list? current_order_items))
											(query_limit_active? offset_value limit_value))
											(+ (coalesceNil (planner_literal_value offset_value planning_session) 0)
												(coalesceNil (planner_literal_value limit_value planning_session) 0))
											nil))
										(define access_path_candidates_before_point_check (if access_path_build_allowed
											(scan_access_path_candidates src all_sources default_alias effective_condition
												access_path_order_window planning_session planning_tx)
											'()))
										/* A unique point lookup already bounds downstream work. This capability
										check applies uniformly to every candidate; an enumerator must not hide a
										second operator decision behind its expression-shape recognizer. */
										(define access_path_candidates (if (and
											(not (empty_list? access_path_candidates_before_point_check))
											(source_unique_point_condition? src effective_condition))
											'()
											access_path_candidates_before_point_check))
										(define access_path_plan (choose_scan_access_path src access_path_candidates planning_session))
										(define access_path_candidate (cadr access_path_plan))
										(define access_path_selected (and (not (nil? access_path_candidate))
											(equal? (car access_path_plan)
												(qassoc_get access_path_candidate (quote plan) nil))))
										(define residual_condition
											(physical_numeric_in_intervals src
												(strip_scan_access_path_predicate effective_condition
													(if access_path_selected access_path_candidate nil)) planning_session))
										(define membership_var (symbol "__membership_recset"))
										(define membership_filter_expr (if membership_filter
											(recset_contains_call_expr membership_var)
											true))
										(define scalar_membership_filter_expr (if scalar_membership_filter
											(recset_contains_call_expr scalar_membership_var)
											true))
										(define filter_condition (combine_where scalar_membership_filter_expr
											(combine_where membership_filter_expr residual_condition)))
										(define filtercols (merge_unique (list
											(if (or membership_filter scalar_membership_filter)
												(list "$recset_contains") '())
											(join_filter_cols_for_alias all_sources default_alias alias residual_condition))))
										(define recipe_mapcols (join_recipe_mapcols column_recipe alias))
										(define raw_mapcols (if (nil? column_recipe)
											(join_cols_for_alias all_sources default_alias alias needed_exprs)
											recipe_mapcols))
										/* OR memberships can restrict a driving join leaf before its display
										joins. Reuse the same costed carriers and conservative candidate union
										as the single-source consumer; retain the complete residual predicate. */
										(define branch_bindings (if access_path_build_allowed
											(membership_or_recset_bindings src condition planning_session planning_tx) '()))
										(define branch_candidates (if (empty_list? branch_bindings) nil
											(membership_or_candidate_recset src (source_table_expr_using group_lookup src condition)
												condition branch_bindings)))
										(define unique_scalar_carrier (if (or membership_driver (source_outer? src)
											(nil? (qassoc_get facts (quote scalar_filter_condition) nil))) nil
											(unique_scalar_filter_carrier stages all_sources src future_sources
												(qassoc_get facts (quote scalar_filter_condition) final_condition) condition planning_session)))
										(define raw_base_table_expr (if membership_driver membership_table_expr
											(if (not (nil? unique_scalar_carrier)) unique_scalar_carrier
												(if (not access_path_selected)
													(source_table_expr_using group_lookup src condition)
													(scan_access_path_table_expr stages src access_path_candidate)))))
										/* Share each future truth projection across this query, including
										inner continuations reached through another binding. Finite windows retain their braking candidates;
										this alternative estimates a complete unbounded driver traversal. */
										(define join_truth_candidates (if (and
											(and (nil? row_number_stage_filter)
												(or (nil? (stage_for_group_cache_source group_lookup src))
													(not (stage_has_residual_outer_refs? (stage_for_group_cache_source group_lookup src)))))
											(and (not outer_scan) (and (not (source_outer? src))
												(not (query_limit_active? offset_value limit_value)))))
											(join_truth_access_candidates stages all_sources src
												(filter future_sources (lambda (lookup)
													(contains? (qassoc_get facts 'join_truth_required_aliases '()) (source_alias lookup)))) default_alias
												(qassoc_get facts (quote join_access_condition) final_condition) condition residual_probe_work_rows planning_session planning_tx) '()))
										(define raw_base_table_expr (join_truth_access_source stages src raw_base_table_expr join_truth_candidates))
										(define inherited_recmap_domain
											(qassoc_get facts (quote recmap_source_domain) nil))
										(define recmap_domain_driver (and (not (nil? inherited_recmap_domain))
											(equal? alias (qassoc_get facts
												(quote recmap_source_domain_alias) nil))))
										(define candidate_base_table_expr (if (nil? branch_candidates) raw_base_table_expr
											(if (equal? raw_base_table_expr (source_table_expr_using group_lookup src condition)) branch_candidates
												(list (quote recset_intersect) (physical_query_tx_symbol)
													(cons (quote list) (list raw_base_table_expr branch_candidates))))))
										(define base_table_expr (if (not recmap_domain_driver)
											candidate_base_table_expr
											(if (equal? candidate_base_table_expr (source_table_expr_using group_lookup src condition))
												inherited_recmap_domain
												(list (quote recset_intersect)
													(physical_query_tx_symbol)
													(cons (quote list) (list
														inherited_recmap_domain candidate_base_table_expr))))))
										(define table_expr (if (or (not scalar_carrier_driver) scalar_membership_filter)
											base_table_expr
											(if (equal? base_table_expr (source_table_expr_using group_lookup src condition))
												consumed_scalar_carrier
												(list (quote recset_intersect)
													(physical_query_tx_symbol)
													(cons (quote list) (list
														consumed_scalar_carrier
														base_table_expr))))))
										(define lowered_filter_condition (mark_outer_join_symbols
											all_sources
											alias
											(lower_column_expr_for_join_truth_context
												all_sources default_alias filter_condition
												(probe_work_context_rows_for_alias probe_context alias))))
										(define filter_expr (list (quote lambda)
											(map filtercols (lambda (col) (scan_callback_symbol_for_alias alias col)))
											lowered_filter_condition))
										(define batch_filter (if use_batch_accept
											(ordered_batch_filter_expr all_sources default_alias src condition
												(list membership) '()
												(probe_work_context_rows_for_alias probe_context alias) '() true planning_session)
											nil))
										(define continuation_expr (continuation remaining_condition row_expr remaining_order_items))
										(define map_body (if (equal? post_outer_condition true)
											continuation_expr
											(list (quote if)
												(lower_column_expr_for_join_truth_context
													all_sources default_alias post_outer_condition
													(probe_work_context_rows_for_alias probe_context alias))
												continuation_expr
												(join_scan_skip_expr result_mode))))
										(define combines_state (not (empty_list? future_aliases)))
										/* A terminal COUNT maps every accepted row to one. No skip
										marker can reach this callback. Shard and outer reductions
										still combine the original partial states. */
										(define count_row (and (not combines_state)
											(expression_equal? result_mode (list 'reduce '+ 0 '+))
											(expression_equal? map_body (list (list 'lambda '() 1)))
											(not (scan_requires_record_reference? filtercols raw_mapcols))))
										(define reduce_expr (if count_row '+ (join_scan_reduce_expr result_mode combines_state)))
										/* At the terminal fold the generated tuple owns all map reads.
										Keep predicate columns in the filter without decoding them again
										for the reducer. Preserve the full ABI for record references. */
										(define mapcols (if count_row '() (or combines_state (not (join_scan_reduce? result_mode))
											(scan_requires_record_reference? filtercols raw_mapcols)) raw_mapcols
											(match map_body
												(cons (symbol list) _items)
												(filter raw_mapcols (lambda (col)
													(sql_queryplan_guard_references_symbol? map_body (scan_callback_symbol_for_alias alias col))))
												_ raw_mapcols)))
										(define mapreduce_expr (match
											(list reduce_expr
												(map mapcols (lambda (col) (scan_callback_symbol_for_alias alias col)))
												(if count_row 1 map_body))
											'(nil params body) (list (quote lambda)
												(cons (quote __scan_acc) params) body)
											'(reducer params body) (scan_mapreduce_expr params reducer body)))
										(define scan_expr
											(if use_batch_accept
												(begin
													(define ordercols (scan_order_sort_columns_for_join_driver
														ordered_sources default_alias src current_order_items stages final_condition))
													(define tiebreaker_cols (filter (source_storage_primary_key_columns src)
														(lambda (col) (not (contains? ordercols col)))))
													(compile_scan_plan (quote scan_order_batch_accept)
														(physical_query_tx_symbol)
														table_expr
														(cons (quote list) filtercols)
														filter_expr batch_filter
														(cons (quote list) (merge (list ordercols tiebreaker_cols)))
														(cons (quote list) (merge (list
															(order_relations_for_source src current_order_items)
															(map tiebreaker_cols (lambda (col)
																(canonical_order_relation <
																	(source_column_order_collation src col)))))))
														0 (coalesceNil offset_value 0) (coalesceNil limit_value -1)
														(cons (quote list) mapcols) mapreduce_expr
														(scan_plan_initializer (join_scan_neutral_expr result_mode))
														(or outer_scan (source_outer? src))))
												(if (and (empty_list? current_order_items)
													(and (not (query_limit_active? offset_value limit_value))
														(not recmap_domain_driver)
														(join_scan_native_reducer? filtercols mapcols future_sources map_body)))
													(compile_scan_plan (quote scan)
														(physical_query_tx_symbol)
														table_expr
														(cons (quote list) filtercols)
														filter_expr
														(cons (quote list) mapcols)
														mapreduce_expr
														(join_scan_neutral_expr result_mode)
														(join_scan_shard_reduce_expr result_mode)
														(or outer_scan (source_outer? src)))
													(compile_scan_plan (quote scan_order)
														(physical_query_tx_symbol)
														table_expr
														(cons (quote list) filtercols)
														filter_expr
														(cons (quote list) (if (empty_list? current_order_items) '()
															(scan_order_sort_columns_for_join_driver ordered_sources default_alias src current_order_items stages final_condition)))
														(cons (quote list) (if (empty_list? current_order_items) '() (order_relations_for_source src current_order_items)))
														0
														(coalesceNil offset_value 0)
														(coalesceNil limit_value -1)
														(cons (quote list) mapcols)
														mapreduce_expr
														(scan_plan_initializer (join_scan_neutral_expr result_mode))
														(or outer_scan (source_outer? src))))))
										(define membership_bound_scan (if membership_filter
											(list
												(list (quote lambda) (list membership_var) scan_expr)
												membership_table_expr)
											scan_expr))
										(define scalar_bound_scan (if scalar_membership_filter
											(list
												(list (quote lambda) (list scalar_membership_var) membership_bound_scan)
												consumed_scalar_carrier)
											membership_bound_scan))
										(wrap_membership_recset_bindings
											(if (nil? branch_candidates) '() branch_bindings)
											(if use_membership_keyset
												(wrap_membership_keyset_bindings membership_keysets scalar_bound_scan)
												scalar_bound_scan)))))))))))))

/* Consume the logical join tree recursively. The right subtree is lowered as
the continuation of the left subtree, so join-node boundaries and outer-join
ownership remain available until the physical scans are emitted. */
(define build_join_tree_scan_using_recipe (lambda (schema all_sources tree future_aliases default_alias needed_exprs final_condition row_expr order_items offset_value limit_value allow_membership_recset column_recipe stages result_mode probe_context scalar_plan continuation outer_scan facts)
	(match tree
		((symbol join-leaf) _alias)
		(build_join_scan_leaf_using_recipe schema all_sources tree future_aliases default_alias needed_exprs final_condition row_expr order_items offset_value limit_value allow_membership_recset column_recipe stages result_mode probe_context scalar_plan continuation outer_scan facts)
		((quote join-leaf) alias)
		(build_join_tree_scan_using_recipe schema all_sources (make_join_optimizer_leaf alias) future_aliases default_alias needed_exprs final_condition row_expr order_items offset_value limit_value allow_membership_recset column_recipe stages result_mode probe_context scalar_plan continuation outer_scan facts)
		((symbol join-leaf) _alias _predicates)
		(build_join_scan_leaf_using_recipe schema all_sources tree future_aliases default_alias needed_exprs final_condition row_expr order_items offset_value limit_value allow_membership_recset column_recipe stages result_mode probe_context scalar_plan continuation outer_scan facts)
		((quote join-leaf) alias predicates)
		(build_join_tree_scan_using_recipe schema all_sources
			(list (quote join-leaf) alias predicates) future_aliases default_alias needed_exprs
			final_condition row_expr order_items offset_value limit_value allow_membership_recset
			column_recipe stages result_mode probe_context scalar_plan continuation outer_scan facts)
		((symbol join-node) kind left right predicates)
		(begin
			/* NULL extension is a property of the LEFT boundary, independent of
			whether its nullable relation is one leaf or a complete reordered subtree.
			The recursive scan carries outer_scan into that subtree; its neutral path
			emits exactly one all-NULL composite row when no descendant row satisfies
			the boundary predicate. Nested LEFT nodes retain their own boundary and
			therefore perform their own NULL extension without materialization. */
			(define right_aliases (join_optimizer_tree_aliases right))
			(define node_condition (join_optimizer_node_condition predicates))
			(build_join_tree_scan_using_recipe
				schema all_sources left (merge_unique (list right_aliases future_aliases))
				/* Feed node predicates through the same partitioning walk as residual
				WHERE terms. Besides evaluating them at the first fully-bound node, this
				makes a rejecting downstream predicate visible before the left carrier
				chooses whether its native LIMIT is semantically safe. */
				default_alias needed_exprs (combine_where final_condition node_condition) row_expr
				order_items offset_value limit_value allow_membership_recset column_recipe stages result_mode probe_context scalar_plan
				(lambda (left_condition left_row_expr left_order_items)
					(build_join_tree_scan_using_recipe
						schema all_sources right future_aliases
						default_alias needed_exprs left_condition left_row_expr
						left_order_items 0 -1 allow_membership_recset column_recipe stages result_mode probe_context scalar_plan continuation
						(equal? kind (quote left-outer)) facts))
				outer_scan facts))
		((quote join-node) kind left right predicates)
		(build_join_tree_scan_using_recipe schema all_sources
			(make_join_optimizer_node kind left right predicates) future_aliases
			default_alias needed_exprs final_condition row_expr order_items offset_value limit_value
			allow_membership_recset column_recipe stages result_mode probe_context scalar_plan continuation outer_scan facts)
		_ (neumann_fail "build_queryplan" "malformed logical join tree"))))

/* An entire nullable subtree, including its inner joins, constrains matches
only. Its predicates and aliases cannot prove a prefilter of preserved rows. */
(define join_truth_required_tree_facts (lambda (tree)
	(match tree
		'(join-leaf alias predicates) (list (list alias) predicates)
		'(join-leaf alias) (list (list alias) '())
		'(join-node kind left right predicates)
		(begin
			(define l (join_truth_required_tree_facts left))
			(if (equal? kind 'left-outer) l
				(begin
					(define r (join_truth_required_tree_facts right))
					(list (merge_unique (list (car l) (car r)))
						(merge (list (cadr l) (cadr r)
							(filter predicates (lambda (predicate)
								(not (equal? (join_order_pred_origin predicate) 'outer-on))))))))))
		_ (list '() '()))))

(define join_truth_required_condition (lambda (condition tree)
	(combine_where_terms (merge (list (split_and_terms condition)
		(map (cadr (join_truth_required_tree_facts tree)) join_order_pred_expr))) true)))

(define build_join_scan_with_mapper_using_recipe (lambda (schema all_sources sources default_alias needed_exprs final_condition row_expr order_items offset_value limit_value allow_membership_recset column_recipe stages result_mode probe_work_rows scalar_plan facts)
	(begin
		/* Retained operands consume the same outer callback frame as their
		join predicate. Include only their actual free reads in driver columns;
		local relation fields and inert declaration catalogs are not callers. */
		(define needed_exprs (merge (list needed_exprs (merge (map all_sources (lambda (source)
			(if (or (query_block? (source_relation source)) (union_block? (source_relation source)))
				(logical_relation_free_column_refs (source_relation source)) '())))))))
		(define tree (physical_join_plan_for_sources sources))

		/* Actual D/free input reads belong in map callbacks, including precomputed
		column recipes. They are neither fake predicates nor filter-only columns. */
		(define operand_inputs (merge_unique (map all_sources (lambda (source)
			(logical_source_input_exprs stages source)))))
		(define needed_exprs (merge (list needed_exprs operand_inputs)))
		(define column_recipe (if (nil? column_recipe) nil
			(reduce operand_inputs (lambda (recipe expression)
				(collect_join_columns_acc all_sources default_alias nil expression recipe)) column_recipe)))
		/* Carrier discovery needs the complete WHERE even after predicate ownership
		assigns its ordinary evaluation to a later leaf. Do not move ON predicates. */
		(define carrier_facts (if (or (nil? (find stages scalar_value_stage? nil))
			(nil? (find (split_and_terms (coalesceNil final_condition true)) (lambda (term)
				(match term '(op _left _right) (equal? op (quote equal??)) _ false)) nil))) facts
			(qassoc_set facts (quote scalar_filter_condition) final_condition)))
		/* Keep the full proven join predicates available for physical identity
		prefilters after predicate ownership assigns their ordinary evaluation. */
		(define carrier_facts (qassoc_set carrier_facts (quote join_access_condition)
			(join_truth_required_condition final_condition tree)))
		(define carrier_facts (qassoc_set carrier_facts 'join_truth_required_aliases
			(car (join_truth_required_tree_facts tree))))
		(define probe_context (join_scan_probe_context tree all_sources probe_work_rows stages
			(planner_context_session facts) (planner_context_tx facts)))
		(define residual_condition (if (nil? tree) final_condition
			(condition_without_join_tree_predicates final_condition tree)))
		(define terminal (lambda (remaining_condition final_row_expr remaining_order_items)
			(begin
				(if (not (empty_list? remaining_order_items))
					(neumann_fail "build_queryplan" "ORDER BY requires a storage carrier")
					true)
				(if (equal? (coalesceNil remaining_condition true) true)
					final_row_expr
					(list (quote if)
						(lower_column_expr_for_join_truth_context
							all_sources default_alias remaining_condition
							(probe_work_context_default_rows probe_context))
						final_row_expr
						(join_scan_skip_expr result_mode))))))
		(if (nil? tree)
			(terminal residual_condition row_expr order_items)
			(build_join_tree_scan_using_recipe
				schema all_sources tree '() default_alias needed_exprs residual_condition row_expr
				order_items offset_value limit_value allow_membership_recset column_recipe stages result_mode probe_context
				scalar_plan terminal false carrier_facts)))))

(define build_join_scan_pipeline_using_recipe (lambda (schema all_sources sources default_alias needed_exprs final_condition row_expr order_items offset_value limit_value allow_membership_carrier probe_work_rows column_recipe stages scalar_plan facts)
	(build_join_scan_with_mapper_using_recipe
		schema all_sources sources default_alias needed_exprs final_condition row_expr
		order_items offset_value limit_value allow_membership_carrier column_recipe stages
		(list (quote pipeline)) probe_work_rows scalar_plan facts)))

(define build_join_scan_reduce_using_recipe (lambda (schema all_sources sources default_alias needed_exprs final_condition row_expr order_items offset_value limit_value allow_membership_carrier probe_work_rows column_recipe stages reduce_expr neutral_expr shard_reduce_expr scalar_plan facts)
	(build_join_scan_with_mapper_using_recipe
		schema all_sources sources default_alias needed_exprs final_condition row_expr
		order_items offset_value limit_value allow_membership_carrier column_recipe stages
		(list (quote reduce) reduce_expr neutral_expr shard_reduce_expr) probe_work_rows scalar_plan facts)))

(define build_join_scan_sink (lambda (schema sources plan default_alias needed_exprs final_condition sink_expr stages)
	(build_join_scan_pipeline_using_recipe
		schema sources plan default_alias needed_exprs final_condition sink_expr
		'() 0 -1 false nil nil stages nil '())))

/* ------------------------------------------------------------------------- */
/* Canonical physical prejoin relations                                      */

(define prejoin_primary_key_columns (lambda (src)
	(source_storage_primary_key_columns src)))

(define prejoin_source_position (lambda (sources alias)
	(reduce (produceN (count sources)) (lambda (found i)
		(if (not (nil? found))
			found
			(if (equal?? (source_alias (nth sources i)) alias) i nil)))
		nil)))

(define prejoin_column_name (lambda (sources alias col)
	(begin
		(define pos (prejoin_source_position sources alias))
		(if (nil? pos)
			(neumann_fail "build_queryplan" (concat "prejoin source alias not found: " alias))
			(concat "s" pos "_" (stable_structural_hash col false))))))

(define prejoin_source_table_key (lambda (src)
	(list (source_schema src) (source_storage_relation src))))

(define prejoin_sources_distinct? (lambda (sources)
	(equal? (count sources)
		(count (reduce sources (lambda (keys src)
			(append_unique keys (serialize (prejoin_source_table_key src)))) '())))))

(define prejoin_sources_supported? (lambda (sources)
	(and (not (empty_list? sources))
		/* Only native base-table names define a prejoin carrier. Prove that
		input contract before comparing table identities; retained producers may
		carry compile-only planning handles, not serializable table names. */
		(reduce sources (lambda (supported src)
			(and supported
				(source_is_native_table? src)
				(not (source_invocation_lifetime? src))
				(not (source_outer? src))
				(not (empty_list? (prejoin_primary_key_columns src)))))
			true)
		(prejoin_sources_distinct? sources))))

(define prejoin_expr_contains_count_distinct? (lambda (expr)
	(match expr
		((symbol count_distinct) _expr) true
		((quote count_distinct) _expr) true
		(cons _head tail) (reduce tail (lambda (found item)
			(or found (prejoin_expr_contains_count_distinct? item))) false)
		_ false)))

(define prejoin_block_contains_count_distinct? (lambda (block)
	(reduce (merge (list
		(extract_assoc (qb_fields block) (lambda (_title expr) expr))
		(if (nil? (qb_having block)) '() (list (qb_having block)))
		(order_exprs (qb_order block))
		(extract_assoc (qb_hidden block) (lambda (_title expr) expr))))
		(lambda (found expr) (or found (prejoin_expr_contains_count_distinct? expr))) false)))

/* COUNT DISTINCT state cannot be maintained from a prejoin row whose lazily
computed non-key values are repaired after the downstream group cache. Keep
that aggregate on the direct joined-group path until prejoin dependency repair
can publish upstream values before invalidating downstream caches. */
(define physical_prejoin_supported? (lambda (block)
	(and (query_block? block)
		(and (empty_list? (qb_stages block))
			(and (> (count (qb_sources block)) 1)
				(and (prejoin_sources_supported? (qb_sources block))
					(and (not (prejoin_block_contains_count_distinct? block))
						(and (not (equal? (prejoin_join_condition block) true))
							(and (not (expr_contains_session_dependency? (prejoin_join_condition block)))
								(query_result_reusable_using_stages? (query_block_stage_lookup block) (prejoin_join_condition block)))))))))))

(define prejoin_query_exprs (lambda (block fields)
	(merge (list
		(extract_assoc fields (lambda (_title expr) expr))
		(list (coalesceNil (qb_where block) true))
		(qb_group block)
		(if (nil? (qb_having block)) '() (list (qb_having block)))
		(order_exprs (qb_order block))
		(source_join_exprs (qb_sources block))
		(extract_assoc (qb_hidden block) (lambda (_title expr) expr))))))

(define prejoin_columns_by_alias (lambda (block fields)
	(begin
		(define sources (qb_sources block))
		(define default_alias (qassoc_get (qb_facts block) (quote default_alias) (source_alias (car sources))))
		(define referenced (reduce (prejoin_query_exprs block fields) (lambda (columns expr)
			(collect_join_columns_acc sources default_alias nil expr columns)) '()))
		(reduce sources (lambda (columns src)
			(qassoc_set columns (source_alias src)
				(merge_unique (list
					(qassoc_get columns (source_alias src) '())
					(prejoin_primary_key_columns src)))))
			referenced))))

(define prejoin_source_for_expr (lambda (sources default_alias tblvar tbl_ignorecase col col_ignorecase)
	(if (nil? tblvar)
		(source_for_unqualified_column sources default_alias col col_ignorecase)
		(source_for_alias sources default_alias tblvar tbl_ignorecase))))

/* Prejoin replacement binds caller coordinates through the existing complete
producer projector. Expression-tail recursion skips the first domain key and
cannot rebind nested stage/catalog views. The projector preserves native input
declarations and quoted data, and freezes aggregate output identities first. */
(define prejoin_rewrite_expr (lambda (sources default_alias prejoin_alias expr)
	(begin
		(define project (scalar_query_probe_param_projector (lambda (expression)
			(match expression
				((symbol get_column) tblvar tbl_ignorecase col col_ignorecase)
				(begin
					(define src (prejoin_source_for_expr sources default_alias tblvar tbl_ignorecase col col_ignorecase))
					(if (nil? src) nil
						(list (quote get_column) prejoin_alias false
							(prejoin_column_name sources (source_alias src) (resolve_physical_column_name src col col_ignorecase)) false)))
				_ nil))))
		(project expr))))

(define prejoin_rewrite_fields (lambda (sources default_alias prejoin_alias fields)
	(map_assoc fields (lambda (_title expr)
		(prejoin_rewrite_expr sources default_alias prejoin_alias expr)))))

(define prejoin_where_join_term? (lambda (block term)
	(begin
		(define sources (qb_sources block))
		(define default_alias (qassoc_get (qb_facts block) (quote default_alias) (source_alias (car sources))))
		(> (count (join_hypergraph_expr_aliases default_alias (source_aliases sources) term)) 1))))

/* Inner-join predicates remain in the logical query-block through reordering.
The physical prejoin extracts only multi-source conjuncts; local WHERE filters
remain query-specific and are evaluated over the cached intermediate relation. */
(define prejoin_where_join_terms (lambda (block)
	(filter (split_and_terms (coalesceNil (qb_where block) true)) (lambda (term)
		(prejoin_where_join_term? block term)))))

(define prejoin_join_condition (lambda (block)
	(combine_where_terms (merge (list
		(source_join_exprs (qb_sources block))
		(prejoin_where_join_terms block))) true)))

(define prejoin_residual_condition (lambda (block)
	(combine_where_terms
		(filter (split_and_terms (coalesceNil (qb_where block) true)) (lambda (term)
			(not (prejoin_where_join_term? block term))))
		true)))

/* Version 4 isolates source-coherent runtime ownership from legacy helpers. */
(define prejoin_table_name (lambda (block default_alias)
	(begin
		(define sources (qb_sources block))
		(define canonical_alias "__prejoin")
		(define signature (list
			"physical-prejoin-v4"
			(map sources prejoin_source_table_key)
			(prejoin_rewrite_expr sources default_alias canonical_alias (prejoin_join_condition block))))
		(concat ".prejoin:" (stable_structural_hash signature true)))))

(define prejoin_primary_key_exprs (lambda (sources)
	(merge (map sources (lambda (src)
		(map (prejoin_primary_key_columns src) (lambda (col)
			(list (quote get_column) (source_alias src) false (source_storage_column_visible_name src col) false))))))))

(define prejoin_primary_key_names (lambda (sources)
	(merge (map sources (lambda (src)
		(map (prejoin_primary_key_columns src) (lambda (col)
			(prejoin_column_name sources (source_alias src) col))))))))

(define prejoin_create_columns (lambda (sources)
	(begin
		(define key_names (prejoin_primary_key_names sources))
		(cons (quote list)
			(cons (list (quote list) "unique" "rows" (cons (quote list) key_names))
				(merge (map sources (lambda (src)
					(map (prejoin_primary_key_columns src) (lambda (col)
						(list (quote list) "column" (prejoin_column_name sources (source_alias src) col)
							"any" (quoted_runtime_list '())
							(quoted_runtime_list (list "collate" (source_column_order_collation src col))))))))))))))

(define prejoin_sources_without_join_conditions (lambda (sources)
	(map sources (lambda (src) (source_with_join_expr src true)))))

(define prejoin_insert_expr (lambda (schema table_name column_names values)
	(list (quote insert)
		(list (quote table) schema false table_name false (quote tx))
		(cons (quote list) column_names)
		(list (quote list) (cons (quote list) values))
		(quoted_runtime_list '())
		(list (quote lambda) '() true)
		true nil (physical_query_tx_symbol))))

(define prejoin_initial_fill_plan (lambda (block table_name)
	(begin
		(define sources (qb_sources block))
		(define default_alias (qassoc_get (qb_facts block) (quote default_alias) (source_alias (car sources))))
		(define key_exprs (prejoin_primary_key_exprs sources))
		(define condition (prejoin_join_condition block))
		(define values (map key_exprs (lambda (expr)
			(lower_column_expr_for_join sources default_alias expr))))
		(list (quote populate_cache_table) (physical_query_tx_symbol)
			(list (quote table) (qb_schema block) false table_name false (physical_query_tx_symbol))
			(quoted_runtime_list (prejoin_primary_key_names sources))
			(list (quote lambda) (list (quote __prejoin_emit))
				(build_join_scan_sink
					(qb_schema block)
					(prejoin_sources_without_join_conditions sources)
					(join_optimizer_tree_project_predicates (query_block_join_plan block sources)
						(split_and_terms condition))
					default_alias
					(merge (list key_exprs (list condition)))
					condition
					(list (quote __prejoin_emit) (cons (quote list) values))
					'()))))))

(define prejoin_replace_trigger_expr (lambda (sources default_alias trigger_alias dict_symbol expr)
	(match expr
		((symbol get_column) tblvar tbl_ignorecase col col_ignorecase)
		(begin
			(define src (prejoin_source_for_expr sources default_alias tblvar tbl_ignorecase col col_ignorecase))
			(if (nil? src)
				expr
				(begin
					(define physical_col (resolve_physical_column_name src col col_ignorecase))
					(if (equal?? (source_alias src) trigger_alias)
						(list (quote get_assoc) dict_symbol physical_col)
						(list (quote get_column) (source_alias src) false
							(source_column_name src col col_ignorecase) false)))))
		((quote get_column) tblvar tbl_ignorecase col col_ignorecase)
		(prejoin_replace_trigger_expr sources default_alias trigger_alias dict_symbol
			(list (symbol "get_column") tblvar tbl_ignorecase col col_ignorecase))
		(cons head tail) (cons head (map tail (lambda (item)
			(prejoin_replace_trigger_expr sources default_alias trigger_alias dict_symbol item))))
		_ expr)))

(define prejoin_trigger_insert_plan (lambda (block table_name trigger_src dict_symbol)
	(begin
		(define sources (qb_sources block))
		(define trigger_alias (source_alias trigger_src))
		(define default_alias (qassoc_get (qb_facts block) (quote default_alias) (source_alias (car sources))))
		(define remaining (prejoin_sources_without_join_conditions
			(filter sources (lambda (src) (not (equal?? (source_alias src) trigger_alias))))))
		(define remaining_default (source_alias (car remaining)))
		(define condition (prejoin_replace_trigger_expr sources default_alias trigger_alias dict_symbol
			(prejoin_join_condition block)))
		(define key_exprs (map (prejoin_primary_key_exprs sources) (lambda (expr)
			(prejoin_replace_trigger_expr sources default_alias trigger_alias dict_symbol expr))))
		(define values (map key_exprs (lambda (expr)
			(lower_column_expr_for_join remaining remaining_default expr))))
		(build_join_scan_sink
			(qb_schema block)
			remaining
			(join_optimizer_tree_project_predicates
				(join_optimizer_tree_without_aliases (query_block_join_plan block sources) (list trigger_alias))
				(split_and_terms condition))
			remaining_default
			(merge (list key_exprs (list condition)))
			condition
			(prejoin_insert_expr (qb_schema block) table_name (prejoin_primary_key_names sources) values)
			'()))))

(define prejoin_trigger_delete_plan (lambda (block table_name trigger_src dict_symbol)
	(begin
		(define sources (qb_sources block))
		(define alias (source_alias trigger_src))
		(define key_cols (prejoin_primary_key_columns trigger_src))
		(define cache_cols (map key_cols (lambda (col) (prejoin_column_name sources alias col))))
		(define params (map cache_cols symbol))
		(define terms (map (produceN (count key_cols)) (lambda (i)
			(list (quote equal?) (nth params i) (list (quote get_assoc) dict_symbol (nth key_cols i))))))
		(compile_scan_plan (quote scan)
			(physical_query_tx_symbol)
			(list (quote table) (qb_schema block) false table_name false (quote tx))
			(cons (quote list) cache_cols)
			(list (quote lambda) params (combine_where_terms terms true))
			(quoted_runtime_list (list "$update"))
			(list (quote lambda) (list (quote __scan_acc) (symbol "$update"))
				(list (quote begin) (list (symbol "$update"))
					(list (quote +) (quote __scan_acc) 1)))
			0 (quote +) false))))

(define prejoin_deferred_trigger (lambda (body)
	(list (quote quote)
		(list (quote deferred_trigger)
			(list (quote lambda)
				(list (quote OLD) (quote NEW) (quote session) (physical_query_tx_symbol))
				/* Bind the persisted recipe before quoting it as data. Each callback
				resolves tables through its own native transaction argument. */
				(sql_queryplan_bind_tx_calls body))))))

(define prejoin_create_trigger_plan (lambda (src target name timing body) (list (quote createtrigger) (source_native_table_expr src (quote tx)) name timing "" "" (prejoin_deferred_trigger body) false target (physical_query_tx_symbol))))

(define prejoin_trigger_registration_plans (lambda (block table_name)
	(begin
		(define target (list (quote table) (qb_schema block) false table_name false (quote tx)))
		(merge (map (qb_sources block) (lambda (src)
			(begin
				(define prefix (concat ".prejoin:" table_name "|" (source_relation src) "|"))
				(define delete_body (prejoin_trigger_delete_plan block table_name src (quote OLD)))
				(define insert_body (prejoin_trigger_insert_plan block table_name src (quote NEW)))
				(list
					(prejoin_create_trigger_plan src target (concat prefix "after_delete") "after_delete" delete_body)
					(prejoin_create_trigger_plan src target (concat prefix "after_insert") "after_insert" insert_body)
					(prejoin_create_trigger_plan src target (concat prefix "after_update") "after_update"
						(list (quote !begin) delete_body insert_body))
					(prejoin_create_trigger_plan src target (concat prefix "after_drop_table") "after_drop_table"
						(list (quote droptable) (qb_schema block) table_name true (physical_query_tx_symbol)))
					(prejoin_create_trigger_plan src target (concat prefix "after_drop_column") "after_drop_column"
						(list (quote droptable) (qb_schema block) table_name true (physical_query_tx_symbol)))))))))))

(define prejoin_lookup_computed_column_plan (lambda (block table_name sources src col)
	(begin
		(define alias (source_alias src))
		(define key_cols (prejoin_primary_key_columns src))
		(define input_cols (map key_cols (lambda (key_col)
			(prejoin_column_name sources alias key_col))))
		(define filter_params (map key_cols (lambda (key_col) (symbol (concat alias "." key_col)))))
		(define filter_terms (map (produceN (count key_cols)) (lambda (i)
			(list (quote equal?) (nth filter_params i) (list (quote outer) 1 (symbol (nth input_cols i)))))))
		(define value_symbol (symbol (concat alias "." col)))
		(define reduce_expr (list (quote lambda) (list (quote _old) (quote new)) (quote new)))
		(define computor (list (quote lambda)
			(map input_cols symbol)
			(compile_scan_plan (quote scan)
				nil
				(source_table_expr src)
				(cons (quote list) key_cols)
				(list (quote lambda) filter_params (combine_where_terms filter_terms true))
				(quoted_runtime_list (list col))
				(list (quote lambda) (list (quote __scan_acc) value_symbol) value_symbol)
				nil reduce_expr false)))
		(list (quote createcolumn)
			(list (quote table) (qb_schema block) false table_name false (quote tx))
			(prejoin_column_name sources alias col)
			"any"
			(quoted_runtime_list '())
			(quoted_runtime_list (list "temp" true "runtime_only" true "collate" (source_column_order_collation src col)))
			(cons (quote list) input_cols)
			computor))))

(define prejoin_computed_column_plans (lambda (block fields table_name)
	(begin
		(define sources (qb_sources block))
		(define columns_by_alias (prejoin_columns_by_alias block fields))
		(merge (map sources (lambda (src)
			(begin
				(define key_cols (prejoin_primary_key_columns src))
				(define requested (qassoc_get columns_by_alias (source_alias src) '()))
				(map (filter requested (lambda (col) (not (contains? key_cols col)))) (lambda (col)
					(prejoin_lookup_computed_column_plan block table_name sources src col))))))))))

/* The optional immutable group stage is the existing common owner's
certificate over these original sources. Carry its complete keys through source
replacement; rediscovering only the raw GROUP BY on the synthetic carrier would
lose native PK and operator dependencies already proved before prejoining. */
(define prejoin_rewritten_block (lambda (block fields table_name group_stage)
	(begin
		(define sources (qb_sources block))
		(define default_alias (qassoc_get (qb_facts block) (quote default_alias) (source_alias (car sources))))
		(define alias table_name)
		(make_query_block
			(qb_schema block)
			(list (list alias (qb_schema block) table_name false true nil))
			(prejoin_rewrite_fields sources default_alias alias fields)
			(prejoin_rewrite_expr sources default_alias alias (prejoin_residual_condition block))
			(map (if (or (nil? group_stage) (empty_list? (qb_group block)))
				(qb_group block) (gs_keys group_stage))
				(lambda (expr) (prejoin_rewrite_expr sources default_alias alias expr)))
			(if (nil? (qb_having block)) nil (prejoin_rewrite_expr sources default_alias alias (qb_having block)))
			(map (qb_order block) (lambda (item) (match item
				(list expr dir) (list (prejoin_rewrite_expr sources default_alias alias expr) (canonical_order_relation dir (physical_expr_collation block expr)))
				_ (neumann_fail "build_queryplan" "malformed prejoin ORDER BY item"))))
			(qb_limit block)
			(qb_offset block)
			(prejoin_rewrite_fields sources default_alias alias (qb_hidden block))
			(list)
			(qassoc_set (qb_facts block) (quote default_alias) alias)))))

(define physical_prejoin_plan (lambda (block group_stage)
	(begin
		(if (not (physical_prejoin_supported? block))
			(neumann_fail "build_queryplan" "physical prejoin requires distinct inner base tables with primary keys")
			true)
		(define sources (qb_sources block))
		(define fields (expand_query_block_fields sources (qb_fields block) '()))
		(define default_alias (qassoc_get (qb_facts block) (quote default_alias) (source_alias (car sources))))
		(define table_name (prejoin_table_name block default_alias))
		(define table_expr (list (quote table) (qb_schema block) false table_name false (quote tx)))
		(define initialize (list (quote initialize_cache_table)
			(physical_query_tx_symbol)
			table_expr
			(cons (quote list) (map sources source_table_expr))
			(list (quote lambda) (list (physical_query_tx_symbol)) (cons (quote !begin) (prejoin_trigger_registration_plans block table_name)))
			(list (quote lambda) (list (physical_query_tx_symbol)) (prejoin_initial_fill_plan block table_name))
			(list (quote lambda) (list (physical_query_tx_symbol)) true) true))
		(define prepare_plan (list (quote !begin)
			(list (quote group_cache_create) (qb_schema block) table_name
				(prejoin_create_columns sources)
				(list (quote list) "engine" "cache" "runtime_only" true "oninit"
					(list (quote lambda) (list (physical_query_tx_symbol)) initialize))
				true (physical_query_tx_symbol))
			(cons (quote !begin) (prejoin_computed_column_plans block fields table_name))))
		(list prepare_plan (prejoin_rewritten_block block fields table_name group_stage)))))

(define prejoin_group_dependency_block (lambda (block)
	(begin
		(define sources (qb_sources block))
		(define fields (expand_query_block_fields sources (qb_fields block) '()))
		(define referenced (prejoin_columns_by_alias block fields))
		/* Primary-key dependents are constant within each existing group. Carry
		the requested values directly while retaining the same group cardinality. */
		(define dependencies (merge (map sources (lambda (src)
			(if (source_primary_key_grouped? block src)
				(map (qassoc_get referenced (source_alias src) '()) (lambda (col)
					(list (quote get_column) (source_alias src) false col false)))
				'())))))
		(if (empty_list? dependencies) block
			(make_query_block (qb_schema block) sources fields (qb_where block)
				(merge_unique (list (qb_group block) dependencies))
				(qb_having block) (qb_order block) (qb_limit block) (qb_offset block)
				(qb_hidden block) (qb_stages block) (qb_facts block))))))

(define prejoin_private_plan (lambda (block result_consumer)
	(begin
		(define fields (expand_query_block_fields (qb_sources block) (qb_fields block) '()))
		(define grouped (or (not (empty_list? (qb_group block)))
			(or (not (nil? (qb_having block))) (query_block_has_aggregates? block))))
		(define stage (if grouped (make_group_stage_for_query_block block '()) nil))
		(define order_items (coalesceNil (if grouped (gs_order stage) (qb_order block)) '()))
		(define projection (materialized_order_projection fields order_items 0 '()))
		(define materialized_fields (car projection))
		(define titles (extract_assoc materialized_fields (lambda (title _expr) title)))
		(define names (mapIndex titles (lambda (i _title) (concat "v" i))))
		(define params (map names symbol))
		(define columns (mapIndex (extract_assoc materialized_fields (lambda (_title expr) expr))
			(lambda (i expr) (list (quote list) (nth names i) "any" (physical_expr_collation block expr)))))
		(define unordered (if grouped
			(lower_direct_query_group_stage stage
				materialized_fields '() 0 -1 nil)
			(build_join_scan_rows (qb_schema block) (qb_sources block)
				(query_block_join_plan block (qb_sources block))
				(qassoc_get (qb_facts block) (quote default_alias) (source_alias (car (qb_sources block))))
				(extract_assoc materialized_fields (lambda (_title expr) expr))
				(coalesceNil (qb_where block) true) materialized_fields '() 0 -1 false
				(query_block_stage_catalog block) (qb_facts block) nil)))
		(define producer (list
			(list (quote lambda) (list (quote resultrow)) unordered)
			(list (quote lambda) (list (quote __prejoin_row))
				(list (quote __prejoin_emit) (cons (quote list) (map titles (lambda (title)
					(list (quote get_assoc) (quote __prejoin_row) title))))))))
		(list (quote with_materialized_table) (physical_query_tx_symbol) (qb_schema block)
			(cons (quote list) columns)
			(list (quote lambda) (list (quote __prejoin_emit)) producer)
			(list (quote lambda) (list (quote __prejoin_private_table))
				(compile_result_scan_plan result_consumer (list (quote scan_order) (physical_query_tx_symbol) (quote __prejoin_private_table)
					(quoted_runtime_list '()) (list (quote lambda) '() true)
					(quoted_runtime_list (map (cadr projection) (lambda (i) (nth names i))))
					(quoted_runtime_list (order_relations_default order_items))
					0 (coalesceNil (qb_offset block) 0) (coalesceNil (qb_limit block) -1)
					(quoted_runtime_list (slice names 0 (/ (count fields) 2)))
					(list (quote lambda) (cons (quote __scan_acc) (slice params 0 (/ (count fields) 2)))
						(list (quote resultrow) (cons (quote list)
							(merge (mapIndex (extract_assoc fields (lambda (title _expr) title))
								(lambda (i title) (list title (nth params i))))))))
					nil false)))))))

(define lower_query_block_through_prejoin (lambda (input_block group_stage result_consumer) (begin
	(define block (prejoin_group_dependency_block input_block))
	(define prejoin (physical_prejoin_plan block group_stage))
	(list 'if
		(list 'prepare_shared_cache (physical_query_tx_symbol)
			(list 'lambda '() (nth prejoin 0)))
		(lower_single_source_query_block (nth prejoin 1) result_consumer)
		(prejoin_private_plan block result_consumer)))))

(define direct_join_group_supported? (lambda (stage)
	(begin
		(define input (gs_input stage))
		(if (not (query_block? input))
			false
			(begin
				(define sources (qb_sources input))
				(define joined_operand (find sources (lambda (src)
					(or (query_block? (source_relation src)) (union_block? (source_relation src)))) nil))
				/* Complete logical operands have their own existing reducer. The
				native joined scan cannot consume them, so establish its declaration
				capability before asking that owner to construct any plan/spec. */
				(if (and (not (nil? joined_operand)) (empty_list? (gs_keys stage))
					(reduce (gs_aggregates stage) (lambda (valid ag)
						(and valid (bounded_scalar_aggregate? ag))) true)) true
					(not (and (>= (count sources) 2)
						(reduce sources (lambda (valid source)
							(and valid (source_is_base_table? source) (not (source_outer? source)))) true))) false
					(begin
						(define default_alias (qassoc_get (qb_facts input) (quote default_alias)
							(source_alias (car sources))))
						(define plan (query_block_join_plan input sources))
						(not (nil? (scan_join_order_spec sources plan default_alias
							(merge (list (gs_keys stage) (map (gs_aggregates stage) car)))
							(coalesceNil (qb_where input) true) '() 0 -1
							(query_block_stage_catalog input) (qb_facts input) true))))))))))

/* A cold prejoin must execute the same join, write its intermediate keys and
read them again for grouping. When fused joined reduction is supported it
therefore dominates cold materialization structurally. An already prepared
canonical prejoin remains the reusable warm-cache path. */

(define lower_cold_dominant_direct_join_group (lambda (block stage result_consumer)
	(begin
		(define default_alias (qassoc_get (qb_facts block) (quote default_alias)
			(source_alias (car (qb_sources block)))))
		(define prejoin_relation (prejoin_table_name block default_alias))
		(define direct_plan (lower_direct_query_group_stage stage
			(expand_query_block_fields (qb_sources block) (qb_fields block) '())
			(qb_order block) (qb_offset block) (qb_limit block) result_consumer))
		(define prejoin_plan (lower_query_block_through_prejoin block stage result_consumer))
		(list (quote if)
			(list (quote not)
				(list (quote try)
					(list (quote lambda) '()
						(list (quote show) (qb_schema block) prejoin_relation "constraints"))
					(list (quote lambda) (list (quote _missing_relation)) false)))
			direct_plan
			prejoin_plan))))

(define membership_probe_work_rows (lambda (facts condition fallback)
	(if (expr_contains_driver_membership? condition)
		(coalesceNil (qassoc_get facts (quote membership_driver_rows) nil) fallback)
		fallback)))

/* A scalar truth carrier is selected only for a complete positive WHERE
conjunct. Finding it here keeps the logical join tree untouched and lets the
consumer compare direct, keytable, and projected-RecSet costs exactly once.
COALESCE(..., FALSE) is the common SQL-3VL truth-filter wrapper; choosing one
conjunct of AND is safe because every surviving row must satisfy it. */
(define physical_scalar_truth_probe_term (lambda (expr)
	(match expr
		((symbol scalar_first_probe) stage requested_col)
		(list stage requested_col (list stage))
		((quote scalar_first_probe) stage requested_col)
		(list stage requested_col (list stage))
		((symbol scalar_first_probe) stage requested_col dependencies)
		(list stage requested_col dependencies)
		((quote scalar_first_probe) stage requested_col dependencies)
		(list stage requested_col dependencies)
		((symbol coalesceNil) inner false)
		(physical_scalar_truth_probe_term inner)
		((quote coalesceNil) inner false)
		(physical_scalar_truth_probe_term inner)
		((symbol optimize) inner)
		(physical_scalar_truth_probe_term inner)
		((quote optimize) inner)
		(physical_scalar_truth_probe_term inner)
		_ nil)))

(define physical_scalar_truth_probe (lambda (condition)
	(reduce (split_and_terms (coalesceNil condition true)) (lambda (found term)
		(if (not (nil? found)) found
			(physical_scalar_truth_probe_term term))) nil)))

(define physical_scalar_probe_matches? (lambda (probe stage requested_col)
	(and (equal? (gs_id (car probe)) (gs_id stage))
		(equal? (cadr probe) requested_col))))

(define rewrite_physical_scalar_probe_as_true (lambda (probe expr)
	(match expr
		((symbol scalar_first_probe) stage requested_col)
		(if (physical_scalar_probe_matches? probe stage requested_col) true expr)
		((quote scalar_first_probe) stage requested_col)
		(if (physical_scalar_probe_matches? probe stage requested_col) true expr)
		((symbol scalar_first_probe) stage requested_col _dependencies)
		(if (physical_scalar_probe_matches? probe stage requested_col) true expr)
		((quote scalar_first_probe) stage requested_col _dependencies)
		(if (physical_scalar_probe_matches? probe stage requested_col) true expr)
		(cons head tail) (cons head (map tail (lambda (item)
			(rewrite_physical_scalar_probe_as_true probe item))))
		_ expr)))

(define scalar_probe_bound_lookup_keys (lambda (driver_src condition lookup_keys)
	(reverse (nth (reduce lookup_keys (lambda (state key)
		(if (not (car state))
			state
			(begin
				(define col (direct_column_name_for_alias driver_src key))
				(if (nil? col)
					(if (expr_contains_column_ref? key)
						(list false '())
						(list true (cons key (cadr state))))
					(begin
						(define binding (source_column_equality_binding driver_src col condition))
						(if (car binding)
							(list true (cons (cadr binding) (cadr state)))
							(list false '())))))))
		(list true '())) 1))))

(define scalar_probe_stage_with_bound_lookup_keys (lambda (driver_src condition stage)
	(begin
		(define lookup_keys (qassoc_get (gs_facts stage) (quote lookup-keys) '()))
		(define bound_keys (scalar_probe_bound_lookup_keys driver_src condition lookup_keys))
		(if (or (empty_list? lookup_keys) (not (equal? (count bound_keys) (count lookup_keys))))
			nil
			(group_stage_with_facts stage
				(qassoc_set
					(qassoc_set (gs_facts stage) (quote lookup-keys) bound_keys)
					(quote segment_invariant_scalar_probe) true))))))

(define rewrite_physical_scalar_probe_stage (lambda (probe replacement expr)
	(match expr
		((symbol scalar_first_probe) stage requested_col)
		(if (physical_scalar_probe_matches? probe stage requested_col)
			(list (quote scalar_first_probe) replacement requested_col)
			expr)
		((quote scalar_first_probe) stage requested_col)
		(rewrite_physical_scalar_probe_stage probe replacement
			(list (symbol "scalar_first_probe") stage requested_col))
		((symbol scalar_first_probe) stage requested_col dependencies)
		(if (physical_scalar_probe_matches? probe stage requested_col)
			(list (quote scalar_first_probe) replacement requested_col
				(map dependencies (lambda (dependency)
					(if (and (group_stage? dependency) (equal? (gs_id dependency) (gs_id stage)))
						replacement dependency))))
			expr)
		((quote scalar_first_probe) stage requested_col dependencies)
		(rewrite_physical_scalar_probe_stage probe replacement
			(list (symbol "scalar_first_probe") stage requested_col dependencies))
		(cons head tail) (cons head (map tail (lambda (item)
			(rewrite_physical_scalar_probe_stage probe replacement item))))
		_ expr)))

(define physical_scalar_truth_plan_carrier (lambda (plan)
	(if (nil? plan) nil (nth plan 1))))

(define physical_scalar_truth_plan_probe (lambda (plan)
	(if (or (nil? plan) (nil? (physical_scalar_truth_plan_carrier plan))) nil (nth plan 2))))

(define rewrite_physical_scalar_truth_plan (lambda (plan expr)
	(if (nil? plan)
		expr
		(if (not (nil? (physical_scalar_truth_plan_carrier plan)))
			(rewrite_physical_scalar_probe_as_true (nth plan 2) expr)
			(rewrite_physical_scalar_probe_stage (nth plan 2) (nth plan 3) expr)))))

/* Return (driver-alias carrier-expression original-probe selected-stage).
The carrier is non-nil only for the projected RecSet alternative. When every
correlation key is fixed by a source-local equality, selected-stage instead
records the semantic proof that its value is constant for the whole base-index
segment even though the logical expression remains correlated.

That proof is an immediate dominance decision: evaluating and caching the one
scalar cannot require more driver work than projecting a full carrier. Do not
extend this branch with estimated-selectivity or row-count thresholds. Whenever
either alternative can win for different data, feed both costs into the normal
physical decision and preserve its runtime recompile gate. */
(define physical_scalar_truth_plan (lambda (sources driver_src default_alias condition probe_work_rows carrier_work_rows stages planning_session)
	(begin
		/* A raw-table truth carrier would filter the window population, and
		its rewrite would erase the predicate before the ranked leaf. Keep the
		real scalar expression in that consumer's post-rank continuation. */
		(define probe (if (nil? (row_number_stage_for_source stages driver_src
			(combine_where (source_join_expr driver_src) condition)))
			(physical_scalar_truth_probe condition) nil))
		(if (nil? probe)
			nil
			(begin
				(define raw_stage (car probe))
				(define requested_col (cadr probe))
				(define dependencies (nth probe 2))
				(define bounded_direct_context (and
					(number? (planner_literal_value probe_work_rows planning_session))
					(and (number? (planner_literal_value carrier_work_rows planning_session))
						(< (planner_literal_value probe_work_rows planning_session)
							(planner_literal_value carrier_work_rows planning_session)))))
				(define bound_stage (if bounded_direct_context
					(scalar_probe_stage_with_bound_lookup_keys driver_src condition raw_stage)
					nil))
				(define stage (coalesceNil bound_stage raw_stage))
				(define src (gs_input stage))
				(define raw_lookup_keys (qassoc_get (gs_facts raw_stage) (quote lookup-keys) '()))
				(define lookup_keys (qassoc_get (gs_facts stage) (quote lookup-keys) '()))
				(define keys (if (empty_list? lookup_keys) '() (gs_keys stage)))
				(define carrier_src (scalar_first_probe_carrier_source src))
				(define key_index (if (or (nil? carrier_src)
					(not (equal? (count keys) (count raw_lookup_keys))))
					nil
					(scalar_first_probe_row_key_index raw_stage carrier_src keys)))
				(define target_col (if (nil? key_index) nil
					(direct_column_name_for_alias driver_src (nth raw_lookup_keys key_index))))
				(define probe_stages (stage_catalog_with_nested
					(merge_stage_catalogs (list stages dependencies
						(qassoc_get (gs_facts raw_stage) (quote probe_catalog) '())
						(list raw_stage)))))
				/* LIMIT bounds returned rows, not necessarily rejected candidates. Only a
				segment-constant probe is guaranteed to execute once. A row-varying ACL may
				inspect the complete segment before filling the window, so retain the full
				carrier workload for that comparison. */
				(define effective_probe_work_rows (if (nil? bound_stage)
					(if bounded_direct_context carrier_work_rows probe_work_rows)
					1))
				(define operator (if (nil? target_col) (quote unsupported)
					(scalar_first_probe_physical_operator
						probe_stages
						(stage_dependency_graph probe_stages)
						raw_stage src keys effective_probe_work_rows carrier_work_rows requested_col (quote truth) true planning_session)))
				(if (and (not (equal? operator (quote recset))) (nil? bound_stage))
					nil
					(list
						(source_alias driver_src)
						(if (equal? operator (quote recset))
							(lower_projected_recset_scalar_first_probe_expr
								probe_stages raw_stage requested_col driver_src target_col true planning_session)
							nil)
						probe
						(if (equal? operator (quote recset)) raw_stage stage))))))))

(define build_join_scan_rows (lambda (schema sources plan default_alias needed_exprs final_condition fields order_items offset_value limit_value limit_brakes stages facts result_consumer)
	(begin
		(define driver_source (join_optimizer_source_by_alias sources
			(join_optimizer_tree_first_alias plan)))
		(define filter_probe_work_rows (membership_probe_work_rows facts final_condition
			(planner_row_count_after_selectivity
				driver_source sources default_alias final_condition nil (planner_context_session facts))))
		/* A native ordered LIMIT bounds every consumer inside the driver scan,
		including rejecting scalar probes. Cost that continuation by the rows the
		window requests, just as join_ordered_streaming_limit_plan does. Plans whose
		ORDER cannot brake retain the complete filtered workload. */
		(define bounded_probe_work_rows (if limit_brakes
			(coalesceNil (probe_limit_work_rows limit_value
				(planner_context_session facts)) filter_probe_work_rows)
			filter_probe_work_rows))
		/* Membership is an AND-carrier alternative, not merely a predicate leaf.
		When present at the driver, its physical choice must establish the rows
		seen by an expensive scalar/EXISTS conjunct before that conjunct chooses
		between probes and a complete RecSet. The leaf owns that second choice. */
		(define defer_scalar_carrier
			(not (nil? (driver_membership_for_source driver_source final_condition))))
		(define scalar_plan (if defer_scalar_carrier nil
			(physical_scalar_truth_plan
				sources driver_source default_alias final_condition
				bounded_probe_work_rows filter_probe_work_rows stages
				(planner_context_session facts))))
		(define effective_condition (rewrite_physical_scalar_truth_plan scalar_plan final_condition))
		(define effective_fields (rewrite_physical_scalar_truth_plan scalar_plan fields))
		(define unbundled_needed_exprs (rewrite_physical_scalar_truth_plan scalar_plan needed_exprs))
		(define projection_probe_work_rows (if (query_limit_active? offset_value limit_value)
			(coalesceNil (probe_limit_work_rows limit_value
				(planner_context_session facts)) 0)
			(if (probe_context_unique_point? sources default_alias effective_condition)
				1
				filter_probe_work_rows)))
		(define projection_bundle (physical_scalar_projection_bundle
			sources default_alias effective_fields))
		/* The selected bundle executes inside this row callback. Preserve its
		original probe dependencies before the join recipe binds scan columns. */
		(define effective_needed_exprs (if (nil? projection_bundle) unbundled_needed_exprs
			(merge_unique (list unbundled_needed_exprs
				(extract_assoc effective_fields (lambda (_title expr) expr))))))
		(define bundled_fields (if (nil? projection_bundle)
			effective_fields
			(nth projection_bundle 1)))
		(define raw_row_expr (list (quote resultrow)
			(cons (quote list) (lower_join_result_fields
				sources default_alias bundled_fields projection_probe_work_rows))))
		(define row_expr (if (nil? projection_bundle)
			raw_row_expr
			(list
				(list (quote lambda) (list (nth projection_bundle 0)) raw_row_expr)
				(nth projection_bundle 2))))
		(if (nil? result_consumer)
			(build_join_scan_pipeline_using_recipe
				schema sources plan default_alias effective_needed_exprs effective_condition row_expr
				order_items offset_value limit_value true bounded_probe_work_rows nil stages scalar_plan facts)
			(list 'car (build_join_scan_reduce_using_recipe
				schema sources plan default_alias effective_needed_exprs effective_condition (list 'list row_expr)
				order_items offset_value limit_value true bounded_probe_work_rows nil stages
				(result_consumer_join_reducer result_consumer false) (result_consumer_join_neutral result_consumer)
				(result_consumer_join_reducer result_consumer true) scalar_plan facts))))))

(define projection_expr_position (lambda (fields target index)
	(match fields
		(cons _title (cons expr rest))
		(if (equal?? expr target) index (projection_expr_position rest target (+ index 1)))
		_ nil)
))

(define materialized_visible_row (lambda (row width)
	(slice row 0 width)
))

(define materialized_order_projection (lambda (fields order_items index positions)
	(match order_items
		(cons item rest)
		(match item '(expr _dir)
			(begin
				(define existing (projection_expr_position fields expr 0))
				(if (nil? existing)
					(materialized_order_projection
						(append fields (concat "__materialized_order_" index) expr)
						rest (+ index 1) (append positions (/ (count fields) 2)))
					(materialized_order_projection fields rest (+ index 1)
						(append positions existing))))
			(error "malformed ORDER BY item"))
		_ (list fields positions))
))

(define lower_materialized_join_order (lambda (schema sources plan default_alias needed_exprs
	final_condition fields order_items offset_value limit_value stages facts result_consumer)
	(lower_completed_order_window schema sources fields order_items offset_value limit_value facts result_consumer
		(lambda (materialized_fields bounded)
			(begin
				(define driver (join_optimizer_source_by_alias sources (join_optimizer_tree_first_alias plan)))
				/* Leading driver keys improve Top-K admission order, but never justify
				braking: complete joined tuples, including tied prefixes, own the window. */
				(define prefix (if bounded (car (split_order_items_for_join_driver
					sources default_alias driver order_items stages final_condition '())) '()))
				(build_join_scan_rows schema sources plan default_alias needed_exprs
					final_condition materialized_fields prefix 0 -1 false stages facts nil)
	)))
))

/* Scratch tuples for a completed join or set have no schema identity.
Keep positional values private to the sort, including hidden fields and
duplicate titles. The consumer retains the resolved SQL comparison. */
(define materialize_order_input (lambda (schema names emit row target unordered sorted result_consumer)
	(begin
		(define collect (list 'lambda (list row)
			(list emit (cons 'list (mapIndex names (lambda (i _column)
				(list 'nth row (+ (* 2 i) 1))))))))
		(list 'with_materialized_table (physical_query_tx_symbol) schema
			(cons 'list (map names (lambda (column) (list 'list column "any" ""))))
			(list 'lambda (list emit) (list (list 'lambda (list 'resultrow) unordered) collect))
			(list 'lambda (list target) (if (nil? result_consumer) (list 'begin sorted nil) sorted))))))

/* A completed producer owns its full input before consumer ordering and
pagination. Only the producer knows whether a driver prefix is useful. */
(define lower_completed_order_window (lambda (schema sources fields order_items offset_value limit_value facts result_consumer producer_plan)
	(begin
		(define projection (materialized_order_projection fields order_items 0 '()))
		(define materialized_fields (nth projection 0))
		(define order_positions (nth projection 1))
		/* Scratch columns carry values, not their original SQL declarations.
		Resolve implicit directions against the complete joined source scope
		before those declarations are replaced by materialized positions. */
		(define order_relations (map order_items (lambda (item)
			(match item
				'(expr dir) (if (or (equal? dir <) (equal? dir >))
					(canonical_order_relation dir (sql_collation_name (sql_bound_expr_info sources expr)))
					dir)
				_ (neumann_fail "build_queryplan" "malformed ORDER BY item")))))
		(define visible_width (count fields))
		(define compiled_limit (planner_literal_value limit_value (planner_context_session facts)))
		(define bounded (and (number? compiled_limit) (>= compiled_limit 0)))
		(define unordered (producer_plan materialized_fields bounded))
		(define names (map (produceN (intdiv (count materialized_fields) 2))
			(lambda (i) (concat "v" i))))
		/* These are lexical bindings, not semantic or scratch-resource identities.
		Reserve them against the emitted producer and caller expressions without
		serializing their actual runtime captures or quoted data. */
		(define symbols (queryplan_code_symbols (list unordered fields order_items
			order_relations offset_value limit_value result_consumer)))
		(define parameters (reverse (cadr (reduce (produceN (+ 3 (count names)))
			(lambda (state _ordinal) (begin
				(define parameter (queryplan_callable_parameter (car state) 0))
				(list (cons parameter (car state)) (cons parameter (cadr state)))))
			(list symbols '())))))
		(define emit (nth parameters 0))
		(define row (nth parameters 1))
		(define target (nth parameters 2))
		(define params (mapIndex names (lambda (index _column) (nth parameters (+ 3 index)))))
		(define sorted (compile_result_scan_plan result_consumer (list 'scan_order (physical_query_tx_symbol) target
			(quoted_runtime_list '()) (list 'lambda '() true)
			(quoted_runtime_list (map order_positions (lambda (position) (nth names position))))
			(cons 'list order_relations) 0
			(coalesceNil offset_value 0) (coalesceNil limit_value -1)
			(quoted_runtime_list names)
			(list 'lambda (cons '__scan_acc params)
				(list 'resultrow (cons 'list (merge (map (produceN (intdiv visible_width 2))
					(lambda (i) (list (nth fields (* 2 i)) (nth params i)))))))) nil false)))
		(define finite_window
			(list (quote stream_window_reduce) (coalesceNil offset_value 0) (coalesceNil limit_value -1)
				(list 'lambda (list '_acc row)
					(if (nil? result_consumer)
						(list 'begin (list 'resultrow (list 'materialized_visible_row row visible_width)) '_acc)
						(result_consumer_fold result_consumer '_acc
							(list 'resultrow (list 'materialized_visible_row row visible_width)))))
				(result_consumer_initial result_consumer)
				(list (quote lambda) (list emit)
					(list (quote begin)
						(list (quote set) (quote resultrow) emit) unordered))
				(list (quote lambda) (list (quote __union_left) (quote __union_right))
					(union_materialized_compare_body order_positions order_relations))))
		/* Reading the compile binding records a parameter guard; another LIMIT
		regime recompiles rather than retaining an incompatible finite window. */
		(if (nil? unordered) nil (if bounded finite_window
			(materialize_order_input schema names emit row target unordered sorted result_consumer))))
))

(define lower_zero_source_query_block_as_dataset_reduce (lambda (block fields row_mapper reduce_expr neutral_expr lower_expression)
	(begin
		(define field_exprs (extract_assoc fields (lambda (_title expr)
			(lower_expression expr))))
		(define row_expr (cons row_mapper field_exprs))
		(define condition (lower_expression (coalesceNil (qb_where block) true)))
		(define offset_value (coalesceNil (qb_offset block) 0))
		(define limit_value (coalesceNil (qb_limit block) -1))
		(list (quote if)
			(list (quote and)
				condition
				(list (quote and)
					(list (quote equal?) offset_value 0)
					(list (quote not) (list (quote equal?) limit_value 0))))
			(list reduce_expr neutral_expr row_expr)
			neutral_expr))))

/* A completed relation owns its GROUP/HAVING/order/window before its caller
maps a row. The existing native stream reducer bridges that final callback to
one bounded accumulator; this does not retain an intermediate SQL row bag. */
(define lower_completed_rows_as_dataset_reduce (lambda (producer fields row_mapper reduce_expr neutral_expr) (begin
	(define symbols (queryplan_code_symbols (list producer row_mapper reduce_expr neutral_expr)))
	(define accumulator (queryplan_callable_parameter symbols 0))
	(define row (queryplan_callable_parameter (cons accumulator symbols) 0))
	(define emit (queryplan_callable_parameter (append symbols accumulator row) 0))
	(define mapped (cons row_mapper (map (produceN (intdiv (count fields) 2))
		(lambda (index) (list 'nth row (+ (* index 2) 1))))))
	(list 'stream_window_reduce 0 -1
		(list 'lambda (list accumulator row) (list reduce_expr accumulator mapped))
		neutral_expr
		(list 'lambda (list emit) (list (list 'lambda (list 'resultrow) producer) emit))
		nil))))

(define lower_query_block_as_dataset_reduce (lambda (block fields row_mapper reduce_expr neutral_expr shard_reduce_expr)
	(if (grouped_derived_relation? block)
		(begin
			/* The complete grouped owner also owns its nested preparations.
			Do not prepare its row input again at the enclosing join leaf. */
			(define completed (make_query_block (qb_schema block) (qb_sources block) fields
				(qb_where block) (qb_group block) (qb_having block) (qb_order block)
				(qb_limit block) (qb_offset block) (qb_hidden block) (qb_stages block) (qb_facts block)))
			(lower_completed_rows_as_dataset_reduce
				(lower_query_block_with_stages completed nil) fields row_mapper reduce_expr neutral_expr))
		(lower_ungrouped_query_block_as_dataset_reduce
			block fields row_mapper reduce_expr neutral_expr shard_reduce_expr))))

(define lower_ungrouped_query_block_as_dataset_reduce (lambda (block fields row_mapper reduce_expr neutral_expr shard_reduce_expr)
	(begin
		(define sources (qb_sources block))
		(if (empty_list? sources)
			(lower_zero_source_query_block_as_dataset_reduce
				block fields row_mapper reduce_expr neutral_expr lower_scalar_marker_expr)
			(begin
				(define first_alias (source_alias (car sources)))
				(define scan_sources sources)
				(define scan_plan (query_block_join_plan block scan_sources))
				(define driver_source (join_optimizer_source_by_alias scan_sources
					(join_optimizer_tree_first_alias scan_plan)))
				(define final_condition (coalesceNil (qb_where block) true))
				(define order_items (coalesceNil (qb_order block) '()))
				(define direct_order (order_items_supported_by_join_driver?
					scan_sources first_alias driver_source order_items
					(query_block_stage_catalog block) final_condition))
				(define ordered_sources (join_optimizer_sources_for_order scan_sources
					(join_optimizer_tree_aliases scan_plan)))
				(define direct_order_safe (and direct_order
					(not (ordered_join_limit_requires_complete_rows?
						ordered_sources first_alias final_condition (qb_offset block) (qb_limit block)
						(query_block_stage_catalog block) (planner_context_session (qb_facts block))))))
				(define hierarchical_order (order_items_follow_join_tree?
					ordered_sources first_alias order_items (query_block_stage_catalog block) final_condition))
				(define field_exprs (extract_assoc fields (lambda (_title expr) expr)))
				(define needed_exprs (merge (list
					field_exprs
					(list final_condition)
					(order_exprs order_items)
					(source_join_exprs scan_sources))))
				/* Dataset fields are mapped only after the native window accepts a row.
				Propagate that bound so nested scalar probes can compare direct work with
				the cost of preparing their complete dependent carriers. An unlimited
				reduce (e.g. a bare COUNT(*)) has no LIMIT window and no unique point
				lookup to bound it, but its call count is still knowable: the driving
				source's own row count, scaled by the residual condition's selectivity. */
				(define unbounded_probe_work_rows (membership_probe_work_rows (qb_facts block) final_condition
					(planner_row_count_after_selectivity
						driver_source scan_sources first_alias final_condition nil (planner_context_session (qb_facts block)))))
				(define projection_probe_work_rows (if (query_limit_active? (qb_offset block) (qb_limit block))
					(coalesceNil (probe_limit_work_rows (qb_limit block)
						(planner_context_session (qb_facts block))) 0)
					(if (probe_context_unique_point? scan_sources first_alias final_condition) 1
						unbounded_probe_work_rows)))
				(define scalar_carrier_probe_work_rows (if direct_order_safe
					projection_probe_work_rows
					unbounded_probe_work_rows))
				(define direct_window_safe (or direct_order_safe
					(and hierarchical_order
						(driver_limit_cannot_brake?
							ordered_sources first_alias final_condition
							(qb_offset block) (qb_limit block) (query_block_stage_catalog block)
							(planner_context_session (qb_facts block))))))
				(define partition_columns
					(qassoc_get (qb_facts block) (quote limit_partition_columns) 0))
				(define joined_limit_semantic
					(qassoc_get (qb_facts block) (quote joined_limit_semantic) false))
				/* A dataset mapper may execute its enclosing join continuation.
				Window only the field tuple; invoke that mapper after acceptance.
				Direct native/unbounded reducers retain their existing protocol. */
				(define window_reduce_expr (if (and direct_window_safe
					(not (or joined_limit_semantic (> partition_columns 0)))) nil
					(begin
						(define symbols (queryplan_code_symbols (list row_mapper reduce_expr)))
						(define acc (queryplan_callable_parameter symbols 0))
						(define row (queryplan_callable_parameter (cons acc symbols) 0))
						(list 'lambda (list acc row)
							(list reduce_expr acc (list 'apply row_mapper row))))))
				/* The same completed-row order owner serves a dataset consumer.
				Its native sort/Top-K applies the SQL window before the mapper;
				this outer fold owns one bounded accumulator, never stored rows. */
				(define complete_order_reduce (lambda ()
					(lower_completed_rows_as_dataset_reduce
						(lower_materialized_join_order (qb_schema block)
							scan_sources scan_plan first_alias needed_exprs final_condition fields
							order_items (qb_offset block) (qb_limit block)
							(query_block_stage_catalog block) (qb_facts block) nil)
						fields row_mapper reduce_expr neutral_expr)))
				(if direct_window_safe
					(begin
						(define scalar_plan (physical_scalar_truth_plan
							scan_sources driver_source first_alias final_condition
							scalar_carrier_probe_work_rows unbounded_probe_work_rows
							(query_block_stage_catalog block)
							(planner_context_session (qb_facts block))))
						(define effective_condition (rewrite_physical_scalar_truth_plan scalar_plan final_condition))
						(define effective_field_exprs (rewrite_physical_scalar_truth_plan scalar_plan field_exprs))
						(define effective_needed_exprs (rewrite_physical_scalar_truth_plan scalar_plan needed_exprs))
						(define row_expr (cons row_mapper (map effective_field_exprs (lambda (expr)
							(lower_column_expr_for_join_in_context
								scan_sources first_alias expr projection_probe_work_rows)))))
						(define nested_reduce_plan (build_join_scan_reduce_using_recipe
							(qb_schema block)
							scan_sources
							scan_plan
							first_alias
							effective_needed_exprs
							effective_condition
							row_expr
							order_items
							(coalesceNil (qb_offset block) 0)
							(coalesceNil (qb_limit block) -1)
							true projection_probe_work_rows nil (query_block_stage_catalog block)
							reduce_expr neutral_expr shard_reduce_expr scalar_plan (qb_facts block)))
						(if (or joined_limit_semantic (> partition_columns 0))
							(join_partitioned_order_reduce_plan
								scan_sources scan_plan first_alias effective_field_exprs
								effective_condition order_items (qb_offset block) (qb_limit block)
								(query_block_stage_catalog block) (qb_facts block)
								(lambda (_probe_work_rows _scalar_probe) (cons 'list (cdr row_expr)))
								window_reduce_expr neutral_expr
								(if (> partition_columns 0) nil (lambda () nested_reduce_plan)))
							(begin
								(if (and (empty_list? order_items)
									(and (equal? (coalesceNil (qb_offset block) 0) 0)
										(equal? (coalesceNil (qb_limit block) -1) -1)))
									(join_unordered_reduce_plan
										scan_sources scan_plan first_alias effective_field_exprs
										effective_condition (qb_stages block) (query_block_stage_catalog block) (qb_facts block)
										(lambda (_probe_work_rows _scalar_probe) row_expr)
										reduce_expr neutral_expr shard_reduce_expr nested_reduce_plan)
									nested_reduce_plan))))
					(if (qassoc_get (qb_facts block) (quote joined_limit_semantic) false)
						(join_partitioned_order_reduce_plan
							scan_sources scan_plan first_alias field_exprs final_condition
							order_items (qb_offset block) (qb_limit block)
							(query_block_stage_catalog block) (qb_facts block)
							(lambda (probe_work_rows _scalar_probe)
								(cons 'list (map field_exprs (lambda (expr)
									(lower_column_expr_for_join_in_context
										scan_sources first_alias expr probe_work_rows)))))
							window_reduce_expr neutral_expr
							(lambda ()
								(if hierarchical_order
									(join_ordered_streaming_limit_plan
										(qb_schema block) scan_sources scan_plan first_alias field_exprs needed_exprs final_condition
										order_items (qb_offset block) (qb_limit block) (query_block_stage_catalog block)
										(qb_facts block)
										(lambda (probe_work_rows scalar_probe)
											(cons 'list (map (if (nil? scalar_probe) field_exprs
												(rewrite_physical_scalar_probe_as_true scalar_probe field_exprs)) (lambda (expr)
													(lower_column_expr_for_join_in_context
														scan_sources first_alias expr probe_work_rows)))))
										window_reduce_expr neutral_expr)
									(complete_order_reduce))))
						(if hierarchical_order
							(join_ordered_streaming_limit_plan
								(qb_schema block) scan_sources scan_plan first_alias field_exprs needed_exprs final_condition
								order_items (qb_offset block) (qb_limit block) (query_block_stage_catalog block)
								(qb_facts block)
								(lambda (probe_work_rows scalar_probe)
									(cons 'list (map (if (nil? scalar_probe) field_exprs
										(rewrite_physical_scalar_probe_as_true scalar_probe field_exprs)) (lambda (expr)
											(lower_column_expr_for_join_in_context
												scan_sources first_alias expr probe_work_rows)))))
								window_reduce_expr neutral_expr)
							(complete_order_reduce)))))))))
(define scalar_order_lookup_input_keys (lambda (stage)
	(begin
		(define repr (qassoc_get (gs_facts stage) (quote btw2025_repr) '()))
		(if (equal? (count repr) (count (gs_keys stage)))
			(map repr (lambda (pair)
				(match pair
					'(_outer local) local
					_ nil)))
			'()))))

(define scalar_order_lookup_stage? (lambda (stage requested_col)
	(if (or (nil? requested_col)
		(or (not (group_stage? stage))
			(not (scalar_value_stage? stage))))
		false
		(begin
			(define ag (scalar_first_probe_aggregate stage requested_col))
			(define parts (if (nil? ag) nil (scalar_first_probe_parts ag)))
			(define input_rows (planner_stage_input_rows (gs_input stage)))
			(define local_keys (scalar_order_lookup_input_keys stage))
			(define input_keys (if (not (source_is_base_table? (gs_input stage)))
				false
				(reduce local_keys (lambda (local key)
					(and local (equal? (expr_source_alias key) (source_alias (gs_input stage))))) true)))
			(and (not (nil? input_rows))
				(and (>= input_rows 1000)
					(and (source_is_base_table? (gs_input stage))
						(and input_keys
							(and (equal? (count local_keys) 1)
								(and (not (nil? parts))
									(and (empty_list? (nth parts 1)) (equal? (nth parts 3) 0))))))))))))

(define scalar_order_lookup_marker (lambda (expr found)
	(if (not (nil? found))
		found
		(match expr
			((symbol scalar_first_probe) stage requested_col)
			(if (scalar_order_lookup_stage? stage requested_col) (list nil stage requested_col) nil)
			((quote scalar_first_probe) stage requested_col)
			(if (scalar_order_lookup_stage? stage requested_col) (list nil stage requested_col) nil)
			((symbol scalar_first_probe) stage requested_col _stages)
			(if (scalar_order_lookup_stage? stage requested_col) (list nil stage requested_col) nil)
			((quote scalar_first_probe) stage requested_col _stages)
			(if (scalar_order_lookup_stage? stage requested_col) (list nil stage requested_col) nil)
			(cons _head tail) (reduce tail (lambda (nested item)
				(scalar_order_lookup_marker item nested)) nil)
			_ nil))))

(define scalar_order_lookup_source (lambda (stages sources default_alias order_items)
	(begin
		(define order_columns (join_column_recipe sources default_alias (order_exprs order_items)))
		(define source_lookup (reduce sources (lambda (found src)
			(if (not (nil? found))
				found
				(begin
					(define stage (if (stage_output_relation? (source_relation src))
						(stage_for_output_relation stages (source_relation src))
						(stage_for_group_cache_source stages src)))
					(define requested_cols (qassoc_get order_columns (source_alias src) '()))
					(define requested_col (if (empty_list? requested_cols) nil (car requested_cols)))
					(if (and (scalar_order_lookup_stage? stage requested_col)
						(stage_lookup_keys_resolve_in_sources? stage sources default_alias))
						(list src stage requested_col)
						nil))))
			nil))
		(if (not (nil? source_lookup))
			source_lookup
			(scalar_order_lookup_marker (order_exprs order_items) nil)))))

(define lower_multi_source_query_block (lambda (block result_consumer)
	(begin
		(define fields (expand_query_block_fields (qb_sources block) (qb_fields block) '()))
		(define grouped_block (expand_grouped_query_block block))
		(if (or (not (empty_list? (qb_group block))) (or (not (nil? (qb_having block))) (query_block_has_aggregates? block)))
			(begin
				(define group_stage (physical_group_for_block grouped_block (make_group_stage_for_query_block grouped_block '())))
				(define direct_supported (and
					(empty_list? (coalesceNil (qb_order grouped_block) '()))
					(direct_join_group_supported? group_stage)))
				(if direct_supported
					(if (physical_prejoin_supported? grouped_block)
						(lower_cold_dominant_direct_join_group grouped_block group_stage result_consumer)
						(lower_direct_query_group_stage group_stage
							(expand_query_block_fields (qb_sources grouped_block) (qb_fields grouped_block) '())
							(qb_order grouped_block) (qb_offset grouped_block) (qb_limit grouped_block) result_consumer))
					(if (physical_prejoin_supported? grouped_block)
						(lower_query_block_through_prejoin grouped_block group_stage result_consumer)
						(lower_group_stage group_stage result_consumer))))
			(begin
				(define sources (qb_sources block))
				(define first_alias (qassoc_get (qb_facts block) (quote default_alias) (source_alias (car sources))))
				(define final_condition (coalesceNil (qb_where block) true))
				(define stage_catalog (query_block_stage_catalog block))
				(define scan_sources sources)
				(define scan_plan (query_block_join_plan block scan_sources))
				(define driver_alias (join_optimizer_tree_first_alias scan_plan))
				(define driver_source (join_optimizer_source_by_alias scan_sources driver_alias))
				(define ordered_sources (join_optimizer_sources_for_order scan_sources
					(join_optimizer_tree_aliases scan_plan)))
				(define order_items (coalesceNil (qb_order block) '()))
				/* Some frontends know that equal prefixes from independently
				generated relations must be globally merged. Keep this as a generic
				logical fact so they can request the common materialized ORDER path
				without changing SQL's established streaming-plan selection. */
				(define global_order_required
					(qassoc_get (qb_facts block) (quote global_order_required) false))
				(define direct_order
					(order_items_supported_by_join_driver?
						scan_sources first_alias driver_source order_items stage_catalog final_condition))
				(define direct_order_safe (and (not global_order_required) direct_order
					(not (ordered_join_limit_requires_complete_rows? ordered_sources first_alias final_condition
						(qb_offset block) (qb_limit block) stage_catalog
						(planner_context_session (qb_facts block))))))
				(define hierarchical_order (and (not global_order_required)
					(order_items_follow_join_tree? ordered_sources first_alias order_items stage_catalog final_condition)))
				(define native_order_spec (if (and (not direct_order_safe) (not hierarchical_order)
					(query_limit_active? (qb_offset block) (qb_limit block)))
					(scan_join_order_spec scan_sources scan_plan first_alias
						(extract_assoc fields (lambda (_title expr) expr)) final_condition order_items
						(qb_offset block) (qb_limit block) stage_catalog (qb_facts block) false) nil))
				(define needed_exprs (merge (list
					(extract_assoc fields (lambda (_title expr) expr))
					(list final_condition)
					(order_exprs order_items)
					(source_join_exprs scan_sources))))
				(if (or direct_order_safe
					(and hierarchical_order
						(or (not (query_limit_active? (qb_offset block) (qb_limit block)))
							(driver_limit_cannot_brake?
								ordered_sources first_alias final_condition
								(qb_offset block) (qb_limit block) stage_catalog
								(planner_context_session (qb_facts block))))))
					(build_join_scan_rows
						(qb_schema block) scan_sources scan_plan first_alias needed_exprs
						final_condition fields order_items (qb_offset block) (qb_limit block)
						direct_order_safe stage_catalog (qb_facts block) result_consumer)
					(if (or hierarchical_order (not (nil? native_order_spec)))
						(join_ordered_streaming_limit_plan
							(qb_schema block) scan_sources scan_plan first_alias
							(extract_assoc fields (lambda (_title expr) expr)) needed_exprs
							final_condition order_items (qb_offset block) (qb_limit block) stage_catalog
							(qb_facts block)
							(lambda (probe_work_rows scalar_probe)
								(cons (quote list) (lower_join_result_fields
									scan_sources first_alias
									(if (nil? scalar_probe) fields
										(rewrite_physical_scalar_probe_as_true scalar_probe fields))
									probe_work_rows)))
							(list 'lambda (list '_acc '__ordered_join_row)
								(if (nil? result_consumer)
									(list 'begin (list 'resultrow '__ordered_join_row) '_acc)
									(result_consumer_fold result_consumer '_acc (list 'resultrow '__ordered_join_row))))
							(result_consumer_initial result_consumer))
						(if global_order_required
							(lower_materialized_join_order
								(qb_schema block) scan_sources scan_plan first_alias needed_exprs
								final_condition fields order_items (qb_offset block) (qb_limit block)
								stage_catalog (qb_facts block) result_consumer)
							(if (physical_prejoin_supported? block)
								(lower_query_block_through_prejoin block nil result_consumer)
								(lower_materialized_join_order
									(qb_schema block) scan_sources scan_plan first_alias needed_exprs
									final_condition fields order_items (qb_offset block) (qb_limit block)
									stage_catalog (qb_facts block) result_consumer))))
))))))

(define zero_source_shared_field_symbol (lambda (ordinal)
	(symbol (concat "__zero_source_field_" ordinal))))

/* A source-free SELECT evaluates its projection once. Serialization omits
closure captures, so it cannot establish expression identity. Collect exact
AST entries (count, first field ordinal, representative, volatility) in the
existing compile-local catalog, then freeze its lookup before constructing code.
The ordinal names are lexical temporaries, never semantic cache identities.
Classify volatility once per representative: repeated stage expressions can
contain large subtrees. Complete canonical producer/output receipts also let
alias-renamed closed aggregates share one emitted value. Domains, lookup/range
coordinates and volatile producers keep their own expression identity. These
bindings exist only within one result-row execution, not in a runtime cache. */
(define zero_source_field_value_key (lambda (expr signatures) (begin
	(define original_key (list 'expression expr))
	(match expr
		((symbol scalar_aggregate_probe) stage requested_col)
		(if (and (group_stage? stage)
			(empty_list? (gs_domain stage))
			(empty_list? (qassoc_get (gs_facts stage) 'lookup-keys '()))
			(empty_list? (range_stage_domains stage))
			(not (scalar_access_probe_expr_volatile? expr))
			(not (nil? (get_assoc (signatures) (gs_id stage))))
			(not (nil? (get_assoc (get_assoc (signatures)
				(concat (gs_id stage) ":columns")) requested_col))))
			(list 'closed-scalar-aggregate-value
				(get_assoc (signatures) (gs_id stage))
				(get_assoc (get_assoc (signatures) (concat (gs_id stage) ":columns")) requested_col)
				(gs_having stage) (gs_order stage) (gs_limit stage) (gs_offset stage)
				(stage_semantic_facts '() '() (gs_facts stage)))
			original_key)
		_ original_key))))

(define lower_zero_source_result_expr (lambda (stages fields)
	(begin
		(define expressions (extract_assoc fields (lambda (_title expr) expr)))
		(define catalog (make_structural_catalog (quote ast)))
		(define representatives (reverse (reduce (produceN (count expressions))
			(lambda (result ordinal) (begin
				(define expr (nth expressions ordinal))
				(define previous (catalog expr))
				(if previous
					(match previous '(count first representative volatile)
						(begin
							(catalog expr (list (+ count 1) first representative volatile))
							result))
					(begin
						(define volatile (or (scalar_access_probe_expr_volatile? expr)
							(not (query_result_reusable_using_stages? stages expr))))
						(catalog expr (list 1 ordinal expr volatile))
						(if volatile result (cons expr result)))))) (list))))
		(define exact_lookup (catalog))
		/* Exact repetitions already share code. Canonical work is useful only
		when at least two distinct reusable formulas might denote the same value. */
		(define shared (if (<= (count representatives) 1) (list exact_lookup representatives)
			(begin
				(define signatures (once (lambda () (begin
					(define roots (unique_stages_by_id (merge (map expressions expr_probe_stages))))
					(define scope (unique_stages_by_id (merge (list roots
						(lowering_catalog_stages stages) (stage_catalog_with_nested roots)))))
					(define ordered (reverse (stage_dependency_closure_many_using_graph
						(stage_dependency_graph scope) roots)))
					(group_cache_identity_index ordered)))))
				(define identities (make_structural_catalog 'ast))
				(define values (make_structural_catalog 'ast))
				(map representatives (lambda (expr) (begin
					(define key (zero_source_field_value_key expr signatures))
					(identities expr (list key))
					(define entry (exact_lookup expr))
					(define previous (values key))
					(values key (if (nil? previous) entry
						(list (+ (car previous) (car entry)) (nth previous 1)
							(nth previous 2) false))))))
				(define identity_lookup (identities))
				(define value_lookup (values))
				(define lookup (lambda (expr) (begin
					(define exact (exact_lookup expr))
					(if (nth exact 3) exact (value_lookup (car (identity_lookup expr)))))))
				(list lookup (filter representatives (lambda (expr)
					(equal? (nth (exact_lookup expr) 1) (nth (lookup expr) 1))))))))
		(define lookup (car shared))
		(define representatives (cadr shared))
		(define repeated (filter representatives (lambda (expr) (> (car (lookup expr)) 1))))
		(define definitions (map repeated (lambda (expr)
			(match (lookup expr) '(_count ordinal representative _volatile)
				(list (quote define) (zero_source_shared_field_symbol ordinal)
					(lower_scalar_marker_expr representative))))))
		(define row (list (quote resultrow) (cons (quote list)
			(map_assoc fields (lambda (_title expr)
				(match (lookup expr) '(count ordinal _representative volatile)
					(if (and (not volatile) (> count 1))
						(zero_source_shared_field_symbol ordinal)
						(lower_scalar_marker_expr expr))))))))
		(if (empty_list? definitions) row
			(cons (quote !begin) (append definitions row))))))

(define lower_zero_source_query_block (lambda (block result_consumer)
	(begin
		(define where_expr (coalesceNil (qb_where block) true))
		(define having_expr (coalesceNil (qb_having block) true))
		(define offset_expr (coalesceNil (qb_offset block) 0))
		(define limit_expr (coalesceNil (qb_limit block) -1))
		(define row_expr (lower_zero_source_result_expr (query_block_stage_lookup block) (qb_fields block)))
		(define row_expr (result_consumer_single result_consumer row_expr))
		(if (and (equal? where_expr true)
			(and (equal? having_expr true)
				(and (equal? offset_expr 0) (equal? limit_expr -1))))
			row_expr
			(list (quote if)
				(list (quote and)
					(lower_scalar_marker_expr where_expr)
					(list (quote and)
						(lower_scalar_marker_expr having_expr)
						(list (quote and)
							(list (quote equal?) offset_expr 0)
							(list (quote not) (list (quote equal?) limit_expr 0)))))
				row_expr
				(if (nil? result_consumer) (list (quote list)) (result_consumer_initialize result_consumer)))))))

(define dml_assignment_exprs (lambda (cols)
	(extract_assoc (coalesceNil cols '()) (lambda (_title expr) expr))))

(define dml_storage_assignments (lambda (src cols)
	(merge (extract_assoc (coalesceNil cols '()) (lambda (title expression)
		(list (sql_column_storage_name (sql_bound_column (source_columns src) title false)) expression))))))

(define lower_dml_update_values (lambda (src cols)
	(map_assoc (dml_storage_assignments src cols) (lambda (_title expr)
		(lower_column_expr_for_alias src expr)))))

(define dml_target_source (lambda (sources target_schema target_tbl target_alias)
	(reduce (coalesceNil sources '()) (lambda (found src)
		(if (not (nil? found))
			found
			(if (and (source_is_base_table? src)
				(or (nil? target_alias) (equal? (source_alias src) target_alias))
				(and (equal? (source_schema src) target_schema)
					(equal? (source_relation src) target_tbl)))
				src
				nil)))
		nil)))

(define dml_target_source_for_spec (lambda (sources target_spec)
	(match target_spec
		'(target_alias target_schema target_tbl)
		(reduce (coalesceNil sources '()) (lambda (found src)
			(if (not (nil? found))
				found
				(if (and (equal? (source_alias src) target_alias)
					(and (equal? (source_schema src) target_schema)
						(equal? (source_relation src) target_tbl)))
					src
					nil)))
			nil)
		_ nil)))

(define dml_sum_exprs (lambda (exprs)
	(match exprs
		(cons expr rest) (if (empty_list? rest)
			expr
			(list (quote +) expr (dml_sum_exprs rest)))
		_ 0)))

(define multi_delete_target_scan_plan (lambda (target_src target_rows)
	(begin
		(define alias (source_alias target_src))
		(define keycols (source_storage_primary_key_columns target_src))
		(if (empty_list? keycols)
			(neumann_fail "build_queryplan" "multi-target DELETE requires a primary key on every target")
			true)
		(define keyparams (map keycols (lambda (col) (symbol (concat alias "." col)))))
		(compile_scan_plan (quote scan)
			(physical_query_tx_symbol)
			(source_table_expr target_src)
			(cons (quote list) keycols)
			(list (quote lambda) keyparams
				(list (quote has_assoc?) target_rows
					(cons (quote list) keyparams)))
			(quoted_runtime_list (list "$update"))
			(list (quote lambda) (list (quote __scan_acc) (symbol "$update"))
				(list (quote +) (quote __scan_acc)
					(list (quote if) (list (symbol "$update")) 1 0)))
			0
			(quote +)
			false))))

(define lower_multi_target_delete_query_block (lambda (block target_specs)
	(begin
		(if (or (not (empty_list? (qb_group block))) (or (not (nil? (qb_having block))) (query_block_has_aggregates? block)))
			(neumann_fail "build_queryplan" "DML over grouped query-block is not implemented yet")
			true)
		(if (query_limit_active? (qb_offset block) (qb_limit block))
			(neumann_fail "build_queryplan" "multi-source DML with ORDER/LIMIT is not implemented yet")
			true)
		(define sources (qb_sources block))
		(define scan_plan (query_block_join_plan block sources))
		(define first_alias (source_alias (car sources)))
		(define target_sources (map target_specs (lambda (target_spec)
			(begin
				(define target_src (dml_target_source_for_spec sources target_spec))
				(if (nil? target_src)
					(neumann_fail "build_queryplan" "multi-target DELETE relation mismatch")
					target_src)))))
		(define target_key_refs (map target_sources (lambda (target_src)
			(map (source_primary_key_columns target_src) (lambda (col)
				(list (quote get_column) (source_alias target_src) false col false))))))
		(if (reduce target_key_refs (lambda (valid refs) (and valid (not (empty_list? refs)))) true)
			true
			(neumann_fail "build_queryplan" "multi-target DELETE requires a primary key on every target"))
		(define cond (dml_preserve_driver_membership_probe (qb_schema block) (coalesceNil (qb_where block) true)))
		(define needed_exprs (merge (list
			(list cond)
			(merge target_key_refs)
			(source_join_exprs sources))))
		(define target_indexes (produceN (count target_sources)))
		/* A self-join may hold read rights for two aliases of the same shard.
		Collect immutable primary keys for every target while joins are open, then
		mutate only after every key-plan argument has released its scan rights. */
		(define target_rows_symbols (map target_indexes (lambda (i)
			(symbol (concat "target_rows_" i)))))
		(define keep_old_key (list (quote lambda) (list (quote old) (quote _new)) (quote old)))
		(define merge_target_rows (list (quote lambda) (list (quote rows) (quote grouped))
			(list (quote merge_assoc) (quote rows) (quote grouped) keep_old_key)))
		(define target_rows_plans (map target_indexes (lambda (i)
			(build_join_scan_reduce_using_recipe
				(qb_schema block)
				sources
				scan_plan
				first_alias
				needed_exprs
				cond
				(cons (quote list) (map (nth target_key_refs i) (lambda (key_ref)
					(lower_column_expr_for_join sources first_alias key_ref))))
				'()
				0
				-1
				true nil nil (qb_stages block)
				(list (quote lambda) (list (quote rows) (quote row))
					(list (quote set_assoc) (quote rows) (quote row) true))
				(list (quote list))
				merge_target_rows
				nil (qb_facts block)))))
		(cons
			(list (quote lambda) target_rows_symbols
				(dml_sum_exprs (map target_indexes (lambda (i)
					(multi_delete_target_scan_plan
						(nth target_sources i)
						(nth target_rows_symbols i))))))
			target_rows_plans))))

/* A same-key source reads the target row itself. A separate self alias can
also supply an overlapping value when the complete target PRIMARY key is
fixed independently and the source is already proven unique per target.
Neither proof allows a previous write to feed another target. */
(define mutation_self_source_safe? (lambda (block target src condition writes planning_session)
	(begin
		(define constraints (source_constraints src))
		/* A local relation's immutable declaration belongs to this source
		syntax. Its lexical handle does not exist in an outer cached guard. */
		(if (local_relation_reference? (source_relation src)) true
			(planner_record_guard_condition (list (quote expression_equal?)
				(list (quote sql_mutation_key_contract)
					(planner_guard_runtime_binding
						(list (quote show) (source_table_expr src) "constraints" (quote tx)) planning_session '()) true)
				(list (quote quote) (sql_mutation_key_contract constraints true))) planning_session "semantic"))
		(define primary (find (constraints "Unique") (lambda (key) (equal? (key "Id") "PRIMARY")) nil))
		(define terms (split_and_terms condition))
		(define covers (lambda (proof)
			(reduce (primary "Cols") (lambda (covered column) (and covered
				(reduce terms (lambda (found term) (or found
					(match (equality_term_operands term)
						'(left right) (proof column term left right)
						_ false))) false))) true)))
		(define sources (qb_sources block))
		(and (not (nil? primary)) (not (empty_list? (primary "Cols")))
			(or (covers (lambda (column _term left right) (or
				(and (equal? (unique_lookup_column_name src left) column)
					(equal? (unique_lookup_column_name target right) column))
				(and (equal? (unique_lookup_column_name src right) column)
					(equal? (unique_lookup_column_name target left) column)))))
				(and (equal? (count sources) 2) (not (source_outer? src))
					(source_is_native_table? target) (source_is_native_table? src)
					(covers (lambda (column term left right) (and
						(not (contains? writes column))
						(or (and (equal? (unique_lookup_column_name target left) column) (constant_derived_projection_expr? right))
							(and (equal? (unique_lookup_column_name target right) column) (constant_derived_projection_expr? left)))
						(mutation_lookup_binding_equivalent? sources '() target (source_columns target) column term
							planning_session (qassoc_get (qb_facts block) 'comparison-contracts '())))))))))))

/* The frontend selects whether a successful UPDATE counts matched or changed
rows. Execute its native mutation once; a false changed-result is still a
matched row, while errors propagate before any count is returned. */
(define dml_update_count_expr (lambda (block mutation)
	(if (qassoc_get (qb_facts block) (quote dml_count_matched) false)
		(list (quote begin) mutation 1)
		(list (quote if) mutation 1 0))))

/* DELETE selects physical target identities, independent of joined row
multiplicity. Finish the normal join producer before opening any mutation
callback: self sources and nullable joins observe the original row domain.
The native RecSet owns deduplication; no SQL primary key is required. */
(define lower_selected_delete_query_block (lambda (block target_schema target_tbl)
	(begin
		(if (or (not (empty_list? (qb_group block))) (not (nil? (qb_having block))) (query_block_has_aggregates? block))
			(neumann_fail "build_queryplan" "DELETE over grouped query-block is not implemented yet") true)
		(if (or (not (empty_list? (qb_order block))) (query_limit_active? (qb_offset block) (qb_limit block)))
			(neumann_fail "build_queryplan" "joined DELETE with ORDER/LIMIT is not implemented yet") true)
		(define sources (qb_sources block))
		(define first_alias (source_alias (car sources)))
		(define target (dml_target_source sources target_schema target_tbl
			(qassoc_get (qb_facts block) (quote dml_target_alias) nil)))
		(if (nil? target) (neumann_fail "build_queryplan" "DELETE target relation mismatch") true)
		(define mutation_session (qassoc_get (qb_facts block) (quote mutation_planning_session)
			(planner_context_session (qb_facts block))))
		(map (qassoc_get (qb_facts block) (quote comparison-declarations) '())
			(lambda (declaration) (planner_record_guard_condition (list (quote expression_equal?)
				(list (quote sql_mutation_column_contract)
					(planner_guard_runtime_binding (list (quote show)
						(list (quote table) (car declaration) false (cadr declaration) false (quote tx)) "column" (nth declaration 2) false (quote tx))
						mutation_session '()))
				(list (quote quote) (nth declaration 3))) mutation_session "semantic")))
		(define reference (list 'get_column (source_alias target) false "$record_ref" false))
		(define condition (dml_preserve_driver_membership_probe target_schema (coalesceNil (qb_where block) true)))
		(define capture '__delete_capture)
		(define selected (list 'collect_recset (physical_query_tx_symbol) (source_table_expr target)
			(list 'lambda (list capture)
				(build_join_scan_reduce_using_recipe
					(qb_schema block) sources (query_block_join_plan block sources) first_alias
					(merge (list (list condition reference) (source_join_exprs sources))) condition
					(lower_column_expr_for_join sources first_alias reference)
					'() 0 -1 true nil nil (qb_stages block)
					(list 'lambda (list '__delete_acc '__delete_ref)
						(list 'begin (list capture '__delete_ref) 0))
					0 '+ nil (qb_facts block)))))
		(compile_scan_plan 'scan (physical_query_tx_symbol) selected
			(quoted_runtime_list '()) (list 'lambda '() true)
			(quoted_runtime_list '("$update"))
			(list 'lambda (list '__delete_acc '$update)
				(list '+ '__delete_acc (list 'if (list '$update) 1 0)))
			0 '+ false))))

/* scan_recmap owns exact physical target identities without a SQL key or a
Scheme row bag. The target-only filter runs once before mapping.
recmap_value_mapper then freezes the residual choice and assignment tuple for
all selected identities before returning the lock-free reader to the mutation scan.
Later target writes, cascades or triggers cannot change a remaining RHS. */
(define lower_frozen_target_update (lambda (block target condition needed choice)
	(begin
		(define alias (source_alias target))
		(define columns (merge_unique (map needed
			(lambda (expression) (extract_columns_for_alias target expression)))))
		(define params (map columns (lambda (column) (scan_callback_symbol_for_alias alias column))))
		(define target_expr (source_table_expr target))
		(define filters (extract_columns_for_alias target condition))
		(define mapping (compile_scan_plan 'scan_recmap (physical_query_tx_symbol) target_expr
			(quoted_runtime_list filters)
			(list 'lambda (map filters (lambda (name) (scan_callback_symbol_for_alias alias name)))
				(lower_column_expr_for_join (qb_sources block) (source_alias (car (qb_sources block))) condition))
			(quoted_runtime_list '("$record_ref"))
			(list 'lambda (list '__dml_source_rows)
				(list 'map '__dml_source_rows (list 'lambda (list '__dml_source_row) (list 'car '__dml_source_row))))
			target_expr))
		(define payload (list 'recmap_value_mapper (physical_query_tx_symbol) '__dml_source_mapping
			(quoted_runtime_list columns) (list 'lambda params choice)
			(list 'lambda '() nil)))
		(define selected (list 'recmap_image '__dml_source_mapping))
		(define mutation (compile_scan_plan 'scan (physical_query_tx_symbol) selected
			(quoted_runtime_list '("$record_ref"))
			(list 'lambda (list '__dml_source_ref)
				(list 'not (list 'nil? (list '__dml_frozen_values '__dml_source_ref))))
			(quoted_runtime_list '("$record_ref" "$update"))
			(list 'lambda (list '__dml_update_acc '__dml_source_ref '$update)
				(list '+ '__dml_update_acc (dml_update_count_expr block
					(list '$update (list '__dml_frozen_values '__dml_source_ref)))))
			0 '+ false))
		(list (list 'lambda (list '__dml_source_mapping)
			(list (list 'lambda (list '__dml_frozen_values) mutation) payload)) mapping))))

/* Every payload branch returns one complete fixed-width assignment tuple.
The native target callback executes once after that source reduction finishes. */
(define lower_target_payload_update_scan (lambda (block target condition needed_exprs choice)
	(begin
		(define alias (source_alias target))
		(define columns (cons "$update" (merge_unique (map needed_exprs
			(lambda (expression) (extract_columns_for_alias target expression))))))
		(define filters (extract_columns_for_alias target condition))
		(compile_scan_plan 'scan (physical_query_tx_symbol) (source_table_expr target)
			(quoted_runtime_list filters)
			(list 'lambda (map filters (lambda (name) (scan_callback_symbol_for_alias alias name)))
				(lower_column_expr_for_join (qb_sources block) (source_alias (car (qb_sources block))) condition))
			(quoted_runtime_list columns)
			(list 'lambda (cons '__joined_update_acc (map columns (lambda (name) (scan_callback_symbol_for_alias alias name))))
				(list (list 'lambda (list '__joined_update_first)
					(list 'if (list 'nil? '__joined_update_first) '__joined_update_acc
						(list '+ '__joined_update_acc (dml_update_count_expr block
							(list (scan_callback_symbol_for_alias alias "$update") '__joined_update_first))))) choice))
			0 '+ false))))

(define mutation_join_leaf_alias (lambda (tree)
	(match tree
		((symbol join-leaf) alias) alias
		((symbol join-leaf) alias _predicates) alias
		_ nil)))

/* The indexed catalog may carry a planning session without declaring
any stages. Inspect the visible declarations, including enclosing scopes. */
(define joined_update_has_stages? (lambda (block stages)
	(or (not (empty_list? stages)) (not (empty_list? (qb_stages block)))
		(not (empty_list? (query_block_stage_catalog block)))
		(not (empty_list? (coalesceNil (lowering_catalog_stages (query_block_lowering_catalog block)) '())))
		(not (empty_list? (query_block_probe_expr_stages block))))))

/* Only these selected target-first shapes lose a bound leaf without losing
an outer boundary: T LEFT S, (T INNER D) LEFT S, T INNER (D LEFT S).
The optional mandatory D must retain its published 0:1 lookup proof from T. */
(define outer_update_target_profile (lambda (tree alias)
	(match tree
		((symbol join-node) kind left right predicates)
		(if (equal? kind 'left-outer)
			(if (nil? (mutation_join_leaf_alias right)) nil
				(equal? (mutation_join_leaf_alias left) alias)
				(list nil true true)
				(match left
					((symbol join-node) inner target driver inner_predicates)
					(if (and (equal? inner 'inner) (equal? (mutation_join_leaf_alias target) alias)
						(not (nil? (mutation_join_leaf_alias driver))))
						(list (mutation_join_leaf_alias driver) false
							(join_optimizer_node_condition (join_optimizer_tree_predicates left))) nil)
					_ nil))
			(and (equal? kind 'inner) (equal? (mutation_join_leaf_alias left) alias))
			(match right
				((symbol join-node) outer driver nullable _outer_predicates)
				(if (and (equal? outer 'left-outer) (not (nil? (mutation_join_leaf_alias driver)))
					(not (nil? (mutation_join_leaf_alias nullable))))
					(list (mutation_join_leaf_alias driver) false
						(combine_where (join_optimizer_node_condition predicates)
							(combine_where (join_optimizer_node_condition (join_optimizer_leaf_predicates left))
								(join_optimizer_node_condition (join_optimizer_leaf_predicates driver))))) nil)
				_ nil)
			nil)
		_ nil)))

/* A retained nullable join operand can feed the same target-driven row
choice when its native inputs are independent of the writer. Compare the
physical identities of those inputs, never the serialized query block. */
(define outer_update_distinct_inputs? (lambda (sources target)
	(if (reduce sources (lambda (native src) (and native (source_is_native_table? src))) true)
		(prejoin_sources_distinct? sources)
		(not (and (equal? (count sources) 2) (source_is_native_table? target))) false
		(begin
			(define optional (find sources source_outer? nil))
			(define operand (if optional (source_relation optional) nil))
			(and (query_block? operand)
				(empty_list? (qb_stages operand))
				(empty_list? (qb_group operand)) (nil? (qb_having operand))
				(empty_list? (qb_order operand))
				(not (query_limit_active? (qb_offset operand) (qb_limit operand)))
				(empty_list? (logical_relation_free_column_refs operand))
				(not (query_requires_fresh_invocation? operand nil false))
				(prejoin_sources_supported? (cons target (qb_sources operand)))
				(reduce (extract_assoc (qb_fields operand) (lambda (_title value) value))
					(lambda (direct value) (and direct (match value
						((symbol get_column) _owner _owner_ic _name _name_ic) true
						_ false))) true))))))

/* The selected set may supply several matches, so its values must not
feed the assignment. Preserve all predicates and the complete UNION row.
Only independent, total inputs can move before the target scan. */
(define mutation_set_filter? (lambda (block input target tree) (begin
	(define sources (qb_sources block))
	(and (not (expr_refs_alias? (source_alias (car sources)) (source_alias input)
		(cons 'list (dml_assignment_exprs (qb_fields block)))))
		(reduce (merge (list (map (join_optimizer_tree_predicates tree) join_order_pred_expr)
			(source_join_exprs sources) (list (coalesceNil (qb_where block) true))))
			(lambda (safe term) (and safe (union_source_total_scalar? sources term))) true)
		(reduce (union_branches (source_relation input)) (lambda (safe branch)
			(and safe (reduce (qb_sources branch) (lambda (ok src)
				(and ok (prejoin_sources_distinct? (list target src)))) true))) true)))))

(define lower_target_set_update (lambda (block target tree stages)
	(match tree
		((symbol join-node) (quote inner)
			((symbol join-node) (quote inner) target_leaf driver_leaf _inner)
			set_leaf _outer)
		(begin
			(define sources (qb_sources block))
			(define driver_alias (mutation_join_leaf_alias driver_leaf))
			(define set_alias (mutation_join_leaf_alias set_leaf))
			(define driver (if driver_alias (join_optimizer_source_by_alias sources driver_alias) nil))
			(define input (if set_alias (join_optimizer_source_by_alias sources set_alias) nil))
			(if (and (equal? (count sources) 3)
				(equal? (mutation_join_leaf_alias target_leaf) (source_alias target))
				(not (nil? driver)) (not (nil? input))
				(source_is_native_table? target) (source_is_native_table? driver)
				(prejoin_sources_distinct? (list target driver))
				(not (empty_list? (qb_fields block)))
				(not (joined_update_has_stages? block stages))
				(not (source_outer? input))
				(union_source_invocation_preparable? block input
					(lambda (query source) (mutation_set_filter? query source target tree))))
				(begin
					(define profile (list driver_alias false
						(join_optimizer_node_condition (join_optimizer_tree_predicates tree))))
					(lower_bound_union_source block input (lambda (bound)
						(coalesceNil (lower_target_matched_update bound target tree stages profile)
							(dml_unproven_joined_target_expr target)))))
				nil))
		_ nil)))

/* Keep ON inside the original nullable source, and WHERE in the ordinary
join reducer. A real ON row rejected by WHERE is not an unmatched NULL row.
The existing parallel native scans merge at most one complete payload tuple;
no row bag, new storage capability or source ordering is introduced. */
(define lower_target_outer_update (lambda (block target tree stages)
	(begin
		(define profile (outer_update_target_profile tree (source_alias target)))
		(if (and (not (nil? profile)) (outer_update_distinct_inputs? (qb_sources block) target))
			(lower_target_matched_update block target tree stages profile) nil))))

(define lower_target_matched_update (lambda (block target tree stages profile)
	(begin
		(define sources (qb_sources block))
		(define alias (source_alias target))
		(define facts (qb_facts block))
		(if (or (nil? profile) (empty_list? (coalesceNil (qb_fields block) '()))
			(source_outer? target) (not (equal? (join_optimizer_tree_first_alias tree) alias))
			(not (equal? (count sources) (if (nil? (car profile)) 2 3)))
			(joined_update_has_stages? block stages)
			(not (empty_list? (qb_order block)))) nil
			(begin
				(define default_alias (source_alias (car sources)))
				(define planning (qassoc_get facts 'mutation_planning_session (planner_context_session facts)))
				(define driver (if (nil? (car profile)) nil (join_optimizer_source_by_alias sources (car profile))))
				/* A mandatory T/D equality can remain in WHERE instead of the tree.
				Consume only strict local conjuncts for this proof; nullable S predicates
				and OR remain outside it. The execution WHERE is preserved below. */
				(define driver_condition (if (nil? driver) true
					(lookup_probe_condition_from_sources sources default_alias (list target) driver
						(combine_where (nth profile 2) (combine_where_terms
							(filter (split_and_terms (car (physical_partition_condition default_alias driver
								(filter sources (lambda (source) (not (contains? (list alias (source_alias driver)) (source_alias source)))))
								(qb_where block)))) (lambda (term) (not (nil? (equality_term_operands term))))) true)))))
				(if (and driver (or (source_outer? driver)
					(not (source_is_unique_lookup_from_sources? sources default_alias (list target) driver '()
						driver_condition planning true (qassoc_get facts 'comparison-contracts '()))))) nil
					(begin
						(define condition (dml_preserve_driver_membership_probe (source_schema target)
							(combine_where (coalesceNil (qb_where block) true)
								(join_optimizer_node_condition (join_optimizer_tree_predicates tree)))))
						(define access (combine_where_terms (source_join_exprs sources) condition))
						(define other_aliases (filter (source_aliases sources) (lambda (other) (not (equal? other alias)))))
						(define bindings (filter (split_and_terms access) (lambda (term)
							(and (not (nil? (mutation_key_operands term)))
								(expr_refs_alias? default_alias alias term) (expr_refs_any_alias? default_alias other_aliases term)))))
						(define bound_columns (merge_unique (map bindings (lambda (term)
							(extract_columns_for_join_alias sources default_alias alias term)))))
						(if (not (reduce (extract_assoc (dml_storage_assignments target (qb_fields block)) (lambda (name _expression) name))
							(lambda (stable name) (and stable (not (contains? bound_columns name)))) true)) nil
							(begin
								(define remaining_sources (filter sources (lambda (source) (not (equal? (source_alias source) alias)))))
								(define parts (physical_partition_condition default_alias target remaining_sources condition))
								(define remaining (join_optimizer_tree_without_aliases tree (list alias)))
								(define where (condition_without_join_tree_predicates (nth parts 2) remaining))
								(define expressions (dml_assignment_exprs (qb_fields block)))
								(define needed (merge (list (list condition) expressions (source_join_exprs sources))))
								(define payload (cons 'list (map_assoc (dml_storage_assignments target (qb_fields block))
									(lambda (_name expression) (lower_column_expr_for_join sources default_alias expression)))))
								/* Select source values before evaluating assignments. An unchosen
								row must not evaluate a volatile or failing assignment formula. */
								(define params (merge (map remaining_sources (lambda (source)
									(map (merge_unique (map expressions (lambda (expression)
										(extract_columns_for_alias source expression))))
										(lambda (column) (scan_callback_symbol_for_alias (source_alias source) column)))))))
								(define selected_row (cons 'list (cons true params)))
								(define mode (list 'reduce (scalar_once_reduce_first) nil (scalar_once_reduce_first)))
								(define probe (join_scan_probe_context tree sources nil stages (planner_context_session facts) (planner_context_tx facts)))
								(define terminal (lambda (predicate row _order)
									(if (equal? (coalesceNil predicate true) true) row
										(list 'if (lower_column_expr_for_join sources default_alias predicate) row (join_scan_skip_expr mode)))))
								(define raw_choice (build_join_tree_scan_using_recipe
									(qb_schema block) sources remaining '() default_alias needed where selected_row '() 0 -1 false
									(join_column_recipe sources default_alias needed) stages mode probe nil terminal (cadr profile) facts))
								(define choice (list (list 'lambda (list '__joined_source_row)
									(list 'if (list 'nil? '__joined_source_row) nil
										(list 'apply (list 'lambda params payload) (list 'cdr '__joined_source_row)))) raw_choice))
								(lower_target_payload_update_scan block target (car parts) needed choice))))))))))

/* UPDATE consumes one effect per target identity, even when its FROM join
admits several source rows. A selected target-driven two-leaf INNER tree can
read its first complete source tuple before invoking that target's writer.
For two native inputs the target can occupy either leaf: the same
complete row predicate is partitioned before its target-driven probe. More
complex source-first trees still require an identity/payload carrier. No unique
key or byte-wise equality is inferred. */
(define joined_update_first_source (lambda (tree sources target)
	(match tree
		((symbol join-node) kind ((symbol join-leaf) left _left_predicates)
			((symbol join-leaf) right _right_predicates) _predicates)
		(if (expression_equal? kind 'inner)
			(begin
				(define target_left (equal? left (source_alias target)))
				(define target_right (equal? right (source_alias target)))
				(define source (if target_left (join_optimizer_source_by_alias sources right)
					target_right (join_optimizer_source_by_alias sources left) nil))
				(if (and (not (nil? source)) (source_is_base_table? target) (source_is_base_table? source)
					(or target_left (and (source_is_native_table? target) (source_is_native_table? source)))
					(not (equal? left right))) source nil)) nil)
		_ nil)))
(define lower_target_first_update (lambda (block target tree stages freeze)
	(begin
		(define sources (qb_sources block))
		(define source (joined_update_first_source tree sources target))
		/* Two aliases of the same table can read a value already changed by
		an earlier target. Freeze the complete assignment before any write.
		The native-input check below also excludes non-stored self joins. */
		(define freeze (or freeze (and (not (nil? source))
			(not (prejoin_sources_distinct? (list target source))))))
		(define columns (qb_fields block))
		(if (or (nil? source) (not (equal? (count sources) 2)) (empty_list? (coalesceNil columns '()))
			(source_outer? target) (source_outer? source)
			(and freeze (not (and (source_is_native_table? target) (source_is_native_table? source))))
			(joined_update_has_stages? block stages)
			(not (empty_list? (qb_order block)))) nil
			(begin
				(define alias (source_alias target))
				(define default_alias (source_alias (car sources)))
				(define full_condition (dml_preserve_driver_membership_probe (source_schema target)
					(combine_where_terms (source_join_exprs sources) (coalesceNil (qb_where block) true))))
				/* Consume placed predicates at their existing tree boundaries. A
				target-only residual runs before the source probe, exactly once. */
				(define residual (condition_without_join_tree_predicates full_condition tree))
				(define target_left (equal? (mutation_join_leaf_alias (nth tree 2)) alias))
				/* A two-native INNER join has the same row predicate in either
				orientation. Before driving by target, repartition every placed
				predicate once; no right-leaf predicate may escape its source scope. */
				(define parts (physical_partition_condition default_alias target (list source)
					(combine_where residual (join_optimizer_node_condition
						(if target_left (nth tree 4) (join_optimizer_tree_predicates tree))))))
				(define target_condition (if target_left (combine_where
					(join_optimizer_node_condition (join_optimizer_leaf_predicates (nth tree 2))) (nth parts 0)) (nth parts 0)))
				(define source_condition (if target_left (combine_where
					(join_optimizer_node_condition (join_optimizer_leaf_predicates (nth tree 3))) (nth parts 2)) (nth parts 2)))
				(define condition (combine_where target_condition source_condition))
				(define other_aliases (list (source_alias source)))
				(define bindings (filter (split_and_terms condition) (lambda (term)
					(and (not (nil? (mutation_key_operands term)))
						(expr_refs_alias? default_alias alias term) (expr_refs_any_alias? default_alias other_aliases term)))))
				(define bound_columns (merge_unique (map bindings (lambda (term)
					(extract_columns_for_join_alias sources default_alias alias term)))))
				(if (and (not freeze) (not (reduce (extract_assoc (dml_storage_assignments target columns) (lambda (name _expression) name))
					(lambda (stable name) (and stable (not (contains? bound_columns name)))) true))) nil
					(begin
						(define expressions (dml_assignment_exprs columns))
						(define filter_columns (extract_columns_for_alias source source_condition))
						(define source_columns (merge_unique (map expressions
							(lambda (expression) (extract_columns_for_alias source expression)))))
						(define value (cons 'list (map_assoc (dml_storage_assignments target columns) (lambda (_name expression)
							(lower_column_expr_for_join sources default_alias expression)))))
						(define choice (compile_scan_plan 'scan_order (physical_query_tx_symbol) (source_table_expr source)
							(quoted_runtime_list filter_columns)
							(list 'lambda (map filter_columns (lambda (name) (scan_callback_symbol_for_alias (source_alias source) name)))
								(lower_column_expr_for_join sources default_alias source_condition))
							(quoted_runtime_list '()) (quoted_runtime_list '()) 0 0 1
							(quoted_runtime_list source_columns)
							(list 'lambda (cons '__joined_source_acc (map source_columns
								(lambda (name) (scan_callback_symbol_for_alias (source_alias source) name)))) value)
							nil false))
						(if freeze
							(lower_frozen_target_update block target target_condition (cons source_condition expressions) choice)
							(lower_target_payload_update_scan block target target_condition (cons condition expressions) choice)))))))))

/* The existing no-proof guard distinguishes an actually empty visible target
from an unsafe nonempty mutation. Both joined consumers keep this boundary. */
(define dml_unproven_joined_target_expr (lambda (target_src)
	(list (quote if)
		(compile_scan_plan (quote scan_exists) (physical_query_tx_symbol)
			(source_table_expr target_src) '(list) (list (quote lambda) '() true))
		(list (quote error) "build_queryplan: joined mutation requires one proven source match per target in its declaration contract")
		0)))

/* Preserve the same comparison declaration guards at both joined UPDATE
consumers; an immutable value barrier grants no stale declaration authority. */
(define dml_record_comparison_declaration_guards (lambda (declarations mutation_session)
	(map declarations
		(lambda (declaration) (planner_record_guard_condition (list (quote expression_equal?)
			(list (quote sql_mutation_column_contract)
				(planner_guard_runtime_binding (list (quote show)
					(list (quote table) (car declaration) false (cadr declaration) false (quote tx)) "column" (nth declaration 2) false (quote tx))
					mutation_session '()))
			(list (quote quote) (nth declaration 3))) mutation_session "semantic")))
))

/* One existing stability owner serves in-place and immutable-input joined
UPDATE. A value barrier changes when payloads are read, never this admission. */
(define dml_joined_bound_target_columns (lambda (sources first_alias target_alias stages cond) (begin
	(define other_aliases (filter (source_aliases sources) (lambda (alias)
		(not (equal? alias target_alias)))))
	(define target_join_terms (filter (split_and_terms
		(combine_where_terms (source_join_exprs sources) cond)) (lambda (term)
			(and (not (nil? (mutation_key_operands term)))
				(expr_refs_alias? first_alias target_alias term)
				(expr_refs_any_alias? first_alias other_aliases term)))))
	(define bound_target_columns (merge_unique (list
		(merge (map target_join_terms (lambda (term)
			(extract_columns_for_join_alias sources first_alias target_alias term))))
		(merge (map (filter sources (lambda (source) (not (equal? (source_alias source) target_alias))))
			(lambda (source) (extract_columns_for_join_alias sources first_alias target_alias
				(logical_source_input_exprs stages source))))))))
	bound_target_columns)))

(define lower_multi_source_dml_query_block (lambda (block target_schema target_tbl stages)
	(begin
		(if (or (not (empty_list? (qb_group block))) (or (not (nil? (qb_having block))) (query_block_has_aggregates? block)))
			(neumann_fail "build_queryplan" "DML over grouped query-block is not implemented yet")
			true)
		(if (query_limit_active? (qb_offset block) (qb_limit block))
			(neumann_fail "build_queryplan" "multi-source DML with ORDER/LIMIT is not implemented yet")
			true)
		(define sources (qb_sources block))
		(define scan_plan (query_block_join_plan block sources))
		(define first_alias (source_alias (car sources)))
		(define target_src (dml_target_source sources target_schema target_tbl
			(qassoc_get (qb_facts block) (quote dml_target_alias) nil)))
		(if (nil? target_src)
			(neumann_fail "build_queryplan" "DML target relation mismatch")
			true)
		(define target_alias (source_alias target_src))
		(define mutation_session (qassoc_get (qb_facts block) (quote mutation_planning_session)
			(planner_context_session (qb_facts block))))
		(define cols (qb_fields block))
		(define delete_mode (empty_list? (coalesceNil cols (list))))
		(define update_ref (list (quote get_column) target_alias false "$update" false))
		(define cond (dml_preserve_driver_membership_probe target_schema (coalesceNil (qb_where block) true)))
		(dml_record_comparison_declaration_guards
			(qassoc_get (qb_facts block) (quote comparison-declarations) (list)) mutation_session)
		(define proven_sources (and (not (source_outer? target_src))
			(ordered_join_sources_are_unique_lookups_acc sources first_alias stages
				(combine_where_terms (source_join_exprs sources) cond)
				(list target_src) (filter sources (lambda (src)
					(not (equal? (source_alias src) target_alias))))
				mutation_session true
				(qassoc_get (qb_facts block) (quote comparison-contracts) (list)) (qb_facts block))))
		(define target_writes (extract_assoc (dml_storage_assignments target_src cols) (lambda (title _expr) title)))
		(define changes_binding (and proven_sources (not delete_mode) (begin
			(define bound (dml_joined_bound_target_columns sources first_alias target_alias stages cond))
			(not (nil? (find target_writes (lambda (name) (contains? bound name)) nil))))))
		(if (not proven_sources)
			(coalesceNil (lower_target_first_update block target_src scan_plan stages false)
				(lower_target_outer_update block target_src scan_plan stages)
				(lower_target_set_update block target_src scan_plan stages)
				(dml_unproven_joined_target_expr target_src))
			/* A replacement row can match another key later in the same join.
			Freeze the original target identities and assignment tuples before
			any write. Only native leaves can use this probe. */
			changes_binding
			(begin
				(define frozen (lower_target_first_update block target_src scan_plan stages true))
				(if (nil? frozen)
					(neumann_fail "build_queryplan" "joined UPDATE cannot change its target join columns yet")
					frozen))
			(begin
				(define needed_exprs (merge (list
					(dml_assignment_exprs cols)
					(list cond)
					(list update_ref)
					(source_join_exprs sources))))
				(if (reduce sources (lambda (safe source) (begin
					(define stage (source_stage_output_stage stages source))
					(and safe (or (not (first_partition_row_stage? stage))
						(not (and (equal? (source_schema (gs_input stage)) (source_schema target_src))
							(expression_equal? (source_storage_relation (gs_input stage))
								(source_storage_relation target_src)))))))) true) true
					(neumann_fail "build_queryplan" "self joined UPDATE needs a frozen source snapshot for overlapping columns"))
				(if (reduce sources (lambda (safe src) (and safe
					(or (not (and (source_is_base_table? src)
						(equal? (source_schema src) target_schema) (equal? (source_relation src) target_tbl)
						(not (equal? (source_alias src) target_alias))))
						(mutation_self_source_safe? block target_src src
							(combine_where_terms (source_join_exprs sources) cond) target_writes mutation_session)
						(begin
							(define reads (merge_unique (map needed_exprs (lambda (expr)
								(extract_columns_for_join_alias sources first_alias (source_alias src) expr)))))
							(reduce target_writes (lambda (disjoint col)
								(and disjoint (not (contains? reads col)))) true))))) true) true
					(neumann_fail "build_queryplan" "self joined UPDATE needs a frozen source snapshot for overlapping columns"))
				(define update_fn (lower_column_expr_for_join sources first_alias update_ref))
				(define update_values (if delete_mode
					nil
					(cons (quote list) (map_assoc (dml_storage_assignments target_src cols) (lambda (_title expr)
						(lower_column_expr_for_join sources first_alias expr))))))
				(define row_expr (if delete_mode
					(list (quote if) (list update_fn) 1 0)
					(dml_update_count_expr block (list update_fn update_values))))
				(build_join_scan_reduce_using_recipe
					(qb_schema block)
					sources
					scan_plan
					first_alias
					needed_exprs
					cond
					row_expr
					(list)
					0
					-1
					true nil nil stages
					(quote +) 0 (quote +) nil (qb_facts block)))))))

(define lower_single_source_dml_query_block (lambda (block target_schema target_tbl)
	(begin
		(define src (car (qb_sources block)))
		(if (not (source_is_base_table? src))
			(neumann_fail "build_queryplan" "DML target must be a base table")
			true)
		(if (or (not (equal? (source_schema src) target_schema)) (not (equal? (source_relation src) target_tbl)))
			(neumann_fail "build_queryplan" "DML target relation mismatch")
			true)
		(if (or (not (empty_list? (qb_group block))) (or (not (nil? (qb_having block))) (query_block_has_aggregates? block)))
			(neumann_fail "build_queryplan" "DML over grouped query-block is not implemented yet")
			true)
		(define alias (source_alias src))
		(define cols (qb_fields block))
		(define delete_mode (empty_list? (coalesceNil cols '())))
		(define cond (dml_preserve_driver_membership_probe target_schema (coalesceNil (qb_where block) true)))
		(define order_items (coalesceNil (qb_order block) '()))
		(define bounded (query_limit_active? (qb_offset block) (qb_limit block)))
		(define filtercols (extract_columns_for_alias src cond))
		(define ordercols (if (empty_list? order_items) '() (order_cols_for_alias src order_items)))
		(define valuecols (merge_unique (map (dml_assignment_exprs cols) (lambda (expr)
			(extract_columns_for_alias src expr)))))
		(define reservation (qassoc_get (qb_facts block) 'row_reservation nil))
		(define mapcols (cons "$update" (merge_unique (list filtercols valuecols
			(if reservation (list "$record_ref") '())))))
		(define filter_expr (list (quote lambda)
			(map filtercols (lambda (col) (symbol (concat alias "." col))))
			(lower_column_expr_for_alias src cond)))
		(define update_values (if delete_mode
			nil
			(cons (quote list) (lower_dml_update_values src cols))))
		/* The filter and any TOP window have already selected this row.
		Acquire its transaction reservation before evaluating the assignment.
		The native writer checks the same coordinate, including replacements. */
		(define change (if delete_mode
			(list 'if (list '$update) 1 0)
			(dml_update_count_expr block (list '$update update_values))))
		(define map_expr (list 'lambda
			(cons '__scan_acc (map mapcols (lambda (col)
				(if (equal? col "$update") (symbol "$update") (symbol (concat alias "." col))))))
			(list '+ '__scan_acc (if reservation
				(list '!begin (list 'row_lock (physical_query_tx_symbol)
					(symbol (concat alias ".$record_ref")) (car reservation)) change) change))))
		(if (and (empty_list? order_items) (not bounded))
			(compile_scan_plan (quote scan)
				(physical_query_tx_symbol)
				(source_table_expr src)
				(cons (quote list) filtercols)
				filter_expr
				(cons (quote list) mapcols)
				map_expr
				0
				(quote +)
				false)
			(compile_scan_plan (quote scan_order)
				(physical_query_tx_symbol)
				(source_table_expr src)
				(cons (quote list) filtercols)
				filter_expr
				(cons (quote list) ordercols)
				(cons (quote list) (if (empty_list? order_items) '() (order_relations_for_source src order_items)))
				0
				(coalesceNil (qb_offset block) 0)
				(coalesceNil (qb_limit block) -1)
				(cons (quote list) mapcols)
				map_expr
				0
				false)))))

/* One outer native producer owns statement undo and every source/sink callback.
Targets are existing physical native-handle expressions, never SQL-name state
in storage. The nested lambda receives an independently bound invocation. */
(define physical_mutation_producer (lambda (targets descriptor body)
	(list 'with_table_mutation (cons 'list targets)
		(list 'list (car descriptor) (cons 'list (cadr descriptor))) 'tx 'session
		(list 'lambda (list (quote tx)) body))))
(define physical_insert_producer (lambda (body)
	(physical_mutation_producer (list (cadr body)) (list "insert" '()) body)))

(define physical_insert_select_count (lambda (plan insert_expr) (begin
	(define emit_count (symbol "__insert_select_emit_count"))
	(define inserted_var (symbol "__insert_select_inserted"))
	/* SELECT owns row production, not an affected-row reduction. Consume the
	actual INSERT count once after each mutation, outside the stream reducer's
	serial boundary. Preserve that row callback's value for its producer, and
	ignore the producer's independent completion value. No session RMW is safe
	for an unordered producer which fans out across shards. */
	(list (quote stream_window_reduce) 0 -1 (quote +)
		(list (quote lambda) '() 0)
		(list (quote lambda) (list emit_count)
			(list (list (quote lambda) (list (quote resultrow)) plan)
				(list (quote lambda) (list (quote item))
					(list (quote match) insert_expr inserted_var
						(list (quote begin) (list emit_count inserted_var) inserted_var))))))
)))

/* Operation identity is already explicit in logical DML field ownership.
Validate every UNION branch before emitting a single outer native producer. */
(define physical_dml_target_source (lambda (block target_schema target_tbl)
	(if (query_block? block) (begin
		(define target (dml_target_source (qb_sources block) target_schema target_tbl
			(qassoc_get (qb_facts block) 'dml_target_alias nil)))
		(if target target (neumann_fail "build_queryplan" "DML target relation mismatch")))
		(union_block? block) (begin
			(define targets (map (union_branches block) (lambda (branch)
				(physical_dml_target_source branch target_schema target_tbl))))
			(if (empty_list? targets)
				(neumann_fail "build_queryplan" "DML UNION requires a target")
				(find (cdr targets) (lambda (target)
					(not (expression_equal? (source_table_expr target) (source_table_expr (car targets))))) nil)
				(neumann_fail "build_queryplan" "DML UNION branches require one target generation")
				(car targets)))
		(neumann_fail "build_queryplan" "DML target requires a logical block"))))

(define physical_dml_descriptor (lambda (block target_schema target_tbl)
	(if (query_block? block)
		(list (if (empty_list? (coalesceNil (qb_fields block) '())) "delete" "update")
			(extract_assoc (dml_storage_assignments
				(physical_dml_target_source block target_schema target_tbl) (qb_fields block))
				(lambda (name _expr) name)))
		(union_block? block) (begin
			(define events (map (union_branches block) (lambda (branch)
				(physical_dml_descriptor branch target_schema target_tbl))))
			(if (or (empty_list? events) (find events (lambda (event) (not (expression_equal? event (car events)))) nil))
				(neumann_fail "build_queryplan" "DML UNION branches require one operation")
				(car events)))
		(neumann_fail "build_queryplan" "DML operation requires a logical block"))))

(define lower_dml_query_block_core (lambda (block target_schema target_tbl stages)
	(if (and (empty_list? (coalesceNil (qb_fields block) '()))
		(qassoc_get (qb_facts block) 'dml_projection_target false))
		/* The source window/filter owns one initial eligibility domain. Finish
		its actual row-reference RecSet before any deletion can invalidate ORCs. */
		(lower_selected_delete_query_block block target_schema target_tbl)
		(single_source? (qb_sources block))
		(lower_single_source_dml_query_block block target_schema target_tbl)
		(empty_list? (coalesceNil (qb_fields block) '()))
		(lower_selected_delete_query_block block target_schema target_tbl)
		(lower_multi_source_dml_query_block block target_schema target_tbl stages))))

/* Bounded lateral values are a READ producer before they become mutation
input. Keep the normal DML probe exclusion: only this native value barrier may
consume caller-bound scalar-first sources before any target callback exists.
The accepted producer must reduce to its one actual native target source. */
/* A native value barrier may bind one selected target leaf before consuming
its dependent ROW leaf. Keep the authoritative INNER/LEFT tree, real tuple
contract and complete native caller prefix; no scalar-semantics adaptation. */
(define dml_bounded_row_read_profile (lambda (block target_schema target_table) (begin
	(define sources (qb_sources block))
	(define stages (query_block_stage_lookup block))
	(define target (dml_target_source sources target_schema target_table
		(qassoc_get (qb_facts block) 'dml_target_alias nil)))
	(define others (filter sources (lambda (source)
		(not (and (not (nil? target)) (equal? (source_alias source) (source_alias target)))))))
	(if (and (not (nil? target)) (source_is_native_table? target) (not (source_outer? target))
		(equal? (count sources) 2) (single_source? others)
		(first_partition_row_stage? (source_stage_output_stage stages (car others)))
		(scalar_probe_bindings_complete? (source_stage_output_stage stages (car others)) (list target)))
		(begin
			(define source (car others))
			(define tree (query_block_join_plan block sources))
			(match tree
				((symbol join-node) kind left right _predicates)
				(if (and (or (expression_equal? kind 'inner) (expression_equal? kind 'left-outer))
					(equal? (mutation_join_leaf_alias left) (source_alias target))
					(equal? (mutation_join_leaf_alias right) (source_alias source))
					(equal? (source_outer? source) (expression_equal? kind 'left-outer)))
					(list target source (source_stage_output_stage stages source) tree left right kind) nil)
				_ nil)) nil))))

(define dml_bounded_source_read_block (lambda (block target_schema target_table) (begin
	(define sources (qb_sources block))
	(define stages (query_block_stage_lookup block))
	(define target (dml_target_source sources target_schema target_table
		(qassoc_get (qb_facts block) 'dml_target_alias nil)))
	(define row_profile (dml_bounded_row_read_profile block target_schema target_table))
	(define bounded (filter sources (lambda (source)
		(scalar_first_stage_output_source? stages source))))
	(if (or (nil? target) (not (source_is_native_table? target))
		(empty_list? (coalesceNil (qb_fields block) '())) (and (nil? row_profile) (empty_list? bounded))
		(not (empty_list? (qb_group block))) (not (nil? (qb_having block)))
		(query_block_has_aggregates? block) (not (empty_list? (qb_order block)))
		(query_limit_active? (qb_offset block) (qb_limit block))
		(and (nil? row_profile) (not (reduce sources (lambda (supported source) (and supported
			(or (equal? (source_alias source) (source_alias target))
				(scalar_first_stage_output_source? stages source)))) true)))) nil
		((if (nil? row_profile) (lambda (read) (query_block_with_scalar_first_probes_using stages read))
			(lambda (read) read))
			(make_query_block (qb_schema block) sources (qb_fields block) (qb_where block)
				(qb_group block) (qb_having block) (qb_order block) (qb_limit block) (qb_offset block)
				(qb_hidden block) (qb_stages block)
				/* This local copy is consumed ONLY by the immutable value producer.
				The original mutation block and every ordinary DML guard stay intact. */
				(qassoc_set (qb_facts block) 'dml false)))))))

(define lower_frozen_dml_update_source (lambda (block target_schema target_table) (begin
	(define sources (qb_sources block))
	(define row_profile (if (single_source? sources) nil
		(dml_bounded_row_read_profile block target_schema target_table)))
	(if (or (single_source? sources) (not (nil? row_profile))) true
		(neumann_fail "build_queryplan" "bounded mutation source must close over its native target"))
	(define target (if (nil? row_profile) (car sources) (car row_profile)))
	(if (and (source_is_native_table? target) (not (source_outer? target))
		(equal? (source_schema target) target_schema) (equal? (source_relation target) target_table)) true
		(neumann_fail "build_queryplan" "bounded mutation source lost its native target"))
	(define alias (source_alias target))
	(define assignments (dml_storage_assignments target (qb_fields block)))
	(define condition (dml_preserve_driver_membership_probe target_schema (coalesceNil (qb_where block) true)))
	(define values (extract_assoc assignments (lambda (_name expression) expression)))
	(define stages (query_block_stage_lookup block))
	(define default_alias alias)
	(define proven (if (nil? row_profile) true (begin
		(define mutation_session (qassoc_get (qb_facts block) 'mutation_planning_session
			(planner_context_session (qb_facts block))))
		(dml_record_comparison_declaration_guards
			(qassoc_get (qb_facts block) 'comparison-declarations '()) mutation_session)
		(ordered_join_sources_are_unique_lookups_acc sources default_alias stages
			(combine_where_terms (source_join_exprs sources) condition)
			(list target) (list (cadr row_profile)) mutation_session true
			(qassoc_get (qb_facts block) 'comparison-contracts '()) (qb_facts block)))))
	(if (not proven) (dml_unproven_joined_target_expr target) (begin
		(if (nil? row_profile) true (begin
			(define bound_columns (dml_joined_bound_target_columns sources default_alias alias stages condition))
			(if (reduce (extract_assoc assignments (lambda (name _expression) name)) (lambda (safe name)
				(and safe (not (contains? bound_columns name)))) true) true
				(neumann_fail "build_queryplan" "joined UPDATE cannot change its target join columns yet"))))
		(define needed (if (nil? row_profile) (cons condition values)
			(merge (list (cons condition values) (source_join_exprs sources)
				(logical_source_input_exprs stages (cadr row_profile))
				(map (join_optimizer_tree_predicates (nth row_profile 3)) join_order_pred_expr)))))
		(define choice (if (nil? row_profile)
			(list 'if (lower_column_expr_for_alias target condition)
				(cons 'list (map_assoc assignments (lambda (_name expression)
					(lower_column_expr_for_alias target expression)))) nil)
			(begin
				(define source (cadr row_profile))
				(define tree (nth row_profile 3))
				(define target_leaf (nth row_profile 4))
				(define row_leaf (nth row_profile 5))
				(define root_condition (combine_where
					(condition_without_join_tree_predicates condition tree)
					(join_optimizer_node_condition (nth tree 4))))
				(define parts (physical_partition_condition default_alias target (list source) root_condition))
				(define target_condition (combine_where (source_join_expr target)
					(combine_where (join_optimizer_node_condition (join_optimizer_leaf_predicates target_leaf))
						(car parts))))
				(define row_values (cons 'list (map_assoc assignments (lambda (_name expression)
					(lower_column_expr_for_join sources default_alias expression)))))
				(define context (join_scan_probe_context tree sources nil stages
					(planner_context_session (qb_facts block)) (planner_context_tx (qb_facts block))))
				(define produced (build_first_partition_join_leaf_using_recipe sources source row_leaf '()
					default_alias (combine_where (cadr parts) (nth parts 2)) row_values '() stages
					(list 'pipeline) context
					(lambda (remaining expression _order)
						(if (equal? (coalesceNil remaining true) true) expression
							(list 'if (lower_column_expr_for_join_truth_context sources default_alias remaining nil)
								expression nil)))
					(expression_equal? (nth row_profile 6) 'left-outer) (nth row_profile 2)))
				(list 'if (lower_column_expr_for_join_truth_context sources default_alias target_condition nil)
					produced nil))))
		(lower_frozen_target_update block target true needed choice))))))

(define lower_dml_query_block_with_stages (lambda (block target_schema target_tbl)
	(lower_query_block_with_union_sources block (lambda (block) (begin
		/* Probe selection owns preparation for every query consumer. Preparing
		all logical stages before that selection can execute a consumed presence
		probe under the wrong domain, then silently reuse its empty carrier. */
		(define source_read (dml_bounded_source_read_block block target_schema target_tbl))
		(define prepared (prepare_simple_query_block_physical_core (coalesceNil source_read block)))
		(define core (nth prepared 1))
		(define mutation (if (nil? source_read)
			(lower_dml_query_block_core core target_schema target_tbl (query_block_stage_catalog core))
			(lower_frozen_dml_update_source core target_schema target_tbl)))
		(define finish (list (list 'lambda (list '__dml_result)
			(cons '!begin (append (nth prepared 2) '__dml_result))) mutation))
		(if (and (empty_list? (nth prepared 0)) (empty_list? (nth prepared 2))) mutation
			(cons '!begin (append (nth prepared 0) finish))))))))

(define lower_multi_target_delete_with_stages (lambda (block target_specs) (begin
	(define prepares (unique_stages_by_id (merge (list (qb_stages block)
		(query_block_invocation_membership_stages block true)))))
	(if (empty_list? prepares)
		(lower_multi_target_delete_query_block block target_specs)
		(begin
			(define stage_lookup (query_block_stage_lookup block))
			(define dependency_graph (stage_dependency_graph stage_lookup))
			(cons (quote begin)
				(merge (list
					(lower_unique_stage_prepares_with_graph dependency_graph stage_lookup prepares)
					(list (lower_multi_target_delete_query_block
						(query_block_without_stages_after_prepare_using stage_lookup block)
						target_specs))))))))))

(define lower_dml_union_block_with_stages (lambda (block target_schema target_tbl)
	(cons (quote begin)
		(map (union_branches block) (lambda (branch)
			(if (not (query_block? branch))
				(neumann_fail "build_queryplan" "DML UNION branch lowering expects query-block branches")
				(lower_dml_query_block_with_stages branch target_schema target_tbl)))))))

(define projection_titles (lambda (fields)
	(match (coalesceNil fields '())
		(cons title (cons _expr rest)) (cons title (projection_titles rest))
		_ '())))

/* The SQL compiler is the sole owner of result shape. Protocol frontends use
these titles instead of inspecting or reparsing the original SQL text. Expand
stars through the same catalog-aware path used by physical lowering. */
(define queryplan_result_titles (lambda (query)
	(match query
		/* Metadata can precede binding; consume legacy source syntax through
		the common normalizer, including UNION branch title ownership. */
		'(_schema _sources _fields _where _group _having _order _limit _offset)
		(queryplan_result_titles (normalize_query_ast query))
		((symbol union_all) _branches _order _limit _offset)
		(queryplan_result_titles (normalize_query_ast query))
		((symbol union_distinct) _branches _order _limit _offset)
		(queryplan_result_titles (normalize_query_ast query))
		((symbol query-block) _schema sources fields _where _group _having _order _limit _offset _hidden _stages _facts)
		(projection_titles (logical_relation_fields query '()))
		((symbol union-block) _mode branches _order _limit _offset _facts)
		(match branches
			(cons first_branch _rest) (filter (queryplan_result_titles first_branch)
				(lambda (title) (not (has? (qassoc_get _facts (quote hidden-output) '()) title))))
			_ '())
		_ '())))

(define projection_exprs (lambda (fields)
	(match (coalesceNil fields '())
		(cons _title (cons expr rest)) (cons expr (projection_exprs rest))
		_ '())))

(define projection_with_titles (lambda (titles exprs)
	(match (coalesceNil titles '())
		(cons title title_rest) (match (coalesceNil exprs '())
			(cons expr expr_rest) (cons title (cons expr (projection_with_titles title_rest expr_rest)))
			_ (neumann_fail "build_queryplan" "UNION branch column count mismatch"))
		_ (if (empty_list? (coalesceNil exprs '()))
			'()
			(neumann_fail "build_queryplan" "UNION branch column count mismatch")))))

(define union_align_branch_fields (lambda (branch titles width)
	(match branch
		((symbol union-block) mode branches order limit offset facts)
		(make_union_block mode (map branches (lambda (child)
			(union_align_branch_fields child titles width))) order limit offset facts)
		(cons (symbol query-block) _tail) (begin
			(if (not (equal? (count (qb_fields branch)) width))
				(neumann_fail "build_queryplan" "UNION branch column count mismatch")
				true)
			(make_query_block
				(qb_schema branch)
				(qb_sources branch)
				(projection_with_titles titles (projection_exprs (qb_fields branch)))
				(qb_where branch)
				(qb_group branch)
				(qb_having branch)
				(qb_order branch)
				(qb_limit branch)
				(qb_offset branch)
				(qb_hidden branch)
				(qb_stages branch)
				(qb_facts branch)))
		_ (neumann_fail "build_queryplan" "UNION branch lowering expects query-block or union-block branches"))))

(define projection_index_by_title (lambda (titles title)
	(reduce (produceN (count titles)) (lambda (found i)
		(if (not (nil? found))
			found
			(if (equal?? (nth titles i) title) i nil)))
		nil)))

(define union_order_position (lambda (titles expr)
	(match expr
		((symbol get_column) _tblvar _tbl_ignorecase col _col_ignorecase) (projection_index_by_title titles col)
		((quote get_column) _tblvar _tbl_ignorecase col _col_ignorecase) (projection_index_by_title titles col)
		_ (if (and (number? expr) (and (> expr 0) (<= expr (count titles))))
			(- expr 1)
			nil))))

(define union_order_positions (lambda (titles order_items)
	(map (coalesceNil order_items '()) (lambda (item)
		(match item
			'(expr _dir) (begin
				(define pos (union_order_position titles expr))
				(if (nil? pos)
					(neumann_fail "build_queryplan" "UNION ALL ORDER BY column not found")
					pos))
			_ (neumann_fail "build_queryplan" "malformed UNION ORDER BY item"))))))

(define union_order_relations (lambda (order_items)
	/* UNION branches share one merge relation. Until the logical UNION model
	carries result-column collation metadata, use the canonical binary factory
	relation rather than letting individual storage scans infer incompatible
	per-branch callbacks. */
	(order_relations_default order_items)))

(define union_ordered_branch_supported? (lambda (branch)
	(and (query_block? branch)
		(single_source? (qb_sources branch))
		(source_is_native_table? (car (qb_sources branch)))
		/* A native ordered scan emits real source rows only. An optional
		sole source also owns the implicit caller's unmatched NULL row, so
		it must use the existing complete-branch producer before merging. */
		(not (source_outer? (car (qb_sources branch))))
		(empty_list? (qb_stages branch))
		(empty_list? (qb_group branch))
		(nil? (qb_having branch))
		(not (query_block_has_aggregates? branch))
		(empty_list? (qb_order branch))
		(nil? (qb_limit branch))
		(nil? (qb_offset branch)))))

(define grouped_union_branch? (lambda (branch)
	(and (query_block? branch)
		(and (single_source? (qb_sources branch))
			(and (empty_list? (qb_stages branch))
				(and (empty_list? (qb_order branch))
					(and (nil? (qb_limit branch))
						(and (nil? (qb_offset branch))
							(or (not (empty_list? (qb_group branch)))
								(or (not (nil? (qb_having branch)))
									(query_block_has_aggregates? branch)))))))))))

(define grouped_union_branch_stream_plan (lambda (branch position)
	(begin
		(define src (car (qb_sources branch)))
		(if (not (source_is_base_table? src))
			nil
			(begin
				(define stage (physical_group_for_block branch (make_group_stage_for_block branch src position)))
				(define final_block (group_stage_final_block (group_stage_lowering_catalog stage) stage (group_stage_final_extra_sources stage)))
				(if (union_ordered_branch_supported? final_block)
					(list (list (lower_group_stage_prepare_using (list stage) (list stage) stage true nil)) final_block nil)
					nil))))))

(define join_direct_column_pair (lambda (driver lookup left right)
	(begin
		(define lookup_left (direct_column_name_for_alias lookup left))
		(define driver_right (direct_column_name_for_alias driver right))
		(if (and (not (nil? lookup_left)) (not (nil? driver_right)))
			(list lookup_left driver_right)
			(begin
				(define lookup_right (direct_column_name_for_alias lookup right))
				(define driver_left (direct_column_name_for_alias driver left))
				(if (and (not (nil? lookup_right)) (not (nil? driver_left)))
					(list lookup_right driver_left)
					nil))))))

(define union_semijoin_equal_parts (lambda (driver lookup expr)
	(match expr
		((symbol equal??) left right) (join_direct_column_pair driver lookup left right)
		((quote equal??) left right) (join_direct_column_pair driver lookup left right)
		_ nil)))

(define scan_join_order_text_key? (lambda (src col)
	(begin
		(define declaration (source_storage_column_declaration src col))
		(if (nil? declaration) false
			(sql_text_type? (toUpper (coalesceNil (declaration "RawType") "")))))))

/* Native tuple lookup uses exact equality and rejects NULL keys. For
null-safe equality, a single non-null side excludes the only extra match,
NULL against NULL. Both operands must be direct storage columns. */
(define scan_join_order_equal_parts (lambda (driver lookup expr)
	(match expr
		((symbol equal?) left right)
		(begin
			(define pair (join_direct_column_pair driver lookup left right))
			(if (nil? pair) nil
				(if (or (source_storage_column_guaranteed_nonnull? lookup (car pair))
					(source_storage_column_guaranteed_nonnull? driver (cadr pair)))
					pair nil)))
		((quote equal?) left right) (scan_join_order_equal_parts driver lookup
			(list (symbol "equal?") left right))
		_ (begin
			(define pair (union_semijoin_equal_parts driver lookup expr))
			(if (nil? pair) nil
				(if (and (scan_join_order_text_key? driver (cadr pair))
					(scan_join_order_text_key? lookup (car pair)))
					(append pair "unicode-simple-fold") pair))))))

(define union_semijoin_join_entry (lambda (driver lookup branch)
	(reduce (merge (list
		(split_and_terms (coalesceNil (source_join_expr lookup) true))
		(split_and_terms (coalesceNil (qb_where branch) true)))) (lambda (found term)
			(if (not (nil? found))
				found
				(begin
					(define parts (union_semijoin_equal_parts driver lookup term))
					(if (nil? parts) nil (list parts term)))))
		nil)))

(define union_semijoin_branch_stream_plan_ordered (lambda (branch)
	(begin
		(define sources (qb_sources branch))
		(if (not (equal? (count sources) 2))
			nil
			(begin
				(define driver (car sources))
				(define lookup (cadr sources))
				(define default_alias (qassoc_get (qb_facts branch) (quote default_alias) (source_alias driver)))
				(define join_entry (union_semijoin_join_entry driver lookup branch))
				(define join_parts (if (nil? join_entry) nil (nth join_entry 0)))
				(define join_predicate (if (nil? join_entry) nil (nth join_entry 1)))
				(define remaining_where (combine_where_terms
					(filter (split_and_terms (coalesceNil (qb_where branch) true)) (lambda (term)
						(not (equal? term join_predicate))))
					true))
				(define visible_exprs (merge (list
					(extract_assoc (qb_fields branch) (lambda (_title expr) expr))
					(list remaining_where)
					(extract_assoc (qb_hidden branch) (lambda (_title expr) expr)))))
				(define lookup_unused (not (reduce visible_exprs (lambda (used expr)
					(or used (expr_refs_sources? default_alias (list lookup) expr))) false)))
				(define lookup_keys (prejoin_primary_key_columns lookup))
				(if (not (and
					lookup_unused
					(not (source_outer? driver))
					(not (source_outer? lookup))
					(equal? (coalesceNil (source_join_expr driver) true) true)
					(not (nil? join_parts))
					(equal? (count lookup_keys) 1)
					(equal? (car lookup_keys) (car join_parts))))
					nil
					(begin
						(define rewritten (make_query_block
							(qb_schema branch)
							(list (source_with_join_expr driver nil))
							(qb_fields branch)
							remaining_where
							(qb_group branch)
							(qb_having branch)
							(qb_order branch)
							(qb_limit branch)
							(qb_offset branch)
							(qb_hidden branch)
							(qb_stages branch)
							(qb_facts branch)))
						(define lookup_recset (compile_scan_plan (quote scan_recset)
							(physical_query_tx_symbol)
							(source_table_expr lookup)
							(quoted_runtime_list '())
							(list (quote lambda) '() true)))
						(define driver_recset (list (quote recset_project_join)
							(physical_query_tx_symbol)
							lookup_recset
							(quoted_runtime_list (list (car join_parts)))
							(source_table_expr driver)
							(quoted_runtime_list (list (cadr join_parts)))))
						(if (union_ordered_branch_supported? rewritten)
							(list '() rewritten driver_recset)
							nil))))))))

(define union_semijoin_branch_with_sources (lambda (branch sources)
	(make_query_block
		(qb_schema branch)
		sources
		(qb_fields branch)
		(qb_where branch)
		(qb_group branch)
		(qb_having branch)
		(qb_order branch)
		(qb_limit branch)
		(qb_offset branch)
		(qb_hidden branch)
		(qb_stages branch)
		(qb_facts branch))))

(define union_semijoin_branch_stream_plan (lambda (branch)
	(begin
		(define sources (qb_sources branch))
		(if (not (equal? (count sources) 2))
			nil
			(begin
				(define ordered (union_semijoin_branch_stream_plan_ordered branch))
				(if (not (nil? ordered))
					ordered
					(union_semijoin_branch_stream_plan_ordered
						(union_semijoin_branch_with_sources branch
							(list (cadr sources) (car sources))))))))))

(define prejoined_union_branch_stream_plan (lambda (branch position)
	(begin
		/* Certify grouping against the original native inputs before their
		PK identities are replaced by the one physical prejoin source. */
		(define grouping (if (or (not (empty_list? (qb_group branch)))
			(not (nil? (qb_having branch))) (query_block_has_aggregates? branch))
			(make_group_stage_for_query_block branch '()) nil))
		(define prejoin (physical_prejoin_plan branch grouping))
		(define prepare (nth prejoin 0))
		(define rewritten (nth prejoin 1))
		(define stream (if (union_ordered_branch_supported? rewritten)
			(list '() rewritten nil)
			(if (grouped_union_branch? rewritten)
				(grouped_union_branch_stream_plan rewritten position)
				nil)))
		(if (nil? stream)
			nil
			(list (cons prepare (nth stream 0)) (nth stream 1) (nth stream 2))))))

(define row_number_union_branch_stream_plan (lambda (branch)
	(begin
		(define cataloged (query_block_with_full_stage_catalog branch))
		(define stages (qb_stages cataloged))
		(if (not (and (equal? (count stages) 1) (row_number_stage? (car stages))))
			nil
			(begin
				(define stage_lookup (query_block_stage_lookup cataloged))
				(define dependency_graph (stage_dependency_graph stage_lookup))
				(define prepared (query_block_without_stages_after_prepare_using stage_lookup cataloged))
				(if (union_ordered_branch_supported? prepared)
					(list
						(merge (list
							(lower_unique_stage_prepares_with_graph dependency_graph stage_lookup stages)
							(lower_stage_materialize_all stages)))
						prepared
						nil)
					nil))))))

(define prepared_union_branch_stream_plan (lambda (branch)
	(begin
		(define prepared (prepare_simple_query_block_physical_core
			(query_block_with_full_stage_catalog branch)))
		(define core_block (nth prepared 1))
		(if (and (empty_list? (nth prepared 2))
			(union_ordered_branch_supported? core_block))
			(list (nth prepared 0) core_block nil)
			nil))))

(define union_ordered_branch_stream_plan (lambda (branch position)
	(begin
		(define plan (if (not (query_block? branch))
			nil
			(if (union_ordered_branch_supported? branch)
				(prepared_union_branch_stream_plan branch)
				(begin
					(define semijoin (union_semijoin_branch_stream_plan branch))
					(if (not (nil? semijoin))
						semijoin
						(if (physical_prejoin_supported? branch)
							(prejoined_union_branch_stream_plan branch position)
							(if (grouped_union_branch? branch)
								(grouped_union_branch_stream_plan branch position)
								(begin
									(define row_number (row_number_union_branch_stream_plan branch))
									(if (not (nil? row_number))
										row_number
										(prepared_union_branch_stream_plan branch))))))))))
		/* A simple branch can retain a membership marker whose admitted
		implementation is driver-based rather than a projected RecSet.
		Certify this fast consumer once, retaining the exact carrier AST. */
		(if (nil? plan) nil (begin
			(define core (nth plan 1))
			(define src (car (qb_sources core)))
			(define condition (combine_where (qb_where core) (source_join_expr src)))
			(define branch_memberships (driver_memberships_for_source src condition))
			(define branch_bindings (membership_recset_bindings src branch_memberships))
			(if (equal? (count branch_memberships) (count branch_bindings))
				(list (nth plan 0) core (nth plan 2) branch_bindings)
				nil))))))

(define union_sort_column_for_alias (lambda (src expr)
	(scan_order_sort_column_for_alias src expr)))

(define union_ordered_scan_spec (lambda (branch titles order_positions table_override membership_bindings)
	(begin
		(if (not (union_ordered_branch_supported? branch))
			(neumann_fail "build_queryplan" "UNION ALL ORDER BY requires simple single-source branches")
			true)
		(define src (car (qb_sources branch)))
		(if (not (source_is_base_table? src))
			(neumann_fail "build_queryplan" "UNION ALL ORDER BY requires base table branches")
			true)
		(define alias (source_alias src))
		(define fields (qb_fields branch))
		(define exprs (projection_exprs fields))
		(define condition (combine_where (qb_where branch) (source_join_expr src)))
		(define memberships (driver_memberships_for_source src condition))
		(if (not (equal? (count memberships) (count membership_bindings)))
			(neumann_fail "build_queryplan" "streamed UNION membership requires a RecSet carrier")
			true)
		(define bound_memberships (map membership_bindings (lambda (binding) (nth binding 0))))
		(define filter_condition (replace_driver_membership_markers src condition bound_memberships))
		(define order_exprs (map order_positions (lambda (pos) (nth exprs pos))))
		(define filtercols (merge_unique (list
			(if (empty_list? membership_bindings) '() (list "$recset_contains"))
			(extract_columns_for_alias src filter_condition))))
		(define outputcols (merge_unique (map exprs (lambda (expr) (extract_columns_for_alias src expr)))))
		(define sortcols (map order_exprs (lambda (expr) (union_sort_column_for_alias src expr))))
		(define sort_input_cols (merge_unique (map order_exprs (lambda (expr) (extract_columns_for_alias src expr)))))
		(define mapcols (merge_unique (list outputcols sort_input_cols)))
		(define filter_expr (list (quote lambda)
			(map filtercols (lambda (col) (scan_callback_symbol_for_alias alias col)))
			(lower_column_expr_for_alias src filter_condition)))
		(define map_expr (list (quote lambda)
			(cons (quote __scan_acc) (map mapcols (lambda (col) (symbol (concat alias "." col)))))
			(list (quote resultrow)
				(cons (quote list) (merge (map (produceN (count titles)) (lambda (i)
					(list (nth titles i) (lower_column_expr_for_alias src (nth exprs i))))))))))
		(list
			(coalesceNil table_override (source_scan_table_expr src condition))
			filtercols
			filter_expr
			sortcols
			mapcols
			map_expr
			membership_bindings))))

/* ORDER positions are plan constants. Emit their lexicographic comparison
once rather than walking position/relation lists on every comparison. */
(define union_materialized_compare_body (lambda (positions relations)
	(match (list positions relations)
		'((cons position rest_positions) (cons relation rest_relations))
		(begin
			(define slot (+ (* position 2) 1))
			(list (quote begin)
				(list (quote define) (quote __union_left_value)
					(list (quote nth) (quote __union_left) slot))
				(list (quote define) (quote __union_right_value)
					(list (quote nth) (quote __union_right) slot))
				(list (quote if)
					(list relation (quote __union_left_value) (quote __union_right_value)) true
					(list (quote if)
						(list relation (quote __union_right_value) (quote __union_left_value)) false
						(union_materialized_compare_body rest_positions rest_relations)))))
		_ false)))

/* A branch-local window must complete before the set's final ordering.
Retain every completed row in a native scratch relation; the set window then
uses the same invocation-local storage sort as other physical order barriers. */
(define lower_union_all_ordered_materialized (lambda (block titles width order_positions result_consumer)
	(begin
		(define id (concat "__union_materialized_" (physical_union_identity block)))
		(define schema (logical_relation_schema block))
		(define row (symbol (concat id "_row")))
		(define emit (symbol (concat id "_emit")))
		(define target (symbol (concat id "_table")))
		(define names (map (produceN (intdiv width 2)) (lambda (i) (concat "v" i))))
		(define params (map names (lambda (column) (symbol (concat id "_" column)))))
		(define unordered (make_union_block (quote all)
			(map (union_branches block) (lambda (branch)
				(union_align_branch_fields branch titles width)))
			'() nil nil (union_facts block)))
		(define sorted (compile_result_scan_plan result_consumer (list 'scan_order (physical_query_tx_symbol) target
			(quoted_runtime_list '()) (list 'lambda '() true)
			(quoted_runtime_list (map order_positions (lambda (position) (nth names position))))
			(cons 'list (union_order_relations (union_order block))) 0
			(coalesceNil (union_offset block) 0) (coalesceNil (union_limit block) -1)
			(quoted_runtime_list names)
			(list 'lambda (cons '__scan_acc params)
				(list 'resultrow (cons 'list (merge (mapIndex titles
					(lambda (i title) (list title (nth params i)))))))) nil false)))
		(materialize_order_input schema names emit row target
			(lower_union_all_successive unordered nil) sorted result_consumer))))

/* Generic ordered branch producers preserve complete-row multiplicity.
The merge owns only bounded batches; each branch retains the existing order
lowering and any genuinely necessary branch-local order barrier. */
(define union_ordered_producer_supported? (lambda (branch)
	(and (query_block? branch)
		(and (empty_list? (qb_order branch))
			(and (nil? (qb_limit branch)) (nil? (qb_offset branch)))))))

(define lower_union_all_ordered_producers (lambda (block titles width order_positions result_consumer)
	(begin
		(define relations (union_order_relations (union_order block)))
		(define producers (map (union_branches block) (lambda (raw_branch)
			(begin
				(define branch (union_align_branch_fields raw_branch titles width))
				(define exprs (projection_exprs (qb_fields branch)))
				(define ordered (make_query_block (qb_schema branch) (qb_sources branch)
					(qb_fields branch) (qb_where branch) (qb_group branch) (qb_having branch)
					(map (produceN (count order_positions)) (lambda (i)
						(list (nth exprs (nth order_positions i)) (nth relations i))))
					nil nil (qb_hidden branch) (qb_stages branch) (qb_facts branch)))
				(list (quote lambda) (list (quote __union_emit))
					(list (quote begin)
						(list (quote set) (quote resultrow) (quote __union_emit))
						(lower_query_block_with_stages ordered nil)))))))
		(cons (if (nil? result_consumer) 'scan_order_merge 'scan_order_merge_reduce)
			(merge (list (list (physical_query_tx_symbol)
				(cons (quote list) producers)
				(quoted_runtime_list (map order_positions (lambda (i) (+ (* i 2) 1))))
				(cons (quote list) relations) (coalesceNil (union_offset block) 0)
				(coalesceNil (union_limit block) -1) 'resultrow)
				(if (nil? result_consumer) '()
					(list (result_consumer_reducer result_consumer)
						(scan_plan_initializer (result_consumer_initial result_consumer))))))))))
(define lower_union_all_ordered (lambda (block titles width result_consumer)
	(begin
		(define branches (union_branches block))
		(define aligned (map branches (lambda (branch) (union_align_branch_fields branch titles width))))
		(define order_positions (union_order_positions titles (union_order block)))
		(define plans (mapIndex aligned (lambda (i branch) (union_ordered_branch_stream_plan branch i))))
		(if (reduce plans (lambda (ok plan) (and ok (not (nil? plan)))) true)
			(begin
				(define prepares (merge (map plans (lambda (plan) (nth plan 0)))))
				(define specs (map plans (lambda (plan)
					(union_ordered_scan_spec (nth plan 1) titles order_positions (nth plan 2) (nth plan 3)))))
				(define membership_bindings (merge_unique (map specs (lambda (spec) (nth spec 6)))))
				(define scan_plan (compile_result_scan_plan result_consumer (list (quote scan_order_multi)
					(physical_query_tx_symbol)
					(cons (quote list) (map specs (lambda (spec) (nth spec 0))))
					(cons (quote list) (map specs (lambda (spec) (cons (quote list) (nth spec 1)))))
					(cons (quote list) (map specs (lambda (spec) (nth spec 2))))
					(cons (quote list) (map specs (lambda (spec) (cons (quote list) (nth spec 3)))))
					(cons (quote list) (union_order_relations (union_order block)))
					nil
					nil
					0
					(coalesceNil (union_offset block) 0)
					(coalesceNil (union_limit block) -1)
					(cons (quote list) (map specs (lambda (spec) (cons (quote list) (nth spec 4)))))
					(cons (quote list) (map specs (lambda (spec) (nth spec 5))))
					nil false)))
				(define bound_scan_plan (wrap_membership_recset_bindings membership_bindings scan_plan))
				(if (empty_list? prepares)
					bound_scan_plan
					(cons (quote begin) (merge (list prepares (list bound_scan_plan))))))
			(if (reduce aligned (lambda (ok branch) (and ok (union_ordered_producer_supported? branch))) true)
				(lower_union_all_ordered_producers block titles width order_positions result_consumer)
				(lower_union_all_ordered_materialized block titles width order_positions result_consumer))))))

/* Each branch retains its own duplicate/window scope. Consume its completed
native reduction once, then sum at branch boundaries; no shared row counter or
second producer pass is needed. Empty scalar branches return an empty list,
while result-only callbacks may return nil instead of an affected-row count. */
(define union_internal_titles (lambda (block)
	(match (union_branches block)
		(cons branch _rest) (queryplan_result_titles branch)
		_ '())))

(define lower_union_all_successive (lambda (block result_consumer) (begin
	(define branches (union_branches block))
	(if (empty_list? branches) (result_consumer_initialize result_consumer) (begin
		(define titles (union_internal_titles block))
		(define width (* 2 (count titles)))
		(if (or (not (empty_list? (union_order block)))
			(not (nil? (union_limit block))) (not (nil? (union_offset block))))
			(lower_union_all_ordered block titles width result_consumer)
			(reduce (map branches (lambda (branch) (begin
				(define aligned (union_align_branch_fields branch titles width))
				(define plan (if (query_block? aligned)
					(lower_query_block_with_stages aligned result_consumer) (lower_union_block aligned result_consumer)))
				(if (nil? result_consumer)
					(list 'match plan '__union_branch_result
						(list 'if (list 'number? '__union_branch_result) '__union_branch_result nil))
					plan))))
				(lambda (total branch) (list (if (nil? result_consumer) 'sql_sum_reduce
					(result_consumer_combine result_consumer)) total branch))
				(result_consumer_initialize result_consumer))))))))

/* Hidden sort exports remain in native merge tuples, but only this final
sink publishes SQL-visible fields. The tuple width is bounded by SQL syntax;
this neither stores relation rows nor adds another ordering/window decision. */
(define union_visible_result_plan (lambda (block plan) (begin
	(define hidden (union_hidden_output block))
	(if (empty_list? hidden) plan (begin
		(define titles (union_internal_titles block))
		(define row (symbol "__union_sorted_row"))
		(define output (merge (mapIndex titles (lambda (index title)
			(if (has? hidden title) '()
				(list title (list (quote nth) row (+ (* index 2) 1))))))))
		(list (list (quote lambda) (list (quote resultrow)) plan)
			(list (quote lambda) (list row)
				(list (quote resultrow) (cons (quote list) output)))))))))

/* UNION DISTINCT owns a complete tuple key, not the parent's projected
columns. The logical set node stays intact until this native physical owner;
only its finished unique relation receives the set node's final window. */
(define physical_union_identity (lambda (block)
	(begin
		(define identity (qassoc_get (union_facts block) (quote physical_union_identity) nil))
		/* A retained branch can already carry a previous planning context.
		Only the logical recipe can name both fresh and re-bound branches. */
		(if identity identity (stable_structural_hash (logical_relation_identity_recipe block) true)))))

(define lower_union_distinct_native (lambda (block result_consumer)
	(begin
		(if (empty_list? (union_hidden_output block)) true
			(neumann_fail "build_queryplan" "UNION DISTINCT cannot deduplicate hidden ordering exports"))
		(define alias "__native_union_tuple")
		(define canonical (union_canonical_fields block))
		(define titles (projection_titles canonical))
		(define internal_names (mapIndex titles (lambda (index _title) (concat "__tuple_" index))))
		/* Physical positional names preserve every coordinate even when SQL
		publishes repeated output titles. No value-based surrogate key is used. */
		(define fields (merge (mapIndex titles (lambda (index title)
			(list title (list (quote get_column) alias false (nth internal_names index) false))))))
		(define input (make_union_block (quote all)
			(map (union_branches block) (lambda (branch)
				(union_align_branch_fields branch internal_names (count canonical)))) '() nil nil
			(qassoc_set (union_facts block) (quote alias) alias)))
		(define stage (make_group_stage (concat "union-distinct:" (physical_union_identity block))
			input '() (projection_exprs fields) '() nil fields '() nil nil
			(list (list (quote condition) true)
				(list (quote group-value-collations)
					(mapIndex (projection_exprs fields) (lambda (index expression)
						(list expression (coalesceNil (sql_collation_name (sql_projection_info_at block index '())) "bin"))))))))
		(define ordering (map (coalesceNil (union_order block) '()) (lambda (item)
			(match item
				'(expression direction) (list
					(if (number? expression) (nth (projection_exprs fields) (- expression 1))
						(union_group_output_expr fields expression)) direction)
				_ (neumann_fail "build_queryplan" "malformed UNION ORDER BY item")))))
		(lower_runtime_group_relation nil (logical_relation_schema block) stage '()
			(lambda (table _scope)
				(lower_runtime_group_output stage table fields ordering (union_offset block) (union_limit block) result_consumer)) false))))
(define lower_union_block (lambda (block result_consumer)
	(if (equal? (union_mode block) (quote all))
		(union_visible_result_plan block (lower_union_all_successive block result_consumer))
		(lower_union_distinct_native block result_consumer))))

/* UNION roots retain the catalogs of their query-block branches. Physical
prepare ownership and missing-handle completion must see those stages too. */

/* Physical root metadata uses the existing lowering-catalog transport. A
UNION's branches inherit the same cohort profile; no logical fact is added. */
(define physical_node_lowering_catalog (lambda (node)
	(if (query_block? node) (query_block_lowering_catalog node)
		(if (union_block? node)
			(reduce (union_branches node) (lambda (catalog branch)
				(if (nil? catalog) (physical_node_lowering_catalog branch) catalog)) nil)
			nil))))

(define physical_node_stage_catalog (lambda (node)
	(if (query_block? node)
		(stage_catalog_with_nested (query_block_stage_catalog node))
		(if (union_block? node)
			(unique_stages_by_id
				(merge (map (union_branches node) physical_node_stage_catalog)))
			'()))))

(define physical_node_with_stage_catalog (lambda (node context)
	(if (query_block? node)
		(begin
			(define node (make_query_block
				(qb_schema node)
				(map (qb_sources node) (lambda (src) (begin
					(define relation (source_relation src))
					(if (or (query_block? relation) (union_block? relation))
						(source_with_relation src (physical_node_with_stage_catalog relation context)) src))))
				(qb_fields node) (qb_where node) (qb_group node) (qb_having node)
				(qb_order node) (qb_limit node) (qb_offset node) (qb_hidden node)
				(qb_stages node) (qb_facts node)))
			(define public_input (expression_equal? (lowering_catalog_input_profile context) 'public))
			(define contextual (if (or (nil? context) public_input) node
				(query_block_with_reorder_facts node (list
					(list 'physical_planning_session (lowering_catalog_planning_session context))
					(list 'lowering_catalog
						(lowering_catalog_rebind context (physical_node_stage_catalog node)))))))
			/* The compiler already selected the executing input lifetime.
			A nil context selects public, maintained groups. They need the same
			canonical names and shared preparation as other physical inputs. */
			(query_block_with_full_stage_catalog contextual))
		(if (union_block? node)
			(make_union_block
				(union_mode node)
				(map (union_branches node) (lambda (branch)
					(physical_node_with_stage_catalog branch context)))
				(union_order node) (union_limit node) (union_offset node)
				(union_facts node))
			node))))

/* Physical preparation expands and attaches the canonical stage catalog once,
without emitting runtime operators. Keeping this boundary explicit makes
analysis and emission independently measurable while preserving the normal
build_queryplan contract. */
(define physical_context_children_unchanged? (lambda (original mapped)
	(reduce (mapIndex mapped (lambda (i child) (identical? child (nth original i))))
		(lambda (same current) (and same current)) true)))

(define physical_node_with_planning_context (lambda (node planning_session tx)
	(if (query_block? node) (begin
		(define sources (map (qb_sources node) (lambda (src) (begin
			(define relation (source_relation src))
			(if (or (query_block? relation) (union_block? relation)) (begin
				(define child (physical_node_with_planning_context relation planning_session tx))
				(if (identical? relation child) src (source_with_relation src child)))
				src)))))
		(define facts (qb_facts node))
		(define current (and (identical? (planner_context_session facts) planning_session)
			(identical? (planner_context_tx facts) tx)))
		(if (and current (physical_context_children_unchanged? (qb_sources node) sources))
			node
			(make_query_block (qb_schema node) sources
				(qb_fields node) (qb_where node) (qb_group node) (qb_having node)
				(qb_order node) (qb_limit node) (qb_offset node) (qb_hidden node)
				(qb_stages node)
				(if current facts
					(cons (list 'physical_planning_session planning_session)
						(qassoc_set_without facts 'physical_planning_tx tx 'physical_planning_session))))))
		(if (union_block? node) (begin
			(define branches (map (union_branches node) (lambda (branch)
				(physical_node_with_planning_context branch planning_session tx))))
			(if (physical_context_children_unchanged? (union_branches node) branches) node
				(make_union_block (union_mode node) branches
					(union_order node) (union_limit node) (union_offset node)
					/* Hash the unannotated branches. Compile handles belong only
					to the physical context, never to the set's identity. */
					(qassoc_set (union_facts node) 'physical_union_identity
						(physical_union_identity node)))))
			node))))

/* Physical preparation expands and attaches the canonical stage catalog once,
without emitting runtime operators. Keeping this boundary explicit makes
analysis and emission independently measurable while preserving the normal
build_queryplan contract. */
(define planner_select_input_observations (lambda (planning tx ir context)
	(if (or (nil? planning) (not (nil? tx))) true
		(begin
			(define public (expression_equal? (lowering_catalog_input_profile context) 'public))
			(define caller (or (lowering_catalog_caller_input? context)
				(physical_program_caller_lifetime? (ir_root ir))
				(reduce (physical_node_stage_catalog (ir_root ir)) (lambda (needed stage)
					(or needed (physical_program_caller_lifetime? stage))) false)))
			(if public (planning "__memcp_queryplan_observation_scope"
				(planning "__memcp_queryplan_public_observation_scope"))
				(if caller
					(begin
						(define lifetime (planning "__memcp_queryplan_input_lifetime"))
						(planning "__memcp_queryplan_observation_scope"
							(if (nil? lifetime) (newsession) ((nth lifetime 2))))) true))))))

(define prepare_physical_queryplan (lambda (ir planning_session tx context)
	(begin
		(planner_select_input_observations planning_session tx ir context)
		(require_unnested_node "build_queryplan input" (ir_root ir))
		/* This native handle exists only between physical preparation and emission.
		It never enters the logical IR or the emitted/cached runtime plan. */
		(define contextual_input (if (nil? planning_session) (ir_root ir)
			(physical_node_with_planning_context (ir_root ir) planning_session tx)))
		(define contextual_root (apply_join_optimizer_plan_node contextual_input))
		(make_ir
			(ir_kind ir)
			(physical_node_with_stage_catalog contextual_root context)
			(map (ir_stages ir) apply_join_optimizer_plan_stage)
			(ir_context_of ir)
			(ir_return ir)))))

(define physical_relational_list_collector? (lambda (expr)
	(match expr
		((symbol sort) _input _compare) true
		((quote sort) _input _compare) true
		((symbol slice) _input _start _end) true
		((quote slice) _input _start _end) true
		((symbol merge) ((symbol map) _input _mapper)) true
		((quote merge) ((quote map) _input _mapper)) true
		(cons head tail) (or
			(physical_relational_list_collector? head)
			(reduce tail (lambda (found item)
				(or found (physical_relational_list_collector? item))) false))
		_ false)))

(define require_physical_scan_relations (lambda (plan) (begin
	/* Prove absence using the compiler's quote-aware traversal. A possible
	match still goes through the precise typed operation check. */
	(if (and (> (expression_call_depth plan (list 'sql-typed-operation) 1) 0)
		(sql_typed_operation_present? plan))
		(neumann_fail "build_queryplan" "typed scalar operation survived physical lowering") true)
	(if (physical_relational_list_collector? plan)
		(neumann_fail "build_queryplan" "relational results must remain in storage scans")
		plan))))

(define prepare_binding_key (lambda (expr)
	(match expr
		(list _ _ _) (match expr
			'(((symbol context) "session") key ((symbol once) ((symbol lambda) _params true))) nil
			'(((quote context) "session") key ((quote once) ((quote lambda) _params true))) nil
			'((symbol session) key ((symbol once) ((symbol lambda) _params true))) nil
			'((quote session) key ((quote once) ((quote lambda) _params true))) nil
			'(((symbol context) "session") key ((symbol once) _initializer)) key
			'(((quote context) "session") key ((quote once) _initializer)) key
			'((symbol session) key ((symbol once) _initializer)) key
			'((quote session) key ((quote once) _initializer)) key
			_ nil)
		_ nil)))

(define emitted_prepare_binding_keys (lambda (expr keys)
	(match expr
		(cons head tail) (begin
			(define key (prepare_binding_key expr))
			(if (not (nil? key))
				(set_assoc keys key true)
				(reduce tail (lambda (found item)
					(emitted_prepare_binding_keys item found))
					(emitted_prepare_binding_keys head keys))))
		_ keys)))

(define prepare_call_key (lambda (expr)
	(if (and (list? expr) (equal? (count expr) 3))
		(begin
			(define head (nth expr 0))
			(define target (nth expr 1))
			(if (and
				(expression_equal? head (quote apply))
				(list? target)
				(equal? (count target) 2))
				(begin
					(define session_call (nth target 0))
					(if (or
						(expression_equal? session_call (physical_query_session_symbol))
						(and
							(list? session_call)
							(equal? (count session_call) 2)
							(expression_equal? (nth session_call 0) (quote context))
							(expression_equal? (nth session_call 1) "session")))
						(nth target 1)
						nil))
				nil))
		nil)))

(define emitted_prepare_call_keys (lambda (expr keys)
	(match expr
		((symbol quote) _value) keys
		((quote quote) _value) keys
		(cons head tail) (begin
			(define key (prepare_call_key expr))
			(define found (if (nil? key) keys (set_assoc keys key true)))
			(reduce tail (lambda (acc item)
				(emitted_prepare_call_keys item acc))
				(emitted_prepare_call_keys head found)))
		_ keys)))

/* Carrier consolidation can retain calls through nested consumer paths after
their physical recipe has been merged into another owner. Keep those logical
handles callable without rebuilding the already consolidated carrier. */
(define complete_emitted_prepare_bindings (lambda (catalog plan)
	(if (empty_list? (lowering_catalog_stages catalog))
		plan
		(begin
			(define stages (lowering_catalog_stages catalog))
			/* Without a canonical stage there can be no missing catalog root.
			Do not scan the complete emitted program to prove an empty filter. */
			(define bound_keys (if (empty_list? stages) '() (emitted_prepare_binding_keys plan '())))
			(define called_keys (if (empty_list? stages) '() (emitted_prepare_call_keys plan '())))
			(define missing_roots (filter stages (lambda (stage)
				(begin
					(define key (stage_prepare_key stage))
					(and (has_assoc? called_keys key) (not (has_assoc? bound_keys key)))))))
			(if (empty_list? missing_roots)
				plan
				(cons (quote !begin) (merge (list
					(map missing_roots prepared_stage_binding)
					(list plan)))))))))

(define without_prepare_bindings (lambda (expr keys)
	(match expr
		(cons head tail) (begin
			(define key (prepare_binding_key expr))
			(if (and (not (nil? key)) (has_assoc? keys key))
				true
				(cons (without_prepare_bindings head keys)
					(map tail (lambda (item) (without_prepare_bindings item keys))))))
		_ expr)))

(define prepare_recipe_helper_symbol (lambda (key)
	(symbol (concat "__prepare_recipe_" (fnv_hash key)))))

/* Sharing owns the lexical region containing a recipe. A zero-argument
helper outside a row callback cannot capture that callback's parameters. */
(define prepare_recipe_binding_scope? (lambda (expr)
	(match expr
		(cons head tail) (or
			(or (expression_equal? head (quote quote)) (expression_equal? head quote))
			(or (expression_equal? head (quote lambda)) (expression_equal? head lambda))
			(or (expression_equal? head (quote match)) (expression_equal? head match))
			(or (expression_equal? head (quote match_mut)) (expression_equal? head match_mut)))
		_ false)))

(define prepare_recipe_scope_boundary? (lambda (expr)
	(or (prepare_recipe_binding_scope? expr)
		(match expr
			(cons head tail) (or
				(or (expression_equal? head (quote begin)) (expression_equal? head begin))
				(or (expression_equal? head (quote !begin)) (expression_equal? head !begin))
				(or (expression_equal? head (quote begin_mut)) (expression_equal? head begin_mut)))
			_ false))))

/* Each lambda/sequence/arm is processed at its existing binding owner.
Patterns and quoted values remain data; their apparent prepares are inert. */
(define rewrite_prepare_binding_scopes (lambda (expr) (begin
	/* Normalize only the owning syntax head for matching; emitted heads and
	all operand/frame values remain exactly the originals. */
	(define syntax (match expr
		(cons head tail) (cons
			(if (expression_equal? head quote) (quote quote)
				(expression_equal? head lambda) (quote lambda) head) tail)
		_ expr))
	(match syntax
		((symbol quote) value) expr
		((quote quote) value) expr
		((symbol lambda) params body) (list (car expr) params (deduplicate_lazy_prepare_recipes_scoped body))
		((quote lambda) params body) (list (car expr) params (deduplicate_lazy_prepare_recipes_scoped body))
		((symbol lambda) params body frame) (list (car expr) params (deduplicate_lazy_prepare_recipes_scoped body) frame)
		((quote lambda) params body frame) (list (car expr) params (deduplicate_lazy_prepare_recipes_scoped body) frame)
		(cons head tail) (if (or
			(or (expression_equal? head (quote match)) (expression_equal? head match))
			(or (expression_equal? head (quote match_mut)) (expression_equal? head match_mut)))
			(cons head (map (produceN (count tail)) (lambda (index) (begin
				(define item (nth tail index))
				(if (equal? index 0) (deduplicate_lazy_prepare_recipes_scoped item)
					(or (equal? (mod index 2) 0) (equal? index (- (count tail) 1)))
					(deduplicate_lazy_prepare_recipes_scoped item)
					item)))))
			(prepare_recipe_scope_boundary? expr) (deduplicate_lazy_prepare_recipes_scoped expr)
			(cons (rewrite_prepare_binding_scopes head) (map tail rewrite_prepare_binding_scopes)))
		_ expr))))

(define collect_prepare_binding_occurrences (lambda (expr entries root_scope)
	(match expr
		(cons head tail) (if (and (not root_scope) (prepare_recipe_scope_boundary? expr)) entries (begin
			(define key (prepare_binding_key expr))
			(define accumulated (if (nil? key) entries
				(begin
					(define previous (get_assoc entries key nil))
					(set_assoc entries key (list expr
						(if (nil? previous) 1 (+ (cadr previous) 1)))))))
			(reduce tail (lambda (found item)
				(collect_prepare_binding_occurrences item found false))
				(collect_prepare_binding_occurrences head accumulated false))))
		_ entries)))

(define rewrite_repeated_prepare_bindings (lambda (expr repeated_keys retained_key root_scope)
	(match expr
		(cons head tail) (if (and (not root_scope) (prepare_recipe_scope_boundary? expr)) expr (begin
			(define key (prepare_binding_key expr))
			(if (and (not (nil? key))
				(and (has_assoc? repeated_keys key) (not (equal? key retained_key))))
				(list (get_assoc repeated_keys key))
				(cons
					(rewrite_repeated_prepare_bindings head repeated_keys retained_key false)
					(map tail (lambda (item)
						(rewrite_repeated_prepare_bindings item repeated_keys retained_key false)))))))
		_ expr)))

/* `once` makes repeated lazy prepares runtime-idempotent, but copying their
initializer into every projected field still makes recipe emission and
serialization proportional to initializer size times consumer count. Retain
the call sites (and therefore laziness/braking) while owning each repeated AST
recipe in one zero-argument helper. */
(define deduplicate_lazy_prepare_recipes_scoped (lambda (plan)
	(if (prepare_recipe_binding_scope? plan)
		(rewrite_prepare_binding_scopes plan)
		(begin
			(define scoped_plan (match plan
				(cons head tail) (cons (rewrite_prepare_binding_scopes head) (map tail rewrite_prepare_binding_scopes))
				_ plan))
			(define occurrences (collect_prepare_binding_occurrences scoped_plan '() true))
			(define repeated (filter (extract_assoc occurrences (lambda (key entry)
				(if (> (cadr entry) 1) (list key (car entry)) nil)))
				(lambda (entry) (not (nil? entry)))))
			(if (empty_list? repeated)
				scoped_plan
				(begin
					/* Keep the existing stable name when available. A callback may
					already bind it; use the publisher's ordinary hygienic allocator. */
					(define allocation (reduce repeated (lambda (state entry) (begin
						(define symbols (cadr state))
						(define candidate (prepare_recipe_helper_symbol (car entry)))
						(define helper (if (has? symbols candidate)
							(queryplan_callable_parameter symbols 0) candidate))
						(list (set_assoc (car state) (car entry) helper) (cons helper symbols))))
						(list '() (queryplan_code_symbols scoped_plan))))
					(define repeated_keys (car allocation))
					(define definitions (map repeated (lambda (entry)
						(list (quote define)
							(get_assoc repeated_keys (car entry))
							(list (quote once)
								(list (quote lambda) '()
									(rewrite_repeated_prepare_bindings
										(cadr entry) repeated_keys (car entry) true)))))))
					(define body (rewrite_repeated_prepare_bindings scoped_plan repeated_keys nil true))
					/* A sequence owns its declarations. Insert helpers inside that
					same frame; begin_mut's reserve still runs before entering it. */
					(if (prepare_recipe_scope_boundary? scoped_plan)
						(if (or (expression_equal? (car body) (quote begin_mut))
							(expression_equal? (car body) begin_mut))
							(cons (car body) (cons (cadr body) (merge (list definitions (cdr (cdr body))))))
							(cons (car body) (merge (list definitions (cdr body)))))
						(cons (quote !begin) (merge (list definitions (list body)))))))))))

/* A program with no preparation binding needs neither lexical rewriting nor
occurrence collection. Run this admission walk only at the public boundary,
not at every nested scope, so deeply nested programs retain linear admission. */
(define emitted_prepare_binding? (lambda (expr)
	(match expr
		(cons head tail) (if (scan_source_quote_head? head) false
			(or (and (equal? (count tail) 2)
				(or (not (symbol? head)) (equal? head (quote session)))
				(not (nil? (prepare_binding_key expr))))
				(not (nil? (find expr emitted_prepare_binding? nil)))))
		_ false)))
(define deduplicate_lazy_prepare_recipes (lambda (plan)
	/* A lazy binding always contains an executable once initializer. */
	(if (and (> (expression_call_depth plan (list 'once) 1) 0)
		(emitted_prepare_binding? plan))
		(deduplicate_lazy_prepare_recipes_scoped plan)
		plan)))

(define physical_string_set (lambda (expr strings)
	(if (string? expr)
		(set_assoc strings expr true)
		(match expr
			(cons head tail) (reduce tail (lambda (found item)
				(physical_string_set item found))
				(physical_string_set head strings))
			_ strings))))

(define stage_aggregate_referenced? (lambda (strings stage)
	(reduce (gs_aggregates stage) (lambda (found aggregate)
		(or found (has_assoc? strings (group_stage_aggregate_column stage aggregate))))
		false)))

(define closed_group_prepare_stage? (lambda (catalog dependency_graph stage)
	(and (group_stage? stage)
		(source_is_base_table? (gs_input stage))
		(not (invocation_group_stage? catalog stage))
		(query_result_reusable_using_stages? catalog stage)
		(not (stage_has_residual_outer_refs? stage))
		(reduce (stage_dependency_closure_using_graph dependency_graph stage)
			(lambda (closed dependency)
				(and closed (group_stage? dependency)
					(not (stage_has_residual_outer_refs? dependency)))) true))))

(define shared_prepare_owner_key (lambda (catalog stage)
	(concat "__prepare_carrier_" (fnv_hash (stage_prepare_backbone_signature catalog stage)))))

(define shared_prepare_owner_binding (lambda (dependency_graph catalog stage)
	(list
		(physical_query_session_symbol)
		(shared_prepare_owner_key catalog stage)
		(list (quote once)
			(list (quote lambda) '()
				(list (quote !begin)
					(lower_stage_prepare_using
						(stage_dependency_closure_using_graph dependency_graph stage)
						catalog stage true)
					true))))))

(define shared_prepare_alias_binding (lambda (catalog stage)
	(list
		(physical_query_session_symbol)
		(stage_prepare_key stage)
		(list (quote once)
			(list (quote lambda) '()
				(list (quote apply)
					(list (physical_query_session_symbol) (shared_prepare_owner_key catalog stage))
					(quoted_runtime_list '())))))))

(define closed_group_prepare_consolidation_required? (lambda (catalog)
	(reduce (lowering_catalog_stages catalog)
		(lambda (shared stage)
			(or shared (stage_shared_prepare? stage)))
		false)))

/* Recipe emission is a two-step physical pass: normal lowering records which
lazy stage keys are actually reachable, then this collector emits one closed
initializer owner per canonical carrier and replaces local copies with aliases.
Both AST walks are linear; no pairwise recipe comparison is performed. */
(define consolidate_closed_group_prepares (lambda (catalog plan)
	(if (or (lowering_catalog_caller_input? catalog)
		(not (closed_group_prepare_consolidation_required? catalog)))
		plan
		(begin
			(define stages (lowering_catalog_stages catalog))
			/* Unique carriers already own exactly one initializer. The consolidation
			pass exists only for canonical backbones shared by multiple logical
			stages; without one, its repeated full-plan usage and rewrite walks are
			pure allocation overhead on wide scalar read models. */
			(begin
				(define emitted_keys (emitted_prepare_binding_keys plan '()))
				(define emitted_call_keys (emitted_prepare_call_keys plan '()))
				(define emitted_strings (physical_string_set plan '()))
				(define dependency_graph (stage_dependency_graph catalog))
				(define __shared_eligibility_pass (reduce stages (lambda (__shared_eligibility_state stage)
					(begin
						(define __shared_eligibility_value (closed_group_prepare_stage? catalog dependency_graph stage))
						(define __shared_eligibility_consumer
							(and __shared_eligibility_value
								(has_assoc? emitted_keys (stage_prepare_key stage))))
						(list
							(if __shared_eligibility_consumer (cons stage (car __shared_eligibility_state))
								(car __shared_eligibility_state))
							(cons (list stage __shared_eligibility_value) (cadr __shared_eligibility_state)))))
					(list '() '())))
				(define consumers (reverse (car __shared_eligibility_pass)))
				(define selected_backbones (stage_prepare_backbone_set catalog consumers))
				/* A consumer can read an aggregate column without owning a prepare
				binding. Once a carrier is reachable, collect every compatible column
				requirement for it from the canonical catalog. */
				(define selected (map (filter (reverse (cadr __shared_eligibility_pass)) (lambda (__shared_eligibility_record)
					(begin
						(define stage (car __shared_eligibility_record))
						(and (cadr __shared_eligibility_record)
							(and (has_assoc? selected_backbones (stage_prepare_backbone_signature catalog stage))
								(or (has_assoc? emitted_keys (stage_prepare_key stage))
									(or (has_assoc? emitted_call_keys (stage_prepare_key stage))
										(stage_aggregate_referenced? emitted_strings stage)))))
				))) car))
				(if (empty_list? selected)
					plan
					(begin
						(define carriers (collect_stage_prepares catalog selected))
						(define selected_keys (reduce selected (lambda (keys stage)
							(set_assoc keys (stage_prepare_key stage) true)) '()))
						(cons (quote !begin)
							(merge (list
								(map carriers (lambda (stage)
									(shared_prepare_owner_binding dependency_graph catalog stage)))
								(map selected (lambda (stage) (shared_prepare_alias_binding catalog stage)))
								(list (without_prepare_bindings plan selected_keys))))))))))))

(define physical_plan_uses_query_scope? (lambda (expr)
	(if (or (equal? expr (physical_query_session_symbol))
		(or (equal? expr (physical_query_scope_symbol))
			(equal? expr (physical_query_tx_symbol))))
		true
		(match expr
			((symbol quote) _value) false
			((quote quote) _value) false
			(cons head tail) (or (physical_plan_uses_query_scope? head)
				(reduce tail (lambda (found item)
					(or found (physical_plan_uses_query_scope? item))) false))
			_ false))))

/* A projected scalar truth memo covers a complete decorrelated row domain.
Its producer is therefore query-invariant except for the explicit transaction
and session coordinates, unlike an arbitrary scoped memo or row callback.
Factor only repeated complete recipes, preserving the memo key, lazy call site
and domain. Explicit parameters prevent a helper from capturing a previous
invocation's transaction/session. Presence memo consolidation runs afterwards
and binds its shared booleans outside these helpers. */
/* Keep the projection visible to ordered scan fusion. Only its closed RHS
producer is shared; target and key coordinates must be literal, so moving the
preparation prefix into that producer cannot hide a local binding. A named
native relation may use nil or the helper's explicit query transaction; an
arbitrary captured context is not a fixed coordinate. */
/* Raw reader recipes retain constant identifiers; generated formulas may
carry their literal values. Both are fixed before request binding. */
(define projected_truth_recipe_fixed_boolean? (lambda (expr)
	(or (expression_equal? expr false) (expression_equal? expr true)
		(expression_equal? expr (symbol "false")) (expression_equal? expr (symbol "true")))))

(define projected_truth_recipe_fixed_coordinate? (lambda (expr)
	(match expr
		'(quote _value) true
		'(table schema database_ignorecase tbl table_ignorecase context)
		(and (string? schema) (string? tbl)
			(projected_truth_recipe_fixed_boolean? database_ignorecase)
			(projected_truth_recipe_fixed_boolean? table_ignorecase)
			(or (nil? context) (expression_equal? context (symbol "nil"))
				(expression_equal? context (physical_query_tx_symbol))))
		(cons head tail) (and (equal? head 'list) (reduce tail (lambda (ok item) (and ok (string? item))) true))
		_ (string? expr))))

(define projected_truth_recipe_carrier (lambda (body)
	(match body
		'(recset_project_join tx carrier source_keys target target_keys)
		(if (and (equal? tx (physical_query_tx_symbol))
			(and (projected_truth_recipe_fixed_coordinate? source_keys)
				(and (projected_truth_recipe_fixed_coordinate? target)
					(projected_truth_recipe_fixed_coordinate? target_keys))))
			(list carrier (list source_keys target target_keys)) nil)
		(cons head tail) (if (and (or (expression_equal? head 'begin) (expression_equal? head '!begin))
			(not (empty_list? tail)))
			(begin
				(define parts (projected_truth_recipe_carrier (nth tail (- (count tail) 1))))
				(if (nil? parts) nil
					(list (cons head (append (slice tail 0 (- (count tail) 1)) (car parts))) (cadr parts)))) nil)
		_ nil)))

(define projected_truth_recipe_parts (lambda (expr)
	(match expr
		'(session_symbol "get_or_compute_scoped" scope_symbol key tx_symbol '(lambda params body))
		(if (and (equal? session_symbol (physical_query_session_symbol))
			(and (equal? scope_symbol (physical_query_scope_symbol))
				(and (equal? tx_symbol (physical_query_tx_symbol))
					(and (equal? params (list (physical_query_tx_symbol)))
						(match key
							'(concat prefix _domain) (and (string? prefix) (strlike prefix "__projected_scalar_recset_%"))
							_ false)))))
			(begin
				(define carrier (projected_truth_recipe_carrier body))
				(list (stable_structural_hash (list key body) true)
					(if (nil? carrier) body (car carrier))
					(if (nil? carrier) nil (cadr carrier)))) nil)
		_ nil)))

(define collect_projected_truth_recipes (lambda (expr entries)
	(begin
		(define parts (projected_truth_recipe_parts expr))
		(define found (if (nil? parts) entries
			(begin
				(define prior (get_assoc entries (car parts) nil))
				(set_assoc entries (car parts) (list (cadr parts)
					(if (nil? prior) 1 (+ 1 (cadr prior))))))))
		(match expr
			'(quote _value) found
			(cons head tail) (reduce tail (lambda (acc child)
				(collect_projected_truth_recipes child acc))
				(collect_projected_truth_recipes head found))
			_ found))))

(define projected_truth_recipe_symbol (lambda (key)
	(symbol (concat "__truth_recipe_" key))))

(define rewrite_projected_truth_recipes (lambda (expr repeated retained)
	(begin
		(define parts (projected_truth_recipe_parts expr))
		(if (and (not (nil? parts))
			(and (has_assoc? repeated (car parts)) (not (equal? retained (car parts)))))
			(match expr
				'(session_symbol operation scope key tx_symbol _producer)
				(list session_symbol operation scope key tx_symbol
					(list 'lambda (list (physical_query_tx_symbol))
						(begin
							(define call (list (projected_truth_recipe_symbol (car parts))
								(physical_query_tx_symbol) (physical_query_session_symbol)))
							(define projection (nth parts 2))
							(if (nil? projection) call
								(list 'recset_project_join (physical_query_tx_symbol) call
									(nth projection 0) (nth projection 1) (nth projection 2)))))))
			(match expr
				'(quote _value) expr
				(cons head tail) (cons (rewrite_projected_truth_recipes head repeated retained)
					(map tail (lambda (child) (rewrite_projected_truth_recipes child repeated retained))))
				_ expr)))))

(define deduplicate_projected_truth_recipes (lambda (plan)
	(begin
		(define entries (collect_projected_truth_recipes plan '()))
		(define repeated (reduce_assoc entries (lambda (acc key entry)
			(if (> (cadr entry) 1) (set_assoc acc key (car entry)) acc)) '()))
		(if (empty_list? repeated) plan
			(cons '!begin (merge (list
				(extract_assoc repeated (lambda (key body)
					(list 'define (projected_truth_recipe_symbol key)
						(list 'lambda (list (physical_query_tx_symbol) (physical_query_session_symbol))
							(rewrite_projected_truth_recipes body repeated key)))))
				(list (rewrite_projected_truth_recipes plan repeated nil)))))))))

/* A memo producer can capture an actor or a different transaction.
Only the five-argument session operation passes its explicit tx unchanged
to its single-argument producer. Within that callback reuse a previously
bound presence value, but never move a new evaluation out of the callback.

Bind presence values before factoring projected recipes. Their generated
tx/session parameters would otherwise hide the original invocation.
Keep the recipe definitions inside the resulting lexical scope. */
(define consolidate_query_invariant_presence_memos (lambda (plan)
	(if (equal? (expression_call_depth plan (list (physical_query_session_symbol)) 1) 0) (deduplicate_projected_truth_recipes plan)
		(begin
			(define entries (newsession))
			(entries "values" '())
			(define rewrite (lambda (expr bound forwarded)
				(match expr
					((symbol quote) _value) expr
					((symbol lambda) params body)
					(list 'lambda params (rewrite body (query_invariant_probe_scope bound params) forwarded))
					((symbol lambda) params body arity)
					(list 'lambda params (rewrite body (query_invariant_probe_scope bound params) forwarded) arity)
					((symbol session) "get_or_compute_scoped" ((symbol tx_query) (symbol tx)) key (symbol tx) producer)
					(if (and (string? key) (strlike key "__query_presence_probe_%"))
						(if (and (not (empty_list? bound))
							(reduce (queryplan_code_symbols expr) (lambda (used name)
								(or used (contains? bound name))) false))
							expr
							forwarded (begin
								(define prior (get_assoc (entries "values") key nil))
								(if (nil? prior) expr (cadr prior)))
							(begin
								(define name (symbol (concat "__query_presence_value_" (fnv_hash key))))
								(entries "values" (set_assoc (entries "values") key (list 'define name expr)))
								name))
						(list 'session "get_or_compute_scoped" (physical_query_scope_symbol)
							(rewrite key bound forwarded) 'tx
							(match producer
								((symbol lambda) (list (symbol tx)) body)
								(list 'lambda (list (physical_query_tx_symbol)) (rewrite body bound true))
								_ (rewrite producer bound forwarded))))
					(cons head tail) (cons (rewrite head bound forwarded)
						(map tail (lambda (item) (rewrite item bound forwarded))))
					_ expr)))
			(define body (deduplicate_projected_truth_recipes (rewrite plan '() false)))
			(define values (entries "values"))
			(if (empty_list? values) body
				(cons '!begin (append (extract_assoc values (lambda (_key definition) definition)) body)))))))

/* Fuse only after physical lowering. The carrier keeps its producer and
prepare bindings; no key enumeration or storage artifact enters logical IR. */
(define ordered_keyset_scan_source (lambda (source)
	(match source
		((symbol recset_project_join) tx carrier source_keys target target_keys)
		(list (quote list) target carrier source_keys target_keys
			(list (quote list)
				planner_membership_expression_operation_row_ns
				(+ planner_membership_scan_row_ns planner_membership_expression_operation_row_ns)
				planner_membership_scan_row_ns
				planner_membership_recset_build_row_ns
				planner_membership_ordered_recset_sort_unit_ns))
		'(session_symbol "get_or_compute_scoped" scope_symbol key tx producer)
		(if (and (equal? session_symbol (physical_query_session_symbol))
			(equal? scope_symbol (physical_query_scope_symbol)))
			(match producer
				((symbol lambda) params body)
				(if (equal? params (list tx))
					(begin
						(define replacement (ordered_keyset_scan_source body))
						/* Share the source keys and descriptor, so the ordered operator
						can still compare prefix cursors against target projection.
						The memo keeps its scope, invocation key and explicit transaction.
						Use a distinct identity: other consumers may need the original
						projected RecSet rather than this bounded access descriptor. */
						(if (nil? replacement) nil
							(list session_symbol "get_or_compute_scoped" scope_symbol
								(list (quote concat) "__ordered_keyset:" key) tx
								(list (quote lambda) params replacement))))
					nil)
				_ nil)
			nil)
		(cons head tail) (if (or (expression_equal? head (quote begin)) (expression_equal? head (quote !begin)))
			(begin
				(define replacement (ordered_keyset_scan_source (nth tail (- (count tail) 1))))
				(if (nil? replacement) nil
					(append (slice source 0 (- (count source) 1)) replacement))) nil)
		_ nil)))

/* The source recognizer only converts a projected RecSet, including
one beneath a scope memo or a preparation prefix. */
(define lower_ordered_keyset_scans (lambda (plan)
	(if (equal? (expression_call_depth plan (list 'recset_project_join) 1) 0) plan
		(rewrite_ordered_keyset_scans plan))))

(define rewrite_ordered_keyset_scans (lambda (expr)
	(match expr
		(cons head tail) (if (expression_equal? head (quote quote)) expr
			(begin
				(define children (map tail rewrite_ordered_keyset_scans))
				(define source (if (and (expression_equal? head (quote scan_order)) (>= (count children) 12))
					(ordered_keyset_scan_source (nth children 1)) nil))
				/* An immediately invoked lambda owns executable scans in the
				operator position too. Quoted values remain opaque above. */
				(if (nil? source)
					(cons (if (list? head) (rewrite_ordered_keyset_scans head) head) children)
					(cons (quote scan_order_keys)
						(map (produceN (count children)) (lambda (index)
							(if (equal? index 1) source (nth children index))))))))
		_ expr)))

/* Resolve ordinary literal relations in the invocation that owns the scan,
not in each outer row and never while compiling a reusable plan. Table values
already serialize by logical name and resolve locally when a worker imports a
callback. Generated cache relations must retain their preparation ordering.

Only nonescaping scan callbacks and immediate lambda calls share their caller's
bindings. Every other lambda is an independent execution boundary: in particular,
persisted computors and OnInit recipes must not capture this query's pointers. */
(define physical_table_binding_name (lambda (expr)
	(symbol (concat "__query_table_handle_" (stable_structural_hash (cons (symbol "table") (cdr expr)) true)))))

(define physical_table_binding_head? (lambda (head name value)
	(if (symbol? head) (expression_equal? head (symbol name)) (identical? head value))))

/* Only a table call can introduce a binding. Prune scalar subtrees in both
passes, retaining the source-slot and lexical checks for every candidate. */
(define physical_table_binding_source_heads (list 'table table))

(define physical_table_binding_source? (lambda (expr)
	(match expr
		(cons head (cons schema (cons schema_ci (cons name (cons name_ci transaction)))))
		(and (not (list? head)) (physical_table_binding_head? (expression_syntax head) "table" table) (string? schema) (string? name)
			(not (equal? (substr name 0 1) "."))
			(or (expression_equal? schema_ci false) (expression_equal? schema_ci true))
			(or (expression_equal? name_ci false) (expression_equal? name_ci true))
			/* Keep the native transaction expression with its table binding.
			Only the invocation's tx or nil is invariant across row callbacks. */
			(or (empty_list? transaction)
				(and (equal? (count transaction) 1)
					(or (nil? (car transaction))
						(expression_equal? (car transaction) (physical_query_tx_symbol))))))
		_ false)))

(define physical_table_binding_operators (list scan scan_order scan_order_multi scan_join_order
	scan_recset scan_recmap scan_exists scan_lookup scan_batch scan_order_keys scan_order_batch_accept scan_order_recset))
(define physical_table_binding_operator_names (map '("scan" "scan_order" "scan_order_multi" "scan_join_order"
	"scan_recset" "scan_recmap" "scan_exists" "scan_lookup" "scan_batch" "scan_order_keys" "scan_order_batch_accept" "scan_order_recset") symbol))
(define physical_table_binding_heads (merge (list physical_table_binding_operators physical_table_binding_operator_names)))
(define physical_table_binding_loop? (lambda (head)
	(if (symbol? head) (contains? physical_table_binding_operator_names head)
		(if (list? head) false
			/* Native callable equality is pointer identity. Keep membership inside
			the native list primitive instead of allocating/interpreting one
			Scheme reducer callback for every candidate operator at each AST node. */
			(contains? physical_table_binding_operators head)))))

/* Only native scan input positions need query-local source bindings. Metadata
expressions such as scan_estimate retain their direct planner expression. The
second argument is the input (or input list); RecMap additionally has its target
in argument nine. A list in an input position carries the same source scope. */
(define physical_table_binding_source_slot? (lambda (scan_input recmap input_list index)
	(or input_list (and scan_input (or (equal? index 1) (and recmap (equal? index 8)))))))

/* Normalize scalar operator heads only: an immediate lambda head is a code
subtree which the recursive visit already handles once. Native operators have
identity; their classification does not need structural-expression traversal.
A list-valued callback head is an immediate call, never the lambda symbol;
recognizing its scope must not normalize that entire nested body.

Probe before copying code: complex cache recipes frequently contain no
repeated native scan source. An unchanged plan keeps its existing code graph. */
/* Examine source slots directly, before discarding scalar children. Only a
literal list constructor propagates an input-list slot to its elements. */
(define physical_table_binding_input_needed? (lambda (input)
	(and (list? input) (not (empty_list? input))
		(or (physical_table_binding_source? input)
			(and (not (list? (car input)))
				(physical_table_binding_head? (expression_syntax (car input)) "list" list)
				(not (nil? (find (cdr input) physical_table_binding_input_needed?))))))))

/* The native filter skips scalar leaves without allocating one interpreted
seven-argument recursion frame per argument. Traversal state belongs to actual
code subtrees; source-position checks above retain the original argument slots. */
(define physical_table_binding_needed_children? (lambda (remaining depth loop)
	(match remaining
		(cons child rest)
		(or (physical_table_binding_needed? child
			(+ depth (if (and loop (not (empty_list? child)) (not (list? (car child)))
				(expression_equal? (expression_syntax (car child)) (symbol "lambda"))) 1 0)) loop)
			(physical_table_binding_needed_children? rest depth loop))
		_ false)))

(define physical_table_binding_needed? (lambda (expr depth shared_lambda)
	(if (or (not (list? expr)) (empty_list? expr)
		(equal? (expression_call_depth expr physical_table_binding_source_heads 1) 0)) false
		(begin
			/* Inspect the head directly; probing must not copy each expression
			into a normalized cons merely to classify quote/lambda forms. */
			(define children (filter (cdr expr) list?))
			(define head (if (list? (car expr)) (car expr) (expression_syntax (car expr))))
			/* A source binding always occurs below a code-list child. Literal
			arguments and scalar-only expressions cannot contain one. */
			(if (and (empty_list? children) (not (list? head))) false
				(and (symbol? head) (expression_equal? head (symbol "quote")) (equal? (count expr) 2)) false
				(and (symbol? head) (expression_equal? head (symbol "lambda")) (>= (count expr) 3))
				(begin
					(define params (nth expr 1))
					(physical_table_binding_needed? (nth expr 2)
						(if (and shared_lambda
							(not (or (expression_equal? params (physical_query_tx_symbol))
								(and (list? params) (contains? params (physical_query_tx_symbol)))))) depth 0) false))
				(begin
					(define scan_input (physical_table_binding_loop? head))
					(define loop (or scan_input (and shared_lambda (physical_table_binding_head? head "list" list))))
					(or (and scan_input (> depth 0)
						(or (physical_table_binding_input_needed? (nth expr 2))
							(and (physical_table_binding_head? head "scan_recmap" scan_recmap)
								(physical_table_binding_input_needed? (nth expr 9)))))
						(and (list? (car expr)) (physical_table_binding_needed? (car expr) depth true))
						(physical_table_binding_needed_children? children depth loop))))))))

/* Return rewritten code and its invocation-local definitions together. A lambda
that can escape is rewritten independently and contributes no outer bindings. */
(define physical_table_binding_walk (lambda (expr depth shared_lambda source_slot selected_sources)
	/* match can expose a compiled procedure as lambda data. Its captured
	environment is opaque here, so only traverse actual expression lists. */
	(if (or (not (list? expr)) (empty_list? expr)
		(equal? (expression_call_depth expr physical_table_binding_source_heads 1) 0)) (list expr '())
		(match (cons (if (list? (car expr)) (car expr) (expression_syntax (car expr))) (cdr expr))
			((symbol quote) _value) (list expr '())
			(cons (symbol lambda) (cons params (cons body metadata)))
			/* A callback parameter named tx owns the transaction binding even
			when the callback itself cannot escape. */
			(if (and shared_lambda
				(not (or (expression_equal? params (physical_query_tx_symbol))
					(and (list? params) (contains? params (physical_query_tx_symbol))))))
				(match (physical_table_binding_walk body depth false false selected_sources) '(rewritten sources)
					(list (cons (car expr) (cons params (cons rewritten metadata))) sources))
				(list (cons (car expr) (cons params (cons (bind_physical_table_handles body) metadata))) '()))
			(cons head tail)
			(if (and source_slot (> depth 0) (physical_table_binding_source? expr)
				(or (nil? selected_sources) (contains? selected_sources (physical_table_binding_name expr))))
				(list (physical_table_binding_name expr) (list expr))
				(begin
					(define scan_input (physical_table_binding_loop? head))
					(define input_list (and source_slot (physical_table_binding_head? head "list" list)))
					(define recmap (physical_table_binding_head? head "scan_recmap" scan_recmap))
					(define loop (or scan_input (and shared_lambda (physical_table_binding_head? head "list" list))))
					(define children (cons
						(physical_table_binding_walk (car expr) depth true false selected_sources)
						(mapIndex tail (lambda (index child)
							(physical_table_binding_walk child
								(+ depth (if (and loop (list? child) (not (empty_list? child)) (not (list? (car child)))
									(expression_equal? (expression_syntax (car child)) (symbol "lambda"))) 1 0)) loop
								(physical_table_binding_source_slot? scan_input recmap input_list index) selected_sources)))))
					(list (map children car) (merge (map children cadr)))))
			_ (list expr '())))))

(define bind_physical_table_handles (lambda (plan)
	/* A binding needs a scan inside another scan's callback. Count physical
	call nesting first: independent UNION branches cannot establish that need.
	The full probe still owns lambda scope, source slots and transaction rules. */
	(if (or (< (expression_call_depth plan physical_table_binding_heads 2) 2)
		(not (physical_table_binding_needed? plan 0 false))) plan
		(match (physical_table_binding_walk plan 0 false false nil) '(rewritten sources)
			(if (empty_list? sources) rewritten
				/* Reuse the already-needed bindings in outer scans. Other outer
				sources are resolved once by their scan and need no extra definition. */
				(match (physical_table_binding_walk rewritten 1 false false
					(map sources physical_table_binding_name)) '(complete remaining)
					(begin
						(define bindings (reduce (merge (list sources remaining)) (lambda (acc expr)
							(set_assoc acc (physical_table_binding_name expr) expr)) '()))
						(cons (quote !begin) (append
							(extract_assoc bindings (lambda (name expr) (list (quote define) name expr)))
							complete)))))))))

/* Frontends own descriptors and output adapters. This neutral continuation
contains emitted code only; it is invoked after successful cohort admission
and guards, inside the same invocation lifetime as the producer. A nested
producer can explicitly inherit that already selected physical context. */
(define physical_result_consumer (lambda (context finalize)
	(list 'physical-result-consumer context finalize)))
(define physical_result_context (lambda (consumer)
	(match consumer ((symbol physical-result-consumer) context _finalize) context _ nil)))
(define physical_result_finalize (lambda (consumer context plan)
	(if (nil? consumer) plan
		(match consumer
			((symbol physical-result-consumer) _inherited finalize)
			(if (nil? finalize) plan (finalize plan context))
			_ (consumer plan)))))

/* Existing semantic invocation lifetimes select the caller program. This
metadata walk never classifies literal/parameter domains as caller inputs or
resolves a native handle; all native read authority stays with its operator. */
(define physical_program_caller_lifetime? (lambda (node)
	(if (or (query_block_invocation_scope? node) (scoped_relational_program_stage? node)) true
		(query_block? node)
		(reduce (qb_sources node) (lambda (caller source)
			(or caller (physical_program_caller_lifetime? source))) false)
		(union_block? node)
		(reduce (union_branches node) (lambda (caller branch)
			(or caller (physical_program_caller_lifetime? branch))) false)
		(group_stage? node) (physical_program_caller_lifetime? (gs_input node))
		(or (source_invocation_lifetime? node)
			(local_relation_reference? (source_relation node))) true
		(or (query_block? (source_relation node)) (union_block? (source_relation node)))
		(physical_program_caller_lifetime? (source_relation node))
		false)))

(define emit_physical_queryplan (lambda (ir result_consumer finalizer context) (begin
	(if (and (not (nil? result_consumer)) (not (equal? (ir_return ir) (quote rows))))
		(neumann_fail "build_queryplan" "a final result reduction requires a row-producing query") true)
	(define candidate (if (equal? (ir_return ir) (quote rows)) (semijoin_carrier_spec (ir_root ir)) nil))
	(define carrier (if (nil? candidate) nil
		(begin
			(define cache_name (if (and (nth candidate 5)
				(not (equal? (prejoin_source_table_key (car candidate)) (prejoin_source_table_key (cadr candidate)))))
				(car (semijoin_cached_predicate candidate)) nil))
			(define selected (semijoin_root_preferred? candidate cache_name))
			(planner_record_guard_condition
				(list (quote equal?) (list (quote semijoin_root_preferred?) (quoted_runtime_list candidate) cache_name) selected)
				(planner_context_session (qb_facts (ir_root ir))) "cost") (if selected candidate nil))))
	(define plan (if (not (nil? carrier))
		(lower_semijoin_carrier (ir_root ir) carrier result_consumer)
		(match (ir_return ir)
			(symbol rows) (match (logical_op (ir_root ir))
				(symbol query-block) (lower_query_block_with_cataloged_stages (ir_root ir) result_consumer)
				(symbol union-block) (lower_union_block (ir_root ir) result_consumer)
				_ (neumann_fail "build_queryplan" "unknown logical root"))
			((symbol dml) target_schema target_tbl) (physical_mutation_producer
				(list (source_table_expr
					(physical_dml_target_source (ir_root ir) target_schema target_tbl)))
				(physical_dml_descriptor (ir_root ir) target_schema target_tbl)
				(match (logical_op (ir_root ir))
					(symbol query-block) (lower_dml_query_block_with_stages (ir_root ir) target_schema target_tbl)
					(symbol union-block) (lower_dml_union_block_with_stages (ir_root ir) target_schema target_tbl)
					_ (neumann_fail "build_queryplan" "DML lowering expects a query-block root")))
			((symbol dml-many) target_specs) (match (logical_op (ir_root ir))
				(symbol query-block) (physical_mutation_producer
					(map target_specs (lambda (spec) (begin
						(define source (dml_target_source_for_spec (qb_sources (ir_root ir)) spec))
						(if source (source_table_expr source)
							(neumann_fail "build_queryplan" "DELETE target relation mismatch")))))
					(list "delete" (list))
					(lower_multi_target_delete_with_stages (ir_root ir) target_specs))
				_ (neumann_fail "build_queryplan" "multi-target DELETE lowering expects a query-block root"))
			_ (neumann_fail "build_queryplan" "DML lowering is intentionally not scaffolded yet"))))
	(define emission_catalog (lowering_catalog_rebind (physical_node_lowering_catalog (ir_root ir)) (make_indexed_lowering_catalog
		(physical_node_stage_catalog (ir_root ir)) nil)))
	(define consolidated_plan (consolidate_closed_group_prepares emission_catalog plan))
	(define complete_plan (complete_emitted_prepare_bindings emission_catalog consolidated_plan))
	(define deduplicated_plan (deduplicate_lazy_prepare_recipes complete_plan))
	(define memoized_plan (if (empty_list? (ir_stages ir)) (deduplicate_projected_truth_recipes deduplicated_plan)
		(consolidate_query_invariant_presence_memos deduplicated_plan)))
	(define planning_session (if (query_block? (ir_root ir))
		(planner_context_session (qb_facts (ir_root ir))) nil))
	(define fused_plan (if (or
		(and (not (nil? planning_session))
			(not (nil? (planning_session "__memcp_physical_overrides"))))
		(and (query_block? (ir_root ir))
			(empty_list? (ir_stages ir))
			(<= (count (qb_sources (ir_root ir))) 1)))
		memoized_plan (lower_ordered_keyset_scans memoized_plan)))
	(define input_bound (bind_invocation_scan_sources
		(bind_physical_table_handles (require_physical_scan_relations fused_plan))))
	(define checked (bind_invocation_group_lifetimes input_bound)) (define complete (if (and (not (nil? carrier)) (and
		(not (nth carrier 5))
		(qassoc_get (qb_facts (ir_root ir)) (quote sql_calc_found_rows) false)))
		(list (quote found_rows_result) checked) checked))
	(define deferred (match finalizer
		((symbol physical-result-consumer) _context _finalize) true _ false))
	(define finalized (if deferred complete (if (nil? finalizer) complete (finalizer complete))))
	(define published (publish_queryplan_callables finalized (logical_invocation_input_symbols ir)))
	(if deferred (physical_result_finalize finalizer context published) published))))

(define build_queryplan (lambda (ir)
	(emit_physical_queryplan (prepare_physical_queryplan ir nil nil nil) nil nil nil)))

/* Keep phase ownership explicit. normalize_query_ast inside untangle_query
removes parser-specific spelling before dependent joins are identified; this
wrapper owns neutral query syntax. The SQL binder resolves expression
contracts before its output producer consumes their descriptors.
Decorrelation owns D and all subquery elimination; only then may logical join
ordering run. Storage artifacts begin in build_queryplan. */
(define normalize_sql_syntax (lambda (ast)
	(normalize_query_ast ast)))

(define decorrelate_logical_query (lambda (ast planning_session)
	(untangle_query_term (normalize_sql_syntax ast) nil planning_session)))

/* Aggregate partitioning is an equivalent logical alternative whose only
benefit is reducing repeated stage evaluation. If the common physical
access-path selector already chooses an exact predicate carrier, later
lowering can evaluate the stages against that carrier and fuse the global
count. Partitioning cannot reduce that work and would add a grouped relation.

Run the same selector here rather than recognizing LIKE (or any future hook)
again. It records its normal crossover guard even when aggregate partitioning
wins today, so improved runtime statistics can invalidate that cached choice.
The result is only a choice between equivalent logical trees; no scan or
RecSet node is written into logical IR. */
(define aggregate_pushdown_exact_access_dominates? (lambda (ir planning_session tx)
	(begin
		(define block (ir_root ir))
		(if (or (not (query_block? block))
			(not (aggregate_pushdown_root_shape? block)))
			false
			(begin
				(define driver (car (aggregate_pushdown_base_sources block)))
				(define candidates (scan_access_path_candidates
					driver (qb_sources block)
					(qassoc_get (qb_facts block) (quote default_alias) (source_alias driver))
					(qb_where block) nil planning_session tx))
				(not (nil? (cadr
					(choose_scan_access_path driver candidates planning_session)))))))))

(define optimize_logical_query (lambda (ir planning_session tx)
	(begin
		/* Central column resolution + type/collation annotation. Runs after
		decorrelation has resolved get_column aliases and before logical join
		reordering / physical lowering. Canonicalizes get_column names once here
		instead of at every physical lowering site, records the result column
		types/collations as a query-block fact, and resolves the collation of
		computed text ORDER keys. */
		(define typed_ir (sql_type_annotate_ir ir))
		(annotate_contribution_domains (join_reorder
			(if (aggregate_pushdown_exact_access_dominates? typed_ir planning_session tx)
				typed_ir
				(aggregate_pushdown_logical typed_ir planning_session tx))
			planning_session tx)))))

/* Keep the proof procedure compiled once. Constructing it inside every SQL
compile repeats Scheme closure optimization even when no domain was changed. */
(define parameter_domain_ir_eligible? (lambda (ir)
	(begin
		(define candidate (annotate_contribution_domains (sql_type_annotate_ir ir)))
		(and (or (ir_has_contribution_domain? candidate) (ir_has_invariant_property_cover? candidate))
			(not (ir_has_unproved_query_aggregate? candidate))))))

/* A reusable candidate needs a priced, closed work domain. This initial
profile covers flat native joins and bounded scalar work, not opaque
procedures, grouped carriers or relation-free arbitrary projections. Count the
full Cartesian domain deliberately: parameter selectivity cannot make this
compilation break-even estimate smaller and hide a later specialization. */
/* Scalar work carries (operations byte-work input-byte-keys width width-keys).
Width describes a value, not a row subset. Only native bounded CHAR/VARCHAR,
literals and current scalar inputs can prove text width; opaque values decline.
Every byte term is charged both during candidate choice and at invocation reuse. */
(define parameter_access_merge_work (lambda (profiles)
	(if (reduce profiles (lambda (unknown profile) (or unknown (nil? profile))) false) nil
		(list
			(reduce profiles (lambda (total profile) (+ total (car profile))) 0)
			(reduce profiles (lambda (total profile) (+ total (nth profile 1))) 0.0)
			(merge (map profiles (lambda (profile) (nth profile 2)))) nil '()))))

(define parameter_access_column_width (lambda (sources expr)
	(match expr
		((symbol get_column) alias alias_ci column column_ci) (begin
			(define src (source_for_alias sources nil alias alias_ci))
			(define meta (if (or (nil? src) (not (source_is_native_table? src))) nil
				(source_column_declaration src column column_ci)))
			(if (or (nil? meta) (not (expression_equal? (meta "Computed") false))) nil (begin
				(define type (toUpper (meta "RawType")))
				(define dimensions (coalesceNil (meta "Dimensions") '()))
				(if (and (has? '("CHAR" "VARCHAR") type) (not (empty_list? dimensions))
					(number? (car dimensions)) (> (car dimensions) 0)) (* 4.0 (car dimensions))
					(has? '("BOOL" "BOOLEAN" "BIT" "INT" "INTEGER" "BIGINT" "SMALLINT" "TINYINT"
						"FLOAT" "REAL" "DOUBLE" "DECIMAL" "NUMERIC" "DATE" "DATETIME" "TIMESTAMP") type) 0.0 nil))))
		_ nil)))

/* A binary expression need not be a comparison. Only resolve a shared
collation for an actual order relation, never for arbitrary arguments. */
(define parameter_access_native_relation? (lambda (relation left right sources)
	(and (or (not (nil? (collation_info relation)))
		(match relation (list factory _declared _reverse) (identical? factory collate) _ false))
		(begin
			(define collation (sql_merge_collation
				(sql_info_collation (sql_expr_info sources left))
				(sql_info_collation (sql_expr_info sources right))))
			(define name (if (nil? collation) "bin" (car collation)))
			(or (identical? relation (collate name false))
				(match relation
					(list factory declared reverse) (and (identical? factory collate)
						(expression_equal? declared name) (expression_equal? reverse false))
					_ false))))))

(define parameter_access_comparison_work (lambda (profiles passes)
	(if (reduce profiles (lambda (unknown profile)
		(or unknown (nil? profile) (and (not (nil? profile)) (nil? (nth profile 3))))) false) nil
		(begin
			(define merged (parameter_access_merge_work profiles))
			/* Include NULL/type tests, operator dispatch and Boolean work, not
			just the final native comparison. Byte passes remain explicit. */
			(list (+ 24 (car merged))
				(+ (nth merged 1) (* passes (reduce profiles (lambda (bytes profile) (+ bytes (nth profile 3))) 0.0)))
				(merge (list (nth merged 2) (merge (map (produceN passes) (lambda (_pass)
					(merge (map profiles (lambda (profile) (nth profile 4))))))))) 0.0 '())))))

(define parameter_access_scalar_head (lambda (raw)
	(begin
		(define head (expression_syntax raw))
		(define known (find (list
			(list (quote not) not) (list (quote nil?) nil?) (list (quote string?) string?)
			(list (quote coalesceNil) coalesceNil) (list (quote equal?) equal?) (list (quote equal??) equal??)
			(list (quote <) <) (list (quote >) >) (list (quote <=) <=) (list (quote >=) >=))
			(lambda (pair) (identical? head (cadr pair))) nil))
		(if (nil? known) head (car known)))))

(define parameter_access_scalar_work (lambda (expr sources)
	(begin
		(define input (query_session_read_expr expr))
		(if (and (not (nil? input)) (expression_equal? (car input) (quote session)) (string? (cadr input)))
			(list 1 0.0 '() 0.0 (list (cadr input)))
			(sql_column_ref? expr) (begin
				(define width (parameter_access_column_width sources expr))
				(if (nil? width) nil (list 1 0.0 '() width '())))
			(match expr
				((symbol sql_type_expr) formula _type _collation) (parameter_access_scalar_work formula sources)
				((symbol quote) value) (if (or (nil? value) (string? value) (number? value)
					(expression_equal? value true) (expression_equal? value false))
					(list 0 0.0 '() (if (string? value) (strlen value) 0.0) '()) nil)
				(cons raw_head args) (begin
					(define head (parameter_access_scalar_head raw_head))
					(if (and (or (identical? head regexp_replace) (expression_equal? head (quote regexp_replace)))
						(equal? (count args) 3) (expression_equal? (nth args 1) " +$") (expression_equal? (nth args 2) ""))
						(begin
							(define value (parameter_access_scalar_work (car args) sources))
							(define input_type (sql_info_type (sql_expr_info sources (car args))))
							(if (or (nil? value) (nil? (nth value 3))
								(not (or (sql_text_type? input_type) (equal? input_type "NULL")))) nil
								/* Native regexp_replace compiles its literal pattern per call. */
								(list (+ 2 (car value)) (+ (nth value 1) (nth value 3))
									(merge (list (nth value 2) (nth value 4))) (nth value 3) (nth value 4))))
						(and (or (identical? head equal_collate) (expression_equal? head (quote equal_collate)))
							(equal? (count args) 3) (string? (nth args 2)))
						(parameter_access_comparison_work
							(map (list (car args) (cadr args)) (lambda (part) (parameter_access_scalar_work part sources))) 2)
						(and (or (identical? head sql_compare) (expression_equal? head (quote sql_compare)))
							(equal? (count args) 4) (has? '("equal?" "equal??" "<" ">" "<=" ">=") (nth args 3))
							(parameter_access_native_relation? (nth args 2) (car args) (cadr args) sources))
						(parameter_access_comparison_work
							(map (list (car args) (cadr args)) (lambda (part) (parameter_access_scalar_work part sources)))
							(if (has? '("equal?" "equal??") (nth args 3)) 2 1))
						(and (equal? (count args) 2)
							(parameter_access_native_relation? head (car args) (cadr args) sources))
						(parameter_access_comparison_work (map args (lambda (part) (parameter_access_scalar_work part sources))) 1)
						(and (symbol? head) (has? (list 'equal? 'equal?? '< '> '<= '>=) head) (equal? (count args) 2))
						(parameter_access_comparison_work (map args (lambda (part) (parameter_access_scalar_work part sources))) 2)
						(and (expression_equal? head (quote if)) (not (equal? (count args) 3))) nil
						(and (symbol? head) (has? (list 'and 'or 'not 'if 'equal? 'equal?? '< '> '<= '>= 'nil?
							'string? 'coalesceNil 'sql_is_null 'sql_is_not_null 'sql_not 'sql_and 'sql_or) head))
						(begin
							(define profiles (map args (lambda (part) (parameter_access_scalar_work part sources))))
							(define merged (parameter_access_merge_work profiles))
							(if (nil? merged) nil (begin
								(define values (if (expression_equal? head (quote coalesceNil)) profiles
									(if (and (expression_equal? head (quote if)) (equal? (count profiles) 3)) (cdr profiles) '())))
								(define bounded (reduce values (lambda (known value) (and known (number? (nth value 3)))) true))
								(define truth_inputs (if (expression_equal? head (quote if)) (list (car profiles))
									(if (has? (list 'and 'or 'not 'sql_not 'sql_and 'sql_or) head) profiles '())))
								(list (+ (count args) (car merged))
									(+ (nth merged 1) (reduce truth_inputs (lambda (width value) (+ width (nth value 3))) 0.0))
									(merge (list (nth merged 2) (merge (map truth_inputs (lambda (value) (nth value 4))))))
									(if bounded (reduce values (lambda (width value) (+ width (nth value 3))) 0.0) nil)
									(if bounded (merge (map values (lambda (value) (nth value 4)))) '())))))
						nil))
				_ (if (or (nil? expr) (string? expr) (number? expr)
					(expression_equal? expr true) (expression_equal? expr false))
					(list 0 0.0 '() (if (string? expr) (strlen expr) 0.0) '()) nil))))))

(define parameter_access_input_terms (lambda (keys)
	(begin
		(define counts (newsession))
		(map keys (lambda (key) (counts key (+ 1 (coalesceNil (counts key) 0)))))
		(map (sort (counts) <) (lambda (key) (list key (counts key)))))))

(define parameter_access_input_bytes (lambda (terms session)
	(reduce terms (lambda (total term) (begin
		(define value (session (car term)))
		(if (nil? total) nil
			(string? value) (+ total (* (cadr term) (+ 0.0 (strlen value))))
			(or (nil? value) (number? value) (expression_equal? value true) (expression_equal? value false)) total
			nil))) 0.0)))



/* A reusable candidate needs a priced, closed work domain. This initial
profile covers flat native joins and scalar column/Boolean work, not opaque
procedures, grouped carriers or relation-free arbitrary projections. Count the
full Cartesian domain deliberately: parameter selectivity cannot make this
compilation break-even estimate smaller and hide a later specialization. */
(define parameter_access_matches_root? (lambda (access root)
	(and (expression_equal? (nth access 1) (qb_where root))
		(expression_equal? (nth access 2) (extract_assoc (qb_fields root) (lambda (_title expr) expr)))
		(expression_equal? (nth access 3) (qb_order root))
		(expression_equal? (coalesceNil (nth access 4) 0) (coalesceNil (qb_offset root) 0))
		(expression_equal? (coalesceNil (nth access 5) -1) (coalesceNil (qb_limit root) -1))
		(expression_equal?
			(sort (car access) (lambda (left right) (< (source_alias left) (source_alias right))))
			(sort (qb_sources root) (lambda (left right) (< (source_alias left) (source_alias right))))))))

(define parameter_access_for_root (lambda (ir planning_session)
	(begin
		(define root (ir_root ir))
		(if (or (nil? planning_session) (not (query_block? root))
			(not (empty_list? (ir_stages ir))) (not (empty_list? (qb_group root)))
			(not (empty_list? (qb_hidden root))) (query_block_has_aggregates? root)) nil
			(find (coalesceNil (planning_session "__memcp_queryplan_selected_access_work") '())
				(lambda (access) (parameter_access_matches_root? access root)) nil)))))

(define parameter_access_work_profile (lambda (access)
	(begin
		(define selected (nth access 6))
		(list (quote native-ordered-access)
			(map (car access) (lambda (source) (list (source_schema source) (source_storage_relation source))))
			(nth selected 7) (nth selected 3)))))

(define parameter_access_reuse_work (lambda (profile session tx)
	(begin
		(define statistics (map (nth profile 1) (lambda (source)
			(begin
				(define handle (table (car source) false (cadr source) false tx))
				(if (nil? handle) nil (table_planner_statistics handle))))))
		(define rows (map statistics (lambda (stats) (if (nil? stats) nil (stats "row_count")))))
		(define bytes (parameter_access_input_bytes (nth profile 3) session))
		(if (or (nil? bytes) (not (equal? (count rows) 2))
			(not (reduce rows (lambda (known row) (and known (number? row) (>= row 0))) true))
			(not (reduce statistics (lambda (known stats)
				(and known (if (nil? stats) false (expression_equal? (stats "has_read_program") false)))) true))) nil
			(begin
				(define formula (nth profile 2))
				(define work (ordered_join_antipresence_batch_work (car rows) (cadr rows)
					(car formula) (cadr formula) (nth formula 2) (nth formula 3) bytes))
				(define visited (min (car rows) (/ (car formula) (cadr formula))))
				/* Return both total admission work and additional byte work. */
				(list work (* visited bytes planner_membership_broad_text_match_byte_ns)))))))

(define parameter_plan_work_profile (lambda (ir)
	(begin
		(define root (ir_root ir))
		(if (or (not (query_block? root)) (not (empty_list? (ir_stages ir)))) nil
			(begin
				(define sources (qb_sources root))
				/* Decline unsupported domains before walking scalar programs or
				reading column declarations for work we cannot price. */
				(if (or (empty_list? sources) (> (count sources) 5)
					(not (empty_list? (qb_group root))) (query_block_has_aggregates? root)
					(not (reduce sources (lambda (known src) (and known (source_is_native_table? src))) true))) nil
					(begin
						(define expressions (merge (list
							(extract_assoc (qb_fields root) (lambda (_title expr) expr))
							(extract_assoc (qb_hidden root) (lambda (_title expr) expr))
							(map (qb_order root) car) (map sources source_join_expr)
							(list (qb_where root) (qb_limit root) (qb_offset root)))))
						(define scalar_work (parameter_access_merge_work
							(map expressions (lambda (expr) (parameter_access_scalar_work expr sources)))))
						(if (nil? scalar_work) nil
							(list sources (car scalar_work) (count (qb_order root)) (nth scalar_work 1)
								(parameter_access_input_terms (nth scalar_work 2)))))))))))

(define parameter_plan_work_cost (lambda (profile session tx)
	(if (nil? profile) nil
		(expression_equal? (car profile) (quote native-ordered-access)) (parameter_access_reuse_work profile session tx)
		(begin
			(define statistics (map (car profile) (lambda (src)
				(begin (define handle (table (source_schema src) false (source_storage_relation src) false tx))
					(if (nil? handle) nil (table_planner_statistics handle))))))
			(define rows (map statistics (lambda (stats) (if (nil? stats) nil (stats "row_count")))))
			(define input_bytes (parameter_access_input_bytes (nth profile 4) session))
			(if (or (not (reduce statistics (lambda (known stats)
				(and known (if (nil? stats) false (expression_equal? (stats "has_read_program") false)))) true))
				(not (reduce rows (lambda (known value) (and known (number? value))) true))
				(nil? input_bytes)) nil
				(begin
					(define domain (reduce rows (lambda (total value) (* total (max 1 (+ 0.0 value)))) 1.0))
					(define byte_work (* domain (+ (nth profile 3) input_bytes) planner_membership_broad_text_match_byte_ns))
					(define admission_work (+ (* (count rows) 4000)
						(* (reduce rows + 0) 54.0)
						(* domain (count rows) 1240.0)
						(* domain (cadr profile) planner_membership_expression_operation_row_ns)
						byte_work
						(if (equal? (nth profile 2) 0) 0
							(+ planner_membership_ordered_scan_invocation_ns
								(* (nth profile 2) (membership_ordered_recset_sort_work domain)
									planner_membership_ordered_recset_sort_unit_ns)))))
					(list admission_work byte_work)))))))

(define parameter_plan_execution_cost (lambda (ir)
	(begin
		(define root (ir_root ir))
		(if (or (not (query_block? root)) (not (empty_list? (ir_stages ir)))) nil
			/* A join's chosen work profile is authoritative. Neither summing
			unrelated scans nor a relation-free projection proves its full cost. */
			(qassoc_get (qb_facts root) (quote join_cost) nil)))))

(define record_parameter_plan_execution_cost (lambda (ir planning_session)
	(if (nil? planning_session) nil
		(begin
			(define access (parameter_access_for_root ir planning_session))
			(define selected (if (nil? access) nil (nth access 6)))
			(planning_session "__memcp_queryplan_candidate_cost"
				(if (nil? selected) (parameter_plan_execution_cost ir) (nth selected 1)))
			(planning_session "__memcp_queryplan_parameter_work"
				(if (nil? access) (parameter_plan_work_profile ir) (parameter_access_work_profile access)))))))

(define physical_compile_input_context (lambda (ir planning_session tx inherited)
	/* An inherited physical consumer already owns its catalog. Otherwise only
	the native executing-original profile selects a caller-owned group cohort.
	Pure public queries keep the existing nil-context maintained-cache path. */
	(if (not (nil? inherited)) inherited
		(if (tx_requires_query_local_cache tx)
			/* A flat join has no stages. Attach its input profile first so the
			empty stage list already has a catalog to carry the compile session. */
			(lowering_catalog_with_planning_session
				(lowering_catalog_with_input_profile
					(make_lowering_catalog (physical_node_stage_catalog (ir_root ir))) 'caller)
				planning_session)
			nil))))

(define neumann_compile_pipeline (lambda (ast planning_session tx result_consumer finalizer)
	(begin
		(if (nil? planning_session) nil (planning_session "__memcp_queryplan_selected_access_work" '()))
		(tx_check tx)
		(define ast (planner_bind_parameter_window ast planning_session))
		/* Constant columns are a relational equivalence, independent of the
		aggregate carrier chosen below. Propagate them before decorrelation so
		unused scalar branches cannot become eager dependency stages. Keep the
		parameter relation itself, and guard every substituted binding. */
		(define ast (bind_constant_domain_columns ast planning_session true))
		/* Domain eligibility is structural. Do not reorder or record guards for
		a specialization which will be discarded: those guards otherwise make
		the ordinary plan depend on every changing literal from the trial. */
		(define domain_ast (bind_parameter_row_domains ast nil))
		(define ir (decorrelate_logical_query domain_ast planning_session))
		(tx_check tx)
		(define changed (not (expression_equal? ast domain_ast)))
		(define eligible (or (not changed) (parameter_domain_ir_eligible? ir)))
		/* One unsupported categorical domain must not force every ordered
		coordinate back through UNION distribution. Try individual root domains,
		largest first, retaining the same complete proof gate. This bounded
		logical search records no physical decisions or parameter-value guards. */
		(define selected_ir (if eligible ir
			(begin
				(define root (normalize_query_ast ast))
				(define alternatives (if (query_block? root)
					(sort (filter (qb_sources root) (lambda (source)
						(parameter_row_union? (source_relation source))))
						(lambda (a b) (> (count (union_branches (normalize_query_ast (source_relation a))))
							(count (union_branches (normalize_query_ast (source_relation b))))))) '()))
				(define partial (reduce alternatives (lambda (chosen source)
					(if (not (nil? chosen)) chosen
						(begin
							(tx_check tx)
							(define candidate_ast (bind_parameter_row_domains ast (list source)))
							/* A single root domain often is the complete rejected trial.
							Do not decorrelate and prove that identical alternative twice. */
							(if (expression_equal? candidate_ast domain_ast) nil
								(begin
									(define candidate (decorrelate_logical_query candidate_ast planning_session))
									(if (parameter_domain_ir_eligible? candidate) candidate nil)))))) nil))
				(if (nil? partial) (decorrelate_logical_query ast planning_session) partial))))
		(planner_select_input_observations planning_session tx selected_ir (physical_result_context finalizer))
		(define reordered (optimize_logical_query selected_ir planning_session tx))
		(tx_check tx)
		(define context (physical_compile_input_context reordered planning_session tx
			(physical_result_context finalizer)))
		(define prepared (prepare_physical_queryplan reordered planning_session tx context))
		(tx_check tx)
		(define plan (emit_physical_queryplan prepared result_consumer finalizer context))
		(record_parameter_plan_execution_cost reordered planning_session)
		(tx_check tx)
		plan)))
(define neumann_compile_ir_pipeline (lambda (ir planning_session tx result_consumer finalizer)
	(begin
		(if (nil? planning_session) nil (planning_session "__memcp_queryplan_selected_access_work" '()))
		(tx_check tx)
		(define ir (make_ir (ir_kind ir)
			(planner_bind_parameter_window (ir_root ir) planning_session)
			(ir_stages ir) (ir_context_of ir) (ir_return ir)))
		(define normalized (require_flat_stage_dependencies "compile_ir" (normalize_stage_dependencies ir)))
		(tx_check tx)
		(planner_select_input_observations planning_session tx normalized (physical_result_context finalizer))
		(define reordered (optimize_logical_query normalized planning_session tx))
		(tx_check tx)
		(define context (physical_compile_input_context reordered planning_session tx
			(physical_result_context finalizer)))
		(define prepared (prepare_physical_queryplan reordered planning_session tx context))
		(tx_check tx)
		(define plan (emit_physical_queryplan prepared result_consumer finalizer context))
		(record_parameter_plan_execution_cost reordered planning_session)
		(tx_check tx)
		plan)))

/* ------------------------------------------------------------------------- */
/* Parser-facing adapters                                                     */
(define build_queryplan_term_using_result (lambda (query planning_session tx result_consumer finalizer)
	(begin
		(define context (physical_result_context finalizer))
		(define planning_session (if (nil? context) planning_session
			(lowering_catalog_planning_session context)))
		(define query (sql_bind_catalog_declarations (normalize_query_ast query) tx planning_session))
		(planner_guard_star_columns query planning_session)
		(neumann_compile_pipeline query planning_session tx result_consumer finalizer))))

(define build_queryplan_term (lambda (query planning_session tx)
	(build_queryplan_term_using_result query planning_session tx nil nil)))
(define build_reducing_queryplan_term (lambda (query result_consumer planning_session tx finalizer)
	(build_queryplan_term_using_result query planning_session tx result_consumer finalizer)))

(define build_mutation_source_plan (lambda (query planning_session tx)
	(begin
		(define collected (if (nil? planning_session) nil
			(planning_session "__memcp_queryplan_guard_conditions")))
		(define declaration_session (if collected planning_session
			(sql_queryplan_compile_session (coalesceNil planning_session (newsession)) tx)))
		(define query (sql_bind_catalog_declarations query tx declaration_session))
		(planner_guard_star_columns query declaration_session)
		/* The target and its affected-row reducer belong to this statement.
		For an unordered single-source scan, delegate projected pages while
		retaining the row consumer here. A remote map would call back into
		the mutation once per source row. */
		(define source (normalize_query_ast query))
		(define query (if (query_block? source)
			(query_block_with_reorder_facts source (qassoc_set (qb_facts source) 'mutation_sink true)) source))
		(define formula (neumann_compile_pipeline query planning_session tx nil nil))
		(if collected formula
			(begin
				(define guard (sql_queryplan_guard_from_session declaration_session))
				(if (equal? guard true) formula
					(list (quote if) guard formula
						(list (quote error) "DML declaration contract changed; compile the statement again"))))))))

(define build_dml_plan (lambda (tbl tblalias query planning_session tx)
	(begin
		(define collected (if (nil? planning_session) nil
			(planning_session "__memcp_queryplan_guard_conditions")))
		(define compile_session (if collected planning_session
			(sql_queryplan_compile_session (coalesceNil planning_session (newsession)) tx)))
		(define resolved (sql_bind_catalog_declarations query tx compile_session))
		(define schema (qb_schema resolved))
		(define all_defs (qb_sources resolved))
		(define target_schema (if (nil? tblalias) schema (begin
			(define target (source_for_alias all_defs nil tblalias false))
			(if (nil? target)
				(neumann_fail "build_queryplan" "DML target relation mismatch")
				(begin
					(define database (source_schema target)) /* A projected DELETE names the outer alias, but writes the one
					native leaf proven by the same logical contract as the frontend. */
					(define projection (qassoc_get (qb_facts resolved) 'dml_projection_target false))
					(define base (if projection (logical_projection_mutation_target (source_relation target)) target))
					(if (or (nil? base) (nil? (dml_target_source (list base) database tbl (if projection (source_alias base) tblalias))))
						(neumann_fail "build_queryplan" "DML target relation mismatch")
						database))))))
		(define cols (qb_fields resolved))
		(define condition (qb_where resolved))
		(define order (qb_order resolved))
		(define comparison_declarations (filter (sql_mutation_contract_declarations all_defs (cons (coalesceNil condition true)
			(source_join_exprs all_defs))) (lambda (item) (not (nil? item)))))
		(define facts (reduce (list
			(list (quote dml) true) (list (quote dml_target_alias) tblalias)
			(list (quote comparison-declarations) comparison_declarations)
			(list (quote mutation_planning_session) compile_session)
			(list (quote comparison-contracts) (merge (map
				(cons (coalesceNil condition true) (source_join_exprs all_defs))
				(lambda (expr) (sql_mutation_comparison_contracts all_defs expr))))))
			(lambda (facts entry) (qassoc_set facts (car entry) (cadr entry))) (qb_facts resolved)))
		(define query (make_query_block schema all_defs cols condition
			(qb_group resolved) (qb_having resolved) order (qb_limit resolved) (qb_offset resolved)
			(qb_hidden resolved) (qb_stages resolved) facts))
		(define formula (neumann_compile_ir_pipeline
			(ir_with_return (decorrelate_logical_query query compile_session) (list (quote dml) target_schema tbl))
			planning_session tx nil nil))
		(if collected formula
			(begin
				(define guard (sql_queryplan_guard_from_session compile_session))
				(if (equal? guard true) formula
					(list (quote if) guard formula
						(list (quote error) "DML declaration contract changed; compile the statement again"))))))))

(define build_multi_delete_plan (lambda (schema target_specs all_defs condition planning_session tx)
	(if (single_source? target_specs)
		(begin
			(define target (car target_specs))
			(build_dml_plan (nth target 2) (car target)
				(make_query_block (cadr target) all_defs nil condition
					nil nil nil nil nil nil nil nil) planning_session tx))
		(begin
			(define query (make_query_block
				schema
				all_defs
				nil
				(coalesceNil condition true)
				(list) nil (list) nil nil (list) (list)
				(list (list (quote dml) true))))
			(neumann_compile_ir_pipeline
				(ir_with_return (decorrelate_logical_query (sql_bind_catalog_declarations query tx planning_session) planning_session)
					(list (quote dml-many) target_specs))
				planning_session tx nil nil)))))

(define sql_truncate (lambda (schema tbl planning_session tx)
	(build_dml_plan tbl nil
		(make_query_block schema (list (list tbl schema tbl false nil nil)) nil true
			nil nil nil nil nil nil nil nil) planning_session tx)))

(define explain_union_ir_metadata (lambda (ir)
	(begin
		(define root (ir_root ir))
		(if (union_block? root)
			(concat "\nbranches " (count (union_branches root)) " " (union_mode root))
			""))))

(define explain_queryplan_ir (lambda (query tx)
	(begin
		(define query (sql_bind_catalog_declarations query tx nil))
		(define ir (decorrelate_logical_query query nil))
		(list (quote resultrow)
			(list (quote list)
				"ir"
				(concat
					(pretty_print ir (settings "ExplainWidth"))
					(explain_union_ir_metadata ir)))))))

(define explain_queryplan_reorder (lambda (query planning_session tx)
	(begin
		(define query (sql_bind_catalog_declarations query tx planning_session))
		(planning_session "__memcp_explain_reorder_selectivities" true)
		(define reordered (optimize_logical_query
			(decorrelate_logical_query query planning_session) planning_session nil))
		(planning_session "__memcp_explain_reorder_selectivities" nil)
		(list (quote resultrow)
			(list (quote list)
				"reorder"
				(pretty_print reordered (settings "ExplainWidth")))))))

(define physical_recset_source_expr? (lambda (expr)
	(match expr
		(cons head tail) (or
			(equal? (string head) "scan_recset")
			(equal? (string head) "filter_recset")
			(equal? (string head) "recset_project_join")
			(equal? (string head) "recset_union")
			(equal? (string head) "recset_intersect")
			(equal? (string head) "recset_difference")
			(equal? (string head) "recset_not")
			(reduce tail (lambda (found item) (or found (physical_recset_source_expr? item))) false))
		_ false)))

(define physical_recset_contains_expr? (lambda (expr)
	(match expr
		(cons head tail) (or
			(physical_recset_contains_expr? head)
			(reduce tail (lambda (found item) (or found (physical_recset_contains_expr? item))) false))
		_ (or
			(equal? (string expr) "$recset_contains")
			(equal? (string expr) "__recset_contains")
			(equal? (string expr) "recset_contains")))))

(define physical_ordered_recset_decision (lambda (scan_expr)
	(begin
		(define table_expr (nth scan_expr 2))
		(define recset_source (physical_recset_source_expr? table_expr))
		(define contains_probe (or
			(physical_recset_contains_expr? (nth scan_expr 3))
			(physical_recset_contains_expr? (nth scan_expr 6))))
		(if (not (or recset_source contains_probe))
			nil
			(begin
				(define chosen (quote adaptive_recset_boundary))
				(list
					(list "decision" "ordered_recset_iterator")
					(list "chosen" (string chosen))
					(list "reason" "runtime_cardinality_and_index_span")
					(list "inputs" (list
						(list "source" (pretty_print table_expr (settings "ExplainWidth")))
						(list "sort_columns" (pretty_print (nth scan_expr 7) (settings "ExplainWidth")))
						(list "offset" (nth scan_expr 10))
						(list "limit" (nth scan_expr 11))))
					(list "alternatives" (list
						(list
							(list "plan" "ordered_inverse_recset")
							(list "status" "runtime")
							(list "reason" "sparse_recset_or_runtime_crossover"))
						(list
							(list "plan" "ordered_base_membership")
							(list "status" "runtime")
							(list "reason" "dense_recset_or_narrow_index_span"))))))))))

(define physical_ordered_recset_decisions (lambda (expr)
	(match expr
		(cons head tail) (begin
			(define own (if (and
				(equal? head (quote scan_order))
				(> (count expr) 9))
				(begin
					(define decision (physical_ordered_recset_decision expr))
					(if (nil? decision) '() (list decision)))
				'()))
			(reduce tail (lambda (decisions item)
				(merge (list decisions (physical_ordered_recset_decisions item)))) own))
		_ '())))

(define physical_head_matches? (lambda (head target)
	(or (expression_equal? head target)
		(try
			(lambda () (identical? head (eval target)))
			(lambda (_e) false)))))

(define physical_expr_has_head? (lambda (expr target)
	(match expr
		(cons head tail) (or
			(physical_head_matches? head target)
			(or (physical_expr_has_head? head target)
				(reduce tail (lambda (found item)
					(or found (physical_expr_has_head? item target))) false)))
		_ false)))

(define physical_prefiltered_membership_expr? (lambda (expr)
	(match expr
		((symbol scan_recset) _tx source _schema _values _cols _filter)
		(or (physical_expr_has_head? source (quote recset_project_join))
			(physical_prefiltered_membership_expr? source))
		((quote scan_recset) _tx source _schema _values _cols _filter)
		(or (physical_expr_has_head? source (quote recset_project_join))
			(physical_prefiltered_membership_expr? source))
		(cons head tail) (or
			/* Prefiltered candidates are encoded as an immediately applied lambda:
			the body projects membership over the RecSet supplied by its argument.
			A list-valued call head is executable AST and must be traversed too. */
			(and (physical_expr_has_head? head (quote recset_project_join))
				(physical_expr_has_head? tail (quote scan_recset)))
			(or (physical_prefiltered_membership_expr? head)
				(reduce tail (lambda (found item)
					(or found (physical_prefiltered_membership_expr? item))) false)))
		_ false)))

(define physical_membership_operator_family (lambda (plan)
	(if (physical_expr_has_head? plan (quote scan_order_batch_accept))
		"ordered_batch_accept"
		(if (physical_prefiltered_membership_expr? plan)
			"prefiltered_candidate_keyset"
			/* Calibration compiles one membership decision at a time, but the query
			may contain unrelated projected RecSets (for example an ACL carrier). The
			key index uniquely identifies the selected ordered-driver implementation,
			so inspect it before the more general recset_project_join primitive. */
			(if (physical_expr_has_head? plan (quote recset_key_index))
				"driver_order_membership_probe"
				(if (physical_expr_has_head? plan (quote recset_project_join))
					"candidate_keyset"
					"driver_filter_join_probe"))))))

(define physical_group_cache_initialized? (lambda (expr relation)
	(match expr
		(cons head tail) (or
			(and (equal? head (quote initialize_cache_table))
				(strlike (serialize tail) (concat "%" relation "%")))
			(or (physical_group_cache_initialized? head relation)
				(reduce tail (lambda (found item) (or found (physical_group_cache_initialized? item relation))) false)))
		_ false)))

(define physical_operator_family_for_decision (lambda (plan decision)
	(begin
		(define kind (qassoc_get decision "decision" nil))
		(if (equal? kind "nested_scalar_recmap")
			(if (physical_expr_has_head? plan (quote scan_recmap))
				"query_recmap" "direct_scalar_chain")
			(if (equal? kind "group_relation_input")
				(if (physical_group_cache_initialized? plan (qassoc_get decision "cache_relation" nil))
					"base_group_cache" "query_group")
				(if (equal? kind "ordered_or")
					(if (physical_expr_has_head? plan (quote scan_order_multi)) "scan_order_multi"
						(if (physical_expr_has_head? plan (quote scan_order)) "scan_order" "unknown"))
					(if (equal? kind "semijoin_carrier")
						(if (semijoin_plan_has_operator? plan "recset_project_join")
							(if (semijoin_plan_has_operator? plan "initialize_cache_table") "prejoin_recset" "projected_recset")
							(if (semijoin_plan_has_operator? plan "createcolumn") "predicate_cache" "unknown"))
						(if (equal? kind "membership_carrier")
							(begin
								(define chosen (qassoc_get decision "chosen" nil))
								/* A compound query may contain key indexes and projected RecSets for
								unrelated ACL stages. Validate the primitive required by this decision's
								chosen alternative instead of assigning the whole plan to the first
								operator family found globally. Falling back to the global classifier
								still makes a genuinely unreachable forced alternative fail calibration. */
								(if (or
									(and (equal? chosen "ordered_batch_accept")
										(physical_expr_has_head? plan (quote scan_order_batch_accept)))
									(and (equal? chosen "prefiltered_candidate_keyset")
										(physical_prefiltered_membership_expr? plan))
									(and (equal? chosen "candidate_keyset")
										(physical_expr_has_head? plan (quote recset_project_join)))
									(and (equal? chosen "driver_order_membership_probe")
										(physical_expr_has_head? plan (quote recset_key_index)))
									(and (equal? chosen "driver_filter_join_probe")
										(not (physical_expr_has_head? plan (quote scan_order_batch_accept)))))
									chosen
									(physical_membership_operator_family plan)))
							(if (equal? kind "scan_join_order")
								(if (equal? (qassoc_get decision "chosen" nil) "nested_scan_tree")
									"nested_scan_tree"
									(if (physical_expr_has_head? plan (quote scan_join_order))
										(if (equal? (qassoc_get decision "chosen" nil)
											"scan_join_order_batched_probe")
											"scan_join_order_batched_probe" "scan_join_order")
										"nested_scan_tree"))
								(if (equal? kind "direct_group_join")
									(if (physical_expr_has_group_relation? plan)
										"group_carrier" "direct_group_join")
									(if (equal? kind "scan_lookup")
										(if (physical_expr_has_head? plan (quote scan_lookup))
											"scan_lookup"
											(if (physical_expr_has_head? plan (quote scan_order)) "scan_order" "unknown"))
										"unknown")))))))))))

(define physical_expr_has_group_relation? (lambda (expr)
	(match expr
		(cons head tail) (or (physical_expr_has_group_relation? head)
			(reduce tail (lambda (found item)
				(or found (physical_expr_has_group_relation? item))) false))
		_ (and (or (string? expr) (symbol? expr))
			(strlike (string expr) ".grp:%")))))

/* recset_project_join is adaptive only inside the physical operator: actual
source-key and per-shard target cardinalities are available there, while the
logical plan often has only a weak selectivity sample for text predicates.
Expose that bounded cost decision rather than presenting the carrier as an
opaque implementation detail in EXPLAIN PHYSICAL. */
(define physical_projection_access_decision (lambda ()
	(list
		(list "decision" "recset_project_join_access")
		(list "chosen" "runtime_cost_minimum")
		(list "reason" "actual_key_and_target_shard_cardinality")
		(list "alternatives" (list
			"indexed_key_probes"
			"dense_numeric_membership_scan"
			"dense_generic_membership_scan")))))

(define physical_recset_project_join_decisions (lambda (expr)
	(match expr
		((symbol quote) _datum) '()
		(cons head tail) (begin
			(define own (if (equal? (string head) "scan_order_keys")
				/* Without sort columns scan_order_keys always enters fallback.
				Local targets use projectJoinKeysToRecSet. Shared targets cannot
				export row addresses and retain key membership in the filter. */
				(if (and (> (count tail) 6)
					(match (nth tail 6)
						((symbol list)) true
						((symbol quote) '()) true
						_ false))
					(list (list
						(list "decision" "unordered_keyset_access")
						(list "chosen" "runtime_target_placement")
						(list "reason" "no_sort_columns")
						(list "local" (physical_projection_access_decision))
						(list "shared" "ordered_membership_scan")))
					(list (list
						(list "decision" "ordered_keyset_access")
						(list "chosen" "runtime_cost_minimum")
						(list "reason" "actual_key_count_target_distinct_estimate_and_page_window")
						(list "alternatives" (list "prefix_cursor_merge" "ordered_membership_scan" "projected_recset_scan")))))
				(if (equal? (string head) "recset_project_join")
					(list (physical_projection_access_decision)) '())))
			(reduce tail (lambda (decisions item)
				(merge (list decisions (physical_recset_project_join_decisions item)))) own))
		_ '())))

/* Prepared observation values retain their producer in the compilation registry.
For diagnostics, follow that provenance before inspecting physical operators;
otherwise an ordered RecSet looks like an opaque session read. This builds data
only: the returned executable plan still consumes the prepared value once. */
(define physical_queryplan_observation_view (lambda (expr planning_session)
	(begin
		(define producers (make_structural_catalog (quote ast)))
		(define preparations (planning_session "__memcp_queryplan_preparations"))
		(if (nil? preparations) nil
			(map (produceN (coalesceNil (preparations "count") 0)) (lambda (idx)
				(match (preparations (concat "preparation:" idx))
					'(decision_id producer metric) (begin
						(define key (planner_queryplan_observation_value_key decision_id))
						(define preparation (list decision_id producer metric))
						(producers (planner_queryplan_observation_read_expr key) preparation)
						(producers (planner_queryplan_observation_current_read_expr key) preparation))))))
		/* Return dependencies with each subtree, rather than counting writes
		while recursively walking it: input dependencies must precede consumers. */
		(define resolve (lambda (node)
			(match node
				((symbol quote) _value) (list node '())
				(cons head tail) (begin
					(define producer (producers node))
					(if (nil? producer)
						(begin
							(define children (map node resolve))
							(list (map children car) (merge (map children cadr))))
						(begin
							(define input (resolve (cadr producer)))
							(list (car input) (merge (list (cadr input) (list producer)))))))
				_ (list node '()))))
		(define resolved (resolve expr))
		(define used (newsession))
		(list (car resolved) (filter (cadr resolved) (lambda (preparation)
			(if (used (car preparation)) false
				(begin (used (car preparation) true) true))))))))

(define compile_physical_explain_variant (lambda (reordered overrides planning_session)
	(begin
		(define accumulator (newsession))
		(accumulator "count" 0)
		(planning_session "__memcp_explain_physical" accumulator)
		(planning_session "__memcp_physical_overrides" overrides)
		(define prepared (prepare_physical_queryplan reordered planning_session nil nil))
		(define plan (emit_physical_queryplan prepared nil nil nil))
		(define preparations (planning_session "__memcp_queryplan_preparations"))
		(define observation_view (if (or (nil? preparations)
			(equal? (coalesceNil (preparations "count") 0) 0)) (list plan '())
			(physical_queryplan_observation_view plan planning_session)))
		(define observation_plan (if (empty_list? (cadr observation_view)) nil
			(optimize (clone_optimizer_expression (car observation_view)))))
		(define operator_family (physical_membership_operator_family
			(coalesceNil observation_plan plan)))
		/* CALIBRATE executes this returned plan directly, outside SELECT dispatch.
		Include only its reachable preparations, in dependency order, so isolated
		measurements include their cost and never inherit another variant's work. */
		(define execution_plan (if (empty_list? (cadr observation_view)) plan
			(cons (quote !begin) (merge (list
				(map (cadr observation_view) sql_queryplan_preparation_expr)
				(list plan))))))
		/* Diagnostics may specialize globals while inspecting a detached AST.
		Preserve the execution recipe until the normal SQL compiler binds its
		explicit request parameters; never execute the detached diagnostic view. */
		(define optimized_plan (optimize (clone_optimizer_expression execution_plan)))
		(define diagnostic_plan (coalesceNil observation_plan optimized_plan))
		(define decisions (merge (list
			(planner_physical_explain_decisions accumulator)
			(physical_ordered_recset_decisions diagnostic_plan)
			/* Inspect keyset recipes before Scheme specialization replaces
			their sort lists with opaque native constructors. This is the same
			physical expression with observation producers resolved above. */
			(physical_recset_project_join_decisions (car observation_view)))))
		(planning_session "__memcp_explain_physical" nil)
		(planning_session "__memcp_physical_overrides" nil)
		(list optimized_plan decisions operator_family diagnostic_plan execution_plan))))

(define physical_decision_by_id (lambda (decisions decision_id)
	(reduce decisions (lambda (found decision)
		(if (not (nil? found))
			found
			(if (equal? (qassoc_get decision "decision_id" nil) decision_id)
				decision
				nil))) nil)))

(define physical_decision_alternative (lambda (decision plan_name)
	(reduce (qassoc_get decision "alternatives" '()) (lambda (found alternative)
		(if (not (nil? found))
			found
			(if (equal? (qassoc_get alternative "plan" nil) plan_name)
				alternative
				nil))) nil)))

(define physical_calibration_input (lambda (decision name)
	(qassoc_get (qassoc_get decision "inputs" '()) name nil)))

/* Execute one forced plan with explicit result callbacks. The measured plan
receives a bounded digest sink and a silent field sink, while the outer
protocol callback receives only the calibration row. */
(define physical_calibration_runtime_plan (lambda (plan decision variant estimated_ns operator_family suite_var)
	(begin
		(define decision_id (qassoc_get decision "decision_id" "unknown"))
		(define decision_kind (qassoc_get decision "decision" nil))
		(define expected_family (if (or (equal? decision_kind "semijoin_carrier") (equal? decision_kind "membership_carrier")
			(or (equal? decision_kind "scan_join_order")
				(or (equal? decision_kind "direct_group_join")
					(or (equal? decision_kind "group_relation_input")
						(equal? decision_kind "nested_scalar_recmap")))))
			variant operator_family))
		(define consistent (equal? operator_family expected_family))
		(define baseline_hash_key (concat "hash:" decision_id))
		(define baseline_count_key (concat "count:" decision_id))
		(define shared_suite (equal? suite_var (quote __physical_calibration_suite)))
		(list
			(list (quote lambda) (list (quote __calibration_emit))
				(list (quote !begin)
					(list (quote define) (quote __calibration_capture) (list (quote newsession)))
					(list (quote __calibration_capture) "count" 0)
					(list (quote __calibration_capture) "hash" "")
					(list (quote define) (quote __calibration_resultrow)
						(list (quote lambda) (list (quote __calibration_row))
							(list (quote !begin)
								(list (quote __calibration_capture) "count"
									(list (quote +) (list (quote __calibration_capture) "count") 1))
								(list (quote __calibration_capture) "hash"
									(list (quote sha256) (list (quote concat)
										(list (quote __calibration_capture) "hash")
										(list (quote serialize) (quote __calibration_row)))))
								nil)))
					(list (quote define) (quote __calibration_started_ns) (list (quote nanotime)))
					(list
						(list (quote lambda) (list (quote resultrow) (quote resultfields)) plan)
						(quote __calibration_resultrow)
						(list (quote lambda) (list (quote __calibration_fields)) nil))
					(list (quote define) (quote __calibration_whole_query_execution_ns)
						(list (quote -) (list (quote nanotime)) (quote __calibration_started_ns)))
					(list (quote define) (quote __calibration_rows) (list (quote __calibration_capture) "count"))
					(list (quote define) (quote __calibration_hash) (list (quote __calibration_capture) "hash"))
					(list (quote define) (quote __calibration_first_hash) (list suite_var baseline_hash_key))
					(list (quote define) (quote __calibration_equal)
						(list (quote if) (list (quote nil?) (quote __calibration_first_hash))
							(list (quote !begin)
								(list suite_var baseline_hash_key (quote __calibration_hash))
								(list suite_var baseline_count_key (quote __calibration_rows))
								true)
							(list (quote and)
								(list (quote equal?) (quote __calibration_first_hash) (quote __calibration_hash))
								(list (quote equal?) (list suite_var baseline_count_key) (quote __calibration_rows)))))
					(list (quote __calibration_emit)
						(list (quote list)
							"decision_id" decision_id
							"decision" (qassoc_get decision "decision" "unknown")
							"decision_site" (qassoc_get decision "decision_site" "unknown")
							"consumer" (qassoc_get decision "consumer" "unknown")
							"plan" variant
							"operator_family" operator_family
							"operator_consistent" consistent
							"estimated_ns" estimated_ns
							"whole_query_execution_ns" (quote __calibration_whole_query_execution_ns)
							"operator_ns" nil
							"ordered_or_work" (cons (quote list) (coalesceNil (physical_calibration_input decision "ordered_or_work") '()))
							"measurement_scope" (if shared_suite "shared_sequential_diagnostic" "isolated_variant_request")
							"fit_eligible" (not shared_suite)
							"candidate_input_rows" (physical_calibration_input decision "candidate_input_rows")
							"candidate_rows" (physical_calibration_input decision "candidate_rows")
							"carrier_rows" (physical_calibration_input decision "carrier_rows")
							"candidate_density" (physical_calibration_input decision "candidate_density")
							"estimate_population" (physical_calibration_input decision "estimate_population")
							"estimate_coverage" (physical_calibration_input decision "estimate_coverage")
							"projected_driver_rows" (physical_calibration_input decision "projected_driver_rows")
							"driver_input_rows" (physical_calibration_input decision "driver_input_rows")
							"driver_rows" (physical_calibration_input decision "driver_rows")
							"prefiltered_driver_rows" (physical_calibration_input decision "prefiltered_driver_rows")
							"expected_driver_rows_visited" (physical_calibration_input decision "expected_driver_rows_visited")
							"limit" (physical_calibration_input decision "limit")
							"offset" (physical_calibration_input decision "offset")
							"probe_branches" (physical_calibration_input decision "probe_branches")
							"downstream_probe_branches" (physical_calibration_input decision "downstream_probe_branches")
							"candidate_scan_invocations" (physical_calibration_input decision "candidate_scan_invocations")
							"candidate_filter_columns" (physical_calibration_input decision "candidate_filter_columns")
							"candidate_map_columns" (physical_calibration_input decision "candidate_map_columns")
							"candidate_cache_map_columns" (physical_calibration_input decision "candidate_cache_map_columns")
							"candidate_cache_backed" (physical_calibration_input decision "candidate_cache_backed")
							"candidate_expression_operations" (physical_calibration_input decision "candidate_expression_operations")
							"candidate_expression_depth" (physical_calibration_input decision "candidate_expression_depth")
							"candidate_index_filter_rows" (physical_calibration_input decision "candidate_index_filter_rows")
							"candidate_broad_text_match_rows" (physical_calibration_input decision "candidate_broad_text_match_rows")
							"candidate_broad_text_match_bytes" (physical_calibration_input decision "candidate_broad_text_match_bytes")
							"candidate_filter_value_rows" (physical_calibration_input decision "candidate_filter_value_rows")
							"candidate_expression_operation_rows" (physical_calibration_input decision "candidate_expression_operation_rows")
							"driver_scan_invocations" (physical_calibration_input decision "driver_scan_invocations")
							"driver_filter_columns" (physical_calibration_input decision "driver_filter_columns")
							"driver_map_columns" (physical_calibration_input decision "driver_map_columns")
							"driver_expression_operations" (physical_calibration_input decision "driver_expression_operations")
							"driver_expression_depth" (physical_calibration_input decision "driver_expression_depth")
							"join_input_rows" (physical_calibration_input decision "join_input_rows")
							"join_driver_rows" (physical_calibration_input decision "join_driver_rows")
							"join_inner_rows" (physical_calibration_input decision "join_inner_rows")
							"join_probe_rows" (physical_calibration_input decision "join_probe_rows")
							"join_estimated_rows" (physical_calibration_input decision "join_estimated_rows")
							"join_output_rows" (physical_calibration_input decision "join_output_rows")
							"join_map_width" (physical_calibration_input decision "join_map_width")
							"join_table_count" (physical_calibration_input decision "join_table_count")
							"join_nested_probe_rows" (physical_calibration_input decision "join_nested_probe_rows")
							"join_nested_work" (cons (quote list) (coalesceNil (physical_calibration_input decision "join_nested_work") '()))
							"join_nested_fixed_ns" (physical_calibration_input decision "join_nested_fixed_ns")
							"probe_invocations" (physical_calibration_input decision "probe_invocations")
							"input_rows" (physical_calibration_input decision "input_rows")
							"group_rows" (physical_calibration_input decision "group_rows")
							"rows_per_probe" (physical_calibration_input decision "rows_per_probe")
							"aggregate_width" (physical_calibration_input decision "aggregate_width")
							"recmap_startups" (physical_calibration_input decision "recmap_startups")
							"recmap_work_rows" (physical_calibration_input decision "recmap_work_rows")
							"rows" (quote __calibration_rows)
							"result_hash" (quote __calibration_hash)
							"result_equal" (quote __calibration_equal)))))
			(quote resultrow)))))

(define physical_calibration_variants_for_decision (lambda (reordered decision suite_var planning_session)
	(begin
		(define decision_id (qassoc_get decision "decision_id" nil))
		(map (qassoc_get decision "alternatives" '()) (lambda (alternative)
			(begin
				(define variant (qassoc_get alternative "plan" nil))
				(define compilation (compile_physical_explain_variant reordered
					(list (list decision_id variant)) planning_session))
				(define variant_decision (physical_decision_by_id (nth compilation 1) decision_id))
				(define variant_alternative (physical_decision_alternative variant_decision variant))
				(define variant_cost (qassoc_get variant_alternative "cost" '()))
				(physical_calibration_runtime_plan
					(nth compilation 4)
					variant_decision
					variant
					(qassoc_get variant_cost "total_ns" nil)
					(physical_operator_family_for_decision
						(nth compilation 3) variant_decision)
					suite_var)))))))

(define physical_decision_has_costed_alternatives? (lambda (decision)
	(begin
		(define alternatives (qassoc_get decision "alternatives" '()))
		(and (not (nil? (qassoc_get decision "decision_id" nil)))
			(and (> (count alternatives) 1)
				(reduce alternatives (lambda (valid alternative)
					(and valid (number? (qassoc_get
						(qassoc_get alternative "cost" '()) "total_ns" nil)))) true))))))

(define physical_decision_calibratable? (lambda (decision)
	(if (not (physical_decision_has_costed_alternatives? decision))
		false
		(if (not (equal? (qassoc_get decision "decision" nil) "membership_carrier"))
			true
			(begin
				(define inputs (qassoc_get decision "inputs" '()))
				(and (number? (qassoc_get inputs "candidate_input_rows" nil))
					(and (number? (qassoc_get inputs "candidate_rows" nil))
						(and (number? (qassoc_get inputs "driver_input_rows" nil))
							(number? (qassoc_get inputs "driver_rows" nil))))))))))


(define explain_queryplan_physical_calibrate_discover (lambda (query planning_session tx)
	(begin
		(define query (sql_bind_catalog_declarations query tx planning_session))
		(define reordered (optimize_logical_query
			(decorrelate_logical_query query planning_session) planning_session nil))
		(define compilation (compile_physical_explain_variant reordered nil planning_session))
		(define decisions (filter (nth compilation 1) (lambda (decision)
			(physical_decision_calibratable? decision))))
		(if (empty_list? decisions)
			(list (quote resultrow) (list (quote list)
				"error" "no calibratable physical decision"))
			(cons (quote !begin) (map decisions (lambda (decision)
				(list (quote resultrow) (list (quote list)
					"decision_id" (qassoc_get decision "decision_id" nil)
					"decision" (qassoc_get decision "decision" nil)
					"alternatives" (cons (quote list)
						(map (qassoc_get decision "alternatives" '()) (lambda (alternative)
							(qassoc_get alternative "plan" nil))))
					"estimated_ns" (cons (quote list)
						(map (qassoc_get decision "alternatives" '()) (lambda (alternative)
							(qassoc_get (qassoc_get alternative "cost" '()) "total_ns" nil)))))))))))))

(define explain_queryplan_physical_calibrate_variant (lambda (query decision_id variant planning_session tx)
	(begin
		(define query (sql_bind_catalog_declarations query tx planning_session))
		(define reordered (optimize_logical_query
			(decorrelate_logical_query query planning_session) planning_session nil))
		(define compilation (compile_physical_explain_variant reordered
			(list (list decision_id variant)) planning_session))
		(define decision (physical_decision_by_id (nth compilation 1) decision_id))
		(define alternative (if (nil? decision) nil
			(physical_decision_alternative decision variant)))
		(if (or (nil? decision) (nil? alternative))
			(list (quote resultrow) (list (quote list)
				"error" "unknown physical calibration decision or variant"))
			(begin
				(define suite_var (quote __physical_calibration_variant_suite))
				(list (quote !begin)
					(list (quote define) suite_var (list (quote newsession)))
					(physical_calibration_runtime_plan
						(nth compilation 4)
						decision
						variant
						(qassoc_get (qassoc_get alternative "cost" '()) "total_ns" nil)
						(physical_operator_family_for_decision
							(nth compilation 3) decision)
						suite_var)))))))

(define explain_queryplan_physical_calibrate (lambda (query planning_session tx)
	(begin
		(define query (sql_bind_catalog_declarations query tx planning_session))
		(define reordered (optimize_logical_query
			(decorrelate_logical_query query planning_session) planning_session nil))
		(define default_compilation (compile_physical_explain_variant reordered nil planning_session))
		(define uncalibratable (filter (nth default_compilation 1) (lambda (decision)
			(and (equal? (qassoc_get decision "decision" nil) "membership_carrier")
				(not (physical_decision_calibratable? decision))))))
		(define decisions (filter (nth default_compilation 1) (lambda (decision)
			(physical_decision_calibratable? decision))))
		(if (not (empty_list? uncalibratable))
			(list (quote resultrow) (list (quote list)
				"error" "uncalibratable physical membership decision"
				"decision" (string (car uncalibratable))))
			(if (empty_list? decisions)
				(list (quote resultrow) (list (quote list)
					"error" "no calibratable physical decision"))
				(begin
					(define suite_var (quote __physical_calibration_suite))
					(define variants (merge (map decisions (lambda (decision)
						(physical_calibration_variants_for_decision reordered decision suite_var planning_session)))))
					(cons (quote !begin) (cons
						(list (quote define) suite_var (list (quote newsession)))
						variants))))))))

(define explain_queryplan_physical (lambda (query planning_session tx)
	(begin
		(define query (sql_bind_catalog_declarations query tx planning_session))
		(define reordered (optimize_logical_query
			(decorrelate_logical_query query planning_session) planning_session nil))
		(define compilation (compile_physical_explain_variant reordered nil planning_session))
		(define optimized_plan (nth compilation 0))
		(define decisions (nth compilation 1))
		(list (quote resultrow)
			(list (quote list)
				"physical"
				(string decisions)
				"code"
				(pretty_print optimized_plan (settings "ExplainWidth")))))))

(define explain_queryplan_compile (lambda (query parse_started_ns sql_bytes planning_session tx)
	(begin
		(define query (sql_bind_catalog_declarations query tx planning_session))
		(define logical_count (lambda (node target)
			(begin
				(define own (if (equal? (logical_op node) target) 1 0))
				(if (query_block? node)
					(+ own (reduce (qb_stages node) (lambda (total stage)
						(+ total (logical_count stage target))) 0))
					(if (group_stage? node)
						(+ own (logical_count (gs_input node) target))
						(if (union_block? node)
							(+ own (reduce (union_branches node) (lambda (total branch)
								(+ total (logical_count branch target))) 0))
							own))))))
		(define plan_count (lambda (node target)
			(match node
				(cons head tail) (+
					(if (equal? head target) 1 0)
					(plan_count head target)
					(reduce tail (lambda (total item)
						(+ total (plan_count item target))) 0))
				_ 0)))
		/* Count diagnostic trees with the runtime's existing structural walker.
		These values remain exact, including repeated/shared subtrees, without
		interpreting one Scheme callback per AST node after the timed phases. */
		(define tree_count tree_node_count)
		(define scan_access_head? (lambda (head)
			(or (equal? head (quote scan))
				(or (or (equal? head (quote scan_order)) (equal? head (quote scan_order_keys)))
					(or (equal? head (quote scan_order_multi))
						(or (equal? head (quote scan_batch))
							(or (equal? head (quote scan_recset))
								(or (equal? head (quote scan_exists))
									(or (equal? head (quote scan_selectivity_estimate))
										(or (equal? head (quote scan_join_order))
											(or (equal? head (quote scan_lookup))
												(equal? head (quote scan_order_batch_accept)))))))))))))
		(define scan_access_count (lambda (node)
			(match node
				(cons head tail) (+
					(if (scan_access_head? head) 1 0)
					(scan_access_count head)
					(reduce tail (lambda (total item)
						(+ total (scan_access_count item))) 0))
				_ 0)))
		(define static_scan_access_nodes (lambda (node)
			(match node
				(cons head tail) (+
					(if (and (scan_access_head? head) (> (count tail) 2))
						(- (tree_count (nth tail 2)) 1)
						0)
					(static_scan_access_nodes head)
					(reduce tail (lambda (total item)
						(+ total (static_scan_access_nodes item))) 0))
				_ 0)))
		(define started_ns (nanotime))
		(define ir (decorrelate_logical_query query planning_session))
		(define untangled_ns (nanotime))
		(define reordered (optimize_logical_query ir planning_session nil))
		(define reordered_ns (nanotime))
		(define prepared (prepare_physical_queryplan reordered planning_session nil nil))
		(define prepared_ns (nanotime))
		(define plan (emit_physical_queryplan prepared nil nil nil))
		(define emitted_ns (nanotime))
		/* Read every raw-plan metric before transferring plan ownership to optimize. */
		(define plan_text (pretty_print plan (settings "ExplainWidth")))
		(define raw_scans (plan_count plan (quote scan)))
		(define raw_ordered_scans (+
			(plan_count plan (quote scan_order_keys))
			(plan_count plan (quote scan_order))
			(plan_count plan (quote scan_order_multi))))
		(define raw_exists_scans (plan_count plan (quote scan_exists)))
		/* Access schema and values are immutable data carriers, not executable
		plan operations. Discount their two mandatory leaf slots so plan_nodes
		remains comparable to the pre-ABI execution-complexity budget. The raw
		optimizer node counters and plan_bytes still include the complete data. */
		(define raw_scan_access_slots (* 2 (scan_access_count plan)))
		(define raw_plan_nodes (- (tree_count plan)
			raw_scan_access_slots
			(static_scan_access_nodes plan)))
		(define raw_group_caches (plan_count plan (quote group_cache_create)))
		(define serialized_ns (nanotime))
		(define optimizer_telemetry (newsession))
		(define optimized_plan (optimize plan (lambda (stats)
			(optimizer_telemetry "stats" stats))))
		(define optimized_ns (nanotime))
		(define optimizer_stats (optimizer_telemetry "stats"))
		(list (quote resultrow)
			(list (quote list)
				"parse_ns" (- started_ns parse_started_ns)
				"untangle_ns" (- untangled_ns started_ns)
				"reorder_ns" (- reordered_ns untangled_ns)
				"physical_prepare_ns" (- prepared_ns reordered_ns)
				"recipe_emit_ns" (- emitted_ns prepared_ns)
				"lower_ns" (- emitted_ns reordered_ns)
				"optimizer_ns" (optimizer_stats "compile_ns")
				"optimizer_wall_ns" (- optimized_ns serialized_ns)
				"serialize_ns" (- serialized_ns emitted_ns)
				"planner_total_ns" (- emitted_ns started_ns)
				"compile_total_ns" (- optimized_ns parse_started_ns)
				"measured_total_ns" (- optimized_ns parse_started_ns)
				"sql_bytes" sql_bytes
				"ast_nodes" (tree_count query)
				"logical_nodes" (tree_count reordered)
				"plan_nodes" raw_plan_nodes
				"plan_bytes" (strlen plan_text)
				"optimizer_input_nodes" (optimizer_stats "input_nodes")
				"optimizer_output_nodes" (tree_count optimized_plan)
				"optimizer_rewrites" (optimizer_stats "rewrites")
				"optimizer_rejected_rewrites" (optimizer_stats "rejected_rewrites")
				"optimizer_budget_remaining" (optimizer_stats "budget_remaining")
				"optimizer_callback_analyses" (optimizer_stats "callback_analyses")
				"optimizer_callback_clones" (optimizer_stats "callback_clones")
				"query_blocks" (logical_count (ir_root reordered) (quote query-block))
				"group_stages" (logical_count (ir_root reordered) (quote group-stage))
				"union_blocks" (logical_count (ir_root reordered) (quote union-block))
				"scans" raw_scans
				"ordered_scans" raw_ordered_scans
				"exists_scans" raw_exists_scans
				"group_caches" raw_group_caches
				/* Backward-compatible telemetry alias; use group_caches in new integrations. */
				"group_carriers" raw_group_caches)))))

/* Exact base-record carriers for two-leaf joins. The logical tree remains
intact. A unique lookup preserves COUNT multiplicity; grouping by the carrier
PK permits projecting a many-side RecSet without multiplying output rows. */
(define semijoin_count_field? (lambda (expr)
	(match expr
		((symbol aggregate) 1 (symbol +) 0) true
		_ false)))

/* The SQL parser embeds the builtin list constructor in literal IN lists.
It is as stable as its symbolic form; other procedures remain unproven. */
(define semijoin_stable_expr? (lambda (expr)
	(match expr
		((symbol quote) value) true
		((symbol get_column) alias ci col cci) true
		(cons head tail)
		(and (or (equal? head list) (identical? head sql_cast_integer_value)
			(contains? '("list" "and" "or" "equal??" "sql_not" "sql_in" "<" ">" "<=" ">=" "simplify" "intdiv" "sql_cast_integer_value") (string head)))
			(reduce tail (lambda (ok item) (and ok (semijoin_stable_expr? item))) true))
		_ (or (nil? expr) (or (number? expr) (or (string? expr) (or (equal? expr true) (equal? expr false))))))))

(define semijoin_carrier_spec (lambda (block)
	(if (or (not (query_block? block))
		(or (not (equal? (count (qb_sources block)) 2))
			(or (not (empty_list? (qb_stages block)))
				(or (not (nil? (qb_having block))) (not (empty_list? (qb_hidden block)))))))
		nil
		(begin
			(define sources (qb_sources block))
			(define tree (query_block_join_plan block sources))
			(define aliases (join_optimizer_tree_aliases tree))
			(define grouped_sources (filter sources (lambda (src) (source_primary_key_grouped? block src))))
			(define driver (if (single_source? grouped_sources) (car grouped_sources)
				(join_optimizer_source_by_alias sources (car aliases))))
			(define lookup (car (filter sources (lambda (src) (not (equal? (source_alias src) (source_alias driver)))))))
			(define default_alias (qassoc_get (qb_facts block) (quote default_alias) (source_alias (car sources))))
			(define terms (merge_unique (list
				(map (join_optimizer_tree_predicates tree) join_order_pred_expr)
				(split_and_terms (coalesceNil (qb_where block) true))
				(merge (map sources (lambda (src) (split_and_terms (coalesceNil (source_join_expr src) true))))))))
			(define edges (filter terms (lambda (term)
				(not (nil? (union_semijoin_equal_parts driver lookup term))))))
			(define local (filter terms (lambda (term) (not (contains? edges term)))))
			(define driver_terms (filter local (lambda (term)
				(not (expr_refs_sources? default_alias (list lookup) term)))))
			(define lookup_terms (filter local (lambda (term) (not (contains? driver_terms term)))))
			(define fields (expand_query_block_fields sources (qb_fields block) '()))
			(define count_mode (and (equal? (count fields) 2)
				(and (semijoin_count_field? (cadr fields))
					(and (empty_list? (qb_group block)) (empty_list? (qb_order block))))))
			(define grouped_mode (and (not (query_block_has_aggregates? block))
				(and (source_primary_key_grouped? block driver)
					(not (reduce (merge (list (qb_group block) (order_exprs (qb_order block))
						(extract_assoc fields (lambda (_name expr) expr))))
						(lambda (used expr) (or used (expr_refs_sources? default_alias (list lookup) expr))) false)))))
			(define keys (map edges (lambda (term) (union_semijoin_equal_parts driver lookup term))))
			(define lookup_unique (and (not (empty_list? (source_storage_primary_key_columns lookup)))
				(reduce (source_storage_primary_key_columns lookup) (lambda (ok col)
					(and ok (contains? (map keys car) col))) true)))
			(if (and (source_is_base_table? driver) (source_is_base_table? lookup)
				(not (source_outer? driver))
				(or (not (source_outer? lookup))
					(contains? (qassoc_get (qb_facts block) (quote null_rejected_aliases) '()) (source_alias lookup)))
				(not (empty_list? edges))
				(reduce lookup_terms (lambda (ok term)
					(and ok (not (expr_refs_sources? default_alias (list driver) term)))) true)
				(reduce terms (lambda (ok term) (and ok (semijoin_stable_expr? term))) true)
				(or (and count_mode lookup_unique)
					(and grouped_mode
						(reduce (qb_group block) (lambda (ok expr) (and ok (semijoin_stable_expr? expr))) true)
						(reduce (order_exprs (qb_order block)) (lambda (ok expr)
							(and ok (not (nil? (direct_column_name_for_alias driver expr))))) true)
						(reduce (extract_assoc fields (lambda (_title expr) expr)) (lambda (ok expr)
							(and ok (semijoin_stable_expr? expr))) true))))
				(list driver lookup keys (combine_where_terms driver_terms true)
					(combine_where_terms lookup_terms true) count_mode fields)
				nil)))))

/* Indexable local comparisons precede computed residuals when their estimated
saved expression work pays for another scan. All coefficients are costgen's
existing scan and expression primitives. No predicate is discarded. */
(define semijoin_index_term? (lambda (src term)
	(match term
		'(op left right)
		(and (contains? '("equal??" "<" ">" "<=" ">=") (string op))
			(or (and (not (nil? (direct_column_name_for_alias src left)))
				(or (number? right) (string? right)))
				(and (not (nil? (direct_column_name_for_alias src right)))
					(or (number? left) (string? left)))))
		_ false)))

(define semijoin_filter_recset (lambda (src input condition)
	(begin
		(define terms (split_and_terms condition))
		(define indexed (filter terms (lambda (term) (semijoin_index_term? src term))))
		(define residual (filter terms (lambda (term) (not (contains? indexed term)))))
		(if (empty_list? residual)
			(candidate_recset_filter_source src input condition)
			(if (empty_list? indexed)
				(semijoin_residual_recset src input condition)
				(list (quote if)
					(list (quote semijoin_split_filter_wins?) (quoted_runtime_list src)
						(quoted_runtime_list indexed) (count residual) (quote session))
					(semijoin_residual_recset src
						(candidate_recset_filter_source src input (combine_where_terms indexed true))
						(combine_where_terms residual true))
					(semijoin_residual_recset src input condition)))))))

(define semijoin_direct_recset (lambda (spec)
	(begin
		(define driver (nth spec 0))
		(define lookup (nth spec 1))
		(define keys (nth spec 2))
		(define projected (list (quote recset_project_join) (physical_query_tx_symbol)
			(semijoin_filter_recset lookup (source_table_expr lookup) (nth spec 4))
			(quoted_runtime_list (map keys car)) (source_table_expr driver)
			(quoted_runtime_list (map keys cadr))))
		(if (nth spec 5)
			(begin
				(define cols (extract_columns_for_alias driver (nth spec 3)))
				(compile_scan_plan (quote scan) (physical_query_tx_symbol) projected
					(quoted_runtime_list cols)
					(list (quote lambda) (map cols (lambda (col) (scan_callback_symbol_for_alias (source_alias driver) col)))
						(lower_column_expr_for_alias driver (nth spec 3)))
					(quoted_runtime_list '()) (quote scan_count) 0 (quote +) false))
			(candidate_recset_filter_source driver projected (nth spec 3))))))

(define semijoin_output_plan (lambda (block spec accepted result_consumer)
	(begin
		(define driver (car spec))
		(define fields (nth spec 6))
		(if (nth spec 5)
			(semijoin_count_output block fields (list (quote recset_count) accepted) result_consumer)
			(begin
				(define order (coalesceNil (qb_order block) '()))

				(define mapcols (merge_unique (map (extract_assoc fields (lambda (_title expr) expr))
					(lambda (expr) (extract_columns_for_alias driver expr)))))
				(list (quote !begin)
					(if (qassoc_get (qb_facts block) (quote sql_calc_found_rows) false)
						(list (quote session) "found_rows" (list (quote recset_count) accepted)) nil)
					(compile_result_scan_plan result_consumer (list (quote scan_order) (physical_query_tx_symbol) accepted
						(quoted_runtime_list '()) (list (quote lambda) '() true)
						(quoted_runtime_list (map order (lambda (item) (direct_column_name_for_alias driver (car item)))))
						(cons (quote list) (map order (lambda (item)
							(canonical_order_relation (cadr item) (source_column_order_collation driver (direct_column_name_for_alias driver (car item))))))) 0
						(coalesceNil (qb_offset block) 0) (coalesceNil (qb_limit block) -1)
						(quoted_runtime_list mapcols)
						(list (quote lambda) (cons (quote _acc) (map mapcols (lambda (col) (scan_callback_symbol_for_alias (source_alias driver) col))))
							(if (nil? result_consumer)
								(list '!begin (list 'resultrow (cons 'list (map_assoc fields
									(lambda (_title expr) (lower_column_expr_for_alias driver expr))))) '_acc)
								(list 'resultrow (cons 'list (map_assoc fields
									(lambda (_title expr) (lower_column_expr_for_alias driver expr)))))))
						nil false))))))))

(define semijoin_cached_predicate (lambda (spec)
	(begin
		(define driver (car spec))
		(define lookup (cadr spec))
		(define keys (nth spec 2))
		(define local (nth spec 3))
		(define remote (nth spec 4))
		(define columns (merge_unique (list (extract_columns_for_alias driver local) (map keys cadr))))
		(define lookup_columns (merge_unique (list (extract_columns_for_alias lookup remote) (map keys car))))
		(define test (combine_where_terms (cons (lower_column_expr_for_alias lookup remote)
			(map keys (lambda (pair)
				(list (quote equal??) (scan_callback_symbol_for_alias (source_alias lookup) (car pair))
					(list (quote outer) 1 (scan_callback_symbol_for_alias (source_alias driver) (cadr pair))))))) true))
		(define qualified_body (list (quote and) (lower_column_expr_for_alias driver local)
			(list (quote >) (compile_scan_plan (quote scan) nil (source_table_expr lookup)
				(quoted_runtime_list lookup_columns)
				(list (quote lambda) (map lookup_columns (lambda (col) (scan_callback_symbol_for_alias (source_alias lookup) col))) test)
				(quoted_runtime_list '()) (quote scan_count) 0 (quote +) false) 0)))
		(define names (merge (list
			(map columns (lambda (col) (list (scan_callback_symbol_for_alias (source_alias driver) col) (symbol col))))
			(map lookup_columns (lambda (col) (list (scan_callback_symbol_for_alias (source_alias lookup) col) (symbol col)))))))
		(define unqualify (lambda (expr) (match expr
			(cons head tail) (cons (unqualify head) (map tail unqualify))
			_ (qassoc_get names expr expr))))
		(define body (unqualify qualified_body))
		(define name (concat ".predicate:" (stable_structural_hash (list (source_schema driver) (source_storage_relation driver) (source_schema lookup) (source_storage_relation lookup) columns body) true)))
		(list name
			(list (quote createcolumn) (source_table_expr driver) name "any" (quoted_runtime_list '()) (quoted_runtime_list '("temp" true "runtime_only" true))
				(quoted_runtime_list columns)
				(list (quote lambda) (map columns symbol) body))
			(compile_scan_plan (quote scan) (physical_query_tx_symbol) (source_table_expr driver)
				(quoted_runtime_list (list name)) (list (quote lambda) (list (quote accepted)) (list (quote equal?) (quote accepted) true))
				(quoted_runtime_list '()) (quote scan_count) 0 (quote +) false)))))

/* Marker is an identity at execution time; only the root physical emitter may
wrap a plan with it. The SQL frontend then omits its independent count plan. */
(define found_rows_result (lambda (value) value))

(define semijoin_complete_block (lambda (block)
	(make_query_block (qb_schema block) (qb_sources block) (qb_fields block)
		(combine_where_terms (merge_unique (list
			(split_and_terms (coalesceNil (qb_where block) true))
			(map (join_optimizer_tree_predicates (query_block_join_plan block (qb_sources block))) join_order_pred_expr))) true)
		(qb_group block) (qb_having block) (qb_order block) (qb_limit block) (qb_offset block)
		(qb_hidden block) (qb_stages block) (qb_facts block))))

(define semijoin_prejoin_plan (lambda (block spec)
	(begin
		(define complete (semijoin_complete_block block))
		(if (not (physical_prejoin_supported? complete)) nil
			(begin
				(define sources (qb_sources block))
				(define driver (car spec))
				(define lookup (cadr spec))
				(define default_alias (qassoc_get (qb_facts block) (quote default_alias) (source_alias (car sources))))
				(define name (prejoin_table_name complete default_alias))
				(define src (list name (qb_schema block) name false nil nil))
				(define columns (map (extract_columns_for_alias lookup (nth spec 4))
					(lambda (col) (prejoin_column_name sources (source_alias lookup) col))))
				(define declarations (prejoin_source_declarations complete
					(expand_query_block_fields (qb_sources complete) (qb_fields complete) '())))
				(define selected_columns (merge_unique (list (prejoin_primary_key_names (qb_sources complete)) columns)))
				(define src (source_with_declarations src (physical_helper_declarations
					(filter (declarations "columns") (lambda (column) (contains? selected_columns (column "Field"))))
					"rows" (prejoin_primary_key_names (qb_sources complete)))))
				(define prepare (car (physical_prejoin_plan complete nil)))
				(define narrow (lambda (expr)
					(match expr
						(cons (symbol createcolumn) args)
						(if (contains? columns (cadr args)) expr nil)
						(cons (symbol !begin) rest)
						(cons (quote !begin) (map rest narrow))
						_ expr)))
				(define matches (semijoin_filter_recset src (source_table_expr src)
					(prejoin_rewrite_expr sources default_alias name (nth spec 4))))
				(define keys (source_storage_primary_key_columns driver))
				(list name (narrow prepare)
					(candidate_recset_filter_source driver
						(list (quote recset_project_join) (physical_query_tx_symbol) matches
							(quoted_runtime_list (map keys (lambda (col) (prejoin_column_name sources (source_alias driver) col))))
							(source_table_expr driver) (quoted_runtime_list keys)) (nth spec 3))))))))

/* Runtime selection reads only immutable catalog metadata. Keeping the whole
inequality here also handles DML growth, repartitioning and cache eviction
without freezing a statistics-dependent decision in the SQL plan cache. */
(define semijoin_scan_work_ns (lambda (input columns)
	(+ (* (table_shard_count input) planner_membership_scan_invocation_ns)
		(* (scan_estimate input) (+ planner_membership_scan_row_ns
			(* columns planner_membership_filter_column_row_ns))))))

(define semijoin_cache_wins? (lambda (driver lookup cache count_mode)
	(if (nil? cache) false
		(< (if count_mode
			(semijoin_scan_work_ns driver 1)
			(semijoin_scan_work_ns cache 1))
			(+ (semijoin_scan_work_ns lookup 1)
				(* (scan_estimate driver) planner_membership_recset_build_row_ns))))))

(define lower_semijoin_carrier (lambda (block spec result_consumer)
	(begin
		(define driver (car spec))
		(define lookup (cadr spec))
		(define count_mode (nth spec 5))
		(define cached (if count_mode
			(if (equal? (prejoin_source_table_key driver) (prejoin_source_table_key lookup)) nil (semijoin_cached_predicate spec))
			(semijoin_prejoin_plan block spec)))
		(define direct (semijoin_direct_recset spec))
		(define accepted (quote __semijoin_accepted))
		(define output (if count_mode (semijoin_count_output block (nth spec 6) accepted result_consumer)
			(semijoin_output_plan block spec accepted result_consumer)))
		(define direct_plan (list (quote !begin) (list (quote define) accepted direct) output))
		(if (nil? cached) direct_plan
			(begin
				(define name (car cached))
				(define ready (if count_mode
					(list (quote resolve_column_name) (source_schema driver) (source_relation driver) name false)
					(list (quote table) (qb_schema block) false name false (quote tx))))
				(define warm_plan (list (quote !begin) (nth cached 1)
					(list (quote define) accepted (nth cached 2))
					(if count_mode (semijoin_count_output block (nth spec 6) accepted result_consumer) output)))
				(define planning_session (planner_context_session (qb_facts block)))
				(define decision_id (concat "semijoin_carrier:" (stable_structural_hash
					(list (source_schema driver) (source_relation driver) (source_schema lookup) (source_relation lookup)
						(nth spec 2) (nth spec 3) (nth spec 4) count_mode) true)))
				(define driver_table (table (source_schema driver) false (source_storage_relation driver) false nil))
				(define lookup_table (table (source_schema lookup) false (source_storage_relation lookup) false nil))
				(define cache_table (if count_mode driver_table (table (qb_schema block) false name false nil)))
				(define is_ready (if count_mode
					(not (nil? (resolve_column_name (source_schema driver) (source_relation driver) name false)))
					(not (nil? cache_table))))
				(define cache_variant (if count_mode "predicate_cache" "prejoin_recset"))
				(define projected_ns (+ (semijoin_scan_work_ns lookup_table 1)
					(* (scan_estimate driver_table) planner_membership_recset_build_row_ns)))
				(define cached_ns (+
					(if (nil? cache_table) planner_membership_scan_invocation_ns (semijoin_scan_work_ns cache_table 1))
					(if is_ready 0 (if count_mode (* (scan_estimate driver_table) planner_membership_direct_probe_row_ns)
						(+ projected_ns (* (scan_estimate lookup_table) planner_group_relation_build_row_ns))))))
				(define normal_choice (if (and is_ready (< cached_ns projected_ns)) cache_variant "projected_recset"))
				(define chosen (planner_physical_choice decision_id normal_choice (list "projected_recset" cache_variant) planning_session))
				(define forced (planner_physical_override decision_id planning_session))
				(planner_record_physical_decision (list
					(list "decision_id" decision_id) (list "decision" "semijoin_carrier")
					(list "chosen" chosen) (list "selection" (if (nil? forced) "runtime_cost" "forced"))
					(list "reason" "exact_base_records; live_partition_and_cache_costs")
					(list "inputs" (list (list "input_rows" (scan_estimate lookup_table))
						(list "driver_input_rows" (scan_estimate driver_table))
						(list "cache_ready" is_ready)))
					(list "alternatives" (map (list (list "projected_recset" projected_ns) (list cache_variant cached_ns))
						(lambda (entry) (list (list "plan" (car entry)) (list "cost"
							(planner_cost_explain (planner_cost (cadr entry) 0 0 0 0 0 0 0 0 0.5)))))))) planning_session)
				(define budget (list (quote *) (list (quote scan_estimate) (source_table_expr driver)) planner_membership_direct_probe_row_ns))
				(define cold_plan (if count_mode
					(list (quote if)
						(list (quote and)
							(list (quote semijoin_cache_wins?) (source_table_expr driver) (source_table_expr lookup)
								(source_table_expr driver) true)
							(list (quote group_cache_work_paid?) (physical_query_tx_symbol) name budget))
						warm_plan
						/* Work credit follows successful consumption but cannot replace
						the final consumer's native reduction with its own nil result.
						The effect-only API keeps its existing nil completion. */
						(result_consumer_with_cleanup
							(list (list 'define '__semijoin_started (list 'nanotime)))
							(if (nil? result_consumer) (list '!begin direct_plan nil) direct_plan)
							(list (list 'group_cache_candidate_accumulate name
								(list '- (list 'nanotime) '__semijoin_started) nil))))
					direct_plan))
				(if (not (nil? forced)) (if (equal? chosen "projected_recset") direct_plan warm_plan)
					(list (quote with_cache_sources) (physical_query_tx_symbol)
						(list (quote list) (source_table_expr driver) (source_table_expr lookup))
						(list (quote lambda) '() (list (quote if)
							(list (quote and) (if count_mode (list (quote not) (list (quote nil?) ready))
								(list (quote not) (list (quote nil?) ready)))
								(list (quote semijoin_cache_wins?) (source_table_expr driver) (source_table_expr lookup)
									(if count_mode (source_table_expr driver) ready) count_mode))
							warm_plan cold_plan))
						(list (quote lambda) '() direct_plan))))))))
(define semijoin_count_output (lambda (block fields value result_consumer)
	(list (quote if)
		(list (quote and) (list (quote <=) (coalesceNil (qb_offset block) 0) 0)
			(list (quote not) (list (quote equal?) (coalesceNil (qb_limit block) -1) 0)))
		(result_consumer_single result_consumer (list 'resultrow (list 'list (car fields) value)))
		(result_consumer_initialize result_consumer))))

(define semijoin_split_filter_wins? (lambda (src indexed residual_width execution_session)
	(begin
		(define input_rows (scan_estimate (table (source_schema src) false (source_storage_relation src) false nil)))
		(define selectivity (reduce indexed (lambda (value term)
			(* value (join_optimizer_expr_selectivity (list src) (source_alias src) term execution_session))) 1))
		(define matching_rows (* input_rows selectivity))
		(< (+ planner_membership_scan_invocation_ns (* matching_rows planner_membership_recset_build_row_ns))
			(* (- input_rows matching_rows) residual_width planner_membership_expression_operation_row_ns)))))

/* A small unique indexed join can beat constructing a complete projected
carrier. Guard this crossover as well as the runtime cache/direct decision. */
(define semijoin_root_preferred? (lambda (spec cache_name)
	(if (not (nth spec 5)) true
		(begin
			(define driver (table (source_schema (car spec)) false (source_storage_relation (car spec)) false nil))
			(define lookup (table (source_schema (cadr spec)) false (source_storage_relation (cadr spec)) false nil))
			(if (or (nil? driver) (nil? lookup)) false
				(or (and (not (nil? cache_name))
					(not (nil? (resolve_column_name (source_schema (car spec)) (source_relation (car spec)) cache_name false)))
					(semijoin_cache_wins? driver lookup driver true))
					(< (+ (semijoin_scan_work_ns lookup 1)
						(* (scan_estimate driver) planner_membership_recset_build_row_ns))
						(* (scan_estimate driver) planner_membership_direct_probe_row_ns))))))))

/* An index definition over the base table is not proof that a computed range
has been applied to a RecSet boundary. Keep the residual callback explicit;
this also avoids preparing a whole computed column for a small subset. */
(define semijoin_residual_recset (lambda (src input condition)
	(begin
		(define cols (extract_columns_for_alias src condition))
		(list (quote scan_recset) (physical_query_tx_symbol) input
			(quoted_runtime_list '()) (quoted_runtime_list '())
			(quoted_runtime_list cols)
			(list (quote lambda) (map cols (lambda (col) (scan_callback_symbol_for_alias (source_alias src) col)))
				(lower_column_expr_for_alias src condition))))))

(define semijoin_plan_has_operator? (lambda (expr name)
	(match expr
		((symbol quote) _value) false
		(cons head tail) (or (equal? (serialize head) name)
			(or (semijoin_plan_has_operator? head name)
				(reduce tail (lambda (found item) (or found (semijoin_plan_has_operator? item name))) false)))
		_ false)))

(define group_cache_work_paid? (lambda (tx name threshold_ns)
	(begin
		(define candidates (table "system_statistic" false "group_cache_candidates" false tx))
		(if (nil? candidates) false
			(scan tx candidates
				(list 369436175368192 (scan_boundary "equal" "canonical_name" 0 0 true true "" false)) (list name)
				'() (lambda () true) '("accumulated_ns")
				(lambda (_acc elapsed) (>= elapsed threshold_ns)) false (lambda (a b) (or a b)) false)))))
