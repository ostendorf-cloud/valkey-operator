// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	valkeyv1alpha1 "github.com/ostendorf-cloud/valkey-operator/api/v1alpha1"
	"github.com/ostendorf-cloud/valkey-operator/internal/valkey"
)

// sentinelLabels are the labels of the sentinel component. The members carry their own set, so a
// Service or a budget selecting one never matches the other.
func sentinelLabels(in instance) map[string]string {
	return valkey.ObjectLabels(in.Name, valkey.TopologySentinel, valkey.ComponentSentinel, in.Spec.Version, nil)
}

// sentinelPort is the port a sentinel serves on. TLS on means the plain port is closed, see
// valkey.RenderSentinel.
func sentinelPort(spec valkeyv1alpha1.TLSSpec) int {
	if spec.Enabled {
		return valkey.PortSentinelTLS
	}
	return valkey.PortSentinel
}

// sentinelHosts are the in cluster names of the sentinel pods, one per sentinel.
//
// Sentinels are dialled one by one. The governing Service of the sentinel StatefulSet is headless,
// so each pod has a name of its own, and a view taken from one sentinel says nothing about the
// others. The names are covered by the wildcard of the serving certificate, see
// valkey.CertificateDNSNames.
func sentinelHosts(in instance, count int32) []string {
	hosts := make([]string, 0, count)
	for ordinal := range count {
		pod := valkey.PodName(valkey.SentinelName(in.Name), ordinal)
		hosts = append(hosts, valkey.PodFQDN(pod, valkey.SentinelServiceName(in.Name), in.Namespace))
	}
	return hosts
}

// validateSentinelSpec refuses a sentinel setup that cannot elect anything. The CRD rejects these
// already; this catches a resource that reached the cluster some other way.
func validateSentinelSpec(spec valkeyv1alpha1.ValkeySentinelSpec) error {
	if spec.Replicas < 2 {
		return fmt.Errorf("%w: spec.replicas is %d, a failover needs a member to promote",
			errInvalidSpec, spec.Replicas)
	}
	sentinel := spec.Sentinel
	if sentinel.Quorum < 1 || sentinel.Quorum > sentinel.Replicas || sentinel.Quorum <= sentinel.Replicas/2 {
		return fmt.Errorf("%w: spec.sentinel.quorum %d is not a majority of %d sentinels",
			errInvalidSpec, sentinel.Quorum, sentinel.Replicas)
	}
	return nil
}

// sentinelSettings is the sentinel configuration before any credential is added to it.
func sentinelSettings(in instance, spec valkeyv1alpha1.SentinelSpec) valkey.SentinelSettings {
	// Pod zero is where a new set forms its primary, see electBootstrapPrimary. It is a stable
	// starting point on purpose: rendering the current primary instead would change the
	// configuration, and so roll the sentinels, on every failover. Sentinel discovers the primary
	// by itself afterwards.
	first := valkey.PodName(valkey.MembersName(in.Name), 0)

	return valkey.SentinelSettings{
		GroupName:                   valkey.PrimaryGroupName(in.Name),
		PrimaryHost:                 valkey.PodFQDN(first, valkey.HeadlessServiceName(in.Name), in.Namespace),
		PrimaryPort:                 memberPort(in.Spec.TLS),
		Quorum:                      spec.Quorum,
		DownAfterMilliseconds:       spec.DownAfterMilliseconds,
		FailoverTimeoutMilliseconds: spec.FailoverTimeoutMilliseconds,
		TLS:                         in.Spec.TLS.Enabled,
		RequireClientCerts:          in.Spec.TLS.RequireClientCerts,
		// spec.config holds member directives. Sentinel refuses most of them and does not start,
		// so none are passed on.
	}
}

// renderSentinelConfig produces sentinel.conf and the trigger that rolls the sentinels when it
// changes, derived the same way as the member trigger, see renderMemberConfig.
func renderSentinelConfig(in instance, spec valkeyv1alpha1.SentinelSpec, creds credentials) (string, string) {
	settings := sentinelSettings(in, spec)
	shape := valkey.RenderSentinel(settings)

	settings.Password = creds.Password
	return valkey.RenderSentinel(settings), changeTrigger(shape, creds.SecretName, creds.Version)
}

// reconcileSentinels applies everything the sentinel component consists of: its configuration, the
// Service sentinel aware clients query, the StatefulSet and the budget that protects the quorum.
func reconcileSentinels(
	ctx context.Context, c client.Client, scheme *runtime.Scheme, in instance,
	spec valkeyv1alpha1.SentinelSpec, creds credentials,
) error {
	labels := sentinelLabels(in)

	rendered, configHash := renderSentinelConfig(in, spec, creds)
	objects := []client.Object{
		valkey.SentinelConfigSecret(in.Name, in.Namespace, rendered, labels),
		valkey.SentinelService(in.Name, in.Namespace, in.Spec.TLS.Enabled, labels),
		valkey.SentinelStatefulSet(valkey.SentinelOptions{
			Instance:   in.Name,
			Namespace:  in.Namespace,
			Replicas:   spec.Replicas,
			Resources:  spec.Resources,
			Spec:       in.Spec,
			ConfigHash: configHash,
			Labels:     labels,
		}),
	}
	for _, object := range objects {
		if err := apply(ctx, c, scheme, in.Owner, object); err != nil {
			return err
		}
	}

	budget := valkey.SentinelDisruptionBudget(spec.Replicas, spec.Quorum, in.Name, labels)
	if !in.Spec.Placement.PodDisruptionBudget || budget == nil {
		return deleteIfExists(ctx, c, &policyv1.PodDisruptionBudget{
			ObjectMeta: objectMeta(valkey.SentinelName(in.Name), in.Namespace, nil),
		})
	}
	budget.Namespace = in.Namespace
	return apply(ctx, c, scheme, in.Owner, budget)
}

// readySentinels is how many sentinel pods are ready, which for a sentinel is a TCP probe on its
// port. Zero when the StatefulSet does not exist yet.
func readySentinels(ctx context.Context, c client.Client, in instance) (int32, error) {
	var set appsv1.StatefulSet
	key := client.ObjectKey{Namespace: in.Namespace, Name: valkey.SentinelName(in.Name)}
	if err := c.Get(ctx, key, &set); err != nil {
		if apierrors.IsNotFound(err) {
			return 0, nil
		}
		return 0, fmt.Errorf("get sentinel statefulset: %w", err)
	}
	return set.Status.ReadyReplicas, nil
}

// quorumReachable reports whether enough sentinels are up to start a failover. With fewer than the
// quorum none can happen, and the instance is one primary loss away from an outage.
func quorumReachable(ready, quorum int32) bool {
	return quorum > 0 && ready >= quorum
}

// dialSentinel opens a connection to one sentinel.
func dialSentinel(dial dialer, in instance, creds credentials, host string) (admin, error) {
	return dialerOrDefault(dial)(dialOptions{
		Host: host,
		Port: sentinelPort(in.Spec.TLS),
		// No password: sentinel authentication is not configured, and the password in creds is the
		// members', which a sentinel without requirepass answers with an error.
		Password: "",
		// Every connection uses the instance's TLS settings, sentinels included.
		TLS: creds.TLS,
	})
}

// sentinelViews is what every sentinel that answered says about the primary.
type sentinelViews struct {
	// Views holds one answer per sentinel that replied. A sentinel that did not is left out.
	Views []valkey.SentinelPrimary
}

// askSentinels asks every sentinel which member it considers primary.
//
// Each sentinel is its own source: one that is partitioned or has not noticed a failover yet keeps
// its old answer, and only the whole set shows that.
func askSentinels(ctx context.Context, dial dialer, in instance, creds credentials, count int32) sentinelViews {
	var out sentinelViews
	for _, host := range sentinelHosts(in, count) {
		view, err := askSentinel(ctx, dial, in, creds, host)
		if err != nil {
			continue
		}
		out.Views = append(out.Views, view)
	}
	return out
}

func askSentinel(
	ctx context.Context, dial dialer, in instance, creds credentials, host string,
) (valkey.SentinelPrimary, error) {
	conn, err := dialSentinel(dial, in, creds, host)
	if err != nil {
		return valkey.SentinelPrimary{}, fmt.Errorf("%w: sentinel %s: %w", errUnreachable, host, err)
	}
	defer conn.Close()

	return conn.SentinelPrimary(ctx, valkey.PrimaryGroupName(in.Name))
}

// Unanimous reports whether at least quorum sentinels answered and all of them name the same
// address, with no flag beyond the plain primary role on any of them.
//
// A sentinel in the middle of a failover reports the primary with extra flags, so that case reads
// as not settled here without the flag having to be named. Checked against valkey-io/valkey
// src/sentinel.c: addReplySentinelValkeyInstance adds failover_in_progress to the flags of a primary
// while one runs.
func (s sentinelViews) Unanimous(quorum int32) bool {
	if len(s.Views) == 0 || int64(len(s.Views)) < int64(quorum) {
		return false
	}
	first := s.Views[0]
	for _, view := range s.Views {
		if view.Down() || view.Host != first.Host || view.Port != first.Port {
			return false
		}
	}
	return true
}

// Primary is the address the sentinels agree on, empty unless they do.
func (s sentinelViews) Primary(quorum int32) (valkey.SentinelPrimary, bool) {
	if !s.Unanimous(quorum) {
		return valkey.SentinelPrimary{}, false
	}
	return s.Views[0], true
}

// Address is what the sentinels report as primary, empty while any of them differs.
func (s sentinelViews) Address() string {
	if len(s.Views) == 0 {
		return ""
	}
	first := s.Views[0]
	for _, view := range s.Views {
		if view.Host != first.Host || view.Port != first.Port {
			return ""
		}
	}
	return sentinelAddress(first)
}

// sentinelAddress is the primary as sentinel reports it.
func sentinelAddress(view valkey.SentinelPrimary) string {
	return net.JoinHostPort(view.Host, strconv.Itoa(view.Port))
}

// sentinelNamesPod reports whether the address sentinel reports is the given pod.
//
// Sentinel reports the host the member announced, which is the pod DNS name where hostnames are
// kept and the pod ip after a failover moved the role to a member that announced none.
func sentinelNamesPod(view valkey.SentinelPrimary, pod, podIP string) bool {
	if podIP != "" && view.Host == podIP {
		return true
	}
	label, _, _ := strings.Cut(view.Host, ".")
	return label == pod
}

// podIP is the address of a pod, empty when it is gone or has none yet.
func podIP(ctx context.Context, c client.Client, namespace, name string) (string, error) {
	var pod corev1.Pod
	if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &pod); err != nil {
		if apierrors.IsNotFound(err) {
			return "", nil
		}
		return "", fmt.Errorf("get pod %s: %w", name, err)
	}
	return pod.Status.PodIP, nil
}

// sentinelFailover hands the primary role over through the sentinels, for rollUpgrade.
//
// The sentinels own the decision. A handover on the member itself would leave them monitoring the
// member that was just demoted, and they would pull the instance back onto it as soon as its pod
// restarts. So the operator asks them, and only deletes the old primary on a later pass, once the
// members report that the role moved.
func sentinelFailover(
	c client.Client, dial dialer, in instance, creds credentials, quorum, sentinels int32, quorumUp bool,
) failoverFunc {
	return func(ctx context.Context, primary string) error {
		if !quorumUp {
			// Sentinel would refuse, and a refusal says less than the reason.
			return fmt.Errorf("%w: fewer sentinels are ready than the quorum", errSentinelDisagrees)
		}

		ip, err := podIP(ctx, c, in.Namespace, primary)
		if err != nil {
			return err
		}
		// A failover moves whatever the sentinels monitor. If that is not the member the rollout
		// means to restart, handing over would restart the one still holding the role. Every
		// sentinel that answers has to name it, not one of them.
		views := askSentinels(ctx, dial, in, creds, sentinels)
		view, agreed := views.Primary(quorum)
		if !agreed || !sentinelNamesPod(view, primary, ip) {
			return fmt.Errorf("%w: sentinels report %q as primary, members report %s",
				errSentinelDisagrees, views.Address(), primary)
		}

		// The view is read again and the command sent on one connection, so both go to the same
		// sentinel. Two connections to different sentinels could check one and command another.
		for _, host := range sentinelHosts(in, sentinels) {
			conn, err := dialSentinel(dial, in, creds, host)
			if err != nil {
				continue
			}
			err = failoverOn(ctx, conn, in, primary, ip)
			conn.Close()
			return err
		}
		return fmt.Errorf("%w: no sentinel accepted a connection to fail over %s", errUnreachable, primary)
	}
}

// failoverOn checks that the sentinel on this connection still names the primary and then asks it
// to fail over.
func failoverOn(ctx context.Context, conn admin, in instance, primary, podIP string) error {
	group := valkey.PrimaryGroupName(in.Name)

	view, err := conn.SentinelPrimary(ctx, group)
	if err != nil {
		return err
	}
	if !sentinelNamesPod(view, primary, podIP) {
		return fmt.Errorf("%w: sentinel reports %s as primary, members report %s",
			errSentinelDisagrees, sentinelAddress(view), primary)
	}

	// The forced form stays. SENTINEL FAILOVER <name> COORDINATED first ships in Valkey 9.0: the
	// 9.0.0 src/sentinel.c has the SRI_COORD_FAILOVER flag, the 8.1.0 one has no coordinated
	// handling, and valkey.io/topics/sentinel says "In Valkey 9.0 and later, this command accepts a
	// COORDINATED option". The operator supports the 8 and 9 lines, so 8 members would reject it.
	// Using it needs the client method and a version check on the sentinel image.
	err = conn.SentinelFailover(ctx, group)
	// Checked against valkey-io/valkey src/sentinel.c: SENTINEL FAILOVER answers
	// "-INPROG Failover already in progress" when one is running. The pass before this one
	// asked already, and waiting for it is the outcome wanted, so it is not an error.
	if err != nil && !strings.Contains(err.Error(), "INPROG") {
		return fmt.Errorf("fail over %s through the sentinels: %w", primary, err)
	}
	return nil
}
