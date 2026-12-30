package pf

import (
	"fmt"
	"net/netip"
	"sort"
	"strings"

	"github.com/bsommers/k3freebsd/pkg/contracts"
)

const (
	beginTransMarker  = "# BEGIN k3freebsd-translation"
	endTransMarker    = "# END k3freebsd-translation"
	beginFilterMarker = "# BEGIN k3freebsd-filter"
	endFilterMarker   = "# END k3freebsd-filter"
)

func EnsureRootAnchorBlock(existing string) string {
	if strings.Contains(existing, `rdr-anchor "k3freebsd/*"`) && strings.Contains(existing, `anchor "k3freebsd/*"`) {
		return existing
	}
	transBlock := strings.Join([]string{
		beginTransMarker,
		`nat-anchor "k3freebsd/*"`,
		`rdr-anchor "k3freebsd/*"`,
		endTransMarker,
	}, "\n")
	filterBlock := strings.Join([]string{
		beginFilterMarker,
		`anchor "k3freebsd/*"`,
		endFilterMarker,
	}, "\n")

	lines := strings.Split(strings.TrimRight(existing, "\n"), "\n")
	insertIdx := len(lines)
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "block ") || strings.HasPrefix(trimmed, "pass ") || strings.HasPrefix(trimmed, "anchor ") {
			insertIdx = i
			break
		}
	}

	var out []string
	if insertIdx < len(lines) {
		out = append(out, lines[:insertIdx]...)
		out = append(out, transBlock)
		out = append(out, lines[insertIdx:]...)
	} else {
		if existing != "" {
			out = append(out, lines...)
		}
		out = append(out, transBlock)
	}
	out = append(out, filterBlock)
	return strings.Join(out, "\n") + "\n"
}

func RenderBaseRules(extIf, bridgeIf, loIf string, nodePodCIDR, clusterPodCIDR, serviceCIDR netip.Prefix) string {
	return RenderBaseRulesWithNodeIP(extIf, bridgeIf, loIf, netip.Addr{}, nodePodCIDR, clusterPodCIDR, serviceCIDR)
}

func RenderBaseRulesWithNodeIP(extIf, bridgeIf, loIf string, nodeIP netip.Addr, nodePodCIDR, clusterPodCIDR, serviceCIDR netip.Prefix) string {
	var b strings.Builder
	// Translation rules first (FreeBSD pf section order)
	// 1. Hairpin NAT: Pod -> ClusterIP -> Pod on same bridge
	fmt.Fprintf(&b, "nat on %s inet from %s to %s -> (%s)\n", bridgeIf, nodePodCIDR.String(), nodePodCIDR.String(), bridgeIf)
	// 2. External pod egress masquerade (skip internal cluster traffic via no-nat rules first)
	if extIf != "" {
		fmt.Fprintf(&b, "no nat on %s inet from %s to %s\n", extIf, nodePodCIDR.String(), clusterPodCIDR.String())
		fmt.Fprintf(&b, "no nat on %s inet from %s to %s\n", extIf, nodePodCIDR.String(), serviceCIDR.String())
		fmt.Fprintf(&b, "nat on %s inet from %s to any -> (%s)\n", extIf, nodePodCIDR.String(), extIf)
	}
	// Filter rules second: keep lo0/k3lo0/bridge egress stateless so Host->ClusterIP/NodePort
	// replies route-to lo0 and un-RDR cleanly via the PF_IN rdr state on lo0.
	fmt.Fprintf(&b, "pass quick on lo0 inet all no state\n")
	fmt.Fprintf(&b, "pass quick on %s inet all no state\n", loIf)
	replyTargets := "(" + loIf + ")"
	if nodeIP.IsValid() && nodeIP.Is4() {
		replyTargets = "{ (" + loIf + "), " + nodeIP.String() + " }"
	}
	fmt.Fprintf(&b, "pass in quick on %s route-to (lo0 127.0.0.1) inet proto tcp from %s to %s flags A/A no state\n",
		bridgeIf, nodePodCIDR.String(), replyTargets)
	fmt.Fprintf(&b, "pass out quick on %s inet all no state\n", bridgeIf)
	fmt.Fprintf(&b, "pass on %s inet all no state\n", bridgeIf)
	return b.String()
}

func RenderServiceRules(rules []contracts.ServicePortRule, nodeIP netip.Addr) string {
	sorted := append([]contracts.ServicePortRule(nil), rules...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Name < sorted[j].Name })

	var rdrLines []string
	var passLines []string

	for _, r := range sorted {
		if len(r.Endpoints) == 0 {
			continue
		}
		proto := strings.ToLower(r.Protocol)
		if proto != "udp" {
			proto = "tcp"
		}
		eps := make([]string, 0, len(r.Endpoints))
		for _, ep := range r.Endpoints {
			if ep.IsValid() && ep.Is4() {
				eps = append(eps, ep.String())
			}
		}
		if len(eps) == 0 {
			continue
		}
		pool := "{ " + strings.Join(eps, ", ") + " }"
		opts := "round-robin"
		if r.Sticky {
			opts += " sticky-address"
		}
		if r.ClusterIP.IsValid() && r.ClusterIP.Is4() {
			rdrLines = append(rdrLines, fmt.Sprintf("rdr inet proto %s from any to %s port %d -> %s port %d %s",
				proto, r.ClusterIP.String(), r.Port, pool, r.TargetPort, opts))
		}
		if r.NodePort > 0 && nodeIP.IsValid() && nodeIP.Is4() {
			rdrLines = append(rdrLines, fmt.Sprintf("rdr inet proto %s from any to %s port %d -> %s port %d %s",
				proto, nodeIP.String(), r.NodePort, pool, r.TargetPort, opts))
		}
		for _, ep := range eps {
			passLines = append(passLines, fmt.Sprintf("pass in inet proto %s from any to %s port %d keep state",
				proto, ep, r.TargetPort))
		}
	}

	var b strings.Builder
	for _, l := range rdrLines {
		b.WriteString(l + "\n")
	}
	for _, l := range passLines {
		b.WriteString(l + "\n")
	}
	return b.String()
}
