// SPDX-License-Identifier: AGPL-3.0-only

// Package cli is the body of ananas-api, the anaNAS backend, for every edition (server/ext). It runs in
// the interface LXC and talks to the host only through the Proxmox API and ananas-agent.
//
//	ananas-api [-config /etc/ananas/api.yaml]
//	ananas-api check [-config ...]   read-only test of the agent and Proxmox channels
//	ananas-api reapply [-config ...] send shares and exports to the host again
//	ananas-api recover [-config ...] let a locked-out administrator run the first setup again
//	ananas-api add-admin [-config ...] <name>  add an administrator with a generated password
//	ananas-api version
//	ananas-api notices                third-party notices and licence texts
package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"slices"
	"syscall"

	"github.com/81ondoz/ananas"
	"github.com/81ondoz/ananas/server/internal/app"
)

// Main runs the command named by os.Args.
func Main() {
	if len(os.Args) > 1 && os.Args[1] == "version" {
		fmt.Println(app.Version)
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "notices" {
		fmt.Print(ananas.Notices)
		return
	}
	fs := flag.NewFlagSet("ananas-api", flag.ExitOnError)
	configPath := fs.String("config", "/etc/ananas/api.yaml", "configuration file")
	force := fs.Bool("force", false, "restore: replace a database that has users")
	args := os.Args[1:]
	// Commands for root in the container.
	command := ""
	if len(args) > 0 && slices.Contains([]string{"check", "reapply", "recover", "add-admin", "restore"}, args[0]) {
		command, args = args[0], args[1:]
	}
	_ = fs.Parse(args)
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))

	cfg, err := app.LoadConfig(*configPath)
	if err != nil {
		log.Error("configuration", "err", err)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if command != "" {
		run := map[string]func(context.Context, *app.Config, io.Writer) error{
			"check": app.Check, "reapply": app.Reapply, "recover": app.Recover,
			"restore": func(ctx context.Context, cfg *app.Config, w io.Writer) error {
				return app.Restore(ctx, cfg, fs.Arg(0), *force, os.Stdin, w)
			},
			"add-admin": func(ctx context.Context, cfg *app.Config, w io.Writer) error {
				if fs.NArg() != 1 {
					return fmt.Errorf("usage: ananas-api add-admin [-config file] <name>")
				}
				return app.AddAdmin(ctx, cfg, fs.Arg(0), w, os.Stderr)
			},
		}[command]
		if err := run(ctx, cfg, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if err := app.Run(ctx, cfg, log); err != nil {
		log.Error("ananas-api stopped", "err", err)
		os.Exit(1)
	}
}
