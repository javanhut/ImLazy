package parser

import (
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
)

// Privilege handling for commands.
//
// A command marked `escalate = true` has its steps run through the privilege
// tool (sudo by default); everything else, including that command's
// dependencies, runs as the invoking user. The point is `imlazy install`:
// the build it depends on must never run as root, and only the copy into
// /usr needs to. Before this, the only way to get the copy done was
// `sudo imlazy install`, which built as root too and left root-owned files
// in ~/.cargo, ~/go and the target directory.
//
// When imlazy itself is run under sudo anyway, non-escalated steps are run as
// the invoking user (SUDO_USER) rather than as root, so the old habit does no
// harm. A genuine root session (no SUDO_USER) runs everything as root.

// privMode is how one step is to be run.
type privMode int

const (
	privAsIs     privMode = iota // as this process
	privEscalate                 // through the privilege tool
	privDemote                   // as the invoking user, from a sudo'd root
)

// decidePrivilege picks the mode for a step. Pure, so it can be tested
// without root: euid is this process's effective uid, sudoUser is $SUDO_USER.
func decidePrivilege(escalate bool, euid int, sudoUser string) privMode {
	root := euid == 0
	switch {
	case escalate && !root:
		return privEscalate
	case !escalate && root && sudoUser != "" && sudoUser != "root":
		return privDemote
	default:
		return privAsIs
	}
}

// writableByMe reports whether this process can write path: the path itself
// when it exists, otherwise the nearest existing ancestor, since installing a
// new file is a write to its directory. It is the real access(2) check, so
// supplementary groups count: a setgid, group-writable /usr/local/bin owned
// by wheel answers yes to a wheel member and no to anyone else.
func writableByMe(path string) bool {
	p := filepath.Clean(path)
	for {
		if _, err := os.Lstat(p); err == nil {
			const wOK = 2
			return syscall.Access(p, wOK) == nil
		}
		parent := filepath.Dir(p)
		if parent == p {
			return false
		}
		p = parent
	}
}

// needsRoot decides whether an escalated command has to go through the
// privilege tool at all. With no `writes` list the answer is yes, as it
// always was. With one, it is yes only if some listed path is not writable by
// this user -- so on a system whose /usr/local belongs to a group the user is
// in, `imlazy install` runs at the user's own prompt and never asks for a
// password, and on any other system it escalates exactly as before.
func needsRoot(writes []string) bool {
	if len(writes) == 0 {
		return true
	}
	for _, p := range writes {
		if !writableByMe(p) {
			return true
		}
	}
	return false
}

// escalator is the privilege tool and its flags, as argv. The setting is
// [settings] escalate (or $IMLAZY_ESCALATE); empty means sudo. A tool given
// with flags ("sudo -E", "doas", "run0") is used verbatim.
func escalator(setting string) []string {
	if env := strings.TrimSpace(os.Getenv("IMLAZY_ESCALATE")); env != "" {
		setting = env
	}
	fields := strings.Fields(setting)
	if len(fields) == 0 {
		return []string{"sudo"}
	}
	return fields
}

// invokingUser is the account that ran sudo, or "" when this is not a
// sudo'd root.
func invokingUser() string {
	if os.Geteuid() != 0 {
		return ""
	}
	u := os.Getenv("SUDO_USER")
	if u == "root" {
		return ""
	}
	return u
}

// demotedCredential resolves a user name into the credential a child needs
// to run as that account, with supplementary groups so device access (video,
// input, ...) is the same as at the user's own prompt.
func demotedCredential(name string) (*syscall.Credential, *user.User, error) {
	u, err := user.Lookup(name)
	if err != nil {
		return nil, nil, fmt.Errorf("cannot look up SUDO_USER %q: %w", name, err)
	}
	uid, err := strconv.Atoi(u.Uid)
	if err != nil {
		return nil, nil, fmt.Errorf("bad uid for %q: %w", name, err)
	}
	gid, err := strconv.Atoi(u.Gid)
	if err != nil {
		return nil, nil, fmt.Errorf("bad gid for %q: %w", name, err)
	}
	var groups []uint32
	if ids, err := u.GroupIds(); err == nil {
		for _, g := range ids {
			if n, err := strconv.Atoi(g); err == nil {
				groups = append(groups, uint32(n))
			}
		}
	}
	return &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid), Groups: groups}, u, nil
}

// demotedEnv rewrites the environment a demoted child sees: HOME, USER and
// LOGNAME become the invoking user's, and the SUDO_* variables go, so a
// build tool looking for its caches (cargo, go, rustup) finds the user's and
// not root's.
func demotedEnv(env []string, u *user.User) []string {
	out := make([]string, 0, len(env)+3)
	for _, kv := range env {
		key, _, _ := strings.Cut(kv, "=")
		switch key {
		case "HOME", "USER", "LOGNAME", "SUDO_USER", "SUDO_UID", "SUDO_GID", "SUDO_COMMAND":
			continue
		}
		out = append(out, kv)
	}
	return append(out, "HOME="+u.HomeDir, "USER="+u.Username, "LOGNAME="+u.Username)
}

// supportsPrivilege reports whether this platform can escalate or demote.
func supportsPrivilege() bool {
	return runtime.GOOS != "windows"
}
