// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"sort"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	valkeyv1alpha1 "github.com/ostendorf-cloud/valkey-operator/api/v1alpha1"
	"github.com/ostendorf-cloud/valkey-operator/internal/valkey"
)

// revisionLabel is the label the StatefulSet controller stamps its revision onto. Comparing it
// with the StatefulSet's UpdateRevision is how a pod running the previous template is recognised,
// which is more reliable than comparing images: a changed resource limit or annotation has to roll
// a pod too.
const revisionLabel = "controller-revision-hash"

// upgradeStep is what one pass should do.
type upgradeStep struct {
	// RestartPod is the pod to delete, empty when none should be.
	RestartPod string
	// Failover asks the primary to hand over before it is restarted.
	Failover bool
	// Primary is the member currently holding the role.
	Primary string
	// Outstanding is how many pods still run the previous revision.
	Outstanding int
	// Blocked explains why nothing can be done yet, empty when something can.
	Blocked string
}

// Done reports whether every member runs the current revision.
func (s upgradeStep) Done() bool { return s.Outstanding == 0 }

// planUpgrade decides the single next move of a rolling upgrade.
//
// Replicas go first and the primary last, with a failover in between. Restarting the primary while
// replicas still run the old revision would hand the role to an old member and then restart that
// one too, so the role moves once instead of twice.
//
// One pod per pass: a rolling restart that deletes two members at once can take a quorum with it,
// and the next pass cannot see the result of the first until it has happened.
func planUpgrade(
	set *appsv1.StatefulSet, pods []corev1.Pod, observed observation, strategy valkeyv1alpha1.UpgradeStrategy,
) upgradeStep {
	step := upgradeStep{Primary: observed.Primary}

	revision := set.Status.UpdateRevision
	if revision == "" {
		// The StatefulSet controller has not computed a revision yet, so there is nothing to
		// compare against.
		step.Blocked = "waiting for the statefulset revision"
		return step
	}

	var outdatedReplicas []string
	var outdatedPrimary string

	ready := map[string]bool{}
	for _, member := range observed.Members {
		ready[member.Name] = member.Ready
	}

	for _, pod := range pods {
		if pod.Labels[revisionLabel] == revision {
			continue
		}
		step.Outstanding++

		if pod.Name == observed.Primary {
			outdatedPrimary = pod.Name
			continue
		}
		outdatedReplicas = append(outdatedReplicas, pod.Name)
	}

	if step.Outstanding == 0 {
		return step
	}

	// OnDelete without the operator driving it would never progress, but a user who asked for
	// that wants to delete the pods themselves.
	if strategy == valkeyv1alpha1.UpgradeOnDelete {
		step.Blocked = "spec.upgradeStrategy is OnDelete, so the pods are restarted by hand"
		return step
	}

	// Nothing is restarted while the topology is not whole: taking a member down on top of one
	// that is already missing is how an upgrade turns into an outage.
	if len(observed.Unreachable) > 0 {
		step.Blocked = fmt.Sprintf("members not answering: %v", observed.Unreachable)
		return step
	}
	if observed.Split() {
		step.Blocked = "members disagree about the primary"
		return step
	}

	if len(outdatedReplicas) > 0 {
		sort.Strings(outdatedReplicas)

		// Every other member has to be in sync before one is taken away, or the instance ends
		// up with no current copy of the data.
		for _, member := range observed.Members {
			if member.Name == outdatedReplicas[0] {
				continue
			}
			if !ready[member.Name] {
				step.Blocked = fmt.Sprintf("%s is not in sync yet", member.Name)
				return step
			}
		}

		step.RestartPod = outdatedReplicas[0]
		return step
	}

	// Only the primary is left. It hands over first, so the restart hits a replica.
	if outdatedPrimary != "" {
		if len(observed.Members) < 2 {
			// A lone member has nobody to hand over to. Restarting it is the only way
			// forward and the downtime is inherent to running one copy.
			step.RestartPod = outdatedPrimary
			return step
		}

		for _, member := range observed.Members {
			if member.Name != outdatedPrimary && !ready[member.Name] {
				step.Blocked = fmt.Sprintf("%s is not in sync yet", member.Name)
				return step
			}
		}

		step.Failover = true
		return step
	}

	return step
}

// advanceUpgrade performs the move planUpgrade decided and reports what happened.
// failoverFunc moves the primary role off one member.
//
// Which component does that is a property of the topology, not of the rollout: a sentinel instance
// has sentinels that own the decision, and a handover performed on the member behind their back
// leaves them monitoring the member that was just demoted. They then pull the whole instance back
// onto it as soon as its pod restarts.
type failoverFunc func(ctx context.Context, primary string) error

// memberFailover hands over on the primary itself, which is what a topology without sentinels has.
func memberFailover(
	dial dialer, namespace, headlessService string, port int, creds credentials,
) failoverFunc {
	return func(ctx context.Context, primary string) error {
		conn, err := dialerOrDefault(dial)(dialOptions{
			Host:     valkey.PodFQDN(primary, headlessService, namespace),
			Port:     port,
			Password: creds.Password,
			TLS:      creds.TLS,
		})
		if err != nil {
			return fmt.Errorf("%w: failover %s: %w", errUnreachable, primary, err)
		}
		defer conn.Close()

		// The coordinated form: it waits for a replica to catch up before handing over, so the
		// writes the primary acknowledged are not the ones that get lost.
		if err := conn.Failover(ctx); err != nil {
			return fmt.Errorf("hand over from %s: %w", primary, err)
		}
		return nil
	}
}

func advanceUpgrade(
	ctx context.Context,
	c client.Client,
	namespace string,
	failover failoverFunc,
	step upgradeStep,
) error {
	switch {
	case step.Failover:
		return failover(ctx, step.Primary)

	case step.RestartPod != "":
		pod := &corev1.Pod{}
		key := client.ObjectKey{Namespace: namespace, Name: step.RestartPod}
		if err := c.Get(ctx, key, pod); err != nil {
			if apierrors.IsNotFound(err) {
				// Already gone, which is the outcome this step wanted.
				return nil
			}
			return fmt.Errorf("get pod %s: %w", key, err)
		}
		if err := c.Delete(ctx, pod); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("restart pod %s: %w", key, err)
		}
		return nil

	default:
		return nil
	}
}

// refuseDowngrade reports an error when the spec asks for an older version than a member runs.
//
// Valkey does not support starting an older binary on a data directory a newer one wrote. Rolling
// into that corrupts the data, and the operator has no way back out, so it refuses before it
// starts rather than after.
func refuseDowngrade(want string, observed observation) error {
	for _, member := range observed.Members {
		if member.Version == "" {
			continue
		}
		down, err := valkey.IsDowngrade(member.Version, want)
		if err != nil {
			// An unparsable version from a member is not a reason to block an upgrade; the
			// spec is validated separately and that is the value being moved to.
			continue
		}
		if down {
			return fmt.Errorf("%w: %s runs %s, spec asks for %s",
				errDowngrade, member.Name, member.Version, want)
		}
	}
	return nil
}
