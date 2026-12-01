package datastore

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"srl-hud/internal/model"
)

const (
	// DefaultCacheTTL is the default in-memory cache duration for gNMI queries.
	DefaultCacheTTL = 3 * time.Second

	defaultDiscoverTimeout = 3 * time.Second
	connectVerifyTimeout   = 2 * time.Second
)

// defaultSocketGlob can be overridden in unit tests to point at a temporary directory.
var defaultSocketGlob = "/opt/srlinux/var/run/sr_grpc_server_*"

// Config configures gNMI transport discovery, credentials, TLS, and caching.
type Config struct {
	SocketPath         string
	Address            string
	Username           string
	Password           string
	UseTLS             bool
	InsecureSkipVerify bool
	CacheTTL           time.Duration
	// Schema optionally supplies the compiled YANG SchemaIndex so list-key
	// wildcard/scoped path queries derive keys directly from YANG definitions
	// before falling back to model.DefaultListPrimaryKey.
	Schema model.SchemaIndex
}

// Discover connects to an SR Linux gNMI endpoint (auto-discovering local Unix sockets
// under /opt/srlinux/var/run/sr_grpc_server_* when SocketPath and Address are empty),
// resolves credentials dynamically without hardcoded defaults, and verifies connectivity.
func Discover(cfg Config) (*GNMIProvider, error) {
	return discoverInternal(cfg, true, defaultDiscoverTimeout, false)
}

// ConnectWithCredentials connects to an SR Linux gNMI endpoint using explicit
// in-memory credentials (for interactive login modals) without ever persisting
// credentials to disk or falling back to environment/.netrc credentials.
// It immediately verifies authentication and connectivity with a 2-second gNMI Get
// on /system/information/version, closing the connection and returning a clean
// user-friendly error on failure.
func ConnectWithCredentials(cfg Config, username, password string) (*GNMIProvider, error) {
	cfg.Username = strings.TrimSpace(username)
	cfg.Password = password
	return discoverInternal(cfg, false, connectVerifyTimeout, true)
}

func discoverInternal(cfg Config, allowEnvCreds bool, verifyTimeout time.Duration, friendlyErr bool) (*GNMIProvider, error) {
	resolved := cfg
	if resolved.CacheTTL <= 0 {
		resolved.CacheTTL = DefaultCacheTTL
	}

	var (
		isUnix      bool
		target      string
		backendName string
		dialOpts    []grpc.DialOption
	)

	switch {
	case strings.TrimSpace(resolved.SocketPath) != "":
		cleanPath := cleanUnixPath(resolved.SocketPath)
		if _, err := os.Stat(cleanPath); err != nil {
			return nil, fmt.Errorf("gNMI socket %q unavailable: %w", cleanPath, err)
		}
		isUnix = true
		resolved.SocketPath = cleanPath
		// For local Unix sockets over TLS, server certs typically list hostnames/IPs,
		// not the filesystem socket path; skip hostname verification unless caller
		// provides a custom verification setup.
		if resolved.UseTLS {
			resolved.InsecureSkipVerify = true
		}
		target = "passthrough:///unix://" + cleanPath
		backendName = "gnmi:unix:" + cleanPath

	case strings.TrimSpace(resolved.Address) != "":
		addr := strings.TrimSpace(resolved.Address)
		resolved.Address = addr
		target = addr
		backendName = "gnmi:" + addr

	default:
		sockPath, useTLS, err := discoverUnixSocket(defaultSocketGlob)
		if err != nil {
			return nil, err
		}
		isUnix = true
		resolved.SocketPath = sockPath
		resolved.UseTLS = useTLS
		if useTLS {
			resolved.InsecureSkipVerify = true
		}
		target = "passthrough:///unix://" + sockPath
		backendName = "gnmi:unix:" + sockPath
	}

	if isUnix {
		dialOpts = append(dialOpts, grpc.WithContextDialer(unixContextDialer))
	}

	if resolved.UseTLS {
		tlsCfg := &tls.Config{
			InsecureSkipVerify: resolved.InsecureSkipVerify, //nolint:gosec // required for local Unix socket TLS where cert SAN does not match socket path, or when explicitly configured
			MinVersion:         tls.VersionTLS12,
		}
		dialOpts = append(dialOpts, grpc.WithTransportCredentials(credentials.NewTLS(tlsCfg)))
	} else {
		dialOpts = append(dialOpts, grpc.WithTransportCredentials(insecure.NewCredentials()))
	}

	user, pass := resolved.Username, resolved.Password
	if allowEnvCreds {
		user, pass = resolveCredentials(resolved.Username, resolved.Password)
	}

	conn, err := grpc.NewClient(target, dialOpts...)
	if err != nil {
		return nil, fmt.Errorf("failed to create gNMI client for %s: %w", backendName, err)
	}

	p := &GNMIProvider{
		conn:        conn,
		client:      gnmi.NewGNMIClient(conn),
		cfg:         resolved,
		backendName: backendName,
		username:    user,
		password:    pass,
		cache:       newTTLCache(resolved.CacheTTL),
	}

	probeCtx, cancel := context.WithTimeout(context.Background(), verifyTimeout)
	defer cancel()

	if err := p.probeRaw(probeCtx); err != nil {
		_ = p.Close()
		if friendlyErr {
			return nil, formatConnectError(backendName, err)
		}
		return nil, formatGNMIError(backendName, err)
	}

	p.connected.Store(true)
	return p, nil
}

// cleanUnixPath strips an optional "unix://" scheme prefix and cleans the path.
func cleanUnixPath(p string) string {
	p = strings.TrimSpace(p)
	p = strings.TrimPrefix(p, "unix://")
	return filepath.Clean(p)
}

// unixContextDialer dials a local Unix domain socket, stripping any "unix://" prefix
// before calling net.Dialer.DialContext (required invariant for grpc.NewClient).
func unixContextDialer(ctx context.Context, addr string) (net.Conn, error) {
	cleanPath := strings.TrimPrefix(addr, "unix://")
	return (&net.Dialer{}).DialContext(ctx, "unix", cleanPath)
}

// discoverUnixSocket scans globPattern for SR Linux gRPC Unix sockets.
// It prefers a plaintext socket matching "*insecure*" (e.g., sr_grpc_server_insecure-mgmt),
// and otherwise falls back to a TLS socket (preferring sr_grpc_server_mgmt).
func discoverUnixSocket(globPattern string) (path string, useTLS bool, err error) {
	matches, err := filepath.Glob(globPattern)
	if err != nil {
		return "", false, fmt.Errorf("invalid gNMI socket glob %q: %w", globPattern, err)
	}

	var sockets []string
	for _, m := range matches {
		info, statErr := os.Stat(m)
		if statErr != nil {
			continue
		}
		if info.Mode()&os.ModeSocket != 0 {
			sockets = append(sockets, m)
		}
	}

	if len(sockets) == 0 {
		return "", false, fmt.Errorf("no SR Linux gNMI Unix socket found matching %s (enable grpc-server unix-socket or pass --socket/--address)", globPattern)
	}

	sort.Strings(sockets)

	// 1. Prefer plaintext socket matching *insecure*.
	for _, s := range sockets {
		base := strings.ToLower(filepath.Base(s))
		if strings.Contains(base, "insecure") {
			return s, false, nil
		}
	}

	// 2. Prefer standard TLS mgmt socket if present.
	for _, s := range sockets {
		if filepath.Base(s) == "sr_grpc_server_mgmt" {
			return s, true, nil
		}
	}

	// 3. Fallback to first discovered socket over TLS.
	return sockets[0], true, nil
}

// resolveCredentials resolves username and password dynamically in priority order:
//  1. Explicit cfg.Username / cfg.Password
//  2. Environment variables SRL_HUD_USER / SRL_HUD_PASS
//  3. Environment variables GNMI_USER / GNMI_PASS
//  4. ~/.netrc (machines: "srl-hud", current hostname, "localhost", or "default")
//
// No hardcoded credentials are ever used.
func resolveCredentials(cfgUser, cfgPass string) (string, string) {
	user := strings.TrimSpace(cfgUser)
	pass := cfgPass

	if user != "" && pass != "" {
		return user, pass
	}

	// Check SRL_HUD_USER / SRL_HUD_PASS.
	if envU, envP := strings.TrimSpace(os.Getenv("SRL_HUD_USER")), os.Getenv("SRL_HUD_PASS"); envU != "" || envP != "" {
		if user == "" {
			user = envU
		}
		if pass == "" {
			pass = envP
		}
		if user != "" && pass != "" {
			return user, pass
		}
	}

	// Check GNMI_USER / GNMI_PASS.
	if envU, envP := strings.TrimSpace(os.Getenv("GNMI_USER")), os.Getenv("GNMI_PASS"); envU != "" || envP != "" {
		if user == "" {
			user = envU
		}
		if pass == "" {
			pass = envP
		}
		if user != "" && pass != "" {
			return user, pass
		}
	}

	// Check ~/.netrc.
	if netrcPath := resolveNetrcPath(); netrcPath != "" {
		hostname, _ := os.Hostname()
		candidates := []string{"srl-hud"}
		if hostname != "" {
			candidates = append(candidates, hostname)
			if short, _, ok := strings.Cut(hostname, "."); ok && short != "" {
				candidates = append(candidates, short)
			}
		}
		candidates = append(candidates, "localhost", "127.0.0.1")

		if nu, np, ok := lookupNetrc(netrcPath, candidates, user); ok {
			if user == "" {
				user = nu
			}
			if pass == "" {
				pass = np
			}
		}
	}

	return user, pass
}

func resolveNetrcPath() string {
	if p := strings.TrimSpace(os.Getenv("NETRC")); p != "" {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".netrc")
}

type netrcEntry struct {
	machine   string
	isDefault bool
	login     string
	password  string
}

// lookupNetrc parses a standard .netrc file and selects the highest-priority
// matching machine entry, falling back to a "default" entry.
func lookupNetrc(path string, machines []string, preferredLogin string) (string, string, bool) {
	entries, err := parseNetrcFile(path)
	if err != nil || len(entries) == 0 {
		return "", "", false
	}

	// Exact machine match in priority order.
	for _, want := range machines {
		for _, e := range entries {
			if e.isDefault || !strings.EqualFold(e.machine, want) {
				continue
			}
			if preferredLogin != "" && e.login != "" && e.login != preferredLogin {
				continue
			}
			if e.login != "" || e.password != "" {
				return e.login, e.password, true
			}
		}
	}

	// Fallback to default entry.
	for _, e := range entries {
		if !e.isDefault {
			continue
		}
		if preferredLogin != "" && e.login != "" && e.login != preferredLogin {
			continue
		}
		if e.login != "" || e.password != "" {
			return e.login, e.password, true
		}
	}

	return "", "", false
}

// parseNetrcFile parses tokens from a .netrc file, handling comments,
// multi-line entries, macdef blocks, and quoted values.
func parseNetrcFile(path string) ([]netrcEntry, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var tokens []string
	scanner := bufio.NewScanner(f)
	inMacdef := false
	for scanner.Scan() {
		line := scanner.Text()
		if inMacdef {
			if strings.TrimSpace(line) == "" {
				inMacdef = false
			}
			continue
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		lineTokens := tokenizeNetrcLine(trimmed)
		for i := 0; i < len(lineTokens); i++ {
			if lineTokens[i] == "macdef" {
				inMacdef = true
				break
			}
			tokens = append(tokens, lineTokens[i])
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}

	var entries []netrcEntry
	var cur *netrcEntry
	flush := func() {
		if cur != nil {
			entries = append(entries, *cur)
			cur = nil
		}
	}

	for i := 0; i < len(tokens); i++ {
		switch tokens[i] {
		case "machine":
			flush()
			if i+1 < len(tokens) {
				i++
				cur = &netrcEntry{machine: tokens[i]}
			}
		case "default":
			flush()
			cur = &netrcEntry{isDefault: true}
		case "login":
			if cur != nil && i+1 < len(tokens) {
				i++
				cur.login = tokens[i]
			}
		case "password":
			if cur != nil && i+1 < len(tokens) {
				i++
				cur.password = tokens[i]
			}
		case "account":
			if i+1 < len(tokens) {
				i++
			}
		}
	}
	flush()

	return entries, nil
}

func tokenizeNetrcLine(line string) []string {
	var out []string
	i := 0
	n := len(line)
	for i < n {
		for i < n && (line[i] == ' ' || line[i] == '\t') {
			i++
		}
		if i >= n || line[i] == '#' {
			break
		}
		if line[i] == '"' || line[i] == '\'' {
			q := line[i]
			i++
			var sb strings.Builder
			for i < n && line[i] != q {
				if line[i] == '\\' && i+1 < n {
					i++
				}
				sb.WriteByte(line[i])
				i++
			}
			if i < n && line[i] == q {
				i++
			}
			out = append(out, sb.String())
			continue
		}
		start := i
		for i < n && line[i] != ' ' && line[i] != '\t' && line[i] != '#' {
			i++
		}
		out = append(out, line[start:i])
	}
	return out
}

type wrappedGNMIError struct {
	msg string
	err error
}

func (e *wrappedGNMIError) Error() string { return e.msg }
func (e *wrappedGNMIError) Unwrap() error { return e.err }

// formatConnectError formats a clean, user-friendly login error for interactive
// authentication modals while preserving the underlying gRPC error via Unwrap.
func formatConnectError(backend string, err error) error {
	if err == nil {
		return nil
	}
	st, ok := status.FromError(err)
	if !ok {
		return &wrappedGNMIError{
			msg: fmt.Sprintf("connection failed (%s): %v", backend, err),
			err: err,
		}
	}
	var msg string
	switch st.Code() {
	case codes.Unauthenticated:
		if detail := strings.TrimSpace(st.Message()); detail != "" {
			msg = fmt.Sprintf("authentication failed: %s", detail)
		} else {
			msg = "authentication failed: invalid username or password"
		}
	case codes.PermissionDenied:
		if detail := strings.TrimSpace(st.Message()); detail != "" {
			msg = fmt.Sprintf("permission denied: %s", detail)
		} else {
			msg = "permission denied by SR Linux gNMI server"
		}
	case codes.DeadlineExceeded:
		msg = fmt.Sprintf("connection timed out (%s)", backend)
	case codes.Unavailable:
		msg = fmt.Sprintf("gNMI server unavailable (%s): %s", backend, st.Message())
	default:
		msg = fmt.Sprintf("gNMI error (%s): %s", st.Code(), st.Message())
	}
	return &wrappedGNMIError{msg: msg, err: err}
}

// formatGNMIError translates gRPC status errors into clear, actionable messages.
func formatGNMIError(backend string, err error) error {
	if err == nil {
		return nil
	}
	st, ok := status.FromError(err)
	if !ok {
		return fmt.Errorf("gNMI error (%s): %w", backend, err)
	}
	switch st.Code() {
	case codes.Unauthenticated:
		return fmt.Errorf("gNMI authentication required (%s): %s — set --user/--pass, SRL_HUD_USER/SRL_HUD_PASS, GNMI_USER/GNMI_PASS, or ~/.netrc", backend, st.Message())
	case codes.PermissionDenied:
		return fmt.Errorf("gNMI permission denied (%s): %s", backend, st.Message())
	case codes.Unavailable:
		return fmt.Errorf("gNMI server unavailable (%s): %s", backend, st.Message())
	case codes.DeadlineExceeded:
		return fmt.Errorf("gNMI request timed out (%s): %s", backend, st.Message())
	default:
		return fmt.Errorf("gNMI %s (%s): %s", st.Code(), backend, st.Message())
	}
}

func isAuthError(err error) bool {
	if err == nil {
		return false
	}
	st, ok := status.FromError(err)
	if !ok {
		var unwrapped error = errors.Unwrap(err)
		if unwrapped != nil {
			return isAuthError(unwrapped)
		}
		return false
	}
	return st.Code() == codes.Unauthenticated || st.Code() == codes.PermissionDenied
}
