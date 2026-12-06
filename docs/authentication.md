# Authentication

Every instance requires a password by default.
The fields live under `spec.auth`.

| Field | Default | Meaning |
| --- | --- | --- |
| `enabled` | `true` | Turns on `requirepass` and the matching replication credential. |
| `secretRef.name` | none | A Secret you own that holds the password. |
| `passwordKey` | `password` | The key inside the Secret. |

## Generated password

With no `secretRef`, the operator generates a password.
It stores the password in the Secret `<instance>-auth`, under the key `passwordKey`.
The Secret name is also in `status.authSecretName`.

- The password is 32 random bytes, encoded as URL safe base64.
- The operator creates the Secret once and never rewrites it.
  A reconcile that finds the Secret reads it.
- The instance owns the Secret.
  Deleting the instance deletes the Secret.

Read it without printing it.

```sh
PASSWORD="$(kubectl get secret <instance>-auth -o jsonpath='{.data.password}' | base64 -d)"
```

## Your own Secret

Point `secretRef` at a Secret in the same namespace.

```yaml
spec:
  auth:
    enabled: true
    secretRef:
      name: valkey-password
    passwordKey: password
```

The operator reads this Secret.
It never creates, rewrites or deletes it.
A missing Secret, a missing key or an empty value stops the reconcile with an error.

## Where the password lands

- In the client Secret you read.
- In the rendered configuration Secret `<instance>-config`.
  Valkey has no file based `requirepass`, so the password is part of `valkey.conf`.
- In the environment of the backup jobs and the exporter, by Secret reference.

Anyone who can read Secrets in the namespace can read all of them.
See [security](security.md).

## Rotate the password

1. Change the value in the Secret.
   For a generated Secret, edit `<instance>-auth`.
   For your own Secret, edit that Secret.
2. The operator sees a new Secret version and renders a new `valkey.conf`.
   The configuration hash on the pod template changes.
   The operator does not watch a Secret you own.
   It notices on its next pass, which runs every 30 seconds on a settled instance.
3. Under `upgradeStrategy: RollingFailover`, the operator restarts the members one at a time.
   It fails the primary over first.
4. Under `upgradeStrategy: OnDelete`, the operator restarts nothing.
   Delete the pods yourself.
5. Update every client to the new password.

Clients that hold the old password fail to authenticate once a member restarts.
Plan the client change alongside the rotation.

The operator does not rotate a password on its own.
Passwords of a `ValkeyUser` are separate, see [users](users.md).

## Turning authentication off

`spec.auth.enabled: false` renders no `requirepass`.
Every pod that reaches the client Service can then read and write all data.
Pair it with a network policy, see [security](security.md).
