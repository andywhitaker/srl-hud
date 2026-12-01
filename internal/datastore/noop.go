package datastore

import (
	"context"
	"fmt"
	"strings"

	"srl-hud/internal/model"
)

// NoopProvider is a graceful offline fallback implementation of model.DataProvider
// used when no gNMI socket or credentials are available. It never panics and returns
// empty results for list queries and descriptive errors for targeted lookups.
type NoopProvider struct {
	reason string
}

var _ model.DataProvider = (*NoopProvider)(nil)

// NewNoopProvider returns a DataProvider that reports Connected() == false and
// carries a human-readable reason explaining why live telemetry is unavailable.
func NewNoopProvider(reason string) model.DataProvider {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "datastore disabled"
	}
	return &NoopProvider{reason: reason}
}

// Reason returns the human-readable reason this provider is offline.
func (n *NoopProvider) Reason() string {
	if n == nil {
		return "datastore disabled"
	}
	return n.reason
}

func (n *NoopProvider) BackendName() string {
	if n == nil || n.reason == "" {
		return "offline"
	}
	return "offline: " + n.reason
}

func (n *NoopProvider) Connected() bool {
	return false
}

func (n *NoopProvider) ListInterfaces(_ context.Context) ([]model.InterfaceInfo, error) {
	return []model.InterfaceInfo{}, nil
}

func (n *NoopProvider) ListRoutingPolicies(_ context.Context) ([]model.RoutingPolicyInfo, error) {
	return []model.RoutingPolicyInfo{}, nil
}

func (n *NoopProvider) GetRoutingPolicy(_ context.Context, _ string) (*model.RoutingPolicyInfo, error) {
	return nil, fmt.Errorf("datastore unavailable: %s", n.Reason())
}

func (n *NoopProvider) GetPrefixSet(_ context.Context, _ string) (*model.PrefixSetInfo, error) {
	return nil, fmt.Errorf("datastore unavailable: %s", n.Reason())
}

func (n *NoopProvider) QueryLeafRefTargets(_ context.Context, _ string) ([]model.LeafRefCandidate, error) {
	return []model.LeafRefCandidate{}, nil
}

func (n *NoopProvider) QueryLeafRefTargetsScoped(_ context.Context, _ string, _ map[string]string) ([]model.LeafRefCandidate, error) {
	return []model.LeafRefCandidate{}, nil
}

func (n *NoopProvider) GetObjectPreview(_ context.Context, _ string) ([]string, error) {
	return nil, fmt.Errorf("datastore unavailable: %s", n.Reason())
}

func (n *NoopProvider) GetStateValue(_ context.Context, _ string) (string, error) {
	return "", fmt.Errorf("datastore unavailable: %s", n.Reason())
}

func (n *NoopProvider) GetDatastoreValue(_ context.Context, _ string, _ string) (string, error) {
	return "", fmt.Errorf("datastore unavailable: %s", n.Reason())
}

func (n *NoopProvider) Watch(_ context.Context, _ model.WatchTarget) (<-chan model.LiveUpdate, error) {
	ch := make(chan model.LiveUpdate)
	close(ch)
	return ch, nil
}

func (n *NoopProvider) Close() error {
	return nil
}
