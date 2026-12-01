package schema

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/openconfig/goyang/pkg/yang"

	"srl-hud/internal/model"
)

// discoverYANGFiles recursively walks modelDirs, skipping missing directories cleanly.
// It returns:
//   - files: sorted list of all discovered .yang file metadata entries
//   - existingDirs: cleaned subset of modelDirs that exist
//   - searchDirs: sorted list of all directories containing (or under) modelDirs for yang.AddPath
func discoverYANGFiles(modelDirs []string) (files []fileEntry, existingDirs []string, searchDirs []string, err error) {
	seenFiles := make(map[string]bool)
	seenDirs := make(map[string]bool)

	for _, rawDir := range modelDirs {
		dir := strings.TrimSpace(rawDir)
		if dir == "" {
			continue
		}
		dir = filepath.Clean(dir)
		info, statErr := os.Stat(dir)
		if statErr != nil {
			if os.IsNotExist(statErr) {
				continue
			}
			// Skip unreadable optional directories without aborting.
			continue
		}
		if !info.IsDir() {
			continue
		}
		existingDirs = append(existingDirs, dir)

		walkErr := filepath.WalkDir(dir, func(path string, d fs.DirEntry, wErr error) error {
			if wErr != nil {
				return nil
			}
			if d.IsDir() {
				if !seenDirs[path] {
					seenDirs[path] = true
					searchDirs = append(searchDirs, path)
				}
				return nil
			}
			if !strings.HasSuffix(d.Name(), ".yang") {
				return nil
			}
			if seenFiles[path] {
				return nil
			}
			fi, fiErr := d.Info()
			if fiErr != nil {
				return nil
			}
			seenFiles[path] = true
			files = append(files, fileEntry{
				Path:      path,
				Size:      fi.Size(),
				ModTimeNs: fi.ModTime().UnixNano(),
			})
			return nil
		})
		if walkErr != nil {
			return nil, nil, nil, fmt.Errorf("walk model dir %s: %w", dir, walkErr)
		}
	}

	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	sort.Strings(searchDirs)
	return files, existingDirs, searchDirs, nil
}

func addSiblingOpenConfigSearchDirs(existingDirs []string, seenDirs map[string]bool, searchDirs *[]string) {
	candidates := make(map[string]bool)
	for _, dir := range existingDirs {
		// e.g. /opt/srlinux/models/srl_nokia/models -> /opt/srlinux/models/openconfig
		p1 := filepath.Dir(dir)
		p2 := filepath.Dir(p1)
		candidates[filepath.Join(p1, "openconfig")] = true
		candidates[filepath.Join(p2, "openconfig")] = true
	}
	for ocDir := range candidates {
		info, err := os.Stat(ocDir)
		if err != nil || !info.IsDir() {
			continue
		}
		_ = filepath.WalkDir(ocDir, func(path string, d fs.DirEntry, wErr error) error {
			if wErr == nil && d.IsDir() && !seenDirs[path] {
				seenDirs[path] = true
				*searchDirs = append(*searchDirs, path)
			}
			return nil
		})
	}
}

// buildIndex parses all relevant YANG modules using goyang, constructs the normalized
// SchemaNode tree, resolves all leafrefs (explicit and semantic SR Linux typedefs),
// and computes schema statistics.
func buildIndex(files []fileEntry, existingDirs, searchDirs []string, start time.Time) (*Index, error) {
	// Only walk sibling openconfig dirs on a cache miss (cold build), not on warm cache loads.
	seenDirs := make(map[string]bool, len(searchDirs))
	for _, d := range searchDirs {
		seenDirs[d] = true
	}
	allSearchDirs := append([]string(nil), searchDirs...)
	addSiblingOpenConfigSearchDirs(existingDirs, seenDirs, &allSearchDirs)
	sort.Strings(allSearchDirs)

	ms := yang.NewModules()
	ms.ParseOptions.IgnoreSubmoduleCircularDependencies = true
	ms.AddPath(allSearchDirs...)

	// Determine whether primary (non-ietf/non-iana/non-tools) modules exist.
	// When SR Linux or custom modules are present alongside /opt/srlinux/models/ietf and iana,
	// we keep ietf/iana on ms.Path so imports resolve automatically, while avoiding indexing
	// unrelated IETF root trees (such as ietf-system colliding on /system) or srl_nokia-tools-*
	// operational command trees (which collide on /interface, /network-instance, etc.).
	hasPrimary := false
	for _, f := range files {
		base := filepath.Base(f.Path)
		if isToolsModuleFile(base) || isSupportLibraryFile(base) {
			continue
		}
		hasPrimary = true
		break
	}

	var warnings int
	parsedFiles := 0

	for _, f := range files {
		base := filepath.Base(f.Path)
		if isToolsModuleFile(base) {
			continue
		}
		if hasPrimary && isSupportLibraryFile(base) {
			continue
		}

		data, err := os.ReadFile(f.Path)
		if err != nil {
			warnings++
			continue
		}
		// Submodules are loaded automatically by goyang via "include" from ms.Path.
		if isSubmoduleSource(data) {
			continue
		}

		if err := ms.Parse(string(data), f.Path); err != nil {
			// Record non-fatal parse quirks as warnings instead of aborting the whole model set.
			warnings++
			continue
		}
		parsedFiles++
	}

	if parsedFiles == 0 && len(ms.Modules) == 0 {
		return nil, fmt.Errorf("failed to parse any YANG modules from %v", existingDirs)
	}

	processErrs := ms.Process()
	if len(processErrs) > 0 {
		warnings += len(processErrs)
	}

	// Guard against goyang nil-pointer panics in FindGrouping/ToEntry when an optional
	// import or include failed to resolve (leaving Import.Module == nil).
	warnings += pruneUnresolvedImports(ms)

	// Deduplicate ms.Modules by *yang.Module pointer (goyang registers each module under
	// both "<name>" and "<name>@<revision>").
	uniqueMods := collectUniqueModules(ms, hasPrimary)

	// If ms.Process() returned early due to a non-fatal error in one module, goyang skips
	// its Augment/FixChoice pass for ALL modules. Run a safe best-effort Augment/FixChoice
	// pass so all healthy augments (e.g. bgp, isis, ospf) still populate cleanly.
	if len(processErrs) > 0 {
		runBestEffortAugments(ms)
	}

	nodes := make(map[string]*model.SchemaNode, 4096)
	childSets := make(map[string]map[string]bool, 1024)
	rootChildSet := make(map[string]bool)

	var pendingLeaves []pendingLeaf

	indexedModules := 0
	for _, mod := range uniqueMods {
		entry, ok := safeToEntry(mod)
		if !ok || entry == nil {
			warnings++
			continue
		}
		if errs := entry.GetErrors(); len(errs) > 0 {
			warnings += len(errs)
		}
		indexedModules++

		// Walk top-level children of the module.
		walkEntryChildren(entry, "", mod.Name, nodes, childSets, rootChildSet, &pendingLeaves)
	}

	// Finalize sorted Children slices on every container/list node.
	for parentPath, cset := range childSets {
		parent, ok := nodes[parentPath]
		if !ok {
			continue
		}
		children := make([]string, 0, len(cset))
		for cp := range cset {
			children = append(children, cp)
		}
		sort.Strings(children)
		parent.Children = children
	}

	rootChildren := make([]string, 0, len(rootChildSet))
	for rp := range rootChildSet {
		rootChildren = append(rootChildren, rp)
	}
	sort.Strings(rootChildren)

	// Post-pass: resolve semantic SR Linux reference typedefs (e.g. network-instance-subintf-name
	// and subinterface-all) AND populate YANG identityref allowed values across all loaded modules.
	idDerived := buildIdentityDerivationMap(ms)
	for _, pl := range pendingLeaves {
		if len(pl.node.Enums) == 0 && pl.yangType != nil {
			if idVals := extractIdentityRefValues(pl.yangType, idDerived); len(idVals) > 0 {
				pl.node.Enums = idVals
			}
		}
		if pl.node.LeafRefTarget != "" {
			continue
		}
		if target := inferSemanticLeafRef(pl.node.Path, pl.declaredType, pl.yangType, nodes); target != "" {
			pl.node.LeafRefTarget = target
		}
	}

	// Compute summary statistics.
	stats := model.SchemaStats{
		TotalNodes:   len(nodes),
		Modules:      indexedModules,
		SourceDirs:   existingDirs,
		LoadDuration: time.Since(start),
		Warnings:     warnings,
	}
	for _, n := range nodes {
		switch n.Kind {
		case model.NodeKindList:
			stats.Lists++
		case model.NodeKindLeaf, model.NodeKindLeafList:
			stats.Leaves++
		}
		if n.LeafRefTarget != "" {
			stats.LeafRefs++
		}
	}

	return &Index{
		nodes:        nodes,
		rootChildren: rootChildren,
		stats:        stats,
	}, nil
}

type pendingLeaf struct {
	node         *model.SchemaNode
	declaredType string
	yangType     *yang.YangType
}

// walkEntryChildren traverses entry.Dir, transparently flattening YANG choice/case
// nodes per RFC 7950 so instance data paths match SR Linux CLI and gNMI paths.
func walkEntryChildren(
	parent *yang.Entry,
	parentPath string,
	fallbackMod string,
	nodes map[string]*model.SchemaNode,
	childSets map[string]map[string]bool,
	rootChildSet map[string]bool,
	pendingLeaves *[]pendingLeaf,
) {
	if parent == nil || len(parent.Dir) == 0 {
		return
	}

	// Deterministic traversal order.
	names := make([]string, 0, len(parent.Dir))
	for name := range parent.Dir {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		e := parent.Dir[name]
		if e == nil {
			continue
		}
		// Skip RPCs, actions, and notifications — not datastore schema nodes.
		if e.RPC != nil || e.Kind == yang.NotificationEntry || e.Kind == yang.AnyDataEntry || e.Kind == yang.AnyXMLEntry {
			continue
		}

		// Choice and case nodes do not appear in data paths; flatten their children
		// directly under parentPath.
		if e.IsChoice() || e.IsCase() {
			walkEntryChildren(e, parentPath, fallbackMod, nodes, childSets, rootChildSet, pendingLeaves)
			continue
		}

		var nodePath string
		if parentPath == "" {
			nodePath = "/" + e.Name
		} else {
			nodePath = parentPath + "/" + e.Name
		}

		sn, declaredType := convertEntry(e, nodePath, fallbackMod)
		if sn == nil {
			continue
		}

		if existing, exists := nodes[nodePath]; !exists {
			nodes[nodePath] = sn
		} else {
			mergeSchemaNode(existing, sn)
			sn = existing
		}

		if parentPath == "" {
			rootChildSet[nodePath] = true
		} else {
			cset := childSets[parentPath]
			if cset == nil {
				cset = make(map[string]bool)
				childSets[parentPath] = cset
			}
			cset[nodePath] = true
		}

		if sn.IsLeaf() {
			*pendingLeaves = append(*pendingLeaves, pendingLeaf{
				node:         sn,
				declaredType: declaredType,
				yangType:     e.Type,
			})
		}

		if len(e.Dir) > 0 {
			walkEntryChildren(e, nodePath, sn.Module, nodes, childSets, rootChildSet, pendingLeaves)
		}
	}
}

// convertEntry converts a single goyang Entry into a model.SchemaNode plus its
// declared YANG type name (if any).
func convertEntry(e *yang.Entry, nodePath, fallbackMod string) (*model.SchemaNode, string) {
	kind, ok := mapEntryKind(e)
	if !ok {
		return nil, ""
	}

	modName := resolveEntryModule(e, fallbackMod)

	sn := &model.SchemaNode{
		Path:        nodePath,
		Name:        e.Name,
		Module:      modName,
		Kind:        kind,
		Description: strings.TrimSpace(e.Description),
		Config:      !e.ReadOnly(),
		Mandatory:   e.Mandatory.Value(),
	}

	// Keys for list nodes.
	if e.IsList() && strings.TrimSpace(e.Key) != "" {
		sn.Keys = strings.Fields(e.Key)
	}

	// Default value(s).
	if def, ok := e.SingleDefaultValue(); ok {
		sn.Default = def
	} else if defs := e.DefaultValues(); len(defs) > 0 {
		sn.Default = strings.Join(defs, ", ")
	} else if e.Type != nil && e.Type.HasDefault && e.Type.Default != "" {
		sn.Default = e.Type.Default
	}

	// Units.
	if e.Units != "" {
		sn.Units = e.Units
	} else if e.Type != nil && e.Type.Units != "" {
		sn.Units = e.Type.Units
	}

	// AST metadata: presence, must, when, declared type name.
	declaredType := extractASTMetadata(e, sn)

	// Type details for leaf / leaf-list nodes.
	if e.Type != nil {
		sn.DataType = resolveDataTypeName(declaredType, e.Type)
		sn.Enums = extractEnums(e.Type)
		sn.Range = extractRange(e.Type)
		sn.Patterns = extractPatterns(e.Type)

		if rawRef := extractLeafRefRawPath(e.Type); rawRef != "" {
			sn.LeafRefRawPath = rawRef
			sn.LeafRefTarget = resolveLeafRefPath(nodePath, rawRef)
		}
	}

	return sn, declaredType
}

// mergeSchemaNode enriches an existing node if a second module contributed metadata
// for the same normalized path without clobbering existing fields.
func mergeSchemaNode(dst, src *model.SchemaNode) {
	if dst.Description == "" && src.Description != "" {
		dst.Description = src.Description
	}
	if dst.DataType == "" && src.DataType != "" {
		dst.DataType = src.DataType
	}
	if len(dst.Keys) == 0 && len(src.Keys) > 0 {
		dst.Keys = src.Keys
	}
	if dst.LeafRefTarget == "" && src.LeafRefTarget != "" {
		dst.LeafRefTarget = src.LeafRefTarget
		dst.LeafRefRawPath = src.LeafRefRawPath
	}
	if dst.Presence == "" && src.Presence != "" {
		dst.Presence = src.Presence
	}
	if len(src.Must) > 0 {
		dst.Must = appendUnique(dst.Must, src.Must...)
	}
	if len(src.When) > 0 {
		dst.When = appendUnique(dst.When, src.When...)
	}
}

func mapEntryKind(e *yang.Entry) (model.NodeKind, bool) {
	switch {
	case e.IsList():
		return model.NodeKindList, true
	case e.IsContainer():
		return model.NodeKindContainer, true
	case e.IsLeafList():
		return model.NodeKindLeafList, true
	case e.IsLeaf():
		return model.NodeKindLeaf, true
	case e.IsChoice():
		return model.NodeKindChoice, true
	case e.IsCase():
		return model.NodeKindCase, true
	default:
		return "", false
	}
}

func resolveEntryModule(e *yang.Entry, fallback string) string {
	if e.Node != nil {
		if root := yang.RootNode(e.Node); root != nil && root.Name != "" {
			return root.Name
		}
	}
	if mod, err := e.InstantiatingModule(); err == nil && mod != "" {
		return mod
	}
	return fallback
}

// extractASTMetadata extracts presence, must, when, and declared type name from e.Node
// and e.GetWhenXPath().
func extractASTMetadata(e *yang.Entry, sn *model.SchemaNode) (declaredType string) {
	if whenExpr, ok := e.GetWhenXPath(); ok {
		if w := normalizeWhitespace(whenExpr); w != "" {
			sn.When = appendUnique(sn.When, w)
		}
	}

	if e.Node == nil {
		return ""
	}

	addMusts := func(musts []*yang.Must) {
		for _, m := range musts {
			if m != nil {
				if expr := normalizeWhitespace(m.Name); expr != "" {
					sn.Must = appendUnique(sn.Must, expr)
				}
			}
		}
	}
	addWhen := func(v *yang.Value) {
		if v != nil {
			if expr := normalizeWhitespace(v.Name); expr != "" {
				sn.When = appendUnique(sn.When, expr)
			}
		}
	}

	switch n := e.Node.(type) {
	case *yang.Container:
		if n.Presence != nil {
			sn.Presence = strings.TrimSpace(n.Presence.Name)
		}
		addMusts(n.Must)
		addWhen(n.When)
	case *yang.List:
		addMusts(n.Must)
		addWhen(n.When)
	case *yang.Leaf:
		addMusts(n.Must)
		addWhen(n.When)
		if sn.Units == "" && n.Units != nil {
			sn.Units = strings.TrimSpace(n.Units.Name)
		}
		if n.Type != nil {
			declaredType = strings.TrimSpace(n.Type.Name)
		}
	case *yang.LeafList:
		addMusts(n.Must)
		addWhen(n.When)
		if sn.Units == "" && n.Units != nil {
			sn.Units = strings.TrimSpace(n.Units.Name)
		}
		if n.Type != nil {
			declaredType = strings.TrimSpace(n.Type.Name)
		}
	}
	return declaredType
}

// resolveDataTypeName produces a concise, human-readable YANG type name.
func resolveDataTypeName(declaredType string, t *yang.YangType) string {
	if t == nil {
		return declaredType
	}
	// Preserve prefixed typedef names (e.g. "srl_nokia-comm:ip-prefix") when declared.
	if declaredType != "" && strings.Contains(declaredType, ":") {
		return declaredType
	}
	if t.Kind == yang.Yleafref {
		if declaredType != "" && declaredType != "leafref" {
			return declaredType
		}
		return "leafref"
	}
	if t.Kind == yang.Yidentityref && t.IdentityBase != nil && t.IdentityBase.Name != "" {
		if declaredType != "" && declaredType != "identityref" {
			return declaredType
		}
		return "identityref (" + t.IdentityBase.Name + ")"
	}
	if declaredType != "" {
		return declaredType
	}
	if t.Name != "" {
		return t.Name
	}
	return t.Kind.String()
}

// extractEnums collects allowed enumeration or bit identifiers from a YangType
// (recursing into union members).
func extractEnums(t *yang.YangType) []string {
	var out []string
	seen := make(map[string]bool)
	var walk func(cur *yang.YangType, visited map[*yang.YangType]bool)
	walk = func(cur *yang.YangType, visited map[*yang.YangType]bool) {
		if cur == nil || visited[cur] {
			return
		}
		visited[cur] = true

		if cur.Enum != nil {
			// Preserve enum value ordering when available.
			vals := cur.Enum.Values()
			sort.Slice(vals, func(i, j int) bool { return vals[i] < vals[j] })
			for _, v := range vals {
				name := cur.Enum.Name(v)
				if name != "" && !seen[name] {
					seen[name] = true
					out = append(out, name)
				}
			}
		}
		if cur.Kind == yang.Ybool {
			for _, b := range []string{"true", "false"} {
				if !seen[b] {
					seen[b] = true
					out = append(out, b)
				}
			}
		}
		if cur.Bit != nil {
			vals := cur.Bit.Values()
			sort.Slice(vals, func(i, j int) bool { return vals[i] < vals[j] })
			for _, v := range vals {
				name := cur.Bit.Name(v)
				if name != "" && !seen[name] {
					seen[name] = true
					out = append(out, name)
				}
			}
		}
		for _, member := range cur.Type {
			walk(member, visited)
		}
	}
	walk(t, make(map[*yang.YangType]bool))
	return out
}

// buildIdentityDerivationMap indexes all YANG identity base -> derived identity names across
// every loaded module in ms, supporting cross-module and multi-level identity inheritance even
// when goyang's Identity.Values is incomplete due to non-fatal warnings in unrelated modules.
func buildIdentityDerivationMap(ms *yang.Modules) map[string][]string {
	derived := make(map[string]map[string]bool)
	if ms == nil {
		return nil
	}
	seenMods := make(map[*yang.Module]bool)
	addEdge := func(baseName, childName string) {
		baseName = strings.TrimSpace(baseName)
		childName = strings.TrimSpace(childName)
		if idx := strings.LastIndexByte(baseName, ':'); idx >= 0 {
			baseName = baseName[idx+1:]
		}
		if idx := strings.LastIndexByte(childName, ':'); idx >= 0 {
			childName = childName[idx+1:]
		}
		if baseName == "" || childName == "" || baseName == childName {
			return
		}
		if derived[baseName] == nil {
			derived[baseName] = make(map[string]bool)
		}
		derived[baseName][childName] = true
	}

	var collectFromMod func(mod *yang.Module)
	collectFromMod = func(mod *yang.Module) {
		if mod == nil || seenMods[mod] {
			return
		}
		seenMods[mod] = true
		for _, id := range mod.Identities() {
			if id == nil {
				continue
			}
			for _, b := range id.Base {
				if b != nil {
					addEdge(b.Name, id.Name)
				}
			}
			for _, v := range id.Values {
				if v != nil {
					addEdge(id.Name, v.Name)
				}
			}
		}
	}

	for _, mod := range ms.Modules {
		collectFromMod(mod)
	}
	for _, sub := range ms.SubModules {
		collectFromMod(sub)
	}

	out := make(map[string][]string, len(derived))
	for base, children := range derived {
		list := make([]string, 0, len(children))
		for c := range children {
			list = append(list, c)
		}
		sort.Strings(list)
		out[base] = list
	}
	return out
}

// extractIdentityRefValues resolves all valid derived identity names for a YANG identityref
// (traversing typedef chains, union members, goyang Identity.Values, and the module-wide
// identity derivation map).
func extractIdentityRefValues(t *yang.YangType, derived map[string][]string) []string {
	var out []string
	seen := make(map[string]bool)

	var collectDerived func(baseName string, visited map[string]bool)
	collectDerived = func(baseName string, visited map[string]bool) {
		if baseName == "" || visited[baseName] {
			return
		}
		visited[baseName] = true
		for _, child := range derived[baseName] {
			if child == "" {
				continue
			}
			// Prefer concrete leaf identities when an intermediate identity has children,
			// while still collecting leaf values cleanly.
			if len(derived[child]) > 0 {
				collectDerived(child, visited)
				continue
			}
			if !seen[child] {
				seen[child] = true
				out = append(out, child)
			}
		}
	}

	var walkIdentityObj func(id *yang.Identity, isRoot bool, visited map[*yang.Identity]bool)
	walkIdentityObj = func(id *yang.Identity, isRoot bool, visited map[*yang.Identity]bool) {
		if id == nil || visited[id] {
			return
		}
		visited[id] = true
		if len(id.Values) > 0 {
			for _, child := range id.Values {
				walkIdentityObj(child, false, visited)
			}
		} else if !isRoot && id.Name != "" && !seen[id.Name] {
			seen[id.Name] = true
			out = append(out, id.Name)
		}
		if id.Name != "" {
			collectDerived(id.Name, make(map[string]bool))
		}
	}

	var walkType func(cur *yang.YangType, visited map[*yang.YangType]bool)
	walkType = func(cur *yang.YangType, visited map[*yang.YangType]bool) {
		if cur == nil || visited[cur] {
			return
		}
		visited[cur] = true
		if cur.IdentityBase != nil {
			walkIdentityObj(cur.IdentityBase, true, make(map[*yang.Identity]bool))
		}
		if cur.Root != nil && cur.Root != cur {
			walkType(cur.Root, visited)
		}
		for _, member := range cur.Type {
			walkType(member, visited)
		}
	}

	walkType(t, make(map[*yang.YangType]bool))
	sort.Strings(out)
	return out
}

// extractRange formats numeric range or string/binary length constraints from a YangType.
func extractRange(t *yang.YangType) string {
	if t == nil {
		return ""
	}
	var parts []string
	seen := make(map[string]bool)
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s != "" && !seen[s] {
			seen[s] = true
			parts = append(parts, s)
		}
	}

	var walk func(cur *yang.YangType, visited map[*yang.YangType]bool)
	walk = func(cur *yang.YangType, visited map[*yang.YangType]bool) {
		if cur == nil || visited[cur] {
			return
		}
		visited[cur] = true

		if len(cur.Range) > 0 {
			r := cur.Range.String()
			// Omit unbounded "min..max" placeholders.
			if r != "" && r != "min..max" {
				add(r)
			}
		}
		if len(cur.Length) > 0 {
			l := cur.Length.String()
			if l != "" && l != "min..max" {
				add("length " + l)
			}
		}
		for _, member := range cur.Type {
			walk(member, visited)
		}
	}
	walk(t, make(map[*yang.YangType]bool))
	return strings.Join(parts, " | ")
}

// extractPatterns collects XSD/POSIX regex pattern constraints from a YangType
// (recursing into union members).
func extractPatterns(t *yang.YangType) []string {
	var out []string
	seen := make(map[string]bool)
	add := func(p string) {
		if p != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}

	var walk func(cur *yang.YangType, visited map[*yang.YangType]bool)
	walk = func(cur *yang.YangType, visited map[*yang.YangType]bool) {
		if cur == nil || visited[cur] {
			return
		}
		visited[cur] = true
		for _, p := range cur.Pattern {
			add(p)
		}
		for _, p := range cur.POSIXPattern {
			add(p)
		}
		for _, member := range cur.Type {
			walk(member, visited)
		}
	}
	walk(t, make(map[*yang.YangType]bool))
	return out
}

func appendUnique(dst []string, items ...string) []string {
	for _, item := range items {
		found := false
		for _, existing := range dst {
			if existing == item {
				found = true
				break
			}
		}
		if !found {
			dst = append(dst, item)
		}
	}
	return dst
}

// isToolsModuleFile identifies Nokia SR Linux operational tools YANG files
// (e.g. srl_nokia-tools-interfaces.yang) which define a separate CLI tools tree
// that would collide with config/state paths like /interface and /network-instance.
func isToolsModuleFile(base string) bool {
	return strings.HasPrefix(base, "srl_nokia-tools-")
}

// isSupportLibraryFile identifies standard IETF/IANA/YANG library files that should
// be resolved via yang.AddPath on import rather than indexed as top-level SR Linux
// datastore roots when primary modules are present.
func isSupportLibraryFile(base string) bool {
	return strings.HasPrefix(base, "ietf-") ||
		strings.HasPrefix(base, "iana-") ||
		strings.HasPrefix(base, "yang@") ||
		base == "yang.yang"
}

func isSupportLibraryName(name string) bool {
	return strings.HasPrefix(name, "ietf-") ||
		strings.HasPrefix(name, "iana-") ||
		strings.HasPrefix(name, "openconfig-") ||
		name == "yang"
}

// pruneUnresolvedImports removes any Import or Include entries whose resolved Module
// pointer is nil so goyang's FindGrouping/ToEntry does not dereference a typed-nil *yang.Module.
func pruneUnresolvedImports(ms *yang.Modules) int {
	pruned := 0
	cleanMod := func(m *yang.Module) {
		if m == nil {
			return
		}
		if len(m.Import) > 0 {
			kept := m.Import[:0]
			for _, imp := range m.Import {
				if imp != nil && imp.Module != nil {
					kept = append(kept, imp)
				} else {
					pruned++
				}
			}
			m.Import = kept
		}
		if len(m.Include) > 0 {
			kept := m.Include[:0]
			for _, inc := range m.Include {
				if inc != nil && inc.Module != nil {
					kept = append(kept, inc)
				} else {
					pruned++
				}
			}
			m.Include = kept
		}
	}
	for _, m := range ms.Modules {
		cleanMod(m)
	}
	for _, m := range ms.SubModules {
		cleanMod(m)
	}
	return pruned
}

// safeToEntry calls yang.ToEntry with panic recovery so an unexpected goyang AST edge
// case in a single module never crashes the indexer.
func safeToEntry(mod *yang.Module) (entry *yang.Entry, ok bool) {
	defer func() {
		if r := recover(); r != nil {
			entry = nil
			ok = false
		}
	}()
	return yang.ToEntry(mod), true
}

// collectUniqueModules deduplicates ms.Modules by *yang.Module pointer (since goyang
// indexes every module under both "<name>" and "<name>@<revision>"), filters out tools
// and support libraries when primary modules exist, and sorts deterministically by Name.
func collectUniqueModules(ms *yang.Modules, hasPrimary bool) []*yang.Module {
	seen := make(map[*yang.Module]bool, len(ms.Modules))
	out := make([]*yang.Module, 0, len(ms.Modules)/2+1)
	for _, mod := range ms.Modules {
		if mod == nil || seen[mod] {
			continue
		}
		seen[mod] = true
		if strings.HasPrefix(mod.Name, "srl_nokia-tools-") {
			continue
		}
		if hasPrimary && isSupportLibraryName(mod.Name) {
			continue
		}
		out = append(out, mod)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Name < out[j].Name
	})
	return out
}

// runBestEffortAugments mirrors goyang's multi-pass Augment + FixChoice steps when
// ms.Process() exited early on a non-fatal error in an unrelated module.
func runBestEffortAugments(ms *yang.Modules) {
	seen := make(map[*yang.Module]bool, len(ms.Modules)+len(ms.SubModules))
	entries := make([]*yang.Entry, 0, len(ms.Modules))

	addAll := func(m map[string]*yang.Module) {
		for _, mod := range m {
			if mod == nil || seen[mod] {
				continue
			}
			seen[mod] = true
			if e, ok := safeToEntry(mod); ok && e != nil {
				entries = append(entries, e)
			}
		}
	}
	addAll(ms.Modules)
	addAll(ms.SubModules)

	remaining := append([]*yang.Entry(nil), entries...)
	for len(remaining) > 0 {
		processed := 0
		for i := 0; i < len(remaining); {
			p, s := safeAugment(remaining[i])
			processed += p
			if s == 0 {
				remaining[i] = remaining[len(remaining)-1]
				remaining = remaining[:len(remaining)-1]
				continue
			}
			i++
		}
		if processed == 0 {
			break
		}
	}

	for _, e := range entries {
		safeFixChoice(e)
	}
}

func safeAugment(e *yang.Entry) (processed, skipped int) {
	defer func() {
		if r := recover(); r != nil {
			processed = 0
			skipped = 0
		}
	}()
	return e.Augment(false)
}

func safeFixChoice(e *yang.Entry) {
	defer func() {
		_ = recover()
	}()
	e.FixChoice()
}

// isSubmoduleSource checks whether raw YANG source begins with a "submodule" statement
// (skipping leading whitespace and // or /* */ comments).
func isSubmoduleSource(data []byte) bool {
	i := 0
	n := len(data)
	for i < n {
		// Skip whitespace.
		for i < n && (data[i] == ' ' || data[i] == '\t' || data[i] == '\r' || data[i] == '\n') {
			i++
		}
		// Skip line comments.
		if i+1 < n && data[i] == '/' && data[i+1] == '/' {
			i += 2
			for i < n && data[i] != '\n' {
				i++
			}
			continue
		}
		// Skip block comments.
		if i+1 < n && data[i] == '/' && data[i+1] == '*' {
			i += 2
			for i+1 < n && !(data[i] == '*' && data[i+1] == '/') {
				i++
			}
			if i+1 < n {
				i += 2
			}
			continue
		}
		break
	}
	if i >= n {
		return false
	}
	rest := string(data[i:])
	return strings.HasPrefix(rest, "submodule ") || strings.HasPrefix(rest, "submodule\t") || strings.HasPrefix(rest, "submodule\n")
}
