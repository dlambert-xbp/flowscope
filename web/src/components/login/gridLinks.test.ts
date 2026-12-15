import { describe, expect, it } from 'vitest'
import {
  GRID_DENSITY,
  GRID_LINKS,
  createGridScene,
  gridPoint,
  gridSize,
  gridSpacing,
  linkTarget,
  pathLength,
  pointAlong,
  routedPath,
  spawnLink,
  type GridColors,
  type GridContext,
  type Pt,
} from './gridLinks'

// seq answers the given numbers in order, then fails the test: a
// helper that asks for more random numbers than expected is a change
// in behaviour.
function seq(...values: number[]): () => number {
  let i = 0
  return () => {
    if (i >= values.length) throw new Error(`random number ${i + 1} asked for; only ${values.length} expected`)
    return values[i++]
  }
}

// lcg is a repeatable stream of numbers in [0, 1).
function lcg(seed: number): () => number {
  let x = seed >>> 0
  return () => {
    x = (Math.imul(x, 1664525) + 1013904223) >>> 0
    return x / 4294967296
  }
}

describe('gridSpacing', () => {
  it('is 19.6 px at the approved density, and tighter as density rises', () => {
    expect(gridSpacing(GRID_DENSITY)).toBeCloseTo(19.6, 6)
    expect(gridSpacing(20)).toBeCloseTo(41.6, 6)
    expect(gridSpacing(60)).toBeGreaterThan(gridSpacing(100))
  })

  it('never goes under 18 px', () => {
    expect(gridSpacing(500)).toBe(18)
  })
})

describe('gridSize', () => {
  it('counts the dots that fit, the first half a spacing in', () => {
    // Dots at 10, 30, 50, 70, 90 across; 10, 30, 50 down.
    expect(gridSize(100, 50, 20)).toEqual({ cols: 5, rows: 3 })
    expect(gridPoint(0, 0, 20)).toEqual([10, 10])
    expect(gridPoint(4, 2, 20)).toEqual([90, 50])
  })

  it('is at least one dot each way on a canvas smaller than the spacing', () => {
    expect(gridSize(4, 4, 20)).toEqual({ cols: 1, rows: 1 })
  })
})

describe('linkTarget', () => {
  it('is the approved count at the reference size, scaled by area, never under half', () => {
    expect(linkTarget(GRID_LINKS, 1440, 900)).toBe(40)
    expect(linkTarget(GRID_LINKS, 2880, 900)).toBe(80)
    expect(linkTarget(GRID_LINKS, 320, 480)).toBe(20)
  })
})

describe('routedPath', () => {
  it('joins two dots with one right-angle bend, horizontal first', () => {
    // i = 5, j = 2; across +3 → 8; down −7 → clamped to row 0; bend < 0.5.
    const pts = routedPath(10, 10, 20, seq(0.5, 0.2, 0, 0.9, 0.5, 0.1, 0.3))
    expect(pts).toEqual([gridPoint(5, 2, 20), gridPoint(8, 2, 20), gridPoint(8, 0, 20)])
  })

  it('bends vertical first on the other side of the coin', () => {
    const pts = routedPath(10, 10, 20, seq(0.5, 0.2, 0, 0.9, 0.5, 0.1, 0.7))
    expect(pts).toEqual([gridPoint(5, 2, 20), gridPoint(5, 0, 20), gridPoint(8, 0, 20)])
  })

  it('runs straight, with no bend and no coin toss, when the dots share a row', () => {
    // j = 0 and a step up: clamped back to row 0.
    const pts = routedPath(10, 10, 20, seq(0.5, 0, 0, 0.9, 0, 0.1))
    expect(pts).toEqual([gridPoint(5, 0, 20), gridPoint(8, 0, 20)])
  })

  it('is null when the grid leaves nowhere to go', () => {
    expect(routedPath(1, 1, 20, seq(0.5, 0.5, 0, 0.9, 0, 0.9))).toBeNull()
  })

  it('stays on the grid and turns only at right angles, whatever the numbers', () => {
    const rand = lcg(7)
    const s = gridSpacing(GRID_DENSITY)
    const { cols, rows } = gridSize(1440, 900, s)
    let made = 0
    for (let n = 0; n < 500; n++) {
      const pts = routedPath(cols, rows, s, rand)
      if (!pts) continue
      made++
      expect(pts.length === 2 || pts.length === 3).toBe(true)
      for (const [x, y] of pts) {
        expect(x).toBeGreaterThan(0)
        expect(x).toBeLessThan(1440)
        expect(y).toBeGreaterThan(0)
        expect(y).toBeLessThan(900)
      }
      for (let k = 1; k < pts.length; k++) {
        // Each leg is along one axis only.
        const dx = Math.abs(pts[k][0] - pts[k - 1][0])
        const dy = Math.abs(pts[k][1] - pts[k - 1][1])
        expect(Math.min(dx, dy)).toBeCloseTo(0, 9)
        expect(Math.max(dx, dy)).toBeGreaterThan(0)
      }
    }
    expect(made).toBeGreaterThan(400)
  })
})

describe('pathLength and pointAlong', () => {
  const bend: Pt[] = [
    [0, 0],
    [30, 0],
    [30, 40],
  ]

  it('adds up the legs', () => {
    expect(pathLength(bend)).toBe(70)
    expect(pathLength([[5, 5]])).toBe(0)
  })

  it('finds a point on the first leg, on the bend, and on the second leg', () => {
    expect(pointAlong(bend, 15)).toEqual({ x: 15, y: 0, seg: 1 })
    expect(pointAlong(bend, 30)).toEqual({ x: 30, y: 0, seg: 1 })
    expect(pointAlong(bend, 50)).toEqual({ x: 30, y: 20, seg: 2 })
  })

  it('stops at the ends', () => {
    expect(pointAlong(bend, -10)).toEqual({ x: 0, y: 0, seg: 1 })
    expect(pointAlong(bend, 70)).toEqual({ x: 30, y: 40, seg: 2 })
    expect(pointAlong(bend, 1000)).toEqual({ x: 30, y: 40, seg: 2 })
  })

  it('answers the dot itself for a path with no length', () => {
    expect(pointAlong([[5, 5], [5, 5]], 3)).toEqual({ x: 5, y: 5, seg: 1 })
  })
})

describe('spawnLink', () => {
  it('starts a moving link undrawn, with a wait, a hold and a packet', () => {
    // 200 × 200 at 20 px is a 10 × 10 grid: the route of the first test.
    const q = spawnLink(200, 200, 20, seq(0.5, 0.2, 0, 0.9, 0.5, 0.1, 0.3, 0.5, 0.5, 0.25, 0.5), false)
    expect(q).not.toBeNull()
    expect(q!.pts).toEqual([gridPoint(5, 2, 20), gridPoint(8, 2, 20), gridPoint(8, 0, 20)])
    expect(q!.len).toBe(100)
    expect(q!.grow).toBe(0)
    expect(q!.fade).toBe(1)
    expect(q!.hold).toBe(5000)
    expect(q!.wait).toBe(900)
    expect(q!.pk).toBe(0.25)
    expect(q!.pv).toBeCloseTo(0.00021, 9)
  })

  it('makes a settled link fully drawn, with no wait and no end', () => {
    const q = spawnLink(200, 200, 20, seq(0.5, 0.2, 0, 0.9, 0.5, 0.1, 0.3, 0.25, 0.5), true)
    expect(q!.grow).toBe(1)
    expect(q!.wait).toBe(0)
    expect(q!.hold).toBe(Infinity)
  })

  it('is null when the route is', () => {
    expect(spawnLink(10, 10, 20, seq(0.5, 0.5, 0, 0.9, 0, 0.9), false)).toBeNull()
  })
})

// A drawing context that writes down what it was asked to draw. jsdom
// has no canvas, and the scene needs none: it draws on whatever it is
// handed.
function recorder() {
  const calls: string[] = []
  const n = (v: number) => Number(v.toFixed(3))
  const g: GridContext = {
    fillStyle: '',
    strokeStyle: '',
    globalAlpha: 1,
    lineWidth: 1,
    lineJoin: 'miter',
    fillRect: (x, y, w, h) => void calls.push(`rect ${g.fillStyle} ${n(g.globalAlpha)} ${n(x)} ${n(y)} ${n(w)} ${n(h)}`),
    beginPath: () => void calls.push('begin'),
    moveTo: (x, y) => void calls.push(`move ${n(x)} ${n(y)}`),
    lineTo: (x, y) => void calls.push(`line ${n(x)} ${n(y)}`),
    arc: (x, y, r) => void calls.push(`arc ${n(x)} ${n(y)} ${n(r)}`),
    stroke: () => void calls.push(`stroke ${g.strokeStyle} ${n(g.globalAlpha)}`),
  }
  return { g, calls }
}

const COLORS: GridColors = { ground: 'ground', ink: 'ink', accent: 'accent' }

describe('createGridScene', () => {
  it('paints the page first, in the ground colour, and leaves the context opaque', () => {
    const { g, calls } = recorder()
    createGridScene({ random: lcg(1), still: true }).frame(g, 400, 300, COLORS, 0)
    expect(calls[0]).toBe('rect ground 1 0 0 400 300')
    expect(g.globalAlpha).toBe(1)
  })

  it('still: draws every link settled, and the same picture at any time', () => {
    const a = recorder()
    const scene = createGridScene({ random: lcg(1), still: true })
    scene.frame(a.g, 1440, 900, COLORS, 0)
    // One stroke per link, all of them present from the first frame.
    expect(a.calls.filter((c) => c.startsWith('stroke')).length).toBe(linkTarget(GRID_LINKS, 1440, 900))
    const b = recorder()
    scene.frame(b.g, 1440, 900, COLORS, 5000)
    expect(b.calls).toEqual(a.calls)
  })

  it('still: a large canvas has all its links on the first frame too', () => {
    const want = linkTarget(GRID_LINKS, 2560, 1440)
    expect(want).toBeGreaterThan(60)
    const a = recorder()
    const scene = createGridScene({ random: lcg(1), still: true })
    scene.frame(a.g, 2560, 1440, COLORS, 0)
    expect(a.calls.filter((c) => c.startsWith('stroke')).length).toBe(want)
    // A redraw (a theme change) adds nothing.
    const b = recorder()
    scene.frame(b.g, 2560, 1440, COLORS, 0)
    expect(b.calls).toEqual(a.calls)
  })

  it('still: a grid too small to route a link on draws without looping forever', () => {
    const { g, calls } = recorder()
    createGridScene({ random: lcg(1), still: true }).frame(g, 10, 10, COLORS, 0)
    expect(calls.filter((c) => c.startsWith('stroke')).length).toBe(0)
  })

  it('still: ignores the pointer and clicks', () => {
    const a = recorder()
    const scene = createGridScene({ random: lcg(1), still: true })
    scene.frame(a.g, 400, 300, COLORS, 0)
    scene.pointer(200, 150)
    scene.pulse(200, 150)
    const b = recorder()
    scene.frame(b.g, 400, 300, COLORS, 16)
    expect(b.calls).toEqual(a.calls)
    expect(b.calls.some((c) => c.includes('accent'))).toBe(false)
  })

  it('moving: links wait before they draw in, and all are on screen once the longest wait is over', () => {
    const scene = createGridScene({ random: lcg(3), still: false })
    const first = recorder()
    scene.frame(first.g, 1440, 900, COLORS, 0)
    // No time has passed: every link is still waiting.
    expect(first.calls.filter((c) => c.startsWith('stroke')).length).toBe(0)
    let last = first
    for (let t = 16; t <= 4000; t += 16) {
      last = recorder()
      scene.frame(last.g, 1440, 900, COLORS, t)
    }
    // Past the longest wait (1.8 s) every link is on screen.
    expect(last.calls.filter((c) => c.startsWith('stroke')).length).toBe(40)
    // 250 recorded frames: about 4 s on a loaded two-core runner, so
    // the default 5 s limit is too close.
  }, 30_000)

  it('moving: dots near the pointer swell and take the accent colour', () => {
    const scene = createGridScene({ random: lcg(3), still: false })
    scene.pointer(200, 150)
    const { g, calls } = recorder()
    scene.frame(g, 400, 300, COLORS, 0)
    const dots = calls.filter((c) => c.startsWith('rect') && !c.startsWith('rect ground'))
    const hot = dots.filter((c) => c.startsWith('rect accent'))
    expect(hot.length).toBeGreaterThan(0)
    // A resting dot is 1.8 px across; a hot one is wider.
    const width = (c: string) => Number(c.split(' ')[5])
    expect(Math.max(...hot.map(width))).toBeGreaterThan(1.8 * 2)
    scene.pointerLeft()
    // Same instant: no link has started, so anything in the accent
    // colour would be a dot.
    const after = recorder()
    scene.frame(after.g, 400, 300, COLORS, 0)
    expect(after.calls.filter((c) => c.startsWith('rect accent')).length).toBe(0)
  })

  it('moving: a click sends out a ring that grows and then is gone', () => {
    const scene = createGridScene({ random: lcg(3), still: false })
    scene.pulse(100, 100)
    const radii: number[] = []
    let rings = 0
    for (let t = 0; t <= 3000; t += 16) {
      const { g, calls } = recorder()
      scene.frame(g, 400, 300, COLORS, t)
      const arcs = calls.filter((c) => c.startsWith('arc 100 100'))
      rings = arcs.length
      if (arcs.length) radii.push(Number(arcs[0].split(' ')[3]))
    }
    expect(radii.length).toBeGreaterThan(10)
    for (let k = 1; k < radii.length; k++) expect(radii[k]).toBeGreaterThan(radii[k - 1])
    expect(rings).toBe(0)
  })

  it('starts over on a new grid when the canvas is resized', () => {
    const scene = createGridScene({ random: lcg(1), still: true })
    const a = recorder()
    scene.frame(a.g, 1440, 900, COLORS, 0)
    const b = recorder()
    scene.frame(b.g, 720, 900, COLORS, 0)
    expect(b.calls.filter((c) => c.startsWith('stroke')).length).toBe(linkTarget(GRID_LINKS, 720, 900))
    // Nothing is drawn outside the smaller canvas.
    for (const c of b.calls) {
      if (!c.startsWith('move') && !c.startsWith('line')) continue
      expect(Number(c.split(' ')[1])).toBeLessThan(720)
    }
  })

  it('draws nothing on a canvas with no size', () => {
    const { g, calls } = recorder()
    createGridScene({ random: lcg(1), still: true }).frame(g, 0, 300, COLORS, 0)
    expect(calls).toEqual([])
  })
})
