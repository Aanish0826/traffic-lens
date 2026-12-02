import { useCallback, useEffect, useRef, useState } from 'react'
import type { BackendTelemetry, ConnectionStatus, DroppedBreakdown, TrafficEvent } from '../types'

const MAX_FEED_ITEMS = 30
const BASE_RECONNECT_MS = 500
const MAX_RECONNECT_MS = 5000
const ADMIN_KEY_STORAGE = 'trafficlens_admin_key'

function resolveWsUrl(): string {
  const custom = import.meta.env.VITE_WS_URL as string | undefined
  if (custom) return custom
  const proto = window.location.protocol === 'https:' ? 'wss:' : 'ws:'
  return `${proto}//${window.location.host}/ws`
}

export function resolveApiBase(): string {
  const custom = import.meta.env.VITE_API_URL as string | undefined
  return custom ? custom.replace(/\/$/, '') : ''
}

function extractDropped(ev: TrafficEvent): DroppedBreakdown {
  const events = ev.dropped_events ?? 0
  const noHealthy = ev.rejected_no_healthy ?? 0
  const rateLimited = ev.rate_limited ?? 0
  const total = ev.dropped_total ?? events + noHealthy + rateLimited
  return { total, events, noHealthy, rateLimited }
}

function readStoredKey(): string {
  try {
    return window.sessionStorage.getItem(ADMIN_KEY_STORAGE) ?? ''
  } catch {
    return ''
  }
}

export function useTrafficSocket(onRequestEvent?: (ev: TrafficEvent) => void) {
  const [status, setStatus] = useState<ConnectionStatus>('connecting')
  const [reconnectAttempt, setReconnectAttempt] = useState(0)
  const [algorithm, setAlgorithm] = useState<string>('round_robin')
  const [backends, setBackends] = useState<BackendTelemetry[]>([])
  const [dropped, setDropped] = useState<DroppedBreakdown>({
    total: 0,
    events: 0,
    noHealthy: 0,
    rateLimited: 0,
  })
  const [recentEvents, setRecentEvents] = useState<TrafficEvent[]>([])
  const [adminKey, setAdminKeyState] = useState<string>(() => readStoredKey())
  const [authRequired, setAuthRequired] = useState<boolean>(true)
  const [authenticated, setAuthenticated] = useState<boolean>(false)

  const onRequestRef = useRef(onRequestEvent)
  onRequestRef.current = onRequestEvent

  const adminKeyRef = useRef(adminKey)
  adminKeyRef.current = adminKey

  const wsRef = useRef<WebSocket | null>(null)
  const timerRef = useRef<number | null>(null)
  const unmountedRef = useRef(false)
  const attemptRef = useRef(0)

  const refreshState = useCallback(async (overrideKey?: string) => {
    try {
      const key = overrideKey !== undefined ? overrideKey : adminKeyRef.current
      const headers: Record<string, string> = {}
      if (key) {
        headers.Authorization = `Bearer ${key}`
      }
      const res = await fetch(`${resolveApiBase()}/api/state`, { headers })
      if (!res.ok) return
      const snap = (await res.json()) as TrafficEvent
      if (snap.algorithm) setAlgorithm(snap.algorithm)
      if (Array.isArray(snap.backends)) setBackends(snap.backends)
      if (typeof snap.auth_required === 'boolean') setAuthRequired(snap.auth_required)
      if (typeof snap.authenticated === 'boolean') setAuthenticated(snap.authenticated)
      setDropped(extractDropped(snap))
    } catch {
      // Ignore transient HTTP errors while backend reconnects.
    }
  }, [])

  const saveAdminKey = useCallback(
    async (key: string) => {
      const trimmed = key.trim()
      try {
        if (trimmed) {
          window.sessionStorage.setItem(ADMIN_KEY_STORAGE, trimmed)
        } else {
          window.sessionStorage.removeItem(ADMIN_KEY_STORAGE)
        }
      } catch {
        // Ignore storage restriction.
      }
      adminKeyRef.current = trimmed
      setAdminKeyState(trimmed)
      await refreshState(trimmed)
    },
    [refreshState],
  )

  const clearAdminKey = useCallback(() => {
    try {
      window.sessionStorage.removeItem(ADMIN_KEY_STORAGE)
    } catch {
      // Ignore storage restriction.
    }
    adminKeyRef.current = ''
    setAdminKeyState('')
    setAuthenticated(false)
    void refreshState('')
  }, [refreshState])

  useEffect(() => {
    unmountedRef.current = false
    void refreshState()

    const connect = () => {
      if (unmountedRef.current) return
      setStatus(attemptRef.current === 0 ? 'connecting' : 'reconnecting')

      const ws = new WebSocket(resolveWsUrl())
      wsRef.current = ws

      ws.onopen = () => {
        if (unmountedRef.current) {
          ws.close()
          return
        }
        attemptRef.current = 0
        setReconnectAttempt(0)
        setStatus('connected')
        void refreshState()
      }

      ws.onmessage = (msg) => {
        try {
          const ev = JSON.parse(msg.data as string) as TrafficEvent
          if (ev.type === 'snapshot') {
            if (ev.algorithm) setAlgorithm(ev.algorithm)
            if (Array.isArray(ev.backends)) {
              setBackends((prev) => {
                // Preserve authenticated URLs if already fetched via /api/state.
                const urlMap = new Map(prev.map((b) => [b.id, b.url]))
                return ev.backends!.map((b) => ({
                  ...b,
                  url: b.url ?? urlMap.get(b.id),
                }))
              })
            }
            setDropped(extractDropped(ev))
            return
          }
          if (ev.type === 'algorithm' && ev.algorithm) {
            setAlgorithm(ev.algorithm)
          }
          if (ev.type === 'backend_state' && ev.backend_id && ev.to_state) {
            if (ev.to_state === 'removed') {
              setBackends((prev) => prev.filter((b) => b.id !== ev.backend_id))
            } else {
              setBackends((prev) => {
                const exists = prev.some((b) => b.id === ev.backend_id)
                if (!exists) {
                  void refreshState()
                  return prev
                }
                return prev.map((b) =>
                  b.id === ev.backend_id ? { ...b, state: ev.to_state! } : b,
                )
              })
            }
          }
          if (ev.type === 'request') {
            onRequestRef.current?.(ev)
          }
          if (
            ev.type === 'request' ||
            ev.type === 'backend_state' ||
            ev.type === 'algorithm' ||
            ev.type === 'rate_limited'
          ) {
            setRecentEvents((prev) => [ev, ...prev].slice(0, MAX_FEED_ITEMS))
          }
        } catch {
          // Ignore malformed frame.
        }
      }

      ws.onclose = () => {
        wsRef.current = null
        if (unmountedRef.current) return
        attemptRef.current += 1
        setReconnectAttempt(attemptRef.current)
        setStatus('reconnecting')
        const delay = Math.min(
          BASE_RECONNECT_MS * Math.pow(2, attemptRef.current - 1),
          MAX_RECONNECT_MS,
        )
        timerRef.current = window.setTimeout(connect, delay)
      }

      ws.onerror = () => {
        ws.close()
      }
    }

    connect()

    return () => {
      unmountedRef.current = true
      if (timerRef.current !== null) {
        window.clearTimeout(timerRef.current)
      }
      wsRef.current?.close()
    }
  }, [refreshState])

  return {
    status,
    reconnectAttempt,
    algorithm,
    backends,
    dropped,
    recentEvents,
    authRequired,
    authenticated,
    adminKey,
    saveAdminKey,
    clearAdminKey,
    refreshState,
  }
}
