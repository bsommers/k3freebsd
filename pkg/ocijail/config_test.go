package ocijail_test

import (
	"encoding/json"
	"io"
	"net"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bsommers/k3freebsd/pkg/contracts"
	"github.com/bsommers/k3freebsd/pkg/ocijail"
)

func TestBuildBundleConfigEmitsFreeBSDAnnotationsLinuxABIAndNullfsMounts(t *testing.T) {
	raw, err := ocijail.BuildBundleConfig(ocijail.BundleInput{
		Hostname:   "web-0",
		RootfsPath: "/var/db/k3freebsd/zfs/containers/c1/root",
		Terminal:   true,
		UID:        1000,
		GID:        1000,
		Args:       []string{"/bin/sh", "-c", "sleep 10"},
		Env:        []string{"PATH=/sbin:/bin:/usr/sbin:/usr/bin"},
		VNetNew:    true,
		LinuxABI:   true,
		ExtraMounts: []ocijail.MountEntry{
			{Source: "/var/run/k3freebsd/pods/u1/cm", Destination: "/etc/cfg", ReadOnly: true},
		},
		Hooks: &ocijail.HooksConfig{
			CreateRuntime: []ocijail.HookEntry{{Path: "/usr/local/bin/k3freebsd", Args: []string{"k3freebsd", "hook", "net-setup"}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatal(err)
	}
	ann := parsed["annotations"].(map[string]any)
	if ann["org.freebsd.jail.vnet"] != "new" {
		t.Fatalf("expected org.freebsd.jail.vnet=new, got %+v", ann)
	}
	s := string(raw)
	for _, want := range []string{`"linprocfs"`, `"linsysfs"`, `"nullfs"`, `"ro"`, `"createRuntime"`} {
		if !strings.Contains(s, want) {
			t.Fatalf("expected %s in config.json:\n%s", want, s)
		}
	}

	// Sibling container inherits VNET from parentJail
	raw2, err := ocijail.BuildBundleConfig(ocijail.BundleInput{
		Hostname:   "web-0",
		RootfsPath: "/rootfs2",
		VNetNew:    false,
		ParentJail: "pod1-web",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw2), `"org.freebsd.jail.vnet": "inherit"`) || !strings.Contains(string(raw2), `"org.freebsd.parentJail": "pod1-web"`) {
		t.Fatalf("expected inherit + parentJail annotations, got:\n%s", string(raw2))
	}
}

func TestConsoleSocketPathEnforcesSunpathlenAndReceivesSCMRightsFD(t *testing.T) {
	for i := 0; i < 20; i++ {
		p, err := ocijail.AllocConsoleSocketPath()
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(p, "/tmp/k3f-") || len(p) > ocijail.MaxConsoleSocketLen {
			t.Fatalf("console socket path violates <=32 /tmp rule: len=%d path=%q", len(p), p)
		}
	}

	if err := ocijail.ValidateConsoleSocketPath("/var/run/k3freebsd/too-long-path.sock"); !contracts.HasCode(err, contracts.ErrInvalidSpec) {
		t.Fatalf("expected ErrInvalidSpec for non-/tmp path, got %v", err)
	}
	if err := ocijail.ValidateConsoleSocketPath("/tmp/k3f-0123456789abcdef0123456789.sock"); !contracts.HasCode(err, contracts.ErrInvalidSpec) {
		t.Fatalf("expected ErrInvalidSpec for >32-byte path, got %v", err)
	}

	// End-to-end SCM_RIGHTS descriptor passing over short /tmp Unix socket
	cl, err := ocijail.StartConsoleListener()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cl.Close() }()

	if len(cl.Path()) > 32 {
		t.Fatalf("listener path len=%d > 32: %q", len(cl.Path()), cl.Path())
	}

	rPipe, wPipe, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rPipe.Close() }()

	addr, err := net.ResolveUnixAddr("unix", cl.Path())
	if err != nil {
		t.Fatal(err)
	}
	client, err := net.DialUnix("unix", nil, addr)
	if err != nil {
		t.Fatal(err)
	}
	rights := syscall.UnixRights(int(rPipe.Fd()))
	if _, _, err := client.WriteMsgUnix([]byte("pty"), rights, nil); err != nil {
		_ = client.Close()
		_ = wPipe.Close()
		t.Fatalf("WriteMsgUnix SCM_RIGHTS failed: %v", err)
	}
	_ = client.Close()

	_, _ = wPipe.WriteString("hello-from-pty")
	_ = wPipe.Close()

	recvFile, ok := cl.TakeFD(2 * time.Second)
	if !ok || recvFile == nil {
		t.Fatal("expected ConsoleListener to receive SCM_RIGHTS fd")
	}
	data, err := io.ReadAll(recvFile)
	_ = recvFile.Close()
	if err != nil || string(data) != "hello-from-pty" {
		t.Fatalf("unexpected PTY payload %q err=%v", string(data), err)
	}

	sockPath := cl.Path()
	_ = cl.Close()
	if _, err := os.Stat(sockPath); !os.IsNotExist(err) {
		t.Fatalf("expected console socket unlinked on Close: %s", sockPath)
	}
}
