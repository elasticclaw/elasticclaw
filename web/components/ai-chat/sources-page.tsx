"use client"

import type { AIChatArtifactKit, AIChatSource, AIChatSources } from "@/lib/api"
import { designSystemLabel, kitTemplates, kitWarnings } from "./artifact-kit"
import { Chip, OutlineButton, PageHead, PageNote, Row, RowsCard, type Tone } from "./page-blocks"
import { groupSources, repositoryNames, sourceMessage } from "./sources"

const FOOTER = "Set in the workspace configuration, the same for everyone in this workspace."

const statusChip: Record<string, { label: string; tone: Tone }> = {
  connected: { label: "Connected", tone: "ok" },
  unreachable: { label: "Can't reach", tone: "warn" },
  invalid: { label: "Invalid", tone: "err" },
}

/** "Sources": everything the assistant can read in the conversation's workspace. */
export function SourcesPage({ data, loading, error, onRefreshSources }: {
  data?: AIChatSources
  /** A load or refresh is in flight. */
  loading: boolean
  error?: string
  onRefreshSources: () => void
}) {
  if (!data) {
    return error
      ? <div role="alert" className="flex flex-wrap items-center gap-2 rounded-[10px] border border-[#7f1d1d] px-3.5 py-2.5 text-[var(--text-error)]"><span className="min-w-0 flex-1">{error}</span><OutlineButton onClick={onRefreshSources}>Retry</OutlineButton></div>
      : <PageNote role="status">Loading workspace sources…</PageNote>
  }
  const groups = groupSources(data.sources)
  const kit = artifactKitRows(data.artifactKit)
  const refresh = <OutlineButton disabled={loading} aria-busy={loading} onClick={onRefreshSources}>Refresh sources</OutlineButton>
  return (
    <div className="flex flex-col gap-4">
      <PageHead title="What this chat can read">
        The assistant reads these and never changes them.{data.ticket && ` It can only create artifacts and ${data.ticket.tracker} tickets.`} Workspace {data.workspace}.
      </PageHead>
      {!data.configured && <PageNote>{data.error || "AI Chat is not configured for this workspace."} Ask your workspace administrator to configure it.</PageNote>}
      {groups.length === 0 && !kit && <RowsCard title="Sources" actions={refresh} footer={FOOTER}><Row title="No sources configured." /></RowsCard>}
      {groups.map((group, index) => {
        const last = index === groups.length - 1 && !kit
        return (
          <RowsCard key={group.name} title={group.name} actions={last ? refresh : undefined} footer={last ? FOOTER : undefined}>
            {group.sources.map((source, row) => <SourceRow key={`${source.kind}-${row}`} source={source} />)}
          </RowsCard>
        )
      })}
      {kit && (
        <RowsCard title="Artifacts" actions={refresh} footer={FOOTER}>
          {kit.rows.map((row) => <Row key={row.title} title={row.title} meta={row.meta} chips={<Chip tone={row.tone}>{row.chip}</Chip>} />)}
          {kit.warnings.map((warning, index) => <Row key={index} title={<span className="font-normal text-[var(--text-warning)]">{warning}</span>} />)}
        </RowsCard>
      )}
    </div>
  )
}

function SourceRow({ source }: { source: AIChatSource }) {
  const status = statusChip[source.status] ?? { label: "Unknown", tone: "mute" as const }
  const [names, ...rest] = (source.detail ?? "").split(" · ")
  const repository = source.kind === "knowledge_base" || source.kind === "repositories"
  const detail = repository && source.detail ? [repositoryNames(source.kind, names), ...rest].join(" · ") : source.detail
  return (
    <Row
      title={source.name || source.kind || "Source"}
      chips={<><Chip tone="mute">{source.access === "read_create_ticket" ? "Read + create ticket" : "Read"}</Chip><Chip tone={status.tone}>{status.label}</Chip></>}
      meta={detail}
      note={source.error ? sourceMessage(source) : undefined}
      noteTone={status.tone === "ok" ? "mute" : status.tone}
    />
  )
}

function artifactKitRows(kit?: AIChatArtifactKit) {
  if (!kit) return null
  const templates = kitTemplates(kit)
  const warnings = kitWarnings(kit)
  if (kit.designSystem.status === "absent" && !templates.length && !warnings.length) return null
  const design = designSystemLabel(kit.designSystem.status)
  const designTone: Tone = kit.designSystem.status === "ok" ? "ok" : kit.designSystem.status === "invalid" ? "err" : "mute"
  return {
    warnings,
    rows: [
      { title: "Design system", meta: kit.designSystem.status === "ok" ? "Applied to every artifact." : "Artifacts are built without it.", chip: design.label, tone: designTone },
      { title: "Templates", meta: templates.length ? `${templates.length} template${templates.length === 1 ? "" : "s"}: ${templates.map((template) => template.name).join(", ")}` : "No templates configured.", chip: `${templates.length} available`, tone: "mute" as Tone },
    ],
  }
}
