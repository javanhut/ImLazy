package parser

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/javanhut/imlazy/glob"
)

func (c *Config) ifChangedCacheFile() string {
	return filepath.Join(c.configDir, ".lazy", "if_changed.json")
}

func (c *Config) readIfChangedCache() map[string]string {
	cache := make(map[string]string)
	if data, err := os.ReadFile(c.ifChangedCacheFile()); err == nil {
		json.Unmarshal(data, &cache)
	}
	return cache
}

func ifChangedKey(cmdName string, patterns []string) string {
	return cmdName + ":" + strings.Join(patterns, ",")
}

// checkIfChanged reports whether a command has to run: its fingerprint differs
// from the last successful run, or a declared output is missing.
func (c *Config) checkIfChanged(cmdName string, opts RunOptions) bool {
	fingerprint, outputsPresent := c.fingerprint(cmdName, opts)
	if !outputsPresent {
		return true
	}
	key := ifChangedKey(cmdName, c.Commands[cmdName].IfChanged)
	return c.readIfChangedCache()[key] != fingerprint
}

// updateIfChangedCache records the current fingerprint of a command.
func (c *Config) updateIfChangedCache(cmdName string, opts RunOptions) error {
	cacheFile := c.ifChangedCacheFile()
	if err := os.MkdirAll(filepath.Dir(cacheFile), 0755); err != nil {
		return err
	}

	cache := c.readIfChangedCache()
	fingerprint, _ := c.fingerprint(cmdName, opts)
	cache[ifChangedKey(cmdName, c.Commands[cmdName].IfChanged)] = fingerprint

	data, err := json.MarshalIndent(cache, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(cacheFile, data, 0644)
}

// fingerprint hashes everything that makes a command stale: its if_changed
// files, its run lines (so `build backend=x11` and `build backend=wayland`
// differ) and its arguments. Dependencies that declare if_changed are included,
// so a change to a library's sources also rebuilds what depends on it.
// outputsPresent is false when any declared output matches nothing on disk.
func (c *Config) fingerprint(cmdName string, opts RunOptions) (hash string, outputsPresent bool) {
	hasher := sha256.New()
	fmt.Fprintf(hasher, "args %q\n", opts.Args)
	outputsPresent = true

	seen := map[string]bool{}
	var visit func(name string)
	visit = func(name string) {
		name = c.ResolveCommandName(name)
		if seen[name] {
			return
		}
		seen[name] = true

		cmd := c.Commands[name]
		for _, dep := range cmd.Dep {
			visit(dep)
		}
		if len(cmd.IfChanged) == 0 {
			return
		}

		fmt.Fprintf(hasher, "command %q\n", name)
		for _, line := range cmd.Run.GetForCurrentPlatform() {
			fmt.Fprintf(hasher, "run %q\n", c.interpolateVariables(line, opts.NamedArgs))
		}
		for _, pattern := range cmd.IfChanged {
			c.hashFiles(hasher, c.interpolateVariables(pattern, opts.NamedArgs))
		}
		for _, pattern := range cmd.Outputs {
			if len(c.matchFiles(c.interpolateVariables(pattern, opts.NamedArgs))) == 0 {
				outputsPresent = false
			}
		}
	}
	visit(cmdName)

	return hex.EncodeToString(hasher.Sum(nil)), outputsPresent
}

// hashFiles writes the path and modification time of every match to w.
func (c *Config) hashFiles(w io.Writer, pattern string) {
	for _, match := range c.matchFiles(pattern) {
		if info, err := os.Stat(match); err == nil {
			fmt.Fprintf(w, "file %q %d\n", match, info.ModTime().UnixNano())
		}
	}
}

// matchFiles expands a glob pattern relative to the config directory.
func (c *Config) matchFiles(pattern string) []string {
	if !strings.Contains(pattern, "**") {
		if !filepath.IsAbs(pattern) {
			pattern = filepath.Join(c.configDir, pattern)
		}
		matches, _ := filepath.Glob(pattern)
		return matches
	}

	root := c.configDir
	if root == "" {
		root = "."
	}
	var matches []string
	filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if entry.IsDir() {
			// Bookkeeping that changes on its own, including our own cache.
			switch entry.Name() {
			case ".git", ".ivaldi", ".lazy":
				return filepath.SkipDir
			}
			return nil
		}
		if rel, err := filepath.Rel(root, path); err == nil && matchGlobPattern(pattern, filepath.ToSlash(rel)) {
			matches = append(matches, path)
		}
		return nil
	})
	return matches
}

// matchGlobPattern matches a path against a pattern, with full ** support
// (including suffixes that contain path separators and multiple **).
func matchGlobPattern(pattern, path string) bool {
	return glob.Match(pattern, path)
}
