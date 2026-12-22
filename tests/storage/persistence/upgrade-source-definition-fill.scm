/* Copyright (C) 2026 Carl-Philip Haensch */
/* SPDX-License-Identifier: GPL-3.0-or-later */
(begin
  (define s (newsession)) (s "username" "root") (s "schema" "memcp-tests")
  (define run (lambda (text) (begin
    (define out (newsession)) (out "rows" '())
    (tsql_execute_request "memcp-tests" text s nil 0
      (lambda (row) (out "rows" (append (out "rows") row))) (lambda fields true))
    (out "rows"))))
  (define number (lambda (name kind)
    ((car (run (concat "SELECT OBJECT_ID(N'" name "',N'" kind "') AS id"))) "id")))
  (run "CREATE TABLE up_definition_base(id INT PRIMARY KEY,label NVARCHAR(8))")
  (run "INSERT up_definition_base VALUES(1,N'first'),(2,NULL)")
  (run "CREATE PROCEDURE up_definition_p @value INT=5 WITH EXECUTE AS CALLER AS SELECT @value+2 AS value")
  (run "CREATE FUNCTION up_definition_fn(@value INT) RETURNS INT AS BEGIN RETURN @value+1; END")
  (run "CREATE FUNCTION up_definition_tf(@value INT) RETURNS @result TABLE(item INT,label NVARCHAR(8)) AS BEGIN INSERT @result VALUES(@value,N'first'); INSERT @result VALUES(@value+10,NULL); RETURN; END")
  (run "CREATE FUNCTION up_definition_if(@value INT) RETURNS TABLE AS RETURN SELECT @value AS item")
  (run "CREATE VIEW up_definition_view AS SELECT id,label FROM up_definition_base")
  /* Actual public bare-procedure constructor, not a guessed modern envelope. */
  (createprocedure "memcp-tests" "up_definition_raw_p" "tsql-procedure" "SELECT 17 AS value" '() false)
  /* Copy the actual OLD producer's declaration through its preexisting public API. */
  (define d (car (showprocedures "memcp-tests" "up_definition_fn")))
  (createprocedure "memcp-tests" "up_definition_raw_fn" (d "language") (d "source") (d "parameters") false)
  (define d (car (showprocedures "memcp-tests" "up_definition_tf")))
  (createprocedure "memcp-tests" "up_definition_raw_tf" (d "language") (d "source") (d "parameters") false)
  (define d (car (showprocedures "memcp-tests" "up_definition_if")))
  (createprocedure "memcp-tests" "up_definition_raw_if" (d "language") (d "source") (d "parameters") false)
  /* Actual historical five-field SAFE row. No introduced column or fake UUID. */
  (define v (sql_find_view nil "memcp-tests" "up_definition_view"))
  (insert (table "system" false "views" false nil) '("database" "name" "dialect" "sql" "ir")
    (list (list "memcp-tests" "up_definition_raw_view" (car v) (cadr v) (nth v 2))) '() nil false nil nil)
  true)
