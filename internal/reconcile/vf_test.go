package reconcile

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/opencube-horizon/slingshot-netcfg/internal/config"
	"github.com/opencube-horizon/slingshot-netcfg/internal/craytlv"
	"github.com/opencube-horizon/slingshot-netcfg/internal/desired"
	"github.com/opencube-horizon/slingshot-netcfg/internal/discover"
	"github.com/opencube-horizon/slingshot-netcfg/internal/lldpd"
	"github.com/opencube-horizon/slingshot-netcfg/internal/netapply"
	"github.com/opencube-horizon/slingshot-netcfg/internal/status"
)

// vf0MAC is VF 0's derivative AMA of ama0.
var vf0MAC = net.HardwareAddr{0x02, 0x00, 0x01, 0x00, 0x00, 0x37}

const vf0Ready = "0003:01:00.1.ready"

func freshVF(id int) netapply.VF {
	return netapply.VF{ID: id, MAC: make(net.HardwareAddr, 6), SpoofChk: true}
}

func TestPlan_configuresVF_afterAllInterfaceOps(t *testing.T) {
	i := hsn0
	i.Link.VFs = []netapply.VF{freshVF(0)}
	in := Input{
		Cfg: cfg, State: emptyState(), Ifaces: []discover.Iface{i},
		Views: map[string]View{"hsn0": {Known: true, Neighbors: []lldpd.Neighbor{{}}, Target: target(addr0, craytlv.Forever)}},
		VFs:   map[string][]desired.VF{"hsn0": {{ID: 0, MAC: vf0MAC}}},
	}

	ops := Plan(in)

	if got, want := kinds(ops), []string{"sysctl", "link", "up", "+local", "-local", "+rule", "addr", "route", "flush", "vf"}; !slices.Equal(got, want) {
		t.Fatalf("op order = %v, want %v", got, want)
	}
	for _, o := range ops {
		if op, ok := o.(netapply.SetVF); ok && (op.VF != 0 || op.MAC.String() != vf0MAC.String() || op.Restrict) {
			t.Errorf("VF op = %+v, want MAC %s without restrict", op, vf0MAC)
		}
	}
}

func TestPlan_restrictsVF_whenTrustedOrUnchecked(t *testing.T) {
	cases := map[string]struct {
		trust, spoofChk, want bool
	}{
		"trusted":         {true, true, true},
		"spoofchk off":    {false, false, true},
		"already locked":  {false, true, false},
		"both wrong ways": {true, false, true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			i, s := converged(addr0)
			i.Link.VFs = []netapply.VF{{ID: 0, MAC: vf0MAC, Trust: tc.trust, SpoofChk: tc.spoofChk}}
			in := Input{
				Cfg: cfg, State: s, Ifaces: []discover.Iface{i},
				Views: map[string]View{"hsn0": {Known: true, Target: target(addr0, craytlv.Forever)}},
				VFs:   map[string][]desired.VF{"hsn0": {{ID: 0, MAC: vf0MAC}}},
			}

			ops := Plan(in)

			restricted := len(ops) == 1 && ops[0].(netapply.SetVF).Restrict && ops[0].(netapply.SetVF).MAC == nil
			if restricted != tc.want || (!tc.want && len(ops) != 0) {
				t.Errorf("ops = %v, want restrict=%v only", ops, tc.want)
			}
		})
	}
}

// withVF gives the PF of the fake sysfs tree VF 0 at 0003:01:00.1 and the
// given sriov_drivers_autoprobe; the fake kernel reports it unconfigured.
func withVF(t *testing.T, k *fakeKernel, autoprobe string) func(*Reconciler) {
	t.Helper()
	k.links[0].VFs, k.links[0].PermMAC = []netapply.VF{freshVF(0)}, hsn0.Link.MAC
	return func(r *Reconciler) {
		pci := filepath.Join(r.Selector.SysRoot, "devices", "pci0003:00", "0003:01:00.0")
		if err := os.WriteFile(filepath.Join(pci, "sriov_drivers_autoprobe"), []byte(autoprobe+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("../0003:01:00.1", filepath.Join(pci, "virtfn0")); err != nil {
			t.Fatal(err)
		}
	}
}

func amaVFs(r *Reconciler) { r.Cfg.SRIOV.Mode = config.VFModeAMA }

// settle lets the reconciler run a pass for a trigger, as after the netlink
// event of an applied change.
func (h *harness) settle() {
	h.trig <- struct{}{}
	time.Sleep(time.Second)
	synctest.Wait()
}

func lastInterface(t *testing.T, dir string) status.Interface {
	t.Helper()
	var doc status.Document
	b, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	return doc.Interfaces[0]
}

func isSetVF(op netapply.Op) bool { _, ok := op.(netapply.SetVF); return ok }

func TestRun_configuresVFAndWritesReadiness_whenManaged(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		k := newFakeKernel()
		h := start(t, k, false, withVF(t, k, "0"), amaVFs)
		defer h.stop()

		h.results <- g100n032Snapshot()
		synctest.Wait()
		h.settle()

		ready, err := os.ReadFile(filepath.Join(h.runDir, vf0Ready))
		if err != nil || !strings.Contains(string(ready), "mac="+vf0MAC.String()+"\n") {
			t.Errorf("%s = %q, %v", vf0Ready, ready, err)
		}
		if vfs := lastInterface(t, h.runDir).VFs; len(vfs) != 1 || vfs[0].MAC != vf0MAC.String() || vfs[0].Target != vf0MAC.String() {
			t.Errorf("state.json vfs = %+v", vfs)
		}
	})
}

func TestRun_removesVFReadiness_whenVFsGone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		k := newFakeKernel()
		h := start(t, k, false, withVF(t, k, "0"), amaVFs)
		defer h.stop()
		h.results <- g100n032Snapshot()
		synctest.Wait()
		h.settle()

		k.mu.Lock()
		k.links[0].VFs = nil
		k.mu.Unlock()
		h.settle()

		if _, err := os.Stat(filepath.Join(h.runDir, vf0Ready)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s still present (err %v)", vf0Ready, err)
		}
	})
}

func TestRun_leavesVFsAlone_andWarnsOnce_whenAutoprobeOn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		k := newFakeKernel()
		rec := &recorder{}
		h := start(t, k, false, withVF(t, k, "1"), amaVFs, func(r *Reconciler) { r.Log = slog.New(rec) })
		defer h.stop()

		h.results <- g100n032Snapshot()
		synctest.Wait()
		for range 5 {
			h.settle()
		}

		if n := k.count(isSetVF); n != 0 {
			t.Errorf("VF operations applied: %d, want none", n)
		}
		if n := rec.warnings(errAutoprobe); n != 1 {
			t.Errorf("autoprobe warnings = %d, want 1", n)
		}
		if issue := lastInterface(t, h.runDir).VFIssue; issue == "" {
			t.Error("state.json has no vfIssue")
		}
	})
}

func TestRun_leavesVFsAlone_byDefault(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		k := newFakeKernel()
		h := start(t, k, false, withVF(t, k, "0"))
		defer h.stop()

		h.results <- g100n032Snapshot()
		synctest.Wait()
		h.settle()

		if n := k.count(isSetVF); n != 0 {
			t.Errorf("VF operations applied: %d, want none", n)
		}
		if vfs := lastInterface(t, h.runDir).VFs; vfs != nil {
			t.Errorf("state.json reports VFs with sriov.mode off: %+v", vfs)
		}
	})
}

func TestRun_configuresVFsWithoutLLDP_onlyInPermAddrMode(t *testing.T) {
	cases := map[string]struct {
		mode config.VFMode
		want string // VF 0's MAC after a pass without LLDP neighbor; "" for none applied
	}{
		"ama needs the PF's AMA": {config.VFModeAMA, ""},
		"permaddr":               {config.VFModePermAddr, "fe:01:a6:95:13:a8"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				k := newFakeKernel()
				h := start(t, k, false, withVF(t, k, "0"), func(r *Reconciler) { r.Cfg.SRIOV.Mode = tc.mode })
				defer h.stop()

				h.settle()

				var got string
				k.mu.Lock()
				for _, op := range k.applied {
					if o, ok := op.(netapply.SetVF); ok {
						got = o.MAC.String()
					}
				}
				k.mu.Unlock()
				if got != tc.want {
					t.Errorf("VF 0 MAC applied = %q, want %q", got, tc.want)
				}
			})
		})
	}
}

func TestRun_leavesVFsAlone_whenPermAddrPrefixIsFabricPrefix(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		k := newFakeKernel()
		rec := &recorder{}
		h := start(t, k, false, withVF(t, k, "0"), func(r *Reconciler) {
			r.Cfg.SRIOV.Mode, r.Cfg.SRIOV.PermAddrPrefix = config.VFModePermAddr, ama0[0]
			r.Log = slog.New(rec)
		})
		defer h.stop()

		h.results <- g100n032Snapshot()
		synctest.Wait()
		h.settle()

		if n := k.count(isSetVF); n != 0 {
			t.Errorf("VF operations applied: %d, want none", n)
		}
		if n := rec.warnings(errPrefixClash); n != 1 {
			t.Errorf("prefix clash warnings = %d, want 1", n)
		}
	})
}

func TestVFHint_namesTheCause(t *testing.T) {
	cases := map[string]struct {
		err  error
		want string
	}{
		"autoprobe":      {errAutoprobe, hintAutoprobe},
		"no permanent":   {desired.ErrNoPermanentMAC, hintPermAddr},
		"VF index":       {desired.ErrVFIndex, hintVFIndex},
		"prefix clash":   {errPrefixClash, hintPrefixClash},
		"not a base AMA": {desired.ErrNotBaseAMA, hintAMA},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := vfHint(fmt.Errorf("wrapped: %w", tc.err)); got != tc.want {
				t.Errorf("vfHint = %q, want %q", got, tc.want)
			}
		})
	}
}

// recorder is a slog handler keeping the records.
type recorder struct {
	mu      sync.Mutex
	records []slog.Record
}

func (*recorder) Enabled(context.Context, slog.Level) bool { return true }

func (r *recorder) Handle(_ context.Context, rec slog.Record) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.records = append(r.records, rec.Clone())
	return nil
}

func (r *recorder) WithAttrs([]slog.Attr) slog.Handler { return r }
func (r *recorder) WithGroup(string) slog.Handler      { return r }

// warnings counts the warnings whose err attribute is target.
func (r *recorder) warnings(target error) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, rec := range r.records {
		rec.Attrs(func(a slog.Attr) bool {
			if err, ok := a.Value.Any().(error); ok && a.Key == "err" && rec.Level == slog.LevelWarn && errors.Is(err, target) {
				n++
			}
			return true
		})
	}
	return n
}
