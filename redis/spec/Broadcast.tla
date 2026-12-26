---- MODULE Broadcast ----
(* Broadcast of the redis module: one loop per service that reads the Redis
   subscription itself and fans messages out to local WebSocket subscribers,
   and closes them when a message may have been lost.

   Models code, transcribed by hand; it was checked as a design first, see
   docs/superpowers/specs/2026-12-26-db-redis-asynq-design.md, sections redis
   and Verification. Source read at 58ad42d, redis/broadcast.go:
   - 301-327 Run: HandleError and Lose after receive returns, Stop
   - 337-370 receive: Connect, Receive, HandleSubscription, HandlePong
   - 374-385 ping: what makes PingAnswered and ReceiveTimedOut happen
   - 123-139 confirm, lose; 143-148 end: Closed
   - 160-179 subscribe: Register; 188-199 deliver: Deliver
   - 212-282 WsSubChannel: Register (503), Read, Deadline
   The shared state is the confirmed flag, the subscriber set and each
   subscriber's buffer. The tests of the losses are in redis/loss_test.go.

   go-redis v9.23.0 (~/go/pkg/mod), read on 2026-12-26; "measured" lines were
   also run that day against a scripted TCP server (RESP2, go1.26):
   - ReceiveTimeout dials and resubscribes by itself when it holds no
     connection (pubsub.go:68-70, 108-141, 470-476).
   - A read error other than a timeout closes the connection and opens a new
     one with SUBSCRIBE before the error is returned (pubsub.go:207-209,
     212-228, error.go:188-228). Measured: one EOF, two connections.
   - A read timeout is returned as an error but the connection is kept
     (pubsub.go:487, error.go:219-224). Measured.
   - Bytes of a reply read before the timeout are gone. Measured: a message
     that stalled mid-frame came out as Pong("broadcast") and Pong("hello"),
     without an error. newMessage turns any string into a Pong
     (pubsub.go:377-381).
   - Ping only writes; the reply is read by Receive (pubsub.go:311-328).
     Measured: nil against a silent server. It dials and resubscribes when
     there is no connection, and reconnects itself when the write fails.
   - A silent reconnect: releaseConn reconnects a connection marked unusable
     or for handoff even when the read or write succeeded (pubsub.go:201-205).
     Receive and Ping then return no error. The mark comes from a MOVING push
     under RESP3 (maintnotifications/push_notification_handler.go:194).
   - Every new connection with channels sends SUBSCRIBE before anything else
     can be written on it (pubsub.go:135), so its first reply is a
     *Subscription (pubsub.go:387-393).
   - Subscribe records the channel only after its own write (pubsub.go:276-287),
     so when that write fails the connection that replaces it subscribes to
     nothing and still answers pings. Client.Subscribe drops the error
     (redis.go:2961-2965). Read, not measured.

   The algorithm:
   - The loop calls ReceiveTimeout; another goroutine calls Ping more often
     than the timeout, so a healthy connection never times out.
   - Every receive error, a timeout included, is a loss. So is a *Subscription
     while confirmed, a Pong while not confirmed, and the end of the loop.
   - A loss clears confirmed and closes all subscribers in one critical
     section, then closes the PubSub; the loop subscribes with a new one.
   - Registration checks confirmed, adds the subscriber and buffers the
     "subscribed" frame in one critical section.

   Assumptions:
   - Redis delivers in order on one connection and drops nothing while it
     lives; SUBSCRIBE is answered before any later reply on that connection.
   - A half-open connection never delivers again; its writes still succeed.
   - A healthy connection answers each ping within the read timeout. A slower
     answer is a Stall.
   - go-redis holds one connection, so a replaced one is never read again.
   - A client that stops reading is closed by the write or pong deadline.
   - Deliver is one step: a subscriber that registers during it has no claim
     to that message, which was published before it registered.
   - Faults, publishes, registrations and Stop have no fairness; every other
     step is weakly fair. *)
EXTENDS Naturals, Sequences

CONSTANTS Subs, MaxPub, Buf,
          Drops,        \* connections that die with an error
          Halves,       \* connections that go half-open
          Stalls,       \* replies that stall past the read timeout
          Swaps,        \* silent reconnects inside go-redis
          SubFails,     \* new PubSubs whose SUBSCRIBE is never sent
          Stops,        \* the Run context is cancelled
          SlowClients   \* clients that stop reading

VARIABLES conn,      \* the connection go-redis holds
          inbox,     \* what Receive returned and the loop has not handled
          confirmed, \* the flag under the mutex
          stopped,
          npub,
          sub,       \* per subscriber
          left       \* faults still to happen

vars == <<conn, inbox, confirmed, stopped, npub, sub, left>>

Frame == 0                 \* the "subscribed" frame; messages are 1..MaxPub
SubAck == [k |-> "sub", n |-> 0]
Pong == [k |-> "pong", n |-> 0]
Msg(n) == [k |-> "msg", n |-> n]
Empty == [k |-> "none", n |-> 0]
Err == [k |-> "err", n |-> 0]
Timeout == [k |-> "timeout", n |-> 0]

\* st: none, up, dead (reading it fails) or half. subd: Redis has our SUBSCRIBE.
\* q: replies on the way. torn: the head reply has stalled halfway.
NoConn == [st |-> "none", subd |-> FALSE, nosub |-> FALSE, torn |-> FALSE, q |-> <<>>]
Fresh == [NoConn EXCEPT !.st = "up"]

Init == /\ conn = NoConn
        /\ inbox = Empty
        /\ confirmed = FALSE
        /\ stopped = FALSE
        /\ npub = 0
        /\ sub = [s \in Subs |-> [st |-> "new", buf |-> <<>>, got |-> <<>>, join |-> 0,
                                  why |-> "", slow |-> FALSE]]
        /\ left = [drop |-> Drops, half |-> Halves, stall |-> Stalls, swap |-> Swaps,
                   subfail |-> SubFails, stop |-> Stops, slow |-> SlowClients]

Open(s) == sub[s].st = "open"
Closed(x, why) == [x EXCEPT !.st = "closed", !.why = why, !.buf = <<>>]
CloseAll(why) == [s \in Subs |-> IF Open(s) THEN Closed(sub[s], why) ELSE sub[s]]

\* The loop (or go-redis, for it) dials and writes SUBSCRIBE.
Connect ==
  /\ ~stopped /\ conn.st = "none" /\ inbox = Empty
  /\ conn' = Fresh
  /\ UNCHANGED <<inbox, confirmed, stopped, npub, sub, left>>

\* The same, when the SUBSCRIBE write fails: a connection subscribed to nothing.
ConnectUnsubscribed ==
  /\ ~stopped /\ conn.st = "none" /\ inbox = Empty /\ left.subfail > 0
  /\ conn' = [Fresh EXCEPT !.nosub = TRUE]
  /\ left' = [left EXCEPT !.subfail = @ - 1]
  /\ UNCHANGED <<inbox, confirmed, stopped, npub, sub>>

ServerSubscribes ==
  /\ conn.st = "up" /\ ~conn.subd /\ ~conn.nosub
  /\ conn' = [conn EXCEPT !.subd = TRUE, !.q = Append(@, SubAck)]
  /\ UNCHANGED <<inbox, confirmed, stopped, npub, sub, left>>

\* Only the Pong on an unsubscribed connection changes anything, so only that one is modelled.
PingAnswered ==
  /\ conn.st = "up" /\ conn.nosub /\ conn.q = <<>>
  /\ conn' = [conn EXCEPT !.q = <<Pong>>]
  /\ UNCHANGED <<inbox, confirmed, stopped, npub, sub, left>>

Publish ==
  /\ npub < MaxPub
  /\ npub' = npub + 1
  /\ conn' = IF conn.st = "up" /\ conn.subd
             THEN [conn EXCEPT !.q = Append(@, Msg(npub + 1))]
             ELSE conn
  /\ UNCHANGED <<inbox, confirmed, stopped, sub, left>>

\* The connection dies. What was on the way may still be read first, or not.
Drop ==
  /\ left.drop > 0 /\ conn.st \in {"up", "half"}
  /\ \E keep \in BOOLEAN :
       conn' = [conn EXCEPT !.st = "dead", !.torn = FALSE, !.q = IF keep THEN @ ELSE <<>>]
  /\ left' = [left EXCEPT !.drop = @ - 1]
  /\ UNCHANGED <<inbox, confirmed, stopped, npub, sub>>

HalfOpen ==
  /\ left.half > 0 /\ conn.st = "up"
  /\ conn' = [conn EXCEPT !.st = "half", !.torn = FALSE, !.q = <<>>]
  /\ left' = [left EXCEPT !.half = @ - 1]
  /\ UNCHANGED <<inbox, confirmed, stopped, npub, sub>>

Stall ==
  /\ left.stall > 0 /\ conn.st = "up" /\ ~conn.torn /\ conn.q # <<>>
  /\ conn' = [conn EXCEPT !.torn = TRUE]
  /\ left' = [left EXCEPT !.stall = @ - 1]
  /\ UNCHANGED <<inbox, confirmed, stopped, npub, sub>>

\* go-redis replaces the connection and nobody gets an error.
Swap ==
  /\ left.swap > 0 /\ conn.st # "none"
  /\ conn' = Fresh
  /\ left' = [left EXCEPT !.swap = @ - 1]
  /\ UNCHANGED <<inbox, confirmed, stopped, npub, sub>>

Receive ==
  /\ ~stopped /\ inbox = Empty /\ conn.q # <<>> /\ ~conn.torn
  /\ inbox' = Head(conn.q)
  /\ conn' = [conn EXCEPT !.q = Tail(@)]
  /\ UNCHANGED <<confirmed, stopped, npub, sub, left>>

\* go-redis reconnects before it returns the error, or fails to.
ReceiveError ==
  /\ ~stopped /\ inbox = Empty /\ conn.st = "dead" /\ conn.q = <<>>
  /\ inbox' = Err
  /\ conn' \in {Fresh, NoConn}
  /\ UNCHANGED <<confirmed, stopped, npub, sub, left>>

\* The deadline passes: the connection is silent, or a reply stalled halfway and
\* the bytes read so far are lost. go-redis keeps the connection.
ReceiveTimedOut ==
  /\ ~stopped /\ inbox = Empty /\ (conn.st = "half" \/ conn.torn)
  /\ inbox' = Timeout
  /\ conn' = IF conn.torn THEN [conn EXCEPT !.torn = FALSE, !.q = Tail(@)] ELSE conn
  /\ UNCHANGED <<confirmed, stopped, npub, sub, left>>

\* One critical section: clear the flag, close everybody. Then discard the PubSub.
Lose ==
  /\ confirmed' = FALSE
  /\ sub' = CloseAll("loss")
  /\ conn' = NoConn

HandleError ==
  /\ inbox.k \in {"err", "timeout"}
  /\ Lose
  /\ inbox' = Empty
  /\ UNCHANGED <<stopped, npub, left>>

HandleSubscription ==
  /\ inbox.k = "sub"
  /\ IF confirmed
     THEN Lose
     ELSE confirmed' = TRUE /\ UNCHANGED <<sub, conn>>
  /\ inbox' = Empty
  /\ UNCHANGED <<stopped, npub, left>>

HandlePong ==
  /\ inbox.k = "pong"
  /\ IF ~confirmed
     THEN Lose
     ELSE UNCHANGED <<confirmed, sub, conn>>
  /\ inbox' = Empty
  /\ UNCHANGED <<stopped, npub, left>>

\* deliver: never blocks; a full buffer closes the subscriber (1013).
Delivered(x, n) == IF Len(x.buf) < Buf
                   THEN [x EXCEPT !.buf = Append(@, n)]
                   ELSE Closed(x, "full")

Deliver ==
  /\ inbox.k = "msg"
  /\ sub' = [s \in Subs |-> IF Open(s) THEN Delivered(sub[s], inbox.n) ELSE sub[s]]
  /\ inbox' = Empty
  /\ UNCHANGED <<conn, confirmed, stopped, npub, left>>

\* The Run context is cancelled: the loop ends, which is a loss too.
Stop ==
  /\ left.stop > 0 /\ ~stopped
  /\ stopped' = TRUE
  /\ Lose
  /\ inbox' = Empty
  /\ left' = [left EXCEPT !.stop = @ - 1]
  /\ UNCHANGED npub

Register(s) ==
  /\ sub[s].st = "new"
  /\ sub' = [sub EXCEPT ![s] =
                IF confirmed
                THEN [@ EXCEPT !.st = "open", !.buf = <<Frame>>, !.join = npub]
                ELSE [@ EXCEPT !.st = "refused"]]
  /\ UNCHANGED <<conn, inbox, confirmed, stopped, npub, left>>

\* The client reads the next frame.
Read(s) ==
  /\ Open(s) /\ ~sub[s].slow /\ sub[s].buf # <<>>
  /\ sub' = [sub EXCEPT ![s].got = Append(@, Head(sub[s].buf)), ![s].buf = Tail(@)]
  /\ UNCHANGED <<conn, inbox, confirmed, stopped, npub, left>>

StopsReading(s) ==
  /\ left.slow > 0 /\ Open(s) /\ ~sub[s].slow
  /\ sub' = [sub EXCEPT ![s].slow = TRUE]
  /\ left' = [left EXCEPT !.slow = @ - 1]
  /\ UNCHANGED <<conn, inbox, confirmed, stopped, npub>>

Deadline(s) ==
  /\ Open(s) /\ sub[s].slow
  /\ sub' = [sub EXCEPT ![s] = Closed(@, "deadline")]
  /\ UNCHANGED <<conn, inbox, confirmed, stopped, npub, left>>

\* Nothing left to do; stutter so that this is not reported as a deadlock.
Quiet == /\ inbox = Empty
         /\ stopped \/ (confirmed /\ conn.st = "up" /\ conn.q = <<>>)
         /\ \A s \in Subs : sub[s].st # "new" /\ (Open(s) => sub[s].buf = <<>>)
Done == Quiet /\ UNCHANGED vars

Next == \/ Connect \/ ConnectUnsubscribed \/ ServerSubscribes \/ PingAnswered
        \/ Publish \/ Drop \/ HalfOpen \/ Stall \/ Swap \/ Stop
        \/ Receive \/ ReceiveError \/ ReceiveTimedOut
        \/ HandleError \/ HandleSubscription \/ HandlePong \/ Deliver
        \/ \E s \in Subs : Register(s)
        \/ \E s \in Subs : Read(s)
        \/ \E s \in Subs : StopsReading(s)
        \/ \E s \in Subs : Deadline(s)
        \/ Done

Fairness ==
  /\ WF_vars(Connect) /\ WF_vars(ServerSubscribes) /\ WF_vars(PingAnswered)
  /\ WF_vars(Receive) /\ WF_vars(ReceiveError) /\ WF_vars(ReceiveTimedOut)
  /\ WF_vars(HandleError) /\ WF_vars(HandleSubscription) /\ WF_vars(HandlePong) /\ WF_vars(Deliver)
  /\ \A s \in Subs : WF_vars(Read(s)) /\ WF_vars(Deadline(s))

Spec == Init /\ [][Next]_vars /\ Fairness

----
Range(q) == {q[i] : i \in 1..Len(q)}
All(s) == sub[s].got \o sub[s].buf

TypeOK == /\ conn.st \in {"none", "up", "dead", "half"}
          /\ inbox.k \in {"none", "sub", "pong", "msg", "err", "timeout"}
          /\ npub \in 0..MaxPub
          /\ \A s \in Subs : /\ sub[s].st \in {"new", "open", "closed", "refused"}
                             /\ Len(sub[s].buf) <= Buf

\* What a subscriber reads or has buffered is in publish order, and every message
\* published after it registered and before one it has is there too.
NoGap == \A s \in Subs : \A i \in 1..Len(All(s)) :
           /\ \A j \in 1..(i - 1) : All(s)[j] < All(s)[i]
           /\ \A n \in (sub[s].join + 1)..(All(s)[i] - 1) : n \in Range(All(s))

FrameFirst == \A s \in Subs : All(s) # <<>> => All(s)[1] = Frame

\* Nobody is closed for a loss when nothing went wrong.
NoNeedlessClose ==
  (\E s \in Subs : sub[s].why = "loss") =>
     left # [drop |-> Drops, half |-> Halves, stall |-> Stalls, swap |-> Swaps,
             subfail |-> SubFails, stop |-> Stops, slow |-> left.slow]

\* Every message published after the "subscribed" frame arrives, or the subscriber is closed.
MissedThenClosed ==
  \A s \in Subs : \A n \in 1..MaxPub :
     (Open(s) /\ sub[s].join < n /\ n <= npub) ~> (n \in Range(sub[s].got) \/ sub[s].st = "closed")

\* A subscriber that is open while the subscription is gone, noticed or not, is closed.
Broken == conn.st # "up" \/ ~conn.subd
DeadIsClosed == \A s \in Subs : (Open(s) /\ Broken) ~> (sub[s].st = "closed")

\* When the faults are over, subscriptions are accepted again.
Recovers == <>[]confirmed \/ <>stopped

----
\* States the properties depend on.
AcceptedWhileHalf == conn.st = "half" /\ confirmed /\ \E s \in Subs : Open(s) /\ sub[s].buf = <<Frame>>
AcceptedBeforeErrorHandled == inbox = Err /\ confirmed /\ \E s \in Subs : Open(s)
AcceptedAfterSwap == left.swap < Swaps /\ confirmed /\ ~conn.subd /\ conn.st = "up"
                     /\ \E s \in Subs : Open(s)
SecondSubscription == inbox = SubAck /\ confirmed
PongUnconfirmed == inbox = Pong /\ ~confirmed
TornTimeout == inbox = Timeout /\ conn.st = "up"
BufferFull == \E s \in Subs : sub[s].why = "full"
DeadlineClosed == \E s \in Subs : sub[s].why = "deadline"
Refused == \E s \in Subs : sub[s].st = "refused"
====
