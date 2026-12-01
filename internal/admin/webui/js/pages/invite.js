// 초대 수락: 초대 링크(#/invite?id=…)로 들어와 비밀번호를 정한다. 정하면 서버가 바로 세션을 연다

import { get, post, readToken } from '../api.js'
import { t } from '../i18n.js'
import { el, field } from '../ui.js'

export async function render(root, params, { langToggle }) {
  const id = params.get('id') || ''
  const card = el('div', { class: 'card' }, el('div', { class: 'brand' }, el('img', { src: 'favicon.svg', alt: '' }), t('app.name')))
  root.append(el('div', { class: 'center' }, card))

  let onboarding
  try {
    // 초대를 확인하고 15분짜리 온보딩 토큰을 받는다(바깥 JWT 의 key 가 온보딩 토큰이다)
    onboarding = await get('/onboarding/get_token', { invite_link: id })
  } catch (failure) {
    card.append(el('h2', {}, t('invite.title')), el('p', { class: 'error-text' }, failure.message),
      el('a', { class: 'btn', href: '#/login' }, t('invite.toLogin')))
    return
  }
  const claims = readToken(onboarding.token) || {}

  const password = el('input', { type: 'password', autocomplete: 'new-password', required: true })
  const again = el('input', { type: 'password', autocomplete: 'new-password', required: true })
  const error = el('p', { class: 'error-text hidden', role: 'alert' })
  const submit = el('button', { class: 'btn primary', type: 'submit' }, t('invite.submit'))
  const form = el('form', { novalidate: true },
    el('h2', {}, t('invite.title')),
    el('p', { class: 'muted' }, t('invite.lead', { email: onboarding.user_email || claims.user_email || '' })),
    error,
    field(t('invite.password'), password, t('account.passwordHint')),
    field(t('invite.again'), again),
    submit,
    el('div', { class: 'lang-switch' }, langToggle()))
  card.append(form)
  password.focus()

  form.addEventListener('submit', async (event) => {
    event.preventDefault()
    error.classList.add('hidden')
    if (password.value !== again.value) {
      error.textContent = t('account.mismatch')
      error.classList.remove('hidden')
      return
    }
    submit.disabled = true
    try {
      await post('/onboarding/claim_token', { invitation_link: id, user_id: claims.user_id, password: password.value }, { bearer: claims.key })
      location.hash = '#/home'
    } catch (failure) {
      error.textContent = failure.message
      error.classList.remove('hidden')
    } finally {
      submit.disabled = false
    }
  })
}
