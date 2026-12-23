// One route per agent: /agents/{id}. Agent ids only exist at runtime, so the
// static export emits a single placeholder page and the hub serves it for
// every /agents/{id} request (see serveWebUI in pkg/hub/server.go).

/** Static-export sentinel standing in for a real agent id. */
export const AGENT_PLACEHOLDER = "_agent"

export function agentPath(id: string): string {
  return `/agents/${encodeURIComponent(id)}/`
}

export function agentIdFromPath(pathname: string): string | null {
  const id = pathname.match(/^\/agents\/([^/]+)/)?.[1]
  return id && id !== AGENT_PLACEHOLDER ? decodeURIComponent(id) : null
}
