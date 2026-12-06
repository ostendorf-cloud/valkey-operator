// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package valkey

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// fakeUploadAWS stands in for the aws CLI. It logs every call. A listing answers with the keys in
// FAKE_AWS_KEYS, tab separated, which is what "--output text" prints. Like S3, it honours
// --prefix and --delimiter: a key with the delimiter after the prefix is a common prefix and
// not listed.
const fakeUploadAWS = `#!/bin/sh
echo "$*" >>"$FAKE_AWS_LOG"
case "$*" in
  *list-objects-v2*)
    prefix=""
    delimiter=""
    while [ $# -gt 0 ]; do
      case "$1" in
        --prefix) prefix="$2" ;;
        --delimiter) delimiter="$2" ;;
      esac
      shift
    done
    printf '%s\n' "$FAKE_AWS_KEYS" | tr '\t' '\n' | while read -r key; do
      case "$key" in
        "$prefix"*) rest="${key#"$prefix"}" ;;
        *) continue ;;
      esac
      case "$rest" in
        *"$delimiter"*) [ -z "$delimiter" ] || continue ;;
      esac
      printf '%s\t' "$key"
    done
    echo
    ;;
esac
`

const uploadScript = "scripts/backup-upload.sh"

// runUpload executes backup-upload.sh in a temporary directory with the fake aws first on the PATH
// and returns the keys it deleted.
func runUpload(t *testing.T, prefix string, retain string, listed []string) []string {
	t.Helper()

	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	if err := os.Mkdir(bin, 0o750); err != nil {
		t.Fatalf("create %s: %v", bin, err)
	}
	writeExecutable(t, filepath.Join(bin, "aws"), fakeUploadAWS)

	dump := filepath.Join(root, "dump.rdb")
	if err := os.WriteFile(dump, []byte("RDB"), 0o600); err != nil {
		t.Fatalf("write the dump: %v", err)
	}
	log := filepath.Join(root, "aws-calls.log")

	cmd := exec.CommandContext(t.Context(), "sh", uploadScript)
	cmd.Env = []string{
		"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"),
		"DUMP_PATH=" + dump,
		"BUCKET=backups",
		"PREFIX=" + prefix,
		"RETAIN=" + retain,
		"SNAPSHOT=20260102T030405Z.rdb",
		"FAKE_AWS_LOG=" + log,
		"FAKE_AWS_KEYS=" + strings.Join(listed, "\t"),
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			t.Fatalf("backup-upload.sh exit %d: %s", exitErr.ExitCode(), out)
		}
		t.Fatalf("run backup-upload.sh: %v", err)
	}

	data, err := os.ReadFile(filepath.Clean(log))
	if err != nil {
		t.Fatalf("read the aws call log: %v", err)
	}

	var deleted []string
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.Contains(line, "delete-object") {
			continue
		}
		fields := strings.Fields(line)
		for i, field := range fields {
			if field == "--key" && i+1 < len(fields) {
				deleted = append(deleted, fields[i+1])
			}
		}
	}

	return deleted
}

func TestBackupDumpPinsTheCAOnlyWhenTheSecretHasOne(t *testing.T) {
	// A Secret from a public CA has no ca.crt. A fixed --cacert pointing at it made every backup
	// of such an instance fail.
	opts := backupOptions()
	opts.TLS = true
	opts.TLSSecret = "cache-tls"

	job, err := BackupCronJob(opts)
	if err != nil {
		t.Fatalf("BackupCronJob() unexpected error: %v", err)
	}

	dump := jobContainer(job, "dump")
	if slices.Contains(dump.Args, "--cacert") {
		t.Errorf("args = %v, the CA must be added at start only when the file exists", dump.Args)
	}
	script := strings.Join(dump.Command, " ")
	for _, want := range []string{"[ -s " + TLSDir + "/ca.crt ]", "--cacert " + TLSDir + "/ca.crt"} {
		if !strings.Contains(script, want) {
			t.Errorf("command lacks %q: %v", want, dump.Command)
		}
	}
}

func TestUploadScriptPrunesOnlyItsOwnTimestampedSnapshots(t *testing.T) {
	tests := []struct {
		name   string
		prefix string
		retain string
		listed []string
		want   []string
	}{
		{
			name:   "oldest beyond retention goes first",
			prefix: "valkey/cache",
			retain: "2",
			listed: []string{
				"valkey/cache/20260103T000000Z.rdb",
				"valkey/cache/20260101T000000Z.rdb",
				"valkey/cache/20260102T000000Z.rdb",
			},
			want: []string{"valkey/cache/20260101T000000Z.rdb"},
		},
		{
			name:   "foreign objects and named snapshots are never candidates",
			prefix: "valkey/cache",
			retain: "1",
			listed: []string{
				"valkey/cache/snapshot-before-upgrade.rdb",
				"valkey/cache/notes.txt",
				"valkey/cache/20260101T000000Z.rdb.bak",
				"valkey/cache/20260101T000000Z.rdb",
				"valkey/cache/20260102T000000Z.rdb",
			},
			want: []string{"valkey/cache/20260101T000000Z.rdb"},
		},
		{
			name:   "shard sub prefixes are left to their own schedule",
			prefix: "valkey/cache",
			retain: "1",
			listed: []string{
				"valkey/cache/shard-0/20260101T000000Z.rdb",
				"valkey/cache/shard-1/20260101T000000Z.rdb",
				"valkey/cache/20260102T000000Z.rdb",
			},
			want: nil,
		},
		{
			name:   "a shard schedule leaves the parent prefix alone",
			prefix: "valkey/cache/shard-1",
			retain: "1",
			listed: []string{
				"valkey/cache/20260101T000000Z.rdb",
				"valkey/cache/shard-1/20260101T000000Z.rdb",
				"valkey/cache/shard-1/20260102T000000Z.rdb",
				"valkey/cache/shard-2/20260101T000000Z.rdb",
			},
			want: []string{"valkey/cache/shard-1/20260101T000000Z.rdb"},
		},
		{
			name:   "a prefix with pattern characters is literal",
			prefix: "a.b",
			retain: "1",
			listed: []string{
				"aXb/20260101T000000Z.rdb",
				"a.b/20260101T000000Z.rdb",
				"a.b/20260102T000000Z.rdb",
			},
			want: []string{"a.b/20260101T000000Z.rdb"},
		},
		{
			name:   "within retention deletes nothing",
			prefix: "valkey/cache",
			retain: "7",
			listed: []string{"valkey/cache/20260101T000000Z.rdb"},
			want:   nil,
		},
		{
			name:   "an empty listing deletes nothing",
			prefix: "valkey/cache",
			retain: "1",
			listed: nil,
			want:   nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := runUpload(t, tt.prefix, tt.retain, tt.listed)
			slices.Sort(got)
			if !slices.Equal(got, tt.want) {
				t.Errorf("deleted = %v, want %v", got, tt.want)
			}
		})
	}
}
