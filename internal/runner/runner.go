package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"time"

	"github.com/wolfeidau/gonk/internal/graph"
)

// Options configures local DAG step execution.
type Options struct {
	RootDir     string
	Concurrency int
	Stdout      io.Writer
	Stderr      io.Writer
	Env         []string
	KeepGoing   bool
	Logger      *slog.Logger
}

// StepResult captures the outcome of executing a single step.
type StepResult struct {
	Key      string
	Label    string
	Duration time.Duration
	Skipped  bool
	Err      error
}

// Run executes steps locally in topological depends_on order with bounded parallelism.
// CI-only metadata on steps is ignored.
func Run(ctx context.Context, steps []*graph.Step, opts Options) ([]StepResult, error) {
	if len(steps) == 0 {
		return nil, nil
	}

	if _, err := graph.TopoOrder(steps); err != nil {
		return nil, err
	}

	concurrency := opts.Concurrency
	if concurrency <= 0 {
		concurrency = min(runtime.NumCPU(), 4)
		if concurrency < 1 {
			concurrency = 1
		}
	}
	stdout := opts.Stdout
	if stdout == nil {
		stdout = io.Discard
	}
	stderr := opts.Stderr
	if stderr == nil {
		stderr = io.Discard
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}

	byKey := make(map[string]*graph.Step, len(steps))
	indexByKey := make(map[string]int, len(steps))
	groupMembers := make(map[string][]string)
	for i, s := range steps {
		byKey[s.Key] = s
		indexByKey[s.Key] = i
		if s.Group != "" {
			groupMembers[s.Group] = append(groupMembers[s.Group], s.Key)
		}
	}

	remainingDeps := make(map[string]int, len(steps))
	dependents := make(map[string][]string, len(steps))
	for _, s := range steps {
		seen := make(map[string]struct{})
		for _, dep := range s.DependsOn {
			var expanded []string
			if _, ok := byKey[dep]; ok {
				expanded = []string{dep}
			} else if members, ok := groupMembers[dep]; ok {
				expanded = members
			}
			for _, d := range expanded {
				if _, dup := seen[d]; dup {
					continue
				}
				seen[d] = struct{}{}
				remainingDeps[s.Key]++
				dependents[d] = append(dependents[d], s.Key)
			}
		}
	}

	var ready []string
	for _, s := range steps {
		if remainingDeps[s.Key] == 0 {
			ready = append(ready, s.Key)
		}
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var outMu sync.Mutex
	results := make([]StepResult, len(steps))
	for i, s := range steps {
		results[i] = StepResult{Key: s.Key, Label: s.Label}
	}

	type completion struct {
		key      string
		duration time.Duration
		err      error
	}

	doneCh := make(chan completion, len(steps))
	running := 0
	completed := 0
	depFailed := make(map[string]bool, len(steps))
	var errs []error
	aborted := false

	launch := func(key string) {
		step := byKey[key]
		running++
		logger.Info("starting step", "key", step.Key, "dir", step.Dir, "command", step.Command)
		go func() {
			start := time.Now()
			err := execStep(runCtx, opts.RootDir, step, opts.Env, stdout, stderr, &outMu)
			doneCh <- completion{
				key:      step.Key,
				duration: time.Since(start),
				err:      err,
			}
		}()
	}

	skipStep := func(key string) {
		idx := indexByKey[key]
		results[idx].Skipped = true
		completed++
		for _, next := range dependents[key] {
			depFailed[next] = true
			remainingDeps[next]--
			if remainingDeps[next] == 0 {
				ready = append(ready, next)
			}
		}
	}

	for completed < len(steps) {
		slices.SortFunc(ready, func(a, b string) int {
			return indexByKey[a] - indexByKey[b]
		})

		for len(ready) > 0 && running < concurrency {
			key := ready[0]
			ready = ready[1:]
			if depFailed[key] || aborted || runCtx.Err() != nil {
				skipStep(key)
				continue
			}
			launch(key)
		}

		if running == 0 {
			break
		}

		c := <-doneCh
		running--
		completed++

		idx := indexByKey[c.key]
		results[idx].Duration = c.duration
		results[idx].Err = c.err

		if c.err != nil {
			logger.Error("step failed", "key", c.key, "duration", c.duration, "err", c.err)
			errs = append(errs, fmt.Errorf("step %q failed: %w", c.key, c.err))
			if !opts.KeepGoing {
				aborted = true
				cancel()
			}
			for _, next := range dependents[c.key] {
				depFailed[next] = true
			}
		} else {
			logger.Info("step passed", "key", c.key, "duration", c.duration)
		}

		for _, next := range dependents[c.key] {
			remainingDeps[next]--
			if remainingDeps[next] == 0 {
				ready = append(ready, next)
			}
		}
	}

	return results, errors.Join(errs...)
}

func execStep(ctx context.Context, rootDir string, step *graph.Step, baseEnv []string, stdout, stderr io.Writer, mu *sync.Mutex) error {
	cmd := exec.CommandContext(ctx, "sh", "-c", step.Command)
	if step.Dir != "" && step.Dir != "." {
		cmd.Dir = filepath.Join(rootDir, filepath.FromSlash(step.Dir))
	} else {
		cmd.Dir = rootDir
	}

	env := baseEnv
	if env == nil {
		env = os.Environ()
	} else {
		env = slices.Clone(env)
	}
	if len(step.Env) > 0 {
		keys := make([]string, 0, len(step.Env))
		for k := range step.Env {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			env = append(env, k+"="+step.Env[k])
		}
	}
	cmd.Env = env

	prefix := "[" + step.Key + "] "
	pwOut := newPrefixWriter(stdout, prefix, mu)
	pwErr := newPrefixWriter(stderr, prefix, mu)
	cmd.Stdout = pwOut
	cmd.Stderr = pwErr

	err := cmd.Run()
	_ = pwOut.Flush()
	_ = pwErr.Flush()
	return err
}

type prefixWriter struct {
	w      io.Writer
	prefix []byte
	mu     *sync.Mutex
	buf    bytes.Buffer
}

func newPrefixWriter(w io.Writer, prefix string, mu *sync.Mutex) *prefixWriter {
	return &prefixWriter{
		w:      w,
		prefix: []byte(prefix),
		mu:     mu,
	}
}

func (p *prefixWriter) Write(data []byte) (int, error) {
	p.buf.Write(data)
	for {
		b := p.buf.Bytes()
		idx := bytes.IndexByte(b, '\n')
		if idx < 0 {
			break
		}
		line := make([]byte, len(p.prefix)+idx+1)
		copy(line, p.prefix)
		copy(line[len(p.prefix):], b[:idx+1])
		p.buf.Next(idx + 1)

		p.mu.Lock()
		_, err := p.w.Write(line)
		p.mu.Unlock()
		if err != nil {
			return len(data), err
		}
	}
	return len(data), nil
}

func (p *prefixWriter) Flush() error {
	if p.buf.Len() == 0 {
		return nil
	}
	rem := p.buf.Bytes()
	line := make([]byte, len(p.prefix)+len(rem)+1)
	copy(line, p.prefix)
	copy(line[len(p.prefix):], rem)
	line[len(line)-1] = '\n'
	p.buf.Reset()

	p.mu.Lock()
	_, err := p.w.Write(line)
	p.mu.Unlock()
	return err
}
