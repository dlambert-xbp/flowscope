import { useQueryClient } from '@tanstack/react-query'
import { useEffect, useState, useSyncExternalStore, type FormEvent } from 'react'
import { api, setSettingsAuthToken } from '../../api'
import { signedIn } from '../../authSession'
import { getConfig, onConfigChange } from '../../config'
import { authRefusal, withoutAuthError } from '../../lib/authError'
import { stashReturnPath } from '../../lib/loginReturn'
import { Brand } from '../ui/Brand'
import { GridLinks } from './GridLinks'
import { EMPTY_TOKEN, UNSTORED_TOKEN, tokenProblem, type TokenProblem } from './tokenProblem'

const LABEL = 'font-mono text-[11px] uppercase tracking-[0.1em]'
const FOCUS = 'focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-accent'
const GHOST = `h-11 border border-line bg-transparent text-dim text-[13px] font-medium hover:text-text hover:border-faint disabled:opacity-60 disabled:cursor-not-allowed ${FOCUS}`

// SignIn is the page an operator sees in place of the app when the api
// wants a credential this browser does not have. ended: they had a
// working session and it stopped working.
//
// Two ways in. SSO, offered only when the api says OIDC sign-in is on,
// goes to the api's /auth/login. A token is checked against the api
// first and stored only if it gets in — the same place Settings → Auth
// & tokens stores one — and the app then appears without a reload, at
// the address still in the address bar.
export function SignIn({ ended }: { ended: boolean }) {
  const qc = useQueryClient()
  // A config that arrives late (the request at boot failed) may bring
  // the SSO button with it.
  const sso = useSyncExternalStore(onConfigChange, getConfig).oidc_enabled
  // With no SSO to offer, the token form is the page. Decided when the
  // page appears and after that only by the operator: SSO turning up
  // late adds its button above a form that is already open, and never
  // takes the form away from someone typing in it.
  const [showToken, setShowToken] = useState(!sso)
  const formOpen = showToken || !sso
  // Back was pressed: the button that replaces the form takes the
  // focus the Back button had.
  const [cameBack, setCameBack] = useState(false)
  const [token, setToken] = useState('')
  const [checking, setChecking] = useState(false)
  const [leaving, setLeaving] = useState(false)
  const [problem, setProblem] = useState<TokenProblem | null>(null)
  // The api refused an SSO sign-in and sent the browser back here with
  // the reason in the address. Read once; the address is then cleaned
  // so a reload, or the app that follows a sign-in, does not carry it.
  const [refusal] = useState(() => authRefusal(window.location.search))
  useEffect(() => {
    const search = withoutAuthError(window.location.search)
    if (search === window.location.search) return
    window.history.replaceState(window.history.state, '', window.location.pathname + search + window.location.hash)
  }, [])
  // Read once: whether the picture behind the card moves.
  const [moving] = useState(() => !window.matchMedia('(prefers-reduced-motion: reduce)').matches)

  // The browser can bring this same page back, state and all, when the
  // operator presses Back at the identity provider: SSO must be
  // offered again, not left saying it is on its way.
  useEffect(() => {
    const onShow = (e: PageTransitionEvent) => {
      if (e.persisted) setLeaving(false)
    }
    window.addEventListener('pageshow', onShow)
    return () => window.removeEventListener('pageshow', onShow)
  }, [])

  const startSSO = () => {
    // Render on state change: the button says so before the browser
    // starts to leave.
    setLeaving(true)
    stashReturnPath()
    window.location.assign('/auth/login')
  }

  const submit = async (e: FormEvent) => {
    e.preventDefault()
    if (checking) return
    const t = token.trim()
    if (!t) {
      setProblem(EMPTY_TOKEN)
      return
    }
    setChecking(true)
    setProblem(null)
    const p = tokenProblem(await api.verifyToken(t))
    if (p) {
      setChecking(false)
      setProblem(p)
      return
    }
    // Every request reads the token back from storage: one that was
    // not stored signs nobody in.
    if (!setSettingsAuthToken(t)) {
      setChecking(false)
      setProblem(UNSTORED_TOKEN)
      return
    }
    // Nothing fetched before now was fetched with this credential.
    qc.clear()
    signedIn()
  }

  // The page is at least the window's height and grows with the card
  // (a short window, the token form open); the document scrolls, and
  // the background, which fills this element, grows with it.
  return (
    <div
      className="relative flex min-h-screen flex-col overflow-hidden bg-ink text-text font-sans"
      data-testid="signin-page"
    >
      <GridLinks />
      <header className="relative flex flex-wrap items-center justify-between gap-3 px-7 py-5">
        <Brand testid="signin-brand" />
        <span className={`${LABEL} text-faint`}>Network observability</span>
      </header>
      <main className="relative flex flex-auto items-center justify-center px-5 pt-6 pb-12">
        <div className="flex w-full max-w-[400px] flex-col gap-5 border border-line bg-surface/85 px-8 pt-9 pb-7 backdrop-blur-[6px]">
          <div className="flex flex-col gap-2">
            <span className={`${LABEL} text-accent`}>Sign in</span>
            <h1 className="m-0 text-[28px] font-semibold leading-[1.15] tracking-[-0.02em]">
              See where the traffic is going.
            </h1>
            <p className="m-0 text-[14px] leading-normal text-dim">
              Flows, devices and alerts for your network, in one place.
            </p>
          </div>

          {ended && (
            <p
              role="status"
              className="m-0 border border-warn bg-warn-wash px-3 py-2 text-[13px] leading-normal text-text"
              data-testid="signin-session-ended"
            >
              Your session ended. Sign in again to carry on where you were.
            </p>
          )}

          {refusal && (
            <p
              role="alert"
              data-reason={refusal.reason}
              className="m-0 border border-crit bg-crit-wash px-3 py-2 text-[13px] leading-normal text-text"
              data-testid="signin-sso-refused"
            >
              {refusal.message}
            </p>
          )}

          {sso && (
            <>
              <button
                type="button"
                onClick={startSSO}
                disabled={leaving}
                className={`h-[46px] border-0 bg-accent text-ink text-[14px] font-semibold hover:brightness-110 disabled:cursor-progress disabled:opacity-70 ${FOCUS}`}
                data-testid="signin-sso"
              >
                {leaving ? 'Opening your sign-in page…' : 'Sign in with SSO'}
              </button>
              <div aria-hidden="true" className="flex items-center gap-3 font-mono text-[11px] text-faint">
                <span className="h-px flex-1 bg-line" />
                or
                <span className="h-px flex-1 bg-line" />
              </div>
            </>
          )}

          {!formOpen && (
            <button
              type="button"
              onClick={() => setShowToken(true)}
              autoFocus={cameBack}
              className={GHOST}
              data-testid="signin-use-token"
            >
              Use an API token
            </button>
          )}

          {formOpen && (
            <form onSubmit={submit} noValidate className="flex flex-col gap-2.5" data-testid="signin-token-form">
              <label htmlFor="signin-token" className={`${LABEL} tracking-[0.08em] text-dim`}>
                API token
              </label>
              <input
                id="signin-token"
                type="password"
                autoComplete="off"
                spellCheck={false}
                autoFocus
                placeholder="Paste your token"
                value={token}
                onChange={(e) => {
                  setToken(e.target.value)
                  setProblem(null)
                }}
                aria-invalid={problem ? true : undefined}
                aria-describedby={problem ? 'signin-token-error' : undefined}
                className={`h-11 border border-line bg-ink px-3 font-mono text-[13px] text-text placeholder:text-faint ${FOCUS}`}
                data-testid="signin-token-input"
              />
              {problem && (
                <p
                  id="signin-token-error"
                  role="alert"
                  data-kind={problem.kind}
                  className="m-0 text-[12.5px] leading-normal text-crit"
                  data-testid="signin-token-error"
                >
                  {problem.message}
                </p>
              )}
              <div className="flex gap-2.5">
                {sso && (
                  <button
                    type="button"
                    onClick={() => {
                      setShowToken(false)
                      setCameBack(true)
                      setProblem(null)
                    }}
                    disabled={checking}
                    className={`${GHOST} flex-none px-4`}
                    data-testid="signin-token-back"
                  >
                    Back
                  </button>
                )}
                <button
                  type="submit"
                  disabled={checking}
                  aria-busy={checking}
                  className={`h-11 flex-auto border border-accent bg-transparent text-accent text-[13px] font-semibold hover:bg-accent-wash disabled:cursor-progress disabled:opacity-70 ${FOCUS}`}
                  data-testid="signin-token-submit"
                >
                  {checking ? 'Checking token…' : 'Continue with token'}
                </button>
              </div>
            </form>
          )}

          <p className="m-0 text-[12px] leading-normal text-faint">
            No access yet? Ask your FlowScope administrator for a token{sso ? ' or an SSO account' : ''}.
          </p>
        </div>
      </main>
      <footer className="relative flex flex-wrap items-center justify-between gap-2 px-7 py-4 font-mono text-[11px] text-faint">
        <span>Flow data never leaves your tenant.</span>
        {moving && <span>Move the pointer · click to send a pulse</span>}
      </footer>
    </div>
  )
}
