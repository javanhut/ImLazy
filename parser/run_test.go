package parser

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// project writes a lazy.toml into a temp dir, chdirs there and loads it.
func project(t *testing.T, toml string) (*Runner, string) {
	t.Helper()
	dir := chdirTemp(t)
	if err := os.WriteFile("lazy.toml", []byte(toml), 0644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	return NewRunner(cfg), dir
}

func mustRun(t *testing.T, r *Runner, name string, opts RunOptions) {
	t.Helper()
	opts.Quiet = true
	if err := r.RunCommandWithOptions(name, opts); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
}

// expectLog checks the lines commands appended to the log file, then clears it.
func expectLog(t *testing.T, dir, want string) {
	t.Helper()
	path := filepath.Join(dir, "log")
	data, _ := os.ReadFile(path)
	if got := strings.Join(strings.Split(strings.TrimSpace(string(data)), "\n"), " "); got != want {
		t.Errorf("log = %q, want %q", got, want)
	}
	os.Remove(path)
}

func TestTypoIsSuggestedNotRun(t *testing.T) {
	r, dir := project(t, `
[commands.uninstall]
run = ["echo uninstall >> log"]
`)
	err := r.RunCommandWithOptions("install", RunOptions{Quiet: true})
	if err == nil || !strings.Contains(err.Error(), "Did you mean: uninstall?") {
		t.Errorf("err = %v", err)
	}
	expectLog(t, dir, "")
}

const diamond = `
[commands.gen]
run = ["sleep 0.05; echo gen >> log"]
[commands.a]
dep = ["gen"]
run = ["true"]
[commands.b]
dep = ["gen"]
run = ["true"]
[commands.all]
dep = ["a", "b"]
run = ["echo all >> log"]
`

func TestSharedDependencyRunsOnce(t *testing.T) {
	for _, settings := range []string{"", "[settings]\nparallel = true\n"} {
		r, dir := project(t, settings+diamond)
		mustRun(t, r, "all", RunOptions{})
		expectLog(t, dir, "gen all")
		// Each invocation starts fresh (watch mode reuses the runner).
		mustRun(t, r, "all", RunOptions{})
		expectLog(t, dir, "gen all")
	}
}

func TestParallelCommandsShareDependencies(t *testing.T) {
	r, dir := project(t, diamond)
	if err := r.RunMultipleCommands([]string{"a", "gen", "b", "a"}, RunOptions{Quiet: true}, true); err != nil {
		t.Fatal(err)
	}
	expectLog(t, dir, "gen")
}

func TestCyclesFailInsteadOfHanging(t *testing.T) {
	r, _ := project(t, `
[commands.a]
dep = ["bee"]
run = ["true"]
[commands.b]
alias = ["bee"]
dep = ["a"]
run = ["true"]
[commands.pre]
pre = ["needs-pre"]
run = ["true"]
[commands.needs-pre]
dep = ["pre"]
run = ["true"]
[commands.post]
post = ["a"]
run = ["true"]
`)
	run := func(names ...string) {
		t.Helper()
		done := make(chan error, 1)
		go func() { done <- r.RunMultipleCommands(names, RunOptions{Quiet: true}, len(names) > 1) }()
		select {
		case err := <-done:
			if err == nil || !strings.Contains(err.Error(), "circular") {
				t.Errorf("%v: err = %v", names, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%v: deadlock", names)
		}
	}
	run("a")
	run("a", "b")
	run("pre")
	run("post")
}

func TestPostHookMayDependOnItsCommand(t *testing.T) {
	r, dir := project(t, `
[commands.build]
post = ["install"]
run = ["echo build >> log"]
[commands.install]
dep = ["build"]
run = ["echo install >> log"]
`)
	mustRun(t, r, "build", RunOptions{})
	expectLog(t, dir, "build install")
}

func TestIfChanged(t *testing.T) {
	r, dir := project(t, `
[variables]
mode = "debug"
[commands.lib]
run = ["echo lib >> log"]
if_changed = ["lib/**/*.txt"]
[commands.build]
dep = ["lib"]
run = ["echo build >> log; echo {{mode}} > out"]
if_changed = ["src.txt"]
outputs = ["out"]
[commands.package]
dep = ["build"]
run = ["echo package >> log"]
`)
	os.Mkdir("lib", 0755)
	touch := func(name string, age time.Duration) {
		t.Helper()
		os.WriteFile(name, nil, 0644)
		when := time.Now().Add(-age)
		if err := os.Chtimes(name, when, when); err != nil {
			t.Fatal(err)
		}
	}
	touch("src.txt", 3*time.Hour)
	touch("lib/x.txt", 3*time.Hour)

	mustRun(t, r, "package", RunOptions{})
	expectLog(t, dir, "lib build package")
	mustRun(t, r, "package", RunOptions{})
	expectLog(t, dir, "package")

	os.Remove("out")
	mustRun(t, r, "package", RunOptions{})
	expectLog(t, dir, "build package")

	touch("src.txt", 2*time.Hour)
	mustRun(t, r, "package", RunOptions{})
	expectLog(t, dir, "build package")

	// A dependency's sources count, even if the dependency was already rerun.
	touch("lib/x.txt", 2*time.Hour)
	mustRun(t, r, "lib", RunOptions{})
	mustRun(t, r, "package", RunOptions{})
	expectLog(t, dir, "lib build package")

	mustRun(t, r, "package", RunOptions{NamedArgs: map[string]string{"mode": "release"}})
	expectLog(t, dir, "build package")

	mustRun(t, r, "package", RunOptions{Force: true})
	expectLog(t, dir, "lib build package")
}

func TestCommandsRunFromConfigDir(t *testing.T) {
	r, dir := project(t, `
[commands.build]
run = ["echo build >> log"]
if_changed = ["src.txt"]
`)
	os.WriteFile("src.txt", nil, 0644)
	os.Mkdir("sub", 0755)
	mustRun(t, r, "build", RunOptions{})
	expectLog(t, dir, "build")

	if err := os.Chdir("sub"); err != nil {
		t.Fatal(err)
	}
	mustRun(t, r, "build", RunOptions{})
	expectLog(t, dir, "")
	mustRun(t, r, "build", RunOptions{Force: true})
	expectLog(t, dir, "build")
}

func TestPassthroughArgs(t *testing.T) {
	r, dir := project(t, `
[commands.last]
run = ["echo first >> log", """
printf '<%s>\\n' >> log
"""]
[commands.placed]
run = ["printf '[%s]\\n' {{args}} >> log", "echo done >> log"]
`)
	args := []string{"two words", "it's", "$HOME", "*", "", "-v"}
	mustRun(t, r, "last", RunOptions{Args: args})
	expectLog(t, dir, "first <two words> <it's> <$HOME> <*> <> <-v>")
	mustRun(t, r, "placed", RunOptions{Args: args})
	expectLog(t, dir, "[two words] [it's] [$HOME] [*] [] [-v] done")
}

func TestCommandWithoutRun(t *testing.T) {
	r, dir := project(t, `
[commands.build]
run = ["echo build >> log"]
[commands.all]
dep = ["build"]
[commands.empty]
desc = "nothing"
[commands.elsewhere]
dep = ["build"]
run.plan9 = ["true"]
`)
	mustRun(t, r, "all", RunOptions{})
	expectLog(t, dir, "build")
	for _, name := range []string{"empty", "elsewhere"} {
		if err := r.RunCommandWithOptions(name, RunOptions{Quiet: true}); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
	expectLog(t, dir, "")
}
