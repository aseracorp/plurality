import 'dart:async';
import 'dart:convert';
import 'dart:io' show Platform;
import 'package:flutter/foundation.dart';
import 'package:plurality/api/MCP.dart';
import 'package:plurality/api/skills_service.dart';
import 'package:plurality/api/filesystem_service.dart';
import 'package:plurality/api/shell_service.dart';
import 'package:plurality/api/client_identity.dart';
import 'package:plurality/api/client_tool_ownership.dart';
import 'package:plurality/api/client_tool_timeout.dart';
import 'package:plurality/api/client_tool_validation.dart';
import 'package:plurality/api/client_outbox.dart';

import '../auth/auth-service.dart';
import '../utils/types.dart';
import 'api.dart';
import 'sse_event.dart';
import 'service.dart';

/// A single item in the streaming event log — either text or a tool event.
class StreamItem {
  final String type; // "text", "tool_use", "tool_result"
  final String text;
  final ToolCall? toolCall;
  final String? toolCallId;
  final String? toolResult;
  final bool isServer;

  const StreamItem({
    required this.type,
    this.text = '',
    this.toolCall,
    this.toolCallId,
    this.toolResult,
    this.isServer = false,
  });
}

/// Transient streaming state for a single conversation's active request.
class ChatSessionState {
  final ConversationState state;
  /// Ordered log of all streaming events (text chunks, tool calls, tool results).
  /// Text items are one per LLM turn (reset when tools are called).
  final List<StreamItem> items;
  final List<ToolCall> pendingClientTools;
  final String? error;
  final Model? model;
  final int totalTokens;
  final String? resolvedConversationId;
  final String? title;

  /// Tool results the app EXECUTED but could not deliver: the `tool_results`
  /// POST failed (socket died, server 5xx). Dropping them is the most expensive
  /// thing the chat path can do — the server parks until its stall watchdog
  /// synthesizes "Client did not respond", that answer arms the
  /// device-unresponsive memo, and every later device call of this thread and
  /// of its sub-agents fast-fails. Production 2026-12-07 (conversation
  /// e4e93ea594c801b3): the app ran the command, its POST never landed, and the
  /// agent spent the next half hour concluding its own device was dead.
  ///
  /// Kept so a later resume delivers work that already ran, instead of the app
  /// re-running it (a re-run of a mutation is worse than a late answer).
  final List<Message>? undeliveredToolResults;

  const ChatSessionState({
    this.state = ConversationState.idle,
    this.items = const [],
    this.pendingClientTools = const [],
    this.error,
    this.model,
    this.totalTokens = 0,
    this.resolvedConversationId,
    this.title,
    this.undeliveredToolResults,
  });

  /// Whether there's any streaming content to show.
  bool get hasContent => items.isNotEmpty;

  /// The current streaming text (last text item, still being appended to).
  String get streamingText {
    for (int i = items.length - 1; i >= 0; i--) {
      if (items[i].type == 'text') return items[i].text;
    }
    return '';
  }

  ChatSessionState copyWith({
    ConversationState? state,
    List<StreamItem>? items,
    List<ToolCall>? pendingClientTools,
    String? error,
    Model? model,
    int? totalTokens,
    String? resolvedConversationId,
    String? title,
    List<Message>? undeliveredToolResults,
    bool clearUndeliveredToolResults = false,
  }) {
    return ChatSessionState(
      state: state ?? this.state,
      items: items ?? this.items,
      pendingClientTools: pendingClientTools ?? this.pendingClientTools,
      error: error,
      model: model ?? this.model,
      totalTokens: totalTokens ?? this.totalTokens,
      resolvedConversationId: resolvedConversationId ?? this.resolvedConversationId,
      title: title ?? this.title,
      undeliveredToolResults: clearUndeliveredToolResults
          ? null
          : (undeliveredToolResults ?? this.undeliveredToolResults),
    );
  }
}

/// Lightweight status for a conversation from the global status stream.
class ConversationStatus {
  final String state;    // "processing", "idle", "waiting_for_tool"
  final String activity; // "typing", "tool_use", or ""
  final String toolName; // tool name when activity is "tool_use"

  const ConversationStatus({
    this.state = 'idle',
    this.activity = '',
    this.toolName = '',
  });

  bool get isProcessing => state == 'processing';
  bool get isIdle => state == 'idle';
  bool get isTyping => activity == 'typing';
  bool get isUsingTool => activity == 'tool_use';

  /// Whether two statuses are equivalent for UI purposes. The server often
  /// re-broadcasts the same state (e.g. a ModelSelected-only refresh while
  /// the conversation is still "typing"); treating those as equal lets
  /// callers skip redundant notifier updates / rebuilds.
  bool sameAs(ConversationStatus other) =>
      state == other.state &&
      activity == other.activity &&
      toolName == other.toolName;
}

/// ChatService is a singleton background service that manages all chat
/// processing: SSE connections, tool execution, and state broadcasting.
/// The UI observes this service — it never drives the chat flow.
class ChatService {
  static final ChatService _instance = ChatService._internal();
  factory ChatService() => _instance;
  ChatService._internal();

  final ApiService _api = ApiService();
  final MCPService _mcp = MCPService();
  final SkillsService _skills = SkillsService();
  final FilesystemService _filesystem = FilesystemService();
  final ShellService _shell = ShellService();

  /// Durable store for results this app executed whose POST failed.
  ///
  /// `ChatSessionState.undeliveredToolResults` is the fast path, but it dies
  /// with a crash, a sign-out, or a disposed session — while the server keeps
  /// waiting on those bytes, arms its device-unresponsive memo, and every later
  /// device call of the thread fast-fails. The outbox is what survives that.
  final ClientOutbox _outbox = ClientOutbox.instance;

  /// True on the three desktop platforms where `Process.start` works. The
  /// device-side shell tool is only advertised there — on mobile the tool is
  /// invisible to the LLM.
  static bool get _isDesktop =>
      !kIsWeb && (Platform.isWindows || Platform.isMacOS || Platform.isLinux);

  /// Resolve the attached folder path from the per-conversation model
  /// selection. Empty/null means no folder is attached, which is what gates
  /// (a) whether the device-side filesystem tool schemas are sent to the LLM
  /// and (b) the sandbox root for client-side filesystem tool execution.
  String? _folderFromModel(ModelSelected? modelSelected) {
    final p = modelSelected?.clientFolderPath;
    if (p == null || p.isEmpty) return null;
    return p;
  }

  /// Active SSE stream subscriptions per conversation.
  final Map<String, StreamSubscription> _activeStreams = {};

  /// Conversation ids for which a reconnect() is mid-flight (HTTP in flight,
  /// not yet registered in [_activeStreams]). Used to serialize concurrent
  /// reconnect attempts — without this, two callers both observe "no entry
  /// in _activeStreams" and both attach SSE clients to the same server-side
  /// ActiveRequest, which broadcasts every event to both → duplicate text.
  final Set<String> _connecting = {};

  /// Observable state per conversation session.
  final Map<String, ValueNotifier<ChatSessionState>> _sessions = {};

  /// Completers for new conversations waiting for their server-assigned ID.
  final Map<String, Completer<String?>> _pendingIdCompleters = {};

  /// Cached server-side tool metadata (name → {loading, icon_url, description}).
  final Map<String, Map<String, String>> _toolMetadataCache = {};

  /// Live conversation statuses from the global status stream.
  final conversationStatuses = ValueNotifier<Map<String, ConversationStatus>>({});
  StreamSubscription? _statusStreamSubscription;

  /// Reference to the conversations notifier (set during app init).
  ConversationsNotifier? _conversationsNotifier;

  /// When the last status event arrived. Used by the idle watchdog: if the
  /// tab was backgrounded and Firefox parked the SSE socket, no events will
  /// arrive here even though the server is broadcasting. A silent status
  /// stream for longer than [statusStreamIdleTimeout] while we believe a
  /// conversation is active means the socket died without firing onError —
  /// tear it down and reconnect, which re-broadcasts current state and lets
  /// the status handler reattach the per-conversation SSE below.
  DateTime _lastStatusEventAt = DateTime.now();
  Timer? _statusWatchdogTimer;
  static const _statusStreamIdleTimeout = Duration(seconds: 45);

  void setConversationsNotifier(ConversationsNotifier notifier) {
    _conversationsNotifier = notifier;
  }

  /// Fetch and cache server-side tool metadata.
  /// Call on app start and when conversation list refreshes.
  Future<void> refreshToolMetadata() async {
    try {
      final tools = await _api.getServerTools();
      _toolMetadataCache.clear();
      for (final tool in tools) {
        final name = tool['name'] as String? ?? '';
        if (name.isNotEmpty) {
          _toolMetadataCache[name] = {
            'loading': tool['loading'] as String? ?? '',
            'icon_url': tool['icon_url'] as String? ?? '',
            'description': tool['description'] as String? ?? '',
          };
        }
      }
    } catch (e) {
      debugPrint('[ChatService] Error fetching tool metadata: $e');
    }
  }

  /// Get cached metadata for a tool by name. Returns null if not cached.
  Map<String, String>? getToolMetadata(String toolName) {
    return _toolMetadataCache[toolName];
  }

  /// Get all cached server tool metadata (for model picker UI).
  Map<String, Map<String, String>> get toolMetadata => Map.unmodifiable(_toolMetadataCache);

  /// Get (or create) the observable session state for a conversation.
  ValueNotifier<ChatSessionState> getSession(String conversationId) {
    return _sessions.putIfAbsent(
      conversationId,
      () => ValueNotifier(const ChatSessionState()),
    );
  }

  /// Release the memory held by a closed conversation's session (its
  /// streaming `items` list can hold every tool call / text chunk from a long
  /// run). Called on sign-out and when the UI closes a conversation. No-op for
  /// conversations with a live SSE stream attached.
  void disposeSession(String conversationId) {
    if (conversationId.isEmpty) return;
    if (_activeStreams.containsKey(conversationId)) return;
    final session = _sessions.remove(conversationId);
    session?.dispose();
  }

  /// Send a new user message. Connects to the SSE stream automatically.
  /// For new conversations (empty conversationId), returns the server-assigned
  /// conversation ID once the first SSE event arrives. For existing conversations,
  /// returns the same conversationId immediately.
  Future<String?> sendMessage({
    required String conversationId,
    required Message message,
    required ModelSelected modelSelected,
    MiniApp? miniApp,
  }) async {
    // Double-submit guard. The composer disables its send button while a turn
    // is loading, but two paths bypass that gate: the speech-to-text handler
    // fires onSend the moment recording stops, and a fast Enter-mash reaches
    // postChat before the first SSE event flips the session to processing.
    // Each extra POST /chat used to start its own server-side LLM loop, which
    // is what made the agent answer the same message twice at once. The server
    // now adopts such a message onto the live loop, and we refuse the duplicate
    // here too, so a double-tap never enqueues a prompt that was not intended.
    if (!_inFlightSends.add(conversationId)) {
      final pending = _pendingIdCompleters[conversationId];
      if (pending != null && !pending.isCompleted) {
        // Same conversation, send already under way: hand back that send's
        // result so both callers resolve to the one conversation.
        return pending.future;
      }
      return conversationId.isEmpty ? null : conversationId;
    }

    final session = getSession(conversationId);
    session.value = const ChatSessionState(state: ConversationState.processing);

    final isNew = conversationId.isEmpty;
    Completer<String?>? idCompleter;
    if (isNew) {
      idCompleter = Completer<String?>();
      _pendingIdCompleters[conversationId] = idCompleter;
    }

    try {
      final skillNames = _skills.getSkillNames();
      final attachedFolder = _folderFromModel(modelSelected);
      final stream = await _api.postChat(
        conversationId: conversationId,
        modelSelected: modelSelected,
        messages: [message],
        miniApp: miniApp,
        clientSideTools: [
          ..._mcp.getToolList(),
          if (skillNames.isNotEmpty) _skills.getToolDefinition(),
          if (attachedFolder != null) ..._filesystem.getToolDefinitions(),
          if (_isDesktop)
            _shell.getToolDefinition(attachedFolder: attachedFolder),
        ],
        availableSkills: skillNames,
      );
      _connectSSE(conversationId, stream, modelSelected, miniApp: miniApp);
    } catch (e) {
      session.value = ChatSessionState(
        state: ConversationState.idle,
        error: e.toString(),
      );
      idCompleter?.complete(null);
      _pendingIdCompleters.remove(conversationId);
      _inFlightSends.remove(conversationId);
      return null;
    }

    if (isNew && idCompleter != null) {
      // For a brand-new chat the id arrives with the first SSE event. Keep the
      // slot claimed until then, so a second voice/Enter send during that
      // window cannot spawn a second conversation.
      return idCompleter.future
          .whenComplete(() => _inFlightSends.remove(conversationId));
    }
    _inFlightSends.remove(conversationId);
    return conversationId;
  }

  /// Claim the conversation's client lock for THIS app and return the
  /// modelSelected carrying it. The lock is what tells the server which device
  /// owns this conversation's tool execution — and the device-channel routing
  /// dispatches a chat's device call through the channel only when the
  /// conversation is locked to the app holding the live claim
  /// (server/src/ai/tool_loop.go, deviceChannelSteersCall). A resume that
  /// submits results without stamping it leaves the conversation unowned, so
  /// the sturdier transport never engages.
  ModelSelected _stampClientLock(ModelSelected modelSelected, String conversationId) {
    final claim = ClientIdentity().asLock();
    if (claim == null) return modelSelected;
    if (modelSelected.clientLock != null && modelSelected.clientLock!.id == claim.id) {
      return modelSelected;
    }
    final updated = modelSelected.copyWith(clientLock: claim);
    _conversationsNotifier?.updateConversationMetaData(
      conversationId: conversationId,
      modelSelected: updated,
    );
    return updated;
  }

  /// Submit client-side tool results back to the server.
  Future<void> submitToolResults({
    required String conversationId,
    required List<Message> toolResults,
    required ModelSelected modelSelected,
  }) async {
    final session = getSession(conversationId);
    session.value = session.value.copyWith(
      state: ConversationState.processing,
      pendingClientTools: [],
    );

    // The tools already ran. A failed POST must not throw them away: the server
    // parks until its stall watchdog synthesizes "Client did not respond", that
    // answer arms the device-unresponsive memo, and every later device call of
    // this conversation — and of the sub-agents it spawned — fast-fails for the
    // rest of the window. Retry first (1s + 3s, far below the 90s watchdog, so
    // the answer lands on the turn that is still waiting), then keep the results
    // so a later resume delivers them instead of re-running the commands.
    const delays = [Duration(seconds: 1), Duration(seconds: 3)];
    for (var attempt = 0; ; attempt++) {
      try {
        final skillNames = _skills.getSkillNames();
        final attachedFolder = _folderFromModel(modelSelected);
        final stream = await _api.postChat(
          conversationId: conversationId,
          modelSelected: modelSelected,
          toolResults: toolResults,
          clientSideTools: [
            ..._mcp.getToolList(),
            if (skillNames.isNotEmpty) _skills.getToolDefinition(),
            if (attachedFolder != null) ..._filesystem.getToolDefinitions(),
            if (_isDesktop)
              _shell.getToolDefinition(attachedFolder: attachedFolder),
          ],
          availableSkills: skillNames,
        );
        session.value = session.value.copyWith(
          clearUndeliveredToolResults: true,
        );
        // The batch landed: its durable copies are no longer owed. Without
        // this the outbox would replay answered results on the next resume.
        await _outbox.removeAll(
          toolResults
              .map((m) => m.toolCallId)
              .whereType<String>()
              .where((id) => id.isNotEmpty),
        );
        _connectSSE(conversationId, stream, modelSelected);
        return;
      } catch (e) {
        if (attempt >= delays.length) {
          debugPrint(
            '[ChatService] tool_results POST failed for $conversationId: $e — '
            'kept ${toolResults.length} result(s) for redelivery on resume',
          );
          session.value = session.value.copyWith(
            state: ConversationState.idle,
            error: e.toString(),
            undeliveredToolResults: toolResults,
          );
          // Persisted as well as kept in the session: the in-memory copy dies
          // with a crash, a sign-out, or navigating away from this
          // conversation, and the server is still waiting on those bytes.
          for (final m in toolResults) {
            final entry = chatOutboxEntry(conversationId, m);
            if (entry.toolCallId.isNotEmpty) await _outbox.add(entry);
          }
          return;
        }
        debugPrint(
          '[ChatService] tool_results POST for $conversationId failed ($e) — '
          'retry ${attempt + 1} in ${delays[attempt].inSeconds}s',
        );
        await Future<void>.delayed(delays[attempt]);
      }
    }
  }

  /// Cancel an active request.
  Future<void> cancel(String conversationId) async {
    try {
      await _api.cancelChat(conversationId);
    } catch (_) {}
    _disconnectSSE(conversationId);
    final session = getSession(conversationId);
    session.value = session.value.copyWith(state: ConversationState.idle);
    // Cancelling a Dart StreamSubscription doesn't fire onError/onDone, so
    // the SSE error path (which normally clears global status) is skipped.
    // Wipe the entry here so the chat UI's isProcessing check goes false.
    _clearStatus(conversationId);
  }

  /// Reset a conversation's session to a clean idle state when there is no
  /// live SSE attached. Keeps the resolved id for new-conversation flows.
  /// Without this, items from a previous interrupted stream stay in the
  /// ValueNotifier and render on top of the freshly-loaded DB messages.
  void resetSessionIfIdle(String conversationId) {
    if (conversationId.isEmpty) return;
    if (_activeStreams.containsKey(conversationId)) return;
    final existing = _sessions[conversationId];
    if (existing == null) return;
    existing.value = ChatSessionState(
      state: ConversationState.idle,
      resolvedConversationId: existing.value.resolvedConversationId,
    );
  }

  /// Conversations with a sendMessage whose POST has not finished yet
  /// ('' = the new-chat slot, whose id is not assigned). Guards against
  /// double-submit: see sendMessage.
  final Set<String> _inFlightSends = {};

  /// Tracks conversations for which a resume attempt is already in flight,
  /// so concurrent triggers (loadConversation + reconnect + status events)
  /// don't double-dispatch the same trailing tool calls.
  final Set<String> _resumingClientTools = {};

  /// True for tool names this client knows how to dispatch — the device-side
  /// filesystem / shell tools, retrieve_skill, and any registered MCP tool.
  /// Used by the trailing-tool resume path to decide whether a pending tool
  /// call is ours to handle vs. a server-side tool waiting on something else.
  bool _isClientSideToolName(String name) {
    if (name == FilesystemService.readToolName ||
        name == FilesystemService.writeToolName ||
        name == ShellService.toolName ||
        name == 'retrieve_skill') {
      return true;
    }
    return _mcp.getToolServerName(name) != null;
  }

  /// If the just-loaded conversation has an assistant message whose
  /// client-side tool calls were never answered (e.g. the previous client
  /// crashed or was closed mid-execution), queue them and dispatch them
  /// from this client. Guards against double-dispatch with:
  ///   - a live SSE stream attached (let the stream drive execution)
  ///   - the session already processing (a send / submit is in flight)
  ///   - pendingClientTools already populated (executing or about to)
  ///   - an in-flight resume for the same conversation
  ///   - the conversation's clientLock pointing at a different client (the
  ///     lock holder is the one expected to run it; we let them).
  /// Safe to call on every conversation open / refresh — it short-circuits
  /// when there's nothing to do.
  Future<void> resumeTrailingClientToolsIfNeeded(String conversationId) async {
    if (conversationId.isEmpty) return;
    if (_resumingClientTools.contains(conversationId)) return;
    if (_activeStreams.containsKey(conversationId)) return;
    final session = getSession(conversationId);
    if (session.value.state == ConversationState.processing) return;
    if (session.value.pendingClientTools.isNotEmpty) return;

    Conversation? conv;
    final convs = _conversationsNotifier?.state.conversations;
    if (convs != null) {
      for (final c in convs) {
        if (c.id == conversationId) {
          conv = c;
          break;
        }
      }
    }
    if (conv == null || conv.messages.isEmpty) return;

    // Lock arbitration: decide whether THIS client runs the tools. Two windows
    // of one browser are now distinct clients (per-tab identity), so a lock
    // held elsewhere defers here. Unowned means the previous holder died —
    // this path only runs with no live stream, so recovering here is safe.
    if (clientToolOwnership(
          lockId: conv.modelSelected.clientLock?.id,
          myId: ClientIdentity().id,
        ) ==
        ClientToolOwnership.defer) {
      return;
    }

    // Collect tool_call ids that already have matching tool result messages.
    final resolved = <String>{};
    for (final m in conv.messages) {
      if (m.role == 'tool' && m.toolCallId != null) {
        resolved.add(m.toolCallId!);
      }
    }

    // Find the most recent assistant message with tool calls — that's the
    // turn the server is waiting on. Earlier orphaned tool calls (if any)
    // belong to past turns and aren't recoverable here.
    Message? trailingAssistant;
    for (int i = conv.messages.length - 1; i >= 0; i--) {
      final m = conv.messages[i];
      if (m.role == 'assistant' &&
          m.toolCalls != null &&
          m.toolCalls!.isNotEmpty) {
        trailingAssistant = m;
        break;
      }
    }
    if (trailingAssistant == null) return;

    // Results this app ALREADY produced for these calls, whose POST died. They
    // are delivered as-is; the matching tool call is NOT re-run. Re-running a
    // write is a duplicate mutation, and the 2026-12-07 incident's re-run timed
    // out and poisoned the whole conversation.
    //
    // Two sources, merged: the session's in-memory copy (fast path, same
    // session) and the durable outbox (survives a crash, a sign-out, and a
    // disposed session — the cases where the server is STILL waiting and the
    // memo is about to be armed). The session copy wins on a tie: it is the
    // newer write.
    await _outbox.load();
    final storedById = <String, Message>{};
    for (final m in _outbox.chatMessagesFor(conversationId)) {
      final id = m.toolCallId;
      if (id != null && id.isNotEmpty) storedById[id] = m;
    }
    for (final m in session.value.undeliveredToolResults ?? const <Message>[]) {
      final id = m.toolCallId;
      if (id != null && id.isNotEmpty) storedById[id] = m;
    }

    final pending = <ToolCall>[];
    for (final tc in trailingAssistant.toolCalls!) {
      if (resolved.contains(tc.id)) continue;
      if (storedById.containsKey(tc.id)) continue; // answered, just undelivered
      if (_isClientSideToolName(tc.function.name)) {
        pending.add(tc);
      }
    }

    if (pending.isEmpty) {
      // Nothing left to execute. If the app owes results for this turn, submit
      // exactly those — the provider needs every tool_call answered, so this
      // batch is the trailing assistant's stored results and nothing else.
      final owed = trailingAssistant.toolCalls!
          .map((tc) => storedById[tc.id])
          .whereType<Message>()
          .toList();
      if (owed.isEmpty) return;
      _resumingClientTools.add(conversationId);
      try {
        debugPrint(
          '[ChatService] redelivering ${owed.length} stored tool result(s) for '
          '$conversationId (their POST failed)',
        );
        session.value = session.value.copyWith(
          state: ConversationState.waitingForTool,
        );
        await submitToolResults(
          conversationId: conversationId,
          toolResults: owed,
          modelSelected: _stampClientLock(conv.modelSelected, conversationId),
        );
      } finally {
        _resumingClientTools.remove(conversationId);
      }
      return;
    }

    _resumingClientTools.add(conversationId);
    try {
      // Mirror the state the SSE state_change → waitingForTool would have
      // landed the session in, then hand off to the standard executor —
      // which will stamp our lock onto the outgoing modelSelected and POST
      // tool results, same as the live-stream path.
      session.value = session.value.copyWith(
        state: ConversationState.waitingForTool,
        pendingClientTools: pending,
      );
      await _executeClientTools(conversationId, conv.modelSelected);
    } finally {
      _resumingClientTools.remove(conversationId);
    }
  }

  /// Reconnect to an active conversation's SSE stream. Idempotent.
  /// Safe to call on conversation open, on SSE error, and on app resume.
  /// If the server has no active stream, resolves the session to idle and
  /// clears any stale entry in [conversationStatuses].
  ///
  /// [force] bypasses the "already processing" bail. That guard exists to
  /// avoid racing a sendMessage/submitToolResults whose POST is in flight —
  /// but a session can be stuck `processing` with a DEAD socket. force is
  /// the recovery path used on tab visibility / app resume.
  Future<void> reconnect(String conversationId, {bool force = false}) async {
    if (conversationId.isEmpty) return;
    // Not logged in (or torn down on sign-out) — never touch the network.
    if (!_connected) return;
    if (_activeStreams.containsKey(conversationId)) return;
    if (_connecting.contains(conversationId)) return;
    final existing = _sessions[conversationId];
    if (!force &&
        existing != null &&
        existing.value.state == ConversationState.processing) {
      return;
    }

    _connecting.add(conversationId);
    try {
      final stream = await _api.connectStream(conversationId);
      final session = getSession(conversationId);
      session.value = session.value.copyWith(
        state: ConversationState.processing,
      );
      _connectSSE(conversationId, stream, null);
    } on APIException catch (e) {
      if (e.statusCode == 401) {
        _handleUnauthorized();
        return;
      }
      final session = getSession(conversationId);
      session.value = session.value.copyWith(state: ConversationState.idle);
      _clearStatus(conversationId);
    } catch (_) {
      final session = getSession(conversationId);
      session.value = session.value.copyWith(state: ConversationState.idle);
      _clearStatus(conversationId);
    } finally {
      _connecting.remove(conversationId);
    }
  }

  /// Reattach the currently-viewed conversation and refresh the global
  /// status stream when the tab becomes visible again.
  Future<void> reconnectVisible([String? conversationId]) async {
    if (!_connected) return;

    connectStatusStream();

    if (conversationId != null && conversationId.isNotEmpty) {
      await reconnect(conversationId, force: true);
    } else {
      // No explicit conversation: force-reconnect every session that is
      // stuck processing without a live socket.
      final stuck = <String>[];
      for (final entry in _sessions.entries) {
        if (entry.value.value.state == ConversationState.processing &&
            !_activeStreams.containsKey(entry.key)) {
          stuck.add(entry.key);
        }
      }
      for (final id in stuck) {
        await reconnect(id, force: true);
      }
    }
  }

  /// Remove a conversation's entry from [conversationStatuses] when the
  /// global view is known to be stale (e.g. after an SSE abort).
  void _clearStatus(String conversationId) {
    final current = conversationStatuses.value;
    if (!current.containsKey(conversationId)) return;
    final updated = Map<String, ConversationStatus>.from(current);
    updated.remove(conversationId);
    _setStatuses(updated);
  }

  /// Assign [conversationStatuses] only when the content actually changed.
  void _setStatuses(Map<String, ConversationStatus> updated) {
    final current = conversationStatuses.value;
    if (current.length == updated.length) {
      var same = true;
      for (final entry in updated.entries) {
        final existing = current[entry.key];
        if (existing == null || !existing.sameAs(entry.value)) {
          same = false;
          break;
        }
      }
      if (same) return;
    }
    conversationStatuses.value = updated;
  }

  /// Called from the app lifecycle observer when the app resumes.
  Future<void> handleAppResumed() async {
    _statusStreamSubscription?.cancel();
    _statusStreamSubscription = null;
    connectStatusStream();
    await reconnectVisible();
  }

  bool _connected = false;

  /// Call from build() — safe to call repeatedly, only connects once.
  void ensureConnected() {
    if (_connected) return;
    _connected = true;
    connectStatusStream();
  }

  /// Tear down every live SSE/status stream and reset connection state.
  void disconnect() {
    _connected = false;
    _statusWatchdogTimer?.cancel();
    _statusWatchdogTimer = null;
    _statusStreamSubscription?.cancel();
    _statusStreamSubscription = null;
    for (final sub in _activeStreams.values) {
      sub.cancel();
    }
    _activeStreams.clear();
    _connecting.clear();
    for (final session in _sessions.values) {
      session.dispose();
    }
    _sessions.clear();
    conversationStatuses.value = {};
  }

  /// True when the current token was rejected (401). Forces a clean logout
  /// instead of retrying.
  void _handleUnauthorized() {
    debugPrint('[ChatService] Token rejected (401) — signing out');
    disconnect();
    AuthService().signOut();
  }

  /// Connect to the global status stream. Call once on app start (after auth).
  Future<void> connectStatusStream() async {
    if (!_connected) return;

    await refreshToolMetadata();

    if (!_connected) return;

    _statusStreamSubscription?.cancel();

    _lastStatusEventAt = DateTime.now();
    _armStatusWatchdog();

    try {
      final stream = await _api.connectStatusStream();
      _statusStreamSubscription = stream.listen(
        (data) {
          _lastStatusEventAt = DateTime.now();
          final conversationId = data['conversation_id'] as String? ?? '';
          if (conversationId.isEmpty) return;

          final known = _conversationsNotifier?.state.conversations
                  .any((c) => c.id == conversationId) ??
              false;
          if (!known) {
            _conversationsNotifier?.refresh();
          }

          // Handle server-generated title/icon pushed via status stream
          final title = data['title'] as String?;
          final icon = data['icon'] as String?;
          final modelSelectedJson = data['model_selected'];
          ModelSelected? incomingModelSelected;
          if (modelSelectedJson is Map) {
            try {
              incomingModelSelected = ModelSelected.fromJson(
                Map<String, dynamic>.from(modelSelectedJson),
              );
            } catch (_) {
              // Malformed payload — skip the merge rather than poisoning state.
            }
          }
          if ((title != null && title.isNotEmpty) ||
              (icon != null && icon.isNotEmpty) ||
              incomingModelSelected != null) {
            _conversationsNotifier?.updateConversationMetaData(
              conversationId: conversationId,
              title: title,
              icon: icon,
              modelSelected: incomingModelSelected,
            );
          }

          final status = ConversationStatus(
            state: data['state'] as String? ?? 'idle',
            activity: data['activity'] as String? ?? '',
            toolName: data['tool_name'] as String? ?? '',
          );

          final updated = Map<String, ConversationStatus>.from(conversationStatuses.value);
          if (status.isIdle) {
            updated.remove(conversationId);
          } else {
            updated[conversationId] = status;
          }
          _setStatuses(updated);

          if (!status.isIdle &&
              _sessions.containsKey(conversationId) &&
              !_activeStreams.containsKey(conversationId) &&
              _sessions[conversationId]!.value.state !=
                  ConversationState.processing) {
            reconnect(conversationId);
          }
        },
        onError: (e) {
          debugPrint('[ChatService] Status stream error: $e');
          if (!_connected) return;
          Future.delayed(const Duration(seconds: 5), connectStatusStream);
        },
        onDone: () {
          if (!_connected) return;
          Future.delayed(const Duration(seconds: 2), connectStatusStream);
        },
      );
    } catch (e) {
      if (e is APIException && e.statusCode == 401) {
        _handleUnauthorized();
        return;
      }
      if (!_connected) return;
      debugPrint('[ChatService] Failed to connect status stream: $e — retrying in 5s');
      Future.delayed(const Duration(seconds: 5), connectStatusStream);
    }
  }

  /// Idle watchdog for the global status stream.
  void _armStatusWatchdog() {
    _statusWatchdogTimer?.cancel();
    _statusWatchdogTimer = Timer.periodic(const Duration(seconds: 15), (_) {
      if (!_connected) return;
      final hasActive = conversationStatuses.value.isNotEmpty ||
          _activeStreams.isNotEmpty;
      if (!hasActive) return;
      final silentFor = DateTime.now().difference(_lastStatusEventAt);
      if (silentFor < _statusStreamIdleTimeout) return;
      debugPrint(
          '[ChatService] Status stream silent for ${silentFor.inSeconds}s — reconnecting');
      _statusStreamSubscription?.cancel();
      _statusStreamSubscription = null;
      connectStatusStream();
    });
  }

  // --- Internal ---

  void _connectSSE(
    String initialConversationId,
    Stream<SSEEvent> stream,
    ModelSelected? modelSelected, {
    MiniApp? miniApp,
  }) {
    _disconnectSSE(initialConversationId);

    String currentId = initialConversationId;

    final subscription = stream.listen(
      (event) {
        currentId = _handleSSEEvent(currentId, event, modelSelected, miniApp: miniApp);
      },
      onError: (error) {
        debugPrint('[ChatService] SSE error for $currentId: $error');
        final session = getSession(currentId);
        session.value = session.value.copyWith(
          state: ConversationState.idle,
          error: error.toString(),
        );
        final completer = _pendingIdCompleters.remove(currentId);
        if (completer != null && !completer.isCompleted) completer.complete(null);
        _activeStreams.remove(currentId);
        _clearStatus(currentId);
        final convId = currentId;
        Future.delayed(const Duration(seconds: 2), () {
          if (!_activeStreams.containsKey(convId)) {
            reconnect(convId);
          }
        });
      },
      onDone: () {
        _activeStreams.remove(currentId);
      },
    );

    _activeStreams[initialConversationId] = subscription;
  }

  void _disconnectSSE(String conversationId) {
    _activeStreams[conversationId]?.cancel();
    _activeStreams.remove(conversationId);
  }

  /// Handles a single SSE event. Returns the (potentially updated) conversation ID
  /// to be used for subsequent events from the same stream.
  String _handleSSEEvent(
    String conversationId,
    SSEEvent event,
    ModelSelected? modelSelected, {
    MiniApp? miniApp,
  }) {
    final session = getSession(conversationId);

    // Detect new conversation ID from server (for new conversations)
    if (event.conversationId.isNotEmpty &&
        event.conversationId != conversationId &&
        session.value.resolvedConversationId == null) {
      final realId = event.conversationId;
      session.value = session.value.copyWith(resolvedConversationId: realId);

      if (modelSelected != null) {
        _conversationsNotifier?.createConversation(
          id: realId,
          title: event.title ?? 'New Chat',
          modelSelected: modelSelected,
          miniApp: miniApp,
        );
      }

      _sessions[realId] = session;
      _sessions.remove(conversationId);
      if (_activeStreams.containsKey(conversationId)) {
        _activeStreams[realId] = _activeStreams.remove(conversationId)!;
      }

      final completer = _pendingIdCompleters.remove(conversationId);
      if (completer != null && !completer.isCompleted) {
        completer.complete(realId);
      }

      conversationId = realId;
    }

    // Update title if received
    if (event.title != null && event.title!.isNotEmpty) {
      session.value = session.value.copyWith(title: event.title);
    }

    if (event.modelSelected != null) {
      _conversationsNotifier?.updateConversationMetaData(
        conversationId: conversationId,
        modelSelected: event.modelSelected,
      );
    }

    switch (event.type) {
      case 'text':
        final items = List<StreamItem>.from(session.value.items);
        if (items.isNotEmpty && items.last.type == 'text') {
          items[items.length - 1] = StreamItem(
            type: 'text',
            text: items.last.text + (event.content ?? ''),
          );
        } else {
          items.add(StreamItem(type: 'text', text: event.content ?? ''));
        }
        session.value = session.value.copyWith(
          items: items,
          model: event.model ?? session.value.model,
          totalTokens: event.totalTokens ?? session.value.totalTokens,
        );
        break;

      case 'tool_use':
        final items = List<StreamItem>.from(session.value.items);
        items.add(StreamItem(
          type: 'tool_use',
          toolCall: event.toolCall,
          isServer: event.isServer,
        ));
        if (event.toolCall != null) {
          final toolsMap = modelSelected?.text?.tools;
          final isAsk = toolsMap != null && toolsMap[event.toolCall!.function.name] == 'ask';
          // The device channel owns this call: the server dispatched it to the
          // app holding the live claim and is blocked on that app's answer.
          // Queuing it here would make a viewer (a web tab, a phone, a second
          // window) validate it against ITS tools, fail — a web tab has no
          // device shell — and POST the refusal back, which resumes the loop
          // and cancels the dispatch. Render the chip, execute nothing.
          if (isAsk || event.isServer || event.deviceDispatched) {
            session.value = session.value.copyWith(items: items);
          } else {
            session.value = session.value.copyWith(
              items: items,
              pendingClientTools: [...session.value.pendingClientTools, event.toolCall!],
            );
          }
        }
        break;

      case 'tool_result':
        final items = List<StreamItem>.from(session.value.items);
        items.add(StreamItem(
          type: 'tool_result',
          toolCallId: event.toolCallId,
          toolResult: event.toolResult,
          isServer: event.isServer,
        ));
        session.value = session.value.copyWith(items: items);
        break;

      case 'state_change':
        final newState = conversationStateFromString(event.state);
        session.value = session.value.copyWith(state: newState);

        if (newState == ConversationState.waitingForTool &&
            session.value.pendingClientTools.isNotEmpty) {
          ModelSelected? effective = modelSelected;
          if (effective == null) {
            final convs = _conversationsNotifier?.state.conversations;
            if (convs != null) {
              for (final c in convs) {
                if (c.id == conversationId) {
                  effective = c.modelSelected;
                  break;
                }
              }
            }
          }
          if (effective != null) {
            _executeClientTools(conversationId, effective);
          }
        }
        break;

      case 'done':
        _finalizeSession(conversationId, event.title);
        break;

      case 'error':
        session.value = session.value.copyWith(
          state: ConversationState.idle,
          error: event.content,
        );
        final completer = _pendingIdCompleters.remove(conversationId);
        if (completer != null && !completer.isCompleted) {
          completer.complete(null);
        }
        break;
    }

    return conversationId;
  }

  /// Builds the same client-side tool definition list the server received in
  /// this request, so we can validate tool-call args against the very
  /// schemas the LLM was shown.
  List<Map<String, dynamic>> _currentClientToolDefs(ModelSelected modelSelected) {
    final skillNames = _skills.getSkillNames();
    final attachedFolder = _folderFromModel(modelSelected);
    return [
      ..._mcp.getToolList(),
      if (skillNames.isNotEmpty) _skills.getToolDefinition(),
      if (attachedFolder != null) ..._filesystem.getToolDefinitions(),
      if (_isDesktop)
        _shell.getToolDefinition(attachedFolder: attachedFolder),
    ];
  }

  /// Strict-validate args for a client-side tool call against its declared
  /// schema. Returns null when valid, or an LLM-facing error string.
  ///
  /// Thin delegate onto the shared helper (client_tool_validation.dart), which
  /// the device channel also uses. Kept as a method so the chat's two dispatch
  /// sites (stream-driven and the resume-on-open path) stay readable, and so
  /// chat behaviour is byte-identical: the rules and the error wording did not
  /// move, only their home, so the model reads the same "unknown parameter(s)
  /// [...]" string it always did.
  String? _validateClientToolArgs(
    ToolCall toolCall,
    List<Map<String, dynamic>> defs,
  ) => validateClientToolArgs(toolCall, defs);

  /// Execute client-side (MCP) tools and submit results back to server.
  Future<void> _executeClientTools(
    String conversationId,
    ModelSelected modelSelected,
  ) async {
    final session = getSession(conversationId);

    Conversation? liveConv;
    final convs = _conversationsNotifier?.state.conversations;
    if (convs != null) {
      for (final c in convs) {
        if (c.id == conversationId) {
          liveConv = c;
          break;
        }
      }
    }
    final liveModelSelected = liveConv?.modelSelected ?? modelSelected;

    // Same arbitration as the resume path: the lock holder runs the tools, and
    // an unowned conversation is run here (folder-attach claims the lock, so a
    // chat that needs client tools is locked by the time tools can arrive).
    if (clientToolOwnership(
          lockId: liveModelSelected.clientLock?.id,
          myId: ClientIdentity().id,
        ) ==
        ClientToolOwnership.defer) {
      session.value =
          session.value.copyWith(pendingClientTools: const []);
      return;
    }
    modelSelected = liveModelSelected;

    final toolCalls = List<ToolCall>.from(session.value.pendingClientTools);
    final results = <Message>[];
    final toolDefs = _currentClientToolDefs(modelSelected);

    // Results computed earlier whose POST failed. They belong to this same
    // turn, so they are merged into this batch (in tool_call order) instead of
    // re-executing the calls. The provider requires every tool_call of the turn
    // to be answered, so partial batches are not an option.
    final storedById = <String, Message>{};
    for (final m in session.value.undeliveredToolResults ?? const <Message>[]) {
      final id = m.toolCallId;
      if (id != null && id.isNotEmpty) storedById[id] = m;
    }
    for (final tc in toolCalls) {
      final m = storedById[tc.id];
      if (m != null) results.add(m);
    }

    for (final toolCall in toolCalls) {
      final validationError = _validateClientToolArgs(toolCall, toolDefs);
      if (validationError != null) {
        results.add(Message.toolResult(
          toolCallId: toolCall.id,
          name: toolCall.function.name,
          result: validationError,
        ));
        continue;
      }
      try {
        if (toolCall.function.name == 'retrieve_skill') {
          final args = jsonDecode(
            toolCall.function.arguments.isEmpty
                ? '{}'
                : toolCall.function.arguments,
          );
          // Bounded: getSkillsPath() (path_provider) and File.readAsString()
          // have no bound of their own, and on a sleeping share they park —
          // which strands this whole batch (see client_tool_timeout.dart).
          final content = await runClientToolBounded(
            toolCall.function.name,
            () => _skills.executeRetrieveSkill(
              args['skill_name'] as String? ?? '',
              args['file_name'] as String?,
            ),
          );
          results.add(Message.toolResult(
            toolCallId: toolCall.id,
            name: toolCall.function.name,
            result: content,
          ));
          continue;
        }

        if (toolCall.function.name == FilesystemService.readToolName ||
            toolCall.function.name == FilesystemService.writeToolName) {
          final args = jsonDecode(
            toolCall.function.arguments.isEmpty
                ? '{}'
                : toolCall.function.arguments,
          ) as Map<String, dynamic>;
          final root = _folderFromModel(modelSelected);
          // Bounded: _resolveRoot's probe is time-boxed and fs ops run on a
          // worker isolate with a bound, but this outer bound is what keeps
          // the batch answerable — a stranded call blocks every tool result
          // in it, not just its own (see client_tool_timeout.dart).
          final result = await runClientToolBounded(
            toolCall.function.name,
            () => toolCall.function.name ==
                    FilesystemService.readToolName
                ? _filesystem.executeFsRead(root, args)
                : _filesystem.executeFsWrite(root, args),
          );
          results.add(Message.toolResult(
            toolCallId: toolCall.id,
            name: toolCall.function.name,
            result: result,
          ));
          continue;
        }

        if (toolCall.function.name == ShellService.toolName) {
          final args = jsonDecode(
            toolCall.function.arguments.isEmpty
                ? '{}'
                : toolCall.function.arguments,
          ) as Map<String, dynamic>;
          final root = _folderFromModel(modelSelected);
          final result = await runClientToolBounded(
            toolCall.function.name,
            () => _shell.executeShellExec(root, args),
          );
          results.add(Message.toolResult(
            toolCallId: toolCall.id,
            name: toolCall.function.name,
            result: result,
          ));
          continue;
        }

        final serverName = _mcp.getToolServerName(toolCall.function.name);
        if (serverName == null) {
          results.add(Message.toolResult(
            toolCallId: toolCall.id,
            name: toolCall.function.name,
            result: 'Error: MCP server not found for tool ${toolCall.function.name}',
          ));
          continue;
        }

        final args = jsonDecode(
          toolCall.function.arguments.isEmpty
              ? '{}'
              : toolCall.function.arguments,
        );
        // Bounded: start() for a stateful MCP server spawns its child, and on
        // Windows that spawn has no bound on master — a binary on a sleeping
        // share wedges it and strands the batch (see client_tool_timeout.dart
        // and the process.dart bounds in PR #185).
        final response = await runClientToolBoundedJson(
          toolCall.function.name,
          () => _mcp.serverManager.sendRequest(
            serverName,
            'tools/call',
            {'name': MCPService.bareToolName(toolCall.function.name), 'arguments': args},
            conversationId,
          ),
        );

        results.add(Message.toolResult(
          toolCallId: toolCall.id,
          name: toolCall.function.name,
          result: response,
        ));
      } catch (e) {
        results.add(Message.toolResult(
          toolCallId: toolCall.id,
          name: toolCall.function.name,
          result: 'Error: $e',
        ));
      }
    }

    // Drop the stored results this batch consumed (all of them: a result for a
    // call the server no longer waits on is stale, and keeping it would make a
    // later resume re-submit work that is already in the DB).
    if (storedById.isNotEmpty) {
      session.value =
          session.value.copyWith(clearUndeliveredToolResults: true);
    }

    if (results.isNotEmpty) {
      modelSelected = _stampClientLock(modelSelected, conversationId);

      for (final result in results) {
        // Results redelivered from `undeliveredToolResults` were already added
        // when their POST first failed; adding them again would duplicate the
        // chip in the UI.
        if (result.toolCallId != null && storedById.containsKey(result.toolCallId)) {
          continue;
        }
        _conversationsNotifier?.addMessage(
          conversationId: conversationId,
          message: result,
        );
      }

      await submitToolResults(
        conversationId: conversationId,
        toolResults: results,
        modelSelected: modelSelected,
      );
    }
  }

  /// Handle user approval/denial of "ask" tools.
  Future<void> approveTools({
    required String conversationId,
    required ModelSelected modelSelected,
    required Map<String, bool> decisions,
    required List<ToolCall> askTools,
  }) async {
    if (askTools.isEmpty) return;

    final session = getSession(conversationId);
    session.value = session.value.copyWith(
      state: ConversationState.processing,
    );

    final serverApprovals = <Map<String, dynamic>>[];
    final clientAskTools = <ToolCall>[];

    for (final toolCall in askTools) {
      final approved = decisions[toolCall.id] ?? false;
      final name = toolCall.function.name;
      final isClientTool = _mcp.getToolServerName(name) != null
          || name == 'retrieve_skill'
          || name == FilesystemService.readToolName
          || name == FilesystemService.writeToolName
          || name == ShellService.toolName;
      if (isClientTool) {
        clientAskTools.add(toolCall);
      } else {
        serverApprovals.add({
          'tool_call_id': toolCall.id,
          'tool_name': toolCall.function.name,
          'arguments': toolCall.function.arguments,
          'approved': approved,
        });
      }
    }

    final clientResults = <Message>[];
    final clientToolDefs = _currentClientToolDefs(modelSelected);
    for (final toolCall in clientAskTools) {
      final approved = decisions[toolCall.id] ?? false;
      if (approved) {
        final validationError = _validateClientToolArgs(toolCall, clientToolDefs);
        if (validationError != null) {
          clientResults.add(Message.toolResult(
            toolCallId: toolCall.id, name: toolCall.function.name, result: validationError,
          ));
          continue;
        }
        try {
          if (toolCall.function.name == 'retrieve_skill') {
            final args = jsonDecode(
              toolCall.function.arguments.isEmpty ? '{}' : toolCall.function.arguments,
            );
            final content = await runClientToolBounded(
              toolCall.function.name,
              () => _skills.executeRetrieveSkill(
                args['skill_name'] as String? ?? '',
                args['file_name'] as String?,
              ),
            );
            clientResults.add(Message.toolResult(
              toolCallId: toolCall.id, name: toolCall.function.name, result: content,
            ));
          } else if (toolCall.function.name == FilesystemService.readToolName ||
              toolCall.function.name == FilesystemService.writeToolName) {
            final args = jsonDecode(
              toolCall.function.arguments.isEmpty ? '{}' : toolCall.function.arguments,
            ) as Map<String, dynamic>;
            final root = _folderFromModel(modelSelected);
            final result = await runClientToolBounded(
              toolCall.function.name,
              () => toolCall.function.name == FilesystemService.readToolName
                  ? _filesystem.executeFsRead(root, args)
                  : _filesystem.executeFsWrite(root, args),
            );
            clientResults.add(Message.toolResult(
              toolCallId: toolCall.id, name: toolCall.function.name, result: result,
            ));
          } else if (toolCall.function.name == ShellService.toolName) {
            final args = jsonDecode(
              toolCall.function.arguments.isEmpty ? '{}' : toolCall.function.arguments,
            ) as Map<String, dynamic>;
            final root = _folderFromModel(modelSelected);
            final result = await runClientToolBounded(
              toolCall.function.name,
              () => _shell.executeShellExec(root, args),
            );
            clientResults.add(Message.toolResult(
              toolCallId: toolCall.id, name: toolCall.function.name, result: result,
            ));
          } else {
            final serverName = _mcp.getToolServerName(toolCall.function.name)!;
            final args = jsonDecode(
              toolCall.function.arguments.isEmpty ? '{}' : toolCall.function.arguments,
            );
            final response = await runClientToolBoundedJson(
              toolCall.function.name,
              () => _mcp.serverManager.sendRequest(
                serverName, 'tools/call',
                {'name': MCPService.bareToolName(toolCall.function.name), 'arguments': args},
                conversationId,
              ),
            );
            clientResults.add(Message.toolResult(
              toolCallId: toolCall.id, name: toolCall.function.name, result: response,
            ));
          }
        } catch (e) {
          clientResults.add(Message.toolResult(
            toolCallId: toolCall.id, name: toolCall.function.name, result: 'Error: $e',
          ));
        }
      } else {
        clientResults.add(Message.toolResult(
          toolCallId: toolCall.id, name: toolCall.function.name,
          result: 'Tool call rejected by user.',
        ));
      }
    }

    if (serverApprovals.isNotEmpty) {
      if (clientResults.isNotEmpty) {
        for (final result in clientResults) {
          _conversationsNotifier?.addMessage(conversationId: conversationId, message: result);
        }
        await submitToolResults(
          conversationId: conversationId,
          toolResults: clientResults,
          modelSelected: modelSelected,
        );
      }
      try {
        final skillNames = _skills.getSkillNames();
        final attachedFolder = _folderFromModel(modelSelected);
        final stream = await _api.approveTools(
          conversationId: conversationId,
          approvals: serverApprovals,
          modelSelected: modelSelected,
          clientSideTools: [
            ..._mcp.getToolList(),
            if (skillNames.isNotEmpty) _skills.getToolDefinition(),
            if (attachedFolder != null) ..._filesystem.getToolDefinitions(),
            if (_isDesktop)
              _shell.getToolDefinition(attachedFolder: attachedFolder),
          ],
          availableSkills: skillNames,
        );
        _connectSSE(conversationId, stream, modelSelected);
      } catch (e) {
        session.value = session.value.copyWith(
          state: ConversationState.idle, error: e.toString(),
        );
      }
    } else if (clientResults.isNotEmpty) {
      for (final result in clientResults) {
        _conversationsNotifier?.addMessage(conversationId: conversationId, message: result);
      }
      await submitToolResults(
        conversationId: conversationId,
        toolResults: clientResults,
        modelSelected: modelSelected,
      );
    }
  }

  /// After a stream ends, reload conversation from server and reset session.
  Future<void> _finalizeSession(String conversationId, String? title) async {
    final session = getSession(conversationId);
    final resolvedId = session.value.resolvedConversationId ?? conversationId;

    // Reload the persisted conversation BEFORE dropping the streaming
    // overlay. The old order cleared `items` first and then fired the reload
    // un-awaited: between the two the chat had no streaming content AND no
    // DB messages, so the reply vanished and the history looked blank until a
    // later refresh brought it back ("history disappears, I have to reopen /
    // restart"). If the reload failed outright, the assistant reply was gone
    // from the screen for good.
    var loaded = false;
    if (resolvedId.isNotEmpty) {
      loaded = await (_conversationsNotifier?.loadConversation(resolvedId) ??
          Future<bool>.value(false));
    }

    if (loaded || resolvedId.isEmpty) {
      session.value = ChatSessionState(
        state: ConversationState.idle,
        resolvedConversationId: session.value.resolvedConversationId,
      );
    } else {
      // Snapshot fetch failed — keep the streamed reply visible instead of
      // blanking the conversation. It is already persisted server-side, so
      // the next open/reconnect will render it from the DB.
      session.value = session.value.copyWith(state: ConversationState.idle);
    }
  }
}
