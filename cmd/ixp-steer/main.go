// Command ixp-steer answers HAProxy's agent-check for a set of nodes, draining
// a node that is off its fast endpoint, degraded or past its soft monthly cap
// while another node can take its traffic, and weighting the rest by the
// bandwidth each has left.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/kr4t0n/ixp-steer/internal/config"
	"github.com/kr4t0n/ixp-steer/internal/daemon"
)

// version is set at release time with -ldflags "-X main.version=<tag>".
var version = "dev"

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("ixp-steer", flag.ContinueOnError)
	fs.SetOutput(stderr)
	path := fs.String("config", "/etc/ixp-steer/config.json", "path to the JSON config file")
	check := fs.Bool("check-config", false, "validate the config file and exit (0 valid, 1 invalid)")
	showVersion := fs.Bool("version", false, "print the version and exit")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "unexpected arguments: %v\n", fs.Args())
		return 2
	}
	if *showVersion {
		fmt.Fprintln(stdout, version)
		return 0
	}

	cfg, err := config.Load(*path)
	if err != nil {
		fmt.Fprintf(stderr, "%s: invalid config:\n%v\n", *path, err)
		return 1
	}
	if *check {
		fmt.Fprintf(stdout, "%s: valid, %d nodes\n", *path, len(cfg.Nodes))
		return 0
	}

	log := slog.New(slog.NewTextHandler(stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if err := daemon.Run(ctx, cfg, log, daemon.Options{Version: version}); err != nil {
		log.Error("exiting", "err", err)
		return 1
	}
	return 0
}
