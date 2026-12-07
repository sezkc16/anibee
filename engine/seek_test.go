package engine

// 2.4.11 torrent seek regression tests.
//
// User video (2.4.10, Princess Mononoke 1080p, 168 seeders in
// swarm, speed up to 14.7 MB/s, subtitles fine): "kavi seek ya
// thoda agey janepar ending hojaraha kavi esa error" — seeking
// forward repeatedly (+10 s) and switching audio tracks, around
// 01:56 the position reset to 00:00, the audio panel lost its
// tracks, then "Couldn't load episode — The video could not
// load. Check your connection and try again."
//
// Root mechanism: the RAM eviction anchor was the SMALLEST
// recent /stream reader offset. On a seek, mpv/ffmpeg opens a
// new range connection at the seek target while the old
// connection (old playhead, cache readahead) is still open, so
// the anchor stayed at the OLD position. Pieces downloaded for
// the seek target sat beyond anchor+aheadWindow — unprotected —
// and evictToCap drops farthest-ahead complete pieces first:
// exactly the seek target. A piece evicted between completion
// and the reader copying it reads back as ZEROS (memstore
// hole semantics) — corrupt bytes to the demuxer, resync/EOF
// to the tail (jump to ending) or a hard load error. Pieces
// evicted before the reader woke also forced re-download
// loops under cap pressure (stall → ffmpeg error).
//
// Fix: every live reader protects its own window (multi-anchor
// eviction), a short completion grace keeps just-verified
// pieces until the reader copies them, the ServeContent
// size-probe seek (SeekEnd) no longer moves the anchor to the
// file end, and a reader blocked waiting for seek pieces keeps
// protecting its window however long the wait.

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"
)

// readRange opens a range request and reads exactly n bytes
// (or fails the test), returning the still-open body so the
// caller can hold the connection like mpv does across a seek.
func readRange(t *testing.T, base, hash string, start, n int64) (io.ReadCloser, []byte) {
	t.Helper()
	req, _ := http.NewRequest("GET", base+"/stream/"+hash, nil)
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-", start))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusPartialContent {
		resp.Body.Close()
		t.Fatalf("range %d status %d, want 206", start, resp.StatusCode)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(resp.Body, buf); err != nil {
		resp.Body.Close()
		t.Fatalf("range %d read %d bytes: %v", start, n, err)
	}
	return resp.Body, buf
}

// Far seek while the old connection is still open: the seek
// target's pieces must survive eviction and serve byte-exact
// (buffering), never zeros/EOF/error. Repeated seeks in both
// directions, each holding the previous connection open the
// way mpv's demuxer cache does during a seek.
func TestStreamSeekForwardWithOldConnectionOpen(t *testing.T) {
	shrinkMemCaps(t, 4<<20, 4<<20, 2<<20)
	oldReadahead := streamReadahead
	streamReadahead = 2 << 20 // phone proportions: readahead < ahead window
	t.Cleanup(func() { streamReadahead = oldReadahead })
	seeder := startSeeder(t, 32<<20, 256<<10, 2<<20)
	base := startTestEngine(t)
	addTorrentMode(t, base, seeder, "stream")

	// Playback at the head; connection held open.
	oldBody, head := readRange(t, base, seeder.hash, 0, 512<<10)
	defer oldBody.Close()
	if !bytes.Equal(head, seeder.data[:512<<10]) {
		t.Fatal("head bytes mismatch")
	}

	// Seek far forward (new connection, old one still open).
	seekStart := int64(24 << 20)
	seekBody, seeked := readRange(t, base, seeder.hash, seekStart, 2<<20)
	defer seekBody.Close()
	if !bytes.Equal(seeked, seeder.data[seekStart:seekStart+(2<<20)]) {
		t.Fatalf("seek-forward bytes mismatch at %d (zeros/corruption = evicted seek window)", seekStart)
	}

	// Seek back into the evicted middle, then forward again —
	// repeated +10s-style seeks must keep landing byte-exact.
	for _, start := range []int64{8 << 20, 28 << 20, 4 << 20, 20 << 20} {
		body, got := readRange(t, base, seeder.hash, start, 1<<20)
		if !bytes.Equal(got, seeder.data[start:start+(1<<20)]) {
			body.Close()
			t.Fatalf("seek to %d bytes mismatch", start)
		}
		body.Close()
	}

	// Held memory settles bounded near the cap (protected
	// windows + completion grace slack), never the whole file:
	// partial readahead buffers outside every window evict too.
	deadline := time.Now().Add(15 * time.Second)
	for {
		st := getStatus(t, base, seeder.hash)
		if st.MemoryBytes <= 12<<20 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("memoryBytes = %d, want bounded near cap", st.MemoryBytes)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// Unit pin of the root mechanism: with the pre-seek reader
// still anchored at the head AND the seek reader anchored at
// the target, eviction must drop behind/gap pieces — never
// the seek target's just-completed pieces. (Single-anchor
// eviction dropped piece 96 first: farthest ahead beyond the
// old window.)
func TestEvictionProtectsEveryReaderWindow(t *testing.T) {
	oldBehind, oldAhead, oldHead := keepBehindBytes, aheadWindowBytes, headProtectBytes
	keepBehindBytes, aheadWindowBytes, headProtectBytes = 1<<20, 2<<20, 1<<20
	t.Cleanup(func() {
		keepBehindBytes, aheadWindowBytes, headProtectBytes = oldBehind, oldAhead, oldHead
	})

	s := newMemStore(4 << 20)
	s.pieceLength = 256 << 10
	s.numPieces = 128
	s.setFileExtent(0, 32<<20)
	// Old connection at 512 KiB + seek connection at 24 MiB.
	s.setAnchorsFunc(func() []int64 { return []int64{512 << 10, 24 << 20} })

	fill := func(index int, complete bool) {
		s.pieces[index] = &memPiece{
			data:     make([]byte, 256<<10),
			complete: complete,
			// Long past the completion grace: protection must
			// come from the reader windows, not the grace.
			lastWrite: time.Now().Add(-time.Minute),
		}
		s.allocated += 256 << 10
	}
	for i := 0; i < 20; i++ { // head + gap pieces 0-5 MiB
		fill(i, true)
	}
	fill(96, true)  // seek target at 24 MiB
	fill(97, true)  // seek target + 1
	fill(60, false) // dead partial in the gap (15 MiB)
	s.evictToCap(false)
	if s.pieces[96].data == nil || s.pieces[97].data == nil {
		t.Fatal("seek-target pieces evicted while seek reader anchored there")
	}
	if s.pieces[60].data != nil {
		t.Fatal("dead partial outside every window kept while over cap")
	}
	if s.allocated > (4<<20)+(256<<10) {
		t.Fatalf("allocated = %d, want evicted down to cap", s.allocated)
	}
}

// A just-completed piece outside every window (reader offset
// registration lagging) survives the completion grace so the
// waiting reader copies real bytes, never zeros.
func TestEvictionCompletionGrace(t *testing.T) {
	oldBehind, oldAhead, oldHead := keepBehindBytes, aheadWindowBytes, headProtectBytes
	keepBehindBytes, aheadWindowBytes, headProtectBytes = 1<<20, 2<<20, 1<<20
	t.Cleanup(func() {
		keepBehindBytes, aheadWindowBytes, headProtectBytes = oldBehind, oldAhead, oldHead
	})

	s := newMemStore(1 << 20)
	s.pieceLength = 256 << 10
	s.numPieces = 128
	s.setFileExtent(0, 32<<20)
	s.setAnchorsFunc(func() []int64 { return []int64{0} })
	for i := 0; i < 8; i++ {
		s.pieces[i] = &memPiece{
			data:      make([]byte, 256<<10),
			complete:  true,
			lastWrite: time.Now().Add(-time.Minute),
		}
		s.allocated += 256 << 10
	}
	// Freshly verified seek piece, anchor not yet registered.
	s.pieces[96] = &memPiece{
		data:      make([]byte, 256<<10),
		complete:  true,
		lastWrite: time.Now(),
	}
	s.allocated += 256 << 10
	s.evictToCap(false)
	if s.pieces[96].data == nil {
		t.Fatal("just-completed piece evicted inside completion grace")
	}
}

// Range-header registration offsets.
func TestRangeStartOffset(t *testing.T) {
	cases := map[string]int64{
		"":                0,
		"bytes=0-":        0,
		"bytes=25165824-": 25165824,
		"bytes=100-199":   100,
		"bytes=-500":      0, // suffix (tail probe)
		"bytes=abc-":      0,
		"items=0-5":       0,
	}
	for header, want := range cases {
		if got := rangeStartOffset(header); got != want {
			t.Errorf("rangeStartOffset(%q) = %d, want %d", header, got, want)
		}
	}
}
