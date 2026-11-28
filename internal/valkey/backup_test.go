// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package valkey

import (
	"reflect"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"

	valkeyv1alpha1 "github.com/ostendorf-cloud/valkey-operator/api/v1alpha1"
)

func backupOptions() BackupOptions {
	return BackupOptions{
		Instance:   "cache",
		Namespace:  "data",
		Version:    "9.1",
		SourceHost: "cache-1.cache-headless.data.svc.cluster.local",
		AuthSecret: "cache-auth",
		AuthKey:    "password",
		Spec: valkeyv1alpha1.BackupSpec{
			Enabled:  true,
			Schedule: "0 2 * * *",
			Retain:   7,
			S3: &valkeyv1alpha1.S3Spec{
				Bucket:               "backups",
				Prefix:               "valkey/cache",
				Region:               "eu-central-1",
				CredentialsSecretRef: corev1.LocalObjectReference{Name: "s3-creds"},
			},
		},
	}
}

func jobContainer(job *batchv1.CronJob, name string) *corev1.Container {
	return jobSpecContainer(&job.Spec.JobTemplate.Spec, name)
}

func jobSpecContainer(spec *batchv1.JobSpec, name string) *corev1.Container {
	pod := spec.Template.Spec
	for i := range pod.Containers {
		if pod.Containers[i].Name == name {
			return &pod.Containers[i]
		}
	}
	for i := range pod.InitContainers {
		if pod.InitContainers[i].Name == name {
			return &pod.InitContainers[i]
		}
	}
	return nil
}

// argValue is the value that follows a flag in a container's arguments.
func argValue(c *corev1.Container, flag string) string {
	for i, arg := range c.Args {
		if arg == flag && i+1 < len(c.Args) {
			return c.Args[i+1]
		}
	}
	return ""
}

func envValue(c *corev1.Container, name string) string {
	for _, env := range c.Env {
		if env.Name == name {
			return env.Value
		}
	}
	return ""
}

func envSource(c *corev1.Container, name string) *corev1.EnvVarSource {
	for _, env := range c.Env {
		if env.Name == name {
			return env.ValueFrom
		}
	}
	return nil
}

func TestBackupCronJobRequiresS3(t *testing.T) {
	opts := backupOptions()
	opts.Spec.S3 = nil

	if _, err := BackupCronJob(opts); err == nil {
		t.Error("expected an error when no destination is configured")
	}
}

func TestBackupCronJobForbidsOverlap(t *testing.T) {
	// Two runs at once would dump the same member twice and race over the retention pruning.
	job, err := BackupCronJob(backupOptions())
	if err != nil {
		t.Fatalf("BackupCronJob() unexpected error: %v", err)
	}
	if job.Spec.ConcurrencyPolicy != batchv1.ForbidConcurrent {
		t.Errorf("ConcurrencyPolicy = %q, want %q", job.Spec.ConcurrencyPolicy, batchv1.ForbidConcurrent)
	}
	if job.Spec.Schedule != "0 2 * * *" {
		t.Errorf("Schedule = %q, want the configured one", job.Spec.Schedule)
	}
}

func TestBackupDumpPullsOverTheNetwork(t *testing.T) {
	// A job pod cannot read the member's volume: a ReadWriteOnce claim is mounted by the
	// member's node alone. valkey-cli --rdb asks the server for a fresh snapshot instead.
	job, err := BackupCronJob(backupOptions())
	if err != nil {
		t.Fatalf("BackupCronJob() unexpected error: %v", err)
	}

	dump := jobContainer(job, "dump")
	if dump == nil {
		t.Fatal("no dump container")
	}
	if len(dump.Command) != 1 || dump.Command[0] != "valkey-cli" {
		t.Errorf("command = %v, want valkey-cli", dump.Command)
	}
	args := strings.Join(dump.Args, " ")
	if !strings.Contains(args, "--rdb") {
		t.Errorf("args = %v, want --rdb", dump.Args)
	}

	// On the command line and not in the environment: valkey-cli reads the password from a
	// variable but not the address, so a dump configured through the environment connects to
	// localhost inside the job pod, where nothing answers.
	if got := argValue(dump, "-h"); got != backupOptions().SourceHost {
		t.Errorf("-h = %q, want the source host on the command line", got)
	}
	if got := argValue(dump, "-p"); got != "6379" {
		t.Errorf("-p = %q, want the client port", got)
	}

	for _, mount := range dump.VolumeMounts {
		if mount.MountPath == DataDir {
			t.Error("the backup job must not expect the member's data volume")
		}
	}
}

func TestBackupPasswordNeverReachesTheArgumentList(t *testing.T) {
	// An argument is visible in the node's process table, so the password goes through the
	// environment variable valkey-cli reads.
	job, err := BackupCronJob(backupOptions())
	if err != nil {
		t.Fatalf("BackupCronJob() unexpected error: %v", err)
	}

	dump := jobContainer(job, "dump")
	for _, arg := range append(dump.Command, dump.Args...) {
		for _, forbidden := range []string{"-a", "--pass", "password"} {
			if arg == forbidden {
				t.Errorf("argument %q would put the credential on the command line", arg)
			}
		}
	}

	source := envSource(dump, "VALKEYCLI_AUTH")
	if source == nil || source.SecretKeyRef == nil {
		t.Fatal("VALKEYCLI_AUTH must come from the secret")
	}
	if source.SecretKeyRef.Name != "cache-auth" || source.SecretKeyRef.Key != "password" {
		t.Errorf("secret ref = %+v, want cache-auth/password", source.SecretKeyRef)
	}
}

func TestBackupDumpWithoutAuth(t *testing.T) {
	opts := backupOptions()
	opts.AuthSecret = ""

	job, err := BackupCronJob(opts)
	if err != nil {
		t.Fatalf("BackupCronJob() unexpected error: %v", err)
	}
	if envSource(jobContainer(job, "dump"), "VALKEYCLI_AUTH") != nil {
		t.Error("no auth secret means no auth variable")
	}
}

func TestBackupDumpTLS(t *testing.T) {
	opts := backupOptions()
	opts.TLS = true
	opts.TLSSecret = "cache-tls"

	job, err := BackupCronJob(opts)
	if err != nil {
		t.Fatalf("BackupCronJob() unexpected error: %v", err)
	}

	dump := jobContainer(job, "dump")
	args := strings.Join(dump.Args, " ")
	if !strings.Contains(args, "--tls") {
		t.Errorf("args = %v, want --tls", dump.Args)
	}
	if got := argValue(dump, "-p"); got != "6380" {
		t.Errorf("-p = %q, want the tls port", got)
	}

	// The --cacert above is a path, so the material has to be mounted. Without this the dump
	// fails on a file that is not there, and a backup of a tls instance never ran.
	var mountsTLS bool
	for _, mount := range dump.VolumeMounts {
		if mount.MountPath == TLSDir {
			mountsTLS = true
		}
	}
	if !mountsTLS {
		t.Error("the dump passes --cacert but mounts no certificate material")
	}

	var hasVolume bool
	for _, volume := range job.Spec.JobTemplate.Spec.Template.Spec.Volumes {
		if volume.Secret != nil && volume.Secret.SecretName == opts.TLSSecret {
			hasVolume = true
		}
	}
	if !hasVolume {
		t.Errorf("the job carries no volume for %q", opts.TLSSecret)
	}

	t.Run("and presents a certificate where the member demands one", func(t *testing.T) {
		opts := opts
		opts.RequireClientCerts = true

		job, err := BackupCronJob(opts)
		if err != nil {
			t.Fatalf("BackupCronJob() unexpected error: %v", err)
		}

		dump := jobContainer(job, "dump")
		if got := argValue(dump, "--cert"); got != TLSDir+"/tls.crt" {
			t.Errorf("--cert = %q, want the issued certificate", got)
		}
		if got := argValue(dump, "--key"); got != TLSDir+"/tls.key" {
			t.Errorf("--key = %q, want its key", got)
		}
	})
}

func TestBackupUploadEnvironment(t *testing.T) {
	job, err := BackupCronJob(backupOptions())
	if err != nil {
		t.Fatalf("BackupCronJob() unexpected error: %v", err)
	}

	upload := jobContainer(job, "upload")
	if upload == nil {
		t.Fatal("no upload container")
	}
	if upload.Image != DefaultUploaderImage {
		t.Errorf("image = %q, want %q", upload.Image, DefaultUploaderImage)
	}

	want := map[string]string{
		"BUCKET":     "backups",
		"PREFIX":     "valkey/cache",
		"RETAIN":     "7",
		"AWS_REGION": "eu-central-1",
	}
	for key, value := range want {
		if got := envValue(upload, key); got != value {
			t.Errorf("%s = %q, want %q", key, got, value)
		}
	}

	for _, key := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY"} {
		source := envSource(upload, key)
		if source == nil || source.SecretKeyRef == nil {
			t.Errorf("%s must come from the credentials secret", key)
			continue
		}
		if source.SecretKeyRef.Name != "s3-creds" {
			t.Errorf("%s secret = %q, want s3-creds", key, source.SecretKeyRef.Name)
		}
	}
}

func TestBackupRetainIsAtLeastOne(t *testing.T) {
	// Retaining zero would delete the snapshot that was just uploaded.
	opts := backupOptions()
	opts.Spec.Retain = 0

	job, err := BackupCronJob(opts)
	if err != nil {
		t.Fatalf("BackupCronJob() unexpected error: %v", err)
	}
	if got := envValue(jobContainer(job, "upload"), "RETAIN"); got != "1" {
		t.Errorf("RETAIN = %q, want 1", got)
	}
}

func TestBackupUploadReadsTheDumpReadOnly(t *testing.T) {
	job, err := BackupCronJob(backupOptions())
	if err != nil {
		t.Fatalf("BackupCronJob() unexpected error: %v", err)
	}

	upload := jobContainer(job, "upload")
	for _, mount := range upload.VolumeMounts {
		if mount.MountPath == backupDir && !mount.ReadOnly {
			t.Error("the uploader only reads the dump")
		}
	}
}

func TestScriptsConfigMapCarriesBothScripts(t *testing.T) {
	cm, err := ScriptsConfigMap("cache", "data", nil)
	if err != nil {
		t.Fatalf("ScriptsConfigMap() unexpected error: %v", err)
	}

	for _, name := range []string{scriptUpload, scriptRestore} {
		body, ok := cm.Data[name]
		if !ok {
			t.Errorf("%s is missing", name)
			continue
		}
		if !strings.HasPrefix(body, "#!/bin/sh") {
			t.Errorf("%s does not look like a shell script", name)
		}
		if !strings.Contains(body, "set -eu") {
			t.Errorf("%s does not fail on an error", name)
		}
	}
}

func TestRestoreInitContainerNeverOverwritesLiveData(t *testing.T) {
	// The guard lives in the script, so this asserts the script the container runs actually
	// carries it.
	cm, err := ScriptsConfigMap("cache", "data", nil)
	if err != nil {
		t.Fatalf("ScriptsConfigMap() unexpected error: %v", err)
	}
	body := cm.Data[scriptRestore]

	if !strings.Contains(body, "leaving it alone") {
		t.Error("the restore script has no guard against a populated data directory")
	}
	if !strings.Contains(body, ".partial") {
		t.Error("the restore script does not download to a temporary name, so an interrupted run could leave a truncated rdb")
	}
	// The manifest is what makes Valkey read a restored base file. Without it an instance with
	// the append only file on starts empty and says nothing.
	if !strings.Contains(body, "appendonly.aof.manifest") {
		t.Error("the restore script writes no append only manifest, so an aof member would ignore the snapshot")
	}
	// Seeding every member leaves a set where each one holds data and claims the primary role,
	// which is a split the operator will not resolve on its own.
	if !strings.Contains(body, "not the first member") {
		t.Error("the restore script seeds every member, not only the first")
	}
}

func TestRestoreInitContainer(t *testing.T) {
	spec := valkeyv1alpha1.RestoreSpec{
		SnapshotKey: "20261019T020000Z.rdb",
		S3: valkeyv1alpha1.S3Spec{
			Bucket:               "backups",
			Prefix:               "valkey/cache",
			CredentialsSecretRef: corev1.LocalObjectReference{Name: "s3-creds"},
		},
	}

	c := RestoreInitContainer("cache", spec, "", false)

	if envValue(&c, "SNAPSHOT") != "20261019T020000Z.rdb" {
		t.Errorf("SNAPSHOT = %q", envValue(&c, "SNAPSHOT"))
	}
	if envValue(&c, "DATA_DIR") != DataDir {
		t.Errorf("DATA_DIR = %q, want %q", envValue(&c, "DATA_DIR"), DataDir)
	}
	if got := envValue(&c, "APPENDONLY"); got != "no" {
		t.Errorf("APPENDONLY = %q, want no", got)
	}

	// With the append only file on, Valkey loads that directory and ignores the dump, so the
	// snapshot has to be placed as its base file instead.
	aof := RestoreInitContainer("cache", spec, "", true)
	if got := envValue(&aof, "APPENDONLY"); got != "yes" {
		t.Errorf("APPENDONLY = %q, want yes", got)
	}

	// It has to write into the data volume, otherwise the member starts empty anyway.
	var writesData bool
	for _, mount := range c.VolumeMounts {
		if mount.MountPath == DataDir && !mount.ReadOnly {
			writesData = true
		}
	}
	if !writesData {
		t.Error("the restore container needs the data volume writable")
	}
}

func TestShardBackupGetsItsOwnScheduleAndPrefix(t *testing.T) {
	// A single dump holds the slots of whichever node it reached and nothing else. Three
	// schedules writing timestamped keys into one prefix would look like one history, and a
	// restore would pick a snapshot of the wrong third of the keyspace.
	shard := int32(2)
	opts := backupOptions()
	opts.Shard = &shard

	job, err := BackupCronJob(opts)
	if err != nil {
		t.Fatalf("BackupCronJob() unexpected error: %v", err)
	}

	if job.Name != ShardBackupScheduleName("cache", 2) {
		t.Errorf("Name = %q, want %q", job.Name, ShardBackupScheduleName("cache", 2))
	}
	if job.Name == BackupScheduleName("cache") {
		t.Error("a shard schedule must not take the whole instance's name")
	}

	if got := envValue(jobContainer(job, "upload"), "PREFIX"); got != "valkey/cache/shard-2" {
		t.Errorf("PREFIX = %q, want the shard subprefix", got)
	}
}

func TestShardBackupPrefixWithoutABasePrefix(t *testing.T) {
	shard := int32(0)
	opts := backupOptions()
	opts.Shard = &shard
	opts.Spec.S3.Prefix = ""

	job, err := BackupCronJob(opts)
	if err != nil {
		t.Fatalf("BackupCronJob() unexpected error: %v", err)
	}

	if got := envValue(jobContainer(job, "upload"), "PREFIX"); got != "shard-0" {
		t.Errorf("PREFIX = %q, want shard-0 without a leading slash", got)
	}
}

func TestShardBackupPrefixesDoNotCollide(t *testing.T) {
	seen := map[string]struct{}{}
	for i := range int32(4) {
		shard := i
		opts := backupOptions()
		opts.Shard = &shard

		job, err := BackupCronJob(opts)
		if err != nil {
			t.Fatalf("BackupCronJob() unexpected error: %v", err)
		}

		prefix := envValue(jobContainer(job, "upload"), "PREFIX")
		if _, clash := seen[prefix]; clash {
			t.Fatalf("shard %d reuses prefix %q", i, prefix)
		}
		seen[prefix] = struct{}{}

		if job.Name != ShardBackupScheduleName("cache", i) {
			t.Errorf("shard %d name = %q", i, job.Name)
		}
	}
}

func TestWholeInstanceBackupKeepsThePlainPrefix(t *testing.T) {
	job, err := BackupCronJob(backupOptions())
	if err != nil {
		t.Fatalf("BackupCronJob() unexpected error: %v", err)
	}

	if got := envValue(jobContainer(job, "upload"), "PREFIX"); got != "valkey/cache" {
		t.Errorf("PREFIX = %q, want the prefix unchanged", got)
	}
	if job.Name != BackupScheduleName("cache") {
		t.Errorf("Name = %q, want %q", job.Name, BackupScheduleName("cache"))
	}
}

func TestSnapshotJobDoesTheSameWorkAsTheSchedule(t *testing.T) {
	// Two code paths producing two different snapshots would make a restore depend on which one
	// happened to write it.
	scheduled, err := BackupCronJob(backupOptions())
	if err != nil {
		t.Fatalf("BackupCronJob() unexpected error: %v", err)
	}

	const request = "1792483200"
	snapshot, err := SnapshotJob(backupOptions(), request)
	if err != nil {
		t.Fatalf("SnapshotJob() unexpected error: %v", err)
	}

	if snapshot.Name != SnapshotJobName("cache", request) {
		t.Errorf("Name = %q, want %q", snapshot.Name, SnapshotJobName("cache", request))
	}

	// One difference, deliberate: the object is named after the request, so a restore can name it
	// without looking the timestamp up in the bucket first.
	if got := envValue(jobSpecContainer(&snapshot.Spec, "upload"), "SNAPSHOT"); got != SnapshotKey(request) {
		t.Errorf("SNAPSHOT = %q, want %q", got, SnapshotKey(request))
	}
	if got := envValue(jobContainer(scheduled, "upload"), "SNAPSHOT"); got != "" {
		t.Errorf("the schedule sets SNAPSHOT to %q, want the job's own timestamp", got)
	}

	snapshot.Spec.Template.Spec.Containers = nil
	scheduledSpec := scheduled.Spec.JobTemplate.Spec
	scheduledSpec.Template.Spec.Containers = nil
	if !reflect.DeepEqual(snapshot.Spec, scheduledSpec) {
		t.Error("the job spec differs from the one the schedule runs beyond the snapshot name")
	}
}

func TestSnapshotJobPerShard(t *testing.T) {
	shard := int32(2)
	options := backupOptions()
	options.Shard = &shard

	job, err := SnapshotJob(options, "now")
	if err != nil {
		t.Fatalf("SnapshotJob() unexpected error: %v", err)
	}

	if want := ShardSnapshotJobName("cache", shard, "now"); job.Name != want {
		t.Errorf("Name = %q, want %q", job.Name, want)
	}
	if got := envValue(jobSpecContainer(&job.Spec, "upload"), "PREFIX"); got != "valkey/cache/shard-2" {
		t.Errorf("PREFIX = %q, want the shard subprefix", got)
	}
}

func TestSnapshotJobRejectsARequestItCannotName(t *testing.T) {
	// The value reaches a Job name and from there a pod name, so it has to be a DNS label. An
	// RFC 3339 timestamp is the one a person reaches for first and is not one.
	for _, request := range []string{
		"", "Upgrade", "before upgrade", "2026-10-20T10:00:00Z", "-leading", "trailing-",
		strings.Repeat("a", MaxSnapshotRequest+1),
	} {
		if _, err := SnapshotJob(backupOptions(), request); err == nil {
			t.Errorf("SnapshotJob() accepted %q", request)
		}
	}
}

func TestSnapshotJobRequiresS3(t *testing.T) {
	options := backupOptions()
	options.Spec.S3 = nil

	if _, err := SnapshotJob(options, "now"); err == nil {
		t.Error("SnapshotJob() built a job with no destination")
	}
}

func TestUploaderImageOverride(t *testing.T) {
	if got := UploaderImage("registry.internal/aws-cli:2.38.1"); got != "registry.internal/aws-cli:2.38.1" {
		t.Errorf("UploaderImage() ignored the override, got %q", got)
	}
}
