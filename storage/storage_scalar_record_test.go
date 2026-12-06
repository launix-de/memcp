// Copyright (C) 2026 Carl-Philip Hänsch
// SPDX-License-Identifier: GPL-3.0-or-later
package storage

import "io"
import "math"
import "strings"
import "encoding/json"
import "bytes"
import "testing"
import "encoding/binary"
import "github.com/launix-de/memcp/scm"

func TestScalarRecordV4PreservesFloatBitsAndEnclosingTrailer(t *testing.T) {
	values := []scm.Scmer{scm.NewFloat(1), scm.NewInt(1), scm.NewString("1"), scm.NewFloat(0),
		scm.NewFloat(math.Copysign(0, -1)), scm.NewFloat(math.Inf(1)), scm.NewFloat(math.Inf(-1)),
		scm.NewFloat(math.Float64frombits(0x7ff8000000000001)),
		scm.NewFloat(math.Float64frombits(0x7ff8000000000042)), scm.NewBool(true), scm.NewNil()}
	var frame bytes.Buffer
	(&StorageSCMER{values: values}).Serialize(&frame)
	if header := frame.Next(3); !bytes.Equal(header, []byte{3, 4, 4}) {
		t.Fatalf("current generic scalar header = %x", header)
	}
	// Deserialize starts after magic, so restore version/encoding explicitly.
	input := bytes.NewBuffer(append([]byte{4, 4}, frame.Bytes()...))
	input.WriteByte(0xb5)
	var restored storageSCMERExact
	if got := restored.Deserialize(input); got != uint(len(values)) {
		t.Fatalf("scalar count = %d", got)
	}
	assertMixedTextScalarReaders(t, &restored, values)
	if trailer, err := input.ReadByte(); err != nil || trailer != 0xb5 || input.Len() != 0 {
		t.Fatalf("v4 reader consumed enclosing trailer: %x %v", trailer, err)
	}
}

func TestExactScalarLegacyJSONVersionsKeepTheirOriginalMeaning(t *testing.T) {
	for _, version := range []byte{1, 2, 3} {
		var frame bytes.Buffer
		frame.WriteByte(version)
		if version != 1 {
			frame.WriteByte(1)
		}
		payloads := []string{`1`, `1.0`, `"1"`, `true`, `null`}
		binary.Write(&frame, binary.LittleEndian, uint64(len(payloads)))
		for _, payload := range payloads {
			binary.Write(&frame, binary.LittleEndian, uint64(len(payload)))
			frame.WriteString(payload)
		}
		frame.WriteByte(0xa6)
		var legacy storageSCMERExact
		legacy.Deserialize(&frame)
		values := []scm.Scmer{scm.NewInt(1), scm.NewFloat(1), scm.NewString("1"), scm.NewBool(true), scm.NewNil()}
		assertMixedTextScalarReaders(t, &legacy, values)
		if tail, err := frame.ReadByte(); err != nil || tail != 0xa6 || frame.Len() != 0 {
			t.Fatal("legacy reader changed record boundaries")
		}
		var rebuilt bytes.Buffer
		legacy.Serialize(&rebuilt)
		if !bytes.Equal(rebuilt.Next(3), []byte{3, 4, 4}) {
			t.Fatal("legacy rebuild did not use current generic scalar format")
		}
		input := bytes.NewBuffer(append([]byte{4, 4}, rebuilt.Bytes()...))
		var current storageSCMERExact
		current.Deserialize(input)
		assertMixedTextScalarReaders(t, &current, values)
	}
}

func TestScalarRecordV4RejectsMalformedFramesWithoutDeclaredLengthAllocation(t *testing.T) {
	frame := func(kind byte, length uint64, payload []byte) []byte {
		data := []byte{4, 4}
		data = binary.LittleEndian.AppendUint64(data, 1)
		data = append(data, kind)
		data = binary.LittleEndian.AppendUint64(data, length)
		return append(data, payload...)
	}
	oversizedCount := binary.LittleEndian.AppendUint64([]byte{4, 4}, uint64(^uint32(0))+1)
	tests := [][]byte{oversizedCount, {4, 1}, {4, 4}, frame(9, 0, nil), frame(1, 7, make([]byte, 7)), frame(1, 9, make([]byte, 9)),
		frame(1, 8, make([]byte, 7)), frame(0, 1, []byte("!")), frame(0, math.MaxUint64, nil),
		frame(0, uint64(int(^uint(0)>>1)), []byte("0"))}
	for index, data := range tests {
		t.Run(string(rune('a'+index)), func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatal("malformed scalar frame was accepted")
				}
			}()
			var column storageSCMERExact
			column.Deserialize(bytes.NewReader(data))
		})
	}
	// A large declared length with immediate EOF must return an input error,
	// rather than allocating that length or imposing an arbitrary valid-size cap.
	defer func() {
		if got := recover(); got != io.EOF {
			t.Fatalf("truncated huge record returned %v", got)
		}
	}()
	var column storageSCMERExact
	column.Deserialize(bytes.NewReader(frame(0, uint64(int(^uint(0)>>1)), nil)))
}

func TestScalarRecordV4EmptyCountLeavesEnclosingTrailer(t *testing.T) {
	frame := binary.LittleEndian.AppendUint64([]byte{4, 4}, 0)
	frame = append(frame, 0xa7)
	input := bytes.NewBuffer(frame)
	var column storageSCMERExact
	if column.Deserialize(input) != 0 || len(column.values) != 0 {
		t.Fatal("empty scalar frame changed count")
	}
	if tail, err := input.ReadByte(); err != nil || tail != 0xa7 || input.Len() != 0 {
		t.Fatal("empty scalar frame consumed trailer")
	}
}

func TestExactScalarV3LargeBufferedGoldenRemainsReadable(t *testing.T) {
	text := strings.Repeat("<catalog>&\"\nGröße", 1000)
	encoded, err := json.Marshal(text)
	if err != nil {
		t.Fatal(err)
	}
	// The previous writer's exact large String/42/NULL golden, independent
	// of today's writer. Magic is consumed by the enclosing column loader.
	frame := []byte{3, 1, 3, 0, 0, 0, 0, 0, 0, 0}
	for _, payload := range [][]byte{encoded, []byte("42"), []byte("null")} {
		frame = binary.LittleEndian.AppendUint64(frame, uint64(len(payload)))
		frame = append(frame, payload...)
	}
	frame = append(frame, 0xb6)
	input := bytes.NewBuffer(frame)
	var column storageSCMERExact
	if column.Deserialize(input) != 3 {
		t.Fatal("old large buffered scalar count changed")
	}
	assertMixedTextScalarReaders(t, &column, []scm.Scmer{scm.NewString(text), scm.NewInt(42), scm.NewNil()})
	if tail, err := input.ReadByte(); err != nil || tail != 0xb6 || input.Len() != 0 {
		t.Fatal("old large buffered scalar consumed trailer")
	}
}
