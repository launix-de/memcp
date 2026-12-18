/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"bytes"
	"encoding/json"
	"fmt"
	"github.com/google/uuid"
	"io"
)

// The descriptor describes bytes, never MOSI/table/schema authority or a home
// selection. The sender obtains it only from its retained actual native source;
// the receiver binds its independently admitted staging home.
type replicaCatalogDescriptor struct {
	Version  int               `json:"version"`
	Database string            `json:"database"`
	Relation catalogRelationID `json:"relation"`
	Content  string            `json:"content"`
	Codec    int               `json:"codec"`
}

func (descriptor *replicaCatalogDescriptor) UnmarshalJSON(data []byte) error {
	type fields replicaCatalogDescriptor
	var value fields
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&value); err != nil {
		return err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return fmt.Errorf("trailing catalog descriptor data")
	}
	*descriptor = replicaCatalogDescriptor(value)
	return nil
}

func (input *replicaCatalogInput) descriptor() replicaCatalogDescriptor {
	return replicaCatalogDescriptor{1, input.database, input.relation, input.content.String(), input.version}
}

func (descriptor *replicaCatalogDescriptor) validate(header mosiPacket) error {
	relation, native := catalogResourceRelation(header.Resource)
	if descriptor == nil || descriptor.Version != 1 || !native || !header.Resource.valid() || descriptor.Database == "" || header.Resource.Shard == "" ||
		descriptor.Database != header.Resource.Database || descriptor.Relation != relation ||
		descriptor.Content != header.Content || descriptor.Codec < 1 || descriptor.Codec > catalogFormatVersion {
		return fmt.Errorf("catalog transfer descriptor does not match its content")
	}
	if id, err := uuid.Parse(descriptor.Content); err != nil || id == uuid.Nil || id.String() != descriptor.Content {
		return fmt.Errorf("catalog transfer descriptor has invalid content")
	}
	return nil
}

func bindReplicaCatalogDescriptor(header mosiPacket, engine PersistenceEngine, home *database) (*replicaCatalogInput, error) {
	descriptor := header.CatalogInput
	if err := descriptor.validate(header); err != nil {
		return nil, err
	}
	if home == nil || home.persistence == nil || engine == nil {
		return nil, fmt.Errorf("catalog transfer lost its admitted home")
	}
	storage := home.persistence.StorageIdentity()
	if storage == "" || engine.StorageIdentity() != storage {
		return nil, fmt.Errorf("catalog transfer lost its admitted backend")
	}
	content, _ := uuid.Parse(descriptor.Content)
	return &replicaCatalogInput{database: descriptor.Database, relation: descriptor.Relation, content: content,
		version: descriptor.Codec, home: home, storage: storage}, nil
}

// Only a refusal witness: an already present actual same-UUID generation may
// reject a conflicting descriptor, never grant first-copy read/write rights.
func (r *replicationManager) rejectCatalogDescriptorConflict(header mosiPacket) error {
	if err := header.CatalogInput.validate(header); err != nil {
		return err
	}
	if cell := r.lookupCell(header.Resource); cell != nil {
		if current := cell.current.Load(); current != nil && current.uuid.String() == header.Content &&
			current.t == systemSchemaTables[header.CatalogInput.Relation] && current.catalogOwner == header.Resource.Database &&
			current.catalogVersion >= 1 && current.catalogVersion <= catalogFormatVersion && current.catalogVersion != header.CatalogInput.Codec {
			return fmt.Errorf("catalog transfer conflicts with completed native content")
		}
	}
	r.mu.Lock()
	previous := r.backups[r.resourceKey(header.Resource)]
	r.mu.Unlock()
	if previous.Content == header.Content && previous.Native != nil && previous.Native.Descriptor != *header.CatalogInput {
		return fmt.Errorf("catalog transfer conflicts with completed catalog placement")
	}
	return nil
}

// Existing handover/capture owners supply a format for precisely their current
// completed Content. Unknown or absent native sources remain the legacy path.
func (r *replicationManager) completedCatalogInput(resource mosiResource, content string) (*replicaCatalogInput, error) {
	if !isCatalogResource(resource) {
		return nil, nil
	}
	cell := r.lookupCell(resource)
	if cell == nil {
		return nil, nil
	}
	source := cell.current.Load()
	if source == nil || source.uuid.String() != content || source.catalogVersion == 0 {
		return nil, nil
	}
	home := source.catalogHome
	if home == nil {
		return nil, fmt.Errorf("completed catalog lost its actual home")
	}
	return captureReplicaCatalogInput(mosiPacket{Resource: resource, Content: content}, home.persistence, home, source)
}

// A versioned completed-copy record retains actual receiver placement. It is
// deliberately not a codec->home rule. No native permission is persisted here.
type replicaCatalogBackup struct {
	Version    int                      `json:"version"`
	Descriptor replicaCatalogDescriptor `json:"descriptor"`
	Home       string                   `json:"home"`
	Storage    string                   `json:"storage"`
}

func (backup *replicaCatalogBackup) UnmarshalJSON(data []byte) error {
	type fields replicaCatalogBackup
	var value fields
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&value); err != nil {
		return err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return fmt.Errorf("trailing native backup data")
	}
	*backup = replicaCatalogBackup(value)
	return nil
}

func catalogBackupFromInput(header mosiPacket, input *replicaCatalogInput) (*replicaCatalogBackup, error) {
	descriptor := input.descriptor()
	if err := descriptor.validate(header); err != nil {
		return nil, err
	}
	home := input.home
	if home == nil || home.persistence == nil || input.storage == "" || home.persistence.StorageIdentity() != input.storage {
		return nil, fmt.Errorf("catalog backup lost its actual source home")
	}
	installed := databases.Get(home.Name)
	if installed == nil || installed.persistence == nil || installed.persistence.StorageIdentity() != input.storage {
		return nil, fmt.Errorf("catalog backup lost its actual installed home")
	}
	return &replicaCatalogBackup{1, descriptor, home.Name, input.storage}, nil
}

func (backup *replicaCatalogBackup) validate(header mosiPacket) error {
	if backup == nil || backup.Version != 1 || backup.Home == "" || backup.Storage == "" {
		return fmt.Errorf("invalid native catalog backup descriptor")
	}
	return backup.Descriptor.validate(header)
}

func (backup *replicaCatalogBackup) restore(header mosiPacket) (*replicaCatalogInput, error) {
	if err := backup.validate(header); err != nil {
		return nil, err
	}
	// An explicit persisted placement selects its existing installed home. No
	// discovery, both-home scan, root load or format/name-derived home is used.
	home := databases.Get(backup.Home)
	if home == nil || home.persistence == nil || home.persistence.StorageIdentity() != backup.Storage {
		return nil, fmt.Errorf("catalog backup requires its recorded physical placement")
	}
	header.CatalogInput = &backup.Descriptor
	return bindReplicaCatalogDescriptor(header, home.persistence, home)
}

const nativeCatalogBackupKind = "backup-native-catalog-v1"

func replicaBackupKind(backup replicaBackup) string {
	if backup.Native != nil {
		return nativeCatalogBackupKind
	}
	return "backup"
}

// The sole existing begin-registration owner; callers have already completed
// their original source/epoch/authorization admission. Abort precedes retirement.
func (r *replicationManager) registerPendingImport(key string, transfer *replicaImport) error {
	publicationName := transfer.header.Resource.Database
	if transfer.home != nil {
		publicationName = transfer.home.Name
	}
	publication := r.resourceCell(mosiResource{Database: publicationName})
	publication.importPublication.Lock()
	_, duplicate := r.imports.LoadOrStore(key, transfer)
	publication.importPublication.Unlock()
	if duplicate {
		transfer.abort()
		return fmt.Errorf("duplicate pending transfer")
	}
	return nil
}
