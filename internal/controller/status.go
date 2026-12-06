// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"errors"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
)

// requeueConflict is how long a reconciler waits after a conflicting status write. Short, because
// the only thing in the way is a cached read that is already being corrected.
const requeueConflict = time.Second

// retryStatusWrite decides what a pass returns when it could not write its status.
//
// A conflict is expected: the operator writes a status, the write comes back as an event, and the
// pass it triggers can still be reading the version from before. What must not happen is the pass
// being dropped. Everything it concluded about the members went into a status that was never
// stored, and nothing else wakes the operator when it is Valkey rather than Kubernetes that
// changed, so the pass is scheduled again.
func retryStatusWrite(reconcileErr, statusErr error) (ctrl.Result, error) {
	if apierrors.IsConflict(statusErr) {
		if reconcileErr != nil {
			// An error requeues with a backoff of its own.
			return ctrl.Result{}, reconcileErr
		}
		return ctrl.Result{RequeueAfter: requeueConflict}, nil
	}
	return ctrl.Result{}, errors.Join(reconcileErr, statusErr)
}

// requeueConverging is how long a reconciler waits before looking again while an instance has not
// settled.
//
// The Kubernetes objects are watched, so a pod becoming ready wakes the operator by itself. What
// happens inside Valkey does not: a replica catching up, cluster state spreading by gossip, a
// member finishing a sync. A pass that is waiting on any of those has to schedule its own next
// look, or it waits for an event that is never coming.
const requeueConverging = 5 * time.Second

// requeueSettled is how long a reconciler waits before looking at a healthy instance again.
//
// Who holds the primary role is not the operator's decision, and it changes without anything
// happening in Kubernetes: sentinel promotes a replica, a cluster shard elects a new primary, a
// member restarts and comes back as its own primary. None of that touches a watched object, so an
// instance that reports Ready and schedules nothing stays at the role it last saw, and the client
// Service keeps sending writes to a member that is no longer the primary.
//
// Long enough that a settled instance is not dialled constantly, short enough that a failover is
// published in the status while an operator is still looking at it.
const requeueSettled = 30 * time.Second

// Reasons the operator reports. PascalCase per the API conventions, and specific enough that a
// reader does not have to open the operator log to learn what happened.
const (
	ReasonReconciled        = "Reconciled"
	ReasonProgressing       = "Progressing"
	ReasonWaitingForMembers = "WaitingForMembers"
	ReasonUnreachable       = "MembersUnreachable"
	ReasonQuorumLost        = "QuorumLost"
	ReasonSplitPrimary      = "SplitPrimary"
	ReasonSentinelDisagrees = "SentinelDisagrees"
	ReasonSlotsIncomplete   = "SlotsIncomplete"
	ReasonReshardPending    = "ReshardPending"
	ReasonScaleInBlocked    = "ScaleInBlocked"
	ReasonUpgrading         = "Upgrading"
	ReasonDowngradeRefused  = "DowngradeRefused"
	ReasonInvalidSpec       = "InvalidSpec"
	ReasonCRDMissing        = "CustomResourceDefinitionMissing"
	ReasonApplyFailed       = "ApplyFailed"
	ReasonBackupFailed      = "BackupFailed"
	ReasonTargetNotFound    = "TargetNotFound"
	ReasonUsernameConflict  = "UsernameConflict"
)

// setCondition records one condition against the generation that produced it.
//
// meta.SetStatusCondition keeps LastTransitionTime stable when only the message changed, which is
// what makes a status readable: the timestamp then answers "since when", not "when did the
// operator last run".
func setCondition(conditions *[]metav1.Condition, generation int64, conditionType string, status metav1.ConditionStatus, reason, message string) {
	meta.SetStatusCondition(conditions, metav1.Condition{
		Type:               conditionType,
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: generation,
	})
}

// setReady is the summary condition. True only when every phase that matters has succeeded, so a
// Ready instance needs no further reading to be trusted.
func setReady(conditions *[]metav1.Condition, generation int64, ready bool, reason, message string) {
	status := metav1.ConditionFalse
	if ready {
		status = metav1.ConditionTrue
	}
	setCondition(conditions, generation, "Ready", status, reason, message)
}
