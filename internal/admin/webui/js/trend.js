// 사용 추이: 사람·팀 서랍의 최근 7일·30일 날짜별 토큰 막대, 모델별 몫, CSV 받기.
// 날짜는 하루 한도가 다시 세는 UTC 날짜다(서버가 request_log 를 UTC 날짜로 묶는다). 0 인 날은 서버가 빼므로 여기서 채운다

import { api, get, errorMessage } from './api.js'
import { t, formatNumber, currentLang } from './i18n.js'
import { el, chipSelect, meter, loading, loadFailed, toastError } from './ui.js'

const RANGES = [7, 30]
const TOP_MODELS = 4

const SCOPES = {
  user: { base: '/user/daily/activity', param: 'user_id' },
  team: { base: '/team/daily/activity', param: 'team_ids' },
}

let last = null

/**
 * usageTrend 는 서랍 칸 { title, aside, body } 를 돌려준다. kind 는 'user' 또는 'team', name 은 CSV 파일 이름에 쓴다.
 * 서랍은 검색·필터 때마다 다시 그려지므로, 같은 대상의 칸이 아직 화면에 있으면 그것을 그대로 쓴다(다시 받지 않고 고른 기간도 유지)
 */
export function usageTrend(kind, id, name) {
  if (last && last.kind === kind && last.id === id && last.section.body.isConnected) return last.section
  const scope = SCOPES[kind]
  const body = el('div', { class: 'trend' })
  let call = 0 // 기간을 빨리 바꾸면 늦게 온 옛 응답을 버린다
  async function load(days) {
    const mine = ++call
    const dates = lastDays(days)
    body.replaceChildren(loading())
    try {
      const data = await get(`${scope.base}/aggregated`, { start_date: dates[0], end_date: dates.at(-1), [scope.param]: id })
      if (mine === call) body.replaceChildren(...draw(data?.results || [], dates, (button) => download(button, scope, id, name, dates)))
    } catch (error) {
      if (mine === call) body.replaceChildren(loadFailed(error, () => load(days)))
    }
  }
  const range = chipSelect(RANGES.map((d) => [d, t(`today.range${d}`)]), RANGES[0], load)
  load(RANGES[0])
  last = { kind, id, section: { title: t('trend.title'), aside: range.node, body } }
  return last.section
}

/** 오늘(UTC)까지 days 일의 YYYY-MM-DD, 오래된 날부터 */
export function lastDays(days) {
  const now = Date.now()
  return Array.from({ length: days }, (_, i) => new Date(now - (days - 1 - i) * 86400_000).toISOString().slice(0, 10))
}

function draw(results, dates, onExport) {
  const byDate = Object.fromEntries(results.map((r) => [r.date, r.metrics || {}]))
  const days = dates.map((date) => ({ date, tokens: byDate[date]?.total_tokens || 0, requests: byDate[date]?.api_requests || 0 }))
  const tokens = days.reduce((sum, d) => sum + d.tokens, 0)
  const requests = days.reduce((sum, d) => sum + d.requests, 0)
  if (!tokens && !requests) return [el('p', { class: 'muted m0' }, t('trend.empty'))]
  const button = el('button', { class: 'btn small', type: 'button' }, t('trend.csv'))
  button.addEventListener('click', () => onExport(button))
  return [
    el('p', { class: 'muted trend-total' }, t('trend.total', { n: formatNumber(tokens), r: formatNumber(requests) })),
    dayBars(days),
    modelShares(results, tokens),
    el('div', { class: 'trend-foot' }, button),
  ]
}

/** 날짜 막대 [{date, tokens, requests}]. 오늘 칸을 강조한다(오늘 화면의 막대와 같은 모양) */
export function dayBars(days) {
  const max = Math.max(1, ...days.map((d) => d.tokens))
  const label = (date) => new Date(date).toLocaleDateString(currentLang() === 'ko' ? 'ko-KR' : 'en-US', { month: 'numeric', day: 'numeric', timeZone: 'UTC' })
  const box = el('div', { class: 'hours trend-bars', role: 'img', 'aria-label': t('trend.daily') },
    days.map((d, i) => {
      const bar = el('i', { class: i === days.length - 1 ? 'now' : '', title: `${label(d.date)} · ${formatNumber(d.tokens)} ${t('meter.tokens')} · ${formatNumber(d.requests)} ${t('today.requests')}` })
      bar.style.height = `${Math.max(3, (d.tokens / max) * 100)}%`
      return bar
    }))
  box.style.gridTemplateColumns = `repeat(${days.length}, 1fr)` // 칸 수가 기간마다 다르다(CSSOM 은 CSP 가 막지 않는다)
  const step = Math.max(1, Math.round(days.length / 4))
  const ticks = days.filter((_, i) => i % step === 0).map((d) => el('span', {}, label(d.date)))
  return el('div', {}, box, el('div', { class: 'hours-axis' }, ticks))
}

/** 모델(게이트웨이 모델 이름)별 몫. 많이 쓴 몇 개만 보이고 나머지는 "그 밖"으로 묶는다 */
function modelShares(results, total) {
  const sums = {}
  for (const r of results) {
    for (const [model, entry] of Object.entries(r.breakdown?.model_groups || {})) sums[model] = (sums[model] || 0) + (entry.metrics?.total_tokens || 0)
  }
  const sorted = Object.entries(sums).filter(([, n]) => n > 0).sort((a, b) => b[1] - a[1])
  const rows = sorted.slice(0, TOP_MODELS)
  const rest = sorted.slice(TOP_MODELS).reduce((sum, [, n]) => sum + n, 0)
  if (rest) rows.push([t('trend.others'), rest])
  if (!rows.length || !total) return null
  return el('div', { class: 'trend-models' }, el('h4', {}, t('trend.byModel')),
    rows.map(([model, n]) => el('div', { class: 'trend-model' }, el('span', { class: 'name', title: model }, model),
      meter(n, null, { relativeTo: total, right: t('today.share', { pct: Math.round((n / total) * 100) }) }))))
}

/** CSV 는 서버 내보내기(날짜·모델별, litellm 열 순서)를 그대로 받는다. 로그인 키가 있어야 해서 링크 대신 받아서 저장한다 */
async function download(button, scope, id, name, dates) {
  button.disabled = true
  try {
    const query = { start_date: dates[0], end_date: dates.at(-1), [scope.param]: id, export_type: 'daily_with_models', format: 'csv' }
    const res = await api('GET', `${scope.base}/export`, { raw: true, query })
    if (!res.ok) throw new Error(`HTTP ${res.status}: ${errorMessage(await res.text(), res.status)}`)
    const url = URL.createObjectURL(await res.blob())
    const link = el('a', { href: url, download: `usage-${name}-${dates[0]}-${dates.at(-1)}.csv` })
    document.body.append(link)
    link.click()
    link.remove()
    setTimeout(() => URL.revokeObjectURL(url), 1000)
  } catch (error) {
    toastError(error)
  } finally {
    button.disabled = false
  }
}
