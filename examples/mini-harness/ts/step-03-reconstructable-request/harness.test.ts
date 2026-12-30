import assert from 'node:assert/strict'
import test from 'node:test'
import { RequestBuilder, Session, type RequestHeader } from './harness.ts'

test('step-03: request/header reasons (initial, change, series, resume), canonical equality, cache & deep freeze', () => {
  const s = new Session()
  s.append('system/message', { content: 'SYS' }, { surfaceOp: { kind: 'append' } }) // 0
  s.append('user/message', { content: 'hello' }, { surfaceOp: { kind: 'append' } }) // 1

  const builder = new RequestBuilder()
  const baseHeader: RequestHeader = {
    model: 'deepseek-chat',
    maxTokens: 4096,
    tools: [{ name: 'read', schema: { b: 2, a: 1 } }],
  }

  // 1. First request emits 'initial'.
  const req1 = builder.build(s, baseHeader)
  assert.equal(s.deriveRebuilds, 0)
  assert.equal(req1.messages.length, 2)

  // Deep freeze rejects downstream mutation.
  assert.throws(() => {
    ;(req1.messages as unknown[]).push({ role: 'user', content: 'tamper' })
  }, TypeError)
  assert.throws(() => {
    ;(req1.header as { model: string }).model = 'hacked'
  }, TypeError)

  // 2. Failed attempt stays in log only; reordered schema keys must NOT emit spurious 'change'.
  s.append('assistant/attempt', { partial: 'truncated...', error: 'ECONNRESET' })
  const reorderedHeader: RequestHeader = {
    tools: [{ schema: { a: 1, b: 2 }, name: 'read' }],
    maxTokens: 4096,
    model: 'deepseek-chat',
  }
  const req2 = builder.build(s, reorderedHeader)
  assert.equal(req2.messages.length, 2)
  assert.equal(s.deriveRebuilds, 0)

  // 3. Genuine header change emits 'change'.
  const changedHeader: RequestHeader = {
    model: 'deepseek-reasoner',
    maxTokens: 8192,
    tools: [{ name: 'read', schema: { a: 1, b: 2 } }],
  }
  builder.build(s, changedHeader)

  // 4. Surface replace + simultaneous header change triggers 'series' (takes precedence) & rebuilds cache once.
  s.append(
    'user/message',
    { content: '[summary]' },
    { surfaceOp: { kind: 'replace', startSeq: 1, endSeq: 1 }, sourceEventSeqs: [1] },
  )
  const postSeriesHeader: RequestHeader = {
    model: 'deepseek-reasoner',
    maxTokens: 16384,
    tools: [{ name: 'read', schema: { a: 1, b: 2 } }],
  }
  const req4 = builder.build(s, postSeriesHeader)
  assert.equal(s.deriveRebuilds, 1)
  assert.deepEqual(req4.messages.map((m) => m.content), ['SYS', '[summary]'])

  // 5. New RequestBuilder simulates process restart -> 'resume'.
  const restarted = new RequestBuilder()
  restarted.build(s, postSeriesHeader)

  const headers = s.events().filter((e) => e.type === 'request/header')
  assert.deepEqual(
    headers.map((e) => e.data.reason),
    ['initial', 'change', 'series', 'resume'],
  )
  assert.equal(headers[2]!.data.startsSeries, true)
})

test('step-03: preserves Step 02 atomic surface validation on invalid replace', () => {
  const s = new Session()
  // Empty surface: invalid replace must NOT push to log!
  assert.throws(
    () => s.append('user/message', { content: 'bad' }, {
      surfaceOp: { kind: 'replace', startSeq: 0, endSeq: 0 },
      sourceEventSeqs: [0],
    }),
    /earlier event/,
  )
  assert.equal(s.events().length, 0)
  assert.deepEqual(s.surface.activeNodes(), [])
  assert.equal(s.surface.contentGeneration, 0)

  s.append('system/message', { content: 'SYS' }, { surfaceOp: { kind: 'append' } })
  s.append('user/message', { content: 'u1' }, { surfaceOp: { kind: 'append' } })
  assert.throws(
    () => s.append('user/message', { content: 'hijack' }, {
      surfaceOp: { kind: 'replace', startSeq: 0, endSeq: 1 },
      sourceEventSeqs: [0, 1],
    }),
    /node 0 system\/message/,
  )
  assert.equal(s.events().length, 2)
  assert.deepEqual(s.surface.activeNodes(), [0, 1])
  assert.equal(s.surface.contentGeneration, 0)
})
