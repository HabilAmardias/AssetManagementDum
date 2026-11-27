package httpapp

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"assetregister/internal/platform"
)

//go:embed templates/*.html static/*
var files embed.FS

type Config struct {
	SecureCookie bool
	TrustProxy   bool
}

type App struct {
	store     *platform.Store
	mux       *http.ServeMux
	templates *template.Template
	log       *slog.Logger
	config    Config
	limits    loginLimits
}

type view struct {
	Page, Title, Subtitle, Active string
	Actor                         platform.Actor
	CSRF, Error, Notice           string
	Data                          any
}

func New(store *platform.Store, cfg Config, logger *slog.Logger) (http.Handler, error) {
	t, err := template.New("shell").Funcs(template.FuncMap{
		"short": func(s string) string {
			if len(s) > 8 {
				return s[:8]
			}
			return s
		},
		"stamp": func(t time.Time) string { return t.UTC().Format("02 Jan 2006 · 15:04 UTC") },
		"date":  func(t time.Time) string { return t.UTC().Format("02 Jan 2006") },
		"state": stateName,
		"member": func(roles []string, role string) bool {
			for _, r := range roles {
				if r == role {
					return true
				}
			}
			return false
		},
		"json": func(value any) string { b, _ := json.MarshalIndent(value, "", "  "); return string(b) },
		"title": func(s string) string {
			if len(s) == 0 {
				return ""
			}
			return strings.ToUpper(s[:1]) + s[1:]
		},
	}).ParseFS(files, "templates/*.html")
	if err != nil {
		return nil, err
	}
	a := &App{store: store, config: cfg, log: logger, templates: t, mux: http.NewServeMux()}
	assets, err := fs.Sub(files, "static")
	if err != nil {
		return nil, err
	}
	a.mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(assets)))
	a.routes()
	origin := http.NewCrossOriginProtection()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", "default-src 'self'; object-src 'none'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "same-origin")
		if !strings.HasPrefix(r.URL.Path, "/static/") {
			w.Header().Set("Cache-Control", "no-store")
		}
		if err := origin.Check(r); err != nil {
			a.fail(w, r, platform.Actor{}, "", &platform.Problem{Status: 403, Message: "This request came from a different origin."})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
		defer cancel()
		a.mux.ServeHTTP(w, r.WithContext(ctx))
	}), nil
}

func stateName(state string) string {
	switch state {
	case platform.PendingChecker:
		return "Awaiting checker"
	case platform.PendingSigner:
		return "Awaiting signer"
	case platform.Applied:
		return "Applied"
	case platform.Rejected:
		return "Rejected"
	case platform.Invalidated:
		return "Invalidated"
	}
	return state
}

func api(r *http.Request) bool { return strings.HasPrefix(r.URL.Path, "/api/v1/") }

func (a *App) render(w http.ResponseWriter, v view, status int) {
	var out bytes.Buffer
	if err := a.templates.ExecuteTemplate(&out, "shell", v); err != nil {
		a.log.Error("render page", "page", v.Page, "error", err)
		http.Error(w, "The page could not be displayed.", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(out.Bytes())
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func (a *App) success(w http.ResponseWriter, r *http.Request, v view, value any) {
	if api(r) {
		writeJSON(w, 200, value)
		return
	}
	if r.URL.Query().Get("saved") == "1" {
		v.Notice = "Saved successfully."
	}
	a.render(w, v, 200)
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

func (a *App) fail(w http.ResponseWriter, r *http.Request, actor platform.Actor, csrf string, err error) {
	var issue *platform.Problem
	if !errors.As(err, &issue) {
		// Database errors can contain submitted values. Keep their raw text out of request logs.
		a.log.Error("request failed", "method", r.Method, "route", r.Pattern, "error_type", errorType(err))
		issue = &platform.Problem{Status: 500, Message: "The request could not be completed. Please try again."}
	}
	if api(r) {
		writeJSON(w, issue.Status, map[string]any{"status": issue.Status, "error": issue.Message})
		return
	}
	switch {
	case errors.Is(err, platform.ErrSignedOut):
		http.Redirect(w, r, "/login", http.StatusSeeOther)
	case errors.Is(err, platform.ErrReset):
		http.Redirect(w, r, "/password", http.StatusSeeOther)
	case r.URL.Path == "/login":
		a.render(w, view{Page: "login", Title: "Sign in", Error: issue.Message}, issue.Status)
	case r.URL.Path == "/password":
		a.render(w, view{Page: "password", Title: "Change password", Actor: actor, CSRF: csrf, Error: issue.Message}, issue.Status)
	default:
		a.render(w, view{Page: "error", Title: http.StatusText(issue.Status), Actor: actor, CSRF: csrf, Error: issue.Message}, issue.Status)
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

func (a *App) setCookie(w http.ResponseWriter, value string) {
	age := 12 * 60 * 60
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

type endpoint func(http.ResponseWriter, *http.Request, platform.Actor, string) error

func (a *App) route(pattern string, auth, reset bool, kind, action string, fn endpoint) {
	a.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		var actor platform.Actor
		var csrf string
		if auth {
			cookie, err := r.Cookie(a.cookieName())
			if err != nil {
				a.fail(w, r, actor, "", platform.ErrSignedOut)
				return
			}
			actor, err = a.store.Session(r.Context(), cookie.Value)
			if err != nil {
				a.fail(w, r, actor, "", err)
				return
			}
			csrf = csrfFor(cookie.Value)
			if actor.ResetOnly && !reset {
				a.fail(w, r, actor, csrf, platform.ErrReset)
				return
			}
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			r.Body = http.MaxBytesReader(w, r.Body, 32*1024)
			if !api(r) {
				if err := r.ParseForm(); err != nil {
					a.fail(w, r, actor, csrf, &platform.Problem{Status: 400, Message: "The form could not be read."})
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
					a.fail(w, r, actor, csrf, &platform.Problem{Status: 403, Message: "Your form expired. Reload the page and try again."})
					return
				}
			}
		}
		if err := fn(w, r, actor, csrf); err != nil {
			var issue *platform.Problem
			if action != "" && actor.ID != "" && errors.As(err, &issue) && (issue.Status == 403 || issue.Status == 404 || issue.Status == 409) {
				a.recordDenial(actor, kind, r.PathValue("id"), action)
			}
			a.fail(w, r, actor, csrf, err)
		}
	})
}

func (a *App) recordDenial(actor platform.Actor, kind, id, action string) {
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	if err := a.store.Denial(ctx, actor, kind, id, action); err != nil {
		a.log.Warn("denial audit write failed", "action", action, "actor_id", actor.ID)
	}
}

func readJSON(r *http.Request, value any) error {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(value); err == nil {
		var extra json.RawMessage
		if dec.Decode(&extra) == io.EOF {
			return nil
		}
	}
	return &platform.Problem{Status: 400, Message: "Provide a valid JSON request body."}
}

type loginLimits struct {
	mu    sync.Mutex
	start time.Time
	seen  map[string]int
}

func (l *loginLimits) allow(remote string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if now.Sub(l.start) >= time.Minute {
		l.start, l.seen = now, make(map[string]int)
	}
	if l.seen[remote] == 0 && len(l.seen) >= 4096 {
		return false
	}
	l.seen[remote]++
	return l.seen[remote] <= 180
}

func (a *App) source(r *http.Request) string {
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	if a.config.TrustProxy && net.ParseIP(host).IsLoopback() {
		parts := strings.Split(r.Header.Get("X-Forwarded-For"), ",")
		if forwarded := net.ParseIP(strings.TrimSpace(parts[len(parts)-1])); forwarded != nil {
			return forwarded.String()
		}
	}
	return host
}

func intValue(s string) int64 { result, _ := strconv.ParseInt(s, 10, 64); return result }

func offset(v url.Values) int { return int(min(max(0, intValue(v.Get("page"))-1), 100000)) * 50 }

func nextPage(r *http.Request, count int) string {
	if count < 50 {
		return ""
	}
	q := r.URL.Query()
	q.Set("page", strconv.Itoa(offset(q)/50+2))
	return "?" + q.Encode()
}
