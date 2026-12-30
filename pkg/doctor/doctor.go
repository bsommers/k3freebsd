package doctor

import (
	"context"
	"strings"

	"github.com/bsommers/k3freebsd/pkg/contracts"
	"github.com/bsommers/k3freebsd/pkg/execseam"
)

func RunChecks(ctx context.Context, runner execseam.Runner) []contracts.CheckResult {
	var out []contracts.CheckResult

	racctRes, err := runner.Run(ctx, execseam.Spec{Name: "sysctl", Args: []string{"-n", "kern.racct.enable"}})
	racctDetail := strings.TrimSpace(racctRes.Stdout)
	if err != nil && racctDetail == "" {
		racctDetail = strings.TrimSpace(racctRes.Stderr)
		if racctDetail == "" {
			racctDetail = err.Error()
		}
	}
	racctOK := err == nil && racctDetail == "1"
	out = append(out, contracts.CheckResult{
		Name:        "kern.racct.enable",
		Passed:      racctOK,
		Detail:      racctDetail,
		Remediation: `Add kern.racct.enable="1" to /boot/loader.conf and reboot`,
	})

	ociRes, err := runner.Run(ctx, execseam.Spec{Name: "ocijail", Args: []string{"--version"}})
	ociDetail := strings.TrimSpace(ociRes.Stdout)
	if err != nil && ociDetail == "" {
		ociDetail = "ocijail binary not found"
	}
	out = append(out, contracts.CheckResult{
		Name:        "ocijail",
		Passed:      err == nil,
		Detail:      ociDetail,
		Remediation: "pkg install -y ocijail",
	})

	pfRes, err := runner.Run(ctx, execseam.Spec{Name: "pfctl", Args: []string{"-si"}})
	pfOK := err == nil && strings.Contains(pfRes.Stdout, "Status: Enabled")
	pfDetail := "pf packet filter enabled"
	if !pfOK {
		pfDetail = "pf packet filter disabled or unavailable"
	}
	out = append(out, contracts.CheckResult{
		Name:        "pf",
		Passed:      pfOK,
		Detail:      pfDetail,
		Remediation: "service pf onestart && sysrc pf_enable=YES",
	})
	return out
}

func AllPassed(results []contracts.CheckResult) bool {
	if len(results) == 0 {
		return false
	}
	for _, r := range results {
		if !r.Passed {
			return false
		}
	}
	return true
}
