---- MODULE PasswordReset ----
(* A new password set with an e-mail code, while other requests for the same code,
   logins and the removal of the address from the account are in progress.

   Source: auth/login.go, SetPassword, checkCode, CodeLogin, PasswordLogin, start,
   stillOpens and replaceOldHash; auth/emailcode.go, slot; auth/session.go, RevokeUser.
   Source read at bba6a3d, with the identities change of the commit after it.

   An account is the address it was found by (find is asked for the e-mail identity that
   was typed and returns the one the account holds, as stored) and its password hash. One code was issued for the account
   as it was at the start, <<0, 0>>, and mailed to address 0; whoever reads that mailbox
   may use it at any time. A check accepts it when the record it looks for is the one the
   code was issued under (slot: everything about the account goes into its name).

   Steps of a reset: Find reads the account; CheckCode is Codes.check on what Find
   returned; Store is the conditional UPDATE of StorePassword; EndSessions is
   RevokeUser. Store may commit and still return an error (a lost connection), and
   RevokeUser may fail; the answer is then an error. Steps of a login: Read1 is find
   with the check of the old password or of the code, Create is Kit.Login, Read2 and
   Decide are the second look of start: a login with a code wants the same account, one
   with the password the same account or one that the password still opens. Replace is
   replaceOldHash: a login with the password stores an argon2id hash of it, in the same
   conditional UPDATE, if the account has a hash of an old format. The removal of the
   address is the service's own (auth/README.md, "Adding and removing an identity"):
   remove it, then RevokeUser. For find, an account that no longer holds the address, or
   another account that holds it now, is an account with another address, so the model
   has it as a change of the address. Each step is one
   statement or transaction of the database.

   Assumptions: find reads the primary database; StorePassword compares the whole
   account in the UPDATE that stores, as its comment asks; two hashes are never equal
   (argon2id salts them). Replace may store nothing, whatever the reason. A reset sets
   another password than the old one: after one to the same password a login in progress
   with it may stay, as a new one would pass. The change of the address is unconditional
   here and compares the account in the README, which allows less. Not modelled: how often a code is accepted (EmailCode has it;
   here it is accepted any number of times, which allows more), the limits, which
   count on the account's ID, the ID, which is compared like the address, a server that dies between
   Store and RevokeUser, which leaves the old sessions like a failed RevokeUser does, and
   the second reset with a new code that ends them; a missing account, which is refused after
   the check; a failing Revoke in start, which
   leaves a session whose tokens nobody has got. *)
EXTENDS Naturals

CONSTANTS Resets,      \* requests that present the code for a new password: 1..n
          PwLogins,    \* logins with the old password
          CodeLogins,  \* logins with the code
          AddressMoves, \* whether the service changes the address
          Faults,      \* whether Store and RevokeUser may fail
          OldFormat    \* whether the account starts with a hash of an old format

VARIABLES acct,     \* the stored account, <<address, hash>>
          rpc, rwas, rerr, \* per reset: next step, what Find returned, an error so far
          ranswer,  \* per reset: none, ok, invalid or error
          wrong,    \* resets that stored a password for an account the code was not for
          apc,      \* the change of the address: its next step
          lpc, l1, l2, sess, lanswer, \* per login, as in PasswordChange
          unrevoked \* a RevokeUser failed

reset == <<rpc, rwas, rerr, ranswer, wrong>>
login == <<lpc, l1, l2, sess, lanswer>>
vars == <<acct, reset, apc, login, unrevoked>>

Logins == PwLogins \cup CodeLogins
Issued == <<0, 0>>            \* the account the code was issued for
Replaced == 9                 \* the argon2id hash that replaced hash 0; 1..n are the resets
Opens(h) == h \in {0, Replaced} \* CheckPassword with the old password
Person(a) == <<a[1], IF Opens(a[2]) THEN 0 ELSE a[2]>> \* the account without the format
Slot(a) == a                  \* what the name of the record is made of
Accepted(a) == Slot(a) = Slot(Issued)
Same(a, b) == a = b           \* the comparison of the UPDATE
Unchanged(a, b) == a = b      \* the second look of a login with a code
StillOpens(a, b) == a = b \/ (a[1] = b[1] /\ Opens(b[2])) \* and of one with the password

RAfter == [check |-> "store", store |-> "revoke", revoke |-> "done"]
RError == "revoke"            \* the step after a Store that returned an error
AFirst == "store"
AAfter == [store |-> "revoke", revoke |-> "done"]

Init == /\ acct = Issued
        /\ rpc = [r \in Resets |-> "find"]
        /\ rwas = [r \in Resets |-> Issued]
        /\ rerr = [r \in Resets |-> FALSE]
        /\ ranswer = [r \in Resets |-> "none"]
        /\ wrong = {}
        /\ apc = IF AddressMoves THEN AFirst ELSE "done"
        /\ lpc = [l \in Logins |-> "read1"]
        /\ l1 = [l \in Logins |-> Issued]
        /\ l2 = [l \in Logins |-> Issued]
        /\ sess = [l \in Logins |-> "none"]
        /\ lanswer = [l \in Logins |-> "none"]
        /\ unrevoked = FALSE

Find(r) ==
  /\ rpc[r] = "find"
  /\ rwas' = [rwas EXCEPT ![r] = acct]
  /\ rpc' = [rpc EXCEPT ![r] = "check"]
  /\ UNCHANGED <<acct, rerr, ranswer, wrong, apc, login, unrevoked>>

CheckCode(r) ==
  /\ rpc[r] = "check"
  /\ IF Accepted(rwas[r])
     THEN /\ rpc' = [rpc EXCEPT ![r] = RAfter["check"]]
          /\ UNCHANGED ranswer
     ELSE /\ rpc' = [rpc EXCEPT ![r] = "done"]
          /\ ranswer' = [ranswer EXCEPT ![r] = "invalid"]
  /\ UNCHANGED <<acct, rwas, rerr, wrong, apc, login, unrevoked>>

Store(r) ==
  /\ rpc[r] = "store"
  /\ IF Same(acct, rwas[r])
     THEN /\ acct' = <<acct[1], r>>
          /\ wrong' = IF acct = Issued THEN wrong ELSE wrong \cup {r}
          /\ \/ /\ rpc' = [rpc EXCEPT ![r] = RAfter["store"]]
                /\ UNCHANGED rerr
             \/ /\ Faults
                /\ rpc' = [rpc EXCEPT ![r] = RError]
                /\ rerr' = [rerr EXCEPT ![r] = TRUE]
          /\ UNCHANGED ranswer
     ELSE /\ rpc' = [rpc EXCEPT ![r] = "done"]
          /\ ranswer' = [ranswer EXCEPT ![r] = "invalid"]
          /\ UNCHANGED <<acct, wrong, rerr>>
  /\ UNCHANGED <<rwas, apc, login, unrevoked>>

Ended == [l \in Logins |-> IF sess[l] = "live" THEN "revoked" ELSE sess[l]]

EndSessions(r) ==
  /\ rpc[r] = "revoke"
  /\ rpc' = [rpc EXCEPT ![r] = RAfter["revoke"]]
  /\ \/ /\ sess' = Ended
        /\ ranswer' = [ranswer EXCEPT ![r] = IF rerr[r] THEN "error" ELSE "ok"]
        /\ UNCHANGED unrevoked
     \/ /\ Faults
        /\ unrevoked' = TRUE
        /\ ranswer' = [ranswer EXCEPT ![r] = "error"]
        /\ UNCHANGED sess
  /\ UNCHANGED <<acct, rwas, rerr, wrong, apc, lpc, l1, l2, lanswer>>

StoreAddress ==
  /\ apc = "store"
  /\ acct' = <<1, acct[2]>>
  /\ apc' = AAfter["store"]
  /\ UNCHANGED <<reset, login, unrevoked>>

EndSessionsOfAddress ==
  /\ apc = "revoke"
  /\ sess' = Ended
  /\ apc' = AAfter["revoke"]
  /\ UNCHANGED <<acct, reset, lpc, l1, l2, lanswer, unrevoked>>

Read1(l) ==
  /\ lpc[l] = "read1"
  /\ l1' = [l1 EXCEPT ![l] = acct]
  /\ IF IF l \in CodeLogins THEN Accepted(acct) ELSE Opens(acct[2])
     THEN /\ lpc' = [lpc EXCEPT ![l] = "create"]
          /\ UNCHANGED lanswer
     ELSE /\ lpc' = [lpc EXCEPT ![l] = "done"]
          /\ lanswer' = [lanswer EXCEPT ![l] = "refused"]
  /\ UNCHANGED <<acct, reset, apc, l2, sess, unrevoked>>

Create(l) ==
  /\ lpc[l] = "create"
  /\ sess' = [sess EXCEPT ![l] = "live"]
  /\ lpc' = [lpc EXCEPT ![l] = "read2"]
  /\ UNCHANGED <<acct, reset, apc, l1, l2, lanswer, unrevoked>>

Read2(l) ==
  /\ lpc[l] = "read2"
  /\ l2' = [l2 EXCEPT ![l] = acct]
  /\ lpc' = [lpc EXCEPT ![l] = "decide"]
  /\ UNCHANGED <<acct, reset, apc, l1, sess, lanswer, unrevoked>>

Decide(l) ==
  /\ lpc[l] = "decide"
  /\ IF IF l \in CodeLogins THEN Unchanged(l1[l], l2[l]) ELSE StillOpens(l1[l], l2[l])
     THEN /\ IF l \in PwLogins /\ OldFormat /\ l1[l][2] = 0
             THEN /\ lpc' = [lpc EXCEPT ![l] = "replace"]
                  /\ UNCHANGED lanswer
             ELSE /\ lpc' = [lpc EXCEPT ![l] = "done"]
                  /\ lanswer' = [lanswer EXCEPT ![l] = "sent"]
          /\ UNCHANGED sess
     ELSE /\ lpc' = [lpc EXCEPT ![l] = "done"]
          /\ sess' = [sess EXCEPT ![l] = "revoked"]
          /\ lanswer' = [lanswer EXCEPT ![l] = "refused"]
  /\ UNCHANGED <<acct, reset, apc, l1, l2, unrevoked>>

Replace(l) ==
  /\ lpc[l] = "replace"
  /\ lpc' = [lpc EXCEPT ![l] = "done"]
  /\ lanswer' = [lanswer EXCEPT ![l] = "sent"]
  /\ \/ acct' = IF Same(acct, l1[l]) THEN <<acct[1], Replaced>> ELSE acct
     \/ UNCHANGED acct
  /\ UNCHANGED <<reset, apc, l1, l2, sess, unrevoked>>

AllDone == /\ apc = "done"
           /\ \A r \in Resets : rpc[r] = "done"
           /\ \A l \in Logins : lpc[l] = "done"

\* Everything is over: a stutter, so that the end is no deadlock.
Finished == AllDone /\ UNCHANGED vars

Next == \/ \E r \in Resets : Find(r)
        \/ \E r \in Resets : CheckCode(r)
        \/ \E r \in Resets : Store(r)
        \/ \E r \in Resets : EndSessions(r)
        \/ StoreAddress
        \/ EndSessionsOfAddress
        \/ \E l \in Logins : Read1(l)
        \/ \E l \in Logins : Create(l)
        \/ \E l \in Logins : Read2(l)
        \/ \E l \in Logins : Decide(l)
        \/ \E l \in Logins : Replace(l)
        \/ Finished

Spec == Init /\ [][Next]_vars

Accounts == {0, 1} \X ({0, Replaced} \cup Resets)

TypeOK == /\ acct \in Accounts
          /\ rpc \in [Resets -> {"find", "check", "store", "revoke", "done"}]
          /\ rwas \in [Resets -> Accounts]
          /\ rerr \in [Resets -> BOOLEAN]
          /\ ranswer \in [Resets -> {"none", "ok", "invalid", "error"}]
          /\ wrong \subseteq Resets
          /\ apc \in {"store", "revoke", "done"}
          /\ lpc \in [Logins -> {"read1", "create", "read2", "decide", "replace", "done"}]
          /\ l1 \in [Logins -> Accounts]
          /\ l2 \in [Logins -> Accounts]
          /\ sess \in [Logins -> {"none", "live", "revoked"}]
          /\ lanswer \in [Logins -> {"none", "sent", "refused"}]
          /\ unrevoked \in BOOLEAN

\* A code sets a password only while the account is the one it was mailed for: not
\* after the address changed, not after the password changed, and so only once.
OnlyForItsAccount == wrong = {}

\* Once everything is over, whoever signed in to the account as it was before a change
\* is out, unless ending the sessions failed, and then no success was reported.
NoOldSession == AllDone /\ ~unrevoked => \A l \in Logins : sess[l] = "live" => Person(l1[l]) = Person(acct)

\* A login passes only with the code of the account as it is, or with its password.
LoginUsesCurrentCredentials ==
  \A l \in Logins : lpc[l] \in {"create", "read2", "decide", "replace"} \/ lanswer[l] = "sent"
    => IF l \in CodeLogins THEN l1[l] = Issued ELSE Opens(l1[l][2])

\* A login is refused only because something changed. Another hash of the same password is
\* no reason to refuse the password; it is one to refuse the code.
RefusedOnlyByAChange ==
  \A l \in Logins : lanswer[l] = "refused"
    => IF l \in CodeLogins THEN acct # Issued ELSE Person(acct) # Issued

\* A new password stays, also one whose request ended with an error: no step brings the
\* old one back.
NewPasswordStays == [][~Opens(acct[2]) => ~Opens(acct'[2])]_vars

\* A success means that the new password was stored, and stays, and that no step failed.
OkMeansDone == \A r \in Resets : ranswer[r] = "ok" => ~rerr[r] /\ ~Opens(acct[2])

\* If RevokeUser fails in a request, that request does not report success.
FailureIsReported == AllDone /\ unrevoked => \E r \in Resets : ranswer[r] = "error"

RefusedByStore == \E r \in Resets : ranswer[r] = "invalid" /\ rwas[r] = Issued
LoginEnded == \E l \in Logins : lanswer[l] = "refused" /\ sess[l] = "revoked"
\* The price of replacing a hash: a code that was sent before it is dead.
ResetRefusedByReplace == \E r \in Resets : ranswer[r] = "invalid" /\ rwas[r] = Issued /\ acct[2] = Replaced
CodeLoginEndedByReplace == \E l \in CodeLogins : sess[l] = "revoked" /\ lanswer[l] = "refused" /\ acct = <<0, Replaced>>
LostCommit == \E r \in Resets : rerr[r] /\ ranswer[r] = "error" /\ ~unrevoked
====
