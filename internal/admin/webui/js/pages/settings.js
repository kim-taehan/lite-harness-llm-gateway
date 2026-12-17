// 설정(관리자): 일반 설정(본문 저장·재시도·쿨다운·폴백), IP 허용 목록, 새 사용자·새 팀 기본값, 프로바이더 예산, 접근 그룹 보기. 카드마다 따로 저장한다

import { get, post, patch, api } from '../api.js'
import { t, formatMoney, setCurrency } from '../i18n.js'
import { el, field, table, action, select, loadFailed, confirmDialog, toast, toastError } from '../ui.js'
import { modelPicker } from '../forms.js'

export async function render(root) {
  for (const section of [generalSettings, ipAllowlist, userDefaults, joinableTeams, teamDefaults, providerBudgets, readOnly]) {
    const card = el('div', { class: 'card' })
    root.append(card)
    try {
      await section(card)
    } catch (error) {
      card.replaceChildren(loadFailed(error))
    }
  }
}

const numberOrNull = (input) => (input.value.trim() === '' ? null : Number(input.value))
const numberInput = (value) => el('input', { type: 'number', min: '0', step: 'any', value: value ?? '', placeholder: t('limits.none') })
const saveButton = (onclick) => {
  const button = el('button', { class: 'btn primary', type: 'button' }, t('common.save'))
  button.addEventListener('click', async () => {
    button.disabled = true
    try {
      await onclick()
      toast(t('common.saved'))
    } catch (error) {
      toastError(error)
    } finally {
      button.disabled = false
    }
  })
  return button
}
const periodSelect = (value) => select([['', t('limits.periodNone')], ['1d', t('limits.period1d')], ['7d', t('limits.period7d')], ['30d', t('limits.period30d')]], value || '')

const BODY_LOGGING = 'store_prompts_in_spend_logs'
// [칸 이름, 최솟값, 최댓값, 정수만]. 범위는 서버 검사(inference/routersettings.go)와 같다
const ROUTER_NUMBERS = [['num_retries', 0, 10, true], ['retry_after', 0, 60, false], ['allowed_fails', 0, null, true], ['cooldown_time', 0, null, false],
  ['sse_keepalive_ping_interval_seconds', 0, null, false]]

/** 칸이 비었으면 null(기본값으로 되돌린다). 범위를 벗어나면 저장하지 않는다 */
function readRouterNumber({ name, min, max, whole, input }) {
  const raw = input.value.trim()
  if (raw === '' && !input.validity.badInput) return null
  const n = Number(raw)
  if (raw === '' || !Number.isFinite(n) || n < min || (max != null && n > max) || (whole && !Number.isInteger(n))) {
    throw new Error(t('general.invalidNumber', { field: t(`general.${name}`) }))
  }
  return n
}

/** 폴백은 한 줄에 "모델 = 폴백1, 폴백2". 모델 이름에 ':' 가 들어갈 수 있어(ollama) '=' 로 가른다 */
function parseFallbacks(text) {
  return text.split('\n').map((line) => line.trim()).filter(Boolean).map((line) => {
    const [model, targets, extra] = line.split('=').map((part) => part.trim())
    const names = (targets || '').split(',').map((name) => name.trim()).filter(Boolean)
    if (extra !== undefined || !model || !names.length) throw new Error(t('general.fallbackInvalid', { line }))
    return { [model]: names }
  })
}

/** 게이트웨이 동작을 바로 바꾸는 설정(통화 표시·본문 저장·라우팅 전략·재시도·쿨다운·폴백). 비운 칸은 기본값이다. 다른 인스턴스에는 30초 안에 반영된다 */
async function generalSettings(card) {
  const [config, router, ui] = await Promise.all([get('/config/list', { config_type: 'general_settings' }), get('/router/settings'), get('/get/ui_settings')])
  const current = router?.current_values || {}
  const bodyLogging = el('input', { type: 'checkbox', checked: (config || []).find((f) => f.field_name === BODY_LOGGING)?.field_value === true })
  const numbers = ROUTER_NUMBERS.map(([name, min, max, whole]) => ({
    name, min, max, whole,
    input: el('input', { type: 'number', min: String(min), max: max == null ? null : String(max), step: whole ? '1' : 'any', placeholder: t('general.default'),
      value: router?.source?.[name] === 'db' ? current[name] : null }),
  }))
  const strategy = select([['simple-shuffle', t('general.strategyShuffle')], ['least-busy', t('general.strategyLeastBusy')]], current.routing_strategy || 'simple-shuffle')
  const fallbacks = el('textarea', { rows: '3', class: 'mono', placeholder: 'gpt-4o = gpt-4o-mini, llama3:8b',
    value: (current.fallbacks || []).flatMap((rule) => Object.entries(rule).map(([model, targets]) => `${model} = ${targets.join(', ')}`)).join('\n') })
  const currency = select([['USD', t('general.currencyUSD')], ['KRW', t('general.currencyKRW')]], ui?.values?.currency || 'USD')
  const numberField = (n) => field(t(`general.${n.name}`), n.input, t(`general.${n.name}Hint`))
  card.replaceChildren(el('h2', {}, t('general.title')), el('p', { class: 'muted' }, t('general.lead')),
    field(t('general.currency'), currency, t('general.currencyHint')),
    field(t('general.bodyLogging'), bodyLogging, t('general.bodyLoggingHint')),
    field(t('general.routing_strategy'), strategy, t('general.routing_strategyHint')),
    el('div', { class: 'row' }, numberField(numbers[0]), numberField(numbers[1])),
    el('div', { class: 'row' }, numberField(numbers[2]), numberField(numbers[3])),
    field(t('general.fallbacks'), fallbacks, t('general.fallbacksHint')),
    numberField(numbers[4]),
    saveButton(() => {
      const routerSettings = Object.fromEntries(numbers.map((n) => [n.name, readRouterNumber(n)]))
      const rules = parseFallbacks(fallbacks.value)
      routerSettings.fallbacks = rules.length ? rules : null
      routerSettings.routing_strategy = strategy.value
      return Promise.all([
        post('/config/update', { general_settings: { [BODY_LOGGING]: bodyLogging.checked }, router_settings: routerSettings }),
        patch('/update/ui_settings', { currency: currency.value }).then(() => setCurrency(currency.value)),
      ])
    }))
}

/** 허용 목록이 비어 있으면 모든 IP 를 받는다. 자기 IP 를 빼면 잠기니 확인을 받는다 */
async function ipAllowlist(card) {
  const draw = async () => {
    const ips = (await get('/get/allowed_ips'))?.data || []
    const input = el('input', { placeholder: '10.0.0.0/8, 192.168.1.10' })
    const add = el('button', { class: 'btn', type: 'button' }, t('settings.addIp'))
    add.addEventListener('click', async () => {
      try {
        await post('/add/allowed_ip', { ip: input.value.trim() })
        await draw()
      } catch (error) {
        toastError(error)
      }
    })
    card.replaceChildren(el('h2', {}, t('settings.ipTitle')), el('p', { class: 'muted' }, t('settings.ipLead')),
      table({
        rows: ips.map((ip) => ({ ip })), empty: t('settings.ipEmpty'),
        columns: [
          { label: 'IP', render: (r) => el('span', { class: 'mono' }, r.ip) },
          {
            label: '', class: 'actions', render: (r) => action(t('common.delete'), async () => {
              if (!(await confirmDialog(t('settings.ipDeleteConfirm', { ip: r.ip }), { confirmLabel: t('common.delete') }))) return
              try {
                await post('/delete/allowed_ip', { ip: r.ip })
                await draw()
              } catch (error) {
                toastError(error)
              }
            }, 'danger'),
          },
        ],
      }),
      el('div', { class: 'toolbar mt' }, input, add))
  }
  await draw()
}

const ROLES = ['internal_user', 'internal_user_viewer', 'proxy_admin_viewer', 'proxy_admin']

/** SSO 로 처음 들어온 사용자와 초대 없이 만든 사용자가 받는 값 */
async function userDefaults(card) {
  const [settings, teamList] = await Promise.all([get('/get/internal_user_settings'), get('/team/list')])
  const values = settings?.values || {}
  const role = select(ROLES.map((r) => [r, t(`role.${r}`)]), values.user_role || 'internal_user_viewer')
  const budget = numberInput(values.max_budget)
  const period = periodSelect(values.budget_duration)
  const models = await modelPicker(values.models || [])
  // SSO 로 처음 들어온 사람이 팀원으로 들어갈 팀(여럿 가능)
  const name = (team) => team.team_alias || team.team_id
  const teams = (teamList || []).sort((a, b) => name(a).localeCompare(name(b)))
    .map((team) => ({ id: team.team_id, label: name(team), input: el('input', { type: 'checkbox', checked: (values.teams || []).includes(team.team_id) }) }))
  card.replaceChildren(el('h2', {}, t('settings.userTitle')), el('p', { class: 'muted' }, t('settings.userLead')),
    el('div', { class: 'row' }, field(t('users.role'), role), field(t('limits.maxBudget'), budget), field(t('limits.period'), period)),
    models.node,
    field(t('settings.defaultTeams'), teams.length ? el('div', { class: 'checks' }, teams.map((b) => el('label', { class: 'check' }, b.input, b.label)))
      : el('p', { class: 'muted' }, t('teampick.settingsEmpty')), t('settings.defaultTeamsHint')),
    saveButton(() => patch('/update/internal_user_settings', { user_role: role.value, max_budget: numberOrNull(budget), budget_duration: period.value || null, models: models.read(), teams: teams.filter((b) => b.input.checked).map((b) => b.id) })))
}

/** 일반 사용자가 "내 화면"에서 스스로 들어갈 수 있는 팀(litellm available_teams). 들어가면 팀원(user)이 된다 */
async function joinableTeams(card) {
  const [settings, teams] = await Promise.all([get('/get/internal_user_settings'), get('/team/list')])
  const open = settings?.values?.available_teams || []
  const name = (team) => team.team_alias || team.team_id
  const boxes = (teams || []).sort((a, b) => name(a).localeCompare(name(b)))
    .map((team) => ({ id: team.team_id, label: name(team), input: el('input', { type: 'checkbox', checked: open.includes(team.team_id) }) }))
  card.replaceChildren(el('h2', {}, t('teampick.settingsTitle')), el('p', { class: 'muted' }, t('teampick.settingsLead')),
    boxes.length ? el('div', { class: 'checks' }, boxes.map((b) => el('label', { class: 'check' }, b.input, b.label)))
      : el('p', { class: 'muted' }, t('teampick.settingsEmpty')),
    saveButton(() => patch('/update/internal_user_settings', { available_teams: boxes.filter((b) => b.input.checked).map((b) => b.id) })))
}

/** 팀을 만들 때 비워 둔 칸에 들어가는 값 */
async function teamDefaults(card) {
  const values = (await get('/get/default_team_settings'))?.values || {}
  const budget = numberInput(values.max_budget)
  const period = periodSelect(values.budget_duration)
  const rpm = numberInput(values.rpm_limit)
  const tpm = numberInput(values.tpm_limit)
  const models = await modelPicker(values.models || [])
  card.replaceChildren(el('h2', {}, t('settings.teamTitle')), el('p', { class: 'muted' }, t('settings.teamLead')),
    el('div', { class: 'row' }, field(t('limits.rpm'), rpm), field(t('limits.tpm'), tpm), field(t('limits.maxBudget'), budget), field(t('limits.period'), period)),
    models.node,
    saveButton(() => patch('/update/default_team_settings', { rpm_limit: numberOrNull(rpm), tpm_limit: numberOrNull(tpm), max_budget: numberOrNull(budget), budget_duration: period.value || null, models: models.read() })))
}

/** 업스트림 종류(openai·ollama 등)별 금액 한도. 모델에 단가를 넣었을 때만 쌓인다 */
async function providerBudgets(card) {
  const draw = async () => {
    const providers = (await get('/provider/budgets'))?.providers || {}
    const rows = Object.entries(providers).map(([name, b]) => ({ name, ...b }))
    const name = el('input', { placeholder: 'openai' })
    const limit = numberInput()
    const period = periodSelect('1d')
    const add = el('button', { class: 'btn', type: 'button' }, t('common.save'))
    add.addEventListener('click', async () => {
      try {
        await post('/provider/budgets', { provider: name.value.trim(), budget_limit: numberOrNull(limit), time_period: period.value || null })
        await draw()
      } catch (error) {
        toastError(error)
      }
    })
    card.replaceChildren(el('h2', {}, t('settings.providerTitle')), el('p', { class: 'muted' }, t('settings.providerLead')),
      table({
        rows, empty: t('settings.providerEmpty'),
        columns: [
          { label: t('models.provider'), render: (r) => r.name },
          { label: t('limits.maxBudget'), class: 'num', render: (r) => formatMoney(r.budget_limit) },
          { label: t('limits.period'), render: (r) => r.time_period || t('limits.periodNone') },
          { label: t('settings.spent'), class: 'num', render: (r) => formatMoney(r.spend) },
          {
            label: '', class: 'actions', render: (r) => action(t('common.delete'), async () => {
              try {
                await api('DELETE', `/provider/budgets/${encodeURIComponent(r.name)}`)
                await draw()
              } catch (error) {
                toastError(error)
              }
            }, 'danger'),
          },
        ],
      }),
      el('div', { class: 'toolbar mt' }, name, limit, period, add))
  }
  await draw()
}

/** 접근 그룹은 읽기만 한다(바꾸는 화면은 필요해지면 더한다) */
async function readOnly(card) {
  const groups = await get('/access_group/list')
  card.replaceChildren(
    el('details', {}, el('summary', {}, t('settings.groupsTitle')),
      table({
        rows: groups?.access_groups || [], empty: t('settings.groupsEmpty'),
        columns: [
          { label: t('settings.group'), render: (g) => g.access_group },
          { label: t('teams.models'), render: (g) => (g.model_names || []).join(', ') },
        ],
      })))
}
