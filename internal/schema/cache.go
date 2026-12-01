package schema

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/gob"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"

	"srl-hud/internal/model"
)

// cacheFormatVersion must be bumped whenever the serialized cache structure or
// extraction semantics change so stale caches are transparently rebuilt.
const cacheFormatVersion = "srl-hud-schema-v4"

// fileEntry records metadata for one discovered YANG file used in fingerprinting.
type fileEntry struct {
	Path      string
	Size      int64
	ModTimeNs int64
}

// cachePayload is the gob-encoded on-disk representation of a compiled Index.
// Storing Nodes as a flat value slice instead of a pointer map significantly speeds
// up gob decoding and reduces GC pointer overhead on warm loads.
type cachePayload struct {
	Version     string
	Fingerprint string
	Nodes       []model.SchemaNode
	RootChild   []string
	Stats       model.SchemaStats
}

// computeFingerprint computes a deterministic SHA-256 fingerprint over all discovered
// YANG files (sorted by path, hashing path + size + mtime) and the cache format version.
func computeFingerprint(files []fileEntry) string {
	sorted := make([]fileEntry, len(files))
	copy(sorted, files)
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].Path < sorted[j].Path
	})

	h := sha256.New()
	h.Write([]byte(cacheFormatVersion))
	h.Write([]byte{'\n'})
	for _, f := range sorted {
		h.Write([]byte(f.Path))
		h.Write([]byte{0})
		h.Write([]byte(strconv.FormatInt(f.Size, 10)))
		h.Write([]byte{0})
		h.Write([]byte(strconv.FormatInt(f.ModTimeNs, 10)))
		h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// loadCache attempts to read and validate a gob-encoded schema cache from path.
// It returns (nil, false) on any miss, read error, corruption, or fingerprint mismatch.
func loadCache(path, expectedFingerprint string) (*cachePayload, bool) {
	if path == "" || expectedFingerprint == "" {
		return nil, false
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}

	var payload cachePayload
	dec := gob.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(&payload); err != nil {
		return nil, false
	}
	if payload.Version != cacheFormatVersion || payload.Fingerprint != expectedFingerprint {
		return nil, false
	}
	if len(payload.Nodes) == 0 {
		return nil, false
	}
	return &payload, true
}

// saveCache atomically writes the compiled schema cache to path using a temp file + rename.
// Callers treat errors as best-effort (e.g. when running on a read-only filesystem).
func saveCache(path string, payload *cachePayload) error {
	if path == "" || payload == nil {
		return nil
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create cache dir %s: %w", dir, err)
	}

	tmp, err := os.CreateTemp(dir, ".schema-*.gob.tmp")
	if err != nil {
		return fmt.Errorf("create temp cache file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	bw := bufio.NewWriterSize(tmp, 256*1024)
	enc := gob.NewEncoder(bw)
	if err := enc.Encode(payload); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("encode schema cache: %w", err)
	}
	if err := bw.Flush(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("flush schema cache: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp cache file: %w", err)
	}
	if err := os.Chmod(tmpPath, 0o644); err != nil {
		// Non-fatal on filesystems that restrict chmod.
		_ = err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("rename cache file: %w", err)
	}
	cleanup = false
	return nil
}

// isDirWritable reports whether dir (or its nearest existing parent) can be written to.
func isDirWritable(dir string) bool {
	if info, err := os.Stat(dir); err == nil && info.IsDir() {
		f, err := os.CreateTemp(dir, ".srl-hud-probe-*")
		if err != nil {
			return false
		}
		name := f.Name()
		_ = f.Close()
		_ = os.Remove(name)
		return true
	}
	parent := filepath.Dir(dir)
	if parent == dir {
		return false
	}
	info, err := os.Stat(parent)
	if err != nil || !info.IsDir() {
		return false
	}
	f, err := os.CreateTemp(parent, ".srl-hud-probe-*")
	if err != nil {
		return false
	}
	name := f.Name()
	_ = f.Close()
	_ = os.Remove(name)
	return true
}
