import 'dart:async';
import 'dart:convert';

import 'package:flutter/foundation.dart';
import 'package:shared_preferences/shared_preferences.dart';

import '../utils/types.dart';

/// One tool result the app EXECUTED and could not deliver.
class OutboxEntry {
  /// `tool_call_id` — delivery key, and the idempotency key a resume matches
  /// against the trailing assistant message's tool calls.
  final String toolCallId;

  /// Device-channel request id, when the call arrived over the channel. Chat
  /// results have none (they resume through the next `postChat`).
  final String? requestId;

  final String conversationId;
  final String name;

  /// The payload exactly as it would be POSTed: chat → a tool `Message` JSON;
  /// channel → `{tool_call_id, name, result, error}`.
  final Map<String, dynamic> payload;

  /// `'chat'` | `'device-channel'`.
  final String route;

  final DateTime at;

  /// Delivery attempts spent. Growth is how a permanently-rejected entry is
  /// dropped instead of retried forever.
  final int attempts;

  const OutboxEntry({
    required this.toolCallId,
    required this.conversationId,
    required this.name,
    required this.payload,
    this.requestId,
    this.route = 'chat',
    required this.at,
    this.attempts = 0,
  });

  bool get viaChannel => requestId != null && requestId!.isNotEmpty;

  OutboxEntry withAttempt(int n) => OutboxEntry(
        toolCallId: toolCallId,
        requestId: requestId,
        conversationId: conversationId,
        name: name,
        payload: payload,
        route: route,
        at: at,
        attempts: n,
      );

  Map<String, dynamic> toJson() => {
        'tool_call_id': toolCallId,
        if (requestId != null) 'request_id': requestId,
        'conversation_id': conversationId,
        'name': name,
        'route': route,
        'at': at.toIso8601String(),
        'attempts': attempts,
        'payload': payload,
      };

  static OutboxEntry? fromJson(Map<String, dynamic> j) {
    final toolCallId = j['tool_call_id'] as String? ?? '';
    final conversationId = j['conversation_id'] as String? ?? '';
    final payload = j['payload'];
    if (toolCallId.isEmpty || conversationId.isEmpty) return null;
    if (payload is! Map) return null;
    final atRaw = j['at'] as String?;
    return OutboxEntry(
      toolCallId: toolCallId,
      requestId: j['request_id'] as String?,
      conversationId: conversationId,
      name: j['name'] as String? ?? '',
      payload: Map<String, dynamic>.from(payload),
      route: j['route'] as String? ?? 'chat',
      at: atRaw == null
          ? DateTime.now()
          : DateTime.tryParse(atRaw) ?? DateTime.now(),
      attempts: (j['attempts'] as int?) ?? 0,
    );
  }
}

/// Outcome of one delivery attempt.
enum OutboxOutcome { delivered, rejected, retryable }

/// Transport used to deliver one entry. Injectable: tests need no network, and
/// each route (chat POST vs device-channel POST) registers its own.
typedef OutboxSend = Future<OutboxOutcome> Function(
  String endpoint,
  Map<String, dynamic> body,
);

/// Classifies a failure. A 404 / "conversation not waiting for tools" is a
/// REJECT (the turn moved on; replaying would duplicate a tool row). Anything
/// else is RETRYABLE: socket died, 5xx, DNS, app offline.
typedef OutboxClassify = OutboxOutcome Function(Object error);

/// Durable outbox for tool results the app executed and could not deliver.
///
/// Losing a result is the most expensive failure on the device path. The
/// server parks until its watchdog synthesizes "Client did not respond within
/// 1m30s"; that synthetic answer arms the device-unresponsive memo, and every
/// later device call of the conversation — plus the sub-agents it spawned —
/// fast-fails for the rest of the window. Production 2026-12-07 (conversation
/// e4e93ea594c801b3): the command ran, its POST died, and the agent spent half
/// an hour concluding its own device was dead.
///
/// In-memory retention (`ChatSessionState.undeliveredToolResults`,
/// `DeviceChannel._failedResults`) covers a failed POST inside one app
/// session. It does NOT cover an app restart, navigating away from a
/// conversation whose session is disposed, or the channel answering a
/// conversation with no open session. Those were the remaining loss paths, and
/// they lose the exact bytes the server is still waiting on.
///
/// So this persists to disk, keyed by `tool_call_id`. Replay is safe because
/// the server drops a result for a request it already resolved (the chat path
/// refuses, the channel answers 404), and re-running the COMMAND is exactly
/// what the outbox prevents: a resume submits the stored answer instead of
/// re-executing a mutation.
class ClientOutbox {
  ClientOutbox({OutboxClassify? classify})
      : classify = classify ?? _defaultClassify;

  /// App-wide instance. Both transports write the SAME store — two instances
  /// on one key would clobber each other.
  static final ClientOutbox instance = ClientOutbox();

  static const String storageKey = 'plurality_device_outbox_v1';

  /// Route keys, matching [OutboxEntry.route].
  static const String routeChat = 'chat';
  static const String routeDeviceChannel = 'device-channel';

  /// Past the server's dispatch windows (180s device channel, 90s chat stall)
  /// a late answer can no longer land on a live turn, so keeping it only risks
  /// replaying work into the wrong place.
  static const Duration maxAge = Duration(minutes: 10);

  /// Shell results are tens of KB; unbounded retention of a wedged loop would
  /// balloon SharedPreferences.
  static const int maxEntries = 64;

  /// Past this many attempts the server is rejecting the entry for a reason
  /// replaying will not fix.
  static const int maxAttempts = 6;

  final OutboxClassify classify;
  final Map<String, OutboxSend> _transports = {};
  final Map<String, OutboxEntry> _entries = {};
  bool _loaded = false;

  /// Fires after every add/remove so the UI can show what is owed.
  final ValueNotifier<int> pendingCount = ValueNotifier<int>(0);

  /// Per-route transports. A route with no registered transport is skipped as
  /// retryable (e.g. channel entries before the channel has started).
  void registerTransport(String route, OutboxSend send) =>
      _transports[route] = send;

  void unregisterTransport(String route) => _transports.remove(route);

  List<OutboxEntry> get entries {
    final list = _entries.values.toList()..sort((a, b) => a.at.compareTo(b.at));
    return List.unmodifiable(list);
  }

  int get count => _entries.length;

  OutboxEntry? byToolCallId(String toolCallId) => _entries[toolCallId];

  /// Entries owed for one conversation, oldest first.
  List<OutboxEntry> forConversation(String conversationId) => entries
      .where((e) => e.conversationId == conversationId)
      .toList();

  /// Chat-route entries owed for a conversation, decoded back into `Message`s
  /// so ChatService's resume path can submit them like any other result.
  List<Message> chatMessagesFor(String conversationId) {
    final out = <Message>[];
    for (final e in forConversation(conversationId)) {
      if (e.viaChannel) continue;
      try {
        out.add(Message.fromJson(e.payload));
      } catch (_) {
        // A payload the current Message shape cannot read is dead weight.
        _entries.remove(e.toolCallId);
      }
    }
    return out;
  }

  /// Load persisted entries. Idempotent; never throws — an unreadable store is
  /// treated as empty and the next [add] rewrites it.
  Future<void> load() async {
    if (_loaded) return;
    _loaded = true;
    try {
      final prefs = await SharedPreferences.getInstance();
      final raw = prefs.getString(storageKey);
      if (raw == null || raw.isEmpty) return;
      final decoded = jsonDecode(raw);
      if (decoded is! List) return;
      final now = DateTime.now();
      for (final item in decoded) {
        if (item is! Map) continue;
        final e = OutboxEntry.fromJson(Map<String, dynamic>.from(item));
        if (e == null) continue;
        if (now.difference(e.at) > maxAge) continue;
        if (e.attempts >= maxAttempts) continue;
        _entries[e.toolCallId] = e;
      }
      if (_entries.isNotEmpty) {
        debugPrint('[Outbox] restored ${_entries.length} undelivered result(s)');
        _notify();
      }
    } catch (e) {
      debugPrint('[Outbox] load failed ($e) — starting empty');
    }
  }

  Future<void> _persist() async {
    try {
      final prefs = await SharedPreferences.getInstance();
      final list = _entries.values.toList()
        ..sort((a, b) => a.at.compareTo(b.at));
      final kept = list.length > maxEntries
          ? list.sublist(list.length - maxEntries)
          : list;
      await prefs.setString(
        storageKey,
        jsonEncode(kept.map((e) => e.toJson()).toList()),
      );
    } catch (e) {
      // Losing the disk copy is no worse than the in-memory map it replaced:
      // the entry stays in RAM for this session either way.
      debugPrint('[Outbox] persist failed ($e)');
    }
  }

  void _notify() => pendingCount.value = _entries.length;

  /// Record a result the app produced and could not deliver. Keyed by
  /// `tool_call_id`, so a re-run overwrites instead of duplicating; attempts
  /// carry over so a permanently-rejected call is not retried forever.
  Future<void> add(OutboxEntry entry) async {
    if (entry.toolCallId.isEmpty) return;
    await load();
    final now = DateTime.now();
    final attempts = _entries[entry.toolCallId]?.attempts ?? 0;
    _entries[entry.toolCallId] = OutboxEntry(
      toolCallId: entry.toolCallId,
      requestId: entry.requestId,
      conversationId: entry.conversationId,
      name: entry.name,
      payload: entry.payload,
      route: entry.route,
      at: now,
      attempts: attempts,
    );
    _evict(now);
    _notify();
    await _persist();
    debugPrint(
      '[Outbox] stored "${entry.name}" for ${entry.conversationId} '
      '(${entry.toolCallId}) — ${_entries.length} owed',
    );
  }

  void _evict(DateTime now) {
    for (final id in _entries.keys.toList()) {
      final e = _entries[id]!;
      if (now.difference(e.at) > maxAge || e.attempts >= maxAttempts) {
        debugPrint('[Outbox] dropped "${e.name}" ($id) — stale/exhausted');
        _entries.remove(id);
      }
    }
    while (_entries.length > maxEntries) {
      final oldest =
          _entries.values.reduce((a, b) => a.at.isBefore(b.at) ? a : b);
      _entries.remove(oldest.toolCallId);
    }
  }

  Future<void> remove(String toolCallId) async {
    if (_entries.remove(toolCallId) != null) {
      _notify();
      await _persist();
    }
  }

  /// Drop a batch that a successful submit just delivered.
  Future<void> removeAll(Iterable<String> toolCallIds) async {
    var changed = false;
    for (final id in toolCallIds) {
      if (_entries.remove(id) != null) changed = true;
    }
    if (changed) {
      _notify();
      await _persist();
    }
  }

  /// Drop every entry for a conversation (e.g. the conversation was deleted).
  Future<void> removeConversation(String conversationId) async {
    var changed = false;
    for (final id in _entries.keys.toList()) {
      if (_entries[id]!.conversationId == conversationId) {
        _entries.remove(id);
        changed = true;
      }
    }
    if (changed) {
      _notify();
      await _persist();
    }
  }

  Future<void> clear() async {
    if (_entries.isEmpty) return;
    _entries.clear();
    _notify();
    await _persist();
  }

  /// Deliver every owed entry whose route has a live transport. Returns how
  /// many landed.
  ///
  /// Chat-route entries are SKIPPED: they resume through `postChat`, which
  /// needs the conversation's model selection and tool list, so ChatService
  /// consumes them on its resume path. Channel entries are a plain POST and
  /// are delivered here.
  ///
  /// Safe to call repeatedly (app start, reconnect, per-conversation resume):
  /// delivery is idempotent server-side.
  Future<int> flush({String? conversationId}) async {
    await load();
    var delivered = 0;
    var rejected = 0;
    for (final e in entries) {
      if (conversationId != null && e.conversationId != conversationId) continue;
      if (!e.viaChannel) continue;
      final send = _transports[e.route];
      if (send == null) continue;
      final endpoint = 'chat/device-tool-result/${e.requestId}';
      try {
        final outcome = await send(endpoint, e.payload);
        if (outcome == OutboxOutcome.delivered) {
          await remove(e.toolCallId);
          delivered++;
        } else if (outcome == OutboxOutcome.rejected) {
          // The turn already moved on; answering it now duplicates a tool row.
          await remove(e.toolCallId);
          rejected++;
          debugPrint(
            '[Outbox] rejected "${e.name}" for ${e.conversationId} — '
            'turn already moved on, dropped',
          );
        } else {
          _entries[e.toolCallId] = e.withAttempt(e.attempts + 1);
        }
      } catch (err) {
        if (classify(err) == OutboxOutcome.rejected) {
          await remove(e.toolCallId);
          rejected++;
        } else {
          _entries[e.toolCallId] = e.withAttempt(e.attempts + 1);
          // Still unreachable — stop here, keep the rest for the next flush.
          _notify();
          await _persist();
          return delivered;
        }
      }
    }
    _notify();
    await _persist();
    if (delivered > 0 || rejected > 0) {
      debugPrint(
        '[Outbox] flush delivered $delivered, dropped $rejected, '
        '${_entries.length} still owed',
      );
    }
    return delivered;
  }

  /// Default classification: HTTP 404 (and the chat path's "not waiting for
  /// tools" refusal) means the turn is gone. Everything else is retryable.
  static OutboxOutcome classifyFailure(Object error) {
    final s = error.toString();
    if (s.contains('404')) return OutboxOutcome.rejected;
    if (s.contains('not waiting for tools')) return OutboxOutcome.rejected;
    return OutboxOutcome.retryable;
  }

  static OutboxOutcome _defaultClassify(Object error) => classifyFailure(error);
}

/// Build an outbox entry from a chat tool result.
OutboxEntry chatOutboxEntry(String conversationId, Message result) =>
    OutboxEntry(
      toolCallId: result.toolCallId ?? '',
      conversationId: conversationId,
      name: result.name ?? '',
      payload: result.toJson(),
      route: ClientOutbox.routeChat,
      at: DateTime.now(),
    );
