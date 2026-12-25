// Package parser provides configuration loading, command resolution, and
// execution for ImLazy.
package parser

import (
	"runtime"
	"time"
)

// Settings holds global configuration options that apply to all commands.
type Settings struct {
	Default     string   `toml:"default"`
	Parallel    bool     `toml:"parallel"`
	Include     []string `toml:"include"`
	EnvFile     []string `toml:"env_file"`
	Notify      *bool    `toml:"notify"`
	NotifyAfter string   `toml:"notify_after"`
	// Shell selects the shell used to run commands. Empty uses the platform
	// default (bash on unix, cmd on windows). A bare name like "ravenshell" or
	// "sh" is invoked as "<shell> -c <command>"; include flags to override
	// (e.g. "bash -lc"). The special value "auto" uses $SHELL. Overridable at
	// runtime with the IMLAZY_SHELL environment variable.
	Shell string `toml:"shell"`
	// Escalate is the privilege tool used for commands marked escalate =
	// true: "sudo" (the default), "doas", "run0", or a tool with flags such
	// as "sudo -E". Overridable at runtime with IMLAZY_ESCALATE.
	Escalate string `toml:"escalate"`
}

// Config represents the full lazy.toml configuration.
type Config struct {
	Settings  Settings           `toml:"settings"`
	Variables map[string]string  `toml:"variables"`
	Env       map[string]string  `toml:"env"`
	Commands  map[string]Command `toml:"commands"`
	// Internal fields
	configPath string
	configDir  string
	aliasMap   map[string]string
	detectedAs string
}

// Command represents a single command definition in the configuration.
type Command struct {
	Desc      string            `toml:"desc"`
	Run       PlatformRun       `toml:"run"`
	Env       map[string]string `toml:"env"`
	Dep       []string          `toml:"dep"`
	Alias     []string          `toml:"alias"`
	Watch     []string          `toml:"watch"`
	IfChanged []string          `toml:"if_changed"`
	// Outputs lists the files the command produces. With if_changed, the
	// command also runs when any of them is missing.
	Outputs    []string `toml:"outputs"`
	Dir        string   `toml:"dir"`
	Timeout    string   `toml:"timeout"`
	Pre        []string `toml:"pre"`
	Post       []string `toml:"post"`
	PostAlways bool     `toml:"post_always"`
	Retry      int      `toml:"retry"`
	RetryDelay string   `toml:"retry_delay"`
	EnvFile    []string `toml:"env_file"`
	Restart    bool     `toml:"restart"`
	// Escalate runs this command's own steps through the privilege tool
	// ([settings] escalate, default sudo). Dependencies, pre and post hooks
	// still run as the invoking user, which is what keeps a build out of
	// root's hands when only the install step needs it.
	Escalate bool `toml:"escalate"`
	// Writes lists the paths an escalated command writes to. When every
	// one of them is writable by the invoking user -- a /usr/local that
	// belongs to a group the user is in -- the steps run as that user and
	// the privilege tool is never invoked. A path that does not exist yet is
	// judged by its nearest existing ancestor, since creating it is a write
	// to that directory. Relative paths are taken from the command's dir.
	// Without this list, escalate = true always goes through the tool.
	Writes []string `toml:"writes"`
}

// PlatformRun handles both simple run arrays and platform-specific runs.
type PlatformRun struct {
	Default []string
	ByOS    map[string][]string
}

// UnmarshalTOML implements custom TOML unmarshaling for PlatformRun.
func (p *PlatformRun) UnmarshalTOML(data any) error {
	p.ByOS = make(map[string][]string)

	switch v := data.(type) {
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok {
				p.Default = append(p.Default, s)
			}
		}
	case map[string]any:
		for platform, cmds := range v {
			if arr, ok := cmds.([]any); ok {
				var commands []string
				for _, item := range arr {
					if s, ok := item.(string); ok {
						commands = append(commands, s)
					}
				}
				p.ByOS[platform] = commands
			}
		}
	}
	return nil
}

// GetForCurrentPlatform returns commands for the current OS, falling back to default.
func (p *PlatformRun) GetForCurrentPlatform() []string {
	if cmds, ok := p.ByOS[runtime.GOOS]; ok {
		return cmds
	}
	return p.Default
}

// AllCommands returns every run line defined for the command, across all
// platforms. Validation checks them all, not just the current platform's.
func (p *PlatformRun) AllCommands() []string {
	lines := append([]string(nil), p.Default...)
	for _, cmds := range p.ByOS {
		lines = append(lines, cmds...)
	}
	return lines
}

// RunOptions holds options for running commands.
type RunOptions struct {
	DryRun       bool
	Verbose      bool
	Quiet        bool
	Force        bool
	Args         []string
	NamedArgs    map[string]string
	IsDependency bool
	// OutputPrefix, when non-empty, prefixes every output line with a
	// colored label (used for multiplexed parallel output).
	OutputPrefix string
	// PrefixColor selects the color used for OutputPrefix.
	PrefixColor int
	// Service marks a long-running command managed by watch --restart;
	// it runs in its own process group so it can be killed and restarted.
	Service bool
	// Escalate is set for the steps of a command marked escalate = true. It
	// is set on the executing options only, never on those handed to
	// dependencies or hooks.
	Escalate bool
	// Env, when non-nil, is the full environment for the child process. It is
	// built per-command (layering dotenv files and configured env over the
	// process environment) so parallel commands never mutate shared global
	// state. Empty means inherit the process environment.
	Env []string
	// Dir, when non-empty, is the working directory for the child process,
	// applied via exec.Cmd.Dir instead of a process-wide chdir.
	Dir string
	// session tracks what has already run in this invocation.
	session *runSession
}

// HistoryEntry represents a command execution in history.
type HistoryEntry struct {
	Command   string    `json:"command"`
	Args      []string  `json:"args"`
	Timestamp time.Time `json:"timestamp"`
	ExitCode  int       `json:"exit_code"`
}

// CommandInfo holds command metadata for display in the TUI and help output.
type CommandInfo struct {
	Name        string
	Description string
	Aliases     []string
	Run         []string
}
