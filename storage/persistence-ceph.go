//go:build ceph

/*
Copyright (C) 2024-2026  Carl-Philip Hänsch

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

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/carli2/hybridsort"
	"io"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/ceph/go-ceph/rados"
	"github.com/launix-de/memcp/scm"
)

func init() {
	BackendRegistry["ceph"] = func(dbName string, raw json.RawMessage) PersistenceEngine {
		var cfg struct {
			UserName    string `json:"username"`
			ClusterName string `json:"cluster"`
			ConfFile    string `json:"conf_file"`
			Pool        string `json:"pool"`
			Prefix      string `json:"prefix"`
		}
		if err := json.Unmarshal(raw, &cfg); err != nil {
			panic("ceph backend: invalid config: " + err.Error())
		}
		factory := &CephFactory{
			UserName:    cfg.UserName,
			ClusterName: cfg.ClusterName,
			ConfFile:    cfg.ConfFile,
			Pool:        cfg.Pool,
			Prefix:      cfg.Prefix,
		}
		return factory.CreateDatabase(dbName)
	}
}

// Ceph/RADOS layout
//  - schema:   <prefix>/schema.json
//  - column:   <prefix>/<shard>-<colhash>
//  - logs:     <prefix>/<shard>.log.<seg8>
//             segments are append-only, we always write to the last segment.
//
// Rationale:
//  - RADOS does not provide "append" API; but it does allow writes at an offset.
//  - segmenting avoids unbounded single-object growth, and allows quicker replay slicing.

type CephFactory struct {
	// These are intentionally minimal. You can extend with mon host list,
	// conf file path, keyring, etc.
	UserName    string // e.g. "client.admin" or "client.memcp"
	ClusterName string // often "ceph"
	ConfFile    string // optional
	Pool        string // e.g. "memcp"
	Prefix      string // base prefix; per database you can join with schema name
}

func (f *CephFactory) CreateDatabase(schema string) PersistenceEngine {
	pfx := path.Join(strings.TrimSuffix(f.Prefix, "/"), schema)
	return NewCephStorage(f, pfx)
}

type CephStorage struct {
	factory *CephFactory
	prefix  string

	mu     sync.Mutex
	conn   *rados.Conn
	ioctx  *rados.IOContext
	opened bool
}

func NewCephStorage(f *CephFactory, prefix string) *CephStorage {
	return &CephStorage{factory: f, prefix: prefix}
}

func (s *CephStorage) ensureOpen() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.opened {
		return
	}

	conn, err := rados.NewConnWithClusterAndUser(s.factory.ClusterName, s.factory.UserName)
	if err != nil {
		raisePersistenceFailure(s.BackendName(), s.prefix, "backend.open", err)
	}
	if s.factory.ConfFile != "" {
		if err := conn.ReadConfigFile(s.factory.ConfFile); err != nil {
			raisePersistenceFailure(s.BackendName(), s.prefix, "backend.open", err)
		}
	} else {
		// If no conf provided, caller must have CEPH_ARGS/CEPH_CONF env or defaults.
		if err := conn.ReadDefaultConfigFile(); err != nil {
			raisePersistenceFailure(s.BackendName(), s.prefix, "backend.open", err)
		}
	}

	if err := conn.Connect(); err != nil {
		raisePersistenceFailure(s.BackendName(), s.prefix, "backend.open", err)
	}

	ioctx, err := conn.OpenIOContext(s.factory.Pool)
	if err != nil {
		conn.Shutdown()
		raisePersistenceFailure(s.BackendName(), s.prefix, "backend.open", err)
	}

	s.conn = conn
	s.ioctx = ioctx
	s.opened = true
}

func (s *CephStorage) obj(name string) string {
	return path.Join(s.prefix, name)
}

func (s *CephStorage) ReadSchema() []byte {
	s.ensureOpen()
	obj := s.obj("schema.json")
	// First stat to get size
	stat, err := remoteRetryValue(func() (rados.ObjectStat, error) { return s.ioctx.Stat(obj) })
	if err != nil {
		// Keep behavior similar to FileStorage: empty means "not found"
		if errors.Is(err, rados.ErrNotFound) {
			return nil
		}
		raisePersistenceFailure(s.BackendName(), s.prefix, "schema.read", err)
	}
	data := make([]byte, stat.Size)
	n, err := remoteRetryValue(func() (int, error) { return s.ioctx.Read(obj, data, 0) })
	if err != nil {
		raisePersistenceFailure(s.BackendName(), s.prefix, "schema.read", err)
	}
	if uint64(n) != stat.Size {
		raisePersistenceFailure(s.BackendName(), s.prefix, "schema.read", io.ErrUnexpectedEOF)
	}
	return data[:n]
}

func (s *CephStorage) WriteSchema(schema []byte) {
	s.ensureOpen()
	obj := s.obj("schema.json")
	// RADOS full-object overwrite satisfies PersistenceEngine's atomic schema
	// generation contract: readers see the old or complete new object.
	if err := remoteRetry(func() error { return s.ioctx.WriteFull(obj, schema) }); err != nil {
		raisePersistenceFailure(s.BackendName(), s.prefix, "schema.write", err)
	}
}

func (s *CephStorage) ReadColumn(shard string, column string) io.ReadCloser {
	s.ensureOpen()
	obj := s.obj(shard + "-" + ProcessColumnName(column))

	// We implement ReadCloser backed by in-memory buffer.
	// If you want streaming, you'd need chunked reads; for now columns are usually loaded fully anyway.
	stat, err := remoteRetryValue(func() (rados.ObjectStat, error) { return s.ioctx.Stat(obj) })
	if err != nil {
		if !errors.Is(err, rados.ErrNotFound) {
			raisePersistenceFailure(s.BackendName(), s.prefix, "column.read.open", err)
		}
		return ErrorReader{e: err, notFound: errors.Is(err, rados.ErrNotFound)}
	}
	data := make([]byte, stat.Size)
	n, err := remoteRetryValue(func() (int, error) { return s.ioctx.Read(obj, data, 0) })
	if err != nil {
		raisePersistenceFailure(s.BackendName(), s.prefix, "column.read", err)
	}
	if uint64(n) != stat.Size {
		raisePersistenceFailure(s.BackendName(), s.prefix, "column.read", io.ErrUnexpectedEOF)
	}
	return standardPersistenceReader(io.NopCloser(bytes.NewReader(data[:n])), s.BackendName(), s.prefix, "column.read")
}

type cephWriteCloser struct {
	s      *CephStorage
	obj    string
	buf    bytes.Buffer
	closed bool
}

// Abort discards buffered data without publishing a partial remote object.
func (w *cephWriteCloser) Abort() error {
	w.closed = true
	w.buf = bytes.Buffer{}
	return nil
}

func (w *cephWriteCloser) Write(p []byte) (int, error) {
	if w.closed {
		return 0, io.ErrClosedPipe
	}
	return w.buf.Write(p)
}

func (w *cephWriteCloser) Close() error {
	if w.closed {
		return nil
	}
	w.closed = true
	// atomic overwrite
	if err := remoteRetry(func() error { return w.s.ioctx.WriteFull(w.obj, w.buf.Bytes()) }); err != nil {
		raisePersistenceFailure(w.s.BackendName(), w.s.prefix, "object.write", err)
	}
	return nil
}

func (s *CephStorage) WriteColumn(shard string, column string) io.WriteCloser {
	s.ensureOpen()
	obj := s.obj(shard + "-" + ProcessColumnName(column))
	return &cephWriteCloser{s: s, obj: obj}
}

func (s *CephStorage) RemoveColumn(shard string, column string) {
	s.ensureOpen()
	if err := remoteRetry(func() error { return s.ioctx.Delete(s.obj(shard + "-" + ProcessColumnName(column))) }); err != nil && !errors.Is(err, rados.ErrNotFound) {
		raisePersistenceFailure(s.BackendName(), s.prefix, "column.remove", err)
	}
}

func (s *CephStorage) ReadBlob(hash string) io.ReadCloser {
	s.ensureOpen()
	obj := s.obj("blob/" + hash)
	stat, err := remoteRetryValue(func() (rados.ObjectStat, error) { return s.ioctx.Stat(obj) })
	if err != nil {
		if !errors.Is(err, rados.ErrNotFound) {
			raisePersistenceFailure(s.BackendName(), s.prefix, "blob.read.open", err)
		}
		return ErrorReader{e: err, notFound: errors.Is(err, rados.ErrNotFound)}
	}
	data := make([]byte, stat.Size)
	n, err := remoteRetryValue(func() (int, error) { return s.ioctx.Read(obj, data, 0) })
	if err != nil {
		raisePersistenceFailure(s.BackendName(), s.prefix, "blob.read", err)
	}
	if uint64(n) != stat.Size {
		raisePersistenceFailure(s.BackendName(), s.prefix, "blob.read", io.ErrUnexpectedEOF)
	}
	return standardPersistenceReader(io.NopCloser(bytes.NewReader(data[:n])), s.BackendName(), s.prefix, "blob.read")
}

func (s *CephStorage) WriteBlob(hash string) io.WriteCloser {
	s.ensureOpen()
	obj := s.obj("blob/" + hash)
	return &cephWriteCloser{s: s, obj: obj}
}

func (s *CephStorage) DeleteBlob(hash string) {
	s.ensureOpen()
	if err := remoteRetry(func() error { return s.ioctx.Delete(s.obj("blob/" + hash)) }); err != nil && !errors.Is(err, rados.ErrNotFound) {
		raisePersistenceFailure(s.BackendName(), s.prefix, "blob.delete", err)
	}
}

func (s *CephStorage) WalkBlobs(fn func(hash string)) {
	s.ensureOpen()
	blobPrefix := s.prefix + "/blob/"
	iter, err := s.ioctx.Iter()
	if err != nil {
		raisePersistenceFailure(s.BackendName(), s.prefix, "blob.walk", err)
	}
	defer iter.Close()
	for iter.Next() {
		name := iter.Value()
		if !strings.HasPrefix(name, blobPrefix) {
			continue
		}
		fn(strings.TrimPrefix(name, blobPrefix))
	}
	if err := iter.Err(); err != nil {
		raisePersistenceFailure(s.BackendName(), s.prefix, "blob.walk", err)
	}
}

func (s *CephStorage) WalkShardFiles(fn func(name string)) {
	s.ensureOpen()
	pfx := s.prefix + "/"
	blobPfx := pfx + "blob/"
	iter, err := s.ioctx.Iter()
	if err != nil {
		raisePersistenceFailure(s.BackendName(), s.prefix, "shard.walk", err)
	}
	defer iter.Close()
	for iter.Next() {
		obj := iter.Value()
		if !strings.HasPrefix(obj, pfx) {
			continue
		}
		name := strings.TrimPrefix(obj, pfx)
		if name == "schema.json" || name == "schema.json.old" || strings.HasPrefix(obj, blobPfx) {
			continue
		}
		fn(name)
	}
	if err := iter.Err(); err != nil {
		raisePersistenceFailure(s.BackendName(), s.prefix, "shard.walk", err)
	}
}

func (s *CephStorage) ReadShardFile(name string) io.ReadCloser {
	s.ensureOpen()
	obj := s.obj(name)
	stat, err := remoteRetryValue(func() (rados.ObjectStat, error) { return s.ioctx.Stat(obj) })
	if err != nil {
		if !errors.Is(err, rados.ErrNotFound) {
			raisePersistenceFailure(s.BackendName(), s.prefix, "shard.read.open", err)
		}
		return ErrorReader{e: err, notFound: errors.Is(err, rados.ErrNotFound)}
	}
	data := make([]byte, stat.Size)
	n, err := remoteRetryValue(func() (int, error) { return s.ioctx.Read(obj, data, 0) })
	if err != nil {
		raisePersistenceFailure(s.BackendName(), s.prefix, "shard.read", err)
	}
	if uint64(n) != stat.Size {
		raisePersistenceFailure(s.BackendName(), s.prefix, "shard.read", io.ErrUnexpectedEOF)
	}
	return standardPersistenceReader(io.NopCloser(bytes.NewReader(data[:n])), s.BackendName(), s.prefix, "shard.read")
}

func (s *CephStorage) WriteShardFile(name string) io.WriteCloser {
	s.ensureOpen()
	return &cephWriteCloser{s: s, obj: s.obj(name)}
}

func (s *CephStorage) DeleteShardFile(name string) {
	s.ensureOpen()
	if err := remoteRetry(func() error { return s.ioctx.Delete(s.obj(name)) }); err != nil && !errors.Is(err, rados.ErrNotFound) {
		raisePersistenceFailure(s.BackendName(), s.prefix, "shard.delete", err)
	}
}

func (s *CephStorage) BackendName() string {
	return "ceph"
}

// Completed RADOS object writes already include their namespace publication.
func (s *CephStorage) SyncNamespace() {}

func (s *CephStorage) StorageIdentity() string {
	return "ceph:" + s.factory.ClusterName + ":" + s.factory.Pool + ":" + s.prefix
}

func (s *CephStorage) Remove() {
	s.ensureOpen()
	prefix := s.prefix + "/"
	iter, err := s.ioctx.Iter()
	if err != nil {
		raisePersistenceFailure(s.BackendName(), s.prefix, "database.remove.list", err)
	}
	var objects []string
	for iter.Next() {
		if object := iter.Value(); strings.HasPrefix(object, prefix) {
			objects = append(objects, object)
		}
	}
	iterErr := iter.Err()
	iter.Close()
	if iterErr != nil {
		raisePersistenceFailure(s.BackendName(), s.prefix, "database.remove.list", iterErr)
	}
	for _, object := range objects {
		if err := remoteRetry(func() error { return s.ioctx.Delete(object) }); err != nil && !errors.Is(err, rados.ErrNotFound) {
			raisePersistenceFailure(s.BackendName(), s.prefix, "database.remove", err)
		}
	}
}

// -------------------- Logs --------------------
//
// Important: RADOS has no append() primitive; we implement append by:
//  - stat object to get current size
//  - write at offset size (WriteOp with offset)
//  - update offset in-memory
//
// Bottleneck avoidance:
//  - batch entries in memory buffer
//  - write in larger chunks on Sync()
//  - segment logs so stat/read doesn't scale badly and replay can be chunked

type CephLogfile struct {
	s     *CephStorage
	shard string

	mu     sync.Mutex
	seg    uint32
	obj    string
	offset uint64 // current append offset within segment
	buf    bytes.Buffer

	// knobs
	flushEveryBytes int
}

func (s *CephStorage) OpenLog(shard string) PersistenceLogfile {
	s.ensureOpen()
	lf, err := openOrCreateCephLogfile(s, shard)
	if err != nil {
		raisePersistenceFailure(s.BackendName(), s.prefix, "log.open", err)
	}
	return lf
}

func (s *CephStorage) SwapLog(shard string, entries []interface{}, durable bool) PersistenceLogfile {
	s.ensureOpen()
	oldSegments, _, err := listLogSegments(s, shard)
	if err != nil {
		raisePersistenceFailure(s.BackendName(), s.prefix, "log.swap", err)
	}
	var next uint32
	for _, segment := range oldSegments {
		if segment.seg >= next {
			next = segment.seg + 1
		}
	}
	var body bytes.Buffer
	for _, entry := range entries {
		body.Write(encodeLogEntry(entry))
	}
	obj := s.obj(fmt.Sprintf("%s.log.%08d", shard, next))
	if err := remoteRetry(func() error { return s.ioctx.WriteFull(obj, body.Bytes()) }); err != nil {
		raisePersistenceFailure(s.BackendName(), s.prefix, "log.swap", err)
	}
	if err := writeLogManifest(s, shard, []uint32{next}); err != nil {
		raisePersistenceFailure(s.BackendName(), s.prefix, "log.swap", err)
	}
	for _, segment := range oldSegments {
		if segment.seg != next {
			if err := remoteRetry(func() error { return s.ioctx.Delete(segment.obj) }); err != nil && !errors.Is(err, rados.ErrNotFound) {
				reportPersistenceCleanupFailure(s.BackendName(), s.prefix, "log.swap.cleanup", err)
			}
		}
	}
	return &CephLogfile{
		s:               s,
		shard:           shard,
		seg:             next,
		obj:             obj,
		offset:          uint64(body.Len()),
		flushEveryBytes: 256 * 1024,
	}
}

func (s *CephStorage) ReplayLog(shard string, readOnly bool) (map[string]struct{}, chan interface{}, PersistenceLogfile) {
	s.ensureOpen()

	out := make(chan interface{}, 64)
	committed := make(map[string]struct{})
	segments, _, err := listLogSegments(s, shard)
	if err != nil {
		raisePersistenceFailure(s.BackendName(), s.prefix, "log.replay", err)
	}
	hybridsort.Slice(segments, func(i, j int) bool { return segments[i].seg < segments[j].seg })
	for _, seg := range segments {
		data := s.readLogSegment(seg)
		collectLogStreamCommits(data, committed)
	}

	go func() {
		defer close(out)
		for _, seg := range segments {
			decodeLogStream(s.readLogSegment(seg), out)
		}
	}()

	if readOnly {
		return committed, out, nil
	}

	// Return an appendable logfile as second return, like FileStorage does.
	lf, err := openOrCreateCephLogfile(s, shard)
	if err != nil {
		raisePersistenceFailure(s.BackendName(), s.prefix, "log.replay", err)
	}
	return committed, out, lf
}

func (s *CephStorage) readLogSegment(seg logSegInfo) []byte {
	stat, err := remoteRetryValue(func() (rados.ObjectStat, error) { return s.ioctx.Stat(seg.obj) })
	if err != nil {
		raisePersistenceFailure(s.BackendName(), s.prefix, "log.read", err)
	}
	if stat.Size == 0 {
		return nil
	}
	data := make([]byte, stat.Size)
	n, err := remoteRetryValue(func() (int, error) { return s.ioctx.Read(seg.obj, data, 0) })
	if err != nil {
		raisePersistenceFailure(s.BackendName(), s.prefix, "log.read", err)
	}
	if n == 0 {
		return nil
	}
	if uint64(n) != stat.Size {
		raisePersistenceFailure(s.BackendName(), s.prefix, "log.read", io.ErrUnexpectedEOF)
	}
	return data[:n]
}

func (s *CephStorage) RemoveLog(shard string) {
	s.ensureOpen()
	segments, manifestExists, err := listLogSegments(s, shard)
	if err != nil {
		raisePersistenceFailure(s.BackendName(), s.prefix, "log.remove", err)
	}
	if !manifestExists {
		return
	}
	for _, seg := range segments {
		if err := remoteRetry(func() error { return s.ioctx.Delete(seg.obj) }); err != nil && !errors.Is(err, rados.ErrNotFound) {
			raisePersistenceFailure(s.BackendName(), s.prefix, "log.remove", err)
		}
	}
	manifestObj := s.obj(fmt.Sprintf("%s.log.manifest", shard))
	if err := remoteRetry(func() error { return s.ioctx.Delete(manifestObj) }); err != nil && !errors.Is(err, rados.ErrNotFound) {
		raisePersistenceFailure(s.BackendName(), s.prefix, "log.remove", err)
	}
}

// --- log segment helpers

type logSegInfo struct {
	seg uint32
	obj string
}

func listLogSegments(s *CephStorage, shard string) ([]logSegInfo, bool, error) {
	// librados enumeration is possible, but expensive and pool-wide.
	// For MVP we use a small manifest object per shard.
	//
	// shard log manifest: <prefix>/<shard>.log.manifest
	// contents: JSON array of segment numbers that exist.
	//
	// This keeps list operation O(segments), avoids pool-wide scans.

	manifestObj := s.obj(fmt.Sprintf("%s.log.manifest", shard))
	stat, err := remoteRetryValue(func() (rados.ObjectStat, error) { return s.ioctx.Stat(manifestObj) })
	if err != nil {
		if errors.Is(err, rados.ErrNotFound) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if stat.Size == 0 {
		return nil, true, fmt.Errorf("empty log manifest")
	}
	raw := make([]byte, stat.Size)
	n, err := remoteRetryValue(func() (int, error) { return s.ioctx.Read(manifestObj, raw, 0) })
	if err != nil {
		return nil, true, err
	}
	if n == 0 {
		return nil, true, fmt.Errorf("empty log manifest")
	}
	if uint64(n) != stat.Size {
		return nil, true, io.ErrUnexpectedEOF
	}
	var segs []uint32
	if err := json.Unmarshal(raw[:n], &segs); err != nil {
		return nil, true, err
	}
	if len(segs) == 0 {
		return nil, true, fmt.Errorf("log manifest has no segments")
	}

	out := make([]logSegInfo, 0, len(segs))
	for _, seg := range segs {
		out = append(out, logSegInfo{
			seg: seg,
			obj: s.obj(fmt.Sprintf("%s.log.%08d", shard, seg)),
		})
	}
	return out, true, nil
}

func writeLogManifest(s *CephStorage, shard string, segs []uint32) error {
	manifestObj := s.obj(fmt.Sprintf("%s.log.manifest", shard))
	raw, _ := json.Marshal(segs)
	return remoteRetry(func() error { return s.ioctx.WriteFull(manifestObj, raw) })
}

func openOrCreateCephLogfile(s *CephStorage, shard string) (*CephLogfile, error) {
	// Load manifest (or create with seg0)
	segs, manifestExists, err := listLogSegments(s, shard)
	if err != nil {
		return nil, err
	}
	var seg uint32
	var all []uint32
	if !manifestExists {
		seg = 0
		all = []uint32{0}
		obj := s.obj(fmt.Sprintf("%s.log.%08d", shard, seg))
		if err := remoteRetry(func() error { return s.ioctx.Truncate(obj, 0) }); err != nil {
			return nil, err
		}
		if err := writeLogManifest(s, shard, all); err != nil {
			return nil, err
		}
	} else {
		// last segment
		hybridsort.Slice(segs, func(i, j int) bool { return segs[i].seg < segs[j].seg })
		seg = segs[len(segs)-1].seg
		all = make([]uint32, 0, len(segs))
		for _, si := range segs {
			all = append(all, si.seg)
		}
	}

	obj := s.obj(fmt.Sprintf("%s.log.%08d", shard, seg))

	// Determine current size as append offset
	st, err := remoteRetryValue(func() (rados.ObjectStat, error) { return s.ioctx.Stat(obj) })
	if err != nil {
		if !errors.Is(err, rados.ErrNotFound) {
			return nil, err
		}
		// A newly created manifest may name an empty segment whose object does
		// not exist until its first append.
		if err := remoteRetry(func() error { return s.ioctx.Truncate(obj, 0) }); err != nil {
			return nil, err
		}
		st, err = remoteRetryValue(func() (rados.ObjectStat, error) { return s.ioctx.Stat(obj) })
		if err != nil {
			return nil, err
		}
	}

	return &CephLogfile{
		s:               s,
		shard:           shard,
		seg:             seg,
		obj:             obj,
		offset:          uint64(st.Size),
		flushEveryBytes: 256 * 1024, // 256KB batches; tune
	}, nil
}

// --- Log encoding: framed JSON (MVP)
//
// Record format:
//   u32 len (little endian) + payload bytes
// Payload is JSON object: {"t":"delete","idx":...} or {"t":"insert","cols":[...],"values":[[...] ...]}
//
// Why framed instead of newline?
// - robust against embedded newlines
// - can be decoded with one pass
//
// Later optimization:
// - replace JSON with a binary codec (varint + column-id encoding + typed values).

type encDelete struct {
	T    string `json:"t"`
	Idx  uint32 `json:"idx"`
	TxID string `json:"txid,omitempty"`
}
type encInsert struct {
	T      string          `json:"t"`
	Cols   []string        `json:"cols"`
	Values json.RawMessage `json:"values"`
	TxID   string          `json:"txid,omitempty"`
}
type encCommit struct {
	T    string `json:"t"`
	TxID string `json:"txid"`
}

func encodeLogEntry(e interface{}) []byte {
	var payload []byte
	switch l := e.(type) {
	case LogEntryDelete:
		tmp, _ := json.Marshal(encDelete{T: "delete", Idx: l.idx, TxID: l.txID})
		payload = tmp
	case LogEntryUndelete:
		tmp, _ := json.Marshal(encDelete{T: "undelete", Idx: l.idx, TxID: l.txID})
		payload = tmp
	case LogEntryInsert:
		tmp, _ := json.Marshal(encInsert{T: "insert-v2", Cols: l.cols, Values: marshalPersistedRows(l.values), TxID: l.txID})
		payload = tmp
	case LogEntryInsertHidden:
		tmp, _ := json.Marshal(encInsert{T: "insert_hidden-v2", Cols: l.cols, Values: marshalPersistedRows(l.values), TxID: l.txID})
		payload = tmp
	case LogEntryCommit:
		tmp, _ := json.Marshal(encCommit{T: "commit", TxID: l.txID})
		payload = tmp
	case LogEntryTableAllocator:
		payload, _ = json.Marshal(struct {
			T     string `json:"t"`
			Value string `json:"value"`
		}{T: "allocator-v1", Value: encodeTableAllocatorRecord(l)})
	case LogEntrySequence:
		payload, _ = json.Marshal(struct {
			T     string `json:"t"`
			Value string `json:"value"`
		}{T: "sequence-v1", Value: encodeSequenceRecord(l)})
	default:
		// ignore unknown
		return nil
	}

	var frame bytes.Buffer
	_ = binary.Write(&frame, binary.LittleEndian, uint32(len(payload)))
	frame.Write(payload)
	return frame.Bytes()
}

func decodeLogStream(data []byte, out chan interface{}) {
	i := 0
	for {
		if i+4 > len(data) {
			return
		}
		n := int(binary.LittleEndian.Uint32(data[i : i+4]))
		i += 4
		if n <= 0 || i+n > len(data) {
			return // truncated/corrupt tail; ignore
		}
		payload := data[i : i+n]
		i += n

		// decode union
		var head struct {
			T string `json:"t"`
		}
		if err := json.Unmarshal(payload, &head); err != nil {
			continue
		}
		switch head.T {
		case "allocator-v1":
			var record struct {
				Value string `json:"value"`
			}
			if err := json.Unmarshal(payload, &record); err != nil {
				panic("invalid native table allocator frame")
			}
			out <- decodeTableAllocatorRecord(record.Value)
		case "sequence-v1":
			var record struct {
				Value string `json:"value"`
			}
			if err := json.Unmarshal(payload, &record); err != nil {
				panic("invalid native sequence frame")
			}
			out <- decodeSequenceRecord(record.Value)
		case "commit":
			var commit encCommit
			if json.Unmarshal(payload, &commit) == nil && commit.TxID != "" {
				out <- LogEntryCommit{txID: commit.TxID}
			}
		case "delete":
			var d encDelete
			if json.Unmarshal(payload, &d) == nil {
				out <- LogEntryDelete{idx: uint32(d.Idx), txID: d.TxID}
			}
		case "undelete":
			var d encDelete
			if json.Unmarshal(payload, &d) == nil {
				out <- LogEntryUndelete{idx: uint32(d.Idx), txID: d.TxID}
			}
		case "insert", "insert_hidden", "insert-v2", "insert_hidden-v2":
			var ins encInsert
			if json.Unmarshal(payload, &ins) == nil {
				values := unmarshalPersistedRows(ins.Values, head.T == "insert-v2" || head.T == "insert_hidden-v2")
				// Transform values from JSON (same as FileStorage)
				for r := 0; r < len(values); r++ {
					for c := 0; c < len(values[r]); c++ {
						values[r][c] = scm.TransformFromJSON(values[r][c])
					}
				}
				if head.T == "insert_hidden" || head.T == "insert_hidden-v2" {
					out <- LogEntryInsertHidden{cols: ins.Cols, values: values, txID: ins.TxID}
				} else {
					out <- LogEntryInsert{cols: ins.Cols, values: values, txID: ins.TxID}
				}
			}
		}
	}
}

func collectLogStreamCommits(data []byte, committed map[string]struct{}) {
	for i := 0; i+4 <= len(data); {
		n := int(binary.LittleEndian.Uint32(data[i : i+4]))
		i += 4
		if n <= 0 || i+n > len(data) {
			return
		}
		payload := data[i : i+n]
		i += n
		var commit encCommit
		if json.Unmarshal(payload, &commit) == nil && commit.T == "commit" && commit.TxID != "" {
			committed[commit.TxID] = struct{}{}
		}
	}
}

func (w *CephLogfile) Write(logentry interface{}) {
	frame := encodeLogEntry(logentry)
	if len(frame) == 0 {
		return
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	w.buf.Write(frame)

	// optional auto-flush: prevents unbounded buffer in write-heavy workloads
	if w.buf.Len() >= w.flushEveryBytes {
		if err := w.flushLocked(false); err != nil {
			raisePersistenceFailure(w.s.BackendName(), w.s.prefix, "log.write", err)
		}
	}
}

func (w *CephLogfile) Flush(durable bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.flushLocked(durable); err != nil {
		operation := "log.flush"
		if durable {
			operation = "log.sync"
		}
		raisePersistenceFailure(w.s.BackendName(), w.s.prefix, operation, err)
	}
}

func (w *CephLogfile) Close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.flushLocked(true); err != nil {
		raisePersistenceFailure(w.s.BackendName(), w.s.prefix, "log.close", err)
	}
	// no explicit handle to close for rados object
}

func (w *CephLogfile) flushLocked(force bool) error {
	if w.buf.Len() == 0 {
		return nil
	}

	// Segment roll-over (simple heuristic):
	// if segment exceeds ~64MB, start a new one.
	const maxSeg = 64 * 1024 * 1024
	if w.offset+uint64(w.buf.Len()) > maxSeg {
		// create next segment and update manifest
		next := w.seg + 1
		nextObj := w.s.obj(fmt.Sprintf("%s.log.%08d", w.shard, next))
		if err := remoteRetry(func() error { return w.s.ioctx.Truncate(nextObj, 0) }); err != nil {
			return err
		}
		// update manifest
		segs, manifestExists, err := listLogSegments(w.s, w.shard)
		if err != nil {
			return err
		}
		if !manifestExists {
			return fmt.Errorf("log manifest disappeared before segment rollover")
		}
		var all []uint32
		for _, si := range segs {
			all = append(all, si.seg)
		}
		all = append(all, next)
		if err := writeLogManifest(w.s, w.shard, all); err != nil {
			return err
		}

		w.seg = next
		w.obj = nextObj
		w.offset = 0
	}

	// write at current offset (append)
	payload := w.buf.Bytes()

	// Use a WriteOp so we can later extend with flags / op batching.
	// RADOS has no fsync; durability depends on replication and client ack.
	// Each retry uses a fresh operation object and repeats the same idempotent
	// offset write.
	if err := remoteRetry(func() error {
		op := rados.CreateWriteOp()
		defer op.Release()
		op.Write(payload, uint64(w.offset))
		return op.Operate(w.s.ioctx, w.obj, rados.OperationNoFlag)
	}); err != nil {
		// If op fails, keep buffer (caller can retry). We won't clear.
		return err
	}

	w.offset += uint64(len(payload))
	w.buf.Reset()

	// If "force" is requested, add a tiny sleep to coalesce? (optional)
	// In practice, you'd implement group commit above this layer.
	if force {
		time.Sleep(0) // placeholder, keep deterministic
	}
	return nil
}
