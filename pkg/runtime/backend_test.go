package runtime_test

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/bsommers/k3freebsd/pkg/contracts"
	"github.com/bsommers/k3freebsd/pkg/execseam"
	"github.com/bsommers/k3freebsd/pkg/oci"
	"github.com/bsommers/k3freebsd/pkg/ocijail"
	"github.com/bsommers/k3freebsd/pkg/rctl"
	"github.com/bsommers/k3freebsd/pkg/runtime"
	"github.com/bsommers/k3freebsd/pkg/storage"
)

type fakePuller struct {
	failImage string
}

func (f fakePuller) Pull(_ context.Context, ref, targetOS, targetArch string, _ []contracts.RegistryAuth) (*oci.PulledImage, error) {
	if f.failImage != "" && ref == f.failImage {
		return nil, contracts.NewError(contracts.ErrImagePull, "simulated pull error for "+ref, nil)
	}
	return &oci.PulledImage{
		Reference: ref,
		Digest:    "sha256:feedface",
		OS:        targetOS,
		Arch:      targetArch,
		Cmd:       []string{"/bin/sh"},
		Env:       []string{"IMAGE_ENV=1"},
		Layers: []oci.PulledLayer{{
			DiffID:  "sha256:0001",
			ChainID: "sha256:0001",
			Open: func() (io.ReadCloser, error) {
				var b bytes.Buffer
				_ = tar.NewWriter(&b).Close()
				return io.NopCloser(&b), nil
			},
		}},
	}, nil
}

type fakeNet struct {
	mu            sync.Mutex
	podIP         netip.Addr
	setupCalls    int
	teardownCalls int
	events        *[]string
}

func (f *fakeNet) Preflight(context.Context) error { return nil }
func (f *fakeNet) SetupPodNetwork(_ context.Context, podUID, _ string) (*contracts.PodNetworkAllocation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.setupCalls++
	ip := f.podIP
	if !ip.IsValid() {
		ip = netip.MustParseAddr("10.42.0.15")
	}
	if f.events != nil {
		*f.events = append(*f.events, "net:setup:"+podUID)
	}
	return &contracts.PodNetworkAllocation{
		PodUID:    podUID,
		PodIP:     ip,
		PodPrefix: netip.PrefixFrom(ip, 24),
		GatewayIP: netip.MustParseAddr("10.42.0.1"),
	}, nil
}
func (f *fakeNet) TeardownPodNetwork(_ context.Context, podUID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.teardownCalls++
	if f.events != nil {
		*f.events = append(*f.events, "net:teardown:"+podUID)
	}
	return nil
}
func (f *fakeNet) ReconcileServices(context.Context, []contracts.ServicePortRule) error { return nil }

func findArgAfter(args []string, flag string) string {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag {
			return args[i+1]
		}
	}
	return ""
}

func TestBackendCreateExecLogsDialStatsAndSixStepTeardownOrder(t *testing.T) {
	tmp := t.TempDir()
	var eventsMu sync.Mutex
	var events []string
	recordEvent := func(e string) {
		eventsMu.Lock()
		events = append(events, e)
		eventsMu.Unlock()
	}

	var stateStopped bool
	fake := execseam.NewFakeRunner()
	fake.SetFallback(func(_ context.Context, call execseam.RecordedCall) (execseam.Result, error) {
		for _, a := range call.Args {
			if strings.HasPrefix(a, "mountpoint=") {
				_ = os.MkdirAll(strings.TrimPrefix(a, "mountpoint="), 0o755)
			}
		}
		if sock := findArgAfter(call.Args, "--console-socket"); sock != "" {
			if err := ocijail.ValidateConsoleSocketPath(sock); err != nil {
				t.Errorf("invalid --console-socket %q: %v", sock, err)
			}
			// For exec TTY test, deliver an SCM_RIGHTS pipe FD carrying PTY output!
			if len(call.Args) >= 3 && call.Args[2] == "exec" {
				if addr, err := net.ResolveUnixAddr("unix", sock); err == nil {
					if conn, err := net.DialUnix("unix", nil, addr); err == nil {
						rPipe, wPipe, perr := os.Pipe()
						if perr == nil {
							_, _ = wPipe.WriteString("pty-tty-output\n")
							_ = wPipe.Close()
							_, _, _ = conn.WriteMsgUnix([]byte("fd"), syscall.UnixRights(int(rPipe.Fd())), nil)
							_ = rPipe.Close()
						}
						_ = conn.Close()
					}
				}
			}
		}

		switch call.Name {
		case "sysctl":
			return execseam.Result{Stdout: "1\n"}, nil
		case "zfs":
			if len(call.Args) > 0 {
				switch call.Args[0] {
				case "list":
					if strings.Contains(strings.Join(call.Args, " "), "/containers/") {
						return execseam.Result{Stdout: "ok\n"}, nil
					}
					return execseam.Result{ExitCode: 1}, os.ErrNotExist
				case "get":
					return execseam.Result{Stdout: "2097152\n134217728\n"}, nil
				case "destroy":
					recordEvent("zfs:destroy:" + call.Args[len(call.Args)-1])
				}
			}
		case "rctl":
			if len(call.Args) >= 2 && call.Args[0] == "-u" {
				return execseam.Result{Stdout: "cputime=3\npcpu=40\nmemoryuse=67108864\n"}, nil
			}
			if len(call.Args) >= 2 && call.Args[0] == "-r" {
				recordEvent("rctl:remove:" + call.Args[1])
			}
		case "ocijail":
			if len(call.Args) >= 3 {
				switch call.Args[2] {
				case "kill":
					recordEvent("ocijail:kill:" + call.Args[3])
				case "delete":
					recordEvent("ocijail:delete:" + call.Args[len(call.Args)-1])
				case "state":
					eventsMu.Lock()
					stopped := stateStopped
					eventsMu.Unlock()
					if stopped {
						return execseam.Result{Stdout: `{"status":"stopped","exitCode":0}`}, nil
					}
					return execseam.Result{Stdout: `{"status":"running","pid":1234,"annotations":{"org.freebsd.jail.jid":"7"}}`}, nil
				}
			}
		}
		return execseam.Result{}, nil
	})

	// Bind local TCP listener on 127.0.0.1 to test DialPodPort end-to-end
	tcpLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tcpLn.Close() }()
	go func() {
		if c, err := tcpLn.Accept(); err == nil {
			_, _ = c.Write([]byte("pong"))
			_ = c.Close()
		}
	}()
	_, portStr, _ := net.SplitHostPort(tcpLn.Addr().String())
	portNum, _ := strconv.Atoi(portStr)

	snap := storage.NewZFSSnapshotter(fake, "tank/k3freebsd", tmp)
	netw := &fakeNet{
		podIP: netip.MustParseAddr("127.0.0.1"),
	}
	// Share event slice under mutex via wrapper calls
	origSetup := netw.events
	_ = origSetup

	be := runtime.NewBackend(runtime.Config{
		NodeName: "freebsd-dev",
		HostIP:   netip.MustParseAddr("192.168.122.50"),
		RunDir:   tmp,
	}, fake, fakePuller{}, snap, rctl.NewManager(fake), netw)

	if err := be.Preflight(context.Background()); err != nil {
		t.Fatalf("Preflight failed: %v", err)
	}

	uid := int64(1000)
	hostVolDir := filepath.Join(tmp, "hostvol")
	_ = os.MkdirAll(filepath.Join(hostVolDir, "sub"), 0o755)

	status, err := be.CreatePod(context.Background(), contracts.PodSandboxSpec{
		PodUID:       "pod-1",
		Namespace:    "default",
		Name:         "demo",
		RuntimeClass: contracts.RuntimeClassFreeBSD,
		DNSServers:   []netip.Addr{netip.MustParseAddr("10.43.0.10")},
		DNSSearch:    []string{"default.svc.cluster.local"},
		Volumes: []contracts.VolumeSpec{
			{
				Name:      "cfg",
				Kind:      contracts.VolumeProjectedRO,
				Files:     map[string][]byte{"app.conf": []byte("port=8080\n")},
				FileModes: map[string]uint32{"app.conf": 0o400},
			},
			{Name: "scratch", Kind: contracts.VolumeEmptyDir},
			{Name: "data", Kind: contracts.VolumeZFSLocalPVC, HostSourcePath: hostVolDir},
		},
		InitContainers: []contracts.ContainerSpec{{
			Name:    "init-db",
			Image:   "ghcr.io/dfr/freebsd-runtime:15.1",
			Command: []string{"/bin/sh", "-c", "true"},
		}},
		Containers: []contracts.ContainerSpec{
			{
				Name:  "web",
				Image: "ghcr.io/dfr/freebsd-runtime:15.1",
				UID:   &uid,
				TTY:   true,
				Env:   map[string]string{"PORT": "8080"},
				Mounts: []contracts.VolumeMountSpec{
					{Name: "cfg", MountPath: "/etc/app", ReadOnly: true},
					{Name: "scratch", MountPath: "/var/scratch"},
					{Name: "data", MountPath: "/var/data", SubPath: "sub"},
				},
				Limits: contracts.ResourceLimits{MilliCPU: 500, MemoryBytes: 134217728, EphemeralStorageBytes: 134217728},
			},
			{
				Name:  "sidecar",
				Image: "ghcr.io/dfr/freebsd-runtime:15.1",
				Args:  []string{"-c", "sleep 30"},
			},
		},
	})
	if err != nil {
		t.Fatalf("CreatePod failed: %v", err)
	}
	if status.Phase != contracts.PodRunning || status.PodIP.String() != "127.0.0.1" || len(status.ContainerStatuses) != 2 || len(status.InitContainerStatuses) != 1 {
		t.Fatalf("unexpected CreatePod status: %+v", status)
	}

	// Duplicate pod UID must return ErrAlreadyExists
	if _, err := be.CreatePod(context.Background(), contracts.PodSandboxSpec{
		PodUID:     "pod-1",
		Namespace:  "default",
		Name:       "demo",
		Containers: []contracts.ContainerSpec{{Name: "web", Image: "img"}},
	}); !contracts.HasCode(err, contracts.ErrAlreadyExists) {
		t.Fatalf("expected ErrAlreadyExists, got %v", err)
	}

	// DialPodPort
	rwc, err := be.DialPodPort(context.Background(), "pod-1", uint16(portNum))
	if err != nil {
		t.Fatalf("DialPodPort failed: %v", err)
	}
	pong, _ := io.ReadAll(rwc)
	_ = rwc.Close()
	if string(pong) != "pong" {
		t.Fatalf("expected pong from DialPodPort, got %q", string(pong))
	}

	// ExecInContainer with TTY=true (--console-socket <= 32 bytes + SCM_RIGHTS FD)
	var execOut bytes.Buffer
	code, err := be.ExecInContainer(context.Background(), contracts.ExecOptions{
		PodUID:    "pod-1",
		Container: "web",
		Command:   []string{"/usr/bin/uname", "-a"},
		Stdout:    &execOut,
		TTY:       true,
	})
	if err != nil || code != 0 || !strings.Contains(execOut.String(), "pty-tty-output") {
		t.Fatalf("TTY ExecInContainer failed: code=%d err=%v out=%q", code, err, execOut.String())
	}

	// GetContainerLogs with TailLines
	logDir := filepath.Join(tmp, "pods", "pod-1", "logs")
	_ = os.MkdirAll(logDir, 0o755)
	_ = os.WriteFile(filepath.Join(logDir, "web.log"), []byte("l1\nl2\nl3\nl4\n"), 0o644)
	rc, err := be.GetContainerLogs(context.Background(), contracts.LogOptions{
		PodUID:    "pod-1",
		Container: "web",
		TailLines: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	tailBytes, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(tailBytes) != "l3\nl4\n" {
		t.Fatalf("unexpected tailed logs: %q", string(tailBytes))
	}

	// CollectStats
	ns, err := be.CollectStats(context.Background())
	if err != nil || len(ns.Pods) != 1 || ns.WorkingSetBytes == 0 || ns.Pods[0].EphemeralUsedByte == 0 {
		t.Fatalf("unexpected CollectStats: %+v err=%v", ns, err)
	}

	// Transition to stopped -> PodSucceeded
	eventsMu.Lock()
	stateStopped = true
	eventsMu.Unlock()
	pods, err := be.ListPods(context.Background())
	if err != nil || len(pods) != 1 || pods[0].Phase != contracts.PodSucceeded {
		t.Fatalf("expected PodSucceeded after containers stopped, got %+v err=%v", pods, err)
	}

	// Clear events and verify 6-step teardown ordering on DeletePod
	eventsMu.Lock()
	events = nil
	eventsMu.Unlock()
	netw.events = &events

	if err := be.DeletePod(context.Background(), "pod-1", 5*time.Second); err != nil {
		t.Fatalf("DeletePod failed: %v", err)
	}
	// Idempotent second DeletePod
	if err := be.DeletePod(context.Background(), "pod-1", 5*time.Second); err != nil {
		t.Fatalf("second DeletePod failed: %v", err)
	}

	// Verify reverse kill -> net teardown -> ocijail delete -> rctl remove -> zfs destroy
	killSidecarIdx, netTeardownIdx, delSidecarIdx, rctlSidecarIdx, zfsSidecarIdx := -1, -1, -1, -1, -1
	for idx, ev := range events {
		switch {
		case ev == "ocijail:kill:pod-1-sidecar":
			killSidecarIdx = idx
		case ev == "net:teardown:pod-1":
			netTeardownIdx = idx
		case ev == "ocijail:delete:pod-1-sidecar":
			delSidecarIdx = idx
		case ev == "rctl:remove:jail:pod-1-sidecar:":
			rctlSidecarIdx = idx
		case strings.HasPrefix(ev, "zfs:destroy:") && strings.HasSuffix(ev, "pod-1-sidecar"):
			zfsSidecarIdx = idx
		}
	}
	if !(killSidecarIdx >= 0 && killSidecarIdx < netTeardownIdx && netTeardownIdx < delSidecarIdx && delSidecarIdx < rctlSidecarIdx && rctlSidecarIdx < zfsSidecarIdx) {
		t.Fatalf("teardown sequence violated ADR-03 6-step order: %v", events)
	}
}

func TestBackendRejectsVolumeTraversalsAndRollsBackPartialPodSpawn(t *testing.T) {
	tmp := t.TempDir()
	fake := execseam.NewFakeRunner()
	fake.SetFallback(func(_ context.Context, _ execseam.RecordedCall) (execseam.Result, error) {
		return execseam.Result{}, nil
	})
	snap := storage.NewUFSSnapshotter(fake, filepath.Join(tmp, "ufs"))
	netw := &fakeNet{}
	be := runtime.NewBackend(runtime.Config{
		NodeName: "freebsd-dev",
		HostIP:   netip.MustParseAddr("192.168.122.50"),
		RunDir:   tmp,
	}, fake, fakePuller{failImage: "bad/image:v1"}, snap, rctl.NewManager(fake), netw)

	badSpecs := []struct {
		name string
		spec contracts.PodSandboxSpec
	}{
		{
			name: "podUID traversal",
			spec: contracts.PodSandboxSpec{
				PodUID: "../escape", Namespace: "default", Name: "p",
				Containers: []contracts.ContainerSpec{{Name: "c", Image: "ok"}},
			},
		},
		{
			name: "projected file traversal",
			spec: contracts.PodSandboxSpec{
				PodUID: "p1", Namespace: "default", Name: "p",
				Volumes:    []contracts.VolumeSpec{{Name: "v", Kind: contracts.VolumeProjectedRO, Files: map[string][]byte{"../etc/passwd": []byte("x")}}},
				Containers: []contracts.ContainerSpec{{Name: "c", Image: "ok"}},
			},
		},
		{
			name: "hostPath traversal",
			spec: contracts.PodSandboxSpec{
				PodUID: "p2", Namespace: "default", Name: "p",
				Volumes:    []contracts.VolumeSpec{{Name: "v", Kind: contracts.VolumeHostDirectory, HostSourcePath: "relative/path"}},
				Containers: []contracts.ContainerSpec{{Name: "c", Image: "ok"}},
			},
		},
		{
			name: "subPath traversal",
			spec: contracts.PodSandboxSpec{
				PodUID: "p3", Namespace: "default", Name: "p",
				Volumes: []contracts.VolumeSpec{{Name: "v", Kind: contracts.VolumeEmptyDir}},
				Containers: []contracts.ContainerSpec{{
					Name: "c", Image: "ok",
					Mounts: []contracts.VolumeMountSpec{{Name: "v", MountPath: "/mnt", SubPath: "../../escape"}},
				}},
			},
		},
		{
			name: "mountPath relative",
			spec: contracts.PodSandboxSpec{
				PodUID: "p4", Namespace: "default", Name: "p",
				Volumes: []contracts.VolumeSpec{{Name: "v", Kind: contracts.VolumeEmptyDir}},
				Containers: []contracts.ContainerSpec{{
					Name: "c", Image: "ok",
					Mounts: []contracts.VolumeMountSpec{{Name: "v", MountPath: "relative/mnt"}},
				}},
			},
		},
	}

	for _, tc := range badSpecs {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := be.CreatePod(context.Background(), tc.spec); !contracts.HasCode(err, contracts.ErrInvalidSpec) {
				t.Fatalf("expected ErrInvalidSpec for %s, got %v", tc.name, err)
			}
		})
	}

	// Rollback test: container 1 succeeds (including SetupPodNetwork), container 2 fails Pull -> full teardown runs
	_, err := be.CreatePod(context.Background(), contracts.PodSandboxSpec{
		PodUID:    "rollback-pod",
		Namespace: "default",
		Name:      "rb",
		Containers: []contracts.ContainerSpec{
			{Name: "c1", Image: "good/image:v1"},
			{Name: "c2", Image: "bad/image:v1"},
		},
	})
	if !contracts.HasCode(err, contracts.ErrImagePull) {
		t.Fatalf("expected ErrImagePull on second container, got %v", err)
	}
	if netw.setupCalls != 1 || netw.teardownCalls != 1 {
		t.Fatalf("expected network setup+teardown rollback (1,1), got (%d,%d)", netw.setupCalls, netw.teardownCalls)
	}
	if _, err := os.Stat(filepath.Join(tmp, "pods", "rollback-pod")); !os.IsNotExist(err) {
		t.Fatal("expected rollback-pod runtime directory cleaned up")
	}
	// Pod slot must be unreserved so retry with valid spec succeeds
	if _, err := be.CreatePod(context.Background(), contracts.PodSandboxSpec{
		PodUID:     "rollback-pod",
		Namespace:  "default",
		Name:       "rb",
		Containers: []contracts.ContainerSpec{{Name: "c1", Image: "good/image:v1"}},
	}); err != nil {
		t.Fatalf("expected CreatePod retry after rollback to succeed, got %v", err)
	}
	_ = be.DeletePod(context.Background(), "rollback-pod", 0)
}

func TestBackendConcurrentLifecycleIsRaceFree(t *testing.T) {
	tmp := t.TempDir()
	fake := execseam.NewFakeRunner()
	fake.SetFallback(func(_ context.Context, call execseam.RecordedCall) (execseam.Result, error) {
		if call.Name == "ocijail" && len(call.Args) >= 3 && call.Args[2] == "state" {
			return execseam.Result{Stdout: `{"status":"running","pid":99}`}, nil
		}
		if call.Name == "rctl" && len(call.Args) >= 2 && call.Args[0] == "-u" {
			return execseam.Result{Stdout: "cputime=1\npcpu=10\nmemoryuse=4096\n"}, nil
		}
		return execseam.Result{}, nil
	})
	snap := storage.NewUFSSnapshotter(fake, filepath.Join(tmp, "ufs"))
	netw := &fakeNet{}
	be := runtime.NewBackend(runtime.Config{
		NodeName: "freebsd-dev",
		HostIP:   netip.MustParseAddr("192.168.122.50"),
		RunDir:   tmp,
	}, fake, fakePuller{}, snap, rctl.NewManager(fake), netw)

	const workers = 10
	var wg sync.WaitGroup
	errCh := make(chan error, workers*4)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			uid := fmt.Sprintf("pod-conc-%d", idx)
			_, err := be.CreatePod(context.Background(), contracts.PodSandboxSpec{
				PodUID:    uid,
				Namespace: "default",
				Name:      fmt.Sprintf("app-%d", idx),
				Containers: []contracts.ContainerSpec{{
					Name:   "main",
					Image:  "ghcr.io/dfr/freebsd-runtime:15.1",
					Limits: contracts.ResourceLimits{MilliCPU: 250, MemoryBytes: 67108864},
				}},
			})
			if err != nil {
				errCh <- err
				return
			}
			if _, err := be.GetPodStatus(context.Background(), uid); err != nil {
				errCh <- err
			}
			if _, err := be.ListPods(context.Background()); err != nil {
				errCh <- err
			}
			if _, err := be.CollectStats(context.Background()); err != nil {
				errCh <- err
			}
			if _, err := be.ExecInContainer(context.Background(), contracts.ExecOptions{
				PodUID: uid, Container: "main", Command: []string{"/bin/true"},
			}); err != nil {
				errCh <- err
			}
			if rc, err := be.GetContainerLogs(context.Background(), contracts.LogOptions{
				PodUID: uid, Container: "main",
			}); err == nil {
				_ = rc.Close()
			} else {
				errCh <- err
			}
			if err := be.DeletePod(context.Background(), uid, 0); err != nil {
				errCh <- err
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("concurrent lifecycle error: %v", err)
		}
	}
}
