import { FormEvent, useCallback, useMemo, useRef, useState } from 'react'
import { BackendCard } from './components/BackendCard'
import { RequestFlowCanvas, type RequestFlowHandle } from './components/RequestFlowCanvas'
import { resolveApiBase, useTrafficSocket } from './hooks/useTrafficSocket'
import type { AlgorithmName, TrafficEvent } from './types'

const ALGORITHMS: { value: AlgorithmName; label: string }[] = [
  { value: 'round_robin', label: 'Round Robin' },
  { value: 'weighted_round_robin', label: 'Weighted Round Robin' },
  { value: 'least_connections', label: 'Least Connections' },
  { value: 'consistent_hash', label: 'Consistent Hash' },
]

export function App() {
  const flowRef = useRef<RequestFlowHandle | null>(null)
  const handleRequestEvent = useCallback((ev: TrafficEvent) => {
    flowRef.current?.spawnParticle(ev)
  }, [])

  const {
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
  } = useTrafficSocket(handleRequestEvent)

  const readOnly = authRequired && !authenticated

  const [busyId, setBusyId] = useState<string | null>(null)
  const [algBusy, setAlgBusy] = useState(false)
  const [errorMsg, setErrorMsg] = useState<string | null>(null)
  const [showAuthPrompt, setShowAuthPrompt] = useState(false)
  const [keyInput, setKeyInput] = useState('')

  const [newId, setNewId] = useState('')
  const [newUrl, setNewUrl] = useState('http://127.0.0.1:9004')
  const [newWeight, setNewWeight] = useState('1')
  const [adding, setAdding] = useState(false)

  const summary = useMemo(() => {
    let totalRps = 0
    let healthyCount = 0
    let activeConns = 0
    for (const b of backends) {
      totalRps += b.rps
      activeConns += b.active_conns
      if (b.state === 'healthy') healthyCount++
    }
    return { totalRps, healthyCount, activeConns }
  }, [backends])

  const apiCall = async (path: string, init: RequestInit) => {
    setErrorMsg(null)
    const headers: Record<string, string> = {
      'Content-Type': 'application/json',
    }
    if (adminKey) {
      headers.Authorization = `Bearer ${adminKey}`
    }
    const res = await fetch(`${resolveApiBase()}${path}`, {
      ...init,
      headers: {
        ...headers,
        ...(init.headers as Record<string, string> | undefined),
      },
    })
    if (res.status === 401) {
      clearAdminKey()
      setShowAuthPrompt(true)
      throw new Error('Admin API key required or invalid')
    }
    if (!res.ok) {
      let msg = `Request failed (${res.status})`
      try {
        const body = (await res.json()) as { error?: string }
        if (body.error) msg = body.error
      } catch {
        // Use fallback status text.
      }
      throw new Error(msg)
    }
  }

  const handleUnlockSubmit = async (e: FormEvent) => {
    e.preventDefault()
    if (!keyInput.trim()) return
    await saveAdminKey(keyInput)
    setKeyInput('')
    setShowAuthPrompt(false)
  }

  const handleAlgorithmChange = async (nextAlg: string) => {
    setAlgBusy(true)
    try {
      await apiCall('/api/algorithm', {
        method: 'POST',
        body: JSON.stringify({ algorithm: nextAlg }),
      })
      await refreshState()
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : 'Failed to switch algorithm')
    } finally {
      setAlgBusy(false)
    }
  }

  const handleDrain = async (id: string) => {
    setBusyId(id)
    try {
      await apiCall(`/api/backends/${encodeURIComponent(id)}/drain`, { method: 'POST' })
      await refreshState()
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : 'Failed to drain backend')
    } finally {
      setBusyId(null)
    }
  }

  const handleActivate = async (id: string) => {
    setBusyId(id)
    try {
      await apiCall(`/api/backends/${encodeURIComponent(id)}/activate`, { method: 'POST' })
      await refreshState()
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : 'Failed to activate backend')
    } finally {
      setBusyId(null)
    }
  }

  const handleRemove = async (id: string) => {
    setBusyId(id)
    try {
      await apiCall(`/api/backends/${encodeURIComponent(id)}`, { method: 'DELETE' })
      await refreshState()
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : 'Failed to remove backend')
    } finally {
      setBusyId(null)
    }
  }

  const handleSetWeight = async (id: string, weight: number) => {
    setBusyId(id)
    try {
      await apiCall(`/api/backends/${encodeURIComponent(id)}/weight`, {
        method: 'POST',
        body: JSON.stringify({ weight }),
      })
      await refreshState()
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : 'Failed to update weight')
    } finally {
      setBusyId(null)
    }
  }

  const handleAddBackend = async (e: FormEvent) => {
    e.preventDefault()
    if (!newId.trim() || !newUrl.trim()) {
      setErrorMsg('Backend ID and URL are required')
      return
    }
    setAdding(true)
    try {
      await apiCall('/api/backends', {
        method: 'POST',
        body: JSON.stringify({
          id: newId.trim(),
          url: newUrl.trim(),
          weight: Math.max(1, Number.parseInt(newWeight, 10) || 1),
        }),
      })
      setNewId('')
      await refreshState()
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : 'Failed to add backend')
    } finally {
      setAdding(false)
    }
  }

  return (
    <div className="app-shell">
      <header className="topbar">
        <div className="brand">
          <span className="brand-mark" aria-hidden="true" />
          <div>
            <h1>Traffic-Lens</h1>
            <p>Real-Time L7 Reverse Proxy &amp; Load Balancer</p>
          </div>
        </div>

        <div className="topbar-controls">
          <div className="stat-chip">
            <span>Healthy</span>
            <strong>
              {summary.healthyCount}/{backends.length}
            </strong>
          </div>
          <div className="stat-chip">
            <span>Aggregate RPS</span>
            <strong>{summary.totalRps.toFixed(1)}</strong>
          </div>
          <div className="stat-chip">
            <span>Active Conns</span>
            <strong>{summary.activeConns}</strong>
          </div>
          <div
            className="stat-chip"
            title="Total dropped = telemetry events dropped on full buffers + requests rejected with 503 (no healthy backend) + requests rejected with 429 (rate limited)"
          >
            <span>Dropped</span>
            <strong>{dropped.total}</strong>
            <small className="stat-sub">
              ev:{dropped.events} · 503:{dropped.noHealthy} · 429:{dropped.rateLimited}
            </small>
          </div>

          <label className="alg-picker" htmlFor="algorithm-select">
            <span>Algorithm</span>
            <select
              id="algorithm-select"
              aria-label="Load balancing algorithm"
              value={algorithm}
              disabled={algBusy || readOnly}
              onChange={(e) => void handleAlgorithmChange(e.target.value)}
            >
              {ALGORITHMS.map((alg) => (
                <option key={alg.value} value={alg.value}>
                  {alg.label}
                </option>
              ))}
            </select>
          </label>

          {readOnly ? (
            <button
              type="button"
              className="auth-badge auth-locked"
              aria-label="View-only mode, click to unlock admin controls"
              onClick={() => setShowAuthPrompt((prev) => !prev)}
            >
              View-Only · Unlock
            </button>
          ) : authRequired ? (
            <button
              type="button"
              className="auth-badge auth-unlocked"
              aria-label="Admin unlocked, click to lock"
              onClick={clearAdminKey}
            >
              Admin Unlocked · Lock
            </button>
          ) : null}

          <div className={`ws-badge ws-${status}`} role="status" aria-live="polite">
            <span className="ws-dot" aria-hidden="true" />
            {status === 'connected'
              ? 'Live WS'
              : status === 'connecting'
                ? 'Connecting...'
                : `Reconnecting (#${reconnectAttempt})`}
          </div>
        </div>
      </header>

      {showAuthPrompt && (
        <form className="auth-prompt" onSubmit={(e) => void handleUnlockSubmit(e)}>
          <label htmlFor="admin-key-input">Admin API Key (stored in sessionStorage only)</label>
          <input
            id="admin-key-input"
            type="password"
            placeholder="Enter TRAFFICLENS_ADMIN_KEY"
            value={keyInput}
            onChange={(e) => setKeyInput(e.target.value)}
            autoComplete="off"
          />
          <button type="submit" className="btn btn-primary">
            Unlock
          </button>
          <button
            type="button"
            className="btn btn-subtle"
            onClick={() => setShowAuthPrompt(false)}
          >
            Cancel
          </button>
        </form>
      )}

      {errorMsg && (
        <div className="error-banner" role="alert">
          <span>{errorMsg}</span>
          <button
            type="button"
            aria-label="Dismiss error message"
            onClick={() => setErrorMsg(null)}
          >
            Dismiss
          </button>
        </div>
      )}

      <main className="main-grid">
        <RequestFlowCanvas
          ref={flowRef}
          backends={backends}
          algorithm={algorithm}
          totalRps={summary.totalRps}
        />

        <section className="pool-section">
          <div className="section-bar">
            <h2 className="section-title">Backend Pool ({backends.length})</h2>
            <form className="add-form" onSubmit={(e) => void handleAddBackend(e)}>
              <label className="input-field" htmlFor="new-backend-id">
                <span>Name / ID</span>
                <input
                  id="new-backend-id"
                  type="text"
                  placeholder="backend-4"
                  value={newId}
                  disabled={readOnly}
                  onChange={(e) => setNewId(e.target.value)}
                />
              </label>
              <label className="input-field" htmlFor="new-backend-url">
                <span>URL</span>
                <input
                  id="new-backend-url"
                  type="url"
                  placeholder="http://127.0.0.1:9004"
                  value={newUrl}
                  disabled={readOnly}
                  onChange={(e) => setNewUrl(e.target.value)}
                />
              </label>
              <label className="input-field" htmlFor="new-backend-weight">
                <span>Weight</span>
                <input
                  id="new-backend-weight"
                  type="number"
                  min={1}
                  className="weight-input"
                  value={newWeight}
                  disabled={readOnly}
                  onChange={(e) => setNewWeight(e.target.value)}
                />
              </label>
              <button
                type="submit"
                className="btn btn-primary add-submit"
                disabled={adding || readOnly}
              >
                {adding ? 'Adding...' : '+ Add Backend'}
              </button>
            </form>
          </div>

          <div className="cards-grid">
            {backends.map((b) => (
              <BackendCard
                key={b.id}
                backend={b}
                busy={busyId === b.id}
                readOnly={readOnly}
                onDrain={(id) => void handleDrain(id)}
                onActivate={(id) => void handleActivate(id)}
                onRemove={(id) => void handleRemove(id)}
                onSetWeight={(id, w) => void handleSetWeight(id, w)}
              />
            ))}
          </div>
        </section>

        <section className="feed-section">
          <h2 className="section-title">Live Event Feed</h2>
          <div className="feed-list">
            {recentEvents.length === 0 ? (
              <p className="feed-empty">Waiting for proxy traffic or backend state changes...</p>
            ) : (
              recentEvents.map((ev, idx) => (
                <div key={`${ev.timestamp}-${idx}`} className="feed-row">
                  <span className="feed-time">
                    {new Date(ev.timestamp).toLocaleTimeString()}
                  </span>
                  {ev.type === 'request' ? (
                    <>
                      <span className={`feed-status s-${Math.floor((ev.status ?? 200) / 100)}xx`}>
                        {ev.status}
                      </span>
                      <span className="feed-main">
                        {ev.client_key || 'client'} → <strong>{ev.backend_id || 'none'}</strong>
                      </span>
                      <span className="feed-meta">
                        {ev.algorithm} · {(ev.latency_ms ?? 0).toFixed(2)} ms
                      </span>
                    </>
                  ) : ev.type === 'rate_limited' ? (
                    <>
                      <span className="feed-status s-4xx">429</span>
                      <span className="feed-main">
                        Rate-limited client <strong>{ev.client_key || 'unknown'}</strong>
                      </span>
                      <span className="feed-meta">{(ev.latency_ms ?? 0).toFixed(2)} ms</span>
                    </>
                  ) : ev.type === 'backend_state' ? (
                    <>
                      <span className="feed-status s-state">STATE</span>
                      <span className="feed-main">
                        <strong>{ev.backend_id}</strong> {ev.from_state || 'new'} →{' '}
                        <strong>{ev.to_state}</strong>
                      </span>
                    </>
                  ) : (
                    <>
                      <span className="feed-status s-state">ALG</span>
                      <span className="feed-main">
                        Switched to <strong>{ev.algorithm}</strong>
                      </span>
                    </>
                  )}
                </div>
              ))
            )}
          </div>
        </section>
      </main>
    </div>
  )
}

export default App
