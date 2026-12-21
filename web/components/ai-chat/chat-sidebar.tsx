"use client"

import { useEffect, useEffectEvent, useRef, useState } from "react"
import { usePathname, useSearchParams } from "next/navigation"
import { SidebarNavItem, SidebarSection } from "@/components/app-shell"
import { Button } from "@/components/ui/button"
import { fetchAIChatThreads, type AIChatThread } from "@/lib/api"
import { chatPageFromPath, chatPath } from "@/lib/chat-route"
import { chatModes } from "./mode-cards"

export const HISTORY_GROUPS = ["Today", "Last 7 days", "Older"] as const

// `now` is captured when the list loads, never during render/static export.
export function historyTime(timestamp: number, now: number) {
  const date = new Date(timestamp)
  const today = new Date(now)
  today.setHours(0, 0, 0, 0)
  const week = new Date(today)
  week.setDate(week.getDate() - 6)
  if (timestamp >= today.getTime()) return { group: "Today", label: date.toLocaleTimeString("en-GB", { hour: "2-digit", minute: "2-digit" }) }
  if (timestamp >= week.getTime()) return { group: "Last 7 days", label: date.toLocaleDateString("en-US", { weekday: "short" }) }
  return { group: "Older", label: date.toLocaleDateString("en-US", { month: "short", day: "numeric", ...(date.getFullYear() !== today.getFullYear() ? { year: "numeric" as const } : {}) }) }
}

/** Second line of a chat row: its mode and what came out of it. */
export function threadLine(thread: AIChatThread) {
  const count = thread.artifactCount ?? 0
  return [
    chatModes.find((mode) => mode.id === thread.mode)?.name ?? thread.mode,
    count > 0 && `${count} artifact${count === 1 ? "" : "s"}`,
    thread.ticket,
    thread.archivedAt && "archived",
  ].filter(Boolean).join(" · ")
}

// The user's chats, kept current: reloaded when the hub reports a change and
// when the open thread is one the list has not seen (it was just created).
function useChatThreads(threadId: string) {
  const [state, setState] = useState<{ chats: AIChatThread[]; now: number; loaded: boolean; error: boolean }>({ chats: [], now: 0, loaded: false, error: false })
  const request = useRef<AbortController | null>(null)

  const load = () => {
    request.current?.abort()
    const controller = new AbortController()
    request.current = controller
    fetchAIChatThreads(controller.signal).then(
      // Regroup against the time of this load, so a refresh after midnight moves rows out of "Today".
      (chats) => { if (!controller.signal.aborted) setState({ chats, now: Date.now(), loaded: true, error: false }) },
      () => { if (!controller.signal.aborted) setState((previous) => ({ ...previous, loaded: true, error: true })) },
    )
  }
  const reload = useEffectEvent(load)

  useEffect(() => {
    reload()
    let timer: ReturnType<typeof setTimeout> | undefined
    const listener = () => { clearTimeout(timer); timer = setTimeout(reload, 300) }
    window.addEventListener("ai-chat-thread-updated", listener)
    return () => { clearTimeout(timer); request.current?.abort(); window.removeEventListener("ai-chat-thread-updated", listener) }
  }, [])

  const known = !threadId || !state.loaded || state.chats.some((chat) => chat.id === threadId)
  useEffect(() => { if (!known) reload() }, [known])

  return { ...state, load }
}

/** AI Chat module sidebar: new chat, the user's chats by age, and the module pages. */
export function ChatSidebar({ onNavigate }: { onNavigate: (path: string) => void }) {
  const page = chatPageFromPath(usePathname())
  const threadId = useSearchParams().get("thread") ?? ""
  const { chats, now, loaded, error, load } = useChatThreads(threadId)

  return (
    <div className="flex min-h-0 flex-1 flex-col gap-2 overflow-y-auto px-2 py-2.5">
      <SidebarSection label="Start">
        <SidebarNavItem active={page === "chat" && !threadId} onClick={() => onNavigate(chatPath())}>New chat</SidebarNavItem>
      </SidebarSection>
      {!loaded && <p role="status" className="px-2 text-xs text-muted-foreground">Loading chats…</p>}
      {error && (
        <div role="alert" className="flex items-center gap-2 px-2 text-xs text-[var(--text-error)]">
          <span className="min-w-0 flex-1">Unable to load chats.</span>
          <Button variant="ghost" size="sm" className="h-6 px-2 text-xs" onClick={load}>Retry</Button>
        </div>
      )}
      {HISTORY_GROUPS.map((group) => {
        const items = chats.filter((chat) => historyTime(chat.updatedAt, now).group === group)
        return items.length > 0 && (
          <SidebarSection key={group} label={group} count={items.length}>
            {items.map((chat) => (
              <SidebarNavItem key={chat.id} active={page === "chat" && chat.id === threadId} onClick={() => onNavigate(chatPath("chat", chat.id))}>
                <span className="line-clamp-2 break-words">{chat.title || "New chat"}</span>
                <span className="flex items-center gap-1.5 font-normal">
                  <span className="min-w-0 flex-1 truncate text-[11px] text-muted-foreground">{threadLine(chat)}</span>
                  <span className="shrink-0 font-mono text-[10px] text-muted-foreground">{historyTime(chat.updatedAt, now).label}</span>
                </span>
              </SidebarNavItem>
            ))}
          </SidebarSection>
        )
      })}
      <SidebarSection label="Artifacts">
        <SidebarNavItem active={page === "artifacts"} onClick={() => onNavigate(chatPath("artifacts", threadId))}>My artifacts</SidebarNavItem>
      </SidebarSection>
      <SidebarSection label="Workspace">
        <SidebarNavItem active={page === "sources"} onClick={() => onNavigate(chatPath("sources", threadId))}>Sources</SidebarNavItem>
        <SidebarNavItem active={page === "templates"} onClick={() => onNavigate(chatPath("templates", threadId))}>Artifact templates</SidebarNavItem>
      </SidebarSection>
    </div>
  )
}
