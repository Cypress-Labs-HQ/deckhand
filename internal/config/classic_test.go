package config

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const classicBase = `
github:
  url: https://github.com/me/repo
  auth: {token: t}
mode: classic
classic:
  labels: [bookbuilder]
  name_prefix: ben
`

// Existing configs (no mode key) must keep loading as scale-set configs with
// their scale set defaults intact.
func TestModeDefaultsToScaleSet(t *testing.T) {
	cfg, err := Load(writeConfig(t, minimal))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Mode != ModeScaleSet {
		t.Fatalf("default mode = %q, want %q", cfg.Mode, ModeScaleSet)
	}
	if cfg.IsClassic() {
		t.Fatal("default config reported classic")
	}
	if cfg.ScaleSet.Name != "deckhand" {
		t.Fatalf("scale set default lost: %q", cfg.ScaleSet.Name)
	}
	if got := cfg.ContainerScope(); got != "deckhand" {
		t.Fatalf("scale-set container scope = %q, want the scale set name (unchanged behavior)", got)
	}
	if got := cfg.RunnerPrefix(); got != "deckhand" {
		t.Fatalf("scale-set runner prefix = %q", got)
	}
}

func TestExplicitScaleSetMode(t *testing.T) {
	cfg, err := Load(writeConfig(t, minimal+"mode: scaleset\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Mode != ModeScaleSet {
		t.Fatalf("mode = %q", cfg.Mode)
	}
}

func TestClassicLoads(t *testing.T) {
	cfg, err := Load(writeConfig(t, classicBase))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.IsClassic() {
		t.Fatal("classic config not classic")
	}
	if cfg.ScaleSet.Name != "" || cfg.ScaleSet.RunnerGroup != "" {
		t.Fatalf("scale set defaults must not apply in classic mode: %+v", cfg.ScaleSet)
	}
	if got := cfg.RunnerPrefix(); got != "ben" {
		t.Fatalf("runner prefix = %q, want ben", got)
	}
	// Scoped by repo AND prefix so a classic instance never adopts another
	// instance's containers (or shares its cache volumes) on the same host.
	if got := cfg.ContainerScope(); got != "classic-me-repo-ben" {
		t.Fatalf("container scope = %q", got)
	}
	if strings.Join(cfg.Classic.Labels, ",") != "bookbuilder" {
		t.Fatalf("labels = %v", cfg.Classic.Labels)
	}
}

func TestClassicValidation(t *testing.T) {
	cases := map[string]string{
		"unknown mode": `
github: {url: https://github.com/me/repo, auth: {token: t}}
mode: pool
`,
		"classic without block": `
github: {url: https://github.com/me/repo, auth: {token: t}}
mode: classic
`,
		"classic block in scaleset mode": `
github: {url: https://github.com/me/repo, auth: {token: t}}
classic: {labels: [x], name_prefix: ben}
`,
		"no labels": `
github: {url: https://github.com/me/repo, auth: {token: t}}
mode: classic
classic: {labels: [], name_prefix: ben}
`,
		"bad label": `
github: {url: https://github.com/me/repo, auth: {token: t}}
mode: classic
classic: {labels: ["has space"], name_prefix: ben}
`,
		"duplicate label": `
github: {url: https://github.com/me/repo, auth: {token: t}}
mode: classic
classic: {labels: [a, A], name_prefix: ben}
`,
		"missing prefix": `
github: {url: https://github.com/me/repo, auth: {token: t}}
mode: classic
classic: {labels: [a]}
`,
		"bad prefix": `
github: {url: https://github.com/me/repo, auth: {token: t}}
mode: classic
classic: {labels: [a], name_prefix: "Ben/x"}
`,
		"prefix too long": `
github: {url: https://github.com/me/repo, auth: {token: t}}
mode: classic
classic: {labels: [a], name_prefix: abcdefghijklmnopqrstuvwxyz0123456}
`,
		"scale_set in classic": `
github: {url: https://github.com/me/repo, auth: {token: t}}
mode: classic
classic: {labels: [a], name_prefix: ben}
scale_set: {name: deckhand}
`,
		"warm in classic": `
github: {url: https://github.com/me/repo, auth: {token: t}}
mode: classic
classic: {labels: [a], name_prefix: ben}
slots: {count: 2, warm: 1}
`,
		"enterprise url in classic": `
github: {url: https://github.com/enterprises/acme, auth: {token: t}}
mode: classic
classic: {labels: [a], name_prefix: ben}
`,
		"unknown classic field": `
github: {url: https://github.com/me/repo, auth: {token: t}}
mode: classic
classic: {labels: [a], name_prefix: ben, warm: 2}
`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Load(writeConfig(t, body)); err == nil {
				t.Fatalf("expected %s to be rejected", name)
			}
		})
	}
}

func TestClassicOrgURLAllowed(t *testing.T) {
	_, err := Load(writeConfig(t, `
github: {url: https://github.com/acme, auth: {token: t}}
mode: classic
classic: {labels: [a, b], name_prefix: ben-laptop_2}
`))
	if err != nil {
		t.Fatal(err)
	}
}

// The shipped reference config must load (and stay scale-set by default).
func TestExampleConfigLoads(t *testing.T) {
	cfg, err := Load("../../examples/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.IsClassic() {
		t.Fatal("example config should default to scale-set mode")
	}
}

func TestClassicClientCredentials(t *testing.T) {
	cfg, err := Load(writeConfig(t, classicBase))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.ClassicClient(); err != nil {
		t.Fatalf("token auth: %v", err)
	}

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(t.TempDir(), "app.pem")
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.GitHub.Auth = Auth{App: &App{ClientID: "Iv1.x", InstallationID: 1, PrivateKeyFile: keyPath}}
	if _, err := cfg.ClassicClient(); err != nil {
		t.Fatalf("app auth: %v", err)
	}
	cfg.GitHub.Auth.App.PrivateKeyFile = filepath.Join(t.TempDir(), "missing.pem")
	if _, err := cfg.ClassicClient(); err == nil {
		t.Fatal("missing app key accepted")
	}
	cfg.GitHub.Auth = Auth{TokenEnv: "DECKHAND_TEST_UNSET_TOKEN_ENV"}
	if _, err := cfg.ClassicClient(); err == nil {
		t.Fatal("unresolvable token accepted")
	}
}
