"use client"

import { useEffect, useEffectEvent, useRef, useState } from "react"
import { useSearchParams } from "next/navigation"
import { ApiError, dismissAIChatTicketAttempt, cancelAIChatTurn, createAIChatThread, fetchAIChatThread, streamAIChatTurn, streamAIChatAction, type AIChatArtifactRequest, type AIChatActionRequest, type AIChatTicketRequest, type AIChatAnswers, type AIChatAnswersSummary, type AIChatStepAnswers, type AIChatConversation, type AIChatThread, type AIChatMessage } from "@/lib/api"
import type { ChatMode } from "./mode-cards"
import { summarizeInterview, applyStreamEvent, type StreamTurn } from "./stream-turn"
import { effectivePin } from "./artifact-kit"
import { chatPath } from "@/lib/chat-route"
import { useChatSources } from "./use-chat-sources"

// `rejected` marks a message the hub refused before starting a turn (an HTTP
// error such as 429): it was never sent, so it must be resent, not retried.
type TurnError = { action?: AIChatActionRequest; answers?: AIChatAnswers; answersSummary?: AIChatAnswersSummary; message: string; text: string; retry: boolean; rejected?: boolean; afterMessageId?: string }

const unfinishedStatuses = ["error", "cancelled", "interrupted", "limit"]

const unfinishedNotices: Record<string, string> = {
  cancelled: "You stopped this response.",
  interrupted: "The connection dropped before this response finished.",
  limit: "The last response reached its turn limit.",
}

// A first answer whose connection dropped before any output is retried once.
// The set outlives a remount, so reopening the thread does not retry it again.
const autoRetried = new Set<string>()
const AUTO_RETRY_WINDOW_MS = 2 * 60 * 1000
const STOP_TIMEOUT_MS = 5000

// A Stop blocks the automatic retry on its thread for the retry window, even
// when the hub never heard the Stop, the page reloads, or another tab opens it.
const stoppedAt = new Map<string, number>()
const stopStorageKey = (threadId: string) => `ai-chat-stopped:${threadId}`
function rememberStop(threadId: string) {
  stoppedAt.set(threadId, Date.now())
  try { localStorage.setItem(stopStorageKey(threadId), String(Date.now())) } catch { /* memory only */ }
}
function forgetStop(threadId: string) {
  stoppedAt.delete(threadId)
  try { localStorage.removeItem(stopStorageKey(threadId)) } catch { /* memory only */ }
}
function recentlyStopped(threadId: string) {
  let at = stoppedAt.get(threadId) ?? 0
  try { at = Math.max(at, Number(localStorage.getItem(stopStorageKey(threadId))) || 0) } catch { /* memory only */ }
  return Date.now() - at < AUTO_RETRY_WINDOW_MS
}

// The composer's template pin, per thread, for the life of the page.
const threadPins = new Map<string, string>()

// randomUUID needs a secure context; a hub served over plain http still needs a key.
export function newActionKey() {
  if (typeof crypto.randomUUID === "function") return crypto.randomUUID()
  return Array.from(crypto.getRandomValues(new Uint8Array(16)), (byte) => byte.toString(16).padStart(2, "0")).join("")
}

function isUnfinishedReply(message: AIChatMessage | undefined) {
  return message?.role === "assistant" && unfinishedStatuses.includes(message.status)
}

function reconcileError(error: TurnError | null, messages: AIChatMessage[]): TurnError | null {
  const last = messages[messages.length - 1]
  if (!error || error.rejected || last?.role !== "assistant" || last.id === error.afterMessageId) return error
  if (last.status === "completed" || last.blocks?.some((block) => block.type === "action" && block.kind === "ticket" && block.state !== "working")) return null
  return isUnfinishedReply(last) ? { ...error, retry: true, answers: undefined, answersSummary: undefined } : error
}

function errorMessage(error: unknown, fallback: string) {
  return error instanceof Error ? error.message : fallback
}

// Owns the open conversation: loading a thread, cross-tab sync, and sending or
// cancelling turns. Every async result is checked against the stale-response
// guards below before it touches the screen.
export function useConversation() {
  const requestedThread = useSearchParams().get("thread") ?? ""
  const threadRef = useRef("")
  const loadedThread = useRef("")
  // Guards against stale responses: `generation` changes whenever the visible
  // conversation is replaced; `syncRevision` whenever a newer thread sync or
  // turn starts.
  const active = useRef<AbortController | null>(null)
  const activeTurn = useRef<StreamTurn | null>(null)
  const stopRequested = useRef(false)
  const generation = useRef(0)
  const syncRevision = useRef(0)
  // The syncRevision of the last thread sync shown on screen.
  const shownSync = useRef(0)
  const sending = useRef(false)
  const [thread, setThread] = useState<AIChatThread | null>(null)
  const [messages, setMessages] = useState<AIChatMessage[]>([])
  const [templatePin, setTemplatePin] = useState("")
  const [draft, setDraft] = useState("")
  const [streaming, setStreaming] = useState(false)
  const [reading, setReading] = useState("")
  const [loadingThread, setLoadingThread] = useState(!!requestedThread)
  const [loadError, setLoadError] = useState("")
  const [turnError, setTurnError] = useState<TurnError | null>(null)
  const [mode, setMode] = useState<ChatMode | null>(null)
  const { current, data, setWorkspace, refresh } = useChatSources(threadRef, () => { setMode(null); setTemplatePin("") })
  const pin = effectivePin(templatePin, data?.artifactKit)

  const isSameConversation = (version: number) => version === generation.current
  const isLatestSync = (revision: number) => revision === syncRevision.current
  const hasNewerSyncShown = (revision: number) => shownSync.current > revision
  const isAlreadyOpen = (id: string) => id === loadedThread.current && (!!id || !threadRef.current)

  // Drops the visible conversation and invalidates every in-flight request.
  const resetConversation = (threadId = "") => {
    active.current?.abort()
    const version = ++generation.current
    syncRevision.current++
    sending.current = false
    threadRef.current = threadId
    loadedThread.current = ""
    setThread(null)
    setMessages([])
    setDraft("")
    setTemplatePin("")
    setMode(null)
    setStreaming(false)
    setReading("")
    setTurnError(null)
    setLoadError("")
    setLoadingThread(!!threadId)
    return version
  }

  const syncThread = async (id: string) => {
    const version = generation.current
    const revision = ++syncRevision.current
    const saved = await fetchAIChatThread(id)
    if (!isSameConversation(version) || !isLatestSync(revision) || sending.current) return
    shownSync.current = revision
    showThread(saved)
    setTurnError((error) => reconcileError(error, saved.messages))
    return saved
  }

  // Whichever of the initial load or a cross-tab sync lands first completes
  // opening the thread; later syncs only refresh its messages.
  const showThread = ({ thread, messages }: AIChatConversation) => {
    if (loadedThread.current !== thread.id) {
      loadedThread.current = thread.id
      setWorkspace(thread.workspace)
      setMode(thread.mode as ChatMode)
      setTemplatePin(threadPins.get(thread.id) ?? "")
      setLoadError("")
      setLoadingThread(false)
    }
    setThread(thread)
    setMessages(messages)
  }

  const showLoadError = (error: unknown) => {
    setLoadError(errorMessage(error, "Unable to load conversation."))
    setLoadingThread(false)
  }

  const openThread = useEffectEvent((id: string) => {
    if (isAlreadyOpen(id)) return
    const version = resetConversation(id)
    if (!id) return
    const controller = new AbortController()
    const isCurrent = () => !controller.signal.aborted && isSameConversation(version)
    const revision = syncRevision.current
    fetchAIChatThread(id, controller.signal).then(
      // A newer cross-tab sync already on screen wins over this late answer.
      (loaded) => { if (isCurrent() && !hasNewerSyncShown(revision)) showThread(loaded) },
      (error: unknown) => { if (isCurrent() && !hasNewerSyncShown(revision)) showLoadError(error) },
    )
    return () => controller.abort()
  })

  // Another tab (or the sidebar) changed this thread.
  const onThreadUpdated = useEffectEvent((id: string) => {
    if (id === threadRef.current && !sending.current) syncThread(id).catch(() => {})
  })

  // Navigating to another thread must drop the visible one before loading it.
  // eslint-disable-next-line react-hooks/set-state-in-effect
  useEffect(() => openThread(requestedThread), [requestedThread])

  useEffect(() => () => { generation.current++; active.current?.abort() }, [])

  useEffect(() => {
    let timer: ReturnType<typeof setTimeout> | undefined
    const listener = (event: Event) => {
      const id = (event as CustomEvent<{ threadId: string }>).detail.threadId
      if (id !== threadRef.current || sending.current) return
      clearTimeout(timer)
      timer = setTimeout(() => onThreadUpdated(id), 300)
    }
    window.addEventListener("ai-chat-thread-updated", listener)
    return () => { clearTimeout(timer); window.removeEventListener("ai-chat-thread-updated", listener) }
  }, [])

  const newChat = () => {
    resetConversation()
    if (window.location.pathname + window.location.search !== chatPath()) window.history.pushState(null, "", chatPath())
    refresh()
  }

  const selectWorkspace = (workspace: string) => {
    setWorkspace(workspace)
    setTemplatePin("")
    setMode(null)
  }

  const pinTemplate = (value: string) => {
    setTemplatePin(value)
    if (threadRef.current) threadPins.set(threadRef.current, value)
  }

  const openCreatedThread = (created: AIChatThread) => {
    if (templatePin) threadPins.set(created.id, templatePin)
    threadRef.current = created.id
    loadedThread.current = created.id
    setThread(created)
    setWorkspace(created.workspace)
    setMode(created.mode as ChatMode)
    window.history.replaceState(null, "", chatPath("chat", created.id))
  }

  const canStartTurn = (text: string, retry: boolean) => !sending.current && !streaming && (retry || !!text.trim())

  const startTurn = () => {
    sending.current = true
    syncRevision.current++
    const controller = new AbortController()
    active.current = controller
    stopRequested.current = false
    setStreaming(true)
    setTurnError(null)
    return controller
  }

  // Creates the thread on the first message, then streams the reply into it.
  const streamTurn = async (turn: StreamTurn, workspace: string, signal: AbortSignal, isCurrent: () => boolean) => {
    if (!turn.threadId) {
      const created = await createAIChatThread(workspace, mode ?? "explore_idea", signal)
      if (!isCurrent()) return
      openCreatedThread(created)
      turn.threadId = created.id
    }
    const onEvent = (event: string, payload: Record<string, unknown>) => {
      if (isCurrent()) applyStreamEvent(turn, event, payload, { setMessages, setDraft, setReading })
    }
    if (turn.action) await streamAIChatAction(turn.threadId, turn.action, signal, onEvent, turn.turnKey)
    else await streamAIChatTurn(turn.threadId, turn.text, turn.retry, signal, onEvent, turn.answers, turn.turnKey, turn.retryOf, turn.artifactTemplate)
  }

  const finishTurn = async (turn: StreamTurn, isCurrent: () => boolean) => {
    if (isCurrent()) sending.current = false
    // Keep streamed content if the connection is unavailable.
    const saved = turn.threadId && isCurrent() ? await syncThread(turn.threadId).catch(() => undefined) : undefined
    // A turn stopped before it started may still be saved as interrupted.
    const last = saved?.messages.at(-1)
    if (stopRequested.current && last) autoRetried.add(last.id)
    if (!isCurrent()) return
    activeTurn.current = null
    sending.current = false
    setStreaming(false)
    setReading("")
    active.current = null
  }

  // `autoRetryOf` marks the automatic retry of that answer, which never clears a
  // Stop or shows a rejection.
  const send = async (text: string, retry = false, answers?: AIChatAnswers, answersSummary?: AIChatAnswersSummary, action?: AIChatActionRequest, autoRetryOf?: string) => {
    const auto = !!autoRetryOf
    if (!data?.configured || !canStartTurn(action ? "action" : answers ? "answers" : text, retry)) return
    if (!auto && threadRef.current) forgetStop(threadRef.current)
    const controller = startTurn()
    const version = generation.current
    const isCurrent = () => isSameConversation(version)
    const turn: StreamTurn = { artifactTemplate: pin || undefined, action, answers, answersSummary, threadId: threadRef.current, text, retry, started: false, assistantId: "", error: "", retryOf: autoRetryOf }
    const afterMessageId = messages[messages.length - 1]?.id
    // Without a random source, Stop falls back to aborting the stream.
    try { turn.turnKey = newActionKey() } catch { /* keyless turn */ }
    activeTurn.current = turn
    try {
      if (action?.kind === "artifact" && action.template === undefined && pin) action = { ...action, template: pin }
      if (action?.kind === "ticket" && !action.actionKey) action = { ...action, actionKey: newActionKey() }
      turn.action = action
      await streamTurn(turn, data.workspace, controller.signal, isCurrent)
      if (turn.error && !stopRequested.current) setTurnError({ action, message: turn.error, text, retry: true, afterMessageId })
    } catch (error) {
      const rejected = error instanceof ApiError && !turn.started
      // After a Stop, a refusal or failure of the stopped turn is expected; an
      // automatic retry that another tab already started is not the user's error.
      if (isCurrent() && !controller.signal.aborted && !stopRequested.current && !(auto && rejected)) {
        setTurnError({ action, message: errorMessage(error, "Unable to send message."), text, retry: turn.started || retry, rejected, afterMessageId, answers: turn.started ? undefined : answers, answersSummary: turn.started ? undefined : answersSummary })
      }
    } finally {
      await finishTurn(turn, isCurrent)
    }
  }

  const answerInterview = (questionSetId: string, steps: AIChatStepAnswers[]) => {
    const interview = messages[messages.length - 1]?.interview
    if (!interview || !("steps" in interview) || interview.answered || interview.questionSetId !== questionSetId) return
    const answers = { questionSetId, steps }
    return send("", false, answers, summarizeInterview(interview, answers))
  }

  const retryTurn = () => send(turnError?.text ?? "", turnError?.retry ?? true, turnError?.answers, turnError?.answersSummary, turnError?.action)

  const cancel = async () => {
    const controller = active.current
    const version = generation.current
    const id = threadRef.current
    const turn = activeTurn.current
    stopRequested.current = true
    const stoppedThread = turn?.threadId || id
    if (stoppedThread) rememberStop(stoppedThread)
    if (turn?.assistantId) autoRetried.add(turn.assistantId)
    // Telling the hub first saves the turn as stopped; a bare abort reads as a
    // dropped connection. The turn key keeps a late stop off the next turn, and
    // the wait is bounded so a stuck request cannot block the abort.
    if (controller && turn?.threadId && turn.turnKey) {
      await Promise.race([cancelAIChatTurn(turn.threadId, turn.turnKey).catch(() => {}), new Promise((resolve) => setTimeout(resolve, STOP_TIMEOUT_MS))])
    }
    // Aborting also covers cancellation before the server acquired a turn slot.
    controller?.abort()
    if (controller || !id) return
    try { await cancelAIChatTurn(id) }
    catch {
      if (isSameConversation(version) && controller === active.current) setTurnError({ message: "Connection lost while cancelling. Reload to check the response.", text: "", retry: true })
    }
  }

  const startArtifact = (action: AIChatArtifactRequest = { kind: "artifact" }) => {
    if (!threadRef.current || thread?.archivedAt) return
    return send("", false, undefined, undefined, action)
  }
  const changeTemplate = (artifactId: string, title: string, template: string) => startArtifact({ kind: "artifact", artifactId, title, template })
  const startTicket = (action: AIChatTicketRequest = { kind: "ticket" }) => {
    if (!threadRef.current || thread?.archivedAt || !data?.actions?.includes("ticket")) return
    return send("", false, undefined, undefined, action)
  }
  const dismissTicket = async (attemptId: string) => {
    const id = threadRef.current
    const version = generation.current
    if (!id || sending.current) throw new Error("Wait for the current response to finish.")
    await dismissAIChatTicketAttempt(id, attemptId)
    if (isSameConversation(version)) await syncThread(id)
  }
  const last = messages[messages.length - 1]
  const resyncPending = useEffectEvent(() => syncThread(threadRef.current))
  useEffect(() => {
    if (streaming || last?.status !== "streaming") return
    let stopped = false
    let attempts = 0
    let timer: ReturnType<typeof setTimeout>
    // A sent ticket mutation may finish after Stop closes the SSE connection.
    const poll = async () => {
      if (stopped || sending.current) return
      attempts++
      try {
        const saved = await resyncPending()
        if (saved && saved.messages.at(-1)?.status !== "streaming") return
      } catch { /* A temporary disconnect should not prevent the next resync. */ }
      if (!stopped && attempts < 20) timer = setTimeout(poll, 2000)
    }
    timer = setTimeout(poll, 2000)
    return () => { stopped = true; clearTimeout(timer) }
  }, [streaming, last?.id, last?.status])
  const canRetry = isUnfinishedReply(last) && !last?.blocks?.some((block) => block.type === "action")
  const retryNotice = canRetry && last ? unfinishedNotices[last.status] ?? "The last response did not finish." : ""

  const autoRetry = useEffectEvent(() => {
    // Only a question's first answer is retried, so repeated drops cannot loop.
    const firstAnswer = messages[messages.length - 2]?.role === "user"
    if (streaming || !data?.configured || !last || !firstAnswer || last.status !== "interrupted" || last.content || last.blocks?.length || autoRetried.has(last.id)) return
    if (Date.now() - last.createdAt > AUTO_RETRY_WINDOW_MS || recentlyStopped(threadRef.current)) return
    autoRetried.add(last.id)
    void send("", true, undefined, undefined, undefined, last.id)
  })
  useEffect(() => autoRetry(), [streaming, data?.configured, last?.id, last?.status])

  return {
    templatePin: pin, setTemplatePin: pinTemplate, changeTemplate,
    requestedThread, thread, messages, draft, setDraft, streaming, reading, loadingThread, loadError, turnError, canRetry, retryNotice,
    mode, setMode, current, data, selectWorkspace, refresh, newChat, send, answerInterview, startArtifact, startTicket, dismissTicket, retryTurn, cancel,
  }
}
