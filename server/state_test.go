package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDashboardAfterRestart(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s, err := openState(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	const secret = "local-regression-fixture"
	id := s.id
	if err := s.createAdmin(ctx, "admin", strings.NewReader(secret+"\r\n")); err != nil {
		s.db.Close()
		t.Fatal(err)
	}
	if err := s.db.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = openState(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	defer s.db.Close()
	if id == "" || s.id != id {
		t.Fatal("server identity changed after reopen")
	}
	if err := s.createAdmin(ctx, "replacement", strings.NewReader(secret)); err == nil {
		t.Fatal("second bootstrap replaced the first administrator")
	}

	handler := routes(s)
	request := httptest.NewRequest(http.MethodGet, "/?lang=ru", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusUnauthorized || response.Header().Get("WWW-Authenticate") == "" {
		t.Fatalf("anonymous dashboard status = %d", response.Code)
	}
	request.SetBasicAuth("admin", secret)
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), id) ||
		!strings.Contains(response.Body.String(), "Состояние сервера") {
		t.Fatalf("authenticated dashboard status = %d", response.Code)
	}
	request.SetBasicAuth("other", secret)
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("other user dashboard status = %d", response.Code)
	}
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusTooManyRequests {
		t.Fatalf("repeated authentication attempt status = %d", response.Code)
	}
}
