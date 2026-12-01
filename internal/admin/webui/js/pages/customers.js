// 고객(최종 사용자): 서비스가 요청의 user 값으로 보내는 외부 사용자별 한도·차단. 게이트웨이 로그인 계정과는 다르다

import { get, post } from '../api.js'
import { t } from '../i18n.js'
import { el, field, badge, toastError } from '../ui.js'
import { crudPage } from '../crud.js'
import { limitFields, limitSummary } from '../forms.js'

export function render(root, params, s) {
  const run = (call, reload) => async () => {
    try {
      await call()
      await reload()
    } catch (error) {
      toastError(error)
    }
  }
  return crudPage(root, s, {
    lead: t('customers.lead'), createLabel: t('customers.create'), empty: t('customers.empty'),
    load: () => get('/customer/list'),
    idOf: (c) => c.user_id,
    searchText: (c) => `${c.user_id} ${c.alias || ''}`,
    label: (c) => c.alias || c.user_id,
    columns: [
      { label: t('customers.id'), render: (c) => el('span', { class: 'mono' }, c.user_id) },
      { label: t('users.alias'), render: (c) => c.alias || '—' },
      { label: t('teams.limits'), render: (c) => limitSummary(c.litellm_budget_table || {}) },
      { label: t('common.status'), render: (c) => (c.blocked ? badge(t('status.blocked'), 'danger') : badge(t('status.active'), 'ok')) },
    ],
    form: async (c) => {
      // ID 가 열쇠라 고칠 때는 바꾸지 못한다
      const id = el('input', { required: true, value: c?.user_id || '', disabled: !!c })
      const alias = el('input', { value: c?.alias || '' })
      const limits = limitFields(c?.litellm_budget_table || {})
      return {
        nodes: [el('div', { class: 'row' }, field(t('customers.id'), id, t('customers.idHint')), field(t('users.alias'), alias)), limits.nodes],
        read: () => ({ user_id: id.value.trim(), alias: alias.value.trim() || null, ...limits.read() }),
      }
    },
    create: (v) => post('/customer/new', v),
    update: (c, v) => post('/customer/update', { ...v, user_id: c.user_id }),
    remove: (c) => post('/customer/delete', { user_ids: [c.user_id] }),
    extraActions: (c, reload) => [c.blocked
      ? { label: t('keys.unblock'), onclick: run(() => post('/customer/unblock', { user_ids: [c.user_id] }), reload) }
      : { label: t('keys.block'), onclick: run(() => post('/customer/block', { user_ids: [c.user_id] }), reload) }],
  })
}
