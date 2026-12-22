package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"
	"unicode"

	rsibox "github.com/BakeLab/inf_rsibox_sdk/go"
	"github.com/spf13/cobra"
)

var version = "1.5.0"

const (
	rsiboxSkillURL      = "https://rsibox.ai/skill.md"
	rsiboxSkillsPackage = "skills@latest"
)

type exitError struct {
	code int
	err  error
}

func (e *exitError) Error() string {
	if e.err != nil {
		return e.err.Error()
	}
	return fmt.Sprintf("exit status %d", e.code)
}

func (e *exitError) Unwrap() error { return e.err }

type app struct {
	project string
}

func invokedName() string {
	if strings.EqualFold(strings.TrimSpace(os.Getenv("RSIBOX_INVOKED_AS")), "rsi") {
		return "rsi"
	}
	return "rsibox"
}

func (a *app) client() (*rsibox.Client, error) {
	var opts []rsibox.Option
	if a.project != "" {
		opts = append(opts, rsibox.WithProject(a.project))
	}
	return rsibox.NewClient(opts...)
}

func newRootCmd() *cobra.Command {
	a := &app{}
	name := invokedName()
	root := &cobra.Command{
		Use:           name,
		Short:         "RSIBox public CLI for cloud GPU sandboxes",
		Version:       version,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.SetVersionTemplate("{{.Version}}\n")
	root.PersistentFlags().StringVarP(&a.project, "project", "p", "", "RSIBox project slug (overrides RSIBOX_PROJECT and saved default)")

	root.AddCommand(
		versionCommand(),
		completionCommand(root),
		skillsCommand(),
		loginCommand(),
		logoutCommand(),
		doctorCommand(a),
		projectCommand(a),
		gpusCommand(a),
		boxCommand(a),
		groupCommand(a),
		datasetsCommand(a),
		enrollCommand(a),
		nodesCommand(a),
	)
	return root
}

func versionCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the rsibox CLI version",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, err := fmt.Fprintln(cmd.OutOrStdout(), version)
			return err
		},
	}
}

func completionCommand(root *cobra.Command) *cobra.Command {
	return &cobra.Command{
		Use:       "completion [bash|zsh|fish|pwsh]",
		Short:     "Generate shell completion script",
		Args:      cobra.ExactArgs(1),
		ValidArgs: []string{"bash", "zsh", "fish", "pwsh"},
		RunE: func(cmd *cobra.Command, args []string) error {
			out := cmd.OutOrStdout()
			switch args[0] {
			case "bash":
				return root.GenBashCompletionV2(out, true)
			case "zsh":
				return root.GenZshCompletion(out)
			case "fish":
				return root.GenFishCompletion(out, true)
			case "pwsh":
				return root.GenPowerShellCompletionWithDesc(out)
			default:
				return fmt.Errorf("unsupported shell %q; expected bash, zsh, fish, or pwsh", args[0])
			}
		},
	}
}

func skillsCommand() *cobra.Command {
	var agents []string
	var global, yes bool
	cmd := &cobra.Command{
		Use:   "skills",
		Short: "Install the rsibox skill for AI coding agents",
		Long:  "Install the rsibox agent skill from " + rsiboxSkillURL + " using npx skills.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			args := []string{"add", rsiboxSkillURL, "--skill", "rsibox"}
			for _, ag := range agents {
				ag = strings.TrimSpace(ag)
				if ag == "" || strings.HasPrefix(ag, "-") || strings.IndexFunc(ag, func(r rune) bool {
					return unicode.IsSpace(r) || unicode.IsControl(r)
				}) >= 0 {
					return errors.New("--agent requires a valid agent name, such as codex or claude-code")
				}
				args = append(args, "--agent", ag)
			}
			if global {
				args = append(args, "--global")
			}
			if yes {
				args = append(args, "--yes")
			}
			return runSkillsInstaller(cmd.Context(), cmd, args)
		},
	}
	cmd.Flags().StringArrayVarP(&agents, "agent", "a", nil, "Target agent name (repeatable)")
	cmd.PersistentFlags().BoolVarP(&global, "global", "g", false, "Install globally instead of in the current project")
	cmd.PersistentFlags().BoolVarP(&yes, "yes", "y", false, "Skip interactive installer prompts")
	cmd.AddCommand(&cobra.Command{
		Use:   "update",
		Short: "Update the installed rsibox skill",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			args := []string{"update", "rsibox"}
			if global {
				args = append(args, "--global")
			} else {
				args = append(args, "--project")
			}
			if yes {
				args = append(args, "--yes")
			}
			return runSkillsInstaller(cmd.Context(), cmd, args)
		},
	})
	return cmd
}

func runSkillsInstaller(ctx context.Context, cmd *cobra.Command, args []string) error {
	npx, err := exec.LookPath("npx")
	if err != nil {
		return errors.New("rsibox skills requires Node.js with npx; install Node.js and retry")
	}
	child := exec.CommandContext(ctx, npx, append([]string{"--yes", rsiboxSkillsPackage}, args...)...)
	child.Env = sanitizedChildEnv()
	child.Stdin = cmd.InOrStdin()
	child.Stdout = cmd.OutOrStdout()
	child.Stderr = cmd.ErrOrStderr()
	if err := child.Run(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() >= 0 {
			return &exitError{code: ee.ExitCode()}
		}
		return err
	}
	return nil
}

func sanitizedChildEnv() []string {
	env := make([]string, 0, len(os.Environ()))
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		upper := strings.ToUpper(name)
		if strings.HasPrefix(upper, "RSIBOX_") || strings.HasPrefix(upper, "BB_") {
			continue
		}
		env = append(env, entry)
	}
	return env
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

func writeTable(w io.Writer, headers []string, rows [][]string) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	if _, err := fmt.Fprintln(tw, strings.Join(headers, "\t")); err != nil {
		return err
	}
	for _, row := range rows {
		if _, err := fmt.Fprintln(tw, strings.Join(row, "\t")); err != nil {
			return err
		}
	}
	return tw.Flush()
}

func writeKeyValues(w io.Writer, pairs [][2]string) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	for _, p := range pairs {
		if _, err := fmt.Fprintf(tw, "%s:\t%s\n", p[0], p[1]); err != nil {
			return err
		}
	}
	return tw.Flush()
}

func parseSizeMiB(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, errors.New("size cannot be empty (expected e.g. 8GiB, 4096MiB, or 50GB)")
	}
	i := 0
	for i < len(s) && ((s[i] >= '0' && s[i] <= '9') || s[i] == '.') {
		i++
	}
	numStr := s[:i]
	unit := strings.ToLower(strings.TrimSpace(s[i:]))
	val, err := strconv.ParseFloat(numStr, 64)
	if err != nil || math.IsNaN(val) || math.IsInf(val, 0) || val <= 0 {
		return 0, fmt.Errorf("invalid size %q (expected positive size like 8GiB, 4096MiB, or 50GB)", raw)
	}
	var mib float64
	switch unit {
	case "", "m", "mb", "mib":
		mib = val
	case "g", "gib":
		mib = val * 1024
	case "gb":
		mib = val * 1000 * 1000 / (1024 * 1024) * 1000
	case "t", "tib":
		mib = val * 1024 * 1024
	case "tb":
		mib = val * 1000 * 1000 * 1000 / (1024 * 1024) * 1000
	default:
		return 0, fmt.Errorf("unsupported size unit %q in %q (use MiB, GiB, GB, TiB, or TB)", unit, raw)
	}
	out := int64(math.Round(mib))
	if out < 1 {
		return 0, fmt.Errorf("size %q must be at least 1 MiB", raw)
	}
	return out, nil
}

func parseTimeoutSeconds(raw string) (int, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, errors.New("timeout cannot be empty (e.g. 60s, 10m)")
	}
	if n, err := strconv.Atoi(s); err == nil {
		if n < 1 {
			return 0, fmt.Errorf("invalid timeout %q: must be positive", raw)
		}
		return n, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("invalid timeout %q (expected duration like 60s, 10m, or integer seconds)", raw)
	}
	if d <= 0 {
		return 0, fmt.Errorf("invalid timeout %q: must be positive", raw)
	}
	if d < time.Second || d%time.Second != 0 {
		return 0, fmt.Errorf("invalid timeout %q: must be a whole number of seconds (at least 1s)", raw)
	}
	secs := int64(d / time.Second)
	if secs > math.MaxInt {
		return 0, fmt.Errorf("invalid timeout %q: out of range", raw)
	}
	return int(secs), nil
}

func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	safe := true
	for _, r := range s {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			r == '/' || r == '.' || r == '_' || r == '-' || r == ':' || r == '=' || r == '@') {
			safe = false
			break
		}
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func openBrowser(ctx context.Context, targetURL string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.CommandContext(ctx, "open", targetURL)
	case "windows":
		cmd = exec.CommandContext(ctx, "rundll32", "url.dll,FileProtocolHandler", targetURL)
	default:
		cmd = exec.CommandContext(ctx, "xdg-open", targetURL)
	}
	return cmd.Start()
}

func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func dash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cmd := newRootCmd()
	if err := cmd.ExecuteContext(ctx); err != nil {
		var ee *exitError
		if errors.As(err, &ee) {
			if ee.err != nil {
				_, _ = fmt.Fprintln(os.Stderr, ee.err)
			}
			os.Exit(ee.code)
		}
		_, _ = fmt.Fprintln(os.Stderr, "Error:", err)
		os.Exit(1)
	}
}
