package datastore

import (
	"context"
	"errors"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/openconfig/gnmi/proto/gnmi"

	"srl-hud/internal/model"
)

type niWatchState struct {
	name        string
	niType      string
	adminState  string
	operState   string
	description string
	routerID    string
	interfaces  map[string]*model.LiveNIInterface
	protocols   map[string]bool
	updatedAt   time.Time
}

func newNIWatchState(name string) *niWatchState {
	return &niWatchState{
		name:       name,
		interfaces: make(map[string]*model.LiveNIInterface),
		protocols:  make(map[string]bool),
	}
}

func (s *niWatchState) snapshot() *model.LiveNetworkInstanceState {
	out := &model.LiveNetworkInstanceState{
		Name:        s.name,
		Type:        s.niType,
		AdminState:  s.adminState,
		OperState:   s.operState,
		Description: s.description,
		RouterID:    s.routerID,
		UpdatedAt:   s.updatedAt,
	}
	if len(s.interfaces) > 0 {
		ifaces := make([]model.LiveNIInterface, 0, len(s.interfaces))
		for _, item := range s.interfaces {
			ifaces = append(ifaces, *item)
		}
		sort.Slice(ifaces, func(i, j int) bool {
			return naturalLess(ifaces[i].Name, ifaces[j].Name)
		})
		out.Interfaces = ifaces
	}
	if len(s.protocols) > 0 {
		protos := make([]string, 0, len(s.protocols))
		for p := range s.protocols {
			protos = append(protos, p)
		}
		sort.Strings(protos)
		out.Protocols = protos
	}
	return out
}

func (p *GNMIProvider) runNetworkInstanceWatch(ctx context.Context, target model.WatchTarget, ch chan model.LiveUpdate) {
	state := newNIWatchState(target.NetworkInstance)

	if err := p.seedNetworkInstanceSnapshot(ctx, state); err != nil {
		if ctx.Err() != nil {
			return
		}
		if isAuthError(err) {
			sendLatest(ch, model.LiveUpdate{Target: target, Err: err})
			return
		}
	} else {
		if state.updatedAt.IsZero() {
			state.updatedAt = time.Now()
		}
		sendLatest(ch, model.LiveUpdate{
			Target:          target,
			NetworkInstance: state.snapshot(),
			Synced:          false,
		})
	}

	req := buildNetworkInstanceSubscribeRequest(target.NetworkInstance, gnmi.SubscriptionMode_ON_CHANGE)
	fallback, err := p.streamNetworkInstance(ctx, target, state, req, ch)
	if err != nil && fallback && ctx.Err() == nil {
		req = buildNetworkInstanceSubscribeRequest(target.NetworkInstance, gnmi.SubscriptionMode_TARGET_DEFINED)
		_, err = p.streamNetworkInstance(ctx, target, state, req, ch)
	}
	if err != nil && ctx.Err() == nil {
		sendLatest(ch, model.LiveUpdate{Target: target, Err: err})
	}
}

func (p *GNMIProvider) seedNetworkInstanceSnapshot(ctx context.Context, state *niWatchState) error {
	snapCtx, cancel := context.WithTimeout(ctx, watchSnapshotTimeout)
	defer cancel()

	// Query only lightweight VRF summary paths — never the full /network-instance[name=<ni>]
	// subtree, which includes huge route-table / bgp-rib / afts state trees.
	paths := []*gnmi.Path{
		niPath(state.name, "type"),
		niPath(state.name, "admin-state"),
		niPath(state.name, "oper-state"),
		niPath(state.name, "description"),
		niPath(state.name, "interface"),
		niPath(state.name, "protocols", "bgp", "router-id"),
	}

	resp, err := p.gnmiGet(snapCtx, paths, gnmi.GetRequest_ALL)
	if err != nil {
		if isAuthError(err) {
			return err
		}
		// Some optional paths (e.g. description or protocols/bgp/router-id) may not exist;
		// fetch core paths individually on partial error.
		for _, single := range paths {
			r, serr := p.gnmiGet(snapCtx, []*gnmi.Path{single}, gnmi.GetRequest_ALL)
			if serr != nil {
				if isAuthError(serr) {
					return serr
				}
				continue
			}
			for _, n := range r.GetNotification() {
				state.applyNotification(n)
			}
		}
	} else if resp != nil {
		for _, n := range resp.GetNotification() {
			state.applyNotification(n)
		}
	}

	// Fetch pure CONFIG for /protocols and /static-routes to discover all configured
	// routing protocols (BGP, OSPF, IS-IS, BGP-EVPN, BGP-VPN, static-routes, etc.)
	// without touching large operational RIB/LSDB state subtrees.
	protoPaths := []*gnmi.Path{
		niPath(state.name, "protocols"),
		niPath(state.name, "static-routes"),
	}
	if pr, perr := p.gnmiGet(snapCtx, protoPaths, gnmi.GetRequest_CONFIG); perr == nil && pr != nil {
		for _, n := range pr.GetNotification() {
			state.applyNotification(n)
		}
	} else if perr != nil && !isAuthError(perr) {
		for _, single := range protoPaths {
			if sr, serr := p.gnmiGet(snapCtx, []*gnmi.Path{single}, gnmi.GetRequest_CONFIG); serr == nil && sr != nil {
				for _, n := range sr.GetNotification() {
					state.applyNotification(n)
				}
			}
		}
	}

	// Enrich bound subinterfaces with live oper-state and primary IPv4 from ListInterfaces.
	if len(state.interfaces) > 0 {
		if ifaces, lerr := p.ListInterfaces(snapCtx); lerr == nil {
			subByName := make(map[string]model.SubinterfaceInfo)
			for _, ifc := range ifaces {
				for _, sub := range ifc.Subinterfaces {
					subByName[sub.Name] = sub
				}
			}
			for name, entry := range state.interfaces {
				if sub, ok := subByName[name]; ok {
					if entry.OperState == "" {
						entry.OperState = sub.OperState
					}
					if entry.IPv4 == "" && len(sub.IPv4Addrs) > 0 {
						entry.IPv4 = sub.IPv4Addrs[0]
					}
				}
			}
		}
	}
	return nil
}

func niPath(ni string, tail ...string) *gnmi.Path {
	elems := make([]*gnmi.PathElem, 0, 1+len(tail))
	elems = append(elems, &gnmi.PathElem{Name: "network-instance", Key: map[string]string{"name": ni}})
	for _, seg := range tail {
		elems = append(elems, &gnmi.PathElem{Name: seg})
	}
	return &gnmi.Path{Elem: elems}
}

func buildNetworkInstanceSubscribeRequest(ni string, mode gnmi.SubscriptionMode) *gnmi.SubscribeRequest {
	ospfInstPath := &gnmi.Path{Elem: []*gnmi.PathElem{
		{Name: "network-instance", Key: map[string]string{"name": ni}},
		{Name: "protocols"},
		{Name: "ospf"},
		{Name: "instance", Key: map[string]string{"name": "*"}},
		{Name: "admin-state"},
	}}
	isisInstPath := &gnmi.Path{Elem: []*gnmi.PathElem{
		{Name: "network-instance", Key: map[string]string{"name": ni}},
		{Name: "protocols"},
		{Name: "isis"},
		{Name: "instance", Key: map[string]string{"name": "*"}},
		{Name: "admin-state"},
	}}
	evpnInstPath := &gnmi.Path{Elem: []*gnmi.PathElem{
		{Name: "network-instance", Key: map[string]string{"name": ni}},
		{Name: "protocols"},
		{Name: "bgp-evpn"},
		{Name: "bgp-instance", Key: map[string]string{"id": "*"}},
		{Name: "admin-state"},
	}}
	return &gnmi.SubscribeRequest{
		Request: &gnmi.SubscribeRequest_Subscribe{
			Subscribe: &gnmi.SubscriptionList{
				Mode:     gnmi.SubscriptionList_STREAM,
				Encoding: gnmi.Encoding_JSON_IETF,
				Subscription: []*gnmi.Subscription{
					{Path: niPath(ni, "type"), Mode: mode},
					{Path: niPath(ni, "admin-state"), Mode: mode},
					{Path: niPath(ni, "oper-state"), Mode: mode},
					{Path: niPath(ni, "description"), Mode: mode},
					{Path: niPath(ni, "interface"), Mode: mode},
					{Path: niPath(ni, "protocols", "bgp", "router-id"), Mode: mode},
					{Path: niPath(ni, "protocols", "bgp", "admin-state"), Mode: mode},
					{Path: ospfInstPath, Mode: mode},
					{Path: isisInstPath, Mode: mode},
					{Path: evpnInstPath, Mode: mode},
				},
			},
		},
	}
}

func (p *GNMIProvider) streamNetworkInstance(
	ctx context.Context,
	target model.WatchTarget,
	state *niWatchState,
	req *gnmi.SubscribeRequest,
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
			if state.updatedAt.IsZero() {
				state.updatedAt = time.Now()
			}
			sendLatest(ch, model.LiveUpdate{
				Target:          target,
				NetworkInstance: state.snapshot(),
				Synced:          true,
			})

		case *gnmi.SubscribeResponse_Update:
			changed := state.applyNotification(body.Update)
			if synced && changed {
				sendLatest(ch, model.LiveUpdate{
					Target:          target,
					NetworkInstance: state.snapshot(),
					Synced:          true,
				})
			}
		}
	}
}

func (s *niWatchState) applyNotification(notif *gnmi.Notification) bool {
	if notif == nil {
		return false
	}
	ts := notificationTimestamp(notif)
	prefixElems := notif.GetPrefix().GetElem()
	changed := false

	for _, del := range notif.GetDelete() {
		full := combineElems(prefixElems, del.GetElem())
		if s.applyDelete(full) {
			changed = true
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

func (s *niWatchState) applyDelete(elems []*gnmi.PathElem) bool {
	if ifName := pathKeyForElem(elems, "interface", "name"); ifName != "" {
		if _, exists := s.interfaces[ifName]; exists {
			delete(s.interfaces, ifName)
			return true
		}
	}
	return false
}

func (s *niWatchState) applyUpdate(elems []*gnmi.PathElem, val *gnmi.TypedValue) bool {
	if val == nil {
		return false
	}
	// Strip up to "network-instance" prefix element.
	rel := elems
	for i, el := range elems {
		if stripModulePrefix(el.GetName()) == "network-instance" {
			rel = elems[i+1:]
			break
		}
	}

	if len(rel) == 0 {
		raw := decodeTypedValueJSON(val)
		if raw == nil {
			return false
		}
		nis := extractListObjects(raw, "network-instance", "name")
		if len(nis) > 0 {
			for _, niObj := range nis {
				if n := jsonString(niObj, "name"); n == "" || n == s.name {
					return s.applyNIObject(niObj)
				}
			}
			return s.applyNIObject(nis[0])
		}
		if m, ok := raw.(map[string]any); ok {
			return s.applyNIObject(m)
		}
		return false
	}

	head := stripModulePrefix(rel[0].GetName())
	switch head {
	case "type":
		if rawStr, ok := typedValueToString(val); ok {
			if v := stripModulePrefix(rawStr); v != "" && v != s.niType {
				s.niType = v
				return true
			}
		}
	case "admin-state":
		if rawStr, ok := typedValueToString(val); ok {
			if v := stripModulePrefix(rawStr); v != "" && v != s.adminState {
				s.adminState = v
				return true
			}
		}
	case "oper-state":
		if rawStr, ok := typedValueToString(val); ok {
			if v := stripModulePrefix(rawStr); v != "" && v != s.operState {
				s.operState = v
				return true
			}
		}
	case "description":
		if v, ok := typedValueToString(val); ok && v != s.description {
			s.description = v
			return true
		}
	case "interface":
		ifName := rel[0].GetKey()["name"]
		if len(rel) == 1 {
			raw := decodeTypedValueJSON(val)
			if raw != nil {
				changed := false
				for _, item := range extractListObjects(raw, "interface", "name") {
					if s.applyNIInterfaceMap(item) {
						changed = true
					}
				}
				if m, ok := raw.(map[string]any); ok && ifName != "" {
					if jsonString(m, "name") == "" {
						m = copyMap(m)
						m["name"] = ifName
					}
					if s.applyNIInterfaceMap(m) {
						changed = true
					}
				}
				return changed
			}
		}
		if ifName != "" {
			entry := s.ensureInterface(ifName)
			if len(rel) >= 2 {
				leaf := stripModulePrefix(rel[len(rel)-1].GetName())
				if leaf == "oper-state" {
					if rawStr, ok := typedValueToString(val); ok {
						if v := stripModulePrefix(rawStr); v != "" && v != entry.OperState {
							entry.OperState = v
							return true
						}
					}
				}
			}
			return true
		}
	case "protocols":
		if len(rel) == 1 {
			if raw := decodeTypedValueJSON(val); raw != nil {
				if pm, ok := raw.(map[string]any); ok {
					return s.applyProtocolsMap(pm)
				}
			}
			return false
		}
		if len(rel) >= 2 {
			protoName := stripModulePrefix(rel[1].GetName())
			changed := false
			if label := formatNIProtocolLabel(protoName); label != "" && !s.protocols[label] {
				s.protocols[label] = true
				changed = true
			}
			if protoName == "bgp" && len(rel) >= 3 && stripModulePrefix(rel[2].GetName()) == "router-id" {
				if v, ok := typedValueToString(val); ok && v != "" && v != s.routerID {
					s.routerID = v
					changed = true
				}
			}
			return changed
		}
	case "static-routes":
		if raw := decodeTypedValueJSON(val); raw != nil {
			if sm, ok := raw.(map[string]any); ok && len(jsonSliceOfMaps(sm, "route")) > 0 {
				if !s.protocols["STATIC"] {
					s.protocols["STATIC"] = true
					return true
				}
			}
		}
	}
	return false
}

func formatNIProtocolLabel(raw string) string {
	clean := strings.ToLower(strings.TrimSpace(stripModulePrefix(raw)))
	switch clean {
	case "":
		return ""
	case "isis":
		return "IS-IS"
	case "bgp-evpn":
		return "EVPN"
	case "bgp-vpn":
		return "BGP-VPN"
	case "static-routes":
		return "STATIC"
	default:
		return strings.ToUpper(clean)
	}
}

func (s *niWatchState) applyProtocolsMap(protos map[string]any) bool {
	if len(protos) == 0 {
		return false
	}
	changed := false
	for rawK, rawV := range protos {
		clean := strings.ToLower(stripModulePrefix(rawK))
		if clean == "" || rawV == nil {
			continue
		}
		// Unwrap nested "protocols" wrapper if SR Linux wrapped the JSON object.
		if clean == "protocols" {
			if nested, ok := rawV.(map[string]any); ok {
				if s.applyProtocolsMap(nested) {
					changed = true
				}
			}
			continue
		}
		pm, isMap := rawV.(map[string]any)
		if isMap {
			if len(pm) == 0 {
				continue
			}
			// For instance-based protocols (OSPF, IS-IS, BGP-EVPN, BGP-VPN),
			// require at least one configured instance before listing the protocol.
			if clean == "ospf" || clean == "isis" {
				insts := jsonSliceOfMaps(pm, "instance")
				if len(insts) == 0 {
					continue
				}
				if clean == "ospf" && s.routerID == "" {
					if rid := jsonString(insts[0], "router-id"); rid != "" {
						s.routerID = rid
						changed = true
					}
				}
			} else if clean == "bgp-evpn" || clean == "bgp-vpn" {
				if len(jsonSliceOfMaps(pm, "bgp-instance")) == 0 {
					continue
				}
			} else if clean == "bgp" {
				if rid := jsonString(pm, "router-id"); rid != "" && rid != s.routerID {
					s.routerID = rid
					changed = true
				}
			}
		}
		label := formatNIProtocolLabel(clean)
		if label != "" && !s.protocols[label] {
			s.protocols[label] = true
			changed = true
		}
	}
	return changed
}

func (s *niWatchState) applyNIObject(m map[string]any) bool {
	if len(m) == 0 {
		return false
	}
	changed := false
	if v := stripModulePrefix(jsonString(m, "type")); v != "" && v != s.niType {
		s.niType = v
		changed = true
	}
	if v := stripModulePrefix(jsonString(m, "admin-state")); v != "" && v != s.adminState {
		s.adminState = v
		changed = true
	}
	if v := stripModulePrefix(jsonString(m, "oper-state")); v != "" && v != s.operState {
		s.operState = v
		changed = true
	}
	if v := jsonString(m, "description"); v != "" && v != s.description {
		s.description = v
		changed = true
	}
	for _, ifObj := range jsonSliceOfMaps(m, "interface") {
		if s.applyNIInterfaceMap(ifObj) {
			changed = true
		}
	}
	if protos := jsonMap(m, "protocols"); len(protos) > 0 {
		if s.applyProtocolsMap(protos) {
			changed = true
		}
	}
	if sr := jsonMap(m, "static-routes"); len(sr) > 0 && len(jsonSliceOfMaps(sr, "route")) > 0 {
		if !s.protocols["STATIC"] {
			s.protocols["STATIC"] = true
			changed = true
		}
	}
	return changed
}

func (s *niWatchState) applyNIInterfaceMap(m map[string]any) bool {
	name := jsonString(m, "name")
	if name == "" {
		return false
	}
	_, existed := s.interfaces[name]
	entry := s.ensureInterface(name)
	changed := !existed
	if v := stripModulePrefix(jsonString(m, "oper-state")); v != "" && v != entry.OperState {
		entry.OperState = v
		changed = true
	}
	return changed
}

func (s *niWatchState) ensureInterface(name string) *model.LiveNIInterface {
	if existing, ok := s.interfaces[name]; ok {
		return existing
	}
	entry := &model.LiveNIInterface{Name: name}
	s.interfaces[name] = entry
	return entry
}
