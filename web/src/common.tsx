import { useId, useState, type ReactNode } from "react"
import { CheckIcon, Clock3Icon, CopyIcon, SearchIcon } from "lucide-react"
import { AuthError, getKey, setKey, type RequestRow } from "@/api"
import { RANGES, type RangeId, type TimeRange } from "@/format"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import { cn } from "@/lib/utils"

// Small pieces shared by the views: state marks, null dashes, the key
// prompt, and the filter controls.

export type Tone = "ok" | "warn" | "err" | "info" | "none"

const toneBg: Record<Tone, string> = {
  ok: "bg-ok",
  warn: "bg-warn",
  err: "bg-err",
  info: "bg-info",
  none: "bg-faint",
}

// Mark is the one place color carries meaning: a small dot before a label.
export function Mark({ tone, children, className }: { tone: Tone; children?: ReactNode; className?: string }) {
  return (
    <span className={cn("inline-flex items-baseline gap-1.5 whitespace-nowrap", className)}>
      <span aria-hidden className={cn("size-[7px] shrink-0 self-center rounded-full", toneBg[tone])} />
      {children}
    </span>
  )
}

export function Dash() {
  return <span className="text-faint">–</span>
}

// requestState classifies a row for its status mark: an error status or a
// non-completed outcome is an error; a success after failed attempts is a
// failover; a client that left is neutral.
export function requestState(r: RequestRow): { tone: Tone; note: string | null } {
  if (r.outcome === "client_cancelled") return { tone: "none", note: "client left" }
  const note: Record<string, string> = {
    upstream_error_event: "error event",
    truncated: "truncated",
    gateway_error: "gateway error",
  }
  if (r.status >= 400 || r.outcome !== "completed") return { tone: "err", note: note[r.outcome] ?? null }
  if (r.attempts > 1) return { tone: "warn", note: "failover" }
  return { tone: "ok", note: null }
}

// outputSpeed is a row's output tokens per second of total_ms - attempts_ms,
// or null outside a completed 2xx create with output (docs/web-ui.md).
export function outputSpeed(r: RequestRow): number | null {
  const ms = r.total_ms - r.attempts_ms
  if (r.operation !== "create" || r.status < 200 || r.status > 299 || r.outcome !== "completed") return null
  if (r.output_tokens === null || r.output_tokens <= 0 || ms <= 0) return null
  return (r.output_tokens * 1000) / ms
}

// cacheHit is the share of the prompt read from cache, or null without a
// prompt count or when the upstream reported no cache details.
export function cacheHit(input: number | null, read: number | null, write: number | null): number | null {
  if (input === null || (read === null && write === null)) return null
  const prompt = input + (read ?? 0) + (write ?? 0)
  return prompt > 0 ? (read ?? 0) / prompt : null
}

export const pinTone = (state: string): Tone => (state === "moved" ? "info" : "none")

// Delay only the indicator so fast tab switches never flash a placeholder.
export function Loading() {
  return (
    <p role="status" className="py-6 text-center text-xs text-muted-foreground transition-opacity delay-150 duration-0 starting:opacity-0">
      Loading…
    </p>
  )
}

export function ErrorLine({ error, onRetry }: { error: Error; onRetry?: () => void }) {
  if (error instanceof AuthError) return <KeyPrompt />
  return (
    <div className="flex flex-wrap items-center gap-3 py-6 text-err-ink">
      <Mark tone="err" className="wrap-anywhere whitespace-normal">Could not load: {error.message}</Mark>
      {onRetry && (
        <Button variant="outline" size="sm" onClick={onRetry}>
          Retry
        </Button>
      )}
    </div>
  )
}

// KeyPrompt asks for server.api_key in place, stores it, and every view
// refetches through the key version.
export function KeyPrompt() {
  const id = useId()
  const [value, setValue] = useState("")
  const rejected = getKey() !== null
  return (
    <form
      className="flex max-w-xl flex-wrap items-center gap-x-3 gap-y-2 py-6"
      onSubmit={(e) => {
        e.preventDefault()
        if (value.trim()) setKey(value.trim())
      }}
    >
      <label htmlFor={id} className="basis-full text-muted-foreground">
        {rejected
          ? "The stored API key was rejected. Enter server.api_key again."
          : "This gateway requires its API key (server.api_key) to show data."}
      </label>
      <Input
        id={id}
        type="password"
        autoComplete="current-password"
        autoFocus
        className="w-72 max-w-full"
        placeholder="API key"
        value={value}
        onChange={(e) => setValue(e.target.value)}
      />
      <Button type="submit" disabled={!value.trim()}>
        Use key
      </Button>
    </form>
  )
}

export function CopyButton({ text, label }: { text: string; label: string }) {
  const [done, setDone] = useState(false)
  // Browsers offer the clipboard only on HTTPS and localhost.
  if (!navigator.clipboard) return null
  return (
    <Button
      variant="ghost"
      size="icon-sm"
      aria-label={label}
      title={label}
      onClick={() => {
        void navigator.clipboard.writeText(text).then(
          () => {
            setDone(true)
            window.setTimeout(() => setDone(false), 1400)
          },
          () => {},
        )
      }}
    >
      {done ? <CheckIcon className="text-ok-ink" /> : <CopyIcon />}
    </Button>
  )
}

export function SearchInput({ className, ...props }: React.ComponentProps<typeof Input>) {
  return (
    <div className={cn("relative", className)}>
      <SearchIcon aria-hidden className="pointer-events-none absolute top-1/2 left-2.5 size-3.5 -translate-y-1/2 text-muted-foreground" />
      <Input type="search" className="pl-8" {...props} />
    </div>
  )
}

// FilterSelect is a labeled select whose first option means "no filter".
export function FilterSelect({
  label,
  value,
  onChange,
  options,
}: {
  label: string
  value: string
  onChange: (v: string) => void
  options: readonly (string | { value: string; label: string })[]
}) {
  const active = value !== ""
  return (
    <Select value={value || "__any"} onValueChange={(v) => onChange(v === "__any" ? "" : v)}>
      <SelectTrigger aria-label={label} className={cn(active && "border-border bg-surface")}>
        <span className={cn(active && "text-muted-foreground")}>{label}</span>
        {active && <SelectValue />}
      </SelectTrigger>
      <SelectContent>
        <SelectItem value="__any">Any</SelectItem>
        {options.map((o) => {
          const { value: v, label: l } = typeof o === "string" ? { value: o, label: o } : o
          return (
            <SelectItem key={v} value={v}>
              {l}
            </SelectItem>
          )
        })}
      </SelectContent>
    </Select>
  )
}

export function RangePicker({
  value,
  onChange,
  presets = RANGES.map((r) => r.id),
}: {
  value: TimeRange
  onChange: (r: TimeRange) => void
  presets?: readonly RangeId[]
}) {
  return (
    <>
      <Select value={value.id} onValueChange={(id) => onChange({ ...value, id: id as RangeId })}>
        <SelectTrigger aria-label="Time range" className="border-input px-2.5 shadow-xs">
          <Clock3Icon aria-hidden className="size-3.5" />
          <SelectValue />
        </SelectTrigger>
        <SelectContent>
          {RANGES.filter((r) => presets.includes(r.id)).map((r) => (
            <SelectItem key={r.id} value={r.id}>
              {r.label}
            </SelectItem>
          ))}
        </SelectContent>
      </Select>
      {value.id === "custom" && (
        <span className="inline-grid max-w-full grid-cols-[auto_minmax(0,1fr)] items-center gap-1.5 max-sm:order-last max-sm:w-full sm:flex sm:flex-wrap">
          <span className="text-muted-foreground sm:hidden">From</span>
          <Input
            type="datetime-local"
            aria-label="From"
            className="num w-auto max-w-full"
            value={value.from}
            onChange={(e) => onChange({ ...value, from: e.target.value })}
          />
          <span className="text-muted-foreground max-sm:capitalize">to</span>
          <Input
            type="datetime-local"
            aria-label="To"
            className="num w-auto max-w-full"
            value={value.to}
            onChange={(e) => onChange({ ...value, to: e.target.value })}
          />
        </span>
      )}
    </>
  )
}

export function SectionTitle({ children, aside }: { children: ReactNode; aside?: ReactNode }) {
  return (
    <div className="mb-3 flex items-center justify-between gap-3">
      <h2 className="text-[15px] font-semibold tracking-tight">{children}</h2>
      {aside && <div className="text-muted-foreground">{aside}</div>}
    </div>
  )
}
