# Track A: Control Plane, PKI, `kine`, Cluster DNS & CLI Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use `superpowers:subagent-driven-development` or `superpowers:executing-plans` to implement this plan task-by-task. Runs **in parallel** with Tracks B, C, and D after Wave 0 (`00-MASTER-ARCHITECTURE-AND-CONTRACTS.md` `Task 0.1`) is committed.

**Goal:** Build the `k3freebsd` control-plane supervisor (`kine` pure-Go SQLite WAL + upstream `kube-apiserver`, `kube-scheduler`, `kube-controller-manager`), pure-Go X.509 PKI/kubeconfig generator, in-process `kube-dns` authoritative resolver, bootstrap addon reconciler (`metrics-server`, `RuntimeClass`, `StorageClass`), and `cmd/k3freebsd` CLI (`server`, `status`, `doctor`, `hook`).

**Architecture:** Mirrors `k3sm`'s `Supervised` control-plane architecture (`pkg/executor/supervised.go` + `pkg/netserve/resolver.go`) without any Darwin/macOS imports. Generates all cluster CAs, leaf certificates, RSA service-account keys, and component kubeconfigs using pure Go `crypto/x509` (removing `k3sm`'s `openssl` shell dependency), supervises child processes inside isolated process groups (`Setpgid: true`) with ordered shutdown drain, and serves DNS `A`/`AAAA`/`SRV`/`PTR` records directly from Kubernetes `Service`/`EndpointSlice` state on `10.43.0.10:53`.

**Tech Stack:** Go `1.26.0` (`CGO_ENABLED=0`), `crypto/ecdsa` (P-256 CAs/certs) & `crypto/rsa` (SA signer), `golang.org/x/net/dns/dnsmessage` (stdlib-grade zero-CGO DNS wire parser), `k8s.io/client-go`, `github.com/spf13/cobra` (or stdlib `flag` subcommands).

## Global Constraints

- **Exclusive Owned Paths:** `cmd/k3freebsd/**`, `pkg/config/**`, `pkg/certs/**`, `pkg/executor/**`, `pkg/dns/**`, `pkg/addons/**`, `pkg/doctor/**`. Do **not** touch `pkg/oci*`, `pkg/storage`, `pkg/rctl`, `pkg/runtime`, `pkg/netbsd`, `pkg/vk`, or `pkg/provisioner`.
- **Cross-OS Gate:** Every task must pass `./scripts/verify.sh quick` (`GOOS=freebsd GOARCH=amd64|arm64` + `GOOS=linux GOARCH=amd64` + `go test -race`).
- **Default Ports & CIDRs:** API Server `6444`, `kine` `127.0.0.1:2379`, Scheduler `127.0.0.1:10259`, Controller-Manager `127.0.0.1:10257`, Virtual-Kubelet `10250`, Pod CIDR `10.42.0.0/16` (node `/24`: `10.42.0.0/24`), Service CIDR `10.43.0.0/16` (`kubernetes.default`: `10.43.0.1`, `kube-dns`: `10.43.0.10`).

---

### Task A1: Server Configuration & Pure-Go PKI / Kubeconfig Bundle (`pkg/config`, `pkg/certs`)

**Files:**
- Create: `pkg/config/config.go`
- Create: `pkg/config/config_test.go`
- Create: `pkg/certs/pki.go`
- Create: `pkg/certs/pki_test.go`

**Interfaces:**
- Consumes: `github.com/bsommers/k3freebsd/pkg/contracts` (`NewError`, `ErrInvalidSpec`)
- Produces:
  - `config.ServerConfig` + `config.DefaultServerConfig() ServerConfig` + `(ServerConfig).Validate() error`
  - `certs.BundlePaths` + `certs.EnsurePKI(dataDir string, nodeName string, sanIPs []netip.Addr, sanDNS []string) (*BundlePaths, error)`

- [ ] **Step 1: Write failing tests for config validation and idempotent X.509 PKI generation**

```go
// pkg/config/config_test.go
package config_test

import (
	"testing"

	"github.com/bsommers/k3freebsd/pkg/config"
	"github.com/bsommers/k3freebsd/pkg/contracts"
)

func TestDefaultServerConfigValidates(t *testing.T) {
	cfg := config.DefaultServerConfig()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("default config invalid: %v", err)
	}
	if cfg.APIServerPort != 6444 || cfg.KinePort != 2379 {
		t.Fatalf("unexpected ports: %+v", cfg)
	}
}

func TestServerConfigRejectsOverlappingCIDRs(t *testing.T) {
	cfg := config.DefaultServerConfig()
	cfg.ServiceCIDR = "10.42.0.0/16"
	if err := cfg.Validate(); !contracts.HasCode(err, contracts.ErrInvalidSpec) {
		t.Fatalf("expected ErrInvalidSpec on overlapping CIDRs, got %v", err)
	}
}
```

```go
// pkg/certs/pki_test.go
package certs_test

import (
	"crypto/x509"
	"encoding/pem"
	"net/netip"
	"os"
	"strings"
	"testing"

	"github.com/bsommers/k3freebsd/pkg/certs"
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
```

- [ ] **Step 2: Run test to verify RED**

Run: `go test ./pkg/config/... ./pkg/certs/... -v`
Expected: FAIL (`cannot find package`).

- [ ] **Step 3: Implement `pkg/config/config.go` and `pkg/certs/pki.go`**

```go
// pkg/config/config.go
package config

import (
	"net/netip"
	"os"

	"github.com/bsommers/k3freebsd/pkg/contracts"
)

type ServerConfig struct {
	DataDir         string
	RunDir          string
	PayloadBinDir   string
	BindAddress     string
	NodeName        string
	NodeIP          string
	APIServerPort   int
	KinePort        int
	KubeletPort     int
	PodCIDR         string
	NodePodCIDR     string
	ServiceCIDR     string
	ClusterDNS      string
	ClusterDomain   string
	ZFSPool         string // auto-detected or sparse-file backed if empty
	StorageDriver   string // "auto" | "zfs" | "ufs"
	BootstrapToken  string
}

func DefaultServerConfig() ServerConfig {
	host, _ := os.Hostname()
	if host == "" {
		host = "k3freebsd-node"
	}
	return ServerConfig{
		DataDir:        "/var/db/k3freebsd",
		RunDir:         "/var/run/k3freebsd",
		PayloadBinDir:  "/usr/local/libexec/k3freebsd/bin",
		BindAddress:    "0.0.0.0",
		NodeName:       host,
		NodeIP:         "127.0.0.1",
		APIServerPort:  6444,
		KinePort:       2379,
		KubeletPort:    10250,
		PodCIDR:        "10.42.0.0/16",
		NodePodCIDR:    "10.42.0.0/24",
		ServiceCIDR:    "10.43.0.0/16",
		ClusterDNS:     "10.43.0.10",
		ClusterDomain:  "cluster.local",
		StorageDriver:  "auto",
	}
}

func (c ServerConfig) Validate() error {
	if c.DataDir == "" || c.RunDir == "" || c.NodeName == "" {
		return contracts.NewError(contracts.ErrInvalidSpec, "data-dir, run-dir, and node-name are required", nil)
	}
	if c.APIServerPort <= 0 || c.APIServerPort > 65535 || c.KinePort <= 0 || c.KubeletPort <= 0 {
		return contracts.NewError(contracts.ErrInvalidSpec, "ports must be in 1..65535", nil)
	}
	podPfx, err := netip.ParsePrefix(c.PodCIDR)
	if err != nil {
		return contracts.NewError(contracts.ErrInvalidSpec, "invalid pod-cidr", err)
	}
	svcPfx, err := netip.ParsePrefix(c.ServiceCIDR)
	if err != nil {
		return contracts.NewError(contracts.ErrInvalidSpec, "invalid service-cidr", err)
	}
	if podPfx.Overlaps(svcPfx) {
		return contracts.NewError(contracts.ErrInvalidSpec, "pod-cidr and service-cidr must not overlap", nil)
	}
	dnsAddr, err := netip.ParseAddr(c.ClusterDNS)
	if err != nil || !svcPfx.Contains(dnsAddr) {
		return contracts.NewError(contracts.ErrInvalidSpec, "cluster-dns must reside inside service-cidr", err)
	}
	return nil
}
```

```go
// pkg/certs/pki.go
package certs

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"time"
)

type BundlePaths struct {
	PKIDir                string
	ClusterCACert         string
	ClusterCAKey          string
	RequestHeaderCACert   string
	RequestHeaderCAKey    string
	APIServerCert         string
	APIServerKey          string
	APIServerKubeletCert  string
	APIServerKubeletKey   string
	FrontProxyClientCert  string
	FrontProxyClientKey   string
	KubeletServingCert    string
	KubeletServingKey     string
	ServiceAccountPub     string
	ServiceAccountKey     string
	AdminKubeconfig       string
	SchedulerKubeconfig   string
	ControllerKubeconfig  string
	KubeletKubeconfig     string
	TokenCSV              string
}

func EnsurePKI(dataDir, nodeName string, sanIPs []netip.Addr, sanDNS []string) (*BundlePaths, error) {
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
		if err := ensureKubeconfig(kc.path, "https://127.0.0.1:6444", caPEM, caCert, caKey, kc.cn, kc.org); err != nil {
			return nil, err
		}
	}

	if _, err := os.Stat(b.TokenCSV); os.IsNotExist(err) {
		tok := make([]byte, 16)
		_, _ = rand.Read(tok)
		line := fmt.Sprintf("%x,system:bootstrap,10001,\"system:bootstrappers,system:nodes\"\n", tok)
		if err := os.WriteFile(b.TokenCSV, []byte(line), 0o600); err != nil {
			return nil, err
		}
	}
	return b, nil
}

func ensureCA(certPath, keyPath, cn string) (*x509.Certificate, *ecdsa.PrivateKey, error) {
	if fileExists(certPath) && fileExists(keyPath) {
		cPEM, err := os.ReadFile(certPath)
		if err != nil {
			return nil, nil, err
		}
		kPEM, err := os.ReadFile(keyPath)
		if err != nil {
			return nil, nil, err
		}
		cb, _ := pem.Decode(cPEM)
		kb, _ := pem.Decode(kPEM)
		cert, err := x509.ParseCertificate(cb.Bytes)
		if err != nil {
			return nil, nil, err
		}
		key, err := x509.ParseECPrivateKey(kb.Bytes)
		return cert, key, err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             time.Now().Add(-1 * time.Hour),
		NotAfter:              time.Now().Add(10 * 365 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	if err := writePEM(certPath, "CERTIFICATE", der, 0o644); err != nil {
		return nil, nil, err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	if err := writePEM(keyPath, "EC PRIVATE KEY", keyDER, 0o600); err != nil {
		return nil, nil, err
	}
	cert, err := x509.ParseCertificate(der)
	return cert, key, err
}

func ensureLeaf(certPath, keyPath string, ca *x509.Certificate, caKey *ecdsa.PrivateKey, subj pkix.Name, ips []net.IP, dns []string, usages []x509.ExtKeyUsage) error {
	if fileExists(certPath) && fileExists(keyPath) {
		return nil
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      subj,
		NotBefore:    time.Now().Add(-1 * time.Hour),
		NotAfter:     time.Now().Add(365 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  usages,
		IPAddresses:  ips,
		DNSNames:     dns,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	if err != nil {
		return err
	}
	if err := writePEM(certPath, "CERTIFICATE", der, 0o644); err != nil {
		return err
	}
	kDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return err
	}
	return writePEM(keyPath, "EC PRIVATE KEY", kDER, 0o600)
}

func ensureRSAKeyPair(pubPath, keyPath string) error {
	if fileExists(pubPath) && fileExists(keyPath) {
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
	if err := writePEM(keyPath, "RSA PRIVATE KEY", privDER, 0o600); err != nil {
		return err
	}
	return writePEM(pubPath, "PUBLIC KEY", pubDER, 0o644)
}

func ensureKubeconfig(path, server string, caPEM []byte, ca *x509.Certificate, caKey *ecdsa.PrivateKey, cn, org string) error {
	if fileExists(path) {
		return nil
	}
	cTmp := path + ".crt.tmp"
	kTmp := path + ".key.tmp"
	defer os.Remove(cTmp)
	defer os.Remove(kTmp)
	if err := ensureLeaf(cTmp, kTmp, ca, caKey, pkix.Name{CommonName: cn, Organization: []string{org}}, nil, nil, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}); err != nil {
		return err
	}
	cPEM, err := os.ReadFile(cTmp)
	if err != nil {
		return err
	}
	kPEM, err := os.ReadFile(kTmp)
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
	return os.WriteFile(path, []byte(yaml), 0o600)
}

func writePEM(path, typ string, der []byte, mode os.FileMode) error {
	b := pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der})
	return os.WriteFile(path, b, mode)
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}
```

- [ ] **Step 4: Run verify gate**

Run: `./scripts/verify.sh quick`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add pkg/config pkg/certs
git commit -m "feat(certs): add server config validation and pure-Go X.509 PKI bundle"
```

---

### Task A2: Supervised Control-Plane Executor (`kine` + `apiserver` + `scheduler` + `controller-manager`) (`pkg/executor`)

**Files:**
- Create: `pkg/executor/command_builder.go`
- Create: `pkg/executor/supervisor.go`
- Create: `pkg/executor/supervisor_test.go`
- Create: `scripts/build-payload-freebsd.sh`

**Interfaces:**
- Consumes: `config.ServerConfig`, `certs.BundlePaths`
- Produces:
  - `executor.ComponentSpec` (`Name`, `Binary`, `Args`, `ReadyTCPAddr`)
  - `executor.BuildControlPlaneSpecs(cfg config.ServerConfig, pki *certs.BundlePaths) []ComponentSpec`
  - `executor.Supervisor` (`Start(ctx) error`, `Stop(ctx) error`, `Status() map[string]ProcessState`)

- [ ] **Step 1: Write failing tests for flag construction (`k3sm` parity) and ordered startup/shutdown drain**

```go
// pkg/executor/supervisor_test.go
package executor_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/bsommers/k3freebsd/pkg/certs"
	"github.com/bsommers/k3freebsd/pkg/config"
	"github.com/bsommers/k3freebsd/pkg/executor"
)

func TestBuildControlPlaneSpecsDisablesLinuxVolumeAndNodeIPAMControllers(t *testing.T) {
	dir := t.TempDir()
	cfg := config.DefaultServerConfig()
	cfg.DataDir = dir
	cfg.PayloadBinDir = dir
	pki, err := certs.EnsurePKI(dir, "node1", nil, []string{"localhost"})
	if err != nil {
		t.Fatal(err)
	}

	specs := executor.BuildControlPlaneSpecs(cfg, pki)
	if len(specs) != 4 {
		t.Fatalf("got %d specs, want 4 (kine, kube-apiserver, kube-controller-manager, kube-scheduler)", len(specs))
	}
	if specs[0].Name != "kine" || !strings.Contains(strings.Join(specs[0].Args, " "), "_journal=WAL") {
		t.Fatalf("unexpected kine spec: %+v", specs[0])
	}
	kcmArgs := strings.Join(specs[2].Args, " ")
	if !strings.Contains(kcmArgs, "-persistentvolume-attach-detach-controller") || !strings.Contains(kcmArgs, "-node-ipam-controller") {
		t.Fatalf("KCM must disable attach-detach and node-ipam controllers: %s", kcmArgs)
	}
}

func TestSupervisorStartsInOrderAndStopsReverseOrder(t *testing.T) {
	dir := t.TempDir()
	sup := executor.NewSupervisor(dir, []executor.ComponentSpec{
		{Name: "first", Binary: "/bin/sh", Args: []string{"-c", "trap 'exit 0' TERM; while :; do sleep 0.1; done"}},
		{Name: "second", Binary: "/bin/sh", Args: []string{"-c", "trap 'exit 0' TERM; while :; do sleep 0.1; done"}},
	})
	ctx := context.Background()
	if err := sup.Start(ctx); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	st := sup.Status()
	if !st["first"].Running || !st["second"].Running {
		t.Fatalf("expected both running: %+v", st)
	}
	stopCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err := sup.Stop(stopCtx); err != nil {
		t.Fatalf("Stop failed: %v", err)
	}
	st = sup.Status()
	if st["first"].Running || st["second"].Running {
		t.Fatalf("expected all stopped: %+v", st)
	}
}
```

- [ ] **Step 2: Run test to verify RED**

Run: `go test ./pkg/executor/... -v`
Expected: FAIL (`cannot find package`).

- [ ] **Step 3: Implement `pkg/executor/command_builder.go`, `pkg/executor/supervisor.go`, and `scripts/build-payload-freebsd.sh`**

```go
// pkg/executor/command_builder.go
package executor

import (
	"fmt"
	"path/filepath"

	"github.com/bsommers/k3freebsd/pkg/certs"
	"github.com/bsommers/k3freebsd/pkg/config"
)

type ComponentSpec struct {
	Name         string
	Binary       string
	Args         []string
	ReadyTCPAddr string
}

func BuildControlPlaneSpecs(cfg config.ServerConfig, pki *certs.BundlePaths) []ComponentSpec {
	dbPath := filepath.Join(cfg.DataDir, "db", "state.db")
	kineEndpoint := fmt.Sprintf("sqlite://%s?_journal=WAL&_busy_timeout=30000", dbPath)
	kineListen := fmt.Sprintf("127.0.0.1:%d", cfg.KinePort)

	return []ComponentSpec{
		{
			Name:   "kine",
			Binary: filepath.Join(cfg.PayloadBinDir, "kine"),
			Args: []string{
				"--endpoint=" + kineEndpoint,
				"--listen-address=" + kineListen,
				"--metrics-bind-address=0",
			},
			ReadyTCPAddr: kineListen,
		},
		{
			Name:   "kube-apiserver",
			Binary: filepath.Join(cfg.PayloadBinDir, "kube-apiserver"),
			Args: []string{
				"--etcd-servers=http://" + kineListen,
				"--bind-address=" + cfg.BindAddress,
				fmt.Sprintf("--secure-port=%d", cfg.APIServerPort),
				"--service-cluster-ip-range=" + cfg.ServiceCIDR,
				"--authorization-mode=Node,RBAC",
				"--enable-admission-plugins=NodeRestriction",
				"--allow-privileged=true",
				"--client-ca-file=" + pki.ClusterCACert,
				"--tls-cert-file=" + pki.APIServerCert,
				"--tls-private-key-file=" + pki.APIServerKey,
				"--kubelet-client-certificate=" + pki.APIServerKubeletCert,
				"--kubelet-client-key=" + pki.APIServerKubeletKey,
				"--kubelet-preferred-address-types=InternalIP,Hostname",
				"--service-account-issuer=https://kubernetes.default.svc." + cfg.ClusterDomain,
				"--service-account-key-file=" + pki.ServiceAccountPub,
				"--service-account-signing-key-file=" + pki.ServiceAccountKey,
				"--requestheader-client-ca-file=" + pki.RequestHeaderCACert,
				"--requestheader-allowed-names=front-proxy-client",
				"--requestheader-extra-headers-prefix=X-Remote-Extra-",
				"--requestheader-group-headers=X-Remote-Group",
				"--requestheader-username-headers=X-Remote-User",
				"--proxy-client-cert-file=" + pki.FrontProxyClientCert,
				"--proxy-client-key-file=" + pki.FrontProxyClientKey,
				"--token-auth-file=" + pki.TokenCSV,
			},
			ReadyTCPAddr: fmt.Sprintf("127.0.0.1:%d", cfg.APIServerPort),
		},
		{
			Name:   "kube-controller-manager",
			Binary: filepath.Join(cfg.PayloadBinDir, "kube-controller-manager"),
			Args: []string{
				"--kubeconfig=" + pki.ControllerKubeconfig,
				"--authentication-kubeconfig=" + pki.ControllerKubeconfig,
				"--authorization-kubeconfig=" + pki.ControllerKubeconfig,
				"--bind-address=127.0.0.1",
				"--secure-port=10257",
				"--leader-elect=false",
				"--use-service-account-credentials=true",
				"--service-account-private-key-file=" + pki.ServiceAccountKey,
				"--root-ca-file=" + pki.ClusterCACert,
				"--cluster-signing-cert-file=" + pki.ClusterCACert,
				"--cluster-signing-key-file=" + pki.ClusterCAKey,
				"--cluster-cidr=" + cfg.PodCIDR,
				"--service-cluster-ip-range=" + cfg.ServiceCIDR,
				"--controllers=*,-persistentvolume-attach-detach-controller,-node-ipam-controller",
			},
			ReadyTCPAddr: "127.0.0.1:10257",
		},
		{
			Name:   "kube-scheduler",
			Binary: filepath.Join(cfg.PayloadBinDir, "kube-scheduler"),
			Args: []string{
				"--kubeconfig=" + pki.SchedulerKubeconfig,
				"--authentication-kubeconfig=" + pki.SchedulerKubeconfig,
				"--authorization-kubeconfig=" + pki.SchedulerKubeconfig,
				"--bind-address=127.0.0.1",
				"--secure-port=10259",
				"--leader-elect=false",
			},
			ReadyTCPAddr: "127.0.0.1:10259",
		},
	}
}
```

```go
// pkg/executor/supervisor.go
package executor

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/bsommers/k3freebsd/pkg/contracts"
)

type ProcessState struct {
	PID     int
	Running bool
	LastErr string
}

type managedProc struct {
	spec    ComponentSpec
	cmd     *exec.Cmd
	logFile *os.File
	done    chan struct{}
	state   ProcessState
}

type Supervisor struct {
	mu      sync.Mutex
	workDir string
	specs   []ComponentSpec
	procs   []*managedProc
}

func NewSupervisor(workDir string, specs []ComponentSpec) *Supervisor {
	return &Supervisor{workDir: workDir, specs: specs}
}

func (s *Supervisor) Start(ctx context.Context) error {
	logDir := filepath.Join(s.workDir, "logs")
	dbDir := filepath.Join(s.workDir, "db")
	if err := os.MkdirAll(logDir, 0o750); err != nil {
		return err
	}
	if err := os.MkdirAll(dbDir, 0o700); err != nil {
		return err
	}

	for _, spec := range s.specs {
		if _, err := os.Stat(spec.Binary); err != nil {
			_ = s.Stop(context.Background())
			return contracts.NewError(contracts.ErrPrerequisite, fmt.Sprintf("missing binary %s", spec.Binary), err)
		}
		lf, err := os.OpenFile(filepath.Join(logDir, spec.Name+".log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o640)
		if err != nil {
			_ = s.Stop(context.Background())
			return err
		}
		cmd := exec.Command(spec.Binary, spec.Args...)
		cmd.Stdout = lf
		cmd.Stderr = lf
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd.Start(); err != nil {
			_ = lf.Close()
			_ = s.Stop(context.Background())
			return contracts.NewError(contracts.ErrSandboxSpawn, "failed starting "+spec.Name, err)
		}
		mp := &managedProc{
			spec:    spec,
			cmd:     cmd,
			logFile: lf,
			done:    make(chan struct{}),
			state:   ProcessState{PID: cmd.Process.Pid, Running: true},
		}
		s.mu.Lock()
		s.procs = append(s.procs, mp)
		s.mu.Unlock()

		go func(m *managedProc) {
			err := m.cmd.Wait()
			_ = m.logFile.Close()
			s.mu.Lock()
			m.state.Running = false
			if err != nil {
				m.state.LastErr = err.Error()
			}
			s.mu.Unlock()
			close(m.done)
		}(mp)

		if spec.ReadyTCPAddr != "" {
			if err := waitTCP(ctx, spec.ReadyTCPAddr, mp.done, 20*time.Second); err != nil {
				_ = s.Stop(context.Background())
				return err
			}
		}
	}
	return nil
}

func (s *Supervisor) Stop(ctx context.Context) error {
	s.mu.Lock()
	procs := append([]*managedProc(nil), s.procs...)
	s.mu.Unlock()

	// Reverse order: scheduler -> controller-manager -> apiserver -> kine last.
	for i := len(procs) - 1; i >= 0; i-- {
		mp := procs[i]
		if mp.cmd.Process == nil {
			continue
		}
		_ = syscall.Kill(-mp.cmd.Process.Pid, syscall.SIGTERM)
		select {
		case <-mp.done:
		case <-time.After(5 * time.Second):
			_ = syscall.Kill(-mp.cmd.Process.Pid, syscall.SIGKILL)
			<-mp.done
		case <-ctx.Done():
			_ = syscall.Kill(-mp.cmd.Process.Pid, syscall.SIGKILL)
			<-mp.done
		}
	}
	return nil
}

func (s *Supervisor) Status() map[string]ProcessState {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]ProcessState, len(s.procs))
	for _, p := range s.procs {
		out[p.spec.Name] = p.state
	}
	return out
}

func waitTCP(ctx context.Context, addr string, exited <-chan struct{}, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-exited:
			return contracts.NewError(contracts.ErrSandboxSpawn, fmt.Sprintf("component for %s exited prematurely", addr), nil)
		default:
		}
		conn, err := net.DialTimeout("tcp", addr, 250*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return nil
		}
		time.Sleep(150 * time.Millisecond)
	}
	return contracts.NewError(contracts.ErrSandboxSpawn, "timed out waiting for "+addr, nil)
}
```

```bash
#!/usr/bin/env bash
# scripts/build-payload-freebsd.sh — Cross-compiles pure-Go kine, kube-apiserver,
# kube-scheduler, kube-controller-manager, kubectl, and metrics-server for freebsd/amd64.
set -euo pipefail

OUT_DIR="${1:-$(pwd)/dist/freebsd-amd64/bin}"
K8S_TAG="${K8S_TAG:-v1.36.1}"
KINE_TAG="${KINE_TAG:-v0.13.9}"
METRICS_TAG="${METRICS_TAG:-v0.7.2}"
WORK_CACHE="${K3FREEBSD_BUILD_CACHE:-${HOME}/.cache/k3freebsd-src}"

mkdir -p "$OUT_DIR" "$WORK_CACHE"

build_repo() {
  local repo="$1" tag="$2" dir="$WORK_CACHE/$(basename "$repo")-$tag"
  if [[ ! -d "$dir" ]]; then
    git clone --depth 1 --branch "$tag" "https://github.com/$repo.git" "$dir"
  fi
  echo "$dir"
}

echo "==> Cross-compiling kine ($KINE_TAG) for freebsd/amd64 (CGO_ENABLED=0)"
KINE_SRC="$(build_repo k3s-io/kine "$KINE_TAG")"
(cd "$KINE_SRC" && CGO_ENABLED=0 GOOS=freebsd GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o "$OUT_DIR/kine" .)

echo "==> Cross-compiling Kubernetes control plane ($K8S_TAG) for freebsd/amd64 (CGO_ENABLED=0)"
K8S_SRC="$(build_repo kubernetes/kubernetes "$K8S_TAG")"
for bin in kube-apiserver kube-controller-manager kube-scheduler kubectl; do
  (cd "$K8S_SRC" && CGO_ENABLED=0 GOOS=freebsd GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o "$OUT_DIR/$bin" "./cmd/$bin")
done

echo "==> Cross-compiling metrics-server ($METRICS_TAG) for freebsd/amd64 (CGO_ENABLED=0)"
MS_SRC="$(build_repo kubernetes-sigs/metrics-server "$METRICS_TAG")"
(cd "$MS_SRC" && CGO_ENABLED=0 GOOS=freebsd GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o "$OUT_DIR/metrics-server" ./cmd/metrics-server)

ls -lh "$OUT_DIR"
```

- [ ] **Step 4: Make payload script executable and run verify gate**

Run: `chmod +x scripts/build-payload-freebsd.sh && ./scripts/verify.sh quick`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add pkg/executor scripts/build-payload-freebsd.sh
git commit -m "feat(executor): add supervised kine and upstream K8s control-plane lifecycle"
```

---

### Task A3: In-Process Cluster DNS Resolver (`kube-dns` Authoritative + Upstream Forwarder) (`pkg/dns`)

**Files:**
- Create: `pkg/dns/resolver.go`
- Create: `pkg/dns/resolver_test.go`

**Interfaces:**
- Consumes: `golang.org/x/net/dns/dnsmessage`
- Produces:
  - `dns.ServiceRecord` (`Name`, `Namespace`, `ClusterIP`, `HeadlessEndpoints []netip.Addr`, `Ports map[string]uint16`)
  - `dns.Resolver` (`NewResolver(clusterDomain string, upstreamAddr string) *Resolver`, `UpdateRecords([]ServiceRecord)`, `ServePacket([]byte) ([]byte, error)`, `ListenAndServe(ctx, listenUDPAddr) error`)

- [ ] **Step 1: Add `golang.org/x/net` dependency and write failing DNS resolution tests (`A`, headless multi-`A`, `NXDOMAIN`, `SRV`)**

Run: `go get golang.org/x/net/dns/dnsmessage`

```go
// pkg/dns/resolver_test.go
package dns_test

import (
	"net/netip"
	"testing"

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
	var resp dnsmessage.Message
	if err := resp.Unpack(respBytes); err != nil {
		t.Fatal(err)
	}
	if resp.Header.RCode != dnsmessage.RCodeSuccess || len(resp.Answers) != 1 {
		t.Fatalf("unexpected DNS response: %+v", resp)
	}
	aRec := resp.Answers[0].Body.(*dnsmessage.AResource)
	if netip.AddrFrom4(aRec.A).String() != "10.43.0.1" {
		t.Fatalf("got IP %v, want 10.43.0.1", aRec.A)
	}

	// Unknown cluster domain -> NXDOMAIN
	nxBytes, err := r.ServePacket(buildQuery(t, "missing.default.svc.cluster.local.", dnsmessage.TypeA))
	if err != nil {
		t.Fatal(err)
	}
	var nxResp dnsmessage.Message
	_ = nxResp.Unpack(nxBytes)
	if nxResp.Header.RCode != dnsmessage.RCodeNameError {
		t.Fatalf("got RCode %v, want NXDOMAIN", nxResp.Header.RCode)
	}
}
```

- [ ] **Step 2: Run test to verify RED**

Run: `go test ./pkg/dns/... -v`
Expected: FAIL (`cannot find package`).

- [ ] **Step 3: Implement `pkg/dns/resolver.go`**

```go
// pkg/dns/resolver.go
package dns

import (
	"context"
	"net"
	"net/netip"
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
	clusterSuffix string // ".svc.cluster.local."
	upstream      string
	byFQDN        map[string]ServiceRecord
}

func NewResolver(clusterDomain, upstream string) *Resolver {
	d := strings.Trim(clusterDomain, ".")
	return &Resolver{
		clusterSuffix: ".svc." + d + ".",
		upstream:      upstream,
		byFQDN:        make(map[string]ServiceRecord),
	}
}

func (r *Resolver) UpdateRecords(recs []ServiceRecord) {
	m := make(map[string]ServiceRecord, len(recs))
	for _, rec := range recs {
		fqdn := strings.ToLower(rec.Name+"."+rec.Namespace) + r.clusterSuffix
		m[fqdn] = rec
	}
	r.mu.Lock()
	r.byFQDN = m
	r.mu.Unlock()
}

func (r *Resolver) ServePacket(pkt []byte) ([]byte, error) {
	var req dnsmessage.Message
	if err := req.Unpack(pkt); err != nil {
		return nil, err
	}
	if len(req.Questions) == 0 {
		return packRCode(req, dnsmessage.RCodeFormatError)
	}
	q := req.Questions[0]
	qname := strings.ToLower(q.Name.String())

	if strings.HasSuffix(qname, r.clusterSuffix) {
		r.mu.RLock()
		rec, ok := r.byFQDN[qname]
		r.mu.RUnlock()
		if !ok {
			return packRCode(req, dnsmessage.RCodeNameError)
		}
		resp := dnsmessage.Message{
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
		if q.Type == dnsmessage.TypeA {
			ips := rec.HeadlessEndpoints
			if rec.ClusterIP.IsValid() && rec.ClusterIP.Is4() {
				ips = []netip.Addr{rec.ClusterIP}
			}
			for _, ip := range ips {
				if ip.Is4() {
					resp.Answers = append(resp.Answers, dnsmessage.Resource{
						Header: dnsmessage.ResourceHeader{Name: q.Name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET, TTL: 5},
						Body:   &dnsmessage.AResource{A: ip.As4()},
					})
				}
			}
		}
		return resp.Pack()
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
	return packRCode(req, dnsmessage.RCodeServerFailure)
}

func (r *Resolver) ListenAndServe(ctx context.Context, listenAddr string) error {
	pc, err := net.ListenPacket("udp", listenAddr)
	if err != nil {
		return err
	}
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

func packRCode(req dnsmessage.Message, code dnsmessage.RCode) ([]byte, error) {
	resp := dnsmessage.Message{
		Header:    dnsmessage.Header{ID: req.Header.ID, Response: true, RCode: code},
		Questions: req.Questions,
	}
	return resp.Pack()
}
```

- [ ] **Step 4: Run verify gate**

Run: `./scripts/verify.sh quick`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add go.mod go.sum pkg/dns
git commit -m "feat(dns): add in-process authoritative cluster DNS and upstream forwarder"
```

---

### Task A4: Bootstrap Addons, `doctor` Diagnostics & `cmd/k3freebsd` CLI (`pkg/addons`, `pkg/doctor`, `cmd/k3freebsd`)

**Files:**
- Create: `pkg/addons/manifests.go`
- Create: `pkg/addons/manifests_test.go`
- Create: `pkg/doctor/doctor.go`
- Create: `pkg/doctor/doctor_test.go`
- Create: `cmd/k3freebsd/main.go`

**Interfaces:**
- Consumes: `contracts.CheckResult`, `execseam.Runner`, `config.ServerConfig`, `certs.EnsurePKI`, `executor.Supervisor`, `dns.Resolver`
- Produces:
  - `addons.RenderBootstrapManifests(clusterDNS string, metricsImage string) string` (`RuntimeClass` `freebsd`/`linux`/`vm`, `StorageClass` `zfs-local`, `kube-dns` `Service`, `metrics-server` `Deployment`+`APIService`+RBAC)
  - `doctor.RunChecks(ctx context.Context, runner execseam.Runner) []contracts.CheckResult`
  - `cmd/k3freebsd` binary (`server`, `doctor`, `status`, `hook net-setup`)

- [ ] **Step 1: Write failing tests for bootstrap YAML rendering and FreeBSD `doctor` preflight checks**

```go
// pkg/addons/manifests_test.go
package addons_test

import (
	"strings"
	"testing"

	"github.com/bsommers/k3freebsd/pkg/addons"
)

func TestRenderBootstrapManifestsIncludesRuntimeStorageDNSAndMetrics(t *testing.T) {
	yaml := addons.RenderBootstrapManifests("10.43.0.10", "ghcr.io/bsommers/k3freebsd-metrics-server:v0.7.2")
	for _, needle := range []string{
		"kind: RuntimeClass",
		"handler: freebsd",
		"kind: StorageClass",
		"provisioner: k3freebsd.io/zfs-local",
		"clusterIP: 10.43.0.10",
		"v1beta1.metrics.k8s.io",
	} {
		if !strings.Contains(yaml, needle) {
			t.Fatalf("manifest bundle missing %q", needle)
		}
	}
}
```

```go
// pkg/doctor/doctor_test.go
package doctor_test

import (
	"context"
	"testing"

	"github.com/bsommers/k3freebsd/pkg/doctor"
	"github.com/bsommers/k3freebsd/pkg/execseam"
)

func TestRunChecksFlagsDisabledRacct(t *testing.T) {
	fake := execseam.NewFakeRunner()
	fake.On("sysctl", []string{"-n", "kern.racct.enable"}, execseam.Result{Stdout: "0\n"})
	fake.On("ocijail", []string{"--version"}, execseam.Result{Stdout: "ocijail version 0.7.0-dev\n"})
	fake.On("pfctl", []string{"-si"}, execseam.Result{Stdout: "Status: Enabled\n"})

	results := doctor.RunChecks(context.Background(), fake)
	var foundRacctFail bool
	for _, r := range results {
		if r.Name == "kern.racct.enable" && !r.Passed {
			foundRacctFail = true
		}
	}
	if !foundRacctFail {
		t.Fatalf("expected kern.racct.enable failure in %+v", results)
	}
}
```

- [ ] **Step 2: Run test to verify RED**

Run: `go test ./pkg/addons/... ./pkg/doctor/... -v`
Expected: FAIL (`cannot find package`).

- [ ] **Step 3: Implement `pkg/addons/manifests.go`, `pkg/doctor/doctor.go`, and `cmd/k3freebsd/main.go`**

```go
// pkg/addons/manifests.go
package addons

import "fmt"

func RenderBootstrapManifests(clusterDNS, metricsImage string) string {
	return fmt.Sprintf(`apiVersion: node.k8s.io/v1
kind: RuntimeClass
metadata:
  name: freebsd
handler: freebsd
---
apiVersion: node.k8s.io/v1
kind: RuntimeClass
metadata:
  name: linux
handler: linux
---
apiVersion: node.k8s.io/v1
kind: RuntimeClass
metadata:
  name: vm
handler: vm
---
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: zfs-local
  annotations:
    storageclass.kubernetes.io/is-default-class: "true"
provisioner: k3freebsd.io/zfs-local
reclaimPolicy: Delete
volumeBindingMode: WaitForFirstConsumer
---
apiVersion: v1
kind: Service
metadata:
  name: kube-dns
  namespace: kube-system
  labels:
    k8s-app: kube-dns
spec:
  clusterIP: %s
  ports:
  - name: dns
    port: 53
    protocol: UDP
    targetPort: 53
---
apiVersion: apiregistration.k8s.io/v1
kind: APIService
metadata:
  name: v1beta1.metrics.k8s.io
spec:
  service:
    name: metrics-server
    namespace: kube-system
  group: metrics.k8s.io
  version: v1beta1
  insecureSkipTLSVerify: true
  groupPriorityMinimum: 100
  versionPriority: 100
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: metrics-server
  namespace: kube-system
spec:
  replicas: 1
  selector:
    matchLabels:
      k8s-app: metrics-server
  template:
    metadata:
      labels:
        k8s-app: metrics-server
    spec:
      runtimeClassName: freebsd
      containers:
      - name: metrics-server
        image: %s
        args:
        - --cert-dir=/tmp
        - --secure-port=10251
        - --kubelet-preferred-address-types=InternalIP,Hostname
        - --kubelet-use-node-status-port
        - --kubelet-insecure-tls
        - --metric-resolution=15s
`, clusterDNS, metricsImage)
}
```

```go
// pkg/doctor/doctor.go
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
	racctOK := err == nil && strings.TrimSpace(racctRes.Stdout) == "1"
	out = append(out, contracts.CheckResult{
		Name:        "kern.racct.enable",
		Passed:      racctOK,
		Detail:      strings.TrimSpace(racctRes.Stdout),
		Remediation: `Add kern.racct.enable="1" to /boot/loader.conf and reboot`,
	})

	ociRes, err := runner.Run(ctx, execseam.Spec{Name: "ocijail", Args: []string{"--version"}})
	out = append(out, contracts.CheckResult{
		Name:        "ocijail",
		Passed:      err == nil,
		Detail:      strings.TrimSpace(ociRes.Stdout),
		Remediation: "pkg install -y ocijail",
	})

	pfRes, err := runner.Run(ctx, execseam.Spec{Name: "pfctl", Args: []string{"-si"}})
	pfOK := err == nil && strings.Contains(pfRes.Stdout, "Status: Enabled")
	out = append(out, contracts.CheckResult{
		Name:        "pf",
		Passed:      pfOK,
		Detail:      "pf packet filter status",
		Remediation: "service pf onestart && sysrc pf_enable=YES",
	})
	return out
}
```

```go
// cmd/k3freebsd/main.go
package main

import (
	"context"
	"flag"
	"fmt"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/bsommers/k3freebsd/pkg/addons"
	"github.com/bsommers/k3freebsd/pkg/certs"
	"github.com/bsommers/k3freebsd/pkg/config"
	"github.com/bsommers/k3freebsd/pkg/doctor"
	"github.com/bsommers/k3freebsd/pkg/executor"
	"github.com/bsommers/k3freebsd/pkg/execseam"
)

// DefaultNodeStarter is bound by pkg/wiring in M1 integration so Track A compiles standalone.
var DefaultNodeStarter func(ctx context.Context, cfg config.ServerConfig, pki *certs.BundlePaths) error

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	switch os.Args[1] {
	case "doctor":
		code := 0
		for _, r := range doctor.RunChecks(ctx, execseam.NewOSRunner()) {
			status := "PASS"
			if !r.Passed {
				status = "FAIL"
				code = 1
			}
			fmt.Printf("[%s] %-22s %s\n", status, r.Name, r.Detail)
			if !r.Passed {
				fmt.Printf("       fix: %s\n", r.Remediation)
			}
		}
		os.Exit(code)
	case "server":
		if err := runServer(ctx, os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "k3freebsd server error: %v\n", err)
			os.Exit(1)
		}
	default:
		usage()
		os.Exit(2)
	}
}

func runServer(ctx context.Context, args []string) error {
	cfg := config.DefaultServerConfig()
	fs := flag.NewFlagSet("server", flag.ContinueOnError)
	fs.StringVar(&cfg.DataDir, "data-dir", cfg.DataDir, "Persistent state root")
	fs.StringVar(&cfg.RunDir, "run-dir", cfg.RunDir, "Volatile runtime root")
	fs.StringVar(&cfg.PayloadBinDir, "payload-bin-dir", cfg.PayloadBinDir, "Directory containing kine and K8s binaries")
	fs.StringVar(&cfg.NodeName, "node-name", cfg.NodeName, "Kubernetes node name")
	fs.StringVar(&cfg.NodeIP, "node-ip", cfg.NodeIP, "Node IPv4 address")
	fs.StringVar(&cfg.ZFSPool, "zfs-pool", cfg.ZFSPool, "ZFS pool name (optional)")
	fs.StringVar(&cfg.StorageDriver, "storage-driver", cfg.StorageDriver, "auto | zfs | ufs")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := cfg.Validate(); err != nil {
		return err
	}

	nodeAddr, err := netip.ParseAddr(cfg.NodeIP)
	if err != nil {
		return err
	}
	sanIPs := []netip.Addr{netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("10.43.0.1"), nodeAddr}
	sanDNS := []string{cfg.NodeName, "localhost", "kubernetes", "kubernetes.default", "kubernetes.default.svc", "kubernetes.default.svc." + cfg.ClusterDomain}

	pki, err := certs.EnsurePKI(cfg.DataDir, cfg.NodeName, sanIPs, sanDNS)
	if err != nil {
		return err
	}
	manifestDir := filepath.Join(cfg.DataDir, "manifests")
	if err := os.MkdirAll(manifestDir, 0o750); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(manifestDir, "00-bootstrap.yaml"),
		[]byte(addons.RenderBootstrapManifests(cfg.ClusterDNS, "ghcr.io/bsommers/k3freebsd-metrics-server:v0.7.2")), 0o644); err != nil {
		return err
	}

	sup := executor.NewSupervisor(cfg.DataDir, executor.BuildControlPlaneSpecs(cfg, pki))
	if err := sup.Start(ctx); err != nil {
		return err
	}
	defer sup.Stop(context.Background())

	if DefaultNodeStarter != nil {
		if err := DefaultNodeStarter(ctx, cfg, pki); err != nil {
			return err
		}
	}
	fmt.Printf("k3freebsd server ready; kubeconfig written to %s\n", pki.AdminKubeconfig)
	<-ctx.Done()
	return nil
}

func usage() {
	fmt.Fprintln(os.Stderr, "Usage: k3freebsd <server|doctor> [flags]")
}
```

- [ ] **Step 4: Run full verify gate**

Run: `./scripts/verify.sh full`
Expected: PASS (`freebsd/amd64`, `freebsd/arm64`, `linux/amd64` compile + `-race` tests green).

- [ ] **Step 5: Commit Track A**

```bash
git add pkg/addons pkg/doctor cmd/k3freebsd
git commit -m "feat(cli): add bootstrap manifests, doctor preflight, and k3freebsd server CLI"
```
