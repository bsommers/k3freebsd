package dns

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

type ServiceRecord struct {
	Name              string
	Namespace         string
	ClusterIP         netip.Addr
	HeadlessEndpoints []netip.Addr
	Ports             map[string]uint16
}

type Resolver struct {
	mu            sync.RWMutex
	domainRoot    string // ".cluster.local."
	clusterSuffix string // ".svc.cluster.local."
	podSuffix     string // ".pod.cluster.local."
	upstream      string
	byFQDN        map[string]ServiceRecord
	ptrByArpa     map[string]string
}

func NewResolver(clusterDomain, upstream string) *Resolver {
	d := strings.ToLower(strings.Trim(clusterDomain, "."))
	if d == "" {
		d = "cluster.local"
	}
	return &Resolver{
		domainRoot:    "." + d + ".",
		clusterSuffix: ".svc." + d + ".",
		podSuffix:     ".pod." + d + ".",
		upstream:      upstream,
		byFQDN:        make(map[string]ServiceRecord),
		ptrByArpa:     make(map[string]string),
	}
}

func (r *Resolver) UpdateRecords(recs []ServiceRecord) {
	m := make(map[string]ServiceRecord, len(recs))
	ptrs := make(map[string]string, len(recs)*2)
	for _, rec := range recs {
		fqdn := strings.ToLower(rec.Name+"."+rec.Namespace) + r.clusterSuffix
		m[fqdn] = rec
		if rec.ClusterIP.IsValid() {
			if arpa := reverseArpa(rec.ClusterIP); arpa != "" {
				ptrs[arpa] = fqdn
			}
		} else {
			for _, ep := range rec.HeadlessEndpoints {
				if ep.Is4() {
					if arpa := reverseArpa(ep); arpa != "" {
						ptrs[arpa] = dashedIPv4(ep) + "." + fqdn
					}
				}
			}
		}
	}
	r.mu.Lock()
	r.byFQDN = m
	r.ptrByArpa = ptrs
	r.mu.Unlock()
}

func (r *Resolver) ServePacket(pkt []byte) ([]byte, error) {
	var req dnsmessage.Message
	if err := req.Unpack(pkt); err != nil {
		return nil, err
	}
	if len(req.Questions) == 0 {
		return packRCode(req, dnsmessage.RCodeFormatError, false)
	}
	q := req.Questions[0]
	qname := strings.ToLower(q.Name.String())

	// Authoritative PTR lookup for known ClusterIP and Headless pod IPs
	if q.Type == dnsmessage.TypePTR && strings.HasSuffix(qname, ".in-addr.arpa.") {
		r.mu.RLock()
		target, ok := r.ptrByArpa[qname]
		r.mu.RUnlock()
		if ok {
			targetName, err := dnsmessage.NewName(target)
			if err != nil {
				return packRCode(req, dnsmessage.RCodeServerFailure, true)
			}
			resp := newAuthResponse(req)
			resp.Answers = append(resp.Answers, dnsmessage.Resource{
				Header: dnsmessage.ResourceHeader{Name: q.Name, Type: dnsmessage.TypePTR, Class: dnsmessage.ClassINET, TTL: 5},
				Body:   &dnsmessage.PTRResource{PTR: targetName},
			})
			return resp.Pack()
		}
		if r.upstream == "" {
			return packRCode(req, dnsmessage.RCodeNameError, true)
		}
	}

	if strings.HasSuffix(qname, r.clusterSuffix) {
		return r.serveServiceZone(req, q, qname)
	}
	if strings.HasSuffix(qname, r.podSuffix) {
		return r.servePodZone(req, q, qname)
	}
	bareRoot := strings.TrimPrefix(r.domainRoot, ".")
	if qname == bareRoot || strings.HasSuffix(qname, r.domainRoot) {
		return packRCode(req, dnsmessage.RCodeNameError, true)
	}

	if r.upstream != "" {
		conn, err := net.DialTimeout("udp", r.upstream, 2*time.Second)
		if err == nil {
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
			if _, err := conn.Write(pkt); err == nil {
				buf := make([]byte, 4096)
				if n, err := conn.Read(buf); err == nil {
					return buf[:n], nil
				}
			}
		}
	}
	return packRCode(req, dnsmessage.RCodeServerFailure, false)
}

func (r *Resolver) serveServiceZone(req dnsmessage.Message, q dnsmessage.Question, qname string) ([]byte, error) {
	prefix := strings.TrimSuffix(qname, r.clusterSuffix)
	if prefix == "" {
		return packRCode(req, dnsmessage.RCodeNameError, true)
	}
	parts := strings.Split(prefix, ".")

	switch len(parts) {
	case 2:
		// <svc>.<ns>.svc.<domain>.
		r.mu.RLock()
		rec, ok := r.byFQDN[qname]
		r.mu.RUnlock()
		if !ok {
			return packRCode(req, dnsmessage.RCodeNameError, true)
		}
		resp := newAuthResponse(req)
		switch q.Type {
		case dnsmessage.TypeA:
			for _, ip := range serviceAddrs(rec, false) {
				resp.Answers = append(resp.Answers, dnsmessage.Resource{
					Header: dnsmessage.ResourceHeader{Name: q.Name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET, TTL: 5},
					Body:   &dnsmessage.AResource{A: ip.As4()},
				})
			}
		case dnsmessage.TypeAAAA:
			for _, ip := range serviceAddrs(rec, true) {
				resp.Answers = append(resp.Answers, dnsmessage.Resource{
					Header: dnsmessage.ResourceHeader{Name: q.Name, Type: dnsmessage.TypeAAAA, Class: dnsmessage.ClassINET, TTL: 5},
					Body:   &dnsmessage.AAAAResource{AAAA: ip.As16()},
				})
			}
		case dnsmessage.TypeSRV:
			names := make([]string, 0, len(rec.Ports))
			for k := range rec.Ports {
				names = append(names, k)
			}
			sort.Strings(names)
			for _, k := range names {
				appendSRVRecords(&resp, q.Name, qname, rec, rec.Ports[k])
			}
		}
		return resp.Pack()

	case 3:
		// <pod-or-wildcard>.<svc>.<ns>.svc.<domain>.
		sub := parts[0]
		svcFQDN := parts[1] + "." + parts[2] + r.clusterSuffix
		r.mu.RLock()
		rec, ok := r.byFQDN[svcFQDN]
		r.mu.RUnlock()
		if !ok || rec.ClusterIP.IsValid() {
			return packRCode(req, dnsmessage.RCodeNameError, true)
		}
		var matched []netip.Addr
		if sub == "*" {
			matched = rec.HeadlessEndpoints
		} else if ip, ok := parseDashedIPv4(sub); ok && containsAddr(rec.HeadlessEndpoints, ip) {
			matched = []netip.Addr{ip}
		} else {
			return packRCode(req, dnsmessage.RCodeNameError, true)
		}
		resp := newAuthResponse(req)
		if q.Type == dnsmessage.TypeA {
			for _, ip := range matched {
				if ip.Is4() {
					resp.Answers = append(resp.Answers, dnsmessage.Resource{
						Header: dnsmessage.ResourceHeader{Name: q.Name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET, TTL: 5},
						Body:   &dnsmessage.AResource{A: ip.As4()},
					})
				}
			}
		} else if q.Type == dnsmessage.TypeAAAA {
			for _, ip := range matched {
				if ip.Is6() {
					resp.Answers = append(resp.Answers, dnsmessage.Resource{
						Header: dnsmessage.ResourceHeader{Name: q.Name, Type: dnsmessage.TypeAAAA, Class: dnsmessage.ClassINET, TTL: 5},
						Body:   &dnsmessage.AAAAResource{AAAA: ip.As16()},
					})
				}
			}
		}
		return resp.Pack()

	case 4:
		// _<port>._<proto>.<svc>.<ns>.svc.<domain>.
		if !strings.HasPrefix(parts[0], "_") || !strings.HasPrefix(parts[1], "_") {
			return packRCode(req, dnsmessage.RCodeNameError, true)
		}
		portLabel := strings.TrimPrefix(parts[0], "_")
		protoLabel := strings.TrimPrefix(parts[1], "_")
		svcFQDN := parts[2] + "." + parts[3] + r.clusterSuffix
		r.mu.RLock()
		rec, ok := r.byFQDN[svcFQDN]
		r.mu.RUnlock()
		if !ok {
			return packRCode(req, dnsmessage.RCodeNameError, true)
		}
		portNum, found := lookupPort(rec.Ports, portLabel, protoLabel)
		if !found {
			return packRCode(req, dnsmessage.RCodeNameError, true)
		}
		resp := newAuthResponse(req)
		if q.Type == dnsmessage.TypeSRV {
			appendSRVRecords(&resp, q.Name, svcFQDN, rec, portNum)
		}
		return resp.Pack()

	default:
		return packRCode(req, dnsmessage.RCodeNameError, true)
	}
}

func (r *Resolver) servePodZone(req dnsmessage.Message, q dnsmessage.Question, qname string) ([]byte, error) {
	prefix := strings.TrimSuffix(qname, r.podSuffix)
	parts := strings.Split(prefix, ".")
	if len(parts) != 2 || parts[1] == "" {
		return packRCode(req, dnsmessage.RCodeNameError, true)
	}
	ip, ok := parseDashedIPv4(parts[0])
	if !ok {
		return packRCode(req, dnsmessage.RCodeNameError, true)
	}
	resp := newAuthResponse(req)
	if q.Type == dnsmessage.TypeA {
		resp.Answers = append(resp.Answers, dnsmessage.Resource{
			Header: dnsmessage.ResourceHeader{Name: q.Name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET, TTL: 5},
			Body:   &dnsmessage.AResource{A: ip.As4()},
		})
	}
	return resp.Pack()
}

func (r *Resolver) ListenAndServe(ctx context.Context, listenAddr string) error {
	pc, err := net.ListenPacket("udp", listenAddr)
	if err != nil {
		return err
	}
	return r.ServePacketConn(ctx, pc)
}

func (r *Resolver) ServePacketConn(ctx context.Context, pc net.PacketConn) error {
	go func() {
		<-ctx.Done()
		_ = pc.Close()
	}()
	buf := make([]byte, 4096)
	for {
		n, addr, err := pc.ReadFrom(buf)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			continue
		}
		qcopy := append([]byte(nil), buf[:n]...)
		go func(a net.Addr, b []byte) {
			if resp, err := r.ServePacket(b); err == nil {
				_, _ = pc.WriteTo(resp, a)
			}
		}(addr, qcopy)
	}
}

func newAuthResponse(req dnsmessage.Message) dnsmessage.Message {
	return dnsmessage.Message{
		Header: dnsmessage.Header{
			ID:                 req.Header.ID,
			Response:           true,
			Authoritative:      true,
			RecursionDesired:   req.Header.RecursionDesired,
			RecursionAvailable: true,
			RCode:              dnsmessage.RCodeSuccess,
		},
		Questions: req.Questions,
	}
}

func packRCode(req dnsmessage.Message, code dnsmessage.RCode, authoritative bool) ([]byte, error) {
	resp := dnsmessage.Message{
		Header: dnsmessage.Header{
			ID:                 req.Header.ID,
			Response:           true,
			Authoritative:      authoritative,
			RecursionDesired:   req.Header.RecursionDesired,
			RecursionAvailable: true,
			RCode:              code,
		},
		Questions: req.Questions,
	}
	return resp.Pack()
}

func serviceAddrs(rec ServiceRecord, wantV6 bool) []netip.Addr {
	candidates := rec.HeadlessEndpoints
	if rec.ClusterIP.IsValid() {
		candidates = []netip.Addr{rec.ClusterIP}
	}
	var out []netip.Addr
	for _, ip := range candidates {
		if wantV6 && ip.Is6() {
			out = append(out, ip)
		} else if !wantV6 && ip.Is4() {
			out = append(out, ip)
		}
	}
	return out
}

func lookupPort(ports map[string]uint16, portName, proto string) (uint16, bool) {
	for k, v := range ports {
		kl := strings.ToLower(k)
		if kl == portName || kl == proto+"/"+portName {
			return v, true
		}
	}
	return 0, false
}

func appendSRVRecords(resp *dnsmessage.Message, qname dnsmessage.Name, svcFQDN string, rec ServiceRecord, port uint16) {
	if rec.ClusterIP.IsValid() {
		if target, err := dnsmessage.NewName(svcFQDN); err == nil {
			resp.Answers = append(resp.Answers, dnsmessage.Resource{
				Header: dnsmessage.ResourceHeader{Name: qname, Type: dnsmessage.TypeSRV, Class: dnsmessage.ClassINET, TTL: 5},
				Body:   &dnsmessage.SRVResource{Priority: 0, Weight: 100, Port: port, Target: target},
			})
		}
		return
	}
	n := len(rec.HeadlessEndpoints)
	weight := uint16(100)
	if n > 0 {
		weight = uint16(100 / n)
	}
	for _, ep := range rec.HeadlessEndpoints {
		if ep.Is4() {
			if target, err := dnsmessage.NewName(dashedIPv4(ep) + "." + svcFQDN); err == nil {
				resp.Answers = append(resp.Answers, dnsmessage.Resource{
					Header: dnsmessage.ResourceHeader{Name: qname, Type: dnsmessage.TypeSRV, Class: dnsmessage.ClassINET, TTL: 5},
					Body:   &dnsmessage.SRVResource{Priority: 0, Weight: weight, Port: port, Target: target},
				})
			}
		}
	}
}

func reverseArpa(ip netip.Addr) string {
	if !ip.Is4() {
		return ""
	}
	b := ip.As4()
	return fmt.Sprintf("%d.%d.%d.%d.in-addr.arpa.", b[3], b[2], b[1], b[0])
}

func dashedIPv4(ip netip.Addr) string {
	b := ip.As4()
	return fmt.Sprintf("%d-%d-%d-%d", b[0], b[1], b[2], b[3])
}

func parseDashedIPv4(s string) (netip.Addr, bool) {
	parts := strings.Split(s, "-")
	if len(parts) != 4 {
		return netip.Addr{}, false
	}
	var octets [4]byte
	for i, p := range parts {
		v, err := strconv.Atoi(p)
		if err != nil || v < 0 || v > 255 {
			return netip.Addr{}, false
		}
		octets[i] = byte(v)
	}
	return netip.AddrFrom4(octets), true
}

func containsAddr(list []netip.Addr, target netip.Addr) bool {
	for _, ip := range list {
		if ip == target {
			return true
		}
	}
	return false
}
