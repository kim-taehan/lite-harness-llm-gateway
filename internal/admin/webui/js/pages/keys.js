// 가상 키: 목록 + 서랍(오늘 쓴 양·주인·팀·모델·만료·할 수 있는 일). 만든 직후 한 번만 키를 보여 준다.
// 일반 사용자는 자기 키만 받는다(API 가 거른다)

import { get, post, getAllPages } from '../api.js'
import { t, formatDate, formatNumber } from '../i18n.js'
import { el, field, modal, confirmDialog, secretBox, searchBox, select, chipSelect, listDrawer, drawerPanel, facts, toolbar, meter, stateLabel, quotaState, loading, loadFailed, toast, toastError } from '../ui.js'
import { limitFields, limitSummary, modelPicker, modelSummary } from '../forms.js'

export async function render(root, params, s) {
  const body = el('div', {}, loading())
  let keys = []
  let usage = {}
  let owners = {}
  let teamNames = {}
  let query = ''
  const search = searchBox((q) => {
    query = q
    draw()
  }, t('keys.search'))
  const ctx = { usage: () => usage, owner: (k) => ownerLabel(k, owners), team: (k) => k.team_alias || teamNames[k.team_id] || k.team_id }
  const view = listDrawer({ columns: columns(ctx), empty: t('keys.empty'), idOf: (k) => k.token, drawer: (k, close) => keyDrawer(k, s, ctx, reload, close) })
  root.append(toolbar(search, el('button', { class: 'btn primary', type: 'button', onclick: () => createKey(s, reload) }, t('keys.create'))), body)

  const draw = () => view.set(keys.filter((k) => !query || [k.key_alias, k.key_name, ctx.team(k), ctx.owner(k)].some((v) => (v || '').toLowerCase().includes(query))))
  async function reload() {
    try {
      const [list, today, users, teams] = await Promise.all([
        getAllPages('/key/list', { return_full_object: 'true', include_team_keys: 'true' }, { list: 'keys' }),
        get('/gateway/today'),
        // 주인 이메일은 관리자만 읽을 수 있다. 일반 사용자는 자기 키뿐이라 없어도 된다
        s.canViewAll ? getAllPages('/user/list', {}, { list: 'users', size: 'page_size' }) : Promise.resolve([]),
        get('/team/list'),
      ])
      keys = list
      usage = Object.fromEntries((today.keys || []).map((k) => [k.token, k]))
      owners = Object.fromEntries(users.map((u) => [u.user_id, u.user_email]))
      // 키 목록의 team_alias 는 비어 올 때가 있어 팀 목록으로 채운다
      teamNames = Object.fromEntries((teams || []).map((tm) => [tm.team_id, tm.team_alias]))
      body.replaceChildren(view.node)
      draw()
    } catch (error) {
      body.replaceChildren(loadFailed(error, reload))
    }
  }
  await reload()
}

/** 서비스 계정 키는 사람 없이 팀에만 붙는다. litellm 처럼 metadata.service_account_id 로 가른다 */
function isServiceAccount(k) {
  return !k.user_id && !!k.metadata?.service_account_id
}

function ownerLabel(k, owners) {
  if (isServiceAccount(k)) return t('keysvc.serviceAccount')
  return owners[k.user_id] || k.user_id || '—'
}

/** 키 상태: 차단·팀 차단·만료가 먼저, 그다음 오늘 한도 */
function keyState(k, used) {
  if (k.blocked) return ['stop', t('status.blocked')]
  if (k.team_blocked) return ['stop', t('status.teamBlocked')]
  if (k.expires && new Date(k.expires) < new Date()) return ['warn', t('status.expired')]
  const state = quotaState(used, k.tpd_limit ?? null)
  return [state, state === 'stop' ? t('meter.blocked') : state === 'warn' ? t('meter.soonShort') : t('status.active')]
}

function columns(ctx) {
  const used = (k) => ctx.usage()[k.token]?.tokens || 0
  return [
    { label: t('keys.alias'), render: (k) => el('div', {}, el('b', {}, k.key_alias || t('people.unnamedKey')), el('div', { class: 'mono muted' }, k.key_name || '')) },
    { label: t('keys.owner'), render: (k) => ctx.owner(k) },
    { label: t('keys.team'), render: (k) => ctx.team(k) || '—' },
    { label: t('people.today'), render: (k) => meter(used(k), k.tpd_limit ?? null, { size: 'mini' }) },
    { label: t('common.status'), render: (k) => stateLabel(...keyState(k, used(k))) },
  ]
}

function keyDrawer(k, s, ctx, reload, close) {
  const used = ctx.usage()[k.token]?.tokens || 0
  return drawerPanel({
    head: { title: k.key_alias || t('people.unnamedKey'), sub: k.key_name }, onClose: close,
    sections: [
      { title: t('people.today'), aside: el('span', { class: 'muted' }, t('people.resets')), body: meter(used, k.tpd_limit ?? null, { size: 'big' }) },
      {
        body: facts([
          [t('keys.owner'), ctx.owner(k)], [t('keys.team'), ctx.team(k)],
          [t('keys.models'), modelSummary(k.models)], [t('keys.limits'), limitSummary(k)],
          [t('keys.expires'), k.expires ? formatDate(k.expires) : t('keys.never')], [t('keys.createdAt'), formatDate(k.created_at)],
        ]),
      },
    ],
    actions: [
      { label: t('common.edit'), onclick: () => createKey(s, reload, k) },
      k.blocked
        ? { label: t('keys.unblock'), onclick: () => run(() => post('/key/unblock', { key: k.token }), reload) }
        : { label: t('keys.block'), onclick: () => run(() => post('/key/block', { key: k.token }), reload) },
      { label: t('keys.regenerate'), onclick: () => regenerate(k, reload) },
      { label: t('keysvc.resetSpend'), onclick: () => resetSpend(k, reload) },
    ],
    danger: { label: t('keys.delete'), onclick: () => remove(k, async () => {
      close()
      await reload()
    }) },
  })
}

async function run(call, reload) {
  try {
    await call()
    await reload()
  } catch (error) {
    toastError(error)
  }
}

/** 만들거나 다시 만든 키. 다시 볼 수 없으니 복사할 때까지 모달을 둔다 */
function showKey(title, key) {
  modal({
    title,
    body: el('div', {}, el('p', { class: 'muted' }, t('keys.showOnce')), secretBox(key)),
    actions: [{ label: t('common.done'), kind: 'primary' }],
  })
}

async function teamOptions(s) {
  const teams = await get('/team/list')
  const options = (teams || []).map((team) => [team.team_id, team.team_alias || team.team_id])
  // 팀 없는 키는 관리자만 만들게 둔다(일반 사용자 키는 팀 한도 아래에 두는 편이 안전하다)
  return s.isAdmin ? [['', t('keys.noTeam')], ...options] : options
}

const KEEP = '__keep__'

/** 만들기와 고치기가 같은 모달을 쓴다. 고칠 때 만료는 기본으로 그대로 두고, 고르면 지금부터 다시 센다 */
/** 키 만들기·고치기 모달. owner 를 주면 그 사람의 키로 만든다(사람 서랍에서 관리자가 만들 때) */
export async function createKey(s, reload, k = null, owner = null) {
  try {
    const alias = el('input', { required: true, placeholder: t('keys.aliasPlaceholder'), value: k?.key_alias || '' })
    const team = select(await teamOptions(s), k?.team_id || owner?.teamId || '')
    const periods = [['7d', t('keys.days', { n: 7 })], ['30d', t('keys.days', { n: 30 })], ['90d', t('keys.days', { n: 90 })], ['365d', t('keys.days', { n: 365 })]]
    const expiry = k
      ? select([[KEEP, t('keys.keepExpiry')], ['-1', t('keys.never')], ...periods], KEEP)
      : select([['', t('keys.never')], ...periods])
    const models = await modelPicker(k?.models || [])
    const limits = limitFields(k || {})
    // 사람 키와 팀 키(서비스 계정)는 관리자가 키 화면에서 새로 만들 때만 고른다. 사람 서랍·내 화면에서는 늘 사람 키다
    const kindHint = el('p', { class: 'muted small' }, t('keysvc.serviceHint'))
    kindHint.hidden = true
    const kind = s.isAdmin && !k && !owner
      ? chipSelect([['person', t('keysvc.personKey')], ['service', t('keysvc.serviceKey')]], 'person', (v) => (kindHint.hidden = v !== 'service'))
      : null
    modal({
      title: k ? t('keys.edit', { name: k.key_alias || k.key_name }) : t('keys.create'),
      body: el('div', {}, kind ? field(t('keysvc.kind'), kind.node) : null, kind ? kindHint : null,
        field(t('keys.alias'), alias), el('div', { class: 'row' }, field(t('keys.team'), team), field(t('keys.expires'), expiry)), models.node, limits.nodes),
      actions: [
        { label: t('common.cancel') },
        {
          label: k ? t('common.save') : t('keys.create'), kind: 'primary', submit: true, onclick: async () => {
            const values = { key_alias: alias.value.trim() || null, team_id: team.value || null, models: models.read(), ...limits.read() }
            if (k) {
              if (expiry.value !== KEEP) values.duration = expiry.value
              await post('/key/update', { key: k.token, ...values })
              await reload()
              toast(t('common.saved'))
              return
            }
            const service = kind?.value() === 'service'
            if (service && !values.team_id) {
              toast(t('keysvc.teamRequired'), 'error')
              return false
            }
            const created = service
              ? await post('/key/service-account/generate', { ...values, duration: expiry.value || null })
              : await post('/key/generate', { ...values, duration: expiry.value || null, ...(owner ? { user_id: owner.userId } : {}) })
            await reload()
            showKey(t('keys.created'), created.key)
          },
        },
      ],
    })
  } catch (error) {
    toastError(error)
  }
}

async function regenerate(k, reload) {
  if (!(await confirmDialog(t('keys.regenerateConfirm', { name: k.key_alias || k.key_name }), { confirmLabel: t('keys.regenerate') }))) return
  try {
    const result = await post('/key/regenerate', { key: k.token })
    await reload()
    showKey(t('keys.regenerated'), result.key)
  } catch (error) {
    toastError(error)
  }
}

/** 누적 사용액(달러)만 0 으로 돌린다. 예산(max_budget) 계산이 다시 시작될 뿐, 하루 토큰 카운터·한도는 그대로다 */
async function resetSpend(k, reload) {
  const spend = formatNumber(k.spend, { maximumFractionDigits: 4 })
  if (!(await confirmDialog(t('keysvc.resetSpendConfirm', { name: k.key_alias || k.key_name, spend }), { confirmLabel: t('keysvc.resetSpend') }))) return
  try {
    await post(`/key/${encodeURIComponent(k.token)}/reset_spend`, { reset_to: 0 })
    await reload()
    toast(t('keysvc.spendReset'))
  } catch (error) {
    toastError(error)
  }
}

async function remove(k, reload) {
  if (!(await confirmDialog(t('keys.deleteConfirm', { name: k.key_alias || k.key_name }), { confirmLabel: t('common.delete') }))) return
  await run(() => post('/key/delete', { keys: [k.token] }), reload)
  toast(t('common.deleted'))
}
