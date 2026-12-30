package step05

import (
	"context"
	"slices"
	"testing"

	step04 "mini-harness/step-04-tool-recovery"
)

func TestStep05ToolStepSnapshot(t *testing.T) {
	reg := NewToolRegistry()
	readV1 := &step04.ToolDefinition{Name: "read_file", ConcurrencySafe: true, Execute: func(context.Context, map[string]any) (string, error) { return "v1", nil }}
	search := &step04.ToolDefinition{Name: "search", ConcurrencySafe: true, Execute: func(context.Context, map[string]any) (string, error) { return "ok", nil }}
	reg.Register(readV1)
	disposeSearch := reg.Register(search)

	step1 := CaptureToolStep(reg)
	if !slices.Equal(step1.CallableNames(), []string{"read_file", "search"}) {
		t.Fatalf("unexpected step1 tools: %v", step1.CallableNames())
	}

	// Mid-step: remove search, replace read_file with new pointer, add deploy.
	disposeSearch()
	readV2 := &step04.ToolDefinition{Name: "read_file", ConcurrencySafe: true, Execute: func(context.Context, map[string]any) (string, error) { return "v2", nil }}
	reg.Register(readV2)
	reg.Register(&step04.ToolDefinition{Name: "deploy", ConcurrencySafe: false, Execute: func(context.Context, map[string]any) (string, error) { return "deployed", nil }})

	if step1.Resolve("search") != nil || step1.Resolve("read_file") != nil || step1.Resolve("deploy") != nil {
		t.Fatal("step1 must block removed, replaced, and newly-added tools")
	}
	if len(step1.CallableNames()) != 0 {
		t.Fatalf("expected 0 callable in step1, got %v", step1.CallableNames())
	}

	step2 := CaptureToolStep(reg)
	if !slices.Equal(step2.CallableNames(), []string{"deploy", "read_file"}) || step2.Resolve("read_file") != readV2 {
		t.Fatalf("unexpected step2 tools: %v", step2.CallableNames())
	}
}

func TestStep05DurableInboxClaimOrderReturnRestoreAndFork(t *testing.T) {
	in := NewDurableInbox()
	rInject := in.Submit("inject", "urgent note", false)
	rFollow1 := in.Submit("followup", "first", false)
	rFollow2 := in.Submit("followup", "second", false)
	in.Submit("steer", "after abort", true) // routed to next-turn

	// Claim(next-turn) MUST drain all next-step items BEFORE popping one next-turn item.
	claimed := in.Claim(QueueNextTurn)
	if len(claimed) != 2 || claimed[0].ReceiptID != rInject || claimed[1].ReceiptID != rFollow1 {
		t.Fatalf("expected [%s %s], got %+v", rInject, rFollow1, claimed)
	}

	// ReturnClaims puts both back at head of their queues.
	in.ReturnClaims([]string{rInject, rFollow1})
	proj := in.Projection()
	if len(proj.Queues[QueueNextStep]) != 1 || proj.Queues[QueueNextStep][0].ReceiptID != rInject {
		t.Fatalf("expected inject returned to next-step, got %+v", proj.Queues[QueueNextStep])
	}
	if proj.Queues[QueueNextTurn][0].ReceiptID != rFollow1 {
		t.Fatalf("expected follow1 returned to head of next-turn, got %+v", proj.Queues[QueueNextTurn])
	}

	// Re-claim -> interrupt -> fork clears pending/interrupted.
	_ = in.Claim(QueueNextTurn)
	in.MarkInterrupted()
	forked := in.Fork()
	fp := forked.Projection()
	if len(fp.Pending) != 0 || len(fp.Interrupted) != 0 || len(fp.Queues[QueueNextTurn]) != 2 || fp.Queues[QueueNextTurn][0].ReceiptID != rFollow2 {
		t.Fatalf("unexpected fork projection: %+v", fp)
	}

	// RestoreInterrupted restores once and is idempotent on repeat calls.
	r1 := in.RestoreInterrupted()
	if len(r1) != 2 {
		t.Fatalf("expected 2 restored, got %+v", r1)
	}
	if r2 := in.RestoreInterrupted(); len(r2) != 0 {
		t.Fatalf("second RestoreInterrupted must not duplicate, got %+v", r2)
	}
	finalClaim := in.Claim(QueueNextTurn)
	if len(finalClaim) != 2 || finalClaim[0].ReceiptID != rInject || finalClaim[1].ReceiptID != rFollow1 {
		t.Fatalf("unexpected final claim: %+v", finalClaim)
	}
}

func TestStep05CumulativeEndToEnd(t *testing.T) {
	session := step04.NewSession()
	_, _ = session.Append(step04.EventSystemMessage, map[string]any{"content": "SYS"}, step04.AppendOption{
		SurfaceOp: &step04.SurfaceOp{Kind: step04.OpAppend},
	})
	var builder step04.RequestBuilder
	reg := NewToolRegistry()
	inbox := NewDurableInbox()
	approval := step04.NewApprovalService(session, func(context.Context, step04.ApprovalRequest) step04.ApprovalOutcome {
		return step04.ApprovalAllowedOnce
	})

	reg.Register(&step04.ToolDefinition{
		Name:            "read",
		ConcurrencySafe: true,
		Execute:         func(_ context.Context, args map[string]any) (string, error) { return "content:" + args["path"].(string), nil },
	})
	reg.Register(&step04.ToolDefinition{
		Name:            "shell",
		ConcurrencySafe: false,
		Execute:         func(_ context.Context, args map[string]any) (string, error) { return "ran:" + args["cmd"].(string), nil },
	})

	inbox.Submit("followup", "Check README and run tests", false)

	stepIdx := 0
	answer, ran, err := RunMiniHarnessTurn(context.Background(), RunTurnConfig{
		Session:     session,
		Builder:     &builder,
		Registry:    reg,
		Inbox:       inbox,
		Approval:    approval,
		ModelName:   "deepseek-chat",
		MaxTokens:   4096,
		MaxParallel: 2,
		PreExecute: func(_ context.Context, call step04.ToolCall) (step04.PreToolDecision, error) {
			if call.Name == "shell" {
				return step04.PreToolDecision{Kind: "ask", Reason: "run shell"}, nil
			}
			return step04.PreToolDecision{Kind: "allow"}, nil
		},
		Model: func(_ context.Context, _ step04.ModelRequest, _ *ToolStep) (ModelReply, error) {
			stepIdx++
			if stepIdx == 1 {
				inbox.Submit("steer", "Also summarize briefly", false)
				reg.Register(&step04.ToolDefinition{
					Name: "summarize", ConcurrencySafe: true,
					Execute: func(context.Context, map[string]any) (string, error) { return "short", nil },
				})
				return ModelReply{
					ToolCalls: []step04.ToolCall{
						{ID: "c1", Name: "read", Arguments: map[string]any{"path": "README.md"}},
						{ID: "c2", Name: "shell", Arguments: map[string]any{"cmd": "echo ok"}},
					},
				}, nil
			}
			return ModelReply{Content: "All checks passed."}, nil
		},
	})
	if err != nil || !ran || answer != "All checks passed." {
		t.Fatalf("unexpected RunMiniHarnessTurn result: ans=%q ran=%v err=%v", answer, ran, err)
	}

	// Compact earlier user message on Surface and verify next request emits 'series'.
	var userSeqs []int
	for _, ev := range session.Events() {
		if ev.Type == step04.EventUserMessage {
			userSeqs = append(userSeqs, ev.Seq)
		}
	}
	if len(userSeqs) != 2 {
		t.Fatalf("expected 2 user messages (followup + steer), got %d", len(userSeqs))
	}
	if _, err := session.Append(step04.EventUserMessage, map[string]any{"content": "[compacted]"}, step04.AppendOption{
		SurfaceOp:       &step04.SurfaceOp{Kind: step04.OpReplace, StartSeq: userSeqs[0], EndSeq: userSeqs[0]},
		SourceEventSeqs: []int{userSeqs[0]},
	}); err != nil {
		t.Fatalf("replace failed: %v", err)
	}
	if _, err := builder.Build(session, step04.RequestHeader{Model: "deepseek-chat", MaxTokens: 4096}); err != nil {
		t.Fatalf("Build after replace failed: %v", err)
	}
	var reasons []string
	for _, ev := range session.Events() {
		if ev.Type == step04.EventRequestHeader {
			reasons = append(reasons, ev.Data["reason"].(string))
		}
	}
	if !slices.Equal(reasons, []string{"initial", "change", "series"}) {
		t.Fatalf("want header reasons [initial change series], got %v", reasons)
	}
}
