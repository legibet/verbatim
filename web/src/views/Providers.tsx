import { useEffect, useState } from "react"
import { ChevronRightIcon, RefreshCwIcon } from "lucide-react"
import { isConfigReload, isConfigView, isProvidersView, postJSON, useApi, type ConfigReload, type EndpointView } from "@/api"
import { Dash, ErrorLine, Mark, SectionTitle } from "@/common"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { Skeleton } from "@/components/ui/skeleton"
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { fmtAge, fmtClock, fmtInt } from "@/format"
import { cn } from "@/lib/utils"

export function Providers() {
  const { data, error, reload } = useApi("providers", isProvidersView, 5000)
  const now = useNow(data?.endpoints.some((e) => e.breaker.open_until) ?? false)

  if (error) return <ErrorLine error={error} onRetry={reload} />
  if (!data)
    return (
      <div className="space-y-3 pt-6">
        <Skeleton className="h-4 w-full max-w-80" />
        <Skeleton className="h-40 w-full" />
      </div>
    )

  return (
    <div className="space-y-8 pt-5 pb-10">
      <section>
        <div className="mb-5 flex min-h-8 flex-wrap items-center gap-x-5 gap-y-1">
          <span>
            <span className="num">{fmtInt(data.pins_total)}</span> live {data.pins_total === 1 ? "pin" : "pins"}
          </span>
          <span className={cn(data.log_dropped > 0 && "text-err-ink")}>
            {data.log_dropped > 0 ? (
              <Mark tone="err">
                <span className="num">{fmtInt(data.log_dropped)}</span> log rows dropped
              </Mark>
            ) : (
              <>
                <span className="num">0</span> log rows dropped
              </>
            )}
          </span>
          <span className="text-muted-foreground sm:ml-auto">Counts cover the last hour.</span>
        </div>
        <div className="overflow-x-auto rounded-lg border">
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead>Provider</TableHead>
                <TableHead>Breaker</TableHead>
                <TableHead className="text-right">Failures</TableHead>
                <TableHead className="text-right">Pins</TableHead>
                <TableHead className="text-right">Model list age</TableHead>
                <TableHead className="text-right">Committed</TableHead>
                <TableHead className="text-right">Failover</TableHead>
                <TableHead className="text-right">Error events</TableHead>
                <TableHead className="text-right">Truncated</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {data.endpoints.map((e) => (
                <TableRow key={`${e.provider}.${e.protocol}`}>
                  <TableCell>
                    <span className="inline-flex items-center gap-2">
                      <span className="font-medium">{e.provider}</span>
                      <Badge>{e.protocol}</Badge>
                    </span>
                    <div className="font-mono text-[11.5px] text-muted-foreground">{e.base_url}</div>
                  </TableCell>
                  <TableCell>
                    <Breaker b={e.breaker} now={now} />
                  </TableCell>
                  <TableCell className={cn("num text-right", e.breaker.failures > 0 && "text-warn-ink")}>
                    {e.breaker.failures || <Dash />}
                  </TableCell>
                  <TableCell className="num text-right">{e.pins || <Dash />}</TableCell>
                  <TableCell className="num text-right">
                    <ModelsAge e={e} />
                  </TableCell>
                  <TableCell className="num text-right">{e.committed ? fmtInt(e.committed) : <Dash />}</TableCell>
                  <TableCell className={cn("num text-right", e.failover > 0 && "text-warn-ink")}>
                    {e.failover ? fmtInt(e.failover) : <Dash />}
                  </TableCell>
                  <TableCell className={cn("num text-right", e.error_events > 0 && "text-err-ink")}>
                    {e.error_events ? fmtInt(e.error_events) : <Dash />}
                  </TableCell>
                  <TableCell className={cn("num text-right", e.truncated > 0 && "text-err-ink")}>
                    {e.truncated ? fmtInt(e.truncated) : <Dash />}
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        </div>
      </section>

      <ConfigSection onReloaded={reload} />
    </div>
  )
}

// ModelsAge shows how old the endpoint's model list is, or that fetching it
// fails, with the error on hover.
function ModelsAge({ e }: { e: EndpointView }) {
  if (e.models_error)
    return (
      <Tooltip>
        <TooltipTrigger asChild>
          <button type="button" className="cursor-default outline-none focus-visible:underline">
            <Mark tone="err">failing</Mark>
          </button>
        </TooltipTrigger>
        <TooltipContent side="left" className="max-w-[60ch] font-mono break-all">
          {e.models_error}
        </TooltipContent>
      </Tooltip>
    )
  if (e.models_age_s === null) return <span className="text-muted-foreground">never fetched</span>
  return fmtAge(e.models_age_s)
}

function Breaker({ b, now }: { b: EndpointView["breaker"]; now: number }) {
  if (b.state === "open") {
    const until = b.open_until ? new Date(b.open_until) : null
    const left = until ? Math.max(0, Math.ceil((until.getTime() - now) / 1000)) : null
    return (
      <Mark tone="err">
        open
        {until && (
          <span className="num text-muted-foreground">
            until {fmtClock(until)} · {left}s
          </span>
        )}
      </Mark>
    )
  }
  if (b.state === "half_open") return <Mark tone="warn">half-open</Mark>
  return <Mark tone="ok">closed</Mark>
}

// useNow returns the current time and re-renders every second while a
// countdown is visible.
function useNow(ticking: boolean): number {
  const [, tick] = useState(0)
  useEffect(() => {
    if (!ticking) return
    const t = window.setInterval(() => tick((n) => n + 1), 1000)
    return () => window.clearInterval(t)
  }, [ticking])
  return Date.now()
}

// ConfigSection shows the configuration being served and reloads it from
// the file, as SIGHUP does.
function ConfigSection({ onReloaded }: { onReloaded: () => void }) {
  // Polled like the providers table, so a reload through SIGHUP shows too.
  const { data, error, reload } = useApi("config", isConfigView, 5000)
  const [reloading, setReloading] = useState(false)
  const [result, setResult] = useState<ConfigReload | Error | null>(null)
  const reloadConfig = async () => {
    setReloading(true)
    try {
      setResult(await postJSON("config/reload", isConfigReload))
      reload()
      onReloaded()
    } catch (e) {
      setResult(e instanceof Error ? e : new Error(String(e)))
    } finally {
      setReloading(false)
    }
  }

  return (
    <section>
      <SectionTitle
        aside={
          <Button variant="outline" size="sm" disabled={reloading} onClick={() => void reloadConfig()}>
            <RefreshCwIcon aria-hidden className={cn(reloading && "motion-safe:animate-spin")} />
            {reloading ? "Reloading config" : "Reload config"}
          </Button>
        }
      >
        Configuration
      </SectionTitle>
      {result && (
        <div role="status" className="mb-3 space-y-1">
          {result instanceof Error ? (
            <>
              <Mark tone="err" className="text-err-ink">
                Reload failed; the previous configuration is still served.
              </Mark>
              <pre className="max-w-[100ch] font-mono text-[12px] whitespace-pre-wrap text-err-ink">{result.message}</pre>
            </>
          ) : (
            <>
              <Mark tone="ok">Configuration reloaded.</Mark>
              {result.warnings.length > 0 && (
                <details>
                  <summary className="w-fit cursor-pointer text-muted-foreground select-none">
                    {result.warnings.length} {result.warnings.length === 1 ? "warning" : "warnings"}
                  </summary>
                  <ul className="mt-1 max-w-[100ch] space-y-0.5 font-mono text-[12px] text-muted-foreground">
                    {result.warnings.map((w, i) => (
                      <li key={i}>{w}</li>
                    ))}
                  </ul>
                </details>
              )}
            </>
          )}
        </div>
      )}
      <details className="group overflow-hidden rounded-lg border">
        <summary className="flex cursor-pointer list-none items-center gap-2 px-4 py-3 outline-offset-[-2px] select-none hover:bg-surface [&::-webkit-details-marker]:hidden">
          <ChevronRightIcon aria-hidden className="size-3.5 shrink-0 text-muted-foreground group-open:rotate-90" />
          <span className="font-medium">
            Served configuration
            <span className="block font-normal text-muted-foreground sm:ml-2 sm:inline">Keys, header values, and URL credentials are redacted.</span>
          </span>
        </summary>
        <div className="border-t">
          {error ? (
            <ErrorLine error={error} />
          ) : (
            <pre className="overflow-x-auto bg-surface px-4 py-3 font-mono text-[12px] leading-relaxed">
              {data ? JSON.stringify(data, null, 2) : "Loading"}
            </pre>
          )}
        </div>
      </details>
    </section>
  )
}
