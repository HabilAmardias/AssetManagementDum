package controller

import (
	"context"
	"crypto/sha256"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"assetregister/internal/model"
)

func TestHTTPHardening(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	handler, err := New(nil, Config{SecureCookie: true}, logger)
	if err != nil {
		t.Fatal(err)
	}
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, httptest.NewRequest("GET", "/login", nil))
	expect(t, res, 200)
	if res.Header().Get("Strict-Transport-Security") != "max-age=31536000" ||
		res.Header().Get("X-Frame-Options") != "DENY" ||
		res.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("the HTTPS login response is missing browser security headers")
	}

	for _, tc := range []struct {
		contentType, origin, body string
		status                    int
	}{
		{"text/plain", "", `{}`, http.StatusUnsupportedMediaType},
		{"application/json", "", `null`, http.StatusBadRequest},
		{"application/json", "", `{"username":"example","unexpected":true}`, http.StatusBadRequest},
		{"application/json", "", `{} {}`, http.StatusBadRequest},
		{"application/json", "", `{"username":"` + strings.Repeat("a", 32*1024) + `"}`, http.StatusRequestEntityTooLarge},
		{"application/json", "https://untrusted.example", `{}`, http.StatusForbidden},
	} {
		req := httptest.NewRequest("POST", "https://assets.example/api/v1/sessions", strings.NewReader(tc.body))
		req.Header.Set("Content-Type", tc.contentType)
		if tc.origin != "" {
			req.Header.Set("Origin", tc.origin)
		}
		res = httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		expect(t, res, tc.status)
	}
}

func TestLoginResourceLimits(t *testing.T) {
	app := &App{config: Config{TrustProxy: true}, loginSlots: make(chan struct{}, 1)}
	req := httptest.NewRequest("POST", "/api/v1/sessions", strings.NewReader(`{"username":"example","password":"fixture"}`))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "[::1]:1234"
	req.Header.Set("X-Forwarded-For", "192.0.2.1, 2001:db8:1:2::abcd")
	prefix := app.source(req)
	req.Header.Set("X-Forwarded-For", "2001:db8:1:2::ffff")
	if prefix != "2001:db8:1:2::/64" || prefix != app.source(req) {
		t.Fatal("a single IPv6 source should have one shared login budget per /64")
	}
	app.loginSlots <- struct{}{}
	res := httptest.NewRecorder()
	err := app.login(res, req, model.Actor{}, "")
	if problem, ok := err.(*model.Problem); !ok || problem.Status != 429 || res.Header().Get("Retry-After") == "" {
		t.Fatal("a full login queue should return a retryable 429 before reaching the store")
	}
}

func TestSessionAndRecoveryHardening(t *testing.T) {
	store, db := testDatabase(t)
	ctx := context.Background()
	if err := store.Bootstrap(ctx, "Security company", "security-admin", fixtureTemporary); err != nil {
		t.Fatal(err)
	}
	handler, err := New(store, Config{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	admin := &testClient{handler: handler}
	admin.login(t, "security-admin", fixtureTemporary, true)
	if admin.cookie.MaxAge != 15*60 {
		t.Fatalf("reset session cookie max age is %d", admin.cookie.MaxAge)
	}
	expect(t, admin.send("PUT", "/api/v1/password", map[string]string{
		"current_password": fixtureTemporary, "new_password": "12345678901234567890",
	}, true), 400)
	expect(t, admin.send("PUT", "/api/v1/password", map[string]string{
		"current_password": fixtureTemporary, "new_password": fixturePassword,
	}, true), 204)
	admin.login(t, "security-admin", fixturePassword, false)
	if admin.cookie.MaxAge != 12*60*60 {
		t.Fatalf("normal session cookie max age is %d", admin.cookie.MaxAge)
	}
	hash := sha256.Sum256([]byte(admin.cookie.Value))
	update := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	update("UPDATE sessions SET last_seen_at=now()-interval '25 minutes' WHERE token_hash=$1", hash[:])
	expect(t, admin.send("GET", "/api/v1/sessions/current", nil, false), 200)
	var fresh bool
	if err := db.QueryRow("SELECT last_seen_at>now()-interval '1 minute' FROM sessions WHERE token_hash=$1", hash[:]).Scan(&fresh); err != nil || !fresh {
		t.Fatalf("last activity was not refreshed: %v", err)
	}
	update("UPDATE sessions SET last_seen_at=now()-interval '31 minutes' WHERE token_hash=$1", hash[:])
	expect(t, admin.send("GET", "/api/v1/sessions/current", nil, false), 401)
	admin.login(t, "security-admin", fixturePassword, false)
	hash = sha256.Sum256([]byte(admin.cookie.Value))
	update("UPDATE sessions SET expires_at=now()-interval '1 minute' WHERE token_hash=$1", hash[:])
	expect(t, admin.send("GET", "/api/v1/sessions/current", nil, false), 401)

	if err := store.RecoverAdmin(ctx, "security-admin", fixtureTemporary); err != nil {
		t.Fatal(err)
	}
	update("UPDATE users SET password_changed=now()-interval '25 hours' WHERE username='security-admin'")
	expect(t, admin.send("POST", "/api/v1/sessions", map[string]string{
		"username": "security-admin", "password": fixtureTemporary,
	}, false), 401)
	if err := store.RecoverAdmin(ctx, "security-admin", fixtureTemporary); err != nil {
		t.Fatal(err)
	}
	admin.login(t, "security-admin", fixtureTemporary, true)
	expect(t, admin.send("GET", "/api/v1/assets", nil, false), 403)
}
