package main

import (
	"bytes"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"testing"
)

// A missing or published session key must never produce an encrypted backup:
// the published key is readable by anyone who obtains the ciphertext.
func TestSessionBackupRefusesPublishedOrMissingKey(t *testing.T) {
	for _, tt := range []struct {
		name string
		key  string
	}{
		{name: "missing key", key: ""},
		{name: "published development key", key: publishedDevelopmentSessionKey},
		{name: "published development key with whitespace", key: " " + publishedDevelopmentSessionKey + "\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				t.Fatalf("backup must not be uploaded without a private key: %s %s", r.Method, r.URL.Path)
			}))
			defer backend.Close()

			manager = NewSessionManager(t.TempDir(), backend.URL, tt.key)
			if manager.encryptKey != nil {
				t.Fatal("expected encrypted session backup to stay disabled")
			}
			if _, err := manager.encrypt([]byte("session")); err == nil {
				t.Fatal("expected encrypt to fail closed without a private key")
			}

			injectMockSession(manager, 91, NewLoggedInMockClient())
			response := httptest.NewRecorder()
			saveSessionHandler(response, httptest.NewRequest(http.MethodPost, "/sessions/save?user_id=91", nil))
			if response.Code != http.StatusBadGateway {
				t.Fatalf("save without a private key = %d, want 502", response.Code)
			}
		})
	}
}

// A genuinely private key still backs up and round-trips.
func TestSessionBackupUsesConfiguredPrivateKey(t *testing.T) {
	key := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32))
	manager = NewSessionManager(t.TempDir(), "", key)
	if manager.encryptKey == nil {
		t.Fatal("expected a configured private key to enable encrypted backup")
	}
	encrypted, err := manager.encrypt([]byte("session"))
	if err != nil {
		t.Fatal(err)
	}
	decrypted, err := manager.decrypt(encrypted)
	if err != nil || string(decrypted) != "session" {
		t.Fatalf("round trip failed: %q err=%v", decrypted, err)
	}
}
