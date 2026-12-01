package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"srl-hud/internal/datastore"
	"srl-hud/internal/model"
	"srl-hud/internal/parser"
	"srl-hud/internal/schema"
	"srl-hud/internal/tui"
)

// version is overridden at build time via -ldflags "-X main.version=...".
var version = "0.1.0"

// multiFlag collects repeatable or comma-separated string flag values.
type multiFlag []string

func (m *multiFlag) String() string {
	return strings.Join(*m, ",")
}

func (m *multiFlag) Set(val string) error {
	for _, part := range strings.Split(val, ",") {
		part = strings.TrimSpace(part)
		if part != "" {
			*m = append(*m, part)
		}
	}
	return nil
}

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	fs := flag.NewFlagSet("srl-hud", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)

	var (
		socketPath     = fs.String("socket", "", "Explicit gNMI Unix socket path (default: auto-discover /opt/srlinux/var/run/sr_grpc_server_*)")
		address        = fs.String("address", "", "Optional gNMI TCP target address (host:port)")
		username       = fs.String("user", "", "gNMI username (fallback: SRL_HUD_USER, GNMI_USER, ~/.netrc)")
		password       = fs.String("pass", "", "gNMI password (fallback: SRL_HUD_PASS, GNMI_PASS, ~/.netrc)")
		useTLS         = fs.Bool("tls", false, "Enable TLS for gNMI connection (auto-detected for Unix sockets)")
		insecureTLS    = fs.Bool("insecure", true, "Skip TLS certificate verification when using TLS")
		noHUD          = fs.Bool("no-hud", false, "Start with the right HUD panel collapsed")
		noLive         = fs.Bool("no-live", false, "Start with the bottom Live Telemetry dock collapsed to a 1-line summary bar")
		colorMode      = fs.String("color", "auto", "Color profile: auto|truecolor|256|none")
		cachePath      = fs.String("cache-path", "", "Path to YANG schema cache file (default: /var/cache/srl-hud/schema.gob or ~/.cache/srl-hud/schema.gob)")
		rebuildCache   = fs.Bool("rebuild-cache", false, "Force rebuild of the YANG schema cache")
		buildCacheOnly = fs.Bool("build-cache-only", false, "Build/verify the YANG schema cache and exit")
		showVersion    = fs.Bool("version", false, "Print srl-hud version and exit")
		cmdOverride    = fs.String("cmd", "", "Child CLI command to wrap (default: /usr/local/bin/sr_cli; or pass command after --)")
		modelDirs      multiFlag
	)
	fs.Var(&modelDirs, "model-dir", "YANG model directory (repeatable or comma-separated)")

	fs.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: srl-hud [flags] [-- command [args...]]\n\n")
		fmt.Fprintf(os.Stderr, "On-box contextual HUD and YANG X-Ray wrapper for Nokia SR Linux sr_cli.\n\nFlags:\n")
		fs.PrintDefaults()
	}

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	if *showVersion {
		fmt.Printf("srl-hud %s\n", version)
		return 0
	}

	normalizedColor := strings.ToLower(strings.TrimSpace(*colorMode))
	switch normalizedColor {
	case "auto", "truecolor", "256", "none":
	default:
		fmt.Fprintf(os.Stderr, "srl-hud: invalid --color %q (expected auto|truecolor|256|none)\n", *colorMode)
		return 2
	}

	dirs := []string(modelDirs)
	if len(dirs) == 0 {
		dirs = schema.DefaultModelDirs()
	}
	resolvedCache := *cachePath
	if resolvedCache == "" {
		resolvedCache = schema.DefaultCachePath()
	}

	schemaIdx, schemaErr := schema.LoadOrBuild(schema.Options{
		ModelDirs:    dirs,
		CachePath:    resolvedCache,
		ForceRebuild: *rebuildCache,
	})

	if *buildCacheOnly {
		if schemaErr != nil {
			fmt.Fprintf(os.Stderr, "srl-hud: schema cache build failed: %v\n", schemaErr)
			return 1
		}
		stats := schemaIdx.Stats()
		fmt.Printf("srl-hud schema cache ready: %d nodes, %d modules, %d leafrefs (%s) -> %s\n",
			stats.TotalNodes, stats.Modules, stats.LeafRefs, stats.LoadDuration.Round(1e6), resolvedCache)
		return 0
	}

	var schemaProvider model.SchemaIndex
	if schemaErr == nil && schemaIdx != nil {
		schemaProvider = schemaIdx
	}

	// Discover live gNMI datastore provider; degrade gracefully to YANG-only NoopProvider.
	baseDSCfg := datastore.Config{
		SocketPath:         *socketPath,
		Address:            *address,
		UseTLS:             *useTLS,
		InsecureSkipVerify: *insecureTLS,
		Schema:             schemaProvider,
	}
	discoverCfg := baseDSCfg
	discoverCfg.Username = *username
	discoverCfg.Password = *password

	var dataProvider model.DataProvider
	gnmiProvider, dsErr := datastore.Discover(discoverCfg)
	if dsErr != nil {
		dataProvider = datastore.NewNoopProvider(dsErr.Error())
	} else {
		dataProvider = gnmiProvider
	}
	defer func() {
		_ = dataProvider.Close()
	}()

	// Filter YANG schema to the running SR Linux device's active modules and enabled
	// if-feature flags so only commands valid for this chassis/platform are suggested.
	if schemaIdx != nil {
		var caps *model.DeviceCapabilities
		if gnmiProvider != nil && gnmiProvider.Connected() {
			capCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			if liveCaps, err := gnmiProvider.GetDeviceCapabilities(capCtx); err == nil && liveCaps != nil {
				caps = liveCaps
			}
			cancel()
		}
		if caps == nil && usesSRLinuxSystemModels(dirs) {
			if cfgCaps, err := schema.LoadDeviceCapabilitiesFromConfigFile(schema.DefaultSRLinuxConfigPath); err == nil && cfgCaps != nil {
				caps = cfgCaps
			}
		}
		if caps != nil {
			schemaIdx.ApplyCapabilities(caps)
		}
	}

	defaultUser := strings.TrimSpace(*username)
	if defaultUser == "" {
		defaultUser = strings.TrimSpace(os.Getenv("SRL_HUD_USER"))
	}
	if defaultUser == "" {
		defaultUser = strings.TrimSpace(os.Getenv("GNMI_USER"))
	}

	// Load custom SR Linux [prompt] template from /etc/opt/srlinux/srlinux.rc / ~/.srlinuxrc if configured.
	_, _ = parser.LoadDefaultSRLinuxPromptTemplate()

	childCmd := resolveChildCommand(*cmdOverride, fs.Args())

	err := tui.Run(tui.Config{
		Command: childCmd,
		Schema:  schemaProvider,
		Data:    dataProvider,
		ConnectFunc: func(user, pass string) (model.DataProvider, error) {
			return datastore.ConnectWithCredentials(baseDSCfg, user, pass)
		},
		DefaultUsername:      defaultUser,
		InitialHUDOpen:       !*noHUD,
		InitialLiveCollapsed: *noLive,
		ColorMode:            normalizedColor,
		Version:         version,
	})
	if err != nil {
		var tuiExit *tui.ExitError
		if errors.As(err, &tuiExit) {
			return tuiExit.ExitCode()
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode()
		}
		fmt.Fprintf(os.Stderr, "srl-hud: %v\n", err)
		return 1
	}
	return 0
}

func usesSRLinuxSystemModels(dirs []string) bool {
	for _, d := range dirs {
		if strings.HasPrefix(strings.TrimSpace(d), "/opt/srlinux/models") {
			return true
		}
	}
	return false
}

func resolveChildCommand(cmdFlag string, positional []string) []string {
	if len(positional) > 0 {
		return positional
	}
	if strings.TrimSpace(cmdFlag) != "" {
		return strings.Fields(cmdFlag)
	}
	return []string{"/usr/local/bin/sr_cli"}
}
