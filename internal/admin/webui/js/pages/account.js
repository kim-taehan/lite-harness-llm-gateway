// 내 계정: 정보와 비밀번호 바꾸기. 비밀번호로 로그인한 세션만 바꿀 수 있다(서버 규칙). 바꾸면 모든 세션이 끊겨 다시 로그인한다

import { post, clearSession } from '../api.js'
import { t } from '../i18n.js'
import { el, field, pageHead, toast } from '../ui.js'

export async function render(root, params, s) {
  root.append(pageHead(t('nav.account')))
  root.append(el('div', { class: 'card' },
    el('h2', {}, t('account.info')),
    el('table', { class: 'kv' }, el('tbody', {},
      el('tr', {}, el('th', {}, t('account.email')), el('td', {}, s.email)),
      el('tr', {}, el('th', {}, t('account.role')), el('td', {}, t(`role.${s.role}`))),
      el('tr', {}, el('th', {}, t('account.userId')), el('td', { class: 'mono' }, s.userId))))))

  const card = el('div', { class: 'card' }, el('h2', {}, t('account.changePassword')))
  root.append(card)
  if (s.passwordResetRequired) card.append(el('p', { class: 'error-text' }, t('account.resetRequired')))
  if (s.loginMethod !== 'username_password') {
    card.append(el('p', { class: 'muted m0' }, t('account.ssoOnly')))
    return
  }

  const current = el('input', { type: 'password', autocomplete: 'current-password', required: true })
  const next = el('input', { type: 'password', autocomplete: 'new-password', required: true })
  const again = el('input', { type: 'password', autocomplete: 'new-password', required: true })
  const error = el('p', { class: 'error-text hidden', role: 'alert' })
  const submit = el('button', { class: 'btn primary', type: 'submit' }, t('account.submit'))
  const form = el('form', { novalidate: true, class: 'narrow' },
    error,
    field(t('account.current'), current),
    field(t('account.new'), next, t('account.passwordHint')),
    field(t('account.again'), again),
    submit)
  card.append(form)

  form.addEventListener('submit', async (event) => {
    event.preventDefault()
    error.classList.add('hidden')
    if (next.value !== again.value) {
      error.textContent = t('account.mismatch')
      error.classList.remove('hidden')
      return
    }
    submit.disabled = true
    try {
      await post('/user/password/change', { current_password: current.value, new_password: next.value })
      clearSession()
      toast(t('account.changed'))
      location.hash = '#/login'
    } catch (failure) {
      error.textContent = failure.message
      error.classList.remove('hidden')
    } finally {
      submit.disabled = false
    }
  })
}
