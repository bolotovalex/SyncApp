package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/pem"
	"errors"
	"net"
	"sync"
	"time"
)

func (s *state) authority(ctx context.Context) (tls.Certificate, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return tls.Certificate{}, err
	}
	defer tx.Rollback()
	var cert, key []byte
	err = tx.QueryRowContext(ctx, "SELECT certificate, private_key FROM tls_authority WHERE singleton = 1").Scan(&cert, &key)
	if errors.Is(err, sql.ErrNoRows) {
		cert, key, err = createAuthority()
		if err != nil {
			return tls.Certificate{}, err
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO tls_authority VALUES (1, ?, ?)", cert, key); err != nil {
			return tls.Certificate{}, err
		}
	} else if err != nil {
		return tls.Certificate{}, err
	}
	pair, err := tls.X509KeyPair(cert, key)
	if err != nil || pair.Leaf == nil || !pair.Leaf.IsCA {
		return tls.Certificate{}, errors.New("invalid stored certificate authority")
	}
	return pair, tx.Commit()
}

func createAuthority() (cert, key []byte, err error) {
	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	now := time.Now()
	template := &x509.Certificate{
		Subject:               pkix.Name{CommonName: "Personal Drive Local CA"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.AddDate(10, 0, 0),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLenZero:        true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &privateKey.PublicKey, privateKey)
	if err != nil {
		return nil, nil, err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(privateKey)
	if err != nil {
		return nil, nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), nil
}

type localTLS struct {
	ca   tls.Certificate
	host net.IP
	mu   sync.Mutex
	leaf *tls.Certificate
}

func (l *localTLS) certificate(_ *tls.ClientHelloInfo) (*tls.Certificate, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	ca := l.ca.Leaf
	if l.leaf != nil && l.leaf.Leaf.NotAfter.After(now) &&
		(l.leaf.Leaf.NotAfter.After(now.AddDate(0, 0, 7)) || l.leaf.Leaf.NotAfter.Equal(ca.NotAfter)) {
		return l.leaf, nil
	}
	if now.Before(ca.NotBefore) || !now.Before(ca.NotAfter) {
		return nil, errors.New("local certificate authority is outside its validity period")
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	names := []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback}
	if !l.host.IsUnspecified() && !l.host.IsLoopback() {
		names = append(names, l.host)
	}
	expiry := now.AddDate(0, 0, 30)
	if ca.NotAfter.Before(expiry) {
		expiry = ca.NotAfter
	}
	template := &x509.Certificate{
		Subject:     pkix.Name{CommonName: "Personal Drive"},
		NotBefore:   now.Add(-time.Hour),
		NotAfter:    expiry,
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:    []string{"localhost"},
		IPAddresses: names,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, ca, &key.PublicKey, l.ca.PrivateKey)
	if err != nil {
		return nil, err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	l.leaf = &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}
	return l.leaf, nil
}
