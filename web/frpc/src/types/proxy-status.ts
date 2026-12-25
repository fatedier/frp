export type ProxyStatusGroup = 'running' | 'error' | 'waiting' | 'disabled'

export interface ProxyStatus {
  name: string
  type: string
  status: string
  err: string
  local_addr: string
  plugin: string
  remote_addr: string
  source?: 'store' | 'config'
  [key: string]: any
}

export type StatusResponse = Record<string, ProxyStatus[]>

export function normalizeProxyStatusGroup(
  status?: string | null,
): ProxyStatusGroup {
  switch (status?.trim().toLowerCase()) {
    case 'running':
      return 'running'
    case 'start error':
    case 'check failed':
    case 'error':
      return 'error'
    case 'new':
    case 'wait start':
    case 'waiting':
      return 'waiting'
    case 'disabled':
    case 'closed':
      return 'disabled'
    default:
      return 'waiting'
  }
}

export function getProxyStatusClass(status?: string | null): ProxyStatusGroup {
  return normalizeProxyStatusGroup(status)
}
