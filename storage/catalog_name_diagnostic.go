/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"runtime"

	"github.com/launix-de/memcp/scm"
)

const catalogNameDiagnosticBytes = 4096

type catalogNameDiagnosticShape struct {
	Kind         string `json:"kind"`
	DirectValid  bool   `json:"direct_valid_binding"`
	QuotedValid  bool   `json:"quoted_valid_binding"`
	Version      int    `json:"binding_version"`
	storage      string
	innerStorage string
}

// Diagnostic only. No raw text escapes this bounded classifier.
func diagnosticCatalogNameShape(raw []byte) catalogNameDiagnosticShape {
	shape := catalogNameDiagnosticShape{Kind: "not_json"}
	if len(raw) == 0 {
		shape.Kind = "empty"
		return shape
	}
	if len(raw) > catalogNameDiagnosticBytes {
		shape.Kind = "oversize"
		return shape
	}
	if !json.Valid(raw) {
		return shape
	}
	binding, err := decodeTableNameBinding(raw)
	if err == nil && binding.Version >= 1 && binding.Version <= 3 {
		shape.Kind = "binding"
		shape.DirectValid = true
		shape.Version = binding.Version
		shape.storage = binding.Storage
		return shape
	}
	var inner string
	if err := json.Unmarshal(raw, &inner); err != nil {
		shape.Kind = "other_json"
		return shape
	}
	shape.Kind = "scalar_json"
	shape.storage = inner
	if len(inner) > catalogNameDiagnosticBytes {
		return shape
	}
	if !json.Valid([]byte(inner)) {
		return shape
	}
	nested, err := decodeTableNameBinding([]byte(inner))
	if err == nil && nested.Version >= 1 && nested.Version <= 3 {
		shape.Kind = "quoted_binding"
		shape.QuotedValid = true
		shape.Version = nested.Version
		shape.innerStorage = nested.Storage
	}
	return shape
}

type catalogNameDiagnosticFrame struct {
	Function string `json:"function"`
	File     string `json:"file"`
	Line     int    `json:"line"`
}

func diagnosticCatalogNameDirectory(site string, row *scm.Scmer, record map[string]json.RawMessage, storage, visible, directory string) {
	defer func() {
		if recover() != nil {
			fmt.Println("DIAG_CATALOG_NAME_DIRECTORY_V1_ERROR")
		}
	}()
	shape := diagnosticCatalogNameShape(record["Name"])
	storageColumn, storageColumnValid := "", false
	visibleColumn, visibleColumnValid := "", false
	if raw := record["storage_name"]; len(raw) != 0 && len(raw) <= catalogNameDiagnosticBytes {
		storageColumnValid = json.Unmarshal(raw, &storageColumn) == nil
	}
	if raw := record["visible_name"]; len(raw) != 0 && len(raw) <= catalogNameDiagnosticBytes {
		visibleColumnValid = json.Unmarshal(raw, &visibleColumn) == nil
	}
	pcs := make([]uintptr, 16)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs)])
	trace := make([]catalogNameDiagnosticFrame, 0, 16)
	for len(trace) < 16 {
		frame, more := frames.Next()
		function, file := frame.Function, filepath.Base(frame.File)
		if len(function) > 256 {
			function = "[oversize_function]"
		}
		if len(file) > 96 {
			file = "[oversize_file]"
		}
		trace = append(trace, catalogNameDiagnosticFrame{function, file, frame.Line})
		if !more {
			break
		}
	}
	event := struct {
		Site                          string                       `json:"site"`
		RowToken                      string                       `json:"row_token"`
		Name                          catalogNameDiagnosticShape   `json:"name"`
		StorageMatchesDirectory       bool                         `json:"decoded_storage_matches_directory"`
		VisibleMatchesDirectory       bool                         `json:"decoded_visible_matches_directory"`
		VisibleColumnValid            bool                         `json:"visible_column_valid_string"`
		VisibleColumnMatchesDecoded   bool                         `json:"visible_column_matches_decoded"`
		StorageColumnValid            bool                         `json:"storage_column_valid_string"`
		StorageColumnMatchesDirectory bool                         `json:"storage_column_matches_directory"`
		InnerStorageMatchesDirectory  bool                         `json:"quoted_inner_storage_matches_directory"`
		Frames                        []catalogNameDiagnosticFrame `json:"frames"`
	}{site, fmt.Sprintf("%p", row), shape, storage == directory, visible == directory, visibleColumnValid, visibleColumnValid && visibleColumn == visible, storageColumnValid, storageColumnValid && storageColumn == directory, shape.QuotedValid && shape.innerStorage == directory, trace}
	data, err := json.Marshal(event)
	if err != nil {
		fmt.Println("DIAG_CATALOG_NAME_DIRECTORY_V1_ERROR")
		return
	}
	fmt.Printf("DIAG_CATALOG_NAME_DIRECTORY_V1 %s\n", data)
}

// The caller just ran the unchanged pre6 Name conversion. Its NewString value
// already owns encoded JSON; no opaque callback/AST/Proc is stringified here.
func diagnosticCatalogNameConversion(row *scm.Scmer, requested, selected *storageShard, wasString bool, converted scm.Scmer, columns []string, values []scm.Scmer) (reported bool) {
	defer func() {
		if recover() != nil {
			fmt.Println("DIAG_CATALOG_NAME_CONVERSION_V1_ERROR")
		}
	}()
	after := catalogNameDiagnosticShape{Kind: "non_string"}
	before := catalogNameDiagnosticShape{Kind: "unproved"}
	if converted.IsString() {
		text := converted.String()
		if len(text) > catalogNameDiagnosticBytes {
			after.Kind = "oversize"
		} else {
			after = diagnosticCatalogNameShape([]byte(text))
			var original string
			if json.Unmarshal([]byte(text), &original) == nil {
				before = diagnosticCatalogNameShape([]byte(original))
			}
		}
	}
	// Emit only the same directory mismatch as the rejecting owner, never a
	// healthy conversion. A missing explicit directory is unproved here.
	directory, directoryPresent := "", false
	for i, name := range columns {
		if name == "storage_name" && i < len(values) && values[i].IsString() {
			directory, directoryPresent = values[i].String(), true
			break
		}
	}
	if !directoryPresent || !converted.IsString() || after.Kind == "oversize" || after.Kind == "unproved" || after.storage == directory {
		return false
	}
	event := struct {
		RowToken            string                     `json:"row_token"`
		RequestedUUID       string                     `json:"requested_uuid"`
		SelectedUUID        string                     `json:"selected_uuid"`
		SameSource          bool                       `json:"same_requested_source"`
		SameHome            bool                       `json:"same_requested_home"`
		SelectedHomePresent bool                       `json:"selected_home_present"`
		SelectedPrivate     bool                       `json:"selected_private"`
		SelectedCodec       int                        `json:"selected_codec_fact"`
		SelectedCodecKnown  bool                       `json:"selected_codec_known"`
		InputWasString      bool                       `json:"input_was_string"`
		Before              catalogNameDiagnosticShape `json:"before"`
		After               catalogNameDiagnosticShape `json:"after"`
	}{fmt.Sprintf("%p", row), requested.uuid.String(), selected.uuid.String(), requested == selected, requested.catalogHome == selected.catalogHome, selected.catalogHome != nil, selected.catalogPrivate.Load(), selected.catalogVersion, selected.catalogVersion >= 1 && selected.catalogVersion <= catalogFormatVersion, wasString, before, after}
	data, err := json.Marshal(event)
	if err != nil {
		fmt.Println("DIAG_CATALOG_NAME_CONVERSION_V1_ERROR")
		return false
	}
	fmt.Printf("DIAG_CATALOG_NAME_CONVERSION_V2 %s\n", data)
	return true
}
