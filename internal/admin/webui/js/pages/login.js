// 로그인: 이메일(또는 admin)·비밀번호, SSO 가 켜져 있으면 SSO 버튼

import { get, post, serverURL } from '../api.js'
import { t } from '../i18n.js'
import { el, field } from '../ui.js'

export async function render(root, params, { langToggle }) {
  const username = el('input', { name: 'username', autocomplete: 'username', required: true })
  const password = el('input', { name: 'password', type: 'password', autocomplete: 'current-password', required: true })
  const error = el('p', { class: 'error-text hidden', role: 'alert' })
  const submit = el('button', { class: 'btn primary', type: 'submit' }, t('login.submit'))
  const sso = el('div', { class: 'hidden' },
    el('div', { class: 'divider' }, t('login.or')),
    el('a', { class: 'btn', href: serverURL('/sso/key/generate') }, t('login.sso')))

  const form = el('form', { class: 'card', novalidate: true },
    el('div', { class: 'brand' }, el('img', { src: 'favicon.svg', alt: '' }), t('app.name')),
    error,
    field(t('login.username'), username, t('login.usernameHint')),
    field(t('login.password'), password),
    submit,
    sso,
    el('div', { class: 'lang-switch' }, langToggle()))

  form.addEventListener('submit', async (event) => {
    event.preventDefault()
    error.classList.add('hidden')
    submit.disabled = true
    try {
      // 서버가 token 쿠키를 심는다
      await post('/v2/login', { username: username.value.trim(), password: password.value })
      location.hash = '#/home'
    } catch (failure) {
      error.textContent = failure.status === 401 ? t('login.failed') : failure.message
      error.classList.remove('hidden')
      password.select()
    } finally {
      submit.disabled = false
    }
  })

  root.append(el('div', { class: 'center' }, form))
  username.focus()

  try {
    const config = await get('/.well-known/litellm-ui-config')
    if (config?.sso_configured) sso.classList.remove('hidden')
  } catch {
    // 설정을 못 읽으면 비밀번호 로그인만 보여 준다
  }
}
