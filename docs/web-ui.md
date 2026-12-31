# Web UI

A UI embedded in the binary at `/ui/`. It reads the request log and the gateway's in-memory state. It has two kinds of action: a price sync (same as `verbatim pricing sync`) plus a model-list fetch, and a configuration reload (same as `SIGHUP`). None of them changes the configuration file or a logged row. The configuration file stays the only source of truth: no settings, no key management, no provider editing. That line is what keeps verbatim from growing into a management system.

## Stack and build

`web/` is a Vite + React + TypeScript + Tailwind + shadcn/ui project. `pnpm build` writes to `internal/ui/dist`, which is committed and embedded with `go:embed`, so a Go build never needs Node. Charts use uPlot.

```sh
cd web
pnpm install
pnpm dev     # http://localhost:5173/ui/, proxies /ui/api to $VERBATIM_URL (default http://127.0.0.1:8080)
pnpm build   # then commit internal/ui/dist
```

When `server.api_key` is set, the UI asks for it once and sends it as a bearer token; `/ui/api` accepts only `Authorization: Bearer`, and the static assets are public.

Each tab keeps its last results, filters, and scroll position in memory. Switching back shows those results immediately and fetches fresh data, recalculating relative time ranges. Only the visible tab polls. Reloading the page or saving or forgetting the API key clears all tab state.

## Style

The UI follows the system light or dark theme. Backgrounds, text, rules, and charts use black, white, and neutral grays. Color is reserved for state, such as failover, an open breaker, or a moved pin. Status dots sit beside the status code or label. When no results are available yet, a loading message appears after 150 ms. Views reserve space for the scrollbar so the toolbar stays put as results load.

Dense tables use right-aligned, monospaced numbers. On narrow screens, tables scroll horizontally and the Requests toolbar groups secondary filters under **Filters**, with a count of active filters. Time, client model, and status come first so they stay in view as long as possible. Details open in a drawer or an expanded row.

## Views

- **Requests.** One row per request: time, protocol and operation with a stream marker, client model and where it went, status and outcome with the attempt count and a moved pin, time to first byte and total, output speed, token columns, cost. Hovering cache read shows the cache hit rate, hovering output the reasoning tokens. Filters for time range, protocol, provider, route, status class, outcome, model substring, errors only. A live mode appends rows by polling.
- **Request detail**, opened from a row. Timing, output speed, cache hit rate, reasoning tokens, the routing explanation (route, candidates, order, ownership, pin state, breaker skips), the attempt timeline with error excerpts, the raw usage object, and the cost breakdown: each token column times its stored unit price, with the total and the price key.
- **Usage.** Totals for the range and a breakdown by model, provider, route, or day, including cache hit rate and output speed, with a daily chart of cost and tokens. Every aggregate states how many requests had no price or no usage, and the view lists the model names that still have no price.
- **Models.** The names `/v1/models` lists, in its order: per name, the protocols that list it and the route serving each, the first-tier providers, and the text price (a range when targets differ). A row expands to the targets per protocol with priority, upstream model, and price, looked up as a request's would be (text and image prices for an `images` target). Only targets whose endpoint lists their upstream model are shown, so an exact-name route that no endpoint lists has none. Below the table: pattern routes that list no name (they still route what they match) and endpoints whose last model-list fetch failed, with the error on hover. Actions: Sync prices, Fetch model lists.
- **Providers.** Live state per endpoint: breaker (closed, open until when, half-open), consecutive counted failures, committed / failover / `upstream_error_event` / `truncated` counts over the last hour, active pins, model-list age or fetch error, dropped log rows. Below it, the served configuration, redacted, with Reload config.

## Derived metrics

The UI computes these from logged columns; an aggregate sums the columns first.

- **Cache hit rate**: `cache_read / (input + cache_read + cache_write)`. A row whose upstream omits cache details has null cache columns and its whole prompt in `input_tokens` ([usage-and-pricing.md](usage-and-pricing.md#usage-extraction)): it shows no rate and counts as 0% in aggregates, as image requests do.
- **Output speed**: `output_tokens / (total_ms − attempts_ms)` in tokens per second, as OpenRouter and Artificial Analysis define it: reasoning tokens and time to first token included. The time is measured at verbatim, so a long prefill or a slow client lowers it. Only a completed 2xx `create` with output has one.

## API

Under `/ui/api/`: `GET requests` (filters, cursor pagination, `after=` for the live tail), `GET requests/{id}` (the numeric row id), `GET usage`, `GET providers`, `GET models`, `POST models/refresh` (fetches every list, then answers like `GET models`), `GET config`, `POST pricing/sync`, `POST config/reload` (returns the new file's warnings, or 422 with the reason it was refused).

`GET config` masks `server.api_key`, every provider `key`, and every `headers` value, and strips userinfo from `base_url`s. The API rejects cross-origin browser requests other than `GET`, `HEAD`, and `OPTIONS` (`http.CrossOriginProtection`), so another site cannot trigger a sync or reload on a loopback server without `server.api_key`.
