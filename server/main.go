package main

import (
	"context"
	"crypto/tls"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"gopkg.in/yaml.v3"
)

type config struct {
	Server struct {
		Host string `yaml:"host"`
		Port int    `yaml:"port"`
	} `yaml:"server"`
	Storage struct {
		Data   string `yaml:"data"`
		System string `yaml:"system"`
	} `yaml:"storage"`
	TLS struct {
		Mode     string `yaml:"mode"`
		CertFile string `yaml:"cert_file"`
		KeyFile  string `yaml:"key_file"`
	} `yaml:"tls"`
}

func loadConfig(input io.Reader) (config, error) {
	var cfg config
	cfg.Server.Host = "0.0.0.0"
	cfg.Server.Port = 8443
	cfg.Storage.System = "/system"
	cfg.Storage.Data = "/data"
	cfg.TLS.Mode = "auto"
	decoder := yaml.NewDecoder(input)
	decoder.KnownFields(true)
	if err := decoder.Decode(&cfg); err != nil {
		return cfg, errors.New("invalid server configuration")
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return cfg, errors.New("configuration must contain one YAML document")
	}
	if net.ParseIP(cfg.Server.Host) == nil || cfg.Server.Port < 1 || cfg.Server.Port > 65535 {
		return cfg, errors.New("server.host must be an IP address and server.port must be in 1..65535")
	}
	switch cfg.TLS.Mode {
	case "auto":
		if cfg.TLS.CertFile != "" || cfg.TLS.KeyFile != "" {
			return cfg, errors.New("custom certificate paths require tls.mode custom")
		}
	case "custom", "proxy":
		if cfg.TLS.CertFile == "" || cfg.TLS.KeyFile == "" {
			return cfg, errors.New("tls.mode custom or proxy requires tls.cert_file and tls.key_file")
		}
	default:
		return cfg, errors.New("tls.mode must be auto, custom, or proxy")
	}
	if !filepath.IsAbs(cfg.Storage.System) || !filepath.IsAbs(cfg.Storage.Data) ||
		pathsOverlap(cfg.Storage.System, cfg.Storage.Data) {
		return cfg, errors.New("storage.data and storage.system must be separate absolute directories")
	}
	return cfg, nil
}

func routes(s *state) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, "{\"status\":\"ok\"}\n")
	})
	mux.HandleFunc("GET /{$}", dashboard(s))
	webFileRoutes(mux)
	s.identityRoutes(mux)
	if s.storage != nil {
		s.storageRoutes(mux)
	}
	return mux
}

func run(ctx context.Context, cfg config, s *state) error {
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
	if cfg.TLS.Mode == "custom" || cfg.TLS.Mode == "proxy" {
		pair, err := tls.LoadX509KeyPair(cfg.TLS.CertFile, cfg.TLS.KeyFile)
		if err != nil {
			return errors.New("cannot load configured TLS certificate and key")
		}
		tlsConfig.Certificates = []tls.Certificate{pair}
	} else {
		ca, err := s.authority(ctx)
		if err != nil {
			return err
		}
		issuer := &localTLS{ca: ca, host: net.ParseIP(cfg.Server.Host)}
		if _, err := issuer.certificate(nil); err != nil {
			return err
		}
		tlsConfig.GetCertificate = issuer.certificate
	}
	address := net.JoinHostPort(cfg.Server.Host, strconv.Itoa(cfg.Server.Port))
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	defer listener.Close()
	return serve(ctx, listener, tlsConfig, routes(s))
}

func serve(ctx context.Context, listener net.Listener, tlsConfig *tls.Config, handler http.Handler) error {
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    16 * 1024,
		TLSConfig:         tlsConfig,
	}
	stopped := make(chan error, 1)
	go func() { stopped <- srv.ServeTLS(listener, "", "") }()
	select {
	case err := <-stopped:
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdown); err != nil {
			_ = srv.Close()
			return fmt.Errorf("shutdown: %w", err)
		}
		if err := <-stopped; !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}
}

func command(ctx context.Context, args []string, stdin io.Reader, stdout io.Writer) error {
	admin := len(args) == 3 && args[1] == "create-admin"
	exportCA := len(args) == 2 && args[1] == "export-ca"
	if len(args) != 1 && !admin && !exportCA {
		return errors.New("usage: personal-drive-server CONFIG.yaml [create-admin USERNAME | export-ca]")
	}
	input, err := os.Open(args[0])
	if err != nil {
		return errors.New("cannot open server configuration")
	}
	cfg, err := loadConfig(input)
	_ = input.Close()
	if err != nil {
		return err
	}
	s, err := openState(ctx, cfg.Storage.System)
	if err != nil {
		return fmt.Errorf("open server state: %w", err)
	}
	defer s.db.Close()
	if admin {
		return s.createAdmin(ctx, args[2], stdin)
	}
	if exportCA {
		if cfg.TLS.Mode != "auto" {
			return errors.New("export-ca requires tls.mode auto")
		}
		ca, err := s.authority(ctx)
		if err != nil {
			return err
		}
		return pem.Encode(stdout, &pem.Block{Type: "CERTIFICATE", Bytes: ca.Certificate[0]})
	}
	storage, err := openFileStorage(cfg.Storage.Data, cfg.Storage.System)
	if err != nil {
		return fmt.Errorf("open file storage: %w", err)
	}
	defer storage.close()
	s.storage = storage
	if err := s.recoverCreates(ctx); err != nil {
		return fmt.Errorf("recover prepared creations: %w", err)
	}
	if err := s.recoverDeletes(ctx); err != nil {
		return fmt.Errorf("recover prepared deletions: %w", err)
	}
	if err := s.recoverReplacements(ctx); err != nil {
		return fmt.Errorf("recover prepared replacements: %w", err)
	}
	if err := s.recoverMoves(ctx); err != nil {
		return fmt.Errorf("recover prepared moves: %w", err)
	}
	if err := s.recoverFolders(ctx); err != nil {
		return fmt.Errorf("recover prepared folders: %w", err)
	}
	if err := s.recoverTreeMoves(ctx); err != nil {
		return fmt.Errorf("recover prepared tree moves: %w", err)
	}
	maintenanceCtx, stopMaintenance := context.WithCancel(ctx)
	maintenanceDone := make(chan struct{})
	go func() {
		defer close(maintenanceDone)
		s.maintainHistory(maintenanceCtx)
	}()
	reconcileDone := make(chan struct{})
	go func() {
		defer close(reconcileDone)
		s.maintainExternalChanges(maintenanceCtx)
	}()
	defer func() {
		stopMaintenance()
		<-maintenanceDone
		<-reconcileDone
	}()
	return run(ctx, cfg, s)
}

func main() {
	syscall.Umask(0077)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := command(ctx, os.Args[1:], os.Stdin, os.Stdout); err != nil {
		log.Fatal(err)
	}
}
