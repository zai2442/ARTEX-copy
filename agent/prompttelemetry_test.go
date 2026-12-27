package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"iter"
	"reflect"
	"testing"

	"github.com/Autumn-27/artex/llmrec"
	"github.com/Autumn-27/norma/llm"
)

type telemetryCaptureProvider struct {
	streamReq    llm.CompletionRequest
	completeReq  llm.CompletionRequest
	streamMeta   *llmrec.ContextTelemetryMeta
	completeMeta *llmrec.ContextTelemetryMeta
}

func (p *telemetryCaptureProvider) Stream(ctx context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	p.streamReq = req
	p.streamMeta = llmrec.ContextTelemetryMetaFrom(ctx)
	return func(func(llm.StreamEvent, error) bool) {}
}

func (p *telemetryCaptureProvider) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	p.completeReq = req
	p.completeMeta = llmrec.ContextTelemetryMetaFrom(ctx)
	return llm.Message{}, "", llm.Usage{}, nil
}

func TestPromptTelemetryHashesAndMetadata(t *testing.T) {
	parts := []PromptPart{
		{Name: "same", Text: " body ", Lifecycle: TaskStable, Placement: PlacementSystem, Source: SourceDB},
		{Name: "same", Text: "tail", Lifecycle: PerRun, Placement: PlacementSystem, Source: SourceCode, SegmentStart: true},
	}
	res, err := AssembleSystem(parts, BoundaryWholePrompt)
	if err != nil {
		t.Fatal(err)
	}
	meta, err := PromptTelemetry("planner", res)
	if err != nil {
		t.Fatal(err)
	}
	if meta.SchemaVersion != 1 || meta.Lane != "planner" || meta.CacheBoundary != 2 || len(meta.Parts) != 2 {
		t.Fatalf("metadata header = %+v", meta)
	}
	if meta.Parts[0].Index != 0 || meta.Parts[1].Index != 1 || meta.Parts[0].Name != meta.Parts[1].Name {
		t.Fatalf("duplicate part names not independently indexed: %+v", meta.Parts)
	}
	if !meta.Parts[1].Cacheable || meta.Parts[1].Lifecycle != "per_run" || meta.Parts[0].Source != "db" {
		t.Fatalf("metadata semantics = %+v", meta.Parts)
	}
	wantPart := sha256.Sum256([]byte(" body "))
	if meta.Parts[0].Hash != hex.EncodeToString(wantPart[:]) {
		t.Fatalf("raw part hash = %s", meta.Parts[0].Hash)
	}
	wantSystem := sha256.Sum256([]byte("body\n\ntail"))
	if meta.SystemHash != hex.EncodeToString(wantSystem[:]) {
		t.Fatalf("effective System hash = %s", meta.SystemHash)
	}
}

func TestPartHashWhitespaceChangeSystemHashStable(t *testing.T) {
	a, err := AssembleSystem([]PromptPart{{Name: "body", Text: "hello", Lifecycle: TaskStable, Placement: PlacementSystem, Source: SourceCode}}, BoundaryWholePrompt)
	if err != nil {
		t.Fatal(err)
	}
	b, err := AssembleSystem([]PromptPart{{Name: "body", Text: " hello ", Lifecycle: TaskStable, Placement: PlacementSystem, Source: SourceCode}}, BoundaryWholePrompt)
	if err != nil {
		t.Fatal(err)
	}
	ma, err := PromptTelemetry("chat", a)
	if err != nil {
		t.Fatal(err)
	}
	mb, err := PromptTelemetry("chat", b)
	if err != nil {
		t.Fatal(err)
	}
	if ma.Parts[0].Hash == mb.Parts[0].Hash || ma.SystemHash != mb.SystemHash {
		t.Fatalf("raw/effective hash behavior unexpected: a=%+v b=%+v", ma, mb)
	}
}

func TestNormalizePromptSystemMatchesNormaJoinSystem(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   []string
		want string
	}{
		{"empty", nil, ""},
		{"whitespace only", []string{"", " \t\n "}, ""},
		{"padded", []string{"  alpha  "}, "alpha"},
		{"multiple with empty", []string{" alpha ", "", "\n", " beta\n"}, "alpha\n\nbeta"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := normalizePromptSystem(tc.in); got != tc.want {
				t.Fatalf("normalizePromptSystem(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestPromptTelemetryRejectsInvalidPartMapping(t *testing.T) {
	_, err := PromptTelemetry("worker", AssemblyResult{
		Parts: []AssembledPart{{}}, System: []string{"A"}, Boundary: 1,
	})
	if err == nil {
		t.Fatal("invalid mapping accepted")
	}
}

func TestPromptTelemetryEnums(t *testing.T) {
	for _, tc := range []struct {
		lifecycle Lifecycle
		placement Placement
		source    PromptSource
		want      llmrec.PromptPartMeta
	}{
		{SessionStable, PlacementSystem, SourceCode, llmrec.PromptPartMeta{Lifecycle: "session_stable", Placement: "system", Source: "code"}},
		{TaskStable, PlacementUser, SourceDB, llmrec.PromptPartMeta{Lifecycle: "task_stable", Placement: "user", Source: "db"}},
		{PerRun, PlacementSystem, SourceOperator, llmrec.PromptPartMeta{Lifecycle: "per_run", Placement: "system", Source: "operator"}},
	} {
		gotLife, err := lifecycleName(tc.lifecycle)
		if err != nil {
			t.Fatal(err)
		}
		gotPlace, err := placementName(tc.placement)
		if err != nil {
			t.Fatal(err)
		}
		gotSource, err := sourceName(tc.source)
		if err != nil {
			t.Fatal(err)
		}
		if gotLife != tc.want.Lifecycle || gotPlace != tc.want.Placement || gotSource != tc.want.Source {
			t.Fatalf("enum strings = (%s,%s,%s), want (%s,%s,%s)", gotLife, gotPlace, gotSource, tc.want.Lifecycle, tc.want.Placement, tc.want.Source)
		}
	}
}

func TestContextTelemetryProviderStreamCompleteAndFailClosed(t *testing.T) {
	res, err := AssembleSystem([]PromptPart{{
		Name: "body", Text: " primary ", Lifecycle: TaskStable,
		Placement: PlacementSystem, Source: SourceCode,
	}}, BoundaryWholePrompt)
	if err != nil {
		t.Fatal(err)
	}
	inner := &telemetryCaptureProvider{}
	wrapped := WrapContextTelemetryProvider(inner, "chat", res, false)
	primary := llm.CompletionRequest{System: []string{"primary"}, DynamicBoundary: 1}
	for range wrapped.Stream(context.Background(), primary) {
	}
	if _, _, _, err := wrapped.Complete(context.Background(), primary); err != nil {
		t.Fatal(err)
	}
	if inner.streamMeta == nil || inner.completeMeta == nil || inner.streamMeta.Lane != "chat" || inner.completeMeta.Lane != "chat" {
		t.Fatalf("primary request did not receive metadata: stream=%+v complete=%+v", inner.streamMeta, inner.completeMeta)
	}
	if !reflect.DeepEqual(inner.streamReq, primary) || !reflect.DeepEqual(inner.completeReq, primary) {
		t.Fatalf("provider request changed: stream=%+v complete=%+v", inner.streamReq, inner.completeReq)
	}

	inner.streamMeta, inner.completeMeta = nil, nil
	for range wrapped.Stream(context.Background(), llm.CompletionRequest{System: []string{"auxiliary"}, DynamicBoundary: 1}) {
	}
	if _, _, _, err := wrapped.Complete(context.Background(), llm.CompletionRequest{System: []string{"primary"}, DynamicBoundary: 0}); err != nil {
		t.Fatal(err)
	}
	if inner.streamMeta != nil || inner.completeMeta != nil {
		t.Fatalf("mismatched auxiliary requests received metadata: stream=%+v complete=%+v", inner.streamMeta, inner.completeMeta)
	}
}

func TestContextTelemetryProviderExpectedHarnessSystem(t *testing.T) {
	res, err := AssembleSystem([]PromptPart{{
		Name: "body", Text: "primary", Lifecycle: TaskStable,
		Placement: PlacementSystem, Source: SourceCode,
	}}, BoundaryWholePrompt)
	if err != nil {
		t.Fatal(err)
	}
	inner := &telemetryCaptureProvider{}
	wrapped := WrapContextTelemetryProvider(inner, "worker", res, true)
	request := llm.CompletionRequest{
		System:          append(append([]string(nil), res.System...), untrustedSystemNote),
		DynamicBoundary: res.Boundary,
	}
	if _, _, _, err := wrapped.Complete(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	if inner.completeMeta == nil {
		t.Fatal("harness-augmented primary System did not receive metadata")
	}
	wantSystemHash := promptHash(normalizePromptSystem(request.System))
	if inner.completeMeta.SystemHash != wantSystemHash {
		t.Fatalf("metadata system hash = %s, want effective request System hash %s", inner.completeMeta.SystemHash, wantSystemHash)
	}
}
