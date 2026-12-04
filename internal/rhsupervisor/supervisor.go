package rhsupervisor

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Supervisor runs one retry handler per configured device.
type Supervisor struct {
	Config Config
	Log    *slog.Logger
	// Binary is the cxi_rh executable.
	Binary string
	// DevDir holds the CXI device nodes (/dev).
	DevDir string
	// PollInterval is how often a missing device node is looked for.
	PollInterval time.Duration
	// MinBackoff and MaxBackoff bound the delay before a restart; the delay
	// doubles per restart and drops back to MinBackoff after a run of at
	// least StableRun. MinBackoff must be positive: restarting only after a
	// delay lets a concurrent shutdown win against a handler that just exited
	// on the SIGTERM sent to the whole container.
	MinBackoff, MaxBackoff, StableRun time.Duration
}

// Run supervises all devices until ctx is done, then stops the retry
// handlers with SIGTERM and waits for them to exit. Every value received on
// hup is forwarded to the running handlers as SIGHUP (cxi_rh dumps its state).
func (s *Supervisor) Run(ctx context.Context, hup <-chan os.Signal) {
	var wg sync.WaitGroup
	hups := make([]chan struct{}, len(s.Config.Devices))
	for i, dev := range s.Config.Devices {
		hups[i] = make(chan struct{}, 1)
		wg.Go(func() { s.supervise(ctx, dev, hups[i]) })
	}
	for {
		select {
		case <-ctx.Done():
			wg.Wait()
			return
		case <-hup:
			for _, ch := range hups {
				select {
				case ch <- struct{}{}:
				default: // a dump is already pending for this device
				}
			}
		}
	}
}

func (s *Supervisor) supervise(ctx context.Context, dev string, hup <-chan struct{}) {
	log := s.Log.With("device", dev)
	backoff := s.MinBackoff
	for {
		if !s.waitForDevice(ctx, dev, log) {
			return
		}
		started := time.Now()
		err := s.runHandler(ctx, dev, hup, log)
		if ctx.Err() != nil {
			log.Info("retry handler stopped", "err", err)
			return
		}
		ran := time.Since(started)
		log.Warn("retry handler exited", "err", err, "ran", ran.Round(time.Millisecond))
		if s.Config.Restart == RestartNever {
			log.Warn("not restarting", "restart", RestartNever)
			return
		}
		if ran >= s.StableRun {
			backoff = s.MinBackoff
		}
		log.Info("restarting retry handler", "in", backoff)
		if !sleep(ctx, backoff) {
			return
		}
		backoff = min(2*backoff, s.MaxBackoff)
	}
}

// waitForDevice returns once the device node exists, or false when ctx is done first.
func (s *Supervisor) waitForDevice(ctx context.Context, dev string, log *slog.Logger) bool {
	path := filepath.Join(s.DevDir, dev)
	logged := false
	for {
		if _, err := os.Stat(path); err == nil {
			return true
		}
		if !logged {
			log.Info("waiting for device node", "path", path)
			logged = true
		}
		if !sleep(ctx, s.PollInterval) {
			return false
		}
	}
}

// runHandler runs cxi_rh until it exits. Cancelling ctx sends SIGTERM and
// waits for the exit: cxi_rh restores the NIC's retry defaults on SIGTERM,
// which a SIGKILL would skip.
func (s *Supervisor) runHandler(ctx context.Context, dev string, hup <-chan struct{}, log *slog.Logger) error {
	out, w, err := os.Pipe()
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, s.Binary, "--device="+dev)
	cmd.Stdout, cmd.Stderr = w, w
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	err = cmd.Start()
	_ = w.Close() // the child holds its own copy
	if err != nil {
		_ = out.Close()
		return fmt.Errorf("starting %s: %w", s.Binary, err)
	}
	log.Info("retry handler started", "pid", cmd.Process.Pid)

	logged := make(chan struct{})
	go func() {
		defer close(logged)
		relay(ctx, out, log)
	}()
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	for {
		select {
		case err = <-exited:
			<-logged
			_ = out.Close()
			return err
		case <-hup:
			if err := cmd.Process.Signal(syscall.SIGHUP); err != nil && !errors.Is(err, os.ErrProcessDone) {
				log.Warn("forwarding SIGHUP", "err", err)
			}
		}
	}
}

// relay logs every line of r, using the syslog priority prefix ("<4>")
// that cxi_rh writes when it logs to stdout.
func relay(ctx context.Context, r io.Reader, log *slog.Logger) {
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		level, msg := parseLine(sc.Text())
		log.Log(ctx, level, msg)
	}
}

func parseLine(line string) (slog.Level, string) {
	rest, ok := strings.CutPrefix(line, "<")
	if !ok {
		return slog.LevelInfo, line
	}
	num, msg, ok := strings.Cut(rest, ">")
	prio, err := strconv.Atoi(num)
	if !ok || err != nil || prio < 0 || prio > 7 {
		return slog.LevelInfo, line
	}
	msg = strings.TrimPrefix(msg, "cxi_rh: ")
	switch {
	case prio <= 3: // emerg, alert, crit, err
		return slog.LevelError, msg
	case prio == 4: // warning
		return slog.LevelWarn, msg
	case prio <= 6: // notice, info
		return slog.LevelInfo, msg
	default: // debug
		return slog.LevelDebug, msg
	}
}

// sleep waits for d and reports false when ctx is done first.
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
