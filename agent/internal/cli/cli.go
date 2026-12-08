// SPDX-License-Identifier: AGPL-3.0-only

// Package cli is the body of ananas-agent, the anaNAS host agent: it runs a fixed set of validated operations
// for the anaNAS backend over mutual TLS. Every edition calls Main through agent/ext.
package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/81ondoz/ananas/agent/internal/app"
	"github.com/81ondoz/ananas/agent/internal/audit"
	"github.com/81ondoz/ananas/agent/internal/config"
	"github.com/81ondoz/ananas/agent/internal/jobs"
	"github.com/81ondoz/ananas/agent/internal/server"
	"github.com/81ondoz/ananas/agent/internal/sysexec"
	"github.com/81ondoz/ananas/agent/ops/cloud"
	"github.com/81ondoz/ananas/agent/ops/fs"
	"github.com/81ondoz/ananas/agent/ops/ios"
	nasnet "github.com/81ondoz/ananas/agent/ops/net"
	"github.com/81ondoz/ananas/agent/ops/zfs"
	"github.com/81ondoz/ananas/agent/proto"
)

const usage = `Usage: ananas-agent <command> [--config FILE]

Commands:
  serve      run the agent (default configuration: ` + config.DefaultPath + `)
  selftest   check configuration, certificates, host tools and every operation; exit 1 on failure
  version    print the agent and contract versions
  mountcheck DATASET   exit 0 only if the ZFS dataset is mounted (run by Samba before a connection)
  fs-child   internal: one file operation, started by the agent with the credentials of a NAS account
  fs-job     internal: one job, started by systemd-run with the credentials of a NAS account
  net-boot   apply the NAS networks at boot (ananas-net.service); an unconfirmed change is dropped
  net-revert put the previous NAS networks back (the confirm-or-revert timer)
  mdns       answer for the NAS name by mDNS and LLMNR on the NAS links (ananas-mdns.service)
  storage-check  say where NAS storage can come from on this host (install.sh); exit 3 when nowhere
`

// Main runs the command named by os.Args.
func Main() {
	if filepath.Base(os.Args[0]) == filepath.Base(nasnet.DHCPHook) {
		// dhclient runs the agent as its script (agent/ops/net): no arguments, the lease in the environment.
		d := nasnet.Deps{Sys: sysexec.RealSystem()}
		if cfg, err := config.Load(config.DefaultPath); err == nil {
			d.AgentDevice = cfg.BindDevice
		}
		if err := nasnet.HookMain(context.Background(), d, os.Getenv); err != nil {
			log.Fatalf("ananas-dhcp-hook: %v", err)
		}
		return
	}
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	cmd, args := os.Args[1], os.Args[2:]
	switch cmd {
	case "mountcheck":
		info, err := os.ReadFile("/proc/self/mountinfo")
		if len(args) != 1 || err != nil || !app.Mounted(info, args[0]) {
			fmt.Fprintln(os.Stderr, "ananas-agent: dataset not mounted, connection refused")
			os.Exit(1)
		}
	case "fs-child":
		os.Exit(fs.ChildMain(os.Getenv(fs.EnvRequest), os.Stdin, os.Stdout))
	case "fs-job":
		run := fs.RunJob
		if spec, err := jobs.DecodeSpec(os.Getenv(jobs.EnvSpec)); err == nil && strings.HasPrefix(spec.Kind, "cloud.") {
			run = func(ctx context.Context, env string, w io.Writer) error {
				return cloud.RunJob(ctx, env, w, cloud.Exec("/opt/ananas/bin/rclone"))
			}
		}
		if spec, err := jobs.DecodeSpec(os.Getenv(jobs.EnvSpec)); err == nil && strings.HasPrefix(spec.Kind, ios.KindPrefix) {
			run = func(ctx context.Context, env string, w io.Writer) error {
				return ios.RunJob(ctx, env, w, ios.Exec(ios.DefaultBin))
			}
			if spec.Kind == ios.KindRestore {
				// systemd gave the job its input (the backup password of an encrypted backup) on standard input.
				run = func(ctx context.Context, env string, w io.Writer) error {
					return ios.RunRestoreJob(ctx, env, os.Stdin, w, ios.ExecInput(ios.DefaultBin))
				}
			}
		}
		if err := run(context.Background(), os.Getenv(jobs.EnvSpec), os.Stdout); err != nil {
			os.Exit(1)
		}
	case "net-boot", "net-revert":
		d := nasnet.Deps{Sys: sysexec.RealSystem()}
		if cfg, err := config.Load(config.DefaultPath); err == nil {
			d.AgentDevice = cfg.BindDevice
		}
		run := nasnet.Boot
		if cmd == "net-revert" {
			run = nasnet.Revert
		}
		if err := run(context.Background(), d); err != nil {
			log.Fatalf("ananas-agent %s: %v", cmd, err)
		}
	case "mdns":
		// ananas-mdns.service: the NAS name on the local network. systemd hands the configuration over
		// as a credential, since the service runs as an unprivileged dynamic user.
		path := nasnet.MDNSConf
		if dir := os.Getenv("CREDENTIALS_DIRECTORY"); dir != "" {
			path = filepath.Join(dir, "mdns.json")
		}
		data, err := os.ReadFile(path)
		if err != nil {
			log.Fatalf("ananas-agent mdns: %v", err)
		}
		conf, err := nasnet.ParseMDNSConfig(data)
		if err != nil {
			log.Fatalf("ananas-agent mdns: %v", err)
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if err := nasnet.RunMDNS(ctx, conf, log.Printf); err != nil {
			log.Fatalf("ananas-agent mdns: %v", err)
		}
	case "storage-check":
		// Run by install.sh from the bundle before anything is installed: the same disk guards as the
		// setup assistant. Prints key=value lines; exit 3 when there is no NAS root, no free and no wipeable disk.
		os.Exit(zfs.StorageCheck(context.Background(), sysexec.RealSystem(), os.Stdout))
	case "version":
		fmt.Printf("ananas-agent %s (contract %s)\n", app.Version, proto.ContractVersion)
	case "serve", "selftest":
		fs := flag.NewFlagSet(cmd, flag.ExitOnError)
		path := fs.String("config", config.DefaultPath, "configuration file")
		_ = fs.Parse(args)
		if fs.NArg() > 0 {
			fmt.Fprint(os.Stderr, usage)
			os.Exit(2)
		}
		cfg, err := config.Load(*path)
		if err != nil {
			log.Fatalf("configuration: %v", err)
		}
		if cmd == "selftest" {
			if !app.SelfTest(context.Background(), cfg, sysexec.RealSystem(), sysexec.NewReal(), os.Stdout) {
				os.Exit(1)
			}
			return
		}
		if err := serve(cfg); err != nil {
			log.Fatalf("serve: %v", err)
		}
	case "-h", "--help", "help":
		fmt.Print(usage)
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
}

func serve(cfg *config.Config) error {
	auditLog, err := audit.Open(cfg.AuditLog)
	if err != nil {
		return fmt.Errorf("audit log: %w", err)
	}
	defer auditLog.Close()
	if err := auditLog.AppendOnly(); err != nil {
		// Not fatal: a file system without the attribute (or a test run without root) still gets a trail.
		log.Printf("audit log: append-only attribute not set: %v", err)
	}

	reg, err := app.NewRegistry(cfg, sysexec.RealSystem(), auditLog)
	if err != nil {
		return err
	}
	// What a module left cut half-way (a domain join when the agent was killed) is put right before it answers.
	app.StartModules(context.Background())
	tlsConfig, err := server.TLSConfig(cfg.TLS)
	if err != nil {
		return err
	}
	srv, err := server.New(reg, cfg.TLS.AllowedClients, app.Version)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	log.SetFlags(0) // systemd adds the timestamps
	// The ransomware guard watches the Samba audit on the host, with or without the LXC (invariant 10).
	go app.RunGuard(ctx)
	// An upgraded agent may render the service files of the NAS networks differently: bring them in
	// line with the host's model now rather than at the next change. Nothing happens on a host with no model.
	if _, err := os.Stat(nasnet.StateFile); err == nil {
		if err := nasnet.Publish(ctx, sysexec.RealSystem()); err != nil {
			log.Printf("NAS network service files: %v", err)
		}
	}
	log.Printf("ananas-agent %s (contract %s) listening on %s (device %q), NAS pools %v, %d operations",
		app.Version, proto.ContractVersion, cfg.Listen, cfg.BindDevice, cfg.NASPools, len(reg.List()))
	err = server.Run(ctx, server.NewHTTPServer(cfg.Listen, srv.Handler(), tlsConfig), cfg.BindDevice)
	if err != nil && err != http.ErrServerClosed {
		return err
	}
	log.Print("ananas-agent stopped")
	return nil
}
