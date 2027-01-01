// 모델: 목록 + 서랍. 줄마다 상태 점·오늘 요청·첫 토큰 시간을 보이고, 서랍에서 연결 시험·고치기·일시정지·삭제를 한다.
// 일반 사용자는 목록만 본다

import { get, post, patch } from '../api.js'
import { t, formatNumber, formatMoney } from '../i18n.js'
import { el, field, modal, confirmDialog, badge, listDrawer, drawerPanel, facts, toolbar, stateLabel, loading, loadFailed, select, table, toast, toastError, meter } from '../ui.js'
import { lastDays, dayBars } from '../trend.js'

const TOP_USERS = 3

// 폐쇄망 업스트림: vLLM 등 OpenAI 호환 서버와 Ollama
const providers = () => [['openai', t('models.providerOpenai')], ['ollama', 'Ollama']]

export async function render(root, params, s) {
  const body = el('div', {}, loading())
  let stats = {}
  const view = listDrawer({ columns: columns(s, () => stats), empty: t('models.empty'), idOf: (m) => m.model_info.id, drawer: (m, close) => modelDrawer(m, s, stats, reload, close) })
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

/** 단가를 정하지 않은 모델. 0 은 무료로 정한 값이라 다르다. 임베딩은 출력 토큰이 없어 입력 단가만 본다 */
function priceMissing(info) {
  return info?.input_cost_per_token == null || (info.output_cost_per_token == null && info.mode !== 'embedding')
}

function columns(s, statsOf) {
  return [
    { label: t('models.name'), render: (m) => el('div', {}, el('b', {}, m.model_name), s.isAdmin && priceMissing(m.model_info) ? [' ', badge(t('models.priceMissing'), 'warn')] : null, el('div', { class: 'mono muted' }, m.litellm_params?.model || '')) },
    { label: t('common.status'), render: (m) => stateLabel(...modelState(m, statsOf()[m.model_name])) },
    { label: t('models.todayRequests'), class: 'num', render: (m) => formatNumber(statsOf()[m.model_name]?.requests || 0) },
    { label: t('models.firstToken'), class: 'num', render: (m) => ttft(statsOf()[m.model_name]) },
    { label: t('models.context'), class: 'num', render: (m) => (m.model_info?.max_input_tokens ? formatNumber(m.model_info.max_input_tokens) : '—') },
    { label: t('models.features'), render: (m) => [m.model_info?.supports_reasoning ? badge(t('models.reasoning')) : null, ' ', m.model_info?.supports_vision ? badge(t('models.vision')) : null, ' ', m.model_info?.supports_function_calling ? badge(t('models.functionCalling')) : null] },
  ]
}

function modelDrawer(m, s, stats, reload, close) {
  const stat = stats[m.model_name] || { requests: 0, failed: 0, tokens: 0 }
  const paused = !!m.model_info?.blocked
  return drawerPanel({
    head: { title: m.model_name, sub: stateLabel(...modelState(m, stat)) }, onClose: close,
    sections: [
      { title: t('models.today'), body: facts([[t('models.todayRequests'), formatNumber(stat.requests)], [t('logs.failure'), formatNumber(stat.failed)], [t('logs.tokens'), formatNumber(stat.tokens)], [t('models.firstToken'), ttft(stat)]]) },
      s.canViewAll ? weekSection(m.model_name) : null,
      {
        title: t('models.upstream'), body: [facts([
          [t('models.provider'), m.litellm_params?.model], [t('models.apiBase'), el('span', { class: 'mono' }, m.litellm_params?.api_base || '—')],
          [t('models.maxInput'), m.model_info?.max_input_tokens ? formatNumber(m.model_info.max_input_tokens) : null],
          [t('models.maxOutput'), m.model_info?.max_output_tokens ? formatNumber(m.model_info.max_output_tokens) : null],
          [t('models.price'), price(m.model_info)],
        ]), s.isAdmin && priceMissing(m.model_info) ? el('p', {}, badge(t('models.priceMissing'), 'warn'), ' ', t('models.priceMissingHint')) : null],
      },
    ],
    actions: s.isAdmin ? [
      { label: t('models.test'), onclick: (event) => testModel(m, event.currentTarget) },
      isChat(m.model_info) ? { label: t('models.check'), onclick: (event) => checkModel(m, event.currentTarget, reload) } : null,
      { label: t('common.edit'), onclick: () => editModel(m, reload) },
      { label: paused ? t('models.resume') : t('models.pause'), onclick: () => setPaused(m, !paused, reload) },
    ] : [],
    danger: s.isAdmin ? { label: t('models.delete'), onclick: () => removeModel(m, async () => {
      close()
      await reload()
    }) } : null,
  })
}

/**
 * 최근 7일(UTC 날짜) 이 모델의 요청·실패율·토큰·걸린 시간·첫 토큰, 날짜별 막대, 많이 쓴 사람.
 * 일반 사용자에게는 자기 것만 오므로 모두를 보는 관리자에게만 보인다
 */
function weekSection(model) {
  const body = el('div', { class: 'trend' }, loading())
  async function load() {
    body.replaceChildren(loading())
    const dates = lastDays(7)
    const range = { start_date: dates[0], end_date: dates.at(-1), model }
    try {
      // 사람 목록은 서버가 금액순으로 주므로(단가 0 이면 순서가 없다) 넉넉히 받아 토큰순으로 다시 고른다
      const [daily, people, week] = await Promise.all([
        get('/user/daily/activity/aggregated', range),
        get('/user/daily/activity/aggregated/users', { ...range, limit: 100 }),
        get('/gateway/today', { days: 7 }),
      ])
      const ttftStat = (week.models || []).find((s) => s.model === model)
      body.replaceChildren(...weekBody(daily?.results || [], dates, people?.users || [], ttftStat))
    } catch (error) {
      body.replaceChildren(loadFailed(error, load))
    }
  }
  load()
  return { title: t('today.range7'), body }
}

function weekBody(results, dates, people, ttftStat) {
  const byDate = Object.fromEntries(results.map((r) => [r.date, r.metrics || {}]))
  const days = dates.map((date) => ({ date, tokens: byDate[date]?.total_tokens || 0, requests: byDate[date]?.api_requests || 0 }))
  const sum = (name) => results.reduce((total, r) => total + (r.metrics?.[name] || 0), 0)
  const requests = sum('api_requests')
  if (!requests) return [el('p', { class: 'muted m0' }, t('trend.empty'))]
  const tokens = sum('total_tokens')
  const timed = sum('timed_requests')
  const latency = timed ? t('models.seconds', { s: (sum('total_response_time_ms') / timed / 1000).toFixed(1) }) : '—'
  return [
    facts([
      [t('today.requests'), formatNumber(requests)],
      [t('models.failureRate'), t('today.share', { pct: ((sum('failed_requests') / requests) * 100).toFixed(1) })],
      [t('logs.tokens'), formatNumber(tokens)],
      [t('models.avgLatency'), latency],
      [t('models.firstToken'), ttft(ttftStat)],
    ]),
    dayBars(days),
    topPeople(people, tokens),
  ]
}

/** 이 모델을 많이 쓴 사람(토큰순). 사람 없는 키(팀 키)는 한 줄로 묶여 온다 */
function topPeople(people, total) {
  const rows = people.filter((u) => u.total_tokens > 0).sort((a, b) => b.total_tokens - a.total_tokens).slice(0, TOP_USERS)
  if (!rows.length || !total) return null
  return el('div', { class: 'trend-models' }, el('h4', {}, t('today.topPeople')),
    rows.map((u) => {
      const name = u.user_email || u.user_alias || u.user_id || t('models.noOwner')
      return el('div', { class: 'trend-model' }, el('span', { class: 'name', title: name }, name),
        meter(u.total_tokens, null, { relativeTo: total, right: t('today.share', { pct: Math.round((u.total_tokens / total) * 100) }) }))
    }))
}

function price(info) {
  if (info?.input_cost_per_token == null && info?.output_cost_per_token == null) return '—'
  const perMillion = (v) => (v == null ? '—' : formatMoney(v * 1e6))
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

const isChat = (info) => !info?.mode || info.mode === 'chat'

const CHECK_STATES = { supported: ['ok', 'models.checkSupported'], unsupported: ['danger', 'models.checkUnsupported'], unknown: ['warn', 'models.checkUnknown'] }
const CHECK_REASONS = {
  rejected: 'models.reasonRejected', failed: 'models.reasonFailed', truncated: 'models.reasonTruncated', one_chunk: 'models.reasonOneChunk', empty: 'models.reasonEmpty',
  wrong_answer: 'models.reasonWrongAnswer', no_tool_call: 'models.reasonNoToolCall', no_reasoning: 'models.reasonNoReasoning', ignored: 'models.reasonIgnored',
}

/** 기능마다 실제로 불러 보고 결과를 보인다. 설정은 관리자가 반영을 눌러야 바뀐다. 길면 1분 넘게 걸린다 */
async function checkModel(m, button, reload) {
  button.disabled = true
  button.textContent = t('models.checking')
  try {
    showCheck(m, await post(`/gateway/models/${encodeURIComponent(m.model_info.id)}/check`), reload)
  } catch (error) {
    toastError(error)
  } finally {
    button.disabled = false
    button.textContent = t('models.check')
  }
}

function showCheck(m, result, reload) {
  const info = m.model_info
  const changes = checkChanges(info, result)
  const names = Object.keys(changes).map((key) => CHECK_SETTINGS[key]()).join(', ')
  const results = [result.streaming, result.vision, result.function_calling, result.reasoning, ...Object.values(result.efforts)]
  const unknown = results.some((r) => r.status === 'unknown')
  modal({
    title: t('models.checkTitle', { name: m.model_name }),
    wide: true,
    body: el('div', {},
      el('p', { class: 'muted' }, t('models.checkLead')),
      table({
        columns: [
          { label: t('models.features'), render: (r) => r.label },
          { label: t('common.status'), render: (r) => badge(t(CHECK_STATES[r.status][1]), CHECK_STATES[r.status][0]) },
          { label: t('models.checkSaved'), render: (r) => (r.saved == null ? '—' : r.saved ? t('models.checkSupported') : t('models.checkUnsupported')) },
          { label: '', class: 'check-detail', render: (r) => [r.reason ? el('div', {}, t(CHECK_REASONS[r.reason])) : null, r.detail ? el('div', { class: 'mono muted' }, r.detail) : null] },
        ],
        rows: [
          { label: t('models.checkStreaming'), ...result.streaming },
          { label: t('models.vision'), saved: !!info.supports_vision, ...result.vision },
          { label: t('models.functionCalling'), saved: !!info.supports_function_calling, ...result.function_calling },
          { label: t('models.reasoning'), saved: !!info.supports_reasoning, ...result.reasoning },
        ],
      }),
      result.reasoning_efforts.length ? [
        el('p', {}, t('models.checkEfforts'), ': ', result.reasoning_efforts.map((e) => [badge(e), ' '])),
        el('p', { class: 'hint' }, t('models.checkEffortsHint'))] : null,
      names ? el('p', {}, t('models.checkChanges', { names })) : unknown ? null : el('p', { class: 'muted' }, t('models.checkSame'))),
    actions: [
      { label: t('common.close') },
      names ? {
        label: t('models.checkApply'), kind: 'primary', submit: true, onclick: async () => {
          await patch(`/model/${encodeURIComponent(info.id)}/update`, { model_info: changes })
          await reload()
          toast(t('common.saved'))
        },
      } : null,
    ].filter(Boolean),
  })
}

const CHECK_SETTINGS = {
  supports_vision: () => t('models.vision'), supports_function_calling: () => t('models.functionCalling'),
  supports_reasoning: () => t('models.reasoning'), reasoning_effort_levels: () => t('models.reasoningEfforts'),
}

/** 점검 결과와 다른 설정. 확인하지 못한 것은 지금 설정을 그대로 둔다 */
function checkChanges(info, result) {
  const changes = {}
  for (const [key, r] of [['supports_vision', result.vision], ['supports_function_calling', result.function_calling], ['supports_reasoning', result.reasoning]]) {
    if (r.status !== 'unknown' && (r.status === 'supported') !== !!info[key]) changes[key] = r.status === 'supported'
  }
  const sure = result.reasoning.status === 'supported' && Object.values(result.efforts).every((r) => r.status !== 'unknown')
  const saved = Array.isArray(info.reasoning_effort_levels) ? info.reasoning_effort_levels : []
  const same = saved.length === result.reasoning_efforts.length && saved.every((e) => result.reasoning_efforts.includes(e))
  if (sure && !same) changes.reasoning_effort_levels = result.reasoning_efforts.length ? result.reasoning_efforts : null
  return changes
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

// litellm REASONING_EFFORT 의 이름과 순서(서버 inference/reasoningeffort.go 와 같다)
const REASONING_EFFORTS = ['none', 'minimal', 'low', 'medium', 'high', 'xhigh', 'max']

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
  // 받는 추론 강도(litellm model_info.reasoning_effort_levels). 데스크탑이 /model_group/info 에서 읽어 단계 선택지로 쓴다
  const savedEfforts = Array.isArray(info.reasoning_effort_levels) ? info.reasoning_effort_levels : []
  const effortChecks = REASONING_EFFORTS.map((name) => el('input', { type: 'checkbox', value: name, checked: savedEfforts.includes(name) }))
  const functionCalling = el('input', { type: 'checkbox', checked: !!info.supports_function_calling })
  const effortsField = el('div', { class: 'field' },
    el('label', {}, t('models.reasoningEfforts')),
    el('div', { class: 'checks' }, effortChecks.map((box) => el('label', { class: 'check' }, box, box.value))),
    el('div', { class: 'hint' }, t('models.reasoningEffortsHint')))
  // .field 가 display:flex 라 hidden 속성은 먹지 않는다. 공용 .hidden 클래스로 숨긴다
  const showEfforts = () => effortsField.classList.toggle('hidden', !reasoning.checked)
  reasoning.addEventListener('change', showEfforts)
  showEfforts()
  const perMillion = (v) => (v == null ? '' : +(v * 1e6).toFixed(6))
  const inputPrice = el('input', { type: 'number', min: '0', step: 'any', value: perMillion(info.input_cost_per_token), placeholder: t('models.priceMissing') })
  const outputPrice = el('input', { type: 'number', min: '0', step: 'any', value: perMillion(info.output_cost_per_token), placeholder: t('models.priceMissing') })
  const cachedPrice = el('input', { type: 'number', min: '0', step: 'any', value: perMillion(info.cache_read_input_token_cost) })

  modal({
    title: m ? t('models.edit', { name: m.model_name }) : t('models.add'),
    body: el('div', {},
      field(t('models.name'), name, t('models.nameHint')),
      el('div', { class: 'row' }, field(t('models.provider'), providerSelect), field(t('models.upstreamName'), upstreamName)),
      field(t('models.apiBase'), apiBase),
      field(t('models.apiKey'), apiKey),
      el('div', { class: 'row' }, field(t('models.maxInput'), maxInput), field(t('models.maxOutput'), maxOutput)),
      el('div', { class: 'field' }, el('div', { class: 'checks' }, el('label', { class: 'check' }, reasoning, t('models.reasoning')), el('label', { class: 'check' }, vision, t('models.vision')), el('label', { class: 'check' }, functionCalling, t('models.functionCalling')))),
      effortsField,
      el('details', { open: info.input_cost_per_token != null },
        el('summary', {}, t('models.priceTitle')),
        el('div', { class: 'row mt' }, field(t('models.inputPrice'), inputPrice), field(t('models.outputPrice'), outputPrice)),
        field(t('models.cachedPrice'), cachedPrice, t('models.cachedPriceHint')))),
    actions: [
      { label: t('common.cancel') },
      {
        label: t('common.save'), kind: 'primary', submit: true, onclick: async () => {
          const litellmParams = { model: `${providerSelect.value}/${upstreamName.value.trim()}`, api_base: apiBase.value.trim() }
          // 비워 두면 지금 키를 그대로 둔다(키는 다시 보여 주지 않는다)
          if (apiKey.value) litellmParams.api_key = apiKey.value
          const toPerToken = (input) => (numberOrNull(input) == null ? null : numberOrNull(input) / 1e6)
          const efforts = effortChecks.filter((box) => box.checked).map((box) => box.value)
          const modelInfo = {
            max_input_tokens: numberOrNull(maxInput), max_output_tokens: numberOrNull(maxOutput),
            supports_reasoning: reasoning.checked, supports_vision: vision.checked, supports_function_calling: functionCalling.checked, mode: info.mode || 'chat',
            // 고르지 않았으면 키를 지운다(null). 그러면 데스크탑은 그 모델을 기본 강도로만 쓴다
            reasoning_effort_levels: reasoning.checked && efforts.length ? efforts : null,
            input_cost_per_token: toPerToken(inputPrice), output_cost_per_token: toPerToken(outputPrice),
            cache_read_input_token_cost: toPerToken(cachedPrice),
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
