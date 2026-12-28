package sidekick

import (
	"path/filepath"
	"sync/atomic"

	"github.com/caddyserver/caddy/v2"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// sharedCaches holds one sharedCache per cache directory and storage settings.
//
// Caddy provisions a handler for every place the directive is used, and a site served
// on several listeners or routes repeats it. When each handler opened the directory by
// itself, each held a full copy of the disk index and its own memory tier, so memory
// grew with the number of handlers, a page warmed through one was cold in the others,
// and a purge cleared only the memory of the handler that received it.
//
// Caddy provisions a new config before it cleans up the old one, so an unchanged cache
// also keeps its memory tier and index across a reload.
var sharedCaches = caddy.NewUsagePool()

// sharedCacheKey lists every setting sharedCache is built from. Handlers that differ in
// any of them get separate instances. Sizes are the configured values: a percentage
// resolves to a different byte count whenever free space changes.
type sharedCacheKey struct {
	dir                          string
	ttl                          int
	memItemMaxSize, memMaxSize   int64
	memMaxPercent, memMaxCount   int
	diskItemMaxSize, diskMaxSize int64
	diskMaxPercent, diskMaxCount int
	compressMaxSize              int64
	writeThrough, respectVary    bool
	varyIndexMax                 int
}

// sharedCache is what handlers of one cache share: the stored entries, the purge lock and
// in-flight fills, the hit-for-pass marks and the learned vary specs.
type sharedCache struct {
	storage     *Storage
	syncHandler *SyncHandler
	passMarks   *passMarker
	varyIdx     *varyIndex
	log         *latestCore
}

// Destruct implements caddy.Destructor. It runs when the last handler is cleaned up.
func (c *sharedCache) Destruct() error {
	if c.varyIdx != nil {
		c.varyIdx.close()
	}
	return nil
}

// acquireSharedCache attaches s to the state for its settings, creating it with newStorage
// if no other handler has. Cleanup releases it.
func (s *Sidekick) acquireSharedCache(newStorage func(*zap.Logger) *Storage) error {
	key := sharedCacheKey{
		dir:             filepath.Clean(s.CacheDir),
		ttl:             s.CacheTTL,
		memItemMaxSize:  s.CacheMemoryItemMaxSize,
		memMaxSize:      s.CacheMemoryMaxSize,
		memMaxPercent:   s.CacheMemoryMaxPercent,
		memMaxCount:     s.CacheMemoryMaxCount,
		diskItemMaxSize: s.CacheDiskItemMaxSize,
		diskMaxSize:     s.CacheDiskMaxSize,
		diskMaxPercent:  s.CacheDiskMaxPercent,
		diskMaxCount:    s.CacheDiskMaxCount,
		compressMaxSize: s.CompressMaxSize,
		writeThrough:    *s.CacheDiskWriteThrough,
		respectVary:     *s.RespectVary,
		varyIndexMax:    s.VaryIndexMax,
	}
	val, _, err := sharedCaches.LoadOrNew(key, func() (caddy.Destructor, error) {
		core := &latestCore{current: new(atomic.Pointer[zapcore.Core])}
		core.set(s.logger)
		logger := zap.New(core)
		state := &sharedCache{
			storage:     newStorage(logger),
			syncHandler: &SyncHandler{inFlight: make(map[string]*inflightFill)},
			passMarks:   newPassMarker(DefaultPassMarkerMax),
			log:         core,
		}
		if key.respectVary {
			state.varyIdx = openVaryIndex(s.CacheDir, s.VaryIndexMax, logger)
		}
		return state, nil
	})
	if err != nil {
		return err
	}
	state := val.(*sharedCache)
	state.log.set(s.logger)
	s.sharedKey = &key
	s.Storage = state.storage
	s.syncHandler = state.syncHandler
	s.passMarks = state.passMarks
	s.varyIdx = state.varyIdx
	return nil
}

// releaseSharedCache drops this handler's reference. The fields stay set for requests
// still in flight.
func (s *Sidekick) releaseSharedCache() error {
	if s.sharedKey == nil {
		return nil
	}
	key := *s.sharedKey
	s.sharedKey = nil
	_, err := sharedCaches.Delete(key)
	return err
}

// latestCore forwards to the logger of the most recently provisioned handler. Shared
// state outlives the config that created it, and Caddy closes that config's log outputs.
type latestCore struct {
	current *atomic.Pointer[zapcore.Core]
	fields  []zapcore.Field
}

func (c *latestCore) set(logger *zap.Logger) {
	core := logger.Core()
	c.current.Store(&core)
}

func (c *latestCore) target() zapcore.Core {
	core := *c.current.Load()
	if len(c.fields) > 0 {
		core = core.With(c.fields)
	}
	return core
}

func (c *latestCore) Enabled(l zapcore.Level) bool { return (*c.current.Load()).Enabled(l) }

func (c *latestCore) With(fields []zapcore.Field) zapcore.Core {
	all := append(append([]zapcore.Field{}, c.fields...), fields...)
	return &latestCore{current: c.current, fields: all}
}

func (c *latestCore) Check(e zapcore.Entry, ce *zapcore.CheckedEntry) *zapcore.CheckedEntry {
	return c.target().Check(e, ce)
}

func (c *latestCore) Write(e zapcore.Entry, fields []zapcore.Field) error {
	return c.target().Write(e, fields)
}

func (c *latestCore) Sync() error { return (*c.current.Load()).Sync() }
