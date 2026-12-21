"use client"

import { Search, X, ChevronDown } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { ScrollArea } from "@/components/ui/scroll-area"
import { ClawCard } from "@/components/claw-card"
import { SidebarNavItem, SidebarSection } from "@/components/app-shell"
import { useIsMobile } from "@/hooks/use-mobile"
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu"
import type { Claw } from "@/lib/types"
import { AgentStateChip } from "@/components/ds/agent-state-chip"
import { AGENT_SECTION, agentSection, type AgentSectionName } from "@/components/ds/agent-section"
import {
  DndContext,
  closestCenter,
  PointerSensor,
  useSensor,
  useSensors,
  DragEndEvent,
  DragOverlay,
  DragStartEvent,
  CollisionDetection,
} from "@dnd-kit/core"
import {
  SortableContext,
  useSortable,
  verticalListSortingStrategy,
  arrayMove,
} from "@dnd-kit/sortable"
import { CSS } from "@dnd-kit/utilities"
import { memo, useState, useCallback, useMemo } from "react"

type TagFilter = string

interface SidebarProps {
  claws: Claw[]
  pinnedClaws: Claw[]
  allClawIds: string[]
  agentSections: Map<string, AgentSectionName>
  selectedClawId: string | null
  onSelectClaw: (id: string) => void
  onTogglePin: (id: string) => void
  onReorderClaws: (ids: string[]) => void
  searchQuery: string
  onSearchChange: (query: string) => void
  allTags: string[]
  /** First load in flight: the agent sections would only show their empty hints. */
  loading?: boolean
  activeTagFilters: TagFilter[]
  onAddTagFilter: (filter: TagFilter) => void
  onRemoveTagFilter: (filter: TagFilter) => void
  onClearTagFilters: () => void
  /** Per-claw "current tool" one-liners for the second row line. */
  activityLines?: Record<string, string>
  /**
   * Per-claw subagent one-liners. Absent for any claw whose loaded message
   * window cannot cover the current turn — the count would undercount, so the
   * line is omitted rather than guessed (see lib/subagents.ts).
   */
  subagentLines?: Record<string, string>
  /** True on the Board page: no agent is open. */
  boardActive: boolean
  onSelectBoard: () => void
}

/** Thin wrapper that gives ClawCard sortable DnD powers */
const SortableClawCard = memo(function SortableClawCard({
  claw,
  isSelected,
  onSelectClaw,
  onTogglePin,
  activityLine,
  subagentLine,
}: {
  claw: Claw
  isSelected: boolean
  onSelectClaw: (id: string) => void
  onTogglePin: (id: string) => void
  activityLine?: string
  subagentLine?: string
}) {
  const { attributes, listeners, setNodeRef, transform, transition, isDragging } =
    useSortable({ id: claw.id })

  const style = {
    transform: CSS.Transform.toString(transform),
    transition,
    opacity: isDragging ? 0.4 : 1,
    cursor: isDragging ? "grabbing" : undefined,
  }
  const handleClick = useCallback(() => onSelectClaw(claw.id), [claw.id, onSelectClaw])
  const handleTogglePin = useCallback((event: React.MouseEvent) => { event.stopPropagation(); onTogglePin(claw.id) }, [claw.id, onTogglePin])
  const stateChip = useMemo(
    () => (
      <AgentStateChip
        status={claw.llm_limited_until ? "paused" : claw.status}
        isStreaming={claw.llm_limited_until ? false : claw.isStreaming}
        // Sidebar rows carry the state as plain colored text, no pill.
        className="px-0 text-[9px] tracking-[0.06em]"
        style={{ backgroundColor: "transparent" }}
      />
    ),
    [claw.status, claw.isStreaming, claw.llm_limited_until]
  )

  return (
    <div ref={setNodeRef} style={style} {...attributes} {...listeners} className="w-full min-w-0">
      <ClawCard
        claw={claw}
        isSelected={isSelected}
        onClick={handleClick}
        onTogglePin={handleTogglePin}
        activityLine={activityLine}
        subagentLine={subagentLine}
        stateChip={stateChip}
      />
    </div>
  )
})

/**
 * The Factory module sidebar: the Board link, then every agent grouped by
 * section. Rendered inside AppShell, which owns the frame and the title.
 */
export const FactorySidebar = memo(function FactorySidebar({
  claws,
  pinnedClaws,
  allClawIds,
  agentSections,
  selectedClawId,
  onSelectClaw,
  onTogglePin,
  onReorderClaws,
  searchQuery,
  onSearchChange,
  allTags,
  loading = false,
  activeTagFilters,
  onAddTagFilter,
  onRemoveTagFilter,
  onClearTagFilters,
  activityLines,
  subagentLines,
  boardActive,
  onSelectBoard,
}: SidebarProps) {
  const [activeDragClaw, setActiveDragClaw] = useState<Claw | null>(null)

  // On touch/mobile a 6px activation would steal one-finger scrolling, so
  // reordering requires a press-and-hold instead. Desktop keeps the 6px
  // distance so clicks pass through.
  const isMobile = useIsMobile()
  const sensors = useSensors(
    useSensor(PointerSensor, {
      activationConstraint: isMobile
        ? { delay: 350, tolerance: 8 }
        : { distance: 6 },
    })
  )

  function handleDragStart(event: DragStartEvent) {
    const allVisible = [...pinnedClaws, ...claws]
    const found = allVisible.find((c) => c.id === event.active.id)
    setActiveDragClaw(found ?? null)
  }

  // Pinned and unpinned agents share a section's SortableContext, but reordering
  // across that boundary is rejected in handleDragEnd. Left to dnd-kit's default
  // collision detection, the list still previews the move while dragging and only
  // snaps back on drop — a confusing refusal with no visible cue. Filtering out
  // cross-pinned drop targets up front keeps the list from moving at all when the
  // drag can't succeed, so there's nothing to snap back from.
  const collisionDetectionForClaws: CollisionDetection = useCallback((args) => {
    const activeClaw = [...pinnedClaws, ...claws].find((claw) => claw.id === args.active.id)
    if (!activeClaw) return closestCenter(args)
    const activePinned = pinnedClaws.some((claw) => claw.id === args.active.id)
    const sectionFor = (candidate: Claw) => agentSections.get(candidate.id) ?? agentSection(candidate, { isWaitingOnYou: false })
    const activeSection = sectionFor(activeClaw)
    const allowed = args.droppableContainers.filter((container) => {
      const overClaw = [...pinnedClaws, ...claws].find((claw) => claw.id === container.id)
      return container.id === args.active.id || Boolean(overClaw && sectionFor(overClaw) === activeSection && pinnedClaws.some((claw) => claw.id === overClaw.id) === activePinned)
    })
    return closestCenter({ ...args, droppableContainers: allowed })
  }, [agentSections, claws, pinnedClaws])

  function handleDragEnd(event: DragEndEvent) {
    setActiveDragClaw(null)
    const { active, over } = event
    if (!over || active.id === over.id) return

    const visible = [...pinnedClaws, ...claws.filter((c) => !pinnedClaws.some((p) => p.id === c.id))]
    const activeClaw = visible.find((c) => c.id === active.id)
    const overClaw = visible.find((c) => c.id === over.id)
    if (!activeClaw || !overClaw) return
    const sectionFor = (candidate: Claw) => agentSections.get(candidate.id) ?? agentSection(candidate, { isWaitingOnYou: false })
    const section = sectionFor(activeClaw)
    if (section !== sectionFor(overClaw)) return
    if (activeClaw.pinned !== overClaw.pinned) return

    const ids = visible.filter((candidate) => sectionFor(candidate) === section).map((candidate) => candidate.id)
    const reordered = arrayMove(ids, ids.indexOf(active.id as string), ids.indexOf(over.id as string))
    const order = allClawIds.slice()
    let next = 0
    const rewritten = order.map((id) => ids.includes(id) ? reordered[next++] : id)
    onReorderClaws(rewritten)
  }

  const allClaws = useMemo(
    () => [...pinnedClaws, ...claws.filter(c => !pinnedClaws.find(p => p.id === c.id))],
    [pinnedClaws, claws]
  )

  const sections = useMemo(() => (["attention", "working", "offline"] as AgentSectionName[])
    .map((key) => ({
      key,
      meta: AGENT_SECTION[key],
      items: allClaws
        .filter((candidate) => agentSections.get(candidate.id) === key)
        .sort((a, b) => Number(b.pinned) - Number(a.pinned)),
    }))
    // ids computed here so SortableContext gets a stable array — a fresh one
    // per render re-renders every useSortable row through context.
    .map((section) => ({ ...section, ids: section.items.map((candidate) => candidate.id) })), [allClaws, agentSections])

  return (
    <>
      <div className="flex flex-col gap-2 px-2.5 pt-2.5">
        <div className="relative">
          <Search className="absolute left-2.5 top-1/2 -translate-y-1/2 size-4 text-muted-foreground" />
          <Input
            aria-label="Filter agents"
            placeholder="Filter by name or workflow..."
            value={searchQuery}
            onChange={(e) => onSearchChange(e.target.value)}
            className="pl-8 h-8 text-[13px] bg-background"
          />
        </div>

        {(allTags.length > 0 || activeTagFilters.length > 0) && (
        <div className="flex items-center gap-1.5 flex-wrap">
          {allTags.length > 0 && (
            <DropdownMenu>
              <DropdownMenuTrigger asChild>
                <Button variant="outline" size="sm" className="h-[26px] text-xs gap-1">
                  <span>Tags</span>
                  <ChevronDown className="size-3" />
                </Button>
              </DropdownMenuTrigger>
              <DropdownMenuContent align="start" className="w-48">
                {allTags.map((tag) => {
                  const isActive = activeTagFilters.includes(tag)
                  return (
                    <DropdownMenuItem
                      key={tag}
                      className="text-xs"
                      onClick={() => isActive ? onRemoveTagFilter(tag) : onAddTagFilter(tag)}
                    >
                      <span className={isActive ? "font-medium" : ""}>{tag}</span>
                      {isActive && <span className="ml-auto text-muted-foreground">✓</span>}
                    </DropdownMenuItem>
                  )
                })}
              </DropdownMenuContent>
            </DropdownMenu>
          )}

          {activeTagFilters.map((tag) => (
            <span
              key={tag}
              title={tag}
              className="inline-flex h-5 max-w-[150px] items-center gap-1 rounded-[10px] border border-border bg-[#141414] px-2 text-[11px]"
            >
              <span className="truncate">{tag}</span>
              <button
                onClick={() => onRemoveTagFilter(tag)}
                aria-label={`Remove ${tag} filter`}
                className="flex-shrink-0 hover:text-destructive"
              >
                <X className="size-3" />
              </button>
            </span>
          ))}

          {activeTagFilters.length > 1 && (
            <button
              onClick={onClearTagFilters}
              className="text-xs text-muted-foreground hover:text-foreground"
            >
              Clear all
            </button>
          )}
        </div>
        )}
      </div>

      <DndContext
        sensors={sensors}
        collisionDetection={collisionDetectionForClaws}
        onDragStart={handleDragStart}
        onDragEnd={handleDragEnd}
      >
        <ScrollArea className="flex-1 min-h-0 min-w-0 overflow-x-hidden [&>[data-slot=scroll-area-viewport]>div]:!block [&>[data-slot=scroll-area-viewport]>div]:!w-full [&>[data-slot=scroll-area-viewport]>div]:!min-w-0">
          <div className="flex w-full min-w-0 flex-col gap-2 overflow-hidden px-2 py-2.5">
            <SidebarSection label="Overview">
              <SidebarNavItem active={boardActive} onClick={onSelectBoard}>Board</SidebarNavItem>
            </SidebarSection>
            {!loading && sections.map(({ key, meta, items, ids }) => (
              <SidebarSection key={key} label={meta.label} count={items.length}>
                {items.length === 0 ? <p className="px-2 py-1 text-xs text-muted-foreground">{meta.empty}</p> :
                  <SortableContext items={ids} strategy={verticalListSortingStrategy}>
                    {items.map((candidate) => <SortableClawCard key={candidate.id} claw={candidate} isSelected={candidate.id === selectedClawId} onSelectClaw={onSelectClaw} onTogglePin={onTogglePin} activityLine={activityLines?.[candidate.id]} subagentLine={subagentLines?.[candidate.id]} />)}
                  </SortableContext>}
              </SidebarSection>
            ))}
          </div>
        </ScrollArea>

        {/* Drag overlay — ghost row that follows the cursor */}
        <DragOverlay>
          {activeDragClaw ? (
            <div className="rounded-md bg-card opacity-90 shadow-xl">
              <ClawCard
                claw={activeDragClaw}
                isSelected={activeDragClaw.id === selectedClawId}
                onClick={() => {}}
                onTogglePin={() => {}}
                showPinButton={false}
              />
            </div>
          ) : null}
        </DragOverlay>
      </DndContext>
    </>
  )
})
