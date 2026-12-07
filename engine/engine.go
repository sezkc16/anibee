// Package engine is AniBee's torrent engine: an anacrolix/torrent client
// (the same class of engine Seanime uses) controlled over loopback HTTP.
//
// It is built for gomobile bind: the only exported symbols are Start, Stop
// and Version, using only basic types (string, int64, error). Everything
// else is unexported and reached through the HTTP API on 127.0.0.1.
//
// Build tags for the iOS xcframework: -tags "nosqlite nowebtorrent purego_utp"
//   - nosqlite: anacrolix's sqlite piece-completion (modernc.org/sqlite via
//     go-llsqlite) is only compiled with cgo; gomobile iOS builds have cgo
//     on, so without this tag that huge pure-Go-but-platform-generated
//     sqlite would be linked in. We use bolt piece completion instead
//     (go.etcd.io/bbolt, plain pure Go).
//   - nowebtorrent: drops pion/WebRTC peers and ws trackers, which AniBee
//     does not use; TCP/uTP peers, DHT, PEX and HTTP/UDP trackers remain.
package engine

import (
	"bytes"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	g "github.com/anacrolix/generics"
	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
	"golang.org/x/time/rate"
)

const version = "anibee-engine/1.4.2 (anacrolix/torrent v1.64.0)"

// Version returns the engine version string.
func Version() string { return version }

// metadataTimeout bounds how long POST /torrents (and resume) wait for
// torrent metadata before responding with an error. The torrent stays
// registered either way, so Dart can keep polling status and re-POST.
const metadataTimeout = 90 * time.Second

// headPriorityBytes is the minimum amount of the selected file's head
// that gets raised piece priority on add, so playback can start before
// the reader's own readahead priorities take over. headPieceCount
// widens it for large-piece torrents (see there).
var headPriorityBytes int64 = 32 << 20 // var for tests

// streamReadahead is the reader readahead for /stream. 64 MiB
// (2.4.2, was 16): a wider playhead window keeps more pieces in
// flight from the connected seeders instead of collapsing
// throughput onto the few pieces immediately ahead of the
// player. 128 MiB (2.4.10, user: speed "800.900kb sirf"): with
// a 64 MiB window the fetch frontier filled quickly and then
// only refilled at playback bitrate, so average speed sat at
// ~800-900 KB/s even on a healthy swarm; a wider window keeps
// the swarm pulling at full rate far ahead of the playhead
// (still inside the 160 MiB ahead-protection + 256 MiB RAM cap).
// Var so seek tests can shrink it to phone proportions.
var streamReadahead int64 = 128 << 20

// Torrent modes (2.4.6). The mode decides the selected file's base
// piece priority AND (2.4.9) its storage:
//
//   - modeStream: playback. Base priority None — only the head
//     pieces (Now), the last pieces (High, for moov/cues) and the
//     /stream reader's sequential window (Now at the playhead,
//     Readahead ahead of it, following seeks) are requested. A
//     slow swarm's whole bandwidth goes to the frontier the
//     player is about to consume instead of spreading over the
//     entire file (whole-file Normal was part of the frontier
//     lag/corrupt/jump reports: at 4% downloaded the pieces were
//     scattered everywhere except contiguously ahead of the
//     playhead). Storage is RAM only (memstore.go): a capped
//     rolling window, pieces behind the playhead evicted,
//     nothing written to device storage.
//   - modePrefetch: next-episode head fetch. RAM only too, and
//     requesting is bounded to the head window
//     (prefetchWindowBytes) + tail — a whole episode is never
//     held in memory. Promotion to stream keeps the same RAM
//     store (instant play, no re-download).
//   - modeDownload: explicit Download. Whole file Normal, file
//     storage on disk, persists/resumes as before. Upgrading a
//     live stream/prefetch spills its RAM window to disk first.
//
// Switching modes on a live torrent (prefetch promotion to
// playback, stream upgraded to Download) is POST
// /torrents/{hash}/mode. Empty mode in an add/resume body keeps
// the entry's current mode, defaulting to download (the pre-2.4.6
// behaviour) for callers that do not send one.
const (
	modeStream   = "stream"
	modeDownload = "download"
	modePrefetch = "prefetch"
)

func validMode(mode string) bool {
	switch mode {
	case modeStream, modeDownload, modePrefetch:
		return true
	}
	return false
}

var global struct {
	sync.Mutex
	srv *server
}

type server struct {
	client  *torrent.Client
	httpSrv *http.Server
	port    int64
	dataDir string

	mu      sync.Mutex
	entries map[string]*entry // key: lowercase hex infohash
}

// Start creates the torrent client and the loopback HTTP server and returns
// the HTTP port. dataDir holds engine state (cached metainfo); torrent data
// itself goes to each torrent's downloadDir. Calling Start again while
// running returns the existing port.
func Start(dataDir string) (int64, error) {
	global.Lock()
	defer global.Unlock()
	if global.srv != nil {
		return global.srv.port, nil
	}
	if strings.TrimSpace(dataDir) == "" {
		return 0, fmt.Errorf("dataDir is required")
	}
	abs, err := filepath.Abs(dataDir)
	if err != nil {
		return 0, err
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return 0, err
	}
	if err := os.MkdirAll(filepath.Join(abs, "metainfo"), 0o755); err != nil {
		return 0, err
	}

	cfg := newClientConfig(abs)

	// 2.4.9: stream/prefetch pieces live in RAM (memstore.go).
	// A soft heap limit makes the GC return freed window memory
	// to iOS promptly instead of holding the high-water mark
	// until jetsam decides for us. Live buffers are capped well
	// below this (256+192 MiB); the limit only governs garbage.
	debug.SetMemoryLimit(768 << 20)

	client, err := torrent.NewClient(cfg)
	if err != nil {
		return 0, err
	}

	s := &server{
		client:  client,
		dataDir: abs,
		entries: make(map[string]*entry),
	}
	mux := http.NewServeMux()
	s.routes(mux)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		client.Close()
		return 0, err
	}
	s.port = int64(ln.Addr().(*net.TCPAddr).Port)
	s.httpSrv = &http.Server{Handler: mux}
	go s.httpSrv.Serve(ln)
	global.srv = s
	return s.port, nil
}

// newClientConfig builds the anacrolix client config. Split out of
// Start so the tuning is unit-testable (config_test.go).
//
// Speed history:
//   - 0.2.41 ("22 peers hein lekin 2,8kb hein"): that swarm was
//     mostly leechers (~1 seeder), so connection limits were raised
//     to find the few seeders faster.
//   - 2.4.2 ("39 seeders hein" but 33 KB/s with 32 seeders connected,
//     Princess Mononoke 1080p BluRay): peer count was NOT the
//     bottleneck — 32 actual seeders were connected and throughput
//     still collapsed. The same phone/network streams at 12 MiB/s
//     in Seanime and AniBee itself once hit 11.9 MB/s, so the
//     network is not it either. This aligns the remaining knobs
//     with Seanime's iOS client (internal/torrentstream/client.go)
//     and removes request-pipeline stalls:
//   - DisableIPv6: Seanime forces this on iOS/Android. With IPv6
//     on, DHT/trackers hand us IPv6 peer addresses; on networks
//     with broken/black-holed IPv6 those dials hang in half-open
//     slots and "connected" IPv6 peers can trickle, while the
//     fast IPv4 seeders never get slots.
//   - DialRateLimiter 20/s (Seanime acceleratedStartup; anacrolix
//     default is 10/s): reach the good seeders sooner.
//   - StealRequestGrace 1s (anacrolix default 0): with zero grace
//     a request can migrate between peers several times inside
//     one round-trip; each migration is a Cancel that usually
//     arrives too late, so the chunk lands anyway and is thrown
//     away as wasted while the stealer re-requests it. Across 32
//     seeders on a high-latency path that thrash burns the very
//     throughput it is trying to win. 1s gives each holder one
//     uninterrupted attempt; a genuinely slow peer still loses
//     its requests after the grace.
//   - MaxUnverifiedBytes 64→128 MiB and PieceHashersPerTorrent
//     2→4: large-piece BluRay torrents must not pause requesting
//     while a backlog of downloaded pieces waits to be hashed.
//   - No download/upload rate limiters (defaults stay unlimited):
//     upload while downloading is tit-for-tat fuel; capping it
//     gets us choked. Seed stays false (no seeding obligation
//     after completion — Dart drops/purges streamed torrents).
func newClientConfig(dataDir string) *torrent.ClientConfig {
	cfg := torrent.NewDefaultClientConfig()
	cfg.DataDir = dataDir
	cfg.ListenPort = 0 // random free port for peer connections
	// BEP14 LSD stays OFF: cfg.LocalServiceDiscovery is nil, which disables
	// it. LSD uses multicast, which on iOS needs the restricted
	// com.apple.developer.networking.multicast entitlement that this
	// sideloaded app does not have; multicast socket failures crashed the
	// previous engine on the phone. DHT + trackers + PEX carry discovery.
	cfg.LocalServiceDiscovery = nil
	// UPnP port forwarding also discovers via SSDP multicast: same iOS
	// entitlement problem, and a phone behind NAT gains little from it.
	cfg.NoDefaultPortForwarding = true
	cfg.DisablePEX = false
	cfg.NoDHT = false
	cfg.DisableWebtorrent = true
	// Seanime forces DisableIPv6 on iOS/Android; see the 2.4.2 note
	// above. IPv4 DHT/trackers/PEX carry discovery on the phone.
	cfg.DisableIPv6 = true
	// 2.4.10 (user: list pe "200 seeder dikhrha", download pe
	// sirf "10-13 seeder" + ekdam slow): tracker swarm count is
	// not connected count — most listed peers are unreachable
	// (NAT/firewall) or never answer, so the client must churn
	// through far more candidates, faster, to land on the good
	// seeders. Limits raised (still phone-safe: two torrents max
	// in practice — stream + prefetch — and prefetch now yields
	// while the stream frontier is fetching):
	//   - EstablishedConnsPerTorrent 80→120: a 200-seeder swarm
	//     should hold far more than 10-13 seeder connections.
	//   - Half-open 40/160→80/240 + dial rate 20→40/s: reach
	//     candidates before the head-gate timeouts, not after.
	//   - Peers high/low water 500/50→1000/100: keep a deeper
	//     candidate pool from trackers/DHT/PEX to dial from.
	cfg.EstablishedConnsPerTorrent = 120
	cfg.HalfOpenConnsPerTorrent = 80
	cfg.TotalHalfOpenConns = 240
	cfg.TorrentPeersHighWater = 1000
	cfg.TorrentPeersLowWater = 100
	cfg.DialRateLimiter = rate.NewLimiter(40, 40)
	cfg.StealRequestGrace = time.Second
	cfg.MaxUnverifiedBytes = 128 << 20
	cfg.PieceHashersPerTorrent = 4
	// Upload while downloading (tit-for-tat, default), but no obligation to
	// keep seeding after completion: cfg.Seed stays false.
	cfg.Seed = false
	cfg.NoUpload = false
	// 2.4.9: RAM-window streaming evicts pieces behind the
	// playhead, so "complete" is transient — dropping mutually
	// complete seeders (anacrolix default) would strand a
	// seek-back with nobody to re-download from.
	cfg.DropMutuallyCompletePeers = false
	cfg.DownloadRateLimiter = nil // unlimited
	cfg.HTTPUserAgent = "anibee-engine/1.4.2"
	// Respect HTTP_PROXY/HTTPS_PROXY env for tracker announces and web
	// seeds. Absent on iOS (direct connections there); present in dev/CI
	// environments that only allow proxied egress.
	cfg.HTTPProxy = http.ProxyFromEnvironment
	cfg.Slogger = slog.New(slog.DiscardHandler)
	return cfg
}

// Stop shuts down the HTTP server and the torrent client. Downloaded files
// and piece-completion state stay on disk, so a later Start + re-add of the
// same torrent/downloadDir resumes. Safe to call when not running.
func Stop() {
	global.Lock()
	s := global.srv
	global.srv = nil
	global.Unlock()
	if s == nil {
		return
	}
	s.httpSrv.Close()
	s.mu.Lock()
	entries := make([]*entry, 0, len(s.entries))
	for _, e := range s.entries {
		entries = append(entries, e)
	}
	s.entries = make(map[string]*entry)
	s.mu.Unlock()
	for _, e := range entries {
		e.deactivate()
	}
	s.client.Close()
}

// entry is one registered torrent. It stays registered while paused (with
// t == nil) so status keeps working and resume needs no body.
type entry struct {
	hash string // lowercase hex infohash

	mu            sync.Mutex
	t             *torrent.Torrent // nil while paused
	store         storage.ClientImplCloser
	mem           *memStore     // non-nil when stream/prefetch RAM storage
	selected      *torrent.File // valid while t != nil and hasMetadata
	paused        bool
	hasMetadata   bool
	name          string
	fileName      string // path relative to downloadDir, '/' separators
	fileSize      int64
	fileBegin     int64 // selected file torrent-offset extent
	fileEnd       int64
	files         []fileJSON
	magnet        string
	torrentPath   string
	torrentBytes  []byte
	downloadDir   string
	extraTrackers []string
	episode       int           // requested episode (0 = movie/unknown)
	season        int           // requested season (0 = unknown)
	mode          string        // modeStream / modeDownload / modePrefetch
	pieceLength   int64         // set when metadata lands (mode switches)
	metaReady     chan struct{} // closed when metadata processed (per activation)
	done          chan struct{} // closed on deactivate, stops watchMetadata

	// Pieces ever verified complete (2.4.9): with RAM eviction
	// BytesCompleted() falls as the window moves, so Dart's
	// percent + premature-EOF guard read this monotonic set
	// instead. Survives pause/resume of the same entry.
	everPieces map[int]bool

	// Active /stream readers (file-relative offsets) — the
	// eviction anchor is the smallest recent reader offset, so
	// a seek-back connection protects its own window.
	readers      map[int64]*streamReaderState
	nextReaderID int64
	// Last reported reader offset (file-relative): the anchor
	// stays at the playhead after a connection closes, so
	// behind pieces keep evicting instead of the window
	// snapping back to the file head.
	lastAnchor int64
	// Highest piece index whose explicit priority has been
	// cleared behind the playhead (memory modes).
	clearedThrough int
	// 2.4.10: prefetch currently yielding bandwidth to a
	// fetching stream (window priorities dropped to None).
	prefetchYielding bool

	// download-speed sampling (from Stats().BytesReadData deltas)
	lastReadBytes int64
	lastSample    time.Time
	speedBps      float64

	// last status snapshot, served while paused
	snap statusJSON
}

type fileJSON struct {
	Path   string `json:"path"`
	Length int64  `json:"length"`
}

// streamReaderState tracks one live /stream connection's
// file-relative read offset for the eviction anchor.
type streamReaderState struct {
	offset     int64
	lastActive time.Time
}

type addRequest struct {
	Magnet string `json:"magnet"`
	// TorrentBytes is the .torrent file content, base64 in JSON
	// (2.4.9): Dart sends it inline so a stream/prefetch session
	// writes no source.torrent file to storage. May accompany a
	// magnet (its trackers/peer addrs still merge in).
	TorrentBytes  []byte   `json:"torrentBytes"`
	TorrentPath   string   `json:"torrentPath"`
	DownloadDir   string   `json:"downloadDir"`
	ExtraTrackers []string `json:"extraTrackers"`
	// Episode/Season identify which file inside a batch pack to
	// stream (2.4.4). 0 = movie or unknown: largest video wins.
	Episode int `json:"episode"`
	Season  int `json:"season"`
	// Mode is stream/download/prefetch (2.4.6, see the mode
	// constants). Empty keeps the entry's current mode.
	Mode string `json:"mode"`
}

type addResponse struct {
	InfoHash string     `json:"infoHash"`
	Name     string     `json:"name"`
	FileName string     `json:"fileName"`
	FileSize int64      `json:"fileSize"`
	Files    []fileJSON `json:"files"`
}

type statusJSON struct {
	Fraction        float64 `json:"fraction"`
	DownloadedBytes int64   `json:"downloadedBytes"`
	TotalBytes      int64   `json:"totalBytes"`
	SpeedBps        int64   `json:"speedBps"`
	PeersConnected  int     `json:"peersConnected"`
	PeersFound      int     `json:"peersFound"`
	// 0.2.41: connected seeders vs leechers, split out. The old
	// status only reported "22 peers connected", which hid the
	// real picture — 22 connected peers at 2.8 KB/s are almost
	// all leechers (or choking us). anacrolix already counts
	// connected seeders (TorrentStats.ConnectedSeeders: peers
	// whose bitfield has every piece); the UI shows
	// "N seeders · M leechers connected" from these two fields.
	// LeechersConnected = PeersConnected - SeedersConnected.
	SeedersConnected  int    `json:"seedersConnected"`
	LeechersConnected int    `json:"leechersConnected"`
	Complete          bool   `json:"complete"`
	Paused            bool   `json:"paused"`
	HeadBytes         int64  `json:"headBytes"`
	HasMetadata       bool   `json:"hasMetadata"`
	Mode              string `json:"mode"`
	// 2.4.9 memory streaming: where pieces live ("memory" for
	// stream/prefetch, "disk" for explicit Downloads and
	// spilled upgrades), RAM currently held, monotonic
	// ever-verified bytes of the selected file (downloadedBytes
	// falls as the RAM window evicts behind the playhead), and
	// whether the prefetch head window is fully fetched.
	Storage             string `json:"storage"`
	MemoryBytes         int64  `json:"memoryBytes"`
	EverDownloadedBytes int64  `json:"everDownloadedBytes"`
	WindowReady         bool   `json:"windowReady"`
}

// buildSpec turns an add request into a TorrentSpec + infohash. For magnets
// it first checks the metainfo cache (dataDir/metainfo/<hash>.torrent,
// written whenever metadata arrives), so re-adding after an engine restart
// or a pause does not need a fresh BEP9 metadata fetch from peers.
func (s *server) buildSpec(req addRequest) (*torrent.TorrentSpec, string, error) {
	var spec *torrent.TorrentSpec
	var magnetTrackers []string

	switch {
	case len(req.TorrentBytes) > 0 && req.TorrentPath != "":
		return nil, "", fmt.Errorf("give torrentBytes or torrentPath, not both")
	case len(req.TorrentBytes) > 0:
		mi, err := metainfo.Load(bytes.NewReader(req.TorrentBytes))
		if err != nil {
			return nil, "", fmt.Errorf("loading torrent bytes: %w", err)
		}
		var err2 error
		spec, err2 = torrent.TorrentSpecFromMetaInfoErr(mi)
		if err2 != nil {
			return nil, "", fmt.Errorf("parsing torrent bytes: %w", err2)
		}
		if req.Magnet != "" {
			// Magnet alongside bytes (resume fills bytes in):
			// keep its trackers / peer addresses / webseeds —
			// they are not in the metainfo and may be the only
			// way back to peers.
			if m, err := metainfo.ParseMagnetUri(req.Magnet); err == nil {
				magnetTrackers = m.Trackers
			}
			if magnetSpec, err := torrent.TorrentSpecFromMagnetUri(req.Magnet); err == nil &&
				magnetSpec.InfoHash == spec.InfoHash {
				spec.PeerAddrs = append(spec.PeerAddrs, magnetSpec.PeerAddrs...)
				spec.Webseeds = append(spec.Webseeds, magnetSpec.Webseeds...)
				spec.Sources = append(spec.Sources, magnetSpec.Sources...)
			}
		}
	case req.TorrentPath != "" && req.Magnet != "":
		return nil, "", fmt.Errorf("give magnet or torrentPath, not both")
	case req.TorrentPath != "":
		mi, err := metainfo.LoadFromFile(req.TorrentPath)
		if err != nil {
			return nil, "", fmt.Errorf("loading torrent file: %w", err)
		}
		var err2 error
		spec, err2 = torrent.TorrentSpecFromMetaInfoErr(mi)
		if err2 != nil {
			return nil, "", fmt.Errorf("parsing torrent file: %w", err2)
		}
	case req.Magnet != "":
		m, err := metainfo.ParseMagnetUri(req.Magnet)
		if err != nil {
			return nil, "", fmt.Errorf("parsing magnet: %w", err)
		}
		magnetTrackers = m.Trackers
		magnetSpec, err := torrent.TorrentSpecFromMagnetUri(req.Magnet)
		if err != nil {
			return nil, "", fmt.Errorf("parsing magnet: %w", err)
		}
		spec = magnetSpec
		cachePath := filepath.Join(s.dataDir, "metainfo", m.InfoHash.HexString()+".torrent")
		if mi, err := metainfo.LoadFromFile(cachePath); err == nil {
			if cached, err := torrent.TorrentSpecFromMetaInfoErr(mi); err == nil &&
				cached.InfoHash == m.InfoHash {
				// Cached metainfo gives instant metadata, but keep the
				// magnet's peer addresses / webseeds / sources: they are
				// not in the metainfo and may be the only way back to
				// peers (e.g. x.pe) after a pause or restart.
				cached.PeerAddrs = append(cached.PeerAddrs, magnetSpec.PeerAddrs...)
				cached.Webseeds = append(cached.Webseeds, magnetSpec.Webseeds...)
				cached.Sources = append(cached.Sources, magnetSpec.Sources...)
				spec = cached
			}
		}
	default:
		return nil, "", fmt.Errorf("magnet, torrentBytes or torrentPath is required")
	}

	if spec.InfoHash.IsZero() {
		return nil, "", fmt.Errorf("torrent has no v1 infohash (v2-only torrents are not supported)")
	}
	// Merge trackers: metainfo/magnet tiers first, then magnet trackers not
	// already present, then caller-supplied extra trackers. Each extra
	// tracker gets its own tier so all of them get announced to.
	seen := make(map[string]bool)
	for _, tier := range spec.Trackers {
		for _, tr := range tier {
			seen[tr] = true
		}
	}
	for _, tr := range append(magnetTrackers, req.ExtraTrackers...) {
		tr = strings.TrimSpace(tr)
		if tr == "" || seen[tr] {
			continue
		}
		seen[tr] = true
		spec.Trackers = append(spec.Trackers, []string{tr})
	}
	return spec, spec.InfoHash.HexString(), nil
}

// newStorage builds per-torrent file storage rooted at downloadDir.
//
// Layout contract: the selected file ends up at downloadDir/<fileName>,
// where fileName is File.DisplayPath() — the torrent name for single-file
// torrents, the relative path for multi-file ones. anacrolix's default
// would nest multi-file torrents under downloadDir/<torrent name>/, so a
// custom FilePathMaker drops that prefix.
//
// Part files are disabled: with them on (the anacrolix default in this
// version) incomplete files live at "<name>.part" and only get their real
// name at 100%, which breaks the path Dart is told. Instead data is
// written directly at the final path (sparse until pieces land) and piece
// completion persists in a bolt DB under downloadDir/.anibee, which is
// what makes resume-after-restart skip completed pieces. downloadDir must
// be unique per torrent (the bolt DB is exclusively locked while active).
//
// Mmap file IO is disabled: a mapped file that is truncated/replaced
// underneath faults the whole process with SIGBUS instead of erroring,
// which on a phone is an unrecoverable crash. Classic read/write is fine.
func newStorage(downloadDir string) (storage.ClientImplCloser, error) {
	if err := os.MkdirAll(downloadDir, 0o755); err != nil {
		return nil, err
	}
	completion, err := storage.NewBoltPieceCompletion(filepath.Join(downloadDir, ".anibee"))
	if err != nil {
		return nil, fmt.Errorf("opening piece completion store: %w", err)
	}
	return storage.NewFileOpts(storage.NewFileClientOpts{
		ClientBaseDir:   downloadDir,
		PieceCompletion: completion,
		UsePartFiles:    g.Some(false),
		DisableMmap:     true,
		FilePathMaker: func(opts storage.FilePathMakerOpts) string {
			if opts.Info.IsDir() {
				return filepath.Join(opts.File.BestPath()...)
			}
			return opts.Info.BestName()
		},
	}), nil
}

// activate adds the entry's torrent to the client (or re-adds after pause)
// and starts the metadata watcher. Caller must not hold e.mu.
//
// Storage follows the mode (2.4.9): stream/prefetch get RAM-only
// memStore (downloadDir is not even created — nothing lands on
// device storage); download gets file storage at downloadDir.
// Pausing a stream therefore frees its window; resuming
// re-fetches the head (buffering, never corruption). Explicit
// Downloads pause/resume on disk exactly as before.
func (s *server) activate(e *entry, req addRequest) error {
	spec, hash, err := s.buildSpec(req)
	if err != nil {
		return err
	}
	if hash != e.hash {
		return fmt.Errorf("request is for torrent %s, not %s", hash, e.hash)
	}
	e.mu.Lock()
	mode := req.Mode
	if mode == "" {
		mode = e.mode
	}
	if mode == "" {
		mode = modeDownload
	}
	e.mu.Unlock()

	var store storage.ClientImplCloser
	var mem *memStore
	if mode == modeDownload {
		store, err = newStorage(req.DownloadDir)
		if err != nil {
			return err
		}
	} else {
		mem = newMemStore(memCapForMode(mode))
		mem.onComplete = func(piece int) {
			e.mu.Lock()
			if e.everPieces == nil {
				e.everPieces = make(map[int]bool)
			}
			e.everPieces[piece] = true
			e.mu.Unlock()
		}
		mem.setAnchorsFunc(e.anchorTorrentOffsets)
		store = mem
	}
	spec.Storage = store
	t, _, err := s.client.AddTorrentSpec(spec)
	if err != nil {
		store.Close()
		return err
	}
	e.mu.Lock()
	e.t = t
	e.store = store
	e.mem = mem
	e.paused = false
	e.magnet = req.Magnet
	e.torrentPath = req.TorrentPath
	if len(req.TorrentBytes) > 0 {
		e.torrentBytes = req.TorrentBytes
	}
	e.downloadDir = req.DownloadDir
	e.extraTrackers = req.ExtraTrackers
	e.episode = req.Episode
	e.season = req.Season
	e.mode = mode
	e.clearedThrough = -1
	e.metaReady = make(chan struct{})
	e.done = make(chan struct{})
	e.lastReadBytes = 0
	e.lastSample = time.Time{}
	e.speedBps = 0
	metaReady, done := e.metaReady, e.done
	e.mu.Unlock()
	go s.watchMetadata(e, t, metaReady, done)
	if mem != nil {
		go e.maintainMemory(t, mem, done)
	}
	return nil
}

// anchorTorrentOffsets is every live /stream reader's offset
// in torrent offsets — the eviction anchors (2.4.11). Each
// reader protects its own window: on a seek mpv opens a new
// range connection at the target while the old connection is
// still open, and anchoring eviction to only the smallest
// offset left the seek target unprotected (eviction dropped
// the pieces the seek was waiting for → zeros/corruption →
// jump to ending or "Couldn't load episode"). No activity
// expiry: a reader blocked waiting for seek pieces on a slow
// swarm is exactly the one whose window must stay protected;
// the handler removes the reader when its connection closes.
// Nobody reading (prefetch / between connections) anchors at
// the last reported offset (file head for prefetch).
func (e *entry) anchorTorrentOffsets() []int64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.readers) == 0 {
		return []int64{e.fileBegin + e.lastAnchor}
	}
	out := make([]int64, 0, len(e.readers))
	for _, r := range e.readers {
		out = append(out, e.fileBegin+r.offset)
	}
	return out
}

// anchorTorrentOffset is the smallest recent /stream reader
// offset, for clearing explicit piece priorities behind the
// playhead (a seek-back connection keeps its priorities).
// Unlike eviction anchors this keeps the 30 s activity expiry:
// a lingering old connection must not pin head priorities
// forever.
func (e *entry) anchorTorrentOffset() int64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	anchor := e.fileBegin + e.lastAnchor
	now := time.Now()
	first := true
	for _, r := range e.readers {
		if now.Sub(r.lastActive) > 30*time.Second {
			continue
		}
		off := e.fileBegin + r.offset
		if first || off < anchor {
			anchor = off
			first = false
		}
	}
	return anchor
}

// maintainMemory runs per memory-backed activation: evict over
// cap, tell the client about evicted pieces (UpdateCompletion —
// without it the client would keep advertising/serving pieces
// whose RAM is gone and never re-request them on seek-back),
// and clear explicit piece priorities behind the playhead so
// evicted head/window pieces are not immediately re-downloaded
// (reader Now/Readahead priorities still cover seek-backs).
func (e *entry) maintainMemory(t *torrent.Torrent, mem *memStore, done chan struct{}) {
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
		}
		if mem.overCap() {
			mem.evictToCap(false)
		}
		for _, index := range mem.drainEvicted() {
			t.Piece(index).UpdateCompletion()
		}
		e.clearPrioritiesBehind(t)
		e.updatePrefetchYield(t)
	}
}

// streamFetching reports whether this entry is a stream whose
// frontier is still pulling hard: active, not complete, and
// its RAM window not yet full. Once the window fills, fetching
// drops to playback bitrate and spare bandwidth exists.
func (e *entry) streamFetching() bool {
	e.mu.Lock()
	mode, t, paused, mem := e.mode, e.t, e.paused, e.mem
	fileSize, pieceLength := e.fileSize, e.pieceLength
	ever := int64(len(e.everPieces)) * pieceLength
	e.mu.Unlock()
	if mode != modeStream || t == nil || paused {
		return false
	}
	if fileSize > 0 && ever >= fileSize*99/100 {
		return false // effectively complete
	}
	if mem == nil || mem.isSpilled() {
		return true // disk-backed stream: no window to fill
	}
	return mem.memoryBytes() < mem.capBytes*9/10
}

// shouldYieldPrefetch is the pure predicate: a prefetch yields
// while any OTHER entry's stream frontier is fetching.
func shouldYieldPrefetch(selfMode string, othersFetching bool) bool {
	return selfMode == modePrefetch && othersFetching
}

// updatePrefetchYield (2.4.10): next-episode prefetch must not
// compete with current playback for bandwidth (user: speed
// 800-900 KB/s + slow on a 200-seeder swarm — prefetch was
// pulling its 160 MiB head window at the same time). While a
// stream frontier is fetching, the prefetch window's piece
// priorities drop to None (connections/metadata stay); when
// the stream window fills, completes, pauses or goes away,
// the window priorities come back and prefetch uses the spare
// bandwidth. Promotion to stream re-applies priorities anyway.
func (e *entry) updatePrefetchYield(t *torrent.Torrent) {
	e.mu.Lock()
	mode, selected, pieceLength, yielding := e.mode, e.selected, e.pieceLength, e.prefetchYielding
	e.mu.Unlock()
	if mode != modePrefetch || selected == nil || pieceLength <= 0 {
		return
	}
	othersFetching := false
	global.Lock()
	srv := global.srv
	global.Unlock()
	if srv != nil {
		srv.mu.Lock()
		entries := make([]*entry, 0, len(srv.entries))
		for _, other := range srv.entries {
			if other != e {
				entries = append(entries, other)
			}
		}
		srv.mu.Unlock()
		for _, other := range entries {
			if other.streamFetching() {
				othersFetching = true
				break
			}
		}
	}
	yield := shouldYieldPrefetch(mode, othersFetching)
	if yield == yielding {
		return
	}
	if yield {
		for p := range selected.Pieces() {
			p.SetPriority(torrent.PiecePriorityNone)
		}
	} else {
		prioritizePrefetchWindow(selected, pieceLength)
		prioritizeHead(selected, pieceLength)
	}
	e.mu.Lock()
	e.prefetchYielding = yield
	e.mu.Unlock()
}

// clearPrioritiesBehind drops explicit piece priorities for
// selected-file pieces fully behind anchor-keepBehind. Only
// newly-behind pieces are touched (clearedThrough watermark);
// a seek back does not restore explicit priorities — the
// reader window drives re-download there.
func (e *entry) clearPrioritiesBehind(t *torrent.Torrent) {
	e.mu.Lock()
	selected, pieceLength, cleared := e.selected, e.pieceLength, e.clearedThrough
	e.mu.Unlock()
	if selected == nil || pieceLength <= 0 {
		return
	}
	anchor := e.anchorTorrentOffset()
	limit := anchor - keepBehindBytes
	begin, end := selected.BeginPieceIndex(), selected.EndPieceIndex()
	if cleared < begin-1 {
		cleared = begin - 1
	}
	for i := cleared + 1; i < end; i++ {
		pieceEnd := int64(i+1) * pieceLength
		if pieceEnd > limit {
			break
		}
		// Keep the tail pieces' High priority (cues) forever.
		if i < end-2 {
			t.Piece(i).SetPriority(torrent.PiecePriorityNone)
		}
		cleared = i
	}
	e.mu.Lock()
	if cleared > e.clearedThrough {
		e.clearedThrough = cleared
	}
	e.mu.Unlock()
}

// watchMetadata waits for metadata, then selects the file to download,
// sets priorities and caches the metainfo. It runs in its own goroutine so
// metadata is processed even if the POST that added the torrent timed out
// or its caller disconnected.
func (s *server) watchMetadata(e *entry, t *torrent.Torrent, metaReady, done chan struct{}) {
	select {
	case <-t.GotInfo():
	case <-done:
		return
	}
	info := t.Info()
	files := t.Files()
	selected := selectFile(files, e.season, e.episode)

	e.mu.Lock()
	mode := e.mode
	mem := e.mem
	e.pieceLength = info.PieceLength
	e.fileBegin = selected.Offset()
	e.fileEnd = selected.Offset() + selected.Length()
	fileBegin, fileEnd := e.fileBegin, e.fileEnd
	e.mu.Unlock()
	if mem != nil {
		mem.setFileExtent(fileBegin, fileEnd)
	}
	applyPriorities(files, selected, mode, info.PieceLength, mem != nil && !mem.isSpilled())

	fileList := make([]fileJSON, 0, len(files))
	for _, f := range files {
		fileList = append(fileList, fileJSON{Path: f.DisplayPath(), Length: f.Length()})
	}

	e.mu.Lock()
	if e.t == t { // still the live activation
		e.selected = selected
		e.hasMetadata = true
		e.name = t.Name()
		e.fileName = selected.DisplayPath()
		e.fileSize = selected.Length()
		e.files = fileList
	}
	e.mu.Unlock()

	s.cacheMetainfo(e.hash, t)
	close(metaReady)
}

// headPieceCount is how many of the selected file's first pieces get
// PiecePriorityNow: at least headPriorityBytes worth, but also at
// least 16 pieces (capped at 64 MiB worth). A fixed 16 MiB window on
// a 4 MiB-piece BluRay torrent is only 4 pieces — every connected
// seeder's requests concentrate on those few pieces and throughput
// collapses to whatever they deliver, however many seeders are
// connected (2.4.2: 32 seeders, 33 KB/s). A minimum piece count
// keeps enough distinct pieces in flight to use the swarm.
func headPieceCount(pieceLength int64, totalPieces int) int {
	if pieceLength <= 0 || totalPieces <= 0 {
		return 0
	}
	byBytes := int((headPriorityBytes + pieceLength - 1) / pieceLength)
	n := byBytes
	if n < 16 {
		n = 16
	}
	if maxByCap := int((64 << 20) / pieceLength); maxByCap >= 1 && n > maxByCap {
		n = maxByCap
	}
	if n > totalPieces {
		n = totalPieces
	}
	if n < 1 {
		n = 1
	}
	return n
}

// prioritizeHead raises priority on the selected file's head pieces
// (PiecePriorityNow, see headPieceCount) and its last couple of pieces
// (PiecePriorityHigh, for mp4 moov-at-end / mkv cues), so playback can
// start and seek metadata is present early. These explicit piece
// priorities sit above the file's base priority in every mode; the
// /stream reader's sequential window handles the playhead from
// there.
func prioritizeHead(f *torrent.File, pieceLength int64) {
	if pieceLength <= 0 {
		return
	}
	total := f.EndPieceIndex() - f.BeginPieceIndex()
	headPieces := headPieceCount(pieceLength, total)
	i := 0
	for p := range f.Pieces() {
		switch {
		case i < headPieces:
			p.SetPriority(torrent.PiecePriorityNow)
		case i >= total-2:
			p.SetPriority(torrent.PiecePriorityHigh)
		}
		i++
	}
}

// applyPriorities sets file priorities for [mode] (2.4.6/2.4.9,
// see the mode constants): only the selected file ever
// downloads. Stream: base None, requests concentrate in the
// head/tail explicit pieces + the reader's sequential window.
// Prefetch in memory: base None + explicit Normal on the head
// window (prefetchWindowBytes) so requesting is bounded to
// what RAM will hold — never the whole file. Download (and
// disk-backed prefetch of an explicit partial): whole file
// Normal. (Pieces shared with neighbouring files still arrive
// as part of the selected file's edge pieces.)
func applyPriorities(files []*torrent.File, selected *torrent.File, mode string, pieceLength int64, memory bool) {
	for _, f := range files {
		if f != selected {
			f.SetPriority(torrent.PiecePriorityNone)
		}
	}
	if selected == nil {
		return
	}
	switch {
	case mode == modeStream:
		selected.SetPriority(torrent.PiecePriorityNone)
	case mode == modePrefetch && memory:
		selected.SetPriority(torrent.PiecePriorityNone)
		prioritizePrefetchWindow(selected, pieceLength)
	default:
		selected.SetPriority(torrent.PiecePriorityNormal)
	}
	prioritizeHead(selected, pieceLength)
}

// prioritizePrefetchWindow raises explicit Normal priority on
// the selected file's pieces inside the prefetch head window.
// Explicit (not file-base) so promotion to stream + the
// behind-playhead clearing can retire them piece by piece.
func prioritizePrefetchWindow(f *torrent.File, pieceLength int64) {
	if pieceLength <= 0 {
		return
	}
	i := 0
	for p := range f.Pieces() {
		if int64(i)*pieceLength >= prefetchWindowBytes {
			break
		}
		p.SetPriority(torrent.PiecePriorityNormal)
		i++
	}
}

// setMode switches a live entry's mode and re-applies priorities
// when metadata (and thus the selected file) is already known.
// Before metadata it only records the mode; watchMetadata applies
// it when the file is selected.
//
// Storage transitions (2.4.9): stream/prefetch -> download
// spills the RAM window to disk at downloadDir first (the
// download then continues whole-file; a spill failure is
// returned, never silently kept in RAM). Prefetch -> stream
// keeps the RAM store and raises its cap. Download -> stream
// stays on disk (the user asked for those files; Dart deletes
// streamed-only dirs at session end as before).
func (e *entry) setMode(mode string) error {
	e.mu.Lock()
	e.mode = mode
	e.prefetchYielding = false
	t, selected, pieceLength, mem, downloadDir := e.t, e.selected, e.pieceLength, e.mem, e.downloadDir
	e.mu.Unlock()
	if mem != nil && !mem.isSpilled() {
		if mode == modeDownload {
			if err := mem.spill(downloadDir); err != nil {
				return err
			}
		} else {
			mem.setCapBytes(memCapForMode(mode))
		}
	}
	if t != nil && selected != nil {
		applyPriorities(t.Files(), selected, mode, pieceLength,
			mem != nil && !mem.isSpilled())
	}
	return nil
}

var videoExts = map[string]bool{
	".mkv": true, ".mp4": true, ".m4v": true, ".webm": true, ".avi": true,
}

// selectFile picks the file to stream. For an episode request
// (episode > 0) the video file whose name matches that episode
// wins — inside a batch pack the largest file is a random episode
// (2.4.4: SPY x FAMILY EP 1 auto-picked a 24 GiB pack and would
// have played whichever episode file was biggest). Ties and
// no-match fall back to the largest video file; no video file at
// all falls back to the largest file overall.
func selectFile(files []*torrent.File, season, episode int) *torrent.File {
	var best, bestVideo, bestEpisode *torrent.File
	bestScore := 0
	for _, f := range files {
		if best == nil || f.Length() > best.Length() {
			best = f
		}
		ext := strings.ToLower(filepath.Ext(f.DisplayPath()))
		if !videoExts[ext] {
			continue
		}
		if bestVideo == nil || f.Length() > bestVideo.Length() {
			bestVideo = f
		}
		if episode > 0 {
			score := episodeFileScore(f.DisplayPath(), season, episode)
			if score > bestScore ||
				(score == bestScore && score > 0 && bestEpisode != nil &&
					f.Length() > bestEpisode.Length()) {
				bestScore = score
				bestEpisode = f
			}
		}
	}
	if bestEpisode != nil {
		return bestEpisode
	}
	if bestVideo != nil {
		return bestVideo
	}
	return best
}

var (
	reFileSxxEyy = regexp.MustCompile(`(?i)s(\d+)e(\d+)`)
	reFileEp     = regexp.MustCompile(`(?i)(?:^|[\s\-_\[(])e(?:p|pisode)?[\s._-]?(\d{1,4})(?:v\d+)?(?:$|[\s\-_\]).])`)
	reFileDash   = regexp.MustCompile(`-\s*(\d{1,4})(?:v\d+)?(?:$|[\s\]_).])`)
)

// episodeFileScore rates how well a pack file name matches the
// requested episode: 3 = SxxEyy with matching season (or season
// unknown), 2 = EP/E/dash number form, 1 = SxxEyy with a
// different season (absolute-numbered packs), 0 = no match.
// Pure — unit-tested.
func episodeFileScore(path string, season, episode int) int {
	name := filepath.Base(path)
	if m := reFileSxxEyy.FindStringSubmatch(name); m != nil {
		s, _ := strconv.Atoi(m[1])
		e, _ := strconv.Atoi(m[2])
		if e != episode {
			return 0
		}
		if season <= 0 || s == season {
			return 3
		}
		return 1
	}
	if m := reFileEp.FindStringSubmatch(name); m != nil {
		if e, _ := strconv.Atoi(m[1]); e == episode {
			return 2
		}
		return 0
	}
	if m := reFileDash.FindStringSubmatch(name); m != nil {
		if e, _ := strconv.Atoi(m[1]); e == episode {
			return 2
		}
	}
	return 0
}

// cacheMetainfo persists the torrent's metainfo under dataDir so a later
// magnet re-add (resume / engine restart) skips the BEP9 metadata fetch.
func (s *server) cacheMetainfo(hash string, t *torrent.Torrent) {
	mi := t.Metainfo()
	dir := filepath.Join(s.dataDir, "metainfo")
	tmp := filepath.Join(dir, hash+".torrent.tmp")
	f, err := os.Create(tmp)
	if err != nil {
		return
	}
	if err := mi.Write(f); err != nil {
		f.Close()
		os.Remove(tmp)
		return
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return
	}
	os.Rename(tmp, filepath.Join(dir, hash+".torrent"))
}

// deactivate drops the torrent from the client and closes its storage
// (disk: flushes/closes the bolt piece-completion DB, releasing its
// file lock so a resume can reopen it, files stay; memory: frees
// the RAM window, nothing was ever written). This is the pause
// mechanism: anacrolix has no true pause, so pause = drop + re-add on
// resume, with disk completion state making a Download continue
// where it left off instead of re-downloading.
func (e *entry) deactivate() {
	e.mu.Lock()
	t, store, done := e.t, e.store, e.done
	e.t = nil
	e.store = nil
	e.mem = nil
	e.selected = nil
	e.readers = nil
	e.mu.Unlock()
	if done != nil {
		close(done)
	}
	if t != nil {
		t.Drop()
	}
	if store != nil {
		store.Close()
	}
}

func (e *entry) infoResponse() addResponse {
	e.mu.Lock()
	defer e.mu.Unlock()
	return addResponse{
		InfoHash: e.hash,
		Name:     e.name,
		FileName: e.fileName,
		FileSize: e.fileSize,
		Files:    e.files,
	}
}
