"use client"

import { createContext, useContext, useLayoutEffect, useRef, useState } from "react"
import { createPortal } from "react-dom"
import { useRouter } from "next/navigation"
import { LogOut, Menu, Settings } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Sheet, SheetContent, SheetTitle } from "@/components/ui/sheet"
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu"
import { useBranding } from "@/hooks/use-branding"
import { useFeatureFlag } from "@/hooks/use-feature-flag"
import { useIsMobile } from "@/hooks/use-mobile"
import { signOut } from "@/lib/sign-out"
import { cn } from "@/lib/utils"

/** Modules on the rail. Settings shares the shell but has no rail entry. */
export type ShellModule = "reports" | "factory" | "chat"
export type ShellLocation = ShellModule | "settings"

const iconProps = {
  "aria-hidden": true,
  width: 18,
  height: 18,
  viewBox: "0 0 24 24",
  fill: "none",
  stroke: "currentColor",
  strokeWidth: 1.8,
  strokeLinecap: "round",
  strokeLinejoin: "round",
} as const

function ReportsIcon() {
  return <svg {...iconProps}><path d="M3 3v18h18" /><path d="m7 15 4-5 4 3 5-7" /></svg>
}

function FactoryIcon() {
  return <svg {...iconProps}><path d="M3 21V10l6 4v-4l6 4V4h6v17z" /><path d="M8 17h2M14 17h2" /></svg>
}

function ChatIcon() {
  return <svg {...iconProps}><path d="M12 3l1.9 5.1L19 10l-5.1 1.9L12 17l-1.9-5.1L5 10l5.1-1.9z" /><path d="M19 16v4M17 18h4" /></svg>
}

const MODULES: { id: ShellModule; label: string; icon: () => React.ReactElement }[] = [
  { id: "reports", label: "Reports", icon: ReportsIcon },
  { id: "factory", label: "Factory", icon: FactoryIcon },
  { id: "chat", label: "AI Chat", icon: ChatIcon },
]

/** The modules this user sees: AI Chat only behind its feature flag. */
function useModules() {
  const chatEnabled = useFeatureFlag("ai-chat")
  return chatEnabled ? MODULES : MODULES.filter((module) => module.id !== "chat")
}

interface ShellContextValue {
  /** Opens the module sidebar drawer; undefined on desktop, where it is inline. */
  openMenu?: () => void
  ctaSlot: HTMLElement | null
  setCtaSlot: (element: HTMLElement | null) => void
}

const ShellContext = createContext<ShellContextValue>({ ctaSlot: null, setCtaSlot: () => {} })

interface AppShellProps {
  /** Where the user is. "settings" lights no rail icon. */
  location: ShellLocation
  /** Title on top of the module sidebar. */
  title: string
  /** Module sidebar body, rendered under the title. */
  sidebar: React.ReactNode
  isAdmin: boolean
  onSelectModule: (module: ShellModule) => void
  /** Mobile drawer state, owned by the page so navigation can close it. */
  drawerOpen: boolean
  onDrawerOpenChange: (open: boolean) => void
  /** Phones hide the tab bar on full-screen pages such as the agent view. */
  showTabBar?: boolean
  children: React.ReactNode
}

/**
 * The app frame: a module rail, the active module's sidebar and the page.
 * Below 768px the rail and sidebar give way to a slide-over drawer (opened
 * from the page header) and a bottom tab bar.
 */
export function AppShell({
  location,
  title,
  sidebar,
  isAdmin,
  onSelectModule,
  drawerOpen,
  onDrawerOpenChange,
  showTabBar = true,
  children,
}: AppShellProps) {
  const isMobile = useIsMobile()
  const [ctaSlot, setCtaSlot] = useState<HTMLElement | null>(null)

  const moduleSidebar = (
    <aside
      aria-label="Module navigation"
      className={cn(
        "flex min-w-0 flex-col bg-card",
        isMobile ? "h-full w-full" : "h-screen-safe w-[250px] shrink-0 border-x border-border"
      )}
    >
      <div className="flex h-[52px] shrink-0 items-center border-b border-border px-4">
        <span className="text-[15px] font-semibold tracking-[-0.01em]">{title}</span>
      </div>
      {sidebar}
    </aside>
  )

  return (
    <ShellContext.Provider value={{ openMenu: isMobile ? () => onDrawerOpenChange(true) : undefined, ctaSlot, setCtaSlot }}>
      <div className="flex h-screen-safe bg-background text-[13px]">
        {isMobile ? (
          <Sheet open={drawerOpen} onOpenChange={onDrawerOpenChange}>
            <SheetContent side="left" className="w-[85vw] max-w-[320px] gap-0 p-0">
              <SheetTitle className="sr-only">{title}</SheetTitle>
              {moduleSidebar}
            </SheetContent>
          </Sheet>
        ) : (
          <>
            <AppRail location={location} isAdmin={isAdmin} onSelectModule={onSelectModule} />
            {moduleSidebar}
          </>
        )}
        <div className="flex min-w-0 flex-1 flex-col overflow-hidden">
          {children}
          {isMobile && showTabBar && (
            <MobileTabBar location={location} isAdmin={isAdmin} onSelectModule={onSelectModule} />
          )}
        </div>
      </div>
    </ShellContext.Provider>
  )
}

// A rail tab is 44px tall (h-11) with a 6px gap (gap-1.5).
const RAIL_TAB_STEP = 50

// Settings is its own page, so entering or leaving it remounts the shell and
// a CSS transition has nothing to start from. The rail remembers where the
// active tab last stood and animates from there on mount.
let lastRailLocation: ShellLocation | null = null

function AppRail({
  location,
  isAdmin,
  onSelectModule,
}: Pick<AppShellProps, "location" | "isAdmin" | "onSelectModule">) {
  const router = useRouter()
  const openSettings = () => router.push("/settings")
  const { appName, logoUrl } = useBranding()
  const [menuOpen, setMenuOpen] = useState(false)
  const accountLit = menuOpen || location === "settings"
  const modules = useModules()
  const activeIndex = modules.findIndex((module) => module.id === location)
  const tabRef = useRef<HTMLDivElement>(null)
  const accountRef = useRef<HTMLButtonElement>(null)

  // Settings lights the account button instead of a module: the tab travels
  // between the two, fading out as it reaches the button and in as it leaves.
  useLayoutEffect(() => {
    const previous = lastRailLocation
    lastRailLocation = location
    const tab = tabRef.current
    const account = accountRef.current
    if (!tab || !account || previous === null || previous === location) return
    if (previous !== "settings" && location !== "settings") return
    if (window.matchMedia("(prefers-reduced-motion: reduce)").matches) return
    const indexOf = (target: ShellLocation) => modules.findIndex((module) => module.id === target)
    const restingTop = tab.getBoundingClientRect().top - Math.max(activeIndex, 0) * RAIL_TAB_STEP
    const accountY = account.getBoundingClientRect().top - restingTop
    const frame = (target: ShellLocation) => target === "settings"
      ? { transform: `translateY(${accountY}px)`, opacity: 0 }
      : { transform: `translateY(${indexOf(target) * RAIL_TAB_STEP}px)`, opacity: 1 }
    const from = frame(previous)
    const to = frame(location)
    // The fade is kept to the end of the trip nearest the account button.
    const middle = location === "settings" ? { opacity: 1, offset: 0.55 } : { opacity: 1, offset: 0.45 }
    tab.animate([from, middle, to], { duration: 320, easing: "cubic-bezier(0.22, 1, 0.36, 1)" })
  }, [location, activeIndex, modules])

  return (
    <nav aria-label="Modules" className="relative z-[2] flex h-screen-safe w-14 shrink-0 flex-col bg-background">
      <div className="flex h-[52px] shrink-0 items-center justify-center border-b border-border" title={appName}>
        {logoUrl ? (
          <img src={logoUrl} alt={appName} className="size-6 object-contain" />
        ) : (
          <svg aria-hidden width="18" height="18" viewBox="0 0 24 24" fill="currentColor"><path d="M13 2 4 14h7l-1 8 9-12h-7l1-8z" /></svg>
        )}
      </div>
      <div className="relative flex flex-col gap-1.5 py-2.5 pl-2">
        {/* The active tab: one surface that slides between the modules. It has
            no right border and overlaps the sidebar's left hairline by 1px, so
            the two surfaces merge. Settings lights no module, so it fades out. */}
        <div
          ref={tabRef}
          aria-hidden
          className={cn(
            "pointer-events-none absolute left-2 -right-px top-2.5 h-11 rounded-l-[10px] border border-r-0 border-border bg-card transition-[transform,opacity] duration-200 ease-out motion-reduce:transition-none",
            activeIndex < 0 && "opacity-0"
          )}
          style={{ transform: `translateY(${Math.max(activeIndex, 0) * RAIL_TAB_STEP}px)` }}
        />
        {modules.map(({ id, label, icon: Icon }) => {
          const active = location === id
          return (
            <button
              key={id}
              type="button"
              title={label}
              aria-label={label}
              aria-pressed={active}
              onClick={() => onSelectModule(id)}
              className={cn(
                "relative flex h-11 items-center justify-center rounded-l-[10px] transition-colors hover:text-foreground",
                active ? "text-foreground" : "text-muted-foreground"
              )}
            >
              <Icon />
            </button>
          )
        })}
      </div>
      <div className="mt-auto flex justify-center px-1.5 py-2.5">
        <DropdownMenu open={menuOpen} onOpenChange={setMenuOpen}>
          <DropdownMenuTrigger asChild>
            <button
              ref={accountRef}
              type="button"
              title="Account"
              aria-label="Account menu"
              className={cn(
                "flex size-11 items-center justify-center rounded-[10px] border border-border transition-colors hover:text-foreground",
                accountLit ? "bg-accent text-foreground" : "text-muted-foreground"
              )}
            >
              <svg {...iconProps} strokeLinejoin={undefined}><path d="M4 7h16M4 12h16M4 17h16" /></svg>
            </button>
          </DropdownMenuTrigger>
          <DropdownMenuContent side="right" align="end" sideOffset={8} className="w-[184px] rounded-[10px] p-1">
            {isAdmin && (
              <>
                <DropdownMenuItem className="h-9 gap-[9px] px-2.5 text-[13px]" onClick={openSettings}>
                  <Settings className="size-4 text-foreground" />
                  Settings
                </DropdownMenuItem>
                <DropdownMenuSeparator className="mx-0 my-0.5" />
              </>
            )}
            <DropdownMenuItem
              className="h-9 gap-[9px] px-2.5 text-[13px] focus:bg-destructive/15 focus:text-[var(--text-error)] focus:[&_svg]:!text-[var(--text-error)]"
              onClick={() => { void signOut() }}
            >
              <LogOut className="size-4 text-foreground" />
              Sign out
            </DropdownMenuItem>
          </DropdownMenuContent>
        </DropdownMenu>
      </div>
    </nav>
  )
}

/** A titled group in the module sidebar (shadcn sidebar-03 anatomy). */
export function SidebarSection({
  label,
  count,
  children,
}: {
  label: string
  count?: React.ReactNode
  children: React.ReactNode
}) {
  return (
    <div className="flex min-w-0 flex-col gap-0.5">
      <div className="flex h-8 items-center gap-2 px-2 text-sm font-medium text-foreground">
        <span className="min-w-0 flex-1 truncate">{label}</span>
        {count !== undefined && <span className="font-mono text-[11px] font-normal text-muted-foreground">{count}</span>}
      </div>
      <div className="ml-3.5 flex min-w-0 flex-col gap-0.5 border-l border-border py-0.5 pl-2.5">{children}</div>
    </div>
  )
}

/** Shared row chrome for sidebar entries: plain links and the agent rows. */
export function sidebarItemClass(active: boolean) {
  return cn(
    "flex min-h-[30px] w-full min-w-0 cursor-pointer flex-col justify-center gap-[3px] rounded-md px-2 py-[5px] text-left text-[13px] transition-colors hover:bg-accent hover:text-foreground",
    active ? "bg-accent font-medium text-foreground" : "text-[#a3a3a3]"
  )
}

export function SidebarNavItem({
  active,
  onClick,
  children,
}: {
  active: boolean
  onClick: () => void
  children: React.ReactNode
}) {
  return (
    <button type="button" aria-current={active ? "page" : undefined} onClick={onClick} className={sidebarItemClass(active)}>
      {children}
    </button>
  )
}

/**
 * Page header: `Module / Page` and at most one main CTA. Pass `cta` directly,
 * or render a <HeaderCta> anywhere below the shell to fill the same slot.
 */
export function PageHeader({
  module,
  page,
  cta,
}: {
  module: string
  page: React.ReactNode
  cta?: React.ReactNode
}) {
  const { openMenu, setCtaSlot } = useContext(ShellContext)
  return (
    <header className="flex min-h-[52px] shrink-0 flex-wrap items-center gap-3 border-b border-border px-3 py-2 md:px-6">
      {openMenu && (
        <Button variant="ghost" size="icon" className="size-11 shrink-0" onClick={openMenu} title={`Open ${module} menu`}>
          <Menu className="size-5" />
        </Button>
      )}
      <div className="flex min-w-0 flex-1 items-baseline gap-2">
        <span className="shrink-0 text-muted-foreground">{module}</span>
        <span aria-hidden className="text-muted-foreground">/</span>
        <h1 className="min-w-0 truncate text-[15px] font-semibold tracking-[-0.01em]">{page}</h1>
      </div>
      {cta}
      <div ref={setCtaSlot} className="contents" />
    </header>
  )
}

/** Renders its children in the page header's CTA slot. */
export function HeaderCta({ children }: { children: React.ReactNode }) {
  const { ctaSlot } = useContext(ShellContext)
  return ctaSlot ? createPortal(children, ctaSlot) : null
}

/** The header's main action: 34px, primary or destructive. */
export function CtaButton({ className, variant = "default", ...props }: React.ComponentProps<typeof Button>) {
  return (
    <Button
      variant={variant}
      className={cn(
        "h-[34px] rounded-lg px-3.5 text-[13px] font-medium",
        variant === "destructive" && "bg-destructive text-white hover:bg-[#b91c1c] dark:bg-destructive",
        className
      )}
      {...props}
    />
  )
}

/**
 * Fixed bottom tab bar for phones, standing in for the module rail: Factory
 * and Reports always, AI Chat behind its flag, Settings for admins. Sign out lives in the board header
 * overflow menu, not here. Padded above the home indicator via the safe-area
 * inset (non-zero thanks to viewportFit: 'cover').
 */
function MobileTabBar({
  location,
  isAdmin,
  onSelectModule,
}: Pick<AppShellProps, "location" | "isAdmin" | "onSelectModule">) {
  const router = useRouter()
  const openSettings = () => router.push("/settings")
  const chatEnabled = useFeatureFlag("ai-chat")
  const tabs = [
    { label: "Factory", active: location === "factory", onClick: () => onSelectModule("factory"), icon: <FactoryIcon /> },
    { label: "Reports", active: location === "reports", onClick: () => onSelectModule("reports"), icon: <ReportsIcon /> },
    ...(chatEnabled ? [{ label: "AI Chat", active: location === "chat", onClick: () => onSelectModule("chat"), icon: <ChatIcon /> }] : []),
    ...(isAdmin ? [{ label: "Settings", active: location === "settings", onClick: openSettings, icon: <Settings className="size-[18px]" /> }] : []),
  ]
  return (
    <nav className="shrink-0 border-t border-border bg-card pb-[env(safe-area-inset-bottom)]">
      <div className="flex">
        {tabs.map(({ label, active, onClick, icon }) => (
          <button
            key={label}
            type="button"
            onClick={onClick}
            aria-current={active ? "page" : undefined}
            className={cn(
              "flex min-h-12 flex-1 flex-col items-center justify-center gap-0.5 py-1.5 text-[10px] font-medium transition-colors",
              active ? "text-foreground" : "text-muted-foreground hover:text-foreground"
            )}
          >
            {icon}
            {label}
          </button>
        ))}
      </div>
    </nav>
  )
}
