---- MODULE Forget ----
(* The erasure of a user in growth: Forget(ctx, userID), the writers of two replicas that hold rows of
   that user at the same time, and the table growth_forgotten between them.

   Source read at 2442c95. Written from docs/superpowers/specs/2026-12-26-growth-oidc-design.md, section
   "growth". The functions: Forget, enterForgotten (step 2), deleteForgotten (step 3) and deleteCovered in
   growth/forget.go; Track, Close, loop, writeBatch and writeRows in growth/writer.go.

   The world. User x is forgotten, y is somebody else. Browser a is linked to x alone, b to x and y, c to
   nobody yet; each has stored anonymous events. Replica w1 runs Forget, w2 is another one. Late names the
   rows that Track accepts at any moment, before, during or after a call:
     xa x on a, w2    xh x on a, w1    pa anonymous on a, w2    ya y on a, w2
     xc x on c, w1    xd x on c, w2    pb anonymous on b, w2
   A stored item is <<"ev", r>>, the event of row r, or <<"ln", r>>, the link of r's browser and user that r
   brought. A pair has one link; INSERT IGNORE of a stored pair changes nothing, so the link keeps the time
   of the row that came first.

   Transactions, READ COMMITTED. db holds what is committed, ins and del what an open transaction has
   inserted and deleted. A read takes what is committed at that moment and never waits. A DELETE is two
   steps: it finds the covered rows, uncommitted ones of others included, and ends when no other
   transaction holds one of them. A row inserted in between is missed, the worst case. Measured on
   2026-12-26 on MariaDB 10.6.28 and 11.8.9: at READ COMMITTED a DELETE on user_id = x, on
   anon_id IN (..) AND user_id = '', and with an added condition on received_at, waits for a matching
   uncommitted INSERT of another transaction and then deletes that row; a snapshot read does not wait.
   Assumed, not measured: INSERT IGNORE of a link waits for another transaction that has inserted or
   deleted the same pair, and keeps a shared lock on a pair it finds stored, so that a DELETE of it waits.
   The code deletes entry by entry, the user's events, their links, then each browser's events; here it is
   all events, then the links. The code so looks for a browser's events later than the model and misses less.
   A link keeps the time of its first row. When x returns before the old link is deleted, that link goes and
   the next row with both ids brings it back: a limit, so Linked is checked for a pair that is new.

   Failures. Fail ends the transaction of a batch at any step (error, deadline, panic): the batch is lost
   and the writer goes on. Crash kills a replica: its queue, its batch and, on w1, the Forget that runs
   there. ForgetFail is an error or a crash of Forget between any two steps. These three share the budget
   Faults. A client that gives up leaves its statement waiting on the server for a while (measured as above);
   its transaction can never commit, and until it ends it is a writer that has not failed yet.
   Victim is the database ending one of two transactions of which one waits for the other while that one
   waits as well; it needs no budget and covers every deadlock.

   Clocks. now is the real time in seconds; replica w stamps now + Skew(w), and the two differ by at most 1.
   Forget takes its time in step 2.

   Not modelled: Sweep (it deletes entries after 24 h, when no row can still wait); the queue's capacity;
   two Forgets at the same time; scopes, which Forget ignores; a commit whose answer is lost to the writer;
   a repeat on another replica. *)
EXTENDS Integers

CONSTANTS Late,          \* rows that Track may accept
          MaxNow,        \* the clock stops here
          Calls,         \* calls of Forget, the repeat included
          Faults,        \* failures and crashes
          SkewF, SkewW   \* how far the clocks of w1 and w2 are ahead, 0 or 1

None == -1
Writers == {"w1", "w2"}
Tx == Writers \cup {"F"}
Browsers == {"a", "b", "c"}
Keys == Browsers \cup {"user"}   \* the entries (x, browser) and the user's own (x, '')

Stored == {"x0", "p0", "x1", "y0", "q0", "c0"}
Rows == Stored \cup Late
U(r) == IF r \in {"x0", "x1", "xa", "xh", "xc", "xd"} THEN "x" ELSE IF r \in {"y0", "ya"} THEN "y" ELSE ""
B(r) == IF r \in {"x0", "p0", "xa", "xh", "pa", "ya"} THEN "a" ELSE IF r \in {"c0", "xc", "xd"} THEN "c" ELSE "b"
W(r) == IF r \in Stored \cup {"xh", "xc"} THEN "w1" ELSE "w2"
Skew(w) == IF w = "w1" THEN SkewF ELSE SkewW

Items == {"ev", "ln"} \X Rows
SamePair(r, s) == U(r) # "" /\ U(r) = U(s) /\ B(r) = B(s)

VARIABLES
  now, at,                     \* the real time; when Track accepted each row, None before that
  db, ins, del, target,        \* committed items; per transaction: inserted, deleted, about to be deleted
  queue, batch, wpc, seen,     \* the writers; seen is what a writer read of growth_forgotten
  forgot, pend, solo, fpc,     \* growth_forgotten committed; Forget's: its uncommitted version, browsers read
  calls, faults,
  before, asked, owed,         \* ghosts: rows received before the call; promised if a call succeeds; promised
  shared, takenAt,             \* ghosts of the running call: browsers of others too, and its time
  userAt, soloAt, wrong        \* ghosts: time of the last entry of x, of each browser; wrongly deleted items

data == <<db, ins, del, target>>
writer == <<queue, batch, wpc, seen>>
forget == <<forgot, pend, solo, fpc, calls>>
clock == <<now, at>>
ghosts == <<before, asked, owed, shared, takenAt, userAt, soloAt, wrong>>
vars == <<clock, data, writer, forget, faults, ghosts>>

NoEntries == [k \in Keys |-> None]

Init ==
  /\ now = 0 /\ at = [r \in Rows |-> IF r \in Stored THEN 0 ELSE None]
  /\ db = ({"ev"} \X Stored) \cup ({"ln"} \X {"x0", "x1", "y0"})
  /\ ins = [t \in Tx |-> {}] /\ del = [t \in Tx |-> {}] /\ target = [t \in Tx |-> {}]
  /\ queue = [w \in Writers |-> {}] /\ batch = [w \in Writers |-> {}]
  /\ wpc = [w \in Writers |-> "idle"] /\ seen = [w \in Writers |-> NoEntries]
  /\ forgot = NoEntries /\ pend = NoEntries /\ solo = {} /\ fpc = "idle" /\ calls = 0
  /\ faults = 0
  /\ before = {} /\ asked = {} /\ owed = {} /\ shared = {} /\ wrong = {}
  /\ takenAt = None /\ userAt = None /\ soloAt = [b \in Browsers |-> None]

Received == {r \in Rows : at[r] # None}
Users(b) == {U(i[2]) : i \in {j \in db : j[1] = "ln" /\ B(j[2]) = b}}
Alone == {b \in Browsers : Users(b) = {"x"}}

----
\* What the entries e cover.
CoveredBy(time, r) == time # None /\ at[r] + Skew(W(r)) <= time + 1
Covers(e, i) ==
  \/ U(i[2]) = "x" /\ CoveredBy(e["user"], i[2])
  \/ i[1] = "ev" /\ U(i[2]) = "" /\ CoveredBy(e[B(i[2])], i[2])

\* The locks of a transaction: what it inserted or deleted, and the pairs a writer has sent.
Holds(t, i) ==
  \/ i \in ins[t] \cup del[t]
  \/ /\ t \in Writers /\ i[1] = "ln"
     /\ wpc[t] \notin {"idle", "links"}
     /\ \E r \in batch[t] : SamePair(r, i[2])

Find(t, kind, e) == {i \in (db \cup UNION {ins[u] : u \in Tx}) \ del[t] : i[1] = kind /\ Covers(e, i)}
Deleted(t) == del[t] \cup (target[t] \cap (db \cup ins[t]))

\* The transaction u that t waits for.
Waits(t, u) ==
  /\ u # t
  /\ \/ \E i \in target[t] : Holds(u, i)
     \/ /\ t \in Writers /\ wpc[t] = "links"
        /\ \E i \in ins[u] \cup del[u] : i[1] = "ln" /\ \E r \in batch[t] : SamePair(r, i[2])
Blocked(t) == \E u \in Tx : Waits(t, u)

\* What the erasure may take, told from the calls and not from the table: rows of x and anonymous events of
\* browsers seen alone, received up to 2 s after the entry (1 s of margin, 1 s between the clocks).
May(i) == LET r == i[2] IN
  \/ U(r) = "x" /\ userAt # None /\ at[r] <= userAt + 2
  \/ i[1] = "ev" /\ U(r) = "" /\ soloAt[B(r)] # None /\ at[r] <= soloAt[B(r)] + 2

Commit(t) ==
  /\ db' = (db \cup ins[t]) \ del[t]
  /\ wrong' = wrong \cup {i \in del[t] : ~May(i)}
  /\ ins' = [ins EXCEPT ![t] = {}] /\ del' = [del EXCEPT ![t] = {}]
  /\ UNCHANGED target

Rollback(T) ==
  /\ ins' = [t \in Tx |-> IF t \in T THEN {} ELSE ins[t]]
  /\ del' = [t \in Tx |-> IF t \in T THEN {} ELSE del[t]]
  /\ target' = [t \in Tx |-> IF t \in T THEN {} ELSE target[t]]
  /\ UNCHANGED db

----
Tick ==
  /\ now < MaxNow
  /\ now' = now + 1
  /\ UNCHANGED <<at, data, writer, forget, faults, ghosts>>

Track(r) ==
  /\ at[r] = None
  /\ at' = [at EXCEPT ![r] = now]
  /\ queue' = [queue EXCEPT ![W(r)] = @ \cup {r}]
  /\ UNCHANGED <<now, data, batch, wpc, seen, forget, faults, ghosts>>

----
\* The writer. A batch is any part of the queue, as the tick of the loop may come at any time.
InsertEvents(w) ==
  /\ wpc[w] = "idle"
  /\ \E S \in (SUBSET queue[w]) \ {{}} :
       /\ batch' = [batch EXCEPT ![w] = S]
       /\ queue' = [queue EXCEPT ![w] = @ \ S]
       /\ ins' = [ins EXCEPT ![w] = {"ev"} \X S]
  /\ wpc' = [wpc EXCEPT ![w] = "links"]
  /\ UNCHANGED <<clock, db, del, target, seen, forget, faults, ghosts>>

\* One link for each pair of the batch, with the time of any of its rows; ignored when the pair is stored.
InsertLinks(w) ==
  /\ wpc[w] = "links"
  /\ ~Blocked(w)
  /\ \E S \in SUBSET {r \in batch[w] : U(r) # ""} :
       /\ \A r \in batch[w] : U(r) # "" => \E s \in S : SamePair(r, s)
       /\ \A r, s \in S : SamePair(r, s) => r = s
       /\ ins' = [ins EXCEPT ![w] = @ \cup ({"ln"} \X {r \in S : ~\E i \in db : i[1] = "ln" /\ SamePair(r, i[2])})]
  /\ wpc' = [wpc EXCEPT ![w] = "read"]
  /\ UNCHANGED <<clock, db, del, target, queue, batch, seen, forget, faults, ghosts>>

\* The entries of the batch's users, and of the browsers of its rows without a user.
ReadEntries(w) ==
  /\ wpc[w] = "read"
  /\ seen' = [seen EXCEPT ![w] = [k \in Keys |->
       IF \E r \in batch[w] : (k = "user" /\ U(r) = "x") \/ (k = B(r) /\ U(r) = "") THEN forgot[k] ELSE None]]
  /\ wpc' = [wpc EXCEPT ![w] = "delete"]
  /\ UNCHANGED <<clock, data, queue, batch, forget, faults, ghosts>>

DeleteStart(w) ==
  /\ wpc[w] = "delete"
  /\ target' = [target EXCEPT ![w] = Find(w, "ev", seen[w])]
  /\ wpc' = [wpc EXCEPT ![w] = "events"]
  /\ UNCHANGED <<clock, db, ins, del, queue, batch, seen, forget, faults, ghosts>>

\* The events are deleted, the statement for the links starts.
DeleteEvents(w) ==
  /\ wpc[w] = "events"
  /\ ~Blocked(w)
  /\ del' = [del EXCEPT ![w] = Deleted(w)]
  /\ target' = [target EXCEPT ![w] = Find(w, "ln", seen[w])]
  /\ wpc' = [wpc EXCEPT ![w] = "unlink"]
  /\ UNCHANGED <<clock, db, ins, queue, batch, seen, forget, faults, ghosts>>

DeleteLinks(w) ==
  /\ wpc[w] = "unlink"
  /\ ~Blocked(w)
  /\ del' = [del EXCEPT ![w] = Deleted(w)]
  /\ target' = [target EXCEPT ![w] = {}]
  /\ wpc' = [wpc EXCEPT ![w] = "commit"]
  /\ UNCHANGED <<clock, db, ins, queue, batch, seen, forget, faults, ghosts>>

\* Back to the loop, for the writers in S.
Idle(S) ==
  /\ wpc' = [w \in Writers |-> IF w \in S THEN "idle" ELSE wpc[w]]
  /\ batch' = [w \in Writers |-> IF w \in S THEN {} ELSE batch[w]]
  /\ seen' = [w \in Writers |-> IF w \in S THEN NoEntries ELSE seen[w]]

WriterCommit(w) ==
  /\ wpc[w] = "commit"
  /\ Commit(w)
  /\ Idle({w})
  /\ UNCHANGED <<clock, queue, forget, faults, before, asked, owed, shared, takenAt, userAt, soloAt>>

LoseBatch(w) ==
  /\ Rollback({w})
  /\ Idle({w})
  /\ UNCHANGED <<clock, queue, forget, ghosts>>

Fail(w) ==
  /\ wpc[w] # "idle"
  /\ faults < Faults /\ faults' = faults + 1
  /\ LoseBatch(w)

----
\* Forget. The promise of a call is made when it begins: the rows of x received so far, and the anonymous
\* events received so far of the browsers that the stored links give to x alone.
Active == fpc \notin {"idle", "ok", "failed"}

Begin ==
  /\ ~Active /\ calls < Calls
  /\ calls' = calls + 1
  /\ before' = Received
  /\ asked' = asked \cup {r \in Received : U(r) = "x" \/ (U(r) = "" /\ B(r) \in Alone)}
  /\ fpc' = "close"
  /\ UNCHANGED <<clock, data, writer, forgot, pend, solo, faults, owed, shared, takenAt, userAt, soloAt, wrong>>

\* Close: the writer of this process has written, or lost, what was accepted before the call.
CloseReturns ==
  /\ fpc = "close"
  /\ queue["w1"] \cap before = {} /\ batch["w1"] \cap before = {}
  /\ fpc' = "read"
  /\ UNCHANGED <<clock, data, writer, forgot, pend, solo, calls, faults, ghosts>>

\* Step 2: enter the user, read the links, enter the browsers of x alone and, again, those of earlier calls
\* that nobody else is linked to by now; nobody else sees it yet. A browser that got another user's link since
\* the call began is a shared one: its promise is dropped, unless an earlier call has already entered it.
\* The known limit once more in a repeat: the first call did not know the link, a writer applied the first
\* call's entry and removed it after the repeat began. That promise is dropped too.
Read ==
  /\ fpc = "read"
  /\ solo' = Alone \cup {b \in Browsers : forgot[b] # None /\ Users(b) = {}}
  /\ takenAt' = now
  /\ pend' = [k \in Keys |-> IF k = "user" \/ k \in solo' THEN now + SkewF ELSE forgot[k]]
  /\ shared' = {b \in Browsers : Users(b) \ {"x"} # {}}
  /\ asked' = {r \in asked : \/ U(r) = "x" \/ soloAt[B(r)] # None
                             \/ B(r) \notin shared' /\ (calls = 1 \/ B(r) \in solo')}
  /\ fpc' = "enter"
  /\ UNCHANGED <<clock, data, writer, forgot, calls, faults, before, owed, userAt, soloAt, wrong>>

Enter ==
  /\ fpc = "enter"
  /\ forgot' = pend
  /\ pend' = NoEntries
  /\ userAt' = takenAt
  /\ soloAt' = [b \in Browsers |-> IF b \in solo THEN takenAt ELSE soloAt[b]]
  /\ fpc' = "delete"
  /\ UNCHANGED <<clock, data, writer, solo, calls, faults, before, asked, owed, shared, takenAt, wrong>>

\* Step 3: delete what all entries of the user cover.
ForgetStart ==
  /\ fpc = "delete"
  /\ target' = [target EXCEPT !["F"] = Find("F", "ev", forgot)]
  /\ fpc' = "events"
  /\ UNCHANGED <<clock, db, ins, del, writer, forgot, pend, solo, calls, faults, ghosts>>

ForgetEvents ==
  /\ fpc = "events"
  /\ ~Blocked("F")
  /\ del' = [del EXCEPT !["F"] = Deleted("F")]
  /\ target' = [target EXCEPT !["F"] = Find("F", "ln", forgot)]
  /\ fpc' = "unlink"
  /\ UNCHANGED <<clock, db, ins, writer, forgot, pend, solo, calls, faults, ghosts>>

ForgetLinks ==
  /\ fpc = "unlink"
  /\ ~Blocked("F")
  /\ del' = [del EXCEPT !["F"] = Deleted("F")]
  /\ target' = [target EXCEPT !["F"] = {}]
  /\ fpc' = "commit"
  /\ UNCHANGED <<clock, db, ins, writer, forgot, pend, solo, calls, faults, ghosts>>

\* The call returns without an error. Its promise also holds for the browsers whose link was queued in this
\* process when it began, if the link was written.
Queued == {r \in before : /\ U(r) = "" /\ B(r) \notin shared
                          /\ \E m \in before : /\ U(m) = "x" /\ W(m) = "w1" /\ B(m) = B(r)
                                               /\ <<"ln", m>> \in del["F"]}
Return ==
  /\ fpc = "commit"
  /\ Commit("F")
  /\ owed' = owed \cup asked \cup Queued
  /\ asked' = {}
  /\ fpc' = "ok"
  /\ UNCHANGED <<clock, writer, forgot, pend, solo, calls, faults, before, shared, takenAt, userAt, soloAt>>

ForgetEnds == fpc' = "failed" /\ pend' = NoEntries /\ UNCHANGED <<forgot, solo, calls>>

ForgetFail ==
  /\ Active
  /\ faults < Faults /\ faults' = faults + 1
  /\ Rollback({"F"})
  /\ ForgetEnds
  /\ UNCHANGED <<clock, writer, ghosts>>

----
Crash(w) ==
  /\ queue[w] # {} \/ wpc[w] # "idle"
  /\ faults < Faults /\ faults' = faults + 1
  /\ queue' = [queue EXCEPT ![w] = {}]
  /\ Idle({w})
  /\ IF w = "w1" /\ Active
     THEN Rollback({w, "F"}) /\ ForgetEnds
     ELSE Rollback({w}) /\ UNCHANGED forget
  /\ UNCHANGED <<clock, ghosts>>

Tangled(t) == \E u \in Tx : (Waits(t, u) /\ Blocked(u)) \/ (Waits(u, t) /\ Blocked(t))
WriterVictim(w) == Tangled(w) /\ LoseBatch(w) /\ UNCHANGED faults
ForgetVictim ==
  /\ Tangled("F")
  /\ Rollback({"F"})
  /\ ForgetEnds
  /\ UNCHANGED <<clock, writer, faults, ghosts>>

\* Stutter at the end, so that TLC does not take it for a deadlock.
Done == ~Active /\ (\A w \in Writers : wpc[w] = "idle" /\ queue[w] = {}) /\ UNCHANGED vars

Next ==
  \/ Tick \/ Done
  \/ \E r \in Late : Track(r)
  \/ \E w \in Writers : InsertEvents(w)
  \/ \E w \in Writers : InsertLinks(w)
  \/ \E w \in Writers : ReadEntries(w)
  \/ \E w \in Writers : DeleteStart(w)
  \/ \E w \in Writers : DeleteEvents(w)
  \/ \E w \in Writers : DeleteLinks(w)
  \/ \E w \in Writers : WriterCommit(w)
  \/ \E w \in Writers : Fail(w)
  \/ \E w \in Writers : Crash(w)
  \/ \E w \in Writers : WriterVictim(w)
  \/ Begin \/ CloseReturns \/ Read \/ Enter \/ ForgetStart \/ ForgetEvents \/ ForgetLinks \/ Return
  \/ ForgetFail \/ ForgetVictim

\* Every step goes on, except the clock, Track, the caller and the failures.
WriterStep(w) == InsertEvents(w) \/ InsertLinks(w) \/ ReadEntries(w) \/ DeleteStart(w) \/ DeleteEvents(w)
                 \/ DeleteLinks(w) \/ WriterCommit(w) \/ WriterVictim(w)
ForgetStep == CloseReturns \/ Read \/ Enter \/ ForgetStart \/ ForgetEvents \/ ForgetLinks \/ Return \/ ForgetVictim
Spec == /\ Init /\ [][Next]_vars
        /\ \A w \in Writers : WF_vars(WriterStep(w))
        /\ WF_vars(ForgetStep)

----
Times == None..(MaxNow + 1)
TypeOK ==
  /\ now \in 0..MaxNow /\ at \in [Rows -> None..MaxNow]
  /\ db \subseteq Items /\ ins \in [Tx -> SUBSET Items] /\ del \in [Tx -> SUBSET Items]
  /\ target \in [Tx -> SUBSET Items]
  /\ queue \in [Writers -> SUBSET Late] /\ batch \in [Writers -> SUBSET Late]
  /\ wpc \in [Writers -> {"idle", "links", "read", "delete", "events", "unlink", "commit"}]
  /\ seen \in [Writers -> [Keys -> Times]] /\ forgot \in [Keys -> Times] /\ pend \in [Keys -> Times]
  /\ solo \subseteq Browsers
  /\ fpc \in {"idle", "close", "read", "enter", "delete", "events", "unlink", "commit", "ok", "failed"}
  /\ calls \in 0..Calls /\ faults \in 0..Faults
  /\ \A i, j \in db : i[1] = "ln" /\ j[1] = "ln" /\ SamePair(i[2], j[2]) => i = j

\* Once Forget has returned without an error, what it promised is not in the database, and never comes back.
Erased == \A i \in db : i[2] \notin owed

\* Nothing else is ever deleted.
OnlyCovered == wrong = {}

\* A user who goes on is recorded again, link included: a stored event with a user that no call covers has
\* the link of its pair.
Linked == \A i \in db : i[1] = "ev" /\ U(i[2]) # "" /\ ~May(i)
                        => \E j \in db : j[1] = "ln" /\ SamePair(i[2], j[2])

\* Forget returns, with or without an error.
ForgetReturns == Active ~> ~Active

\* States the properties depend on, for the reach checks.
ForgetWaits == Blocked("F")
WriterWaits == \E w \in Writers : wpc[w] \in {"events", "unlink"} /\ Blocked(w)
LinkWaits == \E w \in Writers : wpc[w] = "links" /\ Blocked(w)
ForgetDeadlock == \E w \in Writers : Waits("F", w) /\ Waits(w, "F")
WriterDeadlock == Waits("w1", "w2") /\ Waits("w2", "w1")
WriterErases == \E i \in ins["w2"] : i \in del["w2"]
\* A repeat is about to read although a writer has already removed the link of browser a.
RepeatKnowsBrowser == fpc = "read" /\ calls = 2 /\ forgot["a"] # None /\ "a" \notin Alone /\ "p0" \in asked
\* x is recorded again after a successful call.
Recorded == fpc = "ok" /\ \E i \in db : U(i[2]) = "x" /\ ~May(i)
\* The known limit in a repeat, see Read.
RepeatLimit == fpc = "enter" /\ calls = 2 /\ "c0" \notin asked /\ "c" \notin shared /\ userAt # None
               /\ at["xd"] # None /\ <<"ln", "xd">> \notin db /\ "xd" \in asked
\* The known limit: the link of c was committed after step 2 had read, so c's anonymous event stays.
LimitReached == fpc = "ok" /\ <<"ev", "c0">> \in db /\ "xd" \in owed /\ <<"ln", "xd">> \notin db
                /\ wpc["w2"] = "idle" /\ "xd" \notin queue["w2"]
====
