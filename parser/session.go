package parser

import (
	"fmt"
	"slices"
	"sync"
)

// runSession tracks which commands have run in one invocation, so a dependency
// shared by several commands runs once even when they run in parallel.
type runSession struct {
	mu   sync.Mutex
	runs map[string]*commandRun
}

// commandRun is the outcome of one command; err is readable once done closes.
type commandRun struct {
	done chan struct{}
	err  error
}

func newRunSession() *runSession {
	return &runSession{runs: map[string]*commandRun{}}
}

// claim returns the run registered for name. first reports whether the caller
// registered it and must therefore execute the command and call finish.
func (s *runSession) claim(name string) (run *commandRun, first bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if run, ok := s.runs[name]; ok {
		return run, false
	}
	run = &commandRun{done: make(chan struct{})}
	s.runs[name] = run
	return run, true
}

// finish publishes the outcome to waiters. A nil run (a hook) has none.
func (c *commandRun) finish(err error) {
	if c == nil {
		return
	}
	c.err = err
	close(c.done)
}

// wait blocks until the command has finished and returns its outcome.
func (c *commandRun) wait() error {
	<-c.done
	return c.err
}

// checkCycles reports a circular dependency reachable from the given top-level
// commands. Commands wait for each other's results, so a cycle has to be
// rejected before anything starts. Only top-level commands run their hooks:
// pre-hooks are waited on like dependencies, while post-hooks start after the
// command has finished and so are checked on their own.
func (c *Config) checkCycles(roots ...string) error {
	const (
		visiting = 1
		visited  = 2
	)
	isRoot := map[string]bool{}
	starts := make([]string, 0, len(roots))
	for _, root := range roots {
		name := c.ResolveCommandName(root)
		isRoot[name] = true
		starts = append(starts, name)
	}
	for _, root := range starts[:len(roots):len(roots)] {
		starts = append(starts, c.Commands[root].Post...)
	}

	state := map[string]int{}
	var visit func(name string) error
	visit = func(name string) error {
		name = c.ResolveCommandName(name)
		switch state[name] {
		case visiting:
			return fmt.Errorf("circular dependency detected involving: %s", name)
		case visited:
			return nil
		}
		state[name] = visiting
		cmd := c.Commands[name]
		next := cmd.Dep
		if isRoot[name] {
			next = slices.Concat(cmd.Pre, cmd.Dep)
		}
		for _, dep := range next {
			if err := visit(dep); err != nil {
				return err
			}
		}
		state[name] = visited
		return nil
	}
	for _, name := range starts {
		if err := visit(name); err != nil {
			return err
		}
	}
	return nil
}
