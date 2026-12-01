// 태그: 요청에 붙인 태그(metadata.tags)별 모델·한도. 목록 API 는 태그 이름을 키로 한 객체를 준다

import { get, post } from '../api.js'
import { t } from '../i18n.js'
import { el, field } from '../ui.js'
import { crudPage } from '../crud.js'
import { limitFields, limitSummary, modelPicker, modelSummary } from '../forms.js'

export function render(root, params, s) {
  return crudPage(root, s, {
    lead: t('tags.lead'), createLabel: t('tags.create'), empty: t('tags.empty'),
    load: async () => Object.values((await get('/tag/list')) || {}),
    idOf: (tag) => tag.name,
    searchText: (tag) => `${tag.name} ${tag.description || ''}`,
    label: (tag) => tag.name,
    columns: [
      { label: t('tags.name'), render: (tag) => el('span', { class: 'mono' }, tag.name) },
      { label: t('guardrails.description'), render: (tag) => tag.description || '—' },
      { label: t('teams.models'), render: (tag) => modelSummary(tag.models) },
      { label: t('teams.limits'), render: (tag) => limitSummary(tag.litellm_budget_table || {}) },
    ],
    form: async (tag) => {
      // 이름이 열쇠라 고칠 때는 바꾸지 못한다
      const name = el('input', { required: true, value: tag?.name || '', disabled: !!tag })
      const description = el('input', { value: tag?.description || '' })
      const models = await modelPicker(tag?.models || [])
      const limits = limitFields(tag?.litellm_budget_table || {})
      return {
        nodes: [field(t('tags.name'), name, t('tags.nameHint')), field(t('guardrails.description'), description), models.node, limits.nodes],
        read: () => ({ name: name.value.trim(), description: description.value.trim() || null, models: models.read(), ...limits.read() }),
      }
    },
    create: (v) => post('/tag/new', v),
    update: (tag, v) => post('/tag/update', { ...v, name: tag.name }),
    remove: (tag) => post('/tag/delete', { name: tag.name }),
  })
}
