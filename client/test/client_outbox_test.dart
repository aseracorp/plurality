import 'dart:convert';

import 'package:flutter_test/flutter_test.dart';
import 'package:shared_preferences/shared_preferences.dart';

import 'package:plurality/api/client_outbox.dart';
import 'package:plurality/utils/types.dart';

/// P1, durable half: a device tool result the app EXECUTED must survive a failed
/// POST, and must survive an app restart.
///
/// Production 2026-12-07 (conversation e4e93ea594c801b3): the app ran a command,
/// its `tool_results` POST never landed, the server's watchdog synthesized
/// "Client did not respond within 1m30s", that answer armed the
/// device-unresponsive memo, and every device call in the thread — plus its
/// sub-agents — fast-failed for the rest of the window. The agent spent half an
/// hour concluding its own device was dead.
///
/// In-memory retention fixes a failed POST inside one session. It cannot fix a
/// crash/restart, a disposed session, or the channel answering a conversation
/// with no open session. Those are the remaining loss paths, and they lose the
/// exact bytes the server is still waiting on.
void main() {
  TestWidgetsFlutterBinding.ensureInitialized();

  setUp(() {
    SharedPreferences.setMockInitialValues({});
  });

  OutboxEntry entry({
    String id = 'call_0',
    String conversationId = 'conv-1',
    String? requestId,
    String route = ClientOutbox.routeChat,
    int attempts = 0,
    DateTime? at,
  }) => OutboxEntry(
    toolCallId: id,
    conversationId: conversationId,
    name: 'shell_client__exec',
    payload:
        route == ClientOutbox.routeChat
            ? Message.toolResult(
              toolCallId: id,
              name: 'shell_client__exec',
              result: 'dir output',
            ).toJson()
            : <String, dynamic>{
              'tool_call_id': id,
              'name': 'shell_client__exec',
              'result': 'ok',
              'error': '',
            },
    requestId: requestId,
    route: route,
    at: at ?? DateTime.now(),
    attempts: attempts,
  );

  test(
    'a stored result survives a new outbox instance (app restart)',
    () async {
      final a = ClientOutbox();
      await a.add(entry());
      expect(a.count, 1);

      // A fresh instance is what an app restart produces: nothing in RAM.
      final b = ClientOutbox();
      expect(
        b.count,
        0,
        reason: 'before load() the store must not be read eagerly',
      );
      await b.load();
      expect(
        b.count,
        1,
        reason: 'the executed result must come back from disk',
      );
      expect(b.byToolCallId('call_0')!.payload['content'], 'dir output');
    },
  );

  test('chat entries decode back into Messages for the resume path', () async {
    final box = ClientOutbox();
    await box.add(entry());
    await box.add(entry(id: 'call_1'));
    await box.add(
      entry(
        id: 'call_2',
        requestId: 'req-2',
        route: ClientOutbox.routeDeviceChannel,
      ),
    );

    final msgs = box.chatMessagesFor('conv-1');
    expect(msgs.length, 2, reason: 'channel entries are not chat results');
    expect(msgs.map((m) => m.toolCallId).toList(), <String>[
      'call_0',
      'call_1',
    ]);
    expect(msgs.first.role, 'tool');
    expect(msgs.first.textContent, 'dir output');
  });

  test(
    're-adding the same tool_call_id overwrites, never duplicates',
    () async {
      final box = ClientOutbox();
      await box.add(entry(id: 'call_9'));
      await box.add(
        entry(
          id: 'call_9',
          requestId: 'req-9',
          route: ClientOutbox.routeDeviceChannel,
        ),
      );
      expect(box.count, 1, reason: 'a replayed add must not grow the store');
      expect(box.byToolCallId('call_9')!.requestId, 'req-9');
    },
  );

  test('a delivered batch is removed from disk', () async {
    final box = ClientOutbox();
    await box.add(entry(id: 'call_a'));
    await box.add(entry(id: 'call_b'));
    await box.removeAll(<String>['call_a', 'call_b']);
    expect(box.count, 0);
    final reloaded = ClientOutbox();
    await reloaded.load();
    expect(reloaded.count, 0);
  });

  test('flush delivers channel entries and drops them on success', () async {
    final box = ClientOutbox();
    final sent = <String, Map<String, dynamic>>{};
    box.registerTransport(ClientOutbox.routeDeviceChannel, (
      endpoint,
      body,
    ) async {
      sent[endpoint] = body;
      return OutboxOutcome.delivered;
    });
    await box.add(
      entry(
        id: 'call_c',
        requestId: 'req-c',
        route: ClientOutbox.routeDeviceChannel,
      ),
    );
    expect(box.count, 1);

    final delivered = await box.flush();
    expect(delivered, 1);
    expect(sent.keys.single, 'chat/device-tool-result/req-c');
    expect(sent.values.single['result'], 'ok');
    expect(box.count, 0, reason: 'a delivered result must never be replayed');
  });

  test('flush keeps a retryable failure and counts attempts', () async {
    final box = ClientOutbox();
    box.registerTransport(
      ClientOutbox.routeDeviceChannel,
      (_, __) async => OutboxOutcome.retryable,
    );
    await box.add(
      entry(
        id: 'call_r',
        requestId: 'req-r',
        route: ClientOutbox.routeDeviceChannel,
      ),
    );

    expect(await box.flush(), 0);
    expect(
      box.count,
      1,
      reason: 'a socket failure must keep the executed result',
    );
    expect(box.byToolCallId('call_r')!.attempts, 1);
  });

  test(
    'a rejected entry is dropped, not replayed into a moved-on turn',
    () async {
      final box = ClientOutbox();
      var calls = 0;
      box.registerTransport(ClientOutbox.routeDeviceChannel, (_, __) async {
        calls++;
        return OutboxOutcome.rejected;
      });
      await box.add(
        entry(
          id: 'call_x',
          requestId: 'req-x',
          route: ClientOutbox.routeDeviceChannel,
        ),
      );

      expect(await box.flush(), 0);
      expect(
        box.count,
        0,
        reason: 'that turn already answered; replaying duplicates a tool row',
      );
      expect(calls, 1);
    },
  );

  test('an unreachable server stops the flush and keeps everything', () async {
    final box = ClientOutbox();
    var calls = 0;
    box.registerTransport(ClientOutbox.routeDeviceChannel, (_, __) async {
      calls++;
      throw Exception('Request failed with status: 503');
    });
    await box.add(
      entry(id: 'a', requestId: 'r1', route: ClientOutbox.routeDeviceChannel),
    );
    await box.add(
      entry(id: 'b', requestId: 'r2', route: ClientOutbox.routeDeviceChannel),
    );

    expect(await box.flush(), 0);
    expect(calls, 1, reason: 'no point hammering a dead server once per entry');
    expect(box.count, 2);
  });

  test('chat-route entries are never flushed by a transport', () async {
    final box = ClientOutbox();
    var calls = 0;
    box.registerTransport(ClientOutbox.routeChat, (_, __) async {
      calls++;
      return OutboxOutcome.delivered;
    });
    await box.add(entry());

    expect(await box.flush(), 0);
    expect(
      calls,
      0,
      reason:
          'chat results resume through postChat, which needs a model selection',
    );
    expect(box.count, 1);
  });

  test('entries past maxAge are dropped on load', () async {
    // Written by hand so the timestamps are ours: the server's dispatch windows
    // are 90s/180s, so a 10-minute-old answer can no longer land on its turn.
    SharedPreferences.setMockInitialValues(<String, String>{
      ClientOutbox.storageKey: jsonEncode(<Map<String, dynamic>>[
        entry(
          id: 'old',
          at: DateTime.now().subtract(const Duration(minutes: 11)),
        ).toJson(),
        entry(id: 'fresh').toJson(),
      ]),
    });
    final box = ClientOutbox();
    await box.load();
    expect(
      box.count,
      1,
      reason: 'a stale answer would be replayed into the wrong turn',
    );
    expect(box.entries.single.toolCallId, 'fresh');
  });

  test('entries past maxAttempts are dropped on load', () async {
    SharedPreferences.setMockInitialValues(<String, String>{
      ClientOutbox.storageKey: jsonEncode(<Map<String, dynamic>>[
        entry(id: 'dead', attempts: ClientOutbox.maxAttempts).toJson(),
      ]),
    });
    final box = ClientOutbox();
    await box.load();
    expect(
      box.count,
      0,
      reason: 'a permanently rejected call must stop being retried',
    );
  });

  test('a corrupt store is treated as empty, not fatal', () async {
    SharedPreferences.setMockInitialValues(<String, String>{
      ClientOutbox.storageKey: '{not json',
    });
    final box = ClientOutbox();
    await box.load();
    expect(box.count, 0);
    await box.add(entry());
    expect(
      box.count,
      1,
      reason: 'the next add must be able to rewrite the store',
    );
  });

  test('retention is capped so a wedged loop cannot grow unbounded', () async {
    final box = ClientOutbox();
    for (var i = 0; i < ClientOutbox.maxEntries + 25; i++) {
      await box.add(entry(id: 'call_$i'));
    }
    expect(box.count, ClientOutbox.maxEntries);
  });

  test('removing a conversation clears its owed results', () async {
    final box = ClientOutbox();
    await box.add(entry(id: 'c1', conversationId: 'conv-1'));
    await box.add(entry(id: 'c2', conversationId: 'conv-2'));
    await box.removeConversation('conv-1');
    expect(box.count, 1);
    expect(box.entries.single.conversationId, 'conv-2');
  });

  test('pendingCount notifies the UI about what is owed', () async {
    final box = ClientOutbox();
    var seen = -1;
    box.pendingCount.addListener(() => seen = box.pendingCount.value);
    await box.add(entry());
    expect(seen, 1);
    await box.removeAll(<String>['call_0']);
    expect(seen, 0);
  });

  test('a 404 is classified as rejection, a 5xx as retryable', () {
    expect(
      ClientOutbox.classifyFailure(Exception('404 Not Found')),
      OutboxOutcome.rejected,
    );
    expect(
      ClientOutbox.classifyFailure(
        Exception('Conversation not waiting for tools'),
      ),
      OutboxOutcome.rejected,
    );
    expect(
      ClientOutbox.classifyFailure(Exception('500')),
      OutboxOutcome.retryable,
    );
  });
}
