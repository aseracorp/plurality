import 'dart:async';

import 'package:flutter_test/flutter_test.dart';
import 'package:http/http.dart' as http;
import 'package:shared_preferences/shared_preferences.dart';

import 'package:plurality/api/MCP.dart';
import 'package:plurality/api/client_outbox.dart';
import 'package:plurality/api/device_channel.dart';
import 'package:plurality/auth/auth-service.dart';
import 'package:plurality/utils/types.dart';

/// P4 + the durable half of P1, on the device-channel side.
///
/// P4 — a long device call must be visible, not silent. Production
/// 2026-12-07 (conversation e4e93ea594c801b3): the app's foreground shell bound
/// is 60s and the server's stall watchdog is 90s, so a 55s command emitted
/// NOTHING between dispatch and result. The user watched an idle app while its
/// machine was busy, and the agent read the silence as a dead device. The server
/// sends `device_tool_heartbeat` while it waits; the app answers with the call's
/// elapsed time plus what the device is doing.
///
/// P1 — a result POST that exhausts its retries must be persisted. The
/// in-memory copy dies with the app, and the server keeps waiting on those
/// bytes: it synthesizes "Client did not respond", arms the device-unresponsive
/// memo, and every later device call in the thread fast-fails.
void main() {
  TestWidgetsFlutterBinding.ensureInitialized();

  setUpAll(() async {
    // Mock first: AuthService.setServerUrl writes through
    // SharedPreferences.getInstance, which has no platform implementation in a
    // test VM unless the mock values are already installed.
    SharedPreferences.setMockInitialValues({});
    await AuthService.setServerUrl('http://127.0.0.1:9');
  });

  Map<String, dynamic> heartbeat(String requestId) => <String, dynamic>{
        'type': 'device_tool_heartbeat',
        'request_id': requestId,
        'conversation_id': 'conv-bg',
      };

  Map<String, dynamic> request({
    String requestId = 'req-1',
    String name = 'shell_client__exec',
  }) =>
      <String, dynamic>{
        'type': 'device_tool_request',
        'request_id': requestId,
        'device_tool': <String, dynamic>{
          'conversation_id': 'conv-bg',
          'tool_call_id': 'call-1',
          'name': name,
          'arguments': '{"command":"ls"}',
          'timeout_seconds': 30,
          'source': 'background',
        },
      };

  late List<_Call> calls;
  late _FakeBridge bridge;

  Future<void> settle() async {
    await Future<void>.delayed(const Duration(milliseconds: 60));
    await pumpEventQueue();
  }

  MCPService bareMcp() {
    final m = MCPService();
    m.toolLists = const <dynamic>[];
    m.toolServerNames = const <String, String>{};
    return m;
  }

  /// A channel whose shell never completes, modelling a command mid-flight —
  /// exactly when the server starts asking for progress. `send` scripts the
  /// POSTs; a wedged shell means no result POST ever happens.
  DeviceChannel channel({
    required _FakeBridge api,
    required List<_Call> calls,
    required Future<String> Function(String? root, Map<String, dynamic> args) shell,
    String progressText = 'foreground command running 40s: cargo build',
    Future<Map<String, dynamic>> Function(String, String, Map<String, dynamic>?)? send,
  }) =>
      DeviceChannel(
        api: api,
        mcp: bareMcp(),
        transport: (method, endpoint, body) async {
          calls.add(_Call(method, endpoint, body));
          if (send != null) return send(method, endpoint, body);
          return <String, dynamic>{'ok': true};
        },
        shellExec: () async => shell,
        fsExec: () async => (root, args, isRead) async => 'fs',
        skillExec: () async => (name, file) async => 'skill',
        progressText: () => progressText,
        claimInterval: const Duration(milliseconds: 40),
        claimMinGap: const Duration(milliseconds: 1),
      );

  DeviceChannel wedged({
    required _FakeBridge api,
    required List<_Call> calls,
    String progressText = 'foreground command running 40s: cargo build',
    Future<Map<String, dynamic>> Function(String, String, Map<String, dynamic>?)? send,
  }) {
    final never = Completer<String>();
    return channel(
      api: api,
      calls: calls,
      shell: (root, args) => never.future,
      progressText: progressText,
      send: send,
    );
  }

  DeviceChannel running({
    required List<_Call> calls,
    required String shellOutput,
    required Future<Map<String, dynamic>> Function(String, String, Map<String, dynamic>?) send,
    String progressText = '',
  }) =>
      channel(
        api: _FakeBridge(),
        calls: calls,
        shell: (root, args) async => shellOutput,
        progressText: progressText,
        send: send,
      );

  /// start() claims, which is what advertises the tool. A channel with nothing
  /// advertised REFUSES the call — and these tests are about a call that runs.
  Future<void> claim(DeviceChannel c) async {
    c.start();
    await settle();
    expect(c.advertisedToolNames, contains('shell_client__exec'),
        reason: 'the claim must advertise the device shell');
  }

  setUp(() {
    SharedPreferences.setMockInitialValues({});
    calls = <_Call>[];
    bridge = _FakeBridge();
  });

  test('a heartbeat for a running call is answered with elapsed time, never dispatched', () async {
    final c = wedged(api: bridge, calls: calls);
    await claim(c);

    // Fire-and-forget, like the live stream: the wedged exec never completes,
    // so awaiting the frame would hang the test.
    await c.handleStatusEvent(request());
    await settle();

    expect(
      calls.where((x) => x.endpoint.startsWith('chat/device-tool-result/')),
      isEmpty,
      reason: 'the wedged call has no result to POST yet',
    );

    final frame = await c.handleStatusEvent(heartbeat('req-1'));
    expect(frame, isNull, reason: 'a heartbeat must not be parsed as a device request');
    await pumpEventQueue();

    final progress =
        calls.where((x) => x.endpoint == 'chat/device-tool-progress/req-1').toList();
    expect(progress, hasLength(1), reason: 'the server is waiting and must be told why');
    expect(progress.single.method, 'POST');
    final snippet = progress.single.body!['snippet'] as String;
    expect(snippet, contains('Device call running'),
        reason: 'the report must say the call is alive');
    expect(snippet, contains('foreground command running 40s'),
        reason: 'and what the device is doing, not just that it is running');
    c.dispose();
  });

  test('a heartbeat for a call this app is not running is not answered', () async {
    final c = wedged(api: bridge, calls: calls);
    c.start();
    await settle();
    await c.handleStatusEvent(heartbeat('req-not-ours'));
    await pumpEventQueue();
    expect(
      calls.where((x) => x.endpoint.startsWith('chat/device-tool-progress/')),
      isEmpty,
      reason: 'answering for a call this app is not executing invents progress',
    );
    c.dispose();
  });

  test('a failed progress POST never disturbs the call it describes', () async {
    final c = running(
      calls: calls,
      shellOutput: 'ran',
      progressText: 'running',
      send: (method, endpoint, body) async {
        if (endpoint.startsWith('chat/device-tool-progress/')) {
          throw Exception('socket closed');
        }
        return <String, dynamic>{'ok': true};
      },
    );
    await claim(c);

    await c.handleStatusEvent(request(requestId: 'req-f'));
    await settle();
    await c.handleStatusEvent(heartbeat('req-f'));
    await settle();

    expect(
      c.activity.any((e) => e.state == 'done'),
      isTrue,
      reason: 'a failed progress report must not abort the call it describes',
    );
    expect(
      calls.any((x) => x.endpoint == 'chat/device-tool-result/req-f'),
      isTrue,
      reason: 'the result POST still happens',
    );
    c.dispose();
  });

  test('the banner states elapsed time while a call runs', () async {
    final c = wedged(api: bridge, calls: calls);
    await claim(c);
    await c.handleStatusEvent(request());
    await settle();

    final runningEntry = c.activity.first;
    expect(runningEntry.state, 'running');
    expect(runningEntry.describe(), contains('running '),
        reason: '"running" alone cannot tell a 2s call from one about to be killed');
    expect(runningEntry.elapsedLabel, matches(RegExp(r'^\d+s$')));
    c.dispose();
  });

  test('an undeliverable result is persisted, not dropped with the app', () async {
    final box = ClientOutbox.instance;
    await box.clear();

    final c = running(
      calls: calls,
      shellOutput: 'ran the mutation',
      send: (method, endpoint, body) async {
        if (endpoint.startsWith('chat/device-tool-result/')) {
          throw Exception('Request failed with status: 502');
        }
        return <String, dynamic>{'ok': true};
      },
    );
    await claim(c);

    // Retries cost 1s + 3s of real time; the suite uses real timers.
    await c.processFrame(
      DeviceToolFrame.fromStatusEvent(request(requestId: 'req-lost'))!,
    );

    expect(
      calls.where((x) => x.endpoint == 'chat/device-tool-result/req-lost').length,
      3,
      reason: 'the POST must be retried before giving up',
    );
    expect(box.count, 1, reason: 'the executed result survived a POST that failed');
    final owed = box.entries.single;
    expect(owed.requestId, 'req-lost');
    expect(owed.conversationId, 'conv-bg');
    expect(owed.payload['result'], 'ran the mutation');
    expect(owed.route, ClientOutbox.routeDeviceChannel);

    // Survives a restart: a fresh instance reads the same store.
    final afterRestart = ClientOutbox();
    await afterRestart.load();
    expect(afterRestart.count, 1);
    c.dispose();
  });

  test('a 404 result is NOT persisted — that turn already answered', () async {
    final box = ClientOutbox.instance;
    await box.clear();

    final c = running(
      calls: calls,
      shellOutput: 'answered late',
      send: (method, endpoint, body) async {
        if (endpoint.startsWith('chat/device-tool-result/')) {
          throw APIException('No pending device tool request', statusCode: 404);
        }
        return <String, dynamic>{'ok': true};
      },
    );
    await claim(c);

    await c.processFrame(
      DeviceToolFrame.fromStatusEvent(request(requestId: 'req-late'))!,
    );

    expect(box.count, 0,
        reason: 'replaying into a turn that already synthesized its answer duplicates a tool row');
    c.dispose();
  });

  test('a persisted result is delivered on the next start, never re-run', () async {
    final box = ClientOutbox.instance;
    await box.clear();
    await box.add(OutboxEntry(
      toolCallId: 'call-old',
      requestId: 'req-old',
      conversationId: 'conv-bg',
      name: 'shell_client__exec',
      payload: <String, dynamic>{
        'tool_call_id': 'call-old',
        'name': 'shell_client__exec',
        'result': 'from before the crash',
        'error': '',
      },
      route: ClientOutbox.routeDeviceChannel,
      at: DateTime.now(),
    ));

    var shellRuns = 0;
    final started = channel(
      api: bridge,
      calls: calls,
      shell: (root, args) async {
        shellRuns++;
        return 're-ran the command';
      },
    );
    started.start();
    await settle();
    await settle();

    final delivered =
        calls.where((x) => x.endpoint == 'chat/device-tool-result/req-old').toList();
    expect(delivered, hasLength(1),
        reason: 'an executed result must be delivered, not re-run (a re-run is a duplicate mutation)');
    expect(delivered.single.body!['result'], 'from before the crash');
    expect(shellRuns, 0, reason: 'the command must not run a second time');
    expect(box.count, 0, reason: 'a delivered entry must not be replayed again');
    started.dispose();
  });

  test('a heartbeat arriving on the live socket is answered too', () async {
    final c = wedged(api: bridge, calls: calls);
    c.start();
    await settle();

    bridge.controller.add(request());
    await settle();
    bridge.controller.add(heartbeat('req-1'));
    await settle();

    expect(
      calls.any((x) => x.endpoint == 'chat/device-tool-progress/req-1'),
      isTrue,
      reason: 'the socket path must answer heartbeats, not only direct calls',
    );
    c.dispose();
  });
}

class _Call {
  final String method;
  final String endpoint;
  final Map<String, dynamic>? body;
  _Call(this.method, this.endpoint, this.body);
}

class _FakeBridge extends ApiServiceBridge {
  final StreamController<Map<String, dynamic>> controller =
      StreamController<Map<String, dynamic>>.broadcast();

  @override
  Future<Stream<Map<String, dynamic>>> connectStatusStream({
    http.Client? httpClient,
    String clientId = '',
  }) async =>
      controller.stream;

  @override
  Future<ModelSelected> selectedModel() async => ModelSelected(clientFolderPath: null);
}
