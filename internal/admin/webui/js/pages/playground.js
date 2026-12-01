// Playground: 채팅(모델 하나와 대화)과 비교(같은 질문을 모델 2~3개에 동시에). 한도·가드레일 오류는 받은 그대로 보여 준다.
// 대화는 이 화면에만 있고 저장하지 않는다

import { t } from '../i18n.js'
import { el, field, select, pageHead } from '../ui.js'
import { loadModelNames } from '../forms.js'
import { streamChat } from '../chatstream.js'

const MAX_COMPARE = 3

export async function render(root, params) {
  const names = await loadModelNames()
  const mode = params.get('mode') === 'compare' ? 'compare' : 'chat'
  const tabs = el('div', { class: 'tabs' },
    el('a', { href: '#/playground', class: mode === 'chat' ? 'active' : '' }, t('playground.chat')),
    el('a', { href: '#/playground?mode=compare', class: mode === 'compare' ? 'active' : '' }, t('playground.compare')))

  const system = el('textarea', { rows: 2, placeholder: t('chat.systemHint') })
  const guardrails = el('input', { placeholder: t('chat.guardrailsHint') })
  const settings = () => ({
    system: system.value.trim(),
    guardrails: guardrails.value.split(',').map((g) => g.trim()).filter(Boolean),
  })

  // 비교는 칸마다 모델 하나, 채팅은 칸 하나
  const columns = []
  const grid = el('div', { class: `pg-grid cols-${mode === 'compare' ? 2 : 1}` })
  const addColumn = (model) => {
    const column = makeColumn(names, model, () => {
      columns.splice(columns.indexOf(column), 1)
      column.node.remove()
      relayout()
    }, mode === 'compare')
    columns.push(column)
    grid.append(column.node)
    relayout()
  }
  const addButton = el('button', { class: 'btn small', type: 'button', onclick: () => addColumn(names[columns.length % names.length]) }, t('playground.addModel'))
  const relayout = () => {
    grid.className = `pg-grid cols-${columns.length}`
    addButton.classList.toggle('hidden', mode !== 'compare' || columns.length >= MAX_COMPARE)
  }
  addColumn(names[0])
  if (mode === 'compare' && names.length > 1) addColumn(names[1])

  const input = el('textarea', { rows: 3, placeholder: t('chat.placeholder') })
  const send = el('button', { class: 'btn primary', type: 'submit' }, t('chat.send'))
  const stop = el('button', { class: 'btn hidden', type: 'button' }, t('chat.stop'))
  const clear = el('button', { class: 'btn ghost', type: 'button', onclick: () => columns.forEach((c) => c.clear()) }, t('chat.clear'))
  const form = el('form', { class: 'chat-input' }, input, el('div', { class: 'toolbar' }, send, stop, clear, addButton))
  let controller = null
  stop.addEventListener('click', () => controller?.abort())
  input.addEventListener('keydown', (event) => {
    if (event.key === 'Enter' && !event.shiftKey && !event.isComposing) {
      event.preventDefault()
      form.requestSubmit()
    }
  })
  form.addEventListener('submit', async (event) => {
    event.preventDefault()
    const text = input.value.trim()
    if (!text || controller) return
    input.value = ''
    controller = new AbortController()
    send.disabled = true
    stop.classList.remove('hidden')
    await Promise.all(columns.map((c) => c.ask(text, settings(), controller.signal)))
    controller = null
    send.disabled = false
    stop.classList.add('hidden')
    input.focus()
  })

  root.append(pageHead(t('nav.playground')), tabs,
    el('details', { class: 'card' }, el('summary', {}, t('playground.options')),
      el('div', { class: 'mt' }, field(t('chat.system'), system), field(t('chat.guardrails'), guardrails))),
    grid, el('div', { class: 'card mt' }, form))
  input.focus()
}

/** 대화 칸 하나: 모델 고르기 + 대화 기록. ask() 는 기록에 질문을 더해 보내고 답을 그린다 */
function makeColumn(names, model, onRemove, removable) {
  const picker = select(names.map((n) => [n, n]), model)
  const log = el('div', { class: 'chat-log' }, el('div', { class: 'empty' }, t('chat.empty')))
  let history = []
  const head = el('div', { class: 'pg-head' }, picker,
    removable ? el('button', { class: 'btn small ghost', type: 'button', onclick: onRemove }, '✕') : null)
  const node = el('div', { class: 'card pg-col' }, head, log)

  const clear = () => {
    history = []
    log.replaceChildren(el('div', { class: 'empty' }, t('chat.empty')))
  }
  // 모델을 바꾸면 대화를 새로 시작한다(다른 모델의 답을 이어 받지 않게)
  picker.addEventListener('change', clear)

  const ask = async (text, { system, guardrails }, signal) => {
    log.querySelector('.empty')?.remove()
    history.push({ role: 'user', content: text })
    log.append(el('div', { class: 'msg user' }, text))
    const reasoning = el('div', { class: 'reasoning hidden' })
    const answer = el('div', { class: 'msg-text' })
    const meta = el('div', { class: 'msg-meta muted' })
    const bubble = el('div', { class: 'msg assistant' }, reasoning, answer, meta)
    log.append(bubble)
    try {
      const result = await streamChat({
        model: picker.value, guardrails, signal,
        messages: [...(system ? [{ role: 'system', content: system }] : []), ...history],
        onDelta: ({ content, reasoning: thought }) => {
          if (thought) {
            reasoning.classList.remove('hidden')
            reasoning.append(thought)
          }
          if (content) answer.append(content)
          log.scrollTop = log.scrollHeight
        },
      })
      history.push({ role: 'assistant', content: result.text })
      meta.textContent = t('chat.meta', {
        ms: Math.round(result.ms), first: result.firstTokenMs == null ? '—' : Math.round(result.firstTokenMs),
        tokens: result.usage ? result.usage.total_tokens : '—',
      })
    } catch (error) {
      history.pop() // 실패한 질문은 다음 요청에 넣지 않는다
      bubble.classList.add('error')
      answer.append(error.name === 'AbortError' ? t('chat.stopped') : error.message)
    }
  }
  return { node, ask, clear }
}
