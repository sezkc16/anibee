import 'dart:convert';
import 'dart:io';

import 'package:anibee/services/torrent_search.dart';
import 'package:anibee/services/torrent_service.dart';
import 'package:anibee/settings_store.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:shared_preferences/shared_preferences.dart';

/// 0.2.39: torrent service over the Go engine (anacrolix/torrent,
/// gomobile-bound). The engine itself is faked here with a loopback
/// HTTP server implementing the exact contract (see engine/);
/// these tests prove the Dart side: add → buffered-head gate →
/// stream URL, honest zero-peer failure, pause/resume/remove
/// endpoint calls, Downloads-card registration/completion, and
/// partial-download bookkeeping. Real peer connection is proven
/// by the engine's own swarm test + the phone test — never here.
void main() {
  TestWidgetsFlutterBinding.ensureInitialized();
  // flutter_test mocks HttpClient (400 for everything); the fake
  // engine tests need a real loopback client.
  HttpOverrides.global = _RealHttpOverrides();

  setUpAll(() {
    SharedPreferences.setMockInitialValues(<String, Object>{});
    TestDefaultBinaryMessengerBinding.instance.defaultBinaryMessenger
        .setMockMethodCallHandler(
          const MethodChannel('plugins.it_nomads.com/flutter_secure_storage'),
          (MethodCall call) async => null,
        );
  });

  late Directory tmp;

  setUp(() async {
    tmp = await Directory.systemTemp.createTemp('torrent_service_test');
    addTearDown(() async {
      try {
        await tmp.delete(recursive: true);
      } catch (_) {}
    });
  });

  TorrentResult resultFor(String hash) => TorrentResult(
    source: 'Nyaa',
    title: '[Test] Movie 2160p',
    infoHash: hash,
    magnet: 'magnet:?xt=urn:btih:$hash',
    seeders: 59,
    leechers: 3,
    downloads: 100,
    sizeBytes: 20000000,
  );

  group('partial downloads on disk', () {
    late TorrentService service;

    setUp(() {
      service = TorrentService(baseDirOverride: tmp);
      addTearDown(service.dispose);
    });

    Future<void> writePartial({
      required String hash,
      required String fileName,
      required int fileSize,
      required int have,
      int? persistedBytes,
      bool? complete,
    }) async {
      final Directory dir = Directory('${tmp.path}/downloads/torrents/$hash');
      await dir.create(recursive: true);
      await File('${dir.path}/session.json').writeAsString(
        jsonEncode(<String, dynamic>{
          'infoHash': hash,
          'title': 'Test',
          'source': 'Nyaa',
          'fileName': fileName,
          'fileSize': fileSize,
          'downloadedBytes': ?persistedBytes,
          'complete': ?complete,
        }),
      );
      await File('${dir.path}/$fileName')
          .writeAsBytes(List<int>.filled(have, 0));
    }

    test('partialFor reads the session file + on-disk bytes', () async {
      await writePartial(
        hash: 'abc123',
        fileName: 'episode.mkv',
        fileSize: 1000,
        have: 420,
      );
      final TorrentPartial? p = await service.partialFor('abc123');
      expect(p, isNotNull);
      expect(p!.fileName, 'episode.mkv');
      expect(p.fileSize, 1000);
      expect(p.downloadedBytes, 420);
      expect(p.fraction, closeTo(0.42, 0.001));
      expect(await service.isDownloaded('abc123'), isFalse);
    });

    test('partialFor prefers persisted engine bytes over preallocated '
        'file length (0.2.39)', () async {
      // Go engine storage may preallocate: file length == full
      // size while only 420 bytes are really downloaded.
      await writePartial(
        hash: 'prealloc',
        fileName: 'movie.mkv',
        fileSize: 1000,
        have: 1000,
        persistedBytes: 420,
        complete: false,
      );
      final TorrentPartial? p = await service.partialFor('prealloc');
      expect(p, isNotNull);
      expect(p!.downloadedBytes, 420);
      expect(await service.isDownloaded('prealloc'), isFalse);
    });

    test('isDownloaded is true only when the file is complete', () async {
      await writePartial(
        hash: 'def456',
        fileName: 'movie.mp4',
        fileSize: 100,
        have: 100,
      );
      expect(await service.isDownloaded('def456'), isTrue);
      final String? url = await service.localFileUrl('def456');
      expect(url, startsWith('file://'));
      expect(url, endsWith('movie.mp4'));
    });

    test('isDownloaded trusts the persisted complete flag', () async {
      await writePartial(
        hash: 'done42',
        fileName: 'movie.mkv',
        fileSize: 1000,
        have: 1000,
        persistedBytes: 1000,
        complete: true,
      );
      expect(await service.isDownloaded('done42'), isTrue);
      expect(await service.partialFor('done42'), isNull);
    });

    test('partialFor is null without a session file', () async {
      expect(await service.partialFor('nope'), isNull);
      expect(await service.isDownloaded('nope'), isFalse);
      expect(await service.localFileUrl('nope'), isNull);
    });

    test('removeTorrentDownload deletes files + Downloads entry', () async {
      await writePartial(
        hash: 'feed42',
        fileName: 'movie.mkv',
        fileSize: 2000,
        have: 2000,
      );
      final SettingsStore store = await SettingsStore.load();
      final String key = TorrentService.storeKeyFor('feed42');
      expect(key, 'torrent:feed42');
      await store.setDownloadRecord(key, <String, dynamic>{
        'kind': 'torrent',
        'title': 'Test Movie',
        'infoHash': 'feed42',
      });
      await store.setDownloadStatus(key, 'downloaded');
      await service.removeTorrentDownload('feed42', store);
      expect(store.downloadStatus.containsKey(key), isFalse);
      expect(store.downloadRecordFor(key), isNull);
      expect(
        await Directory('${tmp.path}/downloads/torrents/feed42').exists(),
        isFalse,
      );
    });

    test('removeDownload deletes the directory', () async {
      await writePartial(
        hash: 'abc123',
        fileName: 'episode.mkv',
        fileSize: 1000,
        have: 420,
      );
      await service.removeDownload('abc123');
      expect(await service.partialFor('abc123'), isNull);
      expect(
        await Directory('${tmp.path}/downloads/torrents/abc123').exists(),
        isFalse,
      );
    });
  });

  group('TorrentProgress labels', () {
    test('percent + speed labels', () {
      const TorrentProgress p = TorrentProgress(
        fraction: 0.424,
        downloadedBytes: 424,
        totalBytes: 1000,
        speedBytesPerSec: 1536,
        peers: 8,
        paused: false,
        complete: false,
      );
      expect(p.percentLabel, '42%');
      expect(p.speedLabel, '2 KB/s');
      const TorrentProgress fast = TorrentProgress(
        fraction: 0.5,
        downloadedBytes: 500,
        totalBytes: 1000,
        speedBytesPerSec: 2.5 * 1024 * 1024,
        peers: 3,
        paused: false,
        complete: false,
      );
      expect(fast.speedLabel, '2.5 MB/s');
      const TorrentProgress idle = TorrentProgress(
        fraction: 0,
        downloadedBytes: 0,
        totalBytes: 1000,
        speedBytesPerSec: 0,
        peers: 0,
        paused: false,
        complete: false,
      );
      expect(idle.speedLabel, '0 KB/s');
    });

    test('seeders vs leechers split (0.2.41)', () {
      const TorrentProgress p = TorrentProgress(
        fraction: 0.1,
        downloadedBytes: 100,
        totalBytes: 1000,
        speedBytesPerSec: 2800,
        peers: 22,
        seedersConnected: 1,
        paused: false,
        complete: false,
      );
      // The user's case: 22 peers connected at 2.8 KB/s — 1 seeder
      // doing the uploading, 21 leechers. The split makes that
      // visible instead of hiding it behind "22 peers".
      expect(p.seedersConnected, 1);
      expect(p.leechersConnected, 21);
      expect(p.speedLabel, '3 KB/s');
    });
  });

  group('Go engine contract (fake engine)', () {
    late FakeEngine engine;
    late TorrentService service;

    setUp(() async {
      engine = await FakeEngine.start();
      service = TorrentService(
        baseDirOverride: tmp,
        engineStarter: (_) async => engine.port,
        zeroPeerTimeout: const Duration(seconds: 2),
        bufferTimeout: const Duration(seconds: 5),
      );
      addTearDown(() async {
        service.dispose();
        await engine.close();
      });
    });

    test('startStreaming adds, waits for the buffered head, and '
        'exposes the engine stream URL', () async {
      engine.status = <String, dynamic>{
        'fraction': 0.6,
        'downloadedBytes': 12000000,
        'totalBytes': 20000000,
        'speedBps': 12582912,
        'peersConnected': 31,
        'peersFound': 44,
        'complete': false,
        'paused': false,
        'headBytes': 12000000,
        'hasMetadata': true,
      };
      final List<String> lines = <String>[];
      final TorrentSession session = await service.startStreaming(
        resultFor('aaaa1111'),
        onStatus: lines.add,
      );
      expect(session.fileName, 'movie.mkv');
      expect(session.fileSize, 20000000);
      expect(
        service.streamUrlFor(session),
        'http://127.0.0.1:${engine.port}/stream/aaaa1111',
      );
      expect(engine.calls, contains('POST /torrents'));
      final Map<String, dynamic> addBody = engine.bodies['POST /torrents']!;
      expect(addBody['magnet'], 'magnet:?xt=urn:btih:aaaa1111');
      expect(addBody['downloadDir'], endsWith('/downloads/torrents/aaaa1111'));
      expect(
        (addBody['extraTrackers'] as List).length,
        TorrentService.extraHttpTrackers.length,
      );
      expect(service.activeSession.value, same(session));
      await service.stopSession();
      expect(service.activeSession.value, isNull);
      expect(engine.calls, contains('POST /torrents/aaaa1111/remove'));
      expect(
        engine.bodies['POST /torrents/aaaa1111/remove']!['deleteFiles'],
        // 2.4.3: streamed-only files delete at session end —
        // keeping them until cold launch accumulated 48 GB.
        isTrue,
      );
    });

    test('stream session writes nothing to storage (2.4.9)', () async {
      engine.status = <String, dynamic>{
        'fraction': 0.6,
        'downloadedBytes': 12000000,
        'everDownloadedBytes': 12000000,
        'memoryBytes': 12000000,
        'storage': 'memory',
        'totalBytes': 20000000,
        'speedBps': 12582912,
        'peersConnected': 31,
        'peersFound': 44,
        'complete': false,
        'paused': false,
        'headBytes': 12000000,
        'hasMetadata': true,
      };
      final TorrentResult result = TorrentResult(
        source: 'Nyaa',
        title: '[Test] Movie 2160p',
        infoHash: 'eeee5555',
        magnet: 'magnet:?xt=urn:btih:eeee5555',
        torrentUrl: 'http://127.0.0.1:${engine.port}/file.torrent',
        seeders: 59,
        leechers: 3,
        downloads: 100,
        sizeBytes: 20000000,
      );
      final TorrentSession session = await service.startStreaming(result);
      // .torrent went inline as bytes; no magnet, no files.
      final Map<String, dynamic> addBody = engine.bodies['POST /torrents']!;
      expect(addBody['torrentBytes'], isNotNull);
      expect(addBody.containsKey('magnet'), isFalse);
      expect(addBody['mode'], 'stream');
      final Directory dir = Directory(
        '${tmp.path}/downloads/torrents/eeee5555',
      );
      expect(
        await dir.exists(),
        isFalse,
        reason: 'stream session must not create its storage dir',
      );
      expect(session.progress.value.storageKind, 'memory');
      expect(service.memoryCacheBytes, 12000000);
      // RAM-held stream is not a disk partial/download.
      expect(await service.partialFor('eeee5555'), isNull);
      expect(await service.isDownloaded('eeee5555'), isFalse);
      expect(await service.localFileUrl('eeee5555'), isNull);
      await service.stopSession();
      expect(await dir.exists(), isFalse);
    });

    test('memory pressure forwards to the engine (2.4.9)', () async {
      engine.status = <String, dynamic>{
        'fraction': 0.6,
        'downloadedBytes': 12000000,
        'totalBytes': 20000000,
        'speedBps': 1000000,
        'peersConnected': 5,
        'peersFound': 9,
        'complete': false,
        'paused': false,
        'headBytes': 12000000,
        'hasMetadata': true,
      };
      await service.startStreaming(resultFor('ffff6666'));
      await service.handleMemoryPressure();
      expect(engine.calls, contains('POST /memory-pressure'));
    });

    test('zero peers fails honestly, never a dead stream', () async {
      engine.status = <String, dynamic>{
        'fraction': 0,
        'downloadedBytes': 0,
        'totalBytes': 20000000,
        'speedBps': 0,
        'peersConnected': 0,
        'peersFound': 0,
        'complete': false,
        'paused': false,
        'headBytes': 0,
        'hasMetadata': true,
      };
      await expectLater(
        service.startStreaming(resultFor('bbbb2222')),
        throwsA(
          isA<TorrentException>().having(
            (TorrentException e) => e.message,
            'message',
            contains('No peers found'),
          ),
        ),
      );
      expect(service.activeSession.value, isNull);
    });

    test('pause / resume hit the engine endpoints', () async {
      engine.status = <String, dynamic>{
        'fraction': 0.6,
        'downloadedBytes': 12000000,
        'totalBytes': 20000000,
        'speedBps': 1000000,
        'peersConnected': 5,
        'peersFound': 9,
        'complete': false,
        'paused': false,
        'headBytes': 12000000,
        'hasMetadata': true,
      };
      final TorrentSession session = await service.startStreaming(
        resultFor('cccc3333'),
      );
      await service.pauseSession();
      expect(session.progress.value.paused, isTrue);
      expect(engine.calls, contains('POST /torrents/cccc3333/pause'));
      await service.resumeSession();
      expect(session.progress.value.paused, isFalse);
      expect(engine.calls, contains('POST /torrents/cccc3333/resume'));
      expect(
        engine.bodies['POST /torrents/cccc3333/resume']!['magnet'],
        'magnet:?xt=urn:btih:cccc3333',
      );
    });

    test('startDownload registers the card and completion marks it '
        'downloaded + clears the session', () async {
      engine.status = <String, dynamic>{
        'fraction': 0.5,
        'downloadedBytes': 10000000,
        'totalBytes': 20000000,
        'speedBps': 5000000,
        'peersConnected': 12,
        'peersFound': 20,
        'complete': false,
        'paused': false,
        'headBytes': 10000000,
        'hasMetadata': true,
      };
      final SettingsStore store = await SettingsStore.load();
      final TorrentSession session = await service.startDownload(
        resultFor('dddd4444'),
        meta: const TorrentDownloadMeta(
          animeTitle: 'Spirited Away',
          episodeNumber: null,
        ),
        store: store,
      );
      final String key = TorrentService.storeKeyFor('dddd4444');
      expect(store.downloadStatus[key], 'downloading');
      expect(store.downloadRecordFor(key)?['kind'], 'torrent');
      expect(store.downloadRecordFor(key)?['title'], 'Spirited Away');

      engine.status = <String, dynamic>{
        ...engine.status,
        'fraction': 1.0,
        'downloadedBytes': 20000000,
        'speedBps': 0,
        'complete': true,
        'headBytes': 20000000,
      };
      // Poll loop runs every 500 ms; wait for completion to land.
      for (int i = 0; i < 40; i++) {
        if (store.downloadStatus[key] == 'downloaded') break;
        await Future<void>.delayed(const Duration(milliseconds: 100));
      }
      expect(store.downloadStatus[key], 'downloaded');
      expect(service.activeSession.value, isNull);
      expect(session.isComplete, isTrue);
      // File kept: engine remove with deleteFiles false.
      expect(
        engine.bodies['POST /torrents/dddd4444/remove']?['deleteFiles'],
        isFalse,
      );
    });
  });
  group('2.4.4 head readiness (buffering gate)', () {
    test('2 MiB contiguous head starts playback', () {
      expect(
        TorrentService.headReady(
          headBytes: 2 * 1024 * 1024,
          downloadedBytes: 3 * 1024 * 1024,
          fileSize: 3 * 1024 * 1024 * 1024,
        ),
        isTrue,
      );
    });

    test('scattered download with a short head is NOT ready', () {
      // 2.4.6: the 2.4.4 escape hatch (14% downloaded, short
      // head) opened the player onto an immediate frontier
      // stall. Stream mode fetches head-first sequentially now,
      // so playback waits for the contiguous head: fetched data
      // plays, then it buffers — never corrupt, never jump.
      expect(
        TorrentService.headReady(
          headBytes: 512 * 1024,
          downloadedBytes: 400 * 1024 * 1024,
          fileSize: 3 * 1024 * 1024 * 1024,
        ),
        isFalse,
      );
    });

    test('nothing downloaded yet is not ready', () {
      expect(
        TorrentService.headReady(
          headBytes: 0,
          downloadedBytes: 0,
          fileSize: 1000000000,
        ),
        isFalse,
      );
      // Plenty downloaded but first piece missing: not ready —
      // the player would have nothing to open.
      expect(
        TorrentService.headReady(
          headBytes: 0,
          downloadedBytes: 500 * 1024 * 1024,
          fileSize: 1000000000,
        ),
        isFalse,
      );
    });

    test('small file: whole file is the target', () {
      expect(
        TorrentService.headReady(
          headBytes: 1000000,
          downloadedBytes: 1000000,
          fileSize: 1000000,
        ),
        isTrue,
      );
    });
  });

  group('2.4.6 stall detection + buffering state', () {
    TorrentProgress progress({
      double fraction = 0.04,
      double speed = 0,
      int peers = 0,
      int seeders = 0,
      bool complete = false,
      int everDownloadedBytes = 0,
      bool windowReady = false,
    }) {
      return TorrentProgress(
        fraction: fraction,
        downloadedBytes: (fraction * 1000000000).round(),
        totalBytes: 1000000000,
        speedBytesPerSec: speed,
        peers: peers,
        seedersConnected: seeders,
        paused: false,
        complete: complete,
        everDownloadedBytes: everDownloadedBytes,
        windowReady: windowReady,
      );
    }

    test('no progress for the stall limit is a dead swarm', () {
      // [DB] Two Heroes: 4% · 0 KB/s · 0 seeders · 0 leechers.
      expect(
        TorrentService.stallDetected(
          sinceLastProgress: const Duration(seconds: 31),
          elapsed: const Duration(seconds: 31),
        ),
        isTrue,
      );
      // Still inside the window: keep waiting.
      expect(
        TorrentService.stallDetected(
          sinceLastProgress: const Duration(seconds: 29),
          elapsed: const Duration(seconds: 60),
        ),
        isFalse,
      );
      // Slow but progressing never stalls.
      expect(
        TorrentService.stallDetected(
          sinceLastProgress: const Duration(seconds: 2),
          elapsed: const Duration(minutes: 5),
        ),
        isFalse,
      );
    });

    test('playback stall needs no seeders, no speed, 45 s buffering', () {
      expect(
        TorrentService.playbackStalled(
          progress: progress(),
          bufferingFor: const Duration(seconds: 46),
        ),
        isTrue,
      );
      expect(
        TorrentService.playbackStalled(
          progress: progress(),
          bufferingFor: const Duration(seconds: 44),
        ),
        isFalse,
      );
      // Seeders connected: buffering is honest, keep waiting.
      expect(
        TorrentService.playbackStalled(
          progress: progress(peers: 5, seeders: 3),
          bufferingFor: const Duration(minutes: 3),
        ),
        isFalse,
      );
      // Data still arriving: keep waiting.
      expect(
        TorrentService.playbackStalled(
          progress: progress(speed: 50000),
          bufferingFor: const Duration(minutes: 3),
        ),
        isFalse,
      );
    });

    test('premature EOF only when the file is not downloaded', () {
      expect(TorrentService.prematureEof(progress()), isTrue);
      expect(
        TorrentService.prematureEof(progress(fraction: 1, complete: true)),
        isFalse,
      );
      expect(TorrentService.prematureEof(null), isFalse);
      // 2.4.9 RAM window: at the real ending only the window is
      // held (fraction low) but ~100% passed through it — not
      // premature. The jump-to-ending case (4% ever) still is.
      expect(
        TorrentService.prematureEof(
          progress(fraction: 0.1, everDownloadedBytes: 999000000),
        ),
        isFalse,
      );
      expect(
        TorrentService.prematureEof(
          progress(fraction: 0.04, everDownloadedBytes: 40000000),
        ),
        isTrue,
      );
    });

    test('torrent load error recovers, never generic error (2.4.11)', () {
      // Princess Mononoke video: healthy swarm (33 seeders,
      // 14.7 MB/s), seek error reset position + dropped tracks.
      // Reopen at last known position; do not show load error.
      final TorrentProgress healthy = progress(
        peers: 40,
        seeders: 33,
        speed: 14700000,
      );
      expect(
        TorrentService.torrentErrorAction(healthy, recoveryAttempts: 0),
        TorrentErrorAction.recover,
      );
      expect(
        TorrentService.torrentErrorAction(healthy, recoveryAttempts: 2),
        TorrentErrorAction.recover,
      );
      // Attempts exhausted on a healthy swarm: manual Retry.
      expect(
        TorrentService.torrentErrorAction(healthy, recoveryAttempts: 3),
        TorrentErrorAction.showError,
      );
      // Dead swarm: reopen first (honest no-seeders buffering),
      // switch torrents only after recoveries are exhausted.
      expect(
        TorrentService.torrentErrorAction(progress(), recoveryAttempts: 0),
        TorrentErrorAction.recover,
      );
      expect(
        TorrentService.torrentErrorAction(progress(), recoveryAttempts: 3),
        TorrentErrorAction.switchTorrent,
      );
      // Complete file / no session: genuine load failure.
      expect(
        TorrentService.torrentErrorAction(
          progress(fraction: 1, complete: true),
          recoveryAttempts: 0,
        ),
        TorrentErrorAction.showError,
      );
      expect(
        TorrentService.torrentErrorAction(null, recoveryAttempts: 0),
        TorrentErrorAction.showError,
      );
    });

    test('percent label never runs backwards as RAM evicts (2.4.9)', () {
      final TorrentProgress p = progress(
        fraction: 0.1,
        everDownloadedBytes: 800000000,
      );
      expect(p.percentLabel, '80%');
      expect(p.displayFraction, 0.8);
    });

    test('window-ready prefetch is never dead (2.4.9)', () {
      final TorrentSession session = TorrentSession(
        result: resultFor('prefetchdead'),
        dirPath: tmp.path,
        fileName: 'episode.mkv',
        fileSize: 1000000000,
      );
      final DateTime now = DateTime.now();
      session.startedAt = now.subtract(const Duration(minutes: 5));
      session.lastBytesAt = now.subtract(const Duration(minutes: 5));
      // No progress + window not ready = dead swarm.
      expect(TorrentService.prefetchDead(session, now), isTrue);
      // Window full in RAM: stops downloading by design.
      session.progress.value = progress(windowReady: true);
      expect(TorrentService.prefetchDead(session, now), isFalse);
    });

    test('buffering label says no seeders plainly, with numbers', () {
      final String dead = TorrentService.bufferingLabel(progress());
      expect(dead, contains('No seeders — waiting for peers…'));
      expect(dead, contains('0 seeders · 0 leechers'));
      expect(dead, contains('0 KB/s'));
      expect(dead, contains('4% downloaded'));

      final String alive = TorrentService.bufferingLabel(
        progress(fraction: 0.5, speed: 2 * 1024 * 1024, peers: 9, seeders: 7),
      );
      expect(alive, contains('Buffering…'));
      expect(alive, contains('7 seeders'));
      expect(alive, contains('2.0 MB/s'));
      expect(alive, contains('50% downloaded'));
    });
  });
}

/// Loopback stand-in for the Go engine's HTTP API.
class FakeEngine {
  FakeEngine._(this._server);

  final HttpServer _server;
  final List<String> calls = <String>[];
  final Map<String, Map<String, dynamic>> bodies =
      <String, Map<String, dynamic>>{};
  Map<String, dynamic> status = <String, dynamic>{};

  int get port => _server.port;

  static Future<FakeEngine> start() async {
    final HttpServer server = await HttpServer.bind(
      InternetAddress.loopbackIPv4,
      0,
    );
    final FakeEngine engine = FakeEngine._(server);
    server.listen(engine._handle);
    return engine;
  }

  Future<void> close() => _server.close(force: true);

  Future<void> _handle(HttpRequest req) async {
    final String key = '${req.method} ${req.uri.path}';
    calls.add(key);
    final String bodyText = await utf8.decoder.bind(req).join();
    if (bodyText.isNotEmpty) {
      try {
        bodies[key] = Map<String, dynamic>.from(jsonDecode(bodyText) as Map);
      } catch (_) {}
    }
    if (key == 'GET /file.torrent') {
      req.response.add(<int>[1, 2, 3, 4, 5]);
      await req.response.close();
      return;
    }
    req.response.headers.contentType = ContentType.json;
    if (key == 'POST /torrents') {
      final String magnet = bodies[key]?['magnet'] as String? ?? '';
      // 2.4.9: .torrent sent inline as bytes, no magnet — the
      // hash rides in downloadDir's last segment.
      final String hash = magnet.isNotEmpty
          ? magnet.split('btih:').last
          : (bodies[key]?['downloadDir'] as String? ?? '').split('/').last;
      req.response.write(
        jsonEncode(<String, dynamic>{
          'infoHash': hash,
          'name': '[Test] Movie 2160p',
          'fileName': 'movie.mkv',
          'fileSize': 20000000,
          'files': <Map<String, dynamic>>[
            <String, dynamic>{'path': 'movie.mkv', 'length': 20000000},
          ],
        }),
      );
    } else if (req.uri.path.endsWith('/status')) {
      req.response.write(jsonEncode(status));
    } else {
      req.response.write(jsonEncode(<String, dynamic>{'ok': true}));
    }
    await req.response.close();
  }
}

class _RealHttpOverrides extends HttpOverrides {}
