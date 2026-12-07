package engine

// In-memory piece storage for stream + prefetch modes (2.4.9).
//
// User ask: "esa nahi banasakte ki torrent stream pe download
// internal device pe store naho" + "seanime toh phone k storage
// pe save nahi hota" — torrent streaming must not store
// downloaded data on device storage. Until 2.4.8 stream mode
// wrote pieces to disk and deleted them at session end (2.4.3
// purge rules, after the 48 GB accumulation); the data still sat
// on internal storage for the whole session.
//
// Now stream/prefetch pieces live in RAM only, in a capped
// rolling window around the playhead (prefetch: around the file
// head). Pieces behind the playhead are evicted (dropped +
// marked not-complete so the client knows they are gone and
// re-downloads on seek-back, buffering honestly — the 2.4.6
// verified-bytes-only frontier rule is unchanged). Explicit
// Downloads still go to disk and persist; upgrading a live
// stream/prefetch to Download spills the RAM window to disk
// (spill) so the download continues instead of restarting.
//
// RAM caps (iPhone jetsam safety, alongside mpv's demuxer cache
// and MaxUnverifiedBytes): stream 256 MiB, prefetch 192 MiB
// (window 160 MiB + tail/slack). A memory-pressure signal from
// iOS (POST /memory-pressure) halves the caps and evicts down
// to them; playback keeps the pieces around the playhead.

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
)

// Window sizing. Vars (not consts) so tests can shrink them.
var (
	streamMemCapBytes   int64 = 256 << 20
	prefetchMemCapBytes int64 = 192 << 20
	// Prefetch fetches this much of the file head (plus tail
	// pieces); Next then starts instantly and streaming takes
	// over. A whole episode larger than this is NOT held in RAM.
	prefetchWindowBytes int64 = 160 << 20
	// Pieces this far behind the playhead are kept (small
	// seek-backs stay instant); further behind is evictable.
	keepBehindBytes int64 = 32 << 20
	// Pieces this far ahead of the playhead are protected from
	// eviction (reader readahead is 64 MiB; prefetch window is
	// 160 MiB from the head).
	aheadWindowBytes int64 = 160 << 20
	// Memory-pressure cap floors: playback must stay viable.
	pressureFloorStreamBytes   int64 = 64 << 20
	pressureFloorPrefetchBytes int64 = 48 << 20
	// File-head pieces protected only while the playhead is
	// still inside them (container probing at start); after
	// that they evict like any behind piece.
	headProtectBytes int64 = 8 << 20
	// A just-verified piece is never evicted for this long
	// (2.4.11): the reader waiting on it must copy it out
	// first. Evicting between completion and copy made the
	// reader serve ZEROS for that range (memstore hole
	// semantics) — corrupt bytes, demuxer resync to the tail
	// (jump to ending) or a hard load error after a seek.
	completeGrace = 5 * time.Second
)

// memCapForMode is the RAM cap for a memory-backed mode.
func memCapForMode(mode string) int64 {
	if mode == modePrefetch {
		return prefetchMemCapBytes
	}
	return streamMemCapBytes
}

type memPiece struct {
	data     []byte // nil when evicted / never written
	complete bool
	// lastRead drives the eviction grace (a piece the reader
	// just copied must not vanish under it); lastWrite is only
	// an LRU tiebreak. Grace on writes would pin a fast
	// download's whole window in RAM.
	lastRead  time.Time
	lastWrite time.Time
}

// memStore is a storage.ClientImplCloser holding pieces in RAM.
// One store per torrent activation. All methods are
// concurrent-safe; eviction never calls back into the torrent
// client synchronously (evicted indices are queued for the
// entry's maintenance goroutine, which calls UpdateCompletion
// outside storage locks).
type memStore struct {
	mu          sync.Mutex
	pieces      map[int]*memPiece
	allocated   int64 // sum of len(data) over held pieces
	capBytes    int64
	pieceLength int64
	numPieces   int
	info        *metainfo.Info
	infoHash    metainfo.Hash

	// Selected-file extent in torrent offsets + playhead
	// anchors (torrent offsets), set by the entry once
	// metadata lands. Until then fileEnd==0 and nothing is
	// protected by range. EVERY live /stream reader anchors
	// its own window (2.4.11): on a seek mpv opens a new
	// range connection at the target while the old connection
	// is still open, and the old single-anchor (smallest
	// offset) left the seek target unprotected — eviction
	// dropped exactly the pieces the seek was waiting for.
	fileBegin int64
	fileEnd   int64
	anchors   func() []int64

	// onComplete records ever-downloaded pieces (entry-owned,
	// must be cheap and never call into the client).
	onComplete func(piece int)

	evicted []int // queue for UpdateCompletion

	// Spill state: after spill() the store delegates to file
	// storage and RAM is freed.
	spilled     bool
	fileStore   storage.ClientImplCloser
	fileTorrent storage.TorrentImpl
	closed      bool
}

func newMemStore(capBytes int64) *memStore {
	return &memStore{
		pieces:   make(map[int]*memPiece),
		capBytes: capBytes,
	}
}

// OpenTorrent implements storage.ClientImpl.
func (s *memStore) OpenTorrent(
	ctx context.Context,
	info *metainfo.Info,
	infoHash metainfo.Hash,
) (storage.TorrentImpl, error) {
	s.mu.Lock()
	s.info = info
	s.infoHash = infoHash
	s.pieceLength = info.PieceLength
	s.numPieces = info.NumPieces()
	s.mu.Unlock()
	return storage.TorrentImpl{
		Piece: s.piece,
		Close: func() error { return nil },
	}, nil
}

// Close frees all RAM and closes the spilled file store, if any.
// Implements storage.ClientImplCloser.
func (s *memStore) Close() error {
	s.mu.Lock()
	s.closed = true
	s.pieces = make(map[int]*memPiece)
	s.allocated = 0
	fs := s.fileStore
	s.fileStore = nil
	s.mu.Unlock()
	if fs != nil {
		return fs.Close()
	}
	return nil
}

func (s *memStore) piece(p metainfo.Piece) storage.PieceImpl {
	return &memPieceImpl{store: s, index: p.Index(), length: p.Length()}
}

// setFileExtent records the selected file's torrent-offset range
// so eviction can protect head/tail/window pieces.
func (s *memStore) setFileExtent(begin, end int64) {
	s.mu.Lock()
	s.fileBegin, s.fileEnd = begin, end
	s.mu.Unlock()
}

func (s *memStore) setAnchorsFunc(f func() []int64) {
	s.mu.Lock()
	s.anchors = f
	s.mu.Unlock()
}

func (s *memStore) setCapBytes(capBytes int64) {
	s.mu.Lock()
	s.capBytes = capBytes
	s.mu.Unlock()
}

// memoryBytes is the RAM currently held by piece buffers.
func (s *memStore) memoryBytes() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.allocated
}

func (s *memStore) isSpilled() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.spilled
}

// drainEvicted returns queued evicted piece indices for the
// entry to pass to Torrent.Piece(i).UpdateCompletion().
func (s *memStore) drainEvicted() []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.evicted) == 0 {
		return nil
	}
	out := s.evicted
	s.evicted = nil
	return out
}

// pieceComplete reports the store's completion view of a piece
// (windowReady computation).
func (s *memStore) pieceComplete(index int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.spilled && s.fileTorrent.Piece != nil && s.info != nil {
		return s.filePieceLocked(index).Completion().Complete
	}
	p := s.pieces[index]
	return p != nil && p.complete && p.data != nil
}

// filePieceLocked builds the file-storage piece impl. Caller
// holds s.mu; only valid after spill.
func (s *memStore) filePieceLocked(index int) storage.PieceImpl {
	return s.fileTorrent.Piece(s.info.Piece(index))
}

// spill moves the RAM window to disk file storage at
// downloadDir and delegates everything there from then on
// (stream/prefetch upgraded to an explicit Download). Complete
// pieces are written and marked complete; partial buffers are
// written as-is (unwritten regions are zeros — the client
// tracks which chunks are still missing and overwrites them,
// and only complete pieces are ever read/served). RAM is freed
// only after the copy succeeds; on failure the store stays
// memory-backed and the error is returned.
func (s *memStore) spill(downloadDir string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.spilled {
		return nil
	}
	if s.info == nil {
		return fmt.Errorf("cannot save to Downloads before torrent metadata")
	}
	fs, err := newStorage(downloadDir)
	if err != nil {
		return err
	}
	ft, err := fs.OpenTorrent(context.Background(), s.info, s.infoHash)
	if err != nil {
		fs.Close()
		return err
	}
	for index, p := range s.pieces {
		if p.data == nil {
			continue
		}
		fp := ft.Piece(s.info.Piece(index))
		if _, err := fp.WriteAt(p.data, 0); err != nil {
			fs.Close()
			return fmt.Errorf("saving piece %d to Downloads: %w", index, err)
		}
		if p.complete {
			if err := fp.MarkComplete(); err != nil {
				fs.Close()
				return fmt.Errorf("saving piece %d to Downloads: %w", index, err)
			}
		}
	}
	s.fileStore = fs
	s.fileTorrent = ft
	s.spilled = true
	s.pieces = make(map[int]*memPiece)
	s.allocated = 0
	return nil
}

// evictToCap drops complete pieces until allocated <= capBytes
// (or only protected/recent pieces remain). force (memory
// pressure) also evicts protected pieces except those right at
// the playhead and very recently used. Evicted pieces are
// queued for UpdateCompletion. Called from the entry's
// maintenance goroutine and the memory-pressure handler —
// never from inside storage WriteAt/MarkComplete.
func (s *memStore) evictToCap(force bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.spilled || s.closed {
		return
	}
	for s.allocated > s.capBytes {
		victim := s.pickVictimLocked(force)
		if victim < 0 {
			return
		}
		p := s.pieces[victim]
		s.allocated -= int64(len(p.data))
		p.data = nil
		wasComplete := p.complete
		p.complete = false
		if wasComplete {
			s.evicted = append(s.evicted, victim)
		}
	}
}

// pickVictimLocked chooses the next piece to drop. A piece
// inside ANY live reader's window [anchor-keepBehind,
// anchor+aheadWindow] (or head/tail) is protected; everything
// outside all windows is evictable, complete or not — an
// incomplete buffer outside every window is dead weight
// (readahead overshoot from a closed/seeked-away reader), and
// keeping it while dropping complete pieces was the 2.4.11
// seek bug amplifier: RAM filled with partials, so eviction
// could only take the complete pieces a seek was waiting for.
// Dropping an incomplete piece loses chunks the client thinks
// it has; the piece fails its hash and re-downloads whole if
// it is ever needed again — correct, and bounded to ranges no
// reader is waiting on. Among candidates: farthest behind all
// windows first, then farthest ahead, then the gap between
// windows (LRU); incomplete before complete within a class.
func (s *memStore) pickVictimLocked(force bool) int {
	anchors := []int64{s.fileBegin}
	if s.anchors != nil {
		if got := s.anchors(); len(got) > 0 {
			anchors = got
		}
	}
	now := time.Now()
	best := -1
	var bestScore float64
	for index, p := range s.pieces {
		if p.data == nil {
			continue
		}
		pieceBegin := int64(index) * s.pieceLength
		pieceEnd := pieceBegin + int64(len(p.data))
		recent := now.Sub(p.lastRead) < 5*time.Second
		if recent && !force {
			continue
		}
		// Completion grace (2.4.11): never drop a piece the
		// waiting reader has not copied yet.
		if p.complete && !force && now.Sub(p.lastWrite) < completeGrace {
			continue
		}
		if s.protectedLocked(pieceBegin, pieceEnd, anchors) {
			if !force {
				continue
			}
			// Force (memory pressure): keep only each reader's
			// neighbourhood — the piece being copied right now
			// and the next stretch. Everything else, including
			// recently-read behind pieces, goes; the reader
			// re-downloads (buffering) rather than corrupting.
			keepAhead := min(int64(16<<20), s.capBytes/2)
			keep := false
			for _, anchor := range anchors {
				if pieceEnd > anchor-(1<<20) && pieceBegin < anchor+keepAhead {
					keep = true
					break
				}
			}
			if keep {
				continue
			}
		}
		// Distance outside the nearest reader window.
		behind := true  // behind every window
		ahead := true   // ahead of every window
		var dist int64  // bytes outside the nearest window edge
		first := true
		for _, anchor := range anchors {
			winBegin := anchor - keepBehindBytes
			winEnd := anchor + aheadWindowBytes
			if pieceEnd > winBegin {
				behind = false
			}
			if pieceBegin < winEnd {
				ahead = false
			}
			var d int64
			switch {
			case pieceEnd <= winBegin:
				d = winBegin - pieceEnd
			case pieceBegin >= winEnd:
				d = pieceBegin - winEnd
			default:
				d = 0
			}
			if first || d < dist {
				dist = d
				first = false
			}
		}
		var score float64
		switch {
		case behind:
			score = 2e18 + float64(dist)
		case ahead:
			score = 1e18 + float64(dist)
		default:
			// Between windows / unprotected head-tail edges: LRU.
			score = float64(now.Sub(p.lastRead).Seconds())
		}
		if !p.complete {
			score += 4e17 // dead partials before complete pieces
		}
		if best < 0 || score > bestScore {
			best, bestScore = index, score
		}
	}
	return best
}

// protectedLocked reports whether a piece range is inside any
// reader's kept window [anchor-keepBehind, anchor+aheadWindow],
// the file tail (moov/cues, 2 pieces), or the file head while
// a playhead is still near the start.
func (s *memStore) protectedLocked(pieceBegin, pieceEnd int64, anchors []int64) bool {
	for _, anchor := range anchors {
		if pieceEnd > anchor-keepBehindBytes && pieceBegin < anchor+aheadWindowBytes {
			return true
		}
	}
	if s.fileEnd > 0 {
		tailBegin := s.fileEnd - 2*s.pieceLength
		if pieceEnd > tailBegin && pieceBegin < s.fileEnd {
			return true
		}
		headEnd := s.fileBegin + headProtectBytes
		for _, anchor := range anchors {
			if anchor < headEnd && pieceBegin < headEnd && pieceEnd > s.fileBegin {
				return true
			}
		}
	}
	return false
}

// overCap reports whether eviction should run.
func (s *memStore) overCap() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.spilled && s.allocated > s.capBytes
}

type memPieceImpl struct {
	store  *memStore
	index  int
	length int64
}

func (p *memPieceImpl) getLocked() *memPiece {
	mp := p.store.pieces[p.index]
	if mp == nil {
		mp = &memPiece{}
		p.store.pieces[p.index] = mp
	}
	return mp
}

// ReadAt copies from RAM. Missing/evicted data reads as zeros
// (like holes in a sparse file): only complete pieces are ever
// read by the non-responsive reader or uploaded, and hash
// verification of an incomplete piece must see the missing
// chunks as wrong data, not an IO error. Never returns a short
// read mid-piece (the storage wrapper would MarkNotComplete).
func (p *memPieceImpl) ReadAt(b []byte, off int64) (int, error) {
	s := p.store
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.spilled {
		return s.filePieceLocked(p.index).ReadAt(b, off)
	}
	mp := s.pieces[p.index]
	if mp != nil {
		mp.lastRead = time.Now()
	}
	n := copy(b, sliceFrom(mp, off))
	for i := n; i < len(b); i++ {
		b[i] = 0
	}
	return len(b), nil
}

func sliceFrom(mp *memPiece, off int64) []byte {
	if mp == nil || mp.data == nil || off >= int64(len(mp.data)) {
		return nil
	}
	return mp.data[off:]
}

func (p *memPieceImpl) WriteAt(b []byte, off int64) (int, error) {
	s := p.store
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.spilled {
		return s.filePieceLocked(p.index).WriteAt(b, off)
	}
	mp := p.getLocked()
	if mp.data == nil {
		mp.data = make([]byte, p.length)
		s.allocated += p.length
	}
	copy(mp.data[off:], b)
	mp.lastWrite = time.Now()
	return len(b), nil
}

func (p *memPieceImpl) MarkComplete() error {
	s := p.store
	s.mu.Lock()
	if s.spilled {
		err := s.filePieceLocked(p.index).MarkComplete()
		s.mu.Unlock()
		if err == nil && s.onComplete != nil {
			s.onComplete(p.index)
		}
		return err
	}
	mp := p.getLocked()
	mp.complete = true
	mp.lastWrite = time.Now()
	onComplete := s.onComplete
	s.mu.Unlock()
	if onComplete != nil {
		onComplete(p.index)
	}
	return nil
}

func (p *memPieceImpl) MarkNotComplete() error {
	s := p.store
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.spilled {
		return s.filePieceLocked(p.index).MarkNotComplete()
	}
	// Hash failure: the buffered data is bad. Drop it to free
	// RAM; the client re-downloads the piece's chunks.
	if mp := s.pieces[p.index]; mp != nil {
		if mp.data != nil {
			s.allocated -= int64(len(mp.data))
			mp.data = nil
		}
		mp.complete = false
	}
	return nil
}

func (p *memPieceImpl) Completion() storage.Completion {
	s := p.store
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.spilled {
		return s.filePieceLocked(p.index).Completion()
	}
	mp := s.pieces[p.index]
	// Ok is always true: RAM is the definitive source — a piece
	// is complete exactly when we hold its verified buffer.
	return storage.Completion{
		Ok:       true,
		Complete: mp != nil && mp.complete && mp.data != nil,
	}
}
