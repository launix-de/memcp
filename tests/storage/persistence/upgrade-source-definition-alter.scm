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
  (run "ALTER PROCEDURE up_definition_p @value INT=5 WITH EXECUTE AS CALLER AS SELECT @value+20 AS value")
  (run "ALTER FUNCTION up_definition_fn(@value INT) RETURNS INT AS BEGIN RETURN @value+20; END")
  (run "ALTER FUNCTION up_definition_tf(@value INT) RETURNS @result TABLE(item INT,label NVARCHAR(8)) AS BEGIN INSERT @result VALUES(@value+20,N'after'); INSERT @result VALUES(@value+30,NULL); RETURN; END")
  (run "ALTER FUNCTION up_definition_if(@value INT) RETURNS TABLE AS RETURN SELECT @value+20 AS item")
  (run "ALTER PROCEDURE up_definition_raw_p @value INT=5 WITH EXECUTE AS CALLER AS SELECT @value+20 AS value")
  (run "ALTER FUNCTION up_definition_raw_fn(@value INT) RETURNS INT AS BEGIN RETURN @value+20; END")
  (run "ALTER FUNCTION up_definition_raw_tf(@value INT) RETURNS @result TABLE(item INT,label NVARCHAR(8)) AS BEGIN INSERT @result VALUES(@value+20,N'after'); INSERT @result VALUES(@value+30,NULL); RETURN; END")
  (run "ALTER FUNCTION up_definition_raw_if(@value INT) RETURNS TABLE AS RETURN SELECT @value+20 AS item")
  (run "ALTER VIEW up_definition_view AS SELECT id+10 AS id,label FROM up_definition_base")
  (run "ALTER VIEW up_definition_raw_view AS SELECT id+10 AS id,label FROM up_definition_base")
  true)
