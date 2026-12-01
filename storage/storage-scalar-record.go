// Copyright (C) 2026 Carl-Philip Hänsch
// SPDX-License-Identifier: GPL-3.0-or-later
package storage

import "io"
import "math"
import "bytes"
import "encoding/binary"
import "github.com/launix-de/memcp/scm"

// deserializeScalarRecords owns only v4/encoding4. A record's declared extent
// never consumes its enclosing column's trailer. Historical JSON/procedure
// parsing stays under its existing private storage owner.
func (s *storageSCMERExact) deserializeScalarRecords(f io.Reader) uint {
	var count uint64
	if err := binary.Read(f, binary.LittleEndian, &count); err != nil {
		panic(err)
	}
	if count > uint64(^uint32(0)) {
		panic("scalar column count exceeds row identifier domain")
	}
	s.values = make([]scm.Scmer, 0, min(count, 1024))
	for index := uint64(0); index < count; index++ {
		var kind [1]byte
		readStorageBytes(f, kind[:])
		var length uint64
		if err := binary.Read(f, binary.LittleEndian, &length); err != nil {
			panic(err)
		}
		switch kind[0] {
		case 0:
			if length > uint64(int(^uint(0)>>1)) {
				panic("scalar column record exceeds addressable memory")
			}
			// Do not allocate an untrusted declared length before checking that
			// its bytes exist. CopyN's limited reader also leaves enclosing data.
			var payload bytes.Buffer
			if _, err := io.CopyN(&payload, f, int64(length)); err != nil {
				panic(err)
			}
			s.values = append(s.values, decodePersistentColumnValue(payload.Bytes()))
		case 1:
			if length != 8 {
				panic("float scalar record requires exactly eight bytes")
			}
			var payload [8]byte
			readStorageBytes(f, payload[:])
			s.values = append(s.values, scm.NewFloat(math.Float64frombits(binary.LittleEndian.Uint64(payload[:]))))
		default:
			panic("unknown scalar record kind")
		}
	}
	return uint(count)
}
