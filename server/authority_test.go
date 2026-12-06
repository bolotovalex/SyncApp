package main

import (
	"bytes"
	"context"
	"crypto/x509"
	"net"
	"testing"
	"time"
)

func TestLocalAuthoritySurvivesRestartAndRenewsLeaf(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s, err := openState(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	first, err := s.authority(ctx)
	if err != nil {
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
	ca, err := s.authority(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first.Certificate[0], ca.Certificate[0]) {
		t.Fatal("local CA changed after restart")
	}
	issuer := localTLS{ca: ca, host: net.IPv4zero}
	leaf, err := issuer.certificate(nil)
	if err != nil {
		t.Fatal(err)
	}
	leaf.Leaf.NotAfter = time.Now().Add(time.Hour)
	renewed, err := issuer.certificate(nil)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(leaf.Certificate[0], renewed.Certificate[0]) {
		t.Fatal("leaf certificate was not renewed")
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca.Leaf)
	for _, name := range []string{"localhost", "127.0.0.1", "::1"} {
		if _, err := renewed.Leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: name}); err != nil {
			t.Errorf("verify leaf for %s: %v", name, err)
		}
	}
}
