"use client"

import { useRef, useState } from "react"
import { CircleSlash } from "lucide-react"
import { HoverCard, HoverCardContent, HoverCardTrigger } from "@/components/ui/hover-card"
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip"
import type { ClawLimitedProvider } from "@/lib/types"
import { cn } from "@/lib/utils"

/**
 * "This agent is not silent because it is stuck — its model provider is out of
 * allowance, and it comes back at a time we already know."
 *
 * The fleet badge answers "is something wrong somewhere". This answers the
 * question an operator actually arrives with, looking at one quiet agent, and
 * it has to be answerable without opening the chat: during the 2026-08-31
 * block every surface said "connected" while nothing could run.
 */
/**
 * Deadlines render in the reader's own timezone. The question the chip answers
 * is "do I wait, or do I go raise the cap", and nobody answers that in UTC
 * without doing arithmetic first.
 *
 * The zone name is always shown, and the UTC instant stays one hover away (see
 * formatLLMLimitDeadlineUTC): the provider's console and the hub's logs both
 * speak UTC, so an operator reconciling the three still can.
 *
 * These chips only ever render for a claw fetched at runtime, so the static
 * export never prerenders one — no server/client timezone mismatch to guard.
 */
export function formatLLMLimitDeadline(iso: string): string {
  const at = new Date(iso)
  if (Number.isNaN(at.getTime())) return "an unknown time"
  return new Intl.DateTimeFormat(undefined, {
    year: "numeric",
    month: "short",
    day: "numeric",
    hour: "2-digit",
    minute: "2-digit",
    hour12: false,
    timeZoneName: "short",
  }).format(at)
}

/** The same instant as the provider and the hub logs state it. */
export function formatLLMLimitDeadlineUTC(iso: string): string {
  const at = new Date(iso)
  if (Number.isNaN(at.getTime())) return "an unknown time"
  return `${at.toISOString().slice(0, 10)} ${at.toISOString().slice(11, 16)} UTC`
}

/**
 * The sidebar row is ~170px wide, where the full deadline truncates to
 * uselessness — a cut-off date is worse than no time at all. Compact drops the
 * year and the zone name, which are the two parts a reader looking at their own
 * clock does not need, and leaves them to the tooltip.
 */
function shortDeadline(iso: string): string {
  const at = new Date(iso)
  if (Number.isNaN(at.getTime())) return "an unknown time"
  return new Intl.DateTimeFormat(undefined, {
    month: "short",
    day: "numeric",
    hour: "2-digit",
    minute: "2-digit",
    hour12: false,
    // The zone survives the shortening. Dropping the year saves room; dropping
    // the zone would leave a bare time that a reader in another timezone — or
    // comparing against the provider console, which speaks UTC — reads wrong.
    timeZoneName: "short",
  }).format(at)
}

interface LLMLimitChipProps {
  /** ISO instant when access returns; omit or pass undefined when not limited. */
  limitedUntil?: string
  className?: string
  /**
   * Compact drops the word "Paused" and shortens the date. Use it wherever a
   * PAUSED state chip already stands next to it — the sidebar row, the
   * conversation header — so the surface does not say "paused" twice. The full
   * form carries the word itself, for surfaces with no state chip at all,
   * where the chip alone has to answer "why is nothing happening".
   */
  compact?: boolean
}

export function LLMLimitChip({ limitedUntil, className, compact = false }: LLMLimitChipProps) {
  if (!limitedUntil) return null
  const deadline = formatLLMLimitDeadline(limitedUntil)
  const label = compact
    ? `API limit · ${shortDeadline(limitedUntil)}`
    : `Paused · no API allowance until ${deadline}`

  return (
    <Tooltip>
      <TooltipTrigger asChild>
        <span
          aria-label={`Agent paused: no model provider allowance until ${deadline}`}
          className={cn(
            "inline-flex h-6 max-w-full items-center gap-1.5 whitespace-nowrap rounded-md border border-amber-500/40 bg-amber-500/10 px-2 text-[11px] font-medium text-amber-500",
            className
          )}
        >
          <CircleSlash className="size-3 shrink-0" />
          <span className="truncate">{label}</span>
        </span>
      </TooltipTrigger>
      <TooltipContent side="bottom" className="max-w-72 text-left">
        This agent is stopped: its model provider reports no allowance left, so
        turns are not reaching it. Nothing is broken — the hub resumes it
        automatically at {deadline} ({formatLLMLimitDeadlineUTC(limitedUntil)}),
        and raising the account limit resumes it sooner. Messages you send are
        queued until then.
      </TooltipContent>
    </Tooltip>
  )
}

// Provider ids come from the hub (types.StageModelProviders); unknown ids are
// shown as sent.
const providerLabels = new Map([
  ["anthropic", "Anthropic"],
  ["openai", "OpenAI"],
  ["fireworks", "Fireworks"],
  ["ollama", "Ollama"],
  ["grok", "Grok"],
])

/**
 * The limits that do not pause the claw: a provider the claw holds whose key is
 * out of allowance, while the claw runs on another one. The active entry is
 * already told by LLMLimitChip through llm_limited_until.
 */
export function nonPausingLLMLimits(limits?: ClawLimitedProvider[]): ClawLimitedProvider[] {
  return limits?.filter((limit) => !limit.active) ?? []
}

interface LLMProviderLimitChipProps {
  limit: ClawLimitedProvider
  className?: string
  /** Shortens the date, as LLMLimitChip does, for the ~170px sidebar row. */
  compact?: boolean
  /** Wraps the label instead of truncating it, for a surface that can grow tall. */
  wrap?: boolean
}

/**
 * Muted on purpose: unlike LLMLimitChip this is not why an agent is quiet. It
 * says that one of the agent's other providers is out of allowance, so an
 * operator is not surprised when a stage that would use it cannot.
 */
export function LLMProviderLimitChip({ limit, className, compact = false, wrap = false }: LLMProviderLimitChipProps) {
  const name = providerLabels.get(limit.provider) ?? limit.provider
  const until = limit.retry_at ? ` until ${compact ? shortDeadline(limit.retry_at) : formatLLMLimitDeadline(limit.retry_at)}` : ""
  const label = `${name} out of allowance${until} · not in use`
  const reason = limit.reason === "credit_balance" ? "has no credit balance left" : "reports no allowance left"

  return (
    <Tooltip>
      <TooltipTrigger asChild>
        <span
          aria-label={`${name} out of allowance${until}; this agent is not using it, so this limit does not pause it`}
          className={cn(
            "inline-flex max-w-full items-center gap-1.5 rounded-md border border-border bg-muted/50 px-2 text-[11px] font-medium text-muted-foreground",
            wrap ? "min-h-6 py-1 leading-4" : "h-6 whitespace-nowrap",
            className
          )}
        >
          <CircleSlash className="size-3 shrink-0" />
          <span className={wrap ? undefined : "truncate"}>{label}</span>
        </span>
      </TooltipTrigger>
      <TooltipContent side="bottom" className="max-w-72 text-left">
        This agent can use {name}, but the {name} key {reason}
        {limit.retry_at
          ? ` until ${formatLLMLimitDeadline(limit.retry_at)} (${formatLLMLimitDeadlineUTC(limit.retry_at)})`
          : ""}
        . The agent is not using {name} right now, so this limit does not pause
        it.
      </TooltipContent>
    </Tooltip>
  )
}

/**
 * One line for a narrow surface (the sidebar row): the chip that matters most,
 * then a "+N" counter that shows the remaining chips, in full, on hover. The
 * pausing limit goes first, since it is the one that explains a quiet agent.
 */
export function LLMLimitChipRow({ limitedUntil, limits, className }: {
  limitedUntil?: string
  /** The non-pausing limits, as nonPausingLLMLimits returns them. */
  limits: ClawLimitedProvider[]
  className?: string
}) {
  const hidden = limitedUntil ? limits : limits.slice(1)
  // Hover cards ignore touch, so a tap toggles the card itself. The tap must
  // not reach the row underneath, which would open the agent instead.
  const [open, setOpen] = useState(false)
  const touched = useRef(false)
  if (!limitedUntil && limits.length === 0) return null

  return (
    <div className={cn("flex min-w-0 items-center gap-1", className)}>
      {limitedUntil
        ? <LLMLimitChip limitedUntil={limitedUntil} compact className="min-w-0" />
        : <LLMProviderLimitChip limit={limits[0]} compact className="min-w-0" />}
      {hidden.length > 0 && (
        <HoverCard open={open} onOpenChange={setOpen} openDelay={100} closeDelay={100}>
          <HoverCardTrigger asChild>
            <span
              onPointerDown={(event) => { touched.current = event.pointerType !== "mouse" }}
              onClick={(event) => {
                event.stopPropagation()
                setOpen((current) => (touched.current ? !current : true))
              }}
              aria-label={`${hidden.length} more provider ${hidden.length === 1 ? "limit" : "limits"}`}
              className="inline-flex h-6 shrink-0 items-center rounded-md border border-border bg-muted/50 px-1.5 font-mono text-[11px] font-medium text-muted-foreground hover:bg-accent hover:text-foreground"
            >
              +{hidden.length}
            </span>
          </HoverCardTrigger>
          <HoverCardContent side="bottom" align="start" collisionPadding={8} className="flex w-auto max-w-[min(calc(100vw-1rem),28rem)] flex-col items-start gap-1.5 p-2">
            {hidden.map((limit) => (
              <LLMProviderLimitChip key={limit.provider} limit={limit} wrap />
            ))}
          </HoverCardContent>
        </HoverCard>
      )}
    </div>
  )
}
