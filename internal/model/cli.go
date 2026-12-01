package model

// CLIMode identifies the detected interactive mode of the wrapped PTY.
type CLIMode string

const (
	CLIModeCLI     CLIMode = "cli"
	CLIModePager   CLIMode = "pager"
	CLIModeBash    CLIMode = "bash"
	CLIModeUnknown CLIMode = "unknown"
)

// SR Linux datastore and candidate mode constants.
const (
	DatastoreRunning   = "running"
	DatastoreCandidate = "candidate"
	DatastoreState     = "state"

	CandidateShared  = "shared"
	CandidatePrivate = "private"
)

// CLIContext captures the parsed SR Linux CLI state from the current PTY screen.
type CLIContext struct {
	// Datastore is "running", "candidate", "state", or "" if unknown/bash.
	Datastore string

	// CandidateMode is "shared", "private", or "" when not in candidate mode.
	CandidateMode string

	// CandidateName is the optional candidate datastore name (e.g. "default").
	CandidateName string

	// Dirty is true when the SR Linux prompt indicates uncommitted changes ('*' flag).
	Dirty bool

	// PromptFlags preserves raw status marker characters from the prompt header
	// (e.g. "*", "+", "+*", "!").
	PromptFlags string

	// Hostname is the node hostname extracted from the prompt (e.g. "leaf1").
	Hostname string

	// Username is the CLI username when present in SR Linux prompts (e.g. "root" in "A:root@leaf1#").
	Username string

	// SlotPrefix is the CPM/slot prefix before ':' in SR Linux prompts (e.g. "A").
	SlotPrefix string

	// PromptPath holds normalized CLI context segments from the prompt header,
	// e.g. ["network-instance", "default", "protocols", "bgp"].
	PromptPath []string

	// RawPromptLine is the matched "--{ ... }--[ ... ]--" header line, if found.
	RawPromptLine string

	// RawCommandLine is the user-typed command text after the prompt (e.g. after "A:leaf1# ").
	RawCommandLine string

	// Command is the recognized leading CLI command verb (e.g. "set", "delete",
	// "enter", "info", "show"), or "" if none.
	Command string

	// Tokens are the quote-aware parsed tokens from RawCommandLine.
	Tokens []string

	// ActivePath is the resolved concrete path combining PromptPath and the
	// typed command segments (handling absolute '/', '..', etc.).
	ActivePath []string

	// CurrentToken is the token currently being typed at the end of RawCommandLine
	// (empty when TrailingSpace is true or no tokens are typed).
	CurrentToken string

	// TrailingSpace is true when RawCommandLine ends with whitespace after a token.
	TrailingSpace bool

	// Mode indicates whether the terminal is at an SR Linux CLI prompt, pager,
	// Linux bash prompt, or unknown state.
	Mode CLIMode

	// PromptRow is the 0-based row index of the detected prompt line, or -1 if none.
	PromptRow int
}

// ClickSource identifies what kind of terminal line a user clicked on.
type ClickSource string

const (
	ClickSourceInfoBlock ClickSource = "info-block"
	ClickSourceInfoFlat  ClickSource = "info-flat"
	ClickSourcePrompt    ClickSource = "prompt"
	ClickSourceShow      ClickSource = "show"
	ClickSourceUnknown   ClickSource = "unknown"
)

// ClickedTarget describes the YANG/CLI target resolved from a mouse click
// in the sr_cli terminal viewport.
type ClickedTarget struct {
	// RawLine is the clicked terminal line (ANSI-stripped).
	RawLine string

	// ClickedWord is the specific token/word under the clicked column.
	ClickedWord string

	// ReconstructedPath is the concrete SR Linux CLI path including list keys,
	// e.g. "/interface ethernet-1/1 subinterface 0 ipv4 admin-state".
	ReconstructedPath string

	// PathSegments are the concrete CLI path segments corresponding to ReconstructedPath.
	PathSegments []string

	// SchemaPath is the normalized YANG schema path without list key values,
	// e.g. "/interface/subinterface/ipv4/admin-state".
	SchemaPath string

	// KeyValues maps list names (and secondary key names for multi-key lists)
	// to their extracted concrete values along the path, e.g. {"interface": "ethernet-1/1", "subinterface": "0"}.
	KeyValues map[string]string

	// ReferencedValue is the primary value on a leaf/leaf-list line (e.g. "IMPORT-SPINE"
	// when clicking "import-policy [ IMPORT-SPINE ]", or the specific value clicked).
	ReferencedValue string

	// ReferencedValues holds all extracted values on a leaf or leaf-list line.
	ReferencedValues []string

	// Source identifies the syntactic format of the clicked line.
	Source ClickSource
}
