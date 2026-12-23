"use client"

import { useEffect, useRef, useState } from "react"
import { Check, Loader2 } from "lucide-react"
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { fetchAIChatArtifactKit, type AIChatArtifactKit } from "@/lib/api"
import { getHubUrl } from "@/lib/hub-url"
import { cn } from "@/lib/utils"
import { kitTemplates, templatePreviewExpired } from "./artifact-kit"

type PickerProps = {
  open: boolean
  onOpenChange: (open: boolean) => void
  workspace: string
  kit?: AIChatArtifactKit
  value: string
  includeAuto: boolean
  title: string
  description: string
  onSelect: (value: string) => void
}

export function TemplatePicker({ open, onOpenChange, title, description, ...props }: PickerProps) {
  return <Dialog open={open} onOpenChange={onOpenChange}>
    <DialogContent className="sm:max-w-[720px]">
      <DialogHeader><DialogTitle>{title}</DialogTitle><DialogDescription>{description}</DialogDescription></DialogHeader>
      {open && <TemplateOptions key={props.workspace} {...props} title={title} className="grid max-h-[65vh] gap-3 overflow-y-auto p-1 sm:grid-cols-2" onSelect={(value) => { props.onSelect(value); onOpenChange(false) }} />}
    </DialogContent>
  </Dialog>
}

// Mount on each open so previews always get fresh capabilities and aborted
// requests cannot replace a later workspace's options.
export function TemplateOptions({ workspace, kit, value, includeAuto, title, onSelect, disabled, className }: Omit<PickerProps, "open" | "onOpenChange" | "description"> & { disabled?: boolean; className?: string }) {
  const [focused, setFocused] = useState(value)
  const [fresh, setFresh] = useState<AIChatArtifactKit>()
  const [failed, setFailed] = useState(false)
  useEffect(() => {
    const controller = new AbortController()
    fetchAIChatArtifactKit(workspace, controller.signal).then(
      (kit) => { if (!controller.signal.aborted) setFresh(kit) },
      () => { if (!controller.signal.aborted) setFailed(true) },
    )
    return () => controller.abort()
  }, [workspace])
  const loading = !fresh && !failed
  // Keep choices aligned with the catalog used to validate the conversation pin.
  const options = [
    ...(includeAuto ? [{ id: "", name: "Auto", description: "Picks a template when the request fits one, otherwise none.", builtIn: true }] : []),
    { id: "free", name: "Free", description: "No template. The design system still applies.", builtIn: true },
    ...kitTemplates(kit).map((template) => ({ ...template, builtIn: false })),
  ]
  // Arrow keys only move focus; aria-checked reflects the committed value, which
  // changes on click, Enter or Space.
  const checked = options.some((option) => option.id === value) ? value : options[0].id
  const tabStop = options.some((option) => option.id === focused) ? focused : checked
  return <div role="radiogroup" aria-label={title} onKeyDown={(event) => {
    if (!["ArrowRight", "ArrowDown", "ArrowLeft", "ArrowUp", "Home", "End"].includes(event.key)) return
    const buttons = Array.from(event.currentTarget.querySelectorAll<HTMLButtonElement>('[role="radio"]'))
    const index = buttons.indexOf(event.target as HTMLButtonElement)
    if (index < 0) return
    event.preventDefault()
    const next = event.key === "Home" ? 0 : event.key === "End" ? buttons.length - 1 : (index + (event.key === "ArrowRight" || event.key === "ArrowDown" ? 1 : -1) + buttons.length) % buttons.length
    buttons[next].focus()
    setFocused(options[next].id)
  }} className={className}>
    {options.map((option) => {
      const preview = fresh?.templates.find((template) => template.id === option.id)?.previewUrl
      return <button key={option.id} type="button" role="radio" aria-checked={checked === option.id} disabled={disabled} tabIndex={tabStop === option.id ? 0 : -1} onFocus={() => setFocused(option.id)} onClick={() => onSelect(option.id)} className={cn("flex flex-col justify-start overflow-hidden rounded-[10px] border bg-card text-left text-[13px] transition-colors hover:bg-accent focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring disabled:pointer-events-none disabled:opacity-60", checked === option.id ? "border-foreground" : "border-border")}>
        {!option.builtIn && preview && !templatePreviewExpired(preview) ? <TemplateThumbnail src={preview} title={option.name} className="border-b border-border" /> : <span aria-hidden="true" className="flex aspect-[16/10] w-full items-center justify-center border-b border-border bg-muted font-mono text-xs text-muted-foreground dark:bg-[#141414]">{option.builtIn ? option.name : loading ? <Loader2 className="size-5 animate-spin" /> : "No preview"}</span>}
        <span className="flex flex-col gap-1 px-4 py-3.5">
          <span className="flex items-center gap-2"><span className="min-w-0 flex-1 font-medium">{option.name}</span>{checked === option.id && <Check className="size-3.5 shrink-0 text-green-600 dark:text-green-400" aria-hidden="true" />}</span>
          <span className="line-clamp-2 text-xs leading-[1.45] text-muted-foreground">{option.description}</span>
        </span>
      </button>
    })}
  </div>
}

export function TemplateThumbnail({ src, title, className = "rounded-lg border" }: { src: string; title: string; className?: string }) {
  const wrapper = useRef<HTMLDivElement>(null)
  const [scale, setScale] = useState(0.25)
  useEffect(() => {
    if (!wrapper.current || typeof ResizeObserver === "undefined") return
    const observer = new ResizeObserver(([entry]) => { if (entry) setScale(entry.contentRect.width / 1280) })
    observer.observe(wrapper.current)
    return () => observer.disconnect()
  }, [])
  return <div ref={wrapper} className={cn("relative aspect-[16/10] w-full overflow-hidden bg-white", className)}>
    <iframe src={`${getHubUrl()}${src}`} title={title} sandbox="allow-scripts" loading="lazy" referrerPolicy="no-referrer" tabIndex={-1} aria-hidden="true" className="pointer-events-none absolute left-0 top-0 h-[800px] w-[1280px] origin-top-left border-0" style={{ transform: `scale(${scale})` }} />
  </div>
}
