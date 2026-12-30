import assert from 'node:assert/strict'
import test from 'node:test'
import { Session, runTurn, type ChatMessage } from './harness.ts'

test('step-01: append-only log drives multi-step tool loop', async () => {
  const session = new Session()
  session.append('system/message', { content: 'You are a coding assistant.' })

  const seenRequests: Array<readonly ChatMessage[]> = []
  let step = 0
  const answer = await runTurn(
    session,
    'Read package name',
    async (messages) => {
      seenRequests.push(messages)
      step += 1
      if (step === 1) {
        return {
          content: '',
          toolCalls: [{ id: 'call_1', name: 'read_pkg', arguments: { path: 'package.json' } }],
        }
      }
      return { content: 'Package is mini-harness.' }
    },
    {
      read_pkg: async (args) => `{"name":"mini-harness","path":"${args.path}"}`,
    },
  )

  assert.equal(answer, 'Package is mini-harness.')
  assert.equal(seenRequests.length, 2)
  assert.equal(seenRequests[1]!.at(-1)?.role, 'tool')
  assert.equal(seenRequests[1]!.at(-1)?.toolCallId, 'call_1')
  assert.deepEqual(
    session.events().map((e) => e.type),
    [
      'system/message',
      'user/message',
      'turn/start',
      'assistant/message',
      'tool/call',
      'tool/result',
      'assistant/message',
      'turn/end',
    ],
  )
})

test('step-01: append-only log resists input, return-value, and derived-message mutation', () => {
  const session = new Session()
  const input = { content: 'original', nested: { flag: true } }
  const ev = session.append('user/message', input)

  // Mutating original input must not change stored log.
  input.content = 'mutated-input'
  input.nested.flag = false
  assert.equal(session.events()[0]!.data.content, 'original')
  assert.equal((session.events()[0]!.data.nested as { flag: boolean }).flag, true)

  // Mutating returned event must throw (frozen).
  assert.throws(() => {
    ;(ev.data as Record<string, unknown>).content = 'mutated-return'
  }, TypeError)

  // Mutating derived messages must throw (frozen).
  const derived = session.deriveMessages()
  assert.throws(() => {
    ;(derived as ChatMessage[]).push({ role: 'user', content: 'inject' })
  }, TypeError)
  assert.throws(() => {
    ;(derived[0] as { content: string }).content = 'hacked'
  }, TypeError)
  assert.equal(session.events()[0]!.data.content, 'original')
})

test('step-01: model failure closes turn with turn/end error and rethrows', async () => {
  const session = new Session()
  await assert.rejects(
    () => runTurn(session, 'trigger boom', async () => { throw new Error('upstream 503') }, {}),
    /upstream 503/,
  )
  const events = session.events()
  assert.deepEqual(events.map((e) => e.type), ['user/message', 'turn/start', 'turn/end'])
  assert.equal(events.at(-1)!.data.reason, 'error')
  assert.equal(events.at(-1)!.data.error, 'upstream 503')
})
