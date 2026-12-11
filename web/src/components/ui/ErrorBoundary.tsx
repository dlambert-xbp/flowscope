import { Component, type ReactNode } from 'react'

// ErrorBoundary contains a render crash to the subtree it wraps.
// Without one, React 19 unmounts the whole root on an uncaught render
// error and the operator is left with a blank page. React still logs
// the caught error, with its component stack, to the browser console.
//
// The boundary clears itself whenever resetKey changes (App passes the
// active tab), so leaving a broken view and coming back is always a
// fresh attempt. Only render-time errors land here: failed fetches and
// event handlers never unmount the tree and report through their own
// error UI.
type Props = {
  resetKey?: unknown
  fallback: (error: Error, retry: () => void) => ReactNode
  children: ReactNode
}

type State = { error: Error | null }

export class ErrorBoundary extends Component<Props, State> {
  state: State = { error: null }

  static getDerivedStateFromError(error: unknown): State {
    return { error: error instanceof Error ? error : new Error(String(error)) }
  }

  componentDidUpdate(prev: Props) {
    if (this.state.error && !Object.is(prev.resetKey, this.props.resetKey)) {
      this.setState({ error: null })
    }
  }

  private retry = () => this.setState({ error: null })

  render() {
    const { error } = this.state
    return error ? this.props.fallback(error, this.retry) : this.props.children
  }
}

const ACTION =
  'mt-3 font-mono text-[11px] uppercase tracking-[0.06em] px-3 py-1 border border-accent text-accent hover:bg-accent-wash'

// ViewCrashed is the fallback for one tab: which view broke and why,
// with the rest of the shell (tabs, status strip) still usable.
export function ViewCrashed({
  what,
  error,
  onRetry,
}: {
  what: string
  error: Error
  onRetry: () => void
}) {
  return (
    <div role="alert" data-testid="view-crashed" className="m-6 max-w-[78ch] border border-line bg-surface p-4">
      <div className="text-[10.5px] uppercase tracking-[0.1em] font-semibold text-crit">
        {what} stopped rendering
      </div>
      <p className="mt-2 text-[14px] text-text leading-[1.5]">
        This view hit an unexpected error. The other tabs still work. Retry fetches its data
        again and redraws it; the browser console has the details.
      </p>
      <pre className="mt-2 font-mono text-[11px] text-dim whitespace-pre-wrap break-words">
        {error.message}
      </pre>
      <button type="button" onClick={onRetry} className={ACTION}>
        Retry
      </button>
    </div>
  )
}

// AppCrashed is the last-resort fallback when the shell itself (status
// strip, tab bar) fails to render.
export function AppCrashed({ error }: { error: Error }) {
  return (
    <div role="alert" className="h-screen grid place-items-center bg-ink text-text p-6">
      <div className="max-w-[78ch]">
        <div className="text-[10.5px] uppercase tracking-[0.1em] font-semibold text-crit">
          FlowScope stopped rendering
        </div>
        <p className="mt-2 text-[14px] leading-[1.5]">
          The page hit an unexpected error. Reloading usually clears it; the browser console has
          the details.
        </p>
        <pre className="mt-2 font-mono text-[11px] text-dim whitespace-pre-wrap break-words">
          {error.message}
        </pre>
        <button type="button" onClick={() => window.location.reload()} className={ACTION}>
          Reload
        </button>
      </div>
    </div>
  )
}
