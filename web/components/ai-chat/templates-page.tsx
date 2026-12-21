"use client"

import type { AIChatSources } from "@/lib/api"
import { kitTemplates } from "./artifact-kit"
import { PageHead, PageNote } from "./page-blocks"
import { TemplateOptions } from "./template-picker"

/** "Artifact templates": the template pinned for the open conversation. */
export function TemplatesPage({ data, value, onChange, disabled }: {
  data?: AIChatSources
  value: string
  onChange: (value: string) => void
  /** The conversation is archived or a reply is streaming. */
  disabled: boolean
}) {
  if (!data) return <PageNote role="status">Loading workspace templates…</PageNote>
  return (
    <div className="flex flex-col gap-4">
      <PageHead title="Artifact template">Used for pages built in this conversation. Auto lets the assistant choose.</PageHead>
      {kitTemplates(data.artifactKit).length === 0
        ? <PageNote>No artifact templates are configured for workspace {data.workspace}. Artifacts are built without one.</PageNote>
        : <TemplateOptions key={data.workspace} workspace={data.workspace} kit={data.artifactKit} value={value} includeAuto title="Artifact template" onSelect={onChange} disabled={disabled} className="grid max-w-[720px] grid-cols-[repeat(auto-fit,minmax(min(280px,100%),1fr))] gap-3" />}
    </div>
  )
}
