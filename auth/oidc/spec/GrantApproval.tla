---- MODULE GrantApproval ----
(* A person approves a program's request, perhaps twice at once, while somebody
   ends all sessions of that person; then the program redeems the code, perhaps
   twice at once.

   Source: auth/oidc/grant.go:59-100 (Approve), 132-191 (createGrant,
   attachGrant), 245-303 (AuthRequestByCode, spendCode)
   Source read at eb92ca7

   The library is github.com/zitadel/oidc v3.55.1, read on 2026-12-17. For a code
   it calls, in this order and with no transaction around it: AuthRequestByCode,
   GetClientByClientID, CreateAccessToken or CreateAccessAndRefreshTokens,
   GetPrivateClaimsFromRequest, SetUserinfoFromRequest, DeleteAuthRequest. All of
   them but the first run after the code was consumed and cannot un-consume it.

   An approval takes these steps:
   - ApRead: read the request and the browser's session S1.
   - ApCreate: create the grant's session S2, one transaction of the session store.
   - ApCheck: read S1 again. This closes the race with RevokeUser: if that came
     before ApCreate, S1 is dead here; if after, it ended S2 itself.
   - ApAttach: one transaction that inserts the grant and writes it into the
     request where that is neither granted nor denied. The conditional UPDATE of one row is
     the conflict with every other ApAttach and Deny.
   - ApUndo: end S2 when ApCheck or ApAttach refused.
   - ApCrash: the process dies, or ApUndo fails. S2 may then live on, but no
     program has a token for it and it is not the request's grant.

   A token request takes these steps:
   - RdRead: read the request by the code's hash, without a lock, then the session.
     The service is asked for its claims here, so that its failure leaves the code
     unused.
   - RdConsume: one transaction that locks the request and marks the code used, or
     finds it used.
   - RdEnd: a used code ends the grant. It is a transaction of the session store,
     which may be another database, so it can fail by itself: the answer is then
     a 503 and not a refusal.

   Assumptions: RevokeUser and the transaction that creates a session exclude each
   other, as one statement on the index over user_id does at MariaDB's default
   isolation. A read by ID sees everything committed before it (no replica).
   Not modelled: the end of the grant, which GrantRefresh.tla has, the expiry of the
   request and of the code, the browser's cookie,
   the checks of redirect URI and PKCE, a new sign-in after RevokeUser. *)
EXTENDS Naturals, FiniteSets

CONSTANTS Approvers,  \* approvals of one request at the same time
          Redeemers,  \* token requests with its code
          Crashes,    \* bound on ApCrash
          Failures    \* bound on RdEnd failing

VARIABLES s1,        \* the browser's session is live
          s2,        \* per approver: the session it created
          granted,   \* the approver whose session is the request's grant
          denied,
          used,      \* code_used_at is set
          apc, rpc,
          peek,      \* per redeemer: whether the unlocked read showed a used code
          crashes, failures,
          \* History, which no step reads.
          ended,     \* RevokeUser returned
          late       \* the redeemers that came when the grant had ended

sessions == <<s1, s2>>
request == <<granted, denied, used>>
bounds == <<crashes, failures>>
history == <<ended, late>>
vars == <<sessions, request, apc, rpc, peek, bounds, history>>

None == "none"

Init == /\ s1 = TRUE
        /\ s2 = [a \in Approvers |-> "none"]
        /\ granted = None
        /\ denied = FALSE
        /\ used = FALSE
        /\ apc = [a \in Approvers |-> "idle"]
        /\ rpc = [r \in Redeemers |-> "idle"]
        /\ peek = [r \in Redeemers |-> FALSE]
        /\ crashes = 0 /\ failures = 0
        /\ ended = FALSE /\ late = {}

Open == granted = None /\ ~denied
Go(a, to) == apc' = [apc EXCEPT ![a] = to]

ApRead(a) ==
  /\ apc[a] = "idle"
  /\ Go(a, IF s1 /\ Open THEN "read" ELSE "refused")
  /\ UNCHANGED <<sessions, request, rpc, peek, bounds, history>>

ApCreate(a) ==
  /\ apc[a] = "read"
  /\ s2' = [s2 EXCEPT ![a] = "live"]
  /\ Go(a, "created")
  /\ UNCHANGED <<s1, request, rpc, peek, bounds, history>>

ApCheck(a) ==
  /\ apc[a] = "created"
  /\ Go(a, IF s1 THEN "checked" ELSE "undo")
  /\ UNCHANGED <<sessions, request, rpc, peek, bounds, history>>

ApAttach(a) ==
  /\ apc[a] = "checked"
  /\ IF Open THEN granted' = a /\ Go(a, "done")
             ELSE granted' = granted /\ Go(a, "undo")
  /\ UNCHANGED <<sessions, denied, used, rpc, peek, bounds, history>>

ApUndo(a) ==
  /\ apc[a] = "undo"
  /\ s2' = [s2 EXCEPT ![a] = "dead"]
  /\ Go(a, "refused")
  /\ UNCHANGED <<s1, request, rpc, peek, bounds, history>>

ApCrash(a) ==
  /\ apc[a] \in {"created", "checked", "undo"}
  /\ crashes < Crashes
  /\ crashes' = crashes + 1
  /\ Go(a, "crashed")
  /\ UNCHANGED <<sessions, request, rpc, peek, failures, history>>

Deny ==
  /\ Open
  /\ denied' = TRUE
  /\ UNCHANGED <<sessions, granted, used, apc, rpc, peek, bounds, history>>

RevokeUser ==
  /\ ~ended
  /\ s1' = FALSE
  /\ s2' = [a \in Approvers |-> IF s2[a] = "live" THEN "dead" ELSE s2[a]]
  /\ ended' = TRUE
  /\ UNCHANGED <<request, apc, rpc, peek, bounds, late>>

To(r, to) == rpc' = [rpc EXCEPT ![r] = to]

RdRead(r) ==
  /\ rpc[r] = "idle"
  /\ granted # None
  /\ peek' = [peek EXCEPT ![r] = used]
  /\ To(r, IF s2[granted] = "live" THEN "read" ELSE "refused")
  /\ late' = IF s2[granted] = "live" THEN late ELSE late \cup {r}
  /\ UNCHANGED <<sessions, request, apc, bounds, ended>>

RdConsume(r) ==
  /\ rpc[r] = "read"
  /\ used' = TRUE
  /\ To(r, IF used THEN "reuse" ELSE "tokens")
  /\ UNCHANGED <<sessions, granted, denied, apc, peek, bounds, history>>

RdEnd(r) ==
  /\ rpc[r] = "reuse"
  /\ s2' = [s2 EXCEPT ![granted] = "dead"]
  /\ To(r, "refused")
  /\ UNCHANGED <<s1, request, apc, peek, bounds, history>>

RdEndFails(r) ==
  /\ rpc[r] = "reuse"
  /\ failures < Failures
  /\ failures' = failures + 1
  /\ To(r, "unavailable")
  /\ UNCHANGED <<sessions, request, apc, peek, crashes, history>>

Done == UNCHANGED vars

Next == \/ \E a \in Approvers : ApRead(a)
        \/ \E a \in Approvers : ApCreate(a)
        \/ \E a \in Approvers : ApCheck(a)
        \/ \E a \in Approvers : ApAttach(a)
        \/ \E a \in Approvers : ApUndo(a)
        \/ \E a \in Approvers : ApCrash(a)
        \/ Deny
        \/ RevokeUser
        \/ \E r \in Redeemers : RdRead(r)
        \/ \E r \in Redeemers : RdConsume(r)
        \/ \E r \in Redeemers : RdEnd(r)
        \/ \E r \in Redeemers : RdEndFails(r)
        \/ Done

Spec == Init /\ [][Next]_vars

TypeOK == /\ s1 \in BOOLEAN /\ s2 \in [Approvers -> {"none", "live", "dead"}]
          /\ granted \in Approvers \cup {None} /\ denied \in BOOLEAN /\ used \in BOOLEAN
          /\ apc \in [Approvers -> {"idle", "read", "created", "checked", "undo", "done", "refused", "crashed"}]
          /\ rpc \in [Redeemers -> {"idle", "read", "reuse", "tokens", "refused", "unavailable"}]
          /\ peek \in [Redeemers -> BOOLEAN] /\ late \in SUBSET Redeemers

\* Once RevokeUser returned, no approval that began with an older sign-in has a
\* live grant or can still make one.
NoGrantAfterRevoke == ended => \A a \in Approvers : apc[a] \in {"checked", "done"} => s2[a] # "live"
\* A code gives tokens once.
CodeOnce == Cardinality({r \in Redeemers : rpc[r] = "tokens"}) <= 1
\* A token request that comes after the grant has ended gets nothing.
NoTokensAfterEnd == \A r \in late : rpc[r] # "tokens"
\* A token request that is refused leaves no live grant behind: either it was dead
\* already, or the code was used before and the grant has ended.
ReuseEndsGrant == \A r \in Redeemers : rpc[r] = "refused" => s2[granted] # "live"
\* An approval succeeds only if its session is the request's grant, and one that
\* was refused leaves no live session.
OneGrant == \A a \in Approvers : /\ apc[a] = "done" => granted = a
                                 /\ apc[a] = "refused" => s2[a] # "live"
DenyHolds == denied => granted = None

RevokedBeforeCheck == ended /\ \E a \in Approvers : apc[a] = "created" /\ s2[a] = "live"
RevokedAfterCreate == \E a \in Approvers : apc[a] = "created" /\ s2[a] = "dead"
SecondApproval == \E a \in Approvers : apc[a] = "undo" /\ granted # None
DeniedMeanwhile == \E a \in Approvers : apc[a] = "undo" /\ denied
BothReadUnused == \E r \in Redeemers : rpc[r] = "reuse" /\ ~peek[r]
====
