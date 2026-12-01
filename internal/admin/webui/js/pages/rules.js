// 규칙: 요청에 걸리는 것과 게이트웨이 설정을 한곳에. 자주 쓰는 가드레일·설정을 앞에, 조직·프로젝트·태그·고객은 뒤에 둔다

import { t } from '../i18n.js'
import { tabbedPage } from '../ui.js'
import * as guardrails from './guardrails.js'
import * as settings from './settings.js'
import * as organizations from './organizations.js'
import * as projects from './projects.js'
import * as tags from './tags.js'
import * as customers from './customers.js'

export function render(root, params, s) {
  const tabs = [
    s.isAdmin && { id: 'guardrails', label: t('nav.guardrails'), render: guardrails.render },
    s.isAdmin && { id: 'settings', label: t('rules.settings'), render: settings.render },
    { id: 'organizations', label: t('nav.organizations'), render: organizations.render },
    { id: 'projects', label: t('nav.projects'), render: projects.render },
    { id: 'tags', label: t('nav.tags'), render: tags.render },
    { id: 'customers', label: t('nav.customers'), render: customers.render },
  ].filter(Boolean)
  return tabbedPage(root, params, s, { name: 'rules', title: t('nav.rules'), sub: t('rules.sub'), tabs })
}
