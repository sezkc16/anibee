import 'dart:async';
import 'dart:convert';
import 'dart:io';

import 'package:flutter/foundation.dart';
import 'package:flutter/painting.dart';
import 'package:flutter/services.dart';
import 'package:http/http.dart' as http;
import 'package:path_provider/path_provider.dart';

import '../models.dart';
import '../settings_store.dart';
import 'torrent_search.dart';

/// Honest failure from the torrent engine — the UI shows [message]
/// as-is, never a fake stream or a silent empty state.
class TorrentException implements Exception {
  const TorrentException(this.message);

  final String message;

  @override
  String toString() => 'TorrentException: $message';
}

/// One poll snapshot of a running torrent download.
class TorrentProgress {
  const TorrentProgress({
    required this.fraction,
    required this.downloadedBytes,
    required this.totalBytes,
    required this.speedBytesPerSec,
    required this.peers,
    this.peersFound = 0,
    this.seedersConnected = 0,
    this.trackerLines = const <String>[],
    required this.paused,
    required this.complete,
    this.everDownloadedBytes = 0,
    this.memoryBytes = 0,
    this.storageKind = 'disk',
    this.windowReady = false,
  });

  /// 0..1 of the selected video file.
  final double fraction;

  final int downloadedBytes;

  /// Selected video file size in bytes.
  final int totalBytes;

  final double speedBytesPerSec;

  /// Peers currently connected.
  final int peers;

  /// Peers discovered so far (trackers + DHT), connected or not.
  /// Diagnostics: "found 50 · connected 0" vs "found 0" tells
  /// apart tracker failure from peer-connect failure.
  final int peersFound;

  /// Connected peers that have the whole file (0.2.41). The
  /// engine counts them (anacrolix ConnectedSeeders); the rest of
  /// [peers] are leechers. "22 peers · 2.8 KB/s" was 22 connected
  /// with ~0 seeders — this split makes that visible instead of
  /// hiding it behind one peer count.
  final int seedersConnected;

  /// Connected leechers: peers minus seeders, never negative.
  int get leechersConnected => (peers - seedersConnected).clamp(0, peers);

  /// Per-tracker announce results. The Go engine does not surface
  /// these (anacrolix announces internally); kept for API
  /// compatibility, always empty since 0.2.39.
  final List<String> trackerLines;
  final bool paused;
  final bool complete;

  /// Monotonic ever-verified bytes of the selected file
  /// (2.4.9). Stream/prefetch pieces live in a capped RAM
  /// window and evict behind the playhead, so
  /// [downloadedBytes] falls during playback; this never does.
  /// Percent display + the premature-EOF guard read it.
  final int everDownloadedBytes;

  /// RAM currently held by the stream/prefetch window
  /// (0 for explicit Downloads on disk).
  final int memoryBytes;

  /// 'memory' (stream/prefetch, nothing on device storage) or
  /// 'disk' (explicit Download / spilled upgrade).
  final String storageKind;

  /// Prefetch head window fully fetched into RAM (2.4.9):
  /// Next starts instantly; the rest streams on promotion.
  final bool windowReady;

  /// Fetched-through fraction: monotonic, eviction-proof.
  double get everFraction => totalBytes > 0 && everDownloadedBytes > 0
      ? (everDownloadedBytes / totalBytes).clamp(0.0, 1.0)
      : fraction;

  /// Fraction for percent/bar display — never runs backwards
  /// as the RAM window evicts.
  double get displayFraction =>
      fraction > everFraction ? fraction : everFraction;

  String get percentLabel => '${(displayFraction * 100).round()}%';

  String get speedLabel {
    if (speedBytesPerSec <= 0) return '0 KB/s';
    if (speedBytesPerSec < 1024 * 1024) {
      return '${(speedBytesPerSec / 1024).toStringAsFixed(0)} KB/s';
    }
    return '${(speedBytesPerSec / 1024 / 1024).toStringAsFixed(1)} MB/s';
  }

  /// Tracker diagnostics as small multiline text ('' when none).
  String get trackerSummary =>
      trackerLines.isEmpty ? '' : '\n${trackerLines.join('\n')}';
}

/// A partially-downloaded torrent found on disk (from an earlier
/// session that was paused or killed). Tapping its row resumes it.
class TorrentPartial {
  const TorrentPartial({
    required this.infoHash,
    required this.fileName,
    required this.fileSize,
    required this.downloadedBytes,
  });

  final String infoHash;
  final String fileName;
  final int fileSize;
  final int downloadedBytes;

  double get fraction =>
      fileSize > 0 ? (downloadedBytes / fileSize).clamp(0.0, 1.0) : 0;
}

/// Display metadata for a torrent download's Downloads-tab card
/// (0.2.37): which anime/episode this torrent belongs to.
class TorrentDownloadMeta {
  const TorrentDownloadMeta({
    required this.animeTitle,
    this.posterUrl,
    this.episodeNumber,
    this.animeId,
    this.anilistId,
    this.seasonNumber,
  });

  final String animeTitle;
  final String? posterUrl;

  /// Null for movies.
  final int? episodeNumber;
  final String? animeId;
  final int? anilistId;

  /// Season the torrent was started from (0.2.40, for the
  /// session-card scoping + resume). Null for movies / unknown.
  final int? seasonNumber;
}

/// One active torrent session: the result, the video file being
/// served to mpv (streaming) or saved (download), and a live
/// progress notifier (polled from the engine, see below). Owned
/// by [TorrentService]; at most one session runs at a time —
/// starting another torrent stops this one (partial files stay,
/// resumable).
/// Player response to a load error during torrent playback
/// (2.4.11, see [TorrentService.torrentErrorAction]).
enum TorrentErrorAction { recover, switchTorrent, showError }

class TorrentSession {
  TorrentSession({
    required this.result,
    required this.dirPath,
    required this.fileName,
    required this.fileSize,
    this.animeId,
    this.anilistId,
    this.episodeNumber,
    this.seasonNumber,
  }) : progress = ValueNotifier<TorrentProgress>(
         TorrentProgress(
           fraction: 0,
           downloadedBytes: 0,
           totalBytes: fileSize,
           speedBytesPerSec: 0,
           peers: 0,
           paused: false,
           complete: false,
         ),
       );

  final TorrentResult result;
  final String dirPath;

  /// Which anime/episode this session was started for (0.2.40):
  /// the Detail torrent tab only shows this session's card when
  /// it belongs to the anime (+ episode/season for series) on
  /// screen — a Black Clover download must never appear on the
  /// Your Name. page. Set by [_beginSession] from Detail; null
  /// for sessions started before 0.2.40 (in-memory only, so a
  /// restart always re-creates sessions with identity).
  final String? animeId;
  final int? anilistId;

  /// Null for movies.
  final int? episodeNumber;
  final int? seasonNumber;

  /// True when this session belongs to [anime] (+ [episode] for
  /// series). Identity prefers anilistId, falls back to the
  /// anime id string. A session with no identity recorded never
  /// matches a Detail page (safe default). Season only blocks
  /// when both sides know it (legacy records carry none).
  bool belongsTo(Anime anime, {int? episode}) {
    if (anilistId != null && anime.anilistId != null) {
      if (anilistId != anime.anilistId) return false;
    } else if (animeId != null) {
      if (animeId != anime.id) return false;
    } else {
      return false;
    }
    if (episode != null && episodeNumber != episode) return false;
    if (seasonNumber != null && anime.seasonNumber != null) {
      if (seasonNumber != anime.seasonNumber) return false;
    }
    return true;
  }

  /// Selected video file path relative to [dirPath] (the engine
  /// flattens single-file torrents; multi-file keeps the relative
  /// path inside the torrent).
  final String fileName;
  final int fileSize;

  /// True when this session is registered in the Downloads tab
  /// (user tapped Download, 0.2.37) — it then runs to completion
  /// and keeps the file, with progress mirrored into the store.
  /// A streaming session can be upgraded in place (same session,
  /// no restart) when Download is tapped on the same torrent.
  bool isDownload = false;

  /// True when started from the Download button (no player): on
  /// completion the session clears itself. A streaming session
  /// that was upgraded to a download keeps serving the player.
  bool downloadOnly = false;

  /// Engine mode (2.4.6): 'stream' (sequential window around the
  /// playhead), 'download' (whole file) or 'prefetch' (whole
  /// file, background). Mirrors the mode last sent to the engine.
  String mode = 'stream';

  /// Store key (`torrent:<infoHash>`) when [isDownload].
  String? storeKey;
  SettingsStore? store;
  TorrentDownloadMeta? meta;

  /// When the engine task (re)started — zero-peer watchdog clock.
  DateTime startedAt = DateTime.now();

  /// Last time downloadedBytes grew — stall watchdog clock.
  DateTime lastBytesAt = DateTime.now();
  int lastBytesSeen = 0;

  /// Contiguous bytes available from the start of the selected
  /// file (engine-reported) — the buffered-head gate reads this,
  /// never the on-disk file length (engine storage may
  /// preallocate, so length lies).
  int headBytes = 0;

  /// Highest peersFound seen this session. anacrolix's live count
  /// decays to 0 when dials fail; the zero-peer watchdog must only
  /// fire when nobody was EVER found.
  int maxPeersFound = 0;

  /// Polled every 500 ms from the engine's status endpoint.
  final ValueNotifier<TorrentProgress> progress;

  String get filePath => '$dirPath/$fileName';

  bool get isComplete => progress.value.complete;
}

/// Starts the native torrent engine and returns its loopback HTTP
/// port. Injectable for tests; the default goes through the
/// platform channel to the gomobile-bound Go engine.
typedef TorrentEngineStarter = Future<int> Function(String dataDir);

/// P2P torrent streaming (0.2.36; engine swapped 0.2.39) — Nyaa /
/// AnimeTosho results played through the local engine + its
/// loopback HTTP stream, straight into the existing libmpv
/// player. NO debrid (TorBox / Real-Debrid are never involved).
///
/// Engine (0.2.39): anacrolix/torrent (Go — the Seanime-class
/// engine), gomobile-bound into the app as an xcframework,
/// controlled over loopback HTTP (Seanime architecture). It
/// replaced the pure-Dart dtorrent_task_v2, which phone-proved
/// unable to connect to peers (HTTP trackers returned ~18 peers,
/// zero connected in 60s, while Seanime on the same phone/network
/// streamed the same class of torrent with 31–44 connected
/// seeders at 12 MiB/s). The engine is app-lifetime: started
/// lazily on first torrent use, torrents added/removed per
/// session.
///
/// iOS background limits are real: a download PAUSES when the app
/// backgrounds (iOS suspends the process). It resumes on reopen —
/// never claim background downloading works.
///
/// Explicit Downloads live under the app documents dir
/// (`.../downloads/torrents/<infoHash>/`), following the existing
/// download_service layout — never tmp/cache (iOS may purge them,
/// and 4K files are large). Stream/prefetch sessions (2.4.9)
/// write nothing there at all: pieces live in the engine's
/// capped RAM window and evict behind the playhead, like
/// Seanime. Legacy streamed dirs from older builds are still
/// purged at launch / from Settings.
class TorrentService {
  TorrentService({
    http.Client? client,
    this._baseDirOverride,
    TorrentEngineStarter? engineStarter,
    Duration? zeroPeerTimeout,
    Duration? bufferTimeout,
  }) : _client = client ?? http.Client(),
       _engineStarter = engineStarter ?? _startEngineViaChannel,
       _zeroPeerTimeoutOverride = zeroPeerTimeout,
       _bufferTimeoutOverride = bufferTimeout {
    // iOS memory warning (AppDelegate forwards it on this
    // channel): shrink the RAM torrent windows before jetsam
    // decides for us (2.4.9).
    _channel.setMethodCallHandler((MethodCall call) async {
      if (call.method == 'memoryPressure') {
        await handleMemoryPressure();
      }
      return null;
    });
  }

  /// iOS memory warning: engine halves its RAM window caps and
  /// evicts down to them; poster image cache clears too.
  /// Best-effort — never throws into the platform channel.
  Future<void> handleMemoryPressure() async {
    try {
      PaintingBinding.instance.imageCache.clear();
      PaintingBinding.instance.imageCache.clearLiveImages();
    } catch (_) {}
    if (_enginePort == null) return;
    await _enginePostQuiet('/memory-pressure', <String, dynamic>{});
  }

  /// RAM held by live stream/prefetch windows, for the
  /// Settings torrent-cache row (2.4.9: streaming is memory
  /// only, nothing on device storage).
  int get memoryCacheBytes {
    int total = 0;
    final TorrentSession? active = activeSession.value;
    if (active != null) total += active.progress.value.memoryBytes;
    final TorrentSession? prefetch = prefetchSession.value;
    if (prefetch != null) total += prefetch.progress.value.memoryBytes;
    return total;
  }

  final Duration? _zeroPeerTimeoutOverride;
  final Duration? _bufferTimeoutOverride;

  Duration get _zeroPeerLimit => _zeroPeerTimeoutOverride ?? _zeroPeerTimeout;
  Duration get _bufferLimit => _bufferTimeoutOverride ?? _bufferTimeout;

  final http.Client _client;
  final Directory? _baseDirOverride;
  final TorrentEngineStarter _engineStarter;

  static const MethodChannel _channel = MethodChannel('anibee/torrent_engine');

  static Future<int> _startEngineViaChannel(String dataDir) async {
    final int? port = await _channel.invokeMethod<int>('start', {
      'dataDir': dataDir,
    });
    if (port == null || port <= 0) {
      throw const TorrentException(
        'Torrent engine could not start — try again.',
      );
    }
    return port;
  }

  /// The session currently streaming (or paused), if any.
  final ValueNotifier<TorrentSession?> activeSession =
      ValueNotifier<TorrentSession?>(null);

  int? _enginePort;
  Future<int>? _engineStarting;
  Timer? _pollTimer;

  /// Next-episode prefetch session (2.4.5): while an episode
  /// plays, the NEXT episode's top-seeded matching torrent
  /// downloads in the background (head first) so Next/autoplay
  /// starts instantly with no buffering wait. Streamed cache
  /// like any stream: deleted on drop/app close, counts toward
  /// the cap, explicit Downloads never touched.
  final ValueNotifier<TorrentSession?> prefetchSession =
      ValueNotifier<TorrentSession?>(null);
  Timer? _prefetchTimer;

  /// Bumped whenever the prefetch is dropped/promoted: a
  /// prefetch still waiting for spare bandwidth or metadata
  /// must abort instead of resurrecting a stale episode.
  int _prefetchGeneration = 0;

  /// Store attached at launch (main.dart) so session-end cleanup
  /// can tell streamed temps from explicit Downloads without
  /// every caller threading the store through.
  SettingsStore? _store;

  void attachStore(SettingsStore store) => _store = store;

  /// Hard cap for streamed torrent cache left on disk (the live
  /// session is exempt — a 4K stream itself can exceed this).
  /// Anything older is evicted LRU-first. Streamed files are
  /// also deleted at session end and purged at launch, so this
  /// is the backstop, not the main mechanism.
  static const int streamCacheCapBytes = 2 * 1024 * 1024 * 1024;

  /// Bumped by every [stopSession]: an add whose metadata wait
  /// finishes after a stop (e.g. the user hit Cancel mid-start)
  /// must remove itself instead of becoming the live session.
  int _sessionGeneration = 0;

  /// Playback starts once this much of the video file's head is
  /// available (or the file is complete when smaller). 2.4.4:
  /// lowered 10 MiB -> 2 MiB — a 2160p JJK episode sat at 14%
  /// downloaded / 5.3 MB/s still "Buffering" because the gate
  /// waited on a long contiguous head before even opening the
  /// player. 2 MiB covers container metadata + first frames;
  /// the engine reader's sequential readahead keeps pulling
  /// ahead during playback.
  static const int _bufferHeadBytes = 2 * 1024 * 1024;

  /// Head-readiness predicate for starting playback. Ready only
  /// when the CONTIGUOUS head reaches the target (or the file is
  /// complete when smaller) — playback consumes fetched data in
  /// order, so scattered downloaded bytes elsewhere in the file
  /// do not make the start playable.
  ///
  /// 2.4.4 had an escape hatch (head > 0 AND >= 32 MiB downloaded
  /// anywhere) because whole-file Normal priorities left the head
  /// non-contiguous at 14% downloaded. 2.4.6 stream mode requests
  /// head-first sequentially, so the head fills first and the
  /// escape only opened the player onto an immediate frontier
  /// stall (play a few seconds, corrupt/jump). Removed: fetched
  /// head plays, then it buffers — never jumps.
  static bool headReady({
    required int headBytes,
    required int downloadedBytes,
    required int fileSize,
  }) {
    final int target = fileSize > 0 && fileSize < _bufferHeadBytes
        ? fileSize
        : _bufferHeadBytes;
    return headBytes >= target;
  }

  /// How long with zero download progress (while waiting for the
  /// head) counts as a dead swarm (2.4.6). The [DB] Two Heroes
  /// torrent sat at 4% · 0 KB/s · 0 seeders: tracker-reported
  /// seeders do not guarantee anyone connects. On stall the start
  /// fails fast so the caller falls back to the next-best
  /// matching torrent instead of sitting dead.
  static const Duration stallLimit = Duration(seconds: 30);

  /// Pure stall predicate for the head wait. Progress is
  /// downloadedBytes growth (session.lastBytesAt); a slow but
  /// progressing swarm never stalls.
  static bool stallDetected({
    required Duration sinceLastProgress,
    required Duration elapsed,
  }) {
    return elapsed >= stallLimit && sinceLastProgress >= stallLimit;
  }

  /// Pure predicate for the in-player stall watchdog (2.4.6):
  /// buffering with no seeders and no speed for [bufferingFor]
  /// means the swarm died mid-playback — switch torrents instead
  /// of sitting on a spinner forever.
  static bool playbackStalled({
    required TorrentProgress progress,
    required Duration bufferingFor,
  }) {
    return !progress.complete &&
        progress.seedersConnected == 0 &&
        progress.speedBytesPerSec < 1024 &&
        bufferingFor >= const Duration(seconds: 45);
  }

  /// Pure predicate: prefetched swarm made no progress for
  /// 90 s and its head window is not ready — dead, drop it.
  /// A window-ready prefetch is never dead (2.4.9: it stops
  /// downloading by design once the RAM window is full, which
  /// must not read as a stall).
  static bool prefetchDead(TorrentSession session, DateTime now) {
    return !session.isComplete &&
        !session.progress.value.windowReady &&
        now.difference(session.lastBytesAt) >= const Duration(seconds: 90) &&
        now.difference(session.startedAt) >= const Duration(seconds: 90);
  }

  /// Pure predicate: mpv reported EOF/completed while the torrent
  /// file is nowhere near fully downloaded — a premature EOF
  /// (truncated stream), not the real ending. The player must
  /// switch/reconnect, never mark watched or autoplay-next.
  /// 2.4.9: judged on ever-downloaded bytes, not currently-held
  /// bytes — a RAM-window stream evicts behind the playhead, so
  /// at the real ending only the window is held while ~100% has
  /// passed through it.
  static bool prematureEof(TorrentProgress? progress) {
    return progress != null &&
        !progress.complete &&
        progress.everFraction < 0.99;
  }

  /// What the player does when mpv surfaces a load error during
  /// torrent playback (2.4.11). User video (2.4.10, Princess
  /// Mononoke, 168 seeders, 14.7 MB/s): repeated +10 s seeks,
  /// then position reset to 00:00, audio tracks gone, and the
  /// generic "Couldn't load episode" — while the swarm was
  /// perfectly healthy. A torrent stream error is almost never
  /// a dead episode: reopen the same loopback stream at the
  /// last known position and buffer honestly (seeders/speed,
  /// or "No seeders — waiting for peers…"). Only a complete
  /// file / missing session is a genuine load failure, and
  /// only after repeated failed recoveries on a dead swarm
  /// does the player switch torrents instead of reopening.
  static TorrentErrorAction torrentErrorAction(
    TorrentProgress? progress, {
    required int recoveryAttempts,
  }) {
    if (progress == null || progress.complete) {
      return TorrentErrorAction.showError;
    }
    if (recoveryAttempts < 3) return TorrentErrorAction.recover;
    if (progress.seedersConnected == 0 &&
        progress.speedBytesPerSec <= 0) {
      return TorrentErrorAction.switchTorrent;
    }
    return TorrentErrorAction.showError;
  }

  /// Player buffering label for a torrent stream (2.4.6, user:
  /// "taki humko pata chale seeders nahi hein" — so we know there
  /// are no seeders). Shown only while buffering, never as a
  /// permanent pill. English only.
  static String bufferingLabel(TorrentProgress p) {
    final String stats = '${p.speedLabel} · ${p.percentLabel} downloaded';
    if (p.seedersConnected == 0) {
      final String peers = p.peers == 0
          ? '0 seeders · 0 leechers'
          : '0 seeders · ${p.leechersConnected} leechers';
      return 'No seeders — waiting for peers…\n$peers · $stats';
    }
    return 'Buffering…\n${p.seedersConnected} seeders · $stats';
  }

  static const Duration _bufferTimeout = Duration(seconds: 90);
  static const Duration _addTimeout = Duration(seconds: 100);

  /// No peer discovered at all within this long = peer discovery
  /// is broken (trackers/DHT unreachable) — fail with diagnostics
  /// instead of spinning.
  static const Duration _zeroPeerTimeout = Duration(seconds: 60);

  /// Extra public HTTP trackers announced for every torrent
  /// (0.2.37). Nyaa torrents carry one HTTP tracker
  /// (nyaa.tracker.wf:7777) plus UDP trackers; when UDP is
  /// filtered (mobile networks, iOS) that single HTTP tracker is
  /// the whole peer supply. These four answered a live announce
  /// for a real Nyaa torrent from the VM on 2026-12-05.
  static const List<String> extraHttpTrackers = <String>[
    'http://tracker.opentrackr.org:1337/announce',
    'http://open.tracker.cl:1337/announce',
    'http://tracker.dler.org:6969/announce',
    'https://tracker.zhuqiy.com:443/announce',
    // 0.2.41: same extra public trackers as
    // TorrentSearchService.magnetTrackers — the engine announces
    // to these too, so a torrent finds peers beyond the swarm its
    // own .torrent/magnet lists. Best-effort: a dead tracker fails
    // its announce quietly.
    'udp://tracker.qu.ax:6969/announce',
    'udp://tracker.bittor.pw:1337/announce',
    'udp://tracker.leechers-paradise.org:6969/announce',
    'udp://tracker.foreverpirates.co:3637/announce',
    'udp://tracker.0x7c0.com:6969/announce',
  ];

  /// Downloads-tab key for a torrent download.
  static String storeKeyFor(String infoHash) => 'torrent:$infoHash';

  Future<Directory> _torrentsDir() async {
    final Directory? override = _baseDirOverride;
    final Directory base;
    if (override != null) {
      base = Directory('${override.path}/downloads/torrents');
    } else {
      final Directory docs = await getApplicationDocumentsDirectory();
      base = Directory('${docs.path}/downloads/torrents');
    }
    if (!await base.exists()) await base.create(recursive: true);
    return base;
  }

  Future<Directory> _engineDataDir() async {
    final Directory? override = _baseDirOverride;
    final Directory base;
    if (override != null) {
      base = Directory('${override.path}/torrent-engine');
    } else {
      final Directory docs = await getApplicationDocumentsDirectory();
      base = Directory('${docs.path}/torrent-engine');
    }
    if (!await base.exists()) await base.create(recursive: true);
    return base;
  }

  static String _sanitize(String s) =>
      s.replaceAll(RegExp(r'[^A-Za-z0-9._-]'), '_');

  Future<Directory> _dirFor(String infoHash) async {
    final Directory base = await _torrentsDir();
    final Directory dir = Directory('${base.path}/${_sanitize(infoHash)}');
    if (!await dir.exists()) await dir.create(recursive: true);
    return dir;
  }

  // ------------------------------------------------------------ engine HTTP

  Future<int> _ensureEngine() async {
    final int? port = _enginePort;
    if (port != null) return port;
    final Future<int> starting = _engineStarting ??= () async {
      final Directory dataDir = await _engineDataDir();
      final int p = await _engineStarter(dataDir.path);
      _enginePort = p;
      return p;
    }();
    try {
      return await starting;
    } catch (e) {
      _engineStarting = null;
      if (e is TorrentException) rethrow;
      debugPrint('Torrent engine failed to start: $e');
      throw const TorrentException(
        'Torrent engine could not start — try again.',
      );
    }
  }

  Uri _engineUri(int port, String path) =>
      Uri.parse('http://127.0.0.1:$port$path');

  Future<Map<String, dynamic>> _enginePost(
    String path,
    Map<String, dynamic> body, {
    Duration timeout = const Duration(seconds: 15),
  }) async {
    final int port = await _ensureEngine();
    final http.Response resp;
    try {
      resp = await _client
          .post(
            _engineUri(port, path),
            headers: const <String, String>{'Content-Type': 'application/json'},
            body: jsonEncode(body),
          )
          .timeout(timeout);
    } on TimeoutException {
      throw const TorrentException('Torrent engine timed out — try again.');
    } catch (e) {
      if (e is TorrentException) rethrow;
      debugPrint('Torrent engine POST $path failed: $e');
      throw const TorrentException(
        'Torrent could not start — could not connect to peers. '
        'Try again, or choose a different release.',
      );
    }
    Map<String, dynamic> json = <String, dynamic>{};
    try {
      final Object? decoded = jsonDecode(resp.body);
      if (decoded is Map) json = Map<String, dynamic>.from(decoded);
    } catch (_) {}
    if (resp.statusCode < 200 || resp.statusCode >= 300) {
      debugPrint(
        'Torrent engine POST $path → ${resp.statusCode}: ${resp.body}',
      );
      throw const TorrentException(
        'Torrent could not start — could not connect to peers. '
        'Try again, or choose a different release.',
      );
    }
    return json;
  }

  /// Best-effort engine call for pause/remove/stop paths — a dead
  /// engine must never wedge session teardown.
  Future<void> _enginePostQuiet(String path, Map<String, dynamic> body) async {
    try {
      await _enginePost(path, body, timeout: const Duration(seconds: 10));
    } catch (_) {}
  }

  Future<Map<String, dynamic>?> _engineStatus(String infoHash) async {
    final int? port = _enginePort;
    if (port == null) return null;
    try {
      final http.Response resp = await _client
          .get(_engineUri(port, '/torrents/$infoHash/status'))
          .timeout(const Duration(seconds: 3));
      if (resp.statusCode != 200) return null;
      final Object? decoded = jsonDecode(resp.body);
      if (decoded is Map) return Map<String, dynamic>.from(decoded);
    } catch (_) {}
    return null;
  }

  // ------------------------------------------------------------ sessions

  /// Add (or resume) a torrent in the engine and create the
  /// session. Returns once metadata is in and the video file is
  /// chosen; [onStatus] receives human lines for the connecting
  /// dialog while that happens.
  Future<TorrentSession> _beginSession(
    TorrentResult result, {
    void Function(String)? onStatus,
    String? animeId,
    int? anilistId,
    int? episodeNumber,
    int? seasonNumber,
    String mode = 'stream',
  }) async {
    // 2.4.9: a torrent with an explicit Downloads record keeps
    // its disk partial — playing/prefetching it must resume
    // from disk (mode download), not start a RAM window that
    // ignores the saved pieces.
    if (mode != 'download' &&
        _store != null &&
        _isExplicitDownload(_store!, result.infoHash)) {
      mode = 'download';
    }
    final TorrentSession? current = activeSession.value;
    if (current != null &&
        current.result.infoHash.toLowerCase() ==
            result.infoHash.toLowerCase()) {
      if (current.progress.value.paused) {
        await resumeSession();
      }
      // Mode switch on reuse (2.4.6): a stream upgraded to
      // Download fetches the whole file; a prefetched torrent
      // promoted to playback goes sequential. A Download being
      // played keeps downloading whole-file (it is finishing
      // anyway, and the reader window still prioritizes the
      // playhead above Normal).
      if (mode == 'download' && current.mode != 'download') {
        await _setEngineMode(current, 'download');
      } else if (mode == 'stream' && current.mode == 'prefetch') {
        await _setEngineMode(current, 'stream');
      }
      return current;
    }
    // 2.4.5: this torrent is already prefetched for the next
    // episode — promote it instead of re-adding (head is
    // already downloaded, playback starts instantly).
    final TorrentSession? prefetched = prefetchSession.value;
    if (prefetched != null &&
        prefetched.result.infoHash.toLowerCase() ==
            result.infoHash.toLowerCase()) {
      final TorrentSession promoted = await _promotePrefetch(prefetched);
      // Download tapped on the prefetched torrent: spill its
      // RAM window to disk and fetch the whole file (2.4.9).
      if (mode == 'download' && promoted.mode != 'download') {
        await _setEngineMode(promoted, 'download');
      }
      return promoted;
    }
    // Any other torrent taking over makes the prefetch stale.
    if (prefetched != null) await dropPrefetch();
    if (current != null) await stopSession();
    final int generation = _sessionGeneration;
    final TorrentSession session = await _addTorrent(
      result,
      onStatus: onStatus,
      animeId: animeId,
      anilistId: anilistId,
      episodeNumber: episodeNumber,
      seasonNumber: seasonNumber,
      mode: mode,
      isStale: () => generation != _sessionGeneration,
    );
    activeSession.value = session;
    await _persistSession(session);
    _startPolling(session);
    // Backstop: streamed cache left by any earlier path must
    // never grow unbounded (2.4.3, 48 GB incident).
    final SettingsStore? store = _store;
    if (store != null) unawaited(enforceStreamCacheCap(store));
    return session;
  }

  /// Add [result] to the engine and build its session (metadata
  /// wait + video-file selection), WITHOUT making it the active
  /// session — shared by [_beginSession] and next-episode
  /// prefetch (2.4.5). [isStale] aborts (and removes the
  /// torrent) when the caller was superseded mid-add.
  Future<TorrentSession> _addTorrent(
    TorrentResult result, {
    void Function(String)? onStatus,
    String? animeId,
    int? anilistId,
    int? episodeNumber,
    int? seasonNumber,
    String mode = 'stream',
    required bool Function() isStale,
  }) async {
    // 2.4.9: stream/prefetch sessions write NOTHING to device
    // storage — the per-torrent dir is not even created (the
    // engine holds pieces in a capped RAM window; downloadDir
    // is only where a later Download upgrade spills to).
    // Explicit Downloads create it as before.
    final Directory dir = mode == 'download'
        ? await _dirFor(result.infoHash)
        : await _existingDirFor(result.infoHash);
    onStatus?.call('Connecting to peers…');
    final int port = await _ensureEngine();
    debugPrint('Torrent engine on 127.0.0.1:$port');

    // Prefer the .torrent file when the result carries one
    // (Nyaa): metadata is instant instead of waiting for a peer
    // to serve it. Sent inline as bytes (2.4.9) — no
    // source.torrent file on storage. Fall back to the magnet
    // on any fetch failure.
    String? torrentBytes;
    final String? torrentUrl = result.torrentUrl;
    if (torrentUrl != null && torrentUrl.isNotEmpty) {
      try {
        final http.Response resp = await _client
            .get(Uri.parse(torrentUrl))
            .timeout(const Duration(seconds: 20));
        if (resp.statusCode == 200 && resp.bodyBytes.isNotEmpty) {
          torrentBytes = base64Encode(resp.bodyBytes);
        }
      } catch (e) {
        debugPrint('Torrent .torrent fetch failed, magnet fallback: $e');
      }
    }

    // Poll status during the add so the dialog shows live
    // found/connected while metadata is still coming in.
    final DateTime addStartedAt = DateTime.now();
    final Timer? dialogTimer = onStatus == null
        ? null
        : Timer.periodic(const Duration(milliseconds: 700), (_) async {
            final Map<String, dynamic>? st = await _engineStatus(
              result.infoHash,
            );
            if (st == null || isStale()) return;
            final int found = (st['peersFound'] as num?)?.toInt() ?? 0;
            final int connected = (st['peersConnected'] as num?)?.toInt() ?? 0;
            final int secs = DateTime.now().difference(addStartedAt).inSeconds;
            onStatus.call(
              'Connecting to peers… found $found · connected $connected'
              ' · ${secs}s',
            );
          });
    Map<String, dynamic> added;
    try {
      added = await _enginePost('/torrents', <String, dynamic>{
        'torrentBytes': ?torrentBytes,
        if (torrentBytes == null) 'magnet': result.magnet,
        'downloadDir': dir.path,
        'extraTrackers': extraHttpTrackers,
        // 2.4.4: which file inside a batch pack to stream.
        'episode': episodeNumber ?? 0,
        'season': seasonNumber ?? 0,
        // 2.4.6: stream = sequential playhead window,
        // download/prefetch = whole file.
        'mode': mode,
      }, timeout: _addTimeout);
    } finally {
      dialogTimer?.cancel();
    }
    final String infoHash = (added['infoHash'] as String?) ?? result.infoHash;
    if (isStale()) {
      // Superseded mid-start: remove from the engine and bail.
      await _enginePostQuiet('/torrents/$infoHash/remove', <String, dynamic>{
        'deleteFiles': false,
      });
      throw const TorrentException('Torrent start cancelled.');
    }
    final String fileName = (added['fileName'] as String?) ?? '';
    final int fileSize = (added['fileSize'] as num?)?.toInt() ?? 0;
    if (fileName.isEmpty || fileSize <= 0) {
      await _enginePostQuiet('/torrents/$infoHash/remove', <String, dynamic>{
        'deleteFiles': false,
      });
      throw const TorrentException(
        'No video file found in this torrent — choose a different release.',
      );
    }
    final TorrentSession session = TorrentSession(
      result: result,
      dirPath: dir.path,
      fileName: fileName,
      fileSize: fileSize,
      animeId: animeId,
      anilistId: anilistId,
      episodeNumber: episodeNumber,
      seasonNumber: seasonNumber,
    )..mode = mode;
    // Seed progress from the persisted partial so a resumed
    // download shows its real % immediately, not 0. Memory
    // sessions have no partial by design (2.4.9).
    final Map<String, dynamic>? saved = mode == 'download'
        ? await _readSessionJson(result.infoHash)
        : null;
    final int savedBytes = (saved?['downloadedBytes'] as num?)?.toInt() ?? 0;
    if (savedBytes > 0 && savedBytes < fileSize) {
      session.lastBytesSeen = savedBytes;
      session.progress.value = TorrentProgress(
        fraction: savedBytes / fileSize,
        downloadedBytes: savedBytes,
        totalBytes: fileSize,
        speedBytesPerSec: 0,
        peers: 0,
        paused: false,
        complete: false,
      );
    }
    return session;
  }

  /// Switch a live session's engine mode (2.4.6). Promotion to
  /// stream is best-effort (a dead engine must never wedge
  /// Next); upgrade to Download spills RAM to disk (2.4.9) and
  /// its failure is honest — the user asked to save the file.
  Future<void> _setEngineMode(TorrentSession session, String mode) async {
    if (mode == 'download') {
      try {
        await _enginePost(
          '/torrents/${session.result.infoHash}/mode',
          <String, dynamic>{'mode': mode},
          timeout: const Duration(seconds: 60),
        );
      } on TorrentException {
        throw const TorrentException(
          'Could not save this torrent to Downloads — try again.',
        );
      }
      session.mode = mode;
      return;
    }
    session.mode = mode;
    await _enginePostQuiet(
      '/torrents/${session.result.infoHash}/mode',
      <String, dynamic>{'mode': mode},
    );
  }

  /// Start (or resume) streaming [result]: adds it to the engine,
  /// then waits until the file head is buffered (or complete),
  /// reporting live status lines for the connecting dialog.
  /// Throws [TorrentException] with a plain-language reason on
  /// zero peers / timeout — never returns a dead stream.
  Future<TorrentSession> startStreaming(
    TorrentResult result, {
    void Function(String)? onStatus,
    String? animeId,
    int? anilistId,
    int? episodeNumber,
    int? seasonNumber,
  }) async {
    final TorrentSession session = await _beginSession(
      result,
      onStatus: onStatus,
      animeId: animeId,
      anilistId: anilistId,
      episodeNumber: episodeNumber,
      seasonNumber: seasonNumber,
    );
    session.downloadOnly = false;
    if (!session.isComplete) {
      await _waitForHead(session, onStatus: onStatus);
    }
    return session;
  }

  // ------------------------------------- next-episode prefetch (2.4.5)

  /// True when the prefetched torrent is for this anime/episode
  /// (season only blocks when both sides know it, like
  /// [TorrentSession.belongsTo]).
  bool prefetchMatches({
    String? animeId,
    int? anilistId,
    required int episodeNumber,
    int? seasonNumber,
  }) {
    final TorrentSession? s = prefetchSession.value;
    if (s == null || s.episodeNumber != episodeNumber) return false;
    if (anilistId != null && s.anilistId != null) {
      if (anilistId != s.anilistId) return false;
    } else if (animeId != null && s.animeId != null) {
      if (animeId != s.animeId) return false;
    } else {
      return false;
    }
    if (seasonNumber != null && s.seasonNumber != null) {
      if (seasonNumber != s.seasonNumber) return false;
    }
    return true;
  }

  /// Prefetch [result] (the next episode's top-seeded matching
  /// torrent, resolved by the caller with the same strict
  /// matching as auto-pick) in the background while the current
  /// episode plays. Waits until the playing episode is well
  /// buffered so prefetch never starves playback, then downloads
  /// head-first and keeps going while bandwidth allows. Silent
  /// on failure — Next simply falls back to the normal flow.
  /// Returns the prefetch session, or null when dropped/failed.
  Future<TorrentSession?> startPrefetch(
    TorrentResult result, {
    String? animeId,
    int? anilistId,
    required int episodeNumber,
    int? seasonNumber,
  }) async {
    final String hash = result.infoHash.toLowerCase();
    if (activeSession.value?.result.infoHash.toLowerCase() == hash) {
      return null; // already playing this torrent
    }
    final TorrentSession? existing = prefetchSession.value;
    if (existing != null && existing.result.infoHash.toLowerCase() == hash) {
      return existing;
    }
    await dropPrefetch();
    final int generation = ++_prefetchGeneration;
    bool stale() => generation != _prefetchGeneration;
    // Current playback keeps priority: only start once it is
    // complete or comfortably ahead (32 MiB contiguous head /
    // 25% ever-downloaded). 2.4.10: the old gate (16 MiB / 8 MiB
    // head / 10%) let prefetch compete with the stream frontier
    // almost immediately (user: 800-900 KB/s, ekdam slow); the
    // engine also yields prefetch priorities while the stream
    // window is filling. A 24-minute episode still leaves
    // plenty of time to fetch the next head window.
    while (!stale()) {
      final TorrentSession? active = activeSession.value;
      if (active == null || active.isComplete) break;
      final TorrentProgress p = active.progress.value;
      if (active.headBytes >= 32 * 1024 * 1024 || p.everFraction >= 0.25) {
        break;
      }
      await Future<void>.delayed(const Duration(milliseconds: 500));
    }
    if (stale()) return null;
    // 2.4.9: prefetch is RAM head-window only — unless this
    // torrent already has an explicit Downloads partial, which
    // keeps downloading to disk instead.
    final String mode =
        _store != null && _isExplicitDownload(_store!, result.infoHash)
        ? 'download'
        : 'prefetch';
    final TorrentSession session;
    try {
      session = await _addTorrent(
        result,
        animeId: animeId,
        anilistId: anilistId,
        episodeNumber: episodeNumber,
        seasonNumber: seasonNumber,
        mode: mode,
        isStale: stale,
      );
    } catch (e) {
      debugPrint('Torrent prefetch failed (ignored): $e');
      return null;
    }
    if (stale()) {
      await _removeSessionFiles(session);
      return null;
    }
    prefetchSession.value = session;
    await _persistSession(session);
    _startPrefetchPolling(session);
    final SettingsStore? store = _store;
    if (store != null) unawaited(enforceStreamCacheCap(store));
    return session;
  }

  void _startPrefetchPolling(TorrentSession session) {
    _prefetchTimer?.cancel();
    _prefetchTimer = Timer.periodic(const Duration(milliseconds: 500), (
      _,
    ) async {
      if (!identical(prefetchSession.value, session)) return;
      final TorrentProgress? prev = await _refreshProgress(session);
      if (prev == null) return;
      // 2.4.9: head window fully in RAM = ready. Stop polling;
      // promotion streams the rest. (Whole-file completion is
      // the small-file case of the same thing.)
      if (session.isComplete || session.progress.value.windowReady) {
        _prefetchTimer?.cancel();
        _prefetchTimer = null;
        unawaited(_persistSession(session));
        return;
      }
      // 2.4.6: a prefetched swarm that makes no progress for
      // 90 s is dead — drop it so Next falls back to auto-pick
      // instead of promoting a corpse.
      if (prefetchDead(session, DateTime.now())) {
        unawaited(dropPrefetch());
      }
    });
  }

  /// Remove [session] from the engine; delete its files unless
  /// it is an explicit Download (kept, resumable).
  Future<void> _removeSessionFiles(TorrentSession session) async {
    final bool explicit =
        session.isDownload ||
        (_store != null &&
            _isExplicitDownload(_store!, session.result.infoHash));
    await _enginePostQuiet(
      '/torrents/${session.result.infoHash}/remove',
      <String, dynamic>{'deleteFiles': !explicit},
    );
    if (!explicit) {
      try {
        await Directory(session.dirPath).delete(recursive: true);
      } catch (_) {}
    }
  }

  /// Drop the prefetch (stale: left the anime, changed
  /// season/episode, another torrent took over, app closing).
  /// Streamed prefetched files are deleted; explicit Downloads
  /// are never touched.
  Future<void> dropPrefetch() async {
    _prefetchGeneration++;
    _prefetchTimer?.cancel();
    _prefetchTimer = null;
    final TorrentSession? session = prefetchSession.value;
    prefetchSession.value = null;
    if (session != null) await _removeSessionFiles(session);
  }

  /// Promote the prefetch to the active (playing) session: the
  /// current episode stops (streamed files deleted as usual),
  /// the prefetched torrent — head already downloaded — takes
  /// over with no re-add and no buffering wait.
  Future<TorrentSession> _promotePrefetch(TorrentSession session) async {
    _prefetchGeneration++;
    _prefetchTimer?.cancel();
    _prefetchTimer = null;
    if (identical(prefetchSession.value, session)) {
      prefetchSession.value = null;
    }
    if (activeSession.value != null) await stopSession();
    session.downloadOnly = false;
    // Playback now: sequential window around the playhead
    // instead of whole-file prefetch fetching (2.4.6). A
    // disk-backed explicit Download being prefetched keeps
    // mode download (2.4.9) so its partial still persists.
    if (session.mode == 'prefetch') {
      await _setEngineMode(session, 'stream');
    }
    activeSession.value = session;
    await _persistSession(session);
    _startPolling(session);
    final SettingsStore? store = _store;
    if (store != null) unawaited(enforceStreamCacheCap(store));
    return session;
  }

  /// Next/autoplay landed on the prefetched episode: promote it
  /// and return once its head is ready (usually already true —
  /// instant play, no search, no buffering dialog). Returns
  /// null when no matching prefetch exists; throws
  /// [TorrentException] when the prefetched torrent cannot get
  /// its head (caller falls back to the normal auto-pick flow).
  Future<TorrentSession?> playPrefetched({
    String? animeId,
    int? anilistId,
    required int episodeNumber,
    int? seasonNumber,
  }) async {
    if (!prefetchMatches(
      animeId: animeId,
      anilistId: anilistId,
      episodeNumber: episodeNumber,
      seasonNumber: seasonNumber,
    )) {
      return null;
    }
    final TorrentSession session = await _promotePrefetch(
      prefetchSession.value!,
    );
    if (!session.isComplete) {
      await _waitForHead(session);
    }
    return session;
  }

  /// Start (or resume) downloading [result] to keep (0.2.37):
  /// registers a Downloads-tab card and runs to completion.
  /// Returns once peers are connecting; progress, failure and
  /// completion are mirrored into [store] from the poll loop.
  Future<TorrentSession> startDownload(
    TorrentResult result, {
    required TorrentDownloadMeta meta,
    required SettingsStore store,
    void Function(String)? onStatus,
  }) async {
    final bool wasActive =
        activeSession.value?.result.infoHash.toLowerCase() ==
        result.infoHash.toLowerCase();
    final TorrentSession session = await _beginSession(
      result,
      onStatus: onStatus,
      animeId: meta.animeId,
      anilistId: meta.anilistId,
      episodeNumber: meta.episodeNumber,
      seasonNumber: meta.seasonNumber,
      mode: 'download',
    );
    if (!wasActive) session.downloadOnly = true;
    await _registerDownload(session, meta, store);
    if (session.isComplete) {
      await _finishDownload(session);
    } else {
      await _waitForPeers(session, onStatus: onStatus);
    }
    return session;
  }

  Future<void> _waitForHead(
    TorrentSession session, {
    void Function(String)? onStatus,
  }) async {
    final DateTime start = DateTime.now();
    // Stall clock starts at the wait, not at session creation
    // (metadata fetch time must not count as download stall).
    session.lastBytesAt = start;
    while (true) {
      final TorrentProgress p = session.progress.value;
      if (p.complete ||
          headReady(
            headBytes: session.headBytes,
            downloadedBytes: p.downloadedBytes,
            fileSize: session.fileSize,
          )) {
        return;
      }
      final Duration elapsed = DateTime.now().difference(start);
      final int secs = elapsed.inSeconds;
      // 2.4.6 stall detection: no download progress for
      // stallLimit while the head is not ready = dead swarm
      // (tracker seeders that never connect, [DB] Two Heroes at
      // 4% · 0 KB/s · 0 seeders). Fail fast so the caller falls
      // back to the next-best matching torrent instead of
      // sitting dead until the 90 s buffer timeout.
      if (stallDetected(
        sinceLastProgress: DateTime.now().difference(session.lastBytesAt),
        elapsed: elapsed,
      )) {
        await stopSession();
        throw TorrentException(
          p.seedersConnected == 0
              ? 'No seeders — this torrent stopped downloading '
                    '(${p.percentLabel} · ${p.speedLabel}). '
                    'Try a different release.'
              : 'This torrent stopped downloading '
                    '(${p.percentLabel} · ${p.speedLabel}). '
                    'Try a different release.',
        );
      }
      if (session.maxPeersFound == 0 &&
          p.peers == 0 &&
          p.downloadedBytes == 0 &&
          elapsed >= _zeroPeerLimit) {
        await stopSession();
        throw const TorrentException(
          'No peers found — no peer found via trackers/DHT '
          '(60s). Try again, or choose a different release.',
        );
      }
      if (elapsed >= _bufferLimit) {
        await stopSession();
        throw TorrentException(
          'Could not connect to peers — found ${p.peersFound} · '
          'connected ${p.peers} · ${p.percentLabel} buffered. '
          'Try again, or choose a different release.',
        );
      }
      if (p.peers == 0 && p.downloadedBytes == 0) {
        onStatus?.call(
          'Connecting to peers… found ${p.peersFound} · '
          'connected 0 · ${secs}s',
        );
      } else if (p.seedersConnected == 0) {
        onStatus?.call(
          'No seeders — waiting for peers… ${p.percentLabel} · '
          '${p.speedLabel} · ${p.leechersConnected} leechers',
        );
      } else {
        onStatus?.call(
          'Buffering… ${p.percentLabel} · ${p.speedLabel} · '
          '${p.seedersConnected} seeders connected',
        );
      }
      await Future<void>.delayed(const Duration(milliseconds: 500));
    }
  }

  Future<void> _waitForPeers(
    TorrentSession session, {
    void Function(String)? onStatus,
  }) async {
    final DateTime start = DateTime.now();
    while (true) {
      final TorrentProgress p = session.progress.value;
      if (p.complete || p.peers > 0 || p.downloadedBytes > 0) return;
      final Duration elapsed = DateTime.now().difference(start);
      final int secs = elapsed.inSeconds;
      if (session.maxPeersFound == 0 && elapsed >= _zeroPeerLimit) {
        const String reason =
            'No peers found — no peer found via trackers/DHT '
            '(60s). Try again, or choose a different release.';
        await _failDownload(session, reason);
        throw const TorrentException(reason);
      }
      if (elapsed >= _bufferLimit) {
        final String reason =
            'Could not connect to peers — found ${p.peersFound} · '
            'connected 0. Try again, or choose a different release.';
        await _failDownload(session, reason);
        throw TorrentException(reason);
      }
      onStatus?.call(
        'Connecting to peers… found ${p.peersFound} · '
        'connected 0 · ${secs}s',
      );
      await Future<void>.delayed(const Duration(milliseconds: 500));
    }
  }

  /// Poll the engine once and fold the status into [session]
  /// (progress + headBytes + peer peaks). Returns the previous
  /// progress, or null when the engine had nothing to say.
  Future<TorrentProgress?> _refreshProgress(TorrentSession session) async {
    final Map<String, dynamic>? st = await _engineStatus(
      session.result.infoHash,
    );
    if (st == null) return null;
    {
      final TorrentProgress prev = session.progress.value;
      final int downloaded =
          (st['downloadedBytes'] as num?)?.toInt() ?? prev.downloadedBytes;
      final int total = (st['totalBytes'] as num?)?.toInt() ?? session.fileSize;
      final double fraction =
          (st['fraction'] as num?)?.toDouble() ??
          (total > 0 ? downloaded / total : 0);
      final bool complete = st['complete'] == true || fraction >= 1.0;
      session.headBytes =
          (st['headBytes'] as num?)?.toInt() ?? session.headBytes;
      final int foundNow = (st['peersFound'] as num?)?.toInt() ?? 0;
      if (foundNow > session.maxPeersFound) {
        session.maxPeersFound = foundNow;
      }
      final int everDownloaded =
          (st['everDownloadedBytes'] as num?)?.toInt() ?? downloaded;
      final double speedBps = (st['speedBps'] as num?)?.toDouble() ?? 0;
      // Stall clock (2.4.9): RAM eviction makes downloadedBytes
      // fall during healthy playback, so progress is
      // ever-downloaded growth or real speed — never the held
      // window size.
      if (everDownloaded > session.lastBytesSeen || speedBps > 1024) {
        if (everDownloaded > session.lastBytesSeen) {
          session.lastBytesSeen = everDownloaded;
        }
        session.lastBytesAt = DateTime.now();
      }
      session.progress.value = TorrentProgress(
        fraction: fraction.clamp(0.0, 1.0),
        downloadedBytes: downloaded,
        totalBytes: total > 0 ? total : session.fileSize,
        speedBytesPerSec: speedBps,
        peers: (st['peersConnected'] as num?)?.toInt() ?? 0,
        peersFound: (st['peersFound'] as num?)?.toInt() ?? 0,
        seedersConnected: (st['seedersConnected'] as num?)?.toInt() ?? 0,
        paused: st['paused'] == true,
        complete: complete,
        everDownloadedBytes: everDownloaded,
        memoryBytes: (st['memoryBytes'] as num?)?.toInt() ?? 0,
        storageKind: st['storage'] as String? ?? 'disk',
        windowReady: st['windowReady'] == true,
      );
      return prev;
    }
  }

  void _startPolling(TorrentSession session) {
    _pollTimer?.cancel();
    DateTime lastMirror = DateTime.fromMillisecondsSinceEpoch(0);
    _pollTimer = Timer.periodic(const Duration(milliseconds: 500), (_) async {
      if (!identical(activeSession.value, session)) return;
      final TorrentProgress? prev = await _refreshProgress(session);
      if (prev == null || !identical(activeSession.value, session)) return;
      final bool complete = session.progress.value.complete;
      if (session.isDownload) {
        unawaited(_syncDownloadStore(session));
        if (DateTime.now().difference(lastMirror).inMilliseconds >= 1000) {
          lastMirror = DateTime.now();
          unawaited(_persistSession(session));
        }
        if (complete && !prev.complete) {
          unawaited(_finishDownload(session));
        } else if (!complete && !session.progress.value.paused) {
          _watchdog(session);
        }
      } else if (complete && !prev.complete) {
        unawaited(_persistSession(session));
      }
    });
  }

  /// A registered download that never finds peers must fail
  /// honestly on its card instead of spinning forever.
  void _watchdog(TorrentSession session) {
    final TorrentProgress p = session.progress.value;
    final DateTime now = DateTime.now();
    final bool zeroPeers =
        session.maxPeersFound == 0 &&
        p.peers == 0 &&
        p.downloadedBytes == 0 &&
        now.difference(session.startedAt) >= _zeroPeerLimit;
    final bool noConnect =
        p.peers == 0 &&
        p.downloadedBytes == 0 &&
        now.difference(session.startedAt) >= _bufferLimit;
    if (zeroPeers || noConnect) {
      unawaited(
        _failDownload(
          session,
          zeroPeers
              ? 'No peers found — no peer found via trackers/DHT.'
              : 'Could not connect to peers — found ${p.peersFound} · '
                    'connected 0.',
        ),
      );
    }
  }

  Future<void> _failDownload(TorrentSession session, String reason) async {
    final SettingsStore? store = session.store;
    final String? key = session.storeKey;
    await stopSession();
    if (store != null && key != null) {
      final Map<String, dynamic>? record = store.downloadRecordFor(key);
      if (record != null) {
        record['failReason'] = reason;
        await store.setDownloadRecord(key, record);
      }
      await store.setDownloadStatus(key, 'failed');
    }
  }

  /// Registered download reached 100%: keep the file, mark the
  /// Downloads entry downloaded. A pure download session is
  /// cleared (engine torrent removed, no indefinite seeding); a
  /// streaming session keeps the engine serving the player until
  /// [stopSession].
  Future<void> _finishDownload(TorrentSession session) async {
    final SettingsStore? store = session.store;
    final String? key = session.storeKey;
    await _persistSession(session);
    if (store != null && key != null) {
      await store.setDownloadProgress(
        key,
        1.0,
        speedBps: 0,
        bytesDone: session.fileSize,
        bytesTotal: session.fileSize,
        peers: 0,
      );
      await store.setDownloadStatus(key, 'downloaded');
    }
    if (session.downloadOnly && identical(activeSession.value, session)) {
      await stopSession();
    }
  }

  /// Register [session] in the Downloads tab (record + status +
  /// initial progress from any partial already on disk).
  Future<void> _registerDownload(
    TorrentSession session,
    TorrentDownloadMeta meta,
    SettingsStore store,
  ) async {
    final TorrentResult result = session.result;
    final String key = storeKeyFor(result.infoHash);
    session
      ..isDownload = true
      ..storeKey = key
      ..store = store
      ..meta = meta;
    await store.setDownloadRecord(key, <String, dynamic>{
      'kind': 'torrent',
      'title': meta.animeTitle,
      'posterUrl': meta.posterUrl,
      'animeId': meta.animeId,
      'anilistId': meta.anilistId,
      'episode': meta.episodeNumber ?? 0,
      'episodeTitle': result.title,
      'season': meta.seasonNumber,
      'quality': result.qualityBadge,
      'localPath': session.filePath,
      'totalBytes': session.fileSize,
      'infoHash': result.infoHash,
      'torrentTitle': result.title,
      'source': result.source,
      'magnet': result.magnet,
      'torrentUrl': result.torrentUrl,
      'seeders': result.seeders,
    });
    final TorrentProgress p = session.progress.value;
    await store.setDownloadProgress(
      key,
      p.fraction,
      bytesDone: p.downloadedBytes,
      bytesTotal: session.fileSize,
      peers: p.peers,
      seeders: p.seedersConnected,
      leechers: p.leechersConnected,
    );
    await store.setDownloadStatus(
      key,
      p.complete ? 'downloaded' : (p.paused ? 'paused' : 'downloading'),
    );
  }

  DateTime _lastStoreSync = DateTime.fromMillisecondsSinceEpoch(0);

  /// Mirror a registered download's progress into the store for
  /// the Downloads card (throttled to 1 write/sec).
  Future<void> _syncDownloadStore(TorrentSession session) async {
    final SettingsStore? store = session.store;
    final String? key = session.storeKey;
    if (store == null || key == null) return;
    final TorrentProgress p = session.progress.value;
    final DateTime now = DateTime.now();
    if (now.difference(_lastStoreSync) < const Duration(seconds: 1) &&
        !p.complete) {
      return;
    }
    _lastStoreSync = now;
    await store.setDownloadProgress(
      key,
      p.fraction,
      speedBps: p.paused ? 0 : p.speedBytesPerSec,
      bytesDone: p.downloadedBytes,
      bytesTotal: p.totalBytes,
      peers: p.peers,
      seeders: p.seedersConnected,
      leechers: p.leechersConnected,
    );
  }

  Future<void> _persistSession(TorrentSession session) async {
    // 2.4.9: stream/prefetch sessions write nothing to storage
    // (RAM window only). Only explicit Downloads persist
    // session.json for partial/resume bookkeeping.
    if (!session.isDownload && session.mode != 'download') return;
    try {
      await Directory(session.dirPath).create(recursive: true);
      final TorrentProgress p = session.progress.value;
      await File('${session.dirPath}/session.json').writeAsString(
        jsonEncode(<String, dynamic>{
          'infoHash': session.result.infoHash,
          'title': session.result.title,
          'source': session.result.source,
          'fileName': session.fileName,
          'fileSize': session.fileSize,
          'downloadedBytes': p.downloadedBytes,
          'complete': p.complete,
        }),
        flush: true,
      );
    } catch (_) {}
  }

  /// Loopback stream URL for mpv (engine serves Range/206).
  String streamUrlFor(TorrentSession session) {
    final int? port = _enginePort;
    if (port == null) {
      throw const TorrentException(
        'Torrent engine could not start — try again.',
      );
    }
    return 'http://127.0.0.1:$port/stream/${session.result.infoHash}';
  }

  /// Pause the active session (player backgrounded / Downloads
  /// pause). Files stay; [resumeSession] continues.
  Future<void> pauseSession() async {
    final TorrentSession? session = activeSession.value;
    if (session == null || session.isComplete) return;
    await _enginePostQuiet(
      '/torrents/${session.result.infoHash}/pause',
      <String, dynamic>{},
    );
    final TorrentProgress p = session.progress.value;
    session.progress.value = TorrentProgress(
      fraction: p.fraction,
      downloadedBytes: p.downloadedBytes,
      totalBytes: p.totalBytes,
      speedBytesPerSec: 0,
      peers: 0,
      peersFound: p.peersFound,
      paused: true,
      complete: p.complete,
      everDownloadedBytes: p.everDownloadedBytes,
      // Pausing frees the RAM window (2.4.9); resume re-fetches
      // the head with buffering, never corruption.
      memoryBytes: 0,
      storageKind: p.storageKind,
      windowReady: p.windowReady,
    );
    if (session.isDownload &&
        session.store != null &&
        session.storeKey != null) {
      await session.store!.setDownloadStatus(session.storeKey!, 'paused');
    }
    await _persistSession(session);
  }

  Future<void> resumeSession() async {
    final TorrentSession? session = activeSession.value;
    if (session == null || session.isComplete) return;
    await _enginePostQuiet(
      '/torrents/${session.result.infoHash}/resume',
      <String, dynamic>{
        'magnet': session.result.magnet,
        'downloadDir': session.dirPath,
        'extraTrackers': extraHttpTrackers,
        'episode': session.episodeNumber ?? 0,
        'season': session.seasonNumber ?? 0,
        'mode': session.mode,
      },
    );
    session.startedAt = DateTime.now();
    session.lastBytesAt = DateTime.now();
    final TorrentProgress p = session.progress.value;
    session.progress.value = TorrentProgress(
      fraction: p.fraction,
      downloadedBytes: p.downloadedBytes,
      totalBytes: p.totalBytes,
      speedBytesPerSec: p.speedBytesPerSec,
      peers: p.peers,
      peersFound: p.peersFound,
      paused: false,
      complete: p.complete,
      everDownloadedBytes: p.everDownloadedBytes,
      memoryBytes: p.memoryBytes,
      storageKind: p.storageKind,
      windowReady: p.windowReady,
    );
    if (session.isDownload &&
        session.store != null &&
        session.storeKey != null) {
      await session.store!.setDownloadStatus(session.storeKey!, 'downloading');
    }
  }

  /// Stop the active session. Explicit-download partials stay on
  /// disk (resumable) unless [deleteFiles]. Streamed sessions
  /// hold only RAM (2.4.9) — stopping frees the window; any
  /// legacy streamed dir is still deleted here (2.4.3 rule,
  /// after streamed files accumulated to 48 GB).
  Future<void> stopSession({bool deleteFiles = false}) async {
    _sessionGeneration++;
    final TorrentSession? session = activeSession.value;
    _pollTimer?.cancel();
    _pollTimer = null;
    activeSession.value = null;
    if (session != null) {
      final bool streamedOnly =
          !session.isDownload &&
          (_store == null ||
              !_isExplicitDownload(_store!, session.result.infoHash));
      final bool delete = deleteFiles || streamedOnly;
      if (!delete) await _persistSession(session);
      await _enginePostQuiet(
        '/torrents/${session.result.infoHash}/remove',
        <String, dynamic>{'deleteFiles': delete},
      );
      if (delete) {
        try {
          await Directory(session.dirPath).delete(recursive: true);
        } catch (_) {}
      }
      // Registered download stopped (another torrent took over,
      // cancel): its Downloads card goes 'paused' (resumable), or
      // disappears entirely when files were deleted.
      if (session.isDownload &&
          session.store != null &&
          session.storeKey != null) {
        final SettingsStore store = session.store!;
        final String key = session.storeKey!;
        if (deleteFiles) {
          await store.removeDownloadRecord(key);
          await store.removeDownload(key);
        } else if (!session.progress.value.complete) {
          await store.setDownloadStatus(key, 'paused');
        }
      }
    }
    // NOTE: the session's progress notifier is deliberately NOT
    // disposed here — a widget may still hold a listener on it
    // until the next frame rebuilds after activeSession became
    // null. Dropping the reference lets it be collected.
  }

  // ------------------------------------------- Downloads-tab torrent cards

  /// Pause a registered torrent download from its Downloads card.
  Future<void> pauseTorrentDownload(String infoHash) async {
    final TorrentSession? session = activeSession.value;
    if (session != null &&
        session.result.infoHash.toLowerCase() == infoHash.toLowerCase()) {
      await pauseSession();
    }
  }

  /// Resume a torrent download from its Downloads card — live
  /// session when present, otherwise rebuilt from the store
  /// record (app restart / session was stopped). Failures land on
  /// the card as 'failed' with the reason.
  Future<void> resumeTorrentDownload(
    String infoHash,
    SettingsStore store,
  ) async {
    final TorrentSession? session = activeSession.value;
    if (session != null &&
        session.result.infoHash.toLowerCase() == infoHash.toLowerCase()) {
      if (session.progress.value.paused) await resumeSession();
      return;
    }
    final String key = storeKeyFor(infoHash);
    final Map<String, dynamic>? record = store.downloadRecordFor(key);
    if (record == null) return;
    final TorrentResult result = TorrentResult(
      source: record['source'] as String? ?? 'Torrent',
      title: record['torrentTitle'] as String? ?? 'Torrent',
      infoHash: infoHash,
      magnet: record['magnet'] as String? ?? 'magnet:?xt=urn:btih:$infoHash',
      torrentUrl: record['torrentUrl'] as String?,
      seeders: (record['seeders'] as num?)?.toInt() ?? 0,
      leechers: 0,
      downloads: 0,
      sizeBytes: (record['totalBytes'] as num?)?.toInt() ?? 0,
    );
    final int episode = (record['episode'] as num?)?.toInt() ?? 0;
    final TorrentDownloadMeta meta = TorrentDownloadMeta(
      animeTitle: record['title'] as String? ?? result.title,
      posterUrl: record['posterUrl'] as String?,
      episodeNumber: episode > 0 ? episode : null,
      animeId: record['animeId'] as String?,
      anilistId: (record['anilistId'] as num?)?.toInt(),
      seasonNumber: (record['season'] as num?)?.toInt(),
    );
    try {
      await startDownload(result, meta: meta, store: store);
    } on TorrentException {
      // Already marked failed with the reason by startDownload /
      // the watchdog; the card shows it.
    }
  }

  /// Delete a torrent download from its Downloads card: stops the
  /// session when active, deletes the kept file and the
  /// Downloads entry.
  Future<void> removeTorrentDownload(
    String infoHash,
    SettingsStore store,
  ) async {
    final TorrentSession? session = activeSession.value;
    if (session != null &&
        session.result.infoHash.toLowerCase() == infoHash.toLowerCase()) {
      await stopSession(deleteFiles: true);
      return;
    }
    await removeDownload(infoHash);
    final String key = storeKeyFor(infoHash);
    await store.removeDownloadRecord(key);
    await store.removeDownload(key);
  }

  // ------------------------------------------------------------ disk state

  /// Directory for [infoHash] WITHOUT creating it (read paths
  /// must not resurrect a deleted download's folder).
  Future<Directory> _existingDirFor(String infoHash) async {
    final Directory base = await _torrentsDir();
    return Directory('${base.path}/${_sanitize(infoHash)}');
  }

  Future<Map<String, dynamic>?> _readSessionJson(String infoHash) async {
    try {
      final Directory dir = await _existingDirFor(infoHash);
      final File f = File('${dir.path}/session.json');
      if (!await f.exists()) return null;
      final Object? decoded = jsonDecode(await f.readAsString());
      if (decoded is Map) return Map<String, dynamic>.from(decoded);
    } catch (_) {}
    return null;
  }

  /// Partial download on disk for [infoHash], if any. Prefers the
  /// engine-reported downloadedBytes persisted in session.json —
  /// on-disk file length lies when storage preallocates. Falls
  /// back to file length for pre-0.2.39 partials.
  Future<TorrentPartial?> partialFor(String infoHash) async {
    final TorrentSession? session = activeSession.value;
    if (session != null &&
        session.result.infoHash.toLowerCase() == infoHash.toLowerCase()) {
      // 2.4.9: a RAM-window stream holds no resumable partial.
      if (!session.isDownload && session.mode != 'download') return null;
      final TorrentProgress p = session.progress.value;
      if (p.complete || p.downloadedBytes <= 0) return null;
      return TorrentPartial(
        infoHash: infoHash,
        fileName: session.fileName,
        fileSize: session.fileSize,
        downloadedBytes: p.downloadedBytes,
      );
    }
    final Map<String, dynamic>? saved = await _readSessionJson(infoHash);
    if (saved == null) return null;
    final String fileName = (saved['fileName'] as String?) ?? '';
    final int fileSize = (saved['fileSize'] as num?)?.toInt() ?? 0;
    if (fileName.isEmpty || fileSize <= 0) return null;
    if (saved['complete'] == true) return null;
    int downloaded = (saved['downloadedBytes'] as num?)?.toInt() ?? 0;
    if (downloaded <= 0) {
      final Directory dir = await _existingDirFor(infoHash);
      final File f = File('${dir.path}/$fileName');
      if (await f.exists()) downloaded = await f.length();
    }
    if (downloaded <= 0 || downloaded >= fileSize) return null;
    return TorrentPartial(
      infoHash: infoHash,
      fileName: fileName,
      fileSize: fileSize,
      downloadedBytes: downloaded,
    );
  }

  /// True when the torrent's video file is fully on disk.
  Future<bool> isDownloaded(String infoHash) async {
    final TorrentSession? session = activeSession.value;
    if (session != null &&
        session.result.infoHash.toLowerCase() == infoHash.toLowerCase()) {
      // 2.4.9: complete in RAM is not downloaded to storage.
      if (!session.isDownload && session.mode != 'download') return false;
      return session.isComplete;
    }
    final Map<String, dynamic>? saved = await _readSessionJson(infoHash);
    if (saved == null) return false;
    final String fileName = (saved['fileName'] as String?) ?? '';
    final int fileSize = (saved['fileSize'] as num?)?.toInt() ?? 0;
    if (fileName.isEmpty || fileSize <= 0) return false;
    final Directory dir = await _existingDirFor(infoHash);
    final File f = File('${dir.path}/$fileName');
    if (!await f.exists()) return false;
    // 0.2.39 sessions persist the engine's complete flag — trust
    // it either way (preallocated length lies).
    if (saved.containsKey('complete')) return saved['complete'] == true;
    // Pre-0.2.39 sessions have no flag: full length = complete
    // (the old engine never preallocated).
    return await f.length() >= fileSize;
  }

  /// file:// URL of the downloaded video, for offline play.
  /// Only a COMPLETE explicit Download qualifies — a partial
  /// file has holes and must stream through the engine instead.
  Future<String?> localFileUrl(String infoHash) async {
    final Map<String, dynamic>? saved = await _readSessionJson(infoHash);
    final String fileName = (saved?['fileName'] as String?) ?? '';
    if (fileName.isEmpty) return null;
    final Directory dir = await _existingDirFor(infoHash);
    final File f = File('${dir.path}/$fileName');
    if (!await f.exists()) return null;
    // Persisted complete flag is authoritative (preallocated
    // length lies); legacy sessions without it use full length.
    if (saved!.containsKey('complete')) {
      if (saved['complete'] != true) return null;
    } else {
      final int fileSize = (saved['fileSize'] as num?)?.toInt() ?? 0;
      if (fileSize <= 0 || await f.length() < fileSize) return null;
    }
    return f.uri.toString();
  }

  /// True when [infoHash] has a Downloads store record (explicit
  /// Download — keep, any status). Case-insensitive: dir names
  /// keep the source's hash casing while record keys may differ,
  /// and a mismatch must never delete a kept download.
  bool _isExplicitDownload(SettingsStore store, String infoHash) {
    final String want = storeKeyFor(infoHash).toLowerCase();
    return store.downloadRecords.keys.any(
      (String k) => k.toLowerCase() == want,
    );
  }

  Future<Directory> _torrentsBaseDir() async {
    if (_baseDirOverride != null) {
      return Directory('${_baseDirOverride.path}/downloads/torrents');
    }
    final Directory docs = await getApplicationDocumentsDirectory();
    return Directory('${docs.path}/downloads/torrents');
  }

  Future<int> _entityBytes(FileSystemEntity e) async {
    int bytes = 0;
    try {
      if (e is File) {
        bytes += await e.length();
      } else if (e is Directory) {
        await for (final FileSystemEntity f in e.list(recursive: true)) {
          if (f is File) {
            try {
              bytes += await f.length();
            } catch (_) {}
          }
        }
      }
    } catch (_) {}
    return bytes;
  }

  /// Streamed torrent cache currently on disk (dirs with no
  /// Downloads record + stray files), for the Settings storage
  /// row. Includes the live session's dir. Never throws.
  Future<int> streamCacheSizeBytes(SettingsStore store) async {
    int total = 0;
    try {
      final Directory base = await _torrentsBaseDir();
      if (!await base.exists()) return 0;
      await for (final FileSystemEntity e in base.list()) {
        if (e is Directory) {
          final String hash = e.path.split(Platform.pathSeparator).last;
          if (_isExplicitDownload(store, hash)) continue;
        }
        total += await _entityBytes(e);
      }
    } catch (_) {}
    return total;
  }

  /// Delete streamed-only torrent files (0.2.40, user request:
  /// "jab app close hoga tab wo automatic delete hojaye" +
  /// "Stream wali delete ho, Download wali rahe"; 2.4.3 after
  /// 48 GB accumulated — see [stopSession]).
  ///
  /// A torrent dir under `downloads/torrents/<infoHash>/` is a
  /// streamed temp when it has NO Downloads store record — i.e.
  /// it was only ever played (stream-while-downloading), never
  /// saved with the Download button. Registered downloads
  /// (downloading / paused / downloaded / failed — any record)
  /// are always kept, whatever their status. Stray files sitting
  /// directly in the torrents dir are junk and go too.
  ///
  /// Runs on app launch (main.dart — this is also the one-time
  /// cleanup that frees already-accumulated cache), best-effort
  /// on detach (AppShell), and from Settings → Clear cache.
  /// Returns the bytes freed; records it in the store (Downloads
  /// storage summary) when > 0. Never throws.
  Future<int> purgeStreamCache(SettingsStore store) async {
    _store = store;
    // 2.4.5: prefetched files are streamed cache — purge drops
    // the prefetch too (launch/detach = app close; Settings
    // clear-cache likewise). Pending prefetches abort.
    _prefetchGeneration++;
    _prefetchTimer?.cancel();
    _prefetchTimer = null;
    prefetchSession.value = null;
    int freed = 0;
    try {
      final Directory base = await _torrentsBaseDir();
      if (!await base.exists()) return 0;
      final String? activeHash = activeSession.value?.result.infoHash
          .toLowerCase();
      await for (final FileSystemEntity e in base.list()) {
        if (e is Directory) {
          final String hash = e.path.split(Platform.pathSeparator).last;
          if (activeHash != null && hash.toLowerCase() == activeHash) {
            continue; // live session — never delete under the player
          }
          if (_isExplicitDownload(store, hash)) {
            continue; // explicit Download — keep, any status
          }
          final int bytes = await _entityBytes(e);
          if (_enginePort != null) {
            // Engine is up (detached path): drop the torrent there
            // too. Never starts the engine just to purge.
            await _enginePostQuiet('/torrents/$hash/remove', <String, dynamic>{
              'deleteFiles': true,
            });
          }
          try {
            await e.delete(recursive: true);
            freed += bytes;
          } catch (_) {}
        } else if (e is File) {
          // Stray file in the torrents root — not a download
          // (those live in per-hash dirs), so it is junk.
          final int bytes = await _entityBytes(e);
          try {
            await e.delete();
            freed += bytes;
          } catch (_) {}
        }
      }
    } catch (_) {
      // Purge is best-effort — never break launch or teardown.
    }
    if (freed > 0) {
      try {
        await store.setLastStreamPurge(freed);
      } catch (_) {}
    }
    return freed;
  }

  /// Enforce [streamCacheCapBytes] on streamed cache left on
  /// disk: evict oldest (by dir mtime) streamed dirs until under
  /// the cap. The live session and explicit Downloads are never
  /// touched. Backstop for any path that leaves streamed files
  /// behind; called when a new session begins. Never throws.
  Future<int> enforceStreamCacheCap(
    SettingsStore store, {
    int capBytes = streamCacheCapBytes,
  }) async {
    int freed = 0;
    try {
      final Directory base = await _torrentsBaseDir();
      if (!await base.exists()) return 0;
      final String? activeHash = activeSession.value?.result.infoHash
          .toLowerCase();
      final String? prefetchHash = prefetchSession.value?.result.infoHash
          .toLowerCase();
      final List<(Directory, int, DateTime)> dirs =
          <(Directory, int, DateTime)>[];
      int total = 0;
      await for (final FileSystemEntity e in base.list()) {
        if (e is! Directory) continue;
        final String hash = e.path.split(Platform.pathSeparator).last;
        if (activeHash != null && hash.toLowerCase() == activeHash) {
          continue;
        }
        if (_isExplicitDownload(store, hash)) continue;
        final int bytes = await _entityBytes(e);
        if (prefetchHash != null && hash.toLowerCase() == prefetchHash) {
          // 2.4.5: prefetch counts toward the cap but is never
          // evicted out from under the engine.
          total += bytes;
          continue;
        }
        DateTime modified;
        try {
          modified = (await e.stat()).modified;
        } catch (_) {
          modified = DateTime.fromMillisecondsSinceEpoch(0);
        }
        dirs.add((e, bytes, modified));
        total += bytes;
      }
      if (total <= capBytes) return 0;
      dirs.sort((a, b) => a.$3.compareTo(b.$3)); // oldest first
      for (final (Directory dir, int bytes, DateTime _) in dirs) {
        if (total <= capBytes) break;
        try {
          await dir.delete(recursive: true);
          total -= bytes;
          freed += bytes;
        } catch (_) {}
      }
    } catch (_) {}
    return freed;
  }

  /// Delete a downloaded/partial torrent's files from disk.
  Future<void> removeDownload(String infoHash) async {
    if (prefetchSession.value?.result.infoHash.toLowerCase() ==
        infoHash.toLowerCase()) {
      await dropPrefetch();
    }
    final TorrentSession? session = activeSession.value;
    if (session != null &&
        session.result.infoHash.toLowerCase() == infoHash.toLowerCase()) {
      await stopSession(deleteFiles: true);
      return;
    }
    await _enginePostQuiet('/torrents/$infoHash/remove', <String, dynamic>{
      'deleteFiles': true,
    });
    final Directory dir = await _dirFor(infoHash);
    try {
      await dir.delete(recursive: true);
    } catch (_) {}
  }

  void dispose() {
    _pollTimer?.cancel();
    unawaited(dropPrefetch());
    unawaited(stopSession());
    if (_enginePort != null) {
      unawaited(_channel.invokeMethod<void>('stop').catchError((_) {}));
    }
    _client.close();
  }
}
