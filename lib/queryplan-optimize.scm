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

/* Reorder/optimise scaffold                                                  */

/* Join reordering can consume a logical hypergraph view of the query block. The
extractor deliberately does not rewrite sources or move predicates: WHERE and
ON terms remain owned by the query-block until physical lowering. */
(define join_hypergraph_alias_index (lambda (aliases)
	(reduce (mapIndex (coalesceNil aliases '()) (lambda (position alias)
		(list alias position))) (lambda (index entry)
			(set_assoc index (toLower (car entry)) entry)) '())))

(define join_hypergraph_expr_aliases_using (lambda (default_alias alias_index expr)
	(map (sort (filter
		(extract_assoc (query_expr_alias_set default_alias expr '()) (lambda (alias _present)
			(get_assoc alias_index (toLower alias) nil)))
		(lambda (entry) (not (nil? entry))))
		(lambda (left right) (< (cadr left) (cadr right)))) car)))

(define join_hypergraph_expr_aliases (lambda (default_alias aliases expr)
	(join_hypergraph_expr_aliases_using default_alias
		(join_hypergraph_alias_index aliases) expr)))

(define make_join_hypergraph_predicate (lambda (aliases origin owner predicate)
	(list
		(list (quote aliases) (coalesceNil aliases '()))
		(list (quote origin) origin)
		(list (quote owner) owner)
		(list (quote predicate) predicate))))

(define join_hypergraph_predicate_kind (lambda (entry)
	(match (count (qassoc_get entry (quote aliases) '()))
		0 (quote residual)
		1 (quote local)
		2 (quote edge)
		_ (quote hyperedge))))

(define join_hypergraph_where_predicates (lambda (block default_alias alias_index)
	(if (equal? (coalesceNil (qb_where block) true) true)
		'()
		(map (split_and_terms (qb_where block)) (lambda (predicate)
			(make_join_hypergraph_predicate
				(join_hypergraph_expr_aliases_using default_alias alias_index predicate)
				(quote where)
				nil
				predicate))))))

(define join_hypergraph_source_predicates (lambda (sources default_alias alias_index)
	(merge (map (coalesceNil sources '()) (lambda (src)
		(begin
			(define join_expr (coalesceNil (source_join_expr src) true))
			(if (equal? join_expr true)
				'()
				(map (split_and_terms join_expr) (lambda (predicate)
					(make_join_hypergraph_predicate
						(merge_unique (list
							(join_hypergraph_expr_aliases_using default_alias alias_index predicate)
							(list (source_alias src))))
						(if (source_outer? src) (quote outer-on) (quote inner-on))
						(source_alias src)
						predicate))))))))))

(define join_hypergraph_node_kind (lambda (src)
	(if (stage_output_relation? (source_relation src))
		(quote stage-output)
		(if (query_block? (source_relation src))
			(quote derived)
			(quote base)))))

(define join_hypergraph_nodes (lambda (sources)
	(mapIndex (coalesceNil sources '()) (lambda (position src)
		(list
			(list (quote alias) (source_alias src))
			(list (quote position) position)
			(list (quote kind) (join_hypergraph_node_kind src))
			(list (quote outer_join) (source_outer? src)))))))

(define join_hypergraph_outer_barriers_acc (lambda (stages relation_units all_sources sources preceding_aliases default_alias alias_index)
	(match (coalesceNil sources '())
		(cons src rest) (begin
			(define alias (source_alias src))
			(define next_preceding (cons alias preceding_aliases))
			(define remaining (join_hypergraph_outer_barriers_acc
				stages relation_units all_sources rest next_preceding default_alias alias_index))
			(if (source_outer? src)
				(cons
					(list
						(list (quote kind) (quote left-outer))
						(list (quote owner) alias)
						(list (quote preserved)
							(join_optimizer_source_requirements
								stages relation_units all_sources default_alias alias_index src))
						(list (quote references)
							(join_hypergraph_expr_aliases_using default_alias alias_index
								(coalesceNil (source_join_expr src) true)))
						(list (quote predicate) (source_join_expr src)))
					remaining)
				remaining))
		_ '())))

(define join_hypergraph_predicates_of_kind (lambda (predicates kind)
	(filter predicates (lambda (entry)
		(equal? (join_hypergraph_predicate_kind entry) kind)))))

(define extract_join_hypergraph (lambda (block)
	(begin
		(define sources (qb_sources block))
		(define aliases (source_aliases sources))
		(define alias_index (join_hypergraph_alias_index aliases))
		(define default_alias (if (empty_list? aliases) nil (car aliases)))
		(define predicates (merge (list
			(join_hypergraph_where_predicates block default_alias alias_index)
			(join_hypergraph_source_predicates sources default_alias alias_index))))
		(list
			(list (quote nodes) (join_hypergraph_nodes sources))
			(list (quote locals) (join_hypergraph_predicates_of_kind predicates (quote local)))
			(list (quote edges) (join_hypergraph_predicates_of_kind predicates (quote edge)))
			(list (quote hyperedges) (join_hypergraph_predicates_of_kind predicates (quote hyperedge)))
			(list (quote residuals) (join_hypergraph_predicates_of_kind predicates (quote residual)))
			(list (quote barriers)
				(join_hypergraph_outer_barriers_acc
					(qb_stages block)
					(qassoc_get (qb_facts block) (quote join_relation_units) '())
					sources sources '() default_alias alias_index))))))

(define join_optimizer_source_stage (lambda (stages src)
	(coalesceNil
		(if (stage_output_relation? (source_relation src))
			(stage_for_output_relation stages (source_relation src)) nil)
		(stage_for_group_cache_source stages src))))

(define join_optimizer_at_most_one_unbound_stage? (lambda (stage)
	(and (group_stage? stage)
		(equal? (stage_result_max_rows_per_partition stage) 1)
		(begin
			(define partition_by (qassoc_get (gs_facts stage) (quote partition_by) '()))
			(or (empty_list? partition_by) (equal? partition_by '(1)))))))

(define join_optimizer_guaranteed_singleton_source? (lambda (stages src)
	(begin
		(define stage (join_optimizer_source_stage stages src))
		(and (join_optimizer_at_most_one_unbound_stage? stage)
			(equal? (qassoc_get (gs_facts stage) (quote preserve_empty_domain) false) true)
			(or (equal? (qassoc_get (gs_facts stage) (quote partition_by) '()) '(1))
				(not (stage_has_residual_outer_refs? stage)))))))

(define join_optimizer_inner_source? (lambda (stages src)
	(or (not (source_outer? src))
		(join_optimizer_guaranteed_singleton_source? stages src))))

(define join_optimizer_normalize_inner_joins (lambda (stages block)
	(begin
		(define inner_join_terms (merge (map (qb_sources block) (lambda (src)
			(if (and
				(join_optimizer_inner_source? stages src)
				(not (or (nil? (source_join_expr src)) (equal? (source_join_expr src) true))))
				(split_and_terms (source_join_expr src))
				'())))))
		(make_query_block
			(qb_schema block)
			(map (qb_sources block) (lambda (src)
				(if (join_optimizer_inner_source? stages src) (source_with_join_expr src nil) src)))
			(qb_fields block)
			(combine_where_terms (merge (list
				(split_and_terms (coalesceNil (qb_where block) true))
				inner_join_terms)) true)
			(qb_group block)
			(qb_having block)
			(qb_order block)
			(qb_limit block)
			(qb_offset block)
			(qb_hidden block)
			(qb_stages block)
			(qb_facts block)))))

(define join_optimizer_predicates (lambda (graph)
	(merge (list
		(qassoc_get graph (quote edges) '())
		(qassoc_get graph (quote hyperedges) '())))))

(define join_optimizer_costed_predicates (lambda (graph)
	(merge (list
		(qassoc_get graph (quote locals) '())
		(join_optimizer_predicates graph)))))

(define join_hypergraph_all_predicates (lambda (graph)
	(merge (list
		(qassoc_get graph (quote locals) '())
		(qassoc_get graph (quote edges) '())
		(qassoc_get graph (quote hyperedges) '())
		(qassoc_get graph (quote residuals) '())))))

(define join_hypergraph_predicate_with_provenance (lambda (entry provenance_predicates)
	(begin
		(define predicate (qassoc_get entry (quote predicate) true))
		(define aliases (qassoc_get entry (quote aliases) '()))
		(define provenance (find provenance_predicates (lambda (candidate)
			(and (equal? (qassoc_get candidate (quote predicate) true) predicate)
				(equal? (qassoc_get candidate (quote aliases) '()) aliases))) nil))
		(if (nil? provenance)
			entry
			(qassoc_set
				(qassoc_set entry (quote origin) (qassoc_get provenance (quote origin) nil))
				(quote owner) (qassoc_get provenance (quote owner) nil))))))

/* Reordering consumes the normalized predicate cloud, while predicate origin
and barrier ownership come from the pre-normalization query block. */
(define join_hypergraph_with_provenance (lambda (graph provenance_graph)
	(begin
		(define provenance_predicates (join_hypergraph_all_predicates provenance_graph))
		(reduce '(locals edges hyperedges residuals)
			(lambda (enriched key)
				(qassoc_set enriched key
					(map (qassoc_get graph key '()) (lambda (entry)
						(join_hypergraph_predicate_with_provenance entry provenance_predicates)))))
			graph))))

(define join_optimizer_local_predicates (lambda (graph alias)
	(filter (qassoc_get graph (quote locals) '()) (lambda (entry)
		(equal? (qassoc_get entry (quote aliases) '()) (list alias))))))

(define join_optimizer_column_ref (lambda (sources default_alias expr)
	(match expr
		((symbol get_column) tblvar tbl_ignorecase col col_ignorecase)
		(begin
			(define src (source_for_alias sources default_alias tblvar tbl_ignorecase))
			(if (nil? src) nil (list src (resolve_physical_column_name src col col_ignorecase))))
		((quote get_column) tblvar tbl_ignorecase col col_ignorecase)
		(join_optimizer_column_ref sources default_alias
			(list (symbol "get_column") tblvar tbl_ignorecase col col_ignorecase))
		_ nil)))

(define planner_estimate (lambda (value confidence source known)
	(list
		(list (quote value) value)
		(list (quote confidence) confidence)
		(list (quote source) source)
		(list (quote known) known))))

(define planner_estimate_planning_value (lambda (estimate fallback)
	(coalesceNil (qassoc_get estimate (quote value) nil) fallback)))

(define planner_unknown_selectivity_estimate (lambda ()
	(planner_estimate nil 0 (quote unknown) false)))

(define join_optimizer_column_selectivity_estimate (lambda (column_ref)
	(if (nil? column_ref)
		(planner_unknown_selectivity_estimate)
		(begin
			(define stats (planner_column_statistics (car column_ref) (cadr column_ref)))
			(define distinct (qassoc_get stats (quote distinct) nil))
			(if (or (nil? distinct) (<= distinct 0))
				(planner_unknown_selectivity_estimate)
				(planner_estimate (/ 1 (max 1 distinct))
					(qassoc_get stats (quote distinct_confidence) 0)
					(qassoc_get stats (quote distinct_source) (quote unknown)) true))))))

(define join_optimizer_equality_selectivity_estimate (lambda (sources default_alias left right)
	(begin
		(define left_ref (join_optimizer_column_ref sources default_alias left))
		(define right_ref (join_optimizer_column_ref sources default_alias right))
		(if (and (not (nil? left_ref)) (not (nil? right_ref)))
			(begin
				(define left_stats (planner_column_statistics (car left_ref) (cadr left_ref)))
				(define right_stats (planner_column_statistics (car right_ref) (cadr right_ref)))
				(define left_distinct (qassoc_get left_stats (quote distinct) nil))
				(define right_distinct (qassoc_get right_stats (quote distinct) nil))
				(if (or (nil? left_distinct) (nil? right_distinct))
					(planner_unknown_selectivity_estimate)
					(planner_estimate (/ 1 (max 1 (max left_distinct right_distinct)))
						(min (qassoc_get left_stats (quote distinct_confidence) 0)
							(qassoc_get right_stats (quote distinct_confidence) 0))
						(quote distinct_join) true)))
			(if (not (nil? left_ref))
				(join_optimizer_column_selectivity_estimate left_ref)
				(if (not (nil? right_ref))
					(join_optimizer_column_selectivity_estimate right_ref)
					(planner_unknown_selectivity_estimate)))))))

(define join_optimizer_expr_prior_estimate (lambda (sources default_alias expr planning_session)
	(match expr
		((symbol equal?) left right) (join_optimizer_equality_selectivity_estimate sources default_alias left right)
		((quote equal?) left right) (join_optimizer_expr_selectivity_estimate sources default_alias (list (symbol "equal?") left right) planning_session)
		((symbol equal??) left right) (join_optimizer_equality_selectivity_estimate sources default_alias left right)
		((quote equal??) left right) (join_optimizer_expr_selectivity_estimate sources default_alias (list (symbol "equal??") left right) planning_session)
		((symbol =) left right) (join_optimizer_equality_selectivity_estimate sources default_alias left right)
		((quote =) left right) (join_optimizer_expr_selectivity_estimate sources default_alias (list (symbol "=") left right) planning_session)
		((symbol <) _left _right) (planner_estimate nil 0 (quote range_unknown) false)
		((quote <) _left _right) (planner_estimate nil 0 (quote range_unknown) false)
		((symbol <=) _left _right) (planner_estimate nil 0 (quote range_unknown) false)
		((quote <=) _left _right) (planner_estimate nil 0 (quote range_unknown) false)
		((symbol >) _left _right) (planner_estimate nil 0 (quote range_unknown) false)
		((quote >) _left _right) (planner_estimate nil 0 (quote range_unknown) false)
		((symbol >=) _left _right) (planner_estimate nil 0 (quote range_unknown) false)
		((quote >=) _left _right) (planner_estimate nil 0 (quote range_unknown) false)
		((symbol strlike) _value pattern)
		(begin
			(define prior (text_pattern_selectivity_prior
				(planner_string_expr_value pattern)))
			(if (number? prior)
				(planner_estimate prior 0.25 (quote text_pattern_prior) true)
				(planner_unknown_selectivity_estimate)))
		((symbol strlike) _value pattern _collation _escape)
		(begin
			(define prior (text_pattern_selectivity_prior
				(planner_string_expr_value pattern)))
			(if (number? prior)
				(planner_estimate prior 0.25 (quote text_pattern_prior) true)
				(planner_unknown_selectivity_estimate)))
		((symbol strlike) _value pattern _collation)
		(begin
			(define prior (text_pattern_selectivity_prior
				(planner_string_expr_value pattern)))
			(if (number? prior)
				(planner_estimate prior 0.25 (quote text_pattern_prior) true)
				(planner_unknown_selectivity_estimate)))
		((quote strlike) value pattern)
		(join_optimizer_expr_selectivity_estimate sources default_alias
			(list (symbol "strlike") value pattern) planning_session)
		((quote strlike) value pattern collation)
		(join_optimizer_expr_selectivity_estimate sources default_alias
			(list (symbol "strlike") value pattern collation) planning_session)
		((quote strlike) value pattern collation escape)
		(join_optimizer_expr_selectivity_estimate sources default_alias
			(list (symbol "strlike") value pattern collation escape) planning_session)
		_ (planner_unknown_selectivity_estimate))))

/* Feedback keys describe the complete table-local logical predicate, before
physical residual pruning. Compiling its access metadata here only canonicalizes
bounded scalar metadata; this lookup never scans, loads columns or builds indexes. */
/* One compile owns source feedback consumption across its collector arms.
Only the small claim/publication prefix runs under this mutex; native reads
and any permitted first sample run outside it. No state survives compilation. */
(define make_planner_filter_observation_owner (lambda ()
	(list (make_structural_catalog 'ast) (make_structural_catalog 'ast) (mutex) (newsession))))

(define planner_filter_observation_check (lambda (planning_session)
	(begin
		(define owner (if (nil? planning_session) nil (planning_session "__memcp_queryplan_filter_observations")))
		(if (nil? owner) true
			(if ((nth owner 3) "invalid")
				(error "filter observation was reentered during compilation") true)))))

/* The guard always reconstructs this metadata read for the EXECUTING binding.
No compile-time table handle, tx, sampling callback or observation is emitted. */
(define planner_filter_feedback_read_expr (lambda (src columns callback)
	(begin
		(define access (eval (compile_scan_access columns callback true false)))
		(list 'scan_selectivity_estimate nil (source_native_table_expr src 'tx)
			(list 'quote (car access)) (cons 'list (cadr access))
			(list 'quote '()) (list 'lambda '() true) 0))))

(define planner_filter_feedback_projection (lambda (estimate)
	(list (qassoc_get estimate 'value nil)
		(qassoc_get estimate 'filter_input_selectivity nil)
		(qassoc_get estimate 'source nil))))

(define planner_record_filter_feedback_guard (lambda (src access callback planning_session)
	(begin
		(define planning_session (planner_effective_session planning_session))
		(if (or (nil? planning_session)
			(planner_symbolic_inputs? callback planning_session)
			(nil? (planning_session "__memcp_queryplan_guard_conditions"))) nil
			(begin
				/* The caller compiled this callback's unbound access for the
				observation key. Keep its slots tied to the executing session. */
				(if (or (empty_list? (car access))
					(not (list? (car (car access))))) nil
					(begin
						/* Guard precisely the metadata input, including an unknown result.
						A measurement of another bound predicate must not invalidate this
						plan. The equality is a conservative fallback where no cost crossover
						inequality has been derived; it is not permission to omit that input.
						Budget zero is essential: guards never sample or run a filter. */
						(define metadata_source (list (quote table) (source_schema src) false (source_relation src) false))
						(define read_expr (lambda (source)
							(list (quote scan_selectivity_estimate) nil source
								(list (quote quote) (car access)) (cons (quote list) (cadr access))
								(list (quote quote) '()) (list (quote lambda) '() true) 0)))
						/* Provenance matters too: a prior from other LIKE words may be
						resampled, whereas a same-predicate measurement need not be. Read
						the metadata once and retain both decision inputs. */
						(define value_expr (lambda (source)
							(list (list (quote lambda) (list (quote estimate))
								(list (quote list)
									(list (quote qassoc_get) (quote estimate) (list (quote quote) (quote value)) nil)
									(list (quote qassoc_get) (quote estimate) (list (quote quote) (quote filter_input_selectivity)) nil)
									(list (quote qassoc_get) (quote estimate) (list (quote quote) (quote source)) nil))) (read_expr source))))
						/* The cold read executes here, before the final plan binder. Keep
						its original absent context explicit; the retained runtime guard
						still binds its source under the executing query's original. */
						(define condition (list (quote equal?) (value_expr metadata_source) (list (quote quote)
							(eval (planner_bind_session_values
								(value_expr (scan_plan_source_with_tx metadata_source nil)) planning_session)))))
						(if (planning_session "__memcp_queryplan_diagnostic_statistics")
							((planning_session "__memcp_queryplan_diagnostic_guards")
								(string condition) condition) nil)
						(planner_record_guard_condition condition planning_session "cost"))))))))

/* Returns (sample-or-metadata-estimate metadata-estimate). A metadata-first
record retains its exact prior/NIL; later positive budgets cannot mutate a
sibling histogram after ANY record consumed this actual source's feedback.
Collector/profile identity and actual tx isolate estimates; the actual source
seal is shared by all arms to cover the one native feedback store. */
(define planner_filter_feedback_observation (lambda (src handle tx columns callback budget planning_session producer)
	(begin
		/* A caller-supplied producer can refine shared feedback. Only the
		native loaded-input reader can observe another predicate after sealing
		the source. Construct that call here, never trust a callback to opt in.
		The same key still reuses its first record, including metadata-only. */
		(define loaded (expression_equal? producer 'compile_loaded_input))
		(define read_estimate (if loaded
			(lambda (permitted) (begin
				(define filter_source (planner_bind_session_values callback planning_session))
				(define access (planner_static_scan_access_value (compile_scan_access columns filter_source)))
				(if (nil? access) nil
					(scan_selectivity_estimate tx handle (nth access 0) (nth access 1)
						columns (eval (optimize filter_source)) permitted 'compile_loaded_input))))
			producer))
		/* Managed records add their actual producer/metadata choice as slot2.
		Owner-absent and unsupported paths retain their original two slots. */
		(define owner (if (nil? planning_session) nil (planning_session "__memcp_queryplan_filter_observations")))
		(if (nil? owner)
			(begin (define estimate (read_estimate budget))
				(list estimate (if (equal? budget 0) estimate nil)))
			(begin
				(planner_filter_observation_check planning_session)
				(if (not (scan_plan_feedback_possible? columns callback "planner-session-values"))
					(list nil nil)
					(begin
						(define unbound (eval (compile_scan_access columns callback true false)))
						(define bound (eval (compile_scan_access columns
							(planner_bind_session_values callback planning_session) true)))
						/* Unsupported feedback syntax is unknown. Do not execute opaque
						callbacks merely to obtain a cost observation for this compile. */
						(define keyed (and (not (empty_list? (car bound)))
							(list? (car (car bound))) (> (count (car (car bound))) 1)
							(list? (nth (car (car bound)) 1))
							(equal? (count (nth (car (car bound)) 1)) 5)))
						(if (not keyed) (list nil nil)
							(begin
								(define records (car owner))
								(define sources (cadr owner))
								(define lock (nth owner 2))
								(define status (nth owner 3))
								(define key (list handle tx
									(planning_session "__memcp_queryplan_filter_observation_profile")
									(car unbound) (cadr unbound) (car bound) (cadr bound)))
								(define claim (lock (lambda ()
									(begin
										(define current (records key))
										(if current
											(if (or (expression_equal? (car current) 'ready) (expression_equal? (car current) 'failed)) (list false 0 current)
												(begin (status "invalid" true) (list false 0 nil)))
											(if (expression_equal? (sources handle) 'producing)
												(begin (status "invalid" true) (list false 0 nil))
												(begin
													(define permitted (if (or loaded (nil? (sources handle))) budget 0))
													(records key (list 'producing))
													(sources handle 'producing)
													(list true permitted nil))))))))
								(planner_filter_observation_check planning_session)
								(define record (if (not (car claim)) (nth claim 2)
									(begin
										(define sample (if (> (cadr claim) 0)
											(try (lambda () (read_estimate (cadr claim))) (lambda (_error) nil)) nil))
										(define metadata_result (try (lambda ()
											(list true (scan_selectivity_estimate nil handle (car bound) (cadr bound)
												'() (lambda () true) 0))) (lambda (_error) (list false nil))))
										(define metadata (cadr metadata_result))
										/* A failed metadata read is not an observed unknown/NIL.
										Keep the old non-fatal cost-estimate failure, with no fabricated guard. */
										(define use_metadata (or (<= (cadr claim) 0) (nil? sample)))
										(define result (list (if (car metadata_result) 'ready 'failed)
											(if (not (car metadata_result)) nil
												(if use_metadata metadata sample)) metadata
											(if (not (car metadata_result)) 'unproved
												(if use_metadata 'metadata 'producer))))
										(lock (lambda () (begin (records key result) (sources handle 'ready))))
										result)))
								/* Reused records still guard THIS callback's parameter syntax;
								v1 and v2 may have equal values now and differ next request. */
								(if (expression_equal? (car record) 'ready)
									(planner_record_filter_feedback_guard src unbound callback planning_session) nil)
								(list (nth record 1) (nth record 2) (nth record 3)))))))))))

(define planner_filter_feedback (lambda (sources default_alias expr planning_session)
	(begin
		(define aliases (join_hypergraph_expr_aliases default_alias (source_aliases sources) expr))
		(if (or (not (single_source? aliases)) (planner_symbolic_inputs? expr planning_session)) nil
			(begin
				(define src (join_optimizer_source_by_alias sources (car aliases)))
				(if (not (source_is_native_table? src)) nil
					(try (lambda () (begin
						(define cols (extract_columns_for_alias src expr))
						(define callback (list (quote lambda)
							(map cols (lambda (col) (symbol (concat (source_alias src) "." col))))
							(lower_column_expr_for_alias src expr)))
						(if (not (scan_plan_feedback_possible? cols callback "planner-session-values")) nil
							(begin
								(define handle (table (source_schema src) false (source_storage_relation src) false nil))
								/* Managed observations bind the metadata lookup themselves.
								Compile the standalone lookup only when its producer is called. */
								(nth (planner_filter_feedback_observation src handle nil cols callback 0 planning_session
									(lambda (_budget) (begin
										(define access (eval (compile_scan_access cols
											(planner_bind_session_values callback planning_session) true)))
										(scan_selectivity_estimate nil handle (nth access 0) (nth access 1) cols (eval callback) 0)))) 1)))))
						(lambda (_e) nil))))))))

(define join_optimizer_expr_selectivity_estimate (lambda (sources default_alias expr planning_session)
	(coalesceNil (planner_filter_feedback sources default_alias expr planning_session)
		(join_optimizer_expr_prior_estimate sources default_alias expr planning_session))))

(define join_optimizer_expr_selectivity (lambda (sources default_alias expr planning_session)
	(begin
		(define estimate (join_optimizer_expr_selectivity_estimate sources default_alias expr planning_session))
		(planner_estimate_planning_value estimate
			(if (equal? (qassoc_get estimate (quote source) nil) (quote range_unknown))
				0.3333333333333333 0.1)))))

(define join_optimizer_product (lambda (values)
	(reduce (coalesceNil values '()) (lambda (product value) (* product value)) 1)))

(define join_optimizer_source_rows_from_base (lambda (base_rows_value sources default_alias local_predicates src planning_session)
	(begin
		(define base_rows (coalesceNil base_rows_value 1000000))
		(define local_selectivity (join_optimizer_product
			(map (filter local_predicates
				(lambda (entry)
					/* A WHERE predicate on the nullable side observes the row after
					null extension. Cost it at the owning LEFT node, never as a scan
					filter on the stage/base leaf. */
					(not (and (source_outer? src)
						(equal? (qassoc_get entry (quote origin) nil) (quote where))))))
				(lambda (entry)
					(join_optimizer_expr_selectivity sources default_alias
						(qassoc_get entry (quote predicate) true) planning_session)))))
		(define combined (reduce (filter local_predicates (lambda (entry)
			(not (and (source_outer? src) (equal? (qassoc_get entry (quote origin) nil) (quote where))))))
			(lambda (condition entry) (combine_where condition (qassoc_get entry (quote predicate) true))) true))
		(define feedback (planner_filter_feedback sources default_alias combined planning_session))
		(max 1 (* base_rows (if (nil? feedback) local_selectivity (qassoc_get feedback (quote value) local_selectivity)))))))

(define join_optimizer_source_rows (lambda (stages sources default_alias graph src planning_session)
	(begin
		(define predicates (join_optimizer_local_predicates graph (source_alias src)))
		(define decision (join_group_observation_id stages src predicates))
		(define observed (if (nil? decision) nil (planner_queryplan_observed_metric decision planning_session)))
		(if (number? observed) (max 1 observed)
			(join_optimizer_source_rows_from_base
				(planner_estimate_planning_value
					(planner_source_row_estimate_using_stages stages src) 1000000)
				sources default_alias predicates src planning_session)))))

/* A logical stage identity plus its complete leaf predicate identifies an
observed output cardinality. The physical producer stays outside logical IR. */
(define join_group_observation_id (lambda (stages src predicates)
	(if (or (source_outer? src) (not (stage_output_relation? (source_relation src)))) nil
		(begin
			(define stage (stage_for_output_relation stages (source_relation src)))
			(if (and (group_stage? stage) (empty_list? (gs_domain stage)))
				(concat "group_join_rows:" (gs_id stage) ":"
					(stable_structural_hash (map predicates (lambda (entry) (qassoc_get entry (quote predicate) true))) true))
				nil)))))

(define planner_quoted_value (lambda (value)
	(list (quote quote) value)))

/* A joined UNION ALL streams its inputs for each outer row. Estimate
the driving work of flat branches from the same statistics used in the
recheck. This is a cost estimate only. A missing input stays unknown. */
(define join_union_input_rows (lambda (relation row_count)
	(if (and (equal? (union_mode relation) 'all)
		(nil? (union_limit relation)) (nil? (union_offset relation)))
		(map (union_branches relation) (lambda (branch)
			(if (and (query_block? branch) (single_real_source? (qb_sources branch))
				(empty_list? (qb_group branch)) (nil? (qb_having branch))
				(nil? (qb_limit branch)) (nil? (qb_offset branch)))
				(row_count (single_real_source (qb_sources branch))) nil)))
		'())))

(define join_union_input_estimate (lambda (rows)
	(if (or (empty_list? rows) (not (reduce rows (lambda (ok n) (and ok (number? n))) true)))
		nil (planner_add_estimates rows))))

(define join_optimizer_source_rows_expr (lambda (stages sources default_alias graph src planning_session)
	(begin
		(define local_predicates
			(join_optimizer_local_predicates graph (source_alias src)))
		(define local_aliases (merge_unique (list
			(list (source_alias src))
			(map local_predicates (lambda (entry)
				(qassoc_get entry (quote aliases) '()))))))
		(define local_sources (filter sources (lambda (source)
			(contains? local_aliases (source_alias source)))))
		(define source_rows_expr (if (stage_output_relation? (source_relation src))
			(begin
				(define stage (stage_by_id stages
					(stage_output_relation_id (source_relation src))))
				(define singleton (and (group_stage? stage)
					(and (equal? (stage_result_max_rows_per_partition stage) 1)
						(and (empty_list? (qassoc_get (gs_facts stage) (quote partition_by) '()))
							(not (stage_has_residual_outer_refs? stage))))))
				(if singleton 1
					(if (group_stage? stage)
						(if (lowering_catalog_caller_input? stages)
							(planner_stage_input_rows_expr (gs_input stage))
							(list (quote planner_stage_input_rows)
								(planner_quoted_value (gs_input stage)))) nil)))
			(if (union_block? (source_relation src))
				(list 'join_union_input_estimate
					(cons 'list (join_union_input_rows (source_relation src) planner_source_row_count_expr)))
				(list (quote planner_source_row_count) (planner_quoted_value src)))))
		(define decision (join_group_observation_id stages src local_predicates))
		(define fallback_rows
			(list (quote join_optimizer_source_rows_from_base)
				source_rows_expr
				(planner_quoted_value local_sources)
				default_alias
				(planner_quoted_value local_predicates)
				(planner_quoted_value src) (quote session)))
		(planner_guard_runtime_binding
			(if (nil? decision) fallback_rows
				(list (quote max) 1 (list (quote coalesceNil)
					(planner_queryplan_observation_current_read_expr (planner_queryplan_observation_metric_key decision))
					fallback_rows))) planning_session
			(query_expr_session_reads (list local_predicates local_sources))))))

(define join_optimizer_selectivity_expr (lambda (sources default_alias predicate planning_session)
	(begin
		(define aliases (join_hypergraph_expr_aliases
			default_alias (source_aliases sources) predicate))
		(define local_sources (filter sources (lambda (src)
			(contains? aliases (source_alias src)))))
		(define src (if (single_source? local_sources) (car local_sources) nil))
		(define prior (join_optimizer_expr_prior_estimate sources default_alias predicate planning_session))
		(define fallback (planner_estimate_planning_value prior
			(if (equal? (qassoc_get prior (quote source) nil) (quote range_unknown))
				0.3333333333333333 0.1)))
		/* Emit the metadata read once, not the optimizer/access compiler itself.
		The predicate shape and column statistics are compile-time inputs; only
		its scalar value slots are rebound on a cache lookup. */
		/* A catalog-backed virtual source can have a named relation without a
		storage table. It has no scan feedback: retain the prior, never emit a
		storage metadata call for a nonexistent handle (or materialize its rows
		inside a guard). Semantic source validation still belongs to lowering. */
		(if (or (not (source_is_base_table? src))
			(nil? (planner_table_statistics (source_schema src) (source_storage_relation src)))) fallback
			(begin
				(define cols (extract_columns_for_alias src predicate))
				(define callback (list (quote lambda)
					(map cols (lambda (col) (symbol (concat (source_alias src) "." col))))
					(lower_column_expr_for_alias src predicate)))
				(define access (eval (compile_scan_access cols callback true false)))
				(if (empty_list? (car access)) fallback
					(planner_guard_runtime_binding
						(list (quote qassoc_get)
							(list (quote scan_selectivity_estimate) nil
								(source_native_table_expr src (quote tx))
								(planner_quoted_value (car access)) (cons (quote list) (cadr access))
								(planner_quoted_value '()) (list (quote lambda) '() true) 0)
							(planner_quoted_value (quote value)) fallback) planning_session nil))))))))

(define join_optimizer_alias_subset? (lambda (required available)
	(reduce (coalesceNil required '()) (lambda (ok alias)
		(and ok (contains? available alias))) true)))

(define join_optimizer_preceding_aliases (lambda (sources alias)
	(match (coalesceNil sources '())
		(cons src rest) (if (equal? (source_alias src) alias)
			'()
			(cons (source_alias src) (join_optimizer_preceding_aliases rest alias)))
		_ '())))

(define join_optimizer_relation_unit (lambda (relation_units parent)
	(find (coalesceNil relation_units '()) (lambda (unit)
		(equal? (qassoc_get unit (quote parent) nil) parent)) nil)))

(define join_optimizer_relation_children (lambda (relation_units parent)
	(begin
		(define unit (join_optimizer_relation_unit relation_units parent))
		(if (nil? unit) '() (qassoc_get unit (quote children) '())))))

(define join_optimizer_relation_parent (lambda (relation_units child)
	(reduce (coalesceNil relation_units '()) (lambda (found unit)
		(if (not (nil? found)) found
			(if (contains? (qassoc_get unit (quote children) '()) child)
				(qassoc_get unit (quote parent) nil)
				nil))) nil)))

(define join_optimizer_last_external_predecessor (lambda (relation_units sources src_alias)
	(begin
		(define children (join_optimizer_relation_children relation_units src_alias))
		(define preceding (filter (join_optimizer_preceding_aliases sources src_alias)
			(lambda (alias) (not (contains? children alias)))))
		(if (empty_list? preceding) nil (nth preceding (- (count preceding) 1))))))

/* Every LEFT JOIN has the same NULL-extension semantics. Dependencies come
from its ON expression; children introduced while rewriting that ON remain
inside the nullable relation unit and therefore are not preserved inputs of
their parent. An ON TRUE join still needs one preserved-side anchor, for which
the nearest external predecessor is sufficient; unrelated inner joins may be
cost-reordered around the complete relation unit. */
(define join_optimizer_source_requirements (lambda (stages relation_units sources default_alias alias_index src)
	(begin
		(define alias (source_alias src))
		/* A retained producer consumes actual caller columns, independently of
		its JOIN predicate. Only lexical free references constrain this level;
		local aliases, declarations and quotes are not outer inputs. */
		(define input_references (filter
			(join_hypergraph_expr_aliases_using default_alias alias_index
				(cons 'list (logical_source_input_exprs stages src)))
			(lambda (required_alias) (not (equal? required_alias alias)))))
		(if (join_optimizer_inner_source? stages src)
			input_references
			(begin
				(define children (join_optimizer_relation_children relation_units alias))
				(define references (filter
					(join_hypergraph_expr_aliases_using default_alias alias_index
						(coalesceNil (source_join_expr src) true))
					(lambda (required_alias) (and
						(not (equal? required_alias alias))
						(not (contains? children required_alias))))))
				(define parent (join_optimizer_relation_parent relation_units alias))
				(define required (merge_unique (list input_references references
					(if (nil? parent) '() (list parent)))))
				/* Keep the existing nullable-input anchor only when neither an
				actual source input nor its ON expression names the preserved side. */
				(if (not (empty_list? required)) required
					(begin
						(define anchor (join_optimizer_last_external_predecessor
							relation_units sources alias))
						(if (nil? anchor) required (list anchor))))))))))

(define join_optimizer_metadata_nodes (lambda (stages relation_units sources default_alias alias_index graph fixed_cardinality planning_session)
	(map sources (lambda (src)
		(begin
			(define stage (join_optimizer_source_stage stages src))
			(define singleton (join_optimizer_guaranteed_singleton_source? stages src))
			(list
				(source_alias src)
				(if (or singleton fixed_cardinality) 1
					(join_optimizer_source_rows stages sources default_alias graph src planning_session))
				(if (or singleton fixed_cardinality) 1
					(join_optimizer_source_rows_expr stages sources default_alias graph src planning_session))
				(if (join_optimizer_inner_source? stages src) (quote inner) (quote left-outer))
				(join_optimizer_source_requirements stages relation_units sources default_alias alias_index src)
				(if (group_stage? stage) (stage_result_max_rows_per_partition stage) nil)
				singleton))))))

(define join_optimizer_metadata_predicates_from (lambda (sources default_alias entries aliases planning_session)
	(map (filter entries (lambda (entry)
		(join_optimizer_alias_subset? (qassoc_get entry (quote aliases) '()) aliases)))
		(lambda (entry)
			(begin
				(define predicate_aliases (qassoc_get entry (quote aliases) '()))
				(define origin (qassoc_get entry (quote origin) nil))
				(define local_source (if (single_source? predicate_aliases)
					(join_optimizer_source_by_alias sources (car predicate_aliases)) nil))
				(define barrier_owner (if (and (equal? origin (quote where))
					(and (not (nil? local_source)) (source_outer? local_source)))
					(source_alias local_source) nil))
				(define predicate (qassoc_get entry (quote predicate) true))
				(define metadata (list
					predicate_aliases
					(join_optimizer_expr_selectivity sources default_alias
						predicate planning_session)
					origin
					(qassoc_get entry (quote owner) nil)
					predicate
					barrier_owner
					(join_optimizer_selectivity_expr sources default_alias predicate planning_session)))
				metadata)))))

(define join_optimizer_metadata_predicates (lambda (sources default_alias graph aliases planning_session)
	(join_optimizer_metadata_predicates_from
		sources default_alias (join_optimizer_predicates graph) aliases planning_session)))

(define join_optimizer_metadata_costed_predicates (lambda (sources default_alias graph aliases planning_session)
	(join_optimizer_metadata_predicates_from
		sources default_alias (join_optimizer_costed_predicates graph) aliases planning_session)))

(define join_optimizer_source_by_alias (lambda (sources alias)
	(reduce sources (lambda (found src)
		(if (not (nil? found)) found
			(if (equal? (source_alias src) alias) src nil))) nil)))

(define join_optimizer_sources_for_order (lambda (sources aliases)
	(map aliases (lambda (alias)
		(begin
			(define src (join_optimizer_source_by_alias sources alias))
			(if (nil? src)
				(neumann_fail "join_reorder" (concat "join plan references unknown alias " alias))
				src))))))

/* Neumann/Radke join ordering lives in the SQL planner. None of these values
are runtime relations: they are compile-time graph sets, cost records and
logical trees consumed before physical scan lowering. */

/* Costs intentionally compare work without a shard/NUMA/cluster parallel
speedup factor. For alternatives with comparable execution independence, the
common speedup largely cancels when ranking plans; dividing costs by worker,
shard or node counts would add topology assumptions without improving that
comparison. Storage operators own parallel execution and placement.
Model differences in actual work (rows, probes, builds and invocations) here.
A parallelism adjustment needs evidence of a plan-dependent tipping point;
no such adjustment is currently justified by our measurements. */
(define planner_cost (lambda (startup_ns row_ns probe_ns batch_startup_ns batch_row_ns
	build_ns memory_bytes compile_ns expected_rows confidence)
	(begin
		(define execution_ns (+ startup_ns row_ns probe_ns batch_startup_ns batch_row_ns build_ns))
		(define total_ns (+ execution_ns compile_ns))
		(list
			(list (quote startup_ns) startup_ns)
			(list (quote row_ns) row_ns)
			(list (quote probe_ns) probe_ns)
			(list (quote batch_startup_ns) batch_startup_ns)
			(list (quote batch_row_ns) batch_row_ns)
			(list (quote build_ns) build_ns)
			(list (quote memory_bytes) memory_bytes)
			(list (quote compile_ns) compile_ns)
			(list (quote expected_rows) expected_rows)
			(list (quote confidence) confidence)
			(list (quote execution_ns) execution_ns)
			(list (quote total_ns) total_ns)))))

(define planner_zero_cost (lambda (expected_rows confidence)
	(planner_cost 0 0 0 0 0 0 0 0 expected_rows confidence)))

(define planner_cost_add (lambda (left right expected_rows confidence)
	(planner_cost
		(+ (qassoc_get left (quote startup_ns) 0) (qassoc_get right (quote startup_ns) 0))
		(+ (qassoc_get left (quote row_ns) 0) (qassoc_get right (quote row_ns) 0))
		(+ (qassoc_get left (quote probe_ns) 0) (qassoc_get right (quote probe_ns) 0))
		(+ (qassoc_get left (quote batch_startup_ns) 0) (qassoc_get right (quote batch_startup_ns) 0))
		(+ (qassoc_get left (quote batch_row_ns) 0) (qassoc_get right (quote batch_row_ns) 0))
		(+ (qassoc_get left (quote build_ns) 0) (qassoc_get right (quote build_ns) 0))
		(+ (qassoc_get left (quote memory_bytes) 0) (qassoc_get right (quote memory_bytes) 0))
		(+ (qassoc_get left (quote compile_ns) 0) (qassoc_get right (quote compile_ns) 0))
		expected_rows confidence)))

(define planner_cost_better? (lambda (candidate current)
	(begin
		(define candidate_total (qassoc_get candidate (quote total_ns) 0))
		(define current_total (qassoc_get current (quote total_ns) 0))
		(or (< candidate_total current_total)
			(and (equal? candidate_total current_total)
				(< (qassoc_get candidate (quote memory_bytes) 0)
					(qassoc_get current (quote memory_bytes) 0)))))))

/* Cost confidence defines a one-sided uncertainty interval for fuzzy physical
choices. A candidate is a clear winner only when its confidence-adjusted upper
estimate remains below the other alternative's point estimate. Callers with an
exact bounded fallback may prefer it while those intervals overlap. */
(define planner_cost_clear_winner? (lambda (candidate current)
	(begin
		(define candidate_confidence (max 0.01
			(qassoc_get candidate (quote confidence) 0.01)))
		(< (/ (qassoc_get candidate (quote total_ns) 0) candidate_confidence)
			(qassoc_get current (quote total_ns) 0)))))

/* Calibrated generic storage facts. They are deliberately free of SQL
semantics; SCM combines them according to the candidate being evaluated.
Estimate rows actually accessed, rather than granting a parallelism discount
to a full scan or charging a selective probe for the entire input table. */
(define planner_scan_cost (lambda (rows confidence)
	(planner_cost 4000 (* rows 54.0) 0 0 0 0 0 0 rows confidence)))

(define planner_join_work_cost (lambda (rows confidence)
	(planner_cost 0 0 (* rows 1240.0) 0 0 0 0 0 rows confidence)))

(define join_order_set_subset? (lambda (required available)
	(reduce (coalesceNil required '()) (lambda (ok alias)
		(and ok (contains? available alias))) true)))

(define join_order_set_intersects? (lambda (left right)
	(reduce (coalesceNil left '()) (lambda (found alias)
		(or found (contains? right alias))) false)))

(define join_order_set_union (lambda (universe left right)
	(filter universe (lambda (alias)
		(or (contains? left alias) (contains? right alias))))))

(define join_order_set_difference (lambda (universe left right)
	(filter universe (lambda (alias)
		(and (contains? left alias) (not (contains? right alias)))))))

(define join_order_set_key (lambda (aliases) (string aliases)))

(define join_order_pred_aliases (lambda (predicate) (car predicate)))
(define join_order_pred_selectivity (lambda (predicate) (cadr predicate)))
(define join_order_pred_origin (lambda (predicate)
	(if (> (count predicate) 2) (nth predicate 2) nil)))
(define join_order_pred_owner (lambda (predicate)
	(if (> (count predicate) 3) (nth predicate 3) nil)))
(define join_order_pred_expr (lambda (predicate)
	(if (> (count predicate) 4) (nth predicate 4) true)))
(define join_order_pred_barrier_owner (lambda (predicate)
	(if (> (count predicate) 5) (nth predicate 5) nil)))
(define join_order_pred_selectivity_expr (lambda (predicate)
	(if (> (count predicate) 6) (nth predicate 6)
		(join_order_pred_selectivity predicate))))

(define join_order_predicate_crosses_in? (lambda (predicate left right combined)
	(begin
		(define refs (join_order_pred_aliases predicate))
		(and (join_order_set_subset? refs combined)
			(and (join_order_set_intersects? refs left)
				(join_order_set_intersects? refs right))))))

(define join_order_connected? (lambda (predicates left right)
	(begin
		(define combined (merge_unique (list left right)))
		(reduce predicates (lambda (connected predicate)
			(or connected (join_order_predicate_crosses_in? predicate left right combined))) false))))

/* The final three cost fields mirror the numeric values as cheap runtime ASTs.
They let the compile-local condition accumulator retain the exact inequalities
which selected a cached join plan without rerunning join enumeration. */
(define join_order_node_kind (lambda (node)
	(if (> (count node) 3) (nth node 3) (quote inner))))
(define join_order_node_requirements (lambda (node)
	(if (> (count node) 4) (nth node 4) '())))
(define join_order_node_max_rows_per_driver (lambda (node)
	(if (> (count node) 5) (nth node 5) nil)))
(define join_order_node_guaranteed_singleton? (lambda (node)
	(if (> (count node) 6) (nth node 6) false)))

/* A nullable leaf is pending until a plan containing all aliases of its D/left
input attaches it on the right. Composite plans have consumed the requirement.
plan = (tree aliases cardinality cost size atomic driver-cardinality left right cardinality-expr cost-expr driver-expr cost-domain pending-kind pending-requirements) */
(define join_order_plan_tree (lambda (plan) (nth plan 0)))
(define join_order_plan_aliases (lambda (plan) (nth plan 1)))
(define join_order_plan_cardinality (lambda (plan) (nth plan 2)))
(define join_order_plan_cost (lambda (plan) (nth plan 3)))
(define join_order_plan_size (lambda (plan) (nth plan 4)))
(define join_order_plan_atomic? (lambda (plan) (nth plan 5)))
(define join_order_driver_cardinality (lambda (plan) (nth plan 6)))
(define join_order_plan_left (lambda (plan) (nth plan 7)))
(define join_order_plan_right (lambda (plan) (nth plan 8)))
(define join_order_plan_cardinality_expr (lambda (plan)
	(if (> (count plan) 9) (nth plan 9) (join_order_plan_cardinality plan))))
(define join_order_plan_cost_expr (lambda (plan)
	(if (> (count plan) 10) (nth plan 10) (join_order_plan_cost plan))))
(define join_order_plan_driver_expr (lambda (plan)
	(if (> (count plan) 11) (nth plan 11) (join_order_driver_cardinality plan))))
(define join_order_plan_cost_domain (lambda (plan)
	(if (> (count plan) 12) (nth plan 12)
		(planner_zero_cost (join_order_plan_cardinality plan) 0.5))))
(define join_order_plan_pending_kind (lambda (plan)
	(if (> (count plan) 13) (nth plan 13) (quote inner))))
(define join_order_plan_pending_requirements (lambda (plan)
	(if (> (count plan) 14) (nth plan 14) '())))
(define join_order_plan_pending_outer? (lambda (plan)
	(equal? (join_order_plan_pending_kind plan) (quote left-outer))))

(define planner_scan_cost_expr (lambda (rows)
	(list (quote +) 4000 (list (quote *) rows 54.0))))

(define join_order_leaf_plan (lambda (node)
	(begin
		(define row_expr (if (> (count node) 2) (nth node 2) (cadr node)))
		/* Keep cardinality arithmetic approximate and positive. Integer products
		can wrap before the cardinality ceiling or cost comparison sees them. */
		(define rows (+ 0.0 (max 1 (cadr node))))
		(list
			(list (quote join-leaf) (car node) '())
			(list (car node))
			rows
			(qassoc_get (planner_scan_cost rows 0.5) (quote total_ns) 0)
			1
			false
			rows
			nil nil
			(list (quote +) 0.0 (list (quote max) 1 row_expr))
			(planner_scan_cost_expr (list (quote +) 0.0 (list (quote max) 1 row_expr)))
			(list (quote +) 0.0 (list (quote max) 1 row_expr))
			(planner_scan_cost rows 0.5)
			(join_order_node_kind node)
			(join_order_node_requirements node)))))

(define join_order_product_expr (lambda (items)
	(match items
		(cons item '()) item
		(cons _head _tail) (cons (quote *) items)
		_ 1)))

/* The Scheme reader splits exponent notation into separate tokens. Parse the
ceiling explicitly; a literal 1e300 silently capped every join at one row. */
(define planner_cardinality_ceiling (simplify "1e300"))

(define join_order_cap_cardinality (lambda (value)
	(max 1 (min planner_cardinality_ceiling value))))

(define join_order_join_shape (lambda (left right)
	/* This is the NULL-extension rule for every LEFT JOIN. A pending nullable
	relation may be attached at any costed point above its complete preserved
	input, but it must remain on the right. Emitting an ordinary inner join would
	erase unmatched rows.

	The recursive case is general: `root LEFT (node LEFT child)` consumes the
	child boundary while deliberately propagating node's still-pending outer
	requirement. Attaching that composite relation to root performs the second
	NULL extension. No intermediate relation is materialized. */
	(begin
		(define left_required (join_order_plan_pending_requirements left))
		(define right_required (join_order_plan_pending_requirements right))
		(if (not (empty_list? (filter left_required (lambda (alias)
			(contains? (join_order_plan_aliases right) alias))))) nil

			(if (join_order_plan_pending_outer? left)
				(if (and (join_order_plan_pending_outer? right)
					(join_order_set_subset?
						(join_order_plan_pending_requirements right)
						(join_order_plan_aliases left)))
					(list (quote left-outer)
						(join_order_plan_pending_kind left)
						(join_order_plan_pending_requirements left))
					nil)
				(if (join_order_plan_pending_outer? right)
					(if (join_order_set_subset?
						(join_order_plan_pending_requirements right)
						(join_order_plan_aliases left))
						(list (quote left-outer) (quote inner) left_required)
						nil)
					(list (quote inner) (quote inner)
						(merge_unique (list left_required (filter right_required (lambda (alias)
							(not (contains? (join_order_plan_aliases left) alias)))))))))))))

(define join_order_outer_post_predicate? (lambda (predicate kind right)
	(and (equal? kind (quote left-outer))
		(equal? (join_order_pred_barrier_owner predicate)
			(car (join_order_plan_aliases right))))))

(define join_order_join_cardinality (lambda (predicates kind left right)
	(begin
		(define combined (merge_unique (list
			(join_order_plan_aliases left) (join_order_plan_aliases right))))
		(define join_selectivity (reduce predicates (lambda (value predicate)
			(if (join_order_predicate_crosses_in? predicate
				(join_order_plan_aliases left) (join_order_plan_aliases right) combined)
				(* value (join_order_pred_selectivity predicate))
				value)) 1))
		(define joined (*
			(+ 0.0 (join_order_plan_cardinality left))
			(join_order_plan_cardinality right)
			join_selectivity))
		(define extended (if (equal? kind (quote left-outer))
			(max (join_order_plan_cardinality left) joined)
			joined))
		(define post_selectivity (reduce predicates (lambda (value predicate)
			(if (join_order_outer_post_predicate? predicate kind right)
				(* value (join_order_pred_selectivity predicate))
				value)) 1))
		(join_order_cap_cardinality (* extended post_selectivity)))))

(define join_order_join_cardinality_expr (lambda (predicates kind left right)
	(begin
		(define combined (merge_unique (list
			(join_order_plan_aliases left) (join_order_plan_aliases right))))
		(define join_selectivities (map (filter predicates (lambda (predicate)
			(join_order_predicate_crosses_in? predicate
				(join_order_plan_aliases left) (join_order_plan_aliases right) combined)))
			join_order_pred_selectivity_expr))
		(define joined_expr (list (quote *)
			(list (quote +) 0.0 (join_order_plan_cardinality_expr left))
			(join_order_plan_cardinality_expr right)
			(join_order_product_expr join_selectivities)))
		(define extended_expr (if (equal? kind (quote left-outer))
			(list (quote max) (join_order_plan_cardinality_expr left) joined_expr)
			joined_expr))
		(define post_selectivities (map (filter predicates (lambda (predicate)
			(join_order_outer_post_predicate? predicate kind right)))
			join_order_pred_selectivity_expr))
		(list (quote join_order_cap_cardinality)
			(list (quote *) extended_expr (join_order_product_expr post_selectivities))))))

/* A composite right subtree is evaluated once per left result by the nested
scan lowerer. Its execution work repeats; compilation, retained memory and
reusable builds do not. A keyed leaf keeps its one-time scan/index estimate,
with per-binding lookup work charged by the join below. */
(define planner_repeat_execution_cost (lambda (cost repetitions)
	(begin
		/* Nested execution counts may exceed int64 even for small real tables.
		Convert before multiplying, not after an overflowing product. Keep the
		floating execution count in its own local binding. */
		(define execution_count (+ 0.0 repetitions))
		(planner_cost
			(* execution_count (qassoc_get cost (quote startup_ns) 0))
			(* execution_count (qassoc_get cost (quote row_ns) 0))
			(* execution_count (qassoc_get cost (quote probe_ns) 0))
			(* execution_count (qassoc_get cost (quote batch_startup_ns) 0))
			(* execution_count (qassoc_get cost (quote batch_row_ns) 0))
			(qassoc_get cost (quote build_ns) 0)
			(qassoc_get cost (quote memory_bytes) 0)
			(qassoc_get cost (quote compile_ns) 0)
			(qassoc_get cost (quote expected_rows) 0)
			(qassoc_get cost (quote confidence) 0.5)))))

/* A membership projection consumes the probe table after the other
lookup keys are bound. If that table came first, the residual lookup runs
on candidate pairs, before its own selectivity reduces the output. */
(define join_order_residual_membership? (lambda (predicates left right combined)
	(reduce predicates (lambda (found predicate)
		(or found
			(match (join_order_pred_expr predicate)
				((symbol membership_requirement_probe) _stage ((symbol get_column) alias _ _ _))
				(and (contains? left alias)
					(join_order_predicate_crosses_in? predicate left right combined))
				_ false))) false)))

(define join_order_join_plan (lambda (universe predicates left right)
	(if (or (nil? left) (nil? right))
		nil
		(begin
			(define shape (join_order_join_shape left right))
			(if (nil? shape)
				nil
				(begin
					(define kind (nth shape 0))
					(define cardinality (join_order_join_cardinality predicates kind left right))
					(define cardinality_expr (join_order_join_cardinality_expr predicates kind left right))
					(define combined (join_order_set_union universe
						(join_order_plan_aliases left) (join_order_plan_aliases right)))
					(define right_repetitions (if (> (join_order_plan_size right) 1)
						(join_order_plan_cardinality left) 1))
					(define join_work (max cardinality (join_order_plan_cardinality left)))
					(define children_cost (planner_cost_add
						(join_order_plan_cost_domain left)
						(planner_repeat_execution_cost (join_order_plan_cost_domain right) right_repetitions)
						cardinality 0.5))
					(define residual (and (equal? kind 'inner)
						(join_order_residual_membership? predicates
							(join_order_plan_aliases left) (join_order_plan_aliases right) combined)))
					(define work_cost (planner_join_work_cost join_work 0.5))
					(define cost_domain (planner_cost_add children_cost
						(if residual (planner_cost_add work_cost
							(planner_membership_direct_probe_cost (*
								(join_order_plan_cardinality left) (join_order_plan_cardinality right)))
							cardinality 0.5) work_cost) cardinality 0.5))
					(define work_expr (list '*
						(list 'max cardinality_expr (join_order_plan_cardinality_expr left)) 1240.0))
					(list
						(list (quote join-node) kind (join_order_plan_tree left) (join_order_plan_tree right) '())
						combined
						cardinality
						(qassoc_get cost_domain (quote total_ns) 0)
						(+ (join_order_plan_size left) (join_order_plan_size right))
						false
						(join_order_driver_cardinality left)
						left right
						cardinality_expr
						(list (quote +)
							(join_order_plan_cost_expr left)
							(list (quote +)
								(qassoc_get (join_order_plan_cost_domain right) (quote build_ns) 0)
								(qassoc_get (join_order_plan_cost_domain right) (quote compile_ns) 0)
								(list (quote *)
									(if (> (join_order_plan_size right) 1)
										(join_order_plan_cardinality_expr left) 1)
									(list (quote -) (join_order_plan_cost_expr right)
										(qassoc_get (join_order_plan_cost_domain right) (quote build_ns) 0)
										(qassoc_get (join_order_plan_cost_domain right) (quote compile_ns) 0))))
							(if residual (list '+ work_expr
								(list '* planner_membership_direct_probe_row_ns
									(join_order_plan_cardinality_expr left)
									(join_order_plan_cardinality_expr right))) work_expr))
						(join_order_plan_driver_expr left)
						cost_domain
						(nth shape 1)
						(nth shape 2))))))))

/* With identical cost and driver work, prefer a leaf probe over a
repeated subtree. Such an orientation also preserves the option of a
single native pipeline once the logical presence requirements are bound. */
(define join_order_candidate_better? (lambda (current candidate)
	(or (< (join_order_plan_cost candidate) (join_order_plan_cost current))
		(and (equal? (join_order_plan_cost candidate) (join_order_plan_cost current))
			(or (< (join_order_driver_cardinality candidate) (join_order_driver_cardinality current))
				(and (equal? (join_order_driver_cardinality candidate) (join_order_driver_cardinality current))
					(> (join_order_plan_size candidate) 2)
					(equal? (join_order_plan_size (join_order_plan_right candidate)) 1)
					(> (join_order_plan_size (join_order_plan_right current)) 1)))))))

(define join_order_plan_driver_alias (lambda (plan)
	(if (nil? plan) nil (join_optimizer_tree_first_alias (join_order_plan_tree plan)))))

(define join_order_required_drivers (lambda (required_property)
	(filter (coalesceNil required_property '()) string?)))

(define join_order_required_aliases (lambda (required_property)
	(qassoc_get (coalesceNil required_property '()) (quote ordered_aliases) '())))

(define join_order_alias_subsequence? (lambda (required actual)
	(match required
		(cons expected rest) (if (empty_list? actual)
			false
			(if (equal? expected (car actual))
				(join_order_alias_subsequence? rest (cdr actual))
				false))
		_ true)))

(define join_order_plan_satisfies_driver_property? (lambda (plan required_drivers)
	(begin
		(define drivers (join_order_required_drivers required_drivers))
		(define ordered_aliases (join_order_required_aliases required_drivers))
		(define relevant_order (filter ordered_aliases (lambda (alias)
			(contains? (join_order_plan_aliases plan) alias))))
		(define contains_order_driver (and (not (empty_list? ordered_aliases))
			(contains? (join_order_plan_aliases plan) (car ordered_aliases))))
		(and
			(or (empty_list? drivers)
				(not (join_order_set_intersects? (join_order_plan_aliases plan) drivers))
				(contains? drivers (join_order_plan_driver_alias plan)))
			(or (not contains_order_driver)
				(equal? (join_order_plan_driver_alias plan) (car ordered_aliases)))
			(or (empty_list? relevant_order)
				(join_order_alias_subsequence? relevant_order
					(join_optimizer_tree_aliases (join_order_plan_tree plan))))))))

(define join_order_better_plan (lambda (current candidate required_drivers)
	(if (nil? candidate)
		current
		(if (nil? current)
			candidate
			(begin
				(define current_valid (join_order_plan_satisfies_driver_property? current required_drivers))
				(define candidate_valid (join_order_plan_satisfies_driver_property? candidate required_drivers))
				(if (and candidate_valid (not current_valid))
					candidate
					(if (and current_valid (not candidate_valid))
						current
						(if (join_order_candidate_better? current candidate)
							candidate current))))))))

(define join_order_best_orientation (lambda (universe predicates left right required_drivers)
	(join_order_better_plan
		(join_order_join_plan universe predicates left right)
		(join_order_join_plan universe predicates right left)
		required_drivers)))


(define join_order_hypergraph? (lambda (predicates)
	(reduce predicates (lambda (found predicate)
		(or found (> (count (join_order_pred_aliases predicate)) 2))) false)))

(define join_order_has_outer_barriers? (lambda (nodes)
	(reduce nodes (lambda (found node)
		(or found (equal? (join_order_node_kind node) (quote left-outer)))) false)))

(define join_order_hyperedge_support (lambda (predicates)
	(merge (map predicates (lambda (predicate)
		(begin
			(define refs (join_order_pred_aliases predicate))
			(if (> (count refs) 2)
				(map (produceN (- (count refs) 1)) (lambda (i)
					(list (list (nth refs i) (nth refs (+ i 1))) 1)))
				'())))))))

(define join_order_component_expand (lambda (current predicates)
	(begin
		(define expanded (reduce predicates (lambda (aliases predicate)
			(if (join_order_set_intersects? aliases (join_order_pred_aliases predicate))
				(merge_unique (list aliases (join_order_pred_aliases predicate)))
				aliases)) current))
		(if (equal? expanded current) current
			(join_order_component_expand expanded predicates)))))

(define join_order_components (lambda (remaining predicates)
	(if (empty_list? remaining)
		'()
		(begin
			(define component (join_order_component_expand (list (car remaining)) predicates))
			(cons component (join_order_components
				(filter remaining (lambda (alias) (not (contains? component alias))))
				predicates))))))

(define join_order_cross_product_support (lambda (aliases predicates)
	(begin
		(define components (join_order_components aliases predicates))
		(if (< (count components) 2)
			'()
			(map (produceN (- (count components) 1)) (lambda (i)
				(list (list (car (nth components i)) (car (nth components (+ i 1)))) 1)))))))

(define join_order_prepare_predicates (lambda (aliases predicates)
	(begin
		(define with_hyper_support (merge (list predicates (join_order_hyperedge_support predicates))))
		(merge (list with_hyper_support
			(join_order_cross_product_support aliases with_hyper_support))))))

(define join_order_connected_expand (lambda (universe predicates current)
	(filter (map predicates (lambda (predicate)
		(begin
			(define refs (join_order_pred_aliases predicate))
			(if (and (join_order_set_intersects? current refs)
				(not (join_order_set_subset? refs current)))
				(join_order_set_union universe current refs)
				nil)))) (lambda (candidate) (not (nil? candidate))))))

(define join_order_new_connected_candidates (lambda (candidates seen added)
	(if (empty_list? candidates)
		(list seen (reverse added))
		(begin
			(define candidate (car candidates))
			(define key (join_order_set_key candidate))
			(if (nil? (get_assoc seen key nil))
				(join_order_new_connected_candidates (cdr candidates)
					(set_assoc seen key true) (cons candidate added))
				(join_order_new_connected_candidates (cdr candidates) seen added))))))

(define join_order_enumerate_connected_loop (lambda (universe predicates frontier seen sets set_count budget)
	(if (empty_list? frontier)
		(list sets false)
		(begin
			(define current (car frontier))
			(define candidates (join_order_connected_expand universe predicates current))
			(define new_candidates (join_order_new_connected_candidates candidates seen '()))
			(define next_seen (car new_candidates))
			(define added (cadr new_candidates))
			(define next_sets (merge (list sets added)))
			(define next_count (+ set_count (count added)))
			(if (and (> budget 0) (> next_count budget))
				(list next_sets true)
				(join_order_enumerate_connected_loop universe predicates
					(merge (list (cdr frontier) added)) next_seen next_sets next_count budget))))))

(define join_order_enumerate_connected (lambda (universe predicates budget)
	(begin
		(define singletons (map universe list))
		(define seen (reduce singletons (lambda (dict singleton)
			(set_assoc dict (join_order_set_key singleton) true)) '()))
		(join_order_enumerate_connected_loop universe predicates singletons seen singletons (count singletons) budget))))

(define join_order_find_node (lambda (nodes alias)
	(find nodes (lambda (node) (equal? (car node) alias)) nil)))

(define join_order_sort_sets (lambda (sets)
	(sort sets (lambda (left right)
		(< (count left) (count right))))))

(define join_order_dphyp_set_plan (lambda (universe predicates connected_by_first plans aliases required_drivers)
	(reduce (get_assoc connected_by_first (car aliases) '()) (lambda (best left_aliases)
		(if (and (< (count left_aliases) (count aliases))
			(and (equal? (car aliases) (car left_aliases))
				(join_order_set_subset? left_aliases aliases)))
			(begin
				(define right_aliases (join_order_set_difference universe aliases left_aliases))
				(define left (get_assoc plans (join_order_set_key left_aliases) nil))
				(define right (get_assoc plans (join_order_set_key right_aliases) nil))
				(if (and (not (nil? left)) (not (nil? right))
					(join_order_connected? predicates left_aliases right_aliases))
					(join_order_better_plan best
						(join_order_best_orientation universe predicates left right required_drivers)
						required_drivers)
					best))
			best)) nil)))

(define join_order_dphyp_fill (lambda (nodes universe predicates connected_by_first remaining plans entries required_drivers)
	(if (empty_list? remaining)
		(list (get_assoc plans (join_order_set_key universe) nil) entries)
		(begin
			(define aliases (car remaining))
			(define plan (if (single_source? aliases)
				(join_order_leaf_plan (join_order_find_node nodes (car aliases)))
				(join_order_dphyp_set_plan universe predicates connected_by_first plans aliases required_drivers)))
			(join_order_dphyp_fill nodes universe predicates connected_by_first (cdr remaining)
				(if (nil? plan) plans (set_assoc plans (join_order_set_key aliases) plan))
				(if (nil? plan) entries (+ entries 1)) required_drivers)))))

(define join_order_dphyp_connected (lambda (nodes aliases predicates connected required_drivers)
	(begin
		(define sorted_connected (join_order_sort_sets connected))
		(define connected_by_first (group_assoc connected car
			(lambda (subsets subset) (append subsets subset)) '()))
		(join_order_dphyp_fill nodes aliases predicates connected_by_first sorted_connected '() 0 required_drivers))))

(define join_order_dphyp_budgeted (lambda (nodes aliases predicates budget required_drivers)
	(begin
		(define connected (join_order_enumerate_connected aliases predicates budget))
		(if (cadr connected)
			(list nil 0)
			(join_order_dphyp_connected nodes aliases predicates (car connected) required_drivers))))))

/* A fused join reducer needs a left-deep logical tree, but that requirement is
not permission for the physical lowerer to reorder a bushy winner. Keep a
second DP state family for this physical property and compare its calibrated
whole-pipeline cost with the unrestricted logical winner. */
(define join_order_pipeline_width (lambda (required_property)
	(qassoc_get (coalesceNil required_property '()) (quote pipeline_reduce_width) nil)))

(define join_order_pipeline_probe_rows (lambda (plan)
	(if (nil? plan)
		nil
		(match (join_order_plan_tree plan)
			((symbol join-leaf) _alias _predicates) 0
			((quote join-leaf) _alias _predicates) 0
			((symbol join-leaf) _alias) 0
			((quote join-leaf) _alias) 0
			((symbol join-node) kind _left right _predicates)
			(if (and (equal? kind (quote inner))
				(single_source? (join_optimizer_tree_aliases right)))
				(begin
					(define left (join_order_plan_left plan))
					(define prior (join_order_pipeline_probe_rows left))
					(if (number? prior)
						(+ prior (join_order_plan_cardinality left)) nil))
				nil)
			((quote join-node) kind _left right _predicates)
			(if (and (equal? kind (quote inner))
				(single_source? (join_optimizer_tree_aliases right)))
				(begin
					(define left (join_order_plan_left plan))
					(define prior (join_order_pipeline_probe_rows left))
					(if (number? prior)
						(+ prior (join_order_plan_cardinality left)) nil))
				nil)
			_ nil))))

(define join_order_pipeline_cost (lambda (nodes plan width)
	(begin
		(define probe_rows (join_order_pipeline_probe_rows plan))
		(if (or (nil? plan) (not (number? probe_rows)))
			nil
			(begin
				(define input_rows (reduce (join_order_plan_aliases plan)
					(lambda (rows alias)
						(+ rows (cadr (join_order_find_node nodes alias)))) 0))
				(planner_scan_join_order_cost input_rows probe_rows
					(join_order_plan_cardinality plan)
					(count (join_order_plan_aliases plan))
					(join_order_plan_cardinality plan) width))))))

/* Only costed prefixes belong in the fused reducer search. A nullable
edge has no pipeline cost, even when it is the first candidate for a set.
The unrestricted join search still owns that alternative. */
(define join_order_pipeline_plan_better? (lambda (nodes width candidate current)
	(begin
		(define cost (join_order_pipeline_cost nodes candidate width))
		(if (nil? cost) false
			(nil? current) true
			(planner_cost_better? cost (join_order_pipeline_cost nodes current width))))))

(define join_order_pipeline_set_plan (lambda (nodes universe predicates plans aliases width)
	(reduce aliases (lambda (best right_alias)
		(begin
			(define left_aliases (join_order_set_difference universe aliases (list right_alias)))
			(define left (get_assoc plans (join_order_set_key left_aliases) nil))
			(define right (get_assoc plans (join_order_set_key (list right_alias)) nil))
			(define candidate (if (and (not (nil? left))
				(and (not (nil? right))
					(join_order_connected? predicates left_aliases (list right_alias))))
				(join_order_join_plan universe predicates left right) nil))
			(if (and (not (nil? candidate))
				(join_order_pipeline_plan_better? nodes width candidate best))
				candidate best))) nil)))

(define join_order_pipeline_fill (lambda (nodes universe predicates remaining plans entries width)
	(if (empty_list? remaining)
		(list (get_assoc plans (join_order_set_key universe) nil) entries)
		(begin
			(define aliases (car remaining))
			(define plan (if (single_source? aliases)
				(join_order_leaf_plan (join_order_find_node nodes (car aliases)))
				(join_order_pipeline_set_plan nodes universe predicates plans aliases width)))
			(join_order_pipeline_fill nodes universe predicates (cdr remaining)
				(if (nil? plan) plans (set_assoc plans (join_order_set_key aliases) plan))
				(if (nil? plan) entries (+ entries 1)) width)))))

(define join_order_pipeline_candidate (lambda (nodes aliases predicates connected required_property)
	(begin
		(define width (join_order_pipeline_width required_property))
		(if (not (number? width))
			(list nil 0)
			(join_order_pipeline_fill nodes aliases predicates
				(join_order_sort_sets connected) '() 0 width)))))

(define join_order_plan_with_cost (lambda (plan cost)
	(list
		(join_order_plan_tree plan)
		(join_order_plan_aliases plan)
		(join_order_plan_cardinality plan)
		(qassoc_get cost (quote total_ns) 0)
		(join_order_plan_size plan)
		(join_order_plan_atomic? plan)
		(join_order_driver_cardinality plan)
		(join_order_plan_left plan)
		(join_order_plan_right plan)
		(join_order_plan_cardinality_expr plan)
		(qassoc_get cost (quote total_ns) 0)
		(join_order_plan_driver_expr plan)
		cost
		(join_order_plan_pending_kind plan)
		(join_order_plan_pending_requirements plan))))

(define join_order_alias_position (lambda (aliases alias)
	(reduce (produceN (count aliases)) (lambda (found i)
		(if (not (nil? found)) found
			(if (equal? (nth aliases i) alias) i nil))) nil)))

(define join_order_alias_position_index (lambda (aliases)
	(reduce (mapIndex aliases (lambda (position alias) (list alias position)))
		(lambda (index entry) (set_assoc index (car entry) (cadr entry))) '())))

(define join_order_regular_edges (lambda (aliases predicates)
	(begin
		(define positions (join_order_alias_position_index aliases))
		(define edge_dict (reduce predicates (lambda (dict predicate)
			(begin
				(define refs (join_order_pred_aliases predicate))
				(if (not (equal? (count refs) 2))
					dict
					(begin
						(define left (car refs))
						(define right (cadr refs))
						(define ordered (if (< (get_assoc positions left)
							(get_assoc positions right))
							(list left right) (list right left)))
						(define key (string ordered))
						(define old (get_assoc dict key nil))
						(set_assoc dict key (list (car ordered) (cadr ordered)
							(* (if (nil? old) 1 (nth old 2))
								(join_order_pred_selectivity predicate)))))))) '()))
		(extract_assoc edge_dict (lambda (_key edge) edge)))))

(define join_order_component_for_alias (lambda (forest alias)
	(find forest (lambda (component) (contains? component alias)) nil)))

(define join_order_mst_fold (lambda (state edge)
	(begin
		(define forest (car state))
		(define selected (cadr state))
		(define left_component (join_order_component_for_alias forest (nth edge 0)))
		(define right_component (join_order_component_for_alias forest (nth edge 1)))
		(if (equal? left_component right_component)
			state
			(list
				(cons (merge_unique (list left_component right_component))
					(filter forest (lambda (component)
						(and (not (equal? component left_component))
							(not (equal? component right_component))))))
				(append selected edge))))))

(define join_order_minimum_spanning_tree (lambda (aliases predicates)
	(begin
		(define edges (sort (join_order_regular_edges aliases predicates)
			(lambda (left right) (< (nth left 2) (nth right 2)))))
		(cadr (reduce edges join_order_mst_fold
			(list (map aliases list) '()))))))

/* IKKBZ item = (node-aliases factor cost). */
(define join_order_ikkbz_rank (lambda (item)
	(if (equal? (nth item 2) 0) planner_cardinality_ceiling
		(/ (- (nth item 1) 1) (nth item 2)))))

(define join_order_ikkbz_merge_items (lambda (left right)
	(list
		(merge (list (nth left 0) (nth right 0)))
		(* (nth left 1) (nth right 1))
		(+ (nth left 2) (* (nth left 1) (nth right 2))))))

(define join_order_ikkbz_normalize_once (lambda (chain prefix)
	(match chain
		(cons left (cons right rest))
		(if (> (join_order_ikkbz_rank left) (join_order_ikkbz_rank right))
			(list true (merge (list (reverse prefix)
				(list (join_order_ikkbz_merge_items left right)) rest)))
			(join_order_ikkbz_normalize_once (cons right rest) (cons left prefix)))
		_ (list false chain))))

(define join_order_ikkbz_normalize (lambda (chain)
	(begin
		(define normalized (join_order_ikkbz_normalize_once chain '()))
		(if (car normalized)
			(join_order_ikkbz_normalize (cadr normalized))
			chain))))

(define join_order_ikkbz_merge_chains (lambda (chains result)
	(begin
		(define available (filter chains (lambda (chain) (not (empty_list? chain)))))
		(if (empty_list? available)
			result
			(begin
				(define best (reduce available (lambda (current chain)
					(if (or (nil? current)
						(< (join_order_ikkbz_rank (car chain))
							(join_order_ikkbz_rank (car current))))
						chain current)) nil))
				(join_order_ikkbz_merge_chains
					(cons (cdr best) (filter available (lambda (chain) (not (equal? chain best)))))
					(append result (car best))))))))

(define join_order_mst_edges_for_alias (lambda (edges alias parent)
	(filter edges (lambda (edge)
		(and (or (equal? (nth edge 0) alias) (equal? (nth edge 1) alias))
			(not (or (equal? (nth edge 0) parent) (equal? (nth edge 1) parent))))))))

(define join_order_edge_other_alias (lambda (edge alias)
	(if (equal? (nth edge 0) alias) (nth edge 1) (nth edge 0))))

(define join_order_ikkbz_chain (lambda (nodes edges alias parent parent_selectivity)
	(begin
		(define child_chains (map (join_order_mst_edges_for_alias edges alias parent) (lambda (edge)
			(join_order_ikkbz_normalize
				(join_order_ikkbz_chain nodes edges
					(join_order_edge_other_alias edge alias) alias (nth edge 2))))))
		(define node (join_order_find_node nodes alias))
		(cons (list (list alias)
			(if (nil? parent) 1 (* (cadr node) parent_selectivity))
			(if (nil? parent) 0 (cadr node)))
			(join_order_ikkbz_merge_chains child_chains '())))))

(define join_order_ikkbz_order (lambda (nodes aliases predicates)
	(begin
		(define edges (join_order_minimum_spanning_tree aliases predicates))
		(define best (reduce aliases (lambda (current root)
			(begin
				(define chain (join_order_ikkbz_chain nodes edges root nil 1))
				(define sequence (reduce (cdr chain) join_order_ikkbz_merge_items (car chain)))
				(if (or (nil? current) (< (nth sequence 2) (cadr current)))
					(list (merge (map chain (lambda (item) (nth item 0)))) (nth sequence 2))
					current))) nil))
		(car best))))

(define join_order_interval_key (lambda (start end) (concat start ":" end)))

(define join_order_linearized_splits (lambda (universe predicates table start end split best required_drivers)
	(if (>= split end)
		best
		(begin
			(define left (get_assoc table (join_order_interval_key start split) nil))
			(define right (get_assoc table (join_order_interval_key (+ split 1) end) nil))
			(join_order_linearized_splits universe predicates table start end (+ split 1)
				(if (and (not (nil? left)) (not (nil? right))
					(join_order_connected? predicates
						(join_order_plan_aliases left) (join_order_plan_aliases right)))
					(join_order_better_plan best
						(join_order_join_plan universe predicates left right) required_drivers)
					best) required_drivers))))))

(define join_order_linearized_starts (lambda (universe predicates table length start entries required_drivers)
	(if (> (+ start length) (count universe))
		(list table entries)
		(begin
			(define end (- (+ start length) 1))
			(define best (join_order_linearized_splits universe predicates table start end start nil required_drivers))
			(join_order_linearized_starts universe predicates
				(if (nil? best) table (set_assoc table (join_order_interval_key start end) best))
				length (+ start 1) (if (nil? best) entries (+ entries 1)) required_drivers)))))

(define join_order_linearized_lengths (lambda (universe predicates table length entries required_drivers)
	(if (> length (count universe))
		(list (get_assoc table (join_order_interval_key 0 (- (count universe) 1)) nil) entries)
		(begin
			(define filled (join_order_linearized_starts universe predicates table length 0 entries required_drivers))
			(join_order_linearized_lengths universe predicates (car filled) (+ length 1) (cadr filled) required_drivers))))))

(define join_order_linearized_dp (lambda (nodes aliases predicates required_drivers)
	(begin
		(define cost_order (join_order_ikkbz_order nodes aliases predicates))
		/* Linearized DP cannot recover a driver that IKKBZ placed inside the
		chain. Prefix the cheapest order-capable alias before interval planning;
		the remaining chain still follows IKKBZ rank. */
		(define required_driver (find cost_order (lambda (alias)
			(contains? (join_order_required_drivers required_drivers) alias)) nil))
		(define order (if (nil? required_driver) cost_order
			(cons required_driver (filter cost_order (lambda (alias)
				(not (equal? alias required_driver)))))))
		(define table (reduce (produceN (count order)) (lambda (dict i)
			(set_assoc dict (join_order_interval_key i i)
				(join_order_leaf_plan (join_order_find_node nodes (nth order i))))) '()))
		(join_order_linearized_lengths aliases predicates
			table 2 (count order) required_drivers))))

(define join_order_goo_better_pair (lambda (best left_index right_index candidate)
	(if (nil? candidate)
		best
		(if (or (nil? best)
			(< (join_order_plan_cardinality candidate)
				(join_order_plan_cardinality (nth best 2))))
			(list left_index right_index candidate)
			best))))

(define join_order_goo_best_right (lambda (universe predicates required_drivers
	require_connection left_index left right_index remaining best)
	(match remaining
		(cons right rest) (begin
			(define connected (or (not require_connection)
				(join_order_connected? predicates
					(join_order_plan_aliases left) (join_order_plan_aliases right))))
			(define candidate (if connected
				(join_order_best_orientation universe predicates left right required_drivers)
				nil))
			(join_order_goo_best_right universe predicates required_drivers
				require_connection left_index left (+ right_index 1) rest
				(join_order_goo_better_pair best left_index right_index candidate)))
		_ best)))

/* GOO used to materialize an n*n list of pair records and complete candidate
plans, filter it twice, and then rebuild the winning join once more. Keep only
the current best candidate while scanning pairs and reuse its plan in the
merge step. This retains functional semantics while bounding temporary live
memory independently of the number of pairs. */
(define join_order_goo_best_pair_scan (lambda (universe predicates required_drivers
	require_connection left_index remaining best)
	(match remaining
		(cons left rest) (begin
			(define next_best (join_order_goo_best_right
				universe predicates required_drivers require_connection
				left_index left (+ left_index 1) rest best))
			(join_order_goo_best_pair_scan universe predicates required_drivers
				require_connection (+ left_index 1) rest next_best))
		_ best)))

(define join_order_goo_indexes_acc (lambda (remaining position alias_index plan_index)
	(match remaining
		(cons plan rest) (begin
			(define next_alias_index (reduce (join_order_plan_aliases plan)
				(lambda (index alias) (set_assoc index alias position)) alias_index))
			(join_order_goo_indexes_acc rest (+ position 1) next_alias_index
				(set_assoc plan_index position plan)))
		_ (list alias_index plan_index))))

(define join_order_goo_indexes (lambda (plans)
	(join_order_goo_indexes_acc plans 0 '() '())))

(define join_order_goo_predicate_components (lambda (predicate alias_index)
	(reduce (join_order_pred_aliases predicate) (lambda (components alias)
		(begin
			(define component (get_assoc alias_index alias nil))
			(if (or (nil? component) (contains? components component))
				components
				(append components component)))) '())))

(define join_order_goo_connected_pairs (lambda (predicates alias_index)
	(extract_assoc
		(reduce predicates (lambda (pairs predicate)
			(begin
				(define components (join_order_goo_predicate_components predicate alias_index))
				(if (not (equal? (count components) 2))
					pairs
					(begin
						(define left (min (car components) (cadr components)))
						(define right (max (car components) (cadr components)))
						(set_assoc pairs (concat left ":" right) (list left right)))))) '())
		(lambda (_key pair) pair))))

(define join_order_goo_best_connected_pair (lambda (universe predicates required_drivers plans)
	(begin
		(define indexes (join_order_goo_indexes plans))
		(define alias_index (car indexes))
		(define plan_index (cadr indexes))
		(reduce (join_order_goo_connected_pairs predicates alias_index)
			(lambda (best pair)
				(begin
					(define left_index (car pair))
					(define right_index (cadr pair))
					(define candidate (join_order_best_orientation universe predicates
						(get_assoc plan_index left_index nil)
						(get_assoc plan_index right_index nil)
						required_drivers))
					(join_order_goo_better_pair best left_index right_index candidate))) nil))))

(define join_order_goo_best_pair (lambda (universe plans predicates required_drivers)
	(begin
		/* A join lookup over predicate endpoints avoids scanning every component
		pair and then rescanning every predicate merely to discover connectivity.
		The all-pairs pass remains only as the correctness fallback for an
		explicitly disconnected graph. */
		(define connected (join_order_goo_best_connected_pair
			universe predicates required_drivers plans))
		(if (nil? connected)
			(join_order_goo_best_pair_scan
				universe predicates required_drivers false 0 plans nil)
			connected))))

(define join_order_goo_loop (lambda (universe predicates plans required_drivers)
	(if (single_source? plans)
		(car plans)
		(begin
			(define pair (join_order_goo_best_pair universe plans predicates required_drivers))
			(define left_index (nth pair 0))
			(define right_index (nth pair 1))
			(define joined (nth pair 2))
			(join_order_goo_loop universe predicates
				(append (filter (mapIndex plans (lambda (i plan)
					(if (or (equal? i left_index) (equal? i right_index)) nil plan)))
					(lambda (plan) (not (nil? plan)))) joined) required_drivers))))))

(define join_order_goo (lambda (nodes aliases predicates required_drivers)
	(join_order_goo_loop aliases predicates
		(map aliases (lambda (alias)
			(join_order_leaf_plan (join_order_find_node nodes alias)))) required_drivers)))

/* Over-budget regular join graphs are rooted once and decomposed at every
branch. Each recursive result is a complete independent arm; siblings are
never considered as a join candidate because they have no predicate between
them. This is the relational counterpart of collapsing the paper's
independently optimizable subqueries into meta-nodes, without recognizing a
particular star shape. */
(define join_order_arm_adjacency (lambda (aliases regular_edges)
	(reduce regular_edges (lambda (adjacency edge)
		(begin
			(define left (nth edge 0))
			(define right (nth edge 1))
			(set_assoc
				(set_assoc adjacency left (append (get_assoc adjacency left '()) right))
				right (append (get_assoc adjacency right '()) left))))
		(reduce aliases (lambda (adjacency alias)
			(set_assoc adjacency alias '())) '()))))

(define join_order_arm_root (lambda (nodes aliases adjacency required_drivers)
	(begin
		(define ordered (join_order_required_aliases required_drivers))
		(define drivers (join_order_required_drivers required_drivers))
		(define required (if (empty_list? ordered) drivers ordered))
		/* A pending nullable relation cannot drive its preserved input. Root the
		dependency tree at an unconstrained inner relation; NULL-extending arms
		then remain directed parent-to-child without any shape-specific rule. */
		(define roots (filter aliases (lambda (alias)
			(begin
				(define node (join_order_find_node nodes alias))
				(and (equal? (join_order_node_kind node) (quote inner))
					(empty_list? (join_order_node_requirements node)))))))
		(define candidates (if (empty_list? roots) aliases roots))
		(define required_root (find candidates (lambda (alias)
			(contains? required alias)) nil))
		(if (not (nil? required_root))
			required_root
			(car (reduce candidates (lambda (best alias)
				(begin
					(define degree (count (get_assoc adjacency alias '())))
					(define rows (cadr (join_order_find_node nodes alias)))
					(if (or (nil? best)
						(> degree (cadr best))
						(and (equal? degree (cadr best)) (< rows (nth best 2))))
						(list alias degree rows) best))) nil))))))

(define join_order_arm_plan_from (lambda (nodes universe predicates adjacency alias visited required_drivers)
	(begin
		(define with_root (set_assoc visited alias true))
		(define children_state (reduce (get_assoc adjacency alias '()) (lambda (state child)
			(if (get_assoc (cadr state) child false)
				state
				(begin
					(define child_result (join_order_arm_plan_from
						nodes universe predicates adjacency child (cadr state) required_drivers))
					(list (append (car state) (car child_result)) (cadr child_result)))))
			(list '() with_root)))
		/* A child plan is already a complete arm. Sorting those meta-nodes once
		keeps the branch composition O(k log k), rather than reconsidering all
		pairs after every attachment. */
		(define children (sort (car children_state) (lambda (left right)
			(if (or (nil? left) (nil? right))
				false
				(< (join_order_plan_cardinality left) (join_order_plan_cardinality right))))))
		/* A nullable child may depend on aliases which live in another arm. Such a
		local subtree has no legal orientation yet. Propagate that fact to the
		adaptive caller, which already owns the general source/property completion,
		instead of passing a partial plan into the next cardinality comparison. */
		(define invalid_child (reduce children (lambda (invalid child)
			(or invalid (nil? child))) false))
		(if invalid_child
			(list nil (cadr children_state))
			(begin
				(define plan (reduce children (lambda (parent child)
					/* Independent arms contribute one global choice: attach the arm above
					the parent or below it. LEFT dependencies naturally invalidate the
					reversed orientation in join_order_join_shape. */
					(if (nil? parent)
						nil
						(join_order_best_orientation universe predicates parent child required_drivers)))
					(join_order_leaf_plan (join_order_find_node nodes alias))))
				(list plan (cadr children_state)))))))

(define join_order_arm_plan (lambda (nodes aliases predicates regular_edges required_drivers)
	(begin
		(define adjacency (join_order_arm_adjacency aliases regular_edges))
		(define root (join_order_arm_root nodes aliases adjacency required_drivers))
		/* The articulation root is the common driver of all independently planned
		arms. Keep it as a driver property while orienting child joins; otherwise a
		cheaper child can reverse the root choice after decomposition. */
		(define rooted_drivers (append required_drivers root))
		(car (join_order_arm_plan_from
			nodes aliases predicates adjacency root '() rooted_drivers)))))

(define join_order_plan_with_atomic (lambda (plan atomic)
	(list
		(join_order_plan_tree plan)
		(join_order_plan_aliases plan)
		(join_order_plan_cardinality plan)
		(join_order_plan_cost plan)
		(join_order_plan_size plan)
		atomic
		(join_order_driver_cardinality plan)
		(join_order_plan_left plan)
		(join_order_plan_right plan)
		(join_order_plan_cardinality_expr plan)
		(join_order_plan_cost_expr plan)
		(join_order_plan_driver_expr plan)
		(join_order_plan_cost_domain plan)
		(join_order_plan_pending_kind plan)
		(join_order_plan_pending_requirements plan))))

(define join_order_subtree_has_regular_cycle? (lambda (plan regular_edges)
	(begin
		(define aliases (join_order_plan_aliases plan))
		(define internal_edges (filter regular_edges (lambda (edge)
			(and (contains? aliases (nth edge 0)) (contains? aliases (nth edge 1))))))
		(>= (count internal_edges) (count aliases)))))

(define join_order_subtree_has_hyperedge? (lambda (plan predicates)
	(begin
		(define aliases (join_order_plan_aliases plan))
		(reduce predicates (lambda (found predicate)
			(or found
				(and (> (count (join_order_pred_aliases predicate)) 2)
					(join_order_set_subset? (join_order_pred_aliases predicate) aliases)))) false))))

(define join_order_subtree_needs_exact_dp? (lambda (plan regular_edges predicates)
	(or (join_order_subtree_has_regular_cycle? plan regular_edges)
		(join_order_subtree_has_hyperedge? plan predicates))))

(define join_order_expensive_subtree (lambda (plan parent_size limit regular_edges predicates)
	(if (or (nil? plan) (join_order_plan_atomic? plan)
		(equal? (join_order_plan_size plan) 1))
		nil
		(begin
			(define own (if (and (<= (join_order_plan_size plan) limit)
				(and (> parent_size limit)
					(join_order_subtree_needs_exact_dp? plan regular_edges predicates))) plan nil))
			(define left (join_order_expensive_subtree
				(join_order_plan_left plan) (join_order_plan_size plan) limit regular_edges predicates))
			(define right (join_order_expensive_subtree
				(join_order_plan_right plan) (join_order_plan_size plan) limit regular_edges predicates))
			(reduce (list own left right) (lambda (best candidate)
				(if (and (not (nil? candidate))
					(or (nil? best) (> (join_order_plan_cost candidate) (join_order_plan_cost best))))
					candidate best)) nil)))))

(define join_order_replace_subtree (lambda (universe predicates plan target replacement required_drivers)
	(if (equal? plan target)
		replacement
		(if (nil? (join_order_plan_left plan))
			plan
			(join_order_join_plan universe predicates
				(join_order_replace_subtree universe predicates (join_order_plan_left plan) target replacement required_drivers)
				(join_order_replace_subtree universe predicates (join_order_plan_right plan) target replacement required_drivers))))))

(define join_order_goo_dp_loop (lambda (nodes aliases predicates regular_edges plan budget used required_drivers)
	(if (<= budget 0)
		(list plan used)
		(begin
			/* The global greedy tree composes independent connected arms. Exact
			DP is deliberately confined to small connected subtrees, which are
			then marked atomic and behave as the paper's meta-nodes. */
			(define limit 10)
			(define target (join_order_expensive_subtree plan
				(+ (join_order_plan_size plan) 1) limit regular_edges predicates))
			(if (nil? target)
				(list plan used)
				(begin
					(define optimized (join_order_dphyp_budgeted nodes
						(join_order_plan_aliases target) predicates budget required_drivers))
					(define replacement (car optimized))
					(define entries (cadr optimized))
					(define accepted (and (not (nil? replacement))
						(< (join_order_plan_cost replacement) (join_order_plan_cost target))))
					(define final_replacement (join_order_plan_with_atomic
						(if accepted replacement target) true))
					(join_order_goo_dp_loop nodes aliases predicates regular_edges
						(join_order_replace_subtree aliases predicates plan target final_replacement required_drivers)
						(- budget entries) (+ used entries) required_drivers))))))))

(define join_order_goo_dp (lambda (nodes aliases predicates _hypergraph required_drivers)
	(join_order_goo_dp_loop nodes aliases predicates
		(join_order_regular_edges aliases predicates)
		(join_order_goo nodes aliases predicates required_drivers) 10000 0 required_drivers)))

(define join_order_arm_dp (lambda (nodes aliases predicates required_drivers)
	(begin
		(define regular_edges (join_order_regular_edges aliases predicates))
		(define plan (join_order_arm_plan
			nodes aliases predicates regular_edges required_drivers))
		/* Multi-parent outer dependencies cannot be represented as independent
		arms. The ordinary hypergraph-aware composer remains the correctness path
		when the rooted construction cannot consume every pending boundary. */
		(if (or (nil? plan) (not (equal? (join_order_plan_size plan) (count aliases))))
			(join_order_goo_dp nodes aliases predicates true required_drivers)
			/* A connected regular graph with fewer edges than vertices is acyclic.
			There is no coupled subset for exact DP to improve, so avoid even walking
			the plan and rescanning its edges. */
			(if (< (count regular_edges) (count aliases))
				(list plan 0)
				(join_order_goo_dp_loop nodes aliases predicates regular_edges
					plan 10000 0 required_drivers))))))

(define join_order_local_predicates_for_alias (lambda (predicates alias)
	(filter predicates (lambda (predicate)
		(and (not (nil? (join_order_pred_origin predicate)))
			(and (not (equal? (join_order_pred_origin predicate) (quote outer-on)))
				(and (nil? (join_order_pred_barrier_owner predicate))
					(equal? (join_order_pred_aliases predicate) (list alias)))))))))

(define join_order_predicate_owned_by_barrier? (lambda (predicate kind right)
	(begin
		(define owner (join_order_pred_barrier_owner predicate))
		(and (not (nil? owner))
			(and (equal? kind (quote left-outer))
				(equal? owner (join_optimizer_tree_first_alias right)))))))

(define join_order_tree_with_predicates (lambda (tree predicates)
	(match tree
		((symbol join-leaf) alias) (list (quote join-leaf) alias
			(join_order_local_predicates_for_alias predicates alias))
		((quote join-leaf) alias) (list (quote join-leaf) alias
			(join_order_local_predicates_for_alias predicates alias))
		((symbol join-leaf) alias _predicates) (list (quote join-leaf) alias
			(join_order_local_predicates_for_alias predicates alias))
		((quote join-leaf) alias _predicates) (list (quote join-leaf) alias
			(join_order_local_predicates_for_alias predicates alias))
		((symbol join-node) kind left right _predicates)
		(begin
			(define left_aliases (join_optimizer_tree_aliases left))
			(define right_aliases (join_optimizer_tree_aliases right))
			(define combined (merge_unique (list left_aliases right_aliases)))
			(list (quote join-node) kind
				(join_order_tree_with_predicates left predicates)
				(join_order_tree_with_predicates right predicates)
				(filter predicates (lambda (predicate)
					(and (not (nil? (join_order_pred_origin predicate)))
						(or (join_order_predicate_crosses_in? predicate
							left_aliases right_aliases combined)
							(join_order_predicate_owned_by_barrier? predicate kind right)))))))
		((quote join-node) kind left right _predicates)
		(join_order_tree_with_predicates
			(list (quote join-node) kind left right '()) predicates)
		_ (neumann_fail "join_reorder" "malformed optimized join tree"))))

(define join_order_plan_inputs_complete? (lambda (plan)
	(and (not (nil? plan)) (not (join_order_plan_pending_outer? plan))
		(empty_list? (join_order_plan_pending_requirements plan)))))

(define join_order_result (lambda (strategy plan entries predicates)
	(begin
		(if (join_order_plan_inputs_complete? plan) true
			(neumann_fail "join_reorder" "complete join plan retains unresolved input requirements"))
		/* Compile work is reported separately from execution work but participates
		in the displayed total. The state calibration is intentionally generic and
		does not affect execution-plan comparison. */
		(define cost_components (planner_cost_add
			(join_order_plan_cost_domain plan)
			(planner_cost 0 0 0 0 0 0 0 (* entries 50000) 0 0.5)
			(join_order_plan_cardinality plan) 0.5))
		(list
			(list (quote strategy) strategy)
			(list (quote tree) (join_order_tree_with_predicates (join_order_plan_tree plan) predicates))
			(list (quote order) (join_order_plan_aliases plan))
			(list (quote cost) (join_order_plan_cost plan))
			(list (quote cardinality) (join_order_plan_cardinality plan))
			(list (quote cost_components) cost_components)
			(list (quote dp_entries) entries)))))

(define join_order_choose_strategy (lambda (alias_count hypergraph connected_over_budget)
	(if (and (<= alias_count 100) (not connected_over_budget))
		(quote dphyp)
		(if hypergraph (quote goo-dphyp) (quote decomposed-dphyp)))))

(define planner_parameterized_costing? (lambda (planning_session)
	(begin
		(define planning_session (planner_effective_session planning_session))
		(and (not (nil? planning_session))
			(or (equal? (planning_session "__memcp_queryplan_parameter_mode") "generic")
				(equal? (planning_session "__memcp_queryplan_parameter_mode") "parameterized"))))))

(define planner_record_table_statistics_guards (lambda (sources planning_session tx)
	(if (planner_parameterized_costing? planning_session) nil
	(reduce (filter sources source_is_native_table?) (lambda (_ src)
		(begin
				(define table_value (table (source_schema src) false (source_storage_relation src) false tx))
			(define table_expr
					(source_native_table_expr src (quote tx)))
			(planner_record_statistics_dependency
					table_expr (table_planner_statistics table_value) planning_session))) nil))))

/* Cardinality-only physical decisions must not depend on unrelated columns
or their NDV. Canonical caches can add aggregate columns while retaining the
same row domain; that publication does not change a scan multiplicity. */
(define planner_record_source_row_count_guard (lambda (src rows planning_session)
	(planner_record_guard_condition
		(list (quote equal?)
			(list (quote planner_source_row_count) (list (quote quote) src))
			rows) planning_session "cost")))

(define planner_table_statistics_aliases (lambda (sources)
	(map (filter sources source_is_native_table?) source_alias)))

/* Table dependencies cover rebuild statistics; individual metadata reads guard
their own bound filter estimates instead of invalidating on unrelated learning.
Guard cost inputs, not the SQL values used only to obtain those inputs. Exact
value guards remain necessary for sampled or executable specialization. */
(define join_order_record_cost_dependencies (lambda (sources nodes predicates planning_session tx) (if (planner_parameterized_costing? planning_session) nil (begin (planner_record_table_statistics_guards sources planning_session tx) (define table_aliases (planner_table_statistics_aliases sources)) (reduce nodes (lambda (_ node) (if (contains? table_aliases (car node)) nil (planner_record_guard_condition (list (quote equal?) (if (> (count node) 2) (nth node 2) (cadr node)) (cadr node)) planning_session "cost"))) nil) (reduce predicates (lambda (_ predicate) (begin (planner_record_guard_condition (list (quote equal?) (join_order_pred_selectivity_expr predicate) (join_order_pred_selectivity predicate)) planning_session "cost"))) nil)))))

/* Every subset containing one vertex and any selection of its regular-edge
neighbors is connected. A degree d therefore proves at least 2^d connected
subsets without materializing them. */
(define join_order_degree_exceeds_budget? (lambda (degree budget)
	(if (<= degree 0)
		false
		(if (< budget 2)
			true
			(join_order_degree_exceeds_budget? (- degree 1) (/ budget 2))))))

(define join_order_regular_neighbors (lambda (edges alias)
	(map
		(filter edges (lambda (edge)
			(or (equal? (nth edge 0) alias) (equal? (nth edge 1) alias))))
		(lambda (edge)
			(if (equal? (nth edge 0) alias) (nth edge 1) (nth edge 0))))))

(define join_order_degree_index (lambda (edges)
	(reduce edges (lambda (degrees edge)
		(set_assoc
			(set_assoc degrees (nth edge 0) (+ (get_assoc degrees (nth edge 0) 0) 1))
			(nth edge 1) (+ (get_assoc degrees (nth edge 1) 0) 1))) '())))

(define join_order_degree_proves_budget_overflow? (lambda (aliases edges budget)
	(begin
		(define degrees (join_order_degree_index edges))
		(reduce aliases (lambda (proven alias)
			(or proven (join_order_degree_exceeds_budget?
				(get_assoc degrees alias 0) budget))) false))))

(define join_order_ordered_completion (lambda (predicates ordered remaining)
	(if (empty_list? remaining)
		ordered
		(begin
			(define next (coalesceNil
				(find remaining (lambda (alias)
					(join_order_connected? predicates ordered (list alias))) nil)
				(car remaining)))
			(join_order_ordered_completion predicates
				(append ordered next)
				(filter remaining (lambda (alias) (not (equal? alias next)))))))))

(define join_order_plan_for_alias_order (lambda (nodes universe predicates aliases)
	(match aliases
		(cons alias rest) (reduce rest (lambda (plan next_alias)
			(join_order_join_plan universe predicates plan
				(join_order_leaf_plan (join_order_find_node nodes next_alias))))
			(join_order_leaf_plan (join_order_find_node nodes alias)))
		_ nil)))

(define join_order_required_property_plan (lambda (nodes aliases predicates required_property)
	(begin
		(define ordered_aliases (join_order_required_aliases required_property))
		(if (empty_list? ordered_aliases)
			nil
			(begin
				(define remaining (filter aliases (lambda (alias)
					(not (contains? ordered_aliases alias)))))
				(join_order_plan_for_alias_order nodes aliases predicates
					(join_order_ordered_completion predicates ordered_aliases remaining)))))))

/* Connected subsets are the dominant retained state of DPHyp. Keeping this
budget below the measured compile-time cliff makes the exact search predictable;
the fallback still evaluates the same execution-cost function. */
(define join_order_dp_state_budget (lambda ()
	(begin
		(define configured (settings "JoinReorderDPBudget"))
		(if (> configured 0) configured 256))))

/* Independent guaranteed singletons, and 0:1 nullable lookups without a
post-extension filter, have a cost-equivalent relative order: neither shape can
multiply its preserved input. Build those proven trees directly instead of
running DP over a wide projection-only graph. */
(define join_order_functional_relations_plan (lambda (nodes aliases raw_predicates predicates required_drivers)
	(begin
		(define all_singletons (and (not (empty_list? nodes))
			(and (empty_list? raw_predicates)
				(reduce nodes (lambda (valid node)
					(and valid
						(and (equal? (join_order_node_kind node) (quote inner))
							(join_order_node_guaranteed_singleton? node)))) true))))
		(define inner_nodes (filter nodes (lambda (node)
			(equal? (join_order_node_kind node) (quote inner)))))
		(define driver (if (single_source? inner_nodes) (car inner_nodes) nil))
		(define driver_aliases (if (nil? driver) '() (list (car driver))))
		(define nullable_nodes (filter nodes (lambda (node)
			(equal? (join_order_node_kind node) (quote left-outer)))))
		(define no_nullable_post_filter (reduce raw_predicates (lambda (valid predicate)
			(and valid (nil? (join_order_pred_barrier_owner predicate)))) true))
		(define functional (and (not (nil? driver))
			(and (equal? (+ 1 (count nullable_nodes)) (count nodes))
				(and (or no_nullable_post_filter (equal? (count nodes) 2))
					(reduce nullable_nodes (lambda (valid node)
						(and valid
							(and (equal? (join_order_node_max_rows_per_driver node) 1)
								(join_order_set_subset?
									(join_order_node_requirements node)
									driver_aliases)))) true)))))
		(if all_singletons
			(begin
				(define plan (join_order_plan_for_alias_order nodes aliases predicates aliases))
				(if (join_order_plan_satisfies_driver_property? plan required_drivers) plan nil))
			(if functional
				(begin
					(define ordered_aliases (cons (car driver)
						(filter aliases (lambda (alias) (not (equal? alias (car driver)))))))
					(define plan (join_order_plan_for_alias_order nodes aliases predicates ordered_aliases))
					(if (join_order_plan_satisfies_driver_property? plan required_drivers) plan nil))
				nil)))))

(define join_order_adaptive (lambda (sources nodes raw_predicates required_drivers planning_session tx)
	(begin
		(define aliases (map nodes car))
		/* Non-inner join constraints are hypergraph constraints even when their ON
		predicate happens to mention only two aliases. Linearized DP cannot encode
		the pending preserved-side requirement, so route an over-budget outer-join
		graph through the paper's hypergraph-aware GOO-DPHyp path. */
		(define predicate_hypergraph (join_order_hypergraph? raw_predicates))
		(define hypergraph (or predicate_hypergraph
			(join_order_has_outer_barriers? nodes)))
		(define predicates (join_order_prepare_predicates aliases raw_predicates))
		(define functional_relation_plan
			(join_order_functional_relations_plan
				nodes aliases raw_predicates predicates required_drivers))
		(define regular_edges (join_order_regular_edges aliases predicates))
		(define state_budget (join_order_dp_state_budget))
		(define connected_count (if (not (nil? functional_relation_plan))
			(list '() false)
			(if (<= (count aliases) 100)
				(if (join_order_degree_proves_budget_overflow? aliases regular_edges state_budget)
					(list '() true)
					(join_order_enumerate_connected aliases predicates state_budget))
				(list '() true))))
		(define strategy (join_order_choose_strategy
			(count aliases) predicate_hypergraph (cadr connected_count)))
		(define exact (equal? strategy (quote dphyp)))
		/* An ordered native driver followed by one dependent 0:1 projection
		has exactly one legal order. No statistic can change that order.
		Physical alternatives retain their own guards. EXPLAIN still tracks
		all displayed estimates, including runtime column publications. */
		(define fixed_order (and (not (nil? functional_relation_plan))
			(equal? (count sources) 2)
			(source_is_native_table? (car sources))
			(source_is_stage_output? (cadr sources))
			(source_outer? (cadr sources))
			(expression_equal? required_drivers (list (source_alias (car sources))))
			(expression_equal? (join_order_node_requirements (cadr nodes)) required_drivers)
			(equal? (join_order_node_max_rows_per_driver (cadr nodes)) 1)
			(reduce raw_predicates (lambda (ok predicate)
				(and ok (expression_equal? (join_order_pred_origin predicate) 'outer-on))) true)))
		(define guard_session (planner_effective_session planning_session))
		(if (or (not fixed_order) (if (nil? guard_session) false
			(guard_session "__memcp_queryplan_diagnostic_statistics")))
			(join_order_record_cost_dependencies sources nodes predicates planning_session tx) nil)
		(define result (if (not (nil? functional_relation_plan))
			(list functional_relation_plan (- (count aliases) 1))
			(if exact
				(join_order_dphyp_connected nodes aliases predicates (car connected_count) required_drivers)
				(if (equal? strategy (quote decomposed-dphyp))
					(join_order_arm_dp nodes aliases predicates required_drivers)
					(join_order_goo_dp nodes aliases predicates hypergraph required_drivers)))))
		(define result (if (join_order_plan_inputs_complete? (car result)) result (list nil (cadr result))))
		(define result_plan (car result))
		/* One cheapest state per alias set is sufficient for inner joins, but a
		LEFT boundary adds a pending-null-extension property. The cheapest state
		can therefore be a dead end even though the original logical source order
		is valid. Keep that order as the general correctness completion; operator
		selection and all successfully reorderable plans remain cost based. */
		(define source_order_plan (if (nil? result_plan)
			(join_order_plan_for_alias_order nodes aliases predicates aliases)
			nil))
		(define forced_order_plan (if (or (nil? result_plan)
			(not (join_order_plan_satisfies_driver_property? result_plan required_drivers)))
			(join_order_required_property_plan nodes aliases predicates required_drivers)
			nil))
		(define completion_plan (if (and (join_order_plan_inputs_complete? forced_order_plan)
			(join_order_plan_satisfies_driver_property? forced_order_plan required_drivers))
			forced_order_plan
			(if (and (join_order_plan_inputs_complete? source_order_plan)
				(join_order_plan_satisfies_driver_property? source_order_plan required_drivers))
				source_order_plan nil)))
		(define selected (if (nil? completion_plan) result
			(list completion_plan (+ (cadr result) 1))))
		(define pipeline_result (if (or (not (number? (join_order_pipeline_width required_drivers)))
			(cadr connected_count))
			(list nil 0)
			(join_order_pipeline_candidate nodes aliases predicates
				(car connected_count) required_drivers)))
		(define pipeline_plan (car pipeline_result))
		(define pipeline_cost (if (nil? pipeline_plan) nil
			(join_order_pipeline_cost nodes pipeline_plan
				(join_order_pipeline_width required_drivers))))
		(define pipeline_wins (and (join_order_plan_inputs_complete? pipeline_plan)
			(and (join_order_plan_satisfies_driver_property? pipeline_plan required_drivers)
				(or (nil? (car selected))
					(planner_cost_better? pipeline_cost
						(join_order_plan_cost_domain (car selected)))))))
		(define chosen_plan (if pipeline_wins
			(join_order_plan_with_cost pipeline_plan pipeline_cost) (car selected)))
		(define chosen_entries (+ (cadr selected)
			(if pipeline_wins (cadr pipeline_result) 0)))
		/* An ordered search is one delivery alternative. An unavailable
		property leaves the unrestricted join and final native sort eligible. */
		(if (nil? chosen_plan)
			(if (or (not (empty_list? (join_order_required_drivers required_drivers)))
				(not (empty_list? (join_order_required_aliases required_drivers)))) nil
				(neumann_fail "join_reorder" (concat "SCM join ordering could not construct a connected plan: " (string (list nodes predicates result)))))
			(if (not (join_order_plan_satisfies_driver_property? chosen_plan required_drivers))
				nil
				(join_order_result (if (not (nil? functional_relation_plan))
					(quote functional-relations)
					(if pipeline_wins (quote pipeline-left-deep)
						(if (nil? completion_plan) strategy
							(if (equal? completion_plan forced_order_plan)
								(quote ordered-property) (quote source-order-completion)))))
					chosen_plan chosen_entries predicates)))))))

(define make_join_optimizer_leaf (lambda (alias)
	(list (quote join-leaf) alias '())))

(define make_join_optimizer_node (lambda (kind left right predicates)
	(list (quote join-node) kind left right (coalesceNil predicates '()))))

(define join_optimizer_source_predicates (lambda (aliases src)
	(begin
		(define predicate (coalesceNil (source_join_expr src) true))
		(if (equal? predicate true)
			'()
			(map (split_and_terms predicate) (lambda (term)
				(list
					(merge_unique (list
						(join_hypergraph_expr_aliases (car aliases) aliases term)
						(list (source_alias src))))
					1
					(if (source_outer? src) (quote outer-on) (quote inner-on))
					(source_alias src)
					term)))))))

(define join_optimizer_source_join_kind (lambda (src)
	(if (source_outer? src) (quote left-outer) (quote inner))))

(define join_optimizer_left_deep_tree (lambda (sources)
	(match sources
		(cons src rest)
		(reduce rest (lambda (tree next_src)
			(make_join_optimizer_node (join_optimizer_source_join_kind next_src)
				tree (make_join_optimizer_leaf (source_alias next_src))
				(join_optimizer_source_predicates (source_aliases sources) next_src)))
			(make_join_optimizer_leaf (source_alias src)))
		_ nil)))

(define join_optimizer_tree_aliases (lambda (tree)
	(match tree
		((symbol join-leaf) alias) (list alias)
		((quote join-leaf) alias) (list alias)
		((symbol join-leaf) alias _predicates) (list alias)
		((quote join-leaf) alias _predicates) (list alias)
		((symbol join-node) _kind left right _predicates) (merge (list
			(join_optimizer_tree_aliases left)
			(join_optimizer_tree_aliases right)))
		((quote join-node) _kind left right _predicates) (merge (list
			(join_optimizer_tree_aliases left)
			(join_optimizer_tree_aliases right)))
		_ (neumann_fail "join_reorder" "malformed logical join plan"))))

(define join_optimizer_tree_first_alias (lambda (tree)
	(match tree
		((symbol join-leaf) alias) alias
		((quote join-leaf) alias) alias
		((symbol join-leaf) alias _predicates) alias
		((quote join-leaf) alias _predicates) alias
		((symbol join-node) _kind left _right _predicates) (join_optimizer_tree_first_alias left)
		((quote join-node) _kind left _right _predicates) (join_optimizer_tree_first_alias left)
		_ (neumann_fail "join_reorder" "malformed logical join plan"))))

(define join_optimizer_tree_predicates (lambda (tree)
	(match tree
		((symbol join-leaf) _alias) '()
		((quote join-leaf) _alias) '()
		((symbol join-leaf) _alias predicates) predicates
		((quote join-leaf) _alias predicates) predicates
		((symbol join-node) _kind left right predicates) (merge (list
			(join_optimizer_tree_predicates left)
			(join_optimizer_tree_predicates right)
			predicates))
		((quote join-node) kind left right predicates)
		(join_optimizer_tree_predicates
			(make_join_optimizer_node kind left right predicates))
		_ (neumann_fail "join_reorder" "malformed logical join plan"))))

/* A relation extracted from a selected join keeps that tree's shape and
predicate placement, but only the predicates which define the extracted relation.
In particular, query-local filters cannot narrow a reusable intermediate. */
(define join_optimizer_tree_project_predicates (lambda (tree expressions)
	(begin
		(define retained (lambda (predicates)
			(filter predicates (lambda (predicate)
				(contains? expressions (join_order_pred_expr predicate))))))
		(match tree
			((symbol join-leaf) alias) tree
			((quote join-leaf) alias) tree
			((symbol join-leaf) alias predicates)
			(list (quote join-leaf) alias (retained predicates))
			((quote join-leaf) alias predicates)
			(list (quote join-leaf) alias (retained predicates))
			((symbol join-node) kind left right predicates)
			(make_join_optimizer_node kind
				(join_optimizer_tree_project_predicates left expressions)
				(join_optimizer_tree_project_predicates right expressions)
				(retained predicates))
			((quote join-node) kind left right predicates)
			(make_join_optimizer_node kind
				(join_optimizer_tree_project_predicates left expressions)
				(join_optimizer_tree_project_predicates right expressions)
				(retained predicates))
			_ (neumann_fail "build_queryplan" "malformed logical join plan while projecting predicates")))))

(define join_optimizer_leaf_predicates (lambda (leaf)
	(match leaf
		((symbol join-leaf) _alias) '()
		((quote join-leaf) _alias) '()
		((symbol join-leaf) _alias predicates) predicates
		((quote join-leaf) _alias predicates) predicates
		_ (neumann_fail "build_queryplan" "expected a logical join leaf"))))

(define join_optimizer_node_condition (lambda (predicates)
	(combine_where_terms
		(map (filter (coalesceNil predicates '()) (lambda (predicate)
			(not (equal? (join_order_pred_origin predicate) (quote outer-on)))))
			join_order_pred_expr)
		true)))

(define condition_without_join_tree_predicates (lambda (condition tree)
	(begin
		(define owned_exprs (map (filter (join_optimizer_tree_predicates tree)
			(lambda (predicate)
				(not (equal? (join_order_pred_origin predicate) (quote outer-on)))))
			join_order_pred_expr))
		(combine_where_terms
			(filter (split_and_terms (coalesceNil condition true))
				(lambda (term) (not (contains? owned_exprs term))))
			true))))

(define join_optimizer_tree_without_aliases_with_aliases (lambda (tree removed_aliases)
	(if (nil? tree) (list nil '())
		(match tree
			((symbol join-leaf) alias) (if (contains? removed_aliases alias) (list nil '()) (list tree (list alias)))
			((quote join-leaf) alias) (if (contains? removed_aliases alias) (list nil '()) (list tree (list alias)))
			((symbol join-leaf) alias _predicates) (if (contains? removed_aliases alias) (list nil '()) (list tree (list alias)))
			((quote join-leaf) alias _predicates) (if (contains? removed_aliases alias) (list nil '()) (list tree (list alias)))
			((symbol join-node) kind left right predicates)
			(begin
				(define left_result (join_optimizer_tree_without_aliases_with_aliases left removed_aliases))
				(define right_result (join_optimizer_tree_without_aliases_with_aliases right removed_aliases))
				(define kept_left (car left_result))
				(define kept_right (car right_result))
				(if (nil? kept_left) right_result
					(if (nil? kept_right) left_result
						(begin
							(define kept_aliases (merge (list (cadr left_result) (cadr right_result))))
							(list
								(make_join_optimizer_node kind kept_left kept_right
									(filter predicates (lambda (predicate)
										(join_optimizer_alias_subset?
											(join_order_pred_aliases predicate) kept_aliases))))
								kept_aliases)))))
			((quote join-node) kind left right predicates)
			(join_optimizer_tree_without_aliases_with_aliases
				(make_join_optimizer_node kind left right predicates) removed_aliases)
			_ (neumann_fail "build_queryplan" "malformed logical join plan while removing consumed sources")))))

(define join_optimizer_tree_without_aliases (lambda (tree removed_aliases)
	(car (join_optimizer_tree_without_aliases_with_aliases tree removed_aliases))))

(define join_optimizer_facts_without_aliases (lambda (facts removed_aliases)
	(begin
		(define tree (qassoc_get facts (quote join_plan) nil))
		(if (or (nil? tree) (empty_list? removed_aliases))
			facts
			(qassoc_set facts (quote join_plan)
				(join_optimizer_tree_without_aliases tree removed_aliases))))))

/* Physical lowering consumes the logical tree structurally. The query-block
source list remains the semantic catalog and is used only for alias resolution. */
(define physical_join_tree? (lambda (tree)
	(match tree
		((symbol join-leaf) _alias) true
		((quote join-leaf) _alias) true
		((symbol join-leaf) _alias _predicates) true
		((quote join-leaf) _alias _predicates) true
		((symbol join-node) _kind _left _right _predicates) true
		((quote join-node) _kind _left _right _predicates) true
		_ false)))

(define physical_join_leaf_source (lambda (catalog leaf)
	(begin
		(define alias (match leaf
			((symbol join-leaf) value) value
			((quote join-leaf) value) value
			((symbol join-leaf) value _predicates) value
			((quote join-leaf) value _predicates) value
			_ (neumann_fail "build_queryplan" "expected a logical join leaf")))
		(define src (join_optimizer_source_by_alias catalog alias))
		(if (nil? src)
			(neumann_fail "build_queryplan" "join tree leaf references an unknown source")
			src))))

(define physical_join_plan_for_sources (lambda (sources)
	(if (physical_join_tree? sources) sources (join_optimizer_left_deep_tree sources))))

/* CONTRACT: join_plan is authoritative whenever present. Logical join search
publishes a tree covering its source catalog exactly once, with all predicates
placed and null-extension boundaries intact. A source-consuming transformation
must update that tree at its owning boundary; a consumer never repairs it from
catalog order. Blocks without a selected tree (trivial and synthetic physical
blocks) retain their declared semantic order through a left-deep tree.

Lookup does not traverse sources or tree. Coverage is a producer obligation
exercised by planner tests, not an execution-time validation or fallback. */
(define query_block_join_plan (lambda (block sources)
	(coalesceNil (qassoc_get (qb_facts block) (quote join_plan) nil)
		(physical_join_plan_for_sources sources))))

/* CONTRACT: a membership stage owns its measured cardinalities and complete
logical domain. The stage owns the number of rows examined before its predicate.
A consuming LIMIT counts accepted output rows and cannot replace that work
with the page size. The block supplies only facts absent from this stage.
Only the explicit cost interface is copied, never request sessions, transaction
handles, join trees or another block's stage catalog. Operator defaults belong
to the cost model, not to an adapter that overwrites unknown values. */
(define physical_membership_requirement_stage (lambda (stage facts)
	/* A probe embeds its own selected stage. Planning the block's stage
	catalog does not update that copy. Resolve requirements in its nested
	query or UNION under each child's own facts before attaching probe cost. */
	(group_stage_with_facts
		(if (or (query_block? (gs_input stage)) (union_block? (gs_input stage)))
			(apply_join_optimizer_plan_stage stage) stage)
		(merge (list
			(list (list (quote physical_membership_requirement)
				(not (nil? (qassoc_get facts (quote membership_stage_id)
					(qassoc_get (gs_facts stage) (quote membership_stage_id) nil))))))
			(gs_facts stage)
			(filter facts (lambda (fact)
				(contains? '("membership_stage_id"
					"membership_consumer" "membership_candidate_input_rows" "membership_candidate_estimated_rows" "membership_candidate_matching_rows"
					"membership_candidate_estimate_capped" "membership_candidate_estimate_input" "membership_candidate_estimate_sampled" "membership_candidate_estimate_population"
					"membership_candidate_estimate_coverage" "membership_candidate_scan_invocations" "membership_candidate_filter_columns" "membership_candidate_map_columns"
					"membership_candidate_cache_map_columns" "membership_candidate_cache_backed" "membership_candidate_expression_operations" "membership_candidate_expression_depth"
					"membership_candidate_index_filter_rows" "membership_candidate_broad_text_match_rows" "membership_candidate_broad_text_match_bytes" "membership_candidate_filter_value_rows"
					"membership_candidate_expression_operation_rows" "membership_driver_rows" "membership_driver_input_rows" "membership_driver_scan_invocations"
					"membership_driver_filter_columns" "membership_driver_map_columns" "membership_driver_expression_operations" "membership_driver_expression_depth"
					"membership_selectivity_class" "membership_driver_alternative" "membership_order_limit_driver" "membership_order_limit"
					"membership_order_offset" "reuse"
				) (string (car fact))))))))))

(define physicalize_membership_requirement_expr_using (lambda (expr facts)
	(match expr
		((symbol membership_requirement_probe) stage probe)
		(list (quote driver_membership_probe)
			(physical_membership_requirement_stage stage facts) probe)
		((quote membership_requirement_probe) stage probe)
		(list (quote driver_membership_probe)
			(physical_membership_requirement_stage stage facts) probe)
		(cons head tail) (cons
			(physicalize_membership_requirement_expr_using head facts)
			(map tail (lambda (item)
				(physicalize_membership_requirement_expr_using item facts))))
		_ expr)))

(define physicalize_membership_requirement_expr (lambda (expr)
	(physicalize_membership_requirement_expr_using expr '())))

(define physicalize_membership_requirement_source_using (lambda (src facts)
	(source_with_join_expr src
		(physicalize_membership_requirement_expr_using (source_join_expr src) facts))))

(define apply_join_optimizer_plan_node (lambda (node)
	(if (query_block? node)
		(begin
			(define physical_sources (map (qb_sources node) (lambda (src)
				(begin
					(define relation (source_relation src))
					(if (or (query_block? relation) (union_block? relation))
						(source_with_relation src (apply_join_optimizer_plan_node relation))
						src)))))
			(define physical_planned (query_block_with_physical_requirement_facts node))
			(define physical_stages (map (qb_stages physical_planned) apply_join_optimizer_plan_stage))
			(define requirement (qassoc_get (qb_facts physical_planned) (quote membership_requirement) nil))
			/* Reorder attaches the requirement to the query block which owns every
			membership_requirement_probe. Nested blocks and stages recurse separately.
			Keep the ordinary query expressions structurally shared instead of walking
			and rebuilding the complete block when there is no physical choice here. */
			(if (nil? requirement)
				(make_query_block
					(qb_schema physical_planned) physical_sources
					(qb_fields physical_planned) (qb_where physical_planned)
					(qb_group physical_planned) (qb_having physical_planned)
					(qb_order physical_planned) (qb_limit physical_planned)
					(qb_offset physical_planned) (qb_hidden physical_planned)
					physical_stages (qb_facts physical_planned))
				(begin
					(define physical_consumer (if (query_block_has_aggregates? physical_planned)
						(quote aggregate)
						(if (query_limit_active? (qb_offset physical_planned) (qb_limit physical_planned))
							(quote order_limit)
							(quote filter))))
					(define local_driver_rows (if (equal? physical_consumer (quote order_limit))
						(probe_limit_work_rows (qb_limit physical_planned)
							(planner_context_session (qb_facts physical_planned)))
						(qassoc_get (qb_facts physical_planned) (quote membership_driver_rows) nil)))
					(define physical_facts (merge (list
						(list (list (quote membership_consumer) physical_consumer))
						(if (nil? local_driver_rows) '()
							(list (list (quote membership_driver_rows) local_driver_rows)))
						(qb_facts physical_planned))))
					(make_query_block
						(qb_schema physical_planned)
						(map physical_sources (lambda (src)
							(physicalize_membership_requirement_source_using src physical_facts)))
						(physicalize_membership_requirement_expr_using (qb_fields physical_planned) physical_facts)
						(physicalize_membership_requirement_expr_using (qb_where physical_planned) physical_facts)
						(physicalize_membership_requirement_expr_using (qb_group physical_planned) physical_facts)
						(physicalize_membership_requirement_expr_using (qb_having physical_planned) physical_facts)
						(physicalize_membership_requirement_expr_using (qb_order physical_planned) physical_facts)
						(qb_limit physical_planned)
						(qb_offset physical_planned)
						(physicalize_membership_requirement_expr_using (qb_hidden physical_planned) physical_facts)
						physical_stages
						(physicalize_membership_requirement_expr_using physical_facts physical_facts)))))
		(if (union_block? node)
			(make_union_block
				(union_mode node)
				(map (union_branches node) apply_join_optimizer_plan_node)
				(union_order node)
				(union_limit node)
				(union_offset node)
				(union_facts node))
			node))))

(define apply_join_optimizer_plan_stage (lambda (stage)
	(if (group_stage? stage)
		(make_group_stage
			(gs_id stage)
			(apply_join_optimizer_plan_node (gs_input stage))
			(physicalize_membership_requirement_expr (gs_domain stage))
			(physicalize_membership_requirement_expr (gs_keys stage))
			(physicalize_membership_requirement_expr (gs_aggregates stage))
			(physicalize_membership_requirement_expr (gs_having stage))
			(physicalize_membership_requirement_expr (gs_output stage))
			(physicalize_membership_requirement_expr (gs_order stage))
			(gs_limit stage)
			(gs_offset stage)
			(gs_facts stage))
		stage)))

(define join_optimizer_plan_segment (lambda (stages relation_units all_sources segment default_alias graph required_drivers planning_session tx)
	(begin
		(define aliases (map segment source_alias))
		(define alias_index (join_hypergraph_alias_index aliases))
		(define predicates (join_optimizer_metadata_costed_predicates
			all_sources default_alias graph aliases planning_session))
		(define fixed_functional_pair (and (equal? (count segment) 2)
			(and (empty_list? required_drivers)
				(begin
					(define driver (nth segment 0))
					(define lookup (nth segment 1))
					(define lookup_stage (join_optimizer_source_stage stages lookup))
					(and (join_optimizer_inner_source? stages driver)
						(and (not (join_optimizer_inner_source? stages lookup))
							(and (group_stage? lookup_stage)
								(and (equal? (stage_result_max_rows_per_partition lookup_stage) 1)
									(join_order_set_subset?
										(join_optimizer_source_requirements stages relation_units
											segment default_alias alias_index lookup)
										(list (source_alias driver)))))))))))
		(define planned (join_order_adaptive segment
			(join_optimizer_metadata_nodes stages relation_units
				segment default_alias alias_index graph fixed_functional_pair planning_session)
			predicates
			required_drivers
			planning_session tx))
		(if (nil? planned) nil (qassoc_set planned (quote tree)
			(join_order_tree_with_predicates
				(qassoc_get planned (quote tree) nil)
				predicates))))))

(define join_optimizer_reorder_result (lambda (tree strategy dp_entries cost cardinality cost_components properties)
	(list tree strategy dp_entries cost cardinality cost_components properties)))

(define join_optimizer_required_order_aliases (lambda (sources default_alias order_items)
	(reduce (order_exprs order_items) (lambda (aliases expr)
		(merge_unique (list aliases
			(join_hypergraph_expr_aliases default_alias (source_aliases sources) expr)))) '())))

(define join_optimizer_source_column_constant_bound? (lambda (sources default_alias src col condition)
	(reduce (split_and_terms (coalesceNil condition true)) (lambda (found term)
		(if found
			true
			(match term
				'(op left right) (if (or (equal? op (quote equal?)) (equal? op (quote equal??)))
					(or
						(and (equal? (direct_column_name_for_alias src left) col)
							(empty_list? (join_hypergraph_expr_aliases
								default_alias (source_aliases sources) right)))
						(and (equal? (direct_column_name_for_alias src right) col)
							(empty_list? (join_hypergraph_expr_aliases
								default_alias (source_aliases sources) left))))
					false)
				_ false))) false)))

(define join_optimizer_source_constant_unique_point? (lambda (sources default_alias src condition)
	(if (not (source_is_base_table? src))
		false
		(reduce (source_storage_unique_key_sets src) (lambda (found key_cols)
			(or found (reduce key_cols (lambda (complete col)
				(and complete (join_optimizer_source_column_constant_bound?
					sources default_alias src col condition))) true))) false))))

(define join_optimizer_source_local_condition (lambda (graph src)
	(combine_where
		(source_join_expr src)
		(combine_where_terms
			(map (join_optimizer_local_predicates graph (source_alias src))
				(lambda (entry) (qassoc_get entry (quote predicate) true)))
			true))))

(define join_optimizer_constant_unique_order_prefix_aliases (lambda (sources default_alias graph stages)
	(map (filter sources (lambda (src)
		(and (join_optimizer_inner_source? stages src)
			(join_optimizer_source_constant_unique_point?
				sources default_alias src
				(join_optimizer_source_local_condition graph src)))))
		source_alias)))

(define join_optimizer_required_order_prefix (lambda (sources required_aliases condition stages prefix)
	(if (or (empty_list? sources)
		(or (empty_list? required_aliases)
			(equal? (source_alias (car sources)) (car required_aliases))))
		prefix
		(if (or
			(constant_scalar_or_presence_stage_output_source? stages (car sources))
			(join_optimizer_source_constant_unique_point? sources
				(source_alias (car sources)) (car sources)
				(combine_where condition (source_join_expr (car sources)))))
			(join_optimizer_required_order_prefix (cdr sources) required_aliases condition stages
				(append prefix (source_alias (car sources))))
			prefix))))

/* Keep one complete DPHyp result for every base-table driver which can realize
the required order. Combined ordered joins have directional work: the driver
brakes at LIMIT while every other input is prepared for joined lookup. A single
memo winner for a set of aliases would discard that physical property before
the lowerer can cost it. */
(define join_optimizer_ordered_source_rows (lambda (stage_catalog sources default_alias graph src planning_session tx)
	(begin
		(define base_rows (planner_source_row_count src))
		(define condition (join_optimizer_source_local_condition graph src))
		/* max(1, matches) is constant for a population of at most one. */
		(if (and (number? base_rows) (<= base_rows 1)) 1
			(begin
				/* The first observation for a predicate is immutable during planning.
				Request the bounded read before the fallback asks for metadata only. */
				(define estimate (if (and (number? base_rows) (not (equal? condition true)))
					(planner_source_filter_estimate src condition 512 tx planning_session) nil))
				(define fallback (join_optimizer_source_rows
					stage_catalog sources default_alias graph src planning_session))
				(max 1 (planner_estimated_matching_rows estimate base_rows fallback)))))))

(define join_optimizer_ordered_driver_work (lambda (sources base_row_catalog filtered_row_catalog planned target)
	(begin
		(define ordered_sources (join_optimizer_sources_for_order sources
			(join_optimizer_tree_aliases (qassoc_get planned (quote tree) nil))))
		(define base_rows (map ordered_sources (lambda (src)
			(qassoc_get base_row_catalog (source_alias src) 1))))
		(define driver_filtered_rows
			(qassoc_get filtered_row_catalog (source_alias (car ordered_sources)) (car base_rows)))
		(define driver_rows (planner_ordered_driver_rows_visited
			(car base_rows) driver_filtered_rows target))
		(define inner_rows (reduce (cdr base_rows) + 0))
		(define joined_rows (qassoc_get planned (quote cardinality) 1))
		(list (planner_scan_join_order_orientation_cost driver_rows inner_rows
			(count ordered_sources) target)
			driver_rows inner_rows joined_rows))))

(define join_optimizer_ordered_driver_candidate_better? (lambda (current candidate)
	(if (nil? current)
		true
		(planner_cost_better? (cadr candidate) (cadr current)))))

(define join_optimizer_plan_ordered_drivers (lambda (stage_catalog relation_units sources default_alias graph ordered_drivers target planning_session tx)
	(begin
		(define base_row_catalog (map sources (lambda (src)
			(list (source_alias src)
				(coalesceNil (planner_source_row_count src)
					(join_optimizer_source_rows stage_catalog sources default_alias graph src planning_session))))))
		(define filtered_row_catalog (map sources (lambda (src)
			(list (source_alias src)
				(join_optimizer_ordered_source_rows
					stage_catalog sources default_alias graph src planning_session tx)))))
		(reduce ordered_drivers (lambda (state driver)
			(begin
				(define planned (join_optimizer_plan_segment stage_catalog relation_units
					sources sources default_alias graph (list driver) planning_session tx))
				(if (nil? planned) state (begin
					(define work (join_optimizer_ordered_driver_work
						sources base_row_catalog filtered_row_catalog planned target))
					(define candidate (list planned (car work) driver))
					(list (if (join_optimizer_ordered_driver_candidate_better? (car state) candidate)
						candidate (car state))
						(append (cadr state) (list (list driver
							(qassoc_get (car work) (quote total_ns) nil)
							(nth work 1) (nth work 2) (nth work 3)))))))))
			(list nil '())))))

/* Streaming delivery can start with a proper ORDER prefix, then continue with
ordered keyed scans. A full-order driver is only one alternative. Re-estimate
these left-deep pipelines with the actual bound-key multiplicity: a complete
unique key yields at most one match; a partial key uses its published NDV.
Do not change the general join memo's cardinality or cap an unbound relation. */
(define join_optimizer_left_deep? (lambda (tree)
	(match tree
		'(join-leaf _alias _predicates) true
		'(join-node _kind left '(join-leaf _alias _predicates) _predicates)
		(join_optimizer_left_deep? left)
		_ false)))

(define join_optimizer_streaming_order_work (lambda (stages sources default_alias graph planned planning_session tx)
	(qassoc_get (join_optimizer_nested_scan_cost stages sources default_alias
		(join_optimizer_costed_predicates graph) planned planning_session tx)
		(quote total_ns) 0)))

(define join_optimizer_prefix_order_alternative (lambda (stages relation_units sources default_alias graph block planned planning_session tx)
	(if (or (empty_list? (qb_order block))
		(or (not (nil? (qb_limit block)))
			(not (reduce sources (lambda (found src)
				(or found (group_stage? (join_optimizer_source_stage stages src)))) false)))) planned
		(begin
			(define candidates (filter sources (lambda (src)
				(and (not (equal? (source_alias src)
					(join_optimizer_tree_first_alias (qassoc_get planned (quote tree) nil))))
					(and (join_optimizer_inner_source? stages src)
						(order_expr_belongs_to_source? src (car (car (qb_order block)))))))))
			(reduce candidates (lambda (best src)
				(begin
					(define candidate (join_optimizer_plan_segment stages relation_units sources sources
						default_alias graph (list (source_alias src)) planning_session tx))
					(if (nil? candidate) best (begin
						(define ordered (join_optimizer_sources_for_order sources
							(join_optimizer_tree_aliases (qassoc_get candidate (quote tree) nil))))
						(define eligible (and (join_optimizer_left_deep? (qassoc_get best (quote tree) nil))
							(and (join_optimizer_left_deep? (qassoc_get candidate (quote tree) nil))
								(order_items_follow_join_tree? ordered default_alias (qb_order block) stages
									(coalesceNil (qb_where block) true)))))
						(if (not eligible) best
							(begin
								(define candidate_work (join_optimizer_streaming_order_work stages sources default_alias graph candidate planning_session tx))
								(define best_work (join_optimizer_streaming_order_work stages sources default_alias graph best planning_session tx))
								(define selected (if (< candidate_work best_work) candidate best))
								(qassoc_set selected (quote streaming_order_costs)
									(append (qassoc_get best (quote streaming_order_costs) '())
										(list (list (join_optimizer_tree_first_alias (qassoc_get best (quote tree) nil)) best_work)
											(list (source_alias src) candidate_work)))))))))) planned)))))

/* An ORDER BY prefix is a useful property, not a mandatory join driver.
Compare its saved sort against an unrestricted join plus final materialization.
Both searches already register the same bounded statistics/parameter guards. */
(define join_optimizer_order_delivery (lambda (ordered unordered block)
	(if (nil? unordered) (list ordered nil)
		(begin
			(define rows (qassoc_get unordered (quote cardinality) 1))
			(define width (/ (count (qb_fields block)) 2))
			(define sort_work (* (count (qb_order block)) (membership_ordered_recset_sort_work rows)))
			/* Sorting introduces an additional ordered scan boundary. Charge its
			calibrated startup as well as tuple projection and comparisons. */
			(define sort_cost (planner_cost planner_membership_ordered_scan_invocation_ns
				(* rows width planner_membership_map_column_row_ns) 0 0 0
				(* sort_work planner_membership_ordered_recset_sort_unit_ns)
				(* rows width 8) 0 rows 0.5))
			(define unordered_ns (+ (qassoc_get unordered (quote cost) 0)
				(qassoc_get sort_cost (quote execution_ns) 0)))
			(define ordered_ns (if (nil? ordered) nil (qassoc_get ordered (quote cost) 0)))
			(define use_sort (or (nil? ordered) (< unordered_ns ordered_ns)))
			(define selected (if use_sort
				(qassoc_set (qassoc_set unordered (quote cost) unordered_ns) (quote cost_components)
					(planner_cost_add (qassoc_get unordered (quote cost_components) '()) sort_cost rows 0.5)) ordered))
			(list selected (list (list "chosen" (if use_sort "join_then_sort" "order_prefix"))
				(list "selection" (if (nil? ordered) "required" "cost")) (list "ordered_join_ns" ordered_ns)
				(list "unordered_join_ns" (qassoc_get unordered (quote cost) 0))
				(list "sort_ns" (qassoc_get sort_cost (quote execution_ns) 0))
				(list "sort_rows" rows) (list "sort_work" sort_work)))))))

(define text_access_candidate_size? (lambda (rows)
	(and (number? rows) (>= rows 1024))))

/* Join costing asks for metadata first and freezes that observation. For
local text access alternatives request the resident input before that read.
The physical choice then reuses the same observation. No arbitrary producer
or new sample may refine an already consumed estimate. */
(define observe_join_text_inputs (lambda (graph sources planning_session tx)
	(if (or (nil? planning_session) (nil? (planning_session "__memcp_queryplan_filter_observations"))) nil
		(map (qassoc_get graph 'locals '()) (lambda (entry) (begin
			(define term (qassoc_get entry 'predicate true))
			(if (expr_contains_text_match? term) (begin
				(define src (join_optimizer_source_by_alias sources (car (qassoc_get entry 'aliases '()))))
				(if (and (not (nil? src)) (source_is_native_table? src)
					(not (and (source_outer? src) (equal? (qassoc_get entry 'origin nil) 'where)))
					(text_access_candidate_size? (planner_source_row_count src)))
					(planner_source_filter_estimate src term 512 tx planning_session) nil)) nil)))))))

(define join_optimizer_reorder_sources (lambda (stage_catalog block graph planning_session tx)
	(begin
		(define sources (qb_sources block))
		(observe_join_text_inputs graph sources planning_session tx)
		(define segment sources)
		(define default_alias (qassoc_get (qb_facts block) (quote default_alias)
			(if (empty_list? sources) nil (source_alias (car sources)))))
		/* GROUP BY/DISTINCT materializes its own ordered result. Its input join is
		unordered, so do not impose the downstream ORDER BY on the join driver. */
		(define join_order_items (if (and (empty_list? (qb_group block))
			(not (query_block_has_aggregates? block)))
			(qb_order block) '()))
		/* ORDER BY is a required physical property, not a reason to retain SQL
		source order. Any source whose ordered scan can evaluate the complete
		expression -- including unique lookup/scalar-subscan columns -- is an
		eligible driver. Keeping that property in DP dominance prevents the later
		lowerer from materializing and sorting an intermediate relation. */
		(define ordered_drivers (if (empty_list? join_order_items)
			'()
			(map (filter sources (lambda (src)
				(and (join_optimizer_inner_source? stage_catalog src)
					(order_items_supported_by_join_driver?
						sources default_alias src join_order_items stage_catalog
						(coalesceNil (qb_where block) true)))))
				source_alias)))
		/* If no single scan can provide the complete ORDER expression, retain the
		lexicographic source prefix within the order-preserving search. Compare its
		winning tree with an unrestricted search plus sorting below; a useful order
		property must not forbid a cheaper selective join. */
		(define raw_required_order_aliases (if (or (empty_list? join_order_items)
			(not (empty_list? ordered_drivers)))
			'()
			(join_optimizer_required_order_aliases sources default_alias join_order_items)))
		(define required_order_aliases (if (empty_list? raw_required_order_aliases)
			'()
			(merge_unique (list
				(join_optimizer_required_order_prefix sources raw_required_order_aliases
					(coalesceNil (qb_where block) true) stage_catalog '())
				raw_required_order_aliases))))
		/* A constant unique lookup emits at most one row and therefore cannot alter
		the order of a following ordered scan. Putting every such inner source before
		the ordered driver strictly dominates repeating the same point lookup from
		every driver row. Express that proof through the existing ordered-prefix
		property so DP and the lowerer keep one shared notion of valid order. */
		(define constant_unique_aliases
			(join_optimizer_constant_unique_order_prefix_aliases
				sources default_alias graph stage_catalog))
		/* A singleton can technically be reported as an ordered driver because its
		downstream scan supplies the order. It must still remain in the prefix: using
		it as the repeated ordered root would throw away the singleton proof. Prefer
		the first non-singleton ordered source as the actual order producer. */
		(define non_singleton_ordered_drivers (filter ordered_drivers (lambda (alias)
			(not (contains? constant_unique_aliases alias)))))
		(define selected_ordered_driver (if (not (empty_list? non_singleton_ordered_drivers))
			(car non_singleton_ordered_drivers)
			(if (empty_list? ordered_drivers) nil (car ordered_drivers))))
		(define dominant_singleton_prefix (if (nil? selected_ordered_driver)
			'()
			(filter constant_unique_aliases (lambda (alias)
				(not (equal? alias selected_ordered_driver))))))
		(define base_required_order_property (if (empty_list? required_order_aliases)
			(if (empty_list? dominant_singleton_prefix)
				ordered_drivers
				(list (list (quote ordered_aliases)
					(merge (list dominant_singleton_prefix (list selected_ordered_driver))))))
			(list (list (quote ordered_aliases) required_order_aliases))))
		(define pipeline_reduce_width (if (and (empty_list? (coalesceNil (qb_order block) '()))
			(and (empty_list? (coalesceNil (qb_stages block) '()))
				(or (not (empty_list? (coalesceNil (qb_group block) '())))
					(query_block_has_aggregates? block))))
			(+ (count (coalesceNil (qb_group block) '()))
				(count (coalesceNil (qb_fields block) '()))) nil))
		(define required_order_property (if (number? pipeline_reduce_width)
			(append base_required_order_property
				(list (quote pipeline_reduce_width) pipeline_reduce_width))
			base_required_order_property))
		(define preserve_row_number_driver (and
			(not (empty_list? segment))
			(query_limit_active? (qb_offset block) (qb_limit block))
			(empty_list? (qb_group block))
			(not (query_block_has_aggregates? block))
			(source_row_number_limit_driver? (qb_stages block) (car segment))))
		(if (or (< (count segment) 2) preserve_row_number_driver)
			(join_optimizer_reorder_result
				(join_optimizer_left_deep_tree sources)
				(if preserve_row_number_driver (quote preserve-row-number-limit) (quote fixed))
				0 nil nil nil '())
			(begin
				(define relation_units
					(qassoc_get (qb_facts block) (quote join_relation_units) '()))
				(define literal_limit (planner_literal_value (qb_limit block) planning_session))
				(define literal_offset (coalesceNil
					(planner_literal_value (qb_offset block) planning_session) 0))
				(define enumerate_ordered_drivers (and
					(number? literal_limit)
					(and (>= literal_limit 0)
						(and (number? literal_offset)
							(and (empty_list? required_order_aliases)
								(and (> (count ordered_drivers) 1)
									(and (empty_list? (qb_stages block))
										(reduce sources (lambda (supported src)
											(and supported (and (source_is_base_table? src)
												(join_optimizer_inner_source? stage_catalog src)))) true))))))))
				(define ordered_driver_plans (if enumerate_ordered_drivers
					(join_optimizer_plan_ordered_drivers stage_catalog relation_units
						sources default_alias graph ordered_drivers (+ literal_offset literal_limit)
						planning_session tx) nil))
				(define ordered_choice (if (nil? ordered_driver_plans) nil
					(car ordered_driver_plans)))
				/* The first required alias must drive the complete tree. A pending
				LEFT input can only be consumed on the right, even when it owns
				a nested subtree. Skip that impossible search and price the usual
				unrestricted join plus sort. Use the same normalized source kind
				as the join nodes, including guaranteed singletons. */
				(define first_required (if (empty_list? required_order_aliases) nil
					(join_optimizer_source_by_alias sources (car required_order_aliases))))
				(define complete_order_planned (if
					(and (not (nil? first_required))
						(not (join_optimizer_inner_source? stage_catalog first_required))) nil
					(nil? ordered_choice)
					(join_optimizer_plan_segment stage_catalog relation_units
						sources segment default_alias graph required_order_property planning_session tx)
					(car ordered_choice)))
				(define ordered_planned (if (and (not (nil? complete_order_planned)) (empty_list? required_order_aliases))
					(join_optimizer_prefix_order_alternative stage_catalog relation_units
						sources default_alias graph block complete_order_planned planning_session tx)
					complete_order_planned))
				(define unordered_planned (if (and (not (nil? ordered_planned)) (empty_list? required_order_aliases)) nil
					(join_optimizer_plan_segment stage_catalog relation_units
						sources segment default_alias graph '() planning_session tx)))
				(define delivery (join_optimizer_order_delivery ordered_planned unordered_planned block))
				(define planned (car delivery))
				(join_optimizer_reorder_result
					(qassoc_get planned (quote tree) nil)
					(qassoc_get planned (quote strategy) (quote fixed))
					(qassoc_get planned (quote dp_entries) 0)
					(qassoc_get planned (quote cost) nil)
					(qassoc_get planned (quote cardinality) nil)
					(qassoc_get planned (quote cost_components) nil)
					(list
						(list (quote order_delivery) (cadr delivery))
						(list (quote streaming_order_costs) (qassoc_get ordered_planned (quote streaming_order_costs) '()))
						(list (quote ordered_driver_candidates) ordered_drivers)
						(list (quote selected_ordered_driver)
							(if (nil? ordered_choice) nil (nth ordered_choice 2)))
						(list (quote ordered_driver_costs)
							(if (nil? ordered_driver_plans) '() (cadr ordered_driver_plans))))))))))

(define join_optimizer_telemetry (lambda (graph reordered)
	(list
		(list (quote join_reorder_strategy) (nth reordered 1))
		(list (quote join_plan) (nth reordered 0))
		(list (quote join_driver) (car (join_optimizer_tree_aliases (nth reordered 0))))
		(list (quote join_dp_entries) (nth reordered 2))
		(list (quote join_estimated_cost) (nth reordered 3))
		(list (quote join_estimated_rows) (nth reordered 4))
		(list (quote join_cost) (nth reordered 5))
		(list (quote join_order_properties) (nth reordered 6))
		(list (quote join_dp_state_budget) (join_order_dp_state_budget))
		(list (quote join_graph_nodes) (count (qassoc_get graph (quote nodes) '())))
		(list (quote join_graph_edges) (count (qassoc_get graph (quote edges) '())))
		(list (quote join_graph_hyperedges) (count (qassoc_get graph (quote hyperedges) '())))
		(list (quote join_graph_barriers) (count (qassoc_get graph (quote barriers) '()))))))

/* This restricted source/filter/projection profile lowers to one native
scan. Index selection belongs to the engine; no SQL cost alternative consumes
its row count or column statistics. Keep all other profiles conservative,
including negative ORDER/LIMIT/probe eligibility and diagnostic estimates. */
(define query_block_plain_native_scan? (lambda (stage_catalog block)
	(and (empty_list? (coalesceNil stage_catalog '())) (single_source? (qb_sources block)) (begin
		(define src (car (qb_sources block)))
		(define expressions (list (qb_fields block) (qb_hidden block)
			(qb_where block) (source_join_expr src)))
		(define disjunction? (lambda (expr) (match expr
			((symbol quote) _value) false
			(cons head tail) (or (expr_head_or? head)
				(reduce tail (lambda (found part) (or found (disjunction? part))) false))
			_ false)))
		(and (source_is_native_table? src) (not (source_outer? src))
			(empty_list? (qb_stages block))
			(empty_list? (coalesceNil (qassoc_get (qb_facts block) 'stage_catalog '()) '()))
			(empty_list? (qb_group block)) (nil? (qb_having block))
			(not (expr_has_aggregates? expressions))
			(empty_list? (qb_order block)) (nil? (qb_limit block)) (nil? (qb_offset block))
			(not (expr_contains_window? expressions))
			(empty_list? (expr_probe_stages expressions))
			(not (disjunction? (combine_where (qb_where block) (source_join_expr src)))))))))

(define hybrid_reorder_query_block_using (lambda (stage_catalog block planning_session tx)
	(if (and (expression_equal? (qassoc_get (qb_facts block) 'dml false) false)
		(query_block_proven_empty_selection? block))
		block
		(if (or (empty_list? (qb_sources block)) (single_source? (qb_sources block))
			/* A FROM-less expression can introduce several optional result
			carriers. Its preserved input is the implicit row. There is no
			inner driver to choose; keep the carriers in binding order. */
			(and (source_outer? (car (qb_sources block)))
				(reduce (qb_sources block) (lambda (valid src)
					(and valid (source_outer? src) (source_is_stage_output? src))) true)))
			(begin
				(define guard_session (planner_effective_session planning_session))
				/* A plain scan has no join-order or SQL scan-strategy decision.
				EXPLAIN still owns displayed estimates, and other profiles retain
				this conservative dependency plus their physical cost guards. */
				(if (or (not (query_block_plain_native_scan? stage_catalog block))
					(if (nil? guard_session) false
						(guard_session "__memcp_queryplan_diagnostic_statistics")))
					(planner_record_table_statistics_guards (qb_sources block) planning_session tx) nil)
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
					(qb_facts block)))
			(begin
				(define provenance_graph (extract_join_hypergraph block))
				(define normalized (join_optimizer_normalize_inner_joins stage_catalog block))
				(define graph (join_hypergraph_with_provenance
					(extract_join_hypergraph normalized) provenance_graph))
				(define reordered (join_optimizer_reorder_sources stage_catalog normalized graph planning_session tx))
				(query_block_with_reorder_facts
					(make_query_block
						(qb_schema normalized)
						(qb_sources normalized)
						(qb_fields normalized)
						(qb_where normalized)
						(qb_group normalized)
						(qb_having normalized)
						(qb_order normalized)
						(qb_limit normalized)
						(qb_offset normalized)
						(qb_hidden normalized)
						(qb_stages normalized)
						(qb_facts normalized))
					(merge (list
						(query_block_reorder_telemetry normalized planning_session)
						(list
							(list (quote join_order_planning_offset)
								(coalesceNil (planner_literal_value (qb_offset normalized) planning_session) 0))
							(list (quote join_order_planning_limit)
								(coalesceNil (planner_literal_value (qb_limit normalized) planning_session) -1)))
						(join_optimizer_telemetry graph reordered)))))))))

(define hybrid_reorder_query_block (lambda (block planning_session tx)
	(hybrid_reorder_query_block_using (qb_stages block) block planning_session tx)))

/* A parameterized candidate has declarations, but no observed parameter values.
Keep an unknown input as its original expression: SQL NULL is a known value and
must never stand in for an unbound input during pruning, sampling or costing. */
(define planner_symbolic_parameter? (lambda (expr planning_session)
	(begin
		(define planning_session (planner_effective_session planning_session))
		(and (planner_parameterized_costing? planning_session)
			(query_session_read? expr)
			(not (planner_stage_preparation_read? expr))))))

/* Window controls can change the emitted row-domain/cardinality program,
not just its estimate. Bind their actual invocation value only in the explicit
parameterized candidate, and retain the exact semantic guard. The ordinary
fully symbolic generic mode keeps every input unknown. */
(define planner_bind_window_control (lambda (expr planning_session)
	(match (query_session_read_expr expr)
		((symbol session) key) (begin
			(define value (planning_session key))
			(if (and (int? value) (>= value 0))
				(begin
					(planner_record_guard_condition (list (quote equal?) expr value) planning_session "semantic")
					value)
				expr))
		_ expr)))

(define planner_bind_parameter_window (lambda (query planning_session)
	(begin
		(define planning_session (planner_effective_session planning_session))
		(if (or (nil? planning_session)
			(not (equal? (planning_session "__memcp_queryplan_parameter_mode") "parameterized"))) query
			(begin
				(define block (normalize_query_ast query))
				(if (not (query_block? block)) query
					(make_query_block (qb_schema block) (qb_sources block) (qb_fields block)
						(qb_where block) (qb_group block) (qb_having block) (qb_order block)
						(planner_bind_window_control (qb_limit block) planning_session)
						(planner_bind_window_control (qb_offset block) planning_session)
						(qb_hidden block) (qb_stages block) (qb_facts block))))))))

(define planner_symbolic_inputs? (lambda (expr planning_session)
	/* Specialized cost guards run on cache hits too. Only parameterized
	costing needs to inspect the expression for symbolic invocation inputs. */
	(and (planner_parameterized_costing? planning_session)
		(reduce (query_expr_session_reads expr) (lambda (found read)
			(or found (planner_symbolic_parameter? read planning_session))) false))))

(define planner_literal_value (lambda (expr planning_session)
	(begin
		(define planning_session (planner_effective_session planning_session))
		(if (planner_symbolic_parameter? expr planning_session) expr (match expr
			((symbol session) key) (try
				(lambda () (begin
					(define compile_bindings (if (nil? planning_session) nil (planning_session "__memcp_queryplan_compile_bindings")))
					(define observed (if (nil? planning_session) nil (planning_session "__memcp_queryplan_observed_session_keys")))
					(define direct (if (nil? planning_session) nil (planning_session key)))
					(define value (if (not (nil? direct)) direct
						(if (nil? compile_bindings) nil (compile_bindings key))))
					(if (and (not (nil? compile_bindings)) (not (nil? observed))
						(not (planner_stage_preparation_read? expr)))
						(begin
							/* Snapshot the value actually consumed by costing, not just vN
							literal parameters. The uncovered-binding guard reads this snapshot:
							missing named values would emit (= runtime_value nil), rejecting even
							the compiling request and recompiling on every execution. Record only
							observed inputs; do not copy opaque execution/preparation state. */
							(compile_bindings key value)
							(observed key true))
						nil)
					value))
				(lambda (_e) nil))
			((quote session) key) (planner_literal_value (list (quote session) key) planning_session)
			((symbol session_globalvar) key) (coalesceNil
				(planner_literal_value (list (quote session) key) planning_session)
				(globalvars key))
			((quote session_globalvar) key) (planner_literal_value
				(list (quote session_globalvar) key) planning_session)
			_ expr)))))

/* Sampling callbacks run outside the generated query closure. Replace only
the session reads observed in the isolated compile scope; the corresponding
runtime guards keep the cached choice valid for those exact values. */
(define planner_bind_session_values (lambda (expr planning_session)
	(if (or (nil? planning_session) (planner_symbolic_parameter? expr planning_session))
		expr
		(match expr
			/* Quoted recipes are metadata, not executable session reads. Sampling
			must leave them intact: observing an embedded preparation would put its
			query-local closure into a cache guard and invalidate every later call. */
			((symbol quote) _value) expr
			((symbol session) _key)
			(planner_quoted_value (planner_literal_value expr planning_session))
			((quote session) _key)
			(planner_quoted_value (planner_literal_value expr planning_session))
			((symbol session_globalvar) _key)
			(planner_quoted_value (planner_literal_value expr planning_session))
			((quote session_globalvar) _key)
			(planner_quoted_value (planner_literal_value expr planning_session))
			(cons head tail) (cons
				(planner_bind_session_values head planning_session)
				(map tail (lambda (item)
					(planner_bind_session_values item planning_session))))
			_ expr))))

/* Physical selectivity decisions over session-dependent predicates must be
guarded by the values observed while compiling the cached plan. */
(define planner_record_session_value_guards (lambda (node planning_session)
	(reduce (filter (query_expr_session_reads node) (lambda (expr)
		(and (not (planner_stage_preparation_read? expr))
			(not (planner_symbolic_parameter? expr planning_session))))) (lambda (_ expr)
			(begin
				(define value (planner_literal_value expr planning_session))
				(planner_record_guard_condition
					(list (quote equal?) expr
						(if (list? value) (list (quote quote) value) value)) planning_session "semantic"))) nil)))

/* Physical stage preparations are generated query-local once closures, not
request inputs. Sampling may invoke them, but their identity cannot guard a
shared plan; the sampled cost decision and its scalar inputs are guarded. */
(define planner_stage_preparation_read? (lambda (expr)
	(match (query_session_read_expr expr)
		'(_ key) (and (string? key) (regexp_test key "^__prepare_stage_"))
		_ false)))

(define planner_concat_expr_value (lambda (items planning_session)
	(match items
		(cons item rest) (begin
			(define value (planner_string_expr_value item planning_session))
			(define tail (planner_concat_expr_value rest planning_session))
			(if (and (string? value) (string? tail)) (concat value tail) nil))
		_ "")))

(define planner_string_expr_value (lambda (expr planning_session)
	(begin
		(define value (planner_literal_value expr planning_session))
		(if (string? value)
			value
			(match expr
				(cons head args) (if (or (equal? head (symbol "concat")) (equal? head (quote concat)))
					(planner_concat_expr_value args planning_session) nil)
				_ nil)))))

(define like_pattern_core (lambda (pattern)
	(replace (replace (coalesceNil pattern "") "%" "") "_" "")))

(define text_pattern_selectivity_prior_for_length (lambda (length)
	(if (<= length 0)
		1
		(if (equal? length 1)
			0.7
			(max 0.01 (* 0.35
				(text_pattern_selectivity_prior_for_length (- length 1))))))))

/* Before an index has a measured candidate density, text length is still
useful statistical evidence. Single-character searches are usually broad;
each additional literal character rapidly narrows the candidate set. The
floor avoids pretending that an unseen word is impossible. */
(define text_pattern_selectivity_prior (lambda (pattern)
	(if (not (string? pattern))
		nil
		(text_pattern_selectivity_prior_for_length
			(strlen (like_pattern_core pattern))))))

(define expr_text_selectivity_prior (lambda (expr)
	(match expr
		((symbol strlike) _value pattern _collation _escape)
		(text_pattern_selectivity_prior (planner_string_expr_value pattern))
		((symbol strlike) _value pattern _collation)
		(text_pattern_selectivity_prior (planner_string_expr_value pattern))
		((quote strlike) _value pattern _collation _escape)
		(text_pattern_selectivity_prior (planner_string_expr_value pattern))
		((quote strlike) _value pattern _collation)
		(text_pattern_selectivity_prior (planner_string_expr_value pattern))
		(cons head tail) (reduce tail (lambda (found item)
			(if (number? found) found (expr_text_selectivity_prior item)))
			(expr_text_selectivity_prior head))
		_ nil)))

(define expr_text_pattern_expr (lambda (expr)
	(match expr
		((symbol strlike) _value pattern _collation _escape) pattern
		((symbol strlike) _value pattern _collation) pattern
		((quote strlike) _value pattern _collation _escape) pattern
		((quote strlike) _value pattern _collation) pattern
		(cons head tail) (reduce tail (lambda (found item)
			(if (nil? found) (expr_text_pattern_expr item) found))
			(expr_text_pattern_expr head))
		_ nil)))

(define broad_like_pattern? (lambda (pattern)
	(if (not (string? pattern))
		false
		(begin
			(define core (like_pattern_core pattern))
			(<= (strlen core) 2)))))

(define planner_broad_like_expr? (lambda (pattern planning_session)
	(begin
		(define broad (broad_like_pattern? (planner_string_expr_value pattern planning_session)))
		(if (expr_contains_session_dependency? pattern)
			(planner_guarded_choice broad
				(list (quote broad_like_pattern?) pattern) planning_session "semantic")
			broad))))

(define expr_contains_broad_text_match? (lambda (expr planning_session)
	(match expr
		((symbol strlike) _value pattern _collation _escape)
		(planner_broad_like_expr? pattern planning_session)
		((symbol strlike) _value pattern _collation)
		(planner_broad_like_expr? pattern planning_session)
		((quote strlike) _value pattern _collation _escape)
		(expr_contains_broad_text_match? (list (quote strlike) _value pattern _collation _escape) planning_session)
		((quote strlike) _value pattern _collation)
		(expr_contains_broad_text_match? (list (quote strlike) _value pattern _collation) planning_session)
		(cons head tail)
		(reduce tail (lambda (found item)
			(or found (expr_contains_broad_text_match? item planning_session)))
			(expr_contains_broad_text_match? head planning_session))
		_ false)))

(define expr_contains_text_match? (lambda (expr)
	(match expr
		((symbol strlike) _value _pattern _collation _escape) true
		((symbol strlike) _value _pattern _collation) true
		((quote strlike) _value _pattern _collation _escape) true
		((quote strlike) _value _pattern _collation) true
		_ false)))

(define stage_input_contains_broad_membership_filter? (lambda (input planning_session)
	(if (union_block? input)
		(reduce (union_branches input) (lambda (found branch)
			(or found (stage_input_contains_broad_membership_filter? branch planning_session)))
			false)
		(if (query_block? input)
			(expr_contains_broad_text_match? (qb_where input) planning_session)
			false))))

(define candidate_stage_broad? (lambda (stage planning_session)
	(or (equal? (qassoc_get (gs_facts stage) (quote selectivity_class) nil) (quote broad))
		(stage_input_contains_broad_membership_filter? (gs_input stage) planning_session))))

(define source_order_limit_driver? (lambda (src order_items limit_value)
	(and (query_limit_active? nil limit_value)
		(order_items_belong_to_source? src order_items))))

(define source_row_number_limit_driver? (lambda (stages src)
	(reduce (coalesceNil stages '()) (lambda (found stage)
		(or found
			(and (row_number_stage? stage)
				(and (source_alias_matches? (os_source stage) (source_alias src) (source_alias src) false)
					(not (nil? (extract_row_number_filter src (os_column stage) (source_join_expr src))))))))
		false)))

(define planner_table_statistics (lambda (schema relation)
	(try
		(lambda ()
			/* Storage already publishes one immutable, lock-free statistics
			snapshot per table. Reading it directly keeps this metadata lookup
			independent of request/session scope. */
			(table_planner_statistics (table schema false relation false nil)))
		(lambda (_e) nil))))

(define planner_table_row_count (lambda (schema relation)
	(begin
		(define stats (planner_table_statistics schema relation))
		(if (nil? stats) nil (stats "row_count")))))

/* Consume only the exact existing access compiler's quoted-data program.
Computed mapper/binding programs remain unknown; costing never evaluates them
before the native effect-free input owner has admitted its actual readers. */
(define planner_static_scan_access_value (lambda (program)
	(if (and (list? program) (equal? (count program) 3)
		(expression_equal? (car program) 'list)
		(list? (nth program 1)) (equal? (count (nth program 1)) 2)
		(expression_equal? (car (nth program 1)) 'quote))
		(begin
			(define values (nth program 2))
			(if (empty_list? values) (list (cadr (nth program 1)) '())
				(if (and (list? values) (equal? (count values) 2)
					(expression_equal? (car values) 'quote) (list? (cadr values)))
					(list (cadr (nth program 1)) (cadr values)) nil))) nil)))

/* Scalar projection of an actual collector observation. These are canonical
estimate fields, never handles, callbacks, mutable feedback maps or catalogs. */
(define planner_filter_cost_observation (lambda (estimate profile)
	(begin
		(define numeric (lambda (key)
			(begin (define value (qassoc_get estimate key nil))
				(if (or (nil? value) (number? value)) value
					(error "filter cost observation requires a scalar numeric field")))))
		(define semantic (lambda (value)
			(if (or (nil? value) (symbol? value)) value
				(error "filter cost observation requires a scalar semantic field"))))
		(list
			(list 'filter_cost_input_profile (semantic profile))
			(list 'rows (numeric 'rows)) (list 'input (numeric 'input))
			(list 'sampled (numeric 'sampled))
			(list 'capped (if (qassoc_get estimate 'capped false) true false))
			(list 'population (semantic (planner_estimate_population estimate)))
			(list 'coverage (semantic (planner_estimate_coverage estimate)))
			(list 'fallback_selectivity (numeric 'fallback_selectivity))))))

/* The same enrichment precedes the same row formula in costing and guards.
Unknown observations keep a full-input fallback; an exact measured zero stays0. */
(define planner_filter_estimate_with_prior (lambda (estimate prior)
	(if (number? prior) (qassoc_set estimate 'fallback_selectivity prior) estimate)))

(define planner_source_filter_estimate (lambda (src condition max_rows tx planning_session)
	(if (or (not (source_is_native_table? src)) (planner_symbolic_inputs? condition planning_session))
		nil
		(try
			(lambda ()
				(begin
					(define alias (source_alias src))
					(define filtercols (extract_columns_for_alias src condition))
					(planner_record_session_value_guards condition planning_session)
					(define handle (table (source_schema src) false (source_storage_relation src) false tx))
					(define callback (list 'lambda
						(map filtercols (lambda (col) (symbol (concat alias "." col))))
						(lower_column_expr_for_alias src condition)))
					(define had_observation_owner (not (nil? (if (nil? planning_session) nil
						(planning_session "__memcp_queryplan_filter_observations")))))
					(define observation (planner_filter_feedback_observation src handle tx filtercols callback max_rows planning_session 'compile_loaded_input))
					(define estimate (car observation))
					(define metadata_input (if (> (count observation) 2)
						(expression_equal? (nth observation 2) 'metadata) false))
					(define text_prior (expr_text_selectivity_prior condition))
					(define enriched (planner_filter_estimate_with_prior estimate text_prior))
					(define source_rows (planner_source_row_count src))
					(if (and metadata_input (number? source_rows))
						(planner_record_source_row_count_guard src source_rows planning_session) nil)
					(define result (if (number? source_rows)
						(qassoc_set enriched (quote estimated_rows)
							(planner_estimated_matching_rows enriched source_rows source_rows))
						enriched))
					/* Carry the actual producer decision, including a declined sample.
					No cardinality value or later source state may infer this profile. */
					(define result (if (and metadata_input (not (nil? result)))
						(qassoc_set result 'filter_cost_input_profile 'metadata) result))
					/* The absent-owner path really invoked its producer. Unsupported
					managed paths never did; cardinality cannot infer that distinction. */
					(define profile (if (> (count observation) 2) (nth observation 2)
						(if had_observation_owner 'unproved 'producer)))
					(if (nil? result) nil (qassoc_set result 'filter_cost_observation
						(planner_filter_cost_observation enriched profile)))))
			(lambda (_e) nil)))))

/* Emit the same O(1) scalar cardinality kernel without quoting logical input
which may carry physical compile directories. No data rows or profile travel
into a shared compiled guard. */
(define planner_source_row_count_expr (lambda (source)
	(if (source_is_native_table? source)
		(list 'planner_table_row_count (source_schema source)
			(list 'quote (source_storage_relation source)))
		(if (row_domain_relation? (source_relation source))
			(count (row_domain_data (source_relation source))) nil))))

(define planner_source_row_count (lambda (src) (if (source_is_native_table? src) (planner_table_row_count (source_schema src) (source_storage_relation src)) (if (row_domain_relation? (source_relation src)) (count (row_domain_data (source_relation src))) nil))))

/* A driving source's own row count, scaled by how selective the residual
condition is against it. Used wherever a nested probe's call count needs a
real estimate instead of an unconditional "unknown": an unbounded scan still
has a knowable multiplicity (its source's row count), it just isn't capped
by a LIMIT or a unique point lookup. Falls back to `fallback` only when the
source itself has no known row count (not a base table). */
(define planner_row_count_after_selectivity (lambda (src sources default_alias condition fallback planning_session)
	(begin
		(define source_rows (planner_source_row_count src))
		(if (number? source_rows)
			(max 1 (* source_rows (join_optimizer_expr_selectivity sources default_alias condition planning_session)))
			fallback))))

(define planner_source_row_estimate (lambda (src)
	(begin
		(define rows (planner_source_row_count src))
		(if (nil? rows)
			(planner_estimate nil 0 (quote unknown) false)
			(planner_estimate rows 0.9 (quote live_or_rebuild_row_count) true)))))

(define planner_source_row_estimate_using_stages (lambda (stages src)
	(if (stage_output_relation? (source_relation src))
		(begin
			(define stage (stage_for_output_relation stages (source_relation src)))
			(define singleton (and (group_stage? stage)
				(and (equal? (stage_result_max_rows_per_partition stage) 1)
					(and (empty_list? (qassoc_get (gs_facts stage) (quote partition_by) '()))
						(not (stage_has_residual_outer_refs? stage))))))
			(define input_rows (if (group_stage? stage)
				(planner_stage_input_rows (gs_input stage)) nil))
			(if singleton
				(planner_estimate 1 1 (quote semantic_singleton) true)
				(if (number? input_rows)
					(planner_estimate (max 1 input_rows) 0.5 (quote stage_input_upper_bound) true)
					(planner_estimate nil 0 (quote unknown) false))))
		(if (union_block? (source_relation src))
			(begin
				(define rows (join_union_input_estimate
					(join_union_input_rows (source_relation src) planner_source_row_count)))
				(if (number? rows)
					(planner_estimate rows 0.5 'union_input true)
					(planner_source_row_estimate src)))
			(planner_source_row_estimate src)))))

(define planner_column_statistics (lambda (src column)
	(if (or (not (source_is_base_table? src)) (nil? column))
		(list
			(list (quote known) false)
			(list (quote confidence) 0)
			(list (quote source) (quote unknown))
			(list (quote distinct) nil)
			(list (quote distinct_confidence) 0)
			(list (quote distinct_source) (quote unknown))
			(list (quote null_fraction) nil)
			(list (quote min) nil)
			(list (quote max) nil)
			(list (quote raw_type) nil)
			(list (quote average_value_bytes) nil))
		(try
			(lambda ()
				(begin
					(define stats (planner_table_statistics (source_schema src) (source_storage_relation src)))
					(define columns (if (nil? stats) nil (stats "columns")))
					(define column_stats (if (nil? columns) nil (columns column)))
					/* The immutable column catalog deliberately does not get rebuilt
					for every INSERT/DELETE. Resolve its row-count fallback against
					the current two-entry table snapshot in constant time instead. */
					(if (or (nil? column_stats)
						(not (equal? (qassoc_get column_stats (quote distinct_source) (quote unknown))
							(quote fallback_row_count))))
						column_stats
						(qassoc_set column_stats (quote distinct) (stats "row_count")))))
			(lambda (_e) (list
				(list (quote known) false)
				(list (quote confidence) 0)
				(list (quote source) (quote unknown))
				(list (quote distinct) nil)
				(list (quote distinct_confidence) 0)
				(list (quote distinct_source) (quote unknown))
				(list (quote raw_type) nil)
				(list (quote average_value_bytes) nil)))))))

(define planner_column_distinct_estimate (lambda (src column)
	(qassoc_get (planner_column_statistics src column) (quote distinct) nil)))

(define planner_column_average_value_bytes_from_statistics (lambda (statistics)
	(begin
		(define measured (qassoc_get statistics (quote average_value_bytes) nil))
		(if (not (nil? measured))
			measured
			/* Persisted generations created before planner statistics existed do
			not expose an average width until their next REBUILD. An unbounded text
			column must not look free in that interval: its scan still has to load
			and decode every value. This conservative width is an ordinary cost
			input, so all physical alternatives remain selected by the same model. */
			(if (contains? '("text" "bytea" "blob")
				(toLower (string (qassoc_get statistics (quote raw_type) ""))))
				4096
				0)))))

(define planner_column_average_value_bytes (lambda (src column)
	/* Base-table width is covered by the table's coarse statistics fingerprint.
	Do not add a second exact-value guard here: small sampling differences inside
	the same cost class must retain the cached physical plan. */
	(planner_column_average_value_bytes_from_statistics
		(planner_column_statistics src column))))

(define planner_group_distinct_estimate (lambda (src keys row_count)
	(reduce keys (lambda (estimate key)
		(if (nil? estimate)
			nil
			(begin
				(define column (direct_column_name_for_alias src key))
				(define distinct (planner_column_distinct_estimate src column))
				(if (nil? distinct) nil (min row_count (* estimate distinct))))))
		1)))

/* An enforced foreign key gives a useful hard upper bound for a grouped
driver: grouping the referencing columns cannot produce more non-NULL keys
than the referenced unique relation has rows. Keep one extra bucket for NULL.
The ordinary NDV estimate remains preferable when it is tighter. */
(define planner_columns_unique? (lambda (src columns)
	(or (equal? (source_storage_primary_key_columns src) columns)
		(contains? (source_storage_unique_key_sets src) columns))))

(define planner_foreign_key_group_bounds (lambda (src columns) (if (not (source_is_base_table? src)) (list) (try (lambda () (begin (define info (source_constraints src)) (define foreign_keys (coalesceNil (info "ForeignKeys") (list))) (filter (map foreign_keys (lambda (foreign_key) (if (and (equal? (foreign_key "Role") "referencing") (not (expression_equal? (foreign_key "Trusted") false)) (not (expression_equal? (foreign_key "Enabled") false)) (equal? (coalesceNil (foreign_key "LocalStorageColumns") (foreign_key "LocalColumns")) columns)) (begin (define target (list "__aggregate_pushdown_fk_target" (source_schema src) (foreign_key "OtherTable") false nil (source_referenced_declarations src (foreign_key "OtherTable")))) (define target_columns (coalesceNil (foreign_key "OtherStorageColumns") (foreign_key "OtherColumns"))) (define target_rows (planner_source_row_count target)) (if (and (number? target_rows) (planner_columns_unique? target target_columns)) (+ target_rows 1) nil)) nil))) (lambda (bound) (number? bound))))) (lambda (_e) (list))))))

(define planner_foreign_key_group_bound (lambda (src columns)
	(reduce (planner_foreign_key_group_bounds src columns) (lambda (best bound)
		(if (or (nil? best) (< bound best)) bound best)) nil)))

/* Independent single-column foreign keys also bound a multi-dimensional
partition before rebuilt NDV statistics exist. Composite foreign keys keep
their tighter direct bound; this product is only an additional candidate. */
(define planner_foreign_key_product_bound (lambda (src columns row_count)
	(if (or (not (number? row_count)) (empty_list? columns))
		nil
		(begin
			(define factors (map columns (lambda (column)
				(planner_foreign_key_group_bound src (list column)))))
			(if (reduce factors (lambda (missing factor)
				(or missing (nil? factor))) false)
				nil
				(min row_count (reduce factors (lambda (product factor)
					(* product factor)) 1)))))))

(define planner_aggregate_pushdown_group_estimate (lambda (src keys row_count)
	(if (not (number? row_count))
		nil
		(begin
			(define distinct_estimate (planner_group_distinct_estimate src keys row_count))
			(define columns (map keys (lambda (key) (direct_column_name_for_alias src key))))
			(define foreign_key_bound (if (reduce columns (lambda (missing column)
				(or missing (nil? column))) false)
				nil
				(planner_foreign_key_group_bound src columns)))
			(define foreign_key_product_bound
				(planner_foreign_key_product_bound src columns row_count))
			(define estimate (reduce
				(list distinct_estimate foreign_key_bound foreign_key_product_bound)
				(lambda (best candidate)
					(if (nil? candidate) best
						(if (nil? best) candidate (min best candidate))))
				nil))
			(if (nil? estimate) nil (min row_count estimate))))))

/* A stage count remains the conservative per-row probe estimate. When a
boolean stage has a proven closed domain, retain that domain's input in the
cost interface so both the compile-time choice and its guard can price the
existing bulk carrier. This is costing metadata, never a physical IR node. */
/* Aggregate partition costing runs before membership normalization. Retain a
canonical positive UNION IN producer only when the existing bulk projection
is executable and no consumer needs its nullable value. This contributes cost
input metadata, never a physical carrier or an admission override. */
(define aggregate_pushdown_membership_input? (lambda (catalog block source stage)
	(if (not (group_stage? stage)) false
		(begin
			(define input (gs_input stage))
			(define lookup (qassoc_get (gs_facts stage) 'lookup-keys '()))
			(define truth (find (split_and_terms (qb_where block)) (lambda (term)
				(begin
					(define parts (membership_truth_parts term))
					(if (nil? parts) false (equal? (nth parts 1) (source_alias source))))) nil))
			(and (equal? (qassoc_get (gs_facts stage) 'purpose nil) 'in_candidate)
				(equal? (qassoc_get (gs_facts stage) 'null_semantics nil) 'in)
				(equal? (qassoc_get (gs_facts stage) 'candidate false) true)
				(literal_true? (qassoc_get (gs_facts stage) 'condition true))
				(empty_list? (gs_domain stage))
				(equal? (gs_aggregates stage) (list aggregate_count_descriptor))
				(nil? (gs_having stage)) (empty_list? (gs_order stage))
				(nil? (gs_limit stage)) (nil? (gs_offset stage))
				(single_source? lookup) (single_source? (gs_keys stage))
				(not (nil? truth))
				(expression_equal? (car (membership_truth_parts truth)) (car lookup))
				(not (membership_source_result_required? block (source_alias source)))
				(in_union_candidate_supported? input (qb_sources block) (gs_domain stage) nil)
				(candidate_stage_recset_supported? stage)
				(empty_list? (union_order input)) (nil? (union_limit input)) (nil? (union_offset input))
				(reduce (union_branches input) (lambda (ok branch)
					(and ok (nil? (qb_limit branch)) (nil? (qb_offset branch)))) true)
				(query_result_reusable_using_stages? catalog stage)
				(expression_equal? (source_join_expr source)
					(make_exists_stage_join_condition (source_alias source)
						(group_key_cols (gs_keys stage)) lookup false))
				(membership_truth_projection_preferred? block stage
					(car (membership_truth_parts truth)) false))))))

(define aggregate_pushdown_probe_inputs (lambda (stages block terms)
	(begin
		(define catalog (stage_catalog_with_nested stages))
		(define graph (stage_dependency_graph catalog))
		(define inputs (map (aggregate_pushdown_filtered_stage_sources block terms) (lambda (src)
			(begin
				(define stage (stage_by_id catalog (stage_output_relation_id (source_relation src))))
				(define input (gs_input stage))
				(if (or (and (query_block? input)
					(single_real_source? (qb_sources input))
					(source_is_base_table? (single_real_source (qb_sources input)))
					(empty_list? (qb_group input)) (nil? (qb_having input))
					(empty_list? (qb_order input))
					(nil? (qb_limit input)) (nil? (qb_offset input))
					(direct_boolean_recset_stage_eligible? catalog graph stage nil)
					(not (nil? (scalar_first_probe_recset_key_index stage
						(single_real_source (qb_sources input)) (gs_keys stage) true))))
					(aggregate_pushdown_membership_input? catalog block src stage))
					input nil)))))
		(if (empty_list? inputs) (list nil) inputs))))

(define aggregate_pushdown_direct_cost (lambda (driver_rows probes)
	(if (not (list? probes))
		(planner_direct_presence_probe_cost (* driver_rows probes))
		(reduce probes (lambda (total input)
			(begin
				(define direct (planner_direct_presence_probe_cost driver_rows))
				(define domain_rows (if (nil? input) nil (planner_stage_input_rows input)))
				(define carrier (if (number? domain_rows)
					(planner_recset_carrier_cost domain_rows driver_rows) direct))
				(planner_cost_add total
					(if (planner_cost_better? carrier direct) carrier direct) driver_rows 0.6)))
			(planner_direct_presence_probe_cost 0)))))

(define aggregate_pushdown_partition_cost (lambda (driver_rows group_rows probes)
	(planner_cost_add
		(planner_cost
			(+ planner_membership_group_cache_startup_ns
				planner_membership_scan_invocation_ns)
			(* driver_rows planner_membership_scan_row_ns)
			0 0 0
			(* driver_rows planner_group_relation_build_row_ns)
			(* group_rows 16) 0 group_rows 0.7)
		(aggregate_pushdown_direct_cost group_rows probes)
		group_rows 0.7)))

/* Aggregate partitioning and direct row evaluation execute the same residual
base-table predicate, so that scan work cancels. Partitioning additionally
builds a grouped relation but evaluates each filtered stage only once per
distinct key. Both alternatives include eligible bulk boolean carriers; a
per-row-only baseline would overstate the work saved by partitioning. Keep this
as an ordinary Costgen-owned crossover: equality of
driver and group cardinality makes direct evaluation dominate, while a broad
fact table with a small FK domain still selects the reusable partition. */
(define aggregate_pushdown_cost_preferred? (lambda (driver_rows group_rows probes)
	(and (number? driver_rows)
		(and (number? group_rows)
			(planner_cost_better?
				(aggregate_pushdown_partition_cost driver_rows group_rows probes)
				(aggregate_pushdown_direct_cost driver_rows probes))))))

(define planner_aggregate_pushdown_driver_rows (lambda (src residual tx planning_session)
	(begin
		(define total_rows (planner_source_row_count src))
		(if (not (number? total_rows))
			nil
			(if (literal_true? residual)
				total_rows
				(planner_estimated_matching_rows
					(planner_source_filter_estimate src residual 512 tx planning_session)
					total_rows
					(planner_row_count_after_selectivity src (list src)
						(source_alias src) residual total_rows planning_session)))))))

/* Aggregate pushdown runs before physical lowering, but its cached decision
must observe the same source-local statistic that a later access-path choice
would consume. The emitted expression belongs to the query-plan guard, not to
logical IR: it samples once per request and is shared by every guard binding. */
(define aggregate_pushdown_runtime_driver_rows_expr (lambda (src residual)
	(begin
		(define total_rows_expr (list (quote planner_source_row_count)
			(planner_quoted_value src)))
		(if (literal_true? residual)
			total_rows_expr
			(begin
				(define estimate_expr (query_scoped_source_filter_estimate_expr
					src residual 512 nil))
				(define pattern_expr (expr_text_pattern_expr residual))
				(define enriched_estimate (if (nil? pattern_expr)
					estimate_expr
					(list (quote qassoc_set) estimate_expr
						(list (quote quote) (quote fallback_selectivity))
						(list (quote text_pattern_selectivity_prior) pattern_expr))))
				(list (quote planner_estimated_matching_rows)
					enriched_estimate total_rows_expr total_rows_expr))))))

(define direct_base_group_plan_eligible? (lambda (stage)
	(and (source_is_base_table? (gs_input stage))
		(and (or (not (empty_list? (gs_keys stage)))
			(not (empty_list? (gs_aggregates stage))))
			(empty_list? (gs_order stage))))))

(define direct_base_group_plan_preferred? (lambda (stage)
	(begin
		(define src (gs_input stage))
		(define keys (gs_keys stage))
		(define rows (planner_source_row_count src))
		(define distinct (if (or (nil? rows) (empty_list? keys))
			nil
			(planner_group_distinct_estimate src keys rows)))
		(and (direct_base_group_plan_eligible? stage)
			(and (empty_list? (group_stage_session_domain_keys stage))
				(and (not (nil? rows))
					(and (>= rows 1024)
						(and (not (nil? distinct))
							(>= (* distinct 4) rows)))))))))

(define source_join_present? (lambda (src)
	(begin
		(define join_expr (source_join_expr src))
		(not (or (nil? join_expr) (equal? join_expr true))))))

(define source_reorder_estimate (lambda (src)
	(begin
		(define row_estimate (planner_source_row_estimate src))
		(list
			(source_alias src)
			(list (quote relation) (source_relation src))
			(list (quote row_count) (qassoc_get row_estimate (quote value) nil))
			(list (quote row_estimate) row_estimate)
			(list (quote outer_join) (source_outer? src))
			(list (quote join_filter) (source_join_present? src))))))

(define left_join_requirement (lambda (src)
	(if (not (source_outer? src))
		nil
		(begin
			(define rows (planner_source_row_count src))
			(list
				(source_alias src)
				(list (quote access) (quote nullable_lookup))
				(list (quote estimated_rows) rows)
				(list (quote null_extension_barrier) true)
				(list (quote reuse) 1))))))

(define query_block_selectivity_estimates (lambda (block planning_session)
	(begin
		(define sources (qb_sources block))
		(define default_alias (qassoc_get (qb_facts block) (quote default_alias)
			(if (empty_list? sources) nil (source_alias (car sources)))))
		(define predicates (merge (list
			(split_and_terms (coalesceNil (qb_where block) true))
			(merge (map sources (lambda (src)
				(split_and_terms (coalesceNil (source_join_expr src) true))))))))
		(map (filter predicates (lambda (predicate) (not (equal? predicate true))))
			(lambda (predicate)
				(begin
					(define estimate (join_optimizer_expr_selectivity_estimate
						sources default_alias predicate planning_session))
					(list
						(list (quote predicate) predicate)
						(list (quote estimate) estimate)
						(list (quote planning_value)
							(planner_estimate_planning_value estimate
								(if (equal? (qassoc_get estimate (quote source) nil) (quote range_unknown))
									0.3333333333333333 0.1))))))))))

(define explain_reorder_selectivities? (lambda (planning_session)
	(if (nil? planning_session) false
		(coalesceNil (planning_session "__memcp_explain_reorder_selectivities") false))))

(define query_block_reorder_telemetry (lambda (block planning_session)
	(merge (list
		(list (list (quote source_estimates) (map (qb_sources block) source_reorder_estimate)))
		(if (explain_reorder_selectivities? planning_session)
			(list (list (quote selectivity_estimates) (query_block_selectivity_estimates block planning_session)))
			'())
		(list (list (quote left_join_requirements) (filter
			(map (qb_sources block) left_join_requirement)
			(lambda (item) (not (nil? item))))))))))

(define planner_add_estimates (lambda (values)
	(reduce (coalesceNil values '()) (lambda (acc value)
		(if (nil? value) acc (+ acc value)))
		0)))

(define planner_estimate_population (lambda (estimate)
	(qassoc_get estimate (quote population) (quote table_rows))))

(define planner_estimate_coverage (lambda (estimate)
	(qassoc_get estimate (quote coverage)
		(if (qassoc_get estimate (quote capped) false) (quote sampled) (quote exact)))))

(define planner_merge_estimate_population (lambda (estimates)
	(if (and (not (empty_list? estimates))
		(reduce estimates (lambda (all_hooks estimate)
			(and all_hooks (equal? (planner_estimate_population estimate)
				(quote index_hook_candidates)))) true))
		(quote index_hook_candidates)
		(if (reduce estimates (lambda (found estimate)
			(or found (equal? (planner_estimate_population estimate) (quote index_candidates)))) false)
			(quote index_candidates)
			(if (reduce estimates (lambda (found estimate)
				(or found (equal? (planner_estimate_population estimate) (quote recset_candidates)))) false)
				(quote recset_candidates)
				(quote table_rows))))))

(define planner_merge_estimate_coverage (lambda (estimates)
	(begin
		(define has_feedback (reduce estimates (lambda (found estimate)
			(or found (equal? (planner_estimate_coverage estimate) (quote feedback)))) false))
		(define has_lower (reduce estimates (lambda (found estimate)
			(or found (equal? (planner_estimate_coverage estimate) (quote lower_bound)))) false))
		(define has_upper (reduce estimates (lambda (found estimate)
			(or found (equal? (planner_estimate_coverage estimate) (quote upper_bound)))) false))
		(define has_sampled (reduce estimates (lambda (found estimate)
			(or found (equal? (planner_estimate_coverage estimate) (quote sampled)))) false))
		/* Adding UNION branch cardinalities preserves a one-sided bound only when
		every inexact branch points in the same direction. Mixed bounds describe an
		interval, while a sampled branch remains a sample of the complete sum. */
		/* A learned rate is neither a fresh exact observation nor a one-sided
		bound. UNION must preserve that provenance instead of upgrading it to an
		exact count merely because no branch reports a sampling limit. */
		(if has_feedback (quote feedback)
			(if (or has_sampled (and has_lower has_upper))
				(quote sampled)
				(if has_lower (quote lower_bound)
					(if has_upper (quote upper_bound) (quote exact))))))))

(define planner_query_block_input_rows (lambda (block)
	(planner_add_estimates (map (qb_sources block) planner_source_row_count))))

(define planner_stage_input_rows_expr (lambda (input)
	(if (union_block? input)
		(list 'planner_add_estimates
			(cons 'list (map (union_branches input) planner_stage_input_rows_expr)))
		(query_block? input)
		(list 'planner_add_estimates
			(cons 'list (map (qb_sources input) planner_source_row_count_expr)))
		(source_is_base_table? input) (planner_source_row_count_expr input)
		nil)))

(define planner_stage_input_rows (lambda (input)
	(if (union_block? input)
		(planner_add_estimates (map (union_branches input) planner_stage_input_rows))
		(if (query_block? input)
			(planner_query_block_input_rows input)
			(if (source_is_base_table? input)
				(planner_source_row_count input)
				nil)))))

/* Equality bindings for every column of a unique key are a cardinality proof,
not a selectivity guess: the branch can return at most one row for any runtime
binding. Runtime sampling may still report the table-wide fallback before the
corresponding autoindex exists. Cap that estimate here so UNION membership
planning preserves the proven bound without consulting index availability. */
(define planner_unique_point_filter_estimate (lambda (src condition estimate)
	(if (not (join_optimizer_source_constant_unique_point?
		(list src) (source_alias src) src condition))
		estimate
		(begin
			(define input_rows (planner_source_row_count src))
			(define base (coalesceNil estimate (list
				(list (quote input) input_rows)
				(list (quote population) (quote table_rows))
				(list (quote coverage) (quote exact)))))
			(qassoc_set
				(qassoc_set
					(qassoc_set base (quote rows)
						(min 1 (coalesceNil (qassoc_get base (quote rows) nil) 1)))
					(quote estimated_rows)
					(min 1 (coalesceNil (qassoc_get base (quote estimated_rows) nil) 1)))
				(quote capped) false)))))

/* Result cardinality and the input consumed by a residual matcher are distinct
cost inputs. Learned output rates must not erase measured access work. Neither
quantity proves membership: the residual predicate is always retained. */
(define planner_filter_input_rows (lambda (estimate fallback)
	(coalesceNil (qassoc_get estimate (quote filter_input_rows) nil)
		(if (equal? (qassoc_get estimate (quote population) nil) (quote index_hook_candidates))
			(qassoc_get estimate (quote rows) fallback) fallback))))

(define planner_stage_filter_estimate (lambda (input max_rows tx planning_session)
	(if (union_block? input)
		(begin
			(define branch_estimates (map (union_branches input) (lambda (branch)
				(planner_stage_filter_estimate branch max_rows tx planning_session))))
			(define available (filter branch_estimates (lambda (estimate) (not (nil? estimate)))))
			(if (empty_list? available)
				nil
				(begin
					(define rows (planner_add_estimates (map available (lambda (estimate)
						(qassoc_get estimate (quote rows) nil)))))
					(define input_rows (planner_add_estimates (map available (lambda (estimate)
						(qassoc_get estimate (quote input) nil)))))
					(define sampled_rows (planner_add_estimates (map available (lambda (estimate)
						(qassoc_get estimate (quote sampled) nil)))))
					(define estimated_rows (planner_add_estimates (mapIndex branch_estimates (lambda (i estimate)
						(if (nil? estimate) (planner_stage_input_rows (nth (union_branches input) i))
							(qassoc_get estimate 'estimated_rows (qassoc_get estimate 'rows nil)))))))
					(define capped (or (>= rows max_rows)
						(reduce available (lambda (found estimate)
							(or found (qassoc_get estimate (quote capped) false)))
							false)))
					(list
						(list (quote rows) rows)
						(list (quote capped) capped)
						(list (quote sampled) sampled_rows)
						(list (quote input) input_rows)
						(list (quote filter_input_rows) (planner_add_estimates
							(map available (lambda (estimate)
								(planner_filter_input_rows estimate (qassoc_get estimate (quote input) nil))))))
						(list (quote estimated_rows) estimated_rows)
						(list (quote population) (planner_merge_estimate_population available))
						(list (quote coverage) (planner_merge_estimate_coverage available))
						(list 'filter_cost_observation (list (list 'branch_cost_observations
							(map branch_estimates (lambda (estimate)
								(qassoc_get estimate 'filter_cost_observation nil))))))))))
		(if (query_block? input)
			(if (single_source? (qb_sources input))
				(begin
					(define src (car (qb_sources input)))
					(define condition (combine_where (qb_where input) (source_join_expr src)))
					(planner_unique_point_filter_estimate src condition
						(planner_source_filter_estimate src condition max_rows tx planning_session)))
				nil)
			nil))))

(define membership_expr_has_driver_alternative? (lambda (expr)
	(match expr
		(cons head tail) (begin
			(define is_or (or (equal? head (quote or)) (equal? head (symbol "or"))))
			(define has_membership (and is_or (reduce tail (lambda (found item)
				(or found (expr_contains_membership_truth? item))) false)))
			(define has_driver (and is_or (reduce tail (lambda (found item)
				(or found (not (expr_contains_membership_truth? item)))) false)))
			(or (and has_membership has_driver)
				(reduce tail (lambda (found item)
					(or found (membership_expr_has_driver_alternative? item))) false)))
		_ false)))

(define membership_driver_local_filter (lambda (driver block)
	(begin
		(define default_alias (qassoc_get (qb_facts block) (quote default_alias)
			(source_alias driver)))
		/* A promoted presence stage may already be absent from sources while
		its output is still referenced by this predicate. Prove locality positively:
		a negative check against the remaining aliases would sample that unbound
		stage output as nil and incorrectly estimate zero driver rows. */
		(combine_where_terms
			(filter (split_and_terms (membership_driver_filter (qb_where block))) (lambda (term)
				(expr_only_refs_alias? default_alias (source_alias driver) term)))
			true))))

(define membership_aggregate_pushdown_driver_rows (lambda (block)
	(begin
		(define pushdown (qassoc_get (qb_facts block) (quote aggregate_pushdown) nil))
		(if (nil? pushdown)
			nil
			(qassoc_get pushdown (quote estimated_driver_rows) nil)))))

/* Physical costing needs the amount of scalar work, not a speculative copy of
each alternative plan. This walker visits the already canonical expression
once; get_column is a leaf because column reads are costed independently. */
(define physical_text_scan_operation? (lambda (expr)
	(match expr
		((symbol strlike) _value _pattern _collation _escape) true
		((symbol strlike) _value _pattern _collation) true
		((quote strlike) _value _pattern _collation _escape) true
		((quote strlike) _value _pattern _collation) true
		((symbol strlike_cs) _value _pattern _collation _escape) true
		((symbol strlike_cs) _value _pattern _collation) true
		((quote strlike_cs) _value _pattern _collation _escape) true
		((quote strlike_cs) _value _pattern _collation) true
		_ false)))

/* Every text predicate must decode its input regardless of result selectivity.
REBUILD already walks every base value, so its exact average byte width lets
costing distinguish short labels from large text documents without building
either physical alternative or sampling the table again. */
(define physical_expression_work_profile (lambda (src expr planning_session)
	(match expr
		((symbol get_column) _tblvar _tbl_ignorecase _col _col_ignorecase)
		(list (list (quote operations) 0) (list (quote depth) 0)
			(list (quote broad_text_matches) 0) (list (quote broad_text_average_bytes) 0))
		((quote get_column) _tblvar _tbl_ignorecase _col _col_ignorecase)
		(list (list (quote operations) 0) (list (quote depth) 0)
			(list (quote broad_text_matches) 0) (list (quote broad_text_average_bytes) 0))
		(cons head tail) (begin
			(define children (map tail (lambda (child)
				(physical_expression_work_profile src child planning_session))))
			(define own (if (symbol? head) 1 0))
			(list
				(list (quote operations) (+ own (reduce children (lambda (total child)
					(+ total (qassoc_get child (quote operations) 0))) 0)))
				(list (quote depth) (+ own (reduce children (lambda (depth child)
					(max depth (qassoc_get child (quote depth) 0))) 0)))
				(list (quote broad_text_matches) (+
					(if (physical_text_scan_operation? expr) 1 0)
					(reduce children (lambda (total child)
						(+ total (qassoc_get child (quote broad_text_matches) 0))) 0)))
				(list (quote broad_text_average_bytes) (+
					(if (physical_text_scan_operation? expr)
						(reduce (extract_columns_for_alias src (car tail)) (lambda (total column)
							(+ total (coalesceNil
								(planner_column_average_value_bytes src column) 0))) 0)
						0)
					(reduce children (lambda (total child)
						(+ total (qassoc_get child (quote broad_text_average_bytes) 0))) 0)))))
		_ (list (list (quote operations) 0) (list (quote depth) 0)
			(list (quote broad_text_matches) 0) (list (quote broad_text_average_bytes) 0)))))

(define membership_source_work_profile (lambda (src condition map_expr planning_session)
	(begin
		(define input_rows (planner_source_row_count src))
		(define filter_columns (extract_columns_for_alias src condition))
		(define map_columns (extract_columns_for_alias src map_expr))
		(define expression_work (physical_expression_work_profile src condition planning_session))
		(define broad_text_average_bytes (qassoc_get expression_work (quote broad_text_average_bytes) 0))
		(list
			(list (quote scan_invocations) 1)
			(list (quote input_rows) input_rows)
			(list (quote filter_columns) (count filter_columns))
			(list (quote map_columns) (count map_columns))
			(list (quote expression_operations) (qassoc_get expression_work (quote operations) 0))
			(list (quote expression_depth) (qassoc_get expression_work (quote depth) 0))
			(list (quote broad_text_match_rows)
				(if (number? input_rows)
					(* input_rows (qassoc_get expression_work (quote broad_text_matches) 0)) nil))
			(list (quote broad_text_match_bytes)
				(if (number? input_rows) (* input_rows broad_text_average_bytes) nil))
			(list (quote filter_value_rows)
				(if (number? input_rows) (* input_rows (count filter_columns)) nil))
			(list (quote expression_operation_rows)
				(if (number? input_rows)
					(* input_rows (qassoc_get expression_work (quote operations) 0)) nil))))))

(define membership_candidate_branch_work_profile (lambda (branch planning_session)
	(if (and (query_block? branch) (candidate_recset_branch_supported? branch))
		(begin
			(define sources (qb_sources branch))
			(define tree (query_block_join_plan branch sources))
			(define ordered_sources (join_optimizer_sources_for_order
				sources (join_optimizer_tree_aliases tree)))
			(define default_alias (qassoc_get (qb_facts branch)
				(quote default_alias) (source_alias (car sources))))
			(define terms (candidate_recset_branch_terms branch tree))
			(membership_merge_candidate_work_profiles
				(map ordered_sources (lambda (src)
					(begin
						(define alias (source_alias src))
						(define local_condition (combine_where_terms
							(filter terms (lambda (term)
								(begin
									(define aliases (join_hypergraph_expr_aliases
										default_alias (source_aliases sources) term))
									(or (and (equal? alias (source_alias (car ordered_sources)))
										(empty_list? aliases))
										(and (single_source? aliases) (equal? (car aliases) alias))))))
							true))
						/* Join-key columns are map work: they feed the next RecSet
						projection even though they are not visible SQL output. */
						(membership_source_work_profile src local_condition
							(list terms (query_block_first_expr branch)) planning_session))))))
		nil)))

(define membership_merge_candidate_work_profiles (lambda (profiles)
	(reduce profiles (lambda (combined profile)
		(if (nil? profile)
			combined
			(list
				(list (quote scan_invocations) (+
					(qassoc_get combined (quote scan_invocations) 0)
					(qassoc_get profile (quote scan_invocations) 0)))
				(list (quote input_rows) (+
					(coalesceNil (qassoc_get combined (quote input_rows) nil) 0)
					(coalesceNil (qassoc_get profile (quote input_rows) nil) 0)))
				(list (quote filter_columns) (max
					(qassoc_get combined (quote filter_columns) 0)
					(qassoc_get profile (quote filter_columns) 0)))
				(list (quote map_columns) (max
					(qassoc_get combined (quote map_columns) 0)
					(qassoc_get profile (quote map_columns) 0)))
				(list (quote expression_operations) (max
					(qassoc_get combined (quote expression_operations) 0)
					(qassoc_get profile (quote expression_operations) 0)))
				(list (quote expression_depth) (max
					(qassoc_get combined (quote expression_depth) 0)
					(qassoc_get profile (quote expression_depth) 0)))
				(list (quote broad_text_match_rows) (+
					(coalesceNil (qassoc_get combined (quote broad_text_match_rows) nil) 0)
					(coalesceNil (qassoc_get profile (quote broad_text_match_rows) nil) 0)))
				(list (quote broad_text_match_bytes) (+
					(coalesceNil (qassoc_get combined (quote broad_text_match_bytes) nil) 0)
					(coalesceNil (qassoc_get profile (quote broad_text_match_bytes) nil) 0)))
				(list (quote filter_value_rows) (+
					(coalesceNil (qassoc_get combined (quote filter_value_rows) nil) 0)
					(coalesceNil (qassoc_get profile (quote filter_value_rows) nil) 0)))
				(list (quote expression_operation_rows) (+
					(coalesceNil (qassoc_get combined (quote expression_operation_rows) nil) 0)
					(coalesceNil (qassoc_get profile (quote expression_operation_rows) nil) 0))))))
		'())))

(define membership_candidate_work_profile (lambda (stage planning_session)
	(begin
		(define input (gs_input stage))
		(if (union_block? input)
			(membership_merge_candidate_work_profiles
				(map (union_branches input) (lambda (branch)
					(membership_candidate_branch_work_profile branch planning_session))))
			(if (query_block? input)
				(membership_candidate_branch_work_profile input planning_session)
				(if (source_is_base_table? input)
					(membership_source_work_profile input
						(coalesceNil (qassoc_get (gs_facts stage) (quote condition) true) true)
						(gs_keys stage) planning_session)
					'()))))))

(define membership_candidate_work_facts (lambda (stage planning_session)
	(begin
		(define work (membership_candidate_work_profile stage planning_session))
		(list
			/* UNION candidates project RecSets directly from their branches. Every
			other supported candidate carrier reads a prepared group-stage cache. */
			(list (quote membership_candidate_cache_backed)
				(not (union_block? (gs_input stage))))
			(list (quote membership_driver_cache_backed)
				(and (not (union_block? (gs_input stage)))
					(nil? (recset_domain_source (gs_input stage)))))
			(list (quote membership_candidate_scan_invocations) (qassoc_get work (quote scan_invocations) 1))
			(list (quote membership_candidate_filter_columns) (qassoc_get work (quote filter_columns) 0))
			(list (quote membership_candidate_map_columns) (qassoc_get work (quote map_columns) (count (gs_keys stage))))
			(list (quote membership_candidate_expression_operations) (qassoc_get work (quote expression_operations) 0))
			(list (quote membership_candidate_expression_depth) (qassoc_get work (quote expression_depth) 0))
			(list (quote membership_candidate_index_filter_rows) (qassoc_get work (quote input_rows) nil))
			(list (quote membership_candidate_broad_text_match_rows) (qassoc_get work (quote broad_text_match_rows) 0))
			(list (quote membership_candidate_broad_text_match_bytes) (qassoc_get work (quote broad_text_match_bytes) 0))
			(list (quote membership_candidate_filter_value_rows) (qassoc_get work (quote filter_value_rows) nil))
			(list (quote membership_candidate_expression_operation_rows) (qassoc_get work (quote expression_operation_rows) nil))))))

(define membership_driver_work_profile (lambda (driver sources block planning_session)
	(if (nil? driver)
		'()
		(begin
			(define condition (membership_driver_local_filter driver block))
			(define profile (membership_source_work_profile driver condition
				(list (qb_fields block) (qb_group block) (qb_having block)
					(qb_order block) (qb_hidden block)) planning_session))
			/* Stage rebinding may replace base get_column leaves before this point.
			The output arity is still a cheap lower bound for values the scan mapper
			must produce, and preserves the distinction between narrow and wide
			consumers without constructing either physical alternative. */
			(qassoc_set profile (quote map_columns)
				(max (qassoc_get profile (quote map_columns) 0) (count (qb_fields block))))))))

/* Count row-rejecting relations which remain after the membership carrier.
This fact must be captured while the complete logical source set is still
available: physical membership rewriting removes the candidate relation and
probe promotion may replace a correlated LEFT JOIN by an expression marker.
Each surviving non-membership relation is one downstream probe unit; nested
work remains part of that relation's calibrated per-probe cost. Sibling
membership stages are alternatives within the same canonical predicate and
are already represented by membership_candidate_probe_branches. Counting them
again here would make one carrier choice recursively tax the others.
Projection-only LEFT JOINs do not reject rows and therefore do not affect the
carrier crossover. */
(define membership_downstream_probe_branches (lambda (stage driver sources block)
	(if (nil? driver)
		0
		(begin
			(define default_alias (qassoc_get (qb_facts block)
				(quote default_alias) (source_alias driver)))
			(count (filter (coalesceNil sources '()) (lambda (src)
				(begin
					(define relation (source_relation src))
					(define downstream_stage (if (stage_output_relation? relation)
						(stage_by_id (qb_stages block) (stage_output_relation_id relation)) nil))
					(define downstream_purpose (if (group_stage? downstream_stage)
						(qassoc_get (gs_facts downstream_stage) (quote purpose) nil) nil))
					(and (not (equal? (source_alias src) (source_alias driver)))
						(and (not (and (stage_output_relation? relation)
							(equal? (stage_output_relation_id relation) (gs_id stage))))
							(and (not (contains? (list (quote in_membership) (quote in_candidate))
								downstream_purpose))
								(or (not (source_outer? src))
									(expr_refs_alias? default_alias (source_alias src)
										(qb_where block)))))))))))))))

(define candidate_reorder_telemetry (lambda (stage sources block planning_session tx)
	(begin
		(define driver (reduce (coalesceNil sources '()) (lambda (found src)
			(if (not (nil? found)) found
				(if (source_is_base_table? src) src nil))) nil))
		/* COUNT pushdown can replace the base driver with an aggregate-partition
		stage before membership reorder. Preserve the already costed base-row work
		from that logical fact instead of turning the physical choice into an
		unknown-cost fallback. */
		(define driver_input_rows (if (nil? driver)
			(membership_aggregate_pushdown_driver_rows block)
			(planner_source_row_count driver)))
		(define driver_estimate (if (nil? driver)
			nil
			(planner_source_filter_estimate driver
				(membership_driver_local_filter driver block) 512 tx planning_session)))
		(define driver_rows (membership_estimated_work_rows driver_estimate driver_input_rows))
		(define candidate_rows (planner_stage_input_rows (gs_input stage)))
		(define candidate_probe_branches (if (union_block? (gs_input stage))
			(count (union_branches (gs_input stage)))
			1))
		(define candidate_estimate (planner_stage_filter_estimate
			(gs_input stage) 512 tx planning_session))
		(define estimate_matching_rows (qassoc_get candidate_estimate (quote rows) nil))
		(define estimate_rows (qassoc_get candidate_estimate (quote estimated_rows)
			estimate_matching_rows))
		(define estimate_capped (qassoc_get candidate_estimate (quote capped) false))
		(define estimate_input (qassoc_get candidate_estimate (quote input) nil))
		(define estimate_sampled (qassoc_get candidate_estimate (quote sampled) nil))
		(define estimate_population (planner_estimate_population candidate_estimate))
		(define estimate_coverage (planner_estimate_coverage candidate_estimate))
		/* estimated_rows has already been scaled to the full candidate input.
		Classify it against that same population; comparing it with sampled rows
		mixes units and labels most capped selective estimates as broad. */
		(define estimate_ratio_broad (and
			(and (number? estimate_rows) (and (number? candidate_rows) (> candidate_rows 0)))
			(>= (* estimate_rows 4) candidate_rows)))
		(define driver_alternative (membership_expr_has_driver_alternative? (qb_where block)))
		(define class (if (or estimate_ratio_broad
			(if driver_alternative (candidate_stage_broad? stage planning_session) false)) (quote broad) (quote selective)))
		/* Preserve the exact logical decision previously made from the planning
		session. Physical preparation no longer has implicit access to that scope. */
		(define base_sources (filter (qb_sources block) source_is_base_table?))
		(define broad_driver_probe_preferred (and (source_is_base_table? (gs_input stage))
			(and (single_source? base_sources)
				(and (query_limit_active? (qb_offset block) (qb_limit block))
					(and (order_items_belong_to_source? (car base_sources) (qb_order block))
						(expr_contains_broad_text_match?
							(coalesceNil (qassoc_get (gs_facts stage) (quote condition) true) true)
							planning_session))))))
		(define ordered_driver (if (nil? driver) false
			(or (source_order_limit_driver? driver (qb_order block) (qb_limit block))
				(source_row_number_limit_driver? (qb_stages block) driver))))
		(define consumer (if (query_block_has_aggregates? block) (quote aggregate)
			(if ordered_driver (quote order_limit) (quote filter))))
		(define candidate_work (membership_candidate_work_profile stage planning_session))
		/* Index hooks narrow the rows which reach the residual predicate but do not
		replace it. Cost filter callbacks and text bytes over that conservative
		candidate bound, not over the complete source. Keep the logical cardinality
		separate: an approximate hook upper bound is physical work, not proof that
		those rows satisfy LIKE/MATCH. */
		(define index_filter_rows (min candidate_rows
			(planner_filter_input_rows candidate_estimate candidate_rows)))
		(define index_filter_fraction (if (and (number? candidate_rows) (> candidate_rows 0))
			(min 1 (/ index_filter_rows candidate_rows)) 1))
		(define driver_work (membership_driver_work_profile driver sources block planning_session))
		(list
			(list (quote membership_stage_id) (gs_id stage))
			(list (quote membership_selectivity_class) class)
			(list (quote membership_broad_driver_probe_preferred) broad_driver_probe_preferred)
			(list (quote membership_driver_rows) driver_rows)
			(list (quote membership_local_filter_rows) driver_rows)
			(list (quote membership_driver_input_rows) driver_input_rows)
			(list (quote membership_driver_estimate_capped)
				(qassoc_get driver_estimate (quote capped) false))
			(list (quote membership_candidate_input_rows) candidate_rows)
			(list (quote membership_candidate_estimated_rows) estimate_rows)
			(list 'membership_candidate_filter_cost_observation
				(qassoc_get candidate_estimate 'filter_cost_observation nil))
			(list 'membership_driver_filter_cost_observation
				(qassoc_get driver_estimate 'filter_cost_observation nil))
			(list (quote membership_candidate_matching_rows) estimate_matching_rows)
			(list (quote membership_candidate_estimate_capped) estimate_capped)
			(list (quote membership_candidate_estimate_input) estimate_input)
			(list (quote membership_candidate_estimate_sampled) estimate_sampled)
			(list (quote membership_candidate_estimate_population) estimate_population)
			(list (quote membership_candidate_estimate_coverage) estimate_coverage)
			(list (quote membership_candidate_probe_branches) candidate_probe_branches)
			(list (quote membership_downstream_probe_branches)
				(membership_downstream_probe_branches stage driver sources block))
			(list (quote membership_candidate_scan_invocations) (qassoc_get candidate_work (quote scan_invocations) candidate_probe_branches))
			(list (quote membership_candidate_filter_columns) (qassoc_get candidate_work (quote filter_columns) 0))
			(list (quote membership_candidate_map_columns) (qassoc_get candidate_work (quote map_columns) (count (gs_keys stage))))
			(list (quote membership_candidate_cache_map_columns) (+ (count (gs_keys stage)) (count (gs_aggregates stage))))
			(list (quote membership_candidate_cache_backed) (not (union_block? (gs_input stage))))
			(list (quote membership_candidate_expression_operations) (qassoc_get candidate_work (quote expression_operations) 0))
			(list (quote membership_candidate_expression_depth) (qassoc_get candidate_work (quote expression_depth) 0))
			(list (quote membership_candidate_index_filter_rows) index_filter_rows)
			(list (quote membership_candidate_broad_text_match_rows)
				(* (qassoc_get candidate_work (quote broad_text_match_rows) 0) index_filter_fraction))
			(list (quote membership_candidate_broad_text_match_bytes)
				(* (qassoc_get candidate_work (quote broad_text_match_bytes) 0) index_filter_fraction))
			(list (quote membership_candidate_filter_value_rows)
				(* index_filter_fraction (coalesceNil (qassoc_get candidate_work (quote filter_value_rows) nil)
					(if (number? candidate_rows)
						(* candidate_rows (qassoc_get candidate_work (quote filter_columns) 0)) 0))))
			(list (quote membership_candidate_expression_operation_rows)
				(* index_filter_fraction (coalesceNil (qassoc_get candidate_work (quote expression_operation_rows) nil)
					(if (number? candidate_rows)
						(* candidate_rows (qassoc_get candidate_work (quote expression_operations) 0)) 0))))
			(list (quote membership_driver_scan_invocations) (qassoc_get driver_work (quote scan_invocations) (if (nil? driver) 0 1)))
			(list (quote membership_driver_filter_columns) (qassoc_get driver_work (quote filter_columns) 0))
			(list (quote membership_driver_map_columns) (qassoc_get driver_work (quote map_columns) 0))
			(list (quote membership_driver_expression_operations) (qassoc_get driver_work (quote expression_operations) 0))
			(list (quote membership_driver_expression_depth) (qassoc_get driver_work (quote expression_depth) 0))
			(list (quote membership_driver_alternative) driver_alternative)
			(list (quote membership_order_limit) (planner_literal_value (qb_limit block) planning_session))
			(list (quote membership_order_offset)
				(coalesceNil (planner_literal_value (qb_offset block) planning_session) 0))
			(list (quote membership_order_limit_driver) ordered_driver)
			(list (quote membership_consumer) consumer)))))

(define stage_reorder_telemetry (lambda (stage)
	(list
		(list (quote group_requirement) (list
			(list (quote purpose) (qassoc_get (gs_facts stage) (quote purpose) nil))
			(list (quote input_rows) (planner_stage_input_rows (gs_input stage)))
			(list (quote domain_count) (count (gs_domain stage)))
			(list (quote key_count) (count (gs_keys stage)))
			(list (quote reuse) 1))))))

/* Probe lowering can consume a stage far from the query block that discovered
it. Stamping the discovering block's catalog onto the immutable stage lets
lower_group_stage_prepare_using resolve nested dependencies without threading
a second global catalog through every physical expression helper. */
(define group_stage_with_stage_catalog (lambda (stage catalog)
	(if (nil? stage)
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
			(qassoc_set (gs_facts stage) (quote stage_catalog) catalog)))))

(define group_stage_with_reorder_facts (lambda (stage)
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
		(merge (list (stage_reorder_telemetry stage) (gs_facts stage))))))

(define membership_driver_strategy_for_telemetry (lambda (telemetry)
	(if (qassoc_get telemetry (quote membership_order_limit_driver) false)
		(quote driver_order_membership_probe)
		(quote driver_filter_join_probe))))

(define query_block_with_reorder_facts (lambda (block facts)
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
		(merge (list facts (qb_facts block))))))

(define driver_membership_probe_expr (lambda (stage probe)
	(list (quote and)
		(list (quote not) (list (quote nil?) probe))
		(list (quote driver_membership_probe) stage probe))))

/* A driver-side subscan can evaluate UNION branches lazily only when every
branch is one base-table probe. Joined branches instead expose a complete
relational RecSet carrier; choosing a subscan for them would make the later
consumer rebuild that relation once per driver row. */
(define membership_driver_subscan_supported? (lambda (stage)
	(begin
		(define input (gs_input stage))
		(if (union_block? input)
			(reduce (union_branches input) (lambda (supported branch)
				(and supported
					(and (query_block? branch)
						(and (single_source? (qb_sources branch))
							(source_is_base_table? (car (qb_sources branch))))))) true)
			(if (query_block? input)
				(and (single_source? (qb_sources input))
					(source_is_base_table? (car (qb_sources input))))
				(source_is_base_table? input))))))

(define driver_membership_probe_expr_for_strategy (lambda (stage probe strategy)
	(if (and (equal? strategy (quote driver_filter_join_probe))
		(membership_driver_subscan_supported? stage))
		(list (quote and)
			(list (quote not) (list (quote nil?) probe))
			(list (quote driver_membership_subscan_probe) stage probe))
		(driver_membership_probe_expr stage probe))))

(define logical_membership_probe_expr (lambda (stage probe)
	(list (quote and)
		(list (quote not) (list (quote nil?) probe))
		(list (quote membership_requirement_probe) stage probe))))

(define membership_truth_parts (lambda (expr)
	(match expr
		((symbol membership_truth) probe stage_alias count_col)
		(list probe stage_alias count_col)
		((quote membership_truth) probe stage_alias count_col)
		(list probe stage_alias count_col)
		_ nil)))

/* Physical membership selection operates only on the canonical primitive. It
must not inspect parser expressions or table names. Extend its capability and
cost inputs when a new physical strategy is added; keep SQL-shape recognition
in the canonicalization functions above. */

(define membership_truth_stage (lambda (stages sources stage_alias)
	(begin
		(define src (source_for_alias sources nil stage_alias false))
		(if (or (nil? src) (not (stage_output_relation? (source_relation src))))
			nil
			(stage_by_id stages (stage_output_relation_id (source_relation src)))))))

(define expr_contains_membership_truth? (lambda (expr)
	(if (not (nil? (membership_truth_parts expr)))
		true
		(match expr
			(cons _head tail) (reduce tail (lambda (found item)
				(or found (expr_contains_membership_truth? item))) false)
			_ false))))

(define membership_estimated_work_rows (lambda (estimate fallback)
	(if (nil? estimate)
		fallback
		(if (qassoc_get estimate (quote capped) false)
			(coalesceNil (qassoc_get estimate (quote input) nil) fallback)
			(coalesceNil (qassoc_get estimate (quote rows) nil) fallback)))))

/* Only rows examined independently of the predicate's access index form a
selectivity sample. Once an index or RecSet has restricted the iterator,
sampled means "index candidates examined", not "table rows sampled". A capped
restricted estimate is therefore merely a lower bound and must not be
extrapolated as though the iterator were an unbiased table sample. */
(define planner_estimated_matching_rows (lambda (estimate input_rows fallback)
	(if (nil? estimate)
		fallback
		(begin
			(define rows (qassoc_get estimate (quote rows) nil))
			(define sampled_input (qassoc_get estimate (quote sampled) nil))
			(define coverage (planner_estimate_coverage estimate))
			/* A random-shard estimate is a population sample even when the shard was
			read to completion. Scale that sample exactly once here. Zero observed
			matches retain the expression prior because one shard cannot prove that
			the complete table is empty for the predicate. */
			(if (and (equal? coverage (quote sampled))
				(and (number? input_rows)
					(and (number? rows) (and (number? sampled_input) (> sampled_input 0)))))
				(if (and (equal? rows 0)
					(number? (qassoc_get estimate (quote fallback_selectivity) nil)))
					(* input_rows (qassoc_get estimate (quote fallback_selectivity) 1))
					(min input_rows (* input_rows (/ rows sampled_input))))
				(if (and (qassoc_get estimate (quote capped) false)
					(and (number? input_rows)
						(and (number? rows) (and (number? sampled_input) (> sampled_input 0)))))
					(if (equal? coverage (quote lower_bound))
						(begin
							(define fallback_selectivity
								(qassoc_get estimate (quote fallback_selectivity) nil))
							(if (number? fallback_selectivity)
								(min input_rows (max rows (* input_rows fallback_selectivity)))
								(coalesceNil fallback input_rows)))
						(min input_rows (* input_rows (/ rows sampled_input))))
					(coalesceNil rows fallback)))))))

(define membership_driver_filter (lambda (condition)
	/* Only top-level conjuncts which do not contain membership are guaranteed
	to restrict every evaluation of the membership formula. Predicates inside
	an OR branch cannot reduce the driver cost: a sibling may still admit the
	row. Keeping this estimate conservative is preferable to choosing a RecSet
	from an invalid branch-local selectivity assumption. */
	(combine_where_terms
		(filter (split_and_terms (coalesceNil condition true)) (lambda (term)
			(not (expr_contains_membership_truth? term))))
		true)))

(define membership_work_value (lambda (work key fallback)
	(coalesceNil (qassoc_get work key nil) fallback)))

(define membership_candidate_filter_value_rows (lambda (candidate_input_rows work)
	(membership_work_value work (quote membership_candidate_filter_value_rows)
		(* candidate_input_rows
			(membership_work_value work (quote membership_candidate_filter_columns) 0)))))

(define membership_candidate_expression_operation_rows (lambda (candidate_input_rows work)
	(membership_work_value work (quote membership_candidate_expression_operation_rows)
		(* candidate_input_rows
			(membership_work_value work (quote membership_candidate_expression_operations) 0)))))

(define membership_projected_driver_rows (lambda (candidate_input_rows candidate_rows driver_rows work)
	(* driver_rows (membership_candidate_density candidate_input_rows candidate_rows work))))

(define membership_candidate_density (lambda (candidate_input_rows candidate_rows work)
	(begin
		(define branches (max 1 (membership_work_value work (quote membership_candidate_probe_branches) 1)))
		/* A projected key can match at most one row on a unique driver.
		RHS selectivity alone describes coverage of its own domain, which
		may be much smaller than the ordered relation being scanned. */
		(define candidate_domain_rows (max (/ candidate_input_rows branches)
			(membership_work_value work (quote membership_unique_driver_rows) 0)))
		(if (> candidate_domain_rows 0)
			(min 1 (/ candidate_rows candidate_domain_rows))
			0))))

(define membership_driver_input_rows (lambda (driver_rows work)
	(coalesceNil (membership_work_value work (quote membership_driver_input_rows) nil)
		driver_rows)))

/* An ordered scan can stop only after it has visited enough rows to obtain the
requested number of membership hits. This estimate uses logical cardinalities
and the already available predicate profile; it does not construct either
physical alternative. */
(define membership_expected_driver_rows_visited (lambda (candidate_input_rows candidate_rows driver_rows work)
	(begin
		(define driver_input_rows (membership_driver_input_rows driver_rows work))
		(if (not (membership_work_value work (quote membership_order_limit_driver) false))
			driver_rows
			(begin
				(define local_filter_rows
					(membership_work_value work (quote membership_local_filter_rows) driver_input_rows))
				(define local_filter_density (if (> driver_input_rows 0)
					(min 1 (/ local_filter_rows driver_input_rows)) 0))
				(define density (*
					(membership_candidate_density candidate_input_rows candidate_rows work)
					local_filter_density))
				(define requested_rows (+ driver_rows
					(membership_work_value work (quote membership_order_offset) 0)))
				(if (> density 0)
					(min driver_input_rows (/ requested_rows density))
					driver_input_rows))))))

(define membership_common_scan_cost (lambda (candidate_input_rows candidate_rows driver_rows candidate_map_columns ordered_scan_invocations work)
	(begin
		(define scan_invocations (+
			(membership_work_value work (quote membership_candidate_scan_invocations) 1)
			(membership_work_value work (quote membership_driver_scan_invocations) 1)))
		(define filter_value_rows (+
			(membership_candidate_filter_value_rows candidate_input_rows work)
			(* driver_rows (membership_work_value work (quote membership_driver_filter_columns) 0))))
		(define driver_map_rows (membership_work_value work
			(quote membership_driver_map_rows)
			(membership_projected_driver_rows
				candidate_input_rows candidate_rows driver_rows work)))
		(define map_value_rows (+
			(* candidate_rows candidate_map_columns)
			(* driver_map_rows
				(membership_work_value work (quote membership_driver_map_columns) 0))))
		(define expression_operation_rows (+
			(membership_candidate_expression_operation_rows candidate_input_rows work)
			(* driver_rows (membership_work_value work (quote membership_driver_expression_operations) 0))))
		(planner_cost
			(+ (* scan_invocations planner_membership_scan_invocation_ns)
				(* ordered_scan_invocations
					planner_membership_ordered_scan_invocation_ns))
			(+
				(* (+ candidate_input_rows driver_rows) planner_membership_scan_row_ns)
				(* filter_value_rows planner_membership_filter_column_row_ns)
				(* map_value_rows planner_membership_map_column_row_ns)
				(* expression_operation_rows planner_membership_expression_operation_row_ns))
			0 0 0 0 0 0 driver_rows 0.75))))

(define membership_projection_cost_preferred? (lambda (candidate_input_rows candidate_rows driver_rows work)
	(if (or (nil? candidate_input_rows) (or (nil? candidate_rows) (nil? driver_rows)))
		false
		(planner_cost_better?
			(membership_projection_cost candidate_input_rows candidate_rows driver_rows work)
			(membership_ordered_driver_probe_cost candidate_input_rows candidate_rows driver_rows work)))))

(define membership_integer_log2_ceil_from (lambda (rows power bits)
	(if (>= power rows)
		bits
		(membership_integer_log2_ceil_from rows (* power 2) (+ bits 1)))))

(define membership_ordered_recset_sort_work (lambda (rows)
	(if (<= rows 1)
		rows
		(* rows (membership_integer_log2_ceil_from rows 1 0)))))

/* Once an exact target RecSet exists, storage adaptively chooses between
sorting its inverse base-index positions and walking the ordered base-index
prefix with membership checks. These are equivalent kernels of one scan
operator, not planner alternatives. The carrier planner still needs their
minimum estimated cost when comparing carrier construction with RHS probes or
batching. A statistics-dependent change of that outer inequality is already
owned by the membership-carrier guard; do not create another consumer guard. */
(define membership_adaptive_ordered_consumer (lambda (candidate_input_rows candidate_rows driver_rows projected_rows work)
	(if (not (membership_work_value work (quote membership_order_limit_driver) false))
		(list projected_rows 0 0 (quote unordered_recset))
		(begin
			(define visited_rows (membership_expected_driver_rows_visited
				candidate_input_rows candidate_rows driver_rows work))
			(define sort_work (membership_ordered_recset_sort_work projected_rows))
			(define inverse_cost (* sort_work
				planner_membership_ordered_recset_sort_unit_ns))
			(define base_cost (* visited_rows (+
				planner_membership_scan_row_ns
				planner_membership_recset_probe_row_ns)))
			(if (< inverse_cost base_cost)
				(list projected_rows sort_work 0 (quote ordered_inverse_recset))
				(list visited_rows 0 visited_rows (quote ordered_base_membership)))))))

(define membership_candidate_match_cost (lambda (candidate_input_rows work)
	(planner_cost 0
		(+
			(* (membership_work_value work (quote membership_candidate_broad_text_match_rows) 0)
				planner_membership_broad_text_match_row_ns)
			(* (membership_work_value work (quote membership_candidate_broad_text_match_bytes) 0)
				planner_membership_broad_text_match_byte_ns))
		0 0 0 0 0 0 candidate_input_rows 0.55)))

(define membership_projection_cost (lambda (candidate_input_rows candidate_rows driver_rows work)
	(begin
		/* FK projection must visit the target relation even when the downstream
		ordered consumer accepts only a small LIMIT window. */
		(define projection_rows (membership_driver_input_rows driver_rows work))
		(define projected_rows (membership_projected_driver_rows
			candidate_input_rows candidate_rows projection_rows work))
		(define candidate_cache_cost (if
			(membership_work_value work (quote membership_candidate_cache_backed) false)
			(planner_cost planner_membership_group_cache_startup_ns 0 0 0 0
				(* candidate_rows planner_membership_group_cache_build_row_ns)
				(* candidate_rows 8) 0 candidate_rows 0.65)
			(planner_zero_cost candidate_rows 0.65)))
		(define adaptive_consumer (membership_adaptive_ordered_consumer
			candidate_input_rows candidate_rows driver_rows projected_rows work))
		(define consumer_work_rows (nth adaptive_consumer 0))
		(define consumer_sort_work (nth adaptive_consumer 1))
		(define consumer_probe_rows (nth adaptive_consumer 2))
		(define adaptive_consumer_cost (planner_cost 0
			(* consumer_sort_work planner_membership_ordered_recset_sort_unit_ns)
			(* consumer_probe_rows planner_membership_recset_probe_row_ns)
			0 0 0 0 0 consumer_work_rows 0.75))
		/* An ordered candidate carrier performs its scan/sort over the complete
		projected RecSet, but late materialization invokes the wide mapper only for
		the bounded result window. Independently prepared downstream structures
		opt out explicitly because their population is not controlled by LIMIT. */
		(define bounded_output_rows (if
			(membership_work_value work (quote membership_order_limit_driver) false)
			(min driver_rows projected_rows)
			projected_rows))
		(define cost_work (qassoc_set work
			(quote membership_driver_map_rows) bounded_output_rows))
		(define base_cost (planner_cost_add (planner_cost_add
			(planner_cost_add
				(membership_common_scan_cost candidate_input_rows candidate_rows consumer_work_rows
					(membership_work_value work (quote membership_candidate_map_columns) 1)
					(membership_work_value work (quote membership_ordered_scan_invocations)
						(if (membership_work_value work (quote membership_order_limit_driver) false) 1 0))
					cost_work)
				(membership_candidate_match_cost candidate_input_rows work)
				candidate_input_rows 0.55)
			/* The candidate scan owns its key RecSet; FK projection creates a
			second, independently allocated driver RecSet. */
			(planner_cost (* 2 planner_membership_recset_startup_ns) 0 0
				0 0 (* (+ candidate_rows projected_rows) planner_membership_recset_build_row_ns)
				(* (+ candidate_rows projected_rows) 8) 0 projection_rows 0.65)
			projection_rows 0.65)
			candidate_cache_cost projection_rows 0.65))
		/* Per-row continuation probes sit behind the ordered consumer and therefore
		share its bounded output population. Scalar truth carriers are prepared
		independently and retain the complete projected population. Keep the split in
		sync with tools/costgen's candidate feature. */
		(define downstream_branches
			(membership_work_value work (quote membership_downstream_probe_branches) 0))
		(define full_preparation_branches (min downstream_branches
			(membership_work_value work
				(quote membership_downstream_full_preparation_branches) 0)))
		(define bounded_branches (- downstream_branches full_preparation_branches))
		(define downstream_cost (planner_membership_downstream_probe_cost
			(+ (* bounded_output_rows bounded_branches)
				(* projected_rows full_preparation_branches))))
		(define carrier_cost (planner_cost_add
			(planner_cost_add base_cost adaptive_consumer_cost projected_rows 0.65)
			downstream_cost projected_rows 0.65))
		(if (equal? (membership_work_value work (quote membership_consumer) (quote filter))
			(quote aggregate))
			(planner_cost_add carrier_cost
				(planner_cost 0 (* projection_rows planner_membership_recset_aggregate_row_ns)
					0 0 0 0 0 0 projection_rows 0.65)
				projection_rows 0.65)
			carrier_cost))))

/* A selective, source-local driver predicate can restrict both sides of the
membership edge before an expensive candidate predicate runs. The emitted
tree scans the driver once, projects its exact RecSet to the candidate source,
filters only that subset, projects matches back, and intersects with the
original driver RecSet. Independent downstream predicates are planned for the
complete local driver subset before that intersection, so candidate density
must not discount their work. Cost the exact emitted order from the same
calibrated components used by the other membership carriers. */
(define membership_prefiltered_candidate_cost (lambda (candidate_input_rows candidate_rows driver_rows work)
	(begin
		(define driver_input_rows (membership_driver_input_rows driver_rows work))
		(define branches (max 1
			(membership_work_value work (quote membership_candidate_probe_branches) 1)))
		(define candidate_domain_rows (/ candidate_input_rows branches))
		(define projected_candidate_rows (membership_work_value work
			(quote membership_prefiltered_candidate_rows) (min driver_rows candidate_domain_rows)))
		(define candidate_work_rows (* projected_candidate_rows branches))
		(define candidate_density (membership_candidate_density
			candidate_input_rows candidate_rows work))
		(define candidate_match_rows (* candidate_work_rows candidate_density))
		(define candidate_fraction (if (> candidate_input_rows 0)
			(min 1 (/ candidate_work_rows candidate_input_rows)) 0))
		(define projection_read_rows (+
			(membership_work_value work (quote membership_prefiltered_projection_read_rows) 0)
			(membership_work_value work (quote membership_prefiltered_projection_back_read_rows) 0)))
		(define projection_rows (+
			(* driver_rows 2)
			(if (membership_work_value work (quote membership_prefiltered_filter_first) false) 0 candidate_work_rows)
			candidate_match_rows))
		(planner_cost_add (planner_cost
			(+ (* 2 planner_membership_recset_startup_ns)
				(* (+
					(membership_work_value work (quote membership_driver_scan_invocations) 1)
					(membership_work_value work (quote membership_candidate_scan_invocations) branches))
					planner_membership_scan_invocation_ns)
				(if (membership_work_value work (quote membership_order_limit_driver) false)
					planner_membership_ordered_scan_invocation_ns 0))
			(+
				(* (+ driver_input_rows candidate_work_rows projection_read_rows)
					planner_membership_scan_row_ns)
				(* driver_input_rows
					(membership_work_value work (quote membership_driver_filter_columns) 0)
					planner_membership_filter_column_row_ns)
				(* driver_input_rows
					(membership_work_value work (quote membership_driver_expression_operations) 0)
					planner_membership_expression_operation_row_ns)
				(* candidate_work_rows
					(membership_work_value work (quote membership_candidate_filter_columns) 0)
					planner_membership_filter_column_row_ns)
				(* candidate_work_rows
					(membership_work_value work (quote membership_candidate_expression_operations) 0)
					planner_membership_expression_operation_row_ns)
				(* (+ projection_rows projection_read_rows) planner_membership_map_column_row_ns)
				(* (membership_work_value work (quote membership_candidate_broad_text_match_rows) 0)
					candidate_fraction planner_membership_broad_text_match_row_ns)
				(* (membership_work_value work (quote membership_candidate_broad_text_match_bytes) 0)
					candidate_fraction planner_membership_broad_text_match_byte_ns))
			0 0 0
			(* projection_rows planner_membership_recset_build_row_ns)
			(* projection_rows 8)
			0 driver_rows 0.65)
			(planner_membership_downstream_probe_cost
				(* driver_rows
					(membership_work_value work (quote membership_downstream_probe_branches) 0)))
			driver_rows 0.65))))

(define membership_driver_probe_cost (lambda (driver_rows probe_branches downstream_probe_branches work)
	(begin
		(define probes (* driver_rows probe_branches))
		/* Compare complete executable alternatives. Projection already charges
		its driver scan; charging only point probes on this side incorrectly makes
		that scan free. A complex domain also prepares its canonical cache before
		probing it, exactly as the projected-cache alternative does. */
		(define driver_scan (planner_cost
			(+ (* (membership_work_value work (quote membership_driver_scan_invocations) 1)
				planner_membership_scan_invocation_ns)
				(if (membership_work_value work (quote membership_driver_cache_backed) false)
					planner_membership_group_cache_startup_ns 0))
			(* driver_rows (+ planner_membership_scan_row_ns
				(* (membership_work_value work (quote membership_driver_filter_columns) 0)
					planner_membership_filter_column_row_ns)
				(* (membership_work_value work (quote membership_driver_map_columns) 0)
					planner_membership_map_column_row_ns)
				(* (membership_work_value work (quote membership_driver_expression_operations) 0)
					planner_membership_expression_operation_row_ns)))
			0 0 0 0 0 0 driver_rows 0.75))
		/* A driver membership check lowers each candidate branch to an indexed
		point-presence probe. Keep that storage subscan distinct from the ordered
		candidate-key index calibrated below. */
		(planner_cost_add
			(planner_cost_add driver_scan (planner_membership_direct_probe_cost probes) driver_rows 0.75)
			(planner_membership_downstream_probe_cost
				(* driver_rows downstream_probe_branches))
			driver_rows 0.75))))

(define membership_ordered_driver_probe_cost (lambda (candidate_input_rows candidate_rows driver_rows work)
	(begin
		(define visited_rows (membership_expected_driver_rows_visited
			candidate_input_rows candidate_rows driver_rows work))
		(define driver_input_rows (membership_driver_input_rows driver_rows work))
		(define cache_backed
			(membership_work_value work (quote membership_candidate_cache_backed) false))
		(define scan_cost (planner_cost_add
			(membership_common_scan_cost candidate_input_rows candidate_rows visited_rows
				(membership_work_value work
					(if cache_backed (quote membership_candidate_cache_map_columns)
						(quote membership_candidate_map_columns))
					(if cache_backed 2 1))
				(if (membership_work_value work (quote membership_order_limit_driver) false) 1 0)
				work)
			(if cache_backed
				(planner_zero_cost candidate_input_rows 0.65)
				(membership_candidate_match_cost candidate_input_rows work))
			visited_rows 0.65))
		(define base_cost (planner_cost_add scan_cost
			(if cache_backed
				(planner_cost planner_membership_group_cache_startup_ns 0
					(* visited_rows planner_membership_group_cache_probe_row_ns)
					0 0 (* candidate_rows planner_membership_group_cache_build_row_ns)
					(* candidate_rows 8) 0 (+ candidate_rows visited_rows) 0.65)
				(planner_cost planner_membership_recset_startup_ns 0
					(* visited_rows planner_membership_recset_probe_row_ns)
					0 0 (* candidate_rows planner_membership_recset_build_row_ns)
					(* candidate_rows 8) 0 (+ candidate_rows visited_rows) 0.65))
			visited_rows 0.65))
		(define carrier_cost (planner_cost_add base_cost
			(planner_membership_downstream_probe_cost
				(* visited_rows
					(membership_work_value work (quote membership_downstream_probe_branches) 0)))
			visited_rows 0.65))
		(if (and (membership_work_value work (quote membership_order_limit_driver) false)
			(not (membership_work_value work (quote membership_driver_alternative) false)))
			(planner_cost_add carrier_cost
				(planner_cost 0
					(* (/ (* driver_input_rows driver_input_rows) 1000000)
						planner_membership_ordered_driver_input_row_ns)
					0 0 0 0 0 0 driver_input_rows 0.65)
				visited_rows 0.65)
			carrier_cost))))

(define membership_cost_options (lambda (candidate_input_rows candidate_rows driver_rows probe_branches driver_strategy work)
	(if (or (nil? candidate_input_rows) (or (nil? candidate_rows) (nil? driver_rows)))
		'()
		(list
			(list (quote candidate_keyset) (membership_projection_cost candidate_input_rows candidate_rows driver_rows work))
			(list driver_strategy
				(if (equal? driver_strategy (quote driver_order_membership_probe))
					(membership_ordered_driver_probe_cost candidate_input_rows candidate_rows driver_rows work)
					(membership_driver_probe_cost driver_rows probe_branches
						(membership_work_value work (quote membership_downstream_probe_branches) 0) work)))))))

(define membership_cost_options_for_telemetry (lambda (telemetry planning_session)
	(begin
		/* candidate_estimated_rows is the shared cardinality result. Reapplying
		planner_estimated_matching_rows here would treat a UNION's merged raw
		sample as a fresh table sample and can inflate a selective path to 100%. */
		(define candidate_rows (qassoc_get telemetry
			(quote membership_candidate_estimated_rows)
			(qassoc_get telemetry (quote membership_candidate_input_rows) nil)))
		(define driver_strategy (membership_driver_strategy_for_telemetry telemetry))
		(define driver_rows (qassoc_get telemetry (quote membership_driver_rows) nil))
		(define costed_driver_rows (if (equal? driver_strategy (quote driver_order_membership_probe))
			(coalesceNil (probe_limit_work_rows
				(qassoc_get telemetry (quote membership_order_limit) nil) planning_session) driver_rows)
			driver_rows))
		(membership_cost_options
			(qassoc_get telemetry (quote membership_candidate_input_rows) nil)
			candidate_rows
			costed_driver_rows
			(qassoc_get telemetry (quote membership_candidate_probe_branches) 1)
			driver_strategy
			telemetry))))

/* The reorder phase carries only an abstract membership requirement. This
preparation step attaches its estimates to the stage, but deliberately does
not choose a carrier: only the consuming physical tree edge knows whether an
ordered batch is executable and what its actual driver workload is. */
(define query_block_with_physical_requirement_facts (lambda (block)
	(begin
		(define requirement (qassoc_get (qb_facts block) (quote membership_requirement) nil))
		(if (nil? requirement)
			block
			(begin
				(define candidates (membership_cost_options_for_telemetry requirement
					(planner_context_session (qb_facts block))))
				(define physical_facts (merge (list
					(list
						(list (quote membership_plan_strategy)
							(quote projected_membership_alternatives))
						(list (quote membership_cost_candidates) candidates))
					requirement
					(qb_facts block))))
				(make_query_block
					(qb_schema block) (qb_sources block) (qb_fields block) (qb_where block)
					(qb_group block) (qb_having block) (qb_order block) (qb_limit block)
					(qb_offset block) (qb_hidden block)
					(map (qb_stages block) (lambda (stage)
						(if (equal? (gs_id stage) (qassoc_get requirement (quote membership_stage_id) nil))
							(group_stage_with_facts stage (merge (list requirement (gs_facts stage))))
							stage)))
					physical_facts))))))

(define membership_broad_driver_probe_preferred? (lambda (block stage)
	(begin
		(define base_sources (filter (qb_sources block) source_is_base_table?))
		(define condition (coalesceNil (qassoc_get (gs_facts stage) (quote condition) true) true))
		(and (source_is_base_table? (gs_input stage))
			(and (single_source? base_sources)
				(and (query_limit_active? (qb_offset block) (qb_limit block))
					(and (order_items_belong_to_source? (car base_sources) (qb_order block))
						(or (equal? (qassoc_get (gs_facts stage)
							(quote membership_broad_driver_probe_preferred) false) true)
							(expr_contains_broad_text_match? condition nil)))))))))

(define ordered_batch_stage_supported? (lambda (stage)
	(begin
		(define input (gs_input stage))
		(if (union_block? input)
			(reduce (union_branches input) (lambda (supported branch)
				(and supported (not (nil? (recset_project_join_branch_parts branch))))) true)
			(not (nil? (membership_keyset_descriptor (list stage nil "__target" nil))))))))

(define membership_truth_cost_facts (lambda (block stage planning_session tx)
	(begin
		(define input (gs_input stage))
		(define sources (filter (qb_sources block) source_is_base_table?))
		(define driver (if (empty_list? sources) nil (car sources)))
		(define condition (coalesceNil (qassoc_get (gs_facts stage) (quote condition) true) true))
		(define candidate_estimate (if (source_is_base_table? input)
			(planner_source_filter_estimate input condition 512 tx planning_session) nil))
		(define candidate_input_rows (if (source_is_base_table? input)
			(planner_source_row_count input) nil))
		(define candidate_rows (planner_estimated_matching_rows
			candidate_estimate candidate_input_rows candidate_input_rows))
		(define driver_input_rows (if (nil? driver) nil (planner_source_row_count driver)))
		(define driver_condition (if (nil? driver) true (membership_driver_local_filter driver block)))
		(define driver_estimate (if (nil? driver) nil
			(planner_source_filter_estimate driver
				driver_condition 512 tx planning_session)))
		(define driver_rows (membership_estimated_work_rows driver_estimate driver_input_rows))
		(merge (list
			/* Pair-list lookup takes the FIRST match, not the last. Keep stage
			statistics ahead of reconstructed defaults, including unknown (nil)
			candidate estimates for UNION sources. */
			(gs_facts stage)
			(list
				(list (quote membership_candidate_input_rows) candidate_input_rows)
				(list (quote membership_candidate_estimated_rows) candidate_rows)
				(list 'membership_candidate_filter_cost_observation
					(qassoc_get candidate_estimate 'filter_cost_observation nil))
				(list 'membership_driver_filter_cost_observation
					(qassoc_get driver_estimate 'filter_cost_observation nil))
				(list (quote membership_candidate_matching_rows)
					(qassoc_get candidate_estimate (quote rows) nil))
				(list (quote membership_candidate_estimate_capped)
					(qassoc_get candidate_estimate (quote capped) false))
				(list (quote membership_candidate_estimate_input)
					(qassoc_get candidate_estimate (quote input) nil))
				(list (quote membership_candidate_estimate_sampled)
					(qassoc_get candidate_estimate (quote sampled) nil))
				(list (quote membership_candidate_estimate_population)
					(planner_estimate_population candidate_estimate))
				(list (quote membership_candidate_estimate_coverage)
					(planner_estimate_coverage candidate_estimate))
				(list (quote membership_driver_input_rows) driver_input_rows)
				(list (quote membership_driver_condition) driver_condition)
				(list (quote membership_driver_rows) driver_rows))
			(membership_candidate_work_facts stage planning_session))))))

/* Only positive AND/OR membership uses are replaced by normalization. A
value read under CASE/NOT or another scalar expression keeps the source. */
(define membership_filter_value_required? (lambda (expr default_alias alias)
	(begin
		(define truth (membership_truth_parts expr))
		(if (not (nil? truth))
			(expr_refs_alias? default_alias alias (car truth))
			(match expr
				(cons head terms) (if (or (expr_head_and? head) (expr_head_or? head))
					(reduce terms (lambda (required term)
						(or required (membership_filter_value_required? term default_alias alias))) false)
					(expr_refs_alias? default_alias alias expr))
				_ (expr_refs_alias? default_alias alias expr))))))

/* One source edge may serve several consumers of the same logical stage.
Membership filtering may erase that edge only when no remaining consumer
needs its value. This proof belongs before join search, not in scan emission. */
(define membership_source_result_required? (lambda (block alias)
	(begin
		(define sources (qb_sources block))
		(define default_alias (qassoc_get (qb_facts block) (quote default_alias)
			(if (empty_list? sources) nil (source_alias (car sources)))))
		/* These are expression ROOTS, not one call expression: an expression
		walker would interpret the first root as the operator and skip it. */
		(define consumers (merge (list
			(extract_assoc (qb_fields block) (lambda (_title expr) expr))
			(extract_assoc (qb_hidden block) (lambda (_title expr) expr))
			(qb_group block) (map (qb_order block) car)
			(list (qb_having block) (qb_limit block) (qb_offset block))
			(map (filter sources (lambda (source) (not (equal? (source_alias source) alias)))) source_join_expr)
			(merge (map (filter (qb_stages block) group_stage?) gs_domain)))))
		(or (membership_filter_value_required? (qb_where block) default_alias alias)
			(reduce consumers (lambda (required expr)
				(or required (expr_refs_alias? default_alias alias expr))) false)))))

(define membership_truth_projection_preferred? (lambda (block stage probe _guarded_alternative)
	(begin
		(define input (gs_input stage))
		(define base_sources (filter (qb_sources block) source_is_base_table?))
		/* This predicate proves only that the abstract membership marker has a
		physical consumer. It must not inspect cardinality or choose a carrier;
		those facts are meaningful only at the consuming scan-tree edge. */
		/* An exposed inner stage is a relational join candidate. Preserve its
		complete key tuple so join search can drive from existing combinations. */
		(define joined_inner (reduce (qb_sources block) (lambda (found src)
			(or found (and (not (source_outer? src))
				(and (stage_output_relation? (source_relation src))
					(equal? (stage_output_relation_id (source_relation src)) (gs_id stage)))))) false))
		/* A UNION with a retained relational/window barrier keeps its joined
		stage. The abstract requirement has no consumer for those branches. */
		(and (not joined_inner) (or (source_is_base_table? input)
			(and (union_block? input) (recset_cache_domain_supported? input)))
			(or (and (single_source? base_sources)
				(empty_list? (group_stage_session_domain_keys stage)))
				(and (not (empty_list? base_sources))
					(and (not (nil? (direct_column_name_for_alias (car base_sources) probe)))
						(not (nil? (cache_recset_projection_parts_acc
							(group_key_cols (gs_keys stage)) (gs_keys stage)
							(qassoc_get (gs_facts stage) (quote lookup-keys) '())
							(car base_sources) '() '() '()))))))))))

(define choose_membership_truth_items (lambda (block items guarded_alternative planning_session tx)
	(match items
		(cons item rest) (begin
			(define chosen (choose_membership_truth_expr_using block item guarded_alternative planning_session tx))
			(define tail (choose_membership_truth_items block rest guarded_alternative planning_session tx))
			(list
				(cons (nth chosen 0) (nth tail 0))
				(merge_unique (list (nth chosen 1) (nth tail 1)))))
		_ (list '() '()))))

(define membership_or_has_driver_alternative? (lambda (items)
	(reduce (coalesceNil items '()) (lambda (found item)
		(or found (not (expr_contains_membership_truth? item)))) false)))

(define choose_membership_truth_expr_using (lambda (block expr guarded_alternative planning_session tx)
	(begin
		(define parts (membership_truth_parts expr))
		(if (not (nil? parts))
			(begin
				(define stage (membership_truth_stage (qb_stages block) (qb_sources block) (nth parts 1)))
				(if (and (not (nil? stage))
					(not (membership_source_result_required? block (nth parts 1)))
					(membership_truth_projection_preferred? block stage (nth parts 0) guarded_alternative))
					(begin
						/* Cost facts travel with the abstract marker; carrier selection
						remains deferred to its physical consumer. */
						(define costed_stage (group_stage_with_facts stage
							(if (union_block? (gs_input stage))
								(merge (list (candidate_reorder_telemetry stage (qb_sources block) block planning_session tx) (gs_facts stage)))
								(membership_truth_cost_facts block stage planning_session tx))))
						/* A membership branch below OR is not implied by the complete
						predicate. Preserve that semantic placement fact for unknown-cost
						fallbacks; it is not a physical carrier decision. */
						(define guarded_stage (if guarded_alternative
							(group_stage_with_facts costed_stage
								(qassoc_set
									(if (membership_broad_driver_probe_preferred? block stage)
										(qassoc_set (gs_facts costed_stage)
											(quote guarded_broad_order_driver) true)
										(gs_facts costed_stage))
									(quote membership_branch_not_implied) true))
							costed_stage))
						(list (logical_membership_probe_expr guarded_stage (nth parts 0)) (list (nth parts 1))))
					(list (expand_in_membership_truth_expr (nth parts 0) (nth parts 1) (nth parts 2)) '())))
			(if (and (list? expr)
				(or
					(or (equal? (car expr) (quote and)) (equal? (car expr) (symbol "and")))
					(or (equal? (car expr) (quote or)) (equal? (car expr) (symbol "or")))))
				(begin
					(define is_or
						(or (equal? (car expr) (quote or)) (equal? (car expr) (symbol "or"))))
					(define below_or (or guarded_alternative
						(and is_or (membership_or_has_driver_alternative? (cdr expr)))))
					(define chosen (choose_membership_truth_items block (cdr expr) below_or planning_session tx))
					(list (cons (car expr) (nth chosen 0)) (nth chosen 1)))
				(list expr '()))))))

/* A positive conjunct requires a match. If it is the only use of a
UNION lookup, its existing join can carry that truth directly. Retain
all session bindings on that join, including parameterized predicates.
A scalar consumer, an OR alternative or another membership requirement
still needs the ordinary nullable source and probe normalization. */
(define mandatory_membership_join (lambda (block)
	(begin
		(define terms (split_and_terms (qb_where block)))
		(define uses (filter terms expr_contains_membership_truth?))
		(define parts (if (single_source? uses) (membership_truth_parts (car uses)) nil))
		(if (nil? parts) nil (begin
			(define alias (cadr parts))
			(define sources (qb_sources block))
			(define source (source_for_alias sources nil alias false))
			(define stages (qb_stages block))
			(define stage (membership_truth_stage stages sources alias))
			(if (and (single_source? stages) (group_stage? stage) (source_outer? source)
				(equal? (qassoc_get (gs_facts stage) 'purpose nil) 'in_candidate)
				(union_block? (gs_input stage))
				(not (membership_source_result_required? block alias))
				(membership_truth_projection_preferred? block stage (car parts) false))
				(make_query_block (qb_schema block)
					(map sources (lambda (src)
						(if (equal? (source_alias src) alias)
							(list alias (source_schema src) (source_relation src) false
								(combine_where_terms (list (source_join_expr src)
									(expand_in_membership_truth_expr (car parts) alias (nth parts 2))) true)
								(source_declarations src))
							src)))
					(qb_fields block)
					(combine_where_terms (filter terms (lambda (term) (nil? (membership_truth_parts term)))) true)
					(qb_group block) (qb_having block) (qb_order block)
					(qb_limit block) (qb_offset block) (qb_hidden block) stages (qb_facts block))
				nil))))))

/* CONTRACT: logical membership normalization owns source elimination.
Input: a decorrelated query-block, before join search and predicate placement.
Output: positive WHERE membership is either an explicit stage-output join or
a membership_requirement_probe carrying its complete logical stage and keys.
Only redundant nullable lookup sources may be consumed; inner relation inputs
remain visible to join search. OR placement, NULL rejection and every external
domain binding are preserved. No physical carrier or scan is selected here.

The join optimizer builds its graph from this output once. Physical consumers
may choose an implementation for the requirement, but must not repeat this
normalization or repair already placed predicates after removing its sources.
This is a producer guarantee, not a runtime validation pass. */
(define normalize_logical_membership (lambda (block planning_session tx)
	(if (not (expr_contains_membership_truth? (qb_where block))) block
		(coalesceNil (mandatory_membership_join block)
			(begin
				(define chosen (choose_membership_truth_expr_using block (qb_where block) false planning_session tx))
				(make_query_block
					(qb_schema block)
					(filter (qb_sources block) (lambda (src)
						(not (contains? (nth chosen 1) (source_alias src)))))
					(qb_fields block) (nth chosen 0) (qb_group block) (qb_having block)
					(qb_order block) (qb_limit block) (qb_offset block) (qb_hidden block)
					(qb_stages block)
					(if (empty_list? (nth chosen 1)) (qb_facts block)
						(qassoc_set (qb_facts block) (quote membership_requirement)
							(list (list (quote access) (quote membership)))))))))))

(define dml_preserve_driver_membership_probe (lambda (fallback_schema expr)
	(match expr
		((symbol driver_membership_probe) stage probe)
		(list (quote dml_driver_membership_probe) fallback_schema stage probe)
		((quote driver_membership_probe) stage probe)
		(list (quote dml_driver_membership_probe) fallback_schema stage probe)
		((symbol driver_membership_subscan_probe) stage probe)
		(list (quote dml_driver_membership_probe) fallback_schema stage probe)
		((quote driver_membership_subscan_probe) stage probe)
		(list (quote dml_driver_membership_probe) fallback_schema stage probe)
		(cons head tail) (cons head (map tail (lambda (item) (dml_preserve_driver_membership_probe fallback_schema item))))
		_ expr)))

(define candidate_stage_without_source (lambda (stages stage_id)
	(begin
		(define remaining (filter (coalesceNil stages '()) (lambda (stage)
			(not (and (group_stage? stage) (equal? (gs_id stage) stage_id))))))
		/* Replacing this block's membership join does not remove consumers in
		other stages, such as a window over the same filtered row domain. Keep
		the shared definition until its last relational dependency disappears. */
		(define graph (stage_dependency_graph stages))
		(if (reduce remaining (lambda (needed stage)
			(or needed (reduce (stage_direct_deps graph stage) (lambda (found dependency)
				(or found (equal? (gs_id dependency) stage_id))) false))) false)
			stages remaining))))

/* An inner candidate edge asserts presence. A nullable candidate still exports
its match/NULL result to the enclosing expression and cannot be consumed as a
mandatory membership filter. */
(define candidate_stage_output_source? (lambda (stages src)
	(and (not (source_outer? src)) (stage_output_relation? (source_relation src))
		(begin
			(define stage (stage_by_id stages (stage_output_relation_id (source_relation src))))
			(and (not (nil? stage))
				(equal? (qassoc_get (gs_facts stage) (quote purpose) nil) (quote in_candidate)))))))

/* The local, no-graph-needed shape check shared by both the reorder-time
eligibility decision below (which additionally proves the recursive boolean
shape via stage_boolean_shaped?) and the later physical consumption site in
recset_project_join_expr_for_membership, where a driver_membership_probe
marker has already survived from reorder time -- meaning the deeper
recursive proof happened once, upstream, and does not need re-deriving. */
(define recset_probe_stage_shape? (lambda (stage)
	(or (presence_probe_stage? stage) (scalar_first_probe_stage? stage))))

/* A stage's domain (gs_input) may be a plain base table, or a single-source
query-block wrapping one (the shape a correlated scalar subselect's FROM
clause unnests into, e.g. `FROM standort s WHERE s.ID = doc.standort`) --
either way there is exactly one real physical table backing the domain.
Returns that base-table source, or nil otherwise: multi-source, itself
sourced from another stage output, or -- critically -- a wrapping
query-block whose qb_sources also carries a stage-output pseudo-source for a
nested dependency (the extra entry group_stage_direct_dependencies_using_indexes
adds so that dependency's own graph edge is discoverable, e.g. a WHERE clause
with its own nested correlated EXISTS). single_source? (not single_real_source?)
is deliberate here: lower_driver_membership_probe_expr's scan_exists fallback
reconstructs that wrapping block's raw WHERE clause by hand and has no
mechanism to join in such a pseudo-source's cache, so unlike most other
single-real-source checks in this file, a nested dependency here disqualifies
the domain rather than being transparently ignored (the WHERE-term-stripped
recset path has no such restriction, since it scans the stage's own
already-prepared cache instead). */
(define recset_domain_source (lambda (input)
	(if (source_is_base_table? input)
		input
		(if (and (query_block? input) (single_source? (qb_sources input)))
			(begin
				(define real_src (car (qb_sources input)))
				(if (source_is_base_table? real_src) real_src nil))
			nil))))

(define recset_cache_domain_supported? (lambda (input)
	(or (not (nil? (recset_domain_source input)))
		(and (query_block? input)
			(begin
				(define real_src (find (coalesceNil (qb_sources input) '())
					(lambda (src) (not (source_is_stage_output? src))) nil))
				(and (not (nil? real_src)) (source_is_base_table? real_src))))
		(and (union_block? input)
			(reduce (union_branches input) (lambda (supported branch)
				(and supported (candidate_recset_branch_supported? branch)))
				true)))))

/* This reorder requirement represents relational existence only. Scalar
boolean values, even in a truth context, retain their scalar cardinality and
are costed by scalar_first_probe_physical_operator at their consuming node. */
(define stage_recset_domain_eligible? (lambda (graph stage requested_col)
	(if (not (group_stage? stage))
		false
		(begin
			(define lookup_keys (qassoc_get (gs_facts stage) (quote lookup-keys) '()))
			(define input (gs_input stage))
			(and
				(not (stage_has_residual_outer_refs? stage))
				(presence_probe_stage? stage)
				(stage_boolean_shaped? graph stage requested_col)
				(not (empty_list? lookup_keys))
				(equal? (count lookup_keys) (count (gs_keys stage)))
				(recset_cache_domain_supported? input))))))

(define recset_domain_stage_output_source? (lambda (stages src requested_col)
	(and (stage_output_relation? (source_relation src))
		(begin
			(define stage (stage_by_id stages (stage_output_relation_id (source_relation src))))
			(stage_recset_domain_eligible? (stage_dependency_graph stages) stage requested_col)))))

(define first_candidate_source (lambda (stages block)
	(reduce (coalesceNil (qb_sources block) '()) (lambda (found src)
		(if (not (nil? found))
			found
			(if (and (candidate_stage_output_source? stages src)
				(not (membership_source_result_required? block (source_alias src)))) src nil)))
		nil)))

(define driver_order_membership_strategy? (lambda (facts)
	(or
		(equal? (qassoc_get facts (quote membership_plan_strategy) nil) (quote driver_order_membership_probe))
		(not (nil? (qassoc_get facts (quote membership_requirement) nil))))))

(define membership_strategy? (lambda (facts)
	(or (driver_order_membership_strategy? facts)
		(or (equal? (qassoc_get facts (quote membership_plan_strategy) nil) (quote candidate_keyset))
			(equal? (qassoc_get facts (quote membership_plan_strategy) nil) (quote driver_filter_join_probe))))))

(define candidate_recset_inner_tree? (lambda (tree)
	(match tree
		((symbol join-leaf) _alias) true
		((quote join-leaf) _alias) true
		((symbol join-leaf) _alias _predicates) true
		((quote join-leaf) _alias _predicates) true
		((symbol join-node) kind left right _predicates)
		(and (equal? kind (quote inner))
			(and (candidate_recset_inner_tree? left) (candidate_recset_inner_tree? right)))
		((quote join-node) kind left right predicates)
		(candidate_recset_inner_tree? (make_join_optimizer_node kind left right predicates))
		_ false)))

(define candidate_recset_branch_terms (lambda (branch tree)
	(merge_unique (list
		(split_and_terms (coalesceNil (qb_where branch) true))
		(merge (map (qb_sources branch) (lambda (src)
			(split_and_terms (coalesceNil (source_join_expr src) true)))))
		(map (join_optimizer_tree_predicates tree) join_order_pred_expr)))))

(define candidate_recset_aliases_adjacent? (lambda (ordered_aliases left right)
	(match ordered_aliases
		(cons alias (cons next rest))
		(or
			(and (equal? alias left) (equal? next right))
			(or (and (equal? alias right) (equal? next left))
				(candidate_recset_aliases_adjacent? (cons next rest) left right)))
		_ false)))

(define candidate_recset_direct_edge_term? (lambda (sources left_alias right_alias term)
	(begin
		(define left_src (join_optimizer_source_by_alias sources left_alias))
		(define right_src (join_optimizer_source_by_alias sources right_alias))
		(match term
			'(op left right) (if (or (equal? op (quote equal?)) (equal? op (quote equal??)))
				(or
					(and (not (nil? (direct_column_name_for_alias left_src left)))
						(not (nil? (direct_column_name_for_alias right_src right))))
					(and (not (nil? (direct_column_name_for_alias left_src right)))
						(not (nil? (direct_column_name_for_alias right_src left)))))
				false)
			_ false))))

(define candidate_recset_branch_terms_supported? (lambda (sources default_alias ordered_aliases terms)
	(reduce terms (lambda (supported term)
		(if (not supported)
			false
			(begin
				(define aliases (join_hypergraph_expr_aliases
					default_alias (source_aliases sources) term))
				(if (<= (count aliases) 1)
					true
					(and (equal? (count aliases) 2)
						(and (candidate_recset_aliases_adjacent?
							ordered_aliases (car aliases) (cadr aliases))
							(candidate_recset_direct_edge_term?
								sources (car aliases) (cadr aliases) term))))))) true)))

(define candidate_recset_branch_edges_complete? (lambda (sources default_alias ordered_aliases terms)
	(match ordered_aliases
		(cons left (cons right rest))
		(and
			(reduce terms (lambda (found term)
				(or found
					(begin
						(define aliases (join_hypergraph_expr_aliases
							default_alias (source_aliases sources) term))
						(and (equal? (count aliases) 2)
							(and (contains? aliases left)
								(and (contains? aliases right)
									(candidate_recset_direct_edge_term?
										sources left right term))))))) false)
			(candidate_recset_branch_edges_complete?
				sources default_alias (cons right rest) terms))
		_ true)))

/* A candidate relation may be a complete inner-join chain. Its logical join
tree determines the RecSet carrier order; physical lowering scans the first
relation, projects through every equality edge, and applies each relation's
local predicates before continuing. No predicate kind (text or otherwise) is
special here. */
(define candidate_recset_branch_supported? (lambda (branch)
	(and (query_block? branch)
		(and (not (empty_list? (qb_sources branch)))
			(and (empty_list? (qb_stages branch))
				(begin
					(define sources (qb_sources branch))
					(define tree (query_block_join_plan branch sources))
					(define ordered_aliases (join_optimizer_tree_aliases tree))
					(define ordered_sources (join_optimizer_sources_for_order sources ordered_aliases))
					(define default_alias (qassoc_get (qb_facts branch)
						(quote default_alias) (source_alias (car sources))))
					(define terms (candidate_recset_branch_terms branch tree))
					(and (candidate_recset_inner_tree? tree)
						(and (reduce sources (lambda (supported src)
							(and supported (source_is_base_table? src))) true)
							(and (not (nil? (direct_column_name_for_alias
								(car (reverse ordered_sources))
								(query_block_first_expr branch))))
								(and (candidate_recset_branch_terms_supported?
									sources default_alias ordered_aliases terms)
									(candidate_recset_branch_edges_complete?
										sources default_alias ordered_aliases terms))))))))))))

(define candidate_stage_recset_supported? (lambda (stage)
	(and (group_stage? stage)
		(and (union_block? (gs_input stage))
			(reduce (union_branches (gs_input stage)) (lambda (supported branch)
				(and supported (candidate_recset_branch_supported? branch)))
				true)))))

/* Reorder's admitted stage ID owns this elimination; a different first
candidate must never suppress preparation for a still-live value lookup. */
(define stage_consumed_by_membership_source? (lambda (stage facts)
	(and (membership_strategy? facts) (group_stage? stage)
		(candidate_stage_recset_supported? stage)
		(equal? (gs_id stage) (qassoc_get facts (quote membership_stage_id) nil)))))

(define membership_candidate_stage_for_source (lambda (stages local_stages src)
	(begin
		(define stage (if (stage_output_relation? (source_relation src))
			(begin
				(define stage_id (stage_output_relation_id (source_relation src)))
				(coalesceNil (stage_by_id local_stages stage_id) (stage_by_id stages stage_id)))
			(stage_for_group_cache_source stages src)))
		(if (and (not (source_outer? src)) (group_stage? stage)
			(equal? (qassoc_get (gs_facts stage) (quote purpose) nil) (quote in_candidate)))
			stage
			nil))))

(define membership_candidate_source (lambda (stages local_stages sources required_stage_id)
	(reduce (coalesceNil sources '()) (lambda (found src)
		(if (not (nil? found))
			found
			(begin
				(define stage (membership_candidate_stage_for_source stages local_stages src))
				(if (and (not (nil? stage)) (equal? (gs_id stage) required_stage_id)) src nil))))
		nil)))

/* Stage facts describe the lookup expression at the point where the stage was
created. Derived-table flattening may subsequently rewrite the source edge to a
base-table expression. Physical consumers must use that current edge binding;
otherwise a valid cost choice can turn back into a per-row probe merely because
the logical lookup still carries an alias which no longer exists. */
(define stage_output_key_expr? (lambda (src key_name expr)
	(match expr
		((symbol get_column) tblvar tbl_ignorecase col _col_ignorecase)
		(and (source_alias_matches? src (source_alias src) tblvar tbl_ignorecase)
			(equal? col key_name))
		((quote get_column) tblvar tbl_ignorecase col _col_ignorecase)
		(and (source_alias_matches? src (source_alias src) tblvar tbl_ignorecase)
			(equal? col key_name))
		_ false)))

(define stage_output_source_lookup_expr (lambda (src key_name)
	(reduce (split_and_terms (source_join_expr src)) (lambda (found term)
		(if (not (nil? found))
			found
			(match term
				'(op left right) (if (or (equal? op (quote equal?))
					(equal? op (quote equal??)))
					(if (stage_output_key_expr? src key_name left)
						right
						(if (stage_output_key_expr? src key_name right) left nil))
					nil)
				_ nil)))
		nil)))

(define membership_truth_probe_for_alias (lambda (alias expr)
	(begin
		(define parts (membership_truth_parts expr))
		(if (not (nil? parts))
			(if (equal? (nth parts 1) alias) (nth parts 0) nil)
			(match expr
				(cons _head tail) (reduce tail (lambda (found item)
					(if (not (nil? found)) found
						(membership_truth_probe_for_alias alias item))) nil)
				_ nil)))))

(define replace_membership_truth_for_alias (lambda (alias replacement expr)
	(begin
		(define parts (membership_truth_parts expr))
		(if (and (not (nil? parts)) (equal? (nth parts 1) alias))
			replacement
			(match expr
				(cons head tail) (cons head (map tail (lambda (item)
					(replace_membership_truth_for_alias alias replacement item))))
				_ expr)))))

(define aggregate_pushdown_lineage_expr (lambda (block expr)
	(begin
		(define pushdown (qassoc_get (qb_facts block) (quote aggregate_pushdown) nil))
		(if (nil? pushdown)
			nil
			(reduce (qassoc_get pushdown (quote key_lineage) '()) (lambda (found pair)
				(if (not (nil? found)) found
					(if (equal? (car pair) expr) (cadr pair) nil))) nil)))))

(define driver_membership_probe_for_stage (lambda (stage expr)
	(begin
		(define marker (match expr
			((symbol driver_membership_subscan_probe) marker_stage probe) (list marker_stage probe)
			((quote driver_membership_subscan_probe) marker_stage probe) (list marker_stage probe)
			_ (driver_membership_probe_term expr)))
		(if (not (nil? marker))
			(if (equal? (gs_id (nth marker 0)) (gs_id stage)) (nth marker 1) nil)
			(match expr
				(cons _head tail) (reduce tail (lambda (found item)
					(if (not (nil? found)) found
						(driver_membership_probe_for_stage stage item))) nil)
				_ nil)))))

(define rebind_driver_membership_probe (lambda (stage old_probe new_probe strategy expr)
	(begin
		(define marker (match expr
			((symbol driver_membership_subscan_probe) marker_stage probe) (list marker_stage probe)
			((quote driver_membership_subscan_probe) marker_stage probe) (list marker_stage probe)
			_ (driver_membership_probe_term expr)))
		(if (not (nil? marker))
			(if (equal? (gs_id (nth marker 0)) (gs_id stage))
				(if (equal? strategy (quote driver_filter_join_probe))
					(list (quote driver_membership_subscan_probe) stage new_probe)
					(list (quote driver_membership_probe) stage new_probe))
				expr)
			(if (equal? expr old_probe)
				new_probe
				(match expr
					(cons head tail) (cons head (map tail (lambda (item)
						(rebind_driver_membership_probe stage old_probe new_probe strategy item))))
					_ expr))))))

(define query_block_with_physical_membership_using (lambda (stages block)
	(begin
		(define physical_block (query_block_with_physical_requirement_facts block))
		(if (not (membership_strategy? (qb_facts physical_block)))
			physical_block
			(begin
				(define sources (qb_sources physical_block))
				(define local_stages (qb_stages physical_block))
				(define candidate (membership_candidate_source stages local_stages sources
					(qassoc_get (qb_facts physical_block) (quote membership_stage_id) nil)))
				(define stage (if (nil? candidate) nil
					(membership_candidate_stage_for_source stages local_stages candidate)))
				(planner_record_physical_decision
					(list
						(list "decision" "membership_consumer")
						(list "chosen" (if (nil? candidate) "joined_stage_fallback"
							(if (candidate_stage_recset_supported? stage) "candidate_stage_rewrite"
								"unsupported_candidate_shape")))
						(list "inputs" (list
							(list "source_count" (count sources))
							(list "candidate_source_found" (not (nil? candidate)))
							(list "candidate_stage_supported"
								(if (nil? stage) false (candidate_stage_recset_supported? stage)))))))
				(if (nil? candidate)
					physical_block
					(begin
						(if (not (candidate_stage_recset_supported? stage))
							physical_block
							(begin
								(define canonical_probe
									(membership_truth_probe_for_alias (source_alias candidate) (qb_where physical_block)))
								(define stage_probe (car (qassoc_get (gs_facts stage) (quote lookup-keys) '())))
								(define existing_probe
									(driver_membership_probe_for_stage stage (qb_where physical_block)))
								(define raw_probe (coalesceNil canonical_probe
									(coalesceNil existing_probe stage_probe)))
								(define probe (coalesceNil
									(aggregate_pushdown_lineage_expr physical_block raw_probe)
									(coalesceNil
										(stage_output_source_lookup_expr candidate (car (group_key_cols (gs_keys stage))))
										raw_probe)))
								(planner_record_physical_decision (list
									(list "decision" "membership_probe_lineage")
									(list "chosen" (if (equal? probe raw_probe) "unchanged" "rebound"))
									(list "inputs" (list
										(list "canonical_probe_found" (not (nil? canonical_probe)))
										(list "existing_probe_found" (not (nil? existing_probe)))
										(list "pushdown_facts_found" (not (nil? (qassoc_get
											(qb_facts physical_block) (quote aggregate_pushdown) nil))))
										(list "lineage_found" (not (nil?
											(aggregate_pushdown_lineage_expr physical_block raw_probe))))))))
								(define strategy (qassoc_get (qb_facts physical_block)
									(quote membership_plan_strategy) nil))
								(define marker (driver_membership_probe_expr_for_strategy stage probe strategy))
								(define physical_where (if (not (nil? canonical_probe))
									(replace_membership_truth_for_alias
										(source_alias candidate) marker (qb_where physical_block))
									(if (not (nil? existing_probe))
										(rebind_driver_membership_probe
											stage existing_probe probe strategy (qb_where physical_block))
										(combine_where (qb_where physical_block) marker))))
								(make_query_block
									(qb_schema physical_block)
									(without_source_alias sources (source_alias candidate))
									(qb_fields physical_block)
									physical_where
									(qb_group physical_block)
									(qb_having physical_block)
									(qb_order physical_block)
									(qb_limit physical_block)
									(qb_offset physical_block)
									(qb_hidden physical_block)
									(candidate_stage_without_source (qb_stages physical_block) (gs_id stage))
									(join_optimizer_facts_without_aliases
										(qb_facts physical_block) (list (source_alias candidate)))))))))))))
(define without_source_alias (lambda (sources alias)
	(filter (coalesceNil sources '()) (lambda (src)
		(not (equal? (source_alias src) alias))))))

(define stage_output_column_for_alias (lambda (alias expr)
	(match expr
		((symbol get_column) tblvar _tbl_ignorecase col _col_ignorecase)
		(if (equal? tblvar alias) col nil)
		((quote get_column) tblvar _tbl_ignorecase col _col_ignorecase)
		(if (equal? tblvar alias) col nil)
		(cons _head tail) (reduce tail (lambda (found item)
			(if (not (nil? found)) found (stage_output_column_for_alias alias item))) nil)
		_ nil)))

(define stage_output_boolean_probe_term? (lambda (alias term)
	(match term
		((symbol coalesceNil) value false)
		(not (nil? (stage_output_column_for_alias alias value)))
		((quote coalesceNil) value false)
		(not (nil? (stage_output_column_for_alias alias value)))
		((symbol get_column) tblvar _tbl_ignorecase _col _col_ignorecase)
		(equal? tblvar alias)
		((quote get_column) tblvar _tbl_ignorecase _col _col_ignorecase)
		(equal? tblvar alias)
		_ false)))

(define exists_recset_probe_term? (lambda (alias term)
	(or (stage_output_boolean_probe_term? alias term)
		(and (presence_bool_stage_output_expr? term)
			(not (nil? (stage_output_column_for_alias alias term)))))))

(define exists_recset_truth_container? (lambda (expr)
	(match expr
		(cons head _tail) (or (expr_head_and? head)
			(or (expr_head_or? head)
				(or (expr_head_not? head)
					(or (expr_head_if? head)
						(or (equal? head (quote optimize))
							(equal? head (symbol "optimize")))))))
		_ false)))

(define exists_recset_probe_column (lambda (alias expr)
	(if (exists_recset_probe_term? alias expr)
		(stage_output_column_for_alias alias expr)
		(if (exists_recset_truth_container? expr)
			(reduce (cdr expr) (lambda (found item)
				(if (not (nil? found)) found
					(exists_recset_probe_column alias item))) nil)
			nil))))

(define stage_with_primary_aggregate (lambda (stage requested_col)
	(begin
		(define selected (scalar_first_probe_aggregate stage requested_col))
		(if (nil? selected)
			stage
			(make_group_stage
				(gs_id stage) (gs_input stage) (gs_domain stage) (gs_keys stage)
				(cons selected (filter (gs_aggregates stage)
					(lambda (ag) (not (equal? ag selected)))))
				(gs_having stage) (gs_output stage) (gs_order stage)
				(gs_limit stage) (gs_offset stage) (gs_facts stage))))))

(define rewrite_exists_recset_probe_refs (lambda (alias stage probe expr)
	(if (exists_recset_probe_term? alias expr)
		(logical_membership_probe_expr
			(stage_with_primary_aggregate stage
				(stage_output_column_for_alias alias expr))
			probe)
		(match expr
			(cons head tail) (cons head (map tail (lambda (item)
				(rewrite_exists_recset_probe_refs alias stage probe item))))
			_ expr))))

(define first_driver_lookup_key (lambda (stage sources)
	(reduce (qassoc_get (gs_facts stage) (quote lookup-keys) '()) (lambda (found key)
		(if (not (nil? found))
			found
			(reduce (coalesceNil sources '()) (lambda (resolved src)
				(if (or (not (nil? resolved))
					(nil? (direct_column_name_for_alias src key)))
					resolved key)) nil))) nil)))

(define first_exists_recset_source (lambda (stages block condition)
	(begin
		(define sources (qb_sources block))
		(reduce (coalesceNil sources '()) (lambda (found src)
			(if (not (nil? found))
				found
				(begin
					(define requested_col
						(exists_recset_probe_column (source_alias src) condition))
					(if (and (source_outer? src) (not (nil? requested_col))
						(recset_domain_stage_output_source? stages src requested_col))
						(begin
							(define stage (stage_by_id stages
								(stage_output_relation_id (source_relation src))))
							(if (not (nil? (first_driver_lookup_key stage
								(without_source_alias sources (source_alias src)))))
								src nil))
						nil)))) nil))))

(define query_block_with_exists_membership_requirement (lambda (stage_catalog block planning_session tx)
	(begin
		(define sources (qb_sources block))
		(define default_alias (if (empty_list? sources) nil (source_alias (car sources))))
		(define exists_src (first_exists_recset_source
			(qb_stages block) block (qb_where block)))
		(if (nil? exists_src)
			nil
			(begin
				(define producer (stage_by_id stage_catalog
					(stage_output_relation_id (source_relation exists_src))))
				/* A physical base input has no nested stage to resolve. Retain the
				discovery catalog for helper relations and relational inputs. */
				(define relation (source_relation (gs_input producer)))
				(define stage (if (and (string? relation) (not (physical_helper_relation? relation)))
					producer
					(group_stage_with_stage_catalog producer (lowering_catalog_stages stage_catalog))))
				(define probe_index (probe_stage_alias_index (qb_stages block) (list exists_src) nil planning_session))
				(define rewritten_sources (rewrite_scalar_first_probe_sources_using_index
					(qb_stages block) sources probe_index default_alias))
				(define driver_sources
					(without_source_alias rewritten_sources (source_alias exists_src)))
				(define candidate_telemetry
					(candidate_reorder_telemetry stage driver_sources block planning_session tx))
				(define costed_stage (group_stage_with_facts stage
					(merge (list candidate_telemetry (gs_facts stage)))))
				(define probe (first_driver_lookup_key costed_stage driver_sources))
				(define rewrite_consumer (lambda (expr)
					(rewrite_scalar_first_probe_expr_using_index
						(qb_stages block) probe_index default_alias expr)))
				(hybrid_reorder_query_block_using stage_catalog
					(make_query_block
						(qb_schema block)
						driver_sources
						(rewrite_consumer (qb_fields block))
						(rewrite_exists_recset_probe_refs
							(source_alias exists_src) costed_stage probe (qb_where block))
						(rewrite_consumer (qb_group block))
						(rewrite_consumer (qb_having block))
						(rewrite_consumer (qb_order block))
						(qb_limit block)
						(qb_offset block)
						(rewrite_consumer (qb_hidden block))
						(candidate_stage_without_source
							(qb_stages block) (gs_id stage))
						(merge (list
							(query_block_reorder_telemetry block planning_session)
							candidate_telemetry
							(list (list (quote membership_requirement) (list
								(list (quote access) (quote membership))
								(list (quote reuse) 1))))
							(qb_facts block)))) planning_session tx))))))

(define reorder_query_block_with_candidate_strategy_using (lambda (stage_catalog block planning_session tx)
	(begin
		(define sources (qb_sources block))
		(if (and (empty_list? sources) (empty_list? (qb_stages block)))
			(hybrid_reorder_query_block_using stage_catalog block planning_session tx)
			(if (equal? (qassoc_get (qb_facts block) (quote dml) false) true)
				/* Keep the mutation driver in declaration order. Inner ON terms
				still need the common binding walk: a flattened derived column
				may depend on aggregate inputs bound after its original leaf. */
				(if (single_source? sources) block
					(join_optimizer_normalize_inner_joins stage_catalog block))
				(begin
					(define candidate (first_candidate_source (qb_stages block) block))
					(if (nil? candidate)
						(begin
							(define exists_block
								(query_block_with_exists_membership_requirement stage_catalog block planning_session tx))
							(if (nil? exists_block)
								(hybrid_reorder_query_block_using stage_catalog block planning_session tx)
								exists_block))
						(begin
							(define stage (stage_by_id stage_catalog (stage_output_relation_id (source_relation candidate))))
							(define candidate_telemetry (candidate_reorder_telemetry stage sources block planning_session tx))
							(define facts (merge (list
								(query_block_reorder_telemetry block planning_session)
								(list (list (quote membership_requirement)
									(qassoc_set candidate_telemetry (quote reuse) 1))))))
							(query_block_with_reorder_facts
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
									(map (qb_stages block) (lambda (current_stage)
										(if (equal? (gs_id current_stage) (gs_id stage))
											(group_stage_with_facts current_stage
												(merge (list candidate_telemetry (gs_facts current_stage))))
											current_stage)))
									(qb_facts block))
								facts)))))))))

/* The outer UNION order is a useful delivery property for every unrestricted
ALL branch. Expose its positional expressions before join search, then restore
branch-local syntax: the UNION still owns the global window and ordering.
No physical carrier or operator enters the logical IR. Existing costing compares
an ordered join pipeline against a selective join followed by sorting. */
(define union_branch_with_delivery_order (lambda (node branch)
	(if (and (equal? (union_mode node) (quote all))
		(and (and (not (empty_list? (union_order node)))
			(query_block? (car (union_branches node))))
			(and (query_block? branch)
				(and (empty_list? (qb_order branch))
					(and (nil? (qb_limit branch)) (nil? (qb_offset branch)))))))
		(begin
			(define first_branch (car (union_branches node)))
			(define titles (projection_titles (expand_query_block_fields
				(qb_sources first_branch) (qb_fields first_branch) '())))
			(define fields (expand_query_block_fields (qb_sources branch) (qb_fields branch) '()))
			(define positions (union_order_positions titles (union_order node)))
			(define expressions (projection_exprs fields))
			(if (not (equal? (count titles) (count expressions)))
				(neumann_fail "join_reorder" "UNION branch column count mismatch") true)
			(make_query_block (qb_schema branch) (qb_sources branch) fields
				(qb_where branch) (qb_group branch) (qb_having branch)
				(map (produceN (count positions)) (lambda (i)
					(list (nth expressions (nth positions i)) (nth (nth (union_order node) i) 1))))
				(qb_limit branch) (qb_offset branch) (qb_hidden branch)
				(qb_stages branch) (qb_facts branch)))
		branch)))

(define union_branch_restore_local_order (lambda (planned original)
	(if (and (and (query_block? planned) (query_block? original))
		(empty_list? (qb_order original)))
		(make_query_block (qb_schema planned) (qb_sources planned) (qb_fields planned)
			(qb_where planned) (qb_group planned) (qb_having planned) (qb_order original)
			(qb_limit planned) (qb_offset planned) (qb_hidden planned)
			(qb_stages planned) (qb_facts planned)) planned)))

(define join_optimizer_bound_key_distinct (lambda (stages sources default_alias src key_col probe_condition planning_session tx)
	(begin
		(define stage (join_optimizer_source_stage stages src))
		(define input (if (group_stage? stage) (gs_input stage) src))
		(define input_col (if (group_stage? stage)
			(begin
				(define position (projection_expr_position
					(merge (map (group_key_cols (gs_keys stage)) (lambda (col) (list col col)))) key_col 0))
				(if (nil? position) nil (direct_column_name_for_alias input (nth (gs_keys stage) position)))) key_col))
		(planner_record_table_statistics_guards (list input) planning_session tx)
		(define stats (planner_column_statistics input input_col))
		(define prior (qassoc_get stats (quote distinct) nil))
		/* This NDV is an actual decision input. Retain a scalar metadata guard;
		never rerun the join search or inspect a shard from a cached-plan guard. */
		(if (source_is_base_table? input)
			(planner_record_guard_condition (list (quote equal?)
				(list (quote planner_column_distinct_estimate) (planner_quoted_value input) input_col)
				prior) planning_session "cost") nil)
		(coalesceNil prior
			(reduce (split_and_terms probe_condition) (lambda (found term)
				(coalesceNil found
					(match term
						'(op left right) (if (or (equal? op (quote equal?)) (equal? op (quote equal??)))
							(begin
								(define other (if (equal? (direct_column_name_for_alias src left) key_col) right
									(if (equal? (direct_column_name_for_alias src right) key_col) left nil)))
								(define binder (find sources (lambda (candidate)
									(not (nil? (direct_column_name_for_alias candidate other)))) nil))
								(if (nil? binder) nil
									(begin
										(planner_record_table_statistics_guards (list binder) planning_session tx)
										/* A declared singleton key has the table's row count as NDV.
										Do not manufacture this inference for a nonunique binding. */
										(if (contains? (source_storage_unique_key_sets binder)
											(list (direct_column_name_for_alias binder other)))
											(planner_source_row_count binder) nil)))) nil)
						_ nil))) nil) 1))))

/* This estimate describes invocation-owned nested scans. A bushy join has
a different preparation/materialization contract and must keep its own cost. */
(define join_optimizer_nested_scan_tree? (lambda (tree)
	(match tree
		((symbol join-leaf) _alias _predicates) true
		((quote join-leaf) _alias _predicates) true
		((symbol join-leaf) _alias) true
		((quote join-leaf) _alias) true
		((symbol join-node) _kind left right _predicates)
		(and (single_source? (join_optimizer_tree_aliases right))
			(join_optimizer_nested_scan_tree? left))
		((quote join-node) _kind left right _predicates)
		(and (single_source? (join_optimizer_tree_aliases right))
			(join_optimizer_nested_scan_tree? left))
		_ false)))

(define join_optimizer_nested_scan_cost (lambda (stages sources default_alias predicates planned planning_session tx)
	(begin
		(define ordered (join_optimizer_sources_for_order sources
			(join_optimizer_tree_aliases (qassoc_get planned (quote tree) nil))))
		(define condition (combine_where_terms (map predicates (lambda (entry)
			(qassoc_get entry (quote predicate) true))) true))
		(define source_rows (qassoc_get planned 'source_rows nil))
		(define state (reduce ordered (lambda (state src)
			(begin
				(define bound (nth state 0))
				(define invocations (nth state 1))
				(define base_rows (max 1 (if (nil? source_rows)
					(planner_estimate_planning_value (planner_source_row_estimate_using_stages stages src) 1000000)
					(nth source_rows (count bound)))))
				(define probe_condition (lookup_probe_condition_from_sources sources default_alias bound src condition))
				(define key_sets (unique_lookup_key_sets src (join_optimizer_source_stage stages src)))
				(define keys (if (empty_list? key_sets) '() (car key_sets)))
				(define bound_keys (filter keys (lambda (col)
					(reduce (split_and_terms probe_condition) (lambda (found term)
						(or found (unique_lookup_join_term? default_alias src col term))) false))))
				(define point (source_is_unique_lookup_from_sources? sources default_alias bound src stages condition nil false '()))
				(define per_invocation (if point 1
					(/ base_rows (reduce bound_keys (lambda (distinct col)
						/* Correlated key columns do not justify multiplying NDVs.
						Use the strongest single-key bound until joint statistics exist. */
						(max distinct (join_optimizer_bound_key_distinct stages sources default_alias
							src col probe_condition planning_session tx))) 1))))
				(define available (append (source_aliases bound) (source_alias src)))
				(define filters (filter predicates (lambda (entry)
					(begin
						(define aliases (qassoc_get entry (quote aliases) '()))
						(and (contains? aliases (source_alias src))
							(and (join_order_set_subset? aliases available)
								(not (reduce bound_keys (lambda (key_term col)
									(or key_term (unique_lookup_join_term? default_alias src col
										(qassoc_get entry (quote predicate) true)))) false))))))))
				(define outer (source_outer? src))
				(define post_filter? (lambda (entry)
					(and outer (equal? (qassoc_get entry (quote origin) nil) (quote where)))))
				(define match_selectivity (join_optimizer_product (map
					(filter filters (lambda (entry) (not (post_filter? entry)))) (lambda (entry)
						(join_optimizer_expr_selectivity sources default_alias
							(qassoc_get entry (quote predicate) true) planning_session)))))
				(define post_selectivity (join_optimizer_product (map
					(filter filters post_filter?) (lambda (entry)
						(join_optimizer_expr_selectivity sources default_alias
							(qassoc_get entry (quote predicate) true) planning_session)))))
				(define visited (* invocations (max 1 per_invocation)))
				(define matched (* visited match_selectivity))
				(define output (max 1 (* (if outer (max invocations matched) matched) post_selectivity)))
				(list (append bound src) output
					(+ (nth state 2) (if (empty_list? bound_keys)
						invocations 0))
					(+ (nth state 3) visited)
					(+ (nth state 4) (if (empty_list? bound_keys) 0
						invocations))
					(+ (nth state 5) output))))
			(list '() 1 0 0 0 0)))
		(define preparation (qassoc_get planned (quote cost_components) '()))
		/* Retain coefficient-free work for EXPLAIN and costgen. Calibration must
		be able to reprice this alternative, not trust its previous scalar cost. */
		(merge (list (planner_cost
			(* (nth state 2) planner_membership_scan_invocation_ns)
			(* (nth state 3) (+ planner_membership_scan_row_ns planner_membership_map_column_row_ns))
			(* (nth state 4) planner_membership_direct_probe_row_ns) 0 0
			(qassoc_get preparation (quote build_ns) 0) 0
			(qassoc_get preparation (quote compile_ns) 0) (nth state 1) 0.75)
			(list
				(list (quote nested_scan_work) (list (nth state 2) (nth state 3) (nth state 4)))
				(list (quote nested_reduce_rows) (nth state 5))))))))

(define join_optimizer_composite_lookup_rows (lambda (stage_catalog sources default_alias graph src planning_session)
	(begin
		(define aliases (filter (join_hypergraph_expr_aliases default_alias (source_aliases sources) (source_join_expr src))
			(lambda (alias) (not (equal? alias (source_alias src))))))
		(join_optimizer_product (map aliases (lambda (alias)
			(join_optimizer_source_rows stage_catalog sources default_alias graph
				(join_optimizer_source_by_alias sources alias) planning_session)))))))

/* Producer preparation is query-wide work. Guard its base inputs through
published scalar statistics, and count a canonical logical producer once
even when the same stage is bound through more than one source alias. */
(define join_optimizer_stage_input_cost_guards (lambda (input planning_session tx)
	(if (union_block? input)
		(map (union_branches input) (lambda (branch)
			(join_optimizer_stage_input_cost_guards branch planning_session tx)))
		(planner_record_table_statistics_guards
			(if (query_block? input) (qb_sources input) (list input)) planning_session tx))))

(define join_optimizer_block_nested_scan_cost (lambda (stages block planning_session tx)
	(begin
		(define tree (qassoc_get (qb_facts block) (quote join_plan) nil))
		(define prior (qassoc_get (qb_facts block) (quote join_cost) '()))
		/* A bushy candidate retains the calibrated cost of its own subtree
		preparation; it is not flattened into fictitious nested invocations. */
		(if (not (join_optimizer_nested_scan_tree? tree)) prior
			(join_optimizer_nested_scan_cost stages (qb_sources block)
				(qassoc_get (qb_facts block) (quote default_alias) (source_alias (car (qb_sources block))))
				(join_optimizer_costed_predicates (extract_join_hypergraph block))
				(list (list (quote tree) tree)
					(list (quote cost_components) prior)) planning_session tx)))))

(define join_optimizer_composite_presence_preparation_cost (lambda (stages changed planning_session tx)
	(begin
		(define producer_ids (merge_unique (map changed (lambda (src)
			(list (stage_output_relation_id (source_relation src)))))))
		(define estimates (map producer_ids (lambda (id)
			(begin
				(define stage (stage_by_id stages id))
				(join_optimizer_stage_input_cost_guards (gs_input stage) planning_session tx)
				(planner_stage_input_rows (gs_input stage))))))
		/* Unknown producer cardinality must not make a candidate look free. */
		(if (not (reduce estimates (lambda (known rows) (and known (number? rows))) true)) nil
			(planner_cost 0 0 0 0 0
				(* (planner_add_estimates estimates) planner_group_relation_build_row_ns)
				0 0 0 0.7)))))

(define join_optimizer_composite_presence_probe_cost (lambda (stages changed basic probe planning_session tx)
	(begin
		(define graph (extract_join_hypergraph basic))
		(define sources (qb_sources basic))
		(define default_alias (qassoc_get (qb_facts basic) (quote default_alias) (source_alias (car sources))))
		/* Multiple columns of one outer relation share an invocation domain.
		Multiply distinct relation domains, never individual key-column NDVs. */
		(define probe_rows (reduce changed (lambda (total src)
			(+ total (join_optimizer_composite_lookup_rows stages sources default_alias graph src planning_session))) 0))
		(define probe_cost (join_optimizer_block_nested_scan_cost stages probe planning_session tx))
		(planner_cost_add probe_cost (planner_membership_direct_probe_cost probe_rows)
			(qassoc_get probe_cost (quote expected_rows) 0)
			(min 0.75 (qassoc_get probe_cost (quote confidence) 0.5))))))

/* The joined candidate always includes this preparation term in the existing
cost model. Search the bound candidate first: when its confidence-adjusted upper
cost is below preparation alone, no joined driver/order can beat it. This is a
lower bound on the model, not a claim that a warm cache is rebuilt at execution.
Overlapping/unknown bounds retain both complete searches and the usual choice. */
(define join_optimizer_reorder_composite_presence (lambda (stages changed basic exposed planning_session tx)
	(begin
		(define probe (reorder_query_block_with_candidate_strategy_using stages basic planning_session tx))
		(define preparation (join_optimizer_composite_presence_preparation_cost stages changed planning_session tx))
		(define probe_cost (join_optimizer_composite_presence_probe_cost stages changed basic probe planning_session tx))
		(define pruned (and (not (nil? preparation)) (planner_cost_clear_winner? probe_cost preparation)))
		(if pruned
			(query_block_with_reorder_facts probe
				(list (list (quote composite_presence_costs) (list preparation probe_cost))
					(list (quote composite_presence_choice) "bound_domain")
					(list (quote composite_presence_joined_search) "pruned_by_preparation_lower_bound")))
			(begin
				(define promoted (reorder_query_block_with_candidate_strategy_using stages exposed planning_session tx))
				(if (nil? preparation) promoted
					(begin
						(define promoted_cost (join_optimizer_block_nested_scan_cost stages promoted planning_session tx))
						(define joined_cost (planner_cost_add promoted_cost preparation
							(qassoc_get promoted_cost (quote expected_rows) 0) 0.7))
						(define bound_domain_wins (planner_cost_clear_winner? probe_cost joined_cost))
						(query_block_with_reorder_facts (if bound_domain_wins probe promoted)
							(list (list (quote composite_presence_costs) (list joined_cost probe_cost))
								(list (quote composite_presence_choice) (if bound_domain_wins "bound_domain" "joined_domain"))
								(list (quote composite_presence_joined_search) "searched"))))))))))

/* Expose CONCAT components before join ordering and scan/index analysis.
Only positive WHERE/ON truth contexts are rewritten: FALSE and UNKNOWN both
reject a candidate there. All comparisons stay in string space. */
(define concat_lookup_parts (lambda (expr)
	(match expr
		(cons head args) (if (has? '(concat sql_concat) head)
			(merge (map args concat_lookup_parts)) (list expr))
		_ (list expr))))

/* CONCAT formats mixed COALESCE branches even when the merged SQL type is
text. Elide its unary formatting only when every possible value is text/NULL. */
(define concat_lookup_string_value? (lambda (sources expr)
	(match expr
		((symbol regexp_replace) _value " +$" "") true
		(cons (symbol coalesceNil) args)
		(reduce args (lambda (text arg) (and text (concat_lookup_string_value? sources arg))) true)
		_ (or (string? expr) (nil? expr)
			(and (sql_column_ref? expr) (sql_text_type? (sql_info_type (sql_expr_info sources expr))))))))

(define concat_lookup_text (lambda (sources expr)
	(if (concat_lookup_string_value? sources expr) expr (list (quote concat) expr))))

/* SimpleFold has width-preserving ASCII classes except
K/S (Kelvin sign, long S). Binary comparisons have no restriction.
Unknown collations retain the original comparison. */
(define concat_lookup_fold_safe? (lambda (text)
	(and (string? text)
		(reduce (produceN (strlen text)) (lambda (safe i)
			(begin
				(define ch (substr text i 1))
				(and safe (<= ch "~") (not (has? '("k" "K" "s" "S") ch))))) true))))

(define concat_lookup_pure? (lambda (expr)
	(match expr
		((symbol get_column) _alias _ci _column _cci) true
		(cons head args) (and (expression_foldable? head)
			(reduce args (lambda (pure arg) (and pure (concat_lookup_pure? arg))) true))
		_ (not (symbol? expr)))))

/* A split repeats its input for affix and residual tests. NULL guards may
also read residual components. Repeat only references, literals and cheap
NULL-default wrappers; leave computed expressions to their existing plan. */
(define concat_lookup_repeat_safe? (lambda (expr)
	(match expr
		((symbol regexp_replace) value " +$" "") (concat_lookup_repeat_safe? value)
		((symbol get_column) _alias _ci _column _cci) true
		(cons (symbol coalesceNil) args)
		(reduce args (lambda (safe arg) (and safe (concat_lookup_repeat_safe? arg))) true)
		(cons _head _args) false
		_ (not (symbol? expr)))))

(define concat_lookup_nonnull_terms (lambda (parts)
	(map parts (lambda (part) (list (quote not) (list (quote nil?) part))))))

(define concat_lookup_compare (lambda (comparison left right)
	/* Native equality also equates NULL with false-like values. Guard both
	operands in SQL truth contexts, checking CONCAT components before formatting. */
	(if (equal? comparison (quote equal?))
		(boolean_fold_and_terms (append
			(concat_lookup_nonnull_terms (merge (list (concat_lookup_parts left) (concat_lookup_parts right))))
			(list comparison left right)))
		(list comparison left right))))

/* Bounds-safe substrings preserve NULL and reject overlapping affixes without
allocating the full concatenation. A singleton numeric component is formatted
as text, never parsed back into a number. A successful constant-affix match
already has a non-NULL input guard. Check residual components before formatting
so nullable numeric/text components are evaluated as text only once. */
(define concat_lookup_peel (lambda (sources comparison text parts binary)
	(begin
		(define first (car parts))
		(define last (nth parts (- (count parts) 1)))
		(define prefix (and (> (count parts) 1) (string? first)
			(or binary (concat_lookup_fold_safe? first))))
		(define suffix (and (> (count parts) 1) (string? last)
			(or binary (concat_lookup_fold_safe? last))))
		(if prefix
			(list (quote and)
				(list comparison (list (quote sql_substr) text 1 (strlen first)) first)
				(concat_lookup_peel sources comparison
					(list (quote sql_substr) text (+ (strlen first) 1)) (cdr parts) binary))
			suffix
			(begin
				(define rest (slice parts 0 (- (count parts) 1)))
				(define remaining (list (quote -) (list (quote strlen) text) (strlen last)))
				(list (quote and)
					(list (quote >=) (list (quote strlen) text) (strlen last))
					(list comparison (list (quote sql_substr) text
						(list (quote +) remaining 1)) last)
					(concat_lookup_peel sources comparison
						(list (quote sql_substr) text 1 remaining) rest binary)))
			(begin
				(define result (list comparison text
					(if (equal? (count parts) 1) (concat_lookup_text sources first)
						(cons (quote concat) parts))))
				(if (equal? comparison (quote equal?))
					(boolean_fold_and_terms (append (concat_lookup_nonnull_terms parts) result)) result))))))

(define concat_lookup_split_affixes (lambda (sources comparison left right binary)
	(begin
		(define parts (concat_lookup_parts right))
		(if (or (< (count parts) 2)
			(not (or (concat_lookup_string_value? sources left) (sql_text_type? (sql_info_type (sql_expr_info sources left)))))
			(not (concat_lookup_pure? left))
			(not (concat_lookup_repeat_safe? left))
			(not (reduce parts (lambda (pure part) (and pure (concat_lookup_pure? part))) true))) nil
			(begin
				/* Fold frontend spellings such as COALESCE(literal,'') only
				when closed; captured or session expressions are never folded. */
				(define parts (map parts (lambda (part)
					(if (empty_list? (query_expr_alias_set "" part '()))
						(match part
							((symbol coalesceNil) value "") (if (string? value) value part)
							_ (try (lambda () (tryfold part)) (lambda (_error) part))) part))))
				(if (and
					(or (not (equal? comparison (quote equal?)))
						(reduce parts (lambda (safe part) (and safe (concat_lookup_repeat_safe? part))) true))
					(or (and (string? (car parts)) (or binary (concat_lookup_fold_safe? (car parts))))
						(and (string? (nth parts (- (count parts) 1)))
							(or binary (concat_lookup_fold_safe? (nth parts (- (count parts) 1)))))))
					(begin
						(define result (concat_lookup_peel sources comparison left parts binary))
						(if (equal? comparison (quote equal?))
							(list (quote and) (list (quote not) (list (quote nil?) left)) result) result)) nil))))))

/* Cancel matching pure components on both sides, including variable components.
The NULL guard is essential: CONCAT(NULL,a)=CONCAT(NULL,b) rejects every row.
Cancellation is independent of byte widths because the removed components are
identical. Keep at least one component per side for the final string comparison. */
(define concat_lookup_join (lambda (sources parts)
	(if (equal? (count parts) 1) (concat_lookup_text sources (car parts))
		(cons (quote concat) parts))))

(define concat_lookup_common_end (lambda (left right)
	(if (or (< (count left) 2) (< (count right) 2)) nil
		(expression_equal? (car left) (car right)) (quote prefix)
		(expression_equal? (nth left (- (count left) 1)) (nth right (- (count right) 1))) (quote suffix)
		nil)))

(define concat_lookup_cancel (lambda (sources comparison left right binary)
	(begin
		(define common (concat_lookup_common_end left right))
		(if (nil? common)
			(coalesceNil (concat_lookup_split_affixes sources comparison
				(concat_lookup_join sources left) (concat_lookup_join sources right) binary)
				(concat_lookup_compare comparison (concat_lookup_join sources left) (concat_lookup_join sources right)))
			(begin
				(define prefix (equal? common (quote prefix)))
				(define removed (if prefix (car left) (nth left (- (count left) 1))))
				(list (quote and) (list (quote not) (list (quote nil?) removed))
					(concat_lookup_cancel sources comparison
						(if prefix (cdr left) (slice left 0 (- (count left) 1)))
						(if prefix (cdr right) (slice right 0 (- (count right) 1))) binary)))))))

(define concat_lookup_split (lambda (sources comparison left right binary)
	(begin
		(define left_parts (concat_lookup_parts left))
		(define right_parts (concat_lookup_parts right))
		(if (and (not (nil? (concat_lookup_common_end left_parts right_parts)))
			(concat_lookup_pure? left) (concat_lookup_pure? right)
			(or (not (equal? comparison (quote equal?)))
				(reduce (merge (list left_parts right_parts)) (lambda (safe part)
					(and safe (concat_lookup_repeat_safe? part))) true)))
			(concat_lookup_cancel sources comparison left_parts right_parts binary)
			(concat_lookup_split_affixes sources comparison left right binary)))))

(define concat_lookup_binary_names '("bin" "binary" "utf8" "utf8mb4" "utf8_bin" "utf8mb4_bin" "latin1_bin" "ascii_bin"))
/* Resolve candidate relations only for a matching CONCAT comparison. Loading
this rule must not populate collation caches for unrelated queries. */
(define concat_lookup_binary_relation? (lambda (less)
	(reduce concat_lookup_binary_names (lambda (found name)
		(or found (equal? less (collate name false)))) false)))


/* Numeric text has a fixed ASCII representation. Unannotated text equality
does not supply a compositional collation proof; text components require the
explicit binary relation handled below. */
(define concat_lookup_raw_side_safe? (lambda (sources expr)
	(begin
		(define parts (concat_lookup_parts expr))
		(or (< (count parts) 2)
			(reduce parts (lambda (safe part)
				(and safe (or (string? part)
					(has? '("INT" "INTEGER" "BIGINT" "SMALLINT" "TINYINT" "MEDIUMINT" "DECIMAL" "NUMERIC" "FLOAT" "DOUBLE" "REAL")
						(sql_info_type (sql_expr_info sources part)))))) true)))))

/* Test the call shape before resolving types or collations. Unrelated
predicates keep their original tree and do not enter CONCAT analysis. */
(define concat_lookup_call? (lambda (expr)
	(match expr
		(cons (symbol concat) _args) true
		(cons (symbol sql_concat) _args) true
		_ false)))

/* The frontend has already selected space padding. A literal ending in
a non-space stops trimming at that boundary, even for an empty final value.
Keep the entire comparison when the boundary could move into the prefix. */
(define concat_lookup_fixed_end? (lambda (expr)
	(match expr
		((symbol coalesceNil) value "") (concat_lookup_fixed_end? value)
		_ (and (string? expr) (> (strlen expr) 0) (not (equal? (substr expr (- (strlen expr) 1) 1) " "))))))

(define concat_lookup_padded_operand (lambda (sources expr)
	(match expr
		((symbol regexp_replace) value " +$" "")
		(if (not (concat_lookup_call? value)) expr (begin
			(define parts (cdr value))
			(if (< (count parts) 2) expr
				(concat_lookup_fixed_end? (nth parts (- (count parts) 1))) value
				(and (concat_lookup_fixed_end? (nth parts (- (count parts) 2)))
					(concat_lookup_string_value? sources (nth parts (- (count parts) 1))))
				(cons (car value) (append (slice parts 0 (- (count parts) 1))
					(list 'regexp_replace (nth parts (- (count parts) 1)) " +$" "")))
				expr)))
		_ expr)))

/* Preflight only positive Boolean branches and direct operands. Do not walk
embedded stage plans or prepare the rewrite machinery for unrelated queries. */
(define concat_lookup_candidate? (lambda (expr)
	(match expr
		(cons head args)
		(if (has? '(and or) head)
			(reduce args (lambda (found arg) (or found (concat_lookup_candidate? arg))) false)
			(reduce args (lambda (found arg) (or found
				(match arg
					((symbol regexp_replace) value " +$" "") (concat_lookup_call? value)
					_ (concat_lookup_call? arg)))) false))
		_ false)))

(define concat_lookup_term (lambda (sources term)
	(match term
		(cons (symbol or) terms) (cons (quote or) (map terms (lambda (item) (concat_lookup_term sources item))))
		(cons (symbol and) terms) (begin
			(define rewritten (map terms (lambda (item) (concat_lookup_term sources item))))
			(if (expression_equal? terms rewritten) term (boolean_fold_and_terms rewritten)))
		/* Native equal? can match two NULL values; it is not a SQL truth
		context equality and must retain its original expression. */
		'(operator left right) (if (or (not (equal? operator (quote equal??)))
			(not (or (concat_lookup_call? left) (concat_lookup_call? right)))
			(not (and (concat_lookup_raw_side_safe? sources left)
				(concat_lookup_raw_side_safe? sources right)))) term
			(coalesceNil
				(concat_lookup_split sources operator left right false)
				(concat_lookup_split sources operator right left false) term))
		((symbol equal_collate) left right name)
		(if (has? concat_lookup_binary_names name)
			(begin
				(define lhs (concat_lookup_padded_operand sources left))
				(define rhs (concat_lookup_padded_operand sources right))
				(if (or (concat_lookup_call? lhs) (concat_lookup_call? rhs))
					(coalesceNil
						(concat_lookup_split sources (quote equal?) lhs rhs true)
						(concat_lookup_split sources (quote equal?) rhs lhs true) term) term)) term)
		((symbol sql_compare) left right less operator)
		(if (and (or (concat_lookup_call? left) (concat_lookup_call? right))
			(has? '("equal?" "equal??") operator)
			(concat_lookup_binary_relation? less))
			(coalesceNil (concat_lookup_split sources (quote equal?) left right true)
				(concat_lookup_split sources (quote equal?) right left true) term) term)
		(cons head args)
		/* Typed expression compilation retains the declared callable identity.
		Recognize that same primitive, without inspecting a procedure body. */
		(if (and (identical? head sql_compare) (equal? (count args) 4))
			(concat_lookup_term sources (cons (quote sql_compare) args)) term)
		_ term)))

(define concat_lookup_condition (lambda (sources condition)
	(if (nil? condition) nil (concat_lookup_term sources condition))))

(define expose_concat_lookup_keys (lambda (block)
	(begin
		(define sources (qb_sources block))
		(define rewritten_sources (map sources (lambda (src)
			(begin
				(define condition (concat_lookup_condition sources (source_join_expr src)))
				(if (expression_equal? condition (source_join_expr src)) src
					(source_with_join_expr src condition))))))
		(define condition (concat_lookup_condition sources (qb_where block)))
		(if (and (expression_equal? sources rewritten_sources)
			(expression_equal? condition (qb_where block))) block
			(make_query_block
				(qb_schema block) rewritten_sources (qb_fields block) condition
				(qb_group block) (qb_having block) (qb_order block) (qb_limit block)
				(qb_offset block) (qb_hidden block) (qb_stages block) (qb_facts block))))))

/* Retain the consumer predicate. A bound equality on an unmodified
UNION ALL export can also constrain the input scan. Match by ordinal,
since only the first branch owns the public field names. Preserve the
operator and positional parameter expression, never the current value. */
(define union_literal_scan_branch (lambda (branch titles tests)
	(if (and (query_block? branch) (equal? (count (qb_sources branch)) 1)
		(string? (source_relation (car (qb_sources branch))))
		(empty_list? (qb_group branch)) (nil? (qb_having branch))
		(empty_list? (qb_order branch)) (nil? (qb_limit branch)) (nil? (qb_offset branch))
		(empty_list? (qb_stages branch)) (empty_list? (qb_hidden branch))
		(not (query_requires_fresh_invocation? branch nil nil))
		(reduce (projection_exprs (qb_fields branch)) (lambda (plain expr)
			(and plain (match expr
				((symbol get_column) owner _ci _name _ic) (equal? owner (source_alias (car (qb_sources branch))))
				_ (logical_literal_value? expr)))) true))
		(begin
			(define fields (logical_union_projection_with_titles titles (qb_fields branch)))
			/* Use the resolved SQL comparison as a residual. An input
			column's physical index can have a different order from the
			export, including binary order under a case-insensitive test. */
			(define filters (filter (map tests (lambda (test) (begin
				(define value (get_assoc fields (car test) nil))
				(match value
					((symbol get_column) _owner _ci _name _ic) (list equal?? value (cadr test))
					_ nil)))) (lambda (expr) (not (nil? expr)))))
			(if (empty_list? filters) branch
				(make_query_block (qb_schema branch) (qb_sources branch) (qb_fields branch)
					(combine_where_terms filters (qb_where branch))
					(qb_group branch) (qb_having branch) (qb_order branch) (qb_limit branch)
					(qb_offset branch) (qb_hidden branch) (qb_stages branch) (qb_facts branch))))
		branch)))

(define union_literal_scan_inputs (lambda (src relation condition)
	(if (and (not (source_outer? src)) (equal? (union_mode relation) 'all)
		(empty_list? (union_order relation)) (nil? (union_limit relation)) (nil? (union_offset relation)))
		(begin
			(define tests (filter (map (split_and_terms condition) (lambda (term)
				(match term
					((symbol equal??) ((symbol get_column) alias _ci name _ic) value)
					(if (and (equal? alias (source_alias src)) (constant_derived_projection_expr? value))
						(list name value) nil)
					_ nil))) (lambda (test) (not (nil? test)))))
			(if (empty_list? tests) relation (begin
				(define titles (union_canonical_fields relation))
				(define names (binding_field_titles titles))
				(if (not (equal? (count names) (count (merge_unique (list names))))) relation
					(make_union_block (union_mode relation)
						(map (union_branches relation) (lambda (branch)
							(union_literal_scan_branch branch titles tests)))
						(union_order relation) (union_limit relation) (union_offset relation) (union_facts relation))))))
		relation)))

/* A null-rejected composite presence join has two legal implementations:
an indexed lookup over the bound outer domain, or a reusable tuple relation.
Retain both searches only for blocks whose composite edge changes. The
ordinary binary-edge promotion and every original predicate stay intact. */
(define join_reorder_node_using (lambda (stage_catalog node planning_session tx)
	(if (query_block? node)
		(begin
			/* A retained QB/UNION operand owns stages below the root IR catalog.
			Keep that lexical directory available while planning its children and
			membership probes; the catalog is compile-local and adds no carrier. */
			(define stage_catalog (lowering_catalog_with_local_stages stage_catalog (qb_stages node)))
			/* CONTRACT: stage inputs are planned bottom-up exactly once. A parent
			membership requirement embeds the completed logical stage, including its
			join tree; it must never capture an earlier, unplanned catalog entry. */
			(define node (make_query_block
				(qb_schema node)
				/* A retained relation owns its ORDER/LIMIT boundary and helpers, but
				still needs the same logical planning as a stage input or UNION branch.
				Visit it before the consumer graph; physical preparation only consumes
				the resulting join tree and membership requirements. */
				(map (qb_sources node) (lambda (src)
					(begin
						(define relation (source_relation src))
						(define relation (if (union_block? relation)
							(union_literal_scan_inputs src relation (qb_where node)) relation))
						(if (or (query_block? relation) (union_block? relation))
							(source_with_relation src
								(join_reorder_node_using
									(lowering_catalog_with_local_stages stage_catalog
										(join_reorder_node_stage_catalog relation))
									relation planning_session tx))
							src))))
				(qb_fields node) (qb_where node)
				(qb_group node) (qb_having node) (qb_order node) (qb_limit node)
				(qb_offset node) (qb_hidden node)
				(map (qb_stages node) (lambda (stage)
					(join_reorder_stage_using stage_catalog stage planning_session tx)))
				(qb_facts node)))
			(define node (normalize_logical_membership node planning_session tx))
			(define node (if (or (concat_lookup_candidate? (qb_where node))
				(reduce (qb_sources node) (lambda (found src)
					(or found (concat_lookup_candidate? (source_join_expr src)))) false))
				(expose_concat_lookup_keys node) node))
			(define exposed (expose_null_rejected_join_edges node true))
			(define has_composite_presence (reduce (qb_sources node) (lambda (found src)
				(or found (and (source_outer? src)
					(and (not (source_outer? (join_optimizer_source_by_alias (qb_sources exposed) (source_alias src))))
						(presence_stage_output_source? stage_catalog src))))) false))
			(if (not has_composite_presence)
				(reorder_query_block_with_candidate_strategy_using stage_catalog exposed planning_session tx)
				(begin
					(define basic (expose_null_rejected_join_edges node false))
					(define changed (filter (qb_sources basic) (lambda (src)
						(and (source_outer? src) (not (source_outer? (join_optimizer_source_by_alias (qb_sources exposed) (source_alias src))))))))
					(if (or (empty_list? changed) (reduce changed (lambda (unsupported src)
						(or unsupported (not (presence_stage_output_source? stage_catalog src)))) false))
						(reorder_query_block_with_candidate_strategy_using stage_catalog exposed planning_session tx)
						(join_optimizer_reorder_composite_presence stage_catalog changed basic exposed planning_session tx)))))
		(if (union_block? node)
			(make_union_block
				(union_mode node)
				(map (union_branches node) (lambda (branch)
					(union_branch_restore_local_order
						(join_reorder_node_using stage_catalog
							(union_branch_with_delivery_order node branch) planning_session tx)
						branch)))
				(union_order node)
				(union_limit node)
				(union_offset node)
				(union_facts node))
			node))))

(define join_reorder_stage_using (lambda (stage_catalog stage planning_session tx)
	(if (group_stage? stage)
		(group_stage_with_reorder_facts
			(make_group_stage
				(gs_id stage)
				(join_reorder_node_using stage_catalog (gs_input stage) planning_session tx)
				(gs_domain stage)
				(gs_keys stage)
				(gs_aggregates stage)
				(gs_having stage)
				(gs_output stage)
				(gs_order stage)
				(gs_limit stage)
				(gs_offset stage)
				(gs_facts stage)))
		stage)))

(define query_block_without_logical_stages (lambda (block)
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

(define normalize_stage_dependencies_node (lambda (node)
	(if (query_block? node)
		(normalize_stage_dependencies_query_block node)
		(if (union_block? node)
			(normalize_stage_dependencies_union_block node)
			(list node '())))))

(define normalize_stage_dependencies_stage (lambda (stage)
	(if (group_stage? stage)
		(begin
			(define input_result (normalize_stage_dependencies_node (gs_input stage)))
			(define input_node (nth input_result 0))
			(define nested_stages (nth input_result 1))
			/* A scoped program owns its child's producers at invocation time.
			Ordinary groups promote those producers to their enclosing catalog. */
			(define normalized_input (if (and (query_block? input_node)
				(not (scoped_relational_program_stage? stage)))
				(query_block_without_logical_stages input_node)
				input_node))
			(list
				(make_group_stage
					(gs_id stage)
					normalized_input
					(gs_domain stage)
					(gs_keys stage)
					(gs_aggregates stage)
					(gs_having stage)
					(gs_output stage)
					(gs_order stage)
					(gs_limit stage)
					(gs_offset stage)
					(physicalize_membership_requirement_expr (gs_facts stage)))
				/* Iteration children are scoped programs. Their normal local stage
				catalogs must execute inside each transition, not before the loop. */
				(if (scoped_relational_program_stage? stage) '() nested_stages)))
		(list stage '()))))

(define normalize_stage_dependencies_stages (lambda (stages)
	(match (coalesceNil stages '())
		(cons stage rest) (begin
			(define head (normalize_stage_dependencies_stage stage))
			(define tail (normalize_stage_dependencies_stages rest))
			(merge_unique (list (nth head 1) (list (nth head 0)) tail)))
		_ '())))

(define normalize_stage_dependencies_query_block (lambda (block) (begin
	/* Retained relational operands have their own query scope. Normalize its
	producers recursively without exporting their catalog to the parent. */
	(define sources (map (qb_sources block) (lambda (source) (begin
		(define relation (source_relation source))
		(if (or (query_block? relation) (union_block? relation))
			(source_with_relation source (car (normalize_stage_dependencies_node relation))) source)))))
	(define normalized_stages (normalize_stage_dependencies_stages (qb_stages block)))
	(define normalized_block (make_query_block
		(qb_schema block) sources (qb_fields block) (qb_where block)
		(qb_group block) (qb_having block) (qb_order block)
		(qb_limit block) (qb_offset block) (qb_hidden block)
		normalized_stages (qb_facts block)))
	(list normalized_block normalized_stages))))

(define normalize_stage_dependencies_union_block (lambda (block)
	(begin
		(define branch_results (map (union_branches block) normalize_stage_dependencies_node))
		(list
			(make_union_block
				(union_mode block)
				(map branch_results (lambda (item) (nth item 0)))
				(union_order block)
				(union_limit block)
				(union_offset block)
				(union_facts block))
			(merge_unique (map branch_results (lambda (item) (nth item 1))))))))

/* Index stage producers by ID. Logical consumers use exact producer bindings;
physical cache-column adapters share this index after logical planning. */
(define stage_output_stage_index (lambda (stages)
	(reduce (coalesceNil stages '()) (lambda (index stage)
		(if (group_stage? stage) (set_assoc index (gs_id stage) stage) index)) '())))

(define stage_output_single_aggregate_columns (lambda (stage_index sources)
	(filter (map (coalesceNil sources '()) (lambda (src)
		(begin
			(define relation (source_relation src))
			(define stage (if (stage_output_relation? relation)
				(get_assoc stage_index (stage_output_relation_id relation))
				nil))
			(if (and (group_stage? stage) (equal? (count (gs_aggregates stage)) 1))
				(list (source_alias src) (quote aggregate-column)
					(aggregate_col_name_using (gs_input stage) (car (gs_aggregates stage))))
				nil))))
		(lambda (entry) (not (nil? entry))))))

(define aggregate_column_name? (lambda (col)
	(and (string? col) (and (>= (strlen col) 4) (equal? (substr col 0 4) "agg_")))))

/* ------------------------------------------------------------------------- */
/* Boolean constant-folding on the normalized IR (todos/boolean-tautology-folding.md).
Runs on the already-decorrelated, already-merged IR (after
merge_compatible_stage_output_left_joins_ir), so two occurrences of the same
correlated EXISTS check are already the same stage-output alias and match
structurally without any further alias-normalization here. Plain 2-valued
boolean algebra is safe in this truth context: every predicate this pass
folds already reached its final IR shape via coalesceNil/comparison
encodings (e.g. EXISTS lowers to `(> (coalesceNil (get_column ...) 0) 0)`)
that are never SQL-NULL by construction. */

(define expr_head_and? (lambda (head) (or (equal? head (quote and)) (equal? head (symbol "and")))))
(define expr_head_or? (lambda (head) (or (equal? head (quote or)) (equal? head (symbol "or")))))
(define expr_head_not? (lambda (head) (or (equal? head (quote not)) (equal? head (symbol "not")))))
(define expr_head_sql_not? (lambda (head) (or (equal? head (quote sql_not)) (equal? head (symbol "sql_not")))))
(define expr_head_if? (lambda (head) (or (equal? head (quote if)) (equal? head (symbol "if")))))

/* SQL parser literals retain their spelling. Within an explicit boolean
operator, "0" and "1" have the same truth values as false and true; keep this
local to the boolean fold so string-valued expressions elsewhere remain
untouched. A list is expression syntax, never a scalar boolean literal.
Reject it before coercive scalar equality can render nested logical relations
and their declaration payloads as strings. */
(define boolean_fold_true_literal? (lambda (expr)
	(if (list? expr) false
		(or (literal_true? expr) (or (equal? expr "1") (equal? expr 1))))))

(define boolean_fold_false_literal? (lambda (expr)
	(if (list? expr) false
		(or (literal_false? expr) (or (equal? expr "0") (equal? expr 0))))))

(define boolean_fold_not (lambda (folded_inner)
	(if (boolean_fold_true_literal? folded_inner)
		false
		(if (boolean_fold_false_literal? folded_inner)
			true
			(match folded_inner
				(cons head tail) (if (and (expr_head_not? head) (equal? (count tail) 1))
					(car tail)
					(list (quote not) folded_inner))
				_ (list (quote not) folded_inner))))))

/* True when some folded term's negation is also present among the folded
terms -- the (A OR NOT A) / (A AND NOT A) shape. Both sides were normalized
by this same fold pass, so a correlated EXISTS check appearing verbatim on
both sides of the connective always matches here, even when one side is
wrapped in an extra NOT. */
(define terms_have_negation_pair? (lambda (folded_terms)
	(reduce folded_terms (lambda (found term)
		(or found (contains? folded_terms (boolean_fold_not term))))
		false)))

(define boolean_fold_and_terms (lambda (folded_terms)
	(begin
		(define has_false (reduce folded_terms (lambda (found term) (or found (boolean_fold_false_literal? term))) false))
		(if has_false
			false
			(begin
				(define kept (reduce folded_terms (lambda (acc term)
					(if (boolean_fold_true_literal? term) acc (append_unique acc term)))
					'()))
				(if (terms_have_negation_pair? kept)
					false
					(match kept
						'() true
						(cons single '()) single
						_ (cons (quote and) kept))))))))

(define boolean_fold_or_terms (lambda (folded_terms)
	(begin
		(define has_true (reduce folded_terms (lambda (found term) (or found (boolean_fold_true_literal? term))) false))
		(if has_true
			true
			(begin
				(define kept (reduce folded_terms (lambda (acc term)
					(if (boolean_fold_false_literal? term) acc (append_unique acc term)))
					'()))
				(if (terms_have_negation_pair? kept)
					true
					(match kept
						'() false
						(cons single '()) single
						_ (cons (quote or) kept))))))))

(define boolean_fold_if (lambda (folded_cond folded_then folded_else)
	(if (boolean_fold_true_literal? folded_cond)
		folded_then
		(if (boolean_fold_false_literal? folded_cond)
			folded_else
			(if (and (boolean_fold_true_literal? folded_then) (boolean_fold_false_literal? folded_else))
				folded_cond
				(if (and (boolean_fold_false_literal? folded_then) (boolean_fold_true_literal? folded_else))
					(boolean_fold_not folded_cond)
					(list (quote if) folded_cond folded_then folded_else)))))))

(define boolean_fold_expr (lambda (expr)
	(match expr
		(cons head tail) (begin
			(define folded_tail (map tail boolean_fold_expr))
			(if (and (expr_head_and? head) (>= (count folded_tail) 1))
				(boolean_fold_and_terms folded_tail)
				(if (and (expr_head_or? head) (>= (count folded_tail) 1))
					(boolean_fold_or_terms folded_tail)
					(if (and (expr_head_not? head) (equal? (count folded_tail) 1))
						(boolean_fold_not (car folded_tail))
						(if (and (expr_head_sql_not? head) (equal? (count folded_tail) 1))
							(if (or (boolean_fold_true_literal? (car folded_tail))
								(boolean_fold_false_literal? (car folded_tail)))
								(boolean_fold_not (car folded_tail))
								(list (quote sql_not) (car folded_tail)))
							(if (and (expr_head_if? head) (equal? (count folded_tail) 3))
								(boolean_fold_if (nth folded_tail 0) (nth folded_tail 1) (nth folded_tail 2))
								(cons (boolean_fold_expr head) folded_tail)))))))
		_ expr)))

(define boolean_fold_maybe_expr (lambda (expr)
	(if (nil? expr) nil (boolean_fold_expr expr))))

(define fold_stage_facts_condition (lambda (graph stage facts)
	(begin
		(define existing (qassoc_get facts (quote condition) nil))
		(if (nil? existing)
			facts
			(qassoc_set facts (quote condition)
				(boolean_fold_typed_expr graph stage existing))))))

/* SQL coerces non-NULL scalar literals at boolean operator boundaries. Keep
this contextual: a string "0" is false inside AND/OR/NOT, but is still a
string when returned by CASE or used as an aggregate value. */
(define two_valued_boolean_operand? (lambda (graph stage expr)
	(or (boolean_fold_true_literal? expr)
		(or (boolean_fold_false_literal? expr)
			(two_valued_boolean_expr? graph stage expr)))))

(define two_valued_boolean_expr? (lambda (graph stage expr)
	/* Numeric 0/1 have truth values inside AND/OR/NOT, but remain numeric
	values in CASE results and aggregate inputs. Only actual boolean literals
	prove that the surrounding expression has a boolean result type. */
	(if (or (literal_true? expr) (literal_false? expr))
		true
		(if (presence_bool_stage_output_expr? expr)
			true
			(match expr
				(cons head tail) (if (or (expr_head_and? head) (expr_head_or? head))
					(reduce tail (lambda (two_valued item)
						(and two_valued (two_valued_boolean_operand? graph stage item)))
						true)
					(if (or (expr_head_not? head) (expr_head_sql_not? head))
						(and (equal? (count tail) 1)
							(two_valued_boolean_operand? graph stage (car tail)))
						(if (expr_head_if? head)
							(and (equal? (count tail) 3)
								(and (two_valued_boolean_expr? graph stage (nth tail 1))
									(two_valued_boolean_expr? graph stage (nth tail 2))))
							(if (or (equal? head (quote coalesceNil)) (equal? head (symbol "coalesceNil")))
								(and (equal? (count tail) 2)
									(and (or (literal_true? (nth tail 1))
										(literal_false? (nth tail 1)))
										(boolean_typed_expr_shaped? graph stage (car tail))))
								false))))
				_ false)))))

/* sql_not preserves SQL NULL only for nullable operands. Once the type walk
proves an operand two-valued, normalize it to the internal `not` form used by
the tautology detector. This lets A OR SQL_NOT A collapse without weakening
three-valued expressions whose NULL behavior remains observable. */
(define boolean_fold_typed_expr (lambda (graph stage expr)
	(match expr
		(cons head tail) (begin
			(define folded_tail (map tail (lambda (item)
				(boolean_fold_typed_expr graph stage item))))
			(define candidate (cons head folded_tail))
			(if (and (expr_head_sql_not? head)
				(and (equal? (count folded_tail) 1)
					(two_valued_boolean_operand? graph stage (car folded_tail))))
				(boolean_fold_not (car folded_tail))
				(if (and (expr_head_if? head)
					(and (equal? (count folded_tail) 3)
						(or (boolean_fold_true_literal? (car folded_tail))
							(boolean_fold_false_literal? (car folded_tail)))))
					(boolean_fold_if (nth folded_tail 0)
						(nth folded_tail 1) (nth folded_tail 2))
					(if (two_valued_boolean_expr? graph stage candidate)
						(boolean_fold_expr candidate)
						candidate))))
		_ expr)))

(define fold_boolean_stage_aggregate (lambda (graph stage ag)
	(match ag
		'(expr reduce_fn neutral)
		(list (boolean_fold_typed_expr graph stage expr) reduce_fn neutral)
		_ ag)))

(define fold_boolean_tautologies_stage (lambda (graph stage)
	(if (group_stage? stage)
		(make_group_stage
			(gs_id stage)
			(gs_input stage)
			(gs_domain stage)
			(gs_keys stage)
			(map (gs_aggregates stage) (lambda (ag)
				(fold_boolean_stage_aggregate graph stage ag)))
			(boolean_fold_maybe_expr (gs_having stage))
			(gs_output stage)
			(gs_order stage)
			(gs_limit stage)
			(gs_offset stage)
			(fold_stage_facts_condition graph stage (gs_facts stage)))
		stage)))

(define stage_output_aggregate_fold_map_for_source (lambda (original_index folded_index src)
	(begin
		(define relation (source_relation src))
		(if (not (stage_output_relation? relation))
			'()
			(begin
				(define stage_id (stage_output_relation_id relation))
				(define original (get_assoc original_index stage_id))
				(define folded (get_assoc folded_index stage_id))
				(if (or (nil? original) (nil? folded))
					'()
					(filter (map (produceN (min (count (gs_aggregates original)) (count (gs_aggregates folded))))
						(lambda (i)
							(begin
								(define original_col (group_stage_aggregate_column
									original (nth (gs_aggregates original) i)))
								(define folded_col (group_stage_aggregate_column
									folded (nth (gs_aggregates folded) i)))
								(if (equal? original_col folded_col)
									'()
									(list (source_alias src) original_col folded_col)))))
						(lambda (entry) (not (empty_list? entry))))))))))

/* Boolean folding can rename an aggregate's output when it has no published
interface yet. Compare stage contracts so already frozen outputs retain their
names while every consumer of a real rename stays synchronized, including
the implicit cardinality aggregate. */
(define stage_output_aggregate_fold_map (lambda (block original_stages folded_stages)
	(begin
		(define original_index (stage_output_stage_index original_stages))
		(define folded_index (stage_output_stage_index folded_stages))
		(define sources (merge (list
			(qb_sources block)
			(merge (map original_stages (lambda (stage)
				(stage_semantic_input_sources (gs_input stage))))))))
		(merge (map sources (lambda (src)
			(stage_output_aggregate_fold_map_for_source original_index folded_index src)))))))

/* Rewriting a dependency column can in turn rename an aggregate which reads
that column. Propagate those positional interface renames through the stage DAG
until both producers and all consumers agree. */
(define propagate_stage_output_aggregate_columns (lambda (block original_stages rewritten_stages)
	(begin
		/* This owner deliberately republishes recipe renames. Keep the entry
		contract across the whole propagation: generic dependency rebinding
		freezes outputs, but cannot prematurely close this rename operation.
		Already published interfaces remain immutable. */
		(define renameable_ids (map (filter original_stages (lambda (stage)
			(and (group_stage? stage)
				(nil? (qassoc_get (gs_facts stage) 'aggregate_output_columns nil))))) gs_id))
		(define propagate (lambda (propagate block original_stages rewritten_stages) (begin
			(define aggregate_col_map (stage_output_aggregate_fold_map
				block original_stages rewritten_stages))
			(if (empty_list? aggregate_col_map)
				(list block rewritten_stages)
				(begin
					(define next_stages (map (rewrite_stage_graph_stages
						aggregate_col_map '() rewritten_stages) (lambda (stage)
							(if (and (group_stage? stage) (contains? renameable_ids (gs_id stage)))
								(group_stage_with_facts stage (qassoc_set (gs_facts stage) 'aggregate_output_columns
									(map (gs_aggregates stage) (lambda (ag)
										(aggregate_col_name_using (gs_input stage) ag)))))
								stage))))
					(define block_with_stages (make_query_block
						(qb_schema block) (qb_sources block) (qb_fields block)
						(qb_where block) (qb_group block) (qb_having block)
						(qb_order block) (qb_limit block) (qb_offset block) (qb_hidden block)
						next_stages (qb_facts block)))
					(define next_block (rewrite_stage_graph_expr
						aggregate_col_map '() block_with_stages))
					(propagate propagate next_block rewritten_stages next_stages))))))
		(propagate propagate block original_stages rewritten_stages))))

(define fold_boolean_tautologies_ir (lambda (ir)
	(begin
		(define root (ir_root ir))
		(if (not (query_block? root))
			ir
			(begin
				(define graph (stage_dependency_graph (qb_stages root)))
				(define folded_stages (map (qb_stages root) (lambda (stage)
					(fold_boolean_tautologies_stage graph stage))))
				(define folded_block (make_query_block
					(qb_schema root) (qb_sources root) (qb_fields root)
					(boolean_fold_maybe_expr (qb_where root))
					(qb_group root)
					(boolean_fold_maybe_expr (qb_having root))
					(qb_order root) (qb_limit root) (qb_offset root) (qb_hidden root)
					folded_stages (qb_facts root)))
				(define propagated (propagate_stage_output_aggregate_columns
					folded_block (qb_stages root) folded_stages))
				(make_ir (ir_kind ir) (nth propagated 0) (nth propagated 1)
					(ir_context_of ir) (ir_return ir)))))))

/* A decorrelated scalar/EXISTS stage is a LEFT-joined relation with at most
one row per complete lookup key. Once no consumer references its output, that
join is row-preserving and cannot affect multiplicity. Multi-row stages are
deliberately retained: dropping one would change COUNT and other aggregates. */
(define unused_single_row_stage_output? (lambda (stage_index referenced_aliases src)
	(begin
		(define relation (source_relation src))
		(if (not (and (source_outer? src) (stage_output_relation? relation)))
			false
			(begin
				(define stage (get_assoc stage_index (stage_output_relation_id relation)))
				(and (not (nil? stage))
					(and (or
						(equal? (qassoc_get (gs_facts stage) (quote null_semantics) nil) (quote scalar))
						(equal? (qassoc_get (gs_facts stage) (quote null_semantics) nil) (quote exists)))
						(and (not (stage_has_residual_outer_refs? stage))
							(and (equal? (count (gs_keys stage))
								(count (qassoc_get (gs_facts stage) (quote lookup-keys) '())))
								(and (equal? (stage_result_max_rows_per_partition stage) 1)
									(not (has_assoc? referenced_aliases (source_alias src)))))))))))))

/* Scalar-source demand follows JOIN dependencies regardless of source-catalog
position. Multirow/native sources and real consumers root the reachability
closure; unused single-row cycles have no root and remain removable. */
(define stage_source_demand_visit (lambda (source_index default_alias pending seen)
	(match (coalesceNil pending '())
		(cons alias rest) (if (has_assoc? seen alias)
			(stage_source_demand_visit source_index default_alias rest seen)
			(begin
				(define src (get_assoc source_index alias nil))
				(define dependencies (if (nil? src) '()
					(extract_assoc (query_expr_alias_set default_alias (source_join_expr src) '())
						(lambda (dependency _present) dependency))))
				(stage_source_demand_visit source_index default_alias
					(merge (list dependencies rest)) (set_assoc seen alias true))))
		_ seen)))

(define prune_unused_stage_output_sources (lambda (sources default_alias stage_index consumers)
	(begin
		(define available (coalesceNil sources '()))
		(define direct (query_exprs_alias_set default_alias consumers))
		/* Every source retained independently of its JOIN dependencies is a
		root. Classify each source once, then follow edges only if some source
		could still be pruned. Outer consumer aliases need no local lookup. */
		(define roots (filter available (lambda (src)
			(not (unused_single_row_stage_output? stage_index direct src)))))
		(if (equal? (count roots) (count available))
			available
			(begin
				(define source_index (reduce available (lambda (index src)
					(set_assoc index (source_alias src) src)) '()))
				(define demanded (stage_source_demand_visit source_index default_alias
					(map roots source_alias) '()))
				(filter available (lambda (src)
					(has_assoc? demanded (source_alias src)))))))))

(define query_block_stage_consumers (lambda (block extra_consumers)
	(merge (list
		(list (qb_fields block) (qb_where block) (qb_group block) (qb_having block)
			(qb_order block) (qb_hidden block))
		(coalesceNil extra_consumers '())))))

(define query_block_with_demand_pruned_stage_sources (lambda (block stage_index extra_consumers)
	(begin
		(define default_alias (qassoc_get (qb_facts block) (quote default_alias)
			(if (empty_list? (qb_sources block)) nil (source_alias (car (qb_sources block))))))
		(make_query_block
			(qb_schema block)
			(prune_unused_stage_output_sources (qb_sources block) default_alias stage_index
				(query_block_stage_consumers block extra_consumers))
			(qb_fields block) (qb_where block) (qb_group block) (qb_having block)
			(qb_order block) (qb_limit block) (qb_offset block) (qb_hidden block)
			(qb_stages block) (qb_facts block)))))

(define stage_with_demand_pruned_sources (lambda (stage stage_index)
	(if (not (and (group_stage? stage) (query_block? (gs_input stage))))
		stage
		(make_group_stage
			(gs_id stage)
			(query_block_with_demand_pruned_stage_sources (gs_input stage) stage_index
				(list (gs_domain stage) (gs_keys stage) (gs_aggregates stage)
					(gs_having stage) (gs_output stage) (gs_order stage)
					(qassoc_get (gs_facts stage) (quote condition) nil)))
			(gs_domain stage) (gs_keys stage) (gs_aggregates stage) (gs_having stage)
			(gs_output stage) (gs_order stage) (gs_limit stage) (gs_offset stage)
			(gs_facts stage)))))

(define reachable_stage_keys_visit (lambda (graph pending seen)
	(match (coalesceNil pending '())
		(cons stage rest) (begin
			(define key (logical_stage_key stage))
			(if (has_assoc? seen key)
				(reachable_stage_keys_visit graph rest seen)
				(reachable_stage_keys_visit graph
					(merge (list (stage_direct_deps graph stage) rest))
					(set_assoc seen key true))))
		_ seen)))

/* Boolean normalization may make complete decorrelated dependency branches
dead. Prune their single-row LEFT sources first, then retain exactly the stage
closure reachable from the root plus non-group stages (windows/unions keep
their existing ownership rules). This is logical demand propagation; it emits
no scan, RecSet, keytable, or other physical artifact. */
(define prune_unreferenced_single_row_stage_outputs_ir (lambda (ir)
	(begin
		(define root (ir_root ir))
		(if (not (query_block? root))
			ir
			(begin
				(define original_stages (qb_stages root))
				(define stage_index (stage_dependency_id_index original_stages))
				(define pruned_stages (map original_stages (lambda (stage)
					(stage_with_demand_pruned_sources stage stage_index))))
				(define pruned_index (stage_dependency_id_index pruned_stages))
				(define pruned_root (query_block_with_demand_pruned_stage_sources
					(make_query_block
						(qb_schema root) (qb_sources root) (qb_fields root) (qb_where root)
						(qb_group root) (qb_having root) (qb_order root) (qb_limit root)
						(qb_offset root) (qb_hidden root) pruned_stages (qb_facts root))
					pruned_index '()))
				/* Do not re-canonicalize or traverse ownership for plans where demand
				pruning made no change. Besides keeping the common path cheap, this leaves
				UNION/window ownership to their dedicated normalizers. */
				(if (equal? pruned_root root)
					ir
					(begin
						/* Removing a dead source can change the canonical role number of the
						remaining aliases. Propagate the resulting aggregate-column rename through
						the stage DAG before physical probe markers are introduced. */
						(define propagated (propagate_stage_output_aggregate_columns
							pruned_root original_stages pruned_stages))
						(define propagated_root (nth propagated 0))
						(define propagated_stages (nth propagated 1))
						(define graph (stage_dependency_graph propagated_stages))
						(define roots (merge (list
							(stage_dependencies_from_output_sources
								(stage_dependency_id_index propagated_stages) (qb_sources propagated_root))
							(if (query_block_invocation_scope? propagated_root)
								(list (query_block_invocation_initializer propagated_root propagated_stages)) '())
							(filter propagated_stages (lambda (stage) (not (group_stage? stage)))))))
						(define reachable (reachable_stage_keys_visit graph roots '()))
						(define kept_stages (filter propagated_stages (lambda (stage)
							(has_assoc? reachable (logical_stage_key stage)))))
						(define kept_root (make_query_block
							(qb_schema propagated_root) (qb_sources propagated_root) (qb_fields propagated_root)
							(qb_where propagated_root) (qb_group propagated_root) (qb_having propagated_root)
							(qb_order propagated_root) (qb_limit propagated_root) (qb_offset propagated_root)
							(qb_hidden propagated_root) kept_stages (qb_facts propagated_root)))
						(make_ir (ir_kind ir) kept_root kept_stages
							(ir_context_of ir) (ir_return ir))))))))))

/* CONTRACT: each logical rewrite owns its complete stage-output interface.
If input/aggregate rewriting changes a column identity, the rewrite publishes
an exact (source alias, old column, new column) map and updates every consumer,
including nested stages, hidden fields, HAVING, order and source conditions.
Derived rebinding, stage merging, boolean folding and demand pruning retain
this obligation. normalize_stage_dependencies consumes their completed output;
it must not guess that any agg_* reference means a stage's sole aggregate.
Aggregate descriptors and source bindings still determine physical cache names.
Dependency normalization has no later repair sweep. Physical cache-column
adapters remain owned by physical lowering. */
(define normalize_stage_dependencies (lambda (ir)
	(begin
		(define root_result (normalize_stage_dependencies_node (ir_root ir)))
		(prune_unreferenced_single_row_stage_outputs_ir
			(fold_boolean_tautologies_ir
				(merge_compatible_stage_output_left_joins_ir (make_ir
					(ir_kind ir)
					(nth root_result 0)
					(if (query_block? (nth root_result 0)) (qb_stages (nth root_result 0)) (nth root_result 1))
					(ir_context_of ir)
					(ir_return ir))))))))

/* Scalar stages are merged after decorrelation. Build their signatures bottom-up
so generated aliases and dependency IDs do not hide equivalent stage graphs. */
(define stage_semantic_expr_aliases (lambda (expr)
	(match expr
		/* Quoted data has no executable source references. */
		((symbol quote) _datum) '()
		((quote quote) _datum) '()
		((symbol get_column) tblvar _ignorecase _col _col_ignorecase) (if (nil? tblvar) '() (list tblvar))
		((quote get_column) tblvar _ignorecase _col _col_ignorecase) (if (nil? tblvar) '() (list tblvar))
		(cons head tail) (merge_unique (cons
			(stage_semantic_expr_aliases head)
			(map tail stage_semantic_expr_aliases)))
		_ '())))

(define stage_semantic_alias_entries (lambda (aliases prefix)
	(map (produceN (count aliases)) (lambda (i)
		(list (nth aliases i) (concat prefix i))))))

(define stage_semantic_input_sources (lambda (input)
	(if (query_block? input)
		(qb_sources input)
		(if (source_is_base_table? input) (list input) '()))))

(define stage_semantic_outer_aliases (lambda (stage)
	(begin
		(define local_aliases (source_aliases (stage_semantic_input_sources (gs_input stage))))
		(define referenced_aliases (merge_unique (list
			(stage_semantic_expr_aliases (gs_input stage))
			(stage_semantic_expr_aliases (gs_domain stage))
			(stage_semantic_expr_aliases (gs_keys stage))
			(stage_semantic_expr_aliases (gs_aggregates stage))
			(stage_semantic_expr_aliases (qassoc_get (gs_facts stage) (quote condition) true)))))
		(filter referenced_aliases (lambda (alias) (not (contains? local_aliases alias)))))))

(define stage_semantic_alias_map (lambda (stage)
	(begin
		(define local_aliases (source_aliases (stage_semantic_input_sources (gs_input stage))))
		(define outer_aliases (stage_semantic_outer_aliases stage))
		(merge (list
			(stage_semantic_alias_entries local_aliases "__stage_local_")
			(stage_semantic_alias_entries outer_aliases "__stage_outer_"))))))

(define stage_semantic_rewrite_expr (lambda (alias_map signatures expr)
	(match expr
		((symbol quote) _datum) expr
		((quote quote) _datum) expr
		((symbol get_column) tblvar ignorecase col col_ignorecase)
		(list (quote get_column)
			(stage_merge_lookup alias_map tblvar tblvar)
			ignorecase col col_ignorecase)
		((quote get_column) tblvar ignorecase col col_ignorecase)
		(list (quote get_column)
			(stage_merge_lookup alias_map tblvar tblvar)
			ignorecase col col_ignorecase)
		((symbol stage-output) stage_id)
		(list (quote stage-output) (coalesceNil (get_assoc signatures stage_id) stage_id))
		((quote stage-output) stage_id)
		(list (quote stage-output) (coalesceNil (get_assoc signatures stage_id) stage_id))
		(cons head tail) (cons (stage_semantic_rewrite_expr alias_map signatures head)
			(map tail (lambda (item) (stage_semantic_rewrite_expr alias_map signatures item))))
		_ expr)))

(define stage_semantic_rewrite_source (lambda (alias_map signatures src)
	(match src
		'(alias schema relation outer join declarations)
		(list
			(stage_merge_lookup alias_map alias alias)
			schema
			(stage_semantic_rewrite_expr alias_map signatures relation)
			outer
			(stage_semantic_rewrite_expr alias_map signatures join) declarations)
		_ src)))

(define stage_semantic_canonical_node (lambda (alias_map signatures node)
	(if (query_block? node)
		(make_query_block
			(qb_schema node)
			(map (qb_sources node) (lambda (src) (stage_semantic_rewrite_source alias_map signatures src)))
			(stage_semantic_rewrite_expr alias_map signatures (qb_fields node))
			(stage_semantic_rewrite_expr alias_map signatures (qb_where node))
			(stage_semantic_rewrite_expr alias_map signatures (qb_group node))
			(stage_semantic_rewrite_expr alias_map signatures (qb_having node))
			(stage_semantic_rewrite_expr alias_map signatures (qb_order node))
			(qb_limit node)
			(qb_offset node)
			(stage_semantic_rewrite_expr alias_map signatures (qb_hidden node))
			'()
			'())
		(if (union_block? node)
			(make_union_block
				(union_mode node)
				(map (union_branches node) (lambda (branch) (stage_semantic_canonical_node alias_map signatures branch)))
				(stage_semantic_rewrite_expr alias_map signatures (union_order node))
				(union_limit node)
				(union_offset node)
				'())
			(stage_semantic_rewrite_source alias_map signatures node)))))

(define stage_semantic_aggregate_shape (lambda (alias_map signatures ag)
	(match ag
		'(((symbol scalar_order_value) _value_expr order_exprs dirs offset_value) reduce neutral)
		(list (quote scalar_order_value)
			(stage_semantic_rewrite_expr alias_map signatures order_exprs)
			dirs offset_value reduce neutral)
		'(((quote scalar_order_value) _value_expr order_exprs dirs offset_value) reduce neutral)
		(list (quote scalar_order_value)
			(stage_semantic_rewrite_expr alias_map signatures order_exprs)
			dirs offset_value reduce neutral)
		'(_value_expr reduce neutral) (list (quote aggregate) reduce neutral)
		'(_value_expr reduce neutral finalize) (list (quote aggregate) reduce neutral finalize)
		_ (stage_semantic_rewrite_expr alias_map signatures ag))))

(define stage_semantic_facts (lambda (alias_map signatures facts)
	(map (list
		(quote purpose)
		(quote presence_only)
		(quote max_needed_per_domain)
		(quote preserve_empty_domain)
		(quote null_semantics)
		(quote partition_by)
		(quote partition_order)
		(quote partition_offset)
		(quote partition_limit)
		(quote result_max_rows_per_partition)
		(quote on_overflow))
		(lambda (key) (list key (stage_semantic_rewrite_expr alias_map signatures (qassoc_get facts key nil)))))))

(define stage_semantic_backbone_signature (lambda (signatures stage)
	(if (not (group_stage? stage))
		(logical_stage_key stage)
		(begin
			(define alias_map (stage_semantic_alias_map stage))
			(define payload (list
				(stage_semantic_canonical_node alias_map signatures (gs_input stage))
				(stage_semantic_rewrite_expr alias_map signatures (gs_domain stage))
				(stage_semantic_rewrite_expr alias_map signatures (gs_keys stage))
				(stage_semantic_rewrite_expr alias_map signatures (qassoc_get (gs_facts stage) (quote condition) true))
				(stage_semantic_rewrite_expr alias_map signatures (gs_having stage))
				(stage_semantic_rewrite_expr alias_map signatures (gs_order stage))
				(gs_limit stage)
				(gs_offset stage)
				(stage_semantic_facts alias_map signatures (gs_facts stage))))
			(concat "stage-backbone:" (stable_structural_hash payload true))))))

(define stage_semantic_signature (lambda (signatures stage)
	(if (not (group_stage? stage))
		(logical_stage_key stage)
		(begin
			(define alias_map (stage_semantic_alias_map stage))
			(define payload (list
				(stage_semantic_canonical_node alias_map signatures (gs_input stage))
				(stage_semantic_rewrite_expr alias_map signatures (gs_domain stage))
				(stage_semantic_rewrite_expr alias_map signatures (gs_keys stage))
				(map (gs_aggregates stage) (lambda (ag) (stage_semantic_aggregate_shape alias_map signatures ag)))
				(stage_semantic_rewrite_expr alias_map signatures (qassoc_get (gs_facts stage) (quote condition) true))
				(stage_semantic_rewrite_expr alias_map signatures (gs_having stage))
				(stage_semantic_rewrite_expr alias_map signatures (gs_output stage))
				(stage_semantic_rewrite_expr alias_map signatures (gs_order stage))
				(gs_limit stage)
				(gs_offset stage)
				(stage_semantic_facts alias_map signatures (gs_facts stage))))
			(concat "stage-semantic:" (stable_structural_hash payload true))))))

(define stage_semantic_signature_index (lambda (stages)
	(reduce (coalesceNil stages '()) (lambda (index stage)
		(set_assoc index (gs_id stage) (stage_semantic_signature index stage)))
		'())))

(define stage_output_left_join_stage_key (lambda (stages signature_index stage)
	(if (or (not (group_stage? stage))
		(not (query_result_reusable_using_stages? stages stage)))
		nil
		(begin
			(define null_semantics (qassoc_get (gs_facts stage) (quote null_semantics) nil))
			(define signature (get_assoc signature_index (gs_id stage)))
			(if (and (equal? (count (gs_aggregates stage)) 1)
				(or (equal? null_semantics (quote scalar)) (equal? null_semantics (quote exists))))
				(if (equal? null_semantics (quote exists))
					/* Correlated EXISTS stages from different parents can have the same
					value signature but live in different domain scopes. Derived rebinding
					records the containing query scope in the stage ID. */
					(concat signature ":scope:" (serialize (list
						(cdr (split (gs_id stage) ":derived:"))
						(qassoc_get (gs_facts stage) (quote btw2025_parent) nil))))
					signature)
				/* Base-table scalar stages with the same normalized domain, keys,
				condition, order, and LEFT edge share one carrier even when correlated.
				The source-join key below still retains the concrete outer alias, so
				different correlation scopes cannot collapse accidentally. */
				(if (source_is_base_table? (gs_input stage))
					(stage_semantic_backbone_signature signature_index stage)
					nil))))))

(define normalize_stage_output_left_join_expr (lambda (alias expr)
	(match expr
		((symbol get_column) tblvar ignorecase col col_ignorecase)
		(list (quote get_column)
			(if (equal? tblvar alias) "__stage_output_join__" tblvar)
			ignorecase
			col
			col_ignorecase)
		((quote get_column) tblvar ignorecase col col_ignorecase)
		(list (quote get_column)
			(if (equal? tblvar alias) "__stage_output_join__" tblvar)
			ignorecase
			col
			col_ignorecase)
		(cons head tail) (cons (normalize_stage_output_left_join_expr alias head)
			(map tail (lambda (item) (normalize_stage_output_left_join_expr alias item))))
		_ expr)))

(define stage_output_left_join_key (lambda (stages signature_index src)
	(begin
		(define relation (source_relation src))
		(if (not (and (source_outer? src) (stage_output_relation? relation)))
			nil
			(begin
				(define stage (stage_by_id stages (stage_output_relation_id relation)))
				(define stage_key (stage_output_left_join_stage_key stages signature_index stage))
				(if (nil? stage_key)
					nil
					(concat "stage-output-left-join:" (stable_structural_hash (list
						stage_key
						(source_schema src)
						(normalize_stage_output_left_join_expr (source_alias src) (source_join_expr src))) true))))))))

(define stage_output_left_join_stage_with_aggregates (lambda (stage ags)
	(begin
		(define merged_ags (dedupe_aggregates_by_col ags))
		/* Combining carriers adds outputs, unlike rebinding their input recipes.
		Retain each published ordinal and declare only the newly added columns. */
		(define facts (if (nil? (qassoc_get (gs_facts stage) 'aggregate_output_columns nil))
			(gs_facts stage)
			(qassoc_set (gs_facts stage) 'aggregate_output_columns
				(map merged_ags (lambda (ag)
					(if (not (nil? (find (gs_aggregates stage)
						(lambda (existing) (expression_equal? existing ag)) nil)))
						(group_stage_aggregate_column stage ag)
						(aggregate_col_name_using (gs_input stage) ag)))))))
		(make_group_stage
			(gs_id stage)
			(gs_input stage)
			(gs_domain stage)
			(gs_keys stage)
			merged_ags
			(gs_having stage)
			(gs_output stage)
			(gs_order stage)
			(gs_limit stage)
			(gs_offset stage)
			facts))))

(define stage_output_left_join_entry_key (lambda (entry) (nth entry 0)))
(define stage_output_left_join_entry_source (lambda (entry) (nth entry 1)))
(define stage_output_left_join_entry_stage (lambda (entry) (nth entry 2)))
(define stage_output_left_join_entry_ids (lambda (entry) (nth entry 3)))
(define stage_output_left_join_entry_aliases (lambda (entry) (nth entry 4)))
(define stage_output_left_join_entry_ags (lambda (entry) (nth entry 5)))

(define stage_output_left_join_entry_for_source (lambda (key src stage)
	(list key src stage (list (gs_id stage)) (list (source_alias src)) (gs_aggregates stage))))

(define stage_output_left_join_aligned_aggregates (lambda (target stage)
	(begin
		(define target_sources (stage_semantic_input_sources (gs_input target)))
		(define source_sources (stage_semantic_input_sources (gs_input stage)))
		(define alias_map (map (produceN (count source_sources)) (lambda (i)
			(list (source_alias (nth source_sources i)) (source_alias (nth target_sources i))))))
		(define id_map (map (produceN (count source_sources)) (lambda (i)
			(list
				(stage_output_relation_id (source_relation (nth source_sources i)))
				(stage_output_relation_id (source_relation (nth target_sources i)))))))
		(rewrite_stage_graph_expr alias_map id_map (gs_aggregates stage)))))

(define stage_output_left_join_entry_add_source (lambda (entry src stage)
	(list
		(stage_output_left_join_entry_key entry)
		(stage_output_left_join_entry_source entry)
		(stage_output_left_join_entry_stage entry)
		(merge_unique (list (stage_output_left_join_entry_ids entry) (list (gs_id stage))))
		(merge_unique (list (stage_output_left_join_entry_aliases entry) (list (source_alias src))))
		(dedupe_aggregates_by_col (merge (list
			(stage_output_left_join_entry_ags entry)
			(stage_output_left_join_aligned_aggregates (stage_output_left_join_entry_stage entry) stage)))))))

(define stage_output_left_join_column_map_for_stage (lambda (target_alias target stage_alias stage)
	(begin
		(define source_ags (gs_aggregates stage))
		(define aligned_ags (stage_output_left_join_aligned_aggregates target stage))
		(map (produceN (count source_ags)) (lambda (i)
			(list
				stage_alias
				(group_stage_aggregate_column stage (nth source_ags i))
				target_alias
				(group_stage_aggregate_column target (nth aligned_ags i))))))))

(define stage_output_left_join_column_maps_for_entry (lambda (stages entry)
	(begin
		(define target (stage_output_left_join_stage_with_aggregates
			(stage_output_left_join_entry_stage entry) (stage_output_left_join_entry_ags entry)))
		(define target_alias (source_alias (stage_output_left_join_entry_source entry)))
		(define ids (stage_output_left_join_entry_ids entry))
		(define aliases (stage_output_left_join_entry_aliases entry))
		(merge (map (produceN (count ids)) (lambda (i)
			(stage_output_left_join_column_map_for_stage
				target_alias target (nth aliases i) (stage_by_id stages (nth ids i)))))))))

(define stage_output_left_join_column_mapping (lambda (mappings alias col)
	(reduce (coalesceNil mappings '()) (lambda (found mapping)
		(if (not (nil? found))
			found
			(match mapping
				'(old_alias old_col new_alias new_col)
				(if (and (equal? alias old_alias) (equal? col old_col))
					(list new_alias new_col)
					nil)
				_ nil)))
		nil)))

(define rewrite_stage_output_left_join_columns (lambda (mappings expr)
	(match expr
		((symbol get_column) tblvar ignorecase col col_ignorecase) (begin
			(define mapped (stage_output_left_join_column_mapping mappings tblvar col))
			(if (nil? mapped)
				expr
				(list (quote get_column) (nth mapped 0) ignorecase (nth mapped 1) col_ignorecase)))
		((quote get_column) tblvar ignorecase col col_ignorecase) (begin
			(define mapped (stage_output_left_join_column_mapping mappings tblvar col))
			(if (nil? mapped)
				expr
				(list (quote get_column) (nth mapped 0) ignorecase (nth mapped 1) col_ignorecase)))
		(cons head tail) (cons (rewrite_stage_output_left_join_columns mappings head)
			(map tail (lambda (item) (rewrite_stage_output_left_join_columns mappings item))))
		_ expr)))

(define rewrite_stage_output_left_join_source_columns (lambda (mappings src)
	(source_with_join_expr src (rewrite_stage_output_left_join_columns mappings (source_join_expr src)))))

(define stage_output_left_join_upsert_entry (lambda (stages signature_index entries src)
	(begin
		(define key (stage_output_left_join_key stages signature_index src))
		(if (nil? key)
			entries
			(begin
				(define stage (stage_by_id stages (stage_output_relation_id (source_relation src))))
				(define matched (reduce entries (lambda (found entry)
					(or found (equal? (stage_output_left_join_entry_key entry) key)))
					false))
				(if matched
					(map entries (lambda (entry)
						(if (equal? (stage_output_left_join_entry_key entry) key)
							(stage_output_left_join_entry_add_source entry src stage)
							entry)))
					(merge entries (list (stage_output_left_join_entry_for_source key src stage)))))))))

(define stage_output_left_join_entries (lambda (stages signature_index sources)
	(begin
		/* Most wide projection blocks contain many distinct scalar stages. Keep a
		key index while collecting them so the no-merge case stays linear; only an
		actual duplicate needs the aggregate-alignment walk over existing entries. */
		(define state (reduce (coalesceNil sources '()) (lambda (state src)
			(begin
				(define entries (nth state 0))
				(define keys (nth state 1))
				(define key (stage_output_left_join_key stages signature_index src))
				(if (nil? key)
					state
					(begin
						(define stage (stage_by_id stages
							(stage_output_relation_id (source_relation src))))
						(if (has_assoc? keys key)
							(list
								(map entries (lambda (entry)
									(if (equal? (stage_output_left_join_entry_key entry) key)
										(stage_output_left_join_entry_add_source entry src stage)
										entry)))
								keys)
							(list
								(append entries (stage_output_left_join_entry_for_source key src stage))
								(set_assoc keys key true)))))))
			(list '() '())))
		(nth state 0))))

(define stage_output_left_join_entries_have_duplicates? (lambda (entries)
	(reduce (coalesceNil entries '()) (lambda (found entry)
		(or found (> (count (stage_output_left_join_entry_ids entry)) 1)))
		false)))

(define stage_output_left_join_id_map_for_entry (lambda (entry)
	(begin
		(define primary (gs_id (stage_output_left_join_entry_stage entry)))
		(map (stage_output_left_join_entry_ids entry) (lambda (id) (list id primary))))))

(define stage_output_left_join_dependency_id_map (lambda (target stage)
	(begin
		(define target_sources (stage_semantic_input_sources (gs_input target)))
		(define source_sources (stage_semantic_input_sources (gs_input stage)))
		(filter (map (produceN (count source_sources)) (lambda (i)
			(begin
				(define source_id (stage_output_relation_id (source_relation (nth source_sources i))))
				(define target_id (stage_output_relation_id (source_relation (nth target_sources i))))
				(if (or (nil? source_id) (nil? target_id)) nil (list source_id target_id)))))
			(lambda (mapping) (not (nil? mapping)))))))

(define stage_output_left_join_dependency_id_maps_for_entry (lambda (stages entry)
	(begin
		(define target (stage_output_left_join_entry_stage entry))
		(merge (map (stage_output_left_join_entry_ids entry) (lambda (id)
			(stage_output_left_join_dependency_id_map target (stage_by_id stages id))))))))

(define stage_output_left_join_alias_map_for_entry (lambda (entry)
	(begin
		(define primary (source_alias (stage_output_left_join_entry_source entry)))
		(map (stage_output_left_join_entry_aliases entry) (lambda (alias) (list alias primary))))))

(define stage_output_left_join_candidate_ids (lambda (entries)
	(merge_unique (map (coalesceNil entries '()) stage_output_left_join_entry_ids))))

(define stage_output_left_join_removed_dependency_ids (lambda (dependency_id_map)
	(filter (map (coalesceNil dependency_id_map '()) (lambda (mapping)
		(match mapping
			'(old_id new_id) (if (equal? old_id new_id) nil old_id)
			_ nil)))
		(lambda (id) (not (nil? id))))))

(define stage_merge_lookup (lambda (mapping key default)
	(if (empty_list? mapping)
		default
		(coalesceNil
			(reduce mapping (lambda (found entry)
				(if (not (nil? found))
					found
					(match entry
						'(k v) (if (equal? k key) v nil)
						_ nil)))
				nil)
			default))))

(define stage_column_merge_lookup (lambda (mapping alias col default)
	(if (empty_list? mapping)
		default
		(coalesceNil
			(reduce mapping (lambda (found entry)
				(if (not (nil? found))
					found
					(match entry
						'(entry_alias (symbol aggregate-column) replacement)
						(if (and (equal? entry_alias alias) (aggregate_column_name? col))
							replacement
							nil)
						'(entry_alias entry_col replacement)
						(if (and (equal? entry_alias alias) (equal? entry_col col))
							replacement
							nil)
						_ nil)))
				nil)
			default))))

(define rewrite_stage_graph_probe_column (lambda (alias_map id_map stage requested_col)
	(begin
		(define ag (scalar_first_probe_aggregate stage requested_col))
		(if (nil? ag)
			requested_col
			(begin
				(define rewritten_stage (rewrite_stage_graph_stage alias_map id_map true stage))
				/* Rebinding operands preserves an already published output contract.
				Resolve the rewritten descriptor through that stage's interface. */
				(group_stage_aggregate_column rewritten_stage
					(rewrite_stage_graph_expr alias_map id_map ag)))))))

/* Source declarations must follow the same alias map as their column reads.
Nested query blocks otherwise retain a removed helper alias after stage merging. */
(define rewrite_stage_graph_expr (lambda (alias_map id_map expr)
	(match expr
		((symbol query-block) schema sources fields condition group having order limit offset hidden stages facts)
		(make_query_block schema
			(merge_unique (list (map sources (lambda (src)
				(rewrite_stage_graph_source alias_map id_map src)))))
			(rewrite_stage_graph_expr alias_map id_map fields)
			(rewrite_stage_graph_expr alias_map id_map condition)
			(rewrite_stage_graph_expr alias_map id_map group)
			(rewrite_stage_graph_expr alias_map id_map having)
			(rewrite_stage_graph_expr alias_map id_map order)
			limit offset
			(rewrite_stage_graph_expr alias_map id_map hidden)
			(rewrite_stage_graph_stages alias_map id_map stages)
			(rewrite_stage_graph_expr alias_map id_map facts))
		((symbol scalar_first_probe) stage requested_col stages)
		(list (quote scalar_first_probe)
			(rewrite_stage_graph_stage alias_map id_map true stage)
			(rewrite_stage_graph_probe_column alias_map id_map stage requested_col)
			(rewrite_stage_graph_stages alias_map id_map stages))
		((quote scalar_first_probe) stage requested_col stages)
		(list (quote scalar_first_probe)
			(rewrite_stage_graph_stage alias_map id_map true stage)
			(rewrite_stage_graph_probe_column alias_map id_map stage requested_col)
			(rewrite_stage_graph_stages alias_map id_map stages))
		((symbol scalar_first_probe) stage requested_col)
		(list (quote scalar_first_probe)
			(rewrite_stage_graph_stage alias_map id_map true stage)
			(rewrite_stage_graph_probe_column alias_map id_map stage requested_col))
		((quote scalar_first_probe) stage requested_col)
		(list (quote scalar_first_probe)
			(rewrite_stage_graph_stage alias_map id_map true stage)
			(rewrite_stage_graph_probe_column alias_map id_map stage requested_col))
		((symbol scalar_aggregate_probe) stage requested_col)
		(list (quote scalar_aggregate_probe)
			(rewrite_stage_graph_stage alias_map id_map true stage)
			(rewrite_stage_graph_probe_column alias_map id_map stage requested_col))
		((quote scalar_aggregate_probe) stage requested_col)
		(list (quote scalar_aggregate_probe)
			(rewrite_stage_graph_stage alias_map id_map true stage)
			(rewrite_stage_graph_probe_column alias_map id_map stage requested_col))
		((symbol get_column) tblvar ignorecase col col_ignorecase)
		(list (quote get_column)
			(stage_merge_lookup alias_map tblvar tblvar)
			ignorecase
			(stage_column_merge_lookup alias_map tblvar col col)
			col_ignorecase)
		((quote get_column) tblvar ignorecase col col_ignorecase)
		(list (quote get_column)
			(stage_merge_lookup alias_map tblvar tblvar)
			ignorecase
			(stage_column_merge_lookup alias_map tblvar col col)
			col_ignorecase)
		((symbol stage-output) stage_id)
		(list (quote stage-output) (stage_merge_lookup id_map stage_id stage_id))
		((quote stage-output) stage_id)
		(list (quote stage-output) (stage_merge_lookup id_map stage_id stage_id))
		(cons head tail) (cons (rewrite_stage_graph_expr alias_map id_map head)
			(map tail (lambda (item) (rewrite_stage_graph_expr alias_map id_map item))))
		_ expr)))

(define rewrite_stage_graph_source (lambda (alias_map id_map src)
	(match src
		'(alias schema relation outer join declarations)
		(list
			(stage_merge_lookup alias_map alias alias)
			schema
			(rewrite_stage_graph_expr alias_map id_map relation)
			outer
			(rewrite_stage_graph_expr alias_map id_map join) declarations)
		_ src)))

(define stage_id_in_list? (lambda (ids stage_id)
	(reduce (coalesceNil ids '()) (lambda (found id)
		(or found (equal? id stage_id)))
		false)))

(define stage_not_in_id_list? (lambda (ids stage)
	(not (and (group_stage? stage) (stage_id_in_list? ids (gs_id stage))))))

(define merge_compatible_stage_output_left_joins_block (lambda (block)
	(if (or (empty_list? (qb_stages block)) (empty_list? (qb_sources block)))
		block
		(begin
			(define stage_lookup (make_lowering_catalog (qb_stages block)))
			(define signature_index (stage_semantic_signature_index (qb_stages block)))
			(define entries (stage_output_left_join_entries stage_lookup signature_index (qb_sources block)))
			(if (not (stage_output_left_join_entries_have_duplicates? entries))
				block
				(begin
					(define dependency_id_map (merge (map entries (lambda (entry)
						(stage_output_left_join_dependency_id_maps_for_entry stage_lookup entry)))))
					(define id_map (merge (list
						(merge (map entries stage_output_left_join_id_map_for_entry))
						dependency_id_map)))
					(define alias_map (merge (map entries stage_output_left_join_alias_map_for_entry)))
					(define column_maps (merge (map entries (lambda (entry)
						(stage_output_left_join_column_maps_for_entry stage_lookup entry)))))
					(define candidate_ids (merge_unique (list
						(stage_output_left_join_candidate_ids entries)
						(stage_output_left_join_removed_dependency_ids dependency_id_map))))
					(define untouched_stages (filter (qb_stages block) (lambda (stage)
						(stage_not_in_id_list? candidate_ids stage))))
					(define combined_stages (map entries (lambda (entry)
						(stage_output_left_join_stage_with_aggregates
							(stage_output_left_join_entry_stage entry)
							(stage_output_left_join_entry_ags entry)))))
					(define merged_stages (map combined_stages (lambda (stage)
						(rewrite_stage_graph_stage alias_map id_map false stage))))
					(define rewritten (make_query_block
						(qb_schema block)
						(merge_unique (list (map (qb_sources block) (lambda (src)
							(rewrite_stage_graph_source alias_map id_map
								(rewrite_stage_output_left_join_source_columns column_maps src))))))
						(rewrite_stage_graph_expr alias_map id_map (rewrite_stage_output_left_join_columns column_maps (qb_fields block)))
						(rewrite_stage_graph_expr alias_map id_map (rewrite_stage_output_left_join_columns column_maps (qb_where block)))
						(rewrite_stage_graph_expr alias_map id_map (rewrite_stage_output_left_join_columns column_maps (qb_group block)))
						(rewrite_stage_graph_expr alias_map id_map (rewrite_stage_output_left_join_columns column_maps (qb_having block)))
						(rewrite_stage_graph_expr alias_map id_map (rewrite_stage_output_left_join_columns column_maps (qb_order block)))
						(qb_limit block)
						(qb_offset block)
						(rewrite_stage_graph_expr alias_map id_map (rewrite_stage_output_left_join_columns column_maps (qb_hidden block)))
						(merge_unique (list
							(map untouched_stages (lambda (stage) (rewrite_stage_graph_stage '() id_map false stage)))
							merged_stages))
						(rewrite_stage_graph_expr alias_map id_map (qb_facts block))))
					/* CONTRACT: merging dependency IDs can rename an aggregate even
					in a surviving, untouched stage. Publish those exact column mappings
					through its consumers before returning the merged block. */
					(nth (propagate_stage_output_aggregate_columns rewritten
						(merge (list untouched_stages combined_stages))
						(qb_stages rewritten)) 0)))))))

(define merge_compatible_stage_output_left_joins_node (lambda (node)
	(if (query_block? node)
		(merge_compatible_stage_output_left_joins_block node)
		(if (union_block? node)
			(make_union_block
				(union_mode node)
				(map (union_branches node) merge_compatible_stage_output_left_joins_node)
				(union_order node)
				(union_limit node)
				(union_offset node)
				(union_facts node))
			node))))

(define merge_compatible_stage_output_left_joins_ir (lambda (ir)
	(begin
		(define root (merge_compatible_stage_output_left_joins_node (ir_root ir)))
		(make_ir
			(ir_kind ir)
			root
			(if (query_block? root) (qb_stages root) (join_reorder_node_stage_catalog root))
			(ir_context_of ir)
			(ir_return ir)))))

(define group_stage_cache_owner_key (lambda (stage)
	(if (group_stage? stage)
		(concat (group_stage_cache_schema stage) "\n" (group_stage_cache_relation stage))
		(concat "stage\n" (logical_stage_key stage)))))

(define group_stage_with_facts (lambda (stage facts)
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
			facts))))

(define group_stage_with_initializer_owner (lambda (stage owner cache)
	(group_stage_with_facts stage
		(qassoc_set
			(qassoc_set (gs_facts stage) (quote group_cache) cache)
			(quote keytable_initializer_owner) owner))))

(define node_contains_nested_stage_input? (lambda (node)
	(if (query_block? node)
		(or (reduce (qb_sources node) (lambda (found source)
			(or found (node_contains_nested_stage_input? (source_relation source)))) false)
			(reduce (qb_stages node) (lambda (found stage)
				(or found (node_contains_nested_stage_input? stage))) false))
		(if (union_block? node)
			(reduce (union_branches node) (lambda (found branch)
				(or found (node_contains_nested_stage_input? branch)))
				false)
			(if (group_stage? node)
				(begin
					(define input (gs_input node))
					(or
						/* Ordinary group inputs promote their stages. A scoped program
						owns its child's catalog; validate that complete child recursively. */
						(and (not (scoped_relational_program_stage? node))
							(query_block? input) (not (empty_list? (qb_stages input))))
						(node_contains_nested_stage_input? input)))
				false)))))

(define require_flat_stage_dependencies (lambda (phase ir)
	(begin
		(if (or (node_contains_nested_stage_input? (ir_root ir))
			(reduce (ir_stages ir) (lambda (found stage)
				(or found (node_contains_nested_stage_input? stage)))
				false))
			(neumann_fail phase "nested stage input survived recursive decorrelation")
			true)
		ir)))

/* ------------------------------------------------------------------------- */
/* Aggregate partition pushdown                                               */

/* COUNT(*) and COUNT(non-null literal) are distributive row counts: either can
become SUM of counts over any partition of the driver. Keep the proof shared
with the physical RecSet cardinality operator so logical and physical choices
accept exactly the same aggregate descriptors. */
(define non_nil_scalar_literal? (lambda (expr)
	(or (string? expr)
		(or (number? expr)
			(or (equal? expr true) (equal? expr false))))))

(define nil_test_of_non_nil_literal? (lambda (expr)
	(match expr
		(cons nil_head (cons value '())) (and
			(or (equal? nil_head (quote nil?)) (equal? nil_head (symbol "nil?")))
			(non_nil_scalar_literal? value))
		_ false)))

(define count_every_input_row_map_expr? (lambda (expr)
	(if (equal? expr 1)
		true
		(match expr
			(cons head tail) (if (expr_head_not? head)
				(and (equal? (count tail) 1) (nil_test_of_non_nil_literal? (car tail)))
				(if (expr_head_if? head)
					(and (equal? (count tail) 3)
						(and (nil_test_of_non_nil_literal? (nth tail 0))
							(and (equal? (nth tail 1) 0) (equal? (nth tail 2) 1))))
					false))
			_ false))))

(define aggregate_counts_every_input_row? (lambda (ag)
	(match ag
		'(map_expr reduce_fn neutral) (and (equal? reduce_fn (quote +))
			(and (equal? neutral 0) (count_every_input_row_map_expr? map_expr)))
		_ false)))

(define aggregate_pushdown_count_expr? (lambda (expr)
	(if (not (aggregate_expr? expr))
		false
		(begin
			(define aggregates (extract_aggregates expr))
			(and (single_source? aggregates)
				(aggregate_counts_every_input_row? (car aggregates)))))))

(define aggregate_pushdown_count_fields? (lambda (fields)
	(and (not (empty_list? fields))
		(reduce (extract_assoc fields (lambda (_title expr) expr)) (lambda (ok expr)
			(and ok (aggregate_pushdown_count_expr? expr))) true))))

(define aggregate_pushdown_stage_sources (lambda (block)
	(filter (qb_sources block) source_is_stage_output?)))

(define aggregate_pushdown_base_sources (lambda (block)
	(filter (qb_sources block) source_is_base_table?)))

(define aggregate_pushdown_stage_source_safe? (lambda (stages src)
	(if (not (source_is_stage_output? src))
		false
		(begin
			(define stage (stage_by_id stages (stage_output_relation_id (source_relation src))))
			(and (group_stage? stage)
				(and (not (stage_has_residual_outer_refs? stage))
					(equal? (count (gs_keys stage))
						(count (qassoc_get (gs_facts stage) (quote lookup-keys) '())))))))))

(define aggregate_pushdown_root_shape? (lambda (block)
	(begin
		(define base_sources (aggregate_pushdown_base_sources block))
		(define stage_sources (aggregate_pushdown_stage_sources block))
		(and (single_source? base_sources)
			(and (equal? (count (qb_sources block)) (+ 1 (count stage_sources)))
				(and (not (source_outer? (car base_sources)))
					(and (or (nil? (source_join_expr (car base_sources)))
						(equal? (source_join_expr (car base_sources)) true))
						(and (aggregate_pushdown_count_fields? (qb_fields block))
							(and (empty_list? (qb_group block))
								(and (nil? (qb_having block))
									(and (empty_list? (qb_order block))
										(and (nil? (qb_limit block))
											(and (nil? (qb_offset block))
												(and (empty_list? (qb_hidden block))
													(reduce stage_sources (lambda (safe src)
														(and safe (aggregate_pushdown_stage_source_safe? (qb_stages block) src)))
														true)))))))))))))))

(define aggregate_pushdown_stage_filter_term? (lambda (stage_aliases term)
	(expr_refs_one_of_aliases? term stage_aliases)))

(define aggregate_pushdown_terms (lambda (block stage_filters)
	(begin
		(define stage_aliases (map (aggregate_pushdown_stage_sources block) source_alias))
		(filter (split_and_terms (qb_where block)) (lambda (term)
			(equal? (aggregate_pushdown_stage_filter_term? stage_aliases term) stage_filters))))))

/* A query-local equality on the aggregate driver is a probe binding, not part
of the reusable aggregate definition. Moving it above the partition makes the
driver column a group key while retaining the original equality as the lookup
predicate. The opposite side must be independent of relation columns and
request-local session state; join equalities and dynamic bindings therefore
remain ordinary residual predicates. */
(define aggregate_pushdown_bound_term_binding (lambda (driver term)
	(match term
		'(op left right) (if (or (equal? op (quote equal?)) (equal? op (quote equal??)))
			(begin
				(define left_col (direct_column_name_for_alias driver left))
				(define right_col (direct_column_name_for_alias driver right))
				(if (and (not (nil? left_col))
					(and (not (expr_contains_column_ref? right))
						(empty_list? (query_expr_session_reads right))))
					(list left_col op right)
					(if (and (not (nil? right_col))
						(and (not (expr_contains_column_ref? left))
							(empty_list? (query_expr_session_reads left))))
						(list right_col op left)
						nil)))
			nil)
		_ nil)))

(define aggregate_pushdown_bound_terms (lambda (driver terms)
	(filter terms (lambda (term)
		(not (nil? (aggregate_pushdown_bound_term_binding driver term)))))))

(define aggregate_pushdown_probe_bindings (lambda (driver terms)
	(map terms (lambda (term)
		(aggregate_pushdown_bound_term_binding driver term)))))

(define aggregate_pushdown_filtered_stage_sources (lambda (block filter_terms)
	(filter (aggregate_pushdown_stage_sources block) (lambda (src)
		(reduce filter_terms (lambda (filtered term)
			(or filtered (expr_refs_alias? nil (source_alias src) term))) false)))))

(define aggregate_pushdown_key_columns (lambda (block driver filter_terms)
	(begin
		/* Every stage source remains above the aggregate partition, even when its
		boolean value is not an explicit WHERE term. Preserve all driver columns
		needed to rebind those source edges after grouping. The additional key
		cardinality is visible to the pushdown cost model below. */
		(define stage_sources (aggregate_pushdown_stage_sources block))
		(merge_unique (list
			(merge (map filter_terms (lambda (term)
				(extract_columns_for_alias driver term))))
			(merge (map stage_sources (lambda (src)
				(extract_columns_for_alias driver (source_join_expr src)))))
			(merge (map stage_sources (lambda (src)
				(extract_columns_for_alias driver
					(stage_by_id (qb_stages block)
						(stage_output_relation_id (source_relation src))))))))))))

(define aggregate_pushdown_keys (lambda (driver columns)
	(map columns (lambda (column)
		(list (quote get_column) (source_alias driver) false column false)))))

(define aggregate_pushdown_key_index (lambda (driver columns expr)
	(begin
		(define column (direct_column_name_for_alias driver expr))
		(if (nil? column)
			nil
			(reduce (produceN (count columns)) (lambda (found i)
				(if (not (nil? found)) found
					(if (equal?? (nth columns i) column) i nil))) nil)))))

(define aggregate_pushdown_rewrite_expr (lambda (driver partition_alias columns expr)
	(match expr
		((symbol get_column) _tblvar _tbl_ignorecase _col _col_ignorecase)
		(begin
			(define index (aggregate_pushdown_key_index driver columns expr))
			(if (nil? index) expr
				(list (quote get_column) partition_alias false (group_key_col_name index) false)))
		((quote get_column) _tblvar _tbl_ignorecase _col _col_ignorecase)
		(aggregate_pushdown_rewrite_expr driver partition_alias columns
			(list (quote get_column) _tblvar _tbl_ignorecase _col _col_ignorecase))
		(cons head tail) (cons
			(aggregate_pushdown_rewrite_expr driver partition_alias columns head)
			(map tail (lambda (item)
				(aggregate_pushdown_rewrite_expr driver partition_alias columns item))))
		_ expr)))

(define aggregate_pushdown_rewrite_source (lambda (driver partition_alias columns src)
	(source_with_join_expr src
		(aggregate_pushdown_rewrite_expr driver partition_alias columns (source_join_expr src)))))

(define aggregate_pushdown_rewrite_stage (lambda (driver partition_alias columns stage)
	(if (not (group_stage? stage))
		stage
		(make_group_stage
			(gs_id stage)
			(aggregate_pushdown_rewrite_expr driver partition_alias columns (gs_input stage))
			(aggregate_pushdown_rewrite_expr driver partition_alias columns (gs_domain stage))
			(aggregate_pushdown_rewrite_expr driver partition_alias columns (gs_keys stage))
			(aggregate_pushdown_rewrite_expr driver partition_alias columns (gs_aggregates stage))
			(aggregate_pushdown_rewrite_expr driver partition_alias columns (gs_having stage))
			(aggregate_pushdown_rewrite_expr driver partition_alias columns (gs_output stage))
			(aggregate_pushdown_rewrite_expr driver partition_alias columns (gs_order stage))
			(gs_limit stage)
			(gs_offset stage)
			(aggregate_pushdown_rewrite_expr driver partition_alias columns (gs_facts stage))))))

(define aggregate_pushdown_rewrite_count_fields (lambda (fields partition_alias input aggregate)
	(match fields
		(cons title (cons _expr rest))
		(cons title (cons
			(list (quote aggregate)
				(list (quote get_column) partition_alias false
					(aggregate_col_name_using input aggregate) false)
				(quote +) 0)
			(aggregate_pushdown_rewrite_count_fields rest partition_alias input aggregate)))
		_ '())))

(define aggregate_pushdown_build_rewrite (lambda (ir block driver movable_terms residual_terms probe_bindings columns driver_rows group_rows)
	(begin
		(define keys (aggregate_pushdown_keys driver columns))
		(define residual (combine_where_terms residual_terms true))
		(define movable (combine_where_terms movable_terms true))
		(define filtered_stage_aliases
			(map (aggregate_pushdown_filtered_stage_sources block movable_terms) source_alias))
		(define partition_id (concat "aggregate-partition:" (stable_structural_hash (list
			(source_schema driver) (source_relation driver) keys residual) true)))
		(define partition_alias (concat "__aggregate_partition_" (fnv_hash partition_id)))
		(define partition_stage (make_group_stage
			partition_id
			driver
			'()
			keys
			(list aggregate_count_descriptor)
			nil '() '() nil nil
			(list
				(list (quote condition) residual)
				(list (quote purpose) (quote aggregate_partition))
				(list (quote domain) '())
				(list (quote lookup-keys) '())
				(list (quote preserve_empty_domain) false)
				(list (quote null_semantics) (quote aggregate))
				(list (quote partition_by) keys)
				(list (quote aggregate_probe_bindings) probe_bindings)
				(list (quote result_max_rows_per_partition) 1))))
		(define rewritten_stages (map (qb_stages block) (lambda (stage)
			(aggregate_pushdown_rewrite_stage driver partition_alias columns stage))))
		(define rewritten_stage_sources (map (aggregate_pushdown_stage_sources block) (lambda (src)
			(aggregate_pushdown_rewrite_source driver partition_alias columns src))))
		(define all_stages (merge (list (list partition_stage) rewritten_stages)))
		(define partition_source (list partition_alias (qb_schema block)
			(make_stage_output_relation partition_id) false nil nil))
		(define outer_block (make_query_block
			(qb_schema block)
			(cons partition_source rewritten_stage_sources)
			(aggregate_pushdown_rewrite_count_fields
				(qb_fields block) partition_alias driver aggregate_count_descriptor)
			(aggregate_pushdown_rewrite_expr driver partition_alias columns movable)
			'() nil '() nil nil '()
			all_stages
			(qassoc_set
				(qassoc_set (qb_facts block) (quote default_alias) partition_alias)
				(quote aggregate_pushdown)
				(list
					(list (quote driver) (list (source_schema driver) (source_relation driver)))
					(list (quote keys) columns)
					(list (quote key_lineage)
						(map (produceN (count keys)) (lambda (i)
							(list (nth keys i)
								(list (quote get_column) partition_alias false
									(group_key_col_name i) false)))))
					(list (quote filtered_stage_aliases) filtered_stage_aliases)
					(list (quote estimated_driver_rows) driver_rows)
					(list (quote estimated_group_rows) group_rows)
					(list (quote estimated_compression)
						(if (and (number? group_rows) (> group_rows 0)) (/ driver_rows group_rows) nil))))))
		(if (expr_refs_alias? (source_alias driver) (source_alias driver)
			(list (qb_sources outer_block) (qb_fields outer_block) (qb_where outer_block) rewritten_stages))
			ir
			(make_ir (ir_kind ir) outer_block all_stages (ir_context_of ir) (ir_return ir))))))

/* Partitioning at most one input row, or a complete non-null unique key,
cannot reduce the number of
stage probes: each surviving row still owns one group. The partition alternative
adds strictly positive startup/build cost to the same probes, independently of
selectivity. Prove that dominance before sampling, and do not install a runtime
sampling guard for a choice that no cardinality change can reverse. */
(define aggregate_pushdown_identity_partition? (lambda (driver columns)
	(begin
		(define rows (planner_source_row_count driver))
		(or (and (number? rows) (<= rows 1))
			(reduce (source_unique_key_sets driver) (lambda (found key)
				(or found (and (not (empty_list? key))
					(reduce key (lambda (complete col)
						(and complete (and (contains? columns col)
							(source_storage_column_guaranteed_nonnull? driver col)))) true)))) false)))))

(define aggregate_pushdown_logical (lambda (ir planning_session tx)
	(begin
		(define block (ir_root ir))
		(if (or (not (equal? (ir_return ir) (quote rows)))
			(or (not (query_block? block))
				(or (qassoc_get (qb_facts block) (quote aggregate_pushdown) false)
					(not (aggregate_pushdown_root_shape? block)))))
			ir
			(begin
				(define driver (car (aggregate_pushdown_base_sources block)))
				(define stage_terms (aggregate_pushdown_terms block true))
				(define base_terms (aggregate_pushdown_terms block false))
				(define bound_terms (aggregate_pushdown_bound_terms driver base_terms))
				(define movable_terms (merge (list stage_terms bound_terms)))
				(define residual_terms (filter base_terms (lambda (term)
					(not (contains? bound_terms term)))))
				(define probe_bindings
					(aggregate_pushdown_probe_bindings driver bound_terms))
				(define columns
					(aggregate_pushdown_key_columns block driver movable_terms))
				(if (or (or (empty_list? movable_terms) (empty_list? columns))
					(aggregate_pushdown_identity_partition? driver columns))
					(begin
						/* Schema changes invalidate the uniqueness proof as well as the plan. */
						(planner_record_table_statistics_guards (list driver) planning_session tx)
						ir)
					(begin
						(define residual (combine_where_terms residual_terms true))
						(define probes (aggregate_pushdown_probe_inputs (ir_stages ir) block movable_terms))
						(define driver_rows (planner_aggregate_pushdown_driver_rows
							driver residual tx planning_session))
						(define keys (aggregate_pushdown_keys driver columns))
						(define group_rows (planner_aggregate_pushdown_group_estimate driver keys driver_rows))
						(define chosen (aggregate_pushdown_cost_preferred?
							driver_rows group_rows probes))
						(define driver_rows_expr (planner_guard_runtime_binding
							(aggregate_pushdown_runtime_driver_rows_expr driver residual)
							planning_session nil))
						(define group_rows_expr (planner_guard_runtime_binding
							(list (quote planner_aggregate_pushdown_group_estimate)
								(planner_quoted_value driver)
								(planner_quoted_value keys)
								driver_rows_expr)
							planning_session nil))
						(if (planner_guarded_choice chosen
							(list (quote aggregate_pushdown_cost_preferred?)
								driver_rows_expr group_rows_expr (planner_quoted_value probes))
							planning_session "cost")
							(aggregate_pushdown_build_rewrite ir block driver movable_terms residual_terms
								probe_bindings columns driver_rows group_rows)
							ir))))))))

(define join_reorder_node_stage_catalog (lambda (node)
	(if (query_block? node)
		(qb_stages node)
		(if (union_block? node)
			(unique_stages_by_id
				(merge (map (union_branches node) join_reorder_node_stage_catalog)))
			'()))))

(define join_reorder (lambda (ir planning_session tx)
	(begin
		/* A flattened decorrelation catalog grows with every independent scalar or
		UNION branch. Repeated linear stage_by_id scans made reordering those
		branches quadratic even though every individual join graph is small. Keep
		the logical list in the IR, but use the compile-local indexed view for all
		reorder lookups. */
		(define stages (ir_stages ir))
		(define stage_catalog (if (<= (count stages) 4)
			stages
			(make_indexed_lowering_catalog stages nil)))
		(define reordered_root
			(join_reorder_node_using stage_catalog (ir_root ir) planning_session tx))
		(make_ir
			(ir_kind ir)
			reordered_root
			(join_reorder_node_stage_catalog reordered_root)
			(ir_context_of ir)
			(ir_return ir)))))

/* ------------------------------------------------------------------------- */

/* A nullable-side WHERE predicate rejects the synthetic row only when it is
provably UNKNOWN there. Keep this proof in logical optimization; physical
semijoin carriers consume the fact without moving predicates across a barrier.
The whitelist is deliberately conservative (COALESCE/IS NULL are not strict). */
(define join_null_propagating? (lambda (src expr)
	(match expr
		((symbol get_column) alias _ci col _cci)
		(source_alias_matches? src (source_alias src) alias false)
		(cons head tail)
		(if (equal? (string head) "sql_in")
			(join_null_propagating? src (cadr tail))
			(and (contains? '("equal??" "sql_not") (string head))
				(reduce tail (lambda (found item)
					(or found (join_null_propagating? src item))) false)))
		_ false)))

/* Presence may reject with FALSE. Keep this distinct from strict NULL
propagation because NOT reverses FALSE. */
(define join_null_rejecting? (lambda (src expr)
	(match expr
		((symbol >) ((symbol coalesceNil) value 0) 0)
		(join_null_propagating? src value)
		((symbol membership_truth) _probe alias _count_col)
		(equal? alias (source_alias src))
		_ (join_null_propagating? src expr))))

(define expose_null_rejected_join_edges (lambda (block promote_composite)
	(begin
		(define rejected (map (filter (qb_sources block) (lambda (src)
			(and (source_outer? src)
				(reduce (split_and_terms (coalesceNil (qb_where block) true))
					(lambda (found term) (or found (join_null_rejecting? src term))) false)))) source_alias))
		(if (empty_list? rejected) block (begin
			/* Only expose a new join edge here. Local filters already have costed
			semijoin carriers; changing their join kind can lose aggregate reuse.
			An equality to another local relation supplies an indexed lookup edge. */
			(define alias_index (join_hypergraph_alias_index (source_aliases (qb_sources block))))
			(define join_terms (filter (split_and_terms (coalesceNil (qb_where block) true)) (lambda (term)
				(match term
					((symbol equal??) _left _right)
					(> (count (join_hypergraph_expr_aliases_using nil alias_index term)) 1)
					_ false))))
			(define promoted (map (filter (qb_sources block) (lambda (src)
				(and (contains? rejected (source_alias src))
					(or (reduce join_terms (lambda (found term)
						(or found (join_null_propagating? src term))) false)
						(and promote_composite (stage_output_relation? (source_relation src))
							/* A composite presence edge connecting multiple outer relations
							can replace their Cartesian enumeration with existing tuples. */
							(> (count (join_hypergraph_expr_aliases_using nil alias_index
								(coalesceNil (source_join_expr src) true))) 2)))))) source_alias))
			/* WHERE discards every synthetic NULL row of these sources. Their
			joins are therefore inner joins before join search; keeping an outer
			barrier would force a base-table cross product with scalar helpers.
			Retain ON and WHERE unchanged, including scalar cardinality checks. */
			(query_block_with_reorder_facts
				(make_query_block
					(qb_schema block)
					(map (qb_sources block) (lambda (src)
						(if (contains? promoted (source_alias src))
							(list (source_alias src) (source_schema src) (source_relation src) false (source_join_expr src) (source_declarations src))
							src)))
					(qb_fields block) (qb_where block) (qb_group block) (qb_having block)
					(qb_order block) (qb_limit block) (qb_offset block) (qb_hidden block)
					(qb_stages block) (qb_facts block))
				(list (list (quote null_rejected_aliases) rejected))))))))
(define contribution_stage_sources (lambda (stage)
	(if (query_block? (gs_input stage)) (qb_sources (gs_input stage)) (list (gs_input stage)))))

(define contribution_stage_exprs (lambda (stage)
	(merge (list
		(gs_domain stage) (gs_keys stage)
		(merge (map (range_stage_domains stage) (lambda (domain)
			(merge (list (list (range_domain_inner domain))
				(if (range_domain_unbounded_from? domain) '() (list (range_domain_from domain)))
				(if (range_domain_unbounded_to? domain) '() (list (range_domain_to domain))))))))
		(list (qassoc_get (gs_facts stage) (quote condition) true))
		(merge (map (gs_aggregates stage) (lambda (ag)
			(begin (define parts (scalar_first_probe_parts ag))
				(cons (car parts) (cadr parts))))))
		(if (query_block? (gs_input stage))
			(cons (qb_where (gs_input stage)) (map (qb_sources (gs_input stage)) source_join_expr)) '())))))

(define contribution_outer_inputs (lambda (expr local_aliases)
	(begin
		(define session_read (query_session_read_expr expr))
		(if (not (nil? session_read)) (list session_read)
			(match expr
				((symbol get_column) alias _ci _column _cci)
				(if (contains? local_aliases alias) '() (list expr))
				(cons _head tail) (merge_unique (map tail (lambda (item) (contribution_outer_inputs item local_aliases))))
				_ '())))))

/* A contribution-domain proof is logical: it describes keys whose value can
change when one ordered input moves. No physical cache or row identity occurs
here. The first supported family is a unique entity with scalar dependencies,
unique ordered selections, and comparisons against selected scalar values.
Proof fields: driver source, logical identity column, moving input, affected-key
covers, fixed inputs, source dependencies, and ordered-selection descriptors. */
(define contribution_expr_contains? (lambda (needle expr)
	(or (expression_equal? needle expr)
		(match expr (cons head tail)
			(or (contribution_expr_contains? needle head)
				(reduce tail (lambda (found item)
					(or found (contribution_expr_contains? needle item))) false))
			_ false))))

(define contribution_base_source (lambda (stage)
	(begin
		(define sources (contribution_stage_sources stage))
		(define bases (filter sources source_is_base_table?))
		(if (and (single_source? bases)
			(reduce sources (lambda (ok source)
				(and ok (or (source_is_base_table? source) (source_is_stage_output? source)))) true))
			(car bases) nil))))

(define contribution_ordered_selection (lambda (stage driver key)
	(begin
		(define target (contribution_base_source stage))
		(define boundary (match (range_stage_raw_condition stage)
			((symbol <=) column bound) (list column bound)
			_ nil))
		(define pairs (if (equal? (count (range_stage_point_keys stage)) (count (range_stage_point_domain stage)))
			(range_recmap_point_pairs stage) '()))
		(if (or (nil? target) (or (nil? boundary) (not (single_source? pairs)))) nil
			(begin
				(define parent (direct_column_name_for_alias target (car (car pairs))))
				(define coordinate (direct_column_name_for_alias target (car boundary)))
				(if (and (not (nil? parent)) (not (nil? coordinate))
					(equal? key (direct_column_name_for_alias driver (cadr (car pairs))))
					(equal? (qassoc_get (gs_facts stage) (quote partition_limit) nil) 1)
					(planner_columns_unique? target (list parent coordinate))
					(reduce (gs_aggregates stage) (lambda (ok ag)
						(and ok (match (car ag)
							((symbol scalar_order_value) _value order dirs offset)
							(and (equal? offset 0) (equal? dirs (list >))
								(equal? order (list (car boundary))))
							_ false))) true))
					(list target parent coordinate (cadr boundary)) nil))))))

/* A fixed first/last property has no moving selection bound, but comparing
its result with a coordinate still crosses values in its source column. */
(define contribution_fixed_property_selection (lambda (stage driver key)
	(begin
		(define target (contribution_base_source stage))
		(define pairs (if (equal? (count (range_stage_point_keys stage)) (count (range_stage_point_domain stage)))
			(range_recmap_point_pairs stage) '()))
		(define order (qassoc_get (gs_facts stage) (quote partition_order) '()))
		(if (or (nil? target) (not (single_source? pairs)) (not (single_source? order))
			(not (equal? (qassoc_get (gs_facts stage) (quote partition_limit) nil) 1))) nil
			(begin
				(define parent (direct_column_name_for_alias target (car (car pairs))))
				(define coordinate (direct_column_name_for_alias target (car (car order))))
				(if (and (not (nil? parent)) (not (nil? coordinate))
					(equal? key (direct_column_name_for_alias driver (cadr (car pairs))))
					(planner_columns_unique? target (list parent coordinate))
					(reduce (gs_aggregates stage) (lambda (ok ag)
						(and ok (match (car ag)
							((symbol scalar_order_value) _value keys dirs offset)
							(and (equal? offset 0) (equal? keys (list (car (car order))))
								(or (equal? dirs (list <)) (equal? dirs (list >)))) _ false))) true))
					(list target parent coordinate nil) nil))))))

(define contribution_selection (lambda (stage driver key)
	(coalesceNil (contribution_ordered_selection stage driver key)
		(contribution_fixed_property_selection stage driver key))))

(define contribution_unwrap_null_default (lambda (expr)
	(match expr
		((symbol coalesceNil) value nil) (contribution_unwrap_null_default value)
		_ expr)))

(define contribution_selected_value (lambda (catalog block driver key expr)
	(match (contribution_unwrap_null_default expr)
		((symbol get_column) alias ignorecase column _ci)
		(begin
			(define source (source_for_alias (qb_sources block) nil alias ignorecase))
			(define stage (if (or (nil? source) (not (stage_output_relation? (source_relation source)))) nil
				(stage_for_output_relation catalog (source_relation source))))
			(define selection (if (nil? stage) nil (contribution_selection stage driver key)))
			(define ag (if (nil? stage) nil (scalar_first_probe_aggregate stage column)))
			(if (or (nil? selection) (nil? ag)) nil
				(match (car ag)
					((symbol scalar_order_value) value order dirs offset)
					(begin
						(define col (direct_column_name_for_alias (car selection) value))
						(if (and (not (nil? col)) (equal? offset 0)
							(equal? order (list (list (quote get_column) (source_alias (car selection)) false (nth selection 2) false)))
							(or (equal? dirs (list >)) (equal? dirs (list <))))
							(list selection col) nil))
					_ nil)))
		_ nil)))

/* Outside crossed selection coordinates, every selected payload stays fixed.
A clamp by a fixed (possibly row-dependent) payload can only cross ordered
source values between the old and new axis. Changes to that payload itself
are covered by the dependency selections. Other axis arithmetic is unproved. */
(define contribution_bound_covered? (lambda (axis expr)
	(or (not (contribution_expr_contains? axis expr)) (equal? axis expr)
		(match expr
			(cons op args)
			(and (or (equal? op min) (equal? op max) (equal? op (quote min)) (equal? op (quote max)))
				(reduce args (lambda (ok arg) (and ok (contribution_bound_covered? axis arg))) true))
			_ false))))

/* For lo < hi, value <= axis and value > axis change only on (lo, hi].
Strict less and inclusive greater change on [lo, hi). Reversing the
operands exchanges the endpoints. Equality needs both endpoints. */
(define contribution_crossing (lambda (op axis_first)
	(begin
		(define comparison (string op))
		(if (contains? '("<=" ">") comparison) (if axis_first 'open_high 'open_low)
			(contains? '("<" ">=") comparison) (if axis_first 'open_low 'open_high)
			'closed))))

/* Boolean composition preserves a conservative union of possible changes.
For a selected property compared with the axis, crossing a property value can
change membership even when its selected history row does not change. */
(define contribution_predicate_cover (lambda (catalog block driver key axis expr)
	(if (not (contribution_expr_contains? axis expr)) '()
		(match expr
			(cons op terms) (if (or (equal? op (quote and)) (equal? op (quote or)) (equal? op (quote not)))
				(begin
					(define covers (map terms (lambda (term)
						(contribution_predicate_cover catalog block driver key axis term))))
					(if (reduce covers (lambda (bad cover) (or bad (nil? cover))) false) nil
						(merge covers)))
				(if (and (contains? '("<" "<=" ">" ">=" "equal?" "equal??") (string op))
					(equal? (count terms) 2)
					(or (equal? axis (car terms)) (equal? axis (cadr terms))))
					(begin
						(define left (if (equal? axis (car terms)) (cadr terms) (car terms)))
						(define value (match left
							((symbol coalesceNil) value fallback) (if (equal? fallback axis) value nil)
							_ left))
						(define selected (contribution_selected_value catalog block driver key value))
						(if (or (nil? selected) (not (contribution_bound_covered? axis (nth (car selected) 3)))) nil
							(list (list (car (car selected)) (cadr (car selected)) (cadr selected)
								(contribution_crossing op (equal? axis (car terms)))))))
					nil))
			_ nil))))

/* A parameter expression is itself a dimension. Its input spelling need
not survive as a fixed partition when all uses occur beneath that expression. */
(define contribution_without_axis (lambda (axis expr)
	(if (expression_equal? axis expr) nil
		(match expr (cons head tail) (cons (contribution_without_axis axis head)
			(map tail (lambda (item) (contribution_without_axis axis item)))) _ expr))))

(define contribution_axis_alias (lambda (axis)
	(begin
		(define aliases (merge_unique (list (map (filter (contribution_outer_inputs axis '())
			(lambda (input) (match input ((symbol get_column) _ _ _ _) true _ false))) cadr))))
		(if (single_source? aliases) (car aliases) nil))))

(define contribution_value_cover (lambda (catalog block driver key axis expr)
	(if (not (contribution_expr_contains? axis expr)) '()
		(match expr
			((symbol if) predicate yes no)
			(begin
				(define covers (list (contribution_predicate_cover catalog block driver key axis predicate)
					(contribution_value_cover catalog block driver key axis yes)
					(contribution_value_cover catalog block driver key axis no)))
				(if (reduce covers (lambda (bad cover) (or bad (nil? cover))) false) nil (merge covers)))
			_ nil))))

/* EXISTS can change only when a qualifying child crosses one of its moving
bounds. Keep every residual predicate; the projected parent keys are a cover. */
(define contribution_row_predicate_cover (lambda (source parent axis expr)
	(if (not (contribution_expr_contains? axis expr)) '()
		(match expr
			(cons op terms)
			(if (or (equal? op (quote and)) (equal? op (quote or)) (equal? op (quote not)))
				(begin
					(define covers (map terms (lambda (term) (contribution_row_predicate_cover source parent axis term))))
					(if (reduce covers (lambda (bad item) (or bad (nil? item))) false) nil (merge covers)))
				(if (and (contains? '("<" "<=" ">" ">=" "equal?" "equal??") (string op))
					(equal? (count terms) 2) (or (equal? axis (car terms)) (equal? axis (cadr terms))))
					(begin
						(define column (direct_column_name_for_alias source
							(if (equal? axis (car terms)) (cadr terms) (car terms))))
						(if (nil? column) nil (list (list source parent column
							(contribution_crossing op (equal? axis (car terms))))))) nil))
			_ nil))))

(define contribution_presence_cover (lambda (stage driver key axis)
	(begin
		(define target (contribution_base_source stage))
		(define pairs (if (equal? (count (range_stage_point_keys stage)) (count (range_stage_point_domain stage)))
			(range_recmap_point_pairs stage) '()))
		(if (or (not (presence_probe_stage? stage)) (nil? target) (not (single_source? pairs))) nil
			(begin
				(define parent (direct_column_name_for_alias target (car (car pairs))))
				(define input (gs_input stage))
				(if (or (nil? parent) (not (equal? key (direct_column_name_for_alias driver (cadr (car pairs)))))) nil
					(contribution_row_predicate_cover target parent axis
						(combine_where_terms (cons (range_stage_raw_condition stage)
							(if (query_block? input) (map (qb_sources input) source_join_expr) '())) true))))))))

/* Unordered LIMIT 1 is allowed to select any matching row. Reusing that
choice within an unchanged source view preserves its scalar multiplicity.
Ordered selections need the unique ordered-key proof above; presence and
constant projections cannot become ambiguous through duplicate membership. */
(define contribution_fixed_selection_safe? (lambda (stage)
	(or (presence_probe_stage? stage)
		(and (scalar_value_stage? stage) (equal? (qassoc_get (gs_facts stage) (quote partition_limit) nil) 1)
			(equal? (qassoc_get (gs_facts stage) (quote partition_offset) 0) 0)
			(empty_list? (qassoc_get (gs_facts stage) (quote partition_order) '()))))))

/* A caller label is not a grouping expression on inner rows. Certify all
three published coordinates before using that fact in contribution proofs:
inner key, caller domain and live lookup must denote one external column. */
(define contribution_caller_label_indices (lambda (stage) (begin
	(define keys (gs_keys stage))
	(define domain (gs_domain stage))
	(define values (qassoc_get (gs_facts stage) 'lookup-keys '()))
	(define sources (contribution_stage_sources stage))
	(if (or (not (equal? (count keys) (count domain)))
		(not (equal? (count keys) (count values)))) '()
		(filter (produceN (count keys)) (lambda (i) (begin
			(define key (nth keys i))
			(define external_column (match key
				((symbol get_column) alias alias_ci _column _column_ci)
				(and (not (nil? alias)) (nil? (source_for_alias sources nil alias alias_ci)))
				_ false))
			(and external_column (correlation_binding_identity? key (nth domain i))
				(correlation_binding_identity? key (nth values i))))))))))

(define contribution_stage_selection_keys (lambda (stage) (begin
	(define labels (contribution_caller_label_indices stage))
	(map (filter (produceN (count (gs_keys stage))) (lambda (i) (not (has? labels i))))
		(lambda (i) (nth (gs_keys stage) i))))))

/* A scalar or presence producer labels each preserved caller partition with its complete
binding, including NULL. An exact generated join on a self-binding is not a
selection predicate on the producer's rows. Keep the executable join intact;
only its contribution proof can omit that already established label. */
(define contribution_binding_predicate (lambda (catalog source condition) (begin
	(define producer (if (source_is_stage_output? source)
		(stage_for_output_relation catalog (source_relation source)) nil))
	(if (or (nil? producer)
		(not (or (scalar_value_stage? producer) (presence_probe_stage? producer)))
		(not (expression_equal? (qassoc_get (gs_facts producer) 'preserve_empty_domain false) true))) condition
		(begin
			(define values (qassoc_get (gs_facts producer) 'lookup-keys '()))
			(define names (group_key_cols (gs_keys producer)))
			(define labels (contribution_caller_label_indices producer))
			(define identities (map labels (lambda (i)
				(make_stage_binding_join_condition (source_alias source) (list (nth names i))
					(list (nth (gs_keys producer) i)) (list (nth values i))))))
			/* Strict presence joins also reject NULL. Only a mandatory
			producer comparison can prove that rejection redundant. */
			(define identities (if (scalar_value_stage? producer) identities (begin
				(define terms (split_and_terms (range_stage_raw_condition producer)))
				(define strict (filter labels (lambda (i)
					(reduce terms (lambda (found term) (or found (match term
						'(op left right) (and (contains? '("<" "<=" ">" ">=" "equal??") (string op))
							(or (expression_equal? left (nth values i)) (expression_equal? right (nth values i))))
						_ false))) false))))
				(merge (list identities (map strict (lambda (i)
					(make_exists_stage_join_condition (source_alias source)
						(list (nth names i)) (list (nth values i)) false))))))))
			(if (empty_list? identities) condition
				(combine_where_terms (filter (split_and_terms condition) (lambda (term)
					(not (reduce identities (lambda (found identity)
						(or found (expression_equal? identity term))) false)))) true)))))))

(define contribution_source_join_predicate (lambda (catalog source)
	(if (source_outer? source)
		(contribution_binding_predicate catalog source (source_join_expr source))
		(source_join_expr source))))

/* Reordering may promote a null-rejected helper and move its ON terms
into WHERE. Only inspect those helpers, retaining all other predicates. */
(define contribution_dependency_predicate (lambda (catalog stage) (begin
	(define input (gs_input stage))
	(define raw (range_stage_raw_condition stage))
	(if (not (query_block? input)) raw (begin
		(define promoted (qassoc_get (qb_facts input) 'null_rejected_aliases '()))
		(reduce (qb_sources input) (lambda (condition source)
			(if (and (not (source_outer? source)) (contains? promoted (source_alias source)))
				(contribution_binding_predicate catalog source condition) condition)) raw))))))

(define contribution_domain_proof (lambda (catalog graph stage)
	(begin
		(define block (gs_input stage))
		(if (not (query_block? block)) nil
			(begin
				(define bases (filter (qb_sources block) source_is_base_table?))
				(define dependencies (filter (stage_dependency_closure_using_graph graph stage)
					(lambda (dependency) (not (equal? (gs_id dependency) (gs_id stage))))))
				(if (or (not (single_source? bases))
					(not (reduce dependencies (lambda (ok item) (and ok (group_stage? item))) true))) nil
					(begin
						(define driver (car bases))
						(define keys (source_primary_key_columns driver))
						(if (not (single_source? keys)) nil
							(begin
								(define key (car keys))
								(define selections (map dependencies (lambda (dependency)
									(if (group_stage? dependency)
										(contribution_selection dependency driver key) nil))))
								(define aliases (merge_unique (map (cons stage dependencies) (lambda (item)
									(map (contribution_stage_sources item) source_alias)))))
								(define axes (merge_unique (list (map (filter selections (lambda (selection)
									(and (not (nil? selection))
										(not (nil? (contribution_axis_alias (nth selection 3))))
										(expression_equal? (contribution_outer_inputs (nth selection 3) '())
											(contribution_outer_inputs (nth selection 3) aliases)))))
									(lambda (selection) (nth selection 3))))))
								/* Prefer a common inner coordinate over its clamp expressions. */
								(define axes (filter axes (lambda (candidate)
									(not (reduce axes (lambda (nested other)
										(or nested (and (not (expression_equal? candidate other))
											(contribution_expr_contains? other candidate)))) false)))))
								(if (empty_list? axes) nil
									(begin
										(define axis (car axes))
										(define presence_covers (map dependencies (lambda (dependency)
											(contribution_presence_cover dependency driver key axis))))
										(define covers (cons (contribution_predicate_cover catalog block driver key axis (qb_where block))
											(map (gs_aggregates stage) (lambda (ag)
												(contribution_value_cover catalog block driver key axis (car ag))))))
										(define cover (if (reduce covers (lambda (bad cover) (or bad (nil? cover))) false) nil (merge covers)))
										(define expressions (merge (map (cons stage dependencies) contribution_stage_exprs)))
										(define aliases (merge_unique (map (cons stage dependencies) (lambda (item)
											(map (contribution_stage_sources item) source_alias)))))
										(define fixed_inputs (filter (merge_unique (map expressions (lambda (expr)
											(contribution_outer_inputs (contribution_without_axis axis expr) aliases))))
											(lambda (expr) (not (expression_equal? expr axis)))))
										/* A range interface can retain an additional nested snapshot axis.
										Without such an interface the axis must already occur in the
										outer domain; otherwise constant-group lowering can erase it. */
										(define safe (and (not (nil? cover))
											(or (contribution_expr_contains? axis (list (gs_domain stage) (range_stage_domains stage)))
												(not (empty_list? (range_stage_domains stage))))
											(reduce expressions (lambda (ok expr) (and ok (contribution_pure_expr? expr))) true)
											(empty_list? (qb_group block)) (nil? (qb_limit block)) (nil? (qb_offset block))
											(not (contribution_expr_contains? axis (list (contribution_stage_selection_keys stage)
												(qassoc_get (gs_facts stage) (quote condition) true)
												(map (qb_sources block) (lambda (source)
													(contribution_source_join_predicate catalog source))))))
											(reduce (zip dependencies selections) (lambda (ok pair)
												(begin
													(define dependency (car pair))
													(define selection (cadr pair))
													(define input (gs_input dependency))
													(and ok (or (scalar_value_stage? dependency) (presence_probe_stage? dependency))
														/* Equality lookup inputs need their own change proof. Generated
														identity keys are removed by range_recmap_point_pairs. */
														(not (contribution_expr_contains? axis (map (range_recmap_point_pairs dependency) cadr)))
														(not (contribution_expr_contains? axis (gs_aggregates dependency)))
														(if (not (nil? selection))
															(and (contribution_bound_covered? axis (nth selection 3))
																(or (not (nil? (nth selection 3)))
																	(not (contribution_expr_contains? axis (range_stage_raw_condition dependency))))
																(not (contribution_expr_contains? axis
																	(if (query_block? input) (map (qb_sources input) (lambda (source) (contribution_source_join_predicate catalog source))) '()))))
															(or (not (nil? (contribution_presence_cover dependency driver key axis)))
																(and (contribution_fixed_selection_safe? dependency)
																	(not (contribution_expr_contains? axis
																		(list (contribution_dependency_predicate catalog dependency)
																			(if (query_block? input) (map (qb_sources input) (lambda (source) (contribution_source_join_predicate catalog source))) '())))))))))) true)))
										(if (not safe) nil
											(list driver key axis (merge_unique (list cover (merge (filter presence_covers (lambda (item) (not (nil? item)))))
												(map (filter selections (lambda (selection)
													(and (not (nil? selection)) (contribution_expr_contains? axis (nth selection 3)))))
													(lambda (selection) (list (car selection) (cadr selection) (nth selection 2)
														/* Only the exact ordered column <= axis proof
														excludes the low endpoint. Keep clamps conservative. */
														(if (expression_equal? axis (nth selection 3)) 'open_low 'closed)))))) fixed_inputs
												(merge_unique (map (cons stage dependencies) (lambda (item)
													(filter (contribution_stage_sources item) source_is_base_table?))))
												(map (zip dependencies selections) (lambda (pair) (list (gs_id (car pair)) (cadr pair))))))))))))))

)))
/* A scalar property fixed by an entity key may restrict that entity's scan.
The predicate remains a residual: its key projection is a candidate cover,
not permission to change the surrounding nullable join or row multiplicity. */
(define invariant_property_cover_for_output (lambda (catalog graph block driver key output)
	(begin
		(define property (stage_for_output_relation catalog (source_relation output)))
		(define terms (filter (split_and_terms (qb_where block)) (lambda (term)
			(match term '(op left right)
				(and (contains? '("<" "<=" ">" ">=") (string op))
					(not (nil? (direct_column_name_for_alias output left)))
					(contribution_pure_expr? right)
					(equal? (contribution_outer_inputs right '())
						(contribution_outer_inputs right (map (qb_sources block) source_alias))))
				_ false))))
		(define column (if (empty_list? terms) nil (direct_column_name_for_alias output (cadr (car terms)))))
		(define terms (filter terms (lambda (term) (equal? column (direct_column_name_for_alias output (cadr term))))))
		(if (or (empty_list? terms) (not (scalar_value_stage? property))
			(not (equal? (qassoc_get (gs_facts property) (quote partition_limit) nil) 1))
			(not (equal? (count (gs_keys property)) 1))
			(not (equal? (gs_domain property) (list (list (quote get_column)
				(source_alias driver) false key false))))) nil
			(begin
				(define dependencies (stage_dependency_closure_using_graph graph property))
				(if (not (reduce dependencies (lambda (ok item)
					(and ok (or (scalar_value_stage? item) (presence_probe_stage? item)))) true)) nil
					(begin
						(define aliases (cons (source_alias driver) (merge_unique (map dependencies
							(lambda (item) (map (contribution_stage_sources item) source_alias))))))
						(define expressions (merge (map dependencies contribution_stage_exprs)))
						(if (and
							(empty_list? (merge (map expressions (lambda (expr) (contribution_outer_inputs expr aliases)))))
							(reduce expressions (lambda (ok expr) (and ok (contribution_pure_expr? expr))) true))
							(list driver key (gs_id property) output terms column) nil))))))))

(define invariant_property_cover (lambda (catalog graph stage)
	(begin
		(define block (gs_input stage))
		(define bases (if (query_block? block) (filter (qb_sources block) source_is_base_table?) '()))
		(if (not (single_source? bases)) nil
			(begin
				(define driver (car bases))
				(define keys (source_primary_key_columns driver))
				(if (not (single_source? keys)) nil
					(reduce (filter (qb_sources block) source_is_stage_output?) (lambda (found output)
						(if (not (nil? found)) found
							(invariant_property_cover_for_output catalog graph block driver (car keys) output))) nil)))))))

/* Two ordered bounds in the same source cut select exactly the same rows.
Prove this only when every semantic use of the binding is an ordered scalar
selection bound. Domain metadata may repeat the binding; payloads, defaults,
join predicates and arithmetic must not otherwise depend on its raw value. */
(define ordered_binding_same? (lambda (a b)
	(expression_equal? (coalesceNil (query_session_read_expr a) a)
		(coalesceNil (query_session_read_expr b) b))))

(define ordered_binding_occurs? (lambda (axis expr)
	(or (ordered_binding_same? axis expr)
		(match expr (cons head tail)
			(or (ordered_binding_occurs? axis head)
				(reduce tail (lambda (found item) (or found (ordered_binding_occurs? axis item))) false))
			_ false))))

/* A session value copied into both sides of a decorrelation domain is
constant for this invocation. Its generated null-safe domain join is a
construction identity, unlike a base-column lookup against that value.
Only remove these exact identities from the cut proof, never from the IR. */
(define ordered_binding_key_copy? (lambda (axis stage index)
	(and (query_session_read? axis)
		(< index (count (gs_domain stage)))
		(ordered_binding_same? axis (nth (gs_keys stage) index))
		(ordered_binding_same? axis (nth (gs_domain stage) index)))))

(define ordered_binding_semantic_keys (lambda (axis stage)
	(mapIndex (gs_keys stage) (lambda (index key)
		(if (ordered_binding_key_copy? axis stage index) nil key)))))

(define ordered_binding_semantic_join (lambda (axis dependencies source)
	(begin
		(define stage (if (source_is_stage_output? source)
			(stage_for_output_relation dependencies (source_relation source)) nil))
		(if (or (nil? stage) (not (query_session_read? axis))) (source_join_expr source)
			(begin
				(define lookup (qassoc_get (gs_facts stage) (quote lookup-keys) (gs_domain stage)))
				(define names (group_key_cols (gs_keys stage)))
				(define identities (filter (mapIndex (gs_keys stage) (lambda (index key)
					(if (and (ordered_binding_key_copy? axis stage index)
						(< index (count lookup)) (ordered_binding_same? axis (nth lookup index)))
						(make_exists_stage_join_condition (source_alias source) (list (nth names index)) (list axis) false)
						nil))) (lambda (identity) (not (nil? identity)))))
				(combine_where_terms (filter (split_and_terms (source_join_expr source)) (lambda (term)
					(not (reduce identities (lambda (same identity)
						(or same (expression_equal? term identity))) false)))) true))))))

(define ordered_binding_cuts (lambda (dependencies driver bindings)
	(begin
		(define keys (source_primary_key_columns driver))
		(if (not (single_source? keys)) '()
			(filter (map bindings (lambda (axis)
				(begin
					(define selections (map dependencies (lambda (stage)
						(contribution_ordered_selection stage driver (car keys)))))
					(define cuts (filter selections (lambda (selection)
						(and (not (nil? selection)) (ordered_binding_same? axis (nth selection 3))))))
					(define safe (reduce (zip dependencies selections) (lambda (ok pair)
						(begin
							(define stage (car pair))
							(define selection (cadr pair))
							(define input (gs_input stage))
							(and ok
								(not (ordered_binding_occurs? axis (list (ordered_binding_semantic_keys axis stage) (gs_aggregates stage) (gs_having stage)
									(if (query_block? input) (list (qb_fields input) (qb_group input) (qb_having input)
										(qb_order input) (qb_limit input) (qb_offset input) (qb_hidden input)
										(map (qb_sources input) (lambda (source)
											(ordered_binding_semantic_join axis dependencies source)))) '()))))
								(or (not (ordered_binding_occurs? axis (range_stage_raw_condition stage)))
									(and (not (nil? selection)) (ordered_binding_same? axis (nth selection 3))))))) true))
					(if (and safe (not (empty_list? cuts)))
						(list axis (merge_unique (list (map cuts (lambda (selection)
							(list (car selection) (nth selection 2))))))) nil))))
				(lambda (proof) (not (nil? proof))))))))

/* Nested scalar SUM/COUNT dependencies have one deterministic value per
complete outer domain. They are eligible for exact aggregate reuse, not for
an incremental affected-key proof. Reject HAVING, grouping and row limits
whose semantics are not represented by contribution_stage_exprs. */
(define stable_scalar_aggregate_dependency? (lambda (stage)
	(and (group_stage? stage)
		(equal? (qassoc_get (gs_facts stage) (quote null_semantics) nil) (quote aggregate))
		(equal? (stage_result_max_rows_per_partition stage) 1)
		(equal? (coalesceNil (gs_having stage) true) true)
		(or (source_is_base_table? (gs_input stage))
			(and (query_block? (gs_input stage))
				(empty_list? (qb_group (gs_input stage)))
				(equal? (coalesceNil (qb_having (gs_input stage)) true) true)
				(nil? (qb_limit (gs_input stage))) (nil? (qb_offset (gs_input stage)))))
		(reduce (gs_aggregates stage) (lambda (ok aggregate)
			(and ok (match aggregate '(value reducer neutral)
				(or (and (or (equal? reducer (quote +)) (equal? reducer +))
					(number? neutral) (equal? neutral 0))
					(and (or (equal? reducer (quote sql_sum_reduce)) (equal? reducer sql_sum_reduce))
						(nil? neutral)))
				_ false))) true))))

/* A deterministic aggregate can reuse an exact point-domain value when all
outer inputs and all source revisions belong to its complete group interface.
This proof grants no incremental correction or physical materialization. */
(define stable_aggregate_domain (lambda (graph stage)
	(begin
		(define block (gs_input stage))
		(define bases (if (query_block? block) (filter (qb_sources block) source_is_base_table?) '()))
		(if (or (not (single_source? bases))
			(not (equal? (qassoc_get (gs_facts stage) (quote null_semantics) nil) (quote aggregate)))
			(not (equal? (coalesceNil (gs_having stage) true) true))
			(not (empty_list? (qb_group block))) (not (nil? (qb_limit block))) (not (nil? (qb_offset block)))) nil
			(begin
				(define dependencies (stage_dependency_closure_using_graph graph stage))
				(if (not (reduce dependencies (lambda (ok item)
					(and ok (or (equal? (gs_id item) (gs_id stage))
						(scalar_value_stage? item) (presence_probe_stage? item)
						(stable_scalar_aggregate_dependency? item)))) true)) nil
					(begin
						(define aliases (merge_unique (map dependencies
							(lambda (item) (map (contribution_stage_sources item) source_alias)))))
						(define expressions (merge (map dependencies contribution_stage_exprs)))
						(define outer (merge_unique (map expressions (lambda (expr)
							(contribution_outer_inputs expr aliases)))))
						/* gs_domain describes point bindings. Range cuts are separate
						logical dimensions; their outer inputs also identify an exact
						aggregate value. Do not treat the inner range axis as a binding. */
						(define domain (merge_unique (list (gs_domain stage)
							(merge (map (qassoc_get (gs_facts stage) (quote range-domains) '())
								(lambda (range) (merge_unique (list
									(contribution_outer_inputs (nth range 2) aliases)
									(contribution_outer_inputs (nth range 4) aliases)))))))))
						(if (and
							(reduce expressions (lambda (ok expr) (and ok (contribution_pure_expr? expr))) true)
							(reduce outer (lambda (ok expr) (and ok
								(or (query_session_read? expr) (contribution_expr_contains? expr domain)))) true))
							(list (car bases) (merge_unique (list domain outer))
								(merge_unique (map dependencies (lambda (item)
									(filter (contribution_stage_sources item) source_is_base_table?))))
								(ordered_binding_cuts dependencies (car bases) (merge_unique (list domain outer)))) nil))))))))

/* Record whether a nested aggregate supplies this aggregate's payload.
That dependency must remain available to the shared scalar projection choice;
filter-only aggregate dependencies do not require such a value carrier. */
(define aggregate_payload_dependency? (lambda (graph stage)
	(reduce (extract_assoc (query_expr_alias_set nil (gs_aggregates stage) '())
		(lambda (alias _) alias)) (lambda (found alias)
			(or found (begin
				(define dependency (stage_dependency_for_output_alias graph stage alias))
				(and (not (nil? dependency))
					(equal? (qassoc_get (gs_facts dependency) (quote null_semantics) nil) (quote aggregate)))))) false)))

(define annotate_contribution_stage (lambda (catalog graph mapped)
	(begin
		(define mapped (if (aggregate_payload_dependency? graph mapped)
			(group_stage_with_facts mapped (qassoc_set (gs_facts mapped) (quote aggregate-payload-dependency) true)) mapped))
		(define stable (stable_aggregate_domain graph mapped))
		(define mapped (if (nil? stable) mapped
			(group_stage_with_facts mapped (qassoc_set (gs_facts mapped) (quote stable-aggregate-domain) stable))))
		(define property (invariant_property_cover catalog graph mapped))
		(define mapped (if (nil? property) mapped
			(group_stage_with_facts mapped (qassoc_set (gs_facts mapped) (quote invariant-property-cover) property))))
		(define proof (contribution_domain_proof catalog graph mapped))
		(define mapped (if (nil? proof) mapped
			(group_stage_with_facts mapped (qassoc_set (gs_facts mapped) (quote snapshot-fixed-cuts)
				(ordered_binding_cuts (stage_dependency_closure_using_graph graph mapped)
					(car proof) (nth proof 4))))))
		(if (nil? proof) mapped
			(group_stage_with_facts mapped (qassoc_set
				(qassoc_set (gs_facts mapped) (quote contribution-domain) proof)
				(quote snapshot-domains) (list (list (quote snapshot) (nth proof 2)))))))))

(define annotate_contribution_domains (lambda (ir)
	(begin
		(define catalog (stage_catalog_with_nested (ir_stages ir)))
		(define graph (stage_dependency_graph catalog))
		(map_logical_group_stages ir (lambda (stage)
			(annotate_contribution_stage catalog graph stage))))))



/* A signed coordinate can arrive as subtraction from literal zero.
Keep the expression in the runtime row so its original typed arithmetic
and placeholder binding run for each request. */
(define parameter_row_value? (lambda (expr)
	(or (plain_literal_expr? expr) (logical_sql_null_literal? expr)
		(match expr
			((symbol sql_type_expr) value _type _collation) (parameter_row_value? value)
			((symbol session) key) (and (string? key) (regexp_test key "^v[0-9]+$"))
			((symbol -) 0 value) (or (number? value)
				(match value ((symbol session) key)
					(and (string? key) (regexp_test key "^v[0-9]+$")) _ false))
			_ false))))

/* Only independent, unfiltered literal/placeholder branches can be a runtime
VALUES domain. Aggregate/domain eligibility is checked by the pipeline before
this alternative is selected; other UNION shapes retain normal decorrelation. */
(define parameter_row_union? (lambda (raw)
	(begin
		(define block (normalize_query_ast raw))
		(and (union_block? block) (empty_list? (union_order block))
			(nil? (union_limit block)) (nil? (union_offset block))
			(reduce (union_branches block) (lambda (ok branch)
				(begin
					(define branch (normalize_query_ast branch))
					(and ok (query_block? branch) (empty_list? (qb_sources branch))
						(equal? (count (qb_fields branch))
							(count (qb_fields (normalize_query_ast (car (union_branches block))))))
						(equal? (coalesceNil (qb_where branch) true) true)
						(empty_list? (qb_group branch)) (nil? (qb_having branch))
						(empty_list? (qb_hidden branch)) (empty_list? (qb_stages branch))
						(empty_list? (qb_order branch)) (nil? (qb_limit branch)) (nil? (qb_offset branch))
						(reduce (union_branch_field_values (qb_fields branch)) (lambda (ok expr)
							(and ok (parameter_row_value? expr))) true)))) true)))))

(define parameter_row_union_relation (lambda (raw)
	(begin
		(define block (normalize_query_ast raw))
		(define columns (union_branch_field_names (qb_fields (normalize_query_ast (car (union_branches block))))))
		(list (quote parameter-rows) columns
			(map (union_branches block) (lambda (branch)
				(literal_rows_assoc_row columns (union_branch_field_values (qb_fields (normalize_query_ast branch))))))
			(union_mode block)))))

/* Keep parameter rows relational before domain distribution. Coordinate
values remain request-bound rather than becoming exact-value plan guards. */
(define bind_parameter_row_domains (lambda (query allowed_sources)
	(begin
		(define binding (newsession))
		/* One recursive visitor keeps query/expression transitions bound under
		JIT compilation too; mutually recursive local closures capture an
		uninitialized forward reference. */
		(define visit (lambda (node query_mode)
			(if query_mode (begin
				(define raw node)
				(define block (normalize_query_ast raw))
				(if (union_block? block)
					(if (or (not (empty_list? (union_order block))) (not (nil? (union_limit block))) (not (nil? (union_offset block)))) raw
						(make_union_block (union_mode block) (map (union_branches block) (lambda (branch) (visit branch true)))
							(union_order block) (union_limit block) (union_offset block) (union_facts block)))
					(if (or (not (query_block? block)) (not (empty_list? (qb_order block)))
						(not (nil? (qb_limit block))) (not (nil? (qb_offset block)))) raw
						(begin
							(define fields (map_assoc (qb_fields block) (lambda (title expr)
								(visit expr false))))
							(make_query_block (qb_schema block)
								(map (qb_sources block) (lambda (src)
									(list (source_alias src) (source_schema src)
										(if (and (or (nil? allowed_sources) (contains? allowed_sources src))
											(parameter_row_union? (source_relation src)))
											(begin (binding "changed" true) (parameter_row_union_relation (source_relation src)))
											(if (list? (source_relation src)) (visit (source_relation src) true) (source_relation src)))
										(source_outer? src) (visit (source_join_expr src) false) (source_declarations src))))
								fields (visit (qb_where block) false) (visit (qb_group block) false)
								(visit (qb_having block) false) (visit (qb_order block) false)
								(qb_limit block) (qb_offset block) (qb_hidden block) (qb_stages block) (qb_facts block))))))
				(begin (define expr node) (match expr
					((symbol inner_select) inner) (list (quote inner_select) (visit inner true))
					((symbol inner_select_exists) inner) (list (quote inner_select_exists) (visit inner true))
					((symbol inner_select_in) value inner) (list (quote inner_select_in) (visit value false) (visit inner true))
					(cons head tail) (cons head (map tail (lambda (item) (visit item false))))
					_ expr)))))
		/* Distribution currently owns ORDER/LIMIT in the containing query.
		Keep its established path until ordered parameter domains carry that
		barrier explicitly. */
		(define root (normalize_query_ast query))
		(if (and (query_block? root) (not (empty_list? (qb_sources root))) (empty_list? (qb_order root))
			(nil? (qb_limit root)) (nil? (qb_offset root)))
			(begin (define result (visit query true)) (if (binding "changed") result query)) query))))

/* Propagate only columns which have the same literal value in every row of
an independent constant relation. Keep the relation and its parameterized rows
intact: they own the outer domain of sibling aggregates. */
(define constant_domain_columns (lambda (raw planning_session)
	(begin
		(define block (normalize_query_ast raw))
		(if (union_block? block)
			(begin
				(define branches (map (union_branches block) (lambda (branch)
					(constant_domain_columns branch planning_session))))
				(if (empty_list? branches) '()
					(mapIndex (car branches) (lambda (i column)
						(if (nil? column) nil
							(reduce (cdr branches) (lambda (known branch)
								(begin
									(define other (nth branch i))
									(if (or (nil? known) (nil? other)
										(not (expression_equal? (cadr known) (cadr other)))) nil
										(list (car known) (cadr known)
											(merge_unique (list (nth known 2) (nth other 2))))))) column))))))
			(if (and (query_block? block) (empty_list? (qb_sources block))
				(equal? (coalesceNil (qb_where block) true) true)
				(empty_list? (qb_group block)) (nil? (qb_having block))
				(nil? (qb_limit block)) (nil? (qb_offset block)))
				(extract_assoc (qb_fields block) (lambda (name expr)
					(if (or (plain_literal_expr? expr) (logical_sql_null_literal? expr))
						(list name expr '())
						(match expr ((symbol session) key)
							(if (and (not (nil? planning_session)) (string? key)
								(not (planner_symbolic_parameter? expr planning_session))
								(regexp_test key "^v[0-9]+$"))
								(list name (planning_session key) (list expr)) nil)
							_ nil)))) '())))))

/* SQL NULL rejects a truth predicate; it must not become the AST's sentinel
for an absent WHERE/ON/HAVING after constant-column substitution. */
(define constant_domain_truth_clause (lambda (original rewritten)
	(if (and (not (nil? original)) (or (nil? rewritten) (logical_sql_null_literal? rewritten)))
		false rewritten)))

(define bind_constant_domain_columns (lambda (query planning_session record_guards)
	(begin
		(define changed (newsession))
		(define visit (lambda (node query_mode scope)
			(if query_mode
				(begin
					(define block (normalize_query_ast node))
					(if (union_block? block)
						(make_union_block (union_mode block)
							(map (union_branches block) (lambda (branch) (visit branch true scope)))
							(union_order block) (union_limit block) (union_offset block) (union_facts block))
						(if (not (query_block? block)) node
							(begin
								(define sources (qb_sources block))
								(define local (map (filter sources (lambda (source)
									(and (not (source_outer? source)) (list? (source_relation source)))))
									(lambda (source) (list source (constant_domain_columns (source_relation source) planning_session)))))
								(define visible (merge (list local (filter scope (lambda (entry)
									(nil? (source_for_alias sources nil (source_alias (car entry)) true)))))))
								(make_query_block (qb_schema block)
									(map sources (lambda (source)
										(list (source_alias source) (source_schema source)
											(if (list? (source_relation source)) (visit (source_relation source) true scope) (source_relation source))
											(source_outer? source) (constant_domain_truth_clause (source_join_expr source) (visit (source_join_expr source) false visible)) (source_declarations source))))
									/* Forwarded columns need no value specialization: keep their
									bindings live when only the output value changes. */
									(map_assoc (qb_fields block) (lambda (name expr)
										(if (and (list? expr) (equal? (car expr) (quote get_column)))
											expr (visit expr false visible))))
									(constant_domain_truth_clause (qb_where block) (visit (qb_where block) false visible)) (visit (qb_group block) false visible)
									(constant_domain_truth_clause (qb_having block) (visit (qb_having block) false visible)) (visit (qb_order block) false visible)
									(qb_limit block) (qb_offset block) (qb_hidden block) (qb_stages block) (qb_facts block))))))
				(match node
					((symbol get_column) alias alias_ci column column_ci)
					(begin
						(define entry (if (nil? alias) nil (find scope (lambda (entry)
							(source_alias_matches? (car entry) nil alias alias_ci)) nil)))
						(define known (if (nil? entry) nil (find (cadr entry) (lambda (item)
							(and (not (nil? item)) (if column_ci (equal?? column (car item)) (equal? column (car item))))) nil)))
						(if (nil? known) node
							(begin (changed "yes" true)
								(if record_guards (planner_record_session_value_guards (nth known 2) planning_session) nil)
								(cadr known))))
					((symbol inner_select) inner) (list (quote inner_select) (visit inner true scope))
					((symbol inner_select_exists) inner) (list (quote inner_select_exists) (visit inner true scope))
					((symbol inner_select_in) value inner) (list (quote inner_select_in) (visit value false scope) (visit inner true scope))
					(cons head tail) (cons head (map tail (lambda (item) (visit item false scope))))
					_ node))))
		(define result (visit query true '()))
		(if (changed "yes") result query))))

(define ir_has_invariant_property_cover? (lambda (ir)
	(match ir
		(cons head tail) (or
			(and (symbol? head) (equal? head (quote group-stage))
				(not (nil? (qassoc_get (gs_facts ir) (quote invariant-property-cover) nil))))
			(ir_has_invariant_property_cover? head)
			(reduce tail (lambda (found item) (or found (ir_has_invariant_property_cover? item))) false))
		_ false)))

(define ir_has_contribution_domain? (lambda (ir)
	(match ir
		(cons head tail) (or
			(and (symbol? head) (equal? head (quote group-stage))
				(not (nil? (qassoc_get (gs_facts ir) (quote contribution-domain) nil))))
			(ir_has_contribution_domain? head)
			(reduce tail (lambda (found item) (or found (ir_has_contribution_domain? item))) false))
		_ false)))

/* Specialization must preserve sibling aggregate families too. A mixed
projection with an unproved query-input aggregate keeps its original domains. */
(define ir_has_unproved_query_aggregate? (lambda (ir)
	(match ir
		(cons head tail) (or
			(and (symbol? head) (equal? head (quote group-stage)) (query_block? (gs_input ir))
				(equal? (qassoc_get (gs_facts ir) (quote null_semantics) nil) (quote aggregate))
				(nil? (qassoc_get (gs_facts ir) (quote contribution-domain) nil))
				(nil? (qassoc_get (gs_facts ir) (quote invariant-property-cover) nil))
				(nil? (qassoc_get (gs_facts ir) (quote stable-aggregate-domain) nil)))
			(ir_has_unproved_query_aggregate? head)
			(reduce tail (lambda (found item) (or found (ir_has_unproved_query_aggregate? item))) false))
		_ false)))
