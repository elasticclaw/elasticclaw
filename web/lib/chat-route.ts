// AI Chat routes: /chat is the conversation (?thread=<id> opens a saved one),
// /chat/<page> the module's other pages. Those keep the ?thread query so the
// open conversation survives a visit to them.

export const CHAT_PAGES = ["artifacts", "sources", "templates"] as const
export type ChatPage = "chat" | (typeof CHAT_PAGES)[number]

export function chatPageFromPath(pathname: string): ChatPage {
  const page = pathname.match(/^\/chat\/([^/]+)/)?.[1]
  return CHAT_PAGES.find((name) => name === page) ?? "chat"
}

export function chatPath(page: ChatPage = "chat", thread = ""): string {
  const path = page === "chat" ? "/chat/" : `/chat/${page}/`
  return thread ? `${path}?thread=${encodeURIComponent(thread)}` : path
}
