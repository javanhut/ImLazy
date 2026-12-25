package main

import (
	"errors"
	"fmt"
	"os/exec"
	"syscall"
	"testing"
)

func TestExitCodeFor(t *testing.T) {
	tests := []struct {
		name   string
		script string
		want   int
	}{
		{"success", "exit 0", 0},
		{"code 1", "exit 1", 1},
		{"code 3", "exit 3", 3},
		{"code 42", "exit 42", 42},
		{"signal", "kill -TERM $$", 128 + int(syscall.SIGTERM)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := exec.Command("sh", "-c", tt.script).Run()
			if got := exitCodeFor(err); got != tt.want {
				t.Errorf("exitCodeFor(%v) = %d, want %d", err, got, tt.want)
			}
			if err != nil {
				wrapped := fmt.Errorf("task %q: %w", "x", fmt.Errorf("step: %w", err))
				if got := exitCodeFor(wrapped); got != tt.want {
					t.Errorf("wrapped: got %d, want %d", got, tt.want)
				}
			}
		})
	}
	if got := exitCodeFor(nil); got != 0 {
		t.Errorf("nil: got %d", got)
	}
	if got := exitCodeFor(errors.New("boom")); got != 1 {
		t.Errorf("plain error: got %d", got)
	}
}
