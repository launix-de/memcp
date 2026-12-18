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
  (list
    (list "up_definition_p" "P" (number "up_definition_p" "P") ((car (showprocedures "memcp-tests" "up_definition_p")) "parameters")
      (map (run "EXEC up_definition_p") (lambda (row) (list (row "value")))))
    (list "up_definition_fn" "FN" (number "up_definition_fn" "FN") ((car (showprocedures "memcp-tests" "up_definition_fn")) "parameters")
      (map (run "SELECT dbo.up_definition_fn(5) AS value") (lambda (row) (list (row "value")))))
    (list "up_definition_tf" "TF" (number "up_definition_tf" "TF") ((car (showprocedures "memcp-tests" "up_definition_tf")) "parameters")
      (map (run "SELECT item,label FROM dbo.up_definition_tf(5) ORDER BY item") (lambda (row) (list (row "item") (row "label")))))
    (list "up_definition_if" "IF" (number "up_definition_if" "IF") ((car (showprocedures "memcp-tests" "up_definition_if")) "parameters")
      (map (run "SELECT item FROM dbo.up_definition_if(5)") (lambda (row) (list (row "item")))))
    (list "up_definition_raw_p" "P" (number "up_definition_raw_p" "P") ((car (showprocedures "memcp-tests" "up_definition_raw_p")) "parameters")
      (map (run "EXEC up_definition_raw_p") (lambda (row) (list (row "value")))))
    (list "up_definition_raw_fn" "FN" (number "up_definition_raw_fn" "FN") ((car (showprocedures "memcp-tests" "up_definition_raw_fn")) "parameters")
      (map (run "SELECT dbo.up_definition_raw_fn(5) AS value") (lambda (row) (list (row "value")))))
    (list "up_definition_raw_tf" "TF" (number "up_definition_raw_tf" "TF") ((car (showprocedures "memcp-tests" "up_definition_raw_tf")) "parameters")
      (map (run "SELECT item,label FROM dbo.up_definition_raw_tf(5) ORDER BY item") (lambda (row) (list (row "item") (row "label")))))
    (list "up_definition_raw_if" "IF" (number "up_definition_raw_if" "IF") ((car (showprocedures "memcp-tests" "up_definition_raw_if")) "parameters")
      (map (run "SELECT item FROM dbo.up_definition_raw_if(5)") (lambda (row) (list (row "item")))))
    (list "up_definition_view" "V" (number "up_definition_view" "V") (sql_find_view nil "memcp-tests" "up_definition_view")
      (map (run "SELECT id,label FROM up_definition_view ORDER BY id") (lambda (row) (list (row "id") (row "label")))))
    (list "up_definition_raw_view" "V" (number "up_definition_raw_view" "V") (sql_find_view nil "memcp-tests" "up_definition_raw_view")
      (map (run "SELECT id,label FROM up_definition_raw_view ORDER BY id") (lambda (row) (list (row "id") (row "label")))))
  ))
