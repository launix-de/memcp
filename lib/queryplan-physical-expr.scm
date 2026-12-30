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

/* Physical lowering scaffold                                                 */

(define quoted_runtime_list (lambda (xs)
	(list (quote quote) (coalesceNil xs '()))))

(define single_source? (lambda (sources)
	(match (coalesceNil sources '())
		(cons _ '()) true
		_ false)))

/* Like single_source?, but stage-output pseudo-sources (the extra qb_sources
entries group_stage_direct_dependencies_using_indexes adds so a nested
dependency's own dependency-graph edge is discoverable) don't count -- a
domain query block that references one nested presence stage alongside its
own single real table is still a single-base-table domain for lowering
purposes, the nested reference is a dependency to prepare, not a second join
partner. */
(define single_real_source? (lambda (sources)
	(single_source? (filter (coalesceNil sources '()) (lambda (src) (not (source_is_stage_output? src)))))))

(define single_real_source (lambda (sources)
	(car (filter (coalesceNil sources '()) (lambda (src) (not (source_is_stage_output? src)))))))

(define resolve_column_alias (lambda (alias default_alias)
	(if (nil? alias) default_alias alias)))

(define source_alias_matches? (lambda (src default_alias tblvar tbl_ignorecase)
	(begin
		(define ref_alias (resolve_column_alias tblvar default_alias))
		(if (qualified_relation_ref? ref_alias)
			(source_binding_name_matches? src ref_alias tbl_ignorecase)
			(if tbl_ignorecase (equal?? ref_alias (source_alias src))
				(equal? ref_alias (source_alias src)))))))

(define source_for_alias (lambda (sources default_alias tblvar tbl_ignorecase)
	(reduce (coalesceNil sources '()) (lambda (found src)
		(if (not (nil? found))
			found
			(if (source_alias_matches? src default_alias tblvar tbl_ignorecase) src nil)))
		nil)))

(define source_column_name (lambda (src col col_ignorecase) (if (not (string? col)) col (begin (define declaration (source_column_declaration src col col_ignorecase)) (if declaration (declaration "Field") nil)))))

(define source_has_column? (lambda (src col col_ignorecase)
	(not (nil? (source_column_name src col col_ignorecase)))))

(define source_for_unqualified_column (lambda (sources default_alias col col_ignorecase)
	(begin
		(define matches (filter (coalesceNil sources '()) (lambda (src)
			(source_has_column? src col col_ignorecase))))
		(if (equal? (count matches) 1)
			(car matches)
			(if (nil? default_alias)
				nil
				(begin
					(define default_src (source_for_alias matches default_alias nil false))
					(if (nil? default_src) nil default_src)))))))

(define resolve_physical_column_name (lambda (src col col_ignorecase)
	(if (not (string? col)) col
		(if (not (source_is_base_table? src)) col (begin
			(define column (source_column_declaration src col col_ignorecase))
			(if (nil? column) col (sql_column_storage_name column)))))))

/* A membership marker carries one distinguished probe, but its decorrelated
domain can contain additional lookup keys. Both direct and joined scan filters
must bind the whole domain before lowering; otherwise a non-leading key becomes
an unbound symbol in the callback when costing selects the probe alternative. */
(define membership_probe_outer_exprs (lambda (stage probe)
	(cons probe (qassoc_get (gs_facts stage) (quote lookup-keys) '()))))

(define extract_membership_columns_for_alias (lambda (src stage probe)
	(merge_unique (map (membership_probe_outer_exprs stage probe) (lambda (expr)
		(extract_columns_for_alias src expr))))))

(define extract_columns_for_alias (lambda (src expr)
	(if (and (list? expr)
		(and (not (empty_list? expr))
			(expression_equal? (car expr) (symbol "__recmap_call_for_alias"))))
		(if (equal? (source_alias src) (nth expr 1)) (list "$recmap_call") '())
		(if (and (list? expr)
			(and (not (empty_list? expr))
				(expression_equal? (car expr) (symbol "__recmap_call"))))
			(list "$recmap_call")
			(match expr
				((symbol __recmap_call) _recmap) (list "$recmap_call")
				((quote __recmap_call) _recmap) (list "$recmap_call")
				((symbol driver_membership_probe) stage probe)
				(extract_membership_columns_for_alias src stage probe)
				((quote driver_membership_probe) stage probe)
				(extract_membership_columns_for_alias src stage probe)
				((symbol driver_membership_subscan_probe) stage probe)
				(extract_membership_columns_for_alias src stage probe)
				((quote driver_membership_subscan_probe) stage probe)
				(extract_membership_columns_for_alias src stage probe)
				((symbol dml_driver_membership_probe) _fallback_schema stage probe)
				(extract_membership_columns_for_alias src stage probe)
				((quote dml_driver_membership_probe) _fallback_schema stage probe)
				(extract_membership_columns_for_alias src stage probe)
				/* Ordered probes also read outer columns in residual/range predicates.
				Equality lookup keys alone do not describe their driver readset. */
				((symbol scalar_first_probe) stage _requested_col)
				(merge_unique (map (scalar_aggregate_probe_outer_exprs stage) (lambda (key)
					(extract_columns_for_alias src key))))
				((symbol scalar_first_probe) stage _requested_col _stages)
				(merge_unique (map (scalar_aggregate_probe_outer_exprs stage) (lambda (key)
					(extract_columns_for_alias src key))))
				((quote scalar_first_probe) stage requested_col)
				(extract_columns_for_alias src (list (quote scalar_first_probe) stage requested_col))
				((quote scalar_first_probe) stage requested_col _stages)
				(extract_columns_for_alias src (list (quote scalar_first_probe) stage requested_col))
				((symbol scalar_aggregate_probe) stage _requested_col)
				(merge_unique (map (scalar_aggregate_probe_outer_exprs stage) (lambda (expr)
					(extract_columns_for_alias src expr))))
				((quote scalar_aggregate_probe) stage requested_col)
				(extract_columns_for_alias src (list (quote scalar_aggregate_probe) stage requested_col))
				((symbol scalar_cardinality_probe) stage _requested_col)
				(merge_unique (map (qassoc_get (gs_facts stage) (quote lookup-keys) '()) (lambda (key)
					(extract_columns_for_alias src key))))
				((quote scalar_cardinality_probe) stage requested_col)
				(extract_columns_for_alias src (list (quote scalar_cardinality_probe) stage requested_col))
				((symbol get_column) tblvar tbl_ignorecase col col_ignorecase) (if (source_alias_matches? src (source_alias src) tblvar tbl_ignorecase) (list (resolve_physical_column_name src col col_ignorecase)) '())
				((quote get_column) tblvar tbl_ignorecase col col_ignorecase) (if (source_alias_matches? src (source_alias src) tblvar tbl_ignorecase) (list (resolve_physical_column_name src col col_ignorecase)) '())
				(cons head tail) (merge_unique (map tail (lambda (item) (extract_columns_for_alias src item))))
				_ '())))))

(define lower_column_expr_for_alias_in_context (lambda (src expr probe_work_rows)
	(match expr
		(cons (symbol sql-typed-operation) _parts)
		(lower_column_expr_for_alias_in_context src (sql_typed_operation_formula expr) probe_work_rows)
		/* Emit the ordinary membership call so scan access extraction sees
		the native RecSet boundary, rather than an opaque apply callback. */
		((symbol apply) ((symbol get_column) _alias _ci "$recset_contains" _cci) ((symbol list) recset))
		(recset_contains_call_expr (lower_column_expr_for_alias_in_context src recset probe_work_rows))
		((symbol __recmap_call_for_alias) _alias recmap cols mapper if_null)
		(list (symbol "__recmap_call") recmap cols mapper if_null)
		((symbol driver_membership_probe) stage probe)
		(lower_driver_membership_probe_expr (list src) (source_alias src) stage probe)
		((quote driver_membership_probe) stage probe)
		(lower_driver_membership_probe_expr (list src) (source_alias src) stage probe)
		((symbol driver_membership_subscan_probe) stage probe)
		(lower_driver_membership_probe_expr (list src) (source_alias src) stage probe)
		((quote driver_membership_subscan_probe) stage probe)
		(lower_driver_membership_probe_expr (list src) (source_alias src) stage probe)
		((symbol dml_driver_membership_probe) fallback_schema stage probe)
		(lower_dml_driver_membership_probe_expr (list src) (source_alias src) fallback_schema stage probe)
		((quote dml_driver_membership_probe) fallback_schema stage probe)
		(lower_dml_driver_membership_probe_expr (list src) (source_alias src) fallback_schema stage probe)
		((symbol scalar_first_probe) stage requested_col)
		(lower_scalar_first_probe_expr (list src) (source_alias src) stage requested_col (list stage) probe_work_rows (quote value))
		((symbol scalar_first_probe) stage requested_col stages)
		(lower_scalar_first_probe_expr (list src) (source_alias src) stage requested_col stages probe_work_rows (quote value))
		((quote scalar_first_probe) stage requested_col)
		(lower_scalar_first_probe_expr (list src) (source_alias src) stage requested_col (list stage) probe_work_rows (quote value))
		((quote scalar_first_probe) stage requested_col stages)
		(lower_scalar_first_probe_expr (list src) (source_alias src) stage requested_col stages probe_work_rows (quote value))
		((symbol scalar_aggregate_probe) stage requested_col)
		(lower_scalar_aggregate_probe_expr (list src) (source_alias src) stage requested_col
			(physical_query_tx_symbol))
		((quote scalar_aggregate_probe) stage requested_col)
		(lower_scalar_aggregate_probe_expr (list src) (source_alias src) stage requested_col
			(physical_query_tx_symbol))
		((symbol scalar_cardinality_probe) stage requested_col)
		(lower_scalar_cardinality_probe_expr (list src) (source_alias src) stage requested_col)
		((quote scalar_cardinality_probe) stage requested_col)
		(lower_scalar_cardinality_probe_expr (list src) (source_alias src) stage requested_col)
		((symbol coalesceNil) inner default)
		(lower_column_expr_for_join_in_context
			(list src) (source_alias src)
			(list (symbol "coalesceNil") inner default) probe_work_rows)
		((quote coalesceNil) inner default)
		(lower_column_expr_for_join_in_context (list src) (source_alias src)
			(list (symbol "coalesceNil") inner default) probe_work_rows)
		((symbol get_column) tblvar tbl_ignorecase col col_ignorecase) (scan_callback_symbol_for_alias (resolve_column_alias tblvar (source_alias src)) (resolve_physical_column_name src col col_ignorecase))
		((quote get_column) tblvar tbl_ignorecase col col_ignorecase) (scan_callback_symbol_for_alias (resolve_column_alias tblvar (source_alias src)) (resolve_physical_column_name src col col_ignorecase))
		(cons head tail) (sql_bound_scalar_call head (map tail (lambda (item)
			(lower_column_expr_for_alias_in_context src item probe_work_rows))))
		_ expr)))

(define lower_column_expr_for_alias (lambda (src expr)
	(lower_column_expr_for_alias_in_context src expr nil)))

(define scalar_first_probe_parts (lambda (ag)
	(match ag
		'(((symbol scalar_order_value) value_expr order_exprs dirs offset_value) _reduce _neutral)
		(list value_expr order_exprs dirs offset_value)
		'(((quote scalar_order_value) value_expr order_exprs dirs offset_value) _reduce _neutral)
		(list value_expr order_exprs dirs offset_value)
		'(((symbol scalar_order_value) value_expr order_expr dir) _reduce _neutral)
		(list value_expr (list order_expr) (list dir) 0)
		'(((quote scalar_order_value) value_expr order_expr dir) _reduce _neutral)
		(list value_expr (list order_expr) (list dir) 0)
		'(value_expr _reduce _neutral)
		(list value_expr '() '() 0)
		'(value_expr _reduce _neutral _finalize)
		(list value_expr '() '() 0)
		_ (neumann_fail "build_queryplan" "scalar-first probe expects aggregate descriptor"))))

(define scalar_first_probe_aggregate (lambda (stage requested_col)
	(reduce (gs_aggregates stage) (lambda (found ag)
		(if (not (nil? found))
			found
			(if (or
				(equal? (aggregate_col_name ag) requested_col)
				(equal? (group_stage_aggregate_column stage ag) requested_col))
				ag nil)))
		nil)))

(define scalar_first_probe_outer_symbol? (lambda (sources expr)
	(and (equal? expr (symbol (string expr)))
		(reduce (coalesceNil sources '()) (lambda (found src)
			(or found
				(match (string expr)
					(concat alias "." _col) (equal? alias (source_alias src))
					_ false))) false))))

(define mark_scalar_first_probe_outer_symbols (lambda (sources expr)
	(match expr
		((symbol quote) _value) expr
		((quote quote) _value) expr
		((symbol outer) _depth _value) expr
		((quote outer) _depth _value) expr
		(cons head tail) (cons head (map tail (lambda (item)
			(mark_scalar_first_probe_outer_symbols sources item))))
		_ (if (scalar_first_probe_outer_symbol? sources expr)
			(list (quote outer) 1 expr)
			expr))))

/* Only already bound direct native columns provide these contracts. No
frontend compiler callback, backend lookup, runtime tag or inferred symbol type. */
(define scalar_probe_native_column_info (lambda (sources default_alias expression)
	(match expression
		((symbol get_column) alias alias_case column column_case)
		(if (nil? alias) nil (begin
			(define source (source_for_alias sources default_alias alias alias_case))
			(if (or (nil? source) (not (source_is_native_table? source))) nil
				(if (nil? (source_column_declaration source column column_case)) nil
					(sql_source_column_info sources source expression alias column column_case)))))
		_ nil)))

(define scalar_probe_pad_key_contract (lambda (sources default_alias source key lookup)
	(sql_pad_space_equality_contract
		(scalar_probe_native_column_info (list source) (source_alias source) key)
		(scalar_probe_native_column_info sources default_alias lookup))))

(define scalar_first_probe_key_terms (lambda (sources default_alias src keys lookup_keys nulls_not_distinct)
	(begin
		(define alias (source_alias src))
		(map (produceN (count keys)) (lambda (i)
			/* Identical syntax can describe different inner and caller rows,
			as in a partition window over its own input. Only a parameter key
			outside the inner source labels one binding without a row predicate. */
			(if (and (correlation_binding_identity? (nth keys i) (nth lookup_keys i))
				(or (query_session_read? (nth keys i))
					(and (source_is_base_table? src)
						(not (stage_lookup_expr_resolves_in_sources?
							(list src) alias (nth keys i)))))) true
				(begin
					(define same_binding (or nulls_not_distinct (query_session_read? (nth keys i))))
					(define contract (if same_binding nil
						(scalar_probe_pad_key_contract sources default_alias src
							(nth keys i) (nth lookup_keys i))))
					(define left (lower_column_expr_for_alias src (nth keys i)))
					(define right (mark_scalar_first_probe_outer_symbols sources
						(lower_column_expr_for_join sources default_alias (nth lookup_keys i))))
					(if same_binding
						(group_session_key_equal_expr left right)
						(sql_pad_space_equality_formula contract left right)))))))))

(define expr_source_alias (lambda (expr)
	(match expr
		((symbol get_column) tblvar _ignorecase _col _col_ignorecase) tblvar
		((quote get_column) tblvar _ignorecase _col _col_ignorecase) tblvar
		_ nil)))

(define source_alias_exists? (lambda (sources alias)
	(reduce (coalesceNil sources '()) (lambda (found src)
		(or found (equal? (source_alias src) alias)))
		false)))

(define query_key_term_alias (lambda (sources key_expr)
	(begin
		(define alias (expr_source_alias key_expr))
		(if (and (not (nil? alias)) (source_alias_exists? sources alias))
			alias
			nil))))

(define query_sources_with_key_terms (lambda (sources terms)
	(map (coalesceNil sources '()) (lambda (src)
		(begin
			(define alias (source_alias src))
			(define source_terms (filter terms (lambda (term)
				(equal? (nth term 0) alias))))
			(list
				(source_alias src)
				(source_schema src)
				(source_relation src)
				(source_outer? src)
				(combine_where_terms
					(cons (source_join_expr src) (map source_terms (lambda (term) (nth term 1))))
					true) (source_declarations src)))))))

(define presence_bool_stage_output_expr? (lambda (expr)
	(match expr
		((symbol >) ((symbol coalesceNil) ((symbol get_column) tblvar _ignorecase col _col_ignorecase) 0) 0)
		(and (expr_refs_stage_output_alias? (list (quote get_column) tblvar false col false)) true)
		((quote >) ((quote coalesceNil) ((quote get_column) tblvar _ignorecase col _col_ignorecase) 0) 0)
		(and (expr_refs_stage_output_alias? (list (quote get_column) tblvar false col false)) true)
		((symbol >) ((quote coalesceNil) ((quote get_column) tblvar _ignorecase col _col_ignorecase) 0) 0)
		(and (expr_refs_stage_output_alias? (list (quote get_column) tblvar false col false)) true)
		((quote >) ((symbol coalesceNil) ((symbol get_column) tblvar _ignorecase col _col_ignorecase) 0) 0)
		(and (expr_refs_stage_output_alias? (list (quote get_column) tblvar false col false)) true)
		_ false)))

(define scalar_first_query_probe_direct_nested_stages (lambda (all_stages stage expand)
	(begin
		(define input (gs_input stage))
		(define fact_catalog (group_stage_lowering_catalog stage))
		(define probe_catalog (qassoc_get (gs_facts stage) (quote probe_catalog) '()))
		(define stage_lookup (lowering_catalog_rebind all_stages
			(expand
				(merge_stage_catalogs (list all_stages
					(if (lowering_catalog? fact_catalog)
						(lowering_catalog_stages fact_catalog)
						(coalesceNil fact_catalog '()))
					probe_catalog
					(nested_stage_catalog stage))))))
		(define direct_stages (unique_stages_by_id (merge (list
			(qb_stages input)
			(stage_outputs_from_sources_using stage_lookup (qb_sources input))))))
		/* Direct probes own this subtree even when the consumer did not need an
		explicit promotion marker. Keep the complete immutable catalog on every
		nested group so its prepare plan can resolve transitive stage-output
		sources before scanning their physical carriers. */
		(map direct_stages (lambda (nested_stage)
			(if (group_stage? nested_stage)
				(group_stage_with_stage_catalog nested_stage stage_lookup)
				nested_stage))))))

(define scalar_first_query_probe_nested_stages_using_index (lambda (direct_stages closure_index)
	(unique_stages_by_id (merge (list
		direct_stages
		(merge (map direct_stages (lambda (nested_stage)
			(get_assoc closure_index (logical_stage_key nested_stage))))))))))

(define scalar_access_probe_entry_add (lambda (expr state)
	(begin
		(define key (stable_structural_hash expr true))
		(if (has_assoc? (cadr state) key) state
			(list (append (car state) (list expr
				(symbol (concat "__scalar_access_key_" (count (car state))))))
				(set_assoc (cadr state) key true))))))

(define scalar_access_probe_expr_contains_independent? (lambda (src expr)
	(match expr
		((symbol scalar_first_probe) stage _requested_col) (begin
			(define lookup_keys (qassoc_get (gs_facts stage) (quote lookup-keys) '()))
			(not (reduce lookup_keys (lambda (found key)
				(or found (not (empty_list? (extract_columns_for_alias src key))))) false)))
		((quote scalar_first_probe) stage requested_col)
		(scalar_access_probe_expr_contains_independent? src
			(list (symbol "scalar_first_probe") stage requested_col))
		((symbol scalar_first_probe) stage requested_col _dependencies)
		(scalar_access_probe_expr_contains_independent? src
			(list (symbol "scalar_first_probe") stage requested_col))
		((quote scalar_first_probe) stage requested_col _dependencies)
		(scalar_access_probe_expr_contains_independent? src
			(list (symbol "scalar_first_probe") stage requested_col))
		(cons _head tail) (reduce tail (lambda (found item)
			(or found (scalar_access_probe_expr_contains_independent? src item))) false)
		_ false)))

/* Volatility and executable dependency freshness have one common owner. */
(define scalar_access_probe_expr_volatile? (lambda (expr)
	(match expr
		((symbol quote) _datum) false
		(cons head tail)
		(or (coalesceNil (fresh_invocation_intrinsics head) false)
			(scalar_access_probe_expr_volatile? head)
			(reduce tail (lambda (found item)
				(or found (scalar_access_probe_expr_volatile? item))) false))
		_ false)))

(define scalar_access_probe_entry_add_if_independent (lambda (stages src expr state)
	(if (and (scalar_access_probe_expr_contains_independent? src expr)
		(query_result_reusable_using_stages? stages expr))
		(scalar_access_probe_entry_add expr state)
		state)))

(define scalar_access_probe_entries_acc (lambda (stages src expr state)
	(match expr
		((symbol equal??) left right) (begin
			(define left_col (direct_column_name_for_alias src left))
			(define right_col (direct_column_name_for_alias src right))
			(define candidate (if (and (not (nil? left_col))
				(and (nil? right_col) (empty_list? (extract_columns_for_alias src right)))) right
				(if (and (not (nil? right_col))
					(and (nil? left_col) (empty_list? (extract_columns_for_alias src left)))) left nil)))
			(if (nil? candidate) state
				(scalar_access_probe_entry_add_if_independent stages src candidate state)))
		((quote equal??) left right)
		(scalar_access_probe_entries_acc stages src (list (symbol "equal??") left right) state)
		(cons head tail) (if (or (equal? head (symbol "if"))
			(equal? head (quote if))) state
			(reduce tail (lambda (acc item)
				(scalar_access_probe_entries_acc stages src item acc)) state))
		_ state)))

(define scalar_access_probe_entries (lambda (stages src expr)
	(car (scalar_access_probe_entries_acc stages src expr (list '() '())))))

(define replace_scalar_access_probe_entries (lambda (entries expr)
	(begin
		(define replacement (reduce entries (lambda (found entry)
			(if (not (nil? found)) found
				(if (equal? expr (car entry)) (cadr entry) nil))) nil))
		(if (not (nil? replacement)) replacement
			(match expr
				(cons head tail) (cons head (map tail (lambda (item)
					(replace_scalar_access_probe_entries entries item))))
				_ expr)))))

(define bind_scalar_access_probes (lambda (sources default_alias entries expr)
	(reduce (reverse entries) (lambda (body entry)
		(list
			(list (quote lambda) (list (cadr entry)) body)
			(lower_column_expr_for_join_in_context
				sources default_alias (car entry) 1))) expr)))

/* A nested scalar which depends only on the outer probe invocation is an
access parameter, not a row predicate. Bind it before compiling this scan so
OR/range analysis can retain the local indexes instead of evaluating the
complete nested probe inside every candidate-row callback. */
(define lower_direct_scalar_query_probe (lambda (input value_expr partition_limit on_overflow)
	(begin
		(define sources (qb_sources input))
		(if (and (empty_list? sources)
			(and (empty_list? (qb_stages input))
				(and (empty_list? (qb_group input))
					(and (nil? (qb_having input))
						(and (empty_list? (qb_order input))
							(and (nil? (qb_limit input)) (nil? (qb_offset input))))))))
			(if (and (number? partition_limit) (<= partition_limit 0))
				nil
				(list (quote if)
					(lower_column_expr_for_join sources nil (coalesceNil (qb_where input) true))
					(lower_column_expr_for_join sources nil value_expr) nil))
			(if (and (single_source? sources)
				(and (source_is_base_table? (car sources))
					(and (empty_list? (qb_stages input))
						(and (empty_list? (qb_group input))
							(and (nil? (qb_having input))
								(and (empty_list? (qb_order input))
									(and (nil? (qb_limit input)) (nil? (qb_offset input)))))))))
				(begin
					(define src (car sources))
					/* A pushed domain key also stays in WHERE for the driver.
					A direct scan consumes both positions. Test the same bound
					column/parameter pair once, retaining all other predicates. */
					(define pushed (source_join_expr src))
					(define residual (coalesceNil (qb_where input) true))
					(define condition (if (and (match pushed
						((quote equal??) key param) (and (simple_column_expr? key) (symbol? param))
						_ false)
						(expression_equal? pushed residual))
						residual
						(combine_where pushed residual)))
					(define access_probes (scalar_access_probe_entries (query_block_stage_lookup input) src condition))
					/* A nested probe can carry an entire stage catalog. With no
					access parameters both expressions are already final. */
					(define effective_condition (if (empty_list? access_probes) condition
						(replace_scalar_access_probe_entries access_probes condition)))
					(define effective_value_expr (if (empty_list? access_probes) value_expr
						(replace_scalar_access_probe_entries access_probes value_expr)))
					(define filtercols (extract_columns_for_alias src effective_condition))
					(define mapcols (extract_columns_for_alias src effective_value_expr))
					(define check_cardinality (equal? on_overflow (quote error)))
					(define raw_probe (compile_scan_plan (quote scan_order)
						(physical_query_tx_symbol)
						(source_table_expr src)
						(cons (quote list) filtercols)
						(list (quote lambda)
							(map filtercols (lambda (col) (symbol (concat (source_alias src) "." col))))
							(lower_column_expr_for_alias src effective_condition))
						(quoted_runtime_list '())
						(quoted_runtime_list '())
						0
						0
						partition_limit
						(cons (quote list) mapcols)
						(scan_mapreduce_expr
							(map mapcols (lambda (col) (symbol (concat (source_alias src) "." col))))
							(if check_cardinality
								(scalar_query_probe_reduce_cardinality)
								(scalar_once_reduce_first))
							(lower_column_expr_for_alias src effective_value_expr))
						(if check_cardinality
							(list (quote quote) scalar_query_probe_empty)
							nil)
						false))
					(bind_scalar_access_probes sources (source_alias src) access_probes (if check_cardinality
						(list
							(list (quote lambda) (list (quote __scalar_probe_result))
								(list (quote if)
									(list (quote and)
										(list (quote symbol?) (quote __scalar_probe_result))
										(list (quote equal?) (quote __scalar_probe_result)
											(list (quote quote) scalar_query_probe_empty)))
									nil
									(quote __scalar_probe_result)))
							raw_probe)
						raw_probe)))
				nil)))))

(define physical_expr_refs_unconsumed_stage_output_alias? (lambda (expr aliases)
	(match expr
		((symbol quote) _datum) false
		/* A physical probe owns the logical stage descriptor embedded in its marker.
		Aliases inside that descriptor are inputs to the probe lowerer, not free
		columns in the surrounding query block. */
		((symbol scalar_first_probe) _stage _requested_col) false
		((quote scalar_first_probe) _stage _requested_col) false
		((symbol scalar_first_probe) _stage _requested_col _dependencies) false
		((quote scalar_first_probe) _stage _requested_col _dependencies) false
		((symbol scalar_aggregate_probe) _stage _requested_col) false
		((quote scalar_aggregate_probe) _stage _requested_col) false
		((symbol scalar_cardinality_probe) _stage _requested_col) false
		((quote scalar_cardinality_probe) _stage _requested_col) false
		((symbol get_column) tblvar _tbl_ignorecase _col _col_ignorecase)
		(contains? aliases tblvar)
		((quote get_column) tblvar _tbl_ignorecase _col _col_ignorecase)
		(contains? aliases tblvar)
		(cons _head tail) (reduce tail (lambda (found item)
			(or found (physical_expr_refs_unconsumed_stage_output_alias? item aliases))) false)
		_ false)))

(define query_block_refs_unconsumed_stage_output_alias? (lambda (block aliases)
	(reduce (merge (list (projection_exprs (qb_fields block))
		(list (qb_where block) (qb_having block)) (qb_group block)
		(order_item_exprs (qb_order block)) (projection_exprs (qb_hidden block))
		(source_join_exprs (qb_sources block)))) (lambda (found expr)
			(or found (physical_expr_refs_unconsumed_stage_output_alias? expr aliases))) false)))

/* Invocation group packets are lexical capabilities. Their producer and the
complete scalar consumer share one frame; a session once callback cannot
publish a definition into its caller. Reusable group recipes keep their
existing lazy preparation and dependency order. */
(define scalar_probe_stage_prepare_exprs (lambda (catalog selected) (begin
	/* Selection, dependency grouping and producer emission all ask the same
	lexical lifetime question. Share its existing compile-only directory across
	these passes, without changing the catalog stored on a stage. */
	(define catalog (if (or (empty_list? selected) (lowering_catalog? catalog))
		catalog (make_indexed_lowering_catalog catalog nil)))
	(merge (list
		(lazy_stage_prepare_bindings catalog (filter selected (lambda (stage)
			(and (group_stage? stage) (not (invocation_group_stage? catalog stage))))))
		(map selected (lambda (stage)
			(if (invocation_group_stage? catalog stage)
				(list '!begin (lower_stage_prepare_using catalog catalog stage true)
					(prepared_stage_binding stage))
				(group_stage? stage) (stage_prepare_call_expr stage)
				(lower_stage_prepare_using catalog catalog stage true)))))))))

/* Inline candidates are not necessarily consumed. A retained relational
source still needs its actual producer before eager-ready metadata is applied.
These selected roots keep the existing nested-dependency preparation owner;
this runs inside the already bound scalar D invocation, never outside it. */
(define scalar_query_probe_prepare_stages_for_input (lambda (catalog selected input)
	(unique_stages_by_id (merge (list selected
		(stage_outputs_from_sources_using catalog (qb_sources input))
		(group_cache_stages_from_sources catalog (qb_sources input)))))))
(define lower_scalar_first_query_probe_expr_using (lambda (stage value_expr keys lookup_keys nested_stages prepare_stages inline_probe_stages partition_limit)
	(begin
		(define input (gs_input stage))
		(define inline_probe_ids (stage_id_set inline_probe_stages))
		(define inline_probe_sources (filter (qb_sources input) (lambda (src)
			(and (stage_output_relation? (source_relation src))
				(has_assoc? inline_probe_ids (stage_output_relation_id (source_relation src)))))))
		(define inline_probe_aliases (map inline_probe_sources source_alias))
		(define keyed_terms (map (produceN (count keys)) (lambda (i)
			(list (query_key_term_alias (qb_sources input) (nth keys i))
				(list (quote equal??) (nth keys i) (nth lookup_keys i))))))
		/* Keep correlation predicates in the relational filter even when they can
		also annotate an inner source for pushdown. The first source is the physical
		driver and therefore has no consuming join edge on which its join expression
		could otherwise be evaluated. An outer-domain-only key labels the scalar
		partition but does not constrain an input row; its correlation is already
		represented by the input query. Computed or multi-source keys still read
		inner rows even when no direct column permits optional ON pushdown. */
		(define where_key_terms (map
			(filter keyed_terms (lambda (term)
				(expr_refs_sources? nil
					(filter (qb_sources input) (lambda (source)
						(not (contains? inline_probe_aliases (source_alias source)))))
					(nth term 1))))
			(lambda (term) (nth term 1))))
		/* The selected scalar value normally lives outside this input.
		Carry it through both selection passes so the projection proof sees
		the actual consumer and only rewrites sources it can retire. */
		(define recursive_value_title "__recursive_probe_value")
		(define keyed_input (make_query_block
			(qb_schema input)
			(query_sources_with_key_terms (qb_sources input) keyed_terms)
			(list recursive_value_title value_expr)
			(combine_where_terms (cons (qb_where input) where_key_terms) true)
			(qb_group input)
			(qb_having input)
			(qb_order input)
			(qb_limit input)
			(qb_offset input)
			(qb_hidden input)
			(qb_stages input)
			(qb_facts input)))
		(define probe_input (if (empty_list? inline_probe_sources)
			keyed_input
			(query_block_with_selected_probe_sources_using
				nested_stages inline_probe_sources keyed_input)))
		(define probe_value_expr (field_expr_by_title (qb_fields probe_input) recursive_value_title false))
		/* Re-enter the ordinary probe-selection pass for dependencies that remain
		after the explicit bounded dominance choices above. Accept that alternative
		only when it consumes every relational stage source and every stage-output
		column. This structural proof prevents a partially rewritten plan from
		dropping the LEFT-JOIN NULL extension of an unresolved dependency. */
		/* The enclosing probe already costed these presence inputs against
		the full caller population. A single partition's LIMIT cannot justify
		replacing their shared preparation with a fresh lookup per caller. */
		(define shared_presence (and (not (empty_list? prepare_stages))
			(reduce prepare_stages (lambda (closed child)
				(and closed (presence_probe_stage? child)
					(source_is_base_table? (gs_input child))
					(not (stage_has_residual_outer_refs? child))
					(query_result_reusable_using_stages? nested_stages child))) true)))
		(define recursively_prepared_input (if shared_presence probe_input
			(query_block_without_stages_after_prepare_using nested_stages probe_input)))
		(define original_stage_aliases (source_aliases (filter (qb_sources probe_input)
			(lambda (source) (stage_output_relation? (source_relation source))))))
		(define removed_stage_aliases (filter original_stage_aliases (lambda (alias)
			(not (contains? (source_aliases (qb_sources recursively_prepared_input)) alias)))))
		(define recursively_consumed (and (not shared_presence)
			(<= (count (qb_sources recursively_prepared_input)) 1)
			(empty_list? (filter (qb_sources recursively_prepared_input)
				(lambda (source) (stage_output_relation? (source_relation source)))))
			(empty_list? (group_cache_stages_from_sources nested_stages (qb_sources recursively_prepared_input)))
			(reduce nested_stages (lambda (groups_only candidate) (and groups_only (group_stage? candidate))) true)
			(not (query_block_refs_unconsumed_stage_output_alias? recursively_prepared_input removed_stage_aliases))))
		(define effective_probe_value_expr (if recursively_consumed
			(field_expr_by_title (qb_fields recursively_prepared_input) recursive_value_title false)
			probe_value_expr))
		(define effective_prepare_stages (if recursively_consumed '()
			(scalar_query_probe_prepare_stages_for_input nested_stages prepare_stages probe_input)))
		(define raw_prepared_input (if recursively_consumed
			recursively_prepared_input
			(query_block_without_stages_after_eager_prepare_using nested_stages probe_input)))
		(define prepared_input (if (empty_list? effective_prepare_stages)
			(query_block_with_stage_catalog raw_prepared_input '()
				(query_block_lowering_catalog raw_prepared_input))
			raw_prepared_input))
		(define bounded_prepared_input (make_query_block
			(qb_schema prepared_input)
			(qb_sources prepared_input)
			(qb_fields prepared_input)
			(qb_where prepared_input)
			(qb_group prepared_input)
			(qb_having prepared_input)
			(stage_partition_order stage)
			partition_limit
			(stage_partition_offset stage)
			(qb_hidden prepared_input)
			(qb_stages prepared_input)
			(begin
				(define bounded_facts (qassoc_set
					(qassoc_set (qb_facts prepared_input)
						(quote join_order_planning_offset) (stage_partition_offset stage))
					(quote join_order_planning_limit) partition_limit))
				(if (> (count (filter (qb_sources prepared_input) source_is_base_table?)) 1)
					(qassoc_set bounded_facts (quote joined_limit_semantic) true)
					bounded_facts))))
		/* The direct leaf has no ordering/offset consumer. Ordered FIRST must
		use the existing bounded relational input, which owns its complete sort,
		offset and partition limit before the scalar reducer observes rows. */
		(define direct_probe (if (and (empty_list? effective_prepare_stages)
			(empty_list? (stage_partition_order stage))
			(equal? (coalesceNil (stage_partition_offset stage) 0) 0))
			(lower_direct_scalar_query_probe prepared_input effective_probe_value_expr partition_limit
				(qassoc_get (gs_facts stage) (quote on_overflow) nil))
			nil))
		(define probe_expr (if (nil? direct_probe)
			(begin
				(define reduced (lower_query_block_as_dataset_reduce
					bounded_prepared_input
					(list "__value" effective_probe_value_expr)
					(list (quote lambda) (list (quote __value)) (quote __value))
					(if (equal? (qassoc_get (gs_facts stage) (quote on_overflow) nil) (quote error))
						(scalar_query_probe_reduce_cardinality)
						(scalar_query_probe_reduce_first))
					(list (quote quote) scalar_query_probe_empty)
					nil))
				(list
					(list (quote lambda) (list (quote __scalar_probe_result))
						(list (quote if)
							(list (quote and)
								(list (quote symbol?) (quote __scalar_probe_result))
								(list (quote equal?) (quote __scalar_probe_result) (list (quote quote) scalar_query_probe_empty)))
							nil
							(quote __scalar_probe_result)))
					reduced))
			direct_probe))
		(if (or (not (empty_list? (qb_order input)))
			(or (not (nil? (qb_limit input))) (not (nil? (qb_offset input)))))
			(neumann_fail "build_queryplan" "scalar-first query probe cannot preserve nested ORDER/LIMIT yet")
			(begin
				(define raw_probe (if (not (empty_list? effective_prepare_stages))
					(cons (quote !begin)
						(merge (list
							(scalar_probe_stage_prepare_exprs nested_stages effective_prepare_stages)
							(lower_stage_materialize_all effective_prepare_stages)
							(list probe_expr))))
					probe_expr))
				/* An inner EXISTS is false for an unmatched member of an
				existing row. If the enclosing scalar selects no row, its
				result is NULL regardless of the projected expression. */
				(if (and (presence_probe_stage? stage) (presence_bool_stage_output_expr? value_expr))
					(list (quote coalesceNil) raw_probe false)
					raw_probe))))))

(define bounded_scalar_query_probe_inline_presence_stages (lambda (closure_index stage_catalog direct_stages probe_work_rows planning_session)
	(begin
		(define stage_catalog (lowering_catalog_stages stage_catalog))
		(define eligible_stages (filter direct_stages (lambda (nested_stage)
			(and (group_stage? nested_stage)
				(and (or (presence_probe_stage? nested_stage)
					(not (stage_shared_prepare? nested_stage)))
					(and (scalar_or_presence_probe_stage? nested_stage)
						(and (not (stage_has_residual_outer_refs? nested_stage))
							(stage_direct_probe_cost_preferred? nested_stage probe_work_rows planning_session))))))))
		(define one_dependency_chain (reduce direct_stages (lambda (found root)
			(or found
				(begin
					(define stage_catalog (lowering_catalog_stages stage_catalog))
					(define closure_ids (stage_id_set
						(get_assoc closure_index (logical_stage_key root))))
					(reduce direct_stages (lambda (covered candidate)
						(and covered (has_assoc? closure_ids (gs_id candidate)))) true)))) false))
		/* A scalar dependency closure is one physical choice. Mixing direct scalar
		children with prepared parents duplicates work, while independent sibling
		projections must retain their shared carrier instead of emitting one scan per
		output column. A 0:1 presence stage without a semantically equivalent sibling
		can own its closure and use scan_exists beside prepared scalar siblings.
		Equivalent presence stages retain their combined carrier instead of repeating
		their enclosing scalar probes, including correlated stages whose concrete
		aliases prevent eager preparation. */
		(if (and one_dependency_chain
			(equal? (count eligible_stages) (count direct_stages)))
			eligible_stages
			(begin
				(define stage_catalog (lowering_catalog_stages stage_catalog))
				(define eligible_presence_stages (filter eligible_stages presence_probe_stage?))
				/* No candidate consumes these signatures when the eligible set is empty. */
				(if (empty_list? eligible_presence_stages) '()
					(begin
						(define semantic_signatures (stage_semantic_signature_index stage_catalog))
						(filter eligible_presence_stages (lambda (stage)
							(begin
								(define stage_catalog (lowering_catalog_stages stage_catalog))
								(define signature (get_assoc semantic_signatures (gs_id stage)))
								(equal? (count (filter stage_catalog (lambda (candidate)
									(and (group_stage? candidate)
										(equal? signature (get_assoc semantic_signatures (gs_id candidate))))))) 1)))))))))))

/* A single SQL coordinate has no separators. Emit its tuple delimiters
once in the plan and use the same scalar serializer as the tuple writer. */
(define scalar_probe_serialized_key (lambda (prefix keys)
	(if (equal? (count keys) 1)
		(list 'concat prefix "(" (list 'serialize (car keys)) ")")
		(list 'concat prefix (list 'serialize (cons 'list keys))))))

/* A nested scalar probe can be reached from several projection and join
callbacks for the same correlation key. Keep that exact value in the query
scope so only the first callback executes the relational probe. The scope is
cancelled with the owning query and the transaction is passed to the producer,
so visibility and cancellation semantics remain unchanged. */
(define memoize_scalar_query_probe (lambda (stages stage lookup_keys lowered)
	(if (or (empty_list? lookup_keys) (not (query_result_reusable_using_stages? stages stage)))
		lowered
		(list
			(physical_query_session_symbol)
			"get_or_compute_scoped"
			(physical_query_scope_symbol)
			(scalar_probe_serialized_key
				(concat "__scalar_nested_probe_"
					(fnv_hash (serialize (list (gs_id stage) lowered))) ":") lookup_keys)
			(quote tx)
			(list (quote lambda) (list (quote tx)) lowered)))))

/* Only lexical slot reads may be repeated in the memo producer. Computed
coordinates must retain their once-only binding outside the lookup. The
producer's own tx argument cannot serve as a caller slot. */
(define scalar_probe_slot_reads (lambda (args)
	(if (and (not (empty_list? args))
		(reduce args (lambda (valid arg) (and valid (symbol? arg) (not (equal? arg 'tx)))) true))
		args nil)))

(define lower_scalar_first_query_probe_expr (lambda (all_stages stage value_expr keys lookup_keys probe_work_rows fallback_probe_work_rows planning_session inherited_parameters caller_reads)
	(begin
		(define direct_stages (scalar_first_query_probe_direct_nested_stages all_stages stage stage_catalog_with_nested))
		(define probe_catalog (stage_catalog_with_nested (merge_stage_catalogs (list all_stages direct_stages))))
		(define dependency_graph (stage_dependency_graph probe_catalog))
		(define closure_index (stage_dependency_closure_index_using_graph dependency_graph direct_stages))
		(define nested_stages (scalar_first_query_probe_nested_stages_using_index direct_stages closure_index))
		(define fallback_probe_literal (planner_literal_value fallback_probe_work_rows))
		(define decision_probe_work_rows (if (number? (planner_literal_value probe_work_rows)) probe_work_rows (if (and (equal? (count (gs_aggregates stage)) 1) (and (> (count (stage_dependency_closure_using_graph dependency_graph stage)) 1) (and (number? fallback_probe_literal) (<= fallback_probe_literal 1)))) fallback_probe_work_rows probe_work_rows)))
		(define cost_selected_presence_stages (if (number? (planner_literal_value decision_probe_work_rows)) (bounded_scalar_query_probe_inline_presence_stages closure_index probe_catalog direct_stages decision_probe_work_rows planning_session) (list)))
		(define residual_presence_stages (filter nested_stages (lambda (nested_stage) (and (presence_probe_stage? nested_stage) (stage_has_residual_outer_refs? nested_stage)))))
		(define iteration_stages (filter direct_stages (lambda (nested_stage) (or (scoped_program_probe_stage? probe_catalog nested_stage) (and (or (scalar_or_presence_probe_stage? nested_stage) (scalar_aggregate_probe_supported? nested_stage)) (not (query_result_reusable_using_stages? probe_catalog nested_stage)))))))
		(define inline_presence_stages (if (qassoc_get (gs_facts stage) (quote contribution_probe) false) direct_stages (unique_stages_by_id (merge (list cost_selected_presence_stages residual_presence_stages iteration_stages)))))
		(define inline_owned_stages (scalar_first_query_probe_nested_stages_using_index inline_presence_stages closure_index))
		(define inline_ids (stage_id_set inline_owned_stages))
		(define prepare_stages (filter nested_stages (lambda (nested_stage) (not (has_assoc? inline_ids (gs_id nested_stage))))))
		(define inherited (not (empty_list? inherited_parameters)))
		(define parameters (if inherited inherited_parameters
			(mapIndex lookup_keys (lambda (i _key) (symbol (concat "__scalar_query_domain_" i))))))
		(define logical_lookup (qassoc_get (gs_facts stage) (quote lookup-keys) (list)))
		(define parameter_index (scalar_query_probe_param_index logical_lookup (qassoc_get (gs_facts stage) (quote btw2025_lookup_keys) logical_lookup) parameters))
		(define bind_domain (scalar_query_probe_param_projector parameter_index))
		(define lowered_body (lower_scalar_first_query_probe_expr_using (bind_domain stage) (bind_domain value_expr) (map keys bind_domain) parameters (map nested_stages bind_domain) (map prepare_stages bind_domain) (map inline_presence_stages bind_domain) (stage_partition_limit stage)))
		/* A scan slot is immutable over this invocation. Its value keys
		the same scoped lookup directly. Keep the lexical parameter frame
		around the producer so inner aliases cannot capture caller names. */
		(define direct_reads (if inherited caller_reads (scalar_probe_slot_reads lookup_keys)))
		(define producer (if (nil? direct_reads) lowered_body
			(cons (list 'lambda parameters lowered_body) direct_reads)))
		(define lowered (if (qassoc_get (gs_facts stage) 'contribution_probe false) producer
			(memoize_scalar_query_probe probe_catalog stage (coalesceNil direct_reads parameters) producer)))
		(if (or inherited (not (nil? direct_reads))) lowered (cons (list 'lambda parameters lowered) lookup_keys)))))

/* Keep the invariant property in its group keytable. Query-local RecSets
project qualifying keys onto the entity scan; no duplicate Scheme relation is
retained or joined. */
(define invariant_property_cover_binding (lambda (all_stages proof)
	(begin
		(define property (stage_by_id all_stages (nth proof 2)))
		(define output (nth proof 3))
		(define condition (combine_where_terms (nth proof 4) true))
		(define cache (group_stage_cache property))
		(define carrier (group_stage_table_expr all_stages property))
		(list (quote !begin)
			(lower_group_stage_prepare_using all_stages all_stages property true nil)
			(list (quote define) (quote __property_candidates)
				(list (quote recset_project_join) (physical_query_tx_symbol)
					(candidate_recset_filter_source output carrier condition)
					(quoted_runtime_list (list "k0")) (source_table_expr (car proof))
					(quoted_runtime_list (list (cadr proof)))))))))

(define invariant_property_value_probe (lambda (proof stage column)
	(begin
		(define cache (group_stage_cache stage))
		(define key (list (quote get_column) (source_alias (car proof)) false (cadr proof) false))
		/* Bind the entity key before entering compiled scan callbacks. */
		(list (list (quote lambda) (list (quote __property_key))
			(compile_scan_plan (quote scan) (physical_query_tx_symbol)
				(group_stage_table_expr (group_stage_lowering_catalog stage) stage)
				(quoted_runtime_list (list "k0"))
				'('lambda '('__key) '('equal?? '__key '__property_key))
				(quoted_runtime_list (list column)) '('lambda '('acc 'value) 'value)
				nil '('lambda '('a 'b) '('coalesceNil 'a 'b)) false)) key))))

(define rewrite_invariant_property_value (lambda (proof expr)
	(if (nil? proof) expr
		(match expr
			((symbol scalar_first_probe) stage column)
			(if (and (equal? (gs_id stage) (nth proof 2)) (equal? column (nth proof 5)))
				(invariant_property_value_probe proof stage column) expr)
			((symbol scalar_first_probe) stage column _catalog)
			(rewrite_invariant_property_value proof (list (quote scalar_first_probe) stage column))
			(cons head tail) (cons head (map tail (lambda (item) (rewrite_invariant_property_value proof item))))
			_ expr))))

(define query_block_with_invariant_property_values (lambda (block proof)
	(if (nil? proof) block
		(begin
			(define rewrite (lambda (expr) (rewrite_invariant_property_value proof expr)))
			(make_query_block (qb_schema block)
				(map (qb_sources block) (lambda (source)
					(list (source_alias source) (source_schema source) (source_relation source)
						(source_outer? source) (rewrite (source_join_expr source)) (source_declarations source))))
				(map_assoc (qb_fields block) (lambda (name expr) (rewrite expr)))
				(rewrite (qb_where block)) (qb_group block) (rewrite (qb_having block))
				(rewrite (qb_order block)) (qb_limit block) (qb_offset block)
				(rewrite (qb_hidden block)) (qb_stages block) (qb_facts block))))))

/* Cache admission prices one cold evaluation and one reuse. This is an
explicit low-confidence reuse prior, not a claim about future request counts.
Use existing callback/scan costs, and guard every cardinality input. */
(define group_value_cache_costs (lambda (rows width)
	(begin
		(define work (* rows width 14000))
		(list (planner_cost 0 (* 2 work) 0 0 0 0 0 0 (* 2 rows) 0.75)
			(planner_cost (* 2 planner_membership_scan_invocation_ns) work 0 0 0 0 0 0 rows 0.75)))))

(define group_value_cache_runtime_wins? (lambda (source width)
	(begin
		(define costs (group_value_cache_costs (scan_estimate source) width))
		(planner_cost_clear_winner? (cadr costs) (car costs)))))

(define group_value_cache_selected? (lambda (stage)
	(and (stage_result_reusable? stage)
		(begin
			(define proof (qassoc_get (gs_facts stage) (quote stable-aggregate-domain) nil))
			(if (nil? proof) false
				(begin
					(define rows (coalesceNil (planner_source_row_count (car proof)) 0))
					(define width (max 1 (count (nth proof 2))))
					(define costs (group_value_cache_costs rows width))
					(define planning_session (qassoc_get (gs_facts stage) (quote physical_planning_session) nil))
					(define decision_id (concat "aggregate_point_cache:" (gs_id stage)))
					(define normal (if (planner_guarded_choice
						(planner_cost_clear_winner? (cadr costs) (car costs))
						(list (quote group_value_cache_runtime_wins?) (source_table_expr (car proof)) width)
						planning_session "cost") "point_cache" "direct_aggregate"))
					(define chosen (planner_physical_choice decision_id normal
						'("direct_aggregate" "point_cache") planning_session))
					(planner_record_physical_decision (list
						(list "decision_id" decision_id) (list "decision" "aggregate_point_cache")
						(list "chosen" chosen) (list "normally_chosen" normal)
						(list "inputs" (list (list "driver_rows" rows) (list "source_dependencies" width)
							(list "reuse_estimate" "one_cold_plus_one_reuse_prior")))
						(list "alternatives" (list
							(list (list "plan" "direct_aggregate") (list "cost" (planner_cost_explain (car costs))))
							(list (list "plan" "point_cache") (list "cost" (planner_cost_explain (cadr costs))))))) planning_session)
					(equal? chosen "point_cache")))))))

/* Both alternatives need the invariant scalar property. The candidate carrier
adds a property scan/key projection and removes downstream probes. Until its
column has selectivity feedback, retain an explicit half-domain prior. */
(define invariant_property_cover_costs (lambda (rows width)
	(list (planner_cost 0 0 (* rows width 14000) 0 0 0 0 0 rows 0.75)
		(planner_cost (* 2 planner_membership_recset_startup_ns)
			(* 2 rows planner_membership_scan_row_ns) (* 0.5 rows width 14000)
			0 0 0 (* rows 8) 0 (* rows 0.5) 0.75))))

(define invariant_property_cover_runtime_wins? (lambda (source width)
	(begin
		(define costs (invariant_property_cover_costs (scan_estimate source) width))
		(planner_cost_clear_winner? (cadr costs) (car costs)))))

(define invariant_property_cover_selected? (lambda (stages stage proof)
	(and (not (nil? proof)) (query_result_reusable_using_stages? stages stage)
		(begin
			(define rows (coalesceNil (planner_source_row_count (car proof)) 0))
			(define width (max 1 (- (count (stage_dependency_closure_using_graph
				(stage_dependency_graph stages) stage)) 1)))
			(define costs (invariant_property_cover_costs rows width))
			(define planning_session (qassoc_get (gs_facts stage) (quote physical_planning_session) nil))
			(define decision_id (concat "invariant_property_cover:" (gs_id stage)))
			(define normal (if (planner_guarded_choice
				(planner_cost_clear_winner? (cadr costs) (car costs))
				(list (quote invariant_property_cover_runtime_wins?) (source_table_expr (car proof)) width)
				planning_session "cost") "property_candidates" "direct_aggregate"))
			(define chosen (planner_physical_choice decision_id normal
				'("direct_aggregate" "property_candidates") planning_session))
			(planner_record_physical_decision (list
				(list "decision_id" decision_id) (list "decision" "invariant_property_cover")
				(list "chosen" chosen) (list "normally_chosen" normal)
				(list "inputs" (list (list "driver_rows" rows) (list "scalar_dependencies" width)
					(list "candidate_rows" (* rows 0.5)) (list "selectivity_estimate" "half_domain_prior")))
				(list "alternatives" (list
					(list (list "plan" "direct_aggregate") (list "cost" (planner_cost_explain (car costs))))
					(list (list "plan" "property_candidates") (list "cost" (planner_cost_explain (cadr costs))))))) planning_session)
			(equal? chosen "property_candidates")))))

/* Evaluate cut witnesses under the logical source read scope. A bound inside
one unchanged ordered cut selects the same scalar rows; its spelling/value need
not create another exact group partition. This is not a delta proof across cuts.
The witness is a storage-maintained scalar memo, shared by every consumer
of the same source column and bound. Do not repeat the ordered scan for every
output coordinate or aggregate. Explicit transactions still use the producer. */
(define lower_group_cache_binding (lambda (driver expr proofs)
	(begin
		(define proof (reduce proofs (lambda (found item)
			(if (ordered_binding_same? expr (car item)) item found)) nil))
		(if (nil? proof) (lower_column_expr_for_alias driver expr)
			(list (list (quote lambda) (list (quote __cache_bound))
				(cons (quote list) (map (cadr proof) (lambda (cut)
					(list (quote group_cut_value)
						(concat "ordered-cut-v1:" (serialize (list
							(source_schema (car cut)) (source_relation (car cut)) (cadr cut))))
						'('lambda '() '('list '__cache_bound))
						(physical_query_tx_symbol)
						(list (quote lambda) '() (list (quote list)
							(source_table_expr (car cut))))
						(list (quote lambda) '()
							(compile_scan_plan (quote scan_order) (physical_query_tx_symbol)
								(source_table_expr (car cut)) (quoted_runtime_list (list (cadr cut)))
								'('lambda '('__value) '('and '('not '('nil? '__value)) '('not '('nil? '__cache_bound))
									'('<= '__value '__cache_bound)))
								(quoted_runtime_list (list (cadr cut))) (list (quote list) (quote >)) 0 0 1
								(quoted_runtime_list (list (cadr cut)))
								'('lambda '('__acc '__value) '__value) nil false)))))))
				(lower_column_expr_for_alias driver expr))))))

(define lower_group_value_cache_probe (lambda (all_stages stage value_expr keys lookup_keys reduce_expr neutral_expr)
	(begin
		(define proof (qassoc_get (gs_facts stage) (quote stable-aggregate-domain) nil))
		(define cache (group_stage_cell_cache stage (map (nth proof 1) (lambda (key) (list (quote point) key)))))
		(define payload (group_cache_payload_name stage (list value_expr reduce_expr neutral_expr)))
		/* This helper is entered from the bound-domain lowerer. Retain its
		actual stage/catalog view and the one outer caller-parameter boundary. */
		(define results (lower_scalar_aggregate_query_probe_expr_using all_stages stage value_expr
			keys lookup_keys reduce_expr neutral_expr (quote point-cached-pair)))
		/* Nil declines to the exact ordinary producer. A positive marker means
		only that this compiler constructed an alternative, not source rights. */
		(define selected_producer (if (nil? (cadr results))
			(list (quote lambda) '() (car results))
			(list (quote !begin)
				(list (quote define) (quote __scalar_projection_run)
					(list (quote lambda) (list (quote __scalar_projection_shared)) (car results)))
				(list (quote make_group_cache_producers)
					(list (quote lambda) '() (list (quote __scalar_projection_run) false))
					(list (quote lambda) '() (list (quote __scalar_projection_run) true))))))
		(define coordinates (cons (quote list) (map (nth proof 1)
			(lambda (expr) (lower_group_cache_binding (car proof) expr (coalesceNil (nth proof 3) '()))))))
		(define sources (list (quote lambda) '() (cons (quote list) (map (nth proof 2)
			(lambda (source) (source_table_expr source))))))
		(list (quote group_cache_point) (list (quote quote) cache) payload
			/* Only the additional scalar storage/setup cost needs amortization. */
			(+ planner_membership_group_cache_startup_ns (* 2 planner_membership_scan_invocation_ns))
			(list (quote lambda) '() coordinates) (physical_query_tx_symbol) sources selected_producer))))


/* Contribution and guarded cache producers own evaluation under their source
read scope. In particular point-cached cannot reuse a query memo populated before
that scope's source revision. Ordinary caller binding grants no such ownership;
its costed choices and memoization remain available. Preserve inherited flags. */
(define scalar_aggregate_probe_catalog (lambda (stages contribution_mode property_cover)
	(lowering_catalog_rebind stages (map (lowering_catalog_stages stages) (lambda (candidate)
		(if (and (group_stage? candidate)
			(or (not (nil? contribution_mode)) (not (nil? property_cover))))
			(group_stage_with_facts candidate
				(qassoc_set (gs_facts candidate) 'contribution_probe true))
			candidate))))))

/* Aggregate probes have the same explicit invocation-domain boundary as
scalar-first probes. Bind caller values before lowering residual predicates or
preparing nested stages; no free caller SQL column may enter an inner program. */
(define lower_scalar_aggregate_query_probe_expr (lambda (all_stages stage value_expr keys lookup_keys reduce_expr neutral_expr)
	(begin
		/* Resolve the full scope before narrowing. A supplied physical catalog
		owns its current collector; a flattened discovery list must recover the
		actual root's input profile and collector instead of dropping them. */
		(define root_catalog (group_stage_lowering_catalog stage))
		(define owner (if (lowering_catalog? all_stages) all_stages
			(coalesceNil root_catalog all_stages)))
		(define discovered (stage_catalog_with_nested (merge_stage_catalogs (list
			all_stages root_catalog
			(qassoc_get (gs_facts stage) 'probe_catalog '())
			(nested_stage_catalog stage)))))
		(define broad (lowering_catalog_rebind owner
			(unique_stages_by_id (cons stage discovered))))
		/* Reuse the named-recipe dependency and compaction owner. Embedded
		physical markers retain their declarations even after a source rewrite. */
		(define direct (unique_stages_by_id (merge (list
			(scalar_first_query_probe_direct_nested_stages broad stage stage_catalog_with_nested)
			(query_block_probe_expr_stages (gs_input stage))
			(expr_probe_stages value_expr)
			(merge (map keys expr_probe_stages))
			(expr_probe_stages (qassoc_get (gs_facts stage) 'condition true))))))
		(define owned (stage_dependency_closure_many_using_graph
			(stage_dependency_graph broad) (cons stage direct)))
		(define root_key (logical_stage_key stage))
		/* Domain binding and recipe compaction remove discovery context. Freeze
		the complete semantic cache recipes while that selected scope is present;
		lazy aggregate alternatives need the same identities as relational ones. */
		(define canonical (stages_with_canonical_group_caches owned
			(group_cache_identity_index owned)))
		(define stage (stage_by_id canonical (gs_id stage)))
		(define nested (filter canonical (lambda (candidate)
			(not (expression_equal? (logical_stage_key candidate) root_key)))))
		/* Publish original output names before removing lookup aids or binding
		coordinates. Only the established three catalog facts are compacted. */
		(define bases (scalar_query_probe_compact_bases
			(freeze_group_stage_aggregate_outputs stage)
			(map nested (lambda (candidate)
				(if (group_stage? candidate) (freeze_group_stage_aggregate_outputs candidate) candidate)))))
		(define stage (stage_by_id bases (gs_id stage)))
		(define parameters (mapIndex lookup_keys (lambda (index _key)
			(symbol (concat "__aggregate_query_domain_" index)))))
		(define logical_lookup (qassoc_get (gs_facts stage) (quote lookup-keys) '()))
		(define parameter_index (scalar_query_probe_param_index logical_lookup
			(qassoc_get (gs_facts stage) (quote btw2025_lookup_keys) logical_lookup) parameters))
		(define bind_domain (scalar_query_probe_param_projector parameter_index))
		/* Prove which keys select inner rows while the caller columns still
		have lexical owners. Apply the same parameter projection to that proof. */
		(define selection (if (or (empty_list? (range_stage_domains stage))
			(nil? (qassoc_get (gs_facts stage) 'contribution-domain nil))) nil
			(contribution_stage_selection_keys stage)))
		/* Project each compact stage once, then attach the resulting catalog to
		its root. Keep the root's selection proof local to this invocation. */
		(define catalog (lowering_catalog_rebind owner (map bases bind_domain)))
		(define root (group_stage_with_lowering_catalog (stage_by_id catalog (gs_id stage)) catalog))
		(define root (if (nil? selection) root
			(group_stage_with_facts root (qassoc_set (gs_facts root) 'snapshot-selection-keys
				(bind_domain selection)))))
		(define body (lower_scalar_aggregate_query_probe_expr_using catalog
			root (bind_domain value_expr) (map keys bind_domain) parameters
			reduce_expr neutral_expr nil))
		(if (empty_list? parameters) body (cons (list (quote lambda) parameters body) lookup_keys)))))

(define caller_bound_count_distinct_stage? (lambda (stage)
	(and (group_stage? stage)
		(expression_equal? (qassoc_get (gs_facts stage) 'caller_bound_aggregate_domain false) true)
		(expression_equal? (qassoc_get (gs_facts stage) 'null_semantics nil) 'aggregate)
		(query_block? (gs_input stage))
		(expression_equal? (stage_result_max_rows_per_partition stage) 1)
		(empty_list? (gs_output stage)) (empty_list? (gs_order stage))
		(nil? (gs_limit stage)) (nil? (gs_offset stage))
		(literal_true? (coalesceNil (gs_having stage) true))
		(equal? (count (gs_aggregates stage)) 2)
		(equal? (count (filter (gs_aggregates stage) (lambda (ag)
			(and (count_distinct_descriptor? ag)
				(expression_equal? ag (count_distinct_descriptor (car ag))))))) 1)
		(equal? (count (filter (gs_aggregates stage) (lambda (ag)
			(expression_equal? ag aggregate_count_descriptor)))) 1))))

(define canonical_count_distinct_read_parts (lambda (stage expr)
	(if (not (caller_bound_count_distinct_stage? stage)) nil
		(match expr
			((symbol if) ((symbol list?) read) _count _fallback) (match read
				((symbol get_column) _alias _alias_ic column _column_ic) (begin
					(define ag (scalar_first_probe_aggregate stage column))
					(if (and (not (nil? ag)) (count_distinct_descriptor? ag)
						(expression_equal? ag (count_distinct_descriptor (car ag)))
						(expression_equal? expr (list 'if (list 'list? read)
							(list 'count read) (list 'coalesceNil read 0))))
						(list read ag) nil))
				_ nil)
			_ nil))))

/* A native set carries its elements until its final consumer. An
already reduced scalar passes through, and an absent group counts as zero. */
(define distinct_set_cardinality_expr (lambda (value)
	(list 'if (list 'list? value) (list 'count value) (list 'coalesceNil value 0))))

(define lower_bound_count_distinct_value (lambda (catalog stage ag)
	(if (not (scalar_probe_input_closed? stage))
		(neumann_fail "build_queryplan" "aggregate domain requires its bound caller consumer")
		(begin
			(define value (car ag))
			(define key (sql_count_distinct_key_formula (canonical_helper_sources (gs_input stage)) value))
			/* This private native set publishes cardinality only. Retain the logical
			output column names while deriving its declared equality key, so no value
			projection or persistent cache identity is rewritten. */
			(define physical_stage (if (expression_equal? key value) stage
				(begin
					(define collations (qassoc_get (gs_facts stage) 'group-value-collations '()))
					(define collation (runtime_group_value_collation (gs_input stage) collations value))
					(define mapped (group_prepare_stage_with_aggregates stage
						(map (zip (gs_aggregates stage) (group_stage_aggregate_columns stage)) (lambda (entry)
							(list (if (expression_equal? (car entry) ag) (count_distinct_descriptor key) (car entry)) (cadr entry))))))
					(group_stage_with_facts mapped (qassoc_set (gs_facts mapped) 'group-value-collations
						(cons (list key collation) collations))))))
			(lower_runtime_group_relation catalog (group_stage_schema stage) physical_stage '()
				(lambda (table _scope)
					(compile_scan_plan 'scan (physical_query_tx_symbol) table
						'(list) (list 'lambda '() true)
						(list 'list (group_stage_aggregate_column stage ag))
						/* The native group contains the complete distinct set. Convert
						it to a scalar before the scan's numeric shard reduction. */
						(list 'lambda (list '__acc '__distinct_set) (distinct_set_cardinality_expr '__distinct_set))
						0 '+ false)) false)))))

(define lower_scalar_aggregate_query_probe_expr_using (lambda (all_stages stage value_expr keys lookup_keys reduce_expr neutral_expr contribution_mode)
	(if (and (nil? contribution_mode) (caller_bound_count_distinct_stage? stage)
		(count_distinct_descriptor? (list value_expr reduce_expr neutral_expr))
		(expression_equal? (list value_expr reduce_expr neutral_expr) (count_distinct_descriptor value_expr)))
		(lower_bound_count_distinct_value all_stages stage (list value_expr reduce_expr neutral_expr))
		/* COUNT of a nested aggregate (also the denominator of AVG) has its own
		exact payload, including zero on empty input. Require the same complete
		domain and source-revision proof as SUM before costing point reuse. */
		(if (and (nil? contribution_mode)
			(or (equal? reduce_expr (quote sql_sum_reduce))
				(and (or (equal? reduce_expr (quote +)) (identical? reduce_expr +)) (expression_equal? neutral_expr 0)
					(qassoc_get (gs_facts stage) (quote aggregate-payload-dependency) false)
					(match value_expr
						'((quote if) '((quote nil?) _) 0 1) true
						_ false)))
			(nil? (qassoc_get (gs_facts stage) (quote contribution-domain) nil)) (group_value_cache_selected? stage))
			(lower_group_value_cache_probe all_stages stage value_expr keys lookup_keys reduce_expr neutral_expr)
			(if (and (nil? contribution_mode) (equal? reduce_expr (quote sql_sum_reduce))
				(not (nil? (qassoc_get (gs_facts stage) (quote contribution-domain) nil))))
				(if (contribution_snapshot_selected? all_stages stage)
					(lower_contribution_snapshot_probe all_stages stage value_expr keys lookup_keys reduce_expr neutral_expr)
					(lower_scalar_aggregate_query_probe_expr_using all_stages stage value_expr keys lookup_keys reduce_expr neutral_expr (quote fresh)))
				(begin
					(define all_stages (if (nil? contribution_mode) all_stages
						(contribution_physical_catalog all_stages stage)))
					(define input (gs_input stage))
					/* A fixed property remains reusable inside full and delta producers.
					Its candidate keys restrict work; the original filter stays residual. */
					(define property_cover (qassoc_get (gs_facts stage) (quote invariant-property-cover) nil))
					(define property_cover (if (invariant_property_cover_selected? all_stages stage property_cover) property_cover nil))
					(define probe_catalog
						(scalar_aggregate_probe_catalog all_stages contribution_mode property_cover))
					/* An invocation-only source is consumed before domain predicates are
					built. Its exported key becomes an already bound outer coordinate,
					not an inner SQL comparison against a possibly NULL-bearing tuple. */
					(define input_sources (qb_sources input))
					(define scoped_sources (filter input_sources (lambda (src)
						(begin
							(define dependency (source_stage_output_stage all_stages src))
							/* Scoped programs export invocation-owned domain coordinates.
							Ordinary bounded scalars stay relational until RecMap costing;
							the caller-bound selector below consumes every remaining input. */
							(scoped_program_probe_stage? all_stages dependency)))))
					(define contribution_sources (if (or (not (nil? property_cover)) (equal? contribution_mode (quote delta)) (equal? contribution_mode (quote fresh)))
						(filter input_sources source_is_stage_output?) '()))
					(define caller_sources (sources_without_probe_outputs input_sources
						(merge_unique (list contribution_sources scoped_sources))))
					(define default_alias (qassoc_get (qb_facts input) 'default_alias
						(if (empty_list? input_sources) nil (source_alias (car input_sources)))))
					(define scoped_sources (filter scoped_sources (lambda (src)
						(begin
							(define dependency (source_stage_output_stage all_stages src))
							(and (stage_lookup_keys_resolve_in_sources? dependency caller_sources default_alias)
								(or (scoped_program_probe_stage? all_stages dependency)
									(scalar_first_probe_bindings_complete? dependency caller_sources)))))))
					(define scoped_input (if (empty_list? scoped_sources) input
						(query_block_with_selected_probe_sources_using probe_catalog scoped_sources input)))
					(define scoped_sources (consumed_probe_sources_for_block scoped_input scoped_sources))
					(define scoped_probe_index (probe_stage_alias_index probe_catalog scoped_sources nil
						(lowering_catalog_planning_session probe_catalog)))
					(define keys (if (empty_list? scoped_sources) keys
						(map keys (lambda (key)
							(rewrite_scalar_first_probe_expr_using_index probe_catalog scoped_probe_index default_alias key)))))
					(define value_expr (if (empty_list? scoped_sources) value_expr
						(rewrite_scalar_first_probe_expr_using_index probe_catalog scoped_probe_index default_alias value_expr)))
					(define input scoped_input)
					(define keyed_terms (map (produceN (count keys)) (lambda (i)
						(list (query_key_term_alias (qb_sources input) (nth keys i))
							(if (qassoc_get (gs_facts stage) (quote nulls_not_distinct) false)
								(group_session_key_equal_expr (nth keys i) (nth lookup_keys i))
								(list (quote equal??) (nth keys i) (nth lookup_keys i)))))))
					(define where_key_terms (map
						(filter keyed_terms (lambda (term)
							(expr_refs_sources? nil (qb_sources input) (nth term 1))))
						(lambda (term) (nth term 1))))
					(define keyed_input (make_query_block
						(qb_schema input)
						(query_sources_with_key_terms (qb_sources input) keyed_terms)
						(qb_fields input)
						(combine_where_terms
							(cons (if (equal? contribution_mode (quote delta))
								(list (quote and) (qb_where input)
									(list (quote sql_in) (quote __contribution_keys)
										(list (quote get_column)
											(source_alias (car (qassoc_get (gs_facts stage) (quote contribution-domain) nil))) false
											(nth (qassoc_get (gs_facts stage) (quote contribution-domain) nil) 1) false)))
								(if (nil? property_cover) (qb_where input)
									(list (quote and) (qb_where input)
										(list (quote apply)
											(list (quote get_column) (source_alias (car property_cover)) false "$recset_contains" false)
											(list (quote list) (quote __property_candidates)))))) where_key_terms)
							true)
						(qb_group input)
						(qb_having input)
						(qb_order input)
						(qb_limit input)
						(qb_offset input)
						(qb_hidden input)
						(qb_stages input)
						(qb_facts input)))
					(define planning_session (qassoc_get (gs_facts stage) (quote physical_planning_session) nil))
					(define simplified_input (group_input_without_dead_scalar_sources
						stage keyed_input planning_session))
					(define range_candidates (if (or (equal? contribution_mode (quote direct_and_full)) (equal? contribution_mode (quote delta)) (equal? contribution_mode (quote direct)))
						(map (contribution_range_recmaps all_stages stage simplified_input)
							(lambda (candidate) (if (equal? contribution_mode (quote delta))
								(contribution_bounded_recmap candidate (cadr (qassoc_get (gs_facts stage) (quote contribution-domain) nil)) (quote __contribution_keys))
								(merge (list candidate (list (quote full)
									(list (quote list)
										(cons (quote list) (map (nth (qassoc_get (gs_facts stage) (quote contribution-domain) nil) 5)
											(lambda (source) (source_table_expr source))))
										(cons (quote list) (map (nth (qassoc_get (gs_facts stage) (quote contribution-domain) nil) 4)
											(lambda (binding) (lower_column_expr_for_alias
												(car (qassoc_get (gs_facts stage) (quote contribution-domain) nil)) binding)))))))))))
						(if (not (nil? property_cover))
							(map (select_group_range_recmap_candidate all_stages stage simplified_input planning_session)
								(lambda (candidate) (contribution_bounded_recmap candidate nil (quote __property_candidates))))
							(if (equal? contribution_mode (quote fresh)) '()
								(select_group_range_recmap_candidate all_stages stage simplified_input planning_session)))))
					(define recmap_input (reduce range_candidates
						(lambda (block candidate) (query_block_with_group_range_recmap block candidate))
						simplified_input))
					/* A single native driver bound by the aggregate's own unique key
					can probe its first-row children directly. Keep ordinary admission
					for every child and leave multi-row drivers to range costing. */
					(define point_children (if (empty_list? where_key_terms) '()
						(filter (qb_sources recmap_input) (lambda (src)
							(scalar_first_stage_output_source? probe_catalog src)))))
					(define point_probes (if (and (not (empty_list? point_children))
						(probe_context_unique_point?
							(sources_without_probe_outputs (qb_sources recmap_input) point_children)
							default_alias (combine_where_terms where_key_terms true)))
						(probe_output_sources_for_block probe_catalog (qb_sources recmap_input)
							default_alias (qb_limit recmap_input) (qb_where recmap_input)
							(query_block_probe_consumers recmap_input) planning_session recmap_input)
						'()))
					(define remaining_sources (merge_unique (list
						point_probes
						(caller_bound_probe_sources_for_block probe_catalog recmap_input planning_session)
						(if (or (not (nil? property_cover)) (equal? contribution_mode (quote delta)) (equal? contribution_mode (quote fresh)))
							(filter (qb_sources recmap_input) source_is_stage_output?) '()))))
					(define mapped_input (if (empty_list? remaining_sources) recmap_input
						(query_block_with_selected_probe_sources_using probe_catalog remaining_sources recmap_input)))
					(define mapped_input (query_block_with_invariant_property_values mapped_input property_cover))
					(define consumed_stages (qassoc_get (qb_facts mapped_input)
						(quote consumed_probe_stage_ids) '()))
					/* The common selection owner can retain a partitioned driver.
					Only aliases it actually consumed may disappear from this value. */
					(define consumed_sources (consumed_probe_sources_for_block mapped_input remaining_sources))
					(define recmap_value (rewrite_group_range_recmaps_expr range_candidates value_expr))
					(define mapped_value (if (empty_list? consumed_sources) recmap_value
						(rewrite_scalar_first_probe_expr_using_index probe_catalog
							(probe_stage_alias_index probe_catalog consumed_sources nil
								(lowering_catalog_planning_session probe_catalog)) nil recmap_value)))
					(define mapped_value (rewrite_invariant_property_value property_cover mapped_value))
					(define nested_stages (filter
						(scalar_first_query_probe_direct_nested_stages all_stages stage stage_catalog_with_nested)
						(lambda (candidate) (not (contains? consumed_stages (gs_id candidate))))))
					(define prepared_input
						(query_block_without_stages_after_eager_prepare_using nested_stages mapped_input))
					(define property_prepared (if (nil? property_cover) '()
						(map (stage_dependency_closure_using_graph (stage_dependency_graph all_stages)
							(stage_by_id all_stages (nth property_cover 2))) gs_id)))
					(define nested_stages (filter nested_stages (lambda (item)
						(not (contains? property_prepared (gs_id item))))))
					/* Build callback ASTs as data. Parsed SourceInfo nodes can otherwise
					be rebound while later preparation-recipe walkers inspect the plan. */
					(define proof (qassoc_get (gs_facts stage) (quote contribution-domain) nil))
					(define collect (lambda ()
						(lower_query_block_as_dataset_reduce prepared_input
							(list "__key" (list (quote get_column) (source_alias (car proof)) false (nth proof 1) false) "__value" mapped_value)
							'('lambda '('__key '__value) '('list '__key '__value))
							'('lambda '('acc 'row) '('set_assoc 'acc '('car 'row) '('cadr 'row)))
							'('list)
							'('lambda '('a 'b) '('merge_assoc 'a 'b '('lambda '('old 'new) 'new))))))
					(define probe_expr (if (expression_equal? contribution_mode 'delta)
						(collect)
						(lower_query_block_as_dataset_reduce prepared_input
							(list "__value" mapped_value)
							(list (quote lambda) (list (quote __value)) (quote __value))
							reduce_expr neutral_expr nil)))
					(define without_preparation (and (nil? property_cover) (empty_list? nested_stages) (empty_list? range_candidates)))
					(define preparation (if without_preparation
						'()
						(merge (list
							(if (nil? property_cover) '() (list (invariant_property_cover_binding all_stages property_cover)))
							(map range_candidates group_range_recmap_binding)
							(scalar_probe_stage_prepare_exprs nested_stages nested_stages)
							(lower_stage_materialize_all nested_stages)))))
					(define with_preparation (lambda (result)
						(if without_preparation result
							(cons (quote !begin) (merge (list preparation (list result)))))))
					(define direct_result (with_preparation probe_expr))
					/* The two reductions share preparation syntax. Bind each to
					the current caller independently, unlike the point-cache flag. */
					(if (expression_equal? contribution_mode 'direct_and_full)
						(list direct_result (with_preparation (collect)))
						(expression_equal? contribution_mode 'point-cached-pair)
						(begin
							(define shared_result (if (and (nil? property_cover) (empty_list? range_candidates))
								(build_scalar_group_projection_value prepared_input stage mapped_value reduce_expr neutral_expr
									(list (quote __scalar_projection_direct)) planning_session)
								nil))
							(if (nil? shared_result) (list direct_result nil)
								(list (with_preparation
									(list (quote !begin)
										/* Both public callbacks execute this one prepared lexical body.
										The dispatch operand is local operator data, never admission. */
										(list (quote define) (quote __scalar_projection_direct)
											(list (quote lambda) '() probe_expr))
										(list (quote if) (quote __scalar_projection_shared)
											shared_result (list (quote __scalar_projection_direct))))) true)))
						direct_result)))))))

/* Query-input scalar probes can occur in many projected fields after their
logical stages have merged. Emit the physical probe recipe once per block and
pass correlation keys to it instead of copying the complete recipe per field. */

(define scalar_query_probe_recipe_key (lambda (stage requested_col)
	(concat "__scalar_query_probe_" (fnv_hash (concat (gs_id stage) "\n" requested_col)))))

(define expr_contains_column_ref? (lambda (expr)
	(match expr
		((symbol get_column) _tblvar _tbl_ignorecase _col _col_ignorecase) true
		((quote get_column) _tblvar _tbl_ignorecase _col _col_ignorecase) true
		(cons head tail) (or
			(expr_contains_column_ref? head)
			(reduce tail (lambda (found item)
				(or found (expr_contains_column_ref? item))) false))
		_ false)))

/* A base-table presence stage whose lookup domain contains only literals,
parameters, or session values is invariant for one query execution. It may be
bound once outside row callbacks; a column reference would make that unsafe. */
(define query_invariant_presence_stage? (lambda (stage)
	(and (presence_probe_stage? stage)
		(source_is_base_table? (gs_input stage))
		(reduce (qassoc_get (gs_facts stage) (quote lookup-keys) '())
			(lambda (invariant key)
				(and invariant (not (expr_contains_column_ref? key))))
			true)
		(not (stage_has_residual_outer_refs? stage))
		(stage_result_reusable? stage))))

(define query_invariant_probe_requested_col (lambda (_stage)
	(aggregate_col_name aggregate_count_descriptor)))

(define query_invariant_probe_binding_key (lambda (stage requested_col)
	/* A shared keytable identifies a producer, not one lookup's scalar value.
	Different session/parameter bindings may use that same permanent carrier. */
	(concat "__query_invariant_probe_" (fnv_hash (concat
		(stage_prepare_backbone_signature (group_stage_lowering_catalog stage) stage) "\n" requested_col "\n"
		(serialize (qassoc_get (gs_facts stage) (quote lookup-keys) '())))))))

(define query_invariant_probe_binding_for_col (lambda (stage requested_col)
	(get_assoc
		(qassoc_get (gs_facts stage) (quote query_invariant_probe_bindings) '())
		requested_col)))

/* Decide eligibility and compute the binding once per actual declaration.
Positions belong to this immutable stage list only. Two stage IDs can share
one binding, and two occurrences of the same ID can have different inputs.
Keep all eligible occurrences until the actual DEFINE emission below. */
(define query_invariant_probe_entries_for_stages (lambda (stages)
	(filter (mapIndex (lowering_catalog_stages stages) (lambda (position stage)
		(if (query_invariant_presence_stage? stage)
			(begin
				(define requested_col (query_invariant_probe_requested_col stage))
				(define key (query_invariant_probe_binding_key stage requested_col))
				(define annotated (group_stage_with_facts stage
					(qassoc_set (gs_facts stage) (quote query_invariant_probe_bindings)
						(set_assoc (qassoc_get (gs_facts stage) (quote query_invariant_probe_bindings) '())
							requested_col (symbol key)))))
				(list position annotated requested_col key))
			nil)))
		(lambda (entry) (not (nil? entry))))))

(define stage_lookup_with_query_invariant_probe_bindings (lambda (stages entries)
	(begin
		(define by_position (reduce entries (lambda (index entry)
			(set_assoc index (string (car entry)) (cadr entry))) '()))
		(lowering_catalog_rebind stages
			(mapIndex (lowering_catalog_stages stages) (lambda (position stage)
				(get_assoc by_position (string position) stage)))))))

/* A closed physical producer cannot capture the main plan's lexical invariant
binding. Mark only its invariant stages for an inline query-scoped probe; the
ordinary scalar lowerer keeps its established outer-binding behavior. */
(define stage_lookup_with_inline_query_invariant_probes (lambda (stages)
	(lowering_catalog_rebind stages
		(map (lowering_catalog_stages stages) (lambda (stage)
			(if (query_invariant_presence_stage? stage)
				(group_stage_with_facts stage
					(qassoc_set (gs_facts stage) 'inline_query_invariant_probe true))
				stage))))))

(define query_invariant_probe_sources (lambda (stages sources)
	(filter (coalesceNil sources '()) (lambda (src)
		(begin
			(define stage (coalesceNil
				(source_stage_output_stage stages src)
				(stage_for_group_cache_source stages src)))
			(and (not (nil? stage)) (query_invariant_presence_stage? stage)))))))

(define query_invariant_probe_binding (lambda (entry)
	(match entry
		'(_position stage requested_col key)
		(list (quote define) (symbol key)
			(lower_scalar_first_probe_expr '() nil stage requested_col (list stage) 1 (quote value)))
		_ (neumann_fail "build_queryplan" "malformed query-invariant probe binding"))))

(define query_invariant_probe_bindings (lambda (entries)
	(begin
		(define unique (reduce entries (lambda (state entry)
			(begin
				(define key (nth entry 3))
				(if (has_assoc? (car state) key) state
					(list (set_assoc (car state) key true) (cons entry (cadr state))))))
			(list '() '())))
		(map (reverse (cadr unique)) query_invariant_probe_binding))))

(define rewrite_query_invariant_probe_expr (lambda (expr)
	(if (lowering_catalog? expr)
		(lowering_catalog_with_projected_frame expr
			(map (nth expr 1) rewrite_query_invariant_probe_expr)
			(if (lowering_catalog? (nth expr 4))
				(rewrite_query_invariant_probe_expr (nth expr 4)) (nth expr 4)))
		(match expr
			((symbol scalar_first_probe) stage requested_col)
			(if (query_invariant_presence_stage? stage)
				(symbol (query_invariant_probe_binding_key stage requested_col))
				expr)
			((quote scalar_first_probe) stage requested_col)
			(rewrite_query_invariant_probe_expr
				(list (symbol "scalar_first_probe") stage requested_col))
			((symbol scalar_first_probe) stage requested_col _dependencies)
			(if (query_invariant_presence_stage? stage)
				(symbol (query_invariant_probe_binding_key stage requested_col))
				expr)
			((quote scalar_first_probe) stage requested_col dependencies)
			(rewrite_query_invariant_probe_expr
				(list (symbol "scalar_first_probe") stage requested_col dependencies))
			/* Quoted descriptors are data; executable containers own their heads too. */
			((symbol quote) _datum) expr
			(cons head tail) (cons (rewrite_query_invariant_probe_expr head)
				(map tail rewrite_query_invariant_probe_expr))
			_ expr))))

(define query_invariant_probe_symbol_index (lambda (stages sources)
	(begin
		(define stage_index (reduce (filter (lowering_catalog_stages stages)
			query_invariant_presence_stage?) (lambda (index stage)
				(begin
					(define requested_col (query_invariant_probe_requested_col stage))
					(set_assoc index
						(concat (exists_stage_alias (gs_id stage)) "." requested_col)
						(symbol (query_invariant_probe_binding_key stage requested_col))))) '()))
		(reduce (query_invariant_probe_sources stages sources) (lambda (index src)
			(begin
				(define stage (coalesceNil
					(source_stage_output_stage stages src)
					(stage_for_group_cache_source stages src)))
				(define requested_col (query_invariant_probe_requested_col stage))
				(set_assoc index
					(concat (source_alias src) "." requested_col)
					(symbol (query_invariant_probe_binding_key stage requested_col)))))
			stage_index))))

/* A rest-argument lambda binds one symbol to the complete argument list.
Keep the original signature when rebuilding the executable expression. */
(define query_invariant_probe_scope (lambda (bound params)
	(merge (list bound (if (symbol? params) (list params) params)))))

(define rewrite_query_invariant_probe_symbols_using (lambda (index bound expr)
	(if (lowering_catalog? expr)
		(lowering_catalog_with_projected_frame expr
			(map (nth expr 1) (lambda (stage)
				(rewrite_query_invariant_probe_symbols_using index bound stage)))
			(if (lowering_catalog? (nth expr 4))
				(rewrite_query_invariant_probe_symbols_using index bound (nth expr 4)) (nth expr 4)))
		(if (symbol? expr)
			(if (contains? bound expr)
				expr
				(coalesceNil (get_assoc index (string expr)) expr))
			(match expr
				((symbol get_column) alias _alias_ignorecase col _col_ignorecase)
				(coalesceNil (get_assoc index (concat alias "." col)) expr)
				((quote get_column) alias alias_ignorecase col col_ignorecase)
				(rewrite_query_invariant_probe_symbols_using index bound
					(list (symbol "get_column") alias alias_ignorecase col col_ignorecase))
				((symbol lambda) params body) (list
					(quote lambda)
					params
					(rewrite_query_invariant_probe_symbols_using index (query_invariant_probe_scope bound params) body))
				((symbol lambda) params body arity) (list
					(quote lambda)
					params
					(rewrite_query_invariant_probe_symbols_using index (query_invariant_probe_scope bound params) body)
					arity)
				((symbol quote) _value) expr
				(cons head tail) (cons
					(rewrite_query_invariant_probe_symbols_using index bound head)
					(map tail (lambda (item)
						(rewrite_query_invariant_probe_symbols_using index bound item))))
				_ expr)))))

(define rewrite_query_invariant_probe_symbols (lambda (index expr)
	(rewrite_query_invariant_probe_symbols_using index '() expr)))

(define scalar_query_probe_recipe_entry_add (lambda (state stage requested_col)
	(if (not (query_block? (gs_input stage)))
		state
		(begin
			(define key (scalar_query_probe_recipe_key stage requested_col))
			(if (has_assoc? (nth state 1) key)
				state
				(list
					(cons (list stage requested_col) (nth state 0))
					(set_assoc (nth state 1) key true)))))))

/* Aggregate and cardinality markers own their stage declarations. As in
rewrite_scalar_first_probe_expr_using_index, neither collect nor substitute
a nested producer's scalar recipes in the enclosing block. */
(define collect_scalar_query_probe_recipe_entries_acc (lambda (expr state)
	(match expr
		((symbol quote) _datum) state
		((symbol scalar_first_probe) stage requested_col)
		(scalar_query_probe_recipe_entry_add state stage requested_col)
		((quote scalar_first_probe) stage requested_col)
		(scalar_query_probe_recipe_entry_add state stage requested_col)
		((symbol scalar_first_probe) stage requested_col _stages)
		(scalar_query_probe_recipe_entry_add state stage requested_col)
		((quote scalar_first_probe) stage requested_col _stages)
		(scalar_query_probe_recipe_entry_add state stage requested_col)
		((symbol scalar_aggregate_probe) _stage _requested_col) state
		((quote scalar_aggregate_probe) _stage _requested_col) state
		((symbol scalar_cardinality_probe) _stage _requested_col) state
		((quote scalar_cardinality_probe) _stage _requested_col) state
		(cons _head tail) (reduce tail (lambda (acc item)
			(collect_scalar_query_probe_recipe_entries_acc item acc)) state)
		_ state)))

(define query_block_scalar_query_probe_recipe_entries (lambda (block)
	(nth (collect_scalar_query_probe_recipe_entries_acc
		(list
			(qb_sources block)
			(qb_fields block)
			(qb_where block)
			(qb_group block)
			(qb_having block)
			(qb_order block)
			(qb_hidden block))
		(list '() '())) 0)))

(define query_block_prelimit_scalar_query_probe_recipe_entries (lambda (block)
	(nth (collect_scalar_query_probe_recipe_entries_acc
		(list
			(qb_sources block)
			(qb_where block)
			(qb_group block)
			(qb_having block)
			(qb_order block)
			(qb_hidden block))
		(list '() '())) 0)))

(define scalar_query_probe_recipe_keys (lambda (entries)
	(reduce entries (lambda (keys entry)
		(match entry
			'(stage requested_col) (set_assoc keys
				(scalar_query_probe_recipe_key stage requested_col) true)
			_ keys)) '())))

(define rewrite_scalar_query_probe_recipe_expr (lambda (expr recipe_keys)
	(match expr
		((symbol quote) _datum) expr
		((symbol scalar_first_probe) stage requested_col)
		(if (has_assoc? recipe_keys (scalar_query_probe_recipe_key stage requested_col))
			(cons (symbol (scalar_query_probe_recipe_key stage requested_col))
				(qassoc_get (gs_facts stage) (quote lookup-keys) '()))
			expr)
		((quote scalar_first_probe) stage requested_col)
		(rewrite_scalar_query_probe_recipe_expr
			(list (symbol "scalar_first_probe") stage requested_col) recipe_keys)
		((symbol scalar_first_probe) stage requested_col _stages)
		(rewrite_scalar_query_probe_recipe_expr
			(list (symbol "scalar_first_probe") stage requested_col) recipe_keys)
		((quote scalar_first_probe) stage requested_col _stages)
		(rewrite_scalar_query_probe_recipe_expr
			(list (symbol "scalar_first_probe") stage requested_col) recipe_keys)
		((symbol scalar_aggregate_probe) _stage _requested_col) expr
		((quote scalar_aggregate_probe) _stage _requested_col) expr
		((symbol scalar_cardinality_probe) _stage _requested_col) expr
		((quote scalar_cardinality_probe) _stage _requested_col) expr
		(cons head tail) (cons head (map tail (lambda (item)
			(rewrite_scalar_query_probe_recipe_expr item recipe_keys))))
		_ expr)))

(define rewrite_scalar_query_probe_recipe_source (lambda (src recipe_keys)
	(source_with_join_expr src
		(rewrite_scalar_query_probe_recipe_expr (source_join_expr src) recipe_keys))))

(define query_block_with_scalar_query_probe_recipes (lambda (block entries)
	(begin
		(define recipe_keys (scalar_query_probe_recipe_keys entries))
		(make_query_block
			(qb_schema block)
			(map (qb_sources block) (lambda (src)
				(rewrite_scalar_query_probe_recipe_source src recipe_keys)))
			(rewrite_scalar_query_probe_recipe_expr (qb_fields block) recipe_keys)
			(rewrite_scalar_query_probe_recipe_expr (qb_where block) recipe_keys)
			(rewrite_scalar_query_probe_recipe_expr (qb_group block) recipe_keys)
			(rewrite_scalar_query_probe_recipe_expr (qb_having block) recipe_keys)
			(rewrite_scalar_query_probe_recipe_expr (qb_order block) recipe_keys)
			(qb_limit block)
			(qb_offset block)
			(rewrite_scalar_query_probe_recipe_expr (qb_hidden block) recipe_keys)
			(qb_stages block)
			(qb_facts block)))))

(define scalar_query_probe_recipe_seed (lambda (all_stages entry expand)
	(match entry
		'(stage requested_col) (list
			stage
			requested_col
			(scalar_first_query_probe_direct_nested_stages all_stages stage expand))
		_ (neumann_fail "build_queryplan" "malformed scalar query probe recipe entry"))))

/* A catalog stamped onto a stage is a lookup aid, not part of that stage's
probe expression. Rewriting it for every bounded projection recursively copies
the complete query catalog once per result column. Keep only the dependency
closure which the recipe can actually lower; lower_group_stage_prepare_using
still receives every transitive dependency through this compact catalog. */
(define scalar_query_probe_stage_without_catalogs (lambda (stage)
	(if (not (group_stage? stage))
		stage
		(group_stage_with_facts stage
			(filter (gs_facts stage) (lambda (entry)
				(match entry
					(cons key _value) (and
						(not (equal? key (quote stage_catalog)))
						(and
							(not (equal? key (quote lowering_catalog)))
							(not (equal? key (quote probe_catalog)))))
					_ true)))))))

(define scalar_query_probe_compact_bases (lambda (stage nested_stages)
	(unique_stages_by_id (map (cons stage nested_stages) scalar_query_probe_stage_without_catalogs))))

(define scalar_query_probe_compact_stages (lambda (stages stage nested_stages)
	(begin
		(define bases (scalar_query_probe_compact_bases stage nested_stages))
		(define catalog (lowering_catalog_rebind stages bases))
		(define cataloged (map bases (lambda (candidate)
			(if (group_stage? candidate)
				(group_stage_with_lowering_catalog candidate catalog)
				candidate))))
		(list
			(stage_by_id cataloged (gs_id stage))
			(filter (map nested_stages (lambda (nested_stage)
				(stage_by_id cataloged (gs_id nested_stage))))
				(lambda (nested_stage) (not (nil? nested_stage))))))))

(define scalar_query_probe_recipe_plan_using_index (lambda (stages closure_index bounded_recipe_keys seed)
	(match seed
		(list stage requested_col direct_stages) (begin
			(define bounded_consumer
				(has_assoc? bounded_recipe_keys (scalar_query_probe_recipe_key stage requested_col)))
			(define nested_stages
				(scalar_first_query_probe_nested_stages_using_index direct_stages closure_index))
			(define direct_source_ids (stage_id_set
				(stage_outputs_from_sources_using direct_stages (qb_sources (gs_input stage)))))
			(define inline_candidates (filter direct_stages (lambda (nested_stage)
				(and (has_assoc? direct_source_ids (gs_id nested_stage))
					(and (or (presence_probe_stage? nested_stage)
						(not (stage_shared_prepare? nested_stage)))
						(or
							(and (scalar_or_presence_probe_stage? nested_stage)
								(not (stage_has_residual_outer_refs? nested_stage)))
							(and (scalar_aggregate_probe_supported? nested_stage)
								(scalar_aggregate_probe_stage_safe? nested_stage))))))))
			(define scoped_stages (filter direct_stages (lambda (nested_stage)
				(and (has_assoc? direct_source_ids (gs_id nested_stage))
					(or (scoped_program_probe_stage? stages nested_stage)
						(and (or (scalar_or_presence_probe_stage? nested_stage)
							(scalar_aggregate_probe_supported? nested_stage))
							(not (query_result_reusable_using_stages? stages nested_stage))))))))
			(define inline_probe_stages (unique_stages_by_id (merge (list scoped_stages
				(if bounded_consumer inline_candidates (list))))))
			(define inline_owned_stages
				(scalar_first_query_probe_nested_stages_using_index inline_probe_stages closure_index))
			(define inline_owned_ids (stage_id_set inline_owned_stages))
			(define hoisted_stages (filter nested_stages (lambda (nested_stage)
				(and (group_stage? nested_stage) (not (has_assoc? inline_owned_ids (gs_id nested_stage)))
					(and (source_is_base_table? (gs_input nested_stage))
						(and (not (stage_has_residual_outer_refs? nested_stage)) (query_result_reusable_using_stages? stages nested_stage)))))))
			(define consumed_ids (stage_id_set (merge (list hoisted_stages inline_owned_stages))))
			(define prepare_stages (filter nested_stages (lambda (nested_stage)
				(not (has_assoc? consumed_ids (gs_id nested_stage))))))
			(define compact (scalar_query_probe_compact_stages stages stage nested_stages))
			(define compact_stage (nth compact 0))
			(define compact_nested_stages (nth compact 1))
			(define compact_stage_for (lambda (candidate)
				(stage_by_id compact_nested_stages (gs_id candidate))))
			(list
				compact_stage
				requested_col
				compact_nested_stages
				(map hoisted_stages compact_stage_for)
				(map prepare_stages compact_stage_for)
				(map inline_probe_stages compact_stage_for)
				bounded_consumer))
		_ (neumann_fail "build_queryplan" "malformed scalar query probe recipe seed"))))

(define scalar_query_probe_recipe_plans_using_graph (lambda (all_stages dependency_graph entries bounded_recipe_keys)
	(begin
		/* Adjacent projections often resolve the same complete declaration
		sequence. Expand it once, after merging variants. A matching ID alone
		cannot stand in for the actual stage or its lexical bindings. */
		(define previous (newsession))
		(define expand (lambda (declarations) (begin
			(define prior (previous "declarations"))
			(if (and (not (nil? prior)) (equal? (count prior) (count declarations))
				(nil? (find (produceN (count prior)) (lambda (i)
					(not (identical? (nth prior i) (nth declarations i)))) nil)))
				(previous "expanded")
				(begin
					(define expanded (stage_catalog_with_nested declarations))
					(previous "declarations" declarations)
					(previous "expanded" expanded)
					expanded)))))
		(define seeds (map (coalesceNil entries '()) (lambda (entry)
			(scalar_query_probe_recipe_seed all_stages entry expand))))
		(define direct_stages (unique_stages_by_id (merge (map seeds (lambda (seed) (nth seed 2))))))
		(define closure_index (stage_dependency_closure_index_using_graph dependency_graph direct_stages))
		(map seeds (lambda (seed)
			(scalar_query_probe_recipe_plan_using_index all_stages closure_index bounded_recipe_keys seed))))))

(define scalar_query_probe_recipe_plans (lambda (all_stages entries bounded_recipe_keys)
	(scalar_query_probe_recipe_plans_using_graph
		all_stages
		(stage_dependency_graph all_stages)
		entries
		bounded_recipe_keys)))

(define scalar_query_probe_coordinate? (lambda (key)
	(match key
		((symbol quote) _datum) false
		((symbol get_column) _tblvar _tbl_ignorecase _col _col_ignorecase) true
		((quote get_column) _tblvar _tbl_ignorecase _col _col_ignorecase) true
		_ (or (expr_contains_column_ref? key)
			(not (empty_list? (query_expr_session_reads key)))))))
(define scalar_query_probe_param_index_add (lambda (index key param) (begin
	/* Expression keys retain literal types and NULL independently of the
	generic scalar equality used by ordinary Scheme association lists. */
	(define bound (list relational_iteration_parameter param))
	(if (scalar_query_probe_coordinate? key) (index key bound) nil)
	index)))
/* Keep the empty coordinate index callable for all consumers. Only this
resolver proves the projector has no substitutions to perform. */
(define scalar_query_probe_empty_index (lambda (_expr) nil))
(define scalar_query_probe_param_index (lambda (lookup_keys logical_lookup_keys params)
	(if (empty_list? lookup_keys) scalar_query_probe_empty_index (begin
		(define logical_keys (if (equal? (count lookup_keys) (count logical_lookup_keys))
			logical_lookup_keys lookup_keys))
		(define index (make_structural_catalog (quote ast)))
		(reduce (produceN (count lookup_keys)) (lambda (_ i)
			(scalar_query_probe_param_index_add
				(scalar_query_probe_param_index_add index (nth lookup_keys i) (nth params i))
				(nth logical_keys i) (nth params i))) nil)
		(define frozen (index))
		(define keys (filter (merge (list lookup_keys logical_keys)) scalar_query_probe_coordinate?))
		/* Walkers also visit logical containers and mutable metadata. Only an
		exact admitted coordinate may enter the frozen expression catalog. Use
		the stored key so SourceInfo-transparent matches retain whole operands. */
		/* Logical and lowered reads often designate the same coordinate.
		Resolve that one entry once, including the catalog's duplicate-key
		precedence. Keep the same structural comparison at each occurrence. */
		(if (empty_list? keys) scalar_query_probe_empty_index
			(reduce (cdr keys) (lambda (same other) (and same (expression_equal? (car keys) other))) true)
			(begin
				(define key (car keys))
				(define bound (frozen key))
				(close_procedure (lambda (expr) (if (expression_equal? key expr) bound nil))))
			(close_procedure (lambda (expr) (begin
				(define key (find keys (lambda (key) (expression_equal? key expr)) nil))
				(if (nil? key) nil (frozen key))))))))))
/* A query-probe lambda evaluates its outer lookup keys before entering nested
stages. Replace inherited caller coordinates with those parameters so
dependency preparation does not emit free outer-row symbols. Derived flattening
may rename the live lookup while nested stages retain its logical predecessor;
both names therefore bind to the same parameter. */
/* One projector owns one producer's complete parameter-binding scope. Catalog
frames are lookup aids, not repeated executable tree children. The slot-3
native once identity minted by make_indexed_lowering_catalog selects a small
bucket, not equality: generic visitors may clone its local stages or parent.
Require their native identities and the exact context tail, so caller/public
frames and explicit cloned views remain distinct. Nothing is keyed by a
stage ID, printed procedure, or captured-environment equivalence. */
/* Keep the recursive parameter visitor compiled once. Projector factories
supply only their own immutable binding index and private exact-view directories;
the recursive callbacks retain that same scope throughout the complete walk. */
(define scalar_query_probe_project_expr (lambda (index frames stage_views project_source project expr)
	(begin
		/* Whole computed caller coordinates bind before structural descent. */
		(define bound (index expr))
		(if (not (nil? bound)) bound
			(lowering_catalog? expr) (begin
				(define context (slice expr 5 (count expr)))
				(define key (list (nth expr 3) context))
				(define previous (find (coalesceNil (frames key) '()) (lambda (entry)
					(and (identical? (nth entry 0) (nth expr 1))
						(identical? (nth entry 1) (nth expr 4)))) nil))
				(if (not (nil? previous)) (nth previous 2) (begin
					/* Preserve local-before-parent lookup precedence. Derived indexes
					must close over these rewritten stages, never the old directory. */
					(define stages (map (nth expr 1) project))
					(define parent (nth expr 4))
					(define parent (if (lowering_catalog? parent) (project parent) parent))
					(define rebuilt (lowering_catalog_with_projected_frame expr stages parent))
					/* Descendants may publish another view in this same bucket. */
					(frames key (cons (list (nth expr 1) (nth expr 4) rebuilt)
						(coalesceNil (frames key) '())))
					rebuilt)))
			(match expr
				((symbol query-block) schema sources fields condition groups having order limit offset hidden stages facts)
				(make_query_block schema (map sources project_source)
					(project fields) (project condition) (project groups) (project having)
					(project order) (project limit) (project offset) (project hidden)
					(map stages project) (project facts))
				((symbol union-block) mode branches order limit offset facts)
				(make_union_block mode (map branches project) (project order)
					(project limit) (project offset) (project facts))
				((symbol orc-stage) id source column sortcols sortdirs partitioncount mapcols mapfn reducefn reduceinit)
				(make_orc_stage id (project_source source) column (project sortcols)
					(project sortdirs) (project partitioncount) (project mapcols)
					(project mapfn) (project reducefn) (project reduceinit))
				((symbol window-stage) id source column sortcols sortdirs partitioncount mapcols mapfn reducefn reduceinit facts)
				(make_window_stage id (project_source source) column (project sortcols)
					(project sortdirs) (project partitioncount) (project mapcols)
					(project mapfn) (project reducefn) (project reduceinit) (project facts))
				((symbol group-stage) _id _input _domain _keys _aggregates _having _output _order _limit _offset _facts)
				(begin
					(define id (gs_id expr))
					(define previous (find (coalesceNil (stage_views id) '()) (lambda (entry)
						(identical? (car entry) expr)) nil))
					(if (not (nil? previous)) (cadr previous) (begin
						/* Freeze original outputs even for an empty index. Publish only
						a complete projected view; recursive descendants can add other
						exact variants to this bucket before this traversal returns. */
						(define stage (freeze_group_stage_aggregate_outputs expr))
						(define projected (cons (car stage)
							(mapIndex (cdr stage) (lambda (__probe_input_position __probe_input_value)
								(if (equal? __probe_input_position 1)
									(if (query_block? __probe_input_value)
										(begin
											/* Share only a completed projection of this exact input.
											Other fields still belong to the current whole variant. */
											(define __probe_input_previous (find (coalesceNil (stage_views id) '()) (lambda (entry)
												(identical? (gs_input (car entry)) __probe_input_value)) nil))
											(if (nil? __probe_input_previous) (project __probe_input_value)
												(gs_input (cadr __probe_input_previous))))
										(if (or (nil? __probe_input_value) (union_block? __probe_input_value))
											(project __probe_input_value) (project_source __probe_input_value)))
									(project __probe_input_value))))))
						(stage_views id (cons (list expr projected) (coalesceNil (stage_views id) '())))
						projected)))
				((quote get_column) tblvar tbl_ignorecase col col_ignorecase)
				(project (list (quote get_column) tblvar tbl_ignorecase col col_ignorecase))
				(cons head tail) (if (query_session_read? expr)
					expr
					(cons (project head) (map tail project)))
				_ expr)))))

/* Logical facts include association dictionaries. Match their pairs just
like ordinary list operands, even in an empty parameter scope. A syntax-only
call-depth check cannot see nested stage owners in these dictionaries. */
(define scalar_query_probe_param_projector (lambda (index) (begin
	(define frames (make_structural_catalog 'ast))
	/* One fixed parameter scope may encounter the exact same immutable stage
	through input and catalog paths. IDs select a bucket only: an explicit
	same-ID variant must still be projected against its own complete facts. */
	(define stage_views (make_structural_catalog 'ast))
	/* Only relation and JOIN operands are executable. Column/default/type
	declarations retain their exact data and immutable native generation. */
	(define project_source (lambda (src)
		(source_with_join_expr (source_with_relation src (project (source_relation src)))
			(project (source_join_expr src)))))
	(define project (lambda (expr)
		(match expr
			((symbol quote) _datum) expr
			((symbol get_column) _owner _ic _name _ci) (coalesceNil (index expr) expr)
			(cons _head _tail) (scalar_query_probe_project_expr index frames stage_views project_source project expr)
			_ expr)))
	project)))

(define scalar_query_probe_recipe_binding (lambda (plan caller_invariant_symbols)
	(match plan
		'(stage requested_col nested_stages _hoisted_stages prepare_stages inline_probe_stages bounded_consumer) (begin
			(define raw_keys (gs_keys stage))
			(define lookup_keys (qassoc_get (gs_facts stage) (quote lookup-keys) '()))
			(define logical_lookup_keys
				(qassoc_get (gs_facts stage) (quote btw2025_lookup_keys) lookup_keys))
			(define keys (if (empty_list? lookup_keys) '() raw_keys))
			(if (not (equal? (count keys) (count lookup_keys)))
				(neumann_fail "build_queryplan" "scalar query probe recipe key/domain mismatch")
				true)
			(define ag (scalar_first_probe_aggregate stage requested_col))
			(if (nil? ag)
				(neumann_fail "build_queryplan" "scalar query probe recipe references unknown aggregate column")
				true)
			(define value_expr (nth (scalar_first_probe_parts ag) 0))
			(define params (map (produceN (count keys)) (lambda (i)
				(symbol (concat "__probe_key_" i)))))
			(define param_index (scalar_query_probe_param_index lookup_keys logical_lookup_keys params))
			(define bind_params (scalar_query_probe_param_projector param_index))
			(define invariant_entries (query_invariant_probe_entries_for_stages nested_stages))
			(define annotated_nested_lookup
				(stage_lookup_with_query_invariant_probe_bindings nested_stages invariant_entries))
			(define annotated_nested_stages (lowering_catalog_stages annotated_nested_lookup))
			(define input_sources (qb_sources (gs_input stage)))
			(define input_default_alias (qassoc_get (qb_facts (gs_input stage)) (quote default_alias)
				(if (empty_list? input_sources) nil (source_alias (car input_sources)))))
			(define invariant_sources
				(query_invariant_probe_sources annotated_nested_lookup input_sources))
			/* A local relation owns its qualified coordinates even when it has no
			local invariant binding. Mask the caller directory's sole count-output
			coordinate before overlaying genuine local invariant bindings. */
			(define scoped_caller_invariant_symbols (reduce input_sources (lambda (index source)
				(set_assoc index (concat (source_alias source) "."
					(aggregate_col_name aggregate_count_descriptor)) nil)) caller_invariant_symbols))
			(define invariant_symbol_index
				/* Caller-owned invariant outputs may occur only in this payload,
				outside the recipe's nested dependency closure. Their actual binding
				is emitted by the same query preparation owner before these recipes. */
				(merge_assoc scoped_caller_invariant_symbols
					(query_invariant_probe_symbol_index annotated_nested_lookup input_sources)))
			(define invariant_probe_index (probe_stage_alias_index annotated_nested_lookup invariant_sources nil
				(lowering_catalog_planning_session annotated_nested_lookup)))
			(define rewrite_invariants (lambda (expr)
				(rewrite_query_invariant_probe_symbols invariant_symbol_index
					(rewrite_query_invariant_probe_expr
						(rewrite_scalar_first_probe_expr_using_index
							annotated_nested_lookup invariant_probe_index input_default_alias expr)))))
			(define rewrite_bound (lambda (expr)
				(rewrite_invariants
					(bind_params expr))))
			/* Stage descriptors retain their aggregate columns. Only the scalar
			recipe expression may replace a stage output with its query binding. */
			(define rewrite_bound_stage (lambda (expr)
				(rewrite_query_invariant_probe_expr
					(bind_params expr))))
			(define bound_stage (rewrite_bound_stage stage))
			(define bound_keys (gs_keys bound_stage))
			(define bound_value_expr (rewrite_bound value_expr))
			(define bound_nested_stages (map annotated_nested_stages (lambda (nested_stage)
				(rewrite_bound_stage nested_stage))))
			(define bound_prepare_stages (map prepare_stages (lambda (prepare_stage)
				(rewrite_bound_stage
					(coalesceNil (stage_by_id annotated_nested_lookup (gs_id prepare_stage)) prepare_stage)))))
			(define bound_inline_probe_stages (map inline_probe_stages (lambda (probe_stage)
				(rewrite_bound_stage
					(coalesceNil (stage_by_id annotated_nested_lookup (gs_id probe_stage)) probe_stage)))))
			(define probe_expr
				(rewrite_query_invariant_probe_symbols invariant_symbol_index
					(lower_scalar_first_query_probe_expr_using bound_stage bound_value_expr bound_keys params
						bound_nested_stages bound_prepare_stages bound_inline_probe_stages
						(stage_partition_limit bound_stage))))
			(define memoized_probe_expr (if (and bounded_consumer
				(query_result_reusable_using_stages? (cons stage nested_stages) stage))
				(list
					(physical_query_session_symbol)
					"get_or_compute_scoped"
					(physical_query_scope_symbol)
					(list (quote concat)
						(concat (scalar_query_probe_recipe_key stage requested_col) ":")
						(list (quote serialize) (cons (quote list) params)))
					(quote tx)
					(list (quote lambda) (list (quote tx)) probe_expr))
				probe_expr))
			(list
				(quote define)
				(symbol (scalar_query_probe_recipe_key stage requested_col))
				(list (quote lambda) params memoized_probe_expr)))
		_ (neumann_fail "build_queryplan" "malformed scalar query probe recipe plan"))))

(define scalar_query_probe_recipe_bindings (lambda (plans caller_invariant_symbols)
	(map (coalesceNil plans '()) (lambda (plan)
		(scalar_query_probe_recipe_binding plan caller_invariant_symbols)))))

(define scalar_query_probe_recipe_hoisted_stages (lambda (plans)
	(unique_stages_by_id (merge (map (coalesceNil plans '()) (lambda (plan)
		(match plan
			'(_stage _requested_col _nested_stages hoisted_stages _prepare_stages _inline_probe_stages _bounded_consumer) hoisted_stages
			_ '())))))))

(define scalar_query_probe_recipe_prepare_exprs (lambda (plans)
	(begin
		(define stages (scalar_query_probe_recipe_hoisted_stages plans))
		(define stage_catalog (unique_stages_by_id (merge (map (coalesceNil plans '()) (lambda (plan)
			(match plan
				'(_stage _requested_col nested_stages _hoisted_stages _prepare_stages _inline_probe_stages _bounded_consumer) nested_stages
				_ '()))))))
		(define shared_stages (filter stages stage_shared_prepare?))
		(define direct_stages (filter stages (lambda (stage) (not (stage_shared_prepare? stage)))))
		(merge (list
			(lazy_stage_prepare_bindings stage_catalog shared_stages)
			(map shared_stages stage_prepare_call_expr)
			(lower_unique_stage_prepares_using direct_stages direct_stages direct_stages)
			(lower_stage_materialize_all stages))))))

(define lower_exists_union_probe_branch (lambda (sources default_alias branch probe all_stages dependency_graph)
	(begin
		(define prepared
			(query_block_with_prepared_sources_using_graph all_stages dependency_graph branch))
		(if (not (and (query_block? prepared) (single_source? (qb_sources prepared))))
			(neumann_fail "build_queryplan" "EXISTS UNION point probe requires one prepared branch source")
			true)
		(define src (car (qb_sources prepared)))
		(if (not (source_is_base_table? src))
			(neumann_fail "build_queryplan" "EXISTS UNION point probe requires base-table branches")
			true)
		(define key_expr (query_block_first_expr prepared))
		(define condition (combine_where (qb_where prepared) (source_join_expr src)))
		(define probe_term (list (quote equal??) key_expr probe))
		(define probe_work_rows (planner_row_count_after_selectivity
			src (list src) (source_alias src) probe_term 1 (planner_context_session (qb_facts prepared))))
		(define filtercols (merge_unique (list
			(extract_columns_for_alias src condition)
			(extract_columns_for_alias src key_expr))))
		(compile_scan_plan (quote scan_exists)
			(physical_query_tx_symbol)
			(source_scan_table_expr src condition)
			(cons (quote list) filtercols)
			(list (quote lambda)
				(map filtercols (lambda (col) (symbol (concat (source_alias src) "." col))))
				(list (quote and)
					(lower_column_expr_for_alias_in_context src condition probe_work_rows)
					(list (quote equal??)
						(lower_column_expr_for_alias src key_expr)
						(lower_column_expr_for_join sources default_alias probe))))))))

/* EXISTS is short-circuiting, so selective independent UNION branches remain
one n-ary physical OR of bounded probes. This preserves the logical union tree
until lowering without creating a depth-proportional binary OR chain. */
(define lower_exists_union_probe_expr (lambda (sources default_alias branches probe all_stages)
	(begin
		/* All branches resolve against the same immutable decorrelation catalog.
		Build its indexes once instead of rediscovering the complete stage set for
		every arm of a wide UNION. */
		(define branch_stages (merge (map (coalesceNil branches '()) (lambda (branch)
			(if (query_block? branch) (qb_stages branch) '())))))
		(define stage_lookup
			(lowering_catalog_rebind all_stages
				(make_lowering_catalog (merge_stage_catalogs (list all_stages branch_stages)))))
		(define dependency_graph (stage_dependency_graph stage_lookup))
		(cons (quote or)
			(map (coalesceNil branches '()) (lambda (branch)
				(lower_exists_union_probe_branch
					sources default_alias branch probe stage_lookup dependency_graph)))))))

/* A scalar-first probe whose input is a derived table wrapping exactly one
base table, keyed by one of that table's own unique-key columns, is a
foreign-key point lookup: the same (small) set of key values recurs across
many outer rows (e.g. a dokument row's mandant/standort/... FK). Direct
per-row probing (lower_scalar_first_query_probe_expr) recomputes the value
fresh for every outer row even when many rows share the same key. When the
cost model prefers a reusable carrier over N direct probes -- the same
comparison already used to decide whether a nested presence stage should be
inlined -- lower this as a group keytable instead, built once and read via
O(1) point lookups. Multi-column and non-unique-key domains keep using the
direct probe; only the single-unique-column case is eligible here.

The stage's key domain may include session reads (e.g. a permission check
correlated to the current user) alongside the true per-outer-row key. Those
are constant for the whole query execution and are not part of what makes a
row-to-row carrier worth building; group_stage_session_domain_keys already
identifies them for other group-stage lowering, so the same rows/columns
carrier semantics apply here. */
/* Locate the remaining, single non-session source key once. A point-lookup
carrier additionally verifies uniqueness below. A RecSet carrier does not need
that proof: it consumes the stage's already grouped key domain, then projects
those unique result keys onto every matching driver row. */
(define scalar_first_probe_row_key_index (lambda (stage src keys)
	(begin
		(define session_indices (filter
			(map (group_stage_session_domain_keys stage) (lambda (expr) (group_key_expr_index keys expr)))
			(lambda (idx) (not (nil? idx)))))
		(define row_indices (filter (produceN (count keys)) (lambda (i) (not (contains? session_indices i)))))
		(if (not (equal? (count row_indices) 1))
			nil
			(begin
				(define idx (car row_indices))
				(define col (direct_column_name_for_alias src (nth keys idx)))
				(if (nil? col) nil idx))))))

(define scalar_first_probe_keytable_key_index (lambda (stage src keys)
	(begin
		(define idx (scalar_first_probe_row_key_index stage src keys))
		(if (nil? idx)
			nil
			(begin
				(define col (direct_column_name_for_alias src (nth keys idx)))
				(define primary_key (source_storage_primary_key_columns src))
				(define unique_keys (merge (list
					(source_storage_unique_key_sets src)
					(if (empty_list? primary_key) '() (list primary_key)))))
				(if (reduce unique_keys (lambda (found key_cols)
					(or found (and (equal? (count key_cols) 1) (equal? (car key_cols) col))))
					false)
					idx
					nil))))))

/* Only a RecSet projected onto its complete driver relation consumes the
already-grouped key domain. A row-local scalar projection still lacks that
consumer boundary and must retain the unique-key proof used by direct probes. */
(define scalar_first_probe_recset_key_index (lambda (stage src keys allow_grouped_domain_projection)
	(if allow_grouped_domain_projection
		(scalar_first_probe_row_key_index stage src keys)
		(scalar_first_probe_keytable_key_index stage src keys))))

/* A request-local carrier has already bound session-domain expressions while
building its rows. Only the remaining row-varying key belongs to a RecSet key
index or a projection onto another base table. Keeping this projection shape
canonical prevents session keys from becoming fake target columns. */
(define scalar_first_probe_recset_row_keys (lambda (stage src)
	(begin
		(define keys (gs_keys stage))
		(define idx (if (nil? src) nil
			(scalar_first_probe_row_key_index stage src keys)))
		(if (nil? idx) '() (list (nth keys idx))))))

/* stage_direct_probe_cost_preferred? only weighs the two costs against each
other when probe_work_rows is a known number; planner_direct_presence_probe_preferred?
short-circuits to false otherwise, purely because (number? probe_rows) fails,
not because the comparison came out in the carrier's favor. Treating "not
known to be direct-preferred" as "carrier preferred" is wrong: with no row
estimate, the carrier's own cost (input_rows, e.g. a large base table) was
never checked either, and a keytable over the whole source can be far more
expensive than any number of direct probes. Only activate this path when we
actually have a probe-count estimate to compare against; otherwise keep the
existing, already-safe direct probe. */
(define scalar_first_probe_keytable_cost (lambda (input_rows probe_rows aggregate_width)
	(planner_cost
		planner_group_relation_startup_ns
		(* input_rows (+ planner_membership_scan_row_ns
			(* aggregate_width planner_membership_map_column_row_ns)))
		(* probe_rows planner_group_relation_probe_ns)
		0 0
		(* input_rows planner_group_relation_build_row_ns)
		(* input_rows (+ 8 (* aggregate_width 8)))
		0 input_rows 0.7)))

(define scalar_first_probe_keytable_cost_preferred? (lambda (stage probe_work_rows)
	(begin
		(define probe_rows (planner_literal_value probe_work_rows))
		(define input_rows (planner_stage_input_rows (gs_input stage)))
		(define aggregate_width (max 1 (count (gs_aggregates stage))))
		(and (number? probe_rows)
			(and (> probe_rows 0)
				(and (number? input_rows)
					(planner_cost_better?
						(scalar_first_probe_keytable_cost input_rows probe_rows aggregate_width)
						(planner_direct_presence_probe_cost (* probe_rows aggregate_width)))))))))

(define scalar_first_probe_keytable_eligible? (lambda (stage src keys probe_work_rows)
	/* Unlike lower_direct_scalar_query_probe, this path builds the keytable via
	lower_group_stage_prepare_using, the same general machinery any group-stage
	(including ones with nested dependent stages, like a nested EXISTS check)
	already uses. So qb_stages on src need not be empty here -- only the shape
	of src's own group/having/order/limit and its join-key's uniqueness matter. */
	(and (single_source? (qb_sources src))
		(source_is_base_table? (car (qb_sources src)))
		(empty_list? (qb_group src))
		(nil? (qb_having src))
		(empty_list? (qb_order src))
		(nil? (qb_limit src))
		(nil? (qb_offset src))
		(scalar_first_probe_keytable_eligible_base? stage (car (qb_sources src)) keys probe_work_rows))))

/* untangle_query's derived-table inlining commonly collapses a simple
`FROM (SELECT ... FROM t WHERE t.pk = domain) alias` down to gs_input being
t itself: there is no wrapping query-block left once the derived table's
single source has been inlined. That shape is eligible for the same keytable
treatment as the query-block case; there is just no (qb_sources src) to look
through to reach the base table -- src already is it. */
(define scalar_first_probe_keytable_eligible_base? (lambda (stage src keys probe_work_rows)
	/* Shape and uniqueness use only the already bound declarations.
	Check lifetime before costing a qualifying keytable. */
	(and (not (nil? (scalar_first_probe_keytable_key_index stage src keys)))
		(stage_result_reusable? stage)
		(scalar_first_probe_keytable_cost_preferred? stage probe_work_rows))))

(define lower_keytable_scalar_first_probe_expr (lambda (all_stages stage requested_col resolved_lookup_key partition_limit maintained)
	(begin
		(define probe_catalog (qassoc_get (gs_facts stage) (quote probe_catalog) '()))
		(define stage_catalog (lowering_catalog_rebind all_stages
			(stage_catalog_with_nested
				(merge_stage_catalogs (list all_stages probe_catalog (nested_stage_catalog stage))))))
		(define physical_stage (if (empty_list? probe_catalog)
			stage
			(group_stage_with_stage_catalog stage stage_catalog)))
		/* The ORDER column outlives its creating statement. Its callback
		reads the prepared shared table independently, including on an OLD
		row miss during a later mutation. Ordinary probes keep their caller. */
		(define read_tx (if maintained nil (physical_query_tx_symbol)))
		(define source (if maintained
			(list 'table (group_stage_cache_schema physical_stage) false
				(group_stage_cache_relation physical_stage) false read_tx)
			(group_stage_table_expr stage_catalog physical_stage)))
		(list (quote begin)
			(if maintained nil (lower_group_stage_prepare_using stage_catalog stage_catalog physical_stage true nil))
			(compile_scan_plan (quote scan_order)
				read_tx source
				(cons (quote list) (list "k0"))
				(list (quote lambda) (list (quote __kt_k0))
					(list (quote equal??) (quote __kt_k0) resolved_lookup_key))
				(cons (quote list) '())
				(cons (quote list) '())
				0
				0
				partition_limit
				(cons (quote list) (list requested_col))
				(scan_mapreduce_expr (list (symbol requested_col))
					(scalar_once_reduce_first) (symbol requested_col))
				nil
				false)))))

/* A scalar-first probe whose own value is presence-shaped (the same shape
presence_bool_stage_output_expr? already recognizes for the group-stage-prepare
path) can additionally be served by a RecSet: build the same group-cache
keytable once, then materialize a RecSet of the domain rows where the cached
value is true, and turn every driving row's check into an O(1) closure call
via recset_key_index instead of a per-row scan_order point-read. Only
presence-shaped values qualify -- recset_key_index answers membership, it
cannot return an arbitrary scalar the way the keytable point-read can. */
/* Calibrated cost source: tools/costgen (see planner_recset_carrier_cost).
RecSet's per-driving-row cost is folded entirely into its one-pass build --
unlike the keytable carrier, there is no separate per-row read term because
recset_project_join already visits every driving row once while building the
membership set. */
(define scalar_first_probe_recset_cost_preferred? (lambda (stage probe_work_rows carrier_work_rows planning_session)
	(and (number? (planner_literal_value probe_work_rows))
		(and (number? (planner_literal_value carrier_work_rows))
			(begin
				(define probe_rows (planner_literal_value probe_work_rows))
				(define carrier_rows (planner_literal_value carrier_work_rows))
				(define input_rows (planner_stage_input_rows (gs_input stage)))
				(and (number? input_rows)
					(begin
						(define recset_cost (planner_recset_carrier_cost input_rows carrier_rows))
						(define direct_cost (planner_direct_presence_probe_cost probe_rows))
						(define keytable_cost (planner_presence_carrier_cost input_rows probe_rows))
						(define chosen (if (planner_cost_better? recset_cost direct_cost)
							(if (planner_cost_better? recset_cost keytable_cost)
								(quote recset_carrier)
								(quote group_keytable))
							(if (planner_cost_better? direct_cost keytable_cost)
								(quote direct_subscan)
								(quote group_keytable))))
						(planner_record_physical_decision
							(list
								(list "decision_id" (concat "scalar_presence_carrier:" (gs_id stage)))
								(list "decision" "scalar_presence_carrier")
								(list "stage" (gs_id stage))
								(list "chosen" (string chosen))
								(list "reason" "lowest_total_ns")
								(list "inputs" (list
									(list "domain_rows" input_rows)
									(list "probe_rows" probe_rows)
									(list "carrier_rows" carrier_rows)))
								(list "alternatives" (map
									(list
										(list (quote recset_carrier) recset_cost)
										(list (quote group_keytable) keytable_cost)
										(list (quote direct_subscan) direct_cost))
									(lambda (candidate)
										(list
											(list "plan" (string (car candidate)))
											(list "status" (if (equal? (car candidate) chosen) "chosen" "rejected"))
											(list "reason" (if (equal? (car candidate) chosen) "lowest_total_ns" "higher_total_ns_or_memory_tiebreak"))
											(list "cost" (planner_cost_explain (cadr candidate)))))))) planning_session)
						(and
							(planner_cost_better? recset_cost (planner_direct_presence_probe_cost probe_rows))
							(planner_cost_better? recset_cost (planner_presence_carrier_cost input_rows probe_rows))))))))))

/* Mixed invariant/correlated children rule out the direct boolean producer,
not the grouped carrier. The latter prepares the ordinary stage and then
projects its completed truth values; source_parts keeps the direct producer's
separate ownership proof before choosing that faster implementation. */
(define scalar_first_probe_recset_eligible? (lambda (stages graph stage src keys probe_work_rows carrier_work_rows requested_col allow_grouped_domain_projection planning_session)
	(and (single_real_source? (qb_sources src))
		(source_is_base_table? (single_real_source (qb_sources src)))
		(empty_list? (qb_group src))
		(nil? (qb_having src))
		(empty_list? (qb_order src))
		(nil? (qb_limit src))
		(nil? (qb_offset src))
		(not (nil? (scalar_first_probe_recset_key_index
			stage (single_real_source (qb_sources src)) keys allow_grouped_domain_projection)))
		(stage_boolean_shaped? graph stage requested_col)
		(query_result_reusable_using_stages? stages stage)
		(scalar_first_probe_recset_cost_preferred?
			stage probe_work_rows carrier_work_rows planning_session))))

(define scalar_first_probe_recset_eligible_base? (lambda (stages graph stage src keys probe_work_rows carrier_work_rows requested_col allow_grouped_domain_projection planning_session)
	(and (query_result_reusable_using_stages? stages stage)
		(not (nil? (scalar_first_probe_recset_key_index
			stage src keys allow_grouped_domain_projection)))
		(and (stage_boolean_shaped? graph stage requested_col)
			(scalar_first_probe_recset_cost_preferred? stage probe_work_rows carrier_work_rows planning_session)))))

(define recset_scalar_first_probe_lookup_key (lambda (stage)
	(concat "__recset_probe_" (fnv_hash (gs_id stage)))))

(define physical_query_session_symbol (lambda ()
	(quote session)))

(define physical_query_scope_symbol (lambda ()
	(list (quote tx_query) (quote tx))))

(define physical_query_tx_symbol (lambda ()
	(quote tx)))

(define physical_query_tx_at_depth (lambda (depth)
	(if (equal? depth 0)
		(physical_query_tx_symbol)
		(list (quote outer) depth (physical_query_tx_symbol)))))

(define physical_query_symbol_named? (lambda (expr expected_name)
	(and (symbol? expr)
		(equal? (string expr) expected_name))))

(define lower_recset_stage_prepare_once_expr (lambda (stage_catalog stage)
	(if (invocation_group_stage? stage_catalog stage)
		(lower_group_stage_prepare_using stage_catalog stage_catalog stage true nil)
		(list
			(physical_query_session_symbol)
			"get_or_compute_scoped"
			(physical_query_scope_symbol)
			(stage_prepare_key stage)
			(quote tx)
			(list (quote lambda) (list (quote tx))
				(list (quote !begin)
					(lower_group_stage_prepare_using stage_catalog stage_catalog stage true nil)
					true))))))

/* A decorrelated base-table presence stage already is a semijoin relation:
scan the child-side predicate, then let its grouping columns identify the true
domain keys. This carrier is closed before the parent-domain scan and therefore
must not initialize a correlated group-cache column which still expects a
lexical outer row. Projection and key-index consumers can both reuse the same
(prepare, RecSet, source-key-columns) representation below. */
(define direct_base_presence_recset_source_parts (lambda (stage)
	(if (or (not (qassoc_get (gs_facts stage) (quote direct_presence_recset_context) false))
		(or (not (presence_probe_stage? stage))
			(or (not (source_is_base_table? (gs_input stage)))
				(stage_has_residual_outer_refs? stage))))
		nil
		(begin
			(define src (gs_input stage))
			(define source_key_cols (map (gs_keys stage) (lambda (key)
				(direct_column_name_for_alias src key))))
			(if (or (empty_list? source_key_cols)
				(reduce source_key_cols (lambda (invalid col)
					(or invalid (nil? col))) false))
				nil
				(begin
					(define condition (coalesceNil
						(qassoc_get (gs_facts stage) (quote condition) true) true))
					(define filtercols (extract_columns_for_alias src condition))
					(list true
						(compile_scan_plan (quote scan_recset)
							(physical_query_tx_symbol)
							(source_table_expr src)
							(cons (quote list) filtercols)
							(list (quote lambda)
								(map filtercols (lambda (col)
									(symbol (concat (source_alias src) "." col))))
								(lower_column_expr_for_alias src condition)))
						source_key_cols)))))))

(define direct_boolean_recset_query_scope_dependency? (lambda (stage)
	(and (empty_list? (gs_domain stage))
		(empty_list? (qassoc_get (gs_facts stage) (quote lookup-keys) '())))))

(define direct_boolean_recset_input_stages (lambda (stage_catalog stage)
	(begin
		(define owner_handle (qassoc_get (gs_facts stage) (quote btw2025_handle) nil))
		(unique_stages_by_id (merge (list
			(stage_outputs_from_sources_using stage_catalog (qb_sources (gs_input stage)))
			(if (nil? owner_handle) '()
				(filter (lowering_catalog_stages stage_catalog) (lambda (candidate)
					(equal? (qassoc_get (gs_facts candidate) (quote btw2025_parent) nil)
						owner_handle))))))))))

(define direct_boolean_recset_input_ownership_closed? (lambda (stage_catalog stage)
	(begin
		(define direct_stages (direct_boolean_recset_input_stages stage_catalog stage))
		(define has_invariant (reduce direct_stages (lambda (found dependency)
			(or found (direct_boolean_recset_query_scope_dependency? dependency))) false))
		(define has_correlated (reduce direct_stages (lambda (found dependency)
			(or found (not (direct_boolean_recset_query_scope_dependency? dependency)))) false))
		(not (and has_invariant has_correlated)))))

(define direct_boolean_recset_input_stages_supported? (lambda (stage_catalog stage)
	(reduce (direct_boolean_recset_input_stages stage_catalog stage)
		(lambda (supported dependency)
			(and supported
				(and (not (scalar_aggregate_probe_stage? dependency))
					(not (scalar_cardinality_probe_stage? dependency)))))
		true)))

/* Keep operator selection and emission on the same capability boundary. A
direct boolean RecSet can compose scalar-first leaves and ordinary domain
predicates, but other physical probes still require their relational carrier.
Reject those trees while alternatives are being selected instead of entering
the emitter and failing after the ordinary carrier has been discarded. */
(define boolean_recset_stage_value_supported? (lambda (graph stage requested_col)
	(begin
		(define aggregate (if (nil? requested_col)
			(if (empty_list? (gs_aggregates stage)) nil (car (gs_aggregates stage)))
			(scalar_first_probe_aggregate stage requested_col)))
		(and (not (nil? aggregate))
			(boolean_recset_expr_supported? graph stage
				(car (scalar_first_probe_parts aggregate)))))))

(define boolean_recset_expr_supported? (lambda (graph owner_stage expr)
	(match expr
		((symbol scalar_first_probe) stage requested_col)
		(boolean_recset_stage_value_supported? graph stage requested_col)
		((quote scalar_first_probe) stage requested_col)
		(boolean_recset_stage_value_supported? graph stage requested_col)
		((symbol scalar_first_probe) stage requested_col _dependencies)
		(boolean_recset_stage_value_supported? graph stage requested_col)
		((quote scalar_first_probe) stage requested_col _dependencies)
		(boolean_recset_stage_value_supported? graph stage requested_col)
		((symbol scalar_aggregate_probe) _stage _requested_col) false
		((quote scalar_aggregate_probe) _stage _requested_col) false
		((symbol scalar_cardinality_probe) _stage _requested_col) false
		((quote scalar_cardinality_probe) _stage _requested_col) false
		((symbol sql_not) inner) (boolean_recset_expr_supported? graph owner_stage inner)
		((quote sql_not) inner) (boolean_recset_expr_supported? graph owner_stage inner)
		((symbol not) inner) (boolean_recset_expr_supported? graph owner_stage inner)
		((quote not) inner) (boolean_recset_expr_supported? graph owner_stage inner)
		((symbol equal??) inner true) (boolean_recset_expr_supported? graph owner_stage inner)
		((quote equal??) inner true) (boolean_recset_expr_supported? graph owner_stage inner)
		((symbol coalesceNil) inner false) (boolean_recset_expr_supported? graph owner_stage inner)
		((quote coalesceNil) inner false) (boolean_recset_expr_supported? graph owner_stage inner)
		((symbol coalesceNil) inner 0) (boolean_recset_expr_supported? graph owner_stage inner)
		((quote coalesceNil) inner 0) (boolean_recset_expr_supported? graph owner_stage inner)
		((symbol coalesceNil) inner nil) (boolean_recset_expr_supported? graph owner_stage inner)
		((quote coalesceNil) inner nil) (boolean_recset_expr_supported? graph owner_stage inner)
		((symbol >) inner 0) (boolean_recset_expr_supported? graph owner_stage inner)
		((quote >) inner 0) (boolean_recset_expr_supported? graph owner_stage inner)
		((symbol if) condition then_expr else_expr)
		(and (boolean_recset_expr_supported? graph owner_stage condition)
			(and (boolean_recset_expr_supported? graph owner_stage then_expr)
				(boolean_recset_expr_supported? graph owner_stage else_expr)))
		((quote if) condition then_expr else_expr)
		(boolean_recset_expr_supported? graph owner_stage
			(list (symbol "if") condition then_expr else_expr))
		((symbol get_column) tblvar _ignorecase col _col_ignorecase)
		(begin
			(define dependency (stage_dependency_for_output_alias graph owner_stage tblvar))
			(if (nil? dependency)
				true
				(boolean_recset_stage_value_supported? graph dependency col)))
		((quote get_column) tblvar ignorecase col col_ignorecase)
		(boolean_recset_expr_supported? graph owner_stage
			(list (symbol "get_column") tblvar ignorecase col col_ignorecase))
		(cons head items) (if (or
			(or (equal? head (quote and)) (equal? head (symbol "and")))
			(or (equal? head (quote or)) (equal? head (symbol "or"))))
			(reduce items (lambda (supported item)
				(and supported (boolean_recset_expr_supported? graph owner_stage item))) true)
			(empty_list? (expr_probe_stages expr)))
		_ true)))

(define direct_boolean_recset_stage_eligible? (lambda (stage_catalog graph stage requested_col)
	(and (query_result_reusable_using_stages? stage_catalog stage)
		(and (query_block? (gs_input stage))
			(and (scalar_value_stage? stage)
				(and (equal? (count (gs_aggregates stage)) 1)
					(begin
						(define aggregate (if (nil? requested_col)
							(car (gs_aggregates stage))
							(scalar_first_probe_aggregate stage requested_col)))
						(and (not (nil? aggregate))
							(and (boolean_recset_expr_supported? graph stage
								(car (scalar_first_probe_parts aggregate)))
								(and (stage_boolean_shaped? graph stage requested_col)
									(begin
										/* Correlated child stages are closed by this producer; invariant child
										stages belong to the enclosing query scope. Either ownership model is
										exact alone, including transitive mixtures already closed by a child.
										Direct siblings using both models would cross a lexical boundary, so
										leave that operator-infeasible shape on the ordinary exact carrier.
										This is a scope proof, never a SQL-shape or cardinality heuristic. */
										(define carrier_src (scalar_first_probe_carrier_source (gs_input stage)))
										(and (direct_boolean_recset_input_stages_supported? stage_catalog stage)
											(and (direct_boolean_recset_input_ownership_closed? stage_catalog stage)
												(not (nil? (boolean_recset_domain_source
													(gs_input stage)
													(scalar_first_probe_recset_row_keys stage carrier_src)))))))))))))))))

(define lower_direct_boolean_stage_recset_expr (lambda (stage_catalog stage share_result allow_direct_presence planning_session)
	(begin
		/* A projected outer carrier closes its complete boolean tree before any
		driver callback. Overlay only the presence leaves so they can use their direct
		semijoin RecSet; unrelated stages remain in the indexed parent catalog. A
		per-row key-index consumer leaves the catalog unchanged and retains the
		canonical shared group relation. */
		(define direct_catalog (if allow_direct_presence
			(begin
				(define annotated_presence_stages (map
					(filter (lowering_catalog_stages stage_catalog) presence_probe_stage?)
					(lambda (candidate)
						(group_stage_with_facts candidate
							(qassoc_set (gs_facts candidate)
								(quote direct_presence_recset_context) true)))))
				(make_indexed_lowering_catalog annotated_presence_stages
					(if (lowering_catalog? stage_catalog)
						stage_catalog
						(make_indexed_lowering_catalog stage_catalog nil))))
			stage_catalog))
		(define decision_id (concat "boolean_stage_recset:" (gs_id stage)))
		(planner_record_physical_decision (list
			(list "decision_id" decision_id)
			(list "decision" "boolean_stage_recset")
			(list "decision_site" "group_stage_result_sink")
			(list "chosen" "direct_recset")
			(list "selection" "dominance")
			(list "reason" "single_exact_boolean_consumer_needs_no_group_relation")
			(list "alternatives" (list
				(list (list "plan" "direct_recset") (list "status" "chosen"))
				(list (list "plan" "group_cache_recset") (list "status" "rejected")
					(list "reason" "redundant_mutable_materialization"))))) planning_session)
		/* RecSet algebra closes every nested stage producer before the domain scan.
		The resulting expression has no lexical outer-row dependency and is therefore
		safe to share between filters and projections in this query generation. */
		(define producer (lower_group_stage_prepare_using
			direct_catalog direct_catalog stage true (quote boolean-recset)))
		(if share_result
			(list
				(physical_query_session_symbol)
				"get_or_compute_scoped"
				(physical_query_scope_symbol)
				(concat "__direct_boolean_recset_" (fnv_hash (gs_id stage)))
				(quote tx)
				(list (quote lambda) (list (quote tx)) producer))
			producer))))

(define scalar_first_probe_recset_source_parts (lambda (all_stages stage requested_col share_result allow_direct_presence planning_session)
	(begin
		(define probe_catalog (qassoc_get (gs_facts stage) (quote probe_catalog) '()))
		(define stage_catalog (lowering_catalog_rebind all_stages
			(stage_catalog_with_nested
				(merge_stage_catalogs (list all_stages probe_catalog (nested_stage_catalog stage))))))
		(define catalog_stage (stage_by_id stage_catalog (gs_id stage)))
		(define physical_stage (if (empty_list? probe_catalog)
			(coalesceNil catalog_stage stage)
			(group_stage_with_stage_catalog (coalesceNil catalog_stage stage) stage_catalog)))
		(define graph (stage_dependency_graph stage_catalog))
		(define direct_presence_parts
			(direct_base_presence_recset_source_parts physical_stage))
		(if (not (nil? direct_presence_parts))
			direct_presence_parts
			(if (direct_boolean_recset_stage_eligible?
				stage_catalog graph physical_stage requested_col)
				(begin
					(define carrier_src (scalar_first_probe_carrier_source
						(gs_input physical_stage)))
					(define row_keys (scalar_first_probe_recset_row_keys
						physical_stage carrier_src))
					(define domain_src (boolean_recset_domain_source
						(gs_input physical_stage) row_keys))
					(list true
						(lower_direct_boolean_stage_recset_expr
							stage_catalog physical_stage share_result allow_direct_presence planning_session)
						(map row_keys (lambda (key)
							(direct_column_name_for_alias domain_src key)))))
				(begin
					(define cache (group_stage_cache physical_stage))
					(define cache_schema (group_cache_schema cache))
					(define cache_relation (group_cache_relation cache))
					(define carrier_src (scalar_first_probe_carrier_source
						(gs_input physical_stage)))
					(define row_keys (scalar_first_probe_recset_row_keys
						physical_stage carrier_src))
					(define row_key_index (if (empty_list? row_keys) nil
						(group_key_expr_index (gs_keys physical_stage) (car row_keys))))
					(if (nil? row_key_index)
						(neumann_fail "build_queryplan" "scalar RecSet carrier has no row-domain key")
						true)
					/* A shared group cache retains several invocation domains. Its
					preparation updates this domain, but does not remove other users'
					groups. Restrict the session domain before extracting true rows. */
					(define key_names (group_key_cols (gs_keys physical_stage)))
					(define domain_pairs (group_stage_session_key_pairs physical_stage
						(gs_keys physical_stage) key_names))
					(define filtercols (cons requested_col (map domain_pairs cadr)))
					(define value_condition (if (presence_probe_stage? physical_stage)
						(list (quote >) (list (quote coalesceNil) (symbol requested_col) 0) 0)
						(list (quote equal??) (symbol requested_col) true)))
					(define domain_conditions (map domain_pairs (lambda (pair)
						(group_session_key_equal_expr (symbol (cadr pair)) (car pair)))))
					(list
						(if share_result
							(lower_recset_stage_prepare_once_expr stage_catalog physical_stage)
							(lower_group_stage_prepare_using
								stage_catalog stage_catalog physical_stage true nil))
						(compile_scan_plan (quote scan_recset)
							(physical_query_tx_symbol)
							(group_stage_table_expr stage_catalog physical_stage)
							(quoted_runtime_list filtercols)
							(list (quote lambda) (map filtercols symbol)
								(combine_where_terms (cons value_condition domain_conditions) true)))
						(list (nth (group_key_cols (gs_keys physical_stage)) row_key_index)))))))))

(define lower_recset_scalar_first_probe_expr (lambda (all_stages stage requested_col resolved_lookup_key)
	(begin
		(define source_parts
			(scalar_first_probe_recset_source_parts all_stages stage requested_col true false nil))
		(define lookup_key (recset_scalar_first_probe_lookup_key stage))
		(define lookup_value (symbol (concat "__recset_lookup_value_"
			(fnv_hash (gs_id stage)))))
		(define lookup_expr (list (quote apply)
			(list
				(physical_query_session_symbol)
				"get_or_compute_scoped"
				(physical_query_scope_symbol)
				lookup_key
				(quote tx)
				(list (quote lambda) (list (quote tx))
					(list (quote recset_key_index)
						(physical_query_tx_symbol)
						(cadr source_parts)
						(quoted_runtime_list (nth source_parts 2)) "join")))
			(list (quote list) lookup_value)))
		/* Bind the consumer-row key before entering the producer begin. begin owns a
		shared numbered scope, while scan adapters may close the producer callbacks
		independently. Lowering the row key inside that scope would bake its extra
		outer hop into the cached producer and can escape the actual row closure when
		several correlated projections share one continuation. Do not emit that scope
		when preparation is the literal no-op true: removing it only after nested
		callbacks were optimized would leave their outer depths one level too large.
		The explicit value parameter keeps producer construction closed and makes
		lexical ownership independent of the surrounding projection shape. */
		(list
			(list (quote lambda) (list lookup_value)
				(if (equal? (car source_parts) true)
					lookup_expr
					(list (quote begin) (car source_parts) lookup_expr)))
			resolved_lookup_key))))

/* Once the consuming scan has selected the RecSet alternative, project the
true group keys directly onto that scan's base-table record positions. This
is the carrier itself, not another membership decision: the group-stage
preparation, truth RecSet, and key projection all belong to the same physical
choice at the consuming join edge. */
(define lower_projected_recset_scalar_first_probe_expr (lambda (all_stages stage requested_col target_src target_col share_result planning_session)
	(begin
		(define source_parts
			(scalar_first_probe_recset_source_parts
				all_stages stage requested_col false true planning_session))
		(define source_key_cols (nth source_parts 2))
		(if (not (equal? (count source_key_cols) 1))
			(neumann_fail "build_queryplan" "projected scalar RecSet has no resolved row-domain key")
			true)
		(define projected (list (quote begin)
			(car source_parts)
			(list (quote recset_project_join)
				(physical_query_tx_symbol)
				(cadr source_parts)
				(quoted_runtime_list source_key_cols)
				(source_table_expr target_src)
				(quoted_runtime_list (list target_col)))))
		/* This carrier covers the complete row-key domain, not the current
		consumer row. Its only invocation bindings are the explicit session
		coordinates of the decorrelated stage. Share the completed projection
		within one query generation, including those coordinates in its identity;
		never retain a RecSet across queries or transaction visibility changes. */
		(if share_result
			(list (physical_query_session_symbol) "get_or_compute_scoped"
				(physical_query_scope_symbol)
				(list (quote concat)
					(concat "__projected_scalar_recset_" (stable_structural_hash
						(list (gs_id stage) requested_col (source_table_expr target_src) target_col) true) ":")
					(list (quote serialize) (cons (quote list) (group_stage_session_domain_keys stage))))
				(physical_query_tx_symbol)
				(list (quote lambda) (list (physical_query_tx_symbol)) projected))
			projected))))

/* Select one physical realization at the consumer which owns this probe.
Logical decorrelation contributes the stage shape; the current scan node
contributes its work estimate. Emitters below only implement the selected
operator and do not repeat policy gates, so future carriers join this one
choice table instead of adding another promotion path.

Decision contract: resolve an operator without comparing costs only when a
semantic proof makes every competing realization strictly redundant. Every
choice that can change with cardinality, selectivity, cache state, or data
growth belongs in the calibrated comparison above and must retain the planner's
recompile gate. A segment-invariant scalar is the proof case here: one cached
scalar value replaces the same value for every segment row, while a carrier
would still have to project that value over the segment. */
(define scalar_first_probe_physical_operator (lambda (stages graph stage src keys probe_work_rows carrier_work_rows requested_col probe_semantics allow_grouped_domain_projection planning_session)
	(if (union_block? src)
		(quote union-probe)
		/* Presence over a constant row domain has the ordinary list-scan
		capability. Native index/cache alternatives need a mutable owner;
		scalar value/cardinality profiles retain their existing admission. */
		(and (presence_probe_stage? stage) (literal_rows_relation? (source_relation src)))
		(quote table-scan)
		(if (query_block? src)
			(if (qassoc_get (gs_facts stage) (quote segment_invariant_scalar_probe) false)
				(quote query-scan)
				(if (and (equal? probe_semantics (quote truth))
					(scalar_first_probe_recset_eligible?
						stages graph stage src keys probe_work_rows carrier_work_rows requested_col allow_grouped_domain_projection planning_session))
					(quote recset)
					(if (scalar_first_probe_keytable_eligible? stage src keys probe_work_rows)
						(quote keytable)
						(quote query-scan))))
			(if (source_is_base_table? src)
				(if (qassoc_get (gs_facts stage) (quote segment_invariant_scalar_probe) false)
					(quote table-scan)
					(if (and (equal? probe_semantics (quote truth))
						(scalar_first_probe_recset_eligible_base?
							stages graph stage src keys probe_work_rows carrier_work_rows requested_col allow_grouped_domain_projection planning_session))
						(quote recset)
						(if (scalar_first_probe_keytable_eligible_base? stage src keys probe_work_rows)
							(quote keytable)
							(quote table-scan))))
				(quote unsupported))))))

(define scalar_first_probe_carrier_source (lambda (src)
	(if (query_block? src)
		(single_real_source (qb_sources src))
		src)))

(define scalar_first_probe_query_invariant? (lambda (stage requested_col)
	(and (presence_probe_stage? stage)
		(or (qassoc_get (gs_facts stage) (quote inline_query_invariant_probe) false)
			(not (nil? (query_invariant_probe_binding_for_col stage requested_col))))
		(stage_result_reusable? stage))))

(define query_invariant_scalar_first_probe_key (lambda (stage requested_col)
	(concat
		(if (presence_probe_stage? stage) "__query_presence_probe_" "__query_scalar_probe_")
		(stable_structural_hash (list (gs_id stage) requested_col) true))))

(define lower_query_invariant_scalar_first_probe_expr (lambda (stage requested_col expr)
	(list
		(physical_query_session_symbol)
		"get_or_compute_scoped"
		(physical_query_scope_symbol)
		(query_invariant_scalar_first_probe_key stage requested_col)
		(quote tx)
		(list (quote lambda) (list (quote tx)) expr))))

/* Both bounded scalar profiles bind their complete declared caller tuple
before scanning. Substitution must close every executable outer reference;
consumer admission separately proves those same values exist in its scope. */
(define scalar_probe_executable_exprs (lambda (stage)
	(list (gs_input stage) (qassoc_get (gs_facts stage) 'condition true)
		(gs_aggregates stage) (gs_keys stage))))
/* Closure belongs to the existing executable input scope, not a historical
alias directory or an expression list whose first root could be skipped. */
(define scalar_probe_input_closed? (lambda (stage)
	(empty_list? (scalar_probe_free_column_refs stage))))
/* An unclosed bounded input has no unbound preparation domain. This is a
binding requirement, independent of reuse, cardinality estimates or LIMIT. */
(define scalar_probe_requires_caller_binding? (lambda (stage)
	(and (group_stage? stage)
		(or (scalar_cardinality_probe_contract? stage)
			(scalar_first_probe_contract? stage) (first_partition_row_stage? stage))
		(not (scalar_probe_input_closed? stage)))))
(define scalar_probe_bindings_supported? (lambda (stage) (begin
	(define lookup (qassoc_get (gs_facts stage) 'lookup-keys '()))
	(define domain (qassoc_get (gs_facts stage) 'btw2025_domain '()))
	(define parameters (scoped_program_parameters (gs_id stage) lookup))
	(define index (scalar_query_probe_param_index lookup lookup parameters))
	(and (reduce domain (lambda (covered value)
		(and covered (not (nil? (find lookup (lambda (key) (expression_equal? key value)) nil)))
			(not (nil? (find (gs_domain stage) (lambda (key) (expression_equal? key value)) nil))))) true)
		/* Apply caller coordinates to the same executable scope inspected
		for unresolved reads. Stage catalogs and output declarations are
		needed for lowering, but have no role in this lexical proof. */
		(empty_list? (logical_relation_free_column_refs
			((scalar_query_probe_param_projector index) (scalar_probe_binding_relation stage))))))))
/* Stage payloads execute in their input's source namespace. Analyze them in
that same scope, alongside the input's own executable expressions. A retained
child publishes its caller dependencies through D; fact catalogs do not read SQL
columns. The inspection block is proof data and never a physical operator. */
(define scalar_probe_binding_relation (lambda (stage) (begin
	(define input (gs_input stage))
	(define input (if (query_block? input) input
		(make_query_block (source_schema input) (list input) '() true '() nil '() nil nil '() '() '())))
	(make_query_block
		(qb_schema input) (qb_sources input)
		(merge (list (qb_fields input) (list "__scalar_probe_bindings"
			(cons 'list (cdr (scalar_probe_executable_exprs stage))))))
		(qb_where input) (qb_group input) (qb_having input) (qb_order input)
		(qb_limit input) (qb_offset input) (qb_hidden input) (qb_stages input) '()))))
(define scalar_probe_free_column_refs (lambda (stage)
	(logical_relation_free_column_refs (scalar_probe_binding_relation stage))))
(define scalar_probe_bindings_complete? (lambda (stage sources) (begin
	(define lookup (qassoc_get (gs_facts stage) 'lookup-keys '()))
	/* Parameter substitution can consume every read of an ancestor while its
	logical accessing-alias provenance remains. Actual free reads are the
	authority: unknown callers must not disappear through a caller-filtered walk. */
	(and (stage_lookup_keys_resolve_in_sources? stage sources nil)
		(reduce (scalar_probe_free_column_refs stage) (lambda (covered reference) (begin
			(define source (if (nil? (nth reference 1))
				(source_for_unqualified_column sources nil (nth reference 3) (nth reference 4))
				(source_for_alias sources nil (nth reference 1) (nth reference 2))))
			(define ref (if (or (nil? source) (not (nil? (nth reference 1)))) reference
				(list 'get_column (source_alias source) false (nth reference 3) (nth reference 4))))
			(and covered (not (nil? source))
				(not (nil? (find lookup (lambda (key) (expression_equal? key ref)) nil)))
				(not (nil? (find (gs_domain stage) (lambda (key) (expression_equal? key ref)) nil)))))) true)))))
(define scalar_first_probe_supported? (lambda (stage)
	(if (scalar_first_physical_probe_stage? stage) true
		(and (scalar_first_probe_contract? stage)
			/* A query input uses the existing bounded query probe too. Its
			complete caller tuple must close the input before that lowerer
			binds the same values through its nested stage dependencies. */
			(or (source_is_base_table? (gs_input stage))
				(query_block? (gs_input stage)))
			(scalar_probe_bindings_supported? stage)))))
(define scalar_first_probe_bindings_complete? (lambda (stage sources)
	(if (scalar_first_physical_probe_stage? stage) true
		(and (scalar_first_probe_supported? stage)
			(scalar_probe_bindings_complete? stage sources)))))

(define lower_table_scalar_first_probe_expr (lambda (sources default_alias src stage value_expr keys lookup_keys order_exprs dirs offset_value partition_limit tx_expr)
	(begin
		(define condition (coalesceNil (qassoc_get (gs_facts stage) (quote condition) true) true))
		(define condition_cols (extract_columns_for_alias src condition))
		(define key_cols (merge_unique (map keys (lambda (expr) (extract_columns_for_alias src expr)))))
		(define order_cols (merge_unique (map order_exprs (lambda (expr) (extract_columns_for_alias src expr)))))
		/* Columns read by ORDER expressions are not the physical sort keys.
		Use the common computed-sort owner once per original expression, keeping
		its lexical caller bindings, SQL semantics and direction alignment. */
		(define sort_columns (map order_exprs (lambda (expr)
			(scan_order_sort_column_for_alias src expr))))
		(define value_cols (extract_columns_for_alias src value_expr))
		(define filtercols (merge_unique (list condition_cols key_cols order_cols)))
		(define mapcols (merge_unique (list value_cols)))
		(compile_scan_plan (quote scan_order)
			tx_expr
			(source_scan_table_expr src condition)
			(cons (quote list) filtercols)
			(list (quote lambda)
				(map filtercols (lambda (col) (symbol (concat (source_alias src) "." col))))
				(cons (quote and)
					(cons
						(lower_column_expr_for_alias src condition)
						(scalar_first_probe_key_terms sources default_alias src keys lookup_keys false))))
			(cons (quote list) sort_columns)
			(cons (quote list) dirs)
			0
			(coalesceNil offset_value 0)
			partition_limit
			(cons (quote list) mapcols)
			(scan_mapreduce_expr
				(map mapcols (lambda (col) (symbol (concat (source_alias src) "." col))))
				(scalar_once_reduce_first)
				(lower_column_expr_for_alias src value_expr))
			nil
			false))))

(define first_partition_probe_supported? (lambda (stage)
	(or (scalar_first_probe_supported? stage)
		(and (first_partition_row_stage? stage) (scalar_probe_bindings_supported? stage)))))

(define first_partition_row_owned_stage_ids (lambda (block stages)
	(begin
		(define sources (qb_sources block))
		(define rows (filter sources (lambda (source)
			(first_partition_row_stage? (source_stage_output_stage stages source)))))
		(define ids (map rows (lambda (source) (stage_output_relation_id (source_relation source)))))
		(if (reduce (qb_stages block) (lambda (claimed stage)
			(and claimed (or (not (first_partition_row_stage? stage)) (contains? ids (gs_id stage))))) true) true
			(neumann_fail "build_queryplan" "row partition has no retained relational source owner"))
		(if (empty_list? rows) ids
			(begin
				(define tree (query_block_join_plan block sources))
				(define ordered (join_optimizer_sources_for_order sources (join_optimizer_tree_aliases tree)))
				(map rows (lambda (source) (begin
					(define stage (source_stage_output_stage stages source))
					(define prefix (source_prefix_for_alias ordered (source_alias source)))
					(if (and (contains? (source_aliases ordered) (source_alias source))
						(first_partition_probe_supported? stage) (scalar_probe_bindings_complete? stage prefix)) true
						(neumann_fail "build_queryplan" "row partition has no complete selected caller prefix")))))
				ids)))))

(define lower_scalar_first_probe_expr (lambda (sources default_alias stage requested_col all_stages probe_work_rows probe_semantics)
	(begin
		(if (not (or (first_partition_probe_supported? stage)
			(presence_probe_stage? stage)))
			(neumann_fail "build_queryplan" "stage probe requires scalar_single first or presence stage")
			true)
		(define bind_caller (and (or (scalar_first_probe_contract? stage) (first_partition_row_stage? stage))
			(not (scalar_first_physical_probe_stage? stage))))
		(if (and bind_caller (not (if (first_partition_row_stage? stage) (scalar_probe_bindings_complete? stage sources) (scalar_first_probe_bindings_complete? stage sources))))
			(neumann_fail "build_queryplan" "scalar first probe needs its complete caller bindings") true)
		(define planning_session (planner_context_session (gs_facts stage)))
		(define caller_lookup (qassoc_get (gs_facts stage) 'lookup-keys '()))
		(define parameters (if bind_caller (scoped_program_parameters (gs_id stage) caller_lookup) '()))
		(define caller_index (if bind_caller
			(scalar_query_probe_param_index caller_lookup caller_lookup parameters) nil))
		(define bind_caller_params (if bind_caller (scalar_query_probe_param_projector caller_index) nil))
		(define probe_catalog (qassoc_get (gs_facts stage) (quote probe_catalog) '()))
		(define lowering_catalog (group_stage_lowering_catalog stage))
		/* Resolve the existing dependency catalog before replacing its lookup
		coordinates. Independently catalogued children need the same binding as
		the parent; an indexed catalog's lookup closure is not an AST operand. */
		(define raw_probe_stages (stage_catalog_with_nested
			(merge_stage_catalogs (list
				all_stages
				probe_catalog
				(if (lowering_catalog? lowering_catalog)
					(lowering_catalog_stages lowering_catalog)
					'())
				(list stage)))))
		(define probe_stages (if bind_caller
			(map raw_probe_stages (lambda (dependency)
				(bind_caller_params dependency)))
			raw_probe_stages))
		(define stage (if bind_caller
			(bind_caller_params stage) stage))
		(define src (gs_input stage))
		(define raw_keys (gs_keys stage))
		(define lookup_keys (qassoc_get (gs_facts stage) (quote lookup-keys) '()))
		(define keys (if (empty_list? lookup_keys) '() raw_keys))
		(if (not (equal? (count keys) (count lookup_keys)))
			(neumann_fail "build_queryplan" "scalar-first probe key/domain mismatch")
			true)
		(define ag (scalar_first_probe_aggregate stage requested_col))
		(if (nil? ag)
			(neumann_fail "build_queryplan" "scalar-first probe references unknown aggregate column")
			true)
		(define parts (scalar_first_probe_parts ag))
		(define value_expr (nth parts 0))
		(define order_exprs (nth parts 1))
		(define dirs (nth parts 2))
		(define offset_value (nth parts 3))
		(define partition_limit (stage_partition_limit stage))
		/* Callers with a more precise pre/post-limit estimate supply it directly.
		Older lowering paths still provide a real fallback from their visible driver
		sources instead of silently disabling every cost-based carrier with nil. */
		(define effective_probe_work_rows (if (qassoc_get (gs_facts stage) (quote fixed_lookup_domain) false)
			1
			(if (number? (planner_literal_value probe_work_rows))
				probe_work_rows
				(probe_context_row_count sources))))
		(define graph (stage_dependency_graph probe_stages))
		(define lowered_lookup_keys (map lookup_keys (lambda (key)
			(lower_column_expr_for_join sources default_alias key))))
		(define operator (scalar_first_probe_physical_operator
			probe_stages graph stage src keys effective_probe_work_rows effective_probe_work_rows requested_col probe_semantics false nil))
		(define range_selection (if (or (empty_list? (range_stage_domains stage))
			(not (range_cache_aggregate_supported? ag))) nil
			(range_group_cache_selection sources stage)))
		(define use_range (and (not (nil? range_selection))
			(equal? (car range_selection) "range_group_cache")))
		(define caller_args (if bind_caller
			(map caller_lookup (lambda (value) (lower_column_expr_for_join sources default_alias value))) nil))
		(define inherited (if (and (not use_range) (equal? operator 'query-scan)
			(not (empty_list? parameters))
			(expression_equal? lowered_lookup_keys (map parameters (lambda (param)
				(list relational_iteration_parameter param))))) parameters '()))
		(define bound_cache (or (qassoc_get (gs_facts stage) 'segment_invariant_scalar_probe false)
			(qassoc_get (gs_facts stage) 'fixed_lookup_domain false)))
		(define invariant (scalar_first_probe_query_invariant? stage requested_col))
		(define direct_reads (if (and (not (empty_list? inherited)) (not bound_cache) (not invariant))
			(scalar_probe_slot_reads caller_args) nil))
		(define lowered (if use_range
			(if (not (nil? (range_stage_base_source stage)))
				(lower_scalar_range_probe_expr sources default_alias
					(range_stage_for_base_cache stage) ag (physical_query_tx_symbol))
				(neumann_fail "build_queryplan" "range group cache requires a base-table input"))
			(match operator
				(symbol union-probe)
				(list (quote if)
					(lower_exists_union_probe_expr
						sources default_alias (union_branches src)
						(car lookup_keys) probe_stages)
					1
					nil)
				(symbol recset) (begin
					(define carrier_src (scalar_first_probe_carrier_source src))
					(define key_index (scalar_first_probe_keytable_key_index stage carrier_src keys))
					(lower_recset_scalar_first_probe_expr
						probe_stages stage requested_col
						(lower_column_expr_for_join sources default_alias
							(nth lookup_keys key_index))))
				(symbol keytable) (begin
					(define carrier_src (scalar_first_probe_carrier_source src))
					(define key_index (scalar_first_probe_keytable_key_index stage carrier_src keys))
					(lower_keytable_scalar_first_probe_expr
						probe_stages
						stage
						requested_col
						(lower_column_expr_for_join sources default_alias
							(nth lookup_keys key_index))
						partition_limit false))
				(symbol query-scan)
				(lower_scalar_first_query_probe_expr
					probe_stages
					stage
					value_expr
					keys
					lowered_lookup_keys
					(if (qassoc_get (gs_facts stage) (quote fixed_lookup_domain) false) 1 probe_work_rows)
					effective_probe_work_rows planning_session inherited direct_reads)
				(symbol table-scan)
				(if (and (presence_probe_stage? stage)
					(not (literal_rows_relation? (source_relation src))))
					/* EXISTS is a 0:1 relational fact. Its table-scan implementation can
					stop at the stage's partition limit without materializing an aggregate
					row; retain the scalar marker's historical 1/nil value contract for
					value-producing parents. */
					(list (quote if)
						(lower_driver_membership_probe_expr
							sources default_alias stage
							(if (empty_list? lookup_keys) nil (car lookup_keys)))
						1 nil)
					(lower_table_scalar_first_probe_expr
						sources default_alias src stage value_expr keys lookup_keys
						order_exprs dirs offset_value partition_limit (physical_query_tx_symbol)))
				_ (neumann_fail "build_queryplan" "scalar-first probe has no physical operator"))))
		(define memoized_lowered (if
			(and bound_cache (query_result_reusable_using_stages? probe_stages stage))
			(list
				(physical_query_session_symbol)
				"get_or_compute_scoped"
				(physical_query_scope_symbol)
				(scalar_probe_serialized_key
					(concat (query_invariant_scalar_first_probe_key stage requested_col) ":bound:") lowered_lookup_keys)
				(quote tx)
				(list (quote lambda) (list (quote tx)) lowered))
			lowered))
		(define result (if invariant
			(lower_query_invariant_scalar_first_probe_expr stage requested_col memoized_lowered)
			memoized_lowered))
		(if (and bind_caller (nil? direct_reads))
			(cons (list 'lambda parameters result) caller_args)
			result)))
)

(define range_group_cache_mutexes (newcachemap (lambda (_key) (mutex))))

(define range_group_cache_mutex (lambda (name)
	(range_group_cache_mutexes name)))

/* Named runtime boundaries keep EXPLAIN and profiles legible while the
generated recipes remain ordinary Scheme. */
(define range_group_cache (lambda (thunk) (thunk)))
(define range_cache_prepare (lambda (cache_mutex thunk) (cache_mutex thunk)))
(define range_cache_merge (lambda (thunk) (thunk)))

/* Definition installation is idempotent in storage. A statistics token must
never suppress repair of an evicted computed column or reloaded cache table. */
(define range_cache_state_init_expr (lambda (stage ag)
	(begin
		(define cache_name (range_group_cache_name stage))
		(list (quote !begin)
			(range_cache_create_columns_expr stage cache_name)
			(build_range_group_state_column stage cache_name aggregate_count_descriptor)
			(build_range_group_state_column stage cache_name ag)))))

(define range_stage_base_source (lambda (stage)
	(begin
		(define input (gs_input stage))
		(if (source_is_base_table? input)
			input
			(if (and (query_block? input)
				(and (single_source? (qb_sources input))
					(source_is_base_table? (car (qb_sources input)))))
				(car (qb_sources input))
				nil)))))

(define range_stage_raw_condition (lambda (stage)
	(begin
		(define input (gs_input stage))
		(define stage_condition (coalesceNil
			(qassoc_get (gs_facts stage) (quote condition) true) true))
		(if (query_block? input)
			(combine_where_terms (list
				stage_condition
				(coalesceNil (qb_where input) true)
				(if (single_source? (qb_sources input))
					(coalesceNil (source_join_expr (car (qb_sources input))) true)
					true)) true)
			stage_condition))))

(define range_stage_domains (lambda (stage)
	(qassoc_get (gs_facts stage) (quote range-domains) '())))

(define range_stage_invariant_condition (lambda (stage)
	(qassoc_get (gs_facts stage) (quote range-invariant-condition) true)))

(define range_stage_point_keys (lambda (stage)
	(qassoc_get (gs_facts stage) (quote range-point-keys) (gs_keys stage))))

(define range_stage_point_domain (lambda (stage)
	(qassoc_get (gs_facts stage) (quote range-point-domain) (gs_domain stage))))

(define range_stage_lookup_keys (lambda (stage)
	(qassoc_get (gs_facts stage) (quote range-lookup-keys)
		(qassoc_get (gs_facts stage) (quote lookup-keys) '()))))

(define range_stage_for_base_cache (lambda (stage)
	(begin
		(define src (range_stage_base_source stage))
		(define facts (qassoc_set
			(qassoc_set
				(qassoc_set
					(qassoc_set (gs_facts stage) (quote condition)
						(range_stage_raw_condition stage))
					(quote lookup-keys) (range_stage_lookup_keys stage))
				(quote range-domains) (range_stage_domains stage))
			(quote range-invariant-condition) (range_stage_invariant_condition stage)))
		(define facts (qassoc_set_without facts (quote cache_identity_index)
			(qassoc_get facts (quote cache_identity_index) (lambda () '())) (quote group_cache)))
		(make_group_stage
			(gs_id stage) src (range_stage_point_domain stage) (range_stage_point_keys stage)
			(gs_aggregates stage) (gs_having stage) (gs_output stage)
			(gs_order stage) (gs_limit stage) (gs_offset stage) facts))))

(define range_domain_inner (lambda (domain) (nth domain 1)))
(define range_domain_from (lambda (domain) (nth domain 2)))
(define range_domain_from_kind (lambda (domain) (nth domain 3)))
(define range_domain_to (lambda (domain) (nth domain 4)))
(define range_domain_to_kind (lambda (domain) (nth domain 5)))

(define range_domain_unbounded_from? (lambda (domain)
	(equal? (range_domain_from_kind domain) -1)))

(define range_domain_unbounded_to? (lambda (domain)
	(equal? (range_domain_to_kind domain) 2)))

(define range_cache_axis_prefix (lambda (axis)
	(if (equal? axis 0) "range" (concat "range_" axis))))

(define range_cache_axis_boundary_names (lambda (axis)
	(begin
		(define prefix (range_cache_axis_prefix axis))
		(list (concat prefix "_from_kind") (concat prefix "_from")
			(concat prefix "_to_kind") (concat prefix "_to")))))

(define range_cache_boundary_names (lambda (domains)
	(merge (map (produceN (count domains)) range_cache_axis_boundary_names))))

(define range_group_cache_name (lambda (stage)
	/* A range partition has boundary columns and different row semantics from
	the stage's ordinary group keytable. Never let the two physical operators
	reuse one relation merely because they originate from the same logical stage. */
	(concat (group_stage_cache_relation stage) ":range-v1")))

(define range_group_state_col_name (lambda (stage ag)
	(concat "agg_range_state_" (stable_structural_hash (list
		"canonical-range-group-state-v1"
		(group_stage_aggregate_column stage ag)) true))))

(define range_cache_aggregate_supported? (lambda (ag)
	(begin
		(define parts (scalar_order_aggregate_parts ag))
		(or (nil? parts) (equal? (nth parts 3) 0)))))

(define range_stage_has_cacheable_aggregate? (lambda (stage)
	(reduce (gs_aggregates stage) (lambda (supported ag)
		(and supported (range_cache_aggregate_supported? ag))) true)))

/* Session values that occur in an aggregate or invariant may still be shared
across requests when the logical range stage made them explicit point keys.
The generated state column then receives the binding as an argument instead of
capturing the session that happened to populate the cache first. */
(define range_stage_session_dependencies_covered? (lambda (stage)
	(begin
		(define dependencies (query_expr_session_reads
			(list (gs_aggregates stage) (range_stage_invariant_condition stage))))
		(define point_domain (range_stage_point_domain stage))
		(reduce dependencies (lambda (covered dependency)
			(and covered (contains? point_domain dependency))) true))))

/* A parameter-only UNION supplies one input per branch, just like
parameter-rows. DISTINCT can reduce this work, so use the branch count
only for costing. Its invocation-local table has no published statistics. */
(define range_union_driver_work (lambda (sources)
	(if (single_source? sources)
		(begin
			(define relation (source_relation (car sources)))
			(if (and (union_block? relation) (parameter_row_union? relation))
				(count (union_branches relation)) nil))
		nil)))

/* Compare one direct correlated scan per driver row with one partitioning scan
plus cheap cell probes. Unknown cardinalities deliberately retain the direct
plan; calibration overrides use the same stable decision id as other physical
choices. */
(define range_group_cache_selection (lambda (sources stage)
	(begin
		(define base_stage (range_stage_for_base_cache stage))
		/* Cached cell state is shared across sessions. Session reads are safe only
		when the logical stage exposed them as point keys; the state column then
		receives the binding explicitly instead of capturing its first caller. */
		(define reusable (and
			/* A maintained range cell's recipe reads its public source without
			retaining a caller transaction. Invocation/private input stages use
			the existing direct bounded producer under that actual caller. */
			(not (invocation_group_stage? nil stage))
			(stage_result_reusable? stage)
			(range_stage_session_dependencies_covered? base_stage)))
		(define input_rows (planner_source_row_count (gs_input base_stage)))
		(define driver_rows (coalesceNil (qassoc_get (gs_facts stage) 'range-driver-work nil)
			(range_union_driver_work sources) (probe_context_row_count sources)))
		(define axes (count (range_stage_domains base_stage)))
		(define known (and (number? input_rows) (number? driver_rows)))
		(define cache_supported (range_stage_has_cacheable_aggregate? stage))
		(define direct_cost (planner_cost
			(if known (* driver_rows planner_membership_scan_invocation_ns) 0)
			(if known (* driver_rows input_rows planner_membership_scan_row_ns) 0)
			0 0 0 0 0 0 (if known (* driver_rows input_rows) 0) 0.5))
		(define cache_cost (planner_cost
			(if known planner_membership_scan_invocation_ns 0)
			(if known (* input_rows planner_membership_scan_row_ns) 0)
			(if known (* driver_rows (max 1 axes) planner_membership_map_column_row_ns) 0)
			0 0 0 0 0 (if known (+ input_rows (* driver_rows (max 1 axes))) 0) 0.5))
		(define reusable_cache (and cache_supported reusable))
		(define normal (if (and reusable_cache
			(and known (planner_cost_better? cache_cost direct_cost)))
			"range_group_cache" "direct_range_aggregate"))
		(define planning_session (qassoc_get (gs_facts stage) (quote physical_planning_session) nil))
		(define decision_id (concat "range_group_cache:" (gs_id stage)))
		(define chosen (if reusable_cache
			(planner_physical_choice decision_id normal
				'("direct_range_aggregate" "range_group_cache") planning_session)
			"direct_range_aggregate"))
		(list chosen normal decision_id direct_cost cache_cost input_rows driver_rows axes planning_session))))

(define range_cache_bound_equal_expr (lambda (left right)
	(list (quote if) (list (quote nil?) right)
		(list (quote nil?) left)
		(list (quote equal??) left right))))

(define range_cache_cut_equal_expr (lambda (left_kind left_value right_kind right_value)
	(list (quote and) (list (quote equal?) left_kind right_kind)
		(list (quote if)
			(list (quote or) (list (quote equal?) left_kind -1)
				(list (quote equal?) left_kind 2))
			true
			(range_cache_bound_equal_expr left_value right_value)))))

(define range_cache_cut_less_expr (lambda (left_kind left_value right_kind right_value)
	(list (quote if) (list (quote equal?) left_kind -1)
		(list (quote not) (list (quote equal?) right_kind -1))
		(list (quote if) (list (quote equal?) right_kind 2)
			(list (quote not) (list (quote equal?) left_kind 2))
			(list (quote if) (list (quote equal?) left_kind 2)
				false
				(list (quote or) (list (quote <) left_value right_value)
					(list (quote and) (list (quote equal??) left_value right_value)
						(list (quote <) left_kind right_kind))))))))

(define range_cache_cut_leq_expr (lambda (left_kind left_value right_kind right_value)
	(list (quote or)
		(range_cache_cut_equal_expr left_kind left_value right_kind right_value)
		(range_cache_cut_less_expr left_kind left_value right_kind right_value))))

(define range_cache_value_inside_expr (lambda (value from_kind from_value to_kind to_value)
	(list (quote and)
		(list (quote if) (list (quote equal?) from_kind -1) true
			(list (quote if) (list (quote equal?) from_kind 0)
				(list (quote <=) from_value value)
				(list (quote <) from_value value)))
		(list (quote if) (list (quote equal?) to_kind 2) true
			(list (quote if) (list (quote equal?) to_kind 0)
				(list (quote <) value to_value)
				(list (quote <=) value to_value))))))

(define range_cache_point_terms (lambda (key_symbols point_values equality)
	(if (empty_list? key_symbols)
		'()
		(map (produceN (count key_symbols)) (lambda (i)
			/* The point belongs to the enclosing invocation, not this filter's
			row. Make that lexical ownership explicit for scan-bound compilation
			and for a caller binding with the same spelling as a cache key. */
			(begin
				(define value (nth point_values i))
				/* For a fixed tuple slot only the tuple needs a lexical
				binding. Keep the projection in the filter so nested
				callbacks capture that binding directly. */
				(define point (match value
					((symbol nth) tuple slot)
					(if (and (symbol? tuple) (number? slot)
						(not (contains? key_symbols (quote nth))))
						(list (quote nth) (list (quote outer) 1 tuple) slot)
						(list (quote outer) 1 value))
					_ (list (quote outer) 1 value)))
				(list (quote if) (list (quote nil?) point)
					(list (quote nil?) (nth key_symbols i))
					(list equality (nth key_symbols i) point))))))))

(define range_cache_create_columns_expr (lambda (stage cache_name)
	(begin
		(define src (gs_input stage))
		(define key_names (group_key_cols (gs_keys stage)))
		(define domains (range_stage_domains stage))
		(define key_columns (map (zip key_names (gs_keys stage)) (lambda (binding)
			(list (quote list) "column" (car binding) "any" (quoted_runtime_list '())
				(list (quote list) "collate"
					(physical_column_collation_expr src (cadr binding)))))))
		(define range_columns (merge (map (produceN (count domains)) (lambda (axis)
			(begin
				(define names (range_cache_axis_boundary_names axis))
				(define collation (list (quote list) "collate"
					(physical_column_collation_expr src
						(range_domain_inner (nth domains axis)))))
				(list
					(list (quote list) "column" (nth names 0) "int"
						(quoted_runtime_list '()) (quoted_runtime_list '()))
					(list (quote list) "column" (nth names 1) "any"
						(quoted_runtime_list '()) collation)
					(list (quote list) "column" (nth names 2) "int"
						(quoted_runtime_list '()) (quoted_runtime_list '()))
					(list (quote list) "column" (nth names 3) "any"
						(quoted_runtime_list '()) collation)))))))
		(define all_names (merge (list key_names (range_cache_boundary_names domains))))
		(list (quote group_cache_create)
			(source_schema src)
			cache_name
			(cons (quote list) (cons
				(cons (quote list) (cons "unique" (cons "group" (list (cons (quote list) all_names)))))
				(merge (list key_columns range_columns))))
			(quoted_runtime_list '("engine" "cache" "runtime_only" true))
			true
			(quote tx)))))

(define range_cache_runtime_aggregate (lambda (ag)
	(query_group_aggregate_descriptor ag)))

(define range_cache_finalize_state_expr (lambda (ag state)
	(begin
		(define parts (scalar_order_aggregate_parts ag))
		(define value (if (nil? parts)
			state
			(list (quote if) (list (quote nil?) state) nil
				(list (quote nth) state (count (nth parts 1))))))
		(aggregate_finalize_expr ag value))))

/* Caller-only point coordinates are parameters of a cached range state,
not columns of its inner source. Bind them to the native partition row and
never capture the caller that installed the computed column. */
(define range_point_parameter? (lambda (src expr)
	(or (query_session_read? expr)
		(not (stage_lookup_expr_resolves_in_sources?
			(list src) (source_alias src) expr)))))

(define replace_range_point_parameters (lambda (stage key_names expr)
	(begin
		(define keys (gs_keys stage))
		(define idx (group_key_expr_index keys expr))
		(if (and (not (nil? idx))
			(range_point_parameter? (gs_input stage) (nth keys idx)))
			(list (quote outer) 1 (symbol (nth key_names idx)))
			(if (and (list? expr) (not (empty_list? expr)))
				(cons (car expr) (map (cdr expr) (lambda (item)
					(replace_range_point_parameters stage key_names item))))
				expr)))))

(define build_range_group_state_column (lambda (stage cache_name ag)
	(begin
		(define src (gs_input stage))
		(define schema (source_schema src))
		(define key_names (group_key_cols (gs_keys stage)))
		(define domains (range_stage_domains stage))
		(define range_exprs (map domains range_domain_inner))
		(define boundary_names (range_cache_boundary_names domains))
		(define boundary_symbols (map boundary_names symbol))
		(define invariant_condition (replace_range_point_parameters stage
			key_names (range_stage_invariant_condition stage)))
		(define key_cols (merge_unique (map (gs_keys stage) (lambda (expr)
			(extract_columns_for_alias src expr)))))
		(define condition_cols (extract_columns_for_alias src invariant_condition))
		(define range_cols (merge_unique (map range_exprs (lambda (expr)
			(extract_columns_for_alias src expr)))))
		(define filtercols (merge_unique (list key_cols condition_cols range_cols)))
		(define runtime_ag (range_cache_runtime_aggregate ag))
		(define agg_expr (replace_range_point_parameters stage
			key_names (nth runtime_ag 0)))
		(define valuecols (extract_columns_for_alias src agg_expr))
		(define key_terms (if (empty_list? key_names)
			'()
			(map (filter (produceN (count key_names)) (lambda (i)
				(not (range_point_parameter? src (nth (gs_keys stage) i)))))
				(lambda (i)
					(list (quote equal??)
						(lower_column_expr_for_alias src (nth (gs_keys stage) i))
						(list (quote outer) 1 (symbol (nth key_names i))))))))
		(define range_terms (map (produceN (count domains)) (lambda (axis)
			(begin
				(define offset (* axis 4))
				(range_cache_value_inside_expr
					(lower_column_expr_for_alias src (nth range_exprs axis))
					(nth boundary_symbols offset)
					(nth boundary_symbols (+ offset 1))
					(nth boundary_symbols (+ offset 2))
					(nth boundary_symbols (+ offset 3)))))))
		(define state_expr (compile_scan_plan (quote scan)
			nil
			(source_table_expr src)
			(cons (quote list) filtercols)
			(list (quote lambda)
				(map filtercols (lambda (col) (symbol (concat (source_alias src) "." col))))
				(combine_where_terms (merge (list
					(list (lower_column_expr_for_alias src invariant_condition))
					key_terms range_terms)) true))
			(cons (quote list) valuecols)
			(scan_mapreduce_expr
				(map valuecols (lambda (col) (symbol (concat (source_alias src) "." col))))
				(nth runtime_ag 1)
				(aggregate_map_value_expr runtime_ag
					(lower_column_expr_for_alias src agg_expr)))
			(nth runtime_ag 2)
			(aggregate_shard_combine runtime_ag)
			false))
		(list (quote createcolumn)
			(list (quote table) schema false cache_name false (quote tx))
			(range_group_state_col_name stage ag)
			"any"
			(quoted_runtime_list '())
			(quoted_runtime_list '("temp" true "runtime_only" true))
			(cons (quote list) (merge (list key_names boundary_names)))
			(list (quote lambda)
				(merge (list (map key_names symbol) boundary_symbols))
				state_expr)))))

(define range_cache_insert_expr (lambda (schema cache_name columns row tx_expr)
	(list (quote insert)
		(list (quote table) schema false cache_name false (quote tx))
		(cons (quote list) columns)
		(list (quote list) (cons (quote list) row))
		(quoted_runtime_list '())
		(list (quote lambda) '() true)
		true nil tx_expr)))

(define range_cache_boundary_equal_terms (lambda (boundary_symbols boundary_values)
	(merge (map (produceN (/ (count boundary_symbols) 4)) (lambda (axis)
		(begin
			(define offset (* axis 4))
			(list
				(range_cache_cut_equal_expr
					(nth boundary_symbols offset) (nth boundary_symbols (+ offset 1))
					(nth boundary_values offset) (nth boundary_values (+ offset 1)))
				(range_cache_cut_equal_expr
					(nth boundary_symbols (+ offset 2)) (nth boundary_symbols (+ offset 3))
					(nth boundary_values (+ offset 2)) (nth boundary_values (+ offset 3))))))))))

(define range_cache_delete_cell_expr (lambda (schema cache_name key_names point_values
	boundary_names boundary_values tx_expr equality)
	(begin
		(define columns (merge (list key_names boundary_names)))
		(define params (map columns symbol))
		(define key_symbols (map key_names symbol))
		(define boundary_symbols (map boundary_names symbol))
		(compile_scan_plan (quote scan)
			tx_expr
			(list (quote table) schema false cache_name false (quote tx))
			(cons (quote list) columns)
			(list (quote lambda) params
				(combine_where_terms (merge (list
					(range_cache_point_terms key_symbols point_values equality)
					(range_cache_boundary_equal_terms boundary_symbols boundary_values))) true))
			(quoted_runtime_list (list "$update"))
			(list (quote lambda) (list (quote __deleted) (symbol "$update"))
				(list (quote +) (quote __deleted)
					(list (quote if) (list (symbol "$update")) 1 0)))
			0 (quote +) false))))

(define range_cache_find_cells_expr (lambda (schema cache_name key_names point_values
	boundary_names axis marker_kind marker tx_expr equality)
	(begin
		(define columns (merge (list key_names boundary_names)))
		(define params (map columns symbol))
		(define key_symbols (map key_names symbol))
		(define boundary_symbols (map boundary_names symbol))
		(define offset (* axis 4))
		(define from_kind_symbol (nth boundary_symbols offset))
		(define from_symbol (nth boundary_symbols (+ offset 1)))
		(define to_kind_symbol (nth boundary_symbols (+ offset 2)))
		(define to_symbol (nth boundary_symbols (+ offset 3)))
		(compile_scan_plan (quote scan)
			tx_expr
			(list (quote table) schema false cache_name false (quote tx))
			(cons (quote list) columns)
			(list (quote lambda) params
				(combine_where_terms (merge (list
					(range_cache_point_terms key_symbols point_values equality)
					(list
						(range_cache_cut_less_expr from_kind_symbol from_symbol marker_kind marker)
						(range_cache_cut_less_expr marker_kind marker to_kind_symbol to_symbol)))) true))
			(cons (quote list) boundary_names)
			(list (quote lambda)
				(cons (quote __cells) boundary_symbols)
				(list (quote cons) (cons (quote list) boundary_symbols) (quote __cells)))
			(quoted_runtime_list '())
			(list (quote lambda) (list (quote old) (quote new))
				(list (quote merge) (list (quote list) (quote old) (quote new))))
			false))))

(define range_cache_domain_exists_expr (lambda (schema cache_name key_names point_values tx_expr equality)
	(compile_scan_plan (quote scan_exists)
		tx_expr
		(list (quote table) schema false cache_name false (quote tx))
		(cons (quote list) key_names)
		(list (quote lambda) (map key_names symbol)
			(combine_where_terms
				(range_cache_point_terms (map key_names symbol) point_values equality)
				true)))))

/* Only COUNT(*) over the complete carrier input certifies an empty cell.
The count is an ordinary computed aggregate: its existing source triggers keep
this proof valid across INSERT/UPDATE/DELETE, rebuilds and repartitioning.
Never substitute a nullable/filtered count, a zero sum or a row estimate here. */
(define range_cache_cell_nonempty_expr (lambda (schema cache_name key_names point_values
	boundary_names boundary_values tx_expr equality occupancy)
	(if (nil? occupancy) true
		(begin
			/* Locate the cell by its immutable partition and cut coordinates.
			Its computed COUNT is a value of that cell, not a global index key:
			indexing it would repair every partition whenever a new cell is added. */
			(define columns (merge (list key_names boundary_names)))
			(define any_value (list (quote lambda) (list (quote left) (quote right))
				(list (quote or) (quote left) (quote right))))
			(compile_scan_plan (quote scan) tx_expr
				(list (quote table) schema false cache_name false (quote tx))
				(cons (quote list) columns)
				(list (quote lambda) (map columns symbol)
					(combine_where_terms (merge (list
						(range_cache_point_terms (map key_names symbol) point_values equality)
						(range_cache_boundary_equal_terms (map boundary_names symbol) boundary_values))) true))
				(quoted_runtime_list (list occupancy))
				(list (quote lambda) (list (quote found) (quote count))
					(list (quote or) (quote found) (list (quote >) (quote count) 0)))
				false any_value false)))))

/* Coalescing proven-empty neighbors has zero repair cost: every aggregate
has its neutral state over their union. Keep all other axes identical and
compare the complete cuts (value AND inclusive/exclusive kind). The row recipes
remain installed; no table, aggregate definition or dependency trigger is lost. */

(define range_cache_coalesce_empty_cells (lambda (cells axis less merge_cells)
	(begin
		(define offset (* axis 4))
		(define groups (reduce cells (lambda (groups cell)
			(begin
				(define other_axes (filter (produceN (count cell)) (lambda (i)
					(or (< i offset) (>= i (+ offset 4))))))
				(define key (map other_axes (lambda (i) (nth cell i))))
				(set_assoc groups key (cons cell (coalesceNil (get_assoc groups key) '()))))) '()))
		(reduce_assoc groups (lambda (merged key rows)
			(cadr (reduce (sort rows less) (lambda (state right)
				(begin
					(define left (car state))
					(if (and (not (nil? left))
						(and (equal? (nth left (+ offset 2)) (nth right offset))
							(equal?? (nth left (+ offset 3)) (nth right (+ offset 1)))))
						(list (merge_cells left right) (+ (cadr state) 1))
						(list right (cadr state))))) (list nil merged)))) 0))))

/* Each axis sees the cells left by the preceding merges. The scan and
mutation callbacks capture one point and transaction for the whole pass. */
(define range_cache_coalesce_empty_axes (lambda (axes read_cells less delete_cell insert_cell)
	(reduce (produceN axes) (lambda (total axis)
		(begin
			(define offset (* axis 4))
			(+ total (range_cache_coalesce_empty_cells (read_cells) axis
				(lambda (left right) (less offset left right))
				(lambda (left right)
					(begin
						(define merged (mapIndex left (lambda (i value)
							(if (or (equal? i (+ offset 2)) (equal? i (+ offset 3))) (nth right i) value))))
						(delete_cell left)
						(delete_cell right)
						(insert_cell merged)
						merged)))))) 0)))

(define range_cache_coalesce_empty_expr (lambda (schema cache_name key_names point_values
	boundary_names tx_expr equality occupancy)
	(if (nil? occupancy) 0
		(begin
			(define columns (merge (list key_names boundary_names (list occupancy))))
			(define boundary_symbols (map boundary_names symbol))
			(define bounds (mapIndex boundary_names (lambda (i _) (list (quote nth) (quote __cell) i))))
			(define offset (quote __axis_offset))
			(define value_offset (list (quote +) offset 1))
			(define cells (compile_scan_plan (quote scan) tx_expr
				(list (quote table) schema false cache_name false (quote tx))
				(cons (quote list) columns)
				(list (quote lambda) (map columns symbol)
					(combine_where_terms (merge (list
						(range_cache_point_terms (map key_names symbol) point_values equality)
						(list (list (quote equal?) (symbol occupancy) 0)))) true))
				(cons (quote list) boundary_names)
				(list (quote lambda) (cons (quote __cells) boundary_symbols)
					(list (quote cons) (cons (quote list) boundary_symbols) (quote __cells)))
				(quoted_runtime_list '())
				(list (quote lambda) (list (quote old) (quote new))
					(list (quote merge) (list (quote list) (quote old) (quote new)))) false))
			(list (quote range_cache_coalesce_empty_axes) (/ (count boundary_names) 4)
				(list (quote lambda) '() cells)
				(list (quote lambda) (list offset (quote __left) (quote __right))
					(range_cache_cut_less_expr
						(list (quote nth) (quote __left) offset) (list (quote nth) (quote __left) value_offset)
						(list (quote nth) (quote __right) offset) (list (quote nth) (quote __right) value_offset)))
				(list (quote lambda) (list (quote __cell))
					(range_cache_delete_cell_expr schema cache_name key_names point_values
						boundary_names bounds tx_expr equality))
				(list (quote lambda) (list (quote __cell))
					(range_cache_insert_expr schema cache_name (merge (list key_names boundary_names))
						(merge (list point_values bounds)) tx_expr)))))))

(define range_cache_split_expr (lambda (schema cache_name key_names point_values
	boundary_names axis marker_kind marker tx_expr equality occupancy)
	(begin
		(define columns (merge (list key_names boundary_names)))
		(define boundary_count (count boundary_names))
		(define offset (* axis 4))
		(define cells (symbol "__range_cells"))
		(define cell (symbol "__range_cell"))
		(define old_values (map (produceN boundary_count) (lambda (i)
			(list (quote nth) cell i))))
		(define left_values (map (produceN boundary_count) (lambda (i)
			(if (equal? i (+ offset 2)) marker_kind
				(if (equal? i (+ offset 3)) marker (nth old_values i))))))
		(define right_values (map (produceN boundary_count) (lambda (i)
			(if (equal? i offset) marker_kind
				(if (equal? i (+ offset 1)) marker (nth old_values i))))))
		(list
			(list (quote lambda) (list cells)
				(list (quote reduce) cells
					(list (quote lambda) (list (quote __split_count) cell)
						(list (quote if)
							(range_cache_cell_nonempty_expr schema cache_name key_names point_values
								boundary_names old_values tx_expr equality occupancy)
							(list (quote !begin)
								(range_cache_delete_cell_expr schema cache_name key_names point_values
									boundary_names old_values tx_expr equality)
								(range_cache_insert_expr schema cache_name columns
									(merge (list point_values left_values)) tx_expr)
								(range_cache_insert_expr schema cache_name columns
									(merge (list point_values right_values)) tx_expr)
								(list (quote +) (quote __split_count) 1))
							(quote __split_count)))
					0))
			(range_cache_find_cells_expr schema cache_name key_names point_values
				boundary_names axis marker_kind marker tx_expr equality)))))

(define range_cache_flatten_bounds (lambda (bounds)
	(merge (map bounds (lambda (bound) bound)))))

(define range_cache_split_join_apply (lambda (find_fn split_fn)
	(if (nil? find_fn)
		(range_cache_split_join_apply find_fn split_fn)
		(reduce
			(extract_assoc (find_fn) (lambda (cell markers) (list cell markers)))
			split_fn true))))

(define range_cache_sort_markers (lambda (markers)
	(if (empty_list? markers)
		(range_cache_sort_markers markers)
		(sort markers (lambda (left right) (< left right))))))

(define range_cache_join_split_expr (lambda (schema cache_name outer_src
	key_names outer_key_cols boundary_names axis marker_kind marker_col
	valid_cols valid_expr tx_expr occupancy)
	(begin
		(define boundary_count (count boundary_names))
		(define key_count (count key_names))
		(define offset (* axis 4))
		(define marker_symbol (symbol "__range_marker"))
		(define cache_boundary_symbols (map (produceN boundary_count) (lambda (i)
			(symbol (concat "__range_boundary_" i)))))
		(define axis_symbols (list
			(nth cache_boundary_symbols offset)
			(nth cache_boundary_symbols (+ offset 1))
			(nth cache_boundary_symbols (+ offset 2))
			(nth cache_boundary_symbols (+ offset 3))))
		(define joins (list (map (zip outer_key_cols key_names) (lambda (binding)
			(list 0 (car binding) (cadr binding))))))
		(define residual_refs (cons (list 0 marker_col)
			(map (produceN 4) (lambda (i)
				(list 1 (nth boundary_names (+ offset i)))))))
		(define residual_params (cons marker_symbol axis_symbols))
		(define cache_point_symbols (map key_names (lambda (name)
			(symbol (concat "__range_point_" name)))))
		(define map_refs (merge (list
			(map key_names (lambda (name) (list 1 name)))
			(list (list 0 marker_col))
			(map boundary_names (lambda (name) (list 1 name))))))
		(define map_params (merge (list cache_point_symbols
			(list marker_symbol) cache_boundary_symbols)))
		(define cell_key_expr (cons (quote list)
			(merge (list cache_point_symbols cache_boundary_symbols))))
		(define old_values (map (produceN boundary_count) (lambda (i)
			(list (quote nth) (quote __range_cell) (+ key_count i)))))
		(define point_values (map (produceN key_count) (lambda (i)
			(list (quote nth) (quote __range_cell) i))))
		(define current_values (map (produceN boundary_count) (lambda (i)
			(if (equal? i offset) (list (quote car) (quote __current_cut))
				(if (equal? i (+ offset 1)) (list (quote cadr) (quote __current_cut))
					(nth old_values i))))))
		(define left_values (map (produceN boundary_count) (lambda (i)
			(if (equal? i (+ offset 2)) marker_kind
				(if (equal? i (+ offset 3)) (quote __range_marker_value)
					(nth current_values i))))))
		(define right_values (map (produceN boundary_count) (lambda (i)
			(if (equal? i offset) marker_kind
				(if (equal? i (+ offset 1)) (quote __range_marker_value)
					(nth old_values i))))))
		(define scan_expr (compile_scan_plan (quote scan_join_order)
			tx_expr
			(list (quote list) (source_table_expr outer_src)
				(list (quote table) schema false cache_name false (quote tx)))
			(quoted_runtime_list (list valid_cols '()))
			(list (quote list)
				(list (quote lambda) (map valid_cols (lambda (col)
					(symbol (concat (source_alias outer_src) "." col)))) valid_expr)
				(list (quote lambda) '() true))
			(quoted_runtime_list joins)
			(quoted_runtime_list residual_refs)
			(list (quote lambda) residual_params
				(list (quote and) (list (quote not) (list (quote nil?) marker_symbol))
					(list (quote and)
						(range_cache_cut_less_expr (nth axis_symbols 0) (nth axis_symbols 1)
							marker_kind marker_symbol)
						(range_cache_cut_less_expr marker_kind marker_symbol
							(nth axis_symbols 2) (nth axis_symbols 3)))))
			(quoted_runtime_list '()) (quoted_runtime_list '())
			0 0 -1
			(quoted_runtime_list map_refs)
			(list (quote lambda) (cons (quote __range_hits) map_params)
				(list (quote set_assoc) (quote __range_hits)
					cell_key_expr
					(list (quote append_unique)
						(list (quote coalesceNil)
							(list (quote get_assoc) (quote __range_hits) cell_key_expr)
							(quoted_runtime_list '()))
						marker_symbol)))
			(quoted_runtime_list '()) nil false (quoted_runtime_list '()) true))
		(list (quote range_cache_split_join_apply)
			(list (quote lambda) '() scan_expr)
			(list (quote lambda) (list (quote __complete) (quote __range_hit))
				(list
					(list (quote lambda) (list (quote __range_cell))
						(list (quote and)
							(list (quote nth)
								(list (quote reduce)
									(list (quote range_cache_sort_markers) (list (quote cadr) (quote __range_hit)))
									(list (quote lambda) (list (quote __current_cut) (quote __range_marker_value))
										(list (quote if)
											(range_cache_cell_nonempty_expr schema cache_name key_names point_values
												boundary_names current_values tx_expr (quote equal??) occupancy)
											(list (quote !begin)
												(range_cache_delete_cell_expr schema cache_name key_names point_values
													boundary_names current_values tx_expr (quote equal??))
												(range_cache_insert_expr schema cache_name (merge (list key_names boundary_names))
													(merge (list point_values left_values)) tx_expr)
												(range_cache_insert_expr schema cache_name (merge (list key_names boundary_names))
													(merge (list point_values right_values)) tx_expr)
												(list (quote list) marker_kind (quote __range_marker_value)
													(list (quote nth) (quote __current_cut) 2)))
											(list (quote list) (list (quote car) (quote __current_cut))
												(list (quote cadr) (quote __current_cut)) false)))
									(list (quote list) (nth old_values offset) (nth old_values (+ offset 1)) true)) 2)
							(quote __complete)))
					(list (quote car) (quote __range_hit))))))))

(define group_cache_prepare_ranges_expr (lambda (schema cache_name key_names point_values domains bounds tx_expr equality read_cells occupancy sources coalesce_empty)
	(begin
		(define boundary_names (range_cache_boundary_names domains))
		(define columns (merge (list key_names boundary_names)))
		(define flat_bounds (range_cache_flatten_bounds bounds))
		(define universal_bounds (merge (map domains (lambda (_domain)
			(list -1 nil 2 nil)))))
		(define split_exprs (map (produceN (count bounds)) (lambda (axis)
			(begin
				(define bound (nth bounds axis))
				(list (quote !begin)
					(list (quote if) (list (quote equal?) (nth bound 0) -1) true
						(range_cache_split_expr schema cache_name key_names point_values
							boundary_names axis (nth bound 0) (nth bound 1) tx_expr equality occupancy))
					(list (quote if) (list (quote equal?) (nth bound 2) 2) true
						(range_cache_split_expr schema cache_name key_names point_values
							boundary_names axis (nth bound 2) (nth bound 3) tx_expr equality occupancy)))))))
		(define preparation_key (list (quote serialize)
			(cons (quote list) (merge (list point_values flat_bounds)))))
		(list (quote range_cache_prepare)
			(list (quote range_group_cache_mutex) cache_name)
			(list (quote lambda) '()
				(list (quote !begin)
					(list (quote prepare_cache) (list (quote table) schema false cache_name false (quote tx))
						preparation_key sources (quoted_runtime_list '())
						(list (quote lambda) (list (quote __previous))
							(cons (quote !begin) (merge (list
								(list (list (quote if)
									(range_cache_domain_exists_expr schema cache_name key_names point_values tx_expr equality)
									true
									(range_cache_insert_expr schema cache_name columns
										(merge (list point_values universal_bounds)) tx_expr)))
								(list (if coalesce_empty
									(range_cache_coalesce_empty_expr schema cache_name key_names point_values
										boundary_names tx_expr equality occupancy) true))
								split_exprs (list true))))))
					read_cells))))))

/* Eager preparation owns coalescing; scalar probes only refine missing cuts.
Repeated probes must not repeatedly scan/coalesce the same point domain. */
(define range_cache_prepare_expr (lambda (stage cache_name point_values bounds tx_expr coalesce_empty)
	(group_cache_prepare_ranges_expr (source_schema (gs_input stage)) cache_name
		(group_key_cols (gs_keys stage)) point_values (range_stage_domains stage) bounds tx_expr (quote equal??) true
		(range_group_state_col_name stage aggregate_count_descriptor)
		(list (quote list) (source_table_expr (gs_input stage))) coalesce_empty)))

/* Prepare the driving boundaries before installing result aggregates. The
shared COUNT(*) occupancy witness is installed first so empty cells need no
split. Later probes read stable disjoint cells; an empty coarse cell crossing
a requested boundary contributes the neutral state. Source DML invalidates
preparation reuse, ensuring newly occupied cells are refined before reading. */
(define lower_range_cache_prepare_all_expr (lambda (sources default_alias stage tx_expr)
	(begin
		(define base_stage (range_stage_for_base_cache stage))
		(define outer_sources (filter sources source_is_base_table?))
		(if (not (single_source? outer_sources))
			(neumann_fail "build_queryplan" "range cache preparation requires one relational driver")
			true)
		(define outer_src (car outer_sources))
		(define domains (range_stage_domains base_stage))
		(define lookup_keys (qassoc_get (gs_facts base_stage) (quote lookup-keys) '()))
		(define value_exprs (merge (list lookup_keys (merge (map domains (lambda (domain)
			(merge (list
				(if (range_domain_unbounded_from? domain) '()
					(list (range_domain_from domain)))
				(if (range_domain_unbounded_to? domain) '()
					(list (range_domain_to domain)))))))))))
		(define value_cols (merge_unique (map value_exprs (lambda (expr)
			(extract_columns_for_alias outer_src expr)))))
		(define value_params (map value_cols (lambda (col)
			(symbol (concat (source_alias outer_src) "." col)))))
		(define point_values (map lookup_keys (lambda (expr)
			(lower_column_expr_for_alias outer_src expr))))
		(define bounds (map domains (lambda (domain)
			(list
				(range_domain_from_kind domain)
				(if (range_domain_unbounded_from? domain) nil
					(lower_column_expr_for_alias outer_src (range_domain_from domain)))
				(range_domain_to_kind domain)
				(if (range_domain_unbounded_to? domain) nil
					(lower_column_expr_for_alias outer_src (range_domain_to domain)))))))
		(define cache_name (range_group_cache_name base_stage))
		(define init_expr (list (quote !begin)
			(range_cache_create_columns_expr base_stage cache_name)
			(build_range_group_state_column base_stage cache_name aggregate_count_descriptor)))
		(define occupancy (range_group_state_col_name base_stage aggregate_count_descriptor))
		(define invalid_terms (map (produceN (count domains)) (lambda (axis)
			(begin
				(define domain (nth domains axis))
				(define bound (nth bounds axis))
				(list (quote or)
					(if (range_domain_unbounded_from? domain) false
						(list (quote nil?) (nth bound 1)))
					(list (quote or)
						(if (range_domain_unbounded_to? domain) false
							(list (quote nil?) (nth bound 3)))
						(list (quote not) (range_cache_cut_less_expr
							(nth bound 0) (nth bound 1) (nth bound 2) (nth bound 3)))))))))
		(define key_names (group_key_cols (gs_keys base_stage)))
		(define boundary_names (range_cache_boundary_names domains))
		(define universal_bounds (merge (map domains (lambda (_domain)
			(list -1 nil 2 nil)))))
		(define outer_key_cols (map lookup_keys (lambda (expr)
			(direct_column_name_for_alias outer_src expr))))
		(define bound_cols (map domains (lambda (domain)
			(list
				(if (range_domain_unbounded_from? domain) nil
					(direct_column_name_for_alias outer_src (range_domain_from domain)))
				(if (range_domain_unbounded_to? domain) nil
					(direct_column_name_for_alias outer_src (range_domain_to domain)))))))
		/* An unbounded side needs no driver column, but a finite session or
		computed bound cannot be supplied to the batch join as a column. Preserve
		the latter nil so the generic per-row preparation remains selected. */
		(define finite_bound_cols (merge (map (zip domains bound_cols) (lambda (entry)
			(begin
				(define domain (car entry))
				(define pair (cadr entry))
				(merge (list
					(if (range_domain_unbounded_from? domain) '() (list (nth pair 0)))
					(if (range_domain_unbounded_to? domain) '() (list (nth pair 1))))))))))
		(define batch_supported (and (not (empty_list? key_names))
			(and (not (contains? outer_key_cols nil))
				(not (contains? finite_bound_cols nil)))))
		(define prepare_one (list (quote if)
			(cons (quote or) invalid_terms)
			true
			(range_cache_prepare_expr base_stage cache_name point_values bounds tx_expr true)))
		/* Session/constant-only boundaries do not depend on a driver row. Preparing
		them once avoids a redundant driver scan and keeps the cache producer out
		of a nested scan callback. */
		(define legacy_prepare (if (empty_list? value_cols)
			prepare_one
			(compile_scan_plan (quote scan)
				tx_expr
				(source_table_expr outer_src)
				(quoted_runtime_list '())
				(list (quote lambda) '() true)
				(cons (quote list) value_cols)
				(list (quote lambda)
					(cons (quote __prepared) value_params)
					(list (quote !begin) prepare_one
						(list (quote +) (quote __prepared) 1)))
				0 (quote +) false)))
		/* The batched equality join correctly rejects NULL SQL join keys.
		Caller parameters can nevertheless identify a valid NULL partition
		(e.g. an OR branch independent of that parameter). Refine those cuts
		through the same native cell preparation, after the ordinary batch. */
		(define prepare_null_points (compile_scan_plan (quote scan)
			tx_expr
			(source_table_expr outer_src)
			(cons (quote list) value_cols)
			(list (quote lambda) value_params
				(cons (quote or) (map point_values (lambda (value)
					(list (quote nil?) value)))))
			(cons (quote list) value_cols)
			(list (quote lambda) (cons (quote __prepared) value_params)
				(list (quote !begin) prepare_one
					(list (quote +) (quote __prepared) 1)))
			0 (quote +) false))
		(define init_domain_one (list (quote if)
			(cons (quote or) invalid_terms)
			true
			(list (quote if)
				(range_cache_domain_exists_expr (source_schema (gs_input base_stage))
					cache_name key_names point_values tx_expr (quote equal??))
				true
				(range_cache_insert_expr (source_schema (gs_input base_stage)) cache_name
					(merge (list key_names boundary_names))
					(merge (list point_values universal_bounds)) tx_expr))))
		/* Collect valid point domains once per preparation. Repeated driver
		intervals must not rescan/coalesce the same carrier on every row, especially
		after source DML. This scratch dictionary dies with the preparation; it
		introduces neither a persistent timestamp cache nor nested prepare_cache. */
		(define distinct_domains (compile_scan_plan (quote scan)
			tx_expr
			(source_table_expr outer_src)
			(quoted_runtime_list '())
			(list (quote lambda) '() true)
			(cons (quote list) value_cols)
			(list (quote lambda) (cons (quote __domains) value_params)
				(list (quote if) (cons (quote or) invalid_terms) (quote __domains)
					(list (quote set_assoc) (quote __domains)
						(cons (quote list) point_values) (cons (quote list) value_params))))
			(quoted_runtime_list '())
			(list (quote lambda) (list (quote old) (quote new))
				(list (quote merge_assoc) (quote old) (quote new)
					(list (quote lambda) (list (quote a) (quote b)) (quote b)))) false))
		(define init_domains (list (quote reduce_assoc) distinct_domains
			(list (quote lambda) (list (quote __initialized) (quote __point) (quote __values))
				(list (quote +) (quote __initialized) (list (quote apply)
					(list (quote lambda) value_params
						(list (quote !begin) init_domain_one
							(range_cache_coalesce_empty_expr (source_schema (gs_input base_stage)) cache_name
								key_names point_values boundary_names tx_expr (quote equal??) occupancy)))
					(quote __values)))) 0))
		(define valid_expr (list (quote not) (cons (quote or) invalid_terms)))
		(define split_joins (merge (map (produceN (count domains)) (lambda (axis)
			(begin
				(define domain (nth domains axis))
				(define pair (nth bound_cols axis))
				(merge (list
					(if (range_domain_unbounded_from? domain) '()
						(list (range_cache_join_split_expr
							(source_schema (gs_input base_stage)) cache_name outer_src
							key_names outer_key_cols boundary_names axis
							(range_domain_from_kind domain) (nth pair 0)
							value_cols valid_expr tx_expr occupancy)))
					(if (range_domain_unbounded_to? domain) '()
						(list (range_cache_join_split_expr
							(source_schema (gs_input base_stage)) cache_name outer_src
							key_names outer_key_cols boundary_names axis
							(range_domain_to_kind domain) (nth pair 1)
							value_cols valid_expr tx_expr occupancy))))))))))
		/* The cached boolean is a logical proof that every requested cut exists.
		Storage offers it again only for the same driver domain and carrier cells.
		Source DML still runs coalescing; a merge or a previously skipped cut
		requires refinement, while a value-only update avoids both split joins. */
		(define batch_preparation_key (concat "batch:" (stable_structural_hash domains true)))
		(list (quote !begin)
			init_expr
			(if batch_supported
				(list (quote range_cache_prepare)
					(list (quote range_group_cache_mutex) cache_name)
					(list (quote lambda) '()
						(list (quote prepare_cache)
							(list (quote table) (source_schema (gs_input base_stage)) false cache_name false (quote tx))
							batch_preparation_key (list (quote list) (source_table_expr outer_src))
							(list (quote list) (source_table_expr (gs_input base_stage)))
							(list (quote lambda) (list (quote __complete))
								(list (quote if)
									(list (quote and) (list (quote equal?) init_domains 0) (quote __complete))
									true
									(list (quote reduce)
										(cons (quote list) (map split_joins (lambda (expr) (list (quote lambda) '() expr))))
										(list (quote lambda) (list (quote complete) (quote split_axis))
											(list (quote and) (list (quote split_axis)) (quote complete))) true))))))
				legacy_prepare)
			(if batch_supported prepare_null_points true)
			true))))

(define range_cache_merge_expr (lambda (stage cache_name ag point_values bounds tx_expr)
	(begin
		(define runtime_ag (range_cache_runtime_aggregate ag))
		(define schema (source_schema (gs_input stage)))
		(define key_names (group_key_cols (gs_keys stage)))
		(define point_symbols (map key_names symbol))
		(define state_col (range_group_state_col_name stage ag))
		(define boundary_names (range_cache_boundary_names (range_stage_domains stage)))
		(define boundary_symbols (map boundary_names symbol))
		(define filter_columns (merge (list key_names boundary_names)))
		(define filter_params (map filter_columns symbol))
		(define contained_terms (merge (map (produceN (count bounds)) (lambda (axis)
			(begin
				(define offset (* axis 4))
				(define bound (nth bounds axis))
				(list
					(range_cache_cut_leq_expr (nth bound 0) (nth bound 1)
						(nth boundary_symbols offset) (nth boundary_symbols (+ offset 1)))
					(range_cache_cut_leq_expr
						(nth boundary_symbols (+ offset 2)) (nth boundary_symbols (+ offset 3))
						(nth bound 2) (nth bound 3))))))))
		(define exact_terms (range_cache_boundary_equal_terms boundary_symbols
			(range_cache_flatten_bounds bounds)))
		(define table_expr (list (quote table) schema false cache_name false (quote tx)))
		(define merged_state (compile_scan_plan (quote scan)
			tx_expr table_expr
			(cons (quote list) filter_columns)
			(list (quote lambda) filter_params
				(combine_where_terms (merge (list
					(range_cache_point_terms point_symbols point_values (quote equal??))
					contained_terms)) true))
			(quoted_runtime_list (list state_col))
			(scan_mapreduce_expr (list (symbol state_col))
				(aggregate_shard_combine runtime_ag) (symbol state_col))
			(nth runtime_ag 2)
			(aggregate_shard_combine runtime_ag)
			false))
		(define exact_state (compile_scan_plan (quote scan)
			tx_expr table_expr
			(cons (quote list) filter_columns)
			(list (quote lambda) filter_params
				(combine_where_terms (merge (list
					(range_cache_point_terms point_symbols point_values (quote equal??))
					exact_terms)) true))
			(quoted_runtime_list (list state_col))
			(list (quote lambda) (list (quote __exact) (symbol state_col))
				(list (quote list) (symbol state_col)))
			nil
			(list (quote lambda) (list (quote old) (quote new))
				(list (quote coalesceNil) (quote old) (quote new)))
			false))
		(define exact_symbol (symbol "__range_exact_state"))
		(list (quote range_cache_merge)
			(list (quote lambda) '()
				(list
					(list (quote lambda) (list exact_symbol)
						(range_cache_finalize_state_expr ag
							(list (quote if) (list (quote nil?) exact_symbol)
								merged_state (list (quote car) exact_symbol))))
					exact_state))))))

(define lower_scalar_range_probe_expr (lambda (sources default_alias stage ag tx_expr)
	(begin
		(define src (gs_input stage))
		(define domains (range_stage_domains stage))
		(define point_values (map (qassoc_get (gs_facts stage) (quote lookup-keys) '())
			(lambda (expr) (lower_column_expr_for_join sources default_alias expr))))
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
		(define cache_name (range_group_cache_name stage))
		(define init_expr (range_cache_state_init_expr stage ag))
		(list (quote if)
			(cons (quote or) invalid_terms)
			(range_cache_finalize_state_expr ag
				(nth (range_cache_runtime_aggregate ag) 2))
			(list (quote range_group_cache)
				(list (quote lambda) '()
					(list (quote !begin)
						init_expr
						(range_cache_prepare_expr stage cache_name point_values bounds tx_expr false)
						(range_cache_merge_expr stage cache_name ag point_values bounds tx_expr))))))))

/* A scalar aggregate can have the right logical cardinality while requiring
native value-set state. The direct scalar fold has no such owner; keep that
capability decision here, independently of the logical stage classification. */
(define scalar_aggregate_probe_supported? (lambda (stage)
	(if (not (scalar_aggregate_probe_stage? stage)) false
		(scoped_relational_program_stage? stage) true
		(caller_bound_count_distinct_stage? stage) true
		(not (native_distinct_group_stage? stage)))))

/* A derived driver may leave a single base scan in a query block.
Only collapse that block when the range recipe accounts for its complete
filter and the remaining state calculation is closed over the base row. */
(define range_aggregate_base_input? (lambda (stage)
	(begin
		(define input (gs_input stage))
		(or (source_is_base_table? input)
			(and (query_block? input) (not (nil? (range_stage_base_source stage)))
				(empty_list? (qb_stages input)) (empty_list? (qb_group input))
				(nil? (qb_having input)) (empty_list? (qb_order input))
				(nil? (qb_limit input)) (nil? (qb_offset input))
				(empty_list? (qassoc_get (gs_facts stage) 'range-accessing-after-simple '()))
				(begin
					(define cuts (merge (map (range_stage_domains stage) snapshot_group_range_terms)))
					(define terms (split_and_terms (range_stage_raw_condition stage)))
					(define residual (filter terms (lambda (term) (not (contains? cuts term)))))
					(define invariant (range_stage_invariant_condition stage))
					(and (reduce cuts (lambda (ok term) (and ok (contains? terms term))) true)
						(expression_equal? (combine_where_terms residual true) invariant)
						(scalar_probe_input_closed? (group_stage_with_facts (range_stage_for_base_cache stage)
							(qassoc_set (gs_facts stage) 'condition invariant))))))))))

(define lower_scalar_aggregate_probe_expr (lambda (sources default_alias stage requested_col tx_expr)
	(if (scoped_relational_program_stage? stage)
		(lower_scoped_relational_program_probe sources default_alias stage tx_expr)
		(begin
			(if (not (scalar_aggregate_probe_supported? stage))
				(neumann_fail "build_queryplan" "scalar aggregate probe requires scalar_aggregate base stage")
				true)
			(define src (gs_input stage))
			(define lookup_keys (qassoc_get (gs_facts stage) (quote lookup-keys) '()))
			(define keys (if (empty_list? lookup_keys) '() (gs_keys stage)))
			(if (not (equal? (count keys) (count lookup_keys)))
				(neumann_fail "build_queryplan" "scalar aggregate probe key/domain mismatch")
				true)
			(define ag (scalar_first_probe_aggregate stage requested_col))
			(if (nil? ag)
				(neumann_fail "build_queryplan" "scalar aggregate probe references unknown aggregate column")
				true)
			(define condition (coalesceNil (qassoc_get (gs_facts stage) (quote condition) true) true))
			(define key_terms (scalar_first_probe_key_terms sources default_alias src keys lookup_keys
				(qassoc_get (gs_facts stage) (quote nulls_not_distinct) false)))
			(define value_expr (nth ag 0))
			(define reduce_expr (nth ag 1))
			(define neutral_expr (nth ag 2))
			(define range_selection (if (or (empty_list? (range_stage_domains stage)) (not (range_aggregate_base_input? stage))) nil
				(range_group_cache_selection sources stage)))
			(if (nil? range_selection) true
				(planner_record_physical_decision (list
					(list "decision" "range_group_cache")
					(list "decision_id" (nth range_selection 2))
					(list "chosen" (car range_selection))
					(list "normally_chosen" (nth range_selection 1))
					(list "selection" (if (nil? (planner_physical_override
						(nth range_selection 2) (nth range_selection 8))) "cost" "calibration_override"))
					(list "inputs" (list
						(list "input_rows" (nth range_selection 5))
						(list "driver_rows" (nth range_selection 6))
						(list "point_keys" (count (gs_keys stage)))
						(list "range_axes" (nth range_selection 7))))
					(list "alternatives" (list
						(list (list "plan" "direct_range_aggregate")
							(list "cost" (planner_cost_explain (nth range_selection 3))))
						(list (list "plan" "range_group_cache")
							(list "cost" (planner_cost_explain (nth range_selection 4)))))))
					(nth range_selection 8)))
			(if (and (not (nil? range_selection))
				(equal? (car range_selection) "range_group_cache"))
				(if (not (nil? (range_stage_base_source stage)))
					(lower_scalar_range_probe_expr sources default_alias
						(range_stage_for_base_cache stage) ag tx_expr)
					(neumann_fail "build_queryplan" "range group cache requires a base-table input"))
				(aggregate_finalize_expr ag (if (query_block? src)
					(lower_scalar_aggregate_query_probe_expr
						(stage_catalog_with_nested (merge_stage_catalogs (list
							(qassoc_get (gs_facts stage) (quote probe_catalog) '())
							(if (lowering_catalog? (group_stage_lowering_catalog stage))
								(lowering_catalog_stages (group_stage_lowering_catalog stage))
								'())
							(list stage))))
						stage
						value_expr
						keys
						(map lookup_keys (lambda (key)
							(lower_column_expr_for_join sources default_alias key)))
						reduce_expr
						neutral_expr)
					(begin
						(define condition_cols (extract_columns_for_alias src condition))
						(define key_cols (merge_unique (map keys (lambda (expr) (extract_columns_for_alias src expr)))))
						(define value_cols (extract_columns_for_alias src value_expr))
						(define filtercols (merge_unique (list condition_cols key_cols)))
						(compile_scan_plan (quote scan)
							tx_expr
							(source_table_expr src)
							(cons (quote list) filtercols)
							(list (quote lambda)
								(map filtercols (lambda (col) (symbol (concat (source_alias src) "." col))))
								(cons (quote and)
									(cons (lower_column_expr_for_alias src condition) key_terms)))
							(cons (quote list) value_cols)
							(scan_mapreduce_expr
								(map value_cols (lambda (col) (symbol (concat (source_alias src) "." col))))
								reduce_expr
								(lower_column_expr_for_alias src value_expr))
							neutral_expr
							reduce_expr
							false)))))))))

(define direct_exact_scan_lookup_parts (lambda (sources default_alias src condition keys lookup_keys)
	(begin
		(define lookup_cols (map keys (lambda (key)
			(direct_column_name_for_alias src key))))
		(if (and
			(source_is_base_table? src)
			(equal? condition true)
			(not (empty_list? lookup_cols))
			(not (reduce lookup_cols (lambda (missing col)
				(or missing (nil? col))) false))
			(equal? (count lookup_keys) (count lookup_cols))
			(not (reduce (zip keys lookup_keys) (lambda (padded pair)
				(or padded (not (nil? (scalar_probe_pad_key_contract
					sources default_alias src (car pair) (cadr pair)))))) false))
			(not (reduce lookup_keys (lambda (dependent key)
				(or dependent (expr_refs_alias? default_alias (source_alias src) key))) false)))
			(list lookup_cols
				(map lookup_keys (lambda (key)
					(lower_column_expr_for_join sources default_alias key))))
			nil))))

/* Point probes and ordinary scans share one access schema. Boundary metadata
is cached with the plan; only the adjacent flat values list is evaluated for a
probe. */
(define compiled_scan_lookup_boundaries (lambda (lookup_cols slot)
	(if (empty_list? lookup_cols)
		'()
		(merge (list (list (quote scan_boundary) "equal" (car lookup_cols)
			slot slot true true "" false))
			(compiled_scan_lookup_boundaries (cdr lookup_cols) (+ slot 1))))))

(define compiled_scan_access_header (lambda (count consumer projections mapper_slot)
	(+ 369435906932736
		(* (match consumer
			"scan_covered" 1
			"exists" 2
			"value" 3
			"map" 4
			_ 0) 1099511627776)
		(* count 268435456)
		(* projections 65536)
		(+ mapper_slot 1))))

(define compiled_scan_lookup_expr (lambda (tx table lookup_cols lookup_values consumer map_cols mapper)
	(list (quote scan_lookup)
		tx
		table
		(cons (quote list) (merge
			(list (compiled_scan_access_header (count lookup_cols) consumer (count map_cols)
				(if (equal? consumer "map") (count lookup_cols) -1)))
			(compiled_scan_lookup_boundaries lookup_cols 0)
			map_cols))
		(cons (quote list) (if (equal? consumer "map")
			(merge lookup_values (list mapper))
			lookup_values)))))

(define scalar_cardinality_scan_lookup_parts (lambda (sources default_alias src condition value_expr keys lookup_keys)
	(begin
		(define lookup_parts (direct_exact_scan_lookup_parts
			sources default_alias src condition keys lookup_keys))
		(define result_col (direct_column_name_for_alias src value_expr))
		(define map_cols (extract_columns_for_alias src value_expr))
		(if (or (nil? lookup_parts) (and (nil? result_col) (empty_list? map_cols)))
			nil
			(list (nth lookup_parts 0) (nth lookup_parts 1) result_col map_cols)))))

(define lower_scalar_cardinality_scan_lookup_choice (lambda (stage lookup_kind lookup_expr scan_expr)
	(begin
		(define planning_session (qassoc_get (gs_facts stage) (quote physical_planning_session) nil))
		/* The complete leaf match is measured dominant, so ordinary compilation
		does not price or choose between competing scan plans. EXPLAIN CALIBRATE is the
		only consumer which retains the displaced plan for an explicit A/B guard. */
		(if (nil? (planner_physical_explain_accumulator planning_session))
			lookup_expr
			(begin
				(define decision_id (concat lookup_kind ":" (gs_id stage)))
				(define alternatives (list lookup_kind "scan_order"))
				(define chosen (planner_physical_choice decision_id lookup_kind alternatives planning_session))
				(define lookup_cost (planner_direct_presence_probe_cost 1))
				(define scan_cost (planner_cost
					planner_membership_scan_invocation_ns
					planner_membership_scan_row_ns
					planner_scalar_presence_probe_row_ns
					0 0 planner_membership_map_column_row_ns 0 0 1 0.75))
				(planner_record_physical_decision (list
					(list "decision_id" decision_id)
					(list "decision" lookup_kind)
					(list "decision_site" "scalar_cardinality_probe")
					(list "chosen" chosen)
					(list "normally_chosen" lookup_kind)
					(list "selection" "dominance")
					(list "reason" "complete_indexed_scalar_probe_avoids_scan_materialization_and_row_reducer")
					(list "inputs" (list (list "probe_invocations" 1)))
					(list "alternatives" (list
						(list (list "plan" lookup_kind) (list "cost" (planner_cost_explain lookup_cost)))
						(list (list "plan" "scan_order") (list "cost" (planner_cost_explain scan_cost))))))
					planning_session)
				(if (equal? chosen lookup_kind) lookup_expr scan_expr))))))

(define scalar_cardinality_probe_supported? (lambda (stage)
	(if (scalar_cardinality_probe_stage? stage) true
		(and (scalar_cardinality_probe_contract? stage)
			(or (source_is_base_table? (gs_input stage)) (query_block? (gs_input stage)))
			(scalar_probe_bindings_supported? stage)))))

(define scalar_cardinality_probe_bindings_complete? (lambda (stage sources)
	(if (scalar_cardinality_probe_stage? stage) true
		(and (scalar_cardinality_probe_supported? stage)
			(scalar_probe_bindings_complete? stage sources)))))

(define lower_scalar_cardinality_probe_expr (lambda (sources default_alias stage requested_col)
	/* QB lowering already binds the original complete D and ALL descendant
	parameters in lower_scalar_first_query_probe_expr. Do not prebind only its
	stage while leaving the separately catalogued dependency coordinates behind. */
	(if (or (scalar_cardinality_probe_stage? stage) (and (query_block? (gs_input stage))
		(scalar_cardinality_probe_bindings_complete? stage sources)))
		(lower_scalar_cardinality_probe_expr_using sources default_alias stage requested_col)
		(not (scalar_cardinality_probe_bindings_complete? stage sources))
		(neumann_fail "build_queryplan" "scalar cardinality probe needs its complete caller bindings")
		(begin
			(define lookup (qassoc_get (gs_facts stage) 'lookup-keys '()))
			(define parameters (scoped_program_parameters (gs_id stage) lookup))
			(define index (scalar_query_probe_param_index lookup lookup parameters))
			(cons (list 'lambda parameters
				(lower_scalar_cardinality_probe_expr_using sources default_alias
					((scalar_query_probe_param_projector index) stage) requested_col))
				(map lookup (lambda (value) (lower_column_expr_for_join sources default_alias value))))))))

(define lower_scalar_cardinality_probe_expr_using (lambda (sources default_alias stage requested_col)
	(begin
		(if (not (scalar_cardinality_probe_contract? stage))
			(neumann_fail "build_queryplan" "scalar cardinality probe requires scalar_single base stage")
			true)
		(define src (gs_input stage))
		(define keys (gs_keys stage))
		(define lookup_keys (qassoc_get (gs_facts stage) (quote lookup-keys) '()))
		(if (not (equal? (count keys) (count lookup_keys)))
			(neumann_fail "build_queryplan" "scalar cardinality probe key/domain mismatch")
			true)
		(define ag (scalar_first_probe_aggregate stage requested_col))
		(if (nil? ag)
			(neumann_fail "build_queryplan" "scalar cardinality probe references unknown aggregate column")
			true)
		(define planning_session (planner_context_session (gs_facts stage)))
		(define condition (coalesceNil (qassoc_get (gs_facts stage) (quote condition) true) true))
		(define value_expr (nth ag 0))
		(if (query_block? src)
			(lower_scalar_first_query_probe_expr
				(stage_catalog_with_nested (merge_stage_catalogs (list
					(qassoc_get (gs_facts stage) (quote probe_catalog) '())
					(if (lowering_catalog? (group_stage_lowering_catalog stage))
						(lowering_catalog_stages (group_stage_lowering_catalog stage))
						'())
					(list stage))))
				stage
				value_expr
				keys
				(map lookup_keys (lambda (key)
					(lower_column_expr_for_join sources default_alias key)))
				(probe_context_row_count sources) nil planning_session (list) nil)
			(begin
				(define condition_cols (extract_columns_for_alias src condition))
				(define key_cols (merge_unique (map keys (lambda (expr) (extract_columns_for_alias src expr)))))
				(define value_cols (extract_columns_for_alias src value_expr))
				(define filtercols (merge_unique (list condition_cols key_cols)))
				(define unset (list (quote quote) (quote __scalar_cardinality_unset)))
				(define partition_limit (stage_partition_limit stage))
				(define scan_expr (compile_scan_plan (quote scan_order)
					(physical_query_tx_symbol)
					(source_table_expr src)
					(cons (quote list) filtercols)
					(list (quote lambda)
						(map filtercols (lambda (col) (symbol (concat (source_alias src) "." col))))
						(cons (quote and)
							(cons
								(lower_column_expr_for_alias src condition)
								(scalar_first_probe_key_terms sources default_alias src keys lookup_keys false))))
					'(list)
					'(list)
					0
					0
					partition_limit
					(cons (quote list) value_cols)
					(list (quote lambda)
						(cons (quote acc) (map value_cols (lambda (col) (symbol (concat (source_alias src) "." col)))))
						(list (quote if)
							(list (quote equal?) (quote acc) unset)
							(lower_column_expr_for_alias src value_expr)
							(list (quote error) (scalar_cardinality_failure_expr))))
					unset
					false
					nil))
				/* This is a complete physical subtree match. Residual predicates
				keep the general scan; compound exact keys remain direct probes. */
				(define lookup_parts (scalar_cardinality_scan_lookup_parts
					sources default_alias src condition value_expr keys lookup_keys))
				(if (nil? lookup_parts)
					scan_expr
					(begin
						(define result_col (nth lookup_parts 2))
						(define map_cols (nth lookup_parts 3))
						(define lookup_kind "scan_lookup")
						(define lookup_expr (if (nil? result_col)
							(compiled_scan_lookup_expr
								(physical_query_tx_symbol)
								(source_table_expr src)
								(nth lookup_parts 0)
								(nth lookup_parts 1)
								"map"
								map_cols
								(list (quote lambda)
									(map map_cols (lambda (col)
										(symbol (concat (source_alias src) "." col))))
									(lower_column_expr_for_alias src value_expr)))
							(compiled_scan_lookup_expr
								(physical_query_tx_symbol)
								(source_table_expr src)
								(nth lookup_parts 0)
								(nth lookup_parts 1)
								"value"
								(list result_col)
								nil)))
						(lower_scalar_cardinality_scan_lookup_choice
							stage lookup_kind lookup_expr scan_expr))))))))

(define collect_join_probe_lookup_columns_acc (lambda (sources default_alias target_alias stage columns_by_alias)
	(reduce (qassoc_get (gs_facts stage) (quote lookup-keys) '()) (lambda (acc key)
		(collect_join_columns_acc sources default_alias target_alias key acc)) columns_by_alias)))

(define collect_join_scalar_aggregate_columns_acc (lambda (sources default_alias target_alias stage columns_by_alias)
	(reduce (scalar_aggregate_probe_outer_exprs stage) (lambda (acc expr)
		(collect_join_columns_acc sources default_alias target_alias expr acc)) columns_by_alias)))

(define collect_join_get_column_acc (lambda (sources default_alias target_alias tblvar tbl_ignorecase col col_ignorecase columns_by_alias)
	(begin
		(define src (if (nil? tblvar)
			(source_for_unqualified_column sources default_alias col col_ignorecase)
			(source_for_alias sources default_alias tblvar tbl_ignorecase)))
		(if (or (nil? src) (and (not (nil? target_alias)) (not (equal?? (source_alias src) target_alias))))
			columns_by_alias
			(begin
				(define alias (source_alias src))
				(define physical_col (resolve_physical_column_name src col col_ignorecase))
				(qassoc_set columns_by_alias alias
					(merge_unique (list (qassoc_get columns_by_alias alias '()) (list physical_col)))))))))

(define collect_join_columns_acc (lambda (sources default_alias target_alias expr columns_by_alias)
	(if (and (list? expr)
		(and (not (empty_list? expr))
			(expression_equal? (car expr) (symbol "__recmap_call_for_alias"))))
		(begin
			(define alias (nth expr 1))
			(if (and (not (nil? target_alias)) (not (equal? alias target_alias)))
				columns_by_alias
				(qassoc_set columns_by_alias alias
					(merge_unique (list (qassoc_get columns_by_alias alias '())
						(list "$recmap_call"))))))
		(if (and (list? expr)
			(and (not (empty_list? expr))
				(expression_equal? (car expr) (symbol "__recmap_call"))))
			(begin
				(define alias (coalesceNil target_alias default_alias))
				(qassoc_set columns_by_alias alias
					(merge_unique (list (qassoc_get columns_by_alias alias '())
						(list "$recmap_call")))))
			(match expr
				((symbol driver_membership_probe) stage probe)
				(reduce (membership_probe_outer_exprs stage probe) (lambda (acc expr)
					(collect_join_columns_acc sources default_alias target_alias expr acc)) columns_by_alias)
				((quote driver_membership_probe) stage probe)
				(reduce (membership_probe_outer_exprs stage probe) (lambda (acc expr)
					(collect_join_columns_acc sources default_alias target_alias expr acc)) columns_by_alias)
				((symbol driver_membership_subscan_probe) stage probe)
				(reduce (membership_probe_outer_exprs stage probe) (lambda (acc expr)
					(collect_join_columns_acc sources default_alias target_alias expr acc)) columns_by_alias)
				((quote driver_membership_subscan_probe) stage probe)
				(reduce (membership_probe_outer_exprs stage probe) (lambda (acc expr)
					(collect_join_columns_acc sources default_alias target_alias expr acc)) columns_by_alias)
				((symbol dml_driver_membership_probe) _fallback_schema stage probe)
				(reduce (membership_probe_outer_exprs stage probe) (lambda (acc expr)
					(collect_join_columns_acc sources default_alias target_alias expr acc)) columns_by_alias)
				((quote dml_driver_membership_probe) _fallback_schema stage probe)
				(reduce (membership_probe_outer_exprs stage probe) (lambda (acc expr)
					(collect_join_columns_acc sources default_alias target_alias expr acc)) columns_by_alias)
				((symbol scalar_first_probe) stage _requested_col)
				(collect_join_scalar_aggregate_columns_acc sources default_alias target_alias stage columns_by_alias)
				((symbol scalar_first_probe) stage _requested_col _stages)
				(collect_join_scalar_aggregate_columns_acc sources default_alias target_alias stage columns_by_alias)
				((quote scalar_first_probe) stage _requested_col)
				(collect_join_scalar_aggregate_columns_acc sources default_alias target_alias stage columns_by_alias)
				((quote scalar_first_probe) stage _requested_col _stages)
				(collect_join_scalar_aggregate_columns_acc sources default_alias target_alias stage columns_by_alias)
				((symbol scalar_aggregate_probe) stage _requested_col)
				(collect_join_scalar_aggregate_columns_acc sources default_alias target_alias stage columns_by_alias)
				((quote scalar_aggregate_probe) stage _requested_col)
				(collect_join_scalar_aggregate_columns_acc sources default_alias target_alias stage columns_by_alias)
				((symbol scalar_cardinality_probe) stage _requested_col)
				(collect_join_probe_lookup_columns_acc sources default_alias target_alias stage columns_by_alias)
				((quote scalar_cardinality_probe) stage _requested_col)
				(collect_join_probe_lookup_columns_acc sources default_alias target_alias stage columns_by_alias)
				((symbol get_column) tblvar tbl_ignorecase col col_ignorecase)
				(collect_join_get_column_acc sources default_alias target_alias tblvar tbl_ignorecase col col_ignorecase columns_by_alias)
				((quote get_column) tblvar tbl_ignorecase col col_ignorecase)
				(collect_join_get_column_acc sources default_alias target_alias tblvar tbl_ignorecase col col_ignorecase columns_by_alias)
				(cons _head tail) (reduce tail (lambda (acc item)
					(collect_join_columns_acc sources default_alias target_alias item acc)) columns_by_alias)
				_ columns_by_alias)))))

(define extract_columns_for_join_alias (lambda (sources default_alias alias expr)
	(qassoc_get (collect_join_columns_acc sources default_alias alias expr '()) alias '())))

(define lower_column_expr_for_join_in_context (lambda (sources default_alias expr probe_work_rows)
	(match expr
		(cons (symbol sql-typed-operation) _parts)
		(lower_column_expr_for_join_in_context sources default_alias (sql_typed_operation_formula expr) probe_work_rows)
		/* Emit the ordinary membership call so scan access extraction sees
		the native RecSet boundary, rather than an opaque apply callback. */
		((symbol apply) ((symbol get_column) _alias _ci "$recset_contains" _cci) ((symbol list) recset))
		(recset_contains_call_expr (lower_column_expr_for_join_in_context sources default_alias recset probe_work_rows))
		((symbol __recmap_call_for_alias) _alias recmap cols mapper if_null)
		(list (symbol "__recmap_call") recmap cols mapper if_null)
		((symbol driver_membership_probe) stage probe)
		(lower_driver_membership_probe_expr sources default_alias stage probe)
		((quote driver_membership_probe) stage probe)
		(lower_driver_membership_probe_expr sources default_alias stage probe)
		((symbol driver_membership_subscan_probe) stage probe)
		(lower_driver_membership_probe_expr sources default_alias stage probe)
		((quote driver_membership_subscan_probe) stage probe)
		(lower_driver_membership_probe_expr sources default_alias stage probe)
		((symbol dml_driver_membership_probe) fallback_schema stage probe)
		(lower_dml_driver_membership_probe_expr sources default_alias fallback_schema stage probe)
		((quote dml_driver_membership_probe) fallback_schema stage probe)
		(lower_dml_driver_membership_probe_expr sources default_alias fallback_schema stage probe)
		((symbol scalar_first_probe) stage requested_col)
		(lower_scalar_first_probe_expr sources default_alias stage requested_col (list stage) probe_work_rows (quote value))
		((symbol scalar_first_probe) stage requested_col stages)
		(lower_scalar_first_probe_expr sources default_alias stage requested_col stages probe_work_rows (quote value))
		((quote scalar_first_probe) stage requested_col)
		(lower_scalar_first_probe_expr sources default_alias stage requested_col (list stage) probe_work_rows (quote value))
		((quote scalar_first_probe) stage requested_col stages)
		(lower_scalar_first_probe_expr sources default_alias stage requested_col stages probe_work_rows (quote value))
		((symbol scalar_aggregate_probe) stage requested_col)
		(lower_scalar_aggregate_probe_expr sources default_alias stage requested_col
			(physical_query_tx_symbol))
		((quote scalar_aggregate_probe) stage requested_col)
		(lower_scalar_aggregate_probe_expr sources default_alias stage requested_col
			(physical_query_tx_symbol))
		((symbol scalar_cardinality_probe) stage requested_col)
		(lower_scalar_cardinality_probe_expr sources default_alias stage requested_col)
		((quote scalar_cardinality_probe) stage requested_col)
		(lower_scalar_cardinality_probe_expr sources default_alias stage requested_col)
		((symbol coalesceNil) inner default)
		(if (equal?? default false)
			(list (quote coalesceNil)
				(lower_column_expr_for_join_truth_context
					sources default_alias inner probe_work_rows)
				default)
			(cons (quote coalesceNil)
				(map (list inner default) (lambda (item)
					(lower_column_expr_for_join_in_context
						sources default_alias item probe_work_rows)))))
		((quote coalesceNil) inner default)
		(lower_column_expr_for_join_in_context sources default_alias
			(list (symbol "coalesceNil") inner default) probe_work_rows)
		((symbol get_column) tblvar tbl_ignorecase col col_ignorecase) (begin
			(define src (if (nil? tblvar)
				(source_for_unqualified_column sources default_alias col col_ignorecase)
				(source_for_alias sources default_alias tblvar tbl_ignorecase)))
			(if (nil? src)
				(symbol (concat (resolve_column_alias tblvar default_alias) "." col))
				(scan_callback_symbol_for_alias (source_alias src) (resolve_physical_column_name src col col_ignorecase))))
		((quote get_column) tblvar tbl_ignorecase col col_ignorecase) (begin
			(define src (if (nil? tblvar)
				(source_for_unqualified_column sources default_alias col col_ignorecase)
				(source_for_alias sources default_alias tblvar tbl_ignorecase)))
			(if (nil? src)
				(symbol (concat (resolve_column_alias tblvar default_alias) "." col))
				(scan_callback_symbol_for_alias (source_alias src) (resolve_physical_column_name src col col_ignorecase))))
		(cons head tail) (cons head (map tail (lambda (item)
			(lower_column_expr_for_join_in_context sources default_alias item probe_work_rows))))
		_ expr)))

/* A RecSet represents only the rows for which a predicate is SQL TRUE. It may
replace a scalar probe only where FALSE and UNKNOWN are observationally equal:
the positive truth context of WHERE/ON, AND/OR, CASE selection, or
COALESCE(predicate, FALSE). Every other expression is a value context and must
retain the scalar's complete value, including SQL NULL. */
(define truth_context_compositional_head? (lambda (head)
	(or (equal? head (quote and))
		(or (equal? head (symbol "and"))
			(or (equal? head (quote or))
				(or (equal? head (symbol "or"))
					(or (equal? head (quote if))
						(or (equal? head (symbol "if"))
							(or (equal? head (quote optimize))
								(equal? head (symbol "optimize")))))))))))

/* A numeric IN list supplies a candidate interval, never an exact filter.
Keep IN as the residual for gaps and duplicates. Bounds depend on this request's
values and are evaluated by the scan access program before the scan. Restrict
this to numeric base columns and numeric literal/session lists: SQL string
coercion and collations do not have the same ordering proof. */
(define physical_in_binding? (lambda (expr)
	(match expr
		((symbol session) key) (string? key)
		((quote session) key) (string? key)
		_ (or (number? expr) (or (string? expr) (nil? expr))))))

(define physical_numeric_in_interval (lambda (src terms term planning_session)
	(match term
		((symbol sql_in) rhs probe) (begin
			(define array_binding (match rhs
				((symbol session) key) (string? key)
				((quote session) key) (string? key)
				_ false))
			(define values (match rhs
				(cons constructor values)
				(if (or (equal? constructor list) (equal? constructor (quote list))) values nil)
				_ nil))
			(define col (direct_column_name_for_alias src probe))
			(define info (if (or (nil? col) (not (source_is_base_table? src))) nil
				(find (source_columns src)
					(lambda (candidate) (equal?? (candidate "Field") col)) nil)))
			(define eligible (and (or array_binding
				(and (not (nil? values)) (not (empty_list? values))
					(reduce values (lambda (ok value) (and ok (physical_in_binding? value))) true)))
				(not (nil? info))
				(contains? '("int" "integer" "bigint" "smallint" "tinyint" "mediumint" "float" "double" "decimal")
					(toLower (coalesceNil (info "RawType") "")))
				(not (reduce terms (lambda (conflict other)
					(or conflict (and (not (equal? other term))
						(contains? (extract_columns_for_alias src other) col)))) false))))
			(if (or (not eligible) (planner_symbolic_inputs? rhs planning_session)) term (begin
				(define numeric (lambda (value) (and (number? value) (<= value value))))
				(define bound_values (if array_binding (planner_literal_value rhs planning_session)
					(map values (lambda (value) (planner_literal_value value planning_session)))))
				(define supported (and (not (empty_list? bound_values))
					(reduce bound_values (lambda (ok value) (and ok (numeric value))) true)))
				/* Guard the numeric regime, not array length or contents. Each execution
				computes its bounds from the complete current list before scanning. */
				(define guard (list (quote and) (list (quote not) (list (quote empty_list?) rhs))
					(list (quote reduce) rhs
						(list (quote lambda) (list (quote ok) (quote value))
							(list (quote and) (quote ok) (list (quote number?) (quote value))
								(list (quote <=) (quote value) (quote value)))) true)))
				(planner_record_guard_condition (if supported guard (list (quote not) guard)) planning_session "semantic")
				(if (not supported) term (begin
					(define bound (lambda (op)
						(list (quote reduce) rhs
							(list (quote lambda) (list (quote lo) (quote value))
								(list (quote if) (list op (quote value) (quote lo)) (quote value) (quote lo)))
							(list (quote car) rhs))))
					(list (quote and) (list (quote >=) probe (bound (quote <)))
						(list (quote <=) probe (bound (quote >))) term))))))
		_ term)))

(define physical_numeric_in_intervals (lambda (src condition planning_session)
	(begin
		(define terms (split_and_terms condition))
		(combine_where_terms (map terms (lambda (term)
			(physical_numeric_in_interval src terms term planning_session))) true))))

(define lower_column_expr_for_join_truth_context (lambda (sources default_alias expr probe_work_rows)
	(match expr
		((symbol scalar_first_probe) stage requested_col)
		(lower_scalar_first_probe_expr sources default_alias stage requested_col
			(list stage) probe_work_rows (quote truth))
		((symbol scalar_first_probe) stage requested_col stages)
		(lower_scalar_first_probe_expr sources default_alias stage requested_col
			stages probe_work_rows (quote truth))
		((quote scalar_first_probe) stage requested_col)
		(lower_scalar_first_probe_expr sources default_alias stage requested_col
			(list stage) probe_work_rows (quote truth))
		((quote scalar_first_probe) stage requested_col stages)
		(lower_scalar_first_probe_expr sources default_alias stage requested_col
			stages probe_work_rows (quote truth))
		((symbol coalesceNil) inner default)
		(if (equal?? default false)
			(list (quote coalesceNil)
				(lower_column_expr_for_join_truth_context
					sources default_alias inner probe_work_rows)
				default)
			(lower_column_expr_for_join_in_context
				sources default_alias expr probe_work_rows))
		((quote coalesceNil) inner default)
		(lower_column_expr_for_join_truth_context sources default_alias
			(list (symbol "coalesceNil") inner default) probe_work_rows)
		(cons head tail)
		(if (truth_context_compositional_head? head)
			(cons head (map tail (lambda (item)
				(lower_column_expr_for_join_truth_context
					sources default_alias item probe_work_rows))))
			(lower_column_expr_for_join_in_context
				sources default_alias expr probe_work_rows))
		_ (lower_column_expr_for_join_in_context
			sources default_alias expr probe_work_rows))))

(define lower_column_expr_for_join (lambda (sources default_alias expr)
	(lower_column_expr_for_join_in_context sources default_alias expr nil)))

(define canonical_column_expr_for_alias (lambda (alias expr)
	(match expr
		((symbol quote) _data) expr
		(cons (symbol sql-typed-operation) _parts)
		(sql_typed_operation_map_formula expr (lambda (formula)
			(canonical_column_expr_for_alias alias formula)))
		((symbol get_column) tblvar _tbl_ignorecase col _col_ignorecase) (list (quote get_column) (resolve_column_alias tblvar alias) false col false)
		((quote get_column) tblvar _tbl_ignorecase col _col_ignorecase) (list (quote get_column) (resolve_column_alias tblvar alias) false col false)
		(cons head tail) (cons head (map tail (lambda (item) (canonical_column_expr_for_alias alias item))))
		_ expr)))

(define order_column_for_alias (lambda (src expr)
	/* Window specifications contain lists of expressions below their syntax
	node. Consume frontend contracts with the source still available, just as
	window aggregates do, before requiring an existing native column. */
	(match expr
		((symbol sql_type_expr) formula _type _collation) (order_column_for_alias src formula)
		((symbol sql_compile_column) _compiler _expression)
		(order_column_for_alias src (sql_type_formula (list src) expr))
		(cons (symbol sql_compile_expr) _arguments)
		(order_column_for_alias src (sql_type_formula (list src) expr))
		((symbol get_column) tblvar tbl_ignorecase col col_ignorecase) (if (source_alias_matches? src (source_alias src) tblvar tbl_ignorecase)
			(resolve_physical_column_name src col col_ignorecase)
			(neumann_fail "build_queryplan" "ORDER BY references a different source"))
		((quote get_column) tblvar tbl_ignorecase col col_ignorecase) (if (source_alias_matches? src (source_alias src) tblvar tbl_ignorecase)
			(resolve_physical_column_name src col col_ignorecase)
			(neumann_fail "build_queryplan" "ORDER BY references a different source"))
		_ (neumann_fail "build_queryplan" "ORDER BY expression lowering needs a computed sort column"))))

(define order_cols_for_alias (lambda (src order_items)
	(map (coalesceNil order_items '()) (lambda (item)
		(match item
			'(expr _dir) (order_column_for_alias src expr)
			_ (neumann_fail "build_queryplan" "malformed ORDER BY item"))))))

(define scan_order_sort_callback_symbols (lambda (driver_cols bound_symbols expr)
	(match expr
		(symbol tx) (symbol "$tx")
		((symbol quote) _value) expr
		((symbol lambda) params body) (list (quote lambda) params
			(scan_order_sort_callback_symbols driver_cols (merge_unique (list bound_symbols params)) body))
		((symbol lambda) params body numvars) (list (quote lambda) params
			(scan_order_sort_callback_symbols driver_cols (merge_unique (list bound_symbols params)) body)
			numvars)
		(cons head tail) (cons
			(scan_order_sort_callback_symbols driver_cols bound_symbols head)
			(map tail (lambda (item) (scan_order_sort_callback_symbols driver_cols bound_symbols item))))
		_ (if (or (string? expr) (contains? bound_symbols expr))
			expr
			(begin
				(define text (string expr))
				(define col (find driver_cols (lambda (candidate)
					(begin
						(define suffix (concat "." candidate))
						(and (> (strlen text) (strlen suffix))
							(equal? (substr text (- (strlen text) (strlen suffix)) (strlen suffix)) suffix)))) nil))
				(if (nil? col) expr (symbol col)))))))

(define bind_nested_scan_tx (lambda (expr tx_expr)
	(match expr
		(symbol tx) tx_expr
		((symbol quote) _value) expr
		((quote quote) _value) expr
		(cons head tail) (cons head (map tail (lambda (item)
			(bind_nested_scan_tx item tx_expr))))
		_ expr)))

(define lower_scan_order_sort_expr_for_alias (lambda (src driver_cols expr)
	(scan_order_sort_callback_symbols driver_cols '()
		(bind_nested_scan_tx
			(lower_column_expr_for_alias src expr)
			(symbol "$tx")))))

/* Computed order callbacks receive row inputs and explicitly named native
context through the same scan contract. Analyze the complete lowered callback
with the common lexical owner; quoted data and local bindings remain scoped,
while unknown callees conservatively retain native context. */
(define scan_order_sort_callback (lambda (columns body) (begin
	(define params (map columns symbol))
	(define context (expression_referenced_bindings (list (quote lambda) params body)
		(list (symbol "$tx"))))
	(list (quote lambda) (merge_unique (list params context)) body))))

(define scan_order_sort_column_for_alias (lambda (src expr)
	(match expr
		((symbol scalar_first_probe) stage requested_col)
		(begin
			(define cols (merge_unique (list (extract_columns_for_alias src expr) (list "$tx"))))
			(scan_order_sort_callback cols
				(lower_scan_order_sort_expr_for_alias src cols expr)))
		((symbol scalar_first_probe) stage requested_col _stages)
		(scan_order_sort_column_for_alias src (list (quote scalar_first_probe) stage requested_col))
		((quote scalar_first_probe) stage requested_col)
		(scan_order_sort_column_for_alias src (list (quote scalar_first_probe) stage requested_col))
		((quote scalar_first_probe) stage requested_col _stages)
		(scan_order_sort_column_for_alias src (list (quote scalar_first_probe) stage requested_col))
		((symbol get_column) tblvar tbl_ignorecase col col_ignorecase) (if (source_alias_matches? src (source_alias src) tblvar tbl_ignorecase)
			(resolve_physical_column_name src col col_ignorecase)
			(neumann_fail "build_queryplan" "ORDER BY references a different source"))
		((quote get_column) tblvar tbl_ignorecase col col_ignorecase)
		(scan_order_sort_column_for_alias src (list (quote get_column) tblvar tbl_ignorecase col col_ignorecase))
		_ (begin
			(define cols (extract_columns_for_alias src expr))
			(scan_order_sort_callback cols
				(lower_scan_order_sort_expr_for_alias src cols expr))))))

(define scan_order_sort_columns_for_alias (lambda (src order_items)
	(map (coalesceNil order_items '()) (lambda (item)
		(match item
			'(expr _dir) (scan_order_sort_column_for_alias src expr)
			_ (neumann_fail "build_queryplan" "malformed ORDER BY item"))))))

(define unique_lookup_join_term? (lambda (default_alias src key_col term)
	(unique_left_join_key_term? default_alias src key_col term)))

/* Use the exact producer already admitted for this lookup. Resolving a
named group again would repeat its full invocation-lifetime proof. */
(define unique_lookup_key_sets (lambda (src stage)
	(if (group_stage? stage)
		(list (group_key_cols (gs_keys stage)))
		(if (source_is_base_table? src) (source_unique_key_sets src) '()))))

(define lookup_probe_term_from_sources? (lambda (sources default_alias bound_sources lookup term)
	(begin
		(define aliases (join_hypergraph_expr_aliases default_alias (source_aliases sources) term))
		(and (expr_refs_alias? default_alias (source_alias lookup) term)
			(reduce aliases (lambda (valid alias)
				(and valid (or
					(equal? alias (source_alias lookup))
					(contains? (source_aliases bound_sources) alias)))) true)))))

(define lookup_probe_condition_from_sources (lambda (sources default_alias bound_sources lookup condition)
	(combine_where_terms
		(filter (split_and_terms (combine_where (source_join_expr lookup) condition)) (lambda (term)
			(lookup_probe_term_from_sources? sources default_alias bound_sources lookup term)))
		true)))

(define lookup_probe_condition (lambda (sources default_alias driver lookup condition)
	(lookup_probe_condition_from_sources sources default_alias (list driver) lookup condition)))

/* Logical projection rewrites can rename a column or flatten its source.
A resulting native column still has a declared contract; constants and computed
formulas consume only the narrow value-preserving cases below. */
/* Exact key membership consumes declared values, never the Scmer tag of a
computed runtime result. A grouped key and MIN/MAX retain their input value
contract; COALESCE only selects among operands with that same contract. */
(define mutation_native_probe_info (lambda (sources stages probe planning_session)
	(match probe
		((symbol get_column) alias alias_ic col col_ic) (begin
			(define source (source_for_alias sources (source_alias (car sources)) alias alias_ic))
			(define stage (if source (coalesceNil (source_stage_output_stage stages source)
				(stage_for_group_cache_source stages source)) nil))
			(if (group_stage? stage)
				(begin
					(define key_index (find (produceN (count (gs_keys stage))) (lambda (index)
						(if col_ic (equal?? col (group_key_col_name index)) (equal? col (group_key_col_name index)))) nil))
					(if (nil? key_index) (mutation_group_value_info stages stage col planning_session)
						(mutation_native_probe_info (mutation_group_input_sources stage) stages
							(nth (gs_keys stage) key_index) planning_session)))
				(and source (local_relation_reference? (source_relation source))) (begin
					(define declaration (source_column_declaration source col col_ic))
					(if (nil? declaration) nil
						(sql_info nil (toUpper (coalesceNil (declaration "RawType") "any")) nil)))
				(and source (source_is_base_table? source)
					(not (physical_helper_relation? (source_relation source)))
					(not (equal?? (source_schema source) "information_schema"))) (begin
					(define declaration (source_column_declaration source col col_ic))
					(if (nil? declaration) nil (begin
						(planner_record_guard_condition (list (quote expression_equal?)
							(list (quote sql_mutation_column_contract)
								(planner_guard_runtime_binding (list (quote show) (source_table_expr source)
									"column" (declaration "Field") false (quote tx)) planning_session (list)))
							(list (quote quote) (sql_mutation_column_contract declaration))) planning_session "semantic") (sql_info nil (toUpper
							(coalesceNil (declaration "RawType") "any")) nil)))) nil))
		((symbol scalar_aggregate_probe) stage column)
		(mutation_group_value_info stages stage column planning_session)
		(cons (symbol coalesceNil) arguments) (begin
			(define infos (map arguments (lambda (argument)
				(mutation_native_probe_info sources stages argument planning_session))))
			(if (or (empty_list? infos) (nil? (car infos))) nil
				(if (reduce infos (lambda (exact info) (and exact (not (nil? info))
					(equal? (sql_info_datatype (car infos)) (sql_info_datatype info)))) true)
					(car infos) nil)))
		_ nil)))
(define mutation_group_input_sources (lambda (stage)
	(if (query_block? (gs_input stage)) (qb_sources (gs_input stage)) (list (gs_input stage)))))
(define mutation_group_value_info (lambda (stages stage column planning_session) (begin
	(define aggregate (scalar_first_probe_aggregate stage column))
	(if (and (not (nil? aggregate)) (nil? (nth aggregate 2))
		(or (expression_equal? (nth aggregate 1) 'min) (expression_equal? (nth aggregate 1) min)
			(expression_equal? (nth aggregate 1) 'max) (expression_equal? (nth aggregate 1) max)))
		(mutation_native_probe_info (mutation_group_input_sources stage) stages (car aggregate) planning_session)
		nil))))

/* A physical group may carry a scalar lookup value alongside its SQL group
coordinate. Such a value adds no cardinality only when its entire caller
coordinate and exact source binding are already fixed. Keep all opaque,
volatile and partially bound values in the full key. Session coordinates
are fixed only by the existing exact carrier-domain filter. */
(define mutation_group_functional_key_set (lambda (sources stage stages default_alias src lookup_condition planning_session) (begin
	(define keys (gs_keys stage))
	(define names (group_key_cols keys))
	(define bound_indices (filter (produceN (count keys)) (lambda (index)
		(reduce (split_and_terms lookup_condition) (lambda (bound term)
			(or bound (and (unique_lookup_join_term? default_alias src (nth names index) term)
				(begin
					(define operands (coalesceNil (equality_term_operands term) (null_safe_equality_operands term)))
					(reduce operands (lambda (exact operand) (begin
						(define info (mutation_native_probe_info sources stages operand planning_session))
						(and exact (not (nil? info)) (mutation_integral_type? (sql_info_type info))))) true))))) false))))
	(define known (make_structural_catalog 'ast))
	(map bound_indices (lambda (index) (known (nth keys index) true)))
	/* A shared carrier's existing domain filter fixes its current invocation
	partition. Recognize the exact native consumer term, including NULL. */
	(map (group_stage_session_key_pairs stage keys names) (lambda (pair) (begin
		(define filter (group_session_key_equal_expr
			(list 'get_column (source_alias src) false (cadr pair) false) (car pair)))
		(if (reduce (split_and_terms lookup_condition) (lambda (present term)
			(or present (expression_equal? term filter))) false) (known (car pair) true) nil))))
	(define input_sources (mutation_group_input_sources stage))
	(define catalog (merge_stage_catalogs (list stages (qassoc_get (gs_facts stage) 'stage_catalog '()))))
	(define determined (lambda (expr)
		(if (not (nil? (known expr))) true
			(match expr
				((symbol get_column) alias alias_ic column column_ic) (begin
					(define source (source_for_alias input_sources (source_alias (car input_sources)) alias alias_ic))
					(define child (if source (source_stage_output_stage catalog source) nil))
					(if (not (group_stage? child)) false (begin
						(define lookup (qassoc_get (gs_facts child) 'lookup-keys '()))
						(define domain (gs_domain child))
						(define full_domain (qassoc_get (gs_facts child) 'btw2025_domain domain))
						(and (expression_equal? (qassoc_get (gs_facts child) 'result_max_rows_per_partition nil) 1)
							(equal? (count (gs_keys child)) (count lookup))
							(expression_equal? domain lookup) (expression_equal? full_domain lookup)
							(expression_equal? (source_join_expr source)
								(make_stage_binding_join_condition (source_alias source) (group_key_cols (gs_keys child)) (gs_keys child) lookup))
							(not (nil? (mutation_group_value_info catalog child column planning_session)))
							(query_result_reusable_using_stages? catalog (list 'scalar_aggregate_probe child column))
							(reduce lookup (lambda (complete value) (and complete (determined value))) true)))))
				(cons (symbol coalesceNil) values)
				(reduce values (lambda (complete value) (and complete (determined value))) true)
				_ (or (nil? expr) (number? expr) (string? expr)
					(expression_equal? expr true) (expression_equal? expr false))))))
	(if (and (not (empty_list? bound_indices))
		(reduce keys (lambda (complete key) (and complete (determined key))) true))
		(map bound_indices (lambda (index) (nth names index))) nil))))

(define mutation_key_operands (lambda (term)
	(coalesceNil (equality_term_operands term) (null_safe_equality_operands term)
		(distinct_key_operands term))))

/* Mutation admission requires key-membership equivalence, not just the
cost model's useful point-lookup estimate. Reuse frontend expression triples;
text collations, approximate/coercing numeric domains and opaque contracts need
an explicit stronger proof before they may authorize a native row mutation. */
(define mutation_lookup_binding_equivalent? (lambda (sources stages src columns key_col term planning_session comparison_contracts)
	(begin
		(define operands (mutation_key_operands term))
		(define probe (if (equal? (unique_lookup_column_name src (car operands)) key_col)
			(cadr operands) (car operands)))
		(define declaration (find columns (lambda (column)
			(equal?? (column "Field") key_col)) '("RawType" "any")))
		(define key_type (toUpper (coalesceNil (declaration "RawType") "any")))
		(define equality (if (nil? (null_safe_equality_operands term)) term (cadr term)))
		(define contract (find comparison_contracts (lambda (entry)
			(expression_equal? (car entry) equality)) nil))
		(define probe_index (if (equal? (unique_lookup_column_name src (car operands)) key_col) 1 0))
		(match contract
			'(_formula '(left_info right_info) '(left_trusted right_trusted))
			(and (if (equal? probe_index 0) left_trusted right_trusted)
				(mutation_integral_type? key_type)
				(mutation_integral_type? (sql_info_type (if (equal? probe_index 0) left_info right_info))))
			_ (begin
				(define info (mutation_native_probe_info sources stages probe planning_session))
				(and (not (nil? info)) (mutation_integral_type? key_type) (mutation_integral_type? (sql_info_type info))))))))

(define source_is_unique_lookup_from_sources? (lambda (sources default_alias bound_sources src stages condition planning_session membership_equivalent comparison_contracts)
	(begin
		(define stage (join_optimizer_source_stage stages src)) (define lookup_condition (lookup_probe_condition_from_sources
			sources default_alias bound_sources src condition))
		(define native_source (and (source_is_native_table? src)
			(not (physical_helper_relation? (source_relation src)))
			(not (group_stage? stage))))
		/* Invocation-owned set producers retain their logical relation. DISTINCT
		declares one key over the complete exported tuple, even without a native
		table. Use the same comparison proof, with no native SHOW for this input. */
		(define distinct_input (and membership_equivalent (union_block? (source_relation src))
			(equal? (canonical_union_mode (union_mode (source_relation src))) 'union_distinct)))
		(define declared_source (or native_source distinct_input (local_relation_reference? (source_relation src))))
		(define constraints (if declared_source
			(source_constraints src) nil))
		(define columns (if declared_source
			(source_columns src) (list)))
		(if (and native_source (not (nil? planning_session)))
			(planner_record_guard_condition
				(list (quote expression_equal?)
					(list (quote sql_mutation_key_contract)
						(planner_guard_runtime_binding
							(list (quote show) (source_table_expr src) "constraints" (quote tx)) planning_session (list)) false)
					(list (quote quote) (sql_mutation_key_contract constraints false))) planning_session "semantic") true)
		(define key_descriptions (if declared_source (constraints "Unique") (list)))
		(define key_sets (if (or native_source distinct_input) (map key_descriptions (lambda (key) (key "Cols")))
			(begin
				(define full_keys (unique_lookup_key_sets src stage)) (define functional_keys (if (and membership_equivalent (group_stage? stage))
					(mutation_group_functional_key_set sources stage stages default_alias src lookup_condition planning_session) nil))
				(if (nil? functional_keys) full_keys (cons functional_keys full_keys)))))
		(if (and native_source planning_session) (map (merge_unique key_sets)
			(lambda (key_col) (begin
				(define declaration (find columns (lambda (column) (equal?? (column "Field") key_col)) nil))
				(planner_record_guard_condition (list (quote expression_equal?)
					(list (quote sql_mutation_column_contract)
						(planner_guard_runtime_binding (list (quote show) (source_table_expr src)
							"column" key_col false (quote tx)) planning_session (list)))
					(list (quote quote) (sql_mutation_column_contract declaration))) planning_session "semantic")))) nil)
		(or (join_optimizer_at_most_one_unbound_stage? stage) (reduce key_sets (lambda (unique key_cols)
			(or unique
				(and (not (empty_list? key_cols))
					(reduce key_cols (lambda (complete key_col)
						(and complete (reduce (split_and_terms lookup_condition)
							(lambda (found term) (or found (and
								(or (unique_lookup_join_term? default_alias src key_col term)
									(and distinct_input (unique_key_operands? default_alias src key_col (distinct_key_operands term))))
								(or (not membership_equivalent) (not declared_source)
									(mutation_lookup_binding_equivalent? sources stages src columns key_col term planning_session comparison_contracts))
								(or (not (nil? (equality_term_operands term)))
									(not declared_source)
									(not ((find columns (lambda (column)
										(equal?? (column "Field") key_col)) (list "Null" true)) "Null"))
									(reduce key_descriptions (lambda (equal_nulls key)
										(or equal_nulls (and (equal? (key "Cols") key_cols)
											(or (expression_equal? (key "nulls_not_distinct") true)
												(expression_equal? (key "NullsNotDistinct") true))))) false))))) false)))
						true))))
			false)))))

(define source_is_unique_lookup? (lambda (sources default_alias driver src stages condition)
	(source_is_unique_lookup_from_sources?
		sources default_alias (list driver) src stages condition nil false '())))

(define order_expr_unique_lookup_source (lambda (sources driver default_alias expr stages condition)
	(begin
		(define columns (join_column_recipe sources default_alias (list expr)))
		/* The source catalog is immutable; candidate drivers need not be its
		first entry. Exclude the actual driver, not the catalog head. */
		(define referenced (filter sources (lambda (src)
			(and (not (equal? (source_alias src) (source_alias driver)))
				(not (empty_list? (qassoc_get columns (source_alias src) '())))))))
		(if (and (equal? (count referenced) 1) (source_is_unique_lookup? sources default_alias driver (car referenced) stages condition))
			(car referenced)
			nil))))

(define join_term_driver_equivalent (lambda (driver expr term)
	(match term
		'(op left right) (if (or (equal? op (quote equal?)) (equal? op (quote equal??)))
			(if (and (equal? expr left) (order_expr_belongs_to_source? driver right))
				right
				(if (and (equal? expr right) (order_expr_belongs_to_source? driver left)) left nil))
			nil)
		_ nil)))

(define order_expr_driver_equivalent (lambda (sources driver expr condition)
	(reduce (merge_unique (list
		(split_and_terms (coalesceNil condition true))
		(merge (map sources (lambda (src)
			(split_and_terms (coalesceNil (source_join_expr src) true)))))))
		(lambda (equivalent term)
			(coalesceNil equivalent (join_term_driver_equivalent driver expr term))) nil)))

(define scan_order_unique_lookup_sort_column (lambda (sources default_alias driver lookup expr stages condition)
	(begin
		(define driver_alias (source_alias driver))
		(define lookup_alias (source_alias lookup))
		(define probe_condition (lookup_probe_condition sources default_alias driver lookup condition))
		(define driver_cols (merge_unique (list
			(extract_columns_for_join_alias sources default_alias driver_alias probe_condition)
			(extract_columns_for_join_alias sources default_alias driver_alias expr)
			(list "$tx"))))
		(define lookup_filter_cols (extract_columns_for_join_alias sources default_alias lookup_alias probe_condition))
		(define lookup_map_cols (extract_columns_for_join_alias sources default_alias lookup_alias expr))
		(define filter_expr (list (quote lambda)
			(map lookup_filter_cols (lambda (col) (symbol (concat lookup_alias "." col))))
			(lower_column_expr_for_join sources default_alias probe_condition)))
		(define map_expr (list (quote lambda)
			(cons (quote __scan_acc) (map lookup_map_cols (lambda (col) (symbol (concat lookup_alias "." col)))))
			(lower_column_expr_for_join sources default_alias expr)))
		(define probe (compile_scan_plan (quote scan_order)
			(physical_query_tx_symbol)
			(source_table_expr_using stages lookup probe_condition)
			(cons (quote list) lookup_filter_cols)
			filter_expr
			(quoted_runtime_list '())
			(quoted_runtime_list '())
			0 0 1
			(cons (quote list) lookup_map_cols)
			map_expr
			nil true nil))
		(scan_order_sort_callback driver_cols
			(scan_order_sort_callback_symbols driver_cols '() probe)))))

(define scan_order_sort_column_for_join_driver (lambda (sources default_alias driver expr stages condition)
	(if (order_expr_belongs_to_source? driver expr)
		(scan_order_sort_column_for_alias driver expr)
		(begin
			(define equivalent (order_expr_driver_equivalent sources driver expr condition))
			(if (not (nil? equivalent))
				(scan_order_sort_column_for_alias driver equivalent)
				(begin
					(define lookup (order_expr_unique_lookup_source sources driver default_alias expr stages condition))
					(if (nil? lookup)
						(neumann_fail "build_queryplan" "ORDER BY requires a storage carrier")
						(scan_order_unique_lookup_sort_column sources default_alias driver lookup expr stages condition))))))))

(define scan_order_sort_columns_for_join_driver (lambda (sources default_alias driver order_items stages condition)
	(map (coalesceNil order_items '()) (lambda (item)
		(match item
			'(expr _dir) (scan_order_sort_column_for_join_driver sources default_alias driver expr stages condition)
			_ (neumann_fail "build_queryplan" "malformed ORDER BY item"))))))

/* An operand relation preserves its own ORDER/LIMIT barrier. It cannot
accept scan-order callbacks from an enclosing query like a native carrier. */
(define order_items_supported_by_join_driver? (lambda (sources default_alias driver order_items stages condition)
	(and (or (empty_list? order_items)
		(not (or (query_block? (source_relation driver))
			(union_block? (source_relation driver)))))
		(reduce (order_exprs order_items) (lambda (supported expr)
			(and supported (or
				(order_expr_belongs_to_source? driver expr)
				(not (nil? (order_expr_driver_equivalent sources driver expr condition)))
				(not (nil? (order_expr_unique_lookup_source sources driver default_alias expr stages condition)))))) true))))

(define split_order_items_for_join_driver (lambda (sources default_alias driver order_items stages condition accepted)
	(match (coalesceNil order_items '())
		(cons item rest) (if (order_items_supported_by_join_driver?
			sources default_alias driver (list item) stages condition)
			(split_order_items_for_join_driver sources default_alias driver rest stages condition (merge accepted (list item)))
			(list accepted order_items))
		_ (list accepted '()))))

/* Descending into another ordered scan is safe only when an outer prefix
separates its rows (or the current binding produces at most one row). Otherwise
repeated prefix values would restart the suffix and violate global ordering. */
/* A truth-filtered ordinary equality rejects NULL on both sides. This is
not the null-safe domain equality used for session and grouped bindings. */
(define order_prefix_column_nonnull? (lambda (src col condition)
	(or (source_storage_column_guaranteed_nonnull? src col)
		(reduce (split_and_terms condition) (lambda (found term)
			(or found (or
				/* An explicit row truth filter proves the distinguishing key
				non-NULL even when the declared UNIQUE key allows NULLs. */
				(match term
					'(not '(nil? expr)) (equal? (direct_column_name_for_alias src expr) col)
					_ false)
				(match (equality_term_operands term)
					'(left right) (or (equal? (direct_column_name_for_alias src left) col)
						(equal? (direct_column_name_for_alias src right) col))
					_ false)))) false))))

(define order_prefix_distinguishes_source_rows? (lambda (all_sources src default_alias items stages condition bound_sources)
	(or (source_is_unique_lookup_from_sources? all_sources default_alias bound_sources src stages condition nil false '())
		(reduce (unique_lookup_key_sets src (join_optimizer_source_stage stages src)) (lambda (unique keys)
			(or unique (and (not (empty_list? keys))
				(reduce keys (lambda (covered col)
					(and covered (or
						(join_optimizer_source_column_constant_bound? all_sources default_alias src col condition)
						(and (or (not (source_is_base_table? src))
							(order_prefix_column_nonnull? src col condition))
							(reduce (order_exprs items) (lambda (found expr)
								(or found (equal? (direct_column_name_for_alias src expr) col))) false))))) true)))) false))))

(define order_items_follow_join_tree_acc? (lambda (all_sources sources default_alias order_items stages condition bound_sources)
	(if (empty_list? order_items)
		true
		(if (empty_list? sources)
			false
			(begin
				(define parts (split_order_items_for_join_driver
					sources default_alias (car sources) order_items stages condition '()))
				(define current (nth parts 0))
				(define remaining (nth parts 1))
				(if (empty_list? current)
					(and (or
						(constant_scalar_or_presence_stage_output_source? stages (car sources))
						(source_unique_point_condition? (car sources)
							(combine_where condition (source_join_expr (car sources))))
						(and (not (empty_list? bound_sources))
							(source_is_unique_lookup_from_sources?
								all_sources default_alias bound_sources (car sources) stages condition nil false '())))
						(order_items_follow_join_tree_acc? all_sources (cdr sources) default_alias order_items stages condition
							(cons (car sources) bound_sources)))
					(and (or (empty_list? remaining)
						(order_prefix_distinguishes_source_rows? all_sources (car sources) default_alias
							current stages condition bound_sources))
						(order_items_follow_join_tree_acc? all_sources (cdr sources) default_alias remaining stages condition
							(cons (car sources) bound_sources)))))))))

(define order_items_follow_join_tree? (lambda (sources default_alias order_items stages condition)
	(order_items_follow_join_tree_acc? sources sources default_alias order_items stages condition '())))

(define order_dirs (lambda (order_items)
	(map (coalesceNil order_items '()) (lambda (item)
		(match item
			'(_expr dir) dir
			_ (neumann_fail "build_queryplan" "malformed ORDER BY item"))))))

(define physical_helper_column_declaration (lambda (name collation key computed)
	(list "Field" name "StorageField" nil "Type" "any" "RawType" "any"
		"Dimensions" '() "Null" true "Key" (if key "UNI" "") "Collation" collation
		"Extra" "" "Computed" computed "EnumValues" '())))

(define physical_helper_declarations (lambda (columns key_name keys)
	(list "columns" columns "constraints"
		(list "Unique" (if (empty_list? keys) '() (list (list "Id" key_name "Cols" keys))) "ForeignKeys" '())
		"storage_address" nil "references" '())))

(define prejoin_source_declarations (lambda (block fields)
	(begin
		(define sources (qb_sources block))
		(define selected (prejoin_columns_by_alias block fields))
		(define keys (merge (map sources (lambda (source)
			(map (prejoin_primary_key_columns source) (lambda (column)
				(physical_helper_column_declaration
					(prejoin_column_name sources (source_alias source) column)
					(source_column_order_collation source column) true false)))))))
		(define projections (merge (map sources (lambda (source)
			(map (filter (qassoc_get selected (source_alias source) '()) (lambda (column)
				(not (contains? (prejoin_primary_key_columns source) column))))
				(lambda (column)
					(physical_helper_column_declaration
						(prejoin_column_name sources (source_alias source) column)
						(source_column_order_collation source column) false true)))))))
		(physical_helper_declarations (merge (list keys projections)) "rows" (prejoin_primary_key_names sources)))))

(define group_stage_source_aggregates (lambda (stage)
	(begin
		(define keys (if (empty_list? (gs_keys stage)) '(1) (gs_keys stage)))
		(define condition (coalesceNil (qassoc_get (gs_facts stage) 'condition true) true))
		(if (and (not (qassoc_get (gs_facts stage) 'preserve_empty_domain false))
			(not (scalar_value_stage? stage))
			(and (not (equal? keys '(1))) (not (equal? condition true))))
			(dedupe_aggregates_by_col (merge (list (gs_aggregates stage) (list aggregate_count_descriptor))))
			(gs_aggregates stage)))))

/* Only a bound character declaration can select the native text index.
Other values retain their generic storage and comparison contract. */
(define group_text_key? (lambda (stage expr)
	(not (nil? (find (qassoc_get (gs_facts stage) 'group-value-collations '())
		(lambda (entry) (and (equal? (count entry) 3)
			(sql_pad_space_character_type? (nth entry 2))
			(expression_equal? (canonical_column_expr_for_alias (group_stage_input_alias stage) (car entry)) expr))) nil)))))

(define group_operand_collation (lambda (stage expr)
	(runtime_group_value_collation (gs_input stage)
		(qassoc_get (gs_facts stage) 'group-value-collations '()) expr)))

(define group_stage_source_declarations (lambda (stage)
	(begin
		(define input (gs_input stage))
		(define keys (if (empty_list? (gs_keys stage)) '(1) (gs_keys stage)))
		(define names (group_key_cols keys))
		(define aggregates (group_stage_source_aggregates stage))
		(define columns (merge (list
			(map (zip names keys) (lambda (entry)
				(physical_helper_column_declaration (car entry)
					(group_operand_collation stage (cadr entry)) true false)))
			(map aggregates (lambda (aggregate)
				(physical_helper_column_declaration (aggregate_col_name_using input aggregate)
					(physical_expr_collation input (car aggregate)) false
					(not (or (query_block? input) (union_block? input)))))))))
		(physical_helper_declarations (merge (list columns (group_stage_source_order_columns stage))) "group" names))))

(define group_stage_source_order_columns (lambda (stage)
	(begin
		(define input (gs_input stage))
		(define alias (group_stage_input_alias stage))
		(define table_name (group_stage_cache_relation stage))
		(define keys (if (empty_list? (gs_keys stage)) '(1) (gs_keys stage)))
		(define names (group_key_cols keys))
		(define aggregates (group_stage_source_aggregates stage))
		(define order_items (coalesceNil (gs_order stage) '()))
		(define resolved (map order_items (lambda (item)
			(canonical_column_expr_for_alias alias (car item)))))
		(define key_index (make_group_key_index keys resolved))
		(map (merge_unique (map (produceN (count order_items)) (lambda (index)
			(begin
				(define expression (replace_group_order_expr_indexed input alias table_name keys names aggregates key_index
					(car (nth order_items index)) (nth resolved index)))
				(if (direct_group_order_expr? expression) '() (list expression))))))
			(lambda (expression)
				(physical_helper_column_declaration (group_computed_order_col_name expression) "utf8mb4" false true))))))

(define source_column_order_collation (lambda (src col)
	(if (not (source_is_base_table? src)) "bin"
		(begin
			(define meta (find (source_columns src) (lambda (candidate) (equal? (sql_column_storage_name candidate) col)) nil))
			(if (nil? meta) "bin"
				(begin
					(define collation (meta "Collation"))
					(if (or (nil? collation) (equal? collation "")) "bin" collation)))))))

/* Preserve value provenance before physical helper columns replace the input.
Aggregate wrappers carry the input value's collation; explicit ORDER BY COLLATE
callbacks remain authoritative. Numeric aggregate results ignore string collation. */
(define physical_expr_collation_source (lambda (input expr)
	(match expr
		((symbol aggregate) value _reduce _neutral) (physical_expr_collation_source input value)
		((symbol aggregate) value _reduce _neutral _finalize) (physical_expr_collation_source input value)
		((symbol get_column) tblvar ignorecase col col_ignorecase)
		(begin
			(define sources (canonical_helper_sources input))
			(define alias (resolve_column_alias tblvar (if (empty_list? sources) nil (source_alias (car sources)))))
			(define src (find sources (lambda (candidate)
				(source_alias_matches? candidate (source_alias candidate) alias ignorecase)) nil))
			(if (nil? src) nil (list src (resolve_physical_column_name src col col_ignorecase))))
		_ nil)))

(define physical_expr_collation (lambda (input expr)
	(match (physical_expr_collation_source input expr)
		'(src col) (source_column_order_collation src col)
		_ "bin")))

/* The bound source owns the operand's collation at compilation. Retain only
that scalar in executable code, never a quoted copy of its catalog snapshot. */
(define physical_column_collation_expr (lambda (input expr)
	(physical_expr_collation input expr)))

(define canonical_order_relation (lambda (dir collation)
	(if (or (equal? dir <) (equal? dir >))
		(collate collation (equal? dir >))
		dir)))

(define order_relations_default (lambda (order_items)
	(map (coalesceNil order_items '()) (lambda (item)
		(match item
			'(_expr dir) (canonical_order_relation dir "bin")
			_ (neumann_fail "build_queryplan" "malformed ORDER BY item"))))))

/* Resolve implicit SQL directions to canonical callbacks while source metadata
is still available. Explicit COLLATE and user callbacks pass through intact. */
(define order_relations_for_source (lambda (src order_items)
	(map (coalesceNil order_items '()) (lambda (item)
		(match item
			'(expr dir) (canonical_order_relation dir
				(match expr
					((symbol get_column) tblvar tbl_ignorecase _col _col_ignorecase)
					(if (source_alias_matches? src (source_alias src) tblvar tbl_ignorecase)
						(source_column_order_collation src (order_column_for_alias src expr))
						"bin")
					((quote get_column) tblvar tbl_ignorecase _col _col_ignorecase)
					(if (source_alias_matches? src (source_alias src) tblvar tbl_ignorecase)
						(source_column_order_collation src (order_column_for_alias src expr))
						"bin")
					_ "bin"))
			_ (neumann_fail "build_queryplan" "malformed ORDER BY item"))))))

(define order_expr_belongs_to_source? (lambda (src expr)
	(match expr
		((symbol scalar_first_probe) stage _requested_col)
		(reduce (qassoc_get (gs_facts stage) (quote lookup-keys) '()) (lambda (local key)
			(and local (order_expr_belongs_to_source? src key))) true)
		((symbol scalar_first_probe) stage _requested_col _stages)
		(reduce (qassoc_get (gs_facts stage) (quote lookup-keys) '()) (lambda (local key)
			(and local (order_expr_belongs_to_source? src key))) true)
		((quote scalar_first_probe) stage requested_col)
		(order_expr_belongs_to_source? src (list (quote scalar_first_probe) stage requested_col))
		((quote scalar_first_probe) stage requested_col stages)
		(order_expr_belongs_to_source? src (list (quote scalar_first_probe) stage requested_col stages))
		((symbol scalar_aggregate_probe) stage _requested_col)
		(reduce (qassoc_get (gs_facts stage) (quote lookup-keys) '()) (lambda (local key)
			(and local (order_expr_belongs_to_source? src key))) true)
		((quote scalar_aggregate_probe) stage requested_col)
		(order_expr_belongs_to_source? src (list (quote scalar_aggregate_probe) stage requested_col))
		((symbol scalar_cardinality_probe) stage _requested_col)
		(reduce (qassoc_get (gs_facts stage) (quote lookup-keys) '()) (lambda (local key)
			(and local (order_expr_belongs_to_source? src key))) true)
		((quote scalar_cardinality_probe) stage requested_col)
		(order_expr_belongs_to_source? src (list (quote scalar_cardinality_probe) stage requested_col))
		((symbol get_column) tblvar tbl_ignorecase _col _col_ignorecase) (source_alias_matches? src (source_alias src) tblvar tbl_ignorecase)
		((quote get_column) tblvar tbl_ignorecase _col _col_ignorecase) (source_alias_matches? src (source_alias src) tblvar tbl_ignorecase)
		(cons _head tail) (reduce tail (lambda (ok item) (and ok (order_expr_belongs_to_source? src item))) true)
		_ true)))

(define order_items_belong_to_source? (lambda (src order_items)
	(reduce (coalesceNil order_items '()) (lambda (ok item)
		(and ok (match item
			'(expr _dir) (order_expr_belongs_to_source? src expr)
			_ false)))
		true)))

(define lower_grouped_scalar_top_expr (lambda (stage)
	(begin
		(define alias (group_stage_input_alias stage))
		(define keys (if (empty_list? (gs_keys stage)) '(1) (gs_keys stage)))
		(define ags (gs_aggregates stage))
		(define key_names (group_key_cols keys))
		(define cache (group_stage_cache stage))
		(define schema (group_cache_schema cache))
		(define grouptbl (group_cache_relation cache))
		(define group_src (list grouptbl schema grouptbl false nil nil))
		(define value_expr (replace_group_expr (gs_input stage) alias grouptbl keys key_names stage (first_projection_expr (gs_output stage))))
		(define replaced_order (map (coalesceNil (gs_order stage) '()) (lambda (item)
			(match item '(expr dir) (list (replace_group_order_expr (gs_input stage) alias grouptbl keys key_names stage expr) (canonical_order_relation dir (physical_expr_collation (gs_input stage) expr)))))))
		(define session_filter (group_stage_session_filter_expr stage grouptbl keys key_names))
		(define filtercols (extract_columns_for_alias group_src session_filter))
		(define ordercols (order_cols_for_alias group_src replaced_order))
		(define valuecols (extract_columns_for_alias group_src value_expr))
		(compile_scan_plan (quote scan_order)
			(physical_query_tx_symbol)
			(list (quote table) schema false grouptbl false (quote tx))
			(cons (quote list) filtercols)
			(list (quote lambda)
				(map filtercols (lambda (col) (symbol (concat grouptbl "." col))))
				(lower_column_expr_for_alias group_src session_filter))
			(cons (quote list) ordercols)
			(cons (quote list) (order_relations_for_source group_src replaced_order))
			0
			0
			1
			(cons (quote list) valuecols)
			(scan_mapreduce_expr
				(map valuecols (lambda (col) (symbol (concat grouptbl "." col))))
				(scalar_once_reduce_first)
				(lower_column_expr_for_alias group_src value_expr))
			nil
			false))))

(define lower_union_count_branch_expr (lambda (branch)
	(begin
		(if (not (union_count_branch_supported? branch))
			(neumann_fail "build_queryplan" "COUNT over UNION currently supports simple single-source branches")
			true)
		(define src (car (qb_sources branch)))
		(define alias (source_alias src))
		(define condition (combine_where (qb_where branch) (source_join_expr src)))
		(define filtercols (extract_columns_for_alias src condition))
		(compile_scan_plan (quote scan)
			(physical_query_tx_symbol)
			(source_scan_table_expr src condition)
			(cons (quote list) filtercols)
			(list (quote lambda)
				(map filtercols (lambda (col) (symbol (concat alias "." col))))
				(lower_column_expr_for_alias src condition))
			(list (quote list))
			(scan_mapreduce_expr '() (quote +) 1)
			0
			(quote +)
			false))))

(define lower_union_count_expr (lambda (block)
	(if (not (equal? (union_mode block) (quote all)))
		(neumann_fail "build_queryplan" "COUNT over UNION currently supports UNION ALL only")
		(cons (quote +) (map (union_branches block) lower_union_count_branch_expr)))))

(define driver_membership_probe_branch_expr (lambda (sources default_alias branch probe)
	(begin
		(if (not (and (query_block? branch) (single_real_source? (qb_sources branch))))
			(neumann_fail "build_queryplan" "driver membership probe expects simple query-block branches")
			true)
		(define src (single_real_source (qb_sources branch)))
		(if (not (source_is_base_table? src))
			(neumann_fail "build_queryplan" "driver membership probe expects base table branches")
			true)
		(define rhs_expr (query_block_first_expr branch))
		(define condition (combine_where (qb_where branch) (source_join_expr src)))
		(define filtercols (merge_unique (list
			(extract_columns_for_alias src condition)
			(extract_columns_for_alias src rhs_expr))))
		(define lowered_condition (list (quote and)
			(lower_column_expr_for_alias src condition)
			(list (quote equal??)
				(lower_column_expr_for_alias src rhs_expr)
				(lower_column_expr_for_join sources default_alias probe))))
		(compile_scan_plan (quote scan)
			(physical_query_tx_symbol)
			(source_scan_table_expr src condition)
			(cons (quote list) filtercols)
			(list (quote lambda)
				(map filtercols (lambda (col) (symbol (concat (source_alias src) "." col))))
				lowered_condition)
			(list (quote list))
			(scan_mapreduce_expr '() (quote +) 1)
			0
			(quote +)
			false))))

/* A complex decorrelated membership domain cannot be reconstructed as one raw
scan, but its canonical group cache already represents the complete query-block
semantics. Probe that carrier by its canonical keys and boolean aggregate value.
This adds a consumer for the existing cache; it does not introduce a second
cache identity or a logical fallback. */
(define lower_driver_membership_cache_probe_expr (lambda (sources default_alias stage)
	(begin
		(define keys (gs_keys stage))
		(define lookup_keys (qassoc_get (gs_facts stage) (quote lookup-keys) '()))
		(if (not (equal? (count keys) (count lookup_keys)))
			(neumann_fail "build_queryplan" "cached driver membership probe key/domain mismatch")
			true)
		(define key_names (group_key_cols keys))
		(define value_col (group_stage_aggregate_column stage (car (gs_aggregates stage))))
		(define filtercols (merge_unique (list key_names (list value_col))))
		(define key_terms (map (produceN (count keys)) (lambda (i)
			(list (quote equal??)
				(symbol (nth key_names i))
				(lower_column_expr_for_join sources default_alias (nth lookup_keys i))))))
		(define filter_condition (combine_where_terms
			(cons (stage_recset_value_filter_term stage value_col) key_terms)
			true))
		(define raw_input (gs_input stage))
		(define stamped_catalog (qassoc_get (gs_facts stage) (quote stage_catalog) '()))
		(define stage_catalog (lowering_catalog_rebind (group_stage_lowering_catalog stage)
			(stage_catalog_with_nested
				(merge_stage_catalogs (list stamped_catalog (nested_stage_catalog stage)
					(if (query_block? raw_input) (query_block_stage_catalog raw_input) '()))))))
		(list (quote begin)
			(if (invocation_group_stage? stage_catalog stage) true
				(lower_group_stage_prepare_using stage_catalog stage_catalog stage true nil))
			(compile_scan_plan (quote scan_exists)
				(physical_query_tx_symbol)
				(group_stage_table_expr (group_stage_lowering_catalog stage) stage)
				(cons (quote list) filtercols)
				(list (quote lambda)
					(map filtercols symbol)
					filter_condition))))))

/* driver_membership_probe markers reach physical lowering through two
routes: as a WHERE-term (stripped by driver_membership_for_source, built via
recset_project_join_expr_for_membership) and, when the probed value feeds
directly into a projected column or a further expression (e.g. a derived
table's own boolean field), as a value embedded anywhere in an expression
tree -- dispatched here, straight from lower_column_expr_for_alias_in_context
/lower_column_expr_for_join_in_context. A simple raw domain keeps the cheaper
direct scan_exists path. A complex decorrelated domain probes its prepared
canonical cache instead, because reconstructing only part of its query tree
would lose nested-stage and join semantics. */
(define lower_driver_membership_probe_expr (lambda (sources default_alias stage probe)
	(begin
		(define input (gs_input stage))
		(if (union_block? input)
			(list (quote >)
				(cons (quote +) (map (union_branches input) (lambda (branch)
					(driver_membership_probe_branch_expr sources default_alias branch probe))))
				0)
			(begin
				(define input_src (recset_domain_source input))
				(if (nil? input_src)
					(lower_driver_membership_cache_probe_expr sources default_alias stage)
					(begin
						(define lookup_keys (qassoc_get (gs_facts stage) (quote lookup-keys) '()))
						(define keys (if (empty_list? lookup_keys) '() (gs_keys stage)))
						(if (not (equal? (count keys) (count lookup_keys)))
							(neumann_fail "build_queryplan" "driver membership probe key/domain mismatch")
							true)
						(define condition (if (query_block? input)
							(combine_where (qb_where input) (source_join_expr input_src))
							(coalesceNil (qassoc_get (gs_facts stage) (quote condition) true) true)))
						/* Session coordinates identify the domain even when NULL. Genuine
						row correlations retain ordinary SQL equality. */
						(define key_terms (scalar_first_probe_key_terms
							sources default_alias input_src keys lookup_keys false))
						(define filtercols (merge_unique (list
							(extract_columns_for_alias input_src condition)
							(merge_unique (map keys (lambda (key) (extract_columns_for_alias input_src key)))))))
						(define lookup_parts (direct_exact_scan_lookup_parts
							sources default_alias input_src condition keys lookup_keys))
						(if (nil? lookup_parts)
							(compile_scan_plan (quote scan_exists)
								(physical_query_tx_symbol)
								(source_scan_table_expr input_src condition)
								(cons (quote list) filtercols)
								(list (quote lambda)
									(map filtercols (lambda (col) (symbol (concat (source_alias input_src) "." col))))
									(cons (quote and)
										(cons (lower_column_expr_for_alias input_src condition) key_terms))))
							(compiled_scan_lookup_expr
								(physical_query_tx_symbol)
								(source_scan_table_expr input_src condition)
								(nth lookup_parts 0)
								(nth lookup_parts 1)
								"exists"
								'()
								nil)))))))))

(define lower_dml_driver_membership_probe_expr (lambda (sources default_alias _fallback_schema stage _probe)
	(begin
		(define keys (gs_keys stage))
		(define lookup_keys (qassoc_get (gs_facts stage) (quote lookup-keys) '()))
		(if (< (count keys) (count lookup_keys))
			(neumann_fail "build_queryplan" "DML membership probe key/domain mismatch")
			true)
		(define key_names (group_key_cols keys))
		(define filter_key_names (map (produceN (count lookup_keys)) (lambda (i) (nth key_names i))))
		(define key_terms (map (produceN (count lookup_keys)) (lambda (i)
			(list (quote equal??)
				(symbol (nth key_names i))
				(lower_column_expr_for_join sources default_alias (nth lookup_keys i))))))
		(define read (compile_scan_plan (quote scan_exists)
			(physical_query_tx_symbol)
			(group_stage_table_expr (group_stage_lowering_catalog stage) stage)
			(cons (quote list) filter_key_names)
			(list (quote lambda)
				(map filter_key_names symbol)
				(if (empty_list? key_terms) true (cons (quote and) key_terms)))))
		read)))

(define direct_column_name_for_alias (lambda (src expr)
	(match expr
		((symbol get_column) tblvar tbl_ignorecase col col_ignorecase) (if (source_alias_matches? src (source_alias src) tblvar tbl_ignorecase)
			(resolve_physical_column_name src col col_ignorecase)
			nil)
		((quote get_column) tblvar tbl_ignorecase col col_ignorecase) (direct_column_name_for_alias src (list (quote get_column) tblvar tbl_ignorecase col col_ignorecase))
		_ nil)))

(define driver_membership_probe_term (lambda (expr)
	(match expr
		((symbol driver_membership_probe) stage probe) (list stage probe)
		((quote driver_membership_probe) stage probe) (list stage probe)
		_ nil)))

/* EXISTS is two-valued, so a top-level NOT around its physical membership
marker is an exact set complement. Do not recognize membership/NOT IN stages
here: their UNKNOWN rows are in neither SQL truth set. */
(define find_single_driver_membership_probe_term (lambda (expr)
	(begin
		(define direct (driver_membership_probe_term expr))
		(if (not (nil? direct))
			direct
			(match expr
				(cons _head tail) (begin
					(define found (filter (map tail find_single_driver_membership_probe_term)
						(lambda (item) (not (nil? item)))))
					(if (single_source? found) (car found) nil))
				_ nil)))))

(define driver_membership_positive_guard_expr? (lambda (marker expr)
	(if (equal? (driver_membership_probe_term expr) marker)
		true
		(if (driver_membership_nil_guard? (nth marker 1) expr)
			true
			(match expr
				(cons head tail) (if (or (equal? head (quote and)) (equal? head (symbol "and")))
					(reduce tail (lambda (valid item)
						(and valid (driver_membership_positive_guard_expr? marker item))) true)
					false)
				_ false)))))

(define negated_driver_membership_probe_term (lambda (expr)
	(match expr
		((symbol not) inner) (begin
			(define marker (find_single_driver_membership_probe_term inner))
			(if (and (not (nil? marker))
				(and (presence_probe_stage? (car marker))
					(driver_membership_positive_guard_expr? marker inner))) marker nil))
		((quote not) inner) (begin
			(define marker (find_single_driver_membership_probe_term inner))
			(if (and (not (nil? marker))
				(and (presence_probe_stage? (car marker))
					(driver_membership_positive_guard_expr? marker inner))) marker nil))
		_ nil)))

(define driver_membership_nil_guard? (lambda (probe expr)
	(match expr
		((symbol not) ((symbol nil?) guarded)) (equal? guarded probe)
		((quote not) ((quote nil?) guarded)) (equal? guarded probe)
		((symbol not) ((quote nil?) guarded)) (equal? guarded probe)
		((quote not) ((symbol nil?) guarded)) (equal? guarded probe)
		_ false)))

(define driver_membership_for_source (lambda (src condition)
	(reduce (split_and_terms (coalesceNil condition true)) (lambda (found term)
		(if (not (nil? found))
			found
			(begin
				(define probe_term (driver_membership_probe_term term))
				(if (nil? probe_term)
					nil
					(begin
						(define probe_col (direct_column_name_for_alias src (nth probe_term 1)))
						(if (nil? probe_col)
							nil
							(list (nth probe_term 0) (nth probe_term 1) probe_col term)))))))
		nil)))

(define strip_driver_membership_for_source (lambda (src condition membership)
	(if (nil? membership)
		condition
		(begin
			(define probe (nth membership 1))
			(define marker_term (nth membership 3))
			(combine_where_terms
				(filter (split_and_terms (coalesceNil condition true)) (lambda (term)
					(and (not (equal? term marker_term))
						(not (driver_membership_nil_guard? probe term)))))
				true)))))

(define driver_membership_formula_terms_for_source (lambda (src condition)
	(filter (map (split_and_terms (coalesceNil condition true)) (lambda (term)
		(begin
			(define positive (driver_membership_probe_term term))
			(define negative (negated_driver_membership_probe_term term))
			(define marker (coalesceNil positive negative))
			(if (or (nil? marker) (not (presence_probe_stage? (car marker))))
				nil
				(begin
					(define probe_col (direct_column_name_for_alias src (nth marker 1)))
					(if (nil? probe_col)
						nil
						(list (nth marker 0) (nth marker 1) probe_col term (not (nil? negative)))))))))
		(lambda (item) (not (nil? item))))))

(define strip_driver_membership_formula_terms (lambda (condition terms)
	(combine_where_terms
		(filter (split_and_terms (coalesceNil condition true)) (lambda (term)
			(not (reduce terms (lambda (matched formula_term)
				(or matched (equal? term (nth formula_term 3)))) false))))
		true)))

(define recset_project_join_branch_parts (lambda (branch)
	(if (or (not (and (query_block? branch) (single_source? (qb_sources branch))))
		(not (empty_list? (qb_stages branch))))
		nil
		(begin
			(define src (car (qb_sources branch)))
			(define source_col (if (source_is_base_table? src)
				(direct_column_name_for_alias src (query_block_first_expr branch))
				nil))
			(if (nil? source_col) nil (list src source_col))))))

(define candidate_recset_local_condition (lambda (sources default_alias alias terms include_constants)
	(combine_where_terms
		(filter terms (lambda (term)
			(begin
				(define aliases (join_hypergraph_expr_aliases
					default_alias (source_aliases sources) term))
				(or (and include_constants (empty_list? aliases))
					(and (single_source? aliases) (equal? (car aliases) alias))))))
		true)))

(define candidate_recset_edge_columns (lambda (sources default_alias from_src to_src terms)
	(reduce terms (lambda (columns term)
		(begin
			(define aliases (join_hypergraph_expr_aliases
				default_alias (source_aliases sources) term))
			(if (and (equal? (count aliases) 2)
				(and (contains? aliases (source_alias from_src))
					(contains? aliases (source_alias to_src))))
				(match term
					'(op left right) (if (or (equal? op (quote equal?)) (equal? op (quote equal??)))
						(begin
							(define from_left (direct_column_name_for_alias from_src left))
							(define to_right (direct_column_name_for_alias to_src right))
							(define from_right (direct_column_name_for_alias from_src right))
							(define to_left (direct_column_name_for_alias to_src left))
							(if (and (not (nil? from_left)) (not (nil? to_right)))
								(list (append (car columns) from_left) (append (cadr columns) to_right))
								(if (and (not (nil? from_right)) (not (nil? to_left)))
									(list (append (car columns) from_right) (append (cadr columns) to_left))
									columns)))
						columns)
					_ columns)
				columns))) (list '() '()))))

(define candidate_recset_filter_source (lambda (src input condition)
	(begin
		(define alias (source_alias src))
		(define cols (extract_columns_for_alias src condition))
		(compile_scan_plan (quote scan_recset)
			(physical_query_tx_symbol)
			input
			(cons (quote list) cols)
			(list (quote lambda)
				(map cols (lambda (col) (scan_callback_symbol_for_alias alias col)))
				(lower_column_expr_for_alias src condition))))))

(define candidate_recset_join_chain (lambda (sources default_alias remaining terms current_src current_recset)
	(match remaining
		(cons next_src rest) (begin
			(define edge_columns (candidate_recset_edge_columns
				sources default_alias current_src next_src terms))
			(if (empty_list? (car edge_columns))
				nil
				(begin
					(define projected (list (quote recset_project_join)
						(physical_query_tx_symbol)
						current_recset
						(quoted_runtime_list (car edge_columns))
						(source_table_expr next_src)
						(quoted_runtime_list (cadr edge_columns))))
					(define local_condition (candidate_recset_local_condition
						sources default_alias (source_alias next_src) terms false))
					(candidate_recset_join_chain sources default_alias rest terms next_src
						(candidate_recset_filter_source next_src projected local_condition)))))
		_ (list current_src current_recset))))

(define joined_candidate_recset_branch_carrier (lambda (branch)
	(if (not (candidate_recset_branch_supported? branch))
		nil
		(begin
			(define sources (qb_sources branch))
			(define tree (query_block_join_plan branch sources))
			(define ordered_sources (join_optimizer_sources_for_order
				sources (join_optimizer_tree_aliases tree)))
			(define first_src (car ordered_sources))
			(define default_alias (qassoc_get (qb_facts branch)
				(quote default_alias) (source_alias (car sources))))
			(define terms (candidate_recset_branch_terms branch tree))
			(define initial_condition (candidate_recset_local_condition
				sources default_alias (source_alias first_src) terms true))
			(define initial_recset (candidate_recset_filter_source
				first_src (source_table_expr first_src) initial_condition))
			(define joined (candidate_recset_join_chain sources default_alias
				(cdr ordered_sources) terms first_src initial_recset))
			(if (or (nil? joined) (nil? (cadr joined)))
				nil
				(begin
					(define output_src (car joined))
					(define output_col (direct_column_name_for_alias
						output_src (query_block_first_expr branch)))
					(if (nil? output_col) nil
						(list output_src output_col (cadr joined)))))))))

(define candidate_recset_branch_carrier (lambda (branch keys_only)
	(if (> (count (qb_sources branch)) 1)
		(joined_candidate_recset_branch_carrier branch)
		(match (recset_project_join_branch_parts branch)
			'(src source_col) (begin
				(define alias (source_alias src))
				(define condition (combine_where (qb_where branch) (source_join_expr src)))
				(define filtercols (extract_columns_for_alias src condition))
				(list src source_col
					(apply compile_scan_plan (merge (list (quote scan_recset)
						(physical_query_tx_symbol)
						(source_table_expr src)
						(cons (quote list) filtercols)
						(list (quote lambda)
							(map filtercols (lambda (col) (symbol (concat alias "." col))))
							(lower_column_expr_for_alias src condition)))
						(if keys_only (list (quoted_runtime_list (list source_col))) '())))))
			_ nil))))

/* UNION commutes with key projection only when every branch supplies the
same physical source and key. A shared carrier then needs one target projection
and remains eligible for ordered key access. Different sources or columns must
project independently before their target row identities can be combined. */
(define candidate_recset_union_parts (lambda (carriers)
	(begin
		(define first (car carriers))
		(define relation (source_table_expr (car first)))
		(define column (cadr first))
		(if (reduce (cdr carriers) (lambda (same item)
			(and same (equal? relation (source_table_expr (car item)))
				(equal? column (cadr item)))) true)
			(list relation column
				(if (single_source? carriers) (nth first 2)
					(list (quote recset_union) (physical_query_tx_symbol)
						(cons (quote list) (map carriers (lambda (item) (nth item 2)))))))
			nil))))

(define union_candidate_carriers (lambda (input)
	(begin
		/* Both lookup and join consume only the source key. Keep row
		identities throughout a mixed union with a joined branch. */
		(define project_keys (reduce (union_branches input) (lambda (simple branch)
			(and simple (single_source? (qb_sources branch)))) true))
		(define carriers (map (union_branches input) (lambda (branch)
			(candidate_recset_branch_carrier branch project_keys))))
		(if (or (empty_list? carriers) (reduce carriers
			(lambda (missing item) (or missing (nil? item))) false))
			nil carriers))))

(define membership_driver_key_unique? (lambda (src column)
	(and (source_is_base_table? src) (planner_columns_unique? src (list column)))))

(define project_union_candidate_carriers (lambda (src input target_col)
	(begin
		(define carriers (union_candidate_carriers input))
		(if (nil? carriers) nil
			(begin
				(define project (lambda (item)
					(list (quote recset_project_join) (physical_query_tx_symbol)
						(nth item 2) (quoted_runtime_list (list (cadr item)))
						(source_table_expr src) (quoted_runtime_list (list target_col)))))
				/* Only a unique target bounds the new ordered seek population
				by the input keys. Keep the existing branch projections for
				one-to-many targets whose fanout can exceed that estimate. */
				(define shared (if (membership_driver_key_unique? src target_col)
					(candidate_recset_union_parts carriers) nil))
				(if (nil? shared)
					(list (quote recset_union) (physical_query_tx_symbol)
						(cons (quote list) (map carriers project)))
					(project shared)))))))

/* Build the exact, query-local membership subset for one ordered driver batch.
The forward projection limits the candidate relation before its predicate is
evaluated; the reverse projection returns matching keys to the driver table.
The final intersection is required because a repeated driver key may project
rows outside the current batch. */
(define batch_membership_branch_expr (lambda (target_src branch target_col batch_expr)
	(match (recset_project_join_branch_parts branch)
		'(src source_col) (begin
			(define alias (source_alias src))
			(define condition (combine_where (qb_where branch) (source_join_expr src)))
			(define filtercols (extract_columns_for_alias src condition))
			(define source_candidates (list (quote recset_project_join)
				(physical_query_tx_symbol)
				batch_expr
				(quoted_runtime_list (list target_col))
				(source_table_expr src)
				(quoted_runtime_list (list source_col))))
			(define source_matches (compile_scan_plan (quote scan_recset)
				(physical_query_tx_symbol)
				source_candidates
				(cons (quote list) filtercols)
				(list (quote lambda)
					(map filtercols (lambda (col) (symbol (concat alias "." col))))
					(lower_column_expr_for_alias src condition))))
			(list (quote recset_intersect)
				(physical_query_tx_symbol)
				(cons (quote list) (list
					batch_expr
					(list (quote recset_project_join)
						(physical_query_tx_symbol)
						source_matches
						(quoted_runtime_list (list source_col))
						(source_table_expr target_src)
						(quoted_runtime_list (list target_col)))))))
		_ nil)))

/* A batch projection binds every decorrelated domain key. Driver columns
travel through the forward/reverse join; keys owned by an enclosing scan or
session remain exact filters on the candidate relation. A driver-dependent
computed key cannot be evaluated on candidate rows and makes this alternative
infeasible instead of silently dropping that key. */
/* Both projection directions share the same complete positional domain proof.
Computed driver keys remain infeasible; enclosing/session keys stay exact RHS
filters. Neither direction stores invocation bindings in a shared cache. */
(define batch_membership_base_parts (lambda (target_src stage target_col)
	(begin
		(define input (gs_input stage))
		(define src (recset_domain_source input))
		(define keys (gs_keys stage))
		(define lookup (qassoc_get (gs_facts stage) (quote lookup-keys) '()))
		(if (or (nil? src) (not (equal? (count keys) (count lookup)))) nil
			(begin
				(define parts (map (produceN (count keys)) (lambda (idx)
					(begin
						(define source_col (direct_column_name_for_alias src (nth keys idx)))
						(define driver_col (direct_column_name_for_alias target_src (nth lookup idx)))
						(if (or (nil? source_col)
							(and (nil? driver_col) (expr_refs_sources? nil (list target_src) (nth lookup idx)))) nil
							(list source_col driver_col (if (nil? driver_col)
								(list (quote equal??) (nth keys idx) (nth lookup idx)) true)))))))
				(if (contains? parts nil) nil
					(begin
						(define joins (filter parts (lambda (part) (not (nil? (cadr part))))))
						(if (not (contains? (map joins cadr) target_col)) nil
							(list src joins (combine_where_terms (cons
								(if (query_block? input) (combine_where (qb_where input) (source_join_expr src))
									(coalesceNil (qassoc_get (gs_facts stage) (quote condition) true) true))
								(map parts (lambda (part) (nth part 2)))) true)
								(map (filter parts (lambda (part) (nil? (cadr part)))) car))))))))))

(define batch_membership_base_expr (lambda (target_src stage target_col batch_expr source_first)
	(match (batch_membership_base_parts target_src stage target_col)
		'(src joins condition bound_cols) (begin
			(define filtercols (extract_columns_for_alias src condition))
			(define source_candidates (if source_first (source_table_expr src)
				(list (quote recset_project_join) (physical_query_tx_symbol) batch_expr
					(quoted_runtime_list (map joins cadr)) (source_table_expr src)
					(quoted_runtime_list (map joins car)))))
			(define source_matches (compile_scan_plan (quote scan_recset)
				(physical_query_tx_symbol) source_candidates (cons (quote list) filtercols)
				(list (quote lambda)
					(map filtercols (lambda (col) (symbol (concat (source_alias src) "." col))))
					(lower_column_expr_for_alias src condition))))
			(list (quote recset_intersect) (physical_query_tx_symbol)
				(cons (quote list) (list batch_expr
					(list (quote recset_project_join) (physical_query_tx_symbol) source_matches
						(quoted_runtime_list (map joins car)) (source_table_expr target_src)
						(quoted_runtime_list (map joins cadr)))))))
		_ nil)))

/* A dense key projection must pay its target traversal, not pretend every
key denotes one row. Bounds owned by an enclosing scan can instead be applied
before projection. Use the strongest individual NDV, not a product which would
assume independent correlated columns. All decision inputs are scalar guards. */
(define membership_projection_column_distinct (lambda (src col planning_session)
	(begin
		(define stats (planner_column_statistics src col))
		(define distinct (qassoc_get stats (quote distinct) nil))
		(planner_record_guard_condition
			(list (quote and)
				(list (quote equal?) (list (quote planner_column_distinct_estimate)
					(planner_quoted_value src) col) distinct)
				(list (quote equal?) (list (quote qassoc_get)
					(list (quote planner_column_statistics) (planner_quoted_value src) col)
					(quoted_runtime_list (quote distinct_source)) nil)
					(planner_quoted_value (qassoc_get stats (quote distinct_source) nil)))) planning_session "cost")
		(if (equal? (qassoc_get stats (quote distinct_source) nil) (quote fallback_row_count))
			1 (max 1 (coalesceNil distinct 1))))))

(define membership_prefiltered_projection_work (lambda (target_src membership driver_rows facts planning_session)
	(match (batch_membership_base_parts target_src (car membership) (nth membership 2))
		'(src joins condition bound_cols) (begin
			(define rows (planner_source_row_count src))
			(if (or (not (number? rows)) (or (not (number? driver_rows))
				(or (empty_list? bound_cols) (expr_refs_sources? nil (list target_src) condition)))) facts
				(begin
					(planner_record_source_row_count_guard src rows planning_session)
					(planner_record_source_row_count_guard target_src
						(planner_source_row_count target_src) planning_session)
					(define join_distinct (reduce joins (lambda (n part)
						(max n (membership_projection_column_distinct src (car part) planning_session))) 1))
					(define bound_distinct (reduce bound_cols (lambda (n col)
						(max n (membership_projection_column_distinct src col planning_session))) 1))
					(define expression_work (physical_expression_work_profile src condition planning_session))
					(define filter_work (merge (list (list
						(list (quote membership_candidate_filter_columns)
							(count (extract_columns_for_alias src condition)))
						(list (quote membership_candidate_expression_operations)
							(qassoc_get expression_work (quote operations) 0))) facts)))
					(define projected_rows (* rows (min 1 (/ driver_rows join_distinct))))
					(define bound_rows (/ rows bound_distinct))
					(define forward (merge (list (list
						(list (quote membership_prefiltered_candidate_rows) projected_rows)
						/* The projector can scan its entire target when no reusable
						index exists. Cost that traversal; cache readiness is not a
						planner fact or a reason to underprice a cold projection. */
						(list (quote membership_prefiltered_projection_read_rows) rows)
						(list (quote membership_prefiltered_projection_back_read_rows)
							(planner_source_row_count target_src))) filter_work)))
					(define reverse (merge (list (list
						(list (quote membership_prefiltered_candidate_rows) bound_rows)
						(list (quote membership_prefiltered_projection_read_rows) 0)
						(list (quote membership_prefiltered_projection_back_read_rows)
							(planner_source_row_count target_src))
						(list (quote membership_prefiltered_filter_first) true)) filter_work)))
					(define candidate_rows (coalesceNil (qassoc_get facts (quote membership_candidate_estimated_rows) nil) rows))
					(define forward_cost (membership_prefiltered_candidate_cost rows candidate_rows driver_rows forward))
					(define reverse_cost (membership_prefiltered_candidate_cost rows candidate_rows driver_rows reverse))
					(define id (concat "membership_projection_order:" (gs_id (car membership)) ":" (source_alias target_src)))
					(define normal (if (planner_cost_better? reverse_cost forward_cost) "filter_first" "project_first"))
					(define chosen (planner_physical_choice id normal '("project_first" "filter_first") planning_session))
					(planner_record_physical_decision (list
						(list "decision_id" id) (list "decision" "membership_projection_order")
						(list "chosen" chosen) (list "normally_chosen" normal)
						(list "inputs" (list (list "source_rows" rows) (list "driver_rows" driver_rows)
							(list "join_distinct" join_distinct) (list "bound_distinct" bound_distinct)))
						(list "alternatives" (list
							(list (list "plan" "project_first") (list "cost" (planner_cost_explain forward_cost)))
							(list (list "plan" "filter_first") (list "cost" (planner_cost_explain reverse_cost)))))) planning_session)
					(if (equal? chosen "filter_first") reverse forward))))
		_ facts)))

(define batch_membership_expr (lambda (target_src membership batch_expr source_first)
	(begin
		(define stage (nth membership 0))
		(define target_col (nth membership 2))
		(define input (gs_input stage))
		(define decision_id (concat "membership_carrier:" (gs_id stage)))
		(if (planner_queryplan_observation_registered? decision_id)
			/* The preparation already projected the complete candidate onto this
			driver. Intersecting a batch with that immutable RecSet is exact and avoids
			repeating text scans and FK projection for every expanded window. */
			(list (quote recset_intersect)
				(physical_query_tx_symbol)
				(cons (quote list) (list batch_expr
					(planner_queryplan_observation_read_expr
						(planner_queryplan_observation_value_key decision_id)))))
			(if (union_block? input)
				(begin
					(define branches (map (union_branches input) (lambda (branch)
						(batch_membership_branch_expr target_src branch target_col batch_expr))))
					(if (reduce branches (lambda (unsupported branch_expr)
						(or unsupported (nil? branch_expr))) false)
						nil
						(list (quote recset_intersect)
							(physical_query_tx_symbol)
							(cons (quote list) (list
								batch_expr
								(if (single_source? branches)
									(car branches)
									(list (quote recset_union)
										(physical_query_tx_symbol)
										(cons (quote list) branches))))))))
				(batch_membership_base_expr target_src stage target_col batch_expr source_first))))))

/* A stage's own group-cache is keyed positionally by its gs_keys, named
k0, k1, ... regardless of what those key expressions look like -- so the
recset can be built by scanning the cache directly (already correctly
handling any nested dependency the stage's own preparation needs) instead
of re-deriving the stage's raw condition against its domain table. A key
projects as a real join column when the matching lookup-key resolves to a
plain column on target_src. Otherwise -- e.g. a session-variable key,
repeated identically on both sides, that resolves as a column on neither --
it folds into the filter condition as a constant equality term against the
cache's own key symbol, as long as it doesn't reach into target_src some
other way (which would mean it can't be evaluated against the cache alone). */
(define cache_recset_projection_parts_acc (lambda (key_names keys lookup_keys target_src source_cols target_cols constant_terms)
	(match key_names
		(cons key_name key_name_rest) (match lookup_keys
			(cons lookup_expr lookup_rest) (begin
				(define target_col (direct_column_name_for_alias target_src lookup_expr))
				(if (not (nil? target_col))
					(cache_recset_projection_parts_acc key_name_rest (cdr keys) lookup_rest target_src
						(cons key_name source_cols)
						(cons target_col target_cols)
						constant_terms)
					(if (expr_refs_sources? nil (list target_src) lookup_expr)
						nil
						(cache_recset_projection_parts_acc key_name_rest (cdr keys) lookup_rest target_src
							source_cols target_cols
							(cons (stage_binding_comparison (symbol key_name) lookup_expr
								(correlation_binding_identity? (car keys) lookup_expr)) constant_terms)))))
			_ nil)
		_ (if (empty_list? lookup_keys)
			(list (reverse source_cols) (reverse target_cols) (reverse constant_terms))
			nil))))

/* Presence relations cache a raw count (consumers wrap it in ">0"); scalar
relations cache the literal boolean value. This decision follows relational
NULL semantics, never the syntactic reason that introduced the stage. */
(define stage_recset_value_filter_term (lambda (stage value_col)
	(if (presence_probe_stage? stage)
		(list (quote >) (symbol value_col) 0)
		(list (quote equal??) (symbol value_col) true))))

/* A cache-backed carrier owns the preparation of the cache it reads. The
query-block prelude must not also build a logical stage whose selected physical
alternative is a raw RecSet or direct probe. */
(define prepared_group_cache_expr (lambda (stage carrier)
	(begin
		(define raw_input (gs_input stage))
		(define stamped_catalog (qassoc_get (gs_facts stage) (quote stage_catalog) '()))
		(define stage_catalog (lowering_catalog_rebind (group_stage_lowering_catalog stage)
			(stage_catalog_with_nested
				(merge_stage_catalogs (list stamped_catalog (nested_stage_catalog stage)
					(if (query_block? raw_input) (query_block_stage_catalog raw_input) '()))))))
		(list (quote begin)
			(lower_group_stage_prepare_using stage_catalog stage_catalog stage true nil)
			carrier))))

(define prepared_group_cache_recset_expr (lambda (stage)
	(begin
		(prepared_group_cache_expr stage
			(compile_scan_plan (quote scan_recset)
				(physical_query_tx_symbol)
				(group_stage_table_expr (group_stage_lowering_catalog stage) stage)
				(list (quote list))
				(list (quote lambda) '() true))))))

(define exists_recset_project_join_expr (lambda (target_src stage)
	(begin
		(define lookup_keys (qassoc_get (gs_facts stage) (quote lookup-keys) '()))
		(define key_names (group_key_cols (gs_keys stage)))
		(define parts (cache_recset_projection_parts_acc key_names (gs_keys stage) lookup_keys target_src '() '() '()))
		(if (or (nil? parts) (empty_list? (nth parts 0)))
			nil
			(begin
				(define raw_input (gs_input stage))
				(define cache (group_stage_cache stage))
				(define cache_schema (group_cache_schema cache))
				(define cache_relation (group_cache_relation cache))
				(define value_col (group_stage_aggregate_column stage (car (gs_aggregates stage))))
				(define filtercols (merge_unique (list (list value_col) key_names)))
				(define filter_condition (combine_where_terms
					(cons (stage_recset_value_filter_term stage value_col) (nth parts 2))
					true))
				(define stamped_catalog (qassoc_get (gs_facts stage) (quote stage_catalog) '()))
				(define stage_catalog (lowering_catalog_rebind (group_stage_lowering_catalog stage)
					(stage_catalog_with_nested
						(merge_stage_catalogs (list stamped_catalog (nested_stage_catalog stage)
							(if (query_block? raw_input) (query_block_stage_catalog raw_input) '()))))))
				(list (quote begin)
					(lower_group_stage_prepare_using stage_catalog stage_catalog stage true nil)
					(list (quote recset_project_join)
						(physical_query_tx_symbol)
						(compile_scan_plan (quote scan_recset)
							(physical_query_tx_symbol)
							(group_stage_table_expr stage_catalog stage)
							(cons (quote list) filtercols)
							(list (quote lambda)
								(map filtercols symbol)
								filter_condition))
						(quoted_runtime_list (nth parts 0))
						(source_table_expr target_src)
						(quoted_runtime_list (nth parts 1)))))))))

/* The canonical membership stage has already computed arbitrary RHS key
expressions into cache column k0. Project that compact key set to the driver;
the auto-index chooses the concrete access path on both tables. */
(define membership_cache_recset_project_join_expr (lambda (target_src stage target_col)
	(if (or (not (equal? (count (gs_keys stage)) 1))
		(not (equal? (count (qassoc_get (gs_facts stage) (quote lookup-keys) '())) 1)))
		/* Composite keys include invocation domains. The general projection
		keeps those keys as cache filters while mapping driver columns. */
		(exists_recset_project_join_expr target_src stage)
		(begin
			(define cache (group_stage_cache stage))
			(list (quote recset_project_join)
				(physical_query_tx_symbol)
				(prepared_group_cache_recset_expr stage)
				(quoted_runtime_list (list "k0"))
				(source_table_expr target_src)
				(quoted_runtime_list (list target_col)))))))

/* An equality-only presence domain needs no aggregate cache: duplicate RHS
keys do not change existence. Partition the complete domain into target-column
joins and query-invariant lookup filters (including explicit session keys).
Never drop a domain component or reconstruct a dependent/computed-key stage. */
(define direct_presence_projection_parts (lambda (src membership)
	(begin
		(define stage (car membership))
		(define input (gs_input stage))
		(define keys (gs_keys stage))
		(define lookup (qassoc_get (gs_facts stage) (quote lookup-keys) '()))
		(if (and (presence_probe_stage? stage)
			(and (source_is_base_table? input)
				(and (not (empty_list? keys)) (equal? (count keys) (count lookup)))))
			(begin
				(define parts (map (produceN (count keys)) (lambda (idx)
					(begin
						(define rhs (direct_column_name_for_alias input (nth keys idx)))
						(define lhs (direct_column_name_for_alias src (nth lookup idx)))
						(if (or (nil? rhs)
							(and (nil? lhs) (not (empty_list? (query_expr_alias_set nil (nth lookup idx) '())))))
							nil
							(list rhs lhs (if (nil? lhs)
								(list (quote equal??) (nth keys idx) (nth lookup idx)) true)))))))
				(define condition (coalesceNil (qassoc_get (gs_facts stage) (quote condition) true) true))
				(if (or (contains? parts nil)
					(not (empty_list? (external_column_refs_for_alias (source_alias input) condition))))
					nil
					(begin
						(define joins (filter parts (lambda (part) (not (nil? (cadr part))))))
						(if (not (contains? (map joins cadr) (nth membership 2))) nil
							(list input (map joins car) (map joins cadr)
								(combine_where_terms (cons condition (map parts (lambda (part) (nth part 2)))) true))))))
			nil))))

/* A presence domain over one physical relation needs only its true rows.
Dependent stage outputs remain logical until the closed predicate producer
lowers them. Domain bindings that do not join to the target remain exact
filters; membership does not require the source key to be unique. */
(define direct_query_presence_projection_parts (lambda (target membership)
	(begin
		(define stage (car membership))
		(define input (gs_input stage))
		(define keys (gs_keys stage))
		(define lookup (qassoc_get (gs_facts stage) (quote lookup-keys) '()))
		(if (not (and (query_block? input)
			(empty_list? (qb_group input)) (nil? (qb_having input))
			(not (query_block_has_aggregates? input))
			(nil? (qb_limit input)) (nil? (qb_offset input))
			(equal? (qassoc_get (gs_facts stage) (quote purpose) nil) (quote in_membership))
			(equal? (gs_aggregates stage) (list aggregate_count_descriptor))
			(nil? (gs_having stage)) (empty_list? (gs_order stage))
			(nil? (gs_limit stage)) (nil? (gs_offset stage))
			(equal? (count keys) (count lookup)))) nil
			(begin
				(define bases (filter (qb_sources input) source_is_base_table?))
				(if (not (single_source? bases)) nil
					(begin
						(define source (car bases))
						(define catalog (coalesceNil (group_stage_lowering_catalog stage)
							(stage_catalog_with_nested (merge_stage_catalogs (list
								(qassoc_get (gs_facts stage) (quote stage_catalog) '())
								(query_block_stage_catalog input) (list stage))))))
						(define producer_catalog (lowering_catalog_rebind catalog (filter (stage_dependency_closure_using_graph (stage_dependency_graph catalog) stage) (lambda (dependency) (not (equal? (gs_id dependency) (gs_id stage)))))))
						(define parts (map (produceN (count keys)) (lambda (i)
							(begin
								(define lhs (direct_column_name_for_alias target (nth lookup i)))
								(define rhs (direct_column_name_for_alias source (nth keys i)))
								/* Byte-key dictionaries cannot implement text collation or coercion.
								Keep those domains on the existing SQL membership paths. */
								(if (not (nil? lhs))
									(if (or (nil? rhs) (not (recmap_direct_key_column? source rhs))
										(not (recmap_direct_key_column? target lhs))) nil (list rhs lhs true))
									(if (or (not (empty_list? (query_expr_alias_set nil (nth lookup i) '())))
										(not (empty_list? (query_expr_alias_set nil (nth keys i) '())))
										(not (contribution_pure_expr? (nth lookup i)))
										(not (contribution_pure_expr? (nth keys i)))) nil
										(list nil nil (list (quote or)
											(list (quote equal??) (nth keys i) (nth lookup i))
											(list (quote and) (list (quote nil?) (nth keys i))
												(list (quote nil?) (nth lookup i)))))))))))
						(if (or (contains? parts nil)
							(not (direct_boolean_recset_input_stages_supported? catalog stage))
							(not (reduce (qb_sources input) (lambda (ok src)
								(and ok (or (equal? src source) (stage_output_relation? (source_relation src))))) true))) nil
							(begin
								(define joins (filter parts (lambda (part) (not (nil? (car part))))))
								(if (not (contains? (map joins cadr) (nth membership 2))) nil
									(list source (map joins car) (map joins cadr)
										(combine_where_terms (map parts (lambda (part) (nth part 2))) true) producer_catalog)))))))))))

(define build_query_membership_recset_plan (lambda (catalog input source source_cols target target_cols domain_filter)
	(begin
		(define fields (merge (map source_cols (lambda (col)
			(list col (list (symbol "get_column") (source_alias source) false col false))))))
		(define block (make_query_block (qb_schema input) (qb_sources input) fields
			(combine_where_terms (list (qb_where input) domain_filter) true)
			'() nil '() nil nil '() (map (filter (qb_sources input) (lambda (src)
				(stage_output_relation? (source_relation src)))) (lambda (src)
					(stage_by_id catalog (stage_output_relation_id (source_relation src)))))
			(query_block_facts_with_lowering_catalog input (lowering_catalog_stages catalog) catalog)))
		(define prepared (prepare_simple_query_block_physical_core
			(query_block_with_stage_catalog block (lowering_catalog_stages catalog) catalog)))
		(define core (nth prepared 1))
		(define keys (symbol "__presence_projection_keys"))
		(define payload (lower_query_block_as_dataset_reduce core (qb_fields core)
			(list (quote lambda) (map source_cols symbol)
				(runtime_cons_list_expr (map source_cols symbol)))
			(list (quote lambda) (list (quote acc) (quote row))
				(list (quote set_assoc) (quote acc) (quote row) true))
			(list (quote list)) (quote merge_assoc)))
		(define scan (compile_scan_plan (quote scan_recset) (physical_query_tx_symbol)
			(source_table_expr target) (cons (quote list) target_cols)
			(list (quote lambda) (map target_cols (lambda (col)
				(scan_callback_symbol_for_alias (source_alias target) col)))
				(combine_where_terms (merge (list
					(map target_cols (lambda (col) (list (quote not) (list (quote nil?)
						(scan_callback_symbol_for_alias (source_alias target) col)))))
					(list (list (quote has_assoc?) keys (runtime_cons_list_expr (map target_cols (lambda (col)
						(scan_callback_symbol_for_alias (source_alias target) col)))))))) true))))
		(list (list (quote lambda) '()
			(cons (quote !begin) (merge (list (nth prepared 0)
				(list (list (quote define) keys payload)) (nth prepared 2) (list scan)))))))))

(define recset_project_join_expr_for_membership_raw (lambda (src membership)
	(begin
		(define stage (nth membership 0))
		(define target_col (nth membership 2))
		(define input (gs_input stage))
		(define direct (direct_presence_projection_parts src membership))
		(define query_direct (direct_query_presence_projection_parts src membership))
		(if (not (nil? direct))
			(list (quote recset_project_join)
				(physical_query_tx_symbol)
				(candidate_recset_filter_source (nth direct 0)
					(source_table_expr (nth direct 0)) (nth direct 3))
				(quoted_runtime_list (nth direct 1))
				(source_table_expr src)
				(quoted_runtime_list (nth direct 2)))
			(if (union_block? input)
				(project_union_candidate_carriers src input target_col)
				(if (not (nil? query_direct))
					(build_query_membership_recset_plan (nth query_direct 4) (gs_input stage)
						(car query_direct) (nth query_direct 1) src (nth query_direct 2) (nth query_direct 3))
					(if (equal? (qassoc_get (gs_facts stage) (quote purpose) nil) (quote in_membership))
						(membership_cache_recset_project_join_expr src stage target_col)
						(if (recset_probe_stage_shape? stage)
							(exists_recset_project_join_expr src stage)
							nil))))))))

/* A source-local estimate cannot describe cardinality after an FK projection:
matching most keys may still reach only a handful of driver rows. Translate an
observed driver cardinality back into the established membership density so all
alternatives continue to use the generated/calibrated cost model. */
(define membership_candidate_rows_for_projected_rows (lambda (candidate_input_rows projected_rows driver_input_rows facts)
	(begin
		(define branches (max 1
			(qassoc_get facts (quote membership_candidate_probe_branches) 1)))
		(if (or (<= driver_input_rows 0) (<= candidate_input_rows 0))
			0
			(min candidate_input_rows
				(/ (* projected_rows candidate_input_rows)
					(* driver_input_rows branches)))))))

(define membership_observed_carrier_costs (lambda (candidate_input_rows projected_rows driver_rows facts)
	(begin
		(define driver_input_rows (membership_driver_input_rows driver_rows facts))
		(define effective_candidate_rows (membership_candidate_rows_for_projected_rows
			candidate_input_rows projected_rows driver_input_rows facts))
		(define observed_facts (merge (list
			(list
				(list (quote membership_candidate_input_rows) candidate_input_rows)
				(list (quote membership_candidate_estimated_rows) effective_candidate_rows)
				(list (quote membership_driver_rows) driver_rows)
				(list (quote membership_driver_input_rows) driver_input_rows))
			facts)))
		(list
			(membership_projection_cost
				candidate_input_rows effective_candidate_rows driver_rows observed_facts)
			(ordered_batch_accept_cost observed_facts)))))

(define membership_observed_candidate_preferred? (lambda (candidate_input_rows projected_rows driver_rows facts)
	(begin
		(define costs (membership_observed_carrier_costs
			candidate_input_rows projected_rows driver_rows facts))
		(planner_cost_better? (car costs) (cadr costs)))))

(define membership_observed_crossover_search (lambda (candidate_input_rows driver_rows facts low high iterations)
	(if (or (<= iterations 0) (<= (- high low) 1))
		low
		(begin
			(define middle (floor (/ (+ low high) 2)))
			(if (membership_observed_candidate_preferred?
				candidate_input_rows middle driver_rows facts)
				(membership_observed_crossover_search
					candidate_input_rows driver_rows facts middle high (- iterations 1))
				(membership_observed_crossover_search
					candidate_input_rows driver_rows facts low middle (- iterations 1)))))))

/* This is a value-of-information budget, not an operator coefficient. Plans
below it remain guarded, but do not precompute an exact projection merely to
choose between alternatives whose complete runtime is already negligible. */
(define planner_adaptive_observation_budget_ns 100000000)

/* Exact preparation is an executed plan prefix, not free statistics. Once it
has run, candidate consumption wins by reuse, but that conditional dominance
does NOT justify paying for the prefix. Compare preparation plus consumption
with the executable no-observation winner using the same calibrated costs.
Uncertainty and the risk budget alone must not erase LIMIT's early braking.
Unknown costs cannot prove that adding a complete scan is beneficial. A prefix
already required by the selected consumer is shared work, not an added scan:
its exact count can still guard against projection skew. */
(define membership_observation_cost_preferred? (lambda (prepared_cost unprepared_cost preparation_shared)
	(or preparation_shared (and (not (nil? prepared_cost))
		(and (not (nil? unprepared_cost))
			(not (planner_cost_better? unprepared_cost prepared_cost)))))))

/* A prepared exact candidate is already the strongest reusable boundary for
an ordered scan. The storage operator adapts its traversal to the RecSet's
runtime cardinality, so rebuilding cumulative prefixes cannot win afterward. */
(define membership_choice_after_exact_candidate_preparation (lambda (observation_keys estimated_choice)
	(if (nil? observation_keys) estimated_choice "candidate_keyset")))

/* Return the cheapest executable carrier for one candidate cardinality. This
single cost comparison is used both while lowering and by the query-cache
guard. The guard therefore asserts the actual planner inequality instead of
pinning one sampled row count: harmless estimate refinement keeps the cached
plan, while an autoindex or data growth which changes the winner recompiles it. */
(define membership_carrier_cost_choice (lambda (candidate_input_rows candidate_rows driver_rows facts
	driver_probe_supported driver_strategy allow_ordered_batch prefiltered_supported prefiltered_driver_rows)
	(begin
		(define candidate_cost (membership_projection_cost
			candidate_input_rows candidate_rows driver_rows facts))
		(define driver_cost (if driver_probe_supported
			(if (equal? driver_strategy "driver_order_membership_probe")
				(membership_ordered_driver_probe_cost
					candidate_input_rows candidate_rows driver_rows facts)
				(membership_driver_probe_cost driver_rows
					(qassoc_get facts (quote membership_candidate_probe_branches) 1)
					(qassoc_get facts (quote membership_downstream_probe_branches) 0) facts))
			nil))
		(define batch_facts (merge (list
			(list
				(list (quote membership_candidate_input_rows) candidate_input_rows)
				(list (quote membership_candidate_estimated_rows) candidate_rows)
				(list (quote membership_driver_rows) driver_rows))
			facts)))
		(define batch_cost (if allow_ordered_batch
			(ordered_batch_accept_cost batch_facts) nil))
		(define prefiltered_cost (if prefiltered_supported
			(membership_prefiltered_candidate_cost candidate_input_rows candidate_rows
				prefiltered_driver_rows facts)
			nil))
		(define choices (filter (list
			(list "candidate_keyset" candidate_cost)
			(if (nil? driver_cost) nil (list driver_strategy driver_cost))
			(if (nil? batch_cost) nil (list "ordered_batch_accept" batch_cost))
			(if (nil? prefiltered_cost) nil
				(list "prefiltered_candidate_keyset" prefiltered_cost)))
			(lambda (choice) (not (nil? choice)))))
		(car (reduce (cdr choices) (lambda (best choice)
			(if (planner_cost_better? (cadr choice) (cadr best)) choice best))
			(car choices))))))

(define membership_carrier_candidate_choice (lambda (candidate_rows args)
	(apply membership_carrier_cost_choice
		(cons (nth args 0) (cons candidate_rows (cdr (cdr args)))))))

/* Find the first integer cardinality at which the carrier winner either starts
or stops matching `chosen`. The complete cost model runs only while compiling;
the emitted cache guard is the resulting numeric interval, not another copy of
the cost-model program in the query AST. */
(define membership_carrier_choice_boundary (lambda (args chosen low high seek_match remaining)
	(if (or (<= remaining 0) (<= (- high low) 1))
		high
		(begin
			(define mid (floor (/ (+ low high) 2)))
			(define matches (equal?
				(membership_carrier_candidate_choice mid args) chosen))
			(if (equal? matches seek_match)
				(membership_carrier_choice_boundary args chosen low mid seek_match (- remaining 1))
				(membership_carrier_choice_boundary args chosen mid high seek_match (- remaining 1)))))))

(define membership_carrier_choice_interval (lambda (candidate_rows args chosen)
	(begin
		(define candidate_input_rows (nth args 0))
		(define lower (if (equal?
			(membership_carrier_candidate_choice 0 args) chosen)
			0
			(membership_carrier_choice_boundary
				args chosen 0 candidate_rows true 32)))
		(define upper (if (equal?
			(membership_carrier_candidate_choice candidate_input_rows args) chosen)
			(+ candidate_input_rows 1)
			(membership_carrier_choice_boundary
				args chosen candidate_rows candidate_input_rows false 32)))
		(list lower upper))))

/* A guard may reject a cached variant and compile another one in the same
request. Source-local sampling is invariant across those alternatives: the
table snapshot and request bindings are unchanged. Pin that observation in the
query scope so a broad/no-hit predicate is sampled once, while a later request
still rechecks current data and autoindex statistics. */
(define query_scoped_source_filter_estimate_expr (lambda (src condition max_rows estimate)
	(if (not (source_is_native_table? src)) nil
		(if (expression_equal? (qassoc_get estimate 'filter_cost_input_profile nil) 'metadata)
			(begin
				(define cols (extract_columns_for_alias src condition))
				(define callback (list 'lambda
					(map cols (lambda (col) (symbol (concat (source_alias src) "." col))))
					(lower_column_expr_for_alias src condition)))
				/* This is the SAME metadata entrance recorded by the observation.
				No random sample, callback execution, acquisition or private Tx escapes. */
				(planner_filter_feedback_read_expr src cols callback))
			(begin
				(define alias (source_alias src))
				(define cols (extract_columns_for_alias src condition))
				(define estimate_expr (compile_scan_plan (quote scan_selectivity_estimate)
					(physical_query_tx_symbol)
					(source_native_table_expr src (quote tx))
					(cons (quote list) cols)
					(list (quote lambda)
						(map cols (lambda (col) (scan_callback_symbol_for_alias alias col)))
						(lower_column_expr_for_alias src condition))
					max_rows))
				(define key (concat "__source_filter_estimate_"
					(stable_structural_hash (list
						(source_schema src) (source_relation src) cols condition max_rows) true)))
				(list
					(quote session)
					"get_or_compute_scoped"
					(list (quote tx_query) (quote tx))
					key
					(quote tx)
					(list (quote lambda) (list (quote tx)) estimate_expr)))))))

/* Recreate only the source-local statistic read used for carrier costing. The
expression is emitted into the cache guard and evaluated against the current
request bindings and current autoindex statistics. It never builds the
candidate RecSet. */
/* Producer observations belong to the compile which already paid for them.
Metadata observations use only the existing current-binding metadata reader.
No guard chooses a new producer or samples a formerly unknown observation. */
(define membership_runtime_source_estimate_expr (lambda (src condition observation)
	(begin
		(define profile (qassoc_get observation 'filter_cost_input_profile nil))
		(define estimate (if (expression_equal? profile 'metadata)
			(query_scoped_source_filter_estimate_expr src condition 0 observation)
			(if (expression_equal? profile 'producer) (planner_quoted_value observation) nil)))
		(list 'planner_filter_estimate_with_prior estimate
			(qassoc_get observation 'fallback_selectivity nil)))))

(define membership_runtime_source_work_rows_expr (lambda (src condition fallback_rows observation)
	(list 'membership_estimated_work_rows
		(membership_runtime_source_estimate_expr src condition observation) fallback_rows)))

(define membership_runtime_source_rows_expr (lambda (src condition fallback_rows observation)
	(list 'planner_estimated_matching_rows
		(membership_runtime_source_estimate_expr src condition observation)
		fallback_rows fallback_rows)))

(define membership_runtime_stage_rows_expr (lambda (input fallback_rows observation)
	(if (union_block? input)
		(begin
			(define profiles (qassoc_get observation 'branch_cost_observations nil))
			(if (and (not (nil? profiles)) (not (equal? (count profiles) (count (union_branches input)))))
				(error "membership cost observation does not match its branch input") true)
			(define branch_exprs (mapIndex (union_branches input) (lambda (i branch)
				(membership_runtime_stage_rows_expr branch (planner_stage_input_rows branch)
					(if (nil? profiles) nil (nth profiles i))))))
			(if (reduce branch_exprs (lambda (missing expr) (or missing (nil? expr))) false)
				nil
				(list 'planner_add_estimates (cons 'list branch_exprs))))
		(if (and (query_block? input) (single_source? (qb_sources input)))
			(begin
				(define src (car (qb_sources input)))
				(define condition (combine_where (qb_where input) (source_join_expr src)))
				(define source_rows (coalesceNil (planner_source_row_count src) fallback_rows))
				(define rows_expr (membership_runtime_source_rows_expr src condition source_rows observation))
				(if (join_optimizer_source_constant_unique_point? (list src) (source_alias src) src condition)
					(list 'min 1 rows_expr) rows_expr))
			nil))))

(define membership_record_stage_source_row_guards (lambda (input planning_session)
	(if (union_block? input)
		(reduce (union_branches input) (lambda (_ branch)
			(membership_record_stage_source_row_guards branch planning_session)) nil)
		(if (query_block? input)
			(reduce (filter (qb_sources input) source_is_base_table?) (lambda (_ src)
				(begin
					(define rows (planner_source_row_count src))
					(if (number? rows)
						(planner_record_guard_condition
							(list (quote equal?)
								(list
									(list (quote table_planner_statistics)
										(source_native_table_expr src (quote tx)))
									"row_count")
								rows) planning_session "cost")
						nil))) nil)
			nil))))

/* Cost one physical tree edge once and return (strategy RecSet-expression).
Consumers decide whether that RecSet is their scan carrier or a membership
filter; they must not reconstruct the choice from enclosing block facts. */
(define recset_project_join_plan_for_membership_using (lambda (src membership consumer driver_rows_override allow_ordered_batch batch_prepares_candidate prefiltered_driver_expr downstream_probe_branches downstream_full_preparation_branches allow_driver_probe decision_scope planning_session tx)
	(begin
		(define stage (nth membership 0))
		/* Some late RecSet consumers are introduced after reorder telemetry was
		attached. Reconstruct only the candidate's scalar work from the existing
		logical stage; this is one formula walk, never an alternative plan build. */
		/* merge concatenates pair lists; qassoc_get uses the FIRST matching key.
		Reorder telemetry must precede fallback work, or full-table estimates hide
		the index-reduced row and byte counts before cost-based operator selection. */
		(define estimated_facts (merge (list
			(if (membership_driver_key_unique? src (nth membership 2))
				(list (list (quote membership_unique_driver_rows) (planner_source_row_count src)))
				'())
			(gs_facts stage)
			(membership_candidate_work_facts stage planning_session))))
		/* Carrier-specific work belongs here, after the logical estimates. A
		direct RHS projection neither prepares nor reads an aggregate cache. */
		(define facts (if (and (nil? (direct_presence_projection_parts src membership))
			(nil? (direct_query_presence_projection_parts src membership)))
			estimated_facts
			(qassoc_set estimated_facts (quote membership_candidate_cache_backed) false)))
		(define consumer_facts (qassoc_set
			(if (equal? consumer (quote aggregate))
				(qassoc_set (qassoc_set facts (quote membership_consumer) (quote aggregate))
					(quote membership_order_limit_driver) false)
				facts)
			(quote membership_downstream_probe_branches)
			/* Residual work is common only when its INPUT POPULATION is common.
			A candidate-first projection feeds matching driver rows to the residual;
			a driver-first prefilter can evaluate it over the entire local domain.
			This remains true for COUNT without LIMIT. Zeroing this feature for
			aggregates hides that difference and disagrees with costgen's features.
			Keep the measured/calibrated branch cost for every consumer; each carrier
			cost formula owns the number of rows that actually reach those branches. */
			(max (coalesceNil downstream_probe_branches 0)
				(qassoc_get facts (quote membership_downstream_probe_branches) 0))))
		(define initial_preparation_facts (qassoc_set consumer_facts
			(quote membership_downstream_full_preparation_branches)
			(min (qassoc_get consumer_facts (quote membership_downstream_probe_branches) 0)
				(max (coalesceNil downstream_full_preparation_branches 0)
					(qassoc_get facts (quote membership_downstream_full_preparation_branches) 0)))))
		(define driver_probe_supported (and allow_driver_probe
			(membership_driver_subscan_supported? stage)))
		(define raw_expr (recset_project_join_expr_for_membership_raw src membership))
		(if (or (nil? raw_expr)
			(not (or
				(equal? (qassoc_get facts (quote purpose) nil) (quote in_membership))
				(or (equal? (qassoc_get facts (quote purpose) nil) (quote in_candidate))
					(presence_probe_stage? stage)))))
			(if (nil? raw_expr) nil (list "candidate_keyset" raw_expr))
			(begin
				/* Membership reorder already records this estimate in stage facts. Only
				measure here for callers that reached physical lowering without those
				facts; repeating a selective estimate may build an entire adaptive text
				index even though the sample itself is capped. */
				(define stage_input (gs_input stage))
				(define measured_estimate (if (nil? (qassoc_get facts (quote membership_candidate_estimated_rows) nil))
					(if (source_is_base_table? stage_input)
						(planner_source_filter_estimate stage_input
							(coalesceNil (qassoc_get facts (quote condition) true) true) 512 tx planning_session)
						(planner_stage_filter_estimate stage_input 512 tx planning_session))
					nil))
				(define estimate_population (coalesceNil
					(qassoc_get facts (quote membership_candidate_estimate_population) nil)
					(planner_estimate_population measured_estimate)))
				(define estimate_coverage (coalesceNil
					(qassoc_get facts (quote membership_candidate_estimate_coverage) nil)
					(planner_estimate_coverage measured_estimate)))
				(define capped (or
					(qassoc_get facts (quote membership_candidate_estimate_capped) false)
					(qassoc_get measured_estimate (quote capped) false)))
				(define candidate_input_rows (coalesceNil
					(qassoc_get facts (quote membership_candidate_input_rows) nil)
					(if (source_is_base_table? stage_input)
						(planner_source_row_count stage_input)
						(planner_stage_input_rows stage_input))))
				(define candidate_matching_rows (coalesceNil
					(qassoc_get facts (quote membership_candidate_matching_rows) nil)
					(qassoc_get measured_estimate (quote rows) nil)))
				(define costed_candidate_rows
					(qassoc_get facts (quote membership_candidate_estimated_rows) nil))
				/* Reorder owns stage cardinality. Physical lowering consumes that
				estimate verbatim; re-extrapolating the merged UNION sample here was a
				second, contradictory planner that could turn a selective text path
				back into 100% of its input. */
				(define candidate_rows (coalesceNil costed_candidate_rows
					(planner_estimated_matching_rows
						(list
							(list (quote rows) candidate_matching_rows)
							(list (quote input) (coalesceNil
								(qassoc_get facts (quote membership_candidate_estimate_input) nil)
								(qassoc_get measured_estimate (quote input) nil)))
							(list (quote sampled) (coalesceNil
								(qassoc_get facts (quote membership_candidate_estimate_sampled) nil)
								(qassoc_get measured_estimate (quote sampled) nil)))
							(list (quote capped) capped)
							(list (quote population) estimate_population)
							(list (quote coverage) estimate_coverage))
						candidate_input_rows candidate_input_rows)))
				(define source_rows (planner_source_row_count src))
				(if (and (number? source_rows) (source_is_base_table? src))
					/* Static sub-100-ms choices still depend on table size. Keep their
					cache entry only while that O(1) statistics snapshot remains valid. */
					(planner_record_guard_condition
						(list (quote equal?)
							(list
								(list (quote table_planner_statistics)
									(source_native_table_expr src (quote tx)))
								"row_count")
							source_rows) planning_session "cost")
					nil)
				/* Ordered LIMIT consumes only its local window before downstream
				operators. Cost this edge with that workload instead of a global
				driver cardinality; it is the relevant side of the plan inequality. */
				(define driver_rows (coalesceNil driver_rows_override
					(coalesceNil
						(qassoc_get facts (quote membership_driver_rows) nil)
						source_rows)))
				/* A logical stage can be considered by multiple physical tree nodes.
				Scope the identifier to the consumer which can actually emit the choice;
				otherwise an exploratory decision hides a different leaf decision from
				EXPLAIN, calibration overrides and query-cache observations. */
				(define decision_id (concat "membership_carrier:" (gs_id stage) ":"
					decision_scope ":" (source_alias src) ":" (string consumer)))
				(define known (and (number? candidate_rows) (number? driver_rows)))
				(define owns_requirement (qassoc_get facts (quote physical_membership_requirement) false))
				/* A membership below OR cannot become the scan driver without
				dropping sibling-accepted rows. For a broad ordered window retain
				the lazy probe carrier; the ordinary cost inequality owns every
				feasible carrier pair outside this semantic/Top-K constraint. */
				(define guarded_broad_order_driver
					(qassoc_get facts (quote guarded_broad_order_driver) false))
				(define branch_not_implied
					(qassoc_get facts (quote membership_branch_not_implied) false))
				/* The consumer determines which lazy driver operator is executable.
				An ordered LIMIT probes one prepared RHS key index while it walks the
				order. An ordinary filter/aggregate can instead lower the marker to
				direct indexed presence probes over its already-filtered driver rows. */
				(define ordered_driver_keyset_supported
					(not (empty_list? (membership_keyset_bindings (list membership)))))
				(define driver_strategy (if (and
					(equal? consumer (quote order_limit))
					ordered_driver_keyset_supported)
					"driver_order_membership_probe"
					"driver_filter_join_probe"))
				(define preparation_facts (if (nil? prefiltered_driver_expr) initial_preparation_facts
					(membership_prefiltered_projection_work src membership
						(qassoc_get facts (quote membership_driver_rows) nil)
						initial_preparation_facts planning_session)))
				(define candidate_cost (if known
					(membership_projection_cost candidate_input_rows candidate_rows driver_rows preparation_facts)
					nil))
				(define driver_cost (if (and known driver_probe_supported)
					(if (equal? driver_strategy "driver_order_membership_probe")
						(membership_ordered_driver_probe_cost
							candidate_input_rows candidate_rows driver_rows preparation_facts)
						(membership_driver_probe_cost driver_rows
							(qassoc_get facts (quote membership_candidate_probe_branches) 1)
							(qassoc_get preparation_facts (quote membership_downstream_probe_branches) 0) preparation_facts))
					nil))
				(define batch_preparation_facts (if allow_ordered_batch
					(merge (list
						(list
							(list (quote membership_candidate_input_rows) candidate_input_rows)
							(list (quote membership_candidate_estimated_rows) candidate_rows)
							(list (quote membership_driver_rows) driver_rows)
							(list (quote membership_driver_input_rows) source_rows))
						preparation_facts)) nil))
				(define batch_cost (if (and allow_ordered_batch known)
					(ordered_batch_accept_cost batch_preparation_facts)
					nil))
				(define prefiltered_driver_rows
					(qassoc_get facts (quote membership_driver_rows) nil))
				(define prefiltered_driver_var (symbol "__prefiltered_membership_recset"))
				(define prefiltered_body (if (nil? prefiltered_driver_expr)
					nil
					(batch_membership_expr src membership prefiltered_driver_var
						(qassoc_get preparation_facts (quote membership_prefiltered_filter_first) false))))
				(define prefiltered_expr (if (nil? prefiltered_body)
					nil
					(list
						(list (quote lambda) (list prefiltered_driver_var) prefiltered_body)
						prefiltered_driver_expr)))
				/* Executability is structural and must remain stable when an autoindex
				refines cardinality after compilation. Selectivity affects the cost, not
				whether CALIBRATE or a later recompile may choose this carrier. */
				(define prefiltered_supported (and
					(not (nil? prefiltered_expr))
					(and (number? prefiltered_driver_rows)
						(number? source_rows))))
				(define prefiltered_cost (if (and prefiltered_supported (number? candidate_rows))
					(membership_prefiltered_candidate_cost
						candidate_input_rows candidate_rows prefiltered_driver_rows preparation_facts)
					nil))
				(define cost_choices (filter (list
					(if (nil? candidate_cost) nil (list "candidate_keyset" candidate_cost))
					(if (nil? driver_cost) nil (list driver_strategy driver_cost))
					(if (nil? batch_cost) nil (list "ordered_batch_accept" batch_cost))
					(if (nil? prefiltered_cost) nil
						(list "prefiltered_candidate_keyset" prefiltered_cost)))
					(lambda (choice) (not (nil? choice)))))
				(define cost_choice (if (empty_list? cost_choices)
					nil
					(reduce (cdr cost_choices) (lambda (best choice)
						(if (planner_cost_better? (cadr choice) (cadr best)) choice best))
						(car cost_choices))))
				(define estimated_normal_choice (if (and guarded_broad_order_driver driver_probe_supported)
					driver_strategy
					(if (nil? cost_choice)
						/* With no cardinality facts, adaptive batching is the only bounded
						alternative: it preserves ORDER while increasing its candidate window
						until LIMIT is satisfied. Candidate materialization and unbounded
						driver filtering would both commit to unknown full-relation work. */
						(if allow_ordered_batch
							"ordered_batch_accept"
							(if (and driver_probe_supported
								(or owns_requirement branch_not_implied))
								driver_strategy "candidate_keyset"))
						(car cost_choice))))
				/* Guards remain mandatory for small plans as well: growth or refined
				statistics must invalidate their assumptions. Exact preparation is the
				additional step reserved for an expensive interval which crosses the
				candidate/batch cost boundary. */
				(define observation_supported (and allow_ordered_batch
					(and known (and (number? source_rows) (> source_rows 0)))))
				(define lower_costs (if observation_supported
					(membership_observed_carrier_costs
						candidate_input_rows 0 driver_rows batch_preparation_facts)
					nil))
				(define upper_costs (if observation_supported
					(membership_observed_carrier_costs
						candidate_input_rows source_rows driver_rows batch_preparation_facts)
					nil))
				(define interval_crosses (and observation_supported
					(and (planner_cost_better? (car lower_costs) (cadr lower_costs))
						(not (planner_cost_better? (car upper_costs) (cadr upper_costs))))))
				/* Value of information is bounded by the plan we would actually run at
				each end of the interval. A discarded full-materialization alternative
				must not force exact observation when the bounded plan is cheap. */
				(define lower_best_cost (if interval_crosses
					(if (planner_cost_better? (car lower_costs) (cadr lower_costs))
						(car lower_costs) (cadr lower_costs))
					nil))
				(define upper_best_cost (if interval_crosses
					(if (planner_cost_better? (car upper_costs) (cadr upper_costs))
						(car upper_costs) (cadr upper_costs))
					nil))
				(define interval_worst_ns (if interval_crosses
					(max
						(qassoc_get lower_best_cost (quote total_ns) 0)
						(qassoc_get upper_best_cost (quote total_ns) 0))
					0))
				/* The emitter owns this topology fact: some batch consumers already
				use the complete candidate as their input, others project only each
				window. Counting an already required input adds no relational work.
				Do not infer that from the operator name or SQL shape. Conversely,
				availability of such a carrier does not make preparation free when
				the actual no-observation winner uses another topology. */
				(define observation_preparation_shared (and batch_prepares_candidate
					(equal? estimated_normal_choice "ordered_batch_accept")))
				(define observation_cost_preferred (membership_observation_cost_preferred?
					candidate_cost (if (nil? cost_choice) nil (cadr cost_choice))
					observation_preparation_shared))
				(define observe_projection (and interval_crosses
					(and (> interval_worst_ns planner_adaptive_observation_budget_ns)
						observation_cost_preferred)))
				(define observation_keys (if observe_projection
					(planner_register_queryplan_observation decision_id raw_expr
						(list (quote recset_count) (symbol "__queryplan_observed_value")) planning_session)
					nil))
				(define crossover (if (not observe_projection)
					nil
					(membership_observed_crossover_search
						candidate_input_rows driver_rows batch_preparation_facts 0 source_rows 32)))
				(define observed_rows (if (nil? observation_keys)
					nil
					(planner_queryplan_observed_metric decision_id planning_session)))
				/* Once the exact projected RecSet has been prepared, candidate consumption
				dominates rebuilding successive ordered prefixes around that same value.
				scan_order already chooses adaptively between inverse-position sorting and
				a base-index membership walk. This is therefore an operator-equivalence
				dominance, not another selectivity threshold. Source-row guards below still
				invalidate the cached preparation decision when the workload grows. */
				(define normal_choice
					(membership_choice_after_exact_candidate_preparation
						observation_keys estimated_normal_choice))
				/* Source-local estimates may become precise after the first execution
				builds an autoindex. Re-evaluate the same complete carrier inequality in
				the cache guard. This is intentionally outside the adaptive scan kernel:
				it protects genuinely different physical trees. */
				(define runtime_candidate_rows_expr
					(membership_runtime_stage_rows_expr stage_input candidate_input_rows
						(coalesceNil (qassoc_get facts 'membership_candidate_filter_cost_observation nil)
							(qassoc_get measured_estimate 'filter_cost_observation nil))))
				(membership_record_stage_source_row_guards stage_input planning_session)
				(define estimate_sampled_rows (coalesceNil
					(qassoc_get facts (quote membership_candidate_estimate_sampled) nil)
					(qassoc_get measured_estimate (quote sampled) nil)))
				/* A complete uncapped population scan is already exact for this table
				generation. Source-row guards cover rebuild/data growth, and an autoindex
				cannot refine an exact cardinality, so another selectivity guard would only
				repeat the planning scan on every cache lookup. */
				(define estimate_complete (and (not capped)
					(and (number? estimate_sampled_rows)
						(and (number? candidate_input_rows)
							(>= estimate_sampled_rows candidate_input_rows)))))
				(define driver_condition
					(qassoc_get facts (quote membership_driver_condition) true))
				/* A cache guard must read statistics, never execute the expensive side of
				the decision it protects. Correlated probes and membership markers have no
				source-local selectivity statistic; their compile-time row estimate remains
				valid under the separately emitted source-row and session-value guards. */
				(define driver_condition_source_local (and
					(empty_list? (expr_probe_stages driver_condition))
					(not (expr_contains_driver_membership? driver_condition))))
				(define runtime_driver_rows_expr (if (number? driver_rows_override)
					/* LIMIT-derived work is invariant under selectivity refinement. The
					LIMIT/session guards own changes to that value. Comparing it with a
					full-source estimate would reject every freshly compiled variant. */
					driver_rows
					(if (and (source_is_base_table? src) driver_condition_source_local)
						(membership_runtime_source_work_rows_expr src driver_condition source_rows
							(qassoc_get facts 'membership_driver_filter_cost_observation nil))
						driver_rows)))
				(define runtime_guard_costs (filter
					(list candidate_cost driver_cost batch_cost prefiltered_cost)
					(lambda (cost) (not (nil? cost)))))
				(define runtime_choice_risky (reduce runtime_guard_costs (lambda (risky cost)
					(or risky (> (qassoc_get cost (quote total_ns) 0)
						planner_adaptive_observation_budget_ns))) false))
				(define runtime_cost_guard_supported (and runtime_choice_risky
					(and (not estimate_complete)
						(and (nil? observation_keys)
							(and known
								(and (not guarded_broad_order_driver)
									(and (not (nil? runtime_candidate_rows_expr))
										(not (nil? runtime_driver_rows_expr)))))))))
				(define runtime_cost_args (if runtime_cost_guard_supported (list
					candidate_input_rows candidate_rows driver_rows preparation_facts
					driver_probe_supported driver_strategy allow_ordered_batch
					prefiltered_supported prefiltered_driver_rows) '()))
				(define runtime_candidate_interval (if runtime_cost_guard_supported
					(membership_carrier_choice_interval
						candidate_rows runtime_cost_args normal_choice) nil))
				(if runtime_cost_guard_supported
					(planner_record_guard_condition
						(list (quote and)
							(list (quote equal?) runtime_driver_rows_expr driver_rows)
							(list (quote >=) runtime_candidate_rows_expr
								(car runtime_candidate_interval))
							(list (quote <) runtime_candidate_rows_expr
								(cadr runtime_candidate_interval))) planning_session "cost")
					nil)
				(define alternatives (merge (list
					(cons "candidate_keyset"
						(if driver_probe_supported (list driver_strategy) '()))
					(if allow_ordered_batch (list "ordered_batch_accept") '())
					(if prefiltered_supported (list "prefiltered_candidate_keyset") '()))))
				(define chosen (planner_physical_choice decision_id normal_choice alternatives planning_session))
				(define forced (planner_physical_override decision_id planning_session))
				(planner_record_physical_decision
					(list
						(list "decision_id" decision_id)
						(list "decision" "membership_carrier")
						(list "decision_site" "recset_lowering")
						(list "stage" (gs_id stage))
						(list "consumer" (string (coalesceNil consumer
							(qassoc_get facts (quote membership_consumer) (quote filter)))))
						(list "chosen" chosen)
						(list "selection" (if (nil? forced) (if known "cost" "fallback") "forced"))
						(list "normally_chosen" normal_choice)
						(list "reason" (if (not (nil? forced)) "calibration_override"
							(if guarded_broad_order_driver "guarded_broad_order_limit_driver"
								(if known (if capped "capped_estimate_uses_input_lower_bound" "lowest_total_ns")
									(if owns_requirement "unknown_statistics_driver_fallback"
										"unknown_statistics_projection_fallback")))))
						(list "inputs" (list
							(list "candidate_input_rows" candidate_input_rows)
							(list "candidate_matching_rows" candidate_matching_rows)
							(list "candidate_rows" candidate_rows)
							(list "guard_candidate_lower_rows" (if runtime_cost_guard_supported
								(car runtime_candidate_interval) nil))
							(list "guard_candidate_upper_rows" (if runtime_cost_guard_supported
								(cadr runtime_candidate_interval) nil))
							(list "candidate_density" (membership_candidate_density
								candidate_input_rows candidate_rows facts))
							(list "projected_driver_rows"
								(membership_projected_driver_rows candidate_input_rows candidate_rows
									(membership_driver_input_rows driver_rows facts) facts))
							(list "observed_projected_driver_rows" observed_rows)
							(list "driver_input_rows" source_rows)
							(list "driver_rows" driver_rows)
							(list "prefiltered_driver_rows" prefiltered_driver_rows)
							(list "projection_interval_lower_rows" (if observation_supported 0 nil))
							(list "projection_interval_upper_rows" (if observation_supported source_rows nil))
							(list "projection_crossover_rows" crossover)
							(list "adaptive_observation_required" observe_projection)
							(list "adaptive_observation_cost_preferred" observation_cost_preferred)
							(list "adaptive_observation_preparation_shared" observation_preparation_shared)
							(list "adaptive_observation_budget_ns" planner_adaptive_observation_budget_ns)
							(list "expected_driver_rows_visited" (membership_expected_driver_rows_visited
								candidate_input_rows candidate_rows driver_rows facts))
							(list "probe_rows" driver_rows)
							(list "limit" (qassoc_get facts (quote membership_order_limit) nil))
							(list "offset" (qassoc_get facts (quote membership_order_offset) 0))
							(list "estimate_capped" capped)
							(list "estimate_sampled_rows" estimate_sampled_rows)
							(list "estimate_population" (string estimate_population))
							(list "estimate_coverage" (string estimate_coverage))
							(list "probe_branches" (qassoc_get facts (quote membership_candidate_probe_branches) 1))
							(list "downstream_probe_branches" (qassoc_get preparation_facts (quote membership_downstream_probe_branches) 0))
							(list "downstream_full_preparation_branches" (qassoc_get preparation_facts (quote membership_downstream_full_preparation_branches) 0))
							(list "selectivity_class" (string (qassoc_get facts (quote membership_selectivity_class) (quote unknown))))
							(list "candidate_scan_invocations" (qassoc_get facts (quote membership_candidate_scan_invocations) 1))
							(list "candidate_filter_columns" (qassoc_get facts (quote membership_candidate_filter_columns) 0))
							(list "candidate_map_columns" (qassoc_get facts (quote membership_candidate_map_columns) 1))
							(list "candidate_cache_map_columns" (qassoc_get facts (quote membership_candidate_cache_map_columns) 2))
							(list "candidate_cache_backed"
								(qassoc_get facts (quote membership_candidate_cache_backed) false))
							(list "candidate_expression_operations" (qassoc_get facts (quote membership_candidate_expression_operations) 0))
							(list "candidate_expression_depth" (qassoc_get facts (quote membership_candidate_expression_depth) 0))
							(list "candidate_index_filter_rows" (qassoc_get facts (quote membership_candidate_index_filter_rows) nil))
							(list "candidate_broad_text_match_rows" (qassoc_get facts (quote membership_candidate_broad_text_match_rows) 0))
							(list "candidate_broad_text_match_bytes" (qassoc_get facts (quote membership_candidate_broad_text_match_bytes) 0))
							(list "candidate_filter_value_rows" (qassoc_get facts (quote membership_candidate_filter_value_rows) nil))
							(list "candidate_expression_operation_rows" (qassoc_get facts (quote membership_candidate_expression_operation_rows) nil))
							(list "driver_scan_invocations" (qassoc_get facts (quote membership_driver_scan_invocations) 1))
							(list "driver_filter_columns" (qassoc_get facts (quote membership_driver_filter_columns) 0))
							(list "driver_map_columns" (qassoc_get facts (quote membership_driver_map_columns) 0))
							(list "driver_expression_operations" (qassoc_get facts (quote membership_driver_expression_operations) 0))
							(list "driver_expression_depth" (qassoc_get facts (quote membership_driver_expression_depth) 0))
							(list "reuse" (qassoc_get facts (quote reuse) 1))))
						(list "alternatives" (filter (list
							(list
								(list "plan" "candidate_keyset")
								(list "status" (if (equal? chosen "candidate_keyset") "chosen" "rejected"))
								(list "reason" (if (equal? chosen "candidate_keyset") "selected" (if known "higher_total_ns_or_forced_alternative" "unknown_statistics_fallback")))
								(list "cost" (if (nil? candidate_cost) '() (planner_cost_explain candidate_cost))))
							(list
								(list "plan" driver_strategy)
								(list "status" (if (equal? chosen driver_strategy) "chosen" "rejected"))
								(list "reason" (if (equal? chosen driver_strategy) "selected" "higher_total_ns_or_forced_alternative"))
								(list "cost" (if (nil? driver_cost) '() (planner_cost_explain driver_cost))))
							(if allow_ordered_batch
								(list
									(list "plan" "ordered_batch_accept")
									(list "status" (if (equal? chosen "ordered_batch_accept") "chosen" "rejected"))
									(list "reason" (if (equal? chosen "ordered_batch_accept") "selected" "higher_total_ns_or_forced_alternative"))
									(list "cost" (if (nil? batch_cost) '() (planner_cost_explain batch_cost))))
								nil)
							(if prefiltered_supported
								(list
									(list "plan" "prefiltered_candidate_keyset")
									(list "status" (if (equal? chosen "prefiltered_candidate_keyset") "chosen" "rejected"))
									(list "reason" (if (equal? chosen "prefiltered_candidate_keyset") "selected" "higher_total_ns_or_forced_alternative"))
									(list "cost" (planner_cost_explain prefiltered_cost)))
								nil)) (lambda (alternative) (not (nil? alternative)))))) planning_session)
				/* A forced prefiltered alternative owns a different producer. A complete
				candidate registered for the normal choice must not replace that tree. */
				(list chosen (if (equal? chosen "prefiltered_candidate_keyset")
					prefiltered_expr
					(if (not (nil? observation_keys))
						(planner_queryplan_observation_read_expr (car observation_keys))
						raw_expr))))))))

/* General expression callers preserve the established contract: only a
candidate-keyset choice replaces the marker with a projected RecSet carrier. */
(define recset_project_join_expr_for_membership_using (lambda (src membership consumer driver_rows_override allow_ordered_batch)
	(begin
		(define plan (recset_project_join_plan_for_membership_using
			src membership consumer driver_rows_override allow_ordered_batch false nil 0 0 true
			(quote expression) nil nil))
		(if (and (not (nil? plan)) (equal? (car plan) "candidate_keyset"))
			(cadr plan)
			nil))))

(define recset_project_join_expr_for_membership (lambda (src membership)
	(recset_project_join_expr_for_membership_using src membership nil nil false)))

(define lower_scalar_marker_expr (lambda (expr)
	(match expr
		((symbol quote) _data) expr
		(cons (symbol sql-typed-operation) _parts)
		(lower_scalar_marker_expr (sql_typed_operation_formula expr))
		((symbol grouped_scalar_top) stage) (lower_grouped_scalar_top_expr stage)
		((quote grouped_scalar_top) stage) (lower_grouped_scalar_top_expr stage)
		((symbol scalar_aggregate_probe) stage requested_col)
		(lower_scalar_aggregate_probe_expr '() nil stage requested_col
			(physical_query_tx_symbol))
		((quote scalar_aggregate_probe) stage requested_col)
		(lower_scalar_aggregate_probe_expr '() nil stage requested_col
			(physical_query_tx_symbol))
		((symbol scalar_cardinality_probe) stage requested_col)
		(lower_scalar_cardinality_probe_expr '() nil stage requested_col)
		((quote scalar_cardinality_probe) stage requested_col)
		(lower_scalar_cardinality_probe_expr '() nil stage requested_col)
		((symbol scalar_first_probe) stage requested_col)
		(lower_scalar_first_probe_expr '() nil stage requested_col (list stage) 1 (quote value))
		((symbol scalar_first_probe) stage requested_col stages)
		(lower_scalar_first_probe_expr '() nil stage requested_col stages 1 (quote value))
		((quote scalar_first_probe) stage requested_col)
		(lower_scalar_first_probe_expr '() nil stage requested_col (list stage) 1 (quote value))
		((quote scalar_first_probe) stage requested_col stages)
		(lower_scalar_first_probe_expr '() nil stage requested_col stages 1 (quote value))
		((symbol union_count) block) (lower_union_count_expr block)
		((quote union_count) block) (lower_union_count_expr block)
		(cons head tail) (cons head (map tail lower_scalar_marker_expr))
		_ expr)))

(define aggregate_expr? (lambda (expr)
	(match expr
		((symbol aggregate) _expr _reduce _neutral) true
		((quote aggregate) _expr _reduce _neutral) true
		((symbol aggregate) _expr _reduce _neutral _finalize) true
		((quote aggregate) _expr _reduce _neutral _finalize) true
		((symbol count_distinct) _expr) true
		((quote count_distinct) _expr) true
		((symbol group_concat_distinct) _expr _separator) true
		((quote group_concat_distinct) _expr _separator) true
		_ false)))

(define aggregate_count_descriptor (list 1 (quote +) 0))

/* Select the direct already-fused callback while the physical plan is still
data. An identity map needs no wrapper around its reducer, regardless of which
aggregate implements it. COUNT(*) has no source column, so its constant-one
mapping uses the native unary callback selected here. */
(define scan_mapreduce_expr (lambda (params reduce_expr mapped_expr)
	(begin
		(define callback_shape (list (quote lambda)
			(match (count params)
				0 (list (quote __scan_acc))
				1 (list (quote __scan_acc) (quote __scan_value))
				_ '())
			(list reduce_expr (quote __scan_acc)
				(match (list (count params) mapped_expr
					(equal? params (list mapped_expr)))
					'(0 1 _) 1
					'(1 _ true) (quote __scan_value)
					_ (quote __scan_non_identity)))))
		(match callback_shape
			'((symbol lambda) (list (symbol __scan_acc))
				((symbol +) (symbol __scan_acc) 1)) (quote scan_count)
			'((symbol lambda) (list (symbol __scan_acc) (symbol __scan_value))
				(cons reducer (list (symbol __scan_acc) (symbol __scan_value)))) reducer
			_ (list (quote lambda)
				(cons (quote __scan_acc) params)
				(list reduce_expr (quote __scan_acc) mapped_expr))))))

/* Only a local accumulator is known to have passed through the mapper.
Combining two independent partial states must discard NULL on both sides.
Keep that extra traversal out of the per-row reduction. */
(define count_distinct_merge (lambda (combine) (begin
	(define values (lambda (arg clean)
		(list (quote if) (list (quote list?) arg)
			(if clean arg
				(list (quote filter) arg
					(list (quote lambda) (list (quote value)) (list (quote not) (list (quote nil?) (quote value))))))
			(list (quote if) (list (quote nil?) arg) (list (quote list)) (list (quote list) arg)))))
	/* A local state starts empty or as a mapped singleton. Its prefix is
	already unique. Only new values can introduce duplicates. Independently
	produced partials still require normalization on both sides. */
	(list (quote lambda) (list (quote a) (quote b))
		(if combine
			(list (quote merge_unique)
				(list (quote list) (values (quote a) false) (values (quote b) false)))
			(list (quote reduce) (values (quote b) false)
				(list (quote lambda) (list (quote acc) (quote value))
					(list (quote if) (list (quote has?) (quote acc) (quote value))
						(quote acc) (list (quote append) (quote acc) (quote value))))
				(values (quote a) true)))))))

(define count_distinct_reduce (lambda ()
	(count_distinct_merge false)))

(define count_distinct_combine (lambda ()
	(count_distinct_merge true)))

(define count_distinct_descriptor (lambda (expr)
	(list expr (count_distinct_reduce) (list (quote list)))))

/* Ordinary scalar subqueries also carry COUNT for row presence. Compare
against one read-only form instead of allocating a reducer per aggregate.
Executable descriptors still get their own forms for optimization. */
(define count_distinct_reduce_shape (count_distinct_reduce))

(define count_distinct_descriptor? (lambda (ag)
	(match ag
		'(_expr reduce _neutral) (expression_equal? reduce count_distinct_reduce_shape)
		_ false)))

/* The modifier describes a value set, not a LIST accumulator. Keep the
ordinary aggregate tuple so binding, alias rewriting and SQL type contracts
retain their existing owners. Only the native distinct-value owner removes it. */
(define distinct_aggregate_descriptor? (lambda (ag) (match ag
	'(value ((symbol distinct_reduce) reducer) neutral) true
	'(value ((symbol distinct_reduce) reducer) neutral finalize) true
	_ false)))
(define distinct_aggregate_underlying (lambda (ag) (match ag
	'(value ((symbol distinct_reduce) reducer) neutral) (list value reducer neutral)
	'(value ((symbol distinct_reduce) reducer) neutral finalize) (list value reducer neutral finalize)
	_ (error "distinct aggregate requires its exact reducer declaration"))))
(define native_distinct_aggregate? (lambda (ag)
	(if (distinct_aggregate_descriptor? ag)
		(and (equal? (count ag) 3) (bounded_scalar_aggregate? (distinct_aggregate_underlying ag))) false)))

(define aggregate_shard_combine (lambda (ag)
	(if (count_distinct_descriptor? ag)
		(count_distinct_combine)
		(nth ag 1))))

(define aggregate_map_value_expr (lambda (ag expr)
	(if (count_distinct_descriptor? ag)
		/* A one-row group can publish its first mapped value without
		calling the reducer. Seed NULL with the empty set and evaluate
		the operand only once. */
		(list (list (quote lambda) (list (quote value))
			(list (quote if) (list (quote nil?) (quote value))
				(list (quote list)) (list (quote list) (quote value)))) expr)
		expr)))

(define extract_aggregates (lambda (expr)
	(match expr
		/* Quoted DATA owns no executable aggregate in this expression scope. */
		((symbol quote) _datum) '()
		((quote quote) _datum) '()
		/* Physical scalar probes own their child query scope. The enclosing
		aggregate descriptor, if present, still owns the whole probe operand. */
		((symbol scalar_first_probe) _stage _requested_col) '()
		((quote scalar_first_probe) _stage _requested_col) '()
		((symbol scalar_first_probe) _stage _requested_col _dependencies) '()
		((quote scalar_first_probe) _stage _requested_col _dependencies) '()
		((symbol scalar_cardinality_probe) _stage _requested_col) '()
		((quote scalar_cardinality_probe) _stage _requested_col) '()
		((symbol scalar_aggregate_probe) stage requested_col)
		(if (qassoc_get (gs_facts stage) (quote direct_group_probe) false)
			'()
			(dedupe_aggregates_by_col (merge (map (list stage requested_col) extract_aggregates))))
		((quote scalar_aggregate_probe) stage requested_col)
		(if (qassoc_get (gs_facts stage) (quote direct_group_probe) false)
			'()
			(dedupe_aggregates_by_col (merge (map (list stage requested_col) extract_aggregates))))
		((symbol count_distinct) agg_expr) (list (count_distinct_descriptor agg_expr))
		((quote count_distinct) agg_expr) (list (count_distinct_descriptor agg_expr))
		((symbol group_concat_distinct) agg_expr _separator) (list (count_distinct_descriptor agg_expr))
		((quote group_concat_distinct) agg_expr _separator) (list (count_distinct_descriptor agg_expr))
		((symbol aggregate) agg_expr agg_reduce agg_neutral) (list (list agg_expr agg_reduce agg_neutral))
		((quote aggregate) agg_expr agg_reduce agg_neutral) (list (list agg_expr agg_reduce agg_neutral))
		((symbol aggregate) agg_expr agg_reduce agg_neutral agg_finalize) (list (list agg_expr agg_reduce agg_neutral agg_finalize))
		((quote aggregate) agg_expr agg_reduce agg_neutral agg_finalize) (list (list agg_expr agg_reduce agg_neutral agg_finalize))
		(cons head tail) (dedupe_aggregates_by_col (merge (map tail extract_aggregates)))
		_ '())))

(define aggregate_finalize_expr (lambda (ag value_expr)
	(if (> (count ag) 3)
		(list (nth ag 3) value_expr)
		value_expr)))

(define aggregates_need_finalize? (lambda (ags)
	(reduce ags (lambda (needed ag)
		(or needed (or (> (count ag) 3)
			(not (nil? (scalar_order_aggregate_parts ag)))))) false)))

(define stage_aggregates_for_fields (lambda (fields)
	(dedupe_aggregates_by_col
		(merge (extract_assoc fields (lambda (_title expr) (extract_aggregates expr)))))))

(define expr_has_aggregates? (lambda (expr)
	(not (empty_list? (extract_aggregates expr)))))

(define external_column_refs_for_alias (lambda (default_alias expr)
	(match expr
		((symbol quote) _datum) '()
		((symbol count_distinct) _agg_expr) '()
		((quote count_distinct) _agg_expr) '()
		((symbol group_concat_distinct) _agg_expr _separator) '()
		((quote group_concat_distinct) _agg_expr _separator) '()
		((symbol aggregate) _agg_expr _agg_reduce _agg_neutral) '()
		((quote aggregate) _agg_expr _agg_reduce _agg_neutral) '()
		((symbol aggregate) _agg_expr _agg_reduce _agg_neutral _agg_finalize) '()
		((quote aggregate) _agg_expr _agg_reduce _agg_neutral _agg_finalize) '()
		((symbol get_column) tblvar ignorecase col col_ignorecase)
		(if (or (nil? tblvar) (equal? (resolve_column_alias tblvar default_alias) default_alias))
			'()
			(list (list (quote get_column) tblvar ignorecase col col_ignorecase)))
		((quote get_column) tblvar ignorecase col col_ignorecase)
		(if (or (nil? tblvar) (equal? (resolve_column_alias tblvar default_alias) default_alias))
			'()
			(list (list (quote get_column) tblvar ignorecase col col_ignorecase)))
		(cons head tail)
		/* A physical scalar marker owns its child query's lexical scope. Its
		inner columns are not parent grouping inputs; only actual lookup keys
		cross the group boundary, as in replace_group_expr_indexed below. */
		(if (and (symbol? head) (has? (list 'scalar_first_probe 'scalar_aggregate_probe 'scalar_cardinality_probe) head)
			(not (empty_list? tail)) (group_stage? (car tail)))
			(begin
				(define dependencies (if (and (equal? head 'scalar_first_probe) (equal? (count tail) 3))
					(coalesceNil (nth tail 2) '()) '()))
				(define caller_stages (cons (car tail) (filter dependencies group_stage?)))
				(merge_unique (map caller_stages (lambda (stage)
					(merge_unique (map (qassoc_get (gs_facts stage) 'lookup-keys '())
						(lambda (key) (external_column_refs_for_alias default_alias key))))))))
			(merge_unique (map tail (lambda (item) (external_column_refs_for_alias default_alias item)))))
		_ '())))

/* A published scalar source is a caller label only when its declared live
inputs and actual join read no other row source in this grouping input. The
published partition contract owns that role, never an alias spelling or an
inspection of producer expressions. */
(define group_source_fixed? (lambda (catalog sources src group_keys) (begin
	(define producer (if (source_is_stage_output? src) (source_stage_output_stage catalog src)
		(scoped_stage_table_relation? (source_relation src))
		(stage_by_id catalog (scoped_stage_table_id (source_relation src)))
		(not (physical_helper_relation? (source_relation src))) nil
		/* A physical name can be provisional. Retain the identity published by
		physicalization or require an explicitly captured cache descriptor. */
		(begin
			(define owner (stage_for_group_cache_source catalog src))
			(define id (get_assoc (coalesceNil (source_declarations src) '()) "group_stage_id" nil))
			(if (and (group_stage? owner)
				(if (nil? id) (not (nil? (qassoc_get (gs_facts owner) 'group_cache nil)))
					(expression_equal? id (gs_id owner)))) owner nil))))
	/* Scalar aggregates publish aggregate semantics, including a possible
	HAVING-filtered missing row. Read their actual one-row partition contract;
	a direct-probe capability predicate would incorrectly reject that case. */
	(if (not (or (scalar_value_stage? producer)
		(and (group_stage? producer)
			(expression_equal? (qassoc_get (gs_facts producer) 'null_semantics nil) 'aggregate)
			(expression_equal? (stage_result_max_rows_per_partition producer) 1)
			(expression_equal? (stage_partition_by producer) (gs_keys producer))))) false (begin
			(define facts (gs_facts producer))
			(define lookup_entry (find facts (lambda (fact)
				(expression_equal? (car fact) 'lookup-keys)) nil))
			(if (nil? lookup_entry) false (not (equal? (count lookup_entry) 2)) false (begin
				(define lookup (cadr lookup_entry))
				(define keys (gs_keys producer))
				(define matching_width (equal? (count keys) (count lookup)))
				(define global_partition (and (empty_list? lookup)
					(reduce keys (lambda (constant key)
						(and constant (empty_list? (external_column_refs_for_alias nil key)))) true)))
				(define default_alias (if (empty_list? sources) nil (source_alias (car sources))))
				(define canonical (lambda (value) (canonical_column_expr_for_alias default_alias value)))
				/* Structural indexes borrow exact canonical expression roots. Keep
				these objects for both construction and every later lookup. */
				(define bindings (map (merge (list (gs_domain producer) lookup)) canonical))
				(define join_value (canonical (coalesceNil (source_join_expr src) true)))
				(define key_index (make_group_key_index (map group_keys canonical)
					(cons join_value bindings)))
				(define join_terms (split_and_terms (coalesceNil (source_join_expr src) true)))
				(define complete_edge (if matching_width
					(reduce (split_and_terms (make_stage_binding_join_condition (source_alias src)
						(group_key_cols keys) keys lookup)) (lambda (complete term)
							(and complete (or (expression_equal? term true)
								(not (nil? (find join_terms (lambda (actual) (expression_equal? actual term)) nil)))))) true) false))
				/* A completed scalar may itself be fresh. Its partition coordinates
				and nullable join still have to be fixed within each outer group. */
				(and (or global_partition complete_edge)
					(not (query_requires_fresh_invocation?
						(cons 'list (merge (list keys bindings (list join_value)))) nil false))
					(and (reduce bindings (lambda (fixed value)
						(and fixed (reduce sources (lambda (allowed source)
							(and allowed (not (expr_refs_alias_after_group? default_alias
								(source_alias source) value key_index)))) true))) true)
						(reduce sources (lambda (fixed source)
							(and fixed (or (expression_equal? source src)
								(not (expr_refs_alias_after_group? default_alias
									(source_alias source) join_value key_index))))) true))))))))))

(define group_row_input_sources (lambda (input catalog)
	(if (query_block? input) (match (qb_sources input)
		(cons first rest) (cons first (filter rest (lambda (src)
			(not (group_source_fixed? catalog (qb_sources input) src '())))))
		_ '())
		(list input))))

/* One immutable rewrite contract carries the existing aggregate read policy
and authoritative row-input directory through the existing indexed walker. */

(define group_projection_contract (lambda (input stage aggregate_read)
	(list aggregate_read (group_row_input_sources input
		(coalesceNil (group_stage_lowering_catalog stage)
			(qassoc_get (gs_facts stage) 'stage_catalog nil))))))

/* Reuse the existing aggregate/probe-aware collector once per output. Pure
caller expressions retain their old label; a mixed row/caller expression may
carry only its free caller coordinates, never an ungrouped local row value. */

(define group_projection_inputs (lambda (row_sources default_alias fields)
	(reduce (extract_assoc fields (lambda (_title value) value)) (lambda (parts value) (begin
		(define refs (external_column_refs_for_alias nil value))
		(define local (filter refs (lambda (reference)
			(not (nil? (source_for_alias row_sources default_alias (nth reference 1) (nth reference 2)))))))
		(define callers (filter refs (lambda (reference)
			(nil? (source_for_alias row_sources default_alias (nth reference 1) (nth reference 2))))))
		(list (merge_unique (list (car parts)
			(if (or (expr_has_aggregates? value) (empty_list? callers)) '()
				(if (empty_list? local) (list (canonical_column_expr_for_alias default_alias value)) callers))))
			(merge_unique (list (cadr parts) local))))) (list '() '()))))

/* A complete declared PK fixes these requested native values. Add only the
referenced dependent coordinates, not every column or any sampled-row proof. */

(define group_functional_projection_keys (lambda (block row_sources references catalog) (begin
	(define sources (qb_sources block))
	(define alias (if (empty_list? sources) nil (source_alias (car sources))))
	(define canonical (lambda (value)
		(canonical_column_expr_for_alias alias (sql_type_lower_annotations sources value))))
	(define keys (map (qb_group block) canonical))
	(define scope (make_query_block (qb_schema block) sources (qb_fields block) (qb_where block)
		keys (qb_having block) (qb_order block) (qb_limit block) (qb_offset block)
		(qb_hidden block) (qb_stages block) (qb_facts block)))
	(define collations (qassoc_get (qb_facts block) 'group-value-collations '()))
	(define primary_sources (filter row_sources (lambda (source)
		(and (source_primary_key_grouped? scope source)
			(reduce (source_primary_key_columns source) (lambda (same column) (begin
				(define reference (list 'get_column (source_alias source) false column false))
				(and same (expression_equal? (runtime_group_value_collation scope collations reference)
					(physical_expr_collation scope reference))))) true)))))
	(define primary_keys (filter references (lambda (reference)
		(not (nil? (source_for_alias primary_sources alias (nth reference 1) (nth reference 2)))))))
	(define known_keys (merge_unique (list keys primary_keys)))
	(define fixed_sources (filter row_sources (lambda (source)
		(and (not (expression_equal? source (car sources)))
			(group_source_fixed? catalog row_sources source known_keys)))))
	(map (filter references (lambda (reference)
		(not (nil? (source_for_alias (merge (list primary_sources fixed_sources)) alias
			(nth reference 1) (nth reference 2)))))) canonical))))

/* MySQL permits ORDER BY expressions which are neither projected aggregates
nor GROUP BY keys. Preserve the grouping cardinality by selecting one value
per group instead of silently widening the group key. */

(define group_order_items_for_alias (lambda (default_alias keys order_items)
	(map (coalesceNil order_items '()) (lambda (item) (match item
		'(expr dir) (begin
			(define resolved (canonical_column_expr_for_alias default_alias expr))
			(if (or (contains? keys resolved) (expr_has_aggregates? expr))
				(list expr dir)
				(list
					(list (quote aggregate) resolved (scalar_once_reduce_first) nil)
					dir)))
		_ item)))))

(define group_key_col_name (lambda (i)
	(concat "k" i)))

(define aggregate_col_name (lambda (ag)
	(concat "agg_" (stable_structural_hash ag true))))

(define canonical_aggregate_probe_reference (lambda (stage requested_col)
	(begin
		(define ag (scalar_first_probe_aggregate stage requested_col))
		(define input (gs_input stage))
		(define stage_identity (if (source_is_base_table? input)
			(list
				(quote base-probe)
				(source_schema input)
				(source_relation input)
				(canonical_helper_expr_using input (gs_keys stage))
				(canonical_helper_expr_using input
					(coalesceNil (qassoc_get (gs_facts stage) (quote condition) true) true)))
			(group_stage_cache_relation stage)))
		(list
			stage_identity
			(if (nil? ag) requested_col
				(group_stage_aggregate_column stage ag))))))

/* Logical membership and its physical strategies read the same boolean value.
The selected primary aggregate is part of that value: a stage can publish several
outputs and stage_with_primary_aggregate has already chosen the requested one.
Keep every caller binding and the SQL presence/NULL/window policy, while the
carrier reference supplies its complete source, key and predicate recipe. */
(define membership_probe_recipe_head? (lambda (head)
	(contains? (list 'driver_membership_probe 'driver_membership_subscan_probe
		'membership_requirement_probe) head)))
(define canonical_membership_probe_recipe (lambda (stage probe) (begin
	(define primary (match (gs_aggregates stage)
		(cons aggregate _rest) aggregate
		_ (neumann_fail "membership identity" "probe stage requires its selected aggregate")))
	(define requested (group_stage_aggregate_column stage primary))
	(list 'membership-probe-value
		(canonical_aggregate_probe_reference stage requested)
		(stage_recset_value_filter_term stage "__membership_value")
		(canonical_aggregate_recipe (list (gs_domain stage)
			(qassoc_get (gs_facts stage) 'lookup-keys '()) probe
			(gs_having stage) (gs_order stage) (gs_limit stage) (gs_offset stage)
			(stage_semantic_facts '() '() (gs_facts stage))))))))

/* A scalar probe carries a complete lowering stage, including compile-session
handles. Only its carrier, requested aggregate and correlation keys identify
its value; physical annotations must never rename a persistent aggregate. */
/* Physical planning handles and their discovery directories are compile-only.
Actual operator children and every other fact retain their value semantics. */
(define canonical_aggregate_recipe (lambda (expr)
	(match expr
		((symbol query-block) schema sources fields condition grouping having ordering limit offset hidden stages facts)
		(make_query_block schema
			(canonical_aggregate_recipe sources) (canonical_aggregate_recipe fields)
			(canonical_aggregate_recipe condition) (canonical_aggregate_recipe grouping)
			(canonical_aggregate_recipe having) (canonical_aggregate_recipe ordering)
			(canonical_aggregate_recipe limit) (canonical_aggregate_recipe offset)
			(canonical_aggregate_recipe hidden) (canonical_aggregate_recipe stages)
			(canonical_aggregate_recipe (query_value_recipe_facts facts)))
		((symbol group-stage) id input domain keys aggregates having output ordering limit offset facts)
		(make_group_stage id (canonical_aggregate_recipe input)
			(canonical_aggregate_recipe domain) (canonical_aggregate_recipe keys)
			(canonical_aggregate_recipe aggregates) (canonical_aggregate_recipe having)
			(canonical_aggregate_recipe output) (canonical_aggregate_recipe ordering)
			(canonical_aggregate_recipe limit) (canonical_aggregate_recipe offset)
			(canonical_aggregate_recipe (query_value_recipe_facts facts)))
		((symbol union-block) mode branches ordering limit offset facts)
		(make_union_block mode (canonical_aggregate_recipe branches)
			(canonical_aggregate_recipe ordering) (canonical_aggregate_recipe limit)
			(canonical_aggregate_recipe offset)
			(canonical_aggregate_recipe (query_value_recipe_facts facts)))
		((symbol quote) _datum) expr
		((quote quote) _datum) expr
		(cons head tail)
		(match tail
			(cons stage (cons requested_col rest))
			(if (and (group_stage? stage) (empty_list? rest) (membership_probe_recipe_head? head))
				(canonical_membership_probe_recipe stage requested_col)
				(if (and (group_stage? stage) (contains? (list (quote scalar_first_probe)
					(quote scalar_aggregate_probe) (quote scalar_cardinality_probe)) head))
					(list head (canonical_aggregate_probe_reference stage requested_col)
						(canonical_aggregate_recipe (gs_domain stage)))
					(cons (canonical_aggregate_recipe head) (map tail canonical_aggregate_recipe))))
			_ (cons (canonical_aggregate_recipe head) (map tail canonical_aggregate_recipe)))
		_ expr)))

/* Aggregate descriptors still carry aliases because they must execute against
the current logical input. Persistent keytable columns must not. Resolve every
column to (source role, schema, base relation, physical column) for the name;
the enclosing carrier identity supplies the remaining query context. */
(define aggregate_col_name_using (lambda (input ag)
	/* The carrier already identifies the complete input graph, keys, and filter.
	The column therefore identifies only the aggregate recipe. Normalize source
	aliases by role so equivalent SQL aliases converge while self-join sides stay
	distinct, and do not let eager physical preparation rename the recipe. */
	(if (equal? ag aggregate_count_descriptor)
		(aggregate_col_name ag)
		(begin
			(define ag (canonical_aggregate_recipe ag))
			(define local_aliases (source_aliases (canonical_helper_sources input)))
			(define referenced_aliases (stage_semantic_expr_aliases ag))
			(define outer_aliases (filter referenced_aliases (lambda (alias)
				(not (contains? local_aliases alias)))))
			(define alias_map (merge (list
				(stage_semantic_alias_entries local_aliases "__aggregate_local_")
				(stage_semantic_alias_entries outer_aliases "__aggregate_outer_"))))
			(concat "agg_" (stable_structural_hash (list
				"canonical-aggregate-v7-query-value-recipes"
				(stage_semantic_rewrite_expr alias_map '() ag)) true))))))

/* Physical payloads consume the semantic aggregate receipt frozen before
caller coordinates become lambda parameters. Re-deriving a child's application
from its old lookup labels would reintroduce disposable outer aliases. */
(define group_cache_payload_name (lambda (stage aggregate)
	(begin
		(define signatures ((qassoc_get (gs_facts stage) (quote cache_identity_index) (lambda () '()))))
		(define columns (get_assoc signatures (concat (gs_id stage) ":columns")))
		(define frozen (get_assoc columns (group_stage_aggregate_column stage aggregate)))
		(define recipe (if (nil? frozen)
			((group_cache_identity_rewriter stage signatures) (canonical_aggregate_recipe aggregate))
			frozen))
		(concat "agg_" (stable_structural_hash
			(list "cache-payload-v2-declared-aggregate" recipe) true)))))

/* A logical stage publishes aggregate output columns before physical binding.
Its executable descriptors may subsequently use lexical domain parameters.
Keep those names as a compile-only interface, independent of the parameters. */
(define group_stage_aggregate_columns (lambda (stage) (begin
	(define columns (qassoc_get (gs_facts stage) 'aggregate_output_columns nil))
	(if (nil? columns)
		(map (gs_aggregates stage) (lambda (ag) (aggregate_col_name_using (gs_input stage) ag))) columns))))
(define freeze_group_stage_aggregate_outputs (lambda (stage)
	(if (nil? (qassoc_get (gs_facts stage) 'aggregate_output_columns nil))
		(group_stage_with_facts stage (qassoc_set (gs_facts stage) 'aggregate_output_columns
			(group_stage_aggregate_columns stage))) stage)))
(define group_stage_aggregate_column (lambda (stage aggregate) (begin
	(define columns (qassoc_get (gs_facts stage) 'aggregate_output_columns nil))
	(if (nil? columns) (aggregate_col_name_using (gs_input stage) aggregate)
		(begin
			(define indices (produceN (count (gs_aggregates stage))))
			(define exact (find indices (lambda (i)
				(expression_equal? aggregate (nth (gs_aggregates stage) i))) nil))
			/* Final projection expressions can still use the equivalent qualified
			SQL spelling. Resolve that recipe to its declared aggregate ordinal. */
			(define position (if (nil? exact) (begin
				(define recipe (aggregate_col_name_using (gs_input stage) aggregate))
				(find indices (lambda (i) (equal? recipe
					(aggregate_col_name_using (gs_input stage) (nth (gs_aggregates stage) i)))) nil)) exact))
			(if (nil? position)
				/* Physical empty-group filtering may add the canonical COUNT. */
				(if (expression_equal? aggregate aggregate_count_descriptor)
					(aggregate_col_name aggregate_count_descriptor)
					(neumann_fail "build_queryplan" "aggregate is outside its stage output contract"))
				(nth columns position)))))))

(define dedupe_aggregates_by_col (lambda (ags)
	(begin
		/* Aggregate descriptors are immutable planner ASTs. Keep the exact
		structural identity here instead of repeatedly serializing every prior
		descriptor into its canonical column hash. */
		(define seen (make_structural_catalog))
		(reduce (coalesceNil ags '()) (lambda (acc ag)
			(if (seen ag)
				acc
				(begin
					(seen ag true)
					(merge acc (list ag)))))
			'()))))

(define group_table_name (lambda (schema label input_identity keys condition)
	/* The readable label is not an identity. The hash covers the canonical input
	graph, source-role-aware keys, and complete filter, so equivalent aliases
	converge while self-join roles and different predicates remain separated.
	Version 11 also separates logical value recipes from planning contexts. Older
	warm carriers remain independent until ordinary cache eviction; never reuse
	their rewritten literal values or compiled value programs. */
	(concat ".grp:" label ":" (stable_structural_hash (list
		"canonical-group-keytable-v11-query-value-recipes" schema input_identity keys condition) true))))

(define range_group_table_name (lambda (schema label input_identity point_keys range_keys condition)
	/* Version 7 separates logical value recipes while retaining NULL coordinates. Cache tables are disposable helpers, so a new
	canonical identity is the upgrade boundary instead of mutating stale layouts. */
	(concat ".grp:" label ":" (stable_structural_hash (list
		"canonical-range-group-keytable-v7-query-value-recipes"
		schema input_identity point_keys range_keys condition
		"ordered-cut-boundaries-v1") true))))

/* Persistent helper objects must be named by the physical data they represent,
not by disposable SQL aliases. Source position remains part of the identity so
self-joins of the same base table still describe two distinct row roles. */
(define canonical_helper_sources (lambda (input)
	(if (group_stage? input)
		(canonical_helper_sources (gs_input input))
		(if (query_block? input)
			(qb_sources input)
			(if (union_block? input)
				(if (empty_list? (union_branches input)) '()
					(qb_sources (car (union_branches input))))
				(if (source_is_base_table? input) (list input) '()))))))

(define canonical_helper_source_role_from (lambda (sources ref_alias ignorecase pos)
	(match sources
		(cons src rest)
		(if (if ignorecase
			(equal?? ref_alias (source_alias src))
			(equal? ref_alias (source_alias src)))
			(list pos src)
			(canonical_helper_source_role_from rest ref_alias ignorecase (+ pos 1)))
		_ nil)))

(define canonical_helper_source_role (lambda (sources default_alias tblvar tbl_ignorecase)
	/* Resolve role and source in one pass. Calling source_for_alias and then
	searching its position performed two linear source walks per column node. */
	(canonical_helper_source_role_from sources
		(resolve_column_alias tblvar default_alias)
		tbl_ignorecase
		0)))

(define canonical_helper_expr_using (lambda (input expr)
	(begin
		(define sources (canonical_helper_sources input))
		(define default_alias (if (empty_list? sources) nil (source_alias (car sources))))
		(define sole_source (if (single_source? sources) (car sources) nil))
		/* Parser flags already define identifier semantics. Normalize insensitive
		references directly instead of consulting table metadata for every repeated
		aggregate reader; sensitive identifiers retain their exact physical name. */
		(define canonical_col (lambda (col ignorecase)
			(if (and (string? col) ignorecase) (toLower col) col)))
		(define rewrite (lambda (node)
			(if (group_stage? node)
				(list (quote aggregate-stage) (group_stage_cache_relation node))
				(match node
					((symbol quote) _datum) node
					((quote quote) _datum) node
					((symbol scalar_first_probe) stage requested_col)
					(list (quote scalar_first_probe) (canonical_aggregate_probe_reference stage requested_col))
					((quote scalar_first_probe) stage requested_col)
					(list (quote scalar_first_probe) (canonical_aggregate_probe_reference stage requested_col))
					((symbol scalar_first_probe) stage requested_col _stages)
					(list (quote scalar_first_probe) (canonical_aggregate_probe_reference stage requested_col))
					((quote scalar_first_probe) stage requested_col _stages)
					(list (quote scalar_first_probe) (canonical_aggregate_probe_reference stage requested_col))
					((symbol scalar_aggregate_probe) stage requested_col)
					(list (quote scalar_aggregate_probe) (canonical_aggregate_probe_reference stage requested_col))
					((quote scalar_aggregate_probe) stage requested_col)
					(list (quote scalar_aggregate_probe) (canonical_aggregate_probe_reference stage requested_col))
					((symbol scalar_cardinality_probe) stage requested_col)
					(list (quote scalar_cardinality_probe) (canonical_aggregate_probe_reference stage requested_col))
					((quote scalar_cardinality_probe) stage requested_col)
					(list (quote scalar_cardinality_probe) (canonical_aggregate_probe_reference stage requested_col))
					((symbol get_column) tblvar tbl_ignorecase col col_ignorecase) (begin
						/* Most helper expressions address one base source. Avoid rebuilding
						a role lookup for that overwhelmingly common planner hot path. */
						(define role (if (and (not (nil? sole_source))
							(source_alias_matches? sole_source default_alias tblvar tbl_ignorecase))
							(list 0 sole_source)
							(canonical_helper_source_role sources default_alias tblvar tbl_ignorecase)))
						(if (nil? role)
							(list (quote outer-column) tblvar col)
							(begin
								(define src (nth role 1))
								(list (quote base-column) (nth role 0)
									(source_schema src) (canonical_aggregate_recipe (source_storage_relation src))
									(resolve_physical_column_name src col col_ignorecase)))))
					((quote get_column) tblvar tbl_ignorecase col col_ignorecase)
					(rewrite (list (symbol "get_column") tblvar tbl_ignorecase col col_ignorecase))
					(cons head tail) (cons (rewrite head) (map tail rewrite))
					_ (if (symbol? node)
						(match (string node)
							(concat alias "." col) (begin
								(define role (canonical_helper_source_role sources default_alias alias false))
								(if (nil? role)
									node
									(begin
										(define src (nth role 1))
										(list (quote base-column) (nth role 0)
											(source_schema src) (canonical_aggregate_recipe (source_storage_relation src)) col))))
							_ node)
						node)))))
		(rewrite expr))))

/* Cache recipes are functions of physical source columns and explicit domain
inputs. SQL aliases (including the aliases of range/snapshot drivers) are not
part of that function. Keep this identity separate from logical stage dedup. */
(define group_cache_identity_bindings (lambda (stage)
	(begin
		(define point (mapIndex (range_stage_point_domain stage) (lambda (i expr)
			(list expr (list (quote cache-point) i)))))
		(define ranges (merge (mapIndex (range_stage_domains stage) (lambda (i domain)
			(list
				(list (range_domain_from domain) (list (quote cache-range-from) i))
				(list (range_domain_to domain) (list (quote cache-range-to) i)))))))
		(define snapshot (qassoc_get (gs_facts stage) (quote contribution-domain) nil))
		(merge (list point ranges
			(if (nil? snapshot) '()
				(list (list (nth snapshot 2) (list (quote cache-snapshot) 0)))))))))

/* Logical aggregate output labels are an interface, not a persistent column
identity. Resolve each referenced output to its own physical recipe, so adding
an unrelated aggregate cannot rename an embedded calculation. */
(define group_cache_column_identity (lambda (sources signatures alias insensitive col col_insensitive)
	(begin
		(define src (source_for_alias sources
			(if (empty_list? sources) nil (source_alias (car sources))) alias insensitive))
		(define columns (if (and (not (nil? src)) (source_is_stage_output? src))
			(get_assoc signatures (concat (nth (source_relation src) 1) ":columns")) nil))
		(coalesceNil (get_assoc columns col)
			(if (and src (source_is_base_table? src))
				(resolve_physical_column_name src col col_insensitive) (if col_insensitive (toLower col) col))))))

/* Keep recursive traversal in one named procedure. Repeatedly adapting a
large local recursive callback makes serial map setup walk its body per node. */
/* A canonical source role already owns this immutable relation inside one
rewriter context. Cache only its actual recipe, retaining every UNION/body/
capture value. Stage-output IDs remain strings; role keys are separate tuples.
The unchanged visitor owns initial binding precedence and every computation. */
(define group_cache_source_relation_recipe (lambda (context target)
	(begin
		(define relation (nth target 3))
		(define recipes (nth context 3))
		(define key (list 'cache-source-relation (nth target 1)))
		(define previous (recipes key))
		(if (if (nil? previous) false (identical? (car previous) relation))
			(cadr previous)
			(begin
				/* Look up the original source before normalization allocates a new tree. */
				(define rewritten (group_cache_rewrite_identity context (canonical_aggregate_recipe relation)))
				(recipes key (list relation rewritten))
				rewritten)))))

/* Match only an actual relation value selected by this context's source
constructor. Equal but separately constructed expressions retain their owner. */
(define group_cache_owned_source_target (lambda (targets node)
	(match targets
		(cons target rest) (if (identical? node (nth target 3)) target
			(group_cache_owned_source_target rest node))
		_ nil)))

(define group_cache_rewrite_identity (lambda (context node)
	(begin
		/* A lowered scalar or membership probe carries an annotated stage/catalog.
		Only its source recipe and domain identify its value, never that planner
		state. Compact it before traversing or hashing the surrounding filter. */
		(define node (match node
			(cons head (cons stage (cons _value rest)))
			(if (group_stage? stage)
				(if (or (and (empty_list? rest) (membership_probe_recipe_head? head))
					(contains? (list 'scalar_first_probe 'scalar_aggregate_probe 'scalar_cardinality_probe) head))
					(canonical_aggregate_recipe node) node) node)
			_ node))
		(begin
			(define binding (if (list? node) ((nth context 2) node) nil))
			(if (not (nil? binding)) binding
				(match node
					/* An exact whole-node domain binding above still owns precedence. */
					((symbol quote) _datum) node
					((quote quote) _datum) node
					((symbol outer-column) alias col)
					(group_cache_rewrite_identity context (list (quote get_column) alias false col false))
					((symbol get_column) alias insensitive col col_insensitive)
					(begin
						(define target (stage_merge_lookup (nth context 4) alias alias))
						(list (quote get_column)
							(if (list? target)
								(list (car target) (nth target 1) (nth target 2) (group_cache_source_relation_recipe context target)) target)
							false (group_cache_column_identity (nth context 0) (nth context 1) alias insensitive col col_insensitive) false))
					((quote get_column) alias insensitive col col_insensitive)
					(group_cache_rewrite_identity context (list (symbol "get_column") alias insensitive col col_insensitive))
					((symbol stage-output) id)
					(begin
						(define signatures (nth context 1))
						(define source_recipes (nth context 3))
						(define cached (source_recipes id))
						(if (not (nil? cached)) cached
							(source_recipes id (list (quote cache-application)
								(coalesceNil (get_assoc signatures id) id)
								(map (coalesceNil (get_assoc signatures (concat id ":bindings")) '()) (lambda (item) (group_cache_rewrite_identity context item)))))))
					(cons head tail) (cons (group_cache_rewrite_identity context head) (map tail (lambda (item) (group_cache_rewrite_identity context item))))
					_ (if (symbol? node)
						(match (string node)
							(concat alias "." col)
							(group_cache_rewrite_identity context (list (quote get_column) alias false col false))
							_ node)
						node)))))))

/* Bindings and their necessary list widths have one immutable seed owner.
The native structural catalog remains the final equality/collision authority.
Its SourceInfo-transparent equality can match an opaque wrapped list key, so
any non-list seed conservatively disables the width shortcut. The optional
native collision test mode changes no SQL/planner policy. */
(define group_cache_identity_binding_lookup (lambda (seed collision_test)
	(begin
		(define catalog (make_structural_catalog collision_test))
		(map seed (lambda (entry)
			(if (nil? (catalog (car entry))) (catalog (car entry) (cadr entry)) nil)))
		(define complete (reduce seed (lambda (known entry)
			(and known (list? (car entry)))) true))
		(define widths (reduce seed (lambda (found entry)
			(if (list? (car entry)) (set_assoc found (string (count (car entry))) true) found)) '()))
		(define lookup (catalog))
		(lambda (node)
			(if (list? node)
				(if (or (not complete) (has_assoc? widths (string (count node)))) (lookup node) nil)
				nil)))))

(define group_cache_identity_rewriter (lambda (stage signatures)
	(begin
		(define input (gs_input stage))
		(define sources (canonical_helper_sources input))
		(define bindings (group_cache_identity_binding_lookup
			(group_cache_identity_bindings stage) nil))
		(define source_recipes (make_structural_catalog))
		(define outer (filter (merge_unique (list
			(stage_semantic_expr_aliases (list (map sources source_join_expr)
				(if (query_block? input)
					(list (qb_where input) (qb_group input) (qb_having input) (qb_order input)) '())))
			(stage_semantic_expr_aliases (gs_domain stage))
			(stage_semantic_expr_aliases (gs_keys stage))
			(stage_semantic_expr_aliases (qassoc_get (gs_facts stage) (quote condition) true))))
			(lambda (alias) (not (contains? (source_aliases sources) alias)))))
		(define aliases (merge (list
			(mapIndex sources (lambda (i src) (list (source_alias src)
				(list (quote cache-source) i (source_schema src)
					(source_storage_relation src)))))
			(stage_semantic_alias_entries outer "__cache_input_"))))
		(define context (list sources signatures bindings source_recipes aliases))
		/* These exact constructor records precede the outer-alias labels. */
		(define source_targets (map (slice aliases 0 (count sources)) cadr))
		(lambda (node) (begin
			(define target (group_cache_owned_source_target source_targets node))
			(if (nil? target) (group_cache_rewrite_identity context node)
				(group_cache_source_relation_recipe context target)))))))

(define canonical_group_input_identity (lambda (stage rewrite)
	(begin
		(define input (gs_input stage))
		(define sources (canonical_helper_sources input))
		(define source_identity (lambda (src)
			(list (source_schema src)
				(rewrite (source_storage_relation src))
				/* A replacement logical table cannot reuse the predecessor's
				cached aggregates. This catalog identity survives rename/rebuild;
				physical helper generations remain identified by their recipes. */
				(if (and (source_is_base_table? src) (string? (source_storage_relation src)) (not (strlike (source_storage_relation src) ".%")))
					(begin
						(define relation (table (source_schema src) false (source_storage_relation src) false nil))
						(if relation (show relation "identity") nil)) nil)
				(source_outer? src)
				(rewrite (source_join_expr src)))))
		(if (query_block? input)
			(list (quote query-domain) (qb_schema input)
				(map sources source_identity)
				(rewrite (qb_where input))
				(rewrite (qb_group input))
				(rewrite (qb_having input))
				(if (and (nil? (qb_limit input)) (nil? (qb_offset input))) '()
					(rewrite (qb_order input)))
				(qb_limit input) (qb_offset input))
			(if (source_is_base_table? input) (source_identity input)
				(rewrite (canonical_aggregate_recipe input)))))))

/* Bottom-up source recipes, not logical stage IDs or SELECT output names,
identify embedded calculations. Aggregates belong here only when they are an
input relation of another carrier, never in that carrier's own row domain. */

(define group_cache_identity_visit (lambda (id_index stage index visiting)
	(if (not (group_stage? stage)) index
		(begin
			(define id (gs_id stage))
			(define stage (coalesceNil (get_assoc id_index id) stage))
			(if (has_assoc? index id) index
				(begin
					(if (contains? visiting id)
						(neumann_fail "cache identity" "cyclic stage dependency") true)
					/* The source catalog is not an execution order. Resolve each
					known child recipe before hashing its parent's source/columns;
					otherwise an alias-dependent logical ID becomes persistent identity. */
					(define index (reduce
						(group_stage_direct_dependencies_using_indexes id_index '() stage)
						(lambda (index child)
							(group_cache_identity_visit id_index child index (cons id visiting))) index))
					(define rewrite (group_cache_identity_rewriter stage index))
					(define columns (reduce (gs_aggregates stage) (lambda (columns ag)
						(set_assoc columns (group_stage_aggregate_column stage ag)
							(list (quote cache-aggregate) (stable_structural_hash
								(rewrite ag) true)))) '()))
					/* Both names describe the same input in this rewriter scope.
					Resolve the native identity and rewrite the input only once. */
					(define input_identity (canonical_group_input_identity stage rewrite))
					(define recipe (concat "cache-recipe-v1:" (stable_structural_hash (list
						input_identity
						(rewrite (range_stage_point_keys stage))
						(rewrite (map (range_stage_domains stage) range_domain_inner))
						(rewrite (qassoc_get (gs_facts stage) (quote condition) true))
						(rewrite (gs_having stage))
						(rewrite (gs_order stage))
						(gs_limit stage) (gs_offset stage)
						(rewrite
							(stage_semantic_facts '() '() (gs_facts stage)))) true)))
					(set_assoc (set_assoc (set_assoc (set_assoc index (gs_id stage) recipe)
						(concat (gs_id stage) ":columns") columns)
						(concat (gs_id stage) ":bindings") (map (group_cache_identity_bindings stage) car))
						/* Reuse this stage's physical descriptor without repeating source
						resolution. It still carries this invocation's own bindings. */
						(concat (gs_id stage) ":cache") (group_cache_for_input stage rewrite input_identity))))))))


(define group_cache_identity_index (lambda (stages)
	(begin
		(define id_index (stage_dependency_id_index stages))
		(reduce stages (lambda (index stage)
			(group_cache_identity_visit id_index stage index '())) '()))))


(define canonical_orc_column_name (lambda (kind src payload)
	/* ORCs live on one base table. Their identity is the table plus the complete
	physical window recipe; SELECT aliases and read-time LIMIT/OFFSET are absent. */
	(concat "__orc_" kind "_" (stable_structural_hash (list
		"canonical-orc-v4-query-value-recipes"
		(list (source_schema src) (source_storage_relation src))
		payload) true))))

/* CONTRACT: make_group_cache publishes the complete immutable physical
cell layout: (schema relation coordinate-names equality-access). Every cache
uses the native table carrier. Coordinates follow the declared dimension
order; each dimension kind has its own axis numbering, including interleaved
kinds. Names and access slots are derived together once, before publication.
Consumers accept this descriptor directly; they never rebuild its layout or
retain request state. This tuple is plan metadata, not a persisted format;
physical relation and column names retain their existing identity. */
(define make_group_cache (lambda (schema relation dimensions)
	(begin
		(define names (group_cache_coordinate_names dimensions))
		(list schema relation names (group_cache_cell_access names)))))

(define group_cache_dimension_names (lambda (cache) (nth cache 2)))
(define group_cache_access (lambda (cache) (nth cache 3)))

/* Range cuts may leave the point domain only when their semantic uses are
exactly the additive filter. A cut used in a payload or a scalar dependency
remains a point input; splitting it would change the aggregate's function. */
(define snapshot_group_range_terms (lambda (domain)
	(merge (list
		(if (range_domain_unbounded_from? domain) '()
			(list (list (if (equal? (range_domain_from_kind domain) 0) (quote >=) (quote >))
				(range_domain_inner domain) (range_domain_from domain))))
		(if (range_domain_unbounded_to? domain) '()
			(list (list (if (equal? (range_domain_to_kind domain) 0) (quote <) (quote <=))
				(range_domain_inner domain) (range_domain_to domain))))))))

(define snapshot_group_ranges (lambda (stage)
	(begin
		(define proof (qassoc_get (gs_facts stage) (quote contribution-domain) nil))
		(define domains (range_stage_domains stage))
		(define input (gs_input stage))
		(if (or (nil? proof) (empty_list? domains) (not (query_block? input))) '()
			(begin
				(define terms (merge (map domains snapshot_group_range_terms)))
				(define residual (filter (split_and_terms (qb_where input)) (lambda (term)
					(not (contains? terms term)))))
				(define semantic (list residual (gs_aggregates stage)
					(qassoc_get (gs_facts stage) 'snapshot-selection-keys (gs_keys stage))
					(map (qb_sources input) source_join_expr)))
				(filter domains (lambda (domain)
					(and (not (nil? (direct_column_name_for_alias (car proof) (range_domain_inner domain))))
						(reduce (list (range_domain_from domain) (range_domain_to domain)) (lambda (safe bound)
							(and safe (or (symbol? bound)
								(and (not (contribution_expr_contains? bound semantic))
									(not (reduce (nth proof 6) (lambda (used selection)
										(or used (contribution_expr_contains? bound (cadr selection)))) false)))))) true)))))))))

(define snapshot_group_fixed_inputs (lambda (stage)
	(begin
		(define proof (qassoc_get (gs_facts stage) (quote contribution-domain) nil))
		(define bounds (merge (map (snapshot_group_ranges stage) (lambda (domain)
			(list (range_domain_from domain) (range_domain_to domain))))))
		(filter (nth proof 4) (lambda (binding) (not (contains? bounds binding)))))))

/* Add a cell restriction to the physical producer while retaining all SQL
residuals. Requested disjoint cells are subsets of the original interval, so
its original filter remains valid for both full builds and delta evaluation. */
(define snapshot_group_cell_stage (lambda (stage)
	(begin
		(define domains (snapshot_group_ranges stage))
		(define input (gs_input stage))
		(if (empty_list? domains) stage
			(begin
				(define where (combine_where_terms (cons (qb_where input) (mapIndex domains (lambda (axis domain)
					(begin
						(define names (map (range_cache_axis_boundary_names axis) (lambda (name) (symbol (concat "__group_cell_" name)))))
						(range_cache_value_inside_expr (range_domain_inner domain)
							(nth names 0) (nth names 1) (nth names 2) (nth names 3)))))) true))
				(define cell_input (make_query_block (qb_schema input) (qb_sources input) (qb_fields input) where
					(qb_group input) (qb_having input) (qb_order input) (qb_limit input) (qb_offset input)
					(qb_hidden input) (qb_stages input) (qb_facts input)))
				(make_group_stage (gs_id stage) cell_input (gs_domain stage) (gs_keys stage) (gs_aggregates stage)
					(gs_having stage) (gs_output stage) (gs_order stage) (gs_limit stage) (gs_offset stage) (gs_facts stage)))))))

(define group_stage_cell_cache (lambda (stage dimensions)
	(make_group_cache (group_stage_schema stage)
		(concat (group_stage_cache_relation stage) ":cells-v3:"
			(stable_structural_hash (map dimensions car) true)) dimensions)))

(define group_stage_snapshot_cache (lambda (stage)
	(group_stage_cell_cache stage (merge (list
		(map (snapshot_group_fixed_inputs stage) (lambda (key) (list (quote point) key)))
		(snapshot_group_ranges stage)
		(qassoc_get (gs_facts stage) (quote snapshot-domains) '()))))))

/* All group-cache carriers use storage-engine tables and the same catalog,
initialization and eviction ownership. Dimensions describe keys, never owners. */
(define group_cache_create (lambda (schema name columns options ifnotexists tx)
	(createtable schema name columns options ifnotexists tx)))

(define group_cache_coordinate_names (lambda (dimensions)
	(merge (mapIndex dimensions (lambda (i dimension)
		(!begin
			(define kind (car dimension))
			(define axis (count (filter (slice dimensions 0 i) (lambda (d) (equal? (car d) kind)))))
			(match kind
				(symbol point) (list (group_key_col_name axis))
				(symbol range-domain) (range_cache_axis_boundary_names axis)
				(symbol snapshot) (list (concat "snapshot_" axis))
				_ (error "unknown group cache dimension"))))))))

(define group_cache_cell_skip_prewarm (lambda () false))
(define group_cache_cell_unset_payload (lambda () nil))

(define group_cache_ensure_cells (lambda (cache payload tx sources)
	(!begin
		(define names (group_cache_dimension_names cache))
		(group_cache_create (group_cache_schema cache) (group_cache_relation cache)
			(cons (list "unique" "group" names)
				(map names (lambda (name) (list "column" name "any" '() '("collate" "bin")))))
			'("engine" "cache" "runtime_only" true) true tx)
		/* A missing/invalid payload evaluates to nil. It is filled under source
		read locks; native dependency triggers invalidate it on logical writes.
		The callback is stateless and retains no request or normalized bindings. */
		(createcolumn (table (group_cache_schema cache) false (group_cache_relation cache) false tx)
			payload "any" '() (list "temp" true "runtime_only" true "dependencies" sources
				"filtercols" '() "filter" group_cache_cell_skip_prewarm) '() group_cache_cell_unset_payload tx)
		true)))

(define group_cache_cell_access (lambda (names)
	(cons (compiled_scan_access_header (count names) "" 0 -1)
		(mapIndex names (lambda (i name) (scan_boundary "equal" name i i true true "bin" true))))))

(define group_cache_read_cell (lambda (cache coordinates payload tx)
	(!begin
		(define carrier (table (group_cache_schema cache) false (group_cache_relation cache) false tx))
		(if (or (nil? carrier) (nil? (resolve_column_name (group_cache_schema cache) (group_cache_relation cache) payload false))) nil
			(scan tx carrier (group_cache_access cache)
				coordinates '() (lambda () true)
				(list payload) (lambda (_ value) value) nil (lambda (a b) (coalesceNil a b)) false)))))

(define group_cache_write_cell (lambda (cache coordinates payload value tx)
	(!begin
		(define carrier (table (group_cache_schema cache) false (group_cache_relation cache) false tx))
		(insert carrier (group_cache_dimension_names cache) (list coordinates)
			'() (lambda () true) false nil tx)
		(scan tx carrier (group_cache_access cache)
			coordinates '() (lambda () true) (list (concat "$set:" payload))
			(lambda (_ write) (write value)) nil nil false))))

/* Admission records actual work, never an assumed future request count. A
producer may publish its already computed scalar after paying the extra storage
cost. Building additional state (snapshot contributions) waits for a later call. */
(define group_cache_observe (lambda (cache threshold tx cold retain)
	(!begin
		(define started (nanotime))
		(define result (cold))
		(group_cache_candidate_accumulate (group_cache_relation cache) (- (nanotime) started) nil)
		(if (and (not (nil? retain)) (group_cache_work_paid? tx (group_cache_relation cache) threshold))
			(if (retain result) (group_cache_candidate_delete tx (group_cache_relation cache)) false) false)
		result)))

(define group_cache_execute (lambda (cache threshold tx direct cached retain)
	(!begin
		(define producers (group_cache_producer_pair direct))
		(define actual_direct (if (nil? producers) direct (car producers)))
		(define actual_cold (if (nil? producers) direct (cadr producers)))
		(if (tx_requires_query_local_cache tx) (actual_direct)
			(if (or (not (nil? (table (group_cache_schema cache) false (group_cache_relation cache) false tx)))
				(group_cache_work_paid? tx (group_cache_relation cache) threshold))
				(!begin
					(define result (cached))
					(group_cache_candidate_delete tx (group_cache_relation cache))
					result)
				(match retain
					((symbol snapshot-point) payload fixed axis population sources)
					/* The first direct result and its publication must observe the
					same source view. Never expose a private result to a later reader. */
					(with_cache_sources tx (sources) (lambda ()
						(group_cache_observe cache threshold tx actual_cold (lambda (value)
							(if (snapshot_group_shareable? tx axis population)
								(group_cache_retain_value cache (snapshot_point_payload payload)
									(append (fixed) axis) tx (sources) value) false)))) actual_direct)
					_ (group_cache_observe cache threshold tx actual_cold retain)))))))

(define group_cache_schema (lambda (cache) (nth cache 0)))
(define group_cache_relation (lambda (cache) (nth cache 1)))

(define group_stage_schema (lambda (stage)
	(begin
		(define input (gs_input stage))
		(if (or (union_block? input) (query_block? input))
			(logical_relation_schema input) (source_schema input)))))

(define group_stage_input_alias (lambda (stage)
	(begin
		(define input (gs_input stage))
		(if (union_block? input)
			(qassoc_get (union_facts input) (quote alias) "__union")
			(if (query_block? input)
				/* A FROM-less producer owns one implicit row, but no source
				alias. Its bound expressions keep the ordinary nil default. */
				(if (empty_list? (qb_sources input)) nil
					(source_alias (car (qb_sources input))))
				(source_alias input))))))

(define group_stage_input_name (lambda (stage)
	(begin
		(define input (gs_input stage))
		(if (union_block? input)
			(concat "union:" (stable_structural_hash (canonical_aggregate_recipe input) false))
			(if (query_block? input)
				(concat "query:" (stable_structural_hash (canonical_aggregate_recipe input) false))
				(source_relation input))))))

(define canonical_group_stage_cache (lambda (stage rewrite)
	(group_cache_for_input stage rewrite (canonical_group_input_identity stage rewrite))))

(define group_cache_for_input (lambda (stage rewrite input_identity)
	(begin
		(define schema (group_stage_schema stage))
		(define input (gs_input stage))
		(define label (if (source_is_base_table? input) (source_relation input)
			(if (union_block? input) "union" "query")))
		(define range_domains (range_stage_domains stage))
		(define raw_keys (gs_keys stage))
		(define keys (if (empty_list? raw_keys) '(1) raw_keys))
		(define condition (coalesceNil (qassoc_get (gs_facts stage) (quote condition) true) true))
		/* Only a changed comparison contract needs a distinct key table.
		Keep ordinary maintained groups on their existing identities. */
		(define canonical_keys (rewrite (if (empty_list? (qassoc_get (gs_facts stage) 'group-value-collations '())) keys
			(map keys (lambda (key) (begin
				(define comparison (group_operand_collation stage key))
				(if (group_text_key? stage key) (list 'text-key comparison key)
					(equal? comparison (physical_expr_collation input key)) key
					(list 'collated-key comparison key))))))))
		(make_group_cache schema (if (empty_list? range_domains)
			(group_table_name schema label input_identity canonical_keys
				(rewrite condition))
			(range_group_table_name schema label input_identity canonical_keys
				/* Outer cuts are cell values, not cache identity. Keeping only the
				inner axes lets differently named month/week/day drivers share and
				split the same disjoint partition. Cut kinds remain stored per cell. */
				(rewrite
					(map range_domains range_domain_inner))
				(rewrite
					(range_stage_invariant_condition stage))))
			(merge (list (map keys (lambda (key) (list (quote point) key))) range_domains))))))

(define group_stage_default_cache (lambda (stage signatures)
	(canonical_group_stage_cache stage (group_cache_identity_rewriter stage signatures))))

(define group_stage_cache (lambda (stage)
	(begin
		(define cached (qassoc_get (gs_facts stage) (quote group_cache) nil))
		/* Analysis and cost probes have no semantic index yet and deliberately use
		the cheap provisional identity. Physical preparation passes its shared index. */
		(if (nil? cached) (group_stage_default_cache stage
			((qassoc_get (gs_facts stage) (quote cache_identity_index) (lambda () '())))) cached))))

(define group_stage_cache_relation (lambda (stage)
	(group_cache_relation (group_stage_cache stage))))

(define group_stage_cache_schema (lambda (stage)
	(group_cache_schema (group_stage_cache stage))))

(define group_key_cols (lambda (keys)
	(map (produceN (count keys)) group_key_col_name)))

/* The domain publishes coordinates, not every subexpression used by a caller
when producing a coordinate. Inner session dependencies are already explicit
standalone coordinates from session_domain_pairs. A computed caller key can
contain session reads without publishing those leaves as independent keys. */
(define group_stage_session_domain_keys (lambda (stage)
	(merge_unique (list (filter (map (gs_domain stage) query_session_read_expr)
		(lambda (coordinate) (not (nil? coordinate))))))))

(define group_stage_session_key_pairs (lambda (stage keys key_names)
	(map (group_stage_session_domain_keys stage) (lambda (expr)
		(begin
			(define direct_idx (group_key_expr_index keys expr))
			(define lookup_idx (group_key_expr_index
				(coalesceNil (qassoc_get (gs_facts stage) (quote lookup-keys) '()) '())
				expr))
			(define idx (if (not (nil? direct_idx)) direct_idx lookup_idx))
			(if (nil? idx)
				(neumann_fail "build_queryplan" (concat "session domain expression is not a group key: "
					(serialize expr) " in " (serialize keys)))
				(if (>= idx (count key_names))
					(neumann_fail "build_queryplan" (concat "session lookup key has no matching group key: "
						(serialize expr) " in " (serialize keys)))
					(list expr (nth key_names idx)))))))))

/* Session coordinates are fixed for the entire expression. Avoid walking
wide key predicates at all when there is no session coordinate to replace. */
(define replace_group_session_expr (lambda (stage keys key_names expr) (begin
	(define pairs (group_stage_session_key_pairs stage keys key_names))
	(if (empty_list? pairs) expr (begin
		(define coordinates (map pairs car))
		(define rewrite (lambda (item) (begin
			(define idx (group_key_expr_index coordinates (coalesceNil (query_session_read_expr item) item)))
			(if (not (nil? idx))
				(list (quote outer) 1 (symbol (cadr (nth pairs idx))))
				(if (and (list? item) (not (empty_list? item)))
					(cons (car item) (map (cdr item) rewrite))
					item)))))
		(rewrite expr))))))

/* Session domain keys identify cached partitions, including the NULL
partition. SQL equality alone cannot retrieve that partition because NULL =
NULL is UNKNOWN. Keep SQL collation for non-NULL values. */
(define group_session_key_equal_expr (lambda (key value)
	(list (quote if) (list (quote nil?) value)
		(list (quote nil?) key)
		(list (quote equal??) key value))))

(define group_stage_session_filter_expr (lambda (stage grouptbl keys key_names)
	(begin
		(define pairs (group_stage_session_key_pairs stage keys key_names))
		(if (empty_list? pairs)
			true
			(combine_where_terms (map pairs (lambda (pair)
				(group_session_key_equal_expr
					(list (quote get_column) grouptbl false (nth pair 1) false)
					(nth pair 0))))
				true)))))

(define group_stage_session_binding_missing_expr (lambda (stage schema grouptbl keys key_names)
	(begin
		(define pairs (group_stage_session_key_pairs stage keys key_names))
		(if (empty_list? pairs)
			/* createtable waits for the table-local oninit barrier, including
			legacy or freshly reloaded empty CACHE tables. Once that call returns,
			an empty session-independent group is a valid cached result rather than
			an initialization signal. Only session-keyed caches need a row probe. */
			false
			(begin
				(define cols (map pairs (lambda (pair) (nth pair 1))))
				(define params (map cols (lambda (col) (symbol (concat grouptbl "." col)))))
				(list (quote not)
					(compile_scan_plan (quote scan_exists)
						(physical_query_tx_symbol)
						(list (quote table) schema false grouptbl false (quote tx))
						(cons (quote list) cols)
						(list (quote lambda)
							params
							(combine_where_terms (map (produceN (count pairs)) (lambda (i)
								(group_session_key_equal_expr (nth params i) (nth (nth pairs i) 0))))
								true)))))))))

(define runtime_cons_list_expr (lambda (exprs)
	(if (empty_list? exprs)
		(quoted_runtime_list '())
		(list (quote cons) (car exprs) (runtime_cons_list_expr (cdr exprs))))))

(define make_group_stage_for_block (lambda (block src union_position)
	(begin
		(define alias (source_alias src))
		(define session_keys (query_expr_session_reads block))
		(define explicit_keys (map (coalesceNil (qb_group block) '()) (lambda (expr)
			(canonical_column_expr_for_alias alias expr))))
		(define projection (group_projection_inputs (list src) alias (qb_fields block)))
		(define dependent_keys (group_functional_projection_keys block (list src)
			(merge_unique (list (cadr projection)
				(external_column_refs_for_alias nil (coalesceNil (qb_having block) true)))) nil))
		(define keys (group_keys_with_session_bindings explicit_keys
			(distinct_binding_expressions (merge (list dependent_keys session_keys)))))
		(define group_order (group_order_items_for_alias alias keys (qb_order block)))
		(define visible_ags (stage_aggregates_for_fields (qb_fields block)))
		(define having_ags (extract_aggregates (coalesceNil (qb_having block) true)))
		(define order_ags (merge (map group_order (lambda (item) (match item
			'(expr _dir) (extract_aggregates expr)
			_ '())))))
		(define ags (dedupe_aggregates_by_col (if (empty_list? (qb_group block))
			(merge (list visible_ags having_ags order_ags))
			(merge (list visible_ags having_ags order_ags (list aggregate_count_descriptor))))))
		(make_group_stage
			/* Ordered UNION prepares all branches in one scope. Their private
			packets must be distinct even for equal tables, keys and aggregates. */
			(concat "group:" (if (nil? union_position) "" (concat "union:" union_position ":"))
				(source_relation src) ":" (stable_structural_hash (list keys ags) false))
			src
			session_keys
			keys
			ags
			(qb_having block)
			(qb_fields block)
			group_order
			(qb_limit block)
			(qb_offset block)
			(list
				(list (quote condition) (coalesceNil (qb_where block) true))
				(list 'group-value-collations (qassoc_get (qb_facts block) 'group-value-collations '()))
				(list (quote preserve_empty_domain) (empty_list? (qb_group block)))
				(list (quote domain) session_keys)
				(list (quote lookup-keys) session_keys)
				(list (quote physical_planning_session) (planner_context_session (qb_facts block)))
				(list (quote physical_planning_tx) (planner_context_tx (qb_facts block))))))))

(define make_group_stage_for_query_block (lambda (block post_group_sources)
	(begin
		(define alias (source_alias (car (qb_sources block))))
		(define group_keys (map (coalesceNil (qb_group block) '()) (lambda (expr) (canonical_column_expr_for_alias alias expr))))
		/* Reuse the one existing published catalog construction. Input scope
		checks consult only this directory and stage headers, never child bodies. */
		(define published_stages (query_block_stage_catalog block))
		(define stage_lookup (coalesceNil (query_block_lowering_catalog block) published_stages))
		(define row_sources (group_row_input_sources block stage_lookup))
		(define projection (group_projection_inputs row_sources alias (qb_fields block)))
		(define post_group_aliases (source_aliases post_group_sources))
		(define field_keys (car projection))
		(define having_refs (external_column_refs_for_alias nil (coalesceNil (qb_having block) true)))
		(define having_keys (filter having_refs (lambda (reference)
			(nil? (source_for_alias row_sources alias (nth reference 1) (nth reference 2))))))
		(define functional_keys (group_functional_projection_keys block row_sources
			(merge_unique (list (cadr projection) having_refs)) stage_lookup))
		(define dependent_keys (if (empty_list? post_group_aliases) functional_keys
			(filter functional_keys (lambda (reference)
				(not (contains? post_group_aliases (expr_source_alias reference)))))))
		/* These exact scalar sources are rejoined by the owning final block.
		Their values are projections of the completed group, not extra grouping
		dimensions. Mixed native/other-stage references keep their existing keys. */
		(define field_passthrough_keys (if (empty_list? post_group_aliases) field_keys
			(filter field_keys (lambda (expression) (begin
				(define references (sql_column_refs expression))
				(or (empty_list? references)
					(reduce references (lambda (needed reference)
						(or needed (not (contains? post_group_aliases (expr_source_alias reference))))) false)))))))
		(define passthrough_keys (if (empty_list? post_group_aliases) having_keys
			(filter having_keys (lambda (reference)
				(not (contains? post_group_aliases (expr_source_alias reference)))))))
		(define session_keys (query_expr_session_reads block))
		(define keys (distinct_binding_expressions
			(merge (list group_keys dependent_keys field_passthrough_keys passthrough_keys session_keys))))
		(define group_order (group_order_items_for_alias alias keys (qb_order block)))
		(define visible_ags (stage_aggregates_for_fields (qb_fields block)))
		(define having_ags (extract_aggregates (coalesceNil (qb_having block) true)))
		(define order_ags (merge (map group_order (lambda (item) (match item
			'(expr _dir) (extract_aggregates expr)
			_ '())))))
		(define ags (dedupe_aggregates_by_col (if (empty_list? (qb_group block))
			(merge (list visible_ags having_ags order_ags))
			(merge (list visible_ags having_ags order_ags (list aggregate_count_descriptor))))))
		(define input (make_query_block
			(qb_schema block)
			(qb_sources block)
			'()
			(qb_where block)
			'() nil '() nil nil
			'()
			(qb_stages block)
			(qb_facts block)))
		(make_group_stage
			(concat "group:query:" (stable_structural_hash (canonical_aggregate_recipe (list
				(qb_sources block) (qb_where block) keys ags)) true))
			input
			session_keys
			keys
			ags
			(qb_having block)
			(qb_fields block)
			group_order
			(qb_limit block)
			(qb_offset block)
			(list
				(list (quote condition) true)
				/* Keep the original consumer order before representative-value
				SQL normalization adds aggregate descriptors to group_order. */
				(list 'group-consumer-order (map (coalesceNil (qb_order block) '())
					(lambda (item) (sql_type_order_item (qb_sources block) item true))))
				(list 'group-value-collations (coalesceNil (qassoc_get (qb_facts block) 'group-value-collations nil)
					(sql_group_value_collations (qb_sources block) block)))
				(list (quote preserve_empty_domain) (empty_list? (qb_group block)))
				(list (quote domain) session_keys)
				(list (quote lookup-keys) session_keys)
				(list (quote stage_catalog) published_stages))))))

/* Group rewriters walk original and canonical trees in lockstep. Prehash every
canonical root once so descendant lookup does not rescan keys or recanonicalize
ever-larger subtrees. */
(define make_group_key_index (lambda (keys roots)
	(make_structural_index keys roots)))

(define lookup_group_key_index (lambda (index resolved)
	(if (or (nil? resolved) (or (expression_equal? resolved true) (expression_equal? resolved false)))
		nil
		(index resolved))))

(define group_key_index (lambda (alias keys expr)
	(begin
		(define resolved (canonical_column_expr_for_alias alias expr))
		(lookup_group_key_index
			(make_group_key_index keys (list resolved))
			resolved))))

(define aggregate_count_like? (lambda (ag)
	(match ag
		'(expr (symbol +) 0) true
		'(expr (quote +) 0) true
		_ false)))

(define scalar_order_aggregate_parts (lambda (ag)
	(match ag
		'(((symbol scalar_order_value) value_expr order_exprs dirs offset_value) agg_reduce agg_neutral)
		(list value_expr order_exprs dirs (coalesceNil offset_value 0) agg_reduce agg_neutral)
		'(((quote scalar_order_value) value_expr order_exprs dirs offset_value) agg_reduce agg_neutral)
		(list value_expr order_exprs dirs (coalesceNil offset_value 0) agg_reduce agg_neutral)
		'(((symbol scalar_order_value) value_expr order_expr dir) agg_reduce agg_neutral)
		(list value_expr (list order_expr) (list dir) 0 agg_reduce agg_neutral)
		'(((quote scalar_order_value) value_expr order_expr dir) agg_reduce agg_neutral)
		(list value_expr (list order_expr) (list dir) 0 agg_reduce agg_neutral)
		_ nil)))

(define scalar_order_signature (lambda (parts)
	(list (nth parts 1) (nth parts 2) (nth parts 3) (nth parts 4) (nth parts 5))))

(define compatible_scalar_order_aggregates? (lambda (ags)
	(if (< (count ags) 2)
		false
		(begin
			(define first_parts (scalar_order_aggregate_parts (car ags)))
			(if (nil? first_parts)
				false
				(begin
					(define signature (scalar_order_signature first_parts))
					(reduce ags (lambda (ok ag)
						(and ok
							(begin
								(define parts (scalar_order_aggregate_parts ag))
								(and (not (nil? parts))
									(equal? (scalar_order_signature parts) signature)))))
						true)))))))

(define non_scalar_order_aggregates (lambda (ags)
	(filter ags (lambda (ag) (nil? (scalar_order_aggregate_parts ag))))))

(define group_aggregate_read_expr (lambda (stage grouptbl ag)
	(begin
		(define col (group_stage_aggregate_column stage ag))
		(define read_expr (list (quote get_column) grouptbl false col false))
		(if (aggregate_count_like? ag)
			(list (quote coalesceNil) read_expr 0)
			read_expr))))

(define group_aggregate_order_read_expr (lambda (stage grouptbl ag)
	(list (quote get_column) grouptbl false (group_stage_aggregate_column stage ag) false)))

(define count_distinct_read_expr (lambda (stage grouptbl agg_expr)
	(distinct_set_cardinality_expr (list 'get_column grouptbl false
		(group_stage_aggregate_column stage (count_distinct_descriptor agg_expr)) false))))

(define group_concat_distinct_value_expr (lambda (read_expr separator)
	(list (quote if)
		(list (quote list?) read_expr)
		(list (quote reduce)
			(list (quote filter) read_expr
				(list (quote lambda) (list (quote value))
					(list (quote not) (list (quote nil?) (quote value)))))
			(list (quote lambda) (list (quote joined) (quote value))
				(list (quote if)
					(list (quote nil?) (quote joined))
					(list (quote concat) (quote value))
					(list (quote concat) (quote joined) separator (quote value))))
			nil)
		(list (quote if) (list (quote nil?) read_expr) nil (list (quote concat) read_expr)))))

(define group_concat_distinct_read_expr (lambda (stage grouptbl agg_expr separator)
	(group_concat_distinct_value_expr
		(list (quote get_column) grouptbl false (group_stage_aggregate_column stage (count_distinct_descriptor agg_expr)) false)
		separator)))

/* Query-local aggregate tuples use the same alias-normalized recipe identity
as shared columns. The tuple has one logical stage role; its SQL alias must not
rename equivalent aggregate values in the two cache-source alternatives. */
(define direct_aggregate_col_name (lambda (alias ag)
	(aggregate_col_name_using (list alias nil nil false nil nil) ag)))

(define direct_group_concat_distinct_read_expr (lambda (alias agg_expr separator)
	(group_concat_distinct_value_expr
		(list (quote get_assoc) (quote rowassoc) (direct_aggregate_col_name alias (count_distinct_descriptor agg_expr)))
		separator)))

(define direct_count_distinct_read_expr (lambda (alias agg_expr)
	(begin
		(define read_expr (list (quote get_assoc) (quote rowassoc)
			(direct_aggregate_col_name alias (count_distinct_descriptor agg_expr))))
		(list (quote if)
			(list (quote list?) read_expr)
			(list (quote count) read_expr)
			(list (quote coalesceNil) read_expr 0)))))

(define replace_group_probe_stage_lookup_keys (lambda (input alias grouptbl keys key_names naming_stage key_index stage projection_contract)
	(if (not (group_stage? stage))
		stage
		(begin
			(define facts (gs_facts stage))
			(define lookup_keys (qassoc_get facts (quote lookup-keys) '()))
			(define lookup_contract (list group_aggregate_read_expr (cadr projection_contract)))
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
				(qassoc_set facts (quote lookup-keys)
					(map lookup_keys (lambda (expr)
						(begin
							(define resolved (canonical_column_expr_for_alias alias expr))
							(replace_group_expr_indexed input alias grouptbl keys key_names naming_stage
								(make_group_key_index keys (list resolved)) expr resolved lookup_contract))))))))))

(define replace_group_probe_stages_lookup_keys (lambda (input alias grouptbl keys key_names naming_stage key_index stages projection_contract)
	(map (coalesceNil stages '()) (lambda (stage)
		(replace_group_probe_stage_lookup_keys input alias grouptbl keys key_names naming_stage key_index stage projection_contract)))))

(define replace_group_expr_tail_indexed (lambda (input alias grouptbl keys key_names naming_stage key_index items resolved_items projection_contract)
	(match items
		(cons item rest)
		(cons
			(replace_group_expr_indexed input alias grouptbl keys key_names naming_stage key_index item (car resolved_items) projection_contract)
			(replace_group_expr_tail_indexed input alias grouptbl keys key_names naming_stage key_index rest (cdr resolved_items) projection_contract))
		_ '())))

(define replace_group_expr_indexed (lambda (input alias grouptbl keys key_names naming_stage key_index expr resolved projection_contract)
	(begin
		(define key_idx (lookup_group_key_index key_index resolved))
		(if (not (nil? key_idx))
			(list (quote get_column) grouptbl false (nth key_names key_idx) false)
			(match expr
				((symbol quote) _datum) expr
				((symbol scalar_first_probe) stage requested_col stages)
				(list (quote scalar_first_probe)
					(replace_group_probe_stage_lookup_keys input alias grouptbl keys key_names naming_stage key_index stage projection_contract)
					requested_col
					(replace_group_probe_stages_lookup_keys input alias grouptbl keys key_names naming_stage key_index stages projection_contract))
				((quote scalar_first_probe) stage requested_col stages)
				(list (quote scalar_first_probe)
					(replace_group_probe_stage_lookup_keys input alias grouptbl keys key_names naming_stage key_index stage projection_contract)
					requested_col
					(replace_group_probe_stages_lookup_keys input alias grouptbl keys key_names naming_stage key_index stages projection_contract))
				((symbol scalar_aggregate_probe) stage requested_col)
				(list (quote scalar_aggregate_probe)
					(replace_group_probe_stage_lookup_keys input alias grouptbl keys key_names naming_stage key_index stage projection_contract)
					requested_col)
				((quote scalar_aggregate_probe) stage requested_col)
				(list (quote scalar_aggregate_probe)
					(replace_group_probe_stage_lookup_keys input alias grouptbl keys key_names naming_stage key_index stage projection_contract)
					requested_col)
				/* Cardinality probes retain their inner relation and error contract.
				Only the consumer's lookup keys cross this grouping boundary. */
				((symbol scalar_cardinality_probe) stage requested_col)
				(list (quote scalar_cardinality_probe)
					(replace_group_probe_stage_lookup_keys input alias grouptbl keys key_names naming_stage key_index stage projection_contract)
					requested_col)
				((quote scalar_cardinality_probe) stage requested_col)
				(list (quote scalar_cardinality_probe)
					(replace_group_probe_stage_lookup_keys input alias grouptbl keys key_names naming_stage key_index stage projection_contract)
					requested_col)
				((symbol count_distinct) agg_expr)
				(count_distinct_read_expr naming_stage grouptbl agg_expr)
				((quote count_distinct) agg_expr)
				(count_distinct_read_expr naming_stage grouptbl agg_expr)
				((symbol group_concat_distinct) agg_expr separator)
				(group_concat_distinct_read_expr naming_stage grouptbl agg_expr separator)
				((quote group_concat_distinct) agg_expr separator)
				(group_concat_distinct_read_expr naming_stage grouptbl agg_expr separator)
				((symbol aggregate) agg_expr agg_reduce agg_neutral)
				((car projection_contract) naming_stage grouptbl (list agg_expr agg_reduce agg_neutral))
				((quote aggregate) agg_expr agg_reduce agg_neutral)
				((car projection_contract) naming_stage grouptbl (list agg_expr agg_reduce agg_neutral))
				((symbol aggregate) agg_expr agg_reduce agg_neutral agg_finalize)
				((car projection_contract) naming_stage grouptbl (list agg_expr agg_reduce agg_neutral agg_finalize))
				((quote aggregate) agg_expr agg_reduce agg_neutral agg_finalize)
				((car projection_contract) naming_stage grouptbl (list agg_expr agg_reduce agg_neutral agg_finalize))
				((symbol get_column) _tblvar _ _col _)
				(if (if (or (query_block? input) (not (nil? (source_alias input))))
					(not (nil? (source_for_alias (cadr projection_contract) alias _tblvar (nth expr 2))))
					(equal?? (resolve_column_alias _tblvar alias) alias))
					(neumann_fail "build_queryplan" (concat "non-aggregate output must be a GROUP BY key: " (serialize expr)))
					expr)
				((quote get_column) _tblvar _ _col _)
				(if (if (or (query_block? input) (not (nil? (source_alias input))))
					(not (nil? (source_for_alias (cadr projection_contract) alias _tblvar (nth expr 2))))
					(equal?? (resolve_column_alias _tblvar alias) alias))
					(neumann_fail "build_queryplan" (concat "non-aggregate output must be a GROUP BY key: " (serialize expr)))
					expr)
				(cons head tail) (cons head
					(replace_group_expr_tail_indexed input alias grouptbl keys key_names naming_stage key_index tail (cdr resolved) projection_contract))
				_ expr)))))

(define replace_group_expr (lambda (input alias grouptbl keys key_names naming_stage expr)
	(begin
		(define resolved (canonical_column_expr_for_alias alias expr))
		(replace_group_expr_indexed
			input alias grouptbl keys key_names naming_stage (make_group_key_index keys (list resolved))
			expr resolved (group_projection_contract input naming_stage group_aggregate_read_expr)))))

/* A derived producer publishes only values belonging to the completed group.
Use the same strict key/column walker, retaining raw aggregate reads so a
missing explicit group remains absent at its consumer (not COUNT zero). */
(define replace_group_projection_expr (lambda (input alias grouptbl keys key_names naming_stage expr)
	(begin
		(define resolved (canonical_column_expr_for_alias alias expr))
		(replace_group_expr_indexed
			input alias grouptbl keys key_names naming_stage (make_group_key_index keys (list resolved))
			expr resolved (group_projection_contract input naming_stage group_aggregate_order_read_expr)))))

(define replace_group_fields_indexed (lambda (input alias grouptbl keys key_names naming_stage key_index fields resolved_fields projection_contract)
	(match fields
		(cons title (cons expr rest))
		(cons title (cons
			(replace_group_expr_indexed input alias grouptbl keys key_names naming_stage key_index expr (cadr resolved_fields) projection_contract)
			(replace_group_fields_indexed input alias grouptbl keys key_names naming_stage key_index rest (cdr (cdr resolved_fields)) projection_contract)))
		_ '())))

(define replace_group_order_expr_tail_indexed (lambda (input alias grouptbl keys key_names naming_stage key_index items resolved_items)
	(match items
		(cons item rest)
		(cons
			(replace_group_order_expr_indexed input alias grouptbl keys key_names naming_stage key_index item (car resolved_items))
			(replace_group_order_expr_tail_indexed input alias grouptbl keys key_names naming_stage key_index rest (cdr resolved_items)))
		_ '())))

(define replace_group_order_expr_indexed (lambda (input alias grouptbl keys key_names naming_stage key_index expr resolved)
	(begin
		(define key_idx (lookup_group_key_index key_index resolved))
		(if (not (nil? key_idx))
			(list (quote get_column) grouptbl false (nth key_names key_idx) false)
			(match expr
				((symbol count_distinct) agg_expr)
				(count_distinct_read_expr naming_stage grouptbl agg_expr)
				((quote count_distinct) agg_expr)
				(count_distinct_read_expr naming_stage grouptbl agg_expr)
				((symbol group_concat_distinct) agg_expr separator)
				(group_concat_distinct_read_expr naming_stage grouptbl agg_expr separator)
				((quote group_concat_distinct) agg_expr separator)
				(group_concat_distinct_read_expr naming_stage grouptbl agg_expr separator)
				((symbol aggregate) agg_expr agg_reduce agg_neutral)
				(group_aggregate_order_read_expr naming_stage grouptbl (list agg_expr agg_reduce agg_neutral))
				((quote aggregate) agg_expr agg_reduce agg_neutral)
				(group_aggregate_order_read_expr naming_stage grouptbl (list agg_expr agg_reduce agg_neutral))
				((symbol aggregate) agg_expr agg_reduce agg_neutral agg_finalize)
				(group_aggregate_order_read_expr naming_stage grouptbl (list agg_expr agg_reduce agg_neutral agg_finalize))
				((quote aggregate) agg_expr agg_reduce agg_neutral agg_finalize)
				(group_aggregate_order_read_expr naming_stage grouptbl (list agg_expr agg_reduce agg_neutral agg_finalize))
				(cons head tail) (cons head
					(replace_group_order_expr_tail_indexed input alias grouptbl keys key_names naming_stage key_index tail (cdr resolved)))
				_ expr)))))

/* One physical ORDER interface owns the exact replaced expression before a
shared or invocation producer publishes its hidden computed value. */
(define group_order_exprs_indexed (lambda (input alias grouptbl keys key_names naming_stage key_index order_items resolved_order_exprs)
	(map (produceN (count order_items)) (lambda (i)
		(replace_group_order_expr_indexed input alias grouptbl keys key_names naming_stage key_index
			(car (nth order_items i)) (nth resolved_order_exprs i))))))
(define group_computed_order_exprs (lambda (expressions)
	(merge_unique (map expressions (lambda (expr)
		(if (direct_group_order_expr? expr) '() (list expr)))))))

/* The table handle is execution-local; the naming alias is the same immutable
stage interface used by its final block and source declarations. */
(define invocation_group_computed_order_exprs (lambda (stage) (begin
	(define input (gs_input stage))
	(define alias (group_stage_input_alias stage))
	(define keys (if (empty_list? (gs_keys stage)) '(1) (gs_keys stage)))
	(define order_items (coalesceNil (gs_order stage) '()))
	(define resolved_order_exprs (map order_items (lambda (item)
		(canonical_column_expr_for_alias alias (car item)))))
	(group_computed_order_exprs (group_order_exprs_indexed input alias (invocation_group_output_alias stage)
		keys (group_key_cols keys) stage (make_group_key_index keys resolved_order_exprs)
		order_items resolved_order_exprs)))))

(define replace_group_order_expr (lambda (input alias grouptbl keys key_names naming_stage expr)
	(begin
		(define resolved (canonical_column_expr_for_alias alias expr))
		(replace_group_order_expr_indexed
			input alias grouptbl keys key_names naming_stage (make_group_key_index keys (list resolved))
			expr resolved))))

(define direct_group_order_expr? (lambda (expr)
	(match expr
		((symbol get_column) _ _ _ _) true
		((quote get_column) _ _ _ _) true
		_ false)))

(define group_computed_order_col_name (lambda (expr)
	(concat "ord_" (stable_structural_hash expr true))))

(define group_order_physical_expr (lambda (grouptbl expr)
	(if (direct_group_order_expr? expr)
		expr
		(list (quote get_column) grouptbl false (group_computed_order_col_name expr) false))))

(define lower_group_computed_order_expr (lambda (expr)
	(match expr
		((symbol get_column) _tblvar _ col _) (symbol col)
		((quote get_column) _tblvar _ col _) (symbol col)
		(cons head tail) (cons head (map tail lower_group_computed_order_expr))
		_ expr)))

(define build_group_computed_order_column (lambda (target schema grouptbl expr query_tx preparation_filter)
	(begin
		(define src (list grouptbl schema grouptbl false nil nil))
		(define cols (extract_columns_for_alias src expr))
		(list (quote createcolumn)
			target
			(group_computed_order_col_name expr)
			"any"
			(quoted_runtime_list '())
			(if (nil? preparation_filter)
				(quoted_runtime_list '("temp" true "runtime_only" true))
				(list 'list "temp" true "runtime_only" true
					"filtercols" (quoted_runtime_list '()) "filter" preparation_filter))
			(cons (quote list) cols)
			(list (quote lambda)
				(map cols (lambda (col) (symbol col)))
				(lower_group_computed_order_expr expr))
			query_tx))))

(define group_key_equality_terms (lambda (stage alias key_names keys)
	(begin
		(define src (list alias nil nil false nil nil))
		/* Preserve every materialized key position. A repeated direct column
		of the same native row has the same value and comparison contract
		at each occurrence. Only the first position needs a scan predicate.
		Independent caller coordinates and computed formulas stay separate. */
		(define seen (if (and (> (count keys) 1) (empty_list? (gs_domain stage))
			(source_is_native_table? (gs_input stage)))
			(make_structural_catalog 'ast) nil))
		/* The implicit global group has exactly one possible coordinate.
		There is no per-row key comparison in its maintenance scan. */
		(define global_key (and (empty_list? (gs_domain stage)) (equal? keys '(1))))
		(define positions (filter (produceN (count keys)) (lambda (i) (begin
			(define key (nth keys i))
			(if global_key false
				(query_session_read? key) false
				(nil? seen) true
				(match key
					((symbol get_column) _owner _ic _name _fc)
					(if (seen key) false (begin (seen key true) true))
					_ true))))))
		(map positions (lambda (i) (begin
			(define key (nth keys i))
			(define collation (group_operand_collation stage key))
			(define operand (lower_column_expr_for_alias src key))
			(define value (list 'outer 1 (symbol (nth key_names i))))
			/* A lazy aggregate must select precisely the equivalence class
			that the native unique key used when it admitted the group. */
			(if (and (sql_binary_collation_name? collation)
				(not (group_text_key? stage key)))
				(group_session_key_equal_expr operand value)
				(list 'if (list 'nil? value) (list 'nil? operand)
					(list 'equal_collate operand value collation)))))))))

/* aggregate_probe_bindings describe query-local equality probes over a shared
partitioned aggregate. They affect only which computed group rows are eagerly
repaired by this createcolumn call; the computed column remains defined for
every group row and its canonical identity stays independent of bound values. */
(define group_aggregate_probe_filter_parts (lambda (stage src keys key_names)
	(begin
		(define bindings
			(coalesceNil (qassoc_get (gs_facts stage) (quote aggregate_probe_bindings) '()) '()))
		(define indexed (map bindings (lambda (binding)
			(match binding
				'(column op value) (begin
					(define index (reduce (produceN (count keys)) (lambda (found i)
						(if (not (nil? found)) found
							(if (equal?? (direct_column_name_for_alias src (nth keys i)) column)
								i nil))) nil))
					(if (nil? index)
						(neumann_fail "build_queryplan" (concat
							"aggregate probe binding has no matching group key: " column))
						(list (nth key_names index) op value)))
				_ (neumann_fail "build_queryplan" "malformed aggregate probe binding")))))
		(if (empty_list? indexed)
			nil
			(begin
				(define filter_names (reduce indexed (lambda (names binding)
					(append_unique names (car binding))) '()))
				(define filter_terms (map indexed (lambda (binding)
					(list (nth binding 1)
						(symbol (car binding))
						(lower_column_expr_for_alias src (nth binding 2))))))
				(list filter_names
					(list (quote lambda) (map filter_names symbol)
						(combine_where_terms filter_terms true))))))))

(define group_aggregate_column_options (lambda (stage src keys key_names agg_expr)
	(begin
		(define filter_parts
			(group_aggregate_probe_filter_parts stage src keys key_names))
		(if (nil? filter_parts)
			(list (quote list) "temp" true "runtime_only" true "collate" (physical_column_collation_expr src agg_expr))
			(list (quote list)
				"temp" true "runtime_only" true "collate" (physical_column_collation_expr src agg_expr)
				"filtercols" (quoted_runtime_list (car filter_parts))
				"filter" (cadr filter_parts))))))

(define build_group_constant_key_insert_plan (lambda (schema grouptbl key_name write_tx)
	(list (quote insert)
		(list (quote table) schema false grouptbl false (quote tx))
		(quoted_runtime_list (list key_name))
		(list (quote list) (list (quote list) 1))
		(quoted_runtime_list '())
		(list (quote lambda) '() true)
		true nil write_tx)))

(define build_group_session_key_insert_plan (lambda (schema grouptbl key_names keys)
	(list (quote insert)
		(list (quote table) schema false grouptbl false (quote tx))
		(cons (quote list) key_names)
		(list (quote list) (cons (quote list) keys))
		(quoted_runtime_list '())
		(list (quote lambda) '() true)
		true nil (physical_query_tx_symbol))))

/* Group-state tuple identity is a SQL domain interface, independent of SCM's
coercing scalar equality and small-list/FastDict representation. Keep a bounded
NULL bitmap beside the original values. The bitmap separates NULL from every
non-NULL value while retaining existing non-NULL comparison/collation owners.
All grouping producers encode once; only row/insert projection decodes. */
(define group_state_key (lambda (values)
	(list (map values nil?) values)))
(define group_state_key_values (lambda (key) (cadr key)))

/* Emit fixed-arity native list/nil? operations for known coordinate expressions.
Arguments remain in the caller's lexical context and evaluate once left-to-right;
only the private generated parameters are reused to build bitmap and values. */
(define group_state_key_expr (lambda (expressions)
	(begin
		(define construct (lambda (values)
			(begin
				(define flags (map values (lambda (value) (list (quote nil?) value))))
				(define bitmap (if (empty_list? values) (quoted_runtime_list '())
					(equal? (count values) 1)
					(list (quote if) (car flags) (quoted_runtime_list (list true)) (quoted_runtime_list (list false)))
					(list (quote if) (cons (quote or) flags) (cons (quote list) flags)
						(quoted_runtime_list (map values (lambda (_value) false))))))
				(list (quote list) bitmap (cons (quote list) values)))))
		/* Row parameters and scalar literals are immutable reads. Their common
		non-NULL bitmap is a shared quoted value, not another per-row allocation.
		Computed operands still bind once outside the private parameter scope. */
		(define leaves (reduce expressions (lambda (plain expression)
			(and plain (or (symbol? expression) (string? expression) (number? expression)
				(nil? expression) (identical? expression true) (identical? expression false)))) true))
		(define parameters (map (produceN (count expressions)) (lambda (i)
			(symbol (concat "__group_state_coord_" i)))))
		(if leaves (construct expressions)
			(cons (list (quote lambda) parameters (construct parameters)) expressions)))))

(define grouped_state_merge_expr (lambda (merge_payload)
	(list (quote lambda) (list (quote acc) (quote grouped))
		(list (quote merge_assoc) (quote acc) (quote grouped) merge_payload))))

(define build_query_group_collect_plan (lambda (input grouptbl keys key_names)
	(begin
		(define schema (qb_schema input))
		(define key_fields (merge (map (produceN (count keys)) (lambda (i)
			(list (nth key_names i) (nth keys i))))))
		(define keep_old (list (quote lambda) (list (quote old) (quote _new)) (quote old)))
		(define combine_grouped (grouped_state_merge_expr keep_old))
		(list
			(list (quote lambda) (list (quote grouped))
				(group_insert_batches_expr schema grouptbl key_names '() false (quote grouped) (physical_query_tx_symbol)))
			(lower_query_block_as_dataset_reduce
				input
				key_fields
				(list (quote lambda)
					(map key_names (lambda (col) (symbol col)))
					(runtime_cons_list_expr (map key_names (lambda (col) (symbol col)))))
				(list (quote lambda) (list (quote acc) (quote rowvals))
					(list (quote set_assoc) (quote acc) (list (quote group_state_key) (quote rowvals)) (list (quote list))))
				(list (quote list))
				combine_grouped)))))

/* A conditional point probe binds its table through a lambda parameter.
Publish that source explicitly for maintained columns. Direct scans keep
their native column and reverse-key dependency analysis. */
(define group_scan_options (lambda (src plan options)
	(if (list? (car plan))
		(append options "dependencies" (list (quote list) (source_native_table_expr src (quote tx))))
		options)))

(define build_group_ordered_scalar_column (lambda (stage schema tbl alias grouptbl keys key_names condition ag value_expr order_exprs dirs offset_value agg_reduce agg_neutral)
	(begin
		(define src (gs_input stage))
		(define agg_col (group_stage_aggregate_column stage ag))
		(define group_key_cols_for_scan (merge_unique (map keys (lambda (expr) (extract_columns_for_alias src expr)))))
		(define condition_cols (extract_columns_for_alias src condition))
		(define order_cols (map order_exprs (lambda (order_expr) (order_column_for_alias src order_expr))))
		(define valuecols (extract_columns_for_alias src value_expr))
		(define filtercols (merge_unique (list group_key_cols_for_scan condition_cols order_cols)))
		(define mapcols (merge_unique (list valuecols)))
		(define scan_expr (compile_scan_plan (quote scan_order)
			nil
			(source_native_table_expr src (quote tx))
			(cons (quote list) filtercols)
			(list (quote lambda)
				(map filtercols (lambda (col) (symbol (concat alias "." col))))
				(replace_group_session_expr stage keys key_names
					(cons (quote and) (cons
						(lower_column_expr_for_alias src condition)
						(group_key_equality_terms stage alias key_names keys)))))
			(quoted_runtime_list order_cols)
			(cons (quote list) dirs)
			0
			(coalesceNil offset_value 0)
			1
			(cons (quote list) mapcols)
			(scan_mapreduce_expr
				(map mapcols (lambda (col) (symbol (concat alias "." col))))
				agg_reduce
				(replace_group_session_expr stage keys key_names
					(lower_column_expr_for_alias src value_expr)))
			agg_neutral
			false))
		(list (quote createcolumn)
			(list (quote table) schema false grouptbl false (quote tx))
			agg_col
			"any"
			(quoted_runtime_list '())
			(group_scan_options src scan_expr (list (quote list) "temp" true "runtime_only" true))
			(cons (quote list) key_names)
			(list (quote lambda)
				(map key_names (lambda (col) (symbol col)))
				scan_expr)))))

(define build_group_ordered_scalar_columns_insert_plan (lambda (stage grouptbl keys key_names condition ags)
	(begin
		(define src (gs_input stage))
		(define schema (source_schema src))
		(define tbl (source_relation src))
		(define alias (source_alias src))
		(define parts (map ags scalar_order_aggregate_parts))
		(define first_parts (car parts))
		(define value_exprs (map parts (lambda (part) (nth part 0))))
		(define order_exprs (nth first_parts 1))
		(define dirs (nth first_parts 2))
		(define offset_value (nth first_parts 3))
		(define agg_cols (map ags (lambda (ag) (group_stage_aggregate_column stage ag))))
		(define group_key_cols_for_scan (merge_unique (map keys (lambda (expr) (extract_columns_for_alias src expr)))))
		(define condition_cols (extract_columns_for_alias src condition))
		(define order_cols (map order_exprs (lambda (order_expr) (order_column_for_alias src order_expr))))
		(define valuecols (merge_unique (map value_exprs (lambda (expr) (extract_columns_for_alias src expr)))))
		(define filtercols (merge_unique (list group_key_cols_for_scan condition_cols order_cols)))
		(define mapcols (merge_unique (list group_key_cols_for_scan valuecols)))
		(define key_expr (group_state_key_expr (map keys (lambda (expr) (lower_column_expr_for_alias src expr)))))
		(define payload_expr (runtime_cons_list_expr (map value_exprs (lambda (expr) (lower_column_expr_for_alias src expr)))))
		(define physical_keys (filter keys (lambda (expr) (not (query_session_read? expr)))))
		(define key_sortcols (map physical_keys (lambda (expr) (order_column_for_alias src expr))))
		(define key_dirs (map physical_keys (lambda (_key) (quote <))))
		(define keep_first (list (quote lambda) (list (quote old) (quote new)) (quote old)))
		(list
			(list (quote lambda) (list (quote grouped))
				(group_insert_finish_expr schema grouptbl keys key_names agg_cols true (physical_query_tx_symbol)))
			(compile_scan_plan (quote scan_order)
				(physical_query_tx_symbol)
				(source_native_table_expr src (quote tx))
				(cons (quote list) filtercols)
				(list (quote lambda)
					(map filtercols (lambda (col) (symbol (concat alias "." col))))
					(lower_column_expr_for_alias src condition))
				(cons (quote list) (merge (list key_sortcols order_cols)))
				(cons (quote list) (merge (list key_dirs dirs)))
				0
				(coalesceNil offset_value 0)
				-1
				(cons (quote list) mapcols)
				(list (quote lambda)
					(cons (quote acc) (map mapcols (lambda (col) (symbol (concat alias "." col)))))
					(list (quote set_assoc)
						(quote acc)
						key_expr
						payload_expr
						keep_first))
				(list (quote list))
				false)))))

(define build_group_aggregate_column (lambda (stage schema tbl alias grouptbl keys key_names condition ag)
	(match ag
		'(((symbol scalar_order_value) value_expr order_exprs dirs offset_value) agg_reduce agg_neutral)
		(build_group_ordered_scalar_column stage schema tbl alias grouptbl keys key_names condition ag value_expr order_exprs dirs offset_value agg_reduce agg_neutral)
		'(((quote scalar_order_value) value_expr order_exprs dirs offset_value) agg_reduce agg_neutral)
		(build_group_ordered_scalar_column stage schema tbl alias grouptbl keys key_names condition ag value_expr order_exprs dirs offset_value agg_reduce agg_neutral)
		'(((symbol scalar_order_value) value_expr order_expr dir) agg_reduce agg_neutral)
		(build_group_ordered_scalar_column stage schema tbl alias grouptbl keys key_names condition ag value_expr (list order_expr) (list dir) 0 agg_reduce agg_neutral)
		'(((quote scalar_order_value) value_expr order_expr dir) agg_reduce agg_neutral)
		(build_group_ordered_scalar_column stage schema tbl alias grouptbl keys key_names condition ag value_expr (list order_expr) (list dir) 0 agg_reduce agg_neutral)
		(cons agg_expr (cons agg_reduce (cons agg_neutral _rest))) (begin
			(define src (gs_input stage))
			(define agg_col (group_stage_aggregate_column stage ag))
			(define membership_parts (base_group_membership_parts src condition (gs_facts stage)))
			(define membership_expr (car membership_parts))
			(define effective_condition (cadr membership_parts))
			(if (expr_contains_driver_membership? condition)
				(planner_record_physical_decision
					(list
						(list "decision" "base_group_membership_consumer")
						(list "chosen" (if (nil? membership_expr)
							"per_row_probe" "projected_recset"))
						(list "inputs" (list
							(list "marker_present" true)
							(list "marker_resolved_to_driver"
								(not (nil? (driver_membership_for_source src condition))))
							(list "projection_built" (not (nil? membership_expr)))))))
				nil)
			(define group_key_cols_for_scan (merge_unique (map keys (lambda (expr) (extract_columns_for_alias src expr)))))
			/* The ordinary per-group scan still lowers condition in full. Its
			membership marker is a semantic leaf whose driver probe can require
			columns removed from effective_condition, so collect dependencies from
			the same expression the callback evaluates. */
			(define condition_cols (extract_columns_for_alias src condition))
			(define filtercols (merge_unique (list group_key_cols_for_scan condition_cols)))
			(define aggcols (extract_columns_for_alias src agg_expr))
			(define direct_recset_count (and (not (nil? membership_expr))
				(and (empty_list? (query_expr_session_reads membership_expr))
					(and (equal? effective_condition true)
						(and (not (reduce keys (lambda (has_columns key)
							(or has_columns (expr_contains_column_ref? key))) false))
							(aggregate_counts_every_input_row? ag))))))
			(define aggregate_state_expr (if direct_recset_count
				(list (quote recset_count)
					(list
						(physical_query_session_symbol)
						"get_or_compute_scoped"
						(physical_query_scope_symbol)
						(concat "__group_count_recset_" (stable_structural_hash membership_expr true))
						(quote tx)
						(list (quote lambda) (list (quote tx)) membership_expr)))
				(compile_scan_plan (quote scan)
					/* Persistent computed columns read committed storage independently
					from the request which first creates or later repairs them. */
					nil
					(source_native_table_expr src (quote tx))
					(cons (quote list) filtercols)
					(list (quote lambda)
						(map filtercols (lambda (col) (symbol (concat alias "." col))))
						/* Key and WHERE predicates share the same explicit session
						coordinates as the aggregate payload in this stored callback. */
						(replace_group_session_expr stage keys key_names
							(cons (quote and) (cons
								(lower_column_expr_for_alias src condition)
								(group_key_equality_terms stage alias key_names keys)))))
					(cons (quote list) aggcols)
					(scan_mapreduce_expr
						(map aggcols (lambda (col) (symbol (concat alias "." col))))
						agg_reduce
						(replace_group_session_expr stage keys key_names
							(aggregate_map_value_expr ag (lower_column_expr_for_alias src agg_expr))))
					agg_neutral
					(aggregate_shard_combine ag)
					false)))
			(define aggregate_value_expr (aggregate_finalize_expr ag aggregate_state_expr))
			(merge (list (list (quote createcolumn)
				(list (quote table) schema false grouptbl false (quote tx))
				agg_col
				"any"
				(list (quote list))
				(group_scan_options src aggregate_state_expr
					(group_aggregate_column_options stage src keys key_names agg_expr))
				(cons (quote list) key_names)
				(list (quote lambda)
					(map key_names (lambda (col) (symbol col)))
					aggregate_value_expr))
				(list (physical_query_tx_symbol))))))))

(define direct_group_aggregate_read_expr (lambda (alias ag)
	(begin
		(define read_expr (list (quote get_assoc) (quote rowassoc) (direct_aggregate_col_name alias ag)))
		(if (aggregate_count_like? ag)
			(list (quote coalesceNil) read_expr 0)
			read_expr))))

(define replace_direct_group_expr_tail_indexed (lambda (alias keys key_names ags key_index items resolved_items row_sources)
	(match items
		(cons item rest)
		(cons
			(replace_direct_group_expr_indexed alias keys key_names ags key_index item (car resolved_items) row_sources)
			(replace_direct_group_expr_tail_indexed alias keys key_names ags key_index rest (cdr resolved_items) row_sources))
		_ '())))

(define replace_direct_group_expr_indexed (lambda (alias keys key_names ags key_index expr resolved row_sources)
	(begin
		(define key_idx (lookup_group_key_index key_index resolved))
		(if (not (nil? key_idx))
			(list (quote get_assoc) (quote rowassoc) (nth key_names key_idx))
			(match expr
				((symbol quote) _datum) expr
				((symbol count_distinct) agg_expr)
				(direct_count_distinct_read_expr alias agg_expr)
				((quote count_distinct) agg_expr)
				(direct_count_distinct_read_expr alias agg_expr)
				((symbol group_concat_distinct) agg_expr separator)
				(direct_group_concat_distinct_read_expr alias agg_expr separator)
				((quote group_concat_distinct) agg_expr separator)
				(direct_group_concat_distinct_read_expr alias agg_expr separator)
				((symbol aggregate) agg_expr agg_reduce agg_neutral)
				(direct_group_aggregate_read_expr alias (list agg_expr agg_reduce agg_neutral))
				((quote aggregate) agg_expr agg_reduce agg_neutral)
				(direct_group_aggregate_read_expr alias (list agg_expr agg_reduce agg_neutral))
				((symbol aggregate) agg_expr agg_reduce agg_neutral agg_finalize)
				(direct_group_aggregate_read_expr alias (list agg_expr agg_reduce agg_neutral agg_finalize))
				((quote aggregate) agg_expr agg_reduce agg_neutral agg_finalize)
				(direct_group_aggregate_read_expr alias (list agg_expr agg_reduce agg_neutral agg_finalize))
				((symbol get_column) _tblvar _ _col _)
				(if (not (nil? (source_for_alias row_sources alias _tblvar (nth expr 2))))
					(neumann_fail "build_queryplan" (concat "non-aggregate output must be a GROUP BY key: " (serialize expr)))
					expr)
				((quote get_column) _tblvar _ _col _)
				(if (not (nil? (source_for_alias row_sources alias _tblvar (nth expr 2))))
					(neumann_fail "build_queryplan" (concat "non-aggregate output must be a GROUP BY key: " (serialize expr)))
					expr)
				(cons head tail) (cons head
					(replace_direct_group_expr_tail_indexed alias keys key_names ags key_index tail (cdr resolved) row_sources))
				_ expr)))))

(define replace_direct_group_expr (lambda (stage alias keys key_names ags expr)
	(begin
		(define resolved (canonical_column_expr_for_alias alias expr))
		(replace_direct_group_expr_indexed
			alias keys key_names ags (make_group_key_index keys (list resolved))
			expr resolved (cadr (group_projection_contract (gs_input stage) stage group_aggregate_read_expr))))))

(define direct_group_result_assoc_expr_indexed (lambda (alias keys key_names ags key_index fields resolved_fields row_sources)
	(match (coalesceNil fields '())
		(cons title (cons expr rest))
		(list (quote cons)
			(string title)
			(list (quote cons)
				(replace_direct_group_expr_indexed alias keys key_names ags key_index expr (cadr resolved_fields) row_sources)
				(direct_group_result_assoc_expr_indexed alias keys key_names ags key_index rest
					(cdr (cdr resolved_fields)) row_sources)))
		_ (list (quote list)))))

(define direct_group_result_assoc_expr (lambda (stage alias keys key_names ags fields)
	(begin
		(define items (coalesceNil fields '()))
		(define resolved_fields (map_assoc items (lambda (_title expr)
			(canonical_column_expr_for_alias alias expr))))
		(define key_index (make_group_key_index keys
			(extract_assoc resolved_fields (lambda (_title expr) expr))))
		(direct_group_result_assoc_expr_indexed alias keys key_names ags key_index items resolved_fields
			(cadr (group_projection_contract (gs_input stage) stage group_aggregate_read_expr))))))

/* A transaction-local scalar aggregate keeps the scalar reducer shape used by
the ordinary cache fill. It bypasses the shared cache without introducing an
otherwise unnecessary one-entry associative group. */
(define lower_query_local_base_scalar_stage (lambda (stage fields offset_value limit_value result_consumer)
	(begin
		(define src (gs_input stage))
		(define schema (source_schema src))
		(define tbl (source_relation src))
		(define alias (source_alias src))
		(define keys '(1))
		(define key_names (group_key_cols keys))
		(define ags (gs_aggregates stage))
		(if (empty_list? ags)
			(neumann_fail "build_queryplan" "query-local scalar stage requires an aggregate") true)
		(define condition (coalesceNil (qassoc_get (gs_facts stage) (quote condition) true) true))
		(define membership_parts (base_group_membership_parts src condition (gs_facts stage)))
		(define membership_expr (car membership_parts))
		(define effective_condition (cadr membership_parts))
		(define membership_var (symbol "__group_membership_recset"))
		(define source_expr (if (nil? membership_expr) (source_table_expr src) membership_var))
		(define aggregate_state (symbol "__aggregate_state"))
		/* The state is bounded by the SELECT's aggregate descriptors, never by
		input cardinality. Keep the existing unboxed single-aggregate path. */
		(define rowassoc_expr (runtime_cons_list_expr (merge (list
			(list (car key_names) 1)
			(merge (map (produceN (count ags)) (lambda (i) (begin
				(define ag (nth ags i))
				(list (direct_aggregate_col_name alias ag)
					(aggregate_finalize_expr ag (if (equal? (count ags) 1)
						aggregate_state (list (quote nth) aggregate_state i))))))))))))
		(define having_expr (replace_direct_group_expr stage alias keys key_names ags
			(coalesceNil (gs_having stage) true)))
		(define offset_expr (coalesceNil offset_value 0))
		(define limit_expr (coalesceNil limit_value -1))
		(define emit_expr (list (quote resultrow)
			(direct_group_result_assoc_expr stage alias keys key_names ags fields)))
		(define state_plan (build_base_ungrouped_aggregate_state_plan
			src source_expr effective_condition ags))
		(define plan (list
			(list (quote lambda) (list aggregate_state)
				(list (quote begin)
					(list (quote define) (quote rowassoc) rowassoc_expr)
					(list (quote if)
						(list (quote and) having_expr
							(list (quote and)
								(list (quote equal?) offset_expr 0)
								(list (quote or)
									(list (quote equal?) limit_expr -1)
									(list (quote >) limit_expr 0))))
						(if (nil? result_consumer) (list 'begin emit_expr nil)
							(result_consumer_single result_consumer emit_expr))
						(result_consumer_initialize result_consumer))))
			state_plan))
		(if (nil? membership_expr)
			plan
			(list
				(list (quote lambda) (list membership_var) plan)
				membership_expr)))))
(define lower_query_local_base_group_stage (lambda (stage fields offset_value limit_value result_consumer) (begin
	/* The stage already owns representative ORDER operands and their reducers.
	Consume that published contract, rather than raw pre-group column reads. */
	(define order_items (gs_order stage))
	(if (not (empty_list? (coalesceNil order_items '())))
		(if (runtime_group_materializer_supported? stage)
			(lower_runtime_rows_group_stage (group_stage_lowering_catalog stage) (group_stage_schema stage) stage fields
				order_items offset_value limit_value result_consumer)
			(list 'error "query-local ordered grouping requires supported scalar reducers"))
		(empty_list? (gs_keys stage))
		(lower_query_local_base_scalar_stage stage fields offset_value limit_value result_consumer)
		(lower_direct_base_group_stage stage fields order_items offset_value limit_value result_consumer)))))

(define build_base_group_scan_assoc_plan (lambda (src table_expr keys condition ags)
	(begin
		(define alias (source_alias src))
		(define group_key_cols_for_scan (merge_unique (map keys (lambda (expr) (extract_columns_for_alias src expr)))))
		(define condition_cols (extract_columns_for_alias src condition))
		(define agg_value_cols (merge_unique (map ags (lambda (ag)
			(match ag
				(cons agg_expr (cons _agg_reduce (cons _agg_neutral _rest)))
				(if (equal? ag aggregate_count_descriptor)
					(list)
					(extract_columns_for_alias src agg_expr))
				_ (neumann_fail "build_queryplan" "base group scan expects aggregate descriptor"))))))
		(define filtercols (merge_unique (list group_key_cols_for_scan condition_cols)))
		(define mapcols (merge_unique (list group_key_cols_for_scan agg_value_cols)))
		(define key_expr (group_state_key_expr (map keys (lambda (expr) (lower_column_expr_for_alias src expr)))))
		(define payload_expr (runtime_cons_list_expr (map ags (lambda (ag)
			(match ag
				(cons agg_expr (cons _agg_reduce (cons _agg_neutral _rest)))
				(if (equal? ag aggregate_count_descriptor)
					1
					(aggregate_map_value_expr ag (lower_column_expr_for_alias src agg_expr)))
				_ (neumann_fail "build_queryplan" "base group scan expects aggregate descriptor"))))))
		(define merge_payload (list (quote lambda) (list (quote old) (quote new))
			(aggregate_payload_merge_expr ags 0)))
		(define merge_groups (list (quote lambda) (list (quote acc) (quote grouped))
			(list (quote merge_assoc) (quote acc) (quote grouped) merge_payload)))
		(compile_scan_plan (quote scan)
			(physical_query_tx_symbol) table_expr
			(cons (quote list) filtercols)
			(list (quote lambda)
				(map filtercols (lambda (col) (scan_callback_symbol_for_alias alias col)))
				(lower_column_expr_for_alias src condition))
			(cons (quote list) mapcols)
			(list (quote lambda)
				(cons (quote acc) (map mapcols (lambda (col) (scan_callback_symbol_for_alias alias col))))
				(list (quote set_assoc)
					(quote acc)
					key_expr
					payload_expr
					merge_payload))
			(list (quote list))
			merge_groups
			false))))

(define build_base_ungrouped_aggregate_state_plan (lambda (src table_expr condition ags)
	(match ags
		(list ag) (match ag
			(cons agg_expr (cons agg_reduce (cons agg_neutral _rest))) (begin
				(define alias (source_alias src))
				(define filtercols (extract_columns_for_alias src condition))
				(define mapcols (if (equal? ag aggregate_count_descriptor)
					(list)
					(extract_columns_for_alias src agg_expr)))
				(define mapped_expr (if (equal? ag aggregate_count_descriptor)
					1
					(aggregate_map_value_expr ag (lower_column_expr_for_alias src agg_expr))))
				(compile_scan_plan (quote scan)
					(physical_query_tx_symbol) table_expr
					(cons (quote list) filtercols)
					(list (quote lambda)
						(map filtercols (lambda (col) (scan_callback_symbol_for_alias alias col)))
						(lower_column_expr_for_alias src condition))
					(cons (quote list) mapcols)
					(scan_mapreduce_expr
						(map mapcols (lambda (col) (scan_callback_symbol_for_alias alias col)))
						agg_reduce
						mapped_expr)
					agg_neutral
					(aggregate_shard_combine ag)
					false))
			_ (neumann_fail "build_queryplan" "ungrouped base aggregate expects aggregate descriptor"))
		_ (begin
			(define alias (source_alias src))
			(define filtercols (extract_columns_for_alias src condition))
			(define mapcols (merge_unique (map ags (lambda (ag)
				(extract_columns_for_alias src (car ag))))))
			(define state_expr (runtime_cons_list_expr (map (produceN (count ags)) (lambda (i) (begin
				(define ag (nth ags i))
				(list (nth ag 1) (list (quote nth) (quote __scan_acc) i)
					(aggregate_map_value_expr ag (lower_column_expr_for_alias src (car ag)))))))))
			(compile_scan_plan (quote scan)
				(physical_query_tx_symbol) table_expr
				(cons (quote list) filtercols)
				(list (quote lambda)
					(map filtercols (lambda (col) (scan_callback_symbol_for_alias alias col)))
					(lower_column_expr_for_alias src condition))
				(cons (quote list) mapcols)
				(list (quote lambda)
					(cons (quote __scan_acc) (map mapcols (lambda (col) (scan_callback_symbol_for_alias alias col))))
					state_expr)
				(runtime_cons_list_expr (map ags (lambda (ag) (nth ag 2))))
				(list (quote lambda) (list (quote old) (quote new))
					(aggregate_payload_merge_expr ags 0))
				false)))))

/* Match the complete scalar group subtree before lowering it. A constant
group key plus exactly one aggregate is a scalar reduction: carrying that
state through an assoc and one-element payload lists adds no semantics. */
(define ungrouped_aggregate_parts (lambda (keys key_names ags)
	(match (list keys key_names ags)
		'((list 1) (list key_name) (list (list agg_expr agg_reduce agg_neutral)))
		(list key_name (list agg_expr agg_reduce agg_neutral))
		'((list 1) (list key_name) (list (list agg_expr agg_reduce agg_neutral agg_finalize)))
		(list key_name (list agg_expr agg_reduce agg_neutral agg_finalize))
		_ nil)))

(define build_ungrouped_aggregate_insert_plan (lambda (schema grouptbl key_name aggregate_col ag state_plan computed write_tx)
	(begin
		(define value_cols (list aggregate_col))
		(list
			(list (quote lambda) (list (quote aggregate_state))
				(list (quote insert)
					(list (quote table) schema false grouptbl false (quote tx))
					(cons (quote list) (list key_name aggregate_col))
					(list (quote list) (list (quote list) 1
						(aggregate_finalize_expr ag (quote aggregate_state))))
					(group_upsert_collision_cols value_cols computed)
					(group_upsert_collision_lambda value_cols computed)
					true nil write_tx))
			state_plan))))

(define base_group_membership_parts (lambda (src condition facts)
	(begin
		/* Group fills consume the complete input, not the outer ORDER/LIMIT
		window. Keep anti-membership visible to the same costed carrier builder
		as positive membership; only two-valued presence stages may participate
		in the exact complement/difference formula. Nullable IN remains a
		residual unless its separate truth contract has been discharged. */
		(define formula_terms (driver_membership_formula_terms_for_source src condition))
		(define formula_bindings (if (reduce formula_terms (lambda (found term)
			(or found (nth term 4))) false)
			(filter (map formula_terms (lambda (term)
				(begin
					(define plan (recset_project_join_plan_for_membership_using
						/* This marker runs in the group fill's input filter, before
						the residual predicates. The output LIMIT does not bound its
						probes: every input row can reach this call. */
						src term (quote aggregate) (planner_source_row_count src) false false nil 0 0 true
						(quote group_fill) (planner_context_session facts) (planner_context_tx facts)))
					(if (and (not (nil? plan)) (equal? (car plan) "candidate_keyset"))
						(list term (membership_recset_var src term) (cadr plan)) nil))))
				(lambda (binding) (not (nil? binding))))
			'()))
		(define formula (driver_membership_recset_formula src condition formula_bindings))
		(define membership (driver_membership_for_source src condition))
		(define table_expr (if (nil? formula)
			(if (nil? membership)
				nil
				(begin
					(define plan (recset_project_join_plan_for_membership_using
						src membership (quote aggregate) (planner_source_row_count src) false false nil 0 0 true
						(quote group_fill) (planner_context_session facts) (planner_context_tx facts)))
					(if (and (not (nil? plan)) (equal? (car plan) "candidate_keyset"))
						(cadr plan) nil)))
			(nth formula 1)))
		(list table_expr
			(if (nil? formula)
				(strip_driver_membership_for_source src condition (if (nil? table_expr) nil membership))
				(strip_driver_membership_formula_terms condition (car formula)))))))

/* A global aggregate has one domain even when its input contributes no rows.
Invocation coordinates can supply that key without scanning a source row;
correlated column coordinates cannot. Seed raw reducer states before their
ordinary finalization, and evaluate the input reduction exactly once. */
(define group_empty_domain_seed? (lambda (keys seed_empty)
	(and seed_empty (not (expr_contains_column_ref? keys)))))
(define seed_empty_grouped_assoc_expr (lambda (keys runtime_ags grouped_expr seed_empty)
	(if (group_empty_domain_seed? keys seed_empty)
		(list (list 'lambda (list '__empty_grouped)
			(list 'if (list 'equal? (list 'count '__empty_grouped) 0)
				(list 'set_assoc '__empty_grouped (group_state_key_expr keys)
					(runtime_cons_list_expr (map runtime_ags (lambda (ag) (nth ag 2)))))
				'__empty_grouped)) grouped_expr)
		grouped_expr)))

/* Canonical cache initialization owns its target writes independently of the
consumer transaction: a later projection error must not roll back initialized
cache rows while leaving the shared cache marked ready. Source scans keep the
query transaction; DML-trigger replacement plans pass it through explicitly. */
(define build_base_group_into_plan (lambda (stage grouptbl keys key_names condition ags)
	(begin
		(define src (gs_input stage))
		(define schema (source_schema src))
		(define tbl (source_relation src))
		(define alias (source_alias src))
		(define facts (gs_facts stage))
		(define membership_parts (base_group_membership_parts src condition facts))
		(define membership_expr (car membership_parts))
		(define effective_condition (cadr membership_parts))
		(define membership_var (symbol "__group_membership_recset"))
		(define source_expr (if (nil? membership_expr) (source_table_expr src) membership_var))
		/* The binary association map can collect representative key rows,
		but separate spellings must never overwrite one another's partial
		reduction. Let the maintained column compute the complete group. */
		(define ags (if (or (empty_list? ags)
			(reduce keys (lambda (binary key)
				(and binary (sql_binary_collation_name? (group_operand_collation stage key)))) true))
			ags '()))
		(define scalar_parts (ungrouped_aggregate_parts keys key_names ags))
		(define plan (if (nil? scalar_parts)
			(begin
				(define grouped_scan (build_base_group_scan_assoc_plan src source_expr keys effective_condition ags))
				(define grouped_expr (seed_empty_grouped_assoc_expr keys ags 'grouped
					(or (equal? keys '(1))
						/* A correlated domain needs an input row to supply its keys.
						Its missing groups are handled by the outer lookup, not by
						inventing a key outside the scan. Session-only domains can
						seed their global empty aggregate here. */
						(and (qassoc_get facts (quote preserve_empty_domain) false)
							(not (expr_contains_column_ref? keys))))))
				(list
					(list (quote lambda) (list (quote grouped))
						(list
							(list (quote lambda) (list (quote grouped))
								(group_insert_finish_expr schema grouptbl keys key_names
									(map ags (lambda (ag) (group_stage_aggregate_column stage ag))) true nil))
							(finalize_query_grouped_assoc_expr ags grouped_expr)))
					grouped_scan))
			/* A single global group exists even for an empty source. Its
			registered computed column supplies the value on the first read
			and after invalidation, without an eager copy before rebuild. */
			(and (nil? membership_expr) (empty_list? (gs_domain stage))
				(literal_true? effective_condition))
			(build_group_constant_key_insert_plan schema grouptbl (car scalar_parts) nil)
			(begin
				(define key_name (car scalar_parts))
				(define ag (cadr scalar_parts))
				(define aggregate_col (group_stage_aggregate_column stage ag))
				(build_ungrouped_aggregate_insert_plan schema grouptbl key_name aggregate_col ag
					(build_base_ungrouped_aggregate_state_plan
						src source_expr effective_condition (list ag))
					true nil))))
		(if (nil? membership_expr)
			plan
			(list
				(list (quote lambda) (list membership_var) plan)
				membership_expr)))))

(define direct_group_assoc_from_key_payload_expr (lambda (alias key_names ags)
	(begin
		(define key_pairs (merge (map (produceN (count key_names)) (lambda (i)
			(list (nth key_names i) (list (quote nth) (list (quote group_state_key_values) (quote __group_key)) i))))))
		(define agg_pairs (merge (map (produceN (count ags)) (lambda (i)
			(list (direct_aggregate_col_name alias (nth ags i)) (list (quote nth) (quote __group_payload) i))))))
		(runtime_cons_list_expr (merge (list key_pairs agg_pairs))))))

(define lower_direct_base_group_stage (lambda (stage fields order_items offset_value limit_value result_consumer)
	(begin
		(define src (gs_input stage))
		(define schema (source_schema src))
		(define tbl (source_relation src))
		(define alias (source_alias src))
		(define keys (if (empty_list? (gs_keys stage)) '(1) (gs_keys stage)))
		(define key_names (group_key_cols keys))
		(define ags (gs_aggregates stage))
		(define condition (coalesceNil (qassoc_get (gs_facts stage) (quote condition) true) true))
		(define offset_expr (coalesceNil offset_value 0))
		(define limit_expr (coalesceNil limit_value -1))
		(define normalized_order (coalesceNil order_items '()))
		(if (not (empty_list? normalized_order))
			(neumann_fail "build_queryplan" "direct GROUP BY requires unordered output")
			true)
		(define candidate_membership (driver_membership_for_source src condition))
		(define membership_stage (if (nil? candidate_membership) nil (nth candidate_membership 0)))
		(define membership (if (and (list? membership_stage)
			(and (group_stage? membership_stage) (reduce
				(qassoc_get (gs_facts membership_stage) (quote lookup-keys) '())
				(lambda (found key) (or found (expr_contains_session_dependency? key)))
				false)))
			candidate_membership
			nil))
		(define membership_table_expr (if (nil? membership)
			nil
			(recset_project_join_expr_for_membership src membership)))
		(define effective_membership (if (nil? membership_table_expr) nil membership))
		(define effective_condition (strip_driver_membership_for_source src condition effective_membership))
		(define membership_var (symbol "__membership_recset"))
		(define table_expr (if (nil? membership_table_expr)
			(source_table_expr src)
			membership_var))
		(define grouped_scan (seed_empty_grouped_assoc_expr keys ags (build_base_group_scan_assoc_plan src table_expr keys effective_condition ags) (qassoc_get (gs_facts stage) (quote preserve_empty_domain) false)))
		(define rowassoc_expr (direct_group_assoc_from_key_payload_expr alias key_names ags))
		(define having_expr (replace_direct_group_expr stage alias keys key_names ags (coalesceNil (gs_having stage) true)))
		(define emit_expr (list (quote resultrow)
			(direct_group_result_assoc_expr stage alias keys key_names ags fields)))
		(define group_reduce (list (quote lambda)
			(list (quote __accepted) (quote __group_key) (quote __group_payload))
			(list (quote begin)
				(list (quote define) (quote rowassoc) rowassoc_expr)
				(list (quote if) having_expr
					(list (quote if) (list (quote <) (quote __accepted) offset_expr)
						(list (quote +) (quote __accepted) 1)
						(list (quote if)
							(list (quote or)
								(list (quote equal?) limit_expr -1)
								(list (quote <) (list (quote -) (quote __accepted) offset_expr) limit_expr))
							(list (quote begin) emit_expr (list (quote +) (quote __accepted) 1))
							(quote __accepted)))
					(quote __accepted)))))
		(list
			(list (quote lambda) (list (quote grouped))
				(if (nil? result_consumer)
					(list 'begin (list 'reduce_assoc 'grouped group_reduce 0) nil)
					(result_consumer_grouped_rows result_consumer 'grouped rowassoc_expr having_expr emit_expr offset_expr limit_expr)))
			(finalize_query_grouped_assoc_expr ags
				(if (nil? membership_table_expr)
					grouped_scan
					(list
						(list (quote lambda) (list membership_var) grouped_scan)
						membership_table_expr)))))))

/* A joined GROUP BY still materializes its aggregate state, but it need not
materialize the complete joined relation first. This query-local form lets the
join reducer aggregate shard-local states and merge them once at the root. */
(define lower_direct_query_group_stage (lambda (stage fields order_items offset_value limit_value result_consumer)
	(begin
		(define input (gs_input stage))
		(if (not (query_block? input))
			(neumann_fail "build_queryplan" "direct joined GROUP BY requires a query-block input")
			true)
		(define alias (group_stage_input_alias stage))
		(define keys (if (empty_list? (gs_keys stage)) '(1) (gs_keys stage)))
		(define key_names (group_key_cols keys))
		(define ags (gs_aggregates stage))
		(define offset_expr (coalesceNil offset_value 0))
		(define limit_expr (coalesceNil limit_value -1))
		(if (not (empty_list? (coalesceNil order_items '())))
			(neumann_fail "build_queryplan" "direct joined GROUP BY requires unordered output")
			true)
		(define grouped_scan (build_query_grouped_assoc_plan input keys key_names ags
			(qassoc_get (gs_facts stage) 'preserve_empty_domain false)))
		(define rowassoc_expr (direct_group_assoc_from_key_payload_expr alias key_names ags))
		(define having_expr (replace_direct_group_expr stage alias keys key_names ags
			(coalesceNil (gs_having stage) true)))
		(define emit_expr (list (quote resultrow)
			(direct_group_result_assoc_expr stage alias keys key_names ags fields)))
		(define group_reduce (list (quote lambda)
			(list (quote __accepted) (quote __group_key) (quote __group_payload))
			(list (quote begin)
				(list (quote define) (quote rowassoc) rowassoc_expr)
				(list (quote if) having_expr
					(list (quote if) (list (quote <) (quote __accepted) offset_expr)
						(list (quote +) (quote __accepted) 1)
						(list (quote if)
							(list (quote or)
								(list (quote equal?) limit_expr -1)
								(list (quote <) (list (quote -) (quote __accepted) offset_expr) limit_expr))
							(list (quote begin) emit_expr (list (quote +) (quote __accepted) 1))
							(quote __accepted)))
					(quote __accepted)))))
		(list
			(list (quote lambda) (list (quote grouped))
				(if (nil? result_consumer)
					(list 'begin (list 'reduce_assoc 'grouped group_reduce 0) nil)
					(result_consumer_grouped_rows result_consumer 'grouped rowassoc_expr having_expr emit_expr offset_expr limit_expr)))
			grouped_scan))))

/* All row-count aggregates over one global group share the same cardinality.
Reduce the decorrelated input once and bind every COUNT-shaped output to that
scalar state instead of allocating a one-entry group dictionary and one payload
slot per syntactically repeated COUNT. */
(define lower_direct_query_row_count_stage (lambda (stage fields offset_value limit_value result_consumer)
	(begin
		(define input (gs_input stage))
		(define alias (group_stage_input_alias stage))
		(define keys '(1))
		(define key_names (group_key_cols keys))
		(define ags (gs_aggregates stage))
		(define aggregate_state (quote __direct_row_count))
		(define rowassoc_expr (runtime_cons_list_expr (merge (list
			(list (car key_names) 1)
			(merge (map ags (lambda (ag)
				(list (direct_aggregate_col_name alias ag) aggregate_state))))))))
		(define emit_expr (list (quote resultrow)
			(direct_group_result_assoc_expr stage alias keys key_names ags fields)))
		(define offset_expr (coalesceNil offset_value 0))
		(define limit_expr (coalesceNil limit_value -1))
		(define count_plan (if (union_block? input)
			(lower_union_block_as_dataset_reduce input '() '()
				(list aggregate_count_descriptor) '("__count")
				(list 'lambda (list '__one) '__one) '+ 0 '+)
			(lower_query_block_as_dataset_reduce
				input '() (list (quote lambda) '() 1) (quote +) 0 (quote +))))
		(list
			(list (quote lambda) (list aggregate_state)
				(list (quote begin)
					(list (quote define) (quote rowassoc) rowassoc_expr)
					(list (quote if)
						(list (quote and) (list (quote equal?) offset_expr 0)
							(list (quote or) (list (quote equal?) limit_expr -1)
								(list (quote >) limit_expr 0)))
						(if (nil? result_consumer) (list 'begin emit_expr nil)
							(result_consumer_single result_consumer emit_expr))
						(result_consumer_initialize result_consumer))))
			count_plan))))

(define aggregate_payload_merge_expr (lambda (ags idx)
	(if (>= idx (count ags))
		(quoted_runtime_list '())
		(match (nth ags idx)
			(cons _agg_expr (cons agg_reduce (cons _agg_neutral _rest)))
			(list (quote cons)
				(list agg_reduce
					(list (quote nth) (quote old) idx)
					(list (quote nth) (quote new) idx))
				(aggregate_payload_merge_expr ags (+ idx 1)))
			_ (neumann_fail "build_queryplan" "aggregate payload merge expects aggregate descriptor")))))

(define group_upsert_collision_cols (lambda (value_cols computed_values)
	(if (empty_list? value_cols)
		'(list "$update")
		(cons (quote list) (merge (list
			(if computed_values
				(map value_cols (lambda (col) (concat "$set:" col)))
				(list "$update"))
			(map value_cols (lambda (col) (concat "NEW." col)))))))))

(define group_upsert_collision_lambda (lambda (value_cols computed_values)
	(if (empty_list? value_cols)
		(list (quote lambda)
			(list (quote $update))
			(list (quote $update) (cons (quote list) '())))
		(begin
			(define new_params (map (produceN (count value_cols)) (lambda (i) (symbol (concat "__new_group_value_" i)))))
			(if computed_values
				(begin
					(define setter_params (map (produceN (count value_cols)) (lambda (i) (symbol (concat "__set_group_value_" i)))))
					(list (quote lambda)
						(merge (list setter_params new_params))
						(cons (quote begin) (map (produceN (count value_cols)) (lambda (i)
							(list (nth setter_params i) (nth new_params i)))))))
				/* Ordinary aggregate columns are one row payload. A single $update
				keeps every value on the same replacement row and avoids reusing the
				stale recid after the first column update. */
				(list (quote lambda)
					(cons (quote $update) new_params)
					(list (quote $update) (runtime_cons_list_expr
						(merge (map (produceN (count value_cols)) (lambda (i)
							(list (nth value_cols i) (nth new_params i)))))))))))))

(define group_cleanup_missing_keys_plan (lambda (schema grouptbl keys key_names write_tx)
	(group_cleanup_missing_membership_plan schema grouptbl keys key_names write_tx
		(list (quote has_assoc?) (quote grouped)
			(group_state_key_expr (map key_names symbol))))))

(define group_cleanup_missing_membership_plan (lambda (schema grouptbl keys key_names write_tx membership)
	(begin
		(define key_symbols (map key_names (lambda (col) (symbol col))))
		(define bound_indices (filter (produceN (count keys))
			(lambda (i) (query_session_read? (nth keys i)))))
		(compile_scan_plan (quote scan)
			write_tx
			(list (quote table) schema false grouptbl false (quote tx))
			(quoted_runtime_list (map bound_indices (lambda (i) (nth key_names i))))
			(list (quote lambda) (map bound_indices (lambda (i) (nth key_symbols i)))
				(combine_where_terms (map bound_indices (lambda (i)
					(group_session_key_equal_expr (nth key_symbols i) (nth keys i)))) true))
			(cons (quote list) (cons "$update" key_names))
			(list (quote lambda)
				(cons (quote __scan_acc) (cons (quote $update) key_symbols))
				(list (quote begin)
					(list (quote if)
						membership
						true
						(list (quote $update)))
					(quote __scan_acc)))
			nil
			nil
			false))))

(define group_insert_batch_size 4096)

(define group_insert_batches (lambda (target columns collision_cols collision_fn grouped tx)
	((lambda (rows)
		(if (empty_list? rows)
			0
			(insert target columns rows collision_cols collision_fn true nil tx)))
		(reduce_assoc grouped
			(lambda (rows key payload)
				(begin
					/* A flat accumulator lets the ownership optimizer append in place.
					Prepending copies all preceding rows on every batch iteration. */
					(define batch (append rows (merge (list (group_state_key_values key) payload))))
					(if (>= (count batch) group_insert_batch_size)
						(begin
							(insert target columns batch collision_cols collision_fn true nil tx)
							(list))
						batch)))
			(list)))))

/* Bulk INSERT stores ordinary row values, whereas reads of computed columns
use their proxy. Install the already reduced payload through the existing
computed-column setters before rebuilding the key table. Otherwise the first
consumer recomputes every group with a separate scan of the source. */
(define group_seed_computed_values_plan (lambda (schema grouptbl key_names value_cols grouped_expr write_tx)
	(begin
		(define key_symbols (map key_names symbol))
		(define setters (map (produceN (count value_cols)) (lambda (i)
			(symbol (concat "__seed_group_value_" i)))))
		(compile_scan_plan (quote scan)
			write_tx
			(list (quote table) schema false grouptbl false (quote tx))
			(quoted_runtime_list key_names)
			(list (quote lambda) key_symbols
				(list (quote has_assoc?) grouped_expr (group_state_key_expr key_symbols)))
			(quoted_runtime_list (merge (list key_names
				(map value_cols (lambda (col) (concat "$set:" col))))))
			(list (quote lambda) (cons (quote __scan_acc) (merge (list key_symbols setters)))
				(list
					(list (quote lambda) (list (quote __group_payload))
						(cons (quote begin) (merge (list
							(map (produceN (count value_cols)) (lambda (i)
								(list (nth setters i) (list (quote nth) (quote __group_payload) i))))
							(list (quote __scan_acc))))))
					(list (quote get_assoc) grouped_expr (group_state_key_expr key_symbols))))
			nil nil false))))

(define group_insert_batches_expr (lambda (schema grouptbl key_names value_cols computed_values grouped_expr write_tx)
	(begin
		(define insert_plan (list (quote group_insert_batches)
			(list (quote table) schema false grouptbl false (quote tx))
			(cons (quote list) (merge (list key_names value_cols)))
			(group_upsert_collision_cols value_cols computed_values)
			(group_upsert_collision_lambda value_cols computed_values)
			grouped_expr write_tx))
		(if (and computed_values (not (empty_list? value_cols)))
			(list (quote !begin) insert_plan
				(group_seed_computed_values_plan schema grouptbl key_names value_cols grouped_expr write_tx))
			insert_plan))))

(define group_insert_finish_expr (lambda (schema grouptbl keys key_names value_cols computed_values write_tx)
	(list (quote !begin)
		(group_cleanup_missing_keys_plan schema grouptbl keys key_names write_tx)
		(group_insert_batches_expr schema grouptbl key_names value_cols computed_values (quote grouped) write_tx))))

/* Eager preparation may rewrite nested stage-output sources and aggregate
expressions. Persistent column identity was selected from the original logical
stage before that rewrite; thread it through unchanged to keep create and fill
on the same columns. */
(define scalar_order_payload_before_expr (lambda (dirs idx)
	(if (>= idx (count dirs))
		false
		(begin
			(define old_value (list (quote nth) (quote old) idx))
			(define new_value (list (quote nth) (quote new) idx))
			(list (quote if)
				(list (quote equal??) old_value new_value)
				(scalar_order_payload_before_expr dirs (+ idx 1))
				(list (nth dirs idx) old_value new_value))))))

(define query_group_aggregate_descriptor (lambda (ag)
	(begin
		(define parts (scalar_order_aggregate_parts ag))
		(if (nil? parts)
			ag
			(begin
				(define value_expr (nth parts 0))
				(define order_exprs (nth parts 1))
				(define dirs (nth parts 2))
				(define offset_value (nth parts 3))
				(if (not (equal? offset_value 0))
					(neumann_fail "build_queryplan" "joined scalar ORDER/LIMIT currently requires OFFSET 0")
					true)
				(list
					(runtime_cons_list_expr (merge (list order_exprs (list value_expr))))
					(list (quote lambda) (list (quote old) (quote new))
						(list (quote if) (list (quote nil?) (quote old))
							(quote new)
							(list (quote if) (list (quote nil?) (quote new))
								(quote old)
								(list (quote if)
									(scalar_order_payload_before_expr dirs 0)
									(quote old)
									(quote new)))))
					nil))))))

(define query_group_final_payload_expr (lambda (ags idx)
	(if (>= idx (count ags))
		(quoted_runtime_list '())
		(begin
			(define parts (scalar_order_aggregate_parts (nth ags idx)))
			(define stored (list (quote nth) (quote payload) idx))
			(define ordered_value (if (nil? parts)
				stored
				(list (quote if) (list (quote nil?) stored) nil
					(list (quote nth) stored (count (nth parts 1))))))
			(cons (quote cons) (list
				(aggregate_finalize_expr (nth ags idx) ordered_value)
				(query_group_final_payload_expr ags (+ idx 1))))))))

(define finalize_query_grouped_assoc_expr (lambda (ags grouped_expr)
	(if (not (aggregates_need_finalize? ags))
		grouped_expr
		(list
			(list (quote lambda) (list (quote grouped))
				(list (quote reduce_assoc) (quote grouped)
					(list (quote lambda) (list (quote acc) (quote key) (quote payload))
						(list (quote set_assoc) (quote acc) (quote key)
							(query_group_final_payload_expr ags 0)))
					(list (quote list))))
			grouped_expr))))

/* Literal and session-bound domains have one key per invocation. COUNT(*)
can carry an integer through the complete join pipeline and construct its
group payload once afterwards. Keep every join: duplicates and NULL-extension
still contribute to the joined cardinality. An empty explicit domain must not
invent a group; global aggregates retain the existing seed-empty contract. */
(define query_group_cardinality_domain? (lambda (keys ags)
	(and (not (empty_list? ags))
		(reduce keys (lambda (valid key)
			(and valid (or (logical_literal_value? key) (query_session_read? key)))) true)
		(reduce ags (lambda (valid ag)
			(and valid (equal? ag aggregate_count_descriptor))) true))))
(define build_query_grouped_assoc_plan (lambda (input keys key_names ags seed_empty)
	(if (query_group_cardinality_domain? keys ags)
		(begin
			(define cardinality (quote __group_cardinality))
			(define count_plan (lower_query_block_as_dataset_reduce
				input '() (list (quote lambda) '() 1) (quote +) 0 (quote +)))
			(list
				(list (quote lambda) (list cardinality)
					(list (quote if)
						(list (quote or) (list (quote >) cardinality 0)
							(group_empty_domain_seed? keys seed_empty))
						(runtime_cons_list_expr (list
							(group_state_key_expr keys)
							(runtime_cons_list_expr (map ags (lambda (_ag) cardinality)))))
						(list (quote list))))
				count_plan))
		/* A global SUM always emits one group, including an empty join.
		Carry the declared scalar state through the existing shard reducers
		and construct the key and payload once, after the final combine. */
		(and seed_empty (equal? keys '(1)) (equal? (count ags) 1)
			(not (nil? (ungrouped_aggregate_parts keys key_names ags)))
			(or (equal? (cadr (car ags)) (quote sql_sum_reduce))
				(equal? (cadr (car ags)) sql_sum_reduce)))
		(begin
			(define ag (car ags))
			(runtime_cons_list_expr (list (group_state_key_expr keys)
				(runtime_cons_list_expr (list (aggregate_finalize_expr ag
					(build_query_ungrouped_aggregate_state_plan input ag)))))))
		(build_query_grouped_dictionary_plan input keys key_names ags seed_empty))))

(define build_query_grouped_dictionary_plan (lambda (input keys key_names ags seed_empty)
	(begin
		(define runtime_ags (map ags query_group_aggregate_descriptor))
		(define row_key_names (map key_names (lambda (col) (concat "__row_" col))))
		(define value_cols (map (produceN (count ags)) (lambda (i) (concat "__agg" i))))
		(define row_fields (merge (list
			(merge (map (produceN (count keys)) (lambda (i)
				(list (nth row_key_names i) (nth keys i)))))
			(merge (map (produceN (count ags)) (lambda (i)
				(match (nth runtime_ags i)
					(cons agg_expr (cons _agg_reduce (cons _agg_neutral _rest)))
					(list (nth value_cols i)
						(if (equal? (nth ags i) aggregate_count_descriptor)
							(car keys)
							agg_expr))
					_ (neumann_fail "build_queryplan" "query-input aggregate insert expects aggregate descriptor"))))))))
		(define key_symbols (map row_key_names (lambda (col) (symbol col))))
		(define value_symbols (map value_cols (lambda (col) (symbol col))))
		(define key_expr (group_state_key_expr key_symbols))
		(define payload_expr (runtime_cons_list_expr (map (produceN (count ags)) (lambda (i)
			(if (equal? (nth ags i) aggregate_count_descriptor)
				1
				(aggregate_map_value_expr (nth ags i) (nth value_symbols i)))))))
		(define merge_payload (list (quote lambda) (list (quote old) (quote new))
			(aggregate_payload_merge_expr runtime_ags 0)))
		(define combine_grouped (grouped_state_merge_expr merge_payload))
		(define grouped_scan (lower_query_block_as_dataset_reduce
			input
			row_fields
			(list (quote lambda)
				(extract_assoc row_fields (lambda (title _expr) (symbol title)))
				(runtime_cons_list_expr (list key_expr payload_expr)))
			(list (quote lambda) (list (quote acc) (quote rowvals))
				(list (quote set_assoc)
					(quote acc)
					(list (quote car) (quote rowvals))
					(list (quote cadr) (quote rowvals))
					merge_payload))
			(list (quote list))
			combine_grouped))
		(finalize_query_grouped_assoc_expr ags
			(seed_empty_grouped_assoc_expr keys runtime_ags grouped_scan seed_empty)))))

(define build_query_ungrouped_aggregate_state_plan (lambda (input ag)
	(match ag
		(cons agg_expr (cons agg_reduce (cons agg_neutral _rest))) (begin
			(define value_col "__ungrouped_aggregate_value")
			(define value_symbol (symbol value_col))
			(define input_expr (if (equal? ag aggregate_count_descriptor) 1 agg_expr))
			(define aggregate_scan (lower_query_block_as_dataset_reduce
				input
				(list value_col input_expr)
				(list (quote lambda) (list value_symbol)
					(aggregate_map_value_expr ag value_symbol))
				agg_reduce
				agg_neutral
				(aggregate_shard_combine ag)))
			aggregate_scan)
		_ (neumann_fail "build_queryplan" "ungrouped query aggregate expects aggregate descriptor"))))

(define build_query_ungrouped_aggregate_insert_plan (lambda (input grouptbl keys key_names ags aggregate_cols)
	(begin
		(define scalar_parts (ungrouped_aggregate_parts keys key_names ags))
		(if (nil? scalar_parts)
			nil
			(begin
				(define ag (cadr scalar_parts))
				(build_ungrouped_aggregate_insert_plan
					(qb_schema input) grouptbl (car scalar_parts) (car aggregate_cols) ag
					(build_query_ungrouped_aggregate_state_plan input ag)
					false (physical_query_tx_symbol)))))))

/* A unique, prepared group lookup is a scalar column of its driving relation.
Keep the logical LEFT JOIN intact until this physical alternative is selected:
its missing-row value is NULL, and the original aggregate descriptors retain
SUM/AVG empty and NULL semantics. */
(define scalar_group_projection_join_spec (lambda (input ags)
	(if (not (and (query_block? input) (> (count ags) 1)
		(empty_list? (qb_stages input)) (empty_list? (qb_order input))
		(nil? (qb_limit input)) (nil? (qb_offset input))
		(equal? (count (qb_sources input)) 2)
		(reduce ags (lambda (ok ag) (and ok
			(or (equal? (cadr ag) (quote +)) (equal? (cadr ag) +)
				(equal? (cadr ag) (quote sql_sum_reduce)) (equal? (cadr ag) sql_sum_reduce)))) true))) nil
		(begin
			(define driver (car (qb_sources input)))
			(define lookup (cadr (qb_sources input)))
			(define stage (stage_for_group_cache_source (query_block_stage_catalog input) lookup))
			(define tree (query_block_join_plan input (qb_sources input)))
			(define key_pairs (map (split_and_terms (source_join_expr lookup)) (lambda (term)
				(match term
					((symbol equal??) left right)
					(list (direct_column_name_for_alias lookup left) (direct_column_name_for_alias driver right))
					_ nil))))
			(define columns (merge_unique (map ags (lambda (ag) (extract_columns_for_alias lookup (car ag))))))
			(if (not (and (source_is_native_table? driver) (source_is_native_table? lookup)
				(not (equal? (source_relation driver) (source_relation lookup)))
				(source_outer? lookup) (not (nil? stage))
				(equal? (car tree) (quote join-node)) (equal? (cadr tree) (quote left-outer))
				(equal? (join_optimizer_tree_aliases (nth tree 2)) (list (source_alias driver)))
				(equal? (join_optimizer_tree_aliases (nth tree 3)) (list (source_alias lookup)))
				(empty_list? (extract_columns_for_alias lookup (qb_where input)))
				(not (empty_list? columns))
				(reduce key_pairs (lambda (ok pair) (and ok (not (nil? pair))
					(not (nil? (car pair))) (not (nil? (cadr pair))))) true)
				(equal? (map key_pairs car) (group_key_cols (gs_keys stage)))
				(not (expr_contains_session_dependency? (gs_input stage)))
				(not (expr_contains_session_dependency? (gs_aggregates stage)))
				(not (expr_contains_session_dependency? (gs_facts stage))))) nil
				(list driver lookup key_pairs columns (nth tree 2)))))))

(define scalar_group_projection_value_spec (lambda (input stage)
	(if (not (and (scalar_probe_input_closed? stage)
		(query_block? input) (empty_list? (qb_group input))
		(nil? (qb_having input)) (empty_list? (qb_order input))
		(nil? (qb_limit input)) (nil? (qb_offset input)))) nil
		(begin
			(define spec (scalar_group_projection_join_spec input (gs_aggregates stage)))
			(if (nil? spec) nil (begin
				(define lookup_stage (stage_for_group_cache_source (query_block_stage_lookup input) (cadr spec)))
				(if (and (physical_helper_relation? (source_relation (cadr spec)))
					(not (runtime_rows_source? (car spec))) (not (runtime_rows_source? (cadr spec)))
					(not (nil? lookup_stage)) (stage_result_reusable? lookup_stage)
					(source_is_native_table? (gs_input lookup_stage))
					(not (runtime_rows_source? (gs_input lookup_stage)))
					(reduce (zip (gs_keys lookup_stage) (nth spec 2)) (lambda (ok entry)
						(and ok (begin
							(define inner (gs_input lookup_stage))
							(define inner_column (direct_column_name_for_alias inner (car entry)))
							(define driver_column (cadr (cadr entry)))
							(if (nil? inner_column) false (begin
								(define driver_info (sql_source_column_info (qb_sources input) (car spec)
									(list 'get_column (source_alias (car spec)) false driver_column false)
									(source_alias (car spec)) driver_column false))
								(define inner_info (sql_source_column_info (list inner) inner (car entry)
									(source_alias inner) inner_column false))
								(and (sql_numeric_type? (sql_info_type driver_info))
									(expression_equal? (sql_info_datatype driver_info) (sql_info_datatype inner_info)))))))) true)
					(not (qassoc_get (gs_facts lookup_stage) 'caller_bound_aggregate_domain false))
					(scalar_probe_input_closed? lookup_stage)
					(empty_list? (query_expr_session_reads (scalar_probe_executable_exprs lookup_stage)))
					(expression_equal? (map (gs_domain lookup_stage) (lambda (coordinate)
						(direct_column_name_for_alias (car spec) coordinate))) (map (nth spec 2) cadr)))
					spec nil)))))))

(define build_scalar_group_projection_choice (lambda (input spec ags direct_plan result_plan planning_session preserve_value declined_plan uses)
	(if (nil? spec) declined_plan (begin
		(define driver (car spec))
		(define columns (map (nth spec 3) (lambda (col) (scalar_group_projection_name spec col))))
		(define name (concat "scalar_projection:" (stable_structural_hash columns true)))
		(define matching_rows (planner_row_count_after_selectivity driver (qb_sources input)
			(source_alias driver) (qb_where input) nil planning_session))
		(define costs (if (number? matching_rows)
			(scalar_group_projection_costs (table (source_schema driver) false (source_storage_relation driver) false nil)
				matching_rows (count columns) (count ags) uses) nil))
		(if (or (nil? costs) (not (planner_cost_better? (cadr costs) (car costs)))) declined_plan
			(begin
				(define projected_input (make_query_block (qb_schema input) (list driver) '()
					(qb_where input) '() nil '() nil nil '() '()
					(qassoc_set (qb_facts input) (quote join_plan) (nth spec 4))))
				(define rewritten_ags (map ags (lambda (ag) (scalar_group_projection_rewrite spec ag))))
				(define projected_plan (cons (quote !begin) (merge (list
					(list (list (physical_query_session_symbol) "get_or_compute_scoped"
						(list (quote tx_query) (physical_query_tx_symbol)) name (physical_query_tx_symbol)
						(list (quote lambda) (list (physical_query_tx_symbol))
							(cons (quote !begin) (merge (list
								(map (nth spec 3) (lambda (col) (scalar_group_projection_column spec col)))
								(list true)))))))
					(list (result_plan projected_input rewritten_ags))))))
				(define driver_table (source_table_expr driver))
				(define cold_plan (if preserve_value (list (quote !begin)
					(list (quote define) (quote __scalar_projection_started) (list (quote nanotime)))
					(list (quote define) (quote __scalar_projection_value) direct_plan)
					(list (quote group_cache_candidate_accumulate) name
						(list (quote -) (list (quote nanotime)) (quote __scalar_projection_started)) nil)
					(quote __scalar_projection_value))
					(list (quote !begin)
						(list (quote define) (quote __scalar_projection_started) (list (quote nanotime)))
						direct_plan
						(list (quote group_cache_candidate_accumulate) name
							(list (quote -) (list (quote nanotime)) (quote __scalar_projection_started)) nil))))
				(define ready (scalar_group_projection_ready?
					(table (source_schema driver) false (source_storage_relation driver) false nil) columns))
				(define projected_cost (if ready (cadr costs) (nth costs 2)))
				(planner_record_physical_decision (list (list "decision_id" name)
					(list "decision" "scalar_group_projection") (list "chosen" (if (planner_cost_better? projected_cost (car costs)) "projected_columns" "direct_join"))
					(list "selection" "runtime_cost") (list "inputs" (list (list "matching_rows" matching_rows)
						(list "driver_invocations" uses) (list "build_ns" (qassoc_get (nth costs 2) (quote build_ns) 0)) (list "cache_ready" ready)))
					(list "alternatives" (list
						(list (list "plan" "direct_join") (list "cost" (planner_cost_explain (car costs))))
						(list (list "plan" "projected_columns") (list "cost" (planner_cost_explain projected_cost)))))) planning_session)
				(list (quote if)
					(list (quote scalar_group_projection_selected?) driver_table matching_rows
						(quoted_runtime_list columns) (count ags) uses (physical_query_tx_symbol) name)
					projected_plan cold_plan)))))))

(define build_scalar_group_projection_value (lambda (input stage value_expr reduce_expr neutral_expr direct_plan planning_session)
	(begin
		(define spec (scalar_group_projection_value_spec input stage))
		(build_scalar_group_projection_choice input spec
			(gs_aggregates stage) direct_plan
			(lambda (projected_input _aggregates)
				(lower_query_block_as_dataset_reduce projected_input
					(list "__value" (scalar_group_projection_rewrite spec value_expr))
					(list (quote lambda) (list (quote __value)) (quote __value))
					reduce_expr neutral_expr nil)) planning_session true nil
			(coalesceNil (qassoc_get (gs_facts stage) 'range-driver-work nil) 1)))))

(define group_cache_value_admitted (lambda (cache payload point_values tx sources producer)
	(!begin
		(define coordinates (point_values))
		(define hit (group_cache_read_cell cache coordinates payload tx))
		(if (not (nil? hit)) (car hit)
			(!begin
				(define value (producer))
				(group_cache_retain_value cache payload coordinates tx (sources) value)
				value)))))

(define group_cache_producer_pair (lambda (producer)
	(if (list? producer)
		(if (and (equal? (count producer) 3)
			(expression_equal? (car producer) "group-cache-producers-v1")
			(procedure? (cadr producer)) (procedure? (nth producer 2)))
			(list (cadr producer) (nth producer 2))
			(error "invalid group cache producer record"))
		nil)))

(define make_group_cache_producers (lambda (direct shared)
	(begin
		(define producer (list "group-cache-producers-v1" direct shared))
		(group_cache_producer_pair producer)
		producer)))

(define scalar_group_projection_spec (lambda (input keys ags)
	(if (equal? keys '(1)) (scalar_group_projection_join_spec input ags) nil)))

(define scalar_group_projection_name (lambda (spec col)
	(concat ".scalar:" (stable_structural_hash
		(list (source_schema (car spec)) (source_storage_relation (car spec))
			(source_schema (cadr spec)) (source_storage_relation (cadr spec)) (nth spec 2) col) true))))

(define scalar_group_projection_column (lambda (spec col)
	(begin
		(define input_cols (map (nth spec 2) (lambda (pair)
			(resolve_physical_column_name (car spec) (cadr pair) false))))
		(define lookup_cols (map (nth spec 2) car))
		(define params (map input_cols symbol))
		(define remote_params (map lookup_cols (lambda (key) (symbol (concat "__lookup_" key)))))
		(define condition (combine_where_terms (map (produceN (count params)) (lambda (i)
			(list (quote equal??) (nth remote_params i) (list (quote outer) 1 (nth params i))))) true))
		(list (quote createcolumn) (source_table_expr (car spec))
			(scalar_group_projection_name spec col) "any" (quoted_runtime_list '())
			(quoted_runtime_list '("temp" true "runtime_only" true)) (quoted_runtime_list input_cols)
			(list (quote lambda) params
				(compile_scan_plan (quote scan) nil (source_native_table_expr (cadr spec) nil)
					(quoted_runtime_list lookup_cols) (list (quote lambda) remote_params condition)
					(quoted_runtime_list (list col))
					(list (quote lambda) (list (quote _acc) (quote value)) (quote value))
					nil (list (quote lambda) (list (quote _old) (quote value)) (quote value)) false))))))

(define scalar_group_projection_rewrite (lambda (spec expr)
	(match expr
		((symbol get_column) alias _case col _colcase)
		(if (equal? alias (source_alias (cadr spec)))
			(list (quote get_column) (source_alias (car spec)) false (scalar_group_projection_name spec col) false)
			expr)
		(cons head tail) (cons (scalar_group_projection_rewrite spec head)
			(map tail (lambda (item) (scalar_group_projection_rewrite spec item))))
		_ expr)))

/* A finite caller domain repeats the lookup and reduction work, while
the column is built once for the full input. DISTINCT may reduce the
invocation estimate. It never changes the column definition or its keys. */
(define scalar_group_projection_costs (lambda (driver matching_rows width aggregate_width uses)
	(begin
		(define rows (scan_estimate driver))
		(define starts (* uses (table_shard_count driver) planner_membership_scan_invocation_ns))
		(define matches (* matching_rows uses))
		(define probe (* matches width planner_membership_direct_probe_row_ns))
		(define projected (planner_cost (* starts aggregate_width)
			(* matches aggregate_width (+ planner_membership_scan_row_ns planner_membership_map_column_row_ns))
			0 0 0 0 (* rows width 16) 0 matches 0.5))
		(define build (* rows width planner_membership_direct_probe_row_ns))
		(list
			(planner_cost starts (* matches planner_membership_scan_row_ns) probe 0 0 0 0 0 matches 0.5)
			projected (planner_cost_add projected (planner_cost 0 0 0 0 0 build 0 0 matches 0.5) matches 0.5)))))

(define scalar_group_projection_ready? (lambda (handle columns)
	(reduce columns (lambda (ready col)
		(and ready (not (nil? (show handle "column" col false nil))))) true)))

/* Re-evaluate the same alternatives against the executing driver. Retain
measured work as evidence for reuse across independent invocations. */
(define scalar_group_projection_selected? (lambda (driver matching_rows columns aggregate_width uses tx name)
	(begin
		(define costs (scalar_group_projection_costs driver matching_rows (count columns) aggregate_width uses))
		(and (planner_cost_better? (cadr costs) (car costs))
			(or (scalar_group_projection_ready? driver columns)
				(and (> uses 1) (planner_cost_better? (nth costs 2) (car costs)))
				(group_cache_work_paid? tx name (qassoc_get (nth costs 2) (quote build_ns) 0)))))))

(define build_scalar_group_projection_plan (lambda (input grouptbl keys key_names ags aggregate_cols direct_plan planning_session)
	(build_scalar_group_projection_choice input (scalar_group_projection_spec input keys ags) ags direct_plan
		(lambda (projected_input rewritten_ags)
			(begin
				(define aggregate_values (map rewritten_ags (lambda (ag)
					(aggregate_finalize_expr ag (build_query_ungrouped_aggregate_state_plan projected_input ag)))))
				(list (quote insert) (list (quote table) (qb_schema input) false grouptbl false (quote tx))
					(quoted_runtime_list (merge (list key_names aggregate_cols)))
					(list (quote list) (cons (quote list) (cons 1 aggregate_values)))
					(group_upsert_collision_cols aggregate_cols false)
					(group_upsert_collision_lambda aggregate_cols false) true nil (physical_query_tx_symbol)))) planning_session false direct_plan 1)))

(define build_query_group_aggregates_insert_plan (lambda (input grouptbl keys key_names ags aggregate_cols planning_session seed_empty)
	(begin
		(if (not (equal? (count ags) (count aggregate_cols)))
			(neumann_fail "build_queryplan" "query-input aggregate columns do not match aggregate descriptors")
			true)
		(define ungrouped_plan (build_query_ungrouped_aggregate_insert_plan
			input grouptbl keys key_names ags aggregate_cols))
		(define direct_plan (if (nil? ungrouped_plan)
			(list
				(list (quote lambda) (list (quote grouped))
					(group_insert_finish_expr (qb_schema input) grouptbl keys key_names aggregate_cols false (physical_query_tx_symbol)))
				/* A bare key insert cannot supply the individual neutral states
				of a mixed aggregate. Seed them before finalization as in the direct scan. */
				(build_query_grouped_assoc_plan input keys key_names ags seed_empty))
			ungrouped_plan))
		(build_scalar_group_projection_plan input grouptbl keys key_names ags aggregate_cols direct_plan planning_session))))

/* Produce a domain RecSet for a scalar probe leaf before entering the domain
scan. scan_recset callbacks are batch-parallel filters, so a nested scan cannot
serve as their synchronous scalar return value. Projecting the already exact
stage carrier keeps that work outside the callback and preserves the stage's
ordinary physical carrier choice. */
(define boolean_recset_probe_leaf_plan (lambda (stage_catalog domain_src expr)
	(match expr
		((symbol scalar_first_probe) stage requested_col)
		(begin
			(define carrier_src (scalar_first_probe_carrier_source (gs_input stage)))
			(define row_keys (scalar_first_probe_recset_row_keys stage carrier_src))
			(define lookup_keys (qassoc_get (gs_facts stage) (quote lookup-keys) '()))
			(define target_cols (filter (map lookup_keys (lambda (lookup_key)
				(direct_column_name_for_alias domain_src lookup_key)))
				(lambda (col) (not (nil? col)))))
			(define target_col (if (equal? (count target_cols) 1)
				(car target_cols) nil))
			(if (or (query_invariant_presence_stage? stage)
				(empty_list? row_keys))
				/* A session-only leaf is constant for this request. The ordinary
				scalar lowerer memoizes it once; scanning the small domain with that
				bound value yields the exact full-or-empty truth set. */
				(boolean_recset_domain_scan_plan domain_src expr)
				(if (nil? target_col)
					(neumann_fail "build_queryplan" "boolean RecSet probe requires one direct domain lookup key")
					(lower_projected_recset_scalar_first_probe_expr
						stage_catalog stage requested_col domain_src target_col false))))
		((symbol scalar_first_probe) stage requested_col _dependencies)
		(boolean_recset_probe_leaf_plan stage_catalog domain_src
			(list (quote scalar_first_probe) stage requested_col))
		((quote scalar_first_probe) stage requested_col)
		(boolean_recset_probe_leaf_plan stage_catalog domain_src
			(list (symbol "scalar_first_probe") stage requested_col))
		((quote scalar_first_probe) stage requested_col dependencies)
		(boolean_recset_probe_leaf_plan stage_catalog domain_src
			(list (symbol "scalar_first_probe") stage requested_col dependencies))
		_ nil)))

(define boolean_recset_combine (lambda (operator plans)
	(if (equal? (count plans) 1)
		(car plans)
		(list operator (physical_query_tx_symbol) (cons (quote list) plans)))))

/* RecSet complement represents FALSE as "not in the TRUE set" and is exact
only for a two-valued operand. SQL NOT must retain UNKNOWN, so nullable probe
values cannot use this identity. Null-safe equality/nil tests and comparisons
of values protected by COALESCE are the common generated two-valued forms. */
(define boolean_recset_nonnull_value? (lambda (expr)
	(match expr
		((symbol coalesceNil) _inner default) (not (nil? default))
		((quote coalesceNil) _inner default) (not (nil? default))
		((symbol equal??) _left _right) true
		((quote equal??) _left _right) true
		((symbol nil?) _inner) true
		((quote nil?) _inner) true
		_ (or (number? expr)
			(or (string? expr) (or (equal? expr true) (equal? expr false)))))))

(define boolean_recset_two_valued? (lambda (expr)
	(match expr
		((symbol equal??) _left _right) true
		((quote equal??) _left _right) true
		((symbol nil?) _inner) true
		((quote nil?) _inner) true
		((symbol >) left right) (and
			(boolean_recset_nonnull_value? left)
			(boolean_recset_nonnull_value? right))
		((quote >) left right) (boolean_recset_two_valued?
			(list (symbol ">") left right))
		((symbol sql_not) inner) (boolean_recset_two_valued? inner)
		((quote sql_not) inner) (boolean_recset_two_valued? inner)
		((symbol not) inner) (boolean_recset_two_valued? inner)
		((quote not) inner) (boolean_recset_two_valued? inner)
		(cons head items) (if (or (equal? head (quote and))
			(equal? head (symbol "and")))
			(reduce items (lambda (ok item)
				(and ok (boolean_recset_two_valued? item))) true)
			(if (or (equal? head (quote or)) (equal? head (symbol "or")))
				(reduce items (lambda (ok item)
					(and ok (boolean_recset_two_valued? item))) true)
				(boolean_recset_nonnull_value? expr)))
		_ (boolean_recset_nonnull_value? expr))))

/* A literal TRUE adds nothing to an intersection, a literal FALSE
nothing to a union. Only remove identities, so every nonliteral
operand is still evaluated. Keep one domain scan for an all-identity
expression. SQL UNKNOWN is never treated as a two-valued literal. */
(define boolean_recset_identity? (lambda (expr identity)
	(match expr
		((symbol sql_not) inner) (boolean_recset_identity? inner (not identity))
		((symbol not) inner) (boolean_recset_identity? inner (not identity))
		_ (and (or (number? expr) (string? expr) (identical? expr true) (identical? expr false))
			(identical? (sql_not expr) (not identity))))))

(define boolean_recset_terms (lambda (stage_catalog domain_src items intersection)
	(begin
		(define terms (filter items (lambda (item) (not (boolean_recset_identity? item intersection)))))
		(if (empty_list? terms) (boolean_recset_domain_scan_plan domain_src intersection)
			(boolean_recset_combine (if intersection 'recset_intersect 'recset_union)
				(map terms (lambda (item) (boolean_recset_expr_plan stage_catalog domain_src item))))))))

/* Compile true-row sets recursively. AND/OR are exact set intersection/union.
CASE is a disjoint union of its true and false-condition branches; SQL treats a
NULL WHEN condition like false, which is exactly the complement of its true-row
set. COALESCE(x,FALSE) preserves x's true rows. Leaves without stage probes stay
one ordinary scan_recset, while stage leaves use the carrier projection above. */
(define boolean_recset_expr_plan (lambda (stage_catalog domain_src expr)
	(begin
		(define probe_leaf (boolean_recset_probe_leaf_plan stage_catalog domain_src expr))
		(if (not (nil? probe_leaf))
			probe_leaf
			(match expr
				((symbol sql_not) inner)
				(if (boolean_recset_two_valued? inner)
					(list (quote recset_not)
						(physical_query_tx_symbol)
						(boolean_recset_expr_plan stage_catalog domain_src inner))
					(neumann_fail "build_queryplan"
						"boolean RecSet complement requires a two-valued operand"))
				((quote sql_not) inner)
				(boolean_recset_expr_plan stage_catalog domain_src
					(list (symbol "sql_not") inner))
				((symbol not) inner)
				(boolean_recset_expr_plan stage_catalog domain_src
					(list (symbol "sql_not") inner))
				((quote not) inner)
				(boolean_recset_expr_plan stage_catalog domain_src
					(list (symbol "sql_not") inner))
				((symbol equal??) inner true)
				(boolean_recset_expr_plan stage_catalog domain_src inner)
				((quote equal??) inner true)
				(boolean_recset_expr_plan stage_catalog domain_src inner)
				((symbol coalesceNil) inner false)
				(boolean_recset_expr_plan stage_catalog domain_src inner)
				((quote coalesceNil) inner false)
				(boolean_recset_expr_plan stage_catalog domain_src inner)
				((symbol coalesceNil) inner 0)
				(boolean_recset_expr_plan stage_catalog domain_src inner)
				((quote coalesceNil) inner 0)
				(boolean_recset_expr_plan stage_catalog domain_src inner)
				((symbol coalesceNil) inner nil)
				(boolean_recset_expr_plan stage_catalog domain_src inner)
				((quote coalesceNil) inner nil)
				(boolean_recset_expr_plan stage_catalog domain_src inner)
				((symbol >) inner 0)
				(if (empty_list? (expr_probe_stages inner))
					(boolean_recset_domain_scan_plan domain_src expr)
					(boolean_recset_expr_plan stage_catalog domain_src inner))
				((quote >) inner 0)
				(boolean_recset_expr_plan stage_catalog domain_src
					(list (symbol ">") inner 0))
				((symbol if) condition then_expr else_expr)
				(begin
					(define condition_set
						(boolean_recset_expr_plan stage_catalog domain_src condition))
					(define then_set
						(boolean_recset_expr_plan stage_catalog domain_src then_expr))
					(define else_set
						(boolean_recset_expr_plan stage_catalog domain_src else_expr))
					(boolean_recset_combine (quote recset_union) (list
						(boolean_recset_combine (quote recset_intersect)
							(list condition_set then_set))
						(boolean_recset_combine (quote recset_intersect)
							(list (list (quote recset_not)
								(physical_query_tx_symbol) condition_set) else_set)))))
				((quote if) condition then_expr else_expr)
				(boolean_recset_expr_plan stage_catalog domain_src
					(list (symbol "if") condition then_expr else_expr))
				(cons head items) (if (or (equal? head (quote and))
					(equal? head (symbol "and")))
					(boolean_recset_terms stage_catalog domain_src items true)
					(if (or (equal? head (quote or)) (equal? head (symbol "or")))
						(boolean_recset_terms stage_catalog domain_src items false)
						(if (empty_list? (expr_probe_stages expr))
							(boolean_recset_domain_scan_plan domain_src expr)
							(neumann_fail "build_queryplan"
								(concat "boolean RecSet expression contains an unsupported probe shape: "
									(serialize expr))))))
				_ (if (empty_list? (expr_probe_stages expr))
					(boolean_recset_domain_scan_plan domain_src expr)
					(neumann_fail "build_queryplan"
						(concat "boolean RecSet expression contains an unsupported probe shape: "
							(serialize expr)))))))))

(define boolean_recset_domain_scan_plan (lambda (domain_src expr)
	(begin
		(define alias (source_alias domain_src))
		(define filtercols (extract_columns_for_alias domain_src expr))
		(compile_scan_plan (quote scan_recset)
			(physical_query_tx_symbol)
			(source_table_expr domain_src)
			(cons (quote list) filtercols)
			(list (quote lambda)
				(map filtercols (lambda (col)
					(scan_callback_symbol_for_alias alias col)))
				(lower_column_expr_for_alias domain_src expr))))))

/* A boolean scalar grouped by a unique key needs no mutable query-group table.
The boolean tree is lowered to RecSet algebra, so every nested carrier is built
once and every base-only leaf remains a vectorized domain scan. */
(define build_query_boolean_recset_plan (lambda (stage_catalog input domain_src keys ags)
	(begin
		(define alias (source_alias domain_src))
		(define key_cols (map keys (lambda (key)
			(direct_column_name_for_alias domain_src key))))
		(if (or (not (equal? (count ags) 1))
			(reduce key_cols (lambda (invalid col) (or invalid (nil? col))) false))
			(neumann_fail "build_queryplan" "boolean RecSet sink requires one value and direct domain keys")
			true)
		(if (or (not (equal? (count (qb_sources input)) 1))
			(not (equal? (source_alias (car (qb_sources input))) alias)))
			(neumann_fail "build_queryplan" "boolean RecSet sink requires one fully lowered domain source")
			true)
		(define bool_expr (car (scalar_first_probe_parts (car ags))))
		(define condition (combine_where
			(combine_where (qb_where input) (source_join_expr domain_src))
			(list (quote equal??) bool_expr true)))
		(boolean_recset_expr_plan stage_catalog domain_src condition))))

(define union_branch_group_row_fields (lambda (candidate_alias branch keys key_names ags value_cols)
	(begin
		(define projection (qb_fields branch))
		(define key_fields (map (produceN (count keys)) (lambda (i)
			(list (nth key_names i)
				(rewrite_derived_ref candidate_alias projection (nth keys i))))))
		(define value_fields (map (produceN (count ags)) (lambda (i)
			(match (nth ags i)
				(cons agg_expr (cons _agg_reduce (cons _agg_neutral _rest)))
				(list (nth value_cols i)
					(if (equal? (nth ags i) aggregate_count_descriptor)
						(if (empty_list? keys) 1 (rewrite_derived_ref candidate_alias projection (car keys)))
						(rewrite_derived_ref candidate_alias projection agg_expr)))
				_ (neumann_fail "build_queryplan" "union-input aggregate insert expects aggregate descriptor")))))
		(merge (list (merge key_fields) (merge value_fields))))))

(define lower_union_block_as_dataset_reduce (lambda (block keys key_names ags value_cols row_mapper reduce_expr neutral_expr shard_reduce_expr)
	(begin
		(define candidate_alias (qassoc_get (union_facts block) (quote alias) "__union"))
		(define branches (union_branches block))
		(reduce branches (lambda (acc branch)
			(list shard_reduce_expr
				acc
				(if (or (not (empty_list? (qb_group branch))) (not (nil? (qb_having branch)))
					(query_block_has_aggregates? branch))
					(lower_grouped_union_branch_reduce candidate_alias branch keys key_names ags value_cols
						row_mapper reduce_expr neutral_expr shard_reduce_expr)
					(begin
						(define fields (union_branch_group_row_fields candidate_alias branch keys key_names ags value_cols))
						/* A branch can own grouped/limited derived stages. Use the same
						physical preparation as an ordinary SELECT before reducing its rows. */
						(define prepared (if (empty_list? (qb_stages branch)) nil
							(prepare_simple_query_block_physical_core (make_query_block
								(qb_schema branch) (qb_sources branch) fields (qb_where branch)
								(qb_group branch) (qb_having branch) (qb_order branch)
								(qb_limit branch) (qb_offset branch) (qb_hidden branch)
								(qb_stages branch) (qb_facts branch)))))
						(define core (if (nil? prepared) branch (nth prepared 1)))
						(define result (lower_query_block_as_dataset_reduce core
							(if (nil? prepared) fields (qb_fields core))
							row_mapper reduce_expr neutral_expr shard_reduce_expr))
						(if (nil? prepared) result
							(cons (quote !begin) (append (nth prepared 0)
								(list (list (quote lambda) (list (quote __union_branch_result))
									(cons (quote !begin) (append (nth prepared 2) (quote __union_branch_result)))) result))))))))
			neutral_expr))))

/* Bounded UNION states use the same native scoped key relation as volatile
GROUP/DISTINCT producers. Its native key index retires only missing keys of
this invocation; surviving maintained rows retain their ordinary update path.
Distinct LIST-state consumers keep their existing representation until their
separate native state owner is implemented. */

(define build_union_group_aggregates_insert_plan (lambda (input stage grouptbl keys key_names ags)
	(if (reduce ags (lambda (valid ag)
		(and valid (or (bounded_scalar_aggregate? ag)
			(equal? (cadr ag) (scalar_once_reduce_first))))) true)
		(build_native_group_insert_plan input stage grouptbl keys key_names ags
			(map ags (lambda (ag) (group_stage_aggregate_column stage ag))))
		(build_union_group_assoc_insert_plan input stage grouptbl keys key_names ags))))

(define build_native_group_insert_plan (lambda (input stage grouptbl keys key_names ags value_cols)
	(begin
		(define schema (logical_relation_schema input))
		(define columns (merge (list key_names value_cols)))
		(define params (map columns symbol))
		(define key_index (quote __union_group_key_index))
		(define target (list (quote table) schema false grouptbl false (physical_query_tx_symbol)))
		(define native_stage (make_group_stage
			(gs_id stage) input (gs_domain stage) keys ags (gs_having stage)
			(gs_output stage) (gs_order stage) (gs_limit stage) (gs_offset stage)
			(qassoc_set (gs_facts stage) (quote aggregate_output_columns) value_cols)))
		(lower_runtime_group_relation (group_stage_lowering_catalog stage) schema native_stage '()
			(lambda (native_table _scope)
				(list (quote begin)
					(list (quote define) key_index
						(list (quote recset_key_index) (physical_query_tx_symbol)
							(compile_scan_plan (quote scan_recset) (physical_query_tx_symbol)
								native_table (quoted_runtime_list '()) (list (quote lambda) '() true))
							(quoted_runtime_list key_names) "group"))
					(group_cleanup_missing_membership_plan schema grouptbl keys key_names
						(physical_query_tx_symbol) (cons key_index (map key_names symbol)))
					(compile_scan_plan (quote scan) (physical_query_tx_symbol) native_table
						(quoted_runtime_list '()) (list (quote lambda) '() true)
						(quoted_runtime_list columns)
						(list (quote lambda) (cons (quote __acc) params)
							(list (quote begin)
								(list (quote insert) target (quoted_runtime_list columns)
									(list (quote list) (runtime_cons_list_expr (merge (list
										(map key_names symbol)
										(mapIndex ags (lambda (i ag)
											(aggregate_finalize_expr ag (symbol (nth value_cols i)))))))))
									(group_upsert_collision_cols value_cols false)
									(group_upsert_collision_lambda value_cols false)
									true nil (physical_query_tx_symbol)) nil))
						nil nil false))) false))))

(define build_union_group_assoc_insert_plan (lambda (input stage grouptbl keys key_names ags)
	(begin
		(define schema (logical_relation_schema input))
		(define row_key_names key_names)
		(define value_cols (map (produceN (count ags)) (lambda (i) (concat "__agg" i))))
		(define key_symbols (map row_key_names (lambda (col) (symbol col))))
		(define value_symbols (map value_cols (lambda (col) (symbol col))))
		(define key_expr (group_state_key_expr key_symbols))
		(define payload_expr (runtime_cons_list_expr (map (produceN (count ags)) (lambda (i)
			(if (equal? (nth ags i) aggregate_count_descriptor)
				1
				(aggregate_map_value_expr (nth ags i) (nth value_symbols i)))))))
		(define merge_payload (list (quote lambda) (list (quote old) (quote new))
			(aggregate_payload_merge_expr ags 0)))
		(define finish_expr (group_insert_finish_expr schema grouptbl keys key_names
			(map ags (lambda (ag) (group_stage_aggregate_column stage ag))) false (physical_query_tx_symbol)))
		(define row_mapper (list (quote lambda)
			(merge (list key_symbols value_symbols))
			(runtime_cons_list_expr (list key_expr payload_expr))))
		(define reduce_expr (list (quote lambda) (list (quote acc) (quote rowvals))
			(list (quote set_assoc)
				(quote acc)
				(list (quote car) (quote rowvals))
				(list (quote cadr) (quote rowvals))
				merge_payload)))
		(define neutral_expr (list (quote list)))
		(define combine_grouped (grouped_state_merge_expr merge_payload))
		(list
			(list (quote lambda) (list (quote grouped)) finish_expr)
			(finalize_query_grouped_assoc_expr ags
				(lower_union_block_as_dataset_reduce
					input keys row_key_names ags value_cols row_mapper reduce_expr neutral_expr combine_grouped))))))

/* Scalar single-row reduction owns native key/value/count state just like
other bounded aggregates. Its declared empty D seed survives zero input rows,
so an uncorrelated scalar still emits one NULL; duplicate rows retain the
ordinary count/overflow check in the scalar consumer. */
(define build_scalar_single_query_stage_fill_plan (lambda (input stage grouptbl keys key_names value_ag count_ag value_col count_col)
	(build_native_group_insert_plan input stage grouptbl keys key_names
		(list value_ag count_ag) (list value_col count_col))))

(define build_group_keytable_cleanup (lambda (src schema alias grouptbl keys key_names)
	(begin
		(define pairs (map (produceN (count keys)) (lambda (i)
			(match (nth keys i)
				((symbol get_column) _ _ col col_ic) (list (resolve_physical_column_name src col col_ic) (nth key_names i))
				((quote get_column) _ _ col col_ic) (list (resolve_physical_column_name src col col_ic) (nth key_names i))
				_ nil))))
		(if (reduce pairs (lambda (bad p) (or bad (nil? p))) false)
			nil
			(list (quote register_keytable_cleanup)
				(source_native_table_expr src (quote tx))
				(list (quote table) schema false grouptbl false (quote tx))
				alias
				(cons (quote list) (map pairs (lambda (p) (cons (quote list) p)))))))))

(define rewrite_source_for_group_domain (lambda (input alias grouptbl keys key_names naming_stage src)
	(begin
		(define resolved (canonical_column_expr_for_alias alias (source_join_expr src)))
		(rewrite_source_for_group_domain_indexed input alias grouptbl keys key_names naming_stage
			(make_group_key_index keys (list resolved)) src resolved))))

(define rewrite_source_for_group_domain_indexed (lambda (input alias grouptbl keys key_names naming_stage key_index src resolved_join)
	(begin
		/* In the final JOIN the right operand binds its own columns again.
		Only references to the grouped side must come from the group keys. */
		(define projection (group_projection_contract input naming_stage group_aggregate_read_expr))
		(define grouped (filter (cadr projection) (lambda (source)
			(not (equal? (source_alias source) (source_alias src))))))
		(list (source_alias src) (source_schema src) (source_relation src) (source_outer? src)
			(replace_group_expr_indexed input alias grouptbl keys key_names naming_stage key_index
				(source_join_expr src) resolved_join (list (car projection) grouped))
			(source_declarations src)))))

(define lowering_catalog? (lambda (catalog)
	(match catalog
		((symbol lowering-catalog) _stages _id_index _group_cache_index _parent _planning_session _input_profile _input_contracts _lifetime_index) true
		_ false)))

(define lowering_catalog_stages (lambda (catalog)
	(if (not (lowering_catalog? catalog))
		catalog
		(begin
			(define local_stages (nth catalog 1))
			(define parent (nth catalog 4))
			(if (lowering_catalog? parent)
				(unique_stages_by_id (merge (list local_stages (lowering_catalog_stages parent))))
				local_stages)))))

(define lowering_catalog_id_index (lambda (catalog) ((nth catalog 2))))
(define lowering_catalog_group_cache_index (lambda (catalog)
	(if (expression_equal? (lowering_catalog_input_profile catalog) 'caller) '()
		((nth catalog 3)))))
(define lowering_catalog_parent (lambda (catalog) (nth catalog 4)))

/* Diagnostics context belongs to the physical catalog handle, never to
nested aggregate facts: those can participate in structural identities. */
/* The input profile is immutable physical context. It is attached only after
semantic stage/cache identities have been fixed, through the existing native
lowering-catalog handle. Neither a logical fact nor a runtime session flag
selects the caller's private view. A child catalog inherits this same choice. */
(define lowering_catalog_input_profile (lambda (catalog)
	(if (not (lowering_catalog? catalog)) nil
		(if (nil? (nth catalog 6))
			(lowering_catalog_input_profile (lowering_catalog_parent catalog))
			(nth catalog 6)))))

/* This compile-only collector certifies materializers actually emitted by the
selected alternative. Direct probes never register an unused stage here. It
is carried only by the physical catalog, never by a semantic fact or runtime
program, and the region consumes its one refusal before any effects. */
(define lowering_catalog_input_contracts (lambda (catalog)
	(if (not (lowering_catalog? catalog)) nil
		(if (nil? (nth catalog 7))
			(lowering_catalog_input_contracts (lowering_catalog_parent catalog))
			(nth catalog 7)))))
(define lowering_catalog_with_input_contracts (lambda (catalog contracts)
	(if (nil? contracts) catalog
		(begin
			(define indexed (if (lowering_catalog? catalog) catalog
				(make_indexed_lowering_catalog (coalesceNil catalog '()) nil)))
			(list 'lowering-catalog (nth indexed 1) (nth indexed 2)
				(nth indexed 3) (nth indexed 4)
				(lowering_catalog_planning_session indexed)
				(lowering_catalog_input_profile indexed) contracts (nth indexed 8))))))

(define lowering_catalog_with_input_profile (lambda (catalog profile)
	(if (nil? profile) catalog
		(begin
			(define indexed (if (lowering_catalog? catalog) catalog
				(make_indexed_lowering_catalog (coalesceNil catalog '()) nil)))
			(list 'lowering-catalog (nth indexed 1) (nth indexed 2)
				(nth indexed 3) (nth indexed 4)
				(lowering_catalog_planning_session indexed) profile (lowering_catalog_input_contracts indexed) (nth indexed 8))))))

/* Rebinding coordinates creates a new physical catalog with the same input
owner. Its logical stages are transformed by the existing caller's projector;
no second projector or fallback catalog can discard a selected private mode. */
(define lowering_catalog_rebind (lambda (catalog stages)
	(lowering_catalog_with_input_contracts
		(lowering_catalog_with_input_profile
			(lowering_catalog_with_planning_session
				(if (or (lowering_catalog? catalog) (lowering_catalog? stages))
					(make_indexed_lowering_catalog (lowering_catalog_stages stages) nil)
					(make_lowering_catalog (lowering_catalog_stages stages)))
				(lowering_catalog_planning_session catalog))
			(lowering_catalog_input_profile catalog))
		(lowering_catalog_input_contracts catalog))))

/* A semantic projector changes local stages or parent, so both lazy derived
indexes need a fresh closure. Context fields are compile-owner handles, copied
exactly; flattening the parent would change local-before-parent lookup order. */
(define lowering_catalog_with_projected_frame (lambda (catalog stages parent) (begin
	(define projected (make_indexed_lowering_catalog stages parent))
	(list 'lowering-catalog stages (nth projected 2) (nth projected 3) parent
		(nth catalog 5) (nth catalog 6) (nth catalog 7) (nth projected 8)))))

(define lowering_catalog_caller_input? (lambda (catalog)
	(expression_equal? (lowering_catalog_input_profile catalog) 'caller)))

(define lowering_catalog_with_planning_session (lambda (catalog planning_session)
	(if (or (nil? planning_session) (empty_list? catalog)) catalog
		(begin
			(define indexed (if (lowering_catalog? catalog) catalog
				(make_indexed_lowering_catalog catalog nil)))
			(list 'lowering-catalog (nth indexed 1) (nth indexed 2)
				(nth indexed 3) (nth indexed 4) planning_session
				(lowering_catalog_input_profile indexed) (lowering_catalog_input_contracts indexed) (nth indexed 8))))))

(define lowering_catalog_planning_session (lambda (catalog)
	(if (not (lowering_catalog? catalog)) nil
		(if (nil? (nth catalog 5))
			(lowering_catalog_planning_session (lowering_catalog_parent catalog))
			(nth catalog 5)))))

/* Only a reference outside the inline lexical tree consults this
directory. Keep the resolver present so missing producers still fail closed,
and construct its complete dependency index at the first external read. */
(define reusable_in_stage_scope? (lambda (catalog node nested)
	(begin
		(define index (once (lambda ()
			(stage_dependency_id_index (if nested (invocation_group_catalog catalog node) catalog)))))
		(not (query_requires_fresh_invocation? node
			(lambda (id) (get_assoc (index) id)) true)))))

/* The catalog owns compile-only semantic answers for its exact immutable
stage declarations. A rebound or extended catalog receives a new index;
changing only diagnostics or physical caller ownership keeps those answers.
No row values, transaction state or executable plans enter this index. */
(define make_indexed_lowering_catalog (lambda (stages parent)
	(list 'lowering-catalog stages
		(once (lambda () (stage_dependency_id_index stages)))
		(once (lambda () (named_group_cache_index
			(if (lowering_catalog? parent)
				(unique_stages_by_id (merge (list stages (lowering_catalog_stages parent)))) stages)
			stages)))
		parent nil nil nil
		(once (lambda () (begin
			(define available (if (lowering_catalog? parent)
				(unique_stages_by_id (merge (list stages (lowering_catalog_stages parent)))) stages))
			(define answers (make_structural_catalog 'ast))
			(lambda (node nested) (begin
				(define key (list nested node))
				(define known (answers key))
				(if (not (nil? known)) (car known)
					(begin
						(define reusable (reusable_in_stage_scope? available node nested))
						(answers key (list reusable))
						reusable))))))))))

(define lowering_catalog_result_reusable? (lambda (catalog node nested)
	(if (lowering_catalog? catalog) (((nth catalog 8)) node nested)
		(reusable_in_stage_scope? catalog node nested))))

(define lowering_catalog_linear_count? (lambda (stage_count) (<= stage_count 24)))

(define make_lowering_catalog (lambda (stages)
	(begin
		(define available_stages (coalesceNil stages '()))
		(if (or (lowering_catalog? available_stages) (lowering_catalog_linear_count? (count available_stages)))
			available_stages
			(make_indexed_lowering_catalog available_stages nil)))))

(define lowering_catalog_with_local_stages (lambda (catalog stages)
	(begin
		(define local_stages (if (lowering_catalog? catalog)
			(filter (coalesceNil stages '()) (lambda (stage)
				/* A local declaration owns its ID even when a parent already
				defines it. Only the same actual declaration needs no child frame. */
				(if (group_stage? stage)
					(not (identical? stage (stage_by_id catalog (gs_id stage))))
					true)))
			(coalesceNil stages '())))
		(if (empty_list? local_stages)
			catalog
			(if (lowering_catalog? catalog)
				(make_indexed_lowering_catalog local_stages catalog)
				(unique_stages_by_id (merge (list local_stages catalog))))))))

(define stage_by_id (lambda (stages stage_id)
	(if (lowering_catalog? stages)
		(begin
			/* Retain the measured small-catalog linear lookup crossover. The
			immutable index is created lazily only when an indexed consumer needs it. */
			(define local (if (lowering_catalog_linear_count? (count (nth stages 1)))
				(stage_by_id (nth stages 1) stage_id)
				(get_assoc (lowering_catalog_id_index stages) stage_id)))
			(if (not (nil? local))
				local
				(begin
					(define parent (lowering_catalog_parent stages))
					(if (lowering_catalog? parent) (stage_by_id parent stage_id) nil))))
		(reduce (coalesceNil stages '()) (lambda (found stage)
			(if (not (nil? found))
				found
				(if (and (group_stage? stage) (equal? (gs_id stage) stage_id))
					stage
					nil)))
			nil))))

(define stage_for_output_relation (lambda (stages relation)
	(if (not (stage_output_relation? relation))
		nil
		(stage_by_id stages (stage_output_relation_id relation)))))

(define physicalize_stage_output_source (lambda (stages src)
	(begin
		(define relation (source_relation src))
		(if (not (stage_output_relation? relation))
			src
			(begin
				(define id (stage_output_relation_id relation))
				(define stage (stage_for_output_relation stages relation))
				(if (nil? stage)
					(neumann_fail "build_queryplan" (concat "physicalize stage-output source references unknown stage " id))
					true)
				(if (scoped_relational_program_stage? stage)
					(neumann_fail "build_queryplan" "iteration output requires its scoped physical producer") true)
				(if (equal? (qassoc_get (gs_facts stage) (quote null_semantics) nil) (quote rows)) (if (first_partition_row_stage? stage)
					(source_with_declarations src (group_carrier_source_declarations stage
						(qassoc_get (gs_facts stage) (quote group-value-collations) (list))))
					(neumann_fail "build_queryplan" "row partition lost its complete first-row contract"))
					(begin
						(define keys (if (empty_list? (gs_keys stage)) (list 1) (gs_keys stage)))
						(source_with_join_expr
							(if (invocation_group_stage? stages stage)
								(source_with_declarations (source_with_relation src (list (quote scoped-stage-table) id))
									(invocation_group_source_declarations stage (invocation_group_computed_order_exprs stage)))
								(source_with_declarations
									(source_with_schema_relation src
										(group_stage_cache_schema stage) (group_stage_cache_relation stage))
									(group_carrier_source_declarations stage (list))))
							(combine_where (source_join_expr src)
								(group_stage_session_filter_expr stage (source_alias src) keys (group_key_cols keys)))))))))))

(define physicalize_stage_output_sources (lambda (stages sources)
	(map (coalesceNil sources '()) (lambda (src)
		(physicalize_stage_output_source stages src)))))

(define physicalize_stage_output_sources_except (lambda (stages sources retained_stage_ids)
	(map (coalesceNil sources '()) (lambda (src)
		(if (and (stage_output_relation? (source_relation src))
			(contains? retained_stage_ids
				(stage_output_relation_id (source_relation src))))
			src
			(physicalize_stage_output_source stages src))))))

(define stage_outputs_from_sources_using (lambda (stages sources)
	(unique_stages_by_id (filter (map (coalesceNil sources '()) (lambda (src)
		(match src
			'(_alias _schema relation _outer _join_expr _declarations)
			(if (not (stage_output_relation? relation))
				nil
				(begin
					(define id (stage_output_relation_id relation))
					(define stage (stage_for_output_relation stages relation))
					(if (nil? stage)
						(neumann_fail "build_queryplan" (concat "dependency stage-output source references unknown stage " id))
						stage)))
			_ nil)))
		(lambda (stage) (not (nil? stage)))))))

(define available_stage_outputs_from_sources_using (lambda (stages sources)
	(filter (map (coalesceNil sources '()) (lambda (src)
		(if (stage_output_relation? (source_relation src))
			(stage_for_output_relation stages (source_relation src))
			nil)))
		(lambda (stage) (not (nil? stage))))))

(define source_stage_output_stage (lambda (stages src)
	(if (not (stage_output_relation? (source_relation src)))
		nil
		(stage_for_output_relation stages (source_relation src)))))

/* A scoped program has an invocation producer rather than an enumerable
maintained carrier. Canonical cardinality wrappers over that source
retain their own count/overflow reducer when consumed through the same probe. */
(define scoped_program_probe_stage? (lambda (stages stage)
	(or (scoped_relational_program_stage? stage)
		(and (scalar_cardinality_probe_supported? stage)
			(and (query_block? (gs_input stage))
				(not (empty_list? (filter (qb_sources (gs_input stage)) (lambda (src)
					(scoped_program_probe_stage? stages (source_stage_output_stage stages src)))))))))))

(define constant_scalar_or_presence_stage_output_source? (lambda (stages src)
	(begin
		(define stage (if (stage_output_relation? (source_relation src))
			(source_stage_output_stage stages src)
			(stage_for_group_cache_source stages src)))
		(and (group_stage? stage)
			(query_result_reusable_using_stages? stages stage)
			(and (or (scalar_value_stage? stage) (presence_probe_stage? stage))
				(and (empty_list? (gs_domain stage))
					(not (stage_has_residual_outer_refs? stage))))))))

(define scalar_first_stage_output_source? (lambda (stages src)
	(and (stage_output_relation? (source_relation src))
		(begin
			(define stage (stage_by_id stages (stage_output_relation_id (source_relation src))))
			(scalar_first_probe_supported? stage)))))

(define scalar_aggregate_probe_stage_output_source? (lambda (stages src)
	(and (stage_output_relation? (source_relation src))
		(begin
			(define stage (stage_by_id stages (stage_output_relation_id (source_relation src))))
			(scalar_aggregate_probe_supported? stage)))))

(define scalar_cardinality_probe_stage_output_source? (lambda (stages src)
	(and (stage_output_relation? (source_relation src))
		(begin
			(define stage (stage_by_id stages (stage_output_relation_id (source_relation src))))
			(scalar_cardinality_probe_supported? stage)))))

/* A selective LEFT JOIN may evaluate a grouped base-table source as a keyed
aggregate scan. Keep every ambiguous outer-join shape on the shared group cache. */
(define direct_group_probe_input (lambda (stage)
	(begin
		(define input (if (group_stage? stage) (gs_input stage) nil))
		(if (and (query_block? input)
			(and (single_source? (qb_sources input))
				(and (source_is_base_table? (car (qb_sources input)))
					(and (empty_list? (qb_stages input))
						(and (empty_list? (qb_group input))
							(and (nil? (qb_having input))
								(and (empty_list? (qb_order input))
									(and (nil? (qb_limit input)) (nil? (qb_offset input))))))))))
			input
			nil))))

(define direct_group_probe_key_ref? (lambda (stage_alias key_name expr)
	(match expr
		((symbol get_column) tblvar _tbl_ignorecase col _col_ignorecase)
		(and (equal?? tblvar stage_alias) (equal?? col key_name))
		((quote get_column) tblvar _tbl_ignorecase col _col_ignorecase)
		(and (equal?? tblvar stage_alias) (equal?? col key_name))
		_ false)))

(define direct_group_probe_lookup_from_term (lambda (stage_alias key_name term)
	(match term
		'(op left right) (if (or (equal? op (quote equal?)) (equal? op (quote equal??)))
			(if (direct_group_probe_key_ref? stage_alias key_name left)
				(if (expr_refs_alias? nil stage_alias right) nil right)
				(if (direct_group_probe_key_ref? stage_alias key_name right)
					(if (expr_refs_alias? nil stage_alias left) nil left)
					nil))
			nil)
		_ nil)))

(define direct_group_probe_lookup_keys (lambda (stage src)
	(begin
		(define terms (split_and_terms (coalesceNil (source_join_expr src) true)))
		(define key_names (group_key_cols (gs_keys stage)))
		(define lookups (map key_names (lambda (key_name)
			(reduce terms (lambda (found term)
				(coalesceNil found (direct_group_probe_lookup_from_term (source_alias src) key_name term)))
				nil))))
		(if (and (equal? (count terms) (count key_names))
			(reduce lookups (lambda (complete lookup) (and complete (not (nil? lookup)))) true))
			lookups
			nil))))

(define direct_group_probe_expr_refs_key? (lambda (stage_alias key_names expr)
	(match expr
		((symbol get_column) tblvar _tbl_ignorecase col _col_ignorecase)
		(and (equal?? tblvar stage_alias) (contains? key_names col))
		((quote get_column) tblvar _tbl_ignorecase col _col_ignorecase)
		(and (equal?? tblvar stage_alias) (contains? key_names col))
		(cons head tail) (or
			(direct_group_probe_expr_refs_key? stage_alias key_names head)
			(reduce tail (lambda (found item)
				(or found (direct_group_probe_expr_refs_key? stage_alias key_names item))) false))
		_ false)))

(define direct_group_probe_consumers_safe? (lambda (stage src consumers)
	(not (direct_group_probe_expr_refs_key?
		(source_alias src)
		(group_key_cols (gs_keys stage))
		consumers))))

(define source_join_consumers_except (lambda (sources excluded_src)
	(map
		(filter (coalesceNil sources '()) (lambda (src)
			(not (equal? (source_alias src) (source_alias excluded_src)))))
		source_join_expr)))

(define direct_group_probe_stage_for_block_source (lambda (stages sources src consumers)
	(direct_group_probe_stage_for_source stages src
		(list consumers (source_join_consumers_except sources src)))))

/* A scalar group exports aggregates to caller expressions, rather than through
its own gs_output projection. Read those exact published coordinates from the
existing lexical free-column owner; quoted/catalog data and locally bound SQL
aliases do not demand an export. The one-element result distinguishes a valid
empty subset from an unresolved/ambiguous caller coordinate. */
(define direct_group_probe_demanded_aggregates (lambda (stage src consumers)
	(begin
		(define names (group_stage_aggregate_columns stage))
		(define keys (group_key_cols (gs_keys stage)))
		(define references (logical_relation_free_column_refs consumers))
		(define owned (filter references (lambda (reference)
			(if (nil? (nth reference 1)) false
				(source_alias_matches? src (source_alias src) (nth reference 1) (nth reference 2))))))
		(define ambiguous (reduce references (lambda (blocked reference)
			(or blocked (if (nil? (nth reference 1))
				(not (nil? (binding_column_name names (nth reference 3) (nth reference 4)))) false))) false))
		(define unresolved (reduce owned (lambda (blocked reference)
			(or blocked (nil? (binding_column_name (merge (list keys names))
				(nth reference 3) (nth reference 4))))) false))
		(define requested (filter (map owned (lambda (reference)
			(binding_column_name names (nth reference 3) (nth reference 4))))
			(lambda (name) (not (nil? name)))))
		(define visible (map (stage_aggregates_for_fields (gs_output stage))
			(lambda (aggregate) (group_stage_aggregate_column stage aggregate))))
		(if (or ambiguous unresolved) nil
			(list (map (filter (produceN (count (gs_aggregates stage))) (lambda (index)
				(or (contains? requested (nth names index)) (contains? visible (nth names index)))))
				(lambda (index) (nth (gs_aggregates stage) index))))))))

(define direct_group_probe_aggregates_safe? (lambda (aggregates)
	(reduce aggregates (lambda (safe ag)
		/* A hidden COUNT(*) in the transformed stage distinguishes an empty LEFT
		probe from a matched COUNT group whose visible value is zero. */
		(and safe (not (distinct_aggregate_descriptor? ag))
			(or (aggregate_count_like? ag) (nil? (nth ag 2))))) true)))

(define direct_group_probe_aggregates_with_presence (lambda (aggregates)
	(begin
		(define needs_presence (reduce aggregates
			(lambda (needed ag)
				(or needed (and (not (expression_equal? ag aggregate_count_descriptor))
					(not (nil? (nth ag 2)))))) false))
		(if needs_presence
			(dedupe_aggregates_by_col
				(merge (list aggregates (list aggregate_count_descriptor))))
			aggregates))))

(define direct_group_probe_rebind_input_expr (lambda (input_src expr)
	(match expr
		((symbol get_column) _alias _alias_ignorecase column column_ignorecase)
		(list (quote get_column) (source_alias input_src) false column column_ignorecase)
		((quote get_column) alias alias_ignorecase column column_ignorecase)
		(direct_group_probe_rebind_input_expr input_src
			(list (symbol "get_column") alias alias_ignorecase column column_ignorecase))
		(cons head tail) (cons head (map tail (lambda (item)
			(direct_group_probe_rebind_input_expr input_src item))))
		_ expr)))

(define direct_group_probe_stage_for_source (lambda (stages src consumers)
	(if (or (nil? consumers)
		(not (and (source_outer? src) (stage_output_relation? (source_relation src)))))
		nil
		(begin
			(define stage (stage_by_id stages (stage_output_relation_id (source_relation src))))
			(if (not (group_stage? stage))
				nil
				(if (qassoc_get (gs_facts stage) (quote direct_group_probe) false)
					stage
					(begin
						(define input (direct_group_probe_input stage))
						(define lookups (if (nil? input) nil (direct_group_probe_lookup_keys stage src)))
						(define demand (if (nil? input) nil
							(direct_group_probe_demanded_aggregates stage src consumers)))
						(define aggregates (if (nil? demand) '() (car demand)))
						(if (reduce (list
							(not (nil? (qassoc_get (gs_facts stage) (quote purpose) nil)))
							/* Scalar-value stages retain their bounded row/cardinality owner. */
							(scalar_value_stage? stage)
							(nil? input)
							(nil? lookups)
							(nil? demand)
							(not (equal? (coalesceNil (gs_having stage) true) true))
							(stage_has_residual_outer_refs? stage)
							(not (direct_group_probe_aggregates_safe? aggregates))
							(not (direct_group_probe_consumers_safe? stage src consumers)))
							(lambda (blocked item) (or blocked item)) false)
							nil
							(begin
								(define input_src (car (qb_sources input)))
								(define selected (direct_group_probe_aggregates_with_presence aggregates))
								/* Retain the original published name of each selected descriptor
								before physical rebinding changes its input coordinates. */
								(define selected_stage (group_prepare_stage_with_aggregates stage
									(map selected (lambda (aggregate)
										(list aggregate (group_stage_aggregate_column stage aggregate))))))
								(define condition (combine_where (qb_where input) (source_join_expr input_src)))
								(define facts (qassoc_set
									(qassoc_set
										(qassoc_set
											(qassoc_set
												(qassoc_set
													(gs_facts selected_stage)
													(quote null_semantics)
													(quote aggregate))
												(quote partition_by) (gs_keys stage))
											(quote result_max_rows_per_partition) 1)
										(quote lookup-keys) lookups)
									(quote direct_group_probe) true))
								(make_group_stage
									(gs_id stage)
									input_src
									(gs_domain stage)
									(map (gs_keys stage) (lambda (key)
										(direct_group_probe_rebind_input_expr input_src key)))
									(map (gs_aggregates selected_stage) (lambda (ag)
										(direct_group_probe_rebind_input_expr input_src ag)))
									(gs_having stage)
									(gs_output stage)
									(gs_order stage)
									(gs_limit stage)
									(gs_offset stage)
									/* Rebinding to a base source changes the storage contract.
									The query carrier stores ordinary payloads. Its cache name
									cannot identify maintained computed columns on the base. */
									(qassoc_set_without facts (quote condition)
										(direct_group_probe_rebind_input_expr input_src condition) (quote group_cache))))))))))))

(define presence_stage_output_source? (lambda (stages src)
	(and (stage_output_relation? (source_relation src))
		(begin
			(define stage (stage_by_id stages (stage_output_relation_id (source_relation src))))
			(presence_probe_stage? stage)))))

(define probeable_stage_output_source? (lambda (stages src)
	(or
		(scalar_first_stage_output_source? stages src)
		(presence_stage_output_source? stages src))))

(define list_index_of_from (lambda (items value offset)
	(begin
		(define rest (coalesceNil items '()))
		(if (empty_list? rest)
			-1
			(if (equal? (car rest) value)
				offset
				(list_index_of_from (cdr rest) value (+ offset 1)))))))

(define list_index_of (lambda (items value)
	(list_index_of_from items value 0)))

(define scalar_first_stage_key_lookup_expr (lambda (stage col)
	(begin
		(define key_names (group_key_cols (gs_keys stage)))
		(define lookup_keys (qassoc_get (gs_facts stage) (quote lookup-keys) '()))
		(define idx (list_index_of key_names col))
		(if (and (>= idx 0) (< idx (count lookup_keys)))
			(nth lookup_keys idx)
			nil))))

(define probe_stage_alias_key (lambda (alias insensitive)
	(list
		(if insensitive (quote insensitive) (quote exact))
		(if (and insensitive (string? alias)) (toLower alias) alias))))

/* The dependency graph records immediate stage outputs. A retained
relation can still depend on a stage inside one UNION branch. Compact
only when every source terminates without a carrier or nested probe. */
(define scalar_probe_terminal_input? (lambda (node)
	(if (union_block? node)
		(and (empty_list? (expr_probe_stages (list 'order (union_order node) (union_limit node) (union_offset node))))
			(reduce (union_branches node) (lambda (ok branch)
				(and ok (scalar_probe_terminal_input? branch))) true))
		(query_block? node)
		(and (empty_list? (qb_stages node))
			(reduce (qb_sources node) (lambda (ok src)
				(and ok (empty_list? (expr_probe_stages (source_join_expr src)))
					(scalar_probe_terminal_input? (source_relation src)))) true)
			(empty_list? (expr_probe_stages (list 'projection (qb_fields node) (qb_where node)
				(qb_group node) (qb_having node) (qb_order node) (qb_limit node) (qb_offset node) (qb_hidden node)))))
		(string? node) (not (physical_helper_relation? node))
		(local_relation_reference? node) true
		(literal_rows_relation? node) (empty_list? (expr_probe_stages node))
		false)))

(define probe_stage_alias_index_using_graph (lambda (stages dependency_graph sources consumers driver_sources default_alias driver_condition planning_session)
	(begin
		(define entries (filter (map (coalesceNil sources '()) (lambda (src)
			(begin
				/* Eager preparation may already have replaced stage-output with the
				canonical group-cache relation. Both names resolve to the same stage
				handle and must therefore expose the same probe rewrite. */
				(define original (coalesceNil
					(source_stage_output_stage stages src)
					(stage_for_group_cache_source stages src)))
				(define direct (direct_group_probe_stage_for_block_source stages sources src consumers))
				/* A scalar cardinality stage owns its bounded query input and overflow
				contract. A direct aggregate alternative may be costed for ordinary
				groups, but must not replace that semantic operator at the consumer. */
				(define stage (if (or (scalar_cardinality_probe_supported? original)
					(scalar_aggregate_probe_stage? original))
					original
					(coalesceNil direct original)))
				(if (or (scalar_first_probe_supported? stage)
					(presence_probe_stage? stage)
					(or (scalar_aggregate_probe_supported? stage)
						(scalar_cardinality_probe_supported? stage)))
					(list src stage)
					nil))))
			(lambda (entry) (not (nil? entry)))))
		(define probe_stages (unique_stages_by_id (map entries (lambda (entry) (nth entry 1)))))
		(define closures (stage_dependency_closure_index_using_graph dependency_graph probe_stages))
		(reduce entries (lambda (index entry)
			(begin
				(define src (nth entry 0))
				(define stage (nth entry 1))
				(define direct (qassoc_get (gs_facts stage) (quote direct_group_probe) false))
				(begin
					/* A marker only needs its proper dependency closure. Embedding the
					whole query catalog in every independent marker makes emitted IR
					quadratic in the number of scalar subqueries. */
					(define probe_catalog
						(cdr (get_assoc closures (logical_stage_key stage))))
					(define fixed_stage (if (and (presence_probe_stage? stage)
						(stage_fixed_lookup_domain? stages stage driver_sources default_alias driver_condition))
						(group_stage_with_facts stage (qassoc_set (gs_facts stage) (quote fixed_lookup_domain) true))
						stage))
					/* The marker consumes its source leaf before the full catalog pass.
					Retain the compiling owner here for physical decisions and overrides. */
					/* A scalar leaf has no sibling producer to resolve. Rebind the
					existing input contracts to its own declaration before inserting
					the marker in another predicate. Otherwise every independent
					projection carries all earlier siblings through both catalogs. */
					(define leaf (and (not direct) (empty_list? probe_catalog)
						(scalar_cardinality_probe_supported? fixed_stage)
						(scalar_probe_terminal_input? (gs_input fixed_stage))))
					(define fixed_stage (if leaf
						(car (scalar_query_probe_compact_stages
							(coalesceNil (group_stage_lowering_catalog fixed_stage) stages) fixed_stage '()))
						fixed_stage))
					(define marker_stage (group_stage_with_physical_planning_session (if direct
						stage
						(group_stage_with_facts fixed_stage
							(qassoc_set
								(qassoc_set (gs_facts fixed_stage) (quote probe_catalog) probe_catalog)
								(quote promoted_probe) true))) planning_session))
					/* Preserve the driver estimate when the UNION is lowered to a
					local relation before its probe is emitted. */
					(define work (if (empty_list? (range_stage_domains marker_stage)) nil
						(range_union_driver_work (range_probe_driver_sources driver_sources))))
					(define marker_stage (if (nil? work) marker_stage
						(group_stage_with_facts marker_stage (qassoc_set (gs_facts marker_stage) 'range-driver-work work))))
					(define index_entry (list marker_stage (if (or direct leaf)
						(list marker_stage)
						(get_assoc closures (logical_stage_key stage)))))
					(define exact_key (probe_stage_alias_key (source_alias src) false))
					(define insensitive_key (probe_stage_alias_key (source_alias src) true))
					(define with_exact (if (has_assoc? index exact_key)
						index
						(set_assoc index exact_key index_entry)))
					(if (has_assoc? with_exact insensitive_key)
						with_exact
						(set_assoc with_exact insensitive_key index_entry))))) '()))))

(define probe_stage_alias_index (lambda (stages sources consumers planning_session)
	(if (empty_list? (coalesceNil sources '())) '()
		(probe_stage_alias_index_using_graph
			stages (stage_dependency_graph stages) sources consumers '() nil true planning_session))))

(define probe_stage_entry_for_alias_using_index (lambda (index default_alias tblvar tbl_ignorecase)
	(get_assoc index
		(probe_stage_alias_key (resolve_column_alias tblvar default_alias) tbl_ignorecase))))

(define rewrite_scalar_first_probe_expr_using_index (lambda (stages index default_alias expr)
	(match expr
		/* Physical probe markers are atomic lowering results. Their embedded stage
		descriptors describe the probe itself; recursively rewriting those logical
		descriptors can change correlation keys and makes a second lowering pass
		non-idempotent. A current owner's explicit invariant binding may consume
		the marker itself without visiting or rebuilding that producer. */
		((symbol scalar_first_probe) stage requested_col)
		(coalesceNil (query_invariant_probe_binding_for_col
			(coalesceNil (stage_by_id stages (gs_id stage)) stage) requested_col) expr)
		((quote scalar_first_probe) stage requested_col)
		(coalesceNil (query_invariant_probe_binding_for_col
			(coalesceNil (stage_by_id stages (gs_id stage)) stage) requested_col) expr)
		((symbol scalar_first_probe) stage requested_col _dependencies)
		(coalesceNil (query_invariant_probe_binding_for_col
			(coalesceNil (stage_by_id stages (gs_id stage)) stage) requested_col) expr)
		((quote scalar_first_probe) stage requested_col _dependencies)
		(coalesceNil (query_invariant_probe_binding_for_col
			(coalesceNil (stage_by_id stages (gs_id stage)) stage) requested_col) expr)
		((symbol scalar_aggregate_probe) _stage _requested_col) expr
		((quote scalar_aggregate_probe) _stage _requested_col) expr
		((symbol scalar_cardinality_probe) _stage _requested_col) expr
		((quote scalar_cardinality_probe) _stage _requested_col) expr
		((symbol if)
			((symbol >) ((symbol coalesceNil) ((symbol get_column) count_alias count_tbl_ic count_col count_col_ic) 0) 1)
			((symbol error) message)
			((symbol get_column) value_alias value_tbl_ic value_col value_col_ic)) (begin
			(define entry (probe_stage_entry_for_alias_using_index index default_alias count_alias count_tbl_ic))
			(if (or (nil? entry)
				(or (not (equal?? count_alias value_alias))
					(or (not (scalar_cardinality_failure_expr? message))
						(not (equal? count_col (aggregate_col_name aggregate_count_descriptor))))))
				expr
				(begin
					(define stage (nth entry 0))
					(if (and (scalar_cardinality_probe_supported? stage)
						(not (nil? (scalar_first_probe_aggregate stage value_col))))
						(scalar_cardinality_probe_expr stage value_col)
						expr))))
		((symbol if) ((symbol list?) ((symbol get_column) alias alias_ic column column_ic))
			_count _fallback) (begin
			(define entry (probe_stage_entry_for_alias_using_index index default_alias alias alias_ic))
			(define stage (if (nil? entry) nil (nth entry 0)))
			(define parts (if (nil? stage) nil (canonical_count_distinct_read_parts stage expr)))
			(if (nil? parts)
				(cons (car expr) (map (cdr expr) (lambda (item)
					(rewrite_scalar_first_probe_expr_using_index stages index default_alias item))))
				(list (list 'lambda (list '__distinct_value)
					(distinct_set_cardinality_expr '__distinct_value))
					(rewrite_scalar_first_probe_expr_using_index stages index default_alias (car parts)))))
		((symbol get_column) tblvar tbl_ignorecase col _col_ignorecase) (begin
			(define entry (probe_stage_entry_for_alias_using_index index default_alias tblvar tbl_ignorecase))
			(if (nil? entry)
				expr
				(begin
					(define stage (nth entry 0))
					(define dependencies (nth entry 1))
					(define invariant_binding (query_invariant_probe_binding_for_col stage col))
					(if (not (nil? invariant_binding))
						invariant_binding
						(if (scalar_aggregate_probe_supported? stage)
							(coalesceNil
								(scalar_first_stage_key_lookup_expr stage col)
								(scalar_aggregate_probe_expr stage col))
							(coalesceNil
								(scalar_first_stage_key_lookup_expr stage col)
								(scalar_first_probe_expr stage col dependencies)))))))
		((quote get_column) tblvar tbl_ignorecase col col_ignorecase)
		(rewrite_scalar_first_probe_expr_using_index stages index default_alias
			(list (quote get_column) tblvar tbl_ignorecase col col_ignorecase))
		(cons head tail) (cons head (map tail (lambda (item)
			(rewrite_scalar_first_probe_expr_using_index stages index default_alias item))))
		_ expr)))

(define rewrite_scalar_first_probe_fields_using_index (lambda (stages index default_alias fields)
	(map_assoc (coalesceNil fields '()) (lambda (_title expr)
		(rewrite_scalar_first_probe_expr_using_index stages index default_alias expr)))))

(define rewrite_scalar_first_probe_order_using_index (lambda (stages index default_alias order_items)
	(map (coalesceNil order_items '()) (lambda (item)
		(match item
			'(expr dir) (list (rewrite_scalar_first_probe_expr_using_index stages index default_alias expr) dir)
			_ item)))))

(define rewrite_scalar_first_probe_aggregate_using_index (lambda (stages index default_alias ag)
	(match ag
		'(((symbol scalar_order_value) value_expr order_exprs dirs offset_value) reduce neutral)
		(list
			(list (quote scalar_order_value)
				(rewrite_scalar_first_probe_expr_using_index stages index default_alias value_expr)
				(map order_exprs (lambda (expr) (rewrite_scalar_first_probe_expr_using_index stages index default_alias expr)))
				dirs
				offset_value)
			reduce
			neutral)
		'(((quote scalar_order_value) value_expr order_exprs dirs offset_value) reduce neutral)
		(rewrite_scalar_first_probe_aggregate_using_index stages index default_alias (list
			(list (quote scalar_order_value) value_expr order_exprs dirs offset_value)
			reduce
			neutral))
		'(((symbol scalar_order_value) value_expr order_expr dir) reduce neutral)
		(list
			(list (quote scalar_order_value)
				(rewrite_scalar_first_probe_expr_using_index stages index default_alias value_expr)
				(list (rewrite_scalar_first_probe_expr_using_index stages index default_alias order_expr))
				(list dir)
				0)
			reduce
			neutral)
		'(((quote scalar_order_value) value_expr order_expr dir) reduce neutral)
		(rewrite_scalar_first_probe_aggregate_using_index stages index default_alias (list
			(list (quote scalar_order_value) value_expr order_expr dir)
			reduce
			neutral))
		'(expr reduce neutral)
		(list (rewrite_scalar_first_probe_expr_using_index stages index default_alias expr) reduce neutral)
		'(expr reduce neutral finalize)
		(list (rewrite_scalar_first_probe_expr_using_index stages index default_alias expr) reduce neutral finalize)
		_ ag)))

(define rewrite_scalar_first_probe_aggregates_using_index (lambda (stages index default_alias ags)
	(map (coalesceNil ags '()) (lambda (ag)
		(rewrite_scalar_first_probe_aggregate_using_index stages index default_alias ag)))))

(define rewrite_scalar_first_probe_sources_using_index (lambda (stages sources index default_alias)
	(map (coalesceNil sources '()) (lambda (src)
		(list
			(source_alias src)
			(source_schema src)
			(source_relation src)
			(source_outer? src)
			(rewrite_scalar_first_probe_expr_using_index stages index default_alias (source_join_expr src)) (source_declarations src))))))

(define stage_lookup_expr_resolves_in_sources? (lambda (sources default_alias expr)
	(match expr
		((symbol get_column) tblvar tbl_ignorecase _col _col_ignorecase)
		(not (nil? (source_for_alias sources default_alias tblvar tbl_ignorecase)))
		((quote get_column) tblvar tbl_ignorecase _col _col_ignorecase)
		(not (nil? (source_for_alias sources default_alias tblvar tbl_ignorecase)))
		(cons _head tail) (reduce tail (lambda (ok item)
			(and ok (stage_lookup_expr_resolves_in_sources? sources default_alias item)))
			true)
		_ true)))

(define stage_lookup_keys_resolve_in_sources? (lambda (stage sources default_alias)
	(reduce (qassoc_get (gs_facts stage) (quote lookup-keys) '()) (lambda (ok key)
		(and ok (stage_lookup_expr_resolves_in_sources? sources default_alias key)))
		true)))

(define range_stage_inputs_resolve_in_sources? (lambda (stage sources default_alias)
	(begin
		(define boundary_exprs (merge (map (range_stage_domains stage) (lambda (domain)
			(merge (list
				(if (range_domain_unbounded_from? domain) '() (list (range_domain_from domain)))
				(if (range_domain_unbounded_to? domain) '() (list (range_domain_to domain)))))))))
		(reduce (merge (list (range_stage_lookup_keys stage) boundary_exprs)) (lambda (ok expr)
			(and ok (stage_lookup_expr_resolves_in_sources? sources default_alias expr))) true))))

(define probe_context_row_count (lambda (sources)
	(planner_add_estimates (map (coalesceNil sources '()) planner_source_row_count))))

(define probe_context_small_enough? (lambda (sources)
	(begin
		(define rows (probe_context_row_count sources))
		(or (nil? rows) (< rows 1000)))))

(define probe_limit_work_rows (lambda (limit_value planning_session)
	(begin
		(define planning_limit (planner_literal_value limit_value planning_session))
		(if (and (number? planning_limit) (> planning_limit 0))
			planning_limit
			nil))))

(define probe_limit_bounded? (lambda (limit_value planning_session)
	(not (nil? (probe_limit_work_rows limit_value planning_session)))))

/* BEGIN GENERATED COST CONSTANTS. DO NEVER MANUALLY EDIT THIS SECTION. RUN make costgen TO UPDATE.
Calibrated by tools/costgen from tests/**/*.yaml workloads tagged with
metadata.physical_calibration. Each observation is an executed, forced
EXPLAIN PHYSICAL CALIBRATE alternative with result and operator validation. */
(define planner_scalar_presence_probe_row_ns 48685)
(define planner_direct_presence_probe_cost (lambda (probe_rows)
	(planner_cost 0 0 (* probe_rows planner_scalar_presence_probe_row_ns) 0 0 0 0 0 probe_rows 0.75)))

(define planner_membership_direct_probe_row_ns 28965)
(define planner_membership_direct_probe_cost (lambda (probe_rows)
	(planner_cost 0 0 (* probe_rows planner_membership_direct_probe_row_ns) 0 0 0 0 0 probe_rows 0.75)))

(define planner_membership_downstream_probe_row_ns 1372917)
(define planner_membership_downstream_probe_cost (lambda (probe_rows)
	(planner_cost 0 0 (* probe_rows planner_membership_downstream_probe_row_ns) 0 0 0 0 0 probe_rows 0.75)))

(define planner_presence_carrier_cost (lambda (domain_rows probe_rows)
	(planner_cost 1421611 (* probe_rows 136938) 0 0 0 0
		(* domain_rows 8) 0 domain_rows 0.65)))

(define planner_recset_carrier_cost (lambda (domain_rows carrier_rows)
	(planner_cost 365607 0 0 0 0 (* carrier_rows 17681)
		(* carrier_rows 1) 0 carrier_rows 0.6)))

(define planner_membership_scan_invocation_ns 122080)
(define planner_membership_scan_row_ns 1)
(define planner_membership_filter_column_row_ns 1)
(define planner_membership_map_column_row_ns 32)
(define planner_membership_expression_operation_row_ns 220)
(define planner_membership_broad_text_match_row_ns 1)
(define planner_membership_broad_text_match_byte_ns 3)
(define planner_membership_recset_startup_ns 10000)
(define planner_membership_recset_build_row_ns 1)
(define planner_membership_recset_probe_row_ns 1)
(define planner_membership_recset_aggregate_row_ns 129)
(define planner_membership_group_cache_startup_ns 4924972)
(define planner_membership_group_cache_build_row_ns 1)
(define planner_membership_group_cache_probe_row_ns 1)
(define planner_membership_ordered_driver_input_row_ns 1)
(define planner_membership_ordered_scan_invocation_ns 3027639)
(define planner_membership_ordered_recset_sort_unit_ns 1)
(define planner_group_relation_startup_ns 1)
(define planner_group_relation_build_row_ns 39881)
(define planner_group_relation_probe_ns 215160)
(define planner_scan_join_order_startup_ns 296538)
(define planner_scan_join_order_build_row_ns 24)
(define planner_scan_join_order_probe_row_ns 1)
(define planner_recmap_startup_ns 17268)
(define planner_recmap_work_row_ns 215)
(define planner_nested_scalar_recmap_cost (lambda (startups work_rows)
	(planner_cost (* startups planner_recmap_startup_ns) 0 0 0 0
		(* work_rows planner_recmap_work_row_ns) 0 0 work_rows 0.65)))
/* END GENERATED COST CONSTANTS */

/* scan_join_order reuses the calibrated scan/filter/map work units. The
structural formula belongs to the lowerer; tools/costgen owns every numeric
coefficient used here. */
(define planner_scan_join_order_cost (lambda (input_rows probe_rows joined_rows table_count output_rows map_width)
	(planner_cost
		(+ planner_scan_join_order_startup_ns
			(* table_count planner_membership_scan_invocation_ns))
		(* input_rows (+ planner_membership_scan_row_ns
			planner_scan_join_order_build_row_ns))
		(+ (* probe_rows planner_scan_join_order_probe_row_ns)
			(* joined_rows planner_membership_expression_operation_row_ns))
		0 0
		(* output_rows map_width planner_membership_map_column_row_ns)
		(* joined_rows (+ 8 (* map_width 8)))
		0 output_rows 0.65)))

/* Directional ORDER/LIMIT planning compares equal operator families, so fixed
startup cancels out. The driver can brake after enough local matches while
every inner input must be prepared completely. Keep this property score out of
the absolute scan_join_order-versus-legacy calibration. */
(define planner_ordered_driver_rows_visited (lambda (input_rows filtered_rows target)
	(if (or (not (number? input_rows)) (not (number? filtered_rows)))
		input_rows
		(if (<= filtered_rows 0)
			input_rows
			(min input_rows (max target (* target (/ input_rows filtered_rows))))))))

(define planner_scan_join_order_orientation_cost (lambda (driver_rows inner_rows table_count target)
	(planner_scan_join_order_cost (+ driver_rows inner_rows)
		target target table_count target 0)))

/* The batched probe variant visits only the ordered driver window and probes
each later equality input with those query-local keys. Reuse the calibrated
scan_join_order work units so this alternative introduces no hand-tuned
threshold outside Costgen's model. */
(define planner_growing_batch_invocations_from (lambda (rows batch invocations)
	(if (<= rows 0)
		invocations
		(planner_growing_batch_invocations_from
			(- rows batch) (* batch 2) (+ invocations 1)))))

(define planner_scan_join_order_batched_probe_cost (lambda (driver_rows table_count target map_width)
	(begin
		(define batch_invocations (planner_growing_batch_invocations_from
			driver_rows (max 1 target) 0))
		(planner_cost_add
			(planner_scan_join_order_cost driver_rows
				(* driver_rows (- table_count 1)) target table_count target map_width)
			(planner_cost (* (max 0 (- batch_invocations 1)) table_count
				planner_membership_scan_invocation_ns)
				0 0 0 0 0 0 0 target 0.65)
			target 0.65))))

/* Reorder only a closed, side-effect-free scalar subset. Probe markers,
user functions, CASE and other evaluation boundaries retain their order. */
(define physical_reorderable_filter? (lambda (expr)
	(match expr
		((symbol get_column) _alias _ci _column _column_ci) true
		((symbol session) key) (string? key)
		(cons head tail) (and
			(contains? '("and" "or" "equal??" "equal?" "<" ">" "<=" ">=" "strlike" "strlike_cs" "nil?") (string head))
			(reduce tail (lambda (valid item) (and valid (physical_reorderable_filter? item))) true))
		_ (or (nil? expr) (or (number? expr) (or (string? expr) (or (equal? expr true) (equal? expr false))))))))

/* For short-circuit AND, sorting by cost / rejection probability minimizes
expected work under the same independent-selectivity assumption as join
costing. Unknown selectivity uses the same neutral prior for every term.
Costs reuse costgen's scalar-operation and decoded-text-byte coefficients.
Only callback evaluation order changes; access candidates and logical IR
remain the inputs already chosen by the planner. */
(define physical_filter_order_score (lambda (src term planning_session)
	(begin
		(define work (physical_expression_work_profile src term planning_session))
		(define cost (+
			(* (qassoc_get work (quote operations) 0) planner_membership_expression_operation_row_ns)
			(* (qassoc_get work (quote broad_text_matches) 0) planner_membership_broad_text_match_row_ns)
			(* (qassoc_get work (quote broad_text_average_bytes) 0) planner_membership_broad_text_match_byte_ns)))
		(define selectivity (planner_estimate_planning_value
			(join_optimizer_expr_prior_estimate (list src) (source_alias src) term planning_session) 0.5))
		(/ cost (max 0.000001 (- 1 selectivity))))))

(define physical_order_filter_terms (lambda (src condition planning_session)
	(begin
		(define terms (split_and_terms condition))
		(if (or (< (count terms) 2) (not (physical_reorderable_filter? condition)))
			condition
			(begin
				(define scored (map (produceN (count terms)) (lambda (i)
					(list (nth terms i) (physical_filter_order_score src (nth terms i) planning_session) i))))
				(combine_where_terms (map
					(sort scored (lambda (a b) (if (equal? (cadr a) (cadr b))
						(< (nth a 2) (nth b 2)) (< (cadr a) (cadr b))))) car) true))))))

/* Use the same one-cold-plus-one-reuse prior as persistent point caches when
an invocation exposes only one coordinate per fixed group. Larger known domains
provide their own reuse estimate. The affected-row estimate is an explicitly low-confidence uniform-domain prior;
dense actual corrections rebuild the base instead. Coefficients are shared
with existing bulk ordered lookup and scan costs. */
(define contribution_snapshot_costs (lambda (rows history points width covers)
	(begin
		(define affected (min rows (/ history (max 1 points))))
		(define direct (* points rows width 14000))
		(define prepared (+ (* covers 2 planner_recmap_startup_ns)
			(* rows (+ 16000 (* width 500))) (* history 1000)))
		(define corrected (* (max 0 (- points 1))
			(+ (* covers planner_membership_scan_invocation_ns)
				(* affected (+ 16000 (* width 500))) (* history planner_membership_scan_row_ns))))
		(list (planner_cost 0 direct 0 0 0 0 0 0 (* points rows) 0.5)
			(planner_cost prepared corrected 0 0 0 0 (* rows 128) 0 rows 0.35) affected))))

/* Correction work is capped by the full producer at execution time. Compare
complete workload costs directly: the generic confidence surcharge would price
an unbounded correction a second time and suppress the bounded alternative. */
(define contribution_snapshot_runtime_wins? (lambda (driver covers points width)
	(begin
		(define rows (scan_estimate driver))
		(define history (reduce covers (lambda (total source) (+ total (scan_estimate source))) 0))
		(define costs (contribution_snapshot_costs rows history points width (count covers)))
		(and (> points 1) (> rows 0) (<= (* rows 2) contribution_snapshot_key_budget) (planner_cost_better? (cadr costs) (car costs))))))

(define contribution_snapshot_selected? (lambda (all_stages stage)
	(and (stage_result_reusable? stage)
		(begin
			(define proof (qassoc_get (gs_facts stage) (quote contribution-domain) nil))
			(define context (qassoc_get (gs_facts stage) (quote contribution_context_sources) '()))
			(define axis_source (source_for_alias context nil (contribution_axis_alias (nth proof 2)) false))
			/* Correlated fixed keys from the same relation can have one point per
			group. Without distinct statistics there is no assured reuse estimate. */
			(define varying_fixed (reduce (nth proof 4) (lambda (found expr)
				(or found (match expr ((symbol get_column) alias _ci _col _cci)
					(equal? alias (contribution_axis_alias (nth proof 2))) _ false))) false))
			(define points (max 2 (if (or (nil? axis_source) varying_fixed) 1
				(coalesceNil (planner_source_row_count axis_source) 1))))
			(define rows (planner_source_row_count (car proof)))
			(define history (reduce (nth proof 3) (lambda (total cover)
				(+ total (coalesceNil (planner_source_row_count (car cover)) 0))) 0))
			/* Separate payload probes can share a logical selection stage. Count
			the payloads evaluated by direct lowering, not only fused stage nodes. */
			(define width (max 1 (reduce (nth proof 6) (lambda (total entry)
				(+ total (count (gs_aggregates (stage_by_id all_stages (car entry)))))) 0)))
			(define costs (contribution_snapshot_costs (coalesceNil rows 0) history points width (count (nth proof 3))))
			(define planning_session (qassoc_get (gs_facts stage) (quote physical_planning_session) nil))
			(define wins (and (> points 1) (number? rows) (> rows 0)
				(<= (* rows 2) contribution_snapshot_key_budget)
				(planner_cost_better? (cadr costs) (car costs))))
			(define runtime_points (if (and (not (nil? axis_source)) (not varying_fixed) (source_is_base_table? axis_source))
				(list (quote max) 2 (list (quote scan_estimate) (source_table_expr axis_source))) points))
			(define normal (if (planner_guarded_choice wins
				(list (quote contribution_snapshot_runtime_wins?) (source_table_expr (car proof))
					(cons (quote list) (map (nth proof 3) (lambda (cover) (source_table_expr (car cover)))))
					runtime_points width) planning_session "cost") "domain_snapshot" "direct_aggregate"))
			(define decision_id (concat "contribution_domain:" (gs_id stage)))
			(define chosen (if (query_result_reusable_using_stages? all_stages stage)
				(planner_physical_choice decision_id normal
					'("direct_aggregate" "domain_snapshot") planning_session) "direct_aggregate"))
			(planner_record_physical_decision (list
				(list "decision_id" decision_id) (list "decision" "contribution_domain")
				(list "chosen" chosen) (list "normally_chosen" normal)
				(list "reason" "estimated_complete_workload")
				(list "inputs" (list (list "driver_rows" rows) (list "cover_rows" history)
					(list "points_per_fixed_group" points) (list "scalar_dependencies" width)
					(list "reuse_estimate" "known_domain_or_one_cold_plus_one_reuse_prior")
					(list "affected_rows_per_transition" (nth costs 2))
					(list "affected_estimate" "uniform_domain_prior")))
				(list "alternatives" (list
					(list (list "plan" "direct_aggregate") (list "cost" (planner_cost_explain (car costs))))
					(list (list "plan" "domain_snapshot") (list "cost" (planner_cost_explain (cadr costs))))))) planning_session)
			(equal? chosen "domain_snapshot")))))

/* Query-local retractable SUM state. Integral floats and integers have exact
addition/subtraction while the absolute-value budget stays below 2^52. Other
payloads retain the ordinary SQL reducer, including its rounding semantics. */
(define contribution_magnitude (lambda (value)
	(max (coalesceNil value 0) (- 0 (coalesceNil value 0)))))
(define contribution_integral? (lambda (value)
	(or (nil? value) (and (number? value)
		(<= (contribution_magnitude value) 4503599627370496)
		(equal? value (floor value))))))
/* Bound logical-key state per admitted snapshot. The legacy query-local
builder charges its whole query; shared bases and overlays are separately
accounted and evicted through CacheManager-backed cachemaps. */
(define contribution_snapshot_key_budget 262144)
/* Ordered-cut witnesses are small normalization metadata. Storage memoizes
these scalar results on the logical source; rebuilding its shards preserves
that memo, while source writes refresh it. No validity token reaches Scheme. */
(define group_cut_value (lambda (name point_values tx sources producer)
	(with_cache_sources tx (sources)
		(lambda () (prepare_cache (car (sources))
			(concat name ":" (serialize (point_values))) (sources) '()
			(lambda (previous) (producer))))
		producer)))

(define group_cache_retain_value (lambda (cache payload coordinates tx sources value)
	(!begin
		(tx_check tx)
		(group_cache_ensure_cells cache payload tx sources)
		(group_cache_write_cell cache coordinates payload (list value) tx)
		true)))

(define group_cache_value (lambda (cache payload point_values tx sources producer)
	(with_cache_sources tx (sources)
		(lambda () (group_cache_value_admitted cache payload point_values tx sources producer)) producer)))

/* Admission and publication share source read locks. A transaction-local view
uses the direct producer and never seeds a shared cell. */
(define group_cache_point (lambda (cache payload threshold point_values tx sources producer)
	(!begin
		(define producers (group_cache_producer_pair producer))
		(if (nil? producers)
			(with_cache_sources tx (sources)
				(lambda () (!begin
					(define coordinates (point_values))
					(group_cache_execute cache threshold tx producer
						(lambda () (group_cache_value cache payload point_values tx sources producer))
						(lambda (value) (group_cache_retain_value cache payload coordinates tx (sources) value))))) producer)
			(!begin
				(define admitted_producer (make_group_cache_producers (car producers) (cadr producers)))
				(with_cache_sources tx (sources)
					(lambda () (!begin
						(define coordinates (point_values))
						(group_cache_execute cache threshold tx admitted_producer
							(lambda () (group_cache_value_admitted cache payload point_values tx sources (cadr producers)))
							(lambda (value) (group_cache_retain_value cache payload coordinates tx (sources) value))))) (car producers)))))))

/* Snapshot payloads are ordinary aggregate columns of a group-cache cell.
A base is addressed by a logical coordinate in the same relation. Neither a
query closure nor a physical row identity can survive in the stored payload. */
(define snapshot_group_total (lambda (state)
	(if (equal? (cadr state) 0) nil (car state))))

(define snapshot_group_reduce_values (lambda (values)
	(reduce_assoc values (lambda (state key value)
		(list (+ (car state) (coalesceNil value 0))
			(+ (cadr state) (if (nil? value) 0 1))
			(+ (nth state 2) (contribution_magnitude value)))) '(0 0 0))))

(define snapshot_group_valid_values? (lambda (values)
	(reduce_assoc values (lambda (valid key value)
		(and valid (contribution_integral? value))) true)))

(define group_cache_snapshot_neighbor (lambda (cache fixed payload tx coordinate before)
	(begin
		(define names (filter (group_cache_dimension_names cache)
			(lambda (name) (not (equal? name "snapshot_0")))))
		(define slot (count names))
		(define access (cons (compiled_scan_access_header (+ slot 1) "" 0 -1)
			(merge (list (cdr (group_cache_cell_access names))
				(list (scan_boundary "range" "snapshot_0" (if before -1 slot) (if before slot -1) true true "bin" false))))))
		(scan_order tx (table (group_cache_schema cache) false (group_cache_relation cache) false tx)
			access (merge (list fixed (list coordinate)))
			(list payload) (lambda (state) (not (nil? state)))
			'("snapshot_0") (list (collate "bin" before)) 0 0 1
			(list "snapshot_0" payload) (lambda (_ axis state) (list axis state)) nil false))))

/* The nearest valid coordinate on each side bounds all farther covers.
Choose between those two using actual affected-key work, not distance. */
(define snapshot_group_anchor_for_work (lambda (cache fixed payload tx coordinate changed)
	(begin
		(define neighbors (map '(true false) (lambda (before)
			(begin
				(define row (group_cache_snapshot_neighbor cache fixed payload tx coordinate before))
				(if (nil? row) nil
					(begin
						(define candidate (car row))
						(define anchor (cadr row))
						(define base_state (if (equal? candidate (car anchor)) anchor
							(group_cache_read_cell cache (merge (list fixed (list (car anchor)))) payload tx)))
						(define base (if (nil? base_state) nil (nth base_state 4)))
						(if (nil? base) nil (list candidate anchor base))))))))
		(reduce neighbors (lambda (best neighbor)
			(if (nil? neighbor) best
				(begin
					(define keys (changed (min coordinate (car neighbor)) (max coordinate (car neighbor))))
					(if (and (not (nil? best))
						(or (< (count (nth best 3)) (count keys))
							(and (equal? (count (nth best 3)) (count keys))
								(<= (count (cadr (cadr best))) (count (cadr (cadr neighbor))))))) best
						(merge (list neighbor (list keys))))))) nil))))

(define snapshot_group_value (lambda (anchor base key)
	(if (has_assoc? (cadr anchor) key) (get_assoc (cadr anchor) key) (get_assoc base key))))

(define snapshot_group_publish (lambda (cache fixed payload tx axis values state population nearest candidates)
	(!begin
		(define base_axis (if (nil? nearest) axis (car (cadr nearest))))
		(define overlay (if (nil? nearest) '()
			(merge_assoc (cadr (cadr nearest))
				(reduce candidates (lambda (updates key)
					(set_assoc updates key (get_assoc values key))) '())
				(lambda (old new) new))))
		/* Keep the last actual transition as well as the base. Repeated queries
		at a transition and its following plateau then remain exact hits. Older
		five-field payloads have no plateau witness: treat their own coordinate
		as a transition, preserving upgrade compatibility without rebuilding. */
		(define transition (if (or (nil? nearest) (not (empty_list? candidates))) axis
			(coalesceNil (nth (cadr nearest) 5) (car nearest))))
		(group_cache_write_cell cache (merge (list fixed (list axis))) payload
			(list base_axis overlay state population (if (nil? nearest) values nil) transition
				(tx_connection_id tx) (tx_query tx)) tx)
		/* A moving cursor in an unchanged plateau adds no contribution coverage.
		Discard its predecessor, keeping the transition and base anchor. All
		overlays reference the base directly, never a discarded cursor. The native
		operation preserves other payloads sharing the old coordinate. */
		(if (and (not (nil? nearest)) (empty_list? candidates)
			(not (equal? (car nearest) base_axis)) (not (equal? (car nearest) axis))
			(not (equal? (car nearest) transition))
			/* Preserve the complete working set of one SQL request. A board may
			read many coordinates and reuse them all on its next execution. These
			are scalar request-observation markers, never cache identity/validity
			tokens; no transaction or session object is retained in the payload. */
			(or (nil? tx) (not (and
				(equal? (nth (cadr nearest) 6) (tx_connection_id tx))
				(equal? (nth (cadr nearest) 7) (tx_query tx))))))
			(discard_cache_value tx (table (group_cache_schema cache) false (group_cache_relation cache) false tx)
				(group_cache_dimension_names cache) (merge (list fixed (list (car nearest))))
				payload (cadr nearest)) true)
		true)))

/* A scalar point is never a base for incremental corrections. Use the
ordinary scalar payload in the same cell, separately invalidated by the
same sources. The snapshot neighbor scan reads only full states. */
(define snapshot_point_payload (lambda (payload) (concat payload "_point")))
(define snapshot_group_shareable? (lambda (tx axis population)
	(and (not (tx_requires_query_local_cache tx))
		(number? axis) (contribution_integral? axis)
		(number? population) (<= (* 2 population) contribution_snapshot_key_budget))))

(define snapshot_group_cache (lambda (cache payload fixed_values tx axis population sources full changed evaluate fallback)
	(with_cache_sources tx (sources) (lambda () (begin
		(tx_check tx)
		(define shareable (snapshot_group_shareable? tx axis population))
		(if (not shareable) (fallback)
			(begin
				(define fixed (fixed_values))
				(define lock (range_group_cache_mutex (concat (group_cache_schema cache) ":"
					(group_cache_relation cache) ":" (serialize fixed))))
				(lock (lambda () (begin
					(define coordinates (append fixed axis))
					(define hit (group_cache_read_cell cache coordinates payload tx))
					(define point (if (nil? hit)
						(group_cache_read_cell cache coordinates (snapshot_point_payload payload) tx) nil))
					(if (not (nil? hit)) (snapshot_group_total (nth hit 2))
						(not (nil? point)) (car point)
						(begin
							(group_cache_ensure_cells cache payload tx (sources))
							(define nearest (snapshot_group_anchor_for_work cache fixed payload tx axis changed))
							(define anchor (if (nil? nearest) nil (cadr nearest)))
							(define candidates (if (nil? nearest) '() (nth nearest 3)))
							(define rebuild (or (nil? anchor) (> (count candidates) (max 1 (/ population 2)))))
							(define values (if rebuild (full) (if (empty_list? candidates) '() (evaluate candidates))))
							(if (not (snapshot_group_valid_values? values)) (fallback)
								(begin
									(define state (if rebuild (snapshot_group_reduce_values values)
										(reduce candidates (lambda (state key)
											(begin
												(define before (snapshot_group_value anchor (nth nearest 2) key))
												(define after (get_assoc values key))
												(list (+ (car state) (- (coalesceNil after 0) (coalesceNil before 0)))
													(+ (cadr state) (- (if (nil? after) 0 1) (if (nil? before) 0 1)))
													(+ (nth state 2) (- (contribution_magnitude after) (contribution_magnitude before))))))
											(nth anchor 2))))
									(if (> (nth state 2) 4503599627370496) (fallback)
										(begin
											(tx_check tx)
											(snapshot_group_publish cache fixed payload tx axis values state population
												(if rebuild nil nearest) candidates)
											(snapshot_group_total state)))))))))))))) fallback)))

/* Range partition rows use the same relation, with an internal partition marker.
Actual aggregate rows carry an ordered coordinate. Refining a partition leaves
old snapshot cells intact; only the new disjoint children need new state. */
(define lower_snapshot_group_cells (lambda (stage cache payload fixed sources probe)
	(begin
		(define domains (snapshot_group_ranges stage))
		(if (empty_list? domains) probe
			(begin
				(define driver (car (qassoc_get (gs_facts stage) (quote contribution-domain) nil)))
				(define schema (group_cache_schema cache))
				(define name (group_cache_relation cache))
				(define key_names (group_key_cols (snapshot_group_fixed_inputs stage)))
				(define point_values (mapIndex key_names (lambda (i _) (list (quote nth) (quote __group_fixed) i))))
				(define partition_names (merge (list key_names '("snapshot_0"))))
				(define partition_values (merge (list point_values (list "__partition"))))
				(define boundary_names (range_cache_boundary_names domains))
				(define boundary_symbols (map boundary_names (lambda (name) (symbol (concat "__group_cell_" name)))))
				(define bounds (map domains (lambda (domain) (list
					(range_domain_from_kind domain)
					(if (range_domain_unbounded_from? domain) nil (lower_column_expr_for_alias driver (range_domain_from domain)))
					(range_domain_to_kind domain)
					(if (range_domain_unbounded_to? domain) nil (lower_column_expr_for_alias driver (range_domain_to domain)))))))
				(define contained (merge (mapIndex bounds (lambda (i bound)
					(list (range_cache_cut_leq_expr (nth bound 0) (nth bound 1)
						(nth boundary_symbols (* i 4)) (nth boundary_symbols (+ (* i 4) 1)))
						(range_cache_cut_leq_expr (nth boundary_symbols (+ (* i 4) 2)) (nth boundary_symbols (+ (* i 4) 3))
							(nth bound 2) (nth bound 3)))))))
				(define invalid (mapIndex domains (lambda (i domain)
					(begin
						(define bound (nth bounds i))
						(list (quote or)
							(if (range_domain_unbounded_from? domain) false (list (quote nil?) (nth bound 1)))
							(if (range_domain_unbounded_to? domain) false (list (quote nil?) (nth bound 3)))
							(list (quote not) (range_cache_cut_less_expr (nth bound 0) (nth bound 1) (nth bound 2) (nth bound 3))))))))
				(define read_cells (compile_scan_plan (quote scan) (physical_query_tx_symbol)
					(list (quote table) schema false name false (quote tx))
					(quoted_runtime_list (merge (list partition_names boundary_names)))
					(list (quote lambda) (merge (list (map partition_names symbol) boundary_symbols))
						(combine_where_terms (merge (list
							(range_cache_point_terms (map partition_names symbol) partition_values (quote equal?)) contained)) true))
					(quoted_runtime_list boundary_names)
					(list (quote lambda) (cons (quote __group_cells) boundary_symbols)
						(list (quote cons) (cons (quote list) boundary_symbols) (quote __group_cells)))
					(quoted_runtime_list '()) 'merge false))
				(define sum (list (quote reduce) (quote __group_cells)
					(list (quote lambda) '('__group_total '__group_cell)
						(list (quote sql_sum_reduce) (quote __group_total)
							(cons (list (quote lambda) boundary_symbols probe)
								(mapIndex boundary_symbols (lambda (i _) (list (quote nth) (quote __group_cell) i)))))) nil))
				(list (quote if) (cons (quote or) invalid) nil
					(list (quote !begin)
						(list (quote define) (quote __group_fixed) (list fixed))
						(list (quote define) (quote __group_sources) (list sources))
						(list (quote group_cache_ensure_cells) (list (quote quote) cache) payload (physical_query_tx_symbol) (quote __group_sources))
						(list (quote define) (quote __group_cells)
							(group_cache_prepare_ranges_expr schema name partition_names partition_values domains bounds (physical_query_tx_symbol) (quote equal?) read_cells nil (quoted_runtime_list '()) false))
						sum)))))))

(define lower_contribution_snapshot_probe (lambda (all_stages stage value_expr keys lookup_keys reduce_expr neutral_expr)
	(begin
		(define proof (qassoc_get (gs_facts stage) (quote contribution-domain) nil))
		(define driver (car proof))
		(define axis (lower_column_expr_for_alias driver (nth proof 2)))
		/* One logical group can expose several SUM payloads. Their old-value
		states must remain distinct even when their domains and sources match. */
		(define cache (group_stage_snapshot_cache stage))
		(define cache_name (group_cache_relation cache))
		(define fixed (list (quote lambda) '() (cons (quote list) (map (snapshot_group_fixed_inputs stage)
			(lambda (expr) (lower_group_cache_binding driver expr
				(qassoc_get (gs_facts stage) (quote snapshot-fixed-cuts) '())))))))
		(define covers (map (nth proof 3) (lambda (cover)
			(compile_scan_plan (quote scan) (physical_query_tx_symbol) (source_table_expr (car cover))
				(quoted_runtime_list (list (nth cover 2)))
				(list 'lambda (list 'value) (list 'and
					(list (if (equal? (nth cover 3) 'open_low) '> '>=) 'value '__contribution_lo)
					(list (if (equal? (nth cover 3) 'open_high) '< '<=) 'value '__contribution_hi)))
				(quoted_runtime_list (list (nth cover 1)))
				'('lambda '('acc 'key) '('set_assoc 'acc 'key true))
				'('list) '('lambda '('a 'b) '('merge_assoc 'a 'b '('lambda '('old 'new) true))) false))))
		(define changes (list (quote lambda) (list (quote __contribution_lo) (quote __contribution_hi))
			(list (quote extract_assoc)
				(reduce covers (lambda (acc cover) (list (quote merge_assoc) acc cover
					'('lambda '('old 'new) true))) '('list))
				'('lambda '('key 'present) 'key))))
		(define payload (group_cache_payload_name stage (list value_expr reduce_expr neutral_expr)))
		(define cell_stage (snapshot_group_cell_stage stage))
		(define cell_fixed (if (empty_list? (snapshot_group_ranges stage)) fixed
			(list (quote lambda) '() (list (quote merge) (list (quote list) (quote __group_fixed)
				(cons (quote list) (map (range_cache_boundary_names (snapshot_group_ranges stage))
					(lambda (name) (symbol (concat "__group_cell_" name))))))))))
		(define sources (list (quote lambda) '() (cons (quote list)
			(map (nth proof 5) (lambda (source) (source_table_expr source))))))
		/* The caller already bound the domain and froze the cache identities.
		Cell ranges add local predicates to that same input. Lower all three
		alternatives with the existing catalog and caller parameters. */
		/* The cell fallback and the admission fallback compile the same
		expression unless a range introduces additional cell boundaries.
		Share only the syntax. Both callbacks execute in their own scope. */
		(define direct (lambda (target)
			(lower_scalar_aggregate_query_probe_expr_using
				all_stages target value_expr keys lookup_keys reduce_expr neutral_expr (quote direct))))
		(define cell_forms (lower_scalar_aggregate_query_probe_expr_using
			all_stages cell_stage value_expr keys lookup_keys reduce_expr neutral_expr (quote direct_and_full)))
		/* With no extra range bindings the two fallback sites have the
		same lexical owner. Share the procedure, never a computed value. */
		(define shared (identical? cell_stage stage))
		(define fallback (list 'lambda '() (car cell_forms)))
		(define cell_direct (if shared '__snapshot_direct fallback))
		(define probe (list (quote snapshot_group_cache) (list (quote quote) cache)
			payload cell_fixed (physical_query_tx_symbol) axis
			(list (quote scan_estimate) (source_table_expr driver))
			sources
			(list (quote lambda) '() (cadr cell_forms))
			changes
			(list (quote lambda) (list (quote __contribution_keys)) (lower_scalar_aggregate_query_probe_expr_using
				all_stages cell_stage value_expr keys lookup_keys reduce_expr neutral_expr (quote delta)))
			cell_direct))
		/* Point probes over a finite parameter domain share one relation.
		Amortize its setup across this driver's estimated work only. Charge
		each snapshot its complete key/value state. Range cells can have
		different boundaries, so retain their independent setup estimate. */
		(define points (if (empty_list? (snapshot_group_ranges stage))
			(coalesceNil (qassoc_get (gs_facts stage) 'range-driver-work nil) 1) 1))
		(define execute (list (quote group_cache_execute) (list (quote quote) cache)
			(list (quote +) (if (> points 1) (/ planner_membership_group_cache_startup_ns points)
				planner_membership_group_cache_startup_ns)
				(list (quote *) (list (quote scan_estimate) (source_table_expr driver))
					(+ (* 2 planner_membership_map_column_row_ns) planner_membership_recset_aggregate_row_ns)))
			(physical_query_tx_symbol)
			(if shared cell_direct (list 'lambda '() (direct stage)))
			(list (quote lambda) '() (lower_snapshot_group_cells stage cache payload fixed sources probe))
			/* A range needs its disjoint cell boundaries before it has an
			address. Only a complete point can retain a direct scalar. */
			(if (empty_list? (snapshot_group_ranges stage))
				(list 'list (list 'quote 'snapshot-point) payload fixed axis
					(list 'scan_estimate (source_table_expr driver)) sources) nil)))
		(if shared
			(list (list 'lambda (list '__snapshot_direct) execute) fallback)
			execute))))

/* Fixed ordered bounds select the same kind of state projection as moving
bounds. Expose that access geometry to the common RecMap candidate builder. */
(define contribution_physical_catalog (lambda (stages parent)
	(begin
		(define proof (qassoc_get (gs_facts parent) (quote contribution-domain) nil))
		(if (nil? proof) stages
			(lowering_catalog_rebind stages (map (lowering_catalog_stages stages) (lambda (stage)
				(begin
					(define selection (if (group_stage? stage)
						(qassoc_get (nth proof 6) (gs_id stage) nil) nil))
					(if (or (nil? selection) (nil? (nth selection 3)) (not (empty_list? (range_stage_domains stage)))) stage
						(group_stage_with_facts stage
							(qassoc_set (qassoc_set (qassoc_set (gs_facts stage)
								(quote range-domains) (list (list (quote range-domain)
									(list (quote get_column) (source_alias (car selection)) false (nth selection 2) false)
									(quote range-unbounded-from) -1 (nth selection 3) 1)))
								(quote range-invariant-condition) true)
								(quote range-accessing-after-simple) '())))))))))))

(define contribution_bounded_recmap (lambda (candidate key candidates)
	(begin
		(define old (nth candidate 3))
		(define bounded (compile_scan_plan (quote scan_recmap)
			(nth old 1) (nth old 2) (quoted_runtime_list (list (if (nil? key) "$recset_contains" key)))
			(list (quote lambda) (list (quote __key))
				(if (nil? key) (list (quote __key) candidates)
					(list (quote sql_in) candidates (quote __key))))
			(nth old 7) (nth old 8) (nth old 9)))
		(list (car candidate) (cadr candidate) (nth candidate 2) bounded (quote delta)))))
