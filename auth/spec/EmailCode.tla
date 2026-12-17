---- MODULE EmailCode ----
(* E-mail login codes for one account: clients issue and check codes against
   one redis record.

   Source: docs/superpowers/specs/2026-12-17-auth-kit-design.md, "E-mail
   codes", and Task 2 of docs/superpowers/plans/2026-12-17-auth-kit.md.
   Source read at 23d6ebb: auth/emailcode.go lines 37-49 (issueScript, Issue),
   58-77 (recordScript, Record), 133-148 (Codes.Issue), 150-176 (Codes.Check,
   with the limits that the model leaves out), 182-192 (read, the Read step),
   194-205 (record, the Record step). The change at 23d6ebb (limits counted in
   one script that stops at the first refusal; the record key now comes from
   accountKey, which adds the brand prefix) touches only the limits and the
   name of the record: the scripts and the steps are as they were at 478decd,
   where the comparison with the model found no difference, so the TLC matrix
   and mutations were not rerun.
   Covers: Codes.Issue, Codes.Check and the redis record of one account.

   The steps are the atomic units of the design:
   - Issue is one Lua script. It keeps a live code (its nonce and its wrong
     checks) and only renews the expiry. If the code is expired, used or
     killed, it writes a new nonce with no wrong checks.
   - Check is a plain read of the nonce (Read), a comparison in Go, and one
     Lua script (Record) that decides and stores the outcome. Anything can
     happen between the two. Only Record yields an answer; if redis fails in
     between (Fail), the caller gets a 503, which says nothing about the guess.

   Decisions the design left open, agreed on 2026-12-17:
   - Issuing again after a kill makes a new code. The login limits bound the
     total number of guesses.
   - "Accepted once more" means one more time, so twice in total.
   - Issuing again after a use replaces the used code at once, even inside the
     reuse window.
   - The reuse window does not prolong the expiry.

   An answer that is lost after Record leaves the same state as one that
   arrives. The retry of a lost acceptance is then the second and last one.

   What the code must do for this model to describe it: Record writes nothing
   when the record is gone. A command such as HINCRBY would make a new record
   without an expiry.

   Assumptions: one clock, the one of redis, for the expiry and the window;
   redis loses no acknowledged write (a failover that does can revive a code);
   two nonces never give the same six digits. A guess is the code of some
   nonce made so far, or NoCode, digits that were never sent.
   Not modelled: the issue and check limits, which only refuse more requests;
   a check that finds no record, which is refused without a second step;
   other accounts, whose records share nothing.

   Sizes: EmailCode.matrix has the runs that are repeated. One larger run
   (MaxWrong=2 TTL=3 Window=1 MaxTime=5 MaxNonce=3, two clients) passed once on
   2026-12-17 with 18128181 states in 502 s, before IssuedCodeWorks was added,
   and is left out for its time; its two wrong checks and its three codes are
   now in separate runs. *)
EXTENDS Naturals, TLC

CONSTANTS Clients,  \* who issues and checks
          MaxWrong, \* wrong checks that kill a code; 5 in the design
          TTL,      \* life of a code
          Window,   \* time in which a used code is accepted once more
          MaxTime,  \* bound on the clock
          MaxNonce  \* bound on the codes made

VARIABLES now,
          rec,        \* the redis record
          pc, guess, seen,  \* per client: its check in progress
          \* History, which no step reads. It repeats in terms of answers what
          \* the record says in terms of fields, so that a wrong field shows.
          answered,   \* per nonce: wrong answers given while it was current
          validUntil, \* per nonce: TTL after it was last issued
          firstUse,   \* per nonce: time of its first acceptance, or None
          uses,       \* per nonce: how often it was accepted
          replaced,   \* used nonces that a new code replaced
          bad         \* what went wrong: "accepted dead", "refused live", "issued dead"

\* Nothing tells one client from another.
Perms == Permutations(Clients)

client == <<pc, guess, seen>>
history == <<answered, validUntil, firstUse, uses, replaced, bad>>
vars == <<now, rec, client, history>>

Nonces == 1..MaxNonce
NoNonce == 0
NoCode == 0
None == MaxTime + 1

Empty == [nonce |-> NoNonce, wrong |-> 0, expires |-> 0, used |-> None, uses |-> 0]

Init == /\ now = 0
        /\ rec = Empty
        /\ pc = [c \in Clients |-> "idle"]
        /\ guess = [c \in Clients |-> NoCode]
        /\ seen = [c \in Clients |-> NoNonce]
        /\ answered = [n \in Nonces |-> 0]
        /\ validUntil = [n \in Nonces |-> 0]
        /\ firstUse = [n \in Nonces |-> None]
        /\ uses = [n \in Nonces |-> 0]
        /\ replaced = {}
        /\ bad = {}

Exists == rec.nonce # NoNonce /\ now < rec.expires
Killed == rec.wrong >= MaxWrong
Used == rec.used # None

\* Issue: one script.
Keep == /\ rec' = [rec EXCEPT !.expires = now + TTL]
        /\ validUntil' = [validUntil EXCEPT ![rec.nonce] = now + TTL]
        /\ UNCHANGED replaced
Replace == /\ rec.nonce < MaxNonce
           /\ rec' = [Empty EXCEPT !.nonce = rec.nonce + 1, !.expires = now + TTL]
           /\ validUntil' = [validUntil EXCEPT ![rec.nonce + 1] = now + TTL]
           /\ replaced' = {n \in Nonces : uses[n] > 0}
Issue(c) ==
  /\ pc[c] = "idle"
  /\ IF Exists /\ ~Killed /\ ~Used THEN Keep ELSE Replace
  /\ bad' = bad \cup (IF answered[rec'.nonce] >= MaxWrong \/ uses[rec'.nonce] > 0 THEN {"issued dead"} ELSE {})
  /\ UNCHANGED <<now, client, answered, firstUse, uses>>

\* Check, first half: read the nonce.
Read(c, g) ==
  /\ pc[c] = "idle"
  /\ Exists
  /\ g <= rec.nonce
  /\ guess' = [guess EXCEPT ![c] = g]
  /\ seen' = [seen EXCEPT ![c] = rec.nonce]
  /\ pc' = [pc EXCEPT ![c] = "compared"]
  /\ UNCHANGED <<now, rec, history>>

Finish(c) == /\ pc' = [pc EXCEPT ![c] = "idle"]
             /\ guess' = [guess EXCEPT ![c] = NoCode]
             /\ seen' = [seen EXCEPT ![c] = NoNonce]

Dead(n) == \/ n = NoCode
           \/ now >= validUntil[n]
           \/ answered[n] >= MaxWrong
           \/ n \in replaced
           \/ uses[n] >= 2
           \/ uses[n] = 1 /\ now > firstUse[n] + Window

Right(c) == guess[c] = seen[c]
Acceptable == \/ ~Used
              \/ rec.uses < 2 /\ now <= rec.used + Window

Refused(c) == bad' = bad \cup (IF Dead(guess[c]) THEN {} ELSE {"refused live"})

\* Check, second half: the script that decides.
Accept(c) ==
  /\ rec' = [rec EXCEPT !.used = IF Used THEN @ ELSE now, !.uses = @ + 1]
  /\ bad' = bad \cup (IF Dead(guess[c]) THEN {"accepted dead"} ELSE {})
  /\ firstUse' = [firstUse EXCEPT ![guess[c]] = IF @ = None THEN now ELSE @]
  /\ uses' = [uses EXCEPT ![guess[c]] = @ + 1]
  /\ UNCHANGED answered
Miss(c) ==
  /\ rec' = [rec EXCEPT !.wrong = @ + 1]
  /\ answered' = [answered EXCEPT ![seen[c]] = @ + 1]
  /\ Refused(c)
  /\ UNCHANGED <<firstUse, uses>>
\* Replaced, expired, killed or used up: refused without a trace. The history
\* counts a wrong guess against a live code even here, where none should be.
Refuse(c) ==
  /\ answered' = IF rec.nonce = seen[c] /\ ~Right(c) /\ Exists /\ ~Killed
                 THEN [answered EXCEPT ![seen[c]] = @ + 1] ELSE answered
  /\ Refused(c)
  /\ UNCHANGED <<rec, firstUse, uses>>
Record(c) ==
  /\ pc[c] = "compared"
  /\ IF ~Exists \/ rec.nonce # seen[c] \/ Killed THEN Refuse(c)
     ELSE IF ~Right(c) THEN Miss(c)
     ELSE IF Acceptable THEN Accept(c)
     ELSE Refuse(c)
  /\ Finish(c)
  /\ UNCHANGED <<now, validUntil, replaced>>

\* redis fails between the two halves: 503.
Fail(c) ==
  /\ pc[c] = "compared"
  /\ Finish(c)
  /\ UNCHANGED <<now, rec, history>>

Tick ==
  /\ now < MaxTime
  /\ now' = now + 1
  /\ UNCHANGED <<rec, client, history>>

Done == now = MaxTime /\ UNCHANGED vars

Next == \/ \E c \in Clients : Issue(c)
        \/ \E c \in Clients : \E g \in 0..MaxNonce : Read(c, g)
        \/ \E c \in Clients : Record(c)
        \/ \E c \in Clients : Fail(c)
        \/ Tick
        \/ Done

Spec == Init /\ [][Next]_vars

TypeOK == /\ now \in 0..MaxTime
          /\ rec.nonce \in 0..MaxNonce /\ rec.wrong \in 0..MaxWrong
          /\ rec.expires \in 0..(MaxTime + TTL) /\ rec.used \in 0..None /\ rec.uses \in 0..2
          /\ pc \in [Clients -> {"idle", "compared"}]
          /\ guess \in [Clients -> 0..MaxNonce] /\ seen \in [Clients -> 0..MaxNonce]

\* A code never gets more than MaxWrong wrong answers, however often it is issued again.
FiveGuessesPerCode == \A n \in Nonces : answered[n] <= MaxWrong
\* No acceptance of a code that expired, got MaxWrong wrong answers, was
\* replaced after its use, was accepted twice, or was first accepted longer
\* than Window ago.
DeadCodeStaysDead == "accepted dead" \notin bad
\* The right code is refused only for one of those reasons. So a code from an
\* earlier mail still works after issuing again.
LiveCodeAccepted == "refused live" \notin bad
\* The code that Issue returns, and that the service mails, is neither killed
\* nor used.
IssuedCodeWorks == "issued dead" \notin bad

\* States the properties depend on.
IssuedAfterKill == rec.nonce = 2 /\ answered[1] = MaxWrong
AcceptedAgain == rec.uses = 2
KilledBetween == \E c \in Clients : pc[c] = "compared" /\ Right(c) /\ rec.nonce = seen[c] /\ Killed
ReplacedBetween == \E c \in Clients : pc[c] = "compared" /\ Right(c) /\ rec.nonce # seen[c]
AcceptedAfterReissue == firstUse[1] # None /\ firstUse[1] >= TTL
====
