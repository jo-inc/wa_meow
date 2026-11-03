package main

import (
	"testing"
	"time"

	waE2E "go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

// These tests lock in the rule that Jo must never auto-reply to messages that
// WhatsApp replays as offline backlog on (re)connect. Answering backlog would
// message a user's contacts (a stale inbound from a third party) or re-answer
// the user's own old messages. See JO-3500.

func offlineGuardSession() *UserSession {
	return &UserSession{
		UserID:     1,
		Client:     NewLoggedInMockClient(),
		EventChan:  make(chan MessageEvent, 10),
		MediaCache: make(map[string]*mediaCacheEntry),
	}
}

func textMessageEvent(id string, ts time.Time) *events.Message {
	text := "ping"
	return &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{
				Chat:     types.JID{User: "contact", Server: types.DefaultUserServer},
				Sender:   types.JID{User: "contact", Server: types.DefaultUserServer},
				IsFromMe: false,
			},
			ID:        types.MessageID(id),
			Timestamp: ts,
		},
		Message: &waE2E.Message{Conversation: &text},
	}
}

func drained(ch chan MessageEvent) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func TestOfflineSyncWindowSuppressesBacklogReply(t *testing.T) {
	s := offlineGuardSession()
	s.recordConnectedAt()

	// Server announces replay is coming; everything until completion is backlog.
	s.handleEvent(&events.OfflineSyncPreview{Messages: 1})
	s.handleEvent(textMessageEvent("backlog-1", time.Now()))
	if drained(s.EventChan) {
		t.Fatal("backlog message during offline sync must not be routed as a live turn")
	}

	// After completion, a fresh live message is routed normally.
	s.handleEvent(&events.OfflineSyncCompleted{Count: 1})
	s.handleEvent(textMessageEvent("live-1", time.Now()))
	if !drained(s.EventChan) {
		t.Fatal("live message after offline sync completed must be routed")
	}
}

func TestPreConnectTimestampTreatedAsBacklog(t *testing.T) {
	s := offlineGuardSession()
	s.recordConnectedAt()

	// A message sent well before we connected is replayed downtime backlog even
	// if the offline-sync bracket was missed.
	s.handleEvent(textMessageEvent("stale-1", time.Now().Add(-72*time.Hour)))
	if drained(s.EventChan) {
		t.Fatal("message sent before connect must not be routed as a live turn")
	}

	// A near-now message is live and routed.
	s.handleEvent(textMessageEvent("fresh-1", time.Now()))
	if !drained(s.EventChan) {
		t.Fatal("near-now message must be routed")
	}
}

func TestAgeGuardInertWithoutConnect(t *testing.T) {
	// Without a Connected event (connectedAt zero), the age backstop stays off so
	// synthetic-timestamp unit tests and edge cases are not affected.
	s := offlineGuardSession()
	s.handleEvent(textMessageEvent("old-but-ok", time.Unix(1234567890, 0)))
	if !drained(s.EventChan) {
		t.Fatal("with no connect recorded, age backstop must be inert and route the message")
	}
}
