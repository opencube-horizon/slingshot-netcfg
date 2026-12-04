package rhsupervisor

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func writeConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cxi-rh-supervisor.toml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoad(t *testing.T) {
	cfg, err := Load(writeConfig(t, `
[[device]]
name = "cxi0"

[[device]]
name = "cxi1"
`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Restart != RestartAlways {
		t.Errorf("restart = %q, want default %q", cfg.Restart, RestartAlways)
	}
	if !slices.Equal(cfg.Devices, []string{"cxi0", "cxi1"}) {
		t.Errorf("devices = %v", cfg.Devices)
	}

	cfg, err = Load(writeConfig(t, "restart = \"never\"\n[[device]]\nname = \"cxi3\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Restart != RestartNever {
		t.Errorf("restart = %q, want %q", cfg.Restart, RestartNever)
	}
}

func TestLoadRejects(t *testing.T) {
	cases := map[string]string{
		"no devices":     `restart = "always"`,
		"bad restart":    "restart = \"sometimes\"\n[[device]]\nname = \"cxi0\"\n",
		"bad name":       "[[device]]\nname = \"hsn0\"\n",
		"empty name":     "[[device]]\n",
		"duplicate name": "[[device]]\nname = \"cxi0\"\n[[device]]\nname = \"cxi0\"\n",
		"unknown key":    "[[device]]\nname = \"cxi0\"\nargs = [\"-l\"]\n",
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Load(writeConfig(t, content)); !errors.Is(err, ErrInvalid) {
				t.Errorf("err = %v, want ErrInvalid", err)
			}
		})
	}

	t.Run("syntax error", func(t *testing.T) {
		if _, err := Load(writeConfig(t, "[[device]\n")); err == nil {
			t.Error("no error for invalid TOML")
		}
	})
	t.Run("missing file", func(t *testing.T) {
		if _, err := Load(filepath.Join(t.TempDir(), "absent.toml")); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("err = %v, want fs.ErrNotExist", err)
		}
	})
}
