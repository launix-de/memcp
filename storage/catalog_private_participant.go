/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import "fmt"
import "encoding/json"
import "github.com/google/uuid"

// The existing constructor directory, creator capability and database identity
// attest this original decision. No public amendment or new owner is invented.
// Preparation may already exist; its pins still belong to this same native T.
func (tx *TxContext) ownsPrivateCatalogRowDecision() bool {
	identity := tx.catalogIdentity.Load()
	if identity == nil || !identity.lateCreates || !localCatalogRowDatabase(identity.database) ||
		identity.Incarnation != identity.database.incarnationID() || tx.Mode != TxACID || tx.State != TxActive ||
		tx.coordinator != nil || tx.remoteObject != nil || tx.remoteInvocation || tx.clusterNumber.Load() != 0 || tx.clusterID != "" || len(tx.participants) != 0 {
		return false
	}
	intents := tx.catalogIntentTables()
	if len(intents) == 0 {
		return false
	}
	for _, t := range intents {
		if t == nil || t.schema != identity.database || !(catalogForeignEndpointScope{owner: tx.transactionState}).owns(t) {
			return false
		}
	}
	return true
}

// A required fail-closed family, not a successor granting all old operations.
// Mixed owned keys/public deltas already have their own V22/V23+ domains.
func (record *catalogDecisionRecord) validPrivateCatalogParticipantProfile() bool {
	// Child enrollment rejects nil authority identities. The required V35
	// decision must attest that same domain before any participant is emitted;
	// historical decision families keep their exact existing decoder rules.
	for _, identity := range []string{record.Decision, record.Installation, record.Boot, record.Incarnation} {
		id, err := uuid.Parse(identity)
		if err != nil || id == uuid.Nil {
			return false
		}
	}
	if record.Namespace != "" || !record.Distributed || !validLocalCatalogTransaction(record.Transaction, record.Boot) ||
		len(record.Tables) == 0 || len(record.Participants) < 2 || record.AuthorityStorage == "" ||
		len(record.TableDrops) != 0 || record.hasPublicDeltas() || len(record.ForeignKeys) != 0 ||
		len(record.ForeignDrops) != 0 || len(record.ForeignHistory) != 0 || len(record.AllocatorResets) != 0 {
		return false
	}
	identities := make(map[string]bool, len(record.Tables))
	for _, t := range record.Tables {
		if t == nil || len(t.Foreign) != 0 {
			return false // private FK programs retain their existing owned envelope
		}
		id, err := uuid.Parse(t.RuntimeIdentity)
		if err != nil || id == uuid.Nil || identities[id.String()] {
			return false
		}
		identities[id.String()] = true
	}
	return true
}

// Explicit sidecars, including empty/null old fields, cannot widen this family.
func validatePrivateCatalogParticipantFields(fields map[string]json.RawMessage) error {
	allowed := map[string]bool{"format": true, "kind": true, "database": true, "incarnation": true,
		"transaction": true, "decision": true, "installation": true, "boot": true, "namespace": true,
		"version": true, "distributed": true, "authority_storage": true, "participants": true, "tables": true}
	for field := range fields {
		if !allowed[field] {
			return fmt.Errorf("private catalog participant field %q is outside version35", field)
		}
	}
	return nil
}
