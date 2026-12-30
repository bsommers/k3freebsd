package dns_test

import (
	"context"
	"net"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/bsommers/k3freebsd/pkg/dns"
	"golang.org/x/net/dns/dnsmessage"
)

func buildQuery(t *testing.T, qname string, qtype dnsmessage.Type) []byte {
	t.Helper()
	msg := dnsmessage.Message{
		Header: dnsmessage.Header{ID: 42, RecursionDesired: true},
		Questions: []dnsmessage.Question{{
			Name:  dnsmessage.MustNewName(qname),
			Type:  qtype,
			Class: dnsmessage.ClassINET,
		}},
	}
	b, err := msg.Pack()
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func unpackResp(t *testing.T, b []byte) dnsmessage.Message {
	t.Helper()
	var resp dnsmessage.Message
	if err := resp.Unpack(b); err != nil {
		t.Fatalf("unpack DNS response: %v", err)
	}
	return resp
}

func TestResolverClusterIPAndNXDOMAIN(t *testing.T) {
	r := dns.NewResolver("cluster.local", "")
	r.UpdateRecords([]dns.ServiceRecord{{
		Name:      "kubernetes",
		Namespace: "default",
		ClusterIP: netip.MustParseAddr("10.43.0.1"),
		Ports:     map[string]uint16{"https": 443},
	}})

	respBytes, err := r.ServePacket(buildQuery(t, "kubernetes.default.svc.cluster.local.", dnsmessage.TypeA))
	if err != nil {
		t.Fatal(err)
	}
	resp := unpackResp(t, respBytes)
	if resp.Header.RCode != dnsmessage.RCodeSuccess || len(resp.Answers) != 1 {
		t.Fatalf("unexpected DNS response: %+v", resp)
	}
	aRec := resp.Answers[0].Body.(*dnsmessage.AResource)
	if netip.AddrFrom4(aRec.A).String() != "10.43.0.1" {
		t.Fatalf("got IP %v, want 10.43.0.1", aRec.A)
	}

	// Dual-stack AAAA query on IPv4 service -> NODATA (RCodeSuccess, 0 answers), NOT NXDOMAIN
	aaaaBytes, err := r.ServePacket(buildQuery(t, "kubernetes.default.svc.cluster.local.", dnsmessage.TypeAAAA))
	if err != nil {
		t.Fatal(err)
	}
	aaaaResp := unpackResp(t, aaaaBytes)
	if aaaaResp.Header.RCode != dnsmessage.RCodeSuccess || len(aaaaResp.Answers) != 0 {
		t.Fatalf("expected NODATA for AAAA on existing IPv4 svc, got %+v", aaaaResp)
	}

	// Unknown cluster domain -> NXDOMAIN
	nxBytes, err := r.ServePacket(buildQuery(t, "missing.default.svc.cluster.local.", dnsmessage.TypeA))
	if err != nil {
		t.Fatal(err)
	}
	nxResp := unpackResp(t, nxBytes)
	if nxResp.Header.RCode != dnsmessage.RCodeNameError {
		t.Fatalf("got RCode %v, want NXDOMAIN", nxResp.Header.RCode)
	}
}

func TestResolverHeadlessSRVPTRAndNdotsBoundaries(t *testing.T) {
	r := dns.NewResolver("cluster.local", "")
	r.UpdateRecords([]dns.ServiceRecord{
		{
			Name:      "kubernetes",
			Namespace: "default",
			ClusterIP: netip.MustParseAddr("10.43.0.1"),
			Ports:     map[string]uint16{"https": 443},
		},
		{
			Name:      "db",
			Namespace: "prod",
			HeadlessEndpoints: []netip.Addr{
				netip.MustParseAddr("10.42.0.11"),
				netip.MustParseAddr("10.42.0.12"),
			},
			Ports: map[string]uint16{"pg": 5432},
		},
	})

	// 1. Headless multi-A
	b, err := r.ServePacket(buildQuery(t, "db.prod.svc.cluster.local.", dnsmessage.TypeA))
	if err != nil {
		t.Fatal(err)
	}
	resp := unpackResp(t, b)
	if len(resp.Answers) != 2 {
		t.Fatalf("expected 2 headless A records, got %d", len(resp.Answers))
	}

	// 2. Wildcard and dashed-pod headless subdomain
	wb, err := r.ServePacket(buildQuery(t, "*.db.prod.svc.cluster.local.", dnsmessage.TypeA))
	if err != nil || len(unpackResp(t, wb).Answers) != 2 {
		t.Fatalf("wildcard headless query failed: err=%v", err)
	}
	pb, err := r.ServePacket(buildQuery(t, "10-42-0-12.db.prod.svc.cluster.local.", dnsmessage.TypeA))
	if err != nil {
		t.Fatal(err)
	}
	presp := unpackResp(t, pb)
	if len(presp.Answers) != 1 || netip.AddrFrom4(presp.Answers[0].Body.(*dnsmessage.AResource).A).String() != "10.42.0.12" {
		t.Fatalf("unexpected dashed headless response: %+v", presp)
	}

	// 3. Pod zone <ip-dashed>.<ns>.pod.cluster.local.
	podB, err := r.ServePacket(buildQuery(t, "10-42-0-99.default.pod.cluster.local.", dnsmessage.TypeA))
	if err != nil {
		t.Fatal(err)
	}
	podResp := unpackResp(t, podB)
	if len(podResp.Answers) != 1 || netip.AddrFrom4(podResp.Answers[0].Body.(*dnsmessage.AResource).A).String() != "10.42.0.99" {
		t.Fatalf("unexpected pod zone response: %+v", podResp)
	}

	// 4. SRV record (_https._tcp.kubernetes.default.svc.cluster.local. & headless _pg._tcp.db.prod.svc.cluster.local.)
	srvB, err := r.ServePacket(buildQuery(t, "_https._tcp.kubernetes.default.svc.cluster.local.", dnsmessage.TypeSRV))
	if err != nil {
		t.Fatal(err)
	}
	srvResp := unpackResp(t, srvB)
	if len(srvResp.Answers) != 1 {
		t.Fatalf("expected 1 SRV record, got %+v", srvResp)
	}
	srv := srvResp.Answers[0].Body.(*dnsmessage.SRVResource)
	if srv.Port != 443 || srv.Target.String() != "kubernetes.default.svc.cluster.local." {
		t.Fatalf("unexpected SRV body: %+v", srv)
	}

	hSrvB, err := r.ServePacket(buildQuery(t, "_pg._tcp.db.prod.svc.cluster.local.", dnsmessage.TypeSRV))
	if err != nil || len(unpackResp(t, hSrvB).Answers) != 2 {
		t.Fatalf("expected 2 headless SRV answers, err=%v", err)
	}

	// 5. PTR reverse lookup (1.0.43.10.in-addr.arpa.)
	ptrB, err := r.ServePacket(buildQuery(t, "1.0.43.10.in-addr.arpa.", dnsmessage.TypePTR))
	if err != nil {
		t.Fatal(err)
	}
	ptrResp := unpackResp(t, ptrB)
	if len(ptrResp.Answers) != 1 || ptrResp.Answers[0].Body.(*dnsmessage.PTRResource).PTR.String() != "kubernetes.default.svc.cluster.local." {
		t.Fatalf("unexpected PTR response: %+v", ptrResp)
	}

	// 6. ndots:5 search-path queries inside cluster.local must fast-fail with authoritative NXDOMAIN
	for _, ndotsName := range []string{
		"api.github.com.default.svc.cluster.local.",
		"api.github.com.svc.cluster.local.",
		"api.github.com.cluster.local.",
		"cluster.local.",
	} {
		nb, err := r.ServePacket(buildQuery(t, ndotsName, dnsmessage.TypeA))
		if err != nil {
			t.Fatal(err)
		}
		nr := unpackResp(t, nb)
		if nr.Header.RCode != dnsmessage.RCodeNameError || !nr.Header.Authoritative {
			t.Fatalf("ndots query %s got RCode=%v Auth=%v, want authoritative NXDOMAIN", ndotsName, nr.Header.RCode, nr.Header.Authoritative)
		}
	}
}

func TestResolverUpstreamForwarderUDPServerAndMalformedPackets(t *testing.T) {
	// Malformed wire packet & zero-question packet
	rNoUp := dns.NewResolver("", "")
	if _, err := rNoUp.ServePacket([]byte{0x01, 0x02}); err == nil {
		t.Fatal("expected error unpacking truncated DNS packet")
	}
	emptyMsg, _ := (&dnsmessage.Message{Header: dnsmessage.Header{ID: 7}}).Pack()
	fmtErrBytes, err := rNoUp.ServePacket(emptyMsg)
	if err != nil || unpackResp(t, fmtErrBytes).Header.RCode != dnsmessage.RCodeFormatError {
		t.Fatalf("expected FormatError on 0-question packet, err=%v", err)
	}
	// External query with no upstream -> SERVFAIL
	sfBytes, err := rNoUp.ServePacket(buildQuery(t, "example.org.", dnsmessage.TypeA))
	if err != nil || unpackResp(t, sfBytes).Header.RCode != dnsmessage.RCodeServerFailure {
		t.Fatalf("expected ServerFailure without upstream, err=%v", err)
	}

	// Spin up mock upstream UDP DNS server
	upPC, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer upPC.Close()
	go func() {
		buf := make([]byte, 2048)
		for {
			n, addr, err := upPC.ReadFrom(buf)
			if err != nil {
				return
			}
			var q dnsmessage.Message
			if err := q.Unpack(buf[:n]); err != nil || len(q.Questions) == 0 {
				continue
			}
			resp := dnsmessage.Message{
				Header:    dnsmessage.Header{ID: q.Header.ID, Response: true, RCode: dnsmessage.RCodeSuccess},
				Questions: q.Questions,
				Answers: []dnsmessage.Resource{{
					Header: dnsmessage.ResourceHeader{Name: q.Questions[0].Name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET, TTL: 60},
					Body:   &dnsmessage.AResource{A: [4]byte{93, 184, 216, 34}},
				}},
			}
			if rb, err := resp.Pack(); err == nil {
				_, _ = upPC.WriteTo(rb, addr)
			}
		}
	}()

	// Run Resolver over real UDP PacketConn and exercise concurrent reads + record updates
	r := dns.NewResolver("cluster.local", upPC.LocalAddr().String())
	srvPC, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- r.ServePacketConn(ctx, srvPC)
	}()

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			r.UpdateRecords([]dns.ServiceRecord{{
				Name:      "api",
				Namespace: "default",
				ClusterIP: netip.MustParseAddr("10.43.0.20"),
			}})
			conn, err := net.DialTimeout("udp", srvPC.LocalAddr().String(), time.Second)
			if err != nil {
				t.Errorf("udp dial: %v", err)
				return
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
			qname := "example.org."
			if idx%2 == 0 {
				qname = "api.default.svc.cluster.local."
			}
			if _, err := conn.Write(buildQuery(t, qname, dnsmessage.TypeA)); err != nil {
				t.Errorf("udp write: %v", err)
				return
			}
			buf := make([]byte, 2048)
			n, err := conn.Read(buf)
			if err != nil {
				t.Errorf("udp read: %v", err)
				return
			}
			var msg dnsmessage.Message
			if err := msg.Unpack(buf[:n]); err != nil || len(msg.Answers) != 1 {
				t.Errorf("unexpected UDP DNS reply for %s: err=%v answers=%d", qname, err, len(msg.Answers))
			}
		}(i)
	}
	wg.Wait()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ServePacketConn returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ServePacketConn did not shut down on context cancel")
	}
}
