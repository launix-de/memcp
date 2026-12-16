/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"reflect"

	"github.com/launix-de/memcp/scm"
)

// A V4 generation is a separate envelope. liveGrainHeader and the permanent V3
// reader retain their original encoding. A descriptor never selects a home.
type liveCatalogGeneration struct {
	Generation   liveGrainHeader
	CatalogInput *replicaCatalogDescriptor
}

func readLiveGenerationHeader(reader *bufio.Reader, version int) (header liveGrainHeader, descriptor *replicaCatalogDescriptor, err error) {
	if version == 3 {
		err = readLiveRecord(reader, &header)
		return
	}
	if version != 4 {
		return header, nil, fmt.Errorf("unsupported live generation version")
	}
	defer func() {
		if failure := recover(); failure != nil {
			err = fmt.Errorf("invalid live catalog envelope: %v", failure)
		}
	}()
	// Use the SAME bounded record framing. Strict outer/descriptor fields are
	// local to V4; do not change the generic or permanent V3 metadata decoder.
	size, err := binary.ReadUvarint(reader)
	if err != nil {
		return header, nil, err
	}
	if size > maxNodeRecordBytes {
		return header, nil, fmt.Errorf("oversized live record")
	}
	data := make([]byte, int(size))
	if _, err := io.ReadFull(reader, data); err != nil {
		return header, nil, err
	}
	raw := nodeReader{data: data}
	if len(raw.data) == 0 || raw.octet() != nodeMap || raw.uint() != 2 {
		return header, nil, fmt.Errorf("invalid live catalog envelope fields")
	}
	seen := make(map[string]bool, 2)
	for range 2 {
		name := string(raw.blob())
		if seen[name] {
			return header, nil, fmt.Errorf("duplicate live catalog envelope field")
		}
		seen[name] = true
		switch name {
		case "Generation":
			value := reflect.ValueOf(&header).Elem()
			if len(raw.data) == 0 || raw.octet() != nodeMap || raw.uint() != uint64(value.NumField()) {
				return header, nil, fmt.Errorf("invalid V4 generation header fields")
			}
			headerFields := make(map[string]bool, value.NumField())
			for range value.NumField() {
				key := string(raw.blob())
				field := value.FieldByName(key)
				if !field.IsValid() || !field.CanSet() || headerFields[key] {
					return header, nil, fmt.Errorf("unknown or duplicate V4 generation header field")
				}
				headerFields[key] = true
				raw.value(field, 0)
			}
		case "CatalogInput":
			if len(raw.data) != 0 && raw.data[0] == nodeNil {
				raw.data = raw.data[1:]
				continue
			}
			if len(raw.data) == 0 || raw.octet() != nodeMap || raw.uint() != 5 {
				return header, nil, fmt.Errorf("invalid live catalog descriptor fields")
			}
			descriptor = new(replicaCatalogDescriptor)
			fields := map[string]string{"version": "Version", "database": "Database", "relation": "Relation", "content": "Content", "codec": "Codec"}
			for range 5 {
				key := string(raw.blob())
				field, present := fields[key]
				if !present {
					return header, nil, fmt.Errorf("unknown or duplicate live catalog descriptor field")
				}
				delete(fields, key)
				raw.value(reflect.ValueOf(descriptor).Elem().FieldByName(field), 0)
			}
		default:
			return header, nil, fmt.Errorf("unknown live catalog envelope field")
		}
	}
	if !seen["Generation"] || !seen["CatalogInput"] || len(raw.data) != 0 {
		return header, nil, fmt.Errorf("incomplete or trailing live catalog envelope")
	}
	return header, descriptor, nil
}

func validateLiveCatalogHeader(relation catalogRelationID, header liveGrainHeader) error {
	columns := catalogRelationColumns(relation)
	if len(header.Columns) != len(columns) || header.DeltaRows < 0 || header.Overlays < 0 ||
		uint64(header.Main)+uint64(header.DeltaRows) > uint64(^uint32(0)) {
		return fmt.Errorf("invalid live catalog generation layout")
	}
	remaining := make(map[string]bool, len(columns))
	for _, name := range columns {
		remaining[name] = true
	}
	for _, name := range header.Columns {
		if !remaining[name] || header.ColumnReferences[name] {
			return fmt.Errorf("invalid or referenced live catalog column")
		}
		delete(remaining, name)
	}
	for name, position := range header.DeltaColumns {
		if position < 0 || !liveCatalogColumnDeclared(relation, name) {
			return fmt.Errorf("invalid live catalog delta column")
		}
	}
	return nil
}

func liveCatalogColumnDeclared(relation catalogRelationID, name string) bool {
	for _, field := range catalogRelations[relation].columns() {
		if field.column == name {
			return true
		}
	}
	return false
}

// Validate DATA in bounded batches through the SAME native cell decoder used
// by catalogShardRecords. Physical MVCC versions are not committed-row sets:
// preserve every RecID/mask and never impose duplicate/global ordinal checks.
func validateLiveCatalogGeneration(schema string, shard *storageShard) (err error) {
	defer func() {
		if failure := recover(); failure != nil {
			err = fmt.Errorf("invalid live catalog DATA: %v", failure)
		}
	}()
	relation, native := catalogResourceRelation(shard.replicationResource())
	if !native || shard.catalogOwner != schema || shard.catalogVersion < 1 || shard.catalogVersion > catalogFormatVersion || !shard.catalogPrivate.Load() {
		return fmt.Errorf("live catalog validation lost its private generation")
	}
	columns := catalogRelationColumns(relation)
	input := shard.t.bindColumnInput(nil)
	total := uint64(shard.main_count) + uint64(len(shard.deltaRows()))
	if total > uint64(^uint32(0)) {
		return fmt.Errorf("live catalog physical IDs overflow")
	}
	for base := uint64(0); base < total; base += 64 {
		ids := make([]uint32, min(uint64(64), total-base))
		for i := range ids {
			ids[i] = uint32(base + uint64(i))
		}
		rows := catalogShardRecordValues(nil, shard, shard, columns, ids, input)
		for _, row := range rows {
			if err := validateCatalogRowCells(schema, relation, row, -1); err != nil {
				return err
			}
			if relation == catalogTables {
				var name scm.Scmer
				var storage string
				for i, column := range columns {
					if column == "name" {
						name = row[i]
					} else if column == "storage_name" {
						storage = row[i].String()
					}
				}
				binding, err := decodeTableNameBinding(json.RawMessage(name.String()))
				if err != nil || binding.Storage != storage {
					return fmt.Errorf("live catalog table identity mismatch")
				}
			}
		}
	}
	return nil
}

// The real install owner calls this only after COMPLETE EOF/current/link and
// visibility validation, before original-T enlistment or payload publication.
// Admitted input must use its actual shared MOSI domain on ALL generations,
// including retained payload surviving a later enlist/ACK failure. This does
// not grant M/S/IO, change an epoch, or choose another manager/native home.
func completeLiveCatalogGenerations(resource mosiResource, cell *replicaCell, staged []*storageShard) error {
	relation, native := catalogResourceRelation(resource)
	if !native || cell == nil || len(staged) == 0 {
		return fmt.Errorf("live catalog completion lost its actual native input")
	}
	actual := cell.resource.Load()
	if actual == nil || actual.Database != resource.Database || actual.Table != resource.Table {
		return fmt.Errorf("live catalog completion changed its actual resource domain")
	}
	for _, shard := range staged {
		if shard == nil || shard.t != systemSchemaTables[relation] || shard.catalogOwner != resource.Database ||
			shard.catalogVersion < 1 || shard.catalogVersion > catalogFormatVersion || shard.catalogHome == nil ||
			!shard.catalogPrivate.Load() || shard.coherence.Load() != cell {
			return fmt.Errorf("live catalog completion lost a validated private generation")
		}
	}
	// Validate the full actual list first, then retire only the construction
	// bypass. Actual shared grant/record/epoch publication remains unchanged.
	for _, shard := range staged {
		shard.catalogPrivate.Store(false)
	}
	return nil
}
