package cmd

import (
	"fmt"
	"io"
	"log"
	"os"
	"strings"

	"github.com/semaphoreio/sem-ai/pkg/client"
	"github.com/semaphoreio/sem-ai/pkg/config"
	"github.com/semaphoreio/sem-ai/pkg/output"

	homedir "github.com/mitchellh/go-homedir"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

var (
	Version string
	Commit  string
	Date    string

	formatFlag   string
	verboseFlag  bool
	examplesFlag bool
	contextFlag  string

	errExamplesShown = fmt.Errorf("examples shown")

	// invocationSource is the process-wide client surface stamped onto request
	// headers. Defaults to the CLI; runMCPServer flips it to "semai-mcp".
	invocationSource = "semai-cli"
)

var rootCmd = &cobra.Command{
	Use:   "sem-ai",
	Short: "Agent-first CLI for Semaphore CI/CD",
	Long:  "sem-ai: structured, composable CLI designed for AI agents to drive the full CI/CD loop.",
	PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
		if !verboseFlag {
			log.SetOutput(io.Discard)
		}
		output.SetFormat(formatFlag)
		if invocationSource == "semai-mcp" && formatFlag == "json" {
			output.SetFormat("compact")
		}

		// Stamp client identification for server-side request metrics. Runs for
		// every command on both the CLI and MCP surfaces (each MCP tool call
		// re-enters the cobra tree), so this is the single choke point that knows
		// the command being executed.
		client.Source = invocationSource
		client.Command = commandSlug(cmd.CommandPath())
		client.NewTraceParent()

		if examplesFlag {
			if cmd.Example != "" {
				output.Result(map[string]string{
					"command":  cmd.CommandPath(),
					"examples": cmd.Example,
				})
			} else {
				output.Result(map[string]string{
					"command":  cmd.CommandPath(),
					"examples": "(no examples defined)",
				})
			}
			return errExamplesShown
		}

		// Resolving the context can fail (unknown --context name). It has to
		// fail this one command, not the process: on the MCP surface every
		// tool call re-enters here, so exiting would let one bad argument
		// take down the server for every other session.
		if err := initConfig(cmd); err != nil {
			output.Error("config_error", err.Error(), 1)
			return err
		}

		// Best-effort passive version notice. Synchronous cache-fresh path
		// is sub-ms; stale path spawns a goroutine and returns immediately.
		// Gating handled in shouldSkipPersistentCheck.
		maybeNotifyOnCommand(cmd, cmd.ErrOrStderr())

		return nil
	},
	SilenceUsage:  true,
	SilenceErrors: true,
}

// commandSlug turns a cobra command path ("sem-ai analytics summary") into the
// underscore-joined leaf path ("analytics_summary") used as the
// x-client-command header value. Returns "" for the bare root command.
func commandSlug(path string) string {
	fields := strings.Fields(path)
	if len(fields) <= 1 {
		return ""
	}
	return strings.Join(fields[1:], "_")
}

func Execute() {
	// Wrap all commands' Args validators to skip when --examples is set
	patchArgsForExamples(rootCmd)

	err := rootCmd.Execute()

	// `status --exit-code` requests a poll-friendly process exit code. This is
	// the only place os.Exit may run for it — the in-process MCP server calls
	// rootCmd.Execute() directly (cmd/mcp.go) and never reaches here.
	if statusExitCode != 0 {
		os.Exit(statusExitCode)
	}

	// test run/status/targets set their own exit codes (contract §4.2) and
	// print their own errors.
	if cmdExitCode != 0 {
		os.Exit(cmdExitCode)
	}

	if err != nil {
		if err == errExamplesShown {
			return
		}
		if err == errResultPrinted {
			os.Exit(1)
		}
		if !output.Reported() {
			fmt.Fprintln(os.Stderr, "Error:", err)
		}
		os.Exit(1)
	}
}

// patchArgsForExamples wraps each command's Args validator so that
// --examples bypasses arg requirements (e.g. ExactArgs(1)).
func patchArgsForExamples(cmd *cobra.Command) {
	for _, c := range cmd.Commands() {
		if c.Args != nil {
			original := c.Args
			c.Args = func(cmd *cobra.Command, args []string) error {
				if examplesFlag {
					return nil
				}
				return original(cmd, args)
			}
		}
		patchArgsForExamples(c)
	}
}

func init() {
	rootCmd.PersistentFlags().StringVarP(&formatFlag, "format", "f", "json", "output format: json, table, yaml, compact")
	rootCmd.PersistentFlags().BoolVarP(&verboseFlag, "verbose", "v", false, "verbose output (show HTTP requests)")
	rootCmd.PersistentFlags().BoolVar(&examplesFlag, "examples", false, "show command examples and exit")
	rootCmd.PersistentFlags().StringVar(&contextFlag, "context", "", "named context from ~/.sem.yaml to use for this invocation (overrides SEM_CONTEXT and the active context, read-only)")
}

// contextAgnostic marks a command that must not resolve --context/SEM_CONTEXT.
// Set it on anything that writes ~/.sem.yaml's contexts or reports the file's
// own state: a selector naming a context that does not exist yet would abort
// the command that was about to create it, and the file's active-context is
// what `context list`/`switch` are supposed to show.
const contextAgnostic = "sem-ai:context-agnostic"

// explicitSelector returns the context name this invocation names, and where it
// came from, or "" — the flag first, then the env var, matching config.Load's
// precedence. Commands exempt from resolving a selector still need to see one.
func explicitSelector() (name, source string) {
	if contextFlag != "" {
		return contextFlag, "--context"
	}
	if v := os.Getenv(config.EnvContext); v != "" {
		return v, config.EnvContext
	}
	return "", ""
}

// initConfig locates ~/.sem.yaml, reads it, and resolves the context this
// invocation runs against. Called from PersistentPreRunE — after flag parsing,
// so --context is populated — rather than from cobra.OnInitialize, which
// cannot report a failure. cmd may be nil.
func initConfig(cmd *cobra.Command) error {
	home, err := homedir.Dir()
	if err != nil {
		return fmt.Errorf("failed to find home directory: %w", err)
	}

	// Start from clean viper state every invocation. viper.Set (connect,
	// signin, context switch) writes to viper's override registry, which
	// ReadInConfig never clears — without the reset, one mutating tool call
	// in the long-lived MCP server pins its values over every later call's
	// re-read of the file (e.g. a token rotated by another process is never
	// picked up until the server restarts).
	viper.Reset()
	viper.AddConfigPath(home)
	viper.SetConfigName(".sem")
	viper.SetConfigType("yaml")

	path := fmt.Sprintf("%s/.sem.yaml", home)
	f, err := os.OpenFile(path, os.O_RDONLY|os.O_CREATE, 0600)
	if err == nil {
		f.Close()
	}

	if err := viper.ReadInConfig(); err != nil {
		if _, ok := err.(viper.ConfigFileNotFoundError); !ok {
			return fmt.Errorf("could not read config %s: %w", path, err)
		}
	}

	config.SetExplicitContext(contextFlag)
	config.IgnoreContextSelectors(cmd != nil && cmd.Annotations[contextAgnostic] == "true")
	return config.Load()
}
