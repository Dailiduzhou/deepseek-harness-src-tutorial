import assert from 'node:assert/strict'
import test from 'node:test'
import { Session, runTurn } from './harness.ts'

test('step-02: replace rewrites model view without deleting physical log', async () => {
  const s = new Session()
  s.append('system/message', { content: 'SYS' }, { surfaceOp: { kind: 'append' } }) // seq 0
  s.append('user/message', { content: 'u1' }, { surfaceOp: { kind: 'append' } })    // seq 1
  s.append('assistant/message', { content: 'a1' }, { surfaceOp: { kind: 'append' } }) // seq 2
  s.append('user/message', { content: 'u2' }, { surfaceOp: { kind: 'append' } })    // seq 3
  s.append('assistant/message', { content: 'a2' }, { surfaceOp: { kind: 'append' } }) // seq 4
  s.append('user/message', { content: 'u3' }, { surfaceOp: { kind: 'append' } })    // seq 5
  assert.equal(s.surface.contentGeneration, 0)

  // Non-message audit event needs no surfaceOp.
  s.append('compaction/summary', { summary: 'compact 1..4' }) // seq 6
  assert.deepEqual(s.surface.activeNodes(), [0, 1, 2, 3, 4, 5])

  // Replace [1..4] with a single summary message (seq 7).
  s.append(
    'user/message',
    { content: '[Summary of turns 1-2]' },
    { surfaceOp: { kind: 'replace', startSeq: 1, endSeq: 4 }, sourceEventSeqs: [1, 2, 3, 4] },
  )
  assert.equal(s.events().length, 8)
  assert.deepEqual(s.surface.activeNodes(), [0, 7, 5])
  assert.equal(s.surface.contentGeneration, 1)
  assert.deepEqual(
    s.deriveMessages().map((m) => m.content),
    ['SYS', '[Summary of turns 1-2]', 'u3'],
  )

  // Single-node system/message rewrite of node 0 IS permitted.
  s.append(
    'system/message',
    { content: 'SYS-v2' },
    { surfaceOp: { kind: 'replace', startSeq: 0, endSeq: 0 }, sourceEventSeqs: [0] },
  )
  assert.deepEqual(s.surface.activeNodes(), [8, 7, 5])
  assert.equal(s.surface.contentGeneration, 2)

  // Step 01 runTurn continues seamlessly on top of compacted Surface.
  const ans = await runTurn(s, 'next question', async (msgs) => {
    assert.equal(msgs[0]!.content, 'SYS-v2')
    return { content: 'ok' }
  }, {})
  assert.equal(ans, 'ok')
})

test('step-02: two-phase plan rejects invalid writes without mutating log or surface', () => {
  const s = new Session()
  s.append('system/message', { content: 'SYS' }, { surfaceOp: { kind: 'append' } }) // 0
  s.append('user/message', { content: 'u1' }, { surfaceOp: { kind: 'append' } })    // 1

  const assertUnchanged = () => {
    assert.equal(s.events().length, 2)
    assert.deepEqual(s.surface.activeNodes(), [0, 1])
    assert.equal(s.surface.contentGeneration, 0)
  }

  // 1. Missing surfaceOp on message event
  assert.throws(() => s.append('user/message', { content: 'bad' }), /requires explicit surfaceOp/)
  assertUnchanged()

  // 2. Non-message event declaring surfaceOp
  assert.throws(
    () => s.append('compaction/summary', { summary: 'x' }, { surfaceOp: { kind: 'append' } }),
    /must not declare surfaceOp/,
  )
  assertUnchanged()

  // 3. Swallowing node 0 with user/message or multi-node system/message
  assert.throws(
    () => s.append('user/message', { content: 'hijack' }, {
      surfaceOp: { kind: 'replace', startSeq: 0, endSeq: 1 },
      sourceEventSeqs: [0, 1],
    }),
    /node 0 system\/message/,
  )
  assert.throws(
    () => s.append('system/message', { content: 'hijack' }, {
      surfaceOp: { kind: 'replace', startSeq: 0, endSeq: 1 },
      sourceEventSeqs: [0, 1],
    }),
    /node 0 system\/message/,
  )
  assertUnchanged()

  // 4. Incomplete, empty, duplicate, or future sourceEventSeqs (on both append & replace)
  assert.throws(
    () => s.append('user/message', { content: 'missing ref' }, {
      surfaceOp: { kind: 'replace', startSeq: 1, endSeq: 1 },
      sourceEventSeqs: [],
    }),
    /must not be empty/,
  )
  assert.throws(
    () => s.append('user/message', { content: 'dup ref' }, {
      surfaceOp: { kind: 'replace', startSeq: 1, endSeq: 1 },
      sourceEventSeqs: [1, 1],
    }),
    /duplicate seq/,
  )
  assert.throws(
    () => s.append('user/message', { content: 'future ref' }, {
      surfaceOp: { kind: 'append' },
      sourceEventSeqs: [2],
    }),
    /earlier event/,
  )
  assert.throws(
    () => s.append('user/message', { content: 'missing shadowed' }, {
      surfaceOp: { kind: 'replace', startSeq: 1, endSeq: 1 },
      sourceEventSeqs: [0],
    }),
    /must cite shadowed seq 1/,
  )
  assertUnchanged()
})
