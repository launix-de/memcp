/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */
(import "sql-definition-identity.scm")
/* Imported by the shared SQL view owner after queryplan, before listeners.
This is the ONE established nil-only number allocator. Scope reads and
reservations consume the same actual registry handle as its native identity.
No original-T SAFE row lookup/rekey or stored numeric hint is introduced. */
(define sql_initialize_display_registry (lambda () (begin
	(eval (parse_sql "system" "CREATE TABLE IF NOT EXISTS tsql_object_ids (id INT NOT NULL AUTO_INCREMENT PRIMARY KEY, database VARCHAR(255) COLLATE utf8mb4_bin NOT NULL, incarnation VARCHAR(80) COLLATE utf8mb4_bin NOT NULL, UNIQUE KEY object_identity(database,incarnation)) ENGINE=SAFE AUTO_INCREMENT=10000" nil))
	(define registry (table "system" false "tsql_object_ids" false nil))
	(define column (show registry "column" "incarnation" true))
	(if (and (equal? (column "RawType") "VARCHAR") (equal? (column "Null") false)
		(equal? (column "Collation") "utf8mb4_bin")) true (error "unsupported object registry key declaration"))
	(define dimensions (coalesceNil (column "Dimensions") '()))
	(if (empty_list? dimensions) true (equal? dimensions '(80))
		(migratealtercolumn registry "incarnation" (list "VARCHAR" '() false "utf8mb4_bin")
			(list "VARCHAR" '(80) false "utf8mb4_bin"))
		(error "unsupported object registry key width")))))

(define sql_allocate_registry_number (close_procedure ((lambda (access)
	(lambda (ids database incarnation) (begin
		(define lookup (lambda () (scan_lookup nil ids access (list database incarnation))))
		(define existing (lookup))
		(if existing (if (and (> existing 0) (<= existing 2147483647)) existing
			(error "object identity exceeds T-SQL INT domain")) (begin
				(insert ids '("database" "incarnation") (list (list database incarnation)) '() (lambda () true))
				(define id (lookup))
				(if (and id (> id 0) (<= id 2147483647)) id (error "object identity exceeds T-SQL INT domain")))))))
	(list (compiled_scan_access_header 2 "value" 1 -1)
		(scan_boundary "equal" "incarnation" 1 1 true true "" false)
		(scan_boundary "equal" "database" 0 0 true true "" false) "id"))))

(define sql_object_registry_id (close_procedure ((lambda (allocate)
	(lambda (database key) (allocate (table "system" false "tsql_object_ids" false nil) database key)))
	sql_allocate_registry_number)))

(define sql_display_registry (close_procedure ((lambda (sql_display_allocator_id)
	(lambda () (begin
		(define ids (table "system" false "tsql_object_ids" false nil))
		(list ids (sql_display_allocator_id (show ids "identity" nil))))))
	sql_display_allocator_id)))

(define sql_capture_definition_display (lambda (database kind identity legacy_name) (begin
	(define owner (sql_display_registry))
	(define key (sql_definition_slot_key kind (if (nil? legacy_name) identity nil) legacy_name))
	(sql_allocate_registry_number (car owner) database key)
	(sql_checked_display_reference kind identity (list (cadr owner) database key)))))

(define sql_definition_display_id (close_procedure ((lambda (sql_display_registry sql_display_coordinate sql_allocate_registry_number)
	(lambda (database kind identity name reference) (begin
		(define owner (sql_display_registry))
		(define coordinate (sql_display_coordinate (cadr owner) database kind identity name reference))
		(sql_allocate_registry_number (car owner) (car coordinate) (cadr coordinate)))))
	sql_display_registry sql_display_coordinate sql_allocate_registry_number)))
