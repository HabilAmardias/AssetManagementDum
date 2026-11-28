package controller

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"assetregister/internal/model"
	"assetregister/internal/view"
)

type Config struct {
	SecureCookie bool
	TrustProxy   bool
}

type App struct {
	store      *model.Store
	mux        *http.ServeMux
	screen     *view.Renderer
	log        *slog.Logger
	config     Config
	limits     loginLimits
	loginSlots chan struct{}
}

func New(store *model.Store, cfg Config, logger *slog.Logger) (http.Handler, error) {
	screen, err := view.New(logger)
	if err != nil {
		return nil, err
	}
	a := &App{store: store, config: cfg, log: logger, screen: screen, mux: http.NewServeMux(), loginSlots: make(chan struct{}, 8)}
	a.mux.Handle("GET /static/", view.Static())
	a.routes()
	origin := http.NewCrossOriginProtection()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", "default-src 'self'; object-src 'none'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "same-origin")
		if cfg.SecureCookie {
			w.Header().Set("Strict-Transport-Security", "max-age=31536000")
		}
		if !strings.HasPrefix(r.URL.Path, "/static/") {
			w.Header().Set("Cache-Control", "no-store")
		}
		if err := origin.Check(r); err != nil {
			logger.Warn("cross-origin request denied", "method", r.Method)
			a.fail(w, r, model.Actor{}, "", &model.Problem{Status: 403, Message: "This request came from a different origin."})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
		defer cancel()
		a.mux.ServeHTTP(w, r.WithContext(ctx))
	}), nil
}

func api(r *http.Request) bool { return strings.HasPrefix(r.URL.Path, "/api/v1/") }

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func (a *App) success(w http.ResponseWriter, r *http.Request, v view.Page, value any) {
	if api(r) {
		writeJSON(w, 200, value)
		return
	}
	if r.URL.Query().Get("saved") == "1" {
		v.Notice = "Saved successfully."
	}
	a.screen.Render(w, v, 200)
}

func (a *App) changed(w http.ResponseWriter, r *http.Request, status int, value any, destination string) {
	if api(r) {
		if status == http.StatusNoContent {
			w.WriteHeader(status)
		} else {
			writeJSON(w, status, value)
		}
		return
	}
	http.Redirect(w, r, destination, http.StatusSeeOther)
}

func (a *App) fail(w http.ResponseWriter, r *http.Request, actor model.Actor, csrf string, err error) {
	var issue *model.Problem
	if !errors.As(err, &issue) {
		// Database errors can contain submitted values. Keep their raw text out of request logs.
		a.log.Error("request failed", "method", r.Method, "route", r.Pattern, "error_type", errorType(err))
		issue = &model.Problem{Status: 500, Message: "The request could not be completed. Please try again."}
	}
	if api(r) {
		writeJSON(w, issue.Status, map[string]any{"status": issue.Status, "error": issue.Message})
		return
	}
	switch {
	case errors.Is(err, model.ErrSignedOut):
		http.Redirect(w, r, "/login", http.StatusSeeOther)
	case errors.Is(err, model.ErrReset):
		http.Redirect(w, r, "/password", http.StatusSeeOther)
	case r.URL.Path == "/login":
		a.screen.Render(w, view.Page{Page: "login", Title: "Sign in", Error: issue.Message}, issue.Status)
	case r.URL.Path == "/password":
		a.screen.Render(w, view.Page{Page: "password", Title: "Change password", Actor: actor, CSRF: csrf, Error: issue.Message}, issue.Status)
	default:
		a.screen.Render(w, view.Page{Page: "error", Title: http.StatusText(issue.Status), Actor: actor, CSRF: csrf, Error: issue.Message}, issue.Status)
	}
}

func errorType(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	if errors.Is(err, context.Canceled) {
		return "canceled"
	}
	return "operation"
}

func (a *App) cookieName() string {
	if a.config.SecureCookie {
		return "__Host-asset_session"
	}
	return "asset_session"
}

func (a *App) setCookie(w http.ResponseWriter, value string, resetOnly bool) {
	age := int(model.SessionLifetime(resetOnly).Seconds())
	if value == "" {
		age = -1
	}
	http.SetCookie(w, &http.Cookie{Name: a.cookieName(), Value: value, Path: "/", Secure: a.config.SecureCookie,
		HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: age})
}

func csrfFor(token string) string {
	mac := hmac.New(sha256.New, []byte(token))
	_, _ = mac.Write([]byte("asset-register/session-csrf/v1"))
	return hex.EncodeToString(mac.Sum(nil))
}

type endpoint func(http.ResponseWriter, *http.Request, model.Actor, string) error

func (a *App) route(pattern string, auth, reset bool, kind, action string, fn endpoint) {
	a.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		var actor model.Actor
		var csrf string
		if auth {
			cookie, err := r.Cookie(a.cookieName())
			if err != nil {
				a.fail(w, r, actor, "", model.ErrSignedOut)
				return
			}
			actor, err = a.store.Session(r.Context(), cookie.Value)
			if err != nil {
				a.fail(w, r, actor, "", err)
				return
			}
			csrf = csrfFor(cookie.Value)
			if actor.ResetOnly && !reset {
				a.fail(w, r, actor, csrf, model.ErrReset)
				return
			}
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			r.Body = http.MaxBytesReader(w, r.Body, 32*1024)
			if !api(r) {
				if err := r.ParseForm(); err != nil {
					a.fail(w, r, actor, csrf, invalidBody(err, "The form could not be read."))
					return
				}
			}
			if auth {
				value := r.Header.Get("X-CSRF-Token")
				if !api(r) {
					value = r.PostForm.Get("csrf")
				}
				if !hmac.Equal([]byte(value), []byte(csrf)) {
					a.recordDenial(actor, kind, "", "security.csrf_denied")
					a.fail(w, r, actor, csrf, &model.Problem{Status: 403, Message: "Your form expired. Reload the page and try again."})
					return
				}
			}
		}
		if err := fn(w, r, actor, csrf); err != nil {
			var issue *model.Problem
			if actor.ID != "" && errors.As(err, &issue) && (issue.Status == 403 || issue.Status == 404 || issue.Status == 409) {
				if action != "" {
					a.recordDenial(actor, kind, r.PathValue("id"), action)
				} else if issue.Status == 403 || issue.Status == 404 {
					a.log.Warn("protected route denied", "route", r.Pattern, "actor_id", actor.ID, "status", issue.Status)
				}
			}
			a.fail(w, r, actor, csrf, err)
		}
	})
}

func (a *App) recordDenial(actor model.Actor, kind, id, action string) {
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	if err := a.store.Denial(ctx, actor, kind, id, action); err != nil {
		a.log.Warn("denial audit write failed", "action", action, "actor_id", actor.ID)
	}
}

func readJSON(r *http.Request, value any) error {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		return &model.Problem{Status: http.StatusUnsupportedMediaType, Message: "Send the request as application/json."}
	}
	dec := json.NewDecoder(r.Body)
	var object json.RawMessage
	if err := dec.Decode(&object); err != nil {
		return invalidBody(err, "Provide a valid JSON request body.")
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); err != io.EOF {
		return invalidBody(err, "Provide exactly one JSON object.")
	}
	if len(object) == 0 || object[0] != '{' || !utf8.Valid(object) {
		return &model.Problem{Status: http.StatusBadRequest, Message: "Provide a JSON object."}
	}
	objDecoder := json.NewDecoder(bytes.NewReader(object))
	objDecoder.DisallowUnknownFields()
	if err := objDecoder.Decode(value); err != nil {
		return invalidBody(err, "Provide a valid JSON request body.")
	}
	return nil
}

func invalidBody(err error, message string) error {
	var overLimit *http.MaxBytesError
	if errors.As(err, &overLimit) {
		return &model.Problem{Status: http.StatusRequestEntityTooLarge, Message: "The request body is too large."}
	}
	return &model.Problem{Status: http.StatusBadRequest, Message: message}
}

type loginLimits struct {
	mu    sync.Mutex
	start time.Time
	seen  map[string]int
}

func (l *loginLimits) allow(remote string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.seen == nil || now.Sub(l.start) >= time.Minute {
		l.start, l.seen = now, make(map[string]int)
	}
	if (l.seen[remote] == 0 && len(l.seen) >= 4096) || l.seen[remote] >= 180 {
		return false
	}
	l.seen[remote]++
	return true
}

func (a *App) source(r *http.Request) string {
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	if a.config.TrustProxy && net.ParseIP(host).IsLoopback() {
		parts := strings.Split(r.Header.Get("X-Forwarded-For"), ",")
		if forwarded, err := netip.ParseAddr(strings.TrimSpace(parts[len(parts)-1])); err == nil && forwarded.Zone() == "" {
			host = forwarded.String()
		}
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return "unknown"
	}
	ip = ip.Unmap()
	if ip.Is6() {
		return netip.PrefixFrom(ip, 64).Masked().String()
	}
	return ip.String()
}

func intValue(s string) int64 { result, _ := strconv.ParseInt(s, 10, 64); return result }
