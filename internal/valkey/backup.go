// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package valkey

import (
	"embed"
	"fmt"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	valkeyv1alpha1 "github.com/ostendorf-cloud/valkey-operator/api/v1alpha1"
)

// The job scripts are files in the repository rather than shell strings in a container spec, so
// shellcheck and shfmt see them and a reviewer reads them as code.
//
//go:embed scripts/backup-upload.sh scripts/restore.sh
var scripts embed.FS

// DefaultUploaderImage provides the aws CLI the backup and restore jobs call. Any S3 compatible
// endpoint works through its --endpoint-url flag. The digest is the multi platform manifest list
// for linux/amd64 and linux/arm64, and Renovate keeps it current the way it does the exporter.
const DefaultUploaderImage = "docker.io/amazon/aws-cli:2.38.1@sha256:733d5be1015825e4038c6016f3fa9954868ddee1f611b73be795a9cc2e706bfd"

// Script names inside the mounted ConfigMap.
const (
	scriptUpload  = "backup-upload.sh"
	scriptRestore = "restore.sh"
	scriptDir     = "/scripts"
	backupDir     = "/backup"
	volumeScripts = "scripts"
	volumeBackup  = "backup"
)

// dumpTLSScript starts valkey-cli with the CA from the TLS Secret when the Secret has one. The
// arguments follow as "$@", after the name the shell takes as $0.
const dumpTLSScript = `if [ -s ` + TLSDir + `/ca.crt ]; then
  set -- "$@" --cacert ` + TLSDir + `/ca.crt
fi
exec valkey-cli "$@"`

// Keys the credentials Secret has to carry. These are the aws CLI's own variable names, so a
// Secret that already works with the CLI works here unchanged.
const (
	accessKeyIDKey     = "accessKeyId"
	secretAccessKeyKey = "secretAccessKey"
)

// UploaderImage resolves the image the backup and restore jobs run.
func UploaderImage(override string) string {
	if override != "" {
		return override
	}
	return DefaultUploaderImage
}

// ScriptsConfigMap holds the job scripts. A ConfigMap and not a Secret: the scripts carry no
// credential, those arrive as environment variables from the referenced Secret.
func ScriptsConfigMap(instance, namespace string, labels map[string]string) (*corev1.ConfigMap, error) {
	upload, err := scripts.ReadFile("scripts/" + scriptUpload)
	if err != nil {
		return nil, fmt.Errorf("read embedded %s: %w", scriptUpload, err)
	}
	restore, err := scripts.ReadFile("scripts/" + scriptRestore)
	if err != nil {
		return nil, fmt.Errorf("read embedded %s: %w", scriptRestore, err)
	}

	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      ScriptsConfigMapName(instance),
			Namespace: namespace,
			Labels:    labels,
		},
		Data: map[string]string{
			scriptUpload:  string(upload),
			scriptRestore: string(restore),
		},
	}, nil
}

// ScriptsConfigMapName is the ConfigMap holding the job scripts.
func ScriptsConfigMapName(instance string) string { return instance + "-scripts" }

// BackupOptions is what the backup CronJob needs.
type BackupOptions struct {
	Instance  string
	Namespace string

	// Spec is the backup configuration.
	Spec valkeyv1alpha1.BackupSpec

	// Version and Image select the Valkey image the dump step runs, so valkey-cli matches the
	// server it dumps.
	Version string
	Image   string
	// UploaderImage overrides the aws CLI image.
	UploaderImage string

	// SourceHost is the member the dump is taken from. The reconciler points this at a replica
	// where one exists, so a backup does not make the primary serve a full sync on top of its
	// write load.
	SourceHost string
	SourcePort int

	// Shard is set in cluster mode, where one snapshot would only ever hold one shard's share of
	// the keyspace. Each shard gets its own schedule and its own key prefix, so the snapshots do
	// not overwrite each other and a restore can tell them apart.
	Shard *int32

	// AuthSecret and AuthKey carry the Valkey password. Passed through VALKEYCLI_AUTH rather
	// than an argument, so it never appears in the process list of the node.
	AuthSecret string
	AuthKey    string

	// TLS makes valkey-cli speak TLS to the member, TLSSecret is the Secret holding the material
	// it needs for that, and RequireClientCerts says whether the member also wants a certificate
	// from the dump. Without the mount the --cacert the dump is given points at nothing.
	TLS                bool
	TLSSecret          string
	RequireClientCerts bool

	Labels map[string]string
}

// BackupCronJob builds the CronJob writing snapshots to object storage.
//
// The dump is taken with "valkey-cli --rdb", which asks the member for a fresh snapshot over the
// network. That matters in Kubernetes: a job pod cannot read the member's volume, because a
// ReadWriteOnce claim is mounted by the member's node alone.
func BackupCronJob(o BackupOptions) (*batchv1.CronJob, error) {
	spec, err := o.jobSpec()
	if err != nil {
		return nil, err
	}

	return &batchv1.CronJob{
		ObjectMeta: metav1.ObjectMeta{
			Name:      o.scheduleName(),
			Namespace: o.Namespace,
			Labels:    o.Labels,
		},
		Spec: batchv1.CronJobSpec{
			Schedule: o.Spec.Schedule,
			// Two overlapping runs would dump the same member twice and race over the
			// retention pruning.
			ConcurrencyPolicy:          batchv1.ForbidConcurrent,
			SuccessfulJobsHistoryLimit: ptr.To(int32(3)),
			FailedJobsHistoryLimit:     ptr.To(int32(3)),
			JobTemplate: batchv1.JobTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: o.Labels},
				Spec:       spec,
			},
		},
	}, nil
}

// SnapshotJob builds a one off snapshot, doing exactly what the schedule does.
//
// It prunes to the same retention as the schedule, because both write into one history: a snapshot
// taken by hand that kept everything would make the retention setting a lie.
func SnapshotJob(o BackupOptions, request string) (*batchv1.Job, error) {
	if !ValidSnapshotRequest(request) {
		return nil, fmt.Errorf(
			"snapshot request %q for %s: at most %d characters, lower case letters, digits and dashes",
			request, o.Instance, MaxSnapshotRequest)
	}

	spec, err := o.jobSpec()
	if err != nil {
		return nil, err
	}

	// Named after the request instead of after the time it ran. Someone who asks for a snapshot
	// before a risky change needs to be able to name it in a restore afterwards, and a timestamp
	// written by the job means looking it up in the bucket first.
	containers := spec.Template.Spec.Containers
	for i := range containers {
		if containers[i].Name != "upload" {
			continue
		}
		containers[i].Env = append(containers[i].Env, corev1.EnvVar{
			Name:  "SNAPSHOT",
			Value: SnapshotKey(request),
		})
	}

	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      o.snapshotName(request),
			Namespace: o.Namespace,
			Labels:    o.Labels,
		},
		Spec: spec,
	}, nil
}

// SnapshotKey is the object a snapshot request writes, relative to the prefix. It is what goes
// into spec.restore.snapshotKey to restore from that request.
func SnapshotKey(request string) string { return "snapshot-" + request + ".rdb" }

// jobSpec is the work of one snapshot, shared by the schedule and a request.
func (o BackupOptions) jobSpec() (batchv1.JobSpec, error) {
	if o.Spec.S3 == nil {
		return batchv1.JobSpec{}, fmt.Errorf("backup for %s: s3 is not configured", o.Instance)
	}

	retain := o.Spec.Retain
	if retain < 1 {
		retain = 1
	}

	return batchv1.JobSpec{
		BackoffLimit: ptr.To(int32(2)),
		Template: corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{
				Labels: ObjectLabels(o.Instance, TopologyStandalone, ComponentBackup, "", o.Labels),
			},
			Spec: corev1.PodSpec{
				RestartPolicy:   corev1.RestartPolicyOnFailure,
				SecurityContext: podSecurityContext(),
				Volumes:         o.jobVolumes(),
				InitContainers:  []corev1.Container{o.dumpContainer()},
				Containers:      []corev1.Container{o.uploadContainer(retain)},
			},
		},
	}, nil
}

// scheduleName is the CronJob name, per shard in cluster mode.
func (o BackupOptions) scheduleName() string {
	if o.Shard != nil {
		return ShardBackupScheduleName(o.Instance, *o.Shard)
	}
	return BackupScheduleName(o.Instance)
}

// snapshotName is the Job name of one request, per shard in cluster mode.
func (o BackupOptions) snapshotName(request string) string {
	if o.Shard != nil {
		return ShardSnapshotJobName(o.Instance, *o.Shard, request)
	}
	return SnapshotJobName(o.Instance, request)
}

// keyPrefix is where this schedule's snapshots land. A shard gets its own subprefix, otherwise
// three schedules writing timestamped keys into one prefix would look like one history and a
// restore would pick a snapshot of the wrong third of the keyspace.
func (o BackupOptions) keyPrefix() string {
	prefix := o.Spec.S3.Prefix
	if o.Shard == nil {
		return prefix
	}

	shard := fmt.Sprintf("shard-%d", *o.Shard)
	if prefix == "" {
		return shard
	}
	return strings.TrimSuffix(prefix, "/") + "/" + shard
}

func (o BackupOptions) dumpContainer() corev1.Container {
	port := o.SourcePort
	if port == 0 {
		port = PortClient
		if o.TLS {
			port = PortClientTLS
		}
	}

	// The address goes on the command line. valkey-cli takes the password from the environment,
	// but nothing else: VALKEYCLI_HOST is not a variable it reads, and a dump that relied on it
	// connected to 127.0.0.1 inside the job pod, where nothing is listening.
	args := []string{
		"-h", o.SourceHost,
		"-p", fmt.Sprint(port),
		"--rdb", backupDir + "/dump.rdb",
		"--no-auth-warning",
	}
	command := []string{"valkey-cli"}
	if o.TLS {
		args = append(args, "--tls")
		// A Secret from a public CA carries no ca.crt. The builder has no client to look, so the
		// container checks at start: with the file it pins that CA, without it valkey-cli
		// verifies against the system store. libvalkey (src/tls.c) calls
		// SSL_CTX_set_default_verify_paths when neither a CA file nor a CA directory is set.
		command = []string{"sh", "-c", dumpTLSScript, "valkey-cli"}
		if o.RequireClientCerts {
			args = append(args, "--cert", TLSDir+"/tls.crt", "--key", TLSDir+"/tls.key")
		}
	}

	var env []corev1.EnvVar
	if o.AuthSecret != "" {
		// valkey-cli reads the password from this variable, so it stays out of the argument
		// list and out of the node's process table.
		env = append(env, corev1.EnvVar{
			Name: "VALKEYCLI_AUTH",
			ValueFrom: &corev1.EnvVarSource{
				SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: o.AuthSecret},
					Key:                  o.AuthKey,
				},
			},
		})
	}

	return corev1.Container{
		Name:            "dump",
		Image:           Image(o.Version, o.Image),
		ImagePullPolicy: corev1.PullIfNotPresent,
		Command:         command,
		Args:            args,
		Env:             env,
		VolumeMounts:    o.dumpMounts(),
		SecurityContext: containerSecurityContext(),
	}
}

// jobVolumes are what a backup job carries: the dump on its way out, the scripts, and the
// certificate material when the member serves TLS.
func (o BackupOptions) jobVolumes() []corev1.Volume {
	volumes := []corev1.Volume{
		{
			Name:         volumeBackup,
			VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
		},
		{
			Name: volumeScripts,
			VolumeSource: corev1.VolumeSource{
				ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{
						Name: ScriptsConfigMapName(o.Instance),
					},
					DefaultMode: ptr.To(int32(0o555)),
				},
			},
		},
	}

	if o.TLS {
		volumes = append(volumes, corev1.Volume{
			Name: volumeTLS,
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					SecretName:  o.TLSSecret,
					DefaultMode: ptr.To(int32(0o400)),
				},
			},
		})
	}

	return volumes
}

// dumpMounts are the volumes the dump writes to and reads from. The certificate material is one of
// them whenever the member serves TLS, because the --cacert above is a path and not a copy.
func (o BackupOptions) dumpMounts() []corev1.VolumeMount {
	mounts := []corev1.VolumeMount{{Name: volumeBackup, MountPath: backupDir}}
	if o.TLS {
		mounts = append(mounts, corev1.VolumeMount{
			Name: volumeTLS, MountPath: TLSDir, ReadOnly: true,
		})
	}
	return mounts
}

func (o BackupOptions) uploadContainer(retain int32) corev1.Container {
	s3 := o.Spec.S3

	env := []corev1.EnvVar{
		{Name: "DUMP_PATH", Value: backupDir + "/dump.rdb"},
		{Name: "BUCKET", Value: s3.Bucket},
		{Name: "PREFIX", Value: o.keyPrefix()},
		{Name: "ENDPOINT", Value: s3.Endpoint},
		{Name: "RETAIN", Value: fmt.Sprint(retain)},
		{Name: "AWS_ACCESS_KEY_ID", ValueFrom: secretRef(s3.CredentialsSecretRef.Name, accessKeyIDKey)},
		{Name: "AWS_SECRET_ACCESS_KEY", ValueFrom: secretRef(s3.CredentialsSecretRef.Name, secretAccessKeyKey)},
	}
	if s3.Region != "" {
		env = append(env, corev1.EnvVar{Name: "AWS_REGION", Value: s3.Region})
	}

	return corev1.Container{
		Name:            "upload",
		Image:           UploaderImage(o.UploaderImage),
		ImagePullPolicy: corev1.PullIfNotPresent,
		// The aws image has the CLI as its entrypoint, so the shell is named explicitly.
		Command: []string{"sh", scriptDir + "/" + scriptUpload},
		Env:     env,
		VolumeMounts: []corev1.VolumeMount{
			{Name: volumeBackup, MountPath: backupDir, ReadOnly: true},
			{Name: volumeScripts, MountPath: scriptDir, ReadOnly: true},
		},
		SecurityContext: containerSecurityContext(),
	}
}

// RestoreInitContainer seeds an empty data directory from a snapshot. It is a no-op once the
// directory holds anything, so a restart never discards live data.
func RestoreInitContainer(
	instance string, spec valkeyv1alpha1.RestoreSpec, uploaderImage string, appendOnly bool,
) corev1.Container {
	env := []corev1.EnvVar{
		{Name: "DATA_DIR", Value: DataDir},
		// The layout the snapshot has to arrive in: a member with the append only file on reads
		// that and never the dump.
		{Name: "APPENDONLY", Value: boolWord(appendOnly, "yes", "no")},
		// Which member this is. Only the first one restores, the rest replicate from it.
		{
			Name: "POD_NAME",
			ValueFrom: &corev1.EnvVarSource{
				FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"},
			},
		},
		{Name: "BUCKET", Value: spec.S3.Bucket},
		{Name: "PREFIX", Value: spec.S3.Prefix},
		{Name: "ENDPOINT", Value: spec.S3.Endpoint},
		{Name: "SNAPSHOT", Value: spec.SnapshotKey},
		{Name: "AWS_ACCESS_KEY_ID", ValueFrom: secretRef(spec.S3.CredentialsSecretRef.Name, accessKeyIDKey)},
		{Name: "AWS_SECRET_ACCESS_KEY", ValueFrom: secretRef(spec.S3.CredentialsSecretRef.Name, secretAccessKeyKey)},
	}
	if spec.S3.Region != "" {
		env = append(env, corev1.EnvVar{Name: "AWS_REGION", Value: spec.S3.Region})
	}

	return corev1.Container{
		Name:            "restore",
		Image:           UploaderImage(uploaderImage),
		ImagePullPolicy: corev1.PullIfNotPresent,
		Command:         []string{"sh", scriptDir + "/" + scriptRestore},
		Env:             env,
		VolumeMounts: []corev1.VolumeMount{
			{Name: volumeData, MountPath: DataDir},
			{Name: volumeScripts, MountPath: scriptDir, ReadOnly: true},
		},
		SecurityContext: containerSecurityContext(),
	}
}

func secretRef(name, key string) *corev1.EnvVarSource {
	return &corev1.EnvVarSource{
		SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: name},
			Key:                  key,
		},
	}
}
