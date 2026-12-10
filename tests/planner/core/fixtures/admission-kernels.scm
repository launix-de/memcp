/* Copyright (C) 2026 MemCP Contributors
* SPDX-License-Identifier: GPL-3.0-or-later */

/* A fresh request calls this factory; no fixture definition enters IOEnv. */
(lambda () (begin
	(define __fao_kernel_parameters (list 'session 'tx 'resultrow 'resultfields '__sql_runtime_policy '__sql_runtime_inputs))
	(define __fao_note (lambda (observer key) (if (nil? observer) true (observer key true))))
	(define __fao_call (lambda (fn session tx resultrow resultfields)
		(if (expression_equal? fn true) true (fn session tx resultrow resultfields))))
	(define __fao_make_variant (lambda (guard program producer eligibility observer) (begin
		(define source_kernel (if (expression_equal? eligibility true) true
			(lambda (session tx resultrow resultfields policy inputs) (begin
				(define value (__fao_call eligibility session tx resultrow resultfields))
				(if (nil? value) (__fao_note observer "eligibility_nil")
					(not value) (__fao_note observer "eligibility_false") true)
				value))))
		(define guard_kernel (lambda (session tx resultrow resultfields policy inputs) (begin
			(define value (__fao_call guard session tx resultrow resultfields))
			(if (nil? value) (__fao_note observer "guard_nil")
				value (__fao_note observer "guard_truth") true)
			value)))
		(define prepared (sql_queryplan_compile_formula nil producer __fao_kernel_parameters))
		(define prepare_kernel (lambda (session tx resultrow resultfields policy inputs) (begin
			(__fao_note observer "map_started")
			(define value (prepared session tx resultrow resultfields policy inputs))
			(__fao_note observer "map_completed")
			value)))
		(define program_kernel (lambda (session tx resultrow resultfields policy inputs)
			(program session tx resultrow resultfields)))
		(list guard program_kernel (list (list "observer-control-input" prepare_kernel))
			(list (list 'source_eligibility source_kernel)) guard_kernel))))
	__fao_make_variant))
