---- MODULE CodeLimits ----
(* The limits on checking codes: can one address use up the checks of an account, so
   that its user cannot sign in from another address?

   Source: auth/emailcode.go, the constants checkPerAcctIP, checkPerIP and checkPerAcct
   and Codes.check; auth/limiter.go, countScript and count. Source read at 6fda6a2;
   since then checkPerAcctIP is written as a third of checkPerAcct.

   A check runs countScript, one atomic step, over three counters in this order: account
   and IP, IP, account. It stops at the first one that is over its limit, so the ones
   behind it do not count the check. A counter's window starts with its first hit and
   the counter is gone when the window ends (INCR, then EXPIRE on the first).

   One attacker, with one address, and the user, with another one, check codes of one
   account at any time. Assumptions: the clock of redis; redis loses no counter.
   Counters stop at one over the limit, which changes nothing that can be seen. Not
   modelled: asking for codes, where one address can use up an account's 5 an hour (the
   README says so); the attacker's checks of other accounts, which only use up their own limit
   per IP; users behind the attacker's address (a shared NAT), who share its limits;
   attackers with several addresses, who can use up an account's checks: the limits only
   make that dearer. *)
EXTENDS Naturals

CONSTANTS PerAcctIP, PerIP, PerAcct, \* the limits
          Day, Hour,  \* the windows: Day for both account counters, Hour for the IP
          UserChecks, \* how many checks the user makes
          MaxTime

VARIABLES now,
          ai, ip, ac,   \* the attacker's account+IP and IP counters, the account's counter
          uai,          \* the user's account+IP counter
          left,         \* checks that the user still makes
          userRefused,  \* a limit refused the user before they used up their own
          hits          \* the attacker's checks in the account's window

vars == <<now, ai, ip, ac, uai, left, userRefused, hits>>

None == [n |-> 0, end |-> 0]
Live(c) == IF c.n > 0 /\ now < c.end THEN c ELSE None
Hit(c, window, limit) ==
  IF Live(c).n = 0 THEN [n |-> 1, end |-> now + window]
  ELSE [c EXCEPT !.n = IF c.n > limit THEN c.n ELSE c.n + 1]

Init == /\ now = 0
        /\ ai = None /\ ip = None /\ ac = None /\ uai = None
        /\ left = UserChecks
        /\ userRefused = FALSE
        /\ hits = 0

AttackerCheck ==
  LET a == Hit(ai, Day, PerAcctIP)
      i == Hit(ip, Hour, PerIP)
      c == Hit(ac, Day, PerAcct)
      stopA == a.n > PerAcctIP
      stopI == stopA \/ i.n > PerIP
  IN /\ ai' = a
     /\ ip' = IF stopA THEN ip ELSE i
     /\ ac' = IF stopI THEN ac ELSE c
     /\ hits' = IF stopI THEN hits
                ELSE IF c.n = 1 THEN 1
                ELSE IF hits > PerAcct THEN hits ELSE hits + 1
     /\ UNCHANGED <<now, uai, left, userRefused>>

UserCheck ==
  /\ left > 0
  /\ LET a == Hit(uai, Day, PerAcctIP)
         c == Hit(ac, Day, PerAcct)
         stopA == a.n > PerAcctIP
     IN /\ uai' = a
        /\ ac' = IF stopA THEN ac ELSE c
        /\ userRefused' = \/ userRefused
                          \/ ~stopA /\ c.n > PerAcct
                          \/ stopA /\ left > UserChecks - PerAcctIP
        /\ hits' = IF ~stopA /\ c.n = 1 THEN 0 ELSE hits
  /\ left' = left - 1
  /\ UNCHANGED <<now, ai, ip>>

Tick == /\ now < MaxTime
        /\ now' = now + 1
        /\ UNCHANGED <<ai, ip, ac, uai, left, userRefused, hits>>

Next == AttackerCheck \/ UserCheck \/ Tick

Spec == Init /\ [][Next]_vars

Counter(limit) == [n : 0..limit + 1, end : 0..MaxTime + Day]
TypeOK == /\ now \in 0..MaxTime
          /\ ai \in Counter(PerAcctIP)
          /\ ip \in Counter(PerIP)
          /\ ac \in Counter(PerAcct)
          /\ uai \in Counter(PerAcctIP)
          /\ left \in 0..UserChecks
          /\ userRefused \in BOOLEAN
          /\ hits \in 0..PerAcct + 1

\* One attacking address never makes the account's limit refuse the user, who has an
\* address of their own: 2 * PerAcctIP - 1 of the attacker and PerAcctIP of the user.
UserIsNotLockedOut == ~userRefused

\* What one address takes of an account's day: the end of one of its windows and the
\* whole next one, less the check that started the account's window before.
OneAddressTakesLess == hits <= 2 * PerAcctIP - 1

\* The attacker runs into its limit, and reaches the worst case.
AttackerStopped == ai.n > PerAcctIP
WorstCase == hits = 2 * PerAcctIP - 1
====
