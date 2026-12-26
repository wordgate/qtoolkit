# growth

Event tracking and conversion funnels for WordGate products: define funnels in Go,
record events from the server (`Track`) and from clients (`POST /growth/t`), and show
reports with one embedded script (`growth.js`) — no build step. Charts use a vendored
[Apache ECharts](https://echarts.apache.org) bundle (`assets/echarts/`, Apache-2.0), served by
`Mount` and loaded only by pages that show a `<growth-funnel>`.

Storage is MySQL through [`qtoolkit/db`](../db) (`database.dsn`). Two optional keys
(template: [`growth_config.yml`](growth_config.yml)):

- `growth.cookie_domain` — domain of the `growth_anon` and `growth_touch` cookies, e.g.
  `.example.com` to share them across subdomains; empty = this host only.
- `growth.secret` — signs handoff tokens, at least 32 bytes (needed only for `Token`).

## Quick start: a checkout funnel

```go
var checkout = growth.Funnel("checkout", "Checkout",
	growth.Step("Saw checkout", "checkout_view"),
	growth.Step("Clicked pay", "pay_click"),
	growth.Step("Paid", "paid"),
).Within(24 * time.Hour).Ask("How many people who open checkout pay?")

func init() { growth.ServerOnly("paid") } // clients may not send it

func main() {
	viper.SetConfigFile("config.yml")
	viper.ReadInConfig()
	if err := growth.Migrate(); err != nil { log.Fatal(err) }

	r := gin.Default()
	growth.Mount(r.Group("/growth"), growth.Hooks{
		Scope:  func(c *gin.Context) string { return "shop1" },
		UserID: func(c *gin.Context) string { return currentUserID(c) },   // "" when logged out
		Admin:  func(c *gin.Context) ([]string, bool) { return nil, isAdmin(c) },
	})
	// In the NextPay webhook, when an order is paid:
	//   growth.Track(ctx, growth.Event{Name: "paid", Scope: "shop1", UserID: uid,
	//       Value: order.AmountCents, Props: growth.Props{"plan": order.Plan}})
	r.Run(":8080")
}
```

```html
<script src="/growth/growth.js"></script>
<script>growth.track('checkout_view')</script>
<button onclick="growth.track('pay_click', {plan: 'pro'})">Pay</button>

<!-- admin page -->
<growth-funnel funnel="checkout" from="2026-11-01" to="2026-11-30"
               filter="country:JP" group="props.plan"></growth-funnel>
```

A runnable demo lives in [`example/`](example/main.go):
`go run -tags example ./example -dsn '<mysql dsn>'`, then open http://127.0.0.1:8099/.

## Defining funnels

| API | Meaning |
|---|---|
| `Funnel(key, title, steps...)` | define and register; panics on a duplicate key or an empty step |
| `.Within(d)` | window from the entry step to the last step (default 7 days, inclusive) |
| `.Ask(q)` | the one-line question shown in reports |
| `Step(label, events...)` | a step matches any of the events |
| `.Where(dim, value)` | step filter; a trailing `*` is a prefix match (`Where("path", "/guides/*")`) |
| `ServerOnly(events...)` | events clients may not send |
| `Events(events...)` | events recorded but not (yet) in any funnel |

Unknown events are dropped. Dimensions (for `Where`, `group`, `filter`): `client`, `path`,
`ref_host`, `utm_source`, `utm_medium`, `utm_campaign`, `country`, `device`, `os`,
`app_version`, `source` (utm_source, else ref_host, else `direct`), `props.<key>`.

How a funnel is counted:
- A person is the user id, else the user linked to the anon id, else the anon id.
  Any event carrying both an anon id and a user id links them.
- Every step-1 event in the range is a candidate entry; each later step takes the earliest
  match at or after the previous step and within the window. The deepest walk wins.
- A person's value for a dimension is the first non-empty value along the steps they
  reached, from the entry on (empty shows as `unknown`). A filter is the same as picking one group.
- `value` is the sum of completers' last-step event values within the window.

## Hooks

| Hook | Purpose |
|---|---|
| `Scope(c)` | which scope (tenant, brand, site) an incoming event belongs to |
| `UserID(c)` | the logged-in user from the request's own auth; the body can never set it |
| `Admin(c)` | scopes this request may read (empty = all); `false` = 403. No hook = always 403 |
| `Enrich(c, *Event)` | optional: country, app_version, anything from the request |

The per-IP rate limit uses gin's `c.ClientIP()`. Behind a proxy, configure
`engine.SetTrustedProxies(...)` so clients cannot spoof `X-Forwarded-For`.

## Endpoints (under the mounted group)

- `POST /t` — ingest; always `204`.
- `GET /funnels` — funnel definitions, dimensions, and `dropped`: `{queue_full, rate_limited,
  bot, invalid, write_failed}` — counts of events dropped by this process since it started
  (not shared between processes, reset on restart). `write_failed`: the database refused a
  batch or did not finish it in 10 s; the batch is lost and the log says why.
- `GET /funnels/:key?from=YYYY-MM-DD&to=YYYY-MM-DD&scope=&filter=dim:v,dim:v&group=` —
  report JSON (`steps`, `daily`, `value`, `groups`). `to` is inclusive; default last 30 days;
  at most 90 days. `400` for a bad range or too many events, `403`, `404`.
- `GET /growth.js` — tracker and `<growth-funnel>`.
- `GET /echarts-6.1.0-common.min.js` — the chart library, cached for a year.

### Ingest wire format (native apps)

```json
{"sent": 1764720000500, "gt": "<optional token>",
 "events": [{"eid": "<uuid v4>", "name": "page_view", "anon": "<device id>", "at": 1764720000000,
             "client": "ios", "path": "/pricing", "ref": "https://t.co/x",
             "utm_source": "app", "props": {"plan": "pro"}}]}
```

- Any Content-Type; body read as JSON, at most 64 KB and 50 events.
- `eid` is required (UUID); a resent eid is stored once.
- `at` is unix milliseconds, clamped to the last 7 days; missing = now.
- `client` is required from native apps (growth.js sends `web`).
- `eid` from clients must be a version-4 UUID (server `EID`s are v5, so a client cannot
  take the eid of a server event).
- Top-level `sent` (unix ms, the client clock at send time): when set, every `at` is shifted
  by the server's clock difference, then clamped.
- Top-level `gt`: a handoff token (see below).
- UTM fields: explicit `utm_source`, `utm_medium`, `utm_campaign` on the item win, else they
  are read from `path`'s query; only the host of `ref` is kept.
- Dropped: unknown and `ServerOnly` events, bot user agents, anything over 120 events
  per IP per minute or 6000 per minute in total. `Sec-GPC: 1` keeps the event but drops
  anon and user.

## growth.js

- `growth.track(name, props)` — batched; sent with `fetch(keepalive)` after 1 s or 20
  events, and with `sendBeacon` when the page is hidden.
- On load it reads `growth_anon` from the cookie (else localStorage, else a new UUID), moves a
  `gt` query parameter into sessionStorage and removes it from the URL, and stamps each batch
  with `sent`. It never writes cookies.
- It sends only what the server keeps: the page path plus its `utm_*` parameters (the rest of
  the query, e.g. login or invite tokens, never leaves the browser) and the referrer's origin.
- `growth.optOut()` / `growth.optIn()` — while opted out nothing is sent.
- `growth.headers = {Authorization: 'Bearer …'}` — extra headers for report requests.
- `<growth-funnel funnel from to scope filter group show>` — re-fetches when a query attribute
  changes. Parts: `totals` (entered, completed, conversion, value), `funnel` (a bar per step),
  `daily` (entered and completed per day), `groups` (conversion per group); each chart has a
  table view. `show` lists the parts to display, e.g. `show="funnel"`; absent = all. Group keys
  and labels come from visitors and are escaped in tooltips.
- Colors are CSS custom properties, set on the element or any ancestor; unset ones follow the
  system light/dark default:

  ```html
  <growth-funnel funnel="checkout" show="funnel" style="--growth-bg: #0f2a24;
    --growth-text: #e8f5f0; --growth-color: #2fbf8f; --growth-track: #1d4a3f"></growth-funnel>
  ```

  | Property | Used for |
  |---|---|
  | `--growth-bg`, `--growth-border` | card background and border (`transparent` for none) |
  | `--growth-text`, `--growth-muted` | labels and values; captions and axes |
  | `--growth-grid` | gridlines and axis lines |
  | `--growth-color`, `--growth-color-2` | step and group bars, "entered" line; "completed" line |
  | `--growth-track` | the bar track (the whole) behind each bar |

## Accuracy and joining

**Cookies.** The server is the only cookie writer, so mount growth on the same site as the
pages. `growth_anon` (the anon id, 400 days) and `growth_touch` (the last non-direct
campaign: UTM or external referrer host, 30 days) are set by `POST /t`. Cookies are written
only for requests that are not `Sec-Fetch-Site: cross-site`, and an existing `growth_anon`
is never overwritten. A cross-site request gets a user only when it carries
`Authorization: Bearer …` (app webviews such as `capacitor://localhost` or Tauri), and its
cookies are removed first. For such requests the `UserID` hook must verify the bearer token
itself, never fall back to the session cookie or to context set by session middleware: a hostile
page can add a junk bearer header. Otherwise another site could link an anon id of its choice
to a logged-in visitor. `Sec-GPC: 1` disables cookies, anon, user and links. An item with no
UTM and no external referrer inherits the touch, so later pages and return visits keep their
campaign; a referrer inside the site or `growth.cookie_domain` is not a source.

**Server steps.**
- `AnonID(c)` returns the request's `growth_anon` ("" if absent). Pass it to `Track` in
  signup and checkout handlers to link the browser to the user at once:
  `growth.Track(ctx, growth.Event{Name: "signup", UserID: uid, AnonID: growth.AnonID(c)})`.
- `EID(kind, key)` is a deterministic UUID. A retried webhook is stored once:
  `growth.Track(ctx, growth.Event{Name: "paid", EID: growth.EID("paid", orderID), ...})`.
- `Close(ctx)` writes everything queued. Call it in your shutdown path after the HTTP server
  and the workers have stopped: what `Track` queues later is lost at exit. growth installs no
  signal handlers. It returns `ctx.Err()` on timeout.

**Handoff tokens.** `Token(userID, ttl)` returns a signed token; append it to links from the
app, email or SMS as `?gt=<token>`. growth.js sends it with the first batch, and the server
links that browser's anon id to the user. A token is honored only when every item in the
batch carries the same non-empty anon id (one token joins one browser). It proves only that
the link was issued for that user and never authenticates; a forwarded link attributes the
forwardee's browsing to that user. A page that tracks nothing sends nothing, so pages reached
through token links must track at least a `page_view`.

**Business attributes.** `Users(fn)` supplies `map[userID]map[key]value` (tier, cohort,
owner) at query time; `fn` is called in chunks of 1000 ids, only when a report uses
`user.<key>` in `group` or `filter` (not step `Where`). People without that key, and
anon-only people, show as `unknown`. Without `Users`, such reports fail with `ErrNoUsers`
(400 at the endpoint).

**Erasure.** `Forget(ctx, userID)` deletes the user's events and links, and the anonymous
events of browsers linked to that user and to no one else. It ignores scopes, as links and
reports do: an id is one person in all of them. Returns the events deleted; `ErrNoUserID` for
an empty id.
- Once it has returned without an error, no process brings the data back, not even one that
  still had events of the user in its queue: `growth_forgotten` names the user and their
  browsers, and every process applies it to what it writes. Hosts' clocks must agree within 1 s.
- After an error call it again until it succeeds. A repeat also finds the browsers whose links
  are gone.
- A user who comes back is recorded as usual. If the link to their browser was already stored,
  it may go with the erasure; their next event with both ids links them again.
- One limit: a link that another process had not written yet is unknown to `Forget`. That
  browser's anonymous events stay, linked to nobody.

**Conventions.**
- Record key steps (signup, checkout, paid) on the server with `Track` or `Facts`; ad
  blockers drop 10-30 % of client events. Use client events for soft steps.
- Put event-time state in `props`; get current state through `Users`.
- Refunds: an event with a negative `value`, or via `Facts`.

## Go API for reports and jobs

- `Report(ctx, key, Query)` — the same query as the endpoint. `Query.Links` adds anon→user
  links (stored links win).
- `Facts(fn)` — optional: supply `ServerOnly` events from your own tables at query time,
  so payment numbers match your records. Use Facts or Track for them, never both.
- `Compute(f, events, links, q)` — the pure computation, no database.
- `Sweep(ctx, olderThan)` — delete events received before now-olderThan; schedule it yourself.
  It also deletes entries of `growth_forgotten` older than 24 h.
- `Migrate()` — create or update `growth_events`, `growth_links` and `growth_forgotten`. Run it
  before a new version starts: without its tables every write fails.

Limits: at most 500,000 events per report; props over 1 KB are dropped; strings are cut
to their column width.

## Tests

DB tests need a real MySQL: `GROWTH_TEST_DSN='root:pw@tcp(127.0.0.1:3306)/growth?parseTime=true&loc=UTC' go test ./...`.
Without it they skip locally and fail in CI.

`spec/Forget.tla` describes `Forget` and the writers by hand: change it with the code, then run its
`.matrix` and `.mutations`.
