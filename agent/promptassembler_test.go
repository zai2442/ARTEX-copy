package agent

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

// AssertPromptEquivalent asserts the three-layer equality the migration requires:
// visible text, System segment structure (including empty segments), and the
// cache boundary. Comparing only the joined text would miss segment/boundary
// regressions.
func AssertPromptEquivalent(t *testing.T, legacy []string, lb int, assembled []string, ab int) {
	t.Helper()
	if strings.Join(legacy, "\n\n") != strings.Join(assembled, "\n\n") {
		t.Fatalf("visible text mismatch:\n legacy=%q\n assemb=%q", strings.Join(legacy, "\n\n"), strings.Join(assembled, "\n\n"))
	}
	if !slices.Equal(legacy, assembled) {
		t.Fatalf("segment structure mismatch: legacy=%q assembled=%q", legacy, assembled)
	}
	if lb != ab {
		t.Fatalf("boundary mismatch: legacy=%d assembled=%d", lb, ab)
	}
}

func TestEffectiveCacheableMonotonic(t *testing.T) {
	parts := []PromptPart{
		{Name: "stable_prefix", Text: "A", Lifecycle: SessionStable, Placement: PlacementSystem, Source: SourceCode},
		{Name: "per_run", Text: "B", Lifecycle: PerRun, Placement: PlacementSystem, Source: SourceCode},
		{Name: "stable_tail", Text: "C", Lifecycle: TaskStable, Placement: PlacementSystem, Source: SourceCode},
	}
	res, err := AssembleSystem(parts, BoundaryStaticPrefix)
	if err != nil {
		t.Fatalf("AssembleSystem: %v", err)
	}
	if !res.Parts[0].Cacheable {
		t.Errorf("stable prefix should be cacheable")
	}
	if res.Parts[1].Cacheable {
		t.Errorf("per-run part should not be cacheable")
	}
	if res.Parts[2].Cacheable {
		t.Errorf("stable tail after per-run part should be degraded to non-cacheable")
	}
	if res.Parts[2].DegradedReason == "" {
		t.Errorf("stable tail after per-run part should carry a DegradedReason")
	}
	// All parts merged into one segment (no SegmentStart) → boundary 0.
	if res.Boundary != 0 {
		t.Errorf("boundary = %d, want 0 (first per-run part in segment 0)", res.Boundary)
	}
	if warnings := ValidateOrdering(res); len(warnings) != 1 {
		t.Errorf("ValidateOrdering warnings = %v, want 1", warnings)
	}
}

func TestEmptyPartBoundaryIndex(t *testing.T) {
	// Reproduces legacy deferredSystem("") == [""], boundary 1.
	res, err := AssembleSystem([]PromptPart{
		{Name: "main", Text: "", Lifecycle: SessionStable, Placement: PlacementSystem, Source: SourceCode, SegmentStart: true},
	}, BoundaryWholePrompt)
	if err != nil {
		t.Fatalf("AssembleSystem: %v", err)
	}
	if !slices.Equal(res.System, []string{""}) || res.Boundary != 1 {
		t.Fatalf("empty segment not preserved: System=%q boundary=%d", res.System, res.Boundary)
	}

	// Empty segment occupies index 0; the per-run part's segment index is 1, not 0.
	res, err = AssembleSystem([]PromptPart{
		{Name: "main", Text: "", Lifecycle: SessionStable, Placement: PlacementSystem, Source: SourceCode, SegmentStart: true},
		{Name: "lessons", Text: "x", Lifecycle: PerRun, Placement: PlacementSystem, Source: SourceCode, SegmentStart: true},
	}, BoundaryStaticPrefix)
	if err != nil {
		t.Fatalf("AssembleSystem: %v", err)
	}
	if !slices.Equal(res.System, []string{"", "x"}) || res.Boundary != 1 {
		t.Fatalf("boundary must be the raw segment index: System=%q boundary=%d", res.System, res.Boundary)
	}
	if !slices.Equal(res.PartSegments, []int{0, 1}) {
		t.Fatalf("part segments = %v, want [0 1]", res.PartSegments)
	}
}

func TestPartSegmentMappingAndCacheBoundary(t *testing.T) {
	parts := []PromptPart{
		{Name: "a", Text: "A", Lifecycle: SessionStable, Placement: PlacementSystem, Source: SourceCode},
		{Name: "b", Text: "B", Lifecycle: PerRun, Placement: PlacementSystem, Source: SourceDB, SegmentStart: true},
		{Name: "c", Text: "C", Lifecycle: TaskStable, Placement: PlacementSystem, Source: SourceCode},
	}
	for _, tc := range []struct {
		mode     BoundaryMode
		boundary int
		cache    []bool
	}{
		{BoundaryStaticPrefix, 1, []bool{true, false, false}},
		{BoundaryWholePrompt, 2, []bool{true, true, true}},
	} {
		res, err := AssembleSystem(parts, tc.mode)
		if err != nil {
			t.Fatal(err)
		}
		if res.Boundary != tc.boundary || !slices.Equal(res.PartSegments, []int{0, 1, 1}) {
			t.Fatalf("mode %d: boundary=%d segments=%v", tc.mode, res.Boundary, res.PartSegments)
		}
		if err := ValidatePartSegments(res); err != nil {
			t.Fatalf("valid mapping rejected: %v", err)
		}
		for i, segment := range res.PartSegments {
			if got := segment < res.Boundary; got != tc.cache[i] {
				t.Errorf("mode %d part %d cacheable=%v, want %v", tc.mode, i, got, tc.cache[i])
			}
		}
	}

	bad := AssemblyResult{Parts: []AssembledPart{{}}, PartSegments: nil, System: []string{"A"}, Boundary: 1}
	if err := ValidatePartSegments(bad); err == nil {
		t.Fatal("invalid mapping accepted")
	}
}

func TestInvalidPartRejected(t *testing.T) {
	base := PromptPart{Name: "ok", Text: "x", Lifecycle: SessionStable, Placement: PlacementSystem, Source: SourceCode}
	for _, tc := range []struct {
		name   string
		mutate func(*PromptPart)
	}{
		{"empty name", func(p *PromptPart) { p.Name = "" }},
		{"negative lifecycle", func(p *PromptPart) { p.Lifecycle = -1 }},
		{"lifecycle out of range", func(p *PromptPart) { p.Lifecycle = Lifecycle(3) }},
		{"invalid placement", func(p *PromptPart) { p.Placement = Placement(9) }},
		{"negative source", func(p *PromptPart) { p.Source = -1 }},
		{"source out of range", func(p *PromptPart) { p.Source = PromptSource(3) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := base
			tc.mutate(&p)
			if err := ValidatePart(p); err == nil {
				t.Fatalf("ValidatePart(%+v) = nil, want error", p)
			}
			if _, err := AssembleSystem([]PromptPart{p}, BoundaryStaticPrefix); err == nil {
				t.Fatalf("AssembleSystem accepted invalid part")
			}
		})
	}
}

func TestPlacementUserExcludedFromAssembly(t *testing.T) {
	parts := []PromptPart{
		{Name: "system", Text: "S", Lifecycle: SessionStable, Placement: PlacementSystem, Source: SourceCode},
		{Name: "user", Text: "U", Lifecycle: PerRun, Placement: PlacementUser, Source: SourceCode},
	}
	res, err := AssembleSystem(parts, BoundaryStaticPrefix)
	if err != nil {
		t.Fatalf("AssembleSystem: %v", err)
	}
	if len(res.Parts) != 1 || res.Parts[0].Name != "system" {
		t.Fatalf("user part leaked into assembly: %+v", res.Parts)
	}
	if !slices.Equal(res.System, []string{"S"}) {
		t.Fatalf("System = %q, want [S]", res.System)
	}
}

func TestChatNowPerRun(t *testing.T) {
	const agentKey = "assistant"
	prev := PromptOverride()
	SetPromptOverride(func(k string) (string, bool) {
		if k == agentKey {
			return "body now={{.Now}}", true
		}
		return "", false
	})
	t.Cleanup(func() { SetPromptOverride(prev) })

	r1 := renderSystemSource(agentKey, DefaultAssistantPrompt, chatVars{DataDir: "/data", Now: nowStr()})
	time.Sleep(1100 * time.Millisecond)
	r2 := renderSystemSource(agentKey, DefaultAssistantPrompt, chatVars{DataDir: "/data", Now: nowStr()})
	if r1.Text == r2.Text {
		t.Fatalf("chat body with {{.Now}} did not change across renders")
	}

	parts := chatPromptParts(agentKey, "/data", "/work", false, "", "", DeferredInfo{})
	if len(parts) == 0 || parts[0].Lifecycle != PerRun {
		t.Fatalf("chat body must be marked PerRun, got %+v", parts[0])
	}
	res, err := AssembleSystem(parts, BoundaryWholePrompt)
	if err != nil {
		t.Fatalf("AssembleSystem: %v", err)
	}
	if res.Boundary != len(res.System) {
		t.Fatalf("chat boundary = %d, want whole prompt (%d)", res.Boundary, len(res.System))
	}
}

func TestWorkerPromptPartsMatchLegacy(t *testing.T) {
	intent := &db.Node{ID: 7, Payload: json.RawMessage(`{"summary":"probe auth"}`)}
	availability := "\n\n[Runtime tools: checked in this environment, not a target fact.]\nInstalled here: nmap."
	lessons := "\n\n## Prior evidence\n- lesson A"
	constraints := "\n\n[Operation constraints (highest priority)]:\nForbidden operations:\n- do not touch prod\n"
	intentTask := renderIntentTask(intent)
	launch := "\n\nStart executing the intent above: do only it, produce only facts, assets, findings, stop when done."

	for _, split := range []bool{false, true} {
		for _, caCert := range []string{"", "/ca.pem"} {
			def := DeferredInfo{GlobalNames: []string{"mcp__zap__scan", "mcp__burp__send"}, FindingGuidance: "\n\n[Finding guidance]", SkillIndex: "\n\n**Skills available to you** — none", DNSLogGuidance: "\n\n**DNSLog / OAST policy**: test.", SSRFVerificationGuidance: "\n\n[SSRF verification] test."}
			// Legacy: workerSystemParts + manual concat + assembleWorkerSystem.
			staticPart, dynamicHead := workerSystemParts("127.0.0.1:8788", caCert, "/data", "/data/tasks/1/i10")
			staticPart += workerSearchNotice(staticPart, nil)
			dynamicTail := dynamicHead + availability + lessons + constraints + intentTask + launch
			legacySys, legacyBound := assembleWorkerSystem(staticPart, dynamicTail, def, split)

			// New: parts + assembler.
			constraintParts := []PromptPart{{Name: "constraints", Text: constraints, Lifecycle: TaskStable, Placement: PlacementSystem, Source: SourceOperator}}
			parts := workerPromptParts("127.0.0.1:8788", caCert, "/data", "/data/tasks/1/i10", nil, availability, lessons, constraintParts, intentTask, launch, def, split)
			res, err := AssembleSystem(parts, workerBoundaryMode(split))
			if err != nil {
				t.Fatalf("AssembleSystem: %v", err)
			}
			AssertPromptEquivalent(t, legacySys, legacyBound, res.System, res.Boundary)
		}
	}
}

func TestPlannerPromptPartsMatchLegacy(t *testing.T) {
	for _, compact := range []bool{false, true} {
		for _, withLessons := range []bool{false, true} {
			def := DeferredInfo{GlobalNames: []string{"mcp__zap__scan"}, FindingGuidance: "\n\n[Finding guidance]"}
			lessons := ""
			if withLessons {
				lessons = frameLessonsBlock("- [positive] sqli: verified")
			}
			// Legacy.
			sysBody := plannerSystemWithMode("goal", "/data", "/work", compact)
			sysBody += plannerSearchNotice(sysBody, nil)
			legacySys, legacyBound := deferredSystem(sysBody, def)
			if lessons != "" {
				legacySys = append(legacySys, strings.TrimPrefix(lessons, "\n\n"))
			}
			// New.
			parts := plannerPromptParts("goal", "/data", "/work", compact, nil, lessons, def)
			res, err := AssembleSystem(parts, BoundaryStaticPrefix)
			if err != nil {
				t.Fatalf("AssembleSystem: %v", err)
			}
			AssertPromptEquivalent(t, legacySys, legacyBound, res.System, res.Boundary)
		}
	}
}

func TestMainAgentPromptPartsMatchLegacy(t *testing.T) {
	def := DeferredInfo{GlobalNames: []string{"mcp__zap__scan"}, FindingGuidance: "\n\n[Finding guidance]"}
	legacySys, legacyBound := deferredSystem(mainAgentSystem("goal", "/data", "/work"), def)
	parts := mainAgentPromptParts("goal", "/data", def)
	res, err := AssembleSystem(parts, BoundaryStaticPrefix)
	if err != nil {
		t.Fatalf("AssembleSystem: %v", err)
	}
	AssertPromptEquivalent(t, legacySys, legacyBound, res.System, res.Boundary)
}

func TestGoalsPromptPartsMatchLegacy(t *testing.T) {
	for _, withScope := range []bool{false, true} {
		verification := "\n\n[Verification guidance]"
		// Legacy.
		sys := renderSystem("goals", goalsDefaultTmpl, GoalsVars{DataDir: "/data"})
		if withScope {
			sys += goalsScopeTail
		}
		sys += verification
		// New.
		parts := goalsPromptParts("/data", withScope, verification)
		res, err := AssembleSystem(parts, BoundaryStaticPrefix)
		if err != nil {
			t.Fatalf("AssembleSystem: %v", err)
		}
		AssertPromptEquivalent(t, []string{sys}, 1, res.System, res.Boundary)
	}
}

func TestChatPromptPartsMatchLegacy(t *testing.T) {
	for _, agentKey := range []string{"auto", "assistant"} {
		def := DeferredInfo{GlobalNames: []string{"mcp__zap__scan"}, FindingGuidance: "\n\n[Finding guidance]"}
		// Legacy.
		systemPrompt := chatSystem(agentKey, "/data", "/work")
		legacySys, legacyBound := deferredSystem(systemPrompt, def)
		// New (no sandbox notes for parity with chatSystem's base output).
		parts := chatPromptParts(agentKey, "/data", "/work", false, "", "", def)
		res, err := AssembleSystem(parts, BoundaryWholePrompt)
		if err != nil {
			t.Fatalf("AssembleSystem: %v", err)
		}
		AssertPromptEquivalent(t, legacySys, legacyBound, res.System, res.Boundary)
	}
}
