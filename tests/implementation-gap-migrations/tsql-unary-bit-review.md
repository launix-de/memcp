<!-- Copyright (C) 2026 Carl-Philip Haensch -->
<!-- SPDX-License-Identifier: GPL-3.0-or-later -->

# Exact unary/BIT migration review

The source changes preserve actual SQL Server behavior rather than introducing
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

There are four ordinary error-to-positive SQL records. They retain the historical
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

The new `sql-following-state` kind accepts only this exact reviewed relationship:

- The parent is a critical ordinary SQL error-to-positive migration with a full
  result oracle. Its `following_state` descriptor names one observer occurrence.
- The observer pins the exact whole parent record digest, names that same parent,
  and binds both old/new SQL, case contracts, contexts and typed expectation hashes.
- The actual parent and observer must be adjacent in both old/new suites; all
  four case occurrences remain critical, SQL-only, with exact source and oracles.
- Both positive observer rowsets are complete. Their recorded projection keeps
  every old field; all rows have the full corresponding field set. Additional id
  and NULL rows are exact recorded strengthening, not arbitrary row substitutions.
- Parent and observer are checked together. Removing either registry entry or
  actual case cannot authorize the other. There is no recursive transport suite
  waiver and no permission for a standalone positive oracle change.
- Independent budget, criticality, disabled and CI checks still run. Context and
  case hashes bind execution/auth/session metadata. Canonical typed JSON uses
  `ensure_ascii=True`, including for unpaired-surrogate source text.

Sixteen focused guard test methods include positive full-prefix comparisons and
negative value/type/row-count/projection/source/context/parent/adjacency/critical/
budget mutations. They also cover malformed registry authority, missing links,
Boolean/integer substitution and surrogate-safe hashing. The original32 records,
including the27 original records and previously reviewed APPLY/four temporal
records, retain parsed identity. Their evidence artifacts remain untouched.

The documentary patch and context are review materials. Active SQL suites,
engine/native code and workflow execution are unchanged in this infrastructure
branch. The trusted checker continues to reject changes to its own protected
policy. A concrete independently reviewed infrastructure commit still requires
explicit administrative authorization under the documented update procedure;
this proposal is not that authorization.
