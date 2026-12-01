/*
Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later
*/
package storage

import (
	"encoding/json"
	"fmt"
	"github.com/google/uuid"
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
