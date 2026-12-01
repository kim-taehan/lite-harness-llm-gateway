// 조직: 여러 팀을 묶어 조직 단위 모델·한도를 건다. 팀이 남아 있는 조직은 지울 수 없다(API 규칙)

import { get, post, patch, api } from '../api.js'
import { t, formatNumber } from '../i18n.js'
import { el, field, modal, table, action, select, toastError } from '../ui.js'
import { crudPage } from '../crud.js'
import { limitFields, limitSummary, modelPicker, modelSummary } from '../forms.js'

export function render(root, params, s) {
  return crudPage(root, s, {
    lead: t('orgs.lead'), createLabel: t('orgs.create'), empty: t('orgs.empty'),
    load: () => get('/organization/list'),
    idOf: (o) => o.organization_id,
    searchText: (o) => o.organization_alias,
    label: (o) => o.organization_alias || o.organization_id,
    columns: [
      { label: t('orgs.name'), render: (o) => o.organization_alias },
      { label: t('orgs.teams'), class: 'num', render: (o) => formatNumber((o.teams || []).length) },
      { label: t('orgs.members'), class: 'num', render: (o) => formatNumber((o.members || []).length) },
      { label: t('teams.models'), render: (o) => modelSummary(o.models) },
      { label: t('teams.limits'), render: (o) => limitSummary(o.litellm_budget_table || {}) },
    ],
    form: async (o) => {
      const name = el('input', { required: true, value: o?.organization_alias || '' })
      const models = await modelPicker(o?.models || [])
      const limits = limitFields(o?.litellm_budget_table || {})
      return {
        nodes: [field(t('orgs.name'), name), models.node, limits.nodes],
        read: () => ({ organization_alias: name.value.trim(), models: models.read(), ...limits.read() }),
      }
    },
    create: (v) => post('/organization/new', v),
    update: (o, v) => patch(`/v2/organization/${encodeURIComponent(o.organization_id)}`, v),
    remove: (o) => api('DELETE', '/organization/delete', { body: { organization_ids: [o.organization_id] } }),
    extraActions: (o, reload) => [{ label: t('orgs.manageMembers'), onclick: () => members(o, reload) }],
  })
}

// 조직 역할은 정보로만 저장한다(조직 관리자 권한은 만들지 않았다, 설계 9장)
const roles = () => [['internal_user', t('role.internal_user')], ['internal_user_viewer', t('role.internal_user_viewer')], ['org_admin', t('orgs.orgAdmin')]]

function members(org, reload) {
  const list = el('div')
  const refresh = async () => {
    org = await get('/organization/info', { organization_id: org.organization_id })
    draw()
    reload()
  }
  const change = (call) => async () => {
    try {
      await call()
      await refresh()
    } catch (error) {
      toastError(error)
    }
  }
  const draw = () => list.replaceChildren(table({
    rows: org.members || [], empty: t('teams.noMembers'),
    columns: [
      { label: t('users.email'), render: (m) => m.user_email || m.user_id },
      {
        label: t('teams.role'), render: (m) => {
          const role = select(roles(), m.user_role)
          role.addEventListener('change', change(() => api('PATCH', '/organization/member_update', { body: { organization_id: org.organization_id, user_id: m.user_id, role: role.value } })))
          return role
        },
      },
      { label: '', class: 'actions', render: (m) => action(t('teams.removeMember'), change(() => api('DELETE', '/organization/member_delete', { body: { organization_id: org.organization_id, user_id: m.user_id } })), 'danger') },
    ],
  }))
  draw()
  const email = el('input', { type: 'email', placeholder: t('teams.memberEmail') })
  const role = select(roles(), 'internal_user')
  const add = el('button', { class: 'btn', type: 'button' }, t('teams.addMember'))
  add.addEventListener('click', change(async () => {
    await post('/organization/member_add', { organization_id: org.organization_id, member: { user_email: email.value.trim(), role: role.value } })
    email.value = ''
  }))
  modal({ title: t('orgs.membersOf', { name: org.organization_alias }), wide: true, body: el('div', {}, list, el('div', { class: 'toolbar mt' }, email, role, add)), actions: [{ label: t('common.close') }] })
}
