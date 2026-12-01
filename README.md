# srl-hud

On-box contextual HUD and click-to-inspect YANG X-Ray TUI wrapper for Nokia SR Linux `sr_cli`.

`srl-hud` wraps native `sr_cli` in a real PTY + VT100 terminal emulator on the left while adding a collapsible contextual HUD panel on the right. When the HUD is closed (`F2` or `Ctrl+\`), it looks and behaves like stock `sr_cli`.

## Features

- **Native `sr_cli` PTY wrapper**: Full interactive `sr_cli` experience (tab completion, `?`, history, paging, colors, resizing, and width-aware mid-token soft-wrap handling) with `TERM=xterm-256color` inside the child PTY.
- **Click-to-Inspect YANG X-Ray + Back History**: Click any line or token in `info`, `info flat`, `show`, or prompt headers to inspect its compiled SR Linux YANG schema node — path, module, config/state badge, full description, type/enums/ranges/defaults, `must`/`when` constraints, `leafref` target, live operational/running value, and referenced object preview. Follow `LeafRef →` links or inspect child nodes and step backward via `Backspace` or clicking `[← Back]`.
- **Realtime gNMI `Subscribe` Live Telemetry Dock (`F3` / `l` / `--no-live`)**: Streams live operational state inside a **fixed-height, collapsible bottom dock** so `CHILDREN` and Input Assist never shift vertically as you navigate. Collapse it anytime to a single 1-line live summary strip (`▸ LIVE BGP (default) • 2/2 est [F3]`):
  - **Live Interface Card**: Oper/admin state badges, speed, MTU, description, live Rx/Tx throughput (`bps`/`kbps`/`Mbps`/`Gbps`), highlighted error/discard counters, and LLDP neighbors.
  - **Live VXLAN Card**: `vxlan-interface` oper status, ingress VNI, `bridged`/`routed` type, source IP, and bound network-instance (`[FREE]` vs `[vrf]`).
  - **Live VRF Card**: Network-instance type, oper state, Router-ID, all configured protocols (`BGP`, `OSPF`, `IS-IS`, `EVPN`, `STATIC`, etc.), and bound subinterfaces with live status dots & IPv4 addresses.
  - **Live BGP / OSPF / IS-IS Protocol Cards**: Local AS/Router-ID/NET/areas and color-coded live neighbor/adjacency tables (`● established/full/up`, `◯ active/2way/init`, `✕ idle/down`).
- **Smart Config vs. State Filtering & Mode-Aware Suggestions**:
  - In `running` and `candidate` modes, `CHILDREN` hides `RO` state-only items by default (toggle via `[+N RO · a]`, `a` in HUD, or `Alt+A`) and **prefix-filters live** as you type a child keyword.
  - In `running` mode, list-key suggestions strictly show **already-configured instances** from `CONFIG` (never unconfigured hardware ports or state-only entries); in `candidate` mode, `leafref` and `enum`/`identityref` creation choices are surfaced (noting `(committed)` when `* candidate` has uncommitted edits until `commit` triggers auto-refresh).
- **Instant Fuzzy YANG Search (`F4` or `/` in HUD)**: Search all 18,448+ indexed SR Linux YANG paths and descriptions locally in `<1ms` — press `Enter` to open in YANG X-Ray or `Tab` to insert the CLI path straight into `sr_cli`.
- **Live `enum` / `identityref` & Constraints Card**: Typing non-`leafref` leaves (like `admin-state `, `version `, `mtu `) surfaces valid enum/identityref/boolean choices (with `(default)` badged and `Alt+1..9` / click completion) plus range, units, pattern, and description with zero network calls.
- **Instant Post-Commit Refresh**: Automatically invalidates caches and refreshes HUD views the moment `* candidate` commits cleanly (`Dirty: true → false`).
- **Live Contextual Right HUD**: Automatically follows your active `sr_cli` prompt context and typed command:
  - **Interface / Subinterface `leafref` helper**: Live interface & subinterface table showing oper status, IPv4/IPv6 addresses, descriptions, and `[FREE]` vs bound network-instance badges (`[default]`, `[vrf-cust]`).
  - **Routing Policy `leafref` preview**: Lists policies with inline statement matches (including resolved `prefix-set` CIDRs) and actions (`accept`/`reject`/modifications).
  - **Scoped Generic `leafref`, List-Key & Container overview**: Scoped live candidates and live object previews for any YANG `leafref` or list key (`prefix-set`, `peer-group`, OSPF/IS-IS instances, TLS profiles, ACLs, etc.), with smart partial-token completion (prefix suffix completion or substring replacement).
  - **Click / Hotkey Insertion**: Click a candidate row or press `Alt+1`..`Alt+9` to complete the selected value cleanly into the active `sr_cli` command line.
- **One-Key In-TUI gNMI Login Modal (`F6` or `u` in HUD)**: Press `F6` (or click `YANG-only` / `gNMI ✓` on the footer bar) to authenticate directly in memory with a masked password input and immediately enable live gNMI queries and realtime `Subscribe` streams without restarting `sr_cli`.
- **Resizable Split Divider**: Drag the vertical HUD border (`┃` center grip) with the mouse or press `Alt+-` / `Alt+=` (or `Alt+,` / `Alt+.`) to narrow/widen the HUD pane in 4-column increments.
- **Datastore Mode Awareness (`running` / `candidate` / `state`)**: Distinct color-coded badges and mode-aware HUD behavior — `state` mode prioritizes `RO` operational leaves and queries `STATE` in X-Ray; `running` and `candidate` prioritize `CONFIG` with a prominent `*` uncommitted indicator when dirty.
- **Graceful Degradation**: Runs directly on SR Linux as a standalone binary (no `app_mgr` daemon or NDK registration). If no gNMI socket or credentials are available at startup, `srl-hud` launches in YANG-only mode and lets you authenticate at any time via `F6`.

## Keybindings & Mouse Controls

| Shortcut / Action | Behavior |
|---|---|
| `F1` (or `?` in HUD / click `[?]`) | Open / close Quick Help shortcut cheat sheet & session info |
| `F2` or `Ctrl+\` | Toggle right HUD panel open/closed |
| `F3` (or `l` in HUD / `Alt+l` / click dock) | Expand / collapse fixed-height bottom Live Telemetry dock |
| `F4` (or `/` in HUD) | Open instant fuzzy YANG schema search (`Enter` X-Ray, `Tab` insert path) |
| `F5` (or `r` in HUD) | Refresh live gNMI data and restart active realtime stream |
| `F6` (or `u` in HUD / click `YANG-only` or `gNMI ✓`) | Open in-TUI gNMI login modal (in-memory credentials only) |
| `F7` (or `m` in HUD) | Toggle mouse capture on/off (native `Shift+Drag` copy/paste always works) |
| `Ctrl+]` | Switch keyboard focus between CLI pane and HUD pane |
| `Alt+-` / `Alt+=` (or `Alt+,` / `Alt+.`) | Narrow / widen right HUD panel by 4 columns |
| Drag vertical divider (`┃`) | Resize CLI vs. HUD split width smoothly with the mouse |
| `Alt+1` .. `Alt+9` | Complete candidate (or filtered child) 1..9 cleanly into `sr_cli` while typing |
| Left click on output text (CLI pane) | Inspect clicked line/token in YANG X-Ray (`Alt+Click` also inspects active prompt; clicking from HUD or on blank space just refocuses CLI) |
| Left click (HUD row) | Always completes the clicked item (child or candidate) into `sr_cli` |
| Click `ⓘ` / Right-click (HUD row) | Inspect that item in `2:X-Ray` with its live datastore value |
| `Backspace` (or click `[← Back]`) | Navigate backward through YANG X-Ray inspection history |
| `1` / `2` (HUD focused) | Switch HUD mode (`Context` / `YANG X-Ray`) |
| `Up`/`Down` or `j`/`k` (HUD) | Navigate candidates or scroll X-Ray details |
| `Enter` (HUD) | Complete selected item into `sr_cli` (or follow `LeafRef →` in X-Ray) |
| `x` (HUD) | Inspect selected `1:Context` item in `2:X-Ray` |
| `i` (X-Ray) | Type the inspected YANG node keyword straight into `sr_cli` |
| `Esc` (HUD / Modal) | Close help/search/auth modal or return keyboard focus to `sr_cli` |

## Architecture

```text
cmd/srl-hud/         CLI entrypoint, flag parsing, schema/datastore wiring
internal/model/      Shared domain types & interfaces (SchemaIndex, DataProvider, CLIContext)
internal/parser/     SR Linux prompt, command, and clicked-line YANG path resolver
internal/schema/     YANG 1.1 indexer (goyang) with leafref resolution and gob disk cache
internal/datastore/  Local gNMI Unix-socket auto-discovery, auth, caching, and queries
internal/tui/        Bubble Tea + creack/pty + charmbracelet/x/vt split-pane TUI
packaging/           nfpm manifest and Debian postinstall script
scripts/             Static linux/amd64 .deb build script
lab/                 Single-node Containerlab SR Linux development topology
```

## Datastore Discovery & Credentials

When launched on an SR Linux node, `srl-hud` automatically scans `/opt/srlinux/var/run/sr_grpc_server_*` (preferring plaintext `sr_grpc_server_insecure-mgmt`, falling back to TLS `sr_grpc_server_mgmt`).

Credentials are **never hardcoded**. They are resolved dynamically in order:
1. CLI flags: `--user` / `--pass`
2. Environment variables: `SRL_HUD_USER` / `SRL_HUD_PASS` (or `GNMI_USER` / `GNMI_PASS`)
3. `~/.netrc` (`chmod 600`), matching `machine srl-hud`, the node hostname, `localhost`, or `default`

Example `~/.netrc`:
```text
machine srl-hud
  login admin
  password <your-password>
```

## CLI Flags

```text
srl-hud [flags] [-- command [args...]]
```

- `--socket <path>` — Explicit gNMI Unix socket path
- `--address <host:port>` — Optional gNMI TCP target
- `--user <name>` / `--pass <pass>` — gNMI credentials
- `--tls` / `--insecure` — TLS configuration
- `--no-hud` — Start with right HUD collapsed
- `--no-live` — Start with the bottom Live Telemetry dock collapsed to a 1-line live summary bar
- `--color auto|truecolor|256|none` — Color profile override
- `--model-dir <dir>` — YANG model directory (repeatable or comma-separated)
- `--cache-path <file>` — Schema gob cache path (default `/var/cache/srl-hud/schema.gob` or `~/.cache/srl-hud/schema.gob`)
- `--rebuild-cache` — Force rebuild of schema cache
- `--build-cache-only` — Build/verify schema cache and exit
- `--cmd <command>` — Override wrapped command (default `/usr/local/bin/sr_cli`)
- `--version` — Print version and exit

## Custom SR Linux Prompts

`srl-hud` automatically loads custom `[prompt]` templates from `/etc/opt/srlinux/srlinux.rc` and `~/.srlinuxrc` at startup (falling back to the standard SR Linux prompt format when unmodified).

Because the right-hand HUD tracks your active CLI position from the prompt, any custom prompt must include:
- A **context path** variable: `{pwc}` (or `{xpath_pwc}`)
- A **datastore mode** variable: `{mode_and_session}`, `{mode_and_session_type}`, or `{mode}`
- Optionally `{modified_flags}` (or `{modified}`) if you want the uncommitted `*` candidate indicator and automatic post-commit refresh

Custom prompts that omit the context path or datastore mode are ignored and fall back to root `/` context tracking.

## Building & Installing on SR Linux

Build the static `linux/amd64` binary and Debian package (`dist/srl-hud_0.1.0_amd64.deb`):

```bash
./scripts/build-deb.sh
```

Copy and install on an SR Linux node (or Containerlab node):

```bash
docker cp dist/srl-hud_0.1.0_amd64.deb clab-srl-hud-leaf1:/tmp/
docker exec clab-srl-hud-leaf1 dpkg -i /tmp/srl-hud_0.1.0_amd64.deb
```

Then run `srl-hud` directly inside an interactive shell on the node:

```bash
docker exec -it -e SRL_HUD_USER=admin -e SRL_HUD_PASS=<password> clab-srl-hud-leaf1 srl-hud
```
