// Step 03: Cumulative over Step 02 — preserves full atomic Surface.plan/apply & RWMutex,
// adds request/header (initial/resume/change/series), canonical header equality,
// generation-keyed incremental cache, defensive cloning, and assistant/attempt isolation.
package step03

import (
	"encoding/json"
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
	EventAssistantAttempt EventType = "assistant/attempt"
	EventToolCall         EventType = "tool/call"
	EventToolResult       EventType = "tool/result"
	EventTurnStart        EventType = "turn/start"
	EventTurnEnd          EventType = "turn/end"
	EventCompactionAudit  EventType = "compaction/summary"
	EventRequestHeader    EventType = "request/header"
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

type ToolSchema struct {
	Name   string
	Schema map[string]any
}

type RequestHeader struct {
	Model     string
	MaxTokens int
	Tools     []ToolSchema
}

func (h RequestHeader) Clone() RequestHeader {
	tools := make([]ToolSchema, len(h.Tools))
	for i, ts := range h.Tools {
		tools[i] = ToolSchema{Name: ts.Name, Schema: cloneMap(ts.Schema)}
	}
	return RequestHeader{Model: h.Model, MaxTokens: h.MaxTokens, Tools: tools}
}

func (h RequestHeader) Equal(other RequestHeader) bool {
	if h.Model != other.Model || h.MaxTokens != other.MaxTokens || len(h.Tools) != len(other.Tools) {
		return false
	}
	for i := range h.Tools {
		if h.Tools[i].Name != other.Tools[i].Name {
			return false
		}
		// encoding/json sorts map keys canonically.
		a, _ := json.Marshal(h.Tools[i].Schema)
		b, _ := json.Marshal(other.Tools[i].Schema)
		if string(a) != string(b) {
			return false
		}
	}
	return true
}

type ModelRequest struct {
	Header   RequestHeader
	Messages []ChatMessage
}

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
	case RequestHeader:
		return x.Clone()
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

func cloneMessages(msgs []ChatMessage) []ChatMessage {
	out := make([]ChatMessage, len(msgs))
	for i, m := range msgs {
		out[i] = ChatMessage{
			Role:       m.Role,
			Content:    m.Content,
			ToolCalls:  cloneToolCalls(m.ToolCalls),
			ToolCallID: m.ToolCallID,
			IsError:    m.IsError,
		}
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
		return surfacePlan{nextNodes: append(slices.Clone(sf.nodes), ev.Seq)}, nil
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

	derived        []ChatMessage
	derivedGen     int
	derivedCount   int
	deriveRebuilds int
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
	// Phase 1: validate atomically before mutating log or surface.
	plan, err := s.surface.plan(ev, hasSource, s.log)
	if err != nil {
		return SessionEvent{}, err
	}
	// Phase 2: commit atomically.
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

func (s *Session) DeriveRebuilds() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.deriveRebuilds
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
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.derivedGen != s.surface.contentGeneration || s.derivedCount > len(s.surface.nodes) {
		s.derived = s.derived[:0]
		s.derivedGen = s.surface.contentGeneration
		s.derivedCount = 0
		s.deriveRebuilds++
	}
	for s.derivedCount < len(s.surface.nodes) {
		ev := s.log[s.surface.nodes[s.derivedCount]]
		s.derived = append(s.derived, project(ev))
		s.derivedCount++
	}
	return cloneMessages(s.derived)
}

func project(ev SessionEvent) ChatMessage {
	switch ev.Type {
	case EventSystemMessage:
		return ChatMessage{Role: "system", Content: asString(ev.Data["content"])}
	case EventUserMessage:
		return ChatMessage{Role: "user", Content: asString(ev.Data["content"])}
	case EventAssistantMessage:
		calls, _ := ev.Data["toolCalls"].([]ToolCall)
		return ChatMessage{Role: "assistant", Content: asString(ev.Data["content"]), ToolCalls: cloneToolCalls(calls)}
	default:
		isErr, _ := ev.Data["isError"].(bool)
		return ChatMessage{
			Role:       "tool",
			Content:    asString(ev.Data["content"]),
			ToolCallID: asString(ev.Data["toolCallId"]),
			IsError:    isErr,
		}
	}
}

type RequestBuilder struct {
	hasLastHeader bool
	lastHeader    RequestHeader
	hasReqGen     bool
	reqGen        int
}

func (b *RequestBuilder) Build(s *Session, raw RequestHeader) (ModelRequest, error) {
	header := raw.Clone()
	gen := s.ContentGeneration()
	hadPrior := false
	for _, ev := range s.Events() {
		if ev.Type == EventRequestHeader {
			hadPrior = true
			break
		}
	}
	startsSeries := b.hasReqGen && b.reqGen != gen

	var reason string
	switch {
	case !b.hasLastHeader:
		if hadPrior {
			reason = "resume"
		} else {
			reason = "initial"
		}
	case startsSeries:
		reason = "series"
	case !b.lastHeader.Equal(header):
		reason = "change"
	}

	if reason != "" {
		payload := map[string]any{"reason": reason, "header": header.Clone()}
		if reason == "series" {
			payload["startsSeries"] = true
		}
		if _, err := s.Append(EventRequestHeader, payload, AppendOption{}); err != nil {
			return ModelRequest{}, err
		}
		b.lastHeader = header.Clone()
		b.hasLastHeader = true
	}
	b.reqGen = gen
	b.hasReqGen = true

	return ModelRequest{Header: header.Clone(), Messages: s.DeriveMessages()}, nil
}

func asString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}
