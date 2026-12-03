# growth

Event tracking and conversion funnels for WordGate products: define funnels in Go,
record events from the server (`Track`) and from clients (`POST /growth/t`), and show
reports with one embedded script (`growth.js`) — no build step, no chart library.

Storage is MySQL through [`qtoolkit/db`](../db) (`database.dsn`). growth has no
configuration of its own.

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
- `GET /funnels` — funnel definitions and dimensions.
- `GET /funnels/:key?from=YYYY-MM-DD&to=YYYY-MM-DD&scope=&filter=dim:v,dim:v&group=` —
  report JSON (`steps`, `daily`, `value`, `groups`). `to` is inclusive; default last 30 days;
  at most 90 days. `400` for a bad range or too many events, `403`, `404`.
- `GET /growth.js` — tracker and `<growth-funnel>`.

### Ingest wire format (native apps)

```json
{"events": [{"eid": "<uuid v4>", "name": "page_view", "anon": "<device id>", "at": 1764720000000,
             "client": "ios", "path": "/pricing?utm_source=app", "ref": "https://t.co/x",
             "props": {"plan": "pro"}}]}
```

- Any Content-Type; body read as JSON, at most 64 KB and 50 events.
- `eid` is required (UUID); a resent eid is stored once.
- `at` is unix milliseconds, clamped to the last 7 days; missing = now.
- `client` is required from native apps (growth.js sends `web`).
- UTM fields are read from `path`'s query; only the host of `ref` is kept.
- Dropped: unknown and `ServerOnly` events, bot user agents, anything over 120 events
  per IP per minute or 6000 per minute in total. `Sec-GPC: 1` keeps the event but drops
  anon and user.

## growth.js

- `growth.track(name, props)` — batched; sent with `fetch(keepalive)` after 1 s or 20
  events, and with `sendBeacon` when the page is hidden.
- `growth.optOut()` / `growth.optIn()` — while opted out nothing is sent.
- `growth.headers = {Authorization: 'Bearer …'}` — extra headers for report requests.
- `<growth-funnel funnel from to scope filter group>` — re-fetches when an attribute changes.

## Go API for reports and jobs

- `Report(ctx, key, Query)` — the same query as the endpoint. `Query.Links` adds anon→user
  links (stored links win).
- `Facts(fn)` — optional: supply `ServerOnly` events from your own tables at query time,
  so payment numbers match your records. Use Facts or Track for them, never both.
- `Compute(f, events, links, q)` — the pure computation, no database.
- `Sweep(ctx, olderThan)` — delete events received before now-olderThan; schedule it yourself.
- `Migrate()` — create or update `growth_events` and `growth_links`.

Limits: at most 500,000 events per report; props over 1 KB are dropped; strings are cut
to their column width.

## Tests

DB tests need a real MySQL: `GROWTH_TEST_DSN='root:pw@tcp(127.0.0.1:3306)/growth?parseTime=true&loc=UTC' go test ./...`.
Without it they skip locally and fail in CI.
