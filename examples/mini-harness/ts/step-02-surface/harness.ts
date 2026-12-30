// Step 02: Cumulative over Step 01 — adds Surface logical view, two-phase plan/apply,
// complete sourceEventSeqs validation, and node-0 system prompt protection.

export type EventType =
  | 'system/message'
  | 'user/message'
  | 'assistant/message'
  | 'tool/call'
  | 'tool/result'
  | 'turn/start'
  | 'turn/end'
  | 'compaction/summary'

export type SurfaceOp =
  | { readonly kind: 'append' }
  | { readonly kind: 'replace'; readonly startSeq: number; readonly endSeq: number }

export interface SessionEvent<T extends Record<string, unknown> = Record<string, unknown>> {
  readonly seq: number
  readonly type: EventType
  readonly data: T
  readonly surfaceOp?: SurfaceOp
  readonly sourceEventSeqs?: readonly number[]
}

export interface ToolCall {
  readonly id: string
  readonly name: string
  readonly arguments: Record<string, unknown>
}

export interface ChatMessage {
  readonly role: 'system' | 'user' | 'assistant' | 'tool'
  readonly content: string
  readonly toolCalls?: readonly ToolCall[]
  readonly toolCallId?: string
  readonly isError?: boolean
}

export type ModelFn = (messages: readonly ChatMessage[]) => Promise<{
  content: string
  toolCalls?: ToolCall[]
}>

export type ToolExecutor = (args: Record<string, unknown>) => Promise<string>

const MESSAGE_TYPES = new Set<EventType>([
  'system/message',
  'user/message',
  'assistant/message',
  'tool/result',
])

export function deepFreeze<T>(value: T): T {
  if (value !== null && typeof value === 'object' && !Object.isFrozen(value)) {
    Object.freeze(value)
    for (const v of Object.values(value as Record<string, unknown>)) {
      deepFreeze(v)
    }
  }
  return value
}

interface SurfacePlan {
  readonly nextNodes: readonly number[]
  readonly bumpGeneration: boolean
}

function validateSourceEventSeqs(
  sourceEventSeqs: readonly number[] | undefined,
  nextSeq: number,
): Set<number> | undefined {
  if (sourceEventSeqs === undefined) return undefined
  if (sourceEventSeqs.length === 0) {
    throw new Error('sourceEventSeqs must not be empty when provided')
  }
  const seen = new Set<number>()
  for (const seq of sourceEventSeqs) {
    if (!Number.isInteger(seq) || seq < 0 || seq >= nextSeq) {
      throw new Error(`sourceEventSeqs entry ${seq} must reference an earlier event in [0, ${nextSeq})`)
    }
    if (seen.has(seq)) {
      throw new Error(`sourceEventSeqs contains duplicate seq ${seq}`)
    }
    seen.add(seq)
  }
  return seen
}

export class Surface {
  private nodes: number[] = []
  private _contentGeneration = 0

  get contentGeneration(): number {
    return this._contentGeneration
  }

  activeNodes(): readonly number[] {
    return Object.freeze([...this.nodes])
  }

  // Phase 1: pure validation against current state; throws before any mutation.
  plan(event: SessionEvent, log: readonly SessionEvent[]): SurfacePlan {
    const isMessage = MESSAGE_TYPES.has(event.type)
    const sourceSet = validateSourceEventSeqs(event.sourceEventSeqs, event.seq)

    if (isMessage && !event.surfaceOp) {
      throw new Error(`message event "${event.type}" requires explicit surfaceOp`)
    }
    if (!isMessage && event.surfaceOp) {
      throw new Error(`non-message event "${event.type}" must not declare surfaceOp`)
    }
    if (!event.surfaceOp) {
      return { nextNodes: this.nodes, bumpGeneration: false }
    }
    if (event.surfaceOp.kind === 'append') {
      return { nextNodes: [...this.nodes, event.seq], bumpGeneration: false }
    }

    const { startSeq, endSeq } = event.surfaceOp
    const startIdx = this.nodes.indexOf(startSeq)
    const endIdx = this.nodes.indexOf(endSeq)
    if (startIdx < 0 || endIdx < 0 || startIdx > endIdx) {
      throw new Error(`invalid replace range [${startSeq}..${endSeq}]`)
    }

    const shadowedSeqs = this.nodes.slice(startIdx, endIdx + 1)
    // Protect system prompt at node 0: only a single-node system/message rewrite may replace it.
    if (startIdx === 0 && log[this.nodes[0]!]?.type === 'system/message') {
      if (event.type !== 'system/message' || shadowedSeqs.length !== 1) {
        throw new Error('node 0 system/message may be rewritten only by a system/message over that node alone')
      }
    }

    if (!sourceSet) {
      throw new Error('replace requires sourceEventSeqs covering every shadowed node')
    }
    for (const shadowed of shadowedSeqs) {
      if (!sourceSet.has(shadowed)) {
        throw new Error(`replace must cite shadowed seq ${shadowed} in sourceEventSeqs`)
      }
    }

    const nextNodes = [...this.nodes]
    nextNodes.splice(startIdx, shadowedSeqs.length, event.seq)
    return { nextNodes, bumpGeneration: true }
  }

  // Phase 2: commit validated plan.
  apply(plan: SurfacePlan): void {
    this.nodes = [...plan.nextNodes]
    if (plan.bumpGeneration) this._contentGeneration += 1
  }
}

export class Session {
  private readonly log: SessionEvent[] = []
  readonly surface = new Surface()

  append<T extends Record<string, unknown>>(
    type: EventType,
    data: T,
    opts?: { surfaceOp?: SurfaceOp; sourceEventSeqs?: number[] },
  ): SessionEvent<T> {
    const event: SessionEvent<T> = deepFreeze({
      seq: this.log.length,
      type,
      data: structuredClone(data),
      ...(opts?.surfaceOp ? { surfaceOp: structuredClone(opts.surfaceOp) } : {}),
      ...(opts?.sourceEventSeqs !== undefined ? { sourceEventSeqs: [...opts.sourceEventSeqs] } : {}),
    })
    const plan = this.surface.plan(event, this.log)
    this.log.push(event)
    this.surface.apply(plan)
    return event
  }

  events(): readonly SessionEvent[] {
    return Object.freeze([...this.log])
  }

  deriveMessages(): readonly ChatMessage[] {
    return Object.freeze(
      this.surface.activeNodes().map((seq) => {
        const ev = this.log[seq]!
        if (ev.type === 'system/message') return deepFreeze({ role: 'system', content: String(ev.data.content) })
        if (ev.type === 'user/message') return deepFreeze({ role: 'user', content: String(ev.data.content) })
        if (ev.type === 'assistant/message') {
          return deepFreeze({
            role: 'assistant',
            content: String(ev.data.content ?? ''),
            toolCalls: structuredClone(ev.data.toolCalls as ToolCall[] | undefined),
          })
        }
        return deepFreeze({
          role: 'tool',
          content: String(ev.data.content ?? ''),
          toolCallId: String(ev.data.toolCallId),
          isError: Boolean(ev.data.isError),
        })
      }),
    )
  }
}

export async function runTurn(
  session: Session,
  userText: string,
  model: ModelFn,
  tools: Record<string, ToolExecutor>,
): Promise<string> {
  session.append('user/message', { content: userText }, { surfaceOp: { kind: 'append' } })
  session.append('turn/start', {})
  try {
    while (true) {
      const reply = await model(session.deriveMessages())
      const calls = reply.toolCalls ?? []
      session.append('assistant/message', { content: reply.content, toolCalls: calls }, { surfaceOp: { kind: 'append' } })
      if (calls.length === 0) {
        session.append('turn/end', { reason: 'completed' })
        return reply.content
      }
      for (const call of calls) {
        const callEv = session.append('tool/call', { callId: call.id, name: call.name, arguments: call.arguments })
        const fn = tools[call.name]
        if (!fn) {
          session.append(
            'tool/result',
            { toolCallId: call.id, content: `unknown tool: ${call.name}`, isError: true },
            { surfaceOp: { kind: 'append' }, sourceEventSeqs: [callEv.seq] },
          )
          continue
        }
        try {
          const output = await fn(structuredClone(call.arguments))
          session.append(
            'tool/result',
            { toolCallId: call.id, content: output, isError: false },
            { surfaceOp: { kind: 'append' }, sourceEventSeqs: [callEv.seq] },
          )
        } catch (err) {
          session.append(
            'tool/result',
            { toolCallId: call.id, content: err instanceof Error ? err.message : String(err), isError: true },
            { surfaceOp: { kind: 'append' }, sourceEventSeqs: [callEv.seq] },
          )
        }
      }
    }
  } catch (err) {
    session.append('turn/end', {
      reason: 'error',
      error: err instanceof Error ? err.message : String(err),
    })
    throw err
  }
}
