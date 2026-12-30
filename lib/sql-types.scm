/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

/* SQL type and collation resolution.

MemCP is dynamically typed: the default type is "any" and the default collation
is nil (no text-ordering constraint). Most expressions keep both. Stronger
assertions are derived only where an operation guarantees a result type
(arithmetic on known numerics, CAST, comparisons, function contracts) or where a
resolved column carries catalog metadata.

Resolution runs bottom-up in the SQL binding scope, producing a (FORMULA TYPE COLLATION) descriptor per expression. The
FORMULA slot is scalar SQL IR. Completed operations may retain the common
compile-time contract node until their existing bound scalar emission owner;
no sql_typed_value / sql_collation wrappers reach executable code.
TYPE/COLLATION are consumed on the spot (collate
callback selection for comparisons, ORDER BY, GROUP BY, DISTINCT) or recorded in
the query block's result-types fact for the wire/PDO result contract. Nothing
type-related survives into the executable plan.

A descriptor is (FORMULA TYPE COLLATION):
- TYPE: uppercase SQL type name, or (NAME DIMENSIONS) for a declared sized
datatype. "any" means the SQL frontend has no stronger contract.
- COLLATION: nil, or a (NAME COERCIBILITY) pair. Lower coercibility wins:
0 = explicit COLLATE, 2 = column, 4 = literal, 5 = numeric/ignorable. */

(define sql_info (lambda (formula type collation) (list formula type collation)))
/* SQL NULL uses a protected call node while parsing and logical rewrites.
Only this compile-time scalar boundary lowers that exact literal to a native
value before asking the generic optimizer to prove constantness. Quoted data
and callable heads keep their identity; residual effects remain unfolderable. */
(define sql_constant_formula (lambda (expression)
	(if (logical_sql_null_literal? expression) nil (match expression
		((symbol quote) _value) expression
		(cons (symbol lambda) _body) expression
		(cons head arguments) (cons head (map arguments sql_constant_formula))
		_ expression))))
(define sql_constant_value (lambda (expression)
	(tryfold (sql_constant_formula expression))))

(define sql_info_formula car)
(define sql_info_datatype cadr)
(define sql_datatype_name (lambda (type)
	(match type '(name _dimensions) name _ type)))
(define sql_info_type (lambda (info) (sql_datatype_name (sql_info_datatype info))))
(define sql_info_dimensions (lambda (info)
	(match (sql_info_datatype info) '(_name dimensions) dimensions _ '())))
(define sql_info_collation (lambda (info) (nth info 2)))

/* SQL declarations, including DECIMAL precision/scale, are compile-time data
inside the TYPE slot. Operators consume and produce these same contracts;
output formatting never re-reads declarations or guesses from runtime values. */
/* Rounding a plain integral carrier at nonnegative scale is an identity.
Keep that exact arithmetic path before the floating primitive sees the value;
the SQL declaration has already selected the scale at compilation. */
(define sql_decimal_value (lambda (value scale)
	(if (and (>= scale 0) (int? value)) value (sql_decimal_output value scale))))

(define sql_info_decimal_scale (lambda (info)
	(if (and (has? '("DECIMAL" "NUMERIC") (sql_info_type info))
		(> (count (sql_info_dimensions info)) 1))
		(nth (sql_info_dimensions info) 1) nil)))
(define sql_decimal_result_datatype (lambda (type infos)
	(if (not (has? '("DECIMAL" "NUMERIC") type)) type
		(begin
			(define dimensions (map (filter infos (lambda (info)
				(not (nil? (sql_info_decimal_scale info))))) sql_info_dimensions))
			(if (empty_list? dimensions) type
				(list type (list
					(reduce dimensions (lambda (best dims) (max best (car dims))) 0)
					(reduce dimensions (lambda (best dims) (max best (cadr dims))) 0))))))))

/* ---- type predicates ---- */

(define sql_text_type? (lambda (type)
	(has? '("CHAR" "VARCHAR" "NCHAR" "NVARCHAR" "NTEXT" "TEXT" "TINYTEXT" "MEDIUMTEXT" "LONGTEXT"
		"ENUM" "SET" "BINARY" "VARBINARY" "BLOB" "TINYBLOB" "MEDIUMBLOB" "LONGBLOB") type)))

(define sql_numeric_type? (lambda (type)
	(has? '("BOOL" "BOOLEAN" "BIT" "INT" "INTEGER" "BIGINT" "SMALLINT" "TINYINT"
		"MEDIUMINT" "DECIMAL" "NUMERIC" "FLOAT" "DOUBLE" "REAL") type)))

(define sql_temporal_type? (lambda (type)
	(has? '("DATE" "DATETIME" "TIMESTAMP" "TIME" "YEAR") type)))

/* ---- collation coercion ---- */

(define sql_collation_name (lambda (info)
	(if (nil? (sql_info_collation info)) "bin" (car (sql_info_collation info)))))

/* Keep declared collation names in SQL metadata. BIN2 character order
compares code points, so select the existing ordinal text relation before
emitting the order or range expression. */
(define sql_character_order (lambda (name descending)
	(collate (if (or (equal?? name "Latin1_General_BIN2") (equal?? name "Latin1_General_100_BIN2"))
		"unicode-string" name) descending)))

/* The same declared binary-name rule owns merge precedence and aggregate
comparison selection. No runtime scalar representation selects a collation. */
(define sql_binary_collation_name? (lambda (name)
	(or (has? '("bin" "binary" "utf8" "utf8mb4") name) (strlike name "%_bin"))))

/* MySQL collation coercion. nil is maximally ignorable and never wins. Equal
coercibility with different names is an error unless one side is a bytewise or
unicode alias. Returns nil or a (NAME COERCIBILITY) pair. */
(define sql_merge_collation (lambda (a b)
	(if (nil? a) b (if (nil? b) a
		(if (equal? (car a) (car b)) (list (car a) (min (cadr a) (cadr b)))
			(if (< (cadr a) (cadr b)) a (if (> (cadr a) (cadr b)) b
				(if (equal? (cadr a) 0) (error "Illegal mix of explicit collations")
					(if (sql_binary_collation_name? (car a)) a
						(if (sql_binary_collation_name? (car b)) b
							(error "Illegal mix of collations")))))))))))

/* ---- type merge for CASE / COALESCE / UNION branches ---- */

(define sql_merge_type (lambda (ta tb)
	(if (equal? ta "NULL") tb
		(if (equal? tb "NULL") ta
			(if (equal? ta "any") "any"
				(if (equal? tb "any") "any"
					(if (equal? ta tb) ta
						(if (or (sql_text_type? ta) (sql_text_type? tb)) "VARCHAR"
							(if (or (equal? ta "DOUBLE") (equal? tb "DOUBLE")) "DOUBLE"
								(if (and (sql_numeric_type? ta) (sql_numeric_type? tb)) "DECIMAL" "VARCHAR"))))))))))

(define sql_merge_info (lambda (a b)
	(begin
		(define type (sql_merge_type (sql_info_type a) (sql_info_type b)))
		(sql_info nil
			(if (has? '("DECIMAL" "NUMERIC") type)
				(sql_decimal_result_datatype type (list a b)) type)
			(sql_merge_collation (sql_info_collation a) (sql_info_collation b))))))
(define sql_merge_infos (lambda (infos)
	(reduce infos sql_merge_info (sql_info nil "NULL" nil))))

/* ---- arithmetic type fusion ---- */

/* Result type for a binary +,-,*,/,%,DIV. Unknown in, unknown out: any "any"
operand yields "any" so the runtime keeps its dynamic coercion. Division widens
to DECIMAL (MySQL). Temporal/mixed arithmetic stays "any" for now. */
(define sql_type_fuse_arith (lambda (op a b)
	(if (or (equal? a "any") (equal? b "any")) "any"
		(if (equal? a "NULL") "NULL"
			(if (equal? b "NULL") "NULL"
				(if (and (sql_numeric_type? a) (sql_numeric_type? b))
					(if (or (equal? op "divide") (equal? op "/")) "DECIMAL"
						(if (or (equal? a "DOUBLE") (equal? b "DOUBLE") (equal? a "REAL") (equal? b "REAL") (equal? a "FLOAT") (equal? b "FLOAT")) "DOUBLE"
							(if (or (equal? a "DECIMAL") (equal? b "DECIMAL") (equal? a "NUMERIC") (equal? b "NUMERIC")) "DECIMAL"
								"BIGINT")))
					"any"))))))

/* Static type of a scalar literal already produced by a leaf rule. */
(define sql_type_of_literal (lambda (v)
	(if (nil? v) "NULL"
		(if (string? v) "VARCHAR"
			/* These are parser AST terminals, not runtime column values. Scalar
			equality also equates numeric zero/one with booleans; syntax identity
			must keep the frontend's numeric terminal contract intact. */
			(if (or (expression_equal? v true) (expression_equal? v false)) "BOOLEAN"
				(if (number? v) (if (equal? v (floor v)) "BIGINT" "DOUBLE")
					"any"))))))

/* Type of a request-local bind value (positional ? / @var). Recorded as a plan
cache guard by the caller; no captured value enters the result contract. */
(define sql_runtime_value_type (lambda (value)
	(if (nil? value) "NULL"
		(if (int? value) "BIGINT"
			(if (number? value) "DOUBLE"
				(if (string? value) "VARCHAR"
					(if (or (equal? value true) (equal? value false)) "BOOLEAN" "any")))))))

/* Only unconverted SQL equality has this identity. The two arguments
are evaluated once even when both are NULL. */
(define sql_not_distinct (lambda (a b)
	(if (nil? a) (nil? b) (nil? b) false (equal?? a b))))

/* ---- function return contracts ----

Each entry is (HEAD TYPE MODE):
- "fixed"  : result TYPE regardless of arguments
- "first"  : result TYPE, collation inherited from the first argument
- "text"   : result TYPE, collation merged from all arguments
- "merge"  : result type and collation merged from all arguments (COALESCE, …)
- "case"   : like "merge" but over the value arms only (IF/searched CASE) */

(define sql_core_function_rules (list
	/* Frontend text conversion owns its return type and inherits the input's
	declared collation. Neither comes from the converted runtime value. */
	(list (quote tsql_cast_text) "VARCHAR" "first")
	(list (quote sql_compare) "BOOLEAN" "fixed")
	(list (quote count) "BIGINT" "fixed")
	(list (quote if) "NULL" "case")
	(list if "NULL" "case")
	(list (quote coalesceNil) "NULL" "merge")
	(list coalesceNil "NULL" "merge")
	(list (quote coalesce) "NULL" "merge")
	(list coalesce "NULL" "merge")
	(list (quote min) "NULL" "merge")
	(list min "NULL" "merge")
	(list (quote max) "NULL" "merge")
	(list max "NULL" "merge")
	(list (quote sql_concat) "VARCHAR" "text")
	(list sql_concat "VARCHAR" "text")
	(list (quote concat) "VARCHAR" "text")
	(list concat "VARCHAR" "text")
	(list (quote sql_substr) "VARCHAR" "first")
	(list sql_substr "VARCHAR" "first")
	(list (quote sql_trim) "VARCHAR" "first")
	(list sql_trim "VARCHAR" "first")
	(list (quote sql_ltrim) "VARCHAR" "first")
	(list sql_ltrim "VARCHAR" "first")
	(list (quote sql_rtrim) "VARCHAR" "first")
	(list sql_rtrim "VARCHAR" "first")
	(list (quote toUpper) "VARCHAR" "first")
	(list toUpper "VARCHAR" "first")
	(list (quote toLower) "VARCHAR" "first")
	(list toLower "VARCHAR" "first")
	(list (quote replace) "VARCHAR" "first")
	(list replace "VARCHAR" "first")
	(list (quote substr) "VARCHAR" "first")
	(list substr "VARCHAR" "first")
	(list (quote string_repeat) "VARCHAR" "first")
	(list string_repeat "VARCHAR" "first")
	(list (quote simplify) "DOUBLE" "fixed")
	(list simplify "DOUBLE" "fixed")
	(list (quote floor) "DOUBLE" "fixed")
	(list floor "DOUBLE" "fixed")
	(list (quote ceil) "DOUBLE" "fixed")
	(list ceil "DOUBLE" "fixed")
	(list (quote round) "DOUBLE" "fixed")
	(list round "DOUBLE" "fixed")
	(list (quote sqrt) "DOUBLE" "fixed")
	(list sqrt "DOUBLE" "fixed")
	(list (quote sql_abs) "DOUBLE" "fixed")
	(list sql_abs "DOUBLE" "fixed")
	(list (quote sql_rand) "DOUBLE" "fixed")
	(list sql_rand "DOUBLE" "fixed")
	(list (quote strlen) "BIGINT" "fixed")
	(list strlen "BIGINT" "fixed")
	(list (quote intdiv) "BIGINT" "fixed")
	(list intdiv "BIGINT" "fixed")
	(list (quote count_distinct) "BIGINT" "fixed")
	(list count_distinct "BIGINT" "fixed")
	(list (quote datediff) "BIGINT" "fixed")
	(list datediff "BIGINT" "fixed")
	(list (quote timestampdiff) "BIGINT" "fixed")
	(list timestampdiff "BIGINT" "fixed")
	(list (quote equal??) "BOOLEAN" "fixed")
	(list equal?? "BOOLEAN" "fixed")
	(list (quote equal?) "BOOLEAN" "fixed")
	(list equal? "BOOLEAN" "fixed")
	(list (quote <) "BOOLEAN" "fixed")
	(list < "BOOLEAN" "fixed")
	(list (quote >) "BOOLEAN" "fixed")
	(list > "BOOLEAN" "fixed")
	(list (quote <=) "BOOLEAN" "fixed")
	(list <= "BOOLEAN" "fixed")
	(list (quote >=) "BOOLEAN" "fixed")
	(list >= "BOOLEAN" "fixed")
	(list (quote sql_not_distinct) "BOOLEAN" "fixed")
	(list sql_not_distinct "BOOLEAN" "fixed")
	(list (quote sql_not) "BOOLEAN" "fixed")
	(list sql_not "BOOLEAN" "fixed")
	(list (quote not) "BOOLEAN" "fixed")
	(list not "BOOLEAN" "fixed")
	(list (quote nil?) "BOOLEAN" "fixed")
	(list nil? "BOOLEAN" "fixed")
	(list (quote and) "BOOLEAN" "fixed")
	(list and "BOOLEAN" "fixed")
	(list (quote or) "BOOLEAN" "fixed")
	(list or "BOOLEAN" "fixed")
	(list (quote text_search_score) "DOUBLE" "fixed")
	(list (quote strlike) "BOOLEAN" "fixed")
	(list strlike "BOOLEAN" "fixed")
	(list (quote equal_collate) "BOOLEAN" "fixed")
	(list equal_collate "BOOLEAN" "fixed")
	(list (quote notequal_collate) "BOOLEAN" "fixed")
	(list notequal_collate "BOOLEAN" "fixed")
	(list (quote now) "TIMESTAMP" "fixed")
	(list now "TIMESTAMP" "fixed")
	(list (quote current_date) "DATE" "fixed")
	(list current_date "DATE" "fixed")
	(list (quote date_trunc_day) "DATE" "fixed")
	(list date_trunc_day "DATE" "fixed")
	(list (quote from_unixtime) "DATETIME" "fixed")
	(list from_unixtime "DATETIME" "fixed")
	(list (quote sql_temporal_output) "VARCHAR" "fixed")
	(list sql_temporal_output "VARCHAR" "fixed")
	(list (quote sql_avg_divide) "DECIMAL" "fixed")
))

(define sql_extra_function_names (list
	(list "ABS" "DOUBLE" "fixed") (list "CEIL" "DOUBLE" "fixed") (list "CEILING" "DOUBLE" "fixed")
	(list "CHAR_LENGTH" "BIGINT" "fixed") (list "CHARACTER_LENGTH" "BIGINT" "fixed")
	(list "CONNECTION_ID" "BIGINT" "fixed") (list "CONVERT_TZ" "DATETIME" "fixed")
	(list "CURRENT_DATE" "DATE" "fixed") (list "CURRENT_TIMESTAMP" "TIMESTAMP" "fixed")
	(list "CURRENT_USER" "VARCHAR" "fixed") (list "DATABASE" "VARCHAR" "fixed")
	(list "DATE" "DATE" "fixed") (list "DATEDIFF" "BIGINT" "fixed") (list "DATE_FORMAT" "VARCHAR" "fixed")
	(list "DAY" "BIGINT" "fixed") (list "DAYOFMONTH" "BIGINT" "fixed") (list "DAYOFWEEK" "BIGINT" "fixed")
	(list "FLOOR" "DOUBLE" "fixed") (list "FROM_UNIXTIME" "DATETIME" "fixed")
	(list "GREATEST" "VARCHAR" "merge") (list "HOUR" "BIGINT" "fixed") (list "ISNULL" "BIGINT" "fixed")
	(list "JSON_EXTRACT" "VARCHAR" "fixed") (list "JSON_UNQUOTE" "VARCHAR" "fixed")
	(list "JSON_LENGTH" "BIGINT" "fixed") (list "JSON_VALUE" "VARCHAR" "fixed")
	(list "LEAST" "VARCHAR" "merge") (list "LENGTH" "BIGINT" "fixed") (list "LOWER" "VARCHAR" "first")
	(list "MINUTE" "BIGINT" "fixed") (list "MONTH" "BIGINT" "fixed") (list "NOW" "TIMESTAMP" "fixed")
	(list "PASSWORD" "VARCHAR" "fixed") (list "QUARTER" "BIGINT" "fixed") (list "RAND" "DOUBLE" "fixed")
	(list "RANDOM" "DOUBLE" "fixed") (list "REGEXP_REPLACE" "VARCHAR" "first")
	(list "REGEXP_SUBSTR" "VARCHAR" "first") (list "REPEAT" "VARCHAR" "first") (list "REPLACE" "VARCHAR" "first")
	(list "ROUND" "DOUBLE" "fixed") (list "SECOND" "BIGINT" "fixed") (list "SESSION_USER" "VARCHAR" "fixed")
	(list "SOUNDEX" "VARCHAR" "fixed") (list "SQRT" "DOUBLE" "fixed") (list "STR_TO_DATE" "DATETIME" "fixed")
	(list "SUBSTR" "VARCHAR" "first") (list "SUBSTRING" "VARCHAR" "first") (list "SYSDATE" "DATETIME" "fixed")
	(list "TIMESTAMPDIFF" "BIGINT" "fixed") (list "TO_TIMESTAMP" "DATETIME" "fixed")
	(list "UNIX_TIMESTAMP" "BIGINT" "fixed") (list "UPPER" "VARCHAR" "first") (list "USER" "VARCHAR" "fixed")
	(list "UTC_DATE" "DATE" "fixed") (list "UTC_TIME" "TIME" "fixed") (list "UTC_TIMESTAMP" "TIMESTAMP" "fixed")
	(list "WEEK" "BIGINT" "fixed") (list "WEEKDAY" "BIGINT" "fixed") (list "YEAR" "BIGINT" "fixed")
	(list "YEARWEEK" "BIGINT" "fixed") (list "SQL_NULL" "NULL" "fixed")
))

(define sql_cached_function_rules (once (lambda ()
	(merge (list sql_core_function_rules
		(map sql_extra_function_names (lambda (entry)
			(list (coalesceNil (sql_builtins (car entry)) (car entry)) (cadr entry) (nth entry 2)))))))))

(define sql_function_rules (lambda ()
	(if (or (nil? sql_builtins) (symbol? sql_builtins)) sql_core_function_rules (sql_cached_function_rules))))

/* Return contract for a call head. Unknown heads default to (HEAD "any" "fixed"). */
(define sql_function_rule (lambda (head)
	(if (identical? head sql_compare) (list head "BOOLEAN" "fixed")
		(coalesceNil (find (sql_function_rules) (lambda (entry)
			(or (equal? head (car entry))
				(and (symbol? head) (equal? (string head) (string (car entry)))))) nil)
			(list head "any" "fixed")))))

/* ---- expression type/collation resolution walk ----

sql_expr_info walks one expression bottom-up. For every (get_column ...) it
resolves the physical column name against the source catalog (superseding the
per-use resolution the physical lowerer does today) and reads its declared type
and collation. Enclosing operators fuse their operands. The returned formula is
always plain and canonical; type/collation ride alongside for the consumer. */

(define sql_arith_head? (lambda (head)
	(has? (list (quote +) (quote -) (quote *) (quote /) (quote intdiv)) head)))
(define sql_arith_op_name (lambda (head)
	(if (equal? head (quote /)) "divide" (if (equal? head (quote intdiv)) "intdiv" "add"))))
(define sql_comparison_head? (lambda (head)
	(has? (list (quote equal??) (quote equal?) (quote <) (quote >) (quote <=) (quote >=)) head)))

/* Read a producer's declared projection contract, never its runtime values.
UNION can carry identical/NULL contracts without choosing dialect coercions;
heterogeneous branches require a frontend-assigned contract or casts. */
(define sql_projection_info_at_using (lambda (relation index outer_sources expression_info)
	(begin
		(define relation (normalize_query_ast relation))
		(if (query_block? relation) (begin
			(define fields (projection_exprs (logical_relation_fields relation outer_sources)))
			(if (>= index (count fields)) (sql_info nil "any" nil)
				(expression_info (merge (list (qb_sources relation) outer_sources)) (nth fields index))))
			(or (union_block? relation) (parameter_rows_relation? relation)) (begin
				/* Parameter rows retain the independent branch expressions in
				title/expression pairs. Resolve their declared types by ordinal
				just as for UNION, without reading any bound parameter values. */
				(define infos (if (parameter_rows_relation? relation)
					(map (row_domain_data relation) (lambda (row)
						(expression_info '() (nth row (+ 1 (* 2 index))))))
					(map (union_branches relation) (lambda (branch)
						(sql_projection_info_at_using branch index outer_sources expression_info)))))
				(define active (filter infos (lambda (info) (not (equal? (sql_info_type info) "NULL")))))
				(define types (map active sql_info_type))
				(define type (if (empty_list? types) "NULL" (car types)))
				/* A frontend-assigned identical contract includes dimensions,
				not just its type name. Preserve that complete declaration through
				derived UNIONs; differing contracts keep the existing merge rule. */
				(define datatype (if (and (not (empty_list? active))
					(reduce active (lambda (same info)
						(and same (expression_equal? (sql_info_datatype info) (sql_info_datatype (car active))))) true))
					(sql_info_datatype (car active)) (sql_decimal_result_datatype type infos)))
				(if (reduce types (lambda (same current) (and same (equal? current type))) true)
					(sql_info nil datatype (reduce infos (lambda (collation info)
						(sql_merge_collation collation (sql_info_collation info))) nil))
					(sql_info nil "any" nil)))
			(sql_info nil "any" nil)))))
(define sql_projection_info_at (lambda (relation index outer_sources)
	(sql_projection_info_at_using relation index outer_sources sql_expr_info)))
/* A derived column keeps its producer's SQL contract and its own reference.
This resolves metadata only; the logical planner still owns projection rewrite. */
(define sql_projection_column_info_using (lambda (relation original col col_ignorecase outer_sources expression_info)
	(begin
		/* Type consumers can precede the binder. Normalize only the shared
		logical syntax node; no nested query is executed or planned here. */
		(define relation (normalize_query_ast relation))
		(define declared (if (query_block? relation)
			(qassoc_get (qb_facts relation) (quote result-types) nil) nil))
		/* result-types is a flat output dictionary, unlike qb_facts' pair list.
		Exact lookup consumes that declaration directly. Folded lookup stops at
		the first matching title instead of allocating an entry for every output. */
		(define contract (if col_ignorecase
			(match (find_assoc (coalesceNil declared '()) (lambda (title _info) (equal?? title col)))
				'(_title info) info _ nil)
			(get_assoc (coalesceNil declared '()) col nil)))
		/* A query block owns the expression at its matching title. Keep
		the pair so a present NULL is distinct from a missing export.
		Only a set operation needs the ordinal across its branches. */
		(define info (if (not (nil? contract)) contract
			(query_block? relation) (begin
				(define field (find_assoc (logical_relation_fields relation outer_sources)
					(lambda (title _expr) (if col_ignorecase (equal?? title col) (equal? title col)))))
				(if (nil? field) (sql_info nil "any" nil)
					(expression_info (merge (list (qb_sources relation) outer_sources)) (cadr field))))
			(begin
				(define titles (if (parameter_rows_relation? relation) (row_domain_columns relation)
					(binding_field_titles (logical_relation_fields relation outer_sources))))
				(define index (find (produceN (count titles)) (lambda (index)
					(if col_ignorecase (equal?? (nth titles index) col) (equal? (nth titles index) col))) nil))
				(if (nil? index) (sql_info nil "any" nil) (sql_projection_info_at_using relation index outer_sources expression_info)))))
		(sql_info original (sql_info_datatype info) (sql_info_collation info)))))
(define sql_projection_column_info (lambda (relation original col col_ignorecase outer_sources)
	(sql_projection_column_info_using relation original col col_ignorecase outer_sources sql_expr_info)))

/* Catalog type/collation for a base-table column, name canonicalized. Only a
resolved base table is rewritten: derived-table / stage-output columns and any
column whose name does not resolve are returned verbatim so downstream lowering
keeps its existing (ignorecase-flagged) resolution for them. */
(define sql_source_column_info_using (lambda (sources src original tblvar col col_ignorecase expression_info)
	(if (not (source_is_base_table? src))
		(sql_projection_column_info_using (source_relation src) original col col_ignorecase
			(if (source_lateral? src) (source_prefix_for_alias sources (source_alias src)) '()) expression_info)
		(begin
			(define canonical (source_column_name src col col_ignorecase))
			(if (nil? canonical)
				(sql_info original "any" nil)
				(begin
					(define meta (source_column_declaration src canonical false))
					(define type (if (nil? meta) "any" (toUpper (coalesceNil (meta "RawType") "any"))))
					(define collname (if (nil? meta) nil (meta "Collation")))
					(sql_info
						(list (quote get_column) (source_alias src) false canonical false)
						(if (and (equal? type "ENUM") (not (nil? meta)))
							(list type (meta "EnumValues"))
							(if (nil? meta) type
								(empty_list? (coalesceNil (meta "Dimensions") '())) type
								(list type (meta "Dimensions"))))
						(if (and (sql_text_type? type) (string? collname) (not (equal? collname "")))
							(list collname 2) nil))))))))
(define sql_source_column_info (lambda (sources src original tblvar col col_ignorecase)
	(sql_source_column_info_using sources src original tblvar col col_ignorecase sql_expr_info)))

(define sql_get_column_info_using (lambda (sources tblvar tbl_ic col col_ic expression_info)
	(begin
		(define original (list (quote get_column) tblvar tbl_ic col col_ic))
		/* Metadata consumers can precede full query binding. Reuse the common
		column binder for unqualified joined inputs instead of assuming source 0. */
		(define reference (if (qualified_relation_ref? tblvar)
			(coalesceNil (try_bind_qualified_column_in_scopes
				(list (binding_scope_entries sources '() "types" (binding_root_context sources "types" nil) 0)) tblvar tbl_ic col col_ic) original)
			(and (nil? tblvar) (not (single_source? sources)))
			(coalesceNil (try_bind_unqualified_column_in_scopes
				(list (binding_scope_entries sources '() "types" (binding_root_context sources "types" nil) 0)) col col_ic) original)
			original))
		(match reference
			((symbol get_column) alias alias_ic column column_ic) (begin
				(define default_alias (if (empty_list? sources) nil (source_alias (car sources))))
				(define src (source_for_alias sources default_alias alias alias_ic))
				(if (nil? src)
					(sql_info reference "any" nil)
					(sql_source_column_info_using sources src reference alias column column_ic expression_info)))))))
(define sql_get_column_info (lambda (sources tblvar tbl_ic col col_ic)
	(sql_get_column_info_using sources tblvar tbl_ic col col_ic sql_expr_info)))

/* Frontend declaration resolution runs after the common name binder. Give
the compiler the existing immutable point description, not runtime values.
Derived columns already carry their producer's expression contract. */
/* The producing scope derives its operand triple once. This owner applies
the declaration compiler to that same immutable triple; validation below must
not trigger another walk through a derived producer's SQL expressions. */
/* The metadata compiler remains expression-preserving. An optional separate
value compiler consumes its resolved triple once; it cannot change SQL type or
collation, and receives no runtime row/session/transaction value. This descriptor
is compile-time data, never a SQL/runtime operator. */
(define sql_column_value_compiler (lambda (metadata value)
	(list 'sql-column-value-compiler metadata value)))
(define sql_resolve_column_info (lambda (sources compiler info) (begin
	(define declaration (match (sql_info_formula info)
		((symbol get_column) alias alias_ic column column_ic) (begin
			(define src (source_for_alias sources
				(if (empty_list? sources) nil (source_alias (car sources))) alias alias_ic))
			(if (nil? src) nil (not (source_is_base_table? src)) nil (begin
				(source_column_declaration src column column_ic))))
		_ nil))
	/* Preserve the original lookup-before-compiler-evaluation order. Quoted or
	factory-produced descriptors use the same eval owner as old bare compilers. */
	(define contract (match compiler
		((symbol sql-column-value-compiler) _metadata _value) compiler
		_ (sql_expression_compiler compiler)))
	(define metadata (match contract
		((symbol sql-column-value-compiler) metadata _value) (sql_expression_compiler metadata)
		_ contract))
	(define reader (match contract
		((symbol sql-column-value-compiler) _metadata value) value _ nil))
	(define resolved (metadata info declaration))
	(if (expression_equal? (sql_info_formula info) (sql_info_formula resolved)) true
		(error "a column declaration compiler must preserve the column expression"))
	(if (nil? reader) resolved (begin
		(define value ((sql_expression_compiler reader) (list resolved)))
		(if (and (expression_equal? (sql_info_datatype value) (sql_info_datatype resolved))
			(expression_equal? (sql_info_collation value) (sql_info_collation resolved))) value
			(error "a column value compiler must preserve the declared type and collation")))))))
(define sql_compile_column_info (lambda (sources compiler expression)
	(sql_resolve_column_info sources compiler (sql_expr_info sources expression))))

/* Collect column syntax without inventing a relation alias for an unresolved
multipart reference. This same pure collector serves mutation contracts. */
(define sql_column_refs (lambda (expr)
	(match expr
		((symbol get_column) _alias _alias_ic _column _column_ic) (list expr)
		((symbol quote) _datum) '()
		((symbol inner_select) _query) '()
		/* Child queries own their column namespace. An IN probe remains in
		this scope, while its typed query child stops at this boundary. */
		(cons (symbol query-block) _parts) '()
		(cons (symbol union-block) _parts) '()
		(cons _head args) (merge (map args sql_column_refs))
		_ '())))
/* Comparison: BOOLEAN. Preserve plain operators for direct scan bounds;
computed text comparisons use the compile-time selected Less relation. The
merged collation remains in the info slot for other compiler consumers. */
(define sql_comparison_info (lambda (head left_info right_info)
	(begin
		(define lt (sql_info_type left_info))
		(define rt (sql_info_type right_info))
		(if (or (equal? lt "SQL_VARIANT") (equal? rt "SQL_VARIANT"))
			(error "SQL_VARIANT comparison is not implemented") true)
		(define plain (list head (sql_info_formula left_info) (sql_info_formula right_info)))
		(if (and (sql_text_type? lt) (sql_text_type? rt))
			(begin
				(define collation (sql_merge_collation (sql_info_collation left_info) (sql_info_collation right_info)))
				/* Direct column/literal comparisons retain their operator shape
				for storage bounds. Computed text needs the compiler-selected
				relation in its residual scalar comparison too. */
				(define computed? (lambda (info) (begin
					(define formula (sql_info_formula info))
					(and (not (sql_column_ref? formula)) (or (not (empty_list? (sql_column_refs formula)))
						(not (empty_list? (query_expr_alias_set "" formula '()))))))))
				/* SQL character equality owns an explicit String/NULL conversion.
				The fixed mapper, not a declared native carrier type, supplies the
				comparison domain for the existing collated seek and full residual.
				Identity, ordered, unknown and mixed-type comparisons stay separate. */
				(define padded (if (equal? head (quote equal??))
					(sql_pad_space_equality_contract left_info right_info) nil))
				(sql_info (if (not (nil? padded))
					(sql_pad_space_equality_formula padded
						(sql_info_formula left_info) (sql_info_formula right_info))
					(if (or (computed? left_info) (computed? right_info))
						(list sql_compare (sql_info_formula left_info) (sql_info_formula right_info)
							(collate (if (nil? collation) "bin" (car collation)) false) (string head))
						plain)) "BOOLEAN" collation))
			(sql_info plain "BOOLEAN" nil)))))

/* IF / searched CASE lowers to (if cond1 val1 cond2 val2 ... else). Only the
value arms (and the trailing else) contribute to the result type/collation;
the conditions are booleans and would otherwise pollute the merge. */
(define sql_case_value_infos (lambda (infos)
	(begin
		(define n (count infos))
		(map (filter (produceN n)
			(lambda (i) (or (equal? i (- n 1)) (equal? (- i (* 2 (intdiv i 2))) 1))))
			(lambda (i) (nth infos i))))))

/* Stored compiler slots are global names or factory-call syntax with explicit
constants. Resolution stays at compilation; existing callable slots self-evaluate. */
(define sql_expression_compiler (lambda (compiler) (eval compiler)))

/* Canonical scalar operations have one executable child. Metadata contains
only quoted input/output SQL descriptors, never duplicated operand formulas. */
(define sql_typed_operation_datatype (lambda (datatype)
	(if (string? datatype) datatype
		(match datatype '(name dimensions)
			(if (and (string? name) (list? dimensions)
				(reduce dimensions (lambda (valid item) (and valid (int? item))) true))
				(list name (map dimensions (lambda (item) item)))
				(error "typed operation requires resolved SQL datatype metadata"))
			_ (error "typed operation requires resolved SQL datatype metadata")))))
(define sql_typed_operation_collation (lambda (collation)
	(if (nil? collation) nil
		(match collation '(name precedence)
			(if (and (string? name) (int? precedence)) (list name precedence)
				(error "typed operation requires resolved SQL collation metadata"))
			_ (error "typed operation requires resolved SQL collation metadata")))))
(define sql_typed_operation_descriptor (lambda (info)
	(list (sql_typed_operation_datatype (sql_info_datatype info))
		(sql_typed_operation_collation (sql_info_collation info)))))
(define sql_typed_operation_info (lambda (formula inputs datatype collation) (begin
	(define output (sql_typed_operation_descriptor (sql_info nil datatype collation)))
	(define metadata (list (map inputs sql_typed_operation_descriptor) output))
	(sql_info (list 'sql-typed-operation formula (list 'quote metadata))
		(car output) (cadr output)))))
(define sql_typed_operation_metadata (lambda (node)
	(match node
		((symbol sql-typed-operation) _formula ((symbol quote) metadata)) (begin
			(if (and (list? metadata) (equal? (count metadata) 2)
				(list? (car metadata)) (list? (cadr metadata)) (equal? (count (cadr metadata)) 2)) true
				(error "typed operation metadata shape is invalid"))
			(map (cons (cadr metadata) (car metadata)) (lambda (descriptor)
				(if (and (list? descriptor) (equal? (count descriptor) 2))
					(sql_typed_operation_descriptor (sql_info nil (car descriptor) (cadr descriptor)))
					(error "typed operation descriptor shape is invalid"))))
			metadata)
		_ (error "typed operation node shape is invalid"))))
(define sql_typed_operation_formula (lambda (node) (begin
	(sql_typed_operation_metadata node) (cadr node))))
(define sql_typed_operation_output (lambda (node)
	(cadr (sql_typed_operation_metadata node))))
(define sql_typed_operation_map_formula (lambda (node visit) (begin
	(define formula (sql_typed_operation_formula node))
	(list 'sql-typed-operation (visit formula) (nth node 2)))))
(define sql_typed_operation_present? (lambda (node)
	(match node
		((symbol quote) _data) false
		(cons (symbol sql-typed-operation) _parts) true
		(cons head tail) (or (sql_typed_operation_present? head)
			(reduce tail (lambda (found item) (or found (sql_typed_operation_present? item))) false))
		_ false)))
/* Called only at existing final scalar compiler/eval boundaries after their
lexical admission/binding. No symbol is rebound and no operand is evaluated.
Query scalars instead erase in their actual alias/join/no-source lowerer. */
(define sql_typed_operation_emit (lambda (node) (begin
	(define lower (lambda (lower expression) (match expression
		((symbol quote) _data) expression
		(cons (symbol sql-typed-operation) _parts)
		(lower lower (sql_typed_operation_formula expression))
		(cons head tail) (cons (lower lower head)
			(map tail (lambda (item) (lower lower item))))
		_ expression)))
	(define emitted (lower lower node))
	(if (sql_typed_operation_present? emitted)
		(error "typed scalar operation survived final scalar emission") emitted))))


/* Explicit SQL COLLATE equality supplies an operand contract, not evidence
about its native representation. The existing shared PAD owner alone admits
character conversion. All other domains keep the original collated call owner,
including its SQL_VARIANT refusal, NULLs and heterogeneous native semantics. */
(define sql_collation_comparison_compiler (lambda (collation negate) (lambda (infos)
	(begin
		(define left (car infos))
		(define right (cadr infos))
		(define collated_left (sql_info (sql_info_formula left) (sql_info_datatype left) (list collation 0)))
		(if (nil? (sql_pad_space_equality_contract collated_left right))
			(sql_call_info (if negate (quote notequal_collate) (quote equal_collate))
				(list left right (sql_info collation "VARCHAR" nil)))
			(begin
				(define comparison (sql_comparison_info (quote equal??) collated_left right))
				(if negate (sql_call_info (quote sql_not) (list comparison)) comparison)))))))

/* NULL-aware predicates bind both operands exactly once after column
resolution. Each dialect supplies its normal typed equality compiler. */
(define sql_null_comparison_compiler (lambda (equal_mode equality) (lambda (infos) (begin
	(define left (car infos)) (define right (cadr infos))
	(define typed (lambda (info variable) (sql_info variable (sql_info_datatype info) (sql_info_collation info))))
	(define normal (equality (list (typed left '__cmp_left) (typed right '__cmp_right))))
	/* A literal NULL determines the comparison from the other operand alone.
	Keep its single evaluation and the normal compiler's type/collation checks. */
	(define compare_null (lambda (value)
		(if equal_mode (list 'nil? value) (list 'not (list 'nil? value)))))
	(define lhs (sql_info_formula left))
	(define rhs (sql_info_formula right))
	(define both (list 'and (list 'nil? '__cmp_left) (list 'nil? '__cmp_right)))
	(sql_info (if
		(logical_sql_null_literal? lhs) (compare_null rhs)
		(logical_sql_null_literal? rhs) (compare_null lhs)
		(expression_equal? (sql_info_formula normal) (list 'equal?? '__cmp_left '__cmp_right))
		(if equal_mode (list 'sql_not_distinct lhs rhs) (list 'sql_not (list 'sql_not_distinct lhs rhs)))
		(list (list 'lambda (list '__cmp_left '__cmp_right)
			(list 'if (list 'or (list 'nil? '__cmp_left) (list 'nil? '__cmp_right))
				(if equal_mode both (list 'not both)) (if equal_mode (sql_info_formula normal) (list 'sql_not (sql_info_formula normal)))))
			lhs rhs)) "BOOLEAN" (sql_info_collation normal))))))

/* Inside the scalar comparison there is no index to supply the text
relation. Merge declared collations before emitting the residual. */
(define sql_bound_equality (lambda (infos) (begin
	(define left (car infos))
	(define right (cadr infos))
	(define collation (if (and (sql_text_type? (sql_info_type left)) (sql_text_type? (sql_info_type right)))
		(sql_merge_collation (sql_info_collation left) (sql_info_collation right)) nil))
	(if (nil? collation) (sql_comparison_info 'equal?? left right)
		((sql_collation_comparison_compiler (car collation) false) infos)))))

/* CAST owns its declared SQL target and consumes the operand triple. Its
conversion is emitted as plain code; the target descriptor stays at compile time. */
/* Stored views keep the named compiler as parser data. After binding, emit
the actual conversion procedure. Each consumes one already evaluated
operand; only SQL NULL propagation is added to the existing native formulas. */
(define sql_cast_numeric_value (lambda (value)
	(if (nil? value) nil (simplify value))))
(define sql_cast_integer_value (lambda (value)
	(if (nil? value) nil (intdiv (simplify value) 1))))
(define sql_cast_text_value (lambda (value)
	(if (nil? value) nil (concat value))))
(define sql_cast_decimal_value (close_procedure ((lambda (decimal_value)
	(lambda (value scale) (if (nil? value) nil (decimal_value (simplify value) scale))))
	sql_decimal_value)))

/* Only a bound scan slot can be read twice without evaluating its source
again. Inline the integer conversion there, after column resolution. Keep
one invocation for computed operands, including volatile expressions. */
(define sql_bound_scalar_call (lambda (head args)
	(if (and (identical? head sql_cast_integer_value) (symbol? (car args)))
		(list 'if (list 'nil? (car args)) nil (list 'intdiv (list 'simplify (car args)) 1))
		(cons head args))))

(define sql_cast_compiler (lambda (type dimensions) (lambda (infos)
	(begin
		(define input (car infos))
		(define value (sql_info_formula input))
		(if (and (equal? type "DECIMAL") (not (empty_list? dimensions))
			(or (<= (car dimensions) 0) (< (cadr dimensions) 0) (> (cadr dimensions) (car dimensions))))
			(error "invalid DECIMAL precision/scale") true)
		/* The operand is evaluated once as the selected helper argument. A
		declared NULL source retains its protected formula and any source effects;
		all other nullable values are checked before native conversion. */
		(define converted (if (sql_text_type? type) (list sql_cast_text_value value)
			(equal? type "BIGINT") (list sql_cast_integer_value value)
			(and (equal? type "DECIMAL") (> (count dimensions) 1))
			(list sql_cast_decimal_value value (cadr dimensions))
			(list sql_cast_numeric_value value)))
		(define formula (if (equal? (sql_info_type input) "NULL")
			(if (or (nil? value) (logical_sql_null_literal? value)) (sql_null_literal) value)
			converted))
		(sql_info formula (if (empty_list? dimensions) type (list type dimensions))
			(if (sql_text_type? type) (sql_info_collation input) nil))))))

(define sql_cast_expr (lambda (value type dimensions)
	(list (quote sql_compile_expr)
		(list (quote sql_cast_compiler) type (list (quote quote) dimensions)) value)))

/* A compiler-owned reducer is code data, not a fresh opaque closure. Its
only comparison operand is the canonical relation chosen from the declaration.
The ordinary physical reducer protocol evaluates the mapped source once. */
(define sql_collated_extremum_reducer (lambda (less maximum)
	(list (quote lambda) (list (quote __sql_extremum_acc) (quote __sql_extremum_value))
		(list (quote if)
			(list (quote nil?) (quote __sql_extremum_acc)) (quote __sql_extremum_value)
			(list (quote nil?) (quote __sql_extremum_value)) (quote __sql_extremum_acc)
			(list less
				(if maximum (quote __sql_extremum_acc) (quote __sql_extremum_value))
				(if maximum (quote __sql_extremum_value) (quote __sql_extremum_acc)))
			(quote __sql_extremum_value) (quote __sql_extremum_acc)))))

/* Recognize native syntax or only our exact constructor AST with its canonical
comparison value. Never infer a SQL operator from arbitrary/captured callbacks. */
(define sql_aggregate_extremum_kind (lambda (reducer less)
	(if (or (equal? reducer (quote min)) (equal? reducer min)) "min"
		(or (equal? reducer (quote max)) (equal? reducer max)) "max"
		(nil? less) nil
		(expression_equal? reducer (sql_collated_extremum_reducer less false)) "min"
		(expression_equal? reducer (sql_collated_extremum_reducer less true)) "max"
		nil)))

/* The aggregate AST is a SQL operator contract. Native reducer representation
does not supply a runtime SQL type; these declared SQL reducers preserve their
operand contract. Unknown registered reducers retain an explicit any contract. */
(define sql_aggregate_preserves_operand_contract? (lambda (reducer)
	(begin
		(define reducer (match reducer ((symbol distinct_reduce) underlying) underlying _ reducer))
		(or (equal? reducer (quote min)) (equal? reducer min)
			(equal? reducer (quote max)) (equal? reducer max)
			(equal? reducer (quote sql_sum_reduce)) (equal? reducer sql_sum_reduce)
			(equal? reducer (quote +)) (equal? reducer +)))))
(define sql_aggregate_info (lambda (head infos)
	(begin
		(define input (car infos))
		(define reducer (sql_info_formula (cadr infos)))
		(define plain_kind (sql_aggregate_extremum_kind reducer nil))
		(define collation (sql_info_collation input))
		(define collated (and
			(has? '("CHAR" "VARCHAR" "NCHAR" "NVARCHAR" "TEXT" "NTEXT" "TINYTEXT" "MEDIUMTEXT" "LONGTEXT") (sql_info_type input))
			(not (nil? collation))
			(not (sql_binary_collation_name? (car collation)))
			(or (not (nil? plain_kind))
				(match reducer ((symbol lambda) _parameters _body) true _ false))))
		(define less (if collated (collate (car collation) false) nil))
		(define kind (if collated (if (nil? plain_kind) (sql_aggregate_extremum_kind reducer less) plain_kind) nil))
		(define preserves (or (not (nil? kind)) (sql_aggregate_preserves_operand_contract? reducer)))
		(define forms (map infos sql_info_formula))
		(define formula (if (nil? kind) (cons head forms)
			(cons head (cons (car forms)
				(cons (sql_collated_extremum_reducer less (equal? kind "max")) (cdr (cdr forms)))))))
		(sql_info formula
			(if preserves (sql_info_datatype input) "any")
			(if preserves (sql_info_collation input) nil)))))

(define sql_temporal_arithmetic_info (lambda (head infos)
	(begin
		(define type (sql_info_type (car infos)))
		(define unit (sql_info_formula (nth infos 2)))
		(sql_info (cons head (map infos sql_info_formula))
			(if (and (equal? type "DATE") (string? unit)
				(has? '("hour" "minute" "second" "microsecond") (toLower unit)))
				"DATETIME" type) nil))))

/* Call contracts consume resolved SQL triples from their producing scope. */
(define sql_call_info (lambda (head infos)
	(begin
		/* A SQL_VARIANT is an intrinsic tagged SQL scalar. Generic SCM list
		comparison/stringification is not its SQL semantics. Until those typed
		consumers exist, only NULL inspection may use the generic call path. */
		(if (and (not (or (equal? head (quote nil?)) (equal? head nil?)))
			(reduce infos (lambda (found info) (or found (equal? (sql_info_type info) "SQL_VARIANT"))) false))
			(error "this SQL_VARIANT operation is not implemented") true)
		(define forms (map infos sql_info_formula))
		(if (equal? head (quote aggregate)) (sql_aggregate_info head infos)
			/* Compile the equality key before choosing a direct, maintained or
			caller-bound aggregate. The descriptor and its state identity must
			see the same operand, including any declared PAD SPACE conversion. */
			(and (equal? head 'count_distinct) (equal? (count infos) 1))
			(sql_info (list head (sql_distinct_operand (car infos))) "BIGINT" nil)
			(has? '(date_add date_sub) head) (sql_temporal_arithmetic_info head infos)
			(sql_arith_head? head)
			(sql_info (cons head forms)
				(sql_decimal_result_datatype
					(reduce (cdr infos) (lambda (t i) (sql_type_fuse_arith (sql_arith_op_name head) t (sql_info_type i)))
						(sql_info_type (car infos))) infos)
				nil)
			(if (and (sql_comparison_head? head) (equal? (count infos) 2))
				(sql_comparison_info head (car infos) (cadr infos))
				(begin
					(define rule (sql_function_rule head))
					(define rtype (cadr rule))
					(define mode (nth rule 2))
					(define value_infos (if (equal? mode "case") (sql_case_value_infos infos) infos))
					/* Fixed results and first-operand contracts do not consume a
					merged operand descriptor. Avoid allocating that unused merge. */
					(define merged (if (has? '("merge" "case" "text") mode)
						(sql_merge_infos value_infos) nil))
					(define type (if (has? (list "merge" "case") mode) (sql_info_type merged) rtype))
					/* fixed: the function owns its result, no operand collation inherited.
					first: inherit from the first argument. text/merge/case: merge the
					value operands. */
					(define collation (if (not (sql_text_type? type)) nil
						(if (equal? mode "first")
							(if (empty_list? infos) nil (sql_info_collation (car infos)))
							(if (has? (list "text" "merge" "case") mode)
								(sql_info_collation merged)
								nil))))
					(sql_info (cons head forms) (if (has? (list "merge" "case") mode) (sql_info_datatype merged)
						(sql_decimal_result_datatype type infos)) collation)))))))

/* Raw frontend metadata may precede name binding. Bind a scalar subtree
once, then consume its canonical projections without rebinding nested scalars. */
(define sql_raw_scalar_info (lambda (sources query) (begin
	(define outer_scope (binding_scope_entries sources '() "types" (binding_root_context sources "types" nil) 0))
	(sql_bound_scalar_info sources (bind_query_names query (list outer_scope) nil)))))

/* This API consumes a subtree returned by the common binder, together with
its explicit producing scope. No AST marker or cached assertion supplies that
ownership, and no native metadata is acquired here. */
(define sql_bound_scalar_info (lambda (sources query)
	(if (equal? (count (queryplan_result_titles query)) 1)
		(sql_projection_info_at_using query 0 sources sql_bound_expr_info)
		(sql_info nil "any" nil))))

(define sql_expr_info (lambda (sources expr)
	(sql_expr_info_using sources expr sql_expr_info sql_raw_scalar_info)))

(define sql_bound_expr_info (lambda (sources expr)
	(sql_expr_info_using sources expr sql_bound_expr_info sql_bound_scalar_info)))

(define sql_expr_info_using (lambda (sources expr expression_info scalar_info)
	/* Persisted SQL restores callable syntax without the bootstrap procedure's
	identity. The logical literal owner already recognizes that protected NULL
	node; retain its declaration instead of treating its restored head as an
	unknown function. Explicit CAST/type annotations remain enclosing contracts. */
	(if (logical_sql_null_literal? expr) (sql_info (sql_null_literal) "NULL" nil) (match expr
		/* Relational predicates own a BOOLEAN result. Their query is a lexical
		relation, not a scalar argument list in the enclosing source scope. */
		((symbol inner_select_exists) _query) (sql_info expr "BOOLEAN" nil)
		((quote inner_select_exists) _query) (sql_info expr "BOOLEAN" nil)
		((symbol inner_select_in) _probe _query) (sql_info expr "BOOLEAN" nil)
		((quote inner_select_in) _probe _query) (sql_info expr "BOOLEAN" nil)
		((symbol inner_select) query) (begin
			/* Binding and projection typing have separate owners. This callback
			only supplies metadata; the original scalar query and its cardinality
			checks remain in the common logical AST. */
			(define info (scalar_info sources query))
			(sql_info expr (sql_info_datatype info) (sql_info_collation info)))
		((quote inner_select) query) (expression_info sources (list (quote inner_select) query))
		((symbol get_column) tblvar tbl_ic col col_ic) (sql_get_column_info_using sources tblvar tbl_ic col col_ic expression_info)
		((quote get_column) tblvar tbl_ic col col_ic) (sql_get_column_info_using sources tblvar tbl_ic col col_ic expression_info)
		(cons (symbol sql-typed-operation) _parts) (begin
			(define output (sql_typed_operation_output expr))
			(sql_info expr (car output) (cadr output)))
		((symbol quote) _datum) (sql_info expr "any" nil)
		/* Frontends attach the declared contract to their conversion formula.
		Resolve the operand normally; only its executable formula survives. */
		((symbol sql_type_expr) formula type collation)
		(if (and (sql_text_type? (sql_datatype_name type)) (nil? collation))
			(begin
				(define info (expression_info sources formula))
				(sql_info (sql_info_formula info) type (sql_info_collation info)))
			/* The producer already resolved this contract. Remove nested frontend
			annotations without deriving every plain operand's type again. */
			(sql_info (match (sql_type_annotation_replacement_using sources formula expression_info)
				'(plain) plain _ formula) type collation))
		/* Dialects compile type-directed operations from resolved argument triples.
		The callback is a compiler, never an executable SQL operator. */
		(cons (symbol sql_compile_expr) (cons compiler arguments))
		((sql_expression_compiler compiler) (map arguments (lambda (argument) (expression_info sources argument))))
		((symbol sql_compile_column) compiler expression)
		(sql_resolve_column_info sources compiler (expression_info sources expression))
		((symbol session) _key) (sql_info expr "any" nil)
		((symbol session_globalvar) _key) (sql_info expr "any" nil)
		/* A scalar thunk shares its enclosing SQL scope. Its deferred execution
		does not defer compilation of frontend annotations inside its body. */
		((symbol lambda) '() body) (sql_info (list (quote lambda) '()
			(match (sql_type_annotation_replacement_using sources body expression_info)
				'(plain) plain _ body)) "any" nil)
		((symbol lambda) _params _body) (sql_info expr "any" nil)
		(cons head args) (sql_call_info head (map args (lambda (argument) (expression_info sources argument))))
		_ (sql_info expr (sql_type_of_literal expr)
			(if (string? expr) (list "utf8mb4_general_ci" 4) nil))))))

/* NULL-propagating comparison primitive emitted by sql_comparison_info. The Less
relation and operator string are resolved at plan time. */
(define sql_compare (lambda (left right less operator)
	(if (or (nil? left) (nil? right)) nil
		(or (equal? operator "equal??") (equal? operator "equal?"))
		(and (not (less left right)) (not (less right left)))
		(equal? operator "<") (less left right)
		(equal? operator ">") (less right left)
		(equal? operator "<=") (not (less right left))
		(equal? operator ">=") (not (less left right))
		(error "unsupported SQL comparison"))))

/* The compiler-selected comparison is a portable callable value. Its SQL
Boolean contract above is independent of its Scheme value representation. */
(register_queryplan_callables (list sql_compare))


/* ---- query-block level type resolution ----

sql_type_query_block walks every expression position of a query block through
sql_expr_info: it canonicalizes get_column against the sources and records the
projected column types/collations as the result-types fact. Formulas stay plain.
Derived-table sources and unions are passed through unchanged for now
(base-table columns are the immediate goal). */

(define sql_column_ref? (lambda (expr)
	(match expr
		((symbol get_column) alias alias_ci col col_ci) (or alias alias_ci col col_ci true)
		((quote get_column) alias alias_ci col col_ci) (or alias alias_ci col col_ci true)
		_ false)))

/* Plain canonical formula for one expression against the resolved sources. */
(define sql_type_formula (lambda (sources expr) (sql_info_formula (sql_expr_info sources expr))))

/* Result-column descriptor (nil TYPE COLLATION) for one expression. */
(define sql_type_result_descriptor (lambda (sources expr)
	(begin
		(define info (sql_expr_info sources expr))
		(sql_info nil (sql_info_datatype info) (sql_info_collation info)))))

/* Canonicalize a projected field, but leave a SELECT * / t.* entry as-is: the
planner has its own star-expansion (and GROUP-BY-primary-key rules) downstream. */
(define sql_type_field_formula (lambda (sources expr)
	(if (star_expr? expr) expr (sql_type_formula sources expr))))

/* Resolve canonical persisted direction names while compiling. Bare columns
keep the native scan-order path; computed expressions and explicit COLLATE
contracts select their comparator once, outside executable row loops. */
(define sql_type_order_item (lambda (sources item native_columns)
	(match item
		'(order_expr order_dir) (begin
			(define order_dir (eval order_dir))
			(define info (sql_expr_info sources order_expr))
			(if (equal? (sql_info_type info) "SQL_VARIANT")
				(error "SQL_VARIANT ordering is not implemented") true)
			(define coll (sql_info_collation info))
			(if (and (equal? (sql_info_type info) "ENUM")
				(or (equal? order_dir <) (equal? order_dir >)))
				(begin
					(define labels (sql_info_dimensions info))
					(define ranks (merge (map (produceN (count labels)) (lambda (index)
						(list (nth labels index) (+ index 1))))))
					(list (sql_info_formula info) (lambda (a b)
						(order_dir (if (nil? a) nil (get_assoc ranks a))
							(if (nil? b) nil (get_assoc ranks b))))))
				(if (and (or (equal? order_dir <) (equal? order_dir >))
					(or (not native_columns) (not (sql_column_ref? (sql_info_formula info)))
						(and (not (nil? coll)) (equal? (cadr coll) 0)))
					(sql_text_type? (sql_info_type info))
					(not (nil? coll)))
					(list (sql_info_formula info) (sql_character_order (car coll) (equal? order_dir >)))
					(list (sql_info_formula info) order_dir))))
		_ item)))

/* A mutation proof consumes these frontend contracts after executable
formulas have replaced their annotations. Never rediscover SQL operand types
from those resulting Scmer values (an integral FLOAT is still approximate).
Unannotated scalar terminals have no trustworthy integer syntax contract. */
(define sql_mutation_contract_trusted? (lambda (expr)
	(match expr
		((symbol sql_type_expr) _formula _type _collation) true
		((symbol get_column) _alias _alias_ic _column _column_ic) true
		((symbol sql_compile_column) _compiler _column) true
		/* A callback's declared result type alone does not establish exact key
		membership for computed probes (integer arithmetic may overflow). */
		(cons (symbol sql_compile_expr) _arguments) false
		(cons head args) (begin
			(define rule (sql_function_rule head))
			(and (not (nil? rule)) (not (equal? (cadr rule) "any")) (equal? (nth rule 2) "fixed")))
		_ false)))

(define sql_mutation_comparison_contracts (lambda (sources expr)
	(match expr
		((symbol quote) _datum) '()
		((symbol inner_select) _query) '()
		/* Admission consumes comparisons in this mutation's source scope.
		The common binder compiles nested queries with their own declarations;
		their comparisons cannot establish a direct parent key contract. */
		(cons (symbol query-block) _parts) '()
		(cons (symbol union-block) _parts) '()
		(cons head args) (begin
			(define operands (match expr
				(cons (symbol sql_compile_expr) (cons _compiler arguments))
				(if (equal? (count arguments) 2) arguments nil)
				'(op left right) (if (has? (list (quote equal?) (quote equal??)) op) (list left right) nil)
				_ nil))
			(define own (if operands (begin
				(define infos (map operands (lambda (operand) (sql_expr_info sources operand))))
				(define formula (sql_info_formula (sql_expr_info sources expr)))
				/* A generic compiler callback can choose any operation. Its two
				arguments authorize only the equality it actually emitted. */
				(define direct (coalesceNil (equality_term_operands formula) (distinct_key_operands formula)))
				(if (and (not (nil? direct)) (expression_equal? direct (map infos sql_info_formula)))
					(list (list formula (map infos (lambda (info) (sql_info nil (sql_info_datatype info) (sql_info_collation info))))
						(map operands sql_mutation_contract_trusted?))) '())) '()))
			(merge (cons own (map args (lambda (arg) (sql_mutation_comparison_contracts sources arg))))))
		_ '())))

/* Comparison contracts depend on declarations, never statistics in SHOW.
The native point description shares its immutable publication with type lookup;
only the consumed bounded fields participate in the warm guard. */
/* Guards retain the key semantics consumed by mutation admission as ordinary
serializable values. Constraint labels, FK declarations, snapshot identities
and statistics are not part of a uniqueness proof. Metadata enumeration costs
O(k) for the k declared keys and never reads shard data or automatic indexes. */
(define sql_mutation_key_contract (lambda (constraints primary_only)
	(if (nil? constraints) nil
		(map (filter (coalesceNil (constraints "Unique") '()) (lambda (key)
			(or (not primary_only) (equal? (key "Id") "PRIMARY"))))
			(lambda (key) (list (equal? (key "Id") "PRIMARY") (key "Cols")
				(if (key "nulls_not_distinct") true false)))))))
(define sql_mutation_column_contract (lambda (column)
	(if (nil? column) nil (list (column "Field") (sql_column_storage_name column) (column "RawType")
		(coalesceNil (column "Dimensions") '()) (column "Null")
		(coalesceNil (column "Collation") "")))))
(define sql_mutation_contract_declarations (lambda (sources expressions)
	(map (merge_unique (map expressions sql_column_refs)) (lambda (reference) (begin
		(define resolved (match reference
			((symbol get_column) nil _alias_ic col col_ic)
			(if (single_source? sources) reference
				(coalesceNil (try_bind_unqualified_column_in_scopes
					(list (binding_scope_entries sources '() "types" (binding_root_context sources "types" nil) 0)) col col_ic) reference))
			_ reference))
		(match resolved
			((symbol get_column) alias alias_ic col col_ic) (begin
				(define src (source_for_alias sources (if (empty_list? sources) nil (source_alias (car sources))) alias alias_ic))
				(if (and src (source_is_base_table? src)
					(not (local_relation_reference? (source_relation src)))
					(not (physical_helper_relation? (source_relation src)))
					(not (equal?? (source_schema src) "information_schema")))
					(begin
						(define declaration (source_column_declaration src col col_ic))
						(list (source_schema src) (source_relation src)
							(if declaration (declaration "Field") col)
							(sql_mutation_column_contract declaration))) nil))
			_ nil))))))

/* Group-key equality needs the declared operand collation after executable
formulas have consumed frontend annotations. These facts contain syntax and
scalar contracts only; they are never executable value wrappers. */
/* Named legacy MySQL Unicode collations declare PAD SPACE. Binary values and
unknown/NO PAD collation domains keep their own comparison contract. This is
SQL compilation policy; it never changes native generic value equality.
https://dev.mysql.com/doc/refman/8.4/en/charset-unicode-sets.html */
(define sql_pad_space_collation? (lambda (name)
	(and (string? name)
		(has? (list "utf8_general_ci" "utf8_unicode_ci" "utf8_german2_ci" "utf8_bin"
			"utf8mb3_general_ci" "utf8mb3_unicode_ci" "utf8mb3_german2_ci" "utf8mb3_bin"
			"utf8mb4_general_ci" "utf8mb4_unicode_ci" "utf8mb4_german2_ci" "utf8mb4_bin") (toLower name)))))

/* COUNT DISTINCT consumes equality keys, not a representative text result.
Resolve its declared SQL operand before lowering; no Scmer value/type test is
an authority for padding. Keep every unknown/binary domain byte-exact. */
(define sql_pad_space_character_type? (lambda (type)
	(has? (list "CHAR" "VARCHAR" "NCHAR" "NVARCHAR" "TEXT" "NTEXT"
		"TINYTEXT" "MEDIUMTEXT" "LONGTEXT") type)))

(define sql_pad_space_key_info? (lambda (info)
	(and (not (nil? info)) (sql_pad_space_character_type? (sql_info_type info))
		(sql_pad_space_collation? (sql_collation_name info)))))

(define sql_pad_space_key_formula_info (lambda (info expression)
	(if (sql_pad_space_key_info? info) (list 'regexp_replace expression " +$" "") expression)))

/* A reconstructed row equality consumes both original SQL contracts. Caller
binding labels use their separate identity owner and never enter this policy. */
(define sql_pad_space_equality_contract (lambda (left right)
	(if (not (and (not (nil? left)) (not (nil? right))
		(sql_pad_space_character_type? (sql_info_type left))
		(sql_pad_space_character_type? (sql_info_type right)))) nil
		(begin
			(define collation (sql_merge_collation (sql_info_collation left) (sql_info_collation right)))
			(define left_contract (sql_info nil (sql_info_datatype left) collation))
			(define right_contract (sql_info nil (sql_info_datatype right) collation))
			(if (and (sql_pad_space_key_info? left_contract) (sql_pad_space_key_info? right_contract))
				(list left_contract right_contract) nil)))))

(define sql_pad_space_equality_formula (lambda (contract left right)
	(if (nil? contract) (list 'equal?? left right)
		(list 'equal_collate
			(sql_pad_space_key_formula_info (car contract) left)
			(sql_pad_space_key_formula_info (cadr contract) right)
			(toLower (sql_collation_name (car contract)))))))

/* Binary comparison can use the bytewise distinct reducer. Compile the
declared padding rule into its key. Other collations need the original
operand for native collation selection before their keys are lowered. */
(define sql_distinct_operand (lambda (info) (begin
	(define formula (sql_info_formula info))
	(if (and (sql_pad_space_key_info? info) (sql_binary_collation_name? (toLower (sql_collation_name info))))
		(sql_pad_space_key_formula_info info formula) formula))))

(define sql_count_distinct_key_formula (lambda (sources expr)
	(sql_pad_space_key_formula_info (sql_expr_info sources expr) expr)))

(define sql_group_distinct_collations_using (lambda (sources expression expression_info)
	(match expression
		((symbol count_distinct) operand) (begin
			(define info (expression_info sources operand))
			(if (nil? (sql_info_collation info)) '()
				(list (list (sql_distinct_operand info) (sql_collation_name info)))))
		((symbol quote) _data) '()
		(cons _head rest) (merge (map rest (lambda (item) (sql_group_distinct_collations_using sources item expression_info))))
		_ '())))
(define sql_group_distinct_collations (lambda (sources expression)
	(sql_group_distinct_collations_using sources expression sql_expr_info)))
(define sql_group_value_collations_using (lambda (sources block expression_info)
	(merge (list
		(filter (map (coalesceNil (qb_group block) '()) (lambda (operand) (begin
			(define info (expression_info sources operand))
			(if (nil? (sql_info_collation info)) nil
				(list (sql_info_formula info) (sql_collation_name info) (sql_info_type info)))))) (lambda (fact) (not (nil? fact))))
		(merge (map (extract_assoc (qb_fields block) (lambda (_title expr) expr))
			(lambda (expr) (sql_group_distinct_collations_using sources expr expression_info))))
		(sql_group_distinct_collations_using sources (qb_having block) expression_info)
		(merge (map (order_exprs (qb_order block)) (lambda (expr) (sql_group_distinct_collations_using sources expr expression_info))))))))
(define sql_group_value_collations (lambda (sources block)
	(sql_group_value_collations_using sources block sql_expr_info)))

(define sql_type_query_block (lambda (block outer_sources)
	(if (not (query_block? block))
		block
		(begin
			(define original_sources (qb_sources block))
			(define original_scope (merge (list original_sources (coalesceNil outer_sources '()))))
			(define mutation (qassoc_get (qb_facts block) (quote dml) false))
			(define group_collations (coalesceNil (qassoc_get (qb_facts block) 'group-value-collations nil)
				(sql_group_value_collations original_scope block)))
			/* Capture before any frontend type getter runs. Later lowering uses
			these immutable declarations to invalidate the original contracts. */
			(define declarations (coalesceNil (qassoc_get (qb_facts block) (quote comparison-declarations) nil)
				(if mutation (filter (sql_mutation_contract_declarations original_scope (cons (qb_where block) (source_join_exprs original_sources))) (lambda (item) (not (nil? item)))) '())))
			(define mutation_contracts (coalesceNil (qassoc_get (qb_facts block) (quote comparison-contracts) nil)
				(if mutation (merge (map (cons (qb_where block) (source_join_exprs original_sources))
					(lambda (expr) (sql_mutation_comparison_contracts original_scope expr)))) '())))
			/* Declarations describe the bound input, including columns not read by
			this block. Only the relation and ON clause can contain executable
			annotations. Resolve both against the complete original scope. */
			(define sources (map original_sources (lambda (src)
				(match src '(alias schema relation outer join declarations)
					(list alias schema (sql_type_lower_annotations original_scope relation)
						outer (sql_type_lower_annotations original_scope join) declarations)))))
			(define outer (coalesceNil outer_sources '()))
			(define all_sources (if (empty_list? outer) sources (merge (list sources outer))))
			(define stage_replacement (sql_type_annotation_replacement all_sources (qb_stages block)))
			(define typed_stages (if (nil? stage_replacement) (qb_stages block) (car stage_replacement)))
			(begin
				/* Compiling annotations can change an aggregate formula's internal
				column identity. Use the existing stage-output interface owner to
				propagate that change to every logical consumer before lowering. */
				(define typed_block (make_query_block
					(qb_schema block)
					sources
					/* Published outputs already carry canonical formulas and a declared
					contract. Subsequent logical rewrites only need their remaining
					compiler annotations removed, not another projection type walk. */
					(if (not (nil? (qassoc_get (qb_facts block) (quote result-types) nil)))
						(sql_type_lower_annotations all_sources (qb_fields block))
						(map_assoc (qb_fields block)
							(lambda (field_title field_expr) (sql_type_field_formula all_sources field_expr))))
					(sql_type_formula all_sources (qb_where block))
					(map (coalesceNil (qb_group block) '())
						(lambda (group_expr) (sql_type_formula all_sources group_expr)))
					(if (nil? (qb_having block)) nil (sql_type_formula all_sources (qb_having block)))
					(map (coalesceNil (qb_order block) '())
						(lambda (order_item) (sql_type_order_item all_sources order_item true)))
					/* Bounds have no column scope. Compile frontend annotations only;
					ordinary limits need no fresh SQL type/collation records. */
					(sql_type_lower_annotations '() (qb_limit block)) (sql_type_lower_annotations '() (qb_offset block))
					(sql_type_lower_annotations all_sources (qb_hidden block)) typed_stages
					(qassoc_set (qassoc_set (qassoc_set (qassoc_set (qb_facts block) 'group-value-collations group_collations) (quote comparison-declarations) declarations) (quote comparison-contracts) mutation_contracts) (quote result-types)
						(coalesceNil (qassoc_get (qb_facts block) (quote result-types) nil)
							(map_assoc (expand_query_block_fields sources (qb_fields block) '())
								(lambda (rt_title rt_expr) (sql_type_result_descriptor all_sources rt_expr)))))))
				(if (nil? stage_replacement) typed_block
					(car (propagate_stage_output_aggregate_columns
						typed_block (qb_stages block) typed_stages))))))))

/* Rewrite only paths containing frontend expression contracts. nil means
unchanged; a singleton holds the replacement, including a legitimate NULL.
Retain annotation-free sources/stage graphs instead of cloning every node
for frontends that have emitted no contracts. Quoted syntax stays opaque. */
/* A logical query block is not itself a frontend annotation. Stage facts
can retain the original query as provenance after its outer aliases have been
eliminated. Such annotation-free syntax must stay inert, as in the ordinary
replacement walk, rather than starting a second name/type resolution pass. */
(define sql_type_annotations_present? (lambda (node)
	(match node
		((symbol quote) _datum) false
		/* Match the same symbolic forms as the replacement pass. Field
		aliases are strings and can spell any of these names. */
		((symbol sql_compile_column) _compiler _expression) true
		((symbol sql_type_expr) _formula _type _collation) true
		(cons (symbol sql_compile_expr) _arguments) true
		(cons head tail) (not (nil? (find node sql_type_annotations_present? nil)))
		_ false)))

(define sql_type_annotation_replacement_using (lambda (sources node expression_info)
	(match node
		/* Relational markers retain their own SQL scope until name binding
		and decorrelation visit the query. A scalar annotation consumer must
		not compile that raw query against its flattened metadata catalog. */
		((symbol inner_select) _query) nil
		((quote inner_select) _query) nil
		((symbol inner_select_exists) _query) nil
		((quote inner_select_exists) _query) nil
		((symbol inner_select_in) _probe _query) nil
		((quote inner_select_in) _probe _query) nil
		/* A nested SQL scope owns its declarations. Its frontend compilers
		must not inherit the containing scalar expression's column scope. */
		((symbol query-block) _database _sources _fields _where _group _having _order _limit _offset _hidden _stages _facts)
		(if (sql_type_annotations_present? node) (list (sql_type_query_block node sources)) nil)
		((symbol sql_compile_column) _compiler _expression) (list (sql_info_formula (expression_info sources node)))
		((symbol sql_type_expr) _formula _type _collation) (list (sql_info_formula (expression_info sources node)))
		(cons (symbol sql_compile_expr) _arguments) (list (sql_info_formula (expression_info sources node)))
		((symbol quote) _datum) nil
		(cons head tail) (begin
			(define rewritten_head (sql_type_annotation_replacement_using sources head expression_info))
			(define rewritten_tail (sql_type_annotation_replacement_using sources tail expression_info))
			(if (and (nil? rewritten_head) (nil? rewritten_tail)) nil
				(list (cons
					(if (nil? rewritten_head) head (car rewritten_head))
					(if (nil? rewritten_tail) tail (car rewritten_tail))))))
		_ nil)))
(define sql_type_annotation_replacement (lambda (sources node)
	(sql_type_annotation_replacement_using sources node sql_expr_info)))

/* Nested query blocks add their own declarations to this explicit lexical
source catalog. Clearing it while traversing fields, sources or stage inputs
would make a valid multi-level correlation lose its producing scope. */
(define sql_type_lower_annotations (lambda (sources node)
	(match (sql_type_annotation_replacement sources node)
		'(formula) formula
		_ node)))

/* Entry point: annotate root expressions, then remove remaining expression contracts
from nested logical inputs without inventing storage or planner operations. */
(define sql_type_annotate_ir (lambda (ir)
	(begin
		(define root (if (query_block? (ir_root ir))
			(sql_type_query_block (ir_root ir) '())
			(sql_type_lower_annotations '() (ir_root ir))))
		(make_ir (ir_kind ir) root
			(if (query_block? root) (qb_stages root)
				(sql_type_lower_annotations '() (ir_stages ir)))
			(ir_context_of ir) (ir_return ir)))))

/* Output consumes the same expression triple as comparisons and operators.
Only the external projection receives formatting; relational inputs, hidden
fields and ordering retain their executable formulas and declared contracts. */
(define sql_output_formula (lambda (info)
	(begin
		(define formula (sql_info_formula info))
		(define type (sql_info_type info))
		(define scale (sql_info_decimal_scale info))
		(if (not (nil? scale)) (list sql_decimal_value formula scale)
			(has? '("DATE" "DATETIME" "TIMESTAMP") type)
			(list (quote sql_temporal_output) formula type (list (quote session_globalvar) "time_zone"))
			formula))))

(define sql_annotate_query_outputs (lambda (query external_output)
	(begin
		(define raw_block (normalize_query_ast query))
		(if (and (not external_output) (query_block? raw_block)
			(not (nil? (qassoc_get (qb_facts raw_block) (quote result-types) nil))))
			raw_block
			(begin
				/* Preserve primary-key functional dependencies before expanding stars
				into the external typed projection. */
				(define block (if (query_block? raw_block) (expand_grouped_query_block raw_block) raw_block))
				(if (query_block? block) (begin
					/* Publish each derived producer's descriptor once before its parent
					reads it. Presentation formatting belongs only to external outputs. */
					(define sources (map (qb_sources block) (lambda (src)
						(if (or (query_block? (source_relation src)) (union_block? (source_relation src)))
							(source_with_relation src (sql_annotate_query_outputs (source_relation src) false)) src))))
					(define group_collations (coalesceNil (qassoc_get (qb_facts block) 'group-value-collations nil)
						(sql_group_value_collations_using sources block sql_bound_expr_info)))
					/* Types are derived after column resolution, within this one immutable
					producer scope. Repeated formulas can reuse their compiled triple;
					every output still emits its formula and owns its presentation below.
					No SQL value or cross-query/source binding enters this directory. */
					(define compiled_expressions (make_structural_catalog 'ast))
					(define expression_info (lambda (expr) (begin
						(define known (compiled_expressions expr))
						(if (not (nil? known)) known
							(begin
								(define info (sql_bound_expr_info sources expr))
								(compiled_expressions expr info)
								info)))))
					/* Keep each original expression next to its one resolved triple. The
					pair is positional, so duplicate titles cannot select an earlier value. */
					(define outputs (map_assoc (expand_query_block_fields sources (qb_fields block) '())
						(lambda (_title expr) (list expr (expression_info expr)))))
					(make_query_block (qb_schema block) sources
						(if external_output
							(map_assoc outputs (lambda (_title output) (sql_output_formula (cadr output))))
							/* An unchanged bound expression already carries its contract in its
							SQL syntax/source. Preserve its canonical logical identity. Changed
							compiler formulas keep the resolved triple until late lowering. */
							(map_assoc outputs (lambda (_title output) (begin
								(define expression (car output))
								(define info (cadr output))
								(if (expression_equal? expression (sql_info_formula info)) expression
									(list (quote sql_type_expr) (sql_info_formula info)
										(sql_info_datatype info) (sql_info_collation info)))))))
						(qb_where block) (qb_group block) (qb_having block) (qb_order block)
						(qb_limit block) (qb_offset block) (qb_hidden block) (qb_stages block)
						(qassoc_set (qassoc_set (qb_facts block) 'group-value-collations group_collations) (quote result-types)
							(map_assoc outputs (lambda (_title output)
								(sql_info nil (sql_info_datatype (cadr output)) (sql_info_collation (cadr output))))))))
					(union_block? block)
					(make_union_block (union_mode block) (map (union_branches block) (lambda (branch) (sql_annotate_query_outputs branch external_output)))
						(union_order block) (union_limit block) (union_offset block) (union_facts block))
					block))))))

(define annotate_sql_outputs (lambda (query)
	(sql_annotate_query_outputs query true)))

(define sql_duplicate_update_value (lambda (database name value incoming_alias tx planning_session)
	(begin
		(define declarations (sql_relation_declarations database name tx))
		(sql_guard_source_declarations database name declarations planning_session)
		(define row_source (lambda (alias)
			(source_with_declarations (list alias database name false nil nil) declarations)))
		(define target (row_source name))
		(define sources (if (nil? incoming_alias) (list target) (list target (row_source incoming_alias))))
		(define context (binding_root_context (list sources value) "duplicate-update" planning_session))
		(define entries (binding_scope_entries sources '() "duplicate-update" context 0))
		(define scopes (if (or (not (nil? incoming_alias)) (equal?? name "VALUES")) (list entries)
			(list entries (binding_scope_entries (list (row_source "VALUES")) '() "duplicate-update" context 0))))
		(define bound (bind_query_expr scopes value "duplicate-update" context))
		(sql_type_formula (map (merge scopes) binding_entry_source) bound))))
