"use client"

import type { ReactNode } from "react"
import { ArrowUp, Square } from "lucide-react"
import { Button } from "@/components/ui/button"

export function ChatComposer({ value, onChange, onSend, onCancel, streaming, disabled, toolbar, placeholder = "Ask anything..." }: {
  toolbar?: ReactNode
  placeholder?: string
  value: string
  onChange: (value: string) => void
  onSend: () => void
  onCancel: () => void
  streaming: boolean
  disabled?: boolean
}) {
  return (
    <div className="flex flex-col gap-2 rounded-[10px] border border-border bg-card p-3">
      <textarea aria-label="Message" rows={2} placeholder={placeholder} value={value} onChange={(event) => onChange(event.target.value)} disabled={disabled || streaming}
        onKeyDown={(event) => {
          if (event.key === "Enter" && !event.shiftKey && !event.nativeEvent.isComposing) {
            event.preventDefault()
            if (value.trim() && !disabled && !streaming) onSend()
          }
        }} className="field-sizing-content max-h-60 min-h-[42px] w-full resize-none bg-transparent text-sm leading-normal outline-none disabled:opacity-60" />
      <div className="flex items-center gap-2">
        {toolbar}
        <div className="ml-auto flex items-center gap-2">
          <span className="text-right text-[11px] text-muted-foreground max-sm:hidden">Enter to send · Shift+Enter for a new line</span>
          {streaming ? <Button size="icon" variant="outline" onClick={onCancel} className="size-8 rounded-full" aria-label="Cancel response"><Square className="size-3" /></Button> :
            <Button disabled={disabled || !value.trim()} onClick={onSend} size="icon" className="size-8 rounded-full" aria-label="Send message"><ArrowUp className="size-4" /></Button>}
        </div>
      </div>
    </div>
  )
}
