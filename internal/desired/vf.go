package desired

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"slices"
)

// VF is the admin configuration of one SR-IOV virtual function of an HSN
// interface: its MAC, with trust off and spoof checking on.
type VF struct {
	ID  int
	MAC net.HardwareAddr
}

var (
	// ErrNotBaseAMA reports a PF AMA that isn't 6 octets long or whose
	// endpoint index (third octet) isn't 0.
	ErrNotBaseAMA = errors.New("PF MAC is not a base AMA: it needs 6 octets with endpoint index 0 in the third")
	// ErrVFIndex reports a VF index whose endpoint number doesn't fit the scheme.
	ErrVFIndex = errors.New("VF index out of range")
	// ErrNoPermanentMAC reports a PF without a permanent MAC to derive from.
	ErrNoPermanentMAC = errors.New("PF has no permanent MAC")
)

// Endpoint numbers are VF index + 1: 0 stands for the PF. Derivative AMAs
// leave 0xF0 and up to user-space endpoints such as DPDK clients.
const (
	maxAMAEndpoint      = 0xef
	maxPermAddrEndpoint = 0xfe
)

// AMAVFs gives the VFs ids derivative AMAs: the PF's AMA with the endpoint
// number in the third octet, which a fabric with baseMacPrefixMask
// FF:FF:00:00:00:00 leaves out of the AMA match.
func AMAVFs(pf net.HardwareAddr, ids []int) ([]VF, error) {
	if len(pf) != 6 || pf[2] != 0 {
		return nil, fmt.Errorf("%w: %s", ErrNotBaseAMA, pf)
	}
	return vfs(ids, maxAMAEndpoint, func(endpoint byte) net.HardwareAddr {
		mac := slices.Clone(pf)
		mac[2] = endpoint
		return mac
	})
}

// PermAddrVFs gives the VFs ids MACs for fabrics that learn MACs:
// prefix, endpoint number, last four octets of the PF's permanent MAC. They
// are unique as long as those four octets are, as within one vendor's OUI.
func PermAddrVFs(prefix byte, perm net.HardwareAddr, ids []int) ([]VF, error) {
	if len(perm) != 6 || bytes.Equal(perm, make(net.HardwareAddr, 6)) {
		return nil, ErrNoPermanentMAC
	}
	return vfs(ids, maxPermAddrEndpoint, func(endpoint byte) net.HardwareAddr {
		return net.HardwareAddr{prefix, endpoint, perm[2], perm[3], perm[4], perm[5]}
	})
}

func vfs(ids []int, maxEndpoint int, mac func(endpoint byte) net.HardwareAddr) ([]VF, error) {
	out := make([]VF, 0, len(ids))
	for _, id := range ids {
		if id < 0 || id+1 > maxEndpoint {
			return nil, fmt.Errorf("%w: %d", ErrVFIndex, id)
		}
		out = append(out, VF{ID: id, MAC: mac(byte(id + 1))}) //nolint:gosec // G115: id+1 is within 1..maxEndpoint (≤ 0xfe), checked above.
	}
	return out, nil
}
