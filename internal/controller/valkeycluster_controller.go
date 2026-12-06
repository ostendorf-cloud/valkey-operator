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
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	valkeyv1alpha1 "github.com/ostendorf-cloud/valkey-operator/api/v1alpha1"
	"github.com/ostendorf-cloud/valkey-operator/internal/valkey"
)

// ValkeyClusterReconciler reconciles a ValkeyCluster.
type ValkeyClusterReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	// Dialer opens admin connections to the members. Left nil in production, where it falls back
	// to the real client. A test supplies a fake, because an envtest API server has no Valkey
	// processes behind it.
	Dialer dialer
}

// +kubebuilder:rbac:groups=valkey.ostendorf.cloud,resources=valkeyclusters,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=valkey.ostendorf.cloud,resources=valkeyclusters/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=valkey.ostendorf.cloud,resources=valkeyclusters/finalizers,verbs=update

// Reconcile converges a ValkeyCluster onto its spec.
//
// Level based, like the other reconcilers: every pass reads what the members report and takes
// the next step from there. A cluster owns its primaries itself, so this reconciler forms the
// cluster, moves slots when the shard count changes and leaves failovers to the members.
func (r *ValkeyClusterReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	var instance valkeyv1alpha1.ValkeyCluster
	if err := r.Get(ctx, req.NamespacedName, &instance); err != nil {
		if apierrors.IsNotFound(err) {
			// Owner references clean up everything this resource owns.
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("get valkeycluster: %w", err)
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
		if apierrors.IsConflict(statusErr) {
			log.V(1).Info("status write conflicted, scheduling another pass")
		}
		return retryStatusWrite(err, statusErr)
	}

	return result, err
}

func (r *ValkeyClusterReconciler) reconcile(
	ctx context.Context,
	instance *valkeyv1alpha1.ValkeyCluster,
	status *valkeyv1alpha1.ValkeyClusterStatus,
) (ctrl.Result, error) {
	spec := instance.Spec
	if err := validateSpec(spec.ValkeyCommonSpec); err != nil {
		return ctrl.Result{}, err
	}
	if _, err := valkey.SlotRanges(spec.Shards); err != nil {
		return ctrl.Result{}, fmt.Errorf("%w: %w", errInvalidSpec, err)
	}
	if spec.ReplicasPerShard < 0 {
		return ctrl.Result{}, fmt.Errorf("%w: replicasPerShard %d is negative", errInvalidSpec, spec.ReplicasPerShard)
	}

	perShard := spec.ReplicasPerShard + 1

	// A shard above the desired count stays until its slots have moved off, so the sets kept are
	// the desired ones and every one still standing above them.
	existing, held, err := existingShardSets(ctx, r.Client, instance.Name, instance.Namespace)
	if err != nil {
		return ctrl.Result{}, err
	}
	sets := max(spec.Shards, existing)

	// A lower replicasPerShard does not shrink a StatefulSet here. The StatefulSet controller
	// removes the highest ordinals first whatever the update strategy is, and a primary may sit
	// on one of them. The pod count stays where it is until converge has moved every primary
	// below the new count and applies the smaller one itself.
	width := max(perShard, held)

	in := newInstance(instance, valkey.TopologyCluster, spec.ValkeyCommonSpec, sets*width)

	creds, err := resolveAuth(ctx, r.Client, r.Scheme, instance, spec.Auth, in.Labels)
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

	for index := range sets {
		if err := applyShardSet(ctx, r.Client, r.Scheme, instance, in, configHash, index, width); err != nil {
			return ctrl.Result{}, err
		}
	}

	if err := reconcileMemberDisruptionBudget(ctx, r.Client, r.Scheme, in); err != nil {
		return ctrl.Result{}, err
	}
	if err := reconcileServiceMonitor(ctx, r.Client, r.Scheme, in, &status.Conditions); err != nil {
		return ctrl.Result{}, err
	}

	schedules := shardSchedules(in, spec.Shards, spec.ReplicasPerShard)
	if err := reconcileBackup(ctx, r.Client, r.Scheme, in, creds, schedules, &status.Conditions); err != nil {
		return ctrl.Result{}, err
	}
	if err := pruneShardSchedules(ctx, r.Client, in, spec.Shards, sets); err != nil {
		return ctrl.Result{}, err
	}
	backup, err := reportShardBackupRuns(ctx, r.Client, in, schedules)
	if err != nil {
		return ctrl.Result{}, err
	}
	status.Backup = backup

	// After the certificate is requested and before the first dial, see the standalone reconciler.
	if creds.TLS, err = resolveTLS(ctx, r.Client, in); err != nil {
		return tlsPending(err, &status.Conditions, instance.Generation)
	}

	return r.converge(ctx, instance, status, in, creds, sets)
}

// converge reads the members and takes the next step towards the desired cluster: introduce the
// members, assign the slots, attach the replicas, move slots, remove drained shards, roll an
// upgrade. One kind of step per pass, because each one changes what the next one sees.
func (r *ValkeyClusterReconciler) converge(
	ctx context.Context,
	instance *valkeyv1alpha1.ValkeyCluster,
	status *valkeyv1alpha1.ValkeyClusterStatus,
	in instance,
	creds credentials,
	sets int32,
) (ctrl.Result, error) {
	spec := instance.Spec
	generation := instance.Generation
	perShard := spec.ReplicasPerShard + 1
	converging := ctrl.Result{RequeueAfter: requeueConverging}

	// The pods that exist, which is more than perShard while a replica count is being lowered.
	// in.Replicas is sets times that width, see reconcile.
	width := max(perShard, in.Replicas/max(sets, 1))

	view := readCluster(ctx, r.Dialer, in, creds, sets, width)
	publishCluster(status, view, sets)

	for index := range sets {
		if err := labelPodRoles(ctx, r.Client, in.Namespace, view.observation(index)); err != nil {
			return ctrl.Result{}, err
		}
	}

	if len(view.Members) == 0 {
		setReady(&status.Conditions, generation, false, ReasonWaitingForMembers,
			fmt.Sprintf("0 of %d members answer", sets*width))
		return converging, nil
	}

	introducing, err := meetMembers(ctx, r.Client, r.Dialer, in, creds, view)
	if err != nil {
		return ctrl.Result{}, err
	}
	if introducing {
		setReady(&status.Conditions, generation, false, ReasonWaitingForMembers,
			"members are being introduced to the cluster")
		return converging, nil
	}

	// A shard that is drained goes now. One whose members do not answer goes only when its
	// absence loses nothing, or when data loss was accepted for it.
	removable, blocked := removableShards(view, spec.Shards, sets, spec.AllowDataLossOnScaleIn)
	for _, index := range removable {
		if err := deleteIfExists(ctx, r.Client, &appsv1.StatefulSet{
			ObjectMeta: objectMeta(valkey.ShardName(in.Name, index), in.Namespace, nil),
		}); err != nil {
			return ctrl.Result{}, err
		}
	}
	if blocked != nil {
		return converging, blocked
	}
	if len(removable) > 0 {
		setReady(&status.Conditions, generation, false, ReasonProgressing,
			fmt.Sprintf("removing drained shards %v", removable))
		return converging, nil
	}

	if len(view.Unreachable) > 0 {
		// A member that does not answer may hold slots nobody else knows about yet. Assigning
		// or moving slots now could give its keys to another shard.
		return converging, fmt.Errorf("%w: %v", errUnreachable, view.Unreachable)
	}

	var awaitingFail []string
	if spec.AllowDataLossOnScaleIn && sets == spec.Shards {
		// A shard removed with data loss accepted leaves its slots assigned to nodes that no pod
		// answers for. Without this the cluster never serves all slots again.
		var reclaimed bool
		reclaimed, awaitingFail, err = reclaimLostSlots(ctx, r.Dialer, in, creds, view, spec.Shards)
		if err != nil {
			return ctrl.Result{}, err
		}
		if reclaimed {
			setReady(&status.Conditions, generation, false, ReasonProgressing,
				"assigning the slots of removed shards")
			return converging, nil
		}
	}

	claimed, err := claimSlots(ctx, r.Dialer, in, creds, view, spec.Shards)
	if err != nil {
		return ctrl.Result{}, err
	}
	if claimed {
		setReady(&status.Conditions, generation, false, ReasonProgressing, "assigning slots")
		return converging, nil
	}

	attaching, err := attachReplicas(ctx, r.Dialer, in, creds, view, spec.Shards)
	if err != nil {
		return ctrl.Result{}, err
	}
	if attaching {
		setReady(&status.Conditions, generation, false, ReasonWaitingForMembers, "attaching replicas")
		return converging, nil
	}

	if width > perShard && !view.migrating() {
		// The primary of a shard must sit on an ordinal that stays before a pod is removed. The
		// handover is its own pass, and the smaller count is applied in a later one that reads
		// the members again, see handOffRemovedPrimaries. An open slot is finished first.
		handed, err := handOffRemovedPrimaries(ctx, r.Dialer, in, creds, view, sets, perShard)
		if err != nil {
			return ctrl.Result{}, err
		}
		if handed {
			setReady(&status.Conditions, generation, false, ReasonProgressing,
				"handing primaries over before removing replicas")
			return converging, nil
		}

		_, configHash := renderMemberConfig(in, creds)
		for index := range sets {
			if err := applyShardSet(ctx, r.Client, r.Scheme, instance, in, configHash, index, perShard); err != nil {
				return ctrl.Result{}, err
			}
		}
		setReady(&status.Conditions, generation, false, ReasonProgressing,
			fmt.Sprintf("removing replicas down to %d per shard", spec.ReplicasPerShard))
		return converging, nil
	}

	if err := forgetDeparted(ctx, r.Dialer, in, creds, view); err != nil {
		return ctrl.Result{}, err
	}

	if served := covered(view.owners()); served != valkey.TotalSlots {
		return converging, slotsIncompleteError(served, awaitingFail)
	}
	if !view.state().OK {
		setReady(&status.Conditions, generation, false, ReasonProgressing,
			"waiting for the members to report the cluster state ok")
		return converging, nil
	}

	if view.migrating() {
		// A slot left importing or migrating by an interrupted move may already have keys on
		// both sides, and the plan only knows the owner. The node's own CLUSTER NODES line says
		// where the move was going, so it is finished before any new one starts, see
		// resumeOpenSlots. A pass that fails while keys move leaves the slot open on purpose.
		if _, err := resumeOpenSlots(ctx, r.Dialer, in, creds, view); err != nil {
			return ctrl.Result{}, err
		}
		setReady(&status.Conditions, generation, false, ReasonProgressing, "finishing an interrupted slot move")
		status.ReshardInProgress = true
		return converging, nil
	}

	outcome, err := reshard(ctx, r.Dialer, in, creds, view, spec.Shards, reshardApproved(instance))
	status.ReshardInProgress = outcome.Moved > 0 || (outcome.Moves > 0 && !outcome.Pending) || view.migrating()
	if outcome.Pending {
		status.PendingShards = ptr.To(spec.Shards)
	} else {
		status.PendingShards = nil
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	if outcome.Pending {
		setReady(&status.Conditions, generation, false, ReasonReshardPending,
			fmt.Sprintf("moving to %d shards waits for the annotation %s=%d",
				spec.Shards, valkeyv1alpha1.ReshardAnnotation, spec.Shards))
		return ctrl.Result{RequeueAfter: requeueSettled}, nil
	}
	if outcome.Moves > 0 {
		setReady(&status.Conditions, generation, false, ReasonProgressing,
			fmt.Sprintf("moved %d slots towards %d shards", outcome.Moved, spec.Shards))
		return converging, nil
	}
	if sets > spec.Shards {
		// Drained in this pass, removed in the next, which reads the members again first.
		setReady(&status.Conditions, generation, false, ReasonProgressing, "waiting for drained shards to be removed")
		return converging, nil
	}

	// The rollout runs after the slots have settled. Restarting a member while one of its slots
	// is migrating would interrupt the move. One shard at a time, so the cluster never has more
	// than one member restarting, and the upgrade condition names the shard still rolling.
	upgraded := true
	for index := range spec.Shards {
		done, err := rollUpgrade(
			ctx, r.Client, r.Dialer, in, valkey.ShardName(in.Name, index), view.observation(index), creds,
			&status.Conditions, clusterFailover(r.Dialer, in, creds, view),
		)
		if err != nil {
			return ctrl.Result{}, err
		}
		if !done {
			upgraded = false
			break
		}
	}

	if !upgraded || !shardsWhole(status.Shards, spec.ReplicasPerShard) {
		setReady(&status.Conditions, generation, false, ReasonWaitingForMembers,
			fmt.Sprintf("%d shards serving, replicas or the rollout not settled yet", spec.Shards))
		return converging, nil
	}

	setReady(&status.Conditions, generation, true, ReasonReconciled,
		fmt.Sprintf("%d shards with %d replicas each serving all slots", spec.Shards, spec.ReplicasPerShard))
	return ctrl.Result{RequeueAfter: requeueSettled}, nil
}

// publishCluster records what the members reported. Display only: nothing here is read back.
func publishCluster(status *valkeyv1alpha1.ValkeyClusterStatus, view clusterView, sets int32) {
	status.Members = nil
	for index := range sets {
		status.Members = append(status.Members, view.observation(index).Members...)
	}
	status.Shards = shardStatuses(view, sets)
	status.SlotsAssigned = covered(view.owners())
	status.ReshardInProgress = view.migrating()
}

// shardsWhole reports whether every shard has its primary and all its replicas in sync.
func shardsWhole(shards []valkeyv1alpha1.ShardStatus, replicasPerShard int32) bool {
	for _, shard := range shards {
		if shard.Primary == "" || shard.ReadyReplicas != replicasPerShard {
			return false
		}
	}
	return true
}

func (r *ValkeyClusterReconciler) writeStatus(
	ctx context.Context,
	instance *valkeyv1alpha1.ValkeyCluster,
	status *valkeyv1alpha1.ValkeyClusterStatus,
) error {
	instance.Status = *status
	// The status subresource, never mixed with a spec write.
	return r.Status().Update(ctx, instance)
}

// SetupWithManager wires the controller to the kinds it owns.
func (r *ValkeyClusterReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&valkeyv1alpha1.ValkeyCluster{}).
		Owns(&appsv1.StatefulSet{}).
		Owns(&corev1.Service{}).
		Owns(&corev1.Secret{}).
		Owns(&policyv1.PodDisruptionBudget{}).
		Owns(&networkingv1.NetworkPolicy{}).
		Named("valkeycluster").
		Complete(r)
}
