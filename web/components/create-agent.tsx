"use client"

import { useCallback, useEffect, useState } from "react"
import { X } from "lucide-react"
import { Button } from "@/components/ui/button"
import { WorkflowName } from "@/components/workflow-name"
import { fetchWorkspaces, type Workflow } from "@/lib/api"

async function fetchManualWorkflows() {
  const workspaces = await fetchWorkspaces()
  return workspaces
    .flatMap((workspace) => workspace.workflows || [])
    .filter((workflow) => workflow.enableManualTrigger)
}

export interface CreateAgent {
  /** False until at least one workflow allows a manual trigger. */
  available: boolean
  loading: boolean
  launch: () => void
  /** The workflow picker overlay; render it once, anywhere. */
  picker: React.ReactNode
}

/**
 * The "Create Agent" action: a single manual workflow opens straight away,
 * several go through a picker. `clawCount` re-warms the cache when a trigger
 * adds an agent.
 */
export function useCreateAgent(clawCount: number, onSelectWorkflow: (workflow: Workflow) => void): CreateAgent {
  const [workflows, setWorkflows] = useState<Workflow[]>([])
  const [showPicker, setShowPicker] = useState(false)
  const [loading, setLoading] = useState(false)

  const launch = useCallback(async () => {
    setLoading(true)
    let latest = workflows
    try {
      latest = await fetchManualWorkflows()
      setWorkflows(latest)
    } catch (err) {
      console.error("[create-agent] fetchWorkflows error:", err)
      if (latest.length === 0) return
    } finally {
      setLoading(false)
    }
    if (latest.length === 1) onSelectWorkflow(latest[0])
    else setShowPicker(true)
  }, [workflows, onSelectWorkflow])

  // Warm the manual-trigger workflow cache from persisted workspaces.
  useEffect(() => {
    let cancelled = false
    let attempts = 0
    const load = async () => {
      try {
        const manual = await fetchManualWorkflows()
        if (!cancelled) setWorkflows(manual)
      } catch (err) {
        if (cancelled) return
        console.error("[create-agent] fetchWorkflows error (attempt", attempts + 1, "):", err)
        attempts++
        if (attempts < 3) setTimeout(load, attempts * 500)
      }
    }
    load()
    return () => { cancelled = true }
  }, [clawCount])

  return {
    available: workflows.length > 0,
    loading,
    launch,
    picker: showPicker ? (
      <WorkflowPickerOverlay
        workflows={workflows}
        onSelect={(workflow) => {
          onSelectWorkflow(workflow)
          setShowPicker(false)
        }}
        onClose={() => setShowPicker(false)}
      />
    ) : null,
  }
}

/** Keyboard-accessible workflow picker. Closes on Escape and on click outside. */
function WorkflowPickerOverlay({
  workflows,
  onSelect,
  onClose,
}: {
  workflows: Workflow[]
  onSelect: (workflow: Workflow) => void
  onClose: () => void
}) {
  useEffect(() => {
    const handleKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape") onClose()
    }
    document.addEventListener("keydown", handleKeyDown)
    return () => document.removeEventListener("keydown", handleKeyDown)
  }, [onClose])

  return (
    <div
      className="fixed inset-0 z-50 flex items-center justify-center bg-black/50"
      onClick={(e) => {
        if (e.target === e.currentTarget) onClose()
      }}
    >
      <div className="bg-card border border-border rounded-lg shadow-lg w-[360px] max-w-[95vw] max-h-[90vh] overflow-y-auto">
        <div className="flex items-center justify-between p-3 border-b border-border">
          <h3 className="text-sm font-medium">Select Workflow</h3>
          <Button variant="ghost" size="icon" className="size-7" onClick={onClose}>
            <X className="size-4" />
          </Button>
        </div>
        <div className="p-2 space-y-1">
          {workflows.length === 0 ? (
            <div className="px-3 py-4 text-sm text-muted-foreground">
              No manual workflows are available.
            </div>
          ) : workflows.map((workflow) => (
            <button
              key={`${workflow.workspaceName}/${workflow.name}`}
              className="w-full text-left px-3 py-2 text-sm rounded hover:bg-accent transition-colors"
              onClick={() => onSelect(workflow)}
            >
              <div className="font-medium">
                <WorkflowName name={workflow.name} />
              </div>
              <div className="text-xs text-muted-foreground truncate" title={workflow.workspaceName}>
                {workflow.workspaceName}
              </div>
            </button>
          ))}
        </div>
      </div>
    </div>
  )
}
