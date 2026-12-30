// Step 05: Cumulative full Mini-Harness — combines Steps 01–04 (atomic Surface, RequestBuilder,
// Session-bound Approval, bounded/exclusive tool pipeline, ToolCallRecovery) with
// ToolStep pointer-identity snapshots and event-folded DurableInbox (next-step priority,
// ReturnClaims, RestoreInterrupted deduplication, and Fork isolation).
package step05

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"sync"

	step04 "mini-harness/step-04-tool-recovery"
)

// ── 1. ToolRegistry & ToolStep: per-step snapshot with live pointer-identity check ──

type ToolRegistry struct {
	mu   sync.RWMutex
	live map[string]*step04.ToolDefinition
}

func NewToolRegistry() *ToolRegistry {
	return &ToolRegistry{live: make(map[string]*step04.ToolDefinition)}
}

func (r *ToolRegistry) Register(def *step04.ToolDefinition) func() {
	r.mu.Lock()
	r.live[def.Name] = def
	r.mu.Unlock()
	return func() {
		r.mu.Lock()
		if r.live[def.Name] == def {
			delete(r.live, def.Name)
		}
		r.mu.Unlock()
	}
}

func (r *ToolRegistry) Get(name string) *step04.ToolDefinition {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.live[name]
}

type ToolStep struct {
	entries  map[string]*step04.ToolDefinition
	registry *ToolRegistry
}

func CaptureToolStep(r *ToolRegistry) *ToolStep {
	r.mu.RLock()
	snap := make(map[string]*step04.ToolDefinition, len(r.live))
	for k, v := range r.live {
		snap[k] = v
	}
	r.mu.RUnlock()
	return &ToolStep{entries: snap, registry: r}
}

// Resolve returns the tool iff it was captured in this step AND is still the exact same live pointer.
func (ts *ToolStep) Resolve(name string) *step04.ToolDefinition {
	entry, ok := ts.entries[name]
	if !ok {
		return nil
	}
	if ts.registry.Get(name) != entry {
		return nil
	}
	return entry
}

func (ts *ToolStep) CallableNames() []string {
	var out []string
	for name, entry := range ts.entries {
		if ts.registry.Get(name) == entry {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

func (ts *ToolStep) LiveToolMap() map[string]*step04.ToolDefinition {
	m := make(map[string]*step04.ToolDefinition, len(ts.entries))
	for name := range ts.entries {
		if def := ts.Resolve(name); def != nil {
			m[name] = def
		}
	}
	return m
}

// ── 2. Event-folded DurableInbox ──

type InboxQueue string

const (
	QueueNextTurn InboxQueue = "next-turn"
	QueueNextStep InboxQueue = "next-step"
)

type InboxMessage struct {
	ReceiptID string
	Text      string
	Queue     InboxQueue
}

type InboxEvent struct {
	Type       string
	Queue      InboxQueue
	Remove     []string
	Insert     []InboxMessage
	ReceiptIDs []string
	SeedQueues map[InboxQueue][]InboxMessage
}

type InboxProjection struct {
	Queues      map[InboxQueue][]InboxMessage
	Pending     []InboxMessage
	Interrupted []InboxMessage
}

func FoldInbox(events []InboxEvent) InboxProjection {
	proj := InboxProjection{
		Queues: map[InboxQueue][]InboxMessage{
			QueueNextTurn: {},
			QueueNextStep: {},
		},
	}

	for _, ev := range events {
		switch ev.Type {
		case "session/end-seed":
			// Fork inherits queues only; clears in-flight pending & interrupted slots.
			proj.Queues = map[InboxQueue][]InboxMessage{
				QueueNextTurn: slices.Clone(ev.SeedQueues[QueueNextTurn]),
				QueueNextStep: slices.Clone(ev.SeedQueues[QueueNextStep]),
			}
			proj.Pending = nil
			proj.Interrupted = nil
		case "agent/inbox/spliced":
			rem := make(map[string]bool, len(ev.Remove))
			for _, id := range ev.Remove {
				rem[id] = true
			}
			var kept []InboxMessage
			existing := make(map[string]bool)
			for _, m := range proj.Queues[ev.Queue] {
				if !rem[m.ReceiptID] {
					kept = append(kept, m)
					existing[m.ReceiptID] = true
				}
			}
			for _, m := range ev.Insert {
				if !existing[m.ReceiptID] {
					kept = append(kept, m)
					existing[m.ReceiptID] = true
				}
			}
			proj.Queues[ev.Queue] = kept
		case "agent/inbox/claimed":
			ids := make(map[string]bool, len(ev.ReceiptIDs))
			for _, id := range ev.ReceiptIDs {
				ids[id] = true
			}
			for _, q := range []InboxQueue{QueueNextStep, QueueNextTurn} {
				var stay []InboxMessage
				for _, m := range proj.Queues[q] {
					if ids[m.ReceiptID] {
						proj.Pending = append(proj.Pending, m)
					} else {
						stay = append(stay, m)
					}
				}
				proj.Queues[q] = stay
			}
		case "agent/inbox/returned":
			ids := make(map[string]bool, len(ev.ReceiptIDs))
			for _, id := range ev.ReceiptIDs {
				ids[id] = true
			}
			var keepPending []InboxMessage
			var returned []InboxMessage
			for _, m := range proj.Pending {
				if ids[m.ReceiptID] {
					returned = append(returned, m)
				} else {
					keepPending = append(keepPending, m)
				}
			}
			proj.Pending = keepPending
			for _, q := range []InboxQueue{QueueNextStep, QueueNextTurn} {
				var qRet []InboxMessage
				for _, m := range returned {
					if m.Queue == q {
						qRet = append(qRet, m)
					}
				}
				if len(qRet) > 0 {
					proj.Queues[q] = append(qRet, proj.Queues[q]...)
				}
			}
		case "agent/inbox/consumed":
			ids := make(map[string]bool, len(ev.ReceiptIDs))
			for _, id := range ev.ReceiptIDs {
				ids[id] = true
			}
			var keep []InboxMessage
			for _, m := range proj.Pending {
				if !ids[m.ReceiptID] {
					keep = append(keep, m)
				}
			}
			proj.Pending = keep
		case "agent/inbox/interrupted":
			proj.Interrupted = append(proj.Interrupted, proj.Pending...)
			proj.Pending = nil
		case "agent/inbox/restored":
			existing := make(map[string]bool)
			for _, m := range proj.Queues[QueueNextStep] {
				existing[m.ReceiptID] = true
			}
			for _, m := range proj.Queues[QueueNextTurn] {
				existing[m.ReceiptID] = true
			}
			for _, m := range proj.Pending {
				existing[m.ReceiptID] = true
			}
			for _, q := range []InboxQueue{QueueNextStep, QueueNextTurn} {
				var toRestore []InboxMessage
				for _, m := range proj.Interrupted {
					if m.Queue == q && !existing[m.ReceiptID] {
						toRestore = append(toRestore, m)
						existing[m.ReceiptID] = true
					}
				}
				if len(toRestore) > 0 {
					proj.Queues[q] = append(toRestore, proj.Queues[q]...)
				}
			}
			proj.Interrupted = nil
		}
	}
	return proj
}

type DurableInbox struct {
	mu  sync.Mutex
	log []InboxEvent
	seq int
}

func NewDurableInbox() *DurableInbox { return &DurableInbox{} }

func (in *DurableInbox) Submit(mode, text string, aborting bool) string {
	in.mu.Lock()
	defer in.mu.Unlock()
	in.seq++
	id := fmt.Sprintf("rcpt_%d", in.seq)
	q := QueueNextStep
	if mode == "followup" || (mode == "steer" && aborting) {
		q = QueueNextTurn
	}
	in.log = append(in.log, InboxEvent{
		Type:   "agent/inbox/spliced",
		Queue:  q,
		Insert: []InboxMessage{{ReceiptID: id, Text: text, Queue: q}},
	})
	return id
}

// Claim matches production inbox.ts: Claim(QueueNextTurn) drains all next-step items first,
// then pops at most one next-turn item.
func (in *DurableInbox) Claim(kind InboxQueue) []InboxMessage {
	in.mu.Lock()
	defer in.mu.Unlock()
	state := FoldInbox(in.log)
	var picked []InboxMessage
	if kind == QueueNextStep {
		picked = slices.Clone(state.Queues[QueueNextStep])
	} else {
		picked = append(picked, state.Queues[QueueNextStep]...)
		if len(state.Queues[QueueNextTurn]) > 0 {
			picked = append(picked, state.Queues[QueueNextTurn][0])
		}
	}
	if len(picked) > 0 {
		ids := make([]string, len(picked))
		for i, m := range picked {
			ids[i] = m.ReceiptID
		}
		in.log = append(in.log, InboxEvent{Type: "agent/inbox/claimed", ReceiptIDs: ids})
	}
	return picked
}

func (in *DurableInbox) ReturnClaims(ids []string) {
	if len(ids) == 0 {
		return
	}
	in.mu.Lock()
	defer in.mu.Unlock()
	in.log = append(in.log, InboxEvent{Type: "agent/inbox/returned", ReceiptIDs: slices.Clone(ids)})
}

func (in *DurableInbox) Consume(ids []string) {
	if len(ids) == 0 {
		return
	}
	in.mu.Lock()
	defer in.mu.Unlock()
	in.log = append(in.log, InboxEvent{Type: "agent/inbox/consumed", ReceiptIDs: slices.Clone(ids)})
}

func (in *DurableInbox) MarkInterrupted() {
	in.mu.Lock()
	defer in.mu.Unlock()
	in.log = append(in.log, InboxEvent{Type: "agent/inbox/interrupted"})
}

func (in *DurableInbox) RestoreInterrupted() []InboxMessage {
	in.mu.Lock()
	defer in.mu.Unlock()
	before := FoldInbox(in.log).Interrupted
	if len(before) == 0 {
		return nil
	}
	in.log = append(in.log, InboxEvent{Type: "agent/inbox/restored"})
	return slices.Clone(before)
}

func (in *DurableInbox) Fork() *DurableInbox {
	in.mu.Lock()
	snap := FoldInbox(in.log)
	in.mu.Unlock()
	child := NewDurableInbox()
	child.log = append(child.log, InboxEvent{
		Type: "session/end-seed",
		SeedQueues: map[InboxQueue][]InboxMessage{
			QueueNextTurn: slices.Clone(snap.Queues[QueueNextTurn]),
			QueueNextStep: slices.Clone(snap.Queues[QueueNextStep]),
		},
	})
	return child
}

func (in *DurableInbox) Projection() InboxProjection {
	in.mu.Lock()
	defer in.mu.Unlock()
	return FoldInbox(in.log)
}

// ── 3. Cumulative end-to-end Turn driver uniting Steps 01–05 ──

type ModelReply struct {
	Content   string
	ToolCalls []step04.ToolCall
}

type RunTurnConfig struct {
	Session     *step04.Session
	Builder     *step04.RequestBuilder
	Registry    *ToolRegistry
	Inbox       *DurableInbox
	Approval    *step04.ApprovalService
	PreExecute  step04.PreExecuteFunc
	ModelName   string
	MaxTokens   int
	MaxParallel int
	Model       func(ctx context.Context, req step04.ModelRequest, step *ToolStep) (ModelReply, error)
}

func RunMiniHarnessTurn(ctx context.Context, cfg RunTurnConfig) (string, bool, error) {
	turnMsgs := cfg.Inbox.Claim(QueueNextTurn)
	if len(turnMsgs) == 0 {
		return "", false, nil
	}
	ids := make([]string, len(turnMsgs))
	for i, m := range turnMsgs {
		ids[i] = m.ReceiptID
	}
	if ctx.Err() != nil {
		cfg.Inbox.ReturnClaims(ids)
		return "", false, ctx.Err()
	}
	for _, m := range turnMsgs {
		if _, err := cfg.Session.Append(step04.EventUserMessage, map[string]any{"content": m.Text}, step04.AppendOption{
			SurfaceOp: &step04.SurfaceOp{Kind: step04.OpAppend},
		}); err != nil {
			return "", false, err
		}
	}
	cfg.Inbox.Consume(ids)

	if err := cfg.Approval.BeginTurn(); err != nil {
		return "", false, err
	}
	for {
		stepInjects := cfg.Inbox.Claim(QueueNextStep)
		if len(stepInjects) > 0 {
			injIDs := make([]string, len(stepInjects))
			for i, m := range stepInjects {
				injIDs[i] = m.ReceiptID
				_, _ = cfg.Session.Append(step04.EventUserMessage, map[string]any{"content": m.Text}, step04.AppendOption{
					SurfaceOp: &step04.SurfaceOp{Kind: step04.OpAppend},
				})
			}
			cfg.Inbox.Consume(injIDs)
		}

		toolStep := CaptureToolStep(cfg.Registry)
		var toolSchemas []step04.ToolSchema
		for _, name := range toolStep.CallableNames() {
			toolSchemas = append(toolSchemas, step04.ToolSchema{Name: name})
		}
		req, err := cfg.Builder.Build(cfg.Session, step04.RequestHeader{
			Model:     cfg.ModelName,
			MaxTokens: cfg.MaxTokens,
			Tools:     toolSchemas,
		})
		if err != nil {
			_ = cfg.Approval.EndTurn("error")
			return "", true, err
		}

		reply, err := cfg.Model(ctx, req, toolStep)
		if err != nil {
			_ = cfg.Approval.EndTurn("error")
			return "", true, err
		}
		_, _ = cfg.Session.Append(step04.EventAssistantMessage, map[string]any{
			"content":   reply.Content,
			"toolCalls": reply.ToolCalls,
		}, step04.AppendOption{SurfaceOp: &step04.SurfaceOp{Kind: step04.OpAppend}})

		if len(reply.ToolCalls) == 0 {
			_ = cfg.Approval.EndTurn("completed")
			return reply.Content, true, nil
		}

		if err := step04.ExecuteBatch(
			ctx, cfg.Session, reply.ToolCalls, toolStep.LiveToolMap(), cfg.Approval, cfg.PreExecute, cfg.MaxParallel,
		); err != nil {
			_ = cfg.Approval.EndTurn("error")
			return "", true, err
		}
	}
}
