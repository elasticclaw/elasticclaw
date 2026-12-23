"use client"

import { useEffect, useEffectEvent, useRef, useState } from "react"
import { artifactShareURL } from "@/lib/ai-chat-artifacts"
import { deleteAIChatArtifact, fetchAIChatArtifacts, type AIChatArtifactListItem } from "@/lib/api"
import { historyTime } from "./chat-sidebar"
import { OutlineButton, PageNote, Row, RowsCard } from "./page-blocks"

/** "My artifacts": every page the user's chats published, newest first. */
export function ArtifactsPage({ onOpenChat }: { onOpenChat: (threadId: string) => void }) {
  const [state, setState] = useState<{ items: AIChatArtifactListItem[]; now: number; loaded: boolean; error: string }>({ items: [], now: 0, loaded: false, error: "" })
  const [confirm, setConfirm] = useState("")
  const [deleting, setDeleting] = useState("")
  const request = useRef<AbortController | null>(null)
  const removePending = useRef(false)

  const load = () => {
    request.current?.abort()
    const controller = new AbortController()
    request.current = controller
    fetchAIChatArtifacts(controller.signal).then(
      (items) => { if (!controller.signal.aborted) setState({ items, now: Date.now(), loaded: true, error: "" }) },
      () => { if (!controller.signal.aborted) setState((previous) => ({ ...previous, loaded: true, error: "Unable to load artifacts. Try again." })) },
    )
  }
  // A chat that publishes or revises an artifact reports its thread as updated.
  const reload = useEffectEvent(() => { if (!removePending.current) load() })

  useEffect(() => {
    reload()
    let timer: ReturnType<typeof setTimeout> | undefined
    const listener = () => { clearTimeout(timer); timer = setTimeout(reload, 300) }
    window.addEventListener("ai-chat-thread-updated", listener)
    return () => { clearTimeout(timer); request.current?.abort(); window.removeEventListener("ai-chat-thread-updated", listener) }
  }, [])

  const remove = async (item: AIChatArtifactListItem) => {
    if (removePending.current) return
    removePending.current = true
    setDeleting(item.id)
    request.current?.abort()
    try {
      await deleteAIChatArtifact(item.slug)
      setState((previous) => ({ ...previous, items: previous.items.filter((value) => value.id !== item.id), error: "" }))
      setConfirm("")
      window.dispatchEvent(new CustomEvent("ai-chat-thread-updated", { detail: { threadId: item.threadId } }))
    } catch {
      setState((previous) => ({ ...previous, error: "Unable to delete artifact. Try again." }))
    } finally {
      removePending.current = false
      setDeleting("")
    }
  }

  const { items, now, loaded, error } = state
  return (
    <div className="flex flex-col gap-4">
      {error && (
        <div role="alert" className="flex flex-wrap items-center gap-2 rounded-[10px] border border-[#7f1d1d] px-3.5 py-2.5 text-[var(--text-error)]">
          <span className="min-w-0 flex-1">{error}</span>
          <OutlineButton onClick={load}>Retry</OutlineButton>
        </div>
      )}
      {!loaded ? <PageNote role="status">Loading artifacts…</PageNote> : items.length === 0 ? !error && <PageNote>No artifacts yet. Ask for a prototype in any chat.</PageNote> : (
        <RowsCard title="Artifacts" footer="Only you see this list. Anyone signed in to the hub can open an artifact link.">
          {items.map((item) => {
            const confirming = confirm === item.id
            return (
              <Row
                key={item.id}
                title={item.title}
                meta={`v${item.currentVersion} · ${historyTime(item.updatedAt, now).label} · from "${item.threadTitle || "New chat"}"`}
                note={confirming ? "Delete this artifact? The link stops working." : undefined}
                noteTone="err"
                actions={confirming ? (
                  <div className="flex flex-wrap gap-3">
                    <OutlineButton disabled={!!deleting} onClick={() => setConfirm("")}>Cancel</OutlineButton>
                    <OutlineButton variant="destructive" disabled={!!deleting} onClick={() => void remove(item)}>{deleting === item.id ? "Deleting…" : "Delete"}</OutlineButton>
                  </div>
                ) : (
                  <div className="flex flex-wrap gap-3">
                    <OutlineButton asChild><a href={artifactShareURL(item.slug, item.url)} target="_blank" rel="noreferrer">Open</a></OutlineButton>
                    <OutlineButton onClick={() => onOpenChat(item.threadId)}>Open chat</OutlineButton>
                    <OutlineButton disabled={!!deleting} aria-label={`Delete ${item.title}`} onClick={() => setConfirm(item.id)}>Delete</OutlineButton>
                  </div>
                )}
              />
            )
          })}
        </RowsCard>
      )}
    </div>
  )
}
