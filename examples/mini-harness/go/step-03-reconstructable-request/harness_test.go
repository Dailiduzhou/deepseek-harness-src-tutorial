package step03

import (
	"slices"
	"testing"
)

func TestStep03ReconstructableRequests(t *testing.T) {
	s := NewSession()
	_, _ = s.Append(EventSystemMessage, map[string]any{"content": "SYS"}, AppendOption{SurfaceOp: &SurfaceOp{Kind: OpAppend}})
	_, _ = s.Append(EventUserMessage, map[string]any{"content": "hello"}, AppendOption{SurfaceOp: &SurfaceOp{Kind: OpAppend}})

	var b RequestBuilder
	h1 := RequestHeader{
		Model:     "deepseek-chat",
		MaxTokens: 4096,
		Tools:     []ToolSchema{{Name: "read", Schema: map[string]any{"b": 2, "a": 1}}},
	}

	req1, err := b.Build(s, h1)
	if err != nil {
		t.Fatalf("Build 1 failed: %v", err)
	}
	// Mutating returned request must not corrupt internal cache.
	req1.Messages[0].Content = "tampered"
	req1.Header.Tools[0].Schema["a"] = 999
	if s.DeriveMessages()[0].Content != "SYS" {
		t.Fatal("returned slice mutation leaked into Session cache")
	}

	// Failed assistant/attempt is excluded from DeriveMessages; canonically equal header emits no 'change'.
	_, _ = s.Append(EventAssistantAttempt, map[string]any{"partial": "cut", "error": "EOF"}, AppendOption{})
	hSame := RequestHeader{
		Model:     "deepseek-chat",
		MaxTokens: 4096,
		Tools:     []ToolSchema{{Name: "read", Schema: map[string]any{"a": 1, "b": 2}}},
	}
	req2, err := b.Build(s, hSame)
	if err != nil || len(req2.Messages) != 2 || s.DeriveRebuilds() != 0 {
		t.Fatalf("expected 2 msgs and 0 rebuilds, got %d / %d / %v", len(req2.Messages), s.DeriveRebuilds(), err)
	}

	// Genuine header change emits 'change'.
	h2 := RequestHeader{Model: "deepseek-reasoner", MaxTokens: 8192, Tools: hSame.Tools}
	if _, err := b.Build(s, h2); err != nil {
		t.Fatalf("Build change failed: %v", err)
	}

	// Surface replace + simultaneous header change emits 'series' and triggers exactly 1 cache rebuild.
	if _, err := s.Append(EventUserMessage, map[string]any{"content": "[summary]"}, AppendOption{
		SurfaceOp:       &SurfaceOp{Kind: OpReplace, StartSeq: 1, EndSeq: 1},
		SourceEventSeqs: []int{1},
	}); err != nil {
		t.Fatalf("replace failed: %v", err)
	}
	h3 := RequestHeader{Model: "deepseek-reasoner", MaxTokens: 16384, Tools: hSame.Tools}
	req4, err := b.Build(s, h3)
	if err != nil || s.DeriveRebuilds() != 1 || req4.Messages[1].Content != "[summary]" {
		t.Fatalf("expected 1 rebuild & [summary], got rebuilds=%d msgs=%+v err=%v", s.DeriveRebuilds(), req4.Messages, err)
	}

	// New RequestBuilder simulates process restart -> 'resume'.
	var restarted RequestBuilder
	if _, err := restarted.Build(s, h3); err != nil {
		t.Fatalf("Build resume failed: %v", err)
	}

	var reasons []string
	for _, ev := range s.Events() {
		if ev.Type == EventRequestHeader {
			reasons = append(reasons, ev.Data["reason"].(string))
		}
	}
	want := []string{"initial", "change", "series", "resume"}
	if !slices.Equal(reasons, want) {
		t.Fatalf("want header reasons %v, got %v", want, reasons)
	}
}

func TestStep03PreservesAtomicSurfaceValidation(t *testing.T) {
	s := NewSession()
	// Empty surface: invalid replace must NOT panic or append to log!
	if _, err := s.Append(EventUserMessage, map[string]any{"content": "bad"}, AppendOption{
		SurfaceOp:       &SurfaceOp{Kind: OpReplace, StartSeq: 0, EndSeq: 0},
		SourceEventSeqs: []int{0},
	}); err == nil {
		t.Fatal("expected error on invalid replace against empty surface")
	}
	if len(s.Events()) != 0 || len(s.ActiveNodes()) != 0 || s.ContentGeneration() != 0 {
		t.Fatalf("invalid replace mutated empty session: len=%d nodes=%v gen=%d", len(s.Events()), s.ActiveNodes(), s.ContentGeneration())
	}

	_, _ = s.Append(EventSystemMessage, map[string]any{"content": "SYS"}, AppendOption{SurfaceOp: &SurfaceOp{Kind: OpAppend}})
	_, _ = s.Append(EventUserMessage, map[string]any{"content": "u1"}, AppendOption{SurfaceOp: &SurfaceOp{Kind: OpAppend}})
	if _, err := s.Append(EventUserMessage, map[string]any{"content": "hijack"}, AppendOption{
		SurfaceOp:       &SurfaceOp{Kind: OpReplace, StartSeq: 0, EndSeq: 1},
		SourceEventSeqs: []int{0, 1},
	}); err == nil {
		t.Fatal("expected error swallowing node 0")
	}
	if len(s.Events()) != 2 || !slices.Equal(s.ActiveNodes(), []int{0, 1}) || s.ContentGeneration() != 0 {
		t.Fatalf("invalid replace mutated session: len=%d nodes=%v gen=%d", len(s.Events()), s.ActiveNodes(), s.ContentGeneration())
	}
}
