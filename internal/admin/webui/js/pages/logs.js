// 요청 로그: 기간·상태·모델로 거르고, 줄을 누르면 한 건의 자세한 값을 본다. 일반 사용자는 자기 요청만 받는다(API 가 거른다).
// 본문(질문·답)은 기본으로 저장하지 않는다(설계 7장)

import { get, getAllPages } from '../api.js'
import { t, formatNumber, formatDateTime } from '../i18n.js'
import { el, modal, table, select, stateLabel, loading, loadFailed } from '../ui.js'
import { loadModelNames } from '../forms.js'

const PAGE_SIZE = 50

/** API 가 받는 형식 "YYYY-MM-DD HH:MM:SS"(UTC) */
function utc(date) {
  return date.toISOString().slice(0, 19).replace('T', ' ')
}

// 로그에는 user_id 만 오는 일이 많아 관리자 화면에서는 이메일로 바꿔 보여 준다
let emails = {}

async function loadEmails(s) {
  emails = {}
  if (!s.canViewAll) return
  try {
    for (const u of await getAllPages('/user/list', {}, { list: 'users', size: 'page_size' })) emails[u.user_id] = u.user_email
  } catch {
    // 못 읽으면 ID 를 그대로 보여 준다
  }
}

export async function render(root, params, s) {
  await loadEmails(s)
  const range = select([['1', t('logs.last24h')], ['7', t('logs.last7d')], ['30', t('logs.last30d')]], '1')
  const status = select([['', t('logs.allStatus')], ['success', t('logs.success')], ['failure', t('logs.failure')]], params.get('status') || '')
  const model = select([['', t('logs.allModels')], ...(await loadModelNames()).map((name) => [name, name])], '')
  const body = el('div', {}, loading())
  const pager = el('div', { class: 'toolbar mt' })
  let page = 1
  for (const input of [range, status, model]) {
    input.addEventListener('change', () => {
      page = 1
      reload()
    })
  }
  root.append(el('div', { class: 'toolbar' }, range, status, model), body, pager)

  async function reload() {
    const end = new Date()
    const start = new Date(end.getTime() - Number(range.value) * 86400_000)
    try {
      const data = await get('/spend/logs/ui', {
        start_date: utc(start), end_date: utc(end), page, page_size: PAGE_SIZE,
        status_filter: status.value, model_group: model.value,
      })
      body.replaceChildren(table({ rows: data?.data || [], empty: t('logs.empty'), columns: columns(), onRowClick: showDetail }))
      drawPager(data)
    } catch (error) {
      body.replaceChildren(loadFailed(error, reload))
      pager.replaceChildren()
    }
  }
  function drawPager(data) {
    const pages = data?.total_pages || 1
    const move = (to) => () => {
      page = to
      reload()
    }
    const total = el('span', { class: 'muted' }, t('logs.total', { n: formatNumber(data?.total || 0) }))
    if (pages <= 1) return pager.replaceChildren(total)
    pager.replaceChildren(total,
      el('button', { class: 'btn small', type: 'button', disabled: page <= 1, onclick: move(page - 1) }, t('logs.prev')),
      el('span', { class: 'muted' }, `${page} / ${pages}`),
      el('button', { class: 'btn small', type: 'button', disabled: page >= pages, onclick: move(page + 1) }, t('logs.next')))
  }
  await reload()
}

function statusBadge(log) {
  if (log.status !== 'failure') return stateLabel('ok', t('logs.success'))
  const code = log.metadata?.error_information?.error_code
  return stateLabel('stop', code ? `${t('logs.failure')} ${code}` : t('logs.failure'))
}

function who(log) {
  return log.metadata?.user_api_key_user_email || emails[log.user] || log.user || '—'
}

function columns() {
  return [
    { label: t('logs.time'), render: (log) => [formatDateTime(log.startTime), conversationBadge(log)] },
    { label: t('logs.user'), render: who },
    { label: t('logs.team'), render: (log) => log.metadata?.user_api_key_team_alias || '—' },
    { label: t('logs.model'), render: (log) => log.model_group || log.model },
    { label: t('common.status'), render: statusBadge },
    { label: t('logs.tokens'), class: 'num', render: (log) => formatNumber(log.total_tokens) },
    { label: t('logs.latency'), class: 'num', render: (log) => `${formatNumber(log.request_duration_ms)} ms` },
  ]
}

/** 같은 대화(세션)의 요청 수. 대화를 밝히지 않은 요청은 1 이다 */
function conversationSize(log) {
  return log.session_id ? log.session_total_count || 1 : 1
}

function conversationBadge(log) {
  const n = conversationSize(log)
  return n > 1 ? [' ', el('span', { class: 'badge' }, t('logs.conversation', { n: formatNumber(n) }))] : null
}

// 대화의 요청들을 시간순으로 보인다. API 는 최근 것부터 주므로(litellm 과 같다) 뒤집는다. 한 번에 최근 100건까지만 읽는다
async function showConversation(log, box) {
  box.replaceChildren(loading())
  try {
    const data = await get('/spend/logs/session/ui', { session_id: log.session_id, page_size: 100 })
    const rows = [...(data?.data || [])].reverse()
    box.replaceChildren(table({ rows, empty: t('logs.empty'), columns: [
      { label: t('logs.time'), render: (r) => formatDateTime(r.startTime) },
      { label: t('logs.model'), render: (r) => r.model_group || r.model },
      { label: t('logs.tokens'), class: 'num', render: (r) => formatNumber(r.total_tokens) },
      { label: t('common.status'), render: statusBadge },
    ] }))
  } catch (error) {
    box.replaceChildren(loadFailed(error, () => showConversation(log, box)))
  }
}

// 원인 코드의 설명. 여기 없는 코드는 코드만 보인다
const FAILURE_REASONS = {
  context_length_exceeded: () => t('logs.reasonContextLength'),
  content_filter: () => t('logs.reasonContentFilter'),
  invalid_history: () => t('logs.reasonInvalidHistory'),
  request_too_large: () => t('logs.reasonTooLarge'),
  upstream_error: () => t('logs.reasonUpstreamError'),
  upstream_unavailable: () => t('logs.reasonUnavailable'),
  upstream_stream_interrupted: () => t('logs.reasonInterrupted'),
  upstream_stream_timeout: () => t('logs.reasonStalled'),
  upstream_empty_response: () => t('logs.reasonEmpty'),
  no_deployments_available: () => t('logs.reasonCooldown'),
  guardrail_blocked: () => t('logs.reasonGuardrail'),
}

/** 실패·취소한 요청의 원인과, 업스트림 응답이 어디서 멈췄는지 */
function failureRows({ failure_reason: reason, stream_diagnostics: d }) {
  const rows = []
  if (reason) {
    const described = FAILURE_REASONS[reason]?.()
    rows.push([t('logs.reason'), [described ? `${described} ` : null, el('span', { class: 'mono' }, reason)]])
  }
  if (d?.event_count) {
    rows.push([t('logs.stream'), t('logs.streamTiming', { n: formatNumber(d.event_count), first: formatNumber(d.first_event_ms),
      gap: formatNumber(d.max_gap_ms), tail: formatNumber(d.tail_gap_ms) })])
  }
  if (d?.upstream_request_id) rows.push([t('logs.upstreamRequestId'), el('span', { class: 'mono' }, d.upstream_request_id)])
  return rows
}

function showDetail(log) {
  const firstToken = log.completionStartTime && log.startTime ? new Date(log.completionStartTime) - new Date(log.startTime) : null
  const usage = log.metadata?.usage_object
  // 내역은 있을 때만 보인다. 업스트림이 알려 주지 않으면 0 이라 "없음"과 구분되지 않는다
  const withPart = (total, label, part) => (part ? `${formatNumber(total)} (${t(label, { n: formatNumber(part) })})` : formatNumber(total))
  const rows = [
    [t('logs.requestId'), el('span', { class: 'mono' }, log.request_id)],
    [t('logs.time'), formatDateTime(log.startTime)],
    [t('logs.user'), who(log)],
    [t('logs.team'), log.metadata?.user_api_key_team_alias || '—'],
    [t('logs.key'), log.metadata?.user_api_key_alias || '—'],
    [t('logs.model'), `${log.model_group || ''} → ${log.model || ''}`],
    [t('common.status'), statusBadge(log)],
    [t('logs.promptTokens'), withPart(log.prompt_tokens, 'logs.cachedPart', usage?.prompt_tokens_details?.cached_tokens)],
    [t('logs.completionTokens'), withPart(log.completion_tokens, 'logs.reasoningPart', usage?.completion_tokens_details?.reasoning_tokens)],
    [t('logs.latency'), `${formatNumber(log.request_duration_ms)} ms`],
    [t('logs.firstToken'), firstToken != null && firstToken >= 0 ? `${formatNumber(firstToken)} ms` : '—'],
  ]
  rows.push(...failureRows(log.metadata || {}))
  const conversation = el('div', { class: 'mt' })
  if (conversationSize(log) > 1) {
    rows.push([t('logs.conversationLabel'), el('button', { class: 'btn small', type: 'button', onclick: () => showConversation(log, conversation) },
      t('logs.showConversation', { n: formatNumber(conversationSize(log)) }))])
  }
  modal({
    title: t('logs.detail'), wide: true,
    body: el('div', {}, el('table', { class: 'kv' }, el('tbody', {}, rows.map(([label, value]) => el('tr', {}, el('th', {}, label), el('td', {}, value))))), conversation),
    actions: [{ label: t('common.close') }],
  })
}
