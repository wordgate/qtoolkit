---- MODULE CronTick ----
(* The cron of the asynq module: with several replicas, does each tick make at most one
   task, none while the last one is unfinished, and does a dead run leave later ticks
   alone?

   Source: asynq/cron.go. Written from the design before the code, now describes the code.
   Source read at a651da4. The design is
   docs/superpowers/specs/2026-12-26-db-redis-asynq-design.md, section asynq.
     Fire    runCron, nextTick     cron.go:73-99
     Script  tickScript            cron.go:187-208, sent by runTickScript, 293-317
             a run again           fireTick, cron.go:103-124 (also after a lost reply)
     Crash   the process ends, or fireTick gives up, cron.go:111-117
   The other actions are hibiken/asynq's, below. asynq.go:106-147 (Run) starts one runCron
   per cron and process.

   THE ALGORITHM. Redis holds, per cron type, the last tick enqueued (no TTL). A replica
   whose clock reached tick t enqueues the task "<type>:<t>" with ONE script, which
   atomically (Script):
       last >= t                                  -> nothing: t is enqueued, or too old
       the task "<type>:<last>" is pending, active or retry (a missing one is not)
                                                  -> nothing: skip t
       otherwise                                  -> last := t and create the task
   Every attempt is this same script, so a retry after an error or a lost reply is safe.
   Nothing here depends on a clock, on the retention of a finished task or on how long a
   replica stalls between two commands.

   Why not read, check, compare-and-set, then asynq's Enqueue (the first proposal):
   asynq's enqueue script only asks whether its own task key exists (rdb.go:98-108), so
   an enqueue that arrives late creates a second or an overlapping task. The mutations
   "key written first" and "checked first" keep the two halves of that.

   hibiken/asynq v0.26.0, read on 2026-12-26 (paths in the module):
     - Enqueue is one Lua script: EXISTS task key -> 0 (ErrTaskIDConflict), else HSET
       msg/state=pending/pending_since and LPUSH pending: internal/rdb/rdb.go:98-139,
       client.go:412-417. It runs after a separate SADD of the queue (rdb.go:117-122).
       The key of an archived or retained task conflicts too.
     - A task that succeeds without Retention is deleted (rdb.go:285-316); with it, it
       stays "completed" (rdb.go:382-417) until the janitor deletes it
       (rdb.go:1270-1277, every 8 s: server.go:424).
     - A failure retries while Retried < Retry, else archives (processor.go
       handleFailedMessage; rdb.go:772-802, 861-904). The archive drops tasks older than
       90 days or beyond 10000 (rdb.go:855-858, 873-887). Defaults: 25 retries, 30 min
       per run (client.go:307-310); the design uses 3 retries.
     - A lease lasts 30 s and the heartbeat extends it (heartbeat.go beat). The
       recoverer of any server retries or archives a task whose lease ended 30 s ago,
       counting a retry (recoverer.go recoverLeaseExpiredTasks). The handler may still
       run; asynq writes nothing for it once its lease is invalid (processor.go).
     - A retry becomes pending again by the forwarder (rdb.go:960-981).
     - The UI can run a completed or archived task again (internal/rdb/inspect.go:
       994-1020), and delete any task that is not active (inspect.go:1515-1544).
     - Its Scheduler enqueues with fixed options and knows no tick time
       (scheduler.go:181-185), so it cannot make the id: the module schedules itself.
   Measured with redis-server 8.8.0 on 2026-12-26: a go-redis hook on the client given
   to asynq.NewClientFromRedisClient can run a guarded script in place of asynq's
   enqueue script (same message bytes, atomic with the guard); the Inspector then shows
   the task, and RunTask moves an archived one back to pending.

   Assumptions:
     - The script keeps asynq's writes and its EXISTS guard on the task key: it contains
       asynq's script (cron.go:167-177), and TestEnqueueScriptIsTheOneWeCopied holds that
       against the pinned version. The hook refuses any other script (cron.go:236-270).
     - Redis does not lose the last-tick key (persistence, no eviction, no failover to a
       replica that lags). The key and the task keys share the hash tag of the queue.
       Outside the model, when the key is lost but the task of t exists, the script
       creates nothing and writes last := t again (cron.go:201-206).
     - All replicas give a cron the same queue: the last tick is held per queue and type,
       so a deploy that moves a cron to another queue starts without a last tick.
     - The tick t is the nominal time of the cron schedule, the same on every replica,
       not the replica's clock.
   Clocks, skew and stalls: now is the newest tick that any replica's clock has reached.
   A replica may take any tick up to now and run the script at any later step, so skew
   and stalls have no bound. A tick that no replica runs (all crashed, or Redis down past
   the retries) is lost; that is allowed.
   Worker side: the state of a task is what redis holds. A lease that ends is Recover,
   whether or not the handler still runs: a late write of the old handler can only end
   the run early, which Succeed and Fail already allow. Delete stands for retention,
   the archive's limits and the UI, at any time. Not modelled: a paused queue (its
   task stays pending and ticks are skipped), deleting the last-tick key by hand. *)
EXTENDS Naturals, TLC

CONSTANTS Replicas,
          NTicks,
          MaxRetry,  \* retries of one task
          Reruns     \* manual reruns from the UI

VARIABLES now,
          pc, held,    \* a replica: idle or running the script, and for which tick
          last,        \* the key in redis: 0 = none
          st, tries,   \* asynq's task of each tick
          reruns,
          made,        \* ghost: how often the task of a tick was created
          newest,      \* ghost: the newest tick with a task, 0 = none
          overlap,     \* ghost: a task was created while the newest one was unfinished
          disorder,    \* ghost: a task was created for an older tick than the newest
          lost         \* ghost: a tick got no task without a reason

replica == <<pc, held>>
ghost == <<made, newest, overlap, disorder>>
vars == <<now, pc, held, last, st, tries, reruns, made, newest, overlap, disorder, lost>>

Ticks == 1..NTicks
Perms == Permutations(Replicas)
Unfinished(s) == s \in {"pending", "active", "retry"}
NewestUnfinished == newest # 0 /\ Unfinished(st[newest])

Init == /\ now = 0
        /\ pc = [r \in Replicas |-> "idle"]
        /\ held = [r \in Replicas |-> 0]
        /\ last = 0
        /\ st = [t \in Ticks |-> "none"]
        /\ tries = [t \in Ticks |-> 0]
        /\ reruns = 0
        /\ made = [t \in Ticks |-> 0]
        /\ newest = 0
        /\ overlap = FALSE /\ disorder = FALSE /\ lost = FALSE

Time == /\ now < NTicks
        /\ now' = now + 1
        /\ UNCHANGED <<replica, last, st, tries, reruns, ghost, lost>>

\* The replica's clock reaches a tick. A replica that restarts skips the ticks it missed.
Fire(r, t) == /\ pc[r] = "idle" /\ t <= now /\ t > held[r]
              /\ pc' = [pc EXCEPT ![r] = "run"]
              /\ held' = [held EXCEPT ![r] = t]
              /\ UNCHANGED <<now, last, st, tries, reruns, ghost, lost>>

Create(t) == /\ st' = [st EXCEPT ![t] = "pending"]
             /\ made' = [made EXCEPT ![t] = @ + 1]
             /\ overlap' = (overlap \/ NewestUnfinished)
             /\ disorder' = (disorder \/ newest > t)
             /\ newest' = IF t > newest THEN t ELSE newest

\* The one script. Its reply can be lost: then the replica runs it again.
Script(r) ==
  LET t == held[r]
      blocked == last # 0 /\ Unfinished(st[last])
      creates == last < t /\ ~blocked
      excused == made[t] > 0 \/ newest > t \/ NewestUnfinished
  IN /\ pc[r] = "run"
     /\ IF creates
        THEN /\ Create(t)
             /\ last' = t
        ELSE /\ UNCHANGED <<st, ghost>>
             /\ last' = last
     /\ lost' = (lost \/ (~creates /\ ~excused))
     /\ \/ pc' = [pc EXCEPT ![r] = "idle"]
        \/ pc' = pc
     /\ UNCHANGED <<now, held, tries, reruns>>

\* The process dies, or gives up after a minute without redis.
Crash(r) == /\ pc[r] = "run"
            /\ pc' = [pc EXCEPT ![r] = "idle"]
            /\ UNCHANGED <<now, held, last, st, tries, reruns, ghost, lost>>

Keep == <<now, replica, last, ghost, lost>>

Dequeue(t) == /\ st[t] = "pending"
              /\ st' = [st EXCEPT ![t] = "active"]
              /\ UNCHANGED <<tries, reruns, Keep>>

Succeed(t) == /\ st[t] = "active"
              /\ st' = [st EXCEPT ![t] = "completed"]
              /\ UNCHANGED <<tries, reruns, Keep>>

Failed(t) == /\ st[t] = "active"
             /\ IF tries[t] < MaxRetry
                THEN /\ st' = [st EXCEPT ![t] = "retry"]
                     /\ tries' = [tries EXCEPT ![t] = @ + 1]
                ELSE /\ st' = [st EXCEPT ![t] = "archived"]
                     /\ tries' = tries
             /\ UNCHANGED <<reruns, Keep>>

\* The handler returns an error.
Fail(t) == Failed(t)

\* The lease ends (worker dead, or cut off while the handler runs): the recoverer.
Recover(t) == Failed(t)

Forward(t) == /\ st[t] = "retry"
              /\ st' = [st EXCEPT ![t] = "pending"]
              /\ UNCHANGED <<tries, reruns, Keep>>

Delete(t) == /\ st[t] \notin {"none", "gone", "active"}
             /\ st' = [st EXCEPT ![t] = "gone"]
             /\ UNCHANGED <<tries, reruns, Keep>>

Rerun(t) == /\ reruns < Reruns /\ st[t] \in {"completed", "archived"}
            /\ st' = [st EXCEPT ![t] = "pending"]
            /\ reruns' = reruns + 1
            /\ UNCHANGED <<tries, Keep>>

\* Every tick has come and nothing is left to do: not a deadlock of the cron.
Over == now = NTicks /\ UNCHANGED vars

Next == \/ Time
        \/ Over
        \/ \E r \in Replicas, t \in Ticks : Fire(r, t)
        \/ \E r \in Replicas : Script(r)
        \/ \E r \in Replicas : Crash(r)
        \/ \E t \in Ticks : Dequeue(t)
        \/ \E t \in Ticks : Succeed(t)
        \/ \E t \in Ticks : Fail(t)
        \/ \E t \in Ticks : Recover(t)
        \/ \E t \in Ticks : Forward(t)
        \/ \E t \in Ticks : Delete(t)
        \/ \E t \in Ticks : Rerun(t)

\* Fair: some server is alive, so its worker, forwarder and recoverer move. Nothing
\* is assumed of handlers, which may never return.
Spec == /\ Init /\ [][Next]_vars
        /\ \A t \in Ticks : /\ WF_vars(Dequeue(t))
                            /\ WF_vars(Forward(t))
                            /\ WF_vars(Recover(t))

TypeOK == /\ now \in 0..NTicks
          /\ pc \in [Replicas -> {"idle", "run"}]
          /\ held \in [Replicas -> 0..NTicks]
          /\ last \in 0..NTicks
          /\ st \in [Ticks -> {"none", "pending", "active", "retry", "completed",
                               "archived", "gone"}]
          /\ tries \in [Ticks -> 0..MaxRetry]
          /\ reruns \in 0..Reruns

\* At most one task is created per tick, however late a replica is.
OneTaskPerTick == \A t \in Ticks : made[t] <= 1

\* No task is created while the last created one is pending, active or retrying, also
\* when that is a manual rerun. A rerun of an older tick's task is not held back.
NoNewWhileUnfinished == ~overlap

\* A replica that comes late with an older tick creates nothing.
CreatedInOrder == ~disorder

\* The key is the last tick enqueued, not the last tick seen.
KeyIsLastCreated == last = newest

\* A script run that makes no task has a reason: its tick has or had one, a newer tick
\* has one, or the last created task is unfinished right then. So a task that is
\* archived, completed or deleted never holds a later tick back.
SkipIsJustified == ~lost

\* No run stays unfinished for ever, also when its handler never returns: with
\* SkipIsJustified, a failed or dead run blocks only for a bounded number of tries.
Settles == \A t \in Ticks : Unfinished(st[t]) ~> ~Unfinished(st[t])

\* Situations that the checks above must reach.
SkippedThenRan == made[1] = 1 /\ made[2] = 0 /\ made[3] = 1
RanAfterArchived == st[1] = "archived" /\ made[2] = 1
LateReplica == \E r \in Replicas : pc[r] = "run" /\ held[r] < last
LateAfterDelete == \E r \in Replicas : pc[r] = "run" /\ st[held[r]] = "gone"
RerunBlocks == \E r \in Replicas : /\ pc[r] = "run" /\ held[r] > last /\ last # 0
                                   /\ reruns > 0 /\ st[last] = "pending"
====
