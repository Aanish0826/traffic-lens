export type BackendState = 'healthy' | 'draining' | 'drained' | 'down' | 'removed'

export type AlgorithmName =
  | 'round_robin'
  | 'weighted_round_robin'
  | 'least_connections'
  | 'consistent_hash'

export interface BackendTelemetry {
  id: string
  url?: string
  weight: number
  state: BackendState
  active_conns: number
  rps: number
  avg_latency_ms: number
  p50_latency_ms: number
  p95_latency_ms: number
  total_requests: number
}

export interface DroppedBreakdown {
  total: number
  events: number
  noHealthy: number
  rateLimited: number
}

export interface TrafficEvent {
  type: 'request' | 'backend_state' | 'snapshot' | 'algorithm' | 'rate_limited'
  timestamp: string
  client_key?: string
  backend_id?: string
  latency_ms?: number
  status?: number
  algorithm?: AlgorithmName | string
  from_state?: BackendState | ''
  to_state?: BackendState
  dropped_events?: number
  rejected_no_healthy?: number
  rate_limited?: number
  dropped_total?: number
  backends?: BackendTelemetry[]
  auth_required?: boolean
  authenticated?: boolean
}

export type ConnectionStatus = 'connecting' | 'connected' | 'reconnecting'
