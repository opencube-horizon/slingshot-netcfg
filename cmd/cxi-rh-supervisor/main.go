// Command cxi-rh-supervisor runs one CXI retry handler (cxi_rh) per
// configured device as a single service, for hosts without systemd's
// per-device cxi_rh@ units (e.g. Talos Linux).
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/opencube-horizon/slingshot-netcfg/internal/rhsupervisor"
)

func main() {
	capGOMAXPROCS(maxProcs)
	os.Exit(run(os.Args[1:]))
}

// maxProcs bounds GOMAXPROCS for this mostly idle service, as in
// slingshot-netcfg (docs/Go-Talos-Jitter.md).
const maxProcs = 2

// capGOMAXPROCS lowers GOMAXPROCS to limit unless the operator set the
// GOMAXPROCS environment variable, which always wins.
func capGOMAXPROCS(limit int) {
	if _, set := os.LookupEnv("GOMAXPROCS"); set {
		return
	}
	if runtime.GOMAXPROCS(0) > limit {
		runtime.GOMAXPROCS(limit)
	}
}

func run(args []string) int {
	var cfgPath, binary, level string
	fs := flag.NewFlagSet("cxi-rh-supervisor", flag.ContinueOnError)
	fs.StringVar(&cfgPath, "config", rhsupervisor.DefaultPath, "configuration file")
	fs.StringVar(&binary, "cxi-rh", "/usr/bin/cxi_rh", "cxi_rh executable")
	fs.StringVar(&level, "log-level", "info", "debug, info, warn or error")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	var lvl slog.Level
	if err := lvl.UnmarshalText([]byte(strings.ToUpper(level))); err != nil {
		fmt.Fprintf(os.Stderr, "invalid --log-level %q\n", level)
		return 2
	}
	log := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: lvl}))

	cfg, err := rhsupervisor.Load(cfgPath)
	if err != nil {
		log.Error("exiting", "err", err)
		return 1
	}
	log.Info("supervising retry handlers", "config", cfgPath, "devices", cfg.Devices, "restart", cfg.Restart)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)

	s := &rhsupervisor.Supervisor{
		Config:       cfg,
		Log:          log,
		Binary:       binary,
		DevDir:       "/dev",
		PollInterval: time.Second,
		MinBackoff:   time.Second,
		MaxBackoff:   30 * time.Second,
		StableRun:    time.Minute,
	}
	s.Run(ctx, hup)
	log.Info("all retry handlers stopped")
	return 0
}
