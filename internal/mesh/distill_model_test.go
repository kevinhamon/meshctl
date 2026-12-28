package mesh

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// distillPool is a pool root whose config holds cfg, with one agent
// workspace "peer" whose manifest holds manifest.
func distillPool(t *testing.T, cfg, manifest string) (root string, a *Agent) {
	t.Helper()
	root = t.TempDir()
	if err := os.MkdirAll(PoolDir(root), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(PoolMarkerPath(root), []byte("name: test\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(PoolConfigPath(root), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "peer")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	mp := filepath.Join(dir, ManifestName)
	if err := os.WriteFile(mp, []byte("name: peer\n"+manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	a, err := LoadAgent(mp)
	if err != nil {
		t.Fatal(err)
	}
	return root, a
}

func TestDistillModel_Precedence(t *testing.T) {
	cases := []struct {
		name, cfg, manifest, harness, want string
	}{
		{"nothing set keeps the default", "", "", HarnessClaude, ""},
		{"pool model", "distill:\n  model: haiku\n", "", HarnessClaude, "haiku"},
		{"pool per-harness beats pool model", "distill:\n  model: haiku\n  models:\n    claude: sonnet\n", "", HarnessClaude, "sonnet"},
		{"agent model beats pool per-harness", "distill:\n  models:\n    claude: sonnet\n", "distill:\n  model: opus\n", HarnessClaude, "opus"},
		{"agent per-harness beats agent model", "", "distill:\n  model: opus\n  models:\n    claude: haiku\n", HarnessClaude, "haiku"},
		{"agent inherit stops the walk", "distill:\n  model: haiku\n", "distill:\n  model: inherit\n", HarnessClaude, ""},
		{"opencode skips a bare alias", "distill:\n  model: haiku\n", "", HarnessOpencode, ""},
		{"opencode takes provider/model", "distill:\n  model: haiku\n  models:\n    opencode: anthropic/claude-haiku\n", "", HarnessOpencode, "anthropic/claude-haiku"},
		{"a non-model value is dropped", "distill:\n  model: \"haiku --dangerously-skip-permissions\"\n", "", HarnessClaude, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			root, a := distillPool(t, c.cfg, c.manifest)
			if got := DistillModel(root, a, c.harness); got != c.want {
				t.Fatalf("DistillModel = %q, want %q", got, c.want)
			}
		})
	}
}

func TestDistillCmd_CarriesModel(t *testing.T) {
	v2 := strings.Join(opencodeHarness{major: 2}.DistillCmd("P", "anthropic/x"), " ")
	if v2 != "opencode run --standalone --auto --model anthropic/x P" {
		t.Fatalf("opencode V2 argv = %q", v2)
	}
	v1 := strings.Join(opencodeHarness{major: 1}.DistillCmd("P", "haiku"), " ")
	if v1 != "opencode run P" {
		t.Fatalf("a bare alias must not reach opencode: %q", v1)
	}
	argv := peerDistillArgv("P", "haiku")
	m, at := -1, -1
	for i, s := range argv {
		switch s {
		case "--model":
			m = i
		case "--allowedTools":
			at = i
		}
	}
	if m < 0 || argv[m+1] != "haiku" || m > at {
		t.Fatalf("peer distill argv must carry --model ahead of --allowedTools: %v", argv)
	}
	if hasString(peerDistillArgv("P", ""), "--model") {
		t.Fatalf("no model ⇒ no --model flag")
	}
}

func TestEnsureDistillerAgent_RendersModel(t *testing.T) {
	root, _ := distillPool(t, "distill:\n  model: haiku\n", "")
	dest := filepath.Join(root, "peer")
	if _, err := ensureDistillerAgent(dest); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dest, ".claude", "agents", "distiller.md")
	b, _ := os.ReadFile(out)
	if !strings.Contains(string(b), "\nmodel: haiku\n") || strings.Contains(string(b), "__DISTILL_MODEL__") {
		t.Fatalf("distiller frontmatter does not carry the pool's model:\n%s", b)
	}

	// Clearing the setting brings the subagent back to the session's model.
	if err := os.WriteFile(PoolConfigPath(root), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	notes, err := ensureDistillerAgent(dest)
	if err != nil || len(notes) == 0 {
		t.Fatalf("a changed setting must refresh the managed file: notes=%v err=%v", notes, err)
	}
	b, _ = os.ReadFile(out)
	if !strings.Contains(string(b), "\nmodel: inherit\n") {
		t.Fatalf("no setting ⇒ model: inherit:\n%s", b)
	}

	// The upgrade plan shows a setting change before apply rewrites the file.
	if acts, _ := planClaudeWiring(dest, 0); hasSubstring(acts, "distiller.md") {
		t.Fatalf("an up-to-date distiller must plan nothing: %v", acts)
	}
	if err := os.WriteFile(PoolConfigPath(root), []byte("distill:\n  model: sonnet\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if acts, _ := planClaudeWiring(dest, 0); !hasSubstring(acts, "distiller.md") {
		t.Fatalf("a changed distill model must show in the upgrade plan: %v", acts)
	}
}

func hasSubstring(list []string, sub string) bool {
	for _, s := range list {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

func TestDistillModelFindings(t *testing.T) {
	root, a := distillPool(t,
		"distill:\n  models:\n    opencode: haiku\n    nosuch: x\n",
		"distill:\n  model: \"two words\"\n")
	got := distillModelFindings(root, LoadPoolConfig(root), []*Agent{a})
	var msgs []string
	for _, f := range got {
		msgs = append(msgs, f.Agent+": "+f.Message)
	}
	all := strings.Join(msgs, "\n")
	for _, want := range []string{"has no provider", "unknown harness \"nosuch\"", "peer: agent.yaml: `distill.model` \"two words\" is not a model name"} {
		if !strings.Contains(all, want) {
			t.Errorf("missing finding %q in:\n%s", want, all)
		}
	}
	clean, b := distillPool(t, "distill:\n  model: haiku\n  models:\n    opencode: anthropic/x\n", "")
	if f := distillModelFindings(clean, LoadPoolConfig(clean), []*Agent{b}); len(f) != 0 {
		t.Fatalf("valid settings must raise nothing: %+v", f)
	}
}
