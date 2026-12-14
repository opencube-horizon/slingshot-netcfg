package reconcile

import (
	"bytes"
	"errors"
	"fmt"
	"slices"

	"github.com/opencube-horizon/slingshot-netcfg/internal/config"
	"github.com/opencube-horizon/slingshot-netcfg/internal/desired"
	"github.com/opencube-horizon/slingshot-netcfg/internal/discover"
	"github.com/opencube-horizon/slingshot-netcfg/internal/netapply"
	"github.com/opencube-horizon/slingshot-netcfg/internal/status"
)

var (
	errAutoprobe   = errors.New("sriov_drivers_autoprobe is on, so VFs get a driver before their MAC is set")
	errPrefixClash = errors.New("sriov.permaddr_prefix equals the fabric's AMA prefix, and the fabric doesn't learn MACs with it")
)

const (
	hintAutoprobe   = `write 0 to sriov_drivers_autoprobe of the PF before creating VFs, or set sriov.mode = "off"`
	hintAMA         = `derivative AMAs carry VF index + 1 in the third octet of the PF's AMA; with MAC learning, use sriov.mode = "permaddr"`
	hintPermAddr    = `permaddr-mode VF MACs are derived from the PF's permanent MAC; use sriov.mode = "ama" or "off"`
	hintVFIndex     = `VF index + 1 is the endpoint number, at most ef (ama) or fe (permaddr); create fewer VFs`
	hintPrefixClash = `set sriov.permaddr_prefix to another locally administered unicast octet, such as fe`
)

// wantVFs returns the configuration of the interface's VFs, or nil to leave
// them alone. A reason that holds management back is logged once.
func (r *Reconciler) wantVFs(t tracked, v View) []desired.VF {
	vfs, err := r.deriveVFs(t, v)
	switch prev := t.state.vfIssue; {
	case err != nil && errText(err) != errText(prev):
		r.Log.Warn("leaving VFs alone", "ifname", t.Link.Name, "err", err, "hint", vfHint(err))
	case err == nil && prev != nil:
		r.Log.Info("managing VFs", "ifname", t.Link.Name)
	}
	t.state.vfIssue = err
	return vfs
}

// deriveVFs returns no VFs and no error if there is nothing to manage: VF
// management is off, the PF has no VFs, or (ama) no AMA yet.
func (r *Reconciler) deriveVFs(t tracked, v View) ([]desired.VF, error) {
	mode := r.Cfg.SRIOV.Mode
	if mode == config.VFModeOff || len(t.Link.VFs) == 0 || (mode == config.VFModeAMA && v.Target == nil) {
		return nil, nil
	}
	if t.Autoprobe {
		return nil, errAutoprobe
	}
	ids := make([]int, 0, len(t.Link.VFs))
	for _, vf := range t.Link.VFs {
		ids = append(ids, vf.ID)
	}
	switch mode {
	case config.VFModeAMA:
		return desired.AMAVFs(v.Target.MAC, ids)
	case config.VFModePermAddr:
		if prefix := r.Cfg.SRIOV.PermAddrPrefix; v.Target != nil && len(v.Target.MAC) > 0 && v.Target.MAC[0] == prefix {
			return nil, fmt.Errorf("%w: %02x", errPrefixClash, prefix)
		}
		return desired.PermAddrVFs(r.Cfg.SRIOV.PermAddrPrefix, t.Link.PermMAC, ids)
	case config.VFModeOff:
	}
	return nil, nil
}

// planVFs returns the operations that bring the VFs to their configuration.
func planVFs(in Input) []netapply.Op {
	var ops []netapply.Op
	for _, i := range in.Ifaces {
		for _, want := range in.VFs[i.Link.Name] {
			if op, ok := setVF(i, vfByID(i.Link.VFs, want.ID), want); ok {
				ops = append(ops, op)
			}
		}
	}
	return ops
}

func setVF(i discover.Iface, have netapply.VF, want desired.VF) (netapply.SetVF, bool) {
	op := netapply.SetVF{PF: i.Link.Name, Index: i.Link.Index, VF: want.ID, Restrict: have.Trust || !have.SpoofChk}
	if !bytes.Equal(have.MAC, want.MAC) {
		op.MAC = want.MAC
	}
	return op, op.MAC != nil || op.Restrict
}

func vfByID(vfs []netapply.VF, id int) netapply.VF {
	if i := slices.IndexFunc(vfs, func(vf netapply.VF) bool { return vf.ID == id }); i >= 0 {
		return vfs[i]
	}
	return netapply.VF{ID: id}
}

// syncVFReady makes the VF readiness files match the managed VFs whose
// configuration was in place at the start of the pass: it writes missing or
// changed ones and removes all others, including those of earlier runs.
func (r *Reconciler) syncVFReady(sel []tracked, vfs map[string][]desired.VF) {
	if r.DryRun {
		return
	}
	ready := map[string]status.VFReady{}
	for _, t := range sel {
		for _, want := range vfs[t.Link.Name] {
			addr := t.VFAddrs[want.ID]
			if _, pending := setVF(t.Iface, vfByID(t.Link.VFs, want.ID), want); addr != "" && !pending {
				ready[addr] = status.VFReady{PF: t.Link.Name, VF: want.ID, PCI: addr, MAC: want.MAC.String()}
			}
		}
	}
	present, err := r.Status.VFReadyAddrs()
	if err != nil {
		r.Log.Error("list VF readiness files", "err", err)
		return
	}
	for _, addr := range present {
		if _, ok := ready[addr]; ok {
			continue
		}
		if err := r.Status.RemoveVFReady(addr); err != nil {
			r.Log.Error("remove VF readiness file", "pci", addr, "err", err)
			continue
		}
		delete(r.vfReady, addr)
		r.Log.Info("VF readiness file removed", "pci", addr)
	}
	for addr, c := range ready {
		if c == r.vfReady[addr] && slices.Contains(present, addr) {
			continue
		}
		if err := r.Status.WriteVFReady(c); err != nil {
			r.Log.Error("write VF readiness file", "pci", addr, "err", err)
			continue
		}
		r.vfReady[addr] = c
		r.Log.Info("VF readiness file written", "ifname", c.PF, "vf", c.VF, "pci", addr)
	}
}

func vfStatus(t tracked, want []desired.VF) []status.VF {
	targets := make(map[int]string, len(want))
	for _, w := range want {
		targets[w.ID] = w.MAC.String()
	}
	out := make([]status.VF, 0, len(t.Link.VFs))
	for _, vf := range t.Link.VFs {
		out = append(out, status.VF{
			VF: vf.ID, PCI: t.VFAddrs[vf.ID], MAC: vf.MAC.String(), Target: targets[vf.ID], Trust: vf.Trust, SpoofChk: vf.SpoofChk,
		})
	}
	return out
}

func vfHint(err error) string {
	switch {
	case errors.Is(err, errAutoprobe):
		return hintAutoprobe
	case errors.Is(err, desired.ErrNoPermanentMAC):
		return hintPermAddr
	case errors.Is(err, desired.ErrVFIndex):
		return hintVFIndex
	case errors.Is(err, errPrefixClash):
		return hintPrefixClash
	default:
		return hintAMA
	}
}

func withVFHint(err error) string {
	if err == nil {
		return ""
	}
	return err.Error() + " (" + vfHint(err) + ")"
}
