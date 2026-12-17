---- MODULE PasswordChange ----
(* A login with a password while the password is being changed.

   A login with a code while the address is being changed has the same steps:
   read "hash" as the stored address and "password" as the code for it.

   Source: auth/login.go, PasswordLogin, CodeLogin, start and stillSame; the order that
   auth/README.md asks of a password change: store the new hash, then
   Kit.RevokeUser (auth/session.go, RevokeUser). Source read at 6fda6a2, which
   added SetPassword: stillSame now compares the whole account, which is "hash"
   here. SetPassword itself is in PasswordReset.tla.

   The login reads the hash (find), spends time in argon2, starts the session
   (Kit.Login), then reads the account again (find) and, unless the hash is
   the same, ends the new session and answers 401. The tokens leave only after
   that second read. The password change stores the new hash and then ends
   every session of the user that exists at that moment.

   Steps: Read1 and Read2 are the two finds, Create is Kit.Login, Decide is
   stillSame. StoreHash and RevokeUser are the two steps of the change. Each is
   one atomic step: a store write or read, a transaction.

   Assumptions: find reads the primary database, so Read2 sees a hash stored
   before it (read your writes); the README says so. One password change; the
   logins present the old password. RevokeUser ends the sessions that exist when
   it runs, and a session created after it is not ended by it. Not modelled: the
   check of the password itself (a login that reads the new hash is refused at
   once), a failing find (it ends the session as well), and the ID. *)
EXTENDS Naturals

CONSTANTS Logins  \* logins in progress at the same time

VARIABLES hash,     \* the stored hash: 0 the old password, 1 the new one
          cpc,      \* the password change: its next step
          lpc,      \* per login: its next step
          h1, h2,   \* per login: what the first and second find returned
          sess,     \* per login: its session, none, live or revoked
          answer    \* per login: none, sent (tokens left) or refused

vars == <<hash, cpc, lpc, h1, h2, sess, answer>>

LAfter == [read1 |-> "create", create |-> "read2", read2 |-> "decide"]
CFirst == "store"
CAfter == [store |-> "revoke", revoke |-> "done"]

Init == /\ hash = 0
        /\ cpc = CFirst
        /\ lpc = [l \in Logins |-> "read1"]
        /\ h1 = [l \in Logins |-> 0]
        /\ h2 = [l \in Logins |-> 0]
        /\ sess = [l \in Logins |-> "none"]
        /\ answer = [l \in Logins |-> "none"]

Read1(l) ==
  /\ lpc[l] = "read1"
  /\ h1' = [h1 EXCEPT ![l] = hash]
  /\ IF hash # 0
     THEN /\ lpc' = [lpc EXCEPT ![l] = "done"]
          /\ answer' = [answer EXCEPT ![l] = "refused"]
     ELSE /\ lpc' = [lpc EXCEPT ![l] = LAfter["read1"]]
          /\ UNCHANGED answer
  /\ UNCHANGED <<hash, cpc, h2, sess>>

Create(l) ==
  /\ lpc[l] = "create"
  /\ sess' = [sess EXCEPT ![l] = "live"]
  /\ lpc' = [lpc EXCEPT ![l] = LAfter["create"]]
  /\ UNCHANGED <<hash, cpc, h1, h2, answer>>

Read2(l) ==
  /\ lpc[l] = "read2"
  /\ h2' = [h2 EXCEPT ![l] = hash]
  /\ lpc' = [lpc EXCEPT ![l] = LAfter["read2"]]
  /\ UNCHANGED <<hash, cpc, h1, sess, answer>>

Decide(l) ==
  /\ lpc[l] = "decide"
  /\ lpc' = [lpc EXCEPT ![l] = "done"]
  /\ IF h2[l] # h1[l]
     THEN /\ sess' = [sess EXCEPT ![l] = "revoked"]
          /\ answer' = [answer EXCEPT ![l] = "refused"]
     ELSE /\ answer' = [answer EXCEPT ![l] = "sent"]
          /\ UNCHANGED sess
  /\ UNCHANGED <<hash, cpc, h1, h2>>

StoreHash ==
  /\ cpc = "store"
  /\ hash' = 1
  /\ cpc' = CAfter["store"]
  /\ UNCHANGED <<lpc, h1, h2, sess, answer>>

RevokeUser ==
  /\ cpc = "revoke"
  /\ sess' = [l \in Logins |-> IF sess[l] = "live" THEN "revoked" ELSE sess[l]]
  /\ cpc' = CAfter["revoke"]
  /\ UNCHANGED <<hash, lpc, h1, h2, answer>>

\* Everything is over: a stutter, so that the end is no deadlock.
Finished == /\ cpc = "done"
            /\ \A l \in Logins : lpc[l] = "done"
            /\ UNCHANGED vars

Next == \/ \E l \in Logins : Read1(l)
        \/ \E l \in Logins : Create(l)
        \/ \E l \in Logins : Read2(l)
        \/ \E l \in Logins : Decide(l)
        \/ StoreHash
        \/ RevokeUser
        \/ Finished

Spec == Init /\ [][Next]_vars

TypeOK == /\ hash \in {0, 1}
          /\ cpc \in {"store", "revoke", "done"}
          /\ lpc \in [Logins -> {"read1", "create", "read2", "decide", "done"}]
          /\ h1 \in [Logins -> {0, 1}]
          /\ h2 \in [Logins -> {0, 1}]
          /\ sess \in [Logins -> {"none", "live", "revoked"}]
          /\ answer \in [Logins -> {"none", "sent", "refused"}]

\* The password is changed and the login request is over: no session of the old
\* password is live. A session that stays live belongs to a login that read the old hash.
NoOldSessionAfterChange ==
  (cpc = "done" /\ \A l \in Logins : lpc[l] = "done")
    => \A l \in Logins : ~(sess[l] = "live" /\ h1[l] = 0)

\* Tokens leave only when the second read agrees with the first.
SentOnlyIfUnchanged == \A l \in Logins : answer[l] = "sent" => h2[l] = h1[l]

\* A login that the check ended, and a change that finished.
EndedByCheck == \E l \in Logins : sess[l] = "revoked" /\ answer[l] = "refused" /\ h1[l] = 0
Changed == cpc = "done"
====
