/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"fmt"
	"github.com/google/uuid"
)

// A private native input fact, not a transfer receipt or data/authority grant.
// Capture and consumption belong to the actual physical home's retained
// persistence lifecycle plus importPublication. Neither operation loads a root,
// opens columns, acquires a different home or modifies the selected source.
type replicaCatalogInput struct {
	database string
	relation catalogRelationID
	content  uuid.UUID
	version  int
	home     *database
	storage  string
}

func captureReplicaCatalogInput(header mosiPacket, engine PersistenceEngine, home *database, source *storageShard) (*replicaCatalogInput, error) {
	relation, native := catalogResourceRelation(header.Resource)
	if !native || source == nil || source.t == nil || source.t != systemSchemaTables[relation] ||
		source.catalogOwner != header.Resource.Database || source.uuid.String() != header.Content ||
		source.catalogVersion < 1 || source.catalogVersion > catalogFormatVersion ||
		home == nil || source.catalogHome != home || engine == nil || home.persistence == nil {
		return nil, fmt.Errorf("catalog input does not match its actual native source")
	}
	identity := home.persistence.StorageIdentity()
	if identity == "" || engine.StorageIdentity() != identity {
		return nil, fmt.Errorf("catalog input lost its actual physical backend")
	}
	return &replicaCatalogInput{database: header.Resource.Database, relation: relation, content: source.uuid,
		version: source.catalogVersion, home: home, storage: identity}, nil
}

// Used by actual stream completion only while its existing physical-home
// lifecycle/importPublication is held. A different/unknown generation or home
// is not evidence; keep the original descriptor-absent import path untouched.
func (r *replicationManager) captureKnownCatalogImportInput(transfer *replicaImport, heldHome *database) error {
	relation, native := catalogResourceRelation(transfer.header.Resource)
	if !native {
		return nil
	}
	if transfer.catalogInput != nil {
		if transfer.catalogInput.home != heldHome {
			return fmt.Errorf("catalog descriptor lost its held completion home")
		}
		if transfer.header.CatalogInput != nil {
			return r.rejectCatalogDescriptorConflict(transfer.header)
		}
		return nil
	}
	cell := r.lookupCell(transfer.header.Resource)
	if cell == nil {
		return nil
	}
	source := cell.current.Load()
	if source == nil || source.uuid.String() != transfer.header.Content ||
		source.catalogVersion < 1 || source.catalogVersion > catalogFormatVersion ||
		source.t != systemSchemaTables[relation] || source.catalogOwner != transfer.header.Resource.Database ||
		source.catalogHome == nil || source.catalogHome != heldHome {
		return nil
	}
	input, err := captureReplicaCatalogInput(transfer.header, transfer.engine, heldHome, source)
	if err != nil {
		return err
	}
	transfer.home = heldHome
	transfer.catalogInput = input
	return nil
}

func (input *replicaCatalogInput) bindPrivateDecoder(transfer *replicaImport, shard *storageShard) error {
	relation, native := catalogResourceRelation(transfer.header.Resource)
	if !native || input.database != transfer.header.Resource.Database || input.relation != relation ||
		input.content.String() != transfer.header.Content || input.content != shard.uuid ||
		input.version < 1 || input.version > catalogFormatVersion || input.home != transfer.home ||
		transfer.engine == nil || input.home == nil || input.home.persistence == nil ||
		input.storage != transfer.engine.StorageIdentity() || input.storage != input.home.persistence.StorageIdentity() ||
		shard.catalogOwner != input.database || shard.t != systemSchemaTables[relation] || !shard.catalogPrivate.Load() {
		return fmt.Errorf("catalog input does not match its private decoder")
	}
	shard.catalogHome = input.home
	shard.catalogVersion = input.version
	return nil
}
