// 키·팀·사용자 화면이 같이 쓰는 입력 칸: 한도(일일 토큰·분당 요청·분당 토큰·예산)와 모델 고르기

import { get } from './api.js'
import { t, formatNumber, formatMoney } from './i18n.js'
import { el, field } from './ui.js'

/** 빈 칸이면 null(한도 없음)을 보낸다. API 는 null 을 "지운다"로 받는다 */
function numberInput(value, step) {
  return el('input', { type: 'number', min: '0', step: step || '1', value: value ?? '', placeholder: t('limits.none') })
}

function readNumber(input) {
  return input.value.trim() === '' ? null : Number(input.value)
}

/**
 * 한도 칸. initial 은 키·팀·사용자 행(tpd_limit 등). read() 는 API 본문에 넣을 값이다.
 * 예산($)은 모델에 단가를 넣었을 때만 쌓이므로 접어서 둔다(설계 7장: 폐쇄망 기본 한도는 토큰)
 */
export function limitFields(initial = {}) {
  const tpd = numberInput(initial.tpd_limit)
  const rpm = numberInput(initial.rpm_limit)
  const tpm = numberInput(initial.tpm_limit)
  const budget = numberInput(initial.max_budget, '0.01')
  const period = el('select', {},
    [['', t('limits.periodNone')], ['1d', t('limits.period1d')], ['7d', t('limits.period7d')], ['30d', t('limits.period30d')]]
      .map(([v, label]) => el('option', { value: v, selected: (initial.budget_duration || '') === v }, label)))
  const budgetBox = el('details', { open: initial.max_budget != null },
    el('summary', {}, t('limits.budget')),
    el('div', { class: 'row mt' }, field(t('limits.maxBudget'), budget, t('limits.budgetHint')), field(t('limits.period'), period)))
  const nodes = [
    el('div', { class: 'row' }, field(t('limits.tpd'), tpd, t('limits.tpdHint')), field(t('limits.rpm'), rpm)),
    el('div', { class: 'row' }, field(t('limits.tpm'), tpm), el('div')),
    budgetBox,
  ]
  const read = () => ({
    tpd_limit: readNumber(tpd), rpm_limit: readNumber(rpm), tpm_limit: readNumber(tpm),
    max_budget: readNumber(budget), budget_duration: period.value || null,
  })
  return { nodes, read }
}

/** 한도 한 줄 요약(표 칸) */
export function limitSummary(row) {
  const parts = []
  if (row.tpd_limit != null) parts.push(t('limits.tpdShort', { n: formatNumber(row.tpd_limit) }))
  if (row.rpm_limit != null) parts.push(t('limits.rpmShort', { n: formatNumber(row.rpm_limit) }))
  if (row.tpm_limit != null) parts.push(t('limits.tpmShort', { n: formatNumber(row.tpm_limit) }))
  if (row.max_budget != null) parts.push(`${formatMoney(row.max_budget)}${row.budget_duration ? `/${row.budget_duration}` : ''}`)
  return parts.length ? parts.join(' · ') : t('limits.none')
}

let modelNames
/** 게이트웨이의 모델 이름 목록(화면을 여는 동안 한 번만 읽는다) */
export async function loadModelNames() {
  if (!modelNames) {
    const data = await get('/v1/models')
    modelNames = (data?.data || []).map((m) => m.id).sort()
  }
  return modelNames
}

/** 모델 고르기. 아무것도 고르지 않으면 모든 모델이다(litellm 과 같다). read() 는 고른 이름 목록 */
export async function modelPicker(selected = []) {
  const names = await loadModelNames()
  const boxes = names.map((name) => ({ name, input: el('input', { type: 'checkbox', checked: selected.includes(name) }) }))
  const node = el('div', { class: 'field' },
    el('label', {}, t('models.allowed')),
    el('div', { class: 'checks' }, boxes.map(({ name, input }) => el('label', { class: 'check' }, input, name))),
    el('div', { class: 'hint' }, t('models.allHint')))
  return { node, read: () => boxes.filter((b) => b.input.checked).map((b) => b.name) }
}

/** 모델 목록 한 줄(표 칸). 비었으면 모든 모델 */
export function modelSummary(models) {
  const list = (models || []).filter((m) => m !== 'all-proxy-models')
  return list.length ? list.join(', ') : t('models.all')
}
