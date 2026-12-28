package mesh

import (
	"path/filepath"
	"regexp"
	"strings"
)

// distill_model.go — which model a distillation runs under.
//
// Distillation is bulk mining and drafting, so a pool may want it on a
// cheaper model than the session it distils. A `distill:` block sets it, in the
// pool config (every peer) and in a peer's manifest (that peer only), each with
// a model for any harness and per-harness overrides, since a name one harness
// resolves may mean nothing to another. Nothing set anywhere keeps each
// harness's own default: the Claude subagent inherits the session's model and
// the headless runs pass no model flag.

// DistillSettings is a `distill:` block.
type DistillSettings struct {
	// Model applies under every harness that accepts it.
	Model string `yaml:"model,omitempty"`
	// Models overrides Model per harness id (`models: { opencode: provider/x }`).
	Models map[string]string `yaml:"models,omitempty"`
}

// modelFor is this block's model for harness: its per-harness entry, else Model.
func (s DistillSettings) modelFor(harness string) string {
	if m := strings.TrimSpace(s.Models[normHarnessID(harness)]); m != "" {
		return m
	}
	return strings.TrimSpace(s.Model)
}

// reModelName is what a model setting may hold: a harness alias, a full model
// id, a provider/model pair, a bracketed variant suffix. The value lands in a
// subagent's frontmatter and in an argv, so anything else is ignored rather
// than passed on.
var reModelName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/:@\[\]-]*$`)

// modelKeepsDefault reports a setting that asks for the harness's own default.
func modelKeepsDefault(m string) bool { return m == "default" || m == "inherit" }

// harnessTakesModel reports whether harness can be handed model by name.
// opencode resolves only provider/model; a bare alias is skipped there, as
// `ask` does.
func harnessTakesModel(harness, model string) bool {
	if !reModelName.MatchString(model) {
		return false
	}
	if normHarnessID(harness) == HarnessOpencode {
		return strings.Contains(model, "/")
	}
	return true
}

// DistillModel is the model a's distillation runs under harness, or "" for
// the harness's own default. First set wins: the agent's per-harness entry,
// its `model`, then the pool's per-harness entry, its `model`. "default" or
// "inherit" at any level stops the walk and keeps the harness default; so does
// a value the harness cannot take (doctor reports it).
func DistillModel(poolRoot string, a *Agent, harness string) string {
	var levels []DistillSettings
	if a != nil {
		levels = append(levels, a.Distill)
	}
	if poolRoot != "" {
		levels = append(levels, LoadPoolConfig(poolRoot).Settings.Distill)
	}
	for _, s := range levels {
		m := s.modelFor(harness)
		if m == "" {
			continue
		}
		if modelKeepsDefault(m) || !harnessTakesModel(harness, m) {
			return ""
		}
		return m
	}
	return ""
}

// workspaceDistillModel is DistillModel for the agent whose workspace is dest
// (pool root = its parent). A workspace without a readable manifest still gets
// the pool's setting.
func workspaceDistillModel(dest, harness string) string {
	a, _ := LoadAgent(filepath.Join(dest, ManifestName))
	return DistillModel(filepath.Dir(dest), a, harness)
}

// distillSettingsProblems lists what is wrong with one `distill:` block: a
// value that is not a model name, and an opencode entry without a provider.
func distillSettingsProblems(s DistillSettings) []string {
	var out []string
	check := func(key, m string) {
		m = strings.TrimSpace(m)
		if m == "" || modelKeepsDefault(m) {
			return
		}
		if !reModelName.MatchString(m) {
			out = append(out, "`"+key+"` "+quoteModel(m)+" is not a model name — ignored")
		}
	}
	check("distill.model", s.Model)
	for h, m := range s.Models {
		check("distill.models."+h, m)
		if _, err := ResolveHarness(h, 0); err != nil {
			out = append(out, "`distill.models` names unknown harness "+quoteModel(h)+" (registered: "+strings.Join(RegisteredHarnessIDs(), ", ")+")")
			continue
		}
		m = strings.TrimSpace(m)
		if normHarnessID(h) == HarnessOpencode && reModelName.MatchString(m) && !modelKeepsDefault(m) && !strings.Contains(m, "/") {
			out = append(out, "`distill.models."+h+"` "+quoteModel(m)+" has no provider — opencode needs provider/model, so its distill keeps the default")
		}
	}
	return out
}

func quoteModel(s string) string { return `"` + s + `"` }

// distillModelFindings are doctor's findings on the pool's and each peer's
// `distill:` block (warn: a bad value only falls back to the default).
func distillModelFindings(poolRoot string, cfg PoolConfig, agents []*Agent) []DoctorFinding {
	var out []DoctorFinding
	for _, p := range distillSettingsProblems(cfg.Settings.Distill) {
		out = append(out, DoctorFinding{Agent: "pool", Level: "warn", Message: poolRel(poolRoot, PoolConfigFile) + ": " + p})
	}
	for _, a := range agents {
		for _, p := range distillSettingsProblems(a.Distill) {
			out = append(out, DoctorFinding{Agent: a.Name, Level: "warn", Message: ManifestName + ": " + p})
		}
	}
	return out
}
