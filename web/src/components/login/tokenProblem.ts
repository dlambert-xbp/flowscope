// What the sign-in page's token form says when a token is not taken.

import type { AuthCheck } from '../../api'

// Why a token was not taken. The three read differently on screen and
// carry different data-kind values: 'rejected' is the api's "no",
// 'unreachable' and 'failed' are "the api never judged the token".
// 'unstored': the api said yes, and this browser would not keep the
// token.
export type TokenProblemKind = 'empty' | 'rejected' | 'unreachable' | 'failed' | 'unstored'

export type TokenProblem = { kind: TokenProblemKind; message: string }

// tokenProblem turns the api's answer to a token check into what the
// form says about it; null means the token gets in.
export function tokenProblem(check: AuthCheck): TokenProblem | null {
  switch (check.kind) {
    case 'ok':
      return null
    case 'unauthorized':
      return { kind: 'rejected', message: 'That token was not accepted. Check it and try again.' }
    case 'error':
      return check.status === undefined
        ? {
            kind: 'unreachable',
            message: 'Could not reach FlowScope, so the token was not checked. Check your connection and try again.',
          }
        : {
            kind: 'failed',
            message: `FlowScope answered with an error (${check.status}), so the token was not checked. Try again shortly.`,
          }
  }
}

export const EMPTY_TOKEN: TokenProblem = { kind: 'empty', message: 'Paste a token first.' }

// The token is right, but every request reads it back from this
// browser's storage, and the write failed.
export const UNSTORED_TOKEN: TokenProblem = {
  kind: 'unstored',
  message:
    'The token is correct, but this browser would not store it, so you are not signed in. Allow site storage for FlowScope (or free some up) and try again.',
}
