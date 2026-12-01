/*
Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later
*/
package storage

import (
	"encoding/json"
	"fmt"
	"github.com/google/uuid"
	"reflect"
)

// Diagnostic correlation only. Invalid header text is never printed.
func diagnosticCatalogUUID(text string) string {
	value, err := uuid.Parse(text)
	if err != nil {
		return "invalid_uuid"
	}
	return value.String()
}

func diagnosticCatalogLiveCapture(capture *liveShardTransfer, index int, source *storageShard) {
	if source == nil || source.t != systemSchemaTables[catalogTables] {
		return
	}
	defer func() {
		if recover() != nil {
			fmt.Println("DIAG_CATALOG_LIVE_CAPTURE_V1_ERROR")
		}
	}()
	held := index < len(capture.accesses) && capture.accesses[index].shard == source
	event := struct {
		UUID           string `json:"content_uuid"`
		Codec          int    `json:"source_codec_fact"`
		Known          bool   `json:"source_codec_known"`
		Held           bool   `json:"same_generation_read_retained"`
		Home           bool   `json:"physical_home_present"`
		WireCodecField bool   `json:"writer_has_catalog_codec_field"`
	}{source.uuid.String(), source.catalogVersion, source.catalogVersion >= 1 && source.catalogVersion <= catalogFormatVersion, held, source.catalogHome != nil, false}
	data, err := json.Marshal(event)
	if err != nil {
		fmt.Println("DIAG_CATALOG_LIVE_CAPTURE_V1_ERROR")
		return
	}
	fmt.Printf("DIAG_CATALOG_LIVE_CAPTURE_V1 %s\n", data)
}

func diagnosticCatalogLiveInstall(target *storageShard, packet mosiPacket, wireVersion int) {
	if target == nil || target.t != systemSchemaTables[catalogTables] {
		return
	}
	defer func() {
		if recover() != nil {
			fmt.Println("DIAG_CATALOG_LIVE_INSTALL_V1_ERROR")
		}
	}()
	event := struct {
		UUID           string `json:"grain_uuid"`
		Content        string `json:"content_uuid"`
		Anchor         string `json:"resource_anchor_uuid"`
		Current        bool   `json:"grain_is_packet_content"`
		Codec          int    `json:"decoder_codec_fact"`
		Known          bool   `json:"decoder_codec_known"`
		Wire           int    `json:"stream_version"`
		Home           bool   `json:"physical_home_present"`
		WireCodecField bool   `json:"reader_has_catalog_codec_field"`
	}{target.uuid.String(), diagnosticCatalogUUID(packet.Content), diagnosticCatalogUUID(packet.Resource.Shard), target.uuid.String() == packet.Content, target.catalogVersion, target.catalogVersion >= 1 && target.catalogVersion <= catalogFormatVersion, wireVersion, target.catalogHome != nil, false}
	data, err := json.Marshal(event)
	if err != nil {
		fmt.Println("DIAG_CATALOG_LIVE_INSTALL_V1_ERROR")
		return
	}
	fmt.Printf("DIAG_CATALOG_LIVE_INSTALL_V1 %s\n", data)
}

// Metadata-only diagnostic at the successful STATIC capture owner. No column,
// root, storage-identity method or permission is read/acquired by this witness.
func diagnosticCatalogStaticCapture(resource mosiResource, requested string, capture *replicaTransfer, selectedHistory bool) {
	relation, native := catalogResourceRelation(resource)
	if !native || relation != catalogTables || capture == nil || capture.shard == nil {
		return
	}
	defer func() {
		if recover() != nil {
			fmt.Println("DIAG_CATALOG_STATIC_CAPTURE_V1_ERROR")
		}
	}()
	source := capture.shard
	home := source.catalogHome
	homePresent := home != nil && home.persistence != nil
	engineComparable, sameEngine := false, false
	if capture.engine != nil && homePresent {
		kind := reflect.TypeOf(capture.engine)
		engineComparable = kind == reflect.TypeOf(home.persistence) && kind.Comparable()
		if engineComparable {
			sameEngine = capture.engine == home.persistence
		}
	}
	event := struct {
		Content          string `json:"captured_content_uuid"`
		Source           string `json:"source_uuid"`
		Anchor           string `json:"resource_anchor_uuid"`
		Requested        string `json:"requested_content_uuid"`
		RequestPresent   bool   `json:"requested_content_present"`
		RequestMatches   bool   `json:"requested_matches_captured_content"`
		SourceMatches    bool   `json:"source_matches_captured_content"`
		CanonicalTable   bool   `json:"actual_canonical_tables_relation"`
		LogicalOwner     bool   `json:"logical_owner_matches_resource"`
		SelectedHistory  bool   `json:"selected_from_retained_history"`
		Codec            int    `json:"source_codec_fact"`
		Known            bool   `json:"source_codec_known"`
		Private          bool   `json:"source_private"`
		Home             bool   `json:"physical_home_present"`
		Engine           bool   `json:"captured_engine_present"`
		EngineComparable bool   `json:"engine_identity_comparable"`
		SameEngine       bool   `json:"captured_engine_same_home_instance"`
		WireCodecField   bool   `json:"static_begin_has_catalog_codec_field"`
	}{diagnosticCatalogUUID(capture.content), source.uuid.String(), diagnosticCatalogUUID(resource.Shard), diagnosticCatalogUUID(requested), requested != "", requested != "" && requested == capture.content,
		source.uuid.String() == capture.content, source.t == systemSchemaTables[catalogTables], source.catalogOwner == resource.Database, selectedHistory,
		source.catalogVersion, source.catalogVersion >= 1 && source.catalogVersion <= catalogFormatVersion, source.catalogPrivate.Load(), homePresent, capture.engine != nil, engineComparable, sameEngine, false}
	data, err := json.Marshal(event)
	if err != nil {
		fmt.Println("DIAG_CATALOG_STATIC_CAPTURE_V1_ERROR")
		return
	}
	fmt.Printf("DIAG_CATALOG_STATIC_CAPTURE_V1 %s\n", data)
}
