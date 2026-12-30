package ipam

import (
	"encoding/binary"
	"encoding/json"
	"net/netip"
	"os"
	"path/filepath"
	"sync"

	"github.com/bsommers/k3freebsd/pkg/contracts"
)

type Allocator struct {
	mu        sync.Mutex
	prefix    netip.Prefix
	gateway   netip.Addr
	firstHost uint32
	lastHost  uint32
	stateFile string
	byPod     map[string]netip.Addr
	byIP      map[netip.Addr]string
}

func NewAllocator(cidr netip.Prefix, stateFile string) (*Allocator, error) {
	masked := cidr.Masked()
	if !masked.Addr().Is4() || masked.Bits() > 30 {
		return nil, contracts.NewError(contracts.ErrInvalidSpec, "IPv4 prefix <= /30 required", nil)
	}
	b := masked.Addr().As4()
	base := binary.BigEndian.Uint32(b[:])
	hostBits := 32 - masked.Bits()
	bcast := base | ((uint32(1) << hostBits) - 1)

	var gwBytes [4]byte
	binary.BigEndian.PutUint32(gwBytes[:], base+1)

	a := &Allocator{
		prefix:    masked,
		gateway:   netip.AddrFrom4(gwBytes),
		firstHost: base + 2,
		lastHost:  bcast - 1,
		stateFile: stateFile,
		byPod:     make(map[string]netip.Addr),
		byIP:      make(map[netip.Addr]string),
	}
	if err := a.load(); err != nil {
		return nil, err
	}
	return a, nil
}

func (a *Allocator) Gateway() netip.Addr  { return a.gateway }
func (a *Allocator) Prefix() netip.Prefix { return a.prefix }

func (a *Allocator) Allocate(podUID string) (netip.Addr, netip.Addr, error) {
	if podUID == "" {
		return netip.Addr{}, netip.Addr{}, contracts.NewError(contracts.ErrInvalidSpec, "podUID required", nil)
	}
	a.mu.Lock()
	defer a.mu.Unlock()

	if existing, ok := a.byPod[podUID]; ok {
		return existing, a.gateway, nil
	}
	for cur := a.firstHost; cur <= a.lastHost; cur++ {
		var raw [4]byte
		binary.BigEndian.PutUint32(raw[:], cur)
		cand := netip.AddrFrom4(raw)
		if _, taken := a.byIP[cand]; !taken {
			a.byPod[podUID] = cand
			a.byIP[cand] = podUID
			if err := a.saveLocked(); err != nil {
				delete(a.byPod, podUID)
				delete(a.byIP, cand)
				return netip.Addr{}, netip.Addr{}, err
			}
			return cand, a.gateway, nil
		}
	}
	return netip.Addr{}, netip.Addr{}, contracts.NewError(contracts.ErrResourceExhausted, "pod CIDR exhausted", nil)
}

func (a *Allocator) Release(podUID string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	ip, ok := a.byPod[podUID]
	if !ok {
		return nil
	}
	delete(a.byPod, podUID)
	delete(a.byIP, ip)
	return a.saveLocked()
}

func (a *Allocator) Lookup(podUID string) (netip.Addr, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	ip, ok := a.byPod[podUID]
	return ip, ok
}

func (a *Allocator) load() error {
	if a.stateFile == "" {
		return nil
	}
	raw, err := os.ReadFile(a.stateFile)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var disk map[string]string
	if err := json.Unmarshal(raw, &disk); err != nil {
		return contracts.NewError(contracts.ErrInvalidSpec, "corrupt IPAM state file", err)
	}
	for uid, ipStr := range disk {
		ip, err := netip.ParseAddr(ipStr)
		if err != nil {
			return contracts.NewError(contracts.ErrInvalidSpec, "invalid persisted IP", err)
		}
		a.byPod[uid] = ip
		a.byIP[ip] = uid
	}
	return nil
}

func (a *Allocator) saveLocked() error {
	if a.stateFile == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(a.stateFile), 0o750); err != nil {
		return err
	}
	disk := make(map[string]string, len(a.byPod))
	for uid, ip := range a.byPod {
		disk[uid] = ip.String()
	}
	raw, err := json.MarshalIndent(disk, "", "  ")
	if err != nil {
		return err
	}
	tmp := a.stateFile + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, a.stateFile)
}
