package config

import (
	"fmt"
	"time"
)

// DefaultWatchdogAfter is how long a GitHub/deckhand disagreement must last
// before the watchdog acts.
const DefaultWatchdogAfter = 2 * time.Minute

// MinWatchdogAfter bounds the threshold below: shorter windows would flap on
// ordinary message lag (a job finishing before stats catch up).
const MinWatchdogAfter = 30 * time.Second

// Watchdog configures the health watchdog. Scale-set mode: when GitHub's
// scale set statistics show more assigned jobs than deckhand is running
// (with free slots) for After, the message session is re-created. Classic
// mode: a registered runner still offline on GitHub after After is warned
// about.
type Watchdog struct {
	After    time.Duration `yaml:"after,omitempty"`
	Disabled bool          `yaml:"disabled,omitempty"`
}

// AfterOrDefault applies the default threshold.
func (w Watchdog) AfterOrDefault() time.Duration {
	if w.After == 0 {
		return DefaultWatchdogAfter
	}
	return w.After
}

func (w Watchdog) validate() error {
	if w.After != 0 && w.After < MinWatchdogAfter {
		return fmt.Errorf("watchdog.after %s must be at least %s (or omitted for the %s default)", w.After, MinWatchdogAfter, DefaultWatchdogAfter)
	}
	return nil
}
