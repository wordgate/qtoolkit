# growth accuracy and joining — Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Close the accuracy gaps L1–L10 of the growth module: flush on shutdown, idempotent server events, clock correction, persistent campaign touch, shared anon cookie, signed handoff token, business attributes at query time, erasure, drop counters.

**Architecture:** Same module `growth/`. Server work is split by file so tasks never edit the same code at once; tasks run strictly in order in one worktree. growth.js changes are one task, verified in a real browser by the controller.

**Tech Stack:** Go 1.26, gin v1.12.0, GORM + MySQL via qtoolkit/db, viper, testify, vanilla JS.

**Spec:** `docs/superpowers/specs/2026-12-03-growth-accuracy-design.md` (addendum to `2026-12-03-growth-module-design.md`).

## Global Constraints

- `go.mod` stays `go 1.26.0`; no new dependencies (UUIDv5, HMAC, base64, base36 all from the standard library).
- Config only through viper: `growth.cookie_domain`, `growth.secret`. No environment variables in code.
- No backward compatibility: change APIs in place, no deprecated aliases.
- All file content in English. Commits: conventional style, no AI attribution, no Co-Authored-By.
- Tests that touch MySQL use `useDB(t)` (skips locally without `GROWTH_TEST_DSN`, fails in CI).
- **How to run tests** (local heavy go test is blocked by a hook): call `mcp__labtest__test_run(path="/Users/david/projects/wordgate/qtoolkit", suites="growth", args="-run '<regex>'", wait_s=50)`; if still running, `mcp__labtest__test_wait(job=<id>)`; read failures with `mcp__labtest__test_logs(job=<id>)`. Load the schemas first with ToolSearch `select:mcp__labtest__test_run,mcp__labtest__test_wait,mcp__labtest__test_logs`. The suite runs `go vet` and fails on any SKIP. The working tree is uploaded as is — no commit needed before a run.
- Light local checks are allowed: `cd growth && LOCAL_OK=1 GOTOOLCHAIN=go1.26.10 GOWORK=off go vet ./... && LOCAL_OK=1 GOTOOLCHAIN=go1.26.10 GOWORK=off go vet -tags example ./example`.

## Review Focus

1. Shared browser: anon A linked to users 7 and 9; `Forget("7")` must keep 9's identified events → Task 5 `TestForget_SharedBrowserKeepsOtherUser`.
2. `Sec-GPC: 1` together with a valid `gt` must store no user, no anon, no link → Task 3 `TestIngest_TokenIgnoredUnderGPC`.
3. Garbage `sent` (e.g. `1`, i.e. 1970) must not push events outside [now−7d, now] → Task 2 `TestIngest_SentGarbageStillClamped`.
4. `UsersFunc` returning an error must fail the report (500 at the endpoint), not silently group everything as `unknown` → Task 4 `TestReport_UsersFuncError`.
5. A request whose `growth_anon` cookie already equals the anon must not get a new `Set-Cookie` (no header churn), and a non-UUID anon must never be written into a cookie → Task 2 `TestIngest_NoCookieWhenSame`, `TestIngest_NoCookieForNonUUIDAnon`.

---

### Task 1: Close and EID (writer.go, eid.go)

**Files:**
- Modify: `growth/writer.go` (replace `flush()` with `Close`)
- Create: `growth/eid.go`, `growth/eid_test.go`
- Modify: `growth/store_test.go` (test helper `flush`, new tests)

**Interfaces:**
- Produces: `func Close(ctx context.Context) error`; `func EID(kind, key string) string`; test helper `flush()` in `store_test.go` = `require`-free `_ = Close(context.Background())`.

- [ ] **Step 1: Write the failing tests**

`eid_test.go` (no DB):
```go
func TestEID_Vectors(t *testing.T) {
	assert.Equal(t, "9d446c97-8365-5b75-944b-3d41c99588dd", EID("paid", "order-1001"))
	assert.Equal(t, "b9247dcd-4457-561e-baa3-f5b3076e3f3d", EID("paid", "order-1002"))
	assert.Equal(t, "6aa62d51-2f61-54d9-a66e-b63ff1f2a34c", EID("signup", "42"))
	assert.Regexp(t, uuidRE, EID("x", ""))
}
```
`store_test.go`:
```go
func TestClose_WritesQueued(t *testing.T) {
	useDB(t); resetRegistry(); Events("page_view")
	for i := 0; i < 3; i++ { require.True(t, Track(context.Background(), Event{Name: "page_view", AnonID: "a"})) }
	require.NoError(t, Close(context.Background()))
	var n int64
	require.NoError(t, db.Get().Model(&eventRow{}).Count(&n).Error)
	assert.EqualValues(t, 3, n)
}

func TestClose_CanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background()); cancel()
	assert.ErrorIs(t, Close(ctx), context.Canceled)
}

func TestTrack_EIDMakesRetriesIdempotent(t *testing.T) {
	useDB(t); resetRegistry(); Events("paid")
	e := Event{Name: "paid", EID: EID("paid", "order-1"), UserID: "7", Value: 990}
	Track(context.Background(), e); Track(context.Background(), e)
	assert.Len(t, storedEvents(t), 1)
}
```
Move `flush` into `store_test.go`: `func flush() { _ = Close(context.Background()) }`.

- [ ] **Step 2: Run, expect FAIL** — `args="-run 'TestEID_|TestClose_|TestTrack_EID'"` → build failure: `undefined: EID`, `undefined: Close`.

- [ ] **Step 3: Implement**
- `eid.go`: namespace `var eidNS = [16]byte{0x40,0x2b,0x90,0x65,0xa3,0xf8,0x50,0x0f,0x91,0x4c,0x7b,0xaf,0x21,0xff,0xc1,0xa8}`; `EID` = RFC 4122 v5: `sha1(ns || kind+":"+key)[:16]`, set `b[6] = b[6]&0x0f | 0x50`, `b[8] = b[8]&0x3f | 0x80`, format `%x-%x-%x-%x-%x` over `b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]`. Doc comment: deterministic eid for server events derived from a business record, so retries are stored once.
- `writer.go`: delete `flush()`. `Close(ctx)`: return `ctx.Err()` if already done; `startOnce.Do(func(){ go run() })`; `ack := make(chan struct{})`; `select { case flushReq <- ack: case <-ctx.Done(): return ctx.Err() }`; `select { case <-ack: return nil; case <-ctx.Done(): return ctx.Err() }`. Doc comment: writes everything queued; call from the app's shutdown path; Track still works afterwards.

- [ ] **Step 4: Run, expect PASS** — same args → PASS. Then the full suite `args=""` → PASS (every former `flush()` caller now uses the test helper).

- [ ] **Step 5: Commit** — `git add growth/eid.go growth/eid_test.go growth/writer.go growth/store_test.go && git commit -m "feat(growth): Close flushes the queue; EID makes server events idempotent"`

---

### Task 2: Ingest wire — clock correction, explicit UTM, anon cookie, AnonID (ingest.go, cookie.go)

**Files:**
- Modify: `growth/ingest.go`
- Create: `growth/cookie.go`, `growth/growth_config.yml`
- Modify: `growth/ingest_test.go`

**Interfaces:**
- Consumes: `uuidRE` (ingest.go).
- Produces: request body type `ingestBody{Sent int64 "sent"; GT string "gt"; Events []wireEvent "events"}` (GT used in Task 3); `wireEvent` gains `UtmSource "utm_source"`, `UtmMedium "utm_medium"`, `UtmCampaign "utm_campaign"`; `const anonCookie = "growth_anon"`; `func AnonID(c *gin.Context) string`; `func setAnonCookie(c *gin.Context, anon string)`; test helper `postW(r, body, header...) *httptest.ResponseRecorder` (make `post` call it).

- [ ] **Step 1: Write the failing tests** (in `ingest_test.go`; `uuidA := "11111111-1111-4111-8111-111111111111"`)
```go
func TestIngest_SentCorrectsClock(t *testing.T) {
	r := useIngest(t, Hooks{}); Events("page_view")
	now := time.Now()
	skew := time.Hour // client clock one hour fast
	b := fmt.Sprintf(`{"sent":%d,"events":[%s]}`, now.Add(skew).UnixMilli(),
		item("page_view", fmt.Sprintf(`"at":%d`, now.Add(skew-10*time.Minute).UnixMilli())))
	post(r, b)
	rows := storedEvents(t); require.Len(t, rows, 1)
	assert.WithinDuration(t, now.Add(-10*time.Minute), rows[0].At, 5*time.Second)
}

func TestIngest_SentGarbageStillClamped(t *testing.T) {
	r := useIngest(t, Hooks{}); Events("page_view")
	now := time.Now()
	post(r, fmt.Sprintf(`{"sent":1,"events":[%s]}`, item("page_view", fmt.Sprintf(`"at":%d`, now.Add(-time.Hour).UnixMilli()))))
	rows := storedEvents(t); require.Len(t, rows, 1)
	assert.WithinDuration(t, now, rows[0].At, 5*time.Second) // shifted into the future, clamped to now
}

func TestIngest_ExplicitUTMWins(t *testing.T) {
	r := useIngest(t, Hooks{}); Events("page_view")
	post(r, body(item("page_view", `"path":"/p?utm_source=path&utm_medium=pm"`, `"utm_source":"touch"`, `"utm_campaign":"c1"`)))
	rows := storedEvents(t); require.Len(t, rows, 1)
	assert.Equal(t, "touch", rows[0].UtmSource)
	assert.Equal(t, "pm", rows[0].UtmMedium)
	assert.Equal(t, "c1", rows[0].UtmCampaign)
	assert.Equal(t, "/p", rows[0].Path)
}

func TestIngest_SetsAnonCookie(t *testing.T) {
	viper.Set("growth.cookie_domain", ".example.com"); t.Cleanup(func() { viper.Set("growth.cookie_domain", "") })
	r := useIngest(t, Hooks{}); Events("page_view")
	w := postW(r, body(fmt.Sprintf(`{"eid":%q,"name":"page_view","anon":%q,"client":"web"}`, eid(), uuidA)))
	c, err := http.ParseSetCookie(w.Header().Get("Set-Cookie")); require.NoError(t, err)
	assert.Equal(t, "growth_anon", c.Name); assert.Equal(t, uuidA, c.Value)
	assert.Equal(t, "example.com", c.Domain); assert.Equal(t, "/", c.Path)
	assert.Equal(t, 400*24*3600, c.MaxAge); assert.Equal(t, http.SameSiteLaxMode, c.SameSite)
	assert.False(t, c.HttpOnly)
}

func TestIngest_NoCookieWhenSame(t *testing.T) { /* same request plus header "Cookie","growth_anon="+uuidA → Set-Cookie header empty */ }
func TestIngest_NoCookieForNonUUIDAnon(t *testing.T) { /* item(...) uses anon "anon1" → Set-Cookie empty; the event is still stored */ }
func TestIngest_NoCookieUnderGPC(t *testing.T) { /* uuid anon, header "Sec-GPC","1" → Set-Cookie empty, stored AnonID "" */ }

func TestAnonID(t *testing.T) {
	for cookie, want := range map[string]string{"growth_anon=" + uuidA: uuidA, "growth_anon=nope": "", "": ""} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
		if cookie != "" { c.Request.Header.Set("Cookie", cookie) }
		assert.Equal(t, want, AnonID(c), cookie)
	}
}
```
Write the three stub-commented tests out in full in the same style.

- [ ] **Step 2: Run, expect FAIL** — `args="-run 'TestIngest_|TestAnonID'"` → build failure (`postW`, `AnonID` undefined); after adding only `postW`, the new assertions fail.

- [ ] **Step 3: Implement**
- Decode into `ingestBody`. After computing `now`: `shift := time.Duration(0); if body.Sent > 0 { shift = now.Sub(time.UnixMilli(body.Sent)) }`; for an item with `At != 0` use `clampAt(time.UnixMilli(w.At).Add(shift).UnixMilli(), now)`; `At == 0` stays `now`.
- UTM per field: explicit item field if non-empty, else the query value from `path`.
- `cookie.go`: `AnonID` returns the cookie value when it matches `uuidRE`, else `""`. `setAnonCookie` uses `http.SetCookie(c.Writer, &http.Cookie{Name: anonCookie, Value: anon, Path: "/", Domain: viper.GetString("growth.cookie_domain"), MaxAge: 400*24*3600, SameSite: http.SameSiteLaxMode, Secure: c.Request.TLS != nil})`.
- In `ingest`, after the rate limiter: when not GPC, `first := valid[0].Anon`; if `uuidRE.MatchString(first) && AnonID(c) != first` call `setAnonCookie`. Headers must be written before `c.Status(204)` runs (it is deferred, so this holds).
- `growth_config.yml`: template with `growth:` → `cookie_domain: ""` (comment: e.g. ".example.com" shares the anon id across subdomains; empty = this host only) and `secret: "YOUR_GROWTH_SECRET_AT_LEAST_32_BYTES"` (comment: signs handoff tokens, Task 3), plus the standard security note.

- [ ] **Step 4: Run, expect PASS** — same args, then full suite `args=""` → PASS.

- [ ] **Step 5: Commit** — `feat(growth): clock correction, explicit UTM, shared anon cookie`

---

### Task 3: Signed handoff token (token.go, ingest.go)

**Files:**
- Create: `growth/token.go`, `growth/token_test.go`
- Modify: `growth/ingest.go`, `growth/ingest_test.go`

**Interfaces:**
- Consumes: `ingestBody.GT` (Task 2).
- Produces: `var ErrNoSecret`; `func Token(userID string, ttl time.Duration) (string, error)`; internal `tokenFor(userID string, exp time.Time, secret []byte) string`, `verifyToken(tok string, now time.Time, secret []byte) (string, bool)`; `const minSecret = 32`.

- [ ] **Step 1: Write the failing tests**

`token_test.go`:
```go
var testSecret = []byte("0123456789abcdef0123456789abcdef")
var testExp = time.Unix(1767225600, 0)

func TestToken_Vectors(t *testing.T) {
	assert.Equal(t, "NDI.t85s00.6t2Ljdluv3wjbegWUY0z2g", tokenFor("42", testExp, testSecret))
	assert.Equal(t, "dXNlci3DpA.t85s00.Z-tpjajmvg1tU52PauDjAw", tokenFor("user-ä", testExp, testSecret))
}

func TestVerifyToken(t *testing.T) {
	tok := tokenFor("42", testExp, testSecret)
	uid, ok := verifyToken(tok, testExp.Add(-time.Second), testSecret)
	assert.True(t, ok); assert.Equal(t, "42", uid)
	for name, c := range map[string]struct{ tok string; now time.Time; secret []byte }{
		"expired":     {tok, testExp, testSecret},
		"wrongSecret": {tok, testExp.Add(-time.Second), []byte("ffffffffffffffffffffffffffffffff")},
		"otherUser":   {"Nw.t85s00.6t2Ljdluv3wjbegWUY0z2g", testExp.Add(-time.Second), testSecret},
		"badMac":      {"NDI.t85s00.AAAAAAAAAAAAAAAAAAAAAA", testExp.Add(-time.Second), testSecret},
		"twoParts":    {"NDI.t85s00", testExp.Add(-time.Second), testSecret},
		"badBase36":   {"NDI.!!.6t2Ljdluv3wjbegWUY0z2g", testExp.Add(-time.Second), testSecret},
		"emptyUser":   {tokenFor("", testExp, testSecret), testExp.Add(-time.Second), testSecret},
		"empty":       {"", testExp.Add(-time.Second), testSecret},
	} {
		_, ok := verifyToken(c.tok, c.now, c.secret)
		assert.False(t, ok, name)
	}
}

func TestToken_Secret(t *testing.T) {
	t.Cleanup(func() { viper.Set("growth.secret", "") })
	viper.Set("growth.secret", "short")
	_, err := Token("42", time.Hour); assert.ErrorIs(t, err, ErrNoSecret)
	viper.Set("growth.secret", string(testSecret))
	tok, err := Token("42", time.Hour); require.NoError(t, err)
	uid, ok := verifyToken(tok, time.Now(), testSecret); assert.True(t, ok); assert.Equal(t, "42", uid)
}
```
`ingest_test.go` (DB; set `viper.Set("growth.secret", string(testSecret))` with cleanup; `tok, _ := Token("42", time.Hour)`; body `fmt.Sprintf(`{"gt":%q,"events":[%s]}`, tok, uuidItem)` where `uuidItem` has anon `uuidA`):
- `TestIngest_TokenLinksAnon`: `Hooks{}` → stored row `UserID == "42"`, one `linkRow{AnonID: uuidA, UserID: "42"}`.
- `TestIngest_HookUserWinsOverToken`: `Hooks{UserID: func(*gin.Context) string { return "7" }}` → row user `"7"`, link `(uuidA, "7")` only.
- `TestIngest_InvalidTokenIgnored`: `gt` = `"NDI.t85s00.AAAAAAAAAAAAAAAAAAAAAA"` → row user `""`, no link.
- `TestIngest_TokenIgnoredUnderGPC`: valid token + header `Sec-GPC: 1` → row user `""`, anon `""`, no link.

- [ ] **Step 2: Run, expect FAIL** — `args="-run 'TestToken_|TestVerifyToken|TestIngest_Token|TestIngest_HookUser|TestIngest_InvalidToken'"` → `undefined: tokenFor` etc.

- [ ] **Step 3: Implement**
- `token.go`: encoding `base64.RawURLEncoding`; expiry `strconv.FormatInt(exp.Unix(), 36)`; MAC `hmac.New(sha256.New, secret)` over the payload string, first 16 bytes. `verifyToken`: exactly 3 parts; compare MAC with `hmac.Equal`; decode user (non-empty) and expiry (`strconv.ParseInt(s, 36, 64)`); valid only when `now.Before(time.Unix(exp, 0))`. `Token` reads `viper.GetString("growth.secret")`, `len < minSecret` → `ErrNoSecret`. Doc comment: the token says "this link was issued for user X"; it never authenticates.
- `ingest.go`: when not GPC and the hook gave `user == ""` and `body.GT != ""` and the secret has `>= minSecret` bytes, `if uid, ok := verifyToken(body.GT, now, secret); ok { user = uid }`.

- [ ] **Step 4: Run, expect PASS** — same args, then full suite → PASS.

- [ ] **Step 5: Commit** — `feat(growth): signed handoff token links a browser to a user`

---

### Task 4: Business attributes — `user.<key>` dimensions (compute.go, report.go, handlers.go)

**Files:**
- Modify: `growth/compute.go`, `growth/report.go`, `growth/handlers.go`
- Modify: `growth/compute_test.go`, `growth/report_test.go`, `growth/handlers_test.go`

**Interfaces:**
- Produces: `Query.Users map[string]map[string]string` (user id → key → value); `type UsersFunc func(ctx context.Context, userIDs []string) (map[string]map[string]string, error)`; `func Users(fn UsersFunc)`; `var ErrNoUsers`; `personDim(dim, key string, mine []*Event, reached []int, users map[string]map[string]string) string`.

- [ ] **Step 1: Write the failing tests**

`compute_test.go`, pure:
```go
func TestCompute_UserDims(t *testing.T) {
	f := &FunnelDef{Key: "k", Steps: []StepDef{{Label: "a", Events: []string{"a"}}, {Label: "b", Events: []string{"b"}}}, Window: time.Hour}
	ev := []Event{
		{Name: "a", UserID: "1", At: t0}, {Name: "b", UserID: "1", At: t0.Add(time.Minute)},
		{Name: "a", AnonID: "x", At: t0},                       // linked to user 2
		{Name: "a", AnonID: "y", At: t0},                       // anon only
		{Name: "a", UserID: "3", At: t0},                       // user without attributes
	}
	q := Query{From: t0, To: t0.Add(time.Hour), Group: "user.plan",
		Users: map[string]map[string]string{"1": {"plan": "pro"}, "2": {"plan": "free"}}}
	r := Compute(f, ev, map[string]string{"x": "2"}, q)
	got := map[string][]int{}
	for _, g := range r.Groups { got[g.Key] = g.Steps }
	assert.Equal(t, map[string][]int{"pro": {1, 1}, "free": {1, 0}, "unknown": {2, 0}}, got)
	q.Group, q.Filter = "", map[string]string{"user.plan": "pro"}
	assert.Equal(t, []int{1, 1}, counts(Compute(f, ev, map[string]string{"x": "2"}, q)))
}
```
Oracle: add `users map[string]map[string]string` to `fixture`; in `genFixture`, after the event loop (so existing fixtures keep their events), for each person `i` with a user id set `fx.users[fmt.Sprint(1000+i)] = map[string]string{"plan": pick("", "gold", "silver")}` — keys are bare user ids, as in `fx.links` values. `oracle` gets `who` into `keyOf(dim, who, walk)`: for `user.<k>` return `q.Users[strings.TrimPrefix(who, "u:")][k]` when `who` starts with `u:` and the value is non-empty, else `"unknown"`. `TestComputeOracle_RandomFixtures` sets `q.Users = c.fx.users`, adds `"user.plan"` to the group list and one more filter run with `{"user.plan": "gold"}`; `TestComputeProperty_ShuffleInvariant` adds `"user.plan"` with `Users: fx.users`.

`report_test.go` (DB): a funnel with steps `a`→`b`; stored events: user `7` does `a`; anon `p` does `a` together with an event `a` carrying anon `p` and user `8` (creates the stored link); anon `q` does `a` (query link `q`→`9`).
- `TestReport_UsersFunc`: `Users(fn)` where fn records its argument and returns `{"7": {"tier": "t1"}, "8": {"tier": "t2"}}`; `Report(ctx, key, Query{..., Group: "user.tier", Links: map[string]string{"q": "9"}, Users: map[string]map[string]string{"7": {"tier": "ignored"}}})` → fn called once with `[]string{"7", "8", "9"}`; groups `t1:1, t2:1, unknown:1`. A second Report with `Group: "source"` → fn not called again.
- `TestReport_NoUsersFunc`: no fn, `Group: "user.tier"` → `ErrNoUsers`; `Filter: {"user.tier": "t1"}` → `ErrNoUsers`.
- `TestReport_UsersFuncError`: fn returns `errors.New("boom")` → error wraps it (`assert.ErrorContains(t, err, "boom")`), and it is not `ErrNoUsers`.
Every Report test using `Users` adds `t.Cleanup(func() { Users(nil) })`.

`handlers_test.go`: `GET /growth/funnels/<key>?group=user.tier` without fn → 400; with `filter=user.tier:t1` → 400; `group=user.` (empty key) → 400 "unknown group dimension".

- [ ] **Step 2: Run, expect FAIL** — `args="-run 'TestCompute|TestReport_|TestGetReport|TestHandlers'"` → build errors (`Query.Users`, `Users`, `ErrNoUsers` undefined).

- [ ] **Step 3: Implement**
- `validDim`: `user.<k>` with `k != ""` is valid.
- `personDim(dim, key, mine, reached, users)`: if `k, ok := strings.CutPrefix(dim, "user."); ok` → `uid, isUser := strings.CutPrefix(key, "u:")`; return `users[uid][k]` when `isUser` and non-empty, else `groupUnknown`. Otherwise unchanged. Both call sites in `Compute` pass `key, q.Users`.
- `report.go`: `usersMu sync.RWMutex`, `usersFn UsersFunc`, `Users(fn)` setter (doc: attributes from the app's own tables, looked up at query time for `user.<key>` group and filter; never copied into growth tables). In `Report`, after the funnel and range checks: `need := strings.HasPrefix(q.Group, "user.") || any filter key with that prefix`; `need && fn == nil` → `ErrNoUsers`. After links are built, when `need`: collect ids from every event's `UserID`, every value of `links` (stored + query), sort + `slices.Compact`, drop `""`; `users, err := fn(ctx, ids)`; error → `fmt.Errorf("growth: users: %w", err)`; `q.Users = users`.
- `handlers.go`: `errors.Is(err, ErrNoUsers)` → 400 with the error text.

- [ ] **Step 4: Run, expect PASS** — same args, then full suite → PASS.

- [ ] **Step 5: Commit** — `feat(growth): user.<key> dimensions from the app's own user attributes`

---

### Task 5: Forget (forget.go, store.go)

**Files:**
- Create: `growth/forget.go`, `growth/forget_test.go`
- Modify: `growth/store.go` (index on `anon_id`)

**Interfaces:**
- Consumes: `Close(ctx)` (Task 1), `seenMu`/`seen` (writer.go).
- Produces: `func Forget(ctx context.Context, userID string) (int64, error)`.

- [ ] **Step 1: Write the failing tests** (`forget_test.go`, DB; `resetRegistry(); Events("e")`; `bg := context.Background()`)
```go
func TestForget_SharedBrowserKeepsOtherUser(t *testing.T) {
	useDB(t); resetRegistry(); Events("e")
	for _, e := range []Event{
		{Name: "e", AnonID: "A"}, {Name: "e", AnonID: "A"},      // anonymous, browser A
		{Name: "e", AnonID: "A", UserID: "7"},                   // links A→7
		{Name: "e", AnonID: "A", UserID: "9"},                   // links A→9 (shared browser)
		{Name: "e", UserID: "9"}, {Name: "e", AnonID: "B"},
	} { Track(bg, e) }
	n, err := Forget(bg, "7"); require.NoError(t, err)
	assert.EqualValues(t, 3, n)
	var left []eventRow; require.NoError(t, db.Get().Order("id").Find(&left).Error)
	got := [][2]string{}; for _, r := range left { got = append(got, [2]string{r.AnonID, r.UserID}) }
	assert.Equal(t, [][2]string{{"A", "9"}, {"", "9"}, {"B", ""}}, got)
	var links []linkRow; require.NoError(t, db.Get().Find(&links).Error)
	require.Len(t, links, 1); assert.Equal(t, "9", links[0].UserID)
}

func TestForget_FlushesQueueFirst(t *testing.T) {
	useDB(t); resetRegistry(); Events("e")
	Track(bg, Event{Name: "e", UserID: "7"}) // still queued
	n, err := Forget(bg, "7"); require.NoError(t, err)
	assert.EqualValues(t, 1, n); assert.Empty(t, storedEvents(t))
}

func TestForget_RelinkAfterForget(t *testing.T) {
	useDB(t); resetRegistry(); Events("e")
	Track(bg, Event{Name: "e", AnonID: "A", UserID: "7"}); flush()
	_, err := Forget(bg, "7"); require.NoError(t, err)
	Track(bg, Event{Name: "e", AnonID: "A", UserID: "7"}); flush()
	var links []linkRow; require.NoError(t, db.Get().Find(&links).Error)
	assert.Len(t, links, 1)
}
```

- [ ] **Step 2: Run, expect FAIL** — `args="-run TestForget_"` → `undefined: Forget`.

- [ ] **Step 3: Implement**
- `store.go`: `AnonID` tag gains `;index:idx_growth_anon_id`.
- `forget.go`: `Close(ctx)` first (return its error); `db.Get()` nil → `fmt.Errorf("growth: database unavailable: %w", db.GetError())`; `g.WithContext(ctx).Transaction(...)` doing the spec's four statements in order (`Pluck("anon_id")` from `linkRow` where `user_id = ?`; delete `eventRow` where `user_id = ?`; if anons non-empty delete `eventRow` where `anon_id IN ? AND user_id = ''`; delete `linkRow` where `user_id = ?`), summing `RowsAffected` of the two event deletes. After commit: under `seenMu`, delete every key whose second element equals `userID`. Doc comment: erases a user's events, the anonymous events of browsers linked to them, and their links; events another user made on a shared browser stay.

- [ ] **Step 4: Run, expect PASS** — same args, then full suite → PASS.

- [ ] **Step 5: Commit** — `feat(growth): Forget erases a user's data`

---

### Task 6: Drop counters (counters.go, ingest.go, writer.go, handlers.go)

**Files:**
- Create: `growth/counters.go`
- Modify: `growth/ingest.go`, `growth/writer.go`, `growth/handlers.go`, `growth/ingest_test.go`, `growth/handlers_test.go`

**Interfaces:**
- Produces: `var dropQueueFull, dropRateLimited, dropBot, dropInvalid atomic.Int64` (rename writer.go's `dropped` to `dropQueueFull`); `func droppedCounts() map[string]int64` with keys `queue_full`, `rate_limited`, `bot`, `invalid`; test helper `resetCounters()` in counters.go.
- Unit: events. Body decoding moves before the UA check so a bot request counts its items; an undecodable body counts 1 invalid.

- [ ] **Step 1: Write the failing tests**

`ingest_test.go`:
```go
func TestIngest_DropCounters(t *testing.T) {
	r := useIngest(t, Hooks{}); Events("page_view"); resetCounters()
	post(r, body(item("page_view"), item("page_view")), "User-Agent", "Googlebot/2.1")
	post(r, "{not json")
	post(r, body(item("nope"), `{"eid":"bad","name":"page_view","anon":"a","client":"web"}`))
	many := make([]string, 51); for i := range many { many[i] = item("page_view") }
	post(r, body(many...))                                  // 50 accepted, 1 beyond the cap
	post(r, body(many[:50]...)); post(r, body(many[:30]...)) // eids reused: still counted by the limiter
	assert.Equal(t, map[string]int64{"queue_full": 0, "rate_limited": 10, "bot": 2, "invalid": 4}, droppedCounts())
}
```
(130 valid events from one IP against a limit of 120 → 10 rate-limited; invalid = 1 bad body + 2 bad items + 1 over the cap.)

`handlers_test.go`: `GET /growth/funnels` with an Admin hook → JSON has `"dropped"` with the four keys (numbers).

- [ ] **Step 2: Run, expect FAIL** — `args="-run 'TestIngest_DropCounters|TestListFunnels'"` → `undefined: resetCounters`.

- [ ] **Step 3: Implement** — counters in `counters.go`; increments at each drop point in `ingest` (bot/empty UA: `len(events)` after decoding; bad JSON: 1; invalid item; items beyond `maxPerRequest`; `len(valid) - accepted` for the limiter) and in `enqueue` (queue full). `listFunnels` adds `"dropped": droppedCounts()`. Keep the existing queue-full log line.

- [ ] **Step 4: Run, expect PASS** — same args, then full suite → PASS.

- [ ] **Step 5: Commit** — `feat(growth): drop counters in GET /funnels`

---

### Task 7: growth.js — touch, cookie, sent, gt

**Files:**
- Modify: `growth/growth.js` (tracker part only; the `<growth-funnel>` element is unchanged)

**Interfaces:**
- Consumes: wire format of Tasks 2–3 (`sent`, `gt`, `utm_*`), cookie `growth_anon`.

- [ ] **Step 1: Implement** (no JS unit tests exist; verification is Step 2 and the controller's browser run)
- `cookieDomain = script?.dataset.cookieDomain || ''`. `readCookie(name)` via `document.cookie.split('; ')`. Anon: cookie value if it matches the UUID pattern, else localStorage `growth_anon`, else `uuid()`. Then write localStorage and — unless `navigator.globalPrivacyControl` — the cookie `growth_anon=<v>; Path=/; Max-Age=34560000; SameSite=Lax` + `; Domain=<d>` when set + `; Secure` on https.
- Touch, localStorage key `growth_touch`, JSON `{utm_source, utm_medium, utm_campaign, ref, exp}`. On load: when the page URL has any non-empty `utm_source|utm_medium|utm_campaign` or `externalRef()` is non-empty, the touch becomes `{page utm values ('' if absent), ref: externalRef(), exp: Date.now() + 30*864e5}` and is saved; else the stored touch if `exp > Date.now()`; else none.
- Every tracked item: `utm_source`, `utm_medium`, `utm_campaign`, `ref` come from the touch (`''`/omitted when none); `path` stays the current path + search.
- `gt`: on load, if the URL has `gt`, save it to sessionStorage `growth_gt`, delete it from the URL and `history.replaceState(history.state, '', url)`. Pending token = sessionStorage `growth_gt`.
- `send()`: body `JSON.stringify({ sent: Date.now(), gt: pending || undefined, events: chunk })`; after the first chunk carrying the token is handed to `sendBeacon`/`fetch`, clear the pending token and remove `growth_gt`.
- Opt-out behaviour unchanged.

- [ ] **Step 2: Check** — `node --check growth/growth.js` → no output; full suite `args=""` → PASS (`TestMount_ServesJS`).

- [ ] **Step 3: Commit** — `feat(growth.js): last campaign touch, shared anon cookie, clock stamp, handoff token`

- [ ] **Step 4 (controller): real browser run** with the Task 8 example — landing with `?utm_source=tw&utm_campaign=launch`, second page without UTM, reload → stored rows keep `tw/launch`; `document.cookie` has `growth_anon` equal to the stored anon; a `?gt=<token>` visit links the anon to the user and the URL loses `gt`; a page with `Sec-GPC`/opt-out sends nothing identifying.

---

### Task 8: Docs, config template, example

**Files:**
- Modify: `growth/README.md`, `growth/example/main.go`, `CLAUDE.md` (config table row for Growth: `growth.*` → `growth.cookie_domain`, `growth.secret`; module table row for `growth/growth_config.yml`)

- [ ] **Step 1: README** — replace "growth has no configuration of its own" with the two keys and a pointer to `growth_config.yml`; document `Close` (call in shutdown), `EID`, `AnonID`, `Token` + `gt` links (what the token proves, forwarded links, pages reached by token links must track at least a `page_view`), `Users`/`user.<key>`, `Forget`, the `dropped` counters (per process); wire format gains `sent`, `gt`, `utm_*` (explicit wins over path); the cookie (same-site mounts get `Set-Cookie`; `data-cookie-domain` on the script tag); the D11 conventions: key steps on the server (`Track`/`Facts`) because ad blockers drop 10–30 % of client events, event-time state in `props`, current state via `Users`, refunds as negative `value` or via Facts.
- [ ] **Step 2: Example** — viper `growth.secret` from a `-secret` flag (default a 32-byte demo string); `/pay` uses `EID("paid", <order id>)` and `AnonID(c)`; `GET /link?uid=42` returns a page link with `?gt=<Token("42", time.Hour)>`; run the server with `http.Server` and on SIGINT/SIGTERM call `srv.Shutdown` then `growth.Close` with a 5 s timeout; the script tag stays `<script src="/growth/growth.js">`.
- [ ] **Step 3: Check** — `cd growth && LOCAL_OK=1 GOTOOLCHAIN=go1.26.10 GOWORK=off go vet ./... && LOCAL_OK=1 GOTOOLCHAIN=go1.26.10 GOWORK=off go vet -tags example ./example` → no output; full suite → PASS.
- [ ] **Step 4: Commit** — `docs(growth): accuracy features, config template, example`
