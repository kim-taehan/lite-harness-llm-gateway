// 모델: 목록 + 서랍. 줄마다 상태 점·오늘 요청·첫 토큰 시간을 보이고, 서랍에서 연결 시험·고치기·일시정지·삭제를 한다.
// 일반 사용자는 목록만 본다

import { get, post, patch } from '../api.js'
import { t, formatNumber } from '../i18n.js'
import { el, field, modal, confirmDialog, badge, listDrawer, drawerPanel, facts, toolbar, stateLabel, loading, loadFailed, select, toast, toastError } from '../ui.js'

// 폐쇄망 업스트림: vLLM 등 OpenAI 호환 서버와 Ollama
const providers = () => [['openai', t('models.providerOpenai')], ['ollama', 'Ollama']]

export async function render(root, params, s) {
  const body = el('div', {}, loading())
  let stats = {}
  const view = listDrawer({ columns: columns(() => stats), empty: t('models.empty'), idOf: (m) => m.model_info.id, drawer: (m, close) => modelDrawer(m, s, stats, reload, close) })
  root.append(el('div', { class: 'page-head' }, el('div', {}, el('h1', {}, t('nav.models')), el('div', { class: 'sub' }, t('models.sub'))),
    s.isAdmin ? el('button', { class: 'btn primary', type: 'button', onclick: () => editModel(null, reload) }, t('models.add')) : null), body)
  async function reload() {
    try {
      const [data, today] = await Promise.all([get('/v2/model/info', { size: 100 }), get('/gateway/today')])
      stats = Object.fromEntries((today.models || []).map((m) => [m.model, m]))
      body.replaceChildren(view.node)
      view.set(data?.data || [])
    } catch (error) {
      body.replaceChildren(loadFailed(error, reload))
    }
  }
  await reload()
}

/** 상태: 일시정지 → 회색, 오늘 실패가 많으면 호박색, 그 밖은 정상 */
function modelState(m, stat) {
  if (m.model_info?.blocked) return ['', t('status.paused')]
  if (stat && stat.requests >= 5 && stat.failed / stat.requests >= 0.2) return ['warn', t('today.failing')]
  return ['ok', t('today.healthy')]
}

const ttft = (stat) => (stat?.avg_ttft_ms != null ? t('models.seconds', { s: (stat.avg_ttft_ms / 1000).toFixed(1) }) : '—')

function columns(statsOf) {
  return [
    { label: t('models.name'), render: (m) => el('div', {}, el('b', {}, m.model_name), el('div', { class: 'mono muted' }, m.litellm_params?.model || '')) },
    { label: t('common.status'), render: (m) => stateLabel(...modelState(m, statsOf()[m.model_name])) },
    { label: t('models.todayRequests'), class: 'num', render: (m) => formatNumber(statsOf()[m.model_name]?.requests || 0) },
    { label: t('models.firstToken'), class: 'num', render: (m) => ttft(statsOf()[m.model_name]) },
    { label: t('models.context'), class: 'num', render: (m) => (m.model_info?.max_input_tokens ? formatNumber(m.model_info.max_input_tokens) : '—') },
    { label: t('models.features'), render: (m) => [m.model_info?.supports_reasoning ? badge(t('models.reasoning')) : null, ' ', m.model_info?.supports_vision ? badge(t('models.vision')) : null] },
  ]
}

function modelDrawer(m, s, stats, reload, close) {
  const stat = stats[m.model_name] || { requests: 0, failed: 0, tokens: 0 }
  const paused = !!m.model_info?.blocked
  return drawerPanel({
    head: { title: m.model_name, sub: stateLabel(...modelState(m, stat)) }, onClose: close,
    sections: [
      { title: t('models.today'), body: facts([[t('models.todayRequests'), formatNumber(stat.requests)], [t('logs.failure'), formatNumber(stat.failed)], [t('logs.tokens'), formatNumber(stat.tokens)], [t('models.firstToken'), ttft(stat)]]) },
      {
        title: t('models.upstream'), body: facts([
          [t('models.provider'), m.litellm_params?.model], [t('models.apiBase'), el('span', { class: 'mono' }, m.litellm_params?.api_base || '—')],
          [t('models.maxInput'), m.model_info?.max_input_tokens ? formatNumber(m.model_info.max_input_tokens) : null],
          [t('models.maxOutput'), m.model_info?.max_output_tokens ? formatNumber(m.model_info.max_output_tokens) : null],
          [t('models.price'), price(m.model_info)],
        ]),
      },
    ],
    actions: s.isAdmin ? [
      { label: t('models.test'), onclick: (event) => testModel(m, event.currentTarget) },
      { label: t('common.edit'), onclick: () => editModel(m, reload) },
      { label: paused ? t('models.resume') : t('models.pause'), onclick: () => setPaused(m, !paused, reload) },
    ] : [],
    danger: s.isAdmin ? { label: t('models.delete'), onclick: () => removeModel(m, async () => {
      close()
      await reload()
    }) } : null,
  })
}

function price(info) {
  if (info?.input_cost_per_token == null && info?.output_cost_per_token == null) return '—'
  const perMillion = (v) => (v == null ? '—' : `$${+(v * 1e6).toFixed(4)}`)
  return t('models.priceValue', { input: perMillion(info.input_cost_per_token), output: perMillion(info.output_cost_per_token) })
}

/** 짧은 채팅 한 번으로 업스트림까지 닿는지 본다(관리자 세션의 사용량에 몇 토큰 남는다) */
async function testModel(m, button) {
  button.disabled = true
  const started = performance.now()
  try {
    await post('/v1/chat/completions', { model: m.model_name, max_tokens: 1, messages: [{ role: 'user', content: 'ping' }] })
    toast(t('models.testOk', { name: m.model_name, ms: Math.round(performance.now() - started) }))
  } catch (error) {
    toast(t('models.testFailed', { name: m.model_name, reason: error.message }), 'error')
  } finally {
    button.disabled = false
  }
}

async function setPaused(m, paused, reload) {
  try {
    await patch(`/model/${encodeURIComponent(m.model_info.id)}/update`, { blocked: paused })
    await reload()
  } catch (error) {
    toastError(error)
  }
}

async function removeModel(m, reload) {
  if (!(await confirmDialog(t('models.deleteConfirm', { name: m.model_name }), { confirmLabel: t('common.delete') }))) return
  try {
    await post('/model/delete', { id: m.model_info.id })
    await reload()
  } catch (error) {
    toastError(error)
  }
}

const numberOrNull = (input) => (input.value.trim() === '' ? null : Number(input.value))

function editModel(m, reload) {
  const params = m?.litellm_params || {}
  const info = m?.model_info || {}
  const [provider, upstream] = (params.model || 'openai/').split(/\/(.*)/s)
  const name = el('input', { required: true, value: m?.model_name || '', placeholder: 'qwen3.8-27b' })
  const providerSelect = select(providers(), provider)
  const upstreamName = el('input', { required: true, value: upstream || '', placeholder: t('models.upstreamNameHint') })
  const apiBase = el('input', { required: true, value: params.api_base || '', placeholder: 'http://10.0.0.5:8000/v1' })
  const apiKey = el('input', { type: 'password', autocomplete: 'off', placeholder: m ? t('models.apiKeyKeep') : t('models.apiKeyNone') })
  const maxInput = el('input', { type: 'number', min: '0', value: info.max_input_tokens ?? '' })
  const maxOutput = el('input', { type: 'number', min: '0', value: info.max_output_tokens ?? '' })
  const reasoning = el('input', { type: 'checkbox', checked: !!info.supports_reasoning })
  const vision = el('input', { type: 'checkbox', checked: !!info.supports_vision })
  const perMillion = (v) => (v == null ? '' : +(v * 1e6).toFixed(6))
  const inputPrice = el('input', { type: 'number', min: '0', step: 'any', value: perMillion(info.input_cost_per_token), placeholder: t('models.free') })
  const outputPrice = el('input', { type: 'number', min: '0', step: 'any', value: perMillion(info.output_cost_per_token), placeholder: t('models.free') })

  modal({
    title: m ? t('models.edit', { name: m.model_name }) : t('models.add'),
    body: el('div', {},
      field(t('models.name'), name, t('models.nameHint')),
      el('div', { class: 'row' }, field(t('models.provider'), providerSelect), field(t('models.upstreamName'), upstreamName)),
      field(t('models.apiBase'), apiBase),
      field(t('models.apiKey'), apiKey),
      el('div', { class: 'row' }, field(t('models.maxInput'), maxInput), field(t('models.maxOutput'), maxOutput)),
      el('div', { class: 'field' }, el('div', { class: 'checks' }, el('label', { class: 'check' }, reasoning, t('models.reasoning')), el('label', { class: 'check' }, vision, t('models.vision')))),
      el('details', { open: info.input_cost_per_token != null },
        el('summary', {}, t('models.priceTitle')),
        el('div', { class: 'row mt' }, field(t('models.inputPrice'), inputPrice), field(t('models.outputPrice'), outputPrice)))),
    actions: [
      { label: t('common.cancel') },
      {
        label: t('common.save'), kind: 'primary', submit: true, onclick: async () => {
          const litellmParams = { model: `${providerSelect.value}/${upstreamName.value.trim()}`, api_base: apiBase.value.trim() }
          // 비워 두면 지금 키를 그대로 둔다(키는 다시 보여 주지 않는다)
          if (apiKey.value) litellmParams.api_key = apiKey.value
          const toPerToken = (input) => (numberOrNull(input) == null ? null : numberOrNull(input) / 1e6)
          const modelInfo = {
            max_input_tokens: numberOrNull(maxInput), max_output_tokens: numberOrNull(maxOutput),
            supports_reasoning: reasoning.checked, supports_vision: vision.checked, mode: 'chat',
            input_cost_per_token: toPerToken(inputPrice), output_cost_per_token: toPerToken(outputPrice),
          }
          const bodyFields = { model_name: name.value.trim(), litellm_params: litellmParams, model_info: modelInfo }
          if (m) await patch(`/model/${encodeURIComponent(m.model_info.id)}/update`, bodyFields)
          else await post('/model/new', bodyFields)
          await reload()
          toast(t('common.saved'))
        },
      },
    ],
  })
}
