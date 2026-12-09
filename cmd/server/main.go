package main

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	sentry "github.com/getsentry/sentry-go"
	// prometheus client imported via metrics.go
	_ "github.com/mattn/go-sqlite3"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waMmsRetry"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

// baileysTransport wraps http.RoundTripper to mimic Baileys HTTP behavior
// Baileys only sends Origin header, not Referer - and no User-Agent
type baileysTransport struct {
	base http.RoundTripper
}

func (t *baileysTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	// RoundTrippers must not mutate the caller's request. Clone both the request
	// and headers before applying the WhatsApp Web media fingerprint.
	mediaReq := req.Clone(req.Context())
	mediaReq.Header = req.Header.Clone()
	mediaReq.Header.Del("Referer")
	mediaReq.Header.Del("User-Agent")
	log.Printf("[media/http] Request: %s, Headers: Origin=%s", mediaReq.URL.Host, mediaReq.Header.Get("Origin"))
	return t.base.RoundTrip(mediaReq)
}

type SessionManager struct {
	sessions            map[int]*UserSession
	numberSessions      map[int]*numberSessionState
	pairingAttemptMu    sync.Mutex
	inboxMu             sync.Mutex
	mu                  sync.RWMutex
	dataDir             string
	adminToken          string
	numberRegistryErr   error
	numberReceiptWriter func(*SessionManager, int, string, deliveryReceipt) error
	joBotURL            string
	joBotInternalToken  string
	encryptKey          []byte
	unloadGrace         time.Duration
	connectReadyWait    time.Duration
	connectReadyPoll    time.Duration
	loadSession         func(int) (*UserSession, error)
}

// PendingMediaRetry stores info needed to complete a media retry download
type PendingMediaRetry struct {
	AudioMsg  *waE2E.AudioMessage
	MediaKey  []byte
	MessageID string
	IsPTT     bool
}

// mediaCacheEntry wraps cached media with a timestamp for TTL eviction
type mediaCacheEntry struct {
	data     []byte
	cachedAt time.Time
}

const (
	mediaCacheTTL            = 5 * time.Minute
	mediaCacheGlobalMaxBytes = 100 * 1024 * 1024
	mediaCacheMaxEntryBytes  = 25 * 1024 * 1024
	mediaCacheEvictInterval  = 30 * time.Second
	defaultUnloadGrace       = 5 * time.Minute
	defaultConnectReadyWait  = 5 * time.Second
	defaultConnectReadyPoll  = 50 * time.Millisecond
)

// mediaCacheBudget is shared by every session in the process. Its mutex is the
// reservation boundary: bytes can never be committed above limit, even when
// different sessions insert concurrently.
type mediaCacheBudget struct {
	mu      sync.Mutex
	limit   int64
	bytes   int64
	entries int64
}

var processMediaCacheBudget = &mediaCacheBudget{limit: mediaCacheGlobalMaxBytes}

type SessionKind string

const (
	UserSessionKind       SessionKind = "user"
	LinqNumberSessionKind SessionKind = "linq_number"
)

type UserSession struct {
	Kind             SessionKind
	UserID           int
	LinqNumberID     int
	Client           WhatsAppClient
	Container        *sqlstore.Container
	DBPath           string
	LastUsed         time.Time
	QRChannel        chan string
	LoginDone        chan bool
	EventChan        chan MessageEvent
	Inbox            *sharedInboxStore           // non-nil only for durable shared-number inbound events
	MediaCache       map[string]*mediaCacheEntry // Cache downloaded media by message ID
	MediaMu          sync.RWMutex
	mediaCacheSize   int64 // Current total bytes in this session's cache
	mediaCacheBudget *mediaCacheBudget
	mediaCacheClosed bool
	// Pending media retries: message ID -> pending retry info
	PendingRetries   map[string]*PendingMediaRetry
	PendingRetriesMu sync.RWMutex
	SendMu           sync.Mutex

	lifecycleMu     sync.Mutex
	sseListeners    int
	zeroListenersAt time.Time
	unloadTimer     *time.Timer
	closed          bool
	closeOnce       sync.Once
	evictCancel     context.CancelFunc
	evictWG         sync.WaitGroup
	eventWG         sync.WaitGroup

	pairingMu         sync.Mutex
	pairingAttempt    *pairingAttempt
	pairingGeneration uint64

	// qrMu guards the most recently generated pairing QR so a newly connected
	// SSE subscriber can be shown the current code immediately. The QR channel
	// is one-shot: whoever reads first drains it, so a reconnecting stream used
	// to hang on "Preparing a secure QR code…" until whatsmeow pushed the next
	// code. Caching and replaying the latest code removes that hang.
	qrMu     sync.Mutex
	lastQR   string
	lastQRAt time.Time

	// callOffenders tracks callers we've already sent the decline message to,
	// so repeat callers are rejected without being re-messaged. Keyed by bare
	// caller JID. Lazily initialized under callOffendersMu.
	callOffenders   map[string]int
	callOffendersMu sync.Mutex

	// videoOffenders tracks senders we've already told we can't process video,
	// so repeat video messages are dropped silently. Keyed by bare sender JID.
	// Lazily initialized under videoOffendersMu.
	videoOffenders   map[string]int
	videoOffendersMu sync.Mutex
}

func (s *UserSession) cacheBudget() *mediaCacheBudget {
	if s.mediaCacheBudget != nil {
		return s.mediaCacheBudget
	}
	return processMediaCacheBudget
}

// Cache lock order is always process budget -> session MediaMu. No cache path
// may acquire these in the opposite order. Holding both locks makes reservation,
// map mutation, accounting, and Prometheus updates one atomic operation.
func (s *UserSession) lockMediaCache() *mediaCacheBudget {
	budget := s.cacheBudget()
	budget.mu.Lock()
	s.MediaMu.Lock()
	return budget
}

func (s *UserSession) unlockMediaCache(budget *mediaCacheBudget) {
	s.MediaMu.Unlock()
	budget.mu.Unlock()
}

// mediaCachePut adds an entry only if it fits the process-wide hard budget.
// Rejected data is not retained; callers can still use the direct download path.
func (s *UserSession) mediaCachePut(msgID string, data []byte) bool {
	size := int64(len(data))
	if size == 0 || size > mediaCacheMaxEntryBytes {
		mediaCacheEvictionsTotal.WithLabelValues("entry_too_large").Inc()
		return false
	}

	budget := s.lockMediaCache()
	defer s.unlockMediaCache(budget)
	if s.mediaCacheClosed {
		mediaCacheEvictionsTotal.WithLabelValues("session_closed").Inc()
		return false
	}
	if s.MediaCache == nil {
		s.MediaCache = make(map[string]*mediaCacheEntry)
	}

	existing, replacing := s.MediaCache[msgID]
	oldSize := int64(0)
	if replacing {
		oldSize = int64(len(existing.data))
	}
	newBudgetBytes := budget.bytes - oldSize + size
	if newBudgetBytes > budget.limit {
		mediaCacheEvictionsTotal.WithLabelValues("budget").Inc()
		return false
	}

	s.MediaCache[msgID] = &mediaCacheEntry{data: data, cachedAt: time.Now()}
	s.mediaCacheSize += size - oldSize
	budget.bytes = newBudgetBytes
	mediaCacheBytes.Add(float64(size - oldSize))
	if !replacing {
		budget.entries++
		mediaCacheEntries.Inc()
	}
	return true
}

// mediaCacheGet retrieves and removes an entry from the cache (consume-once).
func (s *UserSession) mediaCacheGet(msgID string) ([]byte, bool) {
	budget := s.lockMediaCache()
	defer s.unlockMediaCache(budget)
	entry, ok := s.MediaCache[msgID]
	if !ok {
		return nil, false
	}
	data := entry.data
	sz := int64(len(data))
	s.mediaCacheSize -= sz
	budget.bytes -= sz
	budget.entries--
	delete(s.MediaCache, msgID)
	mediaCacheEntries.Dec()
	mediaCacheBytes.Sub(float64(sz))
	return data, true
}

func (s *UserSession) mediaCacheEvictExpired(now time.Time) int {
	budget := s.lockMediaCache()
	defer s.unlockMediaCache(budget)
	var evicted int
	var evictedBytes int64
	for id, entry := range s.MediaCache {
		if now.Sub(entry.cachedAt) > mediaCacheTTL {
			sz := int64(len(entry.data))
			s.mediaCacheSize -= sz
			budget.bytes -= sz
			budget.entries--
			evictedBytes += sz
			delete(s.MediaCache, id)
			evicted++
		}
	}
	if evicted > 0 {
		mediaCacheEntries.Sub(float64(evicted))
		mediaCacheBytes.Sub(float64(evictedBytes))
		mediaCacheEvictionsTotal.WithLabelValues("ttl").Add(float64(evicted))
		log.Printf("[media/cache] TTL eviction: removed %d entries, process cache now %dMB (%d entries)", evicted, budget.bytes/(1024*1024), budget.entries)
	}
	return evicted
}

// startMediaCacheEvictor runs a background goroutine that evicts expired entries
func (s *UserSession) startMediaCacheEvictor() {
	ctx, cancel := context.WithCancel(context.Background())
	s.evictCancel = cancel
	s.evictWG.Add(1)
	go func() {
		defer s.evictWG.Done()
		ticker := time.NewTicker(mediaCacheEvictInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.mediaCacheEvictExpired(time.Now())
			}
		}
	}()
}

type MessageEvent struct {
	Type               string          `json:"type"`
	Payload            interface{}     `json:"payload"`
	InboxID            string          `json:"inbox_id,omitempty"`
	ProcessingState    string          `json:"processing_state,omitempty"`
	ResponseCheckpoint json.RawMessage `json:"response_checkpoint,omitempty"`
}

type MessagePayload struct {
	ID        string `json:"id"`
	ChatJID   string `json:"chat_jid"`
	SenderJID string `json:"sender_jid"`
	// SenderAltJID is the phone-address alternative supplied for LID senders.
	// It is omitted when WhatsApp did not provide one.
	SenderAltJID string `json:"sender_alt_jid,omitempty"`
	SenderName   string `json:"sender_name"`
	Text         string `json:"text"`
	Timestamp    int64  `json:"timestamp"`
	IsFromMe     bool   `json:"is_from_me"`
	// Media fields
	MediaType string `json:"media_type,omitempty"` // "image", "document", "location", etc.
	MediaURL  string `json:"media_url,omitempty"`
	MimeType  string `json:"mime_type,omitempty"`
	Caption   string `json:"caption,omitempty"`
	// Filename is the sender-supplied name of a document attachment (e.g. "lease.pdf").
	Filename string `json:"filename,omitempty"`
	// Location fields
	Latitude  float64 `json:"latitude,omitempty"`
	Longitude float64 `json:"longitude,omitempty"`
	// Contact fields (vCard)
	ContactName  string `json:"contact_name,omitempty"`
	ContactVCard string `json:"contact_vcard,omitempty"`
	// ContactIndex distinguishes otherwise-identical elements of a contact array.
	// It is absent for ordinary messages and single contacts.
	ContactIndex *int `json:"contact_index,omitempty"`
	// Media download info
	MediaKey      []byte `json:"media_key,omitempty"`
	DirectPath    string `json:"direct_path,omitempty"`
	FileEncSHA256 []byte `json:"file_enc_sha256,omitempty"`
	FileSHA256    []byte `json:"file_sha256,omitempty"`
	FileLength    uint64 `json:"file_length,omitempty"`
	IsPTT         bool   `json:"is_ptt,omitempty"` // Push-to-talk (voice note) - critical for download
	// Quoted-reply fields (JO-3615). Set only when this message replies to
	// (quotes) an earlier message. QuotedID is the quoted message's stanza id;
	// QuotedText is its text when WhatsApp supplied it (it may be empty);
	// QuotedAuthor is "bot" when the quoted message was Jo's own account or
	// "user" when it was the sender's own earlier message.
	QuotedID     string `json:"quoted_id,omitempty"`
	QuotedText   string `json:"quoted_text,omitempty"`
	QuotedAuthor string `json:"quoted_author,omitempty"`
}

func piiFingerprint(value string) string {
	if value == "" {
		return "none"
	}
	sum := sha256.Sum256([]byte(value))
	return fmt.Sprintf("%x", sum[:6])
}

func piiPresence(value string) string {
	if value == "" {
		return "absent"
	}
	return fmt.Sprintf("present(hash=%s,len=%d)", piiFingerprint(value), len(value))
}

const sentrySignalCooldown = 10 * time.Minute

var sentrySignalState = struct {
	sync.Mutex
	lastSent map[string]time.Time
}{lastSent: make(map[string]time.Time)}

var socketReadErrorBurstState = struct {
	sync.Mutex
	occurred     map[string][]time.Time
	lastReported map[string]time.Time
}{
	occurred:     make(map[string][]time.Time),
	lastReported: make(map[string]time.Time),
}

func captureSanitizedSentrySignal(signal string, session *UserSession) {
	captureSanitizedSentrySignalWithHub(sentry.CurrentHub(), signal, session)
}

func captureSanitizedSentrySignalWithHub(hub *sentry.Hub, signal string, session *UserSession) {
	now := time.Now()
	sentrySignalState.Lock()
	if last := sentrySignalState.lastSent[signal]; now.Sub(last) < sentrySignalCooldown {
		sentrySignalState.Unlock()
		return
	}
	sentrySignalState.lastSent[signal] = now
	sentrySignalState.Unlock()

	hub.WithScope(func(scope *sentry.Scope) {
		scope.SetTag("component", "whatsapp_bridge")
		scope.SetTag("signal", signal)
		if session != nil {
			scope.SetTag("session_hash", piiFingerprint(fmt.Sprint(session.UserID)))
		}
		hub.CaptureMessage("WhatsApp bridge reliability signal")
	})
}

func isSocketReadErrorBurst(reason string, now time.Time) bool {
	socketReadErrorBurstState.Lock()
	defer socketReadErrorBurstState.Unlock()

	cutoff := now.Add(-5 * time.Minute)
	kept := socketReadErrorBurstState.occurred[reason][:0]
	for _, occurred := range socketReadErrorBurstState.occurred[reason] {
		if occurred.After(cutoff) {
			kept = append(kept, occurred)
		}
	}
	socketReadErrorBurstState.occurred[reason] = append(kept, now)
	if len(socketReadErrorBurstState.occurred[reason]) < 3 || now.Sub(socketReadErrorBurstState.lastReported[reason]) < sentrySignalCooldown {
		return false
	}
	socketReadErrorBurstState.lastReported[reason] = now
	return true
}

func reportClientErrorToSentry(reason string, session *UserSession) {
	switch reason {
	case "app_state_lthash", "reconnect_failed":
		captureSanitizedSentrySignal(reason, session)
	case "socket_eof", "socket_connection_reset":
		if isSocketReadErrorBurst(reason, time.Now()) {
			captureSanitizedSentrySignal(reason+"_burst", session)
		}
	}
}

func reportTransportSignalToSentry(signal string, session *UserSession) {
	switch signal {
	case "logged_out", "stream_replaced", "connect_failure":
		captureSanitizedSentrySignal(signal, session)
	}
}

type clientTelemetry struct {
	session *UserSession
}

func (t *clientTelemetry) track(signal string) {
	transportSignalsTotal.WithLabelValues(signal).Inc()
	if t.session != nil {
		log.Printf("[whatsapp/transport] signal=%s session=%s", signal, piiFingerprint(fmt.Sprint(t.session.UserID)))
	} else {
		log.Printf("[whatsapp/transport] signal=%s", signal)
	}
}

func classifyWhatsAppClientError(message string) string {
	switch {
	case strings.Contains(message, "mismatching LTHash"):
		return "app_state_lthash"
	case strings.Contains(message, "Error reconnecting after autoreconnect sleep"):
		return "reconnect_failed"
	case strings.Contains(message, "Error reading from websocket") && strings.Contains(message, "connection reset by peer"):
		return "socket_connection_reset"
	case strings.Contains(message, "Error reading from websocket") && strings.Contains(message, "EOF"):
		return "socket_eof"
	default:
		return ""
	}
}

type telemetryLogger struct {
	delegate  waLog.Logger
	telemetry *clientTelemetry
}

func newTelemetryLogger(delegate waLog.Logger, telemetry *clientTelemetry) waLog.Logger {
	return &telemetryLogger{delegate: delegate, telemetry: telemetry}
}

func (l *telemetryLogger) Warnf(msg string, args ...interface{})  { l.delegate.Warnf(msg, args...) }
func (l *telemetryLogger) Infof(msg string, args ...interface{})  { l.delegate.Infof(msg, args...) }
func (l *telemetryLogger) Debugf(msg string, args ...interface{}) { l.delegate.Debugf(msg, args...) }
func (l *telemetryLogger) Errorf(msg string, args ...interface{}) {
	formatted := fmt.Sprintf(msg, args...)
	if reason := classifyWhatsAppClientError(formatted); reason != "" {
		clientErrorsTotal.WithLabelValues(reason).Inc()
		l.telemetry.track(reason)
		reportClientErrorToSentry(reason, l.telemetry.session)
	}
	l.delegate.Errorf("%s", formatted)
}
func (l *telemetryLogger) Sub(module string) waLog.Logger {
	return &telemetryLogger{delegate: l.delegate.Sub(module), telemetry: l.telemetry}
}

func whatsappTransportSignal(evt interface{}) string {
	switch evt.(type) {
	case *events.Connected:
		return "connected"
	case *events.Disconnected:
		return "disconnected"
	case *events.LoggedOut:
		return "logged_out"
	case *events.StreamReplaced:
		return "stream_replaced"
	case *events.ConnectFailure:
		return "connect_failure"
	case *events.KeepAliveTimeout:
		return "keepalive_timeout"
	case *events.KeepAliveRestored:
		return "keepalive_restored"
	default:
		return ""
	}
}

var manager *SessionManager

func NewSessionManager(dataDir, joBotURL, encryptKeyB64 string) *SessionManager {
	if err := os.MkdirAll(dataDir, 0755); err != nil {
		log.Printf("Warning: could not create data dir: %v", err)
	}

	var encryptKey []byte
	if encryptKeyB64 != "" {
		var err error
		encryptKey, err = base64.StdEncoding.DecodeString(encryptKeyB64)
		if err != nil || len(encryptKey) != 32 {
			log.Printf("Warning: invalid encryption key, session persistence disabled")
			encryptKey = nil
		}
	}

	manager := &SessionManager{
		sessions:            make(map[int]*UserSession),
		numberSessions:      make(map[int]*numberSessionState),
		dataDir:             dataDir,
		adminToken:          strings.TrimSpace(os.Getenv("JO_WHATSAPP_ADMIN_TOKEN")),
		numberReceiptWriter: writeLinqNumberDeliveryReceipt,
		joBotURL:            joBotURL,
		joBotInternalToken:  strings.TrimSpace(os.Getenv("JO_WHATSAPP_INTERNAL_TOKEN")),
		encryptKey:          encryptKey,
		unloadGrace:         configuredUnloadGrace(),
		connectReadyWait:    defaultConnectReadyWait,
		connectReadyPoll:    defaultConnectReadyPoll,
	}
	manager.loadSession = manager.GetOrCreateSession
	manager.loadNumberRegistry()
	return manager
}

func (m *SessionManager) encrypt(data []byte) (string, error) {
	if m.encryptKey == nil {
		return "", fmt.Errorf("no encryption key")
	}

	block, err := aes.NewCipher(m.encryptKey)
	if err != nil {
		return "", err
	}

	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}

	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}

	ciphertext := gcm.Seal(nonce, nonce, data, nil)
	return base64.StdEncoding.EncodeToString(ciphertext), nil
}

func (m *SessionManager) decrypt(encoded string) ([]byte, error) {
	if m.encryptKey == nil {
		return nil, fmt.Errorf("no encryption key")
	}

	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, err
	}

	block, err := aes.NewCipher(m.encryptKey)
	if err != nil {
		return nil, err
	}

	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}

	if len(data) < gcm.NonceSize() {
		return nil, fmt.Errorf("ciphertext too short")
	}

	nonce, ciphertext := data[:gcm.NonceSize()], data[gcm.NonceSize():]
	return gcm.Open(nil, nonce, ciphertext, nil)
}

func (m *SessionManager) fetchSessionFromJoBot(userID int) error {
	if m.joBotURL == "" || m.encryptKey == nil {
		return nil
	}

	url := fmt.Sprintf("%s/api/whatsapp/session?user_id=%d", m.joBotURL, userID)
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil
	}
	req.Header.Set("X-WhatsApp-Internal-Token", m.joBotInternalToken)
	resp, err := backendHTTPClient.Do(req)
	if err != nil {
		log.Printf("Failed to fetch session from jo_bot backend for user %d: %v", userID, err)
		return nil
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil
	}

	if resp.StatusCode != http.StatusOK {
		return nil
	}

	var result struct {
		Data string `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil
	}

	if result.Data == "" {
		return nil
	}

	dbData, err := m.decrypt(result.Data)
	if err != nil {
		log.Printf("Failed to decrypt session: %v", err)
		return nil
	}

	dbPath := filepath.Join(m.dataDir, fmt.Sprintf("user_%d.db", userID))
	if err := os.WriteFile(dbPath, dbData, 0600); err != nil {
		log.Printf("Failed to write session db: %v", err)
		return err
	}

	log.Printf("✅ Restored session from jo_bot")
	return nil
}

func (m *SessionManager) sessionSnapshot(userID int) ([]byte, error) {
	dbPath := filepath.Join(m.dataDir, fmt.Sprintf("user_%d.db", userID))
	snapshot, err := os.CreateTemp(m.dataDir, fmt.Sprintf(".user_%d-backup-*.db", userID))
	if err != nil {
		return nil, fmt.Errorf("create session snapshot: %w", err)
	}
	snapshotPath := snapshot.Name()
	if err := snapshot.Close(); err != nil {
		_ = os.Remove(snapshotPath)
		return nil, fmt.Errorf("close session snapshot: %w", err)
	}
	if err := os.Remove(snapshotPath); err != nil {
		return nil, fmt.Errorf("prepare session snapshot: %w", err)
	}
	defer os.Remove(snapshotPath)

	// VACUUM INTO is a SQLite-consistent, self-contained snapshot. It includes
	// committed WAL state without copying a live .db file or its WAL separately.
	db, err := sql.Open("sqlite3", "file:"+dbPath+"?_foreign_keys=on")
	if err != nil {
		return nil, fmt.Errorf("open session database: %w", err)
	}
	defer db.Close()
	quotedPath := "'" + strings.ReplaceAll(snapshotPath, "'", "''") + "'"
	if _, err := db.Exec("VACUUM INTO " + quotedPath); err != nil {
		return nil, fmt.Errorf("snapshot session database: %w", err)
	}
	data, err := os.ReadFile(snapshotPath)
	if err != nil {
		return nil, fmt.Errorf("read session snapshot: %w", err)
	}
	if len(data) == 0 {
		return nil, errors.New("empty session snapshot")
	}
	return data, nil
}

func (m *SessionManager) saveSessionToJoBot(userID int) error {
	if m.joBotURL == "" || m.encryptKey == nil {
		return errors.New("session backup is not configured")
	}

	dbData, err := m.sessionSnapshot(userID)
	if err != nil {
		return err
	}

	encrypted, err := m.encrypt(dbData)
	if err != nil {
		return err
	}
	snapshotHash := sha256.Sum256(dbData)

	payload := map[string]interface{}{
		"user_id": userID,
		"data":    encrypted,
		"sha256":  fmt.Sprintf("%x", snapshotHash[:]),
	}
	jsonData, _ := json.Marshal(payload)

	url := fmt.Sprintf("%s/api/whatsapp/session", m.joBotURL)
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(jsonData))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-WhatsApp-Internal-Token", m.joBotInternalToken)
	resp, err := backendHTTPClient.Do(req)
	if err != nil {
		log.Printf("Failed to save session to jo_bot backend for user %d: %v", userID, err)
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		log.Printf("Failed to save session: status %d", resp.StatusCode)
		return fmt.Errorf("save failed: %d", resp.StatusCode)
	}
	var acknowledgement struct {
		SHA256 string `json:"sha256"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&acknowledgement); err != nil || subtle.ConstantTimeCompare([]byte(acknowledgement.SHA256), []byte(fmt.Sprintf("%x", snapshotHash[:]))) != 1 {
		return errors.New("session backup acknowledgement did not verify snapshot")
	}

	log.Printf("✅ Saved session to jo_bot")
	return nil
}

func (m *SessionManager) deleteSessionFromJoBot(userID int) error {
	if m.joBotURL == "" {
		return nil
	}

	url := fmt.Sprintf("%s/api/whatsapp/session?user_id=%d", m.joBotURL, userID)
	req, err := http.NewRequest(http.MethodDelete, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-WhatsApp-Internal-Token", m.joBotInternalToken)
	resp, err := backendHTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNotFound {
		return fmt.Errorf("delete failed: %d", resp.StatusCode)
	}
	return nil
}

func (m *SessionManager) restoreSessionIfMissing(userID int) error {
	dbPath := filepath.Join(m.dataDir, fmt.Sprintf("user_%d.db", userID))
	if _, err := os.Stat(dbPath); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	return m.fetchSessionFromJoBot(userID)
}

func (m *SessionManager) GetOrCreateSession(userID int) (*UserSession, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if session, ok := m.sessions[userID]; ok {
		session.LastUsed = time.Now()
		m.scheduleUnloadLocked(session)
		return session, nil
	}

	// The mounted-volume database is authoritative after an idle unload. The
	// backend copy is a bootstrap backup and must not overwrite newer app state.
	if err := m.restoreSessionIfMissing(userID); err != nil {
		return nil, fmt.Errorf("failed to restore session: %w", err)
	}

	ctx := context.Background()
	dbPath := filepath.Join(m.dataDir, fmt.Sprintf("user_%d.db", userID))

	dbLog := waLog.Stdout("Database", "ERROR", true)
	container, err := sqlstore.New(ctx, "sqlite3", "file:"+dbPath+"?_foreign_keys=on", dbLog)
	if err != nil {
		return nil, fmt.Errorf("failed to create sqlstore: %w", err)
	}

	deviceStore, err := container.GetFirstDevice(ctx)
	if err != nil {
		_ = container.Close()
		return nil, fmt.Errorf("failed to get device: %w", err)
	}

	clientLog := waLog.Stdout("Client", "ERROR", true)
	clientTelemetry := &clientTelemetry{}
	rawClient := whatsmeow.NewClient(deviceStore, newTelemetryLogger(clientLog, clientTelemetry))
	configureDirectChatClient(rawClient)

	// Share the media transport and connection pool across all sessions.
	rawClient.SetMediaHTTPClient(sharedMediaHTTPClient)

	client := newRealClientWrapper(rawClient)

	session := &UserSession{
		Kind:           UserSessionKind,
		UserID:         userID,
		Client:         client,
		Container:      container,
		DBPath:         dbPath,
		LastUsed:       time.Now(),
		QRChannel:      make(chan string, 10),
		LoginDone:      make(chan bool, 1),
		EventChan:      make(chan MessageEvent, 100),
		MediaCache:     make(map[string]*mediaCacheEntry),
		PendingRetries: make(map[string]*PendingMediaRetry),
	}

	session.startMediaCacheEvictor()
	clientTelemetry.session = session

	rawClient.AddEventHandler(func(evt interface{}) {
		if !session.beginEvent() {
			return
		}
		defer session.eventWG.Done()
		session.handleEvent(evt)
	})

	m.sessions[userID] = session
	activeSessions.Inc()
	sessionLifecycleTotal.WithLabelValues("created").Inc()
	m.scheduleUnloadLocked(session)
	return session, nil
}

func (m *SessionManager) GetSession(userID int) *UserSession {
	m.mu.Lock()
	defer m.mu.Unlock()
	if session, ok := m.sessions[userID]; ok {
		session.LastUsed = time.Now()
		// Short non-SSE operations (send, typing, media, status) also count as
		// activity. Refresh the grace timer so teardown cannot race normal work.
		m.scheduleUnloadLocked(session)
		return session
	}
	return nil
}

var (
	errSessionNotFound    = errors.New("session not found")
	errSessionNotLoggedIn = errors.New("not logged in")
)

func (m *SessionManager) waitForLogin(session *UserSession) bool {
	if session.Client.IsLoggedIn() {
		return true
	}
	timer := time.NewTimer(m.connectReadyWait)
	defer timer.Stop()
	ticker := time.NewTicker(m.connectReadyPoll)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if session.Client.IsLoggedIn() {
				return true
			}
		case <-timer.C:
			return session.Client.IsLoggedIn()
		}
	}
}

// reconnectRegisteredNumbers connects each already-paired shared number at
// startup. A healthy number simply reconnects (so it can receive inbound);
// a number WhatsApp logged out while we were down surfaces its dead state here
// (ErrDeviceDeleted, or an *events.LoggedOut once connected) and self-heals via
// invalidateLoggedOutNumberSession, leaving it ready for a fresh QR re-pair.
// Never-paired numbers (no stored device) are left untouched.
func (m *SessionManager) reconnectRegisteredNumbers() {
	m.mu.RLock()
	ids := make([]int, 0, len(m.numberSessions))
	for id := range m.numberSessions {
		ids = append(ids, id)
	}
	m.mu.RUnlock()
	for _, id := range ids {
		state, err := m.getOrCreateLinqNumberSession(id)
		if err != nil {
			log.Printf("Startup: could not load number session number=%d: %v", id, err)
			continue
		}
		session := state.session
		if session == nil || session.Client.GetStore().GetID() == nil {
			// No stored device yet; awaiting its first pairing.
			continue
		}
		if session.Client.IsConnected() {
			continue
		}
		if err := session.Client.Connect(); err != nil && !strings.Contains(err.Error(), "already connected") {
			if errors.Is(err, store.ErrDeviceDeleted) {
				m.invalidateLoggedOutNumberSession(id, session)
				continue
			}
			log.Printf("Startup: number session reconnect failed number=%d: %v", id, err)
		}
	}
}

func (m *SessionManager) getOperationalSession(userID int) (*UserSession, error) {
	session := m.GetSession(userID)
	if session == nil {
		var err error
		session, err = m.loadSession(userID)
		if err != nil {
			return nil, err
		}
		if session.Client.GetStore().GetID() == nil {
			return nil, errSessionNotFound
		}
	}

	if !session.Client.IsConnected() {
		sessionReconnectsTotal.Inc()
		if err := session.Client.Connect(); err != nil && !strings.Contains(err.Error(), "already connected") {
			if errors.Is(err, store.ErrDeviceDeleted) {
				if discardErr := m.DiscardDeletedSession(userID, session); discardErr != nil {
					return nil, discardErr
				}
				return nil, errSessionNotFound
			}
			return nil, err
		}
	}
	if !m.waitForLogin(session) {
		return nil, errSessionNotLoggedIn
	}
	return session, nil
}

func operationalSession(w http.ResponseWriter, userID int) *UserSession {
	session, err := manager.getOperationalSession(userID)
	if err == nil {
		return session
	}
	if errors.Is(err, errSessionNotFound) {
		errorResponse(w, http.StatusNotFound, err.Error())
	} else if errors.Is(err, errSessionNotLoggedIn) {
		errorResponse(w, http.StatusBadRequest, err.Error())
	} else {
		errorResponse(w, http.StatusInternalServerError, err.Error())
	}
	return nil
}

func (m *SessionManager) RemoveSession(userID int) {
	m.mu.Lock()
	session, ok := m.sessions[userID]
	if ok {
		delete(m.sessions, userID)
		session.lifecycleMu.Lock()
		session.closed = true
		if session.unloadTimer != nil {
			session.unloadTimer.Stop()
		}
		listeners := session.sseListeners
		session.sseListeners = 0
		session.lifecycleMu.Unlock()
		if listeners > 0 {
			activeSSEListeners.Sub(float64(listeners))
		}
	}
	m.mu.Unlock()
	if !ok {
		return
	}

	// Explicit deletion invalidates the linked device and deletes local state.
	// Automatic idle unload deliberately does neither.
	session.close(true)
	if session.DBPath != "" {
		for _, path := range []string{session.DBPath, session.DBPath + "-wal", session.DBPath + "-shm"} {
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				log.Printf("Failed to delete session database user=%d: %v", userID, err)
			}
		}
	}
	activeSessions.Dec()
	sessionLifecycleTotal.WithLabelValues("deleted").Inc()
}

// messageContextInfo returns the ContextInfo attached to whichever content a
// message carries, or nil. A quoted reply records the quoted message there
// regardless of whether the reply itself is text or media.
func messageContextInfo(msg *waE2E.Message) *waE2E.ContextInfo {
	if msg == nil {
		return nil
	}
	if m := msg.GetExtendedTextMessage(); m != nil {
		return m.GetContextInfo()
	}
	if m := msg.GetImageMessage(); m != nil {
		return m.GetContextInfo()
	}
	if m := msg.GetVideoMessage(); m != nil {
		return m.GetContextInfo()
	}
	if m := msg.GetDocumentMessage(); m != nil {
		return m.GetContextInfo()
	}
	if m := msg.GetAudioMessage(); m != nil {
		return m.GetContextInfo()
	}
	return nil
}

// quotedMessageText pulls the readable text out of a quoted message, preferring
// its body and falling back to a caption. WhatsApp does not always embed the
// quoted content, so this may be "".
func quotedMessageText(q *waE2E.Message) string {
	if q == nil {
		return ""
	}
	if t := q.GetConversation(); t != "" {
		return t
	}
	if etm := q.GetExtendedTextMessage(); etm != nil && etm.GetText() != "" {
		return etm.GetText()
	}
	if img := q.GetImageMessage(); img != nil && img.GetCaption() != "" {
		return img.GetCaption()
	}
	if vid := q.GetVideoMessage(); vid != nil && vid.GetCaption() != "" {
		return vid.GetCaption()
	}
	if doc := q.GetDocumentMessage(); doc != nil && doc.GetCaption() != "" {
		return doc.GetCaption()
	}
	return ""
}

// applyQuotedReply fills the quoted-reply fields on payload when msg replies to
// (quotes) an earlier message. ownID is this account's JID, used to decide
// whether the quoted message was Jo's own ("bot") or the sender's ("user").
func applyQuotedReply(payload *MessagePayload, msg *waE2E.Message, ownID *types.JID) {
	ci := messageContextInfo(msg)
	if ci == nil {
		return
	}
	stanzaID := ci.GetStanzaID()
	if stanzaID == "" {
		return
	}
	payload.QuotedID = stanzaID
	payload.QuotedText = quotedMessageText(ci.GetQuotedMessage())
	author := "user"
	if participant := ci.GetParticipant(); participant != "" && ownID != nil {
		if jid, err := types.ParseJID(participant); err == nil {
			if jid.ToNonAD().User == ownID.ToNonAD().User {
				author = "bot"
			}
		}
	}
	payload.QuotedAuthor = author
}

func (m *SessionManager) SaveSession(userID int) error {
	m.mu.RLock()
	_, ok := m.sessions[userID]
	m.mu.RUnlock()
	if !ok {
		return errSessionNotFound
	}
	return m.saveSessionToJoBot(userID)
}

func (s *UserSession) handleEvent(evt interface{}) (success bool) {
	success = true
	if signal := whatsappTransportSignal(evt); signal != "" {
		transportSignalsTotal.WithLabelValues(signal).Inc()
		log.Printf("[whatsapp/transport] signal=%s session=%s", signal, piiFingerprint(fmt.Sprint(s.UserID)))
		reportTransportSignalToSentry(signal, s)
	}

	switch v := evt.(type) {
	case *events.PairSuccess:
		s.recordPairSuccess(v)
	case *events.Connected:
		s.recordPairConnected()
	case *events.LoggedOut:
		// WhatsApp invalidated this device remotely. Nothing reconnects a dead
		// credential, so tear the local session down and require re-pairing.
		// Run the teardown asynchronously: close() waits on eventWG, which this
		// handler is currently holding, so calling it inline would deadlock.
		if s.Kind == LinqNumberSessionKind {
			numberID := s.LinqNumberID
			go manager.invalidateLoggedOutNumberSession(numberID, s)
		} else {
			userID := s.UserID
			go func() {
				if err := manager.DiscardDeletedSession(userID, s); err != nil {
					log.Printf("Failed to discard logged-out WhatsApp session user=%d: %v", userID, err)
				}
			}()
		}
		return
	case *events.CallOffer:
		go s.handleIncomingCall(v.CallCreator, v.CallID, "")
		return
	case *events.CallOfferNotice:
		go s.handleIncomingCall(v.CallCreator, v.CallID, v.Media)
		return
	case *events.Message:
		if !isDirectChatJID(v.Info.Chat) {
			return
		}
		eventStart := time.Now()
		payload := MessagePayload{
			ID:           v.Info.ID,
			ChatJID:      v.Info.Chat.String(),
			SenderJID:    v.Info.Sender.String(),
			SenderAltJID: senderAltJID(v.Info.SenderAlt),
			SenderName:   v.Info.PushName,
			Timestamp:    v.Info.Timestamp.Unix(),
			IsFromMe:     v.Info.IsFromMe,
		}

		hasContent := false

		// Handle text messages
		if v.Message.Conversation != nil {
			payload.Text = *v.Message.Conversation
			hasContent = true
		} else if v.Message.ExtendedTextMessage != nil && v.Message.ExtendedTextMessage.Text != nil {
			payload.Text = *v.Message.ExtendedTextMessage.Text
			hasContent = true
		}

		// Handle image messages
		if img := v.Message.ImageMessage; img != nil {
			payload.MediaType = "image"
			if img.Caption != nil {
				payload.Caption = *img.Caption
			}
			if img.Mimetype != nil {
				payload.MimeType = *img.Mimetype
			}
			if img.URL != nil {
				payload.MediaURL = *img.URL
			}
			if img.DirectPath != nil {
				payload.DirectPath = *img.DirectPath
			}
			payload.MediaKey = img.MediaKey
			payload.FileEncSHA256 = img.FileEncSHA256
			payload.FileSHA256 = img.FileSHA256
			if img.FileLength != nil {
				payload.FileLength = *img.FileLength
			}

			// Test: download image immediately to compare with PTT download
			go func(msgID string, imgMsg *waE2E.ImageMessage) {
				data, err := s.Client.Download(context.Background(), imgMsg)
				if err != nil {
					log.Printf("[media/cache] Failed to download image msg=%s: %v", piiFingerprint(msgID), err)
					return
				}
				if s.mediaCachePut(msgID, data) {
					log.Printf("[media/cache] Cached image msg=%s: %d bytes", piiFingerprint(msgID), len(data))
				} else {
					log.Printf("[media/cache] Skipped image msg=%s: %d bytes (cache limit)", piiFingerprint(msgID), len(data))
				}
			}(v.Info.ID, img)

			hasContent = true
		}

		// Handle document messages (PDF, Office files, plain text). The consumer
		// downloads the bytes through /media/download with the same fields as an
		// image; mime defaults to application/octet-stream when WhatsApp omits it.
		if doc := v.Message.DocumentMessage; doc != nil {
			payload.MediaType = "document"
			payload.Caption = doc.GetCaption()
			payload.Filename = doc.GetFileName()
			payload.MimeType = doc.GetMimetype()
			if payload.MimeType == "" {
				payload.MimeType = "application/octet-stream"
			}
			payload.MediaURL = doc.GetURL()
			payload.DirectPath = doc.GetDirectPath()
			payload.MediaKey = doc.MediaKey
			payload.FileEncSHA256 = doc.FileEncSHA256
			payload.FileSHA256 = doc.FileSHA256
			payload.FileLength = doc.GetFileLength()
			hasContent = true
		}

		// Handle audio/voice messages (ptt = push-to-talk/voice note)
		if audio := v.Message.AudioMessage; audio != nil {
			payload.IsPTT = audio.GetPTT()
			if payload.IsPTT {
				payload.MediaType = "ptt"
			} else {
				payload.MediaType = "audio"
			}
			if audio.Mimetype != nil {
				payload.MimeType = *audio.Mimetype
			}
			if audio.URL != nil {
				payload.MediaURL = *audio.URL
			}
			if audio.DirectPath != nil {
				payload.DirectPath = *audio.DirectPath
			}
			payload.MediaKey = audio.MediaKey
			payload.FileEncSHA256 = audio.FileEncSHA256
			payload.FileSHA256 = audio.FileSHA256
			if audio.FileLength != nil {
				payload.FileLength = *audio.FileLength
			}

			// Download audio with retry loop for desktop-originated messages
			// Desktop (web) messages may arrive before media upload is complete (mediaStage != RESOLVED)
			// We retry with delays to wait for CDN, then fall back to MediaRetry for phone re-upload
			go func(msgID string, audioMsg *waE2E.AudioMessage, isPTT bool, msgInfo *types.MessageInfo) {
				// Log download parameters for debugging without raw identifiers or signed URLs
				log.Printf("[media/cache] Audio download params msg=%s (ptt=%v): directPath=%s, mediaKeyLen=%d, encSHA256Len=%d, sha256Len=%d, fileLen=%d, url=%s",
					piiFingerprint(msgID), isPTT, piiPresence(audioMsg.GetDirectPath()), len(audioMsg.GetMediaKey()),
					len(audioMsg.GetFileEncSHA256()), len(audioMsg.GetFileSHA256()), audioMsg.GetFileLength(), piiPresence(audioMsg.GetURL()))

				// Check if media is "resolved" - has the required fields for download
				// Analogous to whatsapp-web.js mediaStage === 'RESOLVED'
				isResolved := func() bool {
					hasPath := audioMsg.GetDirectPath() != "" || audioMsg.GetURL() != ""
					hasKey := len(audioMsg.GetMediaKey()) > 0
					hasHash := len(audioMsg.GetFileEncSHA256()) > 0
					return hasPath && hasKey && hasHash
				}

				var data []byte
				var err error

				// Retry loop: desktop messages may not be uploaded yet when event arrives
				// Wait up to ~12 seconds total for media to be resolved and available on CDN
				retryDelays := []time.Duration{0, 2 * time.Second, 3 * time.Second, 4 * time.Second, 3 * time.Second}
				for attempt, delay := range retryDelays {
					if delay > 0 {
						log.Printf("[media/cache] PTT msg=%s: retry %d/%d after %v", piiFingerprint(msgID), attempt, len(retryDelays)-1, delay)
						time.Sleep(delay)
					}

					// Check if media is resolved before attempting download
					if !isResolved() {
						log.Printf("[media/cache] Audio msg=%s attempt %d: media not resolved (missing directPath/mediaKey/hash)", piiFingerprint(msgID), attempt+1)
						continue
					}

					data, err = s.Client.Download(context.Background(), audioMsg)
					if err != nil {
						log.Printf("[media/cache] Audio msg=%s attempt %d: Download error: %v", piiFingerprint(msgID), attempt+1, err)
						continue
					}

					if len(data) > 0 {
						log.Printf("[media/cache] Audio msg=%s attempt %d: success, %d bytes", piiFingerprint(msgID), attempt+1, len(data))
						break
					}

					log.Printf("[media/cache] Audio msg=%s attempt %d: 0 bytes (CDN not ready)", piiFingerprint(msgID), attempt+1)

					// On first 0-byte response, proactively send MediaRetryReceipt
					// This may trigger desktop/phone to complete/retry the upload
					if attempt == 0 && isPTT && msgInfo != nil {
						log.Printf("[media/retry] PTT msg=%s: sending early MediaRetryReceipt to trigger re-upload", piiFingerprint(msgID))
						if retryErr := s.Client.SendMediaRetryReceipt(context.Background(), msgInfo, audioMsg.GetMediaKey()); retryErr != nil {
							log.Printf("[media/retry] Early MediaRetryReceipt failed for msg=%s: %v", piiFingerprint(msgID), retryErr)
						}
					}
				}

				if len(data) > 0 {
					if s.mediaCachePut(msgID, data) {
						log.Printf("[media/cache] Cached audio msg=%s: %d bytes (ptt=%v)", piiFingerprint(msgID), len(data), isPTT)
					} else {
						log.Printf("[media/cache] Skipped audio msg=%s: %d bytes (cache limit, ptt=%v)", piiFingerprint(msgID), len(data), isPTT)
					}
					return
				}

				// All retries failed - for PTT, try MediaRetry as last resort (asks phone to re-upload)
				// This works for phone-originated messages but may not help desktop-originated ones
				if isPTT && msgInfo != nil {
					log.Printf("[media/retry] PTT msg=%s: all download attempts failed, sending MediaRetryReceipt to phone", piiFingerprint(msgID))

					// Store pending retry info for when we receive events.MediaRetry
					s.PendingRetriesMu.Lock()
					s.PendingRetries[msgID] = &PendingMediaRetry{
						AudioMsg:  audioMsg,
						MediaKey:  audioMsg.GetMediaKey(),
						MessageID: msgID,
						IsPTT:     isPTT,
					}
					s.PendingRetriesMu.Unlock()

					if retryErr := s.Client.SendMediaRetryReceipt(context.Background(), msgInfo, audioMsg.GetMediaKey()); retryErr != nil {
						log.Printf("[media/retry] MediaRetryReceipt failed for msg=%s: %v", piiFingerprint(msgID), retryErr)
						// Clean up pending retry on failure
						s.PendingRetriesMu.Lock()
						delete(s.PendingRetries, msgID)
						s.PendingRetriesMu.Unlock()
					} else {
						log.Printf("[media/retry] PTT msg=%s: MediaRetryReceipt sent, waiting for events.MediaRetry response", piiFingerprint(msgID))
					}
				} else {
					log.Printf("[media/cache] WARNING: Audio msg=%s download failed after all retries, 0 bytes (ptt=%v)", piiFingerprint(msgID), isPTT)
				}
			}(v.Info.ID, audio, payload.IsPTT, &v.Info)

			hasContent = true
		}

		// Handle location messages
		if loc := v.Message.LocationMessage; loc != nil {
			payload.MediaType = "location"
			if loc.DegreesLatitude != nil {
				payload.Latitude = *loc.DegreesLatitude
			}
			if loc.DegreesLongitude != nil {
				payload.Longitude = *loc.DegreesLongitude
			}
			if loc.Name != nil {
				payload.Text = *loc.Name
			}
			if loc.Address != nil {
				if payload.Text != "" {
					payload.Text += " - " + *loc.Address
				} else {
					payload.Text = *loc.Address
				}
			}
			hasContent = true
		}

		// Handle live location messages
		if loc := v.Message.LiveLocationMessage; loc != nil {
			payload.MediaType = "live_location"
			if loc.DegreesLatitude != nil {
				payload.Latitude = *loc.DegreesLatitude
			}
			if loc.DegreesLongitude != nil {
				payload.Longitude = *loc.DegreesLongitude
			}
			if loc.Caption != nil {
				payload.Caption = *loc.Caption
			}
			hasContent = true
		}

		// Handle contact messages (single contact)
		if contact := v.Message.ContactMessage; contact != nil {
			payload.MediaType = "contact"
			if contact.DisplayName != nil {
				payload.ContactName = *contact.DisplayName
			}
			if contact.Vcard != nil {
				payload.ContactVCard = *contact.Vcard
			}
			hasContent = true
		}

		// Handle contact array messages (multiple contacts)
		if contacts := v.Message.ContactsArrayMessage; contacts != nil {
			// For multiple contacts, we'll send separate events for each
			for index, contact := range contacts.Contacts {
				contactIndex := index
				contactPayload := MessagePayload{
					ID:           v.Info.ID,
					ChatJID:      v.Info.Chat.String(),
					SenderJID:    v.Info.Sender.String(),
					SenderAltJID: senderAltJID(v.Info.SenderAlt),
					SenderName:   v.Info.PushName,
					Timestamp:    v.Info.Timestamp.Unix(),
					IsFromMe:     v.Info.IsFromMe,
					MediaType:    "contact",
					ContactIndex: &contactIndex,
				}
				if contact.DisplayName != nil {
					contactPayload.ContactName = *contact.DisplayName
				}
				if contact.Vcard != nil {
					contactPayload.ContactVCard = *contact.Vcard
				}
				if !s.publishMessageEvent(MessageEvent{Type: "message", Payload: contactPayload}) {
					return false
				}
			}
			// Don't set hasContent since we've already sent the events
		}

		// Video is not supported. Tell the sender once, then drop it silently on
		// repeats so a persistent sender can't spam Jo. Never forwarded to the
		// model (hasContent stays false).
		if v.Message.VideoMessage != nil {
			go s.declineUnsupportedVideo(v.Info.Chat, v.Info.Sender)
		}

		// When this message quotes an earlier one, carry the quoted message's id,
		// text (when WhatsApp supplied it) and author to jo_bot so the stored user
		// turn can mark the quote and point at its parent (JO-3615). The own JID is
		// looked up defensively: some inbound paths run without a live client store.
		var ownJID *types.JID
		if s.Client != nil {
			if store := s.Client.GetStore(); store != nil {
				ownJID = store.GetID()
			}
		}
		applyQuotedReply(&payload, v.Message, ownJID)

		if hasContent {
			// Record inbound message metric
			msgType := "text"
			if payload.MediaType != "" {
				switch payload.MediaType {
				case "ptt", "audio", "voice":
					msgType = "voice"
				case "image", "document", "location", "video", "contact", "live_location", "media":
					msgType = "media"
				default:
					msgType = payload.MediaType
				}
			}
			if msgType != "text" && msgType != "media" && msgType != "voice" {
				msgType = "media"
			}
			messagesTotal.WithLabelValues("inbound", msgType).Inc()
			observeMessageProcessing(msgType, eventStart)

			if !s.publishMessageEvent(MessageEvent{Type: "message", Payload: payload}) {
				return false
			}
		}

	case *events.MediaRetry:
		if !isDirectChatJID(v.ChatID) {
			return
		}
		// Handle MediaRetry response from phone after SendMediaRetryReceipt
		// This contains a new DirectPath for downloading media that was re-uploaded
		s.handleMediaRetry(v)
	}
	return success
}

// handleMediaRetry processes the events.MediaRetry response after we sent SendMediaRetryReceipt
// It decrypts the notification to get the new DirectPath and downloads the media
func (s *UserSession) handleMediaRetry(evt *events.MediaRetry) {
	msgID := string(evt.MessageID)
	log.Printf("[media/retry] Received MediaRetry event msg=%s (chat=%s, fromMe=%v)",
		piiFingerprint(msgID), piiFingerprint(evt.ChatID.String()), evt.FromMe)

	// Look up pending retry
	s.PendingRetriesMu.RLock()
	pending, ok := s.PendingRetries[msgID]
	s.PendingRetriesMu.RUnlock()

	if !ok {
		log.Printf("[media/retry] No pending retry found for msg=%s, ignoring", piiFingerprint(msgID))
		return
	}

	// Clean up pending retry (we'll only try once)
	defer func() {
		s.PendingRetriesMu.Lock()
		delete(s.PendingRetries, msgID)
		s.PendingRetriesMu.Unlock()
	}()

	// Decrypt the notification to get the new DirectPath
	retryData, err := whatsmeow.DecryptMediaRetryNotification(evt, pending.MediaKey)
	if err != nil {
		log.Printf("[media/retry] Failed to decrypt MediaRetry notification for msg=%s: %v", piiFingerprint(msgID), err)
		return
	}

	// Check result
	if retryData.GetResult() != waMmsRetry.MediaRetryNotification_SUCCESS {
		log.Printf("[media/retry] MediaRetry failed for msg=%s: result=%v", piiFingerprint(msgID), retryData.GetResult())
		return
	}

	newDirectPath := retryData.GetDirectPath()
	if newDirectPath == "" {
		log.Printf("[media/retry] MediaRetry for msg=%s succeeded but no DirectPath in response", piiFingerprint(msgID))
		return
	}

	log.Printf("[media/retry] Got new DirectPath for msg=%s: %s", piiFingerprint(msgID), piiPresence(newDirectPath))

	// Download using the new DirectPath
	data, err := s.Client.DownloadMediaWithPath(
		context.Background(),
		newDirectPath,
		pending.AudioMsg.GetFileEncSHA256(),
		pending.AudioMsg.GetFileSHA256(),
		pending.MediaKey,
		-1,
		whatsmeow.MediaAudio,
		"audio",
	)

	if err != nil {
		log.Printf("[media/retry] Download with new DirectPath failed for msg=%s: %v", piiFingerprint(msgID), err)
		return
	}

	if len(data) == 0 {
		log.Printf("[media/retry] Download with new DirectPath returned 0 bytes for msg=%s", piiFingerprint(msgID))
		return
	}

	// Cache the downloaded media. If the hard budget is full, the normal media
	// endpoint can still perform its direct fallback download.
	if s.mediaCachePut(msgID, data) {
		log.Printf("[media/retry] SUCCESS: Cached audio msg=%s: %d bytes (ptt=%v) via MediaRetry", piiFingerprint(msgID), len(data), pending.IsPTT)
	} else {
		log.Printf("[media/retry] Skipped audio msg=%s: %d bytes (cache limit)", piiFingerprint(msgID), len(data))
	}
}

func jsonResponse(w http.ResponseWriter, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(data)
}

func errorResponse(w http.ResponseWriter, status int, message string) {
	if status >= http.StatusInternalServerError {
		reference := fmt.Sprintf("%x", time.Now().UnixNano())
		log.Printf("Internal request error reference=%s: %s", reference, message)
		message = "internal server error (reference: " + reference + ")"
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]string{"error": message})
}

func healthHandler(w http.ResponseWriter, r *http.Request) {
	jsonResponse(w, map[string]string{"status": "ok"})
}

func recoverDeletedDevice(w http.ResponseWriter, userID int, session *UserSession, err error) bool {
	if !errors.Is(err, store.ErrDeviceDeleted) {
		return false
	}

	if discardErr := manager.DiscardDeletedSession(userID, session); discardErr != nil {
		errorResponse(w, http.StatusInternalServerError, discardErr.Error())
		return true
	}
	jsonResponse(w, map[string]interface{}{
		"status":  "needs_qr",
		"user_id": userID,
	})
	return true
}

func createSessionHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		errorResponse(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	var req struct {
		UserID int `json:"user_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		errorResponse(w, http.StatusBadRequest, "invalid json")
		return
	}

	session, err := manager.GetOrCreateSession(req.UserID)
	if err != nil {
		errorResponse(w, http.StatusInternalServerError, err.Error())
		return
	}

	if session.Client.GetStore().GetID() == nil {
		// Disconnect first to reset QR state (handles retry after cancel).
		// GetQRChannel only works before Connect, so we must disconnect
		// if the client was previously connected.
		if session.Client.IsConnected() {
			session.Client.Disconnect()
		}

		// Drain stale QR codes and login signals from previous attempt
		for {
			select {
			case <-session.QRChannel:
			default:
				goto qrDrained
			}
		}
	qrDrained:
		select {
		case <-session.LoginDone:
		default:
		}
		session.clearQR()

		qrChan, _ := session.Client.GetQRChannel(context.Background())
		err := session.Client.Connect()
		if err != nil && !strings.Contains(err.Error(), "already connected") {
			if recoverDeletedDevice(w, req.UserID, session, err) {
				return
			}
			errorResponse(w, http.StatusInternalServerError, err.Error())
			return
		}

		go func() {
			for evt := range qrChan {
				if evt.Event == "code" {
					session.publishQR(evt.Code)
				} else if evt.Event == "success" {
					session.clearQR()
					select {
					case session.LoginDone <- true:
					default:
					}
					return
				}
			}
		}()

		jsonResponse(w, map[string]interface{}{
			"status":  "needs_qr",
			"user_id": req.UserID,
		})
		return
	}

	if !session.Client.IsConnected() {
		sessionReconnectsTotal.Inc()
		err := session.Client.Connect()
		if err != nil && !strings.Contains(err.Error(), "already connected") {
			if recoverDeletedDevice(w, req.UserID, session, err) {
				return
			}
			errorResponse(w, http.StatusInternalServerError, err.Error())
			return
		}
	}

	jsonResponse(w, map[string]interface{}{
		"status":  "connected",
		"user_id": req.UserID,
		"phone":   session.Client.GetStore().GetID().User,
	})
}

// qrReplayValidity bounds how long a cached QR code may be replayed to a
// newly connected subscriber. whatsmeow rotates codes well inside this window,
// so a replayed code is either still scannable or promptly superseded by the
// next fresh push delivered through the select loop below.
const qrReplayValidity = 60 * time.Second

// publishQR records the latest pairing QR and forwards it to any current
// subscriber without blocking. The cached copy lets a later subscriber render
// the code immediately instead of waiting for whatsmeow's next push.
func (s *UserSession) publishQR(code string) {
	if code == "" {
		return
	}
	s.qrMu.Lock()
	s.lastQR = code
	s.lastQRAt = time.Now()
	s.qrMu.Unlock()
	select {
	case s.QRChannel <- code:
	default:
	}
}

// latestQR returns the most recent QR code if it is recent enough to be worth
// replaying to a freshly connected subscriber.
func (s *UserSession) latestQR() (string, bool) {
	s.qrMu.Lock()
	defer s.qrMu.Unlock()
	if s.lastQR == "" || time.Since(s.lastQRAt) > qrReplayValidity {
		return "", false
	}
	return s.lastQR, true
}

// clearQR drops any cached QR. Called when a new attempt starts or a login
// succeeds so a stale code is never replayed.
func (s *UserSession) clearQR() {
	s.qrMu.Lock()
	s.lastQR = ""
	s.lastQRAt = time.Time{}
	s.qrMu.Unlock()
}

func getQRHandler(w http.ResponseWriter, r *http.Request) {
	var userID int
	var expectedSession *UserSession
	if attemptID := r.URL.Query().Get("attempt"); attemptID != "" {
		attempt := manager.pairingAttempt(attemptID)
		if attempt == nil {
			errorResponse(w, http.StatusUnauthorized, "invalid or expired pairing attempt")
			return
		}
		userID = attempt.userID
		expectedSession = attempt.session
	} else {
		fmt.Sscanf(r.URL.Query().Get("user_id"), "%d", &userID)
	}
	if userID == 0 {
		errorResponse(w, http.StatusBadRequest, "user_id required")
		return
	}

	session, ok := manager.acquireSSEListener(userID)
	if !ok {
		errorResponse(w, http.StatusNotFound, "session not found")
		return
	}
	if expectedSession != nil && session != expectedSession {
		manager.releaseSSEListener(session)
		errorResponse(w, http.StatusConflict, "pairing attempt session is no longer available")
		return
	}
	defer manager.releaseSSEListener(session)

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	flusher, ok := w.(http.Flusher)
	if !ok {
		errorResponse(w, http.StatusInternalServerError, "streaming not supported")
		return
	}

	timeout := time.After(2 * time.Minute)
	// Replay the current QR immediately so a reconnecting subscriber is not left
	// waiting on the one-shot channel for whatsmeow's next push.
	if code, ok := session.latestQR(); ok {
		fmt.Fprintf(w, "event: qr\ndata: %s\n\n", code)
		flusher.Flush()
	}
	for {
		select {
		case code := <-session.QRChannel:
			fmt.Fprintf(w, "event: qr\ndata: %s\n\n", code)
			flusher.Flush()
			log.Printf("📱 QR code generated (length: %d)", len(code))

		case <-session.LoginDone:
			fmt.Fprintf(w, "event: success\ndata: logged_in\n\n")
			flusher.Flush()
			return

		case <-timeout:
			fmt.Fprintf(w, "event: timeout\ndata: qr_expired\n\n")
			flusher.Flush()
			return

		case <-r.Context().Done():
			return
		}
	}
}

func getStatusHandler(w http.ResponseWriter, r *http.Request) {
	userID := 0
	fmt.Sscanf(r.URL.Query().Get("user_id"), "%d", &userID)
	if userID == 0 {
		errorResponse(w, http.StatusBadRequest, "user_id required")
		return
	}

	session := manager.GetSession(userID)
	if session == nil {
		jsonResponse(w, map[string]interface{}{
			"connected": false,
			"logged_in": false,
		})
		return
	}

	resp := map[string]interface{}{
		"connected": session.Client.IsConnected(),
		"logged_in": session.Client.IsLoggedIn(),
	}

	if session.Client.GetStore().GetID() != nil {
		resp["phone"] = session.Client.GetStore().GetID().User
	}

	jsonResponse(w, resp)
}

func deleteSessionHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		errorResponse(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	userID := 0
	fmt.Sscanf(r.URL.Query().Get("user_id"), "%d", &userID)
	if userID == 0 {
		errorResponse(w, http.StatusBadRequest, "user_id required")
		return
	}

	manager.RemoveSession(userID)
	jsonResponse(w, map[string]string{"status": "disconnected"})
}

func stableDeliveryMessageID(userID int, deliveryKey string) types.MessageID {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d:%s", userID, deliveryKey)))
	return types.MessageID(strings.ToUpper(fmt.Sprintf("%x", sum[:10])))
}

type deliveryReceipt struct {
	ID        string `json:"id"`
	Timestamp int64  `json:"timestamp"`
}

func (m *SessionManager) deliveryReceiptPath(userID int, deliveryKey string) string {
	sum := sha256.Sum256([]byte(deliveryKey))
	return filepath.Join(m.dataDir, "delivery_receipts", fmt.Sprintf("%d", userID), fmt.Sprintf("%x.json", sum))
}

func (m *SessionManager) readDeliveryReceipt(userID int, deliveryKey string) (*deliveryReceipt, error) {
	data, err := os.ReadFile(m.deliveryReceiptPath(userID, deliveryKey))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var receipt deliveryReceipt
	if err := json.Unmarshal(data, &receipt); err != nil {
		return nil, err
	}
	return &receipt, nil
}

func (m *SessionManager) writeDeliveryReceipt(userID int, deliveryKey string, receipt deliveryReceipt) error {
	path := m.deliveryReceiptPath(userID, deliveryKey)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	data, err := json.Marshal(receipt)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".receipt-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(0600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, path)
}

func sendMessageHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		errorResponse(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	var req struct {
		UserID      int    `json:"user_id"`
		ChatJID     string `json:"chat_jid"`
		Text        string `json:"text"`
		ReplyTo     string `json:"reply_to,omitempty"`     // Optional message ID to reply to
		DeliveryKey string `json:"delivery_key,omitempty"` // Stable caller key for retry deduplication
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		errorResponse(w, http.StatusBadRequest, "invalid json")
		return
	}
	if len(req.DeliveryKey) > 200 {
		errorResponse(w, http.StatusBadRequest, "delivery_key too long")
		return
	}

	session := operationalSession(w, req.UserID)
	if session == nil {
		return
	}

	jid, err := parseDirectChatJID(req.ChatJID)
	if err != nil {
		errorResponse(w, http.StatusBadRequest, "invalid jid")
		return
	}

	session.SendMu.Lock()
	defer session.SendMu.Unlock()
	if req.DeliveryKey != "" {
		receipt, err := manager.readDeliveryReceipt(req.UserID, req.DeliveryKey)
		if err != nil {
			errorResponse(w, http.StatusInternalServerError, "failed to read delivery receipt")
			return
		}
		if receipt != nil {
			jsonResponse(w, map[string]interface{}{
				"id": receipt.ID, "timestamp": receipt.Timestamp, "deduplicated": true,
			})
			return
		}
	}

	var msg *waE2E.Message
	if req.ReplyTo != "" {
		// Use ExtendedTextMessage with ContextInfo for reply
		msg = &waE2E.Message{
			ExtendedTextMessage: &waE2E.ExtendedTextMessage{
				Text: proto.String(req.Text),
				ContextInfo: &waE2E.ContextInfo{
					StanzaID:      proto.String(req.ReplyTo),
					Participant:   proto.String(jid.String()),
					QuotedMessage: &waE2E.Message{Conversation: proto.String("")},
				},
			},
		}
	} else {
		msg = &waE2E.Message{
			Conversation: proto.String(req.Text),
		}
	}

	sendStart := time.Now()
	var resp whatsmeow.SendResponse
	if req.DeliveryKey != "" {
		resp, err = session.Client.SendMessage(
			context.Background(), jid, msg,
			whatsmeow.SendRequestExtra{ID: stableDeliveryMessageID(req.UserID, req.DeliveryKey)},
		)
	} else {
		resp, err = session.Client.SendMessage(context.Background(), jid, msg)
	}
	observeMessageProcessing("text", sendStart)
	if err != nil {
		errorResponse(w, http.StatusInternalServerError, err.Error())
		return
	}
	if req.DeliveryKey != "" {
		if err := manager.writeDeliveryReceipt(req.UserID, req.DeliveryKey, deliveryReceipt{
			ID: resp.ID, Timestamp: resp.Timestamp.Unix(),
		}); err != nil {
			errorResponse(w, http.StatusInternalServerError, "failed to persist delivery receipt")
			return
		}
	}

	messagesTotal.WithLabelValues("outbound", "text").Inc()
	jsonResponse(w, map[string]interface{}{
		"id":        resp.ID,
		"timestamp": resp.Timestamp.Unix(),
	})
}

func sendReaction(ctx context.Context, session *UserSession, jid types.JID, messageID, emoji string, targetFromMe bool) (whatsmeow.SendResponse, error) {
	message := &waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{
		Key: &waCommon.MessageKey{
			RemoteJID: proto.String(jid.String()),
			FromMe:    proto.Bool(targetFromMe),
			ID:        proto.String(messageID),
		},
		Text:              proto.String(emoji),
		SenderTimestampMS: proto.Int64(time.Now().UnixMilli()),
	}}
	started := time.Now()
	response, err := session.Client.SendMessage(ctx, jid, message)
	observeMessageProcessing("text", started)
	return response, err
}

func sendTyping(ctx context.Context, session *UserSession, jid types.JID, typing bool) error {
	presence := types.ChatPresencePaused
	if typing {
		presence = types.ChatPresenceComposing
	}
	return session.Client.SendChatPresence(ctx, jid, presence, types.ChatPresenceMediaText)
}

func sendReactionHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		errorResponse(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	var req struct {
		UserID    int    `json:"user_id"`
		ChatJID   string `json:"chat_jid"`
		MessageID string `json:"message_id"`
		Emoji     string `json:"emoji"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		errorResponse(w, http.StatusBadRequest, "invalid json")
		return
	}

	session := operationalSession(w, req.UserID)
	if session == nil {
		return
	}

	jid, err := parseDirectChatJID(req.ChatJID)
	if err != nil {
		errorResponse(w, http.StatusBadRequest, "invalid jid")
		return
	}

	resp, err := sendReaction(context.Background(), session, jid, req.MessageID, req.Emoji, true)
	if err != nil {
		errorResponse(w, http.StatusInternalServerError, err.Error())
		return
	}

	messagesTotal.WithLabelValues("outbound", "text").Inc()
	jsonResponse(w, map[string]interface{}{
		"id":        resp.ID,
		"timestamp": resp.Timestamp.Unix(),
	})
}

func setTypingHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		errorResponse(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	var req struct {
		UserID  int    `json:"user_id"`
		ChatJID string `json:"chat_jid"`
		Typing  bool   `json:"typing"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		errorResponse(w, http.StatusBadRequest, "invalid json")
		return
	}

	session := operationalSession(w, req.UserID)
	if session == nil {
		return
	}

	jid, err := parseDirectChatJID(req.ChatJID)
	if err != nil {
		errorResponse(w, http.StatusBadRequest, "invalid jid")
		return
	}

	if err := sendTyping(context.Background(), session, jid, req.Typing); err != nil {
		errorResponse(w, http.StatusInternalServerError, err.Error())
		return
	}

	jsonResponse(w, map[string]string{"status": "ok"})
}

func eventsHandler(w http.ResponseWriter, r *http.Request) {
	userID := 0
	fmt.Sscanf(r.URL.Query().Get("user_id"), "%d", &userID)
	if userID == 0 {
		errorResponse(w, http.StatusBadRequest, "user_id required")
		return
	}

	session, ok := manager.acquireSSEListener(userID)
	if !ok {
		errorResponse(w, http.StatusNotFound, "session not found")
		return
	}
	defer manager.releaseSSEListener(session)

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	flusher, ok := w.(http.Flusher)
	if !ok {
		errorResponse(w, http.StatusInternalServerError, "streaming not supported")
		return
	}

	for {
		select {
		case evt := <-session.EventChan:
			data, _ := json.Marshal(evt)
			fmt.Fprintf(w, "event: message\ndata: %s\n\n", data)
			flusher.Flush()

		case <-r.Context().Done():
			return
		}
	}
}

func saveSessionHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		errorResponse(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	userID := 0
	fmt.Sscanf(r.URL.Query().Get("user_id"), "%d", &userID)
	if userID == 0 {
		errorResponse(w, http.StatusBadRequest, "user_id required")
		return
	}

	if err := manager.SaveSession(userID); err != nil {
		errorResponse(w, http.StatusBadGateway, "session backup was not acknowledged")
		return
	}
	jsonResponse(w, map[string]string{"status": "saved"})
}

func sendImageHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		errorResponse(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	var req struct {
		UserID   int    `json:"user_id"`
		ChatJID  string `json:"chat_jid"`
		ImageB64 string `json:"image_b64"` // Base64 encoded image
		MimeType string `json:"mime_type"` // e.g. "image/jpeg"
		Caption  string `json:"caption"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		errorResponse(w, http.StatusBadRequest, "invalid json")
		return
	}

	session := operationalSession(w, req.UserID)
	if session == nil {
		return
	}

	jid, err := parseDirectChatJID(req.ChatJID)
	if err != nil {
		errorResponse(w, http.StatusBadRequest, "invalid jid")
		return
	}

	// Decode base64 image
	imageData, err := base64.StdEncoding.DecodeString(req.ImageB64)
	if err != nil {
		errorResponse(w, http.StatusBadRequest, "invalid base64 image")
		return
	}

	// Upload to WhatsApp servers
	resp, err := sendUploadedImage(context.Background(), session, jid, imageData, req.MimeType, req.Caption, "")
	if err != nil {
		errorResponse(w, http.StatusInternalServerError, err.Error())
		return
	}

	messagesTotal.WithLabelValues("outbound", "media").Inc()
	jsonResponse(w, map[string]interface{}{
		"id":        resp.ID,
		"timestamp": resp.Timestamp.Unix(),
	})
}

func sendAudioHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		errorResponse(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	var req struct {
		UserID   int    `json:"user_id"`
		ChatJID  string `json:"chat_jid"`
		AudioB64 string `json:"audio_b64"` // Base64 encoded audio
		MimeType string `json:"mime_type"` // e.g. "audio/ogg; codecs=opus"
		PTT      bool   `json:"ptt"`       // Push-to-talk (voice note mode)
		Seconds  uint32 `json:"seconds"`   // Duration in seconds
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		errorResponse(w, http.StatusBadRequest, "invalid json")
		return
	}

	session := operationalSession(w, req.UserID)
	if session == nil {
		return
	}

	jid, err := parseDirectChatJID(req.ChatJID)
	if err != nil {
		errorResponse(w, http.StatusBadRequest, "invalid jid")
		return
	}

	// Decode base64 audio
	audioData, err := base64.StdEncoding.DecodeString(req.AudioB64)
	if err != nil {
		errorResponse(w, http.StatusBadRequest, "invalid base64 audio")
		return
	}

	// Upload and send through the shared builder so audio construction stays
	// consistent with number-scoped audio sends.
	resp, err := sendUploadedAudio(context.Background(), session, jid, audioData, req.MimeType, req.PTT, req.Seconds, "")
	if err != nil {
		errorResponse(w, http.StatusInternalServerError, err.Error())
		return
	}

	msgType := "media"
	if req.PTT {
		msgType = "voice"
	}
	messagesTotal.WithLabelValues("outbound", msgType).Inc()
	jsonResponse(w, map[string]interface{}{
		"id":        resp.ID,
		"timestamp": resp.Timestamp.Unix(),
	})
}

func sendDocumentHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		errorResponse(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	var req struct {
		UserID   int    `json:"user_id"`
		ChatJID  string `json:"chat_jid"`
		DocB64   string `json:"doc_b64"`   // Base64 encoded document
		MimeType string `json:"mime_type"` // e.g. "application/pdf"
		Filename string `json:"filename"`  // e.g. "report.pdf"
		Caption  string `json:"caption"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		errorResponse(w, http.StatusBadRequest, "invalid json")
		return
	}

	session := operationalSession(w, req.UserID)
	if session == nil {
		return
	}

	jid, err := parseDirectChatJID(req.ChatJID)
	if err != nil {
		errorResponse(w, http.StatusBadRequest, "invalid jid")
		return
	}

	docData, err := base64.StdEncoding.DecodeString(req.DocB64)
	if err != nil {
		errorResponse(w, http.StatusBadRequest, "invalid base64 document")
		return
	}

	resp, err := sendUploadedDocument(context.Background(), session, jid, docData, req.MimeType, req.Filename, req.Caption, "")
	if err != nil {
		errorResponse(w, http.StatusInternalServerError, err.Error())
		return
	}

	messagesTotal.WithLabelValues("outbound", "media").Inc()
	jsonResponse(w, map[string]interface{}{
		"id":        resp.ID,
		"timestamp": resp.Timestamp.Unix(),
	})
}

func mediaReplyContext(replyTo string, chatJID types.JID) *waE2E.ContextInfo {
	if replyTo == "" {
		return nil
	}
	return &waE2E.ContextInfo{
		StanzaID:      proto.String(replyTo),
		Participant:   proto.String(chatJID.String()),
		QuotedMessage: &waE2E.Message{Conversation: proto.String("")},
	}
}

func sendUploadedAudio(ctx context.Context, session *UserSession, jid types.JID, data []byte, mimeType string, ptt bool, seconds uint32, replyTo string, extras ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
	uploaded, err := session.Client.Upload(ctx, data, whatsmeow.MediaAudio)
	if err != nil {
		return whatsmeow.SendResponse{}, fmt.Errorf("failed to upload audio: %w", err)
	}
	audio := &waE2E.AudioMessage{
		URL:           proto.String(uploaded.URL),
		DirectPath:    proto.String(uploaded.DirectPath),
		MediaKey:      uploaded.MediaKey,
		Mimetype:      proto.String(mimeType),
		FileEncSHA256: uploaded.FileEncSHA256,
		FileSHA256:    uploaded.FileSHA256,
		FileLength:    proto.Uint64(uint64(len(data))),
		PTT:           proto.Bool(ptt),
		ContextInfo:   mediaReplyContext(replyTo, jid),
	}
	if seconds > 0 {
		audio.Seconds = proto.Uint32(seconds)
	}
	started := time.Now()
	response, err := session.Client.SendMessage(ctx, jid, &waE2E.Message{AudioMessage: audio}, extras...)
	observeMessageProcessing("voice", started)
	return response, err
}

func sendUploadedImage(ctx context.Context, session *UserSession, jid types.JID, data []byte, mimeType, caption, replyTo string, extras ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
	uploaded, err := session.Client.Upload(ctx, data, whatsmeow.MediaImage)
	if err != nil {
		return whatsmeow.SendResponse{}, fmt.Errorf("failed to upload image: %w", err)
	}
	message := &waE2E.Message{ImageMessage: &waE2E.ImageMessage{
		Caption:       proto.String(caption),
		ContextInfo:   mediaReplyContext(replyTo, jid),
		URL:           proto.String(uploaded.URL),
		DirectPath:    proto.String(uploaded.DirectPath),
		MediaKey:      uploaded.MediaKey,
		Mimetype:      proto.String(mimeType),
		FileEncSHA256: uploaded.FileEncSHA256,
		FileSHA256:    uploaded.FileSHA256,
		FileLength:    proto.Uint64(uint64(len(data))),
	}}
	started := time.Now()
	response, err := session.Client.SendMessage(ctx, jid, message, extras...)
	observeMessageProcessing("media", started)
	return response, err
}

// sendUploadedDocument is shared by personal and number-scoped sends so both
// use the same WhatsApp upload and DocumentMessage construction path.
func sendUploadedDocument(ctx context.Context, session *UserSession, jid types.JID, data []byte, mimeType, filename, caption, replyTo string, extras ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
	uploaded, err := session.Client.Upload(ctx, data, whatsmeow.MediaDocument)
	if err != nil {
		return whatsmeow.SendResponse{}, fmt.Errorf("failed to upload document: %w", err)
	}
	message := &waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{
		Caption:       proto.String(caption),
		ContextInfo:   mediaReplyContext(replyTo, jid),
		URL:           proto.String(uploaded.URL),
		DirectPath:    proto.String(uploaded.DirectPath),
		MediaKey:      uploaded.MediaKey,
		Mimetype:      proto.String(mimeType),
		FileEncSHA256: uploaded.FileEncSHA256,
		FileSHA256:    uploaded.FileSHA256,
		FileLength:    proto.Uint64(uint64(len(data))),
		FileName:      proto.String(filename),
	}}
	started := time.Now()
	response, err := session.Client.SendMessage(ctx, jid, message, extras...)
	observeMessageProcessing("media", started)
	return response, err
}

func sendLocationHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		errorResponse(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	var req struct {
		UserID    int     `json:"user_id"`
		ChatJID   string  `json:"chat_jid"`
		Latitude  float64 `json:"latitude"`
		Longitude float64 `json:"longitude"`
		Name      string  `json:"name"`
		Address   string  `json:"address"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		errorResponse(w, http.StatusBadRequest, "invalid json")
		return
	}

	session := operationalSession(w, req.UserID)
	if session == nil {
		return
	}

	jid, err := parseDirectChatJID(req.ChatJID)
	if err != nil {
		errorResponse(w, http.StatusBadRequest, "invalid jid")
		return
	}

	msg := &waE2E.Message{
		LocationMessage: &waE2E.LocationMessage{
			DegreesLatitude:  proto.Float64(req.Latitude),
			DegreesLongitude: proto.Float64(req.Longitude),
			Name:             proto.String(req.Name),
			Address:          proto.String(req.Address),
		},
	}

	sendStart := time.Now()
	resp, err := session.Client.SendMessage(context.Background(), jid, msg)
	observeMessageProcessing("text", sendStart)
	if err != nil {
		errorResponse(w, http.StatusInternalServerError, err.Error())
		return
	}

	messagesTotal.WithLabelValues("outbound", "text").Inc()
	jsonResponse(w, map[string]interface{}{
		"id":        resp.ID,
		"timestamp": resp.Timestamp.Unix(),
	})
}

type mediaDownloadRequest struct {
	UserID        int    `json:"user_id"`
	MessageID     string `json:"message_id"` // For cache lookup
	URL           string `json:"url"`
	DirectPath    string `json:"direct_path"`
	MediaKey      []byte `json:"media_key"`
	FileEncSHA256 []byte `json:"file_enc_sha256"`
	FileSHA256    []byte `json:"file_sha256"`
	FileLength    uint64 `json:"file_length"`
	MimeType      string `json:"mime_type"`
	IsPTT         bool   `json:"is_ptt"`
}

func downloadMediaHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		errorResponse(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	var req mediaDownloadRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		errorResponse(w, http.StatusBadRequest, "invalid json")
		return
	}

	session := operationalSession(w, req.UserID)
	if session == nil {
		return
	}
	downloadMediaForSession(w, session, req)
}

func downloadMediaForSession(w http.ResponseWriter, session *UserSession, req mediaDownloadRequest) {
	// Check cache first (media downloaded immediately on receive)
	if req.MessageID != "" {
		if cachedData, found := session.mediaCacheGet(req.MessageID); found {
			log.Printf("[media/download] Cache hit for msg=%s: %d bytes", piiFingerprint(req.MessageID), len(cachedData))
			jsonResponse(w, map[string]interface{}{
				"data":      base64.StdEncoding.EncodeToString(cachedData),
				"mime_type": req.MimeType,
				"size":      len(cachedData),
			})
			return
		}
		log.Printf("[media/download] Cache miss for msg=%s, trying direct download", piiFingerprint(req.MessageID))
	}

	// Fallback: try to reconstruct and download
	// Use DownloadMediaWithPath which internally refreshes mediaConn for fresh auth tokens
	log.Printf("[media/download] Downloading mime=%s (ptt=%v), fileLen=%d",
		req.MimeType, req.IsPTT, req.FileLength)

	var data []byte
	var err error

	// Determine media type and mmsType based on mime
	// Note: PTT uses mmsType="audio" same as regular audio (Baileys has no 'ptt' in MEDIA_PATH_MAP)
	var mediaType whatsmeow.MediaType
	var mmsType string
	if strings.HasPrefix(req.MimeType, "audio/") {
		mediaType = whatsmeow.MediaAudio
		mmsType = "audio" // PTT and regular audio both use "audio"
	} else if strings.HasPrefix(req.MimeType, "video/") {
		mediaType = whatsmeow.MediaVideo
		mmsType = "video"
	} else if strings.HasPrefix(req.MimeType, "image/") {
		mediaType = whatsmeow.MediaImage
		mmsType = "image"
	} else {
		mediaType = whatsmeow.MediaDocument
		mmsType = "document"
	}

	// Retry with exponential backoff - CDN returns 26-byte empty stub for stale auth
	maxRetries := 4
	backoffs := []time.Duration{500 * time.Millisecond, 1 * time.Second, 2 * time.Second, 4 * time.Second}

	for attempt := 0; attempt <= maxRetries; attempt++ {
		if attempt > 0 {
			backoff := backoffs[attempt-1]
			log.Printf("[media/download] Retry %d/%d after %v", attempt, maxRetries, backoff)
			time.Sleep(backoff)
		}

		data, err = session.Client.DownloadMediaWithPath(
			context.Background(),
			req.DirectPath,
			req.FileEncSHA256,
			req.FileSHA256,
			req.MediaKey,
			-1,
			mediaType,
			mmsType,
		)

		log.Printf("[media/download] Attempt %d: dataLen=%d, err_type=%T", attempt+1, len(data), err)

		if err != nil {
			continue
		}

		if len(data) > 0 {
			break
		}

		log.Printf("[media/download] Attempt %d: got 0 bytes (stale auth, will retry)", attempt+1)
	}

	if err != nil {
		log.Printf("[media/download] All attempts failed: err_type=%T", err)
		errorResponse(w, http.StatusInternalServerError, "media download failed")
		return
	}
	if len(data) == 0 {
		log.Printf("[media/download] All attempts returned 0 bytes")
		errorResponse(w, http.StatusInternalServerError, "media download returned empty content after retries")
		return
	}
	log.Printf("[media/download] Success: %d bytes", len(data))

	// Return as base64
	jsonResponse(w, map[string]interface{}{
		"data":      base64.StdEncoding.EncodeToString(data),
		"mime_type": req.MimeType,
		"size":      len(data),
	})
}

func configureDirectChatClient(client *whatsmeow.Client) {
	// Live 1:1 delivery does not require downloading and parsing historical chats.
	// Keep receipts enabled so the phone is not asked to resend the same history.
	client.ManualHistorySyncDownload = true
	client.DisableManualHistorySyncReceipt = false
}

func isDirectChatJID(jid types.JID) bool {
	if jid.User == "" || jid.Device != 0 || jid.RawAgent != 0 || jid.Integrator != 0 {
		return false
	}
	switch jid.Server {
	case types.DefaultUserServer, types.HiddenUserServer, types.LegacyUserServer:
		return true
	default:
		return false
	}
}

func parseDirectChatJID(raw string) (types.JID, error) {
	jid, err := types.ParseJID(raw)
	if err != nil {
		return types.EmptyJID, fmt.Errorf("invalid jid")
	}
	if !isDirectChatJID(jid) {
		return types.EmptyJID, fmt.Errorf("direct chat jid required")
	}
	return jid, nil
}

// routeAuthKind describes how a registered HTTP route is authenticated.
type routeAuthKind int

const (
	// routeInternalToken requires the shared X-WhatsApp-Internal-Token header,
	// enforced centrally by requireInternalHandler. This is the default for
	// every route so that one added later is protected unless it explicitly
	// opts into a different kind below.
	routeInternalToken routeAuthKind = iota
	// routeAdminToken is guarded inside the handler by requireAdmin (the admin
	// bearer token). These routes keep their own, stronger, separate credential
	// and are deliberately not also wrapped with the internal-token check.
	routeAdminToken
	// routeUnauthenticated is reachable without any credential. Only the two
	// infrastructure endpoints Fly must reach without a custom header use this:
	// /health (http_checks) and /metrics (Prometheus scraper). /metrics exposes
	// only aggregate, non-identifying labels.
	routeUnauthenticated
)

type registeredRoute struct {
	pattern string
	metric  string
	handler http.HandlerFunc
	auth    routeAuthKind
}

// serverRoutes is the single source of truth for HTTP routing. Every route
// defaults to requiring the internal token; only the explicit allowlist here
// (admin routes with their own stronger check, and the two unauthenticated
// infrastructure endpoints) uses a different auth kind. registerHandlers and
// the route-coverage test both read this table, so a future route added
// without choosing routeAdminToken/routeUnauthenticated is token-protected by
// default and the test proves it.
func serverRoutes() []registeredRoute {
	return []registeredRoute{
		// Unauthenticated infrastructure endpoints (Fly cannot send a header).
		{pattern: "/health", metric: "health", handler: healthHandler, auth: routeUnauthenticated},
		{pattern: "/metrics", metric: "metrics", handler: metricsHandler().ServeHTTP, auth: routeUnauthenticated},

		// Admin endpoints — guarded by requireAdmin inside the handler.
		{pattern: "/admin/linq-numbers", metric: "admin_linq_numbers", handler: linqNumberAdminHandler, auth: routeAdminToken},
		{pattern: "/admin/linq-numbers/", metric: "admin_linq_numbers", handler: linqNumberAdminHandler, auth: routeAdminToken},
		{pattern: "/admin/sessions/count", metric: "admin_sessions_count", handler: sessionCountHandler, auth: routeAdminToken},

		// Internal endpoints — require the shared internal token (default).
		{pattern: "/internal/linq-numbers/", metric: "internal_linq_numbers", handler: linqNumberInternalHandler, auth: routeInternalToken},
		{pattern: "/sessions/pairing-attempt", metric: "sessions_pairing_attempt", handler: createPairingAttemptHandler, auth: routeInternalToken},
		{pattern: "/sessions/pairing-receipt", metric: "sessions_pairing_receipt", handler: pairingReceiptHandler, auth: routeInternalToken},
		{pattern: "/sessions", metric: "sessions", handler: createSessionHandler, auth: routeInternalToken},
		{pattern: "/sessions/qr", metric: "sessions_qr", handler: getQRHandler, auth: routeInternalToken},
		{pattern: "/sessions/status", metric: "sessions_status", handler: getStatusHandler, auth: routeInternalToken},
		{pattern: "/sessions/delete", metric: "sessions_delete", handler: deleteSessionHandler, auth: routeInternalToken},
		{pattern: "/sessions/save", metric: "sessions_save", handler: saveSessionHandler, auth: routeInternalToken},
		{pattern: "/messages/send", metric: "messages_send", handler: sendMessageHandler, auth: routeInternalToken},
		{pattern: "/messages/typing", metric: "messages_typing", handler: setTypingHandler, auth: routeInternalToken},
		{pattern: "/messages/react", metric: "messages_react", handler: sendReactionHandler, auth: routeInternalToken},
		{pattern: "/messages/image", metric: "messages_image", handler: sendImageHandler, auth: routeInternalToken},
		{pattern: "/messages/audio", metric: "messages_audio", handler: sendAudioHandler, auth: routeInternalToken},
		{pattern: "/messages/document", metric: "messages_document", handler: sendDocumentHandler, auth: routeInternalToken},
		{pattern: "/messages/location", metric: "messages_location", handler: sendLocationHandler, auth: routeInternalToken},
		{pattern: "/media/download", metric: "media_download", handler: downloadMediaHandler, auth: routeInternalToken},
		{pattern: "/events", metric: "events", handler: eventsHandler, auth: routeInternalToken},
	}
}

func registerHandlers(mux *http.ServeMux) {
	for _, route := range serverRoutes() {
		handler := route.handler
		if route.auth == routeInternalToken {
			// Default: enforce the internal token before the handler runs.
			handler = requireInternalHandler(handler)
		}
		mux.HandleFunc(route.pattern, instrumentHandler(route.metric, handler))
	}
}

func serverListenAddress(port, configuredAddress string) string {
	if configuredAddress != "" {
		return configuredAddress
	}
	return ":" + port
}

func main() {
	if dsn := os.Getenv("SENTRY_DSN"); dsn != "" {
		err := sentry.Init(sentry.ClientOptions{
			Dsn:              dsn,
			TracesSampleRate: 0.1,
		})
		if err != nil {
			log.Printf("Sentry init failed: %s", err)
		}
		defer sentry.Flush(2 * time.Second)
	}

	dataDir := os.Getenv("DATA_DIR")
	if dataDir == "" {
		dataDir = "/data/whatsapp"
	}

	port := os.Getenv("PORT")
	if port == "" {
		port = "8090"
	}

	joBotURL := os.Getenv("JO_BOT_URL")
	listenAddress := serverListenAddress(port, os.Getenv("LISTEN_ADDR"))
	encryptKey := os.Getenv("WHATSAPP_SESSION_KEY")

	manager = NewSessionManager(dataDir, joBotURL, encryptKey)
	startPprofServer()

	mux := http.NewServeMux()
	registerHandlers(mux)

	// Reconnect already-paired shared numbers so inbound works immediately and
	// any session WhatsApp logged out while we were down self-heals to a
	// re-pairable state. Runs in the background so it never delays serving.
	go manager.reconnectRegisteredNumbers()

	log.Printf("🚀 WhatsApp server listening on %s", listenAddress)
	log.Printf("📁 Data directory: %s", dataDir)
	if joBotURL != "" {
		log.Printf("🔗 Jo Bot URL: %s", joBotURL)
	}
	if encryptKey != "" {
		log.Printf("🔐 Session persistence enabled")
	}

	if err := http.ListenAndServe(listenAddress, mux); err != nil {
		sentry.CaptureException(err)
		sentry.Flush(2 * time.Second)
		log.Fatal(err)
	}
}
