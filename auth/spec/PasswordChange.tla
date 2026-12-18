---- MODULE PasswordChange ----
(* A login with a password while the password is being changed, and while other logins
   replace a hash of an old format.

   Source: auth/login.go, PasswordLogin, CodeLogin, start, stillOpens, replaceOldHash;
   auth/password.go, CheckPassword and outdated; the order that auth/README.md asks of a
   password change: store the new hash, then Kit.RevokeUser (auth/session.go,
   RevokeUser). Source read at bba6a3d, with the identities change of the commit after it. SetPassword itself is in PasswordReset.tla.

   The login reads the hash (find) and checks the password, starts the session
   (Kit.Login), then reads the account again (find). When the hash is another one, it
   checks the password once more, against that one: a login of the same user may have
   replaced an old hash meanwhile. If the password does not open the account any more,
   it ends the new session and answers 401. Otherwise, if the hash it read first is of
   the old format, it stores an argon2id hash of the password, with the condition that
   the hash is still that one (StorePassword), and the tokens leave. The password change
   stores its hash without a condition and then ends every session of the user that
   exists at that moment.

   Steps: Read1 and Read2 are the two finds, Create is Kit.Login, Decide is stillOpens
   with the end of the session, Replace is the UPDATE of StorePassword. StoreHash and
   RevokeUser are the two steps of the change. Each is one atomic step: a store write or
   read, a transaction.

   A hash is <<password, format>>: password 0 is the old one and 1 the new one, format 0
   is bcrypt or PBKDF2, and any other number is an argon2id hash, a different one for each
   login that makes one, because of the salt.

   Assumptions: find reads the primary database, so Read2 sees a hash stored before it
   (read your writes); the README says so. One password change, to another password; the
   logins present the old one. RevokeUser ends the sessions that exist when it runs, and a
   session created after it is not ended by it. Replace may fail: without storing, or after
   it stored (a lost connection); the login ignores that. A password check answers right:
   not modelled are the other passwords that a hash of an old format opens for, of more than
   72 bytes or with a NUL, which outdated leaves alone. Not modelled either: a failing find (it ends the session as
   well), the rest of the account, which is compared as before (PasswordReset.tla has the
   address), and a login with a code. It has the same steps, but it knows no password, so
   its Decide wants the same account: it is refused when Replace comes between its reads,
   which PasswordReset.tla shows. *)
EXTENDS Naturals

CONSTANTS Logins,   \* logins in progress at the same time: 1..n
          OldFormat \* whether the account starts with a hash of the old format

VARIABLES hash,     \* the stored hash, <<password, format>>
          cpc,      \* the password change: its next step
          lpc,      \* per login: its next step
          h1, h2,   \* per login: what the first and second find returned
          sess,     \* per login: its session, none, live or revoked
          answer,   \* per login: none, sent (tokens left) or refused
          lost      \* logins whose Replace failed

vars == <<hash, cpc, lpc, h1, h2, sess, answer, lost>>

First == <<0, IF OldFormat THEN 0 ELSE 100>>
New == <<1, 101>>
Opens(h) == h[1] = 0          \* CheckPassword with the old password
Outdated(h) == h[2] = 0
StillOpens(was, now) == now = was \/ Opens(now)
Same(a, b) == a = b           \* the comparison of the UPDATE

LAfter == [read1 |-> "create", create |-> "read2", read2 |-> "decide"]
LSent == "replace"            \* the step after a Decide that lets the login pass
CFirst == "store"
CAfter == [store |-> "revoke", revoke |-> "done"]

Init == /\ hash = First
        /\ cpc = CFirst
        /\ lpc = [l \in Logins |-> "read1"]
        /\ h1 = [l \in Logins |-> First]
        /\ h2 = [l \in Logins |-> First]
        /\ sess = [l \in Logins |-> "none"]
        /\ answer = [l \in Logins |-> "none"]
        /\ lost = {}

Read1(l) ==
  /\ lpc[l] = "read1"
  /\ h1' = [h1 EXCEPT ![l] = hash]
  /\ IF ~Opens(hash)
     THEN /\ lpc' = [lpc EXCEPT ![l] = "done"]
          /\ answer' = [answer EXCEPT ![l] = "refused"]
     ELSE /\ lpc' = [lpc EXCEPT ![l] = LAfter["read1"]]
          /\ UNCHANGED answer
  /\ UNCHANGED <<hash, cpc, h2, sess, lost>>

Create(l) ==
  /\ lpc[l] = "create"
  /\ sess' = [sess EXCEPT ![l] = "live"]
  /\ lpc' = [lpc EXCEPT ![l] = LAfter["create"]]
  /\ UNCHANGED <<hash, cpc, h1, h2, answer, lost>>

Read2(l) ==
  /\ lpc[l] = "read2"
  /\ h2' = [h2 EXCEPT ![l] = hash]
  /\ lpc' = [lpc EXCEPT ![l] = LAfter["read2"]]
  /\ UNCHANGED <<hash, cpc, h1, sess, answer, lost>>

Decide(l) ==
  /\ lpc[l] = "decide"
  /\ IF StillOpens(h1[l], h2[l])
     THEN /\ lpc' = [lpc EXCEPT ![l] = IF Outdated(h1[l]) THEN LSent ELSE "answer"]
          /\ UNCHANGED <<sess, answer>>
     ELSE /\ lpc' = [lpc EXCEPT ![l] = "done"]
          /\ sess' = [sess EXCEPT ![l] = "revoked"]
          /\ answer' = [answer EXCEPT ![l] = "refused"]
  /\ UNCHANGED <<hash, cpc, h1, h2, lost>>

Replace(l) ==
  /\ lpc[l] = "replace"
  /\ lpc' = [lpc EXCEPT ![l] = "answer"]
  /\ \/ /\ hash' = IF Same(hash, h1[l]) THEN <<0, l>> ELSE hash
        /\ lost' \in {lost, lost \cup {l}}
     \/ /\ lost' = lost \cup {l}
        /\ UNCHANGED hash
  /\ UNCHANGED <<cpc, h1, h2, sess, answer>>

Answer(l) ==
  /\ lpc[l] = "answer"
  /\ lpc' = [lpc EXCEPT ![l] = "done"]
  /\ answer' = [answer EXCEPT ![l] = "sent"]
  /\ UNCHANGED <<hash, cpc, h1, h2, sess, lost>>

StoreHash ==
  /\ cpc = "store"
  /\ hash' = New
  /\ cpc' = CAfter["store"]
  /\ UNCHANGED <<lpc, h1, h2, sess, answer, lost>>

RevokeUser ==
  /\ cpc = "revoke"
  /\ sess' = [l \in Logins |-> IF sess[l] = "live" THEN "revoked" ELSE sess[l]]
  /\ cpc' = CAfter["revoke"]
  /\ UNCHANGED <<hash, lpc, h1, h2, answer, lost>>

\* Everything is over: a stutter, so that the end is no deadlock.
Finished == /\ cpc = "done"
            /\ \A l \in Logins : lpc[l] = "done"
            /\ UNCHANGED vars

Next == \/ \E l \in Logins : Read1(l)
        \/ \E l \in Logins : Create(l)
        \/ \E l \in Logins : Read2(l)
        \/ \E l \in Logins : Decide(l)
        \/ \E l \in Logins : Replace(l)
        \/ \E l \in Logins : Answer(l)
        \/ StoreHash
        \/ RevokeUser
        \/ Finished

Spec == Init /\ [][Next]_vars

Hashes == ({0} \X ({0, 100} \cup Logins)) \cup {New}

TypeOK == /\ hash \in Hashes
          /\ cpc \in {"store", "revoke", "done"}
          /\ lpc \in [Logins -> {"read1", "create", "read2", "decide", "replace", "answer", "done"}]
          /\ h1 \in [Logins -> Hashes]
          /\ h2 \in [Logins -> Hashes]
          /\ sess \in [Logins -> {"none", "live", "revoked"}]
          /\ answer \in [Logins -> {"none", "sent", "refused"}]
          /\ lost \subseteq Logins

\* The password is changed and the login requests are over: no session of the old
\* password is live. A session that stays live belongs to a login that read the old hash.
NoOldSessionAfterChange ==
  (cpc = "done" /\ \A l \in Logins : lpc[l] = "done")
    => \A l \in Logins : ~(sess[l] = "live" /\ Opens(h1[l]))

\* Tokens leave only when the password opens the account as the second read found it.
SentOnlyIfStillOpen == \A l \in Logins : answer[l] = "sent" => Opens(h2[l])

\* Only a change of the password refuses a login with the right password: neither its own
\* new hash nor the one of another login, nor a Replace that failed.
RefusedOnlyByAChange == \A l \in Logins : answer[l] = "refused" => cpc # CFirst

\* Once the new password is stored it stays, whatever a login with the old one writes.
NewPasswordStays == cpc # CFirst => hash = New

\* A hash is written over only while it is of the old format: once, and so a login that
\* comes later finds the same one.
ReplacedOnce == [][hash' # hash => Outdated(hash) \/ hash' = New]_vars

\* A login that the check ended, and a change that finished.
EndedByCheck == \E l \in Logins : sess[l] = "revoked" /\ answer[l] = "refused" /\ Opens(h1[l])
Changed == cpc = "done"
\* A login whose second read found the hash that another one had made, and passed.
ForgaveAnotherHash == \E l \in Logins : answer[l] = "sent" /\ h2[l] # h1[l]
\* A login that passed although its Replace failed, with the old hash still there.
PassedWithoutReplacing == \E l \in Logins : answer[l] = "sent" /\ l \in lost /\ Outdated(hash)
\* A login about to replace the old hash, with the new password already stored.
ReplaceComesLate == \E l \in Logins : lpc[l] = "replace" /\ hash = New
====
