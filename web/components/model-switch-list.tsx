import type { ClawModelSwitch } from "@/lib/types"
import { cn } from "@/lib/utils"

const STATUS_MARK: Record<ClawModelSwitch["status"], { glyph: string; className: string; label: string }> = {
  applied: { glyph: "✓", className: "text-emerald-500", label: "applied" },
  reapplied: { glyph: "✓", className: "text-emerald-500", label: "re-applied after reconnect" },
  fallback: { glyph: "!", className: "text-amber-500", label: "fell back to the default model" },
  pending: { glyph: "…", className: "text-muted-foreground", label: "waiting for the current turn to finish" },
  deferred: { glyph: "…", className: "text-muted-foreground", label: "waiting for the claw to connect" },
}

function clock(iso: string): string {
  const d = new Date(iso)
  return Number.isNaN(d.getTime()) ? "" : d.toLocaleTimeString([], { hour12: false })
}

/**
 * Recent stage model switches of a claw, newest first. Model ids and stage
 * ids come from workflow YAML and render only as React text.
 */
export function ModelSwitchList({ switches, className }: { switches: ClawModelSwitch[]; className?: string }) {
  return (
    <ul aria-label="Recent model switches" className={cn("flex min-w-0 flex-col gap-px font-mono text-[10px] leading-4", className)}>
      {switches.map((sw, i) => {
        const mark = STATUS_MARK[sw.status]
        const target = sw.status === "fallback" ? "default" : sw.requested
        const title = `${clock(sw.at)} ${sw.stage_id ? `stage ${sw.stage_id}: ` : ""}${sw.previous} → ${sw.requested} (${mark.label}${
          sw.fallback_reason ? `: ${sw.fallback_reason.replace(/_/g, " ")}` : ""
        })`
        return (
          <li key={`${sw.at}-${i}`} className="flex min-w-0 items-start gap-1 text-muted-foreground" title={title}>
            <span className={cn("w-2.5 shrink-0 text-center font-semibold", mark.className)}>{mark.glyph}</span>
            <span className="shrink-0 opacity-60">{clock(sw.at)}</span>
            {sw.stage_id && <span className="shrink-0 text-foreground/80">{sw.stage_id}</span>}
            <span className="shrink-0">→</span>
            <span className="min-w-0 break-all">{target}</span>
          </li>
        )
      })}
    </ul>
  )
}
