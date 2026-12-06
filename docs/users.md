# Users

A `ValkeyUser` creates a scoped ACL user on an existing instance.
An application gets its own credentials.
Nobody shares the instance password.
The short name is `vku`.

## The sample

```yaml
apiVersion: valkey.ostendorf.cloud/v1alpha1
kind: ValkeyUser
metadata:
  name: valkeyuser-sample
spec:
  targetRef:
    kind: ValkeySentinel
    name: valkeysentinel-sample
  username: orders
  acl:
    keyPatterns:
      - "orders:*"
    commandRules:
      - "+@read"
      - "+@write"
```

Apply it with the sample file.

```sh
kubectl apply -f config/samples/valkey_v1alpha1_valkeyuser.yaml
kubectl get valkeyuser valkeyuser-sample -o yaml
```

## Fields

| Field | Default | Meaning |
| --- | --- | --- |
| `targetRef.kind` | none | `ValkeyStandalone`, `ValkeySentinel` or `ValkeyCluster`. Immutable. |
| `targetRef.name` | none | The target in the same namespace. Immutable. |
| `username` | none | The name in Valkey. Letters, digits, `.`, `_` and `-`. Immutable. |
| `passwordSecretRef.name` | none | A Secret that holds the password. Empty generates one. |
| `passwordKey` | `password` | The key inside the Secret. |
| `acl.keyPatterns` | none | Key patterns the user may touch. Empty grants no key access. |
| `acl.channelPatterns` | none | Pub/sub channel patterns. Empty grants no channel access. |
| `acl.commandRules` | none | ACL command rules, applied in order. |
| `enabled` | `true` | Set `false` to lock the account out and keep the definition. |

The user starts with no permissions and gets exactly what the lists grant.
The `*` pattern maps to `allkeys` or `allchannels`.
Command rules use the upstream ACL syntax, see the [Valkey ACL documentation](https://valkey.io/topics/acl/).

## Password

- With `passwordSecretRef`, the operator reads your Secret.
  It never creates or rewrites it.
- Without it, the operator generates a password.
  It stores the password in the Secret `<ValkeyUser name>-valkey-user`, under `passwordKey`.
  The Secret name derives from the ValkeyUser object name, not from `username`.
  The ValkeyUser owns the Secret.
- `status.passwordSecretName` names the Secret in both cases.

To rotate the password, change the value in the Secret.
The operator applies it to the members on a later pass.
No pod restarts, because users are applied to the running members.

## How the operator applies a user

- The operator runs `ACL SETUSER` on every data member of the target.
  It resets the user first, then applies the rules, so no old permission stays granted.
- Sentinel processes hold no data users and get none.
- `status.appliedToMembers` counts the members that carry the current ACL.
  In a cluster every node must carry it.
- The users live in the running process, not in a file.
  A member that restarts has no users until the next reconcile applies them again.
  The events of a restarted pod wake the users of its target.
- A ValkeyUser holds a finalizer.
  Deleting it runs `ACL DELUSER` on the members before the resource goes away.

## Rules the operator enforces

- The username `default` is reserved.
  The instance password belongs to it.
  A ValkeyUser that names it is rejected with the reason `InvalidSpec`.
- Two ValkeyUsers with the same username on one target conflict.
  The second reports `UsernameConflict`.
- A target that does not exist reports `TargetNotFound`.
  Creating the target fixes it without a change to the user.

See [monitoring](monitoring.md) for every reason.

## Connect as the user

```sh
USER_PASSWORD="$(kubectl get secret valkeyuser-sample-valkey-user -o jsonpath='{.data.password}' | base64 -d)"
```

```sh
VALKEYCLI_AUTH="$USER_PASSWORD" valkey-cli --user orders -p 6379 PING
```

Run it against the client Service of the target, as in the quick start.
