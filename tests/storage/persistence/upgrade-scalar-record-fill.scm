/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */
(begin
	/* Candidate-only native scalar fixture. SLOPPY keeps this test scoped to
	column-frame persistence; it does not claim a new WAL/document Float codec.
	Rebuild is mandatory before the runner's real checkpoint/restart. */
	(createtable "memcp-tests" "candidate_scalar_record_values"
		(list (list "column" "id" "INT" (list) (list))
			(list "column" "v" "TEXT" (list) (list)))
		(list "engine" "sloppy") false nil)
	(define target (table "memcp-tests" false "candidate_scalar_record_values" false nil))
	(insert target (list "id" "v") (list
		(list 1 (float 1)) (list 2 1) (list 3 "1") (list 4 -0.0) (list 5 (float 0))
		(list 6 (simplify "NaN")) (list 7 (simplify "+Inf")) (list 8 (simplify "-Inf"))
		(list 9 true) (list 10 nil) (list 11 "NaN")))
	(rebuild target true false nil true)
	(define observed (newsession))
	(define count_rows (scan nil target (list) (list) (list) (lambda () true) (list "id" "v")
		(lambda (n id value) (begin
			(observed (string id) (list (string value) (int? value) (number? value) (nil? value)
				(string? value) (expression_equal? value true)))
			(+ n 1))) 0 +))
	(define actual (map (produceN 11) (lambda (index) (observed (string (+ index 1))))))
	(define expected (list
		(list "1" false true false false false) (list "1" true true false false false) (list "1" false false false true false)
		(list "-0" false true false false false) (list "0" false true false false false) (list "NaN" false true false false false)
		(list "+Inf" false true false false false) (list "-Inf" false true false false false)
		(list "true" false false false false true) (list "nil" false false true false false) (list "NaN" false false false true false)))
	(if (and (equal? count_rows 11) (equal? (json_encode actual) (json_encode expected))) true
		(error (concat "candidate scalar Float record mismatch: " (json_encode actual)))))
