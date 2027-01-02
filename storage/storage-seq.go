/*
Copyright (C) 2023-2027  Carl-Philip Hänsch

	This program is free software: you can redistribute it and/or modify
	it under the terms of the GNU General Public License as published by
	the Free Software Foundation, either version 3 of the License, or
	(at your option) any later version.

	This program is distributed in the hope that it will be useful,
	but WITHOUT ANY WARRANTY; without even the implied warranty of
	MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
	GNU General Public License for more details.

	You should have received a copy of the GNU General Public License
	along with this program.  If not, see <https://www.gnu.org/licenses/>.
*/
package storage

import "io"
import "fmt"
import "encoding/binary"
import "sync/atomic"
import "github.com/launix-de/memcp/scm"
import "unsafe"

type StorageSeq struct {
	storageJITFunctions
	// data
	recordId,
	start,
	stride StorageInt `jit:"immutable-after-finish"`
	count    uint   `jit:"immutable-after-finish" jitrows:"true"` // number of values
	seqCount uint32 `jit:"immutable-after-finish"`                // number of sequences

	// analysis (lastValue also used as atomic pivot cache for concurrent GetValue)
	lastValue      atomic.Int64 `jit:"atomic-hint"`
	lastStride     int64
	lastValueNil   bool
	lastValueFirst bool
}

func (s *StorageSeq) ComputeSize() uint {
	return uint(unsafe.Sizeof(*s)-unsafe.Sizeof(s.recordId)-unsafe.Sizeof(s.start)-unsafe.Sizeof(s.stride)) + s.recordId.ComputeSize() + s.start.ComputeSize() + s.stride.ComputeSize()
}

func (s *StorageSeq) String() string {
	return fmt.Sprintf("seq[%dx %s/%s]", s.seqCount, s.start.String(), s.stride.String())
}

// storageSeqVersion is the current binary format version for StorageSeq.
// Increment this constant and add a new deserializeSeqV* helper whenever the
// layout after the magic byte changes.  Never delete old helpers.
const storageSeqVersion = 0

// StorageSeq binary layout (magic byte 11 consumed by shard loader):
//
//	[version uint8]    ← first byte read by Deserialize
//	[pad 7 bytes]      ← alignment padding
//	[count uint64]
//	[seqCount uint64]
//	[recordId StorageInt] (with its own magic byte)
//	[start StorageInt]    (with its own magic byte)
//	[stride StorageInt]   (with its own magic byte)
//
// Version history:
//
//	0 (current): layout as above; the version byte was previously the first byte
//	             of a 7-byte ASCII dummy "1234567" (byte value '1'=49).
//	             Legacy detection: if version byte == '1' (49), treat as v0 legacy.

func (s *StorageSeq) JITEmit(ctx *scm.JITContext, idx scm.JITValueDesc, result scm.JITValueDesc) scm.JITValueDesc {
	if idx.Lanes != 0 {
		if s.seqCount > 1 {
			if s.start.hasNull {
				return ctx.EmitGetterLanes(jitGoABI_dba147db6180ad70, unsafe.Pointer(s), idx, s.JITValueType())
			}
			batch := ctx.BeginBatch(idx, uint64(s.count))
			v1 := batch.Slot(scm.JITIntImmediate(0))
			v6 := batch.Slot(scm.JITIntImmediate(0))
			v7 := batch.Slot(scm.JITIntImmediate(0))
			v8 := batch.Slot(scm.JITIntImmediate(0))
			v9 := batch.Slot(scm.JITIntImmediate(0))
			v27 := batch.Slot(scm.JITIntImmediate(0))
			v30 := batch.Slot(scm.JITIntImmediate(0))
			v34 := batch.Slot(scm.JITIntImmediate(0))
			v35 := batch.Slot(scm.JITIntImmediate(0))
			v36 := batch.Slot(scm.JITIntImmediate(0))
			v37 := batch.Slot(scm.JITIntImmediate(0))
			v46 := batch.Slot(scm.JITIntImmediate(0))
			v47 := batch.Slot(scm.JITIntImmediate(0))
			v50 := batch.Slot(scm.JITIntImmediate(0))
			v68 := batch.Slot(scm.JITIntImmediate(0))
			v71 := batch.Slot(scm.JITIntImmediate(0))
			v73 := batch.Slot(scm.JITIntImmediate(0))
			v74 := batch.Slot(scm.JITIntImmediate(0))
			v75 := batch.Slot(scm.JITIntImmediate(0))
			v84 := batch.Slot(scm.JITIntImmediate(0))
			v90 := batch.Slot(scm.JITIntImmediate(0))
			v91 := batch.Slot(scm.JITIntImmediate(0))
			v104 := batch.Slot(scm.JITIntImmediate(0))
			loop := ctx.ReserveLabel()
			batch.Active(scm.JITIntImmediate(-1))
			batch.Join(v1, scm.JITIntImmediate(-1))
			batch.Active(v1)
			v2 := batch.LoadHint(unsafe.Pointer(&s.lastValue))
			v3 := batch.Op(scm.JITIntAnd, v2, scm.JITIntImmediate(4294967295))
			v4 := batch.Op(scm.JITIntSub, scm.JITIntImmediate(int64(s.seqCount)), scm.JITIntImmediate(1))
			v5 := batch.Op(scm.JITIntAnd, v4, scm.JITIntImmediate(4294967295))
			batch.Join(v6, v1)
			batch.Merge(v7, scm.JITIntImmediate(0), v1)
			batch.Merge(v8, v3, v1)
			batch.Merge(v9, v5, v1)
			ctx.MarkLabel(loop)
			v10 := batch.Slot(v6)
			batch.Clear(v6)
			batch.Active(v10)
			v11 := batch.Op(scm.JITIntMul, v8, scm.JITIntImmediate(int64(s.recordId.bitsize)))
			v12 := batch.Op(scm.JITUintQuo, v11, scm.JITIntImmediate(64))
			v13 := batch.Op(scm.JITUintRem, v11, scm.JITIntImmediate(64))
			v14 := batch.Load(s.recordId.chunk, v12)
			v15 := batch.Op(scm.JITUintShl, v14, v13)
			v16 := batch.Op(scm.JITIntAdd, v12, scm.JITIntImmediate(1))
			v17 := batch.Load(s.recordId.chunk, v16)
			v18 := batch.Op(scm.JITIntSub, scm.JITIntImmediate(64), v13)
			v19 := batch.Op(scm.JITUintShr, v17, v18)
			v20 := batch.Op(scm.JITIntOr, v15, v19)
			v21 := batch.Op(scm.JITIntSub, scm.JITIntImmediate(64), scm.JITIntImmediate(int64(s.recordId.bitsize)))
			v22 := batch.Op(scm.JITUintShr, v20, v21)
			v23 := batch.Op(scm.JITIntAdd, v22, scm.JITIntImmediate(int64(s.recordId.offset)))
			v24 := batch.Op(scm.JITIntAnd, v23, scm.JITIntImmediate(4294967295))
			v25 := batch.Op(scm.JITIntGreater, v24, idx)
			v26 := batch.Op(scm.JITIntAnd, v10, v25)
			batch.Join(v27, v26)
			v28 := batch.Op(scm.JITIntXor, v25, scm.JITIntImmediate(-1))
			v29 := batch.Op(scm.JITIntAnd, v10, v28)
			batch.Join(v30, v29)
			v31 := batch.Slot(v30)
			batch.Clear(v30)
			batch.Active(v31)
			v32 := batch.Op(scm.JITIntAdd, v8, scm.JITIntImmediate(1))
			v33 := batch.Op(scm.JITIntAnd, v32, scm.JITIntImmediate(4294967295))
			batch.Join(v34, v31)
			batch.Merge(v35, v8, v31)
			batch.Merge(v36, v33, v31)
			batch.Merge(v37, v9, v31)
			v38 := batch.Slot(v27)
			batch.Clear(v27)
			batch.Active(v38)
			v39 := batch.Op(scm.JITIntSub, v8, scm.JITIntImmediate(1))
			v40 := batch.Op(scm.JITIntAnd, v39, scm.JITIntImmediate(4294967295))
			v41 := batch.Op(scm.JITIntSub, v8, scm.JITIntImmediate(1))
			v42 := batch.Op(scm.JITIntAnd, v41, scm.JITIntImmediate(4294967295))
			batch.Join(v34, v38)
			batch.Merge(v35, v7, v38)
			batch.Merge(v36, v42, v38)
			batch.Merge(v37, v40, v38)
			v43 := batch.Slot(v34)
			batch.Clear(v34)
			batch.Active(v43)
			v44 := batch.Op(scm.JITIntEqual, v35, v37)
			v45 := batch.Op(scm.JITIntAnd, v43, v44)
			batch.Join(v46, v45)
			batch.Merge(v47, v35, v45)
			v48 := batch.Op(scm.JITIntXor, v44, scm.JITIntImmediate(-1))
			v49 := batch.Op(scm.JITIntAnd, v43, v48)
			batch.Join(v50, v49)
			v51 := batch.Slot(v50)
			batch.Clear(v50)
			batch.Active(v51)
			v52 := batch.Op(scm.JITIntMul, v36, scm.JITIntImmediate(int64(s.recordId.bitsize)))
			v53 := batch.Op(scm.JITUintQuo, v52, scm.JITIntImmediate(64))
			v54 := batch.Op(scm.JITUintRem, v52, scm.JITIntImmediate(64))
			v55 := batch.Load(s.recordId.chunk, v53)
			v56 := batch.Op(scm.JITUintShl, v55, v54)
			v57 := batch.Op(scm.JITIntAdd, v53, scm.JITIntImmediate(1))
			v58 := batch.Load(s.recordId.chunk, v57)
			v59 := batch.Op(scm.JITIntSub, scm.JITIntImmediate(64), v54)
			v60 := batch.Op(scm.JITUintShr, v58, v59)
			v61 := batch.Op(scm.JITIntOr, v56, v60)
			v62 := batch.Op(scm.JITIntSub, scm.JITIntImmediate(64), scm.JITIntImmediate(int64(s.recordId.bitsize)))
			v63 := batch.Op(scm.JITUintShr, v61, v62)
			v64 := batch.Op(scm.JITIntAdd, v63, scm.JITIntImmediate(int64(s.recordId.offset)))
			v65 := batch.Op(scm.JITIntAnd, v64, scm.JITIntImmediate(4294967295))
			v66 := batch.Op(scm.JITIntGreater, v65, idx)
			v67 := batch.Op(scm.JITIntAnd, v51, v66)
			batch.Join(v68, v67)
			v69 := batch.Op(scm.JITIntXor, v66, scm.JITIntImmediate(-1))
			v70 := batch.Op(scm.JITIntAnd, v51, v69)
			batch.Join(v71, v70)
			v72 := batch.Slot(v71)
			batch.Clear(v71)
			batch.Active(v72)
			batch.Join(v73, v72)
			batch.Merge(v74, v36, v72)
			batch.Merge(v75, v37, v72)
			v76 := batch.Slot(v68)
			batch.Clear(v68)
			batch.Active(v76)
			v77 := batch.Op(scm.JITIntSub, v36, scm.JITIntImmediate(1))
			v78 := batch.Op(scm.JITIntAnd, v77, scm.JITIntImmediate(4294967295))
			batch.Join(v73, v76)
			batch.Merge(v74, v35, v76)
			batch.Merge(v75, v78, v76)
			v79 := batch.Slot(v73)
			batch.Clear(v73)
			batch.Active(v79)
			v80 := batch.Op(scm.JITIntEqual, v74, v75)
			v81 := batch.Op(scm.JITIntAnd, v79, v80)
			batch.Join(v46, v81)
			batch.Merge(v47, v74, v81)
			v82 := batch.Op(scm.JITIntXor, v80, scm.JITIntImmediate(-1))
			v83 := batch.Op(scm.JITIntAnd, v79, v82)
			batch.Join(v84, v83)
			v85 := batch.Slot(v84)
			batch.Clear(v84)
			batch.Active(v85)
			v86 := batch.Op(scm.JITIntAdd, v74, v75)
			v87 := batch.Op(scm.JITIntAnd, v86, scm.JITIntImmediate(4294967295))
			v88 := batch.Op(scm.JITUintQuo, v87, scm.JITIntImmediate(2))
			v89 := batch.Op(scm.JITIntAnd, v88, scm.JITIntImmediate(4294967295))
			batch.Join(v6, v85)
			batch.Merge(v7, v74, v85)
			batch.Merge(v8, v89, v85)
			batch.Merge(v9, v75, v85)
			batch.Any(v6, loop)
			batch.Active(v46)
			batch.StoreHint(unsafe.Pointer(&s.lastValue), v47)
			batch.Join(v90, v46)
			batch.Merge(v91, v47, v46)
			batch.Active(v90)
			v92 := batch.Op(scm.JITIntMul, v91, scm.JITIntImmediate(int64(s.start.bitsize)))
			v93 := batch.Op(scm.JITUintQuo, v92, scm.JITIntImmediate(64))
			v94 := batch.Op(scm.JITUintRem, v92, scm.JITIntImmediate(64))
			v95 := batch.Load(s.start.chunk, v93)
			v96 := batch.Op(scm.JITUintShl, v95, v94)
			v97 := batch.Op(scm.JITIntAdd, v93, scm.JITIntImmediate(1))
			v98 := batch.Load(s.start.chunk, v97)
			v99 := batch.Op(scm.JITIntSub, scm.JITIntImmediate(64), v94)
			v100 := batch.Op(scm.JITUintShr, v98, v99)
			v101 := batch.Op(scm.JITIntOr, v96, v100)
			v102 := batch.Op(scm.JITIntSub, scm.JITIntImmediate(64), scm.JITIntImmediate(int64(s.start.bitsize)))
			v103 := batch.Op(scm.JITUintShr, v101, v102)
			batch.Join(v104, v90)
			batch.Active(v104)
			v105 := batch.Op(scm.JITIntAdd, v103, scm.JITIntImmediate(int64(s.start.offset)))
			v106 := batch.Op(scm.JITIntMul, v91, scm.JITIntImmediate(int64(s.stride.bitsize)))
			v107 := batch.Op(scm.JITUintQuo, v106, scm.JITIntImmediate(64))
			v108 := batch.Op(scm.JITUintRem, v106, scm.JITIntImmediate(64))
			v109 := batch.Load(s.stride.chunk, v107)
			v110 := batch.Op(scm.JITUintShl, v109, v108)
			v111 := batch.Op(scm.JITIntAdd, v107, scm.JITIntImmediate(1))
			v112 := batch.Load(s.stride.chunk, v111)
			v113 := batch.Op(scm.JITIntSub, scm.JITIntImmediate(64), v108)
			v114 := batch.Op(scm.JITUintShr, v112, v113)
			v115 := batch.Op(scm.JITIntOr, v110, v114)
			v116 := batch.Op(scm.JITIntSub, scm.JITIntImmediate(64), scm.JITIntImmediate(int64(s.stride.bitsize)))
			v117 := batch.Op(scm.JITUintShr, v115, v116)
			v118 := batch.Op(scm.JITIntAdd, v117, scm.JITIntImmediate(int64(s.stride.offset)))
			v119 := batch.Op(scm.JITIntMul, v91, scm.JITIntImmediate(int64(s.recordId.bitsize)))
			v120 := batch.Op(scm.JITUintQuo, v119, scm.JITIntImmediate(64))
			v121 := batch.Op(scm.JITUintRem, v119, scm.JITIntImmediate(64))
			v122 := batch.Load(s.recordId.chunk, v120)
			v123 := batch.Op(scm.JITUintShl, v122, v121)
			v124 := batch.Op(scm.JITIntAdd, v120, scm.JITIntImmediate(1))
			v125 := batch.Load(s.recordId.chunk, v124)
			v126 := batch.Op(scm.JITIntSub, scm.JITIntImmediate(64), v121)
			v127 := batch.Op(scm.JITUintShr, v125, v126)
			v128 := batch.Op(scm.JITIntOr, v123, v127)
			v129 := batch.Op(scm.JITIntSub, scm.JITIntImmediate(64), scm.JITIntImmediate(int64(s.recordId.bitsize)))
			v130 := batch.Op(scm.JITUintShr, v128, v129)
			v131 := batch.Op(scm.JITIntAdd, v130, scm.JITIntImmediate(int64(s.recordId.offset)))
			v132 := batch.Op(scm.JITIntSub, idx, v131)
			v133 := batch.Op(scm.JITIntMul, v132, v118)
			v134 := batch.Op(scm.JITIntAdd, v105, v133)
			return batch.Result(v134)
		}
		if s.start.hasNull {
			return ctx.EmitGetterLanes(jitGoABI_dba147db6180ad70, unsafe.Pointer(s), idx, s.JITValueType())
		}
		batch := ctx.BeginBatch(idx, uint64(s.count))
		v1 := batch.Op(scm.JITIntMul, scm.JITIntImmediate(0), scm.JITIntImmediate(int64(s.start.bitsize)))
		v2 := batch.Op(scm.JITUintQuo, v1, scm.JITIntImmediate(64))
		v3 := batch.Op(scm.JITUintRem, v1, scm.JITIntImmediate(64))
		v4 := batch.Load(s.start.chunk, v2)
		v5 := batch.Op(scm.JITUintShl, v4, v3)
		v6 := batch.Op(scm.JITIntAdd, v2, scm.JITIntImmediate(1))
		v7 := batch.Load(s.start.chunk, v6)
		v8 := batch.Op(scm.JITIntSub, scm.JITIntImmediate(64), v3)
		v9 := batch.Op(scm.JITUintShr, v7, v8)
		v10 := batch.Op(scm.JITIntOr, v5, v9)
		v11 := batch.Op(scm.JITIntSub, scm.JITIntImmediate(64), scm.JITIntImmediate(int64(s.start.bitsize)))
		v12 := batch.Op(scm.JITUintShr, v10, v11)
		v13 := batch.Op(scm.JITIntAdd, v12, scm.JITIntImmediate(int64(s.start.offset)))
		v14 := batch.Op(scm.JITIntMul, scm.JITIntImmediate(0), scm.JITIntImmediate(int64(s.stride.bitsize)))
		v15 := batch.Op(scm.JITUintQuo, v14, scm.JITIntImmediate(64))
		v16 := batch.Op(scm.JITUintRem, v14, scm.JITIntImmediate(64))
		v17 := batch.Load(s.stride.chunk, v15)
		v18 := batch.Op(scm.JITUintShl, v17, v16)
		v19 := batch.Op(scm.JITIntAdd, v15, scm.JITIntImmediate(1))
		v20 := batch.Load(s.stride.chunk, v19)
		v21 := batch.Op(scm.JITIntSub, scm.JITIntImmediate(64), v16)
		v22 := batch.Op(scm.JITUintShr, v20, v21)
		v23 := batch.Op(scm.JITIntOr, v18, v22)
		v24 := batch.Op(scm.JITIntSub, scm.JITIntImmediate(64), scm.JITIntImmediate(int64(s.stride.bitsize)))
		v25 := batch.Op(scm.JITUintShr, v23, v24)
		v26 := batch.Op(scm.JITIntAdd, v25, scm.JITIntImmediate(int64(s.stride.offset)))
		v27 := batch.Op(scm.JITIntMul, scm.JITIntImmediate(0), scm.JITIntImmediate(int64(s.recordId.bitsize)))
		v28 := batch.Op(scm.JITUintQuo, v27, scm.JITIntImmediate(64))
		v29 := batch.Op(scm.JITUintRem, v27, scm.JITIntImmediate(64))
		v30 := batch.Load(s.recordId.chunk, v28)
		v31 := batch.Op(scm.JITUintShl, v30, v29)
		v32 := batch.Op(scm.JITIntAdd, v28, scm.JITIntImmediate(1))
		v33 := batch.Load(s.recordId.chunk, v32)
		v34 := batch.Op(scm.JITIntSub, scm.JITIntImmediate(64), v29)
		v35 := batch.Op(scm.JITUintShr, v33, v34)
		v36 := batch.Op(scm.JITIntOr, v31, v35)
		v37 := batch.Op(scm.JITIntSub, scm.JITIntImmediate(64), scm.JITIntImmediate(int64(s.recordId.bitsize)))
		v38 := batch.Op(scm.JITUintShr, v36, v37)
		v39 := batch.Op(scm.JITIntAdd, v38, scm.JITIntImmediate(int64(s.recordId.offset)))
		v40 := batch.Op(scm.JITIntSub, idx, v39)
		v41 := batch.Op(scm.JITIntMul, v40, v26)
		v42 := batch.Op(scm.JITIntAdd, v13, v41)
		return batch.Result(v42)
	}
	var d15 scm.JITValueDesc
	_ = d15
	var d16 scm.JITValueDesc
	_ = d16
	var d17 scm.JITValueDesc
	_ = d17
	var d46 scm.JITValueDesc
	_ = d46
	var d47 scm.JITValueDesc
	_ = d47
	var d48 scm.JITValueDesc
	_ = d48
	var d49 scm.JITValueDesc
	_ = d49
	var d50 scm.JITValueDesc
	_ = d50
	var d51 scm.JITValueDesc
	_ = d51
	var d52 scm.JITValueDesc
	_ = d52
	var d53 scm.JITValueDesc
	_ = d53
	var d54 scm.JITValueDesc
	_ = d54
	var d55 scm.JITValueDesc
	_ = d55
	var d56 scm.JITValueDesc
	_ = d56
	var d57 scm.JITValueDesc
	_ = d57
	var d58 scm.JITValueDesc
	_ = d58
	var d59 scm.JITValueDesc
	_ = d59
	var d60 scm.JITValueDesc
	_ = d60
	var d61 scm.JITValueDesc
	_ = d61
	var d62 scm.JITValueDesc
	_ = d62
	var d63 scm.JITValueDesc
	_ = d63
	var d64 scm.JITValueDesc
	_ = d64
	var d65 scm.JITValueDesc
	_ = d65
	var d66 scm.JITValueDesc
	_ = d66
	var d67 scm.JITValueDesc
	_ = d67
	var d68 scm.JITValueDesc
	_ = d68
	var d69 scm.JITValueDesc
	_ = d69
	var d70 scm.JITValueDesc
	_ = d70
	var d71 scm.JITValueDesc
	_ = d71
	var d72 scm.JITValueDesc
	_ = d72
	var d114 scm.JITValueDesc
	_ = d114
	var d115 scm.JITValueDesc
	_ = d115
	var d116 scm.JITValueDesc
	_ = d116
	var d117 scm.JITValueDesc
	_ = d117
	var d118 scm.JITValueDesc
	_ = d118
	var d119 scm.JITValueDesc
	_ = d119
	var d120 scm.JITValueDesc
	_ = d120
	var d121 scm.JITValueDesc
	_ = d121
	var d122 scm.JITValueDesc
	_ = d122
	var d123 scm.JITValueDesc
	_ = d123
	var d124 scm.JITValueDesc
	_ = d124
	var d125 scm.JITValueDesc
	_ = d125
	var d126 scm.JITValueDesc
	_ = d126
	var d127 scm.JITValueDesc
	_ = d127
	var d128 scm.JITValueDesc
	_ = d128
	var d129 scm.JITValueDesc
	_ = d129
	var d130 scm.JITValueDesc
	_ = d130
	var d131 scm.JITValueDesc
	_ = d131
	var d132 scm.JITValueDesc
	_ = d132
	var d133 scm.JITValueDesc
	_ = d133
	var d134 scm.JITValueDesc
	_ = d134
	var d135 scm.JITValueDesc
	_ = d135
	var d136 scm.JITValueDesc
	_ = d136
	var d137 scm.JITValueDesc
	_ = d137
	var d138 scm.JITValueDesc
	_ = d138
	var d205 scm.JITValueDesc
	_ = d205
	var d206 scm.JITValueDesc
	_ = d206
	var d207 scm.JITValueDesc
	_ = d207
	var d208 scm.JITValueDesc
	_ = d208
	var d209 scm.JITValueDesc
	_ = d209
	var d210 scm.JITValueDesc
	_ = d210
	var d211 scm.JITValueDesc
	_ = d211
	var d212 scm.JITValueDesc
	_ = d212
	var d213 scm.JITValueDesc
	_ = d213
	var d214 scm.JITValueDesc
	_ = d214
	var d215 scm.JITValueDesc
	_ = d215
	var d293 scm.JITValueDesc
	_ = d293
	var d294 scm.JITValueDesc
	_ = d294
	var d374 scm.JITValueDesc
	_ = d374
	var d375 scm.JITValueDesc
	_ = d375
	var d376 scm.JITValueDesc
	_ = d376
	var d377 scm.JITValueDesc
	_ = d377
	var d378 scm.JITValueDesc
	_ = d378
	var d379 scm.JITValueDesc
	_ = d379
	var d380 scm.JITValueDesc
	_ = d380
	var d381 scm.JITValueDesc
	_ = d381
	var d382 scm.JITValueDesc
	_ = d382
	var d383 scm.JITValueDesc
	_ = d383
	var d384 scm.JITValueDesc
	_ = d384
	var d385 scm.JITValueDesc
	_ = d385
	var d386 scm.JITValueDesc
	_ = d386
	var d387 scm.JITValueDesc
	_ = d387
	var d388 scm.JITValueDesc
	_ = d388
	var d389 scm.JITValueDesc
	_ = d389
	var d390 scm.JITValueDesc
	_ = d390
	var d391 scm.JITValueDesc
	_ = d391
	var d392 scm.JITValueDesc
	_ = d392
	var d393 scm.JITValueDesc
	_ = d393
	var d394 scm.JITValueDesc
	_ = d394
	var d395 scm.JITValueDesc
	_ = d395
	var d396 scm.JITValueDesc
	_ = d396
	var d397 scm.JITValueDesc
	_ = d397
	var d398 scm.JITValueDesc
	_ = d398
	var d399 scm.JITValueDesc
	_ = d399
	var d400 scm.JITValueDesc
	_ = d400
	var d401 scm.JITValueDesc
	_ = d401
	var d402 scm.JITValueDesc
	_ = d402
	var d403 scm.JITValueDesc
	_ = d403
	var d513 scm.JITValueDesc
	_ = d513
	var d514 scm.JITValueDesc
	_ = d514
	var d515 scm.JITValueDesc
	_ = d515
	var d516 scm.JITValueDesc
	_ = d516
	var d517 scm.JITValueDesc
	_ = d517
	var d518 scm.JITValueDesc
	_ = d518
	var d519 scm.JITValueDesc
	_ = d519
	var d636 scm.JITValueDesc
	_ = d636
	var d637 scm.JITValueDesc
	_ = d637
	var d756 scm.JITValueDesc
	_ = d756
	var d757 scm.JITValueDesc
	_ = d757
	var d758 scm.JITValueDesc
	_ = d758
	var d759 scm.JITValueDesc
	_ = d759
	var d760 scm.JITValueDesc
	_ = d760
	var d761 scm.JITValueDesc
	_ = d761
	var d762 scm.JITValueDesc
	_ = d762
	var d763 scm.JITValueDesc
	_ = d763
	var d764 scm.JITValueDesc
	_ = d764
	var d765 scm.JITValueDesc
	_ = d765
	var d766 scm.JITValueDesc
	_ = d766
	var d767 scm.JITValueDesc
	_ = d767
	var d768 scm.JITValueDesc
	_ = d768
	var d769 scm.JITValueDesc
	_ = d769
	var d770 scm.JITValueDesc
	_ = d770
	var d771 scm.JITValueDesc
	_ = d771
	var d772 scm.JITValueDesc
	_ = d772
	var d773 scm.JITValueDesc
	_ = d773
	var d774 scm.JITValueDesc
	_ = d774
	var d775 scm.JITValueDesc
	_ = d775
	var d776 scm.JITValueDesc
	_ = d776
	var d777 scm.JITValueDesc
	_ = d777
	var d778 scm.JITValueDesc
	_ = d778
	var d779 scm.JITValueDesc
	_ = d779
	var d780 scm.JITValueDesc
	_ = d780
	var d781 scm.JITValueDesc
	_ = d781
	var d782 scm.JITValueDesc
	_ = d782
	var d783 scm.JITValueDesc
	_ = d783
	var d784 scm.JITValueDesc
	_ = d784
	var d785 scm.JITValueDesc
	_ = d785
	var d786 scm.JITValueDesc
	_ = d786
	var d787 scm.JITValueDesc
	_ = d787
	var d788 scm.JITValueDesc
	_ = d788
	var d789 scm.JITValueDesc
	_ = d789
	var d790 scm.JITValueDesc
	_ = d790
	var d791 scm.JITValueDesc
	_ = d791
	var d792 scm.JITValueDesc
	_ = d792
	var d793 scm.JITValueDesc
	_ = d793
	var d794 scm.JITValueDesc
	_ = d794
	var d795 scm.JITValueDesc
	_ = d795
	var d796 scm.JITValueDesc
	_ = d796
	var d797 scm.JITValueDesc
	_ = d797
	var d798 scm.JITValueDesc
	_ = d798
	var d799 scm.JITValueDesc
	_ = d799
	var d800 scm.JITValueDesc
	_ = d800
	var d801 scm.JITValueDesc
	_ = d801
	var d802 scm.JITValueDesc
	_ = d802
	var d803 scm.JITValueDesc
	_ = d803
	var d804 scm.JITValueDesc
	_ = d804
	var d805 scm.JITValueDesc
	_ = d805
	var d806 scm.JITValueDesc
	_ = d806
	var d807 scm.JITValueDesc
	_ = d807
	var d808 scm.JITValueDesc
	_ = d808
	var d809 scm.JITValueDesc
	_ = d809
	var d810 scm.JITValueDesc
	_ = d810
	var d811 scm.JITValueDesc
	_ = d811
	var d812 scm.JITValueDesc
	_ = d812
	var d813 scm.JITValueDesc
	_ = d813
	var d814 scm.JITValueDesc
	_ = d814
	var d815 scm.JITValueDesc
	_ = d815
	var d816 scm.JITValueDesc
	_ = d816
	var d817 scm.JITValueDesc
	_ = d817
	var d818 scm.JITValueDesc
	_ = d818
	var d819 scm.JITValueDesc
	_ = d819
	var d821 scm.JITValueDesc
	_ = d821
	var d822 scm.JITValueDesc
	_ = d822
	var d823 scm.JITValueDesc
	_ = d823
	var d824 scm.JITValueDesc
	_ = d824
	var d825 scm.JITValueDesc
	_ = d825
	/* DO NEVER MANUALLY EDIT THIS SECTION. RUN make jitgen TO UPDATE */
	ctx.TrackPointer(unsafe.Pointer(s))
	thisptr := scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(int64(uintptr(unsafe.Pointer(s)))), NoHeapPointer: true}
	standaloneFrame := ctx.BeginStandaloneFrame()
	var idxInt scm.JITValueDesc
	if idx.Loc == scm.LocImm {
		idxInt = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(idx.Imm.Int())}
	} else if idx.Loc == scm.LocRegPair {
		ctx.FreeReg(idx.Reg)
		idxInt = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: idx.Reg2}
		ctx.BindReg(idx.Reg2, &idxInt)
	} else {
		idxInt = idx
	}
	phiBase0 := ctx.AllocStack(int32(160))
	var bbs [16]scm.BBDescriptor
	bbs[2].PhiBase = int32(phiBase0) + int32(0)
	bbs[3].PhiBase = int32(phiBase0) + int32(16)
	bbs[4].PhiBase = int32(phiBase0) + int32(64)
	bbs[6].PhiBase = int32(phiBase0) + int32(80)
	bbs[10].PhiBase = int32(phiBase0) + int32(128)
	var storageIdxIntHome scm.JITValueDesc
	storageInputsProtected := ctx.StorageInputsInRegisters
	storageIdxIntHome = idxInt
	if storageInputsProtected {
		ctx.ProtectDescRegisters(&storageIdxIntHome)
	} else {
		ctx.StabilizeDescForControlFlow(&storageIdxIntHome)
	}
	registerHomes1 := ctx.AllocRegisterHomes(scm.JITRegisterPlan{Slots: [16]scm.JITRegisterSlot{{Color: 0, Width: 1, Cost: 32}, {Color: 1, Width: 1, Cost: 12}, {Color: 2, Width: 1, Cost: 12}}, Count: 3})
	defer ctx.ReleaseRegisterHomes(registerHomes1)
	var r0 scm.Reg
	phiHomeOK2 := registerHomes1.Available&(uint16(1)<<1) == uint16(1)<<1
	if phiHomeOK2 {
		r0 = registerHomes1.Registers[1]
	}
	var r1 scm.Reg
	phiHomeOK3 := registerHomes1.Available&(uint16(1)<<0) == uint16(1)<<0
	if phiHomeOK3 {
		r1 = registerHomes1.Registers[0]
	}
	var r2 scm.Reg
	phiHomeOK4 := registerHomes1.Available&(uint16(1)<<2) == uint16(1)<<2
	if phiHomeOK4 {
		r2 = registerHomes1.Registers[2]
	}
	d5 := scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(0)}
	_ = d5
	var d6 scm.JITValueDesc
	if phiHomeOK2 {
		d6 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r0, ID: 0}
	} else {
		d6 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(16)}
	}
	_ = d6
	var d7 scm.JITValueDesc
	if phiHomeOK3 {
		d7 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r1, ID: 0}
	} else {
		d7 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(32)}
	}
	_ = d7
	var d8 scm.JITValueDesc
	if phiHomeOK4 {
		d8 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r2, ID: 0}
	} else {
		d8 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(48)}
	}
	_ = d8
	d9 := scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(64)}
	_ = d9
	d10 := scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(80)}
	_ = d10
	d11 := scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(96)}
	_ = d11
	d12 := scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(112)}
	_ = d12
	d13 := scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(128)}
	_ = d13
	d14 := scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(144)}
	_ = d14
	if result.Loc == scm.LocAny {
		result = scm.JITValueDesc{Loc: scm.LocRegPair, Type: scm.JITTypeUnknown, Reg: ctx.AllocReg(), Reg2: ctx.AllocReg()}
		ctx.BindReg(result.Reg, &result)
		ctx.BindReg(result.Reg2, &result)
	}
	resultRegsProtected := result.Loc == scm.LocRegPair
	if resultRegsProtected {
		ctx.ProtectReg(result.Reg)
		ctx.ProtectReg(result.Reg2)
	}
	lbl0 := ctx.ReserveLabel()
	bbpos_0_0 := int32(-1)
	_ = bbpos_0_0
	lbl1 := ctx.ReserveLabel()
	_ = lbl1
	bbpos_0_1 := int32(-1)
	_ = bbpos_0_1
	lbl2 := ctx.ReserveLabel()
	_ = lbl2
	bbpos_0_2 := int32(-1)
	_ = bbpos_0_2
	lbl3 := ctx.ReserveLabel()
	_ = lbl3
	bbpos_0_3 := int32(-1)
	_ = bbpos_0_3
	lbl4 := ctx.ReserveLabel()
	_ = lbl4
	bbpos_0_4 := int32(-1)
	_ = bbpos_0_4
	lbl5 := ctx.ReserveLabel()
	_ = lbl5
	bbpos_0_5 := int32(-1)
	_ = bbpos_0_5
	lbl6 := ctx.ReserveLabel()
	_ = lbl6
	bbpos_0_6 := int32(-1)
	_ = bbpos_0_6
	lbl7 := ctx.ReserveLabel()
	_ = lbl7
	bbpos_0_7 := int32(-1)
	_ = bbpos_0_7
	lbl8 := ctx.ReserveLabel()
	_ = lbl8
	bbpos_0_8 := int32(-1)
	_ = bbpos_0_8
	lbl9 := ctx.ReserveLabel()
	_ = lbl9
	bbpos_0_9 := int32(-1)
	_ = bbpos_0_9
	lbl10 := ctx.ReserveLabel()
	_ = lbl10
	bbpos_0_10 := int32(-1)
	_ = bbpos_0_10
	lbl11 := ctx.ReserveLabel()
	_ = lbl11
	bbpos_0_11 := int32(-1)
	_ = bbpos_0_11
	lbl12 := ctx.ReserveLabel()
	_ = lbl12
	bbpos_0_12 := int32(-1)
	_ = bbpos_0_12
	lbl13 := ctx.ReserveLabel()
	_ = lbl13
	bbpos_0_13 := int32(-1)
	_ = bbpos_0_13
	lbl14 := ctx.ReserveLabel()
	_ = lbl14
	bbpos_0_14 := int32(-1)
	_ = bbpos_0_14
	lbl15 := ctx.ReserveLabel()
	_ = lbl15
	bbpos_0_15 := int32(-1)
	_ = bbpos_0_15
	lbl16 := ctx.ReserveLabel()
	_ = lbl16
	bbs[0].Render = func() scm.JITValueDesc {
		if bbs[0].Rendered {
			ctx.EmitJmp(lbl1)
			return result
		}
		bbs[0].Rendered = true
		ctx.FlushRegisterMoves()
		bbpos_0_0 = int32(uintptr(ctx.Ptr) - uintptr(ctx.Start))
		ctx.MarkLabel(lbl1)
		ctx.ResolveFixups()
		d5 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(0)}
		if phiHomeOK2 {
			d6 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r0, ID: 0}
		} else {
			d6 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(16)}
		}
		if phiHomeOK3 {
			d7 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r1, ID: 0}
		} else {
			d7 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(32)}
		}
		if phiHomeOK4 {
			d8 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r2, ID: 0}
		} else {
			d8 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(48)}
		}
		d9 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(64)}
		d10 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(80)}
		d11 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(96)}
		d12 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(112)}
		d13 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(128)}
		d14 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(144)}
		idxInt = storageIdxIntHome
		ctx.ReclaimUntrackedRegs()
		if thisptr.Loc == scm.LocImm {
			fieldAddr := uintptr(thisptr.Imm.Int()) + unsafe.Offsetof((*StorageSeq)(nil).seqCount)
			val := *(*uint32)(unsafe.Pointer(fieldAddr))
			d15 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(int64(val))}
		} else {
			off := int32(unsafe.Offsetof((*StorageSeq)(nil).seqCount))
			r3 := ctx.AllocReg()
			ctx.EmitMovRegMemL(r3, thisptr.Reg, off)
			d15 = scm.JITValueDesc{Loc: scm.LocReg, Reg: r3}
			ctx.BindReg(r3, &d15)
		}
		ctx.EnsureDesc(&d15)
		if d15.Loc == scm.LocImm {
			d16 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagBool, Imm: scm.NewBool(uint64(d15.Imm.Int()) > uint64(0x1))}
		} else {
			r4 := ctx.AllocRegExcept(d15.Reg)
			ctx.EmitCmpRegImm32(d15.Reg, 1)
			d16 = scm.JITValueDesc{Loc: scm.LocFlags, Type: scm.TagBool, Reg: r4, Condition: scm.CondUnsignedAbove}
			ctx.BindReg(r4, &d16)
		}
		ctx.FreeDesc(&d15)
		d17 = d16
		ctx.SyncDesc(&d17)
		if d17.Loc != scm.LocImm && d17.Loc != scm.LocFlags {
			panic("jit: fused If condition is neither scm.LocImm nor scm.LocFlags")
		}
		if d17.Loc == scm.LocImm {
			if d17.Imm.Bool() {
				return bbs[1].Render()
			}
			ctx.EmitStoreToStack(scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(0)}, int32(bbs[2].PhiBase)+int32(0))
			return bbs[2].Render()
		}
		lbl17 := ctx.ReserveLabel()
		ctx.EmitJump(d17.Condition, lbl2)
		ctx.EmitJmp(lbl17)
		ctx.FreeDesc(&d16)
		snap18 := d5
		snap19 := d6
		snap20 := d7
		snap21 := d8
		snap22 := d9
		snap23 := d10
		snap24 := d11
		snap25 := d12
		snap26 := d13
		snap27 := d14
		snap28 := d15
		snap29 := d16
		snap30 := d17
		alloc31 := ctx.SnapshotAllocState()
		ctx.MarkLabel(lbl17)
		ctx.EmitStoreToStack(scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(0)}, int32(bbs[2].PhiBase)+int32(0))
		ctx.EmitJmp(lbl3)
		ctx.RestoreAllocState(alloc31)
		d5 = snap18
		d6 = snap19
		d7 = snap20
		d8 = snap21
		d9 = snap22
		d10 = snap23
		d11 = snap24
		d12 = snap25
		d13 = snap26
		d14 = snap27
		d15 = snap28
		d16 = snap29
		d17 = snap30
		if !bbs[2].Rendered {
			snap32 := d5
			snap33 := d6
			snap34 := d7
			snap35 := d8
			snap36 := d9
			snap37 := d10
			snap38 := d11
			snap39 := d12
			snap40 := d13
			snap41 := d14
			snap42 := d15
			snap43 := d16
			snap44 := d17
			alloc45 := ctx.SnapshotAllocState()
			bbs[2].Render()
			ctx.RestoreAllocState(alloc45)
			d5 = snap32
			d6 = snap33
			d7 = snap34
			d8 = snap35
			d9 = snap36
			d10 = snap37
			d11 = snap38
			d12 = snap39
			d13 = snap40
			d14 = snap41
			d15 = snap42
			d16 = snap43
			d17 = snap44
		}
		if !bbs[1].Rendered {
			return bbs[1].Render()
		}
		return result
		return result
	}
	bbs[1].Render = func() scm.JITValueDesc {
		if bbs[1].Rendered {
			ctx.EmitJmp(lbl2)
			return result
		}
		bbs[1].Rendered = true
		ctx.FlushRegisterMoves()
		bbpos_0_1 = int32(uintptr(ctx.Ptr) - uintptr(ctx.Start))
		ctx.MarkLabel(lbl2)
		ctx.ResolveFixups()
		d5 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(0)}
		if phiHomeOK2 {
			d6 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r0, ID: 0}
		} else {
			d6 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(16)}
		}
		if phiHomeOK3 {
			d7 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r1, ID: 0}
		} else {
			d7 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(32)}
		}
		if phiHomeOK4 {
			d8 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r2, ID: 0}
		} else {
			d8 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(48)}
		}
		d9 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(64)}
		d10 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(80)}
		d11 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(96)}
		d12 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(112)}
		d13 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(128)}
		d14 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(144)}
		idxInt = storageIdxIntHome
		ctx.ReclaimUntrackedRegs()
		r5 := ctx.AllocReg()
		if thisptr.Loc == scm.LocImm {
			fieldAddr := uintptr(thisptr.Imm.Int()) + unsafe.Offsetof((*StorageSeq)(nil).lastValue)
			ctx.EmitMovRegImm64(ctx.ScratchReg, uint64(fieldAddr))
			ctx.EmitAtomicLoad64(r5, ctx.ScratchReg, 0)
		} else {
			off := int32(unsafe.Offsetof((*StorageSeq)(nil).lastValue))
			ctx.EmitAtomicLoad64(r5, thisptr.Reg, off)
		}
		d46 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r5}
		ctx.BindReg(r5, &d46)
		ctx.EnsureDesc(&d46)
		ctx.EnsureDesc(&d46)
		if d46.Loc == scm.LocImm {
			d47 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(int64(uint32(int64(d46.Imm.Int()))))}
		} else {
			r6 := ctx.AllocReg()
			ctx.EmitMovRegReg(r6, d46.Reg)
			ctx.EmitShlRegImm8(r6, 32)
			ctx.EmitShrRegImm8(r6, 32)
			d47 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r6}
			ctx.BindReg(r6, &d47)
		}
		ctx.StabilizeDescForControlFlow(&d47)
		ctx.FreeDesc(&d46)
		if thisptr.Loc == scm.LocImm {
			fieldAddr := uintptr(thisptr.Imm.Int()) + unsafe.Offsetof((*StorageSeq)(nil).seqCount)
			val := *(*uint32)(unsafe.Pointer(fieldAddr))
			d48 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(int64(val))}
		} else {
			off := int32(unsafe.Offsetof((*StorageSeq)(nil).seqCount))
			r7 := ctx.AllocReg()
			ctx.EmitMovRegMemL(r7, thisptr.Reg, off)
			d48 = scm.JITValueDesc{Loc: scm.LocReg, Reg: r7}
			ctx.BindReg(r7, &d48)
		}
		ctx.EnsureDesc(&d48)
		ctx.EnsureDesc(&d48)
		if d48.Loc == scm.LocImm {
			d49 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(d48.Imm.Int() - 1)}
		} else {
			var scratch scm.Reg
			if phiHomeOK4 && r2 != d48.Reg {
				scratch = r2
			} else {
				scratch = ctx.AllocRegExcept(d48.Reg)
			}
			ctx.EmitMovRegReg(scratch, d48.Reg)
			ctx.EmitIntBinaryImm(scm.JITIntSub, 32, scratch, 1)
			d49 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d49)
		}
		if d49.Loc == scm.LocReg && d48.Loc == scm.LocReg && d49.Reg == d48.Reg {
			ctx.TransferReg(d48.Reg)
			d48.Loc = scm.LocNone
		}
		ctx.FreeDesc(&d48)
		ctx.SyncDesc(&d47)
		if d47.Loc == scm.LocReg || d47.Loc == scm.LocFPReg {
			ctx.ProtectReg(d47.Reg)
		} else if d47.Loc == scm.LocRegPair {
			ctx.ProtectReg(d47.Reg)
			ctx.ProtectReg(d47.Reg2)
		}
		ctx.SyncDesc(&d49)
		if d49.Loc == scm.LocReg || d49.Loc == scm.LocFPReg {
			ctx.ProtectReg(d49.Reg)
		} else if d49.Loc == scm.LocRegPair {
			ctx.ProtectReg(d49.Reg)
			ctx.ProtectReg(d49.Reg2)
		}
		if phiHomeOK2 {
			ctx.EmitMovToReg(r0, scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(0)})
		} else {
			ctx.EmitStoreToStack(scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(0)}, int32(bbs[3].PhiBase)+int32(0))
		}
		d50 = d47
		if d50.Loc == scm.LocNone {
			panic("jit: phi source has no location")
		}
		ctx.EnsureDesc(&d50)
		if phiHomeOK3 {
			ctx.EmitMovToReg(r1, d50)
		} else {
			ctx.EmitStoreToStack(d50, int32(bbs[3].PhiBase)+int32(16))
		}
		d51 = d49
		if d51.Loc == scm.LocNone {
			panic("jit: phi source has no location")
		}
		ctx.EnsureDesc(&d51)
		if phiHomeOK4 {
			ctx.EmitMovToReg(r2, d51)
		} else {
			ctx.EmitStoreToStack(d51, int32(bbs[3].PhiBase)+int32(32))
		}
		if d47.Loc == scm.LocReg || d47.Loc == scm.LocFPReg {
			ctx.UnprotectReg(d47.Reg)
		} else if d47.Loc == scm.LocRegPair {
			ctx.UnprotectReg(d47.Reg)
			ctx.UnprotectReg(d47.Reg2)
		}
		if d49.Loc == scm.LocReg || d49.Loc == scm.LocFPReg {
			ctx.UnprotectReg(d49.Reg)
		} else if d49.Loc == scm.LocRegPair {
			ctx.UnprotectReg(d49.Reg)
			ctx.UnprotectReg(d49.Reg2)
		}
		return bbs[3].Render()
		return result
	}
	bbs[2].Render = func() scm.JITValueDesc {
		if bbs[2].Rendered {
			ctx.EmitJmp(lbl3)
			return result
		}
		bbs[2].Rendered = true
		ctx.FlushRegisterMoves()
		bbpos_0_2 = int32(uintptr(ctx.Ptr) - uintptr(ctx.Start))
		ctx.MarkLabel(lbl3)
		ctx.ResolveFixups()
		d5 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(0)}
		if phiHomeOK2 {
			d6 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r0, ID: 0}
		} else {
			d6 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(16)}
		}
		if phiHomeOK3 {
			d7 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r1, ID: 0}
		} else {
			d7 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(32)}
		}
		if phiHomeOK4 {
			d8 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r2, ID: 0}
		} else {
			d8 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(48)}
		}
		d9 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(64)}
		d10 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(80)}
		d11 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(96)}
		d12 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(112)}
		d13 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(128)}
		d14 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(144)}
		idxInt = storageIdxIntHome
		ctx.ReclaimUntrackedRegs()
		ctx.StabilizeDescForControlFlow(&d5)
		ctx.EnsureDesc(&d5)
		d52 = d5
		_ = d52
		ctx.StabilizeDescForControlFlow(&d5)
		bbpos_1_0 := int32(-1)
		_ = bbpos_1_0
		lbl18 := ctx.ReserveLabel()
		_ = lbl18
		bbpos_1_0 = int32(uintptr(ctx.Ptr) - uintptr(ctx.Start))
		ctx.MarkLabel(lbl18)
		ctx.ResolveFixups()
		ctx.ReclaimUntrackedRegs()
		ctx.ReclaimUntrackedRegs()
		ctx.ReclaimUntrackedRegs()
		if thisptr.Loc == scm.LocImm {
			fieldAddr := uintptr(thisptr.Imm.Int()) + unsafe.Offsetof((*StorageSeq)(nil).start) + 48
			val := *(*uint8)(unsafe.Pointer(fieldAddr))
			d53 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(int64(val))}
		} else {
			off := int32(unsafe.Offsetof((*StorageSeq)(nil).start) + 48)
			r8 := ctx.AllocReg()
			ctx.EmitMovRegMemB(r8, thisptr.Reg, off)
			d53 = scm.JITValueDesc{Loc: scm.LocReg, Reg: r8}
			ctx.BindReg(r8, &d53)
		}
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d53)
		ctx.EnsureDesc(&d53)
		if d53.Loc == scm.LocImm {
			d54 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(int64(uint64(uint8(d53.Imm.Int()))))}
		} else {
			r9 := ctx.AllocReg()
			ctx.EmitMovRegReg(r9, d53.Reg)
			ctx.EmitShlRegImm8(r9, 56)
			ctx.EmitShrRegImm8(r9, 56)
			d54 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r9}
			ctx.BindReg(r9, &d54)
		}
		ctx.FreeDesc(&d53)
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d52)
		ctx.EnsureDesc(&d52)
		if d52.Loc == scm.LocImm {
			d55 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(int64(uint64(uint32(d52.Imm.Int()))))}
		} else {
			r10 := ctx.AllocReg()
			ctx.EmitMovRegReg(r10, d52.Reg)
			ctx.EmitShlRegImm8(r10, 32)
			ctx.EmitShrRegImm8(r10, 32)
			d55 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r10}
			ctx.BindReg(r10, &d55)
		}
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d55)
		ctx.EnsureDesc(&d54)
		ctx.EnsureDescsTogether(&d55, &d54)
		if d55.Loc == scm.LocImm && d54.Loc == scm.LocImm {
			d56 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(d55.Imm.Int() * d54.Imm.Int())}
		} else if d55.Loc == scm.LocImm {
			ctx.EnsureDesc(&d54)
			scratch := ctx.AllocRegExcept(d54.Reg)
			ctx.EmitMovRegReg(scratch, d54.Reg)
			ctx.EmitIntBinaryImm(scm.JITIntMul, 64, scratch, d55.Imm.Int())
			d56 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d56)
		} else if d54.Loc == scm.LocImm {
			ctx.EnsureDesc(&d55)
			scratch := ctx.AllocRegExcept(d55.Reg)
			ctx.EmitMovRegReg(scratch, d55.Reg)
			ctx.EmitIntBinaryImm(scm.JITIntMul, 64, scratch, d54.Imm.Int())
			d56 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d56)
		} else {
			ctx.EnsureDesc(&d55)
			ctx.SyncDesc(&d54)
			r11 := ctx.AllocRegExcept(d55.Reg, d54.Reg)
			ctx.EmitMovRegReg(r11, d55.Reg)
			ctx.EmitIntBinary(scm.JITIntMul, 64, r11, &d54)
			d56 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r11}
			ctx.BindReg(r11, &d56)
		}
		if d56.Loc == scm.LocReg && d55.Loc == scm.LocReg && d56.Reg == d55.Reg {
			ctx.TransferReg(d55.Reg)
			d55.Loc = scm.LocNone
		}
		ctx.FreeDesc(&d55)
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d56)
		if d56.Loc == scm.LocImm {
			d57 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(d56.Imm.Int() / 64)}
		} else {
			r12 := ctx.AllocRegExcept(d56.Reg)
			ctx.EmitMovRegReg(r12, d56.Reg)
			ctx.EmitShrRegImm8(r12, 6)
			d57 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r12}
			ctx.BindReg(r12, &d57)
		}
		if d57.Loc == scm.LocReg && d56.Loc == scm.LocReg && d57.Reg == d56.Reg {
			ctx.TransferReg(d56.Reg)
			d56.Loc = scm.LocNone
		}
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d56)
		if d56.Loc == scm.LocImm {
			d58 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(d56.Imm.Int() % 64)}
		} else {
			r13 := ctx.AllocRegExcept(d56.Reg)
			ctx.EmitMovRegReg(r13, d56.Reg)
			ctx.EmitAndRegImm32(r13, 63)
			d58 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r13}
			ctx.BindReg(r13, &d58)
		}
		if d58.Loc == scm.LocReg && d56.Loc == scm.LocReg && d58.Reg == d56.Reg {
			ctx.TransferReg(d56.Reg)
			d56.Loc = scm.LocNone
		}
		ctx.FreeDesc(&d56)
		ctx.ReclaimUntrackedRegs()
		ctx.ReclaimUntrackedRegs()
		if thisptr.Loc == scm.LocImm {
			fieldAddr := uintptr(thisptr.Imm.Int()) + unsafe.Offsetof((*StorageSeq)(nil).start) + 24
			dataPtr := *(*uintptr)(unsafe.Pointer(fieldAddr))
			sliceLen := *(*int)(unsafe.Pointer(fieldAddr + 8))
			sliceCap := *(*int)(unsafe.Pointer(fieldAddr + 16))
			d59 = scm.JITValueDesc{Loc: scm.LocMem, Type: scm.TagSlice, MemPtr: dataPtr, KnownSliceLen: int32(sliceLen), KnownSliceCap: int32(sliceCap), SliceSizeKnown: true, GoArray: true, RelocatablePointer: true, Rooted: true}
		} else {
			r14 := ctx.AllocReg()
			r15 := ctx.AllocRegExcept(r14)
			r16 := ctx.AllocRegExcept(r14, r15)
			off := int32(unsafe.Offsetof((*StorageSeq)(nil).start) + 24)
			ctx.EmitMovRegMem(r14, thisptr.Reg, off)
			ctx.EmitMovRegMem(r15, thisptr.Reg, off+8)
			ctx.EmitMovRegMem(r16, thisptr.Reg, off+16)
			d59 = scm.JITValueDesc{Loc: scm.LocRegTriple, Type: scm.TagSlice, Reg: r14, Reg2: r15, Reg3: r16}
			ctx.BindReg(r14, &d59)
			ctx.BindReg(r15, &d59)
			ctx.BindReg(r16, &d59)
			ctx.BindReg(r14, &d59)
			ctx.BindReg(r15, &d59)
			ctx.BindReg(r16, &d59)
		}
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d57)
		ctx.ReclaimUntrackedRegs()
		d60 = ctx.EmitLoadScalarSliceElement(&d59, &d57, 8, scm.TagInt)
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d60)
		ctx.EnsureDesc(&d58)
		ctx.EnsureDescsTogether(&d60, &d58)
		if d60.Loc == scm.LocImm && d58.Loc == scm.LocImm {
			d61 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(int64(uint64(d60.Imm.Int()) << uint64(d58.Imm.Int())))}
		} else if d58.Loc == scm.LocImm {
			r17 := ctx.AllocRegExcept(d60.Reg)
			ctx.EmitMovRegReg(r17, d60.Reg)
			ctx.EmitShlRegImm8(r17, uint8(d58.Imm.Int()))
			d61 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r17}
			ctx.BindReg(r17, &d61)
		} else {
			shiftSrc := d60.Reg
			r18 := ctx.AllocRegExcept(d60.Reg, d58.Reg)
			ctx.EmitMovRegReg(r18, d60.Reg)
			shiftSrc = r18
			ctx.EmitShiftLeft(shiftSrc, d58.Reg, true)
			d61 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: shiftSrc}
			ctx.BindReg(shiftSrc, &d61)
		}
		if d61.Loc == scm.LocReg && d60.Loc == scm.LocReg && d61.Reg == d60.Reg {
			ctx.TransferReg(d60.Reg)
			d60.Loc = scm.LocNone
		}
		ctx.FreeDesc(&d60)
		ctx.ReclaimUntrackedRegs()
		ctx.ReclaimUntrackedRegs()
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d57)
		ctx.EnsureDesc(&d57)
		if d57.Loc == scm.LocImm {
			d62 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(d57.Imm.Int() + 1)}
		} else {
			scratch := ctx.AllocRegExcept(d57.Reg)
			ctx.EmitMovRegReg(scratch, d57.Reg)
			ctx.EmitIntBinaryImm(scm.JITIntAdd, 64, scratch, 1)
			d62 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d62)
		}
		if d62.Loc == scm.LocReg && d57.Loc == scm.LocReg && d62.Reg == d57.Reg {
			ctx.TransferReg(d57.Reg)
			d57.Loc = scm.LocNone
		}
		ctx.FreeDesc(&d57)
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d62)
		ctx.ReclaimUntrackedRegs()
		d63 = ctx.EmitLoadScalarSliceElement(&d59, &d62, 8, scm.TagInt)
		ctx.FreeDesc(&d62)
		ctx.ReclaimUntrackedRegs()
		d64 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(64)}
		ctx.EnsureDesc(&d58)
		ctx.EnsureDescsTogether(&d64, &d58)
		if d64.Loc == scm.LocImm && d58.Loc == scm.LocImm {
			d65 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(d64.Imm.Int() - d58.Imm.Int())}
		} else if d58.Loc == scm.LocImm && d58.Imm.Int() == 0 {
			ctx.EnsureDesc(&d64)
			r19 := ctx.AllocRegExcept(d64.Reg)
			ctx.EmitMovRegReg(r19, d64.Reg)
			d65 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r19}
			ctx.BindReg(r19, &d65)
		} else if d64.Loc == scm.LocImm {
			ctx.EnsureDesc(&d58)
			scratch := ctx.AllocRegExcept(d58.Reg)
			ctx.EmitMovRegImm64(scratch, uint64(d64.Imm.Int()))
			ctx.EmitIntBinary(scm.JITIntSub, 64, scratch, &d58)
			d65 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d65)
		} else if d58.Loc == scm.LocImm {
			ctx.EnsureDesc(&d64)
			scratch := ctx.AllocRegExcept(d64.Reg)
			ctx.EmitMovRegReg(scratch, d64.Reg)
			ctx.EmitIntBinaryImm(scm.JITIntSub, 64, scratch, d58.Imm.Int())
			d65 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d65)
		} else {
			ctx.EnsureDesc(&d64)
			ctx.SyncDesc(&d58)
			r20 := ctx.AllocRegExcept(d64.Reg, d58.Reg)
			ctx.EmitMovRegReg(r20, d64.Reg)
			ctx.EmitIntBinary(scm.JITIntSub, 64, r20, &d58)
			d65 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r20}
			ctx.BindReg(r20, &d65)
		}
		if d65.Loc == scm.LocReg && d64.Loc == scm.LocReg && d65.Reg == d64.Reg {
			ctx.TransferReg(d64.Reg)
			d64.Loc = scm.LocNone
		}
		ctx.FreeDesc(&d58)
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d63)
		ctx.EnsureDesc(&d65)
		ctx.EnsureDescsTogether(&d63, &d65)
		if d63.Loc == scm.LocImm && d65.Loc == scm.LocImm {
			d66 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(int64(uint64(d63.Imm.Int()) >> uint64(d65.Imm.Int())))}
		} else if d65.Loc == scm.LocImm {
			r21 := ctx.AllocRegExcept(d63.Reg)
			ctx.EmitMovRegReg(r21, d63.Reg)
			ctx.EmitShrRegImm8(r21, uint8(d65.Imm.Int()))
			d66 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r21}
			ctx.BindReg(r21, &d66)
		} else {
			shiftSrc := d63.Reg
			r22 := ctx.AllocRegExcept(d63.Reg, d65.Reg)
			ctx.EmitMovRegReg(r22, d63.Reg)
			shiftSrc = r22
			ctx.EmitShiftRight(shiftSrc, d65.Reg, false)
			d66 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: shiftSrc}
			ctx.BindReg(shiftSrc, &d66)
		}
		if d66.Loc == scm.LocReg && d63.Loc == scm.LocReg && d66.Reg == d63.Reg {
			ctx.TransferReg(d63.Reg)
			d63.Loc = scm.LocNone
		}
		ctx.FreeDesc(&d63)
		ctx.FreeDesc(&d65)
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d61)
		ctx.EnsureDesc(&d66)
		if d61.Loc == scm.LocImm && d66.Loc == scm.LocImm {
			d67 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(d61.Imm.Int() | d66.Imm.Int())}
		} else if d61.Loc == scm.LocImm && d61.Imm.Int() == 0 {
			d67 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: d66.Reg}
			ctx.BindReg(d66.Reg, &d67)
		} else if d66.Loc == scm.LocImm && d66.Imm.Int() == 0 {
			r23 := ctx.AllocRegExcept(d61.Reg)
			ctx.EmitMovRegReg(r23, d61.Reg)
			d67 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r23}
			ctx.BindReg(r23, &d67)
		} else if d61.Loc == scm.LocImm {
			scratch := ctx.AllocRegExcept(d66.Reg)
			ctx.EmitMovRegImm64(scratch, uint64(d61.Imm.Int()))
			ctx.EmitOrInt64(scratch, d66.Reg)
			d67 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d67)
		} else if d66.Loc == scm.LocImm {
			r24 := ctx.AllocRegExcept(d61.Reg)
			ctx.EmitMovRegReg(r24, d61.Reg)
			if d66.Imm.Int() >= -2147483648 && d66.Imm.Int() <= 2147483647 {
				ctx.EmitOrRegImm32(r24, int32(d66.Imm.Int()))
			} else {
				ctx.EmitMovRegImm64(ctx.ScratchReg, uint64(d66.Imm.Int()))
				ctx.EmitOrInt64(r24, ctx.ScratchReg)
			}
			d67 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r24}
			ctx.BindReg(r24, &d67)
		} else {
			r25 := ctx.AllocRegExcept(d61.Reg, d66.Reg)
			ctx.EmitMovRegReg(r25, d61.Reg)
			ctx.EmitOrInt64(r25, d66.Reg)
			d67 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r25}
			ctx.BindReg(r25, &d67)
		}
		if d67.Loc == scm.LocReg && d61.Loc == scm.LocReg && d67.Reg == d61.Reg {
			ctx.TransferReg(d61.Reg)
			d61.Loc = scm.LocNone
		}
		ctx.FreeDesc(&d61)
		ctx.FreeDesc(&d66)
		ctx.ReclaimUntrackedRegs()
		d68 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(64)}
		ctx.EnsureDesc(&d54)
		ctx.EnsureDescsTogether(&d68, &d54)
		if d68.Loc == scm.LocImm && d54.Loc == scm.LocImm {
			d69 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(d68.Imm.Int() - d54.Imm.Int())}
		} else if d54.Loc == scm.LocImm && d54.Imm.Int() == 0 {
			ctx.EnsureDesc(&d68)
			r26 := ctx.AllocRegExcept(d68.Reg)
			ctx.EmitMovRegReg(r26, d68.Reg)
			d69 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r26}
			ctx.BindReg(r26, &d69)
		} else if d68.Loc == scm.LocImm {
			ctx.EnsureDesc(&d54)
			scratch := ctx.AllocRegExcept(d54.Reg)
			ctx.EmitMovRegImm64(scratch, uint64(d68.Imm.Int()))
			ctx.EmitIntBinary(scm.JITIntSub, 64, scratch, &d54)
			d69 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d69)
		} else if d54.Loc == scm.LocImm {
			ctx.EnsureDesc(&d68)
			scratch := ctx.AllocRegExcept(d68.Reg)
			ctx.EmitMovRegReg(scratch, d68.Reg)
			ctx.EmitIntBinaryImm(scm.JITIntSub, 64, scratch, d54.Imm.Int())
			d69 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d69)
		} else {
			ctx.EnsureDesc(&d68)
			ctx.SyncDesc(&d54)
			r27 := ctx.AllocRegExcept(d68.Reg, d54.Reg)
			ctx.EmitMovRegReg(r27, d68.Reg)
			ctx.EmitIntBinary(scm.JITIntSub, 64, r27, &d54)
			d69 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r27}
			ctx.BindReg(r27, &d69)
		}
		if d69.Loc == scm.LocReg && d68.Loc == scm.LocReg && d69.Reg == d68.Reg {
			ctx.TransferReg(d68.Reg)
			d68.Loc = scm.LocNone
		}
		ctx.FreeDesc(&d54)
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d67)
		ctx.EnsureDesc(&d69)
		ctx.EnsureDescsTogether(&d67, &d69)
		if d67.Loc == scm.LocImm && d69.Loc == scm.LocImm {
			d70 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(int64(uint64(d67.Imm.Int()) >> uint64(d69.Imm.Int())))}
		} else if d69.Loc == scm.LocImm {
			r28 := ctx.AllocRegExcept(d67.Reg)
			ctx.EmitMovRegReg(r28, d67.Reg)
			ctx.EmitShrRegImm8(r28, uint8(d69.Imm.Int()))
			d70 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r28}
			ctx.BindReg(r28, &d70)
		} else {
			shiftSrc := d67.Reg
			r29 := ctx.AllocRegExcept(d67.Reg, d69.Reg)
			ctx.EmitMovRegReg(r29, d67.Reg)
			shiftSrc = r29
			ctx.EmitShiftRight(shiftSrc, d69.Reg, false)
			d70 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: shiftSrc}
			ctx.BindReg(shiftSrc, &d70)
		}
		if d70.Loc == scm.LocReg && d67.Loc == scm.LocReg && d70.Reg == d67.Reg {
			ctx.TransferReg(d67.Reg)
			d67.Loc = scm.LocNone
		}
		ctx.FreeDesc(&d67)
		ctx.FreeDesc(&d69)
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d70)
		ctx.StabilizeDescForControlFlow(&d70)
		if thisptr.Loc == scm.LocImm {
			fieldAddr := uintptr(thisptr.Imm.Int()) + unsafe.Offsetof((*StorageSeq)(nil).start) + 80
			val := *(*bool)(unsafe.Pointer(fieldAddr))
			d71 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagBool, Imm: scm.NewBool(val)}
		} else {
			off := int32(unsafe.Offsetof((*StorageSeq)(nil).start) + 80)
			r30 := ctx.AllocReg()
			ctx.EmitMovRegMemB(r30, thisptr.Reg, off)
			d71 = scm.JITValueDesc{Loc: scm.LocReg, Reg: r30}
			ctx.BindReg(r30, &d71)
		}
		d72 = d71
		ctx.EnsureDesc(&d72)
		if d72.Loc != scm.LocImm && d72.Loc != scm.LocReg {
			panic("jit: If condition is neither scm.LocImm nor scm.LocReg")
		}
		if d72.Loc == scm.LocImm {
			if d72.Imm.Bool() {
				return bbs[15].Render()
			}
			return bbs[14].Render()
		}
		ctx.EmitCmpRegImm32(d72.Reg, 0)
		ctx.EmitJump(scm.CondNotEqual, lbl16)
		if bbs[14].Rendered {
			ctx.EmitJmp(lbl15)
		}
		ctx.FlushRegisterMoves()
		if !bbs[14].Rendered {
			snap73 := d5
			snap74 := d6
			snap75 := d7
			snap76 := d8
			snap77 := d9
			snap78 := d10
			snap79 := d11
			snap80 := d12
			snap81 := d13
			snap82 := d14
			snap83 := d15
			snap84 := d16
			snap85 := d17
			snap86 := d46
			snap87 := d47
			snap88 := d48
			snap89 := d49
			snap90 := d50
			snap91 := d51
			snap92 := d52
			snap93 := d53
			snap94 := d54
			snap95 := d55
			snap96 := d56
			snap97 := d57
			snap98 := d58
			snap99 := d59
			snap100 := d60
			snap101 := d61
			snap102 := d62
			snap103 := d63
			snap104 := d64
			snap105 := d65
			snap106 := d66
			snap107 := d67
			snap108 := d68
			snap109 := d69
			snap110 := d70
			snap111 := d71
			snap112 := d72
			alloc113 := ctx.SnapshotAllocState()
			bbs[14].Render()
			ctx.RestoreAllocState(alloc113)
			d5 = snap73
			d6 = snap74
			d7 = snap75
			d8 = snap76
			d9 = snap77
			d10 = snap78
			d11 = snap79
			d12 = snap80
			d13 = snap81
			d14 = snap82
			d15 = snap83
			d16 = snap84
			d17 = snap85
			d46 = snap86
			d47 = snap87
			d48 = snap88
			d49 = snap89
			d50 = snap90
			d51 = snap91
			d52 = snap92
			d53 = snap93
			d54 = snap94
			d55 = snap95
			d56 = snap96
			d57 = snap97
			d58 = snap98
			d59 = snap99
			d60 = snap100
			d61 = snap101
			d62 = snap102
			d63 = snap103
			d64 = snap104
			d65 = snap105
			d66 = snap106
			d67 = snap107
			d68 = snap108
			d69 = snap109
			d70 = snap110
			d71 = snap111
			d72 = snap112
		}
		if !bbs[15].Rendered {
			return bbs[15].Render()
		}
		return result
		ctx.FreeDesc(&d71)
		return result
	}
	bbs[3].Render = func() scm.JITValueDesc {
		if bbs[3].Rendered {
			ctx.EmitJmp(lbl4)
			return result
		}
		bbs[3].Rendered = true
		ctx.FlushRegisterMoves()
		bbpos_0_3 = int32(uintptr(ctx.Ptr) - uintptr(ctx.Start))
		ctx.MarkLabel(lbl4)
		ctx.ResolveFixups()
		d5 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(0)}
		if phiHomeOK2 {
			d6 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r0, ID: 0}
		} else {
			d6 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(16)}
		}
		if phiHomeOK3 {
			d7 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r1, ID: 0}
		} else {
			d7 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(32)}
		}
		if phiHomeOK4 {
			d8 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r2, ID: 0}
		} else {
			d8 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(48)}
		}
		d9 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(64)}
		d10 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(80)}
		d11 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(96)}
		d12 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(112)}
		d13 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(128)}
		d14 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(144)}
		idxInt = storageIdxIntHome
		if phiHomeOK2 && d6.Loc == scm.LocReg {
			ctx.BindReg(r0, &d6)
		}
		if phiHomeOK3 && d7.Loc == scm.LocReg {
			ctx.BindReg(r1, &d7)
		}
		if phiHomeOK4 && d8.Loc == scm.LocReg {
			ctx.BindReg(r2, &d8)
		}
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d7)
		d114 = d7
		_ = d114
		ctx.StabilizeDescForControlFlow(&d7)
		bbpos_2_0 := int32(-1)
		_ = bbpos_2_0
		lbl19 := ctx.ReserveLabel()
		_ = lbl19
		bbpos_2_0 = int32(uintptr(ctx.Ptr) - uintptr(ctx.Start))
		ctx.MarkLabel(lbl19)
		ctx.ResolveFixups()
		ctx.ReclaimUntrackedRegs()
		ctx.ReclaimUntrackedRegs()
		ctx.ReclaimUntrackedRegs()
		if thisptr.Loc == scm.LocImm {
			fieldAddr := uintptr(thisptr.Imm.Int()) + unsafe.Offsetof((*StorageSeq)(nil).recordId) + 48
			val := *(*uint8)(unsafe.Pointer(fieldAddr))
			d115 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(int64(val))}
		} else {
			off := int32(unsafe.Offsetof((*StorageSeq)(nil).recordId) + 48)
			r31 := ctx.AllocReg()
			ctx.EmitMovRegMemB(r31, thisptr.Reg, off)
			d115 = scm.JITValueDesc{Loc: scm.LocReg, Reg: r31}
			ctx.BindReg(r31, &d115)
		}
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d115)
		ctx.EnsureDesc(&d115)
		if d115.Loc == scm.LocImm {
			d116 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(int64(uint64(uint8(d115.Imm.Int()))))}
		} else {
			r32 := ctx.AllocReg()
			ctx.EmitMovRegReg(r32, d115.Reg)
			ctx.EmitShlRegImm8(r32, 56)
			ctx.EmitShrRegImm8(r32, 56)
			d116 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r32}
			ctx.BindReg(r32, &d116)
		}
		ctx.FreeDesc(&d115)
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d114)
		ctx.EnsureDesc(&d114)
		if d114.Loc == scm.LocImm {
			d117 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(int64(uint64(uint32(d114.Imm.Int()))))}
		} else {
			r33 := ctx.AllocReg()
			ctx.EmitMovRegReg(r33, d114.Reg)
			ctx.EmitShlRegImm8(r33, 32)
			ctx.EmitShrRegImm8(r33, 32)
			d117 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r33}
			ctx.BindReg(r33, &d117)
		}
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d117)
		ctx.EnsureDesc(&d116)
		ctx.EnsureDescsTogether(&d117, &d116)
		if d117.Loc == scm.LocImm && d116.Loc == scm.LocImm {
			d118 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(d117.Imm.Int() * d116.Imm.Int())}
		} else if d117.Loc == scm.LocImm {
			ctx.EnsureDesc(&d116)
			scratch := ctx.AllocRegExcept(d116.Reg)
			ctx.EmitMovRegReg(scratch, d116.Reg)
			ctx.EmitIntBinaryImm(scm.JITIntMul, 64, scratch, d117.Imm.Int())
			d118 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d118)
		} else if d116.Loc == scm.LocImm {
			ctx.EnsureDesc(&d117)
			scratch := ctx.AllocRegExcept(d117.Reg)
			ctx.EmitMovRegReg(scratch, d117.Reg)
			ctx.EmitIntBinaryImm(scm.JITIntMul, 64, scratch, d116.Imm.Int())
			d118 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d118)
		} else {
			ctx.EnsureDesc(&d117)
			ctx.SyncDesc(&d116)
			r34 := ctx.AllocRegExcept(d117.Reg, d116.Reg)
			ctx.EmitMovRegReg(r34, d117.Reg)
			ctx.EmitIntBinary(scm.JITIntMul, 64, r34, &d116)
			d118 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r34}
			ctx.BindReg(r34, &d118)
		}
		if d118.Loc == scm.LocReg && d117.Loc == scm.LocReg && d118.Reg == d117.Reg {
			ctx.TransferReg(d117.Reg)
			d117.Loc = scm.LocNone
		}
		ctx.FreeDesc(&d117)
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d118)
		if d118.Loc == scm.LocImm {
			d119 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(d118.Imm.Int() / 64)}
		} else {
			r35 := ctx.AllocRegExcept(d118.Reg)
			ctx.EmitMovRegReg(r35, d118.Reg)
			ctx.EmitShrRegImm8(r35, 6)
			d119 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r35}
			ctx.BindReg(r35, &d119)
		}
		if d119.Loc == scm.LocReg && d118.Loc == scm.LocReg && d119.Reg == d118.Reg {
			ctx.TransferReg(d118.Reg)
			d118.Loc = scm.LocNone
		}
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d118)
		if d118.Loc == scm.LocImm {
			d120 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(d118.Imm.Int() % 64)}
		} else {
			r36 := ctx.AllocRegExcept(d118.Reg)
			ctx.EmitMovRegReg(r36, d118.Reg)
			ctx.EmitAndRegImm32(r36, 63)
			d120 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r36}
			ctx.BindReg(r36, &d120)
		}
		if d120.Loc == scm.LocReg && d118.Loc == scm.LocReg && d120.Reg == d118.Reg {
			ctx.TransferReg(d118.Reg)
			d118.Loc = scm.LocNone
		}
		ctx.FreeDesc(&d118)
		ctx.ReclaimUntrackedRegs()
		ctx.ReclaimUntrackedRegs()
		if thisptr.Loc == scm.LocImm {
			fieldAddr := uintptr(thisptr.Imm.Int()) + unsafe.Offsetof((*StorageSeq)(nil).recordId) + 24
			dataPtr := *(*uintptr)(unsafe.Pointer(fieldAddr))
			sliceLen := *(*int)(unsafe.Pointer(fieldAddr + 8))
			sliceCap := *(*int)(unsafe.Pointer(fieldAddr + 16))
			d121 = scm.JITValueDesc{Loc: scm.LocMem, Type: scm.TagSlice, MemPtr: dataPtr, KnownSliceLen: int32(sliceLen), KnownSliceCap: int32(sliceCap), SliceSizeKnown: true, GoArray: true, RelocatablePointer: true, Rooted: true}
		} else {
			r37 := ctx.AllocReg()
			r38 := ctx.AllocRegExcept(r37)
			r39 := ctx.AllocRegExcept(r37, r38)
			off := int32(unsafe.Offsetof((*StorageSeq)(nil).recordId) + 24)
			ctx.EmitMovRegMem(r37, thisptr.Reg, off)
			ctx.EmitMovRegMem(r38, thisptr.Reg, off+8)
			ctx.EmitMovRegMem(r39, thisptr.Reg, off+16)
			d121 = scm.JITValueDesc{Loc: scm.LocRegTriple, Type: scm.TagSlice, Reg: r37, Reg2: r38, Reg3: r39}
			ctx.BindReg(r37, &d121)
			ctx.BindReg(r38, &d121)
			ctx.BindReg(r39, &d121)
			ctx.BindReg(r37, &d121)
			ctx.BindReg(r38, &d121)
			ctx.BindReg(r39, &d121)
		}
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d119)
		ctx.ReclaimUntrackedRegs()
		d122 = ctx.EmitLoadScalarSliceElement(&d121, &d119, 8, scm.TagInt)
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d122)
		ctx.EnsureDesc(&d120)
		ctx.EnsureDescsTogether(&d122, &d120)
		if d122.Loc == scm.LocImm && d120.Loc == scm.LocImm {
			d123 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(int64(uint64(d122.Imm.Int()) << uint64(d120.Imm.Int())))}
		} else if d120.Loc == scm.LocImm {
			r40 := ctx.AllocRegExcept(d122.Reg)
			ctx.EmitMovRegReg(r40, d122.Reg)
			ctx.EmitShlRegImm8(r40, uint8(d120.Imm.Int()))
			d123 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r40}
			ctx.BindReg(r40, &d123)
		} else {
			shiftSrc := d122.Reg
			r41 := ctx.AllocRegExcept(d122.Reg, d120.Reg)
			ctx.EmitMovRegReg(r41, d122.Reg)
			shiftSrc = r41
			ctx.EmitShiftLeft(shiftSrc, d120.Reg, true)
			d123 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: shiftSrc}
			ctx.BindReg(shiftSrc, &d123)
		}
		if d123.Loc == scm.LocReg && d122.Loc == scm.LocReg && d123.Reg == d122.Reg {
			ctx.TransferReg(d122.Reg)
			d122.Loc = scm.LocNone
		}
		ctx.FreeDesc(&d122)
		ctx.ReclaimUntrackedRegs()
		ctx.ReclaimUntrackedRegs()
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d119)
		ctx.EnsureDesc(&d119)
		if d119.Loc == scm.LocImm {
			d124 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(d119.Imm.Int() + 1)}
		} else {
			scratch := ctx.AllocRegExcept(d119.Reg)
			ctx.EmitMovRegReg(scratch, d119.Reg)
			ctx.EmitIntBinaryImm(scm.JITIntAdd, 64, scratch, 1)
			d124 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d124)
		}
		if d124.Loc == scm.LocReg && d119.Loc == scm.LocReg && d124.Reg == d119.Reg {
			ctx.TransferReg(d119.Reg)
			d119.Loc = scm.LocNone
		}
		ctx.FreeDesc(&d119)
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d124)
		ctx.ReclaimUntrackedRegs()
		d125 = ctx.EmitLoadScalarSliceElement(&d121, &d124, 8, scm.TagInt)
		ctx.FreeDesc(&d124)
		ctx.ReclaimUntrackedRegs()
		d126 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(64)}
		ctx.EnsureDesc(&d120)
		ctx.EnsureDescsTogether(&d126, &d120)
		if d126.Loc == scm.LocImm && d120.Loc == scm.LocImm {
			d127 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(d126.Imm.Int() - d120.Imm.Int())}
		} else if d120.Loc == scm.LocImm && d120.Imm.Int() == 0 {
			ctx.EnsureDesc(&d126)
			r42 := ctx.AllocRegExcept(d126.Reg)
			ctx.EmitMovRegReg(r42, d126.Reg)
			d127 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r42}
			ctx.BindReg(r42, &d127)
		} else if d126.Loc == scm.LocImm {
			ctx.EnsureDesc(&d120)
			scratch := ctx.AllocRegExcept(d120.Reg)
			ctx.EmitMovRegImm64(scratch, uint64(d126.Imm.Int()))
			ctx.EmitIntBinary(scm.JITIntSub, 64, scratch, &d120)
			d127 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d127)
		} else if d120.Loc == scm.LocImm {
			ctx.EnsureDesc(&d126)
			scratch := ctx.AllocRegExcept(d126.Reg)
			ctx.EmitMovRegReg(scratch, d126.Reg)
			ctx.EmitIntBinaryImm(scm.JITIntSub, 64, scratch, d120.Imm.Int())
			d127 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d127)
		} else {
			ctx.EnsureDesc(&d126)
			ctx.SyncDesc(&d120)
			r43 := ctx.AllocRegExcept(d126.Reg, d120.Reg)
			ctx.EmitMovRegReg(r43, d126.Reg)
			ctx.EmitIntBinary(scm.JITIntSub, 64, r43, &d120)
			d127 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r43}
			ctx.BindReg(r43, &d127)
		}
		if d127.Loc == scm.LocReg && d126.Loc == scm.LocReg && d127.Reg == d126.Reg {
			ctx.TransferReg(d126.Reg)
			d126.Loc = scm.LocNone
		}
		ctx.FreeDesc(&d120)
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d125)
		ctx.EnsureDesc(&d127)
		ctx.EnsureDescsTogether(&d125, &d127)
		if d125.Loc == scm.LocImm && d127.Loc == scm.LocImm {
			d128 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(int64(uint64(d125.Imm.Int()) >> uint64(d127.Imm.Int())))}
		} else if d127.Loc == scm.LocImm {
			r44 := ctx.AllocRegExcept(d125.Reg)
			ctx.EmitMovRegReg(r44, d125.Reg)
			ctx.EmitShrRegImm8(r44, uint8(d127.Imm.Int()))
			d128 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r44}
			ctx.BindReg(r44, &d128)
		} else {
			shiftSrc := d125.Reg
			r45 := ctx.AllocRegExcept(d125.Reg, d127.Reg)
			ctx.EmitMovRegReg(r45, d125.Reg)
			shiftSrc = r45
			ctx.EmitShiftRight(shiftSrc, d127.Reg, false)
			d128 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: shiftSrc}
			ctx.BindReg(shiftSrc, &d128)
		}
		if d128.Loc == scm.LocReg && d125.Loc == scm.LocReg && d128.Reg == d125.Reg {
			ctx.TransferReg(d125.Reg)
			d125.Loc = scm.LocNone
		}
		ctx.FreeDesc(&d125)
		ctx.FreeDesc(&d127)
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d123)
		ctx.EnsureDesc(&d128)
		if d123.Loc == scm.LocImm && d128.Loc == scm.LocImm {
			d129 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(d123.Imm.Int() | d128.Imm.Int())}
		} else if d123.Loc == scm.LocImm && d123.Imm.Int() == 0 {
			d129 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: d128.Reg}
			ctx.BindReg(d128.Reg, &d129)
		} else if d128.Loc == scm.LocImm && d128.Imm.Int() == 0 {
			r46 := ctx.AllocRegExcept(d123.Reg)
			ctx.EmitMovRegReg(r46, d123.Reg)
			d129 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r46}
			ctx.BindReg(r46, &d129)
		} else if d123.Loc == scm.LocImm {
			scratch := ctx.AllocRegExcept(d128.Reg)
			ctx.EmitMovRegImm64(scratch, uint64(d123.Imm.Int()))
			ctx.EmitOrInt64(scratch, d128.Reg)
			d129 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d129)
		} else if d128.Loc == scm.LocImm {
			r47 := ctx.AllocRegExcept(d123.Reg)
			ctx.EmitMovRegReg(r47, d123.Reg)
			if d128.Imm.Int() >= -2147483648 && d128.Imm.Int() <= 2147483647 {
				ctx.EmitOrRegImm32(r47, int32(d128.Imm.Int()))
			} else {
				ctx.EmitMovRegImm64(ctx.ScratchReg, uint64(d128.Imm.Int()))
				ctx.EmitOrInt64(r47, ctx.ScratchReg)
			}
			d129 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r47}
			ctx.BindReg(r47, &d129)
		} else {
			r48 := ctx.AllocRegExcept(d123.Reg, d128.Reg)
			ctx.EmitMovRegReg(r48, d123.Reg)
			ctx.EmitOrInt64(r48, d128.Reg)
			d129 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r48}
			ctx.BindReg(r48, &d129)
		}
		if d129.Loc == scm.LocReg && d123.Loc == scm.LocReg && d129.Reg == d123.Reg {
			ctx.TransferReg(d123.Reg)
			d123.Loc = scm.LocNone
		}
		ctx.FreeDesc(&d123)
		ctx.FreeDesc(&d128)
		ctx.ReclaimUntrackedRegs()
		d130 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(64)}
		ctx.EnsureDesc(&d116)
		ctx.EnsureDescsTogether(&d130, &d116)
		if d130.Loc == scm.LocImm && d116.Loc == scm.LocImm {
			d131 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(d130.Imm.Int() - d116.Imm.Int())}
		} else if d116.Loc == scm.LocImm && d116.Imm.Int() == 0 {
			ctx.EnsureDesc(&d130)
			r49 := ctx.AllocRegExcept(d130.Reg)
			ctx.EmitMovRegReg(r49, d130.Reg)
			d131 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r49}
			ctx.BindReg(r49, &d131)
		} else if d130.Loc == scm.LocImm {
			ctx.EnsureDesc(&d116)
			scratch := ctx.AllocRegExcept(d116.Reg)
			ctx.EmitMovRegImm64(scratch, uint64(d130.Imm.Int()))
			ctx.EmitIntBinary(scm.JITIntSub, 64, scratch, &d116)
			d131 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d131)
		} else if d116.Loc == scm.LocImm {
			ctx.EnsureDesc(&d130)
			scratch := ctx.AllocRegExcept(d130.Reg)
			ctx.EmitMovRegReg(scratch, d130.Reg)
			ctx.EmitIntBinaryImm(scm.JITIntSub, 64, scratch, d116.Imm.Int())
			d131 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d131)
		} else {
			ctx.EnsureDesc(&d130)
			ctx.SyncDesc(&d116)
			r50 := ctx.AllocRegExcept(d130.Reg, d116.Reg)
			ctx.EmitMovRegReg(r50, d130.Reg)
			ctx.EmitIntBinary(scm.JITIntSub, 64, r50, &d116)
			d131 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r50}
			ctx.BindReg(r50, &d131)
		}
		if d131.Loc == scm.LocReg && d130.Loc == scm.LocReg && d131.Reg == d130.Reg {
			ctx.TransferReg(d130.Reg)
			d130.Loc = scm.LocNone
		}
		ctx.FreeDesc(&d116)
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d129)
		ctx.EnsureDesc(&d131)
		ctx.EnsureDescsTogether(&d129, &d131)
		if d129.Loc == scm.LocImm && d131.Loc == scm.LocImm {
			d132 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(int64(uint64(d129.Imm.Int()) >> uint64(d131.Imm.Int())))}
		} else if d131.Loc == scm.LocImm {
			r51 := ctx.AllocRegExcept(d129.Reg)
			ctx.EmitMovRegReg(r51, d129.Reg)
			ctx.EmitShrRegImm8(r51, uint8(d131.Imm.Int()))
			d132 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r51}
			ctx.BindReg(r51, &d132)
		} else {
			shiftSrc := d129.Reg
			r52 := ctx.AllocRegExcept(d129.Reg, d131.Reg)
			ctx.EmitMovRegReg(r52, d129.Reg)
			shiftSrc = r52
			ctx.EmitShiftRight(shiftSrc, d131.Reg, false)
			d132 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: shiftSrc}
			ctx.BindReg(shiftSrc, &d132)
		}
		if d132.Loc == scm.LocReg && d129.Loc == scm.LocReg && d132.Reg == d129.Reg {
			ctx.TransferReg(d129.Reg)
			d129.Loc = scm.LocNone
		}
		ctx.FreeDesc(&d129)
		ctx.FreeDesc(&d131)
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d132)
		ctx.EnsureDesc(&d132)
		ctx.EnsureDesc(&d132)
		if d132.Loc == scm.LocImm {
			d133 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(int64(int64(uint64(d132.Imm.Int()))))}
		} else {
			r53 := ctx.AllocReg()
			ctx.EmitMovRegReg(r53, d132.Reg)
			d133 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r53}
			ctx.BindReg(r53, &d133)
		}
		ctx.FreeDesc(&d132)
		if thisptr.Loc == scm.LocImm {
			fieldAddr := uintptr(thisptr.Imm.Int()) + unsafe.Offsetof((*StorageSeq)(nil).recordId) + 56
			val := *(*int64)(unsafe.Pointer(fieldAddr))
			d134 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(val)}
		} else {
			off := int32(unsafe.Offsetof((*StorageSeq)(nil).recordId) + 56)
			r54 := ctx.AllocReg()
			ctx.EmitMovRegMem(r54, thisptr.Reg, off)
			d134 = scm.JITValueDesc{Loc: scm.LocReg, Reg: r54}
			ctx.BindReg(r54, &d134)
		}
		ctx.EnsureDesc(&d133)
		ctx.EnsureDesc(&d134)
		ctx.EnsureDescsTogether(&d133, &d134)
		if d133.Loc == scm.LocImm && d134.Loc == scm.LocImm {
			d135 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(d133.Imm.Int() + d134.Imm.Int())}
		} else if d134.Loc == scm.LocImm && d134.Imm.Int() == 0 {
			ctx.EnsureDesc(&d133)
			r55 := ctx.AllocRegExcept(d133.Reg)
			ctx.EmitMovRegReg(r55, d133.Reg)
			d135 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r55}
			ctx.BindReg(r55, &d135)
		} else if d133.Loc == scm.LocImm && d133.Imm.Int() == 0 {
			ctx.EnsureDesc(&d134)
			d135 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: d134.Reg}
			ctx.BindReg(d134.Reg, &d135)
		} else if d133.Loc == scm.LocImm {
			ctx.EnsureDesc(&d134)
			scratch := ctx.AllocRegExcept(d134.Reg)
			ctx.EmitMovRegReg(scratch, d134.Reg)
			ctx.EmitIntBinaryImm(scm.JITIntAdd, 64, scratch, d133.Imm.Int())
			d135 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d135)
		} else if d134.Loc == scm.LocImm {
			ctx.EnsureDesc(&d133)
			scratch := ctx.AllocRegExcept(d133.Reg)
			ctx.EmitMovRegReg(scratch, d133.Reg)
			ctx.EmitIntBinaryImm(scm.JITIntAdd, 64, scratch, d134.Imm.Int())
			d135 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d135)
		} else {
			ctx.EnsureDesc(&d133)
			ctx.SyncDesc(&d134)
			r56 := ctx.AllocRegExcept(d133.Reg, d134.Reg)
			ctx.EmitMovRegReg(r56, d133.Reg)
			ctx.EmitIntBinary(scm.JITIntAdd, 64, r56, &d134)
			d135 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r56}
			ctx.BindReg(r56, &d135)
		}
		if d135.Loc == scm.LocReg && d133.Loc == scm.LocReg && d135.Reg == d133.Reg {
			ctx.TransferReg(d133.Reg)
			d133.Loc = scm.LocNone
		}
		ctx.FreeDesc(&d133)
		ctx.FreeDesc(&d134)
		ctx.EnsureDesc(&d135)
		ctx.EnsureDesc(&d135)
		if d135.Loc == scm.LocImm {
			d136 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(int64(uint32(int64(d135.Imm.Int()))))}
		} else {
			r57 := ctx.AllocReg()
			ctx.EmitMovRegReg(r57, d135.Reg)
			ctx.EmitShlRegImm8(r57, 32)
			ctx.EmitShrRegImm8(r57, 32)
			d136 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r57}
			ctx.BindReg(r57, &d136)
		}
		ctx.FreeDesc(&d135)
		ctx.EnsureDesc(&idxInt)
		ctx.EnsureDesc(&d136)
		ctx.EnsureDescsTogether(&idxInt, &d136)
		if idxInt.Loc == scm.LocImm && d136.Loc == scm.LocImm {
			d137 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagBool, Imm: scm.NewBool(uint64(idxInt.Imm.Int()) < uint64(d136.Imm.Int()))}
		} else if d136.Loc == scm.LocImm {
			r58 := ctx.AllocRegExcept(idxInt.Reg)
			if d136.Imm.Int() >= -2147483648 && d136.Imm.Int() <= 2147483647 {
				ctx.EmitCmpRegImm32(idxInt.Reg, int32(d136.Imm.Int()))
			} else {
				ctx.EmitMovRegImm64(ctx.ScratchReg, uint64(d136.Imm.Int()))
				ctx.EmitCmpInt64(idxInt.Reg, ctx.ScratchReg)
			}
			d137 = scm.JITValueDesc{Loc: scm.LocFlags, Type: scm.TagBool, Reg: r58, Condition: scm.CondUnsignedBelow}
			ctx.BindReg(r58, &d137)
		} else if idxInt.Loc == scm.LocImm {
			r59 := ctx.AllocReg()
			ctx.EmitMovRegImm64(ctx.ScratchReg, uint64(idxInt.Imm.Int()))
			ctx.EmitCmpInt64(ctx.ScratchReg, d136.Reg)
			d137 = scm.JITValueDesc{Loc: scm.LocFlags, Type: scm.TagBool, Reg: r59, Condition: scm.CondUnsignedBelow}
			ctx.BindReg(r59, &d137)
		} else {
			r60 := ctx.AllocRegExcept(idxInt.Reg)
			ctx.EmitCmpInt64(idxInt.Reg, d136.Reg)
			d137 = scm.JITValueDesc{Loc: scm.LocFlags, Type: scm.TagBool, Reg: r60, Condition: scm.CondUnsignedBelow}
			ctx.BindReg(r60, &d137)
		}
		ctx.FreeDesc(&d136)
		d138 = d137
		ctx.SyncDesc(&d138)
		if d138.Loc != scm.LocImm && d138.Loc != scm.LocFlags {
			panic("jit: fused If condition is neither scm.LocImm nor scm.LocFlags")
		}
		if d138.Loc == scm.LocImm {
			if d138.Imm.Bool() {
				return bbs[5].Render()
			}
			return bbs[7].Render()
		}
		ctx.EmitJump(d138.Condition, lbl6)
		if bbs[7].Rendered {
			ctx.EmitJmp(lbl8)
		}
		ctx.FreeDesc(&d137)
		ctx.FlushRegisterMoves()
		if !bbs[7].Rendered {
			snap139 := d5
			snap140 := d6
			snap141 := d7
			snap142 := d8
			snap143 := d9
			snap144 := d10
			snap145 := d11
			snap146 := d12
			snap147 := d13
			snap148 := d14
			snap149 := d15
			snap150 := d16
			snap151 := d17
			snap152 := d46
			snap153 := d47
			snap154 := d48
			snap155 := d49
			snap156 := d50
			snap157 := d51
			snap158 := d52
			snap159 := d53
			snap160 := d54
			snap161 := d55
			snap162 := d56
			snap163 := d57
			snap164 := d58
			snap165 := d59
			snap166 := d60
			snap167 := d61
			snap168 := d62
			snap169 := d63
			snap170 := d64
			snap171 := d65
			snap172 := d66
			snap173 := d67
			snap174 := d68
			snap175 := d69
			snap176 := d70
			snap177 := d71
			snap178 := d72
			snap179 := d114
			snap180 := d115
			snap181 := d116
			snap182 := d117
			snap183 := d118
			snap184 := d119
			snap185 := d120
			snap186 := d121
			snap187 := d122
			snap188 := d123
			snap189 := d124
			snap190 := d125
			snap191 := d126
			snap192 := d127
			snap193 := d128
			snap194 := d129
			snap195 := d130
			snap196 := d131
			snap197 := d132
			snap198 := d133
			snap199 := d134
			snap200 := d135
			snap201 := d136
			snap202 := d137
			snap203 := d138
			alloc204 := ctx.SnapshotAllocState()
			bbs[7].Render()
			ctx.RestoreAllocState(alloc204)
			d5 = snap139
			d6 = snap140
			d7 = snap141
			d8 = snap142
			d9 = snap143
			d10 = snap144
			d11 = snap145
			d12 = snap146
			d13 = snap147
			d14 = snap148
			d15 = snap149
			d16 = snap150
			d17 = snap151
			d46 = snap152
			d47 = snap153
			d48 = snap154
			d49 = snap155
			d50 = snap156
			d51 = snap157
			d52 = snap158
			d53 = snap159
			d54 = snap160
			d55 = snap161
			d56 = snap162
			d57 = snap163
			d58 = snap164
			d59 = snap165
			d60 = snap166
			d61 = snap167
			d62 = snap168
			d63 = snap169
			d64 = snap170
			d65 = snap171
			d66 = snap172
			d67 = snap173
			d68 = snap174
			d69 = snap175
			d70 = snap176
			d71 = snap177
			d72 = snap178
			d114 = snap179
			d115 = snap180
			d116 = snap181
			d117 = snap182
			d118 = snap183
			d119 = snap184
			d120 = snap185
			d121 = snap186
			d122 = snap187
			d123 = snap188
			d124 = snap189
			d125 = snap190
			d126 = snap191
			d127 = snap192
			d128 = snap193
			d129 = snap194
			d130 = snap195
			d131 = snap196
			d132 = snap197
			d133 = snap198
			d134 = snap199
			d135 = snap200
			d136 = snap201
			d137 = snap202
			d138 = snap203
		}
		if !bbs[5].Rendered {
			return bbs[5].Render()
		}
		return result
		return result
	}
	bbs[4].Render = func() scm.JITValueDesc {
		if bbs[4].Rendered {
			ctx.EmitJmp(lbl5)
			return result
		}
		bbs[4].Rendered = true
		ctx.FlushRegisterMoves()
		bbpos_0_4 = int32(uintptr(ctx.Ptr) - uintptr(ctx.Start))
		ctx.MarkLabel(lbl5)
		ctx.ResolveFixups()
		d5 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(0)}
		if phiHomeOK2 {
			d6 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r0, ID: 0}
		} else {
			d6 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(16)}
		}
		if phiHomeOK3 {
			d7 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r1, ID: 0}
		} else {
			d7 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(32)}
		}
		if phiHomeOK4 {
			d8 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r2, ID: 0}
		} else {
			d8 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(48)}
		}
		d9 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(64)}
		d10 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(80)}
		d11 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(96)}
		d12 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(112)}
		d13 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(128)}
		d14 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(144)}
		idxInt = storageIdxIntHome
		ctx.ReclaimUntrackedRegs()
		ctx.StabilizeDescForControlFlow(&d9)
		ctx.EnsureDesc(&d9)
		ctx.EnsureDesc(&d9)
		if d9.Loc == scm.LocImm {
			d205 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(int64(int64(uint32(d9.Imm.Int()))))}
		} else {
			r61 := ctx.AllocReg()
			ctx.EmitMovRegReg(r61, d9.Reg)
			ctx.EmitShlRegImm8(r61, 32)
			ctx.EmitShrRegImm8(r61, 32)
			d205 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r61}
			ctx.BindReg(r61, &d205)
		}
		ctx.EnsureDesc(&d205)
		if thisptr.Loc == scm.LocImm {
			baseReg := ctx.AllocReg()
			if d205.Loc == scm.LocReg {
				ctx.FreeReg(baseReg)
				baseReg = ctx.AllocRegExcept(d205.Reg)
			}
			ctx.EmitMovRegImm64(baseReg, uint64(uintptr(thisptr.Imm.Int())+unsafe.Offsetof((*StorageSeq)(nil).lastValue)))
			if d205.Loc == scm.LocImm {
				ctx.EmitMovRegImm64(ctx.ScratchReg, uint64(d205.Imm.Int()))
				ctx.EmitAtomicStore64(ctx.ScratchReg, baseReg, 0)
			} else {
				ctx.EmitAtomicStore64(d205.Reg, baseReg, 0)
			}
			ctx.FreeReg(baseReg)
		} else {
			off := int32(unsafe.Offsetof((*StorageSeq)(nil).lastValue))
			if d205.Loc == scm.LocImm {
				ctx.EmitMovRegImm64(ctx.ScratchReg, uint64(d205.Imm.Int()))
				ctx.EmitAtomicStore64(ctx.ScratchReg, thisptr.Reg, off)
			} else {
				ctx.EmitAtomicStore64(d205.Reg, thisptr.Reg, off)
			}
		}
		ctx.FreeDesc(&d205)
		ctx.SyncDesc(&d9)
		if d9.Loc == scm.LocReg || d9.Loc == scm.LocFPReg {
			ctx.ProtectReg(d9.Reg)
		} else if d9.Loc == scm.LocRegPair {
			ctx.ProtectReg(d9.Reg)
			ctx.ProtectReg(d9.Reg2)
		}
		d206 = d9
		if d206.Loc == scm.LocNone {
			panic("jit: phi source has no location")
		}
		ctx.EnsureDesc(&d206)
		d207 = d206
		if d207.Loc == scm.LocImm {
			d207 = scm.JITValueDesc{Loc: scm.LocImm, Type: d207.Type, Imm: scm.NewInt(int64(uint64(d207.Imm.Int()) & 0xffffffff))}
		} else {
			ctx.EmitShlRegImm8(d207.Reg, 32)
			ctx.EmitShrRegImm8(d207.Reg, 32)
		}
		ctx.EmitStoreToStack(d207, int32(bbs[2].PhiBase)+int32(0))
		if d9.Loc == scm.LocReg || d9.Loc == scm.LocFPReg {
			ctx.UnprotectReg(d9.Reg)
		} else if d9.Loc == scm.LocRegPair {
			ctx.UnprotectReg(d9.Reg)
			ctx.UnprotectReg(d9.Reg2)
		}
		return bbs[2].Render()
		return result
	}
	bbs[5].Render = func() scm.JITValueDesc {
		if bbs[5].Rendered {
			ctx.EmitJmp(lbl6)
			return result
		}
		bbs[5].Rendered = true
		ctx.FlushRegisterMoves()
		bbpos_0_5 = int32(uintptr(ctx.Ptr) - uintptr(ctx.Start))
		ctx.MarkLabel(lbl6)
		ctx.ResolveFixups()
		d5 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(0)}
		if phiHomeOK2 {
			d6 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r0, ID: 0}
		} else {
			d6 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(16)}
		}
		if phiHomeOK3 {
			d7 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r1, ID: 0}
		} else {
			d7 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(32)}
		}
		if phiHomeOK4 {
			d8 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r2, ID: 0}
		} else {
			d8 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(48)}
		}
		d9 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(64)}
		d10 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(80)}
		d11 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(96)}
		d12 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(112)}
		d13 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(128)}
		d14 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(144)}
		idxInt = storageIdxIntHome
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d7)
		ctx.EnsureDesc(&d7)
		if d7.Loc == scm.LocImm {
			d208 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(d7.Imm.Int() - 1)}
		} else {
			scratch := ctx.AllocRegExcept(d7.Reg)
			ctx.EmitMovRegReg(scratch, d7.Reg)
			ctx.EmitIntBinaryImm(scm.JITIntSub, 32, scratch, 1)
			d208 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d208)
		}
		if d208.Loc == scm.LocReg && d7.Loc == scm.LocReg && d208.Reg == d7.Reg {
			ctx.TransferReg(d7.Reg)
			d7.Loc = scm.LocNone
		}
		ctx.EnsureDesc(&d208)
		ctx.EmitStoreToStack(d208, int32(bbs[6].PhiBase)+int32(32))
		ctx.StabilizeDescForControlFlow(&d208)
		ctx.EnsureDesc(&d7)
		ctx.EnsureDesc(&d7)
		if d7.Loc == scm.LocImm {
			d209 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(d7.Imm.Int() - 1)}
		} else {
			scratch := ctx.AllocRegExcept(d7.Reg)
			ctx.EmitMovRegReg(scratch, d7.Reg)
			ctx.EmitIntBinaryImm(scm.JITIntSub, 32, scratch, 1)
			d209 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d209)
		}
		if d209.Loc == scm.LocReg && d7.Loc == scm.LocReg && d209.Reg == d7.Reg {
			ctx.TransferReg(d7.Reg)
			d7.Loc = scm.LocNone
		}
		ctx.EnsureDesc(&d209)
		ctx.EmitStoreToStack(d209, int32(bbs[6].PhiBase)+int32(16))
		ctx.StabilizeDescForControlFlow(&d209)
		ctx.SyncDesc(&d6)
		if d6.Loc == scm.LocReg || d6.Loc == scm.LocFPReg {
			ctx.ProtectReg(d6.Reg)
		} else if d6.Loc == scm.LocRegPair {
			ctx.ProtectReg(d6.Reg)
			ctx.ProtectReg(d6.Reg2)
		}
		d210 = d6
		if d210.Loc == scm.LocNone {
			panic("jit: phi source has no location")
		}
		ctx.EnsureDesc(&d210)
		d211 = d210
		if d211.Loc == scm.LocImm {
			d211 = scm.JITValueDesc{Loc: scm.LocImm, Type: d211.Type, Imm: scm.NewInt(int64(uint64(d211.Imm.Int()) & 0xffffffff))}
		} else {
			ctx.EmitShlRegImm8(d211.Reg, 32)
			ctx.EmitShrRegImm8(d211.Reg, 32)
		}
		ctx.EmitStoreToStack(d211, int32(bbs[6].PhiBase)+int32(0))
		if d6.Loc == scm.LocReg || d6.Loc == scm.LocFPReg {
			ctx.UnprotectReg(d6.Reg)
		} else if d6.Loc == scm.LocRegPair {
			ctx.UnprotectReg(d6.Reg)
			ctx.UnprotectReg(d6.Reg2)
		}
		return bbs[6].Render()
		return result
	}
	bbs[6].Render = func() scm.JITValueDesc {
		if bbs[6].Rendered {
			ctx.EmitJmp(lbl7)
			return result
		}
		bbs[6].Rendered = true
		ctx.FlushRegisterMoves()
		bbpos_0_6 = int32(uintptr(ctx.Ptr) - uintptr(ctx.Start))
		ctx.MarkLabel(lbl7)
		ctx.ResolveFixups()
		d5 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(0)}
		if phiHomeOK2 {
			d6 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r0, ID: 0}
		} else {
			d6 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(16)}
		}
		if phiHomeOK3 {
			d7 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r1, ID: 0}
		} else {
			d7 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(32)}
		}
		if phiHomeOK4 {
			d8 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r2, ID: 0}
		} else {
			d8 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(48)}
		}
		d9 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(64)}
		d10 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(80)}
		d11 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(96)}
		d12 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(112)}
		d13 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(128)}
		d14 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(144)}
		idxInt = storageIdxIntHome
		ctx.ReclaimUntrackedRegs()
		ctx.StabilizeDescForControlFlow(&d10)
		ctx.StabilizeDescForControlFlow(&d11)
		ctx.StabilizeDescForControlFlow(&d12)
		ctx.EnsureDesc(&d10)
		ctx.EnsureDesc(&d12)
		ctx.EnsureDescsTogether(&d10, &d12)
		if d10.Loc == scm.LocImm && d12.Loc == scm.LocImm {
			d212 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagBool, Imm: scm.NewBool(uint64(d10.Imm.Int()) == uint64(d12.Imm.Int()))}
		} else if d12.Loc == scm.LocImm {
			r62 := ctx.AllocRegExcept(d10.Reg)
			if d12.Imm.Int() >= -2147483648 && d12.Imm.Int() <= 2147483647 {
				ctx.EmitCmpRegImm32(d10.Reg, int32(d12.Imm.Int()))
			} else {
				ctx.EmitMovRegImm64(ctx.ScratchReg, uint64(d12.Imm.Int()))
				ctx.EmitCmpInt64(d10.Reg, ctx.ScratchReg)
			}
			d212 = scm.JITValueDesc{Loc: scm.LocFlags, Type: scm.TagBool, Reg: r62, Condition: scm.CondEqual}
			ctx.BindReg(r62, &d212)
		} else if d10.Loc == scm.LocImm {
			r63 := ctx.AllocReg()
			ctx.EmitMovRegImm64(ctx.ScratchReg, uint64(d10.Imm.Int()))
			ctx.EmitCmpInt64(ctx.ScratchReg, d12.Reg)
			d212 = scm.JITValueDesc{Loc: scm.LocFlags, Type: scm.TagBool, Reg: r63, Condition: scm.CondEqual}
			ctx.BindReg(r63, &d212)
		} else {
			r64 := ctx.AllocRegExcept(d10.Reg)
			ctx.EmitCmpInt64(d10.Reg, d12.Reg)
			d212 = scm.JITValueDesc{Loc: scm.LocFlags, Type: scm.TagBool, Reg: r64, Condition: scm.CondEqual}
			ctx.BindReg(r64, &d212)
		}
		d213 = d212
		ctx.SyncDesc(&d213)
		if d213.Loc != scm.LocImm && d213.Loc != scm.LocFlags {
			panic("jit: fused If condition is neither scm.LocImm nor scm.LocFlags")
		}
		if d213.Loc == scm.LocImm {
			if d213.Imm.Bool() {
				ctx.SyncDesc(&d10)
				if d10.Loc == scm.LocReg || d10.Loc == scm.LocFPReg {
					ctx.ProtectReg(d10.Reg)
				} else if d10.Loc == scm.LocRegPair {
					ctx.ProtectReg(d10.Reg)
					ctx.ProtectReg(d10.Reg2)
				}
				d214 = d10
				if d214.Loc == scm.LocNone {
					panic("jit: phi source has no location")
				}
				ctx.EnsureDesc(&d214)
				d215 = d214
				if d215.Loc == scm.LocImm {
					d215 = scm.JITValueDesc{Loc: scm.LocImm, Type: d215.Type, Imm: scm.NewInt(int64(uint64(d215.Imm.Int()) & 0xffffffff))}
				} else {
					ctx.EmitShlRegImm8(d215.Reg, 32)
					ctx.EmitShrRegImm8(d215.Reg, 32)
				}
				ctx.EmitStoreToStack(d215, int32(bbs[4].PhiBase)+int32(0))
				if d10.Loc == scm.LocReg || d10.Loc == scm.LocFPReg {
					ctx.UnprotectReg(d10.Reg)
				} else if d10.Loc == scm.LocRegPair {
					ctx.UnprotectReg(d10.Reg)
					ctx.UnprotectReg(d10.Reg2)
				}
				return bbs[4].Render()
			}
			return bbs[8].Render()
		}
		lbl20 := ctx.ReserveLabel()
		ctx.EmitJump(d213.Condition, lbl20)
		ctx.EmitJmp(lbl9)
		ctx.FreeDesc(&d212)
		snap216 := d5
		snap217 := d6
		snap218 := d7
		snap219 := d8
		snap220 := d9
		snap221 := d10
		snap222 := d11
		snap223 := d12
		snap224 := d13
		snap225 := d14
		snap226 := d15
		snap227 := d16
		snap228 := d17
		snap229 := d46
		snap230 := d47
		snap231 := d48
		snap232 := d49
		snap233 := d50
		snap234 := d51
		snap235 := d52
		snap236 := d53
		snap237 := d54
		snap238 := d55
		snap239 := d56
		snap240 := d57
		snap241 := d58
		snap242 := d59
		snap243 := d60
		snap244 := d61
		snap245 := d62
		snap246 := d63
		snap247 := d64
		snap248 := d65
		snap249 := d66
		snap250 := d67
		snap251 := d68
		snap252 := d69
		snap253 := d70
		snap254 := d71
		snap255 := d72
		snap256 := d114
		snap257 := d115
		snap258 := d116
		snap259 := d117
		snap260 := d118
		snap261 := d119
		snap262 := d120
		snap263 := d121
		snap264 := d122
		snap265 := d123
		snap266 := d124
		snap267 := d125
		snap268 := d126
		snap269 := d127
		snap270 := d128
		snap271 := d129
		snap272 := d130
		snap273 := d131
		snap274 := d132
		snap275 := d133
		snap276 := d134
		snap277 := d135
		snap278 := d136
		snap279 := d137
		snap280 := d138
		snap281 := d205
		snap282 := d206
		snap283 := d207
		snap284 := d208
		snap285 := d209
		snap286 := d210
		snap287 := d211
		snap288 := d212
		snap289 := d213
		snap290 := d214
		snap291 := d215
		alloc292 := ctx.SnapshotAllocState()
		ctx.MarkLabel(lbl20)
		ctx.SyncDesc(&d10)
		if d10.Loc == scm.LocReg || d10.Loc == scm.LocFPReg {
			ctx.ProtectReg(d10.Reg)
		} else if d10.Loc == scm.LocRegPair {
			ctx.ProtectReg(d10.Reg)
			ctx.ProtectReg(d10.Reg2)
		}
		d293 = d10
		if d293.Loc == scm.LocNone {
			panic("jit: phi source has no location")
		}
		ctx.EnsureDesc(&d293)
		d294 = d293
		if d294.Loc == scm.LocImm {
			d294 = scm.JITValueDesc{Loc: scm.LocImm, Type: d294.Type, Imm: scm.NewInt(int64(uint64(d294.Imm.Int()) & 0xffffffff))}
		} else {
			ctx.EmitShlRegImm8(d294.Reg, 32)
			ctx.EmitShrRegImm8(d294.Reg, 32)
		}
		ctx.EmitStoreToStack(d294, int32(bbs[4].PhiBase)+int32(0))
		if d10.Loc == scm.LocReg || d10.Loc == scm.LocFPReg {
			ctx.UnprotectReg(d10.Reg)
		} else if d10.Loc == scm.LocRegPair {
			ctx.UnprotectReg(d10.Reg)
			ctx.UnprotectReg(d10.Reg2)
		}
		ctx.EmitJmp(lbl5)
		ctx.RestoreAllocState(alloc292)
		d5 = snap216
		d6 = snap217
		d7 = snap218
		d8 = snap219
		d9 = snap220
		d10 = snap221
		d11 = snap222
		d12 = snap223
		d13 = snap224
		d14 = snap225
		d15 = snap226
		d16 = snap227
		d17 = snap228
		d46 = snap229
		d47 = snap230
		d48 = snap231
		d49 = snap232
		d50 = snap233
		d51 = snap234
		d52 = snap235
		d53 = snap236
		d54 = snap237
		d55 = snap238
		d56 = snap239
		d57 = snap240
		d58 = snap241
		d59 = snap242
		d60 = snap243
		d61 = snap244
		d62 = snap245
		d63 = snap246
		d64 = snap247
		d65 = snap248
		d66 = snap249
		d67 = snap250
		d68 = snap251
		d69 = snap252
		d70 = snap253
		d71 = snap254
		d72 = snap255
		d114 = snap256
		d115 = snap257
		d116 = snap258
		d117 = snap259
		d118 = snap260
		d119 = snap261
		d120 = snap262
		d121 = snap263
		d122 = snap264
		d123 = snap265
		d124 = snap266
		d125 = snap267
		d126 = snap268
		d127 = snap269
		d128 = snap270
		d129 = snap271
		d130 = snap272
		d131 = snap273
		d132 = snap274
		d133 = snap275
		d134 = snap276
		d135 = snap277
		d136 = snap278
		d137 = snap279
		d138 = snap280
		d205 = snap281
		d206 = snap282
		d207 = snap283
		d208 = snap284
		d209 = snap285
		d210 = snap286
		d211 = snap287
		d212 = snap288
		d213 = snap289
		d214 = snap290
		d215 = snap291
		if !bbs[4].Rendered {
			snap295 := d5
			snap296 := d6
			snap297 := d7
			snap298 := d8
			snap299 := d9
			snap300 := d10
			snap301 := d11
			snap302 := d12
			snap303 := d13
			snap304 := d14
			snap305 := d15
			snap306 := d16
			snap307 := d17
			snap308 := d46
			snap309 := d47
			snap310 := d48
			snap311 := d49
			snap312 := d50
			snap313 := d51
			snap314 := d52
			snap315 := d53
			snap316 := d54
			snap317 := d55
			snap318 := d56
			snap319 := d57
			snap320 := d58
			snap321 := d59
			snap322 := d60
			snap323 := d61
			snap324 := d62
			snap325 := d63
			snap326 := d64
			snap327 := d65
			snap328 := d66
			snap329 := d67
			snap330 := d68
			snap331 := d69
			snap332 := d70
			snap333 := d71
			snap334 := d72
			snap335 := d114
			snap336 := d115
			snap337 := d116
			snap338 := d117
			snap339 := d118
			snap340 := d119
			snap341 := d120
			snap342 := d121
			snap343 := d122
			snap344 := d123
			snap345 := d124
			snap346 := d125
			snap347 := d126
			snap348 := d127
			snap349 := d128
			snap350 := d129
			snap351 := d130
			snap352 := d131
			snap353 := d132
			snap354 := d133
			snap355 := d134
			snap356 := d135
			snap357 := d136
			snap358 := d137
			snap359 := d138
			snap360 := d205
			snap361 := d206
			snap362 := d207
			snap363 := d208
			snap364 := d209
			snap365 := d210
			snap366 := d211
			snap367 := d212
			snap368 := d213
			snap369 := d214
			snap370 := d215
			snap371 := d293
			snap372 := d294
			alloc373 := ctx.SnapshotAllocState()
			bbs[4].Render()
			ctx.RestoreAllocState(alloc373)
			d5 = snap295
			d6 = snap296
			d7 = snap297
			d8 = snap298
			d9 = snap299
			d10 = snap300
			d11 = snap301
			d12 = snap302
			d13 = snap303
			d14 = snap304
			d15 = snap305
			d16 = snap306
			d17 = snap307
			d46 = snap308
			d47 = snap309
			d48 = snap310
			d49 = snap311
			d50 = snap312
			d51 = snap313
			d52 = snap314
			d53 = snap315
			d54 = snap316
			d55 = snap317
			d56 = snap318
			d57 = snap319
			d58 = snap320
			d59 = snap321
			d60 = snap322
			d61 = snap323
			d62 = snap324
			d63 = snap325
			d64 = snap326
			d65 = snap327
			d66 = snap328
			d67 = snap329
			d68 = snap330
			d69 = snap331
			d70 = snap332
			d71 = snap333
			d72 = snap334
			d114 = snap335
			d115 = snap336
			d116 = snap337
			d117 = snap338
			d118 = snap339
			d119 = snap340
			d120 = snap341
			d121 = snap342
			d122 = snap343
			d123 = snap344
			d124 = snap345
			d125 = snap346
			d126 = snap347
			d127 = snap348
			d128 = snap349
			d129 = snap350
			d130 = snap351
			d131 = snap352
			d132 = snap353
			d133 = snap354
			d134 = snap355
			d135 = snap356
			d136 = snap357
			d137 = snap358
			d138 = snap359
			d205 = snap360
			d206 = snap361
			d207 = snap362
			d208 = snap363
			d209 = snap364
			d210 = snap365
			d211 = snap366
			d212 = snap367
			d213 = snap368
			d214 = snap369
			d215 = snap370
			d293 = snap371
			d294 = snap372
		}
		if !bbs[8].Rendered {
			return bbs[8].Render()
		}
		return result
		return result
	}
	bbs[7].Render = func() scm.JITValueDesc {
		if bbs[7].Rendered {
			ctx.EmitJmp(lbl8)
			return result
		}
		bbs[7].Rendered = true
		ctx.FlushRegisterMoves()
		bbpos_0_7 = int32(uintptr(ctx.Ptr) - uintptr(ctx.Start))
		ctx.MarkLabel(lbl8)
		ctx.ResolveFixups()
		d5 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(0)}
		if phiHomeOK2 {
			d6 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r0, ID: 0}
		} else {
			d6 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(16)}
		}
		if phiHomeOK3 {
			d7 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r1, ID: 0}
		} else {
			d7 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(32)}
		}
		if phiHomeOK4 {
			d8 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r2, ID: 0}
		} else {
			d8 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(48)}
		}
		d9 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(64)}
		d10 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(80)}
		d11 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(96)}
		d12 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(112)}
		d13 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(128)}
		d14 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(144)}
		idxInt = storageIdxIntHome
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d7)
		ctx.EnsureDesc(&d7)
		if d7.Loc == scm.LocImm {
			d374 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(d7.Imm.Int() + 1)}
		} else {
			scratch := ctx.AllocRegExcept(d7.Reg)
			ctx.EmitMovRegReg(scratch, d7.Reg)
			ctx.EmitIntBinaryImm(scm.JITIntAdd, 32, scratch, 1)
			d374 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d374)
		}
		if d374.Loc == scm.LocReg && d7.Loc == scm.LocReg && d374.Reg == d7.Reg {
			ctx.TransferReg(d7.Reg)
			d7.Loc = scm.LocNone
		}
		ctx.EnsureDesc(&d374)
		ctx.EmitStoreToStack(d374, int32(bbs[6].PhiBase)+int32(16))
		ctx.StabilizeDescForControlFlow(&d374)
		ctx.SyncDesc(&d7)
		if d7.Loc == scm.LocReg || d7.Loc == scm.LocFPReg {
			ctx.ProtectReg(d7.Reg)
		} else if d7.Loc == scm.LocRegPair {
			ctx.ProtectReg(d7.Reg)
			ctx.ProtectReg(d7.Reg2)
		}
		ctx.SyncDesc(&d8)
		if d8.Loc == scm.LocReg || d8.Loc == scm.LocFPReg {
			ctx.ProtectReg(d8.Reg)
		} else if d8.Loc == scm.LocRegPair {
			ctx.ProtectReg(d8.Reg)
			ctx.ProtectReg(d8.Reg2)
		}
		d375 = d7
		if d375.Loc == scm.LocNone {
			panic("jit: phi source has no location")
		}
		ctx.EnsureDesc(&d375)
		d376 = d375
		if d376.Loc == scm.LocImm {
			d376 = scm.JITValueDesc{Loc: scm.LocImm, Type: d376.Type, Imm: scm.NewInt(int64(uint64(d376.Imm.Int()) & 0xffffffff))}
		} else {
			ctx.EmitShlRegImm8(d376.Reg, 32)
			ctx.EmitShrRegImm8(d376.Reg, 32)
		}
		ctx.EmitStoreToStack(d376, int32(bbs[6].PhiBase)+int32(0))
		d377 = d8
		if d377.Loc == scm.LocNone {
			panic("jit: phi source has no location")
		}
		ctx.EnsureDesc(&d377)
		d378 = d377
		if d378.Loc == scm.LocImm {
			d378 = scm.JITValueDesc{Loc: scm.LocImm, Type: d378.Type, Imm: scm.NewInt(int64(uint64(d378.Imm.Int()) & 0xffffffff))}
		} else {
			ctx.EmitShlRegImm8(d378.Reg, 32)
			ctx.EmitShrRegImm8(d378.Reg, 32)
		}
		ctx.EmitStoreToStack(d378, int32(bbs[6].PhiBase)+int32(32))
		if d7.Loc == scm.LocReg || d7.Loc == scm.LocFPReg {
			ctx.UnprotectReg(d7.Reg)
		} else if d7.Loc == scm.LocRegPair {
			ctx.UnprotectReg(d7.Reg)
			ctx.UnprotectReg(d7.Reg2)
		}
		if d8.Loc == scm.LocReg || d8.Loc == scm.LocFPReg {
			ctx.UnprotectReg(d8.Reg)
		} else if d8.Loc == scm.LocRegPair {
			ctx.UnprotectReg(d8.Reg)
			ctx.UnprotectReg(d8.Reg2)
		}
		return bbs[6].Render()
		return result
	}
	bbs[8].Render = func() scm.JITValueDesc {
		if bbs[8].Rendered {
			ctx.EmitJmp(lbl9)
			return result
		}
		bbs[8].Rendered = true
		ctx.FlushRegisterMoves()
		bbpos_0_8 = int32(uintptr(ctx.Ptr) - uintptr(ctx.Start))
		ctx.MarkLabel(lbl9)
		ctx.ResolveFixups()
		d5 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(0)}
		if phiHomeOK2 {
			d6 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r0, ID: 0}
		} else {
			d6 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(16)}
		}
		if phiHomeOK3 {
			d7 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r1, ID: 0}
		} else {
			d7 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(32)}
		}
		if phiHomeOK4 {
			d8 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r2, ID: 0}
		} else {
			d8 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(48)}
		}
		d9 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(64)}
		d10 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(80)}
		d11 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(96)}
		d12 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(112)}
		d13 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(128)}
		d14 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(144)}
		idxInt = storageIdxIntHome
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d11)
		d379 = d11
		_ = d379
		ctx.StabilizeDescForControlFlow(&d11)
		bbpos_3_0 := int32(-1)
		_ = bbpos_3_0
		lbl21 := ctx.ReserveLabel()
		_ = lbl21
		bbpos_3_0 = int32(uintptr(ctx.Ptr) - uintptr(ctx.Start))
		ctx.MarkLabel(lbl21)
		ctx.ResolveFixups()
		ctx.ReclaimUntrackedRegs()
		ctx.ReclaimUntrackedRegs()
		ctx.ReclaimUntrackedRegs()
		if thisptr.Loc == scm.LocImm {
			fieldAddr := uintptr(thisptr.Imm.Int()) + unsafe.Offsetof((*StorageSeq)(nil).recordId) + 48
			val := *(*uint8)(unsafe.Pointer(fieldAddr))
			d380 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(int64(val))}
		} else {
			off := int32(unsafe.Offsetof((*StorageSeq)(nil).recordId) + 48)
			r65 := ctx.AllocReg()
			ctx.EmitMovRegMemB(r65, thisptr.Reg, off)
			d380 = scm.JITValueDesc{Loc: scm.LocReg, Reg: r65}
			ctx.BindReg(r65, &d380)
		}
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d380)
		ctx.EnsureDesc(&d380)
		if d380.Loc == scm.LocImm {
			d381 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(int64(uint64(uint8(d380.Imm.Int()))))}
		} else {
			r66 := ctx.AllocReg()
			ctx.EmitMovRegReg(r66, d380.Reg)
			ctx.EmitShlRegImm8(r66, 56)
			ctx.EmitShrRegImm8(r66, 56)
			d381 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r66}
			ctx.BindReg(r66, &d381)
		}
		ctx.FreeDesc(&d380)
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d379)
		ctx.EnsureDesc(&d379)
		if d379.Loc == scm.LocImm {
			d382 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(int64(uint64(uint32(d379.Imm.Int()))))}
		} else {
			r67 := ctx.AllocReg()
			ctx.EmitMovRegReg(r67, d379.Reg)
			ctx.EmitShlRegImm8(r67, 32)
			ctx.EmitShrRegImm8(r67, 32)
			d382 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r67}
			ctx.BindReg(r67, &d382)
		}
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d382)
		ctx.EnsureDesc(&d381)
		ctx.EnsureDescsTogether(&d382, &d381)
		if d382.Loc == scm.LocImm && d381.Loc == scm.LocImm {
			d383 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(d382.Imm.Int() * d381.Imm.Int())}
		} else if d382.Loc == scm.LocImm {
			ctx.EnsureDesc(&d381)
			scratch := ctx.AllocRegExcept(d381.Reg)
			ctx.EmitMovRegReg(scratch, d381.Reg)
			ctx.EmitIntBinaryImm(scm.JITIntMul, 64, scratch, d382.Imm.Int())
			d383 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d383)
		} else if d381.Loc == scm.LocImm {
			ctx.EnsureDesc(&d382)
			scratch := ctx.AllocRegExcept(d382.Reg)
			ctx.EmitMovRegReg(scratch, d382.Reg)
			ctx.EmitIntBinaryImm(scm.JITIntMul, 64, scratch, d381.Imm.Int())
			d383 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d383)
		} else {
			ctx.EnsureDesc(&d382)
			ctx.SyncDesc(&d381)
			r68 := ctx.AllocRegExcept(d382.Reg, d381.Reg)
			ctx.EmitMovRegReg(r68, d382.Reg)
			ctx.EmitIntBinary(scm.JITIntMul, 64, r68, &d381)
			d383 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r68}
			ctx.BindReg(r68, &d383)
		}
		if d383.Loc == scm.LocReg && d382.Loc == scm.LocReg && d383.Reg == d382.Reg {
			ctx.TransferReg(d382.Reg)
			d382.Loc = scm.LocNone
		}
		ctx.FreeDesc(&d382)
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d383)
		if d383.Loc == scm.LocImm {
			d384 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(d383.Imm.Int() / 64)}
		} else {
			r69 := ctx.AllocRegExcept(d383.Reg)
			ctx.EmitMovRegReg(r69, d383.Reg)
			ctx.EmitShrRegImm8(r69, 6)
			d384 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r69}
			ctx.BindReg(r69, &d384)
		}
		if d384.Loc == scm.LocReg && d383.Loc == scm.LocReg && d384.Reg == d383.Reg {
			ctx.TransferReg(d383.Reg)
			d383.Loc = scm.LocNone
		}
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d383)
		if d383.Loc == scm.LocImm {
			d385 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(d383.Imm.Int() % 64)}
		} else {
			r70 := ctx.AllocRegExcept(d383.Reg)
			ctx.EmitMovRegReg(r70, d383.Reg)
			ctx.EmitAndRegImm32(r70, 63)
			d385 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r70}
			ctx.BindReg(r70, &d385)
		}
		if d385.Loc == scm.LocReg && d383.Loc == scm.LocReg && d385.Reg == d383.Reg {
			ctx.TransferReg(d383.Reg)
			d383.Loc = scm.LocNone
		}
		ctx.FreeDesc(&d383)
		ctx.ReclaimUntrackedRegs()
		ctx.ReclaimUntrackedRegs()
		if thisptr.Loc == scm.LocImm {
			fieldAddr := uintptr(thisptr.Imm.Int()) + unsafe.Offsetof((*StorageSeq)(nil).recordId) + 24
			dataPtr := *(*uintptr)(unsafe.Pointer(fieldAddr))
			sliceLen := *(*int)(unsafe.Pointer(fieldAddr + 8))
			sliceCap := *(*int)(unsafe.Pointer(fieldAddr + 16))
			d386 = scm.JITValueDesc{Loc: scm.LocMem, Type: scm.TagSlice, MemPtr: dataPtr, KnownSliceLen: int32(sliceLen), KnownSliceCap: int32(sliceCap), SliceSizeKnown: true, GoArray: true, RelocatablePointer: true, Rooted: true}
		} else {
			r71 := ctx.AllocReg()
			r72 := ctx.AllocRegExcept(r71)
			r73 := ctx.AllocRegExcept(r71, r72)
			off := int32(unsafe.Offsetof((*StorageSeq)(nil).recordId) + 24)
			ctx.EmitMovRegMem(r71, thisptr.Reg, off)
			ctx.EmitMovRegMem(r72, thisptr.Reg, off+8)
			ctx.EmitMovRegMem(r73, thisptr.Reg, off+16)
			d386 = scm.JITValueDesc{Loc: scm.LocRegTriple, Type: scm.TagSlice, Reg: r71, Reg2: r72, Reg3: r73}
			ctx.BindReg(r71, &d386)
			ctx.BindReg(r72, &d386)
			ctx.BindReg(r73, &d386)
			ctx.BindReg(r71, &d386)
			ctx.BindReg(r72, &d386)
			ctx.BindReg(r73, &d386)
		}
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d384)
		ctx.ReclaimUntrackedRegs()
		d387 = ctx.EmitLoadScalarSliceElement(&d386, &d384, 8, scm.TagInt)
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d387)
		ctx.EnsureDesc(&d385)
		ctx.EnsureDescsTogether(&d387, &d385)
		if d387.Loc == scm.LocImm && d385.Loc == scm.LocImm {
			d388 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(int64(uint64(d387.Imm.Int()) << uint64(d385.Imm.Int())))}
		} else if d385.Loc == scm.LocImm {
			r74 := ctx.AllocRegExcept(d387.Reg)
			ctx.EmitMovRegReg(r74, d387.Reg)
			ctx.EmitShlRegImm8(r74, uint8(d385.Imm.Int()))
			d388 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r74}
			ctx.BindReg(r74, &d388)
		} else {
			shiftSrc := d387.Reg
			r75 := ctx.AllocRegExcept(d387.Reg, d385.Reg)
			ctx.EmitMovRegReg(r75, d387.Reg)
			shiftSrc = r75
			ctx.EmitShiftLeft(shiftSrc, d385.Reg, true)
			d388 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: shiftSrc}
			ctx.BindReg(shiftSrc, &d388)
		}
		if d388.Loc == scm.LocReg && d387.Loc == scm.LocReg && d388.Reg == d387.Reg {
			ctx.TransferReg(d387.Reg)
			d387.Loc = scm.LocNone
		}
		ctx.FreeDesc(&d387)
		ctx.ReclaimUntrackedRegs()
		ctx.ReclaimUntrackedRegs()
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d384)
		ctx.EnsureDesc(&d384)
		if d384.Loc == scm.LocImm {
			d389 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(d384.Imm.Int() + 1)}
		} else {
			scratch := ctx.AllocRegExcept(d384.Reg)
			ctx.EmitMovRegReg(scratch, d384.Reg)
			ctx.EmitIntBinaryImm(scm.JITIntAdd, 64, scratch, 1)
			d389 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d389)
		}
		if d389.Loc == scm.LocReg && d384.Loc == scm.LocReg && d389.Reg == d384.Reg {
			ctx.TransferReg(d384.Reg)
			d384.Loc = scm.LocNone
		}
		ctx.FreeDesc(&d384)
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d389)
		ctx.ReclaimUntrackedRegs()
		d390 = ctx.EmitLoadScalarSliceElement(&d386, &d389, 8, scm.TagInt)
		ctx.FreeDesc(&d389)
		ctx.ReclaimUntrackedRegs()
		d391 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(64)}
		ctx.EnsureDesc(&d385)
		ctx.EnsureDescsTogether(&d391, &d385)
		if d391.Loc == scm.LocImm && d385.Loc == scm.LocImm {
			d392 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(d391.Imm.Int() - d385.Imm.Int())}
		} else if d385.Loc == scm.LocImm && d385.Imm.Int() == 0 {
			ctx.EnsureDesc(&d391)
			r76 := ctx.AllocRegExcept(d391.Reg)
			ctx.EmitMovRegReg(r76, d391.Reg)
			d392 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r76}
			ctx.BindReg(r76, &d392)
		} else if d391.Loc == scm.LocImm {
			ctx.EnsureDesc(&d385)
			scratch := ctx.AllocRegExcept(d385.Reg)
			ctx.EmitMovRegImm64(scratch, uint64(d391.Imm.Int()))
			ctx.EmitIntBinary(scm.JITIntSub, 64, scratch, &d385)
			d392 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d392)
		} else if d385.Loc == scm.LocImm {
			ctx.EnsureDesc(&d391)
			scratch := ctx.AllocRegExcept(d391.Reg)
			ctx.EmitMovRegReg(scratch, d391.Reg)
			ctx.EmitIntBinaryImm(scm.JITIntSub, 64, scratch, d385.Imm.Int())
			d392 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d392)
		} else {
			ctx.EnsureDesc(&d391)
			ctx.SyncDesc(&d385)
			r77 := ctx.AllocRegExcept(d391.Reg, d385.Reg)
			ctx.EmitMovRegReg(r77, d391.Reg)
			ctx.EmitIntBinary(scm.JITIntSub, 64, r77, &d385)
			d392 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r77}
			ctx.BindReg(r77, &d392)
		}
		if d392.Loc == scm.LocReg && d391.Loc == scm.LocReg && d392.Reg == d391.Reg {
			ctx.TransferReg(d391.Reg)
			d391.Loc = scm.LocNone
		}
		ctx.FreeDesc(&d385)
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d390)
		ctx.EnsureDesc(&d392)
		ctx.EnsureDescsTogether(&d390, &d392)
		if d390.Loc == scm.LocImm && d392.Loc == scm.LocImm {
			d393 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(int64(uint64(d390.Imm.Int()) >> uint64(d392.Imm.Int())))}
		} else if d392.Loc == scm.LocImm {
			r78 := ctx.AllocRegExcept(d390.Reg)
			ctx.EmitMovRegReg(r78, d390.Reg)
			ctx.EmitShrRegImm8(r78, uint8(d392.Imm.Int()))
			d393 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r78}
			ctx.BindReg(r78, &d393)
		} else {
			shiftSrc := d390.Reg
			r79 := ctx.AllocRegExcept(d390.Reg, d392.Reg)
			ctx.EmitMovRegReg(r79, d390.Reg)
			shiftSrc = r79
			ctx.EmitShiftRight(shiftSrc, d392.Reg, false)
			d393 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: shiftSrc}
			ctx.BindReg(shiftSrc, &d393)
		}
		if d393.Loc == scm.LocReg && d390.Loc == scm.LocReg && d393.Reg == d390.Reg {
			ctx.TransferReg(d390.Reg)
			d390.Loc = scm.LocNone
		}
		ctx.FreeDesc(&d390)
		ctx.FreeDesc(&d392)
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d388)
		ctx.EnsureDesc(&d393)
		if d388.Loc == scm.LocImm && d393.Loc == scm.LocImm {
			d394 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(d388.Imm.Int() | d393.Imm.Int())}
		} else if d388.Loc == scm.LocImm && d388.Imm.Int() == 0 {
			d394 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: d393.Reg}
			ctx.BindReg(d393.Reg, &d394)
		} else if d393.Loc == scm.LocImm && d393.Imm.Int() == 0 {
			r80 := ctx.AllocRegExcept(d388.Reg)
			ctx.EmitMovRegReg(r80, d388.Reg)
			d394 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r80}
			ctx.BindReg(r80, &d394)
		} else if d388.Loc == scm.LocImm {
			scratch := ctx.AllocRegExcept(d393.Reg)
			ctx.EmitMovRegImm64(scratch, uint64(d388.Imm.Int()))
			ctx.EmitOrInt64(scratch, d393.Reg)
			d394 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d394)
		} else if d393.Loc == scm.LocImm {
			r81 := ctx.AllocRegExcept(d388.Reg)
			ctx.EmitMovRegReg(r81, d388.Reg)
			if d393.Imm.Int() >= -2147483648 && d393.Imm.Int() <= 2147483647 {
				ctx.EmitOrRegImm32(r81, int32(d393.Imm.Int()))
			} else {
				ctx.EmitMovRegImm64(ctx.ScratchReg, uint64(d393.Imm.Int()))
				ctx.EmitOrInt64(r81, ctx.ScratchReg)
			}
			d394 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r81}
			ctx.BindReg(r81, &d394)
		} else {
			r82 := ctx.AllocRegExcept(d388.Reg, d393.Reg)
			ctx.EmitMovRegReg(r82, d388.Reg)
			ctx.EmitOrInt64(r82, d393.Reg)
			d394 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r82}
			ctx.BindReg(r82, &d394)
		}
		if d394.Loc == scm.LocReg && d388.Loc == scm.LocReg && d394.Reg == d388.Reg {
			ctx.TransferReg(d388.Reg)
			d388.Loc = scm.LocNone
		}
		ctx.FreeDesc(&d388)
		ctx.FreeDesc(&d393)
		ctx.ReclaimUntrackedRegs()
		d395 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(64)}
		ctx.EnsureDesc(&d381)
		ctx.EnsureDescsTogether(&d395, &d381)
		if d395.Loc == scm.LocImm && d381.Loc == scm.LocImm {
			d396 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(d395.Imm.Int() - d381.Imm.Int())}
		} else if d381.Loc == scm.LocImm && d381.Imm.Int() == 0 {
			ctx.EnsureDesc(&d395)
			r83 := ctx.AllocRegExcept(d395.Reg)
			ctx.EmitMovRegReg(r83, d395.Reg)
			d396 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r83}
			ctx.BindReg(r83, &d396)
		} else if d395.Loc == scm.LocImm {
			ctx.EnsureDesc(&d381)
			scratch := ctx.AllocRegExcept(d381.Reg)
			ctx.EmitMovRegImm64(scratch, uint64(d395.Imm.Int()))
			ctx.EmitIntBinary(scm.JITIntSub, 64, scratch, &d381)
			d396 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d396)
		} else if d381.Loc == scm.LocImm {
			ctx.EnsureDesc(&d395)
			scratch := ctx.AllocRegExcept(d395.Reg)
			ctx.EmitMovRegReg(scratch, d395.Reg)
			ctx.EmitIntBinaryImm(scm.JITIntSub, 64, scratch, d381.Imm.Int())
			d396 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d396)
		} else {
			ctx.EnsureDesc(&d395)
			ctx.SyncDesc(&d381)
			r84 := ctx.AllocRegExcept(d395.Reg, d381.Reg)
			ctx.EmitMovRegReg(r84, d395.Reg)
			ctx.EmitIntBinary(scm.JITIntSub, 64, r84, &d381)
			d396 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r84}
			ctx.BindReg(r84, &d396)
		}
		if d396.Loc == scm.LocReg && d395.Loc == scm.LocReg && d396.Reg == d395.Reg {
			ctx.TransferReg(d395.Reg)
			d395.Loc = scm.LocNone
		}
		ctx.FreeDesc(&d381)
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d394)
		ctx.EnsureDesc(&d396)
		ctx.EnsureDescsTogether(&d394, &d396)
		if d394.Loc == scm.LocImm && d396.Loc == scm.LocImm {
			d397 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(int64(uint64(d394.Imm.Int()) >> uint64(d396.Imm.Int())))}
		} else if d396.Loc == scm.LocImm {
			r85 := ctx.AllocRegExcept(d394.Reg)
			ctx.EmitMovRegReg(r85, d394.Reg)
			ctx.EmitShrRegImm8(r85, uint8(d396.Imm.Int()))
			d397 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r85}
			ctx.BindReg(r85, &d397)
		} else {
			shiftSrc := d394.Reg
			r86 := ctx.AllocRegExcept(d394.Reg, d396.Reg)
			ctx.EmitMovRegReg(r86, d394.Reg)
			shiftSrc = r86
			ctx.EmitShiftRight(shiftSrc, d396.Reg, false)
			d397 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: shiftSrc}
			ctx.BindReg(shiftSrc, &d397)
		}
		if d397.Loc == scm.LocReg && d394.Loc == scm.LocReg && d397.Reg == d394.Reg {
			ctx.TransferReg(d394.Reg)
			d394.Loc = scm.LocNone
		}
		ctx.FreeDesc(&d394)
		ctx.FreeDesc(&d396)
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d397)
		ctx.EnsureDesc(&d397)
		ctx.EnsureDesc(&d397)
		if d397.Loc == scm.LocImm {
			d398 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(int64(int64(uint64(d397.Imm.Int()))))}
		} else {
			r87 := ctx.AllocReg()
			ctx.EmitMovRegReg(r87, d397.Reg)
			d398 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r87}
			ctx.BindReg(r87, &d398)
		}
		ctx.FreeDesc(&d397)
		if thisptr.Loc == scm.LocImm {
			fieldAddr := uintptr(thisptr.Imm.Int()) + unsafe.Offsetof((*StorageSeq)(nil).recordId) + 56
			val := *(*int64)(unsafe.Pointer(fieldAddr))
			d399 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(val)}
		} else {
			off := int32(unsafe.Offsetof((*StorageSeq)(nil).recordId) + 56)
			r88 := ctx.AllocReg()
			ctx.EmitMovRegMem(r88, thisptr.Reg, off)
			d399 = scm.JITValueDesc{Loc: scm.LocReg, Reg: r88}
			ctx.BindReg(r88, &d399)
		}
		ctx.EnsureDesc(&d398)
		ctx.EnsureDesc(&d399)
		ctx.EnsureDescsTogether(&d398, &d399)
		if d398.Loc == scm.LocImm && d399.Loc == scm.LocImm {
			d400 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(d398.Imm.Int() + d399.Imm.Int())}
		} else if d399.Loc == scm.LocImm && d399.Imm.Int() == 0 {
			ctx.EnsureDesc(&d398)
			r89 := ctx.AllocRegExcept(d398.Reg)
			ctx.EmitMovRegReg(r89, d398.Reg)
			d400 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r89}
			ctx.BindReg(r89, &d400)
		} else if d398.Loc == scm.LocImm && d398.Imm.Int() == 0 {
			ctx.EnsureDesc(&d399)
			d400 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: d399.Reg}
			ctx.BindReg(d399.Reg, &d400)
		} else if d398.Loc == scm.LocImm {
			ctx.EnsureDesc(&d399)
			scratch := ctx.AllocRegExcept(d399.Reg)
			ctx.EmitMovRegReg(scratch, d399.Reg)
			ctx.EmitIntBinaryImm(scm.JITIntAdd, 64, scratch, d398.Imm.Int())
			d400 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d400)
		} else if d399.Loc == scm.LocImm {
			ctx.EnsureDesc(&d398)
			scratch := ctx.AllocRegExcept(d398.Reg)
			ctx.EmitMovRegReg(scratch, d398.Reg)
			ctx.EmitIntBinaryImm(scm.JITIntAdd, 64, scratch, d399.Imm.Int())
			d400 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d400)
		} else {
			ctx.EnsureDesc(&d398)
			ctx.SyncDesc(&d399)
			r90 := ctx.AllocRegExcept(d398.Reg, d399.Reg)
			ctx.EmitMovRegReg(r90, d398.Reg)
			ctx.EmitIntBinary(scm.JITIntAdd, 64, r90, &d399)
			d400 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r90}
			ctx.BindReg(r90, &d400)
		}
		if d400.Loc == scm.LocReg && d398.Loc == scm.LocReg && d400.Reg == d398.Reg {
			ctx.TransferReg(d398.Reg)
			d398.Loc = scm.LocNone
		}
		ctx.FreeDesc(&d398)
		ctx.FreeDesc(&d399)
		ctx.EnsureDesc(&d400)
		ctx.EnsureDesc(&d400)
		if d400.Loc == scm.LocImm {
			d401 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(int64(uint32(int64(d400.Imm.Int()))))}
		} else {
			r91 := ctx.AllocReg()
			ctx.EmitMovRegReg(r91, d400.Reg)
			ctx.EmitShlRegImm8(r91, 32)
			ctx.EmitShrRegImm8(r91, 32)
			d401 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r91}
			ctx.BindReg(r91, &d401)
		}
		ctx.FreeDesc(&d400)
		ctx.EnsureDesc(&idxInt)
		ctx.EnsureDesc(&d401)
		ctx.EnsureDescsTogether(&idxInt, &d401)
		if idxInt.Loc == scm.LocImm && d401.Loc == scm.LocImm {
			d402 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagBool, Imm: scm.NewBool(uint64(idxInt.Imm.Int()) < uint64(d401.Imm.Int()))}
		} else if d401.Loc == scm.LocImm {
			r92 := ctx.AllocRegExcept(idxInt.Reg)
			if d401.Imm.Int() >= -2147483648 && d401.Imm.Int() <= 2147483647 {
				ctx.EmitCmpRegImm32(idxInt.Reg, int32(d401.Imm.Int()))
			} else {
				ctx.EmitMovRegImm64(ctx.ScratchReg, uint64(d401.Imm.Int()))
				ctx.EmitCmpInt64(idxInt.Reg, ctx.ScratchReg)
			}
			d402 = scm.JITValueDesc{Loc: scm.LocFlags, Type: scm.TagBool, Reg: r92, Condition: scm.CondUnsignedBelow}
			ctx.BindReg(r92, &d402)
		} else if idxInt.Loc == scm.LocImm {
			r93 := ctx.AllocReg()
			ctx.EmitMovRegImm64(ctx.ScratchReg, uint64(idxInt.Imm.Int()))
			ctx.EmitCmpInt64(ctx.ScratchReg, d401.Reg)
			d402 = scm.JITValueDesc{Loc: scm.LocFlags, Type: scm.TagBool, Reg: r93, Condition: scm.CondUnsignedBelow}
			ctx.BindReg(r93, &d402)
		} else {
			r94 := ctx.AllocRegExcept(idxInt.Reg)
			ctx.EmitCmpInt64(idxInt.Reg, d401.Reg)
			d402 = scm.JITValueDesc{Loc: scm.LocFlags, Type: scm.TagBool, Reg: r94, Condition: scm.CondUnsignedBelow}
			ctx.BindReg(r94, &d402)
		}
		ctx.FreeDesc(&d401)
		d403 = d402
		ctx.SyncDesc(&d403)
		if d403.Loc != scm.LocImm && d403.Loc != scm.LocFlags {
			panic("jit: fused If condition is neither scm.LocImm nor scm.LocFlags")
		}
		if d403.Loc == scm.LocImm {
			if d403.Imm.Bool() {
				return bbs[9].Render()
			}
			return bbs[11].Render()
		}
		ctx.EmitJump(d403.Condition, lbl10)
		if bbs[11].Rendered {
			ctx.EmitJmp(lbl12)
		}
		ctx.FreeDesc(&d402)
		ctx.FlushRegisterMoves()
		if !bbs[11].Rendered {
			snap404 := d5
			snap405 := d6
			snap406 := d7
			snap407 := d8
			snap408 := d9
			snap409 := d10
			snap410 := d11
			snap411 := d12
			snap412 := d13
			snap413 := d14
			snap414 := d15
			snap415 := d16
			snap416 := d17
			snap417 := d46
			snap418 := d47
			snap419 := d48
			snap420 := d49
			snap421 := d50
			snap422 := d51
			snap423 := d52
			snap424 := d53
			snap425 := d54
			snap426 := d55
			snap427 := d56
			snap428 := d57
			snap429 := d58
			snap430 := d59
			snap431 := d60
			snap432 := d61
			snap433 := d62
			snap434 := d63
			snap435 := d64
			snap436 := d65
			snap437 := d66
			snap438 := d67
			snap439 := d68
			snap440 := d69
			snap441 := d70
			snap442 := d71
			snap443 := d72
			snap444 := d114
			snap445 := d115
			snap446 := d116
			snap447 := d117
			snap448 := d118
			snap449 := d119
			snap450 := d120
			snap451 := d121
			snap452 := d122
			snap453 := d123
			snap454 := d124
			snap455 := d125
			snap456 := d126
			snap457 := d127
			snap458 := d128
			snap459 := d129
			snap460 := d130
			snap461 := d131
			snap462 := d132
			snap463 := d133
			snap464 := d134
			snap465 := d135
			snap466 := d136
			snap467 := d137
			snap468 := d138
			snap469 := d205
			snap470 := d206
			snap471 := d207
			snap472 := d208
			snap473 := d209
			snap474 := d210
			snap475 := d211
			snap476 := d212
			snap477 := d213
			snap478 := d214
			snap479 := d215
			snap480 := d293
			snap481 := d294
			snap482 := d374
			snap483 := d375
			snap484 := d376
			snap485 := d377
			snap486 := d378
			snap487 := d379
			snap488 := d380
			snap489 := d381
			snap490 := d382
			snap491 := d383
			snap492 := d384
			snap493 := d385
			snap494 := d386
			snap495 := d387
			snap496 := d388
			snap497 := d389
			snap498 := d390
			snap499 := d391
			snap500 := d392
			snap501 := d393
			snap502 := d394
			snap503 := d395
			snap504 := d396
			snap505 := d397
			snap506 := d398
			snap507 := d399
			snap508 := d400
			snap509 := d401
			snap510 := d402
			snap511 := d403
			alloc512 := ctx.SnapshotAllocState()
			bbs[11].Render()
			ctx.RestoreAllocState(alloc512)
			d5 = snap404
			d6 = snap405
			d7 = snap406
			d8 = snap407
			d9 = snap408
			d10 = snap409
			d11 = snap410
			d12 = snap411
			d13 = snap412
			d14 = snap413
			d15 = snap414
			d16 = snap415
			d17 = snap416
			d46 = snap417
			d47 = snap418
			d48 = snap419
			d49 = snap420
			d50 = snap421
			d51 = snap422
			d52 = snap423
			d53 = snap424
			d54 = snap425
			d55 = snap426
			d56 = snap427
			d57 = snap428
			d58 = snap429
			d59 = snap430
			d60 = snap431
			d61 = snap432
			d62 = snap433
			d63 = snap434
			d64 = snap435
			d65 = snap436
			d66 = snap437
			d67 = snap438
			d68 = snap439
			d69 = snap440
			d70 = snap441
			d71 = snap442
			d72 = snap443
			d114 = snap444
			d115 = snap445
			d116 = snap446
			d117 = snap447
			d118 = snap448
			d119 = snap449
			d120 = snap450
			d121 = snap451
			d122 = snap452
			d123 = snap453
			d124 = snap454
			d125 = snap455
			d126 = snap456
			d127 = snap457
			d128 = snap458
			d129 = snap459
			d130 = snap460
			d131 = snap461
			d132 = snap462
			d133 = snap463
			d134 = snap464
			d135 = snap465
			d136 = snap466
			d137 = snap467
			d138 = snap468
			d205 = snap469
			d206 = snap470
			d207 = snap471
			d208 = snap472
			d209 = snap473
			d210 = snap474
			d211 = snap475
			d212 = snap476
			d213 = snap477
			d214 = snap478
			d215 = snap479
			d293 = snap480
			d294 = snap481
			d374 = snap482
			d375 = snap483
			d376 = snap484
			d377 = snap485
			d378 = snap486
			d379 = snap487
			d380 = snap488
			d381 = snap489
			d382 = snap490
			d383 = snap491
			d384 = snap492
			d385 = snap493
			d386 = snap494
			d387 = snap495
			d388 = snap496
			d389 = snap497
			d390 = snap498
			d391 = snap499
			d392 = snap500
			d393 = snap501
			d394 = snap502
			d395 = snap503
			d396 = snap504
			d397 = snap505
			d398 = snap506
			d399 = snap507
			d400 = snap508
			d401 = snap509
			d402 = snap510
			d403 = snap511
		}
		if !bbs[9].Rendered {
			return bbs[9].Render()
		}
		return result
		return result
	}
	bbs[9].Render = func() scm.JITValueDesc {
		if bbs[9].Rendered {
			ctx.EmitJmp(lbl10)
			return result
		}
		bbs[9].Rendered = true
		ctx.FlushRegisterMoves()
		bbpos_0_9 = int32(uintptr(ctx.Ptr) - uintptr(ctx.Start))
		ctx.MarkLabel(lbl10)
		ctx.ResolveFixups()
		d5 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(0)}
		if phiHomeOK2 {
			d6 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r0, ID: 0}
		} else {
			d6 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(16)}
		}
		if phiHomeOK3 {
			d7 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r1, ID: 0}
		} else {
			d7 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(32)}
		}
		if phiHomeOK4 {
			d8 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r2, ID: 0}
		} else {
			d8 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(48)}
		}
		d9 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(64)}
		d10 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(80)}
		d11 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(96)}
		d12 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(112)}
		d13 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(128)}
		d14 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(144)}
		idxInt = storageIdxIntHome
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d11)
		ctx.EnsureDesc(&d11)
		if d11.Loc == scm.LocImm {
			d513 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(d11.Imm.Int() - 1)}
		} else {
			scratch := ctx.AllocRegExcept(d11.Reg)
			ctx.EmitMovRegReg(scratch, d11.Reg)
			ctx.EmitIntBinaryImm(scm.JITIntSub, 32, scratch, 1)
			d513 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d513)
		}
		if d513.Loc == scm.LocReg && d11.Loc == scm.LocReg && d513.Reg == d11.Reg {
			ctx.TransferReg(d11.Reg)
			d11.Loc = scm.LocNone
		}
		ctx.EnsureDesc(&d513)
		ctx.EmitStoreToStack(d513, int32(bbs[10].PhiBase)+int32(16))
		ctx.StabilizeDescForControlFlow(&d513)
		ctx.SyncDesc(&d10)
		if d10.Loc == scm.LocReg || d10.Loc == scm.LocFPReg {
			ctx.ProtectReg(d10.Reg)
		} else if d10.Loc == scm.LocRegPair {
			ctx.ProtectReg(d10.Reg)
			ctx.ProtectReg(d10.Reg2)
		}
		d514 = d10
		if d514.Loc == scm.LocNone {
			panic("jit: phi source has no location")
		}
		ctx.EnsureDesc(&d514)
		d515 = d514
		if d515.Loc == scm.LocImm {
			d515 = scm.JITValueDesc{Loc: scm.LocImm, Type: d515.Type, Imm: scm.NewInt(int64(uint64(d515.Imm.Int()) & 0xffffffff))}
		} else {
			ctx.EmitShlRegImm8(d515.Reg, 32)
			ctx.EmitShrRegImm8(d515.Reg, 32)
		}
		ctx.EmitStoreToStack(d515, int32(bbs[10].PhiBase)+int32(0))
		if d10.Loc == scm.LocReg || d10.Loc == scm.LocFPReg {
			ctx.UnprotectReg(d10.Reg)
		} else if d10.Loc == scm.LocRegPair {
			ctx.UnprotectReg(d10.Reg)
			ctx.UnprotectReg(d10.Reg2)
		}
		return bbs[10].Render()
		return result
	}
	bbs[10].Render = func() scm.JITValueDesc {
		if bbs[10].Rendered {
			ctx.EmitJmp(lbl11)
			return result
		}
		bbs[10].Rendered = true
		ctx.FlushRegisterMoves()
		bbpos_0_10 = int32(uintptr(ctx.Ptr) - uintptr(ctx.Start))
		ctx.MarkLabel(lbl11)
		ctx.ResolveFixups()
		d5 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(0)}
		if phiHomeOK2 {
			d6 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r0, ID: 0}
		} else {
			d6 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(16)}
		}
		if phiHomeOK3 {
			d7 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r1, ID: 0}
		} else {
			d7 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(32)}
		}
		if phiHomeOK4 {
			d8 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r2, ID: 0}
		} else {
			d8 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(48)}
		}
		d9 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(64)}
		d10 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(80)}
		d11 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(96)}
		d12 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(112)}
		d13 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(128)}
		d14 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(144)}
		idxInt = storageIdxIntHome
		ctx.ReclaimUntrackedRegs()
		ctx.StabilizeDescForControlFlow(&d13)
		ctx.StabilizeDescForControlFlow(&d14)
		ctx.EnsureDesc(&d13)
		ctx.EnsureDesc(&d14)
		ctx.EnsureDescsTogether(&d13, &d14)
		if d13.Loc == scm.LocImm && d14.Loc == scm.LocImm {
			d516 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagBool, Imm: scm.NewBool(uint64(d13.Imm.Int()) == uint64(d14.Imm.Int()))}
		} else if d14.Loc == scm.LocImm {
			r95 := ctx.AllocRegExcept(d13.Reg)
			if d14.Imm.Int() >= -2147483648 && d14.Imm.Int() <= 2147483647 {
				ctx.EmitCmpRegImm32(d13.Reg, int32(d14.Imm.Int()))
			} else {
				ctx.EmitMovRegImm64(ctx.ScratchReg, uint64(d14.Imm.Int()))
				ctx.EmitCmpInt64(d13.Reg, ctx.ScratchReg)
			}
			d516 = scm.JITValueDesc{Loc: scm.LocFlags, Type: scm.TagBool, Reg: r95, Condition: scm.CondEqual}
			ctx.BindReg(r95, &d516)
		} else if d13.Loc == scm.LocImm {
			r96 := ctx.AllocReg()
			ctx.EmitMovRegImm64(ctx.ScratchReg, uint64(d13.Imm.Int()))
			ctx.EmitCmpInt64(ctx.ScratchReg, d14.Reg)
			d516 = scm.JITValueDesc{Loc: scm.LocFlags, Type: scm.TagBool, Reg: r96, Condition: scm.CondEqual}
			ctx.BindReg(r96, &d516)
		} else {
			r97 := ctx.AllocRegExcept(d13.Reg)
			ctx.EmitCmpInt64(d13.Reg, d14.Reg)
			d516 = scm.JITValueDesc{Loc: scm.LocFlags, Type: scm.TagBool, Reg: r97, Condition: scm.CondEqual}
			ctx.BindReg(r97, &d516)
		}
		d517 = d516
		ctx.SyncDesc(&d517)
		if d517.Loc != scm.LocImm && d517.Loc != scm.LocFlags {
			panic("jit: fused If condition is neither scm.LocImm nor scm.LocFlags")
		}
		if d517.Loc == scm.LocImm {
			if d517.Imm.Bool() {
				ctx.SyncDesc(&d13)
				if d13.Loc == scm.LocReg || d13.Loc == scm.LocFPReg {
					ctx.ProtectReg(d13.Reg)
				} else if d13.Loc == scm.LocRegPair {
					ctx.ProtectReg(d13.Reg)
					ctx.ProtectReg(d13.Reg2)
				}
				d518 = d13
				if d518.Loc == scm.LocNone {
					panic("jit: phi source has no location")
				}
				ctx.EnsureDesc(&d518)
				d519 = d518
				if d519.Loc == scm.LocImm {
					d519 = scm.JITValueDesc{Loc: scm.LocImm, Type: d519.Type, Imm: scm.NewInt(int64(uint64(d519.Imm.Int()) & 0xffffffff))}
				} else {
					ctx.EmitShlRegImm8(d519.Reg, 32)
					ctx.EmitShrRegImm8(d519.Reg, 32)
				}
				ctx.EmitStoreToStack(d519, int32(bbs[4].PhiBase)+int32(0))
				if d13.Loc == scm.LocReg || d13.Loc == scm.LocFPReg {
					ctx.UnprotectReg(d13.Reg)
				} else if d13.Loc == scm.LocRegPair {
					ctx.UnprotectReg(d13.Reg)
					ctx.UnprotectReg(d13.Reg2)
				}
				return bbs[4].Render()
			}
			return bbs[12].Render()
		}
		lbl22 := ctx.ReserveLabel()
		ctx.EmitJump(d517.Condition, lbl22)
		ctx.EmitJmp(lbl13)
		ctx.FreeDesc(&d516)
		snap520 := d5
		snap521 := d6
		snap522 := d7
		snap523 := d8
		snap524 := d9
		snap525 := d10
		snap526 := d11
		snap527 := d12
		snap528 := d13
		snap529 := d14
		snap530 := d15
		snap531 := d16
		snap532 := d17
		snap533 := d46
		snap534 := d47
		snap535 := d48
		snap536 := d49
		snap537 := d50
		snap538 := d51
		snap539 := d52
		snap540 := d53
		snap541 := d54
		snap542 := d55
		snap543 := d56
		snap544 := d57
		snap545 := d58
		snap546 := d59
		snap547 := d60
		snap548 := d61
		snap549 := d62
		snap550 := d63
		snap551 := d64
		snap552 := d65
		snap553 := d66
		snap554 := d67
		snap555 := d68
		snap556 := d69
		snap557 := d70
		snap558 := d71
		snap559 := d72
		snap560 := d114
		snap561 := d115
		snap562 := d116
		snap563 := d117
		snap564 := d118
		snap565 := d119
		snap566 := d120
		snap567 := d121
		snap568 := d122
		snap569 := d123
		snap570 := d124
		snap571 := d125
		snap572 := d126
		snap573 := d127
		snap574 := d128
		snap575 := d129
		snap576 := d130
		snap577 := d131
		snap578 := d132
		snap579 := d133
		snap580 := d134
		snap581 := d135
		snap582 := d136
		snap583 := d137
		snap584 := d138
		snap585 := d205
		snap586 := d206
		snap587 := d207
		snap588 := d208
		snap589 := d209
		snap590 := d210
		snap591 := d211
		snap592 := d212
		snap593 := d213
		snap594 := d214
		snap595 := d215
		snap596 := d293
		snap597 := d294
		snap598 := d374
		snap599 := d375
		snap600 := d376
		snap601 := d377
		snap602 := d378
		snap603 := d379
		snap604 := d380
		snap605 := d381
		snap606 := d382
		snap607 := d383
		snap608 := d384
		snap609 := d385
		snap610 := d386
		snap611 := d387
		snap612 := d388
		snap613 := d389
		snap614 := d390
		snap615 := d391
		snap616 := d392
		snap617 := d393
		snap618 := d394
		snap619 := d395
		snap620 := d396
		snap621 := d397
		snap622 := d398
		snap623 := d399
		snap624 := d400
		snap625 := d401
		snap626 := d402
		snap627 := d403
		snap628 := d513
		snap629 := d514
		snap630 := d515
		snap631 := d516
		snap632 := d517
		snap633 := d518
		snap634 := d519
		alloc635 := ctx.SnapshotAllocState()
		ctx.MarkLabel(lbl22)
		ctx.SyncDesc(&d13)
		if d13.Loc == scm.LocReg || d13.Loc == scm.LocFPReg {
			ctx.ProtectReg(d13.Reg)
		} else if d13.Loc == scm.LocRegPair {
			ctx.ProtectReg(d13.Reg)
			ctx.ProtectReg(d13.Reg2)
		}
		d636 = d13
		if d636.Loc == scm.LocNone {
			panic("jit: phi source has no location")
		}
		ctx.EnsureDesc(&d636)
		d637 = d636
		if d637.Loc == scm.LocImm {
			d637 = scm.JITValueDesc{Loc: scm.LocImm, Type: d637.Type, Imm: scm.NewInt(int64(uint64(d637.Imm.Int()) & 0xffffffff))}
		} else {
			ctx.EmitShlRegImm8(d637.Reg, 32)
			ctx.EmitShrRegImm8(d637.Reg, 32)
		}
		ctx.EmitStoreToStack(d637, int32(bbs[4].PhiBase)+int32(0))
		if d13.Loc == scm.LocReg || d13.Loc == scm.LocFPReg {
			ctx.UnprotectReg(d13.Reg)
		} else if d13.Loc == scm.LocRegPair {
			ctx.UnprotectReg(d13.Reg)
			ctx.UnprotectReg(d13.Reg2)
		}
		ctx.EmitJmp(lbl5)
		ctx.RestoreAllocState(alloc635)
		d5 = snap520
		d6 = snap521
		d7 = snap522
		d8 = snap523
		d9 = snap524
		d10 = snap525
		d11 = snap526
		d12 = snap527
		d13 = snap528
		d14 = snap529
		d15 = snap530
		d16 = snap531
		d17 = snap532
		d46 = snap533
		d47 = snap534
		d48 = snap535
		d49 = snap536
		d50 = snap537
		d51 = snap538
		d52 = snap539
		d53 = snap540
		d54 = snap541
		d55 = snap542
		d56 = snap543
		d57 = snap544
		d58 = snap545
		d59 = snap546
		d60 = snap547
		d61 = snap548
		d62 = snap549
		d63 = snap550
		d64 = snap551
		d65 = snap552
		d66 = snap553
		d67 = snap554
		d68 = snap555
		d69 = snap556
		d70 = snap557
		d71 = snap558
		d72 = snap559
		d114 = snap560
		d115 = snap561
		d116 = snap562
		d117 = snap563
		d118 = snap564
		d119 = snap565
		d120 = snap566
		d121 = snap567
		d122 = snap568
		d123 = snap569
		d124 = snap570
		d125 = snap571
		d126 = snap572
		d127 = snap573
		d128 = snap574
		d129 = snap575
		d130 = snap576
		d131 = snap577
		d132 = snap578
		d133 = snap579
		d134 = snap580
		d135 = snap581
		d136 = snap582
		d137 = snap583
		d138 = snap584
		d205 = snap585
		d206 = snap586
		d207 = snap587
		d208 = snap588
		d209 = snap589
		d210 = snap590
		d211 = snap591
		d212 = snap592
		d213 = snap593
		d214 = snap594
		d215 = snap595
		d293 = snap596
		d294 = snap597
		d374 = snap598
		d375 = snap599
		d376 = snap600
		d377 = snap601
		d378 = snap602
		d379 = snap603
		d380 = snap604
		d381 = snap605
		d382 = snap606
		d383 = snap607
		d384 = snap608
		d385 = snap609
		d386 = snap610
		d387 = snap611
		d388 = snap612
		d389 = snap613
		d390 = snap614
		d391 = snap615
		d392 = snap616
		d393 = snap617
		d394 = snap618
		d395 = snap619
		d396 = snap620
		d397 = snap621
		d398 = snap622
		d399 = snap623
		d400 = snap624
		d401 = snap625
		d402 = snap626
		d403 = snap627
		d513 = snap628
		d514 = snap629
		d515 = snap630
		d516 = snap631
		d517 = snap632
		d518 = snap633
		d519 = snap634
		if !bbs[4].Rendered {
			snap638 := d5
			snap639 := d6
			snap640 := d7
			snap641 := d8
			snap642 := d9
			snap643 := d10
			snap644 := d11
			snap645 := d12
			snap646 := d13
			snap647 := d14
			snap648 := d15
			snap649 := d16
			snap650 := d17
			snap651 := d46
			snap652 := d47
			snap653 := d48
			snap654 := d49
			snap655 := d50
			snap656 := d51
			snap657 := d52
			snap658 := d53
			snap659 := d54
			snap660 := d55
			snap661 := d56
			snap662 := d57
			snap663 := d58
			snap664 := d59
			snap665 := d60
			snap666 := d61
			snap667 := d62
			snap668 := d63
			snap669 := d64
			snap670 := d65
			snap671 := d66
			snap672 := d67
			snap673 := d68
			snap674 := d69
			snap675 := d70
			snap676 := d71
			snap677 := d72
			snap678 := d114
			snap679 := d115
			snap680 := d116
			snap681 := d117
			snap682 := d118
			snap683 := d119
			snap684 := d120
			snap685 := d121
			snap686 := d122
			snap687 := d123
			snap688 := d124
			snap689 := d125
			snap690 := d126
			snap691 := d127
			snap692 := d128
			snap693 := d129
			snap694 := d130
			snap695 := d131
			snap696 := d132
			snap697 := d133
			snap698 := d134
			snap699 := d135
			snap700 := d136
			snap701 := d137
			snap702 := d138
			snap703 := d205
			snap704 := d206
			snap705 := d207
			snap706 := d208
			snap707 := d209
			snap708 := d210
			snap709 := d211
			snap710 := d212
			snap711 := d213
			snap712 := d214
			snap713 := d215
			snap714 := d293
			snap715 := d294
			snap716 := d374
			snap717 := d375
			snap718 := d376
			snap719 := d377
			snap720 := d378
			snap721 := d379
			snap722 := d380
			snap723 := d381
			snap724 := d382
			snap725 := d383
			snap726 := d384
			snap727 := d385
			snap728 := d386
			snap729 := d387
			snap730 := d388
			snap731 := d389
			snap732 := d390
			snap733 := d391
			snap734 := d392
			snap735 := d393
			snap736 := d394
			snap737 := d395
			snap738 := d396
			snap739 := d397
			snap740 := d398
			snap741 := d399
			snap742 := d400
			snap743 := d401
			snap744 := d402
			snap745 := d403
			snap746 := d513
			snap747 := d514
			snap748 := d515
			snap749 := d516
			snap750 := d517
			snap751 := d518
			snap752 := d519
			snap753 := d636
			snap754 := d637
			alloc755 := ctx.SnapshotAllocState()
			bbs[4].Render()
			ctx.RestoreAllocState(alloc755)
			d5 = snap638
			d6 = snap639
			d7 = snap640
			d8 = snap641
			d9 = snap642
			d10 = snap643
			d11 = snap644
			d12 = snap645
			d13 = snap646
			d14 = snap647
			d15 = snap648
			d16 = snap649
			d17 = snap650
			d46 = snap651
			d47 = snap652
			d48 = snap653
			d49 = snap654
			d50 = snap655
			d51 = snap656
			d52 = snap657
			d53 = snap658
			d54 = snap659
			d55 = snap660
			d56 = snap661
			d57 = snap662
			d58 = snap663
			d59 = snap664
			d60 = snap665
			d61 = snap666
			d62 = snap667
			d63 = snap668
			d64 = snap669
			d65 = snap670
			d66 = snap671
			d67 = snap672
			d68 = snap673
			d69 = snap674
			d70 = snap675
			d71 = snap676
			d72 = snap677
			d114 = snap678
			d115 = snap679
			d116 = snap680
			d117 = snap681
			d118 = snap682
			d119 = snap683
			d120 = snap684
			d121 = snap685
			d122 = snap686
			d123 = snap687
			d124 = snap688
			d125 = snap689
			d126 = snap690
			d127 = snap691
			d128 = snap692
			d129 = snap693
			d130 = snap694
			d131 = snap695
			d132 = snap696
			d133 = snap697
			d134 = snap698
			d135 = snap699
			d136 = snap700
			d137 = snap701
			d138 = snap702
			d205 = snap703
			d206 = snap704
			d207 = snap705
			d208 = snap706
			d209 = snap707
			d210 = snap708
			d211 = snap709
			d212 = snap710
			d213 = snap711
			d214 = snap712
			d215 = snap713
			d293 = snap714
			d294 = snap715
			d374 = snap716
			d375 = snap717
			d376 = snap718
			d377 = snap719
			d378 = snap720
			d379 = snap721
			d380 = snap722
			d381 = snap723
			d382 = snap724
			d383 = snap725
			d384 = snap726
			d385 = snap727
			d386 = snap728
			d387 = snap729
			d388 = snap730
			d389 = snap731
			d390 = snap732
			d391 = snap733
			d392 = snap734
			d393 = snap735
			d394 = snap736
			d395 = snap737
			d396 = snap738
			d397 = snap739
			d398 = snap740
			d399 = snap741
			d400 = snap742
			d401 = snap743
			d402 = snap744
			d403 = snap745
			d513 = snap746
			d514 = snap747
			d515 = snap748
			d516 = snap749
			d517 = snap750
			d518 = snap751
			d519 = snap752
			d636 = snap753
			d637 = snap754
		}
		if !bbs[12].Rendered {
			return bbs[12].Render()
		}
		return result
		return result
	}
	bbs[11].Render = func() scm.JITValueDesc {
		if bbs[11].Rendered {
			ctx.EmitJmp(lbl12)
			return result
		}
		bbs[11].Rendered = true
		ctx.FlushRegisterMoves()
		bbpos_0_11 = int32(uintptr(ctx.Ptr) - uintptr(ctx.Start))
		ctx.MarkLabel(lbl12)
		ctx.ResolveFixups()
		d5 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(0)}
		if phiHomeOK2 {
			d6 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r0, ID: 0}
		} else {
			d6 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(16)}
		}
		if phiHomeOK3 {
			d7 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r1, ID: 0}
		} else {
			d7 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(32)}
		}
		if phiHomeOK4 {
			d8 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r2, ID: 0}
		} else {
			d8 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(48)}
		}
		d9 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(64)}
		d10 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(80)}
		d11 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(96)}
		d12 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(112)}
		d13 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(128)}
		d14 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(144)}
		idxInt = storageIdxIntHome
		ctx.ReclaimUntrackedRegs()
		ctx.SyncDesc(&d11)
		if d11.Loc == scm.LocReg || d11.Loc == scm.LocFPReg {
			ctx.ProtectReg(d11.Reg)
		} else if d11.Loc == scm.LocRegPair {
			ctx.ProtectReg(d11.Reg)
			ctx.ProtectReg(d11.Reg2)
		}
		ctx.SyncDesc(&d12)
		if d12.Loc == scm.LocReg || d12.Loc == scm.LocFPReg {
			ctx.ProtectReg(d12.Reg)
		} else if d12.Loc == scm.LocRegPair {
			ctx.ProtectReg(d12.Reg)
			ctx.ProtectReg(d12.Reg2)
		}
		d756 = d11
		if d756.Loc == scm.LocNone {
			panic("jit: phi source has no location")
		}
		ctx.EnsureDesc(&d756)
		d757 = d756
		if d757.Loc == scm.LocImm {
			d757 = scm.JITValueDesc{Loc: scm.LocImm, Type: d757.Type, Imm: scm.NewInt(int64(uint64(d757.Imm.Int()) & 0xffffffff))}
		} else {
			ctx.EmitShlRegImm8(d757.Reg, 32)
			ctx.EmitShrRegImm8(d757.Reg, 32)
		}
		ctx.EmitStoreToStack(d757, int32(bbs[10].PhiBase)+int32(0))
		d758 = d12
		if d758.Loc == scm.LocNone {
			panic("jit: phi source has no location")
		}
		ctx.EnsureDesc(&d758)
		d759 = d758
		if d759.Loc == scm.LocImm {
			d759 = scm.JITValueDesc{Loc: scm.LocImm, Type: d759.Type, Imm: scm.NewInt(int64(uint64(d759.Imm.Int()) & 0xffffffff))}
		} else {
			ctx.EmitShlRegImm8(d759.Reg, 32)
			ctx.EmitShrRegImm8(d759.Reg, 32)
		}
		ctx.EmitStoreToStack(d759, int32(bbs[10].PhiBase)+int32(16))
		if d11.Loc == scm.LocReg || d11.Loc == scm.LocFPReg {
			ctx.UnprotectReg(d11.Reg)
		} else if d11.Loc == scm.LocRegPair {
			ctx.UnprotectReg(d11.Reg)
			ctx.UnprotectReg(d11.Reg2)
		}
		if d12.Loc == scm.LocReg || d12.Loc == scm.LocFPReg {
			ctx.UnprotectReg(d12.Reg)
		} else if d12.Loc == scm.LocRegPair {
			ctx.UnprotectReg(d12.Reg)
			ctx.UnprotectReg(d12.Reg2)
		}
		return bbs[10].Render()
		return result
	}
	bbs[12].Render = func() scm.JITValueDesc {
		if bbs[12].Rendered {
			ctx.EmitJmp(lbl13)
			return result
		}
		bbs[12].Rendered = true
		ctx.FlushRegisterMoves()
		bbpos_0_12 = int32(uintptr(ctx.Ptr) - uintptr(ctx.Start))
		ctx.MarkLabel(lbl13)
		ctx.ResolveFixups()
		d5 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(0)}
		if phiHomeOK2 {
			d6 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r0, ID: 0}
		} else {
			d6 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(16)}
		}
		if phiHomeOK3 {
			d7 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r1, ID: 0}
		} else {
			d7 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(32)}
		}
		if phiHomeOK4 {
			d8 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r2, ID: 0}
		} else {
			d8 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(48)}
		}
		d9 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(64)}
		d10 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(80)}
		d11 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(96)}
		d12 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(112)}
		d13 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(128)}
		d14 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(144)}
		idxInt = storageIdxIntHome
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d13)
		ctx.EnsureDesc(&d14)
		ctx.EnsureDescsTogether(&d13, &d14)
		if d13.Loc == scm.LocImm && d14.Loc == scm.LocImm {
			d760 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(d13.Imm.Int() + d14.Imm.Int())}
		} else if d14.Loc == scm.LocImm && d14.Imm.Int() == 0 {
			ctx.EnsureDesc(&d13)
			r98 := ctx.AllocRegExcept(d13.Reg)
			ctx.EmitMovRegReg(r98, d13.Reg)
			d760 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r98}
			ctx.BindReg(r98, &d760)
		} else if d13.Loc == scm.LocImm && d13.Imm.Int() == 0 {
			ctx.EnsureDesc(&d14)
			d760 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: d14.Reg}
			ctx.BindReg(d14.Reg, &d760)
		} else if d13.Loc == scm.LocImm {
			ctx.EnsureDesc(&d14)
			scratch := ctx.AllocRegExcept(d14.Reg)
			ctx.EmitMovRegReg(scratch, d14.Reg)
			ctx.EmitIntBinaryImm(scm.JITIntAdd, 32, scratch, d13.Imm.Int())
			d760 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d760)
		} else if d14.Loc == scm.LocImm {
			ctx.EnsureDesc(&d13)
			scratch := ctx.AllocRegExcept(d13.Reg)
			ctx.EmitMovRegReg(scratch, d13.Reg)
			ctx.EmitIntBinaryImm(scm.JITIntAdd, 32, scratch, d14.Imm.Int())
			d760 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d760)
		} else {
			ctx.EnsureDesc(&d13)
			ctx.SyncDesc(&d14)
			r99 := ctx.AllocRegExcept(d13.Reg, d14.Reg)
			ctx.EmitMovRegReg(r99, d13.Reg)
			ctx.EmitIntBinary(scm.JITIntAdd, 32, r99, &d14)
			d760 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r99}
			ctx.BindReg(r99, &d760)
		}
		if d760.Loc == scm.LocReg && d13.Loc == scm.LocReg && d760.Reg == d13.Reg {
			ctx.TransferReg(d13.Reg)
			d13.Loc = scm.LocNone
		}
		ctx.EnsureDesc(&d760)
		if d760.Loc == scm.LocImm {
			d761 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(d760.Imm.Int() / 2)}
		} else {
			r100 := ctx.AllocRegExcept(d760.Reg)
			ctx.EmitMovRegReg(r100, d760.Reg)
			ctx.EmitShrRegImm8(r100, 1)
			d761 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r100}
			ctx.BindReg(r100, &d761)
		}
		if d761.Loc == scm.LocImm {
			d761 = scm.JITValueDesc{Loc: scm.LocImm, Type: d761.Type, Imm: scm.NewInt(int64(uint64(d761.Imm.Int()) & 0xffffffff))}
		} else {
			ctx.EmitShlRegImm8(d761.Reg, 32)
			ctx.EmitShrRegImm8(d761.Reg, 32)
		}
		if d761.Loc == scm.LocReg && d760.Loc == scm.LocReg && d761.Reg == d760.Reg {
			ctx.TransferReg(d760.Reg)
			d760.Loc = scm.LocNone
		}
		ctx.FreeDesc(&d760)
		ctx.SyncDesc(&d13)
		if d13.Loc == scm.LocReg || d13.Loc == scm.LocFPReg {
			ctx.ProtectReg(d13.Reg)
		} else if d13.Loc == scm.LocRegPair {
			ctx.ProtectReg(d13.Reg)
			ctx.ProtectReg(d13.Reg2)
		}
		ctx.SyncDesc(&d14)
		if d14.Loc == scm.LocReg || d14.Loc == scm.LocFPReg {
			ctx.ProtectReg(d14.Reg)
		} else if d14.Loc == scm.LocRegPair {
			ctx.ProtectReg(d14.Reg)
			ctx.ProtectReg(d14.Reg2)
		}
		ctx.SyncDesc(&d761)
		if d761.Loc == scm.LocReg || d761.Loc == scm.LocFPReg {
			ctx.ProtectReg(d761.Reg)
		} else if d761.Loc == scm.LocRegPair {
			ctx.ProtectReg(d761.Reg)
			ctx.ProtectReg(d761.Reg2)
		}
		d762 = d13
		if d762.Loc == scm.LocNone {
			panic("jit: phi source has no location")
		}
		ctx.EnsureDesc(&d762)
		d763 = d762
		if d763.Loc == scm.LocImm {
			d763 = scm.JITValueDesc{Loc: scm.LocImm, Type: d763.Type, Imm: scm.NewInt(int64(uint64(d763.Imm.Int()) & 0xffffffff))}
		} else {
			ctx.EmitShlRegImm8(d763.Reg, 32)
			ctx.EmitShrRegImm8(d763.Reg, 32)
		}
		if phiHomeOK2 {
			ctx.EmitMovToReg(r0, d763)
		} else {
			ctx.EmitStoreToStack(d763, int32(bbs[3].PhiBase)+int32(0))
		}
		d764 = d761
		if d764.Loc == scm.LocNone {
			panic("jit: phi source has no location")
		}
		ctx.EnsureDesc(&d764)
		d765 = d764
		if d765.Loc == scm.LocImm {
			d765 = scm.JITValueDesc{Loc: scm.LocImm, Type: d765.Type, Imm: scm.NewInt(int64(uint64(d765.Imm.Int()) & 0xffffffff))}
		} else {
			ctx.EmitShlRegImm8(d765.Reg, 32)
			ctx.EmitShrRegImm8(d765.Reg, 32)
		}
		if phiHomeOK3 {
			ctx.EmitMovToReg(r1, d765)
		} else {
			ctx.EmitStoreToStack(d765, int32(bbs[3].PhiBase)+int32(16))
		}
		d766 = d14
		if d766.Loc == scm.LocNone {
			panic("jit: phi source has no location")
		}
		ctx.EnsureDesc(&d766)
		d767 = d766
		if d767.Loc == scm.LocImm {
			d767 = scm.JITValueDesc{Loc: scm.LocImm, Type: d767.Type, Imm: scm.NewInt(int64(uint64(d767.Imm.Int()) & 0xffffffff))}
		} else {
			ctx.EmitShlRegImm8(d767.Reg, 32)
			ctx.EmitShrRegImm8(d767.Reg, 32)
		}
		if phiHomeOK4 {
			ctx.EmitMovToReg(r2, d767)
		} else {
			ctx.EmitStoreToStack(d767, int32(bbs[3].PhiBase)+int32(32))
		}
		if d13.Loc == scm.LocReg || d13.Loc == scm.LocFPReg {
			ctx.UnprotectReg(d13.Reg)
		} else if d13.Loc == scm.LocRegPair {
			ctx.UnprotectReg(d13.Reg)
			ctx.UnprotectReg(d13.Reg2)
		}
		if d14.Loc == scm.LocReg || d14.Loc == scm.LocFPReg {
			ctx.UnprotectReg(d14.Reg)
		} else if d14.Loc == scm.LocRegPair {
			ctx.UnprotectReg(d14.Reg)
			ctx.UnprotectReg(d14.Reg2)
		}
		if d761.Loc == scm.LocReg || d761.Loc == scm.LocFPReg {
			ctx.UnprotectReg(d761.Reg)
		} else if d761.Loc == scm.LocRegPair {
			ctx.UnprotectReg(d761.Reg)
			ctx.UnprotectReg(d761.Reg2)
		}
		return bbs[3].Render()
		return result
	}
	bbs[13].Render = func() scm.JITValueDesc {
		if bbs[13].Rendered {
			ctx.EmitJmp(lbl14)
			return result
		}
		bbs[13].Rendered = true
		ctx.FlushRegisterMoves()
		bbpos_0_13 = int32(uintptr(ctx.Ptr) - uintptr(ctx.Start))
		ctx.MarkLabel(lbl14)
		ctx.ResolveFixups()
		d5 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(0)}
		if phiHomeOK2 {
			d6 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r0, ID: 0}
		} else {
			d6 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(16)}
		}
		if phiHomeOK3 {
			d7 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r1, ID: 0}
		} else {
			d7 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(32)}
		}
		if phiHomeOK4 {
			d8 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r2, ID: 0}
		} else {
			d8 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(48)}
		}
		d9 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(64)}
		d10 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(80)}
		d11 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(96)}
		d12 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(112)}
		d13 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(128)}
		d14 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(144)}
		idxInt = storageIdxIntHome
		ctx.ReclaimUntrackedRegs()
		d768 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagNil, Imm: scm.NewNil()}
		d769 = result
		ctx.EnsureDesc(&d768)
		if d768.Loc == scm.LocRegPair {
			ctx.EmitMovPairToResult(&d768, &d769)
		} else {
			switch d768.Type {
			case scm.TagBool:
				ctx.EmitMakeBool(d769, d768)
			case scm.TagInt:
				ctx.EmitMakeInt(d769, d768)
			case scm.TagFloat:
				ctx.EmitMakeFloat(d769, d768)
			case scm.TagNil:
				ctx.EmitMakeNil(d769)
			default:
				ctx.EmitMovPairToResult(&d768, &d769)
			}
		}
		ctx.EmitJmp(lbl0)
		return result
	}
	bbs[14].Render = func() scm.JITValueDesc {
		if bbs[14].Rendered {
			ctx.EmitJmp(lbl15)
			return result
		}
		bbs[14].Rendered = true
		ctx.FlushRegisterMoves()
		bbpos_0_14 = int32(uintptr(ctx.Ptr) - uintptr(ctx.Start))
		ctx.MarkLabel(lbl15)
		ctx.ResolveFixups()
		d5 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(0)}
		if phiHomeOK2 {
			d6 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r0, ID: 0}
		} else {
			d6 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(16)}
		}
		if phiHomeOK3 {
			d7 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r1, ID: 0}
		} else {
			d7 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(32)}
		}
		if phiHomeOK4 {
			d8 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r2, ID: 0}
		} else {
			d8 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(48)}
		}
		d9 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(64)}
		d10 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(80)}
		d11 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(96)}
		d12 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(112)}
		d13 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(128)}
		d14 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(144)}
		idxInt = storageIdxIntHome
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d70)
		ctx.EnsureDesc(&d70)
		if d70.Loc == scm.LocImm {
			d770 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(int64(int64(uint64(d70.Imm.Int()))))}
		} else {
			r101 := ctx.AllocReg()
			ctx.EmitMovRegReg(r101, d70.Reg)
			d770 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r101}
			ctx.BindReg(r101, &d770)
		}
		if thisptr.Loc == scm.LocImm {
			fieldAddr := uintptr(thisptr.Imm.Int()) + unsafe.Offsetof((*StorageSeq)(nil).start) + 56
			val := *(*int64)(unsafe.Pointer(fieldAddr))
			d771 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(val)}
		} else {
			off := int32(unsafe.Offsetof((*StorageSeq)(nil).start) + 56)
			r102 := ctx.AllocReg()
			ctx.EmitMovRegMem(r102, thisptr.Reg, off)
			d771 = scm.JITValueDesc{Loc: scm.LocReg, Reg: r102}
			ctx.BindReg(r102, &d771)
		}
		ctx.EnsureDesc(&d770)
		ctx.EnsureDesc(&d771)
		ctx.EnsureDescsTogether(&d770, &d771)
		if d770.Loc == scm.LocImm && d771.Loc == scm.LocImm {
			d772 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(d770.Imm.Int() + d771.Imm.Int())}
		} else if d771.Loc == scm.LocImm && d771.Imm.Int() == 0 {
			ctx.EnsureDesc(&d770)
			r103 := ctx.AllocRegExcept(d770.Reg)
			ctx.EmitMovRegReg(r103, d770.Reg)
			d772 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r103}
			ctx.BindReg(r103, &d772)
		} else if d770.Loc == scm.LocImm && d770.Imm.Int() == 0 {
			ctx.EnsureDesc(&d771)
			d772 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: d771.Reg}
			ctx.BindReg(d771.Reg, &d772)
		} else if d770.Loc == scm.LocImm {
			ctx.EnsureDesc(&d771)
			scratch := ctx.AllocRegExcept(d771.Reg)
			ctx.EmitMovRegReg(scratch, d771.Reg)
			ctx.EmitIntBinaryImm(scm.JITIntAdd, 64, scratch, d770.Imm.Int())
			d772 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d772)
		} else if d771.Loc == scm.LocImm {
			ctx.EnsureDesc(&d770)
			scratch := ctx.AllocRegExcept(d770.Reg)
			ctx.EmitMovRegReg(scratch, d770.Reg)
			ctx.EmitIntBinaryImm(scm.JITIntAdd, 64, scratch, d771.Imm.Int())
			d772 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d772)
		} else {
			ctx.EnsureDesc(&d770)
			ctx.SyncDesc(&d771)
			r104 := ctx.AllocRegExcept(d770.Reg, d771.Reg)
			ctx.EmitMovRegReg(r104, d770.Reg)
			ctx.EmitIntBinary(scm.JITIntAdd, 64, r104, &d771)
			d772 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r104}
			ctx.BindReg(r104, &d772)
		}
		if d772.Loc == scm.LocReg && d770.Loc == scm.LocReg && d772.Reg == d770.Reg {
			ctx.TransferReg(d770.Reg)
			d770.Loc = scm.LocNone
		}
		ctx.FreeDesc(&d770)
		ctx.FreeDesc(&d771)
		ctx.EnsureDesc(&d5)
		d773 = d5
		_ = d773
		ctx.StabilizeDescForControlFlow(&d5)
		bbpos_4_0 := int32(-1)
		_ = bbpos_4_0
		lbl23 := ctx.ReserveLabel()
		_ = lbl23
		bbpos_4_0 = int32(uintptr(ctx.Ptr) - uintptr(ctx.Start))
		ctx.MarkLabel(lbl23)
		ctx.ResolveFixups()
		ctx.ReclaimUntrackedRegs()
		ctx.ReclaimUntrackedRegs()
		ctx.ReclaimUntrackedRegs()
		if thisptr.Loc == scm.LocImm {
			fieldAddr := uintptr(thisptr.Imm.Int()) + unsafe.Offsetof((*StorageSeq)(nil).stride) + 48
			val := *(*uint8)(unsafe.Pointer(fieldAddr))
			d774 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(int64(val))}
		} else {
			off := int32(unsafe.Offsetof((*StorageSeq)(nil).stride) + 48)
			r105 := ctx.AllocReg()
			ctx.EmitMovRegMemB(r105, thisptr.Reg, off)
			d774 = scm.JITValueDesc{Loc: scm.LocReg, Reg: r105}
			ctx.BindReg(r105, &d774)
		}
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d774)
		ctx.EnsureDesc(&d774)
		if d774.Loc == scm.LocImm {
			d775 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(int64(uint64(uint8(d774.Imm.Int()))))}
		} else {
			r106 := ctx.AllocReg()
			ctx.EmitMovRegReg(r106, d774.Reg)
			ctx.EmitShlRegImm8(r106, 56)
			ctx.EmitShrRegImm8(r106, 56)
			d775 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r106}
			ctx.BindReg(r106, &d775)
		}
		ctx.FreeDesc(&d774)
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d773)
		ctx.EnsureDesc(&d773)
		if d773.Loc == scm.LocImm {
			d776 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(int64(uint64(uint32(d773.Imm.Int()))))}
		} else {
			r107 := ctx.AllocReg()
			ctx.EmitMovRegReg(r107, d773.Reg)
			ctx.EmitShlRegImm8(r107, 32)
			ctx.EmitShrRegImm8(r107, 32)
			d776 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r107}
			ctx.BindReg(r107, &d776)
		}
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d776)
		ctx.EnsureDesc(&d775)
		ctx.EnsureDescsTogether(&d776, &d775)
		if d776.Loc == scm.LocImm && d775.Loc == scm.LocImm {
			d777 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(d776.Imm.Int() * d775.Imm.Int())}
		} else if d776.Loc == scm.LocImm {
			ctx.EnsureDesc(&d775)
			scratch := ctx.AllocRegExcept(d775.Reg)
			ctx.EmitMovRegReg(scratch, d775.Reg)
			ctx.EmitIntBinaryImm(scm.JITIntMul, 64, scratch, d776.Imm.Int())
			d777 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d777)
		} else if d775.Loc == scm.LocImm {
			ctx.EnsureDesc(&d776)
			scratch := ctx.AllocRegExcept(d776.Reg)
			ctx.EmitMovRegReg(scratch, d776.Reg)
			ctx.EmitIntBinaryImm(scm.JITIntMul, 64, scratch, d775.Imm.Int())
			d777 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d777)
		} else {
			ctx.EnsureDesc(&d776)
			ctx.SyncDesc(&d775)
			r108 := ctx.AllocRegExcept(d776.Reg, d775.Reg)
			ctx.EmitMovRegReg(r108, d776.Reg)
			ctx.EmitIntBinary(scm.JITIntMul, 64, r108, &d775)
			d777 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r108}
			ctx.BindReg(r108, &d777)
		}
		if d777.Loc == scm.LocReg && d776.Loc == scm.LocReg && d777.Reg == d776.Reg {
			ctx.TransferReg(d776.Reg)
			d776.Loc = scm.LocNone
		}
		ctx.FreeDesc(&d776)
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d777)
		if d777.Loc == scm.LocImm {
			d778 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(d777.Imm.Int() / 64)}
		} else {
			r109 := ctx.AllocRegExcept(d777.Reg)
			ctx.EmitMovRegReg(r109, d777.Reg)
			ctx.EmitShrRegImm8(r109, 6)
			d778 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r109}
			ctx.BindReg(r109, &d778)
		}
		if d778.Loc == scm.LocReg && d777.Loc == scm.LocReg && d778.Reg == d777.Reg {
			ctx.TransferReg(d777.Reg)
			d777.Loc = scm.LocNone
		}
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d777)
		if d777.Loc == scm.LocImm {
			d779 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(d777.Imm.Int() % 64)}
		} else {
			r110 := ctx.AllocRegExcept(d777.Reg)
			ctx.EmitMovRegReg(r110, d777.Reg)
			ctx.EmitAndRegImm32(r110, 63)
			d779 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r110}
			ctx.BindReg(r110, &d779)
		}
		if d779.Loc == scm.LocReg && d777.Loc == scm.LocReg && d779.Reg == d777.Reg {
			ctx.TransferReg(d777.Reg)
			d777.Loc = scm.LocNone
		}
		ctx.FreeDesc(&d777)
		ctx.ReclaimUntrackedRegs()
		ctx.ReclaimUntrackedRegs()
		if thisptr.Loc == scm.LocImm {
			fieldAddr := uintptr(thisptr.Imm.Int()) + unsafe.Offsetof((*StorageSeq)(nil).stride) + 24
			dataPtr := *(*uintptr)(unsafe.Pointer(fieldAddr))
			sliceLen := *(*int)(unsafe.Pointer(fieldAddr + 8))
			sliceCap := *(*int)(unsafe.Pointer(fieldAddr + 16))
			d780 = scm.JITValueDesc{Loc: scm.LocMem, Type: scm.TagSlice, MemPtr: dataPtr, KnownSliceLen: int32(sliceLen), KnownSliceCap: int32(sliceCap), SliceSizeKnown: true, GoArray: true, RelocatablePointer: true, Rooted: true}
		} else {
			r111 := ctx.AllocReg()
			r112 := ctx.AllocRegExcept(r111)
			r113 := ctx.AllocRegExcept(r111, r112)
			off := int32(unsafe.Offsetof((*StorageSeq)(nil).stride) + 24)
			ctx.EmitMovRegMem(r111, thisptr.Reg, off)
			ctx.EmitMovRegMem(r112, thisptr.Reg, off+8)
			ctx.EmitMovRegMem(r113, thisptr.Reg, off+16)
			d780 = scm.JITValueDesc{Loc: scm.LocRegTriple, Type: scm.TagSlice, Reg: r111, Reg2: r112, Reg3: r113}
			ctx.BindReg(r111, &d780)
			ctx.BindReg(r112, &d780)
			ctx.BindReg(r113, &d780)
			ctx.BindReg(r111, &d780)
			ctx.BindReg(r112, &d780)
			ctx.BindReg(r113, &d780)
		}
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d778)
		ctx.ReclaimUntrackedRegs()
		d781 = ctx.EmitLoadScalarSliceElement(&d780, &d778, 8, scm.TagInt)
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d781)
		ctx.EnsureDesc(&d779)
		ctx.EnsureDescsTogether(&d781, &d779)
		if d781.Loc == scm.LocImm && d779.Loc == scm.LocImm {
			d782 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(int64(uint64(d781.Imm.Int()) << uint64(d779.Imm.Int())))}
		} else if d779.Loc == scm.LocImm {
			r114 := ctx.AllocRegExcept(d781.Reg)
			ctx.EmitMovRegReg(r114, d781.Reg)
			ctx.EmitShlRegImm8(r114, uint8(d779.Imm.Int()))
			d782 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r114}
			ctx.BindReg(r114, &d782)
		} else {
			shiftSrc := d781.Reg
			r115 := ctx.AllocRegExcept(d781.Reg, d779.Reg)
			ctx.EmitMovRegReg(r115, d781.Reg)
			shiftSrc = r115
			ctx.EmitShiftLeft(shiftSrc, d779.Reg, true)
			d782 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: shiftSrc}
			ctx.BindReg(shiftSrc, &d782)
		}
		if d782.Loc == scm.LocReg && d781.Loc == scm.LocReg && d782.Reg == d781.Reg {
			ctx.TransferReg(d781.Reg)
			d781.Loc = scm.LocNone
		}
		ctx.FreeDesc(&d781)
		ctx.ReclaimUntrackedRegs()
		ctx.ReclaimUntrackedRegs()
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d778)
		ctx.EnsureDesc(&d778)
		if d778.Loc == scm.LocImm {
			d783 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(d778.Imm.Int() + 1)}
		} else {
			scratch := ctx.AllocRegExcept(d778.Reg)
			ctx.EmitMovRegReg(scratch, d778.Reg)
			ctx.EmitIntBinaryImm(scm.JITIntAdd, 64, scratch, 1)
			d783 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d783)
		}
		if d783.Loc == scm.LocReg && d778.Loc == scm.LocReg && d783.Reg == d778.Reg {
			ctx.TransferReg(d778.Reg)
			d778.Loc = scm.LocNone
		}
		ctx.FreeDesc(&d778)
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d783)
		ctx.ReclaimUntrackedRegs()
		d784 = ctx.EmitLoadScalarSliceElement(&d780, &d783, 8, scm.TagInt)
		ctx.FreeDesc(&d783)
		ctx.ReclaimUntrackedRegs()
		d785 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(64)}
		ctx.EnsureDesc(&d779)
		ctx.EnsureDescsTogether(&d785, &d779)
		if d785.Loc == scm.LocImm && d779.Loc == scm.LocImm {
			d786 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(d785.Imm.Int() - d779.Imm.Int())}
		} else if d779.Loc == scm.LocImm && d779.Imm.Int() == 0 {
			ctx.EnsureDesc(&d785)
			r116 := ctx.AllocRegExcept(d785.Reg)
			ctx.EmitMovRegReg(r116, d785.Reg)
			d786 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r116}
			ctx.BindReg(r116, &d786)
		} else if d785.Loc == scm.LocImm {
			ctx.EnsureDesc(&d779)
			scratch := ctx.AllocRegExcept(d779.Reg)
			ctx.EmitMovRegImm64(scratch, uint64(d785.Imm.Int()))
			ctx.EmitIntBinary(scm.JITIntSub, 64, scratch, &d779)
			d786 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d786)
		} else if d779.Loc == scm.LocImm {
			ctx.EnsureDesc(&d785)
			scratch := ctx.AllocRegExcept(d785.Reg)
			ctx.EmitMovRegReg(scratch, d785.Reg)
			ctx.EmitIntBinaryImm(scm.JITIntSub, 64, scratch, d779.Imm.Int())
			d786 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d786)
		} else {
			ctx.EnsureDesc(&d785)
			ctx.SyncDesc(&d779)
			r117 := ctx.AllocRegExcept(d785.Reg, d779.Reg)
			ctx.EmitMovRegReg(r117, d785.Reg)
			ctx.EmitIntBinary(scm.JITIntSub, 64, r117, &d779)
			d786 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r117}
			ctx.BindReg(r117, &d786)
		}
		if d786.Loc == scm.LocReg && d785.Loc == scm.LocReg && d786.Reg == d785.Reg {
			ctx.TransferReg(d785.Reg)
			d785.Loc = scm.LocNone
		}
		ctx.FreeDesc(&d779)
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d784)
		ctx.EnsureDesc(&d786)
		ctx.EnsureDescsTogether(&d784, &d786)
		if d784.Loc == scm.LocImm && d786.Loc == scm.LocImm {
			d787 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(int64(uint64(d784.Imm.Int()) >> uint64(d786.Imm.Int())))}
		} else if d786.Loc == scm.LocImm {
			r118 := ctx.AllocRegExcept(d784.Reg)
			ctx.EmitMovRegReg(r118, d784.Reg)
			ctx.EmitShrRegImm8(r118, uint8(d786.Imm.Int()))
			d787 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r118}
			ctx.BindReg(r118, &d787)
		} else {
			shiftSrc := d784.Reg
			r119 := ctx.AllocRegExcept(d784.Reg, d786.Reg)
			ctx.EmitMovRegReg(r119, d784.Reg)
			shiftSrc = r119
			ctx.EmitShiftRight(shiftSrc, d786.Reg, false)
			d787 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: shiftSrc}
			ctx.BindReg(shiftSrc, &d787)
		}
		if d787.Loc == scm.LocReg && d784.Loc == scm.LocReg && d787.Reg == d784.Reg {
			ctx.TransferReg(d784.Reg)
			d784.Loc = scm.LocNone
		}
		ctx.FreeDesc(&d784)
		ctx.FreeDesc(&d786)
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d782)
		ctx.EnsureDesc(&d787)
		if d782.Loc == scm.LocImm && d787.Loc == scm.LocImm {
			d788 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(d782.Imm.Int() | d787.Imm.Int())}
		} else if d782.Loc == scm.LocImm && d782.Imm.Int() == 0 {
			d788 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: d787.Reg}
			ctx.BindReg(d787.Reg, &d788)
		} else if d787.Loc == scm.LocImm && d787.Imm.Int() == 0 {
			r120 := ctx.AllocRegExcept(d782.Reg)
			ctx.EmitMovRegReg(r120, d782.Reg)
			d788 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r120}
			ctx.BindReg(r120, &d788)
		} else if d782.Loc == scm.LocImm {
			scratch := ctx.AllocRegExcept(d787.Reg)
			ctx.EmitMovRegImm64(scratch, uint64(d782.Imm.Int()))
			ctx.EmitOrInt64(scratch, d787.Reg)
			d788 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d788)
		} else if d787.Loc == scm.LocImm {
			r121 := ctx.AllocRegExcept(d782.Reg)
			ctx.EmitMovRegReg(r121, d782.Reg)
			if d787.Imm.Int() >= -2147483648 && d787.Imm.Int() <= 2147483647 {
				ctx.EmitOrRegImm32(r121, int32(d787.Imm.Int()))
			} else {
				ctx.EmitMovRegImm64(ctx.ScratchReg, uint64(d787.Imm.Int()))
				ctx.EmitOrInt64(r121, ctx.ScratchReg)
			}
			d788 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r121}
			ctx.BindReg(r121, &d788)
		} else {
			r122 := ctx.AllocRegExcept(d782.Reg, d787.Reg)
			ctx.EmitMovRegReg(r122, d782.Reg)
			ctx.EmitOrInt64(r122, d787.Reg)
			d788 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r122}
			ctx.BindReg(r122, &d788)
		}
		if d788.Loc == scm.LocReg && d782.Loc == scm.LocReg && d788.Reg == d782.Reg {
			ctx.TransferReg(d782.Reg)
			d782.Loc = scm.LocNone
		}
		ctx.FreeDesc(&d782)
		ctx.FreeDesc(&d787)
		ctx.ReclaimUntrackedRegs()
		d789 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(64)}
		ctx.EnsureDesc(&d775)
		ctx.EnsureDescsTogether(&d789, &d775)
		if d789.Loc == scm.LocImm && d775.Loc == scm.LocImm {
			d790 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(d789.Imm.Int() - d775.Imm.Int())}
		} else if d775.Loc == scm.LocImm && d775.Imm.Int() == 0 {
			ctx.EnsureDesc(&d789)
			r123 := ctx.AllocRegExcept(d789.Reg)
			ctx.EmitMovRegReg(r123, d789.Reg)
			d790 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r123}
			ctx.BindReg(r123, &d790)
		} else if d789.Loc == scm.LocImm {
			ctx.EnsureDesc(&d775)
			scratch := ctx.AllocRegExcept(d775.Reg)
			ctx.EmitMovRegImm64(scratch, uint64(d789.Imm.Int()))
			ctx.EmitIntBinary(scm.JITIntSub, 64, scratch, &d775)
			d790 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d790)
		} else if d775.Loc == scm.LocImm {
			ctx.EnsureDesc(&d789)
			scratch := ctx.AllocRegExcept(d789.Reg)
			ctx.EmitMovRegReg(scratch, d789.Reg)
			ctx.EmitIntBinaryImm(scm.JITIntSub, 64, scratch, d775.Imm.Int())
			d790 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d790)
		} else {
			ctx.EnsureDesc(&d789)
			ctx.SyncDesc(&d775)
			r124 := ctx.AllocRegExcept(d789.Reg, d775.Reg)
			ctx.EmitMovRegReg(r124, d789.Reg)
			ctx.EmitIntBinary(scm.JITIntSub, 64, r124, &d775)
			d790 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r124}
			ctx.BindReg(r124, &d790)
		}
		if d790.Loc == scm.LocReg && d789.Loc == scm.LocReg && d790.Reg == d789.Reg {
			ctx.TransferReg(d789.Reg)
			d789.Loc = scm.LocNone
		}
		ctx.FreeDesc(&d775)
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d788)
		ctx.EnsureDesc(&d790)
		ctx.EnsureDescsTogether(&d788, &d790)
		if d788.Loc == scm.LocImm && d790.Loc == scm.LocImm {
			d791 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(int64(uint64(d788.Imm.Int()) >> uint64(d790.Imm.Int())))}
		} else if d790.Loc == scm.LocImm {
			r125 := ctx.AllocRegExcept(d788.Reg)
			ctx.EmitMovRegReg(r125, d788.Reg)
			ctx.EmitShrRegImm8(r125, uint8(d790.Imm.Int()))
			d791 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r125}
			ctx.BindReg(r125, &d791)
		} else {
			shiftSrc := d788.Reg
			r126 := ctx.AllocRegExcept(d788.Reg, d790.Reg)
			ctx.EmitMovRegReg(r126, d788.Reg)
			shiftSrc = r126
			ctx.EmitShiftRight(shiftSrc, d790.Reg, false)
			d791 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: shiftSrc}
			ctx.BindReg(shiftSrc, &d791)
		}
		if d791.Loc == scm.LocReg && d788.Loc == scm.LocReg && d791.Reg == d788.Reg {
			ctx.TransferReg(d788.Reg)
			d788.Loc = scm.LocNone
		}
		ctx.FreeDesc(&d788)
		ctx.FreeDesc(&d790)
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d791)
		ctx.EnsureDesc(&d791)
		ctx.EnsureDesc(&d791)
		if d791.Loc == scm.LocImm {
			d792 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(int64(int64(uint64(d791.Imm.Int()))))}
		} else {
			r127 := ctx.AllocReg()
			ctx.EmitMovRegReg(r127, d791.Reg)
			d792 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r127}
			ctx.BindReg(r127, &d792)
		}
		ctx.FreeDesc(&d791)
		if thisptr.Loc == scm.LocImm {
			fieldAddr := uintptr(thisptr.Imm.Int()) + unsafe.Offsetof((*StorageSeq)(nil).stride) + 56
			val := *(*int64)(unsafe.Pointer(fieldAddr))
			d793 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(val)}
		} else {
			off := int32(unsafe.Offsetof((*StorageSeq)(nil).stride) + 56)
			r128 := ctx.AllocReg()
			ctx.EmitMovRegMem(r128, thisptr.Reg, off)
			d793 = scm.JITValueDesc{Loc: scm.LocReg, Reg: r128}
			ctx.BindReg(r128, &d793)
		}
		ctx.EnsureDesc(&d792)
		ctx.EnsureDesc(&d793)
		ctx.EnsureDescsTogether(&d792, &d793)
		if d792.Loc == scm.LocImm && d793.Loc == scm.LocImm {
			d794 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(d792.Imm.Int() + d793.Imm.Int())}
		} else if d793.Loc == scm.LocImm && d793.Imm.Int() == 0 {
			ctx.EnsureDesc(&d792)
			r129 := ctx.AllocRegExcept(d792.Reg)
			ctx.EmitMovRegReg(r129, d792.Reg)
			d794 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r129}
			ctx.BindReg(r129, &d794)
		} else if d792.Loc == scm.LocImm && d792.Imm.Int() == 0 {
			ctx.EnsureDesc(&d793)
			d794 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: d793.Reg}
			ctx.BindReg(d793.Reg, &d794)
		} else if d792.Loc == scm.LocImm {
			ctx.EnsureDesc(&d793)
			scratch := ctx.AllocRegExcept(d793.Reg)
			ctx.EmitMovRegReg(scratch, d793.Reg)
			ctx.EmitIntBinaryImm(scm.JITIntAdd, 64, scratch, d792.Imm.Int())
			d794 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d794)
		} else if d793.Loc == scm.LocImm {
			ctx.EnsureDesc(&d792)
			scratch := ctx.AllocRegExcept(d792.Reg)
			ctx.EmitMovRegReg(scratch, d792.Reg)
			ctx.EmitIntBinaryImm(scm.JITIntAdd, 64, scratch, d793.Imm.Int())
			d794 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d794)
		} else {
			ctx.EnsureDesc(&d792)
			ctx.SyncDesc(&d793)
			r130 := ctx.AllocRegExcept(d792.Reg, d793.Reg)
			ctx.EmitMovRegReg(r130, d792.Reg)
			ctx.EmitIntBinary(scm.JITIntAdd, 64, r130, &d793)
			d794 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r130}
			ctx.BindReg(r130, &d794)
		}
		if d794.Loc == scm.LocReg && d792.Loc == scm.LocReg && d794.Reg == d792.Reg {
			ctx.TransferReg(d792.Reg)
			d792.Loc = scm.LocNone
		}
		ctx.FreeDesc(&d792)
		ctx.FreeDesc(&d793)
		ctx.EnsureDesc(&d5)
		d795 = d5
		_ = d795
		bbpos_5_0 := int32(-1)
		_ = bbpos_5_0
		lbl24 := ctx.ReserveLabel()
		_ = lbl24
		bbpos_5_0 = int32(uintptr(ctx.Ptr) - uintptr(ctx.Start))
		ctx.MarkLabel(lbl24)
		ctx.ResolveFixups()
		ctx.ReclaimUntrackedRegs()
		ctx.ReclaimUntrackedRegs()
		ctx.ReclaimUntrackedRegs()
		if thisptr.Loc == scm.LocImm {
			fieldAddr := uintptr(thisptr.Imm.Int()) + unsafe.Offsetof((*StorageSeq)(nil).recordId) + 48
			val := *(*uint8)(unsafe.Pointer(fieldAddr))
			d796 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(int64(val))}
		} else {
			off := int32(unsafe.Offsetof((*StorageSeq)(nil).recordId) + 48)
			r131 := ctx.AllocReg()
			ctx.EmitMovRegMemB(r131, thisptr.Reg, off)
			d796 = scm.JITValueDesc{Loc: scm.LocReg, Reg: r131}
			ctx.BindReg(r131, &d796)
		}
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d796)
		ctx.EnsureDesc(&d796)
		if d796.Loc == scm.LocImm {
			d797 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(int64(uint64(uint8(d796.Imm.Int()))))}
		} else {
			r132 := ctx.AllocReg()
			ctx.EmitMovRegReg(r132, d796.Reg)
			ctx.EmitShlRegImm8(r132, 56)
			ctx.EmitShrRegImm8(r132, 56)
			d797 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r132}
			ctx.BindReg(r132, &d797)
		}
		ctx.FreeDesc(&d796)
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d795)
		ctx.EnsureDesc(&d795)
		if d795.Loc == scm.LocImm {
			d798 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(int64(uint64(uint32(d795.Imm.Int()))))}
		} else {
			r133 := ctx.AllocReg()
			ctx.EmitMovRegReg(r133, d795.Reg)
			ctx.EmitShlRegImm8(r133, 32)
			ctx.EmitShrRegImm8(r133, 32)
			d798 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r133}
			ctx.BindReg(r133, &d798)
		}
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d798)
		ctx.EnsureDesc(&d797)
		ctx.EnsureDescsTogether(&d798, &d797)
		if d798.Loc == scm.LocImm && d797.Loc == scm.LocImm {
			d799 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(d798.Imm.Int() * d797.Imm.Int())}
		} else if d798.Loc == scm.LocImm {
			ctx.EnsureDesc(&d797)
			scratch := ctx.AllocRegExcept(d797.Reg)
			ctx.EmitMovRegReg(scratch, d797.Reg)
			ctx.EmitIntBinaryImm(scm.JITIntMul, 64, scratch, d798.Imm.Int())
			d799 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d799)
		} else if d797.Loc == scm.LocImm {
			ctx.EnsureDesc(&d798)
			scratch := ctx.AllocRegExcept(d798.Reg)
			ctx.EmitMovRegReg(scratch, d798.Reg)
			ctx.EmitIntBinaryImm(scm.JITIntMul, 64, scratch, d797.Imm.Int())
			d799 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d799)
		} else {
			ctx.EnsureDesc(&d798)
			ctx.SyncDesc(&d797)
			r134 := ctx.AllocRegExcept(d798.Reg, d797.Reg)
			ctx.EmitMovRegReg(r134, d798.Reg)
			ctx.EmitIntBinary(scm.JITIntMul, 64, r134, &d797)
			d799 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r134}
			ctx.BindReg(r134, &d799)
		}
		if d799.Loc == scm.LocReg && d798.Loc == scm.LocReg && d799.Reg == d798.Reg {
			ctx.TransferReg(d798.Reg)
			d798.Loc = scm.LocNone
		}
		ctx.FreeDesc(&d798)
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d799)
		if d799.Loc == scm.LocImm {
			d800 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(d799.Imm.Int() / 64)}
		} else {
			r135 := ctx.AllocRegExcept(d799.Reg)
			ctx.EmitMovRegReg(r135, d799.Reg)
			ctx.EmitShrRegImm8(r135, 6)
			d800 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r135}
			ctx.BindReg(r135, &d800)
		}
		if d800.Loc == scm.LocReg && d799.Loc == scm.LocReg && d800.Reg == d799.Reg {
			ctx.TransferReg(d799.Reg)
			d799.Loc = scm.LocNone
		}
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d799)
		if d799.Loc == scm.LocImm {
			d801 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(d799.Imm.Int() % 64)}
		} else {
			r136 := ctx.AllocRegExcept(d799.Reg)
			ctx.EmitMovRegReg(r136, d799.Reg)
			ctx.EmitAndRegImm32(r136, 63)
			d801 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r136}
			ctx.BindReg(r136, &d801)
		}
		if d801.Loc == scm.LocReg && d799.Loc == scm.LocReg && d801.Reg == d799.Reg {
			ctx.TransferReg(d799.Reg)
			d799.Loc = scm.LocNone
		}
		ctx.FreeDesc(&d799)
		ctx.ReclaimUntrackedRegs()
		ctx.ReclaimUntrackedRegs()
		if thisptr.Loc == scm.LocImm {
			fieldAddr := uintptr(thisptr.Imm.Int()) + unsafe.Offsetof((*StorageSeq)(nil).recordId) + 24
			dataPtr := *(*uintptr)(unsafe.Pointer(fieldAddr))
			sliceLen := *(*int)(unsafe.Pointer(fieldAddr + 8))
			sliceCap := *(*int)(unsafe.Pointer(fieldAddr + 16))
			d802 = scm.JITValueDesc{Loc: scm.LocMem, Type: scm.TagSlice, MemPtr: dataPtr, KnownSliceLen: int32(sliceLen), KnownSliceCap: int32(sliceCap), SliceSizeKnown: true, GoArray: true, RelocatablePointer: true, Rooted: true}
		} else {
			r137 := ctx.AllocReg()
			r138 := ctx.AllocRegExcept(r137)
			r139 := ctx.AllocRegExcept(r137, r138)
			off := int32(unsafe.Offsetof((*StorageSeq)(nil).recordId) + 24)
			ctx.EmitMovRegMem(r137, thisptr.Reg, off)
			ctx.EmitMovRegMem(r138, thisptr.Reg, off+8)
			ctx.EmitMovRegMem(r139, thisptr.Reg, off+16)
			d802 = scm.JITValueDesc{Loc: scm.LocRegTriple, Type: scm.TagSlice, Reg: r137, Reg2: r138, Reg3: r139}
			ctx.BindReg(r137, &d802)
			ctx.BindReg(r138, &d802)
			ctx.BindReg(r139, &d802)
			ctx.BindReg(r137, &d802)
			ctx.BindReg(r138, &d802)
			ctx.BindReg(r139, &d802)
		}
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d800)
		ctx.ReclaimUntrackedRegs()
		d803 = ctx.EmitLoadScalarSliceElement(&d802, &d800, 8, scm.TagInt)
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d803)
		ctx.EnsureDesc(&d801)
		ctx.EnsureDescsTogether(&d803, &d801)
		if d803.Loc == scm.LocImm && d801.Loc == scm.LocImm {
			d804 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(int64(uint64(d803.Imm.Int()) << uint64(d801.Imm.Int())))}
		} else if d801.Loc == scm.LocImm {
			r140 := ctx.AllocRegExcept(d803.Reg)
			ctx.EmitMovRegReg(r140, d803.Reg)
			ctx.EmitShlRegImm8(r140, uint8(d801.Imm.Int()))
			d804 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r140}
			ctx.BindReg(r140, &d804)
		} else {
			shiftSrc := d803.Reg
			r141 := ctx.AllocRegExcept(d803.Reg, d801.Reg)
			ctx.EmitMovRegReg(r141, d803.Reg)
			shiftSrc = r141
			ctx.EmitShiftLeft(shiftSrc, d801.Reg, true)
			d804 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: shiftSrc}
			ctx.BindReg(shiftSrc, &d804)
		}
		if d804.Loc == scm.LocReg && d803.Loc == scm.LocReg && d804.Reg == d803.Reg {
			ctx.TransferReg(d803.Reg)
			d803.Loc = scm.LocNone
		}
		ctx.FreeDesc(&d803)
		ctx.ReclaimUntrackedRegs()
		ctx.ReclaimUntrackedRegs()
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d800)
		ctx.EnsureDesc(&d800)
		if d800.Loc == scm.LocImm {
			d805 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(d800.Imm.Int() + 1)}
		} else {
			scratch := ctx.AllocRegExcept(d800.Reg)
			ctx.EmitMovRegReg(scratch, d800.Reg)
			ctx.EmitIntBinaryImm(scm.JITIntAdd, 64, scratch, 1)
			d805 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d805)
		}
		if d805.Loc == scm.LocReg && d800.Loc == scm.LocReg && d805.Reg == d800.Reg {
			ctx.TransferReg(d800.Reg)
			d800.Loc = scm.LocNone
		}
		ctx.FreeDesc(&d800)
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d805)
		ctx.ReclaimUntrackedRegs()
		d806 = ctx.EmitLoadScalarSliceElement(&d802, &d805, 8, scm.TagInt)
		ctx.FreeDesc(&d805)
		ctx.ReclaimUntrackedRegs()
		d807 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(64)}
		ctx.EnsureDesc(&d801)
		ctx.EnsureDescsTogether(&d807, &d801)
		if d807.Loc == scm.LocImm && d801.Loc == scm.LocImm {
			d808 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(d807.Imm.Int() - d801.Imm.Int())}
		} else if d801.Loc == scm.LocImm && d801.Imm.Int() == 0 {
			ctx.EnsureDesc(&d807)
			r142 := ctx.AllocRegExcept(d807.Reg)
			ctx.EmitMovRegReg(r142, d807.Reg)
			d808 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r142}
			ctx.BindReg(r142, &d808)
		} else if d807.Loc == scm.LocImm {
			ctx.EnsureDesc(&d801)
			scratch := ctx.AllocRegExcept(d801.Reg)
			ctx.EmitMovRegImm64(scratch, uint64(d807.Imm.Int()))
			ctx.EmitIntBinary(scm.JITIntSub, 64, scratch, &d801)
			d808 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d808)
		} else if d801.Loc == scm.LocImm {
			ctx.EnsureDesc(&d807)
			scratch := ctx.AllocRegExcept(d807.Reg)
			ctx.EmitMovRegReg(scratch, d807.Reg)
			ctx.EmitIntBinaryImm(scm.JITIntSub, 64, scratch, d801.Imm.Int())
			d808 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d808)
		} else {
			ctx.EnsureDesc(&d807)
			ctx.SyncDesc(&d801)
			r143 := ctx.AllocRegExcept(d807.Reg, d801.Reg)
			ctx.EmitMovRegReg(r143, d807.Reg)
			ctx.EmitIntBinary(scm.JITIntSub, 64, r143, &d801)
			d808 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r143}
			ctx.BindReg(r143, &d808)
		}
		if d808.Loc == scm.LocReg && d807.Loc == scm.LocReg && d808.Reg == d807.Reg {
			ctx.TransferReg(d807.Reg)
			d807.Loc = scm.LocNone
		}
		ctx.FreeDesc(&d801)
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d806)
		ctx.EnsureDesc(&d808)
		ctx.EnsureDescsTogether(&d806, &d808)
		if d806.Loc == scm.LocImm && d808.Loc == scm.LocImm {
			d809 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(int64(uint64(d806.Imm.Int()) >> uint64(d808.Imm.Int())))}
		} else if d808.Loc == scm.LocImm {
			r144 := ctx.AllocRegExcept(d806.Reg)
			ctx.EmitMovRegReg(r144, d806.Reg)
			ctx.EmitShrRegImm8(r144, uint8(d808.Imm.Int()))
			d809 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r144}
			ctx.BindReg(r144, &d809)
		} else {
			shiftSrc := d806.Reg
			r145 := ctx.AllocRegExcept(d806.Reg, d808.Reg)
			ctx.EmitMovRegReg(r145, d806.Reg)
			shiftSrc = r145
			ctx.EmitShiftRight(shiftSrc, d808.Reg, false)
			d809 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: shiftSrc}
			ctx.BindReg(shiftSrc, &d809)
		}
		if d809.Loc == scm.LocReg && d806.Loc == scm.LocReg && d809.Reg == d806.Reg {
			ctx.TransferReg(d806.Reg)
			d806.Loc = scm.LocNone
		}
		ctx.FreeDesc(&d806)
		ctx.FreeDesc(&d808)
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d804)
		ctx.EnsureDesc(&d809)
		if d804.Loc == scm.LocImm && d809.Loc == scm.LocImm {
			d810 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(d804.Imm.Int() | d809.Imm.Int())}
		} else if d804.Loc == scm.LocImm && d804.Imm.Int() == 0 {
			d810 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: d809.Reg}
			ctx.BindReg(d809.Reg, &d810)
		} else if d809.Loc == scm.LocImm && d809.Imm.Int() == 0 {
			r146 := ctx.AllocRegExcept(d804.Reg)
			ctx.EmitMovRegReg(r146, d804.Reg)
			d810 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r146}
			ctx.BindReg(r146, &d810)
		} else if d804.Loc == scm.LocImm {
			scratch := ctx.AllocRegExcept(d809.Reg)
			ctx.EmitMovRegImm64(scratch, uint64(d804.Imm.Int()))
			ctx.EmitOrInt64(scratch, d809.Reg)
			d810 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d810)
		} else if d809.Loc == scm.LocImm {
			r147 := ctx.AllocRegExcept(d804.Reg)
			ctx.EmitMovRegReg(r147, d804.Reg)
			if d809.Imm.Int() >= -2147483648 && d809.Imm.Int() <= 2147483647 {
				ctx.EmitOrRegImm32(r147, int32(d809.Imm.Int()))
			} else {
				ctx.EmitMovRegImm64(ctx.ScratchReg, uint64(d809.Imm.Int()))
				ctx.EmitOrInt64(r147, ctx.ScratchReg)
			}
			d810 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r147}
			ctx.BindReg(r147, &d810)
		} else {
			r148 := ctx.AllocRegExcept(d804.Reg, d809.Reg)
			ctx.EmitMovRegReg(r148, d804.Reg)
			ctx.EmitOrInt64(r148, d809.Reg)
			d810 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r148}
			ctx.BindReg(r148, &d810)
		}
		if d810.Loc == scm.LocReg && d804.Loc == scm.LocReg && d810.Reg == d804.Reg {
			ctx.TransferReg(d804.Reg)
			d804.Loc = scm.LocNone
		}
		ctx.FreeDesc(&d804)
		ctx.FreeDesc(&d809)
		ctx.ReclaimUntrackedRegs()
		d811 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(64)}
		ctx.EnsureDesc(&d797)
		ctx.EnsureDescsTogether(&d811, &d797)
		if d811.Loc == scm.LocImm && d797.Loc == scm.LocImm {
			d812 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(d811.Imm.Int() - d797.Imm.Int())}
		} else if d797.Loc == scm.LocImm && d797.Imm.Int() == 0 {
			ctx.EnsureDesc(&d811)
			r149 := ctx.AllocRegExcept(d811.Reg)
			ctx.EmitMovRegReg(r149, d811.Reg)
			d812 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r149}
			ctx.BindReg(r149, &d812)
		} else if d811.Loc == scm.LocImm {
			ctx.EnsureDesc(&d797)
			scratch := ctx.AllocRegExcept(d797.Reg)
			ctx.EmitMovRegImm64(scratch, uint64(d811.Imm.Int()))
			ctx.EmitIntBinary(scm.JITIntSub, 64, scratch, &d797)
			d812 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d812)
		} else if d797.Loc == scm.LocImm {
			ctx.EnsureDesc(&d811)
			scratch := ctx.AllocRegExcept(d811.Reg)
			ctx.EmitMovRegReg(scratch, d811.Reg)
			ctx.EmitIntBinaryImm(scm.JITIntSub, 64, scratch, d797.Imm.Int())
			d812 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d812)
		} else {
			ctx.EnsureDesc(&d811)
			ctx.SyncDesc(&d797)
			r150 := ctx.AllocRegExcept(d811.Reg, d797.Reg)
			ctx.EmitMovRegReg(r150, d811.Reg)
			ctx.EmitIntBinary(scm.JITIntSub, 64, r150, &d797)
			d812 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r150}
			ctx.BindReg(r150, &d812)
		}
		if d812.Loc == scm.LocReg && d811.Loc == scm.LocReg && d812.Reg == d811.Reg {
			ctx.TransferReg(d811.Reg)
			d811.Loc = scm.LocNone
		}
		ctx.FreeDesc(&d797)
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d810)
		ctx.EnsureDesc(&d812)
		ctx.EnsureDescsTogether(&d810, &d812)
		if d810.Loc == scm.LocImm && d812.Loc == scm.LocImm {
			d813 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(int64(uint64(d810.Imm.Int()) >> uint64(d812.Imm.Int())))}
		} else if d812.Loc == scm.LocImm {
			r151 := ctx.AllocRegExcept(d810.Reg)
			ctx.EmitMovRegReg(r151, d810.Reg)
			ctx.EmitShrRegImm8(r151, uint8(d812.Imm.Int()))
			d813 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r151}
			ctx.BindReg(r151, &d813)
		} else {
			shiftSrc := d810.Reg
			r152 := ctx.AllocRegExcept(d810.Reg, d812.Reg)
			ctx.EmitMovRegReg(r152, d810.Reg)
			shiftSrc = r152
			ctx.EmitShiftRight(shiftSrc, d812.Reg, false)
			d813 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: shiftSrc}
			ctx.BindReg(shiftSrc, &d813)
		}
		if d813.Loc == scm.LocReg && d810.Loc == scm.LocReg && d813.Reg == d810.Reg {
			ctx.TransferReg(d810.Reg)
			d810.Loc = scm.LocNone
		}
		ctx.FreeDesc(&d810)
		ctx.FreeDesc(&d812)
		ctx.ReclaimUntrackedRegs()
		ctx.EnsureDesc(&d813)
		ctx.EnsureDesc(&d813)
		ctx.EnsureDesc(&d813)
		if d813.Loc == scm.LocImm {
			d814 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(int64(int64(uint64(d813.Imm.Int()))))}
		} else {
			r153 := ctx.AllocReg()
			ctx.EmitMovRegReg(r153, d813.Reg)
			d814 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r153}
			ctx.BindReg(r153, &d814)
		}
		ctx.FreeDesc(&d813)
		if thisptr.Loc == scm.LocImm {
			fieldAddr := uintptr(thisptr.Imm.Int()) + unsafe.Offsetof((*StorageSeq)(nil).recordId) + 56
			val := *(*int64)(unsafe.Pointer(fieldAddr))
			d815 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(val)}
		} else {
			off := int32(unsafe.Offsetof((*StorageSeq)(nil).recordId) + 56)
			r154 := ctx.AllocReg()
			ctx.EmitMovRegMem(r154, thisptr.Reg, off)
			d815 = scm.JITValueDesc{Loc: scm.LocReg, Reg: r154}
			ctx.BindReg(r154, &d815)
		}
		ctx.EnsureDesc(&d814)
		ctx.EnsureDesc(&d815)
		ctx.EnsureDescsTogether(&d814, &d815)
		if d814.Loc == scm.LocImm && d815.Loc == scm.LocImm {
			d816 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(d814.Imm.Int() + d815.Imm.Int())}
		} else if d815.Loc == scm.LocImm && d815.Imm.Int() == 0 {
			ctx.EnsureDesc(&d814)
			r155 := ctx.AllocRegExcept(d814.Reg)
			ctx.EmitMovRegReg(r155, d814.Reg)
			d816 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r155}
			ctx.BindReg(r155, &d816)
		} else if d814.Loc == scm.LocImm && d814.Imm.Int() == 0 {
			ctx.EnsureDesc(&d815)
			d816 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: d815.Reg}
			ctx.BindReg(d815.Reg, &d816)
		} else if d814.Loc == scm.LocImm {
			ctx.EnsureDesc(&d815)
			scratch := ctx.AllocRegExcept(d815.Reg)
			ctx.EmitMovRegReg(scratch, d815.Reg)
			ctx.EmitIntBinaryImm(scm.JITIntAdd, 64, scratch, d814.Imm.Int())
			d816 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d816)
		} else if d815.Loc == scm.LocImm {
			ctx.EnsureDesc(&d814)
			scratch := ctx.AllocRegExcept(d814.Reg)
			ctx.EmitMovRegReg(scratch, d814.Reg)
			ctx.EmitIntBinaryImm(scm.JITIntAdd, 64, scratch, d815.Imm.Int())
			d816 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d816)
		} else {
			ctx.EnsureDesc(&d814)
			ctx.SyncDesc(&d815)
			r156 := ctx.AllocRegExcept(d814.Reg, d815.Reg)
			ctx.EmitMovRegReg(r156, d814.Reg)
			ctx.EmitIntBinary(scm.JITIntAdd, 64, r156, &d815)
			d816 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r156}
			ctx.BindReg(r156, &d816)
		}
		if d816.Loc == scm.LocReg && d814.Loc == scm.LocReg && d816.Reg == d814.Reg {
			ctx.TransferReg(d814.Reg)
			d814.Loc = scm.LocNone
		}
		ctx.FreeDesc(&d814)
		ctx.FreeDesc(&d815)
		ctx.EnsureDesc(&idxInt)
		ctx.EnsureDesc(&idxInt)
		ctx.EnsureDesc(&idxInt)
		ctx.EnsureDesc(&d816)
		ctx.EnsureDescsTogether(&idxInt, &d816)
		if idxInt.Loc == scm.LocImm && d816.Loc == scm.LocImm {
			d818 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(idxInt.Imm.Int() - d816.Imm.Int())}
		} else if d816.Loc == scm.LocImm && d816.Imm.Int() == 0 {
			ctx.EnsureDesc(&idxInt)
			r157 := ctx.AllocRegExcept(idxInt.Reg)
			ctx.EmitMovRegReg(r157, idxInt.Reg)
			d818 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r157}
			ctx.BindReg(r157, &d818)
		} else if idxInt.Loc == scm.LocImm {
			ctx.EnsureDesc(&d816)
			scratch := ctx.AllocRegExcept(d816.Reg)
			ctx.EmitMovRegImm64(scratch, uint64(idxInt.Imm.Int()))
			ctx.EmitIntBinary(scm.JITIntSub, 64, scratch, &d816)
			d818 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d818)
		} else if d816.Loc == scm.LocImm {
			ctx.EnsureDesc(&idxInt)
			scratch := ctx.AllocRegExcept(idxInt.Reg)
			ctx.EmitMovRegReg(scratch, idxInt.Reg)
			ctx.EmitIntBinaryImm(scm.JITIntSub, 64, scratch, d816.Imm.Int())
			d818 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d818)
		} else {
			ctx.EnsureDesc(&idxInt)
			ctx.SyncDesc(&d816)
			r158 := ctx.AllocRegExcept(idxInt.Reg, d816.Reg)
			ctx.EmitMovRegReg(r158, idxInt.Reg)
			ctx.EmitIntBinary(scm.JITIntSub, 64, r158, &d816)
			d818 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r158}
			ctx.BindReg(r158, &d818)
		}
		if d818.Loc == scm.LocReg && idxInt.Loc == scm.LocReg && d818.Reg == idxInt.Reg {
			ctx.TransferReg(idxInt.Reg)
			idxInt.Loc = scm.LocNone
		}
		ctx.FreeDesc(&idxInt)
		ctx.FreeDesc(&d816)
		ctx.EnsureDesc(&d818)
		ctx.EnsureDesc(&d794)
		ctx.EnsureDescsTogether(&d818, &d794)
		if d818.Loc == scm.LocImm && d794.Loc == scm.LocImm {
			d819 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(d818.Imm.Int() * d794.Imm.Int())}
		} else if d818.Loc == scm.LocImm {
			ctx.EnsureDesc(&d794)
			scratch := ctx.AllocRegExcept(d794.Reg)
			ctx.EmitMovRegReg(scratch, d794.Reg)
			ctx.EmitIntBinaryImm(scm.JITIntMul, 64, scratch, d818.Imm.Int())
			d819 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d819)
		} else if d794.Loc == scm.LocImm {
			ctx.EnsureDesc(&d818)
			scratch := ctx.AllocRegExcept(d818.Reg)
			ctx.EmitMovRegReg(scratch, d818.Reg)
			ctx.EmitIntBinaryImm(scm.JITIntMul, 64, scratch, d794.Imm.Int())
			d819 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d819)
		} else {
			ctx.EnsureDesc(&d818)
			ctx.SyncDesc(&d794)
			r159 := ctx.AllocRegExcept(d818.Reg, d794.Reg)
			ctx.EmitMovRegReg(r159, d818.Reg)
			ctx.EmitIntBinary(scm.JITIntMul, 64, r159, &d794)
			d819 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r159}
			ctx.BindReg(r159, &d819)
		}
		if d819.Loc == scm.LocReg && d818.Loc == scm.LocReg && d819.Reg == d818.Reg {
			ctx.TransferReg(d818.Reg)
			d818.Loc = scm.LocNone
		}
		ctx.FreeDesc(&d818)
		ctx.FreeDesc(&d794)
		ctx.EnsureDesc(&d772)
		resultTarget820 := false
		_ = resultTarget820
		ctx.EnsureDesc(&d819)
		ctx.EnsureDescsTogether(&d772, &d819)
		if d772.Loc == scm.LocImm && d819.Loc == scm.LocImm {
			d821 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(d772.Imm.Int() + d819.Imm.Int())}
		} else if d819.Loc == scm.LocImm && d819.Imm.Int() == 0 {
			ctx.EnsureDesc(&d772)
			var r160 scm.Reg
			if result.Loc == scm.LocRegPair && result.Reg2 != d772.Reg {
				r160 = result.Reg2
				resultTarget820 = true
			} else {
				r160 = ctx.AllocRegExcept(d772.Reg)
			}
			ctx.EmitMovRegReg(r160, d772.Reg)
			d821 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r160}
			ctx.BindReg(r160, &d821)
		} else if d772.Loc == scm.LocImm && d772.Imm.Int() == 0 {
			ctx.EnsureDesc(&d819)
			d821 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: d819.Reg}
			ctx.BindReg(d819.Reg, &d821)
		} else if d772.Loc == scm.LocImm {
			ctx.EnsureDesc(&d819)
			var scratch scm.Reg
			if result.Loc == scm.LocRegPair && result.Reg2 != d819.Reg {
				scratch = result.Reg2
				resultTarget820 = true
			} else {
				scratch = ctx.AllocRegExcept(d819.Reg)
			}
			ctx.EmitMovRegReg(scratch, d819.Reg)
			ctx.EmitIntBinaryImm(scm.JITIntAdd, 64, scratch, d772.Imm.Int())
			d821 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d821)
		} else if d819.Loc == scm.LocImm {
			ctx.EnsureDesc(&d772)
			var scratch scm.Reg
			if result.Loc == scm.LocRegPair && result.Reg2 != d772.Reg {
				scratch = result.Reg2
				resultTarget820 = true
			} else {
				scratch = ctx.AllocRegExcept(d772.Reg)
			}
			ctx.EmitMovRegReg(scratch, d772.Reg)
			ctx.EmitIntBinaryImm(scm.JITIntAdd, 64, scratch, d819.Imm.Int())
			d821 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: scratch}
			ctx.BindReg(scratch, &d821)
		} else {
			ctx.EnsureDesc(&d772)
			ctx.SyncDesc(&d819)
			var r161 scm.Reg
			if result.Loc == scm.LocRegPair && result.Reg2 != d772.Reg && result.Reg2 != d819.Reg {
				r161 = result.Reg2
				resultTarget820 = true
			} else {
				r161 = ctx.AllocRegExcept(d772.Reg, d819.Reg)
			}
			ctx.EmitMovRegReg(r161, d772.Reg)
			ctx.EmitIntBinary(scm.JITIntAdd, 64, r161, &d819)
			d821 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r161}
			ctx.BindReg(r161, &d821)
		}
		if d821.Loc == scm.LocReg && d772.Loc == scm.LocReg && d821.Reg == d772.Reg {
			ctx.TransferReg(d772.Reg)
			d772.Loc = scm.LocNone
		}
		if resultTarget820 && d821.Loc == scm.LocReg {
			ctx.BindReg(result.Reg2, &result)
		}
		ctx.FreeDesc(&d772)
		ctx.FreeDesc(&d819)
		ctx.EnsureDesc(&d821)
		d822 = result
		ctx.EnsureDesc(&d821)
		ctx.EmitMakeInt(d822, d821)
		if d821.Loc == scm.LocReg {
			ctx.FreeReg(d821.Reg)
		}
		ctx.EmitJmp(lbl0)
		return result
	}
	bbs[15].Render = func() scm.JITValueDesc {
		if bbs[15].Rendered {
			ctx.EmitJmp(lbl16)
			return result
		}
		bbs[15].Rendered = true
		ctx.FlushRegisterMoves()
		bbpos_0_15 = int32(uintptr(ctx.Ptr) - uintptr(ctx.Start))
		ctx.MarkLabel(lbl16)
		ctx.ResolveFixups()
		d5 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(0)}
		if phiHomeOK2 {
			d6 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r0, ID: 0}
		} else {
			d6 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(16)}
		}
		if phiHomeOK3 {
			d7 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r1, ID: 0}
		} else {
			d7 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(32)}
		}
		if phiHomeOK4 {
			d8 = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: r2, ID: 0}
		} else {
			d8 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(48)}
		}
		d9 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(64)}
		d10 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(80)}
		d11 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(96)}
		d12 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(112)}
		d13 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(128)}
		d14 = scm.JITValueDesc{Loc: scm.LocStack, Type: scm.TagInt, StackOff: int32(phiBase0) + int32(144)}
		idxInt = storageIdxIntHome
		ctx.ReclaimUntrackedRegs()
		if thisptr.Loc == scm.LocImm {
			fieldAddr := uintptr(thisptr.Imm.Int()) + unsafe.Offsetof((*StorageSeq)(nil).start) + 88
			val := *(*uint64)(unsafe.Pointer(fieldAddr))
			d823 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(int64(val))}
		} else {
			off := int32(unsafe.Offsetof((*StorageSeq)(nil).start) + 88)
			r162 := ctx.AllocReg()
			ctx.EmitMovRegMem(r162, thisptr.Reg, off)
			d823 = scm.JITValueDesc{Loc: scm.LocReg, Reg: r162}
			ctx.BindReg(r162, &d823)
		}
		ctx.EnsureDesc(&d70)
		ctx.EnsureDesc(&d823)
		ctx.EnsureDescsTogether(&d70, &d823)
		if d70.Loc == scm.LocImm && d823.Loc == scm.LocImm {
			d824 = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagBool, Imm: scm.NewBool(uint64(d70.Imm.Int()) == uint64(d823.Imm.Int()))}
		} else if d823.Loc == scm.LocImm {
			r163 := ctx.AllocRegExcept(d70.Reg)
			if d823.Imm.Int() >= -2147483648 && d823.Imm.Int() <= 2147483647 {
				ctx.EmitCmpRegImm32(d70.Reg, int32(d823.Imm.Int()))
			} else {
				ctx.EmitMovRegImm64(ctx.ScratchReg, uint64(d823.Imm.Int()))
				ctx.EmitCmpInt64(d70.Reg, ctx.ScratchReg)
			}
			d824 = scm.JITValueDesc{Loc: scm.LocFlags, Type: scm.TagBool, Reg: r163, Condition: scm.CondEqual}
			ctx.BindReg(r163, &d824)
		} else if d70.Loc == scm.LocImm {
			r164 := ctx.AllocReg()
			ctx.EmitMovRegImm64(ctx.ScratchReg, uint64(d70.Imm.Int()))
			ctx.EmitCmpInt64(ctx.ScratchReg, d823.Reg)
			d824 = scm.JITValueDesc{Loc: scm.LocFlags, Type: scm.TagBool, Reg: r164, Condition: scm.CondEqual}
			ctx.BindReg(r164, &d824)
		} else {
			r165 := ctx.AllocRegExcept(d70.Reg)
			ctx.EmitCmpInt64(d70.Reg, d823.Reg)
			d824 = scm.JITValueDesc{Loc: scm.LocFlags, Type: scm.TagBool, Reg: r165, Condition: scm.CondEqual}
			ctx.BindReg(r165, &d824)
		}
		ctx.FreeDesc(&d823)
		d825 = d824
		ctx.SyncDesc(&d825)
		if d825.Loc != scm.LocImm && d825.Loc != scm.LocFlags {
			panic("jit: fused If condition is neither scm.LocImm nor scm.LocFlags")
		}
		if d825.Loc == scm.LocImm {
			if d825.Imm.Bool() {
				return bbs[13].Render()
			}
			return bbs[14].Render()
		}
		ctx.EmitJump(d825.Condition, lbl14)
		if bbs[14].Rendered {
			ctx.EmitJmp(lbl15)
		}
		ctx.FreeDesc(&d824)
		ctx.FlushRegisterMoves()
		if !bbs[14].Rendered {
			snap826 := d5
			snap827 := d6
			snap828 := d7
			snap829 := d8
			snap830 := d9
			snap831 := d10
			snap832 := d11
			snap833 := d12
			snap834 := d13
			snap835 := d14
			snap836 := d15
			snap837 := d16
			snap838 := d17
			snap839 := d46
			snap840 := d47
			snap841 := d48
			snap842 := d49
			snap843 := d50
			snap844 := d51
			snap845 := d52
			snap846 := d53
			snap847 := d54
			snap848 := d55
			snap849 := d56
			snap850 := d57
			snap851 := d58
			snap852 := d59
			snap853 := d60
			snap854 := d61
			snap855 := d62
			snap856 := d63
			snap857 := d64
			snap858 := d65
			snap859 := d66
			snap860 := d67
			snap861 := d68
			snap862 := d69
			snap863 := d70
			snap864 := d71
			snap865 := d72
			snap866 := d114
			snap867 := d115
			snap868 := d116
			snap869 := d117
			snap870 := d118
			snap871 := d119
			snap872 := d120
			snap873 := d121
			snap874 := d122
			snap875 := d123
			snap876 := d124
			snap877 := d125
			snap878 := d126
			snap879 := d127
			snap880 := d128
			snap881 := d129
			snap882 := d130
			snap883 := d131
			snap884 := d132
			snap885 := d133
			snap886 := d134
			snap887 := d135
			snap888 := d136
			snap889 := d137
			snap890 := d138
			snap891 := d205
			snap892 := d206
			snap893 := d207
			snap894 := d208
			snap895 := d209
			snap896 := d210
			snap897 := d211
			snap898 := d212
			snap899 := d213
			snap900 := d214
			snap901 := d215
			snap902 := d293
			snap903 := d294
			snap904 := d374
			snap905 := d375
			snap906 := d376
			snap907 := d377
			snap908 := d378
			snap909 := d379
			snap910 := d380
			snap911 := d381
			snap912 := d382
			snap913 := d383
			snap914 := d384
			snap915 := d385
			snap916 := d386
			snap917 := d387
			snap918 := d388
			snap919 := d389
			snap920 := d390
			snap921 := d391
			snap922 := d392
			snap923 := d393
			snap924 := d394
			snap925 := d395
			snap926 := d396
			snap927 := d397
			snap928 := d398
			snap929 := d399
			snap930 := d400
			snap931 := d401
			snap932 := d402
			snap933 := d403
			snap934 := d513
			snap935 := d514
			snap936 := d515
			snap937 := d516
			snap938 := d517
			snap939 := d518
			snap940 := d519
			snap941 := d636
			snap942 := d637
			snap943 := d756
			snap944 := d757
			snap945 := d758
			snap946 := d759
			snap947 := d760
			snap948 := d761
			snap949 := d762
			snap950 := d763
			snap951 := d764
			snap952 := d765
			snap953 := d766
			snap954 := d767
			snap955 := d768
			snap956 := d769
			snap957 := d770
			snap958 := d771
			snap959 := d772
			snap960 := d773
			snap961 := d774
			snap962 := d775
			snap963 := d776
			snap964 := d777
			snap965 := d778
			snap966 := d779
			snap967 := d780
			snap968 := d781
			snap969 := d782
			snap970 := d783
			snap971 := d784
			snap972 := d785
			snap973 := d786
			snap974 := d787
			snap975 := d788
			snap976 := d789
			snap977 := d790
			snap978 := d791
			snap979 := d792
			snap980 := d793
			snap981 := d794
			snap982 := d795
			snap983 := d796
			snap984 := d797
			snap985 := d798
			snap986 := d799
			snap987 := d800
			snap988 := d801
			snap989 := d802
			snap990 := d803
			snap991 := d804
			snap992 := d805
			snap993 := d806
			snap994 := d807
			snap995 := d808
			snap996 := d809
			snap997 := d810
			snap998 := d811
			snap999 := d812
			snap1000 := d813
			snap1001 := d814
			snap1002 := d815
			snap1003 := d816
			snap1004 := d817
			snap1005 := d818
			snap1006 := d819
			snap1007 := d821
			snap1008 := d822
			snap1009 := d823
			snap1010 := d824
			snap1011 := d825
			alloc1012 := ctx.SnapshotAllocState()
			bbs[14].Render()
			ctx.RestoreAllocState(alloc1012)
			d5 = snap826
			d6 = snap827
			d7 = snap828
			d8 = snap829
			d9 = snap830
			d10 = snap831
			d11 = snap832
			d12 = snap833
			d13 = snap834
			d14 = snap835
			d15 = snap836
			d16 = snap837
			d17 = snap838
			d46 = snap839
			d47 = snap840
			d48 = snap841
			d49 = snap842
			d50 = snap843
			d51 = snap844
			d52 = snap845
			d53 = snap846
			d54 = snap847
			d55 = snap848
			d56 = snap849
			d57 = snap850
			d58 = snap851
			d59 = snap852
			d60 = snap853
			d61 = snap854
			d62 = snap855
			d63 = snap856
			d64 = snap857
			d65 = snap858
			d66 = snap859
			d67 = snap860
			d68 = snap861
			d69 = snap862
			d70 = snap863
			d71 = snap864
			d72 = snap865
			d114 = snap866
			d115 = snap867
			d116 = snap868
			d117 = snap869
			d118 = snap870
			d119 = snap871
			d120 = snap872
			d121 = snap873
			d122 = snap874
			d123 = snap875
			d124 = snap876
			d125 = snap877
			d126 = snap878
			d127 = snap879
			d128 = snap880
			d129 = snap881
			d130 = snap882
			d131 = snap883
			d132 = snap884
			d133 = snap885
			d134 = snap886
			d135 = snap887
			d136 = snap888
			d137 = snap889
			d138 = snap890
			d205 = snap891
			d206 = snap892
			d207 = snap893
			d208 = snap894
			d209 = snap895
			d210 = snap896
			d211 = snap897
			d212 = snap898
			d213 = snap899
			d214 = snap900
			d215 = snap901
			d293 = snap902
			d294 = snap903
			d374 = snap904
			d375 = snap905
			d376 = snap906
			d377 = snap907
			d378 = snap908
			d379 = snap909
			d380 = snap910
			d381 = snap911
			d382 = snap912
			d383 = snap913
			d384 = snap914
			d385 = snap915
			d386 = snap916
			d387 = snap917
			d388 = snap918
			d389 = snap919
			d390 = snap920
			d391 = snap921
			d392 = snap922
			d393 = snap923
			d394 = snap924
			d395 = snap925
			d396 = snap926
			d397 = snap927
			d398 = snap928
			d399 = snap929
			d400 = snap930
			d401 = snap931
			d402 = snap932
			d403 = snap933
			d513 = snap934
			d514 = snap935
			d515 = snap936
			d516 = snap937
			d517 = snap938
			d518 = snap939
			d519 = snap940
			d636 = snap941
			d637 = snap942
			d756 = snap943
			d757 = snap944
			d758 = snap945
			d759 = snap946
			d760 = snap947
			d761 = snap948
			d762 = snap949
			d763 = snap950
			d764 = snap951
			d765 = snap952
			d766 = snap953
			d767 = snap954
			d768 = snap955
			d769 = snap956
			d770 = snap957
			d771 = snap958
			d772 = snap959
			d773 = snap960
			d774 = snap961
			d775 = snap962
			d776 = snap963
			d777 = snap964
			d778 = snap965
			d779 = snap966
			d780 = snap967
			d781 = snap968
			d782 = snap969
			d783 = snap970
			d784 = snap971
			d785 = snap972
			d786 = snap973
			d787 = snap974
			d788 = snap975
			d789 = snap976
			d790 = snap977
			d791 = snap978
			d792 = snap979
			d793 = snap980
			d794 = snap981
			d795 = snap982
			d796 = snap983
			d797 = snap984
			d798 = snap985
			d799 = snap986
			d800 = snap987
			d801 = snap988
			d802 = snap989
			d803 = snap990
			d804 = snap991
			d805 = snap992
			d806 = snap993
			d807 = snap994
			d808 = snap995
			d809 = snap996
			d810 = snap997
			d811 = snap998
			d812 = snap999
			d813 = snap1000
			d814 = snap1001
			d815 = snap1002
			d816 = snap1003
			d817 = snap1004
			d818 = snap1005
			d819 = snap1006
			d821 = snap1007
			d822 = snap1008
			d823 = snap1009
			d824 = snap1010
			d825 = snap1011
		}
		if !bbs[13].Rendered {
			return bbs[13].Render()
		}
		return result
		return result
	}
	_ = bbs[0].Render()
	ctx.MarkLabel(lbl0)
	ctx.ResolveFixups()
	if resultRegsProtected {
		ctx.UnprotectReg(result.Reg2)
		ctx.UnprotectReg(result.Reg)
	}
	if storageInputsProtected {
		ctx.UnprotectDescRegisters(&storageIdxIntHome)
	}
	ctx.EndStandaloneFrame(standaloneFrame)
	return result
}

func (s *StorageSeq) Serialize(f io.Writer) {
	binary.Write(f, binary.LittleEndian, uint8(11))                // 11 = StorageSeq
	binary.Write(f, binary.LittleEndian, uint8(storageSeqVersion)) // version byte (was '1' in legacy)
	var pad [6]byte
	f.Write(pad[:]) // remaining alignment padding (was "234567")
	binary.Write(f, binary.LittleEndian, uint64(s.count))
	binary.Write(f, binary.LittleEndian, uint64(s.seqCount))
	s.recordId.Serialize(f)
	s.start.Serialize(f)
	s.stride.Serialize(f)
}

func (s *StorageSeq) Deserialize(f io.Reader) uint {
	var version uint8
	binary.Read(f, binary.LittleEndian, &version)
	var pad [6]byte
	readStorageBytes(f, pad[:])
	switch version {
	case 0, '1': // '1'=49: legacy pre-versioning dummy byte; treat as v0
		return s.deserializeSeqV0(f)
	default:
		panic(fmt.Sprintf("StorageSeq: unknown version %d", version))
	}
}

func (s *StorageSeq) deserializeSeqV0(f io.Reader) uint {
	var l uint64
	binary.Read(f, binary.LittleEndian, &l)
	s.count = uint(l)
	var sc uint64
	binary.Read(f, binary.LittleEndian, &sc)
	s.seqCount = uint32(sc)
	s.recordId.DeserializeEx(f, true)
	s.start.DeserializeEx(f, true)
	s.stride.DeserializeEx(f, true)
	return uint(l)
}

func (s *StorageSeq) GetCachedReader(hints ColumnReadHints) ColumnReader {
	return s.storageJITFunctions.reader(s)
}

func (s *StorageSeq) GetValue(i uint32) scm.Scmer {
	// bisect to the correct index where to find (lowest idx to find our sequence)
	min := uint32(0)
	if s.seqCount > 1 {
		pivot := uint32(s.lastValue.Load()) // atomic pivot cache for concurrent access
		max := s.seqCount - 1
		for {
			recid := int64(s.recordId.GetValueUInt(pivot)) + s.recordId.offset
			if i < uint32(recid) {
				max = pivot - 1
				pivot--
			} else {
				min = pivot
				pivot++
			}
			if min == max {
				break // we found the sequence for i
			}

			// also read the next neighbour (we are in the cache line anyway and we achieve O(1) in case the same sequence is read again!)
			recid = int64(s.recordId.GetValueUInt(pivot)) + s.recordId.offset
			if i < uint32(recid) {
				max = pivot - 1
			} else {
				min = pivot
			}
			if min == max {
				break // we found the sequence for i
			}
			pivot = (min + max) / 2
		}

		// remember match for next time
		s.lastValue.Store(int64(min))
	}

	var value, stride int64
	startRaw := s.start.GetValueUInt(min)
	if s.start.hasNull && startRaw == s.start.null {
		return scm.NewNil()
	}
	value = int64(startRaw) + s.start.offset
	stride = int64(s.stride.GetValueUInt(min)) + s.stride.offset
	recid := int64(s.recordId.GetValueUInt(min)) + s.recordId.offset
	return scm.NewInt(value + (int64(i)-recid)*stride)

}

// findSegment does the same bisection as GetValue but as a plain local
// search that never touches the shared s.lastValue atomic pivot cache.
// GetValue's cache is a single field on the struct, so concurrent goroutines
// doing bulk sequential reads over the same column would otherwise thrash
// each other's cached pivot; the bulk paths below seed their own local walk
// once and then advance it purely with local state.
func (s *StorageSeq) findSegment(i uint32) uint32 {
	var min, max uint32 = 0, s.seqCount - 1
	for min < max {
		pivot := (min + max + 1) / 2
		recid := int64(s.recordId.GetValueUInt(pivot)) + s.recordId.offset
		if uint32(recid) <= i {
			min = pivot
		} else {
			max = pivot - 1
		}
	}
	return min
}

// segmentAt reads the (recordId, isNil, start, stride) tuple for segment
// seg. Called once per segment touched, not once per row.
func (s *StorageSeq) segmentAt(seg uint32) (recordId int64, isNil bool, start int64, stride int64) {
	recordId = int64(s.recordId.GetValueUInt(seg)) + s.recordId.offset
	startRaw := s.start.GetValueUInt(seg)
	if s.start.hasNull && startRaw == s.start.null {
		isNil = true
		return
	}
	start = int64(startRaw) + s.start.offset
	stride = int64(s.stride.GetValueUInt(seg)) + s.stride.offset
	return
}

func (s *StorageSeq) segmentEnd(seg uint32) int64 {
	if seg+1 < s.seqCount {
		return int64(s.recordId.GetValueUInt(seg+1)) + s.recordId.offset
	}
	return int64(s.count)
}

// GetValueRange reads count consecutive rows starting at recid. It seeds the
// segment cursor with one local binary search and then walks forward: each
// arithmetic-sequence segment is read as start+delta*stride incrementally
// (a running add, no per-row multiply or search), and a nil segment fills
// its whole span directly.
//
//jitgen:control-flow-stable recid count target/1 stride
func (s *StorageSeq) GetValueRange(recid uint32, count uint32, target []scm.Scmer, stride int) {
	if stride <= 0 {
		stride = 1
	}
	if count == 0 {
		return
	}
	seg := s.findSegment(recid)
	segRecordId, isNil, segStart, segStride := s.segmentAt(seg)
	nextRecordId := s.segmentEnd(seg)
	curVal := segStart + (int64(recid)-segRecordId)*segStride

	idx := 0
	for k := uint32(0); k < count; k++ {
		i := int64(recid) + int64(k)
		if i >= nextRecordId {
			seg++
			segRecordId, isNil, segStart, segStride = s.segmentAt(seg)
			nextRecordId = s.segmentEnd(seg)
			curVal = segStart + (i-segRecordId)*segStride
		}
		if isNil {
			target[idx] = scm.NewNil()
		} else {
			target[idx] = scm.NewInt(curVal)
			curVal += segStride
		}
		idx += stride
	}
}

// GetValueMulti gathers arbitrary recids. When the batch is ascending (the
// common case for an index-probe or range-scan batch), it walks the segment
// cursor forward exactly like GetValueRange, recomputing the value with one
// multiply per row (deltas between requested recids aren't necessarily 1)
// but still only touching each crossed segment's recordId/start/stride once.
// A genuinely unordered batch falls back to a fresh local findSegment per
// row — still O(log seqCount) per row like GetValue, but without the shared
// atomic pivot-cache contention.
//
//jitgen:control-flow-stable recids/2 target/1 stride
func (s *StorageSeq) GetValueMulti(recids []uint32, target []scm.Scmer, stride int) {
	if stride <= 0 {
		stride = 1
	}
	n := len(recids)
	if n == 0 {
		return
	}
	ascending := true
	for k := 1; k < n; k++ {
		if recids[k] < recids[k-1] {
			ascending = false
			break
		}
	}

	idx := 0
	if ascending {
		seg := s.findSegment(recids[0])
		segRecordId, isNil, segStart, segStride := s.segmentAt(seg)
		nextRecordId := s.segmentEnd(seg)
		// Keep one explicit induction variable across the nested segment walk;
		// the range form introduces a second copied-element phi with no benefit.
		for k := 0; k < n; k++ {
			recid := recids[k]
			i := int64(recid)
			for i >= nextRecordId {
				seg++
				segRecordId, isNil, segStart, segStride = s.segmentAt(seg)
				nextRecordId = s.segmentEnd(seg)
			}
			if isNil {
				target[idx] = scm.NewNil()
			} else {
				target[idx] = scm.NewInt(segStart + (i-segRecordId)*segStride)
			}
			idx += stride
		}
		return
	}

	for k := 0; k < n; k++ {
		recid := recids[k]
		seg := s.findSegment(recid)
		segRecordId, isNil, segStart, segStride := s.segmentAt(seg)
		if isNil {
			target[idx] = scm.NewNil()
		} else {
			target[idx] = scm.NewInt(segStart + (int64(recid)-segRecordId)*segStride)
		}
		idx += stride
	}
}

func (s *StorageSeq) prepare() {
	// set up scan
	s.recordId.prepare()
	s.start.prepare()
	s.stride.prepare()
}
func (s *StorageSeq) scan(i uint32, value scm.Scmer) {
	if value.IsNil() {
		// nil (stride is 0)
		if i == 0 {
			s.lastValueNil = true
			s.seqCount = s.seqCount + 1
			s.recordId.scan(s.seqCount-1, scm.NewInt(int64(i)))
			s.start.scan(s.seqCount-1, scm.NewNil())
			s.stride.scan(s.seqCount-1, scm.NewInt(0))
		} else if s.lastValueNil {
			// sequence stays the same
		} else {
			// start nil
			s.lastValueNil = true
			s.seqCount = s.seqCount + 1
			s.recordId.scan(s.seqCount-1, scm.NewInt(int64(i)))
			s.start.scan(s.seqCount-1, scm.NewNil())
			s.stride.scan(s.seqCount-1, scm.NewInt(0))
		}
	} else {
		// integer
		v := value.Int()
		// A value after NULL must start a fresh numeric segment.
		if !s.lastValueNil && s.lastValueFirst {
			// learn stride from second value
			s.lastValueFirst = false
			s.lastStride = v - s.lastValue.Load()
			s.lastValue.Store(v)
			s.stride.scan(s.seqCount-1, scm.NewInt(s.lastStride))
		} else if !s.lastValueNil && i != 0 && v == s.lastValue.Load()+s.lastStride {
			// sequence stays the same
			s.lastValue.Store(v)
		} else {
			// restart with new sequence
			s.seqCount = s.seqCount + 1
			s.lastValue.Store(v)
			s.lastValueFirst = true
			s.lastValueNil = false
			s.recordId.scan(s.seqCount-1, scm.NewInt(int64(i)))
			s.start.scan(s.seqCount-1, value)
		}
	}
}
func (s *StorageSeq) init(i uint32) {
	s.recordId.init(s.seqCount)
	s.start.init(s.seqCount)
	s.stride.init(s.seqCount)
	s.lastValue.Store(0)
	s.lastStride = 0
	s.lastValueNil = false
	s.lastValueFirst = false
	s.count = uint(i)
	s.seqCount = 0
}
func (s *StorageSeq) build(i uint32, value scm.Scmer) {
	// store
	if value.IsNil() {
		// nil (stride is 0)
		if i == 0 {
			s.lastValueNil = true
			s.seqCount = s.seqCount + 1
			s.recordId.build(s.seqCount-1, scm.NewInt(int64(i)))
			s.start.build(s.seqCount-1, scm.NewNil())
			s.stride.build(s.seqCount-1, scm.NewInt(0))
		} else if s.lastValueNil {
			// sequence stays the same
		} else {
			// start nil
			s.lastValueNil = true
			s.seqCount = s.seqCount + 1
			s.recordId.build(s.seqCount-1, scm.NewInt(int64(i)))
			s.start.build(s.seqCount-1, scm.NewNil())
			s.stride.build(s.seqCount-1, scm.NewInt(0))
		}
	} else {
		// integer
		v := value.Int()
		// A value after NULL must start a fresh numeric segment.
		if !s.lastValueNil && s.lastValueFirst {
			// learn stride from second value
			s.lastValueFirst = false
			s.lastStride = v - s.lastValue.Load()
			s.lastValue.Store(v)
			s.stride.build(s.seqCount-1, scm.NewInt(s.lastStride))
		} else if !s.lastValueNil && i != 0 && v == s.lastValue.Load()+s.lastStride {
			// sequence stays the same
			s.lastValue.Store(v)
		} else {
			// restart with new sequence
			s.seqCount = s.seqCount + 1
			s.lastValue.Store(v)
			s.lastValueFirst = true
			s.lastValueNil = false
			s.recordId.build(s.seqCount-1, scm.NewInt(int64(i)))
			s.start.build(s.seqCount-1, value)
		}
	}
}
func (s *StorageSeq) finish() {
	s.recordId.finish()
	s.start.finish()
	s.stride.finish()
	s.storageJITFunctions.finish(s)

	s.lastValue.Store(int64(s.seqCount / 2)) // initialize pivot cache

	/* debug output of the sequence:
	for i := uint(0); i < s.seqCount; i++ {
		fmt.Println(s.recordId.GetValue(i),":",s.start.GetValue(i),":",s.stride.GetValue(i))
	}*/
}
func (s *StorageSeq) proposeCompression(i uint32) ColumnStorage {
	// dont't propose another pass
	return nil
}

func (s *StorageSeq) DistinctCount() uint { return uint(s.count) }

// BEGIN jitgen prepared Go ABI entries
var jitGoABI_dba147db6180ad70 uint64

func init() {
	jitGoABI_dba147db6180ad70 = scm.GoFuncAddr((*StorageSeq).GetValue)
}
