package config

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"

	"github.com/roark-dev/deckhand/internal/ghrest"
)

// Mode selects how deckhand registers runners with GitHub.
type Mode string

const (
	// ModeScaleSet (the default) registers one runner scale set and listens
	// for jobs GitHub assigns to it. GitHub commits a queued job to one scale
	// set, so two machines sharing a label do NOT fail over to each other.
	ModeScaleSet Mode = "scaleset"
	// ModeClassic registers each slot as an ephemeral classic self-hosted
	// runner. GitHub hands a queued job to any online idle runner whose labels
	// match, so several machines can serve one label with natural failover.
	ModeClassic Mode = "classic"
)

// Classic configures ModeClassic.
type Classic struct {
	// Labels are the `runs-on:` labels every runner registers with (shared
	// across machines that should serve the same jobs).
	Labels []string `yaml:"labels"`
	// NamePrefix names this machine's runners (<prefix>-s<slot>-<rand>). It
	// MUST be unique per machine: startup cleanup deletes stale offline
	// runners matching this prefix, and nothing else.
	NamePrefix string `yaml:"name_prefix"`
}

// MaxNamePrefix keeps runner names well inside GitHub's limits.
const MaxNamePrefix = 32

var (
	classicLabelRe  = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	classicPrefixRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
)

// IsClassic reports whether the config runs classic self-hosted runners.
func (c *Config) IsClassic() bool { return c.Mode == ModeClassic }

// RunnerPrefix is the first segment of every runner name this instance mints.
func (c *Config) RunnerPrefix() string {
	if c.IsClassic() {
		return c.Classic.NamePrefix
	}
	return c.ScaleSet.Name
}

// ContainerScope is the docker label value (and cache volume name segment)
// that scopes this instance's containers on a shared docker host. Scale-set
// mode keeps the scale set name (existing fleets and caches stay adoptable);
// classic mode keys on repo + prefix so it never adopts another instance's
// containers.
func (c *Config) ContainerScope() string {
	if c.IsClassic() {
		return "classic-" + Slug(c.GitHub.URL) + "-" + c.Classic.NamePrefix
	}
	return c.ScaleSet.Name
}

func (c *Config) validateMode() error {
	switch c.Mode {
	case ModeScaleSet, "": // "" = default (hand-built configs that skip Load)
		if c.Classic != nil {
			return errors.New("classic: block is only valid with mode: classic")
		}
		return nil
	case ModeClassic:
		return c.validateClassic()
	default:
		return fmt.Errorf("mode %q unknown (want %q or %q)", c.Mode, ModeScaleSet, ModeClassic)
	}
}

func (c *Config) validateClassic() error {
	cl := c.Classic
	if cl == nil {
		return errors.New("mode: classic needs a classic: block with labels and name_prefix")
	}
	if len(cl.Labels) == 0 {
		return errors.New("classic.labels needs at least one label (what `runs-on:` references)")
	}
	seen := map[string]bool{}
	for _, l := range cl.Labels {
		if !classicLabelRe.MatchString(l) {
			return fmt.Errorf("classic.labels entry %q: use letters, digits, '.', '_' or '-'", l)
		}
		// GitHub matches labels case-insensitively.
		if seen[strings.ToLower(l)] {
			return fmt.Errorf("classic.labels entry %q is duplicated", l)
		}
		seen[strings.ToLower(l)] = true
	}
	if cl.NamePrefix == "" {
		return errors.New("classic.name_prefix is required and must be unique per machine (e.g. your name)")
	}
	if len(cl.NamePrefix) > MaxNamePrefix || !classicPrefixRe.MatchString(cl.NamePrefix) {
		return fmt.Errorf("classic.name_prefix %q: lowercase letters, digits, '_' or '-', at most %d chars", cl.NamePrefix, MaxNamePrefix)
	}
	if c.ScaleSet.Name != "" || c.ScaleSet.RunnerGroup != "" || len(c.ScaleSet.Labels) > 0 {
		return errors.New("scale_set: is not used in mode: classic — put labels under classic.labels")
	}
	if c.Slots.Warm != 0 {
		return errors.New("slots.warm is not used in mode: classic — every idle classic runner is already warm")
	}
	path := strings.Trim(strings.TrimPrefix(strings.TrimPrefix(c.GitHub.URL, "https://"), "http://"), "/")
	parts := strings.Split(path, "/")
	if len(parts) < 2 || len(parts) > 3 || parts[1] == "enterprises" {
		return fmt.Errorf("github.url %q: mode: classic supports an org or repo URL", c.GitHub.URL)
	}
	return nil
}

// ClassicClient builds the REST client classic mode registers runners with,
// using the configured credential (gh CLI / PAT / GitHub App).
func (c *Config) ClassicClient() (*ghrest.Client, error) {
	var ts ghrest.TokenSource
	if app := c.GitHub.Auth.App; app != nil {
		key, err := os.ReadFile(app.PrivateKeyFile)
		if err != nil {
			return nil, fmt.Errorf("github.auth.app.private_key_file: %w", err)
		}
		base, err := ghrest.APIBase(c.GitHub.URL)
		if err != nil {
			return nil, err
		}
		if ts, err = ghrest.NewAppTokenSource(base, app.ClientID, app.InstallationID, key); err != nil {
			return nil, err
		}
	} else {
		token, err := c.ResolveToken()
		if err != nil {
			return nil, err
		}
		ts = ghrest.StaticToken(token)
	}
	return ghrest.New(c.GitHub.URL, ts)
}
