package sidekick

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/caddyserver/caddy/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func provisionShared(t *testing.T, dir string, change func(*Sidekick)) *Sidekick {
	t.Helper()
	on, off := true, false
	s := &Sidekick{
		CacheDir: dir, CacheTTL: 3600, PurgePath: "/purge", PurgeHeader: "X-Purge", PurgeToken: "t",
		CacheMemoryItemMaxSize: 1 << 20, CacheMemoryMaxSize: 16 << 20, CacheMemoryMaxCount: 1000,
		CacheDiskItemMaxSize: 1 << 20, CacheDiskMaxSize: 64 << 20, CacheDiskMaxCount: 1000,
		CacheDiskWriteThrough: &on, WPMuPluginEnabled: off, WPMuPluginDir: t.TempDir(),
	}
	if change != nil {
		change(s)
	}
	require.NoError(t, s.Provision(caddy.Context{}))
	t.Cleanup(func() { _ = s.Cleanup() })
	return s
}

func storeShared(t *testing.T, s *Sidekick, key, path string) {
	t.Helper()
	md := NewMetadataWithPath(200, http.Header{"Content-Type": {"text/html"}}, path)
	md.Host = "a.test"
	require.NoError(t, s.Storage.SetWithKey(key, md, []byte("body of "+path)))
	s.Storage.WaitForAsyncOps()
}

func TestHandlersOfOneCacheShareIt(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cache")
	a := provisionShared(t, dir, nil)
	b := provisionShared(t, dir, nil)
	assert.Same(t, a.Storage, b.Storage)
	assert.Same(t, a.syncHandler, b.syncHandler)
	assert.Same(t, a.varyIdx, b.varyIdx)

	storeShared(t, a, "k1", "/one")
	storeShared(t, a, "k2", "/two")
	_, _, err := b.Storage.Get("k1")
	require.NoError(t, err)

	req := httptest.NewRequest("POST", "/purge", strings.NewReader(`{"paths":["/one"],"host":"a.test"}`))
	req.Header.Set("X-Purge", "t")
	require.NoError(t, b.handlePurgeRequest(httptest.NewRecorder(), req, b.Storage))
	_, _, err = a.Storage.Get("k1")
	assert.ErrorIs(t, err, ErrCacheNotFound, "a purge through one handler must clear the others")
	_, _, err = a.Storage.Get("k2")
	assert.NoError(t, err)

	other := provisionShared(t, dir, func(s *Sidekick) { s.CacheTTL = 60 })
	assert.NotSame(t, a.Storage, other.Storage, "different settings must not be shared")
}

func TestSharedCacheSurvivesReload(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cache")
	old := provisionShared(t, dir, nil)
	storeShared(t, old, "k1", "/one")

	next := provisionShared(t, dir, nil)
	require.NoError(t, old.Cleanup())
	require.NoError(t, old.Cleanup(), "a second cleanup must not release someone else's reference")
	assert.Same(t, old.Storage, next.Storage)
	_, ok := next.Storage.GetMemCache().Peek("k1")
	assert.True(t, ok)

	require.True(t, next.varyIdx.set(strings.Repeat("a", 32), varySpec{Headers: []string{"X-Test"}}))
	assert.FileExists(t, dir+varyIndexSuffix, "the vary index must still be persistent after the reload")

	require.NoError(t, next.Cleanup())
	fresh := provisionShared(t, dir, nil)
	assert.NotSame(t, old.Storage, fresh.Storage, "the last cleanup must release the cache")
	fresh.Storage.WaitForAsyncOps()
	data, md, err := fresh.Storage.Get("k1")
	require.NoError(t, err)
	assert.Equal(t, "body of /one", string(data))
	assert.Equal(t, "text/html", md.HeaderValue("Content-Type"), "headers come from metadata.json")
}

func TestEntryWithDeletedFilesIsForgotten(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cache")
	s := provisionShared(t, dir, nil)
	storeShared(t, s, "k1", "/one")
	storeShared(t, s, "k2", "/two")
	s.Storage.GetMemCache().Delete("k1")
	s.Storage.GetMemCache().Delete("k2")
	require.NoError(t, os.RemoveAll(filepath.Join(dir, "k1")))
	require.NoError(t, os.RemoveAll(filepath.Join(dir, "k2")))

	_, _, err := s.Storage.Get("k1")
	assert.ErrorIs(t, err, ErrCacheNotFound)
	_, _, _, err = s.Storage.GetReader("k2")
	assert.Error(t, err)
	n, used := s.Storage.GetDiskCache().Stats()
	assert.Zero(t, n)
	assert.Zero(t, used)
}
