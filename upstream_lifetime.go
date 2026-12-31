package sidekick

import (
	"net/http"
	"strconv"
	"strings"
)

// DefaultUpstreamLifetimeFloor is the smallest lifetime, in seconds, an upstream
// response may ask for with upstream_lifetime enabled. A response asking for less
// is not stored.
const DefaultUpstreamLifetimeFloor = 30

// maxUpstreamLifetime caps a parsed delta-seconds value so absurd numbers
// (RFC 9111 allows overflow to be treated as 2^31) cannot overflow time maths.
// The cache_ttl ceiling applies long before this matters.
const maxUpstreamLifetime = 1<<31 - 1

func (s *Sidekick) upstreamLifetimeEnabled() bool {
	return s.UpstreamLifetime != nil && *s.UpstreamLifetime
}

// parseUpstreamLifetime reads the lifetime, in seconds, an origin response asks
// the cache to keep it for. s-maxage is preferred, as it is the shared-cache
// directive. max-age counts only together with "public": a bare max-age
// describes the browser's copy and is not a shared-cache permission.
//
// found is false when no usable number is present (absent, malformed or
// negative), which means the route's cache_ttl applies unchanged. A response
// asking for 0 is found with seconds == 0; callers refuse it through the floor.
// Every Cache-Control line is read; repeated lines are alternatives of one field.
func parseUpstreamLifetime(hdr http.Header) (seconds int, found bool) {
	var public bool
	sMaxAge, maxAge := -1, -1

	for _, line := range hdr.Values("Cache-Control") {
		for _, part := range strings.Split(line, ",") {
			name, value, hasValue := strings.Cut(strings.TrimSpace(part), "=")
			name = strings.ToLower(strings.TrimSpace(name))
			switch name {
			case "public":
				public = true
			case "s-maxage", "max-age":
				if !hasValue {
					continue
				}
				n, ok := parseDeltaSeconds(value)
				if !ok {
					continue
				}
				// The smallest of repeated values is the safest reading.
				if name == "s-maxage" {
					if sMaxAge < 0 || n < sMaxAge {
						sMaxAge = n
					}
				} else if maxAge < 0 || n < maxAge {
					maxAge = n
				}
			}
		}
	}

	switch {
	case sMaxAge >= 0:
		return sMaxAge, true
	case public && maxAge >= 0:
		return maxAge, true
	}
	return 0, false
}

// parseDeltaSeconds parses a non-negative delta-seconds value, tolerating the
// quoted form some servers send (s-maxage="300").
func parseDeltaSeconds(value string) (int, bool) {
	value = strings.Trim(strings.TrimSpace(value), `"`)
	if value == "" {
		return 0, false
	}
	n, err := strconv.ParseUint(value, 10, 64)
	if err != nil {
		// All digits but too large: treat as the maximum, not as absent.
		if ne, ok := err.(*strconv.NumError); ok && ne.Err == strconv.ErrRange {
			return maxUpstreamLifetime, true
		}
		return 0, false
	}
	if n > maxUpstreamLifetime {
		n = maxUpstreamLifetime
	}
	return int(n), true
}

// entryLifetime decides what upstream_lifetime means for one response. It returns
// the per-entry lifetime to store in the metadata (0 = no per-entry lifetime, the
// route's cache_ttl applies) and whether the response must bypass because it asked
// for less than the floor.
//
// A lifetime at or above cache_ttl is not stored: cache_ttl is the ceiling and the
// entry already expires then, so the metadata stays identical to today's.
func (s *Sidekick) entryLifetime(hdr http.Header) (lifetime int, bypass bool) {
	if !s.upstreamLifetimeEnabled() {
		return 0, false
	}
	n, found := parseUpstreamLifetime(hdr)
	if !found {
		return 0, false
	}
	floor := s.UpstreamLifetimeFloor
	if floor <= 0 {
		floor = DefaultUpstreamLifetimeFloor
	}
	if n < floor {
		return 0, true
	}
	if s.CacheTTL > 0 && n >= s.CacheTTL {
		return 0, false
	}
	return n, false
}

// effectiveTTL is how long an entry may be served: its own lifetime when it has
// one and that is shorter than the route's ttl, otherwise ttl. Zero or negative
// means no expiry, as for the route-wide value.
func (m *Metadata) effectiveTTL(ttl int) int {
	if m != nil && m.Lifetime > 0 && (ttl <= 0 || m.Lifetime < ttl) {
		return m.Lifetime
	}
	return ttl
}
