// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	valkeyv1alpha1 "github.com/ostendorf-cloud/valkey-operator/api/v1alpha1"
	"github.com/ostendorf-cloud/valkey-operator/internal/valkey"
)

// ValkeyStandaloneReconciler reconciles a ValkeyStandalone.
type ValkeyStandaloneReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	// Dialer opens admin connections to the members. Left nil in production, where it falls
	// back to the real client; a test supplies a fake, because an envtest API server has no
	// Valkey processes behind it.
	Dialer dialer
}

// +kubebuilder:rbac:groups=valkey.ostendorf.cloud,resources=valkeystandalones,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=valkey.ostendorf.cloud,resources=valkeystandalones/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=valkey.ostendorf.cloud,resources=valkeystandalones/finalizers,verbs=update
// +kubebuilder:rbac:groups=apps,resources=statefulsets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=core,resources=services;configmaps,verbs=get;list;watch;create;update;patch;delete
// Secrets are created, applied through server side apply (patch) and deleted, never updated.
// +kubebuilder:rbac:groups=core,resources=secrets,verbs=get;list;watch;create;patch;delete
// +kubebuilder:rbac:groups=core,resources=pods,verbs=get;list;watch;patch;delete
// +kubebuilder:rbac:groups=policy,resources=poddisruptionbudgets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=batch,resources=cronjobs,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups=cert-manager.io,resources=certificates,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=monitoring.coreos.com,resources=servicemonitors,verbs=get;list;watch;create;update;patch;delete

// Reconcile converges a ValkeyStandalone onto its spec.
//
// Level based: every pass reads what is actually there and compares it with the spec. Nothing is
// remembered between passes, and the status is never read back as an input.
func (r *ValkeyStandaloneReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	var instance valkeyv1alpha1.ValkeyStandalone
	if err := r.Get(ctx, req.NamespacedName, &instance); err != nil {
		if apierrors.IsNotFound(err) {
			// Owner references clean up everything this resource owns, so a deletion needs no
			// work here.
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("get valkeystandalone: %w", err)
	}

	if !instance.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	status := instance.Status.DeepCopy()
	status.ObservedGeneration = instance.Generation
	status.Persistent = instance.Spec.Persistence.Enabled

	result, err := r.reconcile(ctx, &instance, status)
	if err != nil {
		setReady(&status.Conditions, instance.Generation, false, reasonFor(err), err.Error())
	}

	if statusErr := r.writeStatus(ctx, &instance, status); statusErr != nil {
		// A conflict means the object moved on; the next pass re-reads it rather than retrying
		// in place.
		if apierrors.IsConflict(statusErr) {
			log.V(1).Info("status write conflicted, scheduling another pass")
		}
		return retryStatusWrite(err, statusErr)
	}

	return result, err
}

func (r *ValkeyStandaloneReconciler) reconcile(
	ctx context.Context,
	instance *valkeyv1alpha1.ValkeyStandalone,
	status *valkeyv1alpha1.ValkeyStandaloneStatus,
) (ctrl.Result, error) {
	generation := instance.Generation

	if err := validateSpec(instance.Spec.ValkeyCommonSpec); err != nil {
		return ctrl.Result{}, err
	}

	// One primary plus the read replicas.
	replicas := instance.Spec.Replicas + 1
	in := newInstance(instance, valkey.TopologyStandalone, instance.Spec.ValkeyCommonSpec, replicas)

	creds, err := resolveAuth(ctx, r.Client, r.Scheme, instance, instance.Spec.Auth, in.Labels)
	if err != nil {
		return ctrl.Result{}, err
	}
	status.AuthSecretName = creds.SecretName

	rendered, configHash := renderMemberConfig(in, creds)
	if err := reconcileConfigSecret(ctx, r.Client, r.Scheme, in, rendered, &status.Conditions); err != nil {
		return ctrl.Result{}, err
	}

	if err := reconcileCertificate(ctx, r.Client, r.Scheme, in, &status.Conditions); err != nil {
		return ctrl.Result{}, err
	}
	if err := reconcileServices(ctx, r.Client, r.Scheme, in); err != nil {
		return ctrl.Result{}, err
	}

	set := valkey.MemberStatefulSet(valkey.MemberOptions{
		Instance:   in.Name,
		Namespace:  in.Namespace,
		Topology:   in.Topology,
		Replicas:   replicas,
		Spec:       in.Spec,
		ConfigHash: configHash,
		Labels:     in.Labels,
	})
	if err := apply(ctx, r.Client, r.Scheme, instance, set); err != nil {
		return ctrl.Result{}, err
	}

	if err := reconcileMemberDisruptionBudget(ctx, r.Client, r.Scheme, in); err != nil {
		return ctrl.Result{}, err
	}
	if err := reconcileServiceMonitor(ctx, r.Client, r.Scheme, in, &status.Conditions); err != nil {
		return ctrl.Result{}, err
	}

	if err := reconcileBackup(
		ctx, r.Client, r.Scheme, in, creds, wholeInstanceSchedule(in), &status.Conditions,
	); err != nil {
		return ctrl.Result{}, err
	}
	backup, err := reportBackupRun(ctx, r.Client, in)
	if err != nil {
		return ctrl.Result{}, err
	}
	status.Backup = backup

	// After the certificate is requested and before the first dial: the operator is a client of
	// its own members, and with TLS on it needs the CA and, where they ask for one, a certificate.
	if creds.TLS, err = resolveTLS(ctx, r.Client, in); err != nil {
		return tlsPending(err, &status.Conditions, generation)
	}

	// Pods are not up yet on the pass that created the StatefulSet, so there is nothing to
	// observe and nothing to report as broken.
	ready, err := r.observeMembers(ctx, instance, status, creds, replicas)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !ready {
		setReady(&status.Conditions, generation, false, ReasonWaitingForMembers,
			fmt.Sprintf("%d of %d members ready", status.ReadyReplicas+1, replicas))
		// A pod becoming ready is watched, but a replica catching up with its primary is not,
		// so this pass schedules the next look itself.
		return ctrl.Result{RequeueAfter: requeueConverging}, nil
	}

	setReady(&status.Conditions, generation, true, ReasonReconciled,
		fmt.Sprintf("%d members serving", replicas))
	return ctrl.Result{RequeueAfter: requeueSettled}, nil
}

// observeMembers reads the role and the replication link off every member, records them, and
// brings the topology back to one primary with the rest following it.
//
// The members themselves are the source of truth. A failover may have moved the primary without
// the operator being involved, so every pass asks rather than assuming, and the status is only
// where that observation is published.
func (r *ValkeyStandaloneReconciler) observeMembers(
	ctx context.Context,
	instance *valkeyv1alpha1.ValkeyStandalone,
	status *valkeyv1alpha1.ValkeyStandaloneStatus,
	creds credentials,
	replicas int32,
) (bool, error) {
	var set appsv1.StatefulSet
	key := client.ObjectKey{Namespace: instance.Namespace, Name: valkey.MembersName(instance.Name)}
	if err := r.Get(ctx, key, &set); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("get statefulset: %w", err)
	}

	// Nothing answers before the first pod is up, so there is nothing to observe and nothing to
	// report as broken.
	if set.Status.ReadyReplicas == 0 {
		status.Members = nil
		status.ReadyReplicas = 0
		status.Primary = ""
		return false, nil
	}

	observed := observeMembers(ctx, r.Dialer, observeOptions{
		Namespace:       instance.Namespace,
		StatefulSetName: valkey.MembersName(instance.Name),
		HeadlessService: valkey.HeadlessServiceName(instance.Name),
		Replicas:        replicas,
		Port:            memberPort(instance.Spec.TLS),
		Password:        creds.Password,
		TLS:             creds.TLS,
	})

	status.Members = observed.Members
	status.ReadyReplicas = observed.InSyncReplicas
	// Published again below once the members confirm one primary. Every path that returns before
	// that point leaves it empty rather than showing the previous pass's answer.
	status.Primary = ""

	in := newInstance(instance, valkey.TopologyStandalone, instance.Spec.ValkeyCommonSpec, replicas)

	if observed.Split() {
		// A new set is a row of primaries holding nothing, and a member that joined or
		// restarted empty looks the same next to a formed instance. Both are membership, which
		// this reconciler owns, and neither can lose data: there is nothing on those members.
		primary := observed.AdoptionTarget()
		if observed.Unformed() {
			primary = electBootstrapPrimary(observed)
		}

		if primary == "" {
			// Two members hold data and both claim the role, which is what a restarted primary
			// looks like next to the replica this reconciler promoted while it was away. The
			// members disagree and the operator cannot tell which one holds the writes that
			// matter. The status is display only, so it is no argument for either side, and
			// re-attaching a member discards what is on it. Report the split, change nothing and
			// let the error requeue the pass: a person resolves it, and the pass after that sees
			// one primary again. No primary is published meanwhile, because none is confirmed,
			// and no pod keeps the primary label for the same reason.
			if err := clearSplitPrimaryLabels(ctx, r.Client, instance.Namespace, observed, ""); err != nil {
				return false, err
			}
			return false, fmt.Errorf("%w: %v", errSplit, observed.Primaries)
		}

		// Only the member that is kept as primary may carry the label while the others are
		// still being pointed at it.
		if err := clearSplitPrimaryLabels(ctx, r.Client, instance.Namespace, observed, primary); err != nil {
			return false, err
		}
		if err := alignReplicas(ctx, r.Dialer, in, observed, creds, primary); err != nil {
			return false, err
		}
		// Re-observed next pass rather than assumed here, so the status never claims a role a
		// member has not confirmed.
		return false, nil
	}

	// Only once the members agree on a single primary, or on none. While two of them claim the
	// role the split branch above takes the primary label off the pods instead: the client Service
	// selects on it, and a pod that kept it would receive writes the other primary never sees.
	if err := labelPodRoles(ctx, r.Client, instance.Namespace, observed); err != nil {
		return false, err
	}

	if observed.Primary == "" {
		// Nothing is primary. Promote the member that is furthest ahead, which loses the least
		// of what the old primary acknowledged.
		elected := electPrimary(observed)
		if elected == "" {
			return false, nil
		}
		if err := r.promote(ctx, instance, creds, elected); err != nil {
			return false, err
		}
		// Re-observed on the next pass rather than assumed here, so the status never claims a
		// role the member has not confirmed.
		return false, nil
	}

	status.Primary = observed.Primary

	if err := alignReplicas(ctx, r.Dialer, in, observed, creds, observed.Primary); err != nil {
		return false, err
	}

	// The rollout runs after the topology is settled, because every decision it makes depends on
	// which member is primary and whether the others hold a current copy.
	// No sentinels here, so the handover happens on the member itself.
	upgraded, err := rollUpgrade(
		ctx, r.Client, r.Dialer, in, valkey.MembersName(instance.Name), observed, creds,
		&status.Conditions, nil,
	)
	if err != nil {
		return false, err
	}

	// Every replica has to hold a current copy, not only answer. A replica whose link is still
	// coming up serves stale data to a reader and is no use as a failover target, so an instance
	// that reports Ready while one is behind claims something it cannot do.
	// replicas counts the members, so one of them is the primary and the rest have to be in sync.
	healthy := len(observed.Unreachable) == 0 &&
		set.Status.ReadyReplicas == *set.Spec.Replicas &&
		observed.InSyncReplicas == replicas-1
	return healthy && upgraded, nil
}

// promote makes one member the primary.
func (r *ValkeyStandaloneReconciler) promote(
	ctx context.Context,
	instance *valkeyv1alpha1.ValkeyStandalone,
	creds credentials,
	pod string,
) error {
	conn, err := r.dial(instance, creds, pod)
	if err != nil {
		return fmt.Errorf("%w: promote %s: %w", errUnreachable, pod, err)
	}
	defer conn.Close()

	if err := conn.Promote(ctx); err != nil {
		return fmt.Errorf("promote %s: %w", pod, err)
	}
	return nil
}

func (r *ValkeyStandaloneReconciler) dial(
	instance *valkeyv1alpha1.ValkeyStandalone, creds credentials, pod string,
) (admin, error) {
	return dialerOrDefault(r.Dialer)(dialOptions{
		Host:     valkey.PodFQDN(pod, valkey.HeadlessServiceName(instance.Name), instance.Namespace),
		Port:     memberPort(instance.Spec.TLS),
		Password: creds.Password,
		// Every connection to a member uses the instance's TLS settings. The port above is the
		// TLS one when TLS is on, and a plain client on it never finishes the handshake.
		TLS: creds.TLS,
	})
}

func (r *ValkeyStandaloneReconciler) writeStatus(
	ctx context.Context,
	instance *valkeyv1alpha1.ValkeyStandalone,
	status *valkeyv1alpha1.ValkeyStandaloneStatus,
) error {
	instance.Status = *status
	// The status subresource, never mixed with a spec write.
	return r.Status().Update(ctx, instance)
}

// SetupWithManager wires the controller to the kinds it owns. Owned types are watched rather than
// polled, so a pod becoming ready drives the next reconcile.
func (r *ValkeyStandaloneReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&valkeyv1alpha1.ValkeyStandalone{}).
		Owns(&appsv1.StatefulSet{}).
		Owns(&corev1.Service{}).
		Owns(&corev1.Secret{}).
		Owns(&policyv1.PodDisruptionBudget{}).
		Owns(&networkingv1.NetworkPolicy{}).
		Named("valkeystandalone").
		Complete(r)
}
