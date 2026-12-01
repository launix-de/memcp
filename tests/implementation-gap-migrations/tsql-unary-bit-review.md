<!-- Copyright (C) 2026 Carl-Philip Haensch -->
<!-- SPDX-License-Identifier: GPL-3.0-or-later -->

# Exact unary/BIT migration review

The pinned #1260 source changes propose to preserve actual SQL Server behavior rather than introducing
documented-but-contradicted operand refusals. Microsoft's current unary-positive
and compound-AND assignment pages describe narrower types. Public experiments
report SQL Server2022 CU26 build16.0.4265.3 and demonstrate the disputed declared
operand identities and all three exact BIT assignment forms. The references and
full neutral source/results are linked in the context packet and main migration
documentation. No customer SQL or data was submitted.

The feature fixed a separate type defect: BIT/BIT bitwise results now retain BIT
instead of an invented TINYINT result and expose native booleans. Typed NULL BIT,
mixed INT/BIT, binary/BIT and real full-row mutation/rollback controls remain
critical. Untyped NULL/BIT retains its previous behavior pending separate review.
The 39-case focused feature qualification is distinct from complete hosted CI.

The packet proposes four ordinary error-to-positive SQL cases. They retain the historical
unary-character, two BIT-variable and BIT-column test identities, exact old error
text where present, and complete new result values. No source spelling fallback,
generic numeric admission exception, disabled test or time allowance is added.

The BIT-column parent's new statement is the original UPDATE followed by a full
SELECT, with complete two-row data. Its immediately following observer verifies
the same complete committed statement state. The old observer was already a
positive test: a rejected UPDATE left one true BIT row and its integer mask1.
The new fixture strengthens this to two rows, including NULL, with id and boolean
mask fields. Consequently both oracle values and cardinality intentionally change.
Keeping the old positive oracle would assert a state the accepted UPDATE does
not produce; removing the observer would lose the existing state regression.

These observations remain a proposal. No `sql-following-state` migration kind,
parent/observer authorization, new manifest entry or checker extension is added
to master by this review packet. The existing production guard and its tests are
unchanged. A future implementation must preserve complete typed results,
criticality, parent/observer state, fixtures and all independent regression gates;
this document grants no exception to those requirements.

The documentary case patch and deduplicated context are review materials only.
They do not change active SQL suites, engine/native code, workflow execution or
trusted policy. Merging these materials does not authorize or unblock #1260.
