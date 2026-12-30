package ipam_test

import (
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/bsommers/k3freebsd/pkg/contracts"
	"github.com/bsommers/k3freebsd/pkg/netbsd/ipam"
)

func TestAllocatorSkipsGatewayPersistsAndHandlesExhaustion(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "ipam.json")
	// /29 = .0 (net), .1 (gw), .2..6 (5 usable hosts), .7 (broadcast)
	alloc, err := ipam.NewAllocator(netip.MustParsePrefix("10.42.0.0/29"), statePath)
	if err != nil {
		t.Fatal(err)
	}
	if alloc.Gateway().String() != "10.42.0.1" {
		t.Fatalf("unexpected gateway: %s", alloc.Gateway())
	}
	if alloc.Prefix().String() != "10.42.0.0/29" {
		t.Fatalf("unexpected prefix: %s", alloc.Prefix())
	}

	ip1, gw, err := alloc.Allocate("pod-a")
	if err != nil {
		t.Fatal(err)
	}
	if gw.String() != "10.42.0.1" || ip1.String() != "10.42.0.2" {
		t.Fatalf("got ip=%s gw=%s, want 10.42.0.2 / 10.42.0.1", ip1, gw)
	}
	// Idempotent replay for same podUID
	ip1Replay, _, err := alloc.Allocate("pod-a")
	if err != nil || ip1Replay != ip1 {
		t.Fatalf("idempotent replay failed: %v %v", ip1Replay, err)
	}

	for i := 2; i <= 5; i++ {
		if _, _, err := alloc.Allocate(fmt.Sprintf("pod-%d", i)); err != nil {
			t.Fatalf("slot %d failed: %v", i, err)
		}
	}
	// 6th distinct pod must hit ErrResourceExhausted (not allocate .7 broadcast!)
	if _, _, err := alloc.Allocate("pod-overflow"); !contracts.HasCode(err, contracts.ErrResourceExhausted) {
		t.Fatalf("expected ErrResourceExhausted, got %v", err)
	}

	// Release frees slot and allows reallocation
	if err := alloc.Release("pod-2"); err != nil {
		t.Fatal(err)
	}
	if _, ok := alloc.Lookup("pod-2"); ok {
		t.Fatal("expected pod-2 to be removed after Release")
	}
	// Releasing unknown pod is a no-op
	if err := alloc.Release("pod-never-existed"); err != nil {
		t.Fatal(err)
	}
	reclaimed, _, err := alloc.Allocate("pod-reclaim")
	if err != nil || reclaimed.String() != "10.42.0.3" {
		t.Fatalf("expected reclaimed 10.42.0.3, got %s err=%v", reclaimed, err)
	}

	// Reload from disk preserves leases
	reloaded, err := ipam.NewAllocator(netip.MustParsePrefix("10.42.0.0/29"), statePath)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := reloaded.Lookup("pod-a"); !ok || got != ip1 {
		t.Fatalf("persisted lookup failed: %v %v", got, ok)
	}
	if got, ok := reloaded.Lookup("pod-reclaim"); !ok || got != reclaimed {
		t.Fatalf("persisted reclaimed lookup failed: %v %v", got, ok)
	}
}

func TestAllocatorConcurrentUniqueness(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "ipam-race.json")
	alloc, err := ipam.NewAllocator(netip.MustParsePrefix("10.42.0.0/24"), statePath)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	seen := make(map[netip.Addr]string)
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			uid := fmt.Sprintf("pod-%d", n)
			ip, _, err := alloc.Allocate(uid)
			if err != nil {
				t.Errorf("allocate %s: %v", uid, err)
				return
			}
			mu.Lock()
			if prev, dup := seen[ip]; dup {
				t.Errorf("duplicate IP %s assigned to %s and %s", ip, prev, uid)
			}
			seen[ip] = uid
			mu.Unlock()
		}(i)
	}
	wg.Wait()
}

func TestAllocatorValidationAndCorruptState(t *testing.T) {
	if _, err := ipam.NewAllocator(netip.MustParsePrefix("10.42.0.0/31"), ""); !contracts.HasCode(err, contracts.ErrInvalidSpec) {
		t.Fatalf("expected ErrInvalidSpec for /31, got %v", err)
	}
	if _, err := ipam.NewAllocator(netip.MustParsePrefix("fd00::/64"), ""); !contracts.HasCode(err, contracts.ErrInvalidSpec) {
		t.Fatalf("expected ErrInvalidSpec for IPv6, got %v", err)
	}

	alloc, err := ipam.NewAllocator(netip.MustParsePrefix("10.42.0.0/24"), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := alloc.Allocate(""); !contracts.HasCode(err, contracts.ErrInvalidSpec) {
		t.Fatalf("expected ErrInvalidSpec for empty podUID, got %v", err)
	}

	badJSON := filepath.Join(t.TempDir(), "bad.json")
	if err := os.WriteFile(badJSON, []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ipam.NewAllocator(netip.MustParsePrefix("10.42.0.0/24"), badJSON); !contracts.HasCode(err, contracts.ErrInvalidSpec) {
		t.Fatalf("expected ErrInvalidSpec for corrupt JSON, got %v", err)
	}

	badIP := filepath.Join(t.TempDir(), "badip.json")
	if err := os.WriteFile(badIP, []byte(`{"pod-1":"not-an-ip"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ipam.NewAllocator(netip.MustParsePrefix("10.42.0.0/24"), badIP); !contracts.HasCode(err, contracts.ErrInvalidSpec) {
		t.Fatalf("expected ErrInvalidSpec for invalid IP in JSON, got %v", err)
	}
}
