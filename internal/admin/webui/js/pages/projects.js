// 프로젝트: 팀 안에서 용도별로 키를 묶어 한도를 나눈다. 프로젝트는 반드시 팀 하나에 속한다

import { get, post, api } from '../api.js'
import { t } from '../i18n.js'
import { el, field, select, badge } from '../ui.js'
import { crudPage } from '../crud.js'
import { limitFields, limitSummary, modelPicker, modelSummary } from '../forms.js'

export async function render(root, params, s) {
  let teams = []
  const teamName = (id) => teams.find((tm) => tm.team_id === id)?.team_alias || id || '—'
  return crudPage(root, s, {
    lead: t('projects.lead'), createLabel: t('projects.create'), empty: t('projects.empty'),
    load: async () => {
      teams = (await get('/team/list')) || []
      return get('/project/list')
    },
    idOf: (p) => p.project_id,
    searchText: (p) => `${p.project_alias || ''} ${teamName(p.team_id)}`,
    label: (p) => p.project_alias || p.project_id,
    columns: [
      { label: t('projects.name'), render: (p) => p.project_alias || p.project_id },
      { label: t('keys.team'), render: (p) => teamName(p.team_id) },
      { label: t('teams.models'), render: (p) => modelSummary(p.models) },
      { label: t('teams.limits'), render: (p) => limitSummary(p.litellm_budget_table || {}) },
      { label: t('common.status'), render: (p) => (p.blocked ? badge(t('status.blocked'), 'danger') : badge(t('status.active'), 'ok')) },
    ],
    form: async (p) => {
      const name = el('input', { required: true, value: p?.project_alias || '' })
      const description = el('input', { value: p?.description || '' })
      const team = select(teams.map((tm) => [tm.team_id, tm.team_alias || tm.team_id]), p?.team_id)
      const blocked = el('input', { type: 'checkbox', checked: !!p?.blocked })
      const models = await modelPicker(p?.models || [])
      const limits = limitFields(p?.litellm_budget_table || {})
      return {
        nodes: [el('div', { class: 'row' }, field(t('projects.name'), name), field(t('keys.team'), team)), field(t('guardrails.description'), description),
          models.node, limits.nodes, el('div', { class: 'field' }, el('label', { class: 'check' }, blocked, t('projects.blocked')))],
        read: () => ({ project_alias: name.value.trim(), description: description.value.trim() || null, team_id: team.value, models: models.read(), blocked: blocked.checked, ...limits.read() }),
      }
    },
    create: (v) => post('/project/new', v),
    update: (p, v) => post('/project/update', { project_id: p.project_id, ...v }),
    remove: (p) => api('DELETE', '/project/delete', { body: { project_ids: [p.project_id] } }),
  })
}
