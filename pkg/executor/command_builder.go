package executor

import (
	"fmt"
	"os"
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
				"--authentication-tolerate-lookup-failure=true",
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

// BuildMetricsServerSpec returns a supervised native metrics-server ComponentSpec
// when the metrics-server binary exists in cfg.PayloadBinDir.
func BuildMetricsServerSpec(cfg config.ServerConfig, pki *certs.BundlePaths) (ComponentSpec, bool) {
	bin := filepath.Join(cfg.PayloadBinDir, "metrics-server")
	st, err := os.Stat(bin)
	if err != nil || st.IsDir() {
		return ComponentSpec{}, false
	}
	return ComponentSpec{
		Name:   "metrics-server",
		Binary: bin,
		Args: []string{
			"--kubeconfig=" + pki.AdminKubeconfig,
			"--authentication-kubeconfig=" + pki.AdminKubeconfig,
			"--authorization-kubeconfig=" + pki.AdminKubeconfig,
			"--authentication-tolerate-lookup-failure=true",
			"--requestheader-client-ca-file=" + pki.RequestHeaderCACert,
			"--requestheader-allowed-names=front-proxy-client",
			"--requestheader-extra-headers-prefix=X-Remote-Extra-",
			"--requestheader-group-headers=X-Remote-Group",
			"--requestheader-username-headers=X-Remote-User",
			"--cert-dir=" + filepath.Join(cfg.DataDir, "metrics-server-certs"),
			"--bind-address=0.0.0.0",
			"--secure-port=10251",
			"--kubelet-preferred-address-types=InternalIP,Hostname",
			"--kubelet-use-node-status-port",
			"--kubelet-insecure-tls",
			"--metric-resolution=15s",
		},
		ReadyTCPAddr: "127.0.0.1:10251",
	}, true
}
