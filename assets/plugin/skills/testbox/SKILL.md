---
name: testbox
description: Run CI commands against local changes in a real Semaphore environment. Use when the user explicitly wants to test code in Semaphore CI before pushing, reproduce a CI-only failure, or spin up a remote CI environment — e.g. "test before pushing", "try this in CI", "run tests in Semaphore", "run this in a testbox", "reproduce in CI", "spin up CI environment". Do not trigger for routine local test or build requests unless the user asks for CI or testbox.
user-invocable: false
---

# Testbox — Run CI locally in a real Semaphore environment

Testbox creates a Semaphore CI job you can run commands against via SSH. Same machine type, OS image, secrets, and cache as your real pipelines. Zero new infrastructure.

## Workflow

### 1. Warm up (once per session)

```bash
sem-ai testbox warmup --project my-app
```

Returns a testbox ID + SSH info. The VM is ready when the command returns.

Options:
```bash
--machine f1-standard-4       # bigger machine (default: f1-standard-2)
--os-image ubuntu2404          # different OS (default: ubuntu2204)
--duration 45m                 # longer session (default: 30m)
--idle-timeout 10m             # stop if no commands for N minutes (default: 30m)
```

### 2. Run commands (fast — rsync + SSH)

```bash
sem-ai testbox run --id <testbox-id> "go test ./..."
sem-ai testbox run --id <testbox-id> "make build"
sem-ai testbox run --id <testbox-id> "npm test"
```

Each `run` syncs only changed files (rsync checksum), then executes. After first sync, subsequent runs take 1-3 seconds for the sync.

By default, `testbox run` excludes `.git/`, honors `.gitignore` rules, and unconditionally blocks common secret/credential files (`.env*` except `.env.example`/`.env.sample`/`.env.template`, `*.pem`, `*.key`, `*.p12`, `*.pfx`, `id_rsa*`, `id_ed25519*`, `id_ecdsa*`, `.aws/`, `.ssh/`, `.npmrc`, `.netrc`, `.pypirc`). A summary of synced files and any excluded sensitive paths is printed to `stderr`. Pass `--exclude <pattern>` (repeatable) to exclude additional paths, or `--no-gitignore` to skip `.gitignore` rules (`.git/` and sensitive files remain excluded).

### 3. Interactive SSH (optional)

```bash
sem-ai testbox ssh --id <testbox-id>
```

### 4. Stop when done

```bash
sem-ai testbox stop --id <testbox-id>
```

Or let it auto-expire after the duration/idle timeout.

## Best practices for agents

1. **Only warm up and sync when the user wants remote CI execution** (or explicitly asks for a testbox). Do not silently upload a local working tree for routine local test runs.
2. **Reuse the testbox ID** across multiple `run` commands. Don't create a new testbox per test run.
3. **Verify before uploading custom untracked credentials.** Common secret files, `.git/`, and `.gitignore` entries are excluded automatically, but if the workspace contains project-specific untracked secrets, exclude them with `--exclude` or confirm with the user first.
4. **After tests pass in testbox**, push the code. CI will confirm via the real pipeline.
5. **Stop the testbox** when the task is complete to avoid unnecessary billing.

## Typical agent loop

```bash
# Start of task
TESTBOX=$(sem-ai testbox warmup | jq -r '.testbox_id')   # --project auto-detected from origin (pass it only to override)

# Iterate on code
# ... make changes ...
sem-ai testbox run --id $TESTBOX "go test ./..."
# ... fix failures ...
sem-ai testbox run --id $TESTBOX "go test ./..."
# tests pass!

# After tests pass, push and verify in real CI — load the watch-after-push skill
# (it finds the run for your exact commit_sha and watches it).
git push

# Clean up
sem-ai testbox stop --id $TESTBOX
```
