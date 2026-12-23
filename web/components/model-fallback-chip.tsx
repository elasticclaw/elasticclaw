import { AlertTriangle } from "lucide-react"
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip"
import { formatLLMLimitDeadline } from "@/components/llm-limit-chip"
import type { ClawModelFallback } from "@/lib/types"
import { cn } from "@/lib/utils"

/**
 * Shown while a claw's session runs on its default model because a stage
 * model could not be used (claws.model_fallback). The agent keeps working, so
 * this is a warning, not a pause. Model ids come from workflow YAML and render
 * only as React text.
 */
export function ModelFallbackChip({ fallback, className }: { fallback: ClawModelFallback; className?: string }) {
  const reason = fallback.reason.replace(/_/g, " ")
  return (
    <Tooltip>
      <TooltipTrigger asChild>
        <span
          aria-label={`Stage model ${fallback.requested} unavailable (${reason}); running on the default model`}
          className={cn(
            "inline-flex h-6 max-w-full items-center gap-1.5 whitespace-nowrap rounded-md border border-amber-500/40 bg-amber-500/10 px-2 text-[11px] font-medium text-amber-500",
            className
          )}
        >
          <AlertTriangle className="size-3 shrink-0" />
          <span className="truncate">Stage model unavailable · on default</span>
        </span>
      </TooltipTrigger>
      <TooltipContent side="bottom" className="max-w-72 text-left">
        {fallback.stage_id ? `Stage ${fallback.stage_id} asked for ` : "The session asked for "}
        <span className="font-mono break-all">{fallback.requested}</span> ({reason}), so the agent went back to its
        default model and kept running
        {fallback.at ? ` (${formatLLMLimitDeadline(fallback.at)})` : ""}. The next stage that switches the model
        successfully clears this.
      </TooltipContent>
    </Tooltip>
  )
}
