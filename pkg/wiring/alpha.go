package wiring

import (
	"context"
	"crypto/tls"
	"fmt"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"time"

	"github.com/bsommers/k3freebsd/pkg/addons"
	"github.com/bsommers/k3freebsd/pkg/certs"
	"github.com/bsommers/k3freebsd/pkg/config"
	"github.com/bsommers/k3freebsd/pkg/contracts"
	"github.com/bsommers/k3freebsd/pkg/dns"
	"github.com/bsommers/k3freebsd/pkg/execseam"
	"github.com/bsommers/k3freebsd/pkg/netbsd"
	"github.com/bsommers/k3freebsd/pkg/oci"
	"github.com/bsommers/k3freebsd/pkg/provisioner"
	"github.com/bsommers/k3freebsd/pkg/rctl"
	"github.com/bsommers/k3freebsd/pkg/runtime"
	"github.com/bsommers/k3freebsd/pkg/storage"
	"github.com/bsommers/k3freebsd/pkg/vk"
	"github.com/virtual-kubelet/virtual-kubelet/node"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/record"
)

// SelectSnapshotter selects and initializes the ZFS or UFS storage snapshotter according to cfg.StorageDriver.
func SelectSnapshotter(ctx context.Context, cfg config.ServerConfig, runner execseam.Runner) (storage.Snapshotter, error) {
	driver := strings.ToLower(strings.TrimSpace(cfg.StorageDriver))
	if driver == "" {
		driver = "auto"
	}
	if driver == "ufs" {
		ufs := storage.NewUFSSnapshotter(runner, filepath.Join(cfg.DataDir, "ufs"))
		if err := ufs.EnsurePool(ctx); err != nil {
			return nil, err
		}
		return ufs, nil
	}

	zfsPool := strings.TrimSpace(cfg.ZFSPool)
	if zfsPool == "" {
		zfsPool = "k3pool/k3freebsd"
	}
	zfsSnap := storage.NewZFSSnapshotter(runner, zfsPool, filepath.Join(cfg.DataDir, "zfs")).
		WithSparsePool(filepath.Join(cfg.DataDir, "zpool.img"), storage.DefaultSparsePoolBytes)
	if err := zfsSnap.EnsurePool(ctx); err != nil {
		if driver == "zfs" {
			return nil, err
		}
		ufs := storage.NewUFSSnapshotter(runner, filepath.Join(cfg.DataDir, "ufs"))
		if uErr := ufs.EnsurePool(ctx); uErr != nil {
			return nil, uErr
		}
		return ufs, nil
	}
	return zfsSnap, nil
}

// ReconcileServicesAndDNSOnce synchronizes Kubernetes Services + EndpointSlices into FreeBSD pf/k3lo0 VIPs and kube-dns.
func ReconcileServicesAndDNSOnce(ctx context.Context, client kubernetes.Interface, netEng contracts.NetworkBackend, resolver *dns.Resolver) error {
	if client == nil {
		return contracts.NewError(contracts.ErrPrerequisite, "kubernetes client is nil", nil)
	}
	svcs, err := client.CoreV1().Services(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	slices, err := client.DiscoveryV1().EndpointSlices(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}

	type svcKey struct{ ns, name string }
	slicesBySvc := make(map[svcKey][]discoveryv1.EndpointSlice)
	for _, sl := range slices.Items {
		svcName := sl.Labels[discoveryv1.LabelServiceName]
		if svcName == "" {
			continue
		}
		k := svcKey{ns: sl.Namespace, name: svcName}
		slicesBySvc[k] = append(slicesBySvc[k], sl)
	}

	var pfRules []contracts.ServicePortRule
	var dnsRecs []dns.ServiceRecord

	for _, svc := range svcs.Items {
		if svc.Spec.Type == corev1.ServiceTypeExternalName {
			continue
		}
		k := svcKey{ns: svc.Namespace, name: svc.Name}
		svcSlices := slicesBySvc[k]
		headless := svc.Spec.ClusterIP == corev1.ClusterIPNone || svc.Spec.ClusterIP == ""

		var clusterIP netip.Addr
		if !headless {
			ip, pErr := netip.ParseAddr(svc.Spec.ClusterIP)
			if pErr != nil || !ip.Is4() {
				continue
			}
			clusterIP = ip
		}

		portsMap := make(map[string]uint16, len(svc.Spec.Ports)*2)
		var allReadyAddrs []netip.Addr
		seenReady := make(map[netip.Addr]bool)

		for _, sl := range svcSlices {
			if sl.AddressType != discoveryv1.AddressTypeIPv4 {
				continue
			}
			for _, ep := range sl.Endpoints {
				if ep.Conditions.Ready != nil && !*ep.Conditions.Ready {
					continue
				}
				for _, raw := range ep.Addresses {
					if addr, aErr := netip.ParseAddr(raw); aErr == nil && addr.Is4() && !seenReady[addr] {
						seenReady[addr] = true
						allReadyAddrs = append(allReadyAddrs, addr)
					}
				}
			}
		}

		for _, sp := range svc.Spec.Ports {
			if sp.Port <= 0 || sp.Port > 65535 {
				continue
			}
			proto := strings.ToLower(string(sp.Protocol))
			if proto == "" {
				proto = "tcp"
			}
			if proto != "tcp" && proto != "udp" {
				continue
			}
			if sp.Name != "" {
				portsMap[proto+"/"+strings.ToLower(sp.Name)] = uint16(sp.Port)
			}

			if headless {
				continue
			}

			targetPort := uint16(sp.Port)
			if sp.TargetPort.IntVal > 0 && sp.TargetPort.IntVal <= 65535 {
				targetPort = uint16(sp.TargetPort.IntVal)
			}
			for _, sl := range svcSlices {
				for _, epPort := range sl.Ports {
					if epPort.Port == nil || *epPort.Port <= 0 || *epPort.Port > 65535 {
						continue
					}
					if sp.Name == "" || (epPort.Name != nil && *epPort.Name == sp.Name) {
						targetPort = uint16(*epPort.Port)
						break
					}
				}
			}

			var nodePort uint16
			if sp.NodePort > 0 && sp.NodePort <= 65535 {
				nodePort = uint16(sp.NodePort)
			}

			pfRules = append(pfRules, contracts.ServicePortRule{
				Name:       fmt.Sprintf("%s-%s-%d-%s", svc.Namespace, svc.Name, sp.Port, proto),
				Protocol:   proto,
				ClusterIP:  clusterIP,
				Port:       uint16(sp.Port),
				TargetPort: targetPort,
				NodePort:   nodePort,
				Endpoints:  allReadyAddrs,
				Sticky:     svc.Spec.SessionAffinity == corev1.ServiceAffinityClientIP,
			})
		}

		rec := dns.ServiceRecord{
			Name:      svc.Name,
			Namespace: svc.Namespace,
			Ports:     portsMap,
		}
		if headless {
			rec.HeadlessEndpoints = allReadyAddrs
		} else {
			rec.ClusterIP = clusterIP
		}
		dnsRecs = append(dnsRecs, rec)
	}

	if resolver != nil {
		resolver.UpdateRecords(dnsRecs)
	}
	if netEng != nil {
		return netEng.ReconcileServices(ctx, pfRules)
	}
	return nil
}

// RunNetSetupHook attaches a VNET interface pair for an OCI createRuntime hook invocation.
func RunNetSetupHook(ctx context.Context, cfg config.ServerConfig, runner execseam.Runner, podUID, jailID string) error {
	nodeIP, err := netip.ParseAddr(cfg.NodeIP)
	if err != nil {
		return err
	}
	netEng, err := netbsd.NewEngine(netbsd.Config{
		ExtInterface:   cfg.ExtInterface,
		BridgeName:     "k3fbsd0",
		LoopbackClone:  "k3lo0",
		NodeIP:         nodeIP,
		NodePodCIDR:    netip.MustParsePrefix(cfg.NodePodCIDR),
		ClusterPodCIDR: netip.MustParsePrefix(cfg.PodCIDR),
		ServiceCIDR:    netip.MustParsePrefix(cfg.ServiceCIDR),
		StateDir:       filepath.Join(cfg.DataDir, "net"),
	}, runner)
	if err != nil {
		return err
	}
	_, err = netEng.SetupPodNetwork(ctx, podUID, jailID)
	return err
}

// StartAlphaNodeStack boots the full M1 Working Alpha FreeBSD node stack inside `k3freebsd server`.
func StartAlphaNodeStack(ctx context.Context, cfg config.ServerConfig, pki *certs.BundlePaths) error {
	runner := execseam.NewOSRunner()
	nodeIP, err := netip.ParseAddr(cfg.NodeIP)
	if err != nil {
		return err
	}
	netEng, err := netbsd.NewEngine(netbsd.Config{
		ExtInterface:   cfg.ExtInterface,
		BridgeName:     "k3fbsd0",
		LoopbackClone:  "k3lo0",
		NodeIP:         nodeIP,
		NodePodCIDR:    netip.MustParsePrefix(cfg.NodePodCIDR),
		ClusterPodCIDR: netip.MustParsePrefix(cfg.PodCIDR),
		ServiceCIDR:    netip.MustParsePrefix(cfg.ServiceCIDR),
		StateDir:       filepath.Join(cfg.DataDir, "net"),
	}, runner)
	if err != nil {
		return err
	}
	if err := netEng.Preflight(ctx); err != nil {
		return err
	}

	// Ensure ClusterDNS VIP is bound on k3lo0 so local UDP :53 listener and host queries resolve cleanly.
	_, _ = runner.Run(ctx, execseam.Spec{
		Name: "ifconfig",
		Args: []string{"k3lo0", "inet", cfg.ClusterDNS + "/32", "alias"},
	})

	snap, err := SelectSnapshotter(ctx, cfg, runner)
	if err != nil {
		return err
	}
	rt := runtime.NewBackend(runtime.Config{
		NodeName: cfg.NodeName,
		HostIP:   nodeIP,
		RunDir:   cfg.RunDir,
	}, runner, oci.NewRegistryPuller(), snap, rctl.NewManager(runner), netEng)
	if err := rt.Preflight(ctx); err != nil {
		return err
	}

	restCfg, err := clientcmd.BuildConfigFromFlags("", pki.AdminKubeconfig)
	if err != nil {
		return err
	}
	kubeClient, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		return err
	}

	resolver := dns.NewResolver(cfg.ClusterDomain, "1.1.1.1:53")
	go func() {
		_ = resolver.ListenAndServe(ctx, fmt.Sprintf("%s:53", cfg.ClusterDNS))
	}()

	prov := vk.NewProvider(vk.Config{
		NodeName:      cfg.NodeName,
		NodeIP:        nodeIP,
		Architecture:  goruntime.GOARCH,
		KubeletPort:   int32(cfg.KubeletPort),
		ClusterDNS:    netip.MustParseAddr(cfg.ClusterDNS),
		ClusterDomain: cfg.ClusterDomain,
		KubeClient:    kubeClient,
	}, rt, nil)

	srv := &http.Server{
		Addr:      fmt.Sprintf("0.0.0.0:%d", cfg.KubeletPort),
		Handler:   prov.NewMux(),
		TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12},
	}
	go func() {
		<-ctx.Done()
		_ = srv.Close()
	}()
	go func() {
		_ = srv.ListenAndServeTLS(pki.KubeletServingCert, pki.KubeletServingKey)
	}()

	nodeObj := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: cfg.NodeName}}
	prov.ConfigureNode(ctx, nodeObj)
	nodeCtrl, err := node.NewNodeController(
		prov,
		nodeObj,
		kubeClient.CoreV1().Nodes(),
		node.WithNodeEnableLeaseV1(kubeClient.CoordinationV1().Leases(corev1.NamespaceNodeLease), 40),
	)
	if err != nil {
		return err
	}
	go func() {
		_ = nodeCtrl.Run(ctx)
	}()

	podInformerFactory := informers.NewSharedInformerFactoryWithOptions(
		kubeClient,
		30*time.Second,
		informers.WithTweakListOptions(func(opts *metav1.ListOptions) {
			opts.FieldSelector = fields.OneTermEqualSelector("spec.nodeName", cfg.NodeName).String()
		}),
	)
	sharedInformerFactory := informers.NewSharedInformerFactory(kubeClient, 30*time.Second)

	eb := record.NewBroadcaster()
	eb.StartRecordingToSink(&corev1client.EventSinkImpl{Interface: kubeClient.CoreV1().Events(metav1.NamespaceAll)})
	recorder := eb.NewRecorder(scheme.Scheme, corev1.EventSource{Component: "k3freebsd-kubelet", Host: cfg.NodeName})

	podCtrl, err := node.NewPodController(node.PodControllerConfig{
		PodClient:         kubeClient.CoreV1(),
		PodInformer:       podInformerFactory.Core().V1().Pods(),
		EventRecorder:     recorder,
		Provider:          prov,
		ConfigMapInformer: sharedInformerFactory.Core().V1().ConfigMaps(),
		SecretInformer:    sharedInformerFactory.Core().V1().Secrets(),
		ServiceInformer:   sharedInformerFactory.Core().V1().Services(),
	})
	if err != nil {
		return err
	}
	podInformerFactory.Start(ctx.Done())
	sharedInformerFactory.Start(ctx.Done())
	go func() {
		_ = podCtrl.Run(ctx, 4)
	}()

	pvcCtrl := provisioner.NewController(kubeClient, snap, cfg.NodeName).WithSkipEnsureStorageClass()
	go func() {
		_ = pvcCtrl.Run(ctx, 2*time.Second)
	}()

	// Reconcile bootstrap manifests against kube-apiserver and continuously sync Services/EndpointSlices -> pf + kube-dns.
	go func() {
		kubectlPath := filepath.Join(cfg.PayloadBinDir, "kubectl")
		addonRec := addons.NewReconciler(filepath.Join(cfg.DataDir, "manifests-applied"), runner, kubectlPath, pki.AdminKubeconfig)
		metricsMode := "ghcr.io/bsommers/k3freebsd-metrics-server:v0.7.2"
		if st, sErr := os.Stat(filepath.Join(cfg.PayloadBinDir, "metrics-server")); sErr == nil && !st.IsDir() {
			metricsMode = "native"
		}
		addonsApplied := false
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		for {
			if !addonsApplied {
				if _, aErr := addonRec.ApplyWithEndpoint(ctx, cfg.ClusterDNS, metricsMode, cfg.NodeIP); aErr == nil {
					addonsApplied = true
				}
			}
			_ = ReconcileServicesAndDNSOnce(ctx, kubeClient, netEng, resolver)
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()

	return nil
}
