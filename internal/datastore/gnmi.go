package datastore

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"

	"github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"srl-hud/internal/model"
)

// GNMIProvider implements model.DataProvider over an SR Linux gNMI gRPC connection
// (local Unix socket or TCP endpoint) with dynamic credential metadata and short-TTL caching.
type GNMIProvider struct {
	conn        *grpc.ClientConn
	client      gnmi.GNMIClient
	cfg         Config
	backendName string
	username    string
	password    string
	connected   atomic.Bool
	cache       *ttlCache
}

var (
	_ model.DataProvider               = (*GNMIProvider)(nil)
	_ model.DeviceCapabilitiesProvider = (*GNMIProvider)(nil)
	_ model.ConfiguredChildrenProvider = (*GNMIProvider)(nil)
)

// BackendName returns a human-readable identifier for the active gNMI transport.
func (p *GNMIProvider) BackendName() string {
	if p == nil {
		return ""
	}
	return p.backendName
}

// Connected reports whether the provider currently has a healthy gNMI connection.
func (p *GNMIProvider) Connected() bool {
	if p == nil {
		return false
	}
	return p.connected.Load()
}

// InvalidateCache clears all cached gNMI query results immediately.
func (p *GNMIProvider) InvalidateCache() {
	if p == nil || p.cache == nil {
		return
	}
	p.cache.invalidateAll()
}

// Close closes the underlying gRPC connection and marks the provider disconnected.
func (p *GNMIProvider) Close() error {
	if p == nil {
		return nil
	}
	p.connected.Store(false)
	p.InvalidateCache()
	if p.conn != nil {
		return p.conn.Close()
	}
	return nil
}

// probe performs a lightweight authenticated gNMI Get to verify transport & credentials.
func (p *GNMIProvider) probe(ctx context.Context) error {
	if err := p.probeRaw(ctx); err != nil {
		return formatGNMIError(p.backendName, err)
	}
	return nil
}

// probeRaw performs the authenticated gNMI Get on /system/information/version and
// returns the raw gRPC error (treating NotFound as auth/connectivity success).
func (p *GNMIProvider) probeRaw(ctx context.Context) error {
	req := &gnmi.GetRequest{
		Path: []*gnmi.Path{
			{
				Elem: []*gnmi.PathElem{
					{Name: "system"},
					{Name: "information"},
					{Name: "version"},
				},
			},
		},
		Type:     gnmi.GetRequest_STATE,
		Encoding: gnmi.Encoding_JSON_IETF,
	}
	_, err := p.client.Get(p.withAuth(ctx), req)
	if err != nil {
		st, ok := status.FromError(err)
		if ok && st.Code() == codes.NotFound {
			// Server is reachable and accepted authentication; path simply absent.
			return nil
		}
		return err
	}
	return nil
}

func (p *GNMIProvider) withAuth(ctx context.Context) context.Context {
	if p.username == "" && p.password == "" {
		return ctx
	}
	return metadata.AppendToOutgoingContext(ctx,
		"username", p.username,
		"password", p.password,
	)
}

func (p *GNMIProvider) gnmiGet(ctx context.Context, paths []*gnmi.Path, dataType gnmi.GetRequest_DataType) (*gnmi.GetResponse, error) {
	if p == nil || p.client == nil {
		return nil, fmt.Errorf("gNMI client not initialized")
	}
	req := &gnmi.GetRequest{
		Path:     paths,
		Type:     dataType,
		Encoding: gnmi.Encoding_JSON_IETF,
	}
	resp, err := p.client.Get(p.withAuth(ctx), req)
	if err != nil {
		st, ok := status.FromError(err)
		if ok {
			switch st.Code() {
			case codes.NotFound:
				p.connected.Store(true)
			case codes.Unavailable:
				p.connected.Store(false)
			}
		}
		return nil, formatGNMIError(p.backendName, err)
	}
	p.connected.Store(true)
	return resp, nil
}


func isNotFoundLike(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "NotFound")
}

// -----------------------------------------------------------------------------
// Defensive deep-clone helpers for cached values
// -----------------------------------------------------------------------------

