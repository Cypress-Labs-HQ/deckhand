package config

import (
	"testing"
	"time"
)

func TestWatchdogDefaults(t *testing.T) {
	cfg, err := Load(writeConfig(t, minimal))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Watchdog.Disabled || cfg.Watchdog.AfterOrDefault() != DefaultWatchdogAfter {
		t.Fatalf("watchdog = %+v (after %s)", cfg.Watchdog, cfg.Watchdog.AfterOrDefault())
	}
}

func TestWatchdogConfigured(t *testing.T) {
	cfg, err := Load(writeConfig(t, minimal+"watchdog: {after: 5m}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Watchdog.AfterOrDefault() != 5*time.Minute {
		t.Fatalf("after = %s", cfg.Watchdog.AfterOrDefault())
	}
	cfg, err = Load(writeConfig(t, minimal+"watchdog: {disabled: true}\n"))
	if err != nil || !cfg.Watchdog.Disabled {
		t.Fatalf("disabled: %+v %v", cfg.Watchdog, err)
	}
}

func TestWatchdogRejectsTooAggressive(t *testing.T) {
	for _, body := range []string{"watchdog: {after: 5s}\n", "watchdog: {after: -1m}\n", "watchdog: {after: soon}\n"} {
		if _, err := Load(writeConfig(t, minimal+body)); err == nil {
			t.Errorf("%q accepted", body)
		}
	}
}
