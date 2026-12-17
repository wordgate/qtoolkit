---- MODULE GrantRefresh ----
(* Refreshing one grant: requests present refresh tokens of the grant while
   somebody ends it.

   Source: auth/oidc/refresh.go:27-95 (TokenRequestByRefreshToken,
   CreateAccessAndRefreshTokens)
   Source read at 0245367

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
   - Read: TokenRequestByRefreshToken reads the token and the session, without a
     lock, and asks the service for its claims. A failure here (Fail) answers 503
     and leaves the token as it was.
   - Rotate: CreateAccessAndRefreshTokens, one transaction whose first statement
     locks the token's row. Every decision depends on this row alone, and a first
     use writes it, so the lock makes the transaction one step. The window is
     judged by the time of arrival and runs from the time under the lock.
   - EndGrant: a late reuse ends the session, in a transaction of its own. If that
     fails (EndFails) the answer is 503, and the next late use tries again.
   - Answer: the program gets the new token, or the answer is lost.

   RevokeUser, Kit.Revoke and /revoke are one update of the session's row. It does
   not wait for a Rotate in progress: the token that this Rotate adds then belongs
   to a dead session and no later refresh accepts it.

   Every token a program ever received stays known, and any request may present any
   known token. That covers a retry, two processes of one program and a thief.

   Assumptions: the instances' clocks agree; if they differ, the window is longer
   or shorter by the difference. A read by ID sees everything committed before it.
   Not modelled: the expiry of the session (refused at Read without a write), an
   unknown token and another client's token (the same), and the access token, which
   a service that only checks signatures accepts for up to 10 minutes more. *)
EXTENDS Naturals, TLC

CONSTANTS Requests,  \* refreshes in progress at the same time
          Window,    \* time in which a used token gets a sibling
          MaxTime,   \* bound on the clock
          MaxToken,  \* bound on the tokens made; token 0 comes from the code
          Failures   \* bound on Fail and EndFails together

VARIABLES now,
          dead,             \* the session was revoked
          used, next,       \* the tokens: time of first use, number of tokens
          pc, tok, at, peek,  \* per request: step, token, arrival, the unlocked read of used
          known, failures,
          \* History, which no step reads.
          late,      \* per request: arrived after the window of its token
          tooLate,   \* per request: arrived when the session was dead
          firsts,    \* per token: number of first uses
          first,     \* per token: when it was first exchanged, whatever the store says
          bad

store == <<dead, used, next>>
request == <<pc, tok, at, peek>>
history == <<late, tooLate, firsts, first, bad>>
vars == <<now, store, request, known, failures, history>>

Perms == Permutations(Requests)
Tokens == 0..MaxToken
None == MaxTime + 1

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

Past(t, time) == first[t] # None /\ time > first[t] + Window

Arrive(r, t) ==
  /\ pc[r] = "idle"
  /\ t \in known
  /\ pc' = [pc EXCEPT ![r] = "arrived"]
  /\ tok' = [tok EXCEPT ![r] = t]
  /\ at' = [at EXCEPT ![r] = now]
  /\ late' = [late EXCEPT ![r] = Past(t, now)]
  /\ tooLate' = [tooLate EXCEPT ![r] = dead]
  /\ UNCHANGED <<now, store, peek, known, failures, firsts, first, bad>>

Forget(r) == /\ pc' = [pc EXCEPT ![r] = "idle"]
             /\ tok' = [tok EXCEPT ![r] = 0]
             /\ at' = [at EXCEPT ![r] = 0]
             /\ peek' = [peek EXCEPT ![r] = None]
             /\ late' = [late EXCEPT ![r] = FALSE]
             /\ tooLate' = [tooLate EXCEPT ![r] = FALSE]

\* What a refusal or a new token says about the rules. lives is whether the session
\* is alive when the answer is given.
Refusal(r, lives) == (IF lives /\ late[r] THEN {"late reuse tolerated"} ELSE {})
                     \cup (IF lives /\ ~late[r] THEN {"honest request refused"} ELSE {})
Token(r) == (IF tooLate[r] THEN {"token after revoke"} ELSE {})
            \cup (IF late[r] THEN {"late reuse tolerated"} ELSE {})

Read(r) ==
  /\ pc[r] = "arrived"
  /\ ~dead
  /\ pc' = [pc EXCEPT ![r] = "read"]
  /\ peek' = [peek EXCEPT ![r] = used[tok[r]]]
  /\ UNCHANGED <<now, store, tok, at, known, failures, history>>

Refuse(r) ==
  /\ pc[r] = "arrived"
  /\ dead
  /\ Forget(r)
  /\ UNCHANGED <<now, store, known, failures, firsts, first, bad>>

Fail(r) ==
  /\ pc[r] = "arrived"
  /\ failures < Failures
  /\ failures' = failures + 1
  /\ Forget(r)
  /\ UNCHANGED <<now, store, known, firsts, first, bad>>

Row(r) == used[tok[r]]
InWindow(r) == at[r] <= Row(r) + Window

\* tok becomes the token of the answer.
Issue(r) == /\ next <= MaxToken
            /\ next' = next + 1
            /\ tok' = [tok EXCEPT ![r] = next]
            /\ pc' = [pc EXCEPT ![r] = "issued"]
            /\ bad' = bad \cup Token(r)

RotateFirst(r) ==
  /\ pc[r] = "read"
  /\ Row(r) = None
  /\ used' = [used EXCEPT ![tok[r]] = now]
  /\ firsts' = [firsts EXCEPT ![tok[r]] = @ + 1]
  /\ first' = [first EXCEPT ![tok[r]] = IF @ = None THEN now ELSE @]
  /\ Issue(r)
  /\ UNCHANGED <<now, dead, at, peek, known, failures, late, tooLate>>

RotateAgain(r) ==
  /\ pc[r] = "read"
  /\ Row(r) # None /\ InWindow(r)
  /\ Issue(r)
  /\ UNCHANGED <<now, dead, used, at, peek, known, failures, late, tooLate, firsts, first>>

RotateLate(r) ==
  /\ pc[r] = "read"
  /\ Row(r) # None /\ ~InWindow(r)
  /\ pc' = [pc EXCEPT ![r] = "reuse"]
  /\ UNCHANGED <<now, store, tok, at, peek, known, failures, history>>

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
  /\ UNCHANGED <<now, used, next, request, known, failures, history>>

Tick ==
  /\ now < MaxTime
  /\ now' = now + 1
  /\ UNCHANGED <<store, request, known, failures, history>>

Done == UNCHANGED vars

Next == \/ \E r \in Requests : \E t \in Tokens : Arrive(r, t)
        \/ \E r \in Requests : Read(r)
        \/ \E r \in Requests : Refuse(r)
        \/ \E r \in Requests : Fail(r)
        \/ \E r \in Requests : RotateFirst(r)
        \/ \E r \in Requests : RotateAgain(r)
        \/ \E r \in Requests : RotateLate(r)
        \/ \E r \in Requests : EndGrant(r)
        \/ \E r \in Requests : EndFails(r)
        \/ \E r \in Requests : Answer(r)
        \/ \E r \in Requests : Lose(r)
        \/ Revoke
        \/ Tick
        \/ Done

Spec == Init /\ [][Next]_vars

TypeOK == /\ now \in 0..MaxTime /\ dead \in BOOLEAN
          /\ used \in [Tokens -> 0..None] /\ next \in 1..(MaxToken + 1)
          /\ pc \in [Requests -> {"idle", "arrived", "read", "reuse", "issued"}]
          /\ tok \in [Requests -> Tokens] /\ at \in [Requests -> 0..MaxTime]
          /\ peek \in [Requests -> 0..None]
          /\ known \subseteq Tokens /\ failures \in 0..Failures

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

RetriedAfterLoss == next = 3 /\ firsts[0] = 1 /\ firsts[1] = 0 /\ known = {0, 2}
LateReuse == \E r \in Requests : pc[r] = "reuse"
\* A retry that arrived in time is decided after the window has closed.
WaitedPastWindow == \E r \in Requests : pc[r] = "read" /\ Row(r) # None /\ InWindow(r) /\ now > Row(r) + Window
\* A token is made for a grant that ended between the read and the rotation.
IssuedWhileDead == \E r \in Requests : pc[r] = "issued" /\ dead
BothReadUnused == \E r \in Requests : pc[r] = "read" /\ peek[r] = None /\ Row(r) # None
====
