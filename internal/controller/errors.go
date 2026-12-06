// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"errors"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
)

// Sentinels the reconcilers classify their failures with, so the status reason says what kind of
// problem it is rather than repeating the message.
var (
	// errInvalidSpec is a spec the operator refuses to act on. Retrying changes nothing until
	// the resource is edited.
	errInvalidSpec = errors.New("invalid spec")
	// errUnreachable is a member that did not answer.
	errUnreachable = errors.New("member unreachable")
	// errDowngrade is a version change that would start an older binary on a newer data
	// directory.
	errDowngrade = errors.New("downgrade refused")
	// errSplit is more than one member claiming the primary role. The operator stops rather
	// than picking one, because writing to either diverges the data further.
	errSplit = errors.New("members disagree about the primary")
	// errSentinelDisagrees is a handover the sentinels cannot carry out safely: they watch another
	// member than the one the rollout means to restart, or too few of them are up.
	errSentinelDisagrees = errors.New("sentinels cannot hand over")
	// errTLSPending is a certificate that does not exist yet. Nothing is wrong, the issuer has
	// not finished, and the members are not up either.
	errTLSPending = errors.New("certificate not issued yet")
	// errSlotsIncomplete is a formed cluster with slots nobody serves. The operator does not
	// claim them on its own, because their keys may still exist on a member that is gone.
	errSlotsIncomplete = errors.New("slots not served")
	// errScaleInBlocked is a shard that is due for removal but whose slots cannot be drained.
	// Removing it anyway drops keys, which takes spec.allowDataLossOnScaleIn.
	errScaleInBlocked = errors.New("scale in blocked")
	// errTargetNotFound is a ValkeyUser whose targetRef names nothing. Creating the target fixes it
	// without touching the user.
	errTargetNotFound = errors.New("target not found")
	// errTargetPending is a target that exists but is not ready to be spoken to yet, because the
	// Secret holding its password has not been created.
	errTargetPending = errors.New("target not ready")
)

// reasonFor maps an error onto the condition reason it should be reported under.
func reasonFor(err error) string {
	switch {
	case err == nil:
		return ReasonReconciled
	case errors.Is(err, errInvalidSpec):
		return ReasonInvalidSpec
	case errors.Is(err, errUnreachable):
		return ReasonUnreachable
	case errors.Is(err, errDowngrade):
		return ReasonDowngradeRefused
	case errors.Is(err, errSplit):
		return ReasonSplitPrimary
	case errors.Is(err, errSentinelDisagrees):
		return ReasonSentinelDisagrees
	case errors.Is(err, errTLSPending), errors.Is(err, errTargetPending):
		return ReasonProgressing
	case errors.Is(err, errTargetNotFound):
		return ReasonTargetNotFound
	case errors.Is(err, errSlotsIncomplete):
		return ReasonSlotsIncomplete
	case errors.Is(err, errScaleInBlocked):
		return ReasonScaleInBlocked
	case meta.IsNoMatchError(err):
		return ReasonCRDMissing
	default:
		return ReasonApplyFailed
	}
}

// maxMemoryFromResources derives the maxmemory directive from the container memory limit.
//
// Valkey without a maxmemory grows until the kernel kills it, and a limit set by Kubernetes is
// exactly the number it must stay under. The headroom leaves room for the replication buffers and
// the fork that a snapshot needs, which are not counted in the data set.
func maxMemoryFromResources(resources corev1.ResourceRequirements) int64 {
	limit, ok := resources.Limits[corev1.ResourceMemory]
	if !ok {
		return 0
	}

	bytes := limit.Value()
	if bytes <= 0 {
		return 0
	}

	// 80 percent, so a snapshot fork and the output buffers do not push the pod over its limit.
	return bytes / 10 * 8
}
