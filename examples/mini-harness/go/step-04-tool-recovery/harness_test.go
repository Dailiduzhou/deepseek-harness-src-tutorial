package step04

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
)

func TestStep04BoundedConcurrencyIncrementalCommitAndBarrier(t *testing.T) {
	s := NewSession()
	approval := NewApprovalService(s, nil)
	if err := approval.BeginTurn(); err != nil {
		t.Fatalf("BeginTurn: %v", err)
	}

	started1, started2, started3 := make(chan struct{}), make(chan struct{}), make(chan struct{})
	gate1, gate2, gate3 := make(chan struct{}), make(chan struct{}), make(chan struct{})

	var inFlight atomic.Int32
	var maxObserved atomic.Int32
	var mu sync.Mutex
	var order []string

	recordStart := func(label string, ch chan struct{}) {
		cur := inFlight.Add(1)
		for {
			prev := maxObserved.Load()
			if cur <= prev || maxObserved.CompareAndSwap(prev, cur) {
				break
			}
		}
		mu.Lock()
		order = append(order, label)
		mu.Unlock()
		close(ch)
	}

	tools := map[string]*ToolDefinition{
		"read": {
			Name:            "read",
			ConcurrencySafe: true,
			Execute: func(_ context.Context, args map[string]any) (string, error) {
				id := args["id"].(string)
				switch id {
				case "1":
					recordStart("1", started1)
					<-gate1
				case "2":
					recordStart("2", started2)
					<-gate2
				case "3":
					recordStart("3", started3)
					<-gate3
				}
				inFlight.Add(-1)
				return "ok:" + id, nil
			},
		},
		"bash": {
			Name:            "bash",
			ConcurrencySafe: false,
			Execute: func(_ context.Context, args map[string]any) (string, error) {
				if inFlight.Load() != 0 {
					t.Errorf("exclusive tool ran while %d parallel calls were in-flight", inFlight.Load())
				}
				mu.Lock()
				order = append(order, "bash:"+args["cmd"].(string))
				mu.Unlock()
				return "ran:" + args["cmd"].(string), nil
			},
		},
	}

	done := make(chan error, 1)
	go func() {
		done <- ExecuteBatch(
			context.Background(),
			s,
			[]ToolCall{
				{ID: "c1", Name: "read", Arguments: map[string]any{"id": "1"}},
				{ID: "c2", Name: "read", Arguments: map[string]any{"id": "2"}},
				{ID: "c3", Name: "read", Arguments: map[string]any{"id": "3"}},
				{ID: "c4", Name: "bash", Arguments: map[string]any{"cmd": "ls"}},
			},
			tools,
			approval,
			func(_ context.Context, _ ToolCall) (PreToolDecision, error) { return PreToolDecision{Kind: "allow"}, nil },
			2,
		)
	}()

	// Both c1 and c2 start under maxParallel=2.
	<-started1
	<-started2

	// Finish c2 before c1: c3 starts, but c2 cannot be committed ahead of c1.
	close(gate2)
	<-started3
	for _, ev := range s.Events() {
		if ev.Type == EventToolResult {
			t.Fatalf("c2 must not commit before c1 finishes, got %+v", ev)
		}
	}

	// Finish c1 and c3, letting bash run exclusively last.
	close(gate1)
	close(gate3)
	if err := <-done; err != nil {
		t.Fatalf("ExecuteBatch failed: %v", err)
	}
	if err := approval.EndTurn("completed"); err != nil {
		t.Fatalf("EndTurn: %v", err)
	}

	if maxObserved.Load() > 2 {
		t.Fatalf("maxParallel=2 violated: observed %d", maxObserved.Load())
	}
	if order[len(order)-1] != "bash:ls" {
		t.Fatalf("expected bash exclusive last, got %v", order)
	}

	var callSeqs []int
	var gotIDs []string
	var gotSources [][]int
	for _, ev := range s.Events() {
		if ev.Type == EventToolCall {
			callSeqs = append(callSeqs, ev.Seq)
		} else if ev.Type == EventToolResult {
			gotIDs = append(gotIDs, ev.Data["toolCallId"].(string))
			gotSources = append(gotSources, ev.SourceEventSeqs)
		}
	}
	if !slices.Equal(gotIDs, []string{"c1", "c2", "c3", "c4"}) {
		t.Fatalf("expected model order [c1 c2 c3 c4], got %v", gotIDs)
	}
	for i := range callSeqs {
		if !slices.Equal(gotSources[i], []int{callSeqs[i]}) {
			t.Fatalf("result[%d] sourceEventSeqs=%v, want [%d]", i, gotSources[i], callSeqs[i])
		}
	}
}

func TestStep04ApprovalSessionBoundCancelAndResponderExit(t *testing.T) {
	s := NewSession()
	other := NewSession()
	noAnswer := NewApprovalService(s, nil)

	if _, err := noAnswer.Request(context.Background(), "c0", "bash", "run"); err == nil {
		t.Fatal("expected error for approval outside turn")
	}

	_ = noAnswer.BeginTurn()
	if err := ExecuteBatch(context.Background(), other, nil, nil, noAnswer, nil, 1); err == nil {
		t.Fatal("expected error for mismatched session")
	}
	if err := ExecuteBatch(context.Background(), s, nil, nil, noAnswer, nil, 0); err == nil {
		t.Fatal("expected error for maxParallel=0")
	}
	if out, err := noAnswer.Request(context.Background(), "c1", "bash", "run"); err != nil || out != ApprovalUnavailable {
		t.Fatalf("expected unavailable, got %s err=%v", out, err)
	}
	_ = noAnswer.EndTurn("completed")

	// Responder MUST observe ctx.Done() and exit cleanly when EndTurn cancels pending approval.
	s2 := NewSession()
	responderStarted := make(chan struct{})
	responderExited := make(chan struct{})
	slowApproval := NewApprovalService(s2, func(ctx context.Context, _ ApprovalRequest) ApprovalOutcome {
		close(responderStarted)
		<-ctx.Done()
		close(responderExited)
		return ApprovalCancelled
	})
	_ = slowApproval.BeginTurn()

	outcomeCh := make(chan ApprovalOutcome, 1)
	go func() {
		out, _ := slowApproval.Request(context.Background(), "c2", "bash", "deploy")
		outcomeCh <- out
	}()
	<-responderStarted
	_ = slowApproval.EndTurn("interrupted")
	<-responderExited

	if got := <-outcomeCh; got != ApprovalCancelled {
		t.Fatalf("expected cancelled, got %s", got)
	}
	var types []EventType
	for _, ev := range s2.Events() {
		types = append(types, ev.Type)
	}
	wantTypes := []EventType{EventTurnStart, EventApprovalAsked, EventApprovalDecided, EventTurnEnd}
	if !slices.Equal(types, wantTypes) {
		t.Fatalf("want %v, got %v", wantTypes, types)
	}
	if s2.Events()[1].Data["id"] != s2.Events()[2].Data["id"] {
		t.Fatalf("approval id mismatch: %v vs %v", s2.Events()[1].Data["id"], s2.Events()[2].Data["id"])
	}
}

func TestStep04CancelThrowAbortAndFrozenArgs(t *testing.T) {
	s := NewSession()
	approval := NewApprovalService(s, nil)
	_ = approval.BeginTurn()

	var badRan atomic.Int32
	var receivedCmd string

	tools := map[string]*ToolDefinition{
		"t_cancel":     {Name: "t_cancel", ConcurrencySafe: true, Execute: func(context.Context, map[string]any) (string, error) { badRan.Add(1); return "bad", nil }},
		"t_prep_err":   {Name: "t_prep_err", ConcurrencySafe: true, Execute: func(context.Context, map[string]any) (string, error) { badRan.Add(1); return "bad", nil }},
		"t_exec_panic": {Name: "t_exec_panic", ConcurrencySafe: true, Execute: func(context.Context, map[string]any) (string, error) { panic("sync boom") }},
		"t_frozen": {
			Name:            "t_frozen",
			ConcurrencySafe: true,
			Execute: func(_ context.Context, args map[string]any) (string, error) {
				receivedCmd = args["cmd"].(string)
				return "ok", nil
			},
		},
		"t_abort_race": {Name: "t_abort_race", ConcurrencySafe: true, Execute: func(context.Context, map[string]any) (string, error) { badRan.Add(1); return "bad", nil }},
	}

	err := ExecuteBatch(
		context.Background(),
		s,
		[]ToolCall{
			{ID: "c_cancel", Name: "t_cancel", Arguments: map[string]any{}},
			{ID: "c_prep_err", Name: "t_prep_err", Arguments: map[string]any{}},
			{ID: "c_exec_panic", Name: "t_exec_panic", Arguments: map[string]any{}},
			{ID: "c_frozen", Name: "t_frozen", Arguments: map[string]any{"cmd": "logged"}},
		},
		tools,
		approval,
		func(_ context.Context, call ToolCall) (PreToolDecision, error) {
			switch call.Name {
			case "t_cancel":
				return PreToolDecision{Kind: "cancel", Reason: "policy cancel"}, nil
			case "t_prep_err":
				return PreToolDecision{}, errors.New("hook failed")
			case "t_frozen":
				// Mutating arguments inside preExecute must NOT affect tool execution or logged call.
				call.Arguments["cmd"] = "modified"
			}
			return PreToolDecision{Kind: "allow"}, nil
		},
		2,
	)
	if err != nil {
		t.Fatalf("batch 1 failed: %v", err)
	}

	// Abort during preExecute before it returns allow -> must NOT run tool.
	ctx, cancel := context.WithCancel(context.Background())
	prepEntered := make(chan struct{})
	prepRelease := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- ExecuteBatch(
			ctx,
			s,
			[]ToolCall{{ID: "c_abort_race", Name: "t_abort_race", Arguments: map[string]any{}}},
			tools,
			approval,
			func(_ context.Context, _ ToolCall) (PreToolDecision, error) {
				close(prepEntered)
				<-prepRelease
				return PreToolDecision{Kind: "allow"}, nil
			},
			1,
		)
	}()
	<-prepEntered
	cancel()
	close(prepRelease)
	if err := <-done; err != nil {
		t.Fatalf("batch 2 failed: %v", err)
	}
	_ = approval.EndTurn("completed")

	if badRan.Load() != 0 {
		t.Fatalf("cancelled/denied tools must never run, ran %d times", badRan.Load())
	}
	if receivedCmd != "logged" {
		t.Fatalf("preExecute mutation leaked into tool execution: got %q", receivedCmd)
	}

	var gotCodes []string
	for _, ev := range s.Events() {
		if ev.Type == EventToolResult {
			code, _ := ev.Data["errorCode"].(string)
			if code == "" {
				code = "OK"
			}
			gotCodes = append(gotCodes, ev.Data["toolCallId"].(string)+":"+code)
		}
	}
	wantCodes := []string{
		"c_cancel:" + ErrToolCancelled,
		"c_prep_err:" + ErrPolicyDenied,
		"c_exec_panic:" + ErrToolExecutionError,
		"c_frozen:OK",
		"c_abort_race:" + ErrToolCancelled,
	}
	if !slices.Equal(gotCodes, wantCodes) {
		t.Fatalf("want %v, got %v", wantCodes, gotCodes)
	}
}

func TestStep04Recovery(t *testing.T) {
	s := NewSession()
	_, _ = s.Append(EventAssistantMessage, map[string]any{
		"content": "",
		"toolCalls": []ToolCall{
			{ID: "c1", Name: "a"},
			{ID: "c2", Name: "b"},
			{ID: "c3", Name: "c"},
		},
	}, AppendOption{SurfaceOp: &SurfaceOp{Kind: OpAppend}})
	c1Call, _ := s.Append(EventToolCall, map[string]any{"callId": "c1", "name": "a"}, AppendOption{})
	_, _ = s.Append(EventToolResult, map[string]any{"toolCallId": "c1", "content": "ok", "isError": false}, AppendOption{
		SurfaceOp: &SurfaceOp{Kind: OpAppend}, SourceEventSeqs: []int{c1Call.Seq},
	})
	c2Call, _ := s.Append(EventToolCall, map[string]any{"callId": "c2", "name": "b"}, AppendOption{})

	if n := RecoverDanglingToolCalls(s); n != 2 {
		t.Fatalf("expected 2 recovered calls, got %d", n)
	}
	var results []SessionEvent
	for _, ev := range s.Events() {
		if ev.Type == EventToolResult {
			results = append(results, ev)
		}
	}
	if results[1].Data["toolCallId"] != "c2" || results[1].Data["errorCode"] != ErrToolOutcomeUnknown || !slices.Equal(results[1].SourceEventSeqs, []int{c2Call.Seq}) {
		t.Fatalf("unexpected c2 recovery: %+v", results[1])
	}
	if results[2].Data["toolCallId"] != "c3" || results[2].Data["errorCode"] != ErrToolNotStarted || len(results[2].SourceEventSeqs) != 0 {
		t.Fatalf("unexpected c3 recovery: %+v", results[2])
	}
}
