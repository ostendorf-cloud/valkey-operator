// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	valkeyv1alpha1 "github.com/ostendorf-cloud/valkey-operator/api/v1alpha1"
	"github.com/ostendorf-cloud/valkey-operator/internal/valkey"
)

// defaultUserPasswordKey is the key a user's password lives under when the spec names none.
const defaultUserPasswordKey = "password"

// ValkeyUserReconciler reconciles a ValkeyUser.
type ValkeyUserReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	// Dialer opens admin connections to the members. Left nil in production, where it falls back to
	// the real client; a test supplies a fake, because an envtest API server has no Valkey
	// processes behind it.
	Dialer dialer
}

// +kubebuilder:rbac:groups=valkey.ostendorf.cloud,resources=valkeyusers,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=valkey.ostendorf.cloud,resources=valkeyusers/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=valkey.ostendorf.cloud,resources=valkeyusers/finalizers,verbs=update

// userTarget is what a ValkeyUser needs to know about the resource it attaches to.
type userTarget struct {
	Name     string
	Topology valkey.Topology
	Spec     valkeyv1alpha1.ValkeyCommonSpec
	// Deleting is set while the target is being removed. Its members go with it, so there is
	// nothing left to clean an account off.
	Deleting bool
}

// member is one pod a user has to be applied to.
type userMember struct {
	Name string
	Host string
	// Running is the pod phase, which tells a member that can hold the account from one that has
	// not started.
	Running bool
}

// Reconcile converges a ValkeyUser onto its spec.
//
// The account is applied to every member of the target on every pass. A member that restarted has
// lost it, because the users live in the running process and not in a file, see valkey.ACLRules,
// and the members are the source of truth for what they carry: nothing in the status says an
// account exists.
func (r *ValkeyUserReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	var user valkeyv1alpha1.ValkeyUser
	if err := r.Get(ctx, req.NamespacedName, &user); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("get valkeyuser: %w", err)
	}

	if !user.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, r.finalize(ctx, &user)
	}

	// Before anything is created on a member, so a delete that arrives mid pass still finds the
	// finalizer that removes the account again.
	if !controllerutil.ContainsFinalizer(&user, valkeyv1alpha1.Finalizer) {
		patch := client.MergeFrom(user.DeepCopy())
		controllerutil.AddFinalizer(&user, valkeyv1alpha1.Finalizer)
		if err := r.Patch(ctx, &user, patch); err != nil {
			return ctrl.Result{}, fmt.Errorf("add finalizer: %w", err)
		}
	}

	status := user.Status.DeepCopy()
	status.ObservedGeneration = user.Generation

	result, err := r.reconcile(ctx, &user, status)
	if err != nil {
		setReady(&status.Conditions, user.Generation, false, reasonFor(err), err.Error())
	}

	user.Status = *status
	if statusErr := r.Status().Update(ctx, &user); statusErr != nil {
		if apierrors.IsConflict(statusErr) {
			log.V(1).Info("status write conflicted, scheduling another pass")
		}
		return retryStatusWrite(err, statusErr)
	}

	return result, err
}

func (r *ValkeyUserReconciler) reconcile(
	ctx context.Context,
	user *valkeyv1alpha1.ValkeyUser,
	status *valkeyv1alpha1.ValkeyUserStatus,
) (ctrl.Result, error) {
	generation := user.Generation

	if err := validateUser(user.Spec); err != nil {
		return ctrl.Result{}, err
	}

	owner, err := usernameOwner(ctx, r.Client, user)
	if err != nil {
		return ctrl.Result{}, err
	}
	if owner != "" {
		status.AppliedToMembers = 0
		setReady(&status.Conditions, generation, false, ReasonUsernameConflict,
			fmt.Sprintf("username %q on this target is already managed by ValkeyUser %q", user.Spec.Username, owner))
		return ctrl.Result{RequeueAfter: requeueConverging}, nil
	}

	target, err := resolveUserTarget(ctx, r.Client, user.Namespace, user.Spec.TargetRef)
	if err != nil {
		if errors.Is(err, errTargetNotFound) {
			status.AppliedToMembers = 0
			setReady(&status.Conditions, generation, false, ReasonTargetNotFound, err.Error())
			return ctrl.Result{RequeueAfter: requeueConverging}, nil
		}
		return ctrl.Result{}, err
	}

	password, secretName, err := r.resolveUserPassword(ctx, user, target)
	if err != nil {
		return ctrl.Result{}, err
	}
	status.PasswordSecretName = secretName

	creds, in, err := r.adminCredentials(ctx, user.Namespace, target)
	if err != nil {
		return userPending(err, status, generation)
	}
	if creds.TLS, err = resolveTLS(ctx, r.Client, in); err != nil {
		return tlsPending(err, &status.Conditions, generation)
	}

	members, err := listUserMembers(ctx, r.Client, user.Namespace, target)
	if err != nil {
		return ctrl.Result{}, err
	}
	// A pod that has not started yet is not unreachable, it is not there yet. Its start raises a
	// Pod event, which the pod watch turns into a new pass.
	members = runningMembers(members)
	if len(members) == 0 {
		status.AppliedToMembers = 0
		setReady(&status.Conditions, generation, false, ReasonWaitingForMembers,
			"the target has no members yet")
		return ctrl.Result{RequeueAfter: requeueConverging}, nil
	}

	rules := userRules(user.Spec, password)
	applied, failed := r.applyToMembers(ctx, members, user.Spec.Username, rules, creds, in)
	status.AppliedToMembers = applied

	if len(failed) > 0 {
		setReady(&status.Conditions, generation, false, ReasonUnreachable,
			fmt.Sprintf("applied to %d of %d members: %s", applied, len(members), strings.Join(failed, "; ")))
		return ctrl.Result{RequeueAfter: requeueConverging}, nil
	}

	setReady(&status.Conditions, generation, true, ReasonReconciled,
		fmt.Sprintf("applied to %d of %d members", applied, len(members)))
	// Looked at again on a timer. A member that restarts has lost the account, and a Secret the
	// spec references is not watched.
	return ctrl.Result{RequeueAfter: requeueSettled}, nil
}

// userRules is the rule list for ACL SETUSER, starting from reset.
//
// ACL SETUSER on an existing user adds to it, and >password adds a password to the valid ones, so
// without reset a rotated password would leave the old one working and a removed key pattern would
// stay granted. reset returns the user to its state at creation, which is off with no password,
// keys, channels or commands, and the rules after it build the account up again. A refused rule
// then leaves the account off rather than half old and half new.
// Source: https://valkey.io/topics/acl/
func userRules(spec valkeyv1alpha1.ValkeyUserSpec, password string) []string {
	return append([]string{"reset"}, valkey.ACLRules(valkey.ACLUserFromSpec(spec, password))...)
}

// applyToMembers sets the user on every member and returns how many took it and why the others did
// not. The reason of a failure never carries the rules: the client withholds the server text of a
// refused ACL SETUSER, and the dial error holds an address only.
func (r *ValkeyUserReconciler) applyToMembers(
	ctx context.Context, members []userMember, username string, rules []string,
	creds credentials, in instance,
) (int32, []string) {
	dial := dialerOrDefault(r.Dialer)

	var applied int32
	var failed []string
	for _, member := range members {
		conn, err := dial(dialOptions{
			Host:     member.Host,
			Port:     memberPort(in.Spec.TLS),
			Password: creds.Password,
			TLS:      creds.TLS,
		})
		if err != nil {
			failed = append(failed, fmt.Sprintf("%s: %v", member.Name, err))
			continue
		}
		err = conn.ACLSetUser(ctx, username, rules)
		conn.Close()
		if err != nil {
			failed = append(failed, fmt.Sprintf("%s: %v", member.Name, err))
			continue
		}
		applied++
	}
	return applied, failed
}

// finalize removes the account from the members and releases the resource.
func (r *ValkeyUserReconciler) finalize(ctx context.Context, user *valkeyv1alpha1.ValkeyUser) error {
	if !controllerutil.ContainsFinalizer(user, valkeyv1alpha1.Finalizer) {
		return nil
	}

	if err := r.removeAccount(ctx, user); err != nil {
		return err
	}

	patch := client.MergeFrom(user.DeepCopy())
	controllerutil.RemoveFinalizer(user, valkeyv1alpha1.Finalizer)
	if err := r.Patch(ctx, user, patch); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("remove finalizer: %w", err)
	}
	return nil
}

// removeAccount deletes the user from every member that is running.
//
// A target that is gone, or going, takes its members with it, so there is nothing to delete and
// the finalizer must not hold the resource. A member that is running and does not answer is an
// error and is retried: dropping the finalizer then would leave the account behind.
func (r *ValkeyUserReconciler) removeAccount(ctx context.Context, user *valkeyv1alpha1.ValkeyUser) error {
	// Never touches a name the operator renders itself. The default user is not removable and an
	// attempt would only fail.
	if err := valkey.ValidateUsername(user.Spec.Username); err != nil || user.Spec.Username == "" {
		return nil //nolint:nilerr // an invalid name was never applied, so there is nothing to remove
	}

	// The account belongs to the user that won the name. A user that lost it never applied
	// anything, and deleting the account would take it from the winner.
	if owner, err := usernameOwner(ctx, r.Client, user); err != nil || owner != "" {
		return err
	}

	target, err := resolveUserTarget(ctx, r.Client, user.Namespace, user.Spec.TargetRef)
	if err != nil {
		if errors.Is(err, errTargetNotFound) {
			return nil
		}
		return err
	}
	if target.Deleting {
		return nil
	}

	members, err := listUserMembers(ctx, r.Client, user.Namespace, target)
	if err != nil {
		return err
	}
	members = runningMembers(members)
	if len(members) == 0 {
		return nil
	}

	creds, in, err := r.adminCredentials(ctx, user.Namespace, target)
	if err != nil {
		return err
	}
	if creds.TLS, err = resolveTLS(ctx, r.Client, in); err != nil {
		return err
	}

	dial := dialerOrDefault(r.Dialer)
	var errs []error
	for _, member := range members {
		conn, err := dial(dialOptions{
			Host:     member.Host,
			Port:     memberPort(in.Spec.TLS),
			Password: creds.Password,
			TLS:      creds.TLS,
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("%w: delete user on %s: %w", errUnreachable, member.Name, err))
			continue
		}
		// ACL DELUSER skips a name that does not exist, so a member that restarted and lost the
		// account, or a pass that already removed it, is not an error.
		// Source: https://valkey.io/commands/acl-deluser/
		err = conn.ACLDelUser(ctx, user.Spec.Username)
		conn.Close()
		if err != nil {
			errs = append(errs, fmt.Errorf("delete user on %s: %w", member.Name, err))
		}
	}
	return errors.Join(errs...)
}

// validateUser refuses what the operator will not act on.
func validateUser(spec valkeyv1alpha1.ValkeyUserSpec) error {
	if spec.Username == "" {
		return fmt.Errorf("%w: spec.username is empty", errInvalidSpec)
	}
	if err := valkey.ValidateUsername(spec.Username); err != nil {
		return fmt.Errorf("%w: %w", errInvalidSpec, err)
	}
	return nil
}

// resolveUserTarget reads the resource a user attaches to.
func resolveUserTarget(
	ctx context.Context, c client.Client, namespace string, ref valkeyv1alpha1.TargetReference,
) (userTarget, error) {
	key := client.ObjectKey{Namespace: namespace, Name: ref.Name}

	var (
		obj      client.Object
		topology valkey.Topology
		spec     func() valkeyv1alpha1.ValkeyCommonSpec
	)
	switch ref.Kind {
	case valkeyv1alpha1.TargetStandalone:
		o := &valkeyv1alpha1.ValkeyStandalone{}
		obj, topology, spec = o, valkey.TopologyStandalone, func() valkeyv1alpha1.ValkeyCommonSpec { return o.Spec.ValkeyCommonSpec }
	case valkeyv1alpha1.TargetSentinel:
		o := &valkeyv1alpha1.ValkeySentinel{}
		obj, topology, spec = o, valkey.TopologySentinel, func() valkeyv1alpha1.ValkeyCommonSpec { return o.Spec.ValkeyCommonSpec }
	case valkeyv1alpha1.TargetCluster:
		o := &valkeyv1alpha1.ValkeyCluster{}
		obj, topology, spec = o, valkey.TopologyCluster, func() valkeyv1alpha1.ValkeyCommonSpec { return o.Spec.ValkeyCommonSpec }
	default:
		return userTarget{}, fmt.Errorf("%w: unknown target kind %q", errInvalidSpec, ref.Kind)
	}

	if err := c.Get(ctx, key, obj); err != nil {
		if apierrors.IsNotFound(err) {
			return userTarget{}, fmt.Errorf("%w: %s %s", errTargetNotFound, ref.Kind, key)
		}
		return userTarget{}, fmt.Errorf("get target %s %s: %w", ref.Kind, key, err)
	}

	return userTarget{
		Name:     obj.GetName(),
		Topology: topology,
		Spec:     spec(),
		Deleting: !obj.GetDeletionTimestamp().IsZero(),
	}, nil
}

// adminCredentials reads the password the target's members demand, without creating anything.
//
// The target's own reconciler owns that Secret. Generating it from here would put a second writer
// next to it, so a Secret that is not there yet is a wait.
func (r *ValkeyUserReconciler) adminCredentials(
	ctx context.Context, namespace string, target userTarget,
) (credentials, instance, error) {
	in := instance{
		Name:      target.Name,
		Namespace: namespace,
		Topology:  target.Topology,
		Spec:      target.Spec,
	}

	spec := target.Spec.Auth
	if !spec.Enabled {
		return credentials{}, in, nil
	}

	key := spec.PasswordKey
	if key == "" {
		key = defaultUserPasswordKey
	}
	name := valkey.AuthSecretName(target.Name)
	if spec.SecretRef != nil {
		name = spec.SecretRef.Name
	}

	var secret corev1.Secret
	ref := types.NamespacedName{Namespace: namespace, Name: name}
	if err := r.Get(ctx, ref, &secret); err != nil {
		if apierrors.IsNotFound(err) {
			return credentials{}, in, fmt.Errorf("%w: auth secret %s", errTargetPending, ref)
		}
		return credentials{}, in, fmt.Errorf("read auth secret %s: %w", ref, err)
	}
	creds, err := credentialsFromGenerated(&secret, name, key)
	return creds, in, err
}

// userPending turns a target that is not ready to be spoken to into another pass.
func userPending(
	err error, status *valkeyv1alpha1.ValkeyUserStatus, generation int64,
) (ctrl.Result, error) {
	if errors.Is(err, errTargetPending) {
		status.AppliedToMembers = 0
		setReady(&status.Conditions, generation, false, ReasonProgressing, err.Error())
		return ctrl.Result{RequeueAfter: requeueConverging}, nil
	}
	return ctrl.Result{}, err
}

// resolveUserPassword returns the password of the account and the Secret it came from.
//
// A referenced Secret belongs to the user and is only read. Otherwise one is generated once and
// then only read, for the reason resolveAuth gives: a new password on a later pass would lock out
// every client holding the old one. Rotating means changing the Secret.
func (r *ValkeyUserReconciler) resolveUserPassword(
	ctx context.Context, user *valkeyv1alpha1.ValkeyUser, target userTarget,
) (string, string, error) {
	key := user.Spec.PasswordKey
	if key == "" {
		key = defaultUserPasswordKey
	}

	if ref := user.Spec.PasswordSecretRef; ref != nil {
		var secret corev1.Secret
		name := types.NamespacedName{Namespace: user.Namespace, Name: ref.Name}
		if err := r.Get(ctx, name, &secret); err != nil {
			return "", "", fmt.Errorf("read password secret %s: %w", name, err)
		}
		password, err := valkey.PasswordFromSecret(&secret, key)
		return password, ref.Name, err
	}

	secretName := valkey.UserSecretName(user)
	name := types.NamespacedName{Namespace: user.Namespace, Name: secretName}

	var existing corev1.Secret
	err := r.Get(ctx, name, &existing)
	switch {
	case err == nil:
		creds, credErr := credentialsFromGenerated(&existing, secretName, key)
		return creds.Password, secretName, credErr

	case apierrors.IsNotFound(err):
		password, genErr := valkey.GeneratePassword()
		if genErr != nil {
			return "", "", genErr
		}
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      secretName,
				Namespace: user.Namespace,
				Labels:    valkey.ObjectLabels(target.Name, target.Topology, valkey.ComponentValkey, "", nil),
			},
			Type: corev1.SecretTypeOpaque,
			Data: map[string][]byte{key: []byte(password)},
		}
		if refErr := controllerutil.SetControllerReference(user, secret, r.Scheme); refErr != nil {
			return "", "", fmt.Errorf("set owner on password secret %s: %w", name, refErr)
		}

		// Create, never apply, see resolveAuth: two passes racing here must have one winner.
		createErr := r.Create(ctx, secret, fieldOwner)
		switch {
		case createErr == nil:
			return password, secretName, nil
		case apierrors.IsAlreadyExists(createErr):
			// The other pass won and its password is the one that counts.
			creds, readErr := readGeneratedAuth(ctx, r.Client, name, secretName, key)
			return creds.Password, secretName, readErr
		default:
			return "", "", fmt.Errorf("create password secret %s: %w", name, createErr)
		}

	default:
		return "", "", fmt.Errorf("read password secret %s: %w", name, err)
	}
}

// listUserMembers lists the data members of the target, the ones a scale in has not removed yet
// included, in name order.
//
// Listed from the pods and not computed from the spec: the members are the source of truth, and in
// a cluster the number of pods differs from what the spec says while a shard is being drained.
// Sentinel processes carry another component label and are not listed, because they hold no data
// users.
func listUserMembers(
	ctx context.Context, c client.Client, namespace string, target userTarget,
) ([]userMember, error) {
	var pods corev1.PodList
	if err := c.List(ctx, &pods,
		client.InNamespace(namespace),
		client.MatchingLabels(valkey.SelectorLabels(target.Name, target.Topology, valkey.ComponentValkey)),
	); err != nil {
		return nil, fmt.Errorf("list member pods: %w", err)
	}

	headless := valkey.HeadlessServiceName(target.Name)
	members := make([]userMember, 0, len(pods.Items))
	for i := range pods.Items {
		pod := &pods.Items[i]
		if !pod.DeletionTimestamp.IsZero() {
			continue
		}
		members = append(members, userMember{
			Name:    pod.Name,
			Host:    valkey.PodFQDN(pod.Name, headless, namespace),
			Running: pod.Status.Phase == corev1.PodRunning,
		})
	}
	slices.SortFunc(members, func(a, b userMember) int { return strings.Compare(a.Name, b.Name) })
	return members, nil
}

// usernameOwner returns the name of another ValkeyUser that manages the same username on the same
// target and wins it, or an empty string when this user holds the name. The older user wins, and
// the name breaks a tie, so every pass and every user reaches the same answer. A user that is being
// deleted never wins: its account is about to go.
func usernameOwner(ctx context.Context, c client.Reader, user *valkeyv1alpha1.ValkeyUser) (string, error) {
	var list valkeyv1alpha1.ValkeyUserList
	if err := c.List(ctx, &list, client.InNamespace(user.Namespace)); err != nil {
		return "", fmt.Errorf("list valkey users: %w", err)
	}

	owner := ""
	best := user
	for i := range list.Items {
		other := &list.Items[i]
		if other.Name == user.Name || other.DeletionTimestamp != nil ||
			other.Spec.TargetRef != user.Spec.TargetRef || other.Spec.Username != user.Spec.Username {
			continue
		}
		if older(other, best) {
			owner, best = other.Name, other
		}
	}
	return owner, nil
}

// older reports whether a was created before b, with the name as the tie breaker.
func older(a, b *valkeyv1alpha1.ValkeyUser) bool {
	if !a.CreationTimestamp.Equal(&b.CreationTimestamp) {
		return a.CreationTimestamp.Before(&b.CreationTimestamp)
	}
	return a.Name < b.Name
}

// runningMembers keeps the members whose pod runs. A pod that never started holds no account.
func runningMembers(members []userMember) []userMember {
	running := make([]userMember, 0, len(members))
	for _, member := range members {
		if member.Running {
			running = append(running, member)
		}
	}
	return running
}

// SetupWithManager wires the controller to the kinds it owns and to what changes its inputs.
func (r *ValkeyUserReconciler) SetupWithManager(mgr ctrl.Manager) error {
	users := func(match func(valkeyv1alpha1.ValkeyUser) bool) handler.MapFunc {
		return func(ctx context.Context, obj client.Object) []reconcile.Request {
			var list valkeyv1alpha1.ValkeyUserList
			if err := r.List(ctx, &list, client.InNamespace(obj.GetNamespace())); err != nil {
				return nil
			}
			var requests []reconcile.Request
			for i := range list.Items {
				if match(list.Items[i]) {
					requests = append(requests, reconcile.Request{
						NamespacedName: client.ObjectKeyFromObject(&list.Items[i]),
					})
				}
			}
			return requests
		}
	}

	targetOf := func(kind valkeyv1alpha1.TargetKind) handler.MapFunc {
		return func(ctx context.Context, obj client.Object) []reconcile.Request {
			name := obj.GetName()
			return users(func(u valkeyv1alpha1.ValkeyUser) bool {
				return u.Spec.TargetRef.Kind == kind && u.Spec.TargetRef.Name == name
			})(ctx, obj)
		}
	}

	// A member pod that appears or restarts has no account, so its events wake every user of its
	// instance and the account is back in seconds and not on the next timer.
	podTarget := func(ctx context.Context, obj client.Object) []reconcile.Request {
		labels := obj.GetLabels()
		if labels[valkey.LabelManagedBy] != valkey.ManagedByValue ||
			labels[valkey.LabelComponent] != string(valkey.ComponentValkey) {
			return nil
		}
		kind, ok := targetKindOf(valkey.Topology(labels[valkey.LabelTopology]))
		if !ok {
			return nil
		}
		name := labels[valkey.LabelInstance]
		return users(func(u valkeyv1alpha1.ValkeyUser) bool {
			return u.Spec.TargetRef.Kind == kind && u.Spec.TargetRef.Name == name
		})(ctx, obj)
	}

	return ctrl.NewControllerManagedBy(mgr).
		For(&valkeyv1alpha1.ValkeyUser{}).
		Owns(&corev1.Secret{}).
		Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(podTarget)).
		Watches(&valkeyv1alpha1.ValkeyStandalone{},
			handler.EnqueueRequestsFromMapFunc(targetOf(valkeyv1alpha1.TargetStandalone))).
		Watches(&valkeyv1alpha1.ValkeySentinel{},
			handler.EnqueueRequestsFromMapFunc(targetOf(valkeyv1alpha1.TargetSentinel))).
		Watches(&valkeyv1alpha1.ValkeyCluster{},
			handler.EnqueueRequestsFromMapFunc(targetOf(valkeyv1alpha1.TargetCluster))).
		Named("valkeyuser").
		Complete(r)
}

// targetKindOf is the kind that owns a topology.
func targetKindOf(topology valkey.Topology) (valkeyv1alpha1.TargetKind, bool) {
	switch topology {
	case valkey.TopologyStandalone:
		return valkeyv1alpha1.TargetStandalone, true
	case valkey.TopologySentinel:
		return valkeyv1alpha1.TargetSentinel, true
	case valkey.TopologyCluster:
		return valkeyv1alpha1.TargetCluster, true
	}
	return "", false
}
