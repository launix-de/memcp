/*
Copyright (C) 2026 Carl-Philip Hänsch

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU General Public License as published by
the Free Software Foundation, either version 3 of the License, or
(at your option) any later version.
This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
GNU General Public License for more details.
You should have received a copy of the GNU General Public License
along with this program. If not, see <https://www.gnu.org/licenses/>.
*/

/* Physical scan lowering owns expression interpretation, value binding and
residual proofs. Storage receives immutable access data and executable
callbacks. Local operator optimizer hooks may subsequently transform the plan. */
(define scan_plan_list (lambda (expr)
	(match (expression_syntax expr)
		((quote quote) values) values
		(cons (quote list) values) values
		(list? values) values
		_ nil)))

(define scan_plan_columns (lambda (expr)
	(begin
		(define values (scan_plan_list expr))
		(if (and (not (nil? values))
			(reduce values (lambda (valid value) (and valid (string? value))) true))
			values nil))))

(define scan_plan_lambda (lambda (expr)
	(match (expression_syntax expr)
		((quote lambda) params body) (list (coalesceNil params '()) body)
		_ nil)))

(define scan_plan_uses (lambda (expr params)
	(match expr
		((quote quote) _) false
		(list? items) (reduce items (lambda (found item) (or found (scan_plan_uses item params))) false)
		_ (reduce params (lambda (found param) (or found (expression_equal? expr param))) false))))

(define scan_plan_lift (lambda (expr)
	(match expr
		((quote quote) _) expr
		((quote outer) depth inner) (if (> depth 0)
			(if (equal? depth 1) inner (list (quote outer) (- depth 1) inner)) expr)
		(list? items) (map items scan_plan_lift)
		_ expr)))

/* Bind only literal construction data here. LIKE access tuples can contain
nested list constructors after a session value becomes a guarded literal.
Opaque calls, computed index builders and unbound parameters remain programs. */
(define scan_plan_literal_binding (lambda (value)
	(match value
		((quote quote) literal) (list true literal)
		(cons (quote list) values) (begin
			(define bindings (map values scan_plan_literal_binding))
			(if (reduce bindings (lambda (known binding) (and known (car binding))) true)
				(list true (map bindings cadr)) (list false nil)))
		_ (if (or (symbol? value) (list? value))
			(list false nil) (list true value)))))

(define scan_plan_values (lambda (values)
	(if (equal? values '()) '()
		(begin
			(define bindings (map values scan_plan_literal_binding))
			(if (reduce bindings (lambda (known binding) (and known (car binding))) true)
				(list (quote quote) (map bindings cadr))
				(cons (quote list) values))))))

(define scan_plan_true (lambda (expr)
	(or (expression_equal? expr true) (expression_equal? expr (quote true)))))

(define scan_plan_covered (lambda (filter)
	(match (scan_plan_lambda filter) '(_ body) (scan_plan_true body) _ false)))

(define scan_plan_mutates (lambda (expr)
	(begin
		(define columns (scan_plan_columns expr))
		(or (nil? columns) (reduce columns (lambda (mutates column)
			(or mutates (equal? column "$update")
				(and (>= (strlen column) 11) (equal? (substr column 0 11) "$increment:")))) false)))))

/* Boundary records describe requirements; none contain table/shard state. */
(define scan_plan_hoist_safe (lambda (expr)
	(match expr
		((quote quote) _) true
		/* A leaf in an enclosing callback is an immutable bound value.
		An expression in that scope still needs its own evaluation proof. */
		((quote outer) depth value) (and (int? depth) (> depth 0) (not (list? value)))
		(cons head args) (and (symbol? head) (has? (list (quote session) (quote equal?) (quote equal??) (quote nil?)
			(quote not) (quote sql_not) (quote and) (quote or) (quote coalesceNil) (quote bool?)
			(quote int?) (quote float?) (quote string?) (quote if) (quote <) (quote <=) (quote >) (quote >=)) head)
			(reduce args (lambda (safe arg) (and safe (scan_plan_hoist_safe arg))) true))
		_ (not (symbol? expr)))))

(define scan_plan_computed_safe (lambda (expr params)
	(if (not (scan_plan_uses expr params)) (scan_plan_hoist_safe expr)
		(match expr
			(cons head args) (and (or (not (symbol? head)) (not (has? params head))) (expression_foldable? head)
				(reduce args (lambda (safe arg) (and safe (scan_plan_computed_safe arg params))) true))
			_ (symbol? expr)))))

(define scan_expression_column (lambda (expr params columns)
	(begin
		(define direct (scan_plan_param_column expr params columns))
		(if (not (nil? direct))
			(if (regexp_test direct "^#[0-9]+$") nil (list direct '() nil))
			(if (and (list? expr) (scan_plan_uses expr params) (scan_plan_computed_safe expr params))
				(begin
					/* The shared lexical owner preserves parameter order and quoted data.
					An unused callback slot is not a physical mapper input. */
					(define referenced (expression_referenced_bindings expr params))
					(define used (filter (produceN (count params)) (lambda (idx) (has? referenced (nth params idx)))))
					(if (or (empty_list? used) (reduce used (lambda (pseudo idx)
						(or pseudo (regexp_test (nth columns idx) "^[#$]"))) false)) nil
						(list (concat "." (expression_name expr params columns))
							(map used (lambda (idx) (nth columns idx)))
							(list (quote lambda) (map used (lambda (idx) (nth params idx))) expr))))
				nil)))))

(define scan_plan_boundary (lambda (kind column lower upper lower_set upper_set lower_inclusive upper_inclusive collation null_safe)
	(list "kind" kind "column" (car column) "map_columns" (cadr column) "mapper" (nth column 2)
		"lower" lower "upper" upper "lower_set" lower_set "upper_set" upper_set
		"lower_inclusive" lower_inclusive "upper_inclusive" upper_inclusive
		"collation" collation "null_safe" null_safe)))

/* A declared text result is not a representation proof: native equality also
accepts compressed values and non-text scalars. A literal replacement produces
ordinary string/NULL values, independently of its input representation. Keep
unknown callables and raw columns on their existing residual path. */
(define scan_plan_literal_replacement (lambda (head pattern replacement)
	(and (or (identical? head regexp_replace) (expression_equal? head (quote regexp_replace)))
		(string? pattern) (string? replacement)
		/* A failing expression may not move out of a scan over an empty
		domain. Validate only this literal native pattern, without row input. */
		(try (lambda () (begin (regexp_test "" pattern) true)) (lambda (_error) false)))))

(define scan_plan_plain_text (lambda (expr)
	(or (string? expr) (nil? expr)
		(match expr
			'(head _value pattern replacement)
			(scan_plan_literal_replacement head pattern replacement)
			_ false))))

/* The value side crosses exactly one scan callback boundary. Only existing
outer row slots, session reads and literal replacement expressions may move
there; arbitrary callback work must not be evaluated speculatively. */
(define scan_plan_text_binding (lambda (expr)
	(match expr
		((quote quote) value) (or (string? value) (nil? value))
		((quote outer) depth value) (and (> depth 0) (symbol? value))
		((quote session) (string? _key)) true
		'(head value pattern replacement)
		(and (scan_plan_literal_replacement head pattern replacement) (scan_plan_text_binding value))
		_ (or (string? expr) (nil? expr)))))

/* equal_collate owns Unicode SimpleFold equality for *_ci names, rather than
the locale/numeric ordering of collate(SQL-name). Explicit native relations
let the existing computed-index mapper represent that equality without a
schema column, request capture or a raw-column ordering assumption. */
(define scan_plan_collated_comparison (lambda (left right name params columns)
	(if (not (and (string? name) (scan_plan_plain_text left) (scan_plan_plain_text right))) nil
		(begin
			(define left_column (scan_expression_column left params columns))
			(define right_column (scan_expression_column right params columns))
			(if (equal? (nil? left_column) (nil? right_column)) nil
				(begin
					(define value (if (nil? left_column) left right))
					(define column (if (nil? left_column) right_column left_column))
					(if (or (scan_plan_uses value params) (not (scan_plan_text_binding value))) nil
						(begin
							(define relation (if (regexp_test (toLower name) "_ci") "unicode-simple-fold" "unicode-string"))
							(define lifted (scan_plan_lift value))
							(append (scan_plan_boundary "equal" column lifted lifted true true true true relation false)
								"order" (collate relation false) "order_metadata" (concat relation ":asc")
								"retain_residual" true)))))))))

(define scan_plan_comparison (lambda (expr params columns)
	(match expr
		'(head left right name)
		(if (or (identical? head equal_collate) (expression_equal? head (quote equal_collate)))
			(scan_plan_collated_comparison left right name params columns) nil)
		'(operator left right)
		(if (has? (list (quote equal?) (quote equal??) (quote <) (quote <=) (quote >) (quote >=)) operator)
			(begin
				(define left_column (scan_expression_column left params columns))
				(define right_column (scan_expression_column right params columns))
				(if (equal? (nil? left_column) (nil? right_column)) nil
					(begin
						(define reversed (nil? left_column))
						(define value (if reversed left right))
						(define column (if reversed right_column left_column))
						(if (scan_plan_uses value params) nil
							(begin
								(define lifted (scan_plan_lift value))
								(if (has? (list (quote equal?) (quote equal??)) operator)
									(scan_plan_boundary "equal" column lifted lifted true true true true
										(if (equal? operator (quote equal??)) "utf8mb4_general_ci" "")
										/* A captured scalar used in SQL equality cannot match
										any row when NULL. The reader rejects that binding before
										seeking, so an exact prefix also covers the nullable case.
										Structural equality still needs the actual NULL point. */
										(not (and (equal? operator (quote equal??)) (not (has? params operator))
											(nil? (nth column 2))
											(match value '((quote outer) 1 slot) (symbol? slot) _ false))))
									(begin
										(define inclusive (has? (list (quote <=) (quote >=)) operator))
										(define lower (not (equal? reversed (has? (list (quote >) (quote >=)) operator))))
										(append (scan_plan_boundary "range" column (if lower lifted nil) (if lower nil lifted)
											lower (not lower) (and lower inclusive) (and (not lower) inclusive) "" false)
											"strict_upper" (and (not lower) (nil? (nth column 2)))))))))))
			nil)
		_ nil)))

/* A zero-rejecting score predicate can use approximate positive candidates.
Keep its residual: exclusions, word boundaries and relevance are not gram facts. */
(define scan_plan_text_search (lambda (expr params columns) (begin
	(define search (match expr
		'((quote >) score threshold) (if (scan_plan_uses threshold params) (list nil false)
			(list score (list (quote >=) (scan_plan_lift threshold) 0)))
		'((quote >=) score threshold) (if (scan_plan_uses threshold params) (list nil false)
			(list score (list (quote >) (scan_plan_lift threshold) 0)))
		_ (list expr true)))
	(define score (car search))
	(match score
		'((quote text_search_score) values terms)
		(begin
			(define inputs (scan_plan_list values))
			(if (or (nil? inputs) (equal? inputs '()) (scan_plan_uses terms params)
				(not (reduce inputs (lambda (direct input)
					(and direct (not (nil? (scan_plan_param_column input params columns))))) true))) nil
				(begin
					(define names (map inputs (lambda (input) (scan_plan_param_column input params columns))))
					(define column (if (equal? (count inputs) 1) (list (car names) '() nil)
						(list (concat "." (expression_name values inputs names)) names
							(list (quote lambda) inputs values))))
					(define binding (list (quote list) ":search" (scan_plan_lift terms) (cadr search)))
					(scan_plan_boundary "like" column binding binding true true true true "utf8mb4_general_ci" false))))
		_ nil)
)))

/* Native ASC order predicates include NULL as the first value. They are
not SQL comparisons: an initial NULL lower bound is an ordinary conservative
candidate range, and the complete original predicate remains authoritative. */
(define scan_plan_native_order_lower (lambda (relation left right params columns) (begin
	(define info (collation_info relation))
	(define column (if (and (not (nil? info)) (not (info "reverse")))
		(scan_expression_column left params columns) nil))
	(if (or (nil? column) (scan_plan_uses right params) (not (scan_plan_hoist_safe right))) nil (begin
		(define value (scan_plan_lift right))
		(define name (info "name"))
		(append (scan_plan_boundary "range" column value nil true false true false name true)
			"order" (collate name false) "order_metadata" (concat name ":asc") "retain_residual" true))))))

(define scan_plan_special (lambda (expr params columns)
	(match expr
		/* Conditional points require the executing comparator and column
		type. Only scan_plan_conditional_point can select that access path. */
		(list (quote not) (list relation left right))
		(scan_plan_native_order_lower relation left right params columns)
		((quote nil?) value)
		(match (scan_expression_column value params columns)
			'(column map_columns mapper) (if (nil? mapper)
				(scan_plan_boundary "equal" (list column map_columns mapper) nil nil true true true true "" true) nil)
			_ nil)
		((quote sql_in) values probe)
		(match (scan_expression_column probe params columns)
			'(column map_columns mapper)
			(if (or (not (nil? mapper)) (scan_plan_uses values params)) nil
				(scan_plan_boundary "in" (list column map_columns mapper)
					(scan_plan_lift values) (scan_plan_lift values) true true true true "" false))
			_ nil)
		(cons (quote strlike) args)
		(if (and (>= (count args) 2) (<= (count args) 4)
			(or (equal? (count args) 2) (string? (nth args 2))))
			(match (scan_expression_column (car args) params columns)
				'(column map_columns mapper)
				(if (or (not (nil? mapper)) (scan_plan_uses (cadr args) params)
					(and (equal? (count args) 4) (scan_plan_uses (nth args 3) params))) nil
					(begin
						(define binding (if (equal? (count args) 4)
							(list (quote list) ":like" (scan_plan_lift (cadr args)) (scan_plan_lift (nth args 3)))
							(scan_plan_lift (cadr args))))
						(scan_plan_boundary "like" (list column map_columns mapper)
							binding binding true true true true
							(if (>= (count args) 3) (toLower (nth args 2)) "utf8mb4_general_ci") false)))
				_ nil) nil)
		'(callee value)
		(match (scan_expression_column callee params columns)
			'("$recset_contains" _ _) (if (scan_plan_uses value params) nil
				(scan_plan_boundary "recset" (list "$recset_contains" '() nil)
					(scan_plan_lift value) (scan_plan_lift value) true true true true "" false))
			_ nil)
		_ nil)))

(define scan_plan_merge_boundary (lambda (bounds boundary)
	(if (nil? boundary) bounds
		(begin
			(define existing (filter bounds (lambda (item) (equal? (item "column") (boundary "column")))))
			(if (or (equal? existing '()) (has? '("in" "like" "recset") (boundary "kind"))) (merge bounds (list boundary))
				(begin
					(define have (car existing))
					(if (and (equal? (have "kind") "range") (equal? (boundary "kind") "range"))
						/* Bounds may share a column while comparing it through different
						relations. Such intervals cannot be intersected in either order. */
						(if (or (not (reduce '("collation" "order_metadata" "null_safe")
							(lambda (same field) (and same (expression_equal? (have field) (boundary field)))) true))
							(and (have "lower_set") (boundary "lower_set"))
							(and (have "upper_set") (boundary "upper_set"))) nil
							(map bounds (lambda (item)
								(if (equal? (item "column") (boundary "column"))
									(reduce (if (boundary "lower_set") '("lower" "lower_set" "lower_inclusive")
										'("upper" "upper_set" "upper_inclusive"))
										(lambda (result key) (set_assoc result key (boundary key))) item)
									item))))
						bounds)))))))

(define scan_plan_collect (lambda (expr params columns bounds)
	(if (nil? bounds) nil
		(match expr
			(cons (quote and) children)
			(reduce children (lambda (result child) (scan_plan_collect child params columns result)) bounds)
			_ (scan_plan_merge_boundary bounds
				(coalesceNil (scan_plan_text_search expr params columns)
					(scan_plan_special expr params columns) (scan_plan_comparison expr params columns)))))))

(define scan_plan_boundary_rank (lambda (boundary)
	(match (boundary "kind") "equal" 0 "range" 1 _ 2)))

(define scan_plan_boundary_order (lambda (left right)
	(if (equal? (scan_plan_boundary_rank left) (scan_plan_boundary_rank right))
		(< (left "column") (right "column"))
		(< (scan_plan_boundary_rank left) (scan_plan_boundary_rank right)))))

(define scan_plan_exact_prefix (lambda (bounds)
	(if (equal? bounds '()) '()
		(match ((car bounds) "kind")
			"equal" (cons (car bounds) (scan_plan_exact_prefix (cdr bounds)))
			"range" (list (car bounds))
			_ '()))))

/* Only a direct scalar comparison can certify the native strict reader.
A merged lower bound already excludes the NULL prefix. */
(define scan_plan_strict_upper (lambda (boundary)
	(and (boundary "strict_upper") (not (boundary "lower_set")) (nil? (boundary "order")))))

(define scan_plan_boundary_covers (lambda (have want)
	(and (reduce '("kind" "column" "collation" "null_safe")
		(lambda (same key) (and same (equal? (have key) (want key)))) true)
		/* Generic upper intervals include NULL-first keys. */
		(or (not (equal? (want "kind") "range")) (want "lower_set") (have "lower_set")
			(scan_plan_strict_upper have))
		(or (not (want "lower_set"))
			(and (have "lower_set") (expression_equal? (have "lower") (want "lower"))
				(equal? (have "lower_inclusive") (want "lower_inclusive"))))
		(or (not (want "upper_set"))
			(and (have "upper_set") (expression_equal? (have "upper") (want "upper"))
				(equal? (have "upper_inclusive") (want "upper_inclusive")))))))

(define scan_plan_prune (lambda (expr params columns covered)
	(match expr
		(cons (quote and) children)
		(begin
			(define remaining (filter (map children (lambda (child) (scan_plan_prune child params columns covered)))
				(lambda (child) (not (scan_plan_true child)))))
			(match remaining '() true '(only) only _ (cons (quote and) remaining)))
		_ (begin
			(define want (scan_plan_comparison expr params columns))
			(if (and (not (nil? want)) (not (want "retain_residual"))
				(or (not (want "null_safe")) (expression_equal? (car expr) (quote equal?))
					(and (not (nil? (want "lower"))) (not (list? (want "lower"))) (not (symbol? (want "lower")))))
				(reduce covered (lambda (found have) (or found (scan_plan_boundary_covers have want))) false))
				true expr)))))

(define scan_plan_pack (lambda (bounds values)
	(if (equal? bounds '()) (list '() values)
		(begin
			(define boundary (car bounds))
			(define lower_slot (if (boundary "lower_set") (count values) -1))
			(define lower_values (if (boundary "lower_set") (merge values (list (boundary "lower"))) values))
			(define upper_slot (if (boundary "upper_set")
				(if (equal? (boundary "kind") "range") (count lower_values) lower_slot) -1))
			(define upper_values (if (and (boundary "upper_set") (equal? (boundary "kind") "range"))
				(merge lower_values (list (boundary "upper"))) lower_values))
			(define mapper_slot (if (nil? (boundary "mapper")) -1 (count upper_values)))
			(define next_values (if (nil? (boundary "mapper")) upper_values
				(merge upper_values (list (list (quote compile_scan_computed_index) (boundary "mapper")
					(list (quote quote) (boundary "map_columns")))))))
			(define packed (if (nil? (boundary "order"))
				((if (scan_plan_strict_upper boundary) scan_comparison_boundary scan_boundary)
					(boundary "kind") (boundary "column") lower_slot upper_slot
					(boundary "lower_inclusive") (boundary "upper_inclusive") (boundary "collation") (boundary "null_safe")
					mapper_slot (boundary "map_columns"))
				(scan_boundary (boundary "kind") (boundary "column") lower_slot upper_slot
					(boundary "lower_inclusive") (boundary "upper_inclusive") (boundary "collation") (boundary "null_safe")
					mapper_slot (boundary "map_columns") (boundary "order") (boundary "order_metadata") false)))
			(match (scan_plan_pack (cdr bounds) next_values) '(tail bindings)
				(list (cons packed tail) bindings))))))

/* Return schema, value expressions, residual columns and residual lambda as
one compilation result. All consumers share the same boundary/coverage proof. */
(define scan_plan_param_column (lambda (expr params columns)
	(begin
		(define matches (filter (produceN (count params)) (lambda (idx) (expression_equal? expr (nth params idx)))))
		(if (equal? matches '()) nil (nth columns (car matches))))))

(define scan_plan_feedback_visit (lambda (expr params columns state binding_profile)
	(begin
		/* The abstract profile permits complete bindable leaves and keeps
		unproved value/head representations potential without inspecting them.
		It never binds, evaluates, normalizes recursively or emits a key. */
		(if (or (nil? binding_profile) (and (string? binding_profile) (expression_equal? binding_profile "planner-session-values"))) true
			(error "unsupported scan feedback binding profile"))
		(if (nil? state) nil
			(match state '(parts bindings nodes)
				(if (>= nodes 64) nil
					(begin
						(define column (scan_plan_param_column expr params columns))
						(if (not (nil? column))
							(if (regexp_test column "^[.$#]") nil
								(list (merge parts (list (concat "column:" (json_encode column)))) bindings (+ nodes 1)))
							(if (or (nil? expr) (expression_equal? expr true) (expression_equal? expr false) (number? expr) (string? expr))
								(list (merge parts (list (count bindings))) (merge bindings (list expr)) (+ nodes 1))
								(match expr
									((quote optimize) inner) (scan_plan_feedback_visit inner params columns (list parts bindings (+ nodes 1)) binding_profile)
									((quote quote) value)
									(if (or (nil? value) (expression_equal? value true) (expression_equal? value false) (number? value) (string? value))
										(scan_plan_feedback_visit value params columns (list parts bindings (+ nodes 1)) binding_profile)
										(if (and (and (string? binding_profile) (expression_equal? binding_profile "planner-session-values"))
											(not (symbol? value)) (not (list? value)))
											(list parts bindings (+ nodes 1)) nil))
									((quote session) (string? _))
									(list (merge parts (list (count bindings))) (merge bindings (list expr)) (+ nodes 1))
									((quote session) _key)
									(if (and (string? binding_profile) (expression_equal? binding_profile "planner-session-values"))
										(list (merge parts (list (count bindings))) (merge bindings (list expr)) (+ nodes 1)) nil)
									((quote session_globalvar) _key)
									(if (and (string? binding_profile) (expression_equal? binding_profile "planner-session-values"))
										(list (merge parts (list (count bindings))) (merge bindings (list expr)) (+ nodes 1)) nil)
									(cons head args)
									(if (and (and (string? binding_profile) (expression_equal? binding_profile "planner-session-values")) (not (symbol? head)))
										(list parts bindings (+ nodes 1))
										(if (has? (list (quote equal?) (quote equal??) (quote =) (quote <) (quote <=) (quote >) (quote >=)
											(quote strlike) (quote nil?) (quote not) (quote sql_not) (quote and) (quote or) (quote mod)
											(quote +) (quote -) (quote *) (quote /) (quote concat) (quote strlen) (quote coalesceNil)
											(quote if) (quote floor) (quote ceil)) head)
											(match (reduce args (lambda (result arg) (scan_plan_feedback_visit arg params columns result binding_profile))
												(list (merge parts (list (concat "(" head))) bindings (+ nodes 1)))
												'(tokens values size) (list (merge tokens (list ")")) values size)
												_ nil)
											nil))
									_ (if (and (and (string? binding_profile) (expression_equal? binding_profile "planner-session-values")) (not (symbol? expr)))
										(list parts bindings (+ nodes 1)) nil)))))))))))

/* Necessary, not sufficient, feedback eligibility before session substitution.
Reuse the actual bounded codec visitor directly; do not enter scan_plan_uses,
which is a generic walk. Unproved formal/column layouts retain the complete old
path. A true result never substitutes for the actual bound key/guard producer. */
(define scan_plan_feedback_possible? (lambda (columns callback binding_profile) (begin
	(if (and (string? binding_profile) (expression_equal? binding_profile "planner-session-values")) true
		(error "unsupported scan feedback binding profile"))
	/* No expression_syntax/scan_plan_lambda/scan_plan_columns here: those
	owners recursively normalize retained metadata before the codec sees it.
	Only raw slice layouts with bounded scalar formals/columns are proved. */
	(if (not (and (list? callback) (list? columns))) true
		(match callback
			((quote lambda) params body)
			(if (not (list? params)) true
				(if (not (and (<= (count params) 64) (<= (count columns) 64)
					(equal? (count params) (count columns)))) true
					(if (not (and
						(reduce params (lambda (valid param) (and valid (symbol? param))) true)
						(reduce columns (lambda (valid column) (and valid (string? column))) true))) true
						/* The binder walks formals too. These exact whole-list
						leaf shapes can replace the parameter list itself. */
						(if (match params
							((quote session) _key) true
							((quote session_globalvar) _key) true
							_ false) true
							(not (nil? (scan_plan_feedback_visit body params columns (list '() '() 0) binding_profile)))))))
			_ true)))))


(define scan_plan_feedback (lambda (params columns body values)
	(if (not (scan_plan_uses body params)) (list nil values)
		(match (scan_plan_feedback_visit body params columns (list '() values 0) nil)
			'(parts bindings _nodes)
			(begin
				(define like_info (match body
					(cons (quote strlike) args)
					(if (and (>= (count args) 2) (<= (count args) 4)
						(or (equal? (count args) 2) (string? (nth args 2)))
						(or (< (count args) 4) (string? (nth args 3))))
						(begin
							(define column (scan_plan_param_column (car args) params columns))
							(if (nil? column) nil (list column (if (equal? (count args) 2) "" (nth args 2))
								(if (equal? (count args) 4) (nth args 3) "\\")))) nil)
					_ nil))
				(define slots (filter parts (lambda (part) (int? part))))
				(define prior (match body
					'(head _ _) (if (has? (list (quote <) (quote <=) (quote >) (quote >=)) head) (/ 1 3) 0.1)
					_ 0.1))
				(define spec (list parts (if (or (nil? like_info) (equal? slots '())) -1 (car slots))
					(if (nil? like_info) "" (concat (json_encode (car like_info)) ":" (json_encode (cadr like_info)) ":" (json_encode (nth like_info 2)))) prior))
				(list (scan_feedback_key spec bindings) bindings))
			_ (list nil values)))))

/* Preserve the original filter inputs as static dependency metadata before
pruning. These columns belong to cache registration, not residual readers: an
index-enforced predicate must stay a dependency without being evaluated twice. */
(define scan_plan_compile_filter (lambda (column_expr filter_expr)
	(begin
		(define columns (scan_plan_columns column_expr))
		(define callback (scan_plan_lambda filter_expr))
		(if (or (nil? columns) (nil? callback) (not (equal? (count columns) (count (car callback)))))
			(list '() '() column_expr filter_expr nil)
			(match callback '(params body)
				(begin
					(define bounds (sort (coalesceNil (scan_plan_collect body params columns '()) '()) scan_plan_boundary_order))
					(define residual (scan_plan_prune body params columns (scan_plan_exact_prefix bounds)))
					/* No bounds means the original callback survives unchanged. Otherwise
					index its unquoted symbols once, preserving input order and repeated slots. */
					(define used (if (equal? bounds '()) '()
						(begin
							(define slots (produceN (count params)))
							(if (and (> (count params) 1) (reduce params (lambda (ok param) (and ok (symbol? param))) true))
								(begin
									(define referenced (make_structural_index (queryplan_code_symbols residual) '()))
									(filter slots (lambda (idx) (not (nil? (referenced (nth params idx)))))))
								(filter slots (lambda (idx) (scan_plan_uses residual (list (nth params idx)))))))))
					(define remaining_columns (if (equal? bounds '()) column_expr
						(list (quote quote) (map used (lambda (idx) (nth columns idx))))))
					(define remaining_filter (if (equal? bounds '()) filter_expr
						(list (quote lambda) (map used (lambda (idx) (nth params idx))) residual)))
					(define mapped (filter bounds (lambda (boundary) (not (nil? (boundary "mapper"))))))
					(match (scan_plan_pack bounds '()) '(packed values)
						(match (scan_plan_feedback params columns body values) '(feedback bindings)
							(list (scan_access_schema packed (if (equal? mapped '()) '() ((car mapped) "map_columns"))
								feedback (scan_plan_covered remaining_filter) columns)
								bindings remaining_columns remaining_filter
								(scan_plan_conditional_point columns params body bounds packed feedback (count bindings)))))))))))

/* The returned expression is evaluated by the caller, so references to its
lexical bindings never escape into the compiler's environment. With bind_values
false, evaluating this expression returns the binding ASTs as data for guards
that will read the executing request later. */
(define compile_scan_access (lambda arguments
	(match arguments (merge '(columns callback) options)
		(begin
			(define feedback_only (and (not (equal? options '())) (car options)))
			(define compiled (if feedback_only
				(match (scan_plan_lambda callback)
					'(params body) (match (scan_plan_feedback params (scan_plan_columns columns) body '()) '(feedback values)
						(list (scan_access_schema '() '() feedback false) values))
					_ (list '() '()))
				(scan_plan_compile_filter columns callback)))
			(list (quote list) (list (quote quote) (scan_access_cover (car compiled) false))
				(if (and (> (count options) 1) (not (cadr options)))
					(list (quote quote) (cadr compiled)) (scan_plan_values (cadr compiled))))))))

(define scan_plan_compile_multi (lambda (columns filters shift)
	(if (equal? columns '()) (list '() '() '() '())
		(match (scan_plan_compile_filter (car columns) (car filters)) '(schema values residual_columns residual _point)
			(match (scan_plan_compile_multi (cdr columns) (cdr filters) (+ shift (count values)))
				'(schemas bindings column_lists callbacks)
				(list (cons (scan_access_shift schema shift) schemas) (merge values bindings)
					(cons (if (nil? (scan_plan_columns residual_columns)) residual_columns
						(list (quote quote) (scan_plan_columns residual_columns))) column_lists)
					(cons residual callbacks)))))))

/* Mutable initial states are constructed at the reducer boundary, once per
shard/combiner, rather than shared by the enclosing scan invocation. Scalar
literals keep their existing direct representation (including additive plans). */
(define scan_plan_initializer (lambda (expr)
	(if (and (list? expr) (not (empty_list? expr)) (not (expression_equal? (car expr) (quote lambda))))
		(list (quote lambda) '() expr)
		expr)))

/* A scan owns the visibility context of its source lookup too. In particular,
shared computed recipes scan with nil; binding their table to the outer request
would retain that request in a reusable column and rebuild its callable on reuse.
Only source constructors are visited; quoted rows and preparation code stay data
or keep their own invocation context. */
(define scan_plan_source_with_tx (lambda (source tx) (match source
	(cons head args)
	(if (and (or (expression_equal? head 'table) (expression_equal? head table))
		(or (equal? (count args) 4) (equal? (count args) 5)))
		(append (slice source 0 5) tx)
		(or (expression_equal? head 'list) (expression_equal? head list))
		(cons head (map args (lambda (item) (scan_plan_source_with_tx item tx))))
		(and (or (expression_equal? head '!begin) (expression_equal? head 'begin))
			(not (empty_list? args)))
		(append (slice source 0 (- (count source) 1))
			(scan_plan_source_with_tx (nth source (- (count source) 1)) tx))
		source)
	_ source)))

/* A conditional point is only a candidate, never filter coverage. Keep the
original callback and its column dependencies. Only a direct column and one
immutable outer slot may be read before the first row. */
(define scan_plan_conditional_point (lambda (columns params body bounds packed feedback offset) (begin
	/* A generated group lookup may still contain the initial TRUE
	conjunct before simplification. Ignore identities for recognition
	only. Keep the complete predicate for evaluation and dependencies. */
	(define term (match body
		(cons (quote and) terms)
		(if (has? params 'and) nil
			(equal? bounds '())
			(match (filter terms (lambda (item) (not (scan_plan_true item))))
				'(only) only _ nil)
			(and (equal? (count bounds) 1)
				(equal? ((car bounds) "kind") "range") (nil? ((car bounds) "mapper")))
			(find terms (lambda (item) (match item (cons (quote if) _) true _ false)) nil) nil)
		_ body))
	(match term
		'((quote if) '((quote nil?) '((quote outer) 1 slot)) '((quote nil?) key) comparison)
		(begin
			(define column (scan_plan_param_column key params columns))
			(define point (match comparison
				'((quote equal??) operand value) (list 'equal?? operand value nil)
				'((quote equal_collate) operand value (string? name))
				(list 'equal_collate operand value (if (regexp_test name "_ci") "unicode-simple-fold" "unicode-string"))
				_ nil))
			(if (nil? point) nil
				(match point '(operator test_key test_value relation)
					(if (and (symbol? slot) (not (nil? column)) (not (regexp_test column "^[#$]"))
						(not (has? params 'nil?)) (not (has? params operator))
						(or (equal? bounds '()) (not (equal? column ((car bounds) "column"))))
						(expression_equal? key test_key)
						(expression_equal? (list 'outer 1 slot) test_value))
						(begin
							(define boundary (if (nil? relation)
								(scan_boundary "equal" column offset offset true true "" true -1 '())
								(scan_boundary "equal" column offset offset true true relation true -1 '()
									(collate relation false) (concat relation ":asc") false)))
							(list column slot (scan_access_schema (cons boundary packed) '() feedback false columns) operator))
						nil))))
		_ nil))))

/* The comparison has already been selected by the SQL compiler. Only
choose an index if native storage enforces its representation. CHAR and
VARCHAR with a positive width sanitize every non-NULL input to text. */
(define scan_point_compatible? (lambda (handle column value null_test equality collated)
	(and (identical? null_test nil?) (identical? equality (if collated equal_collate equal??))
		(or (nil? value) (and (if collated (string? value) (int? value)) (not (nil? handle))
			(begin
				(define decl (show handle "column" column false))
				(and (not (nil? decl))
					(begin
						(define typ (toUpper (coalesceNil (decl "RawType") "")))
						(if collated
							(and (contains? '("CHAR" "VARCHAR") typ)
								(not (empty_list? (decl "Dimensions"))) (> (car (decl "Dimensions")) 0))
							(contains? '("INT" "INTEGER" "BIGINT" "SMALLINT" "TINYINT" "MEDIUMINT") typ))))))))))

/* Evaluate the original operands in their original lexical environment.
Only the access schema and its bindings vary. The fallback keeps the scan's
ordinary feedback and the exact predicate, even if a callable is shadowed. */
(define scan_plan_bind_point (lambda (plan column slot access comparator)
	(begin
		(define operands (cdr plan))
		(define args (map (produceN (count operands)) (lambda (i) (symbol (concat "__scan_input_" i)))))
		(define ok (list 'scan_point_compatible? (cadr args) column '__point '__null_test '__equality (equal? comparator 'equal_collate)))
		(define body (cons (car plan) (merge (list (list (car args) (cadr args)
			(list 'if '__eligible (list 'quote access) (nth args 2))
			(list 'if '__eligible (list 'append (nth args 3) '__point) (nth args 3))) (slice args 4 (count args))))))
		(cons (list 'lambda (append args '__point '__null_test '__equality)
			(list '!begin (list 'define '__eligible ok) body))
			(append operands slot 'nil? comparator)))))

(define compile_scan_plan (lambda arguments
	(if (< (count arguments) 5) (error "compile_scan_plan expects an operator, transaction, source, filter columns, and filter callback")
		/* The arity check proves the entire fixed prefix. Bind its tail
		as a list view using the native cons pattern, without copying it. */
		(match arguments (cons operator (cons tx (cons source (cons columns (cons filter rest)))))
			(begin
				/* Native relation lookup and row access consume the same explicit
				transaction. Persistent computed callbacks deliberately scan nil;
				they must not capture the request which initialized the column. */
				(define source (scan_plan_source_with_tx source tx))
				(define static (scan_plan_list columns))
				(define initializer_index (match operator
					(quote scan) 2 (quote scan_order) 7
					(quote scan_order_multi) 9 (quote scan_join_order) 10
					(quote scan_order_batch_accept) 8 _ -1))
				(define rest (mapIndex rest (lambda (i expr)
					(if (equal? i initializer_index) (scan_plan_initializer expr) expr))))
				(if (scan_access_schema? static)
					(cons operator (merge (list tx source
						(list (quote quote) (scan_access_cover static (and (not (equal? operator (quote scan_order_batch_accept)))
							(and (> (count rest) 1) (scan_plan_covered (cadr rest)))))) filter) rest))
					(if (and (list? static) (not (equal? static '())) (scan_access_schema? (scan_plan_list (car static))))
						(cons operator (merge (list tx source columns filter) rest))
						(if (has? (list (quote scan_order_multi) (quote scan_join_order)) operator)
							(begin
								(define filters (scan_plan_list filter))
								(if (or (nil? static) (nil? filters) (not (equal? (count static) (count filters))))
									(error "compile_scan_plan expects matching static multi-scan filters")
									(match (scan_plan_compile_multi static filters 0) '(schemas values residual_columns residuals)
										(cons operator (merge (list tx source (list (quote quote) schemas) (scan_plan_values values)
											(cons (quote list) residual_columns) (cons (quote list) residuals)) rest)))))
							(if (not (has? (list (quote scan) (quote scan_order) (quote scan_recset) (quote scan_recmap) (quote scan_exists)
								(quote scan_selectivity_estimate) (quote scan_order_batch_accept)) operator))
								(error "compile_scan_plan received unsupported operator " operator)
								(match (scan_plan_compile_filter columns filter) '(schema values residual_columns residual point)
									(begin
										(define mutates (and (equal? operator (quote scan)) (scan_plan_mutates (car rest))))
										/* Batch candidates consume only necessary access bounds. The complete
										predicate stays in rest's batch filter, including every residual.
										Do not mark its candidate scan as covering that predicate. */
										(if (equal? operator (quote scan_order_batch_accept))
											(cons operator (merge (list tx source
												(list (quote quote) (scan_access_cover schema false)) (scan_plan_values values)) rest))
											(begin
												(define plan (cons operator (merge (list tx source (if (equal? schema '()) schema (list (quote quote) schema))
													(scan_plan_values values) (if mutates columns residual_columns) (if mutates filter residual)) rest)))
												(if (and (not mutates) (list? source) (not (equal? source '()))
													(expression_equal? (car source) 'table) (not (nil? static)))
													(match point
														'(column slot access comparator) (scan_plan_bind_point plan column slot access comparator)
														_ plan)
													plan))))))))))))))
