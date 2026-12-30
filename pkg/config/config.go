package config

import (
	"context"
	"net/netip"
	"os"
	"strings"

	"github.com/bsommers/k3freebsd/pkg/contracts"
	"github.com/bsommers/k3freebsd/pkg/execseam"
)

type ServerConfig struct {
	DataDir        string
	RunDir         string
	PayloadBinDir  string
	BindAddress    string
	NodeName       string
	NodeIP         string
	ExtInterface   string
	APIServerPort  int
	KinePort       int
	KubeletPort    int
	PodCIDR        string
	NodePodCIDR    string
	ServiceCIDR    string
	ClusterDNS     string
	ClusterDomain  string
	ZFSPool        string // auto-detected or sparse-file backed if empty
	StorageDriver  string // "auto" | "zfs" | "ufs"
	BootstrapToken string
}

func DefaultServerConfig() ServerConfig {
	host, _ := os.Hostname()
	if host == "" {
		host = "k3freebsd-node"
	}
	return ServerConfig{
		DataDir:       "/var/db/k3freebsd",
		RunDir:        "/var/run/k3freebsd",
		PayloadBinDir: "/usr/local/libexec/k3freebsd/bin",
		BindAddress:   "0.0.0.0",
		NodeName:      host,
		NodeIP:        "127.0.0.1",
		APIServerPort: 6444,
		KinePort:      2379,
		KubeletPort:   10250,
		PodCIDR:       "10.42.0.0/16",
		NodePodCIDR:   "10.42.0.0/24",
		ServiceCIDR:   "10.43.0.0/16",
		ClusterDNS:    "10.43.0.10",
		ClusterDomain: "cluster.local",
		StorageDriver: "auto",
	}
}

func (c ServerConfig) Validate() error {
	if strings.TrimSpace(c.DataDir) == "" || strings.TrimSpace(c.RunDir) == "" ||
		strings.TrimSpace(c.PayloadBinDir) == "" || strings.TrimSpace(c.NodeName) == "" {
		return contracts.NewError(contracts.ErrInvalidSpec, "data-dir, run-dir, payload-bin-dir, and node-name are required", nil)
	}
	domain := strings.Trim(c.ClusterDomain, ".")
	if domain == "" || strings.ContainsAny(domain, " \t\r\n/") {
		return contracts.NewError(contracts.ErrInvalidSpec, "valid cluster-domain is required", nil)
	}
	if _, err := netip.ParseAddr(c.BindAddress); err != nil {
		return contracts.NewError(contracts.ErrInvalidSpec, "invalid bind-address", err)
	}
	if _, err := netip.ParseAddr(c.NodeIP); err != nil {
		return contracts.NewError(contracts.ErrInvalidSpec, "invalid node-ip", err)
	}
	for _, p := range []int{c.APIServerPort, c.KinePort, c.KubeletPort} {
		if p <= 0 || p > 65535 {
			return contracts.NewError(contracts.ErrInvalidSpec, "ports must be in 1..65535", nil)
		}
	}
	if c.APIServerPort == c.KinePort || c.APIServerPort == c.KubeletPort || c.KinePort == c.KubeletPort {
		return contracts.NewError(contracts.ErrInvalidSpec, "apiserver, kine, and kubelet ports must be distinct", nil)
	}
	podPfx, err := netip.ParsePrefix(c.PodCIDR)
	if err != nil {
		return contracts.NewError(contracts.ErrInvalidSpec, "invalid pod-cidr", err)
	}
	nodePodPfx, err := netip.ParsePrefix(c.NodePodCIDR)
	if err != nil {
		return contracts.NewError(contracts.ErrInvalidSpec, "invalid node-pod-cidr", err)
	}
	if !podPfx.Contains(nodePodPfx.Addr()) || nodePodPfx.Bits() < podPfx.Bits() {
		return contracts.NewError(contracts.ErrInvalidSpec, "node-pod-cidr must reside inside pod-cidr", nil)
	}
	svcPfx, err := netip.ParsePrefix(c.ServiceCIDR)
	if err != nil {
		return contracts.NewError(contracts.ErrInvalidSpec, "invalid service-cidr", err)
	}
	if podPfx.Overlaps(svcPfx) {
		return contracts.NewError(contracts.ErrInvalidSpec, "pod-cidr and service-cidr must not overlap", err)
	}
	dnsAddr, err := netip.ParseAddr(c.ClusterDNS)
	if err != nil || !svcPfx.Contains(dnsAddr) {
		return contracts.NewError(contracts.ErrInvalidSpec, "cluster-dns must reside inside service-cidr", err)
	}
	switch c.StorageDriver {
	case "auto", "zfs", "ufs":
	default:
		return contracts.NewError(contracts.ErrInvalidSpec, "storage-driver must be auto, zfs, or ufs", nil)
	}
	return nil
}

// ResolveNetworkDefaults auto-detects ExtInterface from the default route and NodeIP
// from that interface when NodeIP is empty or loopback, via execseam.Runner.
func ResolveNetworkDefaults(ctx context.Context, runner execseam.Runner, cfg *ServerConfig) {
	if cfg == nil || runner == nil {
		return
	}
	if strings.TrimSpace(cfg.ExtInterface) == "" {
		if res, err := runner.Run(ctx, execseam.Spec{Name: "route", Args: []string{"-n", "get", "default"}}); err == nil {
			for _, line := range strings.Split(res.Stdout, "\n") {
				line = strings.TrimSpace(line)
				if strings.HasPrefix(line, "interface:") {
					ifname := strings.TrimSpace(strings.TrimPrefix(line, "interface:"))
					if ifname != "" {
						cfg.ExtInterface = ifname
						break
					}
				}
			}
		}
	}
	if (strings.TrimSpace(cfg.NodeIP) == "" || cfg.NodeIP == "127.0.0.1") && cfg.ExtInterface != "" {
		if res, err := runner.Run(ctx, execseam.Spec{Name: "ifconfig", Args: []string{cfg.ExtInterface, "inet"}}); err == nil {
			for _, line := range strings.Split(res.Stdout, "\n") {
				fields := strings.Fields(line)
				for i := 0; i+1 < len(fields); i++ {
					if fields[i] == "inet" {
						if addr, perr := netip.ParseAddr(fields[i+1]); perr == nil && addr.Is4() && !addr.IsLoopback() {
							cfg.NodeIP = addr.String()
							return
						}
					}
				}
			}
		}
	}
}
