package step01

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

func TestStep01Loop(t *testing.T) {
	s := NewSession()
	s.Append(EventSystemMessage, map[string]any{"content": "You are a coding assistant."})

	var seen [][]ChatMessage
	step := 0
	answer, err := RunTurn(
		context.Background(),
		s,
		"Read package name",
		func(_ context.Context, msgs []ChatMessage) (ModelReply, error) {
			seen = append(seen, msgs)
			step++
			if step == 1 {
				return ModelReply{
					ToolCalls: []ToolCall{{
						ID:        "call_1",
						Name:      "read_pkg",
						Arguments: map[string]any{"path": "go.mod"},
					}},
				}, nil
			}
			return ModelReply{Content: "Module is mini-harness."}, nil
		},
		map[string]ToolFunc{
			"read_pkg": func(_ context.Context, args map[string]any) (string, error) {
				return fmt.Sprintf(`{"module":"mini-harness","path":%q}`, args["path"]), nil
			},
		},
	)
	if err != nil {
		t.Fatalf("RunTurn failed: %v", err)
	}
	if answer != "Module is mini-harness." {
		t.Fatalf("unexpected answer: %q", answer)
	}
	if len(seen) != 2 {
		t.Fatalf("expected 2 model calls, got %d", len(seen))
	}
	last := seen[1][len(seen[1])-1]
	if last.Role != "tool" || last.ToolCallID != "call_1" {
		t.Fatalf("expected tool message for call_1, got %+v", last)
	}
	wantTypes := []EventType{
		EventSystemMessage, EventUserMessage, EventTurnStart,
		EventAssistantMessage, EventToolCall, EventToolResult,
		EventAssistantMessage, EventTurnEnd,
	}
	evs := s.Events()
	if len(evs) != len(wantTypes) {
		t.Fatalf("expected %d events, got %d", len(wantTypes), len(evs))
	}
	for i, wt := range wantTypes {
		if evs[i].Type != wt {
			t.Fatalf("event[%d]: want %s, got %s", i, wt, evs[i].Type)
		}
	}
}

func TestStep01Immutability(t *testing.T) {
	s := NewSession()
	nested := map[string]any{"path": "a.txt"}
	input := map[string]any{
		"content": "hello",
		"toolCalls": []ToolCall{{
			ID:        "c1",
			Name:      "read",
			Arguments: nested,
		}},
	}
	ev := s.Append(EventAssistantMessage, input)

	// 1. Mutating original input & nested map must not affect stored log.
	input["content"] = "tampered-input"
	nested["path"] = "tampered-nested"

	// 2. Mutating returned event must not affect stored log.
	ev.Data["content"] = "tampered-return"
	ev.Data["toolCalls"].([]ToolCall)[0].Arguments["path"] = "tampered-ret-nested"

	// 3. Mutating Events() and DeriveMessages() must not affect stored log.
	evs := s.Events()
	evs[0].Data["content"] = "tampered-events"
	msgs := s.DeriveMessages()
	msgs[0].Content = "tampered-derived"
	msgs[0].ToolCalls[0].Arguments["path"] = "tampered-derived-args"

	fresh := s.Events()[0]
	if fresh.Data["content"] != "hello" {
		t.Fatalf("stored content mutated: %v", fresh.Data["content"])
	}
	gotPath := fresh.Data["toolCalls"].([]ToolCall)[0].Arguments["path"]
	if gotPath != "a.txt" {
		t.Fatalf("stored nested argument mutated: %v", gotPath)
	}
}

func TestStep01ModelErrorClosesTurn(t *testing.T) {
	s := NewSession()
	_, err := RunTurn(
		context.Background(),
		s,
		"boom",
		func(context.Context, []ChatMessage) (ModelReply, error) {
			return ModelReply{}, errors.New("upstream 503")
		},
		nil,
	)
	if err == nil {
		t.Fatal("expected error from RunTurn")
	}
	evs := s.Events()
	if len(evs) != 3 || evs[2].Type != EventTurnEnd || evs[2].Data["reason"] != "error" {
		t.Fatalf("expected turn/end(error), got %+v", evs)
	}
}
