package parser

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"srl-hud/internal/model"
)

func TestPromptTemplateSingleLineAndMultiLine(t *testing.T) {
	t.Cleanup(func() { SetCustomPromptTemplate(nil) })

	// 1. Custom single-line prompt with style specifiers, dirty flag, mode, pwc, and host.
	tmpl, err := CompilePromptTemplate(`({modified_flags}{mode:cyan}) [{pwc:green}] {host}# `)
	if err != nil {
		t.Fatalf("CompilePromptTemplate single-line: %v", err)
	}
	SetCustomPromptTemplate(tmpl)

	ctx := ParsePromptAndLine([]string{
		"(* candidate) [network-instance default protocols] leaf1# bgp group SP",
	}, 0)
	if ctx.Mode != model.CLIModeCLI || ctx.Datastore != model.DatastoreCandidate || !ctx.Dirty {
		t.Fatalf("unexpected datastore/dirty: %+v", ctx)
	}
	if ctx.Hostname != "leaf1" {
		t.Fatalf("expected Hostname=leaf1, got %q", ctx.Hostname)
	}
	if !slices.Equal(ctx.PromptPath, []string{"network-instance", "default", "protocols"}) {
		t.Fatalf("unexpected PromptPath: %v", ctx.PromptPath)
	}
	if !slices.Equal(ctx.Tokens, []string{"bgp", "group", "SP"}) || ctx.CurrentToken != "SP" {
		t.Fatalf("unexpected command tokens: %v current=%q", ctx.Tokens, ctx.CurrentToken)
	}

	// Empty command line with trailing space stripped by terminal row extraction.
	ctxEmpty := ParsePromptAndLine([]string{
		"(running) [/] leaf1#",
	}, 0)
	if ctxEmpty.Mode != model.CLIModeCLI || ctxEmpty.Datastore != model.DatastoreRunning || ctxEmpty.Dirty {
		t.Fatalf("unexpected empty custom prompt ctx: %+v", ctxEmpty)
	}
	if len(ctxEmpty.PromptPath) != 0 || len(ctxEmpty.Tokens) != 0 {
		t.Fatalf("expected root idle prompt, got path=%v tokens=%v", ctxEmpty.PromptPath, ctxEmpty.Tokens)
	}

	// 2. Custom multi-line prompt with xpath_pwc and mode_and_session.
	tmpl2, err := CompilePromptTemplate("\n<{modified_flags}{mode_and_session}> ({xpath_pwc})\n{aaa_user}@{host}> ")
	if err != nil {
		t.Fatalf("CompilePromptTemplate multi-line: %v", err)
	}
	SetCustomPromptTemplate(tmpl2)

	ctx2 := ParsePromptAndLine([]string{
		"<candidate shared default> (/interface[name=ethernet-1/1])",
		"admin@leaf1> subinterface 0 ",
	}, 1)
	if ctx2.Mode != model.CLIModeCLI || ctx2.Datastore != model.DatastoreCandidate || ctx2.CandidateMode != "shared" || ctx2.CandidateName != "default" {
		t.Fatalf("unexpected multi-line custom prompt datastore: %+v", ctx2)
	}
	if ctx2.Username != "admin" || ctx2.Hostname != "leaf1" {
		t.Fatalf("unexpected user/host: %q / %q", ctx2.Username, ctx2.Hostname)
	}
	if !slices.Equal(ctx2.PromptPath, []string{"interface", "ethernet-1/1"}) {
		t.Fatalf("unexpected xpath PromptPath: %v", ctx2.PromptPath)
	}
	if !slices.Equal(ctx2.Tokens, []string{"subinterface", "0"}) || !ctx2.TrailingSpace {
		t.Fatalf("unexpected command tokens: %v trailing=%v", ctx2.Tokens, ctx2.TrailingSpace)
	}

	// Unbracketed slash-delimited xpath with ethernet-1/1 also preserves the interface name cleanly.
	ctx2b := ParsePromptAndLine([]string{
		"<running> (/interface/ethernet-1/1)",
		"admin@leaf1> description",
	}, 1)
	if !slices.Equal(ctx2b.PromptPath, []string{"interface", "ethernet-1/1"}) {
		t.Fatalf("unexpected unbracketed xpath PromptPath: %v", ctx2b.PromptPath)
	}
}

func TestLoadPromptTemplateFromRCFilesAndValidation(t *testing.T) {
	dir := t.TempDir()
	globalRC := filepath.Join(dir, "srlinux.rc")
	userRC := filepath.Join(dir, ".srlinuxrc")

	globalContent := `
[prompt]
value = "\n--{{ {modified_flags}{short_yang_models}{mode_and_session} }}--[ {pwc} ]--\n{short_redundancy}{hw_slot}:{aaa_user}@{host}# "
`
	userContent := `
[alias]
foo = "bar"

[prompt]
value = "({modified_flags}{mode_and_session}) [{pwc}] {host}# "
`
	if err := os.WriteFile(globalRC, []byte(globalContent), 0o644); err != nil {
		t.Fatalf("write globalRC: %v", err)
	}
	if err := os.WriteFile(userRC, []byte(userContent), 0o644); err != nil {
		t.Fatalf("write userRC: %v", err)
	}

	// Global stock prompt is detected as stock style.
	stockTmpl, err := LoadPromptTemplateFromRCFiles(globalRC)
	if err != nil || stockTmpl == nil || !stockTmpl.isStockStyle {
		t.Fatalf("expected stock prompt template to be detected as stock style, tmpl=%+v err=%v", stockTmpl, err)
	}

	// User override takes precedence over globalRC.
	userTmpl, err := LoadPromptTemplateFromRCFiles(globalRC, userRC)
	if err != nil || userTmpl == nil || userTmpl.isStockStyle {
		t.Fatalf("expected custom user prompt template, tmpl=%+v err=%v", userTmpl, err)
	}

	// Incomplete prompt missing {pwc} or mode must be rejected cleanly so built-in parser remains safe.
	if _, err := CompilePromptTemplate("{host}# "); err == nil {
		t.Fatalf("expected error for prompt template missing {pwc} and mode")
	}
}
