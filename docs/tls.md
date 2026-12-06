# TLS

TLS encrypts client traffic, replication, the cluster bus and sentinel traffic.
The fields live under `spec.tls`.

| Field | Default | Meaning |
| --- | --- | --- |
| `enabled` | `false` | Serves TLS. |
| `secretRef.name` | none | A Secret of type `kubernetes.io/tls` that you provide. |
| `issuerRef.name` | none | A cert-manager issuer. The operator requests the certificate. |
| `issuerRef.kind` | `Issuer` | `Issuer` or `ClusterIssuer`. |
| `requireClientCerts` | `false` | Closes the plain port and demands mutual TLS. |

With TLS on, set exactly one of `secretRef` and `issuerRef`.
The API server rejects both and rejects neither.

## Your own certificate

The Secret holds `tls.crt`, `tls.key` and `ca.crt`.
Keep `ca.crt` in the Secret in every case.
The members, the sentinels and the metrics exporter point at `ca.crt` in the mounted Secret, under `/etc/valkey-tls`.
Only the operator's own client and the backup dump fall back to the system roots without it.
Without `ca.crt` they point at a file that does not exist, even with a public CA.

```yaml
spec:
  tls:
    enabled: true
    secretRef:
      name: valkey-tls
```

The Secret must exist.
A missing Secret is reported as `Progressing`, not as a failure.

## A cert-manager certificate

cert-manager must be installed.
The operator creates a `Certificate` and renews through cert-manager.
Both the `Certificate` and its Secret are named `<instance>-tls`.

```yaml
spec:
  tls:
    enabled: true
    issuerRef:
      name: valkey-issuer
      kind: ClusterIssuer
```

The certificate requests the server auth and the client auth usage.
A replica is a client of its primary, and a cluster node is a client of every peer.
It covers these names:

- The client Service in its short, namespaced and `svc` forms.
- The headless Service and a wildcard for each member.
- For sentinel, the sentinel Service and a wildcard for each sentinel.
- For standalone and sentinel, the replicas Service.

The common name is the instance name.
The cluster domain is fixed to `cluster.local`.

When the Certificate CRD is missing, the `TLSReady` condition is false with the reason
`CustomResourceDefinitionMissing`.
Install cert-manager, or use `secretRef`.

## Ports

| Port | Number | Behaviour |
| --- | --- | --- |
| Plain client port | 6379 | Open with TLS on, closed with `requireClientCerts` |
| TLS client port | 6380 | Open with TLS on |
| Sentinel plain port | 26379 | Closed with TLS on |
| Sentinel TLS port | 26380 | Open with TLS on |
| Cluster bus | client port plus 10000 | `16379`, or `16380` with TLS |

Turning TLS on alone does not break existing clients.
The plain port stays open so clients can move one by one.
Plain traffic is unencrypted until you set `requireClientCerts: true`.
After that, a client without a certificate stops working.

The client Service lists `6380` as `valkey-tls` while TLS is on.
Port `6379` stays on the Service.

## What the operator encrypts

- Replication runs over TLS (`tls-replication yes`).
- In a cluster, the bus runs over TLS (`tls-cluster yes`).
- Every connection the operator makes to a member uses TLS and the TLS port.
  This covers observation, failover, reshard, users and the backup dump.
- The sentinels serve TLS only.

The metrics exporter sidecar connects to its member with TLS as well.

## Client examples

```sh
valkey-cli --tls --cacert ca.crt -p 6380 PING
```

With `requireClientCerts`, add the client certificate and key.

```sh
valkey-cli --tls --cacert ca.crt --cert tls.crt --key tls.key -p 6380 PING
```

## Rotation

cert-manager renews the Secret, and the members mount it.
The code does not show how a running member picks up a renewed certificate.
Check that behaviour before you rely on automatic rotation.
See [limits](limits.md).
