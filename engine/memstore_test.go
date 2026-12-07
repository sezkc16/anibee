package engine

// 2.4.9 in-memory streaming tests.
//
// User ask: torrent streaming must not store downloaded data on
// device storage ("seanime toh phone k storage pe save nahi
// hota"). Stream/prefetch pieces live in a capped RAM window;
// pieces behind the playhead are evicted and re-downloaded on
// seek-back (buffering, verified bytes only — 2.4.6 frontier
// rule intact); explicit Downloads still write disk, and
// upgrading a stream to Download spills the RAM window to disk.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/anacrolix/torrent/metainfo"
)

// shrinkMemCaps makes the RAM window tiny for one test so
// eviction/seek-back behaviour is observable with small files.
func shrinkMemCaps(t *testing.T, streamCap, prefetchCap, prefetchWindow int64) {
	t.Helper()
	oldStream, oldPrefetch, oldWindow := streamMemCapBytes, prefetchMemCapBytes, prefetchWindowBytes
	oldBehind, oldAhead := keepBehindBytes, aheadWindowBytes
	oldHead, oldFloorS, oldFloorP := headPriorityBytes, pressureFloorStreamBytes, pressureFloorPrefetchBytes
	streamMemCapBytes, prefetchMemCapBytes, prefetchWindowBytes = streamCap, prefetchCap, prefetchWindow
	keepBehindBytes, aheadWindowBytes = 1<<20, 2<<20
	headPriorityBytes = 1 << 20
	pressureFloorStreamBytes, pressureFloorPrefetchBytes = 2<<20, 2<<20
	t.Cleanup(func() {
		streamMemCapBytes, prefetchMemCapBytes, prefetchWindowBytes = oldStream, oldPrefetch, oldWindow
		keepBehindBytes, aheadWindowBytes = oldBehind, oldAhead
		headPriorityBytes, pressureFloorStreamBytes, pressureFloorPrefetchBytes = oldHead, oldFloorS, oldFloorP
	})
}

// addTorrentMode adds with an explicit (non-existent)
// downloadDir and returns it, so tests can assert stream mode
// never creates it.
func addTorrentMode(t *testing.T, base string, s *testSeeder, mode string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "dl")
	body := fmt.Sprintf(`{"magnet":%q,"downloadDir":%q,"mode":%q}`, s.magnet, dir, mode)
	resp, err := http.Post(base+"/torrents", "application/json", bytes.NewReader([]byte(body)))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("add status %d: %s", resp.StatusCode, b)
	}
	return dir
}

type memStatus struct {
	Storage             string  `json:"storage"`
	MemoryBytes         int64   `json:"memoryBytes"`
	DownloadedBytes     int64   `json:"downloadedBytes"`
	EverDownloadedBytes int64   `json:"everDownloadedBytes"`
	HeadBytes           int64   `json:"headBytes"`
	Complete            bool    `json:"complete"`
	WindowReady         bool    `json:"windowReady"`
	Fraction            float64 `json:"fraction"`
	Mode                string  `json:"mode"`
}

func getStatus(t *testing.T, base, hash string) memStatus {
	t.Helper()
	resp, err := http.Get(base + "/torrents/" + hash + "/status")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var st memStatus
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		t.Fatal(err)
	}
	return st
}

func waitStatus(t *testing.T, base, hash string, what string, ok func(memStatus) bool) memStatus {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		st := getStatus(t, base, hash)
		if ok(st) {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s; last status %+v", what, st)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// Stream mode writes nothing to the download dir (it is not
// even created), reports memory storage, and serves byte-exact.
func TestStreamMemoryWritesNothingToDisk(t *testing.T) {
	seeder := startSeeder(t, 8<<20, 256<<10, 0)
	base := startTestEngine(t)
	dir := addTorrentMode(t, base, seeder, "stream")

	resp, err := http.Get(base + "/stream/" + seeder.hash)
	if err != nil {
		t.Fatal(err)
	}
	full, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(full, seeder.data) {
		t.Fatalf("stream mismatch: got %d bytes", len(full))
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("stream mode created downloadDir %s (err=%v) — data must stay in RAM", dir, err)
	}
	st := getStatus(t, base, seeder.hash)
	if st.Storage != "memory" {
		t.Fatalf("storage = %q, want memory", st.Storage)
	}
	if st.MemoryBytes == 0 {
		t.Fatal("memoryBytes = 0 after streaming 8 MiB")
	}
	if st.EverDownloadedBytes != int64(len(seeder.data)) {
		t.Fatalf("everDownloadedBytes = %d, want %d", st.EverDownloadedBytes, len(seeder.data))
	}
}

// With a RAM cap far smaller than the file, sequential playback
// evicts behind the playhead (held bytes stay capped, ever
// bytes reach 100%), and seeking back to the start re-downloads
// the evicted range byte-exact instead of serving holes/zeros.
func TestStreamEvictionAndSeekBackRefetch(t *testing.T) {
	shrinkMemCaps(t, 4<<20, 4<<20, 2<<20)
	seeder := startSeeder(t, 16<<20, 256<<10, 0)
	base := startTestEngine(t)
	dir := addTorrentMode(t, base, seeder, "stream")

	resp, err := http.Get(base + "/stream/" + seeder.hash)
	if err != nil {
		t.Fatal(err)
	}
	full, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(full, seeder.data) {
		t.Fatalf("sequential stream mismatch: got %d bytes", len(full))
	}
	// Let maintenance evict down to the cap.
	st := waitStatus(t, base, seeder.hash, "eviction to cap", func(st memStatus) bool {
		return st.MemoryBytes <= (4<<20)+(256<<10)
	})
	if st.EverDownloadedBytes != int64(len(seeder.data)) {
		t.Fatalf("everDownloadedBytes = %d, want %d (all pieces passed through the window)",
			st.EverDownloadedBytes, len(seeder.data))
	}
	if st.DownloadedBytes >= int64(len(seeder.data)) {
		t.Fatalf("downloadedBytes = %d, want < file size (behind pieces evicted)",
			st.DownloadedBytes)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("stream mode created downloadDir %s", dir)
	}

	// Seek back to the start: evicted head must re-download
	// byte-exact (buffering), never zeros/corruption/EOF.
	req, _ := http.NewRequest("GET", base+"/stream/"+seeder.hash, nil)
	req.Header.Set("Range", "bytes=0-1048575")
	resp2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	head, err := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if resp2.StatusCode != http.StatusPartialContent {
		t.Fatalf("seek-back status %d, want 206", resp2.StatusCode)
	}
	if !bytes.Equal(head, seeder.data[:1<<20]) {
		t.Fatalf("seek-back bytes mismatch: got %d bytes (evicted range must re-download exact)", len(head))
	}
}

// Prefetch fetches only the head window into RAM: windowReady
// flips, the whole file is not held, nothing touches disk, and
// promotion to stream plays from the same RAM store.
func TestPrefetchWindowMemoryOnly(t *testing.T) {
	shrinkMemCaps(t, 8<<20, 6<<20, 4<<20)
	seeder := startSeeder(t, 16<<20, 256<<10, 0)
	base := startTestEngine(t)
	dir := addTorrentMode(t, base, seeder, "prefetch")

	st := waitStatus(t, base, seeder.hash, "prefetch window ready", func(st memStatus) bool {
		return st.WindowReady
	})
	if st.Storage != "memory" {
		t.Fatalf("storage = %q, want memory", st.Storage)
	}
	if st.HeadBytes < 4<<20 {
		t.Fatalf("headBytes = %d, want >= prefetch window 4 MiB", st.HeadBytes)
	}
	if st.DownloadedBytes >= int64(len(seeder.data)) {
		t.Fatalf("prefetch held the whole file (%d bytes) — window must bound it", st.DownloadedBytes)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("prefetch created downloadDir %s", dir)
	}

	// Promote to stream (Next episode): head serves instantly
	// from RAM, byte-exact.
	body := `{"mode":"stream"}`
	resp, err := http.Post(base+"/torrents/"+seeder.hash+"/mode",
		"application/json", bytes.NewReader([]byte(body)))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("promote status %d", resp.StatusCode)
	}
	req, _ := http.NewRequest("GET", base+"/stream/"+seeder.hash, nil)
	req.Header.Set("Range", "bytes=0-1048575")
	resp2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	head, err := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(head, seeder.data[:1<<20]) {
		t.Fatal("promoted prefetch head mismatch")
	}
}

// Upgrading a live stream to Download spills the RAM window to
// disk and completes the file there byte-exact; storage flips
// to disk and RAM is freed.
func TestStreamUpgradeToDownloadSpillsToDisk(t *testing.T) {
	seeder := startSeeder(t, 8<<20, 256<<10, 0)
	base := startTestEngine(t)
	dir := addTorrentMode(t, base, seeder, "stream")

	// Stream the head first so the window holds real pieces.
	req, _ := http.NewRequest("GET", base+"/stream/"+seeder.hash, nil)
	req.Header.Set("Range", "bytes=0-2097151")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	head, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(head, seeder.data[:2<<20]) {
		t.Fatal("stream head mismatch before upgrade")
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("downloadDir exists before Download upgrade")
	}

	body := `{"mode":"download"}`
	resp2, err := http.Post(base+"/torrents/"+seeder.hash+"/mode",
		"application/json", bytes.NewReader([]byte(body)))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("upgrade status %d: %s", resp2.StatusCode, b)
	}

	st := waitStatus(t, base, seeder.hash, "download complete on disk", func(st memStatus) bool {
		return st.Complete
	})
	if st.Storage != "disk" {
		t.Fatalf("storage = %q, want disk after upgrade", st.Storage)
	}
	if st.MemoryBytes != 0 {
		t.Fatalf("memoryBytes = %d after spill, want 0 (RAM freed)", st.MemoryBytes)
	}
	// Selected file lands at downloadDir/<fileName> byte-exact.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, en := range entries {
		if en.IsDir() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, en.Name()))
		if err == nil && bytes.Equal(data, seeder.data) {
			found = true
		}
	}
	if !found {
		t.Fatalf("no byte-exact downloaded file in %s (entries %v)", dir, entries)
	}
}

// Download mode still writes disk from the start (explicit
// Downloads unchanged).
func TestDownloadModeWritesDisk(t *testing.T) {
	seeder := startSeeder(t, 4<<20, 256<<10, 0)
	base := startTestEngine(t)
	dir := addTorrentMode(t, base, seeder, "download")
	st := waitStatus(t, base, seeder.hash, "download complete", func(st memStatus) bool {
		return st.Complete
	})
	if st.Storage != "disk" || st.MemoryBytes != 0 {
		t.Fatalf("download storage=%q memoryBytes=%d, want disk/0", st.Storage, st.MemoryBytes)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("downloadDir missing for explicit Download: %v", err)
	}
}

// Memory pressure halves caps and evicts, protecting the
// playhead window; the stream keeps serving afterwards.
func TestMemoryPressureShrinksWindow(t *testing.T) {
	shrinkMemCaps(t, 8<<20, 8<<20, 4<<20)
	seeder := startSeeder(t, 16<<20, 256<<10, 0)
	base := startTestEngine(t)
	addTorrentMode(t, base, seeder, "stream")

	// Fill the window by reading the first half.
	req, _ := http.NewRequest("GET", base+"/stream/"+seeder.hash, nil)
	req.Header.Set("Range", "bytes=0-8388607")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	resp2, err := http.Post(base+"/memory-pressure", "application/json", bytes.NewReader([]byte(`{}`)))
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("memory-pressure status %d", resp2.StatusCode)
	}
	// Cap halved 8 -> 4 MiB; in-flight pieces may land after
	// the pressure response, maintenance evicts back down to
	// the cap (one piece of slack for the playhead piece).
	waitStatus(t, base, seeder.hash, "memory evicted to halved cap", func(st memStatus) bool {
		return st.MemoryBytes <= (4<<20)+(256<<10)
	})
	// Stream still serves byte-exact after pressure.
	req3, _ := http.NewRequest("GET", base+"/stream/"+seeder.hash, nil)
	req3.Header.Set("Range", "bytes=0-262143")
	resp3, err := http.DefaultClient.Do(req3)
	if err != nil {
		t.Fatal(err)
	}
	head, err := io.ReadAll(resp3.Body)
	resp3.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(head, seeder.data[:256<<10]) {
		t.Fatal("stream broken after memory pressure")
	}
}

// Unit: eviction drops behind-anchor complete pieces first,
// protects the window + tail, queues evicted indices, and
// Completion flips so the client re-requests on seek-back.
func TestMemStoreEvictionUnit(t *testing.T) {
	oldBehind, oldAhead := keepBehindBytes, aheadWindowBytes
	keepBehindBytes, aheadWindowBytes = 1<<20, 2<<20
	defer func() { keepBehindBytes, aheadWindowBytes = oldBehind, oldAhead }()

	const pieceLength = 256 << 10
	info := &metainfo.Info{PieceLength: pieceLength}
	// 64 pieces = 16 MiB single file extent.
	s := newMemStore(4 << 20)
	s.info = info
	s.pieceLength = pieceLength
	s.numPieces = 64
	s.setFileExtent(0, 16<<20)
	anchor := int64(12 << 20)
	s.setAnchorsFunc(func() []int64 { return []int64{anchor} })

	// Fill pieces 0..47 complete (12 MiB held, cap 4 MiB).
	for i := 0; i < 48; i++ {
		impl := &memPieceImpl{store: s, index: i, length: pieceLength}
		if _, err := impl.WriteAt(make([]byte, pieceLength), 0); err != nil {
			t.Fatal(err)
		}
		if err := impl.MarkComplete(); err != nil {
			t.Fatal(err)
		}
	}
	// Age completions past the 2.4.11 completion grace — these
	// are old window pieces, not a seek target being copied.
	for _, p := range s.pieces {
		p.lastWrite = time.Now().Add(-time.Minute)
	}
	if s.memoryBytes() != 12<<20 {
		t.Fatalf("allocated %d, want 12 MiB", s.memoryBytes())
	}
	s.evictToCap(false)
	if got := s.memoryBytes(); got > 4<<20 {
		t.Fatalf("after eviction allocated %d > cap 4 MiB", got)
	}
	// Window around anchor (11..14 MiB => pieces 44..55) kept;
	// far-behind pieces evicted + queued + completion flipped.
	if !s.pieceComplete(47) {
		t.Fatal("piece at playhead evicted")
	}
	if s.pieceComplete(0) {
		t.Fatal("far-behind piece 0 still complete after eviction")
	}
	evicted := s.drainEvicted()
	if len(evicted) == 0 {
		t.Fatal("no evicted indices queued for UpdateCompletion")
	}
	// ReadAt of an evicted piece is zeros, full length (never a
	// short read that would MarkNotComplete via the wrapper).
	impl := &memPieceImpl{store: s, index: 0, length: pieceLength}
	buf := make([]byte, 1024)
	n, err := impl.ReadAt(buf, 0)
	if err != nil || n != len(buf) {
		t.Fatalf("evicted ReadAt n=%d err=%v", n, err)
	}
}
