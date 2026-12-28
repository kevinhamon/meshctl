package mesh

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Wiring checks for defects that are invisible at runtime.
//
// Each of these shipped silently: the mesh looked configured, agents ran, and
// the only symptom was work quietly not happening. A missing distiller binding
// is indistinguishable from a model that chose not to distil; a role file that
// never loads is indistinguishable from a model ignoring it. Those cost far
// more to diagnose than to detect, so detect them.

// harnessDoctorCheck is what doctor knows about one harness's wiring in a
// workspace: the adapter-specific half of the checks. Core doctor code
// iterates the harnesses a workspace is wired for and looks each up here; a
// harness with no entry gets only the generic checks.
type harnessDoctorCheck struct {
	// wiring checks the files the adapter writes: gate, plugin, config.
	wiring func(a *Agent) []DoctorFinding
	// distillerBinding is the workspace-relative subagent definition the
	// boundary nudge asks the model to spawn ("" ⇒ none to check).
	distillerBinding string
	// transcript: the harness's bridge hands session capture a transcript
	// path, so records have content without git.
	transcript bool
}

var harnessDoctorChecks = map[string]harnessDoctorCheck{
	HarnessClaude:   {wiring: claudeGateFindings, distillerBinding: ".claude/agents/distiller.md", transcript: true},
	HarnessOpencode: {wiring: opencodeWiringFindings},
}

// doctorHarnessIDs is the harnesses doctor checks a workspace for: every
// harness it is wired for, else (wired for none) the agent's preferred one,
// so a bare workspace reports its missing gate.
func doctorHarnessIDs(a *Agent) []string {
	if ids := WiredHarnesses(a.Dir()); len(ids) > 0 {
		return ids
	}
	return []string{a.HarnessName()}
}

// gateWiringFindings verifies the fail-closed enforcement gate is installed and
// current for every harness the workspace is wired for. Without it the mesh is
// advisory only — the exact defect that keeps looking "fixed" (hooks wired,
// doctrine written) while the model routes around it. An unwired gate is an
// error, not a warning: it means doctrine is optional.
func gateWiringFindings(a *Agent) []DoctorFinding {
	var out []DoctorFinding
	for _, id := range doctorHarnessIDs(a) {
		if c := harnessDoctorChecks[id]; c.wiring != nil {
			out = append(out, c.wiring(a)...)
		}
	}
	return append(out, peerPlanFindings(a)...)
}

// harnessCoverageFindings compares the harnesses a workspace is wired for
// with the ones it should be (AgentWireSet against installed): an installed
// harness it is not wired for (warn — `pool upgrade` wires it), a wired
// harness not installed on this host (info), and a preferred harness that is
// not installed (warn). With no harness installed at all there is nothing to
// compare against; Doctor reports that once for the pool (noHarnessFinding).
func harnessCoverageFindings(a *Agent, installed []InstalledHarness) []DoctorFinding {
	if len(installed) == 0 {
		return nil
	}
	var out []DoctorFinding
	wired := map[string]bool{}
	for _, id := range WiredHarnesses(a.Dir()) {
		wired[id] = true
	}
	if pref := a.HarnessName(); !installedHas(installed, pref) {
		out = append(out, DoctorFinding{Agent: a.Name, Level: "warn",
			Message: "preferred harness " + harnessIDLabel(pref) + " (agent.yaml `harness:`) is not installed on this host — " +
				"sessions here run under another wired harness; install it or change `harness:`"})
	}
	for _, h := range agentWireSetFrom(filepath.Dir(a.Dir()), a.HarnessName(), installed) {
		if !wired[h.ID] {
			out = append(out, DoctorFinding{Agent: a.Name, Level: "warn",
				Message: harnessIDLabel(h.ID) + " is installed but this workspace is not wired for it — run `meshctl pool upgrade`"})
		}
	}
	for _, id := range WiredHarnesses(a.Dir()) {
		if !installedHas(installed, id) {
			out = append(out, DoctorFinding{Agent: a.Name, Level: "info",
				Message: "wired for " + harnessIDLabel(id) + ", which is not installed on this host — its wiring is left as is"})
		}
	}
	return out
}

// noHarnessFinding is doctor's machine-level note when no registered harness
// is installed on this host (or none is on doctor's PATH): wiring is still
// checked, but not against the host, and scaffolds wire only each agent's
// preferred harness.
func noHarnessFinding(installed []InstalledHarness) []DoctorFinding {
	if len(installed) > 0 {
		return nil
	}
	return []DoctorFinding{{Agent: "-", Level: "info",
		Message: "no registered harness (" + strings.Join(RegisteredHarnessIDs(), ", ") + ") is installed on this host's PATH — " +
			"wiring is not checked against installed harnesses, and new agents are wired for their preferred harness only"}}
}

// claudeGateFindings checks the Claude Code wiring: the PreToolUse gate in
// .claude/settings.json, its matchers and wiring version, and the session's
// directory grants for in-session peers.
func claudeGateFindings(a *Agent) []DoctorFinding {
	path := filepath.Join(a.Dir(), ".claude", "settings.json")
	b, err := os.ReadFile(path)
	if err != nil {
		return []DoctorFinding{{Agent: a.Name, Level: "error",
			Message: "no .claude/settings.json — mesh enforcement gate not installed; run `meshctl agent onboard " + a.Name + "`"}}
	}
	var root map[string]any
	if json.Unmarshal(b, &root) != nil {
		return []DoctorFinding{{Agent: a.Name, Level: "error",
			Message: ".claude/settings.json is not valid JSON — enforcement gate cannot be verified"}}
	}
	var out []DoctorFinding
	hooks, _ := root["hooks"].(map[string]any)
	entries, _ := hooks["PreToolUse"].([]any)
	if !hookCommandPresent(entries, "meshctl hook pre-tool-use") {
		out = append(out, DoctorFinding{Agent: a.Name, Level: "error",
			Message: "PreToolUse enforcement gate not wired — doctrine is advisory only (a model can write the " +
				"Claude Code memory store or hand-write intake). Run `meshctl agent onboard " + a.Name + "`"})
	}
	out = append(out, staleMatcherFindings(a, entries)...)
	if v := WiringVersion(a.Dir()); v < MeshWiringVersion {
		out = append(out, DoctorFinding{Agent: a.Name, Level: "warn",
			Message: fmt.Sprintf("mesh wiring stale (v%d < v%d) — run `meshctl agent onboard %s` to pick up gate/policy changes",
				v, MeshWiringVersion, a.Name)})
	}
	out = append(out, claudeAccessFindings(a)...)
	return out
}

// staleMatcherFindings flags a PreToolUse matcher carrying the bare `mcp__`
// alternative. Claude Code full-matches the matcher against the tool name, so
// that form never matches an MCP tool and the gate silently never sees an MCP
// call — the defect the v5 wiring fixes (`mcp__.*`). An error, not a warning:
// every MCP write is unexamined while it stands. The mesh's own entry is fixed
// by re-onboard; a hand-added entry is named so a human can fix it.
func staleMatcherFindings(a *Agent, entries []any) []DoctorFinding {
	var out []DoctorFinding
	for _, e := range entries {
		em, ok := e.(map[string]any)
		if !ok {
			continue
		}
		m, _ := em["matcher"].(string)
		if !HasBareMCPMatcher(m) {
			continue
		}
		fix := "run `meshctl agent onboard " + a.Name + "`"
		if !hookCommandPresent([]any{em}, "meshctl hook pre-tool-use") {
			fix = "change it to `mcp__.*` by hand (not a mesh-managed entry)"
		}
		out = append(out, DoctorFinding{Agent: a.Name, Level: "error",
			Message: "PreToolUse matcher `" + m + "` uses the bare `mcp__` alternative, which Claude Code (full regex match on " +
				"the tool name) never matches against an MCP tool — the gate has not been seeing MCP calls; " + fix})
	}
	return out
}

// peerWiringFindings verifies the in-session peer definitions (consult and
// -work) match the roster. A stale set means `msg ask --in-session` refuses
// (missing peer) or delegates to an outdated contract; a missing pool-root
// grant means the peer cannot read its own KB without a prompt, and a missing
// workdir grant means delegated work cannot write the peer's repo.
func peerWiringFindings(a *Agent) []DoctorFinding {
	return append(peerPlanFindings(a), claudeAccessFindings(a)...)
}

// peerPlanFindings flags in-session peer definitions that no longer match the
// roster. Checked once per workspace, whichever harnesses it is wired for.
func peerPlanFindings(a *Agent) []DoctorFinding {
	if plan := PlanPeerAgents(filepath.Dir(a.Dir()), a.Dir()); !plan.Empty() {
		n := len(plan.Write) + len(plan.Update) + len(plan.Remove)
		return []DoctorFinding{{Agent: a.Name, Level: "warn",
			Message: fmt.Sprintf("in-session peer subagents out of date (%d to write/refresh/remove) — run `meshctl pool upgrade`", n)}}
	}
	return nil
}

// claudeAccessFindings checks the Claude Code session's directory grants:
// the pool root and the peers' workdirs in .claude/settings.local.json.
func claudeAccessFindings(a *Agent) []DoctorFinding {
	poolRoot := filepath.Dir(a.Dir())
	var out []DoctorFinding
	if IsPool(poolRoot) && !PoolAccessWired(poolRoot, a.Dir()) {
		out = append(out, DoctorFinding{Agent: a.Name, Level: "warn",
			Message: "pool root not in .claude/settings.local.json additionalDirectories — in-session peers cannot read their own KB without prompts; run `meshctl agent onboard " + a.Name + "`"})
	}
	if IsPool(poolRoot) {
		if miss := MissingAdditionalDirs(a.Dir(), PeerWorkdirs(poolRoot, a.Dir())...); len(miss) > 0 {
			out = append(out, DoctorFinding{Agent: a.Name, Level: "warn",
				Message: "peer workdirs not in .claude/settings.local.json additionalDirectories (" + strings.Join(miss, ", ") +
					") — delegated work (`ask --in-session --work`) will prompt or fail there; run `meshctl agent onboard " + a.Name + "`"})
		}
	}
	return out
}

// cognitionTriggerFindings verifies that something will actually cause
// distillation to run. An agent keeping a knowledge/ tree with no trigger
// accumulates nothing, and looks exactly like a model that won't cooperate.
func cognitionTriggerFindings(a *Agent) []DoctorFinding {
	var out []DoctorFinding

	auto := harnessAutoDistills(a)

	// Harnesses that spawn a background run need their CLI present; without it
	// SpawnDistill fails the PATH lookup and returns silently.
	if argv := HarnessFor(a).DistillCmd("", ""); len(argv) > 0 && !ToolOnPath(argv[0]) {
		out = append(out, DoctorFinding{Agent: a.Name, Level: "warn",
			Message: "harness=" + a.HarnessName() + " distils by running `" + argv[0] +
				"`, which is not on $PATH — session-end distillation will no-op silently"})
		auto = false
	}

	// No background primitive leaves the boundary nudge as the only trigger;
	// it is on for every agent unless $AGENT_MESH_DISTILL_NUDGE_AGENTS narrows it.
	if !auto && !distillNudgeEnabled(a.Name) {
		out = append(out, DoctorFinding{Agent: a.Name, Level: "warn",
			Message: "distillation has no trigger: this harness has no background primitive and " +
				distillNudgeAgentsEnv + " excludes this agent — the KB fills only if the model volunteers"})
	}
	// The nudge tells the model to spawn the `distiller` subagent; on a
	// harness that distils in-session that is a definition file meshctl
	// scaffolds. Without it the nudge asks for something that does not exist.
	// Checked for every wired harness: a session may run under any of them.
	if distillNudgeEnabled(a.Name) {
		for _, id := range doctorHarnessIDs(a) {
			rel := harnessDoctorChecks[id].distillerBinding
			if rel == "" {
				continue
			}
			if h := HarnessByName(id); !h.Caps().InSessionDistill || len(h.DistillCmd("", "")) > 0 {
				continue
			}
			if !fileExists(filepath.Join(a.Dir(), filepath.FromSlash(rel))) {
				out = append(out, DoctorFinding{Agent: a.Name, Level: "warn",
					Message: "distillation nudge is on but " + rel + " is missing — " +
						"run `meshctl agent onboard " + a.Name + "` to scaffold the distiller subagent"})
			}
		}
	}
	return out
}

// sessionSignalFindings checks that session records will contain something to
// mine. CaptureSession has exactly two sources — the harness transcript and the
// git spine. A bridge that sends no transcript path (opencode's plugin) leaves
// a non-git workspace's records empty, so distillation can only ever report
// "nothing to distil", however capable the model is. Checked for every wired
// harness: a session may run under any of them.
func sessionSignalFindings(a *Agent) []DoctorFinding {
	var without []string
	for _, id := range doctorHarnessIDs(a) {
		if !harnessDoctorChecks[id].transcript {
			without = append(without, harnessIDLabel(id))
		}
	}
	if len(without) == 0 || AgentRepoHygiene(a.Dir()).IsRepo {
		return nil
	}
	return []DoctorFinding{{Agent: a.Name, Level: "warn",
		Message: "session records will be empty under " + strings.Join(without, ", ") + ": its bridge supplies no transcript path and this " +
			"workspace is not a git repo, leaving distillation nothing to mine"}}
}

// opencodeInstructionsFindings verifies the agent's role file is actually
// loaded. opencode discovers AGENTS.md; a mesh agent's doctrine lives in
// CLAUDE.md, which is only read when opencode.json lists it under
// `instructions`. Without that the agent runs on global config alone and
// behaves as though it has no role and no peers — because it hasn't been told
// it has either.
//
// V2 accepts `instructions` but does not load it; there the mesh plugin injects
// CLAUDE.md, and its presence is checked by opencodeGateFindings. Only the JSON
// validity check applies.
func opencodeInstructionsFindings(a *Agent) []DoctorFinding {
	v2 := opencodeExpectedMajor(a.Dir()) >= 2
	path := filepath.Join(a.Dir(), "opencode.json")
	b, err := os.ReadFile(path)
	if err != nil {
		return nil // absence of opencode.json is reported by opencodeWiringFindings
	}
	var cfg struct {
		Instructions []string `json:"instructions"`
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		return []DoctorFinding{{Agent: a.Name, Level: "error",
			Message: "opencode.json is not valid JSON: " + err.Error()}}
	}
	if v2 {
		return nil
	}
	var out []DoctorFinding
	for _, want := range []string{"CLAUDE.md", ClaudeLocalFile} {
		listed := false
		for _, i := range cfg.Instructions {
			if filepath.Base(i) == want {
				listed = true
			}
		}
		if !listed {
			out = append(out, DoctorFinding{Agent: a.Name, Level: "warn",
				Message: "opencode.json does not list " + want + " under `instructions` — opencode discovers AGENTS.md " +
					"only, so it never loads; run `meshctl agent onboard " + a.Name + "`"})
		}
	}
	return out
}

// pluginState classifies the meshctl plugin file at one path.
type pluginState int

const (
	pluginAbsent  pluginState = iota
	pluginForeign             // a file meshctl did not write
	pluginStale               // meshctl's, but not the current body
	pluginCurrent
)

func opencodePluginState(dir, rel, want string) pluginState {
	b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
	switch {
	case err != nil:
		return pluginAbsent
	case !strings.Contains(string(b), opencodePluginMarker):
		return pluginForeign
	case string(b) != want:
		return pluginStale
	}
	return pluginCurrent
}

func managed(s pluginState) bool { return s == pluginStale || s == pluginCurrent }

// opencodeExpectedMajor is the opencode major an agent's wiring must match: the
// installed binary's, else (opencode not on this machine) whichever variant the
// workspace is wired for, defaulting to the current line.
func opencodeExpectedMajor(dir string) int {
	if m := InstalledOpencodeMajor(); m > 0 {
		return m
	}
	if managed(opencodePluginState(dir, opencodePluginV1Rel, opencodePluginJS)) &&
		!managed(opencodePluginState(dir, opencodePluginV2Rel, opencodePluginV2JS)) {
		return 1
	}
	return 2
}

// opencodeWiringFindings is doctor's opencode check: opencode.json present
// and loaded (opencodeInstructionsFindings), and the plugin matching the
// installed major (opencodeGateFindings).
func opencodeWiringFindings(a *Agent) []DoctorFinding {
	var out []DoctorFinding
	if !fileExists(filepath.Join(a.Dir(), "opencode.json")) {
		out = append(out, DoctorFinding{Agent: a.Name, Level: "warn",
			Message: "opencode wiring incomplete: no opencode.json — run `meshctl agent onboard " + a.Name + "`"})
	}
	out = append(out, opencodeInstructionsFindings(a)...)
	return append(out, opencodeGateFindings(a)...)
}

// opencodeGateFindings verifies an opencode agent's mesh plugin matches the
// installed opencode major. A mismatch is silent at runtime — V2 skips a V1
// plugin with a log warning, so doctrine, context and the gate all just stop —
// which is why it is an error here. On V2 the plugin is also the enforcement
// gate (tool.execute.before) and the only thing that loads CLAUDE.md. V1 has no
// pre-tool hook, so a V1 agent is advisory-only; say so rather than imply it is
// enforced.
func opencodeGateFindings(a *Agent) []DoctorFinding {
	v1 := opencodePluginState(a.Dir(), opencodePluginV1Rel, opencodePluginJS)
	v2 := opencodePluginState(a.Dir(), opencodePluginV2Rel, opencodePluginV2JS)
	onboard := "run `meshctl agent onboard " + a.Name + "`"
	f := func(level, msg string) DoctorFinding { return DoctorFinding{Agent: a.Name, Level: level, Message: msg} }
	var out []DoctorFinding

	if opencodeExpectedMajor(a.Dir()) >= 2 {
		switch v2 {
		case pluginAbsent:
			if managed(v1) {
				return []DoctorFinding{f("error", "wired for opencode V1 but opencode 2.x is installed — V2 ignores V1 plugins, "+
					"so CLAUDE.md doctrine, mesh context and the enforcement gate are all off; "+onboard)}
			}
			return []DoctorFinding{f("error", "mesh plugin not installed ("+opencodePluginV2Rel+") — on opencode V2 it loads "+
				"CLAUDE.md and is the enforcement gate; "+onboard)}
		case pluginForeign:
			out = append(out, f("warn", opencodePluginV2Rel+" is not meshctl's plugin — mesh gate and doctrine loading cannot be verified"))
		case pluginStale:
			out = append(out, f("warn", "mesh plugin stale ("+opencodePluginV2Rel+") — "+onboard+" to pick up gate/context changes"))
		}
		if managed(v1) {
			out = append(out, f("warn", "leftover opencode V1 plugin ("+opencodePluginV1Rel+") — V2 warns on it every start; "+onboard))
		}
		switch opencodePluginState(a.Dir(), opencodeTUIRel, opencodeTUIPlugin) {
		case pluginAbsent:
			out = append(out, f("warn", "no mesh status panel ("+opencodeTUIRel+") — the opencode TUI shows no pending work; "+onboard))
		case pluginStale:
			out = append(out, f("warn", "mesh status panel stale ("+opencodeTUIRel+") — "+onboard))
		}
		if over := opencodeV1Overrides(a.Dir()); len(over) > 0 {
			out = append(out, f("error", opencodeV1OverrideNote(over)))
		}
		if opencodeAskFixable(a.Dir()) {
			out = append(out, f("error", "opencode.json lacks the ask rules for promotions, so `kb finish`, `kb confirm` "+
				"and `state set` are refused; "+onboard))
		}
		if opencodeGateAskFixable(a.Dir()) {
			out = append(out, f("error", "opencode.json lacks the ask rules for pool edits or outbound surfaces, so those calls are refused; "+onboard))
		}
		if _, undeclared := opencodeGateAskRules(a.Dir()); len(undeclared) > 0 {
			out = append(out, f("warn", "opencode cannot ask on "+strings.Join(undeclared, "; ")+
				" — declare the surface's `ask.opencode` patterns in the pool config, or those calls are refused under opencode"))
		}
		if miss := fixableSubagentAsk(a.Dir()); len(miss) > 0 {
			out = append(out, f("warn", "opencode.json lacks the subagent ask rules for state-mutating peers ("+strings.Join(miss, ", ")+
				"), so delegating work to them is refused; "+onboard))
		}
		return out
	}

	if managed(v2) {
		return []DoctorFinding{f("error", "wired for opencode V2 but opencode 1.x is installed — V1 cannot run the V2 plugin; "+
			onboard+" (or upgrade opencode)")}
	}
	switch v1 {
	case pluginAbsent:
		out = append(out, f("warn", "mesh plugin not installed ("+opencodePluginV1Rel+") — no handoff/intuition/session capture; "+onboard))
	case pluginStale:
		out = append(out, f("warn", "mesh plugin stale ("+opencodePluginV1Rel+") — "+onboard))
	}
	return append(out, f("warn", "opencode V1 has no pre-tool hook — the mesh enforcement gate is unavailable and doctrine "+
		"is advisory only; upgrade to opencode V2 and "+onboard))
}

// doctrineFlagFindings catches doctrine instructing agents to pass flags that
// do not exist. Doctrine is executed by models verbatim, so a wrong flag is not
// a typo — it is an instruction that fails every time it is followed, and the
// model reports the capability as unavailable rather than the flag as wrong.
func doctrineFlagFindings(poolRoot string) []DoctorFinding {
	dir := DoctrinePath(poolRoot)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []DoctorFinding
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		if m := reBadDoctrineFlag.FindString(string(b)); m != "" {
			out = append(out, DoctorFinding{Agent: "pool", Level: "warn",
				Message: "doctrine/" + e.Name() + " tells agents to pass `--project`, which no meshctl " +
					"command accepts; calls following it fail with \"unknown flag\""})
		}
	}
	return out
}

// reBadDoctrineFlag matches --project only where it is being *applied* to a
// value (`--project <agent>`, `--project $NAME`, `--project foo`). Doctrine
// that names the flag in order to warn against it -- "there is no `--project`
// flag" -- must not trip the check, or fixing the doctrine leaves the warning
// in place forever and the check trains you to ignore it.
var reBadDoctrineFlag = regexp.MustCompile(`--project\s+[<$"'\w]`)
