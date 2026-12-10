package cmd

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// testboxSyncOptions controls optional sync behavior for `sem-ai testbox run`.
// The security defaults (.git/ and sensitive credential paths) are always
// enforced regardless of these options.
type testboxSyncOptions struct {
	NoGitignore   bool
	ExtraExcludes []string
}

// alwaysExcludedDirs are directory names excluded unconditionally from every
// testbox sync (for example .git/, whose config frequently embeds tokens).
var alwaysExcludedDirs = []string{
	".git",
}

// sensitiveDirNames are credential directories excluded unconditionally from
// every testbox sync and surfaced in the sensitive-path warning when present.
var sensitiveDirNames = []string{
	".aws",
	".ssh",
}

// safeEnvTemplatePatterns are explicitly allowed before the .env* deny-list so
// projects whose tests read example env files keep working without weakening
// protection for real secret files (.env, .env.local, .env.production, .envrc).
var safeEnvTemplatePatterns = []string{
	".env.example",
	".env.sample",
	".env.template",
}

// sensitiveFilePatterns is the unconditional deny-list of secret/credential
// filename globs blocked before .gitignore rules are evaluated. Shared by both
// rsync argument construction and the local pre-sync warning scan.
var sensitiveFilePatterns = []string{
	".env*",
	"*.pem",
	"*.key",
	"*.p12",
	"*.pfx",
	"id_rsa*",
	"id_ed25519*",
	"id_ecdsa*",
	".npmrc",
	".netrc",
	".pypirc",
}

// scanSkipDirs are large dependency/build directories skipped only during the
// local warning scan so pre-sync scanning stays fast and avoids false-positive
// warnings on third-party test fixtures. Rsync itself still enforces the full
// deny-list and .gitignore rules across the entire tree.
var scanSkipDirs = map[string]bool{
	".git":         true,
	"node_modules": true,
	"vendor":       true,
	".venv":        true,
	"venv":         true,
	"__pycache__":  true,
	".tox":         true,
	"target":       true,
	".gradle":      true,
	"Pods":         true,
}

func testboxTempBaseID(id string) string {
	return filepath.Base(id)
}

func testboxKeyFile(id string) string {
	return filepath.Join("/tmp", fmt.Sprintf(".sem-testbox-%s.key", testboxTempBaseID(id)))
}

func testboxKnownHostsFile(id string) string {
	return filepath.Join("/tmp", fmt.Sprintf(".sem-testbox-%s.known_hosts", testboxTempBaseID(id)))
}

// ensureTestboxKnownHostsFile creates the per-testbox known_hosts file with
// 0600 permissions if it does not already exist, preserving any host key
// already pinned during the session.
func ensureTestboxKnownHostsFile(path string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	return f.Close()
}

// testboxSSHCommonArgs returns the SSH options shared across rsync,
// `testbox run`, and `testbox ssh`. StrictHostKeyChecking=accept-new paired
// with an isolated per-testbox UserKnownHostsFile pins the VM's host key on
// first connect and rejects key changes on subsequent commands without
// modifying the user's ~/.ssh/known_hosts.
func testboxSSHCommonArgs(keyFile, knownHostsFile string, port int) []string {
	return []string{
		"-i", keyFile,
		"-p", strconv.Itoa(port),
		"-o", "StrictHostKeyChecking=accept-new",
		"-o", "UserKnownHostsFile=" + knownHostsFile,
		"-o", "IdentitiesOnly=yes",
	}
}

func testboxRsyncSSHCommand(keyFile, knownHostsFile string, port int) string {
	args := testboxSSHCommonArgs(keyFile, knownHostsFile, port)
	parts := make([]string, 0, len(args)+1)
	parts = append(parts, "ssh")
	for _, a := range args {
		parts = append(parts, quoteRsyncSSHArg(a))
	}
	return strings.Join(parts, " ")
}

func quoteRsyncSSHArg(arg string) string {
	if !strings.ContainsAny(arg, " \t'\"") {
		return arg
	}
	return "'" + strings.ReplaceAll(arg, "'", `'\''`) + "'"
}

// buildTestboxRsyncFilterArgs builds the ordered rsync include/exclude/filter
// flags. Rsync uses first-match-wins, so ordering matters:
//  1. Unconditional excluded dirs (.git/, .aws/, .ssh/)
//  2. Caller-provided --exclude patterns
//  3. Safe .env template includes (.env.example, .env.sample, .env.template)
//  4. Unconditional sensitive file deny-list (.env*, *.pem, *.key, ...)
//  5. Per-directory .gitignore rules (unless --no-gitignore is set)
//
// Because (1) and (4) precede (5), a repo's .gitignore negation (e.g. `!.env`)
// cannot override the secret deny-list.
func buildTestboxRsyncFilterArgs(opts testboxSyncOptions) []string {
	var args []string

	for _, dir := range alwaysExcludedDirs {
		args = append(args, "--exclude="+dir+"/")
	}
	for _, dir := range sensitiveDirNames {
		args = append(args, "--exclude="+dir+"/")
	}
	for _, pattern := range opts.ExtraExcludes {
		if trimmed := strings.TrimSpace(pattern); trimmed != "" {
			args = append(args, "--exclude="+trimmed)
		}
	}
	for _, tmpl := range safeEnvTemplatePatterns {
		args = append(args, "--include="+tmpl)
	}
	for _, pattern := range sensitiveFilePatterns {
		args = append(args, "--exclude="+pattern)
	}
	if !opts.NoGitignore {
		args = append(args, "--filter=:- .gitignore")
	}

	return args
}

func buildTestboxRsyncArgs(src, dst, keyFile, knownHostsFile string, port int, opts testboxSyncOptions) []string {
	args := []string{
		"-az", "--delete", "--checksum", "--stats",
	}
	args = append(args, buildTestboxRsyncFilterArgs(opts)...)
	args = append(args,
		"-e", testboxRsyncSSHCommand(keyFile, knownHostsFile, port),
		src,
		dst,
	)
	return args
}

func isSensitiveDirName(name string) bool {
	for _, d := range sensitiveDirNames {
		if name == d {
			return true
		}
	}
	return false
}

func isSafeEnvTemplate(name string) bool {
	for _, tmpl := range safeEnvTemplatePatterns {
		if name == tmpl {
			return true
		}
	}
	return false
}

func isSensitiveFileName(name string) bool {
	if isSafeEnvTemplate(name) {
		return false
	}
	for _, pattern := range sensitiveFilePatterns {
		if matched, err := filepath.Match(pattern, name); err == nil && matched {
			return true
		}
	}
	return false
}

// scanSensitivePaths walks root and returns slash-normalized relative paths
// matching the unconditional sensitive-file/directory deny-list, without
// reading any file contents. Errors on individual entries are ignored so a
// best-effort warning never blocks sync.
func scanSensitivePaths(root string) []string {
	var matches []string
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if path == root {
			return nil
		}

		name := d.Name()
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			rel = path
		}
		rel = filepath.ToSlash(rel)

		if d.IsDir() {
			if isSensitiveDirName(name) {
				matches = append(matches, rel+"/")
				return filepath.SkipDir
			}
			if scanSkipDirs[name] {
				return filepath.SkipDir
			}
			return nil
		}

		if isSensitiveFileName(name) {
			matches = append(matches, rel)
		}
		return nil
	})
	return matches
}

const maxDisplayedSensitivePaths = 5

func formatSensitiveExclusionWarning(paths []string) string {
	if len(paths) == 0 {
		return ""
	}
	shown := paths
	extra := 0
	if len(paths) > maxDisplayedSensitivePaths {
		shown = paths[:maxDisplayedSensitivePaths]
		extra = len(paths) - maxDisplayedSensitivePaths
	}
	summary := strings.Join(shown, ", ")
	if extra > 0 {
		summary += fmt.Sprintf(" (+%d more)", extra)
	}
	return fmt.Sprintf("Warning: excluded %d sensitive path(s) from testbox sync: %s", len(paths), summary)
}

type rsyncStats struct {
	TotalFiles       int64
	TransferredFiles int64
	TotalBytes       int64
	TransferredBytes int64
}

// parseRsyncStats extracts file and byte counts from `rsync --stats` stdout,
// supporting both GNU rsync 3.x and macOS openrsync output formats.
func parseRsyncStats(out string) (rsyncStats, bool) {
	var stats rsyncStats
	var sawFiles, sawTransferred, sawTotalBytes bool

	for _, rawLine := range strings.Split(out, "\n") {
		line := strings.TrimSpace(rawLine)
		switch {
		case strings.HasPrefix(line, "Number of files:"):
			rest := strings.TrimSpace(strings.TrimPrefix(line, "Number of files:"))
			if reg, ok := parseLabeledCount(rest, "reg:"); ok {
				stats.TotalFiles = reg
				sawFiles = true
			} else if n, ok := parseLeadingInt(rest); ok {
				stats.TotalFiles = n
				sawFiles = true
			}
		case strings.HasPrefix(line, "Number of regular files transferred:"):
			rest := strings.TrimSpace(strings.TrimPrefix(line, "Number of regular files transferred:"))
			if n, ok := parseLeadingInt(rest); ok {
				stats.TransferredFiles = n
				sawTransferred = true
			}
		case strings.HasPrefix(line, "Number of files transferred:"):
			rest := strings.TrimSpace(strings.TrimPrefix(line, "Number of files transferred:"))
			if n, ok := parseLeadingInt(rest); ok {
				stats.TransferredFiles = n
				sawTransferred = true
			}
		case strings.HasPrefix(line, "Total file size:"):
			rest := strings.TrimSpace(strings.TrimPrefix(line, "Total file size:"))
			if n, ok := parseLeadingInt(rest); ok {
				stats.TotalBytes = n
				sawTotalBytes = true
			}
		case strings.HasPrefix(line, "Total transferred file size:"):
			rest := strings.TrimSpace(strings.TrimPrefix(line, "Total transferred file size:"))
			if n, ok := parseLeadingInt(rest); ok {
				stats.TransferredBytes = n
			}
		}
	}

	return stats, sawFiles && sawTransferred && sawTotalBytes
}

func parseLabeledCount(s, label string) (int64, bool) {
	idx := strings.Index(s, label)
	if idx < 0 {
		return 0, false
	}
	rest := strings.TrimSpace(s[idx+len(label):])
	return parseLeadingInt(rest)
}

func parseLeadingInt(s string) (int64, bool) {
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return 0, false
	}
	token := strings.TrimRight(fields[0], ",)")
	token = strings.ReplaceAll(token, ",", "")
	n, err := strconv.ParseInt(token, 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

func formatByteSize(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit && exp < 3; n /= unit {
		div *= unit
		exp++
	}
	suffixes := []string{"KB", "MB", "GB", "TB"}
	return fmt.Sprintf("%.1f %s", float64(b)/float64(div), suffixes[exp])
}

func formatRsyncSummary(stats rsyncStats) string {
	if stats.TransferredFiles == 0 {
		return fmt.Sprintf("Workspace up to date (%d file(s), %s total)", stats.TotalFiles, formatByteSize(stats.TotalBytes))
	}
	return fmt.Sprintf("Synced %d of %d file(s) (%s transferred, %s total)",
		stats.TransferredFiles, stats.TotalFiles,
		formatByteSize(stats.TransferredBytes), formatByteSize(stats.TotalBytes))
}
