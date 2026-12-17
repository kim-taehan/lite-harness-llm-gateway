// 화면 전환(#/<화면>?<값>)과 공통 레이아웃(왼쪽 메뉴). 화면 파일은 render(root, params, session) 하나를 내놓는다

import { get, post, session, clearSession } from './api.js'
import { initI18n, t, currentLang, setLang, setCurrency } from './i18n.js'
import { el, toastError } from './ui.js'
import { icon } from './icons.js'
import * as login from './pages/login.js'
import * as invite from './pages/invite.js'
import * as account from './pages/account.js'
import * as today from './pages/today.js'
import * as me from './pages/me.js'
import * as people from './pages/people.js'
import * as keys from './pages/keys.js'
import * as models from './pages/models.js'
import * as playground from './pages/playground.js'
import * as activity from './pages/activity.js'
import * as rules from './pages/rules.js'

// 로그인 없이 여는 화면
const PUBLIC = { login, invite }

// 메뉴는 할 일 기준 여섯 개(설계 docs/superpowers/specs/2026-11-30-webui-design.md, 시안 2026-12-01).
// viewAll: 관리자·읽기 전용 관리자만, solo: 그 밖의 사용자만
const PAGES = [
  { name: 'today', page: today, icon: 'sun', viewAll: true },
  { name: 'me', page: me, icon: 'sun', solo: true },
  { name: 'people', page: people, icon: 'users', viewAll: true },
  { name: 'models', page: models, icon: 'server' },
  { name: 'playground', page: playground, icon: 'play' },
  { name: 'activity', page: activity, icon: 'activity' },
  { name: 'rules', page: rules, icon: 'shield', viewAll: true },
]
// 메뉴에는 없고 다른 화면에서 여는 것: 계정, (일반 사용자의) 키 관리
const HIDDEN = { account, keys }

function parseHash() {
  const raw = location.hash.replace(/^#\/?/, '')
  const [name, query] = raw.split('?')
  return { name: name || '', params: new URLSearchParams(query || '') }
}

export function go(name, params) {
  const query = params ? `?${new URLSearchParams(params)}` : ''
  location.hash = `#/${name}${query}`
}

function allowed(entry, s) {
  if (entry.viewAll) return s.canViewAll
  if (entry.solo) return !s.canViewAll
  return true
}

/** 첫 화면: 관리자는 오늘, 그 밖은 내 사용량 */
const homeOf = (s) => (s.canViewAll ? 'today' : 'me')

const roleLabel = (role) => t(`role.${role}`)

function langToggle() {
  const next = currentLang() === 'ko' ? 'en' : 'ko'
  return el('button', { class: 'btn small ghost', type: 'button', onclick: () => setLang(next) }, icon('globe'), next === 'ko' ? '한국어' : 'English')
}

async function logout() {
  try {
    await post('/session/logout', {})
  } catch (error) {
    // 서버 세션을 끊지 못해도 이 브라우저에서는 나간다
    toastError(error)
  }
  clearSession()
  go('login')
}

function layout(root, s, current) {
  const items = PAGES.filter((p) => allowed(p, s)).map((entry) =>
    el('a', { href: `#/${entry.name}`, class: entry.name === current ? 'active' : '' }, icon(entry.icon), el('span', {}, t(`nav.${entry.name}`))))
  const main = el('main', { class: 'main' })
  root.append(el('div', { class: 'shell' },
    el('aside', { class: 'sidebar' },
      el('a', { class: 'brand', href: `#/${homeOf(s)}` }, el('img', { src: 'favicon.svg', alt: '' }), t('app.name')),
      el('nav', { class: 'nav' }, items),
      el('div', { class: 'sidebar-foot' },
        el('a', { class: 'who', href: '#/account' },
          el('span', { class: 'avatar' }, (s.email || '?').slice(0, 1).toUpperCase()),
          el('span', { class: 'who-text' }, el('span', { class: 'email' }, s.email), el('span', { class: 'role' }, roleLabel(s.role)))),
        el('div', { class: 'foot-actions' },
          langToggle(),
          el('button', { class: 'btn small ghost', type: 'button', onclick: logout }, icon('logout'), t('nav.logout'))))),
    el('div', { class: 'content' }, main)))
  return main
}

async function render() {
  const { name, params } = parseHash()
  const root = document.getElementById('app')
  const s = session()
  document.querySelectorAll('.backdrop').forEach((node) => node.remove()) // 화면을 바꾸면 열린 모달을 닫는다
  root.replaceChildren()

  if (PUBLIC[name]) {
    if (name === 'login' && s) return go(homeOf(s))
    return PUBLIC[name].render(root, params, { langToggle })
  }
  if (!s) return go('login')
  // 관리자가 비밀번호를 다시 정하게 한 사용자는 바꿀 때까지 다른 화면을 열지 않는다
  if (s.passwordResetRequired && name !== 'account') return go('account')

  const entry = PAGES.find((p) => p.name === name)
  const page = entry && allowed(entry, s) ? entry.page : HIDDEN[name]
  if (!page) return go(homeOf(s))
  const main = layout(root, s, name)
  document.title = `${t(`nav.${name}`)} · ${t('app.name')}`
  try {
    await page.render(main, params, s)
  } catch (error) {
    toastError(error)
  }
}

/** 금액에 붙일 통화. 로그인 전에도 읽히는 설정이다. 읽지 못하면 기본($)으로 보인다 */
async function loadCurrency() {
  try {
    setCurrency((await get('/get/ui_settings')).values?.currency)
  } catch {
    // 통화 기호만 기본값으로 남는다
  }
}

async function start() {
  await Promise.all([initI18n(), loadCurrency()])
  // litellm 대시보드가 보낸 초대 링크(/ui?invitation_id=…)도 받는다
  const legacyInvite = new URLSearchParams(location.search).get('invitation_id')
  if (legacyInvite) {
    // replaceState 는 hashchange 를 내지 않아 아래에서 한 번만 그린다
    history.replaceState(null, '', `${location.pathname}#/invite?${new URLSearchParams({ id: legacyInvite })}`)
  }
  window.addEventListener('hashchange', render)
  render()
}

start()
