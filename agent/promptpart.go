package agent

import "fmt"

// Lifecycle declares how often a PromptPart's rendered text changes, independent
// of where the assembler places the cache breakpoint. It is a *content
// stability* declaration: it describes the data a block depends on, not the
// cache result. Cache eligibility is derived from it by the assembler, never
// stored on the part.
type Lifecycle int

const (
	// SessionStable: unchanged within a server session (role instructions,
	// config constants, deferred guidance, code-owned tails).
	SessionStable Lifecycle = iota
	// TaskStable: unchanged within one task (goal, constraints, tool set,
	// noise profile).
	TaskStable
	// PerRun: may change each run/round (intent, situational data, RSI lessons
	// carrying a per-run nonce, chat's {{.Now}} body).
	PerRun
)

// Placement is where a PromptPart is assembled into the request.
type Placement int

const (
	PlacementSystem Placement = iota
	PlacementUser
	// PlacementTool is deliberately absent: tool schemas are produced by
	// AugmentTools, not as PromptParts (out of assembly scope).
)

// PromptSource records where a part's rendered text came from. Source does not
// carry any security trust: a SourceDB body is not trusted merely because it was
// stored; safety constraints stay in the code layer.
type PromptSource int

const (
	SourceCode     PromptSource = iota // built-in code block (or fallback default)
	SourceDB                           // renderSystem hit a DB override body
	SourceOperator                     // operator-authored (Phase 3 telemetry; Phase 2 carries the field only)
)

// PromptPart is one logical, already-rendered prompt block. Text carries its own
// leading "\n\n" separator exactly as the legacy concatenation did: the
// assembler only joins parts in order and groups them into segments per
// SegmentStart; it never rewrites a part's text.
type PromptPart struct {
	Name      string
	Text      string
	Lifecycle Lifecycle
	Placement Placement
	Source    PromptSource

	// SegmentStart marks that this part begins a NEW System segment. Parts that
	// do not set it are concatenated (in order) into the current segment. This is
	// the "part → segment" grouping: segmentation is an assembly concern (the
	// lane's legacy split points, e.g. the deferred-tools block or the worker's
	// static/dynamic boundary), not a content-lifecycle concern, so it lives here
	// rather than in Lifecycle.
	SegmentStart bool
}

// ValidatePart rejects malformed parts instead of silently degrading them. The
// name must be non-empty and every enum must be in range (including negatives).
func ValidatePart(p PromptPart) error {
	if p.Name == "" {
		return fmt.Errorf("prompt part name is empty")
	}
	if p.Lifecycle < SessionStable || p.Lifecycle > PerRun {
		return fmt.Errorf("prompt part %q: invalid lifecycle %d", p.Name, p.Lifecycle)
	}
	if p.Placement != PlacementSystem && p.Placement != PlacementUser {
		return fmt.Errorf("prompt part %q: invalid placement %d", p.Name, p.Placement)
	}
	if p.Source < SourceCode || p.Source > SourceOperator {
		return fmt.Errorf("prompt part %q: invalid source %d", p.Name, p.Source)
	}
	return nil
}

// AssembledPart is a PromptPart annotated with its *effective* cache
// eligibility. Cacheable is derived by the assembler (monotonic prefix), never
// stored on the part, so the declared Lifecycle and the effective cache status
// stay separate. DegradedReason records why a stable part landed after the first
// PerRun part (dropped from the cacheable prefix); empty when not degraded.
type AssembledPart struct {
	PromptPart
	Cacheable      bool
	DegradedReason string
}
