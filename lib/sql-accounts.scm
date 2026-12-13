/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

/* Authentication names and credentials are reusable; an account incarnation
is not. This ordinary SAFE account column is shared by the SQL frontends and
carries no native grant or administrator authority. UUID-v4 exposes no host
identity, wall clock, operating-system information, or filesystem location. */
(define sql_account_timestamp_update (close_procedure (lambda (old_row new_row _session _tx)
	(if (and (equal? (old_row "username") (new_row "username"))
		(equal? (old_row "password") (new_row "password"))
		(equal? (old_row "admin") (new_row "admin"))
		(equal? (old_row "sql_principal_id") (new_row "sql_principal_id")))
		new_row
		(set_assoc new_row "sql_login_updated_at" (now))))))
(define sql_initialize_account_incarnations (lambda () (begin
	/* Historical rows stay NULL: ordinary ADD freezes one default for history.
	Publish the future-row generator atomically with the nullable column, then
	give each historical account its own incarnation through a native mutation
	scan. Repeating initialization leaves existing incarnations untouched. */
	(createcolumn (table "system" false "user" false nil) "sql_principal_id" "VARCHAR" '(36)
		'("default_expression" "UUID_V4" "fill_existing" false))
	(scan nil (table "system" false "user" false nil) '() '()
		'("sql_principal_id") (lambda (id) (nil? id)) '("$update")
		(lambda (count update) (begin (update (list "sql_principal_id" (uuid_v4))) (+ count 1))) 0 +)
	/* These are SQL-login catalog registration/change times, not reconstructed
	historical native-account dates. ADD records the actual adoption instant for
	existing rows once; future inserts use the same native default owner. Repeated
	initialization/restart preserves the stored values. Normal native row Undo,
	WAL and DROP own this metadata together with its account incarnation. */
	(createcolumn (table "system" false "user" false nil) "sql_login_created_at" "DATETIME" '()
		'("default_expression" "CURRENT_TIMESTAMP" "null" false))
	(createcolumn (table "system" false "user" false nil) "sql_login_updated_at" "DATETIME" '()
		'("default_expression" "CURRENT_TIMESTAMP" "null" false))
	/* The stored OnUpdate column attribute currently has no executable owner.
	Use the real BEFORE UPDATE row transformer: no nested DML, second journal or
	credential projection. Unchanged account data does not advance change time. */
	(createtrigger (table "system" false "user" false nil) ".sql:account-timestamps"
		"before_update" "" "" sql_account_timestamp_update false)
	true)))
(define sql_account_incarnation (lambda (username)
	(scan_lookup nil (table "system" false "user" false nil)
		(list 372734710317056 (scan_boundary "equal" "username" 0 0 true true "" false) "sql_principal_id") (list username))))

/* Credential and incarnation are read from one native row. Password checking
runs after the read, so a scan callback never captures plaintext credentials.
A missing account, missing incarnation or wrong password returns NULL. */
(define sql_authenticate_account (lambda (username plaintext) (begin
	(define credentials (scan nil (table "system" false "user" false nil)
		(list 369436175368192 (scan_boundary "equal" "username" 0 0 true true "" false)) (list username)
		'() (lambda () true) '("password" "sql_principal_id" "admin" "username")
		(lambda (_stored hash id admin canonical) (list hash id admin canonical))
		nil (lambda (a b) (if (nil? a) b (nil? b) a (error "ambiguous login")))))
	(match credentials '(hash id admin canonical)
		(if (and id (equal? hash (password plaintext)))
			(list "principal_id" id "admin" admin "username" canonical) nil) _ nil))))
(define sql_authenticate_incarnation (lambda (username plaintext) (begin
	(define account (sql_authenticate_account username plaintext))
	(if account (account "principal_id") nil))))


(sql_initialize_account_incarnations)
