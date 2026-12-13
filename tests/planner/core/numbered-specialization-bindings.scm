/* Copyright (C) 2026 Carl-Philip Hänsch */
/* Existing import owns top-level optimization and global definition scope. */
(define slot_fixture_counts (newsession))
(slot_fixture_counts "keys" 0)
(slot_fixture_counts "cuts" 0)
(slot_fixture_counts "seen" 0)
(define slot_fixture_keys (lambda (driver) (begin
  (slot_fixture_counts "keys" (+ (slot_fixture_counts "keys") 1)) (list "id"))))
(define slot_fixture_cuts (lambda (selections) (begin
  (slot_fixture_counts "cuts" (+ (slot_fixture_counts "cuts") 1)) selections)))
(define slot_fixture_seen (lambda (axis pair)
  (slot_fixture_counts "seen" (+ (slot_fixture_counts "seen") 1))))
(define slot_fixture (lambda (dependencies driver bindings)
		(begin
			(define keys (slot_fixture_keys driver))
			(map bindings (lambda (axis) (begin
				(define selections (map dependencies (lambda (stage) (list stage (car keys)))))
				(define cuts (slot_fixture_cuts selections))
				(define safe (reduce (zip dependencies selections) (lambda (ok pair) (begin
					(slot_fixture_seen axis pair)
					(and ok (not (equal? axis "block"))))) true))
				(if (and safe (> (count cuts) 0)) axis nil)))))))
(define slot_fixture_invoke (lambda (dependencies driver first second)
  (slot_fixture dependencies driver (list first second))))

/* newcachemap returns a value with registered callable metadata. */
(define numbered_once_scoped_consumer (lambda (cache captured)
  (begin
    (define helper (lambda () (list captured (+ captured 1))))
    (cache "key" nil (lambda () (helper))))))
(define numbered_once_scoped_invoke (lambda (captured)
  (numbered_once_scoped_consumer (newcachemap) captured)))
