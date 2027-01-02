/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package usage

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"hash/crc32"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The spool is the recorder's queue kept on disk, so a record the handler submitted outlives the process.
// The design and what it does not cover are in docs/superpowers/specs/2026-12-09-usage-spool-design.md.

const (
	// segmentBytes is the size past which the next frame starts a new segment.
	// A segment is deleted only when every frame in it is written, so this bounds the written frames left on disk.
	segmentBytes = 4 << 20
	// maxFramePayload refuses a length no record can have, so a corrupt length is not read as a huge frame.
	maxFramePayload = 64 << 10
	// frameHeader is the payload length then its CRC-32C, both little-endian uint32.
	frameHeader = 8
	// readChunk bounds one read of a segment; it holds many whole frames, and always at least one.
	readChunk = 1 << 20
	// segmentPrefix and segmentSuffix name a segment file; the number between them orders the segments.
	segmentPrefix = "usage-spool-"
	segmentSuffix = ".log"
	// checkpointName holds the position the writer has settled up to, so a restart does not replay settled frames.
	checkpointName = "usage-spool.checkpoint"
	// firstReadRetry is the first wait after a failed open or read of a segment; it doubles up to maxRetryWait.
	firstReadRetry = 100 * time.Millisecond
)

// spoolFormat is the first byte of every frame's payload, so a frame of another format is recognised rather than
// decoded as this one.
// Format 1, never released, had no such byte: its payloads begin with '{'.
// Format 2 stores the request id and model as bytes.
const spoolFormat byte = 2

// ErrSpoolFull is returned for a record the spool has no room for; the recorder counts it lost.
var ErrSpoolFull = errors.New("usage spool is full")

var errSpoolClosed = errors.New("usage spool is closed")

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// spoolRecord is a Record as one frame holds it.
// Times are Unix nanoseconds, which is what the store keeps, so a replayed record is stored with the same content.
// The cost is a JSON number, which Go encodes as the shortest string that reads back as the same float64.
// The request id and model are bytes, which JSON carries as base64, because both come from the caller and a JSON
// string would replace any byte that is not UTF-8 and store a different id than the memory queue does.
type spoolRecord struct {
	EntryID       string   `json:"entryId"`
	RequestID     []byte   `json:"requestId"`
	Tenant        string   `json:"tenant"`
	Model         []byte   `json:"model"`
	Status        int      `json:"status"`
	Outcome       string   `json:"outcome"`
	CutShort      string   `json:"cutShort"`
	Accuracy      string   `json:"accuracy"`
	InputTokens   int64    `json:"inputTokens"`
	OutputTokens  int64    `json:"outputTokens"`
	ContentEvents int64    `json:"contentEvents"`
	CostUSD       *float64 `json:"costUSD"`
	PriceSource   string   `json:"priceSource"`
	StartedAt     int64    `json:"startedAt"`
	EndedAt       int64    `json:"endedAt"`
	// TraceID is absent from a frame an older binary wrote, which reads back as no trace.
	TraceID string `json:"traceId,omitempty"`
	// CachedInputTokens is absent from a frame an older binary wrote, which reads back as not reported.
	CachedInputTokens *int64 `json:"cachedInputTokens,omitempty"`
}

func encodeFrame(r Record) ([]byte, error) {
	payload, err := json.Marshal(spoolRecord{EntryID: r.EntryID, RequestID: []byte(r.RequestID), Tenant: r.Tenant,
		Model: []byte(r.Model), Status: r.Status, Outcome: r.Outcome, CutShort: r.CutShort, Accuracy: r.Accuracy,
		InputTokens: r.InputTokens, OutputTokens: r.OutputTokens, ContentEvents: r.ContentEvents, CostUSD: r.CostUSD,
		PriceSource: r.PriceSource, StartedAt: r.StartedAt.UnixNano(), EndedAt: r.EndedAt.UnixNano(), TraceID: r.TraceID,
		CachedInputTokens: r.CachedInputTokens})
	if err != nil {
		return nil, fmt.Errorf("encode usage spool frame: %w", err)
	}
	payload = append([]byte{spoolFormat}, payload...)
	if len(payload) > maxFramePayload {
		return nil, fmt.Errorf("usage spool frame of %d bytes is over the %d-byte bound", len(payload), maxFramePayload)
	}
	frame := make([]byte, frameHeader+len(payload))
	binary.LittleEndian.PutUint32(frame[0:4], uint32(len(payload)))
	binary.LittleEndian.PutUint32(frame[4:8], crc32.Checksum(payload, castagnoli))
	copy(frame[frameHeader:], payload)
	return frame, nil
}

func decodePayload(payload []byte) (Record, error) {
	if payload[0] != spoolFormat {
		return Record{}, fmt.Errorf("usage spool frame is in format %d, and this binary reads %d", payload[0], spoolFormat)
	}
	var s spoolRecord
	if err := json.Unmarshal(payload[1:], &s); err != nil {
		return Record{}, fmt.Errorf("decode usage spool frame: %w", err)
	}
	return Record{EntryID: s.EntryID, RequestID: string(s.RequestID), Tenant: s.Tenant, Model: string(s.Model),
		Status: s.Status, Outcome: s.Outcome, CutShort: s.CutShort, Accuracy: s.Accuracy, InputTokens: s.InputTokens,
		OutputTokens: s.OutputTokens, ContentEvents: s.ContentEvents, CostUSD: s.CostUSD, PriceSource: s.PriceSource,
		StartedAt: time.Unix(0, s.StartedAt).UTC(), EndedAt: time.Unix(0, s.EndedAt).UTC(), TraceID: s.TraceID,
		CachedInputTokens: s.CachedInputTokens}, nil
}

// frameStatus says what nextFrame found at the start of b.
type frameStatus int

const (
	// frameWhole is a frame whose CRC matches.
	frameWhole frameStatus = iota
	// frameShort is a frame b does not hold all of: the end of what was written, or the end of a read chunk.
	frameShort
	// frameBad is a length out of range or a CRC mismatch, so nothing from here on can be framed.
	frameBad
)

// nextFrame reads the frame at the start of b and returns its payload and its whole length.
func nextFrame(b []byte) ([]byte, int, frameStatus) {
	if len(b) < frameHeader {
		return nil, 0, frameShort
	}
	n := int(binary.LittleEndian.Uint32(b[0:4]))
	if n == 0 || n > maxFramePayload {
		return nil, 0, frameBad
	}
	if len(b) < frameHeader+n {
		return nil, 0, frameShort
	}
	payload := b[frameHeader : frameHeader+n]
	if crc32.Checksum(payload, castagnoli) != binary.LittleEndian.Uint32(b[4:8]) {
		return nil, 0, frameBad
	}
	return payload, frameHeader + n, frameWhole
}

// segment is one spool file.
type segment struct {
	num  uint64
	path string
	// sealed is set when no frame will be appended to the segment again.
	sealed bool
	// w is the append handle.
	// A sealed segment keeps it until the fsync loop has synced what was written to it, so the roll that sealed it
	// does not sync on the request path.
	w *os.File
	// dirty is set by an append the fsync loop has not synced yet, and set again when that sync fails.
	dirty bool
	// syncing counts fsyncs of w in flight, so a seal does not close the handle under one.
	syncing int
	// removed is set once the file is deleted, so a sync that then finds its handle closed is not a failure.
	removed bool
	// r is the writer goroutine's read handle, opened when it first reads the segment.
	r segmentReader
	// size is the bytes of whole frames, the only bytes a reader may read.
	size int64
	// frames is how many whole frames size holds, so damage the reader meets is counted as the records it hides.
	frames int64
}

// segmentReader is what the writer reads a segment through; tests replace it to make a read fail.
type segmentReader interface {
	io.ReaderAt
	io.Closer
}

// spoolMark is the position just past the last frame of a batch the writer took.
type spoolMark struct {
	num uint64
	off int64
	// prefix is the digest of every byte of the segment the writer read before off, and zero when the writer passed
	// over damage to reach off, so those bytes are not what it read.
	// An offset alone does not say what lies before it: a file shortened and then appended to can put another record's
	// frame at the same boundary, and a restart that trusted the offset would skip that record unread.
	// The frame ending at off is not enough either: the reader resumes at its own offset after a cut, so records
	// appended at the shortened end before that offset were never read, though the frame it then reads is genuine.
	prefix prefixDigest
}

// prefixDigest identifies the bytes from a segment's start: the first 16 bytes of their SHA-256.
// A CRC-32 would let a different prefix pass for the settled one about once in four billion replacements; this does
// not in practice.
type prefixDigest [16]byte

func sumOf(h hash.Hash) prefixDigest {
	return prefixDigest(h.Sum(nil)[:16])
}

// Spool is a bounded queue of records in append-only segment files.
//
// Submit appends one frame with one write and never waits for the writer, so the request path pays a write to the
// page cache and, only when the fsync interval is 0, an fsync.
// The writer reads frames back in the order they were appended and forgets them only once they are settled.
type Spool struct {
	dir       string
	maxBytes  int64
	syncEvery time.Duration
	// segBytes is segmentBytes, replaceable in tests so a roll does not need megabytes of records.
	segBytes int64

	// mu guards everything below up to the reader's fields.
	mu     sync.Mutex
	segs   []*segment
	total  int64
	closed bool
	// dirDirty is set when a segment was created and the directory not yet synced, so the name survives a crash.
	dirDirty bool
	// committed is how far the writer has settled; segments wholly before it are deleted.
	committed spoolMark

	// wake tells a waiting reader a frame was appended; stop tells it and the fsync loop that the spool is closing.
	wake     chan struct{}
	stop     chan struct{}
	syncDone chan struct{}

	// The reader's position, touched only by the writer goroutine: the segment, the byte offset, and how many frames
	// of the segment lie before it.
	rnum    uint64
	roff    int64
	rframes int64
	// rhash holds every byte the reader consumed from the start of its segment, so each mark carries their digest.
	// It is nil once the reader passed over damage in this segment, because what lies before its offset is then not
	// what it read.
	rhash hash.Hash
	// rbuf is the reader's chunk, kept between reads; decoding copies every string out of it.
	rbuf []byte
	// retry is the wait after the next failed open or read; it is reset by a read that succeeds.
	retry time.Duration

	recovered int64
	torn      int64
	// onCorrupt is told about frames the writer could not read back, which the recorder counts lost.
	onCorrupt func(n int64, err error)
	// onIOError hears about a failed fsync, read, checkpoint or delete, none of which loses a record by itself.
	onIOError func(error)

	// checkpointProblem says why a checkpoint found at open was not trusted, for the operator's log.
	checkpointProblem error
	// openErrs are the deletes that failed during the open, reported once the hooks are attached.
	openErrs []error

	// The file operations, replaceable in tests that need one to fail.
	fsync    func(*os.File) error
	openRead func(string) (segmentReader, error)
	remove   func(string) error
}

// OpenSpool opens the spool in dir, creating it when absent, and takes back every whole frame a previous process
// left there and had not settled.
//
// A frame cut short or failing its CRC ends what can be read of its segment, so the segment is truncated there and
// one record is counted torn.
// One is a lower bound: a damaged tail can hold more than one frame, and nothing in it can be framed to count them.
// The checkpoint says how far the previous process settled, and frames before it are not taken back.
// They are in the ledger already, and retention may have deleted their rows since, so replaying them would insert
// them again under a new seq.
// syncEvery is how often the spool is fsynced; 0 fsyncs every frame before Submit returns.
func OpenSpool(dir string, maxBytes int64, syncEvery time.Duration) (*Spool, error) {
	return openSpoolWith(dir, maxBytes, syncEvery, os.Remove)
}

// openSpoolWith is OpenSpool with the delete replaceable, so a test can make a delete during the open fail.
func openSpoolWith(dir string, maxBytes int64, syncEvery time.Duration, remove func(string) error) (*Spool, error) {
	if maxBytes <= frameHeader {
		return nil, fmt.Errorf("usage spool %s: the byte bound %d holds no record", dir, maxBytes)
	}
	if syncEvery < 0 {
		return nil, fmt.Errorf("usage spool %s: the fsync interval must not be negative", dir)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create usage spool %s: %w", dir, err)
	}
	s := &Spool{dir: dir, maxBytes: maxBytes, syncEvery: syncEvery, segBytes: segmentBytes,
		wake: make(chan struct{}, 1), stop: make(chan struct{}), syncDone: make(chan struct{}),
		fsync: (*os.File).Sync, openRead: func(p string) (segmentReader, error) { return os.Open(p) }, remove: remove}
	cp, hasCP, problem, err := readCheckpoint(dir)
	if err != nil {
		return nil, err
	}
	s.checkpointProblem = problem
	nums, err := segmentNumbers(dir)
	if err != nil {
		return nil, err
	}
	next := uint64(1)
	if hasCP {
		// A checkpoint can outlive every segment it names, and a new segment numbered below it would be skipped.
		next = cp.num + 1
	}
	var start spoolMark
	var startFrames int64
	var startHash hash.Hash
	for _, num := range nums {
		next = max(next, num+1)
		if hasCP && num < cp.num {
			// Wholly settled before the checkpoint was written, and not yet deleted when the process stopped.
			path := s.segmentPath(num)
			err := s.remove(path)
			if err == nil || errors.Is(err, fs.ErrNotExist) {
				continue
			}
			// A file that will not go away is settled all the same, and refusing to start over it would stop the gateway
			// for a file it never reads.
			// So it is kept ahead of the reader, its bytes stay in the bound, and pruning deletes it later.
			fi, serr := os.Stat(path)
			if serr != nil {
				return nil, fmt.Errorf("remove settled usage spool segment %s: %w", path, errors.Join(err, serr))
			}
			s.openErrs = append(s.openErrs, fmt.Errorf("remove settled usage spool segment %s: %w", path, err))
			s.segs = append(s.segs, &segment{num: num, path: path, sealed: true, size: fi.Size()})
			s.total += fi.Size()
			continue
		}
		var segCP *spoolMark
		if hasCP && num == cp.num {
			segCP = &cp
		}
		seg, rs, torn, err := s.recoverSegment(num, segCP)
		if err != nil {
			return nil, err
		}
		s.torn += torn
		if seg == nil {
			continue
		}
		// The reader starts at the first segment taken back, never at a settled one kept only because it would not go.
		if start.num == 0 {
			start, startFrames, startHash = spoolMark{num: num, off: rs.from}, rs.before, rs.hash
		}
		s.recovered += seg.frames - rs.before
		s.segs = append(s.segs, seg)
		s.total += seg.size
	}
	if err := s.newSegment(next, true); err != nil {
		return nil, err
	}
	if start.num == 0 {
		start, startHash = spoolMark{num: s.active().num}, sha256.New()
	}
	s.rnum, s.roff, s.rframes, s.rhash = start.num, start.off, startFrames, startHash
	s.committed = start
	return s, nil
}

func segmentNumbers(dir string) ([]uint64, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read usage spool %s: %w", dir, err)
	}
	var nums []uint64
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, segmentPrefix) || !strings.HasSuffix(name, segmentSuffix) {
			continue
		}
		num, err := strconv.ParseUint(strings.TrimSuffix(strings.TrimPrefix(name, segmentPrefix), segmentSuffix), 10, 64)
		if err != nil {
			continue
		}
		nums = append(nums, num)
	}
	// ReadDir returns names sorted, and segmentPath pads the number to a fixed width, so name order is number order.
	return nums, nil
}

// segmentPath pads the number so that sorting the names, as ReadDir does, sorts the segments.
func (s *Spool) segmentPath(num uint64) string {
	return filepath.Join(s.dir, fmt.Sprintf("%s%020d%s", segmentPrefix, num, segmentSuffix))
}

// readCheckpoint returns the settled position a previous process recorded.
// A missing checkpoint is no checkpoint.
// One that exists and cannot be read is an error, because reading it as absent would replay settled records, and
// retention may have deleted their rows since.
// One whose contents do not parse or whose checksum does not match is not trusted: it is reported as the problem, and
// the restart replays every segment, which can replay settled records but never deletes an unsettled one.
func readCheckpoint(dir string) (spoolMark, bool, error, error) {
	b, err := os.ReadFile(filepath.Join(dir, checkpointName))
	if errors.Is(err, fs.ErrNotExist) {
		return spoolMark{}, false, nil, nil
	}
	if err != nil {
		return spoolMark{}, false, nil, fmt.Errorf("read usage spool checkpoint: %w", err)
	}
	m, ok := parseCheckpoint(string(b))
	if !ok {
		return spoolMark{}, false, fmt.Errorf("usage spool checkpoint %q does not verify, so every segment is replayed", b),
			nil
	}
	return m, true, nil, nil
}

// parseCheckpoint reads "num off prefix sum", and reports false for anything else, a bad sum included.
func parseCheckpoint(s string) (spoolMark, bool) {
	f := strings.Fields(s)
	if len(f) != 4 {
		return spoolMark{}, false
	}
	num, err1 := strconv.ParseUint(f[0], 10, 64)
	off, err2 := strconv.ParseInt(f[1], 10, 64)
	prefix, err3 := hex.DecodeString(f[2])
	sum, err4 := strconv.ParseUint(f[3], 10, 32)
	if errors.Join(err1, err2, err3, err4) != nil || num == 0 || off < 0 || len(prefix) != len(prefixDigest{}) {
		return spoolMark{}, false
	}
	m := spoolMark{num: num, off: off, prefix: prefixDigest(prefix)}
	if uint32(sum) != checkpointSum(m) {
		return spoolMark{}, false
	}
	return m, true
}

// checkpointBody is the checkpoint's content before its sum.
func checkpointBody(m spoolMark) string {
	return fmt.Sprintf("%d %d %s", m.num, m.off, hex.EncodeToString(m.prefix[:]))
}

// checkpointSum is the CRC-32C of the checkpoint's content, so a damaged digit is caught rather than obeyed.
func checkpointSum(m spoolMark) uint32 {
	return crc32.Checksum([]byte(checkpointBody(m)), castagnoli)
}

// CheckpointProblem says why a checkpoint found at open was not trusted, or is nil.
func (s *Spool) CheckpointProblem() error { return s.checkpointProblem }

// writeCheckpoint records m by writing a new file and renaming it over the old, so a crash leaves one or the other.
// It is not fsynced: a process that dies keeps it in the page cache, and an older one after a node crash only
// replays more, which the entry ids make harmless unless retention ran in between.
func (s *Spool) writeCheckpoint(m spoolMark) error {
	tmp := filepath.Join(s.dir, checkpointName+".tmp")
	if err := os.WriteFile(tmp, fmt.Appendf(nil, "%s %d\n", checkpointBody(m), checkpointSum(m)), 0o600); err != nil {
		return fmt.Errorf("write usage spool checkpoint: %w", err)
	}
	if err := os.Rename(tmp, filepath.Join(s.dir, checkpointName)); err != nil {
		return fmt.Errorf("replace usage spool checkpoint: %w", err)
	}
	return nil
}

// readStart is where the reader starts in a recovered segment: the offset, how many frames lie before it, and the
// running digest of the bytes before it, which the next mark extends.
type readStart struct {
	from, before int64
	hash         hash.Hash
}

// recoverSegment reads a segment a previous process left, cuts off anything after its last whole frame, and returns
// nil for a segment with no whole frame, which it deletes.
// cp is the checkpoint when it names this segment, or nil.
// It also returns where to start reading.
// The checkpoint is trusted only where a whole frame ends at its offset and every byte before it is the bytes the
// writer read there, by digest.
// Anywhere else the whole segment is taken back, which replays more and never hides a record.
// A matching offset alone is not enough: a file shortened and then appended to can end another record's frame at the
// same boundary.
// The frame ending there is not enough either: the reader resumes at its old offset after a cut, so it can read a
// genuine record there while the records appended before it at the shortened end were never read.
// An offset past the last whole frame says nothing about the bytes after it either: a record appended at the end of a
// file shortened since lands there too, so they are counted torn.
// A segment the writer settled to its end is not read here at all, because done names the next segment for it.
func (s *Spool) recoverSegment(num uint64, cp *spoolMark) (*segment, readStart, int64, error) {
	path := s.segmentPath(num)
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, readStart{}, 0, fmt.Errorf("read usage spool segment %s: %w", path, err)
	}
	var off int
	var frames int64
	rs := readStart{hash: sha256.New()}
	h := sha256.New()
	for off < len(b) {
		payload, n, st := nextFrame(b[off:])
		if st != frameWhole {
			break
		}
		if payload[0] != spoolFormat {
			// Read as this format, its fields would be wrong or fail to decode and be counted lost.
			// Neither is what was served, so the operator decides what to do with the directory.
			return nil, readStart{}, 0, fmt.Errorf("usage spool segment %s holds a frame in another format (first byte "+
				"%#x, this binary writes %d); move the directory aside to start with an empty spool", path, payload[0],
				spoolFormat)
		}
		h.Write(b[off : off+n])
		off += n
		frames++
		if cp != nil && int64(off) == cp.off && cp.prefix != (prefixDigest{}) && sumOf(h) == cp.prefix {
			rs = readStart{from: cp.off, before: frames, hash: sha256.New()}
			rs.hash.Write(b[:off])
		}
	}
	var torn int64
	if off < len(b) {
		torn = 1
		if err := truncateSynced(path, int64(off)); err != nil {
			return nil, readStart{}, 0, err
		}
	}
	if off == 0 {
		if err := s.remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			// It holds nothing to read, so one that will not go away is kept as an empty segment for pruning to delete
			// later, rather than stopping the gateway from starting.
			s.openErrs = append(s.openErrs, fmt.Errorf("remove empty usage spool segment %s: %w", path, err))
			return &segment{num: num, path: path, sealed: true}, rs, torn, nil
		}
		return nil, readStart{}, torn, nil
	}
	return &segment{num: num, path: path, sealed: true, size: int64(off), frames: frames}, rs, torn, nil
}

func truncateSynced(path string, size int64) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return fmt.Errorf("open usage spool segment %s to cut its torn tail: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	if err := f.Truncate(size); err != nil {
		return fmt.Errorf("cut the torn tail of usage spool segment %s: %w", path, err)
	}
	return f.Sync()
}

// newSegment creates the next active segment.
// The directory is fsynced so the file's name survives a crash: at once when syncNow or every record is fsynced,
// otherwise by the fsync loop, so a roll on the request path does not wait for it.
// It must be called with mu held, or before the spool is shared.
func (s *Spool) newSegment(num uint64, syncNow bool) error {
	path := s.segmentPath(num)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("create usage spool segment %s: %w", path, err)
	}
	if syncNow || s.syncEvery == 0 {
		if err := s.syncDir(); err != nil {
			_ = f.Close()
			_ = s.remove(path)
			return err
		}
	} else {
		s.dirDirty = true
	}
	s.segs = append(s.segs, &segment{num: num, path: path, w: f})
	return nil
}

func (s *Spool) syncDir() error {
	d, err := os.Open(s.dir)
	if err != nil {
		return fmt.Errorf("open usage spool %s to sync it: %w", s.dir, err)
	}
	defer func() { _ = d.Close() }()
	if err := s.fsync(d); err != nil {
		return fmt.Errorf("sync usage spool %s: %w", s.dir, err)
	}
	return nil
}

// attach sets the hooks and starts the fsync loop.
// The loop starts only here, so it never reads a hook while the recorder is still setting it.
func (s *Spool) attach(onCorrupt func(int64, error), onIOError func(error)) {
	s.onCorrupt, s.onIOError = onCorrupt, onIOError
	for _, err := range s.openErrs {
		s.ioError(err)
	}
	if s.syncEvery > 0 {
		go s.syncLoop()
	} else {
		close(s.syncDone)
	}
}

func (s *Spool) ioError(err error) {
	if s.onIOError != nil {
		s.onIOError(err)
	}
}

// Recovered is how many whole records OpenSpool found left by a previous process past its checkpoint.
// Some of them may already be in the ledger; writing them again inserts nothing, because the entry id is the key.
func (s *Spool) Recovered() int64 { return s.recovered }

// Torn is how many damaged segment tails OpenSpool cut off, each counted as one lost record.
func (s *Spool) Torn() int64 { return s.torn }

func (s *Spool) active() *segment { return s.segs[len(s.segs)-1] }

// seal marks the active segment sealed.
// With the fsync interval it keeps its handle until the fsync loop has synced its last writes, so the request that
// seals it does not wait for a disk sync.
// It must be called with mu held.
func (s *Spool) seal() {
	a := s.active()
	a.sealed = true
	s.closeIfSynced(a)
}

// closeIfSynced closes a sealed segment's append handle once nothing written to it waits for a sync and no sync of it
// is in flight.
// It must be called with mu held.
func (s *Spool) closeIfSynced(seg *segment) {
	if seg.sealed && seg.w != nil && !seg.dirty && seg.syncing == 0 {
		_ = seg.w.Close()
		seg.w = nil
	}
}

// roll seals the active segment and starts the next one.
// It must be called with mu held.
func (s *Spool) roll() error {
	a := s.active()
	if !a.sealed {
		s.seal()
	}
	if err := s.newSegment(a.num+1, false); err != nil {
		return err
	}
	// The sealed segment may already be wholly settled, and nothing else would delete it until the next batch is.
	s.pruneSettled()
	return nil
}

// put appends one record and wakes the writer.
// visible is called once the frame is on file and before the writer can read it, and only then.
func (s *Spool) put(r Record, visible func()) error {
	frame, err := encodeFrame(r)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errSpoolClosed
	}
	// The bound is checked before the write, so a record that does not fit is never half on disk.
	// An active segment whose frames are all settled still holds their bytes, and with a bound below the roll size it
	// would refuse every record though the writer had kept up, so it is rolled away first.
	if s.total+int64(len(frame)) > s.maxBytes {
		// Settled sealed segments can be left on disk by a restart, or by a delete that failed once, with no batch to
		// come whose done would prune them.
		s.pruneSettled()
		if a := s.active(); s.total+int64(len(frame)) > s.maxBytes && a.size > 0 && settledThrough(a, s.committed) {
			if err := s.roll(); err != nil {
				return err
			}
		}
		if s.total+int64(len(frame)) > s.maxBytes {
			return ErrSpoolFull
		}
	}
	a := s.active()
	if a.sealed || a.size >= s.segBytes {
		if err := s.roll(); err != nil {
			return err
		}
		a = s.active()
	}
	if _, err := a.w.Write(frame); err != nil {
		// A partial frame would end what any reader can frame of this segment, and every later frame with it.
		// So it is cut off, and the segment is sealed in case the cut failed too; the next record starts a new one.
		_ = a.w.Truncate(a.size)
		s.seal()
		return fmt.Errorf("append to usage spool segment %s: %w", a.path, err)
	}
	if s.syncEvery == 0 {
		// The frame is written whether or not the fsync succeeds, and the writer will read it, so it is not lost.
		// Reporting the record as refused here would count a record lost that the ledger then holds.
		if err := s.fsync(a.w); err != nil {
			s.ioError(fmt.Errorf("sync usage spool segment %s: %w", a.path, err))
		}
	} else {
		a.dirty = true
	}
	// The recorder counts the record pending here, under mu, before size makes it readable: the writer cannot settle
	// a record the recorder has not counted yet.
	if visible != nil {
		visible()
	}
	a.size += int64(len(frame))
	a.frames++
	s.total += int64(len(frame))
	select {
	case s.wake <- struct{}{}:
	default:
	}
	return nil
}

// syncLoop runs syncPending once per interval, and once more when the spool closes.
// The last pass runs at close, not when the writer releases the spool, because a writer stuck on the store through
// the exit deadline would otherwise leave accepted frames unsynced past the interval.
func (s *Spool) syncLoop() {
	defer close(s.syncDone)
	t := time.NewTicker(s.syncEvery)
	defer t.Stop()
	for {
		select {
		case <-s.stop:
			s.syncPending()
			return
		case <-t.C:
		}
		s.syncPending()
	}
}

// syncPending fsyncs every segment written since its last sync, and the directory when a segment was created.
// The fsyncs run outside mu, so a slow disk delays the next sync and never a Submit.
// A segment being synced counts the sync in flight, so a seal meanwhile keeps its handle open.
// A sync that fails marks its own segment again, so the next pass retries it even when nothing new is written.
func (s *Spool) syncPending() {
	s.mu.Lock()
	var segs []*segment
	var files []*os.File
	for _, seg := range s.segs {
		if seg.dirty && seg.w != nil {
			seg.dirty = false
			seg.syncing++
			segs, files = append(segs, seg), append(files, seg.w)
		}
	}
	dir := s.dirDirty
	s.dirDirty = false
	s.mu.Unlock()
	if dir {
		if err := s.syncDir(); err != nil {
			s.ioError(err)
			s.mu.Lock()
			s.dirDirty = true
			s.mu.Unlock()
		}
	}
	for i, seg := range segs {
		err := s.fsync(files[i])
		s.mu.Lock()
		seg.syncing--
		failed := err != nil && !seg.removed
		if failed {
			seg.dirty = true
		}
		s.closeIfSynced(seg)
		s.mu.Unlock()
		if failed {
			s.ioError(fmt.Errorf("sync usage spool segment %s: %w", seg.path, err))
		}
	}
}

func (s *Spool) find(num uint64) *segment {
	for _, seg := range s.segs {
		if seg.num == num {
			return seg
		}
	}
	return nil
}

// take blocks until frames are readable, and returns up to most of them with the mark to pass to done.
// It returns no records once the spool is closed and every frame has been read, or once it is closed and a segment
// cannot be read, which leaves that segment for the next start.
func (s *Spool) take(most int) ([]Record, any) {
	for {
		s.mu.Lock()
		seg := s.find(s.rnum)
		if seg == nil {
			// done deletes a segment only once it was read to its end, so the reader goes on with the next one.
			// It is not the oldest one left: a settled segment whose delete failed can still lie before it.
			seg = s.segs[slices.IndexFunc(s.segs, func(g *segment) bool { return g.num > s.rnum })]
			s.readFrom(seg)
		}
		// A sealed segment read to its end hands the reader on to the next one.
		for seg.sealed && s.roff >= seg.size && seg != s.active() {
			i := slices.Index(s.segs, seg)
			seg = s.segs[i+1]
			s.readFrom(seg)
		}
		limit, limitFrames := seg.size, seg.frames
		closed := s.closed
		s.mu.Unlock()
		if s.roff < limit {
			from := s.roff
			recs, off, frames, prefix, err := s.read(seg, limit, limitFrames, most)
			if err != nil {
				// The file could not be opened or read, which says nothing about its frames, so none is counted lost and
				// the reader stays where it is.
				s.ioError(err)
				if closed {
					return nil, nil
				}
				s.retry = min(max(s.retry*2, firstReadRetry), maxRetryWait)
				select {
				case <-time.After(s.retry):
				case <-s.stop:
				}
				continue
			}
			s.retry = 0
			s.roff, s.rframes = off, s.rframes+frames
			if len(recs) > 0 {
				return recs, spoolMark{num: seg.num, off: off, prefix: prefix}
			}
			// Only undecodable or damaged frames were in reach; each was counted lost, which settles it.
			// No batch carries them to done, so they are settled here, or a bound they fill would refuse every record until
			// a restart.
			s.mu.Lock()
			settled := s.settledBefore(seg, from)
			s.mu.Unlock()
			if settled {
				// Past damage the bytes before the mark are not what the writer read, so prefix is zero and a restart
				// will not trust it.
				s.done(spoolMark{num: seg.num, off: off, prefix: prefix})
			}
			continue
		}
		if closed {
			return nil, nil
		}
		select {
		case <-s.wake:
		case <-s.stop:
		}
	}
}

// read decodes up to most frames of seg from the reader's offset, never past limit, and returns them with the offset
// after the last frame it consumed and how many frames it consumed.
// An error means the file could not be opened or read, and nothing was consumed.
// Bytes before limit were written whole and are never rewritten, so they are read without holding mu.
// limitFrames is how many frames lie before limit, so damage that hides the rest of them is counted as that many.
// prefix is the digest of every byte of the segment before the returned offset, and zero when the reader passed over
// damage to reach it.
func (s *Spool) read(seg *segment, limit, limitFrames int64, most int) ([]Record, int64, int64, prefixDigest, error) {
	if seg.r == nil {
		f, err := s.openRead(seg.path)
		if err != nil {
			return nil, s.roff, 0, prefixDigest{}, fmt.Errorf("open usage spool segment %s: %w", seg.path, err)
		}
		seg.r = f
	}
	if s.rbuf == nil {
		s.rbuf = make([]byte, readChunk)
	}
	want := min(limit-s.roff, readChunk)
	n, err := seg.r.ReadAt(s.rbuf[:want], s.roff)
	if err != nil && !errors.Is(err, io.EOF) {
		// A handle can fail for good, as a stale one on a remounted volume does, while the path opens again.
		_ = seg.r.Close()
		seg.r = nil
		return nil, s.roff, 0, prefixDigest{}, fmt.Errorf("read usage spool segment %s: %w", seg.path, err)
	}
	// Only the bytes read are this offset's; the rest of the buffer holds an earlier read's.
	buf := s.rbuf[:n]
	// A file shorter than what was written to it lost its tail, and a frame running past what was written was damaged.
	// Either way the bytes are not coming, unlike a frame cut by the end of a read chunk.
	atLimit := s.roff+int64(n) == limit
	damaged := int64(n) < want
	var recs []Record
	var consumed int64
	// undecodable holds each frame's decode error until the segment is sealed, so no loss is reported while a
	// segment known to be short still takes appends.
	var undecodable []error
	p := 0
	for len(recs) < most {
		payload, fn, st := nextFrame(buf[p:])
		if st == frameShort {
			damaged = damaged || (p < len(buf) && atLimit)
			break
		}
		if st == frameBad {
			damaged = true
			break
		}
		p += fn
		consumed++
		r, err := decodePayload(payload)
		if err != nil {
			// The CRC matched, so the frame's extent is known and only this one record is lost.
			undecodable = append(undecodable, err)
			continue
		}
		recs = append(recs, r)
	}
	if damaged {
		// Appends to a segment found shorter than what was written land at its real end, behind the reader.
		// So the segment is retired before any loss is reported, and a Submit while the loss is published starts a new
		// one.
		s.mu.Lock()
		if seg == s.active() && !seg.sealed {
			s.seal()
		}
		s.mu.Unlock()
	}
	if s.onCorrupt != nil {
		for _, err := range undecodable {
			s.onCorrupt(1, err)
		}
	}
	if damaged && len(recs) == 0 {
		// Nothing past here can be framed, so the rest of what was written to this segment is skipped.
		// Each frame it hides was a record Submit took, so each is counted lost.
		if s.onCorrupt != nil {
			s.onCorrupt(max(limitFrames-s.rframes-consumed, 1),
				fmt.Errorf("usage spool segment %s is damaged at byte %d", seg.path, s.roff+int64(p)))
		}
		s.rhash = nil
		return nil, limit, limitFrames - s.rframes, prefixDigest{}, nil
	}
	var prefix prefixDigest
	if s.rhash != nil {
		s.rhash.Write(buf[:p])
		prefix = sumOf(s.rhash)
	}
	// With records in hand, damage after them is left for the next read, which starts at it and reports it.
	return recs, s.roff + int64(p), consumed, prefix, nil
}

// readFrom moves the reader to the start of seg.
func (s *Spool) readFrom(seg *segment) {
	s.rnum, s.roff, s.rframes, s.rhash = seg.num, 0, 0, sha256.New()
}

// settledBefore reports whether every frame of seg before off is settled, so frames from off on can be settled
// without passing over a batch the writer has not finished.
// It must be called with mu held.
func (s *Spool) settledBefore(seg *segment, off int64) bool {
	c := s.committed
	switch {
	case c.num > seg.num:
		return true
	case c.num == seg.num:
		return c.off >= off
	case off != 0:
		return false
	}
	for _, earlier := range s.segs {
		if earlier == seg {
			break
		}
		if !settledThrough(earlier, c) {
			return false
		}
	}
	return true
}

// done forgets every frame up to mark, deleting each segment the writer has wholly settled.
// The checkpoint is written before any segment is deleted, so a restart never reads a deleted segment's successor
// from a checkpoint older than the deletion.
// The active segment is never deleted here, because Submit may be appending to it.
func (s *Spool) done(mark any) {
	m, ok := mark.(spoolMark)
	if !ok {
		return
	}
	s.mu.Lock()
	// A sealed segment takes no more appends, so a mark at its size settles every record it ever held.
	// The mark then names the start of the next segment, and a restart deletes this one whole.
	// An offset at its end would not do: after damage the file can be shorter than that offset, and a restart cannot
	// tell bytes the writer counted lost from a record appended at the shortened end.
	if seg := s.find(m.num); seg != nil && seg.sealed && m.off >= seg.size {
		m = spoolMark{num: m.num + 1}
	}
	s.committed = m
	s.mu.Unlock()
	if err := s.writeCheckpoint(m); err != nil {
		s.ioError(err)
	}
	s.mu.Lock()
	s.pruneSettled()
	s.mu.Unlock()
}

// pruneSettled deletes the sealed segments at the front that the writer has wholly settled.
// A segment that cannot be deleted stays, with its bytes still counted against the bound, and is tried again later.
// The ones after it are deleted all the same: stopping at it would keep every later settled segment in the bound
// too, and refuse records the writer has kept up with for as long as the volume holds that one file.
// The active segment is never deleted here, because Submit may be appending to it.
// It must be called with mu held.
func (s *Spool) pruneSettled() {
	var kept []*segment
	i := 0
	for ; i < len(s.segs)-1 && s.segs[i].sealed && settledThrough(s.segs[i], s.committed); i++ {
		if err := s.removeSegment(s.segs[i]); err != nil {
			s.ioError(err)
			kept = append(kept, s.segs[i])
		}
	}
	if i > len(kept) {
		s.segs = append(kept, s.segs[i:]...)
	}
}

// settledThrough reports whether every frame of seg lies before m.
// A segment after m's holds nothing settled, so only an empty one is.
func settledThrough(seg *segment, m spoolMark) bool {
	switch {
	case seg.num < m.num:
		return true
	case seg.num == m.num:
		return m.off >= seg.size
	default:
		return seg.size == 0
	}
}

// removeSegment deletes seg's file; the caller drops it from segs when this succeeds.
// Its bytes leave the bound only once the file is gone, because a file that is still there still fills the disk.
// Its handles are closed before the delete, because some volumes refuse to delete an open file, and a settled
// segment is never read again.
// An append handle still waiting for its sync is the exception: it stays until the fsync loop closes it, and a later
// pass deletes the file.
func (s *Spool) removeSegment(seg *segment) error {
	if seg.r != nil {
		_ = seg.r.Close()
		seg.r = nil
	}
	s.closeIfSynced(seg)
	if err := s.remove(seg.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("delete settled usage spool segment %s: %w", seg.path, err)
	}
	seg.removed = true
	if seg.w != nil {
		_ = seg.w.Close()
		seg.w = nil
	}
	s.total -= seg.size
	return nil
}

// durable is true: a record put has reached the spool's file.
func (s *Spool) durable() bool { return true }

// close stops taking records and stops the fsync loop, which syncs what is pending once more as it stops.
// The writer can still take every frame already appended, and release syncs whatever is still pending after that.
func (s *Spool) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.closed = true
	close(s.stop)
}

// release closes every file once the writer has stopped, and deletes the segments when every frame was settled.
// It waits for the fsync loop to stop first, so the loop never runs against segments release has removed.
// Segments still holding unsettled frames are fsynced and stay for the next start.
func (s *Spool) release() {
	<-s.syncDone
	s.syncPending()
	s.mu.Lock()
	defer s.mu.Unlock()
	allSettled := true
	for _, seg := range s.segs {
		allSettled = allSettled && settledThrough(seg, s.committed)
	}
	for _, seg := range s.segs {
		if seg.r != nil {
			_ = seg.r.Close()
			seg.r = nil
		}
		if seg.w != nil {
			_ = seg.w.Close()
			seg.w = nil
		}
	}
	if !allSettled {
		return
	}
	var kept []*segment
	for _, seg := range s.segs {
		if err := s.removeSegment(seg); err != nil {
			s.ioError(err)
			kept = append(kept, seg)
		}
	}
	s.segs = kept
	if len(kept) > 0 {
		// The checkpoint still says how far the files left were settled, so the next start can tell they were.
		return
	}
	// With no segment left, the checkpoint names nothing; it is removed so it cannot outlive a renumbering.
	if err := s.remove(filepath.Join(s.dir, checkpointName)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		s.ioError(err)
	}
}
