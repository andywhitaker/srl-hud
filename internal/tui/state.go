package tui

import (
	"context"
	"time"

	"srl-hud/internal/model"
)

// contextCache groups all short-lived live datastore query caches used by the 1:Context
// HUD tab so cache invalidation (F5 / post-commit) and full resets (F6 auth swap) are
// managed from a single source of truth.
type contextCache struct {
	interfaces        []model.InterfaceInfo
	ifacesFetchedAt   time.Time
	ifacesLoading     bool
	ifacesErr         error
	policies          []model.RoutingPolicyInfo
	policiesFetchedAt time.Time
	policiesLoading   bool
	policiesErr       error
	prefixSets        map[string]*model.PrefixSetInfo
	prefixSetsLoading map[string]bool
	genericTarget     string
	genericCacheKey   string
	genericItems      []model.LeafRefCandidate
	genericFetchedAt  time.Time
	genericLoading    bool
	genericErr        error

	// Committed-config child presence for running-mode subtle highlight.
	configuredChildrenPath      string
	configuredChildren          map[string]bool
	configuredChildrenLoaded    bool
	configuredChildrenLoading   bool
	configuredChildrenFetchedAt time.Time
}

func newContextCache() contextCache {
	return contextCache{
		prefixSets:        make(map[string]*model.PrefixSetInfo),
		prefixSetsLoading: make(map[string]bool),
	}
}

// invalidate marks all cached entries stale while keeping previously fetched data visible
// (stale-while-revalidate) until fresh gNMI replies arrive.
func (c *contextCache) invalidate() {
	c.ifacesFetchedAt = time.Time{}
	c.policiesFetchedAt = time.Time{}
	c.genericFetchedAt = time.Time{}
	c.configuredChildrenFetchedAt = time.Time{}
	c.configuredChildrenLoaded = false
	c.configuredChildrenLoading = false
	c.prefixSets = make(map[string]*model.PrefixSetInfo)
	c.prefixSetsLoading = make(map[string]bool)
}

// reset wipes all cached items, errors, and timestamps completely (used when switching
// DataProvider instances after interactive F6 authentication).
func (c *contextCache) reset() {
	*c = newContextCache()
}

// watchState groups all realtime gNMI Subscribe stream tracking and Live Dock UI state.
type watchState struct {
	activeWatchTarget model.WatchTarget
	watchSeq          uint64
	watchCancel       context.CancelFunc
	liveInterface     *model.LiveInterfaceState
	liveBGP           *model.LiveBGPState
	liveNI            *model.LiveNetworkInstanceState
	liveOSPF          *model.LiveOSPFState
	liveISIS          *model.LiveISISState
	liveVXLAN         *model.LiveVXLANState
	liveWatchErr      error
	liveWatchSynced   bool
	liveWatchUpdating bool

	// liveDockOpen controls whether the fixed-height bottom Live Telemetry dock is expanded
	// (true) or collapsed to a 1-line live summary strip (false). Toggle with F3 / 'l' / click.
	liveDockOpen   bool
	liveDockScroll int
	liveDockStartY int
}

// clearSnapshots drops all cached live telemetry snapshots and resets the updating flag.
func (w *watchState) clearSnapshots() {
	w.liveInterface = nil
	w.liveBGP = nil
	w.liveNI = nil
	w.liveOSPF = nil
	w.liveISIS = nil
	w.liveVXLAN = nil
	w.liveWatchUpdating = false
}

// xrayState groups all 2:X-Ray inspection state, live value/object fetches, and back history.
type xrayState struct {
	xrayScroll        int
	xrayTarget        *model.ClickedTarget
	xrayNode          *model.SchemaNode
	xrayDatastore     string
	xrayStateValue    string
	xrayStateLoading  bool
	xrayStateErr      error
	xrayPolicy        *model.RoutingPolicyInfo
	xrayPolicyLoading bool
	xrayPrefixSet     *model.PrefixSetInfo
	xrayObjectPath    string
	xrayObjectPreview []string
	xrayObjectLoading bool
	xrayObjectErr     error
	xrayFetchSeq      uint64
	xrayHistory       []xraySnapshot
}

// clearLoadedData clears all async live value, policy, and object-preview fields
// whenever X-Ray navigates to a new target.
func (x *xrayState) clearLoadedData() {
	x.xrayStateValue = ""
	x.xrayStateErr = nil
	x.xrayStateLoading = false
	x.xrayPolicy = nil
	x.xrayPolicyLoading = false
	x.xrayPrefixSet = nil
	x.xrayObjectPath = ""
	x.xrayObjectPreview = nil
	x.xrayObjectLoading = false
	x.xrayObjectErr = nil
}
