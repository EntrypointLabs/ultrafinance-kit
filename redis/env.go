// Moves the business Redis settings from their old REDIS_* names to REDIS_BUSINESS_*, the names every service now
// reads. BusinessEnv takes the process environment and the setting names without a prefix; where only the old name is
// set it copies the value to the new name and returns a warning naming both, and where both are set to different
// values it returns an error so the service refuses to start. The caller parses the returned map as usual.

package redis

import (
	"errors"
	"fmt"
	"maps"
)

// These are the business Redis variables' current name prefix and the old one still read as a fallback.
const (
	BusinessEnvPrefix = "REDIS_BUSINESS_"
	LegacyEnvPrefix   = "REDIS_"
)

// BusinessEnv returns environ with each old REDIS_<name> copied to REDIS_BUSINESS_<name> where only the old one is set,
// one warning for each name it copied, and an error for every name whose old and new variables hold different values.
func BusinessEnv(environ map[string]string, names []string) (map[string]string, []string, error) {
	out := maps.Clone(environ)
	var warnings []string
	var errs []error
	for _, name := range names {
		current, legacy := BusinessEnvPrefix+name, LegacyEnvPrefix+name
		old, oldSet := environ[legacy]
		value, set := environ[current]
		switch {
		case !oldSet:
		case !set:
			out[current] = old
			warnings = append(warnings, fmt.Sprintf("%s is deprecated: rename it to %s", legacy, current))
		case value != old:
			errs = append(errs, fmt.Errorf("%s and %s are both set and differ: keep only %s", legacy, current, current))
		}
	}
	return out, warnings, errors.Join(errs...)
}
