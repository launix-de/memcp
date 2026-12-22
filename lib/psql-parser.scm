/*
Copyright (C) 2023-2026  Carl-Philip Hänsch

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

/* Table declarations return a completion tag to the PostgreSQL frontend.
The transport chooses its representation after successful execution.
https://www.postgresql.org/docs/current/libpq-exec.html#LIBPQ-PQCMDTUPLES */
(define psql_command_tag (lambda (result) (match result
	'(kind tag) (if (and (string? kind) (equal? kind "psql-command-complete")) tag nil)
	_ nil)))

(define sql_builtins (coalesce sql_builtins (newsession)))

/* PostgreSQL chooses omitted FK names at CREATE execution, against the current
namespace plus every explicit name in this command. Keep SQL naming here;
native publication still atomically rejects a concurrent namespace collision.
There is no typed native name-conflict witness to support a selective retry.
https://github.com/postgres/postgres/blob/REL_18_STABLE/src/backend/catalog/pg_constraint.c
https://github.com/postgres/postgres/blob/REL_18_STABLE/src/backend/commands/indexcmds.c */
(define psql_constraint_object_name (lambda (table addition label) (begin
	(define first (strlen table))
	(define second (strlen addition))
	(define available (- 61 (strlen label)))
	/* Equivalent to makeObjectName's longest-component-first byte reduction;
	on a tie the second component loses a byte first. Clip scalars afterwards. */
	(define lengths (if (<= (+ first second) available) (list first second)
		(and (> first second) (>= available (* 2 second))) (list (- available second) second)
		(and (> second first) (>= available (* 2 first))) (list first (- available first))
		(list (ceil (/ available 2)) (floor (/ available 2)))))
	(concat (utf8_prefix table (car lengths)) "_"
		(utf8_prefix addition (cadr lengths)) "_" label))))

(define psql_foreign_name_addition (lambda (columns) (begin
	/* ChooseForeignKeyConstraintNameAddition needs at most NAMEDATALEN bytes
	before final object-name clipping. Identifier prefixes remain whole UTF-8. */
	(define collect (lambda (remaining result)
		(if (or (equal? remaining '()) (>= (strlen result) 64)) result
			(collect (cdr remaining) (concat result (if (equal? result "") "" "_")
				(utf8_prefix (car remaining) 63))))))
	(collect columns ""))))

(define psql_foreign_definitions (lambda (schema table_name definitions tx)
	(if (nil? (find definitions (lambda (definition) (match definition
		(cons "foreign" (cons name _)) (nil? name)
		_ false)) nil)) definitions
		(begin
			/* SHOW is an immutable declaration read with the executing transaction,
			including its pending names. No row/catalog query or parse-time lookup. */
			(define existing (merge (map (show schema false tx) (lambda (name) (begin
				(define declarations (show (table schema false name false tx) "declarations" tx))
				(define constraints (declarations "constraints"))
				(merge
					(map (declarations "columns") (lambda (column) (column "DefaultName")))
					(map (constraints "Unique") (lambda (key) (sql_key_constraint_name key)))
					(map (constraints "ForeignKeys") (lambda (key) (key "Id")))
					(map (constraints "Checks") (lambda (check) (check "Id")))))))))
			(define explicit (merge (map definitions (lambda (definition) (match definition
				(cons "foreign" (cons name _)) (if (nil? name) '() (list name))
				(cons "unique" (cons name _)) (list name)
				_ '())))))
			/* The native SimpleFold relation also covers Kelvin/long-s. Sort the
			cold namespace once; suffix trials must not walk every declaration. */
			(define less (collate "unicode-simple-fold" false))
			(define namespace (sort (filter (merge existing explicit) string?) less))
			(define contains (lambda (candidate low high)
				(if (>= low high) false (begin
					(define middle (floor (/ (+ low high) 2)))
					(define current (nth namespace middle))
					(if (equal?? candidate current) true
						(less candidate current) (contains candidate low middle)
						(contains candidate (+ middle 1) high))))))
			(define next_suffix (newsession))
			(define available (lambda (addition reserved number) (begin
				(define candidate (psql_constraint_object_name table_name addition
					(concat "fkey" (if (equal? number 0) "" (concat number)))))
				(if (or (contains candidate 0 (count namespace))
					(not (nil? (find reserved (lambda (name) (equal?? name candidate)) nil))))
					(available addition reserved (+ number 1))
					(begin (next_suffix addition (+ number 1)) candidate)))))
			(define result (reduce definitions (lambda (state definition) (match definition
				(cons "foreign" (cons name (cons columns rest)))
				(if (nil? name) (begin
					(define addition (psql_foreign_name_addition columns))
					(define generated (available addition (car state) (coalesce (next_suffix addition) 0)))
					(list (cons generated (car state))
						(cons (cons "foreign" (cons generated (cons columns rest))) (cadr state))))
					(list (car state) (cons definition (cadr state))))
				_ (list (car state) (cons definition (cadr state))))) (list '() '())))
			(reverse (cadr result))))))

/* PostgreSQL index names belong to the schema. Only declaration metadata
participates in lookup. Adaptive indexes have no SQL identity.
https://www.postgresql.org/docs/18/sql-createindex.html */
(define psql_index_owner (lambda (database name tx) (begin
	(schema_read tx database)
	(define named (lambda (entry) (equal? (entry "Id") name)))
	(define owners (filter (show database false tx) (lambda (relation) (begin
		(define target (table database false relation false tx))
		(or (not (nil? (find (show target "logical_indexes" tx) named nil)))
			(not (nil? (find ((show target "constraints" tx) "Unique") named nil))))))))
	(if (empty_list? owners) nil (equal? 1 (count owners)) (car owners)
		(error "ambiguous index name: " name)))))

(define psql_create_relation (lambda (schema name definitions options ifnotexists tx)
	/* Preserve the native IF NOT EXISTS fast path, including its initialization
	barrier, without preparing declarations for a relation already present. */
	(if (if ifnotexists (not (nil? (table schema false name false tx))) false)
		(createtable schema name definitions options ifnotexists tx)
		(psql_index_owner schema name tx)
		(if ifnotexists false (error "relation already exists: " name))
		(createtable schema name
			/* Child parser actions have their own lexical scope. Complete omitted
			UNIQUE names here, where the actual target relation is available, before
			foreign-name allocation reserves all declaration names in this CREATE. */
			(psql_foreign_definitions schema name
				(map definitions (lambda (definition) (match definition
					(cons "unique" (cons key (cons columns rest)))
					(if (nil? key)
						(cons "unique" (cons (reduce columns (lambda (a b) (concat a "_" b)) name)
							(cons columns rest))) definition)
					_ definition))) tx) options ifnotexists tx))))

(define psql_identifier_unquoted (parser (not
	(regex "[a-zA-Z_][a-zA-Z0-9_]*")
	/* exceptions for things that can't be identifiers */
	(atom "NOT" true)
	(atom "IN" true)
	(atom "AS" true)
	(atom "ON" true)
	(atom "WHERE" true)
	(atom "GROUP" true)
	(atom "HAVING" true)
	(atom "BY" true)
	(atom "VALUES" true)
	(atom "FROM" true)
	(atom "FROM" true)
	(atom "LEFT" true)
	(atom "RIGHT" true)
	(atom "INNER" true)
	(atom "OUTER" true)
	(atom "CROSS" true)
	(atom "JOIN" true)
	(atom "SELECT" true)
	(atom "UNION" true)
	(atom "ALL" true)
	(atom "INSERT" true)
	(atom "ORDER" true)
	(atom "LIMIT" true)
	(atom "DELIMITER" true)
	(atom "TRIM" true)
	(atom "LTRIM" true)
	(atom "RTRIM" true)
	(atom "BETWEEN" true)
	(atom "INTERVAL" true)
	(atom "DIV" true)
)))
(define psql_identifier_quoted (parser '("\"" (define id (regex "(?:[^\"])+" false false)) "\"") (regexp_replace id "\\\\[\\\\'\"nr0]" sql_string_unescape))) /* with double quote */
(define psql_identifier (parser (define x (or psql_identifier_unquoted psql_identifier_quoted)) x))

(define psql_column (parser (or
	(parser '((define tbl psql_identifier_unquoted) "." (define col psql_identifier_unquoted)) '((quote get_column) tbl true col true))
	(parser '((define tbl psql_identifier_unquoted) "." (define col psql_identifier_quoted)) '((quote get_column) tbl true col false))
	(parser '((define tbl psql_identifier_quoted) "." (define col psql_identifier_unquoted)) '((quote get_column) tbl false col true))
	(parser '((define tbl psql_identifier_quoted) "." (define col psql_identifier_quoted)) '((quote get_column) tbl false col false))
	(parser (define col psql_identifier_quoted) '((quote get_column) nil true col false))
	(parser (define col psql_identifier_unquoted) '((quote get_column) nil true col true))
)))


/* NULL comparison in UNIQUE keys is a declaration option, not an expression type. */
(define psql_unique_null_policy (parser (or
	(parser '((atom "NULLS" true) (atom "NOT" true) (atom "DISTINCT" true)) true)
	(parser '((atom "NULLS" true) (atom "DISTINCT" true)) false)
	(parser empty false)
)))

(define psql_make_column_attributes (lambda (psql_expression) (parser (define sub (* (or
	(parser '((atom "PRIMARY" true) (atom "KEY" true)) '("primary" true))
	(parser (atom "PRIMARY" true) '("primary" true))
	(parser '((atom "UNIQUE" true) (atom "KEY" true) (define equalnulls psql_unique_null_policy)) '("unique" true "nulls_not_distinct" equalnulls))
	(parser '((atom "UNIQUE" true) (define equalnulls psql_unique_null_policy)) '("unique" true "nulls_not_distinct" equalnulls))
	(parser (atom "AUTO_INCREMENT" true) '("auto_increment" true))
	(parser '((atom "NOT" true) (atom "NULL" true)) '("null" false))
	(parser (atom "NULL" true) '("null" true))
	(parser '((atom "DEFAULT" true) (define generator sql_uuid_default)) '("default_expression" generator))
	(parser '((atom "DEFAULT" true) (define default psql_expression)) '("default" default))
	(parser '((atom "ON" true) (atom "UPDATE" true) (define default psql_expression)) '("update" default))
	(parser '((atom "COMMENT" true) (define comment psql_expression)) '("comment" comment))
	(parser '((atom "COLLATE" true) (define comment sql_identifier)) '("collate" comment))
	(parser (atom "UNSIGNED" true) '()) /* ignore */
	/* TODO: GENERATED ALWAYS AS expr */
))) (merge sub))))

(define psql_int (parser (define x (regex "-?[0-9]+")) (simplify x)))
/* PostgreSQL assigns literal types from lexical syntax before column binding.
A decimal point or exponent denotes NUMERIC even when its value is integral.
https://www.postgresql.org/docs/18/sql-syntax-lexical.html#SQL-SYNTAX-CONSTANTS */
(define psql_numeric_literal (lambda (token) (begin
	(define integer (regexp_test token "^-?[0-9]+$"))
	(define negative (equal? (substr token 0 1) "-"))
	(define digits (regexp_replace token "^-?0*" ""))
	(define within (lambda (positive negative_bound) (begin
		(define bound (if negative negative_bound positive))
		(or (< (strlen digits) (strlen bound))
			(and (equal? (strlen digits) (strlen bound)) (<= digits bound))))))
	(define datatype (if (not integer) "NUMERIC"
		(within "2147483647" "2147483648") "INT"
		(within "9223372036854775807" "9223372036854775808") "BIGINT" "NUMERIC"))
	(list 'sql_type_expr (simplify token) datatype nil))))
(define psql_number (parser (define x (regex "-?(?:[0-9]+\.?[0-9]*|\.[0-9]+)(?:e[+-]?[0-9]+)?" true)) (psql_numeric_literal x)))
(define psql_interval_unit (parser '((define unit psql_identifier_unquoted) (? "(" (regex "[0-9]+") ")")) unit))

(define psql_string (parser (or
	(parser '((atom "'" false) (define x (regex "(\\\\.|[^\\'])*" false false)) (atom "'" false false)) (regexp_replace x "\\\\[\\\\'\"nr0]" sql_string_unescape))
)))

/* SQL modulo expression: uses native mod builtin (NULL-safe, div-by-zero returns NULL) */
(define psql_mod_expr (lambda (a b) '('mod a b)))

/* Fold only syntax-owned literal terminals. Keep their SQL contracts on
folded formulas; raw Scmer values never establish a mutation key proof. */
(define psql_literal_arithmetic (lambda (operation a b) (match a
	((symbol sql_type_expr) left left_type _left_collation)
	(match b
		((symbol sql_type_expr) right right_type _right_collation)
		(if (and (number? left) (number? right)) (begin
			(define datatype (if (or (equal? left_type "NUMERIC") (equal? right_type "NUMERIC")) "NUMERIC"
				(or (equal? left_type "BIGINT") (equal? right_type "BIGINT")) "BIGINT" "INT"))
			(if (equal? datatype "NUMERIC") true (begin
				(define minimum (if (equal? datatype "INT") -2147483648 -9223372036854775808))
				(define maximum (if (equal? datatype "INT") 2147483647 9223372036854775807))
				(define overflow (if (equal? operation "add")
					(or (and (> right 0) (> left (- maximum right)))
						(and (< right 0) (< left (- minimum right))))
					(or (and (> right 0) (< left (+ minimum right)))
						(and (< right 0) (> left (+ maximum right))))))
				(if overflow (error "integer out of range") true)))
			(list 'sql_type_expr
				(if (equal? operation "add") (sql_add_numeric_literals left right) (sql_sub_numeric_literals left right))
				datatype nil)) nil)
		_ nil)
	_ nil)))
(define psql_add_expr (lambda (a b)
	(coalesceNil (psql_literal_arithmetic "add" a b) '((quote +) a b))))
(define psql_sub_expr (lambda (a b)
	(coalesceNil (psql_literal_arithmetic "subtract" a b) '((quote pg_subtract) a b))))

(define psql_fold_additive_term (lambda (acc term)
	(match term
		'("add" value) (psql_add_expr acc value)
		'("sub" value) (psql_sub_expr acc value)
		'("date_add" value unit) '('date_add acc value unit)
		'("date_sub" value unit) '('date_sub acc value unit))))

(define psql_fold_multiplicative_term (lambda (acc term)
	(match term
		'("multiply" value) '((quote *) acc value)
		'("divide" value) '((quote div_null) acc value)
		'("intdiv" value) '((quote intdiv) acc value)
		'("modulo" value) (psql_mod_expr acc value))))

(define psql_comparison_expr (lambda (op a b)
	(match op
		"eq" '((quote equal??) a b)
		"ne" '((quote sql_not) '((quote equal??) a b))
		"le" '((quote <=) a b)
		"ge" '((quote >=) a b)
		"lt" '((quote <) a b)
		"gt" '((quote >) a b))))

(define psql_type (parser (or
	(parser '((atom "character" true) (atom "varying" true)) "varying")
	(parser '((atom "double" true) (atom "precision" true)) "double")
	/* PostgreSQL timezone-aware types */
	(parser '((atom "TIMESTAMP" true) (atom "WITH" true) (atom "TIME" true) (atom "ZONE" true)) "TIMESTAMP")
	(parser '((atom "TIMESTAMP" true) (atom "WITHOUT" true) (atom "TIME" true) (atom "ZONE" true)) "DATETIME")
	(parser (atom "TIMESTAMPTZ" true) "TIMESTAMP")
	(parser '((atom "TIME" true) (atom "WITH" true) (atom "TIME" true) (atom "ZONE" true)) "TIME")
	(parser (atom "TIMETZ" true) "TIME")
	psql_identifier
)))

(define psql_window (lambda (name args spec)
	(if (and (has? '("COUNT" "SUM" "AVG" "MIN" "MAX") name) (not (empty_list? (cadr spec))))
		(error "ordered aggregate windows require default-frame support")
		'('window_func name args spec))))

(define psql_nonindex_relation? (lambda (database name tx)
	(or (not (nil? (table database false name false tx)))
		(not (nil? (sql_view_definition_identity tx database name))))))

(define psql_create_index (lambda (database relation name columns unique options if_absent tx) (begin
	(schema_read tx "system")
	(schema_read tx database)
	(define target (table database false relation false tx))
	(if (nil? target) (error "relation does not exist: " relation) true)
	(if (or (psql_nonindex_relation? database name tx)
		(not (nil? (psql_index_owner database name tx))))
		(if if_absent true (error "relation already exists: " name))
		(if (create_index target name columns unique tx options)
			true (error "index already exists: " name)))
	'("psql-command-complete" "CREATE INDEX"))))

(define parse_psql (lambda (schema s policy planning_session tx) (begin
	(define parse_started_ns (nanotime))

	/* counter for positional $N placeholders: each $N compiles to (session "vN") */
	(define placeholder_counter (newsession))
	(placeholder_counter "n" 0)

	/* derive the description of a column from its expression */
	(define extract_title (lambda (expr) (match expr
		'((symbol get_column) nil _ col _) col
		'((symbol get_column) tblvar _ col _) col /* x.y -> (concat tblvar "." col) */
		'((symbol count_distinct) _) "count"
		'((symbol sql_avg_divide) _ _) "avg"
		'((symbol aggregate) _ (symbol sql_sum_reduce) _) "sum"
		'((symbol aggregate) _ (symbol +) 0) "count"
		'((symbol aggregate) _ (symbol min) _) "min"
		'((symbol aggregate) _ (symbol max) _) "max"
		(cons sym args) /* function call */ (concat (cons sym (map args extract_title)))
		(concat expr)
	)))

	/* merge two arrays into a dict */
	(define zip_cols (lambda(cols tuple) (match cols
		(cons col cols) (cons col (cons (car tuple) (zip_cols cols (cdr tuple))))
		'()
	)))

	/* helper function for triggers and ON DUPLICATE: every column is just a symbol */
	(define replace_stupid (lambda (expr) (match expr
		'('get_column "VALUES" _ col _) (symbol (concat "NEW." col))
		'('get_column "excluded" _ col _) (symbol (concat "NEW." col))
		'('get_column _ _ col _) (symbol col) /* TODO: case matching */
		(cons head tail) (cons head (map tail replace_stupid))
		expr
	)))
	/* helper function for triggers and ON DUPLICATE: extract all used columns */
	(define extract_stupid (lambda (expr) (match expr
		'('get_column "VALUES" _ col _) '((concat "NEW." col))
		'('get_column "excluded" _ col _) '((concat "NEW." col))
		'('get_column _ _ col _) '(col)
		(cons head tail) (merge_unique (map tail extract_stupid))
		'()
	)))
	(define psql_setval_command (lambda (seq_name value_expression called_expression) (begin
		(define val (sql_type_lower_annotations '() value_expression))
		(define is_called (sql_type_lower_annotations '() called_expression))
		(match (replace seq_name "\"" "")
			(regex "^[^.]+\\.(.*)_(.*?)_seq\\z" _ tbl col)
			'((quote altercolumn) '((quote table) schema false tbl false (quote tx)) col "auto_increment"
				'((quote if) is_called
					val
					'((quote if) '((quote >) val 1) '((quote -) val 1) 1)) (quote tx))
			(error "unknown pg_catalog key: " seq_name))
	)))

	/* TODO: (expr), a + b, a - b, a * b, a / b */
	(define psql_expression (parser (or
		(parser '((atom "@" true) (define var psql_identifier_unquoted) (atom ":=" true) (define value psql_expression)) '((quote session) var value))
		(parser '((define a psql_expression1) (atom "OR" true) (define b (+ psql_expression1 (atom "OR" true)))) (cons (quote or) (cons a b)))
		psql_expression1
	)))
	(define psql_expression1 (parser (or
		(parser '((define a psql_expression2) (atom "AND" true) (define b (+ psql_expression2 (atom "AND" true)))) (cons (quote and) (cons a b)))
		psql_expression2
	)))

	(define psql_in_values (parser (or
		(parser '("(" "?*" ")") (sql_in_array_parameter placeholder_counter))
		(parser '("(" (define values (+ psql_expression ",")) ")") (cons list values)))))

	(define psql_expression2 (parser (or
		/* SQL prefix NOT binds below comparison predicates and above AND/OR. */
		(parser '((atom "NOT" true) (atom "EXISTS" true) "(" (define sub psql_select) ")") (list (quote not) (list (quote inner_select_exists) sub)))
		(parser '((atom "NOT" true) (define expr psql_expression2)) '('sql_not expr))
		/* PostgreSQL jsonb operators. */
		(parser '((define a psql_expression3) "@>" (define b psql_expression2)) '('json_contains a b))
		(parser '((define a psql_expression3) "<@" (define b psql_expression2)) '('json_contains b a))
		(parser '((define a psql_expression3) "?|" (define b psql_expression2)) '('pg_jsonb_exists a b "one"))
		(parser '((define a psql_expression3) "?&" (define b psql_expression2)) '('pg_jsonb_exists a b "all"))
		(parser '((define a psql_expression3) "@?" (define b psql_expression2)) '('pg_jsonb_path_exists a b))
		(parser '((define a psql_expression3) "@@" (define b psql_expression2)) '('pg_jsonb_path_match a b))
		(parser '((define a psql_expression3) "?" (define b psql_expression2)) '('pg_jsonb_exists a b "one"))
		(parser '((define a psql_expression3) "||" (define b psql_expression2)) '('pg_jsonb_concat a b))
		/* IN (SELECT ...) and NOT IN (SELECT ...) -> pseudo operator, planner will lower or reject */
		(parser '((define a psql_expression3) (atom "IN" true) "(" (define sub psql_select) ")") '('inner_select_in a sub))
		(parser '((define a psql_expression3) (atom "NOT" true) (atom "IN" true) "(" (define sub psql_select) ")") (list (quote not) (list (quote inner_select_in) a sub)))
		(parser '((define a psql_expression3) (define op (or
			(parser "==" "eq")
			(parser "=" "eq")
			(parser "<>" "ne")
			(parser "!=" "ne")
			(parser "<=" "le")
			(parser ">=" "ge")
			(parser "<" "lt")
			(parser ">" "gt")
		)) (define b psql_expression2)) (psql_comparison_expr op a b))
		/* ILIKE is Postgres case-insensitive LIKE. */
		(parser '((define a psql_expression3) (atom "NOT" true) (atom "ILIKE" true) (define b psql_expression2)) '('sql_not '('strlike a b "utf8mb4_general_ci")))
		(parser '((define a psql_expression3) (atom "ILIKE" true) (define b psql_expression2)) '('strlike a b "utf8mb4_general_ci"))
		(parser '((define a psql_expression3) (atom "COLLATE" true) (define collation psql_identifier) (atom "LIKE" true) (define b psql_expression2)) '('strlike_cs a b collation))
		/* Postgres LIKE is case-sensitive by default. */
		(parser '((define a psql_expression3) (atom "NOT" true) (atom "LIKE" true) (define b psql_expression2)) '('sql_not '('strlike_cs a b)))
		(parser '((define a psql_expression3) (atom "LIKE" true) (define b psql_expression2)) '('strlike_cs a b))
		/* REGEXP/RLIKE/~ operator: expr ~ 'pattern' -> regexp_test(expr, pattern) */
		(parser '((define a psql_expression3) "~" (define b psql_expression2)) '('regexp_test a b))
		(parser '((define a psql_expression3) (atom "REGEXP" true) (define b psql_expression2)) '('regexp_test a b))
		(parser '((define a psql_expression3) (atom "RLIKE" true) (define b psql_expression2)) '('regexp_test a b))
		(parser '((define a psql_expression3) (atom "NOT" true) (atom "REGEXP" true) (define b psql_expression2)) '('sql_not '('regexp_test a b)))
		(parser '((define a psql_expression3) (atom "NOT" true) (atom "RLIKE" true) (define b psql_expression2)) '('sql_not '('regexp_test a b)))
		(parser '((define a psql_expression3) (atom "IN" true) (define b psql_in_values)) '('sql_in b a))
		(parser '((define a psql_expression3) (atom "NOT" true) (atom "IN" true) (define b psql_in_values)) '('sql_not '('sql_in b a)))
		/* BETWEEN operator: expr BETWEEN low AND high -> a >= low AND a <= high */
		(parser '((define a psql_expression3) (atom "BETWEEN" true) (define low psql_expression3) (atom "AND" true) (define high psql_expression3)) (list (quote and) (list (quote >=) a low) (list (quote <=) a high)))
		(parser '((define a psql_expression3) (atom "NOT" true) (atom "BETWEEN" true) (define low psql_expression3) (atom "AND" true) (define high psql_expression3)) (list (quote sql_not) (list (quote and) (list (quote >=) a low) (list (quote <=) a high))))
		psql_expression3
	)))

	(define psql_expression3 (parser '(
		(define a psql_expression4)
		(define terms (* (parser '(
			(define op (or
				(parser "+" "add")
				(parser "-" "sub")
			))
			(define operand (or
				(parser '((atom "INTERVAL" true) (define n psql_expression4) (define unit psql_interval_unit)) '("interval" n unit))
				(parser (define value psql_expression4) '("value" value))
			))
		) (match operand
				'("interval" value unit) (list (concat "date_" op) value unit)
				'("value" value) (list op value)
		)) empty true))
	) (reduce terms psql_fold_additive_term a)))

	(define psql_expression4 (parser '(
		(define a psql_expression5)
		(define terms (* (parser '(
			(define op (or
				(parser "*" "multiply")
				(parser "/" "divide")
				(parser (atom "DIV" true) "intdiv")
				(parser "%" "modulo")
			))
			(define value psql_expression5)
		) (list op value)) empty true))
	) (reduce terms psql_fold_multiplicative_term a)))

	(define psql_expression5 (parser (or
		/* unary minus: -(expr) */
		(parser '("-" (define expr psql_expression6)) (coalesceNil (psql_literal_arithmetic "subtract" (psql_numeric_literal "0") expr) '((quote -) 0 expr)))
		/* PostgreSQL json/jsonb field and array extraction operators. */
		(parser '((define expr psql_expression6) "#>>" (define path psql_expression7)) '('pg_json_extract_path_text expr path))
		(parser '((define expr psql_expression6) "#>" (define path psql_expression7)) '('pg_json_extract_path expr path))
		(parser '((define expr psql_expression6) "#-" (define path psql_expression7)) '('pg_jsonb_delete_path expr path))
		(parser '((define expr psql_expression6) "->>" (define key psql_expression7)) '('json_get expr key true))
		(parser '((define expr psql_expression6) "->" (define key psql_expression7)) '('json_get expr key false))
		(parser '((define expr psql_expression6) (atom "IS" true) (atom "NULL" true)) '('nil? expr))
		(parser '((define expr psql_expression6) (atom "IS" true) (atom "NOT" true) (atom "NULL" true)) '('not '('nil? expr)))
		psql_expression6
	)))

	/* window function OVER() spec: parse PARTITION BY and ORDER BY clauses */
	(define psql_window_orderby_item (parser '(
		(define col psql_expression)
		(define dir (or
			(parser (atom "DESC" true) >)
			(parser (atom "ASC" true) <)
			(parser empty <)
		))
	) (list col dir)))
	(define psql_window_spec (parser '(
		(? (atom "PARTITION" true) (atom "BY" true) (define partition_by (+ psql_expression ",")))
		(? (atom "ORDER" true) (atom "BY" true) (define order_by (+ psql_window_orderby_item ",")))
	) (list (coalesce partition_by '()) (coalesce order_by '()))))


	(define psql_expression7 (parser (or
		/* Scalar subselect in expressions: (SELECT ...) */
		(parser '("(" (define sub psql_select) ")") '('inner_select sub))
		(parser '("(" (define a psql_expression) ")") a)

		/* Recognize DISTINCT (expr) before a speculative window argument
		can treat DISTINCT as a function name. */
		(parser '((atom "COUNT" true) "(" (atom "DISTINCT" true) (define e psql_expression) ")") '('count_distinct e))
		(parser '((atom "SUM" true) "(" (atom "DISTINCT" true) (define s psql_expression) ")")
			(sql_distinct_aggregate_expr s (sql_aggregates "SUM")))
		(parser '((define op (or (parser (atom "MIN" true) 'min) (parser (atom "MAX" true) 'max)))
			"(" (atom "DISTINCT" true) (define s psql_expression) ")") '('aggregate s op nil))

		/* aggregate-as-window: KEYWORD(expr) OVER (...) → window_func node (must precede plain aggregate rules) */
		(parser '((atom "COUNT" true) "(" "*" ")" (atom "OVER" true) "(" (define _over psql_window_spec) ")") (psql_window "COUNT" '() _over))
		(parser '((atom "COUNT" true) "(" (define e psql_expression) ")" (atom "OVER" true) "(" (define _over psql_window_spec) ")") (psql_window "COUNT" (list e) _over))
		(parser '((atom "SUM" true) "(" (define s psql_expression) ")" (atom "OVER" true) "(" (define _over psql_window_spec) ")") (psql_window "SUM" (list s) _over))
		(parser '((atom "AVG" true) "(" (define s psql_expression) ")" (atom "OVER" true) "(" (define _over psql_window_spec) ")") (psql_window "AVG" (list s) _over))
		(parser '((atom "MIN" true) "(" (define s psql_expression) ")" (atom "OVER" true) "(" (define _over psql_window_spec) ")") (psql_window "MIN" (list s) _over))
		(parser '((atom "MAX" true) "(" (define s psql_expression) ")" (atom "OVER" true) "(" (define _over psql_window_spec) ")") (psql_window "MAX" (list s) _over))
		(parser '((define fn psql_identifier_unquoted) "(" (define args (* psql_expression ",")) ")" (atom "OVER" true) "(" (define spec psql_window_spec) ")") (psql_window (toUpper fn) args spec))

		/* EXISTS (SELECT ...) */
		(parser '((atom "EXISTS" true) "(" (define sub psql_select) ")") '('inner_select_exists sub))
		(parser '((atom "ARRAY" true) "[" (define values (* psql_expression ",")) "]") (cons (quote pg_json_build_array) values))
		(parser '((atom "ROW" true) "(" (define values (* psql_expression ",")) ")") (cons (quote pg_json_build_array) values))
		(parser '((atom "CASE" true) (define conditions (+ (parser '((atom "WHEN" true) (define a psql_expression) (atom "THEN" true) (define b psql_expression)) '(a b)))) (? (atom "ELSE" true) (define elsebranch psql_expression)) (atom "END" true)) (merge '((quote if)) (merge conditions) '(elsebranch)))

		(parser '((atom "COUNT" true) "(" "*" ")") '((quote aggregate) 1 (quote +) 0))
		/* COUNT(expr): count non-NULL values -> map to (if (nil? expr) 0 1), reduce +, neutral 0 */
		(parser '((atom "COUNT" true) "(" (define e psql_expression) ")") '('aggregate '((quote if) '((quote nil?) e) 0 1) (quote +) 0))
		(parser '((atom "SUM" true) "(" (? (atom "ALL" true)) (define s psql_expression) ")")
			(begin (define d (sql_aggregates "SUM")) '('aggregate s (car d) (cadr d))))
		(parser '((atom "AVG" true) "(" (define s psql_expression) ")")
			(sql_avg_expr s (sql_aggregates "SUM") (sql_aggregates "COUNT")))
		(parser '((atom "MIN" true) "(" (? (atom "ALL" true)) (define s psql_expression) ")") '('aggregate s 'min nil))
		(parser '((atom "MAX" true) "(" (? (atom "ALL" true)) (define s psql_expression) ")") '('aggregate s 'max nil))
		/* PostgreSQL strict JSON aggregates omit SQL NULL before collection. */
		(parser '((or (atom "JSON_AGG_STRICT" true) (atom "JSONB_AGG_STRICT" true)) "(" (define value psql_expression) ")")
			(json_arrayagg_expr value true))
		(parser '((or (atom "JSON_AGG" true) (atom "JSONB_AGG" true)) "(" (define value psql_expression) ")")
			(json_arrayagg_expr value false))
		(parser '((atom "JSON_ARRAYAGG" true) "(" (define value psql_expression) (atom "ORDER" true) (atom "BY" true) psql_expression (atom "ABSENT" true) (atom "ON" true) (atom "NULL" true) (atom "RETURNING" true) psql_type ")")
			(json_arrayagg_expr value true))
		(parser '((or
			(atom "JSON_OBJECT_AGG_UNIQUE_STRICT" true) (atom "JSONB_OBJECT_AGG_UNIQUE_STRICT" true)
			(atom "JSON_OBJECT_AGG_STRICT" true) (atom "JSONB_OBJECT_AGG_STRICT" true))
			"(" (define key psql_expression) "," (define value psql_expression) ")")
			'('aggregate '('json_objectagg_entry key value true) 'json_objectagg_reduce nil))
		(parser '((or
			(atom "JSON_OBJECT_AGG" true) (atom "JSONB_OBJECT_AGG" true)
			(atom "JSON_OBJECT_AGG_UNIQUE" true) (atom "JSONB_OBJECT_AGG_UNIQUE" true))
			"(" (define key psql_expression) "," (define value psql_expression) ")")
			'('aggregate '('json_objectagg_entry key value false) 'json_objectagg_reduce nil))
		(parser '((atom "JSON_OBJECTAGG" true) "(" (define key psql_expression) (atom "VALUE" true) (define value psql_expression)
			(atom "ABSENT" true) (atom "ON" true) (atom "NULL" true) (atom "WITH" true) (atom "UNIQUE" true) (atom "KEYS" true)
			(atom "RETURNING" true) psql_type ")")
			'('aggregate '('json_objectagg_entry key value true) 'json_objectagg_reduce nil))
		(parser '((atom "GROUP_CONCAT" true) "(" (define s psql_expression) (atom "SEPARATOR" true) (define sep psql_expression) ")") '('aggregate '('concat s) '('lambda '('a 'b) '('if '('nil? 'a) 'b '('concat 'a sep 'b))) nil))
		(parser '((atom "GROUP_CONCAT" true) "(" (define s psql_expression) ")") '('aggregate '('concat s) '('lambda '('a 'b) '('if '('nil? 'a) 'b '('concat 'a "," 'b))) nil))

		(parser '((atom "DATABASE" true) "(" ")") schema)
		(parser '((atom "UNIX_TIMESTAMP" true) "(" ")") '('unix_timestamp))
		(parser '((atom "UNIX_TIMESTAMP" true) "(" (define p psql_expression) ")") '('unix_timestamp p))
		/* CURRENT_DATE / CURRENT_DATE() */
		(parser '((atom "CURRENT_DATE" true) "(" ")") '('current_date))
		(parser (atom "CURRENT_DATE" true) '('current_date))
		/* CURRENT_TIMESTAMP / CURRENT_TIMESTAMP() */
		(parser '((atom "CURRENT_TIMESTAMP" true) "(" ")") '('now))
		(parser (atom "CURRENT_TIMESTAMP" true) '('now))
		/* EXTRACT(field FROM expr) */
		(parser '((atom "EXTRACT" true) "(" (define field psql_identifier_unquoted) (atom "FROM" true) (define e psql_expression) ")") '('extract_date e field))
		/* TIMESTAMPDIFF(unit, dt1, dt2) — unit is a keyword, not a column */
		(parser '((atom "TIMESTAMPDIFF" true) "(" (define unit psql_identifier_unquoted) "," (define dt1 psql_expression) "," (define dt2 psql_expression) ")") '('timestampdiff unit dt1 dt2))
		/* DATE_ADD(expr, INTERVAL n UNIT) / DATE_SUB(expr, INTERVAL n UNIT) */
		(parser '((atom "DATE_ADD" true) "(" (define e psql_expression) "," (atom "INTERVAL" true) (define n psql_expression) (define unit psql_identifier_unquoted) ")") '('date_add e n unit))
		(parser '((atom "DATE_SUB" true) "(" (define e psql_expression) "," (atom "INTERVAL" true) (define n psql_expression) (define unit psql_identifier_unquoted) ")") '('date_sub e n unit))
		(parser '((atom "JSON_OBJECT" true) "(" (atom "ARRAY" true) "[" (define values (* psql_expression ",")) "]" ")") (list (quote pg_json_object) (cons (quote pg_json_build_array) values)))
		(parser '((atom "JSON_ARRAY" true) "(" (define values (* psql_expression ",")) (atom "ABSENT" true) (atom "ON" true) (atom "NULL" true) (atom "RETURNING" true) psql_type ")")
			(cons (quote pg_json_array_absent) values))
		(parser '((atom "JSON_ARRAY" true) "(" (define values (* psql_expression ",")) (atom "NULL" true) (atom "ON" true) (atom "NULL" true) (? (atom "RETURNING" true) psql_type) ")")
			(cons (quote pg_json_build_array) values))
		(parser '((atom "JSON_OBJECT" true) "(" (define pairs (* (parser '((define key psql_expression) (or (atom "VALUE" true) ":") (define value psql_expression)) '(key value)) ","))
			(? (or (parser '((atom "WITH" true) (atom "UNIQUE" true) (atom "KEYS" true)) true) (parser '((atom "WITHOUT" true) (atom "UNIQUE" true) (atom "KEYS" true)) false)))
			(? (atom "RETURNING" true) psql_type) ")")
			(cons (quote pg_json_build_object) (merge pairs)))
		(parser '((atom "JSON_EXISTS" true) "(" (define doc psql_expression) "," (define path psql_expression)
			(atom "PASSING" true) (define variable psql_expression) (atom "AS" true) (define variable_name psql_identifier)
			(atom "FALSE" true) (atom "ON" true) (atom "ERROR" true) ")")
			'('pg_jsonb_path_exists doc path '('pg_json_build_object variable_name variable)))
		(parser '((atom "JSON_EXISTS" true) "(" (define doc psql_expression) "," (define path psql_expression) ")") '('pg_jsonb_path_exists doc path))
		(parser '((atom "JSON_QUERY" true) "(" (define doc psql_expression) "," (define path psql_expression)
			(atom "WITH" true) (atom "CONDITIONAL" true) (atom "ARRAY" true) (atom "WRAPPER" true)
			(atom "KEEP" true) (atom "QUOTES" true) (atom "ON" true) (atom "SCALAR" true) (atom "STRING" true) ")")
			'('pg_jsonb_path_query_first doc path))
		(parser '((atom "JSON_VALUE" true) "(" (define doc psql_expression) "," (define path psql_expression)
			(atom "RETURNING" true) psql_type (atom "DEFAULT" true) (define fallback psql_expression) (atom "ON" true) (atom "EMPTY" true)
			(atom "ERROR" true) (atom "ON" true) (atom "ERROR" true) ")") '('simplify '('pg_json_value doc path nil fallback)))
		(parser '((atom "JSON_SERIALIZE" true) "(" (define value psql_expression) (atom "RETURNING" true) psql_type ")") '('pg_json_serialize value))
		/* DATE('str') - parse date string; DATE(expr) - truncate to day */
		(parser '((atom "DATE" true) (define s psql_string)) '('date_trunc_day '('parse_date s)))
		(parser '((atom "DATE" true) "(" (define e psql_expression) ")") '('date_trunc_day e))
		/* SUBSTRING(expr FROM start FOR len) - SQL standard syntax */
		(parser '((atom "SUBSTRING" true) "(" (define s psql_expression) (atom "FROM" true) (define start psql_expression) (atom "FOR" true) (define len psql_expression) ")") '((quote sql_substr) s start len))
		/* IFNULL(val, default) - alias for COALESCE with 2 args */
		(parser '((atom "IFNULL" true) "(" (define a psql_expression) "," (define b psql_expression) ")") '((quote coalesceNil) a b))
		/* CONVERT(expr, type) */
		(parser '((atom "CONVERT" true) "(" (define p psql_expression) "," (atom "DECIMAL" true) (? "(" psql_int (? "," psql_int) ")") ")") '('simplify p))
		(parser '((atom "CONVERT" true) "(" (define p psql_expression) "," (atom "UNSIGNED" true) ")") '('simplify p))
		(parser '((atom "CONVERT" true) "(" (define p psql_expression) "," (atom "SIGNED" true) ")") '('simplify p))
		(parser '((atom "CONVERT" true) "(" (define p psql_expression) "," (atom "INTEGER" true) ")") '('simplify p))
		(parser '((atom "CAST" true) "(" (define p psql_expression) (atom "AS" true) (atom "UUID" true) ")") '('uuid_parse p))
		(parser '((atom "CAST" true) "(" (define p psql_expression) (atom "AS" true) (atom "UNSIGNED" true) ")") (sql_cast_expr p "BIGINT" '())) /* TODO: proper implement CAST; for now make vscode work */
		(parser '((atom "CAST" true) "(" (define p psql_expression) (atom "AS" true) (or (atom "INTEGER" true) (atom "INT" true)) ")") (sql_cast_expr p "BIGINT" '())) /* TODO: proper implement CAST; for now make vscode work */
		(parser '((atom "CAST" true) "(" (define p psql_expression) (atom "AS" true) (atom "VARCHAR" true) "(" psql_int ")" ")") (sql_cast_expr p "VARCHAR" '()))
		(parser '((atom "CAST" true) "(" (define p psql_expression) (atom "AS" true) (atom "VARCHAR" true) ")") (sql_cast_expr p "VARCHAR" '()))
		(parser '((atom "CAST" true) "(" (define p psql_expression) (atom "AS" true) (atom "CHAR" true) (atom "CHARACTER" true) (atom "SET" true) (atom "utf8" true) ")") (sql_cast_expr p "VARCHAR" '())) /* TODO: proper implement CAST; for now make vscode work */
		(parser '((atom "CONCAT" true) "(" (define p (+ psql_expression ",")) ")") (cons 'sql_concat p))
		/* TRIM/LTRIM/RTRIM as explicit parser rules for reliable dispatch */
		(parser '((atom "TRIM" true) "(" (define e psql_expression) ")") '((quote sql_trim) e))
		(parser '((atom "LTRIM" true) "(" (define e psql_expression) ")") '((quote sql_ltrim) e))
		(parser '((atom "RTRIM" true) "(" (define e psql_expression) ")") '((quote sql_rtrim) e))

		(parser '((atom "COALESCE" true) "(" (define args (* psql_expression ",")) ")") (cons (quote coalesceNil) args))
		(parser '((atom "MOD" true) "(" (define a psql_expression) "," (define b psql_expression) ")") (psql_mod_expr a b))
		/* MySQL LAST_INSERT_ID(): direct session lookup to support session scoping */
		(parser '((atom "LAST_INSERT_ID" true) "(" ")") '('session "last_insert_id"))
		/* MySQL IF(condition, true_expr, false_expr) with short-circuit semantics */
		(parser '((atom "IF" true) "(" (define cond psql_expression) "," (define t psql_expression) "," (define f psql_expression) ")") '((quote if) cond t f))
		(parser '((atom "VALUES" true) "(" (define e psql_identifier_unquoted) ")") '('get_column "VALUES" true e true)) /* passthrough VALUES for now, the extract_stupid and replace_stupid will do their job for now */
		(parser '((atom "VALUES" true) "(" (define e psql_identifier_quoted) ")") '('get_column "VALUES" true e false)) /* passthrough VALUES for now, the extract_stupid and replace_stupid will do their job for now */
		(parser '((atom "pg_catalog" true) "." (atom "set_config" true) "(" psql_expression "," psql_expression "," psql_expression ")") nil) /* ignore */
		(parser '((atom "pg_catalog" true) "." (atom "setval" true) "(" (define seq_name psql_string) "," (define val psql_expression) "," (define is_called psql_expression) ")")
			(psql_setval_command seq_name val is_called))

		(parser (atom "NULL" true) (sql_null_literal))
		(parser (atom "TRUE" true) true)
		(parser (atom "FALSE" true) false)
		(parser (atom "ON" true) true)
		(parser (atom "OFF" true) false)
		(parser '((atom "@" true) (define var psql_identifier_unquoted)) '('session var))
		/* MySQL system variables: @@var, @@GLOBAL.var, @@SESSION.var
		@@GLOBAL.var reads globalvars directly; @@SESSION.var / @@var check session first */
		(parser '((atom "@@" true) (atom "GLOBAL" true) (atom "." true) (define var psql_identifier_unquoted)) '('globalvars var))
		(parser '((atom "@@" true) (? (atom "SESSION" true) (? (atom "." true))) (define var psql_identifier_unquoted)) '('session_globalvar var))
		(parser '((atom "@@" true) (define var psql_identifier_unquoted)) '('session_globalvar var))
		/* LEFT(str, n) -- special case because LEFT is a reserved keyword (LEFT JOIN) */
		(parser '((atom "LEFT" true) "(" (define s psql_expression) "," (define n psql_expression) ")") '((quote sql_substr) s 1 n))
		/* RIGHT(str, n) -- special case because RIGHT is a reserved keyword */
		(parser '((atom "RIGHT" true) "(" (define s psql_expression) "," (define n psql_expression) ")") '((quote if) '((quote nil?) s) nil '((quote sql_substr) s '((quote +) 1 '((quote -) '((quote strlen) s) n)) n)))
		(parser '((define fn sql_identifier_unquoted) "(" (define args (* psql_expression ",")) ")") (cons (coalesce (sql_builtins (toUpper fn)) (error "unknown function " fn)) args))
		/* PostgreSQL positional $N placeholder: compiles to (session "vN"), 1-indexed */
		(parser '((atom "$" false) (define n (regex "[0-9]+"))) (list (quote session) (concat "v" n)))
		psql_number
		/* Expression literals have significant trailing spaces. Give the
		implicit text collation lower precedence than a declared column. */
		(parser (define literal psql_string)
			(list 'sql_type_expr literal "VARCHAR" (list "bin" 4)))
		psql_column
	)))

	/* Postgres cast syntax: expr::type (postfix operator; avoid left recursion) */
	(define psql_expression6 (parser (or
		(parser '((define a psql_expression7) "::" (atom "uuid" true)) '('uuid_parse a))
		(parser '((define a psql_expression7) "::" (atom "text" true)) '('concat a))
		(parser '((define a psql_expression7) "::" (atom "varchar" true)) '('concat a))
		(parser '((define a psql_expression7) "::" (atom "integer" true)) '('simplify a))
		(parser '((define a psql_expression7) "::" (atom "int" true)) '('simplify a))
		(parser '((define a psql_expression7) "::" (atom "bigint" true)) '('simplify a))
		(parser '((define a psql_expression7) "::" (atom "float" true)) '('simplify a))
		(parser '((define a psql_expression7) "::" (atom "double" true)) '('simplify a))
		(parser '((define a psql_expression7) "::" (atom "numeric" true)) '('simplify a))
		(parser '((define a psql_expression7) "::" (atom "boolean" true)) '('simplify a))
		(parser '((define a psql_expression7) "::" (atom "date" true)) '('concat a))
		(parser '((define a psql_expression7) "::" (atom "timestamp" true)) '('concat a))
		(parser '((define a psql_expression7) "::" (atom "timestamptz" true)) '('parse_date a))
		(parser '((define a psql_expression7) "::" (atom "jsonb" true)) '('json_parse_bson a))
		(parser '((define a psql_expression7) "::" (atom "json" true)) '('json_parse_bson a))
		(parser '((define a psql_expression7) "::" psql_identifier) a) /* unknown cast types: pass through */
		/* PostgreSQL AT TIME ZONE postfix operator */
		(parser '((define a psql_expression7) (atom "AT" true) (atom "TIME" true) (atom "ZONE" true) (define tz psql_expression7)) '('at_time_zone a tz))
		psql_expression7
	)))

	/* A derived-table column alias list renames the visible output columns from
	left to right. PostgreSQL permits a prefix list; specifying more aliases than
	the query exposes is an error. Keep this transform in the parser so the
	planner receives the usual neutral query-block/union-block shapes. */
	(define psql_rename_derived_fields (lambda (fields aliases) (match aliases
		(cons alias remaining_aliases) (match fields
			(cons _title (cons expr remaining_fields))
			(cons alias (cons expr (psql_rename_derived_fields remaining_fields remaining_aliases)))
			_ (error "derived table has more column aliases than columns"))
		_ fields
	)))
	(define psql_apply_derived_column_aliases (lambda (query aliases) (match query
		((symbol query-block) schema2 tables fields condition group having order limit offset hidden stages facts)
		(list (quote query-block) schema2 tables
			(psql_rename_derived_fields fields aliases)
			condition group having order limit offset hidden stages facts)
		((symbol union-block) mode branches order limit offset facts)
		(list (quote union-block) mode
			(map branches (lambda (branch) (psql_apply_derived_column_aliases branch aliases)))
			order limit offset facts)
		_ (error "derived table column aliases require a SELECT query")
	)))

	(define tabledefs (parser (or
		/* TODO: left [outer] join, right [outer] join recursive buildup */
		(parser '((define l tabledefs) (define x (or
			(parser '((atom "LEFT" true) (? (atom "OUTER" true)) (atom "JOIN" true) (define r tabledef) (atom "ON" true) (define e psql_expression)) (match r '(id schema tbl _ nil declarations) '('(id schema tbl true e declarations))))
			(parser '((? (atom "INNER" true)) (atom "JOIN" true) (define r tabledef) (atom "ON" true) (define e psql_expression)) (match r '(id schema tbl _ nil declarations) '('(id schema tbl false e declarations))))
			(parser '((? (atom "CROSS" true)) (atom "JOIN" true) (define r tabledefs)) r)
		))) (merge l x))
		(parser '((define l tabledef) (atom "RIGHT" true) (? (atom "OUTER" true)) (atom "JOIN" true) (define r tabledefs) (atom "ON" true) (define e psql_expression)) (match l '(id schema tbl _ nil declarations) (cons '(id schema tbl true e declarations) r)))
		(parser (define t tabledef) '(t))
	)))
	(define tabledef (parser (or
		/* PostgreSQL set-returning JSON functions remain logical relation
		descriptors until physical lowering streams their row lists. */
		(parser '((atom "JSON_TABLE" true) "(" (define doc psql_expression) "," (define row_path psql_expression)
			(atom "COLUMNS" true) "(" (define definitions (+ (parser (or
				(parser '((define name psql_identifier) (atom "FOR" true) (atom "ORDINALITY" true)) (list name "ordinality" nil))
				(parser '((define name psql_identifier) (define typ psql_type) (atom "PATH" true) (define path psql_string)) (list name "path" path typ)))) ",")) ")" ")"
			(atom "AS" true) (define id psql_identifier))
			(begin
				(define columns (map definitions (lambda (definition) (car definition))))
				(list id schema (list (quote table-function) "json_table"
					(list doc row_path (list (quote quote) definitions)) columns) false nil nil)))
		(parser '((or (atom "JSON_ARRAY_ELEMENTS" true) (atom "JSONB_ARRAY_ELEMENTS" true)) "(" (define doc psql_expression) ")")
			(list "json_array_elements" schema (list (quote table-function) "array" (list doc) (list "value")) false nil nil))
		(parser '((or (atom "JSON_ARRAY_ELEMENTS_TEXT" true) (atom "JSONB_ARRAY_ELEMENTS_TEXT" true)) "(" (define doc psql_expression) ")")
			(list "json_array_elements_text" schema (list (quote table-function) "array_text" (list doc) (list "value")) false nil nil))
		(parser '((or (atom "JSON_EACH" true) (atom "JSONB_EACH" true)) "(" (define doc psql_expression) ")")
			(list "json_each" schema (list (quote table-function) "each" (list doc) (list "key" "value")) false nil nil))
		(parser '((or (atom "JSON_EACH_TEXT" true) (atom "JSONB_EACH_TEXT" true)) "(" (define doc psql_expression) ")")
			(list "json_each_text" schema (list (quote table-function) "each_text" (list doc) (list "key" "value")) false nil nil))
		(parser '((atom "JSON_OBJECT_KEYS" true) "(" (define doc psql_expression) ")")
			(list "json_object_keys" schema (list (quote table-function) "keys" (list doc) (list "json_object_keys")) false nil nil))
		(parser '((atom "JSONB_OBJECT_KEYS" true) "(" (define doc psql_expression) ")")
			(list "jsonb_object_keys" schema (list (quote table-function) "keys" (list doc) (list "jsonb_object_keys")) false nil nil))
		(parser '((atom "JSONB_PATH_QUERY_TZ" true) "(" (define doc psql_expression) "," (define path psql_expression) ")")
			(list "jsonb_path_query_tz" schema (list (quote table-function) "path" (list doc path) (list "jsonb_path_query_tz")) false nil nil))
		(parser '((atom "JSONB_PATH_QUERY" true) "(" (define doc psql_expression) "," (define path psql_expression) ")")
			(list "jsonb_path_query" schema (list (quote table-function) "path" (list doc path) (list "jsonb_path_query")) false nil nil))
		(parser '((or (atom "JSON_POPULATE_RECORD" true) (atom "JSONB_POPULATE_RECORD" true)) "("
			(atom "NULL" true) "::" (define record_type psql_identifier) "," (define doc psql_expression) ")")
			(begin
				(define columns (map (get_schema schema record_type tx) (lambda (column) (column "Field"))))
				(list "json_populate_record" schema (list (quote table-function) "record" (list doc (list (quote quote) columns)) columns) false nil nil)))
		(parser '((or (atom "JSON_POPULATE_RECORDSET" true) (atom "JSONB_POPULATE_RECORDSET" true)) "("
			(atom "NULL" true) "::" (define record_type psql_identifier) "," (define doc psql_expression) ")")
			(begin
				(define columns (map (get_schema schema record_type tx) (lambda (column) (column "Field"))))
				(list "json_populate_recordset" schema (list (quote table-function) "recordset" (list doc (list (quote quote) columns)) columns) false nil nil)))
		(parser '((or (atom "JSON_TO_RECORD" true) (atom "JSONB_TO_RECORD" true)) "(" (define doc psql_expression) ")"
			(atom "AS" true) (define id psql_identifier) "(" (define definitions (+ (parser '((define name psql_identifier) psql_type) name) ",")) ")")
			(list id schema (list (quote table-function) "record" (list doc (list (quote quote) definitions)) definitions) false nil nil))
		(parser '((or (atom "JSON_TO_RECORDSET" true) (atom "JSONB_TO_RECORDSET" true)) "(" (define doc psql_expression) ")"
			(atom "AS" true) (define id psql_identifier) "(" (define definitions (+ (parser '((define name psql_identifier) psql_type) name) ",")) ")")
			(list id schema (list (quote table-function) "recordset" (list doc (list (quote quote) definitions)) definitions) false nil nil))
		(parser '((atom "(" true) (define query psql_select) (atom ")" true) (atom "AS" true) (define id psql_identifier) "(" (define aliases (+ psql_identifier ",")) ")")
			(list id schema (psql_apply_derived_column_aliases query aliases) false nil nil)) /* inner select with relation and column aliases */
		(parser '((atom "(" true) (define query psql_select) (atom ")" true) (define id psql_identifier) "(" (define aliases (+ psql_identifier ",")) ")")
			(list id schema (psql_apply_derived_column_aliases query aliases) false nil nil)) /* AS is optional */
		(parser '((atom "(" true) (define query psql_select) (atom ")" true) (atom "AS" true) (define id psql_identifier)) '(id schema query false nil nil)) /* inner select as from */
		(parser '((atom "(" true) (define query psql_select) (atom ")" true) (define id psql_identifier)) '(id schema query false nil nil)) /* inner select as from */
		/* Relation syntax is inert. Shared view/catalog expansion below owns
		physical-source admission after resolving virtual and stored relations. */
		/* TODO: case insensititive table search */
		(parser '((define schema psql_identifier) (atom "." true) (define tbl psql_identifier) (atom "AS" true) (define id psql_identifier)) '(id schema tbl false nil nil))
		(parser '((define schema psql_identifier) (atom "." true) (define tbl psql_identifier) (define id psql_identifier)) '(id schema tbl false nil nil))
		(parser '((define schema psql_identifier) (atom "." true) (define tbl psql_identifier)) '(tbl schema tbl false nil nil))
		(parser '((define tbl psql_identifier) (atom "AS" true) (define id psql_identifier)) '(id schema tbl false nil nil))
		(parser '((define tbl psql_identifier) (define id psql_identifier)) '(id schema tbl false nil nil))
		(parser '((define tbl psql_identifier)) '(tbl schema tbl false nil nil))
	)))

	/* bring those variables into a defined state */
	(define from nil)
	(define condition nil)
	(define group nil)
	(define having nil)
	(define order nil)
	(define limit nil)
	(define offset nil)
	(define psql_select_order (lambda (query) (match query
		((symbol query-block) schema tables fields condition group having order limit offset hidden stages facts) order
		'(schema tables fields condition group having order limit offset) order
		_ nil
	)))
	(define psql_select_limit (lambda (query) (match query
		((symbol query-block) schema tables fields condition group having order limit offset hidden stages facts) limit
		'(schema tables fields condition group having order limit offset) limit
		_ nil
	)))
	(define psql_select_offset (lambda (query) (match query
		((symbol query-block) schema tables fields condition group having order limit offset hidden stages facts) offset
		'(schema tables fields condition group having order limit offset) offset
		_ nil
	)))
	(define psql_select_clear_stage (lambda (query) (match query
		((symbol query-block) schema tables fields condition group having order limit offset hidden stages facts)
		(list (quote query-block) schema tables fields condition group having nil nil nil '() '() '())
		'(schema tables fields condition group having order limit offset) (list schema tables fields condition group having nil nil nil)
		_ query
	)))
	(define psql_union_all_parts (lambda (query)
		(match query
			((symbol union-block) (symbol all) branches order limit offset facts) (list branches order limit offset)
			((symbol union_all) branches order limit offset) (list branches order limit offset)
			_ nil)))
	(define psql_union_distinct_parts (lambda (query)
		(match query
			((symbol union-block) (symbol distinct) branches order limit offset facts) (list branches order limit offset)
			((symbol union_distinct) branches order limit offset) (list branches order limit offset)
			_ nil)))
	(define psql_union_all_query (lambda (left right) (begin
		(define right_parts (psql_union_all_parts right))
		(if (nil? right_parts)
			(list (quote union-block)
				(quote all)
				(list left (psql_select_clear_stage right))
				(psql_select_order right)
				(psql_select_limit right)
				(psql_select_offset right)
				'())
			(match right_parts '(branches order limit offset)
				(list (quote union-block) (quote all) (cons left branches) order limit offset '())))
	)))
	(define psql_union_distinct_query (lambda (left right) (begin
		(define right_parts (psql_union_distinct_parts right))
		(if (nil? right_parts)
			(list (quote union-block)
				(quote distinct)
				(list left (psql_select_clear_stage right))
				(psql_select_order right)
				(psql_select_limit right)
				(psql_select_offset right)
				'())
			(match right_parts '(branches order limit offset)
				(list (quote union-block) (quote distinct) (cons left branches) order limit offset '())))
	)))
	(define psql_select_core (parser '(
		(atom "SELECT" true)
		(? (atom "DISTINCT" true))
		(define cols (+ (or
			(parser "*" '("*" '((quote get_column) nil false "*" false)))
			(parser '((define tbl psql_identifier_quoted) "." "*") '("*" '((quote get_column) tbl false "*" false)))
			(parser '((define tbl psql_identifier_unquoted) "." "*") '("*" '((quote get_column) tbl false "*" false)))
			(parser '((define e psql_expression) (atom "AS" true) (define title psql_identifier)) '(title e))
			(parser '((define e psql_expression) (atom "AS" true) (define title psql_string)) '(title e))
			(parser (define e psql_expression) '((extract_title e) e))
		) ","))
		(?
			(atom "FROM" true)
			(define from (+ tabledefs ","))
		)
		(define condition (or (parser '(
			(atom "WHERE" true)
			(define condition2 psql_expression)
		) condition2) (empty true)))
		/* GROUP BY + HAVING */
		(?
			(atom "GROUP" true)
			(atom "BY" true)
			(define group (+
				psql_expression
				(atom "," true)
			))
		)
		(?
			(atom "HAVING" true)
			(define having psql_expression)
		)
		/* ORDER BY + LIMIT */
		(?
			(atom "ORDER" true)
			(atom "BY" true)
			(define order (+
				(parser '(
					(define col psql_expression)
					(? (atom "COLLATE" true) (define coll psql_identifier))
					(define direction_desc (or
						(parser (atom "DESC" true) >)
						(parser (atom "ASC" true) <)
						(parser empty <)
					))
				) (list col (if coll (collate coll (equal? direction_desc >)) direction_desc)))

				(atom "," true)
			))
		)
		(?
			(atom "LIMIT" true)
			(or
				'((define offset psql_expression) (atom "," true) (define limit psql_expression))
				'((define limit psql_expression) (atom "OFFSET" true) (define offset psql_expression))
				'((define limit psql_expression))
			)
		)
	) (list (quote query-block) schema (if (nil? from) '() (merge from)) (merge cols) condition group having order limit offset '() '() '())))
	(define psql_select (parser (or
		(parser '(
			(define left psql_select_core)
			(atom "UNION" true)
			(atom "ALL" true)
			(define right psql_select)
		) (psql_union_all_query left right))
		(parser '(
			(define left psql_select_core)
			(atom "UNION" true)
			(define right psql_select)
		) (psql_union_distinct_query left right))
		psql_select_core
	)))

	(define psql_update (parser '(
		(atom "UPDATE" true)
		(? (define target_schema psql_identifier) ".") (define tbl psql_identifier)
		(? (define alias (or
			(parser '((atom "AS" true) (define name psql_identifier)) name)
			(parser (not psql_identifier (atom "SET" true))))))
		/* Retain the existing comma-source extension while PostgreSQL FROM
		uses the same complete relation grammar as SELECT. */
		(? "," (define extra_tables (+ psql_identifier ",")))
		(atom "SET" true)
		(define cols (+ (or
			/* TODO: tbl.identifier */
			(parser '((define title psql_identifier) "=" (define e psql_expression)) '(title e))
		) ","))
		(? (atom "FROM" true) (define from_sources (+ tabledefs ",")))
		(? '(
			(atom "WHERE" true)
			(define condition psql_expression)
		))
	) (begin
			/* UPDATE aliases hide the target's original visible name. FROM
			bindings remain available to assignments and predicates in the same
			logical query block, before shared DML binding and decorrelation.
			https://www.postgresql.org/docs/current/sql-update.html */
			(define database (coalesceNil target_schema schema))
			(define target_alias (coalesceNil alias tbl))
			(if policy (policy database tbl true) true)
			(define all_defs (merge (list (list (list target_alias database tbl false nil nil)) (map (coalesceNil extra_tables (list)) (lambda (t) (list t schema t false nil nil))) (merge (coalesceNil from_sources (list))))))
			(define assignments (sql_canonical_assignments
				(sql_write_column_declarations database tbl planning_session tx) (merge cols) false))
			(build_dml_plan tbl target_alias
				(sql_expand_views
					(make_query_block database all_defs assignments (coalesceNil condition true)
						nil nil nil nil nil nil nil (list (list 'dml_count_matched true))) policy planning_session tx) planning_session tx)
	)))

	(define psql_delete (parser '(
		(atom "DELETE" true)
		(atom "FROM" true)
		/* schema-qualified */
		(? (define schema2 psql_identifier) ".") (define tbl psql_identifier)
		(? '(
			(atom "WHERE" true)
			(define condition psql_expression)
		))
		/* ORDER BY + LIMIT + OFFSET for partial deletes */
		(?
			(atom "ORDER" true)
			(atom "BY" true)
			(define order (+
				(parser '(
					(define col psql_expression)
					(? (atom "COLLATE" true) (define coll psql_identifier))
					(define direction_desc (or
						(parser (atom "DESC" true) >)
						(parser (atom "ASC" true) <)
						(parser empty <)
					))
				) (list col (if coll (collate coll (equal? direction_desc >)) direction_desc)))
				(atom "," true)
			))
		)
		(?
			(atom "LIMIT" true)
			(or
				'((define limit psql_expression) (atom "OFFSET" true) (define offset psql_expression))
				'((define limit psql_expression))
			)
		)
		(? (atom "OFFSET" true) (define offset psql_expression))
	) (begin
			(if policy (policy (coalesce schema2 schema) tbl true) true)
			(define del_schema (coalesce schema2 schema))
			(build_dml_plan tbl nil
				(sql_expand_views
					(make_query_block del_schema (list (list tbl del_schema tbl false nil nil)) nil (coalesceNil condition true)
						nil nil order limit offset nil nil nil) policy planning_session tx) planning_session tx)
	)))

	/* Check incoming declarations before the unqualified row removal. */
	(define psql_truncate (parser '(
		(atom "TRUNCATE" true) (? (atom "TABLE" true))
		/* schema-qualified */
		(? (define schema2 psql_identifier) ".") (define tbl psql_identifier)
	) (begin
			(if policy (policy (coalesce schema2 schema) tbl true) true)
			(define trunc_schema (coalesce schema2 schema))
			(cons '!begin (list
				(list (quote sql_check_truncate_target) trunc_schema tbl (quote tx) true)
				(build_dml_plan tbl nil
					(make_query_block trunc_schema (list (list tbl trunc_schema tbl false nil nil)) nil true
						nil nil nil nil nil nil nil nil) planning_session tx)))
	)))

	(define psql_insert_into (parser (list (atom "INSERT" true) (define ignoreexists (? (atom "IGNORE" true true true))) (atom "INTO" true) (? (define schema2 psql_identifier) ".") (define tbl psql_identifier) (? "(" (define coldesc (* psql_identifier ",")) ")") (atom "VALUES" true) (define datasets (* (parser (list "(" (define dataset (* psql_expression ",")) ")") dataset) ",")) (define updaterows (? (parser (list (atom "ON" true) (atom "DUPLICATE" true) (atom "KEY" true) (atom "UPDATE" true) (define updaterows (+ (parser (list (define col psql_identifier) (atom "=" false) (define value psql_expression)) (list col value)) ","))) updaterows))) (define onconflict (? (parser (list (atom "ON" true) (atom "CONFLICT" true) "(" (define conflictcols (+ psql_identifier ",")) ")" (atom "DO" true) (define oc (or (parser (list (atom "NOTHING" true)) (list "nothing")) (parser (list (atom "UPDATE" true) (atom "SET" true) (define conflictupdates (+ (parser (list (define col psql_identifier) (atom "=" false) (define value psql_expression)) (list col value)) ","))) (list "update" conflictupdates))))) oc)))) (begin (if policy (policy (coalesce schema2 schema) tbl true) true) (define target_columns (sql_write_column_declarations (coalesce schema2 schema) tbl planning_session tx)) (set do_nothing (match onconflict (list "nothing") true _ false)) (set conflictupdates (match onconflict (list "update" u) u _ nil)) (set updaterows3 (coalesce conflictupdates updaterows)) (set updaterows2 (if (nil? updaterows3) nil
			(map_assoc (merge updaterows3) (lambda (col value)
				(sql_duplicate_update_value (coalesce schema2 schema) tbl value
					(if (nil? conflictupdates) nil "excluded") tx planning_session))))) (set updaterows2 (sql_storage_assignments target_columns updaterows2 false)) (set updatecols (if (nil? updaterows3) (list) (cons "$update" (merge_unique (extract_assoc updaterows2 (lambda (k v) (extract_stupid v))))))) (define coldesc (sql_storage_column_names target_columns (coalesce coldesc (table_insertable_columns (coalesce schema2 schema) tbl tx)) false)) (physical_insert_producer (list (quote insert) (list (quote table) (coalesce schema2 schema) false tbl false (quote tx)) (cons list coldesc) (sql_insert_values_expr datasets) (cons list updatecols) (if (or do_nothing (and ignoreexists (nil? updaterows3))) (list (quote lambda) (list) 0) (if ignoreexists (list (quote lambda) (list) true) (if (nil? updaterows3) nil (list (quote lambda) (map updatecols (lambda (c) (symbol c))) (list (quote $update) (cons (quote list) (map_assoc updaterows2 (lambda (k v) (replace_stupid v))))))))) false (list (quote lambda) (list (quote id)) (list (quote session) "last_insert_id" (quote id))) (quote tx))))))

	(define psql_insert_select (parser (list (atom "INSERT" true) (define ignoreexists (? (atom "IGNORE" true true true))) (atom "INTO" true) (? (define schema2 psql_identifier) ".") (define tbl psql_identifier) (? "(" (define coldesc (* psql_identifier ",")) ")") (define inner psql_select) (define datasets (* (parser (list "(" (define dataset (* psql_expression ",")) ")") dataset) ",")) (define updaterows (? (parser (list (atom "ON" true) (atom "DUPLICATE" true) (atom "KEY" true) (atom "UPDATE" true) (define updaterows (+ (parser (list (define col psql_identifier) (atom "=" false) (define value psql_expression)) (list col value)) ","))) updaterows)))) (begin (if policy (policy (coalesce schema2 schema) tbl true) true) (define target_columns (sql_write_column_declarations (coalesce schema2 schema) tbl planning_session tx)) (set updaterows2 (if (nil? updaterows) nil
		(map_assoc (merge updaterows) (lambda (col value)
			(sql_duplicate_update_value (coalesce schema2 schema) tbl value nil tx planning_session))))) (set updaterows2 (sql_storage_assignments target_columns updaterows2 false)) (set updatecols (if (nil? updaterows) (list) (cons "$update" (merge_unique (extract_assoc updaterows2 (lambda (k v) (extract_stupid v))))))) (define coldesc (sql_storage_column_names target_columns (coalesce coldesc (table_insertable_columns (coalesce schema2 schema) tbl tx)) false)) (physical_mutation_producer (list (list (quote table) (coalesce schema2 schema) false tbl false (quote tx))) (list "insert" (list))
			(physical_insert_select_count
				(build_mutation_source_plan (sql_expand_views inner policy planning_session tx) planning_session tx)
				(list (quote insert) (list (quote table) (coalesce schema2 schema) false tbl false (quote tx)) (cons list coldesc) (cons list (list (cons list (map (produceN (count coldesc)) (lambda (i) (list (quote nth) (quote item) (+ (* i 2) 1))))))) (cons list updatecols) (if ignoreexists (list (quote lambda) (list) true) (if (nil? updaterows) nil (list (quote lambda) (map updatecols (lambda (c) (symbol c))) (list (quote $update) (cons (quote list) (map_assoc updaterows2 (lambda (k v) (replace_stupid v)))))))) false (list (quote lambda) (list (quote id)) (list (quote session) "last_insert_id" (quote id))) (quote tx)))))))

	(define psql_foreign_key_mode (parser (or
		(parser (atom "RESTRICT" true) "restrict")
		(parser (atom "CASCADE" true) "cascade")
		(parser (atom "SET NULL" true) "set null")
	)))

	/* Return both names from this parser. Bindings inside an alternative
	are local to it and cannot supply the outer action's schema. */
	(define psql_relation_target (parser (or
		(parser '((define schema2 psql_identifier) "." (define id psql_identifier)) '(schema2 id))
		(parser (define id psql_identifier) '(nil id)))))

	(define psql_create_view (parser '(
		(atom "CREATE" true)
		(define replace (? (atom "OR" true) (atom "REPLACE" true)))
		(atom "VIEW" true)
		(define ifnotexists (? (atom "IF" true) (atom "NOT" true) (atom "EXISTS" true)))
		(define target psql_relation_target)
		(define aliases (? (parser '("(" (define columns (+ psql_identifier ",")) ")") columns)))
		(atom "AS" true)
		(define captured (capture psql_select))
	) (match target '(schema2 id) (begin
			(define view_schema (coalesce schema2 schema))
			(if policy (policy view_schema id true) true)
			(sql_guard_schema_definition view_schema tx planning_session)
			(if (psql_index_owner view_schema id tx) (error "relation already exists: " id) true)
			(define query (sql_apply_view_column_aliases (nth captured 1) aliases))
			/* Admit resolved sources now; persist only the original logical query. */
			(sql_expand_views query policy planning_session tx)
			(list (quote create_sql_view)
				(list (quote session) "__memcp_tx")
				view_schema id "psql" (nth captured 0) (list (quote quote) query)
				(if replace "replace" (if ifnotexists "ignore" "error")))))))

	(define psql_create_table (parser '(
		(atom "CREATE" true)
		(atom "TABLE" true)
		(define ifnotexists (? (parser '((atom "IF" true) (atom "NOT" true) (atom "EXISTS" true)) true)))
		(define target psql_relation_target)
		"("
		(define cols (* (or
			(parser '((atom "PRIMARY" true) (atom "KEY" true) "(" (define cols (+ psql_identifier ",")) ")") '((quote list) "unique" "PRIMARY" (cons (quote list) cols)))
			(parser '((atom "UNIQUE" true) (atom "KEY" true) (define id psql_identifier) "(" (define cols (+ psql_identifier ",")) ")" (? (atom "USING" true) (atom "BTREE" true))) '((quote list) "unique" id (cons (quote list) cols)))
			(parser '((? (atom "CONSTRAINT" true) (define key psql_identifier)) (atom "UNIQUE" true)
				(define equalnulls psql_unique_null_policy) "(" (define cols (+ psql_identifier ",")) ")")
				(list (quote list) "unique" key
					(cons (quote list) cols) (list (quote list) "nulls_not_distinct" equalnulls)))
			(parser '((atom "CONSTRAINT" true) (define id (? psql_identifier)) (atom "FOREIGN" true) (atom "KEY" true) "(" (define cols1 (+ psql_identifier ",")) ")" (atom "REFERENCES" true) (define tbl2 psql_identifier) "(" (define cols2 (+ psql_identifier ",")) ")" (? (atom "ON" true) (atom "DELETE" true) (define deletemode psql_foreign_key_mode)) (? (atom "ON" true) (atom "UPDATE" true) (define updatemode psql_foreign_key_mode))) '((quote list) "foreign" id (cons (quote list) cols1) tbl2 (cons (quote list) cols2) updatemode deletemode))
			(parser '((atom "FOREIGN" true) (atom "KEY" true) (define id (? psql_identifier)) "(" (define cols1 (+ psql_identifier ",")) ")" (atom "REFERENCES" true) (define tbl2 psql_identifier) "(" (define cols2 (+ psql_identifier ",")) ")" (? (atom "ON" true) (atom "UPDATE" true) (define updatemode psql_foreign_key_mode)) (? (atom "ON" true) (atom "DELETE" true) (define deletemode psql_foreign_key_mode))) '((quote list) "foreign" id (cons (quote list) cols1) tbl2 (cons (quote list) cols2) updatemode deletemode))
			(parser '((atom "KEY" true) psql_identifier "(" (+ psql_identifier ",") ")" (? (atom "USING" true) (atom "BTREE" true))) '((quote list))) /* ignore index definitions */
			(parser '(
				(define col psql_identifier)
				(define type psql_type)
				(define dimensions (or
					(parser '("(" (define a psql_int) "," (define b psql_int) ")") '((quote list) a b))
					(parser '("(" (define a psql_int) ")") '((quote list) a))
					(parser empty '((quote list)))
				))
				/* column flags */
				(define typeparams (parser (define sub (* (or
					(parser '((atom "PRIMARY" true) (atom "KEY" true)) '("primary" true))
					(parser (atom "PRIMARY" true) '("primary" true))
					(parser '((atom "UNIQUE" true) (atom "KEY" true) (define equalnulls psql_unique_null_policy)) '("unique" true "nulls_not_distinct" equalnulls))
					(parser '((atom "UNIQUE" true) (define equalnulls psql_unique_null_policy)) '("unique" true "nulls_not_distinct" equalnulls))
					(parser (atom "AUTO_INCREMENT" true) '("auto_increment" true))
					(parser '((atom "NOT" true) (atom "NULL" true)) '("null" false))
					(parser (atom "NULL" true) '("null" true))
					(parser '((atom "DEFAULT" true) (define generator sql_uuid_default)) '("default_expression" generator))
					(parser '((atom "DEFAULT" true) (define default psql_expression)) '("default" default))
					(parser '((atom "COMMENT" true) (define comment psql_expression)) '("comment" comment))
					(parser '((atom "COLLATE" true) (define comment psql_identifier)) '("collate" comment))
					/* TODO: GENERATED ALWAYS AS expr */
				))) (merge sub)))
			) '((quote list) "column" col type dimensions (cons 'list typeparams)))
		) ","))
		")"
		(define options (* (or
			(parser '((atom "CHARACTER" true) (atom "SET" true) (define id psql_identifier)) '("charset" id))
			(parser '((atom "ENGINE" true) "=" (atom "MEMORY" true)) '("engine" "memory"))
			(parser '((atom "ENGINE" true) "=" (atom "CACHE" true)) '("engine" "cache"))
			(parser '((atom "ENGINE" true) "=" (atom "SLOPPY" true)) '("engine" "sloppy"))
			(parser '((atom "ENGINE" true) "=" (atom "LOGGING" true)) '("engine" "logged"))
			(parser '((atom "ENGINE" true) "=" (atom "SAFE" true)) '("engine" "safe"))
			(parser '((atom "ENGINE" true) "=" (atom "MyISAM" true)) '("engine" "safe"))
			(parser '((atom "ENGINE" true) "=" (atom "InnoDB" true)) '("engine" "safe"))
			(parser '((atom "DEFAULT" true) (atom "CHARSET" false) "=" (define id psql_identifier)) '("charset" id))
			(parser '((atom "COLLATE" true) "=" (define collation (regex "[a-zA-Z0-9_]+"))) '("collation" collation))
			(parser '((atom "COLLATE" true) (define collation (regex "[a-zA-Z0-9_]+"))) '("collation" collation))
			(parser '((atom "AUTO_INCREMENT" true) "=" (define collation (regex "[0-9]+"))) '("auto_increment" collation))
		)))
	) (match target '(schema2 id) (begin
			(define database (coalesce schema2 schema))
			(if policy (policy database id true) true)
			(list '!begin (list 'psql_create_relation database id
				(cons 'list (sql_type_lower_annotations '() cols)) (cons 'list (merge options)) ifnotexists 'tx)
				(list 'quote '("psql-command-complete" "CREATE TABLE")))))))

	(define psql_column_attributes (psql_make_column_attributes psql_expression))
	(define psql_alter_table (parser '(
		(atom "ALTER" true)
		(atom "TABLE" true)
		(? (atom "ONLY" true))
		(define id (or (parser '(psql_identifier "." (define id psql_identifier)) id) psql_identifier))
		(define alters (+ (or
			/* TODO */
			(parser '((atom "ADD" true) (atom "CONSTRAINT" true) (define id psql_identifier) (atom "PRIMARY" true) (atom "KEY" true) "(" (define cols (+ psql_identifier ",")) ")") (lambda (tbl) '('createkey '('table schema false tbl false (quote tx)) "PRIMARY" true (cons (quote list) (sql_storage_column_names (sql_write_column_declarations schema tbl planning_session tx) cols false)) (quote tx))))
			(parser '((atom "ADD" true) (? (atom "CONSTRAINT" true) (define key psql_identifier)) (atom "UNIQUE" true)
				(define equalnulls psql_unique_null_policy) "(" (define cols (+ psql_identifier ",")) ")")
				(lambda (tbl) (list (quote createkey) (list (quote table) schema false tbl false (quote tx))
					(coalesce key (reduce cols (lambda (a b) (concat a "_" b)) tbl)) true
					(cons (quote list) (sql_storage_column_names (sql_write_column_declarations schema tbl planning_session tx) cols false)) (quote tx) (list (quote list) "nulls_not_distinct" equalnulls))))
			(parser '((atom "ADD" true) (atom "CONSTRAINT" true) (define id psql_identifier) (atom "FOREIGN" true) (atom "KEY" true) "(" (define cols1 (+ psql_identifier ",")) ")" (atom "REFERENCES" true) (define tbl2 (or (parser '(psql_identifier "." (define id psql_identifier)) id) psql_identifier)) "(" (define cols2 (+ psql_identifier ",")) ")" (? (atom "ON" true) (atom "UPDATE" true) (define updatemode psql_foreign_key_mode)) (? (atom "ON" true) (atom "DELETE" true) (define deletemode psql_foreign_key_mode))) (lambda (tbl) '('createforeignkey '('table schema false tbl false (quote tx)) id (cons (quote list) (sql_storage_column_names (sql_write_column_declarations schema tbl planning_session tx) cols1 false)) '('table schema false tbl2 false (quote tx)) (cons (quote list) (sql_storage_column_names (sql_write_column_declarations schema tbl2 planning_session tx) cols2 false)) updatemode deletemode (quote tx))))
			/*
			(parser '((atom "ADD" true) (atom "UNIQUE" true) (atom "KEY" true) (define id psql_identifier) "(" (define cols (+ psql_identifier ",")) ")" (? (atom "USING" true) (atom "BTREE" true))) '((quote list) "unique" id (cons (quote list) cols)))
			(parser '((atom "ADD" true) (atom "KEY" true) psql_identifier "(" (+ psql_identifier ",") ")" (? (atom "USING" true) (atom "BTREE" true))) nil) /* ignore index definitions */
			(parser '((atom "ADD" true) (?(atom "COLUMN" true))
				(define col psql_identifier)
				(define type psql_identifier)
				(define dimensions (or
					(parser '("(" (define a psql_int) "," (define b psql_int) ")") '((quote list) a b))
					(parser '("(" (define a psql_int) ")") '((quote list) a))
					(parser empty '((quote list)))
				))
				(define typeparams psql_column_attributes)
			) (lambda (id) '((quote createcolumn) '('table schema false id false (quote tx)) col type dimensions (cons 'list (sql_add_column_attributes (sql_type_lower_annotations '() typeparams))) nil nil (quote tx))))
			(parser '((atom "OWNER" true) (atom "TO" true) (define owner psql_identifier)) (lambda (id) true))
			(parser '((atom "DROP" true) (atom "CONSTRAINT" true)
				(define if_exists (? (atom "IF" true) (atom "EXISTS" true))) (define cname psql_identifier))
				(lambda (id) '('sql_constraint_drop_result
					'('or '('dropforeignkey '('table schema false id false (quote tx)) cname (quote tx))
						'('dropkey '('table schema false id false (quote tx)) cname (quote tx))) cname (if if_exists true false))))
			(parser '((atom "DROP" true) (? (atom "COLUMN" true)) (define col psql_identifier)) (lambda (id) (sql_drop_column_expr schema id col false false)))
			(parser '((atom "ENGINE" true) "=" (atom "MEMORY" true)) (lambda (id) '((quote altertable) '('table schema false id false (quote tx)) "engine" "memory" (quote tx))))
			(parser '((atom "ENGINE" true) "=" (atom "CACHE" true)) (lambda (id) '((quote altertable) '('table schema false id false (quote tx)) "engine" "cache" (quote tx))))
			(parser '((atom "ENGINE" true) "=" (atom "SLOPPY" true)) (lambda (id) '((quote altertable) '('table schema false id false (quote tx)) "engine" "sloppy" (quote tx))))
			(parser '((atom "ENGINE" true) "=" (atom "LOGGING" true)) (lambda (id) '((quote altertable) '('table schema false id false (quote tx)) "engine" "logged" (quote tx))))
			(parser '((atom "ENGINE" true) "=" (atom "SAFE" true)) (lambda (id) '((quote altertable) '('table schema false id false (quote tx)) "engine" "safe" (quote tx))))
			(parser '((atom "ENGINE" true) "=" (atom "MyISAM" true)) (lambda (id) '((quote altertable) '('table schema false id false (quote tx)) "engine" "safe" (quote tx))))
			(parser '((atom "ENGINE" true) "=" (atom "InnoDB" true)) (lambda (id) '((quote altertable) '('table schema false id false (quote tx)) "engine" "safe" (quote tx))))
			(parser '((atom "COLLATE" true) "=" (define collation (regex "[a-zA-Z0-9_]+"))) (lambda (id) '((quote altertable) '('table schema false id false (quote tx)) "collation" collation (quote tx))))
			(parser '((atom "AUTO_INCREMENT" true) "=" (define ai (regex "[0-9]+"))) (lambda (id) '((quote altertable) '('table schema false id false (quote tx)) "auto_increment" ai (quote tx))))
			(parser '((atom "ALTER" true) (atom "COLUMN" true) (define col psql_identifier) (define body (or /* ALTER COLUMN */
				/* Type and default changes */
				(parser '((atom "TYPE" true) (define type psql_identifier) (define dimensions (or (parser '("(" (define a psql_int) "," (define b psql_int) ")") '((quote list) a b)) (parser '("(" (define a psql_int) ")") '((quote list) a)) (parser empty '((quote list))))) ) (lambda (col) (lambda (id) '('!begin '((quote altercolumn) '('table schema false id false (quote tx)) (sql_bind_storage_column schema id col false planning_session tx) "type" type (quote tx)) '((quote altercolumn) '('table schema false id false (quote tx)) (sql_bind_storage_column schema id col false planning_session tx) "dimensions" dimensions (quote tx))))))
				(parser '((atom "SET" true) (atom "DEFAULT" true) (define def sql_uuid_default)) (lambda (col) (lambda (id) '((quote altercolumn) '('table schema false id false (quote tx)) (sql_bind_storage_column schema id col false planning_session tx) "default_expression" def (quote tx)))))
				(parser '((atom "SET" true) (atom "DEFAULT" true) (define def psql_expression)) (lambda (col) (lambda (id) '((quote altercolumn) '('table schema false id false (quote tx)) (sql_bind_storage_column schema id col false planning_session tx) "default" (sql_type_lower_annotations '() def) (quote tx)))))
				(parser '((atom "DROP" true) (atom "DEFAULT" true)) (lambda (col) (lambda (id) '((quote altercolumn) '('table schema false id false (quote tx)) (sql_bind_storage_column schema id col false planning_session tx) "default" nil (quote tx)))))
				(parser '((atom "COLLATE" true) (define coll psql_identifier)) (lambda (col) (lambda (id) '((quote altercolumn) '('table schema false id false (quote tx)) (sql_bind_storage_column schema id col false planning_session tx) "collation" coll (quote tx)))))
			))) (body col))
		) ","))
	) (begin (if policy (policy schema id true) true)
			(cons '!begin (map alters (lambda (alter) (alter id)))))))

	(define psql_index_name (parser (or psql_identifier_quoted
		(parser (define id psql_identifier_unquoted) (toLower id)))))
	/* Only the key determines uniqueness. INCLUDE has its own declaration
	list and does not participate in ordering or NULL comparison.
	https://www.postgresql.org/docs/18/sql-createindex.html */
	(define psql_index_key (parser '((define column psql_index_name)
		(? (define direction (or (atom "ASC" true) (atom "DESC" true)))))
		(list column (equal?? (coalesceNil direction "ASC") "DESC"))))
	(define psql_create_index_statement (parser '(
		(atom "CREATE" true) (define unique (? (atom "UNIQUE" true))) (atom "INDEX" true)
		(define if_absent (? (atom "IF" true) (atom "NOT" true) (atom "EXISTS" true)))
		(define id psql_index_name) (atom "ON" true)
		(? (define namespace psql_index_name) ".") (define tbl psql_index_name)
		(? (atom "USING" true) (atom "BTREE" true))
		"(" (define keys (+ psql_index_key ",")) ")"
		(? (atom "INCLUDE" true) "(" (define included (+ psql_index_name ",")) ")")
		(define equalnulls psql_unique_null_policy))
		(begin
			(define database (if (or (nil? namespace) (equal? namespace "public")) schema namespace))
			(if policy (policy database tbl true) true)
			(if (and (nil? unique) equalnulls) (error "NULLS NOT DISTINCT requires a unique index") true)
			(define declarations (sql_write_column_declarations database tbl planning_session tx))
			(define bound (sql_storage_column_names declarations (map keys car) false))
			(define payload (sql_storage_column_names declarations (coalesceNil included '()) false))
			(list 'psql_create_index database tbl id (cons 'list bound) (not (nil? unique))
				(list 'list "nulls_not_distinct" equalnulls "descending" (cons 'list (map keys cadr))
					"included" (cons 'list payload))
				(not (nil? if_absent)) 'tx))))
	(define psql_drop_index_statement (parser '(
		(atom "DROP" true) (atom "INDEX" true) (define if_exists (? (atom "IF" true) (atom "EXISTS" true)))
		(? (define namespace psql_index_name) ".") (define id psql_index_name))
		(begin
			(define database (if (or (nil? namespace) (equal? namespace "public")) schema namespace))
			(if policy (policy database true false) true)
			(sql_guard_schema_definition "system" tx planning_session)
			(sql_guard_schema_definition database tx planning_session)
			(if (psql_nonindex_relation? database id tx) (error "relation is not an index: " id) true)
			(define owner (psql_index_owner database id tx))
			(list '!begin
				(if (nil? owner) (if if_exists true (error "index does not exist: " id))
					(begin
						(if policy (policy database owner true) true)
						(list 'drop_index (list 'table database false owner false 'tx) id 'tx (not (nil? if_exists)))))
				(list 'quote '("psql-command-complete" "DROP INDEX"))))))

	/* TODO: ignore comments wherever they occur --> Lexer */
	(define p (parser (or (parser (atom "SHUTDOWN" true) (begin (if policy (policy "system" true true) true) (list shutdown))) (parser (list (atom "SELECT" true) (atom "pg_catalog" true) "." (atom "setval" true) "(" (define seq_name psql_string) "," (define val psql_expression) "," (define is_called psql_expression) ")") (psql_setval_command seq_name val is_called)) (parser (define query psql_select) (build_queryplan_term (sql_expand_views query policy planning_session tx) (sql_queryplan_read_dispatch_session planning_session parse_psql) tx)) (parser (list (atom "EXPLAIN" true) (atom "IR" true) (define query psql_select)) (explain_queryplan_ir (sql_expand_views query policy planning_session tx) tx)) (parser (list (atom "EXPLAIN" true) (atom "REORDER" true) (define query psql_select)) (explain_queryplan_reorder (sql_expand_views query policy planning_session tx) planning_session tx)) (parser (list (atom "EXPLAIN" true) (atom "COMPILE" true) (define query psql_select)) (explain_queryplan_compile (sql_expand_views query policy planning_session tx) parse_started_ns (strlen s) planning_session tx)) (parser (list (atom "EXPLAIN" true) (atom "PHYSICAL" true) (atom "CALIBRATE" true) (atom "DISCOVER" true) (define query psql_select)) (explain_queryplan_physical_calibrate_discover (sql_expand_views query policy planning_session tx) planning_session tx)) (parser (list (atom "EXPLAIN" true) (atom "PHYSICAL" true) (atom "CALIBRATE" true) (atom "VARIANT" true) (define decision_id psql_string) (define variant psql_string) (define query psql_select)) (explain_queryplan_physical_calibrate_variant (sql_expand_views query policy planning_session tx) decision_id variant planning_session tx)) (parser (list (atom "EXPLAIN" true) (atom "PHYSICAL" true) (atom "CALIBRATE" true) (define query psql_select)) (explain_queryplan_physical_calibrate (sql_expand_views query policy planning_session tx) planning_session tx)) (parser (list (atom "EXPLAIN" true) (atom "PHYSICAL" true) (define query psql_select)) (explain_queryplan_physical (sql_expand_views query policy planning_session tx) planning_session tx)) (parser (list (atom "EXPLAIN" true) (define query psql_select)) (list (quote resultrow) (list (quote list) "code" (pretty_print (optimize (build_queryplan_term (sql_expand_views query policy planning_session tx) planning_session tx)) (settings "ExplainWidth"))))) psql_insert_into psql_insert_select psql_create_view psql_create_table (parser (list (atom "ALTER" true) (atom "TABLE" true) (? (atom "ONLY" true)) (define target psql_relation_target) (atom "ALTER" true) (atom "COLUMN" true) (define col psql_identifier) (atom "ADD" true) (atom "GENERATED" true) (or (list (atom "BY" true) (atom "DEFAULT" true)) (atom "ALWAYS" true)) (atom "AS" true) (atom "IDENTITY") "(" (atom "SEQUENCE" true) (atom "NAME" true) psql_identifier "." psql_identifier (? (atom "START" true) (atom "WITH" true) psql_expression) (? (atom "INCREMENT" true) (atom "BY" true) psql_expression) (? (atom "NO" true) (atom "MINVALUE" true)) (? (atom "NO" true) (atom "MAXVALUE" true)) (? (atom "CACHE" true) psql_expression) ")") (match target (list schema2 id) (list (quote altercolumn) (list (quote table) (coalesce schema2 schema) false id false (quote tx)) col "auto_increment" true (quote tx)))) (parser (list (atom "ALTER" true) (atom "TABLE" true) (? (atom "ONLY" true)) (define target psql_relation_target) (atom "ALTER" true) (atom "COLUMN" true) (define col psql_identifier) (atom "SET" true) (atom "DEFAULT" true) (atom "nextval" true) "(" psql_string "::" (atom "regclass" true) ")") (match target (list schema2 id) (list (quote altercolumn) (list (quote table) (coalesce schema2 schema) false id false (quote tx)) col "auto_increment" true (quote tx)))) psql_alter_table psql_update psql_delete psql_truncate (parser (list (atom "ALTER" true) (or (atom "DATABASE" true) (atom "SCHEMA" true)) (define id psql_identifier) (atom "SET" true) (atom "STORAGE" true) (define opts (+ (parser (list (define k psql_identifier) "=" (define v psql_expression)) (list k v)) ","))) (begin (if policy (policy "system" true true) true) (list (quote alterdatabase_storage) id (cons (quote list) (merge opts)) nil nil (list (quote session) "__memcp_tx")))) (parser (list (atom "ALTER" true) (or (atom "DATABASE" true) (atom "SCHEMA" true)) (define id psql_identifier) (atom "SET" true) (atom "STORAGE" true) (atom "FROM" true) (or (atom "DATABASE" true) (atom "SCHEMA" true)) (define source psql_identifier)) (begin (if policy (policy "system" true true) true) (list (quote alterdatabase_storage) id nil source nil (list (quote session) "__memcp_tx")))) (parser (list (atom "ALTER" true) (or (atom "DATABASE" true) (atom "SCHEMA" true)) (define id psql_identifier) (atom "SET" true) (atom "STORAGE" true) (atom "FROM" true) (atom "TABLE" true) (define source (or (parser (list (define source_schema psql_identifier) "." (define source_table psql_identifier)) (list source_schema source_table)) (parser (define source_table psql_identifier) (list nil source_table))))) (match source (list source_schema source_table) (begin (if policy (policy (coalesce source_schema schema) source_table false) true) (if policy (policy "system" true true) true) (list (quote alterdatabase_storage) id nil (coalesce source_schema schema) source_table (list (quote session) "__memcp_tx"))))) (parser (list (atom "CREATE" true) (atom "DATABASE" true) (define ifnot (? (atom "IF" true) (atom "NOT" true) (atom "EXISTS" true))) (define id psql_identifier) (? (atom "WITH" true) (* (or psql_identifier "=" psql_expression)))) (list (quote create_sql_database) (quote tx) id (if ifnot true false) nil nil (list (quote quote) (sql_database_create_authorization policy id (if ifnot true false))))) (parser (list (atom "CREATE" true) (atom "SCHEMA" true) (define ifnot (? (atom "IF" true) (atom "NOT" true) (atom "EXISTS" true))) (define id psql_identifier)) (list (quote create_sql_database) (quote tx) id true nil nil (list (quote quote) (sql_database_create_authorization policy id (if ifnot true false))))) (parser (regex "^[\\r\\n\\t ]*ALTER DATABASE (?s:.*)\\z") true) (parser (regex "^[\\r\\n\\t ]*ALTER SCHEMA (?s:.*)\\z") true) (parser (regex "^[\\r\\n\\t ]*ALTER FUNCTION (?s:.*)\\z") true) (parser (regex "^[\\r\\n\\t ]*CREATE EXTENSION (?s:.*)\\z") true) (parser (regex "^[\\r\\n\\t ]*COMMENT ON EXTENSION (?s:.*)\\z") true) (parser (regex "^[\\r\\n\\t ]*CREATE SEQUENCE (?s:.*)\\z") true) (parser (regex "^[\\r\\n\\t ]*ALTER SEQUENCE (?s:.*)\\z") true) (parser (regex "^[\\r\\n\\t ]*CREATE STATISTICS (?s:.*)\\z") true) (parser (regex "^[\\r\\n\\t ]*ALTER STATISTICS (?s:.*)\\z") true) (parser (regex "^[\\r\\n\\t ]*CREATE TRIGGER (?s:.*)\\z") true) (parser (list (atom "CREATE" true) (or (atom "USER" true) (atom "ROLE" true)) (define username psql_identifier) (? (or (list (atom "IDENTIFIED" true) (atom "BY" true) (define password psql_expression)) (list (? (atom "WITH" true)) (? (or (atom "SUPERUSER" true) (atom "LOGIN" true))) (atom "PASSWORD" true) (define password psql_expression))))) (begin (if policy (policy "system" true true) true) (list (quote insert) (list (quote table) "system" false "user" false (quote tx)) (list list "username" "password" "admin") (list list (list list username (list (quote password) (sql_type_formula '() password)) false)) (list list) (list (quote lambda) (list) (list (quote error) "user already exists"))))) (parser (list (atom "ALTER" true) (atom "USER" true) (define username psql_identifier) (? (atom "WITH" true)) (atom "PASSWORD" true) (define password psql_expression)) (begin (if policy (policy "system" true true) true) (compile_scan_plan (quote scan) (list session "__memcp_tx") (list (quote table) "system" false "user" false (quote tx)) (list (quote list) "username") (list (quote lambda) (list (quote username)) (list (quote equal?) (quote username) username)) (list (quote list) "$update") (list (quote lambda) (list (quote __scan_acc) (quote $update)) (list (quote begin) (list (quote $update) (list (quote list) "password" (list (quote password) (sql_type_formula '() password)))) (quote __scan_acc))) nil nil false))) (parser (list (atom "ALTER" true) (atom "USER" true) (define username psql_identifier) (atom "IDENTIFIED" true) (atom "BY" true) (define password psql_expression)) (begin (if policy (policy "system" true true) true) (compile_scan_plan (quote scan) (list session "__memcp_tx") (list (quote table) "system" false "user" false (quote tx)) (list (quote list) "username") (list (quote lambda) (list (quote username)) (list (quote equal?) (quote username) username)) (list (quote list) "$update") (list (quote lambda) (list (quote __scan_acc) (quote $update)) (list (quote begin) (list (quote $update) (list (quote list) "password" (list (quote password) (sql_type_formula '() password)))) (quote __scan_acc))) nil nil false))) (parser (list (atom "ALTER" true) (atom "USER" true) (define username psql_identifier) (atom "SUPERUSER" true)) (begin (if policy (policy "system" true true) true) (compile_scan_plan (quote scan) (list session "__memcp_tx") (list (quote table) "system" false "user" false (quote tx)) (list (quote list) "username") (list (quote lambda) (list (quote username)) (list (quote equal?) (quote username) username)) (list (quote list) "$update") (list (quote lambda) (list (quote __scan_acc) (quote $update)) (list (quote begin) (list (quote $update) (list (quote list) "admin" true)) (quote __scan_acc))) nil nil false))) (parser (list (atom "ALTER" true) (atom "USER" true) (define username psql_identifier) (atom "NOSUPERUSER" true)) (begin (if policy (policy "system" true true) true) (compile_scan_plan (quote scan) (list session "__memcp_tx") (list (quote table) "system" false "user" false (quote tx)) (list (quote list) "username") (list (quote lambda) (list (quote username)) (list (quote equal?) (quote username) username)) (list (quote list) "$update") (list (quote lambda) (list (quote __scan_acc) (quote $update)) (list (quote begin) (list (quote $update) (list (quote list) "admin" (list (quote protected_sql_admin_revoke_value) username))) (quote __scan_acc))) nil nil false))) (parser (list (atom "DROP" true) (or (atom "USER" true) (atom "ROLE" true)) (? (atom "IF" true) (atom "EXISTS" true)) (define username psql_identifier)) (begin (if policy (policy "system" true true) true) (cons (quote !begin) (list (list (quote protect_sql_root_admin) username "drop") (compile_scan_plan (quote scan) (list session "__memcp_tx") (list (quote table) "system" false "access" false (quote tx)) (list (quote list) "username") (list (quote lambda) (list (quote username)) (list (quote equal??) (quote username) username)) (list list "$update") (list (quote lambda) (list (quote __scan_acc) (quote $update)) (list (quote +) (quote __scan_acc) (list (quote if) (list (quote $update)) 1 0))) 0 (quote +) false) (compile_scan_plan (quote scan) (list session "__memcp_tx") (list (quote table) "system" false "user" false (quote tx)) (list (quote list) "username") (list (quote lambda) (list (quote username)) (list (quote equal??) (quote username) username)) (list list "$update") (list (quote lambda) (list (quote __scan_acc) (quote $update)) (list (quote +) (quote __scan_acc) (list (quote if) (list (quote $update)) 1 0))) 0 (quote +) false))))) (parser (list (atom "GRANT" true) (atom "ALL" true) (? (atom "PRIVILEGES" true)) (atom "ON" true) (atom "*" true) (atom "." true) (atom "*" true) (atom "TO" true) (define username psql_identifier)) (begin (if policy (policy "system" true true) true) (compile_scan_plan (quote scan) (list session "__memcp_tx") (list (quote table) "system" false "user" false (quote tx)) (list (quote list) "username") (list (quote lambda) (list (quote username)) (list (quote equal?) (quote username) username)) (list (quote list) "$update") (list (quote lambda) (list (quote __scan_acc) (quote $update)) (list (quote begin) (list (quote $update) (list (quote list) "admin" true)) (quote __scan_acc))) nil nil false))) (parser (list (atom "REVOKE" true) (atom "ALL" true) (? (atom "PRIVILEGES" true)) (atom "ON" true) (atom "*" true) (atom "." true) (atom "*" true) (atom "FROM" true) (define username psql_identifier)) (begin (if policy (policy "system" true true) true) (compile_scan_plan (quote scan) (list session "__memcp_tx") (list (quote table) "system" false "user" false (quote tx)) (list (quote list) "username") (list (quote lambda) (list (quote username)) (list (quote equal?) (quote username) username)) (list (quote list) "$update") (list (quote lambda) (list (quote __scan_acc) (quote $update)) (list (quote begin) (list (quote $update) (list (quote list) "admin" (list (quote protected_sql_admin_revoke_value) username))) (quote __scan_acc))) nil nil false))) (parser (list (atom "GRANT" true) (+ (or psql_identifier "," (atom "ALL" true) (atom "PRIVILEGES" true) (atom "SELECT" true) (atom "CONNECT" true) (atom "USAGE" true))) (atom "ON" true) (atom "DATABASE" true) (define db psql_identifier) (atom "TO" true) (define username psql_identifier)) (begin (if policy (policy "system" true true) true) (list (quote insert) (list (quote table) "system" false "access" false (quote tx)) (list (quote list) "username" "database") (list (quote list) (list (quote list) username db)) (list list) (list (quote lambda) (list) false)))) (parser (list (atom "GRANT" true) (+ (or psql_identifier "," (atom "ALL" true) (atom "PRIVILEGES" true) (atom "SELECT" true) (atom "CONNECT" true) (atom "USAGE" true))) (atom "ON" true) (atom "SCHEMA" true) (define db psql_identifier) (atom "TO" true) (define username psql_identifier)) (begin (if policy (policy "system" true true) true) (list (quote insert) (list (quote table) "system" false "access" false (quote tx)) (list (quote list) "username" "database") (list (quote list) (list (quote list) username db)) (list list) (list (quote lambda) (list) false)))) (parser (list (atom "GRANT" true) (+ (or psql_identifier "," (atom "ALL" true) (atom "PRIVILEGES" true) (atom "SELECT" true) (atom "CONNECT" true) (atom "USAGE" true))) (atom "ON" true) (atom "ALL" true) (atom "TABLES" true) (atom "IN" true) (atom "SCHEMA" true) (define db psql_identifier) (atom "TO" true) (define username psql_identifier)) (begin (if policy (policy "system" true true) true) (list (quote insert) (list (quote table) "system" false "access" false (quote tx)) (list (quote list) "username" "database") (list (quote list) (list (quote list) username db)) (list list) (list (quote lambda) (list) false)))) (parser (list (atom "REVOKE" true) (+ (or psql_identifier "," (atom "ALL" true) (atom "PRIVILEGES" true) (atom "SELECT" true) (atom "CONNECT" true) (atom "USAGE" true))) (atom "ON" true) (atom "DATABASE" true) (define db psql_identifier) (atom "FROM" true) (define username psql_identifier)) (begin (if policy (policy "system" true true) true) (compile_scan_plan (quote scan) (list session "__memcp_tx") (list (quote table) "system" false "access" false (quote tx)) (list list "username" "database") (list (quote lambda) (list (quote username) (quote database)) (list (quote and) (list (quote equal??) (quote username) username) (list (quote equal??) (quote database) db))) (list list "$update") (list (quote lambda) (list (quote __scan_acc) (quote $update)) (list (quote +) (quote __scan_acc) (list (quote if) (list (quote $update)) 1 0))) 0 (quote +) false))) (parser (list (atom "REVOKE" true) (+ (or psql_identifier "," (atom "ALL" true) (atom "PRIVILEGES" true) (atom "SELECT" true) (atom "CONNECT" true) (atom "USAGE" true))) (atom "ON" true) (atom "SCHEMA" true) (define db psql_identifier) (atom "FROM" true) (define username psql_identifier)) (begin (if policy (policy "system" true true) true) (compile_scan_plan (quote scan) (list session "__memcp_tx") (list (quote table) "system" false "access" false (quote tx)) (list list "username" "database") (list (quote lambda) (list (quote username) (quote database)) (list (quote and) (list (quote equal??) (quote username) username) (list (quote equal??) (quote database) db))) (list list "$update") (list (quote lambda) (list (quote __scan_acc) (quote $update)) (list (quote +) (quote __scan_acc) (list (quote if) (list (quote $update)) 1 0))) 0 (quote +) false))) (parser (list (atom "REVOKE" true) (+ (or psql_identifier "," (atom "ALL" true) (atom "PRIVILEGES" true) (atom "SELECT" true) (atom "CONNECT" true) (atom "USAGE" true))) (atom "ON" true) (atom "ALL" true) (atom "TABLES" true) (atom "IN" true) (atom "SCHEMA" true) (define db psql_identifier) (atom "FROM" true) (define username psql_identifier)) (begin (if policy (policy "system" true true) true) (compile_scan_plan (quote scan) (list session "__memcp_tx") (list (quote table) "system" false "access" false (quote tx)) (list list "username" "database") (list (quote lambda) (list (quote username) (quote database)) (list (quote and) (list (quote equal?) (quote username) username) (list (quote equal?) (quote database) db))) (list list "$update") (list (quote lambda) (list (quote __scan_acc) (quote $update)) (list (quote +) (quote __scan_acc) (list (quote if) (list (quote $update)) 1 0))) 0 (quote +) false))) psql_create_index_statement psql_drop_index_statement (parser (list (atom "SHOW" true) (atom "CREATE" true) (atom "TABLE" true) (define schema2 psql_identifier) (atom "." true) (define id psql_identifier)) (list (quote resultrow) (list (quote list) "Table" id "Create Table" (list (quote format_create_table) schema2 id)))) (parser (list (atom "SHOW" true) (atom "CREATE" true) (atom "TABLE" true) (define id psql_identifier)) (list (quote resultrow) (list (quote list) "Table" id "Create Table" (list (quote format_create_table) schema id)))) (parser (list (atom "SHOW" true) (atom "DATABASES" true)) (list (quote map) (list (quote show)) (list (quote lambda) (list (quote schema)) (list (quote resultrow) (list (quote list) "Database" (quote schema)))))) (parser (list (atom "SHOW" true) (atom "TABLES" true) (? (atom "FROM" true) (define schema psql_identifier))) (list (quote map) (list (quote show) schema) (list (quote lambda) (list (quote tbl)) (list (quote resultrow) (list (quote list) "Table" (quote tbl)))))) (parser (list (atom "SHOW" true) (atom "TABLE" true) (atom "STATUS" true) (? (atom "FROM" true) (define schema psql_identifier) (? (atom "LIKE" true) (define likepattern psql_expression)))) (list (quote map) (list (quote show) schema) (list (quote lambda) (list (quote tbl)) (list (quote if) (list (quote strlike) (quote tbl) (list (quote coalesce) (quote likepattern) "%")) (list (quote resultrow) (list (quote list) "name" (quote tbl) "rows" "1")))))) (parser (list (or (atom "DESCRIBE" true) (atom "DESC" true)) (define schema2 psql_identifier) (atom "." true) (define id psql_identifier)) (list (quote map) (list (quote show) schema2 id) (list (quote lambda) (list (quote line)) (list (quote resultrow) (quote line))))) (parser (list (or (atom "DESCRIBE" true) (atom "DESC" true)) (define id psql_identifier)) (list (quote map) (list (quote show) schema id) (list (quote lambda) (list (quote line)) (list (quote resultrow) (quote line))))) (parser (list (atom "SHOW" true) (atom "FULL" true) (atom "COLUMNS" true) (atom "FROM" true) (define id psql_identifier)) (list (quote map) (list (quote show) schema id) (list (quote lambda) (list (quote line)) (list (quote resultrow) (quote line))))) (parser (list (atom "SHOW" true) (atom "TRIGGERS" true) (? (atom "FROM" true) (define tgtschema psql_identifier))) (list (quote map) (list (quote show_triggers) (coalesce tgtschema schema)) (list (quote lambda) (list (quote tr)) (list (quote resultrow) (quote tr))))) (parser (list (atom "SHOW" true) (atom "ENGINES" true)) (cons (quote !begin) (list (list (quote resultrow) (list (quote list) "Engine" "SAFE" "Support" "DEFAULT" "Comment" "Safe durable engine" "Transactions" "NO" "XA" "NO" "Savepoints" "NO")) (list (quote resultrow) (list (quote list) "Engine" "LOGGING" "Support" "YES" "Comment" "Append-only logging engine" "Transactions" "NO" "XA" "NO" "Savepoints" "NO")) (list (quote resultrow) (list (quote list) "Engine" "MEMORY" "Support" "YES" "Comment" "In-memory engine" "Transactions" "NO" "XA" "NO" "Savepoints" "NO")) (list (quote resultrow) (list (quote list) "Engine" "CACHE" "Support" "YES" "Comment" "In-memory evictable engine" "Transactions" "NO" "XA" "NO" "Savepoints" "NO")) (list (quote resultrow) (list (quote list) "Engine" "SLOPPY" "Support" "YES" "Comment" "Relaxed engine" "Transactions" "NO" "XA" "NO" "Savepoints" "NO")) (list (quote resultrow) (list (quote list) "Engine" "MyISAM" "Support" "YES" "Comment" "Alias of SAFE" "Transactions" "NO" "XA" "NO" "Savepoints" "NO")) (list (quote resultrow) (list (quote list) "Engine" "InnoDB" "Support" "YES" "Comment" "Alias of SAFE" "Transactions" "NO" "XA" "NO" "Savepoints" "NO")) (list (quote resultrow) (list (quote list) "Engine" "CSV" "Support" "YES" "Comment" "Alias of SAFE" "Transactions" "NO" "XA" "NO" "Savepoints" "NO"))))) (parser (list (atom "SHOW" true) (or (atom "CHARSET" true) (list (atom "CHARACTER" true) (atom "SET" true))) (? (atom "LIKE" true) (define likepattern psql_expression))) (cons (quote !begin) (list (list (quote resultrow) (list (quote list) "Charset" "utf8mb4" "Description" "UTF-8 Unicode" "Default collation" "utf8mb4_general_ci" "Maxlen" 4))))) (parser (list (atom "SHOW" true) (atom "COLLATION" true) (? (atom "LIKE" true) (define likepattern psql_expression))) (cons (quote !begin) (list (list (quote resultrow) (list (quote list) "Collation" "utf8mb4_general_ci" "Charset" "utf8mb4" "Id" 255 "Default" "YES" "Compiled" "YES" "Sortlen" 1)) (list (quote resultrow) (list (quote list) "Collation" "utf8mb4_bin" "Charset" "utf8mb4" "Id" 254 "Default" "NO" "Compiled" "YES" "Sortlen" 1))))) (parser (list (atom "SHOW" true) (atom "PLUGINS" true)) (quote true)) (parser (list (atom "SHOW" true) (atom "PROCESSLIST" true)) (list (quote map) (list (quote show_processlist)) (list (quote lambda) (list (quote row)) (list (quote resultrow) (quote row))))) (parser (list (atom "SHOW" true) (atom "FULL" true) (atom "PROCESSLIST" true)) (list (quote map) (list (quote show_processlist) true) (list (quote lambda) (list (quote row)) (list (quote resultrow) (quote row))))) (parser (list (atom "KILL" true) (? (or (atom "QUERY" true) (atom "CONNECTION" true))) (define id psql_expression)) (list (quote kill_query) id)) (parser (list (atom "SHOW" true) (? (or (atom "GLOBAL" true) (atom "SESSION" true))) (atom "VARIABLES" true) (? (atom "LIKE" true) (define likepattern psql_expression))) (cons (quote !begin) (list (list (quote resultrow) (list (quote list) "Variable_name" "version" "Value" "0.9")) (list (quote resultrow) (list (quote list) "Variable_name" "character_set_server" "Value" "utf8mb4")) (list (quote resultrow) (list (quote list) "Variable_name" "collation_server" "Value" "utf8mb4_general_ci")) (list (quote resultrow) (list (quote list) "Variable_name" "lower_case_table_names" "Value" 0))))) (parser (list (atom "SHOW" true) (atom "VARIABLES" true)) (list (quote map_assoc) (list (quote list) "version" "0.9") (list (quote lambda) (list (quote key) (quote value)) (list (quote resultrow) (list (quote list) "Variable_name" (quote key) "Value" (quote value)))))) (parser (list (atom "SET" true) (atom "NAMES" true) (define charset psql_expression)) (quote true)) (parser (list (atom "SET" true) (atom "TIME" true) (atom "ZONE" true) (atom "LOCAL" true)) (list (quote session) "time_zone" "SYSTEM")) (parser (list (atom "SET" true) (atom "TIME" true) (atom "ZONE" true) (atom "DEFAULT" true)) (list (quote session) "time_zone" (globalvars "time_zone"))) (parser (list (atom "SET" true) (atom "TIME" true) (atom "ZONE" true) (define tz psql_expression)) (list (quote session) "time_zone" (sql_type_lower_annotations '() tz))) (parser (list (atom "SET" true) (atom "timezone" true) (or "=" (atom "TO" true)) (define tz psql_expression)) (list (quote session) "time_zone" (sql_type_lower_annotations '() tz))) (parser (list (atom "DROP" true) (atom "DATABASE" true) (define if_exists (? (atom "IF" true) (atom "EXISTS" true))) (define id psql_identifier)) (begin (if policy (policy "system" true true) true) (list (quote drop_sql_database) (list (quote session) "__memcp_tx") id (if if_exists true false)))) (parser '((atom "DROP" true) (atom "TABLE" true)
			(define if_exists (? (atom "IF" true) (atom "EXISTS" true)))
			(define target psql_relation_target))
			(match target '(schema2 id)
				(list '!begin
					(list 'droptable (coalesce schema2 schema) id (if if_exists true false) 'tx)
					(list 'quote '("psql-command-complete" "DROP TABLE")))))
		(parser (list (atom "DROP" true) (atom "VIEW" true) (define if_exists (? (atom "IF" true) (atom "EXISTS" true))) (define target psql_relation_target)) (match target (list schema2 id) (begin (define view_schema (coalesce schema2 schema)) (if policy (policy view_schema id true) true) (list (quote drop_sql_view) (list (quote session) "__memcp_tx") view_schema id (if if_exists true false))))) (parser (list (atom "RENAME" true) (atom "TABLE" true) (define oldname psql_identifier) (atom "TO" true) (define newname psql_identifier)) (list (quote begin) (list (quote define) (quote rename_target) (list (quote table) schema false oldname false (quote tx))) (list (quote renametable) (quote rename_target) newname false (list (quote show) (quote rename_target) "identity" (quote tx)) (quote tx)))) (parser (list (atom "SET" true) (? (atom "SESSION" true)) (define vars (* (parser (list (? "@") (define key psql_identifier) (or "=" (atom ":=" true)) (define value (or (parser (atom "content" true) "content") (parser (atom "warning" true) "warning") (parser (atom "heap" true) "heap") psql_expression))) (list (quote session) key (sql_type_lower_annotations '() value))) ","))) (cons (quote !begin) vars)) (parser (list (atom "LOCK" true) (or (atom "TABLES" true) (atom "TABLE" true)) (define locks (+ (parser (list (define tbl psql_identifier) (? (atom "AS" true) (define alias psql_identifier)) (define mode (or (parser (atom "WRITE" true) true) (parser (list (atom "LOW_PRIORITY" true) (atom "WRITE" true)) true) (parser (list (atom "READ" true) (? (atom "LOCAL" true))) nil)))) (list tbl (not (nil? mode)))) ","))) (list (quote locktables) (cons (quote list) (map locks (lambda (l) (cons (quote list) (list schema (nth l 0) (nth l 1)))))) (quote tx))) (parser (list (atom "UNLOCK" true) (or (atom "TABLES" true) (atom "TABLE" true))) (list (quote unlocktables) (quote tx))) (parser (list (atom "SHOW" true) (or (atom "INDEXES" true) (atom "INDEX" true) (atom "KEYS" true)) (atom "FROM" true) psql_identifier (? (atom "WHERE" true) psql_expression)) "ignore") (parser (list (atom "ANALYZE" true) (atom "TABLE" true) psql_identifier) "ignore") (parser (list (atom "USE" true) (define db psql_identifier)) (list (quote session) "schema" db)) (parser (list (atom "START" true) (atom "ACID" true) (atom "TRANSACTION" true)) (list (quote tx_begin_acid) (quote session) (quote tx))) (parser (list (atom "START" true) (atom "TRANSACTION" true)) (list (quote tx_begin) (quote session) (quote tx))) (parser (list (atom "BEGIN" true)) (list (quote tx_begin) (quote session) (quote tx))) (parser (list (atom "COMMIT" true)) (list (quote tx_commit) (quote session))) (parser (list (atom "ROLLBACK" true)) (list (quote tx_rollback) (quote session))) "")))
	((parser (define command p) command "^(?:/\\*.*?\\*/|--[^\r\n]*[\r\n]|--[^\r\n]*$|[\r\n\t ]+)+") s)
)))

(define psql_copy_def (parser '(psql_identifier /* ignore */ "." (define tbl psql_identifier) "(" (define columns (+ psql_identifier ",")) ")") '(tbl columns)))

(define psql_path_dir (lambda (source)
	(if (string? source)
		(match source
			(regex "^(.*)/[^/]+$" _ dir) (if (equal? dir "") "/" dir)
			".")
		nil)
))

(define psql_dump_sql_source (lambda (source)
	(if (string? source)
		(match source
			(regex ".*\\.sql(?:\\.gz)?$" _) source
			(concat source "/restore.sql"))
		source)
))

(define psql_copy_unescape (lambda (s)
	(replace
		(replace
			(replace
				(replace
					(replace s "\\n" "\n")
					"\\t" "\t")
				"\\r" "\r")
			"\\b" "\b")
		"\\\\" "\\")
))

(define psql_copy_decode_field (lambda (field raw_type)
	(if (equal? field "\\N")
		nil
		(begin
			(define unescaped (psql_copy_unescape field))
			(match (toLower (coalesce raw_type ""))
				"boolean" (match unescaped
					"t" true
					"f" false
					unescaped)
				unescaped)
		)
)))

(define psql_copy_column_types (lambda (schema tbl columns) (begin
	(define table_info (show schema tbl))
	(map columns (lambda (col) (begin
		(define col_info (sql_bound_column table_info col false))
		(toLower (coalesce (if col_info (col_info "RawType") nil) (if col_info (col_info "Type") nil) ""))
	)))
)))

(define psql_copy_decode_row (lambda (fields column_types)
	(map (produceN (count fields)) (lambda (i)
		(psql_copy_decode_field (nth fields i) (nth column_types i))
	))
))

(define psql_copy_line_payload (lambda (line)
	(if (and (> (strlen line) 0) (equal? (substr line (- (strlen line) 1) 1) "\n"))
		(substr line 0 (- (strlen line) 1))
		line)
))

/* The dump COPY importer has no whole-COPY native transaction. Reject a
preexisting CHECK before reading/buffering the first chunk, and recheck at each
actual sink against later declaration publication. Ordinary COPY is unchanged. */
(define psql_copy_require_target (lambda (schema tbl) (begin
	(define target (table schema false tbl false nil))
	(if target true (error "COPY target does not exist"))
	(if (empty_list? (coalesceNil ((show target "constraints") "Checks") '())) true
		(error "COPY into a CHECK-constrained table requires a native whole-statement owner"))
	(if (empty_list? (show target "statement_triggers")) true
		(error "COPY into a statement-triggered table requires a native whole-statement owner")))))

(define psql_copy_flush_rows (lambda (schema tbl columns state) (begin (define rows (state "copy_rows")) (if (empty_list? rows) false (begin (psql_copy_require_target schema tbl) (insert (table schema false tbl false nil) columns (reverse rows)) (state "copy_rows" (list)) (state "copy_rows_count" 0) true)))))

(define psql_copy_stdin_line (lambda (schema state line) (begin
	(define tbl (state "copy_tbl"))
	(define columns (state "copy_cols"))
	(define column_types (state "copy_types"))
	(if (equal? (psql_copy_line_payload line) "\\.")
		(begin
			(psql_copy_flush_rows schema tbl columns state)
			(state "copy_tbl" nil)
			(state "copy_cols" nil)
			(state "copy_types" nil)
			true)
		(begin
			(state "copy_rows" (cons
				(psql_copy_decode_row (split (psql_copy_line_payload line) "\t") column_types)
				(state "copy_rows")))
			(state "copy_rows_count" (+ (state "copy_rows_count") 1))
			(if (>= (state "copy_rows_count") 1000)
				(psql_copy_flush_rows schema tbl columns state)
				false)))
)))

(define psql_copy_insert_stream (lambda (schema tbl columns source) (begin
	(psql_copy_require_target schema tbl)
	(define state (newsession))
	(state "copy_tbl" tbl)
	(state "copy_cols" (sql_storage_column_names (get_schema schema tbl nil) columns false))
	(state "copy_types" (psql_copy_column_types schema tbl columns))
	(state "copy_rows" '())
	(state "copy_rows_count" 0)
	(load source (lambda (line)
		(if (equal? (psql_copy_line_payload line) "")
			false
			(psql_copy_stdin_line schema state line))) "\n")
	(psql_copy_flush_rows schema tbl (state "copy_cols") state)
)))

(define psql_skip_function_line (lambda (state psql_line line)
	(match line
		(concat b "$$;\n") (state "line" psql_line)
		true
)))

(define psql_normalize_command (lambda (command)
	(replace command "::character varying" "")
))

/* Best-effort schema retargeting for pg_dump output. Uses regex word
boundaries so that schema names embedded inside larger identifiers are not
accidentally rewritten. Only simple identifier characters are recognised
for the source schema; quoted or unusual identifiers fall back to a plain
substring replace (which is the historical behaviour). */
(define psql_retarget_command (lambda (command source_schema target_schema)
	(if (or (nil? source_schema) (equal? source_schema target_schema))
		command
		(begin
			(define target_ref (match target_schema
				(regex "^[a-zA-Z_][a-zA-Z0-9_]*$" _) target_schema
				(concat "\"" target_schema "\"")))
			(if (match source_schema (regex "^[a-zA-Z_][a-zA-Z0-9_]*$" _) true false)
				(regexp_replace
					(regexp_replace
						(regexp_replace command
							(concat "\\b" source_schema "\\.") (concat target_ref "."))
						(concat "\\bDATABASE\\s+" source_schema "\\b") (concat "DATABASE " target_ref))
					(concat "\\bSCHEMA\\s+" source_schema "\\b") (concat "SCHEMA " target_ref))
				(replace
					(replace
						(replace command (concat source_schema ".") (concat target_ref "."))
						(concat "DATABASE " source_schema) (concat "DATABASE " target_ref))
					(concat "SCHEMA " source_schema) (concat "SCHEMA " target_ref)))))
))

(define psql_handle_copy_path (lambda (schema source_dir def path) (begin
	(match (psql_copy_def def) '(tbl columns) (begin
		(if source_dir
			(psql_copy_insert_stream schema tbl columns (replace path "$$PATH$$" source_dir))
			(error "load_psql: COPY FROM path requires a path source"))
	))
)))

(define psql_import_createdatabase_name (lambda (plan)
	(match plan
		((symbol create_sql_database) _tx id _if_not_exists _options _source _actor) id
		nil)
))

(define psql_import_dropdatabase (lambda (plan)
	(match plan
		(cons op tail) (or (equal? op (quote dropdatabase)) (equal? op (quote drop_sql_database)))
		false)
))

(define psql_import_plan (lambda (schema dump_schema command policy tx) (begin
	/* Resolve and authorize the statement against its destination. Once
	the dump schema is known, the original namespace need not exist here. */
	(define plan (parse_psql schema (psql_retarget_command command dump_schema schema) policy nil tx))
	(define created_schema (psql_import_createdatabase_name plan))
	(if created_schema
		(list (coalesce dump_schema created_schema) '((quote create_sql_database) (quote tx) schema true nil nil (nth plan 6)))
		(psql_import_dropdatabase plan) (list dump_schema true)
		(list dump_schema plan)))))

(define psql_eval_import_command (lambda (schema source_dir dump_schema command policy tx session) (begin
	(define resultrow (lambda (row) true))
	(match command
		(regex "^[\\r\\n\\t ]*COPY (.*) FROM '([^']+)'\\z" _ def path)
		(begin
			(psql_handle_copy_path schema source_dir def path)
			dump_schema)
		(match (psql_import_plan schema dump_schema command policy tx) '(next_dump_schema plan) (begin
			(eval (sql_queryplan_bind_tx_calls plan))
			next_dump_schema)))
)))

(define load_psql (lambda (schema source policy) (begin
	(set state (newsession))
	(set resultrow print)
	(set session (newsession))
	(set source_sql (psql_dump_sql_source source))
	(set source_dir (psql_path_dir source_sql))
	(state "dump_schema" nil)
	(define psql_line (lambda (line) (begin
		(if (not (nil? (state "copy_tbl")))
			(psql_copy_stdin_line schema state line)
			(match line
				(concat "--" b) false
				(concat "\\" b "\n") false
				(concat "CREATE FUNCTION " b "\n")
				(state "line" (lambda (line)
					(psql_skip_function_line state psql_line line)))
				(concat "COPY " def " FROM stdin;\n")
				(match (psql_copy_def def) '(tbl columns) (begin
					(psql_copy_require_target schema tbl)
					(state "copy_tbl" tbl)
					(state "copy_cols" (sql_storage_column_names (get_schema schema tbl nil) columns false))
					(state "copy_types" (psql_copy_column_types schema tbl columns))
					(state "copy_rows" '())
					(state "copy_rows_count" 0)))
				(concat "COPY " def " FROM '" path "';\n") (psql_handle_copy_path schema source_dir def path)
				(concat start ";" rest) (begin
					(state "dump_schema" (psql_eval_import_command
						schema
						source_dir
						(state "dump_schema")
						(psql_normalize_command (concat (state "sql") start))
						policy nil session))
					(state "sql" rest))
				(state "sql" (concat (state "sql") line))))
	)))
	(state "line" psql_line)
	(state "sql" "")
	(load source_sql (lambda (line) (begin
		((state "line") line)
	)) "\n")
)))
