import { Brand } from './Brand'

// NotFound is what any other path shows. The web server answers such a
// path 404 with the app's page as the body; rendering the dashboard
// there would make every address look valid.
export function NotFound({ pathname }: { pathname: string }) {
  return (
    <div
      className="min-h-screen bg-ink text-text flex flex-col items-center justify-center gap-5 px-6 text-center"
      data-testid="not-found"
    >
      <Brand />
      <h1 className="font-mono text-[13px] tracking-[0.1em] uppercase text-dim">No such page</h1>
      <p className="font-mono text-[12px] text-faint break-all max-w-[560px]" data-testid="not-found-path">
        {pathname}
      </p>
      <a
        href="/"
        className="font-mono text-[12px] px-3 py-1.5 border border-accent text-accent hover:bg-accent hover:text-ink"
        data-testid="not-found-home"
      >
        go to FlowScope
      </a>
    </div>
  )
}
