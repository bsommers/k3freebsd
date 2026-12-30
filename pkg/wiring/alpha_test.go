package wiring_test

import (
	"context"
	"net/netip"
	"testing"

	"github.com/bsommers/k3freebsd/pkg/config"
	"github.com/bsommers/k3freebsd/pkg/contracts"
	"github.com/bsommers/k3freebsd/pkg/dns"
	"github.com/bsommers/k3freebsd/pkg/execseam"
	"github.com/bsommers/k3freebsd/pkg/storage"
	"github.com/bsommers/k3freebsd/pkg/wiring"
	"golang.org/x/net/dns/dnsmessage"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes/fake"
)

type recordingNetBackend struct {
	rules []contracts.ServicePortRule
}

func (r *recordingNetBackend) Preflight(context.Context) error { return nil }
func (r *recordingNetBackend) SetupPodNetwork(context.Context, string, string) (*contracts.PodNetworkAllocation, error) {
	return &contracts.PodNetworkAllocation{}, nil
}
func (r *recordingNetBackend) TeardownPodNetwork(context.Context, string) error { return nil }
func (r *recordingNetBackend) ReconcileServices(_ context.Context, rules []contracts.ServicePortRule) error {
	r.rules = append([]contracts.ServicePortRule(nil), rules...)
	return nil
}

func TestSelectSnapshotterAutoFallsBackToUFSWhenZFSUnavailable(t *testing.T) {
	cfg := config.DefaultServerConfig()
	cfg.DataDir = t.TempDir()
	cfg.StorageDriver = "auto"

	// FakeRunner returns ErrUnexpectedCommand for zpool/zfs, exercising auto UFS fallback
	snap, err := wiring.SelectSnapshotter(context.Background(), cfg, execseam.NewFakeRunner())
	if err != nil {
		t.Fatalf("SelectSnapshotter(auto) failed: %v", err)
	}
	if _, ok := snap.(*storage.UFSSnapshotter); !ok {
		t.Fatalf("expected *storage.UFSSnapshotter fallback, got %T", snap)
	}

	// Explicit zfs driver must surface error rather than silently downgrading
	cfg.StorageDriver = "zfs"
	if _, err := wiring.SelectSnapshotter(context.Background(), cfg, execseam.NewFakeRunner()); err == nil {
		t.Fatal("expected error when StorageDriver=zfs and zfs binary fails")
	}
}

func TestReconcileServicesAndDNSOnceProgramsPFAndResolver(t *testing.T) {
	ready := true
	port8080 := int32(8080)
	portName := "http"

	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default"},
		Spec: corev1.ServiceSpec{
			Type:            corev1.ServiceTypeNodePort,
			ClusterIP:       "10.43.0.55",
			SessionAffinity: corev1.ServiceAffinityClientIP,
			Ports: []corev1.ServicePort{{
				Name:       "http",
				Protocol:   corev1.ProtocolTCP,
				Port:       80,
				TargetPort: intstr.FromInt32(8080),
				NodePort:   30080,
			}},
		},
	}
	slice := &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "web-abc",
			Namespace: "default",
			Labels:    map[string]string{discoveryv1.LabelServiceName: "web"},
		},
		AddressType: discoveryv1.AddressTypeIPv4,
		Ports: []discoveryv1.EndpointPort{{
			Name: &portName,
			Port: &port8080,
		}},
		Endpoints: []discoveryv1.Endpoint{{
			Addresses:  []string{"10.42.0.12", "10.42.0.13"},
			Conditions: discoveryv1.EndpointConditions{Ready: &ready},
		}},
	}

	client := fake.NewSimpleClientset(svc, slice)
	netRec := &recordingNetBackend{}
	res := dns.NewResolver("cluster.local", "")

	if err := wiring.ReconcileServicesAndDNSOnce(context.Background(), client, netRec, res); err != nil {
		t.Fatalf("ReconcileServicesAndDNSOnce failed: %v", err)
	}
	if len(netRec.rules) != 1 {
		t.Fatalf("got %d pf rules, want 1: %+v", len(netRec.rules), netRec.rules)
	}
	rule := netRec.rules[0]
	if rule.ClusterIP != netip.MustParseAddr("10.43.0.55") || rule.Port != 80 || rule.TargetPort != 8080 || rule.NodePort != 30080 || !rule.Sticky || len(rule.Endpoints) != 2 {
		t.Fatalf("unexpected pf rule: %+v", rule)
	}

	// Verify kube-dns resolves web.default.svc.cluster.local -> 10.43.0.55
	var q dnsmessage.Message
	q.Header.ID = 42
	q.Questions = []dnsmessage.Question{{
		Name:  dnsmessage.MustNewName("web.default.svc.cluster.local."),
		Type:  dnsmessage.TypeA,
		Class: dnsmessage.ClassINET,
	}}
	pkt, err := q.Pack()
	if err != nil {
		t.Fatal(err)
	}
	rawResp, err := res.ServePacket(pkt)
	if err != nil {
		t.Fatal(err)
	}
	var parsed dnsmessage.Message
	if err := parsed.Unpack(rawResp); err != nil {
		t.Fatal(err)
	}
	if len(parsed.Answers) != 1 {
		t.Fatalf("expected 1 DNS A answer, got %d", len(parsed.Answers))
	}
	aBody, ok := parsed.Answers[0].Body.(*dnsmessage.AResource)
	if !ok || netip.AddrFrom4(aBody.A) != netip.MustParseAddr("10.43.0.55") {
		t.Fatalf("unexpected DNS A answer: %+v", parsed.Answers[0].Body)
	}
}
