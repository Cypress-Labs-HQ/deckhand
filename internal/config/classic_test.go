package config

import (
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
