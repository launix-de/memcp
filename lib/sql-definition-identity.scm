/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

/* A declaration generation is scalar identity, not a capability or a SQL
object number. Only actual CREATE/adoption writers generate UUID-v4 values.
Readers validate/normalize existing values and never repair missing identity. */
(define sql_definition_id (close_procedure (lambda (value)
	(if (nil? value) nil
		(if (string? value)
			(if (regexp_test (toLower value) "^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$")
				(toLower value) (error "invalid SQL definition identity"))
			(error "SQL definition identity must be a UUID-v4 string"))))))

/* The canonical SAFE registry is shared SQL declaration infrastructure. All
numbers remain owned by its existing durable allocator, never by a declaration
literal or a user transaction's private registry snapshot. */



/* Native allocation namespaces are UUIDs, independently of the UUID-v4 SQL
object constructor. Normalization is scalar data validation, never minting. */
(define sql_display_allocator_id (lambda (value)
	(if (string? value)
		(if (and (regexp_test (toLower value) "^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$")
			(not (equal? (toLower value) "00000000-0000-0000-0000-000000000000")))
			(toLower value) (error "invalid display allocator identity"))
		(error "display allocator identity must be a UUID string"))))
(define sql_definition_slot_key (close_procedure ((lambda (sql_definition_id)
	(lambda (kind identity name) (begin
		(define identity (sql_definition_id identity))
		(if (has? '("VIEW" "V") kind)
			(json_encode (if identity (list "view-definition" identity) (list "view" name)))
			(has? '("P" "FN" "TF" "IF") kind)
			(json_encode (if identity (list "source-definition" kind identity) (list "source" kind name)))
			(error "unsupported SQL definition kind")))))
	sql_definition_id)))
(define sql_checked_display_reference (close_procedure ((lambda (sql_definition_id sql_display_allocator_id sql_definition_slot_key)
	(lambda (kind identity reference) (begin
		(define identity (sql_definition_id identity))
		(if (and (nil? identity) (nil? reference)) nil
			(begin
				(if (nil? identity) (error "display reference requires its definition identity") true)
				(if (list? reference) true (error "incomplete SQL definition display reference"))
				(if (and (equal? (count reference) 3) (string? (nth reference 1)) (string? (nth reference 2))) true
					(error "incomplete SQL definition display reference"))
				(define allocator (sql_display_allocator_id (car reference)))
				(define key (nth reference 2))
				(define fields (json_decode key))
				(define legacy (if (has? '("VIEW" "V") kind)
					(if (list? fields) (and (equal? (count fields) 2) (equal? (car fields) "view") (string? (cadr fields))) false)
					(if (list? fields) (and (equal? (count fields) 3) (equal? (car fields) "source")
						(equal? (cadr fields) kind) (string? (nth fields 2))) false)))
				(if (or (equal? key (sql_definition_slot_key kind identity nil))
					(and legacy (equal? key (json_encode fields)))) true
					(error "display reference does not belong to this definition kind"))
				(list allocator (nth reference 1) key))))))
	sql_definition_id sql_display_allocator_id sql_definition_slot_key)))
/* Retain the actual definition/namespace owner. No ordinary original-T SAFE
row read is performed here, so no SERIALIZABLE witness is manufactured for the
allocator's intentionally nontransactional dictionary operation. */


(define sql_display_coordinate (close_procedure ((lambda (sql_checked_display_reference sql_definition_slot_key sql_display_allocator_id)
	(lambda (allocator database kind identity name reference) (begin
		(define checked (sql_checked_display_reference kind identity reference))
		(if (nil? checked) (list database (sql_definition_slot_key kind nil name))
			(equal? (car checked) (sql_display_allocator_id allocator)) (list (nth checked 1) (nth checked 2))
			(list database (sql_definition_slot_key kind identity nil))))))
	sql_checked_display_reference sql_definition_slot_key sql_display_allocator_id)))
