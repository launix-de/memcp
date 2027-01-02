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
    (with_autocommit s nil nil "upgrade source identity read" (lambda (tx) (begin
      (schema_read tx "system") (schema_read tx "memcp-tests")
      (define actual (tsql_module_definition_identity (cadr (tsql_module_definition_binding tx "memcp-tests" "up_definition_p"))))
      (list "up_definition_p" "P" (nth actual 1) (nth actual 3)))))
    (with_autocommit s nil nil "upgrade source identity read" (lambda (tx) (begin
      (schema_read tx "system") (schema_read tx "memcp-tests")
      (define actual (tsql_module_definition_identity (cadr (tsql_module_definition_binding tx "memcp-tests" "up_definition_fn"))))
      (list "up_definition_fn" "FN" (nth actual 1) (nth actual 3)))))
    (with_autocommit s nil nil "upgrade source identity read" (lambda (tx) (begin
      (schema_read tx "system") (schema_read tx "memcp-tests")
      (define actual (tsql_module_definition_identity (cadr (tsql_module_definition_binding tx "memcp-tests" "up_definition_tf"))))
      (list "up_definition_tf" "TF" (nth actual 1) (nth actual 3)))))
    (with_autocommit s nil nil "upgrade source identity read" (lambda (tx) (begin
      (schema_read tx "system") (schema_read tx "memcp-tests")
      (define actual (tsql_module_definition_identity (cadr (tsql_module_definition_binding tx "memcp-tests" "up_definition_if"))))
      (list "up_definition_if" "IF" (nth actual 1) (nth actual 3)))))
    (with_autocommit s nil nil "upgrade source identity read" (lambda (tx) (begin
      (schema_read tx "system") (schema_read tx "memcp-tests")
      (define actual (tsql_module_definition_identity (cadr (tsql_module_definition_binding tx "memcp-tests" "up_definition_raw_p"))))
      (list "up_definition_raw_p" "P" (nth actual 1) (nth actual 3)))))
    (with_autocommit s nil nil "upgrade source identity read" (lambda (tx) (begin
      (schema_read tx "system") (schema_read tx "memcp-tests")
      (define actual (tsql_module_definition_identity (cadr (tsql_module_definition_binding tx "memcp-tests" "up_definition_raw_fn"))))
      (list "up_definition_raw_fn" "FN" (nth actual 1) (nth actual 3)))))
    (with_autocommit s nil nil "upgrade source identity read" (lambda (tx) (begin
      (schema_read tx "system") (schema_read tx "memcp-tests")
      (define actual (tsql_module_definition_identity (cadr (tsql_module_definition_binding tx "memcp-tests" "up_definition_raw_tf"))))
      (list "up_definition_raw_tf" "TF" (nth actual 1) (nth actual 3)))))
    (with_autocommit s nil nil "upgrade source identity read" (lambda (tx) (begin
      (schema_read tx "system") (schema_read tx "memcp-tests")
      (define actual (tsql_module_definition_identity (cadr (tsql_module_definition_binding tx "memcp-tests" "up_definition_raw_if"))))
      (list "up_definition_raw_if" "IF" (nth actual 1) (nth actual 3)))))
    (with_autocommit s nil nil "upgrade source identity read" (lambda (tx) (begin
      (schema_read tx "system") (schema_read tx "memcp-tests")
      (define actual (sql_view_definition_identity tx "memcp-tests" "up_definition_view"))
      (list "up_definition_view" "V" (nth actual 1) (nth actual 3)))))
    (with_autocommit s nil nil "upgrade source identity read" (lambda (tx) (begin
      (schema_read tx "system") (schema_read tx "memcp-tests")
      (define actual (sql_view_definition_identity tx "memcp-tests" "up_definition_raw_view"))
      (list "up_definition_raw_view" "V" (nth actual 1) (nth actual 3)))))
  ))
