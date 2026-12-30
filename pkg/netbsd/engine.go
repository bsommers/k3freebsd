package netbsd

import (
	"bytes"
	"context"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/bsommers/k3freebsd/pkg/contracts"
	"github.com/bsommers/k3freebsd/pkg/execseam"
	"github.com/bsommers/k3freebsd/pkg/netbsd/ipam"
	"github.com/bsommers/k3freebsd/pkg/netbsd/pf"
	"github.com/bsommers/k3freebsd/pkg/netbsd/vnet"
)

var _ contracts.NetworkBackend = (*Engine)(nil)

type Config struct {
	ExtInterface   string
	BridgeName     string
	LoopbackClone  string
	NodeIP         netip.Addr
	NodePodCIDR    netip.Prefix
	ClusterPodCIDR netip.Prefix
	ServiceCIDR    netip.Prefix
	StateDir       string
	PfConfPath     string
	MTU            int
}

type Engine struct {
	mu      sync.Mutex
	cfg     Config
	runner  execseam.Runner
	ipam    *ipam.Allocator
	vnetMgr *vnet.Manager
	podIfs  map[string]string
}

func NewEngine(cfg Config, runner execseam.Runner) (*Engine, error) {
	if cfg.BridgeName == "" {
		cfg.BridgeName = "k3fbsd0"
	}
	if cfg.LoopbackClone == "" {
		cfg.LoopbackClone = "k3lo0"
	}
	if cfg.PfConfPath == "" {
		cfg.PfConfPath = "/etc/pf.conf"
	}
	if cfg.MTU <= 0 {
		cfg.MTU = 1420
	}
	alloc, err := ipam.NewAllocator(cfg.NodePodCIDR, filepath.Join(cfg.StateDir, "ipam.json"))
	if err != nil {
		return nil, err
	}
	bridgeCIDR := netip.PrefixFrom(alloc.Gateway(), cfg.NodePodCIDR.Bits())
	return &Engine{
		cfg:     cfg,
		runner:  runner,
		ipam:    alloc,
		vnetMgr: vnet.NewManager(runner, cfg.BridgeName, cfg.LoopbackClone, bridgeCIDR),
		podIfs:  make(map[string]string),
	}, nil
}

func (e *Engine) Preflight(ctx context.Context) error {
	if err := e.vnetMgr.EnsureHostInterfaces(ctx); err != nil {
		return err
	}
	existing, _ := os.ReadFile(e.cfg.PfConfPath)
	patched := pf.EnsureRootAnchorBlock(string(existing))
	if patched != string(existing) {
		if err := os.MkdirAll(filepath.Dir(e.cfg.PfConfPath), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(e.cfg.PfConfPath, []byte(patched), 0o644); err != nil {
			return contracts.NewError(contracts.ErrNetworkSetup, "failed updating pf.conf anchor block", err)
		}
		if _, err := e.runner.Run(ctx, execseam.Spec{Name: "pfctl", Args: []string{"-f", e.cfg.PfConfPath}}); err != nil {
			return contracts.NewError(contracts.ErrNetworkSetup, "pfctl reload root pf.conf failed", err)
		}
	}
	baseRules := pf.RenderBaseRulesWithNodeIP(e.cfg.ExtInterface, e.cfg.BridgeName, e.cfg.LoopbackClone,
		e.cfg.NodeIP, e.cfg.NodePodCIDR, e.cfg.ClusterPodCIDR, e.cfg.ServiceCIDR)
	return e.loadAnchor(ctx, "k3freebsd/base", baseRules)
}

func (e *Engine) SetupPodNetwork(ctx context.Context, podUID, jailIDOrName string) (*contracts.PodNetworkAllocation, error) {
	podIP, gwIP, err := e.ipam.Allocate(podUID)
	if err != nil {
		return nil, err
	}
	alloc, err := e.vnetMgr.AttachPod(ctx, podUID, jailIDOrName, podIP, gwIP, e.cfg.NodePodCIDR.Bits(), e.cfg.MTU)
	if err != nil {
		_ = e.ipam.Release(podUID)
		return nil, err
	}
	e.mu.Lock()
	e.podIfs[podUID] = alloc.HostIfName
	e.mu.Unlock()
	return alloc, nil
}

func (e *Engine) TeardownPodNetwork(ctx context.Context, podUID string) error {
	e.mu.Lock()
	hostIf := e.podIfs[podUID]
	delete(e.podIfs, podUID)
	e.mu.Unlock()

	if hostIf == "" {
		hostIf = vnet.HostVethName(podUID)
	}
	_ = e.vnetMgr.DetachPod(ctx, hostIf)
	return e.ipam.Release(podUID)
}

func (e *Engine) ReconcileServices(ctx context.Context, rules []contracts.ServicePortRule) error {
	var vips []netip.Addr
	for _, r := range rules {
		if len(r.Endpoints) > 0 && r.ClusterIP.IsValid() {
			vips = append(vips, r.ClusterIP)
		}
	}
	if err := e.vnetMgr.SyncLoopbackVIPs(ctx, vips); err != nil {
		return err
	}
	rendered := pf.RenderServiceRules(rules, e.cfg.NodeIP)
	return e.loadAnchor(ctx, "k3freebsd/services", rendered)
}

func (e *Engine) loadAnchor(ctx context.Context, anchor, rules string) error {
	if strings.TrimSpace(rules) == "" {
		_, _ = e.runner.Run(ctx, execseam.Spec{Name: "pfctl", Args: []string{"-a", anchor, "-F", "all"}})
		return nil
	}
	if _, err := e.runner.Run(ctx, execseam.Spec{
		Name:  "pfctl",
		Args:  []string{"-nf", "-"},
		Stdin: bytes.NewBufferString(rules),
	}); err != nil {
		return contracts.NewError(contracts.ErrNetworkSetup, "pfctl syntax validation failed for "+anchor, err)
	}
	if _, err := e.runner.Run(ctx, execseam.Spec{
		Name:  "pfctl",
		Args:  []string{"-a", anchor, "-f", "-"},
		Stdin: bytes.NewBufferString(rules),
	}); err != nil {
		return contracts.NewError(contracts.ErrNetworkSetup, "pfctl load failed for "+anchor, err)
	}
	return nil
}
