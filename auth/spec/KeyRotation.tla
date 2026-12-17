---- MODULE KeyRotation ----
(* Replacing the signing key in three rolling deployments, while every
   instance keeps signing and verifying access tokens.

   Source: docs/superpowers/specs/2026-12-17-auth-kit-design.md, "Key
   rotation": a procedure for the operator. The code it relies on is
   auth/token.go: newKeys (lines 42-64) signs with signing_key alone, jwks (line
   81) lists every key, NewVerifier (lines 116-143) verifies with every listed
   key or through jwks_url.
   Source read at 161db05.
   Covers: the settings auth.keys, auth.signing_key and auth.access_ttl.

   Stage 0 is the old key alone. The deployments are:
     1. add the new key to keys;
     2. switch signing_key to the new key;
     3. remove the old key, later than access_ttl after the LAST instance got
        deployment 2, because until then an instance signs with the old key.
   A deployment reaches the instances one by one, in any order, and is finished
   on all of them before the next one starts.

   A token is valid up to and including its exp, as in go-oidc. Only the
   youngest token of each key matters: an older one expires sooner.

   Services that only verify, through jwks_url, are covered as well: in the
   worst case such a service has nothing cached and fetches the key set from
   any one instance, so it accepts a token when every instance lists its key.
   go-oidc v3.22.0 looks in its cache first and fetches when no key there fits.
   The model promises nothing about the opposite case: after deployment 3 such a
   service goes on accepting the old key until it fetches again or restarts.
   Who replaces a stolen key must restart these services.
   A service that verifies with auth.keys of its own counts as an instance: it
   takes part in every deployment.

   Assumptions: the instances' clocks agree (add the difference to the wait);
   access_ttl stays the same during the rotation; no proxy caches the JWKS.
   Not modelled: replacing a stolen key, see above; rolling back a deployment; a
   JWKS that cannot be fetched, which gives a 503. *)
EXTENDS Naturals, TLC

CONSTANTS Instances,
          TTL,     \* access_ttl
          MaxTime  \* bound on the clock

VARIABLES now,
          stage,   \* the deployment that is being rolled out or is finished
          at,      \* per instance: the deployment it runs
          doneAt,  \* time when the current deployment was finished everywhere
          exp      \* per key: exp of the youngest token it signed, or None

vars == <<now, stage, at, doneAt, exp>>

Perms == Permutations(Instances)
Keys == {"old", "new"}
Stages == 0..3
None == MaxTime + TTL + 1

Listed(s) == CASE s = 0 -> {"old"}
               [] s = 1 -> {"old", "new"}
               [] s = 2 -> {"old", "new"}
               [] s = 3 -> {"new"}
Signing(s) == IF s < 2 THEN "old" ELSE "new"

Init == /\ now = 0
        /\ stage = 0
        /\ at = [i \in Instances |-> 0]
        /\ doneAt = 0
        /\ exp = [k \in Keys |-> None]

Finished == \A i \in Instances : at[i] = stage

\* The operator starts the next deployment.
Start ==
  /\ stage < 3
  /\ Finished
  /\ stage = 2 => now > doneAt + TTL
  /\ stage' = stage + 1
  /\ UNCHANGED <<now, at, doneAt, exp>>

\* The deployment reaches one instance.
Deploy(i) ==
  /\ at[i] # stage
  /\ at' = [at EXCEPT ![i] = stage]
  /\ doneAt' = now
  /\ UNCHANGED <<now, stage, exp>>

Sign(i) ==
  /\ exp' = [exp EXCEPT ![Signing(at[i])] = now + TTL]
  /\ UNCHANGED <<now, stage, at, doneAt>>

Tick ==
  /\ now < MaxTime
  /\ now' = now + 1
  /\ UNCHANGED <<stage, at, doneAt, exp>>

Next == \/ Start
        \/ \E i \in Instances : Deploy(i)
        \/ \E i \in Instances : Sign(i)
        \/ Tick

Spec == Init /\ [][Next]_vars

TypeOK == /\ now \in 0..MaxTime /\ stage \in Stages /\ doneAt \in 0..MaxTime
          /\ at \in [Instances -> Stages]
          /\ exp \in [Keys -> 0..None]

Alive(k) == exp[k] # None /\ now <= exp[k]
\* A token that has not expired verifies on every instance, at every step.
ValidTokenAccepted == \A k \in Keys : Alive(k) => \A i \in Instances : k \in Listed(at[i])

\* States the property depends on.
MixedSigners == \E i, j \in Instances : Signing(at[i]) # Signing(at[j])
\* The old key is gone everywhere and tokens of the new key are in use.
Rotated == stage = 3 /\ Finished /\ Alive("new")
OldTokenAfterSwitch == stage = 2 /\ Finished /\ Alive("old") /\ now > doneAt
====
