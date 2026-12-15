import { useEffect, useRef } from 'react'
import { useTheme } from '../../theme'
import { createGridScene, type GridColors } from './gridLinks'

// readGridColors takes the scene's colours from the theme tokens in
// index.css, the way the charts read theirs (TimeseriesChart
// readPlotColors), so the background follows the theme the rest of the
// app is in. The fallbacks are the dark theme's values.
function readGridColors(): GridColors {
  const cs = getComputedStyle(document.documentElement)
  const v = (name: string) => cs.getPropertyValue(name).trim()
  return {
    ground: v('--color-ink') || '#0c0d0e',
    ink: v('--color-text') || '#e8e6e0',
    accent: v('--color-accent') || '#ff5b1f',
  }
}

// GridLinks is the sign-in page's animated background. It is
// decoration: hidden from assistive technology, and it takes no
// pointer events, so it can never be in the way of the card above it.
//
// It runs only while it is mounted (the sign-in page is showing) and
// the page is visible. With prefers-reduced-motion it draws one still
// picture, with the links settled, and redraws it only when the canvas
// changes size or the theme changes.
export function GridLinks() {
  const ref = useRef<HTMLCanvasElement>(null)
  const { resolved } = useTheme()
  const colors = useRef<GridColors | null>(null)
  // Set by the effect below; lets a theme change redraw a still picture.
  const redraw = useRef<(() => void) | null>(null)

  useEffect(() => {
    const cv = ref.current
    const g = cv?.getContext('2d')
    if (!cv || !g) return
    const still = window.matchMedia('(prefers-reduced-motion: reduce)').matches
    const scene = createGridScene({ random: Math.random, still })

    const draw = (t: number) => {
      const w = cv.clientWidth
      const h = cv.clientHeight
      if (!w || !h) return
      // Sharp on a high-density screen, but never more than 2× the
      // pixels: past that the cost grows and the picture does not.
      const dpr = Math.min(window.devicePixelRatio || 1, 2)
      const bw = Math.round(w * dpr)
      const bh = Math.round(h * dpr)
      if (cv.width !== bw || cv.height !== bh) {
        cv.width = bw
        cv.height = bh
      }
      g.setTransform(dpr, 0, 0, dpr, 0, 0)
      colors.current ??= readGridColors()
      scene.frame(g, w, h, colors.current, t)
    }

    if (still) {
      const once = () => draw(0)
      once()
      redraw.current = once
      // The canvas can change size without the window doing so (the
      // card grows and the page with it, a scrollbar appears), so it
      // is the canvas that is watched. draw() leaves the backing store
      // alone when the size has not changed.
      const ro = typeof ResizeObserver === 'undefined' ? null : new ResizeObserver(once)
      ro?.observe(cv)
      window.addEventListener('resize', once)
      return () => {
        redraw.current = null
        ro?.disconnect()
        window.removeEventListener('resize', once)
      }
    }

    let raf = 0
    const tick = (t: number) => {
      draw(t)
      raf = requestAnimationFrame(tick)
    }
    const stop = () => {
      if (raf) cancelAnimationFrame(raf)
      raf = 0
    }
    const start = () => {
      if (!raf && !document.hidden) raf = requestAnimationFrame(tick)
    }
    const onVisibility = () => (document.hidden ? stop() : start())
    const at = (e: MouseEvent): [number, number] => {
      const r = cv.getBoundingClientRect()
      return [e.clientX - r.left, e.clientY - r.top]
    }
    const onMove = (e: MouseEvent) => scene.pointer(...at(e))
    const onDown = (e: MouseEvent) => scene.pulse(...at(e))
    const onLeave = () => scene.pointerLeft()

    // The canvas takes no pointer events itself, so the pointer is
    // followed on the window: over the card as well as around it.
    window.addEventListener('mousemove', onMove)
    window.addEventListener('mousedown', onDown)
    document.documentElement.addEventListener('mouseleave', onLeave)
    document.addEventListener('visibilitychange', onVisibility)
    start()
    return () => {
      stop()
      window.removeEventListener('mousemove', onMove)
      window.removeEventListener('mousedown', onDown)
      document.documentElement.removeEventListener('mouseleave', onLeave)
      document.removeEventListener('visibilitychange', onVisibility)
    }
  }, [])

  // The theme changed (or this is the first render): read the tokens
  // again. A moving picture picks them up on its next frame.
  useEffect(() => {
    colors.current = readGridColors()
    redraw.current?.()
  }, [resolved])

  return (
    <canvas
      ref={ref}
      aria-hidden="true"
      data-testid="signin-background"
      className="absolute inset-0 block h-full w-full pointer-events-none"
    />
  )
}
