/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */
(begin
	/* Cold/read-only: no creation, rebuild, recapture or format repair here. */
	(define target (table "memcp-tests" false "candidate_scalar_record_values" false nil))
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
