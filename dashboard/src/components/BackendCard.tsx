import { FormEvent, useState } from 'react'
import type { BackendTelemetry } from '../types'

interface Props {
  backend: BackendTelemetry
  busy: boolean
  readOnly: boolean
  onDrain: (id: string) => void
  onActivate: (id: string) => void
  onRemove: (id: string) => void
  onSetWeight: (id: string, weight: number) => void
}

export function BackendCard({
  backend,
  busy,
  readOnly,
  onDrain,
  onActivate,
  onRemove,
  onSetWeight,
}: Props) {
  const [weightInput, setWeightInput] = useState(String(backend.weight))
  const isDraining = backend.state === 'draining'
  const isDrained = backend.state === 'drained'
  const isDown = backend.state === 'down'

  const handleWeightSubmit = (e: FormEvent) => {
    e.preventDefault()
    const parsed = Number.parseInt(weightInput, 10)
    if (Number.isFinite(parsed) && parsed >= 1) {
      onSetWeight(backend.id, parsed)
    }
  }

  return (
    <article className={`backend-card state-${backend.state}`}>
      <div className="backend-card-top">
        <div className="backend-identity">
          <span
            className={`health-dot health-${backend.state}`}
            role="img"
            aria-label={`Health status: ${backend.state}`}
          />
          <div className="backend-title-group">
            <h3>{backend.id}</h3>
            <p className="backend-url">
              {backend.url ? backend.url : 'URL hidden (view-only)'}
            </p>
          </div>
        </div>
        <span className={`state-pill pill-${backend.state}`}>{backend.state}</span>
      </div>

      <dl className="backend-metrics">
        <div>
          <dt>Active Conns</dt>
          <dd>{backend.active_conns}</dd>
        </div>
        <div>
          <dt>Req / sec</dt>
          <dd>{backend.rps.toFixed(1)}</dd>
        </div>
        <div>
          <dt>p50 Latency</dt>
          <dd>{backend.p50_latency_ms.toFixed(1)} ms</dd>
        </div>
        <div>
          <dt>p95 Latency</dt>
          <dd>{backend.p95_latency_ms.toFixed(1)} ms</dd>
        </div>
        <div>
          <dt>Weight</dt>
          <dd>{backend.weight}</dd>
        </div>
        <div>
          <dt>Requests</dt>
          <dd>{backend.total_requests}</dd>
        </div>
      </dl>

      {!readOnly && (
        <form className="weight-form" onSubmit={handleWeightSubmit}>
          <label htmlFor={`weight-${backend.id}`}>Weight</label>
          <input
            id={`weight-${backend.id}`}
            type="number"
            min={1}
            value={weightInput}
            onChange={(e) => setWeightInput(e.target.value)}
            disabled={busy}
          />
          <button
            type="submit"
            className="btn btn-subtle"
            disabled={busy}
            aria-label={`Set weight for backend ${backend.id}`}
          >
            Set
          </button>
        </form>
      )}

      <div className="backend-actions">
        {isDraining || isDrained || isDown ? (
          <button
            type="button"
            className="btn btn-secondary"
            disabled={busy || readOnly}
            aria-label={`Activate backend ${backend.id}`}
            onClick={() => onActivate(backend.id)}
          >
            Activate
          </button>
        ) : (
          <button
            type="button"
            className="btn btn-warn"
            disabled={busy || readOnly}
            aria-label={`Drain backend ${backend.id}`}
            onClick={() => onDrain(backend.id)}
          >
            Drain
          </button>
        )}
        <button
          type="button"
          className="btn btn-danger"
          disabled={busy || readOnly}
          aria-label={`Remove backend ${backend.id}`}
          onClick={() => onRemove(backend.id)}
        >
          Remove
        </button>
      </div>
    </article>
  )
}
