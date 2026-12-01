package datastore

import (
	"context"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"srl-hud/internal/model"
)

type mockStreamGNMIServer struct {
	gnmi.UnimplementedGNMIServer

	expectedUser string
	expectedPass string

	mu               sync.Mutex
	getHandler       func(ctx context.Context, req *gnmi.GetRequest) (*gnmi.GetResponse, error)
	subscribeHandler func(stream gnmi.GNMI_SubscribeServer) error
	subscribeCalls   atomic.Int32
	activeStreams    atomic.Int32
}

func (s *mockStreamGNMIServer) checkAuth(ctx context.Context) error {
	if s.expectedUser == "" && s.expectedPass == "" {
		return nil
	}
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return status.Error(codes.Unauthenticated, "Missing credentials")
	}
	users := md.Get("username")
	passes := md.Get("password")
	if len(users) == 0 || users[0] == "" {
		return status.Error(codes.Unauthenticated, "Missing username")
	}
	if users[0] != s.expectedUser || len(passes) == 0 || passes[0] != s.expectedPass {
		return status.Error(codes.Unauthenticated, "Invalid credentials")
	}
	return nil
}

func (s *mockStreamGNMIServer) Get(ctx context.Context, req *gnmi.GetRequest) (*gnmi.GetResponse, error) {
	if err := s.checkAuth(ctx); err != nil {
		return nil, err
	}
	s.mu.Lock()
	h := s.getHandler
	s.mu.Unlock()
	if h != nil {
		return h(ctx, req)
	}
	return defaultMockSRLinuxHandler(ctx, req)
}

func (s *mockStreamGNMIServer) Subscribe(stream gnmi.GNMI_SubscribeServer) error {
	s.subscribeCalls.Add(1)
	if err := s.checkAuth(stream.Context()); err != nil {
		return err
	}
	s.activeStreams.Add(1)
	defer s.activeStreams.Add(-1)

	s.mu.Lock()
	h := s.subscribeHandler
	s.mu.Unlock()
	if h != nil {
		return h(stream)
	}
	<-stream.Context().Done()
	return stream.Context().Err()
}

func startMockStreamServer(t *testing.T, user, pass string) (string, *mockStreamGNMIServer, func()) {
	t.Helper()
	dir := t.TempDir()
	sockPath := filepath.Join(dir, "sr_grpc_server_insecure-mgmt")
	lis, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix %s: %v", sockPath, err)
	}

	srv := grpc.NewServer()
	mock := &mockStreamGNMIServer{
		expectedUser: user,
		expectedPass: pass,
	}
	gnmi.RegisterGNMIServer(srv, mock)

	go func() {
		_ = srv.Serve(lis)
	}()

	cleanup := func() {
		srv.Stop()
		_ = lis.Close()
		_ = os.Remove(sockPath)
	}
	return sockPath, mock, cleanup
}

func mustPath(t *testing.T, raw string) *gnmi.Path {
	t.Helper()
	p, err := parseGNMIPath(raw)
	if err != nil {
		t.Fatalf("parseGNMIPath(%q): %v", raw, err)
	}
	return p
}

func waitForUpdate(t *testing.T, ch <-chan model.LiveUpdate, timeout time.Duration, pred func(model.LiveUpdate) bool) model.LiveUpdate {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case upd, ok := <-ch:
			if !ok {
				t.Fatalf("watch channel closed before expected update arrived")
			}
			if upd.Err != nil {
				t.Fatalf("unexpected watch error: %v", upd.Err)
			}
			if pred(upd) {
				return upd
			}
		case <-timer.C:
			t.Fatalf("timed out after %v waiting for expected watch update", timeout)
		}
	}
}

func TestConnectWithCredentials(t *testing.T) {
	sockPath, _, cleanup := startMockStreamServer(t, "operator", "TopSecret99!")
	defer cleanup()

	// Ensure env vars do NOT get silently used when explicit credentials fail.
	t.Setenv("SRL_HUD_USER", "operator")
	t.Setenv("SRL_HUD_PASS", "TopSecret99!")

	cfg := Config{SocketPath: sockPath}

	// 1. Valid credentials succeed and connect cleanly.
	p, err := ConnectWithCredentials(cfg, "operator", "TopSecret99!")
	if err != nil {
		t.Fatalf("ConnectWithCredentials valid failed: %v", err)
	}
	if !p.Connected() {
		t.Fatalf("expected provider to be connected")
	}
	if err := p.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	// 2. Wrong password fails with clean auth error.
	pBad, err := ConnectWithCredentials(cfg, "operator", "wrong-pass")
	if err == nil {
		_ = pBad.Close()
		t.Fatalf("expected error for invalid credentials, got nil")
	}
	if !isAuthError(err) {
		t.Fatalf("expected isAuthError(err)==true, got false: %v", err)
	}
	if !strings.Contains(strings.ToLower(err.Error()), "authentication failed") {
		t.Fatalf("expected clean user-friendly auth error, got: %q", err.Error())
	}

	// 3. Empty password must NOT fall back to SRL_HUD_PASS env var.
	pEmpty, err := ConnectWithCredentials(cfg, "operator", "")
	if err == nil {
		_ = pEmpty.Close()
		t.Fatalf("expected error for empty password even when env vars are set")
	}
	if !isAuthError(err) {
		t.Fatalf("expected auth error for empty password, got: %v", err)
	}

	// 4. Missing socket returns error cleanly.
	pMissing, err := ConnectWithCredentials(Config{SocketPath: filepath.Join(t.TempDir(), "does-not-exist")}, "operator", "TopSecret99!")
	if err == nil {
		_ = pMissing.Close()
		t.Fatalf("expected error for missing socket")
	}
}

func TestNoopProviderWatch(t *testing.T) {
	noop := NewNoopProvider("offline test")
	ch, err := noop.Watch(context.Background(), model.WatchTarget{
		Kind:          model.WatchInterface,
		InterfaceName: "ethernet-1/1",
	})
	if err != nil {
		t.Fatalf("NoopProvider.Watch returned unexpected error: %v", err)
	}
	if ch == nil {
		t.Fatalf("NoopProvider.Watch returned nil channel")
	}
	select {
	case _, ok := <-ch:
		if ok {
			t.Fatalf("expected NoopProvider.Watch channel to be closed immediately")
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatalf("expected NoopProvider.Watch channel to be closed immediately")
	}
}

func TestWatchValidation(t *testing.T) {
	sockPath, _, cleanup := startMockStreamServer(t, "admin", "pass")
	defer cleanup()

	p, err := ConnectWithCredentials(Config{SocketPath: sockPath}, "admin", "pass")
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer p.Close()

	if _, err := p.Watch(context.Background(), model.WatchTarget{Kind: model.WatchInterface}); err == nil {
		t.Fatalf("expected error for empty InterfaceName")
	}
	if _, err := p.Watch(context.Background(), model.WatchTarget{Kind: model.WatchBGP}); err == nil {
		t.Fatalf("expected error for empty NetworkInstance")
	}
	if _, err := p.Watch(context.Background(), model.WatchTarget{Kind: "bogus"}); err == nil {
		t.Fatalf("expected error for unsupported WatchKind")
	}
}

func TestWatchInterfaceRealtime(t *testing.T) {
	sockPath, mock, cleanup := startMockStreamServer(t, "admin", "secret")
	defer cleanup()

	// Seed Get response for /interface[name=ethernet-1/1].
	mock.getHandler = func(_ context.Context, req *gnmi.GetRequest) (*gnmi.GetResponse, error) {
		p := req.GetPath()[0]
		norm := pathKeyString(p)
		switch norm {
		case "/system/information/version":
			return &gnmi.GetResponse{
				Notification: []*gnmi.Notification{{
					Update: []*gnmi.Update{{Path: p, Val: mustJSON("v26.7.2")}},
				}},
			}, nil
		case "/interface":
			return &gnmi.GetResponse{
				Notification: []*gnmi.Notification{{
					Timestamp: time.Date(2026, 11, 30, 23, 0, 0, 0, time.UTC).UnixNano(),
					Update: []*gnmi.Update{{
						Path: p,
						Val: mustJSON(map[string]any{
							"name":        "ethernet-1/1",
							"admin-state": "enable",
							"oper-state":  "down",
							"description": "Uplink to spine1",
							"mtu":         9232,
							"ethernet":    map[string]any{"port-speed": "25G"},
							"statistics": map[string]any{
								"in-octets":             "1000",
								"out-octets":            "2000",
								"in-error-packets":      "1",
								"out-error-packets":     "2",
								"in-discarded-packets":  "3",
								"out-discarded-packets": "4",
							},
						}),
					}},
				}},
			}, nil
		case "/system/lldp/interface/neighbor":
			return nil, status.Error(codes.NotFound, "no lldp neighbors")
		default:
			return nil, status.Error(codes.NotFound, "not found")
		}
	}

	stepEvents := make(chan *gnmi.SubscribeResponse, 16)
	var sawStatsSample atomic.Bool
	var sawOnChange atomic.Bool

	mock.subscribeHandler = func(stream gnmi.GNMI_SubscribeServer) error {
		req, err := stream.Recv()
		if err != nil {
			return err
		}
		subList := req.GetSubscribe()
		if subList == nil || subList.GetMode() != gnmi.SubscriptionList_STREAM {
			return status.Error(codes.InvalidArgument, "expected STREAM subscription")
		}
		for _, sub := range subList.GetSubscription() {
			norm := pathKeyString(sub.GetPath())
			if norm == "/interface/statistics" && sub.GetMode() == gnmi.SubscriptionMode_SAMPLE && sub.GetSampleInterval() == uint64(time.Second) {
				sawStatsSample.Store(true)
			}
			if norm == "/interface/oper-state" && sub.GetMode() == gnmi.SubscriptionMode_ON_CHANGE {
				sawOnChange.Store(true)
			}
		}

		// Initial sync response.
		if err := stream.Send(&gnmi.SubscribeResponse{
			Response: &gnmi.SubscribeResponse_SyncResponse{SyncResponse: true},
		}); err != nil {
			return err
		}

		for {
			select {
			case <-stream.Context().Done():
				return stream.Context().Err()
			case msg, ok := <-stepEvents:
				if !ok {
					return nil
				}
				if err := stream.Send(msg); err != nil {
					return err
				}
			}
		}
	}

	p, err := ConnectWithCredentials(Config{SocketPath: sockPath}, "admin", "secret")
	if err != nil {
		t.Fatalf("ConnectWithCredentials: %v", err)
	}
	defer p.Close()

	baseGoroutines := runtime.NumGoroutine()
	ctx, cancel := context.WithCancel(context.Background())

	// Also verify subinterface suffix stripping ("ethernet-1/1.0" -> "ethernet-1/1").
	ch, err := p.Watch(ctx, model.WatchTarget{
		Kind:          model.WatchInterface,
		InterfaceName: "ethernet-1/1.0",
	})
	if err != nil {
		cancel()
		t.Fatalf("Watch: %v", err)
	}

	// 1. Initial Get snapshot arrives immediately with base fields.
	u0 := waitForUpdate(t, ch, 2*time.Second, func(u model.LiveUpdate) bool {
		return u.Interface != nil && u.Interface.OperState == "down" && u.Interface.MTU == 9232
	})
	if u0.Target.InterfaceName != "ethernet-1/1" {
		t.Fatalf("expected normalized interface name ethernet-1/1, got %q", u0.Target.InterfaceName)
	}
	if u0.Interface.Speed != "25G" || u0.Interface.InOctets != 1000 || u0.Interface.OutOctets != 2000 {
		t.Fatalf("unexpected initial snapshot: %+v", u0.Interface)
	}

	// 2. Wait for Synced == true.
	waitForUpdate(t, ch, 2*time.Second, func(u model.LiveUpdate) bool {
		return u.Synced && u.Interface != nil
	})
	if !sawOnChange.Load() || !sawStatsSample.Load() {
		t.Fatalf("expected ON_CHANGE + SAMPLE(1s) subscriptions, sawOnChange=%v sawStatsSample=%v",
			sawOnChange.Load(), sawStatsSample.Load())
	}

	// 3. Push ON_CHANGE oper-state flip: down -> up (scalar StringVal).
	tBase := time.Date(2026, 11, 30, 23, 1, 0, 0, time.UTC)
	stepEvents <- &gnmi.SubscribeResponse{
		Response: &gnmi.SubscribeResponse_Update{
			Update: &gnmi.Notification{
				Timestamp: tBase.UnixNano(),
				Update: []*gnmi.Update{{
					Path: mustPath(t, "/interface[name=ethernet-1/1]/oper-state"),
					Val:  &gnmi.TypedValue{Value: &gnmi.TypedValue_StringVal{StringVal: "up"}},
				}},
			},
		},
	}
	uUp := waitForUpdate(t, ch, 2*time.Second, func(u model.LiveUpdate) bool {
		return u.Interface != nil && u.Interface.OperState == "up"
	})
	if uUp.Interface.AdminState != "enable" {
		t.Fatalf("expected AdminState preserved as enable, got %q", uUp.Interface.AdminState)
	}

	// 4. Push LLDP neighbor add via scalar leaf updates.
	stepEvents <- &gnmi.SubscribeResponse{
		Response: &gnmi.SubscribeResponse_Update{
			Update: &gnmi.Notification{
				Timestamp: tBase.Add(100 * time.Millisecond).UnixNano(),
				Update: []*gnmi.Update{
					{
						Path: mustPath(t, "/system/lldp/interface[name=ethernet-1/1]/neighbor[id=1]/system-name"),
						Val:  &gnmi.TypedValue{Value: &gnmi.TypedValue_StringVal{StringVal: "spine1"}},
					},
					{
						Path: mustPath(t, "/system/lldp/interface[name=ethernet-1/1]/neighbor[id=1]/port-id"),
						Val:  &gnmi.TypedValue{Value: &gnmi.TypedValue_StringVal{StringVal: "ethernet-1/1"}},
					},
					{
						Path: mustPath(t, "/system/lldp/interface[name=ethernet-1/1]/neighbor[id=1]/port-description"),
						Val:  &gnmi.TypedValue{Value: &gnmi.TypedValue_StringVal{StringVal: "to leaf1"}},
					},
					{
						Path: mustPath(t, "/system/lldp/interface[name=ethernet-1/1]/neighbor[id=1]/management-address[address=10.255.0.11]/address"),
						Val:  &gnmi.TypedValue{Value: &gnmi.TypedValue_StringVal{StringVal: "10.255.0.11"}},
					},
				},
			},
		},
	}
	uLLDP := waitForUpdate(t, ch, 2*time.Second, func(u model.LiveUpdate) bool {
		return u.Interface != nil && len(u.Interface.LLDPNeighbors) == 1
	})
	nb := uLLDP.Interface.LLDPNeighbors[0]
	if nb.SystemName != "spine1" || nb.PortID != "ethernet-1/1" || nb.PortDescription != "to leaf1" || nb.MgmtAddress != "10.255.0.11" {
		t.Fatalf("unexpected LLDP neighbor: %+v", nb)
	}

	// 5. Push SAMPLE octet counter baseline at T1 and delta at T1+1s -> verify InBps/OutBps.
	t1 := tBase.Add(1 * time.Second)
	t2 := t1.Add(1 * time.Second)
	stepEvents <- &gnmi.SubscribeResponse{
		Response: &gnmi.SubscribeResponse_Update{
			Update: &gnmi.Notification{
				Timestamp: t1.UnixNano(),
				Update: []*gnmi.Update{
					{
						Path: mustPath(t, "/interface[name=ethernet-1/1]/statistics/in-octets"),
						Val:  &gnmi.TypedValue{Value: &gnmi.TypedValue_UintVal{UintVal: 10000}},
					},
					{
						Path: mustPath(t, "/interface[name=ethernet-1/1]/statistics/out-octets"),
						Val:  &gnmi.TypedValue{Value: &gnmi.TypedValue_UintVal{UintVal: 20000}},
					},
				},
			},
		},
	}
	waitForUpdate(t, ch, 2*time.Second, func(u model.LiveUpdate) bool {
		return u.Interface != nil && u.Interface.InOctets == 10000
	})

	stepEvents <- &gnmi.SubscribeResponse{
		Response: &gnmi.SubscribeResponse_Update{
			Update: &gnmi.Notification{
				Timestamp: t2.UnixNano(),
				Update: []*gnmi.Update{
					{
						Path: mustPath(t, "/interface[name=ethernet-1/1]/statistics/in-octets"),
						Val:  &gnmi.TypedValue{Value: &gnmi.TypedValue_UintVal{UintVal: 110000}},
					},
					{
						Path: mustPath(t, "/interface[name=ethernet-1/1]/statistics/out-octets"),
						Val:  &gnmi.TypedValue{Value: &gnmi.TypedValue_UintVal{UintVal: 70000}},
					},
					{
						Path: mustPath(t, "/interface[name=ethernet-1/1]/statistics/in-error-packets"),
						Val:  &gnmi.TypedValue{Value: &gnmi.TypedValue_UintVal{UintVal: 5}},
					},
					{
						Path: mustPath(t, "/interface[name=ethernet-1/1]/statistics/out-discarded-packets"),
						Val:  &gnmi.TypedValue{Value: &gnmi.TypedValue_UintVal{UintVal: 9}},
					},
				},
			},
		},
	}
	uRate := waitForUpdate(t, ch, 2*time.Second, func(u model.LiveUpdate) bool {
		return u.Interface != nil && u.Interface.InOctets == 110000
	})
	if math.Abs(uRate.Interface.InBps-800000) > 1.0 {
		t.Fatalf("expected InBps ~ 800000, got %.2f", uRate.Interface.InBps)
	}
	if math.Abs(uRate.Interface.OutBps-400000) > 1.0 {
		t.Fatalf("expected OutBps ~ 400000, got %.2f", uRate.Interface.OutBps)
	}
	if uRate.Interface.InErrors != 5 || uRate.Interface.OutDiscards != 9 {
		t.Fatalf("expected InErrors=5 OutDiscards=9, got %d / %d", uRate.Interface.InErrors, uRate.Interface.OutDiscards)
	}

	// 6. Push LLDP neighbor Delete -> verifies neighbor disappears.
	stepEvents <- &gnmi.SubscribeResponse{
		Response: &gnmi.SubscribeResponse_Update{
			Update: &gnmi.Notification{
				Timestamp: t2.Add(500 * time.Millisecond).UnixNano(),
				Delete: []*gnmi.Path{
					mustPath(t, "/system/lldp/interface[name=ethernet-1/1]/neighbor[id=1]"),
				},
			},
		},
	}
	waitForUpdate(t, ch, 2*time.Second, func(u model.LiveUpdate) bool {
		return u.Interface != nil && len(u.Interface.LLDPNeighbors) == 0
	})

	// 7. Cancel context and verify clean channel close & zero stream/goroutine leaks.
	cancel()
	deadline := time.After(2 * time.Second)
drainLoop:
	for {
		select {
		case _, ok := <-ch:
			if !ok {
				break drainLoop
			}
		case <-deadline:
			t.Fatalf("watch channel did not close after context cancellation")
		}
	}

	// Wait briefly for gRPC server stream goroutine to unwind.
	for i := 0; i < 40 && mock.activeStreams.Load() > 0; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if got := mock.activeStreams.Load(); got != 0 {
		t.Fatalf("expected 0 active server streams after cancel, got %d", got)
	}
	// Allow runtime scheduler to settle and verify no runaway goroutine leak.
	time.Sleep(25 * time.Millisecond)
	if after := runtime.NumGoroutine(); after > baseGoroutines+4 {
		t.Fatalf("possible goroutine leak: before=%d after=%d", baseGoroutines, after)
	}
}

func TestWatchInterfaceOnChangeFallbackToTargetDefined(t *testing.T) {
	sockPath, mock, cleanup := startMockStreamServer(t, "admin", "secret")
	defer cleanup()

	mock.getHandler = func(_ context.Context, req *gnmi.GetRequest) (*gnmi.GetResponse, error) {
		p := req.GetPath()[0]
		if pathKeyString(p) == "/system/information/version" {
			return &gnmi.GetResponse{
				Notification: []*gnmi.Notification{{
					Update: []*gnmi.Update{{Path: p, Val: mustJSON("v26.7.2")}},
				}},
			}, nil
		}
		return nil, status.Error(codes.NotFound, "not found")
	}

	var fallbackSeen atomic.Bool
	mock.subscribeHandler = func(stream gnmi.GNMI_SubscribeServer) error {
		req, err := stream.Recv()
		if err != nil {
			return err
		}
		for _, sub := range req.GetSubscribe().GetSubscription() {
			if sub.GetMode() == gnmi.SubscriptionMode_ON_CHANGE {
				return status.Error(codes.InvalidArgument, "ON_CHANGE not supported on path")
			}
			if sub.GetMode() == gnmi.SubscriptionMode_TARGET_DEFINED {
				fallbackSeen.Store(true)
			}
		}

		if err := stream.Send(&gnmi.SubscribeResponse{
			Response: &gnmi.SubscribeResponse_Update{
				Update: &gnmi.Notification{
					Update: []*gnmi.Update{{
						Path: mustPath(t, "/interface[name=ethernet-1/4]/oper-state"),
						Val:  &gnmi.TypedValue{Value: &gnmi.TypedValue_StringVal{StringVal: "up"}},
					}},
				},
			},
		}); err != nil {
			return err
		}
		if err := stream.Send(&gnmi.SubscribeResponse{
			Response: &gnmi.SubscribeResponse_SyncResponse{SyncResponse: true},
		}); err != nil {
			return err
		}
		<-stream.Context().Done()
		return stream.Context().Err()
	}

	p, err := ConnectWithCredentials(Config{SocketPath: sockPath}, "admin", "secret")
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer p.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ch, err := p.Watch(ctx, model.WatchTarget{
		Kind:          model.WatchInterface,
		InterfaceName: "ethernet-1/4",
	})
	if err != nil {
		t.Fatalf("Watch: %v", err)
	}

	upd := waitForUpdate(t, ch, 2*time.Second, func(u model.LiveUpdate) bool {
		return u.Synced && u.Interface != nil && u.Interface.OperState == "up"
	})
	if !fallbackSeen.Load() {
		t.Fatalf("expected fallback to TARGET_DEFINED")
	}
	if mock.subscribeCalls.Load() != 2 {
		t.Fatalf("expected 2 Subscribe RPC attempts (ON_CHANGE then TARGET_DEFINED), got %d", mock.subscribeCalls.Load())
	}
	if upd.Interface.Name != "ethernet-1/4" {
		t.Fatalf("unexpected interface name: %q", upd.Interface.Name)
	}
}

func TestWatchBGPRealtime(t *testing.T) {
	sockPath, mock, cleanup := startMockStreamServer(t, "admin", "secret")
	defer cleanup()

	mock.getHandler = func(_ context.Context, req *gnmi.GetRequest) (*gnmi.GetResponse, error) {
		p := req.GetPath()[0]
		if pathKeyString(p) == "/system/information/version" {
			return &gnmi.GetResponse{
				Notification: []*gnmi.Notification{{
					Update: []*gnmi.Update{{Path: p, Val: mustJSON("v26.7.2")}},
				}},
			}, nil
		}
		// Serve multi-path BGP snapshot (router-id, autonomous-system, neighbor).
		return &gnmi.GetResponse{
			Notification: []*gnmi.Notification{{
				Update: []*gnmi.Update{
					{
						Path: mustPath(t, "/network-instance[name=default]/protocols/bgp/router-id"),
						Val:  mustJSON("10.255.0.1"),
					},
					{
						Path: mustPath(t, "/network-instance[name=default]/protocols/bgp/autonomous-system"),
						Val:  mustJSON(65001),
					},
					{
						Path: mustPath(t, "/network-instance[name=default]/protocols/bgp/neighbor"),
						Val: mustJSON([]any{
							map[string]any{
								"peer-address":  "10.0.10.0",
								"peer-as":       65000,
								"peer-group":    "SPINES",
								"session-state": "active",
								"description":   "spine10",
								"afi-safi": []any{
									map[string]any{
										"afi-safi-name":   "ipv4-unicast",
										"received-routes": 0,
										"active-routes":   0,
										"sent-routes":     0,
									},
								},
							},
							map[string]any{
								"peer-address":  "10.0.2.0",
								"peer-as":       65000,
								"peer-group":    "SPINES",
								"session-state": "active",
								"description":   "spine2",
							},
						}),
					},
				},
			}},
		}, nil
	}

	stepEvents := make(chan *gnmi.SubscribeResponse, 16)
	mock.subscribeHandler = func(stream gnmi.GNMI_SubscribeServer) error {
		if _, err := stream.Recv(); err != nil {
			return err
		}
		if err := stream.Send(&gnmi.SubscribeResponse{
			Response: &gnmi.SubscribeResponse_SyncResponse{SyncResponse: true},
		}); err != nil {
			return err
		}
		for {
			select {
			case <-stream.Context().Done():
				return stream.Context().Err()
			case msg := <-stepEvents:
				if err := stream.Send(msg); err != nil {
					return err
				}
			}
		}
	}

	p, err := ConnectWithCredentials(Config{SocketPath: sockPath}, "admin", "secret")
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer p.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ch, err := p.Watch(ctx, model.WatchTarget{
		Kind:            model.WatchBGP,
		NetworkInstance: "default",
	})
	if err != nil {
		t.Fatalf("Watch BGP: %v", err)
	}

	// 1. Verify initial snapshot sorts naturally (10.0.2.0 before 10.0.10.0).
	u0 := waitForUpdate(t, ch, 2*time.Second, func(u model.LiveUpdate) bool {
		return u.BGP != nil && len(u.BGP.Neighbors) == 2
	})
	if u0.BGP.RouterID != "10.255.0.1" || u0.BGP.AutonomousSystem != 65001 {
		t.Fatalf("unexpected BGP globals: %+v", u0.BGP)
	}
	if u0.BGP.Neighbors[0].PeerAddress != "10.0.2.0" || u0.BGP.Neighbors[1].PeerAddress != "10.0.10.0" {
		t.Fatalf("expected natural IP sort [10.0.2.0, 10.0.10.0], got [%s, %s]",
			u0.BGP.Neighbors[0].PeerAddress, u0.BGP.Neighbors[1].PeerAddress)
	}

	// 2. Wait for Synced.
	waitForUpdate(t, ch, 2*time.Second, func(u model.LiveUpdate) bool {
		return u.Synced && u.BGP != nil
	})

	// 3. Push realtime state transition active -> established + route counts across IPv4 + IPv6 AFI-SAFIs.
	stepEvents <- &gnmi.SubscribeResponse{
		Response: &gnmi.SubscribeResponse_Update{
			Update: &gnmi.Notification{
				Update: []*gnmi.Update{
					{
						Path: mustPath(t, "/network-instance[name=default]/protocols/bgp/neighbor[peer-address=10.0.2.0]/session-state"),
						Val:  &gnmi.TypedValue{Value: &gnmi.TypedValue_StringVal{StringVal: "established"}},
					},
					{
						Path: mustPath(t, "/network-instance[name=default]/protocols/bgp/neighbor[peer-address=10.0.2.0]/last-established"),
						Val:  &gnmi.TypedValue{Value: &gnmi.TypedValue_StringVal{StringVal: "2026-11-30T23:30:00Z"}},
					},
					{
						Path: mustPath(t, "/network-instance[name=default]/protocols/bgp/neighbor[peer-address=10.0.2.0]/afi-safi[afi-safi-name=ipv4-unicast]/received-routes"),
						Val:  &gnmi.TypedValue{Value: &gnmi.TypedValue_UintVal{UintVal: 42}},
					},
					{
						Path: mustPath(t, "/network-instance[name=default]/protocols/bgp/neighbor[peer-address=10.0.2.0]/afi-safi[afi-safi-name=ipv4-unicast]/active-routes"),
						Val:  &gnmi.TypedValue{Value: &gnmi.TypedValue_UintVal{UintVal: 40}},
					},
					{
						Path: mustPath(t, "/network-instance[name=default]/protocols/bgp/neighbor[peer-address=10.0.2.0]/afi-safi[afi-safi-name=ipv4-unicast]/sent-routes"),
						Val:  &gnmi.TypedValue{Value: &gnmi.TypedValue_UintVal{UintVal: 12}},
					},
					{
						Path: mustPath(t, "/network-instance[name=default]/protocols/bgp/neighbor[peer-address=10.0.2.0]/afi-safi[afi-safi-name=ipv6-unicast]/received-routes"),
						Val:  &gnmi.TypedValue{Value: &gnmi.TypedValue_UintVal{UintVal: 8}},
					},
					{
						Path: mustPath(t, "/network-instance[name=default]/protocols/bgp/neighbor[peer-address=10.0.2.0]/afi-safi[afi-safi-name=ipv6-unicast]/active-routes"),
						Val:  &gnmi.TypedValue{Value: &gnmi.TypedValue_UintVal{UintVal: 8}},
					},
					{
						Path: mustPath(t, "/network-instance[name=default]/protocols/bgp/neighbor[peer-address=10.0.2.0]/afi-safi[afi-safi-name=ipv6-unicast]/sent-routes"),
						Val:  &gnmi.TypedValue{Value: &gnmi.TypedValue_UintVal{UintVal: 3}},
					},
				},
			},
		},
	}

	uEst := waitForUpdate(t, ch, 2*time.Second, func(u model.LiveUpdate) bool {
		return u.BGP != nil && len(u.BGP.Neighbors) == 2 && u.BGP.Neighbors[0].SessionState == "established"
	})
	nb := uEst.BGP.Neighbors[0]
	if nb.LastEstablished != "2026-11-30T23:30:00Z" {
		t.Fatalf("expected LastEstablished preserved with colons, got %q", nb.LastEstablished)
	}
	if nb.ReceivedRoutes != 50 || nb.ActiveRoutes != 48 || nb.SentRoutes != 15 {
		t.Fatalf("expected summed routes 50/48/15, got %d/%d/%d", nb.ReceivedRoutes, nb.ActiveRoutes, nb.SentRoutes)
	}

	// 4. Update ipv4-unicast received-routes -> verify replacement (not double-counting).
	stepEvents <- &gnmi.SubscribeResponse{
		Response: &gnmi.SubscribeResponse_Update{
			Update: &gnmi.Notification{
				Update: []*gnmi.Update{{
					Path: mustPath(t, "/network-instance[name=default]/protocols/bgp/neighbor[peer-address=10.0.2.0]/afi-safi[afi-safi-name=ipv4-unicast]/received-routes"),
					Val:  &gnmi.TypedValue{Value: &gnmi.TypedValue_UintVal{UintVal: 45}},
				}},
			},
		},
	}
	waitForUpdate(t, ch, 2*time.Second, func(u model.LiveUpdate) bool {
		return u.BGP != nil && len(u.BGP.Neighbors) == 2 && u.BGP.Neighbors[0].ReceivedRoutes == 53
	})

	// 5. Delete neighbor 10.0.10.0 -> verify removal.
	stepEvents <- &gnmi.SubscribeResponse{
		Response: &gnmi.SubscribeResponse_Update{
			Update: &gnmi.Notification{
				Delete: []*gnmi.Path{
					mustPath(t, "/network-instance[name=default]/protocols/bgp/neighbor[peer-address=10.0.10.0]"),
				},
			},
		},
	}
	uDel := waitForUpdate(t, ch, 2*time.Second, func(u model.LiveUpdate) bool {
		return u.BGP != nil && len(u.BGP.Neighbors) == 1
	})
	if uDel.BGP.Neighbors[0].PeerAddress != "10.0.2.0" {
		t.Fatalf("expected remaining neighbor 10.0.2.0, got %q", uDel.BGP.Neighbors[0].PeerAddress)
	}
}

func TestWatchBackpressureLatestWins(t *testing.T) {
	sockPath, mock, cleanup := startMockStreamServer(t, "admin", "secret")
	defer cleanup()

	mock.getHandler = func(_ context.Context, req *gnmi.GetRequest) (*gnmi.GetResponse, error) {
		p := req.GetPath()[0]
		if pathKeyString(p) == "/system/information/version" {
			return &gnmi.GetResponse{
				Notification: []*gnmi.Notification{{
					Update: []*gnmi.Update{{Path: p, Val: mustJSON("v26.7.2")}},
				}},
			}, nil
		}
		return nil, status.Error(codes.NotFound, "not found")
	}

	burstDone := make(chan struct{})
	mock.subscribeHandler = func(stream gnmi.GNMI_SubscribeServer) error {
		if _, err := stream.Recv(); err != nil {
			return err
		}
		if err := stream.Send(&gnmi.SubscribeResponse{
			Response: &gnmi.SubscribeResponse_SyncResponse{SyncResponse: true},
		}); err != nil {
			return err
		}
		// Blast 25 rapid MTU updates without consumer reading yet.
		for mtu := 1501; mtu <= 1525; mtu++ {
			if err := stream.Send(&gnmi.SubscribeResponse{
				Response: &gnmi.SubscribeResponse_Update{
					Update: &gnmi.Notification{
						Update: []*gnmi.Update{{
							Path: mustPath(t, "/interface[name=ethernet-1/1]/mtu"),
							Val:  &gnmi.TypedValue{Value: &gnmi.TypedValue_IntVal{IntVal: int64(mtu)}},
						}},
					},
				},
			}); err != nil {
				return err
			}
		}
		close(burstDone)
		return nil // clean EOF after burst
	}

	p, err := ConnectWithCredentials(Config{SocketPath: sockPath}, "admin", "secret")
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer p.Close()

	ch, err := p.Watch(context.Background(), model.WatchTarget{
		Kind:          model.WatchInterface,
		InterfaceName: "ethernet-1/1",
	})
	if err != nil {
		t.Fatalf("Watch: %v", err)
	}

	// Wait until server finished blasting all 25 updates while consumer wasn't reading.
	select {
	case <-burstDone:
	case <-time.After(2 * time.Second):
		t.Fatalf("watcher blocked stream.Recv() under backpressure")
	}

	var lastMTU int
	for upd := range ch {
		if upd.Interface != nil {
			lastMTU = upd.Interface.MTU
		}
	}
	if lastMTU != 1525 {
		t.Fatalf("expected latest-wins final MTU 1525, got %d", lastMTU)
	}
}

// TestLiveSRLinuxSubscribe runs live end-to-end gNMI Subscribe + ConnectWithCredentials
// verification on an SR Linux node when SRL_HUD_LIVE_TEST=1 is set.
// Credentials must be supplied dynamically via SRL_HUD_USER and SRL_HUD_PASS.
func TestLiveSRLinuxSubscribe(t *testing.T) {
	if os.Getenv("SRL_HUD_LIVE_TEST") != "1" {
		t.Skip("set SRL_HUD_LIVE_TEST=1 on an SR Linux node to run live Subscribe verification")
	}

	user := os.Getenv("SRL_HUD_USER")
	pass := os.Getenv("SRL_HUD_PASS")
	if user == "" || pass == "" {
		t.Fatalf("SRL_HUD_USER and SRL_HUD_PASS must be set for live Subscribe test")
	}

	// 1. Verify ConnectWithCredentials rejects bad credentials cleanly.
	if badProv, err := ConnectWithCredentials(Config{}, user, "wrong-live-password"); err == nil {
		_ = badProv.Close()
		t.Fatalf("expected live ConnectWithCredentials with wrong password to fail")
	} else {
		t.Logf("Live bad-creds error (expected): %v", err)
		if !isAuthError(err) {
			t.Errorf("expected isAuthError(err)==true for bad creds, got false: %v", err)
		}
	}

	// 2. Connect with valid runtime credentials.
	p, err := ConnectWithCredentials(Config{}, user, pass)
	if err != nil {
		t.Fatalf("live ConnectWithCredentials failed: %v", err)
	}
	defer p.Close()
	t.Logf("Live ConnectWithCredentials succeeded via %s", p.BackendName())

	// 2b. Probe direct ON_CHANGE acceptance on SR Linux 26.7.2 for interface & BGP requests.
	for name, req := range map[string]*gnmi.SubscribeRequest{
		"interface ON_CHANGE+SAMPLE(1s)": buildInterfaceSubscribeRequest("ethernet-1/4", gnmi.SubscriptionMode_ON_CHANGE),
		"bgp ON_CHANGE":                  buildBGPSubscribeRequest("default", gnmi.SubscriptionMode_ON_CHANGE),
	} {
		probeCtx, probeCancel := context.WithTimeout(context.Background(), 3*time.Second)
		st, err := p.client.Subscribe(p.withAuth(probeCtx))
		if err != nil {
			probeCancel()
			t.Fatalf("live probe %s open failed: %v", name, err)
		}
		_ = st.Send(req)
		_ = st.CloseSend()
		resp, rerr := st.Recv()
		probeCancel()
		if rerr != nil {
			t.Logf("Live probe %s rejected ON_CHANGE (will fallback to TARGET_DEFINED): %v", name, rerr)
		} else {
			t.Logf("Live probe %s ACCEPTED directly (first resp type: %T)", name, resp.GetResponse())
		}
	}

	// 3. WatchInterface("ethernet-1/4") + realtime admin-state toggle push (<1s).
	ifCtx, ifCancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer ifCancel()

	ifCh, err := p.Watch(ifCtx, model.WatchTarget{
		Kind:          model.WatchInterface,
		InterfaceName: "ethernet-1/4",
	})
	if err != nil {
		t.Fatalf("WatchInterface failed: %v", err)
	}

	uSync := waitForUpdate(t, ifCh, 5*time.Second, func(u model.LiveUpdate) bool {
		return u.Synced && u.Interface != nil
	})
	t.Logf("Live WatchInterface(ethernet-1/4) synced: admin=%s oper=%s mtu=%d speed=%s desc=%q inOctets=%d outOctets=%d lldp=%d",
		uSync.Interface.AdminState, uSync.Interface.OperState, uSync.Interface.MTU,
		uSync.Interface.Speed, uSync.Interface.Description,
		uSync.Interface.InOctets, uSync.Interface.OutOctets, len(uSync.Interface.LLDPNeighbors))

	runSRCLI := func(cmds string) {
		cmd := exec.Command("sr_cli", "-d")
		cmd.Stdin = strings.NewReader(cmds + "\n")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("sr_cli %q failed: %v\n%s", cmds, err, string(out))
		}
		if strings.Contains(string(out), "Parsing error") || strings.Contains(string(out), "Error:") {
			t.Fatalf("sr_cli returned error for %q:\n%s", cmds, string(out))
		}
	}

	// Always restore ethernet-1/4 admin-state enable even on failure.
	defer func() {
		cmd := exec.Command("sr_cli", "-d")
		cmd.Stdin = strings.NewReader("enter candidate\nset / interface ethernet-1/4 admin-state enable\ncommit now\n")
		_ = cmd.Run()
	}()

	// Toggle disable and measure push latency after commit completes.
	tStartDisable := time.Now()
	runSRCLI("enter candidate\nset / interface ethernet-1/4 admin-state disable\ncommit now")
	tCommitDone := time.Now()

	uDis := waitForUpdate(t, ifCh, 3*time.Second, func(u model.LiveUpdate) bool {
		return u.Interface != nil && u.Interface.AdminState == "disable"
	})
	disableDelay := time.Since(tCommitDone)
	t.Logf("Live WatchInterface received admin-state=disable (after commit: %v, total: %v): %+v",
		disableDelay, time.Since(tStartDisable), uDis.Interface)
	if disableDelay >= time.Second {
		t.Errorf("expected realtime push <1s after commit, took %v", disableDelay)
	}

	// Toggle enable back and measure push latency.
	tStartEnable := time.Now()
	runSRCLI("enter candidate\nset / interface ethernet-1/4 admin-state enable\ncommit now")
	tEnableCommitDone := time.Now()

	uEn := waitForUpdate(t, ifCh, 3*time.Second, func(u model.LiveUpdate) bool {
		return u.Interface != nil && u.Interface.AdminState == "enable"
	})
	enableDelay := time.Since(tEnableCommitDone)
	t.Logf("Live WatchInterface received admin-state=%s oper=%s (after commit: %v, total: %v)",
		uEn.Interface.AdminState, uEn.Interface.OperState, enableDelay, time.Since(tStartEnable))
	if enableDelay >= time.Second {
		t.Errorf("expected realtime push <1s after commit, took %v", enableDelay)
	}
	ifCancel()

	// 4. WatchBGP("default")
	bgpDefCtx, bgpDefCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer bgpDefCancel()
	bgpDefCh, err := p.Watch(bgpDefCtx, model.WatchTarget{
		Kind:            model.WatchBGP,
		NetworkInstance: "default",
	})
	if err != nil {
		t.Fatalf("WatchBGP(default) failed: %v", err)
	}
	uDef := waitForUpdate(t, bgpDefCh, 5*time.Second, func(u model.LiveUpdate) bool {
		return u.Synced && u.BGP != nil && len(u.BGP.Neighbors) >= 2
	})
	t.Logf("Live WatchBGP(default) synced: router-id=%s as=%d neighbors=%+v",
		uDef.BGP.RouterID, uDef.BGP.AutonomousSystem, uDef.BGP.Neighbors)
	gotPeers := make(map[string]model.LiveBGPNeighbor)
	for _, nb := range uDef.BGP.Neighbors {
		gotPeers[nb.PeerAddress] = nb
	}
	for _, wantPeer := range []string{"10.0.1.0", "10.0.2.0"} {
		if _, ok := gotPeers[wantPeer]; !ok {
			t.Errorf("expected BGP default peer %s in live WatchBGP(default), got %+v", wantPeer, uDef.BGP.Neighbors)
		}
	}
	bgpDefCancel()

	// 5. WatchBGP("vrf-cust")
	bgpCustCtx, bgpCustCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer bgpCustCancel()
	bgpCustCh, err := p.Watch(bgpCustCtx, model.WatchTarget{
		Kind:            model.WatchBGP,
		NetworkInstance: "vrf-cust",
	})
	if err != nil {
		t.Fatalf("WatchBGP(vrf-cust) failed: %v", err)
	}
	uCust := waitForUpdate(t, bgpCustCh, 5*time.Second, func(u model.LiveUpdate) bool {
		return u.Synced && u.BGP != nil && len(u.BGP.Neighbors) >= 1
	})
	t.Logf("Live WatchBGP(vrf-cust) synced: router-id=%s as=%d neighbors=%+v",
		uCust.BGP.RouterID, uCust.BGP.AutonomousSystem, uCust.BGP.Neighbors)
	foundCust := false
	for _, nb := range uCust.BGP.Neighbors {
		if nb.PeerAddress == "192.168.100.2" {
			foundCust = true
		}
	}
	if !foundCust {
		t.Errorf("expected BGP vrf-cust peer 192.168.100.2, got %+v", uCust.BGP.Neighbors)
	}
	bgpCustCancel()
}

func TestNIWatchStateMultiProtocolsDiscovery(t *testing.T) {
	st := newNIWatchState("default")
	notif := &gnmi.Notification{
		Update: []*gnmi.Update{
			{
				Path: niPath("default", "protocols"),
				Val: &gnmi.TypedValue{
					Value: &gnmi.TypedValue_JsonIetfVal{
						JsonIetfVal: []byte(`{
							"srl_nokia-network-instance:bgp": {"router-id": "10.255.0.1", "autonomous-system": 65001},
							"srl_nokia-ospf:ospf": {"instance": [{"name": "test", "admin-state": "enable", "version": "ospf-v2"}]},
							"srl_nokia-isis:isis": {"instance": []},
							"srl_nokia-bgp-evpn:bgp-evpn": {"bgp-instance": [{"id": 1}]}
						}`),
					},
				},
			},
			{
				Path: niPath("default", "static-routes"),
				Val: &gnmi.TypedValue{
					Value: &gnmi.TypedValue_JsonIetfVal{
						JsonIetfVal: []byte(`{"route": [{"prefix": "0.0.0.0/0"}]}`),
					},
				},
			},
		},
	}

	if !st.applyNotification(notif) {
		t.Fatalf("expected applyNotification to report changes")
	}
	snap := st.snapshot()
	if snap.RouterID != "10.255.0.1" {
		t.Fatalf("RouterID = %q, want 10.255.0.1", snap.RouterID)
	}
	want := []string{"BGP", "EVPN", "OSPF", "STATIC"}
	if len(snap.Protocols) != len(want) {
		t.Fatalf("Protocols = %v, want %v", snap.Protocols, want)
	}
	for i := range want {
		if snap.Protocols[i] != want[i] {
			t.Fatalf("Protocols[%d] = %q, want %q (all=%v)", i, snap.Protocols[i], want[i], snap.Protocols)
		}
	}
}
