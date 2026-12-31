package sidekick

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/caddyserver/caddy/v2/modules/caddyhttp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestParseUpstreamLifetime(t *testing.T) {
	tests := []struct {
		name   string
		lines  []string
		want   int
		wantOK bool
	}{
		{"absent", nil, 0, false},
		{"public only", []string{"public"}, 0, false},
		{"s-maxage", []string{"public, s-maxage=300"}, 300, true},
		{"s-maxage without public", []string{"s-maxage=300"}, 300, true},
		{"max-age with public", []string{"public, max-age=3600"}, 3600, true},
		{"bare max-age is not a shared-cache lifetime", []string{"max-age=3600"}, 0, false},
		{"s-maxage wins over max-age", []string{"public, max-age=3600, s-maxage=120"}, 120, true},
		{"case and spacing are tolerated", []string{"Public ,  S-MaxAge = 90"}, 90, true},
		{"case", []string{"PUBLIC, S-MAXAGE=90"}, 90, true},
		{"quoted", []string{`public, s-maxage="300"`}, 300, true},
		{"repeated lines take the smallest", []string{"public, s-maxage=600", "s-maxage=200"}, 200, true},
		{"malformed is ignored", []string{"public, s-maxage=abc"}, 0, false},
		{"negative is ignored", []string{"public, s-maxage=-5"}, 0, false},
		{"empty value is ignored", []string{"public, s-maxage="}, 0, false},
		{"zero is found", []string{"public, s-maxage=0"}, 0, true},
		{"huge value is clamped, not dropped", []string{"public, s-maxage=99999999999999999999"}, maxUpstreamLifetime, true},
		{"malformed s-maxage falls back to max-age", []string{"public, s-maxage=x, max-age=60"}, 60, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			hdr := http.Header{}
			for _, l := range tc.lines {
				hdr.Add("Cache-Control", l)
			}
			got, ok := parseUpstreamLifetime(hdr)
			assert.Equal(t, tc.wantOK, ok)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestEntryLifetime(t *testing.T) {
	on, off := true, false
	hdr := func(cc string) http.Header {
		h := http.Header{}
		if cc != "" {
			h.Set("Cache-Control", cc)
		}
		return h
	}

	t.Run("disabled by default", func(t *testing.T) {
		s := &Sidekick{CacheTTL: 604800}
		l, bypass := s.entryLifetime(hdr("public, s-maxage=10"))
		assert.Zero(t, l)
		assert.False(t, bypass, "with the directive off even a tiny lifetime changes nothing")

		s.UpstreamLifetime = &off
		l, bypass = s.entryLifetime(hdr("public, s-maxage=10"))
		assert.Zero(t, l)
		assert.False(t, bypass)
	})

	s := &Sidekick{CacheTTL: 604800, UpstreamLifetime: &on}

	t.Run("a lifetime within the bounds is kept", func(t *testing.T) {
		l, bypass := s.entryLifetime(hdr("public, s-maxage=300"))
		assert.Equal(t, 300, l)
		assert.False(t, bypass)
	})
	t.Run("no usable number keeps cache_ttl", func(t *testing.T) {
		for _, cc := range []string{"", "public", "public, s-maxage=oops"} {
			l, bypass := s.entryLifetime(hdr(cc))
			assert.Zero(t, l, cc)
			assert.False(t, bypass, cc)
		}
	})
	t.Run("below the default floor bypasses", func(t *testing.T) {
		for _, cc := range []string{"public, s-maxage=29", "public, max-age=1", "public, s-maxage=0"} {
			l, bypass := s.entryLifetime(hdr(cc))
			assert.Zero(t, l, cc)
			assert.True(t, bypass, cc)
		}
		l, bypass := s.entryLifetime(hdr("public, s-maxage=30"))
		assert.Equal(t, 30, l, "the floor itself is allowed")
		assert.False(t, bypass)
	})
	t.Run("the floor is configurable", func(t *testing.T) {
		c := &Sidekick{CacheTTL: 604800, UpstreamLifetime: &on, UpstreamLifetimeFloor: 120}
		_, bypass := c.entryLifetime(hdr("public, s-maxage=119"))
		assert.True(t, bypass)
		l, bypass := c.entryLifetime(hdr("public, s-maxage=120"))
		assert.Equal(t, 120, l)
		assert.False(t, bypass)
	})
	t.Run("cache_ttl stays the ceiling", func(t *testing.T) {
		for _, cc := range []string{"public, s-maxage=604800", "public, s-maxage=9999999", "public, s-maxage=99999999999999999999"} {
			l, bypass := s.entryLifetime(hdr(cc))
			assert.Zero(t, l, cc+": the route's ttl already ends the entry sooner or at the same time")
			assert.False(t, bypass, cc)
		}
	})
}

func TestEffectiveTTL(t *testing.T) {
	var nilMeta *Metadata
	assert.Equal(t, 100, nilMeta.effectiveTTL(100))
	assert.Equal(t, 100, (&Metadata{}).effectiveTTL(100))
	assert.Equal(t, 50, (&Metadata{Lifetime: 50}).effectiveTTL(100))
	assert.Equal(t, 100, (&Metadata{Lifetime: 500}).effectiveTTL(100), "an entry can never outlive the route ttl")
}

// An entry that asked for a shorter life expires on that schedule in both tiers,
// and an entry that did not keeps the route-wide ttl.
func TestStorageHonoursEntryLifetime(t *testing.T) {
	// Memory item cap 1 KiB: the small body lives in memory, the large one on disk.
	newStorage := func(t *testing.T) *Storage {
		return NewStorage(t.TempDir(), 3600, 1024, 64*1024, 100, 10*1024*1024, 100*1024*1024, 1000, zap.NewNop())
	}
	small := []byte("<html>small</html>")
	large := []byte(strings.Repeat("0123456789abcdef", 256)) // 4 KiB, above the memory item cap

	entry := func(age time.Duration, lifetime int) *Metadata {
		m := metaWith("Content-Type", "text/html")
		m.StateCode = 200
		m.Timestamp = time.Now().Add(-age).Unix()
		m.Lifetime = lifetime
		return m
	}

	for name, body := range map[string][]byte{"memory": small, "disk": large} {
		t.Run(name, func(t *testing.T) {
			s := newStorage(t)

			require.NoError(t, s.SetWithKey("fresh", entry(10*time.Second, 300), body))
			_, md, err := s.Get("fresh")
			require.NoError(t, err)
			assert.Equal(t, 300, md.Lifetime)

			require.NoError(t, s.SetWithKey("stale", entry(400*time.Second, 300), body))
			_, _, err = s.Get("stale")
			assert.ErrorIs(t, err, ErrCacheExpired, "older than its own lifetime")

			require.NoError(t, s.SetWithKey("plain", entry(400*time.Second, 0), body))
			_, _, err = s.Get("plain")
			assert.NoError(t, err, "no lifetime: the route ttl (3600 s) applies")

			require.NoError(t, s.SetWithKey("too-old", entry(2*time.Hour, 0), body))
			_, _, err = s.Get("too-old")
			assert.ErrorIs(t, err, ErrCacheExpired, "the route ttl still ends entries without a lifetime")
		})
	}
}

// The lifetime survives the disk metadata round trip, and an old metadata file
// without the field decodes to "no per-entry lifetime".
func TestMetadataLifetimeRoundTrip(t *testing.T) {
	path := t.TempDir() + "/metadata.json"
	m := &Metadata{StateCode: 200, Timestamp: 1700000000, Lifetime: 300}
	require.NoError(t, m.WriteToFile(path))

	var got Metadata
	require.NoError(t, got.LoadFromFile(path))
	assert.Equal(t, 300, got.Lifetime)

	old := &Metadata{StateCode: 200, Timestamp: 1700000000}
	require.NoError(t, old.WriteToFile(path))
	var gotOld Metadata
	require.NoError(t, gotOld.LoadFromFile(path))
	assert.Zero(t, gotOld.Lifetime)
}

// End to end: the response header decides what is stored, the floor bypasses, the
// existing refusals still hold, and the downstream Cache-Control is never copied.
func TestUpstreamLifetimeEndToEnd(t *testing.T) {
	serve := func(t *testing.T, s *Sidekick, cc string, path string) (*http.Response, *Metadata) {
		t.Helper()
		origin := caddyhttp.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
			if cc != "" {
				w.Header().Set("Cache-Control", cc)
			}
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusOK)
			_, err := w.Write([]byte("<html>timetable</html>"))
			return err
		})
		req := httptest.NewRequest("GET", path, nil)
		rec := httptest.NewRecorder()
		require.NoError(t, s.ServeHTTP(rec, req, origin))
		key, _ := s.buildCacheKey(req)
		_, md, err := s.Storage.Get(key)
		if err != nil {
			return rec.Result(), nil
		}
		return rec.Result(), md
	}
	enable := func(s *Sidekick) {
		on := true
		s.UpstreamLifetime = &on
		s.UpstreamLifetimeFloor = DefaultUpstreamLifetimeFloor
	}

	t.Run("stores the requested lifetime", func(t *testing.T) {
		s, _ := rangeTestSidekick(t)
		enable(s)
		resp, md := serve(t, s, "public, s-maxage=300", "/classes")
		assert.Equal(t, "MISS", resp.Header.Get(CacheHeaderName))
		require.NotNil(t, md)
		assert.Equal(t, 300, md.Lifetime)
	})

	t.Run("a page that says nothing keeps the route ttl", func(t *testing.T) {
		s, _ := rangeTestSidekick(t)
		enable(s)
		_, md := serve(t, s, "", "/plain")
		require.NotNil(t, md)
		assert.Zero(t, md.Lifetime)
	})

	t.Run("a lifetime below the floor is not stored", func(t *testing.T) {
		s, _ := rangeTestSidekick(t)
		enable(s)
		resp, md := serve(t, s, "public, s-maxage=5", "/flash")
		assert.Equal(t, "BYPASS", resp.Header.Get(CacheHeaderName))
		assert.Nil(t, md)
	})

	t.Run("the refusals still win", func(t *testing.T) {
		// no-cache and s-maxage=0 are refused by the route templates before the
		// response reaches this module; the module itself refuses private/no-store.
		for _, cc := range []string{
			"private, s-maxage=300", "public, no-store, s-maxage=300",
		} {
			s, _ := rangeTestSidekick(t)
			enable(s)
			resp, md := serve(t, s, cc, "/refused")
			assert.Equal(t, "BYPASS", resp.Header.Get(CacheHeaderName), cc)
			assert.Nil(t, md, cc)
		}
	})

	t.Run("off by default: the header is ignored", func(t *testing.T) {
		s, _ := rangeTestSidekick(t)
		resp, md := serve(t, s, "public, s-maxage=5", "/ignored")
		assert.Equal(t, "MISS", resp.Header.Get(CacheHeaderName))
		require.NotNil(t, md)
		assert.Zero(t, md.Lifetime)
	})

	t.Run("a stored entry past its lifetime is rendered again", func(t *testing.T) {
		s, _ := rangeTestSidekick(t)
		enable(s)
		serve(t, s, "public, s-maxage=300", "/aging")

		key, _ := s.buildCacheKey(httptest.NewRequest("GET", "/aging", nil))
		body, md, err := s.Storage.Get(key)
		require.NoError(t, err)
		aged := md.withoutHeader("X-Compression-Type")
		aged.Timestamp -= 400
		require.NoError(t, s.Storage.SetWithKey(key, aged, body))

		resp, _ := serve(t, s, "public, s-maxage=300", "/aging")
		assert.Equal(t, "MISS", resp.Header.Get(CacheHeaderName), "older than 300 s: re-rendered")
	})

	t.Run("a HIT within the lifetime", func(t *testing.T) {
		s, _ := rangeTestSidekick(t)
		enable(s)
		serve(t, s, "public, s-maxage=300", "/warm")
		resp, _ := serve(t, s, "public, s-maxage=300", "/warm")
		assert.Equal(t, "HIT", resp.Header.Get(CacheHeaderName))
		assert.Contains(t, resp.Header.Get("Cache-Control"), "max-age=")
		assert.NotContains(t, resp.Header.Get("Cache-Control"), "s-maxage",
			"the origin's header is input to the edge, never copied downstream")
	})
}
