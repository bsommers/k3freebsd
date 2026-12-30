package certs

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/subtle"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/csv"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/bsommers/k3freebsd/pkg/contracts"
)

var pkiMu sync.Mutex

type BundlePaths struct {
	PKIDir               string
	ClusterCACert        string
	ClusterCAKey         string
	RequestHeaderCACert  string
	RequestHeaderCAKey   string
	APIServerCert        string
	APIServerKey         string
	APIServerKubeletCert string
	APIServerKubeletKey  string
	FrontProxyClientCert string
	FrontProxyClientKey  string
	KubeletServingCert   string
	KubeletServingKey    string
	ServiceAccountPub    string
	ServiceAccountKey    string
	AdminKubeconfig      string
	SchedulerKubeconfig  string
	ControllerKubeconfig string
	KubeletKubeconfig    string
	TokenCSV             string
}

func EnsurePKI(dataDir, nodeName string, sanIPs []netip.Addr, sanDNS []string) (*BundlePaths, error) {
	return EnsurePKIWithPort(dataDir, nodeName, 6444, sanIPs, sanDNS)
}

func EnsurePKIWithPort(dataDir, nodeName string, apiServerPort int, sanIPs []netip.Addr, sanDNS []string) (*BundlePaths, error) {
	if strings.TrimSpace(dataDir) == "" || strings.TrimSpace(nodeName) == "" {
		return nil, contracts.NewError(contracts.ErrInvalidSpec, "dataDir and nodeName are required", nil)
	}
	if apiServerPort <= 0 || apiServerPort > 65535 {
		return nil, contracts.NewError(contracts.ErrInvalidSpec, "apiServerPort must be in 1..65535", nil)
	}

	pkiMu.Lock()
	defer pkiMu.Unlock()

	pkiDir := filepath.Join(dataDir, "pki")
	if err := os.MkdirAll(pkiDir, 0o700); err != nil {
		return nil, err
	}
	b := &BundlePaths{
		PKIDir:               pkiDir,
		ClusterCACert:        filepath.Join(pkiDir, "ca.crt"),
		ClusterCAKey:         filepath.Join(pkiDir, "ca.key"),
		RequestHeaderCACert:  filepath.Join(pkiDir, "front-proxy-ca.crt"),
		RequestHeaderCAKey:   filepath.Join(pkiDir, "front-proxy-ca.key"),
		APIServerCert:        filepath.Join(pkiDir, "apiserver.crt"),
		APIServerKey:         filepath.Join(pkiDir, "apiserver.key"),
		APIServerKubeletCert: filepath.Join(pkiDir, "apiserver-kubelet-client.crt"),
		APIServerKubeletKey:  filepath.Join(pkiDir, "apiserver-kubelet-client.key"),
		FrontProxyClientCert: filepath.Join(pkiDir, "front-proxy-client.crt"),
		FrontProxyClientKey:  filepath.Join(pkiDir, "front-proxy-client.key"),
		KubeletServingCert:   filepath.Join(pkiDir, "kubelet-serving.crt"),
		KubeletServingKey:    filepath.Join(pkiDir, "kubelet-serving.key"),
		ServiceAccountPub:    filepath.Join(pkiDir, "sa.pub"),
		ServiceAccountKey:    filepath.Join(pkiDir, "sa.key"),
		AdminKubeconfig:      filepath.Join(dataDir, "k3freebsd.kubeconfig"),
		SchedulerKubeconfig:  filepath.Join(pkiDir, "scheduler.kubeconfig"),
		ControllerKubeconfig: filepath.Join(pkiDir, "controller-manager.kubeconfig"),
		KubeletKubeconfig:    filepath.Join(pkiDir, "kubelet.kubeconfig"),
		TokenCSV:             filepath.Join(pkiDir, "tokens.csv"),
	}

	caCert, caKey, err := ensureCA(b.ClusterCACert, b.ClusterCAKey, "k3freebsd-ca")
	if err != nil {
		return nil, err
	}
	fpCACert, fpCAKey, err := ensureCA(b.RequestHeaderCACert, b.RequestHeaderCAKey, "k3freebsd-front-proxy-ca")
	if err != nil {
		return nil, err
	}
	if err := ensureRSAKeyPair(b.ServiceAccountPub, b.ServiceAccountKey); err != nil {
		return nil, err
	}

	var netIPs []net.IP
	for _, ip := range sanIPs {
		netIPs = append(netIPs, net.IP(ip.AsSlice()))
	}

	if err := ensureLeaf(b.APIServerCert, b.APIServerKey, caCert, caKey, pkix.Name{CommonName: "kube-apiserver"}, netIPs, sanDNS, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}); err != nil {
		return nil, err
	}
	if err := ensureLeaf(b.APIServerKubeletCert, b.APIServerKubeletKey, caCert, caKey, pkix.Name{CommonName: "kube-apiserver-kubelet-client", Organization: []string{"system:masters"}}, nil, nil, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}); err != nil {
		return nil, err
	}
	if err := ensureLeaf(b.FrontProxyClientCert, b.FrontProxyClientKey, fpCACert, fpCAKey, pkix.Name{CommonName: "front-proxy-client"}, nil, nil, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}); err != nil {
		return nil, err
	}
	if err := ensureLeaf(b.KubeletServingCert, b.KubeletServingKey, caCert, caKey, pkix.Name{CommonName: "system:node:" + nodeName, Organization: []string{"system:nodes"}}, netIPs, []string{nodeName, "localhost"}, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}); err != nil {
		return nil, err
	}

	caPEM, err := os.ReadFile(b.ClusterCACert)
	if err != nil {
		return nil, err
	}
	serverURL := fmt.Sprintf("https://127.0.0.1:%d", apiServerPort)
	for _, kc := range []struct {
		path string
		cn   string
		org  string
	}{
		{b.AdminKubeconfig, "admin", "system:masters"},
		{b.SchedulerKubeconfig, "system:kube-scheduler", "system:kube-scheduler"},
		{b.ControllerKubeconfig, "system:kube-controller-manager", "system:kube-controller-manager"},
		{b.KubeletKubeconfig, "system:node:" + nodeName, "system:nodes"},
	} {
		if err := ensureKubeconfig(kc.path, serverURL, caPEM, caCert, caKey, kc.cn, kc.org); err != nil {
			return nil, err
		}
	}

	if err := ensureTokenCSV(b.TokenCSV); err != nil {
		return nil, err
	}
	return b, nil
}

// ValidateBootstrapToken checks a bearer token against a Kubernetes Static Token CSV file.
// It returns (username, true, nil) when valid, ("", false, nil) when invalid/unauthorized,
// or an error if the token CSV file itself cannot be read or parsed.
func ValidateBootstrapToken(tokenCSVPath, bearerToken string) (string, bool, error) {
	if strings.TrimSpace(bearerToken) == "" {
		return "", false, nil
	}
	raw, err := os.ReadFile(tokenCSVPath)
	if err != nil {
		return "", false, err
	}
	r := csv.NewReader(strings.NewReader(string(raw)))
	r.FieldsPerRecord = -1
	records, err := r.ReadAll()
	if err != nil {
		return "", false, contracts.NewError(contracts.ErrInvalidSpec, "malformed token csv", err)
	}
	for _, row := range records {
		if len(row) < 3 {
			continue
		}
		tok := strings.TrimSpace(row[0])
		user := strings.TrimSpace(row[1])
		if tok != "" && user != "" && subtle.ConstantTimeCompare([]byte(tok), []byte(bearerToken)) == 1 {
			return user, true, nil
		}
	}
	return "", false, nil
}

func ensureCA(certPath, keyPath, cn string) (*x509.Certificate, *ecdsa.PrivateKey, error) {
	if cert, key, ok := loadValidECPair(certPath, keyPath, nil); ok && cert.IsCA {
		return cert, key, nil
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	if err != nil {
		return nil, nil, err
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             now.Add(-1 * time.Hour),
		NotAfter:              now.Add(10 * 365 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	if err := writePEMAtomic(certPath, "CERTIFICATE", der, 0o644); err != nil {
		return nil, nil, err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	if err := writePEMAtomic(keyPath, "EC PRIVATE KEY", keyDER, 0o600); err != nil {
		return nil, nil, err
	}
	cert, err := x509.ParseCertificate(der)
	return cert, key, err
}

func ensureLeaf(certPath, keyPath string, ca *x509.Certificate, caKey *ecdsa.PrivateKey, subj pkix.Name, ips []net.IP, dns []string, usages []x509.ExtKeyUsage) error {
	if _, _, ok := loadValidECPair(certPath, keyPath, ca); ok {
		return nil
	}
	cPEM, kPEM, err := generateLeafPEM(ca, caKey, subj, ips, dns, usages)
	if err != nil {
		return err
	}
	if err := writeFileAtomic(certPath, cPEM, 0o644); err != nil {
		return err
	}
	return writeFileAtomic(keyPath, kPEM, 0o600)
}

func generateLeafPEM(ca *x509.Certificate, caKey *ecdsa.PrivateKey, subj pkix.Name, ips []net.IP, dns []string, usages []x509.ExtKeyUsage) ([]byte, []byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	if err != nil {
		return nil, nil, err
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      subj,
		NotBefore:    now.Add(-1 * time.Hour),
		NotAfter:     now.Add(365 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  usages,
		IPAddresses:  ips,
		DNSNames:     dns,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	if err != nil {
		return nil, nil, err
	}
	kDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	cPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	kPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kDER})
	return cPEM, kPEM, nil
}

func loadValidECPair(certPath, keyPath string, ca *x509.Certificate) (*x509.Certificate, *ecdsa.PrivateKey, bool) {
	cPEM, err := os.ReadFile(certPath)
	if err != nil {
		return nil, nil, false
	}
	kPEM, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, nil, false
	}
	return parseAndValidateECPair(cPEM, kPEM, ca)
}

func parseAndValidateECPair(cPEM, kPEM []byte, ca *x509.Certificate) (*x509.Certificate, *ecdsa.PrivateKey, bool) {
	cb, _ := pem.Decode(cPEM)
	kb, _ := pem.Decode(kPEM)
	if cb == nil || kb == nil {
		return nil, nil, false
	}
	cert, err := x509.ParseCertificate(cb.Bytes)
	if err != nil {
		return nil, nil, false
	}
	key, err := x509.ParseECPrivateKey(kb.Bytes)
	if err != nil {
		return nil, nil, false
	}
	pub, ok := cert.PublicKey.(*ecdsa.PublicKey)
	if !ok || !pub.Equal(&key.PublicKey) {
		return nil, nil, false
	}
	now := time.Now()
	if now.Before(cert.NotBefore) || !now.Add(time.Minute).Before(cert.NotAfter) {
		return nil, nil, false
	}
	if ca != nil {
		pool := x509.NewCertPool()
		pool.AddCert(ca)
		if _, err := cert.Verify(x509.VerifyOptions{
			Roots:     pool,
			KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny},
		}); err != nil {
			return nil, nil, false
		}
	}
	return cert, key, true
}

func ensureRSAKeyPair(pubPath, keyPath string) error {
	if validRSAKeyPair(pubPath, keyPath) {
		return nil
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return err
	}
	privDER := x509.MarshalPKCS1PrivateKey(key)
	pubDER, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		return err
	}
	if err := writePEMAtomic(keyPath, "RSA PRIVATE KEY", privDER, 0o600); err != nil {
		return err
	}
	return writePEMAtomic(pubPath, "PUBLIC KEY", pubDER, 0o644)
}

func validRSAKeyPair(pubPath, keyPath string) bool {
	pubPEM, err := os.ReadFile(pubPath)
	if err != nil {
		return false
	}
	keyPEM, err := os.ReadFile(keyPath)
	if err != nil {
		return false
	}
	pb, _ := pem.Decode(pubPEM)
	kb, _ := pem.Decode(keyPEM)
	if pb == nil || kb == nil {
		return false
	}
	priv, err := x509.ParsePKCS1PrivateKey(kb.Bytes)
	if err != nil {
		return false
	}
	pubAny, err := x509.ParsePKIXPublicKey(pb.Bytes)
	if err != nil {
		return false
	}
	pub, ok := pubAny.(*rsa.PublicKey)
	return ok && pub.Equal(&priv.PublicKey)
}

func ensureKubeconfig(path, server string, caPEM []byte, ca *x509.Certificate, caKey *ecdsa.PrivateKey, cn, org string) error {
	if validKubeconfig(path, server, caPEM, ca) {
		return nil
	}
	cPEM, kPEM, err := generateLeafPEM(ca, caKey, pkix.Name{CommonName: cn, Organization: []string{org}}, nil, nil, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth})
	if err != nil {
		return err
	}
	yaml := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: k3freebsd
  cluster:
    server: %s
    certificate-authority-data: %s
contexts:
- name: default
  context:
    cluster: k3freebsd
    user: %s
current-context: default
users:
- name: %s
  user:
    client-certificate-data: %s
    client-key-data: %s
`, server,
		base64.StdEncoding.EncodeToString(caPEM),
		cn, cn,
		base64.StdEncoding.EncodeToString(cPEM),
		base64.StdEncoding.EncodeToString(kPEM))
	return writeFileAtomic(path, []byte(yaml), 0o600)
}

func validKubeconfig(path, server string, caPEM []byte, ca *x509.Certificate) bool {
	raw, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	content := string(raw)
	if !strings.Contains(content, "server: "+server+"\n") {
		return false
	}
	wantCA := base64.StdEncoding.EncodeToString(caPEM)
	if !strings.Contains(content, "certificate-authority-data: "+wantCA+"\n") {
		return false
	}
	cB64 := extractYAMLValue(content, "client-certificate-data:")
	kB64 := extractYAMLValue(content, "client-key-data:")
	if cB64 == "" || kB64 == "" {
		return false
	}
	cPEM, err1 := base64.StdEncoding.DecodeString(cB64)
	kPEM, err2 := base64.StdEncoding.DecodeString(kB64)
	if err1 != nil || err2 != nil {
		return false
	}
	_, _, ok := parseAndValidateECPair(cPEM, kPEM, ca)
	return ok
}

func extractYAMLValue(yaml, key string) string {
	for _, line := range strings.Split(yaml, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, key) {
			return strings.TrimSpace(strings.TrimPrefix(trimmed, key))
		}
	}
	return ""
}

func ensureTokenCSV(path string) error {
	if raw, err := os.ReadFile(path); err == nil {
		r := csv.NewReader(strings.NewReader(string(raw)))
		r.FieldsPerRecord = -1
		if rows, err := r.ReadAll(); err == nil && len(rows) > 0 && len(rows[0]) >= 3 && strings.TrimSpace(rows[0][0]) != "" {
			return nil
		}
	}
	tok := make([]byte, 16)
	if _, err := rand.Read(tok); err != nil {
		return err
	}
	line := fmt.Sprintf("%x,system:bootstrap,10001,\"system:bootstrappers,system:nodes\"\n", tok)
	return writeFileAtomic(path, []byte(line), 0o600)
}

func writePEMAtomic(path, typ string, der []byte, mode os.FileMode) error {
	b := pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der})
	return writeFileAtomic(path, b, mode)
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := f.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Chmod(mode); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
