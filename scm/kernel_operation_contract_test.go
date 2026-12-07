/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package scm

import "testing"

func TestKernelNativeOperationDirectoryRetainsEveryPredecessorByte(t *testing.T) {
	old := []string{"", "view", "call", "batch", "enlist", "next", "ack", "finish", "prepare", "commit", "rollback", "savepoint", "rollback-savepoint", "receive"}
	for code, method := range old {
		if code == 0 {
			continue
		}
		var args []Scmer
		switch method {
		case "ack":
			args = []Scmer{NewInt(1), NewInt(2)}
		case "enlist":
			args = []Scmer{NewInt(7), NewString("capability")}
		case "prepare", "commit", "rollback", "savepoint", "rollback-savepoint":
			args = []Scmer{NewString("capability")}
		}
		encoded, err := EncodeClusterRequest(ClusterRequest{Method: method, Arguments: args})
		if err != nil || len(encoded) == 0 || encoded[0] != byte(code) {
			t.Fatalf("old operation %s changed its byte: %v %v", method, encoded, err)
		}
		decoded, err := DecodeClusterRequest(encoded, ProcedureDecode{})
		if err != nil || decoded.Method != method || !astStructuralEqual(NewSlice(decoded.Arguments), NewSlice(args)) {
			t.Fatalf("old operation %s changed its arguments: %v %v", method, decoded, err)
		}
	}
}

func TestKernelCatalogOperationsAppendAndUnknownCodesRemainErrors(t *testing.T) {
	for i, method := range []string{"catalog_create", "catalog_position", "catalog_retire", "catalog_key", "catalog_column"} {
		args := []Scmer{NewString("native-declaration"), NewInt(7), NewNil()}
		encoded, err := EncodeClusterRequest(ClusterRequest{Method: method, Arguments: args})
		if err != nil || encoded[0] != byte(14+i) {
			t.Fatalf("new operation %s has wrong code: %v %v", method, encoded, err)
		}
		decoded, err := DecodeClusterRequest(encoded, ProcedureDecode{})
		if err != nil || decoded.Method != method || !astStructuralEqual(NewSlice(decoded.Arguments), NewSlice(args)) {
			t.Fatal("native operation did not roundtrip its original value domain", method, err)
		}
	}
	for _, code := range []byte{0, 255} {
		if _, err := DecodeClusterRequest([]byte{code}, ProcedureDecode{}); err == nil {
			t.Fatal("reserved or unknown operation was accepted")
		}
	}
	for _, method := range []string{"", "unknown-native-operation"} {
		if _, err := EncodeClusterRequest(ClusterRequest{Method: method}); err == nil {
			t.Fatal("unknown native operation was encoded")
		}
	}
}
