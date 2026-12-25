// http.ts - Base HTTP client

export class HTTPError extends Error {
  status: number
  statusText: string

  constructor(status: number, statusText: string, message?: string) {
    super(message || statusText)
    this.name = 'HTTPError'
    this.status = status
    this.statusText = statusText
  }
}

const MAX_ERROR_MESSAGE_LENGTH = 200

function parseErrorMessage(rawText: string, status: number): string {
  const fallback = `HTTP ${status}`
  const trimmed = rawText.trim()
  if (!trimmed) {
    return fallback
  }

  try {
    const parsed = JSON.parse(trimmed)
    if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
      const record = parsed as Record<string, unknown>
      const msgCandidate =
        typeof record.Msg === 'string' && record.Msg.trim() !== ''
          ? record.Msg.trim()
          : typeof record.msg === 'string' && record.msg.trim() !== ''
            ? record.msg.trim()
            : ''
      if (msgCandidate) {
        return msgCandidate
      }
    }
    return fallback
  } catch {
    if (trimmed.startsWith('<')) {
      return fallback
    }
    if (trimmed.length > MAX_ERROR_MESSAGE_LENGTH) {
      return `${trimmed.slice(0, MAX_ERROR_MESSAGE_LENGTH - 3)}...`
    }
    return trimmed
  }
}

async function request<T>(url: string, options: RequestInit = {}): Promise<T> {
  const defaultOptions: RequestInit = {
    credentials: 'include',
  }

  const response = await fetch(url, { ...defaultOptions, ...options })

  if (!response.ok) {
    let rawText = ''
    try {
      if (typeof response.text === 'function') {
        rawText = await response.text()
      }
    } catch {
      rawText = ''
    }
    throw new HTTPError(
      response.status,
      response.statusText,
      parseErrorMessage(rawText, response.status),
    )
  }

  // Handle empty response (e.g. 204 No Content)
  if (response.status === 204) {
    return {} as T
  }

  const contentType = response.headers.get('content-type')
  if (contentType && contentType.includes('application/json')) {
    return response.json()
  }
  return response.text() as unknown as T
}

export const http = {
  get: <T>(url: string, options?: RequestInit) =>
    request<T>(url, { ...options, method: 'GET' }),
  post: <T>(url: string, body?: any, options?: RequestInit) => {
    const headers: HeadersInit = { ...options?.headers }
    let requestBody = body

    if (
      body &&
      typeof body === 'object' &&
      !(body instanceof FormData) &&
      !(body instanceof Blob)
    ) {
      if (!('Content-Type' in headers)) {
        ;(headers as any)['Content-Type'] = 'application/json'
      }
      requestBody = JSON.stringify(body)
    }

    return request<T>(url, {
      ...options,
      method: 'POST',
      headers,
      body: requestBody,
    })
  },
  put: <T>(url: string, body?: any, options?: RequestInit) => {
    const headers: HeadersInit = { ...options?.headers }
    let requestBody = body

    if (
      body &&
      typeof body === 'object' &&
      !(body instanceof FormData) &&
      !(body instanceof Blob)
    ) {
      if (!('Content-Type' in headers)) {
        ;(headers as any)['Content-Type'] = 'application/json'
      }
      requestBody = JSON.stringify(body)
    }

    return request<T>(url, {
      ...options,
      method: 'PUT',
      headers,
      body: requestBody,
    })
  },
  delete: <T>(url: string, options?: RequestInit) =>
    request<T>(url, { ...options, method: 'DELETE' }),
}
