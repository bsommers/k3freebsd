package executor

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"

	"github.com/bsommers/k3freebsd/pkg/contracts"
)

type WorkDirLock struct {
	mu   sync.Mutex
	file *os.File
	path string
}

// AcquireWorkDirLock acquires a non-blocking exclusive advisory flock on <workDir>/k3freebsd.lock
// to prevent concurrent k3freebsd server instances from corrupting SQLite/PKI state.
func AcquireWorkDirLock(workDir string) (*WorkDirLock, error) {
	if workDir == "" {
		return nil, contracts.NewError(contracts.ErrInvalidSpec, "workDir is required", nil)
	}
	if err := os.MkdirAll(workDir, 0o750); err != nil {
		return nil, err
	}
	lockPath := filepath.Join(workDir, "k3freebsd.lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, contracts.NewError(contracts.ErrAlreadyExists, fmt.Sprintf("workdir %s is already locked by another k3freebsd server", workDir), err)
	}
	return &WorkDirLock{file: f, path: lockPath}, nil
}

func (l *WorkDirLock) Release() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return nil
	}
	f := l.file
	l.file = nil
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return f.Close()
}
