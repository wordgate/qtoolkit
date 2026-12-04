# growth: data accuracy and joining — design addendum

Extends `2026-12-03-growth-module-design.md`. Same module, same rules (MySQL only, viper only, no backward compatibility, less is more).

## Why

The first version counts people correctly once their events reach the database and carry the right ids. The owner wants the numbers to be as complete and accurate as possible and joinable with the business systems. Losses found:

| # | Where numbers go wrong today | Effect |
|---|---|---|
| L1 | Deploy/restart drops the in-memory queue (≤ 2 s of events) | every deploy loses events |
| L2 | A webhook retried by the payment provider is tracked twice | paid counts and value inflated |
| L3 | Client clocks are wrong (minutes or hours) | steps out of order → conversions missed |
| L4 | UTM is only on the landing URL | later pages and return visits show `direct` |
| L5 | Anon id lives in localStorage of one origin | `www.` and `app.` are two people before login; Safari wipes script storage after 7 days without interaction |
| L6 | The server cannot see the anon id | signup/payment handlers cannot link at the moment the user is known |
| L7 | App → web and email → web lose the user | the web visit is a new anon until the user logs in again |
| L8 | Business attributes (tier, cohort, owner) are not reportable | cannot group by what the business knows |
| L9 | No erasure | linking data to users without a delete path breaks GDPR-type duties |
| L10 | Drops are only logged | nobody knows how much is missing |

Out of scope on purpose: device fingerprinting and IP-based identity (illegal in several regions, error-prone); copying PII (email, phone, IP) into growth tables; account merge (rare; add when a product merges accounts); refund handling (a convention: `refund` event with negative `value`, or Facts — README only).

## Design

### Batch 1 — numbers that are wrong today

**D1. `Close(ctx) error`** writes everything queued and returns; `ctx` bounds both handing the request to the writer and waiting for its ack (returns `ctx.Err()` on timeout — the writer may be inside a slow `writeBatch` or restarting after a panic). The internal test helper `flush()` becomes `Close(context.Background())`. Track after Close still enqueues (Close is a flush, not a shutdown state). The app calls it in its own shutdown path; growth does not install signal handlers, because `signal.Notify` on SIGTERM would disable the default exit for apps that rely on it. README and example show it.

**D2. `EID(kind, key string) string`** returns a deterministic UUID (version 5, SHA-1) of `kind + ":" + key` in the growth namespace `402b9065-a3f8-500f-914c-7baf21ffc1a8` (= uuid5(NAMESPACE_URL, "https://github.com/wordgate/qtoolkit/growth")). Vectors: `EID("paid","order-1001")` = `9d446c97-8365-5b75-944b-3d41c99588dd`; `EID("signup","42")` = `6aa62d51-2f61-54d9-a66e-b63ff1f2a34c`. Server events derived from a business record use it: `Track(ctx, Event{Name: "paid", EID: growth.EID("paid", orderID), ...})`; a retried webhook produces the same eid and is stored once (unique eid already exists). Because EIDs are predictable, ingest accepts only version-4 eids from clients (growth.js and native apps use random v4), so a client can never occupy a server event's v5 eid.

**D3. Clock correction.** The ingest body gets a top-level `sent` (unix ms, the client clock when the batch was sent). When `sent > 0` the server shifts every item: `at = at + (now − sent)`, then clamps as before. growth.js sets `sent` at send time. Network latency adds a small positive bias (≈ RTT/2), accepted. Items without `at` still get `now`.

**D4. Last campaign touch (UTM persistence), kept by the server.** Wire items get explicit `utm_source`, `utm_medium`, `utm_campaign` (native apps send their install campaign here). Per item, the server computes:
- UTM: explicit item field if non-empty, else the value from `path`'s query.
- External ref host: the ref's host unless it equals the request host (port stripped) or lies under `growth.cookie_domain` (equal to the domain without its leading dot, or ending in `.` + it); an internal ref host is stored as `""` — internal navigation is not a source.
- Touch: an item with any UTM or an external ref host starts a new touch `{utm_source, utm_medium, utm_campaign, ref_host}`. An item with neither takes all four from the current touch: the one started earlier in the same batch, else the request's `growth_touch` cookie.
- Cookie `growth_touch`: value `url.Values{s, m, c, r}.Encode()`, same attributes as the anon cookie but `Max-Age` 30 days; written when the batch started a touch that differs from the request's cookie.
- `Sec-GPC: 1`: the touch cookie is neither read nor written.
This is GA's "last non-direct" model. Because the server keeps it in a cookie on `growth.cookie_domain`, a visit landing on `www.` with UTM keeps its campaign on `app.`. growth.js keeps no touch of its own.

**D5. Shared anon id via cookie.**
- Name `growth_anon`, value the anon UUID, `Path=/`, `SameSite=Lax`, `Max-Age` 400 days, not HttpOnly (growth.js reads it), `Secure` when the request is TLS.
- Domain: viper `growth.cookie_domain` (e.g. `.example.com`); empty = host-only. Read with `viper.GetString` on each ingest request (cheap; no lazy-init state needed). This is growth's first config key → `growth/growth_config.yml`, which replaces the first plan's "no config file" ruling.
- growth.js: anon = cookie (if a UUID), else localStorage, else new UUID; it saves the anon to localStorage and never writes the cookie. The server is the only cookie writer, so there is one domain setting (viper) and Safari's 7-day cap on script-written cookies never applies.
- Server: `POST /t` responds with `Set-Cookie` carrying the anon id of the first accepted item, when that id is a UUID and the request had no `growth_anon` cookie or a different one. Guaranteed only when growth is mounted on the same site as the page (same registrable domain); cross-site mounts rely on growth.js's own cookie write. README says so. A server-set cookie is not subject to Safari's 7-day cap on script-written storage when growth is served first-party.
- GPC (`Sec-GPC: 1`): no cookie set, anon dropped (as today).
- Any page can POST to `/t`, so cookies are written only when the request is not `Sec-Fetch-Site: cross-site`, and `growth_anon` is never overwritten once set (a cross-site page cannot plant an id or a campaign).

**D6. `AnonID(c *gin.Context) string`** returns the `growth_anon` cookie value ("" when absent or not a UUID). Server handlers pass it in Track: `Track(ctx, Event{Name: "signup", UserID: uid, AnonID: growth.AnonID(c)})` → linked at once.

### Batch 2 — joining

**D7. Signed handoff token.**
- `Token(userID string, ttl time.Duration) (string, error)`: `payload = base64url(userID) + "." + base36(expiry unix seconds)`; token = `payload + "." + base64url(HMAC-SHA256(secret, payload)[:16])` (base64url without padding). Secret: viper `growth.secret`, at least 32 bytes, else `ErrNoSecret` (from Token; verification just fails). Vectors with secret `0123456789abcdef0123456789abcdef` and expiry 1767225600 (`t85s00`): user `42` → `NDI.t85s00.6t2Ljdluv3wjbegWUY0z2g`; user `user-ä` → `dXNlci3DpA.t85s00.Z-tpjajmvg1tU52PauDjAw`. Internal `tokenFor(userID string, exp time.Time, secret []byte) string` and `verifyToken(tok string, now time.Time, secret []byte) (string, bool)` carry the logic so tests pin vectors.
- Links carry it as query parameter `gt` (app → web, email, SMS).
- growth.js: on load, reads `gt` from the URL, removes it with `history.replaceState`, and keeps it in sessionStorage (`growth_gt`). It is attached as top-level `gt` to every batch until one batch carrying it has been handed to `sendBeacon`/`fetch`, then removed. A page that tracks nothing sends nothing — README: pages reached through token links track at least a `page_view`.
- Server: a valid, unexpired token sets `UserID` on every item of that request where the UserID hook gave "" → the writer links the browser's anon id to that user. Invalid or expired tokens are ignored silently, and so is a token in a batch whose items do not all carry the same non-empty anon id (one token joins one browser). `Sec-GPC: 1` wins over `gt`: no user, no anon, no link.
- The token proves only "this link was issued for user X"; it never authenticates. A forwarded link can at worst attribute the forwardee's browsing to X (documented).

**D8. `Users(fn UsersFunc)` — business attributes at query time.**
- `type UsersFunc func(ctx context.Context, userIDs []string) (map[string]map[string]string, error)`.
- New dimension family `user.<key>` for `group` and `filter` (not for step `Where`, which is per event).
- Report calls fn in chunks of at most 1000 ids (MySQL placeholder limits) and merges the maps, only when `q.Group` or a `q.Filter` key starts with `user.`, with the sorted, de-duplicated user ids from: event `UserID`s, stored link targets, and `q.Links` targets. The result replaces any caller-supplied `q.Users` (`map[userID]map[key]value`), which Compute reads. Compute itself never calls out.
- Compute: the per-person dimension function receives the person key; for `user.<k>` it returns `q.Users[uid][k]` when the key is `u:<uid>`, else "" (→ `unknown`). `validDim` accepts `user.<k>` with non-empty k. The oracle in compute_test.go gets the same rule and a `user.plan` grouping in its random runs.
- A person's `user.<key>` = attribute of their user id; anon-only people and missing keys → `unknown`.
- Without fn, Report returns `ErrNoUsers` when a `user.*` dim is used; the endpoint maps it to 400.

**D9. `Forget(ctx, userID string) (int64, error)`** rejects an empty user id with `ErrNoUserID` (an empty id would match every anonymous row). It first flushes the queue (`Close(ctx)`), then in one transaction:
1. `anons` = anon ids linked to X and to no other user (a shared browser's anonymous events cannot be attributed to X, and a user who links someone else's anon id must not be able to erase it);
2. delete events with `user_id = X`;
3. delete events with `anon_id IN anons AND user_id = ''`;
4. delete links with `user_id = X`.
Returns events deleted. Also removes `(anon, X)` pairs from the writer's in-process `seen` set so a later login re-creates the link. Adds index `idx_growth_anon_id` on `growth_events.anon_id`.

**D10. Drop counters.** Process-local counters since start: `queue_full`, `rate_limited`, `bot`, `invalid` (unknown or ServerOnly name, bad eid, beyond 50 per request, bad body). `GET /funnels` returns them as `"dropped": {...}`. Per process; documented.

**D11. README conventions** (no code): key steps (signup, checkout, paid) recorded on the server with `Track`/`Facts`, client events for soft steps (ad blockers drop 10–30 % of client events); event-time state in `props`, current state via `Users`; refunds as negative `value` or via Facts.

## Wire format after the change

```json
{"sent": 1764720000500, "gt": "<optional token>",
 "events": [{"eid": "...", "name": "...", "anon": "...", "at": 1764720000000, "client": "web",
             "path": "/pricing?x=1", "ref": "https://t.co/x",
             "utm_source": "tw", "utm_medium": "social", "utm_campaign": "launch", "props": {}}]}
```

## Public API added

`Close`, `EID`, `AnonID`, `Token`, `Users` + `UsersFunc`, `Forget`, `Query.Users`, errors `ErrNoSecret`, `ErrNoUsers`, `ErrNoUserID`. Cookies `growth_anon`, `growth_touch`. Config keys `growth.cookie_domain`, `growth.secret`.

## Report charts (owner request, 2026-12-04)

`<growth-funnel>` draws its report with Apache ECharts 6.1.0 ("common" bundle: line, bar, legend, tooltip; Apache-2.0, LICENSE and NOTICE kept in `growth/assets/echarts/`). Ruling: the bundle is embedded and served by `Mount` at `<group>/echarts-6.1.0-common.min.js` (immutable cache), not loaded from a CDN, because public CDNs are unreliable from mainland China and add a third-party request to admin pages. It is loaded only when a `<growth-funnel>` connects; if it fails to load, the element shows the numbers and tables. Tooltips are HTML, so every visitor-controlled string (group keys, step labels) is escaped before it is inserted.
