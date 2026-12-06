// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	valkeyv1alpha1 "github.com/ostendorf-cloud/valkey-operator/api/v1alpha1"
	"github.com/ostendorf-cloud/valkey-operator/internal/valkey"
)

// ValkeySentinelReconciler reconciles a ValkeySentinel.
type ValkeySentinelReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	// Dialer opens admin connections to the members and the sentinels. Left nil in production,
	// where it falls back to the real client; a test supplies a fake, because an envtest API
	// server has no Valkey processes behind it.
	Dialer dialer
	// now stamps a failover the reconciler noticed. Left nil in production.
	now func() metav1.Time
}

// +kubebuilder:rbac:groups=valkey.ostendorf.cloud,resources=valkeysentinels,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=valkey.ostendorf.cloud,resources=valkeysentinels/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=valkey.ostendorf.cloud,resources=valkeysentinels/finalizers,verbs=update

// Reconcile converges a ValkeySentinel onto its spec.
//
// Level based, like the standalone reconciler: every pass reads what is actually there. The
// difference is who owns the topology. Once the members are formed the sentinels elect and move the
// primary, and this reconciler only observes the result, publishes it and keeps the role label that
// the client Service selects in step with it.
func (r *ValkeySentinelReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	var instance valkeyv1alpha1.ValkeySentinel
	if err := r.Get(ctx, req.NamespacedName, &instance); err != nil {
		if apierrors.IsNotFound(err) {
			// Owner references clean up everything this resource owns.
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("get valkeysentinel: %w", err)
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

func (r *ValkeySentinelReconciler) reconcile(
	ctx context.Context,
	instance *valkeyv1alpha1.ValkeySentinel,
	status *valkeyv1alpha1.ValkeySentinelStatus,
) (ctrl.Result, error) {
	generation := instance.Generation

	if err := validateSpec(instance.Spec.ValkeyCommonSpec); err != nil {
		return ctrl.Result{}, err
	}
	if err := validateSentinelSpec(instance.Spec); err != nil {
		return ctrl.Result{}, err
	}

	replicas := instance.Spec.Replicas
	in := newInstance(instance, valkey.TopologySentinel, instance.Spec.ValkeyCommonSpec, replicas)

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
	if err := reconcileSentinels(ctx, r.Client, r.Scheme, in, instance.Spec.Sentinel, creds); err != nil {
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

	// After the certificate is requested and before the first dial, see the standalone reconciler.
	if creds.TLS, err = resolveTLS(ctx, r.Client, in); err != nil {
		return tlsPending(err, &status.Conditions, generation)
	}

	blocked, err := r.observeTopology(ctx, instance, status, creds, in)
	if err != nil {
		return ctrl.Result{}, err
	}
	if blocked != "" {
		setReady(&status.Conditions, generation, false, ReasonWaitingForMembers,
			fmt.Sprintf("%d of %d members and %d of %d sentinels ready, held back by: %s",
				status.ReadyReplicas+1, replicas, status.ReadySentinels, instance.Spec.Sentinel.Replicas, blocked))
		return ctrl.Result{RequeueAfter: requeueConverging}, nil
	}

	setReady(&status.Conditions, generation, true, ReasonReconciled,
		fmt.Sprintf("%d members and %d sentinels serving", replicas, status.ReadySentinels))
	return ctrl.Result{RequeueAfter: requeueSettled}, nil
}

// observeTopology reads the members and the sentinels, records what they report, and says what
// holds the instance back. The reason is empty when the instance is whole. It only describes the
// decision, it never takes part in it.
//
// The members are the source of truth for who is primary. The sentinels' own answer is published
// next to it, and a disagreement is how a failover in progress or a stale sentinel shows up.
func (r *ValkeySentinelReconciler) observeTopology(
	ctx context.Context,
	instance *valkeyv1alpha1.ValkeySentinel,
	status *valkeyv1alpha1.ValkeySentinelStatus,
	creds credentials,
	in instance,
) (string, error) {
	replicas := instance.Spec.Replicas

	sentinels, err := readySentinels(ctx, r.Client, in)
	if err != nil {
		return "", err
	}
	status.ReadySentinels = sentinels
	status.QuorumReachable = quorumReachable(sentinels, instance.Spec.Sentinel.Quorum)

	var set appsv1.StatefulSet
	key := client.ObjectKey{Namespace: instance.Namespace, Name: valkey.MembersName(instance.Name)}
	if err := r.Get(ctx, key, &set); err != nil {
		if apierrors.IsNotFound(err) {
			return "the member StatefulSet does not exist yet", nil
		}
		return "", fmt.Errorf("get statefulset: %w", err)
	}

	// What the last pass confirmed. Read for one purpose only, noticing that the primary moved so
	// the failover can be timestamped. It never decides what is done to a member.
	previous := status.Primary

	if set.Status.ReadyReplicas == 0 {
		status.Members = nil
		status.ReadyReplicas = 0
		status.Primary = ""
		status.SentinelPrimaryAddress = ""
		return "no member pod is ready", nil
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
	status.Primary = ""
	status.SentinelPrimaryAddress = ""

	if observed.Split() {
		// A new set is a row of primaries holding nothing, and a member that joined empty looks the
		// same next to a formed instance. Both are membership, which this reconciler owns. Two
		// members holding data and both claiming the role is not: it is reported and nothing is
		// changed, see the standalone reconciler. A failover that is still settling looks like this
		// for a pass, and the sentinels demote the old primary themselves.
		if observed.Unformed() {
			// Nothing holds data yet, so there is nothing for the sentinels to have decided.
			primary := electBootstrapPrimary(observed)
			if err := clearSplitPrimaryLabels(ctx, r.Client, instance.Namespace, observed, primary); err != nil {
				return "", err
			}
			return "the members are being formed into one primary and its replicas",
				alignReplicas(ctx, r.Dialer, in, observed, creds, primary)
		}

		// A formed instance belongs to the sentinels. A member promoted by a failover holds no data
		// of its own yet and looks unattached, and adopting it into the old primary would undo the
		// failover. So the sentinels' decision is followed when they are settled and agree, and
		// nothing is changed while a failover runs, the sentinels differ or none answers.
		return r.followSentinels(ctx, instance, observed, creds, in)
	}

	if err := labelPodRoles(ctx, r.Client, instance.Namespace, observed); err != nil {
		return "", err
	}

	if observed.Primary == "" {
		// Nobody is primary, which is what the moments after the primary was lost look like.
		// Electing one is the sentinels' job, and promoting a member here would race them. The
		// last confirmed primary stays in the status, because clearing it would hide the next
		// failover from the timestamp below: the pass that sees the new primary would find
		// nothing to compare with.
		status.Primary = previous
		return "no member reports the primary role, the sentinels have not elected one yet", nil
	}

	status.Primary = observed.Primary
	if previous != "" && previous != observed.Primary {
		now := r.timestamp()
		status.LastFailoverTime = &now
	}

	primaryIP, err := podIP(ctx, r.Client, instance.Namespace, observed.Primary)
	if err != nil {
		return "", err
	}

	// Every sentinel is asked. The address is published only while they all report the same one, and
	// the instance counts as agreed only when at least a quorum of them answer, none is mid failover
	// and the primary they name is the one the members report.
	spec := instance.Spec.Sentinel
	views := askSentinels(ctx, r.Dialer, in, creds, spec.Replicas)
	status.SentinelPrimaryAddress = views.Address()
	agreed := false
	if view, ok := views.Primary(spec.Quorum); ok {
		agreed = sentinelNamesPod(view, observed.Primary, primaryIP)
	}

	// Not aligned here, unlike a standalone instance. Overriding a failover the sentinels
	// performed would fight the component that owns the topology.
	//
	// The rollout runs after the topology is settled, and asks the sentinels to hand over.
	upgraded, err := rollUpgrade(
		ctx, r.Client, r.Dialer, in, valkey.MembersName(instance.Name), observed, creds,
		&status.Conditions,
		sentinelFailover(r.Client, r.Dialer, in, creds, spec.Quorum, spec.Replicas, status.QuorumReachable),
	)
	if err != nil {
		return "", err
	}

	// Same checks as before, in the same order. The first one that fails names itself.
	switch {
	case len(observed.Unreachable) != 0:
		return fmt.Sprintf("members %v did not answer", observed.Unreachable), nil
	case set.Status.ReadyReplicas != *set.Spec.Replicas:
		return fmt.Sprintf("the StatefulSet reports %d of %d pods ready", set.Status.ReadyReplicas, *set.Spec.Replicas), nil
	case observed.InSyncReplicas != replicas-1:
		return fmt.Sprintf("%d of %d replicas are in sync with the primary", observed.InSyncReplicas, replicas-1), nil
	case !status.QuorumReachable:
		return fmt.Sprintf("%d sentinels are ready, a quorum needs %d", status.ReadySentinels, spec.Quorum), nil
	case !agreed:
		return fmt.Sprintf("the sentinels do not name the primary the members report: sentinels say %s, members say %s (pod ip %q)",
			describeViews(views, spec.Replicas), observed.Primary, primaryIP), nil
	case !upgraded:
		return "a rollout to the current revision is in progress", nil
	}
	return "", nil
}

// describeViews says what the sentinels answered, for a message. One entry per sentinel that
// replied, with the flags it reported.
func describeViews(views sentinelViews, asked int32) string {
	if len(views.Views) == 0 {
		return fmt.Sprintf("nothing, none of %d sentinels answered", asked)
	}
	parts := make([]string, 0, len(views.Views))
	for _, view := range views.Views {
		parts = append(parts, fmt.Sprintf("%s flags %q", sentinelAddress(view), view.Flags))
	}
	return fmt.Sprintf("%s (%d of %d answered)", strings.Join(parts, ", "), len(views.Views), asked)
}

// followSentinels handles two or more members claiming the primary role in a formed instance.
//
// The sentinels decide who is primary. When every sentinel that answers names the same member, at
// least a quorum of them, and that member is one of the claimants, it keeps the primary label and
// the claimants that hold nothing are pointed at it. A claimant that holds data is left alone: the
// sentinels demote it themselves, and a real split is reported and not reconciled.
//
// While a failover runs, the sentinels differ, or too few answer, nothing is changed. A claimant is
// repointed only when every sentinel answered. While nothing is changed the instance stays at
// WaitingForMembers and not SplitPrimary: two claimants with disagreeing or silent sentinels are
// what a failover that is still settling looks like, and reporting a split there would be wrong
// for the common case. A split is reported once the sentinels agree on a member that is none of
// the claimants.
func (r *ValkeySentinelReconciler) followSentinels(
	ctx context.Context,
	instance *valkeyv1alpha1.ValkeySentinel,
	observed observation,
	creds credentials,
	in instance,
) (string, error) {
	spec := instance.Spec.Sentinel
	views := askSentinels(ctx, r.Dialer, in, creds, spec.Replicas)

	view, settled := views.Primary(spec.Quorum)
	if !settled {
		return fmt.Sprintf("members %v claim the primary role and the sentinels are not settled on one, sentinels say %s",
			observed.Primaries, describeViews(views, spec.Replicas)), nil
	}

	primary := ""
	for _, name := range observed.Primaries {
		ip, err := podIP(ctx, r.Client, instance.Namespace, name)
		if err != nil {
			return "", err
		}
		if sentinelNamesPod(view, name, ip) {
			primary = name
			break
		}
	}
	if primary == "" {
		if err := clearSplitPrimaryLabels(ctx, r.Client, instance.Namespace, observed, ""); err != nil {
			return "", err
		}
		return "", fmt.Errorf("%w: %v, sentinels name %s", errSplit, observed.Primaries, sentinelAddress(view))
	}

	if err := clearSplitPrimaryLabels(ctx, r.Client, instance.Namespace, observed, primary); err != nil {
		return "", err
	}

	// Only the sentinel that runs a failover reports failover_in_progress. If it is the one that
	// did not answer, the others still name the old primary and look settled, and repointing the
	// empty promoted member at that primary would undo the failover. So nothing is repointed until
	// every sentinel answered and agrees.
	if len(views.Views) < int(spec.Replicas) {
		return fmt.Sprintf("members %v claim the primary role and only %d of %d sentinels answered",
			observed.Primaries, len(views.Views), spec.Replicas), nil
	}

	// Only members that hold nothing are repointed, and the replicas, which the sentinels are
	// pointing at the same member.
	empty := make(map[string]struct{})
	for _, name := range observed.Unattached() {
		empty[name] = struct{}{}
	}
	scoped := observed
	scoped.Members = nil
	for _, member := range observed.Members {
		_, isEmpty := empty[member.Name]
		if isEmpty || valkey.NormaliseRole(member.Role) != valkey.RolePrimary {
			scoped.Members = append(scoped.Members, member)
		}
	}
	return fmt.Sprintf("members %v claim the primary role, repointing the others at %s", observed.Primaries, primary),
		alignReplicas(ctx, r.Dialer, in, scoped, creds, primary)
}

func (r *ValkeySentinelReconciler) timestamp() metav1.Time {
	if r.now != nil {
		return r.now()
	}
	return metav1.Now()
}

func (r *ValkeySentinelReconciler) writeStatus(
	ctx context.Context,
	instance *valkeyv1alpha1.ValkeySentinel,
	status *valkeyv1alpha1.ValkeySentinelStatus,
) error {
	instance.Status = *status
	// The status subresource, never mixed with a spec write.
	return r.Status().Update(ctx, instance)
}

// SetupWithManager wires the controller to the kinds it owns.
func (r *ValkeySentinelReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&valkeyv1alpha1.ValkeySentinel{}).
		Owns(&appsv1.StatefulSet{}).
		Owns(&corev1.Service{}).
		Owns(&corev1.Secret{}).
		Owns(&policyv1.PodDisruptionBudget{}).
		Owns(&networkingv1.NetworkPolicy{}).
		Named("valkeysentinel").
		Complete(r)
}
