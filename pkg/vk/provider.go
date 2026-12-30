package vk

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"sync"
	"time"

	"github.com/bsommers/k3freebsd/pkg/contracts"
	dto "github.com/prometheus/client_model/go"
	"github.com/virtual-kubelet/virtual-kubelet/node"
	vkapi "github.com/virtual-kubelet/virtual-kubelet/node/api"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	statsv1alpha1 "k8s.io/kubelet/pkg/apis/stats/v1alpha1"
)

var (
	_ node.PodLifecycleHandler = (*Provider)(nil)
	_ node.PodNotifier         = (*Provider)(nil)
	_ node.NodeProvider        = (*Provider)(nil)
)

// vkCodedError preserves contracts.CodedError unwrapping while satisfying virtual-kubelet/errdefs interfaces.
type vkCodedError struct {
	*contracts.CodedError
}

func (e *vkCodedError) Unwrap() error      { return e.CodedError }
func (e *vkCodedError) NotFound() bool     { return e.CodedError.Code == contracts.ErrNotFound }
func (e *vkCodedError) InvalidInput() bool { return e.CodedError.Code == contracts.ErrInvalidSpec }

func wrapCodedErr(err error) error {
	if err == nil {
		return nil
	}
	var vke *vkCodedError
	if errors.As(err, &vke) {
		return err
	}
	var ce *contracts.CodedError
	if errors.As(err, &ce) {
		return &vkCodedError{CodedError: ce}
	}
	return &vkCodedError{CodedError: contracts.NewError(contracts.ErrInternal, err.Error(), err)}
}

// Config configures the FreeBSD virtual-kubelet Provider.
type Config struct {
	NodeName      string
	NodeIP        netip.Addr
	Architecture  string
	KubeletPort   int32
	ClusterDNS    netip.Addr
	ClusterDomain string
	CPUCapacity   string
	MemCapacity   string
	StorageCap    string
	PodsCapacity  string
	KubeClient    kubernetes.Interface
}

// Provider bridges Kubernetes Pod/Node control loops and Kubelet HTTPS streaming endpoints
// to contracts.RuntimeBackend.
type Provider struct {
	mu         sync.RWMutex
	cfg        Config
	rt         contracts.RuntimeBackend
	resolveVol VolumeResolver
	podsByKey  map[string]*corev1.Pod
	notifyPod  func(*corev1.Pod)
	notifyNode func(*corev1.Node)
}

// NewProvider constructs a new FreeBSD virtual-kubelet Provider.
func NewProvider(cfg Config, rt contracts.RuntimeBackend, resolveVol VolumeResolver) *Provider {
	if cfg.NodeName == "" {
		cfg.NodeName = "k3freebsd"
	}
	if cfg.Architecture == "" {
		cfg.Architecture = "amd64"
	}
	if cfg.KubeletPort == 0 {
		cfg.KubeletPort = 10250
	}
	if cfg.ClusterDomain == "" {
		cfg.ClusterDomain = "cluster.local"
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
	if cfg.PodsCapacity == "" {
		cfg.PodsCapacity = "110"
	}
	return &Provider{
		cfg:        cfg,
		rt:         rt,
		resolveVol: resolveVol,
		podsByKey:  make(map[string]*corev1.Pod),
	}
}

func podKey(ns, name string) string { return ns + "/" + name }

// NotifyPods registers virtual-kubelet's asynchronous pod status callback.
func (p *Provider) NotifyPods(_ context.Context, cb func(*corev1.Pod)) {
	p.mu.Lock()
	p.notifyPod = cb
	p.mu.Unlock()
}

// Ping verifies underlying runtime health for virtual-kubelet NodeController heartbeats.
func (p *Provider) Ping(ctx context.Context) error {
	if p.rt == nil {
		return wrapCodedErr(contracts.NewError(contracts.ErrPrerequisite, "runtime backend is nil", nil))
	}
	return wrapCodedErr(p.rt.Preflight(ctx))
}

// NotifyNodeStatus registers virtual-kubelet's asynchronous node status callback.
func (p *Provider) NotifyNodeStatus(_ context.Context, cb func(*corev1.Node)) {
	p.mu.Lock()
	p.notifyNode = cb
	p.mu.Unlock()
}

func (p *Provider) emitPodNotification(pod *corev1.Pod) {
	p.mu.RLock()
	cb := p.notifyPod
	p.mu.RUnlock()
	if cb != nil && pod != nil {
		cb(pod.DeepCopy())
	}
}

// CreatePod translates and spawns a Pod on the FreeBSD RuntimeBackend.
func (p *Provider) CreatePod(ctx context.Context, pod *corev1.Pod) error {
	if pod == nil {
		return wrapCodedErr(contracts.NewError(contracts.ErrInvalidSpec, "pod is nil", nil))
	}
	resolver := p.resolveVol
	if resolver == nil && p.cfg.KubeClient != nil {
		resolver = NewK8sVolumeResolver(ctx, p.cfg.KubeClient, pod)
	}
	spec, err := TranslatePod(pod, p.cfg.ClusterDNS, p.cfg.ClusterDomain, resolver)
	if err != nil {
		return wrapCodedErr(err)
	}
	if p.cfg.KubeClient != nil && len(pod.Spec.ImagePullSecrets) > 0 {
		auths, err := ResolvePullSecrets(ctx, p.cfg.KubeClient, pod)
		if err != nil {
			return wrapCodedErr(err)
		}
		spec.PullSecrets = auths
	}

	st, err := p.rt.CreatePod(ctx, spec)
	if err != nil {
		return wrapCodedErr(err)
	}

	cp := pod.DeepCopy()
	cp.Status = toK8sPodStatus(st)
	p.mu.Lock()
	p.podsByKey[podKey(pod.Namespace, pod.Name)] = cp
	p.mu.Unlock()
	p.emitPodNotification(cp)
	return nil
}

// UpdatePod updates cached Pod metadata in the provider.
func (p *Provider) UpdatePod(_ context.Context, pod *corev1.Pod) error {
	if pod == nil {
		return wrapCodedErr(contracts.NewError(contracts.ErrInvalidSpec, "pod is nil", nil))
	}
	cp := pod.DeepCopy()
	p.mu.Lock()
	if existing, ok := p.podsByKey[podKey(pod.Namespace, pod.Name)]; ok {
		cp.Status = existing.Status
	}
	p.podsByKey[podKey(pod.Namespace, pod.Name)] = cp
	p.mu.Unlock()
	return nil
}

// DeletePod tears down a Pod sandbox on the FreeBSD RuntimeBackend and emits terminal status.
func (p *Provider) DeletePod(ctx context.Context, pod *corev1.Pod) error {
	if pod == nil {
		return wrapCodedErr(contracts.NewError(contracts.ErrInvalidSpec, "pod is nil", nil))
	}
	grace := 30 * time.Second
	if pod.Spec.TerminationGracePeriodSeconds != nil {
		grace = time.Duration(*pod.Spec.TerminationGracePeriodSeconds) * time.Second
	}
	err := p.rt.DeletePod(ctx, string(pod.UID), grace)

	p.mu.Lock()
	delete(p.podsByKey, podKey(pod.Namespace, pod.Name))
	p.mu.Unlock()

	now := metav1.NewTime(time.Now().UTC())
	termPod := pod.DeepCopy()
	termPod.Status.Phase = corev1.PodSucceeded
	for i := range termPod.Status.ContainerStatuses {
		termPod.Status.ContainerStatuses[i].Ready = false
		termPod.Status.ContainerStatuses[i].State = corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{
				ExitCode:   0,
				FinishedAt: now,
				Reason:     "Completed",
			},
		}
	}
	p.emitPodNotification(termPod)

	if err != nil && !contracts.HasCode(err, contracts.ErrNotFound) {
		return wrapCodedErr(err)
	}
	return nil
}

// GetPod returns a deep-copied Pod synchronized with live RuntimeBackend status.
func (p *Provider) GetPod(ctx context.Context, namespace, name string) (*corev1.Pod, error) {
	p.mu.RLock()
	pod, ok := p.podsByKey[podKey(namespace, name)]
	p.mu.RUnlock()
	if !ok {
		return nil, wrapCodedErr(contracts.NewError(contracts.ErrNotFound, "pod not found", nil))
	}
	st, err := p.GetPodStatus(ctx, namespace, name)
	if err != nil {
		return nil, err
	}
	cp := pod.DeepCopy()
	cp.Status = *st
	return cp, nil
}

// GetPodStatus queries the RuntimeBackend and converts sandbox status to corev1.PodStatus.
func (p *Provider) GetPodStatus(ctx context.Context, namespace, name string) (*corev1.PodStatus, error) {
	p.mu.RLock()
	pod, ok := p.podsByKey[podKey(namespace, name)]
	p.mu.RUnlock()
	if !ok {
		return nil, wrapCodedErr(contracts.NewError(contracts.ErrNotFound, "pod not found", nil))
	}
	st, err := p.rt.GetPodStatus(ctx, string(pod.UID))
	if err != nil {
		return nil, wrapCodedErr(err)
	}
	k8sSt := toK8sPodStatus(st)
	return &k8sSt, nil
}

// GetPods returns all running/known pods tracked by the provider.
func (p *Provider) GetPods(ctx context.Context) ([]*corev1.Pod, error) {
	p.mu.RLock()
	bases := make([]*corev1.Pod, 0, len(p.podsByKey))
	for _, pod := range p.podsByKey {
		if pod != nil {
			bases = append(bases, pod)
		}
	}
	p.mu.RUnlock()

	out := make([]*corev1.Pod, 0, len(bases))
	for _, base := range bases {
		if pod, err := p.GetPod(ctx, base.Namespace, base.Name); err == nil {
			out = append(out, pod)
		}
	}
	return out, nil
}

// GetContainerLogs opens a container log stream from the RuntimeBackend.
func (p *Provider) GetContainerLogs(ctx context.Context, namespace, podName, containerName string, opts contracts.LogOptions) (io.ReadCloser, error) {
	p.mu.RLock()
	pod, ok := p.podsByKey[podKey(namespace, podName)]
	p.mu.RUnlock()
	if !ok {
		return nil, wrapCodedErr(contracts.NewError(contracts.ErrNotFound, "pod not found", nil))
	}
	opts.PodUID = string(pod.UID)
	opts.Container = containerName
	rc, err := p.rt.GetContainerLogs(ctx, opts)
	if err != nil {
		return nil, wrapCodedErr(err)
	}
	return rc, nil
}

// RunInContainer executes a command inside a running FreeBSD container/jail with optional PTY resize.
func (p *Provider) RunInContainer(ctx context.Context, namespace, podName, containerName string, cmd []string, stdin io.Reader, stdout, stderr io.Writer, tty bool, resize <-chan contracts.TerminalSize) error {
	p.mu.RLock()
	pod, ok := p.podsByKey[podKey(namespace, podName)]
	p.mu.RUnlock()
	if !ok {
		return wrapCodedErr(contracts.NewError(contracts.ErrNotFound, "pod not found", nil))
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
	return wrapCodedErr(err)
}

// AttachToContainer bridges virtual-kubelet AttachIO streams to the container.
func (p *Provider) AttachToContainer(ctx context.Context, namespace, podName, containerName string, attach vkapi.AttachIO) error {
	return p.execWithAttachIO(ctx, namespace, podName, containerName, nil, attach)
}

func (p *Provider) execWithAttachIO(ctx context.Context, namespace, podName, containerName string, cmd []string, attach vkapi.AttachIO) error {
	if attach == nil {
		return wrapCodedErr(contracts.NewError(contracts.ErrInvalidSpec, "attach IO is nil", nil))
	}
	var resizeCh chan contracts.TerminalSize
	if src := attach.Resize(); src != nil {
		resizeCh = make(chan contracts.TerminalSize, 4)
		go func() {
			defer close(resizeCh)
			for {
				select {
				case <-ctx.Done():
					return
				case sz, ok := <-src:
					if !ok {
						return
					}
					select {
					case resizeCh <- contracts.TerminalSize{Width: sz.Width, Height: sz.Height}:
					case <-ctx.Done():
						return
					}
				}
			}
		}()
	}

	var stdout, stderr io.Writer
	if w := attach.Stdout(); w != nil {
		stdout = w
		defer func() { _ = w.Close() }()
	}
	if w := attach.Stderr(); w != nil {
		stderr = w
		defer func() { _ = w.Close() }()
	}

	return p.RunInContainer(ctx, namespace, podName, containerName, cmd, attach.Stdin(), stdout, stderr, attach.TTY(), resizeCh)
}

// PortForward proxies a bidirectional SPDY/WebSocket port-forward stream to a Pod's VNET IP:port.
func (p *Provider) PortForward(ctx context.Context, namespace, podName string, port int32, stream io.ReadWriteCloser) error {
	if stream == nil {
		return wrapCodedErr(contracts.NewError(contracts.ErrInvalidSpec, "port-forward stream is nil", nil))
	}
	defer func() { _ = stream.Close() }()
	if port <= 0 || port > 65535 {
		return wrapCodedErr(contracts.NewError(contracts.ErrInvalidSpec, "invalid target port", nil))
	}

	p.mu.RLock()
	pod, ok := p.podsByKey[podKey(namespace, podName)]
	p.mu.RUnlock()
	if !ok {
		return wrapCodedErr(contracts.NewError(contracts.ErrNotFound, "pod not found", nil))
	}

	targetConn, err := p.rt.DialPodPort(ctx, string(pod.UID), uint16(port))
	if err != nil {
		return wrapCodedErr(err)
	}
	defer func() { _ = targetConn.Close() }()

	errCh := make(chan error, 2)
	go func() {
		_, cpErr := io.Copy(targetConn, stream)
		errCh <- cpErr
	}()
	go func() {
		_, cpErr := io.Copy(stream, targetConn)
		errCh <- cpErr
	}()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case cpErr := <-errCh:
		_ = targetConn.Close()
		_ = stream.Close()
		<-errCh
		return cpErr
	}
}

// GetStatsSummary collects live node & pod metrics and returns a Kubelet stats/v1alpha1.Summary.
func (p *Provider) GetStatsSummary(ctx context.Context) (*statsv1alpha1.Summary, error) {
	ns, err := p.rt.CollectStats(ctx)
	if err != nil {
		return nil, wrapCodedErr(err)
	}
	if ns == nil {
		return nil, wrapCodedErr(contracts.NewError(contracts.ErrInternal, "runtime returned nil stats", nil))
	}
	return BuildStatsSummaryStruct(ns), nil
}

// GetMetricsResource collects live node & pod metrics in Prometheus format for /metrics/resource.
func (p *Provider) GetMetricsResource(ctx context.Context) ([]*dto.MetricFamily, error) {
	ns, err := p.rt.CollectStats(ctx)
	if err != nil {
		return nil, wrapCodedErr(err)
	}
	if ns == nil {
		return nil, wrapCodedErr(contracts.NewError(contracts.ErrInternal, "runtime returned nil stats", nil))
	}
	return BuildMetricsResourceFamilies(ns), nil
}

// ConfigureNode populates corev1.Node labels, Capacity, Allocatable, NodeInfo, DaemonEndpoints,
// Addresses, and Conditions required by the Kubernetes scheduler, metrics-server, and k9s.
func (p *Provider) ConfigureNode(_ context.Context, node *corev1.Node) {
	if node == nil {
		return
	}
	if node.Name == "" {
		node.Name = p.cfg.NodeName
	}
	if node.Labels == nil {
		node.Labels = make(map[string]string)
	}
	node.Labels["kubernetes.io/os"] = "freebsd"
	node.Labels["kubernetes.io/arch"] = p.cfg.Architecture
	node.Labels["kubernetes.io/hostname"] = p.cfg.NodeName
	node.Labels["beta.kubernetes.io/os"] = "freebsd"
	node.Labels["beta.kubernetes.io/arch"] = p.cfg.Architecture

	capList := corev1.ResourceList{
		corev1.ResourceCPU:              resource.MustParse(p.cfg.CPUCapacity),
		corev1.ResourceMemory:           resource.MustParse(p.cfg.MemCapacity),
		corev1.ResourceEphemeralStorage: resource.MustParse(p.cfg.StorageCap),
		corev1.ResourcePods:             resource.MustParse(p.cfg.PodsCapacity),
	}
	node.Status.Capacity = capList
	node.Status.Allocatable = capList.DeepCopy()
	node.Status.NodeInfo = corev1.NodeSystemInfo{
		OperatingSystem:         "freebsd",
		Architecture:            p.cfg.Architecture,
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
	} else {
		node.Status.Addresses = []corev1.NodeAddress{
			{Type: corev1.NodeHostName, Address: p.cfg.NodeName},
		}
	}

	now := metav1.NewTime(time.Now().UTC())
	node.Status.Conditions = []corev1.NodeCondition{
		{
			Type:               corev1.NodeReady,
			Status:             corev1.ConditionTrue,
			LastHeartbeatTime:  now,
			LastTransitionTime: now,
			Reason:             "KubeletReady",
			Message:            "k3freebsd virtual-kubelet ready",
		},
		{
			Type:               corev1.NodeMemoryPressure,
			Status:             corev1.ConditionFalse,
			LastHeartbeatTime:  now,
			LastTransitionTime: now,
			Reason:             "KubeletHasSufficientMemory",
			Message:            "k3freebsd has sufficient memory available",
		},
		{
			Type:               corev1.NodeDiskPressure,
			Status:             corev1.ConditionFalse,
			LastHeartbeatTime:  now,
			LastTransitionTime: now,
			Reason:             "KubeletHasNoDiskPressure",
			Message:            "k3freebsd has no disk pressure",
		},
		{
			Type:               corev1.NodePIDPressure,
			Status:             corev1.ConditionFalse,
			LastHeartbeatTime:  now,
			LastTransitionTime: now,
			Reason:             "KubeletHasSufficientPID",
			Message:            "k3freebsd has sufficient PID available",
		},
		{
			Type:               corev1.NodeNetworkUnavailable,
			Status:             corev1.ConditionFalse,
			LastHeartbeatTime:  now,
			LastTransitionTime: now,
			Reason:             "RouteCreated",
			Message:            "k3freebsd VNET bridge and pf rules configured",
		},
	}
}

// ServeStatsSummaryHTTP serves Kubelet /stats/summary JSON directly over HTTP.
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

// PodHandlerConfig builds virtual-kubelet's full Kubelet HTTP streaming & metrics configuration.
func (p *Provider) PodHandlerConfig() vkapi.PodHandlerConfig {
	return vkapi.PodHandlerConfig{
		RunInContainer: func(ctx context.Context, namespace, podName, containerName string, cmd []string, attach vkapi.AttachIO) error {
			return p.execWithAttachIO(ctx, namespace, podName, containerName, cmd, attach)
		},
		AttachToContainer: p.AttachToContainer,
		PortForward:       p.PortForward,
		GetContainerLogs: func(ctx context.Context, namespace, podName, containerName string, opts vkapi.ContainerLogOpts) (io.ReadCloser, error) {
			since := opts.SinceTime
			if since.IsZero() && opts.SinceSeconds > 0 {
				since = time.Now().Add(-time.Duration(opts.SinceSeconds) * time.Second)
			}
			return p.GetContainerLogs(ctx, namespace, podName, containerName, contracts.LogOptions{
				Follow:     opts.Follow,
				Previous:   opts.Previous,
				TailLines:  int64(opts.Tail),
				SinceTime:  since,
				Timestamps: opts.Timestamps,
			})
		},
		GetPods:               p.GetPods,
		GetPodsFromKubernetes: p.GetPods,
		GetStatsSummary:       p.GetStatsSummary,
		GetMetricsResource:    p.GetMetricsResource,
		StreamIdleTimeout:     15 * time.Minute,
		StreamCreationTimeout: 30 * time.Second,
	}
}

// AttachRoutes registers /containerLogs, /exec, /attach, /portForward, /pods, /runningpods/,
// and /stats/summary onto mux.
func (p *Provider) AttachRoutes(mux *http.ServeMux) {
	vkapi.AttachPodRoutes(p.PodHandlerConfig(), mux, true)
}

// NewMux returns an *http.ServeMux pre-wired with all Kubelet streaming and /stats/summary routes.
func (p *Provider) NewMux() *http.ServeMux {
	mux := http.NewServeMux()
	p.AttachRoutes(mux)
	return mux
}

func toK8sPodStatus(st *contracts.PodSandboxStatus) corev1.PodStatus {
	if st == nil {
		return corev1.PodStatus{Phase: corev1.PodPending}
	}
	start := metav1.NewTime(st.StartedAt)
	allReady := len(st.ContainerStatuses) > 0
	for _, cs := range st.ContainerStatuses {
		if !cs.Ready {
			allReady = false
			break
		}
	}
	readyCond := corev1.ConditionFalse
	if st.Phase == contracts.PodRunning && allReady {
		readyCond = corev1.ConditionTrue
	}

	out := corev1.PodStatus{
		Phase:     corev1.PodPhase(st.Phase),
		Reason:    st.Reason,
		Message:   st.Message,
		StartTime: &start,
		Conditions: []corev1.PodCondition{
			{Type: corev1.PodScheduled, Status: corev1.ConditionTrue},
			{Type: corev1.PodInitialized, Status: corev1.ConditionTrue},
			{Type: corev1.ContainersReady, Status: readyCond},
			{Type: corev1.PodReady, Status: readyCond},
		},
	}
	if st.PodIP.IsValid() {
		out.PodIP = st.PodIP.String()
		out.PodIPs = []corev1.PodIP{{IP: st.PodIP.String()}}
	}
	if st.HostIP.IsValid() {
		out.HostIP = st.HostIP.String()
	}
	for _, ics := range st.InitContainerStatuses {
		out.InitContainerStatuses = append(out.InitContainerStatuses, toK8sContainerStatus(ics))
	}
	for _, cs := range st.ContainerStatuses {
		out.ContainerStatuses = append(out.ContainerStatuses, toK8sContainerStatus(cs))
	}
	return out
}

func toK8sContainerStatus(cs contracts.ContainerStatus) corev1.ContainerStatus {
	state := corev1.ContainerState{}
	switch cs.State {
	case contracts.ContainerRunning:
		state.Running = &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(cs.StartedAt)}
	case contracts.ContainerTerminated:
		state.Terminated = &corev1.ContainerStateTerminated{
			ExitCode:   cs.ExitCode,
			Reason:     cs.Reason,
			Message:    cs.Message,
			StartedAt:  metav1.NewTime(cs.StartedAt),
			FinishedAt: metav1.NewTime(cs.FinishedAt),
		}
	default:
		state.Waiting = &corev1.ContainerStateWaiting{
			Reason:  cs.Reason,
			Message: cs.Message,
		}
	}
	cid := cs.ContainerID
	if cid != "" {
		cid = "ocijail://" + cid
	}
	return corev1.ContainerStatus{
		Name:         cs.Name,
		ContainerID:  cid,
		Image:        cs.Image,
		ImageID:      cs.ImageDigest,
		Ready:        cs.Ready,
		RestartCount: cs.RestartCount,
		State:        state,
	}
}
