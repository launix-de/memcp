/*
Copyright (C) 2026  Carl-Philip Haensch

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

/* Dashboard: admin-only live metrics via WebSocket */

/* Parallel scan reduction may represent an empty result as nil or (). */
(define dashboard_auth_row_present? (lambda (row)
	(not (empty_list? row))))

/* check admin credentials against system.user table */
(define dashboard_check_admin (lambda (req) (begin
	(set pw (scan_lookup nil (table "system" false "user" false nil)
		(list 373834222010370 (scan_boundary "equal" "username" 0 0 true true "" false) "password" "admin")
		(list (req "username") (lambda (password admin) (list password admin)))))
	(if (not (dashboard_auth_row_present? pw)) false
		(and (equal? (car pw) (password (req "password"))) (car (cdr pw))))
)))

/* check any authenticated user (returns admin flag or false) */
(define dashboard_check_user (lambda (req) (begin
	(set pw (scan_lookup nil (table "system" false "user" false nil)
		(list 373834222010370 (scan_boundary "equal" "username" 0 0 true true "" false) "password" "admin")
		(list (req "username") (lambda (password admin) (list password admin)))))
	(if (not (dashboard_auth_row_present? pw)) nil
		(if (equal? (car pw) (password (req "password"))) (equal? (car (cdr pw)) 1) nil))
)))

/* send 401 with WWW-Authenticate header */
(define dashboard_send_401 (lambda (res) (begin
	((res "header") "Content-Type" "text/plain")
	((res "header") "WWW-Authenticate" "Basic realm=\"MemCP Dashboard\"")
	((res "status") 401)
	((res "print") "Unauthorized")
)))

/* list databases visible to a user: admin sees all, non-admin sees system.access entries */
(define dashboard_user_databases (lambda (username is_admin) (begin
	(if is_admin (show)
		(begin
			/* build list of db names the user has access to; nil neutral avoids pre-call quirk */
			(define allowed (scan nil (table "system" false "access" false nil)
				(list 369436175368192 (scan_boundary "equal" "username" 0 0 true true "" false)) (list username)
				'() (lambda () true)
				'("database") (lambda (acc db) (if (nil? db) acc (cons db (if (nil? acc) (list) acc))))
				nil (lambda (a b) (merge (list a b)))))
			(filter (show) (lambda (db) (has? allowed db)))
		)
	)
)))

/* rolling errors/sec: sample error_log_counter every 10 pushes (~1s) */
(set eps_state (newsession))
(eps_state "prev_count" 0)
(eps_state "ticks" 0)
(eps_state "eps" 0)

(define eps_tick (lambda () (begin
	(eps_state "ticks" (+ (eps_state "ticks") 1))
	(if (>= (eps_state "ticks") 10) (begin
		(define curr (error_log_counter "count"))
		(eps_state "eps" (- curr (eps_state "prev_count")))
		(eps_state "prev_count" curr)
		(eps_state "ticks" 0)
	) true)
)))

/* WebSocket push loop: send metrics JSON every 100ms */
(define dashboard_push (lambda (send) (begin
	(eps_tick)
	(define s (stat))
	(send 1 (json_encode_assoc (list
		"cpu" (cpu_usage)
		"mem_available" (s "mem_available")
		"mem_total" (s "mem_total")
		"shard" (list "current_memory" (s "shard_memory") "persisted_budget" (s "persisted_budget") "memory_budget" (s "shard_budget") "persisted_memory" (s "persisted_memory") "cache_entry_count" (s "cache_entry_count") "cache_entry_size" (s "cache_entry_size"))
		"maintenance" (list "current_memory" (s "maintenance_memory") "peak_memory" (s "maintenance_memory_peak") "memory_budget" (s "maintenance_memory_budget"))
		"process_memory" (s "process_memory")
		"connections" (active_connections)
		"max_connections" (max_connections)
		"rps" (requests_per_second)
		"eps" (eps_state "eps")
	)))
	(sleep 0.1)
	(dashboard_push send)
)))

/* check if user has access to a specific database */
(define dashboard_has_db_access (lambda (username is_admin dbname)
	(if is_admin true
		(scan_lookup nil (table "system" false "access" false nil)
			(list 371635467059200
				(scan_boundary "equal" "username" 0 0 true true "" false)
				(scan_boundary "equal" "database" 1 1 true true "" false)) (list username dbname))
	)
))

/* helper: authenticate + check db access; returns is_admin or sends error */
(define dashboard_check_db (lambda (req res dbname body)
	(begin
		(define is_admin (dashboard_check_user req))
		(if (nil? is_admin) (dashboard_send_401 res)
			(if (dashboard_has_db_access (req "username") is_admin dbname) (body is_admin)
				(begin ((res "status") 403) ((res "header") "Content-Type" "text/plain") ((res "print") "Access denied"))
			)
		)
	)
))

/* Resident table total includes metadata and all child allocations. Never use
eviction registrations or planner snapshots as a substitute for resident RAM. */
(define dashboard_table_size (lambda (db tbl)
	((show db tbl "memory") "size_bytes")
))

/* helper: join list of JSON strings into a JSON array */
(define dashboard_json_array (lambda (items)
	(if (or (nil? items) (equal? (count items) 0)) "[]" (concat "[" (reduce items (lambda (a b) (concat a "," b))) "]"))
))

/* helper: send JSON response with proper Content-Type */
(define dashboard_send_json (lambda (res body) (begin
	((res "header") "Content-Type" "application/json")
	((res "print") body)
)))

/* helper: build JSON for a single user entry (takes username string) */
(define dashboard_build_user_json (lambda (uname) (begin
	(set is_adm (scan_lookup nil (table "system" false "user" false nil) (list 372734710317056 (scan_boundary "equal" "username" 0 0 true true "" false) "admin") (list uname)))
	/* get database access for non-admins */
	(set dbs_csv (if is_adm ""
		(scan nil (table "system" false "access" false nil)
			(list 369436175368192 (scan_boundary "equal" "username" 0 0 true true "" false)) (list uname)
			'() (lambda () true)
			'("database") (lambda (acc db) (if (equal? acc "") (json_encode db) (concat acc "," (json_encode db))))
			"" (lambda (a b) (if (equal? a "") b (if (equal? b "") a (concat a "," b)))))))
	(concat "{\"username\":" (json_encode uname)
		",\"admin\":" (if is_adm "true" "false")
		",\"databases\":[" dbs_csv "]}")
)))

/* hook into http_handler */
(define http_handler (begin
	(set old_handler http_handler)
	/* register Dashboard in service registry */
	(if (not (nil? service_registry)) (begin
		(service_registry "Dashboard" (list (arg "api-port" (env "PORT" "4321")) "/dashboard" "GET, WebSocket"))
	))
	(lambda (req res) (begin
		(define session (req "__session"))
		(match (req "path")
			/* API: user/access overview shared by the Users and Databases views. */
			"/dashboard/api/users" (begin
				(if (dashboard_check_admin req)
					(dashboard_send_json res (dashboard_json_array
						(scan nil (table "system" false "user" false nil) '(369435906932736) '()
							'() (lambda () true) '("username")
							(lambda (acc username) (cons (dashboard_build_user_json username) acc))
							'() (lambda (a b) (merge (list a b))))))
					(dashboard_send_401 res))
			)
			/* API: persistent storage failure hooks (admin only) */
			"/dashboard/api/storage-failure-hooks/save" (begin
				(if (dashboard_check_admin req) (begin
					(define payload (json_decode ((req "body"))))
					(storage_failure_hook_save
						(payload "name") (payload "enabled") (payload "classes")
						(payload "cooldown_seconds") (payload "source"))
					(dashboard_send_json res "{\"ok\":true}")
				) (dashboard_send_401 res))
			)
			"/dashboard/api/storage-failure-hooks/delete" (begin
				(if (dashboard_check_admin req) (begin
					(define payload (json_decode ((req "body"))))
					(storage_failure_hook_delete (payload "name"))
					(dashboard_send_json res "{\"ok\":true}")
				) (dashboard_send_401 res))
			)
			"/dashboard/api/storage-failure-hooks" (begin
				(if (dashboard_check_admin req)
					(dashboard_send_json res (dashboard_json_array
						(map (storage_failure_hook_rows) (lambda (row) (json_encode_assoc row)))))
					(dashboard_send_401 res))
			)
			/* API: list databases (admin: all, non-admin: filtered by system.access) */
			"/dashboard/api/databases" (begin
				(define is_admin (dashboard_check_user req))
				(if (nil? is_admin) (dashboard_send_401 res) (begin
					(define dbs (dashboard_user_databases (req "username") is_admin))
					(define items (map dbs (lambda (db) (begin
						(define tables (show db))
						(define maintenance (maintenance_capabilities db))
						(define table_count (if (nil? tables) 0 (count tables)))
						(define total_size (if (nil? tables) 0
							(reduce (map tables (lambda (tbl) (dashboard_table_size db tbl))) (lambda (a b) (+ a b)) 0)))
						(json_encode_assoc (list
							"name" db
							"tables" table_count
							"size_bytes" total_size
							"maintenance_class" (maintenance "Class")
							"can_drop" (maintenance "CanDrop")
							"can_truncate" (maintenance "CanTruncate")))
					))))
					(dashboard_send_json res (dashboard_json_array items))
				))
			)
			/* API: shard column detail with compression types */
			(regex "^/dashboard/api/db/([^/]+)/([^/]+)/shard/([0-9]+)$" _ dbname tblname shardidx) (begin
				(dashboard_check_db req res dbname (lambda (is_admin) (begin
					(define sidx (simplify shardidx))
					(define shardinfo (show dbname tblname sidx true))
					(define cols (shardinfo "columns"))
					(define indexes (shardinfo "indexes"))
					(define main_count (shardinfo "main_count"))
					(define delta_count (shardinfo "delta"))
					(define deletions (shardinfo "deletions"))
					(define shard_size (shardinfo "size_bytes"))
					(define shard_state (shardinfo "state"))
					(define items (map cols (lambda (c)
						(json_encode_assoc (list
							"name" (c "name")
							"compression" (c "compression")
							"size_bytes" (c "size_bytes")
						))
					)))
					(define index_items (if (nil? indexes) "[]"
						(dashboard_json_array (map indexes (lambda (ix)
							(json_encode_assoc (list
								"cols" (ix "cols")
								"active" (ix "active")
								"savings" (ix "savings")
								"size_bytes" (ix "size_bytes")
							))
						)))
					))
					(dashboard_send_json res (concat
						"{\"main_count\":" (json_encode main_count)
						",\"delta_count\":" (json_encode delta_count)
						",\"deletions\":" (json_encode deletions)
						",\"size_bytes\":" (json_encode shard_size)
						",\"state\":" (json_encode shard_state)
						",\"columns\":" (dashboard_json_array items)
						",\"indexes\":" index_items "}"))
				)))
			)
			/* API: blob storage statistics for a database (admin only) */
			(regex "^/dashboard/api/db/([^/]+)/blobs/cleanup$" _ dbname) (begin
				(if (dashboard_check_admin req)
					(dashboard_send_json res (json_encode_assoc (blob_cleanup dbname)))
					(dashboard_send_401 res))
			)
			(regex "^/dashboard/api/db/([^/]+)/blobs$" _ dbname) (begin
				(if (dashboard_check_admin req) (begin
					(define report (blob_inventory dbname))
					(define missing (get_assoc report "missing_blobs"))
					(dashboard_send_json res (concat
						"{\"referenced_blobs\":" (json_encode (get_assoc report "referenced_blobs"))
						",\"listed_blobs\":" (json_encode (get_assoc report "listed_blobs"))
						",\"unreferenced_blobs\":" (json_encode (get_assoc report "unreferenced_blobs"))
						",\"missing_blobs\":" (dashboard_json_array (map missing (lambda (h) (json_encode h))))
						"}"))
				) (dashboard_send_401 res))
			)
			/* API: table detail with columns, shards, meta */
			(regex "^/dashboard/api/db/([^/]+)/([^/]+)$" _ dbname tblname) (begin
				(dashboard_check_db req res dbname (lambda (is_admin) (begin
					(define tblinfo (show dbname tblname true))
					(define cols (tblinfo "columns"))
					(define shards (tblinfo "shards"))
					(define meta (tblinfo "meta"))
					(define col_items (map cols (lambda (col)
						(json_encode_assoc (list
							"name" (col "Field")
							"type" (col "Type")
							"nullable" (col "Null")
							"key" (col "Key")
						))
					)))
					(define shard_items (map shards (lambda (s)
						(json_encode_assoc (list
							"shard" (s "shard")
							"state" (s "state")
							"main_count" (s "main_count")
							"delta" (s "delta")
							"deletions" (s "deletions")
							"size_bytes" (s "size_bytes")
						))
					)))
					(define constraints (show dbname tblname "constraints"))
					(define raw_uniques (constraints "Unique"))
					(define uniques (if (nil? raw_uniques) nil (filter raw_uniques (lambda (u) (not (nil? u))))))
					(define unique_items (if (or (nil? uniques) (equal? (count uniques) 0)) "[]"
						(dashboard_json_array (map uniques (lambda (u)
							(concat "{\"id\":" (json_encode (u "Id"))
								",\"name\":" (json_encode (if (equal? (u "constraint_name") "") (u "Id") (u "constraint_name")))
								",\"cols\":" (json_encode (u "Cols"))
								",\"nulls_not_distinct\":" (json_encode (u "nulls_not_distinct")) "}")
						)))
					))
					(define foreign_items (dashboard_json_array (map (constraints "ForeignKeys") (lambda (fk)
						(concat "{\"id\":" (json_encode (fk "Id")) ",\"role\":" (json_encode (fk "Role"))
							",\"cols\":" (json_encode (fk "LocalColumns")) ",\"other_table\":" (json_encode (fk "OtherTable"))
							",\"other_cols\":" (json_encode (fk "OtherColumns"))
							",\"on_update\":" (json_encode (fk "UpdateMode")) ",\"on_delete\":" (json_encode (fk "DeleteMode")) "}")))))
					/* partition schema */
					(define raw_partitions (meta "Partitions"))
					(define partitions (if (nil? raw_partitions) nil (filter raw_partitions (lambda (p) (not (nil? p))))))
					(define partition_items (if (or (nil? partitions) (equal? (count partitions) 0)) "[]"
						(dashboard_json_array (map partitions (lambda (p)
							(concat "{\"column\":" (json_encode (p "Column")) ",\"n\":" (json_encode (p "NumPartitions")) ",\"pivots\":" (json_encode (p "Pivots")) "}")
						)))
					))
					/* triggers */
					(define raw_triggers (show_triggers dbname tblname))
					(define trigger_items (if (or (nil? raw_triggers) (equal? (count raw_triggers) 0)) "[]"
						(dashboard_json_array (map raw_triggers (lambda (tr) (begin
							(define body (if (equal? (tr "Statement") "") (tr "FuncStr") (tr "Statement")))
							(json_encode_assoc (list
								"name" (tr "Trigger")
								"timing" (tr "Timing")
								"event" (tr "Event")
								"body" body
							))
						))))
					))
					/* build JSON manually to nest arrays inside object */
					(dashboard_send_json res (concat
						"{\"size_bytes\":" (json_encode (tblinfo "size_bytes"))
						",\"data_size_bytes\":" (json_encode (tblinfo "data_size_bytes"))
						",\"index_size_bytes\":" (json_encode (tblinfo "index_size_bytes"))
						",\"columns\":" (dashboard_json_array col_items)
						",\"shards\":" (dashboard_json_array shard_items)
						",\"triggers\":" trigger_items
						",\"meta\":{\"engine\":" (json_encode (meta "Engine"))
						",\"collation\":" (json_encode (meta "Collation"))
						",\"maintenance_class\":" (json_encode (meta "MaintenanceClass"))
						",\"can_drop\":" (json_encode (meta "CanDrop"))
						",\"can_truncate\":" (json_encode (meta "CanTruncate"))
						",\"can_rename\":" (json_encode (meta "CanRename"))
						",\"can_alter\":" (json_encode (meta "CanAlter"))
						",\"can_change_engine\":" (json_encode (meta "CanChangeEngine"))
						",\"uniques\":" unique_items
						",\"foreign_keys\":" foreign_items
						",\"partitions\":" partition_items "}}"
					))
				)))
			)
			(regex "^/dashboard/api/db/([^/]+)$" _ dbname) (begin
				(dashboard_check_db req res dbname (lambda (is_admin) (begin
					(define tables (show dbname))
					(define items (if (nil? tables) nil (map tables (lambda (tbl) (begin
						(define tblinfo (show dbname tbl true))
						(define meta (tblinfo "meta"))
						(define cols (tblinfo "columns"))
						(define shards (tblinfo "shards"))
						(define col_count (if (nil? cols) 0 (count cols)))
						(define shard_count (if (nil? shards) 0 (count shards)))
						(define total_size (tblinfo "size_bytes"))
						(define all_cold (if (nil? shards) true
							(reduce shards (lambda (acc s) (and acc (equal? (s "state") "nil"))) true)))
						(define row_count (if all_cold nil
							(if (nil? shards) 0
								(reduce shards (lambda (acc s) (+ acc (+ (s "main_count") (s "delta")) (- 0 (s "deletions")))) 0))))
						(json_encode_assoc (list
							"name" tbl
							"engine" (meta "Engine")
							"columns" col_count
							"shards" shard_count
							"rows" row_count
							"size_bytes" total_size
							"data_size_bytes" (tblinfo "data_size_bytes")
							"index_size_bytes" (tblinfo "index_size_bytes")
							"maintenance_class" (meta "MaintenanceClass")
							"can_drop" (meta "CanDrop")
							"can_truncate" (meta "CanTruncate")
							"can_rename" (meta "CanRename")
							"can_alter" (meta "CanAlter")
							"can_change_engine" (meta "CanChangeEngine")
						))
					)))))
					(dashboard_send_json res (dashboard_json_array items))
				)))
			)
			/* API: print log — list latest entries (admin only) */
			"/dashboard/api/logs" (begin
				(if (dashboard_check_admin req) (begin
					(define items (scan_order (session "__memcp_tx") (table "system_statistic" false "logs" false nil)
						'(369435906932736) '()
						'() (lambda () true)
						'("datetime") '(>) 0 0 100
						'("datetime" "message")
						(lambda (acc dt msg) (begin
							(define item (json_encode_assoc (list "datetime" dt "message" msg)))
							(if (equal? acc "") item (concat acc "," item))))
						""))
					(dashboard_send_json res (concat "[" items "]"))
				) (dashboard_send_401 res))
			)
			/* API: error query log — list entries (admin only) */
			"/dashboard/api/errors" (begin
				(if (dashboard_check_admin req) (begin
					(define items (scan (session "__memcp_tx") (table "system_statistic" false "errors" false nil)
						'(369435906932736) '()
						'() (lambda () true)
						'("datetime" "database" "user" "query" "error")
						(lambda (acc dt db usr qry err) (begin
							(define item (json_encode_assoc (list "datetime" dt "database" db "user" usr "query" qry "error" err)))
							(if (equal? acc "") item (concat acc "," item))))
						"" (lambda (a b) (if (equal? a "") b (if (equal? b "") a (concat a "," b))))))
					(dashboard_send_json res (concat "[" items "]"))
				) (dashboard_send_401 res))
			)
			/* API: check current user's admin status */
			"/dashboard/api/whoami" (begin
				(define is_admin (dashboard_check_user req))
				(if (nil? is_admin)
					(dashboard_send_401 res)
					(begin
						(define default_pw (if is_admin
							(equal? (scan_lookup nil (table "system" false "user" false nil) (list 372734710317056 (scan_boundary "equal" "username" 0 0 true true "" false) "password") '("root"))
								(password "admin"))
							false))
						(dashboard_send_json res (concat
							"{\"admin\":" (if is_admin "true" "false")
							",\"username\":" (json_encode (req "username"))
							(if is_admin (concat ",\"default_password\":" (if default_pw "true" "false")) "")
							"}"))
					)
				)
			)
			"/dashboard" (begin
				(if (nil? (dashboard_check_user req))
					(dashboard_send_401 res)
					(begin
						((res "header") "Content-Type" "text/html; charset=utf-8")
						((res "print") (readfile "../assets/dashboard.html"))
					)
				)
			)
			/* Older open dashboards still request the root-level asset URLs. */
			"/gauge.png" (begin
				((res "header") "Content-Type" "image/png")
				((res "print") (readfile "../assets/gauge.png"))
			)
			"/gauge-needle.png" (begin
				((res "header") "Content-Type" "image/png")
				((res "print") (readfile "../assets/gauge-needle.png"))
			)
			"/dashboard/gauge.png" (begin
				((res "header") "Content-Type" "image/png")
				((res "print") (readfile "../assets/gauge.png"))
			)
			"/dashboard/gauge-needle.png" (begin
				((res "header") "Content-Type" "image/png")
				((res "print") (readfile "../assets/gauge-needle.png"))
			)
			"/dashboard/logo.svg" (begin
				((res "header") "Content-Type" "image/svg+xml")
				((res "print") (readfile "../assets/memcp-logo.svg"))
			)
			"/ws/dashboard" (begin
				(if (dashboard_check_admin req)
					(begin
						(set send ((res "websocket") (lambda (msg) nil)))
						(dashboard_push send)
					)
					(dashboard_send_401 res)
				)
			)
			/* default: fall through to previous handler */
			(old_handler req res))
	))
))

/* Metrics tracing: periodically insert rows into system_statistic.perf_metrics */
(if (not (has? (show "system_statistic") "perf_metrics")) (begin
	(print "creating table system_statistic.perf_metrics")
	((lambda (tx) (eval (sql_queryplan_bind_tx_calls (parse_sql "system_statistic" "CREATE TABLE perf_metrics(time text, cpu float, mem_available bigint, mem_total bigint, shard_memory bigint, shard_budget bigint, connections int, max_connections int, rps float, eps float) ENGINE=SLOPPY" (lambda (schema tblname write) true))))) nil)
))

/* Upgrade persisted metrics tables without dropping their history. */
(define dashboard_migrate_perf_metrics (lambda (schema)
	(if (not (has? (map (show schema "perf_metrics") (lambda (col) (get_assoc col "Field"))) "eps"))
		(createcolumn (table schema false "perf_metrics" false nil) "eps" "float" '() '()))))
(dashboard_migrate_perf_metrics "system_statistic")

/* self-scheduling tracing loop via setTimeout */
(define metrics_trace_tick (lambda () (begin
	(if (settings "MetricsTracing") (begin
		(define s (stat))
		(insert (table "system_statistic" false "perf_metrics" false nil)
			'("time" "cpu" "mem_available" "mem_total" "shard_memory" "shard_budget" "connections" "max_connections" "rps" "eps")
			(list (list
				(now)
				(cpu_usage)
				(s "mem_available")
				(s "mem_total")
				(s "persisted_memory")
				(s "persisted_budget")
				(active_connections)
				(max_connections)
				(requests_per_second)
				(eps_state "eps")
			))
		)
	))
	/* reschedule: use configured interval (default 60s) */
	(set interval (settings "MetricsTracingInterval"))
	(if (<= interval 0) (set interval 60))
	(setTimeout metrics_trace_tick (* interval 1000))
)))

/* start the tracing loop */
(setTimeout metrics_trace_tick 60000)

/* 15-minute cron: trim print log and error log to max size */
(define log_trim_tick (lambda () (begin
	/* trim print log */
	(define max_print (settings "MaxPrintLog"))
	(if (> max_print 0) (begin
		(try (lambda () (begin
			(define cnt (scan nil (table "system_statistic" false "logs" false nil) '(369435906932736) '() '() (lambda () true) '() (lambda (acc) (+ acc 1)) 0 +))
			(if (> cnt max_print)
				(scan_order nil (table "system_statistic" false "logs" false nil) '(369435906932736) '() '() (lambda () true) '("datetime") '(<) 0 0 (- cnt max_print) '("$update") (lambda (acc $update) (begin ($update) acc)) nil)
			)
		)) (lambda (e) true))
	))
	/* trim error log */
	(define max_err (settings "MaxErrorQueryLog"))
	(if (> max_err 0) (begin
		(try (lambda () (begin
			(define cnt (scan nil (table "system_statistic" false "errors" false nil) '(369435906932736) '() '() (lambda () true) '() (lambda (acc) (+ acc 1)) 0 +))
			(if (> cnt max_err)
				(scan_order nil (table "system_statistic" false "errors" false nil) '(369435906932736) '() '() (lambda () true) '("datetime") '(<) 0 0 (- cnt max_err) '("$update") (lambda (acc $update) (begin ($update) acc)) nil)
			)
		)) (lambda (e) true))
	))
	/* reschedule every 15 minutes */
	(setTimeout log_trim_tick 900000)
)))

/* start the trim loop (first run after 15 min) */
(setTimeout log_trim_tick 900000)
