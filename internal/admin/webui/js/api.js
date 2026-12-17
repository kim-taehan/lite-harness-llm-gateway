// 게이트웨이 API 호출. 로그인하면 서버가 token 쿠키(JWT)를 심고, 그 안의 key 를 Bearer 로 붙인다(litellm 대시보드와 같은 방식)

const ROLE_ADMIN = 'proxy_admin'
const ROLE_VIEWER = 'proxy_admin_viewer'

/** base64url → UTF-8 글 */
function decodeSegment(segment) {
  const base64 = segment.replace(/-/g, '+').replace(/_/g, '/')
  const bytes = Uint8Array.from(atob(base64), (c) => c.charCodeAt(0))
  return new TextDecoder().decode(bytes)
}

/** JWT 의 내용(서명은 서버가 본다. 화면은 메뉴를 고르는 데만 쓴다) */
export function readToken(token) {
  try {
    return JSON.parse(decodeSegment(token.split('.')[1]))
  } catch {
    return null
  }
}

function tokenCookie() {
  const found = document.cookie.split('; ').find((part) => part.startsWith('token='))
  return found ? decodeURIComponent(found.slice('token='.length)) : ''
}

/** 지금 로그인한 사람. 없거나 만료됐으면 null */
export function session() {
  const claims = readToken(tokenCookie())
  if (!claims || typeof claims.key !== 'string' || (claims.exp && claims.exp * 1000 <= Date.now())) return null
  const role = claims.user_role || ''
  return {
    key: claims.key,
    userId: claims.user_id,
    email: claims.user_email || claims.user_id,
    role,
    loginMethod: claims.login_method,
    passwordResetRequired: claims.password_reset_required === true,
    isAdmin: role === ROLE_ADMIN,
    canViewAll: role === ROLE_ADMIN || role === ROLE_VIEWER,
  }
}

export function clearSession() {
  document.cookie = 'token=; Path=/; Max-Age=0; SameSite=Lax'
}

export class ApiError extends Error {
  constructor(status, message, type, body) {
    super(message)
    this.status = status
    this.type = type
    this.body = body
  }
}

/** 오류 본문의 사유. litellm 모양(error.message), FastAPI 모양(detail: 글·{error}·[{msg}]) 모두 */
export function errorMessage(body, status) {
  if (body && typeof body === 'object') {
    const { error, detail, message } = body
    if (error && typeof error === 'object' && error.message) return String(error.message)
    if (typeof error === 'string' && error) return error
    if (typeof detail === 'string' && detail) return detail
    if (detail && typeof detail === 'object' && !Array.isArray(detail) && detail.error) return String(detail.error)
    if (Array.isArray(detail) && detail.length) return detail.map((d) => d.msg || JSON.stringify(d)).join('; ')
    if (typeof message === 'string' && message) return message
  }
  if (typeof body === 'string' && body.trim()) return body.trim().slice(0, 300)
  return `HTTP ${status}`
}

function errorType(body) {
  return body && typeof body === 'object' && body.error && typeof body.error === 'object' ? body.error.type : undefined
}

function buildURL(path, query) {
  const url = new URL(path, location.origin)
  for (const [k, v] of Object.entries(query || {})) {
    if (v === undefined || v === null || v === '') continue
    if (Array.isArray(v)) v.forEach((item) => url.searchParams.append(k, item))
    else url.searchParams.set(k, v)
  }
  return url
}

/**
 * API 를 부른다. 실패하면 ApiError 를 던진다. 로그인한 뒤 401 이면 세션이 끝난 것이라 로그인 화면으로 보낸다.
 * opts.bearer 로 다른 토큰을 쓸 수 있다(초대 수락처럼 세션 전에 받은 토큰)
 */
export async function api(method, path, opts = {}) {
  const s = session()
  const headers = { Accept: 'application/json' }
  const bearer = opts.bearer ?? s?.key
  if (bearer) headers.Authorization = `Bearer ${bearer}`
  let body
  if (opts.body !== undefined) {
    headers['Content-Type'] = 'application/json'
    body = JSON.stringify(opts.body)
  }
  const res = await fetch(buildURL(path, opts.query), { method, headers, body, credentials: 'same-origin', signal: opts.signal })
  if (opts.raw) return res
  const text = await res.text()
  let data = null
  if (text) {
    try {
      data = JSON.parse(text)
    } catch {
      data = text
    }
  }
  if (!res.ok) {
    if (res.status === 401 && s && !opts.bearer) {
      clearSession()
      location.hash = '#/login'
    }
    throw new ApiError(res.status, errorMessage(data, res.status), errorType(data), data)
  }
  return data
}

export const get = (path, query, opts) => api('GET', path, { ...opts, query })
export const post = (path, body, opts) => api('POST', path, { ...opts, body })
export const patch = (path, body, opts) => api('PATCH', path, { ...opts, body })
export const del = (path, body, opts) => api('DELETE', path, { ...opts, body })

/**
 * 쪽으로 나뉜 목록을 끝까지 읽는다. API 는 한 쪽에 100개까지 준다.
 * opts: {list: 결과 배열 이름, page: 쪽 번호 이름, size: 쪽 크기 이름}
 */
export async function getAllPages(path, query, { list, page = 'page', size = 'size' }) {
  const items = []
  for (let n = 1; n <= 50; n++) { // 5000개에서 멈춘다(화면이 다룰 양을 넘는다)
    const data = await get(path, { ...query, [page]: n, [size]: 100 })
    items.push(...(data?.[list] || []))
    if (n >= (data?.total_pages || 1)) break
  }
  return items
}

/**
 * CSV 내보내기를 받아 filename 으로 저장한다. 내려받기 API 도 로그인 키가 있어야 해서 링크 대신 받아서 저장한다.
 * 실패하면 Error 를 던진다(버튼 잠금·오류 알림은 부르는 쪽이 한다)
 */
export async function downloadCSV(path, query, filename) {
  const res = await api('GET', path, { raw: true, query })
  if (!res.ok) throw new Error(`HTTP ${res.status}: ${errorMessage(await res.text(), res.status)}`)
  const url = URL.createObjectURL(await res.blob())
  const link = document.createElement('a')
  link.href = url
  link.download = filename
  document.body.append(link)
  link.click()
  link.remove()
  setTimeout(() => URL.revokeObjectURL(url), 1000)
}

/** 같은 출처의 다른 화면 주소(SSO 처럼 서버로 가는 링크) */
export function serverURL(path) {
  return new URL(path, location.origin).toString()
}
