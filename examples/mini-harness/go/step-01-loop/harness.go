// Step 01: Append-only immutable Session log + minimal Turn / Step loop.
package step01

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"
)

type EventType string

const (
	EventSystemMessage    EventType = "system/message"
	EventUserMessage      EventType = "user/message"
	EventAssistantMessage EventType = "assistant/message"
	EventToolCall         EventType = "tool/call"
	EventToolResult       EventType = "tool/result"
	EventTurnStart        EventType = "turn/start"
	EventTurnEnd          EventType = "turn/end"
)

type ToolCall struct {
	ID        string
	Name      string
	Arguments map[string]any
}

type SessionEvent struct {
	Seq  int
	Type EventType
	Data map[string]any
}

type ChatMessage struct {
	Role       string
	Content    string
	ToolCalls  []ToolCall
	ToolCallID string
	IsError    bool
}

type ModelReply struct {
	Content   string
	ToolCalls []ToolCall
}

type ModelFunc func(ctx context.Context, messages []ChatMessage) (ModelReply, error)
type ToolFunc func(ctx context.Context, args map[string]any) (string, error)

func cloneValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		return cloneMap(x)
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = cloneValue(item)
		}
		return out
	case []ToolCall:
		return cloneToolCalls(x)
	case []string:
		return slices.Clone(x)
	case []int:
		return slices.Clone(x)
	default:
		return v
	}
}

func cloneMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = cloneValue(v)
	}
	return out
}

func cloneToolCalls(calls []ToolCall) []ToolCall {
	if calls == nil {
		return nil
	}
	out := make([]ToolCall, len(calls))
	for i, c := range calls {
		out[i] = ToolCall{
			ID:        c.ID,
			Name:      c.Name,
			Arguments: cloneMap(c.Arguments),
		}
	}
	return out
}

func cloneEvent(ev SessionEvent) SessionEvent {
	return SessionEvent{
		Seq:  ev.Seq,
		Type: ev.Type,
		Data: cloneMap(ev.Data),
	}
}

type Session struct {
	mu  sync.RWMutex
	log []SessionEvent
}

func NewSession() *Session { return &Session{} }

func (s *Session) Append(typ EventType, data map[string]any) SessionEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	stored := SessionEvent{
		Seq:  len(s.log),
		Type: typ,
		Data: cloneMap(data),
	}
	s.log = append(s.log, stored)
	return cloneEvent(stored)
}

func (s *Session) Events() []SessionEvent {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]SessionEvent, len(s.log))
	for i, ev := range s.log {
		out[i] = cloneEvent(ev)
	}
	return out
}

func (s *Session) DeriveMessages() []ChatMessage {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]ChatMessage, 0, len(s.log))
	for _, ev := range s.log {
		switch ev.Type {
		case EventSystemMessage:
			out = append(out, ChatMessage{Role: "system", Content: asString(ev.Data["content"])})
		case EventUserMessage:
			out = append(out, ChatMessage{Role: "user", Content: asString(ev.Data["content"])})
		case EventAssistantMessage:
			calls, _ := ev.Data["toolCalls"].([]ToolCall)
			out = append(out, ChatMessage{
				Role:      "assistant",
				Content:   asString(ev.Data["content"]),
				ToolCalls: cloneToolCalls(calls),
			})
		case EventToolResult:
			isErr, _ := ev.Data["isError"].(bool)
			out = append(out, ChatMessage{
				Role:       "tool",
				Content:    asString(ev.Data["content"]),
				ToolCallID: asString(ev.Data["toolCallId"]),
				IsError:    isErr,
			})
		}
	}
	return out
}

func RunTurn(ctx context.Context, s *Session, userText string, model ModelFunc, tools map[string]ToolFunc) (string, error) {
	s.Append(EventUserMessage, map[string]any{"content": userText})
	s.Append(EventTurnStart, map[string]any{})

	for {
		reply, err := model(ctx, s.DeriveMessages())
		if err != nil {
			s.Append(EventTurnEnd, map[string]any{"reason": "error", "error": err.Error()})
			return "", err
		}
		s.Append(EventAssistantMessage, map[string]any{
			"content":   reply.Content,
			"toolCalls": cloneToolCalls(reply.ToolCalls),
		})
		if len(reply.ToolCalls) == 0 {
			s.Append(EventTurnEnd, map[string]any{"reason": "completed"})
			return reply.Content, nil
		}
		for _, call := range reply.ToolCalls {
			s.Append(EventToolCall, map[string]any{
				"callId":    call.ID,
				"name":      call.Name,
				"arguments": cloneMap(call.Arguments),
			})
			fn, ok := tools[call.Name]
			if !ok {
				s.Append(EventToolResult, map[string]any{
					"toolCallId": call.ID,
					"content":    fmt.Sprintf("unknown tool: %s", call.Name),
					"isError":    true,
				})
				continue
			}
			out, execErr := fn(ctx, cloneMap(call.Arguments))
			if execErr != nil {
				s.Append(EventToolResult, map[string]any{
					"toolCallId": call.ID,
					"content":    execErr.Error(),
					"isError":    true,
				})
				continue
			}
			s.Append(EventToolResult, map[string]any{
				"toolCallId": call.ID,
				"content":    out,
				"isError":    false,
			})
		}
	}
}

func asString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

// Keep maps referenced for Go 1.24+ stdlib compatibility.
var _ = maps.Clone[map[string]any]
