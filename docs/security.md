# Security model

This page states whom the operator trusts and what it does with the access it has.
To report a vulnerability, follow [SECURITY.md](../SECURITY.md).

## Who may write the custom resources

The operator acts for whoever can create or edit its custom resources.
Treat write access to `ValkeyStandalone`, `ValkeySentinel`, `ValkeyCluster` and `ValkeyUser` as a privilege.

- A person who can write a resource sets the images (`spec.image`, `spec.backup.uploaderImage`,
  `spec.metrics.image`), the service account and the Secrets it names.
- The operator runs with a cluster role.
  Its markers grant `get`, `list`, `watch`, `create`, `patch` and `delete` on Secrets.
  See the table in [install](install.md).
- Grant write access to these kinds only to people who may run workloads and read Secrets in that
  namespace.
- A `ValkeyUser` creates an account on the instance it targets.
  The target is in the same namespace.
  The ACL rules in the resource decide what the account may do.
- Give each team its own namespace, and bind roles per namespace.
- The `--watch-namespaces` flag limits which namespaces the operator reconciles.

## What a Secret reference exposes

Every Secret reference in the API is a name in the namespace of the resource.
The types are `LocalObjectReference`, which carries no namespace field.

| Reference | What the operator does with it |
| --- | --- |
| `spec.auth.secretRef` | Reads the password. Never writes the Secret. |
| `spec.tls.secretRef` | Reads the certificate, key and CA, and mounts the Secret into the members. |
| `spec.backup.s3.credentialsSecretRef` | Passes the keys to the backup Jobs as environment variables from the Secret. |
| `spec.restore.s3.credentialsSecretRef` | Passes the keys to the restore init container the same way. |
| `ValkeyUser` `passwordSecretRef` | Reads the password and applies it to the members. Never writes the Secret. |

- The generated password Secret `<instance>-auth` holds the admin password.
  Anyone who reads it has full access to the instance.
- The configuration Secret `<instance>-config` holds the rendered `valkey.conf`.
  Valkey has no file based `requirepass`, so the password is in that file.
  Treat read access to it like read access to the password Secret.
- A pod with a `secretKeyRef` environment variable exposes the value to anyone who can exec into it.
  Restrict `pods/exec` in the namespace.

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
  The backup Job pods carry the instance labels, so the policy counts them as members.
  An empty `clients` list lets no application in.
- The cluster bus accepts the members only.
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
Clients that hold the old password stop working once a member restarts with the new one.
Rotate the clients together with the Secret.
The steps are in [authentication](authentication.md).

The operator never rewrites a generated Secret, and it reads it again on every pass.
To rotate a generated password, edit the value in `<instance>-auth`.
Or set `spec.auth.secretRef` to a Secret that you manage.

## Backups

A snapshot holds the whole data set.

- The operator requires an `https://` endpoint for a backup.
- The bucket and its access rules are yours.
- The upload script calls `put-object`, `list-objects-v2` and `delete-object`.
  The credentials need those three on the prefix, and the restore needs `get-object`.
- The script passes no encryption option to the upload.

## Where the operator trusts the cluster

- It trusts the Kubernetes API server and cert-manager.
- Status is display only.
  A person who can edit the status subresource changes what `kubectl get` prints and nothing else.
