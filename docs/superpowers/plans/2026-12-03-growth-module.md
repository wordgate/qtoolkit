# growth Module Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Build `github.com/wordgate/qtoolkit/growth`: define funnels in Go, record events (server `Track`, client `POST /t`), compute reports, serve JSON and an embedded `growth.js` (tracker + `<growth-funnel>` chart).

**Architecture:** Package-level registry of funnels; a pure `Compute`; a bounded async writer into MySQL through qtoolkit `db`; Gin handlers mounted by one `Mount`; one embedded JS file.

**Tech Stack:** Go 1.26.0, gin, gorm + qtoolkit/db (MySQL), stdlib; vanilla JS (no build).

**Spec:** `docs/superpowers/specs/2026-12-03-growth-module-design.md`

## Global Constraints

- `go 1.26.0` in growth/go.mod; module added to `go.work`.
- Dependencies: gin, gorm, `github.com/wordgate/qtoolkit/db`, stdlib; testify for tests only.
- MySQL only. Tables `growth_events`, `growth_links`.
- Limits: range ≤ 90 days; ≤ 500,000 events per query; ≤ 50 events per ingest request; props ≤ 1 KB; groups top 50 + `(other)`; default window 7d; client `at` clamped to [now-7d, now] at ingest only.
- All code, comments, docs in English. No backward-compat code, no env-var fallbacks.
- DB tests run against real MySQL (`GROWTH_TEST_DSN`), in docker locally and as a CI service; a missing DSN fails the test in CI (`CI=true`) instead of skipping.

## Review Focus

1. Cross-tenant read: `scope=B` from a request whose Admin hook allows only `A` → 403 (Task 6 test).
2. One oversized/invalid-UTF-8 field in a batch → every row lands, truncated (Task 3 test).
3. Client sends a `ServerOnly` event or a forged `user_id` in the body → event dropped / user ignored (Task 5 test).
4. Range crossing the 500k cap → clear 400 error, nothing loaded (Task 4 test).
5. Duplicate eid resent by a retrying client → stored once (Task 3 test).

---

### Task 1: Module scaffold and registry

**Files:** Create `growth/go.mod`, `growth/registry.go`, `growth/registry_test.go`; modify `go.work`.

**Interfaces — Produces:**
- `type StepDef struct{ Label string; Events []string; Filters []Filter }`, `type Filter struct{ Dim, Value string }` (Value ending `*` = prefix)
- `func Step(label string, events ...string) StepDef`; `func (s StepDef) Where(dim, value string) StepDef`
- `type FunnelDef struct{ Key, Title, Question string; Steps []StepDef; Window time.Duration }`
- `func Funnel(key, title string, steps ...StepDef) *FunnelDef` (registers; panics on duplicate key, empty key, or no steps); `(*FunnelDef).Within(d) *FunnelDef`; `(*FunnelDef).Ask(q string) *FunnelDef`
- `func ServerOnly(events ...string)`; `func Events(events ...string)`
- internal: `funnelByKey(key) (*FunnelDef, bool)`, `funnels() []*FunnelDef`, `eventAllowedFromClient(name) bool`, `resetRegistry()` (tests)

- [ ] Tests: `TestFunnel_RegistersEventsFromSteps` (client may send step events, not unknown), `TestServerOnly_RejectedFromClient`, `TestFunnel_DuplicateKeyPanics`, `TestFunnel_DefaultWindow7d`, `TestStep_WhereAppends`.
- [ ] Run, see fail; implement; pass; commit `feat(growth): funnel registry`.

### Task 2: Compute

**Files:** Create `growth/compute.go`, `growth/compute_test.go`.

**Interfaces — Produces:**
- `type Event struct{ ID uint64; At time.Time; Scope, Name, Client, AnonID, UserID string; Value int64; Path, RefHost, UtmSource, UtmMedium, UtmCampaign, Country, Device, OS, AppVersion string; Props Props; EID string }`; `type Props map[string]any`
- `type Query struct{ From, To time.Time; Scopes []string; Filter map[string]string; Group string; Links map[string]string }`
- `type Result struct{ Steps []StepResult; Daily []Day; Value int64; Groups []Group }` with JSON `steps, daily, value, groups`; `StepResult{Label; Count; RateFromPrev; RateFromFirst; MedianSecFromPrev *int64}`; `Day{Date; Entered; Completed}`; `Group{Key; Steps []int; Value int64}`
- `func Compute(f *FunnelDef, events []Event, links map[string]string, q Query) Result` — `links`: anon_id → user_id.
- `func dimValue(e *Event, dim string) string` (shared with step `Where`)

Algorithm: port k2app `computeFunnel`/`funnelWalk` (per-person stable time sort, candidate entries in `[From,To)`, earliest match ≥ prev step and ≤ entry+window, deepest walk wins, ties → earliest; lower median; UTC daily for every day touched by range; groups sorted by step-1 desc then key; fold beyond 50 into `(other)`, real `(other)` folds too). Changes vs k2app: person = `UserID`, else `links[AnonID]`, else `"a:"+AnonID`; dimension value of a person = first non-empty `dimValue` along reached steps from entry, empty → `unknown`; `source` = utm_source → ref_host → `direct`; `props.<k>` = `fmt.Sprint` of the prop; Filter keeps people whose every filtered dim equals; Value = sum of `Value` of completers' events whose Name is in the last step's events, within [entry, entry+window].

- [ ] Port k2app cases (rename to this vocabulary) as tests: anon-then-login is one person; user id wins over link; landing on step 2 counts both; out-of-order not counted; outside window; window anchored at entry; entry must be in range; returning visitor converts from later entry; deepest entry wins ties earliest; repeat events count once; client filter (`Where("client","web")` never matches server events); path prefix filter; no identity skipped; rates and median (odd/even); groups beyond 50 fold; real `(other)` merges; daily covers every day / unaligned range; empty input JSON shape (`[]` not null); does not mutate input; equal timestamps keep input order.
- [ ] New tests: `TestCompute_DimFirstNonEmptyAlongWalk` (plan on step 2 groups), `TestCompute_FilterEqualsOneGroup`, `TestCompute_ValueOnlyLastStepWithinWindow`, `TestCompute_SourceFallback`.
- [ ] Port the random-fixture oracle (`fnOracle` + shuffle invariance + per-person additivity + groups/daily partition), adapted to the rules above, 3 sample funnels × 40 seeds.
- [ ] Run, fail; implement; pass; commit `feat(growth): pure funnel compute`.

### Task 3: Storage and writer

**Files:** Create `growth/store.go`, `growth/writer.go`, `growth/store_test.go`, `growth/testmain_test.go`.

**Interfaces — Produces:**
- gorm models `eventRow` (table `growth_events`, columns per spec, `props` JSON, indexes `idx_name_at(name,at)`, `received_at`, `user_id`, unique `eid`) and `linkRow` (table `growth_links`, unique `(anon_id,user_id)`).
- `func Migrate() error`
- `func Track(ctx context.Context, e Event) bool` — validates name is registered, fills `At=now` if zero (no clamp), sanitizes, enqueues; false if dropped.
- internal: `enqueue(e Event) bool`, `sanitize(*Event)` (ToValidUTF8 + cut each string to its column width at a rune boundary; props JSON > 1024 bytes → props dropped), `flush()` (tests), writer: queue cap 10,000, batch 100, flush 2s, `INSERT IGNORE` semantics via `clause.Insert{Modifier:"IGNORE"}`, links written when an event has both anon and user (in-process seen-set, cap 10,000).
- `testmain_test.go`: opens `GROWTH_TEST_DSN` via `db.SetConfig`, runs `Migrate`, truncates tables per test; if DSN empty: `t.Skip` locally, `t.Fatal` when `CI=true`.

- [ ] Tests (real MySQL): `TestTrack_WritesRow`, `TestWriter_DuplicateEidStoredOnce`, `TestWriter_OversizedFieldStillLands` (300-char path + invalid UTF-8 in a batch of 3 → 3 rows), `TestWriter_PropsOver1KBDropped`, `TestTrack_LinksAnonAndUser`, `TestTrack_UnknownEventRejected`, `TestTrack_BackfillAtNotClamped`.
- [ ] Start MySQL: `docker run -d --name growth-mysql -e MYSQL_ROOT_PASSWORD=pw -e MYSQL_DATABASE=growth -p 33306:3306 mysql:8.4`; DSN `root:pw@tcp(127.0.0.1:33306)/growth?parseTime=true&charset=utf8mb4&loc=UTC`.
- [ ] Run, fail; implement; pass; commit `feat(growth): MySQL storage and async writer`.

### Task 4: Load and Report

**Files:** Create `growth/report.go`, `growth/report_test.go`.

**Interfaces — Produces:**
- `type FactsFunc func(ctx context.Context, scopes []string, from, to time.Time, names []string) ([]Event, error)`; `func Facts(fn FactsFunc)`
- `func Report(ctx context.Context, key string, q Query) (Result, error)`; errors `ErrNotFound`, `ErrRangeTooLarge`, `ErrBadRange`
- `func parseRange(from, to string, now time.Time) (time.Time, time.Time, error)` — k2app semantics: YYYY-MM-DD UTC, `to` inclusive, defaults last 30 days, ≤ 90 days.

Load: events with name in funnel events over `[From, To+Window)` and scope in `Scopes` (empty = no scope filter); count first, fail over 500k (package var for tests); stream with the same cap. Facts func (if set) supplies the funnel's `ServerOnly` events. Links: stored links for the loaded anon ids (earliest `created_at` wins), then `q.Links` fill only anon ids without a stored link.

- [ ] Tests (MySQL): `TestReport_EndToEnd` (Track → flush → Report counts), `TestReport_ScopeFilter`, `TestReport_FactsFuncSuppliesServerEvents`, `TestReport_QueryLinksDoNotOverrideStored`, `TestReport_TooManyEvents` (cap set to 3), `TestParseRange_*` (default 30d, only-from, >90d rejected, from>to rejected).
- [ ] Run, fail; implement; pass; commit `feat(growth): report loading`.

### Task 5: Ingest endpoint

**Files:** Create `growth/ingest.go`, `growth/ingest_test.go`, `growth/mount.go`.

**Interfaces — Produces:**
- `type Hooks struct{ Scope func(*gin.Context) string; UserID func(*gin.Context) string; Admin func(*gin.Context) ([]string, bool); Enrich func(*gin.Context, *Event) }` (Enrich optional: country, app_version)
- `func Mount(g *gin.RouterGroup, h Hooks)` — routes `POST /t`, `GET /funnels`, `GET /funnels/:key`, `GET /growth.js`
- Wire item: `{"eid","name","anon","at","client","path","ref","props"}`; body read as JSON whatever the Content-Type, capped at 64 KB.

Rules: always 204; drop items with unknown/ServerOnly names, missing or non-UUID eid, >50 items (rest ignored); bot UA (`bot|crawler|spider|headless|preview|monitor`, empty UA) drops all; `Sec-GPC: 1` → anon and user cleared; device/os from UA; UTM from `path`'s query, stored path without query; `ref` → host only; per-IP 120/min, global 6000/min.

- [ ] Tests (httptest + MySQL): `TestIngest_StoresEvent`, `TestIngest_ServerOnlyDropped`, `TestIngest_BodyUserIDIgnored`, `TestIngest_GPCStripsIdentity`, `TestIngest_BotDropped`, `TestIngest_TextPlainBody`, `TestIngest_UTMFromPath`, `TestIngest_RateLimited`, `TestIngest_AtClamped`.
- [ ] Run, fail; implement; pass; commit `feat(growth): ingest endpoint`.

### Task 6: Report endpoints

**Files:** Create `growth/handlers.go`, `growth/handlers_test.go`.

`GET /funnels` → `{"funnels":[{key,title,question,windowHours,steps:[{label,events,where}]}],"dims":[...]}`. `GET /funnels/:key?from&to&scope&filter=dim:v,dim:v&group=` → Result JSON. Admin false → 403; scope outside allowed → 403; no scope → all allowed scopes; ErrBadRange/ErrRangeTooLarge → 400 with message; unknown key → 404.

- [ ] Tests: `TestHandlers_ListFunnels`, `TestHandlers_Report`, `TestHandlers_ForbiddenScope`, `TestHandlers_AdminDenied`, `TestHandlers_BadRange`.
- [ ] Run, fail; implement; pass; commit `feat(growth): report endpoints`.

### Task 7: growth.js

**Files:** Create `growth/growth.js` (embedded with `//go:embed`), `growth/js_test.go`; served by `GET /growth.js` with `Content-Type: application/javascript`, `Cache-Control: public, max-age=300`.

Tracker: `growth.track(name, props)`; `growth.optOut()` / `growth.optIn()` set/clear `localStorage.growth_optout`, and while it is set track() is a no-op and the queue is cleared; anon id `localStorage.growth_anon` (fallback in-memory); eid `crypto.randomUUID()`; `client:"web"`, `path` = `location.pathname+location.search`, `ref` = `document.referrer`; queue flushed after 1s or 20 events with `fetch(url,{method:'POST',body,keepalive:true,credentials:'include'})` and on `pagehide` with `navigator.sendBeacon`; body is a JSON string (text/plain). Endpoint derived from the script's own `src`.
Chart: `customElements.define('growth-funnel', ...)` observing `funnel from to scope filter group`; fetches report with `credentials:'include'` and `growth.headers`; renders step bars (label, count, % of first, % of previous, median time), a daily entered/completed strip, and a group table; errors shown inline.

- [ ] Go test `TestMount_ServesJS` (status, content type, contains `growth-funnel`).
- [ ] Real run: a small `growth/example/main.go` (build tag `example`) mounting growth with sample funnels against docker MySQL; open in Chrome via chrome MCP, click through tracking, confirm rows land and `<growth-funnel>` renders counts; screenshot.
- [ ] Commit `feat(growth): growth.js tracker and funnel element`.

### Task 8: Sweep, docs, CI

**Files:** Create `growth/sweep.go`, `growth/README.md`; modify `.github/workflows/ci.yml` (MySQL 8.4 service, `GROWTH_TEST_DSN`), `CLAUDE.md` (module list + table row).

- `func Sweep(ctx context.Context, olderThan time.Duration) (int64, error)` — delete by `received_at`, batches of 50,000.
- [ ] Test `TestSweep_DeletesOldOnly`; run, fail; implement; pass.
- [ ] README: the NextPay checkout example from the spec end to end (< 30 lines), the wire format for native apps, hooks, Facts, Sweep.
- [ ] `cd growth && go vet ./... && go test ./...` all pass; commit `feat(growth): sweep, docs, CI`.
