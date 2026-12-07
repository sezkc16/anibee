package engine

import (
	"encoding/json"

	"fmt"
	"github.com/anacrolix/torrent"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func (s *server) routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /health", s.handleHealth)
	mux.HandleFunc("POST /torrents", s.handleAdd)
	mux.HandleFunc("GET /torrents/{hash}/status", s.handleStatus)
	mux.HandleFunc("POST /torrents/{hash}/pause", s.handlePause)
	mux.HandleFunc("POST /torrents/{hash}/resume", s.handleResume)
	mux.HandleFunc("POST /torrents/{hash}/mode", s.handleMode)
	mux.HandleFunc("POST /torrents/{hash}/remove", s.handleRemove)
	mux.HandleFunc("GET /stream/{hash}", s.handleStream)
	mux.HandleFunc("POST /memory-pressure", s.handleMemoryPressure)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, fmt.Errorf("no such route: %s %s", r.Method, r.URL.Path))
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, err error) {
	writeJSON(w, code, map[string]string{"error": err.Error()})
}

func (s *server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "version": version})
}

// normalizeHash validates a {hash} path value: 40 hex chars, lowercased.
func normalizeHash(raw string) (string, error) {
	h := strings.ToLower(strings.TrimSpace(raw))
	if len(h) != 40 {
		return "", fmt.Errorf("invalid infohash %q", raw)
	}
	for _, c := range h {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return "", fmt.Errorf("invalid infohash %q", raw)
		}
	}
	return h, nil
}

func (s *server) lookup(hash string) *entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.entries[hash]
}

func decodeAddRequest(r *http.Request) (addRequest, error) {
	var req addRequest
	if r.Body != nil {
		dec := json.NewDecoder(r.Body)
		if err := dec.Decode(&req); err != nil && err.Error() != "EOF" {
			return req, fmt.Errorf("invalid JSON body: %w", err)
		}
	}
	if req.DownloadDir != "" {
		abs, err := filepath.Abs(req.DownloadDir)
		if err != nil {
			return req, err
		}
		req.DownloadDir = abs
	}
	return req, nil
}

// handleAdd registers the torrent immediately (so status polling by
// infohash works during the metadata wait, with live peer counts), then
// waits up to metadataTimeout for metadata before responding. On timeout
// it responds 504 but the torrent stays registered and keeps fetching
// metadata; Dart can poll status and re-POST to get the file info.
func (s *server) handleAdd(w http.ResponseWriter, r *http.Request) {
	req, err := decodeAddRequest(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if req.DownloadDir == "" {
		writeError(w, http.StatusBadRequest, fmt.Errorf("downloadDir is required"))
		return
	}
	if req.Mode != "" && !validMode(req.Mode) {
		writeError(w, http.StatusBadRequest, fmt.Errorf("invalid mode %q", req.Mode))
		return
	}
	// Resolve the infohash up front so the entry can be registered before
	// the torrent is added / metadata arrives.
	_, hash, err := s.buildSpec(req)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}

	s.mu.Lock()
	e := s.entries[hash]
	if e == nil {
		e = &entry{hash: hash}
		s.entries[hash] = e
	}
	s.mu.Unlock()

	e.mu.Lock()
	active := e.t != nil
	sameDir := e.downloadDir == "" || e.downloadDir == req.DownloadDir
	e.mu.Unlock()
	if active && !sameDir {
		writeError(w, http.StatusConflict,
			fmt.Errorf("torrent %s already active with a different downloadDir; remove it first", hash))
		return
	}
	if !active {
		if err := s.activate(e, req); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
	} else if req.Mode != "" {
		// Re-adding a live torrent with a mode (e.g. a stream
		// upgraded to Download) switches its priorities — and
		// spills RAM to disk for Download (2.4.9).
		if err := e.setMode(req.Mode); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
	}
	s.waitMetadata(w, r, e)
}

// waitMetadata blocks until metadata is processed or the timeout hits,
// then writes the add response (or a 504 error; torrent stays registered).
func (s *server) waitMetadata(w http.ResponseWriter, r *http.Request, e *entry) {
	e.mu.Lock()
	ready := e.hasMetadata
	metaReady := e.metaReady
	e.mu.Unlock()
	if !ready {
		timer := time.NewTimer(metadataTimeout)
		defer timer.Stop()
		select {
		case <-metaReady:
		case <-timer.C:
			writeError(w, http.StatusGatewayTimeout,
				fmt.Errorf("timed out waiting for torrent metadata; torrent stays registered, poll status"))
			return
		case <-r.Context().Done():
			return
		}
	}
	writeJSON(w, http.StatusOK, e.infoResponse())
}

func (s *server) handleStatus(w http.ResponseWriter, r *http.Request) {
	hash, err := normalizeHash(r.PathValue("hash"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	e := s.lookup(hash)
	if e == nil {
		writeError(w, http.StatusNotFound, fmt.Errorf("unknown torrent %s", hash))
		return
	}
	writeJSON(w, http.StatusOK, e.status())
}

// status computes the live status. Pre-metadata it reports zeros with live
// peer counts and hasMetadata=false, so Dart's connecting dialog can show
// found/connected while BEP9 metadata is still being fetched.
func (e *entry) status() statusJSON {
	e.mu.Lock()
	t, selected, paused, hasMetadata := e.t, e.selected, e.paused, e.hasMetadata
	fileSize, snap, mode, mem := e.fileSize, e.snap, e.mode, e.mem
	e.mu.Unlock()

	if t == nil {
		// Paused (or mid-activation): serve the snapshot, no peers/speed.
		snap.Paused = paused
		snap.HasMetadata = hasMetadata
		snap.Mode = mode
		snap.PeersConnected = 0
		snap.PeersFound = 0
		snap.SeedersConnected = 0
		snap.LeechersConnected = 0
		snap.SpeedBps = 0
		snap.MemoryBytes = 0
		return snap
	}

	stats := t.Stats()
	st := statusJSON{
		PeersConnected:   stats.ActivePeers,
		PeersFound:       stats.TotalPeers,
		SeedersConnected: stats.ConnectedSeeders,
		Paused:           false,
		HasMetadata:      hasMetadata,
		Mode:             mode,
	}
	st.LeechersConnected = st.PeersConnected - st.SeedersConnected
	if st.LeechersConnected < 0 {
		st.LeechersConnected = 0
	}
	if st.PeersFound < st.PeersConnected {
		st.PeersFound = st.PeersConnected
	}
	st.SpeedBps = e.sampleSpeed(stats.BytesReadData.Int64())

	if !hasMetadata || selected == nil {
		return st
	}
	st.TotalBytes = fileSize
	st.DownloadedBytes = selected.BytesCompleted()
	if st.DownloadedBytes > st.TotalBytes {
		st.DownloadedBytes = st.TotalBytes
	}
	if st.TotalBytes > 0 {
		st.Fraction = float64(st.DownloadedBytes) / float64(st.TotalBytes)
	}
	st.Complete = st.TotalBytes > 0 && st.DownloadedBytes >= st.TotalBytes
	st.HeadBytes = headBytes(selected)
	st.Storage = "disk"
	st.EverDownloadedBytes = st.DownloadedBytes
	st.WindowReady = st.Complete
	if mem != nil && !mem.isSpilled() {
		st.Storage = "memory"
		st.MemoryBytes = mem.memoryBytes()
		st.EverDownloadedBytes = e.everDownloadedBytes(selected)
		if mode == modePrefetch {
			e.mu.Lock()
			pieceLength := e.pieceLength
			e.mu.Unlock()
			st.WindowReady = st.Complete || prefetchWindowReady(mem, selected, pieceLength)
		}
	}

	e.mu.Lock()
	e.snap = st
	e.mu.Unlock()
	return st
}

// everDownloadedBytes is the selected-file bytes ever verified
// complete this entry's lifetime (2.4.9): monotonic across RAM
// eviction and pause/resume, unlike BytesCompleted.
func (e *entry) everDownloadedBytes(selected *torrent.File) int64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.everPieces) == 0 || e.pieceLength <= 0 {
		return 0
	}
	var n int64
	for index := range e.everPieces {
		pieceBegin := int64(index) * e.pieceLength
		pieceEnd := pieceBegin + e.pieceLength
		lo := max(pieceBegin, e.fileBegin)
		hi := min(pieceEnd, e.fileEnd)
		if hi > lo {
			n += hi - lo
		}
	}
	if n > selected.Length() {
		n = selected.Length()
	}
	return n
}

// prefetchWindowReady reports whether every selected-file piece
// inside the prefetch head window is verified in RAM.
func prefetchWindowReady(mem *memStore, selected *torrent.File, pieceLength int64) bool {
	begin, end := selected.BeginPieceIndex(), selected.EndPieceIndex()
	if end <= begin || pieceLength <= 0 {
		return false
	}
	for i := 0; i < end-begin; i++ {
		if int64(i)*pieceLength >= prefetchWindowBytes {
			break
		}
		if !mem.pieceComplete(begin + i) {
			return false
		}
	}
	return true
}

// sampleSpeed derives current download speed from BytesReadData deltas
// between status polls, lightly smoothed. First sample after activation
// reports 0.
func (e *entry) sampleSpeed(readBytes int64) int64 {
	now := time.Now()
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.lastSample.IsZero() {
		if dt := now.Sub(e.lastSample).Seconds(); dt >= 0.2 {
			inst := float64(readBytes-e.lastReadBytes) / dt
			if inst < 0 {
				inst = 0
			}
			if e.speedBps == 0 {
				e.speedBps = inst
			} else {
				e.speedBps = 0.5*e.speedBps + 0.5*inst
			}
			e.lastReadBytes = readBytes
			e.lastSample = now
		}
	} else {
		e.lastReadBytes = readBytes
		e.lastSample = now
	}
	return int64(e.speedBps)
}

// headBytes is the contiguous bytes available from the start of the file:
// complete pieces from the beginning, stopping at the first incomplete
// one. Piece-granular, which matches what the reader can serve without
// waiting.
func headBytes(f *torrent.File) int64 {
	var n int64
	for _, ps := range f.State() {
		if !ps.Complete {
			break
		}
		n += ps.Bytes
	}
	return n
}

func (s *server) handlePause(w http.ResponseWriter, r *http.Request) {
	hash, err := normalizeHash(r.PathValue("hash"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	e := s.lookup(hash)
	if e == nil {
		writeError(w, http.StatusNotFound, fmt.Errorf("unknown torrent %s", hash))
		return
	}
	// Snapshot first so status-while-paused reports real progress.
	_ = e.status()
	e.mu.Lock()
	already := e.paused
	e.paused = true
	e.mu.Unlock()
	if !already {
		e.deactivate()
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "paused": true})
}

// handleResume re-adds a paused torrent (completion state on disk makes it
// continue, not restart). The body may repeat the add fields; if the
// torrent is unknown (e.g. engine restarted) a full body re-registers it.
func (s *server) handleResume(w http.ResponseWriter, r *http.Request) {
	hash, err := normalizeHash(r.PathValue("hash"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	req, err := decodeAddRequest(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if req.Mode != "" && !validMode(req.Mode) {
		writeError(w, http.StatusBadRequest, fmt.Errorf("invalid mode %q", req.Mode))
		return
	}
	e := s.lookup(hash)
	if e == nil {
		if req.DownloadDir == "" || (req.Magnet == "" && req.TorrentPath == "") {
			writeError(w, http.StatusNotFound,
				fmt.Errorf("unknown torrent %s; resume with magnet/torrentPath and downloadDir to re-register", hash))
			return
		}
		e = &entry{hash: hash}
		s.mu.Lock()
		if existing := s.entries[hash]; existing != nil {
			e = existing
		} else {
			s.entries[hash] = e
		}
		s.mu.Unlock()
	}

	e.mu.Lock()
	active := e.t != nil
	if req.Magnet == "" {
		req.Magnet = e.magnet
	}
	if req.TorrentPath == "" {
		req.TorrentPath = e.torrentPath
	}
	if len(req.TorrentBytes) == 0 {
		req.TorrentBytes = e.torrentBytes
	}
	if req.DownloadDir == "" {
		req.DownloadDir = e.downloadDir
	}
	if len(req.ExtraTrackers) == 0 {
		req.ExtraTrackers = e.extraTrackers
	}
	e.mu.Unlock()

	if !active {
		if req.DownloadDir == "" ||
			(req.Magnet == "" && req.TorrentPath == "" && len(req.TorrentBytes) == 0) {
			writeError(w, http.StatusBadRequest,
				fmt.Errorf("nothing to resume from; provide magnet/torrentBytes/torrentPath and downloadDir"))
			return
		}
		if err := s.activate(e, req); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
	} else if req.Mode != "" {
		if err := e.setMode(req.Mode); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
	}
	s.waitMetadata(w, r, e)
}

// handleMode switches a torrent's mode (stream/download/prefetch,
// 2.4.6) on a live or paused entry — prefetch promotion to
// playback and stream-to-Download upgrades use it. Priorities
// re-apply immediately when metadata is known.
func (s *server) handleMode(w http.ResponseWriter, r *http.Request) {
	hash, err := normalizeHash(r.PathValue("hash"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	var body struct {
		Mode string `json:"mode"`
	}
	if r.Body != nil {
		json.NewDecoder(r.Body).Decode(&body)
	}
	if !validMode(body.Mode) {
		writeError(w, http.StatusBadRequest, fmt.Errorf("invalid mode %q", body.Mode))
		return
	}
	e := s.lookup(hash)
	if e == nil {
		writeError(w, http.StatusNotFound, fmt.Errorf("unknown torrent %s", hash))
		return
	}
	if err := e.setMode(body.Mode); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "mode": body.Mode})
}

// handleMemoryPressure shrinks every RAM window (iOS memory
// warning, forwarded by Dart): caps halve (floors keep playback
// viable) and pieces evict down to them, protecting the
// playhead. Never fails the caller — pressure handling is
// best-effort by nature.
func (s *server) handleMemoryPressure(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	entries := make([]*entry, 0, len(s.entries))
	for _, e := range s.entries {
		entries = append(entries, e)
	}
	s.mu.Unlock()
	for _, e := range entries {
		e.mu.Lock()
		mem, mode, t := e.mem, e.mode, e.t
		e.mu.Unlock()
		if mem == nil || mem.isSpilled() {
			continue
		}
		floor := pressureFloorStreamBytes
		if mode == modePrefetch {
			floor = pressureFloorPrefetchBytes
		}
		capBytes := memCapForMode(mode) / 2
		if capBytes < floor {
			capBytes = floor
		}
		mem.setCapBytes(capBytes)
		mem.evictToCap(true)
		if t != nil {
			for _, index := range mem.drainEvicted() {
				t.Piece(index).UpdateCompletion()
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *server) handleRemove(w http.ResponseWriter, r *http.Request) {
	hash, err := normalizeHash(r.PathValue("hash"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	var body struct {
		DeleteFiles bool `json:"deleteFiles"`
	}
	if r.Body != nil {
		json.NewDecoder(r.Body).Decode(&body) // empty body is fine
	}
	e := s.lookup(hash)
	if e == nil {
		writeError(w, http.StatusNotFound, fmt.Errorf("unknown torrent %s", hash))
		return
	}
	e.mu.Lock()
	downloadDir := e.downloadDir
	e.mu.Unlock()

	e.deactivate()
	s.mu.Lock()
	delete(s.entries, hash)
	s.mu.Unlock()

	if body.DeleteFiles {
		if err := s.deleteDownloadContents(downloadDir); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		os.Remove(filepath.Join(s.dataDir, "metainfo", hash+".torrent"))
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// deleteDownloadContents removes everything inside downloadDir (the dir
// itself stays). Refuses obviously dangerous targets.
func (s *server) deleteDownloadContents(downloadDir string) error {
	if downloadDir == "" {
		return nil
	}
	clean := filepath.Clean(downloadDir)
	if clean == "/" || clean == s.dataDir || len(clean) < 4 {
		return fmt.Errorf("refusing to delete contents of %q", downloadDir)
	}
	entries, err := os.ReadDir(clean)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	for _, en := range entries {
		if err := os.RemoveAll(filepath.Join(clean, en.Name())); err != nil {
			return err
		}
	}
	return nil
}

var contentTypes = map[string]string{
	".mkv":  "video/x-matroska",
	".mp4":  "video/mp4",
	".m4v":  "video/x-m4v",
	".webm": "video/webm",
	".avi":  "video/x-msvideo",
}

// handleStream serves the selected file with Range support. The
// anacrolix reader prioritizes pieces at the read head (readahead
// window) and blocks until the needed pieces arrive; request-context
// cancellation unblocks it when the player disconnects or seeks away.
//
// The reader is deliberately NOT responsive (2.4.6). Responsive
// mode serves chunks from pieces that have not been hash-verified
// yet ("Don't wait for pieces to complete and be verified"). At
// the download frontier — exactly where the playhead sits on a
// slow swarm — that fed the decoder unverified bytes: corrupt
// grey/magenta blocks, then the demuxer resyncing/EOFing to the
// tail ("jitna download huwa utna chalta, pixel break hota aur
// ending chalajata", Two Heroes stalled at 4% with 0 seeders).
// Non-responsive reads only ever return verified bytes and block
// at the frontier, so a slow swarm means buffering, never
// corruption or a jump to the ending. Regression test:
// TestStreamServesOnlyVerifiedBytes.
func (s *server) handleStream(w http.ResponseWriter, r *http.Request) {
	hash, err := normalizeHash(r.PathValue("hash"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	e := s.lookup(hash)
	if e == nil {
		writeError(w, http.StatusNotFound, fmt.Errorf("unknown torrent %s", hash))
		return
	}
	e.mu.Lock()
	selected, paused, hasMetadata, fileName := e.selected, e.paused, e.hasMetadata, e.fileName
	e.mu.Unlock()
	if paused {
		writeError(w, http.StatusConflict, fmt.Errorf("torrent %s is paused", hash))
		return
	}
	if !hasMetadata || selected == nil {
		writeError(w, http.StatusConflict, fmt.Errorf("torrent %s has no metadata yet", hash))
		return
	}
	reader := selected.NewReader()
	defer reader.Close()
	// No SetResponsive: verified bytes only (see above).
	reader.SetReadahead(streamReadahead)
	reader.SetContext(r.Context())

	// Track this connection's read offset as a RAM eviction
	// anchor (2.4.9; multi-anchor 2.4.11): pieces behind it
	// (minus keep-behind) are dropped; a seek range request
	// registers its own offset, protecting its window while
	// it downloads — even while the pre-seek connection is
	// still open. Register at the Range start immediately,
	// before ServeContent's seeks, so the seek window is
	// protected from the first maintenance tick.
	e.mu.Lock()
	if e.readers == nil {
		e.readers = make(map[int64]*streamReaderState)
	}
	e.nextReaderID++
	readerID := e.nextReaderID
	e.readers[readerID] = &streamReaderState{
		offset:     rangeStartOffset(r.Header.Get("Range")),
		lastActive: time.Now(),
	}
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		delete(e.readers, readerID)
		e.mu.Unlock()
	}()
	tracked := &trackedReader{Reader: reader, entry: e, id: readerID}

	ext := strings.ToLower(filepath.Ext(fileName))
	ct := contentTypes[ext]
	if ct == "" {
		ct = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ct)
	http.ServeContent(w, r, filepath.Base(fileName), time.Time{}, tracked)
}

// trackedReader wraps a torrent Reader, reporting its
// file-relative offset to the entry for RAM eviction anchoring.
type trackedReader struct {
	torrent.Reader
	entry *entry
	id    int64
	pos   int64
}

func (tr *trackedReader) report() {
	tr.entry.mu.Lock()
	if st := tr.entry.readers[tr.id]; st != nil {
		st.offset = tr.pos
		st.lastActive = time.Now()
	}
	tr.entry.lastAnchor = tr.pos
	tr.entry.mu.Unlock()
}

func (tr *trackedReader) Read(b []byte) (int, error) {
	n, err := tr.Reader.Read(b)
	if n > 0 {
		tr.pos += int64(n)
		tr.report()
	}
	return n, err
}

func (tr *trackedReader) Seek(off int64, whence int) (int64, error) {
	pos, err := tr.Reader.Seek(off, whence)
	if err == nil {
		tr.pos = pos
		// ServeContent probes the size with Seek(0, SeekEnd)
		// before seeking to the range start — that probe is
		// not the playhead and must not move the eviction
		// anchor to the file end (2.4.11: an eviction tick
		// landing there made the whole window evictable).
		if whence != io.SeekEnd {
			tr.report()
		}
	}
	return pos, err
}

// rangeStartOffset parses the start byte of a single-range
// "bytes=N-" / "bytes=N-M" header for reader registration.
// Suffix ranges ("bytes=-N", tail probes) and unparseable
// headers register at 0; the first real seek/read reports the
// true offset moments later.
func rangeStartOffset(header string) int64 {
	rest, ok := strings.CutPrefix(header, "bytes=")
	if !ok {
		return 0
	}
	start, _, _ := strings.Cut(rest, "-")
	n, err := strconv.ParseInt(strings.TrimSpace(start), 10, 64)
	if err != nil || n < 0 {
		return 0
	}
	return n
}
