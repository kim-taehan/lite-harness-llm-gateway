// 채팅 스트리밍 한 번. Playground 의 채팅·비교가 같이 쓴다

import { api, errorMessage } from './api.js'

/**
 * /v1/chat/completions 를 스트리밍으로 부른다. 조각마다 onDelta({content, reasoning}) 를 부르고,
 * 끝나면 {text, ms, firstTokenMs, usage} 를 돌려준다. 실패하면 서버가 준 사유로 Error 를 던진다(한도·가드레일 오류를 그대로 보이려고)
 */
export async function streamChat({ model, messages, guardrails, signal, onDelta }) {
  const started = performance.now()
  const res = await api('POST', '/v1/chat/completions', {
    raw: true, signal,
    body: { model, messages, stream: true, stream_options: { include_usage: true }, ...(guardrails?.length ? { guardrails } : {}) },
  })
  if (!res.ok) {
    const raw = await res.text()
    let body = raw
    try {
      body = JSON.parse(raw)
    } catch {
      // 본문이 JSON 이 아니다 — 글 그대로
    }
    throw new Error(`HTTP ${res.status}: ${errorMessage(body, res.status)}`)
  }
  let text = ''
  let usage = null
  let firstTokenMs = null
  await readEvents(res.body, (chunk) => {
    const delta = chunk.choices?.[0]?.delta || {}
    const reasoning = delta.reasoning_content || delta.reasoning || ''
    const content = delta.content || ''
    if ((content || reasoning) && firstTokenMs == null) firstTokenMs = performance.now() - started
    if (content) text += content
    if (content || reasoning) onDelta({ content, reasoning })
    if (chunk.usage) usage = chunk.usage
  })
  return { text, ms: performance.now() - started, firstTokenMs, usage }
}

/** SSE 본문을 줄 단위로 읽어 data: 의 JSON 을 넘긴다. 조각 경계에서 글자가 잘리지 않게 stream 디코딩을 한다 */
async function readEvents(stream, onChunk) {
  const reader = stream.getReader()
  const decoder = new TextDecoder()
  let buffer = ''
  for (;;) {
    const { value, done } = await reader.read()
    if (done) break
    buffer += decoder.decode(value, { stream: true })
    let newline
    while ((newline = buffer.indexOf('\n')) >= 0) {
      const line = buffer.slice(0, newline).trim()
      buffer = buffer.slice(newline + 1)
      if (!line.startsWith('data:')) continue
      const data = line.slice(5).trim()
      if (data === '[DONE]') return
      let chunk
      try {
        chunk = JSON.parse(data)
      } catch {
        continue // 깨진 줄은 건너뛴다
      }
      if (chunk.error) throw new Error(errorMessage(chunk, 500))
      onChunk(chunk)
    }
  }
}
