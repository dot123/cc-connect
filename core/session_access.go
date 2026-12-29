package core

import "strings"

// SessionAccessPolicy lets an adapter describe its authenticated conversation
// keys without teaching core about platform-specific ID formats.
type SessionAccessPolicy interface {
	SessionIsShared(sessionKey string) bool
	SessionActorAllowed(sessionKey, userID string) bool
}

func sessionActorAllowed(p Platform, key, userID string) bool {
	policy, ok := p.(SessionAccessPolicy)
	return !ok || policy.SessionActorAllowed(key, userID)
}

func (e *Engine) platformForSessionKey(key string) Platform {
	for _, p := range e.platformSnapshot() {
		if p.Name() == extractPlatformName(key) {
			return p
		}
	}
	return nil
}

// setTurnActorLocked prevents one member's "allow all" consent from leaking
// into another member's later turn in an explicitly shared conversation.
// The caller must hold state.mu.
func (state *interactiveState) setTurnActorLocked(actor string) {
	if state.currentActorID != actor {
		state.approveAll = false
	}
	state.currentActorID = actor
}

func sharedSessionCommand(source Platform, key, command string) bool {
	switch command {
	case "bg", "fg", "list", "switch", "history", "delete", "search", "name", "current", "delete-mode":
	default:
		return false
	}
	policy, ok := source.(SessionAccessPolicy)
	return ok && policy.SessionIsShared(key)
}

// A prompt's actor is captured when the turn starts, not inferred from a shared
// conversation key or from a card's embedded values. Legacy adapters retain
// their existing behavior for ownerless prompts until they provide a policy.

// engineSyntheticUser reports whether a message was dispatched by the engine's
// own schedulers (cron/timer/heartbeat) rather than a platform user. Those
// dispatches act on behalf of the session creator — the creator IS the
// requester — so the requester-only card gate must not reject them (its job is
// blocking strangers from answering another user's permission/card prompts,
// not blocking engine-initiated job turns).
func engineSyntheticUser(userID string) bool {
	switch userID {
	case "cron", "timer", "heartbeat":
		return true
	}
	return false
}

// sessionKeyUserSegment extracts the user segment of a "platform:chat:user" key.
// Unknown shapes return "" (the actor gate then falls back to its default).
func sessionKeyUserSegment(key string) string {
	parts := strings.SplitN(key, ":", 3)
	if len(parts) != 3 {
		return ""
	}
	return parts[2]
}
func promptActorAllowed(p Platform, owner, actor string) bool {
	if owner != "" {
		return actor == owner
	}
	_, strict := p.(SessionAccessPolicy)
	return !strict
}

// activeSessionOwned also covers persisted active bindings created before
// session command filtering was enforced. A fresh local session has no provider
// transcript yet; an existing transcript must have an unambiguous owner.
func (e *Engine) activeSessionOwned(sm *SessionManager, key string) bool {
	if sm == nil || key == "" {
		return false
	}
	id := sm.GetOrCreateActive(key).GetAgentSessionID()
	if id == "" {
		return true
	}
	_, owned := sm.OwnedAgentSessionIDs(key)[id]
	return owned
}
