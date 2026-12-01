// 한/영 사전. 화면 문구는 모두 키로 쓴다(i18n/ko.json, en.json — 두 파일의 키 목록이 같은지 Go 시험이 본다)

const SUPPORTED = ['ko', 'en']
const STORAGE_KEY = 'gateway.lang'

let dict = {}
let lang = 'en'

function preferred() {
  try {
    const saved = localStorage.getItem(STORAGE_KEY)
    if (SUPPORTED.includes(saved)) return saved
  } catch {
    // 사이트 데이터가 막힌 브라우저 — 브라우저 언어를 쓴다
  }
  return (navigator.language || '').toLowerCase().startsWith('ko') ? 'ko' : 'en'
}

export async function initI18n() {
  lang = preferred()
  const res = await fetch(`i18n/${lang}.json`, { cache: 'no-cache' })
  dict = await res.json()
  document.documentElement.lang = lang
}

/** 키의 문구. {이름} 자리는 vars 로 채운다. 없는 키는 키 그대로 보여 준다(빠진 번역이 바로 보이게) */
export function t(key, vars) {
  const text = dict[key] ?? key
  return vars ? text.replace(/\{(\w+)\}/g, (all, name) => (name in vars ? String(vars[name]) : all)) : text
}

export function currentLang() {
  return lang
}

export function setLang(next) {
  try {
    localStorage.setItem(STORAGE_KEY, next)
  } catch {
    // 저장하지 못해도 이번 화면은 바꾼다
  }
  location.reload()
}

/** 숫자·날짜를 고른 언어 형식으로 */
export function formatNumber(n, options) {
  return Number(n ?? 0).toLocaleString(lang === 'ko' ? 'ko-KR' : 'en-US', options)
}

export function formatDateTime(value) {
  if (!value) return '—'
  const date = new Date(value)
  if (Number.isNaN(date.getTime())) return String(value)
  return date.toLocaleString(lang === 'ko' ? 'ko-KR' : 'en-US', { year: 'numeric', month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit' })
}

export function formatDate(value) {
  if (!value) return '—'
  const date = new Date(value)
  if (Number.isNaN(date.getTime())) return String(value)
  return date.toLocaleDateString(lang === 'ko' ? 'ko-KR' : 'en-US', { year: 'numeric', month: '2-digit', day: '2-digit' })
}
