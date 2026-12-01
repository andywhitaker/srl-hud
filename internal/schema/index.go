package schema

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"srl-hud/internal/model"
)

// Compile-time assertion that *Index implements model.SchemaIndex.
var _ model.SchemaIndex = (*Index)(nil)

// Options configures how LoadOrBuild discovers, parses, and caches SR Linux YANG schemas.
type Options struct {
	// ModelDirs lists root directories to walk recursively for .yang files.
	// Missing directories are skipped cleanly without error.
	// When empty, DefaultModelDirs() is used.
	ModelDirs []string

	// CachePath is the file path for gob-encoded disk caching of the compiled index.
	// When non-empty and ForceRebuild is false, LoadOrBuild loads from this cache if
	// the YANG file fingerprint matches; on a miss it writes the cache best-effort.
	CachePath string

	// ForceRebuild bypasses any existing disk cache and re-parses all YANG files.
	ForceRebuild bool
}

// Index is an immutable, concurrency-safe compiled SR Linux YANG schema index
// implementing model.SchemaIndex.
type Index struct {
	nodes        map[string]*model.SchemaNode
	rootChildren []string
	stats        model.SchemaStats
}

// DefaultModelDirs returns the standard on-box SR Linux YANG model search directories.
// Missing directories (such as /etc/opt/srlinux/models when no custom NDK models are
// installed) are skipped cleanly by LoadOrBuild.
func DefaultModelDirs() []string {
	return []string{
		"/opt/srlinux/models/srl_nokia/models",
		"/opt/srlinux/models/ietf",
		"/opt/srlinux/models/iana",
		"/etc/opt/srlinux/models",
	}
}

// DefaultCachePath returns the preferred writable disk cache path for the compiled
// schema index: /var/cache/srl-hud/schema.gob if writable, else ~/.cache/srl-hud/schema.gob
// (or os.UserCacheDir()), else <os.TempDir()>/srl-hud/schema.gob.
func DefaultCachePath() string {
	const systemCacheDir = "/var/cache/srl-hud"
	if isDirWritable(systemCacheDir) {
		return filepath.Join(systemCacheDir, "schema.gob")
	}

	if userCache, err := os.UserCacheDir(); err == nil && userCache != "" {
		dir := filepath.Join(userCache, "srl-hud")
		if isDirWritable(dir) {
			return filepath.Join(dir, "schema.gob")
		}
	}

	if home, err := os.UserHomeDir(); err == nil && home != "" {
		dir := filepath.Join(home, ".cache", "srl-hud")
		if isDirWritable(dir) {
			return filepath.Join(dir, "schema.gob")
		}
	}

	return filepath.Join(os.TempDir(), "srl-hud", "schema.gob")
}

// LoadOrBuild returns a compiled YANG schema Index for opts.ModelDirs.
//
// It computes a fast SHA-256 fingerprint over all .yang files discovered recursively
// across opts.ModelDirs (sorted path + size + mtime). If opts.CachePath exists with a
// matching fingerprint and !opts.ForceRebuild, the index is loaded from the gob cache.
// Otherwise all YANG models are parsed with goyang, normalized, and saved to opts.CachePath
// (best-effort if the cache path is not writable).
func LoadOrBuild(opts Options) (*Index, error) {
	start := time.Now()

	dirs := opts.ModelDirs
	if len(dirs) == 0 {
		dirs = DefaultModelDirs()
	}

	discovered, existingDirs, searchDirs, err := discoverYANGFiles(dirs)
	if err != nil {
		return nil, err
	}
	if len(discovered) == 0 {
		return nil, fmt.Errorf("no .yang files found in model directories %v", dirs)
	}

	fingerprint := computeFingerprint(discovered)

	if opts.CachePath != "" && !opts.ForceRebuild {
		if payload, ok := loadCache(opts.CachePath, fingerprint); ok {
			nodes := make(map[string]*model.SchemaNode, len(payload.Nodes))
			for i := range payload.Nodes {
				nodes[payload.Nodes[i].Path] = &payload.Nodes[i]
			}
			stats := payload.Stats
			stats.LoadDuration = time.Since(start)
			if len(stats.SourceDirs) == 0 {
				stats.SourceDirs = existingDirs
			}
			return &Index{
				nodes:        nodes,
				rootChildren: payload.RootChild,
				stats:        stats,
			}, nil
		}
	}

	idx, err := buildIndex(discovered, existingDirs, searchDirs, start)
	if err != nil {
		return nil, err
	}

	if opts.CachePath != "" {
		flatNodes := make([]model.SchemaNode, 0, len(idx.nodes))
		for _, n := range idx.nodes {
			if n != nil {
				flatNodes = append(flatNodes, *n)
			}
		}
		payload := &cachePayload{
			Version:     cacheFormatVersion,
			Fingerprint: fingerprint,
			Nodes:       flatNodes,
			RootChild:   idx.rootChildren,
			Stats:       idx.stats,
		}
		// Best-effort cache write; ignore read-only / permission failures.
		_ = saveCache(opts.CachePath, payload)
	}

	return idx, nil
}

// Lookup retrieves the SchemaNode at the given YANG path (normalized automatically).
func (idx *Index) Lookup(path string) (*model.SchemaNode, bool) {
	if idx == nil || len(idx.nodes) == 0 {
		return nil, false
	}
	norm := model.NormalizePath(path)
	node, ok := idx.nodes[norm]
	return node, ok
}

// Children returns the direct child SchemaNodes under the given normalized YANG path
// in deterministic lexicographical order. Passing "/" or "" returns top-level nodes.
func (idx *Index) Children(path string) []*model.SchemaNode {
	if idx == nil || len(idx.nodes) == 0 {
		return nil
	}
	norm := model.NormalizePath(path)

	var childPaths []string
	if norm == "/" {
		childPaths = idx.rootChildren
	} else {
		parent, ok := idx.nodes[norm]
		if !ok || len(parent.Children) == 0 {
			return nil
		}
		childPaths = parent.Children
	}

	out := make([]*model.SchemaNode, 0, len(childPaths))
	for _, cp := range childPaths {
		if child, ok := idx.nodes[cp]; ok {
			out = append(out, child)
		}
	}
	return out
}

// ResolveLeafRef returns the target SchemaNode referenced by node.LeafRefTarget.
func (idx *Index) ResolveLeafRef(node *model.SchemaNode) (*model.SchemaNode, bool) {
	if idx == nil || node == nil || node.LeafRefTarget == "" {
		return nil, false
	}
	return idx.Lookup(node.LeafRefTarget)
}

// Search performs fast local fuzzy/substring search across all indexed YANG paths,
// names, and descriptions, returning up to limit best-matching SchemaNodes.
func (idx *Index) Search(query string, limit int) []*model.SchemaNode {
	if idx == nil || len(idx.nodes) == 0 {
		return nil
	}
	if limit <= 0 {
		limit = 25
	}
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		children := idx.Children("/")
		if len(children) > limit {
			children = children[:limit]
		}
		return children
	}

	terms := strings.Fields(q)
	type scored struct {
		node  *model.SchemaNode
		score int
	}
	var matches []scored

	for _, n := range idx.nodes {
		if n == nil || n.Path == "" {
			continue
		}
		lowerName := strings.ToLower(n.Name)
		lowerPath := strings.ToLower(n.Path)
		lowerDesc := strings.ToLower(n.Description)

		score := 0
		matchedAll := true
		for _, term := range terms {
			switch {
			case lowerName == term:
				score += 1000
			case strings.HasPrefix(lowerName, term):
				score += 500
			case strings.Contains(lowerName, term):
				score += 320
			case strings.Contains(lowerPath, term):
				score += 220
			case strings.Contains(lowerDesc, term):
				score += 60
			case len(terms) == 1 && isSubsequence(term, lowerName):
				score += 140
			case len(terms) == 1 && isSubsequence(term, lowerPath):
				score += 80
			default:
				matchedAll = false
			}
			if !matchedAll {
				break
			}
		}
		if !matchedAll {
			continue
		}
		// Exact full-query bonus and gentle preference for shallower paths & containers/lists/leaves.
		if lowerPath == q || strings.HasSuffix(lowerPath, "/"+q) {
			score += 600
		}
		depth := strings.Count(n.Path, "/")
		score -= depth * 6
		matches = append(matches, scored{node: n, score: score})
	}

	sort.Slice(matches, func(i, j int) bool {
		if matches[i].score != matches[j].score {
			return matches[i].score > matches[j].score
		}
		if len(matches[i].node.Path) != len(matches[j].node.Path) {
			return len(matches[i].node.Path) < len(matches[j].node.Path)
		}
		return matches[i].node.Path < matches[j].node.Path
	})

	if len(matches) > limit {
		matches = matches[:limit]
	}
	out := make([]*model.SchemaNode, len(matches))
	for i, m := range matches {
		out[i] = m.node
	}
	return out
}

func isSubsequence(needle, haystack string) bool {
	if len(needle) == 0 || len(needle) > len(haystack) {
		return false
	}
	ni := 0
	for hi := 0; hi < len(haystack) && ni < len(needle); hi++ {
		if haystack[hi] == needle[ni] {
			ni++
		}
	}
	return ni == len(needle)
}

// Stats returns summary metadata about the indexed YANG schema.
func (idx *Index) Stats() model.SchemaStats {
	if idx == nil {
		return model.SchemaStats{}
	}
	s := idx.stats
	if len(idx.stats.SourceDirs) > 0 {
		s.SourceDirs = append([]string(nil), idx.stats.SourceDirs...)
	}
	return s
}

// sortUniqueStrings sorts and deduplicates a string slice in place.
func sortUniqueStrings(in []string) []string {
	if len(in) <= 1 {
		return in
	}
	sort.Strings(in)
	out := in[:1]
	for _, s := range in[1:] {
		if s != out[len(out)-1] {
			out = append(out, s)
		}
	}
	return out
}
