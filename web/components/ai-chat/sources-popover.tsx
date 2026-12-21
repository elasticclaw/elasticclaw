"use client"

import { Activity, BarChart3, Book, ChevronDown, Database, GitBranch, LayoutTemplate, Palette, RefreshCw, Ticket, TriangleAlert } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Popover, PopoverContent, PopoverTrigger } from "@/components/ui/popover"
import type { AIChatArtifactKit, AIChatSource, AIChatSources } from "@/lib/api"
import { designSystemLabel, kitTemplates, kitWarnings } from "./artifact-kit"
import { groupSources, repositoryNames, sourceMessage, sourceStatus, sourceSummary } from "./sources"

/** The thread's "N sources · read-only" button and what it opens. */
export function SourcesPopover({ data, loading = !data, onRefreshSources }: {
  data?: AIChatSources
  loading?: boolean
  onRefreshSources: () => void
}) {
  const sources = data?.sources ?? []
  const summary = sourceSummary(sources, loading, kitWarnings(data?.artifactKit).length > 0)
  return (
    <Popover>
      <PopoverTrigger asChild>
        <Button variant="outline" className="h-[30px] gap-1.5 rounded-lg px-3 text-xs font-normal" disabled={!data} aria-label={`${summary.label} · read-only`} aria-busy={loading}>
          <span className={`size-[7px] rounded-full ${summary.dotClass}`} aria-hidden="true" />
          {summary.label} · read-only<ChevronDown className="size-3" />
        </Button>
      </PopoverTrigger>
      <PopoverContent align="end" sideOffset={6} className="max-h-[var(--radix-popover-content-available-height)] w-[460px] max-w-[calc(100vw-2rem)] overflow-y-auto rounded-lg px-5 pt-3.5 pb-3">
        <div className="flex flex-wrap items-baseline justify-between gap-x-3 gap-y-1">
          <h2 className="text-sm font-semibold">What this chat can read</h2>
          <span className="text-xs text-muted-foreground">Workspace {data?.workspace}</span>
        </div>
        <p className="mt-1 text-xs leading-relaxed text-muted-foreground">The assistant reads these and never changes them.{data?.ticket && ` It can only create artifacts and ${data.ticket.tracker} tickets.`}</p>
        {sources.length === 0 && <p className="mt-5 text-xs text-muted-foreground">No sources configured.</p>}
        {groupSources(sources).map((group) => (
          <section key={group.name} className="mt-5">
            <h3 className="mb-2.5 text-[11px] font-semibold uppercase tracking-wide text-muted-foreground">{group.name}</h3>
            <div className="space-y-5">{group.sources.map((source, index) => renderSource(source, index))}</div>
          </section>
        ))}
        {renderArtifactKit(data?.artifactKit)}
        <div className="-mx-3 mt-5 flex items-center gap-2 border-t px-3 pt-3">
          <p className="min-w-0 flex-1 text-[11px] leading-relaxed text-muted-foreground">Set in the workspace configuration, the same for everyone in this workspace.</p>
          <Button variant="ghost" size="icon" className="size-6 shrink-0 text-muted-foreground" aria-label="Refresh sources" title="Refresh sources" disabled={loading} onClick={onRefreshSources}>
            <RefreshCw className={`size-3 ${loading ? "animate-spin" : ""}`} />
          </Button>
        </div>
      </PopoverContent>
    </Popover>
  )
}

function renderSource(source: AIChatSource, index: number) {
  const icons: Record<string, typeof Database> = { knowledge_base: Book, repositories: GitBranch, posthog: BarChart3, datadog: Activity, issue_tracker: Ticket }
  const Icon = Object.hasOwn(icons, source.kind) ? icons[source.kind] : Database
  const status = sourceStatus(source.status)
  const repository = source.kind === "knowledge_base" || source.kind === "repositories"
  const [names, ...detail] = (source.detail ?? "").split(" · ")
  return (
    <div key={`${source.kind}-${index}`} className="flex items-start gap-2.5">
      <span className="flex size-7 shrink-0 items-center justify-center rounded-md border bg-muted"><Icon className="size-3.5" aria-hidden="true" /></span>
      <div className="min-w-0 flex-1">
        <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
          <span className="text-[13px] font-semibold">{source.name || source.kind || "Source"}</span>
          <span className="rounded border px-1.5 py-0.5 text-[10px] leading-none text-muted-foreground">{source.access === "read_create_ticket" ? "Read + create ticket" : "Read"}</span>
        </div>
        {source.detail && <p className="mt-1 break-words text-xs leading-relaxed text-muted-foreground">
          {repository ? <>{repositoryNames(source.kind, names).split(", ").map((name, i) => <span key={name}>{i > 0 && ", "}<span className="font-mono">{name}</span></span>)}{detail.length > 0 && ` · ${detail.join(" · ")}`}</> : source.detail}
        </p>}
        {source.error && <p className={`mt-1 break-words text-xs leading-relaxed ${status.textClass}`}>{sourceMessage(source)}</p>}
      </div>
      <span className={`mt-0.5 flex shrink-0 items-center gap-1.5 whitespace-nowrap text-[11px] ${status.textClass}`}>
        {status.warning ? <TriangleAlert className="size-3" aria-hidden="true" /> : <span className={`size-1.5 rounded-full ${status.dotClass}`} aria-hidden="true" />}
        {status.label}
      </span>
    </div>
  )
}

function renderArtifactKit(kit?: AIChatArtifactKit) {
  if (!kit) return null
  const templates = kitTemplates(kit)
  const warnings = kitWarnings(kit)
  if (kit.designSystem.status === "absent" && !templates.length && !warnings.length) return null
  const status = designSystemLabel(kit.designSystem.status)
  const rows = [
    { name: "Design system", Icon: Palette, detail: kit.designSystem.status === "ok" ? "Applied to every artifact." : "Artifacts are built without it.", status },
    { name: "Templates", Icon: LayoutTemplate, detail: templates.length ? `${templates.length} templates: ${templates.map((template) => template.name).join(", ")}` : "No templates configured.", status: { ...sourceStatus(templates.length ? "connected" : "unknown"), label: `${templates.length} available` } },
  ]
  return <section className="mt-5">
    <h3 className="mb-2.5 text-[11px] font-semibold uppercase tracking-wide text-muted-foreground">Artifacts</h3>
    <div className="space-y-5">{rows.map(({ name, Icon, detail, status }) => <div key={name} className="flex items-start gap-2.5">
      <span className="flex size-7 shrink-0 items-center justify-center rounded-md border bg-muted"><Icon className="size-3.5" aria-hidden="true" /></span>
      <div className="min-w-0 flex-1"><span className="text-[13px] font-semibold">{name}</span><p className="mt-1 break-words text-xs leading-relaxed text-muted-foreground">{detail}</p></div>
      <span className={`mt-0.5 flex shrink-0 items-center gap-1.5 whitespace-nowrap text-[11px] ${status.textClass}`}>
        {status.warning ? <TriangleAlert className="size-3" aria-hidden="true" /> : <span className={`size-1.5 rounded-full ${status.dotClass}`} aria-hidden="true" />}{status.label}
      </span>
    </div>)}</div>
    {warnings.map((warning, index) => <p key={index} className="mt-2 flex items-start gap-1.5 text-xs leading-relaxed text-amber-600 dark:text-amber-500"><TriangleAlert className="mt-0.5 size-3 shrink-0" />{warning}</p>)}
  </section>
}
