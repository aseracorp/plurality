package ai

import (
	"sync"
	"time"
)

// clientToolTimeoutMemoWindow is how long a conversation stays in
// "device just failed to answer" mode after the stall watchdog synthesized a
// client-tool timeout. One full stall budget: during it, dispatching another
// device call is known to cost another 90s of dead waiting; after it the
// device is given another chance (the wedge may have cleared — the blocked
// isolate finished, the laptop woke, the user re-attached).
const clientToolTimeoutMemoWindow = clientToolStallTimeout

// clientToolTimeoutMemo remembers, per conversation AND per user, the last time
// a device failed to answer a client-side tool call.
//
// The failure mode it bounds is the one production showed on 2026-11-16: the
// device's UI isolate parks on a syscall (sleeping Tailscale/SMB/OneDrive
// share, blocked binary), so EVERY client tool call from then on goes unpaid —
// the watchdog fires, synthesizes a timeout, relaunches the loop, the model
// issues the next device call, and the loop pays the full 90s stall again, per
// iteration, with a provider round-trip on top. The client-side fix (#178/#175)
// bounds individual syscalls, but a wedge that predates it — or one from an
// older deployed client — still leaves the server spending 90s per tool call on
// a device that cannot answer.
//
// Failing fast in this window is safe: the message tells the model exactly why,
// tells it to use a server-side tool, and the window expires so a recovered
// device is usable again without any user action.
//
// Why the user key exists (production 2026-12-07): the wedge is a property of
// the DEVICE, not of a conversation. One app, one isolate, one io-worker pool.
// With only the conversation key, a wedged turn poisoned its own thread and
// nothing else, and when the device answered a later call in that thread the
// clear un-poisoned only that conversation — sibling runs of the same user
// (sub-agents, cron jobs, a second window) kept reading "the device did not
// answer its previous call" for the rest of the window, on a device that had
// demonstrably just answered. The user key makes the memo say what it means:
// this device was unresponsive, and any answered call from it makes it
// responsive again everywhere.
type clientToolTimeoutMemo struct {
	mu     sync.Mutex
	seen   map[string]time.Time
	byUser map[string]time.Time
	// owner maps a memoized conversation to the user whose device stalled, so
	// clearing the device memo can also drop that user's conversation entries.
	owner map[string]string
}

var clientToolTimeouts = &clientToolTimeoutMemo{
	seen:   make(map[string]time.Time),
	byUser: make(map[string]time.Time),
	owner:  make(map[string]string),
}

// memoWindowPrune drops entries older than the window from one map, so the maps
// cannot grow with the number of conversations / users that ever stalled.
func memoWindowPrune(m map[string]time.Time, keep string, now time.Time) {
	for id, at := range m {
		if id != keep && now.Sub(at) > clientToolTimeoutMemoWindow {
			delete(m, id)
		}
	}
}

// note records that the watchdog synthesized a timeout for this conversation
// (and therefore for the device that owns it).
func (m *clientToolTimeoutMemo) note(conversationID, userID string) {
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	if conversationID != "" {
		memoWindowPrune(m.seen, conversationID, now)
		m.seen[conversationID] = now
		if userID != "" {
			m.owner[conversationID] = userID
		}
	}
	if userID != "" {
		memoWindowPrune(m.byUser, userID, now)
		m.byUser[userID] = now
	}
}

// recentlyTimedOut reports whether this conversation's device failed to answer
// a client tool call within the current window — either on this conversation,
// or on any other conversation of the same user.
func (m *clientToolTimeoutMemo) recentlyTimedOut(conversationID, userID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	if conversationID != "" {
		if at, ok := m.seen[conversationID]; ok {
			if now.Sub(at) > clientToolTimeoutMemoWindow {
				delete(m.seen, conversationID)
			} else {
				return true
			}
		}
	}
	if userID != "" {
		if at, ok := m.byUser[userID]; ok {
			if now.Sub(at) > clientToolTimeoutMemoWindow {
				delete(m.byUser, userID)
			} else {
				return true
			}
		}
	}
	return false
}

// clear drops the memo for one conversation and for its user's device. Called
// when a client-side tool result actually arrives from the device: an answered
// call proves the isolate is not parked any more, and every run of that user —
// not just this thread — should dispatch device calls normally again instead of
// fast-failing for the remainder of the window.
func (m *clientToolTimeoutMemo) clear(conversationID, userID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if conversationID != "" {
		delete(m.seen, conversationID)
		delete(m.owner, conversationID)
	}
	if userID != "" {
		delete(m.byUser, userID)
		// The device is answering again, so no thread of this user's is
		// "recently unresponsive" any more — drop their conversation entries
		// too, not just the answering one.
		for id, owner := range m.owner {
			if owner == userID {
				delete(m.seen, id)
				delete(m.owner, id)
			}
		}
	}
}

// reset clears the memo. Exposed for tests only.
func (m *clientToolTimeoutMemo) reset() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.seen = make(map[string]time.Time)
	m.byUser = make(map[string]time.Time)
	m.owner = make(map[string]string)
}

// clientToolDeviceUnresponsive is the fast-fail message served inside the
// memo window. It is deliberately explicit about the diagnosis and the
// remedy, so the model stops re-issuing device calls instead of burning the
// stall budget on each one.
func clientToolDeviceUnresponsive(toolName string) string {
	return "Error: tool '" + toolName + "' was not dispatched. The device client did not answer its previous " +
		"client-side call, so it is frozen, asleep, or offline (a sleeping Tailscale/SMB/OneDrive share " +
		"or a blocked binary does exactly this), and dispatching now would stall for " +
		clientToolStallTimeout.String() + " again. Use a server-side tool instead (e.g. " +
		"system_tools__shell_exec, filesystem_server__fs_read) or ask the user to wake the app / attach a " +
		"local folder. Device calls are retried automatically once the device answers again."
}
