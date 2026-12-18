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

/* The stored dialect owns syntax-specific declaration references. Resolve
them once in the consuming plan, with its policy, guards and transaction.
Only the original pure declaration IR is durable; these callbacks are parser
modules, never persisted view values or row-time SQL interpreters. */
(import "sql-definition-identity.scm")

(import "sql-definition-display.scm")

(define sql_initialize_view_definition_columns (lambda () (begin
	(define views (table "system" false "views" false nil))
	(createcolumn views "definition_id" "VARCHAR" '(36) '("default_expression" "UUID_V4" "fill_existing" false))
	(map (list (list "display_allocator" "VARCHAR" '(36)) (list "display_database" "VARCHAR" '(255)) (list "display_key" "TEXT" '()))
		(lambda (field) (createcolumn views (car field) (cadr field) (nth field 2) '("fill_existing" false "collate" "utf8mb4_bin"))))
	(define declaration (show views "column" "definition_id" true))
	(if (and (equal? (declaration "RawType") "VARCHAR") (expression_equal? (declaration "Dimensions") '(36))
		(equal? (declaration "Null") true) (equal? (declaration "DefaultExpression") "UUID_V4")) true
		(error "unsupported view definition identity declaration"))
	(map (list (list "display_allocator" "VARCHAR" '(36)) (list "display_database" "VARCHAR" '(255)) (list "display_key" "TEXT" '()))
		(lambda (field) (begin
			(define actual (show views "column" (car field) true))
			(if (and (equal? (actual "RawType") (cadr field)) (expression_equal? (actual "Dimensions") (nth field 2))
				(equal? (actual "Null") true) (equal? (actual "Collation") "utf8mb4_bin") (nil? (actual "Default"))
				(equal? (actual "DefaultExpression") "")) true (error "unsupported view display reference declaration")))))
	true)))

(define sql_view_display_reference (lambda (allocator database key)
	(if (and (nil? allocator) (nil? database) (nil? key)) nil
		(if (and (string? database) (string? key)) (list (sql_display_allocator_id allocator) database key)
			(error "incomplete SQL view display reference")))))

(define sql_view_definition_identity (lambda (tx database name)
	(scan tx (table "system" false "views" false tx)
		(list 369436443803648 (scan_boundary "equal" "database" 0 0 true true "" false)
			(scan_boundary "equal" "name" 1 1 true true "" false)) (list database name)
		'() (lambda () true) '("name" "definition_id" "display_allocator" "display_database" "display_key")
		(lambda (_ canonical identity allocator slot_database key) (begin
			(define identity (sql_definition_id identity))
			(list "VIEW" identity canonical
				(sql_checked_display_reference "VIEW" identity (sql_view_display_reference allocator slot_database key)))))
		nil (lambda (a b) (if (nil? a) b (nil? b) a (error "ambiguous view definition"))))))

(define sql_prepare_view_identity (lambda (database name existing)
	(if (if (nil? existing) false (not (nil? (nth existing 1)))) (list (nth existing 1) (nth existing 3))
		(begin (define identity (uuid_v4))
			(list identity (sql_capture_definition_display database "VIEW" identity (if existing (nth existing 2) nil)))))))

(define sql_view_identity_assignments (lambda (identity reference)
	(list "definition_id" identity "display_allocator" (car reference)
		"display_database" (nth reference 1) "display_key" (nth reference 2))))

(define sql_adopt_view_definition_identity (lambda (tx database name) (begin
	(schema_read tx "system") (schema_write tx database)
	(define existing (sql_view_definition_identity tx database name))
	(if (nil? existing) nil (nth existing 1) existing
		(begin
			(define prepared (sql_prepare_view_identity database name existing))
			(define changed (scan tx (table "system" false "views" false tx)
				(list (compiled_scan_access_header 2 "" 0 -1)
					(scan_boundary "equal" "database" 0 0 true true "" false)
					(scan_boundary "equal" "name" 1 1 true true "" false)) (list database name)
				'("definition_id" "display_allocator" "display_database" "display_key")
				(lambda (identity allocator slot_database key) (and (nil? identity) (nil? allocator) (nil? slot_database) (nil? key)))
				'("$update") (lambda (count update) (begin
					(update (sql_view_identity_assignments (car prepared) (cadr prepared))) (+ count 1))) 0 +))
			(if (equal? changed 1) (list "VIEW" (car prepared) (nth existing 2) (cadr prepared))
				(error "view definition predecessor changed")))))))

(define sql_adopt_view_definition_ids (lambda () (begin
	(define pending (scan nil (table "system" false "views" false nil) '() '()
		'("definition_id" "display_allocator" "display_database" "display_key")
		(lambda (identity allocator slot_database key) (begin
			(sql_checked_display_reference "VIEW" identity (sql_view_display_reference allocator slot_database key)) (nil? identity)))
		'("database" "name") (lambda (names database name) (append names (list database name))) '()
		(lambda (a b) (merge (list a b)))))
	(map pending (lambda (target)
		(if (database_name (car target) true)
			(with_query_request (newsession) nil 0 "SQL view identity adoption" "acid"
				(lambda (statement) (statement "SQL view identity adoption" false
					(lambda (tx) (sql_adopt_view_definition_identity tx (car target) (cadr target)))))) nil))) true)))

(define sql_view_expansion_compilers (newsession))
(define register_sql_view_expansion (lambda (dialect compiler)
	(sql_view_expansion_compilers dialect compiler)))
(define sql_expand_view_declaration (lambda (query dialect policy planning tx) (begin
	(define compiler (sql_view_expansion_compilers dialect))
	(if compiler (compiler query policy planning tx) query))))
/* Declaration analysis binds the same lexical sources and expression contracts
as a consumer. Its immutable compile scope asks dialect hooks for declaration
contracts instead of executable scalar-module factories. Never copy this mode
to the caller's execution session or persist the transient bound query. */
(define sql_view_declaration_scope (lambda (parent) (begin
	(define parent (coalesceNil parent (newsession)))
	(lambda args (match args
		'(key) (if (equal? key "__sql_view_declaration_analysis") true (parent key))
		'(key value) (if (equal? key "__sql_view_declaration_analysis")
			(error "view declaration analysis mode is immutable") (parent key value))
		_ (apply parent args))))))
(define sql_analyze_view_declaration (lambda (query dialect policy planning tx) (begin
	(define scope (sql_view_declaration_scope planning))
	(bind_query_names (sql_expand_view_declaration
		(sql_expand_views query policy scope tx) dialect policy scope tx) '() nil))))
(define sql_view_planning_scope (lambda (parent path)
	(lambda args (match args
		'(key) (if (equal? key "__sql_view_expansion_path") path (parent key))
		'(key value) (if (equal? key "__sql_view_expansion_path")
			(error "view expansion path is immutable") (parent key value))
		_ (apply parent args)))))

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

/* Restore legacy source layouts only at source positions. A declared SQL name
belongs to the stored lexical scope. Acquire native declarations separately
from the consuming transaction when the restored view is expanded. */
(define sql_restore_source_layout (lambda (node) (match node
	((symbol quote) _literal) node
	((symbol query-block) database sources fields condition grouping having ordering limit offset hidden stages facts)
	(make_query_block database (map sources (lambda (src) (begin
		(define source (match src
			'(alias schema relation outer join)
			(list alias schema relation outer join nil)
			'(_alias _schema _relation _outer _join _declarations)
			(begin
				(define binding_name (source_binding_name src))
				(source_with_declarations src (if (nil? binding_name) nil
					(list "binding_name" binding_name))))
			_ (error "invalid stored logical source declaration")))
		(source_with_join_expr (source_with_relation source
			(sql_restore_source_layout (source_relation source)))
			(sql_restore_source_layout (source_join_expr source))))))
		(sql_restore_source_layout fields) (sql_restore_source_layout condition)
		(sql_restore_source_layout grouping) (sql_restore_source_layout having)
		(sql_restore_source_layout ordering) limit offset
		(sql_restore_source_layout hidden) (sql_restore_source_layout stages) facts)
	(cons head tail) (cons (sql_restore_source_layout head) (map tail sql_restore_source_layout))
	_ node)))




/* Virtual table catalogs combine the native catalog producer with a native
scan of stored view declarations. The generated UNION is already expanded;
its base branch deliberately denotes only the native metadata producer. */
(define sql_table_catalog_query (lambda (database) (begin
	(define native_alias "__native_table_catalog")
	(define view_alias "__stored_view_catalog")
	(define columns (map (information_schema_column_catalog "information_schema" "tables")
		(lambda (column) (column "Field"))))
	(define native (sql_restore_source_layout (sql_catalog_view "information_schema" "tables")))
	(define views (make_query_block database
		(list (sql_catalog_backing_source (list view_alias "system" "views" false nil nil) (list "database" "name")))
		(list "table_catalog" "def"
			"table_schema" (list 'get_column view_alias false "database" false)
			"table_name" (list 'get_column view_alias false "name" false)
			"table_type" "VIEW" "engine" nil "table_rows" nil "data_length" nil
			"table_collation" nil "table_comment" "VIEW")
		(sql_catalog_database_visibility_expr (list 'get_column view_alias false "database" false))
		nil nil nil nil nil nil nil nil))
	/* Repeated owner composition must preserve the native metadata branch.
	Its TABLES source deliberately excludes views; expanding it again would
	duplicate every stored view and re-check internal catalog scan policy. */
	(make_union_block 'all (list native views) nil nil nil
		(list (list 'expanded_table_catalog true))))))



(define sql_restore_view_sources (lambda (node) (match node
	((symbol quote) _datum) node
	((symbol query-block) database sources fields condition grouping having ordering limit offset hidden stages facts)
	(make_query_block database
		(map sources (lambda (source) (match source
			'(alias schema relation outer join)
			(list alias schema (sql_restore_view_sources relation) outer (sql_restore_view_sources join) nil)
			'(alias schema relation outer join _declarations)
			(list alias schema (sql_restore_view_sources relation) outer (sql_restore_view_sources join) nil)
			_ (error "invalid stored view source declaration"))))
		(sql_restore_view_sources fields) (sql_restore_view_sources condition)
		(sql_restore_view_sources grouping) (sql_restore_view_sources having)
		(sql_restore_view_sources ordering) limit offset
		(sql_restore_view_sources hidden) (sql_restore_view_sources stages) (sql_restore_view_sources facts))
	(cons head tail) (cons (sql_restore_view_sources head) (map tail sql_restore_view_sources))
	_ node)))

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
	(define planning (if (nil? planning) (newsession) planning))
	(define expand_node (lambda (node stack)
		(match node
			((symbol query-block) query_schema sources fields condition group having order limit offset hidden stages facts)
			/* Generated catalog backing leaves have completed this phase already,
			just like the native/stored-view catalog UNION below. Schema/name/type
			binding still runs through the common final pass. */
			(if (sql_completed_catalog_backing? node) node
				(list (quote query-block)
					query_schema
					(map sources (lambda (source)
 (match source
  (list alias source_schema relation outer join_condition declarations)
  (begin
   (define catalog_view (if (and (string? relation) (equal?? source_schema "information_schema") (equal?? relation "tables"))
    (sql_table_catalog_query query_schema) (if (string? relation) (sql_catalog_view source_schema relation) nil)))
   (define expanded
    (if (not (nil? catalog_view)) (list (sql_restore_source_layout catalog_view) declarations)
     (string? relation)
     (begin
      (if policy (policy source_schema relation false) true)
      (if (or (information_schema_source? source_schema relation) (table source_schema false relation false tx))
       (list relation declarations)
       (begin
        (define view (sql_find_view tx source_schema relation))
        (if (nil? view) (list relation declarations)
         (begin
          (define key (concat source_schema "." relation))
          (if (contains? stack key) (error (concat "circular view reference: " key)) true)
          (define stored_ir (nth view 2))
          (if (nil? stored_ir) (error (concat "view " key " has no parsed IR"))
           (list
            (sql_expand_view_declaration
             (expand_node (sql_restore_source_layout (restore_storage_code (json_decode_scmer stored_ir))) (cons key stack))
             (car view) policy (sql_view_planning_scope planning (cons key stack)) tx)
            (sql_source_view_metadata declarations
             (merge (list (if (nil? declarations) '() (coalesceNil (declarations "view-bindings") '()))
              (list (list source_schema relation view))))))))))))
     (list (expand_node relation stack) declarations)))
								/* A resolved virtual catalog is an ordinary derived relation in this
								query's execution database. Its SQL qualifier is not a native owner for
								physical UNION/group workspaces; backing leaves keep their own schemas. */
								(list alias (if (nil? catalog_view) source_schema query_schema) (car expanded)
									outer (expand_node join_condition stack) (cadr expanded)))
  _ (error "invalid query source while expanding views"))))
					(expand_node fields stack)
					(expand_node condition stack)
					(expand_node group stack)
					(expand_node having stack)
					(expand_node order stack)
					limit offset
					(expand_node hidden stack)
					(expand_node stages stack)
					(expand_node facts stack)))
			((symbol union-block) mode branches order limit offset facts)
			(if (expression_equal? (qassoc_get facts 'expanded_table_catalog false) true) node
				(list (quote union-block) mode
					(map branches (lambda (branch) (expand_node branch stack)))
					(expand_node order stack) limit offset (expand_node facts stack)))
			(cons head tail)
			(cons (expand_node head stack)
				(map tail (lambda (item) (expand_node item stack))))
			_ node)))
	(sql_bind_catalog_declarations
		(expand_node query (coalesceNil (planning "__sql_view_expansion_path") '())) tx planning))))

(define create_sql_view (lambda (tx schema name dialect sql ir mode) (begin
	(schema_read tx "system") (schema_write tx schema)
	(define serialized_ir (json_encode ir))
	(define existing (sql_view_definition_identity tx schema name))
	(if existing
		(match mode
			"replace" (begin
				(define prepared (sql_prepare_view_identity schema name existing))
				(scan tx (table "system" false "views" false tx)
					(list 369436443803648 (scan_boundary "equal" "database" 0 0 true true "" false)
						(scan_boundary "equal" "name" 1 1 true true "" false)) (list schema name)
					'() (lambda () true) '("$update")
					(lambda (acc update) (begin
						(update (merge (list (list "dialect" dialect "sql" sql "ir" serialized_ir)
							(sql_view_identity_assignments (car prepared) (cadr prepared))))) (+ acc 1))) 0 +))
			"ignore" 0 _ (error (concat "view " schema "." name " already exists")))
		(begin
			(define prepared (sql_prepare_view_identity schema name nil))
			(define reference (cadr prepared))
			(insert (table "system" false "views" false tx)
				'("database" "name" "dialect" "sql" "ir" "definition_id" "display_allocator" "display_database" "display_key")
				(list (list schema name dialect sql serialized_ir (car prepared) (car reference) (nth reference 1) (nth reference 2)))
				'() nil false nil tx))))))

/* Consumers derive output declarations from the durable logical source, not
from a persisted bound schema. Refresh validates that complete declaration
against the actual transaction and invalidates dependent compiled queries.
Keep the original SQL/IR bytes unchanged: no physical plan, row data, decoded
callable or bound invocation formula belongs in the durable view catalog. */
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
	(define query (sql_restore_source_layout (restore_storage_code (json_decode_scmer (nth view 3)))))
	(sql_analyze_view_declaration query (cadr view) policy planning tx)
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

/* Optional frontend declarations are ordinary rows, not native databases.
Deletions use native autocommit so their WAL is durable before a new namespace
appears. New compatibility flags must not survive DROP/recreation either. */
(define sql_remove_database_frontend_metadata (lambda (schema)
	(reduce (list (list "tsql_types" "database") (list "tsql_database_options" "database")
		(list "sql_permission_declarations" "database_name")) (lambda (count declaration) (begin
			(define catalog (table "system" false (car declaration) false nil))
			(+ count (if catalog
				(scan nil catalog
					(list 369436175368192 (scan_boundary "equal" (cadr declaration) 0 0 true true "" false)) (list schema)
					'() (lambda () true) '("$update")
					(lambda (acc remove) (begin (remove) (+ acc 1))) 0 +)
				0)))) 0)))

/* Caller holds the existing database DDL gate. The decision is consumed
immediately there, never cached as an existence or privilege fact. */
(define sql_database_create_admission (lambda (actor schema if_not_exists) (begin
	(define exists (not (nil? (show schema))))
	(sql_database_create_access actor schema if_not_exists exists)
	(not (and if_not_exists exists)))))
(define create_sql_database (lambda (tx schema if_not_exists options source actor)
	(sql_database_ddl schema tx (lambda () (begin
		/* An authorized existing-DB request is complete here. In particular,
		a privileged native DROP racing after this observation cannot turn the
		client's no-op into a CREATE or frontend metadata deletion. */
		(if (sql_database_create_admission actor schema if_not_exists) (begin
			/* A crash can leave frontend rows after the physical DROP. Retire them
			while the namespace is still absent, before native CREATE publishes it.
			An existing namespace, including IF NOT EXISTS, keeps its declarations. */
			(if (nil? (show schema)) (sql_remove_database_frontend_metadata schema) true)
			(createdatabase schema if_not_exists options source)) false))))))

/* Existing member no-ops finish locally, even on a replica. Actual namespace
creation retains the existing admin-forwarding protocol. Admin forwarding runs
after leaving the SQL DDL gate; no local CREATE follows an admitted no-op. */
(define sql_database_create_replica (lambda (tx requests session schema query postgresql resultrow resultfields) (begin
	(if (equal? (count requests) 1) true
		(error "mixed database creation forwarding is not supported"))
	(define request (car requests))
	(define create (sql_database_ddl (car request) tx (lambda ()
		(sql_database_create_admission (nth request 2) (car request) (cadr request)))))
	(if create (replication_admin session schema query postgresql resultrow resultfields) false))))

/* Drop the physical database before cleaning its catalog rows. This ordering
prevents a refused or failed protected-schema drop from changing access or view
metadata. */
(define drop_sql_database (lambda (tx schema if_exists) (sql_database_ddl schema tx (lambda () (begin (define dropped (dropdatabase schema if_exists)) (if dropped (begin (sql_remove_database_frontend_metadata schema) (scan tx (table "system" false "access" false tx) (list 369436175368192 (scan_boundary "equal" "database" 0 0 true true "" false)) (list schema) (list) (lambda () true) (list "$update") (lambda (acc $update) (begin ($update) (+ acc 1))) 0 +) (scan tx (table "system" false "views" false tx) (list 369436175368192 (scan_boundary "equal" "database" 0 0 true true "" false)) (list schema) (list) (lambda () true) (list "$update") (lambda (acc $update) (begin ($update) (+ acc 1))) 0 +) true) true) dropped)))))
