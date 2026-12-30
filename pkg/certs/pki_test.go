package certs_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/csv"
	"encoding/pem"
	"math/big"
	"net/netip"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bsommers/k3freebsd/pkg/certs"
	"github.com/bsommers/k3freebsd/pkg/contracts"
)

func TestEnsurePKICreatesValidChainAndIsIdempotent(t *testing.T) {
	dir := t.TempDir()
	ips := []netip.Addr{
		netip.MustParseAddr("127.0.0.1"),
		netip.MustParseAddr("10.43.0.1"),
		netip.MustParseAddr("192.168.122.50"),
	}
	dns := []string{"freebsd-dev", "kubernetes", "kubernetes.default", "kubernetes.default.svc", "kubernetes.default.svc.cluster.local"}

	b1, err := certs.EnsurePKI(dir, "freebsd-dev", ips, dns)
	if err != nil {
		t.Fatalf("EnsurePKI failed: %v", err)
	}

	caBytes, err := os.ReadFile(b1.ClusterCACert)
	if err != nil {
		t.Fatalf("read CA: %v", err)
	}
	apiserverBytes, err := os.ReadFile(b1.APIServerCert)
	if err != nil {
		t.Fatalf("read apiserver cert: %v", err)
	}

	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caBytes) {
		t.Fatal("failed to parse CA PEM")
	}
	block, _ := pem.Decode(apiserverBytes)
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatalf("parse leaf: %v", err)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{
		Roots:   pool,
		DNSName: "kubernetes.default.svc.cluster.local",
	}); err != nil {
		t.Fatalf("leaf failed DNS verification: %v", err)
	}

	kc, err := os.ReadFile(b1.AdminKubeconfig)
	if err != nil || !strings.Contains(string(kc), "https://127.0.0.1:6444") {
		t.Fatalf("invalid admin kubeconfig: err=%v", err)
	}

	// Second call must preserve existing CA serial number (idempotent).
	b2, err := certs.EnsurePKI(dir, "freebsd-dev", ips, dns)
	if err != nil {
		t.Fatalf("second EnsurePKI: %v", err)
	}
	caBytes2, _ := os.ReadFile(b2.ClusterCACert)
	if string(caBytes) != string(caBytes2) {
		t.Fatal("EnsurePKI overwrote existing CA certificate")
	}
}

func TestEnsurePKIRegeneratesCorruptAndExpiredCertificates(t *testing.T) {
	dir := t.TempDir()
	ips := []netip.Addr{netip.MustParseAddr("127.0.0.1")}
	dns := []string{"localhost", "kubernetes"}

	b1, err := certs.EnsurePKI(dir, "node1", ips, dns)
	if err != nil {
		t.Fatal(err)
	}
	origCA, _ := os.ReadFile(b1.ClusterCACert)

	// 1. Corrupt leaf cert, SA key, and kubeconfig -> auto-regenerated against existing CA
	if err := os.WriteFile(b1.APIServerCert, []byte("corrupt-pem"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(b1.ServiceAccountKey, []byte("corrupt-rsa"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(b1.AdminKubeconfig, []byte("corrupt-kubeconfig"), 0o600); err != nil {
		t.Fatal(err)
	}

	b2, err := certs.EnsurePKI(dir, "node1", ips, dns)
	if err != nil {
		t.Fatalf("EnsurePKI recovery failed: %v", err)
	}
	afterCA, _ := os.ReadFile(b2.ClusterCACert)
	if string(origCA) != string(afterCA) {
		t.Fatal("expected valid CA to remain untouched during leaf recovery")
	}
	verifyLeafAgainstCA(t, b2.APIServerCert, b2.ClusterCACert, "kubernetes")

	// 2. Write an already-expired leaf cert signed by the existing CA -> auto-regenerated
	writeExpiredCert(t, b2.KubeletServingCert, b2.KubeletServingKey, b2.ClusterCACert, b2.ClusterCAKey, false)
	if _, err := certs.EnsurePKI(dir, "node1", ips, dns); err != nil {
		t.Fatalf("EnsurePKI expired leaf recovery failed: %v", err)
	}
	verifyLeafAgainstCA(t, b2.KubeletServingCert, b2.ClusterCACert, "node1")

	// 3. Corrupt the CA itself -> CA regenerated and leaves/kubeconfigs re-signed to match new CA
	if err := os.WriteFile(b2.ClusterCACert, []byte("broken-ca"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := certs.EnsurePKI(dir, "node1", ips, dns); err != nil {
		t.Fatalf("EnsurePKI corrupt CA recovery failed: %v", err)
	}
	newCA, _ := os.ReadFile(b2.ClusterCACert)
	if string(newCA) == string(origCA) {
		t.Fatal("expected corrupt CA to be regenerated")
	}
	verifyLeafAgainstCA(t, b2.APIServerCert, b2.ClusterCACert, "kubernetes")
}

func TestValidateBootstrapTokenAndInvalidInputs(t *testing.T) {
	if _, err := certs.EnsurePKI("", "node1", nil, nil); !contracts.HasCode(err, contracts.ErrInvalidSpec) {
		t.Fatalf("expected ErrInvalidSpec for empty dataDir, got %v", err)
	}
	if _, err := certs.EnsurePKIWithPort(t.TempDir(), "node1", 0, nil, nil); !contracts.HasCode(err, contracts.ErrInvalidSpec) {
		t.Fatalf("expected ErrInvalidSpec for port 0, got %v", err)
	}

	dir := t.TempDir()
	b, err := certs.EnsurePKI(dir, "node1", nil, []string{"localhost"})
	if err != nil {
		t.Fatal(err)
	}

	rawCSV, err := os.ReadFile(b.TokenCSV)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := csv.NewReader(strings.NewReader(string(rawCSV))).ReadAll()
	if err != nil || len(rows) == 0 {
		t.Fatalf("parse tokens.csv: %v", err)
	}
	validToken := rows[0][0]

	user, ok, err := certs.ValidateBootstrapToken(b.TokenCSV, validToken)
	if err != nil || !ok || user != "system:bootstrap" {
		t.Fatalf("expected valid bootstrap token, got user=%q ok=%v err=%v", user, ok, err)
	}

	for _, bad := range []string{"", "   ", "wrong-token", validToken[:len(validToken)-1] + "z"} {
		if _, ok, err := certs.ValidateBootstrapToken(b.TokenCSV, bad); err != nil || ok {
			t.Fatalf("expected token %q rejected (401), got ok=%v err=%v", bad, ok, err)
		}
	}
}

func TestEnsurePKIConcurrentIdempotency(t *testing.T) {
	dir := t.TempDir()
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := certs.EnsurePKI(dir, "freebsd-node", []netip.Addr{netip.MustParseAddr("127.0.0.1")}, []string{"localhost"})
			if err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent EnsurePKI failed: %v", err)
	}
}

func verifyLeafAgainstCA(t *testing.T, leafPath, caPath, dnsName string) {
	t.Helper()
	caBytes, err := os.ReadFile(caPath)
	if err != nil {
		t.Fatal(err)
	}
	leafBytes, err := os.ReadFile(leafPath)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caBytes) {
		t.Fatal("append CA PEM failed")
	}
	lb, _ := pem.Decode(leafBytes)
	if lb == nil {
		t.Fatal("decode leaf PEM failed")
	}
	leaf, err := x509.ParseCertificate(lb.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: pool, DNSName: dnsName}); err != nil {
		t.Fatalf("leaf verify failed: %v", err)
	}
}

func writeExpiredCert(t *testing.T, certPath, keyPath, caCertPath, caKeyPath string, isCA bool) {
	t.Helper()
	caPEM, _ := os.ReadFile(caCertPath)
	caKeyPEM, _ := os.ReadFile(caKeyPath)
	cb, _ := pem.Decode(caPEM)
	kb, _ := pem.Decode(caKeyPEM)
	caCert, err := x509.ParseCertificate(cb.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	caKey, err := x509.ParseECPrivateKey(kb.Bytes)
	if err != nil {
		t.Fatal(err)
	}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(99),
		Subject:               pkix.Name{CommonName: "expired"},
		NotBefore:             time.Now().Add(-48 * time.Hour),
		NotAfter:              time.Now().Add(-24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  isCA,
		DNSNames:              []string{"node1"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	kDER, _ := x509.MarshalECPrivateKey(key)
	_ = os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644)
	_ = os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kDER}), 0o600)
}
