/*
Copyright (C) 2026  Carl-Philip Hänsch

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

/* Views remain logical query sources. Their parser IR is expanded into a
derived SELECT before untangle_query sees the complete query. */

(define sql_apply_view_column_aliases (lambda (query aliases)
	(if (nil? aliases)
		query
		(match query
			((symbol query-block) query_schema tables fields condition group having order limit offset hidden stages facts)
			(if (equal? (* 2 (count aliases)) (count fields))
				(list (quote query-block) query_schema tables
					(merge (map (produceN (count aliases)) (lambda (i)
						(list (nth aliases i) (nth fields (+ (* i 2) 1))))))
					condition group having order limit offset hidden stages facts)
				(error "view column alias count does not match its output columns"))
			_ (error "view column aliases currently require one query block")))))

(define sql_find_view (lambda (tx schema name)
	(scan tx (table "system" false "views" false tx)
		(list 369436443803648 (scan_boundary "equal" "database" 0 0 true true "" false) (scan_boundary "equal" "name" 1 1 true true "" false)) (list schema name)
		'() (lambda () true)
		'("dialect" "sql" "ir")
		(lambda (acc dialect sql ir) (list dialect sql ir))
		nil (lambda (a b) (coalesceNil b a)))))

(define sql_restore_view_sources (lambda (node) (match node
	((symbol quote) _datum) node
	((symbol query-block) database sources fields condition grouping having ordering limit offset hidden stages facts)
	(make_query_block database
		(map sources (lambda (source) (match source
			'(alias schema relation outer join)
			(list alias schema (sql_restore_view_sources relation) outer (sql_restore_view_sources join) nil)
			/* Keep the declared SQL name, but rebind physical metadata
			against the transaction reading this view. */
			'(alias schema relation outer join _declarations)
			(begin
				(define binding_name (source_binding_name source))
				(list alias schema (sql_restore_view_sources relation) outer (sql_restore_view_sources join)
					(if (nil? binding_name) nil (list "binding_name" binding_name))))
			_ (error "invalid stored view source declaration"))))
		(sql_restore_view_sources fields) (sql_restore_view_sources condition)
		(sql_restore_view_sources grouping) (sql_restore_view_sources having)
		(sql_restore_view_sources ordering) limit offset
		(sql_restore_view_sources hidden) (sql_restore_view_sources stages) (sql_restore_view_sources facts))
	(cons head tail) (cons (sql_restore_view_sources head) (map tail sql_restore_view_sources))
	_ node)))

/* An expanded source consumes the logical view name as well as its body.
The runtime guard repeats the same base-first selection using the executing
original. It compares declaration data, never executes or decodes a view. */
(define sql_view_binding_matches? (lambda (database name tx expected)
	(begin
		(schema_read tx database)
		(if (nil? (table database false name false tx))
			(begin
				(schema_read tx "system")
				(define actual (sql_find_view tx database name))
				(if (nil? actual) false (expression_equal? actual expected)))
			false))))

(define sql_expand_views (lambda (query policy planning tx) (begin
	(define expand_node (lambda (node stack)
		(match node
			((symbol query-block) query_schema sources fields condition group having order limit offset hidden stages facts)
			(list (quote query-block)
				query_schema
				(map sources (lambda (source)
					(match source
						'(alias source_schema relation outer join_condition declarations)
						(begin
							(define catalog_view (if (string? relation) (sql_catalog_view source_schema relation query_schema planning tx) nil))
							(define expanded
								(if (not (nil? catalog_view)) (list catalog_view declarations) (string? relation)
									(begin
										(if policy (policy source_schema relation false) true)
										(if (table source_schema false relation false tx)
											(list relation declarations)
											(begin
												(define view (sql_find_view tx source_schema relation))
												(if (nil? view)
													(list relation declarations)
													(begin
														(define key (concat source_schema "." relation))
														(if (contains? stack key)
															(error (concat "circular view reference: " key)) true)
														(define stored_ir (nth view 2))
														(if (nil? stored_ir)
															(error (concat "view " key " has no parsed IR"))
															(list
																(expand_node (sql_restore_view_sources (restore_storage_code (json_decode_scmer stored_ir))) (cons key stack))
																(sql_source_view_metadata declarations
																	(merge (list
																		(if (nil? declarations) '() (coalesceNil (declarations "view-bindings") '()))
																		(list (list source_schema relation view))))))))))))
									(list (expand_node relation stack) declarations)))
							(list alias (if (nil? catalog_view) source_schema query_schema) (car expanded) outer (expand_node join_condition stack) (cadr expanded)))
						_ (error "invalid query source while expanding views"))))
				(expand_node fields stack)
				(expand_node condition stack)
				(expand_node group stack)
				(expand_node having stack)
				(expand_node order stack)
				limit offset
				(expand_node hidden stack)
				(expand_node stages stack)
				(expand_node facts stack))
			((symbol union-block) mode branches order limit offset facts)
			(list (quote union-block) mode
				(map branches (lambda (branch) (expand_node branch stack)))
				(expand_node order stack) limit offset (expand_node facts stack))
			(cons head tail)
			(cons (expand_node head stack)
				(map tail (lambda (item) (expand_node item stack))))
			_ node)))
	(expand_node query '()))))

(define create_sql_view (lambda (tx schema name dialect sql ir mode) (begin
	/* Retain the frontend relation's definition before taking the tenant's
	writer lease. Waiting for another database's DDL after that upgrade would
	create a cross-database lock cycle. The rows still use the original tx. */
	(schema_read tx "system")
	(schema_write tx schema)
	(define serialized_ir (json_encode ir))
	(define existing (scan tx (table "system" false "views" false tx)
		(list 369436443803648 (scan_boundary "equal" "database" 0 0 true true "" false) (scan_boundary "equal" "name" 1 1 true true "" false)) (list schema name)
		'() (lambda () true)
		'() (lambda (acc) (+ acc 1)) 0 +))
	(define result
		(if (> existing 0)
			(match mode
				"replace"
				(scan tx (table "system" false "views" false tx)
					(list 369436443803648 (scan_boundary "equal" "database" 0 0 true true "" false) (scan_boundary "equal" "name" 1 1 true true "" false)) (list schema name)
					'() (lambda () true)
					'("$update")
					(lambda (acc $update) (begin
						($update (list "dialect" dialect "sql" sql "ir" serialized_ir))
						(+ acc 1)))
					0 +)
				"ignore" 0
				_ (error (concat "view " schema "." name " already exists")))
			(insert (table "system" false "views" false tx)
				'("database" "name" "dialect" "sql" "ir")
				(list (list schema name dialect sql serialized_ir)) '() nil false nil tx)))

	result)))

/* Rebind the stored definition against the caller's current declarations.
Publish the schema change only after validation. No row query runs here. */
(define refresh_sql_view (lambda (tx schema name policy planning) (begin
	(schema_read tx "system")
	(schema_read tx schema)
	(define view (scan tx (table "system" false "views" false tx)
		(list 369436175368192 (scan_boundary "equal" "database" 0 0 true true "" false)) (list schema)
		'("name") (lambda (candidate) (equal?? candidate name))
		'("name" "dialect" "sql" "ir")
		(lambda (acc canonical dialect text ir)
			(if (nil? acc) (list canonical dialect text ir) (error "ambiguous view name: " name)))
		nil (lambda (a b) (if (nil? a) b (nil? b) a (error "ambiguous view name: " name)))))
	(if (nil? view) (error "view does not exist: " name) true)
	(define query (sql_restore_view_sources (restore_storage_code (json_decode_scmer (nth view 3)))))
	(define expanded (sql_expand_views query policy planning tx))
	(bind_query_names (sql_bind_catalog_declarations expanded tx planning) '() nil)
	(schema_write tx schema)
	0)))

(define drop_sql_view (lambda (tx schema name if_exists) (begin
	(schema_read tx "system")
	(schema_write tx schema)
	(define removed (scan tx (table "system" false "views" false tx)
		(list 369436443803648 (scan_boundary "equal" "database" 0 0 true true "" false) (scan_boundary "equal" "name" 1 1 true true "" false)) (list schema name)
		'() (lambda () true)
		'("$update")
		(lambda (acc $update) (begin ($update) (+ acc 1)))
		0 +))
	(if (> removed 0) removed
		(if if_exists 0 (error (concat "view " schema "." name " does not exist")))))))

/* SQL database lifecycle and alias declaration publication share one DDL
gate per database. Ordinary reads and DML never acquire it. The stable scope
retains gates, not requests, transactions or executable plans.
Privileged native createdatabase/dropdatabase intentionally bypass this SQL
catalog contract; their callers own any frontend metadata cleanup. */
(define sql_database_ddl_gates (newsession))
(define sql_database_ddl_scope (newsession))
(define sql_database_ddl (lambda (schema tx operation)
	((sql_database_ddl_gates "get_or_compute_scoped" sql_database_ddl_scope schema (lambda () (mutex))) tx operation)))

/* Alias definitions are ordinary frontend rows, not native schema objects.
The catalog is optional when the t-sql module has not been loaded. Deletions
use native autocommit so their WAL is durable before a new namespace appears. */
(define sql_remove_database_type_aliases (lambda (schema) (begin
	(define aliases (table "system" false "tsql_types" false nil))
	(if aliases
		(scan nil aliases
			(list 369436175368192 (scan_boundary "equal" "database" 0 0 true true "" false)) (list schema)
			'() (lambda () true) '("$update")
			(lambda (acc remove) (begin (remove) (+ acc 1))) 0 +)
		0))))

(define create_sql_database (lambda (tx schema if_not_exists options source)
	(sql_database_ddl schema tx (lambda () (begin
		/* A crash can leave alias rows after the physical DROP. Retire them
		while the namespace is still absent, before native CREATE publishes it.
		An existing namespace, including IF NOT EXISTS, keeps its declarations. */
		(if (nil? (show schema)) (sql_remove_database_type_aliases schema) true)
		(createdatabase schema if_not_exists options source))))))

/* Drop the physical database before cleaning its catalog rows. This ordering
prevents a refused or failed protected-schema drop from changing access or view
metadata. */
(define drop_sql_database (lambda (tx schema if_exists)
	(sql_database_ddl schema tx (lambda () (begin
		(define dropped (dropdatabase schema if_exists))
		(if dropped (begin
			(sql_remove_database_type_aliases schema)
			(scan tx (table "system" false "access" false tx)
				(list 369436175368192 (scan_boundary "equal" "database" 0 0 true true "" false)) (list schema)
				'() (lambda () true)
				'("$update")
				(lambda (acc $update) (begin ($update) (+ acc 1)))
				0 +)
			(define removed_views (scan tx (table "system" false "views" false tx)
				(list 369436175368192 (scan_boundary "equal" "database" 0 0 true true "" false)) (list schema)
				'() (lambda () true)
				'("$update")
				(lambda (acc $update) (begin ($update) (+ acc 1)))
				0 +))

		) true)
		dropped)))))
