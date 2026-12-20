package sidekick

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"go.uber.org/zap"
)

// Several sites share one cache. A purge that names a host must only touch that
// host's entries (plus legacy entries without a recorded host), and "/*" with a
// host must never flush the other sites.
func TestPurgeScopedToHost(t *testing.T) {
	newSidekick := func(t *testing.T) *Sidekick {
		s := &Sidekick{
			CacheDir:               t.TempDir(),
			CacheTTL:               60,
			PurgePath:              "/__sidekick/purge",
			PurgeHeader:            "X-Sidekick-Purge",
			PurgeToken:             "test-token",
			CacheMemoryItemMaxSize: 1024 * 1024,
			CacheMemoryMaxSize:     10 * 1024 * 1024,
			CacheMemoryMaxCount:    100,
			CacheResponseCodes:     []string{"200"},
		}
		s.logger = zap.NewNop()
		s.syncHandler = &SyncHandler{inFlight: make(map[string]*inflightFill)}
		s.Storage = NewStorage(s.CacheDir, s.CacheTTL, 1024*1024, 10*1024*1024, 100, 0, 0, 0, s.logger)
		return s
	}
	store := func(s *Sidekick, key, host, path string) {
		meta := &Metadata{
			StateCode: 200,
			Header:    [][]string{{"Content-Type", "text/plain"}},
			Timestamp: time.Now().Unix(),
			Path:      path,
			Host:      host,
		}
		if err := s.Storage.SetWithKey(key, meta, []byte(key)); err != nil {
			t.Fatalf("store %s: %v", key, err)
		}
	}
	purge := func(t *testing.T, s *Sidekick, body map[string]interface{}) {
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, "/__sidekick/purge", bytes.NewReader(raw))
		req.Header.Set("X-Sidekick-Purge", "test-token")
		rec := httptest.NewRecorder()
		if err := s.handlePurgeRequest(rec, req, s.Storage); err != nil {
			t.Fatalf("purge: %v", err)
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("purge status %d", rec.Code)
		}
	}
	cached := func(s *Sidekick, key string) bool {
		_, _, err := s.Storage.Get(key)
		return err == nil
	}
	seed := func(s *Sidekick) {
		store(s, "a-home", "a.example", "/")
		store(s, "a-post", "a.example", "/post/")
		store(s, "b-home", "b.example", "/")
		store(s, "b-post", "b.example", "/post/")
		store(s, "legacy", "", "/post/")
	}

	t.Run("host-scoped full purge keeps other hosts", func(t *testing.T) {
		s := newSidekick(t)
		seed(s)
		purge(t, s, map[string]interface{}{"host": "A.Example:443", "paths": []string{"/", "/*"}})
		for key, want := range map[string]bool{"a-home": false, "a-post": false, "legacy": false, "b-home": true, "b-post": true} {
			if got := cached(s, key); got != want {
				t.Errorf("%s cached = %v, want %v", key, got, want)
			}
		}
	})

	t.Run("host-scoped path purge keeps same path on other hosts", func(t *testing.T) {
		s := newSidekick(t)
		seed(s)
		purge(t, s, map[string]interface{}{"host": "b.example", "paths": []string{"/"}})
		for key, want := range map[string]bool{"a-home": true, "a-post": true, "legacy": true, "b-home": false, "b-post": true} {
			if got := cached(s, key); got != want {
				t.Errorf("%s cached = %v, want %v", key, got, want)
			}
		}
	})

	t.Run("unscoped purge keeps old behaviour", func(t *testing.T) {
		s := newSidekick(t)
		seed(s)
		purge(t, s, map[string]interface{}{"paths": []string{"/post/"}})
		for key, want := range map[string]bool{"a-home": true, "b-home": true, "a-post": false, "b-post": false, "legacy": false} {
			if got := cached(s, key); got != want {
				t.Errorf("%s cached = %v, want %v", key, got, want)
			}
		}
	})
}

func TestNormalizePurgeHost(t *testing.T) {
	for in, want := range map[string]string{
		"Example.COM":     "example.com",
		"example.com:443": "example.com",
		"example.com.":    "example.com",
		" example.com ":   "example.com",
		"[::1]:8080":      "::1",
		"":                "",
	} {
		if got := normalizePurgeHost(in); got != want {
			t.Errorf("normalizePurgeHost(%q) = %q, want %q", in, got, want)
		}
	}
}
