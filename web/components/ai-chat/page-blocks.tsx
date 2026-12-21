import type { ReactNode } from "react"
import { Button } from "@/components/ui/button"
import { cn } from "@/lib/utils"

// Building blocks of the AI Chat module pages: a page heading, cards of rows
// and the small chips and buttons that go in them.

export type Tone = "mute" | "ok" | "warn" | "err"

const toneClass: Record<Tone, string> = {
  mute: "text-muted-foreground",
  ok: "text-green-600 dark:text-green-400",
  warn: "text-[var(--text-warning)]",
  err: "text-[var(--text-error)]",
}

export function PageHead({ title, children }: { title: string; children: ReactNode }) {
  return (
    <div className="flex flex-col gap-1.5">
      <h2 className="text-lg font-semibold tracking-[-0.01em]">{title}</h2>
      <p className="max-w-[760px] leading-normal text-muted-foreground">{children}</p>
    </div>
  )
}

export function RowsCard({ title, actions, footer, children }: { title: string; actions?: ReactNode; footer?: ReactNode; children: ReactNode }) {
  return (
    <section className="flex min-w-0 flex-col rounded-[10px] border border-border bg-card">
      <h2 className="flex flex-wrap items-center gap-2.5 border-b border-border px-4 py-3 text-[13px] font-medium">
        <span className="min-w-0 flex-1">{title}</span>
        {actions}
      </h2>
      {children}
      {footer && <div className="mt-auto border-t border-border px-4 py-2 font-mono text-[10px] text-muted-foreground">{footer}</div>}
    </section>
  )
}

export function Row({ title, chips, meta, note, noteTone = "mute", actions }: {
  title: ReactNode
  chips?: ReactNode
  meta?: ReactNode
  note?: ReactNode
  noteTone?: Tone
  actions?: ReactNode
}) {
  return (
    <div className="flex flex-wrap items-center gap-3 border-t border-border/50 px-4 py-3">
      <div className="flex min-w-0 flex-1 flex-col gap-1">
        <div className="flex flex-wrap items-center gap-2">
          <span className="min-w-0 break-words font-medium">{title}</span>
          {chips}
        </div>
        {meta && <span className="break-words text-xs leading-[1.45] text-muted-foreground">{meta}</span>}
        {note && <span className={cn("break-words text-xs leading-[1.45]", toneClass[noteTone])}>{note}</span>}
      </div>
      {actions}
    </div>
  )
}

export function Chip({ tone, className, children }: { tone?: Tone; className?: string; children: ReactNode }) {
  return (
    <span className={cn("inline-flex h-5 items-center whitespace-nowrap rounded-[10px] border border-border bg-muted px-2 text-[11px] dark:bg-[#141414]", tone && toneClass[tone], className)}>
      {children}
    </span>
  )
}

/** The pages' secondary button: 30px, outlined. */
export function OutlineButton({ className, ...props }: React.ComponentProps<typeof Button>) {
  return <Button variant="outline" className={cn("h-[30px] rounded-lg px-3 text-xs font-normal", className)} {...props} />
}

/** A dashed note for a page that has nothing to list. */
export function PageNote({ children, role }: { children: ReactNode; role?: "status" | "alert" }) {
  return <p role={role} className="rounded-[10px] border border-dashed border-border px-4 py-3.5 leading-normal text-[#a3a3a3]">{children}</p>
}
