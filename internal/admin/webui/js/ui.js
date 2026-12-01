// 공통 화면 부품. 사용자 데이터는 언제나 글(textContent)로만 넣는다 — HTML 로 해석하지 않는다(XSS). 이 폴더에서 innerHTML 은 쓰지 않는다(Go 시험이 본다)

import { t, formatNumber } from './i18n.js'

/**
 * 요소를 만든다. attrs: class, on<이벤트>, dataset, 그 밖은 속성. children: 요소·글·배열(null 은 건너뛴다)
 */
export function el(tag, attrs, ...children) {
  const node = document.createElement(tag)
  for (const [name, value] of Object.entries(attrs || {})) {
    if (value === undefined || value === null || value === false) continue
    if (name === 'class') node.className = value
    else if (name === 'dataset') Object.assign(node.dataset, value)
    else if (name.startsWith('on') && typeof value === 'function') node.addEventListener(name.slice(2), value)
    else if (name === 'value') node.value = value
    else if (name === 'checked') node.checked = !!value
    else node.setAttribute(name, value === true ? '' : String(value))
  }
  append(node, children)
  return node
}

function append(node, children) {
  for (const child of children.flat(Infinity)) {
    if (child === null || child === undefined || child === false) continue
    node.append(child instanceof Node ? child : document.createTextNode(String(child)))
  }
}

/** 알림. 몇 초 뒤 사라진다 */
export function toast(message, kind) {
  const box = document.getElementById('toasts')
  const item = el('div', { class: `toast ${kind || ''}`, role: kind === 'error' ? 'alert' : 'status' }, message)
  box.append(item)
  setTimeout(() => item.remove(), kind === 'error' ? 7000 : 3500)
}

/** 실패를 알림으로. ApiError 면 서버가 준 사유를 그대로 보여 준다 */
export function toastError(error) {
  toast(error?.message || String(error), 'error')
}

/**
 * 모달. body 는 요소, actions 는 [{label, kind, onclick}] — onclick 이 false 가 아닌 값을 돌려주면(또는 끝나면) 닫는다.
 * 닫히면 resolve 하는 Promise 와 close 함수를 돌려준다
 */
export function modal({ title, body, actions = [], wide = false }) {
  let resolveClosed
  const closed = new Promise((resolve) => (resolveClosed = resolve))
  const backdrop = el('div', { class: 'backdrop' })
  const close = (result) => {
    backdrop.remove()
    document.removeEventListener('keydown', onKey)
    resolveClosed(result)
  }
  const onKey = (event) => {
    if (event.key === 'Escape') close(undefined)
  }
  const buttons = actions.map((action) => {
    const button = el('button', { class: `btn ${action.kind || ''}`, type: action.submit ? 'submit' : 'button' }, action.label)
    button.addEventListener('click', async (event) => {
      event.preventDefault()
      if (!action.onclick) return close(action.value)
      button.disabled = true
      try {
        const result = await action.onclick()
        if (result !== false) close(result ?? action.value)
      } catch (error) {
        toastError(error)
      } finally {
        button.disabled = false
      }
    })
    return button
  })
  const dialog = el('form', { class: `modal ${wide ? 'wide' : ''}`, role: 'dialog', 'aria-modal': 'true' },
    el('div', { class: 'modal-head' }, title),
    el('div', { class: 'modal-body' }, body),
    buttons.length ? el('div', { class: 'modal-foot' }, buttons) : null)
  // Enter 는 마지막(주) 버튼을 누른다
  dialog.addEventListener('submit', (event) => {
    event.preventDefault()
    buttons.at(-1)?.click()
  })
  backdrop.addEventListener('mousedown', (event) => {
    if (event.target === backdrop) close(undefined)
  })
  document.addEventListener('keydown', onKey)
  backdrop.append(dialog)
  document.body.append(backdrop)
  dialog.querySelector('input, select, textarea')?.focus()
  return { closed, close }
}

/** 확인창. 확인을 누르면 true */
export async function confirmDialog(message, { confirmLabel, danger = true } = {}) {
  const { closed } = modal({
    title: t('common.confirm'),
    body: el('p', { class: 'm0' }, message),
    actions: [
      { label: t('common.cancel'), value: false },
      { label: confirmLabel || t('common.ok'), kind: danger ? 'danger solid' : 'primary', value: true, submit: true },
    ],
  })
  return (await closed) === true
}

/** 라벨이 붙은 입력 칸 */
export function field(label, input, hint) {
  const id = input.id || `f-${Math.random().toString(36).slice(2)}`
  input.id = id
  return el('div', { class: 'field' }, el('label', { for: id }, label), input, hint ? el('div', { class: 'hint' }, hint) : null)
}

/** 다시 볼 수 없는 비밀 값(키·초대 링크)을 복사 버튼과 함께 */
export function secretBox(value) {
  const copy = el('button', { class: 'btn small', type: 'button' }, t('common.copy'))
  copy.addEventListener('click', async () => {
    try {
      await navigator.clipboard.writeText(value)
      toast(t('common.copied'))
    } catch {
      toast(t('common.copyFailed'), 'error')
    }
  })
  return el('div', { class: 'secret' }, el('code', {}, value), copy)
}

export function badge(text, kind) {
  return el('span', { class: `badge ${kind || ''}` }, text)
}

/** 화면 머리: 제목과 오른쪽 버튼들 */
export function pageHead(title, ...actions) {
  return el('div', { class: 'page-head' }, el('h1', {}, title), el('div', { class: 'actions' }, actions))
}

/**
 * 표. columns: [{label, render(row) → 요소·글, class}], onRowClick 이 있으면 줄을 누를 수 있다.
 * 줄 안의 버튼을 누를 때 줄 클릭이 함께 일어나지 않도록 버튼 칸은 click 을 멈춘다
 */
export function table({ columns, rows, onRowClick, empty }) {
  if (!rows.length) return el('div', { class: 'table-wrap' }, el('div', { class: 'empty' }, empty || t('common.empty')))
  const head = el('tr', {}, columns.map((c) => el('th', { class: c.class || '' }, c.label)))
  const body = rows.map((row) => {
    const tr = el('tr', { class: onRowClick ? 'clickable' : '' },
      columns.map((c) => {
        const cell = el('td', { class: c.class || '' }, c.render(row))
        if (c.class?.includes('actions')) cell.addEventListener('click', (event) => event.stopPropagation())
        return cell
      }))
    if (onRowClick) tr.addEventListener('click', () => onRowClick(row))
    return tr
  })
  return el('div', { class: 'table-wrap' }, el('table', {}, el('thead', {}, head), el('tbody', {}, body)))
}

/** 검색 칸. 글자가 바뀔 때마다 onInput(소문자 글) */
export function searchBox(onInput, placeholder) {
  const input = el('input', { type: 'search', placeholder: placeholder || t('common.search') })
  input.addEventListener('input', () => onInput(input.value.trim().toLowerCase()))
  return input
}

/** 선택 칸. options: [[값, 글]] */
export function select(options, value) {
  return el('select', {}, options.map(([v, label]) => el('option', { value: v, selected: String(v) === String(value ?? '') }, label)))
}

/** 줄 끝의 작은 버튼 */
export function action(label, onclick, kind) {
  return el('button', { class: `btn small ${kind || ''}`, type: 'button', onclick }, label)
}

/** 쿼터 상태: 한도의 90% 부터 곧 막힘, 다 쓰면 막힘. 한도가 없으면 늘 정상 */
export function quotaState(used, limit) {
  if (limit == null) return 'ok'
  if (used >= limit) return 'stop'
  return used >= limit * 0.9 ? 'warn' : 'ok'
}

/**
 * 쿼터 미터(시그니처). 오늘 쓴 양 / 하루 한도와 90% 눈금. 한도가 없으면 막대를 비우고 "한도 없음"을 적는다.
 * opts: size('mini'|'big'), right(오른쪽 글을 바꿀 때), relativeTo(견줄 최댓값, 한도 대신), legend(false 면 글을 뺀다)
 */
export function meter(used, limit, opts = {}) {
  const state = quotaState(used, limit)
  const fill = el('div', { class: 'fill' })
  // relativeTo: 한도가 아니라 가장 많이 쓴 대상에 견준 막대(기간 보기). 상태색·눈금 없이 길이만 쓴다
  const width = opts.relativeTo ? used / opts.relativeTo : limit ? used / limit : 0
  fill.style.width = `${Math.min(100, width * 100)}%` // CSSOM 은 CSP 가 막지 않는다
  const pct = limit ? Math.round((used / limit) * 100) : null
  const right = opts.right ?? (limit == null ? t('meter.noLimit') : state === 'stop' ? t('meter.blocked') : state === 'warn' ? t('meter.soon', { pct }) : `${pct}%`)
  return el('div', { class: `meter ${opts.size || ''} ${state === 'ok' ? '' : state}` },
    el('div', { class: 'bar' }, fill, limit ? el('div', { class: 'tick' }) : null),
    opts.legend === false ? null : el('div', { class: 'legend' },
      el('span', {}, el('b', { class: 'num' }, formatNumber(used)), limit ? ` / ${formatNumber(limit)}` : ` ${t('meter.tokens')}`),
      el('span', {}, right)))
}

/** 상태 점 + 글 */
export function stateLabel(state, text) {
  return el('span', { class: 'state' }, el('span', { class: `led ${state}` }), text)
}

/** 칩 묶음 고르기. options: [[값, 글]], onChange(값) */
export function chipSelect(options, value, onChange) {
  const box = el('div', { class: 'chips' })
  const draw = () => box.replaceChildren(...options.map(([v, label]) => el('button', {
    type: 'button', class: `chip ${String(v) === String(value) ? 'on' : ''}`,
    onclick: () => {
      value = v
      draw()
      onChange?.(v)
    },
  }, label)))
  draw()
  return { node: box, value: () => value }
}

/** 이메일 첫 글자 동그라미 */
export function avatar(text, size) {
  return el('span', { class: `avatar ${size || ''}` }, (text || '?').slice(0, 1).toUpperCase())
}

/** 탭 묶음 화면(사람·활동·규칙). tabs: [{id, label, render(root, params, s)}] — 고른 탭은 #/<화면>?tab=<id> */
export async function tabbedPage(root, params, s, { name, title, sub, tabs }) {
  const current = tabs.find((tab) => tab.id === params.get('tab')) || tabs[0]
  root.append(el('div', { class: 'page-head' }, el('div', {}, el('h1', {}, title), sub ? el('div', { class: 'sub' }, sub) : null)))
  if (tabs.length > 1) {
    root.append(el('div', { class: 'tabs' }, tabs.map((tab) => el('a', { href: `#/${name}?tab=${tab.id}`, class: tab === current ? 'active' : '' }, tab.label))))
  }
  const body = el('div', { class: 'tab-body' })
  root.append(body)
  await current.render(body, params, s)
}

/**
 * 목록 + 서랍(사람 화면과 같은 짜임). 줄을 누르면 오른쪽에 그 줄의 서랍이 열리고, 다시 누르거나 닫으면 접힌다.
 * opts: columns·empty(표), idOf(줄 → 고유 값), drawer(줄, close) → 서랍 요소
 * set(rows) 로 줄을 바꾸고, select(id) 로 서랍을 연다(다시 불러온 뒤에도 같은 줄을 열어 둔다)
 */
export function listDrawer({ columns, empty, idOf, drawer }) {
  const layout = el('div', { class: 'master' })
  let rows = []
  let selected = null
  const close = () => {
    selected = null
    draw()
  }
  function draw() {
    const list = table({
      rows, empty, columns, onRowClick: (row) => {
        selected = idOf(row) === selected ? null : idOf(row)
        draw()
      },
    })
    list.querySelectorAll('tbody tr').forEach((tr, i) => tr.classList.toggle('selected', !!rows[i] && idOf(rows[i]) === selected))
    const row = rows.find((r) => idOf(r) === selected)
    layout.classList.toggle('open', !!row)
    layout.replaceChildren(...(row ? [list, drawer(row, close)] : [list])) // replaceChildren 은 null 을 글자로 넣는다
  }
  return {
    node: layout,
    set(next) {
      rows = next
      draw()
    },
    select(id) {
      selected = id
      draw()
    },
    close,
  }
}

/**
 * 서랍 내용. head: {title, sub, lead(앞에 둘 요소: 동그라미·점)}, sections: [{title, aside, body}],
 * actions: [{label, onclick}] — 두 줄 격자, danger: {label, onclick} — 맨 아래 빨간 글
 */
export function drawerPanel({ head, onClose, sections = [], actions = [], danger }) {
  return el('aside', { class: 'drawer' },
    el('div', { class: 'd-head' }, head.lead || null,
      el('div', {}, el('b', {}, head.title), head.sub ? el('span', {}, head.sub) : null),
      el('button', { class: 'btn ghost small', type: 'button', onclick: onClose }, t('common.close'))),
    sections.filter(Boolean).map((sec) => el('div', { class: 'd-sec' }, sec.title ? el('h3', {}, sec.title, sec.aside || null) : null, sec.body)),
    actions.length || danger ? el('div', { class: 'd-sec' }, el('h3', {}, t('people.actions')),
      actions.length ? el('div', { class: 'd-actions' }, actions.filter(Boolean).map((a) => el('button', { class: 'btn', type: 'button', onclick: a.onclick }, a.label))) : null,
      danger ? el('button', { class: 'danger-link', type: 'button', onclick: danger.onclick }, danger.label) : null) : null)
}

/** 서랍 안의 이름-값 줄 */
export function facts(pairs) {
  return el('dl', { class: 'facts' }, pairs.filter(Boolean).flatMap(([label, value]) => [el('dt', {}, label), el('dd', {}, value ?? '—')]))
}

/** 화면 위 도구줄: 왼쪽에 검색·거르기, 오른쪽 끝에 주 버튼 */
export function toolbar(left, primary) {
  return el('div', { class: 'toolbar' }, left, primary ? el('div', { class: 'push' }, primary) : null)
}

/** 불러오는 동안의 자리 */
export function loading() {
  return el('div', { class: 'empty' }, t('common.loading'))
}

/** 불러오기 실패 자리(다시 시도 버튼) */
export function loadFailed(error, retry) {
  return el('div', { class: 'empty' },
    el('p', { class: 'error-text' }, error?.message || String(error)),
    retry ? el('button', { class: 'btn small', onclick: retry }, t('common.retry')) : null)
}
