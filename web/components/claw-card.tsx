"use client"

import { cn } from "@/lib/utils"
import type { Claw } from "@/lib/types"
import { Pin, Bot } from "lucide-react"
import { sidebarItemClass } from "@/components/app-shell"
import { BootstrapProgress } from "@/components/bootstrap-progress"
import { ClawTitle } from "@/components/claw-title"
import { LLMLimitChipRow, nonPausingLLMLimits } from "@/components/llm-limit-chip"
import { ModelFallbackChip } from "@/components/model-fallback-chip"
import { ModelSwitchList } from "@/components/model-switch-list"
import { useNowMinuteTick } from "@/hooks/use-now"
import { memo } from "react"

interface ClawCardProps {
  claw: Claw
  isSelected: boolean
  onClick: () => void
  onTogglePin: (e: React.MouseEvent) => void
  showPinButton?: boolean
  /** One-line "what it is running right now" — shown under the name when set. */
  activityLine?: string
  /** One-line subagent summary; omitted entirely when it cannot be trusted. */
  subagentLine?: string
  stateChip?: React.ReactNode
}

function UnreadBadge({ count }: { count: number }) {
  if (count === 0) return null

  return (
    <span className="flex items-center justify-center min-w-5 h-5 px-1.5 text-xs font-medium bg-blue-600 text-white rounded-full">
      {count > 99 ? "99+" : count}
    </span>
  )
}

/* Freshness for the status line: uptime while the agent is up, else how long
   since the hub last saw it. */
function rowAge(claw: Claw, now: number) {
  if ((claw.status === "connected" || claw.isStreaming) && claw.uptime > 0) {
    const minutes = Math.floor(claw.uptime / 60)
    if (minutes < 60) return `${minutes}m`
    return `${Math.floor(minutes / 60)}h ${String(minutes % 60).padStart(2, "0")}m`
  }
  if (!claw.last_seen) return undefined
  const ms = now - new Date(claw.last_seen).getTime()
  if (Number.isNaN(ms) || ms < 0) return undefined
  const minutes = Math.floor(ms / 60_000)
  if (minutes < 1) return "now"
  if (minutes < 60) return `${minutes}m ago`
  const hours = Math.floor(minutes / 60)
  if (hours < 24) return `${hours}h ago`
  return `${Math.floor(hours / 24)}d ago`
}

/* The Factory sidebar row: name, unread pill, hover-only pin; then one status
   line (state chip + detail + age). State-specific rows (provider limit,
   subagents, bootstrap) follow only when they apply. Renaming, tag editing
   and the color picker live in the board card's Agent details sheet. */
export const ClawCard = memo(function ClawCard({ claw, isSelected, onClick, onTogglePin, showPinButton = true, activityLine, subagentLine, stateChip }: ClawCardProps) {
  const now = useNowMinuteTick(Boolean(claw.last_seen))
  const hasUnread = claw.unreadCount > 0
  const nonPausingLimits = nonPausingLLMLimits(claw.limited_providers)
  const detail = activityLine || claw.template
  const age = rowAge(claw, now)

  return (
    <div
      role="button"
      tabIndex={0}
      onClick={onClick}
      onKeyDown={(e) => {
        if (e.target !== e.currentTarget) return
        if (e.key === "Enter" || e.key === " ") {
          e.preventDefault()
          onClick()
        }
      }}
      className={cn(
        sidebarItemClass(isSelected),
        "group relative",
        // Only offline rows dim — provisioning and error need eyes.
        claw.status === "offline" && "opacity-75",
        hasUnread && !isSelected && "bg-blue-950/30 text-foreground"
      )}
    >
      <div className="flex items-center gap-2">
        <span className="min-w-0 flex-1">
          <ClawTitle
            name={claw.name}
            githubIssueId={claw.githubIssueId}
            githubIssueUrl={claw.githubIssueUrl}
          />
        </span>
        <UnreadBadge count={claw.unreadCount} />
        {showPinButton && (
          <button
            onClick={onTogglePin}
            className={cn(
              "-my-1 p-1 rounded hover:bg-background/50 transition-opacity",
              claw.pinned ? "opacity-100" : "opacity-0 group-hover:opacity-100"
            )}
            title={claw.pinned ? "Unpin" : "Pin"}
          >
            <Pin
              className={cn(
                "size-3.5",
                claw.pinned ? "text-foreground fill-foreground" : "text-muted-foreground"
              )}
            />
          </button>
        )}
      </div>
      {/* Status line, one baseline row like the kit AgentRow: STATE chip, a
          detail that is never empty (live activity, else the template), and
          the age on the right edge. */}
      <div className="flex min-w-0 items-baseline gap-1.5 font-normal">
        {stateChip}
        {detail && (
          <span
            className={cn("min-w-0 flex-1 truncate text-[11px] leading-4", claw.status === "error" ? "text-[var(--text-error)]" : "text-muted-foreground")}
            title={detail}
          >
            {detail}
          </span>
        )}
        {age && <span className="ml-auto shrink-0 font-mono text-[10px] text-muted-foreground">{age}</span>}
      </div>
      {/* The provider block gets its own row rather than sharing the status
          line: a capped agent still reads "connected" everywhere else, so this
          is the only thing on the row that explains the silence. */}
      <LLMLimitChipRow limitedUntil={claw.llm_limited_until} limits={nonPausingLimits} className="font-normal" />
      {claw.current_model && (
        <div className="flex min-w-0 font-normal">
          <span className="min-w-0 truncate font-mono text-[10.5px] leading-4 text-muted-foreground" title={`Model: ${claw.current_model}`}>
            {claw.current_model}
          </span>
        </div>
      )}
      {claw.model_fallback && (
        <div className="flex min-w-0 font-normal">
          <ModelFallbackChip fallback={claw.model_fallback} className="max-w-full" />
        </div>
      )}
      {claw.model_switches && claw.model_switches.length > 0 && (
        <div className="flex min-w-0 font-normal">
          <ModelSwitchList switches={claw.model_switches} className="max-w-full" />
        </div>
      )}
      {subagentLine && (
        <div className="flex min-w-0 items-center gap-1 font-normal">
          <Bot className="size-3 shrink-0 text-muted-foreground" />
          <span className="min-w-0 truncate font-mono text-[10.5px] leading-4 text-muted-foreground" title={subagentLine}>
            {subagentLine}
          </span>
        </div>
      )}
      <div className="min-w-0 overflow-hidden font-normal empty:hidden">
        <BootstrapProgress claw={claw} variant="sidebar" />
      </div>
    </div>
  )
})
