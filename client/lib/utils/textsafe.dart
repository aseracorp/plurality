/// Truncation / first-letter helpers that never split a character.
///
/// Dart strings are UTF-16. Indexing (`s[0]`) and slicing (`s.substring(0, n)`)
/// work on UTF-16 *code units*, so a character outside the Basic Multilingual
/// Plane — an emoji like 💾 (U+1F4BE) — is two code units: a high surrogate and
/// a low surrogate. Cutting at index 1 therefore yields a string holding a
/// LONE high surrogate.
///
/// That is not cosmetic. On the web build the string reaches
/// `ParagraphBuilder.addText`, and the browser text stack rejects it with
/// `Invalid argument(s): string is not well-formed UTF-16`. In the conversation
/// sidebar that throws inside `RenderSuperSliverList` layout, so it throws on
/// every frame and the whole chat screen goes dead — one conversation titled
/// with an emoji makes the app unusable.
///
/// Everything here works on extended grapheme clusters, so a cut can never
/// land inside a character, and combined emoji (skin-tone modifiers, ZWJ
/// sequences, flags) survive whole instead of rendering half a glyph.
library;

import 'package:characters/characters.dart';

/// The first grapheme cluster of [s] — the avatar letter.
///
/// Returns '' for an empty string. Never a lone surrogate.
String firstGrapheme(String s) {
  if (s.isEmpty) return '';
  return s.characters.first;
}

/// The letter to render in a conversation avatar: the first grapheme cluster of
/// [title], uppercased, or '?' when there is nothing renderable.
///
/// `title[0].toUpperCase()` — the shape this replaces — returns a lone high
/// surrogate for a title that starts with an astral emoji, and the web build
/// then dies in text layout. Keep the fallback behaviour of the old
/// `isNotEmpty ? … : '?'` guard in one place instead.
String avatarLetter(String title) {
  final g = firstGrapheme(title);
  if (g.isEmpty) return '?';
  return g.toUpperCase();
}

/// [s] limited to at most [n] grapheme clusters, keeping the head.
String headGraphemes(String s, int n) {
  if (n <= 0) return '';
  if (s.characters.length <= n) return s;
  return s.characters.take(n).string;
}

/// [s] limited to at most [n] grapheme clusters, keeping the tail.
String tailGraphemes(String s, int n) {
  if (n <= 0) return '';
  if (s.characters.length <= n) return s;
  return s.characters.takeLast(n).string;
}

/// [s] cut to [n] grapheme clusters with an appended [suffix] when it was cut.
String ellipsize(String s, int n, {String suffix = '...'}) {
  if (n <= 0) return s.isEmpty ? '' : suffix;
  if (s.characters.length <= n) return s;
  return '${headGraphemes(s, n)}$suffix';
}

/// Whether [s] is well-formed UTF-16, i.e. every surrogate has its pair
/// adjacent. The web text stack requires this; test/textsafe_test.dart uses it
/// to assert the defect this library exists to prevent.
bool isWellFormedUtf16(String s) {
  final units = s.codeUnits;
  for (var i = 0; i < units.length; i++) {
    final c = units[i];
    if (c >= 0xD800 && c <= 0xDBFF) {
      // high surrogate: must be followed by a low surrogate
      if (i + 1 >= units.length) return false;
      final next = units[i + 1];
      if (next < 0xDC00 || next > 0xDFFF) return false;
      i++;
    } else if (c >= 0xDC00 && c <= 0xDFFF) {
      // low surrogate with no high surrogate in front of it
      return false;
    }
  }
  return true;
}

/// Char bound on text handed to the native text layout, with head/tail kept.
///
/// The Windows client (2.0.10.25, nb03) dies inside flutter_windows.dll with
/// `0xc0000409` at a constant offset (`0xf53818`, in `.text`) — a stack-buffer
/// overrun in the engine's text layout. Eighteen identical events over three
/// days, every one right after a device tool call whose payload was tens to
/// hundreds of KB (`fs_write` with a 40 KB `content`, `shell_exec` echoing a
/// 186 KB attachment, MCP results, and the chat rendering them). The engine
/// DLL is stripped and ships no PDB, so the exact frame cannot be named; what
/// we control is how much text reaches it.
///
/// Rendering a 180 KB tool result as one `SelectableText` is not a feature:
/// the layout is unscrollable, invisible in practice, and it is the one input
/// that scales with untrusted payload size. Keep the informative ends and say
/// what was cut.
const int renderCapChars = 8000;

/// [s] limited to at most [maxChars] characters, keeping head and tail, with a
/// banner naming how much was dropped. Strings within the bound are returned
/// unchanged, so normal tool calls render exactly as before.
String capForRender(String s, {int maxChars = renderCapChars}) {
  if (maxChars <= 0 || s.length <= maxChars) return s;
  final keep = _keepBudget(maxChars, 40);
  final head = keep ~/ 2;
  final tail = keep - head;
  final dropped = s.length - keep;
  return '${_cutHead(s, head)}\n\n… $dropped Zeichen gekürzt …\n\n'
      '${_cutTail(s, tail)}';
}

/// Char bound on a device tool result POSTed to the server, head/tail kept.
///
/// The result string is what the LLM reads, so it stays generous — but it must
/// be bounded: an unbounded MCP `tools/call` reply or a 200 KB `fs_read`
/// travels to the server, is stored as a message row, and is broadcast back to
/// every viewer of the conversation, i.e. straight into the native text layout
/// that crashes on payloads this size. Same shape as the server's own tool
/// result bound, so a device call is not privileged over a server one.
const int transportCapChars = 60000;

/// [s] limited to at most [maxChars] characters, head and tail kept, with a
/// banner naming the dropped size. Untouched below the bound.
String capForTransport(String s, {int maxChars = transportCapChars}) {
  if (maxChars <= 0 || s.length <= maxChars) return s;
  final keep = _keepBudget(maxChars, 60);
  final head = (keep * 2) ~/ 3;
  final tail = keep - head;
  final dropped = s.length - keep;
  return '${_cutHead(s, head)}\n\n… $dropped chars truncated '
      '(result capped at $maxChars) …\n\n${_cutTail(s, tail)}';
}

/// Char bound on a chat bubble's markdown body. Larger than [renderCapChars]
/// (a real long answer should render whole), far below what the native layout
/// is asked to lay out in one sliver.
const int messageRenderCapChars = 60000;

/// [maxChars] minus the [banner] allowance, never below 1 — a caller may pass
/// a tiny bound, and `substring` on a negative length throws.
int _keepBudget(int maxChars, int banner) =>
    maxChars > banner ? maxChars - banner : maxChars;

/// Head of [s], [n] code units, snapped back to a grapheme boundary so a cut
/// cannot leave a lone surrogate (the engine rejects that text).
String _cutHead(String s, int n) {
  if (n >= s.length) return s;
  final cut = s.characters.take(n).string;
  return isWellFormedUtf16(cut) ? cut : headGraphemes(s, n - 1);
}

/// Tail of [s], [n] code units, snapped to a grapheme boundary.
String _cutTail(String s, int n) {
  if (n >= s.length) return s;
  final cut = s.characters.takeLast(n).string;
  return isWellFormedUtf16(cut) ? cut : tailGraphemes(s, n - 1);
}
