---- MODULE RefreshSession ----
(* Refreshing one session: requests present refresh tokens of the session
   while somebody revokes it.

   Source: auth/session.go, Refresh (lines 83-120), Revoke and RevokeUser (lines
   125-134); auth/store.go, the contract; auth/gormstore/store.go, Tx,
   LockByToken, MarkUsed, AddToken, Revoke and RevokeUser.
   Source read at eb92ca7.

   A refresh takes these steps:
   - Arrive: read the clock, before anything can make the request wait. The
     reuse window is judged by this time. Judged by a time read under the lock,
     a retry that came in time could wait for the lock until it is too late,
     and would end the session of an honest user.
   - Read: LockByToken locks the session row and returns the session and the
     token as they are after the lock was granted.
   - Decide: choose the writes and the answer from what Read returned. A first
     use is stamped with the clock as it is now, under the lock. The window
     runs from this stamp, so a slow commit shortens it by its duration.
   - Commit: the writes take effect and the lock is released, or the
     transaction fails (Abort), nothing is written and the caller gets a 500.
   - Answer: the client gets the new token, or the answer is lost.

   Every token a client ever received stays known, and any request may present
   any known token. That covers two tabs, a retry and a thief.

   What the store must provide for this model to describe it, which the tests
   in auth/storetest show on MariaDB:
   - LockByToken locks the session row, not just the token row. Two tokens of
     one session, and a revoke by session or by user, then exclude each other.
   - What it returns was read after the lock was granted, not from an older
     snapshot.
   - Revoke and RevokeUser write that same row, so they wait for the lock. A
     RevokeUser that a deadlock rolls back wrote nothing; its repetition is the
     one step of this model.
   - Tx commits when fn returns nil and reports a failed commit as an error.

   Assumptions: the instances' clocks agree; if they differ, the window is
   longer or shorter by the difference. A database connection that dies
   releases its lock. One lock stands for the token row and the session row;
   storetest checks that taking both does not deadlock.
   Not modelled: the expiry of the session and an unknown token (both are refused
   without a write), Extend, which Refresh does not call and which writes only the
   expiry (auth/oidc/spec/GrantRefresh.tla has it), other sessions, a session created while RevokeUser runs,
   which RevokeUser may miss, and access tokens, which outlive a revoke. *)
EXTENDS Naturals, TLC

CONSTANTS Requests,  \* requests in progress at the same time
          Window,    \* time in which a used token gets a sibling
          MaxTime,   \* bound on the clock
          MaxToken,  \* bound on the tokens made; token 0 comes from the login
          Aborts     \* bound on the failed transactions

VARIABLES now,
          revoked, used, next,  \* the store: session, tokens, number of tokens
          lock,                 \* who holds the session row
          pc, tok, at,          \* per request: step, token, time of arrival
          row,                  \* per request: what LockByToken returned
          plan,                 \* per request: the writes, whether fn returned nil, the answer
          known, aborts,
          \* History, which no step reads.
          born, firstUse, firsts,  \* per token: time made, time and number of first uses
          wasRevoked,              \* a revoke was committed
          bad

store == <<revoked, used, next>>
request == <<pc, tok, at, row, plan>>
history == <<born, firstUse, firsts, wasRevoked, bad>>
vars == <<now, store, lock, request, known, aborts, history>>

Perms == Permutations(Requests)
Tokens == 0..MaxToken
None == MaxTime + 1
Free == "free"
NoRow == [revoked |-> FALSE, used |-> None]
NoPlan == [mark |-> None, add |-> FALSE, revoke |-> FALSE, commit |-> TRUE, answer |-> "none",
           time |-> None]  \* time of the decision: history, no step reads it

Init == /\ now = 0
        /\ revoked = FALSE
        /\ used = [t \in Tokens |-> None]
        /\ next = 1
        /\ lock = Free
        /\ pc = [r \in Requests |-> "idle"]
        /\ tok = [r \in Requests |-> 0]
        /\ at = [r \in Requests |-> 0]
        /\ row = [r \in Requests |-> NoRow]
        /\ plan = [r \in Requests |-> NoPlan]
        /\ known = {0}
        /\ aborts = 0
        /\ born = [t \in Tokens |-> 0]
        /\ firstUse = [t \in Tokens |-> None]
        /\ firsts = [t \in Tokens |-> 0]
        /\ wasRevoked = FALSE
        /\ bad = {}

Arrive(r, t) ==
  /\ pc[r] = "idle"
  /\ t \in known
  /\ pc' = [pc EXCEPT ![r] = "arrived"]
  /\ tok' = [tok EXCEPT ![r] = t]
  /\ at' = [at EXCEPT ![r] = now]
  /\ UNCHANGED <<now, store, lock, row, plan, known, aborts, history>>

Read(r) ==
  /\ pc[r] = "arrived"
  /\ lock = Free
  /\ lock' = r
  /\ row' = [row EXCEPT ![r] = [revoked |-> revoked, used |-> used[tok[r]]]]
  /\ pc' = [pc EXCEPT ![r] = "locked"]
  /\ UNCHANGED <<now, store, tok, at, plan, known, aborts, history>>

InWindow(r) == at[r] <= row[r].used + Window

FirstUse(r) == [NoPlan EXCEPT !.mark = now, !.add = TRUE, !.answer = "token"]
Sibling == [NoPlan EXCEPT !.add = TRUE, !.answer = "token"]
Reuse == [NoPlan EXCEPT !.revoke = TRUE, !.answer = "refused"]
Refuse == [NoPlan EXCEPT !.answer = "refused"]

Decide(r) ==
  /\ pc[r] = "locked"
  /\ plan' = [plan EXCEPT ![r] =
       [(IF row[r].revoked THEN Refuse
         ELSE IF row[r].used = None THEN FirstUse(r)
         ELSE IF InWindow(r) THEN Sibling
         ELSE Reuse) EXCEPT !.time = now]]
  /\ plan'[r].add => next <= MaxToken
  /\ pc' = [pc EXCEPT ![r] = "decided"]
  /\ UNCHANGED <<now, store, lock, tok, at, row, known, aborts, history>>

\* What went wrong in a commit, in terms of what was committed before it.
TooLate(r) == firstUse[tok[r]] # None /\ at[r] > firstUse[tok[r]] + Window
Wrong(r) ==
  (IF plan[r].answer = "token" /\ (wasRevoked \/ revoked') THEN {"token after revoke"} ELSE {})
  \cup (IF TooLate(r) /\ ~revoked' THEN {"late reuse tolerated"} ELSE {})
  \cup (IF ~wasRevoked /\ ~TooLate(r) /\ (plan[r].answer # "token" \/ revoked') THEN {"honest request refused"} ELSE {})

Commit(r) ==
  /\ pc[r] = "decided"
  /\ IF plan[r].commit
     THEN /\ revoked' = (revoked \/ plan[r].revoke)
          /\ used' = IF plan[r].mark = None THEN used ELSE [used EXCEPT ![tok[r]] = plan[r].mark]
          /\ next' = IF plan[r].add THEN next + 1 ELSE next
     ELSE UNCHANGED store
  /\ lock' = Free
  /\ pc' = [pc EXCEPT ![r] = "committed"]
  \* From here on tok is the token of the answer.
  /\ tok' = [tok EXCEPT ![r] = IF plan[r].answer = "token" THEN next ELSE 0]
  /\ born' = IF plan[r].add THEN [born EXCEPT ![next] = now] ELSE born
  /\ firstUse' = IF plan[r].answer = "token" /\ firstUse[tok[r]] = None
                 THEN [firstUse EXCEPT ![tok[r]] = plan[r].time] ELSE firstUse
  /\ firsts' = IF plan[r].answer = "token" /\ row[r].used = None
               THEN [firsts EXCEPT ![tok[r]] = @ + 1] ELSE firsts
  /\ wasRevoked' = (wasRevoked \/ revoked')
  /\ bad' = bad \cup Wrong(r)
  /\ UNCHANGED <<now, at, row, plan, known, aborts>>

Forget(r) == /\ pc' = [pc EXCEPT ![r] = "idle"]
             /\ tok' = [tok EXCEPT ![r] = 0]
             /\ at' = [at EXCEPT ![r] = 0]
             /\ row' = [row EXCEPT ![r] = NoRow]
             /\ plan' = [plan EXCEPT ![r] = NoPlan]

Abort(r) ==
  /\ pc[r] \in {"locked", "decided"}
  /\ aborts < Aborts
  /\ aborts' = aborts + 1
  /\ lock' = Free
  /\ Forget(r)
  /\ UNCHANGED <<now, store, known, history>>

\* The answer arrives. For a refusal there is nothing to learn.
Answer(r) ==
  /\ pc[r] = "committed"
  /\ known' = IF plan[r].answer = "token" THEN known \cup {tok[r]} ELSE known
  /\ Forget(r)
  /\ UNCHANGED <<now, store, lock, aborts, history>>

Lose(r) ==
  /\ pc[r] = "committed"
  /\ plan[r].answer = "token"
  /\ Forget(r)
  /\ UNCHANGED <<now, store, lock, known, aborts, history>>

\* Revoke(session) and RevokeUser: one UPDATE of the session row.
RevokeSession ==
  /\ lock = Free
  /\ ~revoked
  /\ revoked' = TRUE
  /\ wasRevoked' = TRUE
  /\ UNCHANGED <<now, used, next, lock, request, known, aborts, born, firstUse, firsts, bad>>

Tick ==
  /\ now < MaxTime
  /\ now' = now + 1
  /\ UNCHANGED <<store, lock, request, known, aborts, history>>

\* Stutter, so that the bounds are not reported as a deadlock.
Done == UNCHANGED vars

Next == \/ \E r \in Requests : \E t \in Tokens : Arrive(r, t)
        \/ \E r \in Requests : Read(r)
        \/ \E r \in Requests : Decide(r)
        \/ \E r \in Requests : Commit(r)
        \/ \E r \in Requests : Abort(r)
        \/ \E r \in Requests : Answer(r)
        \/ \E r \in Requests : Lose(r)
        \/ RevokeSession
        \/ Tick
        \/ Done

Spec == Init /\ [][Next]_vars

TypeOK == /\ now \in 0..MaxTime
          /\ revoked \in BOOLEAN /\ used \in [Tokens -> 0..None] /\ next \in 1..(MaxToken + 1)
          /\ lock \in Requests \cup {Free}
          /\ pc \in [Requests -> {"idle", "arrived", "locked", "decided", "committed"}]
          /\ tok \in [Requests -> Tokens] /\ at \in [Requests -> 0..MaxTime]
          /\ known \subseteq Tokens /\ aborts \in 0..Aborts

\* No refresh commits a new token after a revoke, or together with one.
NoTokenAfterRevoke == "token after revoke" \notin bad
\* A token that arrives longer than Window after its first use was decided
\* leaves the session revoked, unless the transaction failed.
LateReuseRevokes == "late reuse tolerated" \notin bad
\* A token that arrives earlier gets a new token and does not end the session,
\* unless the session was revoked before. A lost answer followed by a retry is
\* the case that matters.
RetryInWindowSucceeds == "honest request refused" \notin bad
\* The token in an answer exists in the store. It is unused until it is presented.
AnswerWorks == \A r \in Requests : pc[r] = "committed" /\ plan[r].answer = "token" => tok[r] < next
\* At most one refresh takes the first-use branch for a token.
OneFirstUse == \A t \in Tokens : firsts[t] <= 1

\* States the properties depend on.
\* A token was used, its answer was lost, and the same token got another one.
RetriedAfterLoss == next = 3 /\ firsts[0] = 1 /\ firsts[1] = 0 /\ known = {0, 2}
LateReuse == \E r \in Requests : pc[r] = "committed" /\ plan[r].revoke
\* A retry arrived in time and is decided after the window has closed.
WaitedPastWindow == \E r \in Requests : /\ pc[r] = "locked" /\ ~row[r].revoked /\ row[r].used # None
                                        /\ InWindow(r) /\ now > row[r].used + Window
RevokedWhileWaiting == \E r \in Requests : pc[r] = "arrived" /\ revoked
====
