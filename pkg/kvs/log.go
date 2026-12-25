package kvs

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"iter"
	"log"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/skyoo2003/kvs/internal/bytetext"
	"github.com/skyoo2003/kvs/internal/datadir"
)

// ErrUnsupportedValue is what a Codec returns for a value it cannot encode. Failing the write
// is deliberate: a value quietly skipped here is a value gone at the next restart.
var ErrUnsupportedValue = errors.New("unsupported value type")

// Codec turns the values a Store holds into bytes and back, so the log can persist a keyspace
// whose value types it does not know. A caller storing nothing but strings can use
// StringCodec; one storing its own types supplies its own.
type Codec interface {
	Encode(value interface{}) ([]byte, error)
	Decode(data []byte) (interface{}, error)
	// Clone copies a value far enough that the copy and the original can be changed
	// independently. Speculate hands callers a clone, which is what lets it put the keyspace
	// back afterwards: a command that changes a container in place then changes only the copy.
	Clone(value interface{}) interface{}
}

// DeltaCodec is a Codec that can also replay a change to a value, which lets Tx.SetDelta log the change
// instead of the whole value.
//
// Exported for internal/server to reach across the package boundary, and outside the v1
// compatibility promise: see website/content/docs/compatibility.md.
type DeltaCodec interface {
	Codec
	// ApplyDelta makes the change delta describes to value, in place if it likes, and returns the
	// result. It has to come out as what was stored with that delta.
	ApplyDelta(value interface{}, delta []byte) (interface{}, error)
}

// StringCodec persists string values.
type StringCodec struct{}

func (StringCodec) Encode(value interface{}) ([]byte, error) {
	text, ok := value.(string)
	if !ok {
		return nil, fmt.Errorf("%w: %T", ErrUnsupportedValue, value)
	}

	return []byte(text), nil
}

func (StringCodec) Decode(data []byte) (interface{}, error) {
	return string(data), nil
}

// Clone returns the value unchanged: strings cannot be changed in place.
func (StringCodec) Clone(value interface{}) interface{} {
	return value
}

// The operations a record can carry. Between them they cover every change a transaction can
// make to the keyspace.
const (
	opSet = "set"
	// opDelta changes the value the records before it left under the key. Its Value is for
	// DeltaCodec.ApplyDelta, and its ExpiresAt is the one the key already had.
	opDelta = "delta"
	opDel   = "del"
	opFlush = "flush"
	// opRev heads a snapshot and every rewrite of the log. The rewrite drops deleted keys, and the
	// revisions of the writes that deleted them with them, so without it a store would come back
	// at one past whatever survived rather than at the revision it stopped at.
	opRev = "rev"
)

// logName is the file the append log lives in, inside the directory Open was given. The name
// belongs to datadir because that package has to recognize a directory holding one, and two
// spellings of it would mean a log this build writes and the next one fails to notice.
const logName = datadir.LogName

// compactName is what a new log is called until it is complete. The name is fixed, so that one a crash
// cut short is overwritten by the next rather than left behind.
const compactName = logName + ".compact"

// damagedName starts the name a log is kept under when part of it could not be read. The time it was
// found follows.
const damagedName = logName + ".damaged-"

// The log is rewritten once it reaches compactFloor bytes and twice the size the last rewrite left it
// at, which are the defaults Redis uses. The factor keeps the cost in proportion to what is written,
// and the floor keeps a small keyspace from being rewritten all the time.
const (
	compactFloor  = 64 << 20
	compactFactor = 2
)

// errClosing ends a rewrite that Close would otherwise have to wait for.
var errClosing = errors.New("the log is closing")

// record is one durable change. Value holds the encoded form and value the original: encoding
// is deferred to commit so that a value the codec cannot handle fails the write that stored
// it, rather than vanishing between here and the next startup.
//
// Rev is the revision the record was written at: a set carries the key's ModRevision, with its
// CreateRevision in CreateRev, a delta the key's new ModRevision, a del or a flush the revision of
// its transaction, and a rev record the store's own. Zero marks a record written before kvs kept
// revisions.
type record struct {
	Op string `json:"op"`
	// Key is escaped in the encoded form, and restore is what puts it back.
	Key       string    `json:"key,omitempty"`
	Value     []byte    `json:"value,omitempty"`
	ExpiresAt time.Time `json:"expires_at,omitzero"`
	Rev       int64     `json:"rev,omitempty"`
	CreateRev int64     `json:"create_rev,omitempty"`

	value interface{}
}

// frame is one transaction's worth of encoded records. Keeping a transaction's records
// together is what lets a replica, or a restart, apply a MULTI the way it was run: all of it or none.
type frame [][]byte

// encodeRecord renders one record as the line the log stores and the wire carries. The log and
// replication share it, so a replica applies the same bytes the leader wrote down.
//
// This is the one place a stored value becomes bytes, and so the one place that needs a codec. An empty
// keyspace snapshots without one, revision and all, and a keyspace holding a single key does not.
func encodeRecord(rec *record, codec Codec) ([]byte, error) {
	if rec.Op == opSet {
		if codec == nil {
			return nil, ErrNoCodec
		}

		value, err := codec.Encode(rec.value)
		if err != nil {
			return nil, fmt.Errorf("encode %q: %w", rec.Key, err)
		}
		rec.Value = value
	}

	stored := *rec
	stored.Key = bytetext.Escape(rec.Key)

	line, err := json.Marshal(stored)
	if err != nil {
		return nil, fmt.Errorf("encode record %q: %w", rec.Key, err)
	}

	return line, nil
}

func decodeRecord(line []byte) (record, error) {
	var rec record
	if err := json.Unmarshal(line, &rec); err != nil {
		return rec, fmt.Errorf("decode record: %w", err)
	}

	return rec, nil
}

// logFile is what the log needs from its file, which is an *os.File outside the tests.
type logFile interface {
	io.ReadWriteCloser
	Stat() (os.FileInfo, error)
	Sync() error
}

// appendLog is the on-disk change log. Every committed write appends to it, and a Store built
// by Open replays it before serving anything.
//
// Appending has two halves, so that the disk is never waited for under the store's lock. enqueue
// runs under that lock and only adds to a buffer, which makes the order of the log the order of the
// revisions. wait runs without it, and whoever gets there first writes and flushes everything
// buffered so far, on behalf of everyone else waiting.
type appendLog struct {
	path string
	lock io.Closer // keeps every other process out of the directory

	// mu guards everything below except file, which belongs to whoever set flushing.
	mu   sync.Mutex
	idle *sync.Cond // signaled when flushing or compacting clears
	file logFile
	// buffered holds the records not handed to the file yet, up to and including revision queued.
	buffered []byte
	queued   int64
	flushing bool
	// size is how long the file is, and base what it was when it was last rewritten.
	size, base int64
	floor      int64 // compactFloor, outside the tests
	// compacting is set from the moment a rewrite is due until it is over. While copying is set too,
	// everything enqueued is added to tail as well, which is what the new file still lacks.
	compacting, copying bool
	tail                []byte
	closing             bool
	// failure is the first error the file gave. What reached the disk is unknown from then on, so
	// it is never cleared: a later flush that succeeded would say nothing about this one.
	failure error

	// synced is the newest revision known to be on disk. It only changes under mu, and is atomic so
	// that a read of settled data can check it without the lock.
	synced atomic.Int64
}

// openLog opens, creating if needed, the log inside dir. The file is positioned for reading:
// rewrite reopens it for appending once the replay is done.
func openLog(dir string) (*appendLog, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}

	path := filepath.Join(dir, logName)
	//nolint:gosec // The path is the data directory the operator named; that is the feature.
	file, err := os.OpenFile(path, os.O_RDONLY|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open log: %w", err)
	}

	lg := &appendLog{file: file, path: path, floor: compactFloor}
	lg.idle = sync.NewCond(&lg.mu)

	return lg, nil
}

// replay feeds every record to apply, in the order they were written. It fails on a log that lost
// something it may have acknowledged, and drops what a crash cut short.
func (l *appendLog) replay(apply func(rec *record) error) error {
	info, err := l.file.Stat()
	if err != nil {
		return fmt.Errorf("measure log: %w", err)
	}

	reader := bufio.NewReader(l.file)
	switch first, err := reader.Peek(1); {
	case errors.Is(err, io.EOF):
		return nil
	case err != nil:
		return fmt.Errorf("read log: %w", err)
	case first[0] == '{':
		return l.replayUnbatched(reader, info.Size(), apply)
	}

	return l.replayBatches(reader, info.Size(), apply)
}

func (l *appendLog) replayBatches(reader *bufio.Reader, size int64, apply func(rec *record) error) error {
	sealed := false
	for at := int64(0); at < size; {
		length, sum, ok, err := peekBatchHeader(reader)
		if err != nil {
			return fmt.Errorf("read log: %w", err)
		}
		if !ok {
			// Where the batch ends is lost with its header, so any later one has to be looked for.
			follows, err := batchFollows(reader)
			if err != nil {
				return fmt.Errorf("read log: %w", err)
			}

			return l.damaged(at, size, sealed, follows)
		}

		_, _ = reader.Discard(batchHeaderSize) // Peek has just seen it.
		left := size - at - int64(batchHeaderSize)
		if length > uint64(left) { //nolint:gosec // A whole header was read, so left is not negative.
			return l.damaged(at, size, sealed, false)
		}
		records := make([]byte, length)
		if _, err := io.ReadFull(reader, records); err != nil {
			return fmt.Errorf("read log: %w", err)
		}
		if crc32.Checksum(records, castagnoli) != sum {
			return l.damaged(at, size, sealed, length < uint64(left)) //nolint:gosec // As above.
		}

		for line := range bytes.Lines(records) {
			rec, err := decodeRecord(line)
			if err != nil {
				return err
			}
			if err := apply(&rec); err != nil {
				return err
			}
		}
		sealed = sealed || length == 0
		at += int64(batchHeaderSize + len(records))
	}

	if !sealed {
		return l.damaged(size, size, false, false)
	}

	return nil
}

// damaged decides what becomes of a log that stops making sense at the given offset. follows says whether
// another batch was written after that.
func (l *appendLog) damaged(at, size int64, sealed, follows bool) error {
	const refusal = "%s is damaged %d bytes in, and holds acknowledged writes from there on, so kvs does not " +
		"start without them: restore the data directory from a backup"

	switch {
	case !sealed:
		return fmt.Errorf(refusal, l.path, at)
	case follows:
		return fmt.Errorf(refusal+", or keep a copy of the file and cut it to %d bytes to go on with "+
			"only what was written before", l.path, at, at)
	}

	log.Printf("kvs: %s ends in a write that a crash cut short, dropping its %d bytes", l.path, size-at)

	return nil
}

// replayUnbatched reads a log from before format 4, which is records and nothing else.
//
// It stops at the first record it cannot read. That is what a crash part-way through an
// append leaves behind, and the records before it are still sound, so the reader keeps them and
// says how much it dropped. Damage in the middle looks the same from here, and there the dropped part
// holds acknowledged writes, so the whole file is kept under another name before the startup rewrite
// replaces it.
func (l *appendLog) replayUnbatched(reader io.Reader, size int64, apply func(rec *record) error) error {
	decoder := json.NewDecoder(reader)

	for {
		var rec record
		err := decoder.Decode(&rec)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			kept, keepErr := l.keepDamaged()
			if keepErr != nil {
				return fmt.Errorf("%s is unreadable %d bytes in, and keeping a copy of it failed: %w",
					l.path, decoder.InputOffset(), keepErr)
			}
			log.Printf("kvs: %s is unreadable %d bytes in, dropping the remaining %d; the whole file is kept as %s: %v",
				l.path, decoder.InputOffset(), size-decoder.InputOffset(), kept, err)

			return nil
		}

		if err := apply(&rec); err != nil {
			return err
		}
	}
}

// keepDamaged gives the log a second name that the rewrite leaves alone, and returns it.
func (l *appendLog) keepDamaged() (string, error) {
	kept := filepath.Join(filepath.Dir(l.path), damagedName+time.Now().UTC().Format("20060102T150405.000000000Z"))
	// A link needs no room on the disk, but not every filesystem has them.
	if err := os.Link(l.path, kept); err != nil {
		if err := copyFile(l.path, kept); err != nil {
			return "", err
		}
	}

	return kept, datadir.SyncDir(filepath.Dir(l.path))
}

func copyFile(from, to string) error {
	//nolint:gosec // Both paths are in the data directory the operator named; that is the feature.
	source, err := os.Open(from)
	if err != nil {
		return err
	}
	defer func() { _ = source.Close() }()

	//nolint:gosec // As above.
	target, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = target.Close() }()

	if _, err := io.Copy(target, source); err != nil {
		return err
	}

	return target.Sync()
}

// enqueue adds the records of the write at rev. The caller holds the store's lock, and the write is
// not on disk until wait says so. They go in together, and what is buffered is flushed together, so no
// transaction is ever split between two batches.
func (l *appendLog) enqueue(rev int64, lines frame) {
	l.mu.Lock()
	defer l.mu.Unlock()

	start := len(l.buffered)
	for _, line := range lines {
		l.buffered = append(append(l.buffered, line...), '\n')
	}
	if l.copying {
		l.tail = append(l.tail, l.buffered[start:]...)
	}
	l.queued = rev
}

// wait returns once everything up to rev is on disk, or with the reason it may not be. The caller
// must not hold the store's lock.
//
// A revision past the last one queued belongs to a write whose values could not be encoded. It has
// no record to wait for.
func (l *appendLog) wait(rev int64) error {
	if l.synced.Load() >= rev {
		return nil
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	rev = min(rev, l.queued)
	for l.synced.Load() < rev {
		switch {
		case l.failure != nil:
			return l.failure
		case l.flushing:
			l.idle.Wait()
		default:
			l.flushLocked()
		}
	}

	return nil
}

// flushLocked writes and flushes what is buffered. It lets go of mu while the disk works, which is
// when the next batch gathers.
func (l *appendLog) flushLocked() {
	batch, upTo := l.buffered, l.queued
	l.buffered, l.flushing = nil, true
	l.mu.Unlock()

	err := appendAndSync(l.file, batch)

	l.mu.Lock()
	l.flushing = false
	if err != nil {
		l.failLocked(err)
	} else {
		l.synced.Store(upTo)
		l.size += int64(batchHeaderSize + len(batch))
	}
	l.idle.Broadcast()
}

func (l *appendLog) failLocked(err error) {
	l.failure = err
	log.Printf("kvs: %s failed, refusing writes until a restart: %v", l.path, err)
}

// failed is the error that stopped the log, or nil while it works.
func (l *appendLog) failed() error {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.failure
}

// claimCompaction reports whether the log has outgrown its keyspace. The caller it says yes to has to
// call rewrite, or endCompaction if it cannot.
func (l *appendLog) claimCompaction() bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	due := l.size >= max(l.floor, compactFactor*l.base)
	if !due || l.compacting || l.closing || l.failure != nil {
		return false
	}
	l.compacting = true

	return true
}

// startCopying has everything enqueued from here on reach the new file too. The caller holds the
// store's lock, so that no write falls between the snapshot it takes there and this.
func (l *appendLog) startCopying() {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.copying, l.tail = true, nil
}

func (l *appendLog) endCompaction() {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.compacting, l.copying, l.tail = false, false, nil
	// Also after a rewrite that failed, which is tried again once the log has doubled rather than at
	// the next write.
	l.base = l.size
	l.idle.Broadcast()
}

// rewrite replaces the log with one holding just the records given, plus whatever was enqueued since
// startCopying, and leaves it open for appending. Startup does this right after the replay, and a
// running store when the log has outgrown it.
//
// Writes carry on into the old log until the new one holds everything but the last few. An error up to
// the rename leaves the old log in charge, as if nothing had been tried. One after it is a failure of
// the log, because there is no telling which of the two a crash would leave.
func (l *appendLog) rewrite(records iter.Seq2[[]byte, error]) error {
	path := filepath.Join(filepath.Dir(l.path), compactName)
	//nolint:gosec // The path is the data directory the operator named; that is the feature.
	next, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("create log: %w", err)
	}
	// Harmless once the rename has moved the file out from under it.
	defer func() { _ = os.Remove(path) }()
	defer func() { _ = next.Close() }()

	if err := l.writeRecords(next, records); err != nil {
		return err
	}

	return l.switchTo(next)
}

// writeRecords fills and flushes the new file, up to a point close enough to the present for switchTo
// to be quick.
func (l *appendLog) writeRecords(next *os.File, records iter.Seq2[[]byte, error]) error {
	const (
		closeEnough = 1 << 20
		batchSize   = 1 << 20
	)

	// The writer keeps its first error for Flush to return.
	writer := bufio.NewWriter(next)
	var batch []byte
	for line, err := range records {
		if err != nil {
			return err
		}
		if l.isClosing() {
			return errClosing
		}
		batch = append(append(batch, line...), '\n')
		if len(batch) >= batchSize {
			_ = writeBatch(writer, batch)
			batch = batch[:0]
		}
	}
	// An empty batch is the seal, and it is too early for that.
	if len(batch) > 0 {
		_ = writeBatch(writer, batch)
	}

	for {
		tail := l.takeTail()
		if len(tail) > 0 {
			_ = writeBatch(writer, tail)
		}
		if len(tail) < closeEnough {
			break
		}
	}

	if err := writer.Flush(); err != nil {
		return fmt.Errorf("write log: %w", err)
	}
	if err := next.Sync(); err != nil {
		return fmt.Errorf("flush log: %w", err)
	}

	return nil
}

func (l *appendLog) isClosing() bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	// Startup rewrites before there is anything to close.
	return l.closing
}

func (l *appendLog) takeTail() []byte {
	l.mu.Lock()
	defer l.mu.Unlock()

	tail := l.tail
	l.tail = nil

	return tail
}

// switchTo adds what next still lacks and puts it in the place of the current file. It takes the
// place of a flush: writers wait for it, and what it leaves on disk is everything queued before it.
func (l *appendLog) switchTo(next *os.File) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	for l.flushing {
		l.idle.Wait()
	}
	if l.failure != nil {
		return l.failure
	}

	tail, buffered, upTo := l.tail, l.buffered, l.queued
	l.tail, l.buffered, l.copying, l.flushing = nil, nil, false, true
	l.mu.Unlock()

	last := [][]byte{nil} // the seal
	if len(tail) > 0 {
		last = [][]byte{tail, nil}
	}
	err := appendAndSync(next, last...)
	lost, size := false, int64(0)
	if err == nil {
		lost, size, err = l.replaceFile(next)
	}

	l.mu.Lock()
	l.flushing = false
	l.idle.Broadcast()

	switch {
	case err == nil:
		l.synced.Store(upTo)
		l.size, l.base = size, size
	case lost:
		l.failLocked(err)
	default:
		// The old file is still the log, and has yet to get these.
		l.buffered = append(buffered, l.buffered...)
	}

	return err
}

// replaceFile renames next over the log and reopens it for appending, reporting how long it is. The
// caller has set flushing, so the file is its own. Unless lost is set, an error leaves the old log open.
func (l *appendLog) replaceFile(next *os.File) (lost bool, size int64, err error) {
	info, err := next.Stat()
	if err != nil {
		return false, 0, fmt.Errorf("measure log: %w", err)
	}
	if err = next.Close(); err != nil {
		return false, 0, fmt.Errorf("close log: %w", err)
	}

	// Before the rename, because Windows does not replace a file that is open.
	if err = l.file.Close(); err != nil {
		return true, 0, fmt.Errorf("close log: %w", err)
	}

	renameErr := os.Rename(next.Name(), l.path)
	if renameErr == nil {
		// The rename itself has to reach the disk, or a crash can leave the directory naming
		// neither the old file nor the new one.
		if syncErr := datadir.SyncDir(filepath.Dir(l.path)); syncErr != nil {
			return true, 0, syncErr
		}
	}

	file, err := os.OpenFile(l.path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return true, 0, fmt.Errorf("reopen log: %w", errors.Join(renameErr, err))
	}
	l.file = file

	if renameErr != nil {
		return false, 0, fmt.Errorf("replace log: %w", renameErr)
	}

	return false, info.Size(), nil
}

// close flushes what is still buffered and lets the file go. Nothing may be enqueued once it starts.
func (l *appendLog) close() error {
	// Last, once nothing here touches the directory any more.
	defer func() { _ = l.lock.Close() }()

	l.mu.Lock()
	l.closing = true
	for l.compacting {
		l.idle.Wait()
	}
	last := l.queued
	l.mu.Unlock()

	flushErr := l.wait(last)

	// A flush that failed or finished may still be on its way out in another goroutine.
	l.mu.Lock()
	defer l.mu.Unlock()
	for l.flushing {
		l.idle.Wait()
	}

	if err := l.file.Close(); err != nil && flushErr == nil {
		return fmt.Errorf("close log: %w", err)
	}

	return flushErr
}

func appendAndSync(file logFile, batches ...[]byte) error {
	for _, batch := range batches {
		if err := writeBatch(file, batch); err != nil {
			return fmt.Errorf("write log: %w", err)
		}
	}
	if err := file.Sync(); err != nil {
		return fmt.Errorf("flush log: %w", err)
	}

	return nil
}
