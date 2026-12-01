// 오늘(관리자 첫 화면): 기간(오늘·최근 7일·최근 30일)의 쓴 토큰이 주인공이고, 그 아래 시간·날짜 막대와 팀별 막대, 옆에 "신경 쓸 것"(오늘)과 모델 상태.
// 하루 한도는 UTC 0시(한국 오전 9시)에 다시 센다. 그래서 한도 미터와 "신경 쓸 것"은 오늘 보기에서만 보인다. 자료는 /gateway/today 하나다

import { get } from '../api.js'
import { t, formatNumber, currentLang } from '../i18n.js'
import { el, meter, quotaState, chipSelect, loading, loadFailed } from '../ui.js'

const RANGES = [1, 7, 30]

export async function render(root, params, s) {
  const days = RANGES.includes(Number(params.get('days'))) ? Number(params.get('days')) : 1
  const body = el('div', {}, loading())
  root.append(body)
  try {
    const [today, teams, models] = await Promise.all([get('/gateway/today', { days }), get('/team/list'), get('/v2/model/info', { size: 100 })])
    body.replaceChildren(...draw(today, teams || [], models?.data || [], s, days))
  } catch (error) {
    body.replaceChildren(loadFailed(error))
  }
}

// 마스터 키로 보낸 요청은 사람 계정이 아닌 default_user_id 로 남는다
const userLabel = (u) => (u.user_id === 'default_user_id' ? t('audit.masterKey') : u.user_email || u.user_id)

const locale = () => (currentLang() === 'ko' ? 'ko-KR' : 'en-US')

function headline(today, days) {
  if (days > 1) {
    const fmt = (d) => new Date(d).toLocaleDateString(locale(), { month: 'long', day: 'numeric' })
    return t('today.rangeSub', { from: fmt(today.since), to: fmt(today.now) })
  }
  const date = new Date().toLocaleDateString(locale(), { month: 'long', day: 'numeric', weekday: 'long' })
  return t('today.sub', { date, hours: Math.max(0, Math.round((new Date(today.resets_at) - Date.now()) / 3600_000)) })
}

function draw(today, teams, models, s, days) {
  // 기간을 바꾸면 주소에 남긴다(새로 고쳐도 같은 기간)
  const range = chipSelect(RANGES.map((d) => [d, t(`today.range${d}`)]), days, (d) => {
    location.hash = d === 1 ? '#/today' : `#/today?days=${d}`
  })
  const head = el('div', { class: 'page-head' },
    el('div', {}, el('h1', {}, t(`today.range${days}`)), el('div', { class: 'sub' }, headline(today, days))),
    el('div', { class: 'actions' }, range.node, s.isAdmin ? el('a', { class: 'btn primary', href: '#/people?add=1' }, t('people.add')) : null))
  const side = days === 1 ? attentionCard(attentionItems(today)) : topPeople(today)
  return [head, el('div', { class: 'today' },
    el('div', { class: 'card' }, hero(today, days), bars(today), teamMeters(today, teams, days)),
    el('div', { class: 'side-col' }, side, modelCard(today, models)))]
}

function hero(today, days) {
  const total = today.totals || {}
  const previous = today.previous_tokens || 0
  let delta = null
  if (previous > 0) {
    const pct = Math.round(((total.tokens - previous) / previous) * 100)
    const signed = `${pct >= 0 ? '+' : ''}${pct}`
    delta = el('span', { class: `delta ${pct >= 0 ? 'up' : 'down'}` }, days === 1 ? t('today.vsYesterday', { pct: signed }) : t('today.vsPrevious', { pct: signed, n: days }))
  }
  return el('div', {},
    el('div', { class: 'hero-label' }, days === 1 ? t('today.tokens') : t('today.rangeTokens', { n: days })),
    el('div', { class: 'hero' }, el('span', { class: 'big' }, formatNumber(total.tokens)), el('span', { class: 'unit' }, t('meter.tokens')), delta),
    el('div', { class: 'hero-meta' },
      el('span', {}, el('b', {}, formatNumber(total.requests)), ` ${t('today.requests')}`),
      el('span', {}, el('b', {}, formatNumber(total.users)), ` ${t('today.people')}`),
      el('span', {}, el('b', {}, formatNumber(total.failed)), ` ${t('today.failed')}`),
      total.avg_ttft_ms != null ? el('span', {}, el('b', {}, `${(total.avg_ttft_ms / 1000).toFixed(1)}s`), ` ${t('today.ttft')}`) : null))
}

/** 시간 칸(오늘) 또는 날짜 칸(기간). 지금이 든 칸은 강조, 아직 오지 않은 시간은 빈 칸 */
function bars(today) {
  const nowMs = new Date(today.now).getTime()
  const size = today.unit === 'hour' ? 3600_000 : 86400_000
  const max = Math.max(1, ...today.series.map((b) => b.tokens))
  const label = (iso) => {
    const d = new Date(iso)
    if (today.unit === 'day') return d.toLocaleDateString(locale(), { month: 'numeric', day: 'numeric' })
    return currentLang() === 'ko' ? `${d.getHours()}시` : `${String(d.getHours()).padStart(2, '0')}:00`
  }
  const box = el('div', { class: 'hours', role: 'img', 'aria-label': t('today.hourly') },
    today.series.map((b) => {
      const start = new Date(b.start).getTime()
      const future = start > nowMs
      const current = start <= nowMs && nowMs < start + size
      const bar = el('i', { class: current ? 'now' : future ? 'future' : '', title: `${label(b.start)} · ${formatNumber(b.tokens)} ${t('meter.tokens')} · ${formatNumber(b.requests)} ${t('today.requests')}` })
      bar.style.height = `${future ? 6 : Math.max(3, (b.tokens / max) * 100)}%`
      return bar
    }))
  box.style.gridTemplateColumns = `repeat(${today.series.length}, 1fr)` // 칸 수가 기간마다 다르다(CSSOM 은 CSP 가 막지 않는다)
  // 눈금 글자는 다섯 개 정도만
  const step = Math.max(1, Math.round(today.series.length / 4))
  const ticks = today.series.filter((_, i) => i % step === 0).map((b) => el('span', {}, label(b.start)))
  return el('div', {}, box, el('div', { class: 'hours-axis' }, ticks))
}

/** 팀별: 오늘은 하루 한도 미터, 기간은 가장 많이 쓴 팀에 견준 막대와 차지한 몫 */
function teamMeters(today, teams, days) {
  const members = Object.fromEntries(teams.map((tm) => [tm.team_id, (tm.members_with_roles || []).filter((m) => m.user_id !== 'default_user_id').length]))
  const rows = [...(today.teams || [])].sort((a, b) => (days === 1 ? (b.tpd_limit != null) - (a.tpd_limit != null) : 0) || b.tokens - a.tokens)
  if (!rows.length) return null
  const top = Math.max(1, ...rows.map((r) => r.tokens))
  const total = rows.reduce((sum, r) => sum + r.tokens, 0) || 1
  return el('div', { class: 'team-meters' }, rows.map((team) => el('div', { class: 'team-meter' },
    el('a', { class: 'name', href: '#/people?tab=teams' }, team.team_alias || team.team_id,
      el('small', {}, t('today.members', { n: members[team.team_id] ?? 0 }))),
    days === 1 ? meter(team.tokens, team.tpd_limit)
      : meter(team.tokens, null, { relativeTo: top, right: t('today.share', { pct: Math.round((team.tokens / total) * 100) }) }))))
}

/** 신경 쓸 것(오늘): 막힌 사람, 한도가 거의 찬 사람·팀, 실패가 많은 모델. 조치할 화면으로 바로 보낸다 */
function attentionItems(today) {
  const items = []
  for (const u of today.users || []) {
    const state = quotaState(u.tokens, u.tpd_limit)
    if (state === 'ok') continue
    const who = userLabel(u)
    items.push({
      state, title: state === 'stop' ? t('attn.userBlocked', { who }) : t('attn.userNear', { who, pct: Math.round((u.tokens / u.tpd_limit) * 100) }),
      detail: t('attn.limitDetail', { used: formatNumber(u.tokens), limit: formatNumber(u.tpd_limit) }), href: `#/people?user=${encodeURIComponent(u.user_id)}`, action: t('attn.look'),
    })
  }
  for (const team of today.teams || []) {
    const state = quotaState(team.tokens, team.tpd_limit)
    if (state === 'ok') continue
    items.push({ state, title: t(state === 'stop' ? 'attn.teamBlocked' : 'attn.teamNear', { team: team.team_alias || team.team_id, pct: Math.round((team.tokens / team.tpd_limit) * 100) }), detail: t('attn.limitDetail', { used: formatNumber(team.tokens), limit: formatNumber(team.tpd_limit) }), href: '#/people?tab=teams', action: t('attn.raise') })
  }
  for (const m of today.models || []) {
    if (m.requests >= 5 && m.failed / m.requests >= 0.2) {
      items.push({ state: 'warn', title: t('attn.modelFailing', { model: m.model, pct: Math.round((m.failed / m.requests) * 100) }), detail: t('attn.modelDetail', { failed: formatNumber(m.failed), total: formatNumber(m.requests) }), href: '#/activity?status=failure', action: t('attn.logs') })
    }
  }
  return items.sort((a, b) => (a.state === 'stop' ? 0 : 1) - (b.state === 'stop' ? 0 : 1))
}

function attentionCard(items) {
  return el('div', { class: 'card' },
    el('h2', {}, items.length ? t('attn.title', { n: items.length }) : t('attn.titleNone')),
    items.length
      ? items.map((item) => el('div', { class: 'attn-item' }, el('span', { class: `led ${item.state}` }),
        el('div', {}, el('b', {}, item.title), el('p', {}, item.detail)),
        el('a', { class: 'btn small', href: item.href }, item.action)))
      : el('div', { class: 'attn-calm' }, el('span', { class: 'led ok' }), t('attn.calm')))
}

/** 기간 보기의 옆 칸: 많이 쓴 사람 다섯 */
function topPeople(today) {
  const rows = [...(today.users || [])].sort((a, b) => b.tokens - a.tokens).slice(0, 5)
  const top = Math.max(1, ...rows.map((u) => u.tokens))
  return el('div', { class: 'card' }, el('h2', {}, t('today.topPeople')),
    rows.length ? el('div', { class: 'team-meters top-people' }, rows.map((u) => el('div', { class: 'team-meter' },
      el('a', { class: 'name', href: `#/people?user=${encodeURIComponent(u.user_id)}` }, userLabel(u), el('small', {}, t('today.requestsN', { n: formatNumber(u.requests) }))),
      meter(u.tokens, null, { relativeTo: top, right: '' }))))
      : el('p', { class: 'muted m0' }, t('today.noUsage')))
}

/** 모델 상태: 요청이 없어도 등록된 모델은 다 보인다. 실패가 많으면 호박색 */
function modelCard(today, models) {
  const stats = Object.fromEntries((today.models || []).map((m) => [m.model, m]))
  const names = [...new Set([...models.map((m) => m.model_name), ...Object.keys(stats)])].sort()
  return el('div', { class: 'card' }, el('h2', {}, t('nav.models')),
    names.length ? names.map((name) => {
      const m = stats[name] || { requests: 0, failed: 0 }
      const paused = models.find((x) => x.model_name === name)?.model_info?.blocked
      const failing = m.requests >= 5 && m.failed / m.requests >= 0.2
      const state = paused ? '' : failing ? 'warn' : 'ok'
      const ttft = m.avg_ttft_ms != null ? ` · ${t('today.ttftShort', { s: (m.avg_ttft_ms / 1000).toFixed(1) })}` : ''
      return el('a', { class: 'model-line', href: '#/models' }, el('span', { class: `led ${state}` }),
        el('div', {}, el('b', {}, name), el('span', {}, ` · ${t('today.modelRequests', { n: formatNumber(m.requests) })}${ttft}`)),
        el('span', { class: 'muted' }, paused ? t('status.paused') : failing ? t('today.failing') : t('today.healthy')))
    }) : el('p', { class: 'muted m0' }, t('models.empty')))
}
