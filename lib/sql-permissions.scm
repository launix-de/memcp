/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

/* SQL grants are real SAFE declarations. Native database membership remains
an independent capability; an object SELECT grant never creates membership or
write/DDL authority. All SQL frontends use this same actor/capability owner. */
(define sql_authority_actor (close_procedure ((lambda (sql_account_incarnation)
	(lambda (actor)
		(if (list? actor)
			(if (equal? (count actor) 2) actor (error "invalid SQL authority actor"))
			(list actor (sql_account_incarnation actor)))))
	sql_account_incarnation)))
(define sql_authority_current? (close_procedure ((lambda (sql_account_incarnation)
	(lambda (actor)
		(if (nil? (cadr actor)) false
			(equal? (cadr actor) (sql_account_incarnation (car actor))))))
	sql_account_incarnation)))
/* Incarnation and admin come from one native account row, without password
material. The final incarnation check also covers replacement during a separate
native database-membership probe. No result is retained in a shared plan. */
(define sql_authority_account (close_procedure ((lambda (sql_authority_actor compiled_scan_access_header)
	(lambda (actor tx) (begin
		(define actor (sql_authority_actor actor))
		(define row (scan tx (table "system" false "user" false tx)
			(list (compiled_scan_access_header 1 "" 0 -1) (scan_boundary "equal" "username" 0 0 true true "" false))
			(list (car actor)) '() (lambda () true) '("sql_principal_id" "admin")
			(lambda (_row id admin) (list id admin)) nil
			(lambda (a b) (if (nil? a) b (nil? b) a (error "ambiguous SQL account")))))
		(if (nil? row) nil
			(nil? (cadr actor)) nil
			(equal? (car row) (cadr actor)) row nil))))
	sql_authority_actor compiled_scan_access_header)))
(define sql_authority_admin? (close_procedure ((lambda (sql_authority_actor sql_authority_account sql_authority_current?)
	(lambda (actor) (begin
		(define actor (sql_authority_actor actor))
		(define row (sql_authority_account actor nil))
		(if (nil? row) false (and (nth row 1) (sql_authority_current? actor))))))
	sql_authority_actor sql_authority_account sql_authority_current?)))
(define sql_authority_native_access? (close_procedure ((lambda (sql_authority_actor sql_authority_account sql_authority_current?)
	(lambda (actor database tx) (begin
		(define actor (sql_authority_actor actor))
		(define row (sql_authority_account actor tx))
		(if (nil? row) false (begin
			/* The projection-free access probe is an existence consumer: absence
			is false, not nil. Consume its boolean result without turning false
			into a positive database capability. */
			(define member (if (nth row 1) true
				(scan_lookup tx (table "system" false "access" false tx)
					(list 371635467059200
						(scan_boundary "equal" "username" 0 0 true true "" false)
						(scan_boundary "equal" "database" 1 1 true true "" false))
					(list (car actor) database))))
			(and member (sql_authority_current? actor)))))))
	sql_authority_actor sql_authority_account sql_authority_current?)))

(define sql_initialize_permission_declarations (lambda ()
	(eval (parse_sql "system"
		"CREATE TABLE IF NOT EXISTS sql_permission_declarations (database_name VARCHAR(255) COLLATE utf8mb4_bin NOT NULL, database_identity VARCHAR(36) COLLATE utf8mb4_bin NOT NULL, object_kind VARCHAR(8) COLLATE utf8mb4_bin NOT NULL, object_identity VARCHAR(36) COLLATE utf8mb4_bin NOT NULL, permission_name VARCHAR(32) COLLATE utf8mb4_bin NOT NULL, grantee_principal_id INT NOT NULL, grantor_principal_id INT NOT NULL, PRIMARY KEY(database_identity,object_kind,object_identity,permission_name,grantee_principal_id)) ENGINE=SAFE"
		nil))))
(define sql_permission_relation (lambda (tx)
	(table "system" false "sql_permission_declarations" false tx)))

/* These are declaration identities from the actual producer, never numeric
compatibility IDs or a durable spelling. DATABASE repeats its namespace epoch. */
(define sql_permission_target? (lambda (target)
	(if (list? target)
		(if (equal? (count target) 5)
			(and (equal? (car target) "sql-securable")
				(string? (nth target 1)) (not (equal? (nth target 1) ""))
				(has? '("DATABASE" "TABLE" "VIEW" "P" "FN" "TF" "IF") (nth target 2))
				(string? (nth target 3)) (not (equal? (nth target 3) ""))
				(string? (nth target 4)) (not (equal? (nth target 4) ""))) false) false)))
(define sql_permission_target_require (lambda (target)
	(if (sql_permission_target? target) target
		(error "SQL permission target requires its actual declaration identity"))))
(define sql_permission_database_identity (lambda (tx database) (begin
	/* The caller takes system before the context definition owner, matching
	the existing SQL-view row owner. schema_identity itself never acquires it. */
	(schema_read tx "system")
	(schema_read tx database)
	(schema_identity tx database))))
(define sql_permission_database_target (lambda (tx database) (begin
	(define identity (sql_permission_database_identity tx database))
	(if (nil? identity) nil (list "sql-securable" identity "DATABASE" identity database)))))
/* A legacy boolean policy can assert only the native capability it already
describes. Named action adapters additionally pass their actual target. No SQL
grant admits a login which lacks independent native database access. */
(define sql_authority? (close_procedure ((lambda (sql_authority_actor sql_authority_admin? sql_authority_native_access?)
	(lambda (actor database target action tx) (begin
		(define actor (sql_authority_actor actor))
		(if (equal? action "NATIVE ADMIN") (sql_authority_admin? actor)
			/* Every admitted native member already holds independent CONTROL.
			No DENY or restricted SQL-only actor is accepted in this profile, so
			this live positive precedes ALL permission/identity reads. PUBLIC does
			not create the separate native database-access capability. */
			(sql_authority_native_access? actor database nil) true false))))
	sql_authority_actor sql_authority_admin? sql_authority_native_access?)))
(define sql_require_authority (close_procedure ((lambda (sql_authority?)
	(lambda (actor database target action tx) (begin
		(define canonical (database_name database true))
		(if (nil? canonical) (error "database does not exist") true)
		(if (sql_authority? actor canonical target action tx) true
			(error "access denied: " (if (equal? action "NATIVE ADMIN")
				"native administrator required"
				/* The table policy already has the requested spelling. Report it
				without opening a relation or looking up its metadata on denial. */
				(and (string? target) (or (equal? action "read") (equal? action "write")))
				(concat "user '" (car actor) "' may not " action " " canonical "." target)
				(concat "database " canonical)))))))
	sql_authority?)))

(define sql_public_object_actions (lambda (kind)
	(match kind
		"TABLE" '("SELECT" "INSERT" "UPDATE" "DELETE" "REFERENCES")
		"VIEW" '("SELECT" "INSERT" "UPDATE" "DELETE" "REFERENCES")
		"P" '("EXECUTE")
		"FN" '("EXECUTE" "REFERENCES")
		"TF" '("SELECT" "INSERT" "UPDATE" "DELETE" "REFERENCES")
		"IF" '("SELECT" "INSERT" "UPDATE" "DELETE" "REFERENCES")
		_ '())))
/* SQL Server2022 CU26 actual GRANT ALL TO PUBLIC adds these eight actions,
not CONTROL, CONNECT or CREATE DATABASE: https://dbfiddle.uk/-nwmEo80 . */
(define sql_public_database_all_actions (lambda ()
	'("BACKUP DATABASE" "BACKUP LOG" "CREATE DEFAULT" "CREATE FUNCTION"
		"CREATE PROCEDURE" "CREATE RULE" "CREATE TABLE" "CREATE VIEW")))
(define sql_public_permission_type (lambda (action)
	(match action
		"SELECT" "SL" "INSERT" "IN" "UPDATE" "UP" "DELETE" "DL"
		"REFERENCES" "RF" "EXECUTE" "EX"
		"BACKUP DATABASE" "BADB" "BACKUP LOG" "BALO"
		"CREATE DEFAULT" "CRDF" "CREATE FUNCTION" "CRFN"
		"CREATE PROCEDURE" "CRPR" "CREATE RULE" "CRRU"
		"CREATE TABLE" "CRTB" "CREATE VIEW" "CRVW"
		_ (error "unknown SQL permission declaration"))))
/* Known SQL command-admission refusals are language failures, not native
storage failures. Emit this only at the rejecting validation branch; native
schema/source/row calls keep their original failure carrier and completion. */
(define sql_permission_reject (lambda (message)
	(error (list "sql-permission-error" message))))
(define sql_public_permission_actions (lambda (mode kind actions) (begin
	(if (has? '("GRANT" "REVOKE") mode) true
		(sql_permission_reject "this SQL permission request is not supported"))
	(define expanded (merge (map actions (lambda (action) (begin
		(if (empty_list? (action "columns")) true
			(sql_permission_reject "column SQL permissions are not supported"))
		(define words (map (action "words") toUpper))
		(if (and (equal? mode "GRANT") (has? (list (list "ALL") (list "ALL" "PRIVILEGES")) words))
			(if (equal? kind "DATABASE") (sql_public_database_all_actions)
				(sql_public_object_actions kind))
			(begin
				(if (equal? (count words) 1) true
					(sql_permission_reject "this SQL permission action is not supported"))
				(define name (car words))
				(if (and (has? (sql_public_object_actions kind) name)
					(if (equal? mode "REVOKE") (equal? name "EXECUTE") true))
					(list name) (sql_permission_reject "this SQL permission action or object kind is not supported")))))))))
	(if (empty_list? expanded) (sql_permission_reject "SQL permission list must not be empty") true)
	(merge_unique (list expanded)))))

/* All names and actions have already been validated before this effect owner
runs. Its caller owns the context writer and every actual target descriptor.
Rows and savepoints use precisely the original statement's transaction. */
(define sql_change_public_permission_declarations (lambda (tx actor database target mode actions) (begin
	(if (sql_authority_admin? actor) true
		(sql_permission_reject "SQL permission grantors other than native administrators are not supported"))
	(define target (sql_permission_target_require target))
	(if (has? '("GRANT" "REVOKE") mode) true
		(sql_permission_reject "this SQL permission request is not supported"))
	(map actions (lambda (action)
		(if (and (has? (if (equal? (nth target 2) "DATABASE")
			(sql_public_database_all_actions) (sql_public_object_actions (nth target 2))) action)
			(if (equal? mode "REVOKE") (equal? action "EXECUTE") true)) true
			(sql_permission_reject "this SQL permission action or object kind is not supported"))))
	(define actual (schema_identity tx database))
	(if (equal? actual (nth target 1)) true
		(error "SQL permission database identity changed"))
	(define relation (sql_permission_relation tx))
	(map actions (lambda (action)
		(if (equal? mode "GRANT")
			(insert relation '("database_name" "database_identity" "object_kind" "object_identity" "permission_name" "grantee_principal_id" "grantor_principal_id")
				(list (list database (nth target 1) (nth target 2) (nth target 3) action 0 1))
				'() (lambda () true) false nil tx)
			(scan tx relation
				(list (compiled_scan_access_header 5 "" 0 -1)
					(scan_boundary "equal" "database_identity" 0 0 true true "" false)
					(scan_boundary "equal" "object_kind" 1 1 true true "" false)
					(scan_boundary "equal" "object_identity" 2 2 true true "" false)
					(scan_boundary "equal" "permission_name" 3 3 true true "" false)
					(scan_boundary "equal" "grantee_principal_id" 4 4 true true "" false))
				(list (nth target 1) (nth target 2) (nth target 3) action 0)
				'() (lambda () true) '("$update")
				(lambda (count remove) (begin (remove) (+ count 1))) 0 +))))
	0)))
