// 가드레일(관리자): 목록 + 서랍(규칙 목록·적용 범위·할 수 있는 일). 만들기·고치기는 모달이다(기본 패턴 고르기·직접 쓴 정규식·금지어, 막기/가리기, 기본 적용).
// 규칙의 뜻은 docs/security/guardrails.md 를 따른다

import { get, post, api } from '../api.js'
import { t } from '../i18n.js'
import { el, field, modal, confirmDialog, badge, listDrawer, drawerPanel, facts, toolbar, loading, loadFailed, select, toast, toastError } from '../ui.js'

// 게이트웨이의 기본 패턴(docs/security/guardrails.md "기본 패턴")
const PREBUILT = ['kr_rrn', 'kr_phone', 'kr_passport', 'kr_business_number', 'kr_driver_license', 'email', 'credit_card', 'ipv4', 'url',
  'openai_api_key', 'private_key', 'aws_access_key', 'aws_secret_key', 'github_token', 'slack_token', 'generic_api_key']

export async function render(root) {
  const body = el('div', {}, loading())
  const view = listDrawer({ columns: columns(), empty: t('guardrails.empty'), idOf: (g) => g.guardrail_id, drawer: (g, close) => guardrailDrawer(g, reload, close) })
  root.append(toolbar(el('p', { class: 'muted m0 lead-inline' }, t('guardrails.lead')), el('button', { class: 'btn primary', type: 'button', onclick: () => editGuardrail(null, reload) }, t('guardrails.create'))), body)
  async function reload() {
    try {
      const data = await get('/v2/guardrails/list')
      body.replaceChildren(view.node)
      view.set(data?.guardrails || [])
    } catch (error) {
      body.replaceChildren(loadFailed(error, reload))
    }
  }
  await reload()
}

const ruleCount = (params) => (params?.patterns || []).length + (params?.blocked_words || []).length

/** 규칙 하나를 "이름 · 막기/가리기" 배지로 */
function ruleBadges(params) {
  const items = [
    ...(params?.patterns || []).map((p) => [p.pattern_name || p.name || 'regex', p.action]),
    ...(params?.blocked_words || []).map((w) => [`"${w.keyword}"`, w.action]),
  ]
  if (!items.length) return el('span', { class: 'muted' }, '—')
  return el('div', { class: 'chips' }, items.map(([name, how]) => el('span', { class: `badge ${how === 'BLOCK' ? 'danger' : 'warn'}` }, `${name} · ${how === 'BLOCK' ? t('guardrails.block') : t('guardrails.mask')}`)))
}

function columns() {
  return [
    { label: t('guardrails.name'), render: (g) => el('div', {}, el('b', {}, g.guardrail_name), g.guardrail_info?.description ? el('div', { class: 'muted small' }, g.guardrail_info.description) : null) },
    { label: t('guardrails.scope'), render: (g) => (g.litellm_params?.default_on ? badge(t('guardrails.everyone'), 'warn') : badge(t('guardrails.named'))) },
    { label: t('guardrails.mode'), render: (g) => t(`guardrails.mode.${g.litellm_params?.mode}`) },
    { label: t('guardrails.rules'), class: 'num', render: (g) => ruleCount(g.litellm_params) },
  ]
}

function guardrailDrawer(g, reload, close) {
  return drawerPanel({
    head: { title: g.guardrail_name, sub: g.guardrail_info?.description }, onClose: close,
    sections: [
      { body: facts([[t('guardrails.scope'), g.litellm_params?.default_on ? t('guardrails.everyone') : t('guardrails.namedHint')], [t('guardrails.mode'), t(`guardrails.mode.${g.litellm_params?.mode}`)]]) },
      { title: t('guardrails.rules'), body: ruleBadges(g.litellm_params) },
    ],
    actions: [{ label: t('common.edit'), onclick: () => editGuardrail(g, reload) }],
    danger: { label: t('guardrails.delete'), onclick: () => removeGuardrail(g, async () => {
      close()
      await reload()
    }) },
  })
}

const actionSelect = (value) => select([['BLOCK', t('guardrails.block')], ['MASK', t('guardrails.mask')]], value || 'BLOCK')

/** 줄을 더하고 뺄 수 있는 목록 칸(직접 쓴 정규식·금지어). makeRow(값) 는 {node, read} */
function rowList(title, items, makeRow, addLabel) {
  const rows = []
  const box = el('div')
  const add = (item) => {
    const row = makeRow(item)
    const wrap = el('div', { class: 'toolbar' }, row.node, el('button', { class: 'btn small ghost', type: 'button', onclick: () => {
      wrap.remove()
      rows.splice(rows.indexOf(row), 1)
    } }, '✕'))
    rows.push(row)
    box.append(wrap)
  }
  items.forEach(add)
  return {
    node: el('div', { class: 'field' }, el('label', {}, title), box, el('div', {}, el('button', { class: 'btn small', type: 'button', onclick: () => add({}) }, addLabel))),
    read: () => rows.map((r) => r.read()).filter(Boolean),
  }
}

function editGuardrail(g, reload) {
  const params = g?.litellm_params || {}
  const name = el('input', { required: true, value: g?.guardrail_name || '', placeholder: 'pii' })
  const description = el('input', { value: g?.guardrail_info?.description || '' })
  const mode = select([['pre_call', t('guardrails.mode.pre_call')], ['post_call', t('guardrails.mode.post_call')]], params.mode || 'pre_call')
  const defaultOn = el('input', { type: 'checkbox', checked: !!params.default_on })

  const existing = Object.fromEntries((params.patterns || []).filter((p) => p.pattern_type === 'prebuilt' || (p.pattern_name && !p.pattern)).map((p) => [p.pattern_name, p.action]))
  const prebuilt = PREBUILT.map((key) => {
    const on = el('input', { type: 'checkbox', checked: key in existing })
    const how = actionSelect(existing[key])
    return { key, on, how, node: el('label', { class: 'check' }, on, el('span', { class: 'mono' }, key), how) }
  })
  const regexes = rowList(t('guardrails.regex'), (params.patterns || []).filter((p) => p.pattern), (item) => {
    const label = el('input', { value: item.name || '', placeholder: t('guardrails.regexName') })
    const source = el('input', { value: item.pattern || '', placeholder: '[0-9]{6}-[0-9]{7}', class: 'mono' })
    const how = actionSelect(item.action)
    return { node: el('div', { class: 'row' }, label, source, how), read: () => (source.value.trim() ? { pattern_type: 'regex', name: label.value.trim() || 'custom_regex', pattern: source.value.trim(), action: how.value } : null) }
  }, t('guardrails.addRegex'))
  const words = rowList(t('guardrails.words'), params.blocked_words || [], (item) => {
    const keyword = el('input', { value: item.keyword || '', placeholder: t('guardrails.keyword') })
    const note = el('input', { value: item.description || '', placeholder: t('guardrails.wordNote') })
    const how = actionSelect(item.action)
    return { node: el('div', { class: 'row' }, keyword, note, how), read: () => (keyword.value.trim() ? { keyword: keyword.value.trim(), description: note.value.trim() || undefined, action: how.value } : null) }
  }, t('guardrails.addWord'))

  modal({
    title: g ? t('guardrails.edit', { name: g.guardrail_name }) : t('guardrails.create'), wide: true,
    body: el('div', {},
      el('div', { class: 'row' }, field(t('guardrails.name'), name, t('guardrails.nameHint')), field(t('guardrails.mode'), mode)),
      field(t('guardrails.description'), description),
      el('div', { class: 'field' }, el('label', { class: 'check' }, defaultOn, t('guardrails.defaultOn'))),
      el('div', { class: 'field' }, el('label', {}, t('guardrails.prebuilt')), el('div', { class: 'checks prebuilt' }, prebuilt.map((p) => p.node))),
      regexes.node, words.node),
    actions: [
      { label: t('common.cancel') },
      {
        label: t('common.save'), kind: 'primary', submit: true, onclick: async () => {
          const patterns = [
            ...prebuilt.filter((p) => p.on.checked).map((p) => ({ pattern_type: 'prebuilt', pattern_name: p.key, name: p.key, action: p.how.value })),
            ...regexes.read(),
          ]
          const guardrail = {
            guardrail_name: name.value.trim(),
            litellm_params: { ...params, guardrail: 'litellm_content_filter', mode: mode.value, default_on: defaultOn.checked, patterns, blocked_words: words.read() },
            guardrail_info: { ...(g?.guardrail_info || {}), description: description.value.trim() },
          }
          if (g) await api('PUT', `/guardrails/${encodeURIComponent(g.guardrail_id)}`, { body: { guardrail } })
          else await post('/guardrails', { guardrail })
          await reload()
          toast(t('common.saved'))
        },
      },
    ],
  })
}

async function removeGuardrail(g, reload) {
  if (!(await confirmDialog(t('guardrails.deleteConfirm', { name: g.guardrail_name }), { confirmLabel: t('common.delete') }))) return
  try {
    await api('DELETE', `/guardrails/${encodeURIComponent(g.guardrail_id)}`)
    await reload()
  } catch (error) {
    toastError(error)
  }
}
