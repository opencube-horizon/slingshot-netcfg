package rhsupervisor

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// The test binary doubles as a fake cxi_rh (helper-process pattern): with
// FAKE_CXI_RH set it records start, SIGHUP and SIGTERM in FAKE_CXI_RH_RECORD.
func TestMain(m *testing.M) {
	if mode := os.Getenv("FAKE_CXI_RH"); mode != "" {
		os.Exit(fakeCXIRH(mode))
	}
	os.Exit(m.Run())
}

func fakeCXIRH(mode string) int {
	record := func(event string) {
		f, err := os.OpenFile(os.Getenv("FAKE_CXI_RH_RECORD"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			panic(err)
		}
		fmt.Fprintln(f, event)
		f.Close()
	}
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGHUP)
	record("start " + strings.Join(os.Args[1:], " "))
	if mode == "crash" {
		fmt.Println("<3>cxi_rh: failing")
		return 1
	}
	fmt.Println("<4>cxi_rh: device up")
	for sig := range sigs {
		if sig == syscall.SIGHUP {
			fmt.Println("<4>cxi_rh: got SIGHUP")
			record("hup")
			continue
		}
		fmt.Println("<1>cxi_rh: got SIGTERM")
		record("term")
		return 0
	}
	return 0
}

type harness struct {
	t      *testing.T
	sup    *Supervisor
	devDir string
	record string
	logs   *syncBuffer
	hup    chan os.Signal
	cancel context.CancelFunc
	done   chan struct{}
}

func start(t *testing.T, mode string, restart Restart, minBackoff time.Duration) *harness {
	t.Helper()
	dir := t.TempDir()
	h := &harness{
		t:      t,
		devDir: filepath.Join(dir, "dev"),
		record: filepath.Join(dir, "record"),
		logs:   &syncBuffer{},
		hup:    make(chan os.Signal, 1),
		done:   make(chan struct{}),
	}
	if err := os.Mkdir(h.devDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_CXI_RH", mode)
	t.Setenv("FAKE_CXI_RH_RECORD", h.record)
	h.sup = &Supervisor{
		Config:       Config{Restart: restart, Devices: []string{"cxi0"}},
		Log:          slog.New(slog.NewTextHandler(h.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Binary:       os.Args[0],
		DevDir:       h.devDir,
		PollInterval: 10 * time.Millisecond,
		MinBackoff:   minBackoff,
		MaxBackoff:   2 * minBackoff,
		StableRun:    time.Hour,
	}
	ctx, cancel := context.WithCancel(t.Context())
	h.cancel = cancel
	go func() {
		defer close(h.done)
		h.sup.Run(ctx, h.hup)
	}()
	t.Cleanup(h.stop)
	return h
}

func (h *harness) addDevice() {
	h.t.Helper()
	if err := os.WriteFile(filepath.Join(h.devDir, "cxi0"), nil, 0o600); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) stop() {
	h.cancel()
	select {
	case <-h.done:
	case <-time.After(10 * time.Second):
		h.t.Fatal("Run did not return after cancel")
	}
}

func (h *harness) events() []string {
	data, err := os.ReadFile(h.record)
	if err != nil {
		return nil
	}
	return strings.Fields(strings.ReplaceAll(strings.TrimSpace(string(data)), "start --device=cxi0", "start"))
}

func (h *harness) count(event string) int {
	n := 0
	for _, e := range h.events() {
		if e == event {
			n++
		}
	}
	return n
}

func (h *harness) waitFor(what string, cond func() bool) {
	h.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			h.t.Fatalf("timed out waiting for %s; events %v; logs:\n%s", what, h.events(), h.logs)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestWaitsForDeviceThenStopsHandlerOnCancel(t *testing.T) {
	h := start(t, "serve", RestartAlways, time.Second)
	h.waitFor("waiting log", func() bool { return h.logs.Contains("waiting for device node") })
	if n := h.count("start"); n != 0 {
		t.Fatalf("started %d handlers before the device exists", n)
	}

	h.addDevice()
	h.waitFor("relayed output", func() bool {
		return h.logs.Contains(`level=WARN msg="device up" device=cxi0`)
	})

	h.hup <- syscall.SIGHUP
	h.waitFor("forwarded SIGHUP", func() bool { return h.count("hup") == 1 })

	h.stop()
	if got, want := strings.Join(h.events(), ","), "start,hup,term"; got != want {
		t.Errorf("events = %s, want %s", got, want)
	}
	if !h.logs.Contains(`level=ERROR msg="got SIGTERM" device=cxi0`) {
		t.Errorf("SIGTERM handling not logged:\n%s", h.logs)
	}
}

func TestRestartAlwaysRestartsAfterBackoff(t *testing.T) {
	h := start(t, "crash", RestartAlways, 10*time.Millisecond)
	h.addDevice()
	h.waitFor("three starts", func() bool { return h.count("start") >= 3 })
}

func TestRestartNeverLeavesHandlerDown(t *testing.T) {
	h := start(t, "crash", RestartNever, 10*time.Millisecond)
	h.addDevice()
	h.waitFor("not restarting log", func() bool { return h.logs.Contains("not restarting") })
	time.Sleep(50 * time.Millisecond)
	if n := h.count("start"); n != 1 {
		t.Errorf("started %d times, want 1", n)
	}
}

func TestCancelDuringBackoffDoesNotRestart(t *testing.T) {
	h := start(t, "crash", RestartAlways, time.Hour)
	h.addDevice()
	h.waitFor("backoff", func() bool { return h.logs.Contains("restarting retry handler") })
	h.stop()
	if n := h.count("start"); n != 1 {
		t.Errorf("started %d times, want 1", n)
	}
}

func TestWaitsAgainWhenDeviceDisappears(t *testing.T) {
	h := start(t, "crash", RestartAlways, 10*time.Millisecond)
	h.addDevice()
	h.waitFor("first start", func() bool { return h.count("start") >= 1 })
	waits := strings.Count(h.logs.String(), "waiting for device node")
	if err := os.Remove(filepath.Join(h.devDir, "cxi0")); err != nil {
		t.Fatal(err)
	}
	h.waitFor("waiting again", func() bool {
		return strings.Count(h.logs.String(), "waiting for device node") > waits
	})
	starts := h.count("start")
	time.Sleep(100 * time.Millisecond)
	if n := h.count("start"); n != starts {
		t.Errorf("restarted while the device is gone: %d -> %d starts", starts, n)
	}
	h.addDevice()
	h.waitFor("restart after the device returns", func() bool { return h.count("start") > starts })
}

func TestParseLine(t *testing.T) {
	cases := []struct {
		line  string
		level slog.Level
		msg   string
	}{
		{"<1>cxi_rh: got SIGTERM", slog.LevelError, "got SIGTERM"},
		{"<3>cxi_rh: failed", slog.LevelError, "failed"},
		{"<4>cxi_rh: tct_wait_time  (5.000000s)", slog.LevelWarn, "tct_wait_time  (5.000000s)"},
		{"<5>cxi_rh: notice", slog.LevelInfo, "notice"},
		{"<7>debug", slog.LevelDebug, "debug"},
		{"plain line", slog.LevelInfo, "plain line"},
		{"<9>out of range", slog.LevelInfo, "<9>out of range"},
		{"<x>not a priority", slog.LevelInfo, "<x>not a priority"},
		{"<4 unterminated", slog.LevelInfo, "<4 unterminated"},
	}
	for _, tc := range cases {
		level, msg := parseLine(tc.line)
		if level != tc.level || msg != tc.msg {
			t.Errorf("parseLine(%q) = %v, %q; want %v, %q", tc.line, level, msg, tc.level, tc.msg)
		}
	}
}

// syncBuffer is a bytes.Buffer safe for the concurrent writes of the logger.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *syncBuffer) Contains(s string) bool { return strings.Contains(b.String(), s) }
