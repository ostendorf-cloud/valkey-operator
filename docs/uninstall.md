# Uninstall

This page covers removing an instance, a user and the operator.

## Remove an instance

Delete the custom resource.

```sh
kubectl delete valkeystandalone valkeystandalone-sample
```

The operator sets an owner reference on every object it creates.
Kubernetes garbage collection removes them.
This covers the StatefulSets, the Services, the generated Secrets, the budgets,
the network policy and the backup resources.

The volumes stay.
The operator sets no retention policy on the volume claims of a StatefulSet.
Kubernetes keeps the claims when the StatefulSet goes.
They hold the data.
List and delete them when you no longer need the data.

```sh
kubectl get pvc -l app.kubernetes.io/instance=valkeystandalone-sample
kubectl delete pvc -l app.kubernetes.io/instance=valkeystandalone-sample
```

Check the list before you delete.
A deleted volume cannot be recovered.
The reclaim policy of the storage class decides what happens to the volume behind it.

Snapshots in the S3 bucket stay.
The operator never deletes a snapshot except by retention.
Delete them in the bucket.

A generated password Secret goes with the instance.
A Secret that you provide stays.

## Remove a user

Delete the `ValkeyUser`.

```sh
kubectl delete valkeyuser valkeyuser-sample
```

A finalizer removes the account from every running member first.
The operator must run for this to finish.
When the target is gone or going, the finalizer releases the resource at once.

## Remove the operator

Delete the `ValkeyUser` resources first.
Without the operator, nothing runs their finalizer, and the resources hang in `Terminating`.

```sh
helm uninstall valkey-operator --namespace valkey-operator
```

- `helm uninstall` removes the manager and its RBAC.
- The CRDs stay, because Helm never deletes a CRD.
  The custom resources stay with them.
- The Valkey workloads and Secrets the operator created stay.
  Nothing reconciles them anymore.

## Remove the CRDs

Deleting a CRD deletes every instance of that kind in the cluster.

```sh
kubectl delete -f charts/valkey-operator/crds
```

Do this only after you have removed the instances you want to keep gone.
Back up first, see [backup and restore](backup-and-restore.md).
