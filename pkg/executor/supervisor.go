package executor

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/bsommers/k3freebsd/pkg/contracts"
)

type ProcessState struct {
	PID      int
	Running  bool
	LastErr  string
	Restarts int
}

type managedProc struct {
	spec    ComponentSpec
	cmd     *exec.Cmd
	logFile *os.File
	done    chan struct{}
	state   ProcessState
}

type SupervisorOption func(*Supervisor)

func WithReadyTimeout(d time.Duration) SupervisorOption {
	return func(s *Supervisor) {
		if d > 0 {
			s.readyTimeout = d
		}
	}
}

func WithStopTimeout(d time.Duration) SupervisorOption {
	return func(s *Supervisor) {
		if d > 0 {
			s.stopTimeout = d
		}
	}
}

func WithRestartPolicy(maxRestarts int, delay time.Duration) SupervisorOption {
	return func(s *Supervisor) {
		s.maxRestarts = maxRestarts
		s.restartDelay = delay
	}
}

type Supervisor struct {
	mu           sync.Mutex
	workDir      string
	specs        []ComponentSpec
	procs        []*managedProc
	readyTimeout time.Duration
	stopTimeout  time.Duration
	maxRestarts  int
	restartDelay time.Duration
	started      bool
	stopping     bool
	fatalOnce    sync.Once
	fatalDone    chan struct{}
	fatalErr     error
}

func NewSupervisor(workDir string, specs []ComponentSpec, opts ...SupervisorOption) *Supervisor {
	s := &Supervisor{
		workDir:      workDir,
		specs:        specs,
		readyTimeout: 20 * time.Second,
		stopTimeout:  5 * time.Second,
		fatalDone:    make(chan struct{}),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

func (s *Supervisor) Start(ctx context.Context) error {
	logDir := filepath.Join(s.workDir, "logs")
	dbDir := filepath.Join(s.workDir, "db")
	if err := os.MkdirAll(logDir, 0o750); err != nil {
		return err
	}
	if err := os.MkdirAll(dbDir, 0o700); err != nil {
		return err
	}

	for _, spec := range s.specs {
		mp, err := s.spawnComponent(ctx, logDir, spec, 0)
		if err != nil {
			_ = s.Stop(context.Background())
			return err
		}
		if spec.ReadyTCPAddr != "" {
			s.mu.Lock()
			exited := mp.done
			s.mu.Unlock()
			if err := waitTCP(ctx, spec.ReadyTCPAddr, exited, s.readyTimeout); err != nil {
				_ = s.Stop(context.Background())
				return err
			}
		}
	}

	s.mu.Lock()
	s.started = true
	s.mu.Unlock()
	return nil
}

func (s *Supervisor) spawnComponent(ctx context.Context, logDir string, spec ComponentSpec, restarts int) (*managedProc, error) {
	if _, err := os.Stat(spec.Binary); err != nil {
		return nil, contracts.NewError(
			contracts.ErrPrerequisite,
			fmt.Sprintf("missing binary %s (populate --payload-bin-dir %s)", spec.Binary, filepath.Dir(spec.Binary)),
			err,
		)
	}
	lf, err := os.OpenFile(filepath.Join(logDir, spec.Name+".log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o640)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(spec.Binary, spec.Args...)
	cmd.Stdout = lf
	cmd.Stderr = lf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		_ = lf.Close()
		return nil, contracts.NewError(contracts.ErrSandboxSpawn, "failed starting "+spec.Name, err)
	}
	done := make(chan struct{})
	mp := &managedProc{
		spec:    spec,
		cmd:     cmd,
		logFile: lf,
		done:    done,
		state:   ProcessState{PID: cmd.Process.Pid, Running: true, Restarts: restarts},
	}

	s.mu.Lock()
	replaced := false
	for i, existing := range s.procs {
		if existing.spec.Name == spec.Name {
			s.procs[i] = mp
			replaced = true
			break
		}
	}
	if !replaced {
		s.procs = append(s.procs, mp)
	}
	s.mu.Unlock()

	go s.watchProc(ctx, logDir, mp, cmd, lf, done)
	return mp, nil
}

func (s *Supervisor) watchProc(ctx context.Context, logDir string, mp *managedProc, cmd *exec.Cmd, lf *os.File, done chan struct{}) {
	err := cmd.Wait()
	_ = lf.Close()

	s.mu.Lock()
	mp.state.Running = false
	if err != nil {
		mp.state.LastErr = err.Error()
	}
	started := s.started
	stopping := s.stopping
	restarts := mp.state.Restarts
	maxRestarts := s.maxRestarts
	delay := s.restartDelay
	s.mu.Unlock()

	close(done)

	if !started || stopping || ctx.Err() != nil {
		return
	}

	if restarts < maxRestarts {
		if delay > 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
			}
		}
		s.mu.Lock()
		stillRunning := !s.stopping
		s.mu.Unlock()
		if !stillRunning {
			return
		}
		next, spawnErr := s.spawnComponent(ctx, logDir, mp.spec, restarts+1)
		if spawnErr == nil {
			if mp.spec.ReadyTCPAddr != "" {
				s.mu.Lock()
				nextDone := next.done
				s.mu.Unlock()
				if waitErr := waitTCP(ctx, mp.spec.ReadyTCPAddr, nextDone, s.readyTimeout); waitErr != nil {
					s.triggerCrashShutdown(waitErr)
				}
			}
			return
		}
		err = spawnErr
	}

	s.triggerCrashShutdown(contracts.NewError(
		contracts.ErrSandboxSpawn,
		fmt.Sprintf("supervised component %s crashed unexpectedly", mp.spec.Name),
		err,
	))
}

func (s *Supervisor) triggerCrashShutdown(cause error) {
	s.fatalOnce.Do(func() {
		s.mu.Lock()
		s.fatalErr = cause
		s.mu.Unlock()
		_ = s.Stop(context.Background())
		close(s.fatalDone)
	})
}

// Done closes if an unexpected component crash triggers supervised stack shutdown.
func (s *Supervisor) Done() <-chan struct{} {
	return s.fatalDone
}

func (s *Supervisor) FatalErr() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fatalErr
}

func (s *Supervisor) Stop(ctx context.Context) error {
	s.mu.Lock()
	s.stopping = true
	procs := append([]*managedProc(nil), s.procs...)
	stopTimeout := s.stopTimeout
	s.mu.Unlock()

	// Reverse order: scheduler -> controller-manager -> apiserver -> kine last.
	for i := len(procs) - 1; i >= 0; i-- {
		mp := procs[i]
		s.mu.Lock()
		cmd := mp.cmd
		done := mp.done
		s.mu.Unlock()
		if cmd == nil || cmd.Process == nil {
			continue
		}
		select {
		case <-done:
			continue
		default:
		}
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		select {
		case <-done:
		case <-time.After(stopTimeout):
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			<-done
		case <-ctx.Done():
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			<-done
		}
	}
	return nil
}

func (s *Supervisor) Status() map[string]ProcessState {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]ProcessState, len(s.procs))
	for _, p := range s.procs {
		out[p.spec.Name] = p.state
	}
	return out
}

func waitTCP(ctx context.Context, addr string, exited <-chan struct{}, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-exited:
			return contracts.NewError(contracts.ErrSandboxSpawn, fmt.Sprintf("component for %s exited prematurely", addr), nil)
		default:
		}
		conn, err := net.DialTimeout("tcp", addr, 250*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-exited:
			return contracts.NewError(contracts.ErrSandboxSpawn, fmt.Sprintf("component for %s exited prematurely", addr), nil)
		case <-time.After(50 * time.Millisecond):
		}
	}
	return contracts.NewError(contracts.ErrSandboxSpawn, "timed out waiting for "+addr, nil)
}
