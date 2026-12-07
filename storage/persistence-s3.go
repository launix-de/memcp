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
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/carli2/hybridsort"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/launix-de/memcp/scm"
)

func s3ObjectMissing(err error) bool {
	var apiErr smithy.APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	switch apiErr.ErrorCode() {
	case "NoSuchKey", "NotFound", "NoSuchObject":
		return true
	}
	return false
}

func init() {
	BackendRegistry["s3"] = func(dbName string, raw json.RawMessage) PersistenceEngine {
		var cfg struct {
			AccessKeyID     string `json:"access_key_id"`
			SecretAccessKey string `json:"secret_access_key"`
			Region          string `json:"region"`
			Endpoint        string `json:"endpoint"`
			Bucket          string `json:"bucket"`
			Prefix          string `json:"prefix"`
			ForcePathStyle  bool   `json:"force_path_style"`
		}
		if err := json.Unmarshal(raw, &cfg); err != nil {
			panic("s3 backend: invalid config: " + err.Error())
		}
		factory := &S3Factory{
			AccessKeyID:     cfg.AccessKeyID,
			SecretAccessKey: cfg.SecretAccessKey,
			Region:          cfg.Region,
			Endpoint:        cfg.Endpoint,
			Bucket:          cfg.Bucket,
			Prefix:          cfg.Prefix,
			ForcePathStyle:  cfg.ForcePathStyle,
		}
		return factory.CreateDatabase(dbName)
	}
}

// S3 layout:
//  - schema:   <prefix>/schema.json
//  - column:   <prefix>/<shard>-<colhash>
//  - logs:     <prefix>/<shard>.log.<seg8>
//             segments are append-only, we always write to the last segment.
//
// S3 does not support append; we buffer and replace objects on sync.

type S3Factory struct {
	AccessKeyID     string // AWS or S3-compatible access key
	SecretAccessKey string // AWS or S3-compatible secret key
	Region          string // AWS region (e.g., "us-east-1")
	Endpoint        string // Custom endpoint for S3-compatible storage (MinIO, etc.)
	Bucket          string // S3 bucket name
	Prefix          string // Object key prefix
	ForcePathStyle  bool   // Use path-style URLs (required for MinIO)
}

func (f *S3Factory) CreateDatabase(schema string) PersistenceEngine {
	pfx := strings.TrimSuffix(f.Prefix, "/")
	if pfx != "" {
		pfx = pfx + "/" + schema
	} else {
		pfx = schema
	}
	return NewS3Storage(f, pfx)
}

type S3Storage struct {
	factory *S3Factory
	prefix  string

	mu     sync.Mutex
	client *s3.Client
	opened bool
}

func NewS3Storage(f *S3Factory, prefix string) *S3Storage {
	return &S3Storage{factory: f, prefix: prefix}
}

func (s *S3Storage) ensureOpen() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.opened {
		return
	}

	ctx := context.Background()

	// Build AWS config with custom credentials
	var opts []func(*config.LoadOptions) error

	if s.factory.Region != "" {
		opts = append(opts, config.WithRegion(s.factory.Region))
	}

	if s.factory.AccessKeyID != "" && s.factory.SecretAccessKey != "" {
		opts = append(opts, config.WithCredentialsProvider(
			credentials.NewStaticCredentialsProvider(
				s.factory.AccessKeyID,
				s.factory.SecretAccessKey,
				"", // session token
			),
		))
	}
	opts = append(opts, config.WithRetryMaxAttempts(remoteStorageAttempts))

	cfg, err := config.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		raisePersistenceFailure(s.BackendName(), s.prefix, "backend.open", err)
	}

	// Build S3 client options
	var s3Opts []func(*s3.Options)

	if s.factory.Endpoint != "" {
		s3Opts = append(s3Opts, func(o *s3.Options) {
			o.BaseEndpoint = aws.String(s.factory.Endpoint)
		})
	}

	if s.factory.ForcePathStyle {
		s3Opts = append(s3Opts, func(o *s3.Options) {
			o.UsePathStyle = true
		})
	}

	s.client = s3.NewFromConfig(cfg, s3Opts...)
	s.opened = true
}

func (s *S3Storage) key(name string) string {
	return s.prefix + "/" + name
}

func (s *S3Storage) ReadSchema() []byte {
	s.ensureOpen()
	key := s.key("schema.json")

	resp, err := s.client.GetObject(context.Background(), &s3.GetObjectInput{
		Bucket: aws.String(s.factory.Bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		if s3ObjectMissing(err) {
			return nil
		}
		raisePersistenceFailure(s.BackendName(), s.prefix, "schema.read", err)
	}

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		_ = resp.Body.Close()
		raisePersistenceFailure(s.BackendName(), s.prefix, "schema.read", err)
	}
	if err := resp.Body.Close(); err != nil {
		raisePersistenceFailure(s.BackendName(), s.prefix, "schema.read.close", err)
	}
	return data
}

func (s *S3Storage) WriteSchema(schema []byte) {
	s.ensureOpen()
	key := s.key("schema.json")

	// A completed single-object PUT atomically replaces the schema key; readers
	// cannot observe the request body while it is still being uploaded.
	_, err := s.client.PutObject(context.Background(), &s3.PutObjectInput{
		Bucket: aws.String(s.factory.Bucket),
		Key:    aws.String(key),
		Body:   bytes.NewReader(schema),
	})
	if err != nil {
		raisePersistenceFailure(s.BackendName(), s.prefix, "schema.write", err)
	}
}

func (s *S3Storage) ReadColumn(shard string, column string) io.ReadCloser {
	s.ensureOpen()
	key := s.key(shard + "-" + ProcessColumnName(column))

	resp, err := s.client.GetObject(context.Background(), &s3.GetObjectInput{
		Bucket: aws.String(s.factory.Bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		if !s3ObjectMissing(err) {
			raisePersistenceFailure(s.BackendName(), s.prefix, "column.read.open", err)
		}
		return ErrorReader{e: err, notFound: s3ObjectMissing(err)}
	}
	return standardPersistenceReader(resp.Body, s.BackendName(), s.prefix, "column.read")
}

type s3WriteCloser struct {
	s      *S3Storage
	key    string
	buf    bytes.Buffer
	closed bool
}

// Abort discards buffered data without publishing a partial remote object.
func (w *s3WriteCloser) Abort() error {
	w.closed = true
	w.buf = bytes.Buffer{}
	return nil
}

func (w *s3WriteCloser) Write(p []byte) (int, error) {
	if w.closed {
		return 0, io.ErrClosedPipe
	}
	return w.buf.Write(p)
}

func (w *s3WriteCloser) Close() error {
	if w.closed {
		return nil
	}
	w.closed = true

	_, err := w.s.client.PutObject(context.Background(), &s3.PutObjectInput{
		Bucket: aws.String(w.s.factory.Bucket),
		Key:    aws.String(w.key),
		Body:   bytes.NewReader(w.buf.Bytes()),
	})
	if err != nil {
		raisePersistenceFailure(w.s.BackendName(), w.s.prefix, "object.write", err)
	}
	return nil
}

func (s *S3Storage) WriteColumn(shard string, column string) io.WriteCloser {
	s.ensureOpen()
	key := s.key(shard + "-" + ProcessColumnName(column))
	return &s3WriteCloser{s: s, key: key}
}

func (s *S3Storage) RemoveColumn(shard string, column string) {
	s.ensureOpen()
	key := s.key(shard + "-" + ProcessColumnName(column))
	_, err := s.client.DeleteObject(context.Background(), &s3.DeleteObjectInput{
		Bucket: aws.String(s.factory.Bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		raisePersistenceFailure(s.BackendName(), s.prefix, "column.remove", err)
	}
}

func (s *S3Storage) ReadBlob(hash string) io.ReadCloser {
	s.ensureOpen()
	key := s.key("blob/" + hash)
	resp, err := s.client.GetObject(context.Background(), &s3.GetObjectInput{
		Bucket: aws.String(s.factory.Bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		if !s3ObjectMissing(err) {
			raisePersistenceFailure(s.BackendName(), s.prefix, "blob.read.open", err)
		}
		return ErrorReader{e: err, notFound: s3ObjectMissing(err)}
	}
	return standardPersistenceReader(resp.Body, s.BackendName(), s.prefix, "blob.read")
}

func (s *S3Storage) WriteBlob(hash string) io.WriteCloser {
	s.ensureOpen()
	key := s.key("blob/" + hash)
	return &s3WriteCloser{s: s, key: key}
}

func (s *S3Storage) DeleteBlob(hash string) {
	s.ensureOpen()
	key := s.key("blob/" + hash)
	_, err := s.client.DeleteObject(context.Background(), &s3.DeleteObjectInput{
		Bucket: aws.String(s.factory.Bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		raisePersistenceFailure(s.BackendName(), s.prefix, "blob.delete", err)
	}
}

func (s *S3Storage) WalkBlobs(fn func(hash string)) {
	s.ensureOpen()
	paginator := s3.NewListObjectsV2Paginator(s.client, &s3.ListObjectsV2Input{
		Bucket: aws.String(s.factory.Bucket),
		Prefix: aws.String(s.prefix + "/blob/"),
	})
	blobPrefix := s.prefix + "/blob/"
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(context.Background())
		if err != nil {
			raisePersistenceFailure(s.BackendName(), s.prefix, "blob.walk", err)
		}
		for _, obj := range page.Contents {
			if obj.Key == nil {
				continue
			}
			hash := strings.TrimPrefix(*obj.Key, blobPrefix)
			fn(hash)
		}
	}
}

func (s *S3Storage) WalkShardFiles(fn func(name string)) {
	s.ensureOpen()
	paginator := s3.NewListObjectsV2Paginator(s.client, &s3.ListObjectsV2Input{
		Bucket: aws.String(s.factory.Bucket),
		Prefix: aws.String(s.prefix + "/"),
	})
	pfx := s.prefix + "/"
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(context.Background())
		if err != nil {
			raisePersistenceFailure(s.BackendName(), s.prefix, "shard.walk", err)
		}
		for _, obj := range page.Contents {
			if obj.Key == nil {
				continue
			}
			name := strings.TrimPrefix(*obj.Key, pfx)
			if name == "schema.json" || name == "schema.json.old" || strings.HasPrefix(name, "blob/") {
				continue
			}
			fn(name)
		}
	}
}

func (s *S3Storage) ReadShardFile(name string) io.ReadCloser {
	s.ensureOpen()
	resp, err := s.client.GetObject(context.Background(), &s3.GetObjectInput{
		Bucket: aws.String(s.factory.Bucket),
		Key:    aws.String(s.key(name)),
	})
	if err != nil {
		if !s3ObjectMissing(err) {
			raisePersistenceFailure(s.BackendName(), s.prefix, "shard.read.open", err)
		}
		return ErrorReader{e: err, notFound: s3ObjectMissing(err)}
	}
	return standardPersistenceReader(resp.Body, s.BackendName(), s.prefix, "shard.read")
}

func (s *S3Storage) WriteShardFile(name string) io.WriteCloser {
	s.ensureOpen()
	return &s3WriteCloser{s: s, key: s.key(name)}
}

func (s *S3Storage) DeleteShardFile(name string) {
	s.ensureOpen()
	_, err := s.client.DeleteObject(context.Background(), &s3.DeleteObjectInput{
		Bucket: aws.String(s.factory.Bucket),
		Key:    aws.String(s.key(name)),
	})
	if err != nil {
		raisePersistenceFailure(s.BackendName(), s.prefix, "shard.delete", err)
	}
}

func (s *S3Storage) BackendName() string {
	return "s3"
}

// Completed PUTs already acknowledge durable object names and contents.
func (s *S3Storage) SyncNamespace() {}

func (s *S3Storage) StorageIdentity() string {
	return "s3:" + s.factory.Endpoint + ":" + s.factory.Bucket + ":" + s.prefix
}

func (s *S3Storage) Remove() {
	s.ensureOpen()

	paginator := s3.NewListObjectsV2Paginator(s.client, &s3.ListObjectsV2Input{
		Bucket: aws.String(s.factory.Bucket),
		Prefix: aws.String(s.prefix + "/"),
	})

	var keys []*string
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(context.Background())
		if err != nil {
			raisePersistenceFailure(s.BackendName(), s.prefix, "database.remove.list", err)
		}
		for _, obj := range page.Contents {
			if obj.Key != nil {
				keys = append(keys, obj.Key)
			}
		}
	}
	for _, key := range keys {
		if _, err := s.client.DeleteObject(context.Background(), &s3.DeleteObjectInput{
			Bucket: aws.String(s.factory.Bucket),
			Key:    key,
		}); err != nil {
			raisePersistenceFailure(s.BackendName(), s.prefix, "database.remove", err)
		}
	}
}

// -------------------- Logs --------------------

type S3Logfile struct {
	s     *S3Storage
	shard string

	mu     sync.Mutex
	seg    uint32
	key    string
	buf    bytes.Buffer
	offset uint64 // logical offset within segment (for segment rollover logic)

	flushEveryBytes int
}

func (s *S3Storage) OpenLog(shard string) PersistenceLogfile {
	s.ensureOpen()
	lf, err := openOrCreateS3Logfile(s, shard)
	if err != nil {
		raisePersistenceFailure(s.BackendName(), s.prefix, "log.open", err)
	}
	return lf
}

func (s *S3Storage) SwapLog(shard string, entries []interface{}, durable bool) PersistenceLogfile {
	s.ensureOpen()
	oldSegments, _, err := listS3LogSegments(s, shard)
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
		body.Write(encodeS3LogEntry(entry))
	}
	key := s.key(fmt.Sprintf("%s.log.%08d", shard, next))
	if _, err := s.client.PutObject(context.Background(), &s3.PutObjectInput{
		Bucket: aws.String(s.factory.Bucket),
		Key:    aws.String(key),
		Body:   bytes.NewReader(body.Bytes()),
	}); err != nil {
		raisePersistenceFailure(s.BackendName(), s.prefix, "log.swap", err)
	}
	if err := writeS3LogManifest(s, shard, []uint32{next}); err != nil {
		raisePersistenceFailure(s.BackendName(), s.prefix, "log.swap", err)
	}
	for _, segment := range oldSegments {
		if segment.seg != next {
			if _, err := s.client.DeleteObject(context.Background(), &s3.DeleteObjectInput{
				Bucket: aws.String(s.factory.Bucket),
				Key:    aws.String(segment.key),
			}); err != nil {
				reportPersistenceCleanupFailure(s.BackendName(), s.prefix, "log.swap.cleanup", err)
			}
		}
	}
	return &S3Logfile{
		s:               s,
		shard:           shard,
		seg:             next,
		key:             key,
		offset:          uint64(body.Len()),
		flushEveryBytes: 256 * 1024,
	}
}

func (s *S3Storage) ReplayLog(shard string, readOnly bool) (map[string]struct{}, chan interface{}, PersistenceLogfile) {
	s.ensureOpen()

	out := make(chan interface{}, 64)
	committed := make(map[string]struct{})
	segments, _, err := listS3LogSegments(s, shard)
	if err != nil {
		raisePersistenceFailure(s.BackendName(), s.prefix, "log.replay", err)
	}
	hybridsort.Slice(segments, func(i, j int) bool { return segments[i].seg < segments[j].seg })
	for _, seg := range segments {
		collectS3LogStreamCommits(s.readLogSegment(seg), committed)
	}

	go func() {
		defer close(out)
		for _, seg := range segments {
			decodeS3LogStream(s.readLogSegment(seg), out)
		}
	}()

	if readOnly {
		return committed, out, nil
	}

	lf, err := openOrCreateS3Logfile(s, shard)
	if err != nil {
		raisePersistenceFailure(s.BackendName(), s.prefix, "log.replay", err)
	}
	return committed, out, lf
}

func (s *S3Storage) readLogSegment(seg s3LogSegInfo) []byte {
	resp, err := s.client.GetObject(context.Background(), &s3.GetObjectInput{
		Bucket: aws.String(s.factory.Bucket),
		Key:    aws.String(seg.key),
	})
	if err != nil {
		raisePersistenceFailure(s.BackendName(), s.prefix, "log.read", err)
	}
	data, err := io.ReadAll(resp.Body)
	closeErr := resp.Body.Close()
	if err != nil {
		raisePersistenceFailure(s.BackendName(), s.prefix, "log.read", err)
	}
	if closeErr != nil {
		raisePersistenceFailure(s.BackendName(), s.prefix, "log.read.close", closeErr)
	}
	return data
}

func (s *S3Storage) RemoveLog(shard string) {
	s.ensureOpen()
	segments, manifestExists, err := listS3LogSegments(s, shard)
	if err != nil {
		raisePersistenceFailure(s.BackendName(), s.prefix, "log.remove", err)
	}
	if !manifestExists {
		return
	}
	for _, seg := range segments {
		if _, err := s.client.DeleteObject(context.Background(), &s3.DeleteObjectInput{
			Bucket: aws.String(s.factory.Bucket),
			Key:    aws.String(seg.key),
		}); err != nil {
			raisePersistenceFailure(s.BackendName(), s.prefix, "log.remove", err)
		}
	}
	// Also remove manifest
	manifestKey := s.key(fmt.Sprintf("%s.log.manifest", shard))
	if _, err := s.client.DeleteObject(context.Background(), &s3.DeleteObjectInput{
		Bucket: aws.String(s.factory.Bucket),
		Key:    aws.String(manifestKey),
	}); err != nil {
		raisePersistenceFailure(s.BackendName(), s.prefix, "log.remove", err)
	}
}

type s3LogSegInfo struct {
	seg uint32
	key string
}

func listS3LogSegments(s *S3Storage, shard string) ([]s3LogSegInfo, bool, error) {
	manifestKey := s.key(fmt.Sprintf("%s.log.manifest", shard))

	resp, err := s.client.GetObject(context.Background(), &s3.GetObjectInput{
		Bucket: aws.String(s.factory.Bucket),
		Key:    aws.String(manifestKey),
	})
	if err != nil {
		if s3ObjectMissing(err) {
			return nil, false, nil
		}
		return nil, false, err
	}

	raw, err := io.ReadAll(resp.Body)
	closeErr := resp.Body.Close()
	if err != nil {
		return nil, true, err
	}
	if closeErr != nil {
		return nil, true, closeErr
	}
	if len(raw) == 0 {
		return nil, true, fmt.Errorf("empty log manifest")
	}

	var segs []uint32
	if err := json.Unmarshal(raw, &segs); err != nil {
		return nil, true, err
	}
	if len(segs) == 0 {
		return nil, true, fmt.Errorf("log manifest has no segments")
	}

	out := make([]s3LogSegInfo, 0, len(segs))
	for _, seg := range segs {
		out = append(out, s3LogSegInfo{
			seg: seg,
			key: s.key(fmt.Sprintf("%s.log.%08d", shard, seg)),
		})
	}
	return out, true, nil
}

func writeS3LogManifest(s *S3Storage, shard string, segs []uint32) error {
	manifestKey := s.key(fmt.Sprintf("%s.log.manifest", shard))
	raw, _ := json.Marshal(segs)
	_, err := s.client.PutObject(context.Background(), &s3.PutObjectInput{
		Bucket: aws.String(s.factory.Bucket),
		Key:    aws.String(manifestKey),
		Body:   bytes.NewReader(raw),
	})
	return err
}

func openOrCreateS3Logfile(s *S3Storage, shard string) (*S3Logfile, error) {
	segs, manifestExists, err := listS3LogSegments(s, shard)
	if err != nil {
		return nil, err
	}
	var seg uint32
	var all []uint32
	if !manifestExists {
		seg = 0
		all = []uint32{0}
		key := s.key(fmt.Sprintf("%s.log.%08d", shard, seg))
		if _, err := s.client.PutObject(context.Background(), &s3.PutObjectInput{
			Bucket: aws.String(s.factory.Bucket),
			Key:    aws.String(key),
			Body:   bytes.NewReader(nil),
		}); err != nil {
			return nil, err
		}
		if err := writeS3LogManifest(s, shard, all); err != nil {
			return nil, err
		}
	} else {
		hybridsort.Slice(segs, func(i, j int) bool { return segs[i].seg < segs[j].seg })
		seg = segs[len(segs)-1].seg
		all = make([]uint32, 0, len(segs))
		for _, si := range segs {
			all = append(all, si.seg)
		}
	}

	key := s.key(fmt.Sprintf("%s.log.%08d", shard, seg))

	// Get current size
	var offset uint64
	head, err := s.client.HeadObject(context.Background(), &s3.HeadObjectInput{
		Bucket: aws.String(s.factory.Bucket),
		Key:    aws.String(key),
	})
	if err != nil && !s3ObjectMissing(err) {
		return nil, err
	}
	if err == nil && head.ContentLength != nil {
		offset = uint64(*head.ContentLength)
	}

	return &S3Logfile{
		s:               s,
		shard:           shard,
		seg:             seg,
		key:             key,
		offset:          offset,
		flushEveryBytes: 256 * 1024,
	}, nil
}

// Log encoding (same as Ceph)
type s3EncDelete struct {
	T    string `json:"t"`
	Idx  uint32 `json:"idx"`
	TxID string `json:"txid,omitempty"`
}
type s3EncInsert struct {
	T      string          `json:"t"`
	Cols   []string        `json:"cols"`
	Values json.RawMessage `json:"values"`
	TxID   string          `json:"txid,omitempty"`
}
type s3EncCommit struct {
	T    string `json:"t"`
	TxID string `json:"txid"`
}

func encodeS3LogEntry(e interface{}) []byte {
	var payload []byte
	switch l := e.(type) {
	case LogEntryDelete:
		tmp, _ := json.Marshal(s3EncDelete{T: "delete", Idx: l.idx, TxID: l.txID})
		payload = tmp
	case LogEntryUndelete:
		tmp, _ := json.Marshal(s3EncDelete{T: "undelete", Idx: l.idx, TxID: l.txID})
		payload = tmp
	case LogEntryInsert:
		tmp, _ := json.Marshal(s3EncInsert{T: "insert-v2", Cols: l.cols, Values: marshalPersistedRows(l.values), TxID: l.txID})
		payload = tmp
	case LogEntryInsertHidden:
		tmp, _ := json.Marshal(s3EncInsert{T: "insert_hidden-v2", Cols: l.cols, Values: marshalPersistedRows(l.values), TxID: l.txID})
		payload = tmp
	case LogEntryCommit:
		tmp, _ := json.Marshal(s3EncCommit{T: "commit", TxID: l.txID})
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
		return nil
	}

	var frame bytes.Buffer
	_ = binary.Write(&frame, binary.LittleEndian, uint32(len(payload)))
	frame.Write(payload)
	return frame.Bytes()
}

func decodeS3LogStream(data []byte, out chan interface{}) {
	i := 0
	for {
		if i+4 > len(data) {
			return
		}
		n := int(binary.LittleEndian.Uint32(data[i : i+4]))
		i += 4
		if n <= 0 || i+n > len(data) {
			return
		}
		payload := data[i : i+n]
		i += n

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
			var commit s3EncCommit
			if json.Unmarshal(payload, &commit) == nil && commit.TxID != "" {
				out <- LogEntryCommit{txID: commit.TxID}
			}
		case "delete":
			var d s3EncDelete
			if json.Unmarshal(payload, &d) == nil {
				out <- LogEntryDelete{idx: uint32(d.Idx), txID: d.TxID}
			}
		case "undelete":
			var d s3EncDelete
			if json.Unmarshal(payload, &d) == nil {
				out <- LogEntryUndelete{idx: uint32(d.Idx), txID: d.TxID}
			}
		case "insert", "insert_hidden", "insert-v2", "insert_hidden-v2":
			var ins s3EncInsert
			if json.Unmarshal(payload, &ins) == nil {
				values := unmarshalPersistedRows(ins.Values, head.T == "insert-v2" || head.T == "insert_hidden-v2")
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

func collectS3LogStreamCommits(data []byte, committed map[string]struct{}) {
	for i := 0; i+4 <= len(data); {
		n := int(binary.LittleEndian.Uint32(data[i : i+4]))
		i += 4
		if n <= 0 || i+n > len(data) {
			return
		}
		payload := data[i : i+n]
		i += n
		var commit s3EncCommit
		if json.Unmarshal(payload, &commit) == nil && commit.T == "commit" && commit.TxID != "" {
			committed[commit.TxID] = struct{}{}
		}
	}
}

func (w *S3Logfile) Write(logentry interface{}) {
	frame := encodeS3LogEntry(logentry)
	if len(frame) == 0 {
		return
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	w.buf.Write(frame)

	if w.buf.Len() >= w.flushEveryBytes {
		if err := w.flushLocked(false); err != nil {
			raisePersistenceFailure(w.s.BackendName(), w.s.prefix, "log.write", err)
		}
	}
}

func (w *S3Logfile) Flush(durable bool) {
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

func (w *S3Logfile) Close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.flushLocked(true); err != nil {
		raisePersistenceFailure(w.s.BackendName(), w.s.prefix, "log.close", err)
	}
}

func (w *S3Logfile) flushLocked(force bool) error {
	if w.buf.Len() == 0 {
		return nil
	}

	const maxSeg = 64 * 1024 * 1024
	if w.offset+uint64(w.buf.Len()) > maxSeg {
		// Roll over to next segment
		next := w.seg + 1
		nextKey := w.s.key(fmt.Sprintf("%s.log.%08d", w.shard, next))

		segs, manifestExists, err := listS3LogSegments(w.s, w.shard)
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
		// Publish the immutable new segment before the manifest can make it
		// visible. A crash before the manifest PUT only leaves an orphan; a
		// crash afterwards always leaves a readable manifest generation.
		if _, err := w.s.client.PutObject(context.Background(), &s3.PutObjectInput{
			Bucket: aws.String(w.s.factory.Bucket),
			Key:    aws.String(nextKey),
			Body:   bytes.NewReader(w.buf.Bytes()),
		}); err != nil {
			return err
		}
		if err := writeS3LogManifest(w.s, w.shard, all); err != nil {
			return err
		}

		w.seg = next
		w.key = nextKey
		w.offset = uint64(w.buf.Len())
		w.buf.Reset()
		return nil
	}

	// S3 doesn't support append, so we need to read-modify-write for logs
	// For efficiency, we keep a local buffer and write the full segment
	var existing []byte
	if w.offset > 0 {
		resp, err := w.s.client.GetObject(context.Background(), &s3.GetObjectInput{
			Bucket: aws.String(w.s.factory.Bucket),
			Key:    aws.String(w.key),
		})
		if err != nil {
			return err
		}
		existing, err = io.ReadAll(resp.Body)
		closeErr := resp.Body.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
	}

	if uint64(len(existing)) < w.offset {
		return fmt.Errorf("log segment is shorter than its known offset: got %d, want at least %d", len(existing), w.offset)
	}
	// PUT has an ambiguous outcome when the server stores the object but its
	// response is lost. Replacing from the last acknowledged logical offset
	// makes a retry idempotent instead of duplicating the buffered frames.
	newData := make([]byte, 0, int(w.offset)+w.buf.Len())
	newData = append(newData, existing[:w.offset]...)
	newData = append(newData, w.buf.Bytes()...)
	_, err := w.s.client.PutObject(context.Background(), &s3.PutObjectInput{
		Bucket: aws.String(w.s.factory.Bucket),
		Key:    aws.String(w.key),
		Body:   bytes.NewReader(newData),
	})
	if err != nil {
		return err
	}

	w.offset += uint64(w.buf.Len())
	w.buf.Reset()

	if force {
		time.Sleep(0) // placeholder
	}
	return nil
}
