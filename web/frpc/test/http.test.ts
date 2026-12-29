import { describe, expect, it, vi } from 'vitest'
import { HTTPError, http } from '../src/api/http'

function mockResponse(
  status: number,
  statusText: string,
  body: string,
  contentType = 'application/json',
) {
  return new Response(body, {
    status,
    statusText,
    headers: contentType ? { 'Content-Type': contentType } : undefined,
  })
}

describe('http client error parsing', () => {
  it('extracts trimmed PascalCase Msg from JSON error response', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        mockResponse(
          400,
          'Bad Request',
          JSON.stringify({ Code: 400, Msg: '  localPort is required  ' }),
        ),
      ),
    )

    await expect(http.get('/api/store/proxies')).rejects.toMatchObject({
      name: 'HTTPError',
      status: 400,
      statusText: 'Bad Request',
      message: 'localPort is required',
    })
  })

  it('extracts trimmed lowercase msg when Msg is absent or blank', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        mockResponse(
          409,
          'Conflict',
          JSON.stringify({ Code: 409, Msg: '   ', msg: ' proxy exists ' }),
        ),
      ),
    )

    let caught: unknown
    try {
      await http.post('/api/store/proxies', { name: 'ssh', type: 'tcp' })
    } catch (err) {
      caught = err
    }

    expect(caught).toBeInstanceOf(HTTPError)
    expect((caught as HTTPError).status).toBe(409)
    expect((caught as HTTPError).statusText).toBe('Conflict')
    expect((caught as HTTPError).message).toBe('proxy exists')
  })

  it('falls back to HTTP status when JSON object has no non-empty Msg or msg', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        mockResponse(404, 'Not Found', JSON.stringify({ Code: 404, Msg: '' })),
      ),
    )

    await expect(http.get('/api/store/proxies')).rejects.toMatchObject({
      status: 404,
      statusText: 'Not Found',
      message: 'HTTP 404',
    })
  })

  it('uses trimmed non-HTML plain text errors and caps long messages', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        mockResponse(
          401,
          'Unauthorized',
          '  invalid credentials \n',
          'text/plain',
        ),
      ),
    )

    await expect(http.get('/api/status')).rejects.toMatchObject({
      status: 401,
      statusText: 'Unauthorized',
      message: 'invalid credentials',
    })

    const longBody = 'x'.repeat(260)
    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        mockResponse(500, 'Internal Server Error', longBody, 'text/plain'),
      ),
    )

    let caught: HTTPError | null = null
    try {
      await http.get('/api/status')
    } catch (err) {
      caught = err as HTTPError
    }

    expect(caught).toBeInstanceOf(HTTPError)
    expect(caught!.message.length).toBeLessThanOrEqual(200)
    expect(caught!.message.startsWith('x'.repeat(190))).toBe(true)
  })

  it('ignores HTML error pages and empty bodies with HTTP status fallback', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        mockResponse(
          502,
          'Bad Gateway',
          '  <!DOCTYPE html><html><body>502 Bad Gateway</body></html>',
          'text/html',
        ),
      ),
    )

    await expect(http.get('/api/status')).rejects.toMatchObject({
      status: 502,
      statusText: 'Bad Gateway',
      message: 'HTTP 502',
    })

    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        mockResponse(503, 'Service Unavailable', '   ', 'text/plain'),
      ),
    )

    await expect(http.get('/api/status')).rejects.toMatchObject({
      status: 503,
      statusText: 'Service Unavailable',
      message: 'HTTP 503',
    })
  })
})
