// The sign-in page's background: a dot grid with links routed along
// it. A link draws in from one dot to another along the grid's lines,
// holds while a small packet travels it, fades, and another appears
// somewhere else. Dots near the pointer swell and take the accent
// colour; a click sends out a ring.
//
// The geometry (spacing, where a link runs, a point part-way along it)
// is pure and takes its random numbers from the caller, so it can be
// tested. The scene draws on any 2D context it is handed; GridLinks.tsx
// owns the canvas and the animation loop.

// The owner-approved look: the densest grid, forty links at the
// reference size, routed at right angles.
export const GRID_DENSITY = 120
export const GRID_LINKS = 40

// The viewport the link count is quoted for. A larger canvas gets
// proportionally more links, a smaller one fewer, never under half.
const REFERENCE_AREA = 1440 * 900

export type Pt = readonly [number, number]

export type Link = {
  // The route: two points, or three with a right-angle bend.
  pts: Pt[]
  len: number
  // 0 → 1 while the link draws in.
  grow: number
  // Milliseconds left at full length before it fades.
  hold: number
  // 1 → 0 while it fades.
  fade: number
  // Milliseconds before it starts to draw.
  wait: number
  // The packet: where along the link (0–1), and how fast (per ms).
  pk: number
  pv: number
}

// gridSpacing is the distance between dots, in CSS pixels, for a
// density of 20 (sparse) to 120 (dense).
export function gridSpacing(density: number): number {
  return Math.max(18, 46 - density * 0.22)
}

// gridSize is how many dots fit: the first sits half a spacing in from
// the top-left corner. Never less than one each way.
export function gridSize(w: number, h: number, s: number): { cols: number; rows: number } {
  return {
    cols: Math.max(1, Math.floor((w - s / 2) / s) + 1),
    rows: Math.max(1, Math.floor((h - s / 2) / s) + 1),
  }
}

// gridPoint is where dot (i, j) is.
export function gridPoint(i: number, j: number, s: number): Pt {
  return [s / 2 + i * s, s / 2 + j * s]
}

// linkTarget is how many links a canvas of this size shows.
export function linkTarget(links: number, w: number, h: number): number {
  return Math.round(links * Math.max(0.5, (w * h) / REFERENCE_AREA))
}

// routedPath picks two dots 3 to 11 steps apart on each axis (less
// where the grid's edge is in the way) and joins them along the grid:
// straight when they share a row or column, otherwise with one
// right-angle bend, horizontal first or vertical first. null when both
// picks are the same dot.
export function routedPath(cols: number, rows: number, s: number, rand: () => number): Pt[] | null {
  const i = Math.min(cols - 1, Math.floor(rand() * cols))
  const j = Math.min(rows - 1, Math.floor(rand() * rows))
  const span = () => (3 + Math.floor(rand() * 9)) * (rand() < 0.5 ? -1 : 1)
  const i2 = Math.min(cols - 1, Math.max(0, i + span()))
  const j2 = Math.min(rows - 1, Math.max(0, j + span()))
  if (i2 === i && j2 === j) return null
  const a = gridPoint(i, j, s)
  const b = gridPoint(i2, j2, s)
  if (i2 === i || j2 === j) return [a, b]
  return rand() < 0.5 ? [a, gridPoint(i2, j, s), b] : [a, gridPoint(i, j2, s), b]
}

export function pathLength(pts: readonly Pt[]): number {
  let len = 0
  for (let k = 1; k < pts.length; k++) {
    len += Math.hypot(pts[k][0] - pts[k - 1][0], pts[k][1] - pts[k - 1][1])
  }
  return len
}

// pointAlong is the point d pixels along a path, and which segment it
// is on (1 = the first). Before the start it is the start; past the
// end it is the end.
export function pointAlong(pts: readonly Pt[], d: number): { x: number; y: number; seg: number } {
  let left = Math.max(0, d)
  for (let k = 1; k < pts.length; k++) {
    const a = pts[k - 1]
    const b = pts[k]
    const L = Math.hypot(b[0] - a[0], b[1] - a[1])
    if (left <= L || k === pts.length - 1) {
      const f = L ? Math.min(1, left / L) : 0
      return { x: a[0] + (b[0] - a[0]) * f, y: a[1] + (b[1] - a[1]) * f, seg: k }
    }
    left -= L
  }
  return { x: pts[0][0], y: pts[0][1], seg: 1 }
}

// spawnLink makes a link somewhere on a w × h canvas, or null when the
// route came out empty (the caller tries again). settled: already at
// full length and staying there, for a picture that does not move.
export function spawnLink(
  w: number,
  h: number,
  s: number,
  rand: () => number,
  settled: boolean,
): Link | null {
  const { cols, rows } = gridSize(w, h, s)
  const pts = routedPath(cols, rows, s, rand)
  if (!pts) return null
  return {
    pts,
    len: pathLength(pts),
    grow: settled ? 1 : 0,
    hold: settled ? Infinity : 2500 + rand() * 5000,
    fade: 1,
    wait: settled ? 0 : rand() * 1800,
    pk: rand(),
    pv: 0.00012 + rand() * 0.00018,
  }
}

// The three theme colours the scene draws with, as CSS colour strings.
export type GridColors = {
  // The page.
  ground: string
  // Dots and links at rest.
  ink: string
  // Anything near the pointer or a ring, link heads, packets.
  accent: string
}

// The part of CanvasRenderingContext2D the scene uses.
export type GridContext = Pick<
  CanvasRenderingContext2D,
  | 'fillStyle'
  | 'strokeStyle'
  | 'globalAlpha'
  | 'lineWidth'
  | 'lineJoin'
  | 'fillRect'
  | 'beginPath'
  | 'moveTo'
  | 'lineTo'
  | 'arc'
  | 'stroke'
>

export type GridScene = {
  // The pointer is at (x, y), in the canvas's CSS pixels.
  pointer(x: number, y: number): void
  pointerLeft(): void
  // A click at (x, y): an expanding ring.
  pulse(x: number, y: number): void
  // Draw one frame, w × h CSS pixels, at time t (ms, as
  // requestAnimationFrame gives it). The context is expected to be
  // scaled so that one unit is one CSS pixel.
  frame(g: GridContext, w: number, h: number, colors: GridColors, t: number): void
}

const POINTER_REACH = 280
const RING_MAX = 420
const RING_WIDTH = 26
// Ring growth, pixels per millisecond (5 px a frame at 60 Hz).
const RING_SPEED = 0.3
const FAR = -9999

// createGridScene holds the links, the pointer and the rings between
// frames. still: nothing moves — links are drawn settled, the pointer
// and clicks are ignored, and every frame of the same size is the same
// picture.
export function createGridScene(opts: { random: () => number; still: boolean }): GridScene {
  const { random, still } = opts
  const s = gridSpacing(GRID_DENSITY)
  let mx = FAR
  let my = FAR
  let rings: { x: number; y: number; r: number }[] = []
  let key = ''
  let list: Link[] = []
  let last = 0

  // How strongly a ring lights (x, y): 1 on the ring, 0 a ring's width
  // away, fainter as the ring grows.
  const ringBoost = (x: number, y: number): number => {
    let b = 0
    for (const q of rings) {
      const d = Math.abs(Math.hypot(x - q.x, y - q.y) - q.r)
      if (d < RING_WIDTH) b = Math.max(b, (1 - d / RING_WIDTH) * (1 - q.r / RING_MAX))
    }
    return b
  }

  // Where (x, y) is drawn — nudged in a ripple around the pointer — and
  // how "hot" it is (0–1) from the pointer or a ring.
  const move = (x: number, y: number, tt: number): [number, number, number] => {
    const dx = x - mx
    const dy = y - my
    const d = Math.hypot(dx, dy)
    const f = d < POINTER_REACH ? 1 - d / POINTER_REACH : 0
    const off = f * 7 * Math.sin(d * 0.045 - tt * 0.004)
    return [d > 1 ? x + (dx / d) * off : x, d > 1 ? y + (dy / d) * off : y, Math.max(f, ringBoost(x, y))]
  }

  return {
    pointer(x, y) {
      if (still) return
      mx = x
      my = y
    },
    pointerLeft() {
      mx = FAR
      my = FAR
    },
    pulse(x, y) {
      if (still) return
      rings.push({ x, y, r: 0 })
    },
    frame(g, w, h, colors, t) {
      if (!(w > 0) || !(h > 0)) return
      // A resize starts over: the old links were placed on another grid.
      const k = `${w}|${h}`
      if (k !== key) {
        key = k
        list = []
      }
      const dt = Math.min(64, Math.max(0, t - last))
      last = t
      const tt = still ? 0 : t

      g.globalAlpha = 1
      g.fillStyle = colors.ground
      g.fillRect(0, 0, w, h)

      const want = linkTarget(GRID_LINKS, w, h)
      if (list.length > want) list.length = want
      // A moving picture fills over a few frames. A still one is drawn
      // once, so it places every link now; the bound is only for a grid
      // too small to route a link on.
      const tries = still ? want * 20 : 60
      for (let n = 0; list.length < want && n < tries; n++) {
        const q = spawnLink(w, h, s, random, still)
        if (q) list.push(q)
      }

      g.lineWidth = 1
      g.lineJoin = 'round'
      for (let n = 0; n < list.length; n++) {
        const q = list[n]
        if (!still) {
          if (q.wait > 0) {
            q.wait -= dt
            continue
          }
          if (q.grow < 1) q.grow = Math.min(1, q.grow + dt / (500 + q.len * 3))
          else if (q.hold > 0) q.hold -= dt
          else q.fade -= dt / 900
          if (q.fade <= 0) {
            const r = spawnLink(w, h, s, random, false)
            if (r) list[n] = r
            continue
          }
          q.pk = (q.pk + q.pv * dt) % 1
        }
        // Ease the head out and in along the route.
        const e = q.grow * q.grow * (3 - 2 * q.grow)
        const head = pointAlong(q.pts, q.len * e)
        const a = move(q.pts[0][0], q.pts[0][1], tt)
        const hp = move(head.x, head.y, tt)
        let hot = Math.max(a[2], hp[2])
        g.beginPath()
        g.moveTo(a[0], a[1])
        for (let c = 1; c < head.seg; c++) {
          const m = move(q.pts[c][0], q.pts[c][1], tt)
          hot = Math.max(hot, m[2])
          g.lineTo(m[0], m[1])
        }
        g.lineTo(hp[0], hp[1])
        const al = Math.max(0, q.fade)
        const lit = hot > 0.12
        g.strokeStyle = lit ? colors.accent : colors.ink
        g.globalAlpha = lit ? al * (0.4 + hot * 0.55) : al * 0.34
        g.stroke()
        // The two ends.
        g.fillStyle = lit ? colors.accent : colors.ink
        g.globalAlpha = lit ? al : al * 0.8
        g.fillRect(a[0] - 2, a[1] - 2, 4, 4)
        if (q.grow >= 1) {
          g.fillRect(hp[0] - 2, hp[1] - 2, 4, 4)
          if (!still) {
            const p = pointAlong(q.pts, q.len * q.pk)
            const m = move(p.x, p.y, tt)
            g.fillStyle = colors.accent
            g.globalAlpha = al * 0.95
            g.fillRect(m[0] - 1.5, m[1] - 1.5, 3, 3)
          }
        } else {
          // Still drawing in: the head leads in the accent colour.
          g.fillStyle = colors.accent
          g.globalAlpha = al
          g.fillRect(hp[0] - 2, hp[1] - 2, 4, 4)
        }
      }

      for (let y = s / 2; y < h; y += s) {
        for (let x = s / 2; x < w; x += s) {
          const m = move(x, y, tt)
          const hot = m[2]
          const amb = Math.sin((x + y) * 0.009 + tt * 0.0009) * 0.5 + 0.5
          if (hot > 0.3) {
            g.fillStyle = colors.accent
            g.globalAlpha = Math.min(1, 0.35 + hot * 0.65)
          } else {
            g.fillStyle = colors.ink
            g.globalAlpha = Math.min(1, 0.14 + amb * 0.14 + hot * 0.5)
          }
          const r = 0.9 + hot * 2.4
          g.fillRect(m[0] - r, m[1] - r, r * 2, r * 2)
        }
      }

      rings = rings.filter((q) => q.r < RING_MAX)
      g.strokeStyle = colors.accent
      for (const q of rings) {
        q.r += dt * RING_SPEED
        g.globalAlpha = Math.max(0, 0.5 * (1 - q.r / RING_MAX))
        g.beginPath()
        g.arc(q.x, q.y, q.r, 0, Math.PI * 2)
        g.stroke()
      }
      g.globalAlpha = 1
    },
  }
}
