package agent

import (
	"bytes"
	"sync"
	"text/template"
	"time"
)

// PromptOverride, if set, returns the stored system-prompt template for an agent
// key and whether one exists. The server wires it to the PG agent_prompts table.
// When nil or no override exists, agents use their built-in default prompt — so
// behavior is identical until a user edits a prompt in the UI.
// Guarded by a lock: server wiring can run while agents render prompts.
var (
	promptOverrideMu sync.RWMutex
	promptOverride   func(agentKey string) (string, bool)
)

// SetPromptOverride installs (or, with nil, removes) the PromptOverride hook.
func SetPromptOverride(f func(agentKey string) (string, bool)) {
	promptOverrideMu.Lock()
	promptOverride = f
	promptOverrideMu.Unlock()
}

// PromptOverride returns the current hook, or nil when none is set.
func PromptOverride() func(agentKey string) (string, bool) {
	promptOverrideMu.RLock()
	defer promptOverrideMu.RUnlock()
	return promptOverride
}

// Prompt-variable structs — fields mirror each agent's catalog (docs §5a) so a
// user template referencing a catalog variable renders; referencing anything else
// fails template execution and falls back to the built-in default.
type PlannerVars struct{ Goal, Scope, AssetSummary, DataDir string }
type WorkerVars struct{ ProxyAddr, WorkerName, DataDir string }
type MainVars struct{ Goal, AssetSummary, FindingsSummary, DataDir string }
type GoalsVars struct{ EngagementDescription, DataDir string }

// nowStr is the server-local wall-clock string exposed as the {{.Now}} prompt
// variable for the chat role only (chatVars). The four agent system roles
// (planner/worker/mainagent/goals) no longer provide {{.Now}}: referencing it in
// one of their custom prompts fails template execution and falls back to the
// built-in default.
func nowStr() string { return time.Now().Format("2006-01-02 15:04:05 MST") }

// RenderedPrompt pairs a rendered system-prompt BODY with the source that
// produced it. Source is decided by the renderer alone: a DB override that
// renders successfully is SourceDB; a render failure that falls back to the
// built-in default is SourceCode (the default is what actually ran).
type RenderedPrompt struct {
	Text   string
	Source PromptSource
}

// renderSystem returns the rendered system-prompt BODY (section [A]) for agentKey,
// discarding the source. See renderSystemSource for the source-aware variant.
func renderSystem(agentKey, def string, vars any) string {
	return renderSystemSource(agentKey, def, vars).Text
}

// renderSystemSource returns the rendered system-prompt BODY (section [A]) for
// agentKey together with its source. Precedence: the DB-stored template (if any)
// over the built-in default template (def). BOTH are Go templates now — the
// built-in default is seeded into the DB verbatim, so the two paths render
// identically until a user edits the prompt. Rendering always runs (def used to
// be pre-substituted plain text; it is now a {{.Var}} template like the DB one).
// On any render error we fall back to the default template, then to the raw
// default string — an agent never starts with a half-rendered prompt. Callers
// append the code-owned tail (trafficTool / intermediate artifact output rules)
// AFTER this, so those can't be edited away via the DB body.
//
// Source rule: a DB override that renders successfully → SourceDB; a DB override
// that fails to render (or is absent) and falls back to the built-in default →
// SourceCode, because the default is what actually took effect.
func renderSystemSource(agentKey, def string, vars any) RenderedPrompt {
	tmpl := def
	source := SourceCode
	if override := PromptOverride(); override != nil {
		if t, ok := override(agentKey); ok && t != "" {
			tmpl = t
			source = SourceDB
		}
	}
	if out, err := renderTmpl(tmpl, vars); err == nil {
		return RenderedPrompt{Text: out, Source: source}
	}
	// DB template broke (e.g. references an out-of-catalog var) → code default.
	if out, err := renderTmpl(def, vars); err == nil {
		return RenderedPrompt{Text: out, Source: SourceCode}
	}
	return RenderedPrompt{Text: def, Source: SourceCode}
}

func renderTmpl(tmpl string, vars any) (string, error) {
	t, err := template.New("p").Option("missingkey=error").Parse(tmpl)
	if err != nil {
		return "", err
	}
	var b bytes.Buffer
	if err := t.Execute(&b, vars); err != nil {
		return "", err
	}
	return b.String(), nil
}
