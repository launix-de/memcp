/*
Copyright (C) 2023, 2024, 2026  Carl-Philip Haensch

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

/* Select lexical frame parameters without capturing executable caller symbols.
Quoted data and opaque procedures retain their existing ownership. */
(define queryplan_code_symbols (lambda (expr)
	(if (symbol? expr) (list expr)
		(match expr
			((symbol quote) _value) '()
			(cons head tail) (merge (map expr queryplan_code_symbols))
			_ '()))))
(define queryplan_callable_parameter (lambda (symbols index) (begin
	(define candidate (symbol (concat "__published_callables_" (string index))))
	(if (has? symbols candidate) (queryplan_callable_parameter symbols (+ index 1)) candidate))))

/* Keep planner modules in pipeline order. Definitions are intentionally
loaded into the shared Scheme namespace for compatibility with existing
queryplan.scm importers. */
(import "queryplan-logical.scm")
(import "queryplan-invocation-lifetime.scm")
(import "queryplan-optimize.scm")
(import "queryplan-physical-scan.scm")
(import "queryplan-physical-expr.scm")
(import "queryplan-physical-plan.scm")
/* sql-types.scm defines sql_type_annotate_ir, called by optimize_logical_query
above. It is loaded last because its walk needs query-block/source helpers from
every module above; optimize_logical_query resolves the call late. */
(import "sql-types.scm")
(import "queryplan-runtime-group.scm")
