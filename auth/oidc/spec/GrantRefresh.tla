---- MODULE GrantRefresh ----
(* Refreshing one grant: requests present refresh tokens of the grant while
   somebody ends it, its time runs out, or the daily jobs delete it.

   Source: auth/oidc/refresh.go:25-115 (TokenRequestByRefreshToken,
   CreateAccessAndRefreshTokens); auth/oidc/grant.go:140-146,163-170,206-219
   (createGrant, idleTTL, liveGrant, endGrant); auth/oidc/request.go:150-156
   (liveSession); auth/oidc/tables.go:87-133 (Provider.Purge, errMoved);
   auth/gormstore/store.go:72-102,186-193 (Purge, purge, Revoke, Extend)
   Source read at eb92ca7

   The library is github.com/zitadel/oidc v3.55.1, read on 2026-12-17. It calls, in
   this order and with no transaction around it: TokenRequestByRefreshToken,
   CreateAccessAndRefreshTokens, GetPrivateClaimsFromRequest,
   SetUserinfoFromRequest.

   It differs from auth/spec/RefreshSession.tla in two points. The grant's session
   is in the auth.SessionStore, which may be another database: it is read before
   the transaction that rotates the token, and ended after it. A read inside it
   would need a second connection while holding the first, and a full pool would
   lock up.

   A refresh takes these steps:
   - Arrive: read the clock, before anything can make the request wait.
   - Read: TokenRequestByRefreshToken reads the token, the session and the grant,
     without a lock, and asks the service for its claims. It judges the session's
     end by the clock. The end in oidc_grants is not judged: only Provider.Purge
     uses it, and a refresh sees no more than whether the row is there. A failure
     here (Fail) answers 503 and leaves the token as it was.
   - Clock, Extend, only with idle_ttl: the new end is computed, then the session's
     end moves to it in a transaction of its own, which may have to wait. It
     changes nothing if the session is revoked, deleted or ends later, and reports
     no error. If it fails (ExtendFails) the answer is 503 and the token is unused.
   - Rotate: CreateAccessAndRefreshTokens, one transaction whose first statement
     locks the token's row. Every decision depends on this row alone, and a first
     use writes it, so the lock makes the transaction one step. The window is
     judged by the time of arrival and runs from the time under the lock. The same
     transaction moves the grant's end. If it fails (RotateFails) the answer is 503
     and the session has moved alone; the next try moves both. If a Purge has
     deleted the token (RotateGone) the answer is 503 as well.
   - EndGrant: a late reuse ends the session, in a transaction of its own. If that
     fails (EndFails) the answer is 503, and the next late use tries again.
   - Answer: the program gets the new token, or the answer is lost.

   RevokeUser, Kit.Revoke and /revoke are one update of the session's row. It does
   not wait for a Rotate in progress: the token that this Rotate adds then belongs
   to a dead session and no later refresh accepts it.

   Every token a program ever received stays known, and any request may present any
   known token. That covers a retry, two processes of one program and a thief.

   Each table has its own Purge, and either may run at any time. It reads the ID of
   an ended row without a lock (Purge...Read). Then one transaction locks the tokens
   and deletes them and the row if that has still ended before the same cut
   (Purge...Delete); a refresh or an Extend holds one of these locks, so this is one
   step. Provider.Purge deletes first and rolls back if the row has moved.

   The cut is now - Lag. Production purges with a cut some days ago; Lag = 0 is the
   harshest case, in which a row goes as soon as it has ended. A longer Lag allows
   fewer deletions, so what holds at 0 without the exception below holds for every
   Lag. The exception: a request that is slower than Lag, from its arrival to its
   Extend, may find that the session it had read as live has ended and is deleted.
   Extend reports no error for that, and the program gets a token that no later
   refresh accepts (TokenForPurgedSession). The model keeps this behaviour, and
   UsedGrantLives counts such a refresh as no use (missed). In production the
   request would have to take days.

   A use is a refresh whose Rotate was committed; its time is that of Clock. A
   refresh that is answered 503 promises nothing, but may have moved the session's
   end: UnusedGrantEnds counts every Extend. If no later try comes before the
   grant's Purge, that ends the grant although its session lives on
   (GrantPurgedSessionLives), always later than Idle after the last use.

   Assumptions: the instances' clocks agree; if they differ, the window is longer
   or shorter by the difference. A read by ID sees everything committed before it.
   A transaction whose commit is reported as failed is a RotateFails if nothing was
   written and a Lose if it was.
   Not modelled: deadlocks between the row locks of the SQL statements, which the
   tests cover (purge_test.go here and in auth/gormstore); a token
   that is stored while the Purge of an ended grant runs and stays behind, which
   Read refuses like any other without a grant; the batches of the session's Purge;
   an unknown token and another client's token (the same), and the access token, which
   a service that only checks signatures accepts for up to 10 minutes more. *)
EXTENDS Naturals, TLC

CONSTANTS Requests,  \* refreshes in progress at the same time
          Window,    \* time in which a used token gets a sibling
          MaxTime,   \* bound on the clock
          MaxToken,  \* bound on the tokens made; token 0 comes from the code
          Failures,  \* bound on the failures of all kinds together
          End,       \* the end of the grant when it is made, at time 0
          Idle,      \* idle_ttl, 0 for a client without it
          Lag,       \* a Purge run at time c deletes what ended before c - Lag
          Purges     \* the Purges that run: "session", "grant"

VARIABLES now,
          dead,             \* the session was revoked
          used, next,       \* the tokens: time of first use, number of tokens
          pc, tok, at, peek,  \* per request: step, token, arrival, the unlocked read of used
          sEnd, gEnd,       \* expires_at in auth_sessions and in oidc_grants, or Gone
          sCut, gCut,       \* per Purge: when it ran, while it holds the ID it read; else 0
          by,               \* per request: the clock read for the new end
          known, failures,
          \* History, which no step reads.
          late,      \* per request: arrived after the window of its token
          tooLate,   \* per request: arrived when the session was dead
          firsts,    \* per token: number of first uses
          first,     \* per token: when it was first exchanged, whatever the store says
          missed,    \* per request: slower than Lag, and its Extend found no session
          promised,  \* the grant must live until then: Idle after the last use
          lastUse,   \* the time of the last Extend that counted
          bad

ends == <<sEnd, gEnd>>
purges == <<sCut, gCut>>
uses == <<promised, lastUse>>
idle == <<ends, purges, by, missed, uses>>
store == <<dead, used, next>>
request == <<pc, tok, at, peek>>
history == <<late, tooLate, firsts, first, bad>>
vars == <<now, store, request, known, failures, history, idle>>

Perms == Permutations(Requests)
Tokens == 0..MaxToken
None == MaxTime + 1
Gone == 0  \* the row was deleted; an end is never 0
Max(a, b) == IF a > b THEN a ELSE b

Init == /\ now = 0
        /\ dead = FALSE
        /\ used = [t \in Tokens |-> None]
        /\ next = 1
        /\ pc = [r \in Requests |-> "idle"]
        /\ tok = [r \in Requests |-> 0]
        /\ at = [r \in Requests |-> 0]
        /\ peek = [r \in Requests |-> None]
        /\ known = {0}
        /\ failures = 0
        /\ late = [r \in Requests |-> FALSE]
        /\ tooLate = [r \in Requests |-> FALSE]
        /\ firsts = [t \in Tokens |-> 0]
        /\ first = [t \in Tokens |-> None]
        /\ bad = {}
        /\ sEnd = End /\ gEnd = End
        /\ sCut = 0 /\ gCut = 0
        /\ by = [r \in Requests |-> 0]
        /\ missed = [r \in Requests |-> FALSE]
        /\ promised = End
        /\ lastUse = 0

Past(t, time) == first[t] # None /\ time > first[t] + Window

Arrive(r, t) ==
  /\ pc[r] = "idle"
  /\ t \in known
  /\ pc' = [pc EXCEPT ![r] = "arrived"]
  /\ tok' = [tok EXCEPT ![r] = t]
  /\ at' = [at EXCEPT ![r] = now]
  /\ late' = [late EXCEPT ![r] = Past(t, now)]
  /\ tooLate' = [tooLate EXCEPT ![r] = dead]
  /\ UNCHANGED <<now, store, peek, known, failures, firsts, first, bad, idle>>

Forget(r) == /\ pc' = [pc EXCEPT ![r] = "idle"]
             /\ tok' = [tok EXCEPT ![r] = 0]
             /\ at' = [at EXCEPT ![r] = 0]
             /\ peek' = [peek EXCEPT ![r] = None]
             /\ late' = [late EXCEPT ![r] = FALSE]
             /\ tooLate' = [tooLate EXCEPT ![r] = FALSE]
             /\ by' = [by EXCEPT ![r] = 0]
             /\ missed' = [missed EXCEPT ![r] = FALSE]
             /\ UNCHANGED <<ends, purges, uses>>

\* What a refusal or a new token says about the rules. lives is whether the session
\* is alive when the answer is given.
Refusal(r, lives) == (IF lives /\ late[r] THEN {"late reuse tolerated"} ELSE {})
                     \cup (IF lives /\ ~late[r] THEN {"honest request refused"} ELSE {})
Token(r) == (IF tooLate[r] THEN {"token after revoke"} ELSE {})
            \cup (IF late[r] THEN {"late reuse tolerated"} ELSE {})

\* liveSession judges the session's end by the clock at the read. Of the grant's row
\* it matters only that it is there.
Unexpired == now < sEnd
Unused == now >= Max(End, lastUse + Idle)

Read(r) ==
  /\ pc[r] = "arrived"
  /\ Unexpired
  /\ gEnd # Gone
  /\ ~dead
  /\ pc' = [pc EXCEPT ![r] = "read"]
  /\ peek' = [peek EXCEPT ![r] = used[tok[r]]]
  /\ bad' = bad \cup (IF Unused THEN {"unused grant refreshed"} ELSE {})
  /\ UNCHANGED <<now, store, tok, at, known, failures, late, tooLate, firsts, first, idle>>

Refuse(r) ==
  /\ pc[r] = "arrived"
  /\ dead \/ ~Unexpired \/ gEnd = Gone
  /\ bad' = bad \cup (IF ~dead /\ now < promised THEN {"used grant refused"} ELSE {})
  /\ Forget(r)
  /\ UNCHANGED <<now, store, known, failures, firsts, first>>

Fail(r) ==
  /\ pc[r] = "arrived"
  /\ failures < Failures
  /\ failures' = failures + 1
  /\ Forget(r)
  /\ UNCHANGED <<now, store, known, firsts, first, bad>>

\* until is computed before the transaction of Extend, which can wait for the row.
Clock(r) ==
  /\ pc[r] = "read"
  /\ Idle > 0
  /\ pc' = [pc EXCEPT ![r] = "timed"]
  /\ by' = [by EXCEPT ![r] = now]
  /\ UNCHANGED <<now, store, tok, at, peek, known, failures, history, ends, purges, missed, uses>>

Until(r) == by[r] + Idle

\* What a change of an end from old to new says about the rules.
Moved(old, new) == (IF new < old THEN {"end moved back"} ELSE {})
                   \cup (IF new # old /\ dead THEN {"ended session extended"} ELSE {})

Extend(r) ==
  /\ pc[r] = "timed"
  /\ sEnd' = IF /\ sEnd # Gone
               /\ ~dead
               /\ sEnd < Until(r)
             THEN Until(r) ELSE sEnd
  /\ bad' = bad \cup Moved(sEnd, sEnd')
  /\ lastUse' = Max(lastUse, by[r])
  /\ missed' = [missed EXCEPT ![r] = sEnd = Gone /\ now > at[r] + Lag]
  /\ pc' = [pc EXCEPT ![r] = "extended"]
  /\ UNCHANGED <<now, store, tok, at, peek, known, failures, late, tooLate, firsts, first,
                 gEnd, purges, by, promised>>

ExtendFails(r) ==
  /\ pc[r] = "timed"
  /\ failures < Failures
  /\ failures' = failures + 1
  /\ used' = used
  /\ Forget(r)
  /\ UNCHANGED <<now, dead, next, known, firsts, first, bad>>

Row(r) == used[tok[r]]
InWindow(r) == at[r] <= Row(r) + Window

Ready(r) == pc[r] = IF Idle > 0 THEN "extended" ELSE "read"
HasRow(r) == gEnd # Gone  \* the grant's Purge deletes its tokens too

\* tok becomes the token of the answer. The end moves in the same transaction.
Issue(r) == /\ next <= MaxToken
            /\ next' = next + 1
            /\ tok' = [tok EXCEPT ![r] = next]
            /\ pc' = [pc EXCEPT ![r] = "issued"]
            /\ gEnd' = IF Idle > 0 /\ gEnd < Until(r) THEN Until(r) ELSE gEnd
            /\ promised' = IF Idle > 0 /\ ~missed[r] THEN Max(promised, by[r] + Idle) ELSE promised
            /\ bad' = bad \cup Token(r) \cup (IF gEnd' < gEnd THEN {"end moved back"} ELSE {})
            /\ UNCHANGED <<sEnd, purges, by, missed, lastUse>>

RotateFirst(r) ==
  /\ Ready(r) /\ HasRow(r)
  /\ Row(r) = None
  /\ used' = [used EXCEPT ![tok[r]] = now]
  /\ firsts' = [firsts EXCEPT ![tok[r]] = @ + 1]
  /\ first' = [first EXCEPT ![tok[r]] = IF @ = None THEN now ELSE @]
  /\ Issue(r)
  /\ UNCHANGED <<now, dead, at, peek, known, failures, late, tooLate>>

RotateAgain(r) ==
  /\ Ready(r) /\ HasRow(r)
  /\ Row(r) # None /\ InWindow(r)
  /\ Issue(r)
  /\ UNCHANGED <<now, dead, used, at, peek, known, failures, late, tooLate, firsts, first>>

RotateLate(r) ==
  /\ Ready(r) /\ HasRow(r)
  /\ Row(r) # None /\ ~InWindow(r)
  /\ pc' = [pc EXCEPT ![r] = "reuse"]
  /\ UNCHANGED <<now, store, tok, at, peek, known, failures, history, idle>>

\* The token's row is gone: 503. A request that came in time after the last use sees
\* that only if it is slower than Lag.
RotateGone(r) ==
  /\ Ready(r) /\ ~HasRow(r)
  /\ bad' = bad \cup (IF ~dead /\ at[r] < promised /\ now <= at[r] + Lag
                        THEN {"used grant refused"} ELSE {})
  /\ Forget(r)
  /\ UNCHANGED <<now, store, known, failures, firsts, first>>

\* The transaction is rolled back; what Extend did stays.
RotateFails(r) ==
  /\ Ready(r)
  /\ failures < Failures
  /\ failures' = failures + 1
  /\ Forget(r)
  /\ UNCHANGED <<now, store, known, firsts, first, bad>>

EndGrant(r) ==
  /\ pc[r] = "reuse"
  /\ dead' = TRUE
  /\ bad' = bad \cup Refusal(r, ~dead') \cup (IF late[r] THEN {} ELSE {"honest request refused"})
  /\ Forget(r)
  /\ UNCHANGED <<now, used, next, known, failures, firsts, first>>

\* The answer is a 503, which promises nothing.
EndFails(r) ==
  /\ pc[r] = "reuse"
  /\ failures < Failures
  /\ failures' = failures + 1
  /\ Forget(r)
  /\ UNCHANGED <<now, store, known, firsts, first, bad>>

Answer(r) ==
  /\ pc[r] = "issued"
  /\ known' = known \cup {tok[r]}
  /\ Forget(r)
  /\ UNCHANGED <<now, store, failures, firsts, first, bad>>

Lose(r) ==
  /\ pc[r] = "issued"
  /\ Forget(r)
  /\ UNCHANGED <<now, store, known, failures, firsts, first, bad>>

Revoke ==
  /\ ~dead
  /\ dead' = TRUE
  /\ UNCHANGED <<now, used, next, request, known, failures, history, idle>>

\* A Purge reads the ID without a lock, then deletes under the locks what has still
\* ended before the same cut.
Ended(end, cut) == end # Gone /\ end + Lag < cut
Purged(end) == IF now < end THEN {"live row purged"} ELSE {}

PurgeSessionsRead ==
  /\ "session" \in Purges /\ sCut = 0 /\ Ended(sEnd, now)
  /\ sCut' = now
  /\ UNCHANGED <<now, store, request, known, failures, history, ends, gCut, by, missed, uses>>

SessionStillEnded == Ended(sEnd, sCut)
PurgeSessionsDelete ==
  /\ sCut # 0
  /\ sCut' = 0
  /\ sEnd' = IF SessionStillEnded THEN Gone ELSE sEnd
  /\ bad' = bad \cup (IF sEnd' = Gone THEN Purged(sEnd) ELSE {})
  /\ UNCHANGED <<now, store, request, known, failures, late, tooLate, firsts, first,
                 gEnd, gCut, by, missed, uses>>

PurgeGrantsRead ==
  /\ "grant" \in Purges /\ gCut = 0 /\ Ended(gEnd, now)
  /\ gCut' = now
  /\ UNCHANGED <<now, store, request, known, failures, history, ends, sCut, by, missed, uses>>

GrantStillEnded == Ended(gEnd, gCut)
PurgeGrantsDelete ==
  /\ gCut # 0
  /\ gCut' = 0
  /\ gEnd' = IF GrantStillEnded THEN Gone ELSE gEnd
  /\ bad' = bad \cup (IF gEnd' = Gone THEN Purged(gEnd) ELSE {})
  /\ UNCHANGED <<now, store, request, known, failures, late, tooLate, firsts, first,
                 sEnd, sCut, by, missed, uses>>

Tick ==
  /\ now < MaxTime
  /\ now' = now + 1
  /\ UNCHANGED <<store, request, known, failures, history, idle>>

Done == UNCHANGED vars

Next == \/ \E r \in Requests : \E t \in Tokens : Arrive(r, t)
        \/ \E r \in Requests : Read(r)
        \/ \E r \in Requests : Refuse(r)
        \/ \E r \in Requests : Fail(r)
        \/ \E r \in Requests : Clock(r)
        \/ \E r \in Requests : Extend(r)
        \/ \E r \in Requests : ExtendFails(r)
        \/ \E r \in Requests : RotateFirst(r)
        \/ \E r \in Requests : RotateAgain(r)
        \/ \E r \in Requests : RotateLate(r)
        \/ \E r \in Requests : RotateGone(r)
        \/ \E r \in Requests : RotateFails(r)
        \/ \E r \in Requests : EndGrant(r)
        \/ \E r \in Requests : EndFails(r)
        \/ \E r \in Requests : Answer(r)
        \/ \E r \in Requests : Lose(r)
        \/ Revoke
        \/ PurgeSessionsRead
        \/ PurgeSessionsDelete
        \/ PurgeGrantsRead
        \/ PurgeGrantsDelete
        \/ Tick
        \/ Done

Spec == Init /\ [][Next]_vars

TypeOK == /\ now \in 0..MaxTime /\ dead \in BOOLEAN
          /\ used \in [Tokens -> 0..None] /\ next \in 1..(MaxToken + 1)
          /\ pc \in [Requests -> {"idle", "arrived", "read", "timed", "extended", "reuse", "issued"}]
          /\ tok \in [Requests -> Tokens] /\ at \in [Requests -> 0..MaxTime]
          /\ peek \in [Requests -> 0..None]
          /\ known \subseteq Tokens /\ failures \in 0..Failures
          /\ {sEnd, gEnd, promised} \subseteq 0..Max(End, MaxTime + Idle)
          /\ {sCut, gCut, lastUse} \subseteq 0..MaxTime
          /\ by \in [Requests -> 0..MaxTime] /\ missed \in [Requests -> BOOLEAN]

\* A refresh that arrives after the grant has ended gets no token.
NoRefreshAfterRevoke == "token after revoke" \notin bad
\* A token presented longer than Window after its first use gets nothing, and the
\* session is dead when the refusal is sent. A 503 is not a refusal.
LateReuseEndsGrant == "late reuse tolerated" \notin bad
\* A token presented earlier is not refused and does not end the grant, unless the
\* grant was ended before. A lost answer followed by a retry is the case that matters.
HonestRetrySucceeds == "honest request refused" \notin bad
\* A token has one first use, so its window does not start again.
OneFirstUse == \A t \in Tokens : firsts[t] <= 1
\* The token in an answer is in the store.
AnswerWorks == \A r \in Requests : pc[r] = "issued" => tok[r] < next
\* A grant with a use in the last Idle, or with a fixed end that is still ahead, is
\* not refused and does not lose its rows to a Purge.
UsedGrantLives == "used grant refused" \notin bad
\* A refresh that is read when no use was in the last Idle gets no token; likewise
\* one after a fixed end.
UnusedGrantEnds == "unused grant refreshed" \notin bad
\* No end moves back, and that of a revoked session does not move at all. The grant's
\* row may still move once, by a refresh the revocation overtook: its token is dead.
EndsOnlyGrow == "end moved back" \notin bad
RevokedStays == "ended session extended" \notin bad
\* A row that a Purge deletes has ended when it is deleted.
PurgeKeepsLive == "live row purged" \notin bad

RetriedAfterLoss == next = 3 /\ firsts[0] = 1 /\ firsts[1] = 0 /\ known = {0, 2}
LateReuse == \E r \in Requests : pc[r] = "reuse"
\* A retry that arrived in time is decided after the window has closed.
WaitedPastWindow == \E r \in Requests : pc[r] = "read" /\ Row(r) # None /\ InWindow(r) /\ now > Row(r) + Window
\* A token is made for a grant that ended between the read and the rotation.
IssuedWhileDead == \E r \in Requests : pc[r] = "issued" /\ dead
BothReadUnused == \E r \in Requests : pc[r] = "read" /\ peek[r] = None /\ Row(r) # None

\* A Purge has read an ID, and a refresh has moved that row's end past the cut.
SessionMovedUnderPurge == sCut # 0 /\ sEnd # Gone /\ ~SessionStillEnded
GrantMovedUnderPurge == gCut # 0 /\ gEnd # Gone /\ ~GrantStillEnded
\* A rotation failed after its Extend: the session outlives the grant's row.
OnlySessionMoved == gEnd # Gone /\ now >= gEnd /\ now < sEnd /\ \A r \in Requests : pc[r] = "idle"
\* The same, and the Purge has deleted the grant.
GrantPurgedSessionLives == gEnd = Gone /\ ~dead /\ now < sEnd
\* A parallel refresh has moved the session further than this Extend asks for.
Overtaken == \E r \in Requests : pc[r] = "timed" /\ ~dead /\ Until(r) < sEnd
RevokedBeforeExtend == \E r \in Requests : pc[r] = "timed" /\ dead
UsedPastFirstEnd == \E r \in Requests : pc[r] = "issued" /\ at[r] >= End
\* The gap that Lag closes: see the header.
TokenForPurgedSession == \E r \in Requests : pc[r] = "issued" /\ sEnd = Gone /\ ~dead
====
