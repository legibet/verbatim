import { useEffect, useLayoutEffect, useMemo, useRef, useState, type ReactNode } from "react"
import uPlot from "uplot"
import "uplot/dist/uPlot.min.css"
import { isConfigView, isObject, isUsageView, useApi, type Aggregate, type UsageView } from "@/api"
import { Dash, ErrorLine, FilterSelect, Loading, RangePicker, SectionTitle, cacheHit } from "@/common"
import { Table, TableBody, TableCell, TableFooter, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { fmtInt, fmtPct, fmtUSD, query, rangeParams, type TimeRange } from "@/format"
import { cn } from "@/lib/utils"

type GroupBy = "model" | "provider" | "route" | "day"
const GROUPS: { id: GroupBy; label: string }[] = [
  { id: "model", label: "Model" },
  { id: "provider", label: "Provider" },
  { id: "route", label: "Route" },
  { id: "day", label: "Day" },
]

export function Usage({ active }: { active: boolean }) {
  const [range, setRange] = useState<TimeRange>({ id: "7d", from: "", to: "" })
  const [by, setBy] = useState<GroupBy>("model")
  const [protocol, setProtocol] = useState("")
  const [provider, setProvider] = useState("")
  // Relative ranges start from the current time each time the tab is shown.
  const params = useMemo(() => rangeParams(range), [range, active])
  const { data, error, reload } = useApi(`usage${query({ ...params, by, protocol, provider })}`, isUsageView)
  const config = useApi("config", isConfigView)
  const providerNames = config.data && isObject(config.data.providers) ? Object.keys(config.data.providers).sort() : []

  return (
    <div className="space-y-5 pt-4 pb-10 sm:pt-5">
      <div className="flex flex-wrap items-center gap-2">
        <RangePicker value={range} onChange={setRange} presets={["24h", "7d", "30d", "all", "custom"]} />
        <FilterSelect
          label="Protocol"
          value={protocol}
          onChange={setProtocol}
          options={["chat", "responses", "anthropic", "images", "gemini"]}
        />
        <FilterSelect label="Provider" value={provider} onChange={setProvider} options={providerNames} />
        <div className="flex items-center gap-2 sm:ml-auto">
          <span className="text-muted-foreground max-sm:sr-only" id="group-by-label">
            Group by
          </span>
          <div role="group" aria-labelledby="group-by-label" className="inline-flex h-8 items-center rounded-md bg-muted p-0.5">
            {GROUPS.map((g) => (
              <button
                key={g.id}
                type="button"
                aria-pressed={by === g.id}
                onClick={() => setBy(g.id)}
                className="inline-flex h-full cursor-pointer items-center rounded-sm px-3 font-medium whitespace-nowrap text-muted-foreground outline-none hover:text-foreground focus-visible:ring-2 focus-visible:ring-ring aria-pressed:bg-background aria-pressed:text-foreground aria-pressed:shadow-sm"
              >
                {g.label}
              </button>
            ))}
          </div>
        </div>
      </div>

      {error ? (
        <ErrorLine error={error} onRetry={reload} />
      ) : !data ? (
        <Loading />
      ) : (
        <>
          <Totals t={data.total} />

          <div className="grid grid-cols-1 gap-y-5 border-y py-5 md:grid-cols-2 md:divide-x md:[&>section:first-child]:pr-6 md:[&>section:last-child]:pl-6">
            <DayChart
              title="Cost per day"
              unit="USD, UTC days"
              days={data.daily}
              total={data.total}
              range={params}
              value={costOf}
              fmt={fmtCost}
              known={priced}
            />
            <DayChart
              title="Tokens per day"
              unit="all kinds, UTC days"
              days={data.daily}
              total={data.total}
              range={params}
              value={tokensOf}
              fmt={fmtInt}
            />
          </div>

          <section>
            <SectionTitle aside={`${data.rows.length} ${data.rows.length === 1 ? "group" : "groups"}`}>
              By {by}
            </SectionTitle>
            <Breakdown rows={data.rows} total={data.total} by={by} />
          </section>

          <Unpriced models={data.unpriced_models} />
        </>
      )}
    </div>
  )
}

// Unpriced lists the client model names that still have no price.
function Unpriced({ models }: { models: UsageView["unpriced_models"] }) {
  return (
    <section>
      <SectionTitle>Unpriced models</SectionTitle>
      {models.length === 0 ? (
        <p className="text-muted-foreground">None in this range.</p>
      ) : (
        <ul className="w-full max-w-md divide-y divide-rule border-y">
          {models.map((m) => (
            <li key={m.model} className="flex items-baseline justify-between gap-4 py-2 wrap-anywhere">
              <span className="font-medium">{m.model || "(no model)"}</span>
              <span className="num shrink-0 text-muted-foreground">
                {fmtInt(m.count)} {m.count === 1 ? "request" : "requests"}
              </span>
            </li>
          ))}
        </ul>
      )}
    </section>
  )
}

// Chart accessors live at module scope so the chart effect sees stable functions.
const costOf = (a: Aggregate) => a.cost_usd
const tokensOf = (a: Aggregate) => a.input_tokens + a.cache_read_tokens + a.cache_write_tokens + a.output_tokens
const compact = new Intl.NumberFormat("en-US", { notation: "compact", maximumSignificantDigits: 4 })
const fmtCost = (v: number) => "$" + fmtUSD(v)

// priced reports whether any request behind an aggregate has a cost; where
// none has, the cost shows as a dash rather than $0.
const priced = (a: Aggregate) => a.requests - a.unpriced - a.no_usage > 0

const aggHit = (a: Aggregate) => cacheHit(a.input_tokens, a.cache_read_tokens, a.cache_write_tokens)
const pct = (v: number | null) => (v === null ? <Dash /> : fmtPct(v))

// speedOf divides summed tokens by summed time, so longer requests weigh more.
const speedOf = (a: Aggregate) =>
  a.speed_ms > 0 ? fmtInt(Math.round((a.speed_output_tokens * 1000) / a.speed_ms)) : <Dash />

function Totals({ t }: { t: Aggregate }) {
  const cells: { label: string; value: ReactNode; tone?: string }[] = [
    { label: "Requests", value: fmtInt(t.requests) },
    { label: "Errors", value: fmtInt(t.errors), tone: t.errors > 0 ? "text-err-ink" : undefined },
    { label: "Input", value: fmtInt(t.input_tokens) },
    { label: "Cache read", value: fmtInt(t.cache_read_tokens) },
    { label: "Cache write", value: fmtInt(t.cache_write_tokens) },
    { label: "Cache hit", value: pct(aggHit(t)) },
    { label: "Output", value: fmtInt(t.output_tokens) },
    { label: "Reasoning", value: fmtInt(t.reasoning_tokens) },
    { label: "Speed t/s", value: speedOf(t) },
    { label: "Cost", value: priced(t) ? `$${fmtUSD(t.cost_usd)}` : <Dash /> },
  ]
  return (
    <div>
      <dl className="grid grid-cols-2 gap-x-3 gap-y-4 sm:grid-cols-5 2xl:grid-cols-10">
        {cells.map((c) => (
          <div key={c.label}>
            <dt className="text-xs text-muted-foreground">{c.label}</dt>
            <dd className={cn("num mt-1 text-[18px] leading-tight tracking-tight wrap-anywhere", c.tone)}>{c.value}</dd>
          </div>
        ))}
      </dl>
      <p className="mt-3 text-xs text-muted-foreground">
        <Coverage a={t} />
      </p>
    </div>
  )
}

function Coverage({ a }: { a: Aggregate }) {
  return (
    <span className={cn(a.unpriced > 0 && "text-warn-ink")}>
      {fmtInt(a.unpriced)} unpriced, {fmtInt(a.no_usage)} without usage.
    </span>
  )
}

function Breakdown({ rows, total, by }: { rows: Aggregate[]; total: Aggregate; by: GroupBy }) {
  const cols: { label: string; get: (a: Aggregate) => ReactNode }[] = [
    { label: "Requests", get: (a) => fmtInt(a.requests) },
    { label: "Errors", get: (a) => (a.errors ? <span className="text-err-ink">{fmtInt(a.errors)}</span> : <Dash />) },
    { label: "Input", get: (a) => fmtInt(a.input_tokens) },
    { label: "Cache read", get: (a) => fmtInt(a.cache_read_tokens) },
    { label: "Cache write", get: (a) => fmtInt(a.cache_write_tokens) },
    { label: "Cache hit", get: (a) => pct(aggHit(a)) },
    { label: "Output", get: (a) => fmtInt(a.output_tokens) },
    { label: "Reasoning", get: (a) => fmtInt(a.reasoning_tokens) },
    { label: "Speed t/s", get: speedOf },
    { label: "Cost USD", get: (a) => (priced(a) ? fmtUSD(a.cost_usd) : <Dash />) },
    { label: "Unpriced", get: (a) => (a.unpriced ? <span className="text-warn-ink">{fmtInt(a.unpriced)}</span> : <Dash />) },
    { label: "No usage", get: (a) => (a.no_usage ? fmtInt(a.no_usage) : <Dash />) },
  ]
  if (rows.length === 0) return <p className="text-muted-foreground">No requests in this range.</p>
  return (
    <div className="overflow-x-auto rounded-lg border">
      <Table>
        <TableHeader>
          <TableRow>
            <TableHead className="w-full">{by[0].toUpperCase() + by.slice(1)}</TableHead>
            {cols.map((c) => (
              <TableHead key={c.label} className="text-right">
                {c.label}
              </TableHead>
            ))}
          </TableRow>
        </TableHeader>
        <TableBody>
          {rows.map((a) => (
            <TableRow key={a.key}>
              <TableCell className={cn("font-medium", by === "day" && "num font-normal")}>
                {a.key || <span className="font-normal text-muted-foreground">(none)</span>}
              </TableCell>
              {cols.map((c) => (
                <TableCell key={c.label} className="num text-right">
                  {c.get(a)}
                </TableCell>
              ))}
            </TableRow>
          ))}
        </TableBody>
        {rows.length > 1 && (
          <TableFooter>
            <TableRow>
              <TableCell>Total</TableCell>
              {cols.map((c) => (
                <TableCell key={c.label} className="num text-right">
                  {c.get(total)}
                </TableCell>
              ))}
            </TableRow>
          </TableFooter>
        )}
      </Table>
    </div>
  )
}

// dayRange lists every UTC day from the range start (or the first day with
// data) to today, so quiet days show as gaps rather than disappearing.
function dayRange(daily: Aggregate[], range: Record<string, string>): string[] {
  const day = (ms: number) => new Date(ms).toISOString().slice(0, 10)
  const keys = daily.map((d) => d.key).sort()
  const start = range.since ? day(Number(range.since)) : (keys[0] ?? day(Date.now()))
  const end = range.until ? day(Number(range.until) - 1) : day(Date.now())
  const out: string[] = []
  for (let t = Date.parse(start); day(t) <= end; t += 86_400_000) out.push(day(t))
  return out
}

function useDark(): boolean {
  const mq = useMemo(() => window.matchMedia("(prefers-color-scheme: dark)"), [])
  const [dark, setDark] = useState(mq.matches)
  useEffect(() => {
    const on = () => setDark(mq.matches)
    mq.addEventListener("change", on)
    return () => mq.removeEventListener("change", on)
  }, [mq])
  return dark
}

// DayChart plots value per UTC day. Its header shows the range total, or the
// hovered day's value; when known is given, a total or day it rejects, or a
// day without requests, shows a dash instead.
function DayChart({
  title,
  unit,
  days,
  total,
  range,
  value,
  fmt,
  known,
}: {
  title: string
  unit: string
  days: Aggregate[]
  total: Aggregate
  range: Record<string, string>
  value: (a: Aggregate) => number
  fmt: (v: number) => string
  known?: (a: Aggregate) => boolean
}) {
  const height = 176
  const el = useRef<HTMLDivElement>(null)
  const dark = useDark()
  const [hover, setHover] = useState<number | null>(null)

  const keys = useMemo(() => dayRange(days, range), [days, range])
  const values = useMemo(() => {
    const byKey = new Map(days.map((d) => [d.key, value(d)]))
    return keys.map((k) => byKey.get(k) ?? 0)
  }, [keys, days, value])
  const amount = (a: Aggregate | undefined) =>
    known && !(a && known(a)) ? <Dash /> : <span className="text-foreground">{fmt(a ? value(a) : 0)}</span>

  useLayoutEffect(() => {
    const node = el.current
    if (!node) return
    const css = getComputedStyle(document.documentElement)
    const v = (name: string) => css.getPropertyValue(name).trim()
    const axis = {
      stroke: v("--muted-foreground"),
      grid: { stroke: v("--rule"), width: 1 },
      ticks: { show: false },
      font: `11px ${v("--font-mono") || "monospace"}`,
    }
    const xs = keys.map((k) => Date.parse(k) / 1000)
    const plot = new uPlot(
      {
        width: node.clientWidth,
        height,
        padding: [8, 20, 0, 0],
        legend: { show: false },
        // Bars are UTC days, so ticks must be placed in UTC too.
        tzDate: (ts) => uPlot.tzDate(new Date(ts * 1000), "Etc/UTC"),
        cursor: { y: false, points: { show: false }, drag: { x: false, y: false } },
        scales: { x: { time: true, range: (_u, min, max) => [min - 43_200, max + 43_200] }, y: { range: (_u, _min, max) => [0, max > 0 ? max * 1.1 : 1] } },
        axes: [
          {
            ...axis,
            size: 26,
            grid: { show: false },
            // On short ranges uPlot proposes sub-day ticks, which repeat the same date.
            splits: (_u, _axis, _min, _max, step) => xs.filter((_, i) => i % Math.ceil(step / 86_400) === 0),
            values: (_u, ticks) => ticks.map((t) => new Date(t * 1000).toISOString().slice(5, 10)),
          },
          { ...axis, size: 62, values: (_u, ticks) => ticks.map((t) => (value === costOf ? "$" : "") + compact.format(t)) },
        ],
        series: [
          {},
          {
            fill: v("--foreground"),
            width: 0,
            paths: uPlot.paths.bars!({ size: [0.58, 34], gap: 1, radius: 0.06 }),
            points: { show: false },
          },
        ],
        hooks: { setCursor: [(u) => setHover(u.cursor.idx ?? null)] },
      },
      [xs, values],
      node,
    )
    const ro = new ResizeObserver(() => plot.setSize({ width: node.clientWidth, height }))
    ro.observe(node)
    return () => {
      ro.disconnect()
      plot.destroy()
    }
  }, [keys, values, value, dark])

  return (
    <section className="min-w-0">
      <div className="mb-3 flex items-baseline justify-between gap-2">
        <h2 className="text-[15px] font-semibold tracking-tight">
          {title} <span className="block text-xs font-normal tracking-normal text-muted-foreground lg:ml-1 lg:inline">{unit}</span>
        </h2>
        <span className="num text-right text-xs text-muted-foreground">
          {hover !== null && keys[hover] ? (
            <>
              <span className="block lg:inline">{keys[hover]}</span> {amount(days.find((d) => d.key === keys[hover]))}
            </>
          ) : (
            <><span className="block lg:inline">total</span> {amount(total)}</>
          )}
        </span>
      </div>
      <div ref={el} className="w-full" style={{ height }} />
    </section>
  )
}
