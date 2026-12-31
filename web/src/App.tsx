import { Activity, useEffect, useState } from "react"
import { ArrowLeftRightIcon, BoxIcon, ChartColumnIcon, KeyRoundIcon, ServerIcon, type LucideIcon } from "lucide-react"
import logo from "@/verbatim.svg"
import { getKey, setKey, useKeyVersion } from "@/api"
import { TooltipProvider } from "@/components/ui/tooltip"
import { cn } from "@/lib/utils"
import { Models } from "@/views/Models"
import { Providers } from "@/views/Providers"
import { Requests } from "@/views/Requests"
import { Usage } from "@/views/Usage"

// Views live in the URL hash so a request detail is linkable:
// #/requests, #/requests/123, #/usage, #/models, #/providers.

type View = "requests" | "usage" | "models" | "providers"
type Route = { view: View; id: number | null }

function parseHash(hash: string): Route {
  const [view, id] = hash.replace(/^#\/?/, "").split("/")
  if (view === "usage" || view === "models" || view === "providers") return { view, id: null }
  const n = Number(id)
  return { view: "requests", id: id && Number.isInteger(n) && n > 0 ? n : null }
}

function useRoute(): Route {
  const [route, setRoute] = useState(() => parseHash(location.hash))
  useEffect(() => {
    const on = () => setRoute(parseHash(location.hash))
    window.addEventListener("hashchange", on)
    return () => window.removeEventListener("hashchange", on)
  }, [])
  return route
}

const NAV: { view: View; label: string; icon: LucideIcon }[] = [
  { view: "requests", label: "Requests", icon: ArrowLeftRightIcon },
  { view: "usage", label: "Usage", icon: ChartColumnIcon },
  { view: "models", label: "Models", icon: BoxIcon },
  { view: "providers", label: "Providers", icon: ServerIcon },
]

export function App() {
  const route = useRoute()
  const keyVersion = useKeyVersion()
  const forgetKey = getKey() !== null && (
    <button
      type="button"
      className="flex h-10 cursor-pointer items-center gap-2 text-xs text-muted-foreground hover:text-foreground"
      onClick={() => setKey(null)}
    >
      <KeyRoundIcon aria-hidden className="size-3.5" />
      Forget API key
    </button>
  )

  return (
    <TooltipProvider delayDuration={250}>
      <div className="flex h-dvh flex-col">
        <header className="shrink-0 border-b">
          <div className="mx-auto flex h-14 max-w-[1600px] items-center gap-2.5 px-3 sm:gap-8 sm:px-6">
            <a href="#/requests" aria-label="verbatim" className="flex items-center gap-2">
              <img src={logo} alt="" className="w-6 sm:w-7" />
              <span className="hidden text-[18px] font-bold tracking-[-0.045em] sm:inline">verbatim</span>
            </a>
            <nav className="flex h-full flex-1 items-stretch justify-between text-xs min-[360px]:text-[13px] sm:justify-start sm:gap-6" aria-label="Views">
              {NAV.map(({ view, label, icon: Icon }) => (
                <a
                  key={view}
                  href={`#/${view}`}
                  aria-current={route.view === view ? "page" : undefined}
                  className="relative flex items-center gap-2 font-medium text-muted-foreground outline-offset-[-2px] hover:text-foreground aria-[current=page]:text-foreground aria-[current=page]:after:absolute aria-[current=page]:after:inset-x-0 aria-[current=page]:after:-bottom-px aria-[current=page]:after:h-0.5 aria-[current=page]:after:bg-foreground"
                >
                  <Icon aria-hidden className="hidden size-4 sm:block" strokeWidth={1.75} />
                  {label}
                </a>
              ))}
            </nav>
            {forgetKey && <div className="hidden md:block">{forgetKey}</div>}
          </div>
        </header>

        <main key={keyVersion} className="min-h-0 flex-1">
          {/* Activity retains the view but stops its effects, including polling, until it is visible again. */}
          {NAV.map(({ view }) => {
            const active = route.view === view
            return (
              <Activity key={view} mode={active ? "visible" : "hidden"}>
                <div
                  className={cn(
                    "h-full",
                    view !== "requests" && "overflow-y-auto [scrollbar-gutter:stable] min-[1600px]:[scrollbar-gutter:stable_both-edges]",
                  )}
                >
                  <div className="mx-auto h-full max-w-[1600px] px-3 sm:px-6">
                    {view === "requests" && <Requests active={active} openId={route.id} />}
                    {view === "usage" && <Usage active={active} />}
                    {view === "models" && <Models />}
                    {view === "providers" && <Providers />}
                  </div>
                </div>
              </Activity>
            )
          })}
        </main>
        {forgetKey && <footer className="flex justify-end border-t px-3 md:hidden">{forgetKey}</footer>}
      </div>
    </TooltipProvider>
  )
}
