// 내 사용량(일반 사용자 첫 화면): "오늘 몇 토큰 남았나"가 주인공. 아래에 내 키와 바로 가기.
// 개인 하루 한도가 있으면 그것을, 없으면 소속 팀의 한도를 크게 보인다(먼저 막히는 쪽이 의미가 있다)

import { get, post, getAllPages } from '../api.js'
import { t, formatNumber } from '../i18n.js'
import { el, meter, quotaState, loading, loadFailed, action, confirmDialog, toast, toastError } from '../ui.js'
import { createKey } from './keys.js'

export async function render(root, params, s) {
  const body = el('div', { class: 'solo' }, loading())
  root.append(body)
  async function reload() {
    try {
      const [today, keys, available] = await Promise.all([get('/gateway/today'),
        getAllPages('/key/list', { return_full_object: 'true' }, { list: 'keys' }), get('/team/available')])
      body.replaceChildren(...draw(today, keys.filter((k) => k.user_id === s.userId), available || [], s, reload))
    } catch (error) {
      body.replaceChildren(loadFailed(error, reload))
    }
  }
  await reload()
}

function greeting() {
  const hour = new Date().getHours()
  return t(hour < 12 ? 'me.morning' : hour < 18 ? 'me.afternoon' : 'me.evening')
}

/** 먼저 막히는 한도: 남은 토큰이 가장 적은 쪽(개인 또는 팀) */
function tightest(today) {
  const me = today.users?.[0]
  const candidates = []
  if (me?.tpd_limit != null) candidates.push({ label: t('me.personal'), used: me.tokens, limit: me.tpd_limit })
  for (const team of today.teams || []) {
    if (team.tpd_limit != null) candidates.push({ label: t('me.teamLimit', { team: team.team_alias || team.team_id }), used: team.tokens, limit: team.tpd_limit })
  }
  return candidates.sort((a, b) => (a.limit - a.used) - (b.limit - b.used))[0] || { label: t('meter.noLimit'), used: me?.tokens || 0, limit: null }
}

const teamName = (team) => team.team_alias || team.team_id

/** 관리자가 가입 가능으로 연 팀(설정 화면). 소속 팀이 없으면 이 카드가 첫 할 일이라 맨 위에 크게 보인다 */
function teamPick(available, noTeam, s, reload) {
  if (!available.length && !noTeam) return null
  const join = async (team) => {
    if (!(await confirmDialog(t('teampick.confirm', { team: teamName(team) }), { confirmLabel: t('teampick.join'), danger: false }))) return
    try {
      await post('/team/member_add', { team_id: team.team_id, member: { user_id: s.userId, role: 'user' } })
      toast(t('teampick.joined', { team: teamName(team) }))
      await reload()
    } catch (error) {
      toastError(error)
    }
  }
  const sorted = [...available].sort((a, b) => teamName(a).localeCompare(teamName(b)))
  return el('div', { class: `card teampick ${noTeam ? 'first' : ''}` },
    el('h2', {}, t('teampick.title')),
    noTeam ? el('p', { class: 'muted' }, t('teampick.noTeamLead')) : null,
    sorted.length ? sorted.map((team) => el('div', { class: 'keyline' },
      el('div', {}, el('b', {}, teamName(team)),
        el('div', { class: 'muted' }, t('teampick.members', { n: formatNumber((team.members_with_roles || []).length) }),
          ' · ', team.tpd_limit != null ? t('teampick.daily', { n: formatNumber(team.tpd_limit) }) : t('meter.noLimit'))),
      action(t('teampick.join'), () => join(team), noTeam ? 'primary' : '')))
      : el('p', { class: 'muted m0' }, t('teampick.none')))
}

function draw(today, keys, available, s, reload) {
  const noTeam = !(today.teams || []).length
  const pick = teamPick(available, noTeam, s, reload)
  const q = tightest(today)
  const left = q.limit != null ? Math.max(0, q.limit - q.used) : null
  const state = quotaState(q.used, q.limit)
  const hours = Math.max(0, Math.round((new Date(today.resets_at) - Date.now()) / 3600_000))
  const myUse = today.users?.[0] || { tokens: 0, requests: 0, failed: 0 }
  return [
    el('div', { class: 'greet' }, greeting()),
    el('h1', {}, s.email),
    noTeam ? pick : null,
    el('div', { class: 'card quota' },
      el('div', { class: 'top' },
        el('div', {}, el('div', { class: 'hero-label' }, t('today.tokens')),
          el('span', { class: 'big' }, formatNumber(q.used)), q.limit != null ? el('span', { class: 'of' }, ` / ${formatNumber(q.limit)}`) : null),
        el('div', { class: 'left' },
          el('b', { class: 'num' }, left == null ? t('meter.noLimit') : state === 'stop' ? t('me.blocked') : t('me.left', { n: formatNumber(left) })),
          t('me.resets', { hours }))),
      meter(q.used, q.limit, { size: 'big', right: q.label })),
    el('div', { class: 'tiles' },
      el('div', { class: 'card' }, el('h2', {}, t('me.keys', { n: keys.length })),
        keys.length ? keys.map((k) => el('div', { class: 'keyline' }, el('b', {}, k.key_alias || t('people.unnamedKey')), el('span', { class: 'mono muted' }, k.key_name)))
          : el('p', { class: 'muted m0' }, t('me.noKeys')),
        el('button', { class: 'btn small mt', type: 'button', onclick: () => createKey(s, reload) }, t('people.newKey')),
        el('a', { class: 'btn small ghost mt', href: '#/keys' }, t('me.manageKeys'))),
      el('div', { class: 'card' }, el('h2', {}, t('me.shortcuts')),
        el('a', { class: 'go', href: '#/playground' }, el('div', {}, t('nav.playground'), el('span', {}, t('me.playgroundHint'))), '→'),
        el('a', { class: 'go', href: '#/activity' }, el('div', {}, t('me.myLogs'), el('span', {}, t('me.myLogsHint', { n: formatNumber(myUse.requests), failed: formatNumber(myUse.failed) }))), '→'))),
    noTeam ? null : pick,
  ].filter(Boolean) // replaceChildren 은 null 을 글자로 넣는다
}
