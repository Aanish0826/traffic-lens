import { useEffect, useImperativeHandle, useRef, forwardRef } from 'react'
import type { BackendState, BackendTelemetry, TrafficEvent } from '../types'

interface Particle {
  id: number
  backendId: string
  status: number
  progress: number
  speed: number
  laneJitter: number
}

export interface RequestFlowHandle {
  spawnParticle: (ev: TrafficEvent) => void
}

interface Props {
  backends: BackendTelemetry[]
  algorithm: string
  totalRps: number
}

const STATE_COLORS: Record<BackendState, string> = {
  healthy: '#10b981',
  draining: '#f59e0b',
  drained: '#64748b',
  down: '#ef4444',
  removed: '#64748b',
}

function cubicPoint(
  p0: [number, number],
  p1: [number, number],
  p2: [number, number],
  p3: [number, number],
  t: number,
): [number, number] {
  const u = 1 - t
  const tt = t * t
  const uu = u * u
  const uuu = uu * u
  const ttt = tt * t
  return [
    uuu * p0[0] + 3 * uu * t * p1[0] + 3 * u * tt * p2[0] + ttt * p3[0],
    uuu * p0[1] + 3 * uu * t * p1[1] + 3 * u * tt * p2[1] + ttt * p3[1],
  ]
}

function particleColor(status: number): string {
  if (status >= 500) return '#ef4444'
  if (status >= 400) return '#f59e0b'
  return '#22d3ee'
}

export const RequestFlowCanvas = forwardRef<RequestFlowHandle, Props>(
  function RequestFlowCanvas({ backends, algorithm, totalRps }, ref) {
    const canvasRef = useRef<HTMLCanvasElement | null>(null)
    const wrapRef = useRef<HTMLDivElement | null>(null)
    const particlesRef = useRef<Particle[]>([])
    const nextIdRef = useRef(1)
    const backendsRef = useRef(backends)
    const algorithmRef = useRef(algorithm)
    const pulseRef = useRef(0)
    const sizeRef = useRef({ width: 640, height: 280 })

    backendsRef.current = backends
    algorithmRef.current = algorithm

    useImperativeHandle(ref, () => ({
      spawnParticle(ev: TrafficEvent) {
        if (particlesRef.current.length > 220) {
          particlesRef.current.shift()
        }
        particlesRef.current.push({
          id: nextIdRef.current++,
          backendId: ev.backend_id ?? '',
          status: ev.status ?? 200,
          progress: 0,
          speed: 0.022 + Math.random() * 0.01,
          laneJitter: (Math.random() - 0.5) * 14,
        })
        pulseRef.current = 1
      },
    }))

    useEffect(() => {
      const canvas = canvasRef.current
      const wrap = wrapRef.current
      if (!canvas || !wrap) return

      let animId = 0

      const syncCanvasSize = () => {
        const dpr = window.devicePixelRatio || 1
        const rect = wrap.getBoundingClientRect()
        const width = Math.max(240, Math.floor(rect.width))
        const height = Math.max(
          260,
          Math.min(400, Math.max(260, backendsRef.current.length * 78)),
        )
        if (
          sizeRef.current.width !== width ||
          sizeRef.current.height !== height ||
          canvas.width !== Math.floor(width * dpr) ||
          canvas.height !== Math.floor(height * dpr)
        ) {
          sizeRef.current = { width, height }
          canvas.width = Math.floor(width * dpr)
          canvas.height = Math.floor(height * dpr)
          canvas.style.width = `${width}px`
          canvas.style.height = `${height}px`
        }
      }

      syncCanvasSize()
      const ro = new ResizeObserver(syncCanvasSize)
      ro.observe(wrap)

      const draw = () => {
        syncCanvasSize()

        const ctx = canvas.getContext('2d')
        if (!ctx) return
        const dpr = window.devicePixelRatio || 1
        const { width, height } = sizeRef.current
        const currentBackends = backendsRef.current

        ctx.save()
        ctx.scale(dpr, dpr)
        ctx.clearRect(0, 0, width, height)

        // Subtle grid background
        ctx.strokeStyle = 'rgba(148, 163, 184, 0.06)'
        ctx.lineWidth = 1
        for (let x = 24; x < width; x += 32) {
          ctx.beginPath()
          ctx.moveTo(x, 0)
          ctx.lineTo(x, height)
          ctx.stroke()
        }
        for (let y = 24; y < height; y += 32) {
          ctx.beginPath()
          ctx.moveTo(0, y)
          ctx.lineTo(width, y)
          ctx.stroke()
        }

        const clientW = Math.min(92, Math.max(68, width * 0.14))
        const proxyW = Math.min(124, Math.max(92, width * 0.18))
        const backendW = Math.min(128, Math.max(96, width * 0.2))

        const clientX = Math.max(clientW / 2 + 12, width * 0.11)
        const clientY = height / 2
        const proxyX = width * 0.45
        const proxyY = height / 2
        const backendX = width - Math.max(backendW / 2 + 12, width * 0.14)

        // Compute backend node positions
        const nodePos = new Map<string, { x: number; y: number; b: BackendTelemetry }>()
        const count = currentBackends.length
        const padY = 44
        const usableH = Math.max(40, height - padY * 2)
        currentBackends.forEach((b, idx) => {
          const y = count === 1 ? height / 2 : padY + (usableH * idx) / (count - 1)
          nodePos.set(b.id, { x: backendX, y, b })
        })

        // Client -> Proxy trunk line
        ctx.beginPath()
        ctx.moveTo(clientX + clientW / 2, clientY)
        ctx.lineTo(proxyX - proxyW / 2, proxyY)
        ctx.strokeStyle = 'rgba(56, 189, 248, 0.35)'
        ctx.lineWidth = 2.5
        ctx.stroke()

        // Proxy -> Backend curves
        nodePos.forEach(({ x, y, b }) => {
          ctx.save()
          ctx.beginPath()
          const startX = proxyX + proxyW / 2
          const endX = x - backendW / 2
          const c1x = startX + (endX - startX) * 0.45
          const c2x = startX + (endX - startX) * 0.55
          ctx.moveTo(startX, proxyY)
          ctx.bezierCurveTo(c1x, proxyY, c2x, y, endX, y)
          ctx.strokeStyle =
            b.state === 'healthy'
              ? 'rgba(16, 185, 129, 0.38)'
              : b.state === 'draining'
                ? 'rgba(245, 158, 11, 0.38)'
                : 'rgba(239, 68, 68, 0.3)'
          if (b.state === 'down') {
            ctx.setLineDash([6, 6])
          }
          ctx.lineWidth = 2
          ctx.stroke()
          ctx.restore()
        })

        // Animate particles along Client -> Proxy -> Backend
        const nextParticles: Particle[] = []
        for (const p of particlesRef.current) {
          p.progress += p.speed
          if (p.progress > 1) continue
          nextParticles.push(p)

          let px = 0
          let py = 0
          if (p.progress < 0.4) {
            const t = p.progress / 0.4
            const x0 = clientX + clientW / 2
            const x1 = proxyX - proxyW / 2
            px = x0 + (x1 - x0) * t
            py = clientY + Math.sin(t * Math.PI) * p.laneJitter * 0.4
          } else {
            const target = nodePos.get(p.backendId)
            const t = (p.progress - 0.4) / 0.6
            if (!target) {
              px = proxyX + Math.sin(t * Math.PI) * 18
              py = proxyY - t * 28
            } else {
              const startX = proxyX + proxyW / 2
              const endX = target.x - backendW / 2
              const p0: [number, number] = [startX, proxyY + p.laneJitter * 0.25]
              const p1: [number, number] = [startX + (endX - startX) * 0.45, proxyY + p.laneJitter]
              const p2: [number, number] = [startX + (endX - startX) * 0.55, target.y + p.laneJitter]
              const p3: [number, number] = [endX, target.y]
              ;[px, py] = cubicPoint(p0, p1, p2, p3, t)
            }
          }

          const col = particleColor(p.status)
          ctx.save()
          ctx.shadowBlur = 12
          ctx.shadowColor = col
          ctx.fillStyle = col
          ctx.beginPath()
          ctx.arc(px, py, 4.5, 0, Math.PI * 2)
          ctx.fill()
          ctx.restore()
        }
        particlesRef.current = nextParticles

        // Draw Client Node
        drawBoxNode(ctx, clientX, clientY, clientW, 54, '#0f172a', '#38bdf8', 'CLIENTS', 'HTTP Traffic')

        // Draw Proxy Node with activity pulse
        pulseRef.current = Math.max(0, pulseRef.current - 0.04)
        if (pulseRef.current > 0) {
          ctx.save()
          ctx.strokeStyle = `rgba(34, 211, 238, ${pulseRef.current * 0.45})`
          ctx.lineWidth = 3
          roundRect(ctx, proxyX - proxyW / 2 - 6, proxyY - 34, proxyW + 12, 68, 14)
          ctx.stroke()
          ctx.restore()
        }
        drawBoxNode(
          ctx,
          proxyX,
          proxyY,
          proxyW,
          58,
          '#0b1324',
          '#22d3ee',
          'TRAFFIC-LENS',
          algorithmRef.current.replace(/_/g, ' '),
        )

        // Draw Backend Nodes
        nodePos.forEach(({ x, y, b }) => {
          const border = STATE_COLORS[b.state] || '#64748b'
          drawBoxNode(
            ctx,
            x,
            y,
            backendW,
            46,
            '#0f172a',
            border,
            b.id,
            `${b.state.toUpperCase()} · ${b.active_conns} conn`,
          )
        })

        ctx.restore()
        animId = window.requestAnimationFrame(draw)
      }

      animId = window.requestAnimationFrame(draw)
      return () => {
        window.cancelAnimationFrame(animId)
        ro.disconnect()
      }
    }, [])

    return (
      <section className="flow-card" aria-label="Live request routing diagram">
        <div className="flow-header">
          <span className="section-title">Live Request Routing</span>
          <div className="flow-legend">
            <span className="legend-item">
              <span className="dot dot-cyan" aria-hidden="true" /> 2xx/3xx
            </span>
            <span className="legend-item">
              <span className="dot dot-amber" aria-hidden="true" /> 4xx
            </span>
            <span className="legend-item">
              <span className="dot dot-red" aria-hidden="true" /> 5xx
            </span>
          </div>
        </div>
        <div className="flow-canvas-wrap" ref={wrapRef}>
          <canvas ref={canvasRef} className="flow-canvas" />
          {totalRps === 0 && (
            <div className="flow-idle-hint" role="status">
              Waiting for traffic — send requests to the proxy to see live routing
            </div>
          )}
        </div>
      </section>
    )
  },
)

function roundRect(
  ctx: CanvasRenderingContext2D,
  x: number,
  y: number,
  w: number,
  h: number,
  r: number,
) {
  ctx.beginPath()
  ctx.moveTo(x + r, y)
  ctx.arcTo(x + w, y, x + w, y + h, r)
  ctx.arcTo(x + w, y + h, x, y + h, r)
  ctx.arcTo(x, y + h, x, y, r)
  ctx.arcTo(x, y, x + w, y, r)
  ctx.closePath()
}

function drawBoxNode(
  ctx: CanvasRenderingContext2D,
  cx: number,
  cy: number,
  w: number,
  h: number,
  fill: string,
  stroke: string,
  title: string,
  subtitle: string,
) {
  ctx.save()
  roundRect(ctx, cx - w / 2, cy - h / 2, w, h, 10)
  ctx.fillStyle = fill
  ctx.fill()
  ctx.lineWidth = 1.75
  ctx.strokeStyle = stroke
  ctx.stroke()

  ctx.fillStyle = '#f8fafc'
  ctx.font = '600 12px Inter, system-ui, sans-serif'
  ctx.textAlign = 'center'
  ctx.textBaseline = 'middle'
  ctx.fillText(title, cx, cy - 8, w - 14)

  ctx.fillStyle = '#94a3b8'
  ctx.font = '500 10px ui-monospace, SFMono-Regular, monospace'
  ctx.fillText(subtitle, cx, cy + 10, w - 14)
  ctx.restore()
}
