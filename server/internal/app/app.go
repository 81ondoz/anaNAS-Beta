// SPDX-License-Identifier: AGPL-3.0-only

// Package app wires ananas-api together: configuration, database, services and the HTTPS server.
package app

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/81ondoz/ananas/server/internal/agentclient"
	"github.com/81ondoz/ananas/server/internal/api"
	"github.com/81ondoz/ananas/server/internal/auth"
	"github.com/81ondoz/ananas/server/internal/backup"
	"github.com/81ondoz/ananas/server/internal/certs"
	"github.com/81ondoz/ananas/server/internal/cloudsync"
	"github.com/81ondoz/ananas/server/internal/eventlog"
	"github.com/81ondoz/ananas/server/internal/files"
	"github.com/81ondoz/ananas/server/internal/guard"
	"github.com/81ondoz/ananas/server/internal/hub"
	"github.com/81ondoz/ananas/server/internal/jobs"
	"github.com/81ondoz/ananas/server/internal/metrics"
	"github.com/81ondoz/ananas/server/internal/nas"
	"github.com/81ondoz/ananas/server/internal/notifications"
	"github.com/81ondoz/ananas/server/internal/pve"
	"github.com/81ondoz/ananas/server/internal/reconcile"
	"github.com/81ondoz/ananas/server/internal/secrets"
	"github.com/81ondoz/ananas/server/internal/snapsched"
	"github.com/81ondoz/ananas/server/internal/store"
	"github.com/81ondoz/ananas/server/internal/system"
	"github.com/81ondoz/ananas/web"
)

// Version is set at build time with -ldflags "-X ...app.Version=...".
var Version = "0.0.0-dev"

// Config is the content of /etc/ananas/api.yaml. Unknown keys are errors.
type Config struct {
	// Listen is the HTTPS address, for example "0.0.0.0:443".
	Listen string `yaml:"listen"`
	// DataDir holds the database, the secret key, the setup token and the self-signed certificate.
	DataDir string `yaml:"data_dir"`
	TLS     struct {
		// CertFile and KeyFile select a certificate managed by the administrator (reloaded when the file
		// changes). When both are empty the interface chooses: the anaNAS interface CA or ACME.
		CertFile string `yaml:"cert_file"`
		KeyFile  string `yaml:"key_file"`
		// Names are extra DNS names and IP addresses for the self-signed certificate.
		Names []string `yaml:"names"`
	} `yaml:"tls"`
	// Agent is the mutual TLS channel to ananas-agent. Omit it to run without the agent.
	Agent *struct {
		URL      string `yaml:"url"`
		CAFile   string `yaml:"ca_file"`
		CertFile string `yaml:"cert_file"`
		KeyFile  string `yaml:"key_file"`
	} `yaml:"agent"`
	// Proxmox is the API of the host. Omit it to run without it.
	Proxmox *struct {
		URL         string `yaml:"url"`
		Node        string `yaml:"node"`
		TokenID     string `yaml:"token_id"`
		TokenFile   string `yaml:"token_file"`
		CAFile      string `yaml:"ca_file"`
		Fingerprint string `yaml:"fingerprint"`
		// VMID is the container anaNAS itself runs in.
		VMID int `yaml:"vmid"`
	} `yaml:"proxmox"`
}

// LoadConfig reads and checks the configuration file.
func LoadConfig(path string) (*Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var c Config
	dec := yaml.NewDecoder(f)
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if c.Listen == "" {
		c.Listen = "0.0.0.0:443"
	}
	if _, _, err := net.SplitHostPort(c.Listen); err != nil {
		return nil, fmt.Errorf("%s: listen: %w", path, err)
	}
	if c.DataDir == "" {
		c.DataDir = "/var/lib/ananas"
	}
	if (c.TLS.CertFile == "") != (c.TLS.KeyFile == "") {
		return nil, fmt.Errorf("%s: tls: set both cert_file and key_file, or neither", path)
	}
	return &c, nil
}

// Run starts the service and blocks until ctx is cancelled or the server fails.
func Run(ctx context.Context, cfg *Config, log *slog.Logger) error {
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return err
	}
	db, err := store.Open(ctx, filepath.Join(cfg.DataDir, "ananas.db"))
	if err != nil {
		return err
	}
	defer db.Close()
	box, err := secrets.LoadOrCreate(filepath.Join(cfg.DataDir, "secret.key"))
	if err != nil {
		return err
	}

	// First run: a one-time token, readable only by root in the container, guards the creation of the
	// administrator.
	tokenPath := filepath.Join(cfg.DataDir, "setup-token")
	authSvc := auth.New(db, box, auth.Options{})
	needed, err := authSvc.SetupNeeded(ctx)
	if err != nil {
		return err
	}
	setupToken := ""
	if needed {
		if setupToken, err = loadOrCreateToken(tokenPath); err != nil {
			return err
		}
		authSvc = auth.New(db, box, auth.Options{SetupToken: setupToken})
		log.Info("first run: no administrator yet; the setup token is in " + tokenPath)
	} else {
		_ = os.Remove(tokenPath)
	}

	h := hub.New()
	events := eventlog.New(db, h)
	rec := reconcile.New()
	jm := jobs.New(db, h, 2)
	api.RegisterJobs(jm, rec)

	cloud := cloudsync.New(&cloudsync.Service{DB: db, Jobs: jm, Events: events, Box: box,
		KeyFile: filepath.Join(cfg.DataDir, "secret.key"), Version: Version, Logger: log})
	// Before jm.Start: the hook of the iPhone backups must see the agent jobs the manager re-attaches to (invariant 8).
	bk := backup.New(&backup.Service{DB: db, Jobs: jm, Events: events, Logger: log})
	notify := notifications.New(&notifications.Service{DB: db, Events: events, Box: box, Logger: log})
	// The interface certificate is served through GetCertificate, so a new one needs no restart.
	cm := &certs.Manager{DB: db, Box: box, Events: events, Logger: log, Extra: cfg.TLS.Names,
		CertFile: cfg.TLS.CertFile, KeyFile: cfg.TLS.KeyFile}
	if err := cm.Start(ctx); err != nil {
		return err
	}
	// The ransomware guard: its poller of guard.events runs with the agent.
	gd := guard.New(&guard.Service{DB: db, Auth: authSvc, Jobs: jm, Events: events, Logger: log})
	sys := system.New(&system.Service{DB: db, Events: events, Box: box, Version: Version, Logger: log, Cert: cm.Leaf,
		Check: func(ctx context.Context, w io.Writer) { _ = Check(ctx, cfg, w) }})
	deps := api.Deps{
		Auth: authSvc, Jobs: jm, Hub: h, Events: events, Reconciler: rec, Version: Version, Logger: log,
		DB: db, Static: web.Dist(), DiskCache: time.Minute,
		Limiter:     auth.NewRateLimiter(10, 10, nil),
		Cloud:       cloud,
		Backup:      bk,
		Notify:      notify,
		System:      sys,
		Guard:       gd,
		Certs:       cm,
		OnSetupDone: func() { _ = os.Remove(tokenPath) },
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	pumpDone := make(chan struct{})
	close(pumpDone)
	if cfg.Agent != nil {
		ac, err := agentclient.New(agentclient.Config{
			URL: cfg.Agent.URL, CAFile: cfg.Agent.CAFile, CertFile: cfg.Agent.CertFile, KeyFile: cfg.Agent.KeyFile,
		})
		if err != nil {
			return err
		}
		deps.Agent = ac
		cloud.Agent = ac
		bk.Agent = ac
		sys.Agent = ac
		gd.Agent = ac
		jm.SetRemote(files.Remote{Agent: ac}) // Files jobs run on the host
		if v, err := ac.Version(ctx); err != nil {
			log.Warn("agent check failed; the service starts anyway", "err", err)
		} else {
			log.Info("agent reachable", "agent_version", v.AgentVersion, "contract_version", v.ContractVersion)
		}
		// The UID and GID counters never fall below the host record, also after a restored older backup.
		if err := nas.RaiseCounters(ctx, db, func(ctx context.Context, op string, params any) (json.RawMessage, error) {
			return ac.Call(ctx, "system", op, params)
		}); err != nil {
			log.Warn("the UID and GID counters could not be checked against the host", "err", err)
		}
		pumpDone = make(chan struct{})
		pump := &metrics.Pump{Agent: ac, Hub: h, Events: events}
		deps.MetricsHistory = pump.History
		go func() { pump.Run(runCtx); close(pumpDone) }()
		go api.CapacityLoop(runCtx, db, ac, log)
		go (&snapsched.Scheduler{DB: db, Agent: ac, Events: events, Now: time.Now, Log: log}).Loop(runCtx)
		go cloud.Loop(runCtx)
		go bk.Loop(runCtx)
		go sys.Loop(runCtx)
		go gd.Loop(runCtx)
	} else {
		log.Warn("no agent configured")
	}
	if cfg.Proxmox != nil {
		pc, err := pve.New(pve.Config{
			URL: cfg.Proxmox.URL, Node: cfg.Proxmox.Node, TokenID: cfg.Proxmox.TokenID,
			TokenFile: cfg.Proxmox.TokenFile, CAFile: cfg.Proxmox.CAFile, Fingerprint: cfg.Proxmox.Fingerprint,
		})
		if err != nil {
			return err
		}
		deps.PVE, deps.VMID = pc, cfg.Proxmox.VMID
		if v, err := pc.Version(ctx); err != nil {
			log.Warn("Proxmox API check failed; the service starts anyway", "err", err)
		} else {
			log.Info("Proxmox API reachable", "version", v.Version, "node", pc.Node())
		}
	} else {
		log.Warn("no Proxmox API configured")
	}

	if err := jm.Start(runCtx); err != nil {
		return err
	}
	go retentionLoop(runCtx, db, jm, events, authSvc, log)
	go cm.Run(runCtx)
	tlsConf := &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: cm.GetCertificate}
	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           api.New(deps),
		TLSConfig:         tlsConf,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    32 << 10,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelDebug),
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServeTLS("", "") }()
	log.Info("ananas-api listening", "version", Version, "address", cfg.Listen)

	select {
	case err = <-errc:
	case <-ctx.Done():
		shutdownCtx, c := context.WithTimeout(context.Background(), 5*time.Second)
		if serr := srv.Shutdown(shutdownCtx); serr != nil {
			_ = srv.Close() // open WebSockets do not end by themselves
		}
		c()
		err = nil
	}
	cancel()
	jm.Wait()
	<-pumpDone
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	return err
}

func loadOrCreateToken(path string) (string, error) {
	if data, err := os.ReadFile(path); err == nil && len(strings.TrimSpace(string(data))) >= 20 {
		return strings.TrimSpace(string(data)), nil
	}
	raw := make([]byte, 18)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	token := base64.RawURLEncoding.EncodeToString(raw)
	if err := os.WriteFile(path, []byte(token+"\n"), 0o600); err != nil {
		return "", fmt.Errorf("setup token: %w", err)
	}
	return token, os.Chmod(path, 0o600)
}
