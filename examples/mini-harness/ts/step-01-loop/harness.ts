// Step 01: Append-only immutable Session log + minimal Turn / Step loop.

export type EventType =
  | 'system/message'
  | 'user/message'
  | 'assistant/message'
  | 'tool/call'
  | 'tool/result'
  | 'turn/start'
  | 'turn/end'

export interface SessionEvent<T extends Record<string, unknown> = Record<string, unknown>> {
  readonly seq: number
  readonly type: EventType
  readonly data: T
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

export function deepFreeze<T>(value: T): T {
  if (value !== null && typeof value === 'object' && !Object.isFrozen(value)) {
    Object.freeze(value)
    for (const v of Object.values(value as Record<string, unknown>)) {
      deepFreeze(v)
    }
  }
  return value
}

export class Session {
  private readonly log: SessionEvent[] = []

  append<T extends Record<string, unknown>>(type: EventType, data: T): SessionEvent<T> {
    // Clone input before committing and deep-freeze so neither caller nor return value can mutate the log.
    const event: SessionEvent<T> = deepFreeze({
      seq: this.log.length,
      type,
      data: structuredClone(data),
    })
    this.log.push(event)
    return event
  }

  events(): readonly SessionEvent[] {
    return Object.freeze([...this.log])
  }

  deriveMessages(): readonly ChatMessage[] {
    const out: ChatMessage[] = []
    for (const ev of this.log) {
      if (ev.type === 'system/message') {
        out.push(deepFreeze({ role: 'system', content: String(ev.data.content) }))
      } else if (ev.type === 'user/message') {
        out.push(deepFreeze({ role: 'user', content: String(ev.data.content) }))
      } else if (ev.type === 'assistant/message') {
        out.push(deepFreeze({
          role: 'assistant',
          content: String(ev.data.content ?? ''),
          toolCalls: structuredClone(ev.data.toolCalls as ToolCall[] | undefined),
        }))
      } else if (ev.type === 'tool/result') {
        out.push(deepFreeze({
          role: 'tool',
          content: String(ev.data.content ?? ''),
          toolCallId: String(ev.data.toolCallId),
          isError: Boolean(ev.data.isError),
        }))
      }
    }
    return Object.freeze(out)
  }
}

export async function runTurn(
  session: Session,
  userText: string,
  model: ModelFn,
  tools: Record<string, ToolExecutor>,
): Promise<string> {
  session.append('user/message', { content: userText })
  session.append('turn/start', {})

  try {
    while (true) {
      const reply = await model(session.deriveMessages())
      const calls = reply.toolCalls ?? []
      session.append('assistant/message', { content: reply.content, toolCalls: calls })

      if (calls.length === 0) {
        session.append('turn/end', { reason: 'completed' })
        return reply.content
      }

      for (const call of calls) {
        session.append('tool/call', { callId: call.id, name: call.name, arguments: call.arguments })
        const fn = tools[call.name]
        if (!fn) {
          session.append('tool/result', {
            toolCallId: call.id,
            content: `unknown tool: ${call.name}`,
            isError: true,
          })
          continue
        }
        try {
          const output = await fn(structuredClone(call.arguments))
          session.append('tool/result', { toolCallId: call.id, content: output, isError: false })
        } catch (err) {
          session.append('tool/result', {
            toolCallId: call.id,
            content: err instanceof Error ? err.message : String(err),
            isError: true,
          })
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
