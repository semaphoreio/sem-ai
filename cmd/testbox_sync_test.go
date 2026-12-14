package cmd

import (
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/semaphoreio/sem-ai/pkg/client"
)

func TestBuildTestboxRsyncArgs_DefaultsExcludeGitSecretsAndGitignore(t *testing.T) {
	args := buildTestboxRsyncArgs("./", "semaphore@1.2.3.4:~/code/", "/tmp/.sem-testbox-id1.key", "/tmp/.sem-testbox-id1.known_hosts", 2222, testboxSyncOptions{})

	for _, want := range []string{
		"-az",
		"--delete",
		"--checksum",
		"--stats",
		"--exclude=.git/",
		"--exclude=.aws/",
		"--exclude=.ssh/",
		"--include=.env.example",
		"--include=.env.sample",
		"--include=.env.template",
		"--exclude=.env*",
		"--exclude=*.pem",
		"--exclude=*.key",
		"--exclude=*.p12",
		"--exclude=*.pfx",
		"--exclude=id_rsa*",
		"--exclude=id_ed25519*",
		"--exclude=id_ecdsa*",
		"--exclude=.npmrc",
		"--exclude=.netrc",
		"--exclude=.pypirc",
		"--filter=:- .gitignore",
	} {
		if !slices.Contains(args, want) {
			t.Errorf("missing expected rsync arg %q in %v", want, args)
		}
	}

	// Verify first-match-wins ordering:
	// .aws/ < .env.example < .env* < .gitignore
	awsIdx := slices.Index(args, "--exclude=.aws/")
	envExampleIdx := slices.Index(args, "--include=.env.example")
	envDenyIdx := slices.Index(args, "--exclude=.env*")
	gitignoreIdx := slices.Index(args, "--filter=:- .gitignore")
	if !(awsIdx < envExampleIdx && envExampleIdx < envDenyIdx && envDenyIdx < gitignoreIdx) {
		t.Errorf("unexpected rsync filter order: .aws/=%d .env.example=%d .env*=%d .gitignore=%d",
			awsIdx, envExampleIdx, envDenyIdx, gitignoreIdx)
	}

	// Verify SSH transport command uses accept-new + isolated known_hosts, never StrictHostKeyChecking=no.
	eIdx := slices.Index(args, "-e")
	if eIdx < 0 || eIdx+1 >= len(args) {
		t.Fatalf("missing -e ssh command in %v", args)
	}
	sshCmd := args[eIdx+1]
	if strings.Contains(sshCmd, "StrictHostKeyChecking=no") {
		t.Errorf("rsync SSH command must not disable host key checking: %q", sshCmd)
	}
	if !strings.Contains(sshCmd, "StrictHostKeyChecking=accept-new") {
		t.Errorf("rsync SSH command should use accept-new, got: %q", sshCmd)
	}
	if !strings.Contains(sshCmd, "UserKnownHostsFile=/tmp/.sem-testbox-id1.known_hosts") {
		t.Errorf("rsync SSH command should pin per-testbox known_hosts, got: %q", sshCmd)
	}
}

func TestBuildTestboxRsyncArgs_NoGitignoreKeepsGitAndSecretsExcluded(t *testing.T) {
	args := buildTestboxRsyncArgs("./", "semaphore@1.2.3.4:~/code/", "/tmp/k", "/tmp/kh", 22, testboxSyncOptions{
		NoGitignore: true,
	})

	if slices.Contains(args, "--filter=:- .gitignore") {
		t.Errorf("--no-gitignore should omit .gitignore filter, got: %v", args)
	}
	for _, want := range []string{"--exclude=.git/", "--exclude=.env*", "--exclude=*.pem", "--exclude=.aws/"} {
		if !slices.Contains(args, want) {
			t.Errorf("--no-gitignore must still exclude %q, got: %v", want, args)
		}
	}
}

func TestBuildTestboxRsyncArgs_ExtraExcludesPrecedenceAndBlankIgnored(t *testing.T) {
	args := buildTestboxRsyncFilterArgs(testboxSyncOptions{
		ExtraExcludes: []string{"dist/", "   ", ".env.example", "*.sqlite"},
	})

	if slices.Contains(args, "--exclude=") {
		t.Errorf("blank extra exclude must be ignored, got: %v", args)
	}
	userEnvIdx := slices.Index(args, "--exclude=.env.example")
	incEnvIdx := slices.Index(args, "--include=.env.example")
	if userEnvIdx < 0 || userEnvIdx >= incEnvIdx {
		t.Errorf("caller --exclude=.env.example (%d) must precede --include=.env.example (%d)", userEnvIdx, incEnvIdx)
	}
	if !slices.Contains(args, "--exclude=dist/") || !slices.Contains(args, "--exclude=*.sqlite") {
		t.Errorf("expected custom excludes in %v", args)
	}
}

func TestTestboxSSHCommonArgs_PinsHostKeyPerTestbox(t *testing.T) {
	args := testboxSSHCommonArgs("/tmp/.sem-testbox-abc.key", "/tmp/.sem-testbox-abc.known_hosts", 2222)
	joined := strings.Join(args, " ")

	if strings.Contains(joined, "StrictHostKeyChecking=no") {
		t.Errorf("SSH args must not contain StrictHostKeyChecking=no: %q", joined)
	}
	if !strings.Contains(joined, "-o StrictHostKeyChecking=accept-new") {
		t.Errorf("expected StrictHostKeyChecking=accept-new in %q", joined)
	}
	if !strings.Contains(joined, "-o UserKnownHostsFile=/tmp/.sem-testbox-abc.known_hosts") {
		t.Errorf("expected per-testbox UserKnownHostsFile in %q", joined)
	}
	if !strings.Contains(joined, "-o IdentitiesOnly=yes") {
		t.Errorf("expected IdentitiesOnly=yes in %q", joined)
	}

	// Paths containing spaces must be quoted for rsync -e.
	cmdWithSpaces := testboxRsyncSSHCommand("/tmp/my key.pem", "/tmp/my hosts", 2222)
	if !strings.Contains(cmdWithSpaces, "'/tmp/my key.pem'") || !strings.Contains(cmdWithSpaces, "'UserKnownHostsFile=/tmp/my hosts'") {
		t.Errorf("expected space-containing paths to be quoted, got: %q", cmdWithSpaces)
	}
}

func TestTestboxTempFilePaths_SanitizeTraversal(t *testing.T) {
	if got := testboxKeyFile("box-123"); got != "/tmp/.sem-testbox-box-123.key" {
		t.Errorf("testboxKeyFile = %q, want /tmp/.sem-testbox-box-123.key", got)
	}
	if got := testboxKnownHostsFile("box-123"); got != "/tmp/.sem-testbox-box-123.known_hosts" {
		t.Errorf("testboxKnownHostsFile = %q, want /tmp/.sem-testbox-box-123.known_hosts", got)
	}

	traversed := testboxKeyFile("../../etc/passwd")
	if filepath.Dir(traversed) != "/tmp" || strings.Contains(traversed, "..") {
		t.Errorf("testboxKeyFile did not contain traversal: %q", traversed)
	}
}

func TestEnsureAndRemoveTestboxTempFiles(t *testing.T) {
	id := fmt.Sprintf("unit-test-%d", os.Getpid())
	keyPath := testboxKeyFile(id)
	knownHostsPath := testboxKnownHostsFile(id)
	t.Cleanup(func() {
		os.Remove(keyPath)
		os.Remove(knownHostsPath)
	})

	if err := os.WriteFile(keyPath, []byte("dummy-key"), 0600); err != nil {
		t.Fatalf("write key: %v", err)
	}
	if err := ensureTestboxKnownHostsFile(knownHostsPath); err != nil {
		t.Fatalf("ensureTestboxKnownHostsFile: %v", err)
	}

	info, err := os.Stat(knownHostsPath)
	if err != nil {
		t.Fatalf("stat known_hosts: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0600 {
		t.Errorf("known_hosts perm = %o, want 0600", perm)
	}

	// Writing a pinned entry and calling ensure again must preserve it.
	pinned := "1.2.3.4 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAItest\n"
	if err := os.WriteFile(knownHostsPath, []byte(pinned), 0600); err != nil {
		t.Fatalf("write pinned host: %v", err)
	}
	if err := ensureTestboxKnownHostsFile(knownHostsPath); err != nil {
		t.Fatalf("second ensureTestboxKnownHostsFile: %v", err)
	}
	got, err := os.ReadFile(knownHostsPath)
	if err != nil {
		t.Fatalf("read known_hosts: %v", err)
	}
	if string(got) != pinned {
		t.Errorf("ensureTestboxKnownHostsFile overwrote existing entry: got %q, want %q", string(got), pinned)
	}

	// Stopping removes both files.
	removeTestboxKeyFile(id)
	if _, err := os.Stat(keyPath); !os.IsNotExist(err) {
		t.Errorf("expected key file to be removed, stat err = %v", err)
	}
	if _, err := os.Stat(knownHostsPath); !os.IsNotExist(err) {
		t.Errorf("expected known_hosts file to be removed, stat err = %v", err)
	}
}

func TestScanSensitivePaths_DetectsSecretsAndAllowsEnvTemplates(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "main.go"), "package main\n")
	writeTestFile(t, filepath.Join(root, ".env"), "SECRET=1\n")
	writeTestFile(t, filepath.Join(root, ".env.local"), "SECRET=2\n")
	writeTestFile(t, filepath.Join(root, ".envrc"), "export TOKEN=x\n")
	writeTestFile(t, filepath.Join(root, ".env.example"), "SECRET=\n")
	writeTestFile(t, filepath.Join(root, ".env.sample"), "SECRET=\n")
	writeTestFile(t, filepath.Join(root, ".env.template"), "SECRET=\n")
	writeTestFile(t, filepath.Join(root, "certs", "server.key"), "key")
	writeTestFile(t, filepath.Join(root, "certs", "ca.pem"), "pem")
	writeTestFile(t, filepath.Join(root, "keys", "id_rsa"), "rsa")
	writeTestFile(t, filepath.Join(root, ".npmrc"), "//registry/:_authToken=x")
	writeTestFile(t, filepath.Join(root, ".aws", "credentials"), "aws")
	writeTestFile(t, filepath.Join(root, ".ssh", "id_ed25519"), "ssh")
	writeTestFile(t, filepath.Join(root, ".git", "config"), "git")
	writeTestFile(t, filepath.Join(root, "node_modules", "pkg", "fixture.pem"), "ignored-dep")

	got := scanSensitivePaths(root)

	wantPresent := []string{
		".aws/",
		".env",
		".env.local",
		".envrc",
		".npmrc",
		".ssh/",
		"certs/ca.pem",
		"certs/server.key",
		"keys/id_rsa",
	}
	for _, w := range wantPresent {
		if !slices.Contains(got, w) {
			t.Errorf("expected %q in sensitive scan results, got: %v", w, got)
		}
	}

	wantAbsent := []string{
		"main.go",
		".env.example",
		".env.sample",
		".env.template",
		".git/config",
		".aws/credentials",
		".ssh/id_ed25519",
		"node_modules/pkg/fixture.pem",
	}
	for _, w := range wantAbsent {
		if slices.Contains(got, w) {
			t.Errorf("did not expect %q in sensitive scan results, got: %v", w, got)
		}
	}
}

func TestFormatSensitiveExclusionWarning_TruncatesLongList(t *testing.T) {
	if got := formatSensitiveExclusionWarning(nil); got != "" {
		t.Errorf("empty input = %q, want empty", got)
	}

	two := formatSensitiveExclusionWarning([]string{".env", "certs/dev.key"})
	wantTwo := "Warning: excluded 2 sensitive path(s) from testbox sync: .env, certs/dev.key"
	if two != wantTwo {
		t.Errorf("got %q, want %q", two, wantTwo)
	}

	seven := formatSensitiveExclusionWarning([]string{".env", "a.key", "b.pem", "c.p12", "id_rsa", ".aws/", ".ssh/"})
	wantSeven := "Warning: excluded 7 sensitive path(s) from testbox sync: .env, a.key, b.pem, c.p12, id_rsa (+2 more)"
	if seven != wantSeven {
		t.Errorf("got %q, want %q", seven, wantSeven)
	}
}

func TestParseRsyncStats_OpenRsyncAndGNURsync(t *testing.T) {
	gnuOut := `
Number of files: 1,234 (reg: 1,000, dir: 234)
Number of created files: 3 (reg: 2, dir: 1)
Number of deleted files: 0
Number of regular files transferred: 12
Total file size: 1,536,000 bytes
Total transferred file size: 14,500 bytes
`
	stats, ok := parseRsyncStats(gnuOut)
	if !ok {
		t.Fatal("expected GNU rsync stats to parse")
	}
	if stats.TotalFiles != 1000 || stats.TransferredFiles != 12 || stats.TotalBytes != 1536000 || stats.TransferredBytes != 14500 {
		t.Errorf("GNU rsync stats mismatch: %+v", stats)
	}
	if summary := formatRsyncSummary(stats); !strings.Contains(summary, "Synced 12 of 1000 file(s)") || !strings.Contains(summary, "1.5 MB total") {
		t.Errorf("unexpected GNU rsync summary: %q", summary)
	}

	openRsyncOut := `Number of files: 42
Number of files transferred: 0
Total file size: 2048 B
Total transferred file size: 0 B
`
	stats, ok = parseRsyncStats(openRsyncOut)
	if !ok {
		t.Fatal("expected openrsync stats to parse")
	}
	if stats.TotalFiles != 42 || stats.TransferredFiles != 0 || stats.TotalBytes != 2048 {
		t.Errorf("openrsync stats mismatch: %+v", stats)
	}
	if summary := formatRsyncSummary(stats); summary != "Workspace up to date (42 file(s), 2.0 KB total)" {
		t.Errorf("unexpected openrsync summary: %q", summary)
	}

	if _, ok := parseRsyncStats("no stats here"); ok {
		t.Error("expected unparseable stats to return ok=false")
	}
}

// TestTestboxRsyncIntegration_ExcludesSecretsGitAndGitignore runs the real
// local rsync binary against a temp workspace to prove end-to-end that .git/,
// .gitignore entries, and the unconditional secret deny-list are excluded
// (even when .gitignore attempts to negate !.env) while normal code and
// .env.example still sync.
func TestTestboxRsyncIntegration_ExcludesSecretsGitAndGitignore(t *testing.T) {
	if _, err := exec.LookPath("rsync"); err != nil {
		t.Skip("rsync binary not available in PATH")
	}

	src := t.TempDir()
	dst := t.TempDir()

	// Normal source + safe templates (must sync).
	writeTestFile(t, filepath.Join(src, "main.go"), "package main\n")
	writeTestFile(t, filepath.Join(src, "sub", "handler.go"), "package sub\n")
	writeTestFile(t, filepath.Join(src, ".env.example"), "API_KEY=\n")
	writeTestFile(t, filepath.Join(src, ".env.sample"), "API_KEY=\n")
	writeTestFile(t, filepath.Join(src, ".env.template"), "API_KEY=\n")
	writeTestFile(t, filepath.Join(src, ".gitignore"), "build.log\n*.tmp\n!.env\n")

	// Secrets, VCS metadata, gitignored build outputs, and custom excludes (must NOT sync).
	blocked := []string{
		".env",
		".env.local",
		".envrc",
		"sub/.env.production",
		"certs/server.key",
		"certs/ca.pem",
		"certs/store.p12",
		"certs/store.pfx",
		"keys/id_rsa",
		"keys/id_ed25519",
		"keys/id_ecdsa",
		".npmrc",
		".netrc",
		".pypirc",
		".git/config",
		".git/HEAD",
		".aws/credentials",
		".aws/.env.example",
		".ssh/id_rsa",
		"build.log",
		"sub/cache.tmp",
		"extra-skip.txt",
	}
	for _, rel := range blocked {
		writeTestFile(t, filepath.Join(src, filepath.FromSlash(rel)), "sensitive-or-ignored")
	}

	args := []string{"-az", "--delete", "--checksum", "--stats"}
	args = append(args, buildTestboxRsyncFilterArgs(testboxSyncOptions{
		ExtraExcludes: []string{"extra-skip.txt"},
	})...)
	args = append(args, src+string(os.PathSeparator), dst+string(os.PathSeparator))

	out, err := exec.Command("rsync", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("rsync failed: %v\noutput:\n%s", err, string(out))
	}

	for _, rel := range []string{"main.go", "sub/handler.go", ".env.example", ".env.sample", ".env.template", ".gitignore"} {
		if _, err := os.Stat(filepath.Join(dst, filepath.FromSlash(rel))); err != nil {
			t.Errorf("expected %q to be synced, stat err = %v", rel, err)
		}
	}

	for _, rel := range blocked {
		if _, err := os.Stat(filepath.Join(dst, filepath.FromSlash(rel))); !os.IsNotExist(err) {
			t.Errorf("expected %q to be EXCLUDED from sync, but it exists in destination", rel)
		}
	}

	if stats, ok := parseRsyncStats(string(out)); !ok || stats.TransferredFiles == 0 {
		t.Errorf("expected parseRsyncStats to succeed on real rsync output; ok=%v stats=%+v\noutput:\n%s", ok, stats, string(out))
	}
}

func TestFetchRunningTestbox(t *testing.T) {
	t.Run("running job with ssh port succeeds", func(t *testing.T) {
		apiMock(t, func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, 200, map[string]any{
				"metadata": map[string]any{"id": "box-ok"},
				"status": map[string]any{
					"state": "RUNNING",
					"agent": map[string]any{
						"ip":    "203.0.113.10",
						"ports": []map[string]any{{"name": "ssh", "number": 29922}},
					},
				},
			})
		})

		job, port, err := fetchRunningTestbox(client.New(), "box-ok")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if job.Status.Agent.IP != "203.0.113.10" || port != 29922 {
			t.Errorf("got ip=%q port=%d, want 203.0.113.10:29922", job.Status.Agent.IP, port)
		}
	})

	t.Run("non-running job errors", func(t *testing.T) {
		apiMock(t, func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, 200, map[string]any{
				"status": map[string]any{"state": "FINISHED"},
			})
		})

		if _, _, err := fetchRunningTestbox(client.New(), "box-done"); err == nil {
			t.Fatal("expected error for FINISHED testbox")
		}
	})

	t.Run("missing ssh port errors", func(t *testing.T) {
		apiMock(t, func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, 200, map[string]any{
				"status": map[string]any{
					"state": "RUNNING",
					"agent": map[string]any{"ip": "203.0.113.10", "ports": []map[string]any{}},
				},
			})
		})

		if _, _, err := fetchRunningTestbox(client.New(), "box-noport"); err == nil {
			t.Fatal("expected error when ssh port is missing")
		}
	})

	t.Run("http error surfaces cleanly", func(t *testing.T) {
		apiMock(t, func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, 404, map[string]any{"message": "not found"})
		})

		if _, _, err := fetchRunningTestbox(client.New(), "box-404"); err == nil {
			t.Fatal("expected error for HTTP 404")
		}
	})
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}
