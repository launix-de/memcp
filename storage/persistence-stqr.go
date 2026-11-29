/*
Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later
This program is free software under the GNU General Public License, version 3
or later, WITHOUT ANY WARRANTY. See <https://www.gnu.org/licenses/>.
*/
package storage

import "io"
import "os"
import "fmt"
import "sync"
import "bufio"
import "bytes"
import "errors"
import "context"
import "strings"
import "crypto/sha256"
import "encoding/json"
import "encoding/binary"
import "github.com/launix-de/stqr-storage/client"

type STQRFactory struct {
	Endpoint string `json:"endpoint"`
	Username string `json:"username"`
	Password string `json:"password"`
	Bucket   string `json:"bucket"`
	Prefix   string `json:"prefix"`
}

func init() {
	BackendRegistry["stqr"] = func(db string, raw json.RawMessage) PersistenceEngine {
		var f STQRFactory
		if err := json.Unmarshal(raw, &f); err != nil {
			raisePersistenceFailure("stqr", db, "backend.config", err)
		}
		return f.CreateDatabase(db)
	}
}

func (f *STQRFactory) CreateDatabase(db string) PersistenceEngine {
	if f.Endpoint == "" || f.Username == "" || f.Password == "" || f.Bucket == "" || db == "" {
		raisePersistenceFailure("stqr", db, "backend.config", errors.New("endpoint, username, password, bucket and database are required"))
	}
	prefix := strings.TrimSuffix(f.Prefix, "/")
	if prefix != "" {
		prefix += "/"
	}
	prefix += db + "/"
	return &STQRStorage{factory: *f, prefix: prefix}
}

type STQRStorage struct {
	factory  STQRFactory
	prefix   string
	mu       sync.Mutex
	store    *client.Client
	bucketID string
}

var _ PersistenceEngine = (*STQRStorage)(nil)

func (s *STQRStorage) connection() *client.Client {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.store == nil {
		c, err := client.DialBucket(context.Background(), s.factory.Endpoint, s.factory.Username, s.factory.Password, s.factory.Bucket, "memcp")
		s.check("backend.open", err)
		s.store, s.bucketID = c, c.BucketID().String()
	}
	return s.store
}
func (s *STQRStorage) check(op string, err error) {
	if err != nil {
		raisePersistenceFailure("stqr", s.prefix, op, err)
	}
}
func (s *STQRStorage) BackendName() string { return "stqr" }
func (s *STQRStorage) SyncNamespace() {
	s.check("namespace.sync", s.connection().Sync(context.Background()))
}
func (s *STQRStorage) StorageIdentity() string {
	s.connection()
	// A canonical bucket ID survives bucket rename and different seed nodes.
	return "stqr:" + s.bucketID + ":" + s.prefix
}
func (s *STQRStorage) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.store != nil {
		return s.store.Close()
	}
	return nil
}

// Versioned self-describing objects make names discoverable without a mutable
// global directory. IDs depend on database/prefix and name, never bucket name.
const stqrMagic = "MEMCP-STQR\x00\x01"
const stqrMaxName = 4096

func stqrID(key string) client.ObjectID { return sha256.Sum256([]byte("memcp:stqr:v1:" + key)) }
func stqrHeader(key string) ([]byte, error) {
	if len(key) == 0 || len(key) > stqrMaxName {
		return nil, errors.New("invalid STQR object name length")
	}
	b := append([]byte(stqrMagic), byte(len(key)), byte(len(key)>>8))
	return append(b, key...), nil
}
func readSTQRHeader(r io.Reader) (string, error) {
	b := make([]byte, len(stqrMagic)+2)
	if _, err := io.ReadFull(r, b); err != nil {
		return "", err
	}
	if string(b[:len(stqrMagic)]) != stqrMagic {
		return "", errors.New("invalid STQR object format")
	}
	n := int(binary.LittleEndian.Uint16(b[len(stqrMagic):]))
	if n == 0 || n > stqrMaxName {
		return "", errors.New("invalid STQR object name length")
	}
	key := make([]byte, n)
	_, err := io.ReadFull(r, key)
	return string(key), err
}

// Temporary files bound transfer memory and give readers an immutable snapshot.
// They are unlinked immediately and remain owned by the returned reader/writer.
func stqrTemp() (*os.File, error) {
	f, err := os.CreateTemp("", "memcp-stqr-*")
	if err != nil {
		return nil, err
	}
	if err = os.Remove(f.Name()); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}
func (s *STQRStorage) read(name string) io.ReadCloser {
	f, err := stqrTemp()
	s.check("object.read.stage", err)
	handedOff := false
	defer func() {
		if !handedOff {
			f.Close()
		}
	}()
	_, err = s.connection().GetTo(context.Background(), stqrID(s.prefix+name), f)
	if err != nil {
		f.Close()
		if errors.Is(err, client.ErrNotFound) {
			return ErrorReader{e: err, notFound: true}
		}
		s.check("object.read", err)
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		f.Close()
		s.check("object.read.seek", err)
	}
	key, err := readSTQRHeader(f)
	if err == nil && key != s.prefix+name {
		err = errors.New("STQR object name mismatch")
	}
	if err != nil {
		f.Close()
		s.check("object.read.header", err)
	}
	handedOff = true
	return f
}
func (s *STQRStorage) write(name string) io.WriteCloser {
	header, err := stqrHeader(s.prefix + name)
	s.check("object.write.header", err)
	f, err := stqrTemp()
	s.check("object.write.stage", err)
	if _, err = f.Write(header); err != nil {
		f.Close()
		s.check("object.write.header", err)
	}
	return &stqrWriter{s: s, name: name, file: f}
}

type stqrWriter struct {
	s      *STQRStorage
	name   string
	file   *os.File
	closed bool
}

func (w *stqrWriter) Write(b []byte) (int, error) {
	if w.closed {
		return 0, io.ErrClosedPipe
	}
	return w.file.Write(b)
}
func (w *stqrWriter) Abort() error {
	if w.closed {
		return nil
	}
	w.closed = true
	return w.file.Close()
}
func (w *stqrWriter) Close() error {
	if w.closed {
		return nil
	}
	w.closed = true
	defer w.file.Close()
	size, err := w.file.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	if _, err = w.file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	_, err = w.s.connection().PutFrom(context.Background(), stqrID(w.s.prefix+w.name), w.file, uint64(size), client.PutOptions{RequestID: client.NewRequestID()})
	return err // A normal PUT is durable; failed publication never deletes old data.
}
func (s *STQRStorage) ReadSchema() []byte {
	r := s.read("schema.json")
	defer r.Close()
	if m, ok := r.(interface{ Missing() bool }); ok && m.Missing() {
		return nil
	}
	b, err := io.ReadAll(r)
	s.check("schema.read", err)
	return b
}
func (s *STQRStorage) WriteSchema(b []byte) {
	w := s.write("schema.json")
	defer abortPersistenceWrite(w)
	_, err := w.Write(b)
	s.check("schema.write", err)
	s.check("schema.write.close", w.Close())
}
func (s *STQRStorage) ReadColumn(shard, column string) io.ReadCloser {
	return s.read(shard + "-" + ProcessColumnName(column))
}
func (s *STQRStorage) WriteColumn(shard, column string) io.WriteCloser {
	return s.write(shard + "-" + ProcessColumnName(column))
}
func (s *STQRStorage) RemoveColumn(shard, column string) {
	s.remove(shard + "-" + ProcessColumnName(column))
}
func (s *STQRStorage) ReadBlob(hash string) io.ReadCloser        { return s.read("blob/" + hash) }
func (s *STQRStorage) WriteBlob(hash string) io.WriteCloser      { return s.write("blob/" + hash) }
func (s *STQRStorage) DeleteBlob(hash string)                    { s.remove("blob/" + hash) }
func (s *STQRStorage) ReadShardFile(name string) io.ReadCloser   { return s.read(name) }
func (s *STQRStorage) WriteShardFile(name string) io.WriteCloser { return s.write(name) }
func (s *STQRStorage) DeleteShardFile(name string)               { s.remove(name) }
func (s *STQRStorage) remove(name string) {
	err := s.connection().Delete(context.Background(), stqrID(s.prefix+name), client.DeleteOptions{RequestID: client.NewRequestID()})
	if !errors.Is(err, client.ErrNotFound) {
		s.check("object.delete", err)
	}
}
func (s *STQRStorage) walk(fn func(string)) {
	c := s.connection()
	var after *client.ObjectID
	for {
		entries, next, err := c.ScanObjects(context.Background(), after, 512)
		s.check("object.walk", err)
		for _, entry := range entries {
			b, _, err := c.GetRange(context.Background(), entry.ID, 0, uint64(len(stqrMagic)+2+stqrMaxName))
			if errors.Is(err, client.ErrNotFound) {
				continue
			}
			s.check("object.walk.read", err)
			key, err := readSTQRHeader(bytes.NewReader(b))
			s.check("object.walk.header", err)
			if stqrID(key) != entry.ID {
				s.check("object.walk.header", errors.New("STQR object address mismatch"))
			}
			if strings.HasPrefix(key, s.prefix) {
				fn(strings.TrimPrefix(key, s.prefix))
			}
		}
		if next == nil {
			return
		}
		after = next
	}
}
func (s *STQRStorage) WalkBlobs(fn func(string)) {
	s.walk(func(name string) {
		if strings.HasPrefix(name, "blob/") {
			fn(strings.TrimPrefix(name, "blob/"))
		}
	})
}
func (s *STQRStorage) WalkShardFiles(fn func(string)) {
	s.walk(func(name string) {
		if name != "schema.json" && !strings.HasPrefix(name, "blob/") {
			fn(name)
		}
	})
}
func (s *STQRStorage) Remove() {
	s.walk(func(name string) { s.remove(name) })
	s.check("backend.close", s.Close())
}

// Native WAL appends transmit only new frames. Accepted ACKs implement logged;
// SAFE flush adds an explicit connection durability fence. Retain one request
// identity across an ambiguous append so a caller retry cannot duplicate frames.
type stqrLog struct {
	s       *STQRStorage
	name    string
	mu      sync.Mutex
	pending []byte
	request client.RequestID
	closed  bool
}

func (s *STQRStorage) OpenLog(shard string) PersistenceLogfile {
	name := shard + ".log"
	header, err := stqrHeader(s.prefix + name)
	s.check("log.open", err)
	_, err = s.connection().PutFrom(context.Background(), stqrID(s.prefix+name), bytes.NewReader(header), uint64(len(header)), client.PutOptions{RequestID: client.NewRequestID(), Absent: true})
	if !errors.Is(err, client.ErrPrecondition) {
		s.check("log.open", err)
	}
	return &stqrLog{s: s, name: name}
}
func (s *STQRStorage) SwapLog(shard string, entries []interface{}, durable bool) PersistenceLogfile {
	w := s.write(shard + ".log")
	defer abortPersistenceWrite(w)
	for _, entry := range entries {
		_, err := w.Write(encodeS3LogEntry(entry))
		s.check("log.swap", err)
	}
	s.check("log.swap.close", w.Close())
	return &stqrLog{s: s, name: shard + ".log"}
}
func (s *STQRStorage) RemoveLog(shard string) { s.remove(shard + ".log") }
func (w *stqrLog) Write(entry interface{}) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		w.s.check("log.write", io.ErrClosedPipe)
	}
	// Settle an ambiguous prior request before extending its immutable input.
	if w.request != (client.RequestID{}) {
		w.flush(false)
	}
	w.pending = append(w.pending, encodeS3LogEntry(entry)...)
	if len(w.pending) >= 256*1024 {
		w.flush(false)
	}
}
func (w *stqrLog) flush(durable bool) {
	if len(w.pending) > 0 {
		if w.request == (client.RequestID{}) {
			w.request = client.NewRequestID()
		}
		_, err := w.s.connection().Append(context.Background(), stqrID(w.s.prefix+w.name), w.pending, client.AppendOptions{RequestID: w.request, Accepted: true})
		w.s.check("log.append", err)
		w.pending = nil
		w.request = client.RequestID{}
	}
	if durable {
		w.s.check("log.sync", w.s.connection().Sync(context.Background()))
	}
}
func (w *stqrLog) Flush(durable bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		w.s.check("log.flush", io.ErrClosedPipe)
	}
	w.flush(durable)
}
func (w *stqrLog) Close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.closed {
		w.flush(false)
		w.closed = true
	}
}

// Validate one complete native append frame at a time. Atomic native writes do
// not produce torn suffixes; malformed persisted frames are failures, not EOF.
// The payload reuses the existing lossless remote WAL codec. Its framing is
// independent of transport: STQR persists frames with native atomic Append.
func stqrFrames(r io.Reader, fn func(interface{})) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("invalid STQR WAL frame: %v", recovered)
		}
	}()
	for {
		var size [4]byte
		if _, err := io.ReadFull(r, size[:]); err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		n := binary.LittleEndian.Uint32(size[:])
		if n == 0 {
			return errors.New("empty STQR WAL frame")
		}
		var b bytes.Buffer
		b.Write(size[:])
		if _, err := io.CopyN(&b, r, int64(n)); err != nil {
			return err
		}
		// Exactly one validated frame must decode to exactly one entry. The shared
		// legacy decoder skips unknown/malformed JSON; this backend rejects it.
		decoded := make(chan interface{}, 1)
		decodeS3LogStream(b.Bytes(), decoded)
		if len(decoded) != 1 {
			return errors.New("invalid STQR WAL entry")
		}
		fn(<-decoded)
	}
}
func (s *STQRStorage) ReplayLog(shard string, readOnly bool) (map[string]struct{}, chan interface{}, PersistenceLogfile) {
	r := s.read(shard + ".log")
	committed := make(map[string]struct{})
	out := make(chan interface{}, 64)
	if m, ok := r.(interface{ Missing() bool }); ok && m.Missing() {
		r.Close()
		close(out)
		if readOnly {
			return committed, out, nil
		}
		return committed, out, s.OpenLog(shard)
	}
	f := r.(*os.File)
	start, err := f.Seek(0, io.SeekCurrent)
	if err != nil {
		f.Close()
		s.check("log.replay.seek", err)
	}
	err = stqrFrames(bufio.NewReaderSize(f, 256*1024), func(entry interface{}) {
		if commit, ok := entry.(LogEntryCommit); ok {
			committed[commit.txID] = struct{}{}
		}
	})
	if err != nil {
		f.Close()
		s.check("log.replay", err)
	}
	if _, err = f.Seek(start, io.SeekStart); err != nil {
		f.Close()
		s.check("log.replay.seek", err)
	}
	var log PersistenceLogfile
	if !readOnly {
		log = &stqrLog{s: s, name: shard + ".log"}
	}
	go func() {
		defer f.Close()
		defer close(out)
		s.check("log.replay", stqrFrames(bufio.NewReaderSize(f, 256*1024), func(entry interface{}) { out <- entry }))
	}()
	return committed, out, log
}
