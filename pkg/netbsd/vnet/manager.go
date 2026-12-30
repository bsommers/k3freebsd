package vnet

import (
	"context"
	"fmt"
	"net/netip"
	"strconv"
	"strings"
	"sync"

	"github.com/bsommers/k3freebsd/pkg/contracts"
	"github.com/bsommers/k3freebsd/pkg/execseam"
)

type Manager struct {
	mu          sync.Mutex
	runner      execseam.Runner
	bridgeName  string
	loCloneName string
	bridgeCIDR  netip.Prefix
	activeVIPs  map[netip.Addr]struct{}
}

func NewManager(runner execseam.Runner, bridgeName, loCloneName string, bridgeCIDR netip.Prefix) *Manager {
	return &Manager{
		runner:      runner,
		bridgeName:  bridgeName,
		loCloneName: loCloneName,
		bridgeCIDR:  bridgeCIDR,
		activeVIPs:  make(map[netip.Addr]struct{}),
	}
}

func (m *Manager) EnsureHostInterfaces(ctx context.Context) error {
	for _, mod := range []string{"if_bridge", "if_epair", "pf"} {
		_, _ = m.runner.Run(ctx, execseam.Spec{Name: "kldload", Args: []string{"-n", mod}})
	}
	for _, kv := range []string{
		"net.inet.ip.forwarding=1",
		"net.link.bridge.pfil_member=1",
		"net.link.bridge.pfil_bridge=0",
		"net.pf.filter_local=1",
	} {
		if _, err := m.runner.Run(ctx, execseam.Spec{Name: "sysctl", Args: []string{kv}}); err != nil {
			return contracts.NewError(contracts.ErrNetworkSetup, "sysctl failed: "+kv, err)
		}
	}

	if _, err := m.runner.Run(ctx, execseam.Spec{Name: "ifconfig", Args: []string{m.bridgeName}}); err != nil {
		if _, err := m.runner.Run(ctx, execseam.Spec{Name: "ifconfig", Args: []string{"bridge", "create", "name", m.bridgeName}}); err != nil {
			return contracts.NewError(contracts.ErrNetworkSetup, "failed creating bridge "+m.bridgeName, err)
		}
	}
	if _, err := m.runner.Run(ctx, execseam.Spec{Name: "ifconfig", Args: []string{m.bridgeName, "inet", m.bridgeCIDR.String(), "up"}}); err != nil {
		return contracts.NewError(contracts.ErrNetworkSetup, "failed assigning bridge CIDR", err)
	}

	// Dedicated loopback clone k3lo0 (ADR-01: unaffected by `set skip on lo0`, forces host->ClusterIP into PF_IN)
	if _, err := m.runner.Run(ctx, execseam.Spec{Name: "ifconfig", Args: []string{m.loCloneName}}); err != nil {
		if _, err := m.runner.Run(ctx, execseam.Spec{Name: "ifconfig", Args: []string{"lo", "create", "name", m.loCloneName}}); err != nil {
			return contracts.NewError(contracts.ErrNetworkSetup, "failed creating loopback clone "+m.loCloneName, err)
		}
	}
	_, _ = m.runner.Run(ctx, execseam.Spec{Name: "ifconfig", Args: []string{m.loCloneName, "up"}})
	return nil
}

func HostVethName(podUID string) string {
	var clean strings.Builder
	for _, r := range podUID {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			clean.WriteRune(r)
		}
	}
	s := clean.String()
	if len(s) > 8 {
		s = s[:8]
	}
	return "veth_" + s
}

func (m *Manager) AttachPod(ctx context.Context, podUID, jailName string, podIP, gwIP netip.Addr, prefixBits, mtu int) (*contracts.PodNetworkAllocation, error) {
	res, err := m.runner.Run(ctx, execseam.Spec{Name: "ifconfig", Args: []string{"epair", "create"}})
	if err != nil {
		return nil, contracts.NewError(contracts.ErrNetworkSetup, "ifconfig epair create failed", err)
	}
	epairA := strings.TrimSpace(res.Stdout)
	if !strings.HasSuffix(epairA, "a") {
		return nil, contracts.NewError(contracts.ErrNetworkSetup, "unexpected epair name: "+epairA, nil)
	}
	epairB := strings.TrimSuffix(epairA, "a") + "b"
	hostIf := HostVethName(podUID)
	mtuStr := strconv.Itoa(mtu)

	rollback := func() {
		_, _ = m.runner.Run(context.Background(), execseam.Spec{Name: "ifconfig", Args: []string{hostIf, "destroy"}})
		_, _ = m.runner.Run(context.Background(), execseam.Spec{Name: "ifconfig", Args: []string{epairA, "destroy"}})
	}

	steps := [][]string{
		{"ifconfig", epairA, "name", hostIf, "mtu", mtuStr, "up"},
		{"ifconfig", m.bridgeName, "addm", hostIf, "up"},
		{"ifconfig", epairB, "vnet", jailName},
		{"jexec", jailName, "ifconfig", epairB, "name", "eth0"},
		{"jexec", jailName, "ifconfig", "lo0", "inet", "127.0.0.1/8", "up"},
		{"jexec", jailName, "ifconfig", "eth0", "inet", fmt.Sprintf("%s/%d", podIP.String(), prefixBits), "mtu", mtuStr, "up"},
		{"jexec", jailName, "route", "-4", "add", "-net", "0.0.0.0/0", gwIP.String()},
	}
	for _, s := range steps {
		if _, err := m.runner.Run(ctx, execseam.Spec{Name: s[0], Args: s[1:]}); err != nil {
			rollback()
			return nil, contracts.NewError(contracts.ErrNetworkSetup, "VNET step failed: "+strings.Join(s, " "), err)
		}
	}

	return &contracts.PodNetworkAllocation{
		PodUID:     podUID,
		PodIP:      podIP,
		PodPrefix:  netip.PrefixFrom(podIP, prefixBits),
		GatewayIP:  gwIP,
		BridgeName: m.bridgeName,
		HostIfName: hostIf,
		JailIfName: "eth0",
		MTU:        mtu,
	}, nil
}

func (m *Manager) DetachPod(ctx context.Context, hostIfName string) error {
	if hostIfName == "" {
		return nil
	}
	_, _ = m.runner.Run(ctx, execseam.Spec{Name: "ifconfig", Args: []string{hostIfName, "destroy"}})
	return nil
}

func (m *Manager) SyncLoopbackVIPs(ctx context.Context, desired []netip.Addr) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	want := make(map[netip.Addr]struct{}, len(desired))
	for _, ip := range desired {
		if ip.IsValid() && ip.Is4() {
			want[ip] = struct{}{}
			if _, exists := m.activeVIPs[ip]; !exists {
				if _, err := m.runner.Run(ctx, execseam.Spec{
					Name: "ifconfig",
					Args: []string{m.loCloneName, "inet", ip.String() + "/32", "alias"},
				}); err != nil {
					return contracts.NewError(contracts.ErrNetworkSetup, "failed adding VIP alias on "+m.loCloneName, err)
				}
				m.activeVIPs[ip] = struct{}{}
			}
		}
	}
	for ip := range m.activeVIPs {
		if _, keep := want[ip]; !keep {
			_, _ = m.runner.Run(ctx, execseam.Spec{
				Name: "ifconfig",
				Args: []string{m.loCloneName, "inet", ip.String(), "-alias"},
			})
			delete(m.activeVIPs, ip)
		}
	}
	return nil
}
