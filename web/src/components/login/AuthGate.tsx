import type { ReactNode } from 'react'
import { useAuthScreen } from '../../authSession'
import { SignIn } from './SignIn'

// AuthGate shows the app, or the sign-in page in its place when the
// api wants a credential this browser does not have (authSession.ts
// decides which). The app is not mounted behind the sign-in page: none
// of its requests are made until someone has signed in, and when they
// have, it mounts at whatever address is in the address bar — the one
// the operator asked for.
export function AuthGate({ children }: { children: ReactNode }) {
  const screen = useAuthScreen()
  if (screen === 'app') return <>{children}</>
  return <SignIn ended={screen === 'session-ended'} />
}
