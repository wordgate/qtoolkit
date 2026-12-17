---- MODULE DeviceCode ----
(* One device code: a person approves or denies it while the program polls, perhaps
   from two processes at once, and time passes.

   Source: auth/oidc/device.go:53-131 (poll, GetDeviceAuthorizatonState, takeDevice),
   180-212 (ApproveDevice, DenyDevice)
   Source read at 0245367

   The library is github.com/zitadel/oidc v3.55.1, read on 2026-12-17. For a poll it
   calls GetDeviceAuthorizatonState, then CreateAccessToken or
   CreateAccessAndRefreshTokens, GetPrivateClaimsFromRequest and
   SetUserinfoFromRequest, with no transaction around them. It issues tokens for
   every state with Done set, also an expired one, never takes the code out of use
   and never answers slow_down by itself. The first call therefore does all of it.

   Steps:
   - Approve: the conditional update of the row, from pending and before the
     expiry. The grant's session was created before and is ended if the update finds
     another state; GrantApproval.tla has those steps.
   - Deny: the same for a denial.
   - Arrive: the poll reads the clock.
   - Peek: an unlocked read of the row. Only if it says "take" the service is asked
     for its claims; if the service fails (Fail) the answer is 503 and the row is
     as before.
   - Decide: one transaction that locks the row, decides again on what it finds and
     writes the row. No other row matters, so the lock makes it one step.

   Assumptions: the instances' clocks agree. The time of an approval is read before
   its update, so an approval may be written a moment after the expiry; the poll
   checks the expiry again.
   Not modelled: an unknown code and another client's code (refused without a
   write), the liveness of the grant's session (as in GrantApproval.tla), the
   lookup by user code. *)
EXTENDS Naturals, FiniteSets, TLC

CONSTANTS Pollers,
          Interval,  \* shortest time between two polls that are answered
          Expiry,    \* the code is good before this time
          MaxTime,   \* bound on the clock
          Failures

VARIABLES now,
          state, last,       \* the row: state, last_polled_at
          pc, at,            \* per poller
          peek,              \* per poller: what the unlocked read decided
          failures,
          \* History, which no step reads.
          issued,            \* number of answers with tokens
          approvedAt, denied,
          answered,          \* when the last poll was answered with other than slow_down
          bad

row == <<state, last>>
poll == <<pc, at, peek>>
history == <<issued, approvedAt, denied, answered, bad>>
vars == <<now, row, poll, failures, history>>

Perms == Permutations(Pollers)
Never == MaxTime + 1

Init == /\ now = 0
        /\ state = "pending" /\ last = Never
        /\ pc = [p \in Pollers |-> "idle"]
        /\ at = [p \in Pollers |-> 0]
        /\ peek = [p \in Pollers |-> "none"]
        /\ failures = 0
        /\ issued = 0 /\ approvedAt = Never /\ denied = FALSE /\ answered = Never
        /\ bad = {}

Open == state = "pending" /\ now < Expiry

Approve ==
  /\ Open
  /\ state' = "approved"
  /\ approvedAt' = now
  /\ UNCHANGED <<now, last, poll, failures, issued, denied, answered, bad>>

Deny ==
  /\ Open
  /\ state' = "denied"
  /\ denied' = TRUE
  /\ UNCHANGED <<now, last, poll, failures, issued, approvedAt, answered, bad>>

TooSoon(time, before) == before # Never /\ time < before + Interval

\* The decision on a row, in this order.
Answer(time) == IF TooSoon(time, last) THEN "slow"
                ELSE IF time >= Expiry THEN "expired"
                ELSE IF state \in {"denied", "used"} THEN "refused"
                ELSE IF state = "pending" THEN "pending"
                ELSE "take"

Arrive(p) ==
  /\ pc[p] = "idle"
  /\ pc' = [pc EXCEPT ![p] = "arrived"]
  /\ at' = [at EXCEPT ![p] = now]
  /\ UNCHANGED <<now, row, peek, failures, history>>

Peek(p) ==
  /\ pc[p] = "arrived"
  /\ pc' = [pc EXCEPT ![p] = "peeked"]
  /\ peek' = [peek EXCEPT ![p] = Answer(at[p])]
  /\ UNCHANGED <<now, row, at, failures, history>>

Reset(p) == /\ pc' = [pc EXCEPT ![p] = "idle"]
            /\ at' = [at EXCEPT ![p] = 0]
            /\ peek' = [peek EXCEPT ![p] = "none"]

\* The service has no claims to give, or the database fails.
Fail(p) ==
  /\ pc[p] = "peeked"
  /\ failures < Failures
  /\ failures' = failures + 1
  /\ Reset(p)
  /\ UNCHANGED <<now, row, history>>

\* The code is approved only now, and nobody has asked the service: the program
\* polls again. Without a change of the row, as for slow_down.
Wait(p, a) == a = "take" /\ peek[p] # "take"

\* Too early for an answer, whatever the row says.
Early(p) == answered # Never /\ at[p] < answered + Interval

Wrong(p, a) ==
  (IF a = "take" /\ (at[p] >= Expiry \/ denied \/ approvedAt = Never) THEN {"issued against the rules"} ELSE {})
  \cup (IF a = "slow" /\ ~Early(p) THEN {"slow without reason"} ELSE {})
  \cup (IF a # "slow" /\ Early(p) THEN {"early and not slow"} ELSE {})
  \cup (IF a = "slow" /\ row' # row THEN {"slow changed the row"} ELSE {})

Decide(p) ==
  /\ pc[p] = "peeked"
  /\ LET a == Answer(at[p]) IN
     /\ state' = IF a = "take" /\ ~Wait(p, a) THEN "used" ELSE state
     /\ last' = IF a = "slow" \/ Wait(p, a) THEN last ELSE at[p]
     /\ answered' = IF a = "slow" \/ Wait(p, a) THEN answered ELSE at[p]
     /\ issued' = IF a = "take" /\ ~Wait(p, a) THEN issued + 1 ELSE issued
     /\ bad' = bad \cup (IF Wait(p, a) THEN {} ELSE Wrong(p, a))
  /\ Reset(p)
  /\ UNCHANGED <<now, failures, approvedAt, denied>>

Tick ==
  /\ now < MaxTime
  /\ now' = now + 1
  /\ UNCHANGED <<row, poll, failures, history>>

Done == UNCHANGED vars

Next == \/ Approve
        \/ Deny
        \/ \E p \in Pollers : Arrive(p)
        \/ \E p \in Pollers : Peek(p)
        \/ \E p \in Pollers : Fail(p)
        \/ \E p \in Pollers : Decide(p)
        \/ Tick
        \/ Done

Spec == Init /\ [][Next]_vars

TypeOK == /\ now \in 0..MaxTime
          /\ state \in {"pending", "approved", "denied", "used"} /\ last \in 0..Never
          /\ pc \in [Pollers -> {"idle", "arrived", "peeked"}] /\ at \in [Pollers -> 0..MaxTime]
          /\ peek \in [Pollers -> {"none", "slow", "expired", "refused", "pending", "take"}]
          /\ failures \in 0..Failures

\* The program gets tokens at most once.
IssuedOnce == issued <= 1
\* Tokens are issued only for a code that somebody approved, nobody denied, and
\* that had not expired when the poll arrived.
NeverAfterDenyOrExpiry == "issued against the rules" \notin bad
\* A program that waits the interval after its last answer is never told to slow
\* down, however often other polls came too early.
SlowDownChangesNothing == bad \cap {"slow without reason", "slow changed the row"} = {}
\* A poll that comes earlier than the interval after the last answer is told so.
EarlyIsSlow == "early and not slow" \notin bad
\* An approval and a denial exclude each other.
OneDecision == ~(denied /\ approvedAt # Never)

Slowed == \E p \in Pollers : pc[p] = "peeked" /\ Answer(at[p]) = "slow" /\ state = "approved"
ApprovedButExpired == \E p \in Pollers : pc[p] = "peeked" /\ state = "approved" /\ at[p] >= Expiry
BothSayTake == \E p, q \in Pollers : p # q /\ peek[p] = "take" /\ peek[q] = "take"
ApprovedAfterPeek == \E p \in Pollers : pc[p] = "peeked" /\ Wait(p, Answer(at[p]))
IssuedAfterFailure == failures > 0 /\ issued = 1
====
