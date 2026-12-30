import { useEffect, useMemo, useRef, useState, type ReactNode } from "react"
import { ListFilterIcon, PinIcon, RefreshCwIcon, WavesIcon, XIcon } from "lucide-react"
import {
  getJSON,
  isConfigView,
  isObject,
  isRequestsPage,
  parseRouting,
  useApi,
  useKeyVersion,
  type RequestRow,
} from "@/api"
import { Dash, ErrorLine, FilterSelect, Mark, RangePicker, SearchInput, cacheHit, outputSpeed, requestState } from "@/common"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { Sheet, SheetContent } from "@/components/ui/sheet"
import { Skeleton } from "@/components/ui/skeleton"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip"
import { fmtClock, fmtDate, fmtDateTime, fmtInt, fmtPct, fmtSeconds, fmtUSD, query, rangeParams, type TimeRange } from "@/format"
import { cn } from "@/lib/utils"
import { RequestDetail } from "@/views/RequestDetail"

type Filters = {
  range: TimeRange
  protocol: string
  provider: string
  route: string
  status: string
  outcome: string
  model: string
  errors: boolean
}

const INITIAL: Filters = {
  range: { id: "24h", from: "", to: "" },
  protocol: "",
  provider: "",
  route: "",
  status: "",
  outcome: "",
  model: "",
  errors: false,
}

const PROTOCOLS = ["chat", "responses", "anthropic", "images", "gemini"]
const STATUS_CLASSES = ["2xx", "3xx", "4xx", "5xx"]
const OUTCOMES = [
  { value: "completed", label: "completed" },
  { value: "upstream_error_event", label: "upstream error event" },
  { value: "truncated", label: "truncated" },
  { value: "client_cancelled", label: "client cancelled" },
  { value: "gateway_error", label: "gateway error" },
]

const PAGE = 100
const LIVE_MS = 2000

export function Requests({ active, openId }: { active: boolean; openId: number | null }) {
  const [filters, setFilters] = useState(INITIAL)
  const [showFilters, setShowFilters] = useState(false)
  const [modelInput, setModelInput] = useState("")
  const [rows, setRows] = useState<RequestRow[]>([])
  const [nextBefore, setNextBefore] = useState<number | null>(null)
  const [loading, setLoading] = useState(true)
  const [loadingOlder, setLoadingOlder] = useState(false)
  const [error, setError] = useState<Error | null>(null)
  const [live, setLive] = useState(false)
  const [arrived, setArrived] = useState<ReadonlySet<number>>(new Set())
  const [reloadTick, setReloadTick] = useState(0)
  const keyVersion = useKeyVersion()

  const config = useApi("config", isConfigView)
  const providerNames = config.data && isObject(config.data.providers) ? Object.keys(config.data.providers).sort() : []
  const routeNames = Array.isArray(config.data?.routes)
    ? config.data.routes.flatMap((r) => (isObject(r) && typeof r.model === "string" ? [r.model] : []))
    : []

  // The model substring filter applies after typing pauses.
  useEffect(() => {
    const t = window.setTimeout(() => setFilters((f) => (f.model === modelInput ? f : { ...f, model: modelInput })), 300)
    return () => window.clearTimeout(t)
  }, [modelInput])

  // The base query is fixed when the filters change: "since" is evaluated
  // once, and both paging and the live tail reuse it.
  const base = useMemo(
    () => ({
      ...rangeParams(filters.range),
      protocol: filters.protocol,
      provider: filters.provider,
      route: filters.route,
      status: filters.status,
      outcome: filters.outcome,
      model: filters.model,
      errors: filters.errors ? "1" : "",
    }),
    // reloadTick re-evaluates the time range on an explicit refresh.
    [filters, reloadTick],
  )
  const canLive = !("until" in base)

  // The in-flight "older" page, aborted whenever the query changes.
  const olderCtl = useRef<AbortController | null>(null)

  useEffect(() => {
    const ctl = new AbortController()
    setLoadingOlder(false)
    setLoading(true)
    getJSON(`requests${query({ ...base, limit: String(PAGE) })}`, isRequestsPage, ctl.signal)
      .then((page) => {
        setRows(page.rows)
        setNextBefore(page.next_before)
        setArrived(new Set())
        setError(null)
      })
      .catch((e: unknown) => {
        if (!ctl.signal.aborted) setError(e instanceof Error ? e : new Error(String(e)))
      })
      .finally(() => {
        if (!ctl.signal.aborted) setLoading(false)
      })
    // A query change or unmount also drops any "older" page still in flight.
    return () => {
      ctl.abort()
      olderCtl.current?.abort()
    }
  }, [base, keyVersion])

  // Coming back to this view reloads with a fresh time range, and picks up
  // provider and route names from a configuration reloaded meanwhile.
  const wasActive = useRef(active)
  useEffect(() => {
    if (active && !wasActive.current) {
      setReloadTick((n) => n + 1)
      config.reload()
    }
    wasActive.current = active
  }, [active, config.reload])

  // Live tail: poll for rows newer than the newest one shown.
  const newest = rows[0]?.id ?? 0
  const newestRef = useRef(newest)
  newestRef.current = newest
  useEffect(() => {
    if (!live || !active || !canLive || loading || error) return
    const ctl = new AbortController()
    let timer: number | undefined
    const poll = async () => {
      // An empty table has no newest row to read after, so it asks for the
      // first page, which comes newest first and with a cursor.
      const after = newestRef.current
      try {
        const page = await getJSON(
          `requests${query(after ? { ...base, after: String(after), limit: "1000" } : { ...base, limit: String(PAGE) })}`,
          isRequestsPage,
          ctl.signal,
        )
        if (page.rows.length > 0) {
          const fresh = after ? [...page.rows].reverse() : page.rows // the tail returns oldest first
          setRows((rs) => [...fresh.filter((r) => r.id > (rs[0]?.id ?? 0)), ...rs])
          if (!after) setNextBefore(page.next_before)
          setArrived(new Set(fresh.map((r) => r.id)))
        }
      } catch (e) {
        // An error (a rejected key included) stops the tail and shows in place of the table.
        if (!ctl.signal.aborted) setError(e instanceof Error ? e : new Error(String(e)))
        return
      }
      if (!ctl.signal.aborted) timer = window.setTimeout(() => void poll(), LIVE_MS)
    }
    timer = window.setTimeout(() => void poll(), LIVE_MS)
    return () => {
      ctl.abort()
      window.clearTimeout(timer)
    }
  }, [live, active, canLive, loading, error, base])

  const loadOlder = () => {
    if (nextBefore === null) return
    olderCtl.current?.abort()
    const ctl = new AbortController()
    olderCtl.current = ctl
    setLoadingOlder(true)
    getJSON(`requests${query({ ...base, before: String(nextBefore), limit: String(PAGE) })}`, isRequestsPage, ctl.signal)
      .then((page) => {
        if (ctl.signal.aborted) return
        setRows((rs) => [...rs, ...page.rows])
        setNextBefore(page.next_before)
      })
      .catch((e: unknown) => {
        if (!ctl.signal.aborted) setError(e instanceof Error ? e : new Error(String(e)))
      })
      .finally(() => {
        if (!ctl.signal.aborted) setLoadingOlder(false)
      })
  }

  // The drawer is opened through the hash, so remember which row to refocus on close.
  const lastOpenId = useRef(openId)
  if (openId !== null) lastOpenId.current = openId

  const set = <K extends keyof Filters>(k: K, v: Filters[K]) => setFilters((f) => ({ ...f, [k]: v }))
  const count = [filters.protocol, filters.provider, filters.route, filters.status, filters.outcome, filters.errors].filter(Boolean).length
  const filtered = count > 0 || filters.model !== ""

  return (
    <div className="flex h-full flex-col pb-4">
      <div className="flex max-h-[55dvh] shrink-0 flex-wrap items-center gap-2 overflow-y-auto -mx-0.5 px-0.5 py-4 sm:py-5">
        <SearchInput
          aria-label="Client model contains"
          placeholder="Filter by model"
          className="min-w-32 flex-1 sm:max-w-56 lg:max-w-48"
          value={modelInput}
          onChange={(e) => setModelInput(e.target.value)}
        />
        <Button variant="outline" className="lg:hidden" aria-expanded={showFilters} onClick={() => setShowFilters(!showFilters)}>
          <ListFilterIcon aria-hidden /> Filters{count > 0 && ` (${count})`}
        </Button>
        <div className={cn("min-w-0 basis-full flex-wrap items-center gap-1 lg:flex lg:basis-auto", showFilters ? "flex" : "hidden")}>
          <FilterSelect label="Protocol" value={filters.protocol} onChange={(v) => set("protocol", v)} options={PROTOCOLS} />
          <FilterSelect label="Provider" value={filters.provider} onChange={(v) => set("provider", v)} options={providerNames} />
          <FilterSelect label="Route" value={filters.route} onChange={(v) => set("route", v)} options={routeNames} />
          <FilterSelect label="Status" value={filters.status} onChange={(v) => set("status", v)} options={STATUS_CLASSES} />
          <FilterSelect label="Outcome" value={filters.outcome} onChange={(v) => set("outcome", v)} options={OUTCOMES} />
          <label className="flex h-8 cursor-pointer items-center gap-2 px-2 font-medium">
            <input
              type="checkbox"
              className="size-3.5 cursor-pointer accent-foreground"
              checked={filters.errors}
              onChange={(e) => set("errors", e.target.checked)}
            />
            Errors only
          </label>
          {filtered && (
            <Button
              variant="ghost"
              size="sm"
              onClick={() => {
                setFilters({ ...INITIAL, range: filters.range })
                setModelInput("")
              }}
            >
              <XIcon aria-hidden /> Clear
            </Button>
          )}
        </div>
        <div className="ml-auto flex max-w-full flex-wrap items-center gap-2 max-sm:basis-full">
          <RangePicker value={filters.range} onChange={(r) => set("range", r)} />
          <Button variant="ghost" className="ml-auto size-8 px-0" aria-label="Refresh" title="Refresh" onClick={() => setReloadTick((n) => n + 1)}>
            <RefreshCwIcon className={cn(loading && "motion-safe:animate-spin")} />
          </Button>
          <Button
            variant="outline"
            aria-pressed={live && canLive}
            disabled={!canLive}
            onClick={() => setLive(!live)}
            className="gap-2 aria-pressed:border-foreground aria-pressed:bg-foreground aria-pressed:text-background"
          >
            <span aria-hidden className={cn("size-1.5 rounded-full", live && canLive ? "bg-ok" : "bg-faint")} />
            Live
          </Button>
        </div>
      </div>

      {error ? (
        <ErrorLine error={error} onRetry={() => setReloadTick((n) => n + 1)} />
      ) : (
        <div className="min-h-0 overflow-auto rounded-lg border">
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead>Time</TableHead>
                <TableHead>Client model</TableHead>
                <TableHead>Status</TableHead>
                <TableHead>Protocol</TableHead>
                <TableHead>Provider / upstream</TableHead>
                <TableHead className="text-right">
                  TTFB <Unit>s</Unit>
                </TableHead>
                <TableHead className="text-right">
                  Total <Unit>s</Unit>
                </TableHead>
                <TableHead className="text-right">
                  Speed <Unit>t/s</Unit>
                </TableHead>
                <TableHead className="text-right">Input</TableHead>
                <TableHead className="text-right">Cache read</TableHead>
                <TableHead className="text-right">Cache write</TableHead>
                <TableHead className="text-right">Output</TableHead>
                <TableHead className="text-right">
                  Cost <Unit>USD</Unit>
                </TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {loading && rows.length === 0
                ? Array.from({ length: 8 }, (_, i) => (
                    <TableRow key={i}>
                      <TableCell colSpan={COLUMNS}>
                        <Skeleton className="h-3.5 w-full" />
                      </TableCell>
                    </TableRow>
                  ))
                : rows.map((r) => <Row key={r.id} r={r} selected={r.id === openId} arrived={arrived.has(r.id)} />)}
            </TableBody>
          </Table>
          {!loading && rows.length === 0 && (
            <p className="sticky left-0 px-4 py-10 text-center text-muted-foreground">
              No requests in this range{filtered ? " match these filters" : ""}.
            </p>
          )}
          {rows.length > 0 && (
            <div className="sticky left-0 flex items-center gap-3 border-t px-4 py-3 text-xs text-muted-foreground">
              <span>
                <span className="num">{fmtInt(rows.length)}</span> {rows.length === 1 ? "row" : "rows"}
              </span>
              {nextBefore !== null ? (
                <Button variant="outline" size="sm" onClick={loadOlder} disabled={loadingOlder}>
                  {loadingOlder ? "Loading" : "Older"}
                </Button>
              ) : (
                <span className="text-muted-foreground">no older rows</span>
              )}
            </div>
          )}
        </div>
      )}

      <Sheet
        open={openId !== null}
        modal={false}
        onOpenChange={(open) => {
          if (!open) location.hash = "#/requests"
        }}
      >
        <SheetContent
          aria-describedby={undefined}
          onInteractOutside={(e) => {
            // Clicking another row swaps the detail instead of closing it.
            if (e.target instanceof Element && e.target.closest("[data-request-row]")) e.preventDefault()
          }}
          onCloseAutoFocus={(e) => {
            e.preventDefault()
            document.querySelector<HTMLAnchorElement>(`a[href="#/requests/${lastOpenId.current}"]`)?.focus()
          }}
        >
          {openId !== null && <RequestDetail id={openId} />}
        </SheetContent>
      </Sheet>
    </div>
  )
}

const COLUMNS = 13

function Unit({ children }: { children: string }) {
  return <span className="font-normal text-muted-foreground">{children}</span>
}

function N({ v }: { v: number | null }) {
  return v === null ? <Dash /> : <>{fmtInt(v)}</>
}

function Row({ r, selected, arrived }: { r: RequestRow; selected: boolean; arrived: boolean }) {
  const state = requestState(r)
  const pin = parseRouting(r.routing_json)?.pin.state ?? "none"
  const speed = outputSpeed(r)
  const hit = cacheHit(r.input_tokens, r.cache_read_tokens, r.cache_write_tokens)
  const href = `#/requests/${r.id}`
  return (
    <TableRow
      data-request-row
      data-state={selected ? "selected" : undefined}
      className={cn("cursor-pointer", arrived && "row-arrived")}
      onClick={(e) => {
        if (!(e.target instanceof Element && e.target.closest("a"))) location.hash = href
      }}
    >
      <TableCell className="num text-muted-foreground">
        <Tooltip>
          <TooltipTrigger asChild>
            <a href={href} className="outline-none focus-visible:underline">
              {!isToday(r.ts) && <span className="block text-xs sm:inline">{fmtDate(r.ts).slice(5)} </span>}
              {fmtClock(r.ts)}
            </a>
          </TooltipTrigger>
          <TooltipContent side="right" className="num">
            {fmtDateTime(r.ts)}
          </TooltipContent>
        </Tooltip>
      </TableCell>
      <TableCell>
        <div className="w-max max-w-48 font-medium wrap-anywhere whitespace-normal">{r.client_model || <Dash />}</div>
      </TableCell>
      <TableCell>
        <div className="flex max-w-24 flex-wrap items-center gap-x-2 text-xs">
          <Mark tone={state.tone} className="whitespace-normal">
            <span className="num text-[13px]">{r.status}</span>
            {state.note && <span className="text-muted-foreground">{state.note}</span>}
          </Mark>
          {r.attempts > 1 && <span className="text-muted-foreground">{r.attempts} attempts</span>}
          {pin === "moved" && (
            <Hint text="Pin moved">
              <PinIcon aria-label="Pin moved" className="size-3.5 text-info" />
            </Hint>
          )}
        </div>
      </TableCell>
      <TableCell>
        <div className="flex max-w-24 flex-wrap items-center gap-x-1.5 gap-y-0.5 text-muted-foreground">
          <span className="inline-flex items-center gap-1.5">
            {r.protocol}
            {r.stream && (
              <Hint text="Stream">
                <WavesIcon aria-label="Stream" className="size-3.5" />
              </Hint>
            )}
          </span>
          {r.operation !== "create" && (
            <Badge title={r.operation}>{r.operation === "count_tokens" ? "count" : r.operation}</Badge>
          )}
        </div>
      </TableCell>
      <TableCell>
        <div className="w-max max-w-64 wrap-anywhere whitespace-normal">
          {r.provider ?? <Dash />}
          {r.upstream_model && r.upstream_model !== r.client_model && (
            <span className="text-xs text-muted-foreground"> / {r.upstream_model}</span>
          )}
        </div>
      </TableCell>
      <TableCell className="num text-right">{r.ttfb_ms === null ? <Dash /> : fmtSeconds(r.ttfb_ms)}</TableCell>
      <TableCell className="num text-right">{fmtSeconds(r.total_ms)}</TableCell>
      <TableCell className="num text-right">{speed === null ? <Dash /> : fmtInt(Math.round(speed))}</TableCell>
      <TableCell className="num text-right">
        <N v={r.input_tokens} />
      </TableCell>
      <TableCell className="num text-right">
        <Hint text={hit === null ? null : `${fmtPct(hit)} of the prompt from cache`}>
          <N v={r.cache_read_tokens} />
        </Hint>
      </TableCell>
      <TableCell className="num text-right">
        <N v={r.cache_write_tokens} />
      </TableCell>
      <TableCell className="num text-right">
        <Hint text={r.reasoning_tokens ? `includes ${fmtInt(r.reasoning_tokens)} reasoning` : null}>
          <N v={r.output_tokens} />
        </Hint>
      </TableCell>
      <TableCell className="num text-right font-medium">{r.cost_usd === null ? <Dash /> : fmtUSD(r.cost_usd)}</TableCell>
    </TableRow>
  )
}

// Hint shows text on hover over a cell value; without text, just the value.
function Hint({ text, children }: { text: string | null; children: ReactNode }) {
  if (text === null) return children
  return (
    <Tooltip>
      <TooltipTrigger asChild>
        <span>{children}</span>
      </TooltipTrigger>
      <TooltipContent side="top">
        {text}
      </TooltipContent>
    </Tooltip>
  )
}

function isToday(ts: string): boolean {
  return fmtDate(ts) === fmtDate(new Date())
}
