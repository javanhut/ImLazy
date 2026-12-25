package parser

import (
	"context"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/javanhut/imlazy/output"
)

// Runner executes commands from a loaded Config.
type Runner struct {
	Config *Config

	// Process tracking for watch --restart mode.
	procMu      sync.Mutex
	currentProc *os.Process
	killed      bool
	// demotionNoted: the one-time notice about running steps as SUDO_USER.
	demotionNoted bool
	// cacheMu guards the if_changed cache file across parallel commands.
	cacheMu sync.Mutex
}

// NewRunner creates a Runner bound to the given Config.
func NewRunner(cfg *Config) *Runner {
	return &Runner{Config: cfg}
}

// RunCommand executes a command by name with default options.
func (r *Runner) RunCommand(name string) error {
	return r.RunCommandWithOptions(name, RunOptions{})
}

// RunCommandWithOptions executes a command with the specified options.
func (r *Runner) RunCommandWithOptions(name string, opts RunOptions) error {
	resolvedName, cmd, err := r.resolveCommand(name)
	if err != nil {
		return err
	}
	if err := r.Config.checkCycles(resolvedName); err != nil {
		return err
	}
	opts.session = newRunSession()
	run, _ := opts.session.claim(resolvedName)
	return r.execute(resolvedName, cmd, opts, run)
}

// RunMultipleCommands runs multiple commands sequentially or in parallel.
// Sequential commands each get their own session, so `build clean package`
// rebuilds for package after the clean.
func (r *Runner) RunMultipleCommands(commands []string, opts RunOptions, parallel bool) error {
	if parallel {
		return r.runCommandsParallel(commands, opts)
	}

	for _, cmd := range commands {
		if err := r.RunCommandWithOptions(cmd, opts); err != nil {
			return err
		}
	}
	return nil
}

// runDependency runs a dependency unless this session already has, in which
// case it waits for that run and shares its outcome.
func (r *Runner) runDependency(name string, opts RunOptions) error {
	resolvedName, cmd, err := r.resolveCommand(name)
	if err != nil {
		return err
	}
	run, first := opts.session.claim(resolvedName)
	if !first {
		return run.wait()
	}
	if !opts.Quiet {
		kind := "dependency"
		if opts.OutputPrefix != "" {
			kind = "dependency (parallel)"
		}
		output.PrintHeader("Running %s: %s", kind, name)
	}
	opts.Args = nil
	opts.IsDependency = true
	return r.execute(resolvedName, cmd, opts, run)
}

// runHook runs a pre or post hook. Hooks are explicit steps, so they always
// run; only their dependencies are shared with the session.
func (r *Runner) runHook(name string, opts RunOptions) error {
	resolvedName, cmd, err := r.resolveCommand(name)
	if err != nil {
		return err
	}
	opts.Args = nil
	opts.IsDependency = true
	return r.execute(resolvedName, cmd, opts, nil)
}

// execute runs a command and its hooks. The outcome is published to run (nil
// for hooks) before post-hooks start, so a post-hook may depend on the command.
func (r *Runner) execute(name string, cmd Command, opts RunOptions, run *commandRun) error {
	startTime := time.Now()

	attempted, err := r.runMain(name, cmd, opts)
	run.finish(err)
	if !attempted {
		return err
	}

	if !opts.IsDependency && (err == nil || cmd.PostAlways) {
		for _, hook := range cmd.Post {
			if !opts.Quiet {
				output.PrintHeader("Running post-hook: %s", hook)
			}
			if err := r.runHook(hook, opts); err != nil && !opts.Quiet {
				output.PrintWarning("post-hook '%s' failed: %v", hook, err)
			}
		}
	}
	if err != nil {
		return err
	}

	if opts.Verbose && !opts.Quiet && !opts.DryRun {
		elapsed := time.Since(startTime)
		output.PrintSuccess("Completed '%s' in %v", name, elapsed.Round(time.Millisecond))
	}
	return nil
}

// runMain runs pre-hooks, dependencies and the command's own steps. attempted
// reports whether the command's own steps were reached.
func (r *Runner) runMain(name string, cmd Command, opts RunOptions) (attempted bool, err error) {
	// A command may just group dependencies, but one with steps for other
	// platforms only is an error here rather than a silent no-op.
	if len(cmd.Run.GetForCurrentPlatform()) == 0 && (len(cmd.Dep) == 0 || len(cmd.Run.AllCommands()) > 0) {
		return false, fmt.Errorf("no run commands defined for '%s'", name)
	}

	if r.shouldSkipIfUnchanged(name, cmd, opts) {
		return false, nil
	}

	if err := r.runPreHooks(name, cmd, opts); err != nil {
		return false, err
	}

	if err := r.runDependencies(name, cmd, opts); err != nil {
		return false, err
	}

	extraVars := map[string]string{
		"args": quoteArgs(opts.Args),
	}
	maps.Copy(extraVars, opts.NamedArgs)

	// Build the command's environment and working directory and attach them to
	// the child process directly (exec.Cmd.Env / .Dir) rather than mutating
	// this process's global environment or chdir-ing — both of which race when
	// commands run in parallel.
	env, err := r.buildCommandEnv(cmd, opts)
	if err != nil {
		return false, err
	}
	dir, err := r.resolveWorkingDir(cmd, extraVars, opts)
	if err != nil {
		return false, err
	}
	execOpts := opts
	execOpts.Env = env
	execOpts.Dir = dir
	execOpts.Escalate = cmd.Escalate && needsRoot(r.writeTargets(cmd, extraVars, dir))

	if err := r.executeWithRetry(cmd, extraVars, execOpts, name); err != nil {
		return true, err
	}

	if len(cmd.IfChanged) > 0 && !opts.DryRun {
		r.cacheMu.Lock()
		defer r.cacheMu.Unlock()
		if err := r.Config.updateIfChangedCache(name, opts); err != nil && opts.Verbose {
			output.PrintWarning("Warning: could not update if_changed cache: %v", err)
		}
	}
	return true, nil
}

// resolveCommand resolves a command name or alias to the resolved name and
// command definition. A near miss is only ever suggested, never run: "install"
// is two edits from "uninstall".
func (r *Runner) resolveCommand(name string) (string, Command, error) {
	resolvedName := r.Config.ResolveCommandName(name)
	if cmd, ok := r.Config.Commands[resolvedName]; ok {
		return resolvedName, cmd, nil
	}

	suggestions := r.Config.findSimilarCommands(name)
	if match := r.Config.FuzzyMatch(name); match != "" {
		suggestions = slices.DeleteFunc(suggestions, func(s string) bool { return s == match })
		suggestions = slices.Insert(suggestions, 0, match)
	}
	if len(suggestions) > 0 {
		return "", Command{}, fmt.Errorf("command not found: '%s'\nDid you mean: %s?", name, strings.Join(suggestions, ", "))
	}
	return "", Command{}, fmt.Errorf("command not found: '%s'\nRun 'imlazy help' to see available commands", name)
}

// shouldSkipIfUnchanged checks if the command should be skipped because nothing
// it depends on has changed since its last successful run.
func (r *Runner) shouldSkipIfUnchanged(name string, cmd Command, opts RunOptions) bool {
	if len(cmd.IfChanged) == 0 || opts.Force || opts.DryRun {
		return false
	}

	r.cacheMu.Lock()
	changed := r.Config.checkIfChanged(name, opts)
	r.cacheMu.Unlock()

	if !changed && !opts.Quiet {
		output.PrintInfo("Skipping '%s': no files changed", name)
	}
	return !changed
}

// buildCommandEnv computes the full environment for a command by layering its
// dotenv files and configured env vars over the current process environment.
// It does not mutate the process environment, so concurrent commands never
// clobber one another. The result is a "KEY=VALUE" slice for exec.Cmd.Env.
func (r *Runner) buildCommandEnv(cmd Command, opts RunOptions) ([]string, error) {
	env := envMap(os.Environ())

	// Dotenv files: global settings first, then command-specific (later wins).
	globalVars, err := r.Config.collectEnvFiles(r.Config.Settings.EnvFile, opts)
	if err != nil {
		return nil, fmt.Errorf("failed to load global env files: %w", err)
	}
	maps.Copy(env, globalVars)
	cmdVars, err := r.Config.collectEnvFiles(cmd.EnvFile, opts)
	if err != nil {
		return nil, fmt.Errorf("failed to load command env files: %w", err)
	}
	maps.Copy(env, cmdVars)

	// Configured [env] (global) then [commands.x.env] (command wins). These
	// override dotenv values, matching the previous ordering.
	r.applyConfigEnv(env, r.Config.Env, opts, true)
	r.applyConfigEnv(env, cmd.Env, opts, false)

	return envSlice(env), nil
}

// applyConfigEnv interpolates and overlays configured env vars onto env. In
// dry-run it prints the export notices and leaves env untouched (the command
// will not execute), mirroring the previous behavior.
func (r *Runner) applyConfigEnv(env map[string]string, vars map[string]string, opts RunOptions, global bool) {
	for key, value := range vars {
		interpolated := r.Config.interpolateVariables(value, nil)
		if opts.DryRun {
			if global {
				if opts.Verbose && !opts.Quiet {
					fmt.Printf("[dry-run] export %s=%s (global)\n", key, interpolated)
				}
			} else if !opts.Quiet {
				fmt.Printf("[dry-run] export %s=%s\n", key, interpolated)
			}
			continue
		}
		env[key] = interpolated
	}
}

// resolveWorkingDir computes the absolute working directory for a command: its
// dir field (interpolated, resolved relative to the config dir), or the config
// dir itself when no dir is set, so a command behaves the same from any
// subdirectory. It does not chdir the process — the directory is applied to the
// child via exec.Cmd.Dir, which is safe under parallel execution.
func (r *Runner) resolveWorkingDir(cmd Command, extraVars map[string]string, opts RunOptions) (string, error) {
	if cmd.Dir == "" {
		dir := r.Config.configDir
		if opts.DryRun && !opts.Quiet && dir != "" && dir != getCwd() {
			fmt.Printf("[dry-run] cd %s\n", dir)
		}
		return dir, nil
	}

	dir := r.Config.interpolateVariables(cmd.Dir, extraVars)
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(r.Config.configDir, dir)
	}

	if opts.DryRun {
		if !opts.Quiet {
			fmt.Printf("[dry-run] cd %s\n", dir)
		}
		return dir, nil
	}

	info, err := os.Stat(dir)
	if err != nil {
		return "", fmt.Errorf("failed to change to directory '%s': %w", dir, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("not a directory: '%s'", dir)
	}
	return dir, nil
}

// envMap parses a "KEY=VALUE" environment slice into a map.
func envMap(environ []string) map[string]string {
	m := make(map[string]string, len(environ))
	for _, kv := range environ {
		if before, after, ok := strings.Cut(kv, "="); ok {
			m[before] = after
		}
	}
	return m
}

// envSlice renders an environment map back into a "KEY=VALUE" slice.
func envSlice(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k, v := range m {
		out = append(out, k+"="+v)
	}
	return out
}

// runPreHooks runs a top-level command's pre hooks, stopping at a failure.
func (r *Runner) runPreHooks(name string, cmd Command, opts RunOptions) error {
	if opts.IsDependency {
		return nil
	}
	for _, hook := range cmd.Pre {
		if !opts.Quiet {
			output.PrintHeader("Running pre-hook: %s", hook)
		}
		if err := r.runHook(hook, opts); err != nil {
			return fmt.Errorf("pre-hook '%s' failed for command '%s': %w", hook, name, err)
		}
	}
	return nil
}

// runDependencies executes dependency commands either sequentially or in parallel.
func (r *Runner) runDependencies(name string, cmd Command, opts RunOptions) error {
	if r.Config.Settings.Parallel && len(cmd.Dep) > 0 {
		return r.runDepsParallel(cmd.Dep, opts)
	}

	for _, dep := range cmd.Dep {
		if err := r.runDependency(dep, opts); err != nil {
			return fmt.Errorf("dependency '%s' failed for command '%s': %w", dep, name, err)
		}
	}
	return nil
}

// executeWithRetry runs commands with retry logic and timeout handling.
func (r *Runner) executeWithRetry(cmd Command, extraVars map[string]string, opts RunOptions, name string) error {
	runCommands := cmd.Run.GetForCurrentPlatform()

	var timeout time.Duration
	if cmd.Timeout != "" {
		var err error
		timeout, err = time.ParseDuration(cmd.Timeout)
		if err != nil {
			return fmt.Errorf("invalid timeout '%s': %w", cmd.Timeout, err)
		}
	}

	var retryDelay time.Duration
	if cmd.RetryDelay != "" {
		var err error
		retryDelay, err = time.ParseDuration(cmd.RetryDelay)
		if err != nil {
			return fmt.Errorf("invalid retry_delay '%s': %w", cmd.RetryDelay, err)
		}
	}

	maxAttempts := 1
	if cmd.Retry > 0 {
		maxAttempts = cmd.Retry + 1
	}

	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if attempt > 1 {
			if !opts.Quiet {
				output.PrintWarning("Retry attempt %d/%d for '%s'", attempt, maxAttempts, name)
			}
			if retryDelay > 0 {
				time.Sleep(retryDelay)
			}
		}

		err := r.executeCommands(runCommands, extraVars, timeout, opts)
		if err == nil {
			return nil
		}
		lastErr = err

		if attempt < maxAttempts {
			if !opts.Quiet {
				output.PrintWarning("Command failed, will retry: %v", err)
			}
		}
	}
	return lastErr
}

// executeCommands runs the command list with optional timeout. Arguments after
// "--" replace {{args}} wherever it appears; when no step mentions it, they are
// appended to the last step only.
func (r *Runner) executeCommands(runCommands []string, extraVars map[string]string, timeout time.Duration, opts RunOptions) error {
	appendTo := -1
	if len(opts.Args) > 0 && !slices.ContainsFunc(runCommands, func(s string) bool { return strings.Contains(s, "{{args}}") }) {
		appendTo = len(runCommands) - 1
	}

	for i, command := range runCommands {
		interpolatedCmd := r.Config.interpolateVariables(command, extraVars)
		interpolatedCmd = r.resolvePlaceholders(interpolatedCmd, extraVars, opts)

		if i == appendTo {
			// A multi-line step ends in a newline; keep the args on its last line.
			interpolatedCmd = strings.TrimRight(interpolatedCmd, " \t\r\n") + " " + quoteArgs(opts.Args)
		}

		if opts.DryRun {
			if !opts.Quiet {
				fmt.Printf("[dry-run] %s %s\n", r.promptFor(opts), interpolatedCmd)
			}
			continue
		}

		if !opts.Quiet {
			output.PrintCommand("%s %s", r.promptFor(opts), interpolatedCmd)
		}

		if err := r.runWithTimeout(interpolatedCmd, timeout, opts); err != nil {
			return err
		}
	}
	return nil
}

// shellSafeArg matches arguments no shell would split or expand.
var shellSafeArg = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

// quoteArgs joins arguments for a shell command line, single-quoting those that
// need it so each one reaches the command exactly as the user typed it.
func quoteArgs(args []string) string {
	quoted := make([]string, len(args))
	for i, arg := range args {
		if !shellSafeArg.MatchString(arg) {
			arg = "'" + strings.ReplaceAll(arg, "'", `'\''`) + "'"
		}
		quoted[i] = arg
	}
	return strings.Join(quoted, " ")
}

// buildCommand creates an exec.Cmd that runs cmdStr through the configured
// shell. An empty shell uses the platform default (bash on unix, cmd on
// windows).
func buildCommand(ctx context.Context, shell, cmdStr string) *exec.Cmd {
	name, prefix := shellInvocation(shell)
	args := append(append([]string{}, prefix...), cmdStr)
	return exec.CommandContext(ctx, name, args...)
}

// shellInvocation resolves a shell setting into a command name and the
// arguments that precede the command string. An empty setting (or "auto" with
// no $SHELL) falls back to the platform default. A bare binary name gets the
// conventional command flag (/C for cmd, -c otherwise); a setting containing
// spaces is used verbatim so flags like "bash -lc" are honored.
func shellInvocation(shell string) (string, []string) {
	shell = strings.TrimSpace(shell)
	if shell == "auto" {
		shell = strings.TrimSpace(os.Getenv("SHELL"))
	}
	if shell == "" {
		if runtime.GOOS == "windows" {
			return "cmd", []string{"/C"}
		}
		return "bash", []string{"-c"}
	}

	fields := strings.Fields(shell)
	bin := fields[0]
	if len(fields) > 1 {
		return bin, fields[1:]
	}
	if base := strings.ToLower(filepath.Base(bin)); base == "cmd" || base == "cmd.exe" {
		return bin, []string{"/C"}
	}
	return bin, []string{"-c"}
}

// runWithTimeout executes a single command string with optional timeout,
// signal handling, output prefixing, and restart-mode process tracking.
func (r *Runner) runWithTimeout(interpolatedCmd string, timeout time.Duration, opts RunOptions) error {
	var ctx context.Context
	var cancel context.CancelFunc
	if timeout > 0 {
		ctx, cancel = context.WithTimeout(context.Background(), timeout)
	} else {
		ctx, cancel = context.WithCancel(context.Background())
	}
	defer cancel()

	cmdline, err := r.buildPrivilegedCommand(ctx, interpolatedCmd, opts)
	if err != nil {
		return err
	}
	if opts.Dir != "" {
		cmdline.Dir = opts.Dir
	}
	if opts.OutputPrefix != "" {
		// Multiplexed parallel output: prefix lines, detach stdin.
		stdout := output.NewPrefixWriter(os.Stdout, opts.OutputPrefix, opts.PrefixColor)
		stderr := output.NewPrefixWriter(os.Stderr, opts.OutputPrefix, opts.PrefixColor)
		cmdline.Stdout = stdout
		cmdline.Stderr = stderr
		defer stdout.Flush()
		defer stderr.Flush()
	} else {
		cmdline.Stdout = os.Stdout
		cmdline.Stderr = os.Stderr
		cmdline.Stdin = os.Stdin
	}

	if timeout > 0 || opts.Service {
		if cmdline.SysProcAttr == nil {
			cmdline.SysProcAttr = &syscall.SysProcAttr{}
		}
		cmdline.SysProcAttr.Setpgid = true

		sigChan := make(chan os.Signal, 1)
		signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
		defer signal.Stop(sigChan)

		if err := cmdline.Start(); err != nil {
			return fmt.Errorf("command failed to start: '%s'\n%w", interpolatedCmd, err)
		}
		r.setCurrentProcess(cmdline.Process)
		defer r.clearCurrentProcess()

		errChan := make(chan error, 1)
		go func() {
			errChan <- cmdline.Wait()
		}()

		select {
		case err := <-errChan:
			if err != nil {
				if r.consumeKilled() {
					// Killed deliberately by watch --restart; not a failure.
					return nil
				}
				return fmt.Errorf("command failed: '%s'\n%w", interpolatedCmd, err)
			}
		case <-ctx.Done():
			if cmdline.Process != nil {
				syscall.Kill(-cmdline.Process.Pid, syscall.SIGKILL)
			}
			<-errChan
			return fmt.Errorf("command timed out after %v: '%s'", timeout, interpolatedCmd)
		case sig := <-sigChan:
			if cmdline.Process != nil {
				syscall.Kill(-cmdline.Process.Pid, syscall.SIGTERM)
			}
			<-errChan
			return fmt.Errorf("command interrupted by %v: '%s'", sig, interpolatedCmd)
		}
	} else {
		if err := cmdline.Run(); err != nil {
			return fmt.Errorf("command failed: '%s'\n%w", interpolatedCmd, err)
		}
	}
	return nil
}

// setCurrentProcess records the running process for Terminate/Kill.
func (r *Runner) setCurrentProcess(p *os.Process) {
	r.procMu.Lock()
	defer r.procMu.Unlock()
	r.currentProc = p
	r.killed = false
}

func (r *Runner) clearCurrentProcess() {
	r.procMu.Lock()
	defer r.procMu.Unlock()
	r.currentProc = nil
}

// consumeKilled reports whether the current process was deliberately killed
// (watch --restart) and resets the flag.
func (r *Runner) consumeKilled() bool {
	r.procMu.Lock()
	defer r.procMu.Unlock()
	k := r.killed
	r.killed = false
	return k
}

// Terminate sends SIGTERM to the running command's process group. Used by
// watch mode with restart=true. Returns false if nothing is running.
func (r *Runner) Terminate() bool {
	r.procMu.Lock()
	defer r.procMu.Unlock()
	if r.currentProc == nil {
		return false
	}
	r.killed = true
	syscall.Kill(-r.currentProc.Pid, syscall.SIGTERM)
	return true
}

// Kill force-kills the running command's process group.
func (r *Runner) Kill() {
	r.procMu.Lock()
	defer r.procMu.Unlock()
	if r.currentProc != nil {
		r.killed = true
		syscall.Kill(-r.currentProc.Pid, syscall.SIGKILL)
	}
}

// padToWidth left-justifies names to a common width for aligned prefixes.
func padToWidth(name string, width int) string {
	return fmt.Sprintf("%-*s", width, name)
}

// maxNameLen returns the length of the longest name in the list.
func maxNameLen(names []string) int {
	max := 0
	for _, n := range names {
		if len(n) > max {
			max = len(n)
		}
	}
	return max
}

// runDepsParallel runs dependencies in parallel with prefixed output.
func (r *Runner) runDepsParallel(deps []string, opts RunOptions) error {
	var wg sync.WaitGroup
	errChan := make(chan error, len(deps))
	width := maxNameLen(deps)

	for i, dep := range deps {
		wg.Add(1)
		go func(depName string, idx int) {
			defer wg.Done()
			depOpts := opts
			depOpts.OutputPrefix = padToWidth(depName, width)
			depOpts.PrefixColor = idx
			if err := r.runDependency(depName, depOpts); err != nil {
				errChan <- fmt.Errorf("dependency '%s' failed: %w", depName, err)
			}
		}(dep, i)
	}

	wg.Wait()
	close(errChan)
	return <-errChan
}

// runCommandsParallel runs commands in parallel with prefixed output. They
// share one session, and all are claimed before any starts, so a command that
// is also a dependency of another runs once, with its own hooks and arguments.
func (r *Runner) runCommandsParallel(commands []string, opts RunOptions) error {
	type job struct {
		name string
		cmd  Command
		run  *commandRun
	}
	opts.session = newRunSession()
	var jobs []job
	var names []string
	for _, command := range commands {
		name, cmd, err := r.resolveCommand(command)
		if err != nil {
			return err
		}
		if run, first := opts.session.claim(name); first {
			jobs = append(jobs, job{name, cmd, run})
			names = append(names, name)
		}
	}
	if err := r.Config.checkCycles(names...); err != nil {
		return err
	}

	var wg sync.WaitGroup
	errChan := make(chan error, len(jobs))
	width := maxNameLen(names)

	for i, j := range jobs {
		wg.Add(1)
		go func(j job, idx int) {
			defer wg.Done()
			cmdOpts := opts
			cmdOpts.OutputPrefix = padToWidth(j.name, width)
			cmdOpts.PrefixColor = idx
			if err := r.execute(j.name, j.cmd, cmdOpts, j.run); err != nil {
				errChan <- fmt.Errorf("command '%s' failed: %w", j.name, err)
			}
		}(j, i)
	}

	wg.Wait()
	close(errChan)
	return <-errChan
}

// Legacy methods on Config for backward compatibility.

// RunCommand executes a command by name with default options.
// Deprecated: Use Runner.RunCommand instead.
func (c *Config) RunCommand(name string) error {
	return NewRunner(c).RunCommand(name)
}

// RunCommandWithOptions executes a command with the specified options.
// Deprecated: Use Runner.RunCommandWithOptions instead.
func (c *Config) RunCommandWithOptions(name string, opts RunOptions) error {
	return NewRunner(c).RunCommandWithOptions(name, opts)
}

// RunMultipleCommands runs multiple commands sequentially or in parallel.
// Deprecated: Use Runner.RunMultipleCommands instead.
func (c *Config) RunMultipleCommands(commands []string, opts RunOptions, parallel bool) error {
	return NewRunner(c).RunMultipleCommands(commands, opts, parallel)
}

// writeTargets is a command's `writes` list with variables expanded and
// relative paths taken from the command's working directory.
func (r *Runner) writeTargets(cmd Command, extraVars map[string]string, dir string) []string {
	out := make([]string, 0, len(cmd.Writes))
	for _, p := range cmd.Writes {
		p = strings.TrimSpace(r.Config.interpolateVariables(p, extraVars))
		if p == "" {
			continue
		}
		if !filepath.IsAbs(p) && dir != "" {
			p = filepath.Join(dir, p)
		}
		out = append(out, p)
	}
	return out
}

// promptFor is the prompt character printed before a step: "$" for the
// invoking user, "#" for a step that runs as root.
func (r *Runner) promptFor(opts RunOptions) string {
	mode := decidePrivilege(opts.Escalate, os.Geteuid(), os.Getenv("SUDO_USER"))
	if mode == privEscalate || (mode == privAsIs && os.Geteuid() == 0) {
		return "#"
	}
	return "$"
}

// buildPrivilegedCommand is buildCommand plus the privilege decision: an
// escalated step is wrapped in the privilege tool, and a step of a
// non-escalated command run from a sudo'd root is demoted to the invoking
// user. The environment is applied either way; note that sudo applies its
// own environment policy on top (use "sudo -E" as the tool to keep it).
func (r *Runner) buildPrivilegedCommand(ctx context.Context, cmdStr string, opts RunOptions) (*exec.Cmd, error) {
	env := opts.Env
	if env == nil {
		env = os.Environ()
	}
	mode := decidePrivilege(opts.Escalate, os.Geteuid(), os.Getenv("SUDO_USER"))
	if mode != privAsIs && !supportsPrivilege() {
		return nil, fmt.Errorf("escalate is not supported on %s", runtime.GOOS)
	}

	switch mode {
	case privEscalate:
		shell, prefix := shellInvocation(r.Config.Settings.Shell)
		tool := escalator(r.Config.Settings.Escalate)
		args := append(append(append([]string{}, tool[1:]...), "--", shell), prefix...)
		args = append(args, cmdStr)
		c := exec.CommandContext(ctx, tool[0], args...)
		c.Env = env
		return c, nil

	case privDemote:
		name := invokingUser()
		cred, u, err := demotedCredential(name)
		if err != nil {
			return nil, err
		}
		r.noteDemotionOnce(name)
		c := buildCommand(ctx, r.Config.Settings.Shell, cmdStr)
		c.Env = demotedEnv(env, u)
		c.SysProcAttr = &syscall.SysProcAttr{Credential: cred}
		return c, nil
	}

	c := buildCommand(ctx, r.Config.Settings.Shell, cmdStr)
	c.Env = env
	return c, nil
}

// noteDemotionOnce says once per run that steps are being handed back to
// the invoking user, so a `sudo imlazy install` habit is corrected rather
// than silently tolerated.
func (r *Runner) noteDemotionOnce(name string) {
	r.procMu.Lock()
	defer r.procMu.Unlock()
	if r.demotionNoted {
		return
	}
	r.demotionNoted = true
	output.PrintInfo("Running as root via sudo; steps that do not need root run as %s. Only commands marked escalate = true need it, so plain 'imlazy' is enough.", name)
}
