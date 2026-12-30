import assert from 'node:assert/strict'
import test from 'node:test'
import {
  ApprovalService,
  DurableInbox,
  RequestBuilder,
  Session,
  ToolRegistry,
  ToolStep,
  runMiniHarnessTurn,
  type ToolDefinition,
} from './harness.ts'

test('step-05: ToolStep reflects removals & replacements immediately, defers additions to next step', () => {
  const reg = new ToolRegistry()
  const readV1: ToolDefinition = { name: 'read_file', concurrencySafe: true, execute: async () => 'v1' }
  const search: ToolDefinition = { name: 'search', concurrencySafe: true, execute: async () => 'ok' }
  reg.register(readV1)
  const disposeSearch = reg.register(search)

  const step1 = ToolStep.capture(reg)
  assert.deepEqual(step1.callableNames(), ['read_file', 'search'])

  // Mid-step mutations: remove search, replace read_file with new instance, add deploy.
  disposeSearch()
  const readV2: ToolDefinition = { name: 'read_file', concurrencySafe: true, execute: async () => 'v2' }
  reg.register(readV2)
  reg.register({ name: 'deploy', concurrencySafe: false, execute: async () => 'deployed' })

  // Step 1 immediately hides removed search AND same-name replaced read_file, and never exposes deploy.
  assert.equal(step1.resolve('search'), undefined)
  assert.equal(step1.resolve('read_file'), undefined)
  assert.equal(step1.resolve('deploy'), undefined)
  assert.deepEqual(step1.callableNames(), [])

  // Next step captures the fresh generation.
  const step2 = ToolStep.capture(reg)
  assert.deepEqual(step2.callableNames(), ['read_file', 'deploy'])
  assert.equal(step2.resolve('read_file'), readV2)
})

test('step-05: DurableInbox claim order (next-step before next-turn), returnClaims, restoreInterrupted dedup & fork', () => {
  const inbox = new DurableInbox()
  const rInject = inbox.submit('inject', 'urgent note')
  const rFollow1 = inbox.submit('followup', 'first question')
  const rFollow2 = inbox.submit('followup', 'second question')
  inbox.submit('steer', 'after abort', { aborting: true })

  // claim('next-turn') MUST drain all next-step messages BEFORE popping one next-turn message.
  const claimed = inbox.claim('next-turn')
  assert.deepEqual(claimed.map((m) => m.receiptId), [rInject, rFollow1])
  assert.deepEqual(inbox.projection().queues['next-step'], [])
  assert.equal(inbox.projection().queues['next-turn'].length, 2)

  // If turn never opened, returnClaims restores them to the front of their original queues.
  inbox.returnClaims(claimed.map((m) => m.receiptId))
  assert.deepEqual(inbox.projection().queues['next-step'].map((m) => m.receiptId), [rInject])
  assert.equal(inbox.projection().queues['next-turn'][0]!.receiptId, rFollow1)

  // Re-claim, simulate crash -> interrupted -> fork must clear pending/interrupted.
  const claimedAgain = inbox.claim('next-turn')
  assert.deepEqual(claimedAgain.map((m) => m.receiptId), [rInject, rFollow1])
  inbox.markInterrupted()
  assert.equal(inbox.projection().interrupted.length, 2)

  const forked = inbox.fork()
  assert.equal(forked.projection().pending.length, 0)
  assert.equal(forked.projection().interrupted.length, 0)
  assert.equal(forked.projection().queues['next-turn'].length, 2)
  assert.equal(forked.projection().queues['next-turn'][0]!.receiptId, rFollow2)

  // Recovery restores interrupted items once; second restoreInterrupted is a no-op (no duplicate delivery).
  const restored1 = inbox.restoreInterrupted()
  assert.deepEqual(restored1.map((m) => m.receiptId), [rInject, rFollow1])
  assert.equal(inbox.projection().interrupted.length, 0)
  const restored2 = inbox.restoreInterrupted()
  assert.deepEqual(restored2, [])

  const finalClaim = inbox.claim('next-turn')
  assert.deepEqual(finalClaim.map((m) => m.receiptId), [rInject, rFollow1])
})

test('step-05: cumulative end-to-end run uniting Steps 01-05 (Surface replace + RequestBuilder + Approval + ToolStep + Inbox)', async () => {
  const session = new Session()
  session.append('system/message', { content: 'SYS' }, { surfaceOp: { kind: 'append' } })
  const builder = new RequestBuilder()
  const registry = new ToolRegistry()
  const inbox = new DurableInbox()
  const approval = new ApprovalService(session, async () => 'allowed-once')

  registry.register({
    name: 'read',
    concurrencySafe: true,
    execute: async (args) => `content:${args.path}`,
  })
  registry.register({
    name: 'shell',
    concurrencySafe: false,
    execute: async (args) => `ran:${args.cmd}`,
  })

  inbox.submit('followup', 'Check README and run tests')

  let stepIdx = 0
  const answer = await runMiniHarnessTurn({
    session,
    builder,
    registry,
    inbox,
    approval,
    preExecute: async (call) => (call.name === 'shell' ? { kind: 'ask', reason: 'run shell' } : { kind: 'allow' }),
    modelName: 'deepseek-chat',
    maxTokens: 4096,
    maxParallel: 2,
    signal: new AbortController().signal,
    model: async (_req) => {
      stepIdx += 1
      if (stepIdx === 1) {
        // Inject a mid-turn user steer before step 2 AND dynamically add a new tool for step 2.
        inbox.submit('steer', 'Also summarize briefly')
        registry.register({ name: 'summarize', concurrencySafe: true, execute: async () => 'short' })
        return {
          content: '',
          toolCalls: [
            { id: 'c1', name: 'read', arguments: { path: 'README.md' } },
            { id: 'c2', name: 'shell', arguments: { cmd: 'echo ok' } },
          ],
        }
      }
      return { content: 'All checks passed.' }
    },
  })

  assert.equal(answer, 'All checks passed.')
  // Verify approval pair, tool results, and header change when summarize tool joined in step 2.
  const headers = session.events().filter((e) => e.type === 'request/header')
  assert.deepEqual(headers.map((h) => h.data.reason), ['initial', 'change'])
  assert.equal(session.events().filter((e) => e.type === 'approval/asked').length, 1)
  assert.equal(session.events().filter((e) => e.type === 'approval/decided').length, 1)

  // Compact earlier messages on Surface and verify next request emits 'series'.
  const userSeqs = session.events().filter((e) => e.type === 'user/message').map((e) => e.seq)
  assert.equal(userSeqs.length, 2) // original followup + mid-turn steer
  session.append(
    'user/message',
    { content: '[compacted]' },
    { surfaceOp: { kind: 'replace', startSeq: userSeqs[0]!, endSeq: userSeqs[0]! }, sourceEventSeqs: [userSeqs[0]!] },
  )
  builder.build(session, { model: 'deepseek-chat', maxTokens: 4096, tools: [] })
  assert.equal(session.events().filter((e) => e.type === 'request/header').at(-1)!.data.reason, 'series')
})
