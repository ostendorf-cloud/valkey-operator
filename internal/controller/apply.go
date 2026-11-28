// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

// fieldOwner is the server side apply owner. Stable across releases on purpose: changing it would
// orphan every field this operator already owns, and the next apply would fight the old owner.
const fieldOwner = client.FieldOwner("valkey-operator")

// apply creates or updates an owned object through server side apply.
//
// Server side apply rather than a read, modify, write cycle: the operator declares only the fields
// it owns, so a second reconcile with unchanged input writes nothing and a field somebody else
// set is left alone instead of being reverted on every pass.
func apply(ctx context.Context, c client.Client, scheme *runtime.Scheme, owner client.Object, desired client.Object) error {
	if err := controllerutil.SetControllerReference(owner, desired, scheme); err != nil {
		return fmt.Errorf("set owner on %s: %w", describe(desired), err)
	}

	// Server side apply needs the kind on the wire, and an object built in Go carries none.
	gvk, err := apiutil.GVKForObject(desired, scheme)
	if err != nil {
		return fmt.Errorf("resolve kind of %s: %w", describe(desired), err)
	}
	desired.GetObjectKind().SetGroupVersionKind(gvk)

	// The typed object goes through unstructured because the apply API takes an apply
	// configuration, and neither our own types nor the cert-manager and Prometheus ones ship
	// generated apply configurations to hand it directly.
	raw, err := runtime.DefaultUnstructuredConverter.ToUnstructured(desired)
	if err != nil {
		return fmt.Errorf("convert %s: %w", describe(desired), err)
	}

	cfg := client.ApplyConfigurationFromUnstructured(&unstructured.Unstructured{Object: raw})
	if err := c.Apply(ctx, cfg, fieldOwner, client.ForceOwnership); err != nil {
		return fmt.Errorf("apply %s: %w", describe(desired), err)
	}
	return nil
}

// deleteIfExists removes an object the spec no longer asks for. A missing object is success: the
// desired state is reached either way, and treating it as an error would make every reconcile
// after the first deletion fail.
func deleteIfExists(ctx context.Context, c client.Client, obj client.Object) error {
	if err := c.Delete(ctx, obj); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete %s: %w", describe(obj), err)
	}
	return nil
}

// changeTrigger is the value that rolls the pods when their configuration moved without the
// StatefulSet itself changing.
//
// It is derived from the configuration rendered without the credentials and from the version of
// the Secret the credentials came from. The credentials themselves never enter it: a change to
// them moves the Secret's version, and that is all the trigger needs to notice. A sentinel
// configuration is rendered the same way and goes through this function too.
func changeTrigger(withoutCredentials, secretName, secretVersion string) string {
	// A length prefix keeps the parts from running into each other.
	input := fmt.Sprintf("%d:%s\n%d:%s\n%s", len(withoutCredentials), withoutCredentials,
		len(secretName), secretName, secretVersion)
	sum := sha256.Sum256([]byte(input))
	// Half the digest is plenty to notice a change and keeps the annotation readable.
	return hex.EncodeToString(sum[:16])
}

func describe(obj client.Object) string {
	kind := obj.GetObjectKind().GroupVersionKind().Kind
	if kind == "" {
		kind = fmt.Sprintf("%T", obj)
	}
	if obj.GetNamespace() == "" {
		return fmt.Sprintf("%s %s", kind, obj.GetName())
	}
	return fmt.Sprintf("%s %s/%s", kind, obj.GetNamespace(), obj.GetName())
}

// objectMeta is the metadata every owned object carries.
func objectMeta(name, namespace string, labels map[string]string) metav1.ObjectMeta {
	return metav1.ObjectMeta{
		Name:      name,
		Namespace: namespace,
		Labels:    labels,
	}
}
