/// <reference types="vitest/config" />
import { defineConfig } from 'vite'
import react from '@vitejs/plugin-react'
import tailwindcss from '@tailwindcss/vite'

// Vite dev server config. /api and /healthz and /metrics are proxied
// to the Go api service so the React app can call them as same-origin.
// In production the React build is served by the api binary directly
// (replacing the placeholder live HTML), so this proxy only matters
// during dev (`npm run dev`).
export default defineConfig({
  plugins: [react(), tailwindcss()],
  server: {
    host: '0.0.0.0',
    port: 5173,
    proxy: {
      // The live stream is a WebSocket. Listed before '/api', which
      // would otherwise match it first. changeOrigin stays off so the
      // api sees the Host the browser used: it refuses a handshake
      // whose Origin names another host.
      '/api/stream': { target: 'http://api:8080', ws: true, changeOrigin: false },
      '/api':     { target: 'http://api:8080', changeOrigin: true },
      '/healthz': { target: 'http://api:8080', changeOrigin: true },
      '/healthcheck': { target: 'http://api:8080', changeOrigin: true },
      '/metrics': { target: 'http://api:8080', changeOrigin: true },
    },
  },
  build: {
    outDir: 'dist',
    sourcemap: true,
  },
  // Vitest (`npm run test`). Only src/**/*.test.{ts,tsx} are unit tests:
  // the Playwright specs in playwright/ are run by `npm run e2e`. Tests
  // run in Node; one that needs a DOM opts in with a
  // `// @vitest-environment jsdom` comment at the top of the file.
  test: {
    include: ['src/**/*.test.{ts,tsx}'],
    environment: 'node',
  },
})
