// 사람: 사용자·팀·키를 한곳에서. 기본 탭은 사람 목록이고, 줄을 누르면 오른쪽 서랍에 그 사람의 모든 것(오늘 쓴 양·팀·키·할 수 있는 일)이 모인다.
// "사람 추가"는 이메일 → 역할 → 팀 → (선택) 키까지 모달 하나에서 끝낸다. 팀·프로젝트·조직·키 탭은 각 화면을 그대로 쓴다(litellm 의 접근 관리 묶음)

import { get, post, getAllPages } from '../api.js'
import { t, formatDate, formatNumber } from '../i18n.js'
import { el, field, modal, confirmDialog, secretBox, table, searchBox, select, chipSelect, meter, quotaState, stateLabel, avatar, tabbedPage, loading, loadFailed, toast, toastError } from '../ui.js'
import { limitFields } from '../forms.js'
import { usageTrend } from '../trend.js'
import * as teamsPage from './teams.js'
import * as keysPage from './keys.js'
import * as projectsPage from './projects.js'
import * as organizationsPage from './organizations.js'
import { createKey } from './keys.js'

const SYSTEM_USERS = ['default_user_id'] // 사람 계정이 아닌 행(litellm 이 팀을 만들 때 넣는 기본 사용자)
const ROLE_CHOICES = ['internal_user', 'proxy_admin_viewer', 'proxy_admin']

// 목록과 서랍은 이름(user_alias)을 먼저 보인다. SSO 계정은 이메일 없이 사번 같은 ID 만 있어 누군지 알아보기 어렵다
const personName = (u) => u.user_alias || u.user_email || u.user_id
// personContact 는 이름 옆에 덧붙이는 이메일(없으면 ID)이다. 이름이 없으면 이미 이름 자리에 보이므로 비운다
const personContact = (u) => (u.user_alias ? u.user_email || u.user_id : '')

export function render(root, params, s) {
  return tabbedPage(root, params, s, {
    name: 'people', title: t('nav.people'),
    tabs: [
      { id: 'people', label: t('people.tabPeople'), render: peopleTab },
      { id: 'teams', label: t('people.tabTeams'), render: teamsPage.render },
      { id: 'projects', label: t('nav.projects'), render: projectsPage.render },
      { id: 'organizations', label: t('nav.organizations'), render: organizationsPage.render },
      { id: 'keys', label: t('people.tabKeys'), render: keysPage.render },
    ],
  })
}

/** 화면이 쓰는 자료를 한 번에 읽는다. 오늘 쓴 양은 사람·키별로 찾게 바꿔 둔다 */
async function loadAll() {
  const [users, teams, today, week, keys] = await Promise.all([
    getAllPages('/user/list', {}, { list: 'users', size: 'page_size' }),
    get('/team/list'),
    get('/gateway/today'),
    get('/gateway/today', { days: 7 }),
    getAllPages('/key/list', { return_full_object: 'true', include_team_keys: 'true' }, { list: 'keys' }),
  ])
  return {
    users: users.filter((u) => !SYSTEM_USERS.includes(u.user_id)),
    teams: teams || [],
    usage: Object.fromEntries((today.users || []).map((u) => [u.user_id, u])),
    weekUsage: Object.fromEntries((week.users || []).map((u) => [u.user_id, u])),
    keyUsage: Object.fromEntries((today.keys || []).map((k) => [k.token, k])),
    keys,
  }
}

function teamName(data, id) {
  const team = data.teams.find((tm) => tm.team_id === id)
  return team?.team_alias || id
}

/** 사람의 오늘 상태: 쓴 양·하루 한도·막힌 요청으로 정한다 */
function personState(u, use) {
  const used = use?.tokens || 0
  const state = quotaState(used, u.tpd_limit ?? null)
  if (state === 'stop') return ['stop', t('meter.blocked')]
  if (state === 'warn') return ['warn', t('meter.soonShort')]
  return used > 0 ? ['ok', t('people.active')] : ['', t('people.idle')]
}

async function peopleTab(root, params, s) {
  const body = el('div', {}, loading())
  root.append(body)
  let data
  try {
    data = await loadAll()
  } catch (error) {
    body.replaceChildren(loadFailed(error))
    return
  }
  let query = ''
  let filter = params.get('team') || 'all'
  let selected = params.get('user')

  const near = (u) => personState(u, data.usage[u.user_id])[0] !== '' && personState(u, data.usage[u.user_id])[0] !== 'ok'
  const filters = [['all', t('people.all', { n: data.users.length })],
    ...data.teams.map((tm) => [tm.team_id, `${tm.team_alias || tm.team_id} ${data.users.filter((u) => (u.teams || []).includes(tm.team_id)).length}`]),
    ['near', t('people.near', { n: data.users.filter(near).length })]]
  const chips = chipSelect(filters, filter, (v) => {
    filter = v
    draw()
  })
  const search = searchBox((q) => {
    query = q
    draw()
  }, t('people.search'))
  const add = s.isAdmin ? el('button', { class: 'btn primary', type: 'button', onclick: () => addPerson(data, reload) }, t('people.add')) : null
  // 일괄 바꾸기: 체크한 사람(user_id). 버튼은 한 명 이상 골랐을 때만 보인다
  const picked = new Set()
  const bulk = el('button', { class: 'btn hidden', type: 'button', onclick: () => bulkEdit(data.users.filter((u) => picked.has(u.user_id)), async () => {
    picked.clear()
    await reload()
  }) })
  const showBulk = () => {
    bulk.textContent = t('people.bulkEdit', { n: picked.size })
    bulk.classList.toggle('hidden', picked.size === 0)
  }
  const layout = el('div', { class: 'people' })
  body.replaceChildren(el('div', { class: 'toolbar' }, search, chips.node, add ? el('div', { class: 'push' }, bulk, add) : null), layout)

  async function reload() {
    data = await loadAll()
    for (const id of picked) if (!data.users.some((u) => u.user_id === id)) picked.delete(id)
    showBulk()
    draw()
  }

  /** 고르는 칸. actions 칸이라 눌러도 줄 클릭(서랍 열기)이 일어나지 않는다 */
  function pickColumn(rows) {
    const boxes = []
    const all = el('input', { type: 'checkbox', 'aria-label': t('people.pickAll'), checked: rows.length > 0 && rows.every((u) => picked.has(u.user_id)) })
    all.addEventListener('change', () => {
      for (const { u, box } of boxes) {
        box.checked = all.checked
        if (all.checked) picked.add(u.user_id)
        else picked.delete(u.user_id)
      }
      showBulk()
    })
    return {
      label: all, class: 'actions pick', render: (u) => {
        const box = el('input', { type: 'checkbox', 'aria-label': u.user_email || u.user_id, checked: picked.has(u.user_id) })
        box.addEventListener('change', () => {
          if (box.checked) picked.add(u.user_id)
          else picked.delete(u.user_id)
          all.checked = boxes.every((b) => b.box.checked)
          showBulk()
        })
        boxes.push({ u, box })
        return box
      },
    }
  }

  function draw() {
    const rows = data.users
      .filter((u) => filter === 'all' || (filter === 'near' ? near(u) : (u.teams || []).includes(filter)))
      .filter((u) => !query || [u.user_email, u.user_alias, u.user_id].some((v) => (v || '').toLowerCase().includes(query)))
      .sort((a, b) => (data.usage[b.user_id]?.tokens || 0) - (data.usage[a.user_id]?.tokens || 0))
    const list = table({
      rows, empty: t('people.empty'), onRowClick: (u) => select(u.user_id),
      columns: [
        ...(s.isAdmin ? [pickColumn(rows)] : []),
        { label: t('people.person'), render: (u) => el('div', { class: 'person' }, avatar(personName(u), 's'), el('div', {}, el('b', {}, personName(u)), ...(personContact(u) ? [el('span', {}, `${personContact(u)} · `)] : []), el('span', { class: u.user_role === 'proxy_admin' ? 'admin' : '' }, t(`role.${u.user_role}`)))) },
        { label: t('people.teams'), render: (u) => teamChips(data, u.teams || []) },
        { label: t('people.today'), render: (u) => meter(data.usage[u.user_id]?.tokens || 0, u.tpd_limit ?? null, { size: 'mini' }) },
        { label: t('people.week'), render: (u) => el('span', { class: 'week-used' }, t('people.tokensN', { n: formatNumber(data.weekUsage[u.user_id]?.tokens || 0) })) },
        { label: t('common.status'), render: (u) => stateLabel(...personState(u, data.usage[u.user_id])) },
      ],
    })
    // 고른 줄을 칠한다(표는 줄마다 클릭만 걸어 두었으므로 여기서 표시한다)
    list.querySelectorAll('tbody tr').forEach((tr, i) => tr.classList.toggle('selected', rows[i]?.user_id === selected))
    const person = data.users.find((u) => u.user_id === selected)
    layout.classList.toggle('open', !!person)
    layout.replaceChildren(...(person ? [list, drawer(person)] : [list])) // replaceChildren 은 null 을 글자로 넣는다
  }

  function select(userID) {
    selected = selected === userID ? null : userID
    // 주소에 남겨 다시 열거나 링크로 보낼 수 있게 한다(화면은 다시 그리지 않는다)
    const next = new URLSearchParams(params)
    if (selected) next.set('user', selected)
    else next.delete('user')
    history.replaceState(null, '', `#/people?${next}`)
    draw()
  }

  function drawer(u) {
    const use = data.usage[u.user_id] || { tokens: 0 }
    const keys = data.keys.filter((k) => k.user_id === u.user_id)
    const act = (label, fn) => el('button', { class: 'btn', type: 'button', onclick: fn }, label)
    const trend = usageTrend('user', u.user_id, u.user_email || u.user_id)
    return el('aside', { class: 'drawer' },
      el('div', { class: 'd-head' }, avatar(personName(u), 'l'),
        el('div', {}, el('b', {}, personName(u)), el('span', {}, [...(personContact(u) ? [personContact(u)] : []), t(`role.${u.user_role}`), ...(u.teams || []).map((id) => teamName(data, id)), t('people.since', { date: formatDate(u.created_at) })].join(' · '))),
        el('button', { class: 'btn ghost small', type: 'button', onclick: () => select(u.user_id) }, t('common.close'))),
      el('div', { class: 'd-sec' },
        el('h3', {}, t('people.today'), el('span', { class: 'muted' }, t('people.resets'))),
        meter(use.tokens, u.tpd_limit ?? null, { size: 'big' })),
      el('div', { class: 'd-sec' }, el('h3', {}, trend.title, trend.aside), trend.body),
      el('div', { class: 'd-sec' },
        el('h3', {}, t('people.teams'), s.isAdmin ? el('button', { class: 'btn ghost', type: 'button', onclick: () => joinTeam(u, data, reload) }, t('people.joinTeam')) : null),
        (u.teams || []).length ? teamChips(data, u.teams) : el('span', { class: 'muted' }, t('people.noTeam'))),
      el('div', { class: 'd-sec' },
        el('h3', {}, t('people.keys', { n: keys.length }), s.isAdmin ? el('button', { class: 'btn ghost', type: 'button', onclick: () => createKey(s, reload, null, { userId: u.user_id, teamId: (u.teams || [])[0] }) }, t('people.newKey')) : null),
        keys.length ? keys.map((k) => el('div', { class: 'keyline' }, el('b', {}, k.key_alias || t('people.unnamedKey')), el('span', { class: 'mono muted' }, k.key_name),
          // 한도가 없는 키는 빈 막대 대신 쓴 양만 글로 보인다
          k.tpd_limit != null ? meter(data.keyUsage[k.token]?.tokens || 0, k.tpd_limit, { size: 'mini', legend: false })
            : el('span', { class: 'key-used' }, t('people.keyUsed', { n: formatNumber(data.keyUsage[k.token]?.tokens || 0) }))))
          : el('span', { class: 'muted' }, t('people.noKeys'))),
      s.isAdmin ? el('div', { class: 'd-sec' }, el('h3', {}, t('people.actions')),
        el('div', { class: 'd-actions' },
          act(t('people.editLimits'), () => editUser(u, reload)),
          act(t('people.inviteAgain'), () => showInvite(u.user_id, u.user_email)),
          act(t('people.resetPassword'), () => resetPassword(u)),
          act(t('people.newKey'), () => createKey(s, reload, null, { userId: u.user_id, teamId: (u.teams || [])[0] })),
          // 이미 SSO 에 묶인 계정은 다른 SSO 계정을 받을 수 없다(API 가 409)
          u.sso_user_id ? null : act(t('people.mergeSSO'), () => mergeSSO(u, data, reload))),
        el('button', { class: 'danger-link', type: 'button', onclick: () => removeUser(u, async () => {
          selected = null
          await reload()
        }) }, t('people.delete'))) : null)
  }

  draw()
  if (params.get('add') === '1' && s.isAdmin) addPerson(data, reload)
}

function teamChips(data, ids) {
  if (!ids.length) return el('span', { class: 'muted' }, '—')
  const shown = ids.slice(0, 2).map((id) => el('span', { class: 'chip static' }, teamName(data, id)))
  return el('div', { class: 'chips' }, shown, ids.length > 2 ? el('span', { class: 'chip static' }, `+${ids.length - 2}`) : null)
}

/** 초대 링크. 이 화면의 주소(/ui/)에 #/invite 를 붙인다 */
function inviteURL(invitationID) {
  return `${location.origin}${location.pathname}#/invite?${new URLSearchParams({ id: invitationID })}`
}

async function showInvite(userID, email) {
  try {
    const invitation = await post('/invitation/new', { user_id: userID })
    modal({
      title: t('users.inviteReady'),
      body: el('div', {}, el('p', { class: 'muted' }, t('users.inviteLead', { email: email || userID })), secretBox(inviteURL(invitation.id))),
      actions: [{ label: t('common.done'), kind: 'primary' }],
    })
  } catch (error) {
    toastError(error)
  }
}

/** 사람 추가: 이메일·역할·팀을 정하고, 원하면 키까지. 결과(초대 링크·키)는 한 화면에 한 번만 보여 준다 */
function addPerson(data, reload) {
  const email = el('input', { type: 'email', required: true, placeholder: 'name@example.com' })
  let role = 'internal_user'
  const roleSeg = el('div', { class: 'seg' })
  const drawRoles = () => roleSeg.replaceChildren(...ROLE_CHOICES.map((r) => el('button', {
    type: 'button', class: r === role ? 'on' : '', onclick: () => {
      role = r
      drawRoles()
    },
  }, el('b', {}, t(`role.${r}`)), el('span', {}, t(`people.roleHint.${r}`)))))
  drawRoles()
  const hint = el('div', { class: 'hint' })
  const team = chipSelect([...data.teams.map((tm) => [tm.team_id, tm.team_alias || tm.team_id]), ['', t('people.later')]], data.teams[0]?.team_id || '', (v) => showTeamHint(v))
  function showTeamHint(id) {
    const tm = data.teams.find((x) => x.team_id === id)
    hint.textContent = tm ? t('people.teamHint', { limit: tm.tpd_limit != null ? t('limits.tpdShort', { n: formatNumber(tm.tpd_limit) }) : t('limits.none'), models: (tm.models || []).length || t('models.all') }) : ''
  }
  showTeamHint(team.value())
  const withKey = el('input', { type: 'checkbox', class: 'switch', checked: true })
  modal({
    title: t('people.addTitle'),
    body: el('div', {},
      el('p', { class: 'lead' }, t('people.addLead')),
      field(t('users.email'), email),
      el('div', { class: 'field' }, el('label', {}, t('users.role')), roleSeg),
      el('div', { class: 'field' }, el('label', {}, t('users.team')), team.node, hint),
      el('label', { class: 'toggle' }, el('div', {}, el('b', {}, t('people.withKey')), el('span', {}, t('people.withKeyHint'))), withKey)),
    actions: [
      { label: t('common.cancel') },
      {
        label: t('people.createInvite'), kind: 'primary', submit: true, onclick: async () => {
          const teamID = team.value() || null
          const user = await post('/user/new', { user_email: email.value.trim(), user_role: role, team_id: teamID, auto_create_key: false })
          const invitation = await post('/invitation/new', { user_id: user.user_id })
          let key = null
          if (withKey.checked) {
            key = await post('/key/generate', { user_id: user.user_id, team_id: teamID, key_alias: `${email.value.trim().split('@')[0]}-key` })
          }
          await reload()
          modal({
            title: t('people.added'),
            body: el('div', {}, el('p', { class: 'muted' }, t('users.inviteLead', { email: user.user_email })),
              el('div', { class: 'result-label' }, t('people.inviteLink')), secretBox(inviteURL(invitation.id)),
              key ? [el('div', { class: 'result-label' }, t('people.keyOnce')), secretBox(key.key)] : null),
            actions: [{ label: t('common.done'), kind: 'primary' }],
          })
        },
      },
    ],
  })
  email.focus()
}

function joinTeam(u, data, reload) {
  const options = data.teams.filter((tm) => !(u.teams || []).includes(tm.team_id)).map((tm) => [tm.team_id, tm.team_alias || tm.team_id])
  if (!options.length) return toast(t('people.allTeams'))
  const team = select(options)
  const role = select([['user', t('teamRole.user')], ['admin', t('teamRole.admin')]], 'user')
  modal({
    title: t('people.joinTeamOf', { email: u.user_email || u.user_id }),
    body: el('div', { class: 'row' }, field(t('users.team'), team), field(t('teams.role'), role)),
    actions: [{ label: t('common.cancel') }, {
      label: t('people.joinTeam'), kind: 'primary', submit: true, onclick: async () => {
        await post('/team/member_add', { team_id: team.value, member: { user_id: u.user_id, role: role.value } })
        await reload()
      },
    }],
  })
}

/** SSO 로 따로 생긴 계정(회사 IdP 가 이메일을 주지 않아 사번으로 생긴다)을 이 계정에 합친다. 고른 계정은 지워진다 */
function mergeSSO(u, data, reload) {
  // 이메일 없이 SSO 로 생긴 사번 계정만. 이메일로 묶인 정상 계정을 골라 지우는 실수를 막는다
  const candidates = data.users.filter((x) => x.sso_user_id && !x.user_email && x.user_id !== u.user_id)
  if (!candidates.length) return toast(t('people.mergeSSONone'))
  const source = select(candidates.map((x) => [x.user_id, x.user_alias ? `${x.user_alias} (${x.user_id})` : x.user_id]))
  const warning = el('p', { class: 'error-text' })
  const target = u.user_email || u.user_id
  const showWarning = () => (warning.textContent = t('people.mergeSSOWarn', { source: source.value, target }))
  source.addEventListener('change', showWarning)
  showWarning()
  modal({
    title: t('people.mergeSSOTitle', { email: target }),
    body: el('div', {}, el('p', { class: 'muted' }, t('people.mergeSSOLead')), field(t('people.mergeSSOSource'), source), warning),
    actions: [{ label: t('common.cancel') }, {
      label: t('people.mergeSSO'), kind: 'danger solid', submit: true, onclick: async () => {
        await post('/gateway/user/merge_sso', { target_user_id: u.user_id, source_user_id: source.value })
        await reload()
        toast(t('people.mergeSSODone'))
      },
    }],
  })
}

function editUser(u, reload) {
  const alias = el('input', { value: u.user_alias || '' })
  const role = select(['internal_user', 'internal_user_viewer', 'proxy_admin_viewer', 'proxy_admin'].map((r) => [r, t(`role.${r}`)]), u.user_role)
  const limits = limitFields(u)
  modal({
    title: t('users.edit', { email: u.user_email || u.user_id }),
    body: el('div', {}, el('div', { class: 'row' }, field(t('users.alias'), alias), field(t('users.role'), role)), limits.nodes),
    actions: [{ label: t('common.cancel') }, {
      label: t('common.save'), kind: 'primary', submit: true, onclick: async () => {
        await post('/user/update', { user_id: u.user_id, user_alias: alias.value.trim() || null, user_role: role.value, ...limits.read() })
        await reload()
        toast(t('common.saved'))
      },
    }],
  })
}

/** 고른 사람들의 역할·하루 토큰 한도를 한 번에. 고르지 않은 항목은 보내지 않아 그대로 둔다 */
function bulkEdit(users, reload) {
  const role = select([['', t('people.bulkKeep')], ...['internal_user', 'internal_user_viewer', 'proxy_admin_viewer', 'proxy_admin'].map((r) => [r, t(`role.${r}`)])], '')
  const changeTpd = el('input', { type: 'checkbox' })
  const tpd = el('input', { type: 'number', min: '0', step: '1', disabled: true, placeholder: t('limits.none') })
  changeTpd.addEventListener('change', () => {
    tpd.disabled = !changeTpd.checked
    if (changeTpd.checked) tpd.focus()
  })
  modal({
    title: t('people.bulkTitle', { n: users.length }),
    body: el('div', {},
      el('p', { class: 'muted' }, users.map((u) => u.user_email || u.user_id).join(', ')),
      field(t('users.role'), role),
      el('div', { class: 'field' }, el('label', { class: 'check' }, changeTpd, t('people.bulkTpd')), tpd, el('div', { class: 'hint' }, t('people.bulkTpdHint')))),
    actions: [{ label: t('common.cancel') }, {
      label: t('common.save'), kind: 'primary', submit: true, onclick: async () => {
        const change = {}
        if (role.value) change.user_role = role.value
        if (changeTpd.checked) change.tpd_limit = tpd.value.trim() === '' ? null : Number(tpd.value)
        if (!Object.keys(change).length) {
          toast(t('people.bulkNothing'), 'error')
          return false
        }
        const data = await post('/user/bulk_update', { users: users.map((u) => ({ user_id: u.user_id, ...change })) })
        await reload()
        const failed = (data?.results || []).filter((r) => !r.success)
        if (!failed.length) return toast(t('people.bulkDone', { n: data?.successful_updates ?? users.length }))
        modal({
          title: t('people.bulkPartial', { ok: data.successful_updates, failed: failed.length }),
          body: el('div', {}, failed.map((r) => el('p', { class: 'm0' }, el('b', {}, users.find((u) => u.user_id === r.user_id)?.user_email || r.user_id), ' — ', el('span', { class: 'error-text' }, r.error)))),
          actions: [{ label: t('common.done'), kind: 'primary' }],
        })
      },
    }],
  })
}

/** 임시 비밀번호(정책: 12자 이상, 대·소문자·숫자·기호). 받은 사람은 다음 로그인 때 새 비밀번호를 정해야 한다 */
function temporaryPassword() {
  const pick = (chars, n) => Array.from(crypto.getRandomValues(new Uint32Array(n)), (v) => chars[v % chars.length]).join('')
  const parts = pick('ABCDEFGHJKLMNPQRSTUVWXYZ', 3) + pick('abcdefghijkmnpqrstuvwxyz', 6) + pick('23456789', 3) + pick('!@#$%*?', 2)
  return Array.from(parts).sort(() => crypto.getRandomValues(new Uint8Array(1))[0] - 128).join('')
}

async function resetPassword(u) {
  if (!(await confirmDialog(t('people.resetConfirm', { email: u.user_email || u.user_id }), { confirmLabel: t('people.resetPassword'), danger: false }))) return
  const password = temporaryPassword()
  try {
    await post('/user/update', { user_id: u.user_id, password })
    modal({
      title: t('people.resetDone'),
      body: el('div', {}, el('p', { class: 'muted' }, t('people.resetLead')), secretBox(password)),
      actions: [{ label: t('common.done'), kind: 'primary' }],
    })
  } catch (error) {
    toastError(error)
  }
}

async function removeUser(u, after) {
  if (!(await confirmDialog(t('users.deleteConfirm', { email: u.user_email || u.user_id }), { confirmLabel: t('common.delete') }))) return
  try {
    await post('/user/delete', { user_ids: [u.user_id] })
    await after()
  } catch (error) {
    toastError(error)
  }
}
