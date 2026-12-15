// isAppPath reports whether a URL path is the app's own. FlowScope has
// one page, at "/": tabs, devices and filters are query parameters.
export function isAppPath(pathname: string): boolean {
  return pathname === '/' || pathname === '' || pathname === '/index.html'
}
