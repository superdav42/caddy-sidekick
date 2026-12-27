package sidekick

import (
	"bufio"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"go.uber.org/zap"
)

// varyIndexSuffix names the vary index file, beside the cache directory rather than
// inside it: a flush moves the directory away, and the disk tier owns its entries.
const varyIndexSuffix = ".vary-index"

// maxVaryIndexLine bounds one record; a longer line is not one of ours.
const maxVaryIndexLine = 64 * 1024

// varyRecord is one line of the vary index file. No names means "forget this URL".
type varyRecord struct {
	Key     string   `json:"k"`
	Headers []string `json:"h,omitempty"`
	Cookies []string `json:"c,omitempty"`
}

// openVaryIndex returns an index that survives config reloads and restarts. The disk
// tier keeps varied pages for their whole TTL, but they can only be found through this
// index, so losing it on every reload orphaned all of them.
//
// Opening only reads. `caddy validate` provisions the module too, often as root, and a
// file it wrote would be unreadable for the server's own user. The file is compacted and
// opened for appending when the first spec is learned, which only a serving instance does.
//
// An outgoing instance keeps appending while it drains; a record the new instance did not
// read is learned again from the origin. Without a usable file the index works in memory.
func openVaryIndex(cacheDir string, max int, logger *zap.Logger) *varyIndex {
	x := newVaryIndex(max)
	x.logger = logger
	x.path = filepath.Clean(cacheDir) + varyIndexSuffix

	order, records, err := readVaryIndex(x.path)
	if err != nil {
		if !os.IsNotExist(err) {
			logger.Warn("Vary index could not be read; learning it again", zap.String("path", x.path), zap.Error(err))
		}
		return x
	}

	// Leave room to learn: URLs that no longer exist are never removed, so a full
	// file keeps only its most recently learned half.
	if len(order) > x.max*9/10 {
		order = order[len(order)-x.max/2:]
	}
	for _, key := range order {
		x.entries[key] = records[key]
	}
	x.order = order
	return x
}

// readVaryIndex returns the live keys, oldest first, and their specs. Damaged lines,
// such as a write cut short by a crash, are skipped.
func readVaryIndex(path string) ([]string, map[string]varySpec, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil, &fs.PathError{Op: "read", Path: path, Err: fs.ErrInvalid}
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close() //nolint:errcheck

	records := make(map[string]varySpec)
	position := make(map[string]int)
	n := 0
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 4096), maxVaryIndexLine)
	for scanner.Scan() {
		var rec varyRecord
		if json.Unmarshal(scanner.Bytes(), &rec) != nil || len(rec.Key) != 32 ||
			!allValidTokens(rec.Headers) || !allValidTokens(rec.Cookies) {
			continue
		}
		spec := varySpec{Headers: rec.Headers, Cookies: rec.Cookies}
		if spec.empty() {
			delete(records, rec.Key)
			delete(position, rec.Key)
			continue
		}
		records[rec.Key] = spec
		position[rec.Key] = n
		n++
	}
	if err := scanner.Err(); err != nil {
		return nil, nil, err
	}

	order := make([]string, 0, len(records))
	for key := range records {
		order = append(order, key)
	}
	slices.SortFunc(order, func(a, b string) int { return position[a] - position[b] })
	return order, records, nil
}

func allValidTokens(list []string) bool {
	for _, v := range list {
		if !validToken(v) {
			return false
		}
	}
	return true
}

// compact replaces the file with the loaded entries, oldest first, and keeps it open for
// appending. Renaming also replaces a file this user cannot read. The caller holds x.mu.
func (x *varyIndex) compact() error {
	tmp, err := os.CreateTemp(filepath.Dir(x.path), filepath.Base(x.path)+".tmp-*")
	if err != nil {
		return err
	}
	w := bufio.NewWriter(tmp)
	enc := json.NewEncoder(w)
	for _, key := range x.order {
		spec, ok := x.entries[key]
		if !ok {
			continue
		}
		if err = enc.Encode(varyRecord{Key: key, Headers: spec.Headers, Cookies: spec.Cookies}); err != nil {
			break
		}
	}
	if err == nil {
		err = w.Flush()
	}
	if err == nil {
		err = os.Rename(tmp.Name(), x.path)
	}
	if err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		return err
	}
	x.file = tmp
	x.order = nil
	return nil
}

// record appends one spec. The caller holds x.mu.
func (x *varyIndex) record(base string, spec varySpec) {
	if x.path == "" {
		return
	}
	if x.file != nil && !x.ownsPath() {
		// During a reload the outgoing instance can still learn a spec and put its own
		// file in place. Write everything known here again instead of appending to a
		// file nobody will read.
		_ = x.file.Close()
		x.file = nil
		x.order = make([]string, 0, len(x.entries))
		for key := range x.entries {
			if key != base {
				x.order = append(x.order, key)
			}
		}
	}
	var err error
	if x.file == nil {
		err = x.compact()
	}
	var line []byte
	if err == nil {
		line, err = json.Marshal(varyRecord{Key: base, Headers: spec.Headers, Cookies: spec.Cookies})
	}
	if err == nil {
		_, err = x.file.Write(append(line, '\n'))
	}
	if err != nil {
		x.logger.Warn("Vary index is not persistent", zap.String("path", x.path), zap.Error(err))
		x.stopPersisting()
	}
}

// ownsPath reports whether path is still the file this instance appends to.
func (x *varyIndex) ownsPath() bool {
	mine, err := x.file.Stat()
	if err != nil {
		return false
	}
	current, err := os.Stat(x.path)
	return err == nil && os.SameFile(mine, current)
}

// stopPersisting leaves an in-memory index. The caller holds x.mu.
func (x *varyIndex) stopPersisting() {
	if x.file != nil {
		_ = x.file.Close()
		x.file = nil
	}
	x.path = ""
	x.order = nil
}

// close stops persisting; lookups keep working for requests still in flight.
func (x *varyIndex) close() {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.stopPersisting()
}
