package desired

import (
	"errors"
	"net"
	"testing"
)

func TestAMAVFs_putsEndpointIntoThirdOctet(t *testing.T) {
	pf := net.HardwareAddr{0x02, 0x00, 0x00, 0x00, 0x00, 0x01}

	vfs, err := AMAVFs(pf, []int{0, 63})
	if err != nil {
		t.Fatalf("AMAVFs: %v", err)
	}

	want := []string{"02:00:01:00:00:01", "02:00:40:00:00:01"}
	for i, vf := range vfs {
		if vf.MAC.String() != want[i] {
			t.Errorf("vf %d MAC = %s, want %s", vf.ID, vf.MAC, want[i])
		}
	}
	if pf.String() != "02:00:00:00:00:01" {
		t.Errorf("PF MAC modified: %s", pf)
	}
}

func TestAMAVFs_rejectsPF_whenEndpointIndexSet(t *testing.T) {
	pf := net.HardwareAddr{0x02, 0x00, 0x05, 0x00, 0x00, 0x01}

	if _, err := AMAVFs(pf, []int{0}); !errors.Is(err, ErrNotBaseAMA) {
		t.Errorf("err = %v, want ErrNotBaseAMA", err)
	}
}

func TestAMAVFs_rejectsPF_whenNotSixOctets(t *testing.T) {
	pf := net.HardwareAddr{0x02, 0x00}

	if _, err := AMAVFs(pf, []int{0}); !errors.Is(err, ErrNotBaseAMA) {
		t.Errorf("err = %v, want ErrNotBaseAMA", err)
	}
}

func TestAMAVFs_keepsUserSpaceRange_free(t *testing.T) {
	pf := net.HardwareAddr{0x02, 0x00, 0x00, 0x00, 0x00, 0x01}

	if _, err := AMAVFs(pf, []int{0xef}); !errors.Is(err, ErrVFIndex) {
		t.Errorf("err = %v, want ErrVFIndex for endpoint 0xf0", err)
	}
}

func TestPermAddrVFs_combinesPrefixEndpointAndPermanentMAC(t *testing.T) {
	perm := net.HardwareAddr{0x00, 0x40, 0xa6, 0x94, 0xc9, 0x05}

	vfs, err := PermAddrVFs(0xfe, perm, []int{0, 1})
	if err != nil {
		t.Fatalf("PermAddrVFs: %v", err)
	}

	want := []string{"fe:01:a6:94:c9:05", "fe:02:a6:94:c9:05"}
	for i, vf := range vfs {
		if vf.MAC.String() != want[i] {
			t.Errorf("vf %d MAC = %s, want %s", vf.ID, vf.MAC, want[i])
		}
	}
}

func TestPermAddrVFs_rejectsMissingPermanentMAC(t *testing.T) {
	if _, err := PermAddrVFs(0xfe, make(net.HardwareAddr, 6), []int{0}); !errors.Is(err, ErrNoPermanentMAC) {
		t.Errorf("err = %v, want ErrNoPermanentMAC", err)
	}
}
