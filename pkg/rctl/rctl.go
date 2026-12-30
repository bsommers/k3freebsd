package rctl

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/bsommers/k3freebsd/pkg/contracts"
	"github.com/bsommers/k3freebsd/pkg/execseam"
)

type Manager struct {
	runner execseam.Runner
}

func NewManager(runner execseam.Runner) *Manager {
	return &Manager{runner: runner}
}

func (m *Manager) CheckEnabled(ctx context.Context) error {
	res, err := m.runner.Run(ctx, execseam.Spec{Name: "sysctl", Args: []string{"-n", "kern.racct.enable"}})
	if err != nil || strings.TrimSpace(res.Stdout) != "1" {
		return contracts.NewError(contracts.ErrPrerequisite, `kern.racct.enable must be 1 in /boot/loader.conf`, err)
	}
	return nil
}

func (m *Manager) ApplyLimits(ctx context.Context, jailName string, lim contracts.ResourceLimits) error {
	if jailName == "" || strings.Contains(jailName, ":") {
		return contracts.NewError(contracts.ErrInvalidSpec, "invalid jailName for rctl", nil)
	}
	applied := false
	if lim.MilliCPU > 0 {
		pcpu := lim.MilliCPU / 10
		if pcpu < 1 {
			pcpu = 1
		}
		rule := fmt.Sprintf("jail:%s:pcpu:deny=%d", jailName, pcpu)
		if _, err := m.runner.Run(ctx, execseam.Spec{Name: "rctl", Args: []string{"-a", rule}}); err != nil {
			return contracts.NewError(contracts.ErrSandboxSpawn, "rctl pcpu failed", err)
		}
		applied = true
	}
	if lim.MemoryBytes > 0 {
		rule := fmt.Sprintf("jail:%s:memoryuse:deny=%d", jailName, lim.MemoryBytes)
		if _, err := m.runner.Run(ctx, execseam.Spec{Name: "rctl", Args: []string{"-a", rule}}); err != nil {
			if applied {
				_ = m.RemoveLimits(ctx, jailName)
			}
			return contracts.NewError(contracts.ErrSandboxSpawn, "rctl memoryuse failed", err)
		}
		applied = true
	}
	if lim.MaxProcs > 0 {
		rule := fmt.Sprintf("jail:%s:maxproc:deny=%d", jailName, lim.MaxProcs)
		if _, err := m.runner.Run(ctx, execseam.Spec{Name: "rctl", Args: []string{"-a", rule}}); err != nil {
			if applied {
				_ = m.RemoveLimits(ctx, jailName)
			}
			return contracts.NewError(contracts.ErrSandboxSpawn, "rctl maxproc failed", err)
		}
	}
	return nil
}

func (m *Manager) RemoveLimits(ctx context.Context, jailName string) error {
	if jailName == "" {
		return nil
	}
	_, _ = m.runner.Run(ctx, execseam.Spec{Name: "rctl", Args: []string{"-r", "jail:" + jailName + ":"}})
	return nil
}

func (m *Manager) ReadUsage(ctx context.Context, jailName string) (contracts.ContainerStats, error) {
	if jailName == "" || strings.Contains(jailName, ":") {
		return contracts.ContainerStats{}, contracts.NewError(contracts.ErrInvalidSpec, "invalid jailName for rctl", nil)
	}
	res, err := m.runner.Run(ctx, execseam.Spec{Name: "rctl", Args: []string{"-u", "jail:" + jailName + ":"}})
	if err != nil {
		return contracts.ContainerStats{}, contracts.NewError(contracts.ErrInternal, "rctl -u failed", err)
	}
	var st contracts.ContainerStats
	for _, line := range strings.Split(strings.TrimSpace(res.Stdout), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		n, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			continue
		}
		switch k {
		case "cputime":
			st.UsageCoreNanoSecs = n * 1_000_000_000
		case "pcpu":
			st.UsageNanoCores = n * 10_000_000 // 1% of a core = 10,000,000 nanocores
		case "memoryuse":
			st.WorkingSetBytes = n
			st.RSSBytes = n
		}
	}
	return st, nil
}
