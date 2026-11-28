// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package valkey

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// fakeAWS stands in for the aws CLI. It logs every call and writes the object to the last
// argument, which is where restore.sh asks for it. With FAKE_AWS_FAIL=yes it writes a truncated
// file first and then fails, which is what a dropped connection leaves behind.
const fakeAWS = `#!/bin/sh
echo "$*" >>"$FAKE_AWS_LOG"
for last; do :; done
if [ "${FAKE_AWS_FAIL:-}" = "yes" ]; then
  printf 'trunc' >"$last"
  exit 1
fi
printf 'RDB-SNAPSHOT' >"$last"
`

const (
	snapshotBody  = "RDB-SNAPSHOT"
	restoreScript = "scripts/restore.sh"
)

// restoreLayout is one of the two places restore.sh puts the snapshot.
type restoreLayout struct {
	name       string
	appendonly string
	// target is the file Valkey reads, relative to the data directory.
	target string
	// leftover is a file an interrupted download leaves behind, relative to the data directory.
	leftover string
}

var restoreLayouts = []restoreLayout{
	{
		name:       "rdb file",
		appendonly: "no",
		target:     "dump.rdb",
		leftover:   "dump.rdb.partial",
	},
	{
		name:       "append only directory",
		appendonly: "yes",
		target:     "appendonlydir/appendonly.aof.1.base.rdb",
		leftover:   "appendonlydir.partial/appendonly.aof.1.base.rdb",
	},
}

// restoreHarness runs restore.sh in a temporary directory with the fake aws first on the PATH.
// Nothing leaves the directory t.TempDir returns.
type restoreHarness struct {
	dataDir string
	binDir  string
	log     string
}

func newRestoreHarness(t *testing.T) *restoreHarness {
	t.Helper()

	root := t.TempDir()
	h := &restoreHarness{
		dataDir: filepath.Join(root, "data"),
		binDir:  filepath.Join(root, "bin"),
		log:     filepath.Join(root, "aws-calls.log"),
	}

	for _, dir := range []string{h.dataDir, h.binDir} {
		if err := os.Mkdir(dir, 0o750); err != nil {
			t.Fatalf("create %s: %v", dir, err)
		}
	}
	writeExecutable(t, filepath.Join(h.binDir, "aws"), fakeAWS)

	return h
}

// writeExecutable creates a stub the PATH lookup accepts. It only ever lives in a test directory.
func writeExecutable(t *testing.T, path, body string) {
	t.Helper()

	file, err := os.Create(filepath.Clean(path))
	if err != nil {
		t.Fatalf("create %s: %v", path, err)
	}
	if _, err := file.WriteString(body); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	if err := file.Chmod(0o700); err != nil {
		t.Fatalf("make %s executable: %v", path, err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("close %s: %v", path, err)
	}
}

// run executes restore.sh and returns its exit code and combined output. fail makes the fake
// download break halfway.
func (h *restoreHarness) run(t *testing.T, layout restoreLayout, pod string, fail bool) (int, string) {
	t.Helper()

	failFlag := "no"
	if fail {
		failFlag = "yes"
	}

	cmd := exec.CommandContext(t.Context(), "sh", restoreScript)
	cmd.Env = []string{
		"PATH=" + h.binDir + string(os.PathListSeparator) + os.Getenv("PATH"),
		"DATA_DIR=" + h.dataDir,
		"BUCKET=backups",
		"SNAPSHOT=snapshot-before-upgrade.rdb",
		"POD_NAME=" + pod,
		"PREFIX=valkey/cache",
		"APPENDONLY=" + layout.appendonly,
		"FAKE_AWS_LOG=" + h.log,
		"FAKE_AWS_FAIL=" + failFlag,
	}

	out, err := cmd.CombinedOutput()
	if err == nil {
		return 0, string(out)
	}

	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("run restore.sh: %v", err)
	}

	return exitErr.ExitCode(), string(out)
}

// downloads is how often the script asked aws for the object.
func (h *restoreHarness) downloads(t *testing.T) int {
	t.Helper()

	data, err := os.ReadFile(h.log)
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatalf("read the aws call log: %v", err)
	}

	return strings.Count(string(data), "\n")
}

// entries lists the top level names in the data directory, hidden ones included.
func (h *restoreHarness) entries(t *testing.T) []string {
	t.Helper()

	list, err := os.ReadDir(h.dataDir)
	if err != nil {
		t.Fatalf("read the data directory: %v", err)
	}

	names := make([]string, 0, len(list))
	for _, entry := range list {
		names = append(names, entry.Name())
	}

	return names
}

func (h *restoreHarness) read(t *testing.T, relative string) string {
	t.Helper()

	data, err := os.ReadFile(filepath.Clean(filepath.Join(h.dataDir, relative)))
	if err != nil {
		t.Fatalf("read %s: %v", relative, err)
	}

	return string(data)
}

func (h *restoreHarness) write(t *testing.T, relative, body string) {
	t.Helper()

	path := filepath.Join(h.dataDir, relative)
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatalf("create the directory of %s: %v", relative, err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write %s: %v", relative, err)
	}
}

// assertRestored checks the data directory holds a complete snapshot in the given layout.
func (h *restoreHarness) assertRestored(t *testing.T, layout restoreLayout) {
	t.Helper()

	if got := h.read(t, layout.target); got != snapshotBody {
		t.Errorf("%s = %q, want %q", layout.target, got, snapshotBody)
	}

	if layout.appendonly != "yes" {
		return
	}

	manifest := h.read(t, "appendonlydir/appendonly.aof.manifest")
	for _, line := range []string{
		"file appendonly.aof.1.base.rdb seq 1 type b",
		"file appendonly.aof.1.incr.aof seq 1 type i",
	} {
		if !strings.Contains(manifest, line) {
			t.Errorf("manifest lacks %q, Valkey would ignore the base file: %q", line, manifest)
		}
	}
	if _, err := os.Stat(filepath.Join(h.dataDir, "appendonlydir", "appendonly.aof.1.incr.aof")); err != nil {
		t.Errorf("the incremental file the manifest names is missing: %v", err)
	}
}

func TestRestoreScriptDownloadsAgainAfterAFailedDownload(t *testing.T) {
	// A failed download used to leave dump.rdb.partial or appendonlydir behind. The retry saw a
	// data directory that was not empty, exited 0 and let the member start without the snapshot.
	for _, layout := range restoreLayouts {
		t.Run(layout.name, func(t *testing.T) {
			t.Parallel()
			h := newRestoreHarness(t)

			code, out := h.run(t, layout, "cache-0", true)
			if code == 0 {
				t.Fatalf("a failed download exited 0, so the init container would not retry: %s", out)
			}
			if got := h.entries(t); len(got) != 0 {
				t.Errorf("a failed download left %v in the data directory", got)
			}

			code, out = h.run(t, layout, "cache-0", false)
			if code != 0 {
				t.Fatalf("the retry exited %d: %s", code, out)
			}
			if got := h.downloads(t); got != 2 {
				t.Errorf("downloads = %d, want 2: the retry did not ask for the snapshot again", got)
			}
			h.assertRestored(t, layout)
		})
	}
}

func TestRestoreScriptIgnoresALeftoverOfAKilledRun(t *testing.T) {
	// A kill signal stops the script before any cleanup of its own can run, so the next start has
	// to recognise the half written staging path and clear it.
	for _, layout := range restoreLayouts {
		t.Run(layout.name, func(t *testing.T) {
			t.Parallel()
			h := newRestoreHarness(t)
			h.write(t, layout.leftover, "trunc")

			code, out := h.run(t, layout, "cache-0", false)
			if code != 0 {
				t.Fatalf("exit %d: %s", code, out)
			}
			if got := h.downloads(t); got != 1 {
				t.Errorf("downloads = %d, want 1: the leftover made the directory look populated", got)
			}
			h.assertRestored(t, layout)
		})
	}
}

func TestRestoreScriptIsIdempotentOnceComplete(t *testing.T) {
	// The restart of a member that already restored must not download again, and must not touch
	// what the member has written since.
	for _, layout := range restoreLayouts {
		t.Run(layout.name, func(t *testing.T) {
			t.Parallel()
			h := newRestoreHarness(t)

			if code, out := h.run(t, layout, "cache-0", false); code != 0 {
				t.Fatalf("first run exit %d: %s", code, out)
			}

			// A download here would fail, so only a script that leaves the directory alone exits 0.
			code, out := h.run(t, layout, "cache-0", true)
			if code != 0 {
				t.Fatalf("second run exit %d: %s", code, out)
			}
			if got := h.downloads(t); got != 1 {
				t.Errorf("downloads = %d, want 1", got)
			}
			h.assertRestored(t, layout)
		})
	}
}

func TestRestoreScriptLeavesAPopulatedMemberAlone(t *testing.T) {
	tests := []struct {
		name string
		pod  string
		seed map[string]string
	}{
		{
			name: "rdb of a running member",
			pod:  "cache-0",
			seed: map[string]string{"dump.rdb": "live"},
		},
		{
			name: "complete append only directory",
			pod:  "cache-0",
			seed: map[string]string{
				"appendonlydir/appendonly.aof.1.base.rdb": "live",
				"appendonlydir/appendonly.aof.manifest":   "file appendonly.aof.1.base.rdb seq 1 type b\n",
			},
		},
		{
			name: "replica member",
			pod:  "cache-1",
			seed: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := newRestoreHarness(t)
			for relative, body := range tt.seed {
				h.write(t, relative, body)
			}

			code, out := h.run(t, restoreLayouts[0], tt.pod, false)
			if code != 0 {
				t.Fatalf("exit %d: %s", code, out)
			}
			if got := h.downloads(t); got != 0 {
				t.Errorf("downloads = %d, want 0", got)
			}
			for relative, body := range tt.seed {
				if got := h.read(t, relative); got != body {
					t.Errorf("%s = %q, want %q", relative, got, body)
				}
			}
		})
	}
}
