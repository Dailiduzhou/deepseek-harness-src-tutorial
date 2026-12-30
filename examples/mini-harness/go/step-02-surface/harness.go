// Step 02: Cumulative over Step 01 — adds Surface logical view, two-phase plan/apply,
// complete sourceEventSeqs validation, node-0 system prompt protection, and RWMutex safety.
package step02

import (
	"context"
	"errors"
	"fmt"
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
	EventCompactionAudit  EventType = "compaction/summary"
)

type SurfaceOpKind string

const (
	OpAppend  SurfaceOpKind = "append"
	OpReplace SurfaceOpKind = "replace"
)

type SurfaceOp struct {
	Kind     SurfaceOpKind
	StartSeq int
	EndSeq   int
}

type ToolCall struct {
	ID        string
	Name      string
	Arguments map[string]any
}

type SessionEvent struct {
	Seq             int
	Type            EventType
	Data            map[string]any
	SurfaceOp       *SurfaceOp
	SourceEventSeqs []int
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

type AppendOption struct {
	SurfaceOp       *SurfaceOp
	SourceEventSeqs []int
}

func isMessageType(t EventType) bool {
	switch t {
	case EventSystemMessage, EventUserMessage, EventAssistantMessage, EventToolResult:
		return true
	default:
		return false
	}
}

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
		out[i] = ToolCall{ID: c.ID, Name: c.Name, Arguments: cloneMap(c.Arguments)}
	}
	return out
}

func cloneEvent(ev SessionEvent) SessionEvent {
	var opCopy *SurfaceOp
	if ev.SurfaceOp != nil {
		cp := *ev.SurfaceOp
		opCopy = &cp
	}
	return SessionEvent{
		Seq:             ev.Seq,
		Type:            ev.Type,
		Data:            cloneMap(ev.Data),
		SurfaceOp:       opCopy,
		SourceEventSeqs: slices.Clone(ev.SourceEventSeqs),
	}
}

func validateSourceEventSeqs(seqs []int, hasField bool, nextSeq int) (map[int]struct{}, error) {
	if !hasField {
		return nil, nil
	}
	if len(seqs) == 0 {
		return nil, errors.New("sourceEventSeqs must not be empty when provided")
	}
	seen := make(map[int]struct{}, len(seqs))
	for _, seq := range seqs {
		if seq < 0 || seq >= nextSeq {
			return nil, fmt.Errorf("sourceEventSeqs entry %d must reference an earlier event in [0, %d)", seq, nextSeq)
		}
		if _, dup := seen[seq]; dup {
			return nil, fmt.Errorf("sourceEventSeqs contains duplicate seq %d", seq)
		}
		seen[seq] = struct{}{}
	}
	return seen, nil
}

type surfacePlan struct {
	nextNodes      []int
	bumpGeneration bool
}

type Surface struct {
	nodes             []int
	contentGeneration int
}

func (sf *Surface) plan(ev SessionEvent, hasSourceField bool, log []SessionEvent) (surfacePlan, error) {
	sourceSet, err := validateSourceEventSeqs(ev.SourceEventSeqs, hasSourceField, ev.Seq)
	if err != nil {
		return surfacePlan{}, err
	}

	isMsg := isMessageType(ev.Type)
	if isMsg && ev.SurfaceOp == nil {
		return surfacePlan{}, fmt.Errorf("message event %q requires explicit surfaceOp", ev.Type)
	}
	if !isMsg && ev.SurfaceOp != nil {
		return surfacePlan{}, fmt.Errorf("non-message event %q must not declare surfaceOp", ev.Type)
	}
	if ev.SurfaceOp == nil {
		return surfacePlan{nextNodes: slices.Clone(sf.nodes)}, nil
	}
	if ev.SurfaceOp.Kind == OpAppend {
		next := append(slices.Clone(sf.nodes), ev.Seq)
		return surfacePlan{nextNodes: next}, nil
	}
	if ev.SurfaceOp.Kind != OpReplace {
		return surfacePlan{}, fmt.Errorf("unknown surfaceOp kind %q", ev.SurfaceOp.Kind)
	}

	startIdx := slices.Index(sf.nodes, ev.SurfaceOp.StartSeq)
	endIdx := slices.Index(sf.nodes, ev.SurfaceOp.EndSeq)
	if startIdx < 0 || endIdx < 0 || startIdx > endIdx {
		return surfacePlan{}, fmt.Errorf("invalid replace range [%d..%d]", ev.SurfaceOp.StartSeq, ev.SurfaceOp.EndSeq)
	}
	shadowed := sf.nodes[startIdx : endIdx+1]
	// Protect node 0 system prompt: only a single-node system/message rewrite may replace it.
	if startIdx == 0 && len(sf.nodes) > 0 && log[sf.nodes[0]].Type == EventSystemMessage {
		if ev.Type != EventSystemMessage || len(shadowed) != 1 {
			return surfacePlan{}, errors.New("node 0 system/message may be rewritten only by a system/message over that node alone")
		}
	}
	if sourceSet == nil {
		return surfacePlan{}, errors.New("replace requires sourceEventSeqs covering every shadowed node")
	}
	for _, seq := range shadowed {
		if _, ok := sourceSet[seq]; !ok {
			return surfacePlan{}, fmt.Errorf("replace must cite shadowed seq %d in sourceEventSeqs", seq)
		}
	}

	next := slices.Replace(slices.Clone(sf.nodes), startIdx, endIdx+1, ev.Seq)
	return surfacePlan{nextNodes: next, bumpGeneration: true}, nil
}

func (sf *Surface) apply(p surfacePlan) {
	sf.nodes = p.nextNodes
	if p.bumpGeneration {
		sf.contentGeneration++
	}
}

type Session struct {
	mu      sync.RWMutex
	log     []SessionEvent
	surface Surface
}

func NewSession() *Session { return &Session{} }

func (s *Session) Append(typ EventType, data map[string]any, opt AppendOption) (SessionEvent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var opCopy *SurfaceOp
	if opt.SurfaceOp != nil {
		cp := *opt.SurfaceOp
		opCopy = &cp
	}
	hasSource := opt.SourceEventSeqs != nil
	ev := SessionEvent{
		Seq:             len(s.log),
		Type:            typ,
		Data:            cloneMap(data),
		SurfaceOp:       opCopy,
		SourceEventSeqs: slices.Clone(opt.SourceEventSeqs),
	}

	// Phase 1: validate before mutating log or surface.
	plan, err := s.surface.plan(ev, hasSource, s.log)
	if err != nil {
		return SessionEvent{}, err
	}
	// Phase 2: commit atomically under lock.
	s.log = append(s.log, ev)
	s.surface.apply(plan)
	return cloneEvent(ev), nil
}

func (s *Session) ActiveNodes() []int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Clone(s.surface.nodes)
}

func (s *Session) ContentGeneration() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.surface.contentGeneration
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
	out := make([]ChatMessage, 0, len(s.surface.nodes))
	for _, seq := range s.surface.nodes {
		ev := s.log[seq]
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
	if _, err := s.Append(EventUserMessage, map[string]any{"content": userText}, AppendOption{SurfaceOp: &SurfaceOp{Kind: OpAppend}}); err != nil {
		return "", err
	}
	if _, err := s.Append(EventTurnStart, map[string]any{}, AppendOption{}); err != nil {
		return "", err
	}
	for {
		reply, err := model(ctx, s.DeriveMessages())
		if err != nil {
			_, _ = s.Append(EventTurnEnd, map[string]any{"reason": "error", "error": err.Error()}, AppendOption{})
			return "", err
		}
		if _, err := s.Append(EventAssistantMessage, map[string]any{
			"content":   reply.Content,
			"toolCalls": cloneToolCalls(reply.ToolCalls),
		}, AppendOption{SurfaceOp: &SurfaceOp{Kind: OpAppend}}); err != nil {
			return "", err
		}
		if len(reply.ToolCalls) == 0 {
			_, _ = s.Append(EventTurnEnd, map[string]any{"reason": "completed"}, AppendOption{})
			return reply.Content, nil
		}
		for _, call := range reply.ToolCalls {
			callEv, err := s.Append(EventToolCall, map[string]any{
				"callId":    call.ID,
				"name":      call.Name,
				"arguments": cloneMap(call.Arguments),
			}, AppendOption{})
			if err != nil {
				return "", err
			}
			fn, ok := tools[call.Name]
			if !ok {
				_, _ = s.Append(EventToolResult, map[string]any{
					"toolCallId": call.ID,
					"content":    fmt.Sprintf("unknown tool: %s", call.Name),
					"isError":    true,
				}, AppendOption{SurfaceOp: &SurfaceOp{Kind: OpAppend}, SourceEventSeqs: []int{callEv.Seq}})
				continue
			}
			out, execErr := fn(ctx, cloneMap(call.Arguments))
			if execErr != nil {
				_, _ = s.Append(EventToolResult, map[string]any{
					"toolCallId": call.ID,
					"content":    execErr.Error(),
					"isError":    true,
				}, AppendOption{SurfaceOp: &SurfaceOp{Kind: OpAppend}, SourceEventSeqs: []int{callEv.Seq}})
				continue
			}
			_, _ = s.Append(EventToolResult, map[string]any{
				"toolCallId": call.ID,
				"content":    out,
				"isError":    false,
			}, AppendOption{SurfaceOp: &SurfaceOp{Kind: OpAppend}, SourceEventSeqs: []int{callEv.Seq}})
		}
	}
}

func asString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}
