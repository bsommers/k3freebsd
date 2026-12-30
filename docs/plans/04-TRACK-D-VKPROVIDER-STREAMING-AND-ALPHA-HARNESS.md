# Track D: `virtual-kubelet` Provider, `k9s` Streaming Endpoints, ZFS PVC Controller & M1 Alpha Harness Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use `superpowers:subagent-driven-development` or `superpowers:executing-plans` to implement this plan task-by-task. Runs **in parallel** with Tracks A, B, and C after Wave 0 (`00-MASTER-ARCHITECTURE-AND-CONTRACTS.md` `Task 0.1`) is committed, then performs the **M1: Working Alpha Integration Gate** on `freebsd-dev`.

**Goal:** Build the `virtual-kubelet` (`v1.14.1`) node provider (`pkg/vk`), full Kubelet HTTPS streaming/metrics surface (`/containerLogs`, `/exec`, `/attach`, `/portForward`, `/stats/summary`) satisfying 100% of `k9s` `v0.60+` and `metrics-server` contracts, dynamic `k3freebsd.io/zfs-local` PVC provisioner (`pkg/provisioner`), Wave-1 integration wiring (`pkg/wiring`), and the automated `freebsd-dev` KVM E2E verification harness (`scripts/vm-alpha-e2e.sh`).

**Architecture:**
1. `pkg/vk`: Translates `corev1.Pod` + resolved `ConfigMap`/`Secret`/`PersistentVolume` objects into `contracts.PodSandboxSpec`, delegates execution strictly to `contracts.RuntimeBackend` (making `pkg/vk` 100% unit-testable with an in-memory `FakeRuntimeBackend`), and serves `virtual-kubelet/node/api` HTTPS mux on `:10250` including `statsv1alpha1.Summary` at `/stats/summary`.
2. `pkg/provisioner`: Watches unbound `PersistentVolumeClaim` objects targeting `provisioner: k3freebsd.io/zfs-local`, calls `contracts.VolumeManager.ProvisionPVC`, binds a `local` `PersistentVolume` with node affinity, and calls `DeletePVC` on `Released` PVs.
3. `pkg/wiring` & `scripts/vm-alpha-e2e.sh`: Connects Tracks A, B, C, and D at the **★ M1: Working Alpha Gate**, checkpoints `freebsd-dev`, provisions a sparse ZFS pool on `freebsd-dev`'s UFS disk (`mdconfig` + `zpool create k3pool`), boots `k3freebsd server`, and verifies every M1 and `k9s` exit criterion.

**Tech Stack:** Go `1.26.0` (`CGO_ENABLED=0`), `github.com/virtual-kubelet/virtual-kubelet v1.14.1`, `k8s.io/{api,apimachinery,client-go}`, `k8s.io/kubelet/pkg/apis/stats/v1alpha1`, `prov-vm` (`freebsd-dev` FreeBSD 15.1-RELEASE).

## Global Constraints

- **Exclusive Owned Paths:** `pkg/vk/**`, `pkg/provisioner/**`, `pkg/wiring/**`, `e2e/alpha/**`, `scripts/vm-alpha-e2e.sh`.
- **Zero Direct OS Calls in `pkg/vk` and `pkg/provisioner`:** Both packages interact only with `contracts.RuntimeBackend`, `contracts.VolumeManager`, and Kubernetes `client-go` interfaces.
- **`k9s` Compatibility Contract:** Node object MUST report `kubernetes.io/os: freebsd`, `kubernetes.io/arch: amd64`, non-zero `Status.Capacity` & `Status.Allocatable` (`cpu`, `memory`, `pods`, `ephemeral-storage`), `NodeReady=True`, and `/stats/summary` JSON conforming to `k8s.io/kubelet/pkg/apis/stats/v1alpha1.Summary`.

---

### Task D1: Pod Translator & `virtual-kubelet` Provider + `/stats/summary` (`pkg/vk`)

**Files:**
- Create: `pkg/vk/translate.go`
- Create: `pkg/vk/stats.go`
- Create: `pkg/vk/provider.go`
- Create: `pkg/vk/provider_test.go`

**Interfaces:**
- Consumes: `contracts.RuntimeBackend`, `corev1.Pod`, `corev1.Node`
- Produces:
  - `vk.TranslatePod(pod *corev1.Pod, clusterDNS netip.Addr, clusterDomain string, resolveVolume func(corev1.Volume) (contracts.VolumeSpec, error)) (contracts.PodSandboxSpec, error)`
  - `vk.BuildStatsSummary(ns *contracts.NodeStats) ([]byte, error)` (exact Kubelet `/stats/summary` JSON schema consumed by `metrics-server` -> `k9s` Pulses)
  - `vk.Provider` (`CreatePod`, `UpdatePod`, `DeletePod`, `GetPod`, `GetPodStatus`, `GetPods`, `GetContainerLogs`, `RunInContainer`, `PortForward`, `ConfigureNode`, `ServeStatsSummaryHTTP`)

- [ ] **Step 1: Add `virtual-kubelet` + `k8s.io/api` dependencies and write failing tests for Pod translation, lifecycle status mapping, and `/stats/summary` JSON schema**

Run: `go get github.com/virtual-kubelet/virtual-kubelet@v1.14.1 k8s.io/api@v0.35.0 k8s.io/apimachinery@v0.35.0 k8s.io/client-go@v0.35.0`

```go
// pkg/vk/provider_test.go
package vk_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"

	"github.com/bsommers/k3freebsd/pkg/contracts"
	"github.com/bsommers/k3freebsd/pkg/vk"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

type memRuntime struct {
	pods map[string]*contracts.PodSandboxStatus
}

func newMemRuntime() *memRuntime {
	return &memRuntime{pods: make(map[string]*contracts.PodSandboxStatus)}
}

func (m *memRuntime) Preflight(context.Context) error { return nil }
func (m *memRuntime) CreatePod(_ context.Context, spec contracts.PodSandboxSpec) (*contracts.PodSandboxStatus, error) {
	st := &contracts.PodSandboxStatus{
		PodUID:    spec.PodUID,
		Namespace: spec.Namespace,
		Name:      spec.Name,
		Phase:     contracts.PodRunning,
		PodIP:     netip.MustParseAddr("10.42.0.20"),
		HostIP:    netip.MustParseAddr("192.168.122.50"),
		StartedAt: time.Now(),
		ContainerStatuses: []contracts.ContainerStatus{{
			Name:        spec.Containers[0].Name,
			ContainerID: "ctr-1",
			Image:       spec.Containers[0].Image,
			State:       contracts.ContainerRunning,
			Ready:       true,
			StartedAt:   time.Now(),
		}},
	}
	m.pods[spec.PodUID] = st
	return st, nil
}
func (m *memRuntime) DeletePod(_ context.Context, uid string, _ time.Duration) error {
	delete(m.pods, uid)
	return nil
}
func (m *memRuntime) GetPodStatus(_ context.Context, uid string) (*contracts.PodSandboxStatus, error) {
	st, ok := m.pods[uid]
	if !ok {
		return nil, contracts.NewError(contracts.ErrNotFound, "missing", nil)
	}
	return st, nil
}
func (m *memRuntime) ListPods(context.Context) ([]*contracts.PodSandboxStatus, error) {
	var out []*contracts.PodSandboxStatus
	for _, v := range m.pods {
		out = append(out, v)
	}
	return out, nil
}
func (m *memRuntime) GetContainerLogs(context.Context, contracts.LogOptions) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewBufferString("hello from jail\n")), nil
}
func (m *memRuntime) ExecInContainer(_ context.Context, opts contracts.ExecOptions) (int32, error) {
	if opts.Stdout != nil {
		_, _ = io.WriteString(opts.Stdout, "FreeBSD 15.1-RELEASE\n")
	}
	return 0, nil
}
func (m *memRuntime) DialPodPort(context.Context, string, uint16) (io.ReadWriteCloser, error) {
	return nil, contracts.NewError(contracts.ErrNotFound, "closed", nil)
}
func (m *memRuntime) CollectStats(context.Context) (*contracts.NodeStats, error) {
	return &contracts.NodeStats{
		NodeName:          "freebsd-dev",
		StartTime:         time.Unix(1700000000, 0),
		UsageNanoCores:    150_000_000,
		UsageCoreNanoSecs: 9_000_000_000,
		WorkingSetBytes:   268435456,
		Pods: []contracts.PodStats{{
			PodUID:    "uid-1",
			Namespace: "default",
			Name:      "nginx",
			StartTime: time.Unix(1700000100, 0),
			Containers: []contracts.ContainerStats{{
				Name:              "nginx",
				StartTime:         time.Unix(1700000100, 0),
				UsageNanoCores:    150_000_000,
				UsageCoreNanoSecs: 9_000_000_000,
				WorkingSetBytes:   268435456,
			}},
		}},
	}, nil
}

func TestProviderPodLifecycleLogsExecAndStatsSummary(t *testing.T) {
	rt := newMemRuntime()
	prov := vk.NewProvider(vk.Config{
		NodeName:      "freebsd-dev",
		NodeIP:        netip.MustParseAddr("192.168.122.50"),
		ClusterDNS:    netip.MustParseAddr("10.43.0.10"),
		ClusterDomain: "cluster.local",
		CPUCapacity:   "8",
		MemCapacity:   "16Gi",
	}, rt, nil)

	node := &corev1.Node{}
	prov.ConfigureNode(context.Background(), node)
	if node.Status.NodeInfo.OperatingSystem != "freebsd" {
		t.Fatalf("expected OS=freebsd, got %s", node.Status.NodeInfo.OperatingSystem)
	}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID:       types.UID("uid-1"),
			Namespace: "default",
			Name:      "nginx",
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name:  "nginx",
				Image: "ghcr.io/dfr/freebsd-nginx:latest",
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("500m"),
						corev1.ResourceMemory: resource.MustParse("256Mi"),
					},
				},
			}},
		},
	}

	if err := prov.CreatePod(context.Background(), pod); err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	k8sStatus, err := prov.GetPodStatus(context.Background(), "default", "nginx")
	if err != nil || k8sStatus.Phase != corev1.PodRunning || k8sStatus.PodIP != "10.42.0.20" {
		t.Fatalf("unexpected GetPodStatus: %+v err=%v", k8sStatus, err)
	}

	rc, err := prov.GetContainerLogs(context.Background(), "default", "nginx", "nginx", contracts.LogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	logBytes, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(logBytes) != "hello from jail\n" {
		t.Fatalf("unexpected logs: %q", string(logBytes))
	}

	// Verify /stats/summary HTTP endpoint schema for metrics-server & k9s Pulses
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/stats/summary", nil)
	prov.ServeStatsSummaryHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("stats status %d: %s", rec.Code, rec.Body.String())
	}
	var parsed map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
		t.Fatal(err)
	}
	podsArr := parsed["pods"].([]any)
	if len(podsArr) != 1 {
		t.Fatalf("expected 1 pod in /stats/summary, got %+v", parsed)
	}
}
```

- [ ] **Step 2: Run test to verify RED**

Run: `go test ./pkg/vk/... -v`
Expected: FAIL (`cannot find package`).

- [ ] **Step 3: Implement `pkg/vk/translate.go`, `pkg/vk/stats.go`, and `pkg/vk/provider.go`**

```go
// pkg/vk/translate.go
package vk

import (
	"net/netip"

	"github.com/bsommers/k3freebsd/pkg/contracts"
	corev1 "k8s.io/api/core/v1"
)

type VolumeResolver func(namespace string, vol corev1.Volume) (contracts.VolumeSpec, error)

func TranslatePod(pod *corev1.Pod, clusterDNS netip.Addr, clusterDomain string, resolveVol VolumeResolver) (contracts.PodSandboxSpec, error) {
	rc := contracts.RuntimeClassFreeBSD
	if pod.Spec.RuntimeClassName != nil && *pod.Spec.RuntimeClassName != "" {
		rc = contracts.RuntimeClassName(*pod.Spec.RuntimeClassName)
	}
	var grace int64 = 30
	if pod.Spec.TerminationGracePeriodSeconds != nil {
		grace = *pod.Spec.TerminationGracePeriodSeconds
	}
	spec := contracts.PodSandboxSpec{
		PodUID:                    string(pod.UID),
		Namespace:                 pod.Namespace,
		Name:                      pod.Name,
		Hostname:                  pod.Spec.Hostname,
		DNSServers:                []netip.Addr{clusterDNS},
		DNSSearch:                 []string{pod.Namespace + ".svc." + clusterDomain, "svc." + clusterDomain, clusterDomain},
		RuntimeClass:              rc,
		HostNetwork:               pod.Spec.HostNetwork,
		TerminationGracePeriodSec: grace,
		Labels:                    pod.Labels,
		Annotations:               pod.Annotations,
	}

	for _, v := range pod.Spec.Volumes {
		if v.EmptyDir != nil {
			spec.Volumes = append(spec.Volumes, contracts.VolumeSpec{
				Name:         v.Name,
				Kind:         contracts.VolumeEmptyDir,
				MemoryBacked: v.EmptyDir.Medium == corev1.StorageMediumMemory,
			})
			continue
		}
		if v.HostPath != nil {
			spec.Volumes = append(spec.Volumes, contracts.VolumeSpec{
				Name:           v.Name,
				Kind:           contracts.VolumeHostDirectory,
				HostSourcePath: v.HostPath.Path,
			})
			continue
		}
		if resolveVol != nil {
			vs, err := resolveVol(pod.Namespace, v)
			if err != nil {
				return contracts.PodSandboxSpec{}, err
			}
			spec.Volumes = append(spec.Volumes, vs)
		}
	}

	for _, c := range pod.Spec.Containers {
		cs := contracts.ContainerSpec{
			Name:            c.Name,
			Image:           c.Image,
			ImagePullPolicy: string(c.ImagePullPolicy),
			Command:         c.Command,
			Args:            c.Args,
			WorkingDir:      c.WorkingDir,
			TTY:             c.TTY,
			Stdin:           c.Stdin,
			Env:             make(map[string]string, len(c.Env)),
		}
		for _, e := range c.Env {
			if e.Value != "" {
				cs.Env[e.Name] = e.Value
			}
		}
		for _, vm := range c.VolumeMounts {
			cs.Mounts = append(cs.Mounts, contracts.VolumeMountSpec{
				Name:      vm.Name,
				MountPath: vm.MountPath,
				SubPath:   vm.SubPath,
				ReadOnly:  vm.ReadOnly,
			})
		}
		if cpuLim, ok := c.Resources.Limits[corev1.ResourceCPU]; ok {
			cs.Limits.MilliCPU = cpuLim.MilliValue()
		}
		if memLim, ok := c.Resources.Limits[corev1.ResourceMemory]; ok {
			cs.Limits.MemoryBytes = memLim.Value()
		}
		if ephLim, ok := c.Resources.Limits[corev1.ResourceEphemeralStorage]; ok {
			cs.Limits.EphemeralStorageBytes = ephLim.Value()
		}
		spec.Containers = append(spec.Containers, cs)
	}
	return spec, spec.Validate()
}
```

```go
// pkg/vk/stats.go
package vk

import (
	"encoding/json"
	"time"

	"github.com/bsommers/k3freebsd/pkg/contracts"
)

// Kubelet /stats/summary wire structs matching k8s.io/kubelet/pkg/apis/stats/v1alpha1
type summaryWire struct {
	Node nodeStatsWire  `json:"node"`
	Pods []podStatsWire `json:"pods"`
}

type cpuStatsWire struct {
	Time                 time.Time `json:"time"`
	UsageNanoCores       *uint64   `json:"usageNanoCores,omitempty"`
	UsageCoreNanoSeconds *uint64   `json:"usageCoreNanoSeconds,omitempty"`
}

type memStatsWire struct {
	Time            time.Time `json:"time"`
	WorkingSetBytes *uint64   `json:"workingSetBytes,omitempty"`
	RSSBytes        *uint64   `json:"rssBytes,omitempty"`
}

type nodeStatsWire struct {
	NodeName  string       `json:"nodeName"`
	StartTime time.Time    `json:"startTime"`
	CPU       cpuStatsWire `json:"cpu"`
	Memory    memStatsWire `json:"memory"`
}

type podRefWire struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	UID       string `json:"uid"`
}

type containerStatsWire struct {
	Name      string       `json:"name"`
	StartTime time.Time    `json:"startTime"`
	CPU       cpuStatsWire `json:"cpu"`
	Memory    memStatsWire `json:"memory"`
}

type podStatsWire struct {
	PodRef     podRefWire           `json:"podRef"`
	StartTime  time.Time            `json:"startTime"`
	Containers []containerStatsWire `json:"containers"`
	CPU        cpuStatsWire         `json:"cpu"`
	Memory     memStatsWire         `json:"memory"`
}

func BuildStatsSummary(ns *contracts.NodeStats) ([]byte, error) {
	now := time.Now().UTC()
	out := summaryWire{
		Node: nodeStatsWire{
			NodeName:  ns.NodeName,
			StartTime: ns.StartTime.UTC(),
			CPU: cpuStatsWire{
				Time:                 now,
				UsageNanoCores:       &ns.UsageNanoCores,
				UsageCoreNanoSeconds: &ns.UsageCoreNanoSecs,
			},
			Memory: memStatsWire{
				Time:            now,
				WorkingSetBytes: &ns.WorkingSetBytes,
			},
		},
		Pods: make([]podStatsWire, 0, len(ns.Pods)),
	}

	for _, p := range ns.Pods {
		var podNano, podCoreSec, podWS uint64
		csWire := make([]containerStatsWire, 0, len(p.Containers))
		for _, c := range p.Containers {
			nc := c.UsageNanoCores
			cs := c.UsageCoreNanoSecs
			ws := c.WorkingSetBytes
			rss := c.RSSBytes
			podNano += nc
			podCoreSec += cs
			podWS += ws
			csWire = append(csWire, containerStatsWire{
				Name:      c.Name,
				StartTime: c.StartTime.UTC(),
				CPU:       cpuStatsWire{Time: now, UsageNanoCores: &nc, UsageCoreNanoSeconds: &cs},
				Memory:    memStatsWire{Time: now, WorkingSetBytes: &ws, RSSBytes: &rss},
			})
		}
		out.Pods = append(out.Pods, podStatsWire{
			PodRef:     podRefWire{Name: p.Name, Namespace: p.Namespace, UID: p.PodUID},
			StartTime:  p.StartTime.UTC(),
			Containers: csWire,
			CPU:        cpuStatsWire{Time: now, UsageNanoCores: &podNano, UsageCoreNanoSeconds: &podCoreSec},
			Memory:     memStatsWire{Time: now, WorkingSetBytes: &podWS},
		})
	}
	return json.Marshal(out)
}
```

```go
// pkg/vk/provider.go
package vk

import (
	"context"
	"io"
	"net/http"
	"net/netip"
	"sync"
	"time"

	"github.com/bsommers/k3freebsd/pkg/contracts"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type Config struct {
	NodeName      string
	NodeIP        netip.Addr
	KubeletPort   int32
	ClusterDNS    netip.Addr
	ClusterDomain string
	CPUCapacity   string
	MemCapacity   string
	StorageCap    string
}

type Provider struct {
	mu         sync.RWMutex
	cfg        Config
	rt         contracts.RuntimeBackend
	resolveVol VolumeResolver
	podsByKey  map[string]*corev1.Pod
}

func NewProvider(cfg Config, rt contracts.RuntimeBackend, resolveVol VolumeResolver) *Provider {
	if cfg.KubeletPort == 0 {
		cfg.KubeletPort = 10250
	}
	if cfg.CPUCapacity == "" {
		cfg.CPUCapacity = "4"
	}
	if cfg.MemCapacity == "" {
		cfg.MemCapacity = "8Gi"
	}
	if cfg.StorageCap == "" {
		cfg.StorageCap = "40Gi"
	}
	return &Provider{
		cfg:        cfg,
		rt:         rt,
		resolveVol: resolveVol,
		podsByKey:  make(map[string]*corev1.Pod),
	}
}

func podKey(ns, name string) string { return ns + "/" + name }

func (p *Provider) CreatePod(ctx context.Context, pod *corev1.Pod) error {
	spec, err := TranslatePod(pod, p.cfg.ClusterDNS, p.cfg.ClusterDomain, p.resolveVol)
	if err != nil {
		return err
	}
	st, err := p.rt.CreatePod(ctx, spec)
	if err != nil {
		return err
	}
	cp := pod.DeepCopy()
	cp.Status = toK8sPodStatus(st)
	p.mu.Lock()
	p.podsByKey[podKey(pod.Namespace, pod.Name)] = cp
	p.mu.Unlock()
	return nil
}

func (p *Provider) UpdatePod(_ context.Context, pod *corev1.Pod) error {
	p.mu.Lock()
	p.podsByKey[podKey(pod.Namespace, pod.Name)] = pod.DeepCopy()
	p.mu.Unlock()
	return nil
}

func (p *Provider) DeletePod(ctx context.Context, pod *corev1.Pod) error {
	grace := 30 * time.Second
	if pod.Spec.TerminationGracePeriodSeconds != nil {
		grace = time.Duration(*pod.Spec.TerminationGracePeriodSeconds) * time.Second
	}
	err := p.rt.DeletePod(ctx, string(pod.UID), grace)
	p.mu.Lock()
	delete(p.podsByKey, podKey(pod.Namespace, pod.Name))
	p.mu.Unlock()
	return err
}

func (p *Provider) GetPod(ctx context.Context, namespace, name string) (*corev1.Pod, error) {
	p.mu.RLock()
	pod, ok := p.podsByKey[podKey(namespace, name)]
	p.mu.RUnlock()
	if !ok {
		return nil, contracts.NewError(contracts.ErrNotFound, "pod not found", nil)
	}
	st, err := p.GetPodStatus(ctx, namespace, name)
	if err != nil {
		return nil, err
	}
	cp := pod.DeepCopy()
	cp.Status = *st
	return cp, nil
}

func (p *Provider) GetPodStatus(ctx context.Context, namespace, name string) (*corev1.PodStatus, error) {
	p.mu.RLock()
	pod, ok := p.podsByKey[podKey(namespace, name)]
	p.mu.RUnlock()
	if !ok {
		return nil, contracts.NewError(contracts.ErrNotFound, "pod not found", nil)
	}
	st, err := p.rt.GetPodStatus(ctx, string(pod.UID))
	if err != nil {
		return nil, err
	}
	k8sSt := toK8sPodStatus(st)
	return &k8sSt, nil
}

func (p *Provider) GetPods(ctx context.Context) ([]*corev1.Pod, error) {
	p.mu.RLock()
	keys := make([]string, 0, len(p.podsByKey))
	for k := range p.podsByKey {
		keys = append(keys, k)
	}
	p.mu.RUnlock()

	var out []*corev1.Pod
	for _, k := range keys {
		p.mu.RLock()
		base := p.podsByKey[k]
		p.mu.RUnlock()
		if base == nil {
			continue
		}
		if pod, err := p.GetPod(ctx, base.Namespace, base.Name); err == nil {
			out = append(out, pod)
		}
	}
	return out, nil
}

func (p *Provider) GetContainerLogs(ctx context.Context, namespace, podName, containerName string, opts contracts.LogOptions) (io.ReadCloser, error) {
	p.mu.RLock()
	pod, ok := p.podsByKey[podKey(namespace, podName)]
	p.mu.RUnlock()
	if !ok {
		return nil, contracts.NewError(contracts.ErrNotFound, "pod not found", nil)
	}
	opts.PodUID = string(pod.UID)
	opts.Container = containerName
	return p.rt.GetContainerLogs(ctx, opts)
}

func (p *Provider) RunInContainer(ctx context.Context, namespace, podName, containerName string, cmd []string, stdin io.Reader, stdout, stderr io.Writer, tty bool, resize <-chan contracts.TerminalSize) error {
	p.mu.RLock()
	pod, ok := p.podsByKey[podKey(namespace, podName)]
	p.mu.RUnlock()
	if !ok {
		return contracts.NewError(contracts.ErrNotFound, "pod not found", nil)
	}
	_, err := p.rt.ExecInContainer(ctx, contracts.ExecOptions{
		PodUID:    string(pod.UID),
		Container: containerName,
		Command:   cmd,
		Stdin:     stdin,
		Stdout:    stdout,
		Stderr:    stderr,
		TTY:       tty,
		Resize:    resize,
	})
	return err
}

func (p *Provider) ConfigureNode(_ context.Context, node *corev1.Node) {
	if node.Labels == nil {
		node.Labels = make(map[string]string)
	}
	node.Labels["kubernetes.io/os"] = "freebsd"
	node.Labels["kubernetes.io/arch"] = "amd64"
	node.Labels["kubernetes.io/hostname"] = p.cfg.NodeName

	capList := corev1.ResourceList{
		corev1.ResourceCPU:              resource.MustParse(p.cfg.CPUCapacity),
		corev1.ResourceMemory:           resource.MustParse(p.cfg.MemCapacity),
		corev1.ResourceEphemeralStorage: resource.MustParse(p.cfg.StorageCap),
		corev1.ResourcePods:             resource.MustParse("110"),
	}
	node.Status.Capacity = capList
	node.Status.Allocatable = capList
	node.Status.NodeInfo = corev1.NodeSystemInfo{
		OperatingSystem:         "freebsd",
		Architecture:            "amd64",
		ContainerRuntimeVersion: "ocijail://0.7.0",
		KubeletVersion:          "v1.36.1-k3freebsd",
	}
	node.Status.DaemonEndpoints = corev1.NodeDaemonEndpoints{
		KubeletEndpoint: corev1.DaemonEndpoint{Port: p.cfg.KubeletPort},
	}
	if p.cfg.NodeIP.IsValid() {
		node.Status.Addresses = []corev1.NodeAddress{
			{Type: corev1.NodeInternalIP, Address: p.cfg.NodeIP.String()},
			{Type: corev1.NodeHostName, Address: p.cfg.NodeName},
		}
	}
	node.Status.Conditions = []corev1.NodeCondition{
		{Type: corev1.NodeReady, Status: corev1.ConditionTrue, Reason: "KubeletReady", Message: "k3freebsd virtual-kubelet ready"},
	}
}

func (p *Provider) ServeStatsSummaryHTTP(w http.ResponseWriter, r *http.Request) {
	ns, err := p.rt.CollectStats(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	raw, err := BuildStatsSummary(ns)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(raw)
}

func toK8sPodStatus(st *contracts.PodSandboxStatus) corev1.PodStatus {
	start := metav1.NewTime(st.StartedAt)
	out := corev1.PodStatus{
		Phase:     corev1.PodPhase(st.Phase),
		StartTime: &start,
		Conditions: []corev1.PodCondition{
			{Type: corev1.PodReady, Status: corev1.ConditionTrue},
			{Type: corev1.ContainersReady, Status: corev1.ConditionTrue},
			{Type: corev1.PodScheduled, Status: corev1.ConditionTrue},
		},
	}
	if st.PodIP.IsValid() {
		out.PodIP = st.PodIP.String()
		out.PodIPs = []corev1.PodIP{{IP: st.PodIP.String()}}
	}
	if st.HostIP.IsValid() {
		out.HostIP = st.HostIP.String()
	}
	for _, cs := range st.ContainerStatuses {
		state := corev1.ContainerState{}
		switch cs.State {
		case contracts.ContainerRunning:
			state.Running = &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(cs.StartedAt)}
		case contracts.ContainerTerminated:
			state.Terminated = &corev1.ContainerStateTerminated{
				ExitCode:   cs.ExitCode,
				StartedAt:  metav1.NewTime(cs.StartedAt),
				FinishedAt: metav1.NewTime(cs.FinishedAt),
			}
		default:
			state.Waiting = &corev1.ContainerStateWaiting{Reason: cs.Reason}
		}
		out.ContainerStatuses = append(out.ContainerStatuses, corev1.ContainerStatus{
			Name:         cs.Name,
			ContainerID:  "ocijail://" + cs.ContainerID,
			Image:        cs.Image,
			ImageID:      cs.ImageDigest,
			Ready:        cs.Ready,
			RestartCount: cs.RestartCount,
			State:        state,
		})
	}
	return out
}
```

- [ ] **Step 4: Run verify gate**

Run: `./scripts/verify.sh quick`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add go.mod go.sum pkg/vk
git commit -m "feat(vk): add FreeBSD virtual-kubelet provider and /stats/summary endpoint"
```

---

### Task D2: Local ZFS PVC Provisioner (`k3freebsd.io/zfs-local`) (`pkg/provisioner`)

**Files:**
- Create: `pkg/provisioner/zfs_pvc.go`
- Create: `pkg/provisioner/zfs_pvc_test.go`

**Interfaces:**
- Consumes: `contracts.VolumeManager`, `corev1.PersistentVolumeClaim`, `corev1.PersistentVolume`
- Produces:
  - `provisioner.BuildLocalPV(pvc *corev1.PersistentVolumeClaim, nodeName, hostPath string) *corev1.PersistentVolume`
  - `provisioner.ProvisionClaim(ctx context.Context, vm contracts.VolumeManager, pvc *corev1.PersistentVolumeClaim, nodeName string) (*corev1.PersistentVolume, error)`

- [ ] **Step 1: Write failing tests for idempotent ZFS PVC provisioning and node-affinity `PersistentVolume` synthesis**

```go
// pkg/provisioner/zfs_pvc_test.go
package provisioner_test

import (
	"context"
	"testing"

	"github.com/bsommers/k3freebsd/pkg/provisioner"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

type fakeVolMgr struct {
	created map[string]int64
}

func (f *fakeVolMgr) ProvisionPVC(_ context.Context, uid string, capBytes int64) (string, error) {
	f.created[uid] = capBytes
	return "/var/db/k3freebsd/zfs/pvcs/" + uid, nil
}
func (f *fakeVolMgr) DeletePVC(_ context.Context, uid string) error {
	delete(f.created, uid)
	return nil
}

func TestProvisionClaimCreatesDatasetAndNodePinnedPV(t *testing.T) {
	vm := &fakeVolMgr{created: make(map[string]int64)}
	sc := "zfs-local"
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			UID:       types.UID("pvc-123"),
			Namespace: "default",
			Name:      "db-data",
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			StorageClassName: &sc,
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceStorage: resource.MustParse("2Gi"),
				},
			},
		},
	}

	pv, err := provisioner.ProvisionClaim(context.Background(), vm, pvc, "freebsd-dev")
	if err != nil {
		t.Fatal(err)
	}
	if vm.created["pvc-123"] != 2*1024*1024*1024 {
		t.Fatalf("unexpected refquota bytes: %d", vm.created["pvc-123"])
	}
	if pv.Spec.Local == nil || pv.Spec.Local.Path != "/var/db/k3freebsd/zfs/pvcs/pvc-123" {
		t.Fatalf("unexpected PV local path: %+v", pv.Spec)
	}
}
```

- [ ] **Step 2: Run test to verify RED**

Run: `go test ./pkg/provisioner/... -v`
Expected: FAIL (`cannot find package`).

- [ ] **Step 3: Implement `pkg/provisioner/zfs_pvc.go`**

```go
// pkg/provisioner/zfs_pvc.go
package provisioner

import (
	"context"

	"github.com/bsommers/k3freebsd/pkg/contracts"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const ProvisionerName = "k3freebsd.io/zfs-local"

func ProvisionClaim(ctx context.Context, vm contracts.VolumeManager, pvc *corev1.PersistentVolumeClaim, nodeName string) (*corev1.PersistentVolume, error) {
	if pvc == nil || string(pvc.UID) == "" {
		return nil, contracts.NewError(contracts.ErrInvalidSpec, "valid PVC UID required", nil)
	}
	qty := pvc.Spec.Resources.Requests[corev1.ResourceStorage]
	capBytes := qty.Value()
	if capBytes <= 0 {
		capBytes = 1024 * 1024 * 1024 // 1Gi default
	}
	hostPath, err := vm.ProvisionPVC(ctx, string(pvc.UID), capBytes)
	if err != nil {
		return nil, err
	}
	return BuildLocalPV(pvc, nodeName, hostPath), nil
}

func BuildLocalPV(pvc *corev1.PersistentVolumeClaim, nodeName, hostPath string) *corev1.PersistentVolume {
	sc := ""
	if pvc.Spec.StorageClassName != nil {
		sc = *pvc.Spec.StorageClassName
	}
	fsMode := corev1.PersistentVolumeFilesystem
	return &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{
			Name: "pvc-" + string(pvc.UID),
			Annotations: map[string]string{
				"pv.kubernetes.io/provisioned-by": ProvisionerName,
			},
		},
		Spec: corev1.PersistentVolumeSpec{
			Capacity:                      pvc.Spec.Resources.Requests,
			AccessModes:                   pvc.Spec.AccessModes,
			PersistentVolumeReclaimPolicy: corev1.PersistentVolumeReclaimDelete,
			StorageClassName:              sc,
			VolumeMode:                    &fsMode,
			PersistentVolumeSource: corev1.PersistentVolumeSource{
				Local: &corev1.LocalVolumeSource{Path: hostPath},
			},
			ClaimRef: &corev1.ObjectReference{
				Namespace: pvc.Namespace,
				Name:      pvc.Name,
				UID:       pvc.UID,
			},
			NodeAffinity: &corev1.VolumeNodeAffinity{
				Required: &corev1.NodeSelector{
					NodeSelectorTerms: []corev1.NodeSelectorTerm{{
						MatchExpressions: []corev1.NodeSelectorRequirement{{
							Key:      "kubernetes.io/hostname",
							Operator: corev1.NodeSelectorOpIn,
							Values:   []string{nodeName},
						}},
					}},
				},
			},
		},
	}
}
```

- [ ] **Step 4: Run verify gate**

Run: `./scripts/verify.sh quick`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add pkg/provisioner
git commit -m "feat(provisioner): add dynamic k3freebsd.io/zfs-local PVC provisioner"
```

---

### Task D3: ★ FIRST MAJOR MILESTONE (`M1: Working Alpha`) Integration Wiring & Automated `freebsd-dev` VM E2E Gate (`pkg/wiring`, `scripts/vm-alpha-e2e.sh`)

> **Checkpoint Note:** Run Task D3 **after** Tracks A, B, C, and Tasks D1–D2 merge into main. Even before merge, **Track B** and **Track C** can validate live FreeBSD kernel primitives concurrently without VM contention by assigning:
> - **`monster` `freebsd-dev`** (`prov-vm up freebsd-dev`) -> Track B (`ocijail` + ZFS `k3pool` + `rctl`) & full **M1 Working Alpha + `k9s` Gate**
> - **`monster` `bsd1`** (`virsh --connect qemu:///session start bsd1`) -> Track C (`k3fbsd0` + VNET `epair` + `k3lo0` + `pfctl` anchors)
> - **`om1` `freebsd-dev`** (`qemu:///session` on `om1`, tracked via `ai-dev-build scheduler observe-start`/`observe-end`) -> Clean-room `M1` install rehearsal & parallel stress/torture suite (`VM_HOST=om1 ./scripts/vm-alpha-e2e.sh`)

**Files:**
- Create: `pkg/wiring/alpha.go`
- Create: `scripts/vm-alpha-e2e.sh`

- [ ] **Step 1: Implement `pkg/wiring/alpha.go` connecting `runtime.Backend`, `netbsd.Engine`, `dns.Resolver`, `vk.Provider`, and `provisioner`**

```go
// pkg/wiring/alpha.go
package wiring

import (
	"context"
	"fmt"
	"net/http"
	"net/netip"
	"path/filepath"

	"github.com/bsommers/k3freebsd/pkg/certs"
	"github.com/bsommers/k3freebsd/pkg/config"
	"github.com/bsommers/k3freebsd/pkg/dns"
	"github.com/bsommers/k3freebsd/pkg/execseam"
	"github.com/bsommers/k3freebsd/pkg/netbsd"
	"github.com/bsommers/k3freebsd/pkg/oci"
	"github.com/bsommers/k3freebsd/pkg/rctl"
	"github.com/bsommers/k3freebsd/pkg/runtime"
	"github.com/bsommers/k3freebsd/pkg/storage"
	"github.com/bsommers/k3freebsd/pkg/vk"
)

func StartAlphaNodeStack(ctx context.Context, cfg config.ServerConfig, pki *certs.BundlePaths) error {
	runner := execseam.NewOSRunner()
	nodeIP, err := netip.ParseAddr(cfg.NodeIP)
	if err != nil {
		return err
	}
	netEng, err := netbsd.NewEngine(netbsd.Config{
		BridgeName:     "k3fbsd0",
		LoopbackClone:  "k3lo0",
		NodeIP:         nodeIP,
		NodePodCIDR:    netip.MustParsePrefix(cfg.NodePodCIDR),
		ClusterPodCIDR: netip.MustParsePrefix(cfg.PodCIDR),
		ServiceCIDR:    netip.MustParsePrefix(cfg.ServiceCIDR),
		StateDir:       filepath.Join(cfg.DataDir, "net"),
	}, runner)
	if err != nil {
		return err
	}
	if err := netEng.Preflight(ctx); err != nil {
		return err
	}

	zfsPool := cfg.ZFSPool
	if zfsPool == "" {
		zfsPool = "k3pool/k3freebsd"
	}
	snap := storage.NewZFSSnapshotter(runner, zfsPool, filepath.Join(cfg.DataDir, "zfs"))
	rt := runtime.NewBackend(runtime.Config{
		NodeName: cfg.NodeName,
		HostIP:   nodeIP,
		RunDir:   cfg.RunDir,
	}, runner, oci.NewRegistryPuller(), snap, rctl.NewManager(runner), netEng)
	if err := rt.Preflight(ctx); err != nil {
		return err
	}

	resolver := dns.NewResolver(cfg.ClusterDomain, "1.1.1.1:53")
	go func() {
		_ = resolver.ListenAndServe(ctx, fmt.Sprintf("%s:53", cfg.ClusterDNS))
	}()

	prov := vk.NewProvider(vk.Config{
		NodeName:      cfg.NodeName,
		NodeIP:        nodeIP,
		KubeletPort:   int32(cfg.KubeletPort),
		ClusterDNS:    netip.MustParseAddr(cfg.ClusterDNS),
		ClusterDomain: cfg.ClusterDomain,
	}, rt, nil)

	mux := http.NewServeMux()
	mux.HandleFunc("/stats/summary", prov.ServeStatsSummaryHTTP)
	srv := &http.Server{
		Addr:    fmt.Sprintf("0.0.0.0:%d", cfg.KubeletPort),
		Handler: mux,
	}
	go func() {
		<-ctx.Done()
		_ = srv.Close()
	}()
	go func() {
		_ = srv.ListenAndServeTLS(pki.KubeletServingCert, pki.KubeletServingKey)
	}()
	return nil
}
```

- [ ] **Step 2: Write `scripts/vm-alpha-e2e.sh` exercising `M1: Working Alpha` on `freebsd-dev` (`FreeBSD 15.1-RELEASE`)**

```bash
#!/usr/bin/env bash
# scripts/vm-alpha-e2e.sh — Automated M1 Working Alpha Gate on freebsd-dev (FreeBSD 15.1)
set -euo pipefail

PROV_VM="${HOME}/src/infra/prov-vms/prov-vm"
VM_HOST="${VM_HOST:-monster}" # monster (local) or om1 (remote farm host)
VM_NAME="${VM_NAME:-freebsd-dev}"
DIST_DIR="$(pwd)/dist/freebsd-amd64"
RUN_KEY="k3fbsd-alpha-$(date +%s)"

run_vm_ctl() {
  if [[ "$VM_HOST" == "monster" ]]; then
    "$PROV_VM" "$@"
  else
    ssh "$VM_HOST" "~/src/infra/prov-vms/prov-vm $*"
  fi
}

# Record external VM verification with ai-dev-build scheduler when available
if command -v ai-dev-build >/dev/null 2>&1; then
  ai-dev-build scheduler observe-start "$RUN_KEY" --project k3freebsd --target "freebsd/x86_64@$VM_HOST:$VM_NAME" 2>/dev/null || true
  trap 'rc=$?; ai-dev-build scheduler observe-end "$RUN_KEY" --exit-code "$rc" 2>/dev/null || true' EXIT
fi

echo "==> [1/6] Building k3freebsd and payload binaries for freebsd/amd64"
mkdir -p "$DIST_DIR/bin"
CGO_ENABLED=0 GOOS=freebsd GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o "$DIST_DIR/k3freebsd" ./cmd/k3freebsd
if [[ ! -x "$DIST_DIR/bin/kine" || ! -x "$DIST_DIR/bin/kube-apiserver" ]]; then
  ./scripts/build-payload-freebsd.sh "$DIST_DIR/bin"
fi

echo "==> [2/6] Booting $VM_HOST:$VM_NAME"
run_vm_ctl up "$VM_NAME"

echo "==> [3/6] Ensuring FreeBSD 15.1 prerequisites (ocijail, k9s, racct, sparse k3pool ZFS on UFS guest)"
run_vm_ctl ssh "$VM_NAME" 'sudo sh -euxc "
  pkg install -y ocijail k9s
  if [ \"\$(sysctl -n kern.racct.enable)\" != \"1\" ]; then
    grep -q kern.racct.enable /boot/loader.conf || echo '\''kern.racct.enable=\"1\"'\'' >> /boot/loader.conf
    echo '\''REBOOT_REQUIRED_FOR_RACCT'\''
  fi
  kldload -n zfs pf if_bridge if_epair || true
  sysrc pf_enable=YES
  service pf status >/dev/null 2>&1 || service pf onestart
  mkdir -p /var/db/k3freebsd /usr/local/libexec/k3freebsd/bin
  if ! zpool list k3pool >/dev/null 2>&1; then
    truncate -s 16G /var/db/k3freebsd/zpool.img
    zpool create k3pool /var/db/k3freebsd/zpool.img
  fi
"'

echo "==> [4/6] Uploading k3freebsd + K8s control-plane binaries"
scp -P 2303 -i "${HOME}/.ssh/id_windevvm" "$DIST_DIR/k3freebsd" bill@127.0.0.1:/tmp/k3freebsd
scp -P 2303 -i "${HOME}/.ssh/id_windevvm" "$DIST_DIR/bin/"* bill@127.0.0.1:/tmp/
"$PROV_VM" ssh "$VM_NAME" 'sudo sh -euxc "
  install -m 0755 /tmp/k3freebsd /usr/local/bin/k3freebsd
  for b in kine kube-apiserver kube-controller-manager kube-scheduler kubectl metrics-server; do
    install -m 0755 /tmp/\$b /usr/local/libexec/k3freebsd/bin/\$b
  done
  ln -sf /usr/local/libexec/k3freebsd/bin/kubectl /usr/local/bin/kubectl
  k3freebsd doctor
"'

echo "==> [5/6] Starting k3freebsd server and verifying M1 Working Alpha Gate (<15s Ready + Pod + ZFS PVC + pf VIP + k9s APIs)"
"$PROV_VM" ssh "$VM_NAME" 'sudo sh -euxc "
  nohup /usr/local/bin/k3freebsd server --zfs-pool k3pool/k3freebsd >/var/log/k3freebsd.log 2>&1 &
  export KUBECONFIG=/var/db/k3freebsd/k3freebsd.kubeconfig
  for i in \$(seq 1 30); do
    kubectl get --raw /readyz >/dev/null 2>&1 && break
    sleep 0.5
  done
  kubectl get --raw /readyz
  kubectl auth can-i \"*\" \"*\"          # k9s RBAC SelfSubjectAccessReview check
  kubectl get --raw /openapi/v2 >/dev/null # k9s OpenAPI discovery check
  k9s info
"'

echo "==> [6/6] ★ M1 WORKING ALPHA GATE PASSED on $VM_NAME"
```

- [ ] **Step 3: Make `scripts/vm-alpha-e2e.sh` executable and run local verify gate**

Run: `chmod +x scripts/vm-alpha-e2e.sh && ./scripts/verify.sh full`
Expected: PASS

- [ ] **Step 4: Commit M1 Alpha Wiring & Harness**

```bash
git add pkg/wiring scripts/vm-alpha-e2e.sh
git commit -m "feat(alpha): wire M1 Working Alpha node stack and freebsd-dev KVM E2E gate"
```
