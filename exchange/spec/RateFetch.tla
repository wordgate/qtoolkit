---- MODULE RateFetch ----
(* GetRates of the exchange module: callers share one fetch per currency, may give up at any
   time, and are answered from the last good rates while the service is down.

   Source: exchange/exchange.go. Source read at 6680f91.
     Enter         the critical section of GetRates       98-119
     Served        <-c.done                               122-126
     GiveUp        <-ctx.Done()                           127-128
     Answer        fetch returns: rates, an error or a recovered panic    145, 159-207
     FetchCtxEnds  the end of the fetch's own context     143
     Record        the critical section of refresh        147-156
   Shared state: the entry of ONE currency (rates and fetchedAt as cache, err and failedAt as
   backOff, running) and its calls. Entries of two currencies share nothing but the mutex,
   which is never held while anything waits; a Go test covers that they do not wait for each
   other. Reading the key and the currency code comes before any shared state and is left out.

   Each critical section under mu is one step, so there is no lock variable. What a caller
   does after it uses only its own copies (last, call) and a call that no longer changes once
   it is done, so it is one step too.

   Time is not counted. HourPasses and MinutePasses happen at any moment or never, a caller's
   ctx may end at any moment or never, also before the call, and the service may answer,
   answer with an error, or stay silent for ever. None of these is fair.

   Assumptions: the fetch returns when its context ends (net/http keeps to that for the
   connection, the headers and the body; TestSilentServiceEndsAfterTenSeconds shows it for a
   transport that does the same); the timer of a context fires (weak fairness of
   FetchCtxEnds); goroutines that can run do run. The process does not stop: all of this
   state is in memory.

   Ghosts, which the code does not have: quiet is set by the failure itself, not by the
   code's note of it; everGood says that some fetch brought rates; had is everGood when the
   caller entered; ended says what ended a fetch; why says where an answer came from. *)
EXTENDS Naturals, FiniteSets

CONSTANTS Callers, Calls \* each caller calls GetRates at most Calls times

VARIABLES pc, calls, ctxOver, last, call, had, got, why,  \* of each caller
          cache, backOff, running, everGood, quiet,       \* of the entry
          fetch, done, ctxOf, ended                       \* of each fetch
caller == <<pc, calls, ctxOver, last, call, had, got, why>>
entry == <<cache, backOff, running, everGood, quiet>>
fetches == <<fetch, done, ctxOf, ended>>
vars == <<caller, entry, fetches>>

Ids == 1..(Cardinality(Callers) * Calls) \* no call starts more than one fetch
Own == "own"

Init == /\ pc = [c \in Callers |-> "idle"]
        /\ calls = [c \in Callers |-> 0]
        /\ ctxOver = [c \in Callers |-> FALSE]
        /\ last = [c \in Callers |-> FALSE]
        /\ call = [c \in Callers |-> 0]
        /\ had = [c \in Callers |-> FALSE]
        /\ got = [c \in Callers |-> "nothing"]
        /\ why = [c \in Callers |-> "nothing"]
        /\ cache = "none"
        /\ backOff = FALSE
        /\ running = 0
        /\ everGood = FALSE
        /\ quiet = FALSE
        /\ fetch = [i \in Ids |-> "none"]
        /\ done = [i \in Ids |-> FALSE]
        /\ ctxOf = [i \in Ids |-> Own]
        /\ ended = [i \in Ids |-> "no"]

\* A service calls GetRates with a new ctx.
Call(c) ==
  /\ pc[c] = "idle"
  /\ calls[c] < Calls
  /\ pc' = [pc EXCEPT ![c] = "enter"]
  /\ calls' = [calls EXCEPT ![c] = @ + 1]
  /\ ctxOver' = [ctxOver EXCEPT ![c] = FALSE]
  /\ got' = [got EXCEPT ![c] = "nothing"]
  /\ why' = [why EXCEPT ![c] = "nothing"]
  /\ UNCHANGED <<last, call, had, entry, fetches>>

CtxEnds(c) ==
  /\ pc[c] \in {"enter", "wait"}
  /\ ~ctxOver[c]
  /\ ctxOver' = [ctxOver EXCEPT ![c] = TRUE]
  /\ UNCHANGED <<pc, calls, last, call, had, got, why, entry, fetches>>

\* The caller c returns: fresh rates, old ones with ErrStale and the cause, or the cause alone.
Return(c, answer, from) ==
  /\ pc' = [pc EXCEPT ![c] = "idle"]
  /\ got' = [got EXCEPT ![c] = answer]
  /\ why' = [why EXCEPT ![c] = from]
Stale(hasRates) == IF hasRates THEN "stale" ELSE "cause"

NewId == CHOOSE i \in Ids : fetch[i] = "none" /\ \A j \in 1..(i - 1) : fetch[j] # "none"

Enter(c) ==
  /\ pc[c] = "enter"
  /\ last' = [last EXCEPT ![c] = cache # "none"]
  /\ had' = [had EXCEPT ![c] = everGood]
  /\ IF cache = "fresh"
     THEN /\ Return(c, "fresh", "cache")
          /\ UNCHANGED <<call, entry, fetches>>
     ELSE IF running # 0
     THEN /\ call' = [call EXCEPT ![c] = running]
          /\ pc' = [pc EXCEPT ![c] = "wait"]
          /\ UNCHANGED <<got, why, entry, fetches>>
     ELSE IF backOff
     THEN /\ Return(c, Stale(cache # "none"), "backoff")
          /\ UNCHANGED <<call, entry, fetches>>
     ELSE /\ running' = NewId
          /\ call' = [call EXCEPT ![c] = NewId]
          /\ fetch' = [fetch EXCEPT ![NewId] = "flight"]
          /\ ctxOf' = [ctxOf EXCEPT ![NewId] = Own]
          /\ pc' = [pc EXCEPT ![c] = "wait"]
          /\ UNCHANGED <<got, why, cache, backOff, everGood, quiet, done, ended>>
  /\ UNCHANGED <<calls, ctxOver>>

Served(c) ==
  /\ pc[c] = "wait"
  /\ done[call[c]]
  /\ IF fetch[call[c]] = "good"
     THEN Return(c, "fresh", "fetch")
     ELSE Return(c, Stale(last[c]), "failure")
  /\ UNCHANGED <<calls, ctxOver, last, call, had, entry, fetches>>

GiveUp(c) ==
  /\ pc[c] = "wait"
  /\ ctxOver[c]
  /\ Return(c, Stale(last[c]), "ctx")
  /\ UNCHANGED <<calls, ctxOver, last, call, had, entry, fetches>>

\* The service answers with usable rates, or with anything else.
Answer(i) ==
  /\ fetch[i] = "flight"
  /\ \E result \in {"good", "bad"} : fetch' = [fetch EXCEPT ![i] = result]
  /\ ended' = [ended EXCEPT ![i] = "answer"]
  /\ UNCHANGED <<caller, entry, done, ctxOf>>

\* The context of the fetch ends: its own by its limit, a caller's with the caller.
FetchCtxEnds(i) ==
  /\ fetch[i] = "flight"
  /\ IF ctxOf[i] = Own THEN TRUE ELSE ctxOver[ctxOf[i]]
  /\ fetch' = [fetch EXCEPT ![i] = "bad"]
  /\ ended' = [ended EXCEPT ![i] = IF ctxOf[i] = Own THEN "limit" ELSE "cancelled"]
  /\ UNCHANGED <<caller, entry, done, ctxOf>>

Record(i) ==
  /\ fetch[i] \in {"good", "bad"}
  /\ ~done[i]
  /\ cache' = IF fetch[i] = "good" THEN "fresh" ELSE cache
  /\ backOff' = (fetch[i] = "bad")
  /\ running' = 0
  /\ done' = [done EXCEPT ![i] = TRUE]
  /\ everGood' = (everGood \/ fetch[i] = "good")
  /\ quiet' = (fetch[i] = "bad")
  /\ UNCHANGED <<caller, fetch, ctxOf, ended>>

HourPasses ==
  /\ cache = "fresh"
  /\ cache' = "old"
  /\ UNCHANGED <<caller, backOff, running, everGood, quiet, fetches>>

MinutePasses ==
  /\ quiet
  /\ quiet' = FALSE
  /\ backOff' = FALSE
  /\ UNCHANGED <<caller, cache, running, everGood, fetches>>

\* Stutter when no call is left, so that the end of a run is not reported as a deadlock.
Finished == /\ \A c \in Callers : pc[c] = "idle" /\ calls[c] = Calls
            /\ UNCHANGED vars

Next == \/ \E c \in Callers : Call(c) \/ CtxEnds(c) \/ Enter(c) \/ Served(c) \/ GiveUp(c)
        \/ \E i \in Ids : Answer(i) \/ FetchCtxEnds(i) \/ Record(i)
        \/ HourPasses \/ MinutePasses \/ Finished

Spec == /\ Init /\ [][Next]_vars
        /\ \A c \in Callers : WF_vars(Enter(c)) /\ WF_vars(Served(c)) /\ WF_vars(GiveUp(c))
        /\ \A i \in Ids : WF_vars(FetchCtxEnds(i))
        /\ \A i \in Ids : WF_vars(Record(i))

TypeOK == /\ pc \in [Callers -> {"idle", "enter", "wait"}]
          /\ calls \in [Callers -> 0..Calls]
          /\ ctxOver \in [Callers -> BOOLEAN]
          /\ last \in [Callers -> BOOLEAN]
          /\ call \in [Callers -> Ids \cup {0}]
          /\ \A c \in Callers : pc[c] = "wait" => call[c] # 0
          /\ had \in [Callers -> BOOLEAN]
          /\ got \in [Callers -> {"nothing", "fresh", "stale", "cause"}]
          /\ why \in [Callers -> {"nothing", "cache", "fetch", "failure", "ctx", "backoff"}]
          /\ cache \in {"none", "fresh", "old"}
          /\ backOff \in BOOLEAN /\ everGood \in BOOLEAN /\ quiet \in BOOLEAN
          /\ running \in Ids \cup {0}
          /\ fetch \in [Ids -> {"none", "flight", "good", "bad"}]
          /\ done \in [Ids -> BOOLEAN]
          /\ \A i \in Ids : ctxOf[i] \in Callers \cup {Own}
          /\ ended \in [Ids -> {"no", "answer", "limit", "cancelled"}]

Alive == {i \in Ids : fetch[i] # "none" /\ ~done[i]}
\* At most one fetch runs, and it is the one that new callers join.
OneFetch == Alive = {running} \ {0}
\* From a failure until a minute later no fetch runs.
NoFetchInBackOff == quiet => Alive = {}
\* If a fetch ever brought rates before the call, the call returns rates.
CachedGetsRates == \A c \in Callers : had[c] => got[c] # "cause"
\* A fetch ends by its answer or its own limit, never because a caller left.
NotCancelled == \A i \in Ids : ended[i] # "cancelled"

EveryCallerReturns == \A c \in Callers : pc[c] # "idle" ~> pc[c] = "idle"
FetchEnds == \A i \in Ids : fetch[i] = "flight" ~> fetch[i] # "flight"

\* States that the properties depend on, for the reach checks.
SharedFetch == \E c, d \in Callers : c # d /\ pc[c] = "wait" /\ pc[d] = "wait" /\ call[c] = call[d]
GaveUpWithRates == \E c \in Callers : why[c] = "ctx" /\ got[c] = "stale"
GaveUpWithout == \E c \in Callers : why[c] = "ctx" /\ got[c] = "cause"
FailureWithRates == \E c \in Callers : why[c] = "failure" /\ got[c] = "stale"
BackOffWithRates == \E c \in Callers : why[c] = "backoff" /\ got[c] = "stale"
BackOffWithout == \E c \in Callers : why[c] = "backoff" /\ got[c] = "cause"
\* The caller who started the fetch has left, another one still waits for it.
OutlivesCaller == \E i \in Ids : /\ fetch[i] = "flight"
                                 /\ \E c \in Callers : pc[c] = "idle" /\ why[c] = "ctx" /\ call[c] = i
                                 /\ \E c \in Callers : pc[c] = "wait" /\ call[c] = i
FetchAfterBackOff == \E i, j \in Ids : j < i /\ fetch[j] = "bad" /\ fetch[i] = "flight"
EndedByLimit == \E i \in Ids : ended[i] = "limit" /\ done[i]
====
