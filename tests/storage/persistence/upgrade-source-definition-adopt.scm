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
    (with_autocommit s nil nil "upgrade source identity adoption" (lambda (tx) (begin
      (schema_read tx "system") (schema_read tx "memcp-tests")
      (define adopted (tsql_adopt_module_definition_identity tx "memcp-tests" "up_definition_p" (tsql_module_definition_binding tx "memcp-tests" "up_definition_p")))
      (list "up_definition_p" "P" (nth adopted 1) (nth adopted 3)))))
    (with_autocommit s nil nil "upgrade source identity adoption" (lambda (tx) (begin
      (schema_read tx "system") (schema_read tx "memcp-tests")
      (define adopted (tsql_adopt_module_definition_identity tx "memcp-tests" "up_definition_fn" (tsql_module_definition_binding tx "memcp-tests" "up_definition_fn")))
      (list "up_definition_fn" "FN" (nth adopted 1) (nth adopted 3)))))
    (with_autocommit s nil nil "upgrade source identity adoption" (lambda (tx) (begin
      (schema_read tx "system") (schema_read tx "memcp-tests")
      (define adopted (tsql_adopt_module_definition_identity tx "memcp-tests" "up_definition_tf" (tsql_module_definition_binding tx "memcp-tests" "up_definition_tf")))
      (list "up_definition_tf" "TF" (nth adopted 1) (nth adopted 3)))))
    (with_autocommit s nil nil "upgrade source identity adoption" (lambda (tx) (begin
      (schema_read tx "system") (schema_read tx "memcp-tests")
      (define adopted (tsql_adopt_module_definition_identity tx "memcp-tests" "up_definition_if" (tsql_module_definition_binding tx "memcp-tests" "up_definition_if")))
      (list "up_definition_if" "IF" (nth adopted 1) (nth adopted 3)))))
    (with_autocommit s nil nil "upgrade source identity adoption" (lambda (tx) (begin
      (schema_read tx "system") (schema_read tx "memcp-tests")
      (define adopted (tsql_adopt_module_definition_identity tx "memcp-tests" "up_definition_raw_p" (tsql_module_definition_binding tx "memcp-tests" "up_definition_raw_p")))
      (list "up_definition_raw_p" "P" (nth adopted 1) (nth adopted 3)))))
    (with_autocommit s nil nil "upgrade source identity adoption" (lambda (tx) (begin
      (schema_read tx "system") (schema_read tx "memcp-tests")
      (define adopted (tsql_adopt_module_definition_identity tx "memcp-tests" "up_definition_raw_fn" (tsql_module_definition_binding tx "memcp-tests" "up_definition_raw_fn")))
      (list "up_definition_raw_fn" "FN" (nth adopted 1) (nth adopted 3)))))
    (with_autocommit s nil nil "upgrade source identity adoption" (lambda (tx) (begin
      (schema_read tx "system") (schema_read tx "memcp-tests")
      (define adopted (tsql_adopt_module_definition_identity tx "memcp-tests" "up_definition_raw_tf" (tsql_module_definition_binding tx "memcp-tests" "up_definition_raw_tf")))
      (list "up_definition_raw_tf" "TF" (nth adopted 1) (nth adopted 3)))))
    (with_autocommit s nil nil "upgrade source identity adoption" (lambda (tx) (begin
      (schema_read tx "system") (schema_read tx "memcp-tests")
      (define adopted (tsql_adopt_module_definition_identity tx "memcp-tests" "up_definition_raw_if" (tsql_module_definition_binding tx "memcp-tests" "up_definition_raw_if")))
      (list "up_definition_raw_if" "IF" (nth adopted 1) (nth adopted 3)))))
    (with_autocommit s nil nil "upgrade source identity adoption" (lambda (tx) (begin
      (schema_read tx "system") (schema_read tx "memcp-tests")
      (define adopted (tsql_adopt_view_definition_identity tx "memcp-tests" "up_definition_view"))
      (list "up_definition_view" "V" (nth adopted 1) (nth adopted 3)))))
    (with_autocommit s nil nil "upgrade source identity adoption" (lambda (tx) (begin
      (schema_read tx "system") (schema_read tx "memcp-tests")
      (define adopted (tsql_adopt_view_definition_identity tx "memcp-tests" "up_definition_raw_view"))
      (list "up_definition_raw_view" "V" (nth adopted 1) (nth adopted 3)))))
  ))
