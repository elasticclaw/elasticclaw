"use client"

import { BarChart3, FileText, FlaskConical, Lightbulb } from "lucide-react"
import { cn } from "@/lib/utils"

export const chatModes = [
  { id: "explore_idea", name: "Explore idea", icon: Lightbulb, description: "Turn a user problem into feature ideas, grounded in what the data and docs already say." },
  { id: "validate_hypothesis", name: "Validate hypothesis", icon: FlaskConical, description: "Shape a testable hypothesis with a metric, today's baseline and a target." },
  { id: "ask_the_data", name: "Ask the data", icon: BarChart3, description: "Ask a plain question, get numbers and where they came from." },
  { id: "write_brief", name: "Write brief", icon: FileText, description: "Turn a conversation into a brief, then into a ticket or a page." },
] as const

export type ChatMode = typeof chatModes[number]["id"]

export function ModeCards({ mode, examples, onSelect }: { mode: ChatMode | null; examples: Partial<Record<ChatMode, string>>; onSelect: (mode: ChatMode) => void }) {
  return (
    <div className="grid grid-cols-[repeat(auto-fit,minmax(190px,1fr))] gap-3">
      {chatModes.map(({ id, name, description }) => (
        <button key={id} type="button" aria-pressed={mode === id} onClick={() => onSelect(id)} className={cn("flex flex-col gap-1.5 rounded-[10px] border bg-card px-4 py-3.5 text-left transition-colors hover:bg-accent focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring", mode === id ? "border-foreground" : "border-border")}>
          <h2 className="font-medium">{name}</h2>
          <p className="text-xs leading-[1.45] text-muted-foreground">{description}</p>
          {examples[id] && <p className="text-xs italic leading-[1.45] text-[#a3a3a3]">“{examples[id]}”</p>}
        </button>
      ))}
    </div>
  )
}
