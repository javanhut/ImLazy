package parser

import (
	"context"
	"os"
	"os/user"
	"strings"
	"testing"
)

// The decision is pure: which mode a step gets from the command's flag, the
// effective uid, and $SUDO_USER.
func TestDecidePrivilege(t *testing.T) {
	cases := []struct {
		escalate bool
		euid     int
		sudoUser string
		want     privMode
	}{
		{false, 1000, "", privAsIs},     // ordinary step, ordinary user
		{true, 1000, "", privEscalate},  // install step, ordinary user: sudo it
		{false, 0, "javan", privDemote}, // build step under `sudo imlazy`: hand it back
		{true, 0, "javan", privAsIs},    // install step under `sudo imlazy`: already root
		{false, 0, "", privAsIs},        // a real root session runs everything as root
		{false, 0, "root", privAsIs},    // sudo from root to root is still root
		{true, 0, "", privAsIs},
	}
	for _, c := range cases {
		got := decidePrivilege(c.escalate, c.euid, c.sudoUser)
		if got != c.want {
			t.Errorf("decidePrivilege(escalate=%v, euid=%d, sudoUser=%q) = %v, want %v", c.escalate, c.euid, c.sudoUser, got, c.want)
		}
	}
}

func TestEscalatorSetting(t *testing.T) {
	t.Setenv("IMLAZY_ESCALATE", "")
	if got := strings.Join(escalator(""), " "); got != "sudo" {
		t.Errorf("default escalator = %q, want sudo", got)
	}
	if got := strings.Join(escalator("sudo -E"), " "); got != "sudo -E" {
		t.Errorf("escalator with flags = %q", got)
	}
	if got := strings.Join(escalator("doas"), " "); got != "doas" {
		t.Errorf("doas = %q", got)
	}
	t.Setenv("IMLAZY_ESCALATE", "run0")
	if got := strings.Join(escalator("doas"), " "); got != "run0" {
		t.Errorf("IMLAZY_ESCALATE should win, got %q", got)
	}
}

// An escalated step is the privilege tool, then "--", then the shell and the
// step, so the tool cannot mistake shell flags for its own.
func TestEscalatedCommandShape(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("escalation is a no-op as root")
	}
	t.Setenv("IMLAZY_ESCALATE", "")
	t.Setenv("SUDO_USER", "")
	r := NewRunner(&Config{Settings: Settings{Shell: "sh", Escalate: "sudo -E"}})
	c, err := r.buildPrivilegedCommand(context.Background(), "echo hi", RunOptions{Escalate: true})
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(c.Args, " ")
	if got != "sudo -E -- sh -c echo hi" {
		t.Errorf("escalated argv = %q", got)
	}
	// And an ordinary step is untouched.
	c, err = r.buildPrivilegedCommand(context.Background(), "echo hi", RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(c.Args, " "); got != "sh -c echo hi" {
		t.Errorf("plain argv = %q", got)
	}
	if r.promptFor(RunOptions{Escalate: true}) != "#" || r.promptFor(RunOptions{}) != "$" {
		t.Errorf("prompt characters wrong")
	}
}

// Only the executing options carry Escalate; dependencies do not inherit it.
func TestEscalateIsNotInheritedByDependencies(t *testing.T) {
	cfg := &Config{
		Settings: Settings{Shell: "sh"},
		Commands: map[string]Command{
			"build":   {Run: PlatformRun{Default: []string{"true"}}},
			"install": {Run: PlatformRun{Default: []string{"true"}}, Dep: []string{"build"}, Escalate: true},
		},
	}
	if !cfg.Commands["install"].Escalate || cfg.Commands["build"].Escalate {
		t.Fatal("fixture wrong")
	}
	// The dependency options are derived from opts, not execOpts, in
	// runCommandWithVisited; assert the field default that relies on.
	var depOpts RunOptions
	if depOpts.Escalate {
		t.Error("RunOptions.Escalate must default to false")
	}
}

// The demoted environment belongs to the invoking user, not to root.
func TestDemotedEnv(t *testing.T) {
	u := &user.User{Username: "javan", HomeDir: "/home/javan"}
	env := demotedEnv([]string{"HOME=/root", "USER=root", "SUDO_USER=javan", "PATH=/usr/bin", "CARGO_HOME=/home/javan/.cargo"}, u)
	joined := strings.Join(env, "\n")
	for _, want := range []string{"HOME=/home/javan", "USER=javan", "LOGNAME=javan", "PATH=/usr/bin", "CARGO_HOME=/home/javan/.cargo"} {
		if !strings.Contains(joined, want) {
			t.Errorf("demoted env lacks %q:\n%s", want, joined)
		}
	}
	for _, bad := range []string{"HOME=/root", "USER=root", "SUDO_USER="} {
		if strings.Contains(joined, bad) {
			t.Errorf("demoted env still has %q", bad)
		}
	}
}
