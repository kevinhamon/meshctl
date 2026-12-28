package mesh

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Hook subcommands carry the mesh's Claude Code integration inside the binary,
// so the mesh needs no python3, no loose script files, and no machine-absolute
// paths baked into a global settings file. Each reads the Claude Code hook JSON
// payload on stdin and returns the additionalContext string to inject (empty ⇒
// nothing to inject). Every hook is FAIL-OPEN: on any error the caller emits
// nothing and exits 0 — a hook must never break a turn.
//
// These replace the former hooks/{handoff-inject,intuition-inject,distill-nudge}.py.
// The contracts underneath (handoff show, intuition recall, presence) are
// harness-neutral; only this file knows the Claude Code payload/output shape.

// HookPayload is the subset of the Claude Code hook stdin JSON the mesh reads.
type HookPayload struct {
	Cwd            string `json:"cwd"`
	Prompt         string `json:"prompt"`
	SessionID      string `json:"session_id"`
	TranscriptPath string `json:"transcript_path"`
	// SessionStart only: why the session started ("startup", "resume",
	// "clear", "compact"). Empty when the harness does not say (opencode).
	Source string `json:"source"`
	// PreToolUse only: the tool about to run and its raw arguments. ToolInput is
	// kept raw so the gate parses only the keys it needs (file_path), tolerant of
	// per-tool input shapes.
	ToolName  string          `json:"tool_name"`
	ToolInput json.RawMessage `json:"tool_input"`
	// ToolUseID ties a PostToolUse payload to its PreToolUse (Claude Code sets
	// it on both): the outbound ack is recorded only for the call that was asked.
	ToolUseID string `json:"tool_use_id"`
	// PostToolUse only: the tool's raw result, kept raw for the same reason.
	ToolResponse json.RawMessage `json:"tool_response"`
	// Set when the hook fires inside a subagent (Claude Code adds them).
	AgentID   string `json:"agent_id"`
	AgentType string `json:"agent_type"`
	// SessionCrons is the session's scheduled jobs, on Claude Code's Stop
	// payload; nil when the payload has no such field (not "no jobs").
	SessionCrons *[]SessionJob `json:"session_crons"`

	// PeerAgent names the agent this hook acts for when the payload cwd is not
	// its workspace: an in-session peer subagent runs in the CALLER's cwd, so
	// its definition passes `--agent <peer>` and the hook must not resolve the
	// caller. InSession marks that mode (the peer gate applies). Flags, never
	// payload fields.
	PeerAgent string `json:"-"`
	InSession bool   `json:"-"`
	// Work marks a peer doing delegated work: the work gate
	// applies instead of the consult contract.
	Work bool `json:"-"`
	// Harness is the --harness flag the hook ran under ("" ⇒ the agent's):
	// the outbound gate denies where the harness has no ask form.
	Harness string `json:"-"`
}

// payloadAgent resolves the agent a hook acts for: the explicit --agent
// override, else the workspace the payload cwd names. nil if neither resolves.
func payloadAgent(agentsDir string, p HookPayload) *Agent {
	if p.PeerAgent != "" {
		a, err := FindAgent(agentsDir, p.PeerAgent)
		if err != nil {
			return nil
		}
		return a
	}
	return hookAgent(agentsDir, p.Cwd)
}

// ResolvePeerSubagent stamps the in-session peer flags onto a payload from an
// opencode V2 child session. V2 has no per-agent hooks, so the one
// project plugin forwards every tool call with the child's agent id as
// agent_type, the caller's session as session_id and the child's as agent_id
// (the shape Claude Code's subagent hooks have). An agent id with the mesh-
// prefix must resolve to a meshctl-rendered peer definition in the caller,
// whose flags comment names the peer and the mode; anything else is an error,
// so the gate refuses rather than run the peer under the caller's rules.
// Payloads with no mesh- agent, from Claude Code (its peer definitions carry
// the flags themselves) or already flagged pass through unchanged.
func ResolvePeerSubagent(agentsDir string, p HookPayload) (HookPayload, error) {
	if p.Harness != HarnessOpencode || p.PeerAgent != "" || !strings.HasPrefix(p.AgentType, PeerAgentPrefix) {
		return p, nil
	}
	caller := hookAgent(agentsDir, p.Cwd)
	if caller == nil {
		return p, fmt.Errorf("subagent %q runs outside a mesh workspace, so its peer cannot be resolved", p.AgentType)
	}
	def := filepath.Join(peerDefsDirFor(p.Harness, caller.Dir()), p.AgentType+".md")
	b, err := os.ReadFile(def)
	if err != nil || !strings.Contains(string(b), distillerAgentMarker) {
		return p, fmt.Errorf("subagent %q has no meshctl-rendered peer definition in %s — the mesh gate cannot tell which peer it is; run `meshctl pool upgrade`", p.AgentType, caller.Name)
	}
	m := rePeerHookFlags.FindStringSubmatch(string(b))
	if m == nil {
		return p, fmt.Errorf("peer definition %s names no peer — run `meshctl pool upgrade`", def)
	}
	p.PeerAgent, p.InSession, p.Work = m[1], true, m[2] != ""
	return p, nil
}

// ParseHookPayload decodes a hook payload, tolerating an empty/invalid stdin.
// For the advisory hooks only; the gate uses ParseHookPayloadStrict.
func ParseHookPayload(b []byte) HookPayload {
	var p HookPayload
	_ = json.Unmarshal(b, &p) // fail-open: zero value on any error
	return p
}

// ParseHookPayloadStrict decodes a hook payload and reports a malformed one,
// so the gate can refuse instead of evaluating an empty call as "allow".
func ParseHookPayloadStrict(b []byte) (HookPayload, error) {
	var p HookPayload
	if len(strings.TrimSpace(string(b))) == 0 {
		return p, fmt.Errorf("empty payload")
	}
	if err := json.Unmarshal(b, &p); err != nil {
		return p, fmt.Errorf("payload is not JSON: %w", err)
	}
	if p.ToolName == "" {
		return p, fmt.Errorf("payload has no tool_name")
	}
	return p, nil
}

// HookPreToolUse is the gate entry point for a tool call. Besides deciding, it
// refreshes the session heartbeat: a long autonomous turn makes no prompts, so
// without this its presence would look dead and its claims reclaimable.
func HookPreToolUse(agentsDir string, p HookPayload, now time.Time) GateDecision {
	if agentsDir != "" && p.SessionID != "" && !p.InSession {
		if a := hookAgent(agentsDir, p.Cwd); a != nil {
			_ = TouchSession(a, p.SessionID, os.Getppid(), now)
		}
	}
	return GatePreToolUse(agentsDir, p)
}

// HookPostToolUse is the after-the-fact companion of the gate, wired on the
// same matcher (GateHookMatcher) since wiring v5. It commits a successful
// write under pool/ to the pool repo (pool_commit.go). The per-batch
// outbound ack records through RecordSessionAck here too. It never
// emits output and never fails a turn.
func HookPostToolUse(agentsDir string, p HookPayload, now time.Time) {
	hookPoolCommit(agentsDir, p, now)
	hookOutboundAck(agentsDir, p, now)
}

// hookAgent resolves the agent whose workspace the hook fired in, from the
// payload cwd (its basename is the agent name). Returns nil if none matches.
func hookAgent(agentsDir, cwd string) *Agent {
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	name := filepath.Base(strings.TrimRight(cwd, string(os.PathSeparator)))
	if name == "" || name == "." || name == string(os.PathSeparator) {
		return nil
	}
	a, err := FindAgent(agentsDir, name)
	if err != nil {
		return nil
	}
	return a
}

// HookSessionStart registers session presence (side effect) and returns the
// handoff block to inject, prefixed with any live-session overlap warning.
// Empty return ⇒ nothing to inject. Fail-open throughout.
//
// A resumed session (source "resume") already carries the identity, peer
// line, tool reference, state digest and handoff in its transcript, so they
// are not injected again: every resume would otherwise add them once more.
// What can have changed since (overlap warning, repo nags, pending work) is
// still injected, plus the new confirmation summary path. A compacted session gets everything: compaction drops it.
// Grants are injected on every start: a paused notice, and in an interactive
// session the actions grants let through since the peer's last one.
func HookSessionStart(agentsDir string, p HookPayload, pid int, now time.Time) string {
	a := hookAgent(agentsDir, p.Cwd)
	// A headless distill run (SpawnPeerDistill) fires the same hooks; it must
	// not register as a live session of the agent it distils.
	if a == nil || DistillingNow() {
		return ""
	}
	id := p.SessionID
	if id == "" {
		id = ResolveSessionID(pid, now)
	}
	warn, _ := SessionStart(a, id, pid, now) // presence registration; ignore errors

	ctx, _ := sessionStartContext(agentsDir, a, p, id, warn, now)
	return ctx
}

// SessionStartBudget is the most session-start text meshctl injects. Claude
// Code caps a hook's additionalContext at 10,000 characters and, over it,
// shows the agent only a 2,000-char preview; the margin covers counting bytes
// and the harness's own framing.
const SessionStartBudget = 9500

// sessionStartContext renders the session-start block without side effects
// (doctor measures it too). Over SessionStartBudget, the state digest is
// trimmed first, then the handoff, each ending on a pointer to its full file;
// trimmed reports that it happened.
func sessionStartContext(agentsDir string, a *Agent, p HookPayload, id, warn string, now time.Time) (ctx string, trimmed bool) {
	handoff, _ := HandoffShow(a)
	handoff = strings.TrimSpace(handoff)

	resumed := p.Source == "resume"

	var b strings.Builder
	if !resumed {
		b.WriteString(IdentityLine(agentsDir, a))
		b.WriteString("\n\n")
	} else {
		// A resume gets a new session id, so the confirmation summary path the
		// transcript knows is stale (issue #18).
		b.WriteString(ResumeSummaryLine(a, id))
		b.WriteString("\n\n")
	}
	if line := PeerLineFor(a, RuntimeHarness(a, p.Harness)); line != "" && !resumed {
		b.WriteString(line)
		b.WriteString("\n\n")
	}
	if warn != "" {
		b.WriteString(warn)
		b.WriteString("\n\n")
	}
	// Repo-hygiene nag: persistent until a remote exists.
	if nag := RepoNag(a.Dir()); nag != "" {
		b.WriteString(nag)
		b.WriteString("\n\n")
	}
	// Pool repo nag: the same reminder for pool/, on every peer,
	// until the human pushes. Stays with the repo warnings, above any
	// pending-work block.
	if nag := PoolRepoNag(agentsDir); nag != "" {
		b.WriteString("⚠ " + nag)
		b.WriteString("\n\n")
	}
	// Grants: the paused notice, and, in the peer's own
	// interactive session only, what grants let through since its last one.
	// Can change between resumes, so it is not a transcript block.
	if md := sessionStartGrants(agentsDir, LoadPoolConfig(agentsDir), a, noHumanCause(p) == "", now); md != "" {
		b.WriteString(md)
		b.WriteString("\n\n")
	}
	// Pending work: what waits on the human — parked KB branches,
	// open conflicts, own pending intake, read-back, delegated work, KB health.
	// Only in the peer's own interactive session: omitted under dispatch
	// depth (distil runs returned above).
	if !PendingBlockOmitted() {
		if md := PendingMarkdown(agentsDir, a, now); md != "" {
			b.WriteString(md)
			b.WriteString("\n\n")
		}
	}
	// Tool reference: mesh-wide + agent tools, self-serve --help.
	if resumed {
		return strings.TrimSpace(b.String()), false
	}
	if md := ToolsMarkdown(EffectiveTools(LoadPoolConfig(agentsDir), a)); md != "" {
		b.WriteString(md)
		b.WriteString("\n\n")
	}
	// Current-state digest (S1): what the world looks like, before where the
	// last session stopped.
	head := b.String()
	st := StateBlock(a)
	ho := ""
	if handoff != "" {
		ho = "# Session handoff — resume point (authoritative; rewrite it before you leave)\n\n" + handoff
	}
	join := func() string { return strings.TrimSpace(head + st + "\n\n" + ho) }
	if len(join()) <= SessionStartBudget {
		return join(), false
	}
	// Digest first: the KB files hold its detail. Then the handoff.
	st = trimToFit(st, SessionStartBudget-len(head)-len(ho)-4, KnowledgeDir+"/"+StateFile)
	if len(join()) > SessionStartBudget {
		ho = trimToFit(ho, SessionStartBudget-len(head)-len(st)-4, KnowledgeDir+"/"+HandoffFile)
	}
	return join(), true
}

// trimToFit cuts block at a line boundary so it fits max bytes including a
// closing pointer to the full file; a block with no room left keeps only the
// pointer.
func trimToFit(block string, max int, file string) string {
	if block == "" {
		return ""
	}
	note := "\n\n… trimmed to fit the session-start limit — read `" + file + "` for the rest."
	room := max - len(note)
	if room <= 0 {
		return strings.TrimSpace(note)
	}
	if len(block) <= room {
		return block
	}
	cut := block[:room]
	if i := strings.LastIndex(cut, "\n"); i > 0 {
		cut = cut[:i]
	}
	return strings.TrimRight(cut, "\n") + note
}

// ResumeSummaryLine names a resumed session's confirmation summary path: the
// session id changed, so a summary written before the resume is not the one the
// gate reads.
func ResumeSummaryLine(a *Agent, session string) string {
	return fmt.Sprintf("Resumed as session `%s`: your confirmation summary path is now `%s` — a summary written before "+
		"this resume is under the old session id and the gate will not read it.", session, SummaryPath(a.Dir(), session))
}

// IdentityLine anchors an agent to its own pool. Several pools can share a
// machine, and an agent left to infer which one it belongs to from paths and
// global config can pick the wrong one; state it once, at session start.
func IdentityLine(poolRoot string, a *Agent) string {
	pool := LoadPoolConfig(poolRoot).Name
	if pool == "" {
		pool = filepath.Base(poolRoot)
	}
	s := fmt.Sprintf("# Mesh identity\nYou are `%s` in mesh pool `%s` (root `%s`; your workspace `%s`). "+
		"Your peers are exactly the agents `meshctl agent list` shows; other pools on this machine are not yours. "+
		"Run meshctl from your workspace — it resolves this pool from there.", a.Name, pool, poolRoot, a.Dir())
	if fileExists(DoctrineLocalPath(poolRoot)) {
		s += fmt.Sprintf(" Pool-local doctrine (house rules, roster) is in `%s` — it takes precedence over the default protocol doc beside it.", DoctrineLocalPath(poolRoot))
	}
	return s
}

// HookSessionEnd captures an extractive session-record then
// deregisters session presence. No output. Fail-open throughout.
func HookSessionEnd(agentsDir string, p HookPayload, pid int, now time.Time) {
	a := payloadAgent(agentsDir, p)
	if a == nil || DistillingNow() {
		return // nothing to record for a distill run itself
	}
	id := p.SessionID
	if id == "" {
		id = ResolveSessionID(pid, now)
	}
	if p.InSession {
		// A peer worked in-session (Stop → SubagentStop): capture the
		// subagent's transcript as the peer's own episodic record, keyed by
		// the subagent so repeated consults in one session do not overwrite
		// each other, then distil that window into the peer's KB — the
		// caller's session end only distils the caller. There is no presence
		// to deregister. Close the audit line `ask --in-session` opened.
		if p.AgentID != "" {
			id = id + "-peer-" + sanitizeID(p.AgentID)
		}
		_, _ = CaptureSession(a, p.TranscriptPath, id, "", now)
		SpawnPeerDistill(agentsDir, a, id)
		caller := "unknown"
		if c := hookAgent(agentsDir, p.Cwd); c != nil {
			caller = c.Name
		}
		dispatchLog(agentsDir, caller, a.Name, 0, now, "DONE mode=in-session agent_id=%s", p.AgentID)
		return
	}
	// Read the session's start time from presence BEFORE deregistering, so the
	// record's git-since window and duration are accurate.
	started := ""
	if s, err := readAgentSession(a.Dir(), id); err == nil && s.Started > 0 {
		started = time.Unix(s.Started, 0).UTC().Format(time.RFC3339)
	}
	_, _ = CaptureSession(a, p.TranscriptPath, id, started, now)
	_ = SessionEnd(a, id)
	// Cognition runs here, not on the model's initiative. No-ops for harnesses
	// whose background primitive is in-session (Claude Code), and for the
	// distillation run itself. See distill.go.
	SpawnDistillUnder(RuntimeHarness(a, p.Harness), agentsDir, a, id)
}

// HookSessionBeat refreshes presence for a session that is still open. The
// opencode plugins call it when a turn finishes: a finished turn is not the
// end of the session, only proof it is alive. No output. Fail-open.
func HookSessionBeat(agentsDir string, p HookPayload, now time.Time) {
	a := hookAgent(agentsDir, p.Cwd)
	if a == nil || p.SessionID == "" {
		return
	}
	// Claude Code's Stop hook (wiring v6) carries the session's scheduled
	// jobs at the end of every turn: record them for the console.
	if p.SessionCrons != nil {
		_ = SetSessionJobs(a, p.SessionID, os.Getppid(), *p.SessionCrons, now)
		return
	}
	_ = TouchSession(a, p.SessionID, os.Getppid(), now)
}

// HookUserPrompt returns the block to inject on a user prompt: compact intuition
// pointers followed by a one-shot distillation boundary nudge
// when a work boundary is detected. Either half may be empty.
func HookUserPrompt(agentsDir string, p HookPayload, now time.Time) string {
	a := hookAgent(agentsDir, p.Cwd)
	project := ""
	if a != nil {
		project = a.Name
		if p.SessionID != "" && !DistillingNow() {
			_ = TouchSession(a, p.SessionID, os.Getppid(), now) // presence heartbeat; fail-open
		}
	} else if p.Cwd != "" {
		project = filepath.Base(strings.TrimRight(p.Cwd, string(os.PathSeparator)))
	}

	var parts []string
	// Owned engine: session records + the git spine.
	if len(strings.TrimSpace(p.Prompt)) >= intuitionMinQuery {
		if md := IntuitionMarkdown(RecallIntuition(a, p.Prompt, 3)); md != "" {
			parts = append(parts, strings.TrimRight(md, "\n"))
		}
	}
	if a != nil && len(strings.TrimSpace(p.Prompt)) >= intuitionMinQuery {
		if hits, err := RecallKnowledge(a, p.Prompt, promptKnowledgeLimit); err == nil {
			if md := PromptKnowledgeMarkdown(hits); md != "" {
				parts = append(parts, md)
			}
		}
	}
	if nudge := distillNudge(p, project, a); nudge != "" {
		parts = append(parts, nudge)
	}
	return strings.Join(parts, "\n\n")
}

// --- distillation boundary nudge ---

const (
	distillThreshold  = 8 // prompts into a session before a staleness nudge
	distillMinPrompts = 2 // never nudge on the very first exchange
)

var reWindDown = regexp.MustCompile(`(?i)\b(that'?s all|that will be all|we'?re done|done for now|all done|wrap(?:ping)? up|call it (?:a day|here)|nothing else|good ?night|see you|talk later|bye|thanks[,!. ]*that'?s it)\b`)

// distillNudgeAgents is $AGENT_MESH_DISTILL_NUDGE_AGENTS: a comma-separated
// allowlist of agents that get the boundary nudge. Unset or "*" ⇒ every agent
// (the default — a nudge nobody gets is a cognition loop that never runs);
// "none" ⇒ no agent.
const distillNudgeAgentsEnv = "AGENT_MESH_DISTILL_NUDGE_AGENTS"

// distillNudgeEnabled reports whether the boundary nudge fires for an agent.
func distillNudgeEnabled(agent string) bool {
	raw := strings.TrimSpace(os.Getenv(distillNudgeAgentsEnv))
	switch raw {
	case "", "*":
		return agent != ""
	case "none", "off", "0":
		return false
	}
	for _, a := range strings.Split(raw, ",") {
		if strings.TrimSpace(a) == agent {
			return true
		}
	}
	return false
}

type distillState struct {
	Count  int  `json:"count"`
	Nudged bool `json:"nudged"`
}

var reSessionSanitize = regexp.MustCompile(`[^A-Za-z0-9_-]`)

func distillStatePath(cwd, sessionID string) string {
	sid := reSessionSanitize.ReplaceAllString(sessionID, "_")
	if sid == "" {
		sid = "nosession"
	}
	return filepath.Join(cwd, ".memory", ".distill-nudge-"+sid+".json")
}

// distillNudge detects a work boundary deterministically and, at most once per
// session, returns a nudge telling the model to run background distillation.
// Boundary = an explicit wind-down phrase OR a staleness threshold of prompts.
// Allowlist-gated. Fail-open: any error ⇒ "".
func distillNudge(p HookPayload, agent string, a *Agent) string {
	if !distillNudgeEnabled(agent) {
		return ""
	}
	// The nudge asks for an in-session distiller: only a harness with one is
	// nudged. The others distil at session end (SpawnDistillUnder); asking
	// the model as well would just run the same window twice.
	if !RuntimeHarness(a, p.Harness).Caps().InSessionDistill {
		return ""
	}
	cwd := p.Cwd
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	if err := os.MkdirAll(filepath.Join(cwd, ".memory"), 0o755); err != nil {
		return ""
	}
	sp := distillStatePath(cwd, p.SessionID)

	var st distillState
	if b, err := os.ReadFile(sp); err == nil {
		_ = json.Unmarshal(b, &st)
	}
	st.Count++

	winddown := reWindDown.MatchString(p.Prompt)
	stale := st.Count >= distillThreshold
	fire := !st.Nudged && st.Count >= distillMinPrompts && (winddown || stale)
	if fire {
		st.Nudged = true
	}
	if b, err := json.Marshal(st); err == nil {
		_ = os.WriteFile(sp, b, 0o644)
	}

	if !fire {
		return ""
	}
	why := fmt.Sprintf("%d exchanges into this session", st.Count)
	if winddown {
		why = "you signalled a wind-down"
	}
	return fmt.Sprintf("[work-boundary detected — %s] If this session produced something worth keeping (a recurring pattern, a "+
		"reusable procedure, a failure mode or a consequential decision), run background "+
		"distillation per your mesh-cognition skill: spawn the `distiller` subagent with "+
		"run_in_background:true so it mines this session off the main thread, then surface "+
		"only the decisions it returns. If nothing durable came up, skip it. This is the "+
		"only reminder this session.", why)
}

// EmitHookContext writes the injected context in DefaultHarness's envelope.
// Harness-aware callers use HarnessForPayload().
func EmitHookContext(w io.Writer, event, ctx string) error {
	return HarnessByName(DefaultHarness).EmitContext(w, event, ctx)
}

// HarnessForPayload resolves the harness a hook should emit for: the harness
// running the call (RuntimeHarness: the flag, else the running-harness env
// marker, else the preference of the agent the payload cwd names, else
// DefaultHarness).
func HarnessForPayload(agentsDir string, p HookPayload, flagHarness string) Harness {
	var a *Agent
	if flagHarness == "" && RunningHarness() == "" {
		a = hookAgent(agentsDir, p.Cwd) // only the last resort needs the agent
	}
	return RuntimeHarness(a, flagHarness)
}
