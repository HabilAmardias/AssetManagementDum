package view

import (
	"bytes"
	"embed"
	"encoding/json"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"assetregister/internal/model"
)

//go:embed templates/*.html static/*
var files embed.FS

type Renderer struct {
	templates *template.Template
	log       *slog.Logger
}

type Page struct {
	Page, Title, Subtitle, Active string
	Actor                         model.Actor
	CSRF, Error, Notice           string
	Data                          any
}

type Pagination struct {
	Label                 string
	Number                int
	First, Previous, Next string
}

type passwordField struct {
	ID, Name, Label, Autocomplete string
}

func New(logger *slog.Logger) (*Renderer, error) {
	t, err := template.New("shell").Funcs(template.FuncMap{
		"passwordField": func(id, name, label, autocomplete string) passwordField {
			return passwordField{ID: id, Name: name, Label: label, Autocomplete: autocomplete}
		},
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
	return &Renderer{templates: t, log: logger}, nil
}

func Static() http.Handler {
	assets, err := fs.Sub(files, "static")
	if err != nil {
		panic(err)
	}
	return http.StripPrefix("/static/", http.FileServerFS(assets))
}

func stateName(state string) string {
	switch state {
	case model.PendingChecker:
		return "Awaiting checker"
	case model.PendingSigner:
		return "Awaiting signer"
	case model.Applied:
		return "Applied"
	case model.Rejected:
		return "Rejected"
	case model.Invalidated:
		return "Invalidated"
	}
	return state
}

func (r *Renderer) Render(w http.ResponseWriter, v Page, status int) {
	var out bytes.Buffer
	if err := r.templates.ExecuteTemplate(&out, "shell", v); err != nil {
		r.log.Error("render page", "page", v.Page, "error", err)
		http.Error(w, "The page could not be displayed.", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(out.Bytes())
}
