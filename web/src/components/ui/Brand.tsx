// Brand is the product mark and name, as the header shows them: the
// header (App.tsx Bar) and the sign-in page both render this, so the
// name is written once.
export function Brand({ testid }: { testid?: string }) {
  return (
    <span className="flex items-center gap-3">
      <span aria-hidden="true" className="relative w-4 h-4 border-[1.5px] border-accent">
        <span className="absolute inset-[3px] bg-accent" />
      </span>
      <span className="font-semibold tracking-tight text-[14px]" data-testid={testid}>
        FlowScope
        <span className="text-accent">.</span>
      </span>
    </span>
  )
}
