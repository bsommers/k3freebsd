package execseam

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
)

var ErrUnexpectedCommand = errors.New("execseam: unexpected command")

type Spec struct {
	Name   string
	Args   []string
	Env    []string
	Dir    string
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
}

type Result struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

type RecordedCall struct {
	Name  string
	Args  []string
	Stdin string
}

type Runner interface {
	Run(ctx context.Context, spec Spec) (Result, error)
}

type OSRunner struct{}

func NewOSRunner() *OSRunner { return &OSRunner{} }

func (r *OSRunner) Run(ctx context.Context, spec Spec) (Result, error) {
	cmd := exec.CommandContext(ctx, spec.Name, spec.Args...)
	if len(spec.Env) > 0 {
		cmd.Env = spec.Env
	}
	cmd.Dir = spec.Dir
	cmd.Stdin = spec.Stdin
	var stdout, stderr bytes.Buffer
	if spec.Stdout != nil {
		cmd.Stdout = spec.Stdout
	} else {
		cmd.Stdout = &stdout
	}
	if spec.Stderr != nil {
		cmd.Stderr = spec.Stderr
	} else {
		cmd.Stderr = &stderr
	}
	err := cmd.Run()
	code := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			code = exitErr.ExitCode()
		} else {
			code = -1
		}
	}
	return Result{
		Stdout:   stdout.String(),
		Stderr:   stderr.String(),
		ExitCode: code,
	}, err
}

type HandlerFunc func(ctx context.Context, call RecordedCall) (Result, error)

type FakeRunner struct {
	mu       sync.Mutex
	exact    map[string]HandlerFunc
	fallback HandlerFunc
	calls    []RecordedCall
}

func NewFakeRunner() *FakeRunner {
	return &FakeRunner{exact: make(map[string]HandlerFunc)}
}

func keyOf(name string, args []string) string {
	return name + "\x00" + strings.Join(args, "\x00")
}

func (f *FakeRunner) On(name string, args []string, res Result) {
	f.OnFunc(name, args, func(_ context.Context, _ RecordedCall) (Result, error) {
		if res.ExitCode != 0 {
			return res, fmt.Errorf("%s exited with %d: %s", name, res.ExitCode, res.Stderr)
		}
		return res, nil
	})
}

func (f *FakeRunner) OnFunc(name string, args []string, fn HandlerFunc) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.exact[keyOf(name, args)] = fn
}

func (f *FakeRunner) SetFallback(fn HandlerFunc) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fallback = fn
}

func (f *FakeRunner) Calls() []RecordedCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]RecordedCall, len(f.calls))
	copy(out, f.calls)
	return out
}

func (f *FakeRunner) Run(ctx context.Context, spec Spec) (Result, error) {
	var stdinStr string
	if spec.Stdin != nil {
		b, _ := io.ReadAll(spec.Stdin)
		stdinStr = string(b)
	}
	call := RecordedCall{
		Name:  spec.Name,
		Args:  append([]string(nil), spec.Args...),
		Stdin: stdinStr,
	}
	f.mu.Lock()
	f.calls = append(f.calls, call)
	fn, ok := f.exact[keyOf(spec.Name, spec.Args)]
	fb := f.fallback
	f.mu.Unlock()

	if ok {
		res, err := fn(ctx, call)
		if spec.Stdout != nil && res.Stdout != "" {
			_, _ = io.WriteString(spec.Stdout, res.Stdout)
		}
		if spec.Stderr != nil && res.Stderr != "" {
			_, _ = io.WriteString(spec.Stderr, res.Stderr)
		}
		return res, err
	}
	if fb != nil {
		res, err := fb(ctx, call)
		if spec.Stdout != nil && res.Stdout != "" {
			_, _ = io.WriteString(spec.Stdout, res.Stdout)
		}
		if spec.Stderr != nil && res.Stderr != "" {
			_, _ = io.WriteString(spec.Stderr, res.Stderr)
		}
		return res, err
	}
	return Result{ExitCode: 127}, fmt.Errorf("%w: %s %s", ErrUnexpectedCommand, spec.Name, strings.Join(spec.Args, " "))
}
