// 활동: 요청 기록(모두, 일반 사용자는 자기 것)과 변경 기록(관리자·읽기 관리자). 사용량 CSV 도 여기서 받는다

import { api, errorMessage } from '../api.js'
import { t } from '../i18n.js'
import { el, tabbedPage, toastError } from '../ui.js'
import * as logs from './logs.js'
import * as audit from './audit.js'

export function render(root, params, s) {
  const tabs = [{ id: 'requests', label: t('activity.requests'), render: logs.render }]
  if (s.canViewAll) tabs.push({ id: 'changes', label: t('activity.changes'), render: audit.render })
  return tabbedPage(root, params, s, { name: 'activity', title: s.canViewAll ? t('nav.activity') : t('me.myLogs'), tabs })
    .then(() => root.querySelector('.page-head')?.append(exportButton()))
}

const day = (date) => date.toISOString().slice(0, 10)

/** 최근 30일 사용량 CSV(날짜·모델별). 내려받기 API 도 로그인 키가 있어야 해서 링크 대신 받아서 저장한다 */
function exportButton() {
  const button = el('button', { class: 'btn', type: 'button' }, t('home.exportCsv'))
  button.addEventListener('click', async () => {
    button.disabled = true
    try {
      const end = new Date()
      const start = new Date(end.getTime() - 29 * 86400_000)
      const res = await api('GET', '/user/daily/activity/export', { raw: true, query: { start_date: day(start), end_date: day(end), export_type: 'daily_with_models', format: 'csv' } })
      if (!res.ok) throw new Error(`HTTP ${res.status}: ${errorMessage(await res.text(), res.status)}`)
      const url = URL.createObjectURL(await res.blob())
      const link = el('a', { href: url, download: `usage-${day(start)}-${day(end)}.csv` })
      document.body.append(link)
      link.click()
      link.remove()
      setTimeout(() => URL.revokeObjectURL(url), 1000)
    } catch (error) {
      toastError(error)
    } finally {
      button.disabled = false
    }
  })
  return button
}
