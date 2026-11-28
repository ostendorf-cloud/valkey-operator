// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"errors"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func conflictError() error {
	return apierrors.NewConflict(
		schema.GroupResource{Group: "valkey.ostendorf.cloud", Resource: "valkeyclusters"},
		"cache",
		errors.New("the object has been modified"),
	)
}

func TestRetryStatusWriteSchedulesAnotherPass(t *testing.T) {
	// The loop killer this guards against: a conflict means the status the pass computed was
	// never written, and returning no result and no error drops the pass. Nothing else wakes
	// the operator when it is Valkey rather than Kubernetes that changed, so the instance stays
	// on whatever the last stored status happened to say.
	result, err := retryStatusWrite(nil, conflictError())
	if err != nil {
		t.Fatalf("retryStatusWrite() error = %v, want nil for a conflict", err)
	}
	if result.RequeueAfter <= 0 {
		t.Errorf("RequeueAfter = %v, want a pass to be scheduled", result.RequeueAfter)
	}
}

func TestRetryStatusWriteKeepsTheReconcileError(t *testing.T) {
	// An error requeues with a backoff of its own, and it is the more interesting of the two:
	// the conflict only says the status could not be stored.
	want := errors.New("align cache-1: connection refused")

	result, err := retryStatusWrite(want, conflictError())
	if !errors.Is(err, want) {
		t.Errorf("error = %v, want %v", err, want)
	}
	if result.RequeueAfter != 0 {
		t.Errorf("RequeueAfter = %v, want none on top of the error backoff", result.RequeueAfter)
	}
}

func TestRetryStatusWriteReportsAnythingElse(t *testing.T) {
	// A status write that failed for another reason is a real failure and has to surface, with
	// whatever the pass itself ran into.
	reconcileErr := errors.New("read replication of cache-0")
	statusErr := apierrors.NewForbidden(
		schema.GroupResource{Resource: "valkeyclusters"}, "cache", errors.New("no permission"),
	)

	_, err := retryStatusWrite(reconcileErr, statusErr)
	if !errors.Is(err, reconcileErr) {
		t.Errorf("error = %v, want it to carry %v", err, reconcileErr)
	}
	if !apierrors.IsForbidden(err) {
		t.Errorf("error = %v, want it to carry the status write failure", err)
	}
}

func TestSetReadyWritesTheObservedGeneration(t *testing.T) {
	var conditions []metav1.Condition

	setReady(&conditions, 7, false, ReasonWaitingForMembers, "2 of 3 members ready")

	if len(conditions) != 1 {
		t.Fatalf("conditions = %d, want 1", len(conditions))
	}
	if conditions[0].ObservedGeneration != 7 {
		t.Errorf("ObservedGeneration = %d, want 7", conditions[0].ObservedGeneration)
	}
	if conditions[0].Status != metav1.ConditionFalse {
		t.Errorf("Status = %q, want %q", conditions[0].Status, metav1.ConditionFalse)
	}
}
