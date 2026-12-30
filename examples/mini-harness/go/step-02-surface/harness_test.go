package step02

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
)

func TestStep02SurfaceReplaceAndNode0(t *testing.T) {
	s := NewSession()
	mustAppend := func(typ EventType, content string) {
		t.Helper()
		if _, err := s.Append(typ, map[string]any{"content": content}, AppendOption{
			SurfaceOp: &SurfaceOp{Kind: OpAppend},
		}); err != nil {
			t.Fatalf("append %s failed: %v", typ, err)
		}
	}
	mustAppend(EventSystemMessage, "SYS") // 0
	mustAppend(EventUserMessage, "u1")    // 1
	mustAppend(EventAssistantMessage, "a1") // 2
	mustAppend(EventUserMessage, "u2")    // 3
	mustAppend(EventAssistantMessage, "a2") // 4
	mustAppend(EventUserMessage, "u3")    // 5

	// Non-message audit event takes no surfaceOp.
	if _, err := s.Append(EventCompactionAudit, map[string]any{"note": "compact"}, AppendOption{}); err != nil {
		t.Fatalf("audit event failed: %v", err)
	}

	if _, err := s.Append(EventUserMessage, map[string]any{"content": "[Summary]"}, AppendOption{
		SurfaceOp:       &SurfaceOp{Kind: OpReplace, StartSeq: 1, EndSeq: 4},
		SourceEventSeqs: []int{1, 2, 3, 4},
	}); err != nil {
		t.Fatalf("replace failed: %v", err)
	}

	if len(s.Events()) != 8 {
		t.Fatalf("physical log must keep all 8 events, got %d", len(s.Events()))
	}
	if !slices.Equal(s.ActiveNodes(), []int{0, 7, 5}) {
		t.Fatalf("unexpected active nodes: %v", s.ActiveNodes())
	}
	if s.ContentGeneration() != 1 {
		t.Fatalf("expected generation 1, got %d", s.ContentGeneration())
	}

	// Single-node system/message rewrite of node 0 IS permitted.
	if _, err := s.Append(EventSystemMessage, map[string]any{"content": "SYS-v2"}, AppendOption{
		SurfaceOp:       &SurfaceOp{Kind: OpReplace, StartSeq: 0, EndSeq: 0},
		SourceEventSeqs: []int{0},
	}); err != nil {
		t.Fatalf("single-node system rewrite should succeed: %v", err)
	}
	if !slices.Equal(s.ActiveNodes(), []int{8, 7, 5}) || s.ContentGeneration() != 2 {
		t.Fatalf("unexpected state after system rewrite: nodes=%v gen=%d", s.ActiveNodes(), s.ContentGeneration())
	}

	// Step 01 RunTurn works seamlessly on top of compacted Surface.
	ans, err := RunTurn(context.Background(), s, "next", func(_ context.Context, msgs []ChatMessage) (ModelReply, error) {
		if msgs[0].Content != "SYS-v2" {
			t.Fatalf("expected SYS-v2, got %q", msgs[0].Content)
		}
		return ModelReply{Content: "ok"}, nil
	}, nil)
	if err != nil || ans != "ok" {
		t.Fatalf("RunTurn failed: ans=%q err=%v", ans, err)
	}
}

func TestStep02RejectsInvalidWritesAtomically(t *testing.T) {
	s := NewSession()
	_, _ = s.Append(EventSystemMessage, map[string]any{"content": "SYS"}, AppendOption{SurfaceOp: &SurfaceOp{Kind: OpAppend}})
	_, _ = s.Append(EventUserMessage, map[string]any{"content": "u1"}, AppendOption{SurfaceOp: &SurfaceOp{Kind: OpAppend}})

	assertUnchanged := func(label string) {
		t.Helper()
		if len(s.Events()) != 2 || !slices.Equal(s.ActiveNodes(), []int{0, 1}) || s.ContentGeneration() != 0 {
			t.Fatalf("%s mutated state: len=%d nodes=%v gen=%d", label, len(s.Events()), s.ActiveNodes(), s.ContentGeneration())
		}
	}

	// 1. Missing surfaceOp on message event.
	if _, err := s.Append(EventUserMessage, map[string]any{"content": "bad"}, AppendOption{}); err == nil {
		t.Fatal("expected error for missing surfaceOp")
	}
	assertUnchanged("missing surfaceOp")

	// 2. Non-message event declaring surfaceOp.
	if _, err := s.Append(EventCompactionAudit, map[string]any{}, AppendOption{SurfaceOp: &SurfaceOp{Kind: OpAppend}}); err == nil {
		t.Fatal("expected error for non-message surfaceOp")
	}
	assertUnchanged("non-message surfaceOp")

	// 3. Swallowing node 0 with user/message or multi-node system/message.
	if _, err := s.Append(EventUserMessage, map[string]any{"content": "hijack"}, AppendOption{
		SurfaceOp:       &SurfaceOp{Kind: OpReplace, StartSeq: 0, EndSeq: 1},
		SourceEventSeqs: []int{0, 1},
	}); err == nil {
		t.Fatal("expected error swallowing node 0 with user/message")
	}
	if _, err := s.Append(EventSystemMessage, map[string]any{"content": "hijack"}, AppendOption{
		SurfaceOp:       &SurfaceOp{Kind: OpReplace, StartSeq: 0, EndSeq: 1},
		SourceEventSeqs: []int{0, 1},
	}); err == nil {
		t.Fatal("expected error swallowing node 0 with multi-node system/message")
	}
	assertUnchanged("node 0 hijack")

	// 4. Empty, duplicate, future, or incomplete sourceEventSeqs.
	cases := []struct {
		name string
		opt  AppendOption
	}{
		{"empty sourceEventSeqs", AppendOption{SurfaceOp: &SurfaceOp{Kind: OpReplace, StartSeq: 1, EndSeq: 1}, SourceEventSeqs: []int{}}},
		{"duplicate sourceEventSeqs", AppendOption{SurfaceOp: &SurfaceOp{Kind: OpReplace, StartSeq: 1, EndSeq: 1}, SourceEventSeqs: []int{1, 1}}},
		{"future seq on append", AppendOption{SurfaceOp: &SurfaceOp{Kind: OpAppend}, SourceEventSeqs: []int{2}}},
		{"missing shadowed seq", AppendOption{SurfaceOp: &SurfaceOp{Kind: OpReplace, StartSeq: 1, EndSeq: 1}, SourceEventSeqs: []int{0}}},
	}
	for _, tc := range cases {
		if _, err := s.Append(EventUserMessage, map[string]any{"content": tc.name}, tc.opt); err == nil {
			t.Fatalf("expected error for %s", tc.name)
		}
		assertUnchanged(tc.name)
	}
}

func TestStep02ConcurrentAccessRaceFree(t *testing.T) {
	s := NewSession()
	_, _ = s.Append(EventSystemMessage, map[string]any{"content": "SYS"}, AppendOption{SurfaceOp: &SurfaceOp{Kind: OpAppend}})

	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				_, _ = s.Append(EventUserMessage, map[string]any{"content": fmt.Sprintf("g%d-%d", id, i)}, AppendOption{
					SurfaceOp: &SurfaceOp{Kind: OpAppend},
				})
				_ = s.ActiveNodes()
				_ = s.DeriveMessages()
			}
		}(g)
	}
	wg.Wait()
	if got := len(s.Events()); got != 81 {
		t.Fatalf("expected 81 events, got %d", got)
	}
}
