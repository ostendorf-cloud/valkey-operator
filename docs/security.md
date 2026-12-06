# Security model

This page states whom the operator trusts and what it does with the access it has.
To report a vulnerability, follow [SECURITY.md](../SECURITY.md).

## Who may write the custom resources

The operator acts for whoever can create or edit its custom resources.
Treat write access to `ValkeyStandalone`, `ValkeySentinel`, `ValkeyCluster` and `ValkeyUser` as a privilege.

- A person who can write a resource decides the images, the pod settings and the Secrets it names.
- The operator runs with a cluster wide role.
  See the table in [install](install.md).
- Grant write access to these kinds only to people who may run workloads and read Secrets in that namespace.
- A `ValkeyUser` can create accounts on the instance it targets.
  The target must be in the same namespace.
- Give each team its own namespace, and bind roles per namespace.
- The `--watch-namespaces` flag limits which namespaces the operator reconciles.

## What a Secret reference exposes

The operator reads a Secret by the name given in the spec.
It reads in the namespace of the resource only.

| Reference | What the operator does with it |
| --- | --- |
| `spec.auth.secretRef` | Reads the password. Never writes the Secret. |
| `spec.tls.secretRef` | Reads the certificate, key and CA. Mounts them into the members. |
| `spec.backup.s3.credentialsSecretRef` | Hands the keys to the backup and restore Jobs as environment values from the Secret. |
| `spec.restore.s3.credentialsSecretRef` | Hands the keys to the restore init container. |
| `ValkeyUser` password reference | Reads the password and applies it to the members. |

- Anyone who can read the pods of an instance can read the Secrets those pods use.
  Restrict `get` on pods, `exec` and Secrets in that namespace.
- The generated password Secret `<instance>-auth` holds the admin password.
  Anyone who reads it has full access to the instance.
- The rendered configuration Secret is `<instance>-config`.
  It holds the settings the operator renders.

## Pod hardening

The member containers set these fields.
The builders in `internal/valkey/statefulset.go` define them.

- Non root user and group, with a runtime default seccomp profile.
- No privilege escalation, and every Linux capability dropped.
- A read only root file system.

## Network exposure

- The Services are `ClusterIP`.
  The operator creates no `LoadBalancer`, `NodePort` or Ingress.
- With `spec.networkPolicy.enabled`, the operator creates `<instance>-ingress`.
  It restricts ingress only and is not a default deny policy.
  Egress stays open.
  The policy needs a network plugin that enforces it.
- Only the peers in `spec.networkPolicy.clients`, the instance members and the pods in
  `spec.networkPolicy.operator` reach the client port.
  An empty `clients` list lets no application in.
- The exporter port accepts only the namespaces in `monitoringNamespaceSelector`.
  An empty selector lets nothing scrape it.

## TLS and the plain port

With TLS on, the plain client port 6379 stays open until you set `requireClientCerts: true`.
Traffic on that port is unencrypted.
Use a network policy to restrict it, or close it with `requireClientCerts`.
See [TLS](tls.md).

Every connection the operator makes to a member uses the instance TLS settings.

## Password rotation

A password change is a rollout.
Change the Secret, and the operator restarts the members one at a time.
Clients with the old password fail after their member restarts.
Rotate the clients together with the Secret.
The steps are in [authentication](authentication.md).

The operator never rewrites a generated Secret.
To rotate the password, set `spec.auth.secretRef` to a Secret that you manage.

## Backups

A snapshot holds the whole data set.

- The operator requires an `https://` endpoint for a backup.
- The bucket and its access rules are yours.
  Grant the credentials write and delete on the prefix only.
- The snapshot is not encrypted by the operator.
  Use bucket side encryption.

## Where the operator trusts the cluster

- It trusts the Kubernetes API server and cert-manager.
- Status is display only.
  A person who can edit the status subresource changes what `kubectl get` prints and nothing else.
