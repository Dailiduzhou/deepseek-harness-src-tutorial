import assert from 'node:assert/strict'
import test from 'node:test'
import {
  ApprovalService,
  ErrorCode,
  Session,
  executeBatch,
  recoverDanglingToolCalls,
  type PreToolDecision,
  type ToolDefinition,
} from './harness.ts'

function deferred<T = void>() {
  let resolve!: (value: T) => void
  const promise = new Promise<T>((r) => { resolve = r })
  return { promise, resolve }
}

test('step-04: bounded concurrency commits in model order and enforces exclusive barrier', async () => {
  const s = new Session()
  const approval = new ApprovalService(s)
  approval.beginTurn()

  const started1 = deferred()
  const started2 = deferred()
  const started3 = deferred()
  const gate1 = deferred()
  const gate2 = deferred()
  const gate3 = deferred()
  const started: string[] = []
  let inFlight = 0
  let maxObserved = 0

  const track = async (id: string, onStart: { resolve: () => void }, gate: Promise<void>): Promise<string> => {
    started.push(id)
    inFlight += 1
    maxObserved = Math.max(maxObserved, inFlight)
    onStart.resolve()
    await gate
    inFlight -= 1
    return `ok:${id}`
  }

  const tools: Record<string, ToolDefinition> = {
    read: {
      name: 'read',
      concurrencySafe: true,
      execute: async (args) => {
        const id = String(args.id)
        if (id === '1') return track('1', started1, gate1.promise)
        if (id === '2') return track('2', started2, gate2.promise)
        return track('3', started3, gate3.promise)
      },
    },
    bash: {
      name: 'bash',
      concurrencySafe: false,
      execute: async (args) => {
        // Must run exclusively after prior parallel group finishes.
        assert.equal(inFlight, 0)
        started.push(`bash:${args.cmd}`)
        return `ran:${args.cmd}`
      },
    },
  }

  const batchPromise = executeBatch({
    session: s,
    calls: [
      { id: 'c1', name: 'read', arguments: { id: '1' } },
      { id: 'c2', name: 'read', arguments: { id: '2' } },
      { id: 'c3', name: 'read', arguments: { id: '3' } },
      { id: 'c4', name: 'bash', arguments: { cmd: 'ls' } },
    ],
    tools,
    approval,
    preExecute: async () => ({ kind: 'allow' }),
    maxParallel: 2,
    signal: new AbortController().signal,
  })

  // Deterministically wait until c1 & c2 start (maxParallel=2 blocks c3 until one finishes).
  await Promise.all([started1.promise, started2.promise])
  assert.deepEqual(started, ['1', '2'])

  // Complete c2 before c1: c3 starts, but c2 must NOT be committed ahead of c1.
  gate2.resolve()
  await started3.promise
  assert.equal(s.events().filter((e) => e.type === 'tool/result').length, 0)

  // Completing c1 immediately commits both c1 and c2 in model order.
  gate1.resolve()
  await new Promise((r) => setImmediate(r))
  assert.deepEqual(
    s.events().filter((e) => e.type === 'tool/result').map((e) => e.data.toolCallId),
    ['c1', 'c2'],
  )

  gate3.resolve()
  await batchPromise
  await approval.endTurn()

  assert.equal(maxObserved, 2)
  assert.equal(started.at(-1), 'bash:ls')

  const calls = s.events().filter((e) => e.type === 'tool/call')
  const results = s.events().filter((e) => e.type === 'tool/result')
  assert.deepEqual(results.map((e) => e.data.toolCallId), ['c1', 'c2', 'c3', 'c4'])
  for (let i = 0; i < calls.length; i++) {
    assert.deepEqual(results[i]!.sourceEventSeqs, [calls[i]!.seq])
  }
})

test('step-04: approval is session-bound, fails closed, races abort, and closes before turn/end', async () => {
  const s = new Session()
  const otherSession = new Session()
  const ctrl = new AbortController()
  const noAnswer = new ApprovalService(s)

  // Rejects approval outside turn.
  await assert.rejects(
    () => noAnswer.request('c0', 'bash', 'run', ctrl.signal),
    /outside an active turn/,
  )

  // Rejects mismatched session in executeBatch.
  noAnswer.beginTurn()
  await assert.rejects(
    () => executeBatch({
      session: otherSession,
      calls: [],
      tools: {},
      approval: noAnswer,
      preExecute: async () => ({ kind: 'allow' }),
      maxParallel: 1,
      signal: ctrl.signal,
    }),
    /bound to a different session/,
  )

  // Rejects invalid maxParallel.
  await assert.rejects(
    () => executeBatch({
      session: s,
      calls: [],
      tools: {},
      approval: noAnswer,
      preExecute: async () => ({ kind: 'allow' }),
      maxParallel: 0,
      signal: ctrl.signal,
    }),
    RangeError,
  )

  assert.equal(await noAnswer.request('c1', 'bash', 'run', ctrl.signal), 'unavailable')
  await noAnswer.endTurn()

  // Abort races pending answerer; endTurn waits for pending approval/decided before writing turn/end.
  const s2 = new Session()
  const answerGate = deferred<'allowed-once'>()
  const slowApproval = new ApprovalService(s2, () => answerGate.promise)
  slowApproval.beginTurn()
  const pendingReq = slowApproval.request('c2', 'bash', 'deploy', new AbortController().signal)
  await slowApproval.endTurn('interrupted')
  assert.equal(await pendingReq, 'cancelled')

  const types = s2.events().map((e) => e.type)
  assert.deepEqual(types, ['turn/start', 'approval/asked', 'approval/decided', 'turn/end'])
  assert.equal(s2.events()[1]!.data.id, s2.events()[2]!.data.id)
  assert.equal(s2.events()[1]!.data.callId, 'c2')
  assert.equal(s2.events()[2]!.data.outcome, 'cancelled')
})

test('step-04: cancel/throw/abort/frozen-args never execute tool or leave dangling tool/call', async () => {
  const s = new Session()
  const approval = new ApprovalService(s)
  approval.beginTurn()

  let executedBadTools = 0
  let receivedArgs: Record<string, unknown> | undefined
  const ac = new AbortController()
  const prepGate = deferred()

  const tools: Record<string, ToolDefinition> = {
    t_cancel: { name: 't_cancel', concurrencySafe: true, execute: async () => { executedBadTools++; return 'bad' } },
    t_prep_throw: { name: 't_prep_throw', concurrencySafe: true, execute: async () => { executedBadTools++; return 'bad' } },
    t_exec_throw: { name: 't_exec_throw', concurrencySafe: true, execute: () => { throw new Error('sync boom') } },
    t_frozen: {
      name: 't_frozen',
      concurrencySafe: true,
      execute: async (args) => { receivedArgs = { ...args }; return 'ok' },
    },
    t_abort_race: { name: 't_abort_race', concurrencySafe: true, execute: async () => { executedBadTools++; return 'bad' } },
  }

  const batch1 = executeBatch({
    session: s,
    calls: [
      { id: 'c_cancel', name: 't_cancel', arguments: {} },
      { id: 'c_prep_throw', name: 't_prep_throw', arguments: {} },
      { id: 'c_exec_throw', name: 't_exec_throw', arguments: {} },
      { id: 'c_frozen', name: 't_frozen', arguments: { cmd: 'logged' } },
    ],
    tools,
    approval,
    preExecute: async (call): Promise<PreToolDecision> => {
      if (call.name === 't_cancel') return { kind: 'cancel', reason: 'policy cancel' }
      if (call.name === 't_prep_throw') throw new Error('hook crashed')
      if (call.name === 't_frozen') {
        assert.throws(() => { (call.arguments as Record<string, unknown>).cmd = 'modified' }, TypeError)
      }
      return { kind: 'allow' }
    },
    maxParallel: 2,
    signal: new AbortController().signal,
  })
  await batch1

  // Abort during preExecute before it returns 'allow' -> must NOT execute tool.
  const batch2 = executeBatch({
    session: s,
    calls: [{ id: 'c_abort_race', name: 't_abort_race', arguments: {} }],
    tools,
    approval,
    preExecute: async () => {
      await prepGate.promise
      return { kind: 'allow' }
    },
    maxParallel: 1,
    signal: ac.signal,
  })
  ac.abort()
  prepGate.resolve()
  await batch2
  await approval.endTurn()

  assert.equal(executedBadTools, 0)
  assert.deepEqual(receivedArgs, { cmd: 'logged' })

  const results = s.events().filter((e) => e.type === 'tool/result')
  assert.deepEqual(
    results.map((r) => [r.data.toolCallId, r.data.errorCode ?? 'OK']),
    [
      ['c_cancel', ErrorCode.TOOL_CANCELLED],
      ['c_prep_throw', ErrorCode.POLICY_DENIED],
      ['c_exec_throw', ErrorCode.TOOL_EXECUTION_ERROR],
      ['c_frozen', 'OK'],
      ['c_abort_race', ErrorCode.TOOL_CANCELLED],
    ],
  )
})

test('step-04: recovery distinguishes TOOL_OUTCOME_UNKNOWN from TOOL_NOT_STARTED', () => {
  const s = new Session()
  s.append(
    'assistant/message',
    {
      content: '',
      toolCalls: [
        { id: 'c1', name: 'a', arguments: {} },
        { id: 'c2', name: 'b', arguments: {} },
        { id: 'c3', name: 'c', arguments: {} },
      ],
    },
    { surfaceOp: { kind: 'append' } },
  )
  const c1Call = s.append('tool/call', { callId: 'c1', name: 'a', arguments: {} })
  s.append('tool/result', { toolCallId: 'c1', content: 'done', isError: false }, {
    surfaceOp: { kind: 'append' },
    sourceEventSeqs: [c1Call.seq],
  })
  const c2Call = s.append('tool/call', { callId: 'c2', name: 'b', arguments: {} })
  // Crash before c2 result and before c3 even starts.

  assert.equal(recoverDanglingToolCalls(s), 2)
  const synthetic = s.events().filter((e) => e.type === 'tool/result').slice(1)
  assert.equal(synthetic[0]!.data.toolCallId, 'c2')
  assert.equal(synthetic[0]!.data.errorCode, ErrorCode.TOOL_OUTCOME_UNKNOWN)
  assert.deepEqual(synthetic[0]!.sourceEventSeqs, [c2Call.seq])
  assert.equal(synthetic[1]!.data.toolCallId, 'c3')
  assert.equal(synthetic[1]!.data.errorCode, ErrorCode.TOOL_NOT_STARTED)
  assert.equal(synthetic[1]!.sourceEventSeqs, undefined)
})
