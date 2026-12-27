package agent

import (
	"fmt"
	"strings"
)

// BoundaryMode selects how the assembler derives the cache breakpoint from the
// merged segments. Both modes keep the visible prompt byte-identical; they only
// differ in where the cache breakpoint lands, reproducing the legacy lane
// semantics.
type BoundaryMode int

const (
	// BoundaryStaticPrefix sets the boundary to the segment index of the first
	// PerRun part — the continuous cacheable static prefix. This is the
	// lifecycle-driven default: worker ARTEX_CACHE_PREFIX=1, the planner's
	// lessons tail, mainagent and goals (whose prompts have no PerRun content and
	// so cache in full via the "boundary = len(System)" fallback).
	BoundaryStaticPrefix BoundaryMode = iota
	// BoundaryWholePrompt sets boundary = len(System): the entire prompt is one
	// cacheable unit even when it embeds per-run text (worker ARTEX_CACHE_PREFIX
	// off, chat's {{.Now}} body). This reproduces the legacy deferredSystem
	// "cache the whole prompt" behavior.
	BoundaryWholePrompt
)

// AssemblyResult is the assembler's output. Parts carries each part's effective
// Cacheable and DegradedReason; System/Boundary are what the lane hands to norma.
type AssemblyResult struct {
	Parts        []AssembledPart
	PartSegments []int
	System       []string
	Boundary     int
}

// AssembleSystem validates System-placement parts, derives each part's effective
// cache eligibility monotonically, groups them into System segments, and computes
// the cache boundary.
//
// Effective cache eligibility is a monotonic prefix, not a per-part override:
// a part is eligible when Lifecycle != PerRun, but it is *effectively* cacheable
// only while every preceding part is also eligible. Stable content that appears
// after the first PerRun part is automatically degraded to non-cacheable (with a
// DegradedReason) instead of raising an error — that layout is the norm (the
// worker's TaskStable constraintBlock and SessionStable deferred guidance both
// trail the PerRun intent). "Interleaving" is legal and never errors.
//
// PlacementUser parts are not part of the System assembly: they carry no cache
// status and are consumed by each lane's message assembler. They are validated
// here when present but excluded from Parts/System/boundary.
func AssembleSystem(parts []PromptPart, mode BoundaryMode) (AssemblyResult, error) {
	// 1. Validate every part up front; keep only System parts for assembly.
	sys := make([]PromptPart, 0, len(parts))
	for _, p := range parts {
		if err := ValidatePart(p); err != nil {
			return AssemblyResult{}, err
		}
		if p.Placement == PlacementSystem {
			sys = append(sys, p)
		}
	}
	if len(sys) == 0 {
		return AssemblyResult{}, nil
	}

	// 2. Compute the first ineligible (PerRun) part index and each part's
	//    effective cacheability as a monotonic prefix.
	firstPerRun := -1
	for i, p := range sys {
		if p.Lifecycle == PerRun {
			firstPerRun = i
			break
		}
	}
	assembled := make([]AssembledPart, len(sys))
	for i, p := range sys {
		ap := AssembledPart{PromptPart: p}
		if firstPerRun >= 0 && i >= firstPerRun {
			ap.Cacheable = false
			if p.Lifecycle != PerRun {
				ap.DegradedReason = fmt.Sprintf("stable part follows the first per-run part (index %d)", firstPerRun)
			}
		} else {
			ap.Cacheable = true
		}
		assembled[i] = ap
	}

	// 3. Group parts into System segments. SegmentStart begins a new segment; the
	//    remaining parts concatenate into the current one. Legacy non-first
	//    segments drop a single leading "\n\n" (see the byte-identity contract in
	//    assembleWorkerSystem / frameLessonsBlock), which is the one place the
	//    assembler normalizes text.
	segs := make([]string, 0, 1)
	partSegments := make([]int, len(sys))
	cur := strings.Builder{}
	segmentIndex := 0
	for i, p := range sys {
		if p.SegmentStart && i > 0 {
			segs = append(segs, cur.String())
			cur.Reset()
			segmentIndex++
		}
		partSegments[i] = segmentIndex
		cur.WriteString(p.Text)
	}
	segs = append(segs, cur.String())
	for i := 1; i < len(segs); i++ {
		segs[i] = strings.TrimPrefix(segs[i], "\n\n")
	}

	// 4. Derive the cache boundary.
	boundary := len(segs)
	if mode == BoundaryStaticPrefix && firstPerRun >= 0 {
		boundary = partSegments[firstPerRun]
	}

	result := AssemblyResult{Parts: assembled, PartSegments: partSegments, System: segs, Boundary: boundary}
	if err := ValidatePartSegments(result); err != nil {
		return AssemblyResult{}, err
	}
	return result, nil
}

// ValidatePartSegments checks the assembler-owned part-to-System-segment map.
// Consumers must fail closed rather than reconstructing segmentation from
// PromptPart.SegmentStart independently.
func ValidatePartSegments(res AssemblyResult) error {
	if len(res.PartSegments) != len(res.Parts) {
		return fmt.Errorf("prompt part segment mapping has %d entries for %d parts", len(res.PartSegments), len(res.Parts))
	}
	if res.Boundary < 0 || res.Boundary > len(res.System) {
		return fmt.Errorf("prompt cache boundary %d outside %d System segments", res.Boundary, len(res.System))
	}
	prev := -1
	seenNonCacheable := false
	for i, segment := range res.PartSegments {
		if segment < 0 || segment >= len(res.System) {
			return fmt.Errorf("prompt part %d maps to invalid System segment %d", i, segment)
		}
		if segment < prev {
			return fmt.Errorf("prompt part segment mapping decreases at part %d", i)
		}
		prev = segment
		if segment >= res.Boundary {
			seenNonCacheable = true
		} else if seenNonCacheable {
			return fmt.Errorf("prompt cacheable parts are not a contiguous prefix (part %d)", i)
		}
	}
	return nil
}

// ValidateOrdering reports diagnostic warnings over an assembled result (the
// data source for Phase 3 telemetry and operator diagnostics). It never fails
// assembly: stable content after the first per-run part is legal.
func ValidateOrdering(res AssemblyResult) []string {
	var warnings []string
	for _, p := range res.Parts {
		if p.DegradedReason != "" {
			warnings = append(warnings, fmt.Sprintf("prompt part %q: %s", p.Name, p.DegradedReason))
		}
	}
	return warnings
}

// joinPartText concatenates the rendered Text of parts in order. It is the
// "unsegmented" view of a part list and is used by lane adapters to compute
// legacy block concatenations (e.g. the static prefix before a search notice is
// derived) without re-listing every block.
func joinPartText(parts []PromptPart) string {
	var b strings.Builder
	for _, p := range parts {
		b.WriteString(p.Text)
	}
	return b.String()
}
