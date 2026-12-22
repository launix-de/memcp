/*
Copyright (C) 2023-2026, 2024, 2026  Carl-Philip Hänsch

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

(define sql_builtins (coalesce sql_builtins (newsession)))

/* MySQL removes a dropped column from each declared unique key. The native
retirement owner deliberately keeps its dependency refusal for other callers.
Read declarations inside the existing native statement lease, so a failed
reduced key, foreign dependency or column retirement undoes the whole prefix. */
(define mysql_drop_column (lambda (target name ifexists tx)
	(with_schema_mutation (list target) tx (lambda (tx) (!begin
		(define column (show target "column" name true tx))
		(if (nil? column)
			(altertable target (if ifexists "drop_if_exists" "drop") name tx nil true)
			(!begin
				(define declarations (show target "declarations" tx))
				(define keys ((declarations "constraints") "Unique"))
				(reduce (filter keys (lambda (key) (has? (key "Cols") (column "Field"))))
					(lambda (_ key) (!begin
						(define remaining (sql_storage_column_names (declarations "columns")
							(filter (key "Cols") (lambda (col) (not (equal? col (column "Field"))))) false))
						(dropkey target (key "Id") tx)
						(if (empty_list? remaining) true
							(createkey target (key "Id") true remaining tx
								(list "constraint_name" (key "constraint_name")
									"nulls_not_distinct" (key "nulls_not_distinct")))))) true)
				(altertable target (if ifexists "drop_if_exists" "drop") name tx nil true))))))))


/* Aggregate function registry: maps uppercase name → (reduce neutral ordered).
ordered=false: ORDER BY in OVER() can be ignored (result independent of row order)
ordered=true: ORDER BY matters → ORC running aggregate (e.g. GROUP_CONCAT)
Users can register custom aggregates: (sql_aggregates "PRODUCT" '(* 1 false)) */
(define sql_aggregates (coalesce sql_aggregates (newsession)))
/* Marker symbol for AVG in result-title extraction (see psql-parser).
NULL on an empty group (count 0) or all-NULL input (sum nil) comes from div_null. */
(define sql_avg_divide (lambda (sum count)
	(div_null sum count)))
(define sql_nonnull_count_expr (lambda (expr)
	(list (quote if) (list (quote nil?) expr) 0 1)))
/* DISTINCT qualifies the aggregate input, independently of the reducer.
The shared physical group owner consumes this logical modifier using native
unique value relations; it is never an executable accumulator factory. */
(define sql_distinct_aggregate_expr (lambda (expr descriptor)
	(list 'aggregate expr (list 'distinct_reduce (car descriptor)) (cadr descriptor))))
(define sql_avg_expr (lambda (expr sum_descriptor count_descriptor)
	(list (quote sql_avg_divide)
		(list (quote aggregate) expr (car sum_descriptor) (cadr sum_descriptor))
		(list (quote aggregate)
			(sql_nonnull_count_expr expr)
			(car count_descriptor)
			(cadr count_descriptor)))))
(sql_aggregates "SUM" (list (quote sql_sum_reduce) nil false))
(sql_aggregates "MIN" '(min nil false))
(sql_aggregates "MAX" '(max nil false))
/* COUNT is special: compiler replaces arg with 1 (TODO: COUNT(DISTINCT col)) */
(sql_aggregates "COUNT" '(+ 0 false))
/* GROUP_CONCAT is order-sensitive: ORDER BY in OVER matters (running concatenation) */
(sql_aggregates "GROUP_CONCAT" (list (lambda (a b) (if (nil? a) b (concat a "," b))) nil true))
/* SQL NULL must survive parsing as an explicit expression node. Using raw nil
would collapse it with parser-level "no value" and optional-clause defaults. */
(sql_builtins "SQL_NULL" (lambda () nil))
(define sql_null_literal (lambda ()
	(list (sql_builtins "SQL_NULL"))))

/* Keep simple VALUES cells as data. Compiling one session lookup per cell
makes the JIT allocator state grow with the complete bulk statement. */
(define sql_bind_insert_values (lambda (session rows)
	(map rows (lambda (row)
		(map row (lambda (cell)
			(if (car cell) (session (cadr cell)) (cadr cell))))))))

(define sql_insert_value_template (lambda (value)
	(match value
		'('session name) (if (string? name) (list true name) nil)
		'('sql_type_expr expression _type _collation) (sql_insert_value_template expression)
		_ (if (and (list? value) (equal? value (sql_null_literal)))
			(list false nil)
			(if (or (number? value) (string? value) (nil? value)
				(equal?? value true) (equal?? value false))
				(list false value) nil)))))

(define sql_insert_values_expr (lambda (datasets)
	(begin
		(define template (map datasets (lambda (row) (map row sql_insert_value_template))))
		(if (reduce template (lambda (valid row)
			(and valid (reduce row (lambda (valid cell) (and valid (not (nil? cell)))) true))) true)
			(list (quote sql_bind_insert_values) (quote session) (list (quote quote) template))
			(cons list (map datasets (lambda (dataset) (cons list (sql_type_lower_annotations '() dataset)))))))))

/* Internal literal-array placeholder emitted by the query-cache lexer. It
is distinct from IN (?), whose parameter remains a single scalar SQL value. */
(define sql_in_array_parameter (lambda (counter)
	(begin
		(define n (counter "n"))
		(counter "n" (+ n 1))
		(list (quote session) (concat "v" (+ n 1))))))

/* JSON_ARRAYAGG keeps its growing state as a list of completed values. The
finalizer emits one contiguous BSON array after the aggregate has seen every
row, avoiding a copy of the complete prefix for each input value. */
(define json_arrayagg_expr (lambda (value skip_null)
	(list (quote aggregate)
		(if skip_null
			(list (quote if) (list (quote nil?) value) nil
				(list (quote list) value))
			(list (quote list) value))
		(list (quote lambda) (list (quote a) (quote b))
			(list (quote if) (list (quote nil?) (quote a)) (quote b)
				(list (quote if) (list (quote nil?) (quote b)) (quote a)
					(list (quote merge) (quote a) (quote b)))))
		nil
		(quote json_arrayagg_finalize))))

/* An ordered GROUP_CONCAT keeps the rows of its group as (keys text) pairs.
NULL values are skipped like in the unordered form; the finalizer sorts by
the ORDER BY keys and joins the texts with the separator. */
(define sql_group_concat_ordered_expr (lambda (value order separator distinct)
	(list (quote aggregate)
		(list (quote if) (list (quote nil?) value) nil
			(list (quote list) (list (quote list)
				(cons (quote list) (map order car))
				(list (quote concat) value))))
		(list (quote lambda) (list (quote a) (quote b))
			(list (quote if) (list (quote nil?) (quote a)) (quote b)
				(list (quote if) (list (quote nil?) (quote b)) (quote a)
					(list (quote merge) (quote a) (quote b)))))
		nil
		(list (quote lambda) (list (quote rows))
			(list (quote sql_group_concat_ordered) (quote rows) separator
				(cons (quote list) (map order cadr)) distinct)))))

(define sql_identifier_unquoted (parser (not
	(regex "[a-zA-Z_][a-zA-Z0-9_]*")
	/* One lexical choice lets the parser dispatch by the first byte instead of
	entering a separate exclusion checkpoint for every reserved word. */
	(or
		(atom "NOT" true)
		(atom "IN" true)
		(atom "BETWEEN" true)
		(atom "AS" true)
		(atom "ON" true)
		(atom "WHERE" true)
		(atom "GROUP" true)
		(atom "HAVING" true)
		(atom "BY" true)
		(atom "VALUES" true)
		(atom "FROM" true)
		(atom "LEFT" true)
		(atom "RIGHT" true)
		(atom "INNER" true)
		(atom "OUTER" true)
		(atom "CROSS" true)
		(atom "JOIN" true)
		(atom "SELECT" true)
		(atom "FORCE" true)
		(atom "IGNORE" true)
		(atom "USE" true)
		(atom "UNION" true)
		(atom "ALL" true)
		(atom "INSERT" true)
		(atom "SET" true)
		(atom "ORDER" true)
		(atom "LIMIT" true)
		(atom "DELIMITER" true)
		(atom "TRIM" true)
		(atom "LTRIM" true)
		(atom "RTRIM" true)
		(atom "REGEXP" true)
		(atom "RLIKE" true)
		(atom "DIV" true)
))))
(define sql_identifier_quoted (parser '("`" (define id (regex "(?:[^`]|``)+" false false)) "`") (replace id "``" "`"))) /* with backtick */
(define sql_identifier (parser (define x (or sql_identifier_unquoted sql_identifier_quoted)) x))

/* MySQL 'username'@'host' syntax used in CREATE USER, DROP USER, GRANT, REVOKE.
Extracts only the username portion; the @host part is accepted but ignored. */
(define sql_user_ident (parser (or
	(parser '((define u sql_string) "@" sql_string) u)
	(parser '((define u sql_string) "@" sql_identifier) u)
	sql_string
	sql_identifier
)))

/* Account creation is emitted as part of the same statement as GRANT. */
(define sql_grant_account_plan (lambda (username identified)
	(if identified
		'('insert '('table "system" false "user" false (quote tx)) '('list "username" "password" "admin")
			'('list '('list username '('password (car identified)) false))
			'('list "$update")
			'('lambda '('$update) '('$update '('list "password" '('password (car identified))))))
		true)))

(define sql_column (parser (or
	(parser '((define tbl sql_identifier_unquoted) "." (define col sql_identifier_unquoted)) '((quote get_column) tbl true col true))
	(parser '((define tbl sql_identifier_unquoted) "." (define col sql_identifier_quoted)) '((quote get_column) tbl true col true))
	(parser '((define tbl sql_identifier_quoted) "." (define col sql_identifier_unquoted)) '((quote get_column) tbl false col true))
	(parser '((define tbl sql_identifier_quoted) "." (define col sql_identifier_quoted)) '((quote get_column) tbl false col true))
	(parser (define col sql_identifier_quoted) '((quote get_column) nil true col true))
	(parser (define col sql_identifier_unquoted) '((quote get_column) nil true col true))
)))

/* Recovery admission uses the SQL grammar, including SQL comments.
The native transaction owner decides whether parsed COMMIT or ROLLBACK may
recover its parked decision; arbitrary statements receive no such capability. */
(define sql_recovery_statement? (parser (define recovery (or
	(parser '((or (atom "ROLLBACK" true) (atom "COMMIT" true)) (? (atom "WORK" true)) (? ";") (regex "$")) true)
	(parser (regex "(?s:.*)") false))) recovery "^(?:/\\*.*?\\*/|--[^\r\n]*[\r\n]|--[^\r\n]*$|[\r\n\t ]+)+"))

(define sql_int (parser (define x (regex "-?[0-9]+")) (simplify x)))
(define sql_number (parser (define x (regex "-?(?:[0-9]+\.?[0-9]*|\.[0-9]+)(?:e-?[0-9]+)?" true)) (simplify x)))
(define sql_interval_unit (parser '((define unit sql_identifier_unquoted) (? "(" (regex "[0-9]+") ")")) unit))

/* strip one SQL string escape: doubled delimiter -> single, the MySQL backslash
escapes MySQL decodes, everything else (\x) keeps its literal second byte */
(define sql_string_unescape (lambda (m)
	(match m
		"''" "'"
		"\"\"" "\""
		"\\n" "\n"
		"\\r" "\r"
		"\\0" "\0"
		"\\Z" (hex2bin "1a")
		"\\b" (hex2bin "08")
		"\\t" (hex2bin "09")
		(substr m 1))))

(define sql_string (parser (or
	(parser '((atom "'" false) (define x (regex "(\\\\.|''|[^\\'])*" false false)) (atom "'" false false)) (regexp_replace x "''|\\\\[\\\\'\"nr0Zbt]" sql_string_unescape))
	(parser '((atom "\"" false) (define x (regex "(\\\\.|\"\"|[^\\\"])*" false false)) (atom "\"" false false)) (regexp_replace x "\"\"|\\\\[\\\\'\"nr0Zbt]" sql_string_unescape))
)))
(define sql_hex_literal (parser
	(define x (regex "0[xX](?:[0-9A-Fa-f]{2})*"))
	'('hex2bin (substr x 2))))

/* All dialects need this rule when their parser templates compile at import. */
/* Persist only a generator name, never a sampled UUID or request closure. */
(define sql_uuid_default (parser (or
	(parser '("(" (define name sql_uuid_default) ")") name)
	(parser '((atom "UUID_TO_BIN" true) "(" (define name sql_uuid_default)
		(define swap (or (parser '("," (define flag (or (atom "0") (atom "1")))) flag)
			(parser empty "0"))) ")") (concat "UUID_TO_BIN(" name "()," swap ")"))
	(parser '((define name (or (atom "UUID" true) (atom "UUID_V4" true)
		(atom "UUID_V7" true) (atom "UUIDV4" true) (atom "UUIDV7" true)
		(atom "GEN_RANDOM_UUID" true) (atom "UUID_GENERATE_V4" true)
		(atom "NEWID" true))) "(" ")") (toUpper name))
)))

/* Direct users of parse_sql may evaluate a compiled formula without a network
frontend. The protocol execution path shadows this no-op with its metadata
consumer, just as it already shadows resultrow. */
(define resultfields (lambda (_fields) true))

/* SQL modulo expression: NULL-safe, division-by-zero-safe, truncates quotient toward zero */
(define sql_mod_expr (lambda (a b)
	'((quote if)
		'((quote or) '((quote nil?) a) '((quote nil?) b) '((quote equal??) b 0))
		nil
		'((quote -) a '((quote *) b '((quote if) '((quote <) '((quote /) a b) 0) '((quote ceil) '((quote /) a b)) '((quote floor) '((quote /) a b)))))
	)
))

/* SQL numeric literals are exact decimals. Fold literal addition and
subtraction before the AST loses that distinction to binary float runtime
arithmetic; leave expressions containing columns or functions untouched. */
(define sql_add_expr (lambda (a b) (if (and (number? a) (number? b))
	(sql_add_numeric_literals a b)
	'((quote +) a b))))
(define sql_sub_expr (lambda (a b) (if (and (number? a) (number? b))
	(sql_sub_numeric_literals a b)
	'((quote -) a b))))

(define sql_fold_additive_term (lambda (acc term)
	(match term
		'("add" value) (sql_add_expr acc value)
		'("sub" value) (sql_sub_expr acc value)
		'("date_add" value unit) '('date_add acc value unit)
		'("date_sub" value unit) '('date_sub acc value unit))))

(define sql_fold_multiplicative_term (lambda (acc term)
	(match term
		'("multiply" value) '((quote *) acc value)
		'("divide" value) '((quote div_null) acc value)
		'("intdiv" value) '((quote intdiv) acc value)
		'("modulo" value) (sql_mod_expr acc value))))

(define sql_comparison_expr (lambda (op a b)
	(match op
		"eq" '((quote equal??) a b)
		"ne" '((quote sql_not) '((quote equal??) a b))
		"le" '((quote <=) a b)
		"ge" '((quote >=) a b)
		"lt" '((quote <) a b)
		"gt" '((quote >) a b))))

/* lightweight literal parser for top-level contexts (before sql_expression is defined) */
(define sql_literal (parser (or
	(parser (atom "NULL" true) (sql_null_literal))
	(parser (atom "TRUE" true) true)
	(parser (atom "FALSE" true) false)
	sql_hex_literal
	sql_number
	sql_string
)))
(define sql_index_column (parser (or
	(parser '((define col sql_identifier) "(" (define len sql_int) ")") col)
	(parser (define col sql_identifier) col)
)))

/* SET accepts unquoted names such as character_set_client=utf8mb4. Compile
frontend expression contracts before publishing executable assignment code. */
(define sql_set_value (lambda (value)
	(sql_type_lower_annotations '() (match value
		'('get_column nil _ name _) name
		_ value))))

/* Index names come from declarations. Adaptive storage indexes have no
SQL name. Resolve an exact name before considering an unambiguous prefix. */
(define mysql_bind_index_hints (lambda (relation hints planning_session tx)
	(if (empty_list? hints) relation (begin
		(define database (cadr relation))
		(define name (nth relation 2))
		(if (string? name) true (error "Index hints require a base table"))
		(sql_guard_schema_definition database tx planning_session)
		(define target (table database false name false tx))
		(if (nil? target) (error "Unknown table: " name) true)
		(define indexes (merge_unique (list
			(map ((show target "constraints" tx) "Unique") (lambda (entry) (entry "Id")))
			(map (show target "logical_indexes" tx) (lambda (entry) (entry "Id"))))))
		(map (merge (map hints cadr)) (lambda (key)
			(if (or (not (nil? (find indexes (lambda (id) (equal?? key id)) nil)))
				(equal? 1 (count (filter indexes (lambda (id)
					(and (>= (strlen id) (strlen key)) (equal?? key (substr id 0 (strlen key)))))))))
				true (error "Unknown or ambiguous index: " key))))
		(if (and (find hints (lambda (h) (equal?? (car h) "USE")) nil)
			(find hints (lambda (h) (equal?? (car h) "FORCE")) nil))
			(error "Incorrect usage of USE INDEX and FORCE INDEX") relation)))))

(define mysql_create_index (lambda (target name columns tx)
	(if (create_index target name columns false tx) true (error "index already exists: " name))))

/* Inline declarations bind against the columns being created, before
the table is visible. IF NOT EXISTS must leave an existing table alone. */
(define mysql_create_indexed_table (lambda (database name definitions options ifnotexists tx) (begin
	(define indexes (filter definitions (lambda (d) (and (not (empty_list? d)) (equal? (car d) "index")))))
	(define columns (filter definitions (lambda (d) (or (empty_list? d) (not (equal? (car d) "index"))))))
	(define declarations (merge (map columns (lambda (d) (match d
		(cons "column" tail) (list (list "Field" (car tail)))
		_ '())))))
	(define bound (map indexes (lambda (index)
		(list (cadr index) (sql_storage_column_names declarations (nth index 2) true)))))
	(if (sql_create_table database name columns options ifnotexists tx) (begin
		(define target (table database false name false tx))
		(map bound (lambda (entry) (mysql_create_index target (car entry) (cadr entry) tx)))
		true) false))))

(define mysql_drop_index (lambda (target name tx)
	(if (find (show target "logical_indexes" tx) (lambda (entry) (equal?? (entry "Id") name)) nil)
		(drop_index target name tx)
		(sql_constraint_drop_result (dropkey target name tx) name false))))

/* MySQL PRIMARY KEY declarations imply NOT NULL, including an explicit NULL
spelling. Normalize only newly parsed MySQL declarations; native schemas and
other dialect owners retain their own contracts.
https://dev.mysql.com/doc/refman/8.4/en/create-table.html */
(define mysql_primary_column_attributes (lambda (attributes primary)
	(if primary
		(merge (list (filter_assoc attributes (lambda (key _value) (not (equal? key "null"))))
			(list "null" false))) attributes)))
(define mysql_primary_columns (lambda (definitions) (begin
	/* Work on parser data before DDL executes. The actual PRIMARY KEY node
	has no ordinary UNIQUE options, even if a UNIQUE name is PRIMARY. */
	(define primary_columns (merge (map definitions (lambda (definition) (match definition
		'((symbol list) "unique" "PRIMARY" (cons (symbol list) columns)) columns
		_ '())))))
	(map definitions (lambda (definition) (match definition
		'((symbol list) "column" name typ dimensions (cons (symbol list) attributes))
		(list (quote list) "column" name typ dimensions
			(cons (quote list) (mysql_primary_column_attributes attributes
				(or (attributes "primary")
					(not (nil? (find primary_columns (lambda (key) (equal?? key name)) nil)))))))
		_ definition))))))

/* Omitted FOREIGN KEY symbols need real declaration names, never the textual
representation of SQL/parser NULL. Reserve explicit symbols before numbering
so later declarations cannot collide with an earlier generated name. Native
publication still owns schema-wide duplicate admission.
https://dev.mysql.com/doc/refman/8.4/en/create-table-foreign-keys.html */
(define mysql_foreign_columns (lambda (table_name definitions)
	(if (nil? (find definitions (lambda (definition) (match definition
		((symbol list) "foreign" name _columns _parent _references _update _delete) (nil? name)
		_ false)) nil))
		/* Without an omitted symbol, preserve the declarations without allocating
		a numbering directory or copying the complete list. */
		definitions
		(begin
			(define prefix (concat table_name "_ibfk_"))
			(define reserved (newsession))
			(map definitions (lambda (definition) (match definition
				((symbol list) "foreign" name _columns _parent _references _update _delete)
				(if (string? name) (match name
					(regex "(?is)^(.*)_ibfk_([1-9][0-9]*)$" _ table number)
					(if (equal?? table table_name) (reserved number true) nil)
					_ nil) nil)
				_ nil)))
			(define available (lambda (number)
				(if (reserved (concat number)) (available (+ number 1)) number)))
			(define result (reduce definitions (lambda (state definition) (match definition
				((symbol list) "foreign" name columns parent references update_mode delete_mode)
				(if (nil? name) (begin
					(define number (available (car state)))
					(list (+ number 1) (cons
						(list 'list "foreign" (concat prefix number) columns parent references update_mode delete_mode)
						(cadr state))))
					(list (car state) (cons definition (cadr state))))
				_ (list (car state) (cons definition (cadr state))))) (list 1 '())))
			(reverse (cadr result))))))

/* Trigger validation and invocation share the same parsed body. Construct
their row transforms only after the grammar has selected CREATE TRIGGER. */
/* Result rows alternate output titles and values. INSERT consumes the
values by ordinal because a SELECT may project the same title twice. */
(define mysql_insert_row_values (lambda (item width)
	(map (produceN width) (lambda (i) (list (quote nth) item (+ (* i 2) 1))))))

(define mysql_trigger_plan (lambda (schema policy planning_session tx name timing tbl body) (begin
	/* The native callback remains OLD/NEW/session/tx. Guarded source variants
	compile the two row operands as explicit execution inputs, never session data. */
	(define trigger_runtime_inputs (if (nil? planning_session) false (planning_session "__compile_trigger_source")))
	(define trigger_row_input (lambda (row)
		(if trigger_runtime_inputs
			(list (quote nth) (quote __sql_runtime_inputs) (if (equal? row (quote OLD)) 0 1)) row)))
	(define trigger_column_name (lambda (col)
		(if (not trigger_runtime_inputs) col (begin
			(define columns ((planning_session "__sql_trigger_context") "columns"))
			(define declaration (coalesceNil
				(find columns (lambda (item) (equal? (item "Field") col)) nil)
				(find columns (lambda (item) (equal?? (item "Field") col)) nil)))
			(if declaration (coalesceNil (declaration "StorageField") (declaration "Field")) col)))))
	(define trigger_row_reference (lambda (row col)
		(list (quote get_assoc) (trigger_row_input row) (trigger_column_name col))))

	/* helper function for triggers: transform get_column to dict access */
	/* (get_column "NEW" _ col _) -> (get_assoc NEW col) */
	/* (get_column "OLD" _ col _) -> (get_assoc OLD col) */
	/* (get_column nil _ col _) -> (get_assoc NEW col) for unqualified columns in trigger context */
	/* ('session var) stays a normal session-function call in trigger scope */
	(define transform_trigger_expr (lambda (expr) (match expr
		'('get_column "NEW" _ col _) (trigger_row_reference (quote NEW) col)
		'('get_column "OLD" _ col _) (trigger_row_reference (quote OLD) col)
		'('get_column nil _ col _) (trigger_row_reference (quote NEW) col)
		'('session var) (list (symbol "session") var)
		'('session var value) (list (symbol "session") var (transform_trigger_expr value))

		(cons head tail) (if (or (equal?? head "inner_select") (equal?? head (quote inner_select)))
			/* scalar subselect in trigger: compile via build_queryplan_term.
			Wrap result in a promise pattern to extract the scalar value. */
			(match tail (cons subquery '()) (begin
				/* Transform NEW/OLD refs in the subselect before passing to query planner.
				Use a shallow transform that does NOT recurse into nested inner_selects. */
				(define transform_new_old_shallow (lambda (e) (match e
					'('get_column "NEW" _ col _) (trigger_row_reference (quote NEW) col)
					'('get_column "OLD" _ col _) (trigger_row_reference (quote OLD) col)
					(cons h t) (cons (transform_new_old_shallow h) (map t transform_new_old_shallow))
					e)))
				(define transformed_subquery (match subquery '(s tables fields condition group having order limit offset)
					(list s tables
						(map_assoc fields (lambda (k v) (transform_new_old_shallow v)))
						(transform_new_old_shallow condition)
						group having order limit offset)
					(transform_new_old_shallow subquery)))
				(define _hash (fnv_hash (concat transformed_subquery)))
				(define _psym (symbol (concat "__trig_scalar_promise_" _hash)))
				(define _rrsym (symbol (concat "__trig_scalar_rr_" _hash)))
				(list (symbol "!begin")
					(list (symbol "set") _psym (list (symbol "newpromise")))
					(list (symbol "set") _rrsym
						(list (symbol "lambda") (list (symbol "row"))
							(list _psym "once" (list (symbol "nth") (symbol "row") 1) "scalar subselect returned more than one row")))
					(list (symbol "set") (symbol "resultrow") _rrsym)
					(build_queryplan_term (sql_expand_views transformed_subquery policy planning_session tx) planning_session tx)
					(list _psym "value")))
				expr)
			(if (or (equal?? head "inner_select_in") (equal?? head (quote inner_select_in))
				(equal?? head "inner_select_exists") (equal?? head (quote inner_select_exists)))
				/* IN/EXISTS subselects: compile via build_queryplan_term */
				expr /* TODO: implement IN/EXISTS in trigger context */
				(cons (transform_trigger_expr head) (map tail transform_trigger_expr))))
		expr
	)))

	/* helper function to build nested set_assoc calls at compile time */
	/* (build_trigger_sets NEW ((col1 expr1) (col2 expr2))) -> (set_assoc (set_assoc NEW "col1" expr1) "col2" expr2) */
	(define build_trigger_sets (lambda (acc assignments)
		(match assignments
			'() acc
			(cons assignment rest) (match assignment '(col expr)
				(build_trigger_sets (list (symbol "set_assoc") acc (trigger_column_name col) (transform_trigger_expr expr)) rest)))))

	/* compile_trigger_body: compile parsed trigger body to executable lambda */
	/* Input: schema (database name for INSERT/UPDATE/DELETE statements) */
	/*        timing (string like "before_insert", "after_insert", etc.) */
	/*        body from sql_trigger_body */
	/*   - (!begin stmt1 stmt2 ...) for BEGIN...END blocks */
	/*   - (list (col1 expr1) (col2 expr2) ...) for SET statements */
	/* Output: (lambda (OLD NEW session tx) ...) that can be applied by ExecuteTriggers */
	/* Uses set_assoc approach: (set changed_rows (set_assoc changed_rows key value)) */
	(define compile_trigger_body (lambda (schema timing body) (begin
		/* The callback outlives CREATE TRIGGER's cached plan. Its DML guards
		belong inside the callback, rather than the creator's guard dispatcher. */
		(define trigger_planning (if trigger_runtime_inputs planning_session (newsession)))
		/* Bind INSERT destinations against the selected target, independently
		of the subject table supplying OLD and NEW. CREATE retains its deferred
		target resolution until the callback has an execution context. */
		(define trigger_insert_columns (lambda (target names)
			(cons (symbol "list") (if trigger_runtime_inputs
				(sql_storage_column_names (sql_write_column_declarations schema target trigger_planning tx) names true)
				names))))
		(define params (list (symbol "OLD") (symbol "NEW") (symbol "session") (symbol "tx")))
		(define is_after (or (equal? timing "after_insert") (equal? timing "after_update") (equal? timing "after_delete")))
		(define changed_rows_sym (symbol "changed_rows"))

		/* Helper to compile SET assignments into (set changed_rows ...) statements */
		/* Returns a list of set statements for each assignment */
		(define compile_set_assignments (lambda (assignments)
			(map assignments (lambda (a) (match a '(col expr)
				(list (symbol "set") changed_rows_sym
					(list (symbol "set_assoc") changed_rows_sym (trigger_column_name col) (transform_trigger_expr expr))))))))

		/* Helper to compile a single statement */
		/* For BEFORE triggers with SET: returns (set changed_rows ...) statements */
		/* For other statements: returns the statement as-is */
		(define compile_stmt (lambda (stmt)
			(if (not (list? stmt)) nil
				(match (car stmt)
					/* SET NEW.col = expr - stmt is (!set a1 a2 ...) where ai are (col expr) pairs */
					'!set
					(if is_after
						(error "SET NEW is not allowed in AFTER triggers")
						(compile_set_assignments (cdr stmt)))

					/* IF condition THEN stmts [ELSE stmts] END IF - stmt is (!if condition then_stmts else_stmts) */
					'!if
					(begin
						(define condition (car (cdr stmt)))
						(define then_stmts (car (cdr (cdr stmt))))
						(define else_stmts (car (cdr (cdr (cdr stmt)))))
						/* Compile statements inside IF - flatten nested lists from SET */
						(define compiled_then (merge (map then_stmts compile_stmt)))
						(define valid_then (filter compiled_then (lambda (s) (not (nil? s)))))
						/* Use !begin (no new scope) so set writes to outer changed_rows */
						(define then_body (if (> (count valid_then) 1)
							(cons '!begin valid_then)
							(if (> (count valid_then) 0) (car valid_then) nil)))
						/* Compile ELSE branch if present */
						(define else_body (if (nil? else_stmts) nil
							(begin
								(define compiled_else (merge (map else_stmts compile_stmt)))
								(define valid_else (filter compiled_else (lambda (s) (not (nil? s)))))
								(if (> (count valid_else) 1)
									(cons '!begin valid_else)
									(if (> (count valid_else) 0) (car valid_else) nil)))))
						/* Return as single-element list to be flattened by caller */
						(list (list (symbol "if") (transform_trigger_expr condition) then_body else_body)))

					/* INSERT INTO table - stmt is (!insert tbl cols vals ignore) */
					'!insert
					(begin
						(define tbl (car (cdr stmt)))
						(define cols (car (cdr (cdr stmt))))
						(define vals (car (cdr (cdr (cdr stmt)))))
						(define ignore (car (cdr (cdr (cdr (cdr stmt))))))
						(list (physical_insert_producer (list (symbol "insert") (list (symbol "table") schema false tbl false (quote tx))
							(trigger_insert_columns tbl cols)
							(cons (symbol "list") (map vals (lambda (row) (cons (symbol "list") (map row transform_trigger_expr)))))
							(list (symbol "list")) (if ignore (list (symbol "lambda") '() 0) nil) false nil (symbol "tx")))))

					/* INSERT INTO tbl (cols) <full SELECT> - stmt is (!insert_select tbl cols inner_select ignore) */
					/* Reuses sql_select + build_queryplan_term (same as top-level INSERT...SELECT) */
					'!insert_select
					(begin
						(define tbl (car (cdr stmt)))
						(define cols (car (cdr (cdr stmt))))
						(define inner (car (cdr (cdr (cdr stmt)))))
						(define ignore (car (cdr (cdr (cdr (cdr stmt))))))
						/* Transform: replace NEW/OLD column refs with get_assoc for trigger context */
						(define transform_new_old (lambda (expr) (match expr
							((symbol get_column) "NEW" _ col _) (trigger_row_reference (quote NEW) col)
							((quote get_column) "NEW" _ col _) (trigger_row_reference (quote NEW) col)
							((symbol get_column) "OLD" _ col _) (trigger_row_reference (quote OLD) col)
							((quote get_column) "OLD" _ col _) (trigger_row_reference (quote OLD) col)
							(cons h t) (cons (transform_new_old h) (map t transform_new_old))
							expr)))
						(define inner_t (transform_new_old inner))
						/* UNION output names are defined by its first branch. Extract
						them recursively instead of mistaking a UNION for a SELECT
						without FROM and synthesizing one empty row. */
						(define trigger_select_fields (lambda (query) (match query
							((symbol query-block) _ _ fields _ _ _ _ _ _ _ _ _) fields
							'(_ _ fields _ _ _ _ _ _) fields
							((symbol union-block) _ (cons first _) _ _ _ _) (trigger_select_fields first)
							((symbol union_all) (cons first _) _ _ _) (trigger_select_fields first)
							((symbol union_distinct) (cons first _) _ _ _) (trigger_select_fields first)
							_ (error "trigger INSERT SELECT has no output fields"))))
						(define select_fields (trigger_select_fields inner_t))
						(define select_width (intdiv (count select_fields) 2))
						/* Use the relational plan for every SELECT shape, including
						SELECT literals without FROM. It alone owns whether zero, one,
						or many rows are emitted. */
						(define target (list 'table schema false tbl false 'tx))
						/* The complete SELECT owns one nested INSERT statement,
						including an empty source or several emitted rows. */
						(list (physical_mutation_producer (list target) (list "insert" '())
							(list (list 'lambda (list 'resultrow)
								(build_mutation_source_plan (sql_expand_views inner_t policy planning_session tx) trigger_planning tx))
								(list 'lambda (list 'item)
									(list 'insert target (trigger_insert_columns tbl cols)
										(list 'list (cons 'list (mysql_insert_row_values 'item select_width)))
										(list 'list) (if ignore (list 'lambda '() 0) nil)
										false nil 'tx))))))

					/* UPDATE table SET ... WHERE ... - stmt is (!update tbl assignments where) */
					'!update
					(begin
						(define tbl (car (cdr stmt)))
						(define assignments (merge (car (cdr (cdr stmt)))))
						(define where_raw (car (cdr (cdr (cdr stmt)))))
						/* Transform NEW/OLD -> get_assoc */
						(define fix_expr (lambda (expr) (match expr
							'('get_column "NEW" _ col _) (trigger_row_reference (quote NEW) col)
							'('get_column "OLD" _ col _) (trigger_row_reference (quote OLD) col)
							(cons h t) (cons (fix_expr h) (map t fix_expr))
							expr)))
						(define t_cond (if (nil? where_raw) true (fix_expr where_raw)))
						(define t_cols (map_assoc assignments (lambda (col expr) (fix_expr expr))))
						(list (build_dml_plan tbl nil
							(make_query_block schema (list (list tbl schema tbl false nil nil)) t_cols t_cond
								nil nil nil nil nil nil nil nil) trigger_planning tx)))

					/* DELETE FROM table WHERE ... - stmt is (!delete tbl where) */
					'!delete
					(begin
						(define tbl (car (cdr stmt)))
						(define where_raw (car (cdr (cdr stmt))))
						(define fix_expr (lambda (expr) (match expr
							'('get_column "NEW" _ col _) (trigger_row_reference (quote NEW) col)
							'('get_column "OLD" _ col _) (trigger_row_reference (quote OLD) col)
							(cons h t) (cons (fix_expr h) (map t fix_expr))
							expr)))
						(define t_cond (if (nil? where_raw) true (fix_expr where_raw)))
						(list (build_dml_plan tbl nil
							(make_query_block schema (list (list tbl schema tbl false nil nil)) nil t_cond
								nil nil nil nil nil nil nil nil) trigger_planning tx)))

					/* DELETE FROM target USING target, other [AS alias] WHERE condition */
					/* stmt is (!delete_using target tabledefs where) */
					'!delete_using
					(begin
						(define target (car (cdr stmt)))
						(define raw_defs (car (cdr (cdr stmt))))
						(define where_raw (car (cdr (cdr (cdr stmt)))))
						(define transform_dml (lambda (expr) (match expr
							'('get_column "NEW" _ col _) (trigger_row_reference (quote NEW) col)
							'('get_column "OLD" _ col _) (trigger_row_reference (quote OLD) col)
							(cons head tail) (cons (transform_dml head) (map tail transform_dml))
							expr
						)))
						(define all_defs (transform_dml raw_defs))
						(define target_def (reduce all_defs (lambda (acc tdef) (match tdef
							'(id _ tbl _ _ _declarations) (if (or (equal?? target id) (equal?? target tbl)) tdef acc)
							acc)) nil))
						(define target_alias (match target_def '(id _ _ _ _ _declarations) id))
						(define target_tbl (match target_def '(_ _ tbl _ _ _declarations) tbl))
						(define t_where (if (nil? where_raw) true (transform_dml where_raw)))
						(list (build_dml_plan target_tbl target_alias
							(make_query_block schema all_defs nil t_where
								nil nil nil nil nil nil nil nil) trigger_planning tx)))

					/* UPDATE tbl1, tbl2 [AS alias], ... SET tbl1.col = expr WHERE condition; */
					/* stmt is (!update_multi tbls assignments where) */
					'!update_multi
					(begin
						(define raw_defs (car (cdr stmt)))
						(define assignments_raw (merge (car (cdr (cdr stmt)))))
						(define where_raw (car (cdr (cdr (cdr stmt)))))
						(define transform_dml (lambda (expr) (match expr
							'('get_column "NEW" _ col _) (trigger_row_reference (quote NEW) col)
							'('get_column "OLD" _ col _) (trigger_row_reference (quote OLD) col)
							(cons head tail) (cons (transform_dml head) (map tail transform_dml))
							expr
						)))
						(define all_defs (transform_dml raw_defs))
						(define target_def (car all_defs))
						(define target_alias (match target_def '(id _ _ _ _ _declarations) id))
						(define target_tbl (match target_def '(_ _ tbl _ _ _declarations) tbl))
						(define t_where (if (nil? where_raw) true (transform_dml where_raw)))
						(define t_cols (map_assoc assignments_raw (lambda (col expr) (transform_dml expr))))
						(list (build_dml_plan target_tbl target_alias
							(make_query_block schema all_defs t_cols t_where
								nil nil nil nil nil nil nil nil) trigger_planning tx)))

					/* No-op statement (e.g. SET @var) - return empty list */
					'!nop
					'()

					/* Unknown statement type */
					_ nil))))

		(match body
			/* BEGIN...END block - compile all statements */
			(cons '!begin stmts) (begin
				/* Compile all statements - each may return a list of statements */
				(define compiled_stmts (merge (map stmts compile_stmt)))
				/* Filter out nil statements */
				(define valid_stmts (filter compiled_stmts (lambda (s) (not (nil? s)))))
				/* For BEFORE triggers: init changed_rows from NEW, return it at end */
				/* For AFTER triggers: just execute statements */
				(if is_after
					(if (> (count valid_stmts) 0)
						(list (symbol "lambda") params (cons (symbol "begin") valid_stmts))
						(list (symbol "lambda") params nil))
					/* BEFORE trigger: wrap with changed_rows handling */
					/* Use outer begin for define, inner !begin (no new scope) for statements */
					/* Wrap in begin: define changed_rows, execute stmts, return changed_rows */
					(list (symbol "lambda") params
						(list (symbol "begin")
							(list (symbol "define") changed_rows_sym (trigger_row_input (quote NEW)))
							(cons '!begin (map valid_stmts (lambda (stmt) (begin
								/* Later statements read the row after preceding SET NEW
								assignments, including assignments inside IF branches. */
								(define current_new (lambda (expr) (match expr
									'('get_assoc 'NEW col) (list (quote get_assoc) changed_rows_sym col)
									((symbol get_assoc) ((symbol nth) (symbol __sql_runtime_inputs) 1) col)
									(list (quote get_assoc) changed_rows_sym col)
									/* A scan reducer can be an immediately applied lambda.
									Visit its operator too, keeping literal data and binders intact. */
									((symbol quote) _datum) expr
									((symbol lambda) parameters body)
									(list 'lambda parameters (current_new body))
									(cons head tail) (cons (current_new head) (map tail current_new))
									expr)))
								(current_new stmt)))))
							changed_rows_sym)))
			)
			/* SET assignments (legacy format) - body is AST (list (col1 expr1) ...), eval to get actual list */
			(cons (symbol list) assignments) (begin
				/* Validate: SET NEW is not allowed in AFTER triggers */
				(if is_after
					(error "SET NEW is not allowed in AFTER triggers - the row has already been written")
					(list (symbol "lambda") params (build_trigger_sets (trigger_row_input (quote NEW)) assignments)))
			)
			/* Unknown body type - return no-op */
			_ (list (symbol "lambda") params nil)
		)
	)))

	/* CREATE keeps cold validation. Physical code is not its durable
	callback; current source variants are selected when the trigger fires. */
	(define compiled (try (lambda () (compile_trigger_body schema timing (car (cdr body))))
		(lambda (err) (if (and (not trigger_runtime_inputs)
			(match err
				'("sql-binding-error" kind _message)
				(or (equal? kind "missing-relation") (equal? kind "missing-column"))
				"table does not exist" true
				_ false))
			nil (error err)))))
	(if trigger_runtime_inputs
		compiled
		(list (quote !begin) (list (quote createtrigger) (list (quote table) schema false tbl false) name timing (car body) "sql"
			(list (quote sql_trigger_source_compile) (car body)
				(list (quote list) "schema" schema "table" tbl "name" name "timing" timing "schema_only" false
					"columns" (list (quote sql_trigger_semantic_columns)
						(list (quote show) (list (quote table) schema false tbl false (quote tx)) "columns" (quote tx))))) true nil) 0))
)))

(define mysql_update_column_symbols (lambda (expr) (match expr
	'('get_column "VALUES" _ col _) (symbol (concat "NEW." col))
	'('get_column _ _ col _) (symbol col) /* TODO: case matching */
	(cons head tail) (cons head (map tail mysql_update_column_symbols))
	expr
)))

(define mysql_expression_columns (lambda (expr) (match expr
	'('get_column "VALUES" _ col _) '((concat "NEW." col))
	'('get_column _ _ col _) '(col)
	(cons head tail) (merge_unique (map tail mysql_expression_columns))
	'()
)))

/* Resolve one target declaration for the insert list and duplicate-key
assignments. The conflict callback always uses the same physical names. */
(define mysql_insert_target (lambda (database tbl columns ignoreexists updaterows policy planning_session tx) (begin
	(if policy (policy database tbl true) true)
	(define updates (if (nil? updaterows) nil
		(map_assoc (merge updaterows) (lambda (_col value)
			(sql_duplicate_update_value database tbl value nil tx planning_session)))))
	(define declarations (sql_write_column_declarations database tbl planning_session tx))
	(define assignments (sql_storage_assignments declarations updates true))
	(define updatecols (if (nil? updaterows) '()
		(cons "$update" (merge_unique (extract_assoc assignments (lambda (_k v) (mysql_expression_columns v)))))))
	(define coldesc (sql_storage_column_names declarations
		(coalesce columns (table_insertable_columns database tbl tx)) true))
	(define conflict (if (and ignoreexists (nil? updaterows))
		'((quote lambda) '() 0)
		(if ignoreexists '('lambda '() true) (if (nil? updaterows) nil
			'('lambda (map updatecols (lambda (c) (symbol c)))
				'('$update (cons 'list (map_assoc assignments (lambda (_k v) (mysql_update_column_symbols v))))))))))
	(list coldesc updatecols conflict))))

(define parse_sql (lambda (schema s policy planning_session tx) (begin
	(define parse_started_ns (nanotime))
	/* Match the ORIGINAL incoming source before syntax/comment rewriting. A
	stored view or a rewriting parser cannot consume the caller's slot profile. */
	(define literal_profile (if (nil? planning_session) nil
		(planning_session "__memcp_sql_literal_parameters")))
	(define literal_contracts (if (nil? literal_profile) nil
		(match literal_profile '(source contracts)
			(if (not (string? source)) (error "invalid SQL literal parameter profile")
				(equal? source s)
				(if (nil? contracts) nil
					(if (list? contracts) (map contracts (lambda (contract)
						(if (nil? contract) nil
							(match contract '(datatype collation)
								(if (and (or (string? datatype)
									(match datatype '(name dimensions) (and (string? name) (list? dimensions)) _ false))
									(or (nil? collation) (match collation '(name coercibility)
										(and (string? name) (number? coercibility)) _ false)))
									(sql_declaration_data contract)
									(error "invalid SQL literal parameter contract"))
								_ (error "invalid SQL literal parameter contract")))))
						(error "invalid SQL literal parameter profile"))) nil)
			_ (error "invalid SQL literal parameter profile"))))
	/* mysqldump wraps CREATE TRIGGER in a versioned executable comment. MariaDB
	splits CREATE, DEFINER, and TRIGGER across three comments; discard the
	account-specific DEFINER while reconstructing executable trigger DDL. SET
	comments carry session state such as FOREIGN_KEY_CHECKS during restores. Other
	versioned comments remain compatibility no-ops unless their SQL form is
	explicitly supported; trigger DDL must execute for a lossless restore. */
	(set s (if (and (>= (strlen s) 3) (equal? (substr s 0 3) "/*!"))
		(match s
			(regex "^/\\*![0-9]+[\\r\\n\\t ]+((?is:SET[\\r\\n\\t ]+.*))[\\r\\n\\t ]*\\*/$" _ body) body
			(regex "^/\\*![0-9]+[\\r\\n\\t ]+((?is:CREATE[\\r\\n\\t ]+TRIGGER.*))[\\r\\n\\t ]*\\*/$" _ body) body
			(regex "^/\\*![0-9]+[\\r\\n\\t ]+CREATE[\\r\\n\\t ]*\\*/[\\r\\n\\t ]*/\\*![0-9]+[\\r\\n\\t ]+DEFINER=(?is:.*?)[\\r\\n\\t ]*\\*/[\\r\\n\\t ]*/\\*![0-9]+[\\r\\n\\t ]+((?is:TRIGGER.*))[\\r\\n\\t ]*\\*/$" _ body) (concat "CREATE " body)
			s)
		s))
	/* MemCP has no MySQL tablespaces or undo logs. Match the two exact
	mysqldump projection prefixes before constructing the general SELECT
	parser; both INFORMATION_SCHEMA.FILES relations are proven empty. */
	(set s (if (or
		(and (>= (strlen s) 25) (equal? (toUpper (substr s 0 25)) "SELECT LOGFILE_GROUP_NAME"))
		(and (>= (strlen s) 31) (equal? (toUpper (substr s 0 31)) "SELECT DISTINCT TABLESPACE_NAME")))
		(match s
			(regex "^(?is:SELECT[\\r\\n\\t ]+LOGFILE_GROUP_NAME.*FROM[\\r\\n\\t ]+INFORMATION_SCHEMA\\.FILES.*FILE_TYPE[\\r\\n\\t ]*=[\\r\\n\\t ]*'UNDO LOG'.*)\\z" _) ""
			(regex "^(?is:SELECT[\\r\\n\\t ]+DISTINCT[\\r\\n\\t ]+TABLESPACE_NAME.*FROM[\\r\\n\\t ]+INFORMATION_SCHEMA\\.FILES.*FILE_TYPE[\\r\\n\\t ]*=[\\r\\n\\t ]*'DATAFILE'.*)\\z" _) ""
			s)
		s))

	/* counter for positional ? placeholders: each ? compiles to (session "vN") */
	(define placeholder_counter (newsession))
	(placeholder_counter "n" 0)
	(define literal_parameter_contract (lambda (index)
		(if (nil? literal_contracts) nil
			(if (< index (count literal_contracts)) (nth literal_contracts index)
				(error "SQL literal parameter count mismatch")))))
	(define literal_parameter_expr (lambda (index)
		(begin
			(define expression (list (quote session) (concat "v" (+ index 1))))
			(define contract (literal_parameter_contract index))
			(if (nil? contract) expression
				(list (quote sql_type_expr) expression (car contract) (cadr contract))))))

	/* derive the description of a column from its expression */
	/* For single column: use raw column name (most apps rely on this) */
	/* For complex expressions: use captured SQL text */
	/* captured_result is (raw_sql expr) from capture wrapper */
	(define extract_title_or_sql (lambda (captured_result)
		(match (car (cdr captured_result))
			'((symbol get_column) nil _ col _) col
			'((symbol get_column) tblvar _ col _) col /* x.y -> col */
			_ (begin
				(define raw_sql (car captured_result))
				/* hash overly long auto-generated column names to avoid
				exceeding MySQL protocol packet limits */
				(if (> (strlen raw_sql) 256)
					(concat (substr raw_sql 0 200) "..." (fnv_hash raw_sql))
					raw_sql))
		)
	))

	/* SHOW INDEX rows are associations produced by storage metadata rather than
	query-table columns. Compile an optional WHERE against that row without
	leaking the metadata representation into the general SELECT planner. */
	(define show_index_where_expr (lambda (expr)
		(match expr
			'('get_column _ _ col _) (list (quote get_assoc) (quote row) col)
			(cons head tail) (cons head (map tail show_index_where_expr))
			_ expr)))
	(define show_index_plan (lambda (target_schema target_table where)
		(list (quote map)
			(list (quote show) (list (quote coalesceNil)
				(list (quote table) target_schema false target_table false (quote tx))
				(list (quote error) (concat "table " target_schema "." target_table " does not exist"))) "indexes" (quote tx))
			(list (quote lambda) (list (quote row))
				(if (nil? where)
					(list (quote resultrow) (quote row))
					(list (quote if) (show_index_where_expr where)
						(list (quote resultrow) (quote row)) nil))))))

	/* Simple trigger statements (non-IF) */
	(define sql_trigger_simple_stmt (parser (or (parser (list (atom "DO" true) (atom "NULL" true) (? (atom ";" false))) (quote !nop)) (parser (list (atom "SET" true) (define assignments (+ (parser (list (atom "NEW" true) "." (define col sql_identifier) "=" (define expr sql_expression)) (list col expr)) ",")) (? (atom ";" false))) (cons (quote !set) assignments)) (parser (list (atom "SET" true) (+ (parser (list "@" sql_identifier "=" sql_expression) true) ",") (? (atom ";" false))) (quote !nop)) (parser (list (atom "INSERT" true) (define ignore (? (atom "IGNORE" true))) (atom "INTO" true) (define tbl sql_identifier) (atom "SET" true) (define assignments (+ (parser (list (define col sql_identifier) "=" (define expr sql_expression)) (list col expr)) ",")) (? (atom ";" false))) (list (quote !insert) tbl (map assignments (lambda (a) (match a (list col expr) col))) (list (map assignments (lambda (a) (match a (list col expr) expr)))) ignore)) (parser (list (atom "INSERT" true) (define ignore (? (atom "IGNORE" true))) (atom "INTO" true) (define tbl sql_identifier) "(" (define cols (+ sql_identifier ",")) ")" (atom "VALUES" true) (define values (+ (parser (list "(" (define v (+ sql_expression ",")) ")") v) ",")) (? (atom ";" false))) (list (quote !insert) tbl cols values ignore)) (parser (list (atom "INSERT" true) (define ignore (? (atom "IGNORE" true))) (atom "INTO" true) (define tbl sql_identifier) "(" (define cols (+ sql_identifier ",")) ")" (define inner sql_select) (? (atom ";" false))) (list (quote !insert_select) tbl cols inner ignore)) (parser (list (atom "UPDATE" true) (define tbldefs (+ tabledefs ",")) (atom "SET" true) (define assignments (+ (or (parser (list sql_identifier "." (define col sql_identifier) "=" (define expr sql_expression)) (list col expr)) (parser (list (define col sql_identifier) "=" (define expr sql_expression)) (list col expr))) ",")) (? (atom "WHERE" true) (define where sql_expression)) (? (atom ";" false))) (begin (define defs (merge tbldefs)) (if (> (count defs) 1) (list (quote !update_multi) defs assignments where) (list (quote !update) (match (car defs) (list alias _ _ _ _ declarations) alias) assignments where)))) (parser (list (atom "DELETE" true) (atom "FROM" true) (define target sql_identifier) (atom "USING" true) (define tbldefs (+ tabledefs ",")) (? (atom "WHERE" true) (define where sql_expression)) (? (atom ";" false))) (list (quote !delete_using) target (merge tbldefs) where)) (parser (list (atom "DELETE" true) (atom "FROM" true) (define tbl sql_identifier) (? (atom "WHERE" true) (define where sql_expression)) (? (atom ";" false))) (list (quote !delete) tbl where)))))

	/* Full trigger statement parser including IF...THEN...[ELSE...]END IF */
	/* IF body can contain nested IF statements recursively */
	(define sql_trigger_stmt (parser (or
		/* IF condition THEN stmts [ELSE stmts] END IF[;] */
		(parser '(
			(atom "IF" true)
			(define condition sql_expression)
			(atom "THEN" true)
			(define then_stmts (* sql_trigger_stmt))
			(? (atom "ELSE" true) (define else_stmts (* sql_trigger_stmt)))
			(atom "END" true) (atom "IF" true)
			(? (atom ";" false))
		) (list '!if condition then_stmts else_stmts))
		sql_trigger_simple_stmt
	)))

	/* Trigger body parser: handles BEGIN...END or single statement */
	/* Uses (capture ...) to get both raw SQL text and parsed result */
	/* Result is (raw_sql parsed_body) where parsed_body is the semantic representation */
	(define sql_trigger_body (parser (capture (or
		/* BEGIN...END block */
		(parser '(
			(atom "BEGIN" true)
			(define stmts (* sql_trigger_stmt))
			(atom "END" true)
		) (cons '!begin stmts))
		/* Single trigger statement without BEGIN/END (MySQL allows this for simple triggers) */
		/* semicolon is already optional in sql_trigger_simple_stmt */
		(parser (define stmt sql_trigger_simple_stmt) (list '!begin stmt))
		/* Legacy: single SET NEW.col = expr without BEGIN/END and without semicolon */
		(parser '(
			(atom "SET" true)
			(define assignments (+ (parser '(
				(atom "NEW" true) "." (define col sql_identifier) "=" (define expr sql_expression)
			) '(col expr)) ","))
		) (cons (quote list) assignments))
	))))

	(define sql_column_attributes (parser (define sub (* (or
		(parser '((atom "PRIMARY" true) (atom "KEY" true)) '("primary" true))
		(parser (atom "PRIMARY" true) '("primary" true))
		(parser '((atom "UNIQUE" true) (atom "KEY" true)) '("unique" true "nulls_not_distinct" false))
		(parser (atom "UNIQUE" true) '("unique" true "nulls_not_distinct" false))
		(parser (atom "AUTO_INCREMENT" true) '("auto_increment" true))
		(parser '((atom "NOT" true) (atom "NULL" true)) '("null" false))
		(parser (atom "NULL" true) '("null" true))
		(parser '((atom "DEFAULT" true) (define generator sql_uuid_default)) '("default_expression" generator))
		(parser '((atom "DEFAULT" true) (define default sql_literal)) '("default" default))
		(parser '((atom "DEFAULT" true) (atom "CURRENT_TIMESTAMP" true) (? "(" ")")) '("default_expression" "CURRENT_TIMESTAMP"))
		(parser '((atom "ON" true) (atom "UPDATE" true) (atom "CURRENT_TIMESTAMP" true) (? "(" ")")) '("update" "CURRENT_TIMESTAMP"))
		(parser '((atom "ON" true) (atom "UPDATE" true) (define default sql_literal)) '("update" default))
		(parser '((atom "COMMENT" true) (define comment sql_expression)) '("comment" comment))
		(parser '((atom "COLLATE" true) (define comment sql_identifier)) '("collate" comment))
		(parser (atom "UNSIGNED" true) '()) /* ignore */
		/* TODO: GENERATED ALWAYS AS expr */
	))) (merge sub)))

	(define sql_column_type (parser (or
		(parser '((atom "DOUBLE" true) (atom "PRECISION" true)) "DOUBLE")
		(parser '((atom "CHARACTER" true) (atom "VARYING" true)) "VARCHAR")
		sql_identifier
	)))

	(define sql_lock_table_mode (parser (or
		(parser '((atom "LOW_PRIORITY" true) (atom "WRITE" true)) true)
		(parser (atom "WRITE" true) true)
		(parser '((atom "READ" true) (? (atom "LOCAL" true))) nil)
	)))

	(define sql_expression (parser (or
		(parser '((atom "@" true) (define var sql_identifier_unquoted) (atom ":=" true) (define value sql_expression)) '((quote session) (toLower var) value))
		(parser '((define a sql_expression1) (atom "OR" true) (define b (+ sql_expression1 (atom "OR" true)))) (cons (quote or) (cons a b)))
		sql_expression1
	)))
	(define sql_expression1 (parser (or
		(parser '((define a sql_expression2) (atom "AND" true) (define b (+ sql_expression2 (atom "AND" true)))) (cons (quote and) (cons a b)))
		sql_expression2
	)))

	(define sql_in_values (parser (or
		(parser '("(" "?*" ")") (begin
			(if (nil? (literal_parameter_contract (placeholder_counter "n"))) true
				(error "SQL literal array cannot have a scalar contract"))
			(sql_in_array_parameter placeholder_counter)))
		(parser '("(" (define values (+ sql_expression ",")) ")") (cons list values)))))

	(define sql_expression2 (parser (or
		/* Prefix NOT binds less tightly than comparison predicates but more tightly
		than AND/OR. Parsing its operand at this level makes `NOT value LIKE ...`
		mean `NOT (value LIKE ...)`, as required by MySQL, while retaining the
		dedicated correlated-subquery marker for NOT EXISTS. */
		(parser '((atom "NOT" true) (atom "EXISTS" true) "(" (define sub sql_select) ")") (list (quote not) (list (quote inner_select_exists) sub)))
		(parser '((atom "NOT" true) (define expr sql_expression2)) '('sql_not expr))

		/* Parse the left operand once. Alternatives start at the operator,
		so a bare arithmetic expression needs no repeated prefix attempts.
		Keep the optional outside the choice so an absent suffix restores the
		position before whitespace consumed by operator lookahead. */
		(parser '((define a sql_expression3) (define suffix (? (or
			(parser '((define op (or
				(parser "==" "eq") (parser "=" "eq") (parser "<>" "ne") (parser "!=" "ne")
				(parser "<=" "le") (parser ">=" "ge") (parser "<" "lt") (parser ">" "gt")))
				(define b sql_expression2)) (list "compare" op b))
			(parser '((atom "MEMBER" true) (atom "OF" true) "(" (define array sql_expression) ")") (list "member" array))
			(parser '((define neg (? (atom "NOT" true))) (atom "IN" true) "(" (define sub sql_select) ")") (list "sub" neg sub))
			(parser '((atom "COLLATE" true) (define collation sql_identifier)
				(define op (or "==" "=" "<>" "!=")) (define b sql_expression2)) (list "collate" collation op b))
			(parser '((or '((atom "COLLATE" true) (define collation sql_identifier))
				(? (define neg (atom "NOT" true))))
				(atom "LIKE" true) (define b sql_expression2)
				(define escape (? (parser '((atom "ESCAPE" true) (define value sql_expression3)) (list value)))))
				(list "like" neg b (coalesceNil collation "utf8mb4_general_ci") (if escape (car escape) "\\")))
			(parser '((define neg (? (atom "NOT" true))) (or (atom "REGEXP" true) (atom "RLIKE" true))
				(define b sql_expression2)) (list "regexp" neg b))
			(parser '((define neg (? (atom "NOT" true))) (atom "IN" true) (define b sql_in_values)) (list "in" neg b))
			(parser '((define neg (? (atom "NOT" true))) (atom "BETWEEN" true) (define low sql_expression3)
				(atom "AND" true) (define high sql_expression3)) (list "between" neg low high))))))
			(match suffix
				'("compare" op b) (sql_comparison_expr op a b)
				'("member" array) (list 'json_member_of a array)
				'("sub" neg sub) (if neg (list 'not (list 'inner_select_in a sub)) (list 'inner_select_in a sub))
				'("collate" collation op b) (list 'sql_compile_expr
					(list 'sql_collation_comparison_compiler collation (or (equal? op "<>") (equal? op "!="))) a b)
				'("like" neg b collation escape) (begin
					(define expr (list 'strlike a b collation escape))
					(if neg (list 'sql_not expr) expr))
				'("regexp" neg b) (if neg (list 'sql_not (list 'regexp_test a b)) (list 'regexp_test a b))
				'("in" neg b) (if neg (list 'sql_not (list 'sql_in b a)) (list 'sql_in b a))
				'("between" neg low high) (begin
					(define expr (list 'and (list '>= a low) (list '<= a high)))
					(if neg (list 'sql_not expr) expr))
				_ a))
	)))

	(define sql_expression3 (parser '(
		(define a sql_expression4)
		(define terms (* (parser '(
			(define op (or
				(parser "+" "add")
				(parser "-" "sub")
			))
			(define operand (or
				(parser '((atom "INTERVAL" true) (define n sql_expression4) (define unit sql_interval_unit)) '("interval" n unit))
				(parser (define value sql_expression4) '("value" value))
			))
		) (match operand
				'("interval" value unit) (list (concat "date_" op) value unit)
				'("value" value) (list op value)
		)) empty true))
	) (reduce terms sql_fold_additive_term a)))

	(define sql_expression4 (parser '(
		(define a sql_expression5)
		(define terms (* (parser '(
			(define op (or
				(parser "*" "multiply")
				(parser "/" "divide")
				(parser (atom "DIV" true) "intdiv")
				(parser "%" "modulo")
			))
			(define value sql_expression5)
		) (list op value)) empty true))
	) (reduce terms sql_fold_multiplicative_term a)))

	(define sql_expression5 (parser (or
		/* unary minus: -(expr) */
		(parser '("-" (define expr sql_expression6)) '((quote -) 0 expr))
		/* MySQL JSON path operators. Test the longer token first. */
		(parser '((define expr sql_expression6) "->>" (define path sql_string)) '('json_unquote '('json_extract expr path)))
		(parser '((define expr sql_expression6) "->" (define path sql_string)) '('json_extract expr path))
		(parser '((define expr sql_expression6) (atom "IS" true) (atom "NULL" true)) '('nil? expr))
		(parser '((define expr sql_expression6) (atom "IS" true) (atom "NOT" true) (atom "NULL" true)) '('not '('nil? expr)))
		sql_expression6
	)))

	/* window function OVER() spec: parse PARTITION BY and ORDER BY clauses */
	(define sql_window_orderby_item (parser '(
		(define col sql_expression)
		(define dir (or
			(parser (atom "DESC" true) >)
			(parser (atom "ASC" true) <)
			(parser empty <)
		))
	) (list col dir)))
	(define sql_window_spec (parser '(
		(? (atom "PARTITION" true) (atom "BY" true) (define partition_by (+ sql_expression ",")))
		(? (atom "ORDER" true) (atom "BY" true) (define order_by (+ sql_window_orderby_item ",")))
	) (list (coalesce partition_by '()) (coalesce order_by '()))))

	(define sql_expression6 (parser (or
		/* MATCH is a scalar score, so it composes with arithmetic/comparisons. */
		(parser '((atom "MATCH" true) "(" (define cols (+ sql_expression ",")) ")"
			(atom "AGAINST" true) "(" (define needle sql_expression)
			(define mode (or
				(parser '((atom "IN" true) (atom "BOOLEAN" true) (atom "MODE" true)) "boolean")
				(parser '((? (atom "IN" true) (atom "NATURAL" true) (atom "LANGUAGE" true) (atom "MODE" true))) "natural"))) ")")
			(if (equal? mode "boolean")
				(if (equal? (count (mysql_expression_columns needle)) 0)
					(list (quote text_search_score) (cons (quote list) cols)
						(list sql_text_search_prepare needle))
					(error "AGAINST requires a row-independent search expression"))
				(begin
					(define terms (map cols (lambda (col) '('strlike col '('concat "%" needle "%") "utf8mb4_general_ci"))))
					(if (equal? (count terms) 1) (car terms) (cons (quote or) terms)))))

		/* Scalar subselect in expressions: (SELECT ...) */
		(parser '("(" (define sub sql_select) ")") '('inner_select sub))
		(parser '("(" (define a sql_expression) ")") a)

		/* EXISTS (SELECT ...) */
		(parser '((atom "EXISTS" true) "(" (define sub sql_select) ")") '('inner_select_exists sub))
		/* Searched CASE: CASE WHEN cond THEN result ... ELSE default END (must be before simple CASE so WHEN is consumed as keyword, not identifier) */
		(parser '((atom "CASE" true) (define conditions (+ (parser '((atom "WHEN" true) (define a sql_expression) (atom "THEN" true) (define b sql_expression)) '(a b)))) (? (atom "ELSE" true) (define elsebranch sql_expression)) (atom "END" true)) (merge '((quote if)) (merge conditions) '(elsebranch)))
		/* Simple CASE: CASE expr WHEN val THEN result ... ELSE default END */
		(parser '((atom "CASE" true) (define expr sql_expression) (define conditions (+ (parser '((atom "WHEN" true) (define a sql_expression) (atom "THEN" true) (define b sql_expression)) '(a b)))) (? (atom "ELSE" true) (define elsebranch sql_expression)) (atom "END" true)) (merge '((quote if)) (merge (extract_assoc (merge conditions) (lambda (a b) '('('equal?? expr a) b)))) '(elsebranch)))

		/* Recognize DISTINCT (expr) before a speculative window argument
		can treat DISTINCT as a function name. */
		(parser '((atom "COUNT" true) "(" (atom "DISTINCT" true) (define e sql_expression) ")") '('count_distinct e))
		(parser '((atom "SUM" true) "(" (atom "DISTINCT" true) (define s sql_expression) ")")
			(sql_distinct_aggregate_expr s (sql_aggregates "SUM")))
		(parser '((define name (or (parser (atom "MIN" true) "MIN") (parser (atom "MAX" true) "MAX")))
			"(" (atom "DISTINCT" true) (define s sql_expression) ")")
			(begin (define d (sql_aggregates name)) '('aggregate s (car d) (cadr d))))

		/* aggregate-as-window: KEYWORD(expr) OVER (...) → window_func node (must precede plain aggregate rules) */
		(parser '((atom "COUNT" true) "(" "*" ")" (atom "OVER" true) "(" (define _over sql_window_spec) ")") '('window_func "COUNT" '() _over))
		(parser '((atom "COUNT" true) "(" (define e sql_expression) ")" (atom "OVER" true) "(" (define _over sql_window_spec) ")") '('window_func "COUNT" (list e) _over))
		(parser '((atom "SUM" true) "(" (define s sql_expression) ")" (atom "OVER" true) "(" (define _over sql_window_spec) ")") '('window_func "SUM" (list s) _over))
		(parser '((atom "AVG" true) "(" (define s sql_expression) ")" (atom "OVER" true) "(" (define _over sql_window_spec) ")") '('window_func "AVG" (list s) _over))
		(parser '((atom "MIN" true) "(" (define s sql_expression) ")" (atom "OVER" true) "(" (define _over sql_window_spec) ")") '('window_func "MIN" (list s) _over))
		(parser '((atom "MAX" true) "(" (define s sql_expression) ")" (atom "OVER" true) "(" (define _over sql_window_spec) ")") '('window_func "MAX" (list s) _over))
		/* plain aggregates: look up (reduce neutral) from registry */
		(parser '((atom "COUNT" true) "(" "*" ")") '((quote aggregate) 1 (quote +) 0))
		(parser '((atom "COUNT" true) "(" (define e sql_expression) ")") '('aggregate '((quote if) '((quote nil?) e) 0 1) (quote +) 0))
		(parser '((atom "SUM" true) "(" (? (atom "ALL" true)) (define s sql_expression) ")") (begin (define d (sql_aggregates "SUM")) '('aggregate s (car d) (cadr d))))
		(parser '((atom "AVG" true) "(" (define s sql_expression) ")")
			(sql_avg_expr s (sql_aggregates "SUM") (sql_aggregates "COUNT")))
		(parser '((atom "MIN" true) "(" (? (atom "ALL" true)) (define s sql_expression) ")") (begin (define d (sql_aggregates "MIN")) '('aggregate s (car d) (cadr d))))
		(parser '((atom "MAX" true) "(" (? (atom "ALL" true)) (define s sql_expression) ")") (begin (define d (sql_aggregates "MAX")) '('aggregate s (car d) (cadr d))))
		/* GROUP_CONCAT with OVER: window function (must precede plain rules) */
		(parser '((atom "GROUP_CONCAT" true) "(" (define s sql_expression) (atom "SEPARATOR" true) (define sep sql_expression) ")" (atom "OVER" true) "(" (define _over sql_window_spec) ")") '('window_func "GROUP_CONCAT" (list s sep) _over))
		(parser '((atom "GROUP_CONCAT" true) "(" (define s sql_expression) ")" (atom "OVER" true) "(" (define _over sql_window_spec) ")") '('window_func "GROUP_CONCAT" (list s ",") _over))
		/* GROUP_CONCAT([DISTINCT] expr ORDER BY ... [SEPARATOR sep]) collects
		(sort keys, value) pairs and concatenates them in order when finalized. */
		(parser '((atom "GROUP_CONCAT" true) "(" (define distinct (? (atom "DISTINCT" true))) (define s sql_expression)
			(atom "ORDER" true) (atom "BY" true) (define order (+ sql_window_orderby_item ","))
			(define sep (or (parser '((atom "SEPARATOR" true) (define sep sql_expression)) sep) (parser empty ","))) ")")
			(sql_group_concat_ordered_expr s order sep (not (nil? distinct))))
		/* plain GROUP_CONCAT */
		(parser '((atom "GROUP_CONCAT" true) "(" (atom "DISTINCT" true) (define s sql_expression) (atom "SEPARATOR" true) (define sep sql_expression) ")") '('group_concat_distinct s sep))
		(parser '((atom "GROUP_CONCAT" true) "(" (atom "DISTINCT" true) (define s sql_expression) ")") '('group_concat_distinct s ","))
		(parser '((atom "GROUP_CONCAT" true) "(" (define s sql_expression) (atom "SEPARATOR" true) (define sep sql_expression) ")") '('aggregate '('concat s) '('lambda '('a 'b) '('if '('nil? 'a) 'b '('concat 'a sep 'b))) nil))
		(parser '((atom "GROUP_CONCAT" true) "(" (define s sql_expression) ")") '('aggregate '('concat s) '('lambda '('a 'b) '('if '('nil? 'a) 'b '('concat 'a "," 'b))) nil))
		/* user-registered aggregates: FUNCNAME(expr) where FUNCNAME is in sql_aggregates */
		(parser '((define fn sql_identifier_unquoted) "(" (define arg sql_expression) ")" (atom "OVER" true) "(" (define _over sql_window_spec) ")")
			(if (sql_aggregates (toUpper fn))
				'('window_func (toUpper fn) (list arg) _over)
				'('window_func (toUpper fn) (list arg) _over)))

		(parser '((atom "DATABASE" true) "(" ")") schema)
		(parser '((atom "UNIX_TIMESTAMP" true) "(" ")") '('unix_timestamp))
		(parser '((atom "UNIX_TIMESTAMP" true) "(" (define p sql_expression) ")") '('unix_timestamp p))
		/* Runtime helpers no longer consult goroutine-local state. Inject the
		request session values while the SQL call is generated. */
		(parser '((atom "FROM_UNIXTIME" true) "(" (define p sql_expression) ")")
			'('from_unixtime p nil '('session_globalvar "time_zone")))
		(parser '((atom "FROM_UNIXTIME" true) "(" (define p sql_expression) "," (define format sql_expression) ")")
			'('from_unixtime p format '('session_globalvar "time_zone")))
		(parser '((atom "DATE_FORMAT" true) "(" (define p sql_expression) "," (define format sql_expression) ")")
			'('format_date p format '('session_globalvar "time_zone")))
		(parser '((atom "CURRENT_USER" true) "(" ")") '('sql_concat '('session "username") "@%"))
		(parser '((atom "USER" true) "(" ")") '('sql_concat '('session "username") "@%"))
		(parser '((atom "SESSION_USER" true) "(" ")") '('sql_concat '('session "username") "@%"))

		/* DATE literal: DATE 'yyyy-mm-dd' */
		(parser '((atom "DATE" true) (define s sql_string)) '('date_trunc_day '('parse_date s)))

		/* CURRENT_DATE / CURRENT_DATE() */
		(parser '((atom "CURRENT_DATE" true) "(" ")") '('current_date '('session_globalvar "time_zone")))
		(parser (atom "CURRENT_DATE" true) '('current_date '('session_globalvar "time_zone")))

		/* EXTRACT(field FROM expr) */
		(parser '((atom "EXTRACT" true) "(" (define field sql_identifier_unquoted) (atom "FROM" true) (define e sql_expression) ")") '('extract_date e field '('session_globalvar "time_zone")))

		/* TIMESTAMPDIFF(unit, dt1, dt2) — unit is a keyword, not a column */
		(parser '((atom "TIMESTAMPDIFF" true) "(" (define unit sql_identifier_unquoted) "," (define dt1 sql_expression) "," (define dt2 sql_expression) ")") '('timestampdiff unit dt1 dt2))

		/* DATE_ADD(expr, INTERVAL n UNIT) */
		(parser '((atom "DATE_ADD" true) "(" (define e sql_expression) "," (atom "INTERVAL" true) (define n sql_expression) (define unit sql_identifier_unquoted) ")") '('date_add e n unit))
		/* DATE_SUB(expr, INTERVAL n UNIT) */
		(parser '((atom "DATE_SUB" true) "(" (define e sql_expression) "," (atom "INTERVAL" true) (define n sql_expression) (define unit sql_identifier_unquoted) ")") '('date_sub e n unit))

		/* SUBSTRING(expr FROM start FOR len) - SQL standard syntax */
		(parser '((atom "SUBSTRING" true) "(" (define s sql_expression) (atom "FROM" true) (define start sql_expression) (atom "FOR" true) (define len sql_expression) ")") '((quote sql_substr) s start len))

		/* DATE(expr) - extract date part */
		(parser '((atom "DATE" true) "(" (define e sql_expression) ")") '('date_trunc_day e))
		(parser '((atom "CAST" true) "(" (define p sql_expression) (atom "AS" true) (atom "UNSIGNED" true) ")") (sql_cast_expr p "BIGINT" '()))
		(parser '((atom "CAST" true) "(" (define p sql_expression) (atom "AS" true) (atom "SIGNED" true) ")") (sql_cast_expr p "BIGINT" '()))
		(parser '((atom "CAST" true) "(" (define p sql_expression) (atom "AS" true) (atom "INTEGER" true) ")") (sql_cast_expr p "BIGINT" '()))
		(parser '((atom "CAST" true) "(" (define p sql_expression) (atom "AS" true) (atom "DECIMAL" true) "(" (define precision sql_int) "," (define scale sql_int) ")" ")") (sql_cast_expr p "DECIMAL" (list precision scale)))
		(parser '((atom "CAST" true) "(" (define p sql_expression) (atom "AS" true) (atom "DECIMAL" true) "(" (define precision sql_int) ")" ")") (sql_cast_expr p "DECIMAL" (list precision 0)))
		(parser '((atom "CAST" true) "(" (define p sql_expression) (atom "AS" true) (atom "DECIMAL" true) ")") (sql_cast_expr p "DECIMAL" '()))
		(parser '((atom "CAST" true) "(" (define p sql_expression) (atom "AS" true) (atom "VARCHAR" true) "(" sql_int ")" ")") (sql_cast_expr p "VARCHAR" '()))
		(parser '((atom "CAST" true) "(" (define p sql_expression) (atom "AS" true) (atom "VARCHAR" true) ")") (sql_cast_expr p "VARCHAR" '()))
		(parser '((atom "CAST" true) "(" (define p sql_expression) (atom "AS" true) (atom "CHAR" true) (atom "CHARACTER" true) (atom "SET" true) (atom "utf8" true) ")") (sql_cast_expr p "VARCHAR" '()))
		(parser '((atom "CONVERT" true) "(" (define p sql_expression) "," (atom "DECIMAL" true) "(" (define precision sql_int) "," (define scale sql_int) ")" ")") (sql_cast_expr p "DECIMAL" (list precision scale)))
		(parser '((atom "CONVERT" true) "(" (define p sql_expression) "," (atom "DECIMAL" true) "(" (define precision sql_int) ")" ")") (sql_cast_expr p "DECIMAL" (list precision 0)))
		(parser '((atom "CONVERT" true) "(" (define p sql_expression) "," (atom "DECIMAL" true) ")") (sql_cast_expr p "DECIMAL" '()))
		(parser '((atom "CONVERT" true) "(" (define p sql_expression) "," (atom "UNSIGNED" true) ")") (sql_cast_expr p "BIGINT" '()))
		(parser '((atom "CONVERT" true) "(" (define p sql_expression) "," (atom "SIGNED" true) ")") (sql_cast_expr p "BIGINT" '()))
		(parser '((atom "CONVERT" true) "(" (define p sql_expression) "," (atom "INTEGER" true) ")") (sql_cast_expr p "BIGINT" '()))
		(parser '((atom "CONCAT" true) "(" (define p (+ sql_expression ",")) ")") (cons 'sql_concat p))
		/* TRIM/LTRIM/RTRIM as explicit parser rules for reliable dispatch */
		(parser '((atom "TRIM" true) "(" (define e sql_expression) ")") '((quote sql_trim) e))
		(parser '((atom "LTRIM" true) "(" (define e sql_expression) ")") '((quote sql_ltrim) e))
		(parser '((atom "RTRIM" true) "(" (define e sql_expression) ")") '((quote sql_rtrim) e))

		(parser '((atom "COALESCE" true) "(" (define args (* sql_expression ",")) ")") (cons (quote coalesceNil) args))
		/* MySQL IFNULL(val, default) — alias for COALESCE with 2 args */
		(parser '((atom "IFNULL" true) "(" (define a sql_expression) "," (define b sql_expression) ")") '((quote coalesceNil) a b))
		/* SQL NULLIF(a, b) returns NULL when the values compare equal, otherwise a. */
		(parser '((atom "NULLIF" true) "(" (define a sql_expression) "," (define b sql_expression) ")") '((quote if) '((quote equal??) a b) nil a))
		(parser '((atom "MOD" true) "(" (define a sql_expression) "," (define b sql_expression) ")") (sql_mod_expr a b))
		/* MySQL LAST_INSERT_ID(): direct session lookup to support session scoping */
		(parser '((atom "LAST_INSERT_ID" true) "(" ")") '('session "last_insert_id"))
		(parser '((atom "FOUND_ROWS" true) "(" ")") '('session "found_rows"))
		/* Keep SQL VERSION() aligned with the MySQL handshake string. */
		(parser '((atom "VERSION" true) "(" ")") "5.7.44-MemCP")
		/* MySQL IF(condition, true_expr, false_expr) with short-circuit semantics */
		(parser '((atom "IF" true) "(" (define cond sql_expression) "," (define t sql_expression) "," (define f sql_expression) ")") '((quote if) cond t f))
		(parser '((atom "VALUES" true) "(" (define e sql_identifier_unquoted) ")") '('get_column "VALUES" true e true)) /* passthrough VALUES for now, the mysql_expression_columns and mysql_update_column_symbols will do their job for now */
		(parser '((atom "VALUES" true) "(" (define e sql_identifier_quoted) ")") '('get_column "VALUES" true e true)) /* passthrough VALUES for now, the mysql_expression_columns and mysql_update_column_symbols will do their job for now */
		(parser '((atom "pg_catalog" true) "." (atom "set_config" true) "(" sql_expression "," sql_expression "," sql_expression ")") nil) /* ignore */
		(parser '((atom "pg_catalog" true) "." (atom "setval" true) "(" "'" sql_identifier "." (define key sql_identifier) "'" "," (define val sql_expression) "," sql_expression ")") (match key (regex "(.*)_(.*?)_seq" _ tbl col) '('altercolumn '('table schema false tbl false (quote tx)) col "auto_increment" val (quote tx)) (error "unknown pg_catalog key: " key)))

		(parser (atom "NULL" true) (sql_null_literal))
		(parser (atom "TRUE" true) true)
		(parser (atom "FALSE" true) false)
		(parser (atom "ON" true) true)
		(parser (atom "OFF" true) false)
		(parser '((atom "@" true) (define var sql_identifier_unquoted)) '('session (toLower var)))
		/* MySQL system variables: @@var, @@GLOBAL.var, @@SESSION.var
		@@GLOBAL.var reads globalvars directly; @@SESSION.var / @@var check session first */
		(parser '((atom "@@" true) (atom "GLOBAL" true) (atom "." true) (define var sql_identifier_unquoted)) '('globalvars (toLower var)))
		(parser '((atom "@@" true) (? (atom "SESSION" true) (? (atom "." true))) (define var sql_identifier_unquoted)) '('session_globalvar (toLower var)))
		(parser '((atom "@@" true) (define var sql_identifier_unquoted)) '('session_globalvar (toLower var)))
		/* LEFT(str, n) -- special case because LEFT is a reserved keyword (LEFT JOIN) */
		(parser '((atom "LEFT" true) "(" (define s sql_expression) "," (define n sql_expression) ")") '((quote sql_substr) s 1 n))
		/* RIGHT(str, n) -- special case because RIGHT is a reserved keyword */
		(parser '((atom "RIGHT" true) "(" (define s sql_expression) "," (define n sql_expression) ")") '((quote if) '((quote nil?) s) nil '((quote sql_substr) s '((quote +) 1 '((quote -) '((quote strlen) s) n)) n)))
		/* JSON_VALUE has a SQL type clause inside its argument list. */
		(parser '((atom "JSON_VALUE" true) "(" (define doc sql_expression) "," (define path sql_expression) (atom "RETURNING" true) (define typ sql_identifier) (? "(" sql_int (? "," sql_int) ")") ")") '('json_value doc path typ))
		(parser '((atom "JSON_ARRAYAGG" true) "(" (define value sql_expression) ")")
			(json_arrayagg_expr value false))
		/* JSON_OBJECTAGG has two input expressions. */
		(parser '((atom "JSON_OBJECTAGG" true) "(" (define key sql_expression) "," (define value sql_expression) ")") '('aggregate '('json_objectagg_entry key value) 'json_objectagg_reduce nil))
		/* window functions: parse OVER(...) clause and emit AST node */
		(parser '((define fn sql_identifier_unquoted) "(" (define args (* sql_expression ",")) ")" (atom "OVER" true) "(" (define _over sql_window_spec) ")") '('window_func (toUpper fn) args _over))
		/* fallback: user-registered aggregates or builtins */
		(parser '((define fn sql_identifier_unquoted) "(" (define args (* sql_expression ",")) ")")
			(begin (define d (sql_aggregates (toUpper fn)))
				(if (not (nil? d))
					'('aggregate (car args) (car d) (cadr d))
					(cons (coalesce (sql_builtins (toUpper fn)) (error "unknown function " fn)) args))))
		/* positional ? placeholder: compiles to (session "vN"), 1-indexed to match MySQL bind var naming */
		(parser "?" (begin
			(define n (placeholder_counter "n"))
			(placeholder_counter "n" (+ n 1))
			(literal_parameter_expr n)))
		sql_hex_literal
		sql_number
		sql_string
		sql_column
	)))

	/* SQL-standard derived-table column alias lists rename visible output
	columns from left to right. Keep this transform at the parser boundary so
	the planner receives the same neutral query shape for every frontend. */
	(define sql_rename_derived_fields (lambda (fields aliases) (match aliases
		(cons alias remaining_aliases) (match fields
			(cons _title (cons expr remaining_fields))
			(cons alias (cons expr (sql_rename_derived_fields remaining_fields remaining_aliases)))
			_ (error "derived table has more column aliases than columns"))
		_ fields
	)))
	(define sql_apply_derived_column_aliases (lambda (query aliases) (match query
		((symbol query-block) schema2 tables fields condition group having order limit offset hidden stages facts)
		(list (quote query-block) schema2 tables
			(sql_rename_derived_fields fields aliases)
			condition group having order limit offset hidden stages facts)
		((symbol union-block) mode branches order limit offset facts)
		(list (quote union-block) mode
			(map branches (lambda (branch) (sql_apply_derived_column_aliases branch aliases)))
			order limit offset facts)
		_ (error "derived table column aliases require a SELECT query")
	)))

	(define tabledefs (parser (or
		/* MySQL's DUAL is a one-row pseudo table. Omitting FROM has the same
		logical shape and also keeps DUAL out of the physical source catalog. */
		(parser (atom "DUAL" true) '())
		/* TODO: left [outer] join, right [outer] join recursive buildup */
		(parser '((define l tabledefs) (define x (or
			(parser '((atom "LEFT" true) (? (atom "OUTER" true)) (atom "JOIN" true) (define r tabledef) (atom "ON" true) (define e sql_expression)) (match r '(id schema tbl _ nil declarations) '('(id schema tbl true e declarations))))
			(parser '((? (atom "INNER" true)) (atom "JOIN" true) (define r tabledef) (atom "ON" true) (define e sql_expression)) (match r '(id schema tbl _ nil declarations) '('(id schema tbl false e declarations))))
			(parser '((? (atom "CROSS" true)) (atom "JOIN" true) (define r tabledefs)) r)
		))) (merge l x))
		/* Normalize RIGHT JOIN to the existing LEFT JOIN execution contract:
		the preserved row stream must come first, and the nullable side is marked
		as outer on the right. */
		(parser '((define l tabledef) (atom "RIGHT" true) (? (atom "OUTER" true)) (atom "JOIN" true) (define r tabledefs) (atom "ON" true) (define e sql_expression))
			(match l '(id schema tbl _ nil declarations)
				(merge r '('(id schema tbl true e declarations)))))
		(parser (define t tabledef) '(t))
	)))
	/* Index hints name physical indexes; MemCP chooses automatic indexes. */
	(define sql_index_hint (parser '(
		(define mode (or (atom "FORCE" true) (atom "IGNORE" true) (atom "USE" true)))
		(or (atom "INDEX" true) (atom "KEY" true))
		(? (atom "FOR" true) (or (atom "JOIN" true)
			'((atom "ORDER" true) (atom "BY" true)) '((atom "GROUP" true) (atom "BY" true))))
		"(" (define names (* sql_identifier ",")) ")")
		(if (and (empty_list? names) (not (equal?? mode "USE")))
			(error "Missing index name for " mode) (list mode names))))
	(define tabledef (parser '((define relation (or
		(parser '((atom "JSON_TABLE" true) "(" (define doc sql_expression) "," (define row_path sql_expression)
			(atom "COLUMNS" true) "(" (define definitions (+ (parser (or
				(parser '((define name sql_identifier) (atom "FOR" true) (atom "ORDINALITY" true)) (list name "ordinality" nil))
				(parser '((define name sql_identifier) (define typ sql_column_type) (atom "PATH" true) (define path sql_expression)) (list name "path" path typ)))) ",")) ")" ")"
			(atom "AS" true) (define id sql_identifier))
			(begin
				(define columns (map definitions (lambda (definition) (car definition))))
				(list id schema (list (quote table-function) "json_table"
					(list doc row_path (list (quote quote) definitions)) columns) false nil nil)))
		(parser '((atom "(" true) (define query sql_select) (atom ")" true) (atom "AS" true) (define id sql_identifier) "(" (define aliases (+ sql_identifier ",")) ")")
			(list id schema (sql_apply_derived_column_aliases query aliases) false nil nil)) /* inner select with relation and column aliases */
		(parser '((atom "(" true) (define query sql_select) (atom ")" true) (define id sql_identifier) "(" (define aliases (+ sql_identifier ",")) ")")
			(list id schema (sql_apply_derived_column_aliases query aliases) false nil nil)) /* AS is optional */
		(parser '((atom "(" true) (define query sql_select) (atom ")" true) (atom "AS" true) (define id sql_identifier)) '(id schema query false nil nil)) /* inner select as from */
		(parser '((atom "(" true) (define query sql_select) (atom ")" true) (define id sql_identifier)) '(id schema query false nil nil)) /* inner select as from */
		/* TODO: case insensititive table search */
		(parser '((define schema sql_identifier) (atom "." true) (define tbl sql_identifier) (atom "AS" true) (define id sql_identifier)) (begin (if policy (policy schema tbl false) true) '(id schema tbl false nil nil)))
		(parser '((define schema sql_identifier) (atom "." true) (define tbl sql_identifier) (define id sql_identifier)) (begin (if policy (policy schema tbl false) true) '(id schema tbl false nil nil)))
		(parser '((define schema sql_identifier) (atom "." true) (define tbl sql_identifier)) (begin (if policy (policy schema tbl false) true) '(tbl schema tbl false nil nil)))
		(parser '((define tbl sql_identifier) (atom "AS" true) (define id sql_identifier)) (begin (if policy (policy schema tbl false) true) '(id schema tbl false nil nil)))
		(parser '((define tbl sql_identifier) (define id sql_identifier)) (begin (if policy (policy schema tbl false) true) '(id schema tbl false nil nil)))
		(parser '((define tbl sql_identifier)) (begin (if policy (policy schema tbl false) true) '(tbl schema tbl false nil nil)))
	)) (define hints (* sql_index_hint))) (mysql_bind_index_hints relation hints planning_session tx)))

	/* bring those variables into a defined state */
	(define from nil)
	(define condition nil)
	(define group nil)
	(define having nil)
	(define order nil)
	(define limit nil)
	(define offset nil)
	(define sql_select_order (lambda (query) (match query
		((symbol query-block) schema tables fields condition group having order limit offset hidden stages facts) order
		'(schema tables fields condition group having order limit offset) order
		_ nil
	)))
	(define sql_select_limit (lambda (query) (match query
		((symbol query-block) schema tables fields condition group having order limit offset hidden stages facts) limit
		'(schema tables fields condition group having order limit offset) limit
		_ nil
	)))
	(define sql_select_offset (lambda (query) (match query
		((symbol query-block) schema tables fields condition group having order limit offset hidden stages facts) offset
		'(schema tables fields condition group having order limit offset) offset
		_ nil
	)))
	(define sql_select_clear_stage (lambda (query) (match query
		((symbol query-block) schema tables fields condition group having order limit offset hidden stages facts)
		(list (quote query-block) schema tables fields condition group having nil nil nil '() '()
			/* Clearing a window preserves deduplication and explicit join order. */
			(merge (list
				(filter facts (lambda (entry) (equal? (car entry) 'required_source_order)))
				(if (qassoc_get facts 'distinct_after_group false)
					(list (list 'distinct_after_group true)) '())
				(if (qassoc_get facts 'distinct_projection_group false)
					(list (list 'distinct_projection_group true)) '()))))
		'(schema tables fields condition group having order limit offset) (list schema tables fields condition group having nil nil nil)
		_ query
	)))
	(define sql_select_calc_found_rows? (lambda (query) (match query
		((symbol query-block) _schema _tables _fields _condition _group _having _order _limit _offset _hidden _stages facts)
		(qassoc_get facts (quote sql_calc_found_rows) false)
		_ false
	)))
	/* FOUND_ROWS counts the rows in the semantic SELECT result before its
	ORDER/LIMIT stage. Wrapping that relation keeps DISTINCT, GROUP BY, HAVING,
	and projection semantics intact while exposing a genuine scalar aggregate to
	the optimizer instead of counting materialized rows in resultrow. */
	(define sql_select_found_rows_count_query (lambda (query) (begin
		(define schema2 (qb_schema query))
		(if (and (empty_list? (qb_sources query))
			(and (empty_list? (qb_group query))
				(and (nil? (qb_having query)) (not (query_block_has_aggregates? query)))))
			(make_query_block schema2 '()
				(list "found_rows" (list (quote if) (coalesceNil (qb_where query) true) 1 0))
				true nil nil nil nil nil '() '() '())
			(make_query_block schema2
				(list (list "__found_rows_source" schema2 (sql_select_clear_stage query) false nil nil))
				(list "found_rows" (list (quote aggregate) 1 (quote +) 0))
				true nil nil nil nil nil '() '() '())))))
	(define sql_build_select_plan (lambda (query planning_session) (begin
		(define expanded_query (sql_expand_views query policy planning_session tx))
		(build_queryplan_term_using_result expanded_query planning_session tx nil
			(physical_result_consumer nil (lambda (actual_plan context) (begin
				(define execution_plan (if (and (sql_select_calc_found_rows? query)
					(not (equal? (car actual_plan) (quote found_rows_result))))
					(begin
						/* The count is part of this consumer, not a separately admitted
						query. Its ordinary builder inherits the same cohort context. */
						(define count_plan (build_queryplan_term_using_result
							(sql_select_found_rows_count_query expanded_query) planning_session tx nil
							(physical_result_consumer context nil)))
						(list (quote !begin)
							(list (quote session) "found_rows" 0)
							(list
								(list (quote lambda) (list (quote resultrow)) count_plan)
								(list (quote lambda) (list (quote item))
									(list (quote session) "found_rows"
										(list (quote get_assoc) (quote item) "found_rows"))))
							actual_plan))
					actual_plan))
				(list (quote !begin)
					(list (quote resultfields) (list (quote quote) (queryplan_result_titles expanded_query)))
					execution_plan))))))))
	(define sql_union_all_parts (lambda (query)
		(match query
			((symbol union-block) (symbol all) branches order limit offset facts) (list branches order limit offset)
			((symbol union_all) branches order limit offset) (list branches order limit offset)
			_ nil)))
	(define sql_union_distinct_parts (lambda (query)
		(match query
			((symbol union-block) (symbol distinct) branches order limit offset facts) (list branches order limit offset)
			((symbol union_distinct) branches order limit offset) (list branches order limit offset)
			_ nil)))
	(define sql_union_all_query (lambda (left right) (begin
		(define right_parts (sql_union_all_parts right))
		(if (nil? right_parts)
			(list (quote union-block)
				(quote all)
				(list left (sql_select_clear_stage right))
				(sql_select_order right)
				(sql_select_limit right)
				(sql_select_offset right)
				'())
			(match right_parts '(branches order limit offset)
				(list (quote union-block) (quote all) (cons left branches) order limit offset '())))
	)))
	(define sql_union_distinct_query (lambda (left right) (begin
		(define right_parts (sql_union_distinct_parts right))
		(if (nil? right_parts)
			(list (quote union-block)
				(quote distinct)
				(list left (sql_select_clear_stage right))
				(sql_select_order right)
				(sql_select_limit right)
				(sql_select_offset right)
				'())
			(match right_parts '(branches order limit offset)
				(list (quote union-block) (quote distinct) (cons left branches) order limit offset '())))
	)))
	(define sql_inner_select_kind (lambda (sym) (begin
		(if (equal?? sym "inner_select")
			(quote inner_select)
			(if (equal?? sym "inner_select_in")
				(quote inner_select_in)
				(if (equal?? sym "inner_select_exists")
					(quote inner_select_exists)
					(match sym
						(symbol inner_select) (quote inner_select)
						'inner_select (quote inner_select)
						'(quote inner_select) (quote inner_select)
						(symbol inner_select_in) (quote inner_select_in)
						'inner_select_in (quote inner_select_in)
						'(quote inner_select_in) (quote inner_select_in)
						(symbol inner_select_exists) (quote inner_select_exists)
						'inner_select_exists (quote inner_select_exists)
						'(quote inner_select_exists) (quote inner_select_exists)
						_ nil)
				)
			)
		)
	)))
	(define sql_expr_contains_inner_select (lambda (expr) (match expr
		(cons sym args) (or
			(not (nil? (sql_inner_select_kind sym)))
			(reduce args (lambda (a b) (or a (sql_expr_contains_inner_select b))) false))
		_ false
	)))
	(define sql_dataset_contains_inner_select (lambda (dataset)
		(reduce dataset (lambda (a b) (or a (sql_expr_contains_inner_select b))) false)
	))
	(define sql_values_row_query (lambda (schema2 coldesc dataset)
		(list schema2 '()
			(merge (map (produceN (count coldesc)) (lambda (i) (list (nth coldesc i) (nth dataset i)))))
			true nil nil nil nil nil)
	))
	(define sql_values_to_select_query (lambda (schema2 coldesc datasets)
		(match datasets
			(cons only '()) (sql_values_row_query schema2 coldesc only)
			(cons first rest) (reduce rest (lambda (acc row)
				(sql_union_all_query acc (sql_values_row_query schema2 coldesc row)))
				(sql_values_row_query schema2 coldesc first))
			_ (error "INSERT VALUES requires at least one row")
		)
	))
	(define sql_insert_select_plan (lambda (schema2 tbl coldesc inner updatecols collision_expr) (begin
		(define insert_expr '('insert '('table schema2 false tbl false (quote tx)) (cons list coldesc) (cons list '((cons list (mysql_insert_row_values (quote item) (count coldesc))))) (cons list updatecols)
			collision_expr
			nil '('lambda '('id) '('session "last_insert_id" 'id)) (quote tx)))
		(define plan (build_mutation_source_plan (sql_expand_views inner policy planning_session tx) planning_session tx))
		(physical_mutation_producer (list (list (quote table) schema2 false tbl false (quote tx))) (list "insert" '())
			(physical_insert_select_count plan insert_expr))
	)))

	/* Datasets are bounded SQL syntax, not materialized query results. Validate
	all rows before any cell executes; scalar-query cells use the existing logical
	VALUES/SELECT pipeline, while ordinary rows retain the literal fast template. */
	(define sql_insert_dataset_plan (lambda (schema2 tbl coldesc datasets updatecols collision_expr)
		(begin
			(if (reduce datasets (lambda (valid row)
				(and valid (equal? (count row) (count coldesc)))) true)
				true (error "INSERT column count does not match value count"))
			(if (reduce datasets (lambda (found row) (or found (sql_dataset_contains_inner_select row))) false)
				(begin
					(define inner (sql_values_to_select_query schema2 coldesc datasets))
					(sql_insert_select_plan schema2 tbl coldesc inner updatecols collision_expr))
				(physical_insert_producer '('insert '('table schema2 false tbl false (quote tx)) (cons list coldesc) (sql_insert_values_expr datasets) (cons list updatecols)
					collision_expr
					false '('lambda '('id) '('session "last_insert_id" 'id)) (quote tx)))))))
	(define sql_select_core (parser '(
		(atom "SELECT" true)
		(define calc_found_rows (? (atom "SQL_CALC_FOUND_ROWS" true)))
		(define distinct (? (atom "DISTINCT" true)))
		(define straight (? (regex "STRAIGHT_JOIN\\b" true)))
		(define cols (+ (or
			(parser "*" '("*" '((quote get_column) nil false "*" false)))
			(parser '((define tbl sql_identifier_quoted) "." "*") '("*" '((quote get_column) tbl false "*" false)))
			(parser '((define tbl sql_identifier_unquoted) "." "*") '("*" '((quote get_column) tbl false "*" false)))
			(parser '((define e sql_expression) (atom "AS" true) (define title sql_identifier)) '(title e))
			(parser '((define e sql_expression) (atom "AS" true) (define title sql_string)) '(title e))
			/* MySQL permits a bare select-list alias without AS. */
			(parser '((define e sql_expression) (define title sql_identifier)) '(title e))
			/* capture sql_expression to get raw SQL text for column naming */
			(parser (define captured (capture sql_expression)) '((extract_title_or_sql captured) (car (cdr captured))))
		) ","))
		(?
			(atom "FROM" true)
			(define from (+ tabledefs ","))
		)
		(define condition (or (parser '(
			(atom "WHERE" true)
			(define condition2 sql_expression)
		) condition2) (empty true)))
		/* GROUP BY + HAVING */
		(?
			(atom "GROUP" true)
			(atom "BY" true)
			(define group (+
				sql_expression
				(atom "," true)
			))
		)
		(?
			(atom "HAVING" true)
			(define having sql_expression)
		)
		/* ORDER BY + LIMIT */
		(?
			(atom "ORDER" true)
			(atom "BY" true)
			(define order (+
				(parser '(
					(define col sql_expression)
					(? (atom "COLLATE" true) (define coll sql_identifier))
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
				'((define offset sql_expression) (atom "," true) (define limit sql_expression))
				'((define limit sql_expression) (atom "OFFSET" true) (define offset sql_expression))
				'((define limit sql_expression))
			)
		)
		/* Locking reads are accepted for MySQL compatibility. MemCP's
		transaction layer owns visibility and write serialization. */
		(? (atom "FOR" true) (atom "UPDATE" true))
	) (begin
			(define projected_exprs (extract_assoc (merge cols) (lambda (_title expr) expr)))
			(define sources (if (nil? from) '() (merge from)))
			/* GROUP BY already makes the result unique when every grouping key is
			projected. Preserve that explicit group instead of replacing it with the
			DISTINCT projection (which may contain aggregate expressions). */
			(define distinct_preserved_by_group (and distinct
				(or
					(and (empty_list? group)
						(reduce projected_exprs (lambda (found expr)
							(or found (expr_has_local_aggregates? expr))) false))
					(and (not (nil? group))
						(and (not (empty_list? group))
							(reduce group (lambda (preserved expr)
								(and preserved (contains? projected_exprs expr))) true))))))
			(define grouped_distinct (and distinct (not distinct_preserved_by_group)
				(or (not (empty_list? group))
					(reduce projected_exprs (lambda (found expr) (or found (expr_has_local_aggregates? expr))) false))))
			/* Only this parser-owned GROUP stands for the whole DISTINCT output.
			The common binder must expand its keys together with visible stars. */
			(define distinct_projection_group (and distinct (not distinct_preserved_by_group)
				(empty_list? group) (not grouped_distinct)))
			(define block (list (quote query-block) schema sources (merge cols) condition
				(if distinct_projection_group projected_exprs group)
				having order limit offset '() '()
				(merge (list
					/* Relaxed grouping is relevant only to an aggregating block.
					Source eligibility belongs to the logical phase after views expand. */
					(if (or (not (empty_list? group))
						(reduce projected_exprs (lambda (found expr)
							(or found (expr_has_local_aggregates? expr))) false))
						(list (list (quote group_projection_mode) (quote representative)))
						'())
					(if calc_found_rows (list (list (quote sql_calc_found_rows) true)) '())
					(if distinct (list (list (quote select_distinct) true)) '())
					(if distinct_projection_group (list (list 'distinct_projection_group true)) '())
					(if grouped_distinct
						(list (list (quote distinct_after_group) true)) '())))))
			(if straight
				(if (query_supports_source_order? block tx)
					(query_block_with_reorder_facts block (list (list 'required_source_order (source_aliases sources))))
					(error "unsupported STRAIGHT_JOIN source order"))
				block))))
	/* A parenthesized left operand owns its ORDER BY and LIMIT. Keep its
	complete query or union block when composing the enclosing set. */
	(define sql_union_left (parser (or sql_select_core
		(parser '("(" (define branch sql_select) ")") branch))))
	(define sql_select (parser (or
		(parser '(
			(define left sql_union_left)
			(atom "UNION" true)
			(atom "ALL" true)
			(define right sql_select)
		) (sql_union_all_query left right))
		(parser '(
			(define left sql_union_left)
			(atom "UNION" true)
			(define right sql_select)
		) (sql_union_distinct_query left right))
		sql_select_core
	)))

	(define sql_update (parser '(
		(atom "UPDATE" true)
		(define tbldefs (+ tabledefs ","))
		(atom "SET" true)
		(define cols (+ (or
			(parser '(sql_identifier "." (define title sql_identifier) "=" (define e sql_expression)) '(title e))
			(parser '((define title sql_identifier) "=" (define e sql_expression)) '(title e))
		) ","))
		(? '(
			(atom "WHERE" true)
			(define condition sql_expression)
		))
		/* ORDER BY + LIMIT for partial updates */
		(?
			(atom "ORDER" true)
			(atom "BY" true)
			(define order (+
				(parser '(
					(define col sql_expression)
					(? (atom "COLLATE" true) (define coll sql_identifier))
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
				'((define offset sql_expression) (atom "," true) (define limit sql_expression))
				'((define limit sql_expression) (atom "OFFSET" true) (define offset sql_expression))
				'((define limit sql_expression))
			)
		)
	) (begin
			(define all_defs (merge tbldefs))
			(define first_def (car all_defs))
			(define tbl (match first_def '(_ _ t _ _ _declarations) t))
			(define tblalias (match first_def '(id _ _ _ _ _declarations) id))
			/* policy: write access check */
			(if policy (policy (source_schema first_def) tbl true) true)
			/* Route ALL UPDATE (single + multi-table) through the query planner.
			The planner handles column resolution, inner_selects, joins. */
			(define assignments (sql_canonical_assignments
				(sql_write_column_declarations (source_schema first_def) tbl planning_session tx) (merge cols) true))
			(build_dml_plan tbl tblalias
				(make_query_block schema all_defs assignments (coalesceNil condition true)
					nil nil order limit offset nil nil nil) planning_session tx)
	)))

	(define sql_delete (parser '(
		(atom "DELETE" true)
		(atom "FROM" true)
		/* schema-qualified */
		(? (define schema2 sql_identifier) ".") (define tbl sql_identifier)
		(? '(
			(atom "WHERE" true)
			(define condition sql_expression)
		))
		/* ORDER BY + LIMIT for partial deletes */
		(?
			(atom "ORDER" true)
			(atom "BY" true)
			(define order (+
				(parser '(
					(define col sql_expression)
					(? (atom "COLLATE" true) (define coll sql_identifier))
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
				'((define offset sql_expression) (atom "," true) (define limit sql_expression))
				'((define limit sql_expression) (atom "OFFSET" true) (define offset sql_expression))
				'((define limit sql_expression))
			)
		)
	) (begin
			/* policy: write access check */
			(if policy (policy (coalesce schema2 schema) tbl true) true)
			/* Route single-table DELETE through the query planner pipeline.
			cols = nil signals DELETE mode. */
			(define del_schema (coalesce schema2 schema))
			(define del_defs (list (list tbl del_schema tbl false nil nil)))
			(build_dml_plan tbl nil
				(make_query_block del_schema del_defs nil (coalesceNil condition true)
					nil nil order limit offset nil nil nil) planning_session tx)
	)))

	/* Check incoming declarations before the unqualified row removal. */
	(define sql_truncate (parser '(
		(atom "TRUNCATE" true) (? (atom "TABLE" true))
		/* schema-qualified */
		(? (define schema2 sql_identifier) ".") (define tbl sql_identifier)
	) (begin
			(if policy (policy (coalesce schema2 schema) tbl true) true)
			(define trunc_schema (coalesce schema2 schema))
			(cons '!begin (list
				(list (quote sql_check_truncate_target) trunc_schema tbl (quote tx) (list (quote session_globalvar) "foreign_key_checks"))
				(build_dml_plan tbl nil
					(make_query_block trunc_schema (list (list tbl trunc_schema tbl false nil nil)) nil true
						nil nil nil nil nil nil nil nil) planning_session tx)))
	)))

	/* Multi-table DELETE: retain every target alias through physical lowering. */
	(define gen_multi_delete (lambda (targets all_defs condition) (begin
		(define target_specs (map targets (lambda (target) (begin
			(define target_def (reduce all_defs (lambda (acc tdef) (match tdef
				'(id _ tbl _ _ _declarations) (if (or (equal?? target id) (equal?? target tbl)) tdef acc)
				acc)) nil))
			(if (nil? target_def)
				(error (concat "DELETE target not found: " target))
				(match target_def '(id target_schema target_tbl _ _ _declarations)
					(list id target_schema target_tbl)))))))
		(build_multi_delete_plan schema target_specs all_defs condition planning_session tx)
	)))
	(define sql_multi_delete (parser (or
		/* DELETE t1 FROM t1 JOIN t2 ON ... WHERE ... */
		(parser '(
			(atom "DELETE" true)
			(define targets (+ sql_identifier ","))
			(atom "FROM" true)
			(define tbldefs (+ tabledefs ","))
			(? '(
				(atom "WHERE" true)
				(define condition sql_expression)
			))
		) (begin
				(define all_defs (merge tbldefs))
				(set condition (coalesceNil condition true))
				/* policy: write access check */
				(map targets (lambda (target) (begin
					(define target_def (reduce all_defs (lambda (acc tdef) (match tdef
						'(id _ tbl _ _ _declarations) (if (or (equal?? target id) (equal?? target tbl)) tdef acc)
						acc)) nil))
					(if (nil? target_def)
						(error (concat "DELETE target not found: " target))
						(match target_def '(_ target_schema target_tbl _ _ _declarations)
							(if policy (policy target_schema target_tbl true) true))))))
				(gen_multi_delete targets all_defs condition)
		))
		/* DELETE FROM t1 USING t1 JOIN t2 ON ... WHERE ... */
		(parser '(
			(atom "DELETE" true)
			(atom "FROM" true)
			(define targets (+ sql_identifier ","))
			(atom "USING" true)
			(define tbldefs (+ tabledefs ","))
			(? '(
				(atom "WHERE" true)
				(define condition sql_expression)
			))
		) (begin
				(define all_defs (merge tbldefs))
				(set condition (coalesceNil condition true))
				(map targets (lambda (target) (begin
					(define target_def (reduce all_defs (lambda (acc tdef) (match tdef
						'(id _ tbl _ _ _declarations) (if (or (equal?? target id) (equal?? target tbl)) tdef acc)
						acc)) nil))
					(if (nil? target_def)
						(error (concat "DELETE target not found: " target))
						(match target_def '(_ target_schema target_tbl _ _ _declarations)
							(if policy (policy target_schema target_tbl true) true))))))
				(gen_multi_delete targets all_defs condition)
		))
	)))

	/* Parse complete literal rows before trying the full expression grammar.
	Question marks stay inert until the row succeeds, so a later arithmetic
	expression can backtrack without consuming placeholder numbers twice. */
	(define sql_insert_literal_cell (parser (or
		(parser "?" (quote sql_insert_placeholder))
		sql_literal)))
	(define sql_insert_values_row (parser (or
		(parser '("(" (define dataset (* sql_insert_literal_cell ",")) ")")
			(map dataset (lambda (value)
				(if (and (symbol? value) (equal?? value (quote sql_insert_placeholder)))
					(begin
						(define n (placeholder_counter "n"))
						(placeholder_counter "n" (+ n 1))
						(list (quote session) (concat "v" (string (+ n 1)))))
					value))))
		(parser '("(" (define dataset (* sql_expression ",")) ")") dataset))))

	(define sql_insert_into (parser '(
		(atom "INSERT" true)
		(define ignoreexists (? (atom "IGNORE" true true true)))
		(atom "INTO" true)
		(? (define schema2 sql_identifier) ".")
		(define tbl sql_identifier) /* TODO: ignorecase */
		(? "("
			(define coldesc (*
				sql_identifier
				","))
			")")
		(atom "VALUES" true)
		(define datasets (* sql_insert_values_row ","))
		(define updaterows (? (parser '(
			(atom "ON" true)
			(atom "DUPLICATE" true)
			(atom "KEY" true)
			(atom "UPDATE" true)
			/* TODO: ignorecase */
			(define updaterows (+ (parser '((define col sql_identifier) (atom "=" false) (define value sql_expression)) '(col value)) ","))
		) updaterows)))
	) (match (mysql_insert_target (coalesce schema2 schema) tbl coldesc ignoreexists updaterows policy planning_session tx)
			'(columns updatecols conflict)
			(sql_insert_dataset_plan (coalesce schema2 schema) tbl columns datasets updatecols conflict)
	)))

	/* MySQL REPLACE has INSERT syntax and overwrites every supplied column when
	a unique-key collision selects an existing row. */
	(define sql_replace_into (parser '(
		(atom "REPLACE" true)
		(atom "INTO" true)
		(? (define schema2 sql_identifier) ".")
		(define tbl sql_identifier)
		(? "("
			(define coldesc (* sql_identifier ","))
			")")
		(atom "VALUES" true)
		(define datasets (* (parser '("(" (define dataset (* sql_expression ",")) ")") dataset) ","))
	) (begin
			(if policy (policy (coalesce schema2 schema) tbl true) true)
			(define coldesc (sql_storage_column_names (sql_write_column_declarations (coalesce schema2 schema) tbl planning_session tx) (coalesce coldesc (table_insertable_columns (coalesce schema2 schema) tbl tx)) true))
			(define updaterows2 (merge (map coldesc (lambda (col)
				(list col (list (quote get_column) "VALUES" true col true))))))
			(define updatecols (cons "$update" (map coldesc (lambda (col) (concat "NEW." col)))))
			(sql_insert_dataset_plan (coalesce schema2 schema) tbl coldesc datasets updatecols
				'('lambda (map updatecols (lambda (c) (symbol c)))
					'('$update (cons 'list (map_assoc updaterows2 (lambda (k v) (mysql_update_column_symbols v)))))))
	)))

	(define sql_insert_values_select (parser '(
		(atom "INSERT" true)
		(define ignoreexists (? (atom "IGNORE" true true true)))
		(atom "INTO" true)
		(? (define schema2 sql_identifier) ".")
		(define tbl sql_identifier) /* TODO: ignorecase */
		(? "("
			(define coldesc (*
				sql_identifier
				","))
			")")
		(atom "VALUES" true)
		(define inner sql_select)
		(define updaterows (? (parser '(
			(atom "ON" true)
			(atom "DUPLICATE" true)
			(atom "KEY" true)
			(atom "UPDATE" true)
			(define updaterows (+ (parser '((define col sql_identifier) (atom "=" false) (define value sql_expression)) '(col value)) ","))
		) updaterows)))
	) (match (mysql_insert_target (coalesce schema2 schema) tbl coldesc ignoreexists updaterows policy planning_session tx)
			'(columns updatecols conflict)
			(sql_insert_select_plan (coalesce schema2 schema) tbl columns inner updatecols conflict)
	)))

	(define sql_insert_select (parser '(
		(atom "INSERT" true)
		(define ignoreexists (? (atom "IGNORE" true true true)))
		(atom "INTO" true)
		(? (define schema2 sql_identifier) ".")
		(define tbl sql_identifier) /* TODO: ignorecase */
		(? "("
			(define coldesc (*
				sql_identifier
				","))
			")")
		(define inner sql_select) /* INNER SELECT */
		(define datasets (* (parser '(
			"("
			(define dataset (* sql_expression ","))
			")"
		) dataset) ","))
		(define updaterows (? (parser '(
			(atom "ON" true)
			(atom "DUPLICATE" true)
			(atom "KEY" true)
			(atom "UPDATE" true)
			/* TODO: ignorecase */
			(define updaterows (+ (parser '((define col sql_identifier) (atom "=" false) (define value sql_expression)) '(col value)) ","))
		) updaterows)))
	) (match (mysql_insert_target (coalesce schema2 schema) tbl coldesc ignoreexists updaterows policy planning_session tx)
			'(columns updatecols conflict)
			(sql_insert_select_plan (coalesce schema2 schema) tbl columns inner updatecols conflict)
	)))

	(define sql_insert_set (parser '(
		(atom "INSERT" true)
		(define ignoreexists (? (atom "IGNORE" true true true)))
		(atom "INTO" true)
		(? (define schema2 sql_identifier) ".")
		(define tbl sql_identifier)
		(atom "SET" true)
		(define assignments (+ (parser '((define col sql_identifier) (atom "=" false) (define value sql_expression)) '(col value)) ","))
	) (match (mysql_insert_target (coalesce schema2 schema) tbl
			(map assignments (lambda (a) (match a '(col _) col))) ignoreexists nil policy planning_session tx)
			'(columns updatecols conflict)
			(sql_insert_dataset_plan (coalesce schema2 schema) tbl columns
				(list (map assignments (lambda (a) (match a '(_ value) value)))) updatecols conflict))))

	(define sql_foreign_key_mode (parser (or
		(parser (atom "RESTRICT" true) "restrict")
		(parser (atom "CASCADE" true) "cascade")
		(parser (atom "SET NULL" true) "set null")
	)))

	(define sql_create_view (parser '(
		(atom "CREATE" true)
		(define replace (? (atom "OR" true) (atom "REPLACE" true)))
		(atom "VIEW" true)
		(define ifnotexists (? (atom "IF" true) (atom "NOT" true) (atom "EXISTS" true)))
		(define target (or
			(parser '((define schema2 sql_identifier) "." (define id sql_identifier)) '(schema2 id))
			(parser (define id sql_identifier) '(nil id))))
		(define aliases (? (parser '("(" (define columns (+ sql_identifier ",")) ")") columns)))
		(atom "AS" true)
		(define captured (capture sql_select))
	) (match target '(schema2 id) (begin
			(define view_schema (coalesce schema2 schema))
			(if policy (policy view_schema id true) true)
			(define query (sql_apply_view_column_aliases (nth captured 1) aliases))
			(list (quote create_sql_view)
				(list (quote session) "__memcp_tx")
				view_schema id "sql" (nth captured 0) (list (quote quote) query)
				(if replace "replace" (if ifnotexists "ignore" "error")))))))

	/* Ordinary MySQL table/trigger DDL completes with zero affected rows,
	even when it changes a declaration. Native errors still propagate before
	the numeric completion. Both HTTP and MySQL execute these same formulas.
	https://dev.mysql.com/doc/refman/8.0/en/information-functions.html#function_row-count */
	(define sql_create_table (parser '(
		(atom "CREATE" true)
		(atom "TABLE" true)
		(define ifnotexists (? (parser '((atom "IF" true) (atom "NOT" true) (atom "EXISTS" true)) true)))
		/* Each child parser exports its VALUE, not its capture environment. */
		(define target (or
			(parser '((define schema2 sql_identifier) "." (define id sql_identifier)) (list schema2 id))
			(parser (define id sql_identifier) (list nil id))))
		"("
		(define cols (* (or
			(parser '((atom "PRIMARY" true) (atom "KEY" true) "(" (define cols (+ sql_identifier ",")) ")") '((quote list) "unique" "PRIMARY" (cons (quote list) cols)))
			(parser '((atom "UNIQUE" true) (or (atom "KEY" true) (atom "INDEX" true)) (define id sql_identifier) "(" (define cols (+ (parser '((define col sql_identifier) (? "(" sql_int ")")) col) ",")) ")" (? (atom "USING" true) (atom "BTREE" true))) '((quote list) "unique" id (cons (quote list) cols) '((quote list) "nulls_not_distinct" false)))
			(parser '((atom "CONSTRAINT" true) (define id (? sql_identifier)) (atom "FOREIGN" true) (atom "KEY" true) "(" (define cols1 (+ sql_identifier ",")) ")" (atom "REFERENCES" true) (define tbl2 sql_identifier) "(" (define cols2 (+ sql_identifier ",")) ")" (? (atom "ON" true) (atom "DELETE" true) (define deletemode sql_foreign_key_mode)) (? (atom "ON" true) (atom "UPDATE" true) (define updatemode sql_foreign_key_mode))) '((quote list) "foreign" id (cons (quote list) cols1) tbl2 (cons (quote list) cols2) updatemode deletemode))
			(parser '((atom "FOREIGN" true) (atom "KEY" true) (define id (? sql_identifier)) "(" (define cols1 (+ sql_identifier ",")) ")" (atom "REFERENCES" true) (define tbl2 sql_identifier) "(" (define cols2 (+ sql_identifier ",")) ")" (? (atom "ON" true) (atom "DELETE" true) (define deletemode sql_foreign_key_mode)) (? (atom "ON" true) (atom "UPDATE" true) (define updatemode sql_foreign_key_mode))) '((quote list) "foreign" id (cons (quote list) cols1) tbl2 (cons (quote list) cols2) updatemode deletemode))
			(parser '((or (atom "KEY" true) (atom "INDEX" true)) (define index sql_identifier) "(" (define names (+ (parser '((define col sql_identifier) (? "(" sql_int ")")) col) ",")) ")" (? (atom "USING" true) (atom "BTREE" true)))
				(list 'list "index" index (cons 'list names)))
			/* ENUM labels remain declaration metadata, not numeric dimensions. */
			(parser '((define col sql_identifier) (atom "ENUM" true)
				"(" (define labels (+ sql_string ",")) ")"
				(define attributes sql_column_attributes))
				'((quote list) "column" col "ENUM" '((quote list))
					(cons (quote list) (merge (list (list "enum_values" (cons (quote list) labels)) attributes)))))
			(parser '((atom "FULLTEXT" true) (or (atom "KEY" true) (atom "INDEX" true))
				sql_identifier "(" (+ sql_identifier ",") ")") '((quote list)))
			(parser '(
				(define col sql_identifier)
				(define type sql_column_type)
				(define dimensions (or
					(parser '("(" (define a sql_int) "," (define b sql_int) ")") '((quote list) a b))
					(parser '("(" (define a sql_int) ")") '((quote list) a))
					(parser empty '((quote list)))
				))
				/* column flags */
				(define typeparams sql_column_attributes)
			) '((quote list) "column" col type dimensions (cons 'list typeparams)))
		) ","))
		")"
		(define options (* (or
			(parser '((atom "DEFAULT" true) (atom "CHARACTER" true) (atom "SET" true) (define id sql_identifier)) '("charset" id))
			(parser '((atom "CHARACTER" true) (atom "SET" true) (define id sql_identifier)) '("charset" id))
			(parser '((atom "ENGINE" true) "=" (atom "MEMORY" true)) '("engine" "memory"))
			(parser '((atom "ENGINE" true) "=" (atom "CACHE" true)) '("engine" "cache"))
			(parser '((atom "ENGINE" true) "=" (atom "SLOPPY" true)) '("engine" "sloppy"))
			(parser '((atom "ENGINE" true) "=" (atom "LOGGING" true)) '("engine" "logged"))
			(parser '((atom "ENGINE" true) "=" (atom "LOGGED" true)) '("engine" "logged"))
			(parser '((atom "ENGINE" true) "=" (atom "SAFE" true)) '("engine" "safe"))
			(parser '((atom "ENGINE" true) "=" (atom "MyISAM" true)) '("engine" "safe"))
			(parser '((atom "ENGINE" true) "=" (atom "InnoDB" true)) '("engine" "safe"))
			(parser '((atom "ENGINE" true) "=" (atom "CSV" true)) '("engine" "safe"))
			(parser '((atom "COMMENT" true) "=" (define value sql_string)) '("comment" value))
			(parser '((? (atom "DEFAULT" true)) (atom "CHARSET" true) "=" (define id sql_identifier)) '("charset" id))
			(parser '((atom "COLLATE" true) "=" (define collation (regex "[a-zA-Z0-9_]+"))) '("collation" collation))
			(parser '((atom "COLLATE" true) (define collation (regex "[a-zA-Z0-9_]+"))) '("collation" collation))
			(parser '((atom "AUTO_INCREMENT" true) "=" (define collation (regex "[0-9]+"))) '("auto_increment" collation))
		) (? ",")))
	) (match target '(schema2 id)
			'((quote !begin) '((if (find cols (lambda (d) (match d
				((symbol list) "index" _ _) true _ false)) nil) 'mysql_create_indexed_table 'sql_create_table) (coalesce schema2 schema) id
				(cons (quote list) (mysql_primary_columns (mysql_foreign_columns id cols)))
				(cons (quote list) (merge options)) ifnotexists (quote tx)) 0))))

	(define sql_alter_table (parser '(
		(atom "ALTER" true)
		(atom "TABLE" true)
		(define id sql_identifier) /* TODO: ignorecase */
		(define alters (+ (or
			/* TODO
			(parser '((atom "ADD" true) (atom "PRIMARY" true) (atom "KEY" true) "(" (define cols (+ sql_identifier ",")) ")") '((quote list) "unique" "PRIMARY" (cons (quote list) cols)))
			(parser '((atom "ADD" true) (atom "UNIQUE" true) (atom "KEY" true) (define id sql_identifier) "(" (define cols (+ sql_identifier ",")) ")" (? (atom "USING" true) (atom "BTREE" true))) '((quote list) "unique" id (cons (quote list) cols)))
			(parser '((atom "ADD" true) (atom "FOREIGN" true) (atom "KEY" true) (define id (? sql_identifier)) "(" (define cols1 (+ sql_identifier ",")) ")" (atom "REFERENCES" true) (define tbl2 sql_identifier) "(" (define cols2 (+ sql_identifier ",")) ")" (? (atom "ON" true) (atom "DELETE" true) (or (atom "RESTRICT" true) (atom "CASCADE" true) (atom "SET NULL" true))) (? (atom "ON" true) (atom "UPDATE" true) (or (atom "RESTRICT" true) (atom "CASCADE" true) (atom "SET NULL" true)))) '((quote list) "foreign" id (cons (quote list) cols1) tbl2 (cons (quote list) cols2))) */
			(parser '((atom "ADD" true) (or (atom "KEY" true) (atom "INDEX" true)) (define index sql_identifier) "(" (define names (+ (parser '((define col sql_identifier) (? "(" sql_int ")")) col) ",")) ")" (? (atom "USING" true) (atom "BTREE" true)))
				(lambda (id) (list 'mysql_create_index (list 'table schema false id false 'tx) index
					(cons 'list (sql_storage_column_names (sql_write_column_declarations schema id planning_session tx) names true)) 'tx)))
			(parser '((atom "ADD" true) (atom "FULLTEXT" true) (? (atom "INDEX" true)) (? sql_identifier) "(" (+ sql_identifier ",") ")") (lambda (id) true)) /* ignore fulltext index */
			(parser '((atom "ADD" true) (? (atom "CONSTRAINT" true) (define cname (? sql_identifier))) (atom "FOREIGN" true) (atom "KEY" true) (? (define fkname sql_identifier)) "(" (define cols1 (+ sql_identifier ",")) ")" (atom "REFERENCES" true) (define tbl2 sql_identifier) "(" (define cols2 (+ sql_identifier ",")) ")" (? (atom "ON" true) (atom "UPDATE" true) (define updatemode sql_foreign_key_mode)) (? (atom "ON" true) (atom "DELETE" true) (define deletemode sql_foreign_key_mode))) (lambda (id) '('createforeignkey '('table schema false id false (quote tx)) (coalesce cname fkname (concat id "_" (car cols1) "_fk")) (cons (quote list) (sql_storage_column_names (sql_write_column_declarations schema id planning_session tx) cols1 true)) '('table schema false tbl2 false (quote tx)) (cons (quote list) (sql_storage_column_names (sql_write_column_declarations schema tbl2 planning_session tx) cols2 true)) updatemode deletemode (quote tx))))
			(parser '((atom "DROP" true) (atom "FOREIGN" true) (atom "KEY" true) (define fk sql_identifier)) (lambda (id) '('sql_constraint_drop_result '('dropforeignkey '('table schema false id false (quote tx)) fk (quote tx)) fk false)))
			(parser '((atom "DROP" true) (atom "CONSTRAINT" true) (define fk sql_identifier)) (lambda (id) '('sql_constraint_drop_result '('or '('dropforeignkey '('table schema false id false (quote tx)) fk (quote tx)) '('dropkey '('table schema false id false (quote tx)) fk (quote tx))) fk false)))
			(parser '((atom "DROP" true) (atom "PRIMARY" true) (atom "KEY" true)) (lambda (id) true))
			(parser '((atom "DROP" true) (atom "INDEX" true) (define idx sql_identifier))
				(lambda (id) (list (quote mysql_drop_index) (list (quote table) schema false id false (quote tx)) idx (quote tx))))
			(parser '((atom "ADD" true) (?(atom "COLUMN" true))
				(define col sql_identifier)
				(define type sql_column_type)
				(define dimensions (or
					(parser '("(" (define a sql_int) "," (define b sql_int) ")") '((quote list) a b))
					(parser '("(" (define a sql_int) ")") '((quote list) a))
					(parser empty '((quote list)))
				))
				(define typeparams sql_column_attributes)
			) (lambda (id) '((quote sql_create_column) '((quote table) schema false id false (quote tx)) col type dimensions
					(cons 'list (mysql_primary_column_attributes (sql_add_column_attributes typeparams) (if (typeparams "primary") true false))) (quote tx))))
			(parser '((atom "MODIFY" true) (?(atom "COLUMN" true))
				(define col sql_identifier)
				(define type sql_column_type)
				(define dimensions (or
					(parser '("(" (define a sql_int) "," (define b sql_int) ")") '((quote list) a b))
					(parser '("(" (define a sql_int) ")") '((quote list) a))
					(parser empty '((quote list)))
				))
				(define typeparams sql_column_attributes)
			) (lambda (id) '('!begin '((quote altercolumn) '((quote table) schema false id false (quote tx)) (sql_bind_storage_column schema id col true planning_session tx) "type" type (quote tx)) '((quote altercolumn) '((quote table) schema false id false (quote tx)) (sql_bind_storage_column schema id col true planning_session tx) "dimensions" dimensions (quote tx)) 1)))
			(parser '((atom "CHANGE" true)
				(define oldcol sql_identifier)
				(define col sql_identifier)
				(define type sql_column_type)
				(define dimensions (or
					(parser '("(" (define a sql_int) "," (define b sql_int) ")") '((quote list) a b))
					(parser '("(" (define a sql_int) ")") '((quote list) a))
					(parser empty '((quote list)))
				))
				(define typeparams sql_column_attributes)
			) (lambda (id) '('!begin '((quote altercolumn) '((quote table) schema false id false (quote tx)) (sql_bind_storage_column schema id col true planning_session tx) "type" type (quote tx)) '((quote altercolumn) '((quote table) schema false id false (quote tx)) (sql_bind_storage_column schema id col true planning_session tx) "dimensions" dimensions (quote tx)) 1)))
			(parser '((atom "ALTER" true) (atom "COLUMN" true) (define col sql_identifier) (atom "TYPE" true) (define type sql_column_type) (define dimensions (or
				(parser '("(" (define a sql_int) "," (define b sql_int) ")") '((quote list) a b))
				(parser '("(" (define a sql_int) ")") '((quote list) a))
				(parser empty '((quote list)))
			))) (lambda (id) '('!begin '((quote altercolumn) '((quote table) schema false id false (quote tx)) (sql_bind_storage_column schema id col true planning_session tx) "type" type (quote tx)) '((quote altercolumn) '((quote table) schema false id false (quote tx)) (sql_bind_storage_column schema id col true planning_session tx) "dimensions" dimensions (quote tx)) 1)))
			(parser '((atom "CONVERT" true) (atom "TO" true) (atom "CHARACTER" true) (atom "SET" true) (define charset sql_identifier) (? (atom "COLLATE" true) (define coll sql_identifier))) (lambda (id) true))
			(parser '((atom "DROP" true) (? (atom "COLUMN" true)) (atom "IF" true) (atom "EXISTS" true) (define col sql_identifier)) (lambda (id) (list (quote mysql_drop_column) (list (quote table) schema false id false (quote tx)) col true (quote tx))))
			(parser '((atom "DROP" true) (? (atom "COLUMN" true)) (define col sql_identifier)) (lambda (id) (list (quote mysql_drop_column) (list (quote table) schema false id false (quote tx)) col false (quote tx))))
			(parser '((atom "ENGINE" true) "=" (atom "MEMORY" true)) (lambda (id) '((quote altertable) '((quote table) schema false id false (quote tx)) "engine" "memory" (quote tx))))
			(parser '((atom "ENGINE" true) "=" (atom "SLOPPY" true)) (lambda (id) '((quote altertable) '((quote table) schema false id false (quote tx)) "engine" "sloppy" (quote tx))))
			(parser '((atom "ENGINE" true) "=" (atom "CACHE" true)) (lambda (id) '((quote altertable) '((quote table) schema false id false (quote tx)) "engine" "cache" (quote tx))))
			(parser '((atom "ENGINE" true) "=" (atom "LOGGING" true)) (lambda (id) '((quote altertable) '((quote table) schema false id false (quote tx)) "engine" "logged" (quote tx))))
			(parser '((atom "ENGINE" true) "=" (atom "LOGGED" true)) (lambda (id) '((quote altertable) '((quote table) schema false id false (quote tx)) "engine" "logged" (quote tx))))
			(parser '((atom "ENGINE" true) "=" (atom "CSV" true)) (lambda (id) '((quote altertable) '((quote table) schema false id false (quote tx)) "engine" "safe" (quote tx))))
			(parser '((atom "ENGINE" true) "=" (atom "SAFE" true)) (lambda (id) '((quote altertable) '((quote table) schema false id false (quote tx)) "engine" "safe" (quote tx))))
			(parser '((atom "ENGINE" true) "=" (atom "MyISAM" true)) (lambda (id) '((quote altertable) '((quote table) schema false id false (quote tx)) "engine" "safe" (quote tx))))
			(parser '((atom "ENGINE" true) "=" (atom "InnoDB" true)) (lambda (id) '((quote altertable) '((quote table) schema false id false (quote tx)) "engine" "safe" (quote tx))))
			(parser '((atom "ENGINE" true) "=" (atom "CSV" true)) (lambda (id) '((quote altertable) '((quote table) schema false id false (quote tx)) "engine" "safe" (quote tx))))
			(parser '((atom "COLLATE" true) "=" (define collation (regex "[a-zA-Z0-9_]+"))) (lambda (id) '((quote altertable) '((quote table) schema false id false (quote tx)) "collation" collation (quote tx))))
			(parser '((atom "AUTO_INCREMENT" true) "=" (define ai (regex "[0-9]+"))) (lambda (id) '((quote altertable) '((quote table) schema false id false (quote tx)) "auto_increment" ai (quote tx))))
			/* ALTER COLUMN operations for defaults */
			(parser '((atom "ALTER" true) (atom "COLUMN" true) (define col sql_identifier) (atom "SET" true) (atom "DEFAULT" true) (define def sql_uuid_default)) (lambda (id) '((quote altercolumn) '((quote table) schema false id false (quote tx)) (sql_bind_storage_column schema id col true planning_session tx) "default_expression" def (quote tx))))
			(parser '((atom "ALTER" true) (atom "COLUMN" true) (define col sql_identifier) (atom "SET" true) (atom "DEFAULT" true) (define def sql_expression)) (lambda (id) '((quote altercolumn) '((quote table) schema false id false (quote tx)) (sql_bind_storage_column schema id col true planning_session tx) "default" def (quote tx))))
			(parser '((atom "ALTER" true) (atom "COLUMN" true) (define col sql_identifier) (atom "DROP" true) (atom "DEFAULT" true)) (lambda (id) '((quote altercolumn) '((quote table) schema false id false (quote tx)) (sql_bind_storage_column schema id col true planning_session tx) "default" nil (quote tx))))
			(parser '((atom "ALTER" true) (atom "COLUMN" true) (define col sql_identifier) (atom "COLLATE" true) (define coll sql_identifier)) (lambda (id) (sql_column_comparison_expr schema id col coll planning_session tx)))
		) ","))
	) (begin (if policy (policy schema id true) true) (cons '!begin (map alters (lambda (alter) (alter id)))))))

	/* TODO: ignore comments wherever they occur --> Lexer */
	(define p (parser (or (parser (atom "SHUTDOWN" true) (begin (if policy (policy "system" true true) true) (list shutdown))) (parser (define query sql_select) (sql_build_select_plan query (sql_queryplan_read_dispatch_session planning_session parse_sql))) (parser (list (atom "EXPLAIN" true) (atom "IR" true) (define query sql_select)) (explain_queryplan_ir (sql_expand_views query policy planning_session tx) tx)) (parser (list (atom "EXPLAIN" true) (atom "REORDER" true) (define query sql_select)) (explain_queryplan_reorder (sql_expand_views query policy planning_session tx) planning_session tx)) (parser (list (atom "EXPLAIN" true) (atom "COMPILE" true) (define query sql_select)) (explain_queryplan_compile (sql_expand_views query policy planning_session tx) parse_started_ns (strlen s) planning_session tx)) (parser (list (atom "EXPLAIN" true) (atom "PHYSICAL" true) (atom "CALIBRATE" true) (atom "DISCOVER" true) (define query sql_select)) (explain_queryplan_physical_calibrate_discover (sql_expand_views query policy planning_session tx) planning_session tx)) (parser (list (atom "EXPLAIN" true) (atom "PHYSICAL" true) (atom "CALIBRATE" true) (atom "VARIANT" true) (define decision_id sql_string) (define variant sql_string) (define query sql_select)) (explain_queryplan_physical_calibrate_variant (sql_expand_views query policy planning_session tx) decision_id variant planning_session tx)) (parser (list (atom "EXPLAIN" true) (atom "PHYSICAL" true) (atom "CALIBRATE" true) (define query sql_select)) (explain_queryplan_physical_calibrate (sql_expand_views query policy planning_session tx) planning_session tx)) (parser (list (atom "EXPLAIN" true) (atom "PHYSICAL" true) (define query sql_select)) (explain_queryplan_physical (sql_expand_views query policy planning_session tx) planning_session tx)) (parser (list (atom "EXPLAIN" true) (define query sql_select)) (list (quote resultrow) (list (quote list) "code" (pretty_print (optimize (build_queryplan_term (sql_expand_views query policy planning_session tx) planning_session tx)) (settings "ExplainWidth"))))) sql_insert_set sql_insert_values_select sql_insert_into sql_replace_into sql_insert_select sql_create_view sql_create_table sql_alter_table sql_update sql_multi_delete sql_delete sql_truncate (parser (list (atom "ALTER" true) (or (atom "DATABASE" true) (atom "SCHEMA" true)) (define id sql_identifier) (atom "SET" true) (atom "STORAGE" true) (define opts (+ (parser (list (define k sql_identifier) "=" (define v sql_literal)) (list k v)) ","))) (begin (if policy (policy "system" true true) true) (list (quote alterdatabase_storage) id (cons (quote list) (merge opts)) nil nil (list (quote session) "__memcp_tx")))) (parser (list (atom "ALTER" true) (or (atom "DATABASE" true) (atom "SCHEMA" true)) (define id sql_identifier) (atom "SET" true) (atom "STORAGE" true) (atom "FROM" true) (or (atom "DATABASE" true) (atom "SCHEMA" true)) (define source sql_identifier)) (begin (if policy (policy "system" true true) true) (list (quote alterdatabase_storage) id nil source nil (list (quote session) "__memcp_tx")))) (parser (list (atom "ALTER" true) (or (atom "DATABASE" true) (atom "SCHEMA" true)) (define id sql_identifier) (atom "SET" true) (atom "STORAGE" true) (atom "FROM" true) (atom "TABLE" true) (define source (or (parser (list (define source_schema sql_identifier) "." (define source_table sql_identifier)) (list source_schema source_table)) (parser (define source_table sql_identifier) (list nil source_table))))) (match source (list source_schema source_table) (begin (if policy (policy (coalesce source_schema schema) source_table false) true) (if policy (policy "system" true true) true) (list (quote alterdatabase_storage) id nil (coalesce source_schema schema) source_table (list (quote session) "__memcp_tx"))))) (parser (list (atom "CREATE" true) (or (atom "DATABASE" true) (atom "SCHEMA" true)) (define ifnot (? (atom "IF" true) (atom "NOT" true) (atom "EXISTS" true))) (define id sql_identifier) (atom "FROM" true) (define from_db sql_identifier)) (list (quote create_sql_database) (quote tx) id (if ifnot true false) nil from_db (list (quote quote) (sql_database_create_authorization policy id (if ifnot true false))))) (parser (list (atom "CREATE" true) (or (atom "DATABASE" true) (atom "SCHEMA" true)) (define ifnot (? (atom "IF" true) (atom "NOT" true) (atom "EXISTS" true))) (define id sql_identifier) (? (atom "DEFAULT" true)) (atom "CHARACTER" true) (atom "SET" true) sql_identifier (? (atom "COLLATE" true) sql_identifier)) (list (quote create_sql_database) (quote tx) id (if ifnot true false) nil nil (list (quote quote) (sql_database_create_authorization policy id (if ifnot true false))))) (parser (list (atom "CREATE" true) (or (atom "DATABASE" true) (atom "SCHEMA" true)) (define ifnot (? (atom "IF" true) (atom "NOT" true) (atom "EXISTS" true))) (define id sql_identifier) (? (atom "SET" true) (define opts (+ (parser (list (define k sql_identifier) "=" (define v sql_literal)) (list k v)) ",")))) (list (quote create_sql_database) (quote tx) id (if ifnot true false) (if opts (cons (quote list) (merge opts)) nil) nil (list (quote quote) (sql_database_create_authorization policy id (if ifnot true false))))) (parser (list (atom "DROP" true) (atom "USER" true) (? (atom "IF" true) (atom "EXISTS" true)) (define username sql_user_ident)) (begin (if policy (policy "system" true true) true) (cons (quote !begin) (list (list (quote protect_sql_root_admin) username "drop") (compile_scan_plan (quote scan) (list session "__memcp_tx") (list (quote table) "system" false "access" false (quote tx)) (list (quote list) "username") (list (quote lambda) (list (quote username)) (list (quote equal??) (quote username) username)) (list list "$update") (list (quote lambda) (list (quote __scan_acc) (quote $update)) (list (quote +) (quote __scan_acc) (list (quote if) (list (quote $update)) 1 0))) 0 (quote +) false) (compile_scan_plan (quote scan) (list session "__memcp_tx") (list (quote table) "system" false "user" false (quote tx)) (list (quote list) "username") (list (quote lambda) (list (quote username)) (list (quote equal??) (quote username) username)) (list list "$update") (list (quote lambda) (list (quote __scan_acc) (quote $update)) (list (quote +) (quote __scan_acc) (list (quote if) (list (quote $update)) 1 0))) 0 (quote +) false))))) (parser (list (atom "CREATE" true) (atom "USER" true) (? (atom "IF" true) (atom "NOT" true) (atom "EXISTS" true)) (define username sql_user_ident) (? (list (atom "IDENTIFIED" true) (atom "BY" true) (define password sql_expression)))) (begin (if policy (policy "system" true true) true) (list (quote insert) (list (quote table) "system" false "user" false (quote tx)) (list list "username" "password" "admin") (list list (list list username (list (quote password) password) false)) (list list) (list (quote lambda) (list) (list (quote error) "user already exists"))))) (parser (list (atom "ALTER" true) (atom "USER" true) (define username sql_user_ident) (? (list (atom "IDENTIFIED" true) (atom "BY" true) (define password sql_expression)))) (begin (if policy (policy "system" true true) true) (compile_scan_plan (quote scan) (list session "__memcp_tx") (list (quote table) "system" false "user" false (quote tx)) (list (quote list) "username") (list (quote lambda) (list (quote username)) (list (quote equal?) (quote username) username)) (list (quote list) "$update") (list (quote lambda) (list (quote __scan_acc) (quote $update)) (list (quote begin) (list (quote $update) (list (quote list) "password" (list (quote password) password))) (quote __scan_acc))) nil nil false))) (parser (list (atom "FLUSH" true) (+ (or sql_identifier (atom "TABLES" true) (atom "PRIVILEGES" true) ","))) true) (parser (list (atom "GRANT" true) (atom "ALL" true) (? (atom "PRIVILEGES" true)) (atom "ON" true) (atom "*" true) (atom "." true) (atom "*" true) (atom "TO" true) (define username sql_user_ident) (define identified (? (parser (list (atom "IDENTIFIED" true) (atom "BY" true) (define password sql_expression)) (list password))))) (begin (if policy (policy "system" true true) true) (cons (quote !begin) (list (sql_grant_account_plan username identified) (compile_scan_plan (quote scan) (list session "__memcp_tx") (list (quote table) "system" false "user" false (quote tx)) (list (quote list) "username") (list (quote lambda) (list (quote username)) (list (quote equal?) (quote username) username)) (list (quote list) "$update") (list (quote lambda) (list (quote __scan_acc) (quote $update)) (list (quote begin) (list (quote $update) (list (quote list) "admin" true)) (quote __scan_acc))) nil nil false))))) (parser (list (atom "GRANT" true) (+ (or sql_identifier "," (atom "SELECT" true) (atom "ALL" true) (atom "PRIVILEGES" true))) (atom "ON" true) (define db sql_identifier) (atom "." true) (or (atom "*" true) sql_identifier) (atom "TO" true) (define username sql_user_ident) (define identified (? (parser (list (atom "IDENTIFIED" true) (atom "BY" true) (define password sql_expression)) (list password))))) (begin (if policy (policy "system" true true) true) (cons (quote !begin) (list (sql_grant_account_plan username identified) (list (quote insert) (list (quote table) "system" false "access" false (quote tx)) (list (quote list) "username" "database") (list (quote list) (list (quote list) username db)) (list list) (list (quote lambda) (list) false)))))) (parser (list (atom "REVOKE" true) (atom "ALL" true) (? (atom "PRIVILEGES" true)) (atom "ON" true) (atom "*" true) (atom "." true) (atom "*" true) (atom "FROM" true) (define username sql_user_ident)) (begin (if policy (policy "system" true true) true) (compile_scan_plan (quote scan) (list session "__memcp_tx") (list (quote table) "system" false "user" false (quote tx)) (list (quote list) "username") (list (quote lambda) (list (quote username)) (list (quote equal?) (quote username) username)) (list (quote list) "$update") (list (quote lambda) (list (quote __scan_acc) (quote $update)) (list (quote begin) (list (quote $update) (list (quote list) "admin" (list (quote protected_sql_admin_revoke_value) username))) (quote __scan_acc))) nil nil false))) (parser (list (atom "REVOKE" true) (+ (or sql_identifier "," (atom "SELECT" true) (atom "ALL" true) (atom "PRIVILEGES" true))) (atom "ON" true) (define db sql_identifier) (atom "." true) (or (atom "*" true) sql_identifier) (atom "FROM" true) (define username sql_user_ident)) (begin (if policy (policy "system" true true) true) (compile_scan_plan (quote scan) (list session "__memcp_tx") (list (quote table) "system" false "access" false (quote tx)) (list list "username" "database") (list (quote lambda) (list (quote username) (quote database)) (list (quote and) (list (quote equal??) (quote username) username) (list (quote equal??) (quote database) db))) (list list "$update") (list (quote lambda) (list (quote __scan_acc) (quote $update)) (list (quote +) (quote __scan_acc) (list (quote if) (list (quote $update)) 1 0))) 0 (quote +) false))) (parser (list (atom "REVOKE" true) (+ (or sql_identifier "," (atom "SELECT" true) (atom "ALL" true) (atom "PRIVILEGES" true))) (atom "ON" true) (define db sql_identifier) (atom "." true) sql_identifier (atom "FROM" true) (define username sql_user_ident)) (begin (if policy (policy "system" true true) true) (compile_scan_plan (quote scan) (list session "__memcp_tx") (list (quote table) "system" false "access" false (quote tx)) (list list "username" "database") (list (quote lambda) (list (quote username) (quote database)) (list (quote and) (list (quote equal??) (quote username) username) (list (quote equal??) (quote database) db))) (list list "$update") (list (quote lambda) (list (quote __scan_acc) (quote $update)) (list (quote +) (quote __scan_acc) (list (quote if) (list (quote $update)) 1 0))) 0 (quote +) false))) (parser (list (atom "SHOW" true) (atom "CREATE" true) (or (atom "DATABASE" true) (atom "SCHEMA" true)) (define if_not_exists (? (atom "IF" true) (atom "NOT" true) (atom "EXISTS" true))) (define id sql_identifier)) (list (quote resultrow) (list (quote list) "Database" id "Create Database" (list (quote format_create_database) id (if if_not_exists true false))))) (parser (list (atom "SHOW" true) (atom "CREATE" true) (atom "TABLE" true) (define schema2 sql_identifier) (atom "." true) (define id sql_identifier)) (list (quote resultrow) (list (quote list) "Table" id "Create Table" (list (quote format_create_table) schema2 id)))) (parser (list (atom "SHOW" true) (atom "CREATE" true) (atom "TABLE" true) (define id sql_identifier)) (list (quote resultrow) (list (quote list) "Table" id "Create Table" (list (quote format_create_table) schema id)))) (parser (list (atom "SHOW" true) (atom "DATABASES" true)) (list (quote map) (list (quote show)) (list (quote lambda) (list (quote schema)) (list (quote resultrow) (list (quote list) "Database" (quote schema)))))) (parser (list (atom "SHOW" true) (atom "TABLES" true) (? (or (atom "FROM" true) (atom "IN" true)) (define schema2 sql_identifier)) (? (atom "LIKE" true) (define likepattern sql_expression))) (list (quote map) (list (quote show) (coalesce schema2 schema)) (list (quote lambda) (list (quote tbl)) (list (quote if) (list (quote strlike) (quote tbl) (coalesce likepattern "%")) (list (quote resultrow) (list (quote list) "Table" (quote tbl))) nil)))) (parser (list (atom "SHOW" true) (atom "TABLE" true) (atom "STATUS" true) (? (atom "FROM" true) (define schema2 sql_identifier)) (? (atom "LIKE" true) (define likepattern sql_expression))) (list (quote map) (list (quote show) (coalesce schema2 schema)) (list (quote lambda) (list (quote tbl)) (list (quote if) (list (quote strlike) (quote tbl) (list (quote coalesce) (quote likepattern) "%")) (list (quote resultrow) (list (quote list) "name" (quote tbl) "rows" "1")))))) (parser (list (or (atom "DESCRIBE" true) (atom "DESC" true)) (define schema2 sql_identifier) (atom "." true) (define id sql_identifier)) (list (quote map) (list (quote show) schema2 id) (list (quote lambda) (list (quote line)) (list (quote resultrow) (quote line))))) (parser (list (or (atom "DESCRIBE" true) (atom "DESC" true)) (define id sql_identifier)) (list (quote map) (list (quote show) schema id) (list (quote lambda) (list (quote line)) (list (quote resultrow) (quote line))))) (parser (list (atom "SHOW" true) (? (atom "FULL" true)) (atom "COLUMNS" true) (atom "FROM" true) (define schema2 sql_identifier) (atom "." true) (define id sql_identifier) (atom "LIKE" true) (define likepattern sql_expression)) (list (quote map) (list (quote show) schema2 id) (list (quote lambda) (list (quote line)) (list (quote if) (list (quote strlike) (list (quote get_assoc) (quote line) "Field") likepattern) (list (quote resultrow) (quote line)) nil)))) (parser (list (atom "SHOW" true) (? (atom "FULL" true)) (atom "COLUMNS" true) (atom "FROM" true) (define id sql_identifier) (atom "LIKE" true) (define likepattern sql_expression)) (list (quote map) (list (quote show) schema id) (list (quote lambda) (list (quote line)) (list (quote if) (list (quote strlike) (list (quote get_assoc) (quote line) "Field") likepattern) (list (quote resultrow) (quote line)) nil)))) (parser (list (atom "SHOW" true) (? (atom "FULL" true)) (atom "COLUMNS" true) (atom "FROM" true) (define schema2 sql_identifier) (atom "." true) (define id sql_identifier) (? (atom "WHERE" true) (define where sql_expression))) (begin (define transform_col (lambda (expr) (match expr (list (quote get_column) _ _ col _) (list (quote get_assoc) (quote line) col) (cons head tail) (cons (transform_col head) (map tail transform_col)) expr))) (if (nil? where) (list (quote map) (list (quote show) schema2 id) (list (quote lambda) (list (quote line)) (list (quote resultrow) (quote line)))) (list (quote map) (list (quote show) schema2 id) (list (quote lambda) (list (quote line)) (list (quote if) (transform_col where) (list (quote resultrow) (quote line)) nil)))))) (parser (list (atom "SHOW" true) (? (atom "FULL" true)) (atom "COLUMNS" true) (atom "FROM" true) (define id sql_identifier) (? (atom "WHERE" true) (define where sql_expression))) (begin (define transform_col (lambda (expr) (match expr (list (quote get_column) _ _ col _) (list (quote get_assoc) (quote line) col) (cons head tail) (cons (transform_col head) (map tail transform_col)) expr))) (if (nil? where) (list (quote map) (list (quote show) schema id) (list (quote lambda) (list (quote line)) (list (quote resultrow) (quote line)))) (list (quote map) (list (quote show) schema id) (list (quote lambda) (list (quote line)) (list (quote if) (transform_col where) (list (quote resultrow) (quote line)) nil)))))) (parser (list (atom "SHOW" true) (atom "TRIGGERS" true) (? (or (atom "FROM" true) (atom "IN" true)) (define tgtschema sql_identifier)) (? (atom "LIKE" true) (define likepattern sql_expression))) (list (quote map) (list (quote show_triggers) (coalesce tgtschema schema)) (list (quote lambda) (list (quote tr)) (list (quote if) (list (quote strlike) (list (quote tr) "Trigger") (coalesce likepattern "%")) (list (quote resultrow) (quote tr)) nil)))) (parser (list (atom "SHOW" true) (atom "CREATE" true) (atom "TRIGGER" true) (define schema2 sql_identifier) (atom "." true) (define id sql_identifier)) (list (quote resultrow) (list (quote format_create_trigger) schema2 id))) (parser (list (atom "SHOW" true) (atom "CREATE" true) (atom "TRIGGER" true) (define id sql_identifier)) (list (quote resultrow) (list (quote format_create_trigger) schema id))) (parser (list (atom "SHOW" true) (or (atom "INDEXES" true) (atom "INDEX" true) (atom "KEYS" true)) (atom "FROM" true) (define target (or (parser (list (define schema2 sql_identifier) "." (define id sql_identifier)) (list schema2 id)) (parser (define id sql_identifier) (list nil id)))) (? (or (atom "FROM" true) (atom "IN" true)) (define schema3 sql_identifier)) (? (atom "WHERE" true) (define where sql_expression))) (match target (list schema2 id) (show_index_plan (coalesce schema3 (coalesce schema2 schema)) id where))) (parser (list (atom "SHOW" true) (atom "ENGINES" true)) (cons (quote !begin) (list (list (quote resultrow) (list (quote list) "Engine" "SAFE" "Support" "DEFAULT" "Comment" "Safe durable engine" "Transactions" "NO" "XA" "NO" "Savepoints" "NO")) (list (quote resultrow) (list (quote list) "Engine" "LOGGING" "Support" "YES" "Comment" "Append-only logging engine" "Transactions" "NO" "XA" "NO" "Savepoints" "NO")) (list (quote resultrow) (list (quote list) "Engine" "MEMORY" "Support" "YES" "Comment" "In-memory engine" "Transactions" "NO" "XA" "NO" "Savepoints" "NO")) (list (quote resultrow) (list (quote list) "Engine" "SLOPPY" "Support" "YES" "Comment" "Relaxed engine" "Transactions" "NO" "XA" "NO" "Savepoints" "NO")) (list (quote resultrow) (list (quote list) "Engine" "MyISAM" "Support" "YES" "Comment" "Alias of SAFE" "Transactions" "NO" "XA" "NO" "Savepoints" "NO")) (list (quote resultrow) (list (quote list) "Engine" "InnoDB" "Support" "YES" "Comment" "Alias of SAFE" "Transactions" "NO" "XA" "NO" "Savepoints" "NO")) (list (quote resultrow) (list (quote list) "Engine" "CSV" "Support" "YES" "Comment" "Alias of SAFE" "Transactions" "NO" "XA" "NO" "Savepoints" "NO"))))) (parser (list (atom "SHOW" true) (or (atom "CHARSET" true) (list (atom "CHARACTER" true) (atom "SET" true))) (? (atom "LIKE" true) (define likepattern sql_expression))) (cons (quote !begin) (list (list (quote resultrow) (list (quote list) "Charset" "utf8mb4" "Description" "UTF-8 Unicode" "Default collation" "utf8mb4_general_ci" "Maxlen" 4))))) (parser (list (atom "SHOW" true) (atom "COLLATION" true) (? (atom "LIKE" true) (define likepattern sql_expression))) (cons (quote !begin) (list (list (quote resultrow) (list (quote list) "Collation" "utf8mb4_general_ci" "Charset" "utf8mb4" "Id" 255 "Default" "YES" "Compiled" "YES" "Sortlen" 1)) (list (quote resultrow) (list (quote list) "Collation" "utf8mb4_bin" "Charset" "utf8mb4" "Id" 254 "Default" "NO" "Compiled" "YES" "Sortlen" 1))))) (parser (list (atom "SHOW" true) (atom "PLUGINS" true)) (quote true)) (parser (list (atom "SHOW" true) (atom "PROCESSLIST" true)) (list (quote map) (list (quote show_processlist)) (list (quote lambda) (list (quote row)) (list (quote resultrow) (quote row))))) (parser (list (atom "SHOW" true) (atom "FULL" true) (atom "PROCESSLIST" true)) (list (quote map) (list (quote show_processlist) true) (list (quote lambda) (list (quote row)) (list (quote resultrow) (quote row))))) (parser (list (atom "KILL" true) (? (or (atom "QUERY" true) (atom "CONNECTION" true))) (define id sql_expression)) (list (quote kill_query) id)) (parser (list (atom "SHOW" true) (? (or (atom "GLOBAL" true) (atom "SESSION" true))) (atom "VARIABLES" true) (atom "WHERE" true) (define where sql_expression)) (begin (define all_rows (sql_system_variable_rows)) (define transform_col (lambda (expr row_expr) (match expr (list (quote get_column) _ _ col _) (list (quote get_assoc) row_expr col) (cons head tail) (cons (transform_col head row_expr) (map tail (lambda (item) (transform_col item row_expr)))) expr))) (cons (quote !begin) (cons (list (quote resultfields) (list (quote quote) (list "Variable_name" "Value"))) (map all_rows (lambda (row) (begin (define row_expr (list (quote list) "Variable_name" (nth row 0) "Value" (nth row 1))) (list (quote if) (transform_col where row_expr) (list (quote resultrow) row_expr) nil)))))))) (parser (list (atom "SHOW" true) (? (or (atom "GLOBAL" true) (atom "SESSION" true))) (atom "VARIABLES" true) (? (atom "LIKE" true) (define likepattern sql_expression))) (begin (define all_rows (sql_system_variable_rows)) (define pat (coalesce likepattern "%")) (define filtered (filter all_rows (lambda (row) (strlike (nth row 0) pat "utf8mb4_general_ci")))) (cons (quote !begin) (cons (list (quote resultfields) (list (quote quote) (list "Variable_name" "Value"))) (map filtered (lambda (row) (list (quote resultrow) (list (quote list) "Variable_name" (nth row 0) "Value" (nth row 1))))))))) (parser (list (atom "SHOW" true) (atom "timezone" true)) (list (quote resultrow) (list (quote list) "TimeZone" (list (quote session_globalvar) "time_zone")))) (parser (list (atom "SET" true) (atom "GLOBAL" true) (define key sql_identifier) "=" (define value sql_expression)) (list (quote globalvars) (toLower key) (sql_set_value value))) (parser (list (atom "SET" true) (atom "NAMES" true) (define charset sql_expression) (? (atom "COLLATE" true) (or sql_identifier sql_string))) (quote true)) (parser (list (atom "DROP" true) (or (atom "DATABASE" true) (atom "SCHEMA" true)) (define if_exists (? (atom "IF" true) (atom "EXISTS" true))) (define id sql_identifier)) (begin (if policy (policy "system" true true) true) (list (quote drop_sql_database) (list (quote session) "__memcp_tx") id (if if_exists true false)))) (parser (list (atom "DROP" true) (atom "TABLE" true) (define if_exists (? (atom "IF" true) (atom "EXISTS" true))) (define schema sql_identifier) (atom "." true) (define id sql_identifier)) (list (quote !begin) (list (quote droptable) schema id (if if_exists true false) (quote tx)) 0)) (parser (list (atom "DROP" true) (atom "TABLE" true) (define if_exists (? (atom "IF" true) (atom "EXISTS" true))) (define id sql_identifier)) (list (quote !begin) (list (quote droptable) schema id (if if_exists true false) (quote tx)) 0)) (parser (list (atom "DROP" true) (atom "VIEW" true) (define if_exists (? (atom "IF" true) (atom "EXISTS" true))) (define target (or (parser (list (define schema2 sql_identifier) "." (define id sql_identifier)) (list schema2 id)) (parser (define id sql_identifier) (list nil id))))) (match target (list schema2 id) (begin (define view_schema (coalesce schema2 schema)) (if policy (policy view_schema id true) true) (list (quote drop_sql_view) (list (quote session) "__memcp_tx") view_schema id (if if_exists true false))))) (parser (list (atom "RENAME" true) (atom "TABLE" true) (define oldname sql_identifier) (atom "TO" true) (define newname sql_identifier)) (list (quote begin) (list (quote define) (quote rename_target) (list (quote table) schema false oldname true (quote tx))) (list (quote renametable) (quote rename_target) newname true (list (quote show) (quote rename_target) "identity" (quote tx)) (quote tx)))) (parser (list (atom "SET" true) (atom "SESSION" true) (atom "TRANSACTION" true) (atom "ISOLATION" true) (atom "LEVEL" true) (atom "REPEATABLE" true) (atom "READ" true)) (quote true)) (parser (list (atom "SET" true) (? (atom "SESSION" true)) (or (atom "@@" true) (? "@")) (define key sql_identifier) (or "=" (atom ":=" true)) (atom "DEFAULT" true)) (list (quote !begin) (list (quote session) (toLower key) nil) 0)) (parser (list (atom "SET" true) (? (atom "SESSION" true)) (define vars (* (parser (list (or (atom "@@" true) (? "@")) (define key sql_identifier) (or "=" (atom ":=" true)) (define value sql_expression)) (list (quote session) (toLower key) (sql_set_value value))) ","))) (cons (quote !begin) (append vars 0))) (parser (list (atom "LOCK" true) (or (atom "TABLES" true) (atom "TABLE" true)) (define locks (+ (parser (list (define tbl sql_identifier) (? (atom "AS" true) (define alias sql_identifier)) (define mode sql_lock_table_mode)) (list tbl (not (nil? mode)))) ","))) (list (quote locktables) (cons (quote list) (map locks (lambda (l) (cons (quote list) (list schema (nth l 0) (nth l 1)))))) (quote tx))) (parser (list (atom "UNLOCK" true) (or (atom "TABLES" true) (atom "TABLE" true))) (list (quote unlocktables) (quote tx))) (parser (list (atom "CREATE" true) (atom "UNIQUE" true) (atom "INDEX" true) (define idx sql_identifier) (atom "ON" true) (define tbl (or (parser (list (define schema2 sql_identifier) (atom "." true) (define t sql_identifier)) (list schema2 t)) (parser (define t sql_identifier) (list nil t)))) "(" (define cols (+ sql_index_column ",")) ")" (? (atom "USING" true) (atom "BTREE" true))) (match tbl (list schema2 t) (begin (if policy (policy (coalesce schema2 schema) t true) true) (list (quote createkey) (list (quote table) (coalesce schema2 schema) false t false (quote tx)) idx true (cons (quote list) (sql_storage_column_names (sql_write_column_declarations (coalesce schema2 schema) t planning_session tx) cols true)) (quote tx) (list (quote list) "nulls_not_distinct" false))))) (parser (list (atom "CREATE" true) (atom "INDEX" true) (define idx sql_identifier) (atom "ON" true) (define tbl (or (parser (list (define schema2 sql_identifier) (atom "." true) (define t sql_identifier)) (list schema2 t)) (parser (define t sql_identifier) (list nil t)))) "(" (define cols (+ sql_identifier ",")) ")" (? (atom "USING" true) (atom "BTREE" true))) (match tbl (list schema2 name) (begin (define database (coalesce schema2 schema)) (if policy (policy database name true) true) (define bound (sql_storage_column_names (sql_write_column_declarations database name planning_session tx) cols true)) (list (quote mysql_create_index) (list (quote table) database false name false (quote tx)) idx (cons (quote list) bound) (quote tx))))) (parser (list (atom "CREATE" true) (atom "UNIQUE" true) (atom "INDEX" true) (define idx sql_identifier) (atom "ON" true) (define tbl (or (parser (list (define schema2 sql_identifier) (atom "." true) (define t sql_identifier)) (list schema2 t)) (parser (define t sql_identifier) (list nil t)))) (atom "USING" true) (atom "BTREE" true) "(" (define cols (+ sql_index_column ",")) ")") (match tbl (list schema2 t) (begin (if policy (policy (coalesce schema2 schema) t true) true) (list (quote createkey) (list (quote table) (coalesce schema2 schema) false t false (quote tx)) idx true (cons (quote list) (sql_storage_column_names (sql_write_column_declarations (coalesce schema2 schema) t planning_session tx) cols true)) (quote tx) (list (quote list) "nulls_not_distinct" false))))) (parser (list (atom "DROP" true) (atom "INDEX" true) (define idx sql_identifier) (atom "ON" true) (define target (or (parser (list (define schema2 sql_identifier) "." (define tbl sql_identifier)) (list schema2 tbl)) (parser (define tbl sql_identifier) (list nil tbl))))) (match target (list schema2 tbl) (begin (if policy (policy (coalesce schema2 schema) tbl true) true) (list (quote mysql_drop_index) (list (quote table) (coalesce schema2 schema) false tbl false (quote tx)) idx (quote tx))))) (parser (list (atom "CREATE" true) (atom "TRIGGER" true) (define name sql_identifier) (define timing (or (parser (list (atom "BEFORE" true) (atom "INSERT" true)) "before_insert") (parser (list (atom "AFTER" true) (atom "INSERT" true)) "after_insert") (parser (list (atom "BEFORE" true) (atom "UPDATE" true)) "before_update") (parser (list (atom "AFTER" true) (atom "UPDATE" true)) "after_update") (parser (list (atom "BEFORE" true) (atom "DELETE" true)) "before_delete") (parser (list (atom "AFTER" true) (atom "DELETE" true)) "after_delete"))) (atom "ON" true) (define tbl sql_identifier) (atom "FOR" true) (atom "EACH" true) (atom "ROW" true) (define body sql_trigger_body)) (mysql_trigger_plan schema policy planning_session tx name timing tbl body)) (parser (list (atom "DROP" true) (atom "TRIGGER" true) (define if_exists (? (atom "IF" true) (atom "EXISTS" true))) (define name sql_identifier)) (list (quote !begin) (list (quote droptrigger) schema name (if if_exists true false) (quote tx)) 0)) (parser (list (atom "USE" true) (define db sql_identifier)) (list (quote session) "schema" db)) (parser (list (atom "ANALYZE" true) (atom "TABLE" true) sql_identifier) "ignore") (parser (list (atom "START" true) (atom "ACID" true) (atom "TRANSACTION" true)) (list (quote sql_transaction_begin) (quote session) (quote tx) true)) (parser (list (atom "START" true) (atom "TRANSACTION" true)) (list (quote sql_transaction_begin) (quote session) (quote tx) false)) (parser (list (atom "BEGIN" true)) (list (quote sql_transaction_begin) (quote session) (quote tx) false)) (parser (list (atom "COMMIT" true)) (list (quote sql_transaction_end) (quote session) true)) (parser (list (atom "SAVEPOINT" true) (define name sql_identifier)) (list (quote sql_savepoint) (quote session) (quote tx) (toLower name))) (parser (list (atom "ROLLBACK" true) (atom "TO" true) (? (atom "SAVEPOINT" true)) (define name sql_identifier)) (list (quote sql_rollback_to_savepoint) (quote session) (quote tx) (toLower name))) (parser (list (atom "RELEASE" true) (atom "SAVEPOINT" true) (define name sql_identifier)) (list (quote sql_release_savepoint) (quote session) (toLower name))) (parser (list (atom "ROLLBACK" true) (? (atom "WORK" true))) (list (quote sql_transaction_end) (quote session) false)) "")))
	(define parsed ((parser (define command p) command "^(?:/\\*.*?\\*/|--[^\r\n]*[\r\n]|--[^\r\n]*$|[\r\n\t ]+)+") s))
	(if (if (nil? literal_contracts) false
		(not (equal? (count literal_contracts) (placeholder_counter "n"))))
		(error "SQL literal parameter count mismatch") parsed)
)))

/* Trigger source belongs to its language frontend. Storage only persists the
source and language name, then calls this registered compiler lazily. Keeping
the SQL reconstruction here lets MemCP start without lib/sql-parser.scm when a
different frontend (for example RDF) is used. */
(define sql_trigger_quote_identifier (lambda (id)
	(concat "`" (replace id "`" "``") "`")))
(define sql_trigger_source_timing (lambda (timing)
	(match timing
		"before_insert" "BEFORE INSERT"
		"after_insert" "AFTER INSERT"
		"before_update" "BEFORE UPDATE"
		"after_update" "AFTER UPDATE"
		"before_delete" "BEFORE DELETE"
		"after_delete" "AFTER DELETE"
		_ (error (concat "unsupported SQL trigger timing " timing)))))
(define sql_trigger_semantic_columns (lambda (columns)
	(map (coalesceNil columns '()) (lambda (column)
		(list "Field" (column "Field") "StorageField" (coalesceNil (column "StorageField") (column "Field"))
			"RawType" (column "RawType") "Dimensions" (column "Dimensions")
			"Collation" (column "Collation") "Null" (column "Null") "EnumValues" (column "EnumValues"))))))

(define sql_trigger_semantic_context (lambda (context)
	(list "schema" (context "schema") "table" (context "table") "name" (context "name")
		"timing" (context "timing") "schema_only" (if (context "schema_only") true false)
		"columns" (sql_trigger_semantic_columns (context "columns")))))

(define sql_trigger_source_policy (lambda (context)
	(lambda (schema table write)
		(if (or (not (context "schema_only")) (equal? schema (context "schema"))) true
			(error "replicated trigger may only access its own schema")))))

(define sql_parse_trigger_invocation (lambda (schema input policy planning_session tx) (begin
	(match (json_decode input) '(source context) (begin
		(planning_session "__compile_trigger_source" true)
		(planning_session "__sql_trigger_context" context)
		(define statement (concat "CREATE TRIGGER " (sql_trigger_quote_identifier (context "name")) " "
			(sql_trigger_source_timing (context "timing")) " ON "
			(sql_trigger_quote_identifier (context "table")) " FOR EACH ROW " source))
		(define callback (parse_sql schema statement policy planning_session tx))
		(match callback
			((symbol lambda) _parameters body) body
			_ (error "SQL trigger compiler did not return a callback")))))))

(define sql_trigger_discard_result (lambda (_value) nil))

(define sql_trigger_execute (lambda (source context OLD NEW session tx) (begin
	(define formula (cached_parse sql_trigger_queryplan_cache "sql-trigger"
		(list sql_parse_trigger_invocation (list "exact_guards" true)) (context "schema")
		(json_encode (list source context)) (sql_trigger_source_policy context) "" session false tx))
	(sql_execute_formula session tx formula sql_trigger_discard_result sql_trigger_discard_result (list OLD NEW)))))

/* A native row callback can arrive without a statement transaction.
In that case schema_read would retain no definitions between compilation
and execution. Give that SQL invocation its own autocommit scope. Never
enter another statement or finish a transaction supplied by the caller. */
(define sql_trigger_invoke (lambda (source context OLD NEW session tx)
	(if (nil? tx)
		(with_autocommit (newsession) nil 0 "SQL row trigger" (lambda (implicit)
			(sql_trigger_execute source context OLD NEW session implicit)))
		(sql_trigger_execute source context OLD NEW session tx))))

(define sql_trigger_source_compile (lambda (source context) (begin
	(define semantic_context (sql_trigger_semantic_context context))
	(list (quote quote) (list (quote deferred_trigger)
		(list (quote lambda) (list (quote OLD) (quote NEW) (quote session) (quote tx))
			(list (quote sql_trigger_invoke) source (list (quote quote) semantic_context)
				(quote OLD) (quote NEW) (quote session) (quote tx))))))))
(registertriggerlanguage "sql" sql_trigger_source_compile true)

(define load_sql (lambda (schema stream) (begin
	(define tx nil)
	(set state (newsession))
	(set resultrow print)
	(set session (newsession))
	(define sql_line (lambda (line) (begin
		(match line
			(concat "--" b) /* comment */ false
			(concat "DELIMITER " d "\r\n") /* delimiter change */ (state "delimiter" d)
			(concat "DELIMITER " d "\n") /* delimiter change */ (state "delimiter" d)
			(concat start (eval (state "delimiter")) rest) (begin
				/* command ended -> execute (at max one command per line) */
				(print (concat (state "sql") start))
				(set plan (parse_sql schema (concat (state "sql") start) nil nil))
				(print "SQL execute" plan)
				(eval (sql_queryplan_bind_tx_calls plan))
				(state "sql" rest)
			)
			/* otherwise: append to cache */
			(state "sql" (concat (state "sql") line))
		)
	)))
	(state "delimiter" ";")
	(state "line" sql_line)
	(state "sql" "")
	(load stream (lambda (line) (begin
		((state "line") line)
	)) "\n")
)))
