// Package kvs implements a key-value store. NewStore keeps the keyspace in memory, which is all a
// caller who wanted a cache has to think about; Open keeps an append log beside it, so the
// keyspace survives a restart.
//
// Running one as a member of a cluster lives in internal/cluster, so that a consensus library is
// not something this package hands to everyone importing it.
package kvs

import (
	"errors"
	"fmt"
	"iter"
	"log"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/skyoo2003/kvs/internal/bytetext"
	"github.com/skyoo2003/kvs/internal/datadir"
)

var (
	// ErrKeyNotFound is returned when the requested key does not exist.
	ErrKeyNotFound = errors.New("key not found")

	// ErrNoCodec is what the paths that have to render a value get back when no Codec has been
	// set. A Store from NewStore has none until SetCodec, which is enough for a caller who only
	// reads and writes through it, and not enough for one asking it to snapshot or speculate:
	// those have to turn values into bytes.
	ErrNoCodec = errors.New("no codec set")
)

// reapSample bounds how many keys carrying an expiry one write transaction inspects, so the
// cost of reclaiming expired keys stays flat however large the keyspace gets.
const reapSample = 20

// Entry is one stored key. The dynamic type of Value decides what the key holds, so a
// caller that stores several shapes can tell them apart with a type switch. A zero
// ExpiresAt means the key never expires.
type Entry struct {
	Value     interface{}
	ExpiresAt time.Time
	// CreateRevision is the revision the key was created at and ModRevision the one it last
	// changed at. Set fills both in, so whatever a caller puts in them is ignored.
	CreateRevision int64
	ModRevision    int64
}

// Store is a key-value store, holding the keyspace in memory unless Open gave it a log to
// write to. The zero value is ready to use and every method is safe for concurrent use.
type Store struct {
	mu   sync.RWMutex
	data map[string]Entry
	// expires holds only the keys that carry an expiry, so reclaiming them samples
	// candidates rather than walking the whole keyspace.
	expires  map[string]struct{}
	watchers map[string]map[*Watch]struct{}
	// sorted caches the keys in order for SortedKeys. Only a change to the key set clears
	// it, so overwriting a key that already exists keeps it valid. Readers build it while
	// holding the read lock, hence a lock of its own; a writer clearing it holds mu
	// exclusively and so cannot race a build.
	sortedMu sync.Mutex
	sorted   []string
	// codec renders stored values for the log and for replicas. Only a Store that persists or
	// replicates needs one.
	codec Codec
	// replicate, when set, is where a write goes instead of straight into the keyspace. A
	// clustered node points it at consensus, so the HTTP, gRPC, and RESP servers keep calling
	// Write and never have to know the difference.
	replicate func(fn func(tx *Tx) error) (int64, error)
	// loading refuses reads while a clustered node does not hold what its cluster agreed on.
	loading atomic.Bool
	// rev is the revision of the last write that changed anything. Like the keyspace, it only
	// changes under mu held for writing.
	rev int64
	// removed is the newest revision that took a key away. A read that finds nothing cannot tell which
	// write it has to thank for that, so it answers for this one.
	removed int64
	// unlogged holds the keys whose last change never became a record, because something in its
	// transaction could not be encoded. The log is behind on them, so a delta would build on the wrong
	// value there.
	unlogged map[string]struct{}
	// snapshots counts the Freezes whose entries are still being read outside the lock, and thawed
	// holds the keys whose value has been copied since the newest of them. While there is one, a write
	// transaction may only be handed a thawed value, because a caller may change it in place.
	snapshots int
	thawed    map[string]struct{}
	// lg is the append log the keyspace survives a restart through. A Store from NewStore
	// has none and keeps everything in memory, which is what a caller who only wants a cache
	// gets by default.
	lg *appendLog
}

// NewStore creates a new Store instance. It keeps everything in memory; Open builds one that
// outlives the process.
func NewStore() *Store {
	return &Store{
		data:    make(map[string]Entry),
		expires: make(map[string]struct{}),
	}
}

// Open creates a Store backed by an append log inside dir, replaying whatever a previous run
// left there. Values are persisted through codec, and a nil codec means StringCodec.
//
// Close releases the log. A Store that is never closed leaves its last writes flushed but the
// file handle open. Until one of the two happens nothing else can open dir, in this process or another.
func Open(dir string, codec Codec) (*Store, error) {
	if codec == nil {
		codec = StringCodec{}
	}

	lock, err := datadir.Lock(dir)
	if err != nil {
		return nil, err
	}

	// Before anything is read: a directory written by a version whose format this build does
	// not know has to stop here, where the reason can still be explained, rather than during
	// the replay where it would look like corruption.
	if err = datadir.EnsureMode(dir, datadir.LogName); err != nil {
		_ = lock.Close()

		return nil, err
	}

	lg, err := openLog(dir)
	if err != nil {
		_ = lock.Close()

		return nil, err
	}
	lg.lock = lock

	// The log is attached to the store only after the replay and the rewrite below, so
	// neither of them records what it is in the middle of reading back.
	store := NewStore()
	store.codec = codec
	if err := store.load(lg); err != nil {
		_ = lg.close()

		return nil, err
	}

	// The rewrite has just flushed everything the store came back with.
	lg.queued = store.rev
	lg.synced.Store(store.rev)
	store.lg = lg

	return store, nil
}

// load replays the log into the store and then rewrites it from what survived, which drops
// overwritten keys, deleted keys, expired keys, and any half-written batch in one pass.
func (s *Store) load(lg *appendLog) error {
	s.mu.Lock()
	err := s.writeLocked(func(tx *Tx) error {
		return lg.replay(tx.restore)
	})
	s.mu.Unlock()

	if err != nil {
		return err
	}

	records, release, err := s.Freeze()
	defer release()
	if err != nil {
		return err
	}

	return lg.rewrite(records)
}

// compact rewrites a log that has outgrown the keyspace. It runs beside reads and writes, which it
// holds up only while it lists the entries and while it swaps the files.
func (s *Store) compact(lg *appendLog) {
	s.mu.Lock()
	if s.lg != lg {
		s.mu.Unlock()
		lg.endCompaction()

		return
	}
	live, codec, rev, now := s.freezeLocked(), s.codec, s.rev, time.Now()
	lg.startCopying()
	s.mu.Unlock()
	defer s.thaw()

	err := lg.rewrite(encodeAll(snapshotRecords(live, rev, now), codec))
	lg.endCompaction()
	if err != nil && !errors.Is(err, errClosing) && lg.failed() == nil {
		log.Printf("kvs: compacting %s failed, will try again once it has doubled: %v", lg.path, err)
	}
}

// Close releases the append log. A Store from NewStore has none, so closing it does nothing,
// and closing twice is safe.
func (s *Store) Close() error {
	s.mu.Lock()
	lg := s.lg
	s.lg = nil
	s.mu.Unlock()

	if lg == nil {
		return nil
	}

	// Without the lock, which a compaction under way needs before it can stop.
	return lg.close()
}

// snapshot is the live keyspace as a frame, which is what the log is rewritten from and what a
// replica is handed before the stream starts.
func (s *Store) snapshot() (frame, error) {
	records, release, err := s.Freeze()
	defer release()
	if err != nil {
		return nil, err
	}

	var lines frame
	for line, encodeErr := range records {
		if encodeErr != nil {
			return nil, encodeErr
		}
		lines = append(lines, line)
	}

	return lines, nil
}

// Freeze takes a snapshot without holding up writes while it is encoded. The store is locked only for
// as long as it takes to list the entries; records encodes them one by one as it is ranged over, and
// what it yields is the keyspace as it stood when Freeze returned, whatever is written meanwhile.
//
// The caller calls release when it is done with records, and may call it more than once, but not from
// inside a Read or Write callback, because it takes the store lock itself. Until then the first write
// to touch a key copies the value it finds there.
//
// Exported for internal/cluster to reach across the package boundary, and outside the v1
// compatibility promise: see website/content/docs/compatibility.md.
func (s *Store) Freeze() (records iter.Seq2[[]byte, error], release func(), err error) {
	s.mu.Lock()
	live, codec, rev, lg := s.freezeLocked(), s.codec, s.rev, s.lg
	s.mu.Unlock()
	now := time.Now()

	if lg != nil {
		// A snapshot shows everything there is, so it waits for the disk like any other read.
		if err := lg.wait(rev); err != nil {
			s.thaw()

			return nil, func() {}, err
		}
	}

	return encodeAll(snapshotRecords(live, rev, now), codec), sync.OnceFunc(s.thaw), nil
}

// frozen is one entry of a snapshot. It is all that is gathered under the lock, so it is kept small.
type frozen struct {
	key   string
	entry Entry
}

// freezeLocked lists the entries and has writes leave their values alone until thaw. The caller holds
// the lock for writing.
func (s *Store) freezeLocked() []frozen {
	live := make([]frozen, 0, len(s.data))
	for key, entry := range s.data {
		live = append(live, frozen{key: key, entry: entry})
	}

	s.snapshots++
	// What was copied for an earlier snapshot is part of this one, and so has to be copied again.
	s.thawed = make(map[string]struct{})

	return live
}

func (s *Store) thaw() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.snapshots--
	if s.snapshots == 0 {
		s.thawed = nil
	}
}

// ownValue returns entry, stored under key, with a value the caller may change in place. That is the
// stored one unless a snapshot still has to read it, in which case a copy takes its place in the store.
func (s *Store) ownValue(key string, entry Entry) Entry {
	if s.snapshots == 0 || s.codec == nil {
		return entry
	}

	if _, ok := s.thawed[key]; !ok {
		entry.Value = s.codec.Clone(entry.Value)
		s.data[key] = entry
		s.thawed[key] = struct{}{}
	}

	return entry
}

// snapshotRecords is a snapshot taken at rev as the records that rebuild it, without the entries that
// had expired by now.
func snapshotRecords(live []frozen, rev int64, now time.Time) iter.Seq[*record] {
	return func(yield func(*record) bool) {
		if rev > 0 && !yield(&record{Op: opRev, Rev: rev}) {
			return
		}

		for _, item := range live {
			entry := item.entry
			if !entry.ExpiresAt.IsZero() && !entry.ExpiresAt.After(now) {
				continue
			}

			if !yield(&record{
				Op: opSet, Key: item.key, value: entry.Value, ExpiresAt: entry.ExpiresAt,
				Rev: entry.ModRevision, CreateRev: entry.CreateRevision,
			}) {
				return
			}
		}
	}
}

// encodeAll renders records one at a time, stopping at the first that fails.
func encodeAll(records iter.Seq[*record], codec Codec) iter.Seq2[[]byte, error] {
	return func(yield func([]byte, error) bool) {
		for rec := range records {
			line, err := encodeRecord(rec, codec)
			if !yield(line, err) || err != nil {
				return
			}
		}
	}
}

// encodeFrame renders what a transaction changed as the lines the log stores and replicas
// receive. Encoding here rather than at each Set is what makes a value the codec cannot handle
// fail the write that stored it.
func (s *Store) encodeFrame(pending []record) (frame, error) {
	lines := make(frame, 0, len(pending))

	for i := range pending {
		line, err := encodeRecord(&pending[i], s.codec)
		if err != nil {
			return nil, err
		}
		lines = append(lines, line)
	}

	return lines, nil
}

// recording reports whether anything consumes the records a transaction produces. Without a log
// there is nobody to tell, so a transaction skips the bookkeeping; a speculative one records
// regardless, because the frame is the only thing it is run for.
func (s *Store) recording() bool {
	return s.lg != nil
}

// commit hands what the transaction changed to the log. The records are only queued here, under the
// store's lock; WriteRevision waits for the disk once it has let go of that lock. In a cluster the log
// is off and consensus has already agreed on the frame before this runs.
//
// It runs even when the transaction's function failed, because a change made before that
// failure is already in memory and the log has to say the same thing memory does.
func (s *Store) commit(tx *Tx) error {
	if len(tx.pending) == 0 {
		return nil
	}

	lines, err := s.encodeFrame(tx.pending)
	if err != nil {
		s.markUnlogged(tx.pending)

		return err
	}

	if s.lg != nil {
		s.lg.enqueue(tx.rev, lines)
	}

	// A key only gets here from unlogged with a record that does not build on an earlier one.
	if len(s.unlogged) > 0 {
		for i := range tx.pending {
			delete(s.unlogged, tx.pending[i].Key)
		}
	}

	return nil
}

func (s *Store) markUnlogged(pending []record) {
	if s.unlogged == nil && len(pending) > 0 {
		s.unlogged = make(map[string]struct{})
	}
	for i := range pending {
		s.unlogged[pending[i].Key] = struct{}{}
	}
}

// Read runs fn while the store is locked for reading. Several readers run at once, so fn
// must not mutate anything it reaches through tx.
//
// On a store with a log, Read returns once everything fn saw is on disk, so that a caller never acts
// on a value a crash could still take back. Data that has settled costs no wait.
//
// On a clustered node that is still catching up, Read returns ErrLoading without running fn.
func (s *Store) Read(fn func(tx *ReadTx) error) error {
	if s.loading.Load() {
		return ErrLoading
	}

	seen, lg, err := s.readLocked(fn)
	if lg != nil {
		if syncErr := lg.wait(seen); syncErr != nil {
			return syncErr
		}
	}

	return err
}

func (s *Store) readLocked(fn func(tx *ReadTx) error) (seen int64, lg *appendLog, err error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	tx := &ReadTx{store: s, now: time.Now()}
	err = fn(tx)

	return tx.seen, s.lg, err
}

// Write runs fn while the store is locked for writing. Everything fn does through tx
// lands as one atomic step, which is what lets a caller build compound operations such as
// a read-modify-write or a batch of commands without extra locking.
// A clustered node sends the write through consensus from here, so this one door covers the
// HTTP, gRPC, and RESP servers at once.
func (s *Store) Write(fn func(tx *Tx) error) error {
	_, err := s.WriteRevision(fn)

	return err
}

// WriteRevision is Write that also reports the revision the write committed at, or the current
// one when fn changed nothing. A write that fails reports zero.
//
// On a store with a log, it returns once the write is on disk, along with anything fn may have read.
// Writes that arrive while the disk is busy share the next flush. If the log fails, every write
// waiting for it gets the error, and so does every write after that until the store is opened again.
func (s *Store) WriteRevision(fn func(tx *Tx) error) (int64, error) {
	if replicate := s.replicator(); replicate != nil {
		// No lock: the replicator takes it itself, once to work out what fn would change and
		// again to apply what the cluster agreed to.
		return replicate(fn)
	}

	rev, lg, err := s.writeLocal(fn)
	if lg != nil {
		if syncErr := lg.wait(rev); syncErr != nil {
			return 0, syncErr
		}
		if lg.claimCompaction() {
			go s.compact(lg)
		}
	}
	if err != nil {
		return 0, err
	}

	return rev, nil
}

// writeLocal is the half of a write that needs the store's lock. The caller waits for the returned log
// to reach the returned revision.
func (s *Store) writeLocal(fn func(tx *Tx) error) (rev int64, lg *appendLog, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.lg != nil {
		// Before fn runs: a change the log cannot take must not reach memory either.
		if failure := s.lg.failed(); failure != nil {
			return 0, nil, fmt.Errorf("writes are refused since the log failed: %w", failure)
		}
	}

	err = s.writeLocked(fn)

	return s.rev, s.lg, err
}

// Revision is the revision of the last write that changed anything, and zero for a store nothing
// has been written to. Every write transaction that changes a key moves it forward once, however
// many keys it touched; one that changes nothing leaves it where it is. On a clustered node it is
// the index of the Raft entry that carried the write, so it only ever grows but skips the entries
// that were not writes.
func (s *Store) Revision() int64 {
	var rev int64
	// A log that failed is reported by the writes it failed.
	_ = s.Read(func(tx *ReadTx) error {
		rev = tx.seeAll()

		return nil
	})

	return rev
}

// Speculate runs fn the way Write would, then puts the keyspace back and returns only what fn
// would have changed, encoded.
//
// It exists because consensus needs the two halves in the opposite order from the way a
// transaction produces them: every node has to agree on the effect before any node applies it,
// but the effect is only known by running the closure. Speculate is that first half, and
// ApplyReplicated is the second.
//
// The store's write lock is held for the whole speculative pass, and the caller will hold it again to
// apply.
func (s *Store) Speculate(fn func(tx *Tx) error) ([][]byte, error) {
	result := s.SpeculateBatch([]func(tx *Tx) error{fn}, nil)[0]

	return result.Lines, result.Err
}

// Speculation is what one function given to SpeculateBatch would change, or the error it failed with.
type Speculation struct {
	Lines [][]byte
	Err   error
}

// SpeculateBatch is Speculate for several writes that will be agreed on together: each function sees
// what the ones before it would change, and all of it is put back at the end. The results hold only if
// the frames are applied in this order, with none left out and nothing in between.
//
// It may run fewer functions than it was given, but always at least the first, and returns one result
// for each it ran. It stops after a write to a watched key, because a watch learns of a change only
// when the change is applied: a later function asking its Watch would be told nothing had happened.
//
// check sees what each function would change, once it is encoded. A function it gives an error for fails
// with that, like one that returned it. When it says last, the functions after this one do not run. Nil
// lets everything through.
//
// Exported for internal/cluster to reach across the package boundary, and outside the v1
// compatibility promise: see website/content/docs/compatibility.md.
func (s *Store) SpeculateBatch(
	fns []func(tx *Tx) error, check func(lines [][]byte) (last bool, err error),
) []Speculation {
	s.mu.Lock()
	defer s.mu.Unlock()

	results := make([]Speculation, 0, len(fns))
	var done []*Tx
	// Deferred, so that a function that panics leaves the keyspace as it was too.
	defer func() {
		for _, tx := range slices.Backward(done) {
			tx.rollback()
		}
	}()

	for i, fn := range fns {
		// Checked before fn runs rather than inside the Get it would fail in: a speculating Get hands
		// back a clone, the codec is what clones, and Get has no error to return. One check at the
		// door means the ones behind it cannot be reached without a codec.
		if s.codec == nil {
			results = append(results, Speculation{Err: ErrNoCodec})

			continue
		}

		// The revision is a guess: the cluster numbers the write when it agrees to it, and applying
		// it stamps that number over this one.
		tx := &Tx{ReadTx: ReadTx{store: s, now: time.Now()}, rev: s.rev + int64(i) + 1, speculative: true}
		done = append(done, tx)

		err := fn(tx)
		var lines frame
		if err == nil {
			lines, err = s.encodeFrame(tx.pending)
		}
		last := false
		if err == nil && check != nil {
			last, err = check(lines)
		}
		if err != nil {
			// Nobody will apply this one, so the functions after it must not see it.
			tx.rollback()
			results = append(results, Speculation{Err: err})

			continue
		}

		results = append(results, Speculation{Lines: lines})
		if last || s.watching(tx.pending) {
			break
		}
	}

	return results
}

// watching reports whether applying records would mark anyone's watch.
func (s *Store) watching(records []record) bool {
	if len(s.watchers) == 0 {
		return false
	}

	return slices.ContainsFunc(records, func(rec record) bool {
		return rec.Op == opFlush || len(s.watchers[rec.Key]) > 0
	})
}

// Snapshot is the whole live keyspace, encoded the same way the log and the replication stream
// encode it.
func (s *Store) Snapshot() ([][]byte, error) {
	return s.snapshot()
}

// writeLocked is Write without the lock or the read-only check, for the paths that already
// hold the lock and are the reason the keyspace may change at all: startup replay and the
// stream from a leader.
func (s *Store) writeLocked(fn func(tx *Tx) error) error {
	return s.writeAt(s.rev+1, fn)
}

// writeAt is writeLocked with the revision the transaction commits at chosen by the caller, which
// is how a clustered node numbers a write with the Raft entry that carried it.
func (s *Store) writeAt(rev int64, fn func(tx *Tx) error) error {
	tx := &Tx{ReadTx: ReadTx{store: s, now: time.Now()}, rev: rev}

	returned := false
	defer func() {
		if !returned {
			// fn panicked. What it changed stays in memory, and nothing below ran to log it.
			s.markUnlogged(tx.pending)
		}
	}()
	err := fn(tx)
	returned = true
	tx.reapExpired()

	if commitErr := s.commit(tx); commitErr != nil && err == nil {
		err = commitErr
	}

	// Even when fn failed: what it changed before failing is in memory, and so has happened.
	if tx.changed && tx.rev > s.rev {
		s.rev = tx.rev
	}

	return err
}

// Watch starts tracking keys for change. Registration happens under the store lock, so no
// change can slip in between a caller's reads and the tracking taking effect, which is what
// makes an optimistic read-check-commit sequence sound.
//
// Close releases it. A Watch that is never closed keeps the store tracking its keys.
func (s *Store) Watch(keys ...string) *Watch {
	s.mu.Lock()
	defer s.mu.Unlock()

	watch := &Watch{store: s, keys: slices.Clone(keys)}
	if s.watchers == nil {
		s.watchers = make(map[string]map[*Watch]struct{})
	}

	for _, key := range watch.keys {
		if s.watchers[key] == nil {
			s.watchers[key] = make(map[*Watch]struct{})
		}
		s.watchers[key][watch] = struct{}{}
	}

	return watch
}

// Get gets a value by key.
func (s *Store) Get(key string) (interface{}, error) {
	var value interface{}

	err := s.Read(func(tx *ReadTx) error {
		entry, ok := tx.Get(key)
		if !ok {
			return ErrKeyNotFound
		}
		value = entry.Value

		return nil
	})
	if err != nil {
		return nil, err
	}

	return value, nil
}

// Put stores a value under key, clearing any expiry the key had.
func (s *Store) Put(key string, value interface{}) error {
	return s.Write(func(tx *Tx) error {
		// The commit would refuse a value the log cannot hold, but only once it is in memory.
		if s.recording() {
			if _, err := s.codec.Encode(value); err != nil {
				return fmt.Errorf("encode %q: %w", key, err)
			}
		}

		tx.Set(key, Entry{Value: value})

		return nil
	})
}

// Delete removes a key from the store.
func (s *Store) Delete(key string) error {
	return s.Write(func(tx *Tx) error {
		if !tx.Delete(key) {
			return ErrKeyNotFound
		}

		return nil
	})
}

// ReadTx reads the keyspace while the store is locked. It is only valid for the duration
// of the Read or Write call that produced it.
type ReadTx struct {
	store *Store
	now   time.Time
	// seen is the newest revision anything the transaction returned depends on.
	seen int64
}

// see records that the caller learned something written at rev.
func (tx *ReadTx) see(rev int64) {
	tx.seen = max(tx.seen, rev)
}

// seeAll is see for an answer that depends on the whole keyspace. It returns the store's revision.
func (tx *ReadTx) seeAll() int64 {
	tx.see(tx.store.rev)

	return tx.store.rev
}

// Now is the instant the transaction started. Every expiry check inside one transaction
// uses it, so a batch of operations sees one consistent view of what has expired.
func (tx *ReadTx) Now() time.Time {
	return tx.now
}

// Get returns the entry stored under key. A key past its expiry reports as missing. A read
// cannot remove it, so its memory is reclaimed by the next write transaction, either because
// that write touches the key or because the write's sampling sweep reaches it.
func (tx *ReadTx) Get(key string) (Entry, bool) {
	entry, ok := tx.store.data[key]
	if !ok {
		tx.see(tx.store.removed)

		return Entry{}, false
	}

	// An expiry is as much a part of the entry as its value, so finding it past counts too.
	tx.see(entry.ModRevision)
	if tx.expired(entry) {
		return Entry{}, false
	}

	return entry, true
}

// Keys returns the live keys in an unspecified order.
func (tx *ReadTx) Keys() []string {
	tx.seeAll()

	keys := make([]string, 0, len(tx.store.data))
	for key, entry := range tx.store.data {
		if !tx.expired(entry) {
			keys = append(keys, key)
		}
	}

	return keys
}

// SortedKeys returns the keys in lexicographic order. The order is cached until the key set
// changes, so a caller paging through a large keyspace pays for the sort once rather than once
// per page. Two consequences follow from the cache, and both suit a paged walk: the slice is
// shared, so a caller must not modify it, and a key that has expired but not yet been
// reclaimed is still listed, so a caller that cares must check it with Get.
func (tx *ReadTx) SortedKeys() []string {
	tx.seeAll()

	tx.store.sortedMu.Lock()
	defer tx.store.sortedMu.Unlock()

	if tx.store.sorted == nil {
		tx.store.sorted = slices.Sorted(maps.Keys(tx.store.data))
	}

	return tx.store.sorted
}

// Len counts the live keys. Only a key carrying an expiry can be dead, so the count walks the
// expiry index and subtracts, rather than walking a keyspace that is usually far larger.
func (tx *ReadTx) Len() int {
	return len(tx.store.data) - tx.countExpiring(true)
}

// Expiring counts the live keys that carry an expiry.
func (tx *ReadTx) Expiring() int {
	return tx.countExpiring(false)
}

// countExpiring counts the keys in the expiry index that are past their expiry when dead is set,
// and those that are not when it is clear. It does not assume the index is a subset of the
// keyspace, so a key reclaimed without its index entry cannot make the count drift.
func (tx *ReadTx) countExpiring(dead bool) int {
	tx.seeAll()

	count := 0
	for key := range tx.store.expires {
		if entry, ok := tx.store.data[key]; ok && tx.expired(entry) == dead {
			count++
		}
	}

	return count
}

func (tx *ReadTx) expired(entry Entry) bool {
	return !entry.ExpiresAt.IsZero() && !entry.ExpiresAt.After(tx.now)
}

// Tx reads and changes the keyspace while the store is locked for writing. It is only
// valid for the duration of the Write call that produced it.
type Tx struct {
	ReadTx
	// pending collects what the transaction changed, for the log to take at commit. It stays
	// empty on a store with no log, so an in-memory store pays nothing for it.
	pending []record
	// whole says where in pending a key's latest full value is, for a delta to be folded into. That
	// value is only encoded at commit, by when it may hold the change a delta would repeat.
	whole map[string]int
	// speculative marks a transaction that is being run only to find out what it would change.
	// It is put back afterwards, so it hands out copies rather than the stored values and it
	// tells no watcher anything.
	speculative bool
	// undoLog is what rollback puts back, and is filled only while speculating.
	undoLog []undo
	// rev is the revision the transaction commits at, and changed whether it has made a change a
	// caller can see, which is what decides whether the store's revision moves at all.
	rev     int64
	changed bool
}

// undo is what one key held before the transaction touched it.
type undo struct {
	key     string
	entry   Entry
	existed bool
}

// captureUndo remembers the current state of key so rollback can restore it.
func (tx *Tx) captureUndo(key string) {
	if !tx.speculative {
		return
	}

	entry, existed := tx.store.data[key]
	tx.undoLog = append(tx.undoLog, undo{key: key, entry: entry, existed: existed})
}

// rollback puts the keyspace back the way it was, newest change first.
//
// It only has to restore map entries. What a container held is safe already: a speculative
// transaction never hands out the stored value, only a copy, so nothing it did reached the
// originals.
func (tx *Tx) rollback() {
	for i := len(tx.undoLog) - 1; i >= 0; i-- {
		step := tx.undoLog[i]

		// Putting a key back or taking one out changes the key set, so an order cached while
		// speculating is not the order any more. Overwrites leave it alone, or every write in a
		// cluster would cost the next SCAN a sort of the whole keyspace.
		if _, exists := tx.store.data[step.key]; exists != step.existed {
			tx.store.sorted = nil
		}

		if !step.existed {
			delete(tx.store.data, step.key)
			delete(tx.store.expires, step.key)

			continue
		}

		tx.store.data[step.key] = step.entry
		if step.entry.ExpiresAt.IsZero() {
			delete(tx.store.expires, step.key)
		} else {
			tx.store.expires[step.key] = struct{}{}
		}
	}

	tx.undoLog = nil
}

// signalChange marks a key's watchers unless the transaction is speculative. Telling a watcher
// about a change that is about to be undone would abort an unrelated client's transaction over
// something that never happened; the apply that follows signals for real.
func (tx *Tx) signalChange(key string) {
	if tx.speculative {
		return
	}

	tx.store.signalChange(key)
}

// Get returns the entry stored under key, removing it first if it is past its expiry.
func (tx *Tx) Get(key string) (Entry, bool) {
	entry, ok := tx.store.data[key]
	if !ok {
		return Entry{}, false
	}
	if tx.expired(entry) {
		tx.discard(key)

		return Entry{}, false
	}

	if tx.speculative {
		// The caller is free to change a container in place, so while speculating it may only
		// ever be given one it is free to ruin.
		entry.Value = tx.store.codec.Clone(entry.Value)

		return entry, true
	}

	return tx.store.ownValue(key, entry), true
}

// Set stores entry under key, replacing whatever was there. The key keeps its CreateRevision
// when it already held a live value, and takes the transaction's revision otherwise.
func (tx *Tx) Set(key string, entry Entry) {
	tx.stamp(key, &entry)
	tx.put(key, entry)
}

// stamp fills in the revisions of an entry about to be stored under key, and reports whether it
// replaces a live one that has the same expiry.
func (tx *Tx) stamp(key string, entry *Entry) (sameExpiry bool) {
	entry.CreateRevision, entry.ModRevision = tx.rev, tx.rev
	old, ok := tx.store.data[key]
	if !ok || tx.expired(old) {
		return false
	}
	entry.CreateRevision = old.CreateRevision

	return old.ExpiresAt.Equal(entry.ExpiresAt)
}

// SetDelta is Set for a value that differs from the stored one by what delta describes, which is what
// goes into the log in place of the value where that is possible. delta is called at most once, before
// SetDelta returns, and gives nil for a change it cannot describe. It needs a DeltaCodec.
//
// A cluster is still sent whole values. A node from before deltas would skip one without a word and go
// on without the change, so they have to wait until no such node can be left in a cluster that is
// being upgraded one node at a time. Every node already applies the ones it is sent.
//
// Exported for internal/server to reach across the package boundary, and outside the v1
// compatibility promise: see website/content/docs/compatibility.md.
func (tx *Tx) SetDelta(key string, entry Entry, delta func() []byte) {
	sameExpiry := tx.stamp(key, &entry)
	if !sameExpiry || tx.speculative || !tx.store.recording() || !tx.store.logsDeltas(key) {
		tx.put(key, entry)

		return
	}

	if at, ok := tx.whole[key]; ok {
		tx.store.store(key, entry)
		tx.signalChange(key)
		tx.pending[at].value = entry.Value

		return
	}

	change := delta()
	if change == nil {
		tx.put(key, entry)

		return
	}

	tx.store.store(key, entry)
	tx.signalChange(key)
	tx.record(&record{Op: opDelta, Key: key, Value: change, ExpiresAt: entry.ExpiresAt, Rev: entry.ModRevision})
}

// logsDeltas reports whether a delta to key would replay to the value in memory.
func (s *Store) logsDeltas(key string) bool {
	if _, ok := s.codec.(DeltaCodec); !ok {
		return false
	}
	_, behind := s.unlogged[key]

	return !behind
}

// put stores entry exactly as given, revisions included, which is what a replay that has them
// written down needs.
func (tx *Tx) put(key string, entry Entry) {
	tx.captureUndo(key)
	tx.store.store(key, entry)
	tx.signalChange(key)
	tx.record(&record{
		Op: opSet, Key: key, value: entry.Value, ExpiresAt: entry.ExpiresAt,
		Rev: entry.ModRevision, CreateRev: entry.CreateRevision,
	})
}

// store puts entry into the keyspace and keeps the indexes in step with it.
func (s *Store) store(key string, entry Entry) {
	if s.data == nil {
		s.data = make(map[string]Entry)
	}

	if _, existed := s.data[key]; !existed {
		s.sorted = nil
	}

	s.data[key] = entry
	if entry.ExpiresAt.IsZero() {
		delete(s.expires, key)
	} else {
		if s.expires == nil {
			s.expires = make(map[string]struct{})
		}
		s.expires[key] = struct{}{}
	}
}

// Delete removes key and reports whether it was there to begin with.
func (tx *Tx) Delete(key string) bool {
	if _, ok := tx.Get(key); !ok {
		return false
	}

	tx.remove(key)

	return true
}

// Flush removes every key.
func (tx *Tx) Flush() {
	if len(tx.store.data) == 0 {
		return
	}

	if tx.speculative {
		for key := range tx.store.data {
			tx.captureUndo(key)
		}
	}

	clear(tx.store.data)
	clear(tx.store.expires)
	tx.store.sorted = nil
	if !tx.speculative {
		tx.store.signalFlush()
		tx.store.removed = tx.rev
	}
	tx.record(&record{Op: opFlush, Rev: tx.rev})
}

// remove deletes key as a change callers can see, so it marks the key's watchers.
func (tx *Tx) remove(key string) {
	tx.discard(key)
	if !tx.speculative {
		tx.store.removed = tx.rev
	}
	tx.signalChange(key)
	tx.record(&record{Op: opDel, Key: key, Rev: tx.rev})
}

// record queues a change for the log. It sits beside every signalChange call and nowhere else,
// because the two answer the same question: is this something a caller can see, or is it the
// store tidying up after itself? Reclaiming an expired key is the latter, and needs no record
// of its own — the expiry that condemned it is already in the entry the log holds.
func (tx *Tx) record(rec *record) {
	// Before the check below: a store with no log keeps no records but still counts revisions.
	tx.changed = true

	if !tx.speculative && !tx.store.recording() {
		return
	}

	switch rec.Op {
	case opSet:
		if tx.whole == nil {
			tx.whole = make(map[string]int)
		}
		tx.whole[rec.Key] = len(tx.pending)
	case opDel:
		delete(tx.whole, rec.Key)
	case opFlush:
		clear(tx.whole)
	}

	tx.pending = append(tx.pending, *rec)
}

// restore applies one replayed record. A key already past its expiry is removed rather than
// restored: it would not be visible anyway, and dropping it here keeps it out of the rewrite
// that follows.
//
// A record that carries its revisions keeps them. One that does not, written before kvs kept
// revisions or stripped of the leader's guess by ApplyReplicated, takes the transaction's.
func (tx *Tx) restore(rec *record) error {
	rec.Key = bytetext.Unescape(rec.Key)

	switch rec.Op {
	case opRev:
		tx.raise(rec.Rev)
	case opFlush:
		tx.Flush()
		tx.raise(rec.Rev)
	case opDel:
		tx.Delete(rec.Key)
		tx.raise(rec.Rev)
	case opSet:
		if !rec.ExpiresAt.IsZero() && !rec.ExpiresAt.After(tx.now) {
			// Gone, and with it whatever an earlier record left under the key, which would otherwise
			// come back to life. Its revision was handed out all the same.
			tx.Delete(rec.Key)
			tx.raise(rec.Rev)

			return nil
		}

		value, err := tx.store.codec.Decode(rec.Value)
		if err != nil {
			return fmt.Errorf("decode %q: %w", rec.Key, err)
		}

		entry := Entry{Value: value, ExpiresAt: rec.ExpiresAt}
		if rec.Rev == 0 {
			tx.Set(rec.Key, entry)

			return nil
		}

		entry.CreateRevision, entry.ModRevision = rec.CreateRev, rec.Rev
		tx.put(rec.Key, entry)
		tx.raise(rec.Rev)
	case opDelta:
		return tx.restoreDelta(rec)
	default:
		// Refusing to start beats starting with part of the keyspace missing.
		return fmt.Errorf("unknown log operation %q", rec.Op)
	}

	return nil
}

func (tx *Tx) restoreDelta(rec *record) error {
	entry, ok := tx.store.data[rec.Key]
	if !ok {
		if rec.ExpiresAt.IsZero() {
			return fmt.Errorf("change to %q, which is not there", rec.Key)
		}

		// The value it changes was dropped for having expired, and it had the same expiry.
		tx.raise(rec.Rev)

		return nil
	}

	codec, ok := tx.store.codec.(DeltaCodec)
	if !ok {
		return fmt.Errorf("change to %q: %w", rec.Key, ErrUnsupportedValue)
	}

	entry = tx.store.ownValue(rec.Key, entry)
	value, err := codec.ApplyDelta(entry.Value, rec.Value)
	if err != nil {
		return fmt.Errorf("change to %q: %w", rec.Key, err)
	}

	entry.Value, entry.ModRevision = value, tx.rev
	if rec.Rev != 0 {
		entry.ModRevision = rec.Rev
	}
	tx.put(rec.Key, entry)
	tx.raise(rec.Rev)

	return nil
}

// raise carries the transaction forward to the revision a replayed record was written at, so the
// store comes back at the revision it stopped at rather than one past whatever survived the
// rewrite. A record from before revisions carries zero and moves nothing.
func (tx *Tx) raise(rev int64) {
	if rev == 0 {
		return
	}

	if rev > tx.rev {
		tx.rev = rev
	}
	tx.changed = true
}

// discard reclaims key and keeps the expiry index in step, without marking its watchers.
// Reclaiming a key that has already expired is bookkeeping rather than a change: a watch
// survives its key reaching an expiry it was armed against, and otherwise the sweep's random
// sample would decide whether an unrelated caller's optimistic commit went through.
func (tx *Tx) discard(key string) {
	tx.captureUndo(key)
	if !tx.speculative {
		tx.store.removed = max(tx.store.removed, tx.store.data[key].ModRevision)
	}
	delete(tx.store.data, key)
	delete(tx.store.expires, key)
	tx.store.sorted = nil
}

// reapExpired reclaims expired keys from a bounded sample of those that carry an expiry. Go
// randomizes where a map range starts, so successive writes look at different candidates and
// the set is covered over time.
//
// Sweeping here rather than on a timer keeps the Store free of a goroutine it would have to
// own and shut down, and a keyspace with no expiries pays nothing.
func (tx *Tx) reapExpired() {
	inspected := 0
	for key := range tx.store.expires {
		if inspected == reapSample {
			return
		}
		inspected++

		if entry, ok := tx.store.data[key]; !ok || tx.expired(entry) {
			tx.discard(key)
		}
	}
}

// Watch reports whether any of the keys it tracks has changed since it was created.
type Watch struct {
	store   *Store
	keys    []string
	changed atomic.Bool
}

// Conflicted reports whether a watched key changed. A caller holding the store's write lock
// sees a stable answer, because every change is made under that lock.
func (w *Watch) Conflicted() bool {
	return w.changed.Load()
}

// Close stops tracking. It is safe to call more than once, and it must not be called from
// inside a Read or Write callback, because it takes the store lock itself.
func (w *Watch) Close() {
	w.store.mu.Lock()
	defer w.store.mu.Unlock()

	for _, key := range w.keys {
		watchers := w.store.watchers[key]
		delete(watchers, w)
		if len(watchers) == 0 {
			delete(w.store.watchers, key)
		}
	}

	w.keys = nil
}

func (s *Store) signalChange(key string) {
	if len(s.watchers) == 0 {
		return
	}

	for watch := range s.watchers[key] {
		watch.changed.Store(true)
	}
}

// signalFlush marks every watch, because a flush changes every key.
func (s *Store) signalFlush() {
	for _, watchers := range s.watchers {
		for watch := range watchers {
			watch.changed.Store(true)
		}
	}
}
