package pf_test

import (
	"net/netip"
	"strings"
	"testing"

	"github.com/bsommers/k3freebsd/pkg/contracts"
	"github.com/bsommers/k3freebsd/pkg/netbsd/pf"
)

func TestEnsureRootAnchorBlockPlacesTranslationBeforeFilterRules(t *testing.T) {
	hostPf := "set skip on lo0\nblock in all\npass out all keep state\n"
	patched := pf.EnsureRootAnchorBlock(hostPf)
	natIdx := strings.Index(patched, `nat-anchor "k3freebsd/*"`)
	blockIdx := strings.Index(patched, "block in all")
	filterAnchorIdx := strings.Index(patched, "\nanchor \"k3freebsd/*\"")
	if natIdx == -1 || natIdx > blockIdx || filterAnchorIdx < blockIdx {
		t.Fatalf("invalid FreeBSD pf.conf ordering:\n%s", patched)
	}
	if !strings.Contains(patched, "set skip on lo0") || !strings.Contains(patched, "pass out all keep state") {
		t.Fatalf("existing pf.conf rules were clobbered:\n%s", patched)
	}
	// Idempotent second call
	if pf.EnsureRootAnchorBlock(patched) != patched {
		t.Fatal("EnsureRootAnchorBlock is not idempotent")
	}
}

func TestEnsureRootAnchorBlockHandlesEmptyPfConf(t *testing.T) {
	patched := pf.EnsureRootAnchorBlock("")
	if !strings.Contains(patched, `nat-anchor "k3freebsd/*"`) ||
		!strings.Contains(patched, `rdr-anchor "k3freebsd/*"`) ||
		!strings.Contains(patched, `anchor "k3freebsd/*"`) {
		t.Fatalf("missing anchors in empty pf.conf output:\n%s", patched)
	}
	if strings.HasPrefix(patched, "\n") {
		t.Fatalf("unexpected leading newline:\n%q", patched)
	}
}

func TestRenderBaseRulesContainsHairpinHostVipAndEgressNat(t *testing.T) {
	rules := pf.RenderBaseRulesWithNodeIP(
		"vtnet0",
		"k3fbsd0",
		"k3lo0",
		netip.MustParseAddr("10.0.2.15"),
		netip.MustParsePrefix("10.42.0.0/24"),
		netip.MustParsePrefix("10.42.0.0/16"),
		netip.MustParsePrefix("10.43.0.0/16"),
	)
	for _, expected := range []string{
		"nat on k3fbsd0 inet from 10.42.0.0/24 to 10.42.0.0/24 -> (k3fbsd0)",
		"no nat on vtnet0 inet from 10.42.0.0/24 to 10.42.0.0/16",
		"no nat on vtnet0 inet from 10.42.0.0/24 to 10.43.0.0/16",
		"nat on vtnet0 inet from 10.42.0.0/24 to any -> (vtnet0)",
		"pass quick on k3lo0 inet all no state",
		"pass in quick on k3fbsd0 route-to (lo0 127.0.0.1) inet proto tcp from 10.42.0.0/24 to { (k3lo0), 10.0.2.15 } flags A/A no state",
		"pass on k3fbsd0 inet all no state",
	} {
		if !strings.Contains(rules, expected) {
			t.Fatalf("missing %q in:\n%s", expected, rules)
		}
	}
	// FreeBSD pf requires all nat/rdr lines before pass lines
	lastNat := strings.LastIndex(rules, "nat on ")
	firstPass := strings.Index(rules, "pass ")
	if lastNat == -1 || firstPass == -1 || lastNat > firstPass {
		t.Fatalf("invalid translation/filter ordering:\n%s", rules)
	}
}

func TestRenderServiceRulesEmitsPureRdrWithoutPassAndSkipsEmptyEndpoints(t *testing.T) {
	rules := pf.RenderServiceRules([]contracts.ServicePortRule{
		{
			Name:       "default/web:http",
			Protocol:   "tcp",
			ClusterIP:  netip.MustParseAddr("10.43.0.25"),
			Port:       80,
			TargetPort: 8080,
			NodePort:   30080,
			Endpoints:  []netip.Addr{netip.MustParseAddr("10.42.0.10"), netip.MustParseAddr("10.42.0.11")},
			Sticky:     true,
		},
		{
			Name:       "default/dns:udp",
			Protocol:   "UDP",
			ClusterIP:  netip.MustParseAddr("10.43.0.10"),
			Port:       53,
			TargetPort: 5353,
			Endpoints:  []netip.Addr{netip.MustParseAddr("10.42.0.12")},
		},
		{
			Name:       "default/empty:http",
			Protocol:   "tcp",
			ClusterIP:  netip.MustParseAddr("10.43.0.99"),
			Port:       80,
			TargetPort: 8080,
			Endpoints:  nil,
		},
	}, netip.MustParseAddr("192.168.122.50"))

	if strings.Contains(rules, "rdr pass") {
		t.Fatalf("must NOT emit 'rdr pass' (breaks NetworkPolicy per ADR-02):\n%s", rules)
	}
	if !strings.Contains(rules, "rdr inet proto tcp from any to 10.43.0.25 port 80 -> { 10.42.0.10, 10.42.0.11 } port 8080 round-robin sticky-address") {
		t.Fatalf("missing ClusterIP rdr:\n%s", rules)
	}
	if !strings.Contains(rules, "rdr inet proto tcp from any to 192.168.122.50 port 30080 -> { 10.42.0.10, 10.42.0.11 } port 8080 round-robin sticky-address") {
		t.Fatalf("missing NodePort rdr:\n%s", rules)
	}
	if !strings.Contains(rules, "rdr inet proto udp from any to 10.43.0.10 port 53 -> { 10.42.0.12 } port 5353 round-robin") {
		t.Fatalf("missing UDP ClusterIP rdr:\n%s", rules)
	}
	if strings.Contains(rules, "10.43.0.99") {
		t.Fatalf("must skip 0-endpoint service:\n%s", rules)
	}
	// All rdr lines must precede pass lines
	lastRdr := strings.LastIndex(rules, "rdr ")
	firstPass := strings.Index(rules, "pass ")
	if lastRdr == -1 || firstPass == -1 || lastRdr > firstPass {
		t.Fatalf("rdr must precede pass:\n%s", rules)
	}
}
