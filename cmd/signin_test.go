package cmd

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/semaphoreio/sem-ai/pkg/client"
	"github.com/semaphoreio/sem-ai/pkg/output"
	"github.com/spf13/viper"
)

// tokenStep is one scripted /cli/token response.
type tokenStep struct {
	status int
	body   string
}

// newDeviceServer serves /cli/device (a fixed device authorization) and /cli/token
// (walking tokenSeq, then repeating the last step). It records how many token
// polls it received.
func newDeviceServer(t *testing.T, tokenSeq []tokenStep) (*httptest.Server, *int64) {
	t.Helper()
	var polls int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cli/device":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{
				"device_code": "dev-code-xyz",
				"user_code": "BCDF-GHJK",
				"verification_uri": "https://id.example.com/device",
				"verification_uri_complete": "https://id.example.com/device?user_code=BCDF-GHJK",
				"expires_in": 1800,
				"interval": 1
			}`)
		case "/cli/token":
			if err := r.ParseForm(); err != nil {
				t.Errorf("failed to parse token form: %v", err)
			}
			if got := r.PostForm.Get("grant_type"); got != deviceGrantType {
				t.Errorf("grant_type = %q, want %q", got, deviceGrantType)
			}
			if got := r.PostForm.Get("device_code"); got != "dev-code-xyz" {
				t.Errorf("device_code = %q, want dev-code-xyz", got)
			}
			n := atomic.AddInt64(&polls, 1) - 1
			step := tokenSeq[len(tokenSeq)-1]
			if int(n) < len(tokenSeq) {
				step = tokenSeq[n]
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(step.status)
			_, _ = io.WriteString(w, step.body)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &polls
}

func newClient(srv *httptest.Server) *cliAuthClient {
	return &cliAuthClient{baseURL: srv.URL, http: srv.Client()}
}

// noSleep is an injectable sleep that does nothing, so polling tests run instantly.
func noSleep(time.Duration) {}

// noBrowser: every device-flow test passes attemptBrowser=false so tests never
// try to open a real browser.
const noBrowser = false

func TestRunDeviceFlow_PendingThenMinted(t *testing.T) {
	srv, polls := newDeviceServer(t, []tokenStep{
		{400, `{"error":"authorization_pending"}`},
		{400, `{"error":"authorization_pending"}`},
		{200, `{"token":"tok-123","host":null,"token_action":"minted"}`},
	})

	tok, err := runDeviceFlow(newClient(srv), io.Discard, noSleep, noBrowser)
	if err != nil {
		t.Fatalf("runDeviceFlow: %v", err)
	}
	if tok.Token != "tok-123" {
		t.Errorf("token = %q, want tok-123", tok.Token)
	}
	if tok.Host != "" {
		t.Errorf("host = %q, want empty (server returns null)", tok.Host)
	}
	if tok.TokenAction != "minted" {
		t.Errorf("token_action = %q, want minted", tok.TokenAction)
	}
	if got := atomic.LoadInt64(polls); got != 3 {
		t.Errorf("token polls = %d, want 3", got)
	}
}

// TestRunDeviceFlow_Rotated covers the existing-account path: the human
// consented to the token reset in the browser and the server reports the
// rotation, which the CLI must surface (it gates --org org creation).
func TestRunDeviceFlow_Rotated(t *testing.T) {
	srv, _ := newDeviceServer(t, []tokenStep{
		{200, `{"token":"tok-rotated","host":null,"token_action":"rotated"}`},
	})

	tok, err := runDeviceFlow(newClient(srv), io.Discard, noSleep, noBrowser)
	if err != nil {
		t.Fatalf("runDeviceFlow: %v", err)
	}
	if tok.Token != "tok-rotated" {
		t.Errorf("token = %q, want tok-rotated", tok.Token)
	}
	if tok.TokenAction != "rotated" {
		t.Errorf("token_action = %q, want rotated", tok.TokenAction)
	}
}

// TestRunDeviceFlow_LegacyServerWithoutTokenAction: a server that omits
// token_action (older guard) must still sign in fine, with the action empty.
func TestRunDeviceFlow_LegacyServerWithoutTokenAction(t *testing.T) {
	srv, _ := newDeviceServer(t, []tokenStep{
		{200, `{"token":"tok-legacy","host":null}`},
	})

	tok, err := runDeviceFlow(newClient(srv), io.Discard, noSleep, noBrowser)
	if err != nil {
		t.Fatalf("runDeviceFlow: %v", err)
	}
	if tok.TokenAction != "" {
		t.Errorf("token_action = %q, want empty for a legacy server", tok.TokenAction)
	}
}

func TestRunDeviceFlow_SlowDownThenSuccess(t *testing.T) {
	srv, _ := newDeviceServer(t, []tokenStep{
		{400, `{"error":"slow_down"}`},
		{200, `{"token":"tok-abc","host":null,"token_action":"minted"}`},
	})

	tok, err := runDeviceFlow(newClient(srv), io.Discard, noSleep, noBrowser)
	if err != nil {
		t.Fatalf("runDeviceFlow: %v", err)
	}
	if tok.Token != "tok-abc" {
		t.Errorf("token = %q, want tok-abc", tok.Token)
	}
}

func TestRunDeviceFlow_AccessDenied(t *testing.T) {
	srv, _ := newDeviceServer(t, []tokenStep{
		{400, `{"error":"access_denied"}`},
	})

	_, err := runDeviceFlow(newClient(srv), io.Discard, noSleep, noBrowser)
	if err == nil {
		t.Fatal("expected error on access_denied")
	}
	if !strings.Contains(err.Error(), "denied") {
		t.Errorf("error = %q, want it to mention denial", err.Error())
	}
	if !strings.Contains(err.Error(), "nothing was changed") {
		t.Errorf("error = %q, want it to reassure nothing changed", err.Error())
	}
}

func TestRunDeviceFlow_ExpiredToken(t *testing.T) {
	srv, _ := newDeviceServer(t, []tokenStep{
		{400, `{"error":"expired_token"}`},
	})

	_, err := runDeviceFlow(newClient(srv), io.Discard, noSleep, noBrowser)
	if err == nil {
		t.Fatal("expected error on expired_token")
	}
	if !strings.Contains(err.Error(), "expired") {
		t.Errorf("error = %q, want it to mention expiry", err.Error())
	}
	if !strings.Contains(err.Error(), "sem-ai signin") {
		t.Errorf("error = %q, want the clean re-prompt to re-run signin", err.Error())
	}
}

func TestRunDeviceFlow_TokenExists(t *testing.T) {
	msg := "This account received an API token while sign-in was in progress. Run `sem-ai signin` again to confirm what to do with it."
	srv, _ := newDeviceServer(t, []tokenStep{
		{409, `{"error":"token_exists","message":"` + msg + `"}`},
	})

	_, err := runDeviceFlow(newClient(srv), io.Discard, noSleep, noBrowser)
	if err == nil {
		t.Fatal("expected error on token_exists")
	}
	if !strings.Contains(err.Error(), "sem-ai signin") {
		t.Errorf("error = %q, want the re-run instruction from the server", err.Error())
	}
}

func TestRunDeviceFlow_UnknownError(t *testing.T) {
	srv, _ := newDeviceServer(t, []tokenStep{
		{400, `{"error":"invalid_grant"}`},
	})

	_, err := runDeviceFlow(newClient(srv), io.Discard, noSleep, noBrowser)
	if err == nil {
		t.Fatal("expected error on invalid_grant")
	}
	if !strings.Contains(err.Error(), "invalid_grant") {
		t.Errorf("error = %q, want invalid_grant", err.Error())
	}
}

// TestRunDeviceFlow_PrintsCodeAndWarning pins the interactive contract: the
// one-time code and the verification URL are always printed, whether or not a
// browser could be opened.
func TestRunDeviceFlow_PrintsCodeAndURL(t *testing.T) {
	srv, _ := newDeviceServer(t, []tokenStep{
		{200, `{"token":"tok-1","host":null,"token_action":"minted"}`},
	})

	var buf strings.Builder
	_, err := runDeviceFlow(newClient(srv), &buf, noSleep, noBrowser)
	if err != nil {
		t.Fatalf("runDeviceFlow: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "BCDF-GHJK") {
		t.Errorf("output should contain the one-time code, got:\n%s", out)
	}
	if !strings.Contains(out, "https://id.example.com/device") {
		t.Errorf("output should contain the verification URL, got:\n%s", out)
	}
}

func TestSaveSigninContext_WritesTokenAndSetsPerms(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, ".sem.yaml")
	if err := os.WriteFile(cfgPath, []byte("{}\n"), 0644); err != nil {
		t.Fatal(err)
	}

	viper.Reset()
	t.Cleanup(viper.Reset)
	viper.SetConfigFile(cfgPath)
	viper.SetConfigType("yaml")
	if err := viper.ReadInConfig(); err != nil {
		t.Fatalf("ReadInConfig: %v", err)
	}

	// Silence the success payload so it doesn't leak into test output.
	output.SetWriters(io.Discard, io.Discard)
	t.Cleanup(func() { output.SetWriters(nil, nil) })

	if err := saveSigninContext("myorg.semaphoreci.com", "secret-token", "minted"); err != nil {
		t.Fatalf("saveSigninContext: %v", err)
	}

	fi, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if perm := fi.Mode().Perm(); perm != 0600 {
		t.Errorf("config perms = %o, want 0600", perm)
	}

	// Read the file back through a fresh viper to confirm the persisted values.
	viper.Reset()
	viper.SetConfigFile(cfgPath)
	viper.SetConfigType("yaml")
	if err := viper.ReadInConfig(); err != nil {
		t.Fatalf("re-read config: %v", err)
	}
	if got := viper.GetString("active-context"); got != "myorg_semaphoreci_com" {
		t.Errorf("active-context = %q, want myorg_semaphoreci_com", got)
	}
	if got := viper.GetString("contexts.myorg_semaphoreci_com.auth.token"); got != "secret-token" {
		t.Errorf("token = %q, want secret-token", got)
	}
	if got := viper.GetString("contexts.myorg_semaphoreci_com.host"); got != "myorg.semaphoreci.com" {
		t.Errorf("host = %q, want myorg.semaphoreci.com", got)
	}
}

func TestIsHeadless(t *testing.T) {
	t.Setenv("SSH_TTY", "")
	t.Setenv("SSH_CONNECTION", "")

	if isHeadless(true) != true {
		t.Error("isHeadless(true) should suppress the browser attempt")
	}

	t.Setenv("SSH_CONNECTION", "10.0.0.1 22 10.0.0.2 2222")
	if !isHeadless(false) {
		t.Error("isHeadless should detect an SSH session")
	}
}

// TestIsHeadless_NoTTYSkipsBrowser covers the "skips when it should" side of
// the no-TTY signal: a non-interactive session (piped, run from a script,
// headless automation) means nobody sees a browser window, so signin should
// not try to open one.
func TestIsHeadless_NoTTYSkipsBrowser(t *testing.T) {
	t.Setenv("SSH_TTY", "")
	t.Setenv("SSH_CONNECTION", "")
	t.Setenv("DISPLAY", "not-empty")
	t.Setenv("WAYLAND_DISPLAY", "")

	orig := stderrIsTTY
	stderrIsTTY = func() bool { return false }
	t.Cleanup(func() { stderrIsTTY = orig })

	if !isHeadless(false) {
		t.Error("isHeadless should be true when there's no interactive terminal")
	}
}

// TestIsHeadless_InteractiveDesktopOpensBrowser covers the "works when it
// should" side: a real interactive desktop session (TTY, no SSH, a display)
// must keep the browser convenience — the no-TTY signal must not regress it.
func TestIsHeadless_InteractiveDesktopOpensBrowser(t *testing.T) {
	t.Setenv("SSH_TTY", "")
	t.Setenv("SSH_CONNECTION", "")
	t.Setenv("DISPLAY", "not-empty")
	t.Setenv("WAYLAND_DISPLAY", "")

	orig := stderrIsTTY
	stderrIsTTY = func() bool { return true }
	t.Cleanup(func() { stderrIsTTY = orig })

	if isHeadless(false) {
		t.Error("isHeadless should be false for an interactive desktop session")
	}
}

// ── --browser: forcing the browser open ──────────────────────────────────────

// noTTYHeadlessEnv simulates the agent-driving-the-CLI environment: no SSH,
// a display present, but stderr is not a TTY, so the heuristic says headless.
func noTTYHeadlessEnv(t *testing.T) {
	t.Helper()
	t.Setenv("SSH_TTY", "")
	t.Setenv("SSH_CONNECTION", "")
	t.Setenv("DISPLAY", "not-empty")
	t.Setenv("WAYLAND_DISPLAY", "")

	orig := stderrIsTTY
	stderrIsTTY = func() bool { return false }
	t.Cleanup(func() { stderrIsTTY = orig })
}

// TestShouldAttemptBrowser_ForceWinsOverHeuristic covers the working
// direction: --browser forces the attempt even when the environment reads as
// headless (the exact agent-native case the flag exists for).
func TestShouldAttemptBrowser_ForceWinsOverHeuristic(t *testing.T) {
	noTTYHeadlessEnv(t)

	if !shouldAttemptBrowser(true, false) {
		t.Error("--browser should force the attempt despite a headless-looking environment")
	}
}

// TestShouldAttemptBrowser_DefaultStillSkips covers the failing-correctly
// direction: without --browser the headless heuristic keeps suppressing the
// attempt, and --headless still forces it off on a real desktop.
func TestShouldAttemptBrowser_DefaultStillSkips(t *testing.T) {
	noTTYHeadlessEnv(t)

	if shouldAttemptBrowser(false, false) {
		t.Error("without --browser, a no-TTY environment must still skip the browser")
	}

	// Interactive desktop, but --headless set: stays off.
	orig := stderrIsTTY
	stderrIsTTY = func() bool { return true }
	t.Cleanup(func() { stderrIsTTY = orig })

	if shouldAttemptBrowser(false, true) {
		t.Error("--headless must keep suppressing the browser on an interactive desktop")
	}
}

// TestRunDeviceFlow_ForcedBrowserOpens pins the plumbing below the flag: with
// the attempt forced on, openBrowser is called with the verification URL and
// the output uses the "Opened ..." wording.
func TestRunDeviceFlow_ForcedBrowserOpens(t *testing.T) {
	srv, _ := newDeviceServer(t, []tokenStep{
		{200, `{"token":"tok-1","host":null,"token_action":"minted"}`},
	})

	var openedURL string
	orig := openBrowser
	openBrowser = func(url string) error {
		openedURL = url
		return nil
	}
	t.Cleanup(func() { openBrowser = orig })

	var buf strings.Builder
	_, err := runDeviceFlow(newClient(srv), &buf, noSleep, true)
	if err != nil {
		t.Fatalf("runDeviceFlow: %v", err)
	}

	if openedURL != "https://id.example.com/device?user_code=BCDF-GHJK" {
		t.Errorf("openBrowser called with %q, want the complete verification URL", openedURL)
	}
	if !strings.Contains(buf.String(), "Opened https://id.example.com/device in your browser.") {
		t.Errorf("output should use the opened-browser wording, got:\n%s", buf.String())
	}
}

// TestRunDeviceFlow_NoAttemptKeepsManualWording: with the attempt off,
// openBrowser is never called and the manual wording is printed.
func TestRunDeviceFlow_NoAttemptKeepsManualWording(t *testing.T) {
	srv, _ := newDeviceServer(t, []tokenStep{
		{200, `{"token":"tok-1","host":null,"token_action":"minted"}`},
	})

	called := false
	orig := openBrowser
	openBrowser = func(string) error {
		called = true
		return nil
	}
	t.Cleanup(func() { openBrowser = orig })

	var buf strings.Builder
	_, err := runDeviceFlow(newClient(srv), &buf, noSleep, noBrowser)
	if err != nil {
		t.Fatalf("runDeviceFlow: %v", err)
	}

	if called {
		t.Error("openBrowser must not be called when the attempt is off")
	}
	if !strings.Contains(buf.String(), "Open https://id.example.com/device in a browser and enter the code.") {
		t.Errorf("output should use the manual wording, got:\n%s", buf.String())
	}
}

// TestSignin_BrowserConflictsWithHeadless confirms the contradictory combo
// fails fast in RunE, before any network call.
func TestSignin_BrowserConflictsWithHeadless(t *testing.T) {
	output.SetWriters(io.Discard, io.Discard)
	t.Cleanup(func() { output.SetWriters(nil, nil) })

	signinForceBrowser = true
	signinForceDevice = true
	t.Cleanup(func() { signinForceBrowser, signinForceDevice = false, false })

	err := signinCmd.RunE(signinCmd, []string{"me.example.com"})
	if err == nil {
		t.Fatal("expected error when --browser is combined with --headless")
	}
	if !strings.Contains(err.Error(), "--browser") || !strings.Contains(err.Error(), "--headless") {
		t.Errorf("error = %q, want it to name both flags", err.Error())
	}
}

// ── validateHost ──────────────────────────────────────────────────────────────

func TestValidateHost_AcceptsBareHostnames(t *testing.T) {
	for _, host := range []string{
		"me.semaphoreci.com",
		"id.semaphoreci.com",
		"localhost",
		"my-onprem.example.com",
		"a.b-c.d",
	} {
		if err := validateHost("host", host); err != nil {
			t.Errorf("validateHost(%q) = %v, want nil", host, err)
		}
	}
}

func TestValidateHost_RejectsNonHostnames(t *testing.T) {
	for _, host := range []string{
		"",
		"victim@evil.com",
		"evil.com/x@real.com",
		"evil.com:8080",
		"https://evil.com",
		"evil.com/path",
		"evil.com?q=1",
		"evil com",
		"-leadinghyphen.com",
		strings.Repeat("a", 254),
	} {
		if err := validateHost("host", host); err == nil {
			t.Errorf("validateHost(%q) = nil, want error", host)
		}
	}
}

// TestSignin_RejectsBadHostArg confirms the fast, before-any-network-call
// guard is actually wired into RunE for the positional [host] argument.
func TestSignin_RejectsBadHostArg(t *testing.T) {
	output.SetWriters(io.Discard, io.Discard)
	t.Cleanup(func() { output.SetWriters(nil, nil) })

	err := signinCmd.RunE(signinCmd, []string{"victim@evil.com"})
	if err == nil {
		t.Fatal("expected error for a host containing userinfo")
	}
	if !strings.Contains(err.Error(), "not a valid hostname") {
		t.Errorf("error = %q, want it to mention invalid hostname", err.Error())
	}
}

// TestSignin_RejectsBadIDHostFlag confirms --id-host, which feeds the
// CLI-auth base URL directly, is validated too.
func TestSignin_RejectsBadIDHostFlag(t *testing.T) {
	output.SetWriters(io.Discard, io.Discard)
	t.Cleanup(func() { output.SetWriters(nil, nil) })

	signinIDHost = "attacker.com/x@real.com"
	t.Cleanup(func() { signinIDHost = "" })

	err := signinCmd.RunE(signinCmd, []string{"me.example.com"})
	if err == nil {
		t.Fatal("expected error for a malformed --id-host")
	}
	if !strings.Contains(err.Error(), "--id-host") {
		t.Errorf("error = %q, want it to mention --id-host", err.Error())
	}
}

// TestSignin_RejectsBadOrgHostFlag confirms --org-host, which becomes the
// saved context host for future URL construction, is validated too.
func TestSignin_RejectsBadOrgHostFlag(t *testing.T) {
	output.SetWriters(io.Discard, io.Discard)
	t.Cleanup(func() { output.SetWriters(nil, nil) })

	signinOrgName = "myorg"
	signinOrgHost = "evil.com:8080"
	t.Cleanup(func() { signinOrgName, signinOrgHost = "", "" })

	err := signinCmd.RunE(signinCmd, []string{"me.example.com"})
	if err == nil {
		t.Fatal("expected error for a malformed --org-host")
	}
	if !strings.Contains(err.Error(), "--org-host") {
		t.Errorf("error = %q, want it to mention --org-host", err.Error())
	}
}

// ── resolveSigninHosts ────────────────────────────────────────────────────────

// TestResolveSigninHosts covers both directions of host resolution: every
// legitimate arg/flag combo resolves to the right (host, authHost), and the
// one dangerous combo (--id-host with no [host]) is rejected before any
// network call, so the token can never be minted against a custom id host and
// then stored under the Semaphore Cloud default context.
func TestResolveSigninHosts(t *testing.T) {
	// Positive: bare signin defaults to Semaphore Cloud for both hosts.
	if host, authHost, err := resolveSigninHosts(nil, ""); err != nil ||
		host != defaultSigninHost || authHost != defaultSigninIDHost {
		t.Errorf("bare signin = (%q, %q, %v), want (%q, %q, nil)",
			host, authHost, err, defaultSigninHost, defaultSigninIDHost)
	}

	// Positive: explicit [host], no --id-host — the id host falls back to [host].
	if host, authHost, err := resolveSigninHosts([]string{"onprem.example.com"}, ""); err != nil ||
		host != "onprem.example.com" || authHost != "onprem.example.com" {
		t.Errorf("explicit host = (%q, %q, %v), want (onprem.example.com, onprem.example.com, nil)",
			host, authHost, err)
	}

	// Positive: explicit [host] AND --id-host — the token is stored under [host].
	if host, authHost, err := resolveSigninHosts([]string{"somehost.example.com"}, "id.example.com"); err != nil ||
		host != "somehost.example.com" || authHost != "id.example.com" {
		t.Errorf("host + id-host = (%q, %q, %v), want (somehost.example.com, id.example.com, nil)",
			host, authHost, err)
	}

	// Negative: --id-host with no [host] must error, before any network call,
	// rather than silently storing the token under me.semaphoreci.com.
	_, _, err := resolveSigninHosts(nil, "id.example.com")
	if err == nil {
		t.Fatal("expected error for --id-host without [host]")
	}
	if !strings.Contains(err.Error(), "--id-host") {
		t.Errorf("error = %q, want it to mention --id-host", err.Error())
	}
}

// TestSignin_IDHostWithoutHost confirms the guard is wired into RunE: an
// --id-host with no positional [host] fails fast, before any device flow runs.
func TestSignin_IDHostWithoutHost(t *testing.T) {
	output.SetWriters(io.Discard, io.Discard)
	t.Cleanup(func() { output.SetWriters(nil, nil) })

	signinIDHost = "id.example.com"
	t.Cleanup(func() { signinIDHost = "" })

	err := signinCmd.RunE(signinCmd, []string{})
	if err == nil {
		t.Fatal("expected error for --id-host without [host]")
	}
	if !strings.Contains(err.Error(), "--id-host") {
		t.Errorf("error = %q, want it to mention --id-host", err.Error())
	}
}

// ── signin command wiring ────────────────────────────────────────────────────

func TestSigninCmd_UseAliasesAndArgs(t *testing.T) {
	if signinCmd.Use != "signin [host]" {
		t.Errorf("Use = %q, want \"signin [host]\"", signinCmd.Use)
	}
	// signup and login converge on the same flow, as aliases.
	for _, alias := range []string{"signup", "login"} {
		if !signinCmd.HasAlias(alias) {
			t.Errorf("signin should have alias %q", alias)
		}
	}
	// Registered under root.
	found := false
	for _, c := range rootCmd.Commands() {
		if c.Name() == "signin" {
			found = true
			break
		}
	}
	if !found {
		t.Error("signin command is not registered on rootCmd")
	}
	// `connect` stays its own command — the manual-token path is untouched.
	for _, c := range rootCmd.Commands() {
		if c.Name() == "connect" && c.HasAlias("signin") {
			t.Error("connect must not alias signin")
		}
	}
	// Host is optional (defaults to Semaphore Cloud); zero or one arg is valid.
	if err := signinCmd.Args(signinCmd, []string{}); err != nil {
		t.Errorf("unexpected error with zero args (should default to prod): %v", err)
	}
	if err := signinCmd.Args(signinCmd, []string{"me.example.com"}); err != nil {
		t.Errorf("unexpected error with one arg: %v", err)
	}
	if err := signinCmd.Args(signinCmd, []string{"a", "b"}); err == nil {
		t.Error("expected error with two args")
	}
}

// TestSigninCmd_DefaultHosts pins the Semaphore Cloud defaults used when signin
// runs with no [host].
func TestSigninCmd_DefaultHosts(t *testing.T) {
	if defaultSigninHost != "me.semaphoreci.com" {
		t.Errorf("defaultSigninHost = %q, want me.semaphoreci.com", defaultSigninHost)
	}
	if defaultSigninIDHost != "id.semaphoreci.com" {
		t.Errorf("defaultSigninIDHost = %q, want id.semaphoreci.com", defaultSigninIDHost)
	}
	// Both defaults must survive the host validator (no scheme/port/userinfo).
	if err := validateHost("host", defaultSigninHost); err != nil {
		t.Errorf("defaultSigninHost rejected by validateHost: %v", err)
	}
	if err := validateHost("--id-host", defaultSigninIDHost); err != nil {
		t.Errorf("defaultSigninIDHost rejected by validateHost: %v", err)
	}
}

// TestSignin_OrgWithoutOrgHost checks the fast fail-before-network guard: --org
// without --org-host must error immediately, before any auth flow runs.
func TestSignin_OrgWithoutOrgHost(t *testing.T) {
	output.SetWriters(io.Discard, io.Discard)
	t.Cleanup(func() { output.SetWriters(nil, nil) })

	signinOrgName = "myorg"
	signinOrgHost = ""
	t.Cleanup(func() { signinOrgName, signinOrgHost = "", "" })

	err := signinCmd.RunE(signinCmd, []string{"me.example.com"})
	if err == nil {
		t.Fatal("expected error when --org is set without --org-host")
	}
	if !strings.Contains(err.Error(), "--org-host") {
		t.Errorf("error = %q, want it to mention --org-host", err.Error())
	}
}

// ── first-org creation (--org) ───────────────────────────────────────────────

// newOrgServer serves POST /api/v1alpha/organizations with a fixed status/body
// and records the last request's auth header and decoded JSON body.
func newOrgServer(t *testing.T, status int, body string) (*httptest.Server, *orgRequestCapture) {
	t.Helper()
	cap := &orgRequestCapture{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1alpha/organizations" {
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(404)
			return
		}
		if r.Method != "POST" {
			t.Errorf("method = %s, want POST", r.Method)
		}
		atomic.AddInt64(&cap.calls, 1)
		cap.auth = r.Header.Get("Authorization")
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &cap.body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv, cap
}

type orgRequestCapture struct {
	calls int64
	auth  string
	body  map[string]string
}

// setupConfig points viper at a fresh temp config file and silences output.
func setupConfig(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, ".sem.yaml")
	if err := os.WriteFile(cfgPath, []byte("{}\n"), 0644); err != nil {
		t.Fatal(err)
	}
	viper.Reset()
	t.Cleanup(viper.Reset)
	viper.SetConfigFile(cfgPath)
	viper.SetConfigType("yaml")
	if err := viper.ReadInConfig(); err != nil {
		t.Fatalf("ReadInConfig: %v", err)
	}
	output.SetWriters(io.Discard, io.Discard)
	t.Cleanup(func() { output.SetWriters(nil, nil) })
	// Token probes never leave the test process: unless a test installs a
	// server, every probe fails like an unreachable host.
	setProbeTransport(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("no network in tests")
	}))
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func setProbeTransport(t *testing.T, rt http.RoundTripper) {
	t.Helper()
	prev := probeHTTPClient
	probeHTTPClient = &http.Client{Transport: rt, Timeout: 5 * time.Second}
	t.Cleanup(func() { probeHTTPClient = prev })
}

func TestCreateFirstOrg_Success(t *testing.T) {
	setupConfig(t)
	srv, cap := newOrgServer(t, 200, `{"organization_id":"org-123","name":"myorg","username":"myorg"}`)

	err := createFirstOrg(srv.Client(), srv.URL, "acct-token", "myorg", "myorg.semaphoreci.com", io.Discard)
	if err != nil {
		t.Fatalf("createFirstOrg: %v", err)
	}

	// Request shape: token auth + username in body.
	if cap.auth != "Token acct-token" {
		t.Errorf("Authorization = %q, want \"Token acct-token\"", cap.auth)
	}
	if cap.body["username"] != "myorg" {
		t.Errorf("request username = %q, want myorg", cap.body["username"])
	}

	// New org context is stored and active.
	if got := viper.GetString("active-context"); got != "myorg_semaphoreci_com" {
		t.Errorf("active-context = %q, want myorg_semaphoreci_com", got)
	}
	if got := viper.GetString("contexts.myorg_semaphoreci_com.auth.token"); got != "acct-token" {
		t.Errorf("org token = %q, want acct-token", got)
	}
	if got := viper.GetString("contexts.myorg_semaphoreci_com.host"); got != "myorg.semaphoreci.com" {
		t.Errorf("org host = %q, want myorg.semaphoreci.com", got)
	}
}

// TestCreateFirstOrg_FailurePreservesAccount confirms a create failure is
// surfaced clearly and does NOT roll back the already-saved account context.
func TestCreateFirstOrg_FailurePreservesAccount(t *testing.T) {
	setupConfig(t)

	// Pre-existing account context, active — as signin would have saved it.
	if _, err := writeContext("me.example.com", "acct-token", true); err != nil {
		t.Fatal(err)
	}

	srv, _ := newOrgServer(t, 422, `"Organization name is already taken"`)

	err := createFirstOrg(srv.Client(), srv.URL, "acct-token", "myorg", "myorg.semaphoreci.com", io.Discard)
	if err == nil {
		t.Fatal("expected error on org-create failure")
	}
	if !strings.Contains(err.Error(), "already taken") {
		t.Errorf("error = %q, want it to surface the server message", err.Error())
	}

	// Account context is intact and still active; org context was not created.
	if got := viper.GetString("active-context"); got != "me_example_com" {
		t.Errorf("active-context = %q, want me_example_com (account preserved)", got)
	}
	if got := viper.GetString("contexts.me_example_com.auth.token"); got != "acct-token" {
		t.Errorf("account token = %q, want acct-token", got)
	}
	if got := viper.GetString("contexts.myorg_semaphoreci_com.host"); got != "" {
		t.Errorf("org context should not exist, got host = %q", got)
	}
}

// ── finishSignin: org creation gating on token_action ───────────────────────

// TestFinishSignin_MintedCreatesOrg covers the legitimate new-account path:
// a minted token with --org creates the org and activates its context.
func TestFinishSignin_MintedCreatesOrg(t *testing.T) {
	setupConfig(t)
	srv, cap := newOrgServer(t, 200, `{"organization_id":"org-1","name":"myorg","username":"myorg"}`)

	tok := &tokenResp{Token: "acct-token", TokenAction: "minted"}
	err := finishSignin(tok, "me.example.com", "myorg", "myorg.example.com", srv.Client(), srv.URL, io.Discard)
	if err != nil {
		t.Fatalf("finishSignin: %v", err)
	}

	if got := atomic.LoadInt64(&cap.calls); got != 1 {
		t.Errorf("org create calls = %d, want 1", got)
	}
	if got := viper.GetString("active-context"); got != "myorg_example_com" {
		t.Errorf("active-context = %q, want myorg_example_com", got)
	}
	// The account context was saved too, before the org call.
	if got := viper.GetString("contexts.me_example_com.auth.token"); got != "acct-token" {
		t.Errorf("account token = %q, want acct-token", got)
	}
}

// TestFinishSignin_LegacyServerCreatesOrg: an empty token_action (older guard,
// which only ever minted) must not lose the --org convenience.
func TestFinishSignin_LegacyServerCreatesOrg(t *testing.T) {
	setupConfig(t)
	srv, cap := newOrgServer(t, 200, `{"organization_id":"org-1","name":"myorg","username":"myorg"}`)

	tok := &tokenResp{Token: "acct-token"}
	err := finishSignin(tok, "me.example.com", "myorg", "myorg.example.com", srv.Client(), srv.URL, io.Discard)
	if err != nil {
		t.Fatalf("finishSignin: %v", err)
	}
	if got := atomic.LoadInt64(&cap.calls); got != 1 {
		t.Errorf("org create calls = %d, want 1", got)
	}
}

// TestFinishSignin_RotatedSkipsOrg covers the fail-correctly direction of the
// gate: an existing account (token rotated) signs in fine, but --org is
// skipped with a note and no create request is ever sent.
func TestFinishSignin_RotatedSkipsOrg(t *testing.T) {
	setupConfig(t)
	srv, cap := newOrgServer(t, 200, `{"organization_id":"org-1","name":"myorg","username":"myorg"}`)
	newOrgListServer(t, 200, `[{"organization_id":"org-1","name":"Myorg","username":"myorg","created_at":"2024-01-01T00:00:00Z"}]`)

	var note strings.Builder
	tok := &tokenResp{Token: "acct-token", TokenAction: "rotated"}
	err := finishSignin(tok, "me.example.com", "myorg", "myorg.example.com", srv.Client(), srv.URL, &note)
	if err != nil {
		t.Fatalf("finishSignin: %v", err)
	}

	if got := atomic.LoadInt64(&cap.calls); got != 0 {
		t.Errorf("org create calls = %d, want 0 (existing account)", got)
	}
	if !strings.Contains(note.String(), "skipping organization creation") {
		t.Errorf("expected a skip note, got: %q", note.String())
	}
	// The sign-in itself completed: account context saved with the new token.
	if got := viper.GetString("contexts.me_example_com.auth.token"); got != "acct-token" {
		t.Errorf("account token = %q, want acct-token", got)
	}
	// Org creation was skipped, but the user's existing org is discovered and
	// activated with the new token, so the next command does not 401.
	if got := viper.GetString("active-context"); got != "myorg_example_com" {
		t.Errorf("active-context = %q, want myorg_example_com", got)
	}
	if got := viper.GetString("contexts.myorg_example_com.auth.token"); got != "acct-token" {
		t.Errorf("org token = %q, want acct-token", got)
	}
}

// TestFinishSignin_RotatedOrgFlagRefreshesOldOrgContexts: `signin --org` by an
// existing account whose org contexts hold the reset token ends with the org
// context on the new token and active, not the account host.
func TestFinishSignin_RotatedOrgFlagRefreshesOldOrgContexts(t *testing.T) {
	setupConfig(t)
	for _, h := range []string{"me.example.com", "acme.example.com"} {
		if _, err := writeContext(h, "old-token", h == "me.example.com"); err != nil {
			t.Fatal(err)
		}
	}
	// The server still accepts the old token (auth cache).
	srv, cap := newOrgServer(t, 200, `{"organization_id":"x","name":"x","username":"x"}`)
	newTokenOrgServer(t, acmeOrgList, live("acct-token", "old-token"))

	tok := &tokenResp{Token: "acct-token", TokenAction: "rotated"}
	if err := finishSignin(tok, "me.example.com", "newco", "newco.example.com", srv.Client(), srv.URL, io.Discard); err != nil {
		t.Fatalf("finishSignin: %v", err)
	}
	if got := atomic.LoadInt64(&cap.calls); got != 0 {
		t.Errorf("org create calls = %d, want 0", got)
	}
	assertTokens(t, map[string]string{"me_example_com": "acct-token", "acme_example_com": "acct-token"})
	if got := viper.GetString("active-context"); got != "acme_example_com" {
		t.Errorf("active-context = %q, want acme_example_com", got)
	}
}

// --- finishSignin: no --org populates org contexts ---

// newOrgListServer serves GET /api/v1alpha/organizations with a fixed
// status/body and records the last request's method, path, and auth header.
// pkg/client is pointed at it via SetBaseURLForTest.
func newOrgListServer(t *testing.T, status int, body string) *orgListCapture {
	t.Helper()
	cap := &orgListCapture{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&cap.calls, 1)
		cap.method = r.Method
		cap.path = r.URL.Path
		cap.auth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)

	client.SetBaseURLForTest(srv.URL)
	t.Cleanup(func() { client.SetBaseURLForTest("") })
	return cap
}

type orgListCapture struct {
	calls  int64
	method string
	path   string
	auth   string
}

// TestFinishSignin_NoOrg_OneOrg: the plain path (no --org) now lists the user's
// orgs and activates the sole org context (host <username>.<domain>), NOT the
// account host. Covers an existing account re-signing in (rotated).
func TestFinishSignin_NoOrg_OneOrg(t *testing.T) {
	for _, action := range []string{"minted", "rotated", ""} {
		t.Run("action="+action, func(t *testing.T) {
			setupConfig(t)
			cap := newOrgListServer(t, 200,
				`[{"organization_id":"org-1","name":"Acme","username":"acme","created_at":"2024-01-01T00:00:00Z"}]`)

			tok := &tokenResp{Token: "acct-token", TokenAction: action}
			if err := finishSignin(tok, "me.example.com", "", "", nil, "", io.Discard); err != nil {
				t.Fatalf("finishSignin: %v", err)
			}

			// The org list endpoint was called with the account token.
			if got := atomic.LoadInt64(&cap.calls); got != 1 {
				t.Errorf("org-list calls = %d, want 1", got)
			}
			if cap.method != "GET" || cap.path != "/api/v1alpha/organizations" {
				t.Errorf("request = %s %s, want GET /api/v1alpha/organizations", cap.method, cap.path)
			}
			if cap.auth != "Token acct-token" {
				t.Errorf("Authorization = %q, want \"Token acct-token\"", cap.auth)
			}

			// Active context is the ORG host, not me.*: this is the fix.
			if got := viper.GetString("active-context"); got != "acme_example_com" {
				t.Errorf("active-context = %q, want acme_example_com", got)
			}
			if got := viper.GetString("contexts.acme_example_com.host"); got != "acme.example.com" {
				t.Errorf("org host = %q, want acme.example.com", got)
			}
			if got := viper.GetString("contexts.acme_example_com.auth.token"); got != "acct-token" {
				t.Errorf("org token = %q, want acct-token (account token reused)", got)
			}
			// The account context is still saved (as the token's home).
			if got := viper.GetString("contexts.me_example_com.auth.token"); got != "acct-token" {
				t.Errorf("account token = %q, want acct-token", got)
			}
		})
	}
}

// TestFinishSignin_NoOrg_MultipleOrgs: all org contexts are written and the
// most-recently-created one is activated, with a switch hint printed.
func TestFinishSignin_NoOrg_MultipleOrgs(t *testing.T) {
	setupConfig(t)
	newOrgListServer(t, 200, `[
		{"organization_id":"org-old","name":"Old","username":"old","created_at":"2020-01-01T00:00:00Z"},
		{"organization_id":"org-new","name":"New","username":"new","created_at":"2024-06-01T00:00:00Z"}
	]`)

	var note strings.Builder
	tok := &tokenResp{Token: "acct-token", TokenAction: "rotated"}
	if err := finishSignin(tok, "me.example.com", "", "", nil, "", &note); err != nil {
		t.Fatalf("finishSignin: %v", err)
	}

	// Both org contexts exist.
	if got := viper.GetString("contexts.old_example_com.host"); got != "old.example.com" {
		t.Errorf("old org host = %q, want old.example.com", got)
	}
	if got := viper.GetString("contexts.new_example_com.host"); got != "new.example.com" {
		t.Errorf("new org host = %q, want new.example.com", got)
	}
	// The most-recently-created org is active.
	if got := viper.GetString("active-context"); got != "new_example_com" {
		t.Errorf("active-context = %q, want new_example_com (most recent)", got)
	}
	// The user is told how to switch.
	if !strings.Contains(note.String(), "context switch") {
		t.Errorf("expected a switch hint, got: %q", note.String())
	}
}

// TestFinishSignin_NoOrg_ReSigninKeepsActiveContext: on a re-signin (a context
// for one of the account's orgs is already active), a no-org signin must NOT
// switch the active context to the most-recently-created org. It refreshes
// every org's token but leaves the active org exactly where the user had it.
func TestFinishSignin_NoOrg_ReSigninKeepsActiveContext(t *testing.T) {
	setupConfig(t)

	// Pre-existing state: the user was already active on the OLDER org with a
	// stale token, as a prior signin would have left it (the account context
	// holds the same token).
	if _, err := writeContext("me.example.com", "stale-token", false); err != nil {
		t.Fatal(err)
	}
	if _, err := writeContext("old.example.com", "stale-token", true); err != nil {
		t.Fatal(err)
	}
	if got := viper.GetString("active-context"); got != "old_example_com" {
		t.Fatalf("precondition: active-context = %q, want old_example_com", got)
	}

	// stale-token was revoked by this sign-in, so the server rejects it.
	newTokenOrgServer(t, `[
		{"organization_id":"org-old","name":"Old","username":"old","created_at":"2020-01-01T00:00:00Z"},
		{"organization_id":"org-new","name":"New","username":"new","created_at":"2024-06-01T00:00:00Z"}
	]`, live("acct-token"))

	var note strings.Builder
	tok := &tokenResp{Token: "acct-token", TokenAction: "rotated"}
	if err := finishSignin(tok, "me.example.com", "", "", nil, "", &note); err != nil {
		t.Fatalf("finishSignin: %v", err)
	}

	// The active context is UNCHANGED: still the older org, NOT retargeted to
	// the most-recently-created one. This is the fix.
	if got := viper.GetString("active-context"); got != "old_example_com" {
		t.Errorf("active-context = %q, want old_example_com (re-signin must not switch)", got)
	}
	// Both org contexts exist and their tokens were refreshed to the new one.
	if got := viper.GetString("contexts.old_example_com.auth.token"); got != "acct-token" {
		t.Errorf("old org token = %q, want acct-token (refreshed on re-auth)", got)
	}
	if got := viper.GetString("contexts.new_example_com.auth.token"); got != "acct-token" {
		t.Errorf("new org token = %q, want acct-token", got)
	}
	if got := viper.GetString("contexts.new_example_com.host"); got != "new.example.com" {
		t.Errorf("new org host = %q, want new.example.com", got)
	}
	// The user is told the active context was left alone.
	if !strings.Contains(note.String(), "unchanged") {
		t.Errorf("expected a note that the active context was kept, got: %q", note.String())
	}
}

// TestFinishSignin_NoOrg_ZeroOrgs: an account with no orgs is handled
// gracefully: account context saved and active, a clear message, no crash.
func TestFinishSignin_NoOrg_ZeroOrgs(t *testing.T) {
	setupConfig(t)
	newOrgListServer(t, 200, `[]`)

	var note strings.Builder
	tok := &tokenResp{Token: "acct-token", TokenAction: "minted"}
	if err := finishSignin(tok, "me.example.com", "", "", nil, "", &note); err != nil {
		t.Fatalf("finishSignin: %v", err)
	}

	if got := viper.GetString("active-context"); got != "me_example_com" {
		t.Errorf("active-context = %q, want me_example_com (no orgs to activate)", got)
	}
	if got := viper.GetString("contexts.me_example_com.auth.token"); got != "acct-token" {
		t.Errorf("account token = %q, want acct-token", got)
	}
	if !strings.Contains(note.String(), "not a member of any organization") {
		t.Errorf("expected a no-orgs message, got: %q", note.String())
	}
}

// TestFinishSignin_NoOrg_ListErrorFallsBackToAccount: if org discovery fails,
// the sign-in still succeeds: the account context is saved and active, with a
// clear pointer to connect/context switch, and the command does not error.
func TestFinishSignin_NoOrg_ListErrorFallsBackToAccount(t *testing.T) {
	setupConfig(t)
	// 401 is not retried, so this is fast and deterministic.
	newOrgListServer(t, 401, `"unauthorized"`)

	var note strings.Builder
	tok := &tokenResp{Token: "acct-token", TokenAction: "rotated"}
	if err := finishSignin(tok, "me.example.com", "", "", nil, "", &note); err != nil {
		t.Fatalf("finishSignin should not fail when org discovery fails: %v", err)
	}

	if got := viper.GetString("active-context"); got != "me_example_com" {
		t.Errorf("active-context = %q, want me_example_com (fallback)", got)
	}
	if got := viper.GetString("contexts.me_example_com.auth.token"); got != "acct-token" {
		t.Errorf("account token = %q, want acct-token", got)
	}
	if !strings.Contains(note.String(), "could not list your organizations") {
		t.Errorf("expected a fallback message, got: %q", note.String())
	}
}

// TestFinishSignin_OrgFlagPathUnchanged: the explicit --org create path must be
// unaffected by the no-org org-population change: it still creates the org and
// activates it, and never calls the org-list endpoint.
func TestFinishSignin_OrgFlagPathUnchanged(t *testing.T) {
	setupConfig(t)
	// If the --org path wrongly hit pkg/client, this would 500; it must not.
	newOrgListServer(t, 500, `"should not be called"`)
	srv, cap := newOrgServer(t, 200, `{"organization_id":"org-1","name":"myorg","username":"myorg"}`)

	tok := &tokenResp{Token: "acct-token", TokenAction: "minted"}
	if err := finishSignin(tok, "me.example.com", "myorg", "myorg.example.com", srv.Client(), srv.URL, io.Discard); err != nil {
		t.Fatalf("finishSignin: %v", err)
	}

	if got := atomic.LoadInt64(&cap.calls); got != 1 {
		t.Errorf("org create calls = %d, want 1", got)
	}
	if got := viper.GetString("active-context"); got != "myorg_example_com" {
		t.Errorf("active-context = %q, want myorg_example_com", got)
	}
}

// TestFinishSignin_NoOrg_KeepsForeignToken: an org context holding a token that
// did not come from a previous sign-in (a service account, a token added with
// `connect`) is left alone. The other orgs are still written and the user is
// told which context was kept.
func TestFinishSignin_NoOrg_KeepsForeignToken(t *testing.T) {
	setupConfig(t)
	if _, err := writeContext("acme.example.com", "sa-token", false); err != nil {
		t.Fatal(err)
	}
	newOrgListServer(t, 200, `[
		{"organization_id":"org-1","name":"Acme","username":"acme","created_at":"2024-06-01T00:00:00Z"},
		{"organization_id":"org-2","name":"Beta","username":"beta","created_at":"2020-01-01T00:00:00Z"}
	]`)

	var note strings.Builder
	tok := &tokenResp{Token: "acct-token", TokenAction: "rotated"}
	if err := finishSignin(tok, "me.example.com", "", "", nil, "", &note); err != nil {
		t.Fatalf("finishSignin: %v", err)
	}

	if got := viper.GetString("contexts.acme_example_com.auth.token"); got != "sa-token" {
		t.Errorf("acme token = %q, want sa-token (must not be overwritten)", got)
	}
	if got := viper.GetString("contexts.beta_example_com.auth.token"); got != "acct-token" {
		t.Errorf("beta token = %q, want acct-token", got)
	}
	// The newest org (acme) kept another account's token, so the newest org
	// that got the new token (beta) is activated instead.
	if got := viper.GetString("active-context"); got != "beta_example_com" {
		t.Errorf("active-context = %q, want beta_example_com", got)
	}
	if !strings.Contains(note.String(), "Kept the existing token") {
		t.Errorf("expected a kept-token note, got: %q", note.String())
	}
}

// TestFinishSignin_NoOrg_RefreshesPreviousSigninToken: an org context holding
// the token a previous sign-in stored, now revoked, is refreshed with the new
// token, with no kept-token note.
func TestFinishSignin_NoOrg_RefreshesPreviousSigninToken(t *testing.T) {
	setupConfig(t)
	if _, err := writeContext("me.example.com", "old-token", true); err != nil {
		t.Fatal(err)
	}
	if _, err := writeContext("acme.example.com", "old-token", false); err != nil {
		t.Fatal(err)
	}
	// old-token was revoked by this sign-in, so the server rejects it.
	newTokenOrgServer(t, acmeOrgList, live("acct-token"))

	var note strings.Builder
	tok := &tokenResp{Token: "acct-token", TokenAction: "rotated"}
	if err := finishSignin(tok, "me.example.com", "", "", nil, "", &note); err != nil {
		t.Fatalf("finishSignin: %v", err)
	}

	if got := viper.GetString("contexts.acme_example_com.auth.token"); got != "acct-token" {
		t.Errorf("acme token = %q, want acct-token (refreshed)", got)
	}
	if got := viper.GetString("active-context"); got != "acme_example_com" {
		t.Errorf("active-context = %q, want acme_example_com", got)
	}
	if strings.Contains(note.String(), "Kept the existing token") {
		t.Errorf("unexpected kept-token note: %q", note.String())
	}
}

// TestFinishSignin_NoOrg_SkipsInvalidUsername: an org whose username does not
// form a bare hostname is skipped; valid orgs are still written. When no org
// is valid, the sign-in falls back to the account context.
func TestFinishSignin_NoOrg_SkipsInvalidUsername(t *testing.T) {
	t.Run("mixed", func(t *testing.T) {
		setupConfig(t)
		newOrgListServer(t, 200, `[
			{"organization_id":"org-bad","name":"Bad","username":"attacker.net/x#","created_at":"2025-01-01T00:00:00Z"},
			{"organization_id":"org-1","name":"Acme","username":"acme","created_at":"2024-01-01T00:00:00Z"}
		]`)
		var note strings.Builder
		tok := &tokenResp{Token: "acct-token", TokenAction: "minted"}
		if err := finishSignin(tok, "me.example.com", "", "", nil, "", &note); err != nil {
			t.Fatalf("finishSignin: %v", err)
		}
		if got := viper.GetString("active-context"); got != "acme_example_com" {
			t.Errorf("active-context = %q, want acme_example_com", got)
		}
		for k := range viper.GetStringMap("contexts") {
			if strings.Contains(k, "attacker") {
				t.Errorf("invalid org context written: %q", k)
			}
		}
		if !strings.Contains(note.String(), "Skipping organization") {
			t.Errorf("expected a skip note, got: %q", note.String())
		}
	})
	t.Run("all invalid", func(t *testing.T) {
		setupConfig(t)
		newOrgListServer(t, 200,
			`[{"organization_id":"org-bad","name":"Bad","username":"bad/x","created_at":"2025-01-01T00:00:00Z"}]`)
		tok := &tokenResp{Token: "acct-token", TokenAction: "minted"}
		if err := finishSignin(tok, "me.example.com", "", "", nil, "", io.Discard); err != nil {
			t.Fatalf("finishSignin: %v", err)
		}
		if got := viper.GetString("active-context"); got != "me_example_com" {
			t.Errorf("active-context = %q, want me_example_com (fallback)", got)
		}
	})
}

// TestMostRecentOrg_TieBreak: equal created_at picks the smallest username
// regardless of API order; a newer org still wins over a smaller username.
func TestMostRecentOrg_TieBreak(t *testing.T) {
	ts := "2024-01-01T00:00:00Z"
	for _, orgs := range [][]userOrg{
		{{Username: "zeta", CreatedAt: ts}, {Username: "alpha", CreatedAt: ts}},
		{{Username: "alpha", CreatedAt: ts}, {Username: "zeta", CreatedAt: ts}},
	} {
		if got := mostRecentOrg(orgs).Username; got != "alpha" {
			t.Errorf("mostRecentOrg(%v) = %q, want alpha", orgs, got)
		}
	}
	newer := []userOrg{{Username: "alpha", CreatedAt: ts}, {Username: "zeta", CreatedAt: "2025-01-01T00:00:00Z"}}
	if got := mostRecentOrg(newer).Username; got != "zeta" {
		t.Errorf("mostRecentOrg = %q, want zeta (newest)", got)
	}
}

// --- stored org tokens: refresh revoked ones, keep live ones ---

const acmeOrgList = `[{"organization_id":"org-1","name":"Acme","username":"acme","created_at":"2024-06-01T00:00:00Z"}]`

// tokenOrgServer serves GET /api/v1alpha/organizations like the real account
// endpoint: tokens in status get that status (200 returns body), any other
// token is rejected with 401. It counts requests per token.
type tokenOrgServer struct {
	mu     sync.Mutex
	status map[string]int
	body   string
	calls  map[string]int
	// probes records, per token, the host each token probe was addressed to.
	probes map[string][]string
}

func newTokenOrgServer(t *testing.T, body string, status map[string]int) *tokenOrgServer {
	t.Helper()
	s := &tokenOrgServer{status: status, body: body, calls: map[string]int{}, probes: map[string][]string{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Token ")
		s.mu.Lock()
		s.calls[tok]++
		code, ok := s.status[tok]
		s.mu.Unlock()
		if !ok {
			code = http.StatusUnauthorized
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		if code == http.StatusOK {
			_, _ = io.WriteString(w, s.body)
		} else {
			_, _ = io.WriteString(w, `{"message":"no"}`)
		}
	}))
	t.Cleanup(srv.Close)
	client.SetBaseURLForTest(srv.URL)
	t.Cleanup(func() { client.SetBaseURLForTest("") })
	// Token probes go to https://<org host>; record that host, then serve
	// them from the same server.
	target, _ := url.Parse(srv.URL)
	setProbeTransport(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Token ")
		s.mu.Lock()
		s.probes[tok] = append(s.probes[tok], r.URL.Host)
		s.mu.Unlock()
		r2 := r.Clone(r.Context())
		r2.URL.Scheme, r2.URL.Host, r2.Host = target.Scheme, target.Host, target.Host
		return http.DefaultTransport.RoundTrip(r2)
	}))
	return s
}

func (s *tokenOrgServer) probesFor(tok string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.probes[tok]...)
}

func (s *tokenOrgServer) callsFor(tok string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[tok]
}

// live returns a status map marking the given tokens as valid (HTTP 200).
func live(tokens ...string) map[string]int {
	m := make(map[string]int, len(tokens))
	for _, tk := range tokens {
		m[tk] = http.StatusOK
	}
	return m
}

// savedTokens reads the config file back from disk (not viper's in-memory
// state) and returns the token stored in each named context.
func savedTokens(t *testing.T, names ...string) map[string]string {
	t.Helper()
	v := viper.New()
	v.SetConfigFile(viper.ConfigFileUsed())
	v.SetConfigType("yaml")
	if err := v.ReadInConfig(); err != nil {
		t.Fatalf("re-read config: %v", err)
	}
	got := make(map[string]string, len(names))
	for _, n := range names {
		got[n] = v.GetString("contexts." + n + ".auth.token")
	}
	return got
}

func signinStep(t *testing.T, token, action, orgName, orgHost string) string {
	t.Helper()
	var note strings.Builder
	tok := &tokenResp{Token: token, TokenAction: action}
	if err := finishSignin(tok, "me.example.com", orgName, orgHost, nil, "", &note); err != nil {
		t.Fatalf("finishSignin(%s): %v", token, err)
	}
	return note.String()
}

func assertTokens(t *testing.T, want map[string]string) {
	t.Helper()
	names := make([]string, 0, len(want))
	for k := range want {
		names = append(names, k)
	}
	got := savedTokens(t, names...)
	for k, w := range want {
		if got[k] != w {
			t.Errorf("%s token = %q, want %q", k, got[k], w)
		}
	}
}

// TestFinishSignin_ListFailureThenSigninRefreshesRevoked: a sign-in whose org
// listing fails leaves the org context on the old token; the next successful
// sign-in finds that token revoked and refreshes it instead of keeping it as a
// foreign token and activating the org on it.
func TestFinishSignin_ListFailureThenSigninRefreshesRevoked(t *testing.T) {
	setupConfig(t)
	newTokenOrgServer(t, acmeOrgList, live("T1"))
	signinStep(t, "T1", "minted", "", "")

	// T1 is revoked by the rotation and the listing for T2 fails.
	newTokenOrgServer(t, acmeOrgList, live())
	signinStep(t, "T2", "rotated", "", "")

	newTokenOrgServer(t, acmeOrgList, live("T3"))
	note := signinStep(t, "T3", "rotated", "", "")
	assertTokens(t, map[string]string{"me_example_com": "T3", "acme_example_com": "T3"})
	if got := viper.GetString("active-context"); got != "acme_example_com" {
		t.Errorf("active-context = %q, want acme_example_com", got)
	}
	if strings.Contains(note, "Kept the existing token") {
		t.Errorf("unexpected kept-token note: %q", note)
	}
}

// TestFinishSignin_OrgFlagThenSigninRefreshesRevoked: same chain through
// `signin --org` on an existing account, which never lists orgs.
func TestFinishSignin_OrgFlagThenSigninRefreshesRevoked(t *testing.T) {
	setupConfig(t)
	newTokenOrgServer(t, acmeOrgList, live("T1"))
	signinStep(t, "T1", "minted", "", "")
	signinStep(t, "T2", "rotated", "neworg", "neworg.example.com")

	newTokenOrgServer(t, acmeOrgList, live("T3"))
	note := signinStep(t, "T3", "rotated", "", "")
	assertTokens(t, map[string]string{"acme_example_com": "T3"})
	if strings.Contains(note, "Kept the existing token") {
		t.Errorf("unexpected kept-token note: %q", note)
	}
}

// TestFinishSignin_MultiOrgChainRefreshesAll: several org contexts on the same
// revoked token are all refreshed, each probed once at its own org host.
func TestFinishSignin_MultiOrgChainRefreshesAll(t *testing.T) {
	setupConfig(t)
	orgs := `[
		{"organization_id":"org-1","name":"Acme","username":"acme","created_at":"2024-06-01T00:00:00Z"},
		{"organization_id":"org-2","name":"Beta","username":"beta","created_at":"2020-01-01T00:00:00Z"},
		{"organization_id":"org-3","name":"Gamma","username":"gamma","created_at":"2021-01-01T00:00:00Z"}]`
	newTokenOrgServer(t, orgs, live("T1"))
	signinStep(t, "T1", "minted", "", "")

	srv := newTokenOrgServer(t, orgs, live("T2"))
	signinStep(t, "T2", "rotated", "", "")
	assertTokens(t, map[string]string{
		"me_example_com": "T2", "acme_example_com": "T2", "beta_example_com": "T2", "gamma_example_com": "T2",
	})
	// T1 was the account context's token, so it is replaced without a probe.
	if got := srv.probesFor("T1"); len(got) != 0 {
		t.Errorf("old token probed at %v, want no probe", got)
	}
}

// TestFinishSignin_OtherAccountKeepsItsContexts: user B signing in on a host
// where user A is signed in must not move A's still-valid token out of A's org
// contexts, for a new (minted or legacy) account B. For an existing (rotated)
// account B the same setup is indistinguishable from a re-sign-in of A: the
// account context holds TA, so TA is taken to be the token that was just reset
// (see TestFinishSignin_RotatedReplacesPreviousAccountToken); the rotated case
// where the foreign token is not the account's is covered by
// TestFinishSignin_RotatedKeepsOtherAccountsLiveToken.
func TestFinishSignin_OtherAccountKeepsItsContexts(t *testing.T) {
	for _, action := range []string{"minted", ""} {
		t.Run("action="+action, func(t *testing.T) {
			setupConfig(t)
			for host, token := range map[string]string{
				"me.example.com":     "TA",
				"alpha.example.com":  "TA", // only A is a member
				"shared.example.com": "TA", // both are members
			} {
				if _, err := writeContext(host, token, false); err != nil {
					t.Fatal(err)
				}
			}
			viper.Set("active-context", "alpha_example_com")
			newTokenOrgServer(t, `[
				{"organization_id":"b1","name":"Beta","username":"beta","created_at":"2024-01-01T00:00:00Z"},
				{"organization_id":"s1","name":"Shared","username":"shared","created_at":"2023-01-01T00:00:00Z"}]`,
				live("TA", "TB"))
			note := signinStep(t, "TB", action, "", "")
			assertTokens(t, map[string]string{
				"me_example_com":     "TB",
				"alpha_example_com":  "TA",
				"shared_example_com": "TA",
				"beta_example_com":   "TB",
			})
			if !strings.Contains(note, `Kept the existing token in context "shared_example_com"`) {
				t.Errorf("expected a kept-token note for shared, got: %q", note)
			}
		})
	}
}

// TestFinishSignin_UnconfirmedTokenIsKept: a stored token the server does not
// clearly reject (any status other than 401) is kept.
func TestFinishSignin_UnconfirmedTokenIsKept(t *testing.T) {
	setupConfig(t)
	if _, err := writeContext("acme.example.com", "T1", false); err != nil {
		t.Fatal(err)
	}
	newTokenOrgServer(t, acmeOrgList, map[string]int{"T1": http.StatusForbidden, "T2": http.StatusOK})
	note := signinStep(t, "T2", "rotated", "", "")
	assertTokens(t, map[string]string{"acme_example_com": "T1"})
	if !strings.Contains(note, "Kept the existing token") {
		t.Errorf("expected a kept-token note, got: %q", note)
	}
}

// TestFinishSignin_OnlyListedOrgsAreTouched: contexts outside the account's
// org list (another deployment, an org not listed, empty-token contexts) are
// never written, even when they hold a revoked token.
func TestFinishSignin_OnlyListedOrgsAreTouched(t *testing.T) {
	setupConfig(t)
	for host, token := range map[string]string{
		"me.example.com":         "T1",
		"acme.example.com":       "T1",
		"left.example.com":       "T1",
		"ci.other-instance.test": "T1",
		"blank.example.com":      "",
	} {
		if _, err := writeContext(host, token, false); err != nil {
			t.Fatal(err)
		}
	}
	newTokenOrgServer(t, acmeOrgList, live("T2"))
	signinStep(t, "T2", "rotated", "", "")
	assertTokens(t, map[string]string{
		"me_example_com":         "T2",
		"acme_example_com":       "T2",
		"left_example_com":       "T1",
		"ci_other-instance_test": "T1",
		"blank_example_com":      "",
	})
}

// TestFinishSignin_EmptyStoredTokenIsWritten: a listed org whose context has
// no token gets the new token without probing anything.
func TestFinishSignin_EmptyStoredTokenIsWritten(t *testing.T) {
	setupConfig(t)
	viper.Set("contexts.acme_example_com.host", "acme.example.com")
	srv := newTokenOrgServer(t, acmeOrgList, live("T1"))
	note := signinStep(t, "T1", "minted", "", "")
	assertTokens(t, map[string]string{"acme_example_com": "T1"})
	if got := srv.callsFor(""); got != 0 {
		t.Errorf("probed an empty token %d times", got)
	}
	if strings.Contains(note, "Kept the existing token") {
		t.Errorf("unexpected kept-token note: %q", note)
	}
}

// TestFinishSignin_InvalidServerHostIgnored: a host in the token response that
// is not a bare hostname is ignored and the token is saved for the requested
// host.
func TestFinishSignin_InvalidServerHostIgnored(t *testing.T) {
	setupConfig(t)
	newTokenOrgServer(t, acmeOrgList, live("T1"))
	var note strings.Builder
	tok := &tokenResp{Token: "T1", TokenAction: "minted", Host: "evil.test/x#"}
	if err := finishSignin(tok, "me.example.com", "", "", nil, "", &note); err != nil {
		t.Fatalf("finishSignin: %v", err)
	}
	assertTokens(t, map[string]string{"me_example_com": "T1", "acme_example_com": "T1"})
	if !strings.Contains(note.String(), "Ignoring") {
		t.Errorf("expected an ignored-host note, got: %q", note.String())
	}
}

// --- probe destination: a stored token only goes to its own host ---

// TestFinishSignin_ProbeGoesOnlyToTheContextHost pins where a stored token is
// sent: the org host it is stored for, never the sign-in host.
func TestFinishSignin_ProbeGoesOnlyToTheContextHost(t *testing.T) {
	setupConfig(t)
	if _, err := writeContext("acme.example.com", "T1", false); err != nil {
		t.Fatal(err)
	}
	srv := newTokenOrgServer(t, acmeOrgList, live("T2"))
	note := signinStep(t, "T2", "rotated", "", "")

	if got := srv.probesFor("T1"); len(got) != 1 || got[0] != "acme.example.com" {
		t.Errorf("T1 probed at %v, want exactly [acme.example.com]", got)
	}
	assertTokens(t, map[string]string{"acme_example_com": "T2"})
	if !strings.Contains(note, `Replaced the token in context "acme_example_com"`) {
		t.Errorf("expected a replaced-token note, got: %q", note)
	}
}

// TestFinishSignin_HostileHostGetsNoStoredToken: a sign-in host that lists a
// dotted username naming a context on another domain must never receive that
// context's token, nor get it rewritten.
func TestFinishSignin_HostileHostGetsNoStoredToken(t *testing.T) {
	for _, host := range []string{"x.com", "me.com"} {
		t.Run(host, func(t *testing.T) {
			setupConfig(t)
			if _, err := writeContext("acme.semaphoreci.com", "VICTIM", true); err != nil {
				t.Fatal(err)
			}
			srv := newTokenOrgServer(t,
				`[{"organization_id":"o1","name":"Acme","username":"acme.semaphoreci","created_at":"2024-01-01T00:00:00Z"}]`,
				live("ATK"))

			var note strings.Builder
			tok := &tokenResp{Token: "ATK", TokenAction: "rotated"}
			if err := finishSignin(tok, host, "", "", nil, "", &note); err != nil {
				t.Fatalf("finishSignin: %v", err)
			}

			if got := srv.probesFor("VICTIM"); len(got) != 0 {
				t.Errorf("VICTIM sent to %v, want nowhere", got)
			}
			if got := srv.callsFor("VICTIM"); got != 0 {
				t.Errorf("VICTIM reached the sign-in server %d times", got)
			}
			// The account context of the host signed in to is saved (and made
			// active, as for any first sign-in there); the victim's context is
			// left exactly as it was.
			assertTokens(t, map[string]string{"acme_semaphoreci_com": "VICTIM"})
			if got := viper.GetString("contexts.acme_semaphoreci_com.host"); got != "acme.semaphoreci.com" {
				t.Errorf("victim context host = %q, want acme.semaphoreci.com", got)
			}
			if !strings.Contains(note.String(), `Skipping organization "acme.semaphoreci"`) {
				t.Errorf("expected the dotted username to be skipped, got: %q", note.String())
			}
		})
	}
}

// TestFinishSignin_OrgUsernameMustBeOneLabel: only single-label lowercase
// usernames become contexts; others are skipped with a note.
func TestFinishSignin_OrgUsernameMustBeOneLabel(t *testing.T) {
	setupConfig(t)
	newTokenOrgServer(t, `[
		{"organization_id":"o1","name":"Ok","username":"acme-1","created_at":"2024-01-01T00:00:00Z"},
		{"organization_id":"o2","name":"Dotted","username":"a.b","created_at":"2024-01-02T00:00:00Z"},
		{"organization_id":"o3","name":"Upper","username":"ACME","created_at":"2024-01-03T00:00:00Z"}]`,
		live("T1"))
	note := signinStep(t, "T1", "minted", "", "")

	assertTokens(t, map[string]string{"acme-1_example_com": "T1"})
	for _, name := range []string{"a_b_example_com", "ACME_example_com", "acme_example_com"} {
		if viper.IsSet("contexts." + name) {
			t.Errorf("context %s should not exist", name)
		}
	}
	for _, u := range []string{`"a.b"`, `"ACME"`} {
		if !strings.Contains(note, "Skipping organization "+u) {
			t.Errorf("expected %s to be skipped, got: %q", u, note)
		}
	}
}

// TestFinishSignin_ContextOnAnotherHostIsNotProbed: a context whose stored host
// differs from the org host it is named after is kept and its token is not
// sent anywhere.
func TestFinishSignin_ContextOnAnotherHostIsNotProbed(t *testing.T) {
	setupConfig(t)
	viper.Set("contexts.acme_example_com.host", "acme.elsewhere.test")
	viper.Set("contexts.acme_example_com.auth.token", "T1")
	srv := newTokenOrgServer(t, acmeOrgList, live("T2"))
	note := signinStep(t, "T2", "rotated", "", "")

	if got := srv.probesFor("T1"); len(got) != 0 {
		t.Errorf("T1 sent to %v, want nowhere", got)
	}
	assertTokens(t, map[string]string{"acme_example_com": "T1"})
	if !strings.Contains(note, "Kept the existing token") {
		t.Errorf("expected a kept-token note, got: %q", note)
	}
}

// TestFinishSignin_UnreachableProbeKeepsToken: a transport error is not a
// rejection, so the stored token is kept.
func TestFinishSignin_UnreachableProbeKeepsToken(t *testing.T) {
	setupConfig(t)
	if _, err := writeContext("acme.example.com", "T1", false); err != nil {
		t.Fatal(err)
	}
	newTokenOrgServer(t, acmeOrgList, live("T2"))
	var probes int
	setProbeTransport(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
		probes++
		return nil, errors.New("connection refused")
	}))
	note := signinStep(t, "T2", "rotated", "", "")

	assertTokens(t, map[string]string{"acme_example_com": "T1"})
	if probes != 1 {
		t.Errorf("probe attempts = %d, want 1 (no retries)", probes)
	}
	if !strings.Contains(note, "Kept the existing token") {
		t.Errorf("expected a kept-token note, got: %q", note)
	}
}

// TestFinishSignin_ServerHostOnOtherDomainIgnored: a host in the token response
// on another domain than the requested host is ignored.
func TestFinishSignin_ServerHostOnOtherDomainIgnored(t *testing.T) {
	setupConfig(t)
	newTokenOrgServer(t, acmeOrgList, live("T1"))
	var note strings.Builder
	tok := &tokenResp{Token: "T1", TokenAction: "minted", Host: "me.evil.test"}
	if err := finishSignin(tok, "me.example.com", "", "", nil, "", &note); err != nil {
		t.Fatalf("finishSignin: %v", err)
	}
	assertTokens(t, map[string]string{"me_example_com": "T1", "acme_example_com": "T1"})
	if viper.IsSet("contexts.me_evil_test") || viper.IsSet("contexts.acme_evil_test") {
		t.Errorf("contexts were created on the server-supplied domain")
	}
	if !strings.Contains(note.String(), "Ignoring the host returned by the server") {
		t.Errorf("expected an ignored-host note, got: %q", note.String())
	}
}

// TestFinishSignin_ServerHostMustBeTheAccountHost: a host in the token response
// is used only when it is the requested host or that deployment's me. host. A
// sibling org host is ignored, so it cannot overwrite that org's context.
func TestFinishSignin_ServerHostMustBeTheAccountHost(t *testing.T) {
	t.Run("sibling org host is ignored", func(t *testing.T) {
		setupConfig(t)
		if _, err := writeContext("acme.example.com", "VICTIM", true); err != nil {
			t.Fatal(err)
		}
		newTokenOrgServer(t, `[]`, live("ATK"))
		var note strings.Builder
		tok := &tokenResp{Token: "ATK", TokenAction: "rotated", Host: "acme.example.com"}
		if err := finishSignin(tok, "me.example.com", "", "", nil, "", &note); err != nil {
			t.Fatalf("finishSignin: %v", err)
		}
		assertTokens(t, map[string]string{"acme_example_com": "VICTIM", "me_example_com": "ATK"})
		if !strings.Contains(note.String(), "is not the account host") {
			t.Errorf("expected an ignored-host note, got: %q", note.String())
		}
	})

	for _, tc := range []struct{ requested, returned string }{
		{"me.example.com", "me.example.com"},
		{"ci.example.com", "me.example.com"},
	} {
		t.Run("accepts "+tc.returned+" for "+tc.requested, func(t *testing.T) {
			setupConfig(t)
			newTokenOrgServer(t, `[]`, live("T1"))
			var note strings.Builder
			tok := &tokenResp{Token: "T1", TokenAction: "minted", Host: tc.returned}
			if err := finishSignin(tok, tc.requested, "", "", nil, "", &note); err != nil {
				t.Fatalf("finishSignin: %v", err)
			}
			assertTokens(t, map[string]string{"me_example_com": "T1"})
			if strings.Contains(note.String(), "Ignoring") {
				t.Errorf("unexpected ignored-host note: %q", note.String())
			}
		})
	}
}

// TestFinishSignin_SameTokenIsNotProbed: a context already holding the new
// token is rewritten as is, with no probe and no kept-token note.
func TestFinishSignin_SameTokenIsNotProbed(t *testing.T) {
	setupConfig(t)
	if _, err := writeContext("acme.example.com", "T1", false); err != nil {
		t.Fatal(err)
	}
	srv := newTokenOrgServer(t, acmeOrgList, live("T1"))
	note := signinStep(t, "T1", "rotated", "", "")

	if got := srv.probesFor("T1"); len(got) != 0 {
		t.Errorf("T1 probed at %v, want no probe", got)
	}
	assertTokens(t, map[string]string{"acme_example_com": "T1"})
	if strings.Contains(note, "Kept the existing token") || strings.Contains(note, "Replaced the token") {
		t.Errorf("unexpected token note: %q", note)
	}
}

// TestFinishSignin_RotatedReplacesPreviousAccountToken: the server still
// accepts the token this sign-in just reset (its auth cache lives a few
// minutes), yet an org context holding exactly that token gets the new one and
// the active context ends on it. No probe is sent for it.
func TestFinishSignin_RotatedReplacesPreviousAccountToken(t *testing.T) {
	setupConfig(t)
	if _, err := writeContext("me.example.com", "old-token", false); err != nil {
		t.Fatal(err)
	}
	if _, err := writeContext("acme.example.com", "old-token", true); err != nil {
		t.Fatal(err)
	}
	srv := newTokenOrgServer(t, acmeOrgList, live("acct-token", "old-token"))

	note := signinStep(t, "acct-token", "rotated", "", "")

	assertTokens(t, map[string]string{"me_example_com": "acct-token", "acme_example_com": "acct-token"})
	if got := viper.GetString("active-context"); got != "acme_example_com" {
		t.Errorf("active-context = %q, want acme_example_com", got)
	}
	if got := srv.probesFor("old-token"); len(got) != 0 {
		t.Errorf("old token probed %v, want no probe", got)
	}
	if strings.Contains(note, "Kept the existing token") {
		t.Errorf("unexpected kept-token note: %q", note)
	}
}

// TestFinishSignin_RotatedKeepsOtherAccountsLiveToken: a live token that is
// neither the new token nor the account's previous one belongs to someone else
// and is kept, still probed, even on a rotated sign-in.
func TestFinishSignin_RotatedKeepsOtherAccountsLiveToken(t *testing.T) {
	setupConfig(t)
	if _, err := writeContext("me.example.com", "old-token", false); err != nil {
		t.Fatal(err)
	}
	if _, err := writeContext("acme.example.com", "other-token", false); err != nil {
		t.Fatal(err)
	}
	srv := newTokenOrgServer(t, acmeOrgList, live("acct-token", "old-token", "other-token"))

	note := signinStep(t, "acct-token", "rotated", "", "")

	assertTokens(t, map[string]string{"acme_example_com": "other-token", "me_example_com": "acct-token"})
	if got := srv.probesFor("other-token"); len(got) != 1 {
		t.Errorf("other token probes = %v, want 1", got)
	}
	if !strings.Contains(note, "Kept the existing token") {
		t.Errorf("expected kept-token note, got %q", note)
	}
}

// TestFinishSignin_MintedDoesNotTrustPreviousAccountToken: the no-probe
// replacement applies only to a reset (rotated) sign-in. A minted sign-in over
// a stale account context must not overwrite a live org token.
func TestFinishSignin_MintedDoesNotTrustPreviousAccountToken(t *testing.T) {
	setupConfig(t)
	if _, err := writeContext("me.example.com", "TA", false); err != nil {
		t.Fatal(err)
	}
	if _, err := writeContext("acme.example.com", "TA", false); err != nil {
		t.Fatal(err)
	}
	newTokenOrgServer(t, acmeOrgList, live("acct-token", "TA"))

	signinStep(t, "acct-token", "minted", "", "")

	assertTokens(t, map[string]string{"acme_example_com": "TA"})
}

// TestFinishSignin_ActivatesNewestOrgThatGotTheToken: the newest org keeps
// another account's live token, so the newest org that actually received the
// new token is activated instead; the kept context is never active.
func TestFinishSignin_ActivatesNewestOrgThatGotTheToken(t *testing.T) {
	setupConfig(t)
	if _, err := writeContext("newest.example.com", "sa-token", false); err != nil {
		t.Fatal(err)
	}
	newTokenOrgServer(t, `[
		{"organization_id":"o1","name":"Newest","username":"newest","created_at":"2024-09-01T00:00:00Z"},
		{"organization_id":"o2","name":"Middle","username":"middle","created_at":"2024-05-01T00:00:00Z"},
		{"organization_id":"o3","name":"Oldest","username":"oldest","created_at":"2020-01-01T00:00:00Z"}]`,
		live("acct-token", "sa-token"))

	note := signinStep(t, "acct-token", "minted", "", "")

	if got := viper.GetString("active-context"); got != "middle_example_com" {
		t.Errorf("active-context = %q, want middle_example_com", got)
	}
	assertTokens(t, map[string]string{
		"newest_example_com": "sa-token",
		"middle_example_com": "acct-token",
		"oldest_example_com": "acct-token",
	})
	if !strings.Contains(note, `Activated "middle.example.com"`) {
		t.Errorf("note = %q, want activation of middle.example.com", note)
	}
}

// TestFinishSignin_AllOrgsKeptActivatesAccountContext: when every org context
// keeps another account's token, none is activated; the account context, which
// holds the new token, is.
func TestFinishSignin_AllOrgsKeptActivatesAccountContext(t *testing.T) {
	setupConfig(t)
	if _, err := writeContext("acme.example.com", "sa-token", false); err != nil {
		t.Fatal(err)
	}
	newTokenOrgServer(t, acmeOrgList, live("acct-token", "sa-token"))

	signinStep(t, "acct-token", "minted", "", "")

	if got := viper.GetString("active-context"); got != "me_example_com" {
		t.Errorf("active-context = %q, want me_example_com", got)
	}
	assertTokens(t, map[string]string{"acme_example_com": "sa-token", "me_example_com": "acct-token"})
}
