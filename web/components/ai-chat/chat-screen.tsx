"use client"

import { Suspense, useEffect, type ReactNode } from "react"
import { usePathname, useRouter } from "next/navigation"
import { Sparkles } from "lucide-react"
import { CtaButton, PageHeader } from "@/components/app-shell"
import { useFeatureFlag, useFeatureFlagsLoaded } from "@/hooks/use-feature-flag"
import { Button } from "@/components/ui/button"
import { chatPageFromPath, chatPath } from "@/lib/chat-route"
import { ArtifactsPage } from "./artifacts-page"
import { SourcesPage } from "./sources-page"
import { SourcesPopover } from "./sources-popover"
import { TemplatesPage } from "./templates-page"
import { sourceStatus } from "./sources"
import { chatModes, ModeCards, type ChatMode } from "./mode-cards"
import { TemplateChip } from "./template-chip"
import { ChatComposer } from "./composer"
import { MessageList } from "./message-list"
import { useConversation } from "./use-conversation"
import type { AIChatArtifactRequest, AIChatTicketRequest, AIChatMessage, AIChatStepAnswers, AIChatSources, AIChatThread } from "@/lib/api"

const PAGE_TITLES = { artifacts: "My artifacts", sources: "Sources", templates: "Artifact templates" } as const

export function ChatScreen() {
  const enabled = useFeatureFlag("ai-chat")
  const flagsLoaded = useFeatureFlagsLoaded()
  const router = useRouter()

  useEffect(() => {
    if (flagsLoaded && !enabled) router.replace("/")
  }, [enabled, flagsLoaded, router])

  if (!enabled) return null
  return <Suspense fallback={null}><Conversation /></Suspense>
}

// One conversation backs every page of the module: Sources and Artifact
// templates read and change the open conversation, so it stays mounted (and
// keeps streaming) while they are on screen.
function Conversation() {
  const page = chatPageFromPath(usePathname())
  const {
    templatePin, setTemplatePin, changeTemplate,
    requestedThread, thread, messages, draft, setDraft, streaming, reading, loadingThread, loadError, turnError, canRetry, retryNotice,
    mode, setMode, current, data, selectWorkspace, refresh, newChat, send, answerInterview, startArtifact, startTicket, dismissTicket, retryTurn, cancel,
  } = useConversation()
  const header = <PageHeader module="AI Chat" page={page === "chat" ? thread?.title || "New chat" : PAGE_TITLES[page]} cta={<CtaButton onClick={newChat}>New chat</CtaButton>} />

  if (page !== "chat") {
    return (
      <section className="flex min-h-0 flex-1 flex-col">
        {header}
        <div className="min-h-0 flex-1 overflow-y-auto p-4 md:p-6">
          {page === "artifacts" && <ArtifactsPage onOpenChat={(id) => window.history.pushState(null, "", chatPath("chat", id))} />}
          {page === "sources" && <SourcesPage data={data} loading={!current} error={current?.error} onRefreshSources={refresh} />}
          {page === "templates" && <TemplatesPage data={data} value={templatePin} onChange={setTemplatePin} disabled={streaming || !!thread?.archivedAt} />}
        </div>
      </section>
    )
  }

  const latestInterview = messages[messages.length - 1]?.interview
  const interviewPending = !!latestInterview && "steps" in latestInterview && !latestInterview.answered
  const composer = <ChatComposer toolbar={<TemplateChip kit={data?.artifactKit} workspace={data?.workspace ?? ""} value={templatePin} onChange={setTemplatePin} disabled={streaming || !!thread?.archivedAt} />} placeholder={thread?.archivedAt ? "This conversation is archived." : interviewPending ? "Answer here instead, or ask something…" : undefined} value={draft} onChange={setDraft} onSend={() => void send(draft)} onCancel={() => void cancel()} streaming={streaming} disabled={!data?.configured || !!thread?.archivedAt} />
  const modeName = chatModes.find((item) => item.id === mode)?.name

  return (
    <section className="flex min-h-0 flex-1 flex-col">
      {header}
      <div className="min-h-0 flex-1 overflow-y-auto p-4 md:p-6">
        <div className={`mx-auto flex flex-col gap-4 ${thread ? "max-w-[760px]" : "mt-6 max-w-[860px]"}`}>
          {thread && (
            <div className="flex flex-wrap items-center gap-2">
              {modeName && <span className="inline-flex h-5 items-center whitespace-nowrap rounded-[10px] border border-border bg-muted px-2 text-[11px] dark:bg-[#141414]">{modeName}</span>}
              <span className="flex-1" />
              <SourcesPopover data={data} loading={!current} onRefreshSources={refresh} />
            </div>
          )}
          {!thread && !requestedThread && data && data.workspaces.length > 1 && renderWorkspaceSelect(data, selectWorkspace)}
          {renderBody({ streaming, onChangeTemplate: changeTemplate, onArtifact: startArtifact, onTicket: startTicket, onDismissTicket: dismissTicket, onCancel: cancel, onAnswer: answerInterview, loadingThread, loadError, thread, messages, reading, current, data, mode, setMode, setDraft, refresh, composer })}
        </div>
      </div>
      {(turnError || (!streaming && canRetry)) && (
        <div role="alert" className="mx-auto mb-3 flex w-[calc(100%-2rem)] max-w-[760px] flex-wrap items-center gap-2 rounded-[10px] border border-[#7f1d1d] px-3.5 py-2.5 text-[var(--text-error)] md:w-[calc(100%-3rem)]">
          <p className="min-w-0 flex-1">{turnError?.message ?? retryNotice}</p>
          <Button variant="outline" className="h-[30px] rounded-lg px-3 text-xs font-normal text-foreground" disabled={streaming} onClick={() => void retryTurn()}>Retry</Button>
        </div>
      )}
      {thread && <div className="mx-auto w-full max-w-[808px] px-4 pb-4 md:px-6 md:pb-6">
        {!data?.configured && <p className="mb-2 text-xs text-muted-foreground">{!current ? "Loading workspace sources…" : "Not configured for this workspace"}</p>}
        {composer}
      </div>}
    </section>
  )
}

type BodyState = {
  streaming: boolean
  onChangeTemplate: (artifactId: string, title: string, template: string) => void
  onArtifact: (action?: AIChatArtifactRequest) => void
  onTicket: (action?: AIChatTicketRequest) => void
  onDismissTicket: (attemptId: string) => Promise<void>
  onCancel: () => void
  onAnswer: (id: string, steps: AIChatStepAnswers[]) => void
  loadingThread: boolean
  loadError: string
  thread: AIChatThread | null
  messages: AIChatMessage[]
  reading: string
  current?: { error?: string }
  data?: AIChatSources
  mode: ChatMode | null
  setMode: (mode: ChatMode) => void
  setDraft: (draft: string) => void
  refresh: () => void
  composer: ReactNode
}

// Plain render helpers (not components) keep the element tree flat for tests.
function renderBody({ streaming, onChangeTemplate, onArtifact, onTicket, onDismissTicket, onCancel, onAnswer, loadingThread, loadError, thread, messages, reading, current, data, refresh, ...newChat }: BodyState) {
  if (loadingThread) return <p role="status" className="text-sm text-muted-foreground">Loading conversation…</p>
  if (loadError) return renderRetry(loadError, () => window.location.reload())
  if (thread) return <MessageList artifactKit={data?.artifactKit} workspace={data?.workspace} onChangeTemplate={thread.archivedAt || !data?.configured ? undefined : onChangeTemplate} messages={messages} reading={reading} streaming={streaming} interviewDisabled={!!thread.archivedAt || !data?.configured} onAnswer={onAnswer} onArtifact={onArtifact} onTicket={onTicket} onDismissTicket={onDismissTicket} ticket={data?.actions?.includes("ticket") ? data.ticket : undefined} onCancel={onCancel} />
  if (!current) return <p role="status" className="text-center text-sm text-muted-foreground">Loading workspace sources...</p>
  if (current.error) return renderRetry(current.error, refresh)
  if (!data?.configured) return renderNotConfigured(data?.error)
  return renderNewChat({ data, ...newChat })
}

function renderWorkspaceSelect(data: AIChatSources, onSelect: (workspace: string) => void) {
  return (
    <div className="flex justify-end gap-2 text-sm">
      <label htmlFor="chat-workspace" className="self-center text-muted-foreground">Workspace</label>
      <select id="chat-workspace" value={data.workspace} onChange={(event) => onSelect(event.target.value)} className="rounded-md border bg-card px-3 py-1.5">
        {data.workspaces.map((name) => <option key={name} value={name}>{name}</option>)}
      </select>
    </div>
  )
}

function renderRetry(message: string, onRetry: () => void) {
  return <div role="alert" className="space-y-3 text-center"><p>{message}</p><Button variant="outline" onClick={onRetry}>Retry</Button></div>
}

function renderNotConfigured(error?: string) {
  return (
    <div className="rounded-xl border bg-card p-10 text-center">
      <h2 className="text-lg font-semibold">Not configured for this workspace</h2>
      {error && <p role="alert" className="mt-2 text-sm text-destructive">{error}</p>}
      <p className="mt-2 text-sm text-muted-foreground">Ask your workspace administrator to configure AI Chat.</p>
    </div>
  )
}

function renderNewChat({ data, mode, setMode, setDraft, composer }: Pick<BodyState, "mode" | "setMode" | "setDraft" | "composer"> & { data: AIChatSources }) {
  return (
    <>
      <div className="flex flex-col items-center gap-4 text-center">
        <span aria-hidden="true" className="inline-flex size-11 items-center justify-center rounded-xl border border-border bg-card"><Sparkles className="size-5" /></span>
        <h2 className="text-2xl font-semibold tracking-[-0.02em]">What are we working on?</h2>
        <p className="text-muted-foreground">Pick a mode or just start typing. I read your sources and never change them.</p>
        <div className="flex flex-wrap justify-center gap-1.5">
          {data.sources.map((source, index) => <span key={`${source.kind}-${index}`} className="inline-flex h-5 items-center gap-1.5 whitespace-nowrap rounded-[10px] border border-border bg-muted px-2 text-[11px] dark:bg-[#141414]"><span className={`size-1.5 rounded-full ${sourceStatus(source.status).dotClass}`} />{source.name}</span>)}
        </div>
      </div>
      <ModeCards mode={mode} examples={data.examples ?? {}} onSelect={setMode} />
      {composer}
      {!!data.suggestions?.length && <div className="flex flex-col gap-2">
        <p className="text-[11px] font-semibold uppercase tracking-[0.08em] text-muted-foreground">Suggested</p>
        <div className="flex flex-wrap gap-2">
          {data.suggestions.map((suggestion) => (
            <Button key={suggestion} variant="outline" onClick={() => setDraft(suggestion)} className="h-[30px] rounded-[15px] px-3 text-xs font-normal">
              {suggestion}
            </Button>
          ))}
        </div>
      </div>}
    </>
  )
}
