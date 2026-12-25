package watcher

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestMatchesPattern(t *testing.T) {
	dir := t.TempDir()
	w := &Watcher{dir: dir, patterns: []string{"src/**/*.go", "*.toml"}}
	for path, want := range map[string]bool{
		"src/main.go":     true,
		"src/a/b/main.go": true,
		"main.go":         false,
		"lazy.toml":       true,
		"sub/lazy.toml":   true, // bare patterns match the basename
		"src/main.txt":    false,
	} {
		if got := w.matchesPattern(filepath.Join(dir, path)); got != want {
			t.Errorf("matchesPattern(%q) = %v, want %v", path, got, want)
		}
	}
}

// The watched directory is not the test's working directory, as when imlazy is
// run from a subdirectory of the project.
func TestWatcherFiresForMatchingFiles(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0755); err != nil {
		t.Fatal(err)
	}
	fired := make(chan struct{}, 10)
	w, err := NewWatcher(dir, []string{"**/*.go"}, 100, func() error {
		fired <- struct{}{}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Start(); err != nil {
		t.Fatal(err)
	}
	defer w.Stop()

	write := func(name string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "sub", name), []byte("x"), 0644); err != nil {
			t.Fatal(err)
		}
	}

	write("notes.txt")
	select {
	case <-fired:
		t.Fatal("fired for a file that matches no pattern")
	case <-time.After(400 * time.Millisecond):
	}

	write("main.go")
	select {
	case <-fired:
	case <-time.After(5 * time.Second):
		t.Fatal("did not fire for a matching file")
	}
}
