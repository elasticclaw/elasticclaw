import { HomeShell } from "@/components/home-shell"
import { CHAT_PAGES } from "@/lib/chat-route"

/** AI Chat: /chat is the conversation, /chat/<page> the module's other pages. */
export function generateStaticParams() {
  return [{ parts: [] }, ...CHAT_PAGES.map((page) => ({ parts: [page] }))]
}

export default function ChatPage() {
  return <HomeShell />
}
