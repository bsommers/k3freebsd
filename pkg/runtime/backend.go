package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	goruntime "runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bsommers/k3freebsd/pkg/contracts"
	"github.com/bsommers/k3freebsd/pkg/execseam"
	"github.com/bsommers/k3freebsd/pkg/oci"
	"github.com/bsommers/k3freebsd/pkg/ocijail"
	"github.com/bsommers/k3freebsd/pkg/rctl"
	"github.com/bsommers/k3freebsd/pkg/storage"
	"golang.org/x/sys/unix"
)

var _ contracts.RuntimeBackend = (*Backend)(nil)

type Config struct {
	NodeName   string
	HostIP     netip.Addr
	RunDir     string
	OcijailDir string
}

type podRecord struct {
	spec          contracts.PodSandboxSpec
	status        contracts.PodSandboxStatus
	containerIDs  []string
	containerByNm map[string]string
	podDir        string
	ptyFiles      []*os.File
}

type Backend struct {
	mu      sync.RWMutex
	cfg     Config
	runner  execseam.Runner
	puller  oci.ImagePuller
	snap    storage.Snapshotter
	rctlMgr *rctl.Manager
	netw    contracts.NetworkBackend
	pods    map[string]*podRecord
	booted  time.Time
}

func NewBackend(cfg Config, runner execseam.Runner, puller oci.ImagePuller, snap storage.Snapshotter, rctlMgr *rctl.Manager, netw contracts.NetworkBackend) *Backend {
	if cfg.OcijailDir == "" {
		cfg.OcijailDir = filepath.Join(cfg.RunDir, "ocijail")
	}
	return &Backend{
		cfg:     cfg,
		runner:  runner,
		puller:  puller,
		snap:    snap,
		rctlMgr: rctlMgr,
		netw:    netw,
		pods:    make(map[string]*podRecord),
		booted:  time.Now(),
	}
}

func clonePodStatus(st contracts.PodSandboxStatus) contracts.PodSandboxStatus {
	cp := st
	if len(st.InitContainerStatuses) > 0 {
		cp.InitContainerStatuses = append([]contracts.ContainerStatus(nil), st.InitContainerStatuses...)
	}
	if len(st.ContainerStatuses) > 0 {
		cp.ContainerStatuses = append([]contracts.ContainerStatus(nil), st.ContainerStatuses...)
	}
	return cp
}

func (b *Backend) Preflight(ctx context.Context) error {
	if err := b.rctlMgr.CheckEnabled(ctx); err != nil {
		return err
	}
	if _, err := b.runner.Run(ctx, execseam.Spec{Name: "ocijail", Args: []string{"--version"}}); err != nil {
		return contracts.NewError(contracts.ErrPrerequisite, "ocijail binary not installed", err)
	}
	return b.netw.Preflight(ctx)
}

func (b *Backend) CreatePod(ctx context.Context, spec contracts.PodSandboxSpec) (*contracts.PodSandboxStatus, error) {
	if err := spec.Validate(); err != nil {
		return nil, err
	}
	for _, ic := range spec.InitContainers {
		if ic.Name == "" || ic.Image == "" {
			return nil, contracts.NewError(contracts.ErrInvalidSpec, "init container name and image are required", nil)
		}
	}
	if strings.ContainsAny(spec.PodUID, `/\`) || strings.Contains(spec.PodUID, "..") {
		return nil, contracts.NewError(contracts.ErrInvalidSpec, "invalid pod_uid: "+spec.PodUID, nil)
	}

	b.mu.Lock()
	if _, exists := b.pods[spec.PodUID]; exists {
		b.mu.Unlock()
		return nil, contracts.NewError(contracts.ErrAlreadyExists, "pod already exists: "+spec.PodUID, nil)
	}
	// Reserve pod slot while spawning to prevent duplicate concurrent CreatePod races.
	placeholder := &podRecord{spec: spec}
	b.pods[spec.PodUID] = placeholder
	b.mu.Unlock()

	unreserveOnErr := func() {
		b.mu.Lock()
		if cur, ok := b.pods[spec.PodUID]; ok && cur == placeholder {
			delete(b.pods, spec.PodUID)
		}
		b.mu.Unlock()
	}

	podDir := filepath.Join(b.cfg.RunDir, "pods", spec.PodUID)
	if err := os.MkdirAll(podDir, 0o750); err != nil {
		unreserveOnErr()
		return nil, err
	}
	volPaths, err := materializePodVolumes(podDir, spec.Volumes)
	if err != nil {
		_ = os.RemoveAll(podDir)
		unreserveOnErr()
		return nil, err
	}

	targetOS := "freebsd"
	linuxABI := false
	switch spec.RuntimeClass {
	case "", contracts.RuntimeClassFreeBSD:
	case contracts.RuntimeClassLinux:
		targetOS = "linux"
		linuxABI = true
	case contracts.RuntimeClassVM:
		targetOS = "linux"
	default:
		_ = os.RemoveAll(podDir)
		unreserveOnErr()
		return nil, contracts.NewError(contracts.ErrUnsupported, "unsupported runtimeClass: "+string(spec.RuntimeClass), nil)
	}
	targetArch := goruntime.GOARCH

	rec := &podRecord{
		spec:          spec,
		podDir:        podDir,
		containerByNm: make(map[string]string),
		status: contracts.PodSandboxStatus{
			PodUID:    spec.PodUID,
			Namespace: spec.Namespace,
			Name:      spec.Name,
			Phase:     contracts.PodRunning,
			HostIP:    b.cfg.HostIP,
			StartedAt: time.Now(),
		},
	}

	netSetupDone := false
	cleanupOnErr := func() {
		_ = b.teardownRecord(context.Background(), rec, netSetupDone)
		unreserveOnErr()
	}

	var primaryJailID string
	spawnContainer := func(c contracts.ContainerSpec, isInit bool, seqIdx int) (contracts.ContainerStatus, error) {
		if _, dup := rec.containerByNm[c.Name]; dup {
			return contracts.ContainerStatus{}, contracts.NewError(contracts.ErrInvalidSpec, "duplicate container name: "+c.Name, nil)
		}
		ctrID := fmt.Sprintf("%s-%s", sanitizeID(spec.PodUID), sanitizeID(c.Name))
		rec.containerIDs = append(rec.containerIDs, ctrID)
		rec.containerByNm[c.Name] = ctrID

		pulled, err := b.puller.Pull(ctx, c.Image, targetOS, targetArch, spec.PullSecrets)
		if err != nil {
			return contracts.ContainerStatus{}, err
		}
		rootfs, err := b.snap.MaterializeRootfs(ctx, ctrID, pulled, c.Limits.EphemeralStorageBytes)
		if err != nil {
			return contracts.ContainerStatus{}, err
		}
		if err := writeResolvConf(rootfs, spec.DNSServers, spec.DNSSearch); err != nil {
			return contracts.ContainerStatus{}, err
		}

		args := append([]string(nil), c.Command...)
		if len(args) == 0 {
			args = append(args, pulled.Entrypoint...)
		}
		if len(c.Args) > 0 {
			args = append(args, c.Args...)
		} else if len(c.Command) == 0 {
			args = append(args, pulled.Cmd...)
		}
		if len(args) == 0 {
			args = []string{"/bin/sh"}
		}

		env := append([]string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"}, pulled.Env...)
		envKeys := make([]string, 0, len(c.Env))
		for k := range c.Env {
			envKeys = append(envKeys, k)
		}
		sort.Strings(envKeys)
		for _, k := range envKeys {
			env = append(env, k+"="+c.Env[k])
		}

		mounts, err := buildContainerMounts(c.Mounts, volPaths)
		if err != nil {
			return contracts.ContainerStatus{}, err
		}

		hostname := spec.Hostname
		if hostname == "" {
			hostname = spec.Name
		}
		var uid, gid int64
		if c.UID != nil {
			uid = *c.UID
		}
		if c.GID != nil {
			gid = *c.GID
		}

		bundleDir := filepath.Join(podDir, "bundles", sanitizeID(c.Name))
		if err := os.MkdirAll(bundleDir, 0o750); err != nil {
			return contracts.ContainerStatus{}, err
		}
		cfgJSON, err := ocijail.BuildBundleConfig(ocijail.BundleInput{
			Hostname:    hostname,
			RootfsPath:  rootfs,
			Terminal:    c.TTY,
			Args:        args,
			Env:         env,
			Cwd:         c.WorkingDir,
			UID:         uid,
			GID:         gid,
			VNetNew:     seqIdx == 0 && !spec.HostNetwork,
			ParentJail:  primaryJailID,
			LinuxABI:    linuxABI,
			ExtraMounts: mounts,
		})
		if err != nil {
			return contracts.ContainerStatus{}, err
		}
		if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), cfgJSON, 0o640); err != nil {
			return contracts.ContainerStatus{}, err
		}

		logsDir := filepath.Join(podDir, "logs")
		if err := os.MkdirAll(logsDir, 0o750); err != nil {
			return contracts.ContainerStatus{}, err
		}
		logFile, err := os.OpenFile(filepath.Join(logsDir, c.Name+".log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o640)
		if err != nil {
			return contracts.ContainerStatus{}, err
		}

		createArgs := []string{"--root", b.cfg.OcijailDir, "create", "--bundle", bundleDir}
		var consoleLn *ocijail.ConsoleListener
		if c.TTY {
			consoleLn, err = ocijail.StartConsoleListener()
			if err != nil {
				_ = logFile.Close()
				return contracts.ContainerStatus{}, err
			}
			createArgs = append(createArgs, "--console-socket", consoleLn.Path())
		}
		createArgs = append(createArgs, ctrID)

		createSpec := execseam.Spec{
			Name: "ocijail",
			Args: createArgs,
		}
		if !c.TTY {
			createSpec.Stdout = logFile
			createSpec.Stderr = logFile
		}
		_, createErr := b.runner.Run(ctx, createSpec)
		if createErr != nil {
			if consoleLn != nil {
				_ = consoleLn.Close()
			}
			_ = logFile.Close()
			return contracts.ContainerStatus{}, contracts.NewError(contracts.ErrSandboxSpawn, "ocijail create failed for "+ctrID, createErr)
		}
		if c.TTY {
			ptyFile, gotFD := consoleLn.FinishAndTakeFD()
			_ = consoleLn.Close()
			if gotFD {
				rec.ptyFiles = append(rec.ptyFiles, ptyFile)
				go func(pf, lf *os.File) {
					_, _ = io.Copy(lf, pf)
					_ = lf.Close()
				}(ptyFile, logFile)
			} else {
				_ = logFile.Close()
			}
		} else {
			_ = logFile.Close()
		}

		if seqIdx == 0 {
			primaryJailID = ctrID
			if !spec.HostNetwork {
				alloc, err := b.netw.SetupPodNetwork(ctx, spec.PodUID, ctrID)
				if err != nil {
					return contracts.ContainerStatus{}, err
				}
				netSetupDone = true
				rec.status.PodIP = alloc.PodIP
			}
		}

		if err := b.rctlMgr.ApplyLimits(ctx, ctrID, c.Limits); err != nil {
			return contracts.ContainerStatus{}, err
		}
		if _, err := b.runner.Run(ctx, execseam.Spec{
			Name: "ocijail",
			Args: []string{"--root", b.cfg.OcijailDir, "start", ctrID},
		}); err != nil {
			return contracts.ContainerStatus{}, contracts.NewError(contracts.ErrSandboxSpawn, "ocijail start failed for "+ctrID, err)
		}

		now := time.Now()
		st := contracts.ContainerStatus{
			Name:        c.Name,
			ContainerID: ctrID,
			Image:       c.Image,
			ImageDigest: pulled.Digest,
			State:       contracts.ContainerRunning,
			StartedAt:   now,
			Ready:       true,
		}
		if isInit {
			st.State = contracts.ContainerTerminated
			st.FinishedAt = now
			st.Ready = true
		}
		return st, nil
	}

	seq := 0
	for _, ic := range spec.InitContainers {
		cs, err := spawnContainer(ic, true, seq)
		if err != nil {
			cleanupOnErr()
			return nil, err
		}
		rec.status.InitContainerStatuses = append(rec.status.InitContainerStatuses, cs)
		seq++
	}
	for _, c := range spec.Containers {
		cs, err := spawnContainer(c, false, seq)
		if err != nil {
			cleanupOnErr()
			return nil, err
		}
		rec.status.ContainerStatuses = append(rec.status.ContainerStatuses, cs)
		seq++
	}

	b.mu.Lock()
	b.pods[spec.PodUID] = rec
	cp := clonePodStatus(rec.status)
	b.mu.Unlock()
	return &cp, nil
}

func (b *Backend) DeletePod(ctx context.Context, podUID string, _ time.Duration) error {
	b.mu.Lock()
	rec, ok := b.pods[podUID]
	if ok && rec.podDir != "" {
		delete(b.pods, podUID)
	} else {
		ok = false
	}
	b.mu.Unlock()
	if !ok {
		return nil // idempotent
	}
	return b.teardownRecord(ctx, rec, !rec.spec.HostNetwork)
}

func (b *Backend) teardownRecord(ctx context.Context, rec *podRecord, teardownNet bool) error {
	// Strict 6-step panic-safe VNET teardown order (ADR-03):
	// 1. Signal processes in reverse container order
	for i := len(rec.containerIDs) - 1; i >= 0; i-- {
		_, _ = b.runner.Run(ctx, execseam.Spec{
			Name: "ocijail",
			Args: []string{"--root", b.cfg.OcijailDir, "kill", rec.containerIDs[i], "KILL"},
		})
	}
	for _, pf := range rec.ptyFiles {
		if pf != nil {
			_ = pf.Close()
		}
	}
	// 2. Destroy host epairXa + flush pf anchor before jail_remove / ocijail delete
	if teardownNet && !rec.spec.HostNetwork {
		_ = b.netw.TeardownPodNetwork(ctx, rec.spec.PodUID)
	}
	// 3. Delete ocijail state & unmount nullfs/devfs, 4. Remove rctl, 5. Destroy ZFS/UFS rootfs
	for i := len(rec.containerIDs) - 1; i >= 0; i-- {
		id := rec.containerIDs[i]
		_, _ = b.runner.Run(ctx, execseam.Spec{
			Name: "ocijail",
			Args: []string{"--root", b.cfg.OcijailDir, "delete", "--force", id},
		})
		_ = b.rctlMgr.RemoveLimits(ctx, id)
		_ = b.snap.DestroyRootfs(ctx, id)
	}
	// 6. Remove pod runtime directory
	if rec.podDir != "" {
		_ = os.RemoveAll(rec.podDir)
	}
	return nil
}

func (b *Backend) GetPodStatus(ctx context.Context, podUID string) (*contracts.PodSandboxStatus, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	rec, ok := b.pods[podUID]
	if !ok || rec.podDir == "" {
		return nil, contracts.NewError(contracts.ErrNotFound, "pod not found: "+podUID, nil)
	}
	allExited := true
	anyFailed := false
	for i := range rec.status.ContainerStatuses {
		cs := &rec.status.ContainerStatuses[i]
		res, err := b.runner.Run(ctx, execseam.Spec{
			Name: "ocijail",
			Args: []string{"--root", b.cfg.OcijailDir, "state", cs.ContainerID},
		})
		if err == nil {
			var st struct {
				Status   string `json:"status"`
				ExitCode *int32 `json:"exitCode,omitempty"`
			}
			if json.Unmarshal([]byte(res.Stdout), &st) == nil && st.Status == "stopped" {
				cs.State = contracts.ContainerTerminated
				cs.Ready = false
				if st.ExitCode != nil {
					cs.ExitCode = *st.ExitCode
				}
				if cs.FinishedAt.IsZero() {
					cs.FinishedAt = time.Now()
				}
			}
		}
		if cs.State == contracts.ContainerRunning {
			allExited = false
		} else if cs.ExitCode != 0 {
			anyFailed = true
		}
	}
	if allExited && len(rec.status.ContainerStatuses) > 0 {
		if anyFailed {
			rec.status.Phase = contracts.PodFailed
		} else {
			rec.status.Phase = contracts.PodSucceeded
		}
	}
	cp := clonePodStatus(rec.status)
	return &cp, nil
}

func (b *Backend) ListPods(ctx context.Context) ([]*contracts.PodSandboxStatus, error) {
	b.mu.RLock()
	uids := make([]string, 0, len(b.pods))
	for uid, rec := range b.pods {
		if rec.podDir != "" {
			uids = append(uids, uid)
		}
	}
	b.mu.RUnlock()
	sort.Strings(uids)
	out := make([]*contracts.PodSandboxStatus, 0, len(uids))
	for _, uid := range uids {
		if st, err := b.GetPodStatus(ctx, uid); err == nil {
			out = append(out, st)
		}
	}
	return out, nil
}

func tailFilterBytes(data []byte, tailLines int64) []byte {
	if tailLines <= 0 {
		return data
	}
	trimmed := strings.TrimSuffix(string(data), "\n")
	if trimmed == "" {
		return nil
	}
	lines := strings.Split(trimmed, "\n")
	if int64(len(lines)) > tailLines {
		lines = lines[int64(len(lines))-tailLines:]
	}
	return []byte(strings.Join(lines, "\n") + "\n")
}

func (b *Backend) GetContainerLogs(ctx context.Context, opts contracts.LogOptions) (io.ReadCloser, error) {
	if strings.ContainsAny(opts.Container, `/\`) || strings.Contains(opts.Container, "..") {
		return nil, contracts.NewError(contracts.ErrInvalidSpec, "invalid container name: "+opts.Container, nil)
	}
	b.mu.RLock()
	rec, ok := b.pods[opts.PodUID]
	var podDir string
	if ok && rec.podDir != "" {
		podDir = rec.podDir
	} else {
		ok = false
	}
	b.mu.RUnlock()
	if !ok {
		return nil, contracts.NewError(contracts.ErrNotFound, "pod not found", nil)
	}
	logPath := filepath.Join(podDir, "logs", opts.Container+".log")
	if !opts.Follow {
		data, err := os.ReadFile(logPath)
		if os.IsNotExist(err) {
			return io.NopCloser(bytes.NewReader(nil)), nil
		}
		if err != nil {
			return nil, err
		}
		data = tailFilterBytes(data, opts.TailLines)
		return io.NopCloser(bytes.NewReader(data)), nil
	}

	pr, pw := io.Pipe()
	go func() {
		defer func() { _ = pw.Close() }()
		var offset int64
		if initial, err := os.ReadFile(logPath); err == nil {
			offset = int64(len(initial))
			if out := tailFilterBytes(initial, opts.TailLines); len(out) > 0 {
				if _, werr := pw.Write(out); werr != nil {
					return
				}
			}
		}

		ticker := time.NewTicker(150 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			f, err := os.Open(logPath)
			if err == nil {
				if st, serr := f.Stat(); serr == nil && st.Size() > offset {
					if _, seekErr := f.Seek(offset, io.SeekStart); seekErr == nil {
						buf, rerr := io.ReadAll(f)
						if len(buf) > 0 {
							offset += int64(len(buf))
							if _, werr := pw.Write(buf); werr != nil {
								_ = f.Close()
								return
							}
						}
						if rerr != nil {
							_ = f.Close()
							return
						}
					}
				}
				_ = f.Close()
			}

			st, stErr := b.GetPodStatus(ctx, opts.PodUID)
			if stErr != nil {
				return
			}
			stillRunning := false
			for _, cs := range st.ContainerStatuses {
				if cs.Name == opts.Container && cs.State == contracts.ContainerRunning {
					stillRunning = true
					break
				}
			}
			if !stillRunning {
				// Drain one final time after container exit before closing EOF.
				if f, err := os.Open(logPath); err == nil {
					if fi, serr := f.Stat(); serr == nil && fi.Size() > offset {
						if _, seekErr := f.Seek(offset, io.SeekStart); seekErr == nil {
							if buf, _ := io.ReadAll(f); len(buf) > 0 {
								_, _ = pw.Write(buf)
							}
						}
					}
					_ = f.Close()
				}
				return
			}
		}
	}()
	return pr, nil
}

func (b *Backend) ExecInContainer(ctx context.Context, opts contracts.ExecOptions) (int32, error) {
	if len(opts.Command) == 0 {
		return 1, contracts.NewError(contracts.ErrInvalidSpec, "exec command is required", nil)
	}
	b.mu.RLock()
	rec, ok := b.pods[opts.PodUID]
	var ctrID, podDir string
	if ok && rec.podDir != "" {
		ctrID = rec.containerByNm[opts.Container]
		podDir = rec.podDir
	}
	b.mu.RUnlock()
	if !ok || ctrID == "" {
		return 1, contracts.NewError(contracts.ErrNotFound, "container not found", nil)
	}
	procDoc, _ := json.Marshal(map[string]any{
		"terminal": opts.TTY,
		"user":     map[string]any{"uid": 0, "gid": 0},
		"args":     opts.Command,
		"env":      []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "TERM=xterm-256color"},
		"cwd":      "/",
	})
	f, err := os.CreateTemp(podDir, "exec-*.json")
	if err != nil {
		return 1, err
	}
	procFile := f.Name()
	_, werr := f.Write(procDoc)
	_ = f.Close()
	defer func() { _ = os.Remove(procFile) }()
	if werr != nil {
		return 1, werr
	}

	execArgs := []string{"--root", b.cfg.OcijailDir, "exec", "--process", procFile}
	var consoleLn *ocijail.ConsoleListener
	if opts.TTY {
		consoleLn, err = ocijail.StartConsoleListener()
		if err != nil {
			return 1, err
		}
		defer func() { _ = consoleLn.Close() }()
		execArgs = append(execArgs, "-t", "--console-socket", consoleLn.Path())
	}
	execArgs = append(execArgs, ctrID)

	if !opts.TTY {
		res, runErr := b.runner.Run(ctx, execseam.Spec{
			Name:   "ocijail",
			Args:   execArgs,
			Stdin:  opts.Stdin,
			Stdout: opts.Stdout,
			Stderr: opts.Stderr,
		})
		if runErr != nil {
			code := res.ExitCode
			if code == 0 {
				code = 1
			}
			return int32(code), nil
		}
		return 0, nil
	}

	type runResult struct {
		res execseam.Result
		err error
	}
	runDone := make(chan runResult, 1)
	go func() {
		r, rerr := b.runner.Run(ctx, execseam.Spec{
			Name: "ocijail",
			Args: execArgs,
		})
		runDone <- runResult{res: r, err: rerr}
	}()

	var rr runResult
	if ptyFile, gotFD := consoleLn.TakeFDWithDone(func() <-chan struct{} {
		ch := make(chan struct{})
		go func() {
			r := <-runDone
			rr = r
			runDone <- r
			close(ch)
		}()
		return ch
	}(), 5*time.Second); gotFD {
		stopPTY := make(chan struct{})
		if opts.Resize != nil {
			go func() {
				for {
					select {
					case <-stopPTY:
						return
					case sz, ok := <-opts.Resize:
						if !ok {
							return
						}
						if sz.Width > 0 && sz.Height > 0 {
							_ = unix.IoctlSetWinsize(int(ptyFile.Fd()), unix.TIOCSWINSZ, &unix.Winsize{
								Row: sz.Height,
								Col: sz.Width,
							})
						}
					}
				}
			}()
		}
		if opts.Stdin != nil {
			go func() {
				_, _ = io.Copy(ptyFile, opts.Stdin)
			}()
		}
		outDone := make(chan struct{})
		go func() {
			if opts.Stdout != nil {
				_, _ = io.Copy(opts.Stdout, ptyFile)
			} else {
				_, _ = io.Copy(io.Discard, ptyFile)
			}
			close(outDone)
		}()
		rr = <-runDone
		close(stopPTY)
		// Give PTY output a brief window to flush after exec exits, then close PTY master.
		select {
		case <-outDone:
		case <-time.After(100 * time.Millisecond):
		}
		_ = ptyFile.Close()
		<-outDone
	} else {
		rr = <-runDone
		if opts.Stdout != nil && rr.res.Stdout != "" {
			_, _ = io.WriteString(opts.Stdout, rr.res.Stdout)
		}
		if opts.Stderr != nil && rr.res.Stderr != "" {
			_, _ = io.WriteString(opts.Stderr, rr.res.Stderr)
		}
	}

	if rr.err != nil {
		code := rr.res.ExitCode
		if code == 0 {
			code = 1
		}
		return int32(code), nil
	}
	return 0, nil
}

func (b *Backend) DialPodPort(ctx context.Context, podUID string, port uint16) (io.ReadWriteCloser, error) {
	if port == 0 {
		return nil, contracts.NewError(contracts.ErrInvalidSpec, "port must be non-zero", nil)
	}
	b.mu.RLock()
	rec, ok := b.pods[podUID]
	var ip netip.Addr
	if ok && rec.podDir != "" {
		ip = rec.status.PodIP
	}
	b.mu.RUnlock()
	if !ok || !ip.IsValid() {
		return nil, contracts.NewError(contracts.ErrNotFound, "pod IP unavailable", nil)
	}
	var d net.Dialer
	return d.DialContext(ctx, "tcp", fmt.Sprintf("%s:%d", ip.String(), port))
}

func (b *Backend) CollectStats(ctx context.Context) (*contracts.NodeStats, error) {
	type podSnapshot struct {
		uid        string
		namespace  string
		name       string
		startedAt  time.Time
		containers []contracts.ContainerStatus
	}
	b.mu.RLock()
	snaps := make([]podSnapshot, 0, len(b.pods))
	for _, r := range b.pods {
		if r.podDir == "" {
			continue
		}
		snaps = append(snaps, podSnapshot{
			uid:        r.spec.PodUID,
			namespace:  r.spec.Namespace,
			name:       r.spec.Name,
			startedAt:  r.status.StartedAt,
			containers: append([]contracts.ContainerStatus(nil), r.status.ContainerStatuses...),
		})
	}
	b.mu.RUnlock()

	sort.Slice(snaps, func(i, j int) bool { return snaps[i].uid < snaps[j].uid })

	ns := &contracts.NodeStats{
		NodeName:  b.cfg.NodeName,
		StartTime: b.booted,
	}
	b.populateHostStats(ctx, ns)
	var podCPUCoreNS, podCPUNano, podWS uint64
	for _, r := range snaps {
		ps := contracts.PodStats{
			PodUID:    r.uid,
			Namespace: r.namespace,
			Name:      r.name,
			StartTime: r.startedAt,
		}
		for _, cs := range r.containers {
			st, _ := b.rctlMgr.ReadUsage(ctx, cs.ContainerID)
			st.Name = cs.Name
			st.StartTime = cs.StartedAt
			used, capB, _ := b.snap.ContainerUsage(ctx, cs.ContainerID)
			st.RootfsUsedBytes = used
			st.RootfsCapBytes = capB
			ps.Containers = append(ps.Containers, st)
			ps.EphemeralUsedByte += used
			ps.EphemeralCapByte += capB
			podCPUNano += st.UsageNanoCores
			podCPUCoreNS += st.UsageCoreNanoSecs
			podWS += st.WorkingSetBytes
		}
		ns.Pods = append(ns.Pods, ps)
	}
	if ns.UsageCoreNanoSecs == 0 {
		ns.UsageCoreNanoSecs = podCPUCoreNS
	}
	if ns.UsageNanoCores == 0 {
		ns.UsageNanoCores = podCPUNano
	}
	if ns.WorkingSetBytes == 0 {
		ns.WorkingSetBytes = podWS
	}
	return ns, nil
}

func (b *Backend) populateHostStats(ctx context.Context, ns *contracts.NodeStats) {
	res, err := b.runner.Run(ctx, execseam.Spec{
		Name: "sysctl",
		Args: []string{
			"-n",
			"kern.cp_time",
			"hw.pagesize",
			"vm.stats.vm.v_active_count",
			"vm.stats.vm.v_wire_count",
			"vm.stats.vm.v_free_count",
			"vm.stats.vm.v_inactive_count",
		},
	})
	if err != nil {
		return
	}
	lines := strings.Split(strings.TrimSpace(res.Stdout), "\n")
	if len(lines) < 6 {
		return
	}
	cpFields := strings.Fields(lines[0])
	if len(cpFields) >= 4 {
		var busyTicks uint64
		for i := 0; i < 4; i++ {
			if v, perr := strconv.ParseUint(cpFields[i], 10, 64); perr == nil {
				busyTicks += v
			}
		}
		if busyTicks > 0 {
			// FreeBSD stathz is typically 128 Hz (~7,812,500 ns/tick)
			ns.UsageCoreNanoSecs = busyTicks * 7_812_500
		}
	}
	pageSize, err := strconv.ParseUint(strings.TrimSpace(lines[1]), 10, 64)
	if err != nil || pageSize == 0 {
		return
	}
	parseU64 := func(s string) uint64 {
		v, _ := strconv.ParseUint(strings.TrimSpace(s), 10, 64)
		return v
	}
	active := parseU64(lines[2])
	wire := parseU64(lines[3])
	free := parseU64(lines[4])
	inactive := parseU64(lines[5])
	ns.WorkingSetBytes = (active + wire) * pageSize
	ns.AvailableMemBytes = (free + inactive) * pageSize
}

func sanitizeID(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		}
	}
	out := b.String()
	if len(out) > 24 {
		return out[:24]
	}
	return out
}

func hasPathTraversal(p string) bool {
	norm := strings.ReplaceAll(p, "\\", "/")
	for _, seg := range strings.Split(norm, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

func buildContainerMounts(specs []contracts.VolumeMountSpec, volPaths map[string]string) ([]ocijail.MountEntry, error) {
	var mounts []ocijail.MountEntry
	for _, vm := range specs {
		src, ok := volPaths[vm.Name]
		if !ok {
			return nil, contracts.NewError(contracts.ErrInvalidSpec, "unknown volume mount "+vm.Name, nil)
		}
		if vm.MountPath == "" || !strings.HasPrefix(vm.MountPath, "/") || hasPathTraversal(vm.MountPath) {
			return nil, contracts.NewError(contracts.ErrInvalidSpec, "invalid container mountPath: "+vm.MountPath, nil)
		}
		if vm.SubPath != "" {
			if filepath.IsAbs(vm.SubPath) || strings.HasPrefix(vm.SubPath, "/") || hasPathTraversal(vm.SubPath) {
				return nil, contracts.NewError(contracts.ErrInvalidSpec, "volume subPath escapes volume root: "+vm.SubPath, nil)
			}
			joined := filepath.Join(src, filepath.Clean("/"+vm.SubPath))
			rel, err := filepath.Rel(src, joined)
			if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return nil, contracts.NewError(contracts.ErrInvalidSpec, "volume subPath escapes volume root: "+vm.SubPath, nil)
			}
			src = joined
		}
		mounts = append(mounts, ocijail.MountEntry{
			Source:      src,
			Destination: filepath.Clean(vm.MountPath),
			ReadOnly:    vm.ReadOnly,
		})
	}
	return mounts, nil
}

func materializePodVolumes(podDir string, vols []contracts.VolumeSpec) (map[string]string, error) {
	paths := make(map[string]string, len(vols))
	for _, v := range vols {
		if v.Name == "" || v.Name == "." || v.Name == ".." || strings.ContainsAny(v.Name, `/\`) {
			return nil, contracts.NewError(contracts.ErrInvalidSpec, "invalid volume name: "+v.Name, nil)
		}
		switch v.Kind {
		case contracts.VolumeHostDirectory, contracts.VolumeZFSLocalPVC:
			if v.HostSourcePath == "" || !filepath.IsAbs(v.HostSourcePath) || hasPathTraversal(v.HostSourcePath) {
				return nil, contracts.NewError(contracts.ErrInvalidSpec, "invalid volume hostSourcePath: "+v.HostSourcePath, nil)
			}
			paths[v.Name] = filepath.Clean(v.HostSourcePath)
		case contracts.VolumeEmptyDir:
			dir := filepath.Join(podDir, "volumes", v.Name)
			if err := os.MkdirAll(dir, 0o777); err != nil {
				return nil, err
			}
			paths[v.Name] = dir
		case contracts.VolumeProjectedRO:
			dir := filepath.Join(podDir, "volumes", v.Name)
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, err
			}
			for rel, content := range v.Files {
				if rel == "" || filepath.IsAbs(rel) || strings.HasPrefix(rel, "/") || hasPathTraversal(rel) {
					return nil, contracts.NewError(contracts.ErrInvalidSpec, "invalid projected file "+rel, nil)
				}
				dst := filepath.Join(dir, filepath.Clean("/"+rel))
				relCheck, err := filepath.Rel(dir, dst)
				if err != nil || relCheck == "." || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) {
					return nil, contracts.NewError(contracts.ErrInvalidSpec, "projected file escapes volume: "+rel, nil)
				}
				if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
					return nil, err
				}
				mode := os.FileMode(0o444)
				if m, ok := v.FileModes[rel]; ok && m != 0 {
					mode = os.FileMode(m)
				}
				if err := os.WriteFile(dst, content, mode); err != nil {
					return nil, err
				}
			}
			paths[v.Name] = dir
		default:
			return nil, contracts.NewError(contracts.ErrInvalidSpec, "unsupported volume kind: "+string(v.Kind), nil)
		}
	}
	return paths, nil
}

func writeResolvConf(rootfs string, servers []netip.Addr, search []string) error {
	etcDir := filepath.Join(rootfs, "etc")
	if err := os.MkdirAll(etcDir, 0o755); err != nil {
		return err
	}
	var b strings.Builder
	for _, s := range servers {
		b.WriteString("nameserver " + s.String() + "\n")
	}
	if len(search) > 0 {
		b.WriteString("search " + strings.Join(search, " ") + "\n")
	}
	b.WriteString("options ndots:5\n")
	return os.WriteFile(filepath.Join(etcDir, "resolv.conf"), []byte(b.String()), 0o644)
}
