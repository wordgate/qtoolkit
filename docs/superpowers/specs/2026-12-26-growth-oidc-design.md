# growth, auth/oidc: fixes

Status: accepted by the owner on 2026-12-26. Batch 3 of the rebuild.

## Why

Read in the code at ad61266 and in the services that use it. Each defect gets a failing test before its fix. `growth`
is used by k2app (two hosts), `auth/oidc` by platform (its campus design says two hosts). meet and nextpay use neither.

| Module | Defect | What a user sees |
|---|---|---|
| growth | `Forget` flushes one process; other replicas write their queue afterwards | Erased events come back |
| growth | `Forget` clears the `seen` link cache in one process only | A user who stays is not linked again |
| growth | A failed write is not counted (dropping is intended) | No drops shown while events are lost |
| growth | A panic in a flush never answers it (`database.dsn` missing, new `db`) | `Close`, `Forget` hang |
| growth | A write has no deadline (inferred, not reproduced) | A dead connection stalls all writes |
| auth/oidc | A code replaced by a reloaded callback can still be spent | The program is signed out (rare) |

The last one: the code is read by its hash, spent by the request's id; the new code then counts as a second use.
Not a defect for any service: `Forget` ignores scopes, as links and reports do. k2app's user ids are unique across
brands. It becomes a written rule.

## Goals and limits

- Each defect above cannot happen, or is counted or returned to the caller.
- No new exported names or configuration. The one addition is a table.
- Not in this batch: the services themselves; TLC in a pipeline (the repo runs models in none, so matrix and
  mutations are rerun when covered code changes).
- Not changed: `oidc.Purge` keeps every used refresh token of a live grant. With `idle_ttl` that is up to 144 rows a
  day for a program that never stops. Deleting old ones would let a copied token that is used late go unnoticed,
  which matters most for exactly these long grants.

## Approaches

1. **Fix in place without a table**: `Forget` waits a few flush intervals and deletes again. Small, but a stalled
   replica or a crash of the caller still leaves data, and nobody learns of it.
2. **A table of forgotten ids that every writer checks** (chosen). One table and one query per batch; holds across
   replicas and crashes without the replicas knowing each other.
3. **Tell the replicas to flush, through Redis.** A new dependency, and a replica that does not answer is the same hole.

## Design

### growth

`db.Get()` is used everywhere; the `MustGet`, `GetError` and nil-handle branches go. An outage is a query error.

**Writing.** A batch is one transaction at READ COMMITTED, with a deadline of 10 s:

1. insert the events, then the links of the batch (distinct pairs, sorted; `INSERT IGNORE`);
2. read `growth_forgotten` for the batch's user ids, and for the anon ids of its rows without a user;
3. delete what those entries cover.

The order matters: an entry committed before step 2 is applied by the writer; one committed later belongs to a
`Forget` whose delete starts after step 1 and waits for these rows. `seen` goes.
An error, the deadline, a deadlock or a panic loses the whole batch: one log line, and its events are added to the
new counter `write_failed`. The writer goes on and answers a waiting `Close`. Counters stay per process.

**Forget(ctx, userID)**:

1. `Close(ctx)`, as today, so that links queued here are known;
2. in one transaction at READ COMMITTED: enter the user in `growth_forgotten` as `(user_id, anon_id '', time)`, read
   the anon ids linked to this user only, and enter each with the same user id. Writers see all entries or none;
3. in a second transaction at READ COMMITTED, delete what all of this user's entries cover.

An entry covers rows received up to its time plus 1 s (hosts' clocks agree within that):

- the user's entry: that user's events and links, in every scope;
- an anon entry: that browser's events without a user.

So a user who goes on is recorded again, and a shared browser keeps its other users' data. A writer may remove the
links once it sees the entries, so the entries, not the links, remember the browsers: after a failed step 3 a repeat
finds them. A repeat moves the time of every entry of the user, except of browsers that somebody else is linked to by
now (changed on 2026-12-26: the model showed that older anon entries that keep their time miss what the browser sent
between the two calls). When the call has returned, no replica can bring covered data back.

Two limits stay. A link that another replica had not committed when step 2 read is unknown: that browser's events
without a user remain, linked to nobody. And a link keeps the time of its first event, so when a user returns before
step 3 has deleted the old link, it goes, and their next event with both ids links them again. (Moving the link's time
instead would change reports, where the earliest link of a browser wins.)

`Sweep` also deletes entries older than 24 h. No row can wait that long: a full queue against a stalled database is
empty after 100 deadlines, under 20 minutes. Without `Sweep` the table grows by a few rows per erasure.

**Shutdown and replicas.** `Close` writes what was accepted before it; `Track` still works afterwards, as today. The
service stops its server and workers first, then calls `Close`; what arrives later is lost at exit, and a kill loses the
queue. Besides the above, the rate limits and the drop counters are per process, as today.

### auth/oidc

`spendCode` locks the row by id **and** code hash. No row: the code was replaced, the answer is `invalid_grant`, and
nothing else happens. A second use of the current code still ends the grant. No API, table or config change;
`idle_ttl` and `GrantRefresh` are untouched. The provider keeps no state in the process and starts no goroutine, so
replicas and shutdown need nothing.

## Verification

- Tests first. growth: two writers on one database, one holding a queued batch across `Forget`; a failing, a hanging
  and a panicking write; a writer between `Forget`'s steps, then a failed step 3 and a repeat; a user who returns. It
  runs on MySQL 8.4 (`growth`) and joins `kits` and `kits-10.6`, because k2app's database is MariaDB 10.6.
- auth/oidc: a test that replaces the code between the read and the spend.
- TLA+, each property with a planted bug; `GrantApproval` matches `grant.go` today but lacks the replaced code:
  - `growth/spec/Forget` (new): starts with a stored link, stored anonymous events and the user's row queued on a
    second writer; a failed step 3 and a repeat, a user who returns, a shared browser, crashes. Once `Forget` returned
    and open transactions ended, gone are: the user's rows and the anonymous events of browsers that were theirs alone
    *by the stored links when it began*, received before the call. Nothing else is ever deleted. Planted: the writer
    reads the entries before it inserts; `Forget` deletes before the entries are committed; the user's entry is
    committed before the links are read; a repeat ignores earlier anon entries; the writer deletes in a second
    transaction; links are not covered; an anon entry also deletes rows with a user.
    The header states, measured on MariaDB 10.6: a delete at READ COMMITTED waits for a matching uncommitted insert.
  - `auth/oidc/spec/GrantApproval` (extended): the callback replaces the code. Tokens come only for the code that is
    current when spent; replacing it does not end the grant. Planted: spending without comparing the hash.

## Breaks for the services

platform, meet and nextpay: nothing. k2app:

- **Run `kaitu-center migrate` before the new binary starts** (new table `growth_forgotten`): else every batch fails.
- `GET /funnels` gains `dropped.write_failed`. The new `db` comes with this `growth` (batch 2's table).
- Its signal handler flushes while the server still serves: stop the server first.

Order: batches 2 and 3 are pushed together, because the release workflow builds every module in workspace mode and the
old `growth` does not compile beside the new `db`. The new `growth` uses only `db.Get`, which the published `db` has
too, so it also builds with `GOWORK=off` before `db` is raised in `growth/go.mod` (the `go` suite passes). A later push
raises it. Left to the builder:
the indexes of `growth_forgotten`, and how `kit-test.sh` gives `growth` its database.
