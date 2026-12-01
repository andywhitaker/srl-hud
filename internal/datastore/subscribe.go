package datastore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"srl-hud/internal/model"
)

const (
	watchChannelBuffer    = 4
	watchSnapshotTimeout  = 2 * time.Second
	watchStatsInterval    = time.Second
)

// Watch starts a realtime gNMI Subscribe stream for the requested target (interface or BGP)
// over the existing gNMI connection and returns a buffered channel of latest state snapshots.
// Canceling ctx stops the stream and closes the returned channel cleanly with zero leaks.
func (p *GNMIProvider) Watch(ctx context.Context, target model.WatchTarget) (<-chan model.LiveUpdate, error) {
	if p == nil || p.client == nil {
		return nil, fmt.Errorf("gNMI client not initialized")
	}

	normalized, err := normalizeWatchTarget(target)
	if err != nil {
		return nil, err
	}

	if ctx == nil {
		ctx = context.Background()
	}

	ch := make(chan model.LiveUpdate, watchChannelBuffer)
	go func() {
		defer close(ch)
		switch normalized.Kind {
		case model.WatchInterface:
			p.runInterfaceWatch(ctx, normalized, ch)
		case model.WatchBGP:
			p.runBGPWatch(ctx, normalized, ch)
		case model.WatchNetworkInstance:
			p.runNetworkInstanceWatch(ctx, normalized, ch)
		case model.WatchOSPF:
			p.runOSPFWatch(ctx, normalized, ch)
		case model.WatchISIS:
			p.runISISWatch(ctx, normalized, ch)
		case model.WatchVXLAN:
			p.runVXLANWatch(ctx, normalized, ch)
		}
	}()

	return ch, nil
}

func normalizeWatchTarget(target model.WatchTarget) (model.WatchTarget, error) {
	out := target
	switch target.Kind {
	case model.WatchInterface:
		name := normalizeBaseInterfaceName(strings.TrimSpace(target.InterfaceName))
		if name == "" {
			return model.WatchTarget{}, fmt.Errorf("watch interface target requires non-empty InterfaceName")
		}
		out.InterfaceName = name
		return out, nil
	case model.WatchBGP, model.WatchNetworkInstance, model.WatchOSPF, model.WatchISIS:
		ni := strings.TrimSpace(target.NetworkInstance)
		if ni == "" {
			return model.WatchTarget{}, fmt.Errorf("watch %s target requires non-empty NetworkInstance", target.Kind)
		}
		out.NetworkInstance = ni
		out.InstanceName = strings.TrimSpace(target.InstanceName)
		return out, nil
	case model.WatchVXLAN:
		ti := strings.TrimSpace(target.TunnelInterface)
		if ti == "" {
			return model.WatchTarget{}, fmt.Errorf("watch vxlan target requires non-empty TunnelInterface")
		}
		out.TunnelInterface = ti
		out.VXLANIndex = strings.TrimSpace(target.VXLANIndex)
		return out, nil
	default:
		return model.WatchTarget{}, fmt.Errorf("unsupported watch target kind %q", target.Kind)
	}
}

// normalizeBaseInterfaceName strips a trailing numeric ".subif" index if present
// (e.g. "ethernet-1/1.0" -> "ethernet-1/1").
func normalizeBaseInterfaceName(name string) string {
	if dot := strings.LastIndexByte(name, '.'); dot > 0 && dot < len(name)-1 {
		suffix := name[dot+1:]
		allDigits := true
		for i := 0; i < len(suffix); i++ {
			if suffix[i] < '0' || suffix[i] > '9' {
				allDigits = false
				break
			}
		}
		if allDigits {
			return name[:dot]
		}
	}
	return name
}

// sendLatest delivers upd into ch without ever blocking the gNMI Recv loop.
// If the buffer is full, the oldest unread snapshot is dropped so the consumer
// always receives the freshest state.
func sendLatest(ch chan model.LiveUpdate, upd model.LiveUpdate) {
	select {
	case ch <- upd:
		return
	default:
	}
	select {
	case <-ch:
	default:
	}
	select {
	case ch <- upd:
	default:
	}
}

// isSubscriptionModeError reports whether a gRPC error indicates the target rejected
// the requested subscription mode (e.g. ON_CHANGE unsupported on a path).
func isSubscriptionModeError(err error) bool {
	if err == nil {
		return false
	}
	st, ok := status.FromError(err)
	if !ok {
		return false
	}
	switch st.Code() {
	case codes.InvalidArgument, codes.Unimplemented, codes.FailedPrecondition:
		return true
	default:
		return false
	}
}

func notificationTimestamp(notif *gnmi.Notification) time.Time {
	if notif != nil && notif.GetTimestamp() > 0 {
		return time.Unix(0, notif.GetTimestamp())
	}
	return time.Now()
}

// -----------------------------------------------------------------------------
// Interface + LLDP + Statistics live watcher
// -----------------------------------------------------------------------------

func (p *GNMIProvider) runInterfaceWatch(ctx context.Context, target model.WatchTarget, ch chan model.LiveUpdate) {
	state := newInterfaceWatchState(target.InterfaceName)

	// Step 1: Fast initial snapshot via Get so the UI renders in <50ms.
	if err := p.seedInterfaceSnapshot(ctx, state); err != nil {
		if ctx.Err() != nil {
			return
		}
		if isAuthError(err) {
			sendLatest(ch, model.LiveUpdate{Target: target, Err: err})
			return
		}
	} else if state.hasData {
		sendLatest(ch, model.LiveUpdate{
			Target:    target,
			Interface: state.snapshot(),
			Synced:    false,
		})
	}

	if ctx.Err() != nil {
		return
	}

	// Step 2: Open STREAM subscription (prefer ON_CHANGE, fallback to TARGET_DEFINED if rejected).
	modes := []gnmi.SubscriptionMode{
		gnmi.SubscriptionMode_ON_CHANGE,
		gnmi.SubscriptionMode_TARGET_DEFINED,
	}

	for i, mode := range modes {
		req := buildInterfaceSubscribeRequest(target.InterfaceName, mode)
		fallback, err := p.streamInterface(ctx, target, state, req, ch)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			return
		}
		if fallback && i+1 < len(modes) {
			continue
		}
		sendLatest(ch, model.LiveUpdate{
			Target: target,
			Err:    formatGNMIError(p.backendName, err),
		})
		return
	}
}

func (p *GNMIProvider) seedInterfaceSnapshot(ctx context.Context, state *interfaceWatchState) error {
	snapCtx, cancel := context.WithTimeout(ctx, watchSnapshotTimeout)
	defer cancel()

	ifPath := &gnmi.Path{
		Elem: []*gnmi.PathElem{
			{Name: "interface", Key: map[string]string{"name": state.name}},
		},
	}

	ifResp, err := p.gnmiGet(snapCtx, []*gnmi.Path{ifPath}, gnmi.GetRequest_ALL)
	if err != nil {
		if isAuthError(err) || snapCtx.Err() != nil {
			return err
		}
		if !isNotFoundLike(err) {
			ifResp, err = p.gnmiGet(snapCtx, []*gnmi.Path{ifPath}, gnmi.GetRequest_STATE)
			if err != nil && !isNotFoundLike(err) {
				if isAuthError(err) {
					return err
				}
			}
		}
	}
	if ifResp != nil {
		for _, n := range ifResp.GetNotification() {
			state.applyNotification(n)
		}
	}

	lldpPath := &gnmi.Path{
		Elem: []*gnmi.PathElem{
			{Name: "system"},
			{Name: "lldp"},
			{Name: "interface", Key: map[string]string{"name": state.name}},
			{Name: "neighbor"},
		},
	}
	if lldpResp, lldpErr := p.gnmiGet(snapCtx, []*gnmi.Path{lldpPath}, gnmi.GetRequest_STATE); lldpErr == nil && lldpResp != nil {
		for _, n := range lldpResp.GetNotification() {
			state.applyNotification(n)
		}
	} else if isAuthError(lldpErr) {
		return lldpErr
	}

	return nil
}

func buildInterfaceSubscribeRequest(ifName string, changeMode gnmi.SubscriptionMode) *gnmi.SubscribeRequest {
	ifElem := func() *gnmi.PathElem {
		return &gnmi.PathElem{Name: "interface", Key: map[string]string{"name": ifName}}
	}

	subs := []*gnmi.Subscription{
		{
			Path: &gnmi.Path{Elem: []*gnmi.PathElem{ifElem(), {Name: "oper-state"}}},
			Mode: changeMode,
		},
		{
			Path: &gnmi.Path{Elem: []*gnmi.PathElem{ifElem(), {Name: "admin-state"}}},
			Mode: changeMode,
		},
		{
			Path: &gnmi.Path{Elem: []*gnmi.PathElem{ifElem(), {Name: "mtu"}}},
			Mode: changeMode,
		},
		{
			Path: &gnmi.Path{Elem: []*gnmi.PathElem{ifElem(), {Name: "description"}}},
			Mode: changeMode,
		},
		{
			Path: &gnmi.Path{Elem: []*gnmi.PathElem{ifElem(), {Name: "ethernet"}, {Name: "port-speed"}}},
			Mode: changeMode,
		},
		{
			Path: &gnmi.Path{Elem: []*gnmi.PathElem{
				{Name: "system"},
				{Name: "lldp"},
				{Name: "interface", Key: map[string]string{"name": ifName}},
				{Name: "neighbor"},
			}},
			Mode: changeMode,
		},
		{
			Path:           &gnmi.Path{Elem: []*gnmi.PathElem{ifElem(), {Name: "statistics"}}},
			Mode:           gnmi.SubscriptionMode_SAMPLE,
			SampleInterval: uint64(watchStatsInterval),
		},
	}

	return &gnmi.SubscribeRequest{
		Request: &gnmi.SubscribeRequest_Subscribe{
			Subscribe: &gnmi.SubscriptionList{
				Mode:         gnmi.SubscriptionList_STREAM,
				Encoding:     gnmi.Encoding_JSON_IETF,
				Subscription: subs,
			},
		},
	}
}

func (p *GNMIProvider) streamInterface(
	ctx context.Context,
	target model.WatchTarget,
	state *interfaceWatchState,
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
				Target:    target,
				Interface: state.snapshot(),
				Synced:    true,
			})

		case *gnmi.SubscribeResponse_Update:
			changed := state.applyNotification(body.Update)
			if synced && changed {
				sendLatest(ch, model.LiveUpdate{
					Target:    target,
					Interface: state.snapshot(),
					Synced:    true,
				})
			}
		}
	}
}

// -----------------------------------------------------------------------------
// Interface state accumulator & counter rate calculator
// -----------------------------------------------------------------------------

type interfaceWatchState struct {
	name        string
	adminState  string
	operState   string
	description string
	speed       string
	mtu         int

	inOctets    uint64
	outOctets   uint64
	inBps       float64
	outBps      float64
	inErrors    uint64
	outErrors   uint64
	inDiscards  uint64
	outDiscards uint64

	hasInOctets   bool
	prevInOctets  uint64
	prevInTime    time.Time
	hasOutOctets  bool
	prevOutOctets uint64
	prevOutTime   time.Time

	lldp     map[string]*model.LLDPNeighbor
	lldpMgmt map[string]map[string]struct{}

	hasData   bool
	updatedAt time.Time
}

func newInterfaceWatchState(name string) *interfaceWatchState {
	return &interfaceWatchState{
		name:     name,
		lldp:     make(map[string]*model.LLDPNeighbor),
		lldpMgmt: make(map[string]map[string]struct{}),
	}
}

func (s *interfaceWatchState) snapshot() *model.LiveInterfaceState {
	lldpList := make([]model.LLDPNeighbor, 0, len(s.lldp))
	for _, nb := range s.lldp {
		if nb == nil {
			continue
		}
		lldpList = append(lldpList, *nb)
	}
	sort.Slice(lldpList, func(i, j int) bool {
		if lldpList[i].SystemName != lldpList[j].SystemName {
			return naturalLess(lldpList[i].SystemName, lldpList[j].SystemName)
		}
		if lldpList[i].PortID != lldpList[j].PortID {
			return naturalLess(lldpList[i].PortID, lldpList[j].PortID)
		}
		return lldpList[i].MgmtAddress < lldpList[j].MgmtAddress
	})

	ts := s.updatedAt
	if ts.IsZero() {
		ts = time.Now()
	}

	return &model.LiveInterfaceState{
		Name:          s.name,
		AdminState:    s.adminState,
		OperState:     s.operState,
		Description:   s.description,
		Speed:         s.speed,
		MTU:           s.mtu,
		InOctets:      s.inOctets,
		OutOctets:     s.outOctets,
		InBps:         s.inBps,
		OutBps:        s.outBps,
		InErrors:      s.inErrors,
		OutErrors:     s.outErrors,
		InDiscards:    s.inDiscards,
		OutDiscards:   s.outDiscards,
		LLDPNeighbors: lldpList,
		UpdatedAt:     ts,
	}
}

func (s *interfaceWatchState) applyInOctets(val uint64, ts time.Time) {
	if ts.IsZero() {
		ts = time.Now()
	}
	if !s.hasInOctets || ts.Before(s.prevInTime) {
		s.hasInOctets = true
		s.prevInOctets = val
		s.prevInTime = ts
		s.inOctets = val
		return
	}
	dt := ts.Sub(s.prevInTime).Seconds()
	if dt > 0 {
		if val >= s.prevInOctets {
			s.inBps = (float64(val-s.prevInOctets) * 8.0) / dt
		} else {
			s.inBps = 0
		}
		s.prevInOctets = val
		s.prevInTime = ts
	}
	s.inOctets = val
}

func (s *interfaceWatchState) applyOutOctets(val uint64, ts time.Time) {
	if ts.IsZero() {
		ts = time.Now()
	}
	if !s.hasOutOctets || ts.Before(s.prevOutTime) {
		s.hasOutOctets = true
		s.prevOutOctets = val
		s.prevOutTime = ts
		s.outOctets = val
		return
	}
	dt := ts.Sub(s.prevOutTime).Seconds()
	if dt > 0 {
		if val >= s.prevOutOctets {
			s.outBps = (float64(val-s.prevOutOctets) * 8.0) / dt
		} else {
			s.outBps = 0
		}
		s.prevOutOctets = val
		s.prevOutTime = ts
	}
	s.outOctets = val
}

func (s *interfaceWatchState) applyNotification(notif *gnmi.Notification) bool {
	if notif == nil {
		return false
	}
	ts := notificationTimestamp(notif)
	prefixElems := notif.GetPrefix().GetElem()
	changed := false

	for _, delPath := range notif.GetDelete() {
		elems := combineElems(prefixElems, delPath.GetElem())
		if s.applyDelete(elems) {
			changed = true
		}
	}

	for _, upd := range notif.GetUpdate() {
		elems := combineElems(prefixElems, upd.GetPath().GetElem())
		if s.applyUpdate(elems, upd.GetVal(), ts) {
			changed = true
		}
	}

	if changed {
		s.hasData = true
		s.updatedAt = ts
	}
	return changed
}

func (s *interfaceWatchState) applyDelete(elems []*gnmi.PathElem) bool {
	if len(elems) == 0 {
		return false
	}

	// Check /system/lldp/interface[name=...]/neighbor...
	if idx := findElemIndex(elems, "lldp"); idx >= 0 {
		nbIdx := findElemIndexFrom(elems, "neighbor", idx+1)
		if nbIdx < 0 {
			// Entire lldp interface deleted -> clear all neighbors.
			if len(s.lldp) > 0 {
				s.lldp = make(map[string]*model.LLDPNeighbor)
				s.lldpMgmt = make(map[string]map[string]struct{})
				return true
			}
			return false
		}
		nbID := elemKeyValue(elems[nbIdx], "id")
		if nbID == "" {
			// Delete on /neighbor list as a whole.
			if len(s.lldp) > 0 {
				s.lldp = make(map[string]*model.LLDPNeighbor)
				s.lldpMgmt = make(map[string]map[string]struct{})
				return true
			}
			return false
		}
		if nbIdx == len(elems)-1 {
			_, existed := s.lldp[nbID]
			delete(s.lldp, nbID)
			delete(s.lldpMgmt, nbID)
			return existed
		}
		nb, ok := s.lldp[nbID]
		if !ok {
			return false
		}
		sub := stripModulePrefix(elems[nbIdx+1].GetName())
		switch sub {
		case "system-name":
			nb.SystemName = ""
			return true
		case "port-id":
			nb.PortID = ""
			return true
		case "port-description":
			nb.PortDescription = ""
			return true
		case "management-address":
			addr := elemKeyValue(elems[nbIdx+1], "address")
			if addr == "" {
				delete(s.lldpMgmt, nbID)
				nb.MgmtAddress = ""
				return true
			}
			if set, ok := s.lldpMgmt[nbID]; ok {
				delete(set, addr)
				nb.MgmtAddress = pickPrimaryMgmtAddress(set)
				return true
			}
		}
		return false
	}

	// Check /interface[name=...]/description
	if idx := findElemIndex(elems, "interface"); idx >= 0 {
		rel := relElemNames(elems[idx+1:])
		if len(rel) == 1 && rel[0] == "description" && s.description != "" {
			s.description = ""
			return true
		}
	}

	return false
}

func (s *interfaceWatchState) applyUpdate(elems []*gnmi.PathElem, val *gnmi.TypedValue, ts time.Time) bool {
	if val == nil {
		return false
	}

	// 1. LLDP subtree: /system/lldp/interface[name=<if>]/neighbor...
	if idx := findElemIndex(elems, "lldp"); idx >= 0 {
		return s.applyLLDPUpdate(elems[idx+1:], val)
	}

	// 2. Interface subtree: /interface[name=<if>]...
	if idx := findElemIndex(elems, "interface"); idx >= 0 {
		if ifKey := elemKeyValue(elems[idx], "name"); ifKey != "" && ifKey != "*" && ifKey != s.name {
			return false
		}
		return s.applyInterfaceSubtree(elems[idx+1:], val, ts)
	}

	// 3. Root JSON object (empty path with JSON_IETF payload).
	if len(elems) == 0 {
		if decoded, ok := typedValueToJSON(val); ok {
			if m, ok := decoded.(map[string]any); ok {
				changed := false
				if ifList := jsonSliceOfMaps(m, "interface"); len(ifList) > 0 {
					for _, item := range ifList {
						if name := jsonString(item, "name"); name == "" || name == s.name {
							if s.applyInterfaceObject(item, ts) {
								changed = true
							}
						}
					}
				}
				if sys, ok := jsonSubMap(m, "system"); ok {
					if lldp, ok := jsonSubMap(sys, "lldp"); ok {
						if s.applyLLDPContainer(lldp) {
							changed = true
						}
					}
				}
				return changed
			}
		}
	}

	return false
}

func (s *interfaceWatchState) applyInterfaceSubtree(relElems []*gnmi.PathElem, val *gnmi.TypedValue, ts time.Time) bool {
	rel := relElemNames(relElems)

	switch len(rel) {
	case 0:
		// Whole interface object (or list wrapper).
		decoded, ok := typedValueToJSON(val)
		if !ok {
			return false
		}
		return s.applyInterfaceJSON(decoded, ts)

	case 1:
		switch rel[0] {
		case "oper-state":
			if str, ok := typedValueToString(val); ok {
				s.operState = stripModulePrefix(str)
				return true
			}
		case "admin-state":
			if str, ok := typedValueToString(val); ok {
				s.adminState = stripModulePrefix(str)
				return true
			}
		case "description":
			if str, ok := typedValueToString(val); ok {
				s.description = str
				return true
			}
		case "mtu":
			if n, ok := typedValueToInt(val); ok {
				s.mtu = n
				return true
			}
		case "ethernet":
			if decoded, ok := typedValueToJSON(val); ok {
				if m, ok := decoded.(map[string]any); ok {
					if sp := stripModulePrefix(jsonString(m, "port-speed")); sp != "" {
						s.speed = sp
						return true
					}
				}
			}
		case "statistics":
			if decoded, ok := typedValueToJSON(val); ok {
				if m, ok := decoded.(map[string]any); ok {
					return s.applyStatisticsMap(m, ts)
				}
			}
		}

	case 2:
		if rel[0] == "ethernet" && rel[1] == "port-speed" {
			if str, ok := typedValueToString(val); ok {
				s.speed = stripModulePrefix(str)
				return true
			}
		}
		if rel[0] == "statistics" {
			return s.applyStatisticsLeaf(rel[1], val, ts)
		}
	}

	return false
}

func (s *interfaceWatchState) applyInterfaceJSON(decoded any, ts time.Time) bool {
	changed := false
	switch v := decoded.(type) {
	case map[string]any:
		if items := jsonSliceOfMaps(v, "interface"); len(items) > 0 {
			for _, item := range items {
				if name := jsonString(item, "name"); name == "" || name == s.name {
					if s.applyInterfaceObject(item, ts) {
						changed = true
					}
				}
			}
			return changed
		}
		return s.applyInterfaceObject(v, ts)
	case []any:
		for _, raw := range v {
			if m, ok := raw.(map[string]any); ok {
				if name := jsonString(m, "name"); name == "" || name == s.name {
					if s.applyInterfaceObject(m, ts) {
						changed = true
					}
				}
			}
		}
	}
	return changed
}

func (s *interfaceWatchState) applyInterfaceObject(m map[string]any, ts time.Time) bool {
	if len(m) == 0 {
		return false
	}
	changed := false
	if v := stripModulePrefix(jsonString(m, "admin-state")); v != "" {
		s.adminState = v
		changed = true
	}
	if v := stripModulePrefix(jsonString(m, "oper-state")); v != "" {
		s.operState = v
		changed = true
	}
	if _, ok := findField(m, "description"); ok {
		s.description = jsonString(m, "description")
		changed = true
	}
	if _, ok := findField(m, "mtu"); ok {
		if n, ok := jsonAnyToInt(mustFindField(m, "mtu")); ok {
			s.mtu = n
			changed = true
		}
	}
	if eth, ok := jsonSubMap(m, "ethernet"); ok {
		if sp := stripModulePrefix(jsonString(eth, "port-speed")); sp != "" {
			s.speed = sp
			changed = true
		}
	}
	if stats, ok := jsonSubMap(m, "statistics"); ok {
		if s.applyStatisticsMap(stats, ts) {
			changed = true
		}
	}
	return changed
}

func (s *interfaceWatchState) applyStatisticsMap(m map[string]any, ts time.Time) bool {
	// Unwrap optional container key if SR Linux returned {"srl_nokia-interfaces:statistics": {...}}.
	if inner, ok := jsonSubMap(m, "statistics"); ok {
		m = inner
	}
	changed := false
	if raw, ok := findField(m, "in-octets"); ok {
		if u, ok := jsonAnyToUint64(raw); ok {
			s.applyInOctets(u, ts)
			changed = true
		}
	}
	if raw, ok := findField(m, "out-octets"); ok {
		if u, ok := jsonAnyToUint64(raw); ok {
			s.applyOutOctets(u, ts)
			changed = true
		}
	}
	if raw, ok := findField(m, "in-error-packets"); ok {
		if u, ok := jsonAnyToUint64(raw); ok {
			s.inErrors = u
			changed = true
		}
	}
	if raw, ok := findField(m, "out-error-packets"); ok {
		if u, ok := jsonAnyToUint64(raw); ok {
			s.outErrors = u
			changed = true
		}
	}
	if raw, ok := findField(m, "in-discarded-packets"); ok {
		if u, ok := jsonAnyToUint64(raw); ok {
			s.inDiscards = u
			changed = true
		}
	}
	if raw, ok := findField(m, "out-discarded-packets"); ok {
		if u, ok := jsonAnyToUint64(raw); ok {
			s.outDiscards = u
			changed = true
		}
	}
	return changed
}

func (s *interfaceWatchState) applyStatisticsLeaf(leaf string, val *gnmi.TypedValue, ts time.Time) bool {
	u, ok := typedValueToUint64(val)
	if !ok {
		return false
	}
	switch leaf {
	case "in-octets":
		s.applyInOctets(u, ts)
		return true
	case "out-octets":
		s.applyOutOctets(u, ts)
		return true
	case "in-error-packets":
		s.inErrors = u
		return true
	case "out-error-packets":
		s.outErrors = u
		return true
	case "in-discarded-packets":
		s.inDiscards = u
		return true
	case "out-discarded-packets":
		s.outDiscards = u
		return true
	}
	return false
}

func (s *interfaceWatchState) applyLLDPUpdate(relElems []*gnmi.PathElem, val *gnmi.TypedValue) bool {
	// relElems starts after "lldp", e.g. [interface[name=...], neighbor[id=...], system-name]
	if idx := findElemIndex(relElems, "interface"); idx >= 0 {
		if ifKey := elemKeyValue(relElems[idx], "name"); ifKey != "" && ifKey != "*" && ifKey != s.name {
			return false
		}
		relElems = relElems[idx+1:]
	}

	if len(relElems) == 0 {
		if decoded, ok := typedValueToJSON(val); ok {
			if m, ok := decoded.(map[string]any); ok {
				return s.applyLLDPContainer(m)
			}
		}
		return false
	}

	nbIdx := findElemIndex(relElems, "neighbor")
	if nbIdx < 0 {
		return false
	}

	nbID := elemKeyValue(relElems[nbIdx], "id")
	tail := relElems[nbIdx+1:]

	if len(tail) == 0 {
		decoded, ok := typedValueToJSON(val)
		if !ok {
			return false
		}
		return s.applyLLDPNeighborJSON(nbID, decoded)
	}

	if nbID == "" {
		return false
	}
	nb := s.ensureLLDPNeighbor(nbID)
	leaf := stripModulePrefix(tail[0].GetName())
	switch leaf {
	case "system-name":
		if str, ok := typedValueToString(val); ok {
			nb.SystemName = str
			return true
		}
	case "port-id":
		if str, ok := typedValueToString(val); ok {
			nb.PortID = str
			return true
		}
	case "port-description":
		if str, ok := typedValueToString(val); ok {
			nb.PortDescription = str
			return true
		}
	case "management-address":
		// Handle key on management-address[address=...] OR scalar/JSON value.
		if addrKey := elemKeyValue(tail[0], "address"); addrKey != "" {
			s.addLLDPMgmtAddress(nbID, addrKey)
			return true
		}
		if len(tail) >= 2 && stripModulePrefix(tail[1].GetName()) == "address" {
			if str, ok := typedValueToString(val); ok && str != "" {
				s.addLLDPMgmtAddress(nbID, str)
				return true
			}
		}
		if decoded, ok := typedValueToJSON(val); ok {
			return s.applyLLDPMgmtJSON(nbID, decoded)
		}
		if str, ok := typedValueToString(val); ok && str != "" {
			s.addLLDPMgmtAddress(nbID, str)
			return true
		}
	}
	return false
}

func (s *interfaceWatchState) applyLLDPContainer(m map[string]any) bool {
	changed := false
	if ifList := jsonSliceOfMaps(m, "interface"); len(ifList) > 0 {
		for _, iface := range ifList {
			if name := jsonString(iface, "name"); name == "" || name == s.name {
				for _, nb := range jsonSliceOfMaps(iface, "neighbor") {
					if s.applyLLDPNeighborMap("", nb) {
						changed = true
					}
				}
			}
		}
		return changed
	}
	for _, nb := range jsonSliceOfMaps(m, "neighbor") {
		if s.applyLLDPNeighborMap("", nb) {
			changed = true
		}
	}
	return changed
}

func (s *interfaceWatchState) applyLLDPNeighborJSON(keyID string, decoded any) bool {
	changed := false
	switch v := decoded.(type) {
	case []any:
		for _, item := range v {
			if m, ok := item.(map[string]any); ok {
				if s.applyLLDPNeighborMap("", m) {
					changed = true
				}
			}
		}
	case map[string]any:
		if items := jsonSliceOfMaps(v, "neighbor"); len(items) > 0 {
			for _, m := range items {
				if s.applyLLDPNeighborMap("", m) {
					changed = true
				}
			}
			return changed
		}
		return s.applyLLDPNeighborMap(keyID, v)
	}
	return changed
}

func (s *interfaceWatchState) applyLLDPNeighborMap(keyID string, m map[string]any) bool {
	id := firstNonEmpty(keyID, jsonString(m, "id"))
	if id == "" {
		sysName := jsonString(m, "system-name")
		portID := jsonString(m, "port-id")
		if sysName == "" && portID == "" {
			return false
		}
		id = sysName + "|" + portID
	}
	nb := s.ensureLLDPNeighbor(id)
	changed := false
	if v := jsonString(m, "system-name"); v != "" {
		nb.SystemName = v
		changed = true
	}
	if v := jsonString(m, "port-id"); v != "" {
		nb.PortID = v
		changed = true
	}
	if _, ok := findField(m, "port-description"); ok {
		nb.PortDescription = jsonString(m, "port-description")
		changed = true
	}
	if rawMgmt, ok := findField(m, "management-address"); ok {
		if s.applyLLDPMgmtJSON(id, rawMgmt) {
			changed = true
		}
	}
	return changed
}

func (s *interfaceWatchState) applyLLDPMgmtJSON(nbID string, raw any) bool {
	changed := false
	switch v := raw.(type) {
	case string:
		if v != "" {
			s.addLLDPMgmtAddress(nbID, v)
			return true
		}
	case map[string]any:
		if addr := jsonString(v, "address"); addr != "" {
			s.addLLDPMgmtAddress(nbID, addr)
			return true
		}
	case []any:
		for _, item := range v {
			switch elem := item.(type) {
			case string:
				if elem != "" {
					s.addLLDPMgmtAddress(nbID, elem)
					changed = true
				}
			case map[string]any:
				if addr := jsonString(elem, "address"); addr != "" {
					s.addLLDPMgmtAddress(nbID, addr)
					changed = true
				}
			}
		}
	}
	return changed
}

func (s *interfaceWatchState) ensureLLDPNeighbor(id string) *model.LLDPNeighbor {
	if nb, ok := s.lldp[id]; ok {
		return nb
	}
	nb := &model.LLDPNeighbor{}
	s.lldp[id] = nb
	return nb
}

func (s *interfaceWatchState) addLLDPMgmtAddress(nbID, addr string) {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return
	}
	nb := s.ensureLLDPNeighbor(nbID)
	set := s.lldpMgmt[nbID]
	if set == nil {
		set = make(map[string]struct{})
		s.lldpMgmt[nbID] = set
	}
	set[addr] = struct{}{}
	nb.MgmtAddress = pickPrimaryMgmtAddress(set)
}

func pickPrimaryMgmtAddress(set map[string]struct{}) string {
	if len(set) == 0 {
		return ""
	}
	addrs := make([]string, 0, len(set))
	for a := range set {
		addrs = append(addrs, a)
	}
	sort.Slice(addrs, func(i, j int) bool {
		return peerAddressLess(addrs[i], addrs[j])
	})
	return addrs[0]
}

// -----------------------------------------------------------------------------
// BGP live watcher
// -----------------------------------------------------------------------------

func (p *GNMIProvider) runBGPWatch(ctx context.Context, target model.WatchTarget, ch chan model.LiveUpdate) {
	state := newBGPWatchState(target.NetworkInstance)

	// Step 1: Fast initial snapshot via Get so the UI renders in <50ms.
	if err := p.seedBGPSnapshot(ctx, state); err != nil {
		if ctx.Err() != nil {
			return
		}
		if isAuthError(err) {
			sendLatest(ch, model.LiveUpdate{Target: target, Err: err})
			return
		}
	} else if state.hasData {
		sendLatest(ch, model.LiveUpdate{
			Target: target,
			BGP:    state.snapshot(),
			Synced: false,
		})
	}

	if ctx.Err() != nil {
		return
	}

	// Step 2: Open STREAM subscription (prefer ON_CHANGE, fallback to TARGET_DEFINED if rejected).
	modes := []gnmi.SubscriptionMode{
		gnmi.SubscriptionMode_ON_CHANGE,
		gnmi.SubscriptionMode_TARGET_DEFINED,
	}

	for i, mode := range modes {
		req := buildBGPSubscribeRequest(target.NetworkInstance, mode)
		fallback, err := p.streamBGP(ctx, target, state, req, ch)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			return
		}
		if fallback && i+1 < len(modes) {
			continue
		}
		sendLatest(ch, model.LiveUpdate{
			Target: target,
			Err:    formatGNMIError(p.backendName, err),
		})
		return
	}
}

func (p *GNMIProvider) seedBGPSnapshot(ctx context.Context, state *bgpWatchState) error {
	snapCtx, cancel := context.WithTimeout(ctx, watchSnapshotTimeout)
	defer cancel()

	ni := state.networkInstance
	paths := []*gnmi.Path{
		bgpPath(ni, "router-id"),
		bgpPath(ni, "autonomous-system"),
		bgpPath(ni, "neighbor"),
	}

	resp, err := p.gnmiGet(snapCtx, paths, gnmi.GetRequest_ALL)
	if err != nil {
		if isAuthError(err) || snapCtx.Err() != nil {
			return err
		}
		if !isNotFoundLike(err) {
			resp, err = p.gnmiGet(snapCtx, paths, gnmi.GetRequest_STATE)
			if err != nil && !isNotFoundLike(err) {
				if isAuthError(err) {
					return err
				}
			}
		}
	}
	if resp != nil {
		for _, n := range resp.GetNotification() {
			state.applyNotification(n)
		}
	}
	return nil
}

func bgpPath(ni string, tail ...string) *gnmi.Path {
	elems := make([]*gnmi.PathElem, 0, 3+len(tail))
	elems = append(elems,
		&gnmi.PathElem{Name: "network-instance", Key: map[string]string{"name": ni}},
		&gnmi.PathElem{Name: "protocols"},
		&gnmi.PathElem{Name: "bgp"},
	)
	for _, seg := range tail {
		elems = append(elems, &gnmi.PathElem{Name: seg})
	}
	return &gnmi.Path{Elem: elems}
}

func buildBGPSubscribeRequest(ni string, mode gnmi.SubscriptionMode) *gnmi.SubscribeRequest {
	return &gnmi.SubscribeRequest{
		Request: &gnmi.SubscribeRequest_Subscribe{
			Subscribe: &gnmi.SubscriptionList{
				Mode:     gnmi.SubscriptionList_STREAM,
				Encoding: gnmi.Encoding_JSON_IETF,
				Subscription: []*gnmi.Subscription{
					{Path: bgpPath(ni, "router-id"), Mode: mode},
					{Path: bgpPath(ni, "autonomous-system"), Mode: mode},
					{Path: bgpPath(ni, "neighbor"), Mode: mode},
				},
			},
		},
	}
}

func (p *GNMIProvider) streamBGP(
	ctx context.Context,
	target model.WatchTarget,
	state *bgpWatchState,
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
				Target: target,
				BGP:    state.snapshot(),
				Synced: true,
			})

		case *gnmi.SubscribeResponse_Update:
			changed := state.applyNotification(body.Update)
			if synced && changed {
				sendLatest(ch, model.LiveUpdate{
					Target: target,
					BGP:    state.snapshot(),
					Synced: true,
				})
			}
		}
	}
}

// -----------------------------------------------------------------------------
// BGP state accumulator
// -----------------------------------------------------------------------------

type bgpAFIRoutes struct {
	received uint64
	active   uint64
	sent     uint64
}

type bgpNeighborAccum struct {
	neighbor       model.LiveBGPNeighbor
	afi            map[string]*bgpAFIRoutes
	directReceived uint64
	directActive   uint64
	directSent     uint64
}

type bgpWatchState struct {
	networkInstance  string
	routerID         string
	autonomousSystem uint32
	neighbors        map[string]*bgpNeighborAccum
	hasData          bool
	updatedAt        time.Time
}

func newBGPWatchState(ni string) *bgpWatchState {
	return &bgpWatchState{
		networkInstance: ni,
		neighbors:       make(map[string]*bgpNeighborAccum),
	}
}

func (s *bgpWatchState) ensureNeighbor(peerAddr string) *bgpNeighborAccum {
	if acc, ok := s.neighbors[peerAddr]; ok {
		return acc
	}
	acc := &bgpNeighborAccum{
		neighbor: model.LiveBGPNeighbor{PeerAddress: peerAddr},
		afi:      make(map[string]*bgpAFIRoutes),
	}
	s.neighbors[peerAddr] = acc
	return acc
}

func (acc *bgpNeighborAccum) ensureAFI(afiName string) *bgpAFIRoutes {
	if r, ok := acc.afi[afiName]; ok {
		return r
	}
	r := &bgpAFIRoutes{}
	acc.afi[afiName] = r
	return r
}

func (s *bgpWatchState) snapshot() *model.LiveBGPState {
	neighbors := make([]model.LiveBGPNeighbor, 0, len(s.neighbors))
	for _, acc := range s.neighbors {
		if acc == nil {
			continue
		}
		nb := acc.neighbor
		if len(acc.afi) > 0 {
			var rx, act, tx uint64
			for _, r := range acc.afi {
				rx += r.received
				act += r.active
				tx += r.sent
			}
			nb.ReceivedRoutes = rx
			nb.ActiveRoutes = act
			nb.SentRoutes = tx
		} else {
			nb.ReceivedRoutes = acc.directReceived
			nb.ActiveRoutes = acc.directActive
			nb.SentRoutes = acc.directSent
		}
		neighbors = append(neighbors, nb)
	}

	sort.Slice(neighbors, func(i, j int) bool {
		return peerAddressLess(neighbors[i].PeerAddress, neighbors[j].PeerAddress)
	})

	ts := s.updatedAt
	if ts.IsZero() {
		ts = time.Now()
	}

	return &model.LiveBGPState{
		NetworkInstance:  s.networkInstance,
		RouterID:         s.routerID,
		AutonomousSystem: s.autonomousSystem,
		Neighbors:        neighbors,
		UpdatedAt:        ts,
	}
}

func (s *bgpWatchState) applyNotification(notif *gnmi.Notification) bool {
	if notif == nil {
		return false
	}
	ts := notificationTimestamp(notif)
	prefixElems := notif.GetPrefix().GetElem()
	changed := false

	for _, delPath := range notif.GetDelete() {
		elems := combineElems(prefixElems, delPath.GetElem())
		if s.applyDelete(elems) {
			changed = true
		}
	}

	for _, upd := range notif.GetUpdate() {
		elems := combineElems(prefixElems, upd.GetPath().GetElem())
		if s.applyUpdate(elems, upd.GetVal()) {
			changed = true
		}
	}

	if changed {
		s.hasData = true
		s.updatedAt = ts
	}
	return changed
}

func (s *bgpWatchState) applyDelete(elems []*gnmi.PathElem) bool {
	if niIdx := findElemIndex(elems, "network-instance"); niIdx >= 0 {
		if niKey := elemKeyValue(elems[niIdx], "name"); niKey != "" && niKey != "*" && niKey != s.networkInstance {
			return false
		}
	}
	bgpIdx := findElemIndex(elems, "bgp")
	if bgpIdx < 0 {
		return false
	}
	tail := elems[bgpIdx+1:]
	if len(tail) == 0 {
		if len(s.neighbors) > 0 || s.routerID != "" || s.autonomousSystem != 0 {
			s.neighbors = make(map[string]*bgpNeighborAccum)
			s.routerID = ""
			s.autonomousSystem = 0
			return true
		}
		return false
	}
	if stripModulePrefix(tail[0].GetName()) != "neighbor" {
		return false
	}
	peerAddr := elemKeyValue(tail[0], "peer-address")
	if peerAddr == "" {
		if len(s.neighbors) > 0 {
			s.neighbors = make(map[string]*bgpNeighborAccum)
			return true
		}
		return false
	}
	if len(tail) == 1 {
		_, existed := s.neighbors[peerAddr]
		delete(s.neighbors, peerAddr)
		return existed
	}
	acc, ok := s.neighbors[peerAddr]
	if !ok {
		return false
	}
	sub := stripModulePrefix(tail[1].GetName())
	switch sub {
	case "description":
		acc.neighbor.Description = ""
		return true
	case "last-established":
		acc.neighbor.LastEstablished = ""
		return true
	case "afi-safi":
		afiName := elemKeyValue(tail[1], "afi-safi-name")
		if afiName == "" {
			acc.afi = make(map[string]*bgpAFIRoutes)
			return true
		}
		if len(tail) == 2 {
			_, existed := acc.afi[afiName]
			delete(acc.afi, afiName)
			return existed
		}
	}
	return false
}

func (s *bgpWatchState) applyUpdate(elems []*gnmi.PathElem, val *gnmi.TypedValue) bool {
	if val == nil {
		return false
	}
	if niIdx := findElemIndex(elems, "network-instance"); niIdx >= 0 {
		if niKey := elemKeyValue(elems[niIdx], "name"); niKey != "" && niKey != "*" && niKey != s.networkInstance {
			return false
		}
	}

	bgpIdx := findElemIndex(elems, "bgp")
	if bgpIdx < 0 {
		return false
	}
	tail := elems[bgpIdx+1:]

	if len(tail) == 0 {
		decoded, ok := typedValueToJSON(val)
		if !ok {
			return false
		}
		if m, ok := decoded.(map[string]any); ok {
			return s.applyBGPObject(m)
		}
		return false
	}

	first := stripModulePrefix(tail[0].GetName())
	switch first {
	case "router-id":
		if str, ok := typedValueToString(val); ok {
			s.routerID = str
			return true
		}
	case "autonomous-system":
		if u, ok := typedValueToUint64(val); ok {
			s.autonomousSystem = uint32(u)
			return true
		}
	case "neighbor":
		return s.applyNeighborPath(tail, val)
	}
	return false
}

func (s *bgpWatchState) applyBGPObject(m map[string]any) bool {
	if inner, ok := jsonSubMap(m, "bgp"); ok {
		m = inner
	}
	changed := false
	if v := jsonString(m, "router-id"); v != "" {
		s.routerID = v
		changed = true
	}
	if raw, ok := findField(m, "autonomous-system"); ok {
		if u, ok := jsonAnyToUint64(raw); ok {
			s.autonomousSystem = uint32(u)
			changed = true
		}
	}
	for _, nbMap := range jsonSliceOfMaps(m, "neighbor") {
		if s.applyNeighborMap("", nbMap) {
			changed = true
		}
	}
	return changed
}

func (s *bgpWatchState) applyNeighborPath(tail []*gnmi.PathElem, val *gnmi.TypedValue) bool {
	peerAddr := elemKeyValue(tail[0], "peer-address")

	if len(tail) == 1 {
		decoded, ok := typedValueToJSON(val)
		if !ok {
			return false
		}
		return s.applyNeighborJSON(peerAddr, decoded)
	}

	if peerAddr == "" {
		return false
	}
	acc := s.ensureNeighbor(peerAddr)
	sub := stripModulePrefix(tail[1].GetName())

	switch sub {
	case "peer-address":
		if str, ok := typedValueToString(val); ok && str != "" {
			acc.neighbor.PeerAddress = str
			return true
		}
	case "peer-as":
		if u, ok := typedValueToUint64(val); ok {
			acc.neighbor.PeerAS = uint32(u)
			return true
		}
	case "peer-group":
		if str, ok := typedValueToString(val); ok {
			acc.neighbor.PeerGroup = str
			return true
		}
	case "session-state":
		if str, ok := typedValueToString(val); ok {
			acc.neighbor.SessionState = stripModulePrefix(str)
			return true
		}
	case "last-established":
		if str, ok := typedValueToString(val); ok {
			acc.neighbor.LastEstablished = str
			return true
		}
	case "description":
		if str, ok := typedValueToString(val); ok {
			acc.neighbor.Description = str
			return true
		}
	case "received-routes":
		if u, ok := typedValueToUint64(val); ok {
			acc.directReceived = u
			return true
		}
	case "active-routes":
		if u, ok := typedValueToUint64(val); ok {
			acc.directActive = u
			return true
		}
	case "sent-routes":
		if u, ok := typedValueToUint64(val); ok {
			acc.directSent = u
			return true
		}
	case "afi-safi":
		afiName := elemKeyValue(tail[1], "afi-safi-name")
		if len(tail) == 2 {
			decoded, ok := typedValueToJSON(val)
			if !ok {
				return false
			}
			return acc.applyAFISafiJSON(afiName, decoded)
		}
		if afiName == "" {
			afiName = "default"
		}
		leaf := stripModulePrefix(tail[2].GetName())
		if u, ok := typedValueToUint64(val); ok {
			r := acc.ensureAFI(afiName)
			switch leaf {
			case "received-routes":
				r.received = u
				return true
			case "active-routes":
				r.active = u
				return true
			case "sent-routes":
				r.sent = u
				return true
			}
		}
	}

	return false
}

func (s *bgpWatchState) applyNeighborJSON(keyAddr string, decoded any) bool {
	changed := false
	switch v := decoded.(type) {
	case []any:
		for _, item := range v {
			if m, ok := item.(map[string]any); ok {
				if s.applyNeighborMap("", m) {
					changed = true
				}
			}
		}
	case map[string]any:
		if items := jsonSliceOfMaps(v, "neighbor"); len(items) > 0 {
			for _, m := range items {
				if s.applyNeighborMap("", m) {
					changed = true
				}
			}
			return changed
		}
		return s.applyNeighborMap(keyAddr, v)
	}
	return changed
}

func (s *bgpWatchState) applyNeighborMap(keyAddr string, m map[string]any) bool {
	peerAddr := firstNonEmpty(keyAddr, jsonString(m, "peer-address"))
	if peerAddr == "" {
		return false
	}
	acc := s.ensureNeighbor(peerAddr)
	changed := true

	if raw, ok := findField(m, "peer-as"); ok {
		if u, ok := jsonAnyToUint64(raw); ok {
			acc.neighbor.PeerAS = uint32(u)
		}
	}
	if v := jsonString(m, "peer-group"); v != "" {
		acc.neighbor.PeerGroup = v
	}
	if v := stripModulePrefix(jsonString(m, "session-state")); v != "" {
		acc.neighbor.SessionState = v
	}
	if v := jsonString(m, "last-established"); v != "" {
		acc.neighbor.LastEstablished = v
	}
	if _, ok := findField(m, "description"); ok {
		acc.neighbor.Description = jsonString(m, "description")
	}
	if raw, ok := findField(m, "received-routes"); ok {
		if u, ok := jsonAnyToUint64(raw); ok {
			acc.directReceived = u
		}
	}
	if raw, ok := findField(m, "active-routes"); ok {
		if u, ok := jsonAnyToUint64(raw); ok {
			acc.directActive = u
		}
	}
	if raw, ok := findField(m, "sent-routes"); ok {
		if u, ok := jsonAnyToUint64(raw); ok {
			acc.directSent = u
		}
	}

	for _, afiMap := range jsonSliceOfMaps(m, "afi-safi") {
		acc.applyAFISafiMap("", afiMap)
	}

	return changed
}

func (acc *bgpNeighborAccum) applyAFISafiJSON(keyName string, decoded any) bool {
	changed := false
	switch v := decoded.(type) {
	case []any:
		for _, item := range v {
			if m, ok := item.(map[string]any); ok {
				if acc.applyAFISafiMap("", m) {
					changed = true
				}
			}
		}
	case map[string]any:
		if items := jsonSliceOfMaps(v, "afi-safi"); len(items) > 0 {
			for _, m := range items {
				if acc.applyAFISafiMap("", m) {
					changed = true
				}
			}
			return changed
		}
		return acc.applyAFISafiMap(keyName, v)
	}
	return changed
}

func (acc *bgpNeighborAccum) applyAFISafiMap(keyName string, m map[string]any) bool {
	afiName := firstNonEmpty(keyName, stripModulePrefix(jsonString(m, "afi-safi-name")))
	if afiName == "" {
		return false
	}
	var changed bool
	r := acc.ensureAFI(afiName)
	if raw, ok := findField(m, "received-routes"); ok {
		if u, ok := jsonAnyToUint64(raw); ok {
			r.received = u
			changed = true
		}
	}
	if raw, ok := findField(m, "active-routes"); ok {
		if u, ok := jsonAnyToUint64(raw); ok {
			r.active = u
			changed = true
		}
	}
	if raw, ok := findField(m, "sent-routes"); ok {
		if u, ok := jsonAnyToUint64(raw); ok {
			r.sent = u
			changed = true
		}
	}
	return changed
}

// -----------------------------------------------------------------------------
// TypedValue, path, and sorting helpers for Subscribe notifications
// -----------------------------------------------------------------------------

func findElemIndex(elems []*gnmi.PathElem, target string) int {
	return findElemIndexFrom(elems, target, 0)
}

func findElemIndexFrom(elems []*gnmi.PathElem, target string, start int) int {
	for i := start; i < len(elems); i++ {
		if stripModulePrefix(elems[i].GetName()) == target {
			return i
		}
	}
	return -1
}

func elemKeyValue(elem *gnmi.PathElem, keyName string) string {
	if elem == nil {
		return ""
	}
	keys := elem.GetKey()
	if v := keys[keyName]; v != "" && v != "*" {
		return v
	}
	if len(keys) == 1 {
		for _, v := range keys {
			if v != "" && v != "*" {
				return v
			}
		}
	}
	return ""
}

func relElemNames(elems []*gnmi.PathElem) []string {
	if len(elems) == 0 {
		return nil
	}
	out := make([]string, len(elems))
	for i, e := range elems {
		out[i] = stripModulePrefix(e.GetName())
	}
	return out
}

func mustFindField(m map[string]any, key string) any {
	v, _ := findField(m, key)
	return v
}

func jsonSubMap(m map[string]any, key string) (map[string]any, bool) {
	v, ok := findField(m, key)
	if !ok || v == nil {
		return nil, false
	}
	sub, ok := v.(map[string]any)
	return sub, ok
}

func typedValueToJSON(tv *gnmi.TypedValue) (any, bool) {
	if tv == nil {
		return nil, false
	}
	var raw []byte
	switch v := tv.GetValue().(type) {
	case *gnmi.TypedValue_JsonIetfVal:
		raw = v.JsonIetfVal
	case *gnmi.TypedValue_JsonVal:
		raw = v.JsonVal
	default:
		return nil, false
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var out any
	if err := dec.Decode(&out); err != nil {
		return nil, false
	}
	return out, true
}

func typedValueToString(tv *gnmi.TypedValue) (string, bool) {
	if tv == nil {
		return "", false
	}
	switch v := tv.GetValue().(type) {
	case *gnmi.TypedValue_StringVal:
		return v.StringVal, true
	case *gnmi.TypedValue_AsciiVal:
		return v.AsciiVal, true
	case *gnmi.TypedValue_UintVal:
		return strconv.FormatUint(v.UintVal, 10), true
	case *gnmi.TypedValue_IntVal:
		return strconv.FormatInt(v.IntVal, 10), true
	case *gnmi.TypedValue_BoolVal:
		return strconv.FormatBool(v.BoolVal), true
	case *gnmi.TypedValue_DoubleVal:
		return strconv.FormatFloat(v.DoubleVal, 'f', -1, 64), true
	case *gnmi.TypedValue_FloatVal:
		return strconv.FormatFloat(float64(v.FloatVal), 'f', -1, 32), true
	case *gnmi.TypedValue_JsonIetfVal, *gnmi.TypedValue_JsonVal:
		decoded, ok := typedValueToJSON(tv)
		if !ok || decoded == nil {
			return "", false
		}
		switch d := decoded.(type) {
		case string:
			return d, true
		case json.Number:
			return d.String(), true
		case bool:
			return strconv.FormatBool(d), true
		case float64:
			return strconv.FormatFloat(d, 'f', -1, 64), true
		default:
			return "", false
		}
	default:
		return "", false
	}
}

func typedValueToUint64(tv *gnmi.TypedValue) (uint64, bool) {
	if tv == nil {
		return 0, false
	}
	switch v := tv.GetValue().(type) {
	case *gnmi.TypedValue_UintVal:
		return v.UintVal, true
	case *gnmi.TypedValue_IntVal:
		if v.IntVal < 0 {
			return 0, false
		}
		return uint64(v.IntVal), true
	case *gnmi.TypedValue_StringVal:
		u, err := strconv.ParseUint(strings.TrimSpace(v.StringVal), 10, 64)
		return u, err == nil
	case *gnmi.TypedValue_AsciiVal:
		u, err := strconv.ParseUint(strings.TrimSpace(v.AsciiVal), 10, 64)
		return u, err == nil
	case *gnmi.TypedValue_DoubleVal:
		if v.DoubleVal < 0 {
			return 0, false
		}
		return uint64(v.DoubleVal), true
	case *gnmi.TypedValue_FloatVal:
		if v.FloatVal < 0 {
			return 0, false
		}
		return uint64(v.FloatVal), true
	case *gnmi.TypedValue_JsonIetfVal, *gnmi.TypedValue_JsonVal:
		decoded, ok := typedValueToJSON(tv)
		if !ok {
			return 0, false
		}
		return jsonAnyToUint64(decoded)
	default:
		return 0, false
	}
}

func typedValueToInt(tv *gnmi.TypedValue) (int, bool) {
	if tv == nil {
		return 0, false
	}
	switch v := tv.GetValue().(type) {
	case *gnmi.TypedValue_IntVal:
		return int(v.IntVal), true
	case *gnmi.TypedValue_UintVal:
		return int(v.UintVal), true
	case *gnmi.TypedValue_StringVal:
		n, err := strconv.Atoi(strings.TrimSpace(v.StringVal))
		return n, err == nil
	case *gnmi.TypedValue_AsciiVal:
		n, err := strconv.Atoi(strings.TrimSpace(v.AsciiVal))
		return n, err == nil
	case *gnmi.TypedValue_JsonIetfVal, *gnmi.TypedValue_JsonVal:
		decoded, ok := typedValueToJSON(tv)
		if !ok {
			return 0, false
		}
		return jsonAnyToInt(decoded)
	default:
		return 0, false
	}
}

func jsonAnyToUint64(raw any) (uint64, bool) {
	switch v := raw.(type) {
	case json.Number:
		if u, err := strconv.ParseUint(strings.TrimSpace(v.String()), 10, 64); err == nil {
			return u, true
		}
		if f, err := v.Float64(); err == nil && f >= 0 {
			return uint64(f), true
		}
		return 0, false
	case string:
		u, err := strconv.ParseUint(strings.TrimSpace(v), 10, 64)
		return u, err == nil
	case float64:
		if v < 0 {
			return 0, false
		}
		return uint64(v), true
	case int64:
		if v < 0 {
			return 0, false
		}
		return uint64(v), true
	case uint64:
		return v, true
	case int:
		if v < 0 {
			return 0, false
		}
		return uint64(v), true
	default:
		return 0, false
	}
}

func jsonAnyToInt(raw any) (int, bool) {
	switch v := raw.(type) {
	case json.Number:
		if i, err := v.Int64(); err == nil {
			return int(i), true
		}
		if f, err := v.Float64(); err == nil {
			return int(f), true
		}
		return 0, false
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(v))
		return n, err == nil
	case float64:
		return int(v), true
	case int64:
		return int(v), true
	case uint64:
		return int(v), true
	case int:
		return v, true
	default:
		return 0, false
	}
}

// peerAddressLess sorts IP addresses naturally (IPv4 before IPv6, numeric order)
// with naturalLess fallback for non-IP strings.
func peerAddressLess(a, b string) bool {
	ipa, errA := netip.ParseAddr(a)
	ipb, errB := netip.ParseAddr(b)
	if errA == nil && errB == nil {
		if ipa.Is4() != ipb.Is4() {
			return ipa.Is4()
		}
		return ipa.Compare(ipb) < 0
	}
	return naturalLess(a, b)
}
