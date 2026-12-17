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

/** 키의 문구. {이름} 자리는 vars 로 채운다. {currency} 는 따로 주지 않아도 설정한 통화 기호로 채운다(금액 칸 이름이 많아서).
 *  없는 키는 키 그대로 보여 준다(빠진 번역이 바로 보이게) */
export function t(key, vars) {
  const all = { currency: CURRENCIES[currency].symbol, ...vars }
  return (dict[key] ?? key).replace(/\{(\w+)\}/g, (whole, name) => (name in all ? String(all[name]) : whole))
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

// 금액 옆에 붙이는 통화(ui_settings.currency). 저장된 금액은 단위 없는 숫자라 기호와 소수 자리만 바꾼다
const CURRENCIES = {
  USD: { symbol: '$', digits: 4 },
  KRW: { symbol: '₩', digits: 0 },
}
let currency = 'USD'

export function setCurrency(code) {
  if (CURRENCIES[code]) currency = code
}

/** 금액. 원화는 1원 미만일 때만 소수 둘째 자리까지 보인다 */
export function formatMoney(n) {
  const value = Number(n ?? 0)
  const { symbol, digits } = CURRENCIES[currency]
  const fraction = value !== 0 && Math.abs(value) < 1 ? Math.max(digits, 2) : digits
  return `${value < 0 ? '-' : ''}${symbol}${formatNumber(Math.abs(value), { maximumFractionDigits: fraction })}`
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
