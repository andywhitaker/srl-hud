package datastore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"time"

	"github.com/openconfig/gnmi/proto/gnmi"

	"srl-hud/internal/model"
)

// =============================================================================
// Realtime OSPF Watch
// =============================================================================

type ospfInstState struct {
	name       string
	version    string
	adminState string
	routerID   string
	areas      map[string]map[string]bool // areaID -> interfaceName -> present
	neighbors  map[string]*model.LiveOSPFNeighbor
}

type ospfWatchState struct {
	ni        string
	filter    string
	instances map[string]*ospfInstState
	updatedAt time.Time
}

func newOSPFWatchState(ni, instFilter string) *ospfWatchState {
	return &ospfWatchState{
		ni:        ni,
		filter:    instFilter,
		instances: make(map[string]*ospfInstState),
	}
}

func (s *ospfWatchState) ensureInst(name string) *ospfInstState {
	if name == "" {
		name = "default"
	}
	if inst, ok := s.instances[name]; ok {
		return inst
	}
	inst := &ospfInstState{
		name:      name,
		areas:     make(map[string]map[string]bool),
		neighbors: make(map[string]*model.LiveOSPFNeighbor),
	}
	s.instances[name] = inst
	return inst
}

func (s *ospfWatchState) snapshot() *model.LiveOSPFState {
	out := &model.LiveOSPFState{
		NetworkInstance: s.ni,
		InstanceFilter:  s.filter,
		UpdatedAt:       s.updatedAt,
	}
	names := make([]string, 0, len(s.instances))
	for name := range s.instances {
		if s.filter != "" && name != s.filter {
			continue
		}
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool { return naturalLess(names[i], names[j]) })

	for _, name := range names {
		inst := s.instances[name]
		ifCount := 0
		for _, ifMap := range inst.areas {
			ifCount += len(ifMap)
		}
		nbs := make([]model.LiveOSPFNeighbor, 0, len(inst.neighbors))
		for _, nb := range inst.neighbors {
			nbs = append(nbs, *nb)
		}
		sort.Slice(nbs, func(i, j int) bool {
			if nbs[i].AreaID != nbs[j].AreaID {
				return naturalLess(nbs[i].AreaID, nbs[j].AreaID)
			}
			if nbs[i].InterfaceName != nbs[j].InterfaceName {
				return naturalLess(nbs[i].InterfaceName, nbs[j].InterfaceName)
			}
			return naturalLess(nbs[i].RouterID, nbs[j].RouterID)
		})
		out.Instances = append(out.Instances, model.LiveOSPFInstance{
			Name:           inst.name,
			Version:        inst.version,
			AdminState:     inst.adminState,
			RouterID:       inst.routerID,
			AreaCount:      len(inst.areas),
			InterfaceCount: ifCount,
			Neighbors:      nbs,
		})
	}
	return out
}

func ospfBasePath(ni, instFilter string, tail ...string) *gnmi.Path {
	elems := []*gnmi.PathElem{
		{Name: "network-instance", Key: map[string]string{"name": ni}},
		{Name: "protocols"},
		{Name: "ospf"},
	}
	if instFilter != "" {
		elems = append(elems, &gnmi.PathElem{Name: "instance", Key: map[string]string{"name": instFilter}})
	} else {
		elems = append(elems, &gnmi.PathElem{Name: "instance"})
	}
	for _, seg := range tail {
		elems = append(elems, &gnmi.PathElem{Name: seg})
	}
	return &gnmi.Path{Elem: elems}
}

func (p *GNMIProvider) runOSPFWatch(ctx context.Context, target model.WatchTarget, ch chan model.LiveUpdate) {
	state := newOSPFWatchState(target.NetworkInstance, target.InstanceName)

	snapCtx, cancel := context.WithTimeout(ctx, watchSnapshotTimeout)
	resp, err := p.gnmiGet(snapCtx, []*gnmi.Path{ospfBasePath(target.NetworkInstance, target.InstanceName)}, gnmi.GetRequest_ALL)
	cancel()
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		if isAuthError(err) {
			sendLatest(ch, model.LiveUpdate{Target: target, Err: err})
			return
		}
	} else if resp != nil {
		for _, n := range resp.GetNotification() {
			state.applyNotification(n)
		}
		if state.updatedAt.IsZero() {
			state.updatedAt = time.Now()
		}
		sendLatest(ch, model.LiveUpdate{Target: target, OSPF: state.snapshot(), Synced: false})
	}

	buildReq := func(mode gnmi.SubscriptionMode) *gnmi.SubscribeRequest {
		return &gnmi.SubscribeRequest{
			Request: &gnmi.SubscribeRequest_Subscribe{
				Subscribe: &gnmi.SubscriptionList{
					Mode:     gnmi.SubscriptionList_STREAM,
					Encoding: gnmi.Encoding_JSON_IETF,
					Subscription: []*gnmi.Subscription{
						{Path: ospfBasePath(target.NetworkInstance, target.InstanceName, "admin-state"), Mode: mode},
						{Path: ospfBasePath(target.NetworkInstance, target.InstanceName, "version"), Mode: mode},
						{Path: ospfBasePath(target.NetworkInstance, target.InstanceName, "router-id"), Mode: mode},
						{Path: ospfBasePath(target.NetworkInstance, target.InstanceName, "area"), Mode: mode},
					},
				},
			},
		}
	}

	fallback, err := p.streamProtocol(ctx, target, buildReq(gnmi.SubscriptionMode_ON_CHANGE),
		func(n *gnmi.Notification) bool { return state.applyNotification(n) },
		func(synced bool) model.LiveUpdate {
			if state.updatedAt.IsZero() {
				state.updatedAt = time.Now()
			}
			return model.LiveUpdate{Target: target, OSPF: state.snapshot(), Synced: synced}
		}, ch)
	if err != nil && fallback && ctx.Err() == nil {
		_, err = p.streamProtocol(ctx, target, buildReq(gnmi.SubscriptionMode_TARGET_DEFINED),
			func(n *gnmi.Notification) bool { return state.applyNotification(n) },
			func(synced bool) model.LiveUpdate {
				if state.updatedAt.IsZero() {
					state.updatedAt = time.Now()
				}
				return model.LiveUpdate{Target: target, OSPF: state.snapshot(), Synced: synced}
			}, ch)
	}
	if err != nil && ctx.Err() == nil {
		sendLatest(ch, model.LiveUpdate{Target: target, Err: err})
	}
}

func (s *ospfWatchState) applyNotification(notif *gnmi.Notification) bool {
	if notif == nil {
		return false
	}
	ts := notificationTimestamp(notif)
	prefixElems := notif.GetPrefix().GetElem()
	changed := false

	for _, del := range notif.GetDelete() {
		full := combineElems(prefixElems, del.GetElem())
		instName := pathKeyForElem(full, "instance", "name")
		areaID := pathKeyForElem(full, "area", "area-id")
		ifName := pathKeyForElem(full, "interface", "interface-name")
		nbRID := pathKeyForElem(full, "neighbor", "router-id")
		if instName != "" && nbRID != "" {
			if inst, ok := s.instances[instName]; ok {
				k := areaID + "|" + ifName + "|" + nbRID
				if _, exists := inst.neighbors[k]; exists {
					delete(inst.neighbors, k)
					changed = true
				}
			}
		}
	}

	for _, upd := range notif.GetUpdate() {
		full := combineElems(prefixElems, upd.GetPath().GetElem())
		if s.applyUpdate(full, upd.GetVal()) {
			changed = true
		}
	}
	if changed {
		s.updatedAt = ts
	}
	return changed
}

func (s *ospfWatchState) applyUpdate(elems []*gnmi.PathElem, val *gnmi.TypedValue) bool {
	if val == nil {
		return false
	}
	instName := pathKeyForElem(elems, "instance", "name")
	areaID := pathKeyForElem(elems, "area", "area-id")
	ifName := pathKeyForElem(elems, "interface", "interface-name")
	nbRID := pathKeyForElem(elems, "neighbor", "router-id")

	// Extract relative elements after "instance".
	rel := elems
	for i, el := range elems {
		if stripModulePrefix(el.GetName()) == "instance" {
			rel = elems[i+1:]
			break
		}
	}

	if len(rel) == 0 {
		raw := decodeTypedValueJSON(val)
		if raw == nil {
			return false
		}
		changed := false
		objs := extractListObjects(raw, "instance", "name")
		if len(objs) == 0 {
			if m, ok := raw.(map[string]any); ok {
				if instName != "" && jsonString(m, "name") == "" {
					m = copyMap(m)
					m["name"] = instName
				}
				objs = []map[string]any{m}
			}
		}
		for _, obj := range objs {
			if s.applyInstanceMap(obj) {
				changed = true
			}
		}
		return changed
	}

	if instName == "" {
		instName = s.filter
	}
	inst := s.ensureInst(instName)
	head := stripModulePrefix(rel[0].GetName())
	switch head {
	case "admin-state":
		if v, ok := typedValueToString(val); ok {
			v = stripModulePrefix(v)
			if v != "" && v != inst.adminState {
				inst.adminState = v
				return true
			}
		}
	case "version":
		if v, ok := typedValueToString(val); ok {
			v = stripModulePrefix(v)
			if v != "" && v != inst.version {
				inst.version = v
				return true
			}
		}
	case "router-id":
		if v, ok := typedValueToString(val); ok && v != "" && v != inst.routerID {
			inst.routerID = v
			return true
		}
	case "area":
		if len(rel) == 1 {
			raw := decodeTypedValueJSON(val)
			if raw != nil {
				changed := false
				for _, areaObj := range extractListObjects(raw, "area", "area-id") {
					if inst.applyAreaMap(areaObj) {
						changed = true
					}
				}
				if m, ok := raw.(map[string]any); ok && areaID != "" {
					if jsonString(m, "area-id") == "" {
						m = copyMap(m)
						m["area-id"] = areaID
					}
					if inst.applyAreaMap(m) {
						changed = true
					}
				}
				return changed
			}
		}
		if areaID != "" {
			if inst.areas[areaID] == nil {
				inst.areas[areaID] = make(map[string]bool)
			}
			if ifName != "" {
				inst.areas[areaID][ifName] = true
			}
			if nbRID != "" {
				k := areaID + "|" + ifName + "|" + nbRID
				nb := inst.neighbors[k]
				if nb == nil {
					nb = &model.LiveOSPFNeighbor{RouterID: nbRID, AreaID: areaID, InterfaceName: ifName}
					inst.neighbors[k] = nb
				}
				leaf := stripModulePrefix(rel[len(rel)-1].GetName())
				switch leaf {
				case "address":
					if v, ok := typedValueToString(val); ok && v != nb.Address {
						nb.Address = v
						return true
					}
				case "adjacency-state":
					if v, ok := typedValueToString(val); ok {
						v = stripModulePrefix(v)
						if v != nb.AdjacencyState {
							nb.AdjacencyState = v
							return true
						}
					}
				case "priority":
					if u, ok := typedValueToUint64(val); ok && uint8(u) != nb.Priority {
						nb.Priority = uint8(u)
						return true
					}
				}
				return true
			}
		}
	}
	return false
}

func (s *ospfWatchState) applyInstanceMap(m map[string]any) bool {
	name := jsonString(m, "name")
	if name == "" {
		name = s.filter
	}
	if name == "" {
		name = "default"
	}
	inst := s.ensureInst(name)
	changed := false
	if v := stripModulePrefix(jsonString(m, "admin-state")); v != "" && v != inst.adminState {
		inst.adminState = v
		changed = true
	}
	if v := stripModulePrefix(jsonString(m, "version")); v != "" && v != inst.version {
		inst.version = v
		changed = true
	}
	if v := jsonString(m, "router-id"); v != "" && v != inst.routerID {
		inst.routerID = v
		changed = true
	}
	for _, areaObj := range jsonSliceOfMaps(m, "area") {
		if inst.applyAreaMap(areaObj) {
			changed = true
		}
	}
	return changed
}

func (inst *ospfInstState) applyAreaMap(m map[string]any) bool {
	areaID := jsonString(m, "area-id")
	if areaID == "" {
		return false
	}
	changed := false
	if inst.areas[areaID] == nil {
		inst.areas[areaID] = make(map[string]bool)
		changed = true
	}
	for _, ifObj := range jsonSliceOfMaps(m, "interface") {
		ifName := jsonString(ifObj, "interface-name")
		if ifName != "" && !inst.areas[areaID][ifName] {
			inst.areas[areaID][ifName] = true
			changed = true
		}
		for _, nbObj := range jsonSliceOfMaps(ifObj, "neighbor") {
			rid := jsonString(nbObj, "router-id")
			if rid == "" {
				continue
			}
			k := areaID + "|" + ifName + "|" + rid
			nb := inst.neighbors[k]
			if nb == nil {
				nb = &model.LiveOSPFNeighbor{RouterID: rid, AreaID: areaID, InterfaceName: ifName}
				inst.neighbors[k] = nb
				changed = true
			}
			if v := jsonString(nbObj, "address"); v != "" && v != nb.Address {
				nb.Address = v
				changed = true
			}
			if v := stripModulePrefix(jsonString(nbObj, "adjacency-state")); v != "" && v != nb.AdjacencyState {
				nb.AdjacencyState = v
				changed = true
			}
		}
	}
	return changed
}

// =============================================================================
// Realtime IS-IS Watch
// =============================================================================

type isisInstState struct {
	name            string
	adminState      string
	nets            []string
	levelCapability string
	interfaces      map[string]bool
	adjacencies     map[string]*model.LiveISISAdjacency
}

type isisWatchState struct {
	ni        string
	filter    string
	instances map[string]*isisInstState
	updatedAt time.Time
}

func newISISWatchState(ni, instFilter string) *isisWatchState {
	return &isisWatchState{
		ni:        ni,
		filter:    instFilter,
		instances: make(map[string]*isisInstState),
	}
}

func (s *isisWatchState) ensureInst(name string) *isisInstState {
	if name == "" {
		name = "default"
	}
	if inst, ok := s.instances[name]; ok {
		return inst
	}
	inst := &isisInstState{
		name:        name,
		interfaces:  make(map[string]bool),
		adjacencies: make(map[string]*model.LiveISISAdjacency),
	}
	s.instances[name] = inst
	return inst
}

func (s *isisWatchState) snapshot() *model.LiveISISState {
	out := &model.LiveISISState{
		NetworkInstance: s.ni,
		InstanceFilter:  s.filter,
		UpdatedAt:       s.updatedAt,
	}
	names := make([]string, 0, len(s.instances))
	for name := range s.instances {
		if s.filter != "" && name != s.filter {
			continue
		}
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool { return naturalLess(names[i], names[j]) })

	for _, name := range names {
		inst := s.instances[name]
		adjs := make([]model.LiveISISAdjacency, 0, len(inst.adjacencies))
		for _, a := range inst.adjacencies {
			adjs = append(adjs, *a)
		}
		sort.Slice(adjs, func(i, j int) bool {
			if adjs[i].InterfaceName != adjs[j].InterfaceName {
				return naturalLess(adjs[i].InterfaceName, adjs[j].InterfaceName)
			}
			if adjs[i].SystemID != adjs[j].SystemID {
				return adjs[i].SystemID < adjs[j].SystemID
			}
			return adjs[i].Level < adjs[j].Level
		})
		out.Instances = append(out.Instances, model.LiveISISInstance{
			Name:            inst.name,
			AdminState:      inst.adminState,
			NETs:            append([]string(nil), inst.nets...),
			LevelCapability: inst.levelCapability,
			InterfaceCount:  len(inst.interfaces),
			Adjacencies:     adjs,
		})
	}
	return out
}

func isisBasePath(ni, instFilter string, tail ...string) *gnmi.Path {
	elems := []*gnmi.PathElem{
		{Name: "network-instance", Key: map[string]string{"name": ni}},
		{Name: "protocols"},
		{Name: "isis"},
	}
	if instFilter != "" {
		elems = append(elems, &gnmi.PathElem{Name: "instance", Key: map[string]string{"name": instFilter}})
	} else {
		elems = append(elems, &gnmi.PathElem{Name: "instance"})
	}
	for _, seg := range tail {
		elems = append(elems, &gnmi.PathElem{Name: seg})
	}
	return &gnmi.Path{Elem: elems}
}

func (p *GNMIProvider) runISISWatch(ctx context.Context, target model.WatchTarget, ch chan model.LiveUpdate) {
	state := newISISWatchState(target.NetworkInstance, target.InstanceName)

	snapCtx, cancel := context.WithTimeout(ctx, watchSnapshotTimeout)
	resp, err := p.gnmiGet(snapCtx, []*gnmi.Path{isisBasePath(target.NetworkInstance, target.InstanceName)}, gnmi.GetRequest_ALL)
	cancel()
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		if isAuthError(err) {
			sendLatest(ch, model.LiveUpdate{Target: target, Err: err})
			return
		}
	} else if resp != nil {
		for _, n := range resp.GetNotification() {
			state.applyNotification(n)
		}
		if state.updatedAt.IsZero() {
			state.updatedAt = time.Now()
		}
		sendLatest(ch, model.LiveUpdate{Target: target, ISIS: state.snapshot(), Synced: false})
	}

	buildReq := func(mode gnmi.SubscriptionMode) *gnmi.SubscribeRequest {
		return &gnmi.SubscribeRequest{
			Request: &gnmi.SubscribeRequest_Subscribe{
				Subscribe: &gnmi.SubscriptionList{
					Mode:     gnmi.SubscriptionList_STREAM,
					Encoding: gnmi.Encoding_JSON_IETF,
					Subscription: []*gnmi.Subscription{
						{Path: isisBasePath(target.NetworkInstance, target.InstanceName, "admin-state"), Mode: mode},
						{Path: isisBasePath(target.NetworkInstance, target.InstanceName, "net"), Mode: mode},
						{Path: isisBasePath(target.NetworkInstance, target.InstanceName, "level-capability"), Mode: mode},
						{Path: isisBasePath(target.NetworkInstance, target.InstanceName, "interface"), Mode: mode},
					},
				},
			},
		}
	}

	fallback, err := p.streamProtocol(ctx, target, buildReq(gnmi.SubscriptionMode_ON_CHANGE),
		func(n *gnmi.Notification) bool { return state.applyNotification(n) },
		func(synced bool) model.LiveUpdate {
			if state.updatedAt.IsZero() {
				state.updatedAt = time.Now()
			}
			return model.LiveUpdate{Target: target, ISIS: state.snapshot(), Synced: synced}
		}, ch)
	if err != nil && fallback && ctx.Err() == nil {
		_, err = p.streamProtocol(ctx, target, buildReq(gnmi.SubscriptionMode_TARGET_DEFINED),
			func(n *gnmi.Notification) bool { return state.applyNotification(n) },
			func(synced bool) model.LiveUpdate {
				if state.updatedAt.IsZero() {
					state.updatedAt = time.Now()
				}
				return model.LiveUpdate{Target: target, ISIS: state.snapshot(), Synced: synced}
			}, ch)
	}
	if err != nil && ctx.Err() == nil {
		sendLatest(ch, model.LiveUpdate{Target: target, Err: err})
	}
}

func (s *isisWatchState) applyNotification(notif *gnmi.Notification) bool {
	if notif == nil {
		return false
	}
	ts := notificationTimestamp(notif)
	prefixElems := notif.GetPrefix().GetElem()
	changed := false

	for _, del := range notif.GetDelete() {
		full := combineElems(prefixElems, del.GetElem())
		instName := pathKeyForElem(full, "instance", "name")
		ifName := pathKeyForElem(full, "interface", "interface-name")
		sysID := pathKeyForElem(full, "adjacency", "neighbor-system-id")
		lvl := pathKeyForElem(full, "adjacency", "adjacency-level")
		if instName != "" && sysID != "" {
			if inst, ok := s.instances[instName]; ok {
				k := ifName + "|" + sysID + "|" + lvl
				if _, exists := inst.adjacencies[k]; exists {
					delete(inst.adjacencies, k)
					changed = true
				}
			}
		}
	}

	for _, upd := range notif.GetUpdate() {
		full := combineElems(prefixElems, upd.GetPath().GetElem())
		if s.applyUpdate(full, upd.GetVal()) {
			changed = true
		}
	}
	if changed {
		s.updatedAt = ts
	}
	return changed
}

func (s *isisWatchState) applyUpdate(elems []*gnmi.PathElem, val *gnmi.TypedValue) bool {
	if val == nil {
		return false
	}
	instName := pathKeyForElem(elems, "instance", "name")
	ifName := pathKeyForElem(elems, "interface", "interface-name")
	sysID := pathKeyForElem(elems, "adjacency", "neighbor-system-id")
	lvl := pathKeyForElem(elems, "adjacency", "adjacency-level")

	rel := elems
	for i, el := range elems {
		if stripModulePrefix(el.GetName()) == "instance" {
			rel = elems[i+1:]
			break
		}
	}

	if len(rel) == 0 {
		raw := decodeTypedValueJSON(val)
		if raw == nil {
			return false
		}
		changed := false
		objs := extractListObjects(raw, "instance", "name")
		if len(objs) == 0 {
			if m, ok := raw.(map[string]any); ok {
				if instName != "" && jsonString(m, "name") == "" {
					m = copyMap(m)
					m["name"] = instName
				}
				objs = []map[string]any{m}
			}
		}
		for _, obj := range objs {
			if s.applyInstanceMap(obj) {
				changed = true
			}
		}
		return changed
	}

	if instName == "" {
		instName = s.filter
	}
	inst := s.ensureInst(instName)
	head := stripModulePrefix(rel[0].GetName())
	switch head {
	case "admin-state":
		if v, ok := typedValueToString(val); ok {
			v = stripModulePrefix(v)
			if v != "" && v != inst.adminState {
				inst.adminState = v
				return true
			}
		}
	case "level-capability":
		if v, ok := typedValueToString(val); ok {
			v = stripModulePrefix(v)
			if v != "" && v != inst.levelCapability {
				inst.levelCapability = v
				return true
			}
		}
	case "net":
		if raw := decodeTypedValueJSON(val); raw != nil {
			if sl, ok := raw.([]any); ok {
				if nets, ok2 := formatScalarSlice(sl); ok2 {
					inst.nets = nets
					return true
				}
			}
		}
		if v, ok := typedValueToString(val); ok && v != "" {
			inst.nets = []string{v}
			return true
		}
	case "interface":
		if len(rel) == 1 {
			if raw := decodeTypedValueJSON(val); raw != nil {
				changed := false
				for _, ifObj := range extractListObjects(raw, "interface", "interface-name") {
					if inst.applyInterfaceMap(ifObj) {
						changed = true
					}
				}
				if m, ok := raw.(map[string]any); ok && ifName != "" {
					if jsonString(m, "interface-name") == "" {
						m = copyMap(m)
						m["interface-name"] = ifName
					}
					if inst.applyInterfaceMap(m) {
						changed = true
					}
				}
				return changed
			}
		}
		if ifName != "" {
			inst.interfaces[ifName] = true
			if sysID != "" {
				k := ifName + "|" + sysID + "|" + lvl
				adj := inst.adjacencies[k]
				if adj == nil {
					adj = &model.LiveISISAdjacency{SystemID: sysID, InterfaceName: ifName, Level: lvl}
					inst.adjacencies[k] = adj
				}
				leaf := stripModulePrefix(rel[len(rel)-1].GetName())
				switch leaf {
				case "neighbor-hostname":
					if v, ok := typedValueToString(val); ok && v != adj.Hostname {
						adj.Hostname = v
						return true
					}
				case "state":
					if v, ok := typedValueToString(val); ok {
						v = stripModulePrefix(v)
						if v != adj.State {
							adj.State = v
							return true
						}
					}
				case "remaining-holdtime":
					if u, ok := typedValueToUint64(val); ok && uint16(u) != adj.HoldTime {
						adj.HoldTime = uint16(u)
						return true
					}
				}
				return true
			}
		}
	}
	return false
}

func (s *isisWatchState) applyInstanceMap(m map[string]any) bool {
	name := jsonString(m, "name")
	if name == "" {
		name = s.filter
	}
	if name == "" {
		name = "default"
	}
	inst := s.ensureInst(name)
	changed := false
	if v := stripModulePrefix(jsonString(m, "admin-state")); v != "" && v != inst.adminState {
		inst.adminState = v
		changed = true
	}
	if v := stripModulePrefix(jsonString(m, "level-capability")); v != "" && v != inst.levelCapability {
		inst.levelCapability = v
		changed = true
	}
	if rawNet, ok := findField(m, "net"); ok {
		if sl, ok2 := rawNet.([]any); ok2 {
			if nets, ok3 := formatScalarSlice(sl); ok3 {
				inst.nets = nets
				changed = true
			}
		}
	}
	for _, ifObj := range jsonSliceOfMaps(m, "interface") {
		if inst.applyInterfaceMap(ifObj) {
			changed = true
		}
	}
	return changed
}

func (inst *isisInstState) applyInterfaceMap(m map[string]any) bool {
	ifName := jsonString(m, "interface-name")
	if ifName == "" {
		return false
	}
	changed := false
	if !inst.interfaces[ifName] {
		inst.interfaces[ifName] = true
		changed = true
	}
	for _, adjObj := range jsonSliceOfMaps(m, "adjacency") {
		sysID := jsonString(adjObj, "neighbor-system-id")
		lvl := stripModulePrefix(jsonString(adjObj, "adjacency-level"))
		if sysID == "" {
			continue
		}
		k := ifName + "|" + sysID + "|" + lvl
		adj := inst.adjacencies[k]
		if adj == nil {
			adj = &model.LiveISISAdjacency{SystemID: sysID, InterfaceName: ifName, Level: lvl}
			inst.adjacencies[k] = adj
			changed = true
		}
		if v := jsonString(adjObj, "neighbor-hostname"); v != "" && v != adj.Hostname {
			adj.Hostname = v
			changed = true
		}
		if v := stripModulePrefix(jsonString(adjObj, "state")); v != "" && v != adj.State {
			adj.State = v
			changed = true
		}
	}
	return changed
}

// =============================================================================
// Realtime VXLAN Tunnel-Interface Watch
// =============================================================================

type vxlanWatchState struct {
	tunnelIf    string
	indexFilter string
	items       map[string]*model.LiveVXLANInterface
	niBindings  map[string]string // "vxlan1.100" -> network-instance name
	updatedAt   time.Time
}

func newVXLANWatchState(tunnelIf, indexFilter string) *vxlanWatchState {
	return &vxlanWatchState{
		tunnelIf:    tunnelIf,
		indexFilter: indexFilter,
		items:       make(map[string]*model.LiveVXLANInterface),
		niBindings:  make(map[string]string),
	}
}

func (s *vxlanWatchState) ensureItem(index string) *model.LiveVXLANInterface {
	if item, ok := s.items[index]; ok {
		return item
	}
	fullName := fmt.Sprintf("%s.%s", s.tunnelIf, index)
	item := &model.LiveVXLANInterface{
		Index:           index,
		Name:            fullName,
		NetworkInstance: s.niBindings[fullName],
	}
	s.items[index] = item
	return item
}

func (s *vxlanWatchState) snapshot() *model.LiveVXLANState {
	out := &model.LiveVXLANState{
		TunnelInterface: s.tunnelIf,
		IndexFilter:     s.indexFilter,
		UpdatedAt:       s.updatedAt,
	}
	keys := make([]string, 0, len(s.items))
	for idx := range s.items {
		if s.indexFilter != "" && idx != s.indexFilter {
			continue
		}
		keys = append(keys, idx)
	}
	sort.Slice(keys, func(i, j int) bool { return naturalLess(keys[i], keys[j]) })
	for _, idx := range keys {
		item := *s.items[idx]
		if item.NetworkInstance == "" {
			item.NetworkInstance = s.niBindings[item.Name]
		}
		out.Interfaces = append(out.Interfaces, item)
	}
	return out
}

func vxlanBasePath(tunnelIf, indexFilter string) *gnmi.Path {
	elems := []*gnmi.PathElem{
		{Name: "tunnel-interface", Key: map[string]string{"name": tunnelIf}},
	}
	if indexFilter != "" {
		elems = append(elems, &gnmi.PathElem{Name: "vxlan-interface", Key: map[string]string{"index": indexFilter}})
	} else {
		elems = append(elems, &gnmi.PathElem{Name: "vxlan-interface"})
	}
	return &gnmi.Path{Elem: elems}
}

func (p *GNMIProvider) runVXLANWatch(ctx context.Context, target model.WatchTarget, ch chan model.LiveUpdate) {
	state := newVXLANWatchState(target.TunnelInterface, target.VXLANIndex)

	snapCtx, cancel := context.WithTimeout(ctx, watchSnapshotTimeout)
	// Best-effort join with /network-instance/vxlan-interface bindings.
	niVxlanPath := &gnmi.Path{
		Elem: []*gnmi.PathElem{
			{Name: "network-instance", Key: map[string]string{"name": "*"}},
			{Name: "vxlan-interface"},
		},
	}
	if niResp, nerr := p.gnmiGet(snapCtx, []*gnmi.Path{niVxlanPath}, gnmi.GetRequest_CONFIG); nerr == nil && niResp != nil {
		for _, notif := range niResp.GetNotification() {
			pref := notif.GetPrefix().GetElem()
			for _, upd := range notif.GetUpdate() {
				full := combineElems(pref, upd.GetPath().GetElem())
				niName := pathKeyForElem(full, "network-instance", "name")
				if niName == "" {
					continue
				}
				if raw := decodeTypedValueJSON(upd.GetVal()); raw != nil {
					for _, obj := range extractListObjects(raw, "vxlan-interface", "name") {
						if vn := jsonString(obj, "name"); vn != "" {
							state.niBindings[vn] = niName
						}
					}
				}
			}
		}
	}

	resp, err := p.gnmiGet(snapCtx, []*gnmi.Path{vxlanBasePath(target.TunnelInterface, target.VXLANIndex)}, gnmi.GetRequest_ALL)
	cancel()
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		if isAuthError(err) {
			sendLatest(ch, model.LiveUpdate{Target: target, Err: err})
			return
		}
	} else if resp != nil {
		for _, n := range resp.GetNotification() {
			state.applyNotification(n)
		}
		if state.updatedAt.IsZero() {
			state.updatedAt = time.Now()
		}
		sendLatest(ch, model.LiveUpdate{Target: target, VXLAN: state.snapshot(), Synced: false})
	}

	buildReq := func(mode gnmi.SubscriptionMode) *gnmi.SubscribeRequest {
		return &gnmi.SubscribeRequest{
			Request: &gnmi.SubscribeRequest_Subscribe{
				Subscribe: &gnmi.SubscriptionList{
					Mode:     gnmi.SubscriptionList_STREAM,
					Encoding: gnmi.Encoding_JSON_IETF,
					Subscription: []*gnmi.Subscription{
						{Path: vxlanBasePath(target.TunnelInterface, target.VXLANIndex), Mode: mode},
					},
				},
			},
		}
	}

	fallback, err := p.streamProtocol(ctx, target, buildReq(gnmi.SubscriptionMode_ON_CHANGE),
		func(n *gnmi.Notification) bool { return state.applyNotification(n) },
		func(synced bool) model.LiveUpdate {
			if state.updatedAt.IsZero() {
				state.updatedAt = time.Now()
			}
			return model.LiveUpdate{Target: target, VXLAN: state.snapshot(), Synced: synced}
		}, ch)
	if err != nil && fallback && ctx.Err() == nil {
		_, err = p.streamProtocol(ctx, target, buildReq(gnmi.SubscriptionMode_TARGET_DEFINED),
			func(n *gnmi.Notification) bool { return state.applyNotification(n) },
			func(synced bool) model.LiveUpdate {
				if state.updatedAt.IsZero() {
					state.updatedAt = time.Now()
				}
				return model.LiveUpdate{Target: target, VXLAN: state.snapshot(), Synced: synced}
			}, ch)
	}
	if err != nil && ctx.Err() == nil {
		sendLatest(ch, model.LiveUpdate{Target: target, Err: err})
	}
}

func (s *vxlanWatchState) applyNotification(notif *gnmi.Notification) bool {
	if notif == nil {
		return false
	}
	ts := notificationTimestamp(notif)
	prefixElems := notif.GetPrefix().GetElem()
	changed := false

	for _, del := range notif.GetDelete() {
		full := combineElems(prefixElems, del.GetElem())
		if idx := pathKeyForElem(full, "vxlan-interface", "index"); idx != "" {
			if _, exists := s.items[idx]; exists {
				delete(s.items, idx)
				changed = true
			}
		}
	}
	for _, upd := range notif.GetUpdate() {
		full := combineElems(prefixElems, upd.GetPath().GetElem())
		if s.applyUpdate(full, upd.GetVal()) {
			changed = true
		}
	}
	if changed {
		s.updatedAt = ts
	}
	return changed
}

func (s *vxlanWatchState) applyUpdate(elems []*gnmi.PathElem, val *gnmi.TypedValue) bool {
	if val == nil {
		return false
	}
	idx := pathKeyForElem(elems, "vxlan-interface", "index")

	rel := elems
	for i, el := range elems {
		if stripModulePrefix(el.GetName()) == "vxlan-interface" {
			rel = elems[i+1:]
			break
		}
	}

	if len(rel) == 0 {
		raw := decodeTypedValueJSON(val)
		if raw == nil {
			return false
		}
		changed := false
		objs := extractListObjects(raw, "vxlan-interface", "index")
		if len(objs) == 0 {
			if m, ok := raw.(map[string]any); ok {
				if idx != "" && jsonString(m, "index") == "" {
					m = copyMap(m)
					m["index"] = idx
				}
				objs = []map[string]any{m}
			}
		}
		for _, obj := range objs {
			if s.applyVXLANMap(obj) {
				changed = true
			}
		}
		return changed
	}

	if idx == "" {
		idx = s.indexFilter
	}
	if idx == "" {
		return false
	}
	item := s.ensureItem(idx)
	head := stripModulePrefix(rel[0].GetName())
	switch head {
	case "type":
		if v, ok := typedValueToString(val); ok {
			v = stripModulePrefix(v)
			if v != "" && v != item.Type {
				item.Type = v
				return true
			}
		}
	case "oper-state":
		if v, ok := typedValueToString(val); ok {
			v = stripModulePrefix(v)
			if v != "" && v != item.OperState {
				item.OperState = v
				return true
			}
		}
	case "oper-down-reason":
		if v, ok := typedValueToString(val); ok {
			v = stripModulePrefix(v)
			if v != item.OperDownReason {
				item.OperDownReason = v
				return true
			}
		}
	case "ingress":
		if len(rel) >= 2 && stripModulePrefix(rel[1].GetName()) == "vni" {
			if u, ok := typedValueToUint64(val); ok && uint32(u) != item.IngressVNI {
				item.IngressVNI = uint32(u)
				return true
			}
		}
	case "egress":
		if len(rel) >= 2 && stripModulePrefix(rel[1].GetName()) == "source-ip" {
			if v, ok := typedValueToString(val); ok {
				v = stripModulePrefix(v)
				if v != "" && v != item.SourceIP {
					item.SourceIP = v
					return true
				}
			}
		}
	}
	return false
}

func (s *vxlanWatchState) applyVXLANMap(m map[string]any) bool {
	idx := jsonString(m, "index")
	if idx == "" {
		idx = s.indexFilter
	}
	if idx == "" {
		return false
	}
	item := s.ensureItem(idx)
	changed := false
	if v := stripModulePrefix(jsonString(m, "type")); v != "" && v != item.Type {
		item.Type = v
		changed = true
	}
	if v := stripModulePrefix(jsonString(m, "oper-state")); v != "" && v != item.OperState {
		item.OperState = v
		changed = true
	}
	if v := stripModulePrefix(jsonString(m, "oper-down-reason")); v != "" && v != item.OperDownReason {
		item.OperDownReason = v
		changed = true
	}
	if ing := jsonMap(m, "ingress"); len(ing) > 0 {
		if vni := uint32(jsonInt(ing, "vni")); vni != 0 && vni != item.IngressVNI {
			item.IngressVNI = vni
			changed = true
		}
	}
	if eg := jsonMap(m, "egress"); len(eg) > 0 {
		if sip := stripModulePrefix(jsonString(eg, "source-ip")); sip != "" && sip != item.SourceIP {
			item.SourceIP = sip
			changed = true
		}
	}
	return changed
}

// =============================================================================
// Shared lightweight Subscribe stream loop for protocol/VXLAN watches
// =============================================================================

func (p *GNMIProvider) streamProtocol(
	ctx context.Context,
	target model.WatchTarget,
	req *gnmi.SubscribeRequest,
	applyFn func(*gnmi.Notification) bool,
	snapFn func(synced bool) model.LiveUpdate,
	ch chan model.LiveUpdate,
) (shouldFallback bool, err error) {
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	stream, err := p.client.Subscribe(p.withAuth(streamCtx))
	if err != nil {
		return isSubscriptionModeError(err), err
	}
	if err := stream.Send(req); err != nil {
		return isSubscriptionModeError(err), err
	}
	_ = stream.CloseSend()

	receivedAny := false
	synced := false

	for {
		resp, recvErr := stream.Recv()
		if recvErr != nil {
			if ctx.Err() != nil || errors.Is(recvErr, io.EOF) {
				return false, nil
			}
			if !receivedAny && isSubscriptionModeError(recvErr) {
				return true, recvErr
			}
			return false, recvErr
		}
		receivedAny = true
		p.connected.Store(true)

		switch body := resp.GetResponse().(type) {
		case *gnmi.SubscribeResponse_SyncResponse:
			synced = true
			sendLatest(ch, snapFn(true))
		case *gnmi.SubscribeResponse_Update:
			changed := applyFn(body.Update)
			if synced && changed {
				sendLatest(ch, snapFn(true))
			}
		}
	}
}
