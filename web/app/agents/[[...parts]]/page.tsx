import { HomeShell } from "@/components/home-shell"
import { AGENT_PLACEHOLDER } from "@/lib/agent-route"

/**
 * One route per agent: /agents/{id}.
 *
 * Agent ids only exist at runtime, so the static export cannot pre-generate
 * them. It emits a single "_agent" placeholder page instead, and the hub
 * serves that file for every /agents/{id} request (see serveWebUI). HomeShell
 * reads the real id from the pathname, so the placeholder hydrates into the
 * right agent.
 */
export function generateStaticParams() {
  return [{ parts: [] }, { parts: [AGENT_PLACEHOLDER] }]
}

export default function AgentPage() {
  return <HomeShell />
}
