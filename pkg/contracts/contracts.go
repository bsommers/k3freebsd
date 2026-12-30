package contracts

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"time"
)

type ErrorCode string

const (
	ErrInvalidSpec       ErrorCode = "INVALID_SPEC"
	ErrNotFound          ErrorCode = "NOT_FOUND"
	ErrAlreadyExists     ErrorCode = "ALREADY_EXISTS"
	ErrImagePull         ErrorCode = "IMAGE_PULL"
	ErrPlatformMismatch  ErrorCode = "PLATFORM_MISMATCH"
	ErrStorageSetup      ErrorCode = "STORAGE_SETUP"
	ErrNetworkSetup      ErrorCode = "NETWORK_SETUP"
	ErrSandboxSpawn      ErrorCode = "SANDBOX_SPAWN"
	ErrResourceExhausted ErrorCode = "RESOURCE_EXHAUSTED"
	ErrPrerequisite      ErrorCode = "PREREQUISITE_MISSING"
	ErrUnsupported       ErrorCode = "UNSUPPORTED"
	ErrInternal          ErrorCode = "INTERNAL"
)

type CodedError struct {
	Code    ErrorCode
	Message string
	Cause   error
}

func NewError(code ErrorCode, msg string, cause error) *CodedError {
	return &CodedError{Code: code, Message: msg, Cause: cause}
}

func (e *CodedError) Error() string {
	if e.Cause != nil {
		return fmt.Sprintf("[%s] %s: %v", e.Code, e.Message, e.Cause)
	}
	return fmt.Sprintf("[%s] %s", e.Code, e.Message)
}

func (e *CodedError) Unwrap() error { return e.Cause }

func HasCode(err error, code ErrorCode) bool {
	var ce *CodedError
	return errors.As(err, &ce) && ce.Code == code
}

type RuntimeClassName string

const (
	RuntimeClassFreeBSD RuntimeClassName = "freebsd"
	RuntimeClassLinux   RuntimeClassName = "linux"
	RuntimeClassVM      RuntimeClassName = "vm"
)

type PodPhase string

const (
	PodPending   PodPhase = "Pending"
	PodRunning   PodPhase = "Running"
	PodSucceeded PodPhase = "Succeeded"
	PodFailed    PodPhase = "Failed"
)

type VolumeKind string

const (
	VolumeEmptyDir      VolumeKind = "EmptyDir"
	VolumeHostDirectory VolumeKind = "HostPath"
	VolumeProjectedRO   VolumeKind = "ProjectedReadOnly" // ConfigMap, Secret, DownwardAPI, Projected
	VolumeZFSLocalPVC   VolumeKind = "ZFSLocalPVC"
)

type VolumeSpec struct {
	Name           string
	Kind           VolumeKind
	HostSourcePath string            // Populated for HostPath, ZFSLocalPVC, or pre-materialized ProjectedRO
	Files          map[string][]byte // Relative file path -> content for ProjectedReadOnly
	FileModes      map[string]uint32 // Optional file mode overrides (default 0444)
	SizeLimitBytes int64
	ReadOnly       bool
	MemoryBacked   bool // true for Secret / EmptyDir Medium=Memory (tmpfs)
}

type VolumeMountSpec struct {
	Name      string
	MountPath string
	SubPath   string
	ReadOnly  bool
}

type ResourceLimits struct {
	MilliCPU              int64 // e.g., 1000 = 1 core => rctl pcpu:deny=100
	MemoryBytes           int64 // rctl memoryuse:deny=<bytes>
	EphemeralStorageBytes int64 // zfs refquota=<bytes>
	MaxProcs              int64 // rctl maxproc:deny=<n>
}

type ContainerSpec struct {
	Name            string
	Image           string
	ImagePullPolicy string // Always, IfNotPresent, Never
	Command         []string
	Args            []string
	WorkingDir      string
	Env             map[string]string
	UID             *int64
	GID             *int64
	TTY             bool
	Stdin           bool
	Mounts          []VolumeMountSpec
	Limits          ResourceLimits
}

type RegistryAuth struct {
	Server   string
	Username string
	Password string
	Auth     string
}

type PodSandboxSpec struct {
	PodUID                    string
	Namespace                 string
	Name                      string
	Hostname                  string
	DNSServers                []netip.Addr
	DNSSearch                 []string
	RuntimeClass              RuntimeClassName
	HostNetwork               bool
	TerminationGracePeriodSec int64
	Labels                    map[string]string
	Annotations               map[string]string
	InitContainers            []ContainerSpec
	Containers                []ContainerSpec
	Volumes                   []VolumeSpec
	PullSecrets               []RegistryAuth
	Network                   *PodNetworkAllocation
}

func (s PodSandboxSpec) Validate() error {
	if s.PodUID == "" || s.Namespace == "" || s.Name == "" {
		return NewError(ErrInvalidSpec, "pod_uid, namespace, and name are required", nil)
	}
	if len(s.Containers) == 0 {
		return NewError(ErrInvalidSpec, "at least one container is required", nil)
	}
	for _, c := range s.Containers {
		if c.Name == "" || c.Image == "" {
			return NewError(ErrInvalidSpec, "container name and image are required", nil)
		}
	}
	return nil
}

type ContainerStateKind string

const (
	ContainerWaiting    ContainerStateKind = "Waiting"
	ContainerRunning    ContainerStateKind = "Running"
	ContainerTerminated ContainerStateKind = "Terminated"
)

type ContainerStatus struct {
	Name         string
	ContainerID  string
	Image        string
	ImageDigest  string
	State        ContainerStateKind
	Reason       string
	Message      string
	StartedAt    time.Time
	FinishedAt   time.Time
	ExitCode     int32
	RestartCount int32
	Ready        bool
}

type PodSandboxStatus struct {
	PodUID                string
	Namespace             string
	Name                  string
	Phase                 PodPhase
	PodIP                 netip.Addr
	HostIP                netip.Addr
	StartedAt             time.Time
	Reason                string
	Message               string
	InitContainerStatuses []ContainerStatus
	ContainerStatuses     []ContainerStatus
}

type TerminalSize struct {
	Width  uint16
	Height uint16
}

type ExecOptions struct {
	PodUID    string
	Container string
	Command   []string
	Stdin     io.Reader
	Stdout    io.Writer
	Stderr    io.Writer
	TTY       bool
	Resize    <-chan TerminalSize
}

type LogOptions struct {
	PodUID     string
	Container  string
	Follow     bool
	Previous   bool
	TailLines  int64
	SinceTime  time.Time
	Timestamps bool
}

type ContainerStats struct {
	Name              string
	StartTime         time.Time
	UsageNanoCores    uint64
	UsageCoreNanoSecs uint64
	WorkingSetBytes   uint64
	RSSBytes          uint64
	RootfsUsedBytes   uint64
	RootfsCapBytes    uint64
	LogsUsedBytes     uint64
}

type PodStats struct {
	PodUID            string
	Namespace         string
	Name              string
	StartTime         time.Time
	Containers        []ContainerStats
	EphemeralUsedByte uint64
	EphemeralCapByte  uint64
	RxBytes           uint64
	TxBytes           uint64
}

type NodeStats struct {
	NodeName          string
	StartTime         time.Time
	UsageNanoCores    uint64
	UsageCoreNanoSecs uint64
	WorkingSetBytes   uint64
	AvailableMemBytes uint64
	FsAvailableBytes  uint64
	FsCapacityBytes   uint64
	FsUsedBytes       uint64
	Pods              []PodStats
}

// RuntimeBackend is implemented by Track B (and extended in Track E3 for linux/vm RuntimeClasses)
// and consumed by Track D (VKProvider).
type RuntimeBackend interface {
	Preflight(ctx context.Context) error
	CreatePod(ctx context.Context, spec PodSandboxSpec) (*PodSandboxStatus, error)
	DeletePod(ctx context.Context, podUID string, gracePeriod time.Duration) error
	GetPodStatus(ctx context.Context, podUID string) (*PodSandboxStatus, error)
	ListPods(ctx context.Context) ([]*PodSandboxStatus, error)
	GetContainerLogs(ctx context.Context, opts LogOptions) (io.ReadCloser, error)
	ExecInContainer(ctx context.Context, opts ExecOptions) (int32, error)
	DialPodPort(ctx context.Context, podUID string, port uint16) (io.ReadWriteCloser, error)
	CollectStats(ctx context.Context) (*NodeStats, error)
}

// VolumeManager is implemented by Track B (ZFS/UFS local storage) and consumed by Track D (PVC controller).
type VolumeManager interface {
	ProvisionPVC(ctx context.Context, pvcUID string, capacityBytes int64) (hostMountPath string, err error)
	DeletePVC(ctx context.Context, pvcUID string) error
}

type PodNetworkAllocation struct {
	PodUID     string
	PodIP      netip.Addr
	PodPrefix  netip.Prefix
	GatewayIP  netip.Addr
	BridgeName string
	HostIfName string // e.g. veth_a1b2c3d4
	JailIfName string // eth0
	MTU        int
}

type ServicePortRule struct {
	Name       string
	Protocol   string // "tcp" or "udp"
	ClusterIP  netip.Addr
	Port       uint16
	TargetPort uint16
	NodePort   uint16 // 0 if none
	Endpoints  []netip.Addr
	Sticky     bool // SessionAffinity: ClientIP
}

type MeshPeerSpec struct {
	NodeName            string
	PublicKey           string
	Endpoint            string // host:port
	WireGuardIP         netip.Addr
	PodCIDR             netip.Prefix
	PersistentKeepalive int
}

// NetworkBackend is implemented by Track C (and extended in Track E1/E2) and consumed by Track B/D/A.
type NetworkBackend interface {
	Preflight(ctx context.Context) error
	SetupPodNetwork(ctx context.Context, podUID string, jailIDOrName string) (*PodNetworkAllocation, error)
	TeardownPodNetwork(ctx context.Context, podUID string) error
	ReconcileServices(ctx context.Context, rules []ServicePortRule) error
}

// CheckResult is emitted by `k3freebsd doctor` health checks across all tracks.
type CheckResult struct {
	Name        string
	Passed      bool
	Detail      string
	Remediation string
}
