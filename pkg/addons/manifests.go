package addons

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/bsommers/k3freebsd/pkg/contracts"
	"github.com/bsommers/k3freebsd/pkg/execseam"
)

func RenderBootstrapManifests(clusterDNS, metricsImage string) string {
	return RenderBootstrapManifestsWithEndpoint(clusterDNS, metricsImage, "")
}

// RenderBootstrapManifestsWithEndpoint renders core RuntimeClasses, zfs-local StorageClass,
// kube-dns Service, and metrics-server RBAC/Service/APIService. When metricsImage is "native"
// and nodeIP is valid, metrics-server is wired via native Endpoints/EndpointSlice without a Pod Deployment.
func RenderBootstrapManifestsWithEndpoint(clusterDNS, metricsImage, nodeIP string) string {
	base := fmt.Sprintf(`apiVersion: node.k8s.io/v1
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
  - name: dns-tcp
    port: 53
    protocol: TCP
    targetPort: 53
---
apiVersion: v1
kind: ServiceAccount
metadata:
  name: metrics-server
  namespace: kube-system
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: system:metrics-server
rules:
- apiGroups: [""]
  resources: ["nodes/metrics", "pods", "nodes"]
  verbs: ["get", "list", "watch"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: system:metrics-server
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: system:metrics-server
subjects:
- kind: ServiceAccount
  name: metrics-server
  namespace: kube-system
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: metrics-server-auth-reader
  namespace: kube-system
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: extension-apiserver-authentication-reader
subjects:
- kind: ServiceAccount
  name: metrics-server
  namespace: kube-system
---
apiVersion: v1
kind: Service
metadata:
  name: metrics-server
  namespace: kube-system
  labels:
    k8s-app: metrics-server
spec:
  ports:
  - name: https
    port: 443
    protocol: TCP
    targetPort: 10251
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
`, clusterDNS)

	if strings.EqualFold(strings.TrimSpace(metricsImage), "native") && strings.TrimSpace(nodeIP) != "" {
		return base + fmt.Sprintf(`---
apiVersion: v1
kind: Endpoints
metadata:
  name: metrics-server
  namespace: kube-system
subsets:
- addresses:
  - ip: %s
  ports:
  - name: https
    port: 10251
    protocol: TCP
---
apiVersion: discovery.k8s.io/v1
kind: EndpointSlice
metadata:
  name: metrics-server-native
  namespace: kube-system
  labels:
    kubernetes.io/service-name: metrics-server
addressType: IPv4
endpoints:
- addresses:
  - %s
  conditions:
    ready: true
ports:
- name: https
  port: 10251
  protocol: TCP
`, nodeIP, nodeIP)
	}

	return base + fmt.Sprintf(`---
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
      serviceAccountName: metrics-server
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
`, metricsImage)
}

type Reconciler struct {
	mu          sync.Mutex
	manifestDir string
	kubectlBin  string
	kubeconfig  string
	runner      execseam.Runner
	lastApplied string
}

func NewReconciler(manifestDir string, runner execseam.Runner, kubectlBin, kubeconfig string) *Reconciler {
	return &Reconciler{
		manifestDir: manifestDir,
		runner:      runner,
		kubectlBin:  kubectlBin,
		kubeconfig:  kubeconfig,
	}
}

// Apply writes 00-bootstrap.yaml and applies it via kubectl only when content changes.
// Repeated calls with identical inputs are idempotent no-ops.
func (r *Reconciler) Apply(ctx context.Context, clusterDNS, metricsImage string) (bool, error) {
	return r.ApplyWithEndpoint(ctx, clusterDNS, metricsImage, "")
}

// ApplyWithEndpoint writes 00-bootstrap.yaml and applies it via kubectl only when content changes.
func (r *Reconciler) ApplyWithEndpoint(ctx context.Context, clusterDNS, metricsImage, nodeIP string) (bool, error) {
	if _, err := netip.ParseAddr(clusterDNS); err != nil {
		return false, contracts.NewError(contracts.ErrInvalidSpec, "invalid clusterDNS IP", err)
	}
	if strings.TrimSpace(metricsImage) == "" {
		return false, contracts.NewError(contracts.ErrInvalidSpec, "metricsImage is required", nil)
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	rendered := RenderBootstrapManifestsWithEndpoint(clusterDNS, metricsImage, nodeIP)
	sum := sha256.Sum256([]byte(rendered))
	digest := hex.EncodeToString(sum[:])

	if err := os.MkdirAll(r.manifestDir, 0o750); err != nil {
		return false, err
	}
	manifestPath := filepath.Join(r.manifestDir, "00-bootstrap.yaml")
	hashPath := manifestPath + ".sha256"

	if r.lastApplied == digest {
		return false, nil
	}
	if prev, err := os.ReadFile(hashPath); err == nil && strings.TrimSpace(string(prev)) == digest {
		r.lastApplied = digest
		return false, nil
	}

	if err := os.WriteFile(manifestPath, []byte(rendered), 0o644); err != nil {
		return false, err
	}
	if r.runner != nil && r.kubectlBin != "" {
		args := []string{"apply", "-f", manifestPath}
		if r.kubeconfig != "" {
			args = append([]string{"--kubeconfig=" + r.kubeconfig}, args...)
		}
		if _, err := r.runner.Run(ctx, execseam.Spec{Name: r.kubectlBin, Args: args}); err != nil {
			_ = os.Remove(hashPath)
			return false, contracts.NewError(contracts.ErrInternal, "kubectl apply bootstrap manifests failed", err)
		}
	}
	if err := os.WriteFile(hashPath, []byte(digest+"\n"), 0o644); err != nil {
		return false, err
	}
	r.lastApplied = digest
	return true, nil
}
