// Package rhsupervisor runs one CXI retry handler (cxi_rh) per configured CXI
// device: it waits for the device node, starts cxi_rh, restarts it after it
// exits, and forwards stop and dump signals.
package rhsupervisor

import (
	"errors"
	"fmt"
	"regexp"

	"github.com/BurntSushi/toml"
)

// DefaultPath is where the configuration file is looked up unless --config is given.
const DefaultPath = "/etc/cxi-rh-supervisor.toml"

// Restart decides what happens after a retry handler exits.
type Restart string

// Restart policies.
const (
	RestartAlways Restart = "always"
	RestartNever  Restart = "never"
)

// Config is the validated configuration.
type Config struct {
	Restart Restart
	Devices []string
}

// ErrInvalid reports a configuration that decodes but isn't acceptable.
var ErrInvalid = errors.New("invalid configuration")

var deviceName = regexp.MustCompile(`^cxi[0-9]+$`)

type file struct {
	Restart Restart `toml:"restart"`
	Device  []struct {
		Name string `toml:"name"`
	} `toml:"device"`
}

// Load reads and validates the TOML file at path. Unlike slingshot-netcfg
// there are no usable defaults: the file must exist and list at least one device.
func Load(path string) (Config, error) {
	f := file{Restart: RestartAlways}
	md, err := toml.DecodeFile(path, &f)
	if err != nil {
		return Config{}, fmt.Errorf("config %s: %w", path, err)
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		return Config{}, fmt.Errorf("config %s: %w: unknown keys %v", path, ErrInvalid, undecoded)
	}
	cfg, err := f.validate()
	if err != nil {
		return Config{}, fmt.Errorf("config %s: %w", path, err)
	}
	return cfg, nil
}

func (f file) validate() (Config, error) {
	if f.Restart != RestartAlways && f.Restart != RestartNever {
		return Config{}, fmt.Errorf("%w: restart %q, want %q or %q", ErrInvalid, f.Restart, RestartAlways, RestartNever)
	}
	if len(f.Device) == 0 {
		return Config{}, fmt.Errorf("%w: no [[device]] configured", ErrInvalid)
	}
	devices := make([]string, 0, len(f.Device))
	seen := make(map[string]bool, len(f.Device))
	for _, d := range f.Device {
		if !deviceName.MatchString(d.Name) {
			return Config{}, fmt.Errorf("%w: device name %q, want cxiN", ErrInvalid, d.Name)
		}
		if seen[d.Name] {
			return Config{}, fmt.Errorf("%w: device %s listed twice", ErrInvalid, d.Name)
		}
		seen[d.Name] = true
		devices = append(devices, d.Name)
	}
	return Config{Restart: f.Restart, Devices: devices}, nil
}
