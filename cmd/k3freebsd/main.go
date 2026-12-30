package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/bsommers/k3freebsd/pkg/addons"
	"github.com/bsommers/k3freebsd/pkg/certs"
	"github.com/bsommers/k3freebsd/pkg/config"
	"github.com/bsommers/k3freebsd/pkg/contracts"
	"github.com/bsommers/k3freebsd/pkg/doctor"
	"github.com/bsommers/k3freebsd/pkg/execseam"
	"github.com/bsommers/k3freebsd/pkg/executor"
	"github.com/bsommers/k3freebsd/pkg/wiring"
)

// DefaultNodeStarter is bound by pkg/wiring in M1 integration so Track A compiles standalone.
var DefaultNodeStarter func(ctx context.Context, cfg config.ServerConfig, pki *certs.BundlePaths) error = wiring.StartAlphaNodeStack

// DefaultNetSetupHook is bound by runtime/network wiring to attach VNET interfaces during ocijail createRuntime.
var DefaultNetSetupHook func(ctx context.Context, containerID string, jailID string, state ociHookState) error = func(ctx context.Context, targetID, jailID string, _ ociHookState) error {
	return wiring.RunNetSetupHook(ctx, config.DefaultServerConfig(), execseam.NewOSRunner(), targetID, jailID)
}

type ociHookState struct {
	OCIVersion  string            `json:"ociVersion"`
	ID          string            `json:"id"`
	Status      string            `json:"status"`
	PID         int               `json:"pid"`
	Bundle      string            `json:"bundle"`
	Annotations map[string]string `json:"annotations"`
}

type serverStatusSnapshot struct {
	PID             int                              `json:"pid"`
	NodeName        string                           `json:"nodeName"`
	APIServerPort   int                              `json:"apiServerPort"`
	AdminKubeconfig string                           `json:"adminKubeconfig"`
	Components      map[string]executor.ProcessState `json:"components"`
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	os.Exit(runCLI(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr, execseam.NewOSRunner()))
}

func runCLI(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, runner execseam.Runner) int {
	if len(args) < 1 {
		usage(stderr)
		return 2
	}

	switch args[0] {
	case "doctor":
		code := 0
		for _, r := range doctor.RunChecks(ctx, runner) {
			status := "PASS"
			if !r.Passed {
				status = "FAIL"
				code = 1
			}
			fmt.Fprintf(stdout, "[%s] %-22s %s\n", status, r.Name, r.Detail)
			if !r.Passed {
				fmt.Fprintf(stdout, "       fix: %s\n", r.Remediation)
			}
		}
		return code
	case "server":
		if err := runServer(ctx, args[1:], stdout, stderr); err != nil {
			fmt.Fprintf(stderr, "k3freebsd server error: %v\n", err)
			return 1
		}
		return 0
	case "status":
		if err := runStatus(args[1:], stdout, stderr); err != nil {
			fmt.Fprintf(stderr, "k3freebsd status: %v\n", err)
			return 1
		}
		return 0
	case "hook":
		if err := runHook(ctx, args[1:], stdin, stderr); err != nil {
			fmt.Fprintf(stderr, "k3freebsd hook error: %v\n", err)
			return 1
		}
		return 0
	default:
		usage(stderr)
		return 2
	}
}

func runServer(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	cfg := config.DefaultServerConfig()
	fs := flag.NewFlagSet("server", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&cfg.DataDir, "data-dir", cfg.DataDir, "Persistent state root")
	fs.StringVar(&cfg.RunDir, "run-dir", cfg.RunDir, "Volatile runtime root")
	fs.StringVar(&cfg.PayloadBinDir, "payload-bin-dir", cfg.PayloadBinDir, "Directory containing kine and K8s binaries")
	fs.StringVar(&cfg.BindAddress, "bind-address", cfg.BindAddress, "API server bind address")
	fs.StringVar(&cfg.NodeName, "node-name", cfg.NodeName, "Kubernetes node name")
	fs.StringVar(&cfg.NodeIP, "node-ip", cfg.NodeIP, "Node IPv4 address")
	fs.StringVar(&cfg.ExtInterface, "ext-interface", cfg.ExtInterface, "External egress interface (auto-detected if empty)")
	fs.IntVar(&cfg.APIServerPort, "apiserver-port", cfg.APIServerPort, "API server HTTPS port")
	fs.IntVar(&cfg.KinePort, "kine-port", cfg.KinePort, "kine listen port")
	fs.IntVar(&cfg.KubeletPort, "kubelet-port", cfg.KubeletPort, "Virtual-Kubelet HTTPS port")
	fs.StringVar(&cfg.PodCIDR, "pod-cidr", cfg.PodCIDR, "Cluster pod CIDR")
	fs.StringVar(&cfg.NodePodCIDR, "node-pod-cidr", cfg.NodePodCIDR, "Node pod CIDR")
	fs.StringVar(&cfg.ServiceCIDR, "service-cidr", cfg.ServiceCIDR, "Service ClusterIP CIDR")
	fs.StringVar(&cfg.ClusterDNS, "cluster-dns", cfg.ClusterDNS, "Cluster DNS VIP")
	fs.StringVar(&cfg.ClusterDomain, "cluster-domain", cfg.ClusterDomain, "Cluster DNS domain")
	fs.StringVar(&cfg.ZFSPool, "zfs-pool", cfg.ZFSPool, "ZFS pool name (optional)")
	fs.StringVar(&cfg.StorageDriver, "storage-driver", cfg.StorageDriver, "auto | zfs | ufs")
	if err := fs.Parse(args); err != nil {
		return err
	}
	config.ResolveNetworkDefaults(ctx, execseam.NewOSRunner(), &cfg)
	if err := cfg.Validate(); err != nil {
		return err
	}

	lock, err := executor.AcquireWorkDirLock(cfg.DataDir)
	if err != nil {
		return err
	}
	defer lock.Release()

	nodeAddr, err := netip.ParseAddr(cfg.NodeIP)
	if err != nil {
		return err
	}
	svcPfx := netip.MustParsePrefix(cfg.ServiceCIDR)
	k8sVIP := svcPfx.Masked().Addr().Next()
	sanIPs := []netip.Addr{netip.MustParseAddr("127.0.0.1"), k8sVIP, nodeAddr}
	sanDNS := []string{
		cfg.NodeName,
		"localhost",
		"kubernetes",
		"kubernetes.default",
		"kubernetes.default.svc",
		"kubernetes.default.svc." + strings.Trim(cfg.ClusterDomain, "."),
	}

	pki, err := certs.EnsurePKIWithPort(cfg.DataDir, cfg.NodeName, cfg.APIServerPort, sanIPs, sanDNS)
	if err != nil {
		return err
	}
	manifestDir := filepath.Join(cfg.DataDir, "manifests")
	rec := addons.NewReconciler(manifestDir, nil, "", "")
	specs := executor.BuildControlPlaneSpecs(cfg, pki)
	metricsMode := "ghcr.io/bsommers/k3freebsd-metrics-server:v0.7.2"
	if msSpec, ok := executor.BuildMetricsServerSpec(cfg, pki); ok {
		specs = append(specs, msSpec)
		metricsMode = "native"
	}
	if _, err := rec.ApplyWithEndpoint(ctx, cfg.ClusterDNS, metricsMode, cfg.NodeIP); err != nil {
		return err
	}

	sup := executor.NewSupervisor(cfg.DataDir, specs)
	if err := sup.Start(ctx); err != nil {
		return err
	}
	defer sup.Stop(context.Background())

	if DefaultNodeStarter != nil {
		if err := DefaultNodeStarter(ctx, cfg, pki); err != nil {
			return err
		}
	}

	if err := os.MkdirAll(cfg.RunDir, 0o750); err != nil {
		return err
	}
	statusPath := filepath.Join(cfg.RunDir, "server.status.json")
	snap := serverStatusSnapshot{
		PID:             os.Getpid(),
		NodeName:        cfg.NodeName,
		APIServerPort:   cfg.APIServerPort,
		AdminKubeconfig: pki.AdminKubeconfig,
		Components:      sup.Status(),
	}
	if b, err := json.MarshalIndent(snap, "", "  "); err == nil {
		_ = os.WriteFile(statusPath, b, 0o644)
		defer os.Remove(statusPath)
	}

	fmt.Fprintf(stdout, "k3freebsd server ready; kubeconfig written to %s\n", pki.AdminKubeconfig)
	select {
	case <-ctx.Done():
		return nil
	case <-sup.Done():
		return sup.FatalErr()
	}
}

func runStatus(args []string, stdout, stderr io.Writer) error {
	cfg := config.DefaultServerConfig()
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&cfg.RunDir, "run-dir", cfg.RunDir, "Volatile runtime root")
	if err := fs.Parse(args); err != nil {
		return err
	}
	raw, err := os.ReadFile(filepath.Join(cfg.RunDir, "server.status.json"))
	if err != nil {
		return contracts.NewError(contracts.ErrNotFound, "server is not running (status file missing)", err)
	}
	var snap serverStatusSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "node: %s (pid %d, apiserver :%d)\nkubeconfig: %s\n", snap.NodeName, snap.PID, snap.APIServerPort, snap.AdminKubeconfig)
	for name, st := range snap.Components {
		fmt.Fprintf(stdout, "  %-24s running=%v pid=%d\n", name, st.Running, st.PID)
	}
	return nil
}

func runHook(ctx context.Context, args []string, stdin io.Reader, stderr io.Writer) error {
	if len(args) < 1 || args[0] != "net-setup" {
		return contracts.NewError(contracts.ErrInvalidSpec, "usage: k3freebsd hook net-setup [--pod-uid <uid>]", nil)
	}
	var podUID string
	fs := flag.NewFlagSet("net-setup", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&podUID, "pod-uid", "", "Optional pod UID override")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}

	payload, err := io.ReadAll(io.LimitReader(stdin, 1<<20))
	if err != nil {
		return err
	}
	var st ociHookState
	if err := json.Unmarshal(payload, &st); err != nil {
		return contracts.NewError(contracts.ErrInvalidSpec, "invalid OCI runtime state.json on stdin", err)
	}
	if strings.TrimSpace(st.ID) == "" {
		return contracts.NewError(contracts.ErrInvalidSpec, "OCI state.json missing container id", nil)
	}
	jailID := ""
	if st.Annotations != nil {
		jailID = strings.TrimSpace(st.Annotations["org.freebsd.jail.jid"])
		if podUID == "" {
			podUID = strings.TrimSpace(st.Annotations["io.kubernetes.pod.uid"])
		}
	}
	if jailID == "" && st.PID > 0 {
		jailID = strconv.Itoa(st.PID)
	}
	if jailID == "" {
		jailID = st.ID
	}
	targetID := st.ID
	if podUID != "" {
		targetID = podUID
	}
	if DefaultNetSetupHook != nil {
		return DefaultNetSetupHook(ctx, targetID, jailID, st)
	}
	return nil
}

func usage(w io.Writer) {
	fmt.Fprintln(w, "Usage: k3freebsd <server|status|doctor|hook> [flags]")
}
