package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The internal token used across these tests. The exact value is irrelevant;
// only equality (constant-time) matters.
const authTestInternalToken = "internal-token-auth-tests-only-xxxx"

// withManager swaps the package-global manager for the duration of a test and
// restores it afterwards so these tests do not leak state into others.
func withManager(t *testing.T, internalToken, adminToken string) {
	t.Helper()
	prev := manager
	m := setupTestManager(t)
	m.joBotInternalToken = internalToken
	m.adminToken = adminToken
	manager = m
	t.Cleanup(func() { manager = prev })
}

// internalRoutes returns every route that must be protected by the shared
// internal token, read from the single source of truth.
func internalRoutes(t *testing.T) []registeredRoute {
	t.Helper()
	var routes []registeredRoute
	for _, rt := range serverRoutes() {
		if rt.auth == routeInternalToken {
			routes = append(routes, rt)
		}
	}
	if len(routes) == 0 {
		t.Fatal("no internal-token routes found; route table likely broken")
	}
	return routes
}

// TestRequireInternalHandlerBlocksSideEffects proves, at the middleware level,
// that a request with no token or a wrong token is rejected and the wrapped
// handler's body never runs, that an unset server token fails closed (503),
// and that the correct token lets the handler run.
func TestRequireInternalHandlerBlocksSideEffects(t *testing.T) {
	cases := []struct {
		name        string
		configured  string // server-side token (manager.joBotInternalToken)
		provided    string // client header; "" means header omitted
		wantStatus  int
		wantHandler bool
	}{
		{name: "no token", configured: authTestInternalToken, provided: "", wantStatus: http.StatusUnauthorized, wantHandler: false},
		{name: "wrong token", configured: authTestInternalToken, provided: "nope", wantStatus: http.StatusUnauthorized, wantHandler: false},
		{name: "unset server token fails closed", configured: "", provided: authTestInternalToken, wantStatus: http.StatusServiceUnavailable, wantHandler: false},
		{name: "correct token accepted", configured: authTestInternalToken, provided: authTestInternalToken, wantStatus: http.StatusOK, wantHandler: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			withManager(t, c.configured, "")
			called := false
			h := requireInternalHandler(func(w http.ResponseWriter, r *http.Request) {
				called = true
				w.WriteHeader(http.StatusOK)
			})
			req := httptest.NewRequest(http.MethodPost, "/sessions", strings.NewReader("{}"))
			if c.provided != "" {
				req.Header.Set("X-WhatsApp-Internal-Token", c.provided)
			}
			rec := httptest.NewRecorder()
			h(rec, req)
			if rec.Code != c.wantStatus {
				t.Fatalf("status = %d, want %d", rec.Code, c.wantStatus)
			}
			if called != c.wantHandler {
				t.Fatalf("handler called = %v, want %v", called, c.wantHandler)
			}
			if !c.wantHandler && strings.Contains(strings.ToLower(rec.Body.String()), c.configured) && c.configured != "" {
				t.Fatalf("error body leaked the configured token")
			}
		})
	}
}

// TestEveryInternalRouteRejectsUnauthenticated hits the real mux wiring and
// proves, for every registered internal route, that both a missing token and a
// wrong token are rejected with 401 (the request never reaches the handler).
func TestEveryInternalRouteRejectsUnauthenticated(t *testing.T) {
	withManager(t, authTestInternalToken, "")
	mux := http.NewServeMux()
	registerHandlers(mux)

	for _, rt := range internalRoutes(t) {
		for _, tc := range []struct {
			label string
			token string
		}{
			{"no_token", ""},
			{"wrong_token", "wrong"},
		} {
			t.Run(rt.pattern+"_"+tc.label, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodGet, rt.pattern, nil)
				if tc.token != "" {
					req.Header.Set("X-WhatsApp-Internal-Token", tc.token)
				}
				rec := httptest.NewRecorder()
				mux.ServeHTTP(rec, req)
				if rec.Code != http.StatusUnauthorized {
					t.Fatalf("%s: status = %d, want 401", rt.pattern, rec.Code)
				}
			})
		}
	}
}

// TestEveryInternalRouteFailsClosedWhenTokenUnset proves that when the server
// has no internal token configured, every internal route fails closed (503)
// even when the caller presents a token. It must never fall through to allow.
func TestEveryInternalRouteFailsClosedWhenTokenUnset(t *testing.T) {
	withManager(t, "", "")
	mux := http.NewServeMux()
	registerHandlers(mux)

	for _, rt := range internalRoutes(t) {
		t.Run(rt.pattern, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, rt.pattern, nil)
			req.Header.Set("X-WhatsApp-Internal-Token", authTestInternalToken)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("%s: status = %d, want 503 (fail closed)", rt.pattern, rec.Code)
			}
		})
	}
}

// TestCorrectTokenReachesInternalHandler proves the correct token is accepted
// and the request reaches the handler. /sessions/status is used because it is
// non-streaming and returns 200 with no session configured.
func TestCorrectTokenReachesInternalHandler(t *testing.T) {
	withManager(t, authTestInternalToken, "")
	mux := http.NewServeMux()
	registerHandlers(mux)

	req := httptest.NewRequest(http.MethodGet, "/sessions/status?user_id=424242", nil)
	req.Header.Set("X-WhatsApp-Internal-Token", authTestInternalToken)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (token accepted, handler ran)", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "logged_in") {
		t.Fatalf("handler did not run as expected; body = %q", rec.Body.String())
	}
}

// TestHealthAndMetricsReachableWithoutToken proves the two unauthenticated
// infrastructure endpoints Fly must scrape stay open without a token.
func TestHealthAndMetricsReachableWithoutToken(t *testing.T) {
	withManager(t, authTestInternalToken, "")
	mux := http.NewServeMux()
	registerHandlers(mux)

	for _, path := range []string{"/health", "/metrics"} {
		t.Run(path, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("%s without token: status = %d, want 200", path, rec.Code)
			}
		})
	}
}

// TestAdminRoutesKeepAdminAuth proves admin routes still require the admin
// bearer token (requireAdmin) and are NOT silently converted to the internal
// token: presenting only the internal token is rejected with 401, while the
// correct admin bearer passes the admin gate (it does not return 401). Each
// case uses the method the handler actually accepts so the request reaches the
// requireAdmin check rather than stopping at a method guard.
func TestAdminRoutesKeepAdminAuth(t *testing.T) {
	const adminToken = "0123456789abcdef0123456789abcdef" // >= minAdminTokenLength
	withManager(t, authTestInternalToken, adminToken)
	mux := http.NewServeMux()
	registerHandlers(mux)

	cases := []struct {
		name   string
		method string
		path   string
	}{
		{"register_linq_number", http.MethodPost, "/admin/linq-numbers"},
		{"sessions_count", http.MethodGet, "/admin/sessions/count"},
	}
	for _, c := range cases {
		t.Run(c.name+"_internal_token_rejected", func(t *testing.T) {
			req := httptest.NewRequest(c.method, c.path, strings.NewReader("{}"))
			req.Header.Set("X-WhatsApp-Internal-Token", authTestInternalToken)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("%s with internal token only: status = %d, want 401 (admin bearer required, internal token must not grant access)", c.path, rec.Code)
			}
		})
		t.Run(c.name+"_admin_bearer_passes_gate", func(t *testing.T) {
			req := httptest.NewRequest(c.method, c.path, strings.NewReader("{}"))
			req.Header.Set("Authorization", "Bearer "+adminToken)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code == http.StatusUnauthorized {
				t.Fatalf("%s with valid admin bearer: got 401, admin auth should pass the gate", c.path)
			}
		})
	}
}

// TestRouteAuthCoverage is the guard that makes a future unprotected route fail
// the suite. Every route must be internal-token protected by default; only the
// explicit allowlist (/health, /metrics) may be unauthenticated, and only
// /admin/* routes may use the admin credential instead.
func TestRouteAuthCoverage(t *testing.T) {
	allowedUnauthenticated := map[string]bool{"/health": true, "/metrics": true}
	for _, rt := range serverRoutes() {
		switch rt.auth {
		case routeUnauthenticated:
			if !allowedUnauthenticated[rt.pattern] {
				t.Errorf("route %q is unauthenticated but not in the allowlist; new routes must require the internal token", rt.pattern)
			}
		case routeAdminToken:
			if !strings.HasPrefix(rt.pattern, "/admin/") {
				t.Errorf("route %q uses admin auth but is not under /admin/", rt.pattern)
			}
		case routeInternalToken:
			// Default-protected: this is the safe case.
		default:
			t.Errorf("route %q has an unknown auth kind %d", rt.pattern, rt.auth)
		}
	}
}
