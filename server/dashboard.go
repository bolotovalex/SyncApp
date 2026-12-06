package main

import (
	"bytes"
	_ "embed"
	"html/template"
	"net/http"
)

//go:embed dashboard.html
var dashboardHTML string

var dashboardTemplate = template.Must(template.New("dashboard").Parse(dashboardHTML))

func dashboard(s *state) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'")
		if token := bearer(r); token != "" {
			user, err := sessionAccount(r.Context(), s.db, token)
			if err != nil || !user.Admin {
				rejectCredentials(w)
				return
			}
			renderDashboard(w, r, s.id, user.Username)
			return
		}
		username, password, ok := r.BasicAuth()
		if !ok || !validUsername.MatchString(username) || len(password) < 12 || len(password) > 512 {
			rejectCredentials(w)
			return
		}
		if !s.passwordGate.enter() {
			retryAuthentication(w)
			return
		}
		authenticated, err := s.authenticate(r.Context(), username, password)
		s.passwordGate.leave(authenticated)
		if err != nil {
			http.Error(w, "Server state unavailable", http.StatusServiceUnavailable)
			return
		}
		if !authenticated {
			rejectCredentials(w)
			return
		}
		renderDashboard(w, r, s.id, username)
	}
}

func renderDashboard(w http.ResponseWriter, r *http.Request, serverID, username string) {
	data := struct {
		Russian  bool
		ServerID string
		Username string
	}{r.URL.Query().Get("lang") == "ru", serverID, username}
	var body bytes.Buffer
	if err := dashboardTemplate.Execute(&body, data); err != nil {
		http.Error(w, "Could not render dashboard", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = body.WriteTo(w)
}

func rejectCredentials(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Basic realm="Personal Drive", charset="UTF-8"`)
	http.Error(w, "Administrator credentials required", http.StatusUnauthorized)
}

func retryAuthentication(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "1")
	http.Error(w, "Try again shortly", http.StatusTooManyRequests)
}
