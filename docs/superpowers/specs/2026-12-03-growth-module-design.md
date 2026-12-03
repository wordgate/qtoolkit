# qtoolkit `growth` module — design

Status: approved direction (owner, 2026-12-03). Owner rulings: MySQL only; qtoolkit leads the design, consumers (k2app first) adapt to it — not the other way round.

## Intent

Every WordGate product needs to answer "of the people who did A, how many reached Z, and where did they stop?". k2app built this once (~4,500 lines of Go plus a 1,468-line admin UI). `growth` packages the generic part so that a new product gets a working funnel — recording **and** a chart — with about 15 lines of Go and one script tag.

Success:
- A new product (e.g. a NextPay checkout funnel) is live in < 30 lines total, including viewing the result.
- Viewing a funnel needs no frontend work: drop in `<growth-funnel>`.
- k2app can move onto it and delete its compute / ingest / queue / admin code (k2app adapts; no compatibility knobs here).

Non-goals (v1): Postgres, a separate service, ClickHouse, cohort/retention charts, web→app IP attribution, real-time streaming.

Anti-goals: an options soup; app-specific vocabulary (brand, sid/did, paywall, cents-paid-vs-list) in the module; compatibility switches for k2app's current tables or wire formats.

## Approaches considered

1. **Port k2app as-is** (first sketch, `qtoolkit/funnel`): config struct, configurable scope column, per-surface anon kinds, FactSource projection, k2app wire formats kept. Best for k2app migration, but ~12 exported entry points, half of them existing only for k2app; no frontend help. Rejected: fails "dead simple".
2. **Library + JSON only** (no JS): smaller, but every product rebuilds tracking clients and charts — exactly the 1,468-line cost k2app paid. Rejected.
3. **`growth` package with funnels as values, one `Mount`, an embedded JS for tracking and display** — chosen. New consumers get the most; k2app pays a one-time adaptation.

## Shape

```go
import "github.com/wordgate/qtoolkit/growth"

var checkout = growth.Funnel("checkout", "Checkout",
    growth.Step("Saw checkout", "checkout_view"),
    growth.Step("Clicked pay", "pay_click"),
    growth.Step("Paid", "paid"),
).Within(24 * time.Hour)

func init() { growth.ServerOnly("paid") }

// server-side record (facts are recorded when they happen)
growth.Track(ctx, growth.Event{Name: "paid", Scope: "shop1", UserID: "42", Value: 990, Props: growth.Props{"plan": "pro"}})

// one line mounts ingest, queries and the JS
growth.Mount(r.Group("/growth"), growth.Hooks{
    Scope:  func(c *gin.Context) string,          // which scope an incoming event belongs to
    UserID: func(c *gin.Context) string,          // logged-in user from the request's own auth, "" if none
    Admin:  func(c *gin.Context) ([]string, bool), // scopes this request may read; false = forbidden
    Enrich: func(c *gin.Context, e *growth.Event), // optional: country, app_version, anything from the request
})
```

```html
<script src="/growth/growth.js"></script>
<script>growth.track('pay_click', {plan: 'pro'})</script>

<growth-funnel funnel="checkout" from="2026-11-01" to="2026-11-30"
               filter="country:JP" group="props.plan"></growth-funnel>
```

### Public Go API (complete list)

| Name | Purpose |
|---|---|
| `Funnel(key, title string, steps ...StepDef) *FunnelDef` | define and register a funnel |
| `(*FunnelDef).Within(d)` / `.Ask(question)` | window (default 7d) / one-line question shown in reports |
| `Step(label string, events ...string) StepDef` | a step: any of the events |
| `(StepDef).Where(dim, value string)` | step filter; `value` ending in `*` is a prefix match (`Where("path", "/guides/*")`) |
| `ServerOnly(events ...string)` | events clients may not send (facts) |
| `Track(ctx, Event) bool` | non-blocking server-side record. `Event` exposes every stored field (EID, AnonID, Client, At, Path, …), so adapters for old client endpoints keep dedup and timestamps |
| `Mount(*gin.RouterGroup, Hooks)` | `POST /t`, `GET /funnels`, `GET /funnels/:key`, `GET /growth.js` |
| `Report(ctx, key string, Query) (Result, error)` | the same query as the endpoint, for Go callers (MCP tools, jobs). `Query.Links` adds extra anon→user links (k2app's inferred attribution); stored links win |
| `Facts(fn FactsFunc)` | optional: `ServerOnly` events projected from the app's own tables at query time instead of (never in addition to) `Track` |
| `Compute(f *FunnelDef, events []Event, links map[string]string, q Query) Result` | pure function, no DB |
| `Sweep(ctx, olderThan) (int64, error)` | retention; app schedules it |
| `Migrate() error` | create tables |

The registered event set = all events named by funnels + `ServerOnly` + `growth.Events(...)` for events recorded but not (yet) in any funnel. Unknown events are dropped at ingest.

### Event and storage (MySQL via qtoolkit `db`)

`growth_events`: `id`, `at` (client time clamped to [now-7d, now] at ingest; `Track` is not clamped, so backfills work), `received_at`, `eid` varchar(36) unique nullable, `scope` varchar(32), `name` varchar(48), `client` varchar(16) (`web` set by growth.js, required from native apps, empty for server events), `anon_id` varchar(64), `user_id` varchar(64), `value` bigint, `path` varchar(255), `ref_host`, `utm_source`, `utm_medium`, `utm_campaign`, `country` varchar(2), `device`, `os`, `app_version`, `props` JSON (≤1 KB).
Indexes: `(name, at)`, `received_at`, `user_id`, unique `eid`.

`growth_links`: `anon_id`, `user_id`, `scope`, `created_at`; unique `(anon_id, user_id)`.

Decisions:
- `user_id` is a string, so products with UUID users fit.
- No anon kind: anon ids are random and do not collide. `client` is a column because steps filter on it (`Where("client", "web")` never matches server events).
- plan / source / channel are props, not columns. Columns are only what the module itself fills from the request (path, referrer, UTM, device, os) plus what a hook supplies (country, app_version).
- One `value` column (integer, app-defined unit) replaces k2app's two amount columns.
- Writes: bounded in-process queue, batched inserts, eid dedup `ON DUPLICATE KEY` ignore, drop and count on overload. Every string is cut to its column width and made valid UTF-8 before enqueue, so one bad row cannot fail a batch.
- Linking: any event carrying both `anon_id` and `user_id` links them (deduped in process). There is no separate identify call.

### Ingest

One endpoint, `POST /growth/t`, body `{"events":[{"eid","name","anon","at","path","ref","props"}...]}`, used by growth.js and native apps alike. `UserID` comes from `Hooks.UserID` (the request's own auth), never from the body. Built-in rules:
- unknown or `ServerOnly` events are dropped
- bot user agents are dropped
- `Sec-GPC: 1` keeps the event but drops anon and user
- per-IP and global rate limits
- at most 50 events per request

Device and os come from the User-Agent; UTM fields from the event's page URL.

### Compute (ported from k2app's computeFunnel)

People: a user id, else the anon id's linked user (earliest link), else the anon id; events with neither are skipped. For each person:
- every event matching step 1 inside `[from, to)` is a candidate entry
- from a candidate, each later step takes the earliest matching event at or after the previous step and no later than entry + window
- the deepest walk wins; ties go to the earliest candidate

Output per step: count, rate from previous, rate from first, lower-median seconds from previous. Also daily entered/completed (UTC, every day in range), groups, and the summed `value` of completers' last-step events within the window.

Dimensions (for `group`, `filter` and `Where`): `client`, `path`, `ref_host`, `utm_source`, `utm_medium`, `utm_campaign`, `country`, `device`, `os`, `app_version`, `source` (utm_source → ref_host → `direct`), `props.<key>`. A person's value for a dimension = the first non-empty value along their reached steps, starting at the entry. This covers both "landing page" (set on entry) and "plan" (known only at checkout) with one rule.
- `filter=dim:value[,dim:value]` keeps only people whose values match, so a filter is the same as picking one group.
- Groups: top 50 by step-1 count (ties by key), the rest folded into `(other)`; empty values show as `unknown`.

Limits: range ≤ 90 days; ≤ 500k events loaded per query (counted first; the query fails with a clear message instead of loading).

### growth.js (embedded, no build step, no dependencies)

- `growth.track(name, props)`: anon id in localStorage (or a random in-memory id if storage is blocked); an eid per event; batched, sent as `text/plain` JSON (no CORS preflight) with `sendBeacon` on `pagehide` and `fetch` otherwise; client, page path and referrer attached automatically.
- `growth.optOut()` / `growth.optIn()`: a localStorage flag; while opted out the tracker sends nothing and drops its queue.
- `growth.headers = {...}`: extra headers for report requests, for consoles that authenticate with bearer tokens.
- `<growth-funnel funnel from to scope filter group>`: a custom element that fetches `/growth/funnels/:key` (credentials included, plus `growth.headers`) and renders step bars (count, rates, median time), a daily strip and a group table. Shadow DOM, inherits font; no chart library.

### What stays in each app

Funnel and event definitions; the three hooks; calling `Track` for server facts (payments, signups, refunds); scheduling `Sweep`; their own tracking calls. k2app additionally keeps its inferred attribution and retention cohorts and adapts its clients to `/growth/t`.

### Registry rules

Funnels are registered at package init. A duplicate funnel key panics (programmer error, caught by any test). Steps register their events automatically, so a step can never name an unknown event. `Mount` and `Report` with no funnels still work, and return an empty list.

### Scope and access

`Hooks.Admin` returns the scopes a request may read. A report's `scope` parameter must be inside that set; with no parameter the report covers all allowed scopes. One product with one tenant returns `[]string{""}` or its own name.

## Left to the builder

File layout inside the module, internal names, the exact JSON field names of `Result` (camelCase, close to k2app's FunnelResult), the chart's visual details.
