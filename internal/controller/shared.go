// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	valkeyv1alpha1 "github.com/ostendorf-cloud/valkey-operator/api/v1alpha1"
	"github.com/ostendorf-cloud/valkey-operator/internal/valkey"
)

// instance is the part of a resource that every topology shares.
//
// ADR 0002 split the three kinds deliberately and named the risk: the behaviour they share has to
// be factored out on purpose, or it gets copied three times and drifts. This struct and the
// functions below are that factoring.
type instance struct {
	Owner      client.Object
	Name       string
	Namespace  string
	Topology   valkey.Topology
	Spec       valkeyv1alpha1.ValkeyCommonSpec
	Labels     map[string]string
	Generation int64
	// Replicas is the data member count, used to decide whether a read Service and a disruption
	// budget are worth creating.
	Replicas int32
}

// backupSource is the Service the backup job dumps from.
//
// The read Service where replicas exist, so a snapshot does not make the primary serve a full sync
// on top of its write load. With no replica there is nothing to spare and the primary it is. In
// cluster mode every member holds a different third of the keyspace, so a single dump would be a
// partial backup; that case is handled by the cluster reconciler, not here.
func backupSource(in instance) string {
	service := valkey.ClientServiceName(in.Name)
	if in.Topology != valkey.TopologyCluster && in.Replicas > 1 {
		service = valkey.ReadServiceName(in.Name)
	}
	return fmt.Sprintf("%s.%s.svc.%s", service, in.Namespace, valkey.ClusterDomain)
}

// backupPlaceholder names the backup CronJob for a Get or a Delete, without building the whole
// thing.
func backupPlaceholder(in instance) *batchv1.CronJob {
	return &batchv1.CronJob{
		ObjectMeta: objectMeta(valkey.BackupScheduleName(in.Name), in.Namespace, nil),
	}
}

// newInstance builds the shared view of a resource.
func newInstance(owner client.Object, topology valkey.Topology, spec valkeyv1alpha1.ValkeyCommonSpec, replicas int32) instance {
	return instance{
		Owner:      owner,
		Name:       owner.GetName(),
		Namespace:  owner.GetNamespace(),
		Topology:   topology,
		Spec:       spec,
		Labels:     valkey.ObjectLabels(owner.GetName(), topology, valkey.ComponentValkey, spec.Version, nil),
		Generation: owner.GetGeneration(),
		Replicas:   replicas,
	}
}

// validateSpec refuses what the operator will not act on. The CRD rejects most of it already; this
// catches a resource that reached the cluster some other way.
func validateSpec(spec valkeyv1alpha1.ValkeyCommonSpec) error {
	if err := valkey.ValidateVersion(spec.Version); err != nil {
		return fmt.Errorf("%w: %w", errInvalidSpec, err)
	}
	if err := valkey.ValidateOverrides(spec.Config); err != nil {
		return fmt.Errorf("%w: %w", errInvalidSpec, err)
	}
	// Without an operator peer the policy would lock the operator out of its own instance.
	if spec.NetworkPolicy.Enabled && spec.NetworkPolicy.Operator == nil {
		return fmt.Errorf("%w: spec.networkPolicy.operator is required when the policy is enabled", errInvalidSpec)
	}
	return nil
}

// renderMemberConfig produces the member configuration and the trigger that rolls the pods when it
// changes. The trigger is derived from the configuration rendered without the credentials and
// from the version of the Secret they came from, see changeTrigger.
//
// The version is the Secret's resourceVersion, so a metadata only write rolls the members too.
// Users read that on the spec.auth.secretRef field.
func renderMemberConfig(in instance, creds credentials) (string, string) {
	settings := memberSettings(in)
	shape := valkey.RenderShape(settings)

	settings.Password = creds.Password
	return valkey.Render(settings), changeTrigger(shape, creds.SecretName, creds.Version)
}

// memberSettings is the member configuration before any credential is added to it.
func memberSettings(in instance) valkey.Settings {
	return valkey.Settings{
		Topology:       in.Topology,
		TLS:            in.Spec.TLS.Enabled,
		TLSAuthClients: in.Spec.TLS.RequireClientCerts,
		// Only when there is a volume to write to. The append only file is how a member survives
		// a restart, and on an emptyDir it survives nothing: it would cost an fsync per write for
		// durability that disappears with the pod, and it would shadow a restored snapshot,
		// because a member with the AOF on loads that and not the dump.
		AppendOnly:      in.Spec.Persistence.Enabled && in.Spec.Persistence.AppendOnly,
		AppendFsync:     in.Spec.Persistence.AppendFsync,
		SnapshotRules:   in.Spec.Persistence.SnapshotRules,
		MaxMemory:       maxMemoryFromResources(in.Spec.Resources),
		MaxMemoryPolicy: in.Spec.MaxMemoryPolicy,
		Overrides:       in.Spec.Config,
	}
}

// reconcileConfigSecret applies the rendered member configuration.
func reconcileConfigSecret(
	ctx context.Context, c client.Client, scheme *runtime.Scheme, in instance, rendered string,
	conditions *[]metav1.Condition,
) error {
	secret := valkey.ConfigSecret(in.Name, in.Namespace, rendered, in.Labels)
	if err := apply(ctx, c, scheme, in.Owner, secret); err != nil {
		return err
	}
	setCondition(conditions, in.Generation, valkeyv1alpha1.ConditionConfigured,
		metav1.ConditionTrue, ReasonReconciled, "rendered configuration applied")
	return nil
}

// reconcileServices applies the Services a topology needs and removes the ones it no longer does.
func reconcileServices(
	ctx context.Context, c client.Client, scheme *runtime.Scheme, in instance,
) error {
	tls := in.Spec.TLS.Enabled

	objects := []client.Object{
		valkey.HeadlessService(in.Name, in.Namespace, in.Topology, tls, in.Labels),
		valkey.ClientService(in.Name, in.Namespace, in.Topology, tls, in.Labels),
	}

	// A read Service exists only outside cluster mode, where there is a replica role to select,
	// and only with replicas behind it. Without one it would be a connection refused waiting to
	// happen.
	wantRead := in.Topology != valkey.TopologyCluster && in.Replicas > 1
	if wantRead {
		objects = append(objects, valkey.ReadService(in.Name, in.Namespace, in.Topology, tls, in.Labels))
	}

	if in.Spec.Metrics.Enabled {
		objects = append(objects, valkey.MetricsService(in.Name, in.Namespace, in.Topology, in.Labels))
	}

	for _, object := range objects {
		if err := apply(ctx, c, scheme, in.Owner, object); err != nil {
			return err
		}
	}

	if !wantRead {
		if err := deleteIfExists(ctx, c, &corev1.Service{
			ObjectMeta: objectMeta(valkey.ReadServiceName(in.Name), in.Namespace, nil),
		}); err != nil {
			return err
		}
	}
	if !in.Spec.Metrics.Enabled {
		if err := deleteIfExists(ctx, c, &corev1.Service{
			ObjectMeta: objectMeta(valkey.MetricsServiceName(in.Name), in.Namespace, nil),
		}); err != nil {
			return err
		}
	}

	return reconcileNetworkPolicy(ctx, c, scheme, in)
}

// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;create;update;patch;delete

// reconcileNetworkPolicy applies the ingress policy when the spec asks for one and removes it when
// it does not. It runs with the Services because both decide who can reach a pod.
//
// Only a policy the instance controls is ever deleted or applied over. A policy somebody else wrote
// under the same name is theirs: removing it would open a boundary they put there, and applying
// over it would take their fields.
func reconcileNetworkPolicy(
	ctx context.Context, c client.Client, scheme *runtime.Scheme, in instance,
) error {
	name := valkey.NetworkPolicyName(in.Name)

	var existing networkingv1.NetworkPolicy
	err := c.Get(ctx, client.ObjectKey{Namespace: in.Namespace, Name: name}, &existing)
	found := err == nil
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("get NetworkPolicy %s/%s: %w", in.Namespace, name, err)
	}
	if found && !metav1.IsControlledBy(&existing, in.Owner) {
		if !in.Spec.NetworkPolicy.Enabled {
			return nil
		}
		return fmt.Errorf("%w: NetworkPolicy %s/%s exists and is not owned by this instance",
			errInvalidSpec, in.Namespace, name)
	}

	if !in.Spec.NetworkPolicy.Enabled {
		if !found {
			return nil
		}
		return deleteIfExists(ctx, c, &existing)
	}

	policy := valkey.NetworkPolicy(
		in.Name, in.Namespace, in.Topology, in.Spec.TLS.Enabled, in.Spec.Metrics.Enabled,
		in.Spec.NetworkPolicy, in.Labels,
	)
	return apply(ctx, c, scheme, in.Owner, policy)
}

// reconcileCertificate asks cert-manager for the serving certificate when an issuer is referenced.
func reconcileCertificate(
	ctx context.Context, c client.Client, scheme *runtime.Scheme, in instance,
	conditions *[]metav1.Condition,
) error {
	if !in.Spec.TLS.Enabled || in.Spec.TLS.IssuerRef == nil {
		return nil
	}

	cert, err := valkey.Certificate(in.Name, in.Namespace, in.Topology, in.Spec.TLS, in.Labels)
	if err != nil {
		return fmt.Errorf("%w: %w", errInvalidSpec, err)
	}

	if err := apply(ctx, c, scheme, in.Owner, cert); err != nil {
		if meta.IsNoMatchError(err) {
			// cert-manager is not installed. Reported rather than retried forever, because no
			// amount of reconciling installs it.
			setCondition(conditions, in.Generation, valkeyv1alpha1.ConditionTLSReady,
				metav1.ConditionFalse, ReasonCRDMissing,
				"spec.tls.issuerRef needs cert-manager, whose Certificate CRD is not installed")
			return nil
		}
		return err
	}

	setCondition(conditions, in.Generation, valkeyv1alpha1.ConditionTLSReady,
		metav1.ConditionTrue, ReasonReconciled, "certificate requested from cert-manager")
	return nil
}

// reconcileServiceMonitor wires the exporter into the Prometheus operator when asked to.
func reconcileServiceMonitor(
	ctx context.Context, c client.Client, scheme *runtime.Scheme, in instance,
	conditions *[]metav1.Condition,
) error {
	if !in.Spec.Metrics.Enabled || !in.Spec.Metrics.ServiceMonitor {
		return nil
	}

	monitor := valkey.ServiceMonitor(in.Name, in.Namespace, in.Labels)
	if err := apply(ctx, c, scheme, in.Owner, monitor); err != nil {
		if meta.IsNoMatchError(err) {
			setCondition(conditions, in.Generation, "MetricsReady",
				metav1.ConditionFalse, ReasonCRDMissing,
				"spec.metrics.serviceMonitor needs the Prometheus operator, whose ServiceMonitor CRD is not installed")
			return nil
		}
		return err
	}

	setCondition(conditions, in.Generation, "MetricsReady",
		metav1.ConditionTrue, ReasonReconciled, "service monitor applied")
	return nil
}

// reconcileMemberDisruptionBudget keeps a drain from taking more than one member at a time.
func reconcileMemberDisruptionBudget(
	ctx context.Context, c client.Client, scheme *runtime.Scheme, in instance,
) error {
	budget := valkey.DisruptionBudget(
		in.Replicas, in.Name, in.Topology, valkey.ComponentValkey, in.Labels,
	)
	if !in.Spec.Placement.PodDisruptionBudget || budget == nil {
		return deleteIfExists(ctx, c, &policyv1.PodDisruptionBudget{
			ObjectMeta: objectMeta(valkey.DisruptionBudgetName(in.Name), in.Namespace, nil),
		})
	}
	budget.Namespace = in.Namespace
	return apply(ctx, c, scheme, in.Owner, budget)
}

// backupSchedule is one snapshot schedule: a whole instance, or one shard of a cluster.
type backupSchedule struct {
	// SourceHost is the member the dump is taken from.
	SourceHost string
	// Shard is set in cluster mode, where one dump covers one shard's slots alone.
	Shard *int32
}

// reconcileBackup installs the snapshot schedules and the scripts they run.
//
// A source points at a replica where one exists, so a backup does not make the primary serve a
// full sync on top of its write load.
func reconcileBackup(
	ctx context.Context, c client.Client, scheme *runtime.Scheme, in instance,
	creds credentials, schedules []backupSchedule, conditions *[]metav1.Condition,
) error {
	// One ConfigMap carries both scripts, so it exists when either side of it is in use: a
	// member that restores mounts it as an init container, with or without a schedule writing
	// snapshots back.
	if in.Spec.Backup.Enabled || in.Spec.Restore != nil {
		scripts, err := valkey.ScriptsConfigMap(in.Name, in.Namespace, in.Labels)
		if err != nil {
			return err
		}
		if err := apply(ctx, c, scheme, in.Owner, scripts); err != nil {
			return err
		}
	} else if err := deleteIfExists(ctx, c, &corev1.ConfigMap{
		ObjectMeta: objectMeta(valkey.ScriptsConfigMapName(in.Name), in.Namespace, nil),
	}); err != nil {
		return err
	}

	if !in.Spec.Backup.Enabled {
		for _, name := range backupScheduleNames(in, schedules) {
			if err := deleteIfExists(ctx, c, &batchv1.CronJob{
				ObjectMeta: objectMeta(name, in.Namespace, nil),
			}); err != nil {
				return err
			}
		}
		return nil
	}

	request := in.Owner.GetAnnotations()[valkey.AnnotationSnapshot]

	for _, schedule := range schedules {
		options := valkey.BackupOptions{
			Instance:      in.Name,
			Namespace:     in.Namespace,
			Spec:          in.Spec.Backup,
			Version:       in.Spec.Version,
			Image:         in.Spec.Image,
			UploaderImage: in.Spec.Backup.UploaderImage,
			SourceHost:    schedule.SourceHost,
			// The dump speaks TLS when the instance does, so it needs the port that serves it.
			SourcePort: memberPort(in.Spec.TLS),
			Shard:      schedule.Shard,
			AuthSecret: creds.SecretName,
			AuthKey:    creds.Key,
			TLS:        in.Spec.TLS.Enabled,
			// The job mounts the same Secret the members do. Without it the --cacert the dump is
			// given points at a path that does not exist in its container.
			TLSSecret:          tlsSecretName(in),
			RequireClientCerts: in.Spec.TLS.RequireClientCerts,
			Labels:             in.Labels,
		}

		job, err := valkey.BackupCronJob(options)
		if err != nil {
			return fmt.Errorf("%w: %w", errInvalidSpec, err)
		}
		if err := apply(ctx, c, scheme, in.Owner, job); err != nil {
			return err
		}

		if request == "" {
			continue
		}
		if err := createSnapshotJob(ctx, c, scheme, in, options, request); err != nil {
			return err
		}
	}

	message := fmt.Sprintf("%d backup schedules applied", len(schedules))
	if request != "" {
		message += fmt.Sprintf(", snapshot %s requested", request)
	}
	setCondition(conditions, in.Generation, valkeyv1alpha1.ConditionBackupReady,
		metav1.ConditionTrue, ReasonReconciled, message)
	return nil
}

// createSnapshotJob runs one snapshot request, once.
//
// Created rather than applied, and a Job that already exists is left exactly as it is: a Job's
// pod template is immutable, and re-applying one that has already run would either be rejected or
// start the same snapshot again. The Job is the record that the request was served, which is why
// the request is part of its name.
func createSnapshotJob(
	ctx context.Context, c client.Client, scheme *runtime.Scheme, in instance,
	options valkey.BackupOptions, request string,
) error {
	job, err := valkey.SnapshotJob(options, request)
	if err != nil {
		return fmt.Errorf("%w: %w", errInvalidSpec, err)
	}
	if err := controllerutil.SetControllerReference(in.Owner, job, scheme); err != nil {
		return fmt.Errorf("own snapshot job %s: %w", job.Name, err)
	}

	if err := c.Create(ctx, job); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("create snapshot job %s: %w", job.Name, err)
	}
	return nil
}

// backupScheduleNames are the CronJobs a set of schedules owns, used to clean them up when
// backups are turned off.
func backupScheduleNames(in instance, schedules []backupSchedule) []string {
	if len(schedules) == 0 {
		return []string{valkey.BackupScheduleName(in.Name)}
	}

	names := make([]string, 0, len(schedules))
	for _, schedule := range schedules {
		if schedule.Shard != nil {
			names = append(names, valkey.ShardBackupScheduleName(in.Name, *schedule.Shard))
			continue
		}
		names = append(names, valkey.BackupScheduleName(in.Name))
	}
	return names
}

// wholeInstanceSchedule is the single schedule a standalone or sentinel instance needs.
func wholeInstanceSchedule(in instance) []backupSchedule {
	return []backupSchedule{{SourceHost: backupSource(in)}}
}

// rollUpgrade advances a rolling restart by one step and reports whether the members are all on
// the current revision.
//
// Called after the observation, because every decision it makes depends on what the members
// actually report: which one is primary, and whether the others hold a current copy.
func rollUpgrade(
	ctx context.Context,
	c client.Client,
	dial dialer,
	in instance,
	setName string,
	observed observation,
	creds credentials,
	conditions *[]metav1.Condition,
	failover failoverFunc,
) (bool, error) {
	if err := refuseDowngrade(in.Spec.Version, observed); err != nil {
		return false, err
	}

	if failover == nil {
		failover = memberFailover(
			dial, in.Namespace, valkey.HeadlessServiceName(in.Name),
			memberPort(in.Spec.TLS), creds,
		)
	}

	var set appsv1.StatefulSet
	key := client.ObjectKey{Namespace: in.Namespace, Name: setName}
	if err := c.Get(ctx, key, &set); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("get statefulset: %w", err)
	}

	var pods corev1.PodList
	if err := c.List(ctx, &pods,
		client.InNamespace(in.Namespace),
		client.MatchingLabels(set.Spec.Selector.MatchLabels),
	); err != nil {
		return false, fmt.Errorf("list member pods: %w", err)
	}

	step := planUpgrade(&set, pods.Items, observed, in.Spec.UpgradeStrategy)

	if step.Done() {
		setCondition(conditions, in.Generation, valkeyv1alpha1.ConditionUpgradeComplete,
			metav1.ConditionTrue, ReasonReconciled, "every member runs the current revision")
		return true, nil
	}

	message := fmt.Sprintf("%d members on the previous revision", step.Outstanding)
	if step.Blocked != "" {
		message = fmt.Sprintf("%s: %s", message, step.Blocked)
	}
	setCondition(conditions, in.Generation, valkeyv1alpha1.ConditionUpgradeComplete,
		metav1.ConditionFalse, ReasonUpgrading, message)

	if err := advanceUpgrade(ctx, c, in.Namespace, failover, step); err != nil {
		return false, err
	}

	return false, nil
}

// alignReplicas points every member that is not the primary at it.
//
// A replica that already follows the right primary is left alone: issuing REPLICAOF again would
// restart the sync and throw away a warm replica for nothing.
//
// Shared by the standalone and the sentinel reconciler, which need it for different reasons. A
// standalone instance owns its topology and aligns on every pass. A sentinel instance only needs
// it once, to form the topology sentinel then watches over, and must not be aligned afterwards:
// overriding a failover sentinel performed would fight the component that is meant to own it.
func alignReplicas(
	ctx context.Context,
	dial dialer,
	in instance,
	observed observation,
	creds credentials,
	primary string,
) error {
	dial = dialerOrDefault(dial)

	headless := valkey.HeadlessServiceName(in.Name)
	primaryHost := valkey.PodFQDN(primary, headless, in.Namespace)
	// Two ports, deliberately: the operator issues its commands over the first and the replica
	// reaches its primary over the second, which with TLS on is the TLS port because the
	// replication link is TLS either way.
	port := memberPort(in.Spec.TLS)
	followPort := memberPort(in.Spec.TLS)

	for _, member := range observed.Members {
		if member.Name == primary {
			continue
		}

		conn, err := dial(dialOptions{
			Host:     valkey.PodFQDN(member.Name, headless, in.Namespace),
			Port:     port,
			Password: creds.Password,
			TLS:      creds.TLS,
		})
		if err != nil {
			return fmt.Errorf("%w: align %s: %w", errUnreachable, member.Name, err)
		}

		state, err := conn.Replication(ctx)
		if err != nil {
			conn.Close()
			return fmt.Errorf("read replication of %s: %w", member.Name, err)
		}

		if state.Role == valkey.RoleReplica && state.PrimaryHost == primaryHost {
			conn.Close()
			continue
		}

		err = conn.FollowPrimary(ctx, primaryHost, followPort)
		conn.Close()
		if err != nil {
			return fmt.Errorf("point %s at %s: %w", member.Name, primary, err)
		}
	}

	return nil
}

// reportBackupRun reads the last run off the CronJob so the status says whether backups actually
// work, rather than only that a schedule exists.
func reportBackupRun(ctx context.Context, c client.Client, in instance) (*valkeyv1alpha1.BackupStatus, error) {
	if !in.Spec.Backup.Enabled {
		return nil, nil
	}

	job := backupPlaceholder(in)
	if err := c.Get(ctx, client.ObjectKeyFromObject(job), job); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("get backup schedule: %w", err)
	}

	status := &valkeyv1alpha1.BackupStatus{}
	if job.Status.LastSuccessfulTime != nil {
		status.LastSuccessTime = job.Status.LastSuccessfulTime
	}
	return status, nil
}
