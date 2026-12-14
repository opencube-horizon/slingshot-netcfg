# slingshot-netcfg

Provisions HPE Slingshot (Cassini) HSN interfaces `hsnN` from the Cray LLDP TLV
the Rosetta switch advertises, read through lldpd: fabric MAC, IPv4 address and
lifetime, MTU, per-interface sysctls and source-based policy routing. It runs as
a level-triggered reconciler and replaces HPE's `slingshot-network-config`.

Platforms: Talos Linux (system extension), RHEL 10 and openSUSE Leap 16 (RPM);
amd64 and arm64. Linux only.

## Build

```sh
make binaries        # static binaries in dist/ (CGO_ENABLED=0, -trimpath)
make test            # unit tests (Linux)
make lint
scripts/integration-test.sh   # netns integration tests in a privileged Docker container
```

Packaging: `packaging/rpm/slingshot-netcfg.spec` and the unit in
`packaging/files/`. The Talos extension lives in `slingshot-talos`.

## Run

```
slingshot-netcfg run    [--config PATH] [--lldpcli PATH] [--lldpd-socket PATH] [--iface NAME]...
                        [--dry-run] [--once] [--once-timeout DURATION] [--log-level LEVEL]
slingshot-netcfg decode FILE    # target per interface from saved `lldpcli -f json0 show neighbors details`
```

Requirements: lldpd with custom-TLV support handling `hsn*`, and the matching
`lldpcli`. The config file (`/etc/slingshot-netcfg/config.toml`, TOML) is
optional; every key has a default.

Output in `/run/slingshot-netcfg/`:
- `state.json`: phase, neighbor, target and applied configuration per interface;
- `hsnN.ready`: written once `hsnN` is first provisioned in this boot; use it for
  path-based start dependencies.

Stopping or simply restarting the service never deconfigures anything.

## Making services depend on HSN readiness

The service `slingshot-netcfg.service` itself is ready after its first pass, not
once any or all `hsnN` is provisioned, so `After=slingshot-netcfg.service` is not enough.

The RPM ships a path unit and a target per interface instead:

```sh
systemctl enable --now slingshot-netcfg-ready@hsn0.path
```

`slingshot-netcfg-ready@hsn0.target` becomes active once `hsn0.ready` exists,
which in turn gets created as soon as `hsn0` is provisioned the first time.

Make the target want consumers, e.g. LNet over `cxi0`:

```ini
# /etc/systemd/system/slingshot-netcfg-ready@hsn0.target.d/lnet.conf
[Unit]
Wants=lnet.service
```

and prevent consumers from being started before the used HSN is ready,
in case they are being pulled in by other targets (such as the `multi-user.target`).

```ini
# /etc/systemd/system/lnet.service.d/hsn0-ready.conf
[Unit]
ConditionPathExists=/run/slingshot-netcfg/hsn0.ready
```

On Talos, make the extension service depend on the readiness file instead:

```yaml
depends:
  - path: /run/slingshot-netcfg/hsn0.ready
```

## SR-IOV virtual functions

slingshot-netcfg can also set the admin configuration of every virtual function
of every selected `hsnN`, through the PF (like `ip link set hsnN vf K …`): a MAC,
trust off (the VF can't pick another MAC) and spoof checking on. How the VF MAC
is chosen depends on how the fabric forwards to VFs, which slingshot-netcfg
can't find out (neither the LLDP TLV nor anything else it can reach tells), so
it's chosen in the configuration:

```toml
[sriov]
mode = "off"             # "off" (default), "ama" or "permaddr"
permaddr_prefix = "fe"   # first octet of the MACs of "permaddr"
```

- `off`: VFs are left alone.
- `ama`: derivative AMAs. VF K gets the PF's AMA with K+1 as endpoint index in
  the third octet: VF 0 of `02:00:00:00:00:01` gets `02:00:01:00:00:01`. The
  switch forwards them to the PF's port only if the fabric leaves that octet out
  of the AMA match:

  ```sh
  fmctl update /fabric/topology-policies/template-policy \
      fabricPropertyMap.baseMacPrefix=02 fabricPropertyMap.baseMacPrefixMask=FF:FF:00:00:00:00
  ```

  (see "Configure AMA for SR-IOV multiple endpoints per node" in the HPE
  Slingshot Administration Guide). HPE assigns endpoints 01 to FE to VFs;
  slingshot-netcfg uses only 01 to EF and keeps F0 to FE back for user-space
  endpoints such as DPDK clients. The mode waits for the PF's AMA from LLDP.
- `permaddr`: for fabrics with MAC learning instead (HPE Slingshot 3.1.0 and
  later; `fmcli configure mac-address-table mac-learning enable`). VF K gets a
  MAC derived from the PF's permanent MAC (`permaddr` in `ip link`), so it stays
  the same across reboots: `permaddr_prefix`, K+1, and the last four octets of
  the permanent MAC, e.g. `fe:01:a6:94:c9:05` for VF 0 of a NIC with permanent
  MAC `00:40:a6:94:c9:05`. These are unique as long as the permanent MACs differ
  in their last four octets, as they do within one vendor's OUI.
  `permaddr_prefix` must be a locally administered unicast octet and must differ
  from the fabric's `baseMacPrefix`: the fabric doesn't learn MACs that match the
  AMA prefix; once the PF's AMA is known from LLDP, a clash leaves the VFs
  alone with a warning. MAC learning holds at most 1024 MACs per fabric, which
  bounds the number of VFs.

slingshot-netcfg doesn't create, bind or configure VFs otherwise; their IP
addresses belong to whoever uses them (a container's CNI, a VM's guest
configuration).

The MAC has to be in place before a driver binds a VF, so create VFs with
autoprobe off:

```sh
echo 0 > /sys/bus/pci/devices/0000:03:00.0/sriov_drivers_autoprobe
echo 2 > /sys/bus/pci/devices/0000:03:00.0/sriov_numvfs
```

With autoprobe on, the VFs are left alone, with one warning per interface and
the reason in `vfIssue` in `state.json`, which also lists the VFs (`vfs`).

Once a VF's configuration is in place, `<VF PCI address>.ready` (`pf=`, `vf=`,
`pci=`, `mac=`) appears next to `hsnN.ready`; bind the VF only then, e.g. to
`cxi_ss1` (with autoprobe off, the kernel binds a VF only through
`driver_override`), or to `vfio-pci` for a VM:

```sh
echo cxi_ss1 > /sys/bus/pci/devices/0000:03:00.1/driver_override
echo 0000:03:00.1 > /sys/bus/pci/drivers/cxi_ss1/bind
```

The path unit works for the readiness file too:
`slingshot-netcfg-ready@0000:03:00.1.path`. Unlike `hsnN.ready`, the file is
removed again when the VF disappears or loses its configuration. Changing the
number of VFs triggers a pass, so files come and go within about two seconds
(measured on a Cassini 1 node: removed 0.4 s after `sriov_numvfs` went to 0,
written again 1.8 s after it went back to 1). Whether VFs keep their
configuration across such a change depends on the cxi driver version;
slingshot-netcfg restores it either way.

## cxi-rh-supervisor

A second command for hosts without systemd's per-device `cxi_rh@cxiN` units
(Talos Linux): one service runs a CXI retry handler (`cxi_rh`) per configured
device. It waits for `/dev/cxiN`, starts `cxi_rh --device=cxiN`, restarts it
after it exits (backoff 1 s doubling to 30 s, reset after a minute of uptime),
and relays its output with the syslog priority mapped to the log level.
SIGTERM/SIGINT stop the handlers with SIGTERM (`cxi_rh` then restores the NIC's
retry defaults) and wait for them; SIGHUP is forwarded (state dump).

```
cxi-rh-supervisor [--config PATH] [--cxi-rh PATH] [--log-level LEVEL]
```

The config file (`/etc/cxi-rh-supervisor.toml`) is required:

```toml
restart = "always"   # or "never": leave a handler down after it exits

[[device]]
name = "cxi0"
```

On Talos, provide it per node with an `ExtensionServiceConfig` named after the
extension service (`slingshot-cxi-rh`), mounted at `/etc/cxi-rh-supervisor.toml`.

## Bring-up

![Bring-up of one Cassini NIC](docs/hsn-bringup.svg)
