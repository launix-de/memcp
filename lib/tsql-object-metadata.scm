/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

/* Numeric compatibility identifiers belong to this frontend. Native tables
keep their durable incarnation keys; virtual/declaration slots have separate
lossless namespaces in this same registry, never hash-derived integer IDs. */

(define tsql_object_registry_id sql_object_registry_id)
/* SQL source kinds are frontend declaration facts shared by execution and
catalog reflection. Import this classifier before closing metadata helpers. */
(define tsql_source_module_kind_factory (close_procedure (lambda (profile)
	(lambda (language)
		(if (profile "tsql-procedure" language) "P"
			(profile "tsql-table-function" language) "TF"
			(profile "tsql-inline-table-function" language) "IF"
			(or (profile "tsql-scalar-function" language)
				(profile "tsql-relational-scalar-function" language)) "FN" nil)))))
(define tsql_source_module_kind (close_procedure (tsql_source_module_kind_factory tsql_source_language_profile)))


(define tsql_declaration_identity_key sql_definition_slot_key)

(define tsql_catalog_declaration_id sql_definition_display_id)

(define tsql_adopt_view_definition_identity sql_adopt_view_definition_identity)

(define tsql_module_definition_binding (lambda (tx database name) (begin
	(schema_read tx database)
	(source_definition tx database (toLower name)))))

(define tsql_publish_module_definition (lambda (tx database name language source parameters replace must_exist binding) (begin
	(define existing (cadr binding))
	(define kind (tsql_source_module_kind language))
	(if kind true (error "object is not a supported T-SQL module"))
	(define before_identity (if existing (tsql_module_parameter_identity (existing "parameters")) nil))
	(define before_reference (if existing (tsql_module_parameter_display_reference (existing "parameters")) nil))
	(sql_checked_display_reference kind before_identity before_reference)
	(define identity (if (nil? before_identity) (uuid_v4) before_identity))
	(define reference (if before_identity before_reference
		(sql_capture_definition_display database kind identity (if existing (existing "name") nil))))
	(createprocedure database (toLower name) language source
		(tsql_module_parameters_with_identity parameters identity reference) replace tx must_exist (car binding)))))

(define tsql_adopt_module_definition_identity (lambda (tx database name binding) (begin
	(define existing (cadr binding))
	(if (nil? existing) nil
		(begin
			(define declaration (tsql_module_definition_identity existing))
			(if declaration true (error "object is not a supported T-SQL module"))
			(if (nth declaration 1) declaration (begin
				(tsql_publish_module_definition tx database (existing "name") (existing "language")
					(existing "source") (tsql_module_parameters (existing "parameters")) true true binding)
				(tsql_module_definition_identity (tsql_catalog_module_definition database name tx)))))))))

(define tsql_catalog_module_id_factory (close_procedure ((lambda (tsql_module_parameter_identity tsql_module_parameter_display_reference)
	(lambda (display_id)
		(lambda (database name kind parameters)
			(display_id database kind (tsql_module_parameter_identity parameters) name
				(tsql_module_parameter_display_reference parameters)))))
	tsql_module_parameter_identity tsql_module_parameter_display_reference)))
(define tsql_catalog_module_id (close_procedure (tsql_catalog_module_id_factory tsql_catalog_declaration_id)))
(define tsql_module_definition_identity (lambda (definition)
	(if (nil? definition) nil (begin
		(define kind (tsql_source_module_kind (definition "language")))
		(if kind (begin
			(define identity (tsql_module_parameter_identity (definition "parameters")))
			(list kind identity (definition "name")
				(sql_checked_display_reference kind identity (tsql_module_parameter_display_reference (definition "parameters"))))) nil)))))

(define tsql_catalog_module_definition (lambda (database name tx)
	(find (showprocedures database (toLower name) tx) (lambda (_definition) true) nil)))

(define tsql_legacy_catalog_names '("sysobjects" "syscolumns" "syscomments" "syslogins" "sysdatabases"))
(define tsql_legacy_catalog_name? (close_procedure ((lambda (names)
	(lambda (name) (has? names (toLower name)))) tsql_legacy_catalog_names)))
(define tsql_virtual_catalog_names '("databases" "sysdatabases" "schemas" "objects" "columns" "all_columns" "sysobjects" "syscolumns"
	"database_permissions" "database_principals" "server_principals" "database_role_members"
	"foreign_keys" "key_constraints" "indexes" "check_constraints" "default_constraints" "triggers" "syscomments" "syslogins"))
/* Native metadata consumes passive incarnation data from the actual accepted
namespace. Strong execution/DDL callers keep tsql_native_relation_handle. */
(define tsql_module_description (close_procedure (lambda (database name tx) (describe_procedure tx database (toLower name)))))
(define tsql_native_description_input (close_procedure (lambda (database name tx)
	(describe_table tx database name true))))
(define tsql_native_object_id_factory (close_procedure (lambda (visible describe identity registry)
	(lambda (database name actor tx)
		(if (visible actor database true) (begin
			(define input (describe database name tx))
			(if (nil? input) nil (begin
				(define native_identity (identity input))
				(if (nil? native_identity) (error "stable native relation identity is unavailable")
					(registry database native_identity))))) nil)))))
(define tsql_native_object_id (close_procedure (tsql_native_object_id_factory tsql_metadata_visible? tsql_native_description_input describe_identity tsql_object_registry_id)))
/* These slots identify existing frontend declarations, not fabricated native
incarnations. A dropped/re-added view or same-named constraint in the same containing
native table may reuse its slot; current catalog visibility supplies existence.
The shared registry keeps them disjoint from native UUIDs and virtual catalogs. */
(define tsql_catalog_relation_id_factory (close_procedure (lambda (native_id registry visible)
	(lambda (database name kind actor tx)
		(if (visible actor database true)
			(if (equal? kind "VIEW") (begin
				(define declaration (sql_view_definition_identity tx database name))
				(if declaration (tsql_catalog_declaration_id database "VIEW" (nth declaration 1) (nth declaration 2) (nth declaration 3)) nil))
				(native_id database name actor tx)) nil)))))
(define tsql_catalog_relation_id (close_procedure (tsql_catalog_relation_id_factory tsql_native_object_id tsql_object_registry_id tsql_metadata_visible?)))
(define tsql_catalog_constraint_id_factory (close_procedure (lambda (relation registry visible)
	(lambda (database containing name kind actor tx)
		(if (visible actor database true) (begin
			(define handle (relation database containing tx))
			(if (nil? handle) nil (begin
				(define identity (show handle "identity" tx))
				(if (nil? identity) (error "stable containing relation identity is unavailable")
					(registry database (json_encode (list kind identity name))))))) nil)))))
(define tsql_catalog_constraint_id (close_procedure (tsql_catalog_constraint_id_factory tsql_native_relation_handle tsql_object_registry_id tsql_metadata_visible?)))
/* Metadata addresses contain sysname values, not SQL source tokens. An
unquoted part may contain spaces, hyphens, reserved words or initial digits.
Dots still delimit parts; quotes retain their complete-part/escape contract.
Unquoted trailing spaces are padding, but leading spaces and whitespace after
quoted parts are not silently removed. No SQL identifier grammar is changed.
SQL Server 2022 references: https://dbfiddle.uk/65LLyGfy,
https://dbfiddle.uk/J_4XF8di and https://dbfiddle.uk/twoRgJZT. */
/* Address values are scanned at row execution, where native parser/regexp
objects cannot be captured in a transferable SQL callable. Keep multipart
and delimiter boundaries using plain strings, including doubled quote escapes. */
(define tsql_object_name_parts (close_procedure ((lambda (private_name)
	(lambda (text) (begin
		/* State: byte position, lexical mode, current part, prior parts,
		quoted-part flag, validity. ASCII delimiters preserve UTF-8 bytes. */
		(define state (for (list 0 0 "" '() false true)
			(lambda (position _mode _part _parts _quoted valid)
				(and valid (< position (strlen text))))
			(lambda (position mode part parts quoted valid) (begin
				(define character (substr text position 1))
				(define following (if (< (+ position 1) (strlen text)) (substr text (+ position 1) 1) ""))
				(if (or (equal? mode 2) (equal? mode 3)) (begin
					(define delimiter (if (equal? mode 2) "]" "\""))
					(if (equal? character delimiter)
						(if (equal? following delimiter)
							(list (+ position 2) mode (concat part delimiter) parts quoted true)
							(list (+ position 1) 4 part parts quoted (not (equal? part ""))))
						(list (+ position 1) mode (concat part character) parts quoted true)))
					(equal? character ".")
					(list (+ position 1) 0 "" (append parts (list (if quoted part (sql_rtrim part)) quoted)) false true)
					(equal? mode 4) (list position mode part parts quoted false)
					(and (equal? mode 0) (or (equal? character "[") (equal? character "\"")))
					(list (+ position 1) (if (equal? character "[") 2 3) part parts true true)
					(list (+ position 1) 1 (concat part character) parts false true))))))
		(define mode (nth state 1))
		(define entries (append (nth state 3) (list
			(if (nth state 4) (nth state 2) (sql_rtrim (nth state 2))) (nth state 4))))
		(define valid (and (nth state 5) (not (or (equal? mode 2) (equal? mode 3)))
			(<= (count entries) 3)
			(reduce entries (lambda (valid entry) (begin
				(define name (car entry))
				(and valid (not (private_name name))))) true)))
		(define names (map entries car))
		/* A bare leading dot omits the owner in two parts, or database in
		three parts. Delimited empty names fail the scanner above; whitespace
		before the dot is not a bare omission and must not be discarded. */
		(define omitted_leading (and (equal? (car names) "") (> (strlen text) 0)
			(equal? (substr text 0 1) ".")))
		(if (not valid) (error "invalid object address")
			(equal? (count names) 1)
			(if (equal? (car names) "") (error "invalid object address") (list nil "dbo" (car names)))
			(equal? (count names) 2)
			(if (or (and (equal? (car names) "") (not omitted_leading)) (equal? (cadr names) "")) (error "invalid object address")
				(list nil (if omitted_leading "dbo" (car names)) (cadr names)))
			(if (or (and (equal? (car names) "") (not omitted_leading)) (equal? (nth names 2) "")) (error "invalid object address")
				(list (if omitted_leading nil (car names)) (if (equal? (cadr names) "") "dbo" (cadr names)) (nth names 2)))))))
	sql_private_relation?)))
(define tsql_object_id_value (close_procedure ((lambda (captured_parse_name captured_qualifier captured_native_id captured_view_name captured_registry captured_catalogs captured_module_definition captured_module_kind captured_module_id captured_legacy_name? captured_system_procedure captured_description captured_profile captured_view_identity)
	(lambda (context name kind actor tx options captured_display_id captured_visible)
		(begin
			(define parse_name captured_parse_name)
			(define qualifier captured_qualifier)
			(define visible captured_visible)
			(define registry captured_registry)
			(define describe captured_description)
			(define native_id (captured_native_id visible describe describe_identity registry))
			(define view_name captured_view_name)
			(define catalogs captured_catalogs)
			(define module_definition captured_module_definition)
			(define module_kind (captured_module_kind captured_profile))
			(define module_id (captured_module_id captured_display_id))
			(define legacy_name? captured_legacy_name?)
			(define system_procedure captured_system_procedure)
			(if (nil? name) nil (begin
				(define parts (try (lambda () (parse_name name)) (lambda (_invalid_address) nil)))
				(if (nil? parts) nil (begin
					(define database (database_name (qualifier (car parts) context options) true))
					(define owner (cadr parts))
					(define object (nth parts 2))
					(if (or (nil? database) (not (visible actor database false))) nil
						(equal?? owner "sys")
						(begin
							(define builtin (system_procedure object))
							(if (if builtin (or (nil? kind) (equal?? kind (cadr builtin))) false)
								(registry database (json_encode (list "system-procedure" (car builtin))))
								(and (or (nil? kind) (equal?? kind "V")) (has? catalogs (toLower object)))
								(registry database (concat "catalog:sys." (toLower object))) nil))
						(not (equal?? owner "dbo")) nil
						(begin
							(define native (if (or (nil? kind) (equal?? kind "U"))
								(native_id database object actor tx) nil))
							(if (not (nil? native)) native (begin
								(define view (if (or (nil? kind) (equal?? kind "V"))
									(view_name database object tx) nil))
								(define module (if (or (nil? kind) (equal?? kind "P") (equal?? kind "FN") (equal?? kind "TF") (equal?? kind "IF"))
									(module_definition database object tx) nil))
								(define declared_kind (if (nil? module) nil (module_kind (module "language"))))
								(define builtin (system_procedure object))
								(if (and native (or (nil? kind) (equal?? kind "U"))) native
									(and (not (nil? view)) (or (nil? kind) (equal?? kind "V")))
									(begin
										(define declaration (captured_view_identity tx database view))
										(if declaration (captured_display_id database "VIEW" (nth declaration 1)
											(nth declaration 2) (nth declaration 3)) nil))
									(and (not (nil? declared_kind)) (or (nil? kind) (equal?? kind declared_kind)))
									(module_id database (module "name") declared_kind (module "parameters"))
									(and (or (nil? kind) (equal?? kind "V")) (legacy_name? object))
									(registry database (concat "catalog:sys." (toLower object)))
									(if builtin (or (nil? kind) (equal?? kind (cadr builtin))) false)
									(registry database (json_encode (list "system-procedure" (car builtin))))
									nil))))))))))))
	tsql_object_name_parts tsql_qualifier_database tsql_native_object_id_factory
	tsql_view_name tsql_object_registry_id tsql_virtual_catalog_names
	tsql_module_description
	tsql_source_module_kind_factory tsql_catalog_module_id_factory tsql_legacy_catalog_name? tsql_system_procedure_declaration
	tsql_native_description_input tsql_source_language_profile sql_view_definition_identity)))

/* SQL conversions and result contracts are selected once by the expression
compiler. Runtime lookup receives only plain names, authority and native tx. */
(define tsql_compile_object_id (lambda (context) (lambda (infos) (begin
	(if (equal? (count infos) 2) true (error "OBJECT_ID requires a name and optional type"))
	(define name (sql_info_formula (tsql_convert_value_info (car infos) "NVARCHAR" '(776))))
	(define kind (sql_info_formula (tsql_convert_value_info (cadr infos) "NVARCHAR" '(2))))
	/* sys.objects.type is CHAR(2). Strip only its SQL space padding after
	the declared conversion, without changing the displayed catalog value. */
	/* Publish the same display and visibility functions used by catalog
	projections as explicit operands so the plan shares their bindings. */
	(sql_info (list tsql_object_id_value context name (list tsql_rtrim kind) (tsql_actor_formula) 'tx
		(list 'list "tsql_import_target" (list 'session "tsql_import_target")
			"tsql_import_source" (list 'session "tsql_import_source"))
		tsql_catalog_declaration_id tsql_metadata_visible?) "INT" nil)))))

/* Catalog columns are ordinary logical projections over the native metadata
source. Finite virtual-view declarations describe the schema we actually expose. */
(define tsql_catalog_column_declarations
	(list (list "object_id" "INT" '() false) (list "name" "NVARCHAR" '(128) false)
		(list "column_id" "INT" '() false) (list "graph_type" "INT" '() true)
		(list "default_object_id" "INT" '() false)
		(list "is_nullable" "BIT" '() false) (list "max_length" "SMALLINT" '() true)
		(list "is_rowguidcol" "BIT" '() false)
		(list "is_identity" "BIT" '() false)
		(list "collation_name" "NVARCHAR" '(128) true)
		(list "precision" "TINYINT" '() false) (list "scale" "TINYINT" '() false)))
/* Security catalogs project only the native database-wide authority of the
current authenticated incarnation. They are descriptions, never ACL storage. */
(define tsql_principal_catalog_columns (list
	(list "principal_id" "INT" '() false) (list "name" "NVARCHAR" '(128) false)
	(list "type" "CHAR" '(1) false) (list "type_desc" "NVARCHAR" '(60) false)
	(list "sid" "VARBINARY" '(85) true) (list "is_fixed_role" "BIT" '() false)))
(define tsql_permission_catalog_columns (list
	(list "class" "TINYINT" '() false) (list "class_desc" "NVARCHAR" '(60) false)
	(list "major_id" "INT" '() false) (list "minor_id" "INT" '() false)
	(list "grantee_principal_id" "INT" '() false) (list "grantor_principal_id" "INT" '() false)
	(list "type" "CHAR" '(4) false) (list "permission_name" "NVARCHAR" '(128) false)
	(list "state" "CHAR" '(1) false) (list "state_desc" "NVARCHAR" '(60) false)))
(define tsql_role_member_catalog_columns (list
	(list "role_principal_id" "INT" '() false) (list "member_principal_id" "INT" '() false)))
/* The legacy 28-column login profile has no credential projection. Dates are
the durable SQL-login catalog registration/change times: preexisting accounts
are adopted once, never assigned a fabricated historical native creation date.
Legacy accdate aliases registration time; its old usage-accounting facility is
not implemented. Unknown default database/language/obsolete metrics stay NULL.
SQL2022 types/nullability: https://dbfiddle.uk/84ZBYWWC . Its additional fixed-role
columns are outside this legacy profile; roles follow IS_SRVROLEMEMBER. */
(define tsql_syslogins_catalog_columns (list
	(list "sid" "VARBINARY" '(85) true) (list "status" "SMALLINT" '() true)
	(list "createdate" "DATETIME" '() false) (list "updatedate" "DATETIME" '() false)
	(list "accdate" "DATETIME" '() false)
	(list "totcpu" "INT" '() true) (list "totio" "INT" '() true)
	(list "spacelimit" "INT" '() true) (list "timelimit" "INT" '() true)
	(list "resultlimit" "INT" '() true)
	(list "name" "NVARCHAR" '(128) false) (list "dbname" "NVARCHAR" '(128) true)
	(list "password" "NVARCHAR" '(128) true) (list "language" "NVARCHAR" '(128) true)
	(list "denylogin" "INT" '() true) (list "hasaccess" "INT" '() true)
	(list "isntname" "INT" '() true) (list "isntgroup" "INT" '() true)
	(list "isntuser" "INT" '() true) (list "sysadmin" "INT" '() true)
	(list "securityadmin" "INT" '() true) (list "serveradmin" "INT" '() true)
	(list "setupadmin" "INT" '() true) (list "processadmin" "INT" '() true)
	(list "diskadmin" "INT" '() true) (list "dbcreator" "INT" '() true)
	(list "bulkadmin" "INT" '() true) (list "loginname" "NVARCHAR" '(128) false)))
(define tsql_legacy_catalog_declarations
	(list (list "sysobjects" (list
		(list "name" "NVARCHAR" '(128) false) (list "id" "INT" '() false)
		(list "xtype" "CHAR" '(2) false) (list "type" "CHAR" '(2) false)
		(list "uid" "SMALLINT" '() false) (list "parent_obj" "INT" '() false)))
		(list "syscolumns" (list (list "name" "NVARCHAR" '(128) false)
			(list "id" "INT" '() false) (list "colid" "SMALLINT" '() false)
			(list "cdefault" "INT" '() false)))
		(list "syscomments" (list (list "id" "INT" '() false)
			(list "text" "NVARCHAR" '(4000) true)))
		(list "syslogins" tsql_syslogins_catalog_columns)
		(list "sysdatabases" (list (list "name" "NVARCHAR" '(128) false)
			(list "dbid" "SMALLINT" '() false) (list "sid" "VARBINARY" '(85) true)))))
/* These views expose declaration facts that the native catalog actually owns.
No physical index ordinal/clustered flags, historical trust or generated names
are inferred from acceleration indexes or registry slots. */
(define tsql_constraint_catalog_columns (list
	(list "name" "NVARCHAR" '(128) false) (list "object_id" "INT" '() false)
	(list "parent_object_id" "INT" '() false) (list "schema_id" "INT" '() false)
	(list "type" "CHAR" '(2) false) (list "type_desc" "NVARCHAR" '(60) false)))
(define tsql_constraint_state_catalog_columns (append tsql_constraint_catalog_columns
	(list "is_disabled" "BIT" '() false) (list "is_not_trusted" "BIT" '() false)))
(define tsql_default_catalog_columns (append tsql_constraint_catalog_columns
	(list "parent_column_id" "INT" '() false) (list "definition" "NVARCHAR" '(-1) false)))
(define tsql_index_catalog_columns (list (list "name" "NVARCHAR" '(128) false)
	(list "object_id" "INT" '() false)))
/* Only current declaration facts are represented. The native catalog has no
creation/modification timestamps or replication-trigger profile to invent.
https://learn.microsoft.com/sql/relational-databases/system-catalog-views/sys-triggers-transact-sql */
(define tsql_trigger_catalog_columns (list
	(list "name" "NVARCHAR" '(128) false) (list "object_id" "INT" '() false)
	(list "parent_class" "TINYINT" '() false) (list "parent_class_desc" "NVARCHAR" '(60) false)
	(list "parent_id" "INT" '() false) (list "type" "CHAR" '(2) false)
	(list "type_desc" "NVARCHAR" '(60) false) (list "is_ms_shipped" "BIT" '() false)
	(list "is_disabled" "BIT" '() false) (list "is_instead_of_trigger" "BIT" '() false)))
(define tsql_virtual_catalog_declarations
	(merge (list tsql_legacy_catalog_declarations (list (list "database_permissions" tsql_permission_catalog_columns)
		(list "database_principals" tsql_principal_catalog_columns)
		(list "server_principals" tsql_principal_catalog_columns)
		(list "database_role_members" tsql_role_member_catalog_columns)
		(list "foreign_keys" tsql_constraint_state_catalog_columns)
		/* The native owner exposes the inherited declaration facts. Physical
		index ordinals and generated-name provenance are not fabricated.
		https://learn.microsoft.com/sql/relational-databases/system-catalog-views/sys-key-constraints-transact-sql */
		(list "key_constraints" tsql_constraint_catalog_columns)
		(list "check_constraints" tsql_constraint_state_catalog_columns)
		(list "default_constraints" tsql_default_catalog_columns)
		(list "indexes" tsql_index_catalog_columns)
		(list "triggers" tsql_trigger_catalog_columns)
		(list "columns" tsql_catalog_column_declarations)
		(list "all_columns" tsql_catalog_column_declarations)
		(list "schemas" (list (list "name" "NVARCHAR" '(128) false)
			(list "schema_id" "INT" '() false)))
		(list "objects" (list (list "name" "NVARCHAR" '(128) false)
			(list "type" "CHAR" '(2) false) (list "type_desc" "NVARCHAR" '(60) false)
			(list "object_id" "INT" '() false) (list "parent_object_id" "INT" '() false)
			(list "schema_id" "INT" '() false) (list "is_ms_shipped" "BIT" '() false)
			(list "modify_date" "DATETIME" '() true)))
		(list "databases" (list (list "name" "NVARCHAR" '(128) false)
			(list "database_id" "INT" '() false) (list "is_auto_close_on" "BIT" '() false)
			(list "is_auto_shrink_on" "BIT" '() false) (list "recovery_model_desc" "NVARCHAR" '(60) false)
			(list "is_trustworthy_on" "BIT" '() false) (list "owner_sid" "VARBINARY" '(85) true)))))))

/* Every raw object UNION branch has this same published SQL row contract.
Attach it before set alignment, rather than asking a generic callable's native
carrier to infer a SQL return type. */
(define tsql_catalog_object_columns (cadr (find tsql_virtual_catalog_declarations (lambda (catalog)
	(equal? (car catalog) "objects")) nil)))
/* Internal selection names mirror the public sysname contract; these are
compile-time declarations, never metadata rows or runtime-value inference.
The structured __column packet deliberately remains private declaration data. */
(define tsql_catalog_native_context_columns (list
	(list "__database" "NVARCHAR" '(128) false)
	(list "__table" "NVARCHAR" '(128) true)
	(list "__catalog" "NVARCHAR" '(128) true)
	(list "__parent_name" "NVARCHAR" '(128) false)
	(list "__name" "NVARCHAR" '(128) true)
	(list "__ordinal" "BIGINT" '() false)
	(list "__is_disabled" "BIT" '() false)
	(list "__is_not_trusted" "BIT" '() false)
	(list "__timing" "NVARCHAR" '(-1) true)))
/* A fixed declaration domain uses the common literal-row producer. Filters,
joins and aggregation remain ordinary relational planning operations. */
(define tsql_catalog_schemas_query (lambda (database) (begin
	(define alias "__tsql_schemas")
	(define column (lambda (name) (list 'get_column alias false name false)))
	(make_query_block database
		(list (list alias database (list 'literal-rows '("name" "schema_id")
			(map tsql_schema_names (lambda (schema)
				(list "name" (car schema) "schema_id" (cadr schema))))) false nil nil))
		(list "name" (list 'sql_type_expr (column "name") (list "NVARCHAR" '(128)) '("utf8mb4_general_ci" 2))
			"schema_id" (list 'sql_type_expr (column "schema_id") "INT" nil))
		(list tsql_metadata_visible? (tsql_actor_formula) database false)
		nil nil nil nil nil '() '() (list (list 'fresh_invocation true))))))
/* Folded defaults retain a native declared type and value; contextual defaults
retain their actual SQL source. Render a semantically equivalent T-SQL literal
from that declaration, never a procedure printer or runtime SQL type guess.
Unnamed native defaults have no durable SQL Server-generated name and are not
represented as fabricated named objects in this declaration profile. */
(define tsql_catalog_default_definition (close_procedure ((lambda (tsql_temporal_quantize empty_list?)
	(lambda (column) (begin
		(define source (column "DefaultExpression"))
		(define value (column "Default"))
		(define type (toUpper (column "RawType")))
		/* The native UUID generator is an inert marker, not SQL source. Its
		catalog spelling must be callable when replayed; deferred SQL stays exact. */
		(if (and (equal?? source "NEWID") (identical? (column "DefaultDeferred") false)) "NEWID()"
			(not (equal? source "")) source
			(nil? value) "NULL"
			(has? '("CHAR" "VARCHAR" "TEXT" "NCHAR" "NVARCHAR" "NTEXT" "UNIQUEIDENTIFIER") type)
			(concat (if (has? '("NCHAR" "NVARCHAR" "NTEXT") type) "N" "") "'" (replace value "'" "''") "'")
			(has? '("BOOL" "BOOLEAN" "BIT") type) (if value "1" "0")
			(has? '("INT" "INTEGER" "BIGINT" "SMALLINT" "TINYINT" "DECIMAL" "NUMERIC" "MONEY" "SMALLMONEY" "REAL" "FLOAT" "DOUBLE") type)
			(concat value)
			(has? '("BINARY" "VARBINARY" "IMAGE") type) (concat "0x" (bin2hex value))
			(has? '("DATE" "DATETIME" "SMALLDATETIME" "DATETIME2" "TIME" "DATETIMEOFFSET") type) (begin
				/* ISO literals are independent of LANGUAGE/DATEFORMAT. Precision
				comes from the persisted declaration, not the native value's tag.
				https://learn.microsoft.com/sql/t-sql/data-types/datetime2-transact-sql
				https://learn.microsoft.com/sql/t-sql/data-types/datetimeoffset-transact-sql */
				(define value (if (equal? type "DATETIME")
					(tsql_temporal_quantize value 300 -6847804800) value))
				(define parts (date_parts value))
				(define dimensions (coalesceNil (column "Dimensions") '()))
				(define digits (if (has? '("DATE" "SMALLDATETIME") type) 0
					(equal? type "DATETIME") 3
					(if (empty_list? dimensions) 7 (car dimensions))))
				/* The native date zone is a registry ID, not an offset in minutes.
				Until its existing registry supports lookup, do not invent an offset. */
				(if (and (equal? type "DATETIMEOFFSET") (not (equal? (nth parts 2) 0)))
					(error "folded DATETIMEOFFSET DEFAULT requires native zone lookup") true)
				(define nanos (cadr parts))
				(define nanos (if (equal? type "DATETIME")
					(* 1000000 (intdiv (+ nanos 500000) 1000000)) nanos))
				(define fraction (if (equal? digits 0) "" (concat "."
					(substr (concat (string_repeat "0" (- 9 (strlen (string nanos)))) nanos) 0 digits))))
				(concat "'" (format_date value (if (equal? type "DATE") "%Y-%m-%d"
					(equal? type "TIME") "%H:%i:%s" "%Y-%m-%dT%H:%i:%s"))
					fraction (if (equal? type "DATETIMEOFFSET") "+00:00" "") "'"))
			(error "unsupported folded DEFAULT catalog declaration: " type)))))
	tsql_temporal_quantize empty_list?)))
/* This compatibility profile exposes single-piece DEFAULT definitions.
Long source/module text needs the documented colid chunk producer, not silent
truncation or invented text. The normal DEFAULT catalog remains NVARCHAR(MAX).
https://learn.microsoft.com/sql/relational-databases/system-compatibility-views/sys-syscomments-transact-sql */
(define tsql_catalog_default_comment (close_procedure (lambda (definition)
	(if (<= (utf16_length definition) 4000) definition
		(error "syscomments multi-piece definition requires a source chunk producer")))))
(define tsql_catalog_default_field_factory (close_procedure (lambda (visible relation identity definition)
	(lambda (database containing name field actor tx)
		(if (visible actor database true) (begin
			(define handle (relation database containing tx))
			(define column (if (nil? handle) nil (show handle "column" name false tx)))
			(define declared (if (nil? column) nil (column "DefaultName")))
			(if (or (nil? declared) (equal? declared ""))
				(if (equal? field "id") 0 nil)
				(equal? field "name") declared
				(equal? field "id") (identity database containing declared "default" actor tx)
				(equal? field "definition") (definition column)
				(error "unknown DEFAULT catalog field"))) nil)))))
(define tsql_catalog_default_field (close_procedure (tsql_catalog_default_field_factory tsql_metadata_visible? tsql_native_relation_handle tsql_catalog_constraint_id tsql_catalog_default_definition)))
/* Pure declaration projection is shared by virtual column layouts. Native
catalog rows below remain ordinary relational sources. */
(define tsql_catalog_column_metadata (close_procedure ((lambda (sql_text_type?) (lambda (column) (list
	"Field" (car column) "RawType" (cadr column) "Dimensions" (nth column 2) "Null" (nth column 3)
	"Collation" (if (sql_text_type? (cadr column)) "utf8mb4_general_ci" nil)))) sql_text_type?)))

/* Native catalog rows remain relational throughout binding, filtering, joins
and aggregation. These builders own only SQL Server names, types and stable
compatibility IDs; no SHOW enumeration or invocation-sized row list is built. */
(define tsql_catalog_native_column (close_procedure (lambda (name typ dimensions nullable value expression deferred properties collation identity scalar_version)
	(list "Field" name "RawType" typ "Dimensions" dimensions "Null" nullable
		"Default" (catalog_scalar_value value scalar_version)
		"DefaultExpression" (coalesceNil expression "") "DefaultDeferred" (coalesceNil deferred false)
		"Properties" (if (nil? properties) '() (json_decode_scmer properties))
		"Collation" collation "Extra" (if identity "auto_increment" "")))))
(define tsql_catalog_native_length (close_procedure ((lambda (length)
	(lambda (column) (begin
		(define value (length column))
		(if (nil? value) nil (and (>= value -1) (<= value 32767)) value nil)))) tsql_declared_byte_length)))
/* sys.columns describes the declaration even when the relation is empty.
Use only native type and dimensions so no scalar default needs decoding.
https://learn.microsoft.com/en-us/sql/relational-databases/system-catalog-views/sys-columns-transact-sql */
(define tsql_catalog_type_dimension (close_procedure ((lambda (empty_list? float_class)
	(lambda (raw dimensions scale_requested) (begin
		(define type (toUpper raw))
		(define dims (coalesceNil dimensions '()))
		(if (has? '("DECIMAL" "NUMERIC") type)
			(if scale_requested (if (< (count dims) 2) 0 (cadr dims)) (if (empty_list? dims) 18 (car dims)))
			(has? '("TIME" "DATETIME2" "DATETIMEOFFSET") type) (begin
				(define scale (if (empty_list? dims) 7 (car dims)))
				(if scale_requested scale
					(+ (match type "TIME" 8 "DATETIMEOFFSET" 26 _ 19) (if (> scale 0) (+ scale 1) 0))))
			scale_requested (match type "MONEY" 4 "SMALLMONEY" 4 "DATETIME" 3 _ 0)
			(match type
				"BIT" 1 "BOOLEAN" 1 "TINYINT" 3 "SMALLINT" 5 "INT" 10 "INTEGER" 10 "BIGINT" 19
				"REAL" 24 "FLOAT" (coalesceNil (float_class dims) 0) "DOUBLE" 53
				"MONEY" 19 "SMALLMONEY" 10 "DATE" 10 "SMALLDATETIME" 16 "DATETIME" 23 _ 0)))))
	empty_list? tsql_float_precision_class)))
(define tsql_catalog_native_rowguid (close_procedure (lambda (column)
	(coalesceNil (get_assoc (column "Properties") "tsql.rowguidcol" nil) false))))
(define tsql_catalog_native_source (lambda (alias name)
	(sql_catalog_backing_source (list alias "system_schema" name false nil nil)
		/* Constraint parents and permission lookups use the same physical
		identity fields. Do not expand an internal star for every UNION arm. */
		(match name
			"tables" '("schema_name" "storage_name" "visible_name" "runtime_identity")
			"procedures" '("schema_name" "name" "language" "parameters")
			"keys" '("schema_name" "table_name" "ordinal" "id" "constraint_name")
			"foreign_keys" '("schema_name" "table_name" "ordinal" "id" "tbl1" "disabled" "untrusted")
			"checks" '("schema_name" "table_name" "ordinal" "id" "disabled" "not_trusted")
			"triggers" '("schema_name" "table_name" "ordinal" "name" "language" "disabled" "timing")
			"databases" '("schema_name" "incarnation")
			_ nil))))
(define tsql_catalog_native_col (lambda (alias name)
	(list 'get_column alias false name false)))
(define tsql_catalog_native_same (lambda (left right name)
	(list 'equal? (tsql_catalog_native_col left name) (tsql_catalog_native_col right name))))
(define tsql_catalog_native_parent (lambda (alias)
	(list 'and (tsql_catalog_native_same alias "catalog_parent" "schema_name")
		(list 'equal? (tsql_catalog_native_col alias "table_name")
			(tsql_catalog_native_col "catalog_parent" "storage_name")))))
(define tsql_catalog_native_identity (lambda (database identity)
	(list tsql_object_registry_id database identity)))
(define tsql_catalog_native_constraint_identity (lambda (database identity name kind)
	(tsql_catalog_native_identity database (list 'json_encode (list 'list kind identity name)))))
(define tsql_catalog_native_query (lambda (database sources fields condition columns)
	(begin
		/* SQL set/conditional typing sees each branch before its enclosing
		public projection. Preserve every declared producer type at this boundary;
		unknown internal data stays internal, with no general ANY conversion. */
		(define declarations (merge (list columns tsql_catalog_native_context_columns)))
		(define typed_fields (map_assoc fields (lambda (name expression) (begin
			(define declaration (find declarations (lambda (column)
				(equal? (car column) name)) nil))
			(if (nil? declaration) expression
				(cadr (tsql_catalog_typed_fields (list declaration) (list expression))))))))
		(make_query_block (coalesceNil database "system") sources typed_fields condition
			nil nil nil nil nil '() '() (list (list 'fresh_invocation true))))))
(define tsql_catalog_native_visible (lambda (database schema name)
	(list 'and (if (nil? database) true (list 'equal?? schema database))
		(list tsql_metadata_visible? (tsql_actor_formula) schema true)
		(list 'not (list internal_column_name? name)))))
(define tsql_catalog_native_object_fields (lambda (name kind description identity parent schema)
	(list "name" name "type" kind "type_desc" description "object_id" identity
		"parent_object_id" parent "schema_id" 1 "is_ms_shipped" false "modify_date" nil "__database" schema "__table" name "__catalog" nil)))
(define tsql_catalog_native_views (lambda (database) (begin
	(define col tsql_catalog_native_col)
	(define view_schema (col "v" "database"))
	(define view_name (col "v" "name"))
	(tsql_catalog_native_query database (list (sql_catalog_backing_source (list "v" "system" "views" false nil nil) (list "database" "name" "definition_id" "display_allocator" "display_database" "display_key")))
		(tsql_catalog_native_object_fields view_name "V" "VIEW"
			(list tsql_catalog_declaration_id view_schema "VIEW" (col "v" "definition_id") view_name
				(list sql_view_display_reference (col "v" "display_allocator") (col "v" "display_database") (col "v" "display_key"))) 0 view_schema)
		(tsql_catalog_native_visible database view_schema view_name) tsql_catalog_object_columns))))
/* Keep each object family as a typed native producer. A scalar name
lookup needs only the public name and current identity of each object. */
(define tsql_catalog_native_tables (lambda (database) (begin
	(define col tsql_catalog_native_col)
	(define table_schema (col "t" "schema_name"))
	(define table_name (col "t" "visible_name"))
	(tsql_catalog_native_query database (list (tsql_catalog_native_source "t" "tables"))
		(tsql_catalog_native_object_fields table_name "U" "USER_TABLE"
			(tsql_catalog_native_identity table_schema (col "t" "runtime_identity")) 0 table_schema)
		(tsql_catalog_native_visible database table_schema table_name) tsql_catalog_object_columns))))
(define tsql_catalog_native_object_branches (lambda (database) (begin
	(define col tsql_catalog_native_col)
	(define native (tsql_catalog_native_tables database))
	(define views (tsql_catalog_native_views database))
	(define module_schema (col "p" "schema_name"))
	(define module_name (col "p" "name"))
	(define module_kind (list tsql_source_module_kind (col "p" "language")))
	(define modules (tsql_catalog_native_query database (list (tsql_catalog_native_source "p" "procedures"))
		(tsql_catalog_native_object_fields module_name module_kind
			(list 'if (list 'equal? module_kind "P") "SQL_STORED_PROCEDURE"
				(list 'equal? module_kind "TF") "SQL_TABLE_VALUED_FUNCTION"
				(list 'equal? module_kind "IF") "SQL_INLINE_TABLE_VALUED_FUNCTION" "SQL_SCALAR_FUNCTION")
			(list 'if (list 'nil? module_kind) nil
				(list tsql_catalog_declaration_id module_schema module_kind
					(list tsql_module_catalog_parameter_identity (col "p" "parameters")) module_name
					(list tsql_module_catalog_parameter_display_reference (col "p" "parameters")))) 0 module_schema)
		(list 'and (tsql_catalog_native_visible database module_schema module_name) (list 'not (list 'nil? module_kind))) tsql_catalog_object_columns))
	(merge (list (list native views modules)
		(map '("key_constraints" "foreign_keys" "check_constraints" "defaults" "triggers")
			(lambda (family) (tsql_catalog_native_constraint_objects database family false))))))))
(define tsql_catalog_object_projection (lambda (rows names) (begin
	(define fields (qb_fields rows))
	(define projection (merge (map names (lambda (name) (list name
		(get_assoc fields (if (and (equal? name "__table") (not (nil? (get_assoc fields "__parent_name" nil))))
			"__parent_name" name) nil))))))
	(make_query_block (qb_schema rows) (qb_sources rows) projection (qb_where rows)
		nil nil nil nil nil '() '() (qb_facts rows)))))
/* Each branch checks visibility and resolves identities before set alignment.
Carry only the fields read by the public or legacy projection across the UNION. */
(define tsql_catalog_native_objects (lambda (database names)
	(make_union_block 'all (map (tsql_catalog_native_object_branches database)
		(lambda (branch) (tsql_catalog_object_projection branch names)))
		nil nil nil '())))
/* The positive logical-index/key link distinguishes standalone UNIQUE INDEX
from a PRIMARY/UNIQUE constraint. Unrelated same-spelled legacy keys remain
constraints unless the actual logical directory owns their enforcing key. */

(define tsql_catalog_native_constraint_objects (lambda (database family details) (begin
	(define col tsql_catalog_native_col)
	(define alias "catalog_declaration")
	(define relation (match family "key_constraints" "keys" "defaults" "columns" "check_constraints" "checks" _ family))
	(define schema (col alias "schema_name"))
	(define name (match family
		"key_constraints" (list sql_catalog_constraint_name (col alias "constraint_name") (col alias "id"))
		"defaults" (col alias "default_name") "triggers" (col alias "name") _ (col alias "id")))
	(define primary (list 'equal? (col alias "id") "PRIMARY"))
	(define kind (match family "key_constraints" (list 'if primary "PK" "UQ")
		"foreign_keys" "F" "check_constraints" "C" "defaults" "D" "triggers" "TR"))
	(define description (match family
		"key_constraints" (list 'if primary "PRIMARY_KEY_CONSTRAINT" "UNIQUE_CONSTRAINT")
		"foreign_keys" "FOREIGN_KEY_CONSTRAINT" "check_constraints" "CHECK_CONSTRAINT"
		"defaults" "DEFAULT_CONSTRAINT" "triggers" "SQL_TRIGGER"))
	(define identity_kind (match family "key_constraints" (list 'if primary "primary" "unique")
		"foreign_keys" "foreign" "check_constraints" "check" "defaults" "default" "triggers" "trigger"))
	(define parent_identity (col "catalog_parent" "runtime_identity"))
	(define id (tsql_catalog_native_constraint_identity schema parent_identity name identity_kind))
	(define parent (tsql_catalog_native_identity schema parent_identity))
	(define valid (match family
		"key_constraints" (list 'not (sql_catalog_standalone_key alias))
		"foreign_keys" (list 'equal? (col alias "table_name") (col alias "tbl1"))
		"defaults" (list 'and (list 'not (list 'nil? name)) (list 'not (list 'equal? name "")))
		"triggers" (list 'not (list 'nil? (list tsql_source_language_profile "tsql-statement" (col alias "language")))) _ true))
	/* Identity lookups need the parent and the constraint name, but no
	column definition. Keep the full declaration for the detail catalogs. */
	(define source (if (and (not details) (equal? family "defaults"))
		(sql_catalog_backing_source (list alias "system_schema" relation false nil nil)
			'("schema_name" "table_name" "default_name"))
		(tsql_catalog_native_source alias relation)))
	(tsql_catalog_native_query database
		(list source (tsql_catalog_native_source "catalog_parent" "tables"))
		(merge (list (tsql_catalog_native_object_fields name kind description id parent schema)
			(list "__parent_name" (col "catalog_parent" "visible_name"))
			(if details
				(list "__ordinal" (col alias "ordinal")
					"__is_disabled" (if (has? '("foreign_keys" "triggers") family) (list 'coalesceNil (col alias "disabled") false)
						(equal? family "check_constraints") (col alias "disabled") false)
					"__is_not_trusted" (if (equal? family "foreign_keys") (list 'coalesceNil (col alias "untrusted") false)
						(equal? family "check_constraints") (col alias "not_trusted") false)
					"__timing" (if (equal? family "triggers") (col alias "timing") nil)
					"__column" (if (equal? family "defaults") (tsql_catalog_native_column_expr alias) nil))
				'())))
		(list 'and (tsql_catalog_native_parent alias)
			(tsql_catalog_native_visible database schema name)
			(list 'not (list internal_column_name? (col "catalog_parent" "visible_name"))) valid) tsql_catalog_object_columns))))
(define tsql_catalog_native_column_expr (lambda (alias) (begin
	(define col (lambda (name) (tsql_catalog_native_col alias name)))
	(list tsql_catalog_native_column (col "visible_name") (col "typ") (col "typdimensions")
		(col "allow_null") (col "default") (col "default_expression") (col "default_deferred")
		(col "declaration_properties") (col "collation") (col "auto_increment") (col "scmer_value_version")))))
/* Keep both columns of the unique alias key visible to the ordinary
left join optimizer. Native types have no alias lookup key. */
(define tsql_catalog_alias_key (close_procedure ((lambda (parts)
	(lambda (database type)
		(if (equal? (substr type 0 1) "[") (begin
			(define address (parts type))
			(if (and (equal? database (car address)) (equal? "dbo" (cadr address)))
				(nth address 2) nil)) nil))) tsql_object_name_parts)))
(define tsql_catalog_native_columns (lambda (database include_system) (begin
	(define col tsql_catalog_native_col)
	(define schema (col "c" "schema_name"))
	(define name (col "c" "visible_name"))
	(define identity (col "catalog_parent" "runtime_identity"))
	/* Alias declarations are ordinary catalog inputs. Join on the canonical
	database-qualified spelling used when creating the column. */
	(define types (sql_catalog_backing_source (list "a" "system" "tsql_types" false nil nil)
		(list "database" "name" "base_type")))
	(define base (list 'coalesceNil (col "a" "base_type") (col "c" "typ")))
	(define metadata (list 'list "RawType" base "Dimensions" (col "c" "typdimensions")))
	(define native_column (tsql_catalog_native_column_expr "c"))
	(define default_name (col "c" "default_name"))
	(define default_id (list 'if (list 'or (list 'nil? default_name) (list 'equal? default_name "")) 0
		(tsql_catalog_native_constraint_identity schema identity default_name "default")))
	(define native (tsql_catalog_native_query database
		(list (tsql_catalog_native_source "c" "columns") (tsql_catalog_native_source "catalog_parent" "tables")
			(list "a" "system" (source_relation types) true
				(list 'and (list 'equal? schema (col "a" "database"))
					(list 'equal? (col "a" "name") (list tsql_catalog_alias_key schema (col "c" "typ")))) nil))
		(list "object_id" (tsql_catalog_native_identity schema identity) "name" name
			"column_id" (list '+ (col "c" "ordinal") 1) "graph_type" nil "default_object_id" default_id
			"is_nullable" (col "c" "allow_null") "max_length" (list tsql_catalog_native_length metadata)
			"is_rowguidcol" (list tsql_catalog_native_rowguid native_column)
			"is_identity" (col "c" "auto_increment") "collation_name" (list info_schema_column_collation native_column)
			"precision" (list tsql_catalog_type_dimension base (col "c" "typdimensions") false)
			"scale" (list tsql_catalog_type_dimension base (col "c" "typdimensions") true)
			"__database" schema "__table" (col "catalog_parent" "visible_name") "__catalog" nil)
		(list 'and (tsql_catalog_native_parent "c")
			(tsql_catalog_native_visible database schema (col "catalog_parent" "visible_name"))
			(list 'not (list internal_column_name? name))) tsql_catalog_column_declarations))
	(if include_system (make_union_block 'all (list native (tsql_catalog_native_virtual_columns database)) nil nil nil '()) native))))
/* Only the fixed frontend declarations determine these values. Project
their SQL metadata once, without embedding a second descriptor in every
literal row. Database visibility and native columns remain query inputs. */
(define tsql_virtual_column_rows
	(merge (map tsql_virtual_catalog_declarations (lambda (catalog)
		(mapIndex (cadr catalog) (lambda (index column) (begin
			(define metadata (tsql_catalog_column_metadata column))
			(list "catalog" (car catalog) "name" (car column) "attributes"
				(list (+ index 1) (nth column 3) (tsql_catalog_native_length metadata)
					(info_schema_column_collation metadata)
					(tsql_catalog_type_dimension (cadr column) (nth column 2) false)
					(tsql_catalog_type_dimension (cadr column) (nth column 2) true))))))))))
(define tsql_catalog_native_virtual_columns (lambda (database) (begin
	(define col tsql_catalog_native_col)
	(define schema (col "d" "schema_name"))
	(define attribute (lambda (index) (list 'nth (col "v" "attributes") index)))
	(tsql_catalog_native_query database
		(list (tsql_catalog_native_source "d" "databases")
			(list "v" "system" (list 'literal-rows '("catalog" "name" "attributes") tsql_virtual_column_rows) false nil nil))
		(list "object_id" (tsql_catalog_native_identity schema (list 'concat "catalog:sys." (col "v" "catalog")))
			"name" (col "v" "name") "column_id" (attribute 0) "graph_type" nil "default_object_id" 0
			"is_nullable" (attribute 1) "max_length" (attribute 2)
			"is_rowguidcol" false "is_identity" false "collation_name" (attribute 3)
			"precision" (attribute 4) "scale" (attribute 5)
			"__database" schema "__table" (col "v" "catalog") "__catalog" (col "v" "catalog"))
		(tsql_catalog_native_visible database schema (col "v" "name")) tsql_catalog_column_declarations))))
/* Each view contributes its bound projection declarations. The live
view source owns visibility and object identity just as in sys.objects. */
(define tsql_catalog_view_columns (lambda (database accepts policy planning tx) (begin
	(define matching (lambda (views) (filter views
		(lambda (entry) (and (not (internal_column_name? (car entry))) (accepts (car entry)))))))
	(define visible (tsql_metadata_views database nil false tx))
	/* An empty selection consumes only the visible view names. Recheck that
	catalog input on reuse. A real projection still requires the definition
	lease and a fresh selection after admission. */
	(define entries (if (empty_list? (matching visible)) (begin
		(if (nil? planning) true
			(planner_record_guard_condition
				(list 'expression_equal? (list 'tsql_metadata_views database nil false 'tx) (list 'quote visible))
				planning "semantic"))
		'()) (begin
			(sql_guard_schema_definition database tx planning)
			(matching (tsql_metadata_views database nil false tx)))))
	(define scope (sql_view_declaration_scope planning))
	(define declarations (merge (map entries (lambda (entry)
		(mapIndex (tsql_metadata_view_columns database (car entry) policy scope tx)
			(lambda (i column) (list "owner" (car entry) "name" (column "Field")
				"ordinal" (+ i 1) "nullable" (column "Null") "width" (tsql_catalog_native_length column)
				"precision" (tsql_catalog_type_dimension (column "RawType") (column "Dimensions") false)
				"scale" (tsql_catalog_type_dimension (column "RawType") (column "Dimensions") true)
				"collation" (info_schema_column_collation column))))))))
	(if (empty_list? declarations) nil (begin
		(define col tsql_catalog_native_col)
		(define views (tsql_catalog_native_query database
			(list (list "o" database (tsql_catalog_native_views database) false nil nil)
				(list "c" database (list 'literal-rows '("owner" "name" "ordinal" "nullable" "width" "precision" "scale" "collation") declarations) false nil nil))
			(list "object_id" (col "o" "object_id") "name" (col "c" "name")
				"column_id" (col "c" "ordinal") "graph_type" nil "default_object_id" 0
				"is_nullable" (col "c" "nullable") "max_length" (col "c" "width")
				"is_rowguidcol" false "is_identity" false "collation_name" (col "c" "collation")
				"precision" (col "c" "precision") "scale" (col "c" "scale")
				"__database" (col "o" "__database") "__table" (col "o" "name") "__catalog" nil)
			(list 'equal? (col "o" "name") (col "c" "owner")) tsql_catalog_column_declarations))
		views)))))

(define tsql_catalog_native_lookup_objects (lambda (database names) (begin
	(define col tsql_catalog_native_col)
	(define schema (col "d" "schema_name"))
	(define virtual (tsql_catalog_native_query database
		(list (tsql_catalog_native_source "d" "databases")
			(list "v" "system" (list 'literal-rows '("name")
				(map tsql_virtual_catalog_names (lambda (name) (list "name" name)))) false nil nil))
		(list "name" (col "v" "name") "object_id" (tsql_catalog_native_identity schema (list 'concat "catalog:sys." (col "v" "name")))
			"type" "V" "is_ms_shipped" true "__database" schema "__table" (col "v" "name") "__catalog" (col "v" "name"))
		(tsql_catalog_native_visible database schema (col "v" "name")) tsql_catalog_object_columns))
	(make_union_block 'all (map (append (tsql_catalog_native_object_branches database) virtual)
		(lambda (branch) (tsql_catalog_object_projection branch names))) nil nil nil '()))))
(define tsql_catalog_native_indexes (lambda (database) (begin
	(define col tsql_catalog_native_col)
	(define indexes (tsql_catalog_native_query database
		(list (tsql_catalog_native_source "i" "logical_indexes") (tsql_catalog_native_source "catalog_parent" "tables"))
		(list "name" (col "i" "name") "object_id" (tsql_catalog_native_identity (col "i" "schema_name") (col "catalog_parent" "runtime_identity"))
			"__database" (col "i" "schema_name") "__table" (col "catalog_parent" "visible_name") "__catalog" nil)
		(list 'and (tsql_catalog_native_parent "i")
			(tsql_catalog_native_visible database (col "i" "schema_name") (col "catalog_parent" "visible_name"))) tsql_index_catalog_columns))
	(define keys (tsql_catalog_native_query database
		(list (list "k" (coalesceNil database "system") (tsql_catalog_native_constraint_objects database "key_constraints" false) false nil nil))
		(list "name" (col "k" "name") "object_id" (col "k" "parent_object_id") "__database" (col "k" "__database") "__table" (col "k" "__parent_name") "__catalog" nil) true tsql_index_catalog_columns))
	(make_union_block 'all (list keys indexes) nil nil nil '()))))
(define tsql_catalog_legacy_projection (lambda (database family rows) (begin
	(define col tsql_catalog_native_col)
	(define legacy_objects (equal? family "sysobjects"))
	(tsql_catalog_native_query database (list (list "m" (coalesceNil database "system") rows false nil nil))
		(if legacy_objects (list "name" (col "m" "name") "id" (col "m" "object_id") "xtype" (col "m" "type")
			"type" (list 'if (list 'has? (list 'quote '("PK" "UQ")) (col "m" "type")) "K" (col "m" "type"))
			"uid" 1 "parent_obj" (col "m" "parent_object_id"))
			(list "name" (col "m" "name") "id" (col "m" "object_id") "colid" (col "m" "column_id") "cdefault" (col "m" "default_object_id"))) true (cadr (find tsql_legacy_catalog_declarations
			(lambda (catalog) (equal? (car catalog) family)) nil))))))
(define tsql_catalog_native_family (lambda (database family) (begin
	(define col tsql_catalog_native_col)
	(if (equal? family "objects") (tsql_catalog_native_objects database (map tsql_catalog_object_columns car))
		(equal? family "lookup_objects") (tsql_catalog_native_lookup_objects database
			'("name" "object_id" "type" "is_ms_shipped" "__database" "__table" "__catalog"))
		(has? '("columns" "all_columns") family) (tsql_catalog_native_columns database (equal? family "all_columns"))
		(equal? family "indexes") (tsql_catalog_native_indexes database)
		(equal? family "constraints") (make_union_block 'all (list
			(tsql_catalog_native_family database "foreign_keys") (tsql_catalog_native_family database "check_constraints")) nil nil nil '())
		(has? '("defaults" "triggers" "foreign_keys" "check_constraints" "key_constraints" "syscomments") family) (begin
			(define rows (tsql_catalog_native_constraint_objects database
				(if (equal? family "syscomments") "defaults" family) true))
			(define column (lambda (name) (col "m" name)))
			(define fields (match family
				"syscomments" (list "id" (column "object_id") "text" (list tsql_catalog_default_comment (list tsql_catalog_default_definition (column "__column")))
					"__database" (column "__database") "__table" (column "__parent_name") "__catalog" nil "__name" (column "name"))
				"triggers" (list "name" (column "name") "object_id" (column "object_id") "parent_class" 1
					"parent_class_desc" "OBJECT_OR_COLUMN" "parent_id" (column "parent_object_id") "type" "TR"
					"type_desc" "SQL_TRIGGER" "is_ms_shipped" false "is_disabled" (column "__is_disabled")
					"is_instead_of_trigger" (list 'equal? (column "__timing") "replace_statement") "__database" (column "__database") "__table" (column "__parent_name") "__catalog" nil)
				_ (merge (list (merge (map '("name" "object_id" "parent_object_id" "schema_id" "type" "type_desc")
					(lambda (name) (list name (column name)))))
					(if (equal? family "defaults") (list "parent_column_id" (list '+ (column "__ordinal") 1)
						"definition" (list tsql_catalog_default_definition (column "__column"))) '())
					(if (has? '("foreign_keys" "check_constraints") family) (list
						"is_disabled" (column "__is_disabled") "is_not_trusted" (column "__is_not_trusted")) '())
					(list "__database" (column "__database") "__table" (column "__parent_name") "__catalog" nil)))))
			(tsql_catalog_native_query database (list (list "m" (coalesceNil database "system") rows false nil nil)) fields true (match family
				"syscomments" (cadr (find tsql_legacy_catalog_declarations
					(lambda (catalog) (equal? (car catalog) "syscomments")) nil))
				"triggers" tsql_trigger_catalog_columns
				"defaults" tsql_default_catalog_columns
				_ (if (has? '("foreign_keys" "check_constraints") family)
					tsql_constraint_state_catalog_columns tsql_constraint_catalog_columns))))
		(has? '("sysobjects" "syscolumns") family) (begin
			(define legacy_objects (equal? family "sysobjects"))
			(define rows (if legacy_objects
				(tsql_catalog_native_objects database '("name" "object_id" "type" "parent_object_id"))
				(tsql_catalog_native_columns database false)))
			(tsql_catalog_legacy_projection database family rows))
		(error "unsupported relational T-SQL catalog family: " family)))))

/* A source restriction remains a normal relational predicate. It executes
before the public scalar/ID projection and never produces a Scheme row bag. */
(define tsql_catalog_native_selected? (close_procedure ((lambda (matches)
	(lambda (selection database name kind table catalog)
		(if (expression_equal? selection false) false (nil? selection) true (begin
			(define selector (lambda (key) (get_assoc selection key nil)))
			(and (matches (selector "schema") database)
				(matches (selector "table") table)
				(matches (selector "object") name)
				(if (nil? (selector "kinds")) true (has? (selector "kinds") kind))
				(if (nil? (selector "catalog")) true (equal?? (selector "catalog") catalog))))))) info_schema_name_matches)))
(define tsql_catalog_query (lambda (database kind columns facts selection)
	(tsql_catalog_projection database (tsql_catalog_native_family database kind) columns facts selection)))
(define tsql_catalog_projection (lambda (database raw columns facts selection) (begin
	(define alias "__tsql_catalog_values")
	(define names (queryplan_result_titles raw))
	(define column (lambda (name) (list 'get_column alias false name false)))
	(define optional (lambda (name fallback) (if (has? names name) (column name) fallback)))
	(define condition (if (nil? selection) true
		(list tsql_catalog_native_selected? selection
			(optional "__database" database) (optional "__name" (optional "name" nil))
			(optional "type" nil) (optional "__table" nil) (optional "__catalog" nil))))
	(make_query_block (coalesceNil database "system")
		(list (list alias (coalesceNil database "system") raw false nil nil))
		(tsql_catalog_typed_fields columns (map columns (lambda (declaration) (column (car declaration)))))
		condition nil nil nil nil nil '() '()
		(qassoc_set (cons (list 'fresh_invocation true) facts) 'tsql_output_columns columns)))))

(define tsql_catalog_public_projection (lambda (database query columns named_object) (begin
	(define alias "__tsql_catalog_projection")
	(make_query_block database (list (list alias database query false nil nil))
		(merge (map columns (lambda (column) (list (car column) (list 'get_column alias false (car column) false)))))
		true nil nil nil nil nil '() '()
		(list (list 'fresh_invocation true) (list 'tsql_named_object_catalog named_object)
			(list 'tsql_output_columns columns))))))
(define tsql_catalog_defaults_query (lambda (database selection)
	(tsql_catalog_query database "defaults"
		(append tsql_default_catalog_columns (list "__database" "NVARCHAR" '(128) false)) '() selection)))
(define tsql_catalog_triggers_query (lambda (database selection)
	(tsql_catalog_query database "triggers"
		(append tsql_trigger_catalog_columns (list "__database" "NVARCHAR" '(128) false)) '() selection)))
(define tsql_catalog_constraints_query (lambda (database kind selection)
	(tsql_catalog_query database kind
		(append (if (equal? kind "indexes") tsql_index_catalog_columns
			(has? '("foreign_keys" "check_constraints") kind) tsql_constraint_state_catalog_columns tsql_constraint_catalog_columns)
			(list "__database" "NVARCHAR" '(128) false)) '() selection)))
(define tsql_catalog_columns_query (lambda (database include_system)
	(tsql_catalog_query database (if include_system "all_columns" "columns")
		tsql_catalog_column_declarations (list (list 'tsql_column_catalog (list database include_system))) nil)))
(define tsql_catalog_objects_query (lambda (database planning tx)
	(tsql_catalog_query database "objects"
		tsql_catalog_object_columns
		(list (list 'tsql_object_catalog database)) nil)))
(define tsql_catalog_address_database (close_procedure ((lambda (qualifier)
	(lambda (context prefix options) (database_name (qualifier prefix context options) true)))
	tsql_qualifier_database)))
(define tsql_catalog_address_field (close_procedure ((lambda (parse_name resolve_database)
	(lambda (context name options field)
		(if (nil? name) nil (begin
			(define parts (try (lambda () (parse_name name)) (lambda (_invalid_address) nil)))
			(if (nil? parts) nil
				(equal? field "database") (resolve_database context (car parts) options)
				(equal? field "owner") (cadr parts)
				(equal? field "name") (nth parts 2)
				(error "unknown object address field"))))))
	tsql_object_name_parts tsql_catalog_address_database)))
/* Literal names are parsed by the factory. Only the database mapping
depends on the invocation. Keep the SQL predicate as the authority. */
(define tsql_catalog_address_selection (lambda (database object_name)
	(list "schema" (list "exact" database)
		"object" (list "predicate" (lambda (candidate) (equal?? candidate object_name))))))
/* Bind the authoritative native lookup once, then enter the relational
constraint probe only for SQL NULL. MATCH/IF are existing scalar syntax (as in
CHOOSE), so argument typing and ordinary scalar-probe lowering remain visible.
A lambda in call-head position would hide its body from those SQL visitors. */
(define tsql_catalog_object_id_choice_compiler (lambda (infos) (begin
	(define native (sql_info_formula (car infos)))
	(define constraints (sql_info_formula (cadr infos)))
	(define binding (queryplan_callable_parameter
		(queryplan_code_symbols (list 'list native constraints)) 0))
	(sql_info (list 'match native binding (list 'if (list 'nil? binding) constraints binding)) "INT" nil))))

(define tsql_catalog_unwrap (lambda (expr) (match expr
	((symbol sql_type_expr) formula _type _collation) (tsql_catalog_unwrap formula)
	((symbol sql_compile_column) _compiler formula) (tsql_catalog_unwrap formula)
	_ expr)))
/* Literal namespace proof uses the same metadata-value address grammar as
runtime lookup. Database resolution and authority remain invocation inputs. */
(define tsql_catalog_system_object_literal? (lambda (name) (begin
	(define literal (tsql_catalog_unwrap name))
	(if (string? literal)
		(try (lambda () (equal?? (cadr (tsql_object_name_parts literal)) "sys"))
			(lambda (_invalid_address) false)) false))))
(define tsql_catalog_constraint_family (lambda (kind)
	(match kind "TR" "triggers" "D" "defaults" "F" "foreign_keys" "C" "check_constraints"
		"PK" "key_constraints" "UQ" "key_constraints" _ nil)))
(define tsql_catalog_literal_address (lambda (expr) (begin
	(define input_name (if (string? (tsql_catalog_unwrap expr))
		(try (lambda () (sql_expr_info '() expr)) (lambda (_unbound_name) nil)) nil))
	/* A short character literal has a fixed lexical owner and name.
	Resolve the database from the live import mapping on every call.
	A dynamic or malformed address retains the ordinary conversion. */
	(if (and (not (nil? input_name))
		(has? '("VARCHAR" "NVARCHAR") (sql_info_type input_name))
		(string? (sql_info_formula input_name)) (<= (utf16_length (sql_info_formula input_name)) 776))
		(sql_info_formula input_name) nil))))
(define tsql_catalog_object_id_query (lambda (database arguments planning tx) (begin
	(define name (tsql_implicit_cast_expr (car arguments) "NVARCHAR" '(776)))
	(define kind (tsql_implicit_cast_expr (cadr arguments) "NVARCHAR" '(2)))
	/* A short literal survives the declared NVARCHAR(2) conversion unchanged.
	The general conversion also carries invocation error options and therefore
	need not be globally foldable. Keep that conversion in the result predicate. */
	(define input_kind (if (string? (tsql_catalog_unwrap (cadr arguments)))
		(try (lambda () (sql_expr_info '() (cadr arguments)))
			(lambda (_unbound_input) nil)) nil))
	(define known (if (and (not (nil? input_kind))
		(has? '("VARCHAR" "NVARCHAR") (sql_info_type input_kind))
		(string? (sql_info_formula input_kind)) (<= (utf16_length (sql_info_formula input_kind)) 2))
		(list true (sql_info_formula input_kind))
		(try (lambda () (list true (sql_constant_value (sql_info_formula (sql_expr_info '() kind)))))
			(lambda (_nonconstant) (list false nil)))))
	/* A system address cannot denote a dbo constraint. Its native lookup is
	still an authoritative fresh producer: unchanged arguments cannot freeze
	membership or declarations inside a reusable grouped payload. */
	(if (tsql_catalog_system_object_literal? (car arguments))
		(list 'inner_select (make_query_block database '()
			(list "object_id" (list 'sql_compile_expr (list 'tsql_compile_object_id database) name kind))
			true nil nil nil nil nil '() '() (list (list 'fresh_invocation true))))
		/* Existing U/V/module lookups stay on their direct declaration owner.
		Only a constraint kind needs the relation below, including PK/UQ. */
		(if (car known) (if (nil? (cadr known)) false
			(not (has? '("C" "D" "F" "PK" "UQ" "TR") (toUpper (tsql_rtrim (cadr known)))))) false)
		(list 'sql_compile_expr (list 'tsql_compile_object_id database) name kind)
		(begin
			(define options (list 'list "tsql_import_target" (list 'session "tsql_import_target")
				"tsql_import_source" (list 'session "tsql_import_source")))
			(define literal (tsql_catalog_literal_address (car arguments)))
			(define parts (if (nil? literal) nil
				(try (lambda () (tsql_object_name_parts literal)) (lambda (_invalid) nil))))
			(define address (lambda (field)
				(if (nil? parts) (list tsql_catalog_address_field database name options field)
					(equal? field "name") (nth parts 2)
					(equal? field "owner") (cadr parts)
					(list tsql_catalog_address_database database (car parts) options))))
			(define selection (if (nil? literal) nil
				(nil? parts) false
				(equal?? (cadr parts) "dbo") (list tsql_catalog_address_selection (address "database") (address "name"))
				false))
			(define untyped (nil? (tsql_catalog_unwrap (cadr arguments))))
			(define alias (binding_fresh_alias (binding_collect_string_catalog arguments '()) "__tsql_object_id"))
			(define column (lambda (name) (list 'get_column alias false name false)))
			/* Project lookup fields directly from each typed native declaration.
			Keep the parent join, visibility and family-specific validity checks.
			Public layouts also expose unrelated fields such as default definitions. */
			(define project (lambda (family) (begin
				(define rows (tsql_catalog_native_constraint_objects nil family false))
				(define field (lambda (key) (get_assoc (qb_fields rows) key nil)))
				(make_query_block (qb_schema rows) (qb_sources rows)
					(merge (map '("name" "object_id" "type" "__database") (lambda (key) (list key (field key)))))
					(if (nil? selection) (qb_where rows)
						(list 'and (qb_where rows)
							(list tsql_catalog_native_selected? selection (field "__database") (field "name")
								(field "type") (field "__parent_name") nil)))
					nil nil nil nil nil '() '() (qb_facts rows)))))
			(define known_kind (if (and (car known) (not (nil? (cadr known))))
				(toUpper (tsql_rtrim (cadr known))) nil))
			(define family (tsql_catalog_constraint_family known_kind))
			(define constraints (if family (project family)
				(make_union_block 'all (map '("foreign_keys" "check_constraints" "key_constraints" "defaults" "triggers") project)
					nil nil nil '())))
			(define constraint_value (list 'inner_select (make_query_block database
				(list (list alias database constraints false nil nil))
				(list "object_id" (column "object_id"))
				(list 'and (list 'equal?? (address "owner") "dbo")
					(list 'equal?? (column "__database") (address "database"))
					(list 'equal?? (column "name") (address "name"))
					(if untyped true (list 'or (list 'nil? kind)
						(list 'equal?? (list tsql_rtrim (column "type")) (list tsql_rtrim kind)))))
				nil nil nil nil nil '() '() (list (list 'fresh_invocation true)))))
			/* Preserve current native authority/incarnation checks; the fallback
			is an ordinary fresh scalar probe under the existing lazy IF arm. */
			(list 'sql_compile_expr 'tsql_catalog_object_id_choice_compiler
				(list 'sql_compile_expr (list 'tsql_compile_object_id database) name kind)
				constraint_value))))))
(define tsql_catalog_object_id_factory (close_procedure ((lambda (lookup)
	(lambda (arguments _outer_sources _policy planning tx)
		(lookup (car arguments) (cdr arguments) planning tx))) tsql_catalog_object_id_query)))
(define tsql_catalog_object_id_call (lambda (database name kind) (begin
	(define literal (tsql_catalog_unwrap kind))
	/* Only non-system kinds retain the existing direct U/V/module path.
	The shared factory owns both fresh system lookup and dbo constraints, so
	literal-address narrowing retains its one identifiable binding owner. */
	(if (and (not (tsql_catalog_system_object_literal? name))
		(if (string? literal) (not (has? '("C" "D" "F" "PK" "UQ" "TR") (toUpper (tsql_rtrim literal)))) false))
		(list 'sql_compile_expr (list 'tsql_compile_object_id database) name kind)
		(list 'sql_type_expr
			(list 'tsql_relational_scalar_call tsql_catalog_object_id_factory
				(list database name kind)) "INT" nil)))))

/* SQL Server 2000 compatibility views rename actual current catalog fields.
Only represented declarations are exposed; native metadata and DB visibility
remain the same producers as sys.objects/sys.columns, with no SCM row bags.
https://learn.microsoft.com/sql/relational-databases/system-compatibility-views/sys-sysobjects-transact-sql
https://learn.microsoft.com/sql/relational-databases/system-compatibility-views/sys-syscolumns-transact-sql */
(define tsql_syslogins_catalog_query (lambda (database tx) (begin
	(define alias "__tsql_native_login")
	(define column (lambda (name) (list 'get_column alias false name false)))
	(define actor (tsql_actor_formula))
	/* Existing incarnation/permission admission stays authoritative. The
	native account relation supplies only public identity and role inputs;
	password is neither read nor passed to any expression/callback. */
	(define admin (list tsql_catalog_actor_field database actor "admin"))
	(define values (map tsql_syslogins_catalog_columns (lambda (declaration)
		(match (car declaration)
			"sid" (list hex2bin (list replace (column "sql_principal_id") "-" ""))
			"name" (column "username") "loginname" (column "username")
			"createdate" (column "sql_login_created_at") "accdate" (column "sql_login_created_at")
			"updatedate" (column "sql_login_updated_at")
			"sysadmin" (list 'if (column "admin") 1 0)
			"hasaccess" 1
			"denylogin" 0 "isntname" 0 "isntgroup" 0 "isntuser" 0
			"securityadmin" 0 "serveradmin" 0 "setupadmin" 0 "processadmin" 0
			"diskadmin" 0 "dbcreator" 0 "bulkadmin" 0
			_ nil))))
	(make_query_block database
		(list (sql_catalog_backing_source (list alias "system" "user" false nil
			(set_assoc (sql_relation_declarations "system" "user" tx) "input_lifetime" "invocation"))
			(list "username" "sql_principal_id" "admin" "sql_login_created_at" "sql_login_updated_at")))
		(tsql_catalog_typed_fields tsql_syslogins_catalog_columns values)
		(list 'and (list 'not (list 'nil? (column "username")))
			(list 'not (list 'nil? (column "sql_principal_id")))
			(list 'or admin (list 'and
				(list 'equal? (column "username") (list 'car actor))
				(list 'equal? (column "sql_principal_id") (list 'cadr actor)))))
		nil nil nil nil nil '() '() (list (list 'fresh_invocation true)
			(list 'tsql_output_columns tsql_syslogins_catalog_columns))))))
/* SUSER_SID's SQL declaration is VARBINARY(85), independently of the
native account UUID byte width. Omission denotes the authenticated context;
explicit NULL is a nullable name lookup. No new login/ACL namespace is created.
https://learn.microsoft.com/sql/t-sql/functions/suser-sid-transact-sql */
(define tsql_suser_sid_query (lambda (database arguments _planning tx) (begin
	(define name (car arguments))
	(define alias (binding_fresh_alias (binding_collect_string_catalog name '()) "__tsql_login_sid"))
	(list 'inner_select (make_query_block database
		(list (list alias database (tsql_syslogins_catalog_query database tx) false nil nil))
		(list "sid" (list 'get_column alias false "sid" false))
		(list 'sql_compile_expr (list 'tsql_comparison_compiler "eq")
			(list 'get_column alias false "name" false) (tsql_cast_expr name "NVARCHAR" '(128)))
		nil nil nil nil nil '() '() (list (list 'fresh_invocation true)))))))
(define tsql_suser_sid_call (lambda (database arguments) (begin
	(if (<= (count arguments) 1) true
		(error "SUSER_SID native SQL login profile supports zero or one argument"))
	(list 'sql_type_expr
		(if (empty_list? arguments)
			/* Keep the actual caller's incarnation explicit, including deferred
			DEFAULT execution. The existing owner validates that incarnation. */
			(list tsql_catalog_actor_field database (tsql_actor_formula) "sid")
			(list 'tsql_relational_scalar_call
				(close_procedure ((lambda (database lookup)
					(lambda (arguments _outer_sources _policy planning tx)
						(lookup database arguments planning tx))) database tsql_suser_sid_query)) arguments))
		(list "VARBINARY" '(85)) nil))))

/* Modern and compatibility database views share the native identity and
per-row authority producer. Only their declared SQL projection differs.
https://learn.microsoft.com/sql/relational-databases/system-compatibility-views/sys-sysdatabases-transact-sql */
(define tsql_catalog_databases_query (lambda (database) (begin
	(define alias "__tsql_databases")
	(define name (list 'get_column alias false "schema_name" false))
	(make_query_block database
		(list (list alias "information_schema" "schemata" false nil nil))
		(list "name" (list 'sql_type_expr name (list "NVARCHAR" '(128)) '("utf8mb4_general_ci" 2))
			"database_id" (list 'sql_type_expr (list 'tsql_database_id name) "INT" nil)
			/* Native database metadata has no recorded creator. An unknown SID
			is NULL in both catalog projections, never the querying actor's SID
			or a database identity reinterpreted as an account identity. */
			"owner_sid" (list 'sql_type_expr nil (list "VARBINARY" '(85)) nil)
			"is_auto_close_on" (list 'sql_type_expr false "BIT" nil)
			"is_auto_shrink_on" (list 'sql_type_expr false "BIT" nil)
			"recovery_model_desc" (list 'sql_type_expr "SIMPLE" (list "NVARCHAR" '(60)) nil)
			"is_trustworthy_on" (list 'sql_type_expr (list 'tsql_database_trustworthy name) "BIT" nil))
		(list 'equal? (list 'tsql_has_dbaccess name (tsql_actor_formula)) 1)
		nil nil nil nil nil '() '() '()))))
/* Inverse SID lookup uses the same fresh native login projection. Omission
retains the existing security-context/default expression owner.
https://learn.microsoft.com/sql/t-sql/functions/suser-sname-transact-sql */
(define tsql_suser_sname_query (lambda (database arguments _planning tx) (begin
	(define sid (car arguments))
	(define alias (binding_fresh_alias (binding_collect_string_catalog sid '()) "__tsql_login_name"))
	(list 'inner_select (make_query_block database
		(list (list alias database (tsql_syslogins_catalog_query database tx) false nil nil))
		(list "name" (list 'get_column alias false "name" false))
		(list 'sql_compile_expr (list 'tsql_comparison_compiler "eq")
			(list 'get_column alias false "sid" false) (tsql_cast_expr sid "VARBINARY" '(85)))
		nil nil nil nil nil '() '() (list (list 'fresh_invocation true)))))))
(define tsql_suser_sname_call (lambda (database arguments) (begin
	(if (<= (count arguments) 1) true
		(error "SUSER_SNAME native SQL login profile supports zero or one argument"))
	(list 'sql_type_expr
		(if (empty_list? arguments)
			(list tsql_security_context_name (list 'session "username"))
			(list 'tsql_relational_scalar_call
				(close_procedure ((lambda (database lookup)
					(lambda (arguments _outer_sources _policy planning tx)
						(lookup database arguments planning tx))) database tsql_suser_sname_query)) arguments))
		(list "NVARCHAR" '(128)) '("utf8mb4_general_ci" 4)))))

(define tsql_legacy_catalog_query (lambda (database name planning tx)
	(if (equal?? name "sysdatabases") (begin
		(define alias "__tsql_legacy_databases")
		(make_query_block database
			(list (list alias database (tsql_catalog_databases_query database) false nil nil))
			(list "name" (list 'get_column alias false "name" false)
				"dbid" (tsql_implicit_cast_expr (list 'get_column alias false "database_id" false) "SMALLINT" '())
				"sid" (list 'get_column alias false "owner_sid" false))
			true nil nil nil nil nil '() '() (list (list 'tsql_legacy_catalog "sysdatabases"))))
		(tsql_catalog_query database (toLower name)
			(cadr (find tsql_virtual_catalog_declarations (lambda (catalog) (equal?? (car catalog) name)) nil))
			(list (list 'tsql_legacy_catalog (toLower name))) nil))))


/* A necessary equality between catalog identities transfers a required
object name to its columns. Do not infer this across outer joins or OR.
The original predicates and per-invocation permission checks stay intact. */
(define tsql_catalog_column_ref? (lambda (expression alias column)
	(match (tsql_catalog_unwrap expression)
		((symbol get_column) owner _ic field _fc)
		(and (string? owner) (equal?? alias owner) (equal?? field column))
		_ false)))
(define tsql_catalog_required_view_name (lambda (src id sources condition)
	(if (or (not (equal? (count sources) 2)) (find sources source_outer? nil)) nil (begin
		(define other (if (equal? (source_alias src) (source_alias (car sources))) (cadr sources) (car sources)))
		(define objects (source_relation other))
		(define facts (if (query_block? objects) (qb_facts objects) '()))
		(define key (if (qassoc_get facts 'tsql_object_catalog nil) "object_id"
			(equal? (qassoc_get facts 'tsql_legacy_catalog "") "sysobjects") "id" nil))
		(if (or (nil? key) (not (equal? (qb_schema objects) (qb_schema (source_relation src))))) nil (begin
			(define sides (merge (map (merge (map (list condition (source_join_expr (cadr sources))) split_and_terms))
				(lambda (term) (match (tsql_catalog_unwrap term)
					((symbol sql_compile_expr) ((symbol tsql_comparison_compiler) "eq") left right)
					(list (list left right) (list right left))
					_ '())))))
			(define alias (source_alias other))
			(define linked (find sides (lambda (pair)
				(and (tsql_catalog_column_ref? (car pair) (source_alias src) id)
					(tsql_catalog_column_ref? (cadr pair) alias key))) nil))
			(define name (find sides (lambda (pair)
				(and (tsql_catalog_column_ref? (car pair) alias "name")
					(string? (tsql_catalog_unwrap (cadr pair))))) nil))
			(if (and linked name) (cadr name) nil)))))))
/* This is an address implication, not a substitute for OBJECT_ID equality.
Only a dominating positive equality and a literal address can narrow catalog
production. The original predicate and its authority/incarnation checks stay. */
(define tsql_catalog_object_literal (lambda (expr) (match (tsql_catalog_unwrap expr)
	((symbol sql_compile_expr) ((symbol tsql_compile_object_id) context) name _kind)
	(begin (define value (tsql_catalog_literal_address name))
		(if (string? value) (list context value) nil))
	((symbol tsql_relational_scalar_call) factory '(context name _kind))
	(if (identical? factory tsql_catalog_object_id_factory) (begin
		(define value (tsql_catalog_literal_address name))
		(if (string? value) (list context value) nil)) nil)
	_ nil)))
/* Only a required WHERE equality identifies the projection. Unqualified
column names are local only when the catalog is the sole source. */
(define tsql_catalog_literal_scope (lambda (condition column?) (match (tsql_catalog_unwrap condition)
	(cons (symbol and) clauses)
	(find (map clauses (lambda (clause) (tsql_catalog_literal_scope clause column?))) (lambda (scope) scope) nil)
	((symbol sql_compile_expr) ((symbol tsql_comparison_compiler) "eq") left right)
	(if (column? left) (tsql_catalog_object_literal right)
		(column? right) (tsql_catalog_object_literal left) nil)
	_ nil)))
/* Only a required positive classification of this legacy row can
select a single family. Keep the WHERE test on the current identity and
the native visibility predicate. A dynamic property, OR or foreign ID
continues to consume the complete catalog. */
(define tsql_catalog_required_family (lambda (src condition) (begin
	(define classify (lambda (expr value)
		(if (expression_equal? (tsql_catalog_unwrap value) 1)
			(match (tsql_catalog_unwrap expr)
				((symbol tsql_relational_scalar_call) factory '(database object property))
				(if (and (identical? factory tsql_catalog_property_factory)
					(equal? database (qb_schema (source_relation src)))
					(not (nil? (tsql_catalog_object_row database object (list src)))))
					(begin
						(define literal (tsql_catalog_literal_address property))
						(if (and (string? literal) (<= (utf16_length literal) 128))
							(match (tsql_object_property_classifications (toLower (regexp_replace literal " +$" "")))
								'("U") tsql_catalog_native_tables
								'("V") tsql_catalog_native_views
								_ nil) nil)) nil)
				_ nil) nil)))
	(find (map (split_and_terms condition) (lambda (term) (match (tsql_catalog_unwrap term)
		((symbol sql_compile_expr) ((symbol tsql_comparison_compiler) "eq") left right)
		(coalesceNil (classify left right) (classify right left))
		_ nil))) (lambda (family) (not (nil? family))) nil))))
(define tsql_catalog_expand_source (lambda (src sources condition policy planning tx) (begin
	(define query (source_relation src))
	(define facts (if (query_block? query) (qb_facts query) '()))
	(define legacy (equal? (qassoc_get facts 'tsql_legacy_catalog "") "syscolumns"))
	(define named (and (equal? (count sources) 1) (qassoc_get facts 'tsql_named_object_catalog false)))
	(if (if (nil? planning) false (coalesceNil (planning "__sql_view_declaration_analysis") false)) query
		(and (equal? (qassoc_get facts 'tsql_legacy_catalog "") "sysobjects")
			(not (find sources source_outer? nil))) (begin
			(define family (tsql_catalog_required_family src condition))
			(define database (qb_schema query))
			(if (nil? family) query
				(tsql_catalog_projection database (tsql_catalog_legacy_projection database "sysobjects" (family database))
					(qassoc_get facts 'tsql_output_columns nil) (list (list 'tsql_legacy_catalog "sysobjects")) nil)))
		(not (or named legacy (qassoc_get facts 'tsql_column_catalog nil))) query (begin
			(define database (qb_schema query))
			(define id (if legacy "id" "object_id"))
			(define address (tsql_catalog_literal_scope condition (lambda (expr)
				(match (tsql_catalog_unwrap expr)
					((symbol get_column) owner _ic field _fc)
					(and (equal?? field id) (if (nil? owner) (equal? (count sources) 1)
						(equal?? owner (source_alias src))))
					_ false))))
			(define target (if address (tsql_catalog_address_field (car address) (cadr address) nil "name") nil))
			/* Constraint and trigger identities include their declaration name.
			Filter candidates before running the live identity lookup. Index
			object_id denotes the parent table and gives no such implication. */
			(if named (if (nil? target) query
				(make_query_block database (qb_sources query) (qb_fields query)
					(combine_where (qb_where query) (list 'equal?? (get_assoc (qb_fields query) "name") target))
					(qb_group query) (qb_having query) (qb_order query) (qb_limit query) (qb_offset query)
					(qb_hidden query) (qb_stages query) facts))
				(begin
					(define name (tsql_catalog_required_view_name src id sources condition))
					(define accepts (if target (lambda (candidate) (equal?? candidate target))
						(nil? name) (lambda (_candidate) true) (begin
							(define parameter '__view_name)
							(define projection (list 'sql_type_expr parameter (list "NVARCHAR" '(128)) '("utf8mb4_general_ci" 2)))
							(define predicate (list 'sql_compile_expr (list 'tsql_comparison_compiler "eq") projection name))
							(eval (list 'lambda (list parameter) (sql_info_formula (sql_expr_info '() predicate)))))))
					(define rows (tsql_catalog_view_columns database accepts policy planning tx))
					(if (nil? rows) query (make_union_block 'all (list query
						(tsql_catalog_projection database
							(if legacy (tsql_catalog_legacy_projection database "syscolumns" rows) rows)
							(qassoc_get facts 'tsql_output_columns nil) '() nil)) nil nil nil '())))))))))

/* Authentication and membership are checked when metadata is consumed, not
frozen as authorized flags in a shared query plan. Principal numbers reuse the
lossless compatibility registry with disjoint account-incarnation namespaces;
SIDs contain only the native random account UUID, never credential material. */
(define tsql_catalog_actor_field (close_procedure ((lambda (require_access native_admin registry)
	(lambda (database actor field) (begin
		(require_access actor database)
		(define username (car actor))
		(define incarnation (cadr actor))
		(define admin (native_admin username))
		(match field
			"admin" admin
			"login_name" username
			"account_database_id" (registry database (json_encode (list "database-principal" incarnation)))
			"database_id" (if admin 1 (registry database (json_encode (list "database-principal" incarnation))))
			"login_id" (registry "" (json_encode (list "login-principal" incarnation)))
			"sid" (hex2bin (replace incarnation "-" ""))
			_ (error "unknown principal metadata field")))))
	tsql_require_database_access tsql_native_admin? tsql_object_registry_id)))
(define tsql_catalog_typed_fields (lambda (columns values)
	(merge (mapIndex columns (lambda (index column)
		(list (car column) (list 'sql_type_expr (nth values index)
			(if (empty_list? (nth column 2)) (cadr column) (list (cadr column) (nth column 2)))
			(if (has? '("CHAR" "VARCHAR" "NCHAR" "NVARCHAR") (cadr column)) '("utf8mb4_general_ci" 2) nil))))))))
(define tsql_catalog_typed_row (lambda (database columns values condition)
	(make_query_block database '() (tsql_catalog_typed_fields columns values)
		condition nil nil nil nil nil '() '() (list (list 'fresh_invocation true)))))
/* These domains contain only finite catalog declarations. Runtime account
fields remain typed projections over a normal native literal-row source; no
relational SQL results are collected in Scheme or frozen into declarations. */
(define tsql_permission_objects_query (lambda (database) (begin
	(define col tsql_catalog_native_col)
	(define columns (list (list "object_kind" "NVARCHAR" '(8) false)
		(list "object_identity" "NVARCHAR" '(36) false) (list "object_id" "INT" '() false)))
	(define fields (lambda (kind identity major)
		(list "object_kind" kind "object_identity" identity "object_id" major)))
	(define schema (col "t" "schema_name"))
	(define identity (col "t" "runtime_identity"))
	(define native (tsql_catalog_native_query database (list (tsql_catalog_native_source "t" "tables"))
		(fields "TABLE" identity (list 'if (list 'nil? identity) nil
			(tsql_catalog_native_identity schema identity)))
		(list 'and (tsql_catalog_native_visible database schema (col "t" "visible_name"))
			(list 'not (list 'nil? identity)) (list 'not (list 'equal? identity ""))) columns))
	(define view_schema (col "v" "database"))
	(define view_name (col "v" "name"))
	(define view_id (list sql_definition_id (col "v" "definition_id")))
	(define view_reference (list sql_view_display_reference
		(col "v" "display_allocator") (col "v" "display_database") (col "v" "display_key")))
	(define views (tsql_catalog_native_query database
		(list (sql_catalog_backing_source (list "v" "system" "views" false nil nil)
			'("database" "name" "definition_id" "display_allocator" "display_database" "display_key")))
		(fields "VIEW" view_id (list 'if (list 'nil? view_id) nil
			(list tsql_catalog_declaration_id view_schema "VIEW" view_id view_name view_reference)))
		(list 'and (tsql_catalog_native_visible database view_schema view_name)
			(list 'not (list 'nil? view_id))) columns))
	(define module_schema (col "p" "schema_name"))
	(define module_name (col "p" "name"))
	(define module_kind (list tsql_source_module_kind (col "p" "language")))
	(define module_id (list 'if (list 'nil? module_kind) nil
		(list tsql_module_catalog_parameter_identity (col "p" "parameters"))))
	(define module_reference (list 'if (list 'nil? module_kind) nil
		(list tsql_module_catalog_parameter_display_reference (col "p" "parameters"))))
	(define modules (tsql_catalog_native_query database
		(list (tsql_catalog_native_source "p" "procedures"))
		(fields module_kind module_id
			(list 'if (list 'nil? module_kind) nil (list 'nil? module_id) nil
				(list tsql_catalog_declaration_id module_schema module_kind module_id module_name module_reference)))
		(list 'and (tsql_catalog_native_visible database module_schema module_name)
			(list 'not (list 'nil? module_kind)) (list 'not (list 'nil? module_id))) columns))
	(make_union_block 'all (list native views modules) nil nil nil '()))))

(define tsql_public_permissions_query (lambda (database) (begin
	/* Bind the namespace epoch through the actual native catalog input. A
	cold metadata consumer must not ask the pure O(1) identity getter to load
	its database; ordinary catalog authority and generation pins own this row. */
	(define col tsql_catalog_native_col)
	(define epoch (col "permission_database" "incarnation"))
	(define namespace (lambda () (tsql_catalog_native_source "permission_database" "databases")))
	(define declarations '("database_name" "database_identity" "object_kind" "object_identity"
		"permission_name" "grantee_principal_id" "grantor_principal_id"))
	(define backing (lambda ()
		(sql_catalog_backing_source (list "g" "system" "sql_permission_declarations" false nil nil) declarations)))
	(define common (list 'and
		(list 'equal? (col "permission_database" "schema_name") database)
		(list 'not (list 'nil? epoch)) (list 'not (list 'equal? epoch ""))
		(list 'equal? (col "g" "database_identity") epoch)
		(list 'equal? (col "g" "grantee_principal_id") 0)
		(list 'equal? (col "g" "grantor_principal_id") 1)
		(list tsql_metadata_visible? (tsql_actor_formula) database false)))
	(define values (lambda (object)
		(list (if object 1 0) (if object "OBJECT_OR_COLUMN" "DATABASE")
			(if object (col "o" "object_id") 0) 0
			(col "g" "grantee_principal_id") (col "g" "grantor_principal_id")
			(list sql_public_permission_type (col "g" "permission_name"))
			(col "g" "permission_name") "G" "GRANT")))
	(define database_rows (make_query_block database (list (namespace) (backing))
		(tsql_catalog_typed_fields tsql_permission_catalog_columns (values false))
		(list 'and common (list 'equal? (col "g" "object_kind") "DATABASE")
			(list 'equal? (col "g" "object_identity") epoch))
		nil nil nil nil nil '() '() (list (list 'fresh_invocation true))))
	(define object_rows (make_query_block database
		(list (namespace) (backing) (list "o" database (tsql_permission_objects_query database) false
			(list 'and (list 'equal? (col "g" "object_kind") (col "o" "object_kind"))
				(list 'equal? (col "g" "object_identity") (col "o" "object_identity"))) nil))
		(tsql_catalog_typed_fields tsql_permission_catalog_columns (values true))
		(list 'and common (list 'not (list 'equal? (col "g" "object_kind") "DATABASE")))
		nil nil nil nil nil '() '() (list (list 'fresh_invocation true))))
	(make_union_block 'all (list database_rows object_rows) nil nil nil '()))))

(define tsql_security_catalog_query (lambda (database kind) (begin
	(define actor (tsql_actor_formula))
	(define field (lambda (name) (list tsql_catalog_actor_field database actor name)))
	(define alias "__tsql_security_catalog")
	(define column (lambda (name) (list 'get_column alias false name false)))
	(define principal (equal? kind "database_principals"))
	(define login (equal? kind "server_principals"))
	(define permissions (equal? kind "database_permissions"))
	(define roles (equal? kind "database_role_members"))
	(if (or principal login permissions roles) true (error "unsupported security catalog"))
	(define columns (if (or principal login) tsql_principal_catalog_columns
		permissions tsql_permission_catalog_columns tsql_role_member_catalog_columns))
	(define rows (if principal (list
		(list "__subject" "public" "principal_id" 0 "name" "public" "type" "R" "type_desc" "DATABASE_ROLE" "sid" nil "is_fixed_role" false)
		(list "__subject" "dbo" "principal_id" 1 "name" "dbo" "type" "S" "type_desc" "SQL_USER" "sid" nil "is_fixed_role" false)
		(list "__subject" "account" "principal_id" nil "name" nil "type" "S" "type_desc" "SQL_USER" "sid" nil "is_fixed_role" false))
		login (list (list "__subject" "account" "principal_id" nil "name" nil "type" "S" "type_desc" "SQL_LOGIN" "sid" nil "is_fixed_role" false))
		permissions (map '("CONTROL" "CONNECT") (lambda (permission)
			(list "__subject" "account" "class" 0 "class_desc" "DATABASE" "major_id" 0 "minor_id" 0
				"grantee_principal_id" nil "grantor_principal_id" 1 "type" (if (equal? permission "CONTROL") "CL" "CO")
				"permission_name" permission "state" "G" "state_desc" "GRANT"))) '()))
	(define account (list 'equal? (column "__subject") "account"))
	(define values (map columns (lambda (declaration) (begin
		(define name (car declaration))
		(if (and (or principal login) (equal? name "principal_id"))
			(list 'if account (field (if login "login_id" "account_database_id")) (column name))
			(and (or principal login) (equal? name "name"))
			(list 'if account (field "login_name") (column name))
			(and (or principal login) (equal? name "sid"))
			(list 'if (list 'or account (list 'and (list 'equal? (column "__subject") "dbo") (field "admin")))
				(field "sid") nil)
			(and permissions (equal? name "grantee_principal_id")) (field "database_id")
			(column name))))))
	(define condition (combine_where (list tsql_metadata_visible? actor database false)
		(if principal (list 'or (list 'not account) (list 'not (field "admin"))) true)))
	(define native_projection (make_query_block database
		(list (list alias database (list 'literal-rows (append (map columns car) "__subject") rows) false nil nil))
		(tsql_catalog_typed_fields columns values) condition nil nil nil nil nil '() '()
		/* Native authority may change with identical SQL/session arguments. */
		(list (list 'fresh_invocation true))))
	(if permissions
		(make_union_block 'all (list native_projection (tsql_public_permissions_query database))
			nil nil nil '()) native_projection))))
/* sys.objects describes user objects. OBJECT_ID also recognizes these
immutable virtual catalog declarations, so name lookup includes their current
declared identities without changing the public user-object relation. */
/* Name and classification use one typed projection. Identical bound
ID predicates can then use the ordinary multi-output scalar stage. */
(define tsql_catalog_lookup_objects_query (lambda (database)
	(tsql_catalog_native_lookup_objects database '("name" "object_id" "type" "is_ms_shipped"))))
/* These two intrinsic lookups have at most one matching declaration.
Principal IDs 0/1 are disjoint from registry IDs >=10000; the account row always
uses its registry ID, independently of the current admin predicate. Object IDs
have the registry's unique primary key and disjoint native/view/FK/module/catalog
namespaces; current native name uniqueness and FK deduplication yield one row
per identity. The finite principal domain uses the ordinary scalar-cardinality
owner. TOP(1) for the completed object domain is redundant, not suppression of a
scalar-query cardinality error. Restrict this owner to these constructions. */
/* A direct OBJECT_ID with a literal constraint kind can only yield an ID
from that declaration family. Preserve the actual nested lookup, current
database scope and identity comparison, even for cross-database addresses.
A transformed ID or a runtime kind requires the full object namespace. */
(define tsql_catalog_name_family (lambda (value) (match value
	((symbol sql_type_expr) ((symbol tsql_relational_scalar_call) factory '(_context _name kind)) "INT" nil)
	(if (identical? factory tsql_catalog_object_id_factory)
		(begin
			(define literal (tsql_catalog_unwrap kind))
			(if (string? literal) (tsql_catalog_constraint_family literal) nil)) nil)
	_ nil)))
(define tsql_catalog_name_query (lambda (database kind family value planning tx) (begin
	(define principal (equal? kind "principal"))
	(if (or principal (equal? kind "object")) true (error "unsupported catalog name intrinsic"))
	(define query (if principal (tsql_security_catalog_query database "database_principals")
		family (tsql_catalog_object_projection (tsql_catalog_native_constraint_objects database family false) '("name" "object_id"))
		(tsql_catalog_lookup_objects_query database)))
	(define key (if principal "principal_id" "object_id"))
	(define alias (binding_fresh_alias (binding_collect_string_catalog value '()) "__tsql_name_lookup"))
	(list 'inner_select (make_query_block database
		(list (list alias database query false nil nil))
		(list "name" (list 'get_column alias false "name" false))
		(list 'sql_compile_expr (list 'tsql_comparison_compiler "eq")
			(list 'get_column alias false key false) (tsql_implicit_cast_expr value "INT" '()))
		nil nil nil (if principal nil 1) nil '() '() '())))))

/* Identity observation uses the native database relation. Its actual
allocator read below remains a lazy, authority-checked intrinsic; enumerating
the namespace never executes unrelated view definitions or allocator state. */


/* The selected database comes from the actual actor/transaction-owned producer,
not a worker-local account check. Public names use the transaction's
descriptive namespace. Compare the observed generation with the declaration
before consuming either value. Owned temporary inputs and direct calls without
a transaction still require the actual handle. Only native-missing names enter
the existing view lookup; unrelated pending view writers cannot affect a native
observation through a gratuitous system.views scan. */
(define tsql_identity_value (close_procedure ((lambda (relation private? describe view_name find_view parse_integer query_block? qb_sources state_reader decode_ir restore_code restore_layout)
	(lambda (database name kind tx) (begin
		(define public? (if (nil? tx) false (not (private? name))))
		(define native (if public? (describe database name tx) (relation database name tx)))
		(if (nil? native) (begin
			(define view (view_name database name tx))
			(if (nil? view) nil (begin
				(define serialized (nth (find_view tx database view) 2))
				(define query (if (nil? serialized) nil (restore_layout (restore_code (decode_ir serialized)))))
				(if (and (query_block? query) (> (count (qb_sources query)) 1)) nil
					(error "IDENT_CURRENT view identity lineage is not supported")))))
			(begin
				(define declared (find (if public? (describe_columns native) (show native "columns" tx))
					(lambda (column) (equal? (column "Extra") "auto_increment")) nil))
				(if (nil? declared) nil (begin
					(define identity (if public? (describe_identity native) (show native "identity" tx)))
					(define observation (if public? (describe_table_ids tx database name true) (state_reader native tx)))
					(if (nil? observation) (error "IDENT_CURRENT allocator generation is unavailable") true)
					(if (or (nil? identity) (not (equal? identity (observation "table_uuid"))))
						(error "IDENT_CURRENT allocator generation is unavailable") true)
					(define issued (observation "issued"))
					(define current (if (equal? kind "seed") (coalesceNil (declared "GenerationStart") (observation "start"))
						(not (nil? (observation "current"))) (observation "current")
						(nil? issued) nil
						(not issued) (observation "start")
						(observation "high_allocated") (observation "high") nil))
					(if (nil? current)
						(error "IDENT_CURRENT allocator provenance is unavailable for this table")
						(parse_integer current)))))))))
	tsql_native_relation_handle sql_private_relation? tsql_native_description_input tsql_view_name sql_find_view tsql_parse_integer query_block? qb_sources table_id_state
	json_decode_scmer restore_storage_code sql_restore_source_layout)))
(define tsql_identity_query (lambda (database name kind planning tx) (begin
	(define names (binding_collect_string_catalog name '()))
	(define input_alias (binding_fresh_alias names "__tsql_identity_input"))
	(define alias (binding_fresh_alias (set_assoc names input_alias true) "__tsql_identity_current"))
	/* The existing FROM-less relational operand owns exactly one evaluation
	of the name expression. Both selection and the lazy projection consume its
	exported column, including for volatile or error-producing expressions. */
	(define input (make_query_block database '()
		(list "name" (tsql_implicit_cast_expr name "NVARCHAR" '(776))) true
		nil nil nil nil nil '() '() (list (list 'lateral true))))
	(define source (tsql_catalog_native_source alias "databases"))
	(define column (lambda (field) (list 'get_column alias false
		(if (equal? field "database") "schema_name" field) false)))
	(define argument (list 'get_column input_alias false "name" false))
	(define options (list 'list "tsql_import_target" (list 'session "tsql_import_target")
		"tsql_import_source" (list 'session "tsql_import_source")))
	(define address (lambda (field) (list tsql_catalog_address_field database argument options field)))
	(define matches (list 'and
		(list tsql_metadata_visible? (tsql_actor_formula) (column "database") true)
		(list 'equal?? (address "owner") "dbo")
		(list 'equal? (address "database") (column "database"))))
	(list 'inner_select (make_query_block database
		(list (list input_alias database input false nil nil) source)
		/* Physical projection preparation may precede WHERE. Keep the same
		lazy selector around the read itself, not just in the row predicate. */
		(list "current_value" (list 'sql_type_expr (list 'if matches
			(list tsql_identity_value (column "database") (address "name") kind 'tx) nil)
			(list "NUMERIC" '(38 0)) nil)) matches nil nil nil nil nil '() '()
		(list (list 'fresh_invocation true)))))))
(define tsql_identity_call (lambda (database value kind)
	(list 'sql_type_expr
		(list 'tsql_relational_scalar_call
			(close_procedure ((lambda (database kind lookup)
				(lambda (arguments _outer_sources _policy planning tx)
					(lookup database (car arguments) kind planning tx))) database kind tsql_identity_query))
			(list value))
		(list "NUMERIC" '(38 0)) nil)))

/* Intrinsic arguments belong to the calling SQL scope. Reuse relational
call expansion so unqualified names bind before a catalog source with the
same column name is introduced by the lookup. The factory keeps syntax only.
Its public sysname contract belongs to this frontend constructor, before
CASE/UNION type resolution and independently of the delayed catalog query. */
/* sql_allocate_registry_number validates positive INTs on both fresh
and existing identities. Only a declared INT literal can prove absence
without executing a conversion. Principals include zero. */
(define tsql_outside_object_domain? (lambda (value)
	(match value
		((symbol sql_type_expr) n "INT" nil) (and (number? n) (<= n 0))
		_ false)))
/* The producer's stable object identity functionally determines these
name and classification fields. Its current-invocation producer already enforces database
membership and login incarnation; rechecking worker-local accounts would violate
that authority. Reuse only a direct bound object_id from that exact current-database
catalog, retaining the NULL-extension guard. Computed and ordinary inputs use lookup. */
(define tsql_catalog_object_row (lambda (database object sources)
	(match (tsql_catalog_unwrap object)
		((symbol get_column) owner _owner_ic field _column_ic) (begin
			(define source (find sources (lambda (src) (equal? (source_alias src) owner)) nil))
			(define relation (if (nil? source) nil (source_relation source)))
			(define facts (if (union_block? relation) (union_facts relation)
				(query_block? relation) (qb_facts relation) '()))
			(define current (and (equal? field "object_id")
				(equal? (qassoc_get facts 'tsql_object_catalog nil) database)))

			(if current (list owner false)
				(and (equal? field "id") (query_block? relation)
					(equal? (qassoc_get facts 'tsql_legacy_catalog "") "sysobjects")
					(equal? (qb_schema relation) database)) (list owner true)
				nil))
		((quote get_column) owner owner_ic field column_ic)
		(tsql_catalog_object_row database (list (symbol "get_column") owner owner_ic field column_ic) sources)
		_ nil)))

(define tsql_catalog_name_call (lambda (database kind value)
	(list (quote sql_type_expr)
		/* A supplied literal NULL has no object name. Keep its protected
		marker and declared sysname contract without constructing a lookup. */
		(if (and (equal? kind "object")
			(or (nil? value) (logical_sql_null_literal? value))) value
			(and (equal? kind "object") (tsql_outside_object_domain? value)) nil
			(list (quote tsql_relational_scalar_call)
				(close_procedure ((lambda (database kind family lookup object_row)
					(lambda (arguments sources _policy planning tx) (begin
						(define id (car arguments))
						(match (if (equal? kind "object") (object_row database id sources) nil)
							'(owner false) (list 'if (list 'nil? id) nil (list 'get_column owner false "name" false))
							_ (lookup database kind family id planning tx)))))
					database kind (tsql_catalog_name_family value) tsql_catalog_name_query tsql_catalog_object_row))
				(list value)))
		(list "NVARCHAR" '(128)) '("utf8mb4_general_ci" 4))))

/* OBJECTPROPERTY classification reads exactly the current catalog object kind,
including native identity, source declarations and the finite sys-view directory.
Neither a stale registry ID nor database access alone establishes existence.
https://learn.microsoft.com/en-us/sql/t-sql/functions/objectproperty-transact-sql
SQL Server 2022 reference: https://dbfiddle.uk/inz585N_ */
(define tsql_object_property_classifications
	(list "ischeckcnst" '("C") "isconstraint" '("C" "D" "F" "PK" "UQ")
		"isdefaultcnst" '("D") "isextendedproc" '("X")
		"isforeignkey" '("F") "isinlinefunction" '("IF") "isprimarykey" '("PK")
		"isprocedure" '("P" "PC" "X" "RF") "isqueue" '("SQ") "isreplproc" '("RF")
		"isrule" '("R") "isscalarfunction" '("FN" "FS") "issystemtable" '("S")
		"istable" '("U" "S" "IT") "istablefunction" '("IF" "TF" "FT")
		"istrigger" '("TR" "TA") "isuniquecnst" '("UQ") "isusertable" '("U")
		"isview" '("V") "isexecuted" '("V" "P" "PC" "X" "RF" "FN" "FS" "IF" "TF" "FT" "TR" "TA")))
(define tsql_object_property_pending '("cnstisclustkey" "cnstiscolumn" "cnstisdeletecascade"
	"cnstisdisabled" "cnstisnonclustkey" "cnstisnotrepl" "cnstisnottrusted" "cnstisupdatecascade"
	"execisaftertrigger" "execisansinullson" "execisdeletetrigger" "execisfirstdeletetrigger"
	"execisfirstinserttrigger" "execisfirstupdatetrigger" "execisinserttrigger" "execisinsteadoftrigger"
	"execislastdeletetrigger" "execislastinserttrigger" "execislastupdatetrigger" "execisquotedidenton"
	"execisstartup" "execistriggerdisabled" "execistriggernotforrepl" "execisupdatetrigger" "execiswithnativecompilation"
	"hasaftertrigger" "hasdeletetrigger" "hasinserttrigger" "hasinsteadoftrigger" "hasupdatetrigger"
	"isansinullson" "isdefault" "isdeterministic" "isencrypted" "isindexed" "isindexable" "isquotedidenton"
	"isschemabound" "issystemverified" "ownerid" "schemaid" "tabledeletetrigger" "tabledeletetriggercount"
	"tablefulltextmergestatus" "tablefulltextbackgroundupdateindexon" "tablefulltextcatalogid"
	"tablefulltextchangetrackingon" "tablefulltextdocsprocessed" "tablefulltextfailcount" "tablefulltextitemcount"
	"tablefulltextkeycolumn" "tablefulltextpendingchanges" "tablefulltextpopulatestatus" "tablehasactivefulltextindex"
	"tablehascheckcnst" "tablehasclustindex" "tablehasdefaultcnst" "tablehasdeletetrigger" "tablehasforeignkey"
	"tablehasforeignref" "tablehasidentity" "tablehasindex" "tablehasinserttrigger" "tablehasnonclustindex"
	"tablehasprimarykey" "tablehasrowguidcol" "tablehastextimage" "tablehastimestamp" "tablehasuniquecnst"
	"tablehasupdatetrigger" "tablehasvardecimalstorageformat" "tableinserttrigger" "tableinserttriggercount"
	"tableisfake" "tableislockedonbulkload" "tableismemoryoptimized" "tableispinned" "tabletextinrowlimit"
	"tableupdatetrigger" "tableupdatetriggercount" "tablehascolumnset" "tabletemporaltype"))
(define tsql_object_property_value (close_procedure ((lambda (classifications pending)
	(lambda (kind shipped property)
		(if (nil? property) nil (begin
			(define property (toLower (regexp_replace property " +$" "")))
			(define kinds (classifications property))
			(if kinds (if (has? kinds kind) 1 0)
				(equal? property "ismsshipped") (if shipped 1 0)
				(has? pending property) (error "OBJECTPROPERTY metadata is not implemented for " property)
				nil))))) tsql_object_property_classifications tsql_object_property_pending)))
(define tsql_catalog_property_query (lambda (database object property planning tx) (begin
	(define query (tsql_catalog_lookup_objects_query database))
	(define alias (binding_fresh_alias (binding_collect_string_catalog (list object property) '()) "__tsql_property_lookup"))
	(define column (lambda (name) (list 'get_column alias false name false)))
	(list 'inner_select (make_query_block database
		(list (list alias database query false nil nil))
		(list "value" (list 'sql_type_expr (list tsql_object_property_value
			(column "type") (column "is_ms_shipped") (tsql_implicit_cast_expr property "NVARCHAR" '(128))) "INT" nil))
		(list 'sql_compile_expr (list 'tsql_comparison_compiler "eq")
			(column "object_id") (tsql_implicit_cast_expr object "INT" '()))
		nil nil nil 1 nil '() '() '())))))
(define tsql_catalog_property_from_row (lambda (database object property sources)
	(match (tsql_catalog_object_row database object sources)
		'(owner legacy)
		/* Legacy xtype preserves PK and UQ where type reports K. Only
		classifications depend exclusively on xtype. Dynamic properties
		and IsMSShipped still need the complete object lookup. */
		(if (or (not legacy)
			(and (string? (tsql_catalog_unwrap property))
				(not (nil? (tsql_object_property_classifications
					(toLower (regexp_replace (tsql_catalog_unwrap property) " +$" "")))))))
			(list 'sql_type_expr (list 'if
				(list 'not (list 'nil? object))
				(list tsql_object_property_value
					(list 'get_column owner false (if legacy "xtype" "type") false)
					(if legacy nil (list 'get_column owner false "is_ms_shipped" false))
					(tsql_implicit_cast_expr property "NVARCHAR" '(128))) nil) "INT" nil) nil)
		_ nil)))
(define tsql_catalog_property_factory (close_procedure ((lambda (lookup from_row)
	(lambda (arguments outer_sources _policy planning tx) (begin
		(define database (car arguments))
		(define object (cadr arguments))
		(define property (nth arguments 2))
		(define direct (from_row database object property outer_sources))
		(if (nil? direct) (lookup database object property planning tx) direct))))
	tsql_catalog_property_query tsql_catalog_property_from_row)))
(define tsql_catalog_property_call (lambda (database object property)
	(list 'sql_type_expr
		/* A literal NULL key cannot match a catalog row. Only elide the
		lookup for an inert property literal. Other expressions still need
		their caller bindings and conversion checks. */
		(if (and (or (nil? object) (logical_sql_null_literal? object))
			(string? (tsql_catalog_unwrap property))) object
			(list 'tsql_relational_scalar_call tsql_catalog_property_factory
				(list database object property))) "INT" nil)))

/* All forms use the current visible catalog. A column must exist in that
object's real metadata; an unknown ID/name or a retired identity returns NULL.
Native membership gives the complete database capability set. System catalog
views remain read-only declarations, independently of the account's authority.
SQL Server 2022 reference: https://dbfiddle.uk/ZelE9QQJ */
(define tsql_permissions_column (close_procedure ((lambda (access)
	(lambda (id) (begin
		/* The visible column producer already established current existence and
		database authority. Its registry ID has one durable namespace record. */
		(define incarnation (scan_lookup nil (table "system" false "tsql_object_ids" false nil) access (list id)))
		(if (regexp_test incarnation "^catalog:sys\\.") 1 7))))
	(list (compiled_scan_access_header 1 "value" 1 -1)
		(scan_boundary "equal" "id" 0 0 true true "" false) "incarnation"))))
(define tsql_catalog_permissions_query (lambda (database arguments planning tx) (begin
	(if (<= (count arguments) 2) true (error "PERMISSIONS accepts at most two arguments"))
	(define alias (binding_fresh_alias (binding_collect_string_catalog arguments '()) "__tsql_permissions_object"))
	(define column (lambda (name) (list 'get_column alias false name false)))
	(if (empty_list? arguments)
		/* Native CONTROL supplies the complete existing statement mask.
		Do not enumerate explicit grants just to rediscover this independent
		positive capability or acquire a new catalog owner for a scalar probe. */
		(list 'inner_select (make_query_block database '()
			(list "value" (list 'sql_type_expr
				(list tsql_permissions_statements database (tsql_actor_formula)) "INT" nil))
			(list tsql_metadata_visible? (tsql_actor_formula) database false)
			nil nil nil nil nil '() '() (list (list 'fresh_invocation true))))
		(equal? (count arguments) 2) (begin
			/* Column metadata itself owns both object identity and column
			existence. Joining it back to every object-catalog UNION branch
			would repeat the same current metadata domain unnecessarily. */
			(list 'inner_select (make_query_block database
				(list (list alias database (tsql_catalog_columns_query database true) false nil nil))
				(list "value" (list 'sql_type_expr (list tsql_permissions_column (column "object_id")) "INT" nil))
				(list 'and
					(list 'sql_compile_expr (list 'tsql_comparison_compiler "eq")
						(column "object_id") (tsql_implicit_cast_expr (car arguments) "INT" '()))
					(list 'sql_compile_expr (list 'tsql_comparison_compiler "eq")
						(column "name") (tsql_implicit_cast_expr (cadr arguments) "NVARCHAR" '(128))))
				nil nil nil nil nil '() '() '())))
		(begin
			(define objects (tsql_catalog_lookup_objects_query database))
			(define sources (list (list alias database objects false nil nil)))
			(define condition (list 'sql_compile_expr (list 'tsql_comparison_compiler "eq")
				(column "object_id") (tsql_implicit_cast_expr (car arguments) "INT" '())))
			(define expression (list tsql_permissions_object (column "type") (column "is_ms_shipped")))
			(list 'inner_select (make_query_block database sources
				(list "value" (list 'sql_type_expr expression "INT" nil))
				condition nil nil nil nil nil '() '() '())))))))
(define tsql_catalog_permissions_call (lambda (database arguments)
	(list 'sql_type_expr
		(list 'tsql_relational_scalar_call
			(close_procedure ((lambda (database lookup)
				(lambda (arguments _outer_sources _policy planning tx)
					(lookup database arguments planning tx))) database tsql_catalog_permissions_query))
			arguments) "INT" nil)))

/* Register actual values after their lexical captures have been closed. The
common final-code publisher owns sharing across every SQL frontend and scalar
compiler; logical metadata expressions continue to carry real callables. */
/* OBJECT_ID checks the current login incarnation and maps the declaration
through the executing database's display registry. Both are node-local. */
(register_queryplan_origin_projections (list tsql_object_id_value))
(register_queryplan_callables (list tsql_catalog_alias_key tsql_catalog_native_column tsql_catalog_native_length tsql_catalog_type_dimension tsql_catalog_native_rowguid tsql_catalog_native_selected? tsql_actor_value tsql_object_id_value
	tsql_native_object_id tsql_metadata_visible? tsql_object_registry_id
	tsql_catalog_relation_id tsql_catalog_constraint_id tsql_catalog_module_id tsql_catalog_declaration_id
	tsql_module_catalog_parameter_identity tsql_module_catalog_parameter_display_reference sql_definition_id sql_view_display_reference
	tsql_source_module_kind tsql_source_language_profile tsql_catalog_default_definition
	tsql_catalog_default_field tsql_catalog_default_comment tsql_catalog_address_database tsql_catalog_address_field tsql_catalog_address_selection
	tsql_catalog_actor_field tsql_object_property_value tsql_permissions_statements
	tsql_permissions_object tsql_permissions_column))
