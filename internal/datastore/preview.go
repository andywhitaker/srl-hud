package datastore

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"srl-hud/internal/model"
)

const (
	maxPreviewLines     = 28
	maxPreviewScalarLen = 72
)

// formatObjectPreview deterministically renders any SR Linux JSON_IETF object as clean,
// SR Linux-style indented config preview lines:
//   - 2-space indentation
//   - lexicographically sorted keys (with YANG module prefixes like "srl_nokia-*:" stripped)
//   - module prefixes stripped from identityref values
//   - compact inline arrays for scalar leaf-lists (e.g. "import-policy [ IMPORT-SPINE ]")
//   - clean recursive formatting for nested containers and child lists
//   - capped at maxPreviewLines (~28 lines) with a "... (+N more lines)" trailer when truncated
//
// Any key names passed via skipKeys (e.g. the primary list key already displayed in the
// candidate header) are omitted from the top-level object.
func formatObjectPreview(obj map[string]any, skipKeys ...string) []string {
	if len(obj) == 0 {
		return nil
	}
	skip := make(map[string]bool, len(skipKeys))
	for _, k := range skipKeys {
		k = stripModulePrefix(strings.TrimSpace(k))
		if k != "" {
			skip[k] = true
		}
	}

	var lines []string
	appendObjectPreviewLines(&lines, obj, 0, skip)
	return capPreviewLines(lines)
}

type previewEntry struct {
	cleanKey string
	rawKey   string
	val      any
}

func appendObjectPreviewLines(lines *[]string, obj map[string]any, indent int, skip map[string]bool) {
	if len(obj) == 0 {
		return
	}
	entries := make([]previewEntry, 0, len(obj))
	for rawKey, val := range obj {
		if val == nil {
			continue
		}
		cleanKey := stripModulePrefix(rawKey)
		if cleanKey == "" || skip[cleanKey] {
			continue
		}
		entries = append(entries, previewEntry{
			cleanKey: cleanKey,
			rawKey:   rawKey,
			val:      val,
		})
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].cleanKey != entries[j].cleanKey {
			return entries[i].cleanKey < entries[j].cleanKey
		}
		return entries[i].rawKey < entries[j].rawKey
	})

	pad := strings.Repeat("  ", indent)
	for _, e := range entries {
		switch v := e.val.(type) {
		case map[string]any:
			*lines = append(*lines, pad+e.cleanKey)
			if len(v) > 0 {
				appendObjectPreviewLines(lines, v, indent+1, nil)
			}

		case []any:
			if len(v) == 0 {
				continue
			}
			if scalarItems, ok := formatScalarSlice(v); ok {
				*lines = append(*lines, fmt.Sprintf("%s%s [ %s ]", pad, e.cleanKey, strings.Join(scalarItems, " ")))
				continue
			}
			for _, item := range v {
				switch im := item.(type) {
				case map[string]any:
					keyLeaf, keyVal := detectListItemKey(e.cleanKey, im)
					if keyLeaf != "" && keyVal != "" {
						*lines = append(*lines, fmt.Sprintf("%s%s %s", pad, e.cleanKey, formatPreviewScalar(keyVal)))
						appendObjectPreviewLines(lines, im, indent+1, map[string]bool{keyLeaf: true})
					} else {
						*lines = append(*lines, pad+e.cleanKey)
						appendObjectPreviewLines(lines, im, indent+1, nil)
					}
				default:
					if s := formatPreviewValue(im); s != "" {
						*lines = append(*lines, fmt.Sprintf("%s%s %s", pad, e.cleanKey, s))
					}
				}
			}

		default:
			if s := formatPreviewValue(v); s != "" {
				*lines = append(*lines, fmt.Sprintf("%s%s %s", pad, e.cleanKey, s))
			}
		}
	}
}

func formatScalarSlice(items []any) ([]string, bool) {
	out := make([]string, 0, len(items))
	for _, item := range items {
		switch item.(type) {
		case map[string]any, []any:
			return nil, false
		case nil:
			continue
		default:
			s := formatPreviewValue(item)
			if s != "" {
				out = append(out, s)
			}
		}
	}
	if len(out) == 0 {
		return nil, false
	}
	return out, true
}

func detectListItemKey(listName string, item map[string]any) (string, string) {
	if pk, ok := model.DefaultListPrimaryKey(listName); ok {
		if val := jsonString(item, pk); val != "" {
			return pk, val
		}
	}
	for _, candidate := range []string{
		"name",
		"afi-safi-name",
		"group-name",
		"peer-address",
		"sequence-id",
		"ip-prefix",
		"prefix",
		"index",
		"id",
		"address",
		"area-id",
	} {
		if val := jsonString(item, candidate); val != "" {
			return candidate, val
		}
	}
	return "", ""
}

func formatPreviewValue(v any) string {
	switch val := v.(type) {
	case nil:
		return ""
	case string:
		return formatPreviewScalar(val)
	case bool:
		return strconv.FormatBool(val)
	case float64:
		if val == float64(int64(val)) {
			return strconv.FormatInt(int64(val), 10)
		}
		return strconv.FormatFloat(val, 'f', -1, 64)
	case int:
		return strconv.Itoa(val)
	case int64:
		return strconv.FormatInt(val, 10)
	case uint64:
		return strconv.FormatUint(val, 10)
	case float32:
		return strconv.FormatFloat(float64(val), 'f', -1, 32)
	default:
		return formatPreviewScalar(fmt.Sprintf("%v", val))
	}
}

func formatPreviewScalar(s string) string {
	s = stripModulePrefix(s)
	if strings.ContainsAny(s, "\r\n") {
		firstLine := ""
		for _, line := range strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed != "" {
				firstLine = trimmed
				break
			}
		}
		if firstLine == "" {
			return ""
		}
		s = firstLine + "..."
	}
	if len(s) > maxPreviewScalarLen {
		s = s[:maxPreviewScalarLen-3] + "..."
	}
	if s == "" {
		return ""
	}
	if strings.ContainsAny(s, " \t\"") {
		return strconv.Quote(s)
	}
	return s
}

func capPreviewLines(lines []string) []string {
	if len(lines) <= maxPreviewLines {
		return lines
	}
	keep := maxPreviewLines - 1
	remaining := len(lines) - keep
	out := make([]string, maxPreviewLines)
	copy(out[:keep], lines[:keep])
	out[keep] = fmt.Sprintf("... (+%d more lines)", remaining)
	return out
}
