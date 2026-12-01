// 오늘(관리자 첫 화면): 오늘 쓴 토큰이 주인공이고, 그 아래 시간대 막대와 팀별 쿼터 미터, 옆에 "신경 쓸 것"과 모델 상태.
// 하루 한도는 UTC 0시(한국 오전 9시)에 다시 센다. 자료는 /gateway/today 하나다

import { get } from '../api.js'
import { t, formatNumber, currentLang } from '../i18n.js'
import { el, meter, quotaState, loading, loadFailed } from '../ui.js'

export async function render(root, params, s) {
  const body = el('div', {}, loading())
  root.append(body)
  try {
    const [today, teams, models] = await Promise.all([get('/gateway/today'), get('/team/list'), get('/v2/model/info', { size: 100 })])
    body.replaceChildren(...draw(today, teams || [], models?.data || [], s))
  } catch (error) {
    body.replaceChildren(loadFailed(error))
  }
}

function hoursUntil(iso) {
  return Math.max(0, Math.round((new Date(iso) - Date.now()) / 3600_000))
}

function headline(today) {
  const date = new Date().toLocaleDateString(currentLang() === 'ko' ? 'ko-KR' : 'en-US', { month: 'long', day: 'numeric', weekday: 'long' })
  return t('today.sub', { date, hours: hoursUntil(today.resets_at) })
}

function draw(today, teams, models, s) {
  const attention = attentionItems(today)
  const head = el('div', { class: 'page-head' },
    el('div', {}, el('h1', {}, t('nav.today')), el('div', { class: 'sub' }, headline(today))),
    s.isAdmin ? el('a', { class: 'btn primary', href: '#/people?add=1' }, t('people.add')) : null)
  return [head, el('div', { class: 'today' },
    el('div', { class: 'card' }, hero(today), hourBars(today), teamMeters(today, teams)),
    el('div', { class: 'side-col' }, attentionCard(attention), modelCard(today, models)))]
}

function hero(today) {
  const total = today.totals || {}
  const yesterday = today.yesterday_tokens || 0
  let delta = null
  if (yesterday > 0) {
    const pct = Math.round(((total.tokens - yesterday) / yesterday) * 100)
    delta = el('span', { class: `delta ${pct >= 0 ? 'up' : 'down'}` }, t('today.vsYesterday', { pct: `${pct >= 0 ? '+' : ''}${pct}` }))
  }
  return el('div', {},
    el('div', { class: 'hero-label' }, t('today.tokens')),
    el('div', { class: 'hero' }, el('span', { class: 'big' }, formatNumber(total.tokens)), el('span', { class: 'unit' }, t('meter.tokens')), delta),
    el('div', { class: 'hero-meta' },
      el('span', {}, el('b', {}, formatNumber(total.requests)), ` ${t('today.requests')}`),
      el('span', {}, el('b', {}, formatNumber(total.users)), ` ${t('today.people')}`),
      el('span', {}, el('b', {}, formatNumber(total.failed)), ` ${t('today.failed')}`),
      total.avg_ttft_ms != null ? el('span', {}, el('b', {}, `${(total.avg_ttft_ms / 1000).toFixed(1)}s`), ` ${t('today.ttft')}`) : null))
}

/** 하루(UTC 0시부터 24시간)를 시간 칸으로. 지금 시각은 강조, 아직 오지 않은 시간은 빈 칸 */
function hourBars(today) {
  const now = new Date(today.now).getUTCHours()
  const max = Math.max(1, ...today.hourly.map((h) => h.tokens))
  const bars = el('div', { class: 'hours', role: 'img', 'aria-label': t('today.hourly') },
    today.hourly.map((h) => {
      const bar = el('i', { class: h.hour === now ? 'now' : h.hour > now ? 'future' : '', title: `${localHour(today.since, h.hour)} · ${formatNumber(h.tokens)}` })
      bar.style.height = `${h.hour > now ? 6 : Math.max(3, (h.tokens / max) * 100)}%`
      return bar
    }))
  const axis = el('div', { class: 'hours-axis' }, [0, 6, 12, 18, 24].map((h) => el('span', {}, localHour(today.since, h))))
  return el('div', {}, bars, axis)
}

function localHour(since, offset) {
  const d = new Date(new Date(since).getTime() + offset * 3600_000)
  return currentLang() === 'ko' ? `${d.getHours()}시` : `${String(d.getHours()).padStart(2, '0')}:00`
}

/** 팀별 미터. 한도가 있는 팀을 먼저, 많이 쓴 순서로 */
function teamMeters(today, teams) {
  const members = Object.fromEntries(teams.map((tm) => [tm.team_id, (tm.members_with_roles || []).filter((m) => m.user_id !== 'default_user_id').length]))
  const rows = [...(today.teams || [])].sort((a, b) => (b.tpd_limit != null) - (a.tpd_limit != null) || b.tokens - a.tokens)
  if (!rows.length) return null
  return el('div', { class: 'team-meters' }, rows.map((team) => el('div', { class: 'team-meter' },
    el('a', { class: 'name', href: `#/people?team=${encodeURIComponent(team.team_id)}` }, team.team_alias || team.team_id,
      el('small', {}, t('today.members', { n: members[team.team_id] ?? 0 }))),
    meter(team.tokens, team.tpd_limit))))
}

/** 신경 쓸 것: 막힌 사람, 한도가 거의 찬 팀, 실패가 많은 모델. 조치할 화면으로 바로 보낸다 */
function attentionItems(today) {
  const items = []
  for (const u of today.users || []) {
    const state = quotaState(u.tokens, u.tpd_limit)
    if (state === 'stop') {
      items.push({ state, title: t('attn.userBlocked', { who: u.user_email || u.user_id }), detail: t('attn.limitDetail', { used: formatNumber(u.tokens), limit: formatNumber(u.tpd_limit) }), href: `#/people?user=${encodeURIComponent(u.user_id)}`, action: t('attn.look') })
    } else if (state === 'warn') {
      items.push({ state, title: t('attn.userNear', { who: u.user_email || u.user_id, pct: Math.round((u.tokens / u.tpd_limit) * 100) }), detail: t('attn.limitDetail', { used: formatNumber(u.tokens), limit: formatNumber(u.tpd_limit) }), href: `#/people?user=${encodeURIComponent(u.user_id)}`, action: t('attn.look') })
    }
  }
  for (const team of today.teams || []) {
    const state = quotaState(team.tokens, team.tpd_limit)
    if (state === 'ok' || team.tpd_limit == null) continue
    items.push({ state, title: t(state === 'stop' ? 'attn.teamBlocked' : 'attn.teamNear', { team: team.team_alias || team.team_id, pct: Math.round((team.tokens / team.tpd_limit) * 100) }), detail: t('attn.limitDetail', { used: formatNumber(team.tokens), limit: formatNumber(team.tpd_limit) }), href: `#/people?tab=teams`, action: t('attn.raise') })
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

/** 모델 상태: 오늘 요청이 없어도 등록된 모델은 다 보인다. 실패가 많으면 호박색 */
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

