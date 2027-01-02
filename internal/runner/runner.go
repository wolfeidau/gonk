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
	Verbose     bool
	MiseIsolate bool
	MiseBin     string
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
// Matrix steps run once per permutation; other CI-only metadata is ignored.
func Run(ctx context.Context, steps []*graph.Step, opts Options) ([]StepResult, error) {
	if len(steps) == 0 {
		return nil, nil
	}
	steps, err := expandMatrices(steps)
	if err != nil {
		return nil, err
	}
	if _, err := graph.TopoOrder(steps); err != nil {
		return nil, err
	}

	opts = normalizeOptions(opts)

	var stepEnvs map[string][]string
	if opts.MiseIsolate {
		resolver, err := newMiseResolver(opts.RootDir, opts.MiseBin, opts.Env, opts.Logger)
		if err != nil {
			return nil, err
		}
		defer resolver.close()

		stepEnvs, err = resolver.resolveAll(ctx, steps)
		if err != nil {
			return nil, err
		}
	}

	s := newScheduler(steps, opts, stepEnvs)
	return s.execute(ctx)
}

func normalizeOptions(opts Options) Options {
	if opts.Concurrency <= 0 {
		opts.Concurrency = max(min(runtime.NumCPU(), 4), 1)
	}
	if opts.Stdout == nil {
		opts.Stdout = io.Discard
	}
	if opts.Stderr == nil {
		opts.Stderr = io.Discard
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	return opts
}

type completion struct {
	key      string
	duration time.Duration
	stdout   []byte
	stderr   []byte
	err      error
}

type scheduler struct {
	steps         []*graph.Step
	opts          Options
	stepEnvs      map[string][]string
	byKey         map[string]*graph.Step
	indexByKey    map[string]int
	remainingDeps map[string]int
	dependents    map[string][]string
	ready         []string
	results       []StepResult
	depFailed     map[string]bool
	doneCh        chan completion
	outMu         sync.Mutex
	running       int
	completed     int
	aborted       bool
	errs          []error
}

func newScheduler(steps []*graph.Step, opts Options, stepEnvs map[string][]string) *scheduler {
	s := &scheduler{
		steps:         steps,
		opts:          opts,
		stepEnvs:      stepEnvs,
		byKey:         make(map[string]*graph.Step, len(steps)),
		indexByKey:    make(map[string]int, len(steps)),
		remainingDeps: make(map[string]int, len(steps)),
		dependents:    make(map[string][]string, len(steps)),
		results:       make([]StepResult, len(steps)),
		depFailed:     make(map[string]bool, len(steps)),
		doneCh:        make(chan completion, len(steps)),
	}

	groupMembers := make(map[string][]string)
	for i, step := range steps {
		s.byKey[step.Key] = step
		s.indexByKey[step.Key] = i
		s.results[i] = StepResult{Key: step.Key, Label: step.Label}
		if step.Group != "" {
			groupMembers[step.Group] = append(groupMembers[step.Group], step.Key)
		}
	}

	for _, step := range steps {
		s.registerDeps(step, groupMembers)
	}
	for _, step := range steps {
		if s.remainingDeps[step.Key] == 0 {
			s.ready = append(s.ready, step.Key)
		}
	}
	return s
}

func (s *scheduler) registerDeps(step *graph.Step, groupMembers map[string][]string) {
	seen := make(map[string]struct{})
	for _, dep := range step.DependsOn {
		expanded := s.expandDep(dep, groupMembers)
		for _, d := range expanded {
			if _, dup := seen[d]; dup {
				continue
			}
			seen[d] = struct{}{}
			s.remainingDeps[step.Key]++
			s.dependents[d] = append(s.dependents[d], step.Key)
		}
	}
}

func (s *scheduler) expandDep(dep string, groupMembers map[string][]string) []string {
	if _, ok := s.byKey[dep]; ok {
		return []string{dep}
	}
	return groupMembers[dep]
}

func (s *scheduler) execute(ctx context.Context) ([]StepResult, error) {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	for s.completed < len(s.steps) {
		s.dispatchReady(runCtx)
		if s.running == 0 {
			break
		}
		s.handleCompletion(<-s.doneCh, cancel)
	}

	return s.results, errors.Join(s.errs...)
}

func (s *scheduler) dispatchReady(runCtx context.Context) {
	slices.SortFunc(s.ready, func(a, b string) int {
		return s.indexByKey[a] - s.indexByKey[b]
	})

	for len(s.ready) > 0 && s.running < s.opts.Concurrency {
		key := s.ready[0]
		s.ready = s.ready[1:]
		if s.depFailed[key] || s.aborted || runCtx.Err() != nil {
			s.skipStep(key)
			continue
		}
		s.launch(runCtx, key)
	}
}

func (s *scheduler) launch(runCtx context.Context, key string) {
	step := s.byKey[key]
	stepBaseEnv := s.opts.Env
	if s.stepEnvs != nil {
		stepBaseEnv = s.stepEnvs[step.Key]
	}
	s.running++
	s.opts.Logger.Info("starting step", "key", step.Key, "dir", step.Dir, "command", step.Command)
	go func() {
		start := time.Now()
		outBytes, errBytes, err := execStep(runCtx, s.opts.RootDir, step, stepBaseEnv, s.opts.Stdout, s.opts.Stderr, s.opts.Verbose, &s.outMu)
		s.doneCh <- completion{
			key:      step.Key,
			duration: time.Since(start),
			stdout:   outBytes,
			stderr:   errBytes,
			err:      err,
		}
	}()
}

func (s *scheduler) skipStep(key string) {
	s.results[s.indexByKey[key]].Skipped = true
	s.completed++
	for _, next := range s.dependents[key] {
		s.depFailed[next] = true
		s.decrementDep(next)
	}
}

func (s *scheduler) handleCompletion(c completion, cancel context.CancelFunc) {
	s.running--
	s.completed++

	idx := s.indexByKey[c.key]
	s.results[idx].Duration = c.duration
	s.results[idx].Err = c.err

	if c.err != nil {
		// Suppress collateral output from steps killed after an earlier fail-fast abort.
		if !s.opts.Verbose && !s.aborted {
			s.flushBuffered(c.stdout, c.stderr)
		}
		s.opts.Logger.Error("step failed", "key", c.key, "duration", c.duration, "err", c.err)
		s.errs = append(s.errs, fmt.Errorf("step %q failed: %w", c.key, c.err))
		if !s.opts.KeepGoing {
			s.aborted = true
			cancel()
		}
		for _, next := range s.dependents[c.key] {
			s.depFailed[next] = true
		}
	} else {
		s.opts.Logger.Info("step passed", "key", c.key, "duration", c.duration)
	}

	for _, next := range s.dependents[c.key] {
		s.decrementDep(next)
	}
}

func (s *scheduler) flushBuffered(outBytes, errBytes []byte) {
	if len(outBytes) == 0 && len(errBytes) == 0 {
		return
	}
	s.outMu.Lock()
	defer s.outMu.Unlock()
	if len(outBytes) > 0 {
		_, _ = s.opts.Stdout.Write(outBytes)
	}
	if len(errBytes) > 0 {
		_, _ = s.opts.Stderr.Write(errBytes)
	}
}

func (s *scheduler) decrementDep(key string) {
	s.remainingDeps[key]--
	if s.remainingDeps[key] == 0 {
		s.ready = append(s.ready, key)
	}
}

func execStep(ctx context.Context, rootDir string, step *graph.Step, baseEnv []string, stdout, stderr io.Writer, verbose bool, mu *sync.Mutex) ([]byte, []byte, error) {
	cmd := exec.CommandContext(ctx, "sh", "-c", step.Command) //nolint:gosec // local build runner intentionally executes configured step commands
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
		env = mergeEnvMap(env, step.Env)
	}
	cmd.Env = env

	prefix := "[" + step.Key + "] "
	if verbose {
		pwOut := newPrefixWriter(stdout, prefix, mu)
		pwErr := newPrefixWriter(stderr, prefix, mu)
		cmd.Stdout = pwOut
		cmd.Stderr = pwErr

		err := cmd.Run()
		_ = pwOut.Flush()
		_ = pwErr.Flush()
		return nil, nil, err
	}

	var outBuf, errBuf bytes.Buffer
	pwOut := newPrefixWriter(&outBuf, prefix, nil)
	pwErr := newPrefixWriter(&errBuf, prefix, nil)
	cmd.Stdout = pwOut
	cmd.Stderr = pwErr

	err := cmd.Run()
	_ = pwOut.Flush()
	_ = pwErr.Flush()
	return outBuf.Bytes(), errBuf.Bytes(), err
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

		if p.mu != nil {
			p.mu.Lock()
		}
		_, err := p.w.Write(line)
		if p.mu != nil {
			p.mu.Unlock()
		}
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

	if p.mu != nil {
		p.mu.Lock()
	}
	_, err := p.w.Write(line)
	if p.mu != nil {
		p.mu.Unlock()
	}
	return err
}
