/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

/* T-SQL consumes shared SQL authority and real PUBLIC declarations. Native
server/database capabilities remain independently effective. Unsupported DENY,
named grantees and ownership changes fail explicitly. */
(define tsql_account_id sql_account_incarnation)
(define tsql_native_admin? (lambda (username)
	(if (scan_lookup nil (table "system" false "user" false nil)
		(list 372734710317056 (scan_boundary "equal" "username" 0 0 true true "" false) "admin") (list username)) true false)))
(define tsql_native_member? (lambda (username database)
	(if (scan_lookup nil (table "system" false "access" false nil)
		(list 371635467059200 (scan_boundary "equal" "username" 0 0 true true "" false)
			(scan_boundary "equal" "database" 1 1 true true "" false)) (list username database)) true false)))
/* Row expressions pass only these declared identity values. Passing the full
session as an opaque helper argument would publish unrelated parser/planning
state instead of the two-key view needed by native database authorization. */
(define tsql_actor_value (close_procedure ((lambda (account_id)
	(lambda (username incarnation)
		(list username (coalesceNil incarnation (account_id username))))) tsql_account_id)))
(define tsql_actor_formula (lambda ()
	(list tsql_actor_value (list 'session "username") (list 'session "__tsql_principal_id"))))
(define tsql_session_actor (close_procedure ((lambda (actor_value)
	(lambda (session)
		(actor_value (session "username") (session "__tsql_principal_id")))) tsql_actor_value)))
(define tsql_permission? (close_procedure ((lambda (authority)
	(lambda (actor database action)
		(authority actor database nil action nil))) sql_authority?)))
(define tsql_require_permission (close_procedure ((lambda (permission)
	(lambda (actor database action) (begin
		(define database (database_name database true))
		(if (nil? database) (error "database does not exist") true)
		(if (permission actor database action) true
			(error "access denied: " (if (equal? action "NATIVE ADMIN")
				"native administrator required" (concat "database " database))))))) tsql_permission?)))
(define tsql_require_database_access (close_procedure ((lambda (require_permission)
	(lambda (actor database) (require_permission actor database "DATABASE ACCESS"))) tsql_require_permission)))
(define tsql_permission_database (lambda (session) (begin
	(define database (database_name (session "schema") true))
	(if database database (sql_permission_reject "database does not exist")))))

/* Retain the complete syntax as data. Database access is not authority to
translate a SELECT grant into native write/DDL membership, or to invent ACLs. */
(define tsql_permission_target (lambda (tx database name required) (begin
	(define database (database_name database true))
	(if (nil? database) (sql_permission_reject "database does not exist") true)
	(define epoch (sql_permission_database_identity tx database))
	(if (nil? epoch)
		(if required (sql_permission_reject "SQL permission database identity is unavailable") nil)
		(begin
			(define native (tsql_native_relation_handle database name tx))
			(define native_id (if (nil? native) nil (show native "identity" tx)))
			(define native_target (if (nil? native_id) nil
				(list "sql-securable" epoch "TABLE" native_id (show native "name" tx))))
			(define view_name (tsql_view_name database name tx))
			(define view (if (nil? view_name) nil
				(sql_view_definition_identity tx database view_name)))
			(define module (tsql_catalog_module_definition database name tx))
			(define source (if (nil? module) nil (tsql_module_definition_identity module)))
			(define source_target (lambda (value) (if (nil? value) nil
				(nil? (cadr value)) nil
				(list "sql-securable" epoch (car value) (cadr value) (nth value 2)))))
			(define candidates (filter (list native_target (source_target view) (source_target source))
				(lambda (target) (not (nil? target)))))
			(if (equal? (count candidates) 1) (car candidates)
				(if required
					(sql_permission_reject "SQL permission target is missing, ambiguous or has no durable declaration identity") nil)))))))

(define tsql_prepare_permission_target (lambda (tx database name mode actions) (begin
	(schema_read tx "system")
	(schema_read tx database)
	(define native (tsql_native_relation_handle database name tx))
	(define native_id (if (nil? native) nil (show native "identity" tx)))
	(define native_declaration (if (nil? native_id) nil
		(list "TABLE" native_id (show native "name" tx))))
	(define view_name (tsql_view_name database name tx))
	(define view (if (nil? view_name) nil
		(sql_view_definition_identity tx database view_name)))
	(define binding (tsql_module_definition_binding tx database name))
	(define source (tsql_module_definition_identity (cadr binding)))
	(define candidates (filter (list native_declaration view source)
		(lambda (declaration) (not (nil? declaration)))))
	(if (equal? (count candidates) 1) true
		(sql_permission_reject "SQL permission target is missing or ambiguous"))
	(define selected (car candidates))
	/* Validate the whole permission list before even a legacy identity
	amendment. Unsupported syntax must not publish a declaration as a side effect. */
	(sql_public_permission_actions mode (car selected) actions)
	(define prepared (if (nil? (cadr selected))
		(if (has? '("P" "FN" "TF" "IF") (car selected))
			(tsql_adopt_module_definition_identity tx database name binding)
			(sql_permission_reject "SQL permission target has no durable declaration identity")) selected))
	(if (nil? prepared) (sql_permission_reject "SQL permission target disappeared before admission")
		/* Definition readers may append a display-slot reference. Only this
		actual UUID/name identity participates in permission authority. */
		(list (car prepared) (cadr prepared) (nth prepared 2))))))

(define tsql_require_action (close_procedure ((lambda (sql_require_authority)
	(lambda (actor database name action tx)
		/* No SQL-only restricted actor is admitted in this PUBLIC profile.
		A revoked native capability must refuse before acquiring any target or
		SYSTEM metadata authority; names/actions remain immutable guard facts. */
		(sql_require_authority actor database nil action tx)))
	sql_require_authority)))

(define tsql_public_permission_name (lambda (parts session) (begin
	(if (or (empty_list? parts) (> (count parts) 3))
		(sql_permission_reject "this SQL permission target syntax is not supported") true)
	(define context (tsql_permission_database session))
	(if (equal? (count parts) 1) (list context (car parts))
		(equal? (count parts) 2)
		(if (equal?? (car parts) "dbo") (list context (cadr parts))
			(list (tsql_qualifier_database (car parts) context session) (cadr parts)))
		(begin
			(if (equal?? (cadr parts) "dbo") true
				(sql_permission_reject "this SQL permission target owner is not supported"))
			(list (tsql_qualifier_database (car parts) context session) (nth parts 2)))))))

(define tsql_change_permissions (lambda (request session tx) (begin
	(define context (tsql_permission_database session))
	(define actor (tsql_session_actor session))
	(tsql_require_database_access actor context)
	(define mode (request "mode"))
	(if (and (has? '("GRANT" "REVOKE") mode)
		(not (request "grant-option-for")) (not (request "with-grant-option"))
		(not (request "cascade")) (nil? (request "as-principal"))) true
		(sql_permission_reject "this SQL permission request is not supported"))
	(if (and (equal? (count (request "principals")) 1)
		(equal?? (car (request "principals")) "public")) true
		(sql_permission_reject "SQL permission principals other than PUBLIC are not supported"))
	(if (sql_authority_admin? actor) true
		(sql_permission_reject "SQL permission grantors other than native administrators are not supported"))
	(define securable (request "securable"))
	(define address (if (nil? securable) (list context nil) (begin
		(if (and (empty_list? (securable "columns"))
			(or (empty_list? (securable "class-words"))
				(expression_equal? (map (securable "class-words") toUpper) '("OBJECT")))) true
			(sql_permission_reject "this SQL permission target scope or column request is not supported"))
		(tsql_public_permission_name (securable "parts") session))))
	(define database (database_name (car address) true))
	(if (nil? database) (sql_permission_reject "database does not exist") true)
	(if (nil? (cadr address)) true
		(if (or (sql_private_relation? (cadr address)) (tsql_temporary_name? (cadr address)))
			(sql_permission_reject "SQL permission changes on private or temporary objects are not supported") true))
	/* The existing original statement owns rollback and savepoints. Keep the
	shared catalog definition before upgrading the context, as SQL views do. */
	(schema_read tx "system")
	(define selected (if (nil? (cadr address)) (begin
		(sql_public_permission_actions mode "DATABASE" (request "actions")) nil)
		(tsql_prepare_permission_target tx database (cadr address) mode (request "actions"))))
	(schema_write tx database)
	(define target (if (nil? (cadr address)) (sql_permission_database_target tx database)
		(tsql_permission_target tx database (cadr address) true)))
	(define target (sql_permission_target_require target))
	(if (nil? selected) true
		(if (expression_equal? selected (cdr (cdr target))) true
			(error "SQL permission target declaration changed before mutation")))
	(define actions (sql_public_permission_actions mode (nth target 2) (request "actions")))
	(sql_change_public_permission_declarations tx actor database target mode actions))))
(define tsql_change_database_owner (lambda (arguments statement caller) (begin
	(define declarations (list
		(list "loginame" (tsql_parameter_declaration (caller "schema") "SYSNAME" '()) nil false)
		(list "map" (tsql_parameter_declaration (caller "schema") "VARCHAR" '(30)) "NULL" false)))
	(define binding (tsql_bind_call arguments declarations statement caller))
	(define database (tsql_permission_database caller))
	(define login (cadr (find (car binding) (lambda (item) (equal? (car item) "loginame")) nil)))
	(if (nil? login) (sql_permission_reject "database owner login cannot be NULL") true)
	(tsql_statement_call statement caller "database ownership change" false "acid" (lambda (_tx) (begin
		(tsql_require_database_access (tsql_session_actor caller) database)
		(sql_permission_reject "T-SQL database ownership changes are not supported")))))))

/* Common policy retains intrinsic private-relation admission and checks only
native database access. Server operations request their actual admin capability. */
(define tsql_policy (lambda (actor)
	(close_procedure ((lambda (sql_database_create_request? sql_database_create_actor sql_private_relation? tsql_require_permission tsql_require_database_access)
		(lambda (database name write)
			(if (sql_database_create_request? name)
				(sql_database_create_actor actor database (cadr name))
				(sql_private_relation? name) (error "access denied to private SQL relation")
				(equal?? database "information_schema") true
				(and (equal? database "system") (expression_equal? name true) write)
				(tsql_require_permission actor "system" "NATIVE ADMIN")
				(tsql_require_database_access actor database))))
		sql_database_create_request? sql_database_create_actor sql_private_relation? tsql_require_permission tsql_require_database_access))))
(define tsql_record_permission (lambda (planning database name action tx) (begin
	(define actor (list (coalesceNil (planning "username") "root")
		(coalesceNil (planning "__tsql_principal_id") (tsql_account_id (coalesceNil (planning "username") "root")))))
	/* No allowed flag or compile transaction is retained. The executing
	guard checks the real capability before any public target metadata. */
	(tsql_require_action actor database name action tx)
	(define requirement (list actor database name action))
	(define previous (coalesceNil (planning "__tsql_database_access_requirements") '()))
	(if (has? previous requirement) true
		(planning "__tsql_database_access_requirements" (cons requirement previous)))
	true)))
(define tsql_permission_formula (lambda (formula planning)
	(cons '!begin (append
		(map (coalesceNil (planning "__tsql_database_access_requirements") '()) (lambda (requirement)
			(list tsql_require_action (list 'quote (car requirement)) (cadr requirement)
				(list 'quote (nth requirement 2)) (nth requirement 3) 'tx))) formula))))

/* An authenticated connection owns its login incarnation. Reusing a dropped
login name never transforms an already-open connection into the replacement. */
(define tsql_validate_login_identity (lambda (session) (begin
	(define current (tsql_account_id (session "username")))
	(define expected (session "__tsql_principal_id"))
	(if (nil? current) (error "access denied: authenticated login no longer exists") true)
	(if (nil? expected) (session "__tsql_principal_id" current)
		(equal? expected current) true (error "access denied: authenticated login identity changed"))
	true)))

(define tsql_authenticate sql_authenticate_incarnation)

/* Metadata retains the immutable actor and the same native database gate. */
(define tsql_metadata_policy (close_procedure ((lambda (require_access)
	(lambda (actor) (close_procedure (lambda (database _name _write)
		(require_access actor database))))) tsql_require_database_access)))
(define tsql_metadata_visible? (close_procedure ((lambda (permission)
	(lambda (actor database _declarations)
		(permission actor database "DATABASE ACCESS"))) tsql_permission?)))

/* PERMISSIONS reports the native database-wide capability model. Its lower
bits describe held capabilities, independently of per-object SQL ACL syntax.
SQL GRANT never delegates native membership, so no grant-option bits are set.
CREATE DATABASE remains native administration and is advertised only in master.
https://learn.microsoft.com/en-us/sql/t-sql/functions/permissions-transact-sql */
(define tsql_permissions_statements (close_procedure ((lambda (permission)
	(lambda (database actor)
		(if (permission actor database "DATABASE ACCESS")
			(+ 254 (if (and (equal?? database "master") (permission actor database "NATIVE ADMIN")) 1 0))
			0))) tsql_permission?)))
(define tsql_permissions_object (lambda (kind shipped)
	(if shipped 4097
		(has? '("U" "V" "TF" "IF" "FT") kind) 28703
		(has? '("FN" "FS") kind) 36
		(has? '("P" "PC" "X" "RF") kind) 32
		0)))
