// Step 04: Cumulative over Step 03 — preserves atomic Surface + RequestBuilder + immutable log,
// adds Session-bound ApprovalService, full 4-kind PreToolDecision pipeline, bounded concurrency +
// exclusive barriers, incremental model-order commit, and ToolCallRecovery.
package step04

import (
	"context"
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
	EventApprovalAsked    EventType = "approval/asked"
	EventApprovalDecided  EventType = "approval/decided"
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

const (
	ErrApprovalRejected    = "APPROVAL_REJECTED"
	ErrApprovalCancelled   = "APPROVAL_CANCELLED"
	ErrApprovalUnavailable = "APPROVAL_UNAVAILABLE"
	ErrPolicyDenied        = "POLICY_DENIED"
	ErrToolCancelled       = "TOOL_CANCELLED"
	ErrToolExecutionError  = "TOOL_EXECUTION_ERROR"
	ErrToolOutcomeUnknown  = "TOOL_OUTCOME_UNKNOWN"
	ErrToolNotStarted      = "TOOL_NOT_STARTED"
)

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
	mu           sync.RWMutex
	log          []SessionEvent
	surface      Surface
	derived      []ChatMessage
	derivedGen   int
	derivedCount int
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
	plan, err := s.surface.plan(ev, hasSource, s.log)
	if err != nil {
		return SessionEvent{}, err
	}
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
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.derivedGen != s.surface.contentGeneration || s.derivedCount > len(s.surface.nodes) {
		s.derived = s.derived[:0]
		s.derivedGen = s.surface.contentGeneration
		s.derivedCount = 0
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

// ── Session-bound ApprovalService ──

type ApprovalOutcome string

const (
	ApprovalAllowedOnce ApprovalOutcome = "allowed-once"
	ApprovalRejected    ApprovalOutcome = "rejected"
	ApprovalCancelled   ApprovalOutcome = "cancelled"
	ApprovalUnavailable ApprovalOutcome = "unavailable"
)

type ApprovalRequest struct {
	ID       string
	CallID   string
	ToolName string
	Reason   string
}

// ApprovalAnswerer MUST honor ctx.Done() and return promptly on cancellation.
type ApprovalAnswerer func(ctx context.Context, req ApprovalRequest) ApprovalOutcome

type ApprovalService struct {
	session    *Session
	answerer   ApprovalAnswerer
	mu         sync.Mutex
	turnOpen   bool
	turnCtx    context.Context
	turnCancel context.CancelFunc
	nextID     int
	wg         sync.WaitGroup
}

func NewApprovalService(session *Session, answerer ApprovalAnswerer) *ApprovalService {
	return &ApprovalService{session: session, answerer: answerer}
}

func (a *ApprovalService) Session() *Session { return a.session }

func (a *ApprovalService) BeginTurn() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.turnOpen {
		return errors.New("turn is already open")
	}
	a.turnOpen = true
	a.turnCtx, a.turnCancel = context.WithCancel(context.Background())
	_, err := a.session.Append(EventTurnStart, map[string]any{}, AppendOption{})
	return err
}

// EndTurn cancels pending approvals and waits for their approval/decided events before writing turn/end.
func (a *ApprovalService) EndTurn(reason string) error {
	a.mu.Lock()
	if !a.turnOpen {
		a.mu.Unlock()
		return errors.New("no open turn to end")
	}
	cancel := a.turnCancel
	a.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	a.wg.Wait()

	a.mu.Lock()
	a.turnOpen = false
	a.turnCtx = nil
	a.turnCancel = nil
	a.mu.Unlock()

	if reason == "" {
		reason = "completed"
	}
	_, err := a.session.Append(EventTurnEnd, map[string]any{"reason": reason}, AppendOption{})
	return err
}

func (a *ApprovalService) Request(ctx context.Context, callID, toolName, reason string) (ApprovalOutcome, error) {
	a.mu.Lock()
	if !a.turnOpen || a.turnCtx == nil {
		a.mu.Unlock()
		return ApprovalUnavailable, errors.New("approval requested outside an active turn")
	}
	a.nextID++
	id := fmt.Sprintf("apr_%d", a.nextID)
	turnCtx := a.turnCtx
	a.wg.Add(1)
	a.mu.Unlock()
	defer a.wg.Done()

	if _, err := a.session.Append(EventApprovalAsked, map[string]any{
		"id":       id,
		"callId":   callID,
		"toolName": toolName,
		"reason":   reason,
	}, AppendOption{}); err != nil {
		return ApprovalUnavailable, err
	}

	reqCtx, cancel := context.WithCancel(ctx)
	stopTurnLink := context.AfterFunc(turnCtx, cancel)
	defer func() {
		stopTurnLink()
		cancel()
	}()

	outcome := ApprovalUnavailable
	if reqCtx.Err() != nil {
		outcome = ApprovalCancelled
	} else if a.answerer != nil {
		outcome = a.answerer(reqCtx, ApprovalRequest{
			ID:       id,
			CallID:   callID,
			ToolName: toolName,
			Reason:   reason,
		})
		if reqCtx.Err() != nil {
			outcome = ApprovalCancelled
		}
	}

	_, err := a.session.Append(EventApprovalDecided, map[string]any{
		"id":      id,
		"callId":  callID,
		"outcome": string(outcome),
	}, AppendOption{})
	return outcome, err
}

// ── Tool Pipeline (4-kind PreToolDecision, bounded concurrency + exclusive barriers, incremental commit) ──

type PreToolDecision struct {
	Kind   string // "allow" | "deny" | "cancel" | "ask"
	Reason string
}

type ToolDefinition struct {
	Name            string
	ConcurrencySafe bool
	Execute         func(ctx context.Context, args map[string]any) (string, error)
}

type PreExecuteFunc func(ctx context.Context, call ToolCall) (PreToolDecision, error)

func approvalErrorCode(outcome ApprovalOutcome) string {
	switch outcome {
	case ApprovalRejected:
		return ErrApprovalRejected
	case ApprovalCancelled:
		return ErrApprovalCancelled
	default:
		return ErrApprovalUnavailable
	}
}

type slotResult struct {
	index     int
	callSeq   int
	content   string
	isError   bool
	errorCode string
}

func ExecuteBatch(
	ctx context.Context,
	s *Session,
	calls []ToolCall,
	tools map[string]*ToolDefinition,
	approval *ApprovalService,
	preExecute PreExecuteFunc,
	maxParallel int,
) error {
	if approval == nil || approval.Session() != s {
		return errors.New("approval service is bound to a different session")
	}
	if maxParallel < 1 {
		return fmt.Errorf("maxParallel must be >= 1, got %d", maxParallel)
	}

	// Partition calls into contiguous parallel groups and exclusive barriers.
	type execGroup struct {
		parallel bool
		items    []ToolCall
	}
	var groups []execGroup
	for _, c := range calls {
		def := tools[c.Name]
		safe := def != nil && def.ConcurrencySafe
		if safe && len(groups) > 0 && groups[len(groups)-1].parallel {
			groups[len(groups)-1].items = append(groups[len(groups)-1].items, c)
		} else {
			groups = append(groups, execGroup{parallel: safe, items: []ToolCall{c}})
		}
	}

	for _, group := range groups {
		limit := 1
		if group.parallel {
			limit = maxParallel
		}

		type preparedItem struct {
			index      int
			call       ToolCall
			callSeq    int
			loggedArgs map[string]any
			tool       *ToolDefinition
			settled    *slotResult
		}

		prepared := make([]preparedItem, len(group.items))
		for i, call := range group.items {
			loggedArgs := cloneMap(call.Arguments)
			callEv, err := s.Append(EventToolCall, map[string]any{
				"callId":    call.ID,
				"name":      call.Name,
				"arguments": cloneMap(loggedArgs),
			}, AppendOption{})
			if err != nil {
				return err
			}

			def := tools[call.Name]
			if def == nil {
				prepared[i] = preparedItem{
					index: i, call: call, callSeq: callEv.Seq, loggedArgs: loggedArgs,
					settled: &slotResult{
						index: i, callSeq: callEv.Seq,
						content: fmt.Sprintf("unknown tool: %s", call.Name), isError: true, errorCode: ErrToolExecutionError,
					},
				}
				continue
			}

			if ctx.Err() != nil {
				prepared[i] = preparedItem{
					index: i, call: call, callSeq: callEv.Seq, loggedArgs: loggedArgs,
					settled: &slotResult{
						index: i, callSeq: callEv.Seq,
						content: "cancelled before prepare", isError: true, errorCode: ErrToolCancelled,
					},
				}
				continue
			}

			// Pass a defensive clone so preExecute cannot mutate loggedArgs.
			dec, prepErr := safePreExecute(ctx, preExecute, ToolCall{
				ID: call.ID, Name: call.Name, Arguments: cloneMap(loggedArgs),
			})
			if prepErr != nil {
				prepared[i] = preparedItem{
					index: i, call: call, callSeq: callEv.Seq, loggedArgs: loggedArgs,
					settled: &slotResult{
						index: i, callSeq: callEv.Seq,
						content: "pre-execute failed: " + prepErr.Error(), isError: true, errorCode: ErrPolicyDenied,
					},
				}
				continue
			}
			if ctx.Err() != nil {
				prepared[i] = preparedItem{
					index: i, call: call, callSeq: callEv.Seq, loggedArgs: loggedArgs,
					settled: &slotResult{
						index: i, callSeq: callEv.Seq,
						content: "cancelled during prepare", isError: true, errorCode: ErrToolCancelled,
					},
				}
				continue
			}

			switch dec.Kind {
			case "allow":
				prepared[i] = preparedItem{index: i, call: call, callSeq: callEv.Seq, loggedArgs: loggedArgs, tool: def}
			case "cancel":
				reason := dec.Reason
				if reason == "" {
					reason = "cancelled by policy"
				}
				prepared[i] = preparedItem{
					index: i, call: call, callSeq: callEv.Seq, loggedArgs: loggedArgs,
					settled: &slotResult{
						index: i, callSeq: callEv.Seq,
						content: reason, isError: true, errorCode: ErrToolCancelled,
					},
				}
			case "deny":
				prepared[i] = preparedItem{
					index: i, call: call, callSeq: callEv.Seq, loggedArgs: loggedArgs,
					settled: &slotResult{
						index: i, callSeq: callEv.Seq,
						content: dec.Reason, isError: true, errorCode: ErrPolicyDenied,
					},
				}
			case "ask":
				outcome, reqErr := approval.Request(ctx, call.ID, call.Name, dec.Reason)
				if reqErr != nil {
					prepared[i] = preparedItem{
						index: i, call: call, callSeq: callEv.Seq, loggedArgs: loggedArgs,
						settled: &slotResult{
							index: i, callSeq: callEv.Seq,
							content: reqErr.Error(), isError: true, errorCode: ErrApprovalUnavailable,
						},
					}
					continue
				}
				if outcome != ApprovalAllowedOnce {
					prepared[i] = preparedItem{
						index: i, call: call, callSeq: callEv.Seq, loggedArgs: loggedArgs,
						settled: &slotResult{
							index: i, callSeq: callEv.Seq,
							content: "approval " + string(outcome), isError: true, errorCode: approvalErrorCode(outcome),
						},
					}
					continue
				}
				if ctx.Err() != nil {
					prepared[i] = preparedItem{
						index: i, call: call, callSeq: callEv.Seq, loggedArgs: loggedArgs,
						settled: &slotResult{
							index: i, callSeq: callEv.Seq,
							content: "cancelled after approval", isError: true, errorCode: ErrToolCancelled,
						},
					}
					continue
				}
				prepared[i] = preparedItem{index: i, call: call, callSeq: callEv.Seq, loggedArgs: loggedArgs, tool: def}
			default:
				// Unknown decision fails closed.
				prepared[i] = preparedItem{
					index: i, call: call, callSeq: callEv.Seq, loggedArgs: loggedArgs,
					settled: &slotResult{
						index: i, callSeq: callEv.Seq,
						content: "unknown policy decision", isError: true, errorCode: ErrPolicyDenied,
					},
				}
			}
		}

		// Dispatch concurrently up to limit while committing completed results incrementally in model order.
		slots := make([]*slotResult, len(prepared))
		doneCh := make(chan slotResult, len(prepared))
		sem := make(chan struct{}, limit)
		var wg sync.WaitGroup

		committed := 0
		commitReady := func() {
			for committed < len(slots) && slots[committed] != nil {
				res := slots[committed]
				call := group.items[committed]
				payload := map[string]any{
					"toolCallId": call.ID,
					"content":    res.content,
					"isError":    res.isError,
				}
				if res.errorCode != "" {
					payload["errorCode"] = res.errorCode
				}
				_, _ = s.Append(EventToolResult, payload, AppendOption{
					SurfaceOp:       &SurfaceOp{Kind: OpAppend},
					SourceEventSeqs: []int{res.callSeq},
				})
				committed++
			}
		}

		inFlight := 0
		drainOne := func() {
			res := <-doneCh
			inFlight--
			cp := res
			slots[res.index] = &cp
			commitReady()
		}

		for _, item := range prepared {
			if item.settled != nil {
				slots[item.index] = item.settled
				commitReady()
				continue
			}

			// Wait for a concurrency slot (draining completed results while waiting).
			acquired := false
			for !acquired {
				if ctx.Err() != nil {
					slots[item.index] = &slotResult{
						index: item.index, callSeq: item.callSeq,
						content: "cancelled before execution", isError: true, errorCode: ErrToolCancelled,
					}
					commitReady()
					break
				}
				select {
				case sem <- struct{}{}:
					acquired = true
				case res := <-doneCh:
					inFlight--
					cp := res
					slots[res.index] = &cp
					commitReady()
				case <-ctx.Done():
					slots[item.index] = &slotResult{
						index: item.index, callSeq: item.callSeq,
						content: "cancelled before execution", isError: true, errorCode: ErrToolCancelled,
					}
					commitReady()
					acquired = false
					goto nextItem
				}
			}
			if !acquired {
				continue
			}
			if ctx.Err() != nil {
				<-sem
				slots[item.index] = &slotResult{
					index: item.index, callSeq: item.callSeq,
					content: "cancelled after acquiring slot", isError: true, errorCode: ErrToolCancelled,
				}
				commitReady()
				continue
			}

			inFlight++
			wg.Add(1)
			go func(it preparedItem) {
				defer wg.Done()
				defer func() { <-sem }()
				out, execErr := safeExecute(ctx, it.tool.Execute, cloneMap(it.loggedArgs))
				if execErr != nil {
					code := ErrToolExecutionError
					if ctx.Err() != nil {
						code = ErrToolCancelled
					}
					doneCh <- slotResult{
						index: it.index, callSeq: it.callSeq,
						content: execErr.Error(), isError: true, errorCode: code,
					}
					return
				}
				doneCh <- slotResult{
					index: it.index, callSeq: it.callSeq,
					content: out, isError: false,
				}
			}(item)
		nextItem:
		}

		for inFlight > 0 {
			drainOne()
		}
		wg.Wait()
		commitReady()
	}
	return nil
}

func safePreExecute(ctx context.Context, fn PreExecuteFunc, call ToolCall) (dec PreToolDecision, err error) {
	if fn == nil {
		return PreToolDecision{Kind: "allow"}, nil
	}
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic in preExecute: %v", r)
		}
	}()
	return fn(ctx, call)
}

func safeExecute(ctx context.Context, fn func(context.Context, map[string]any) (string, error), args map[string]any) (out string, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic in tool execute: %v", r)
		}
	}()
	return fn(ctx, args)
}

// RecoverDanglingToolCalls repairs calls interrupted by crash.
func RecoverDanglingToolCalls(s *Session) int {
	events := s.Events()
	startedSeq := map[string]int{}
	resolved := map[string]bool{}
	var declared []ToolCall

	for _, ev := range events {
		switch ev.Type {
		case EventAssistantMessage:
			if calls, ok := ev.Data["toolCalls"].([]ToolCall); ok {
				declared = append(declared, calls...)
			}
		case EventToolCall:
			startedSeq[asString(ev.Data["callId"])] = ev.Seq
		case EventToolResult:
			resolved[asString(ev.Data["toolCallId"])] = true
		}
	}

	recovered := 0
	for _, c := range declared {
		if resolved[c.ID] {
			continue
		}
		if seq, ok := startedSeq[c.ID]; ok {
			_, _ = s.Append(EventToolResult, map[string]any{
				"toolCallId": c.ID,
				"content":    "interrupted after start",
				"isError":    true,
				"errorCode":  ErrToolOutcomeUnknown,
			}, AppendOption{SurfaceOp: &SurfaceOp{Kind: OpAppend}, SourceEventSeqs: []int{seq}})
		} else {
			_, _ = s.Append(EventToolResult, map[string]any{
				"toolCallId": c.ID,
				"content":    "never started before crash",
				"isError":    true,
				"errorCode":  ErrToolNotStarted,
			}, AppendOption{SurfaceOp: &SurfaceOp{Kind: OpAppend}})
		}
		recovered++
	}
	return recovered
}

func asString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}
