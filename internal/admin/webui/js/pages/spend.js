// 활동 → 비용: 부서(팀)별 월 청구. 한국 시간 달로 자른 금액을 팀 → 사람 → 모델로 파고들고 CSV 로 받는다
// (설계 docs/superpowers/specs/2026-12-14-spend-report-design.md)

import { get, downloadCSV } from '../api.js'
import { t, formatNumber, formatMoney } from '../i18n.js'
import { el, table, toolbar, loading, loadFailed, toastError } from '../ui.js'

const KST_OFFSET_MS = 9 * 3600_000

/** 한국 시간 이번 달(YYYY-MM) */
const thisMonth = () => new Date(Date.now() + KST_OFFSET_MS).toISOString().slice(0, 7)

/** month 에서 delta 달 옮긴 달 */
function shiftMonth(month, delta) {
  const [y, m] = month.split('-').map(Number)
  const d = new Date(Date.UTC(y, m - 1 + delta, 1))
  return d.toISOString().slice(0, 7)
}

const tokens = (r) => (r.prompt_tokens || 0) + (r.completion_tokens || 0)

export async function render(root) {
  let month = thisMonth()
  const picker = el('input', { type: 'month', value: month, max: thisMonth() })
  const prev = el('button', { class: 'btn small', type: 'button' }, '‹')
  const next = el('button', { class: 'btn small', type: 'button' }, '›')
  const body = el('div', {}, loading())
  root.append(toolbar(el('div', { class: 'month-nav' }, prev, picker, next), csvButton(() => month)), body)

  const load = async () => {
    picker.value = month
    next.disabled = month >= thisMonth()
    body.replaceChildren(loading())
    try {
      body.replaceChildren(...report(await get('/gateway/spend/monthly', { month })))
    } catch (error) {
      body.replaceChildren(loadFailed(error, load))
    }
  }
  prev.addEventListener('click', () => { month = shiftMonth(month, -1); load() })
  next.addEventListener('click', () => { month = shiftMonth(month, 1); load() })
  picker.addEventListener('change', () => { if (picker.value) { month = picker.value; load() } })
  await load()
}

function report(data) {
  const total = data.total || {}
  const parts = [summary(data)]
  if (total.requests > 0 && !total.spend) parts.push(el('p', { class: 'muted' }, t('spend.noPrices')))
  const detail = el('div')
  const showUsers = (team) => detail.replaceChildren(usersCard(team, total.spend))
  parts.push(el('div', { class: 'card mt' }, el('h2', {}, t('spend.byTeam')),
    table({
      columns: shareColumns(t('spend.team'), (r) => (r.team_id ? r.team_alias || r.team_id : t('spend.noTeam')), total.spend),
      rows: data.teams || [], onRowClick: showUsers, empty: t('spend.empty'),
    })), detail)
  return parts
}

function summary(data) {
  const total = data.total || {}
  const previous = data.previous_total_spend || 0
  let delta = null
  if (previous > 0) {
    const pct = Math.round(((total.spend - previous) / previous) * 100)
    delta = el('span', { class: `delta ${pct >= 0 ? 'up' : 'down'}` }, t('spend.vsPrevious', { pct: `${pct >= 0 ? '+' : ''}${pct}` }))
  }
  return el('div', { class: 'card' },
    el('div', { class: 'hero-label' }, t('spend.total', { month: data.month })),
    el('div', { class: 'hero' }, el('span', { class: 'big' }, formatMoney(total.spend)), delta),
    el('div', { class: 'hero-meta' },
      el('span', {}, el('b', {}, formatNumber(total.requests)), ` ${t('today.requests')}`),
      el('span', {}, el('b', {}, formatNumber(tokens(total))), ` ${t('meter.tokens')}`),
      el('span', {}, el('b', {}, formatNumber((data.teams || []).length)), ` ${t('spend.teams')}`)))
}

/** 이름 · 요청 · 토큰 · 금액 · 전체 대비 % */
function shareColumns(label, name, whole) {
  return [
    { label, render: name },
    { label: t('today.requests'), class: 'num', render: (r) => formatNumber(r.requests) },
    { label: t('meter.tokens'), class: 'num', render: (r) => formatNumber(tokens(r)) },
    { label: t('spend.amount'), class: 'num', render: (r) => formatMoney(r.spend) },
    { label: '%', class: 'num', render: (r) => (whole > 0 ? `${formatNumber((r.spend / whole) * 100, { maximumFractionDigits: 1 })}%` : '—') },
  ]
}

function usersCard(team, whole) {
  const detail = el('div')
  const teamName = team.team_id ? team.team_alias || team.team_id : t('spend.noTeam')
  const showModels = (user) => detail.replaceChildren(el('div', { class: 'card mt' },
    el('h2', {}, t('spend.modelsOf', { name: user.user_email || user.user_id || t('spend.unknownUser') })),
    table({ columns: shareColumns(t('logs.model'), (r) => r.model, user.spend), rows: user.models || [] })))
  return el('div', {}, el('div', { class: 'card mt' },
    el('h2', {}, t('spend.usersOf', { name: teamName, amount: formatMoney(team.spend) })),
    table({
      columns: shareColumns(t('spend.user'), (r) => r.user_email || r.user_id || t('spend.unknownUser'), team.spend || whole),
      rows: team.users || [], onRowClick: showModels,
    })), detail)
}

/** 그달 CSV */
function csvButton(currentMonth) {
  const button = el('button', { class: 'btn', type: 'button' }, t('spend.csv'))
  button.addEventListener('click', async () => {
    button.disabled = true
    try {
      const month = currentMonth()
      await downloadCSV('/gateway/spend/monthly', { month, format: 'csv' }, `spend-${month}.csv`)
    } catch (error) {
      toastError(error)
    } finally {
      button.disabled = false
    }
  })
  return button
}
