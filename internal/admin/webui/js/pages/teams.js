// 팀: 목록 + 서랍(오늘 쓴 양·팀원·모델·가드레일·할 수 있는 일). 팀원 역할·한도·빼기·추가도 서랍에서 한다.
// 일반 사용자는 자기 팀만 받는다(API 가 거른다). 바꾸는 버튼은 관리자에게만 보이고, 막는 일은 API 가 한다

import { get, post, getAllPages } from '../api.js'
import { t, formatNumber } from '../i18n.js'
import { el, field, modal, confirmDialog, table, searchBox, select, action, badge, listDrawer, drawerPanel, facts, toolbar, meter, stateLabel, quotaState, loading, loadFailed, toast, toastError } from '../ui.js'
import { limitFields, limitSummary, modelPicker, modelSummary } from '../forms.js'
import { usageTrend } from '../trend.js'

export async function render(root, params, s) {
  const body = el('div', {}, loading())
  let teams = []
  let usage = {}
  // 팀 위아래 단계(조직 → 팀 → 프로젝트). 볼 수 없는 역할이면 빈 목록이다
  const tree = { orgs: {}, projects: [] }
  let query = ''
  const search = searchBox((q) => {
    query = q
    draw()
  }, t('teams.search'))
  const view = listDrawer({ columns: columns(() => usage), empty: t('teams.empty'), idOf: (team) => team.team_id, drawer: (team, close) => teamDrawer(team, s, usage, tree, reload, close) })
  root.append(toolbar(search, s.isAdmin ? el('button', { class: 'btn primary', type: 'button', onclick: () => editTeam(null, reload) }, t('teams.create')) : null), body)

  const draw = () => view.set(teams.filter((team) => !query || [team.team_alias, team.team_id].some((v) => (v || '').toLowerCase().includes(query))))
  async function reload() {
    try {
      const [list, today, orgs, projects] = await Promise.all([get('/team/list'), get('/gateway/today'),
        get('/organization/list').catch(() => []), get('/project/list').catch(() => [])])
      tree.orgs = Object.fromEntries((orgs || []).map((o) => [o.organization_id, o.organization_alias]))
      tree.projects = projects || []
      teams = list || []
      usage = Object.fromEntries((today.teams || []).map((tm) => [tm.team_id, tm]))
      body.replaceChildren(view.node)
      draw()
    } catch (error) {
      body.replaceChildren(loadFailed(error, reload))
    }
  }
  await reload()
}

const people = (team) => (team.members_with_roles || []).filter((m) => m.user_id !== 'default_user_id')

function columns(usageOf) {
  return [
    { label: t('teams.name'), render: (team) => el('b', {}, team.team_alias || team.team_id) },
    { label: t('teams.members'), class: 'num', render: (team) => formatNumber(people(team).length) },
    { label: t('people.today'), render: (team) => meter(usageOf()[team.team_id]?.tokens || 0, team.tpd_limit ?? null, { size: 'mini' }) },
    { label: t('teams.models'), render: (team) => modelSummary(team.models) },
    {
      label: t('common.status'), render: (team) => team.blocked ? stateLabel('stop', t('status.blocked'))
        : stateLabel(quotaState(usageOf()[team.team_id]?.tokens || 0, team.tpd_limit ?? null), t('status.active')),
    },
  ]
}

function projectLinks(projects) {
  if (!projects.length) return null
  return el('a', { href: '#/people?tab=projects' }, projects.map((p) => p.project_alias || p.project_id).join(', '))
}

async function run(call, reload) {
  try {
    await call()
    await reload()
  } catch (error) {
    toastError(error)
  }
}

function teamDrawer(team, s, usage, tree, reload, close) {
  const use = usage[team.team_id] || { tokens: 0 }
  return drawerPanel({
    head: { title: team.team_alias || team.team_id, sub: t('teams.drawerSub', { n: people(team).length }) }, onClose: close,
    sections: [
      { title: t('people.today'), aside: el('span', { class: 'muted' }, t('people.resets')), body: meter(use.tokens, team.tpd_limit ?? null, { size: 'big' }) },
      usageTrend('team', team.team_id, team.team_alias || team.team_id),
      { body: facts([
        [t('nav.organizations'), team.organization_id ? el('a', { href: '#/people?tab=organizations' }, tree.orgs[team.organization_id] || team.organization_id) : null],
        [t('nav.projects'), projectLinks(tree.projects.filter((p) => p.team_id === team.team_id))],
        [t('teams.models'), modelSummary(team.models)], [t('teams.limits'), limitSummary(team)], [t('teams.guardrails'), (team.metadata?.guardrails || []).join(', ') || null]]) },
      memberSection(team, s, reload),
      permissionSection(team, s),
    ],
    actions: s.isAdmin ? [
      { label: t('common.edit'), onclick: () => editTeam(team, reload) },
      team.blocked
        ? { label: t('teams.unblock'), onclick: () => run(() => post('/team/unblock', { team_id: team.team_id }), reload) }
        : { label: t('teams.block'), onclick: () => run(() => post('/team/block', { team_id: team.team_id }), reload) },
    ] : [],
    danger: s.isAdmin ? { label: t('teams.delete'), onclick: () => removeTeam(team, reload, close) } : null,
  })
}

async function guardrailPicker(selected) {
  let names = []
  try {
    const data = await get('/v2/guardrails/list')
    names = (data?.guardrails || []).map((g) => g.guardrail_name).filter(Boolean)
  } catch {
    // 가드레일 목록은 관리자만 본다. 못 읽으면 고르는 칸을 숨긴다
  }
  if (!names.length) return { node: null, read: () => selected }
  const boxes = names.map((name) => ({ name, input: el('input', { type: 'checkbox', checked: selected.includes(name) }) }))
  return {
    node: el('div', { class: 'field' }, el('label', {}, t('teams.guardrails')),
      el('div', { class: 'checks' }, boxes.map(({ name, input }) => el('label', { class: 'check' }, input, name))),
      el('div', { class: 'hint' }, t('teams.guardrailsHint'))),
    read: () => boxes.filter((b) => b.input.checked).map((b) => b.name),
  }
}

async function editTeam(team, reload) {
  try {
    const name = el('input', { required: true, value: team?.team_alias || '' })
    const models = await modelPicker(team?.models || [])
    const limits = limitFields(team || {})
    const guardrails = await guardrailPicker(team?.metadata?.guardrails || [])
    modal({
      title: team ? t('teams.edit') : t('teams.create'),
      body: el('div', {}, field(t('teams.name'), name), models.node, limits.nodes, guardrails.node),
      actions: [
        { label: t('common.cancel') },
        {
          label: t('common.save'), kind: 'primary', submit: true, onclick: async () => {
            // metadata 는 통째로 바뀌므로 다른 값은 그대로 두고 가드레일만 바꾼다
            const metadata = { ...(team?.metadata || {}), guardrails: guardrails.read() }
            if (!metadata.guardrails.length) delete metadata.guardrails
            const bodyFields = { team_alias: name.value.trim(), models: models.read(), metadata, ...limits.read() }
            if (team) await post('/team/update', { team_id: team.team_id, ...bodyFields })
            else await post('/team/new', bodyFields)
            await reload()
            toast(t('common.saved'))
          },
        },
      ],
    })
  } catch (error) {
    toastError(error)
  }
}

async function removeTeam(team, reload, close) {
  if (!(await confirmDialog(t('teams.deleteConfirm', { name: team.team_alias || team.team_id }), { confirmLabel: t('common.delete') }))) return
  close()
  await run(() => post('/team/delete', { team_ids: [team.team_id] }), reload)
}

/** 팀원 모달. 관리자는 추가·역할·삭제를 할 수 있다 */
/** 서랍의 팀원 칸. 관리자는 역할·팀원 한도·빼기·추가를 여기서 한다 */
function memberSection(team, s, reload) {
  const list = el('div')
  const refresh = async () => {
    const info = await get('/team/info', { team_id: team.team_id })
    // 팀원별 사용액·한도(team_memberships)는 team_info 가 아니라 응답 맨 위에 온다
    team = { ...team, ...(info?.team_info || {}), team_memberships: info?.team_memberships || team.team_memberships }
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
  const membership = (m) => (team.team_memberships || []).find((tm) => tm.user_id === m.user_id) || {}
  const draw = () => {
    const columns = [
      { label: t('users.email'), render: (m) => el('div', {}, el('div', {}, m.user_email || m.user_id), el('span', { class: 'muted small' }, memberLimitSummary(membership(m).litellm_budget_table))) },
      {
        label: t('teams.role'), render: (m) => {
          if (!s.isAdmin) return t(`teamRole.${m.role}`)
          const role = select([['user', t('teamRole.user')], ['admin', t('teamRole.admin')]], m.role)
          role.addEventListener('change', change(() => post('/team/member_update', { team_id: team.team_id, user_id: m.user_id, role: role.value })))
          return role
        },
      },
    ]
    if (s.isAdmin) {
      columns.push({
        label: '', class: 'actions', render: (m) => [
          action(t('teams.memberLimitsEdit'), () => editMemberLimits(team, m, membership(m), refresh)),
          action('✕', change(() => post('/team/member_delete', { team_id: team.team_id, user_id: m.user_id })), 'ghost'),
        ],
      })
    }
    list.replaceChildren(table({ rows: people(team), columns, empty: t('teams.noMembers') }))
  }
  draw()
  let addRow = null
  if (s.isAdmin) {
    const email = el('input', { type: 'email', placeholder: t('teams.memberEmail') })
    const add = el('button', { class: 'btn small', type: 'button' }, t('teams.addMember'))
    add.addEventListener('click', change(async () => {
      await post('/team/member_add', { team_id: team.team_id, member: { user_email: email.value.trim(), role: 'user' } })
      email.value = ''
    }))
    const many = el('button', { class: 'btn small ghost', type: 'button', onclick: () => addManyMembers(team, refresh) }, t('teams.addMany'))
    addRow = el('div', { class: 'add-row' }, email, add, many)
  }
  return { title: t('teams.membersCount', { n: people(team).length }), body: el('div', {}, list, addRow) }
}

/** 붙여 넣은 글에서 이메일을 뽑는다(줄·쉼표·공백으로 나눔, 대소문자 무시하고 겹친 것은 하나로) */
function parseEmails(text) {
  const seen = new Map()
  for (const part of text.split(/[\s,;]+/)) {
    if (part && !seen.has(part.toLowerCase())) seen.set(part.toLowerCase(), part)
  }
  return [...seen.values()]
}

/** 여러 명을 한 번에 팀에 넣는다. 이미 팀원이거나 형식이 틀린 이메일은 보내기 전에 걸러 결과에 따로 보인다 */
function addManyMembers(team, refresh) {
  const text = el('textarea', { rows: '8', placeholder: 'kim@example.com\nlee@example.com' })
  const role = select([['user', t('teamRole.user')], ['admin', t('teamRole.admin')]], 'user')
  const warning = el('p', { class: 'error-text', hidden: '' })
  let warned = null
  modal({
    title: t('teams.addManyTitle', { team: team.team_alias || team.team_id }),
    body: el('div', {},
      field(t('teams.addManyEmails'), text, t('teams.addManyHint')),
      field(t('teams.role'), role),
      warning),
    actions: [
      { label: t('common.cancel') },
      {
        label: t('teams.addManySubmit'), kind: 'primary', onclick: async () => {
          const emails = parseEmails(text.value)
          if (!emails.length) {
            toast(t('teams.addManyEmpty'), 'error')
            return false
          }
          const members = new Set(people(team).map((m) => (m.user_email || '').toLowerCase()))
          const invalid = emails.filter((e) => !/^[^@\s]+@[^@\s]+$/.test(e))
          const already = emails.filter((e) => !invalid.includes(e) && members.has(e.toLowerCase()))
          const fresh = emails.filter((e) => !invalid.includes(e) && !already.includes(e))
          // 없는 이메일은 서버가 새 계정으로 만든다. 오타가 계정이 되지 않게 한 번 보여 주고, 같은 목록으로 다시 누를 때만 보낸다
          const known = new Set((await getAllPages('/user/list', {}, { list: 'users', size: 'page_size' })).map((u) => (u.user_email || '').toLowerCase()))
          const unknown = fresh.filter((e) => !known.has(e.toLowerCase()))
          const unknownKey = unknown.join(',').toLowerCase()
          if (unknown.length && warned !== unknownKey) {
            warned = unknownKey
            warning.replaceChildren(t('teams.addManyUnknown', { n: unknown.length, emails: unknown.join(', ') }))
            warning.hidden = false
            return false
          }
          let results = []
          if (fresh.length) {
            const data = await post('/team/bulk_member_add', { team_id: team.team_id, members: fresh.map((e) => ({ user_email: e, role: role.value })) })
            results = data?.results || []
            await refresh()
          }
          showAddResult(results, already, invalid)
        },
      },
    ],
  })
}

function showAddResult(results, already, invalid) {
  const added = results.filter((r) => r.success).map((r) => r.user_email || r.user_id)
  // 서버는 한 트랜잭션이라 실패하면 모두 같은 사유다. 그래도 사유별로 묶어 보인다
  const failed = new Map()
  for (const r of results.filter((x) => !x.success)) failed.set(r.error, [...(failed.get(r.error) || []), r.user_email || r.user_id])
  const group = (label, emails) => emails.length ? [el('div', { class: 'result-label' }, label), el('div', { class: 'muted small' }, emails.join(', '))] : null
  modal({
    title: t('teams.addManyDone'),
    body: el('div', {},
      group(t('teams.addManyAdded', { n: added.length }), added),
      group(t('teams.addManyAlready', { n: already.length }), already),
      group(t('teams.addManyInvalid', { n: invalid.length }), invalid),
      [...failed].map(([reason, emails]) => [group(t('teams.addManyFailed', { n: emails.length }), emails), el('p', { class: 'error-text' }, reason)])),
    actions: [{ label: t('common.done'), kind: 'primary' }],
  })
}

// 팀원(role=user)에게 줄 수 있는 일. 서버가 실제로 이 라우트로 막는 것만 보인다.
// 그 밖의 라우트(/key/list·/key/bulk_update 등)는 저장만 되고 아무것도 막지 않아 화면에 두지 않는다
const MEMBER_PERMISSIONS = [
  ['generate', ['/key/generate']],
  ['serviceAccount', ['/key/service-account/generate']],
  ['update', ['/key/update']],
  ['regenerate', ['/key/regenerate']],
  ['delete', ['/key/delete']],
  ['block', ['/key/block', '/key/unblock']],
  ['resetSpend', ['/key/{key_id}/reset_spend']],
  ['activity', ['/team/daily/activity']],
  ['logs', ['/spend/logs']],
]

/** 서랍의 팀원 권한 칸. 관리자와 그 팀의 팀 관리자만 본다(API 도 둘만 허락한다) */
function permissionSection(team, s) {
  const manages = s.isAdmin || people(team).some((m) => m.user_id === s.userId && m.role === 'admin')
  if (!manages) return null
  const body = el('div', {}, loading())
  const load = async () => {
    try {
      const data = await get('/team/permissions_list', { team_id: team.team_id })
      body.replaceChildren(permissionForm(team.team_id, data?.team_member_permissions || []))
    } catch (error) {
      body.replaceChildren(loadFailed(error, load))
    }
  }
  load()
  return { title: t('teams.permissions'), body }
}

function permissionForm(teamID, granted) {
  const shown = new Set(MEMBER_PERMISSIONS.flatMap(([, routes]) => routes))
  const boxes = MEMBER_PERMISSIONS.map(([name, routes]) => ({
    name, routes, input: el('input', { type: 'checkbox', checked: routes.every((r) => granted.includes(r)) }),
  }))
  const save = el('button', { class: 'btn small', type: 'button' }, t('common.save'))
  save.addEventListener('click', async () => {
    // API 가 목록을 통째로 바꾸므로 화면에 없는 라우트(/key/info 등)는 그대로 실어 보낸다
    const next = [...granted.filter((r) => !shown.has(r)), ...boxes.filter((b) => b.input.checked).flatMap((b) => b.routes)]
    try {
      await post('/team/permissions_update', { team_id: teamID, team_member_permissions: next })
      granted = next
      toast(t('common.saved'))
    } catch (error) {
      toastError(error)
    }
  })
  return el('div', {},
    el('p', { class: 'muted small m0' }, t('teams.permissionsLead')),
    el('div', { class: 'perm-list' }, boxes.map((b) => el('label', { class: 'check' }, b.input,
      el('span', {}, t(`teamPerm.${b.name}`), el('span', { class: 'muted small mono perm-route' }, b.routes.join(' · ')))))),
    save)
}

function memberLimitSummary(budget) {
  if (!budget) return t('limits.none')
  const parts = []
  if (budget.max_budget != null) parts.push(`$${budget.max_budget}${budget.budget_duration ? `/${budget.budget_duration}` : ''}`)
  if (budget.rpm_limit != null) parts.push(t('limits.rpmShort', { n: formatNumber(budget.rpm_limit) }))
  if (budget.tpm_limit != null) parts.push(t('limits.tpmShort', { n: formatNumber(budget.tpm_limit) }))
  return parts.join(' · ') || t('limits.none')
}

/** 팀 안에서 이 사람에게만 거는 한도(팀 한도와 따로 센다). 사용액은 0 으로 되돌릴 수 있다 */
function editMemberLimits(team, member, membership, refresh) {
  const budget = membership.litellm_budget_table || {}
  const number = (value) => el('input', { type: 'number', min: '0', step: 'any', value: value ?? '', placeholder: t('limits.none') })
  const maxBudget = number(budget.max_budget)
  const rpm = number(budget.rpm_limit)
  const tpm = number(budget.tpm_limit)
  const period = select([['', t('limits.periodNone')], ['1d', t('limits.period1d')], ['7d', t('limits.period7d')], ['30d', t('limits.period30d')]], budget.budget_duration || '')
  const read = (input) => (input.value.trim() === '' ? null : Number(input.value))
  modal({
    title: t('teams.memberLimitsOf', { email: member.user_email || member.user_id }),
    body: el('div', {},
      el('p', { class: 'muted' }, t('teams.memberLimitsLead')),
      el('div', { class: 'row' }, field(t('limits.rpm'), rpm), field(t('limits.tpm'), tpm)),
      el('div', { class: 'row' }, field(t('limits.maxBudget'), maxBudget), field(t('limits.period'), period)),
      el('p', { class: 'muted m0' }, t('teams.memberSpendNow', { spend: formatNumber(membership.spend || 0, { maximumFractionDigits: 4 }) }))),
    actions: [
      {
        label: t('teams.resetSpend'), kind: 'danger', onclick: async () => {
          await post(`/team/${encodeURIComponent(team.team_id)}/member/${encodeURIComponent(member.user_id)}/reset_spend`, { reset_to: 0 })
          await refresh()
          toast(t('teams.spendReset'))
        },
      },
      { label: t('common.cancel') },
      {
        label: t('common.save'), kind: 'primary', submit: true, onclick: async () => {
          await post('/team/member_update', {
            team_id: team.team_id, user_id: member.user_id,
            max_budget_in_team: read(maxBudget), rpm_limit: read(rpm), tpm_limit: read(tpm), budget_duration: period.value || null,
          })
          await refresh()
          toast(t('common.saved'))
        },
      },
    ],
  })
}
