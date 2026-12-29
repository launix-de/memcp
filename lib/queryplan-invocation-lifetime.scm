/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

/* Execution operands are explicit callable formals, never semantic cache-key
coordinates. This metadata projection uses the runtime compiler's own lexical
binding analysis. Ordinary calls become inert LIST calls only in this analysis:
otherwise unknown callees conservatively retain the whole compilation frame.
Binding forms keep their actual parameters/patterns and declaration positions;
quote data stays opaque. No projected expression is evaluated or emitted. */
(define query_execution_input_projection (lambda (node) (begin
	/* Logical descriptors carry executable children and inert declaration/catalog
	metadata in the same list. Preserve the semantic visitor's boundary before
	asking the native lexical owner about an enclosing scalar expression. */
	(define project_values (lambda (walk values)
		(cons 'list (map values (lambda (child) (walk walk child))))))
	(define project_source (lambda (walk source)
		(project_values walk (list (source_relation source) (source_join_expr source)))))
	(define walk (lambda (walk node)
		/* expression_syntax has removed source wrappers. Only lists can
		match a declaration or call shape. Keep every scalar binding intact. */
		(if (list? node) (match node
			((symbol quote) _datum) node
			((symbol get_column) _owner _ci _name _cci) (list 'quote node)
			((symbol literal-rows) _columns _data) (list 'quote node)
			((symbol stage-output) _id) (list 'quote node)
			((symbol sql_type_expr) formula _type _collation) (walk walk formula)
			((symbol neumann-ir) _kind root stages _context _return)
			(project_values walk (list root stages))
			((symbol group-stage) _id input domain keys aggregates having output order limit offset facts)
			(cons 'list (cons
				(if (or (query_block? input) (union_block? input)) (walk walk input)
					(project_source walk input))
				(map (list domain keys aggregates having output order limit offset
					(qassoc_get facts 'condition true)
					(qassoc_get facts 'iteration_predicate nil))
					(lambda (child) (walk walk child)))))
			((symbol query-block) _db sources fields condition grouping having ordering limit offset hidden stages _facts)
			(cons 'list (merge (list
				(map sources (lambda (source) (project_source walk source)))
				(map (list fields condition grouping having ordering limit offset hidden stages)
					(lambda (child) (walk walk child))))))
			((symbol union-block) _mode branches ordering limit offset _facts)
			(project_values walk (list branches ordering limit offset))
			((symbol window-stage) _id source _column sortcols sortdirs partitioncount mapcols mapfn reducefn reduceinit facts)
			(cons 'list (cons (project_source walk source)
				(map (list sortcols sortdirs partitioncount mapcols mapfn reducefn reduceinit
					(qassoc_get facts 'condition true))
					(lambda (child) (walk walk child)))))
			((symbol orc-stage) _id source _column sortcols sortdirs partitioncount mapcols mapfn reducefn reduceinit)
			(cons 'list (cons (project_source walk source)
				(map (list sortcols sortdirs partitioncount mapcols mapfn reducefn reduceinit)
					(lambda (child) (walk walk child)))))
			((symbol lambda) parameters body)
			(list 'lambda parameters (walk walk body))
			((symbol define) name value)
			(list 'define name (walk walk value))
			((symbol set) name value)
			(list 'set name (walk walk value))
			(cons (symbol match) (cons value branches))
			(cons 'match (cons (walk walk value)
				(mapIndex branches (lambda (index child)
					(if (equal? (mod index 2) 0) child
						(walk walk child))))))
			(cons (symbol match_mut) (cons value branches))
			(cons 'match_mut (cons (walk walk value)
				(mapIndex branches (lambda (index child)
					(if (equal? (mod index 2) 0) child
						(walk walk child))))))
			(cons head tail)
			/* Only symbolic syntax heads are control forms. A list-valued callee
			owns executable children; coercive membership would render its entire
			nested program just to compare it with these scalar operator names. */
			(if (and (symbol? head) (has? (list 'begin '!begin 'begin_mut 'if 'and 'or 'coalesce 'coalesceNil
				'eval 'parser 'outer 'time 'parallel 'setN 'optimizer_proc_return '!list '!!list) head))
				(cons head (map tail (lambda (child) (walk walk child))))
				/* Keep the callee itself as a value operand: calling an explicit
				execution formal is a dependency too, even with no other arguments. */
				(cons 'list (cons (walk walk head)
					(map tail (lambda (child) (walk walk child))))))
			_ node) node)))
	(walk walk (expression_syntax node)))))

(define query_expr_execution_input? (lambda (expression)
	(not (empty_list? (expression_referenced_bindings
		(query_execution_input_projection expression)
		(list '__sql_runtime_policy '__sql_runtime_import_target '__sql_runtime_inputs))))))


(define fresh_invocation_scope_resolver (lambda (stages parent lookup covered) (begin
	(define entries (make_structural_catalog 'ast))
	(define register (lambda (id stage covered) (begin
		(define entry (newsession))
		(entry "stage" stage)
		(entry "covered" covered)
		(entries id entry)
		entry)))
	(map stages (lambda (stage) (if (group_stage? stage) (register (gs_id stage) stage covered) nil)))
	(define resolve (lambda (resolve id visit) (begin
		(define entry (entries id))
		(define entry (if (or entry (nil? lookup)) entry (begin
			(define stage (lookup id))
			(if (nil? stage) nil (register id stage false)))))
		(if (nil? entry) (parent id visit)
			(equal? (entry "status") "done") (entry "fresh")
			/* A genuine recursive dependency remains non-reusable. The normal
			stage dependency owner retains its explicit cycle error. */
			(equal? (entry "status") "visiting") true
			(begin
				(entry "status" "visiting")
				(define fresh (visit (entry "stage")
					(lambda (id visit) (resolve resolve id visit))
					(entry "covered")))
				(entry "fresh" fresh)
				(entry "status" "done")
				fresh)))))
	(lambda (id visit) (resolve resolve id visit)))))

/* This is a fixed language-declaration index, independent of a query, a
transaction or a cached result. Freeze it once instead of allocating and
interpreting repeated comparisons for every node visited by the classifier.
AST equality preserves the distinction between symbols, strings and callables. */
(define fresh_invocation_intrinsics (begin
	(define declarations (make_structural_catalog 'ast))
	/* The statement clock changes between executions. Only per-call
	intrinsics also prohibit sharing inside one result-row execution. */
	(declarations 'now false)
	(declarations now false)
	(map (list 'sysdate sysdate 'sql_rand sql_rand 'randomBytes randomBytes
		'uuid uuid 'uuid_v1 uuid_v1 'uuid_v4 uuid_v4 'uuid_v7 uuid_v7)
		(lambda (intrinsic) (declarations intrinsic true)))
	(declarations)))

(define fresh_invocation_intrinsic? (lambda (head)
	(and (not (list? head)) (not (nil? (fresh_invocation_intrinsics head))))))

(define query_requires_fresh_invocation? (lambda (node resolve_stage bound_target) (begin
	(define complete (not (nil? resolve_stage)))
	(define source_fresh (lambda (walk source resolver)
		(or (and (source_invocation_lifetime? source)
			(not (and bound_target (expression_equal? source bound_target))))
			(walk walk (source_relation source) resolver true)
			(walk walk (source_join_expr source) resolver true))))
	(define walk_stages (lambda (walk stages resolver)
		(reduce stages (lambda (fresh stage) (or fresh
			(if (group_stage? stage)
				(resolver (gs_id stage) (lambda (declaration owner covered) (walk walk declaration owner covered)))
				(walk walk stage resolver false)))) false)))
	(define walk (lambda (walk node resolver scalar_checked)
		/* One projection owns the complete inline lexical tree. Re-projecting a
		child would lose enclosing binders and repeat all of its descendants.
		A stage resolved outside that tree re-enters below with its own owner. */
		(or (and (not scalar_checked) (query_expr_execution_input? node))
			(match node
				((symbol quote) _datum) false
				((symbol get_column) _owner _ci _name _cci) false
				((symbol now)) true
				((symbol literal-rows) _columns _data) false
				((symbol local-relation) _symbol _columns) true
				((symbol stage-output) id)
				(resolver id (lambda (stage owner covered) (walk walk stage owner covered)))
				/* A lowered probe carries its producer closure even after the
				consumer has removed those stages from its prepare list. Resolve
				stage-output in that scope and still check every operand. */
				((symbol scalar_first_probe) stage column dependencies)
				(begin
					(define stages (coalesceNil dependencies '()))
					(define local_resolver (if (empty_list? stages) resolver (fresh_invocation_scope_resolver stages resolver nil true)))
					(or (walk walk stage local_resolver true)
						(walk walk column local_resolver true)
						(reduce stages (lambda (fresh child) (or fresh (walk walk child local_resolver true))) false)))
				((symbol neumann-ir) _kind root stages _context _return)
				(begin
					(define local_resolver (if (empty_list? stages) resolver (fresh_invocation_scope_resolver stages resolver nil true)))
					(or (walk walk root local_resolver true)
						(walk_stages walk stages local_resolver)))
				((symbol group-stage) _id input domain keys aggregates having output order limit offset facts)
				(or (qassoc_get facts 'fresh_invocation false)
					/* A residual grouped scalar reads the current caller binding.
					Follow this dependency through stage-output so a parent cannot
					prepare a maintained result over an invocation-local input. */
					(and (grouped_scalar_rows_stage? node) (stage_has_residual_outer_refs? node))
					(if (or (query_block? input) (union_block? input)) (walk walk input resolver true)
						(source_fresh walk input resolver))
					(reduce (list domain keys aggregates having output order limit offset
						(qassoc_get facts 'condition true)
						(qassoc_get facts 'iteration_predicate nil))
						(lambda (fresh child) (or fresh (walk walk child resolver true))) false))
				((symbol query-block) _db sources fields condition grouping having ordering limit offset hidden stages facts)
				(begin
					(define local_resolver (if (empty_list? stages) resolver (fresh_invocation_scope_resolver stages resolver nil true)))
					(or (qassoc_get facts 'fresh_invocation false)
						(reduce sources (lambda (fresh source)
							(or fresh (source_fresh walk source local_resolver))) false)
						(reduce (list fields condition grouping having ordering limit offset hidden)
							(lambda (fresh child) (or fresh (walk walk child local_resolver true))) false)
						(walk_stages walk stages local_resolver)))
				((symbol union-block) _mode branches ordering limit offset facts)
				(or (qassoc_get facts 'fresh_invocation false)
					(reduce (list branches ordering limit offset)
						(lambda (fresh child) (or fresh (walk walk child resolver true))) false))
				((symbol window-stage) _id source _column sortcols sortdirs partitioncount mapcols mapfn reducefn reduceinit facts)
				(or (qassoc_get facts 'fresh_invocation false)
					(source_fresh walk source resolver)
					(reduce (list sortcols sortdirs partitioncount mapcols mapfn reducefn reduceinit
						(qassoc_get facts 'condition true))
						(lambda (fresh child) (or fresh (walk walk child resolver true))) false))
				((symbol orc-stage) _id source _column sortcols sortdirs partitioncount mapcols mapfn reducefn reduceinit)
				(or (source_fresh walk source resolver)
					(reduce (list sortcols sortdirs partitioncount mapcols mapfn reducefn reduceinit)
						(lambda (fresh child) (or fresh (walk walk child resolver true))) false))
				((symbol sql_type_expr) formula _type _collation) (walk walk formula resolver true)
				(cons head tail)
				(or (fresh_invocation_intrinsic? head)
					(walk walk head resolver true)
					(reduce tail (lambda (fresh child) (or fresh (walk walk child resolver true))) false))
				_ false))))
	(define inherited (fresh_invocation_scope_resolver '()
		(lambda (_id _visit) complete) resolve_stage false))
	/* A directly analyzed declaration owns its own ID. Keep that local frame
	outside the inherited resolver so inherited producers retain their original
	declaring bindings rather than acquiring this caller's replacement. */
	(define resolver (if (group_stage? node)
		(fresh_invocation_scope_resolver (list node) inherited nil true) inherited))
	(walk walk node resolver false))))
