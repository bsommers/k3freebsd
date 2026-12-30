package ocijail

import (
	"crypto/rand"
	"encoding/hex"
	"net"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/bsommers/k3freebsd/pkg/contracts"
)

// MaxConsoleSocketLen enforces <= 32 bytes under /tmp to stay well below FreeBSD SUNPATHLEN (104 bytes).
const MaxConsoleSocketLen = 32

// AllocConsoleSocketPath allocates a unique /tmp/k3f-<8hex>.sock path (22 bytes <= 32 bytes).
func AllocConsoleSocketPath() (string, error) {
	var raw [4]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", contracts.NewError(contracts.ErrInternal, "console socket rand failed", err)
	}
	p := "/tmp/k3f-" + hex.EncodeToString(raw[:]) + ".sock"
	if err := ValidateConsoleSocketPath(p); err != nil {
		return "", err
	}
	return p, nil
}

// ValidateConsoleSocketPath enforces the FreeBSD SUNPATHLEN <= 32 bytes /tmp constraint.
func ValidateConsoleSocketPath(p string) error {
	if !strings.HasPrefix(p, "/tmp/") || len(p) > MaxConsoleSocketLen {
		return contracts.NewError(contracts.ErrInvalidSpec, "console-socket path must be under /tmp and <= 32 bytes: "+p, nil)
	}
	return nil
}

// ConsoleListener binds a short /tmp Unix socket and captures an SCM_RIGHTS PTY master FD from ocijail.
type ConsoleListener struct {
	path   string
	ln     *net.UnixListener
	fdCh   chan *os.File
	doneCh chan struct{}
	once   sync.Once
}

func StartConsoleListener() (*ConsoleListener, error) {
	sockPath, err := AllocConsoleSocketPath()
	if err != nil {
		return nil, err
	}
	_ = os.Remove(sockPath)
	addr, err := net.ResolveUnixAddr("unix", sockPath)
	if err != nil {
		return nil, contracts.NewError(contracts.ErrSandboxSpawn, "resolve console socket failed", err)
	}
	ln, err := net.ListenUnix("unix", addr)
	if err != nil {
		return nil, contracts.NewError(contracts.ErrSandboxSpawn, "listen console socket failed", err)
	}
	_ = os.Chmod(sockPath, 0o600)

	cl := &ConsoleListener{
		path:   sockPath,
		ln:     ln,
		fdCh:   make(chan *os.File, 1),
		doneCh: make(chan struct{}),
	}
	go cl.acceptOnce()
	return cl, nil
}

func (c *ConsoleListener) Path() string { return c.path }

func (c *ConsoleListener) acceptOnce() {
	defer close(c.doneCh)
	conn, err := c.ln.AcceptUnix()
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))

	buf := make([]byte, 64)
	oob := make([]byte, syscall.CmsgSpace(4*4))
	_, oobn, _, _, err := conn.ReadMsgUnix(buf, oob)
	if err != nil || oobn == 0 {
		return
	}
	msgs, err := syscall.ParseSocketControlMessage(oob[:oobn])
	if err != nil {
		return
	}
	for _, m := range msgs {
		fds, err := syscall.ParseUnixRights(&m)
		if err != nil {
			continue
		}
		for i, fd := range fds {
			if i == 0 {
				c.fdCh <- os.NewFile(uintptr(fd), "ocijail-pty")
			} else {
				_ = syscall.Close(fd)
			}
		}
		return
	}
}

// FinishAndTakeFD drains any pending connection after the runtime command completes and returns the PTY FD.
func (c *ConsoleListener) FinishAndTakeFD() (*os.File, bool) {
	_ = c.ln.SetDeadline(time.Now().Add(10 * time.Millisecond))
	<-c.doneCh
	select {
	case f := <-c.fdCh:
		return f, f != nil
	default:
		return nil, false
	}
}

// TakeFD returns the received PTY master file if ocijail delivered one over SCM_RIGHTS.
func (c *ConsoleListener) TakeFD(wait time.Duration) (*os.File, bool) {
	if wait <= 0 {
		select {
		case f := <-c.fdCh:
			return f, f != nil
		default:
			return nil, false
		}
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case f := <-c.fdCh:
		return f, f != nil
	case <-c.doneCh:
		select {
		case f := <-c.fdCh:
			return f, f != nil
		default:
			return nil, false
		}
	case <-timer.C:
		return nil, false
	}
}

// TakeFDWithDone waits for a PTY master FD or returns early if done closes without delivering one.
func (c *ConsoleListener) TakeFDWithDone(done <-chan struct{}, wait time.Duration) (*os.File, bool) {
	if wait <= 0 {
		return c.TakeFD(0)
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case f := <-c.fdCh:
		return f, f != nil
	case <-c.doneCh:
		select {
		case f := <-c.fdCh:
			return f, f != nil
		default:
			return nil, false
		}
	case <-done:
		// Allow a brief drain in case the runtime delivered the FD right as the process exited.
		drain := time.NewTimer(25 * time.Millisecond)
		defer drain.Stop()
		select {
		case f := <-c.fdCh:
			return f, f != nil
		case <-drain.C:
			return nil, false
		}
	case <-timer.C:
		return nil, false
	}
}

func (c *ConsoleListener) Close() error {
	var closeErr error
	c.once.Do(func() {
		closeErr = c.ln.Close()
		<-c.doneCh
		select {
		case f := <-c.fdCh:
			if f != nil {
				_ = f.Close()
			}
		default:
		}
		_ = os.Remove(c.path)
	})
	return closeErr
}
