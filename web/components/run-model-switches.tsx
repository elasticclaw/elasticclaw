import type { TaskRunEvent } from "@/lib/types"
import { cn } from "@/lib/utils"

export const MODEL_SELECTED_EVENT = "model_selected"

const timeFormatter = new Intl.DateTimeFormat(undefined, { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit", second: "2-digit" })
const text = (value: unknown) => (typeof value === "string" ? value : "")
const words = (value: string) => value.replace(/_/g, " ")

/**
 * Every model_selected event of a run, oldest first (v1 and v2): the stage or
 * state, requested → applied model, status and fallback reason. v2 runs have no
 * stage rows, so this list is their per-state model view. Model ids and gateway
 * text come from workflow YAML and the VM and render only as React text.
 */
export function RunModelSwitches({ events }: { events: TaskRunEvent[] }) {
  if (events.length === 0) return <p className="text-sm text-muted-foreground">No model switches recorded.</p>
  return (
    <ol className="space-y-1.5">
      {events.map((event) => {
        const detail = event.detail ?? {}
        const origin = text(detail.origin)
        const stageId = text(detail.stage_id)
        const requested = text(detail.requested_model) || "default"
        const applied = text(detail.applied_model) || "default"
        const status = text(detail.status)
        const reason = text(detail.fallback_reason)
        const error = text(detail.error)
        const fellBack = status === "fallback"
        const warn = fellBack || status === "unconfirmed"
        return (
          <li key={event.id} className="min-w-0 text-sm">
            <div className="flex min-w-0 items-baseline gap-2">
              <span className="min-w-0 truncate font-mono text-xs" title={stageId || origin}>
                {stageId || words(origin)}
              </span>
              {stageId && origin !== "stage" && <span className="shrink-0 text-[11px] text-muted-foreground">{words(origin)}</span>}
              <span
                className={cn(
                  "shrink-0 rounded-sm px-1.5 text-[10px] font-medium uppercase tracking-[0.06em]",
                  warn ? "bg-amber-500/10 text-amber-500" : "bg-muted text-muted-foreground"
                )}
              >
                {words(status) || "unknown"}
              </span>
              <span className="ml-auto shrink-0 font-mono text-[11px] text-muted-foreground">{timeFormatter.format(new Date(event.eventTime))}</span>
            </div>
            <div className="min-w-0 break-all font-mono text-[11px] text-muted-foreground">
              {requested === applied ? applied : `${requested} → ${applied}`}
              {reason && <span className={cn(fellBack && "text-amber-500")}> · {words(reason)}</span>}
            </div>
            {error && (
              <div className="min-w-0 truncate font-mono text-[11px] text-muted-foreground" title={error}>
                {error}
              </div>
            )}
          </li>
        )
      })}
    </ol>
  )
}
