package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestLoadConfig(t *testing.T) {
	const valid = "tls: {mode: custom, cert_file: /tls/cert.pem, key_file: /tls/key.pem}\n"
	cfg, err := loadConfig(strings.NewReader(valid))
	if err != nil || cfg.Server.Host != "0.0.0.0" || cfg.Server.Port != 8443 {
		t.Fatalf("load defaults: %#v, %v", cfg.Server, err)
	}
	proxy := strings.Replace(valid, "mode: custom", "mode: proxy", 1)
	if _, err := loadConfig(strings.NewReader(proxy)); err != nil {
		t.Fatalf("load proxy TLS configuration: %v", err)
	}
	for _, invalid := range []string{
		"server: {port: 0}\n" + valid,
		"server: {typo: 8443}\n" + valid,
		"tls: {mode: proxy}\n",
		"storage: {data: /system/subdir, system: /system}\n" + valid,
		valid + "---\n{}\n",
	} {
		if _, err := loadConfig(strings.NewReader(invalid)); err == nil {
			t.Errorf("accepted invalid configuration %q", invalid)
		}
	}
}

func TestHTTPSHealthAndShutdown(t *testing.T) {
	fixture := httptest.NewTLSServer(http.NotFoundHandler())
	defer fixture.Close()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s, err := openState(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.db.Close()
	stopped := make(chan error, 1)
	go func() { stopped <- serve(ctx, listener, fixture.TLS, routes(s)) }()

	roots := x509.NewCertPool()
	roots.AddCert(fixture.Certificate())
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 3 * time.Second}
	response, err := client.Get("https://" + listener.Addr().String() + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil || response.StatusCode != http.StatusOK || string(body) != "{\"status\":\"ok\"}\n" {
		t.Fatalf("unexpected health response: %d %q %v", response.StatusCode, body, err)
	}
	cancel()
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("server did not stop after cancellation")
	}
}
