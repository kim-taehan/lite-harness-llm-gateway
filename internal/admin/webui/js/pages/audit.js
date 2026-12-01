// 감사 기록: 누가 언제 무엇을 바꿨는지. 기록은 사슬(해시)로 이어져 있어 고쳐졌는지 검증할 수 있다

import { get, getAllPages } from '../api.js'
import { t, formatNumber, formatDateTime } from '../i18n.js'
import { el, modal, table, select, badge, loading, loadFailed, toastError } from '../ui.js'

const PAGE_SIZE = 50
// 서버가 감사 기록에 쓰는 대상 이름(litellm 표 이름). 순서는 거르기 칸의 순서다
const TABLES = ['LiteLLM_VerificationToken', 'LiteLLM_TeamTable', 'LiteLLM_TeamMembership', 'LiteLLM_UserTable', 'LiteLLM_InvitationLink',
  'LiteLLM_ProxyModelTable', 'LiteLLM_GuardrailsTable', 'LiteLLM_OrganizationTable', 'LiteLLM_OrganizationMembership', 'LiteLLM_ProjectTable',
  'LiteLLM_TagTable', 'LiteLLM_EndUserTable', 'LiteLLM_Config']

/** 모르는 대상(서버에 새로 생긴 표)은 번역 키 대신 표 이름을 보여 준다 */
const tableLabel = (name) => (TABLES.includes(name) ? t(`audit.table.${name}`) : name || '—')

// 사용자 ID → 이메일(화면을 열 때 한 번 읽는다)
let emails = {}

export async function render(root) {
  emails = {}
  try {
    for (const u of await getAllPages('/user/list', {}, { list: 'users', size: 'page_size' })) emails[u.user_id] = u.user_email
  } catch {
    // 못 읽으면 ID 를 그대로 보여 준다
  }
  const target = select([['', t('audit.allTargets')], ...TABLES.map((name) => [name, tableLabel(name)])], '')
  const verify = el('button', { class: 'btn', type: 'button' }, t('audit.verify'))
  const result = el('span')
  const body = el('div', {}, loading())
  const pager = el('div', { class: 'toolbar mt' })
  let page = 1
  target.addEventListener('change', () => {
    page = 1
    reload()
  })
  verify.addEventListener('click', async () => {
    verify.disabled = true
    try {
      const r = await get('/audit/verify')
      result.replaceChildren(r.valid
        ? badge(t('audit.valid', { n: formatNumber(r.checked) }), 'ok')
        : badge(t('audit.invalid', { at: r.first_invalid?.updated_at || '?', reason: r.first_invalid?.reason || '' }), 'danger'))
    } catch (error) {
      toastError(error)
    } finally {
      verify.disabled = false
    }
  })
  root.append(el('div', { class: 'toolbar' }, target, verify, result), body, pager)

  async function reload() {
    try {
      const data = await get('/audit', { page, page_size: PAGE_SIZE, table_name: target.value })
      body.replaceChildren(table({
        rows: data?.audit_logs || [], empty: t('audit.empty'), onRowClick: detail,
        columns: [
          { label: t('logs.time'), render: (a) => formatDateTime(a.updated_at) },
          { label: t('audit.who'), render: (a) => who(a) },
          { label: t('audit.action'), render: (a) => a.action },
          { label: t('audit.target'), render: (a) => tableLabel(a.table_name) },
          { label: t('audit.objectId'), render: (a) => el('span', { class: 'mono' }, short(a.object_id)) },
        ],
      }))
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
    } catch (error) {
      body.replaceChildren(loadFailed(error, reload))
    }
  }
  function detail(a) {
    const pre = (value) => el('pre', { class: 'json' }, value == null ? '—' : JSON.stringify(value, null, 2))
    modal({
      title: `${a.action} · ${tableLabel(a.table_name)}`, wide: true,
      body: el('div', {},
        el('p', { class: 'muted' }, `${formatDateTime(a.updated_at)} · ${who(a)} · ${a.object_id}`),
        el('div', { class: 'grid2' }, el('div', {}, el('h2', {}, t('audit.before')), pre(a.before_value)), el('div', {}, el('h2', {}, t('audit.after')), pre(a.updated_values)))),
      actions: [{ label: t('common.close') }],
    })
  }
  await reload()
}

/** 바꾼 사람. 마스터 키로 한 일은 default_user_id 로 남는다 */
function who(a) {
  if (a.changed_by === 'default_user_id') return t('audit.masterKey')
  return emails[a.changed_by] || a.changed_by || '—'
}

function short(id) {
  return id && id.length > 20 ? `${id.slice(0, 8)}…${id.slice(-6)}` : id || '—'
}
