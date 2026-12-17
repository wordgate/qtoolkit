# auth

Passwords, login limits, e-mail codes, rotating sessions and access tokens for services.

## Models

TLA+ models of the parts where requests race. TLC tries every order of the modelled steps at
the small sizes in the `.matrix` file; the `.mutations` file lists bugs that the properties
must catch. A model is a description by hand, not the code: its header says what it assumes and
leaves out. Change the model with the code, then run both commands.

| Model | What it checks |
|---|---|
| `spec/RefreshSession` | No refresh succeeds after a revoke. A used token that arrives later than the window ends the session; one that arrives in time gets a working token, even if it waits for the lock. A token is used for the first time once. |
| `spec/EmailCode` | A code gets at most 5 wrong answers, however often it is issued again. An expired, killed, replaced or used-up code is never accepted, and a live one is never refused. `Issue` never returns a dead code. |
| `spec/KeyRotation` | During the three deployments of a key rotation, a token that has not expired verifies on every instance. |

```sh
bash <formal-verify>/scripts/tlc-matrix.sh "$PWD/auth/spec/EmailCode.matrix"
python3 <formal-verify>/scripts/mutate.py "$PWD/auth/spec/EmailCode.mutations"
```
