package vk

import (
	"fmt"
	"net/netip"
	"sort"
	"strings"

	"github.com/bsommers/k3freebsd/pkg/contracts"
	corev1 "k8s.io/api/core/v1"
)

// VolumeResolver resolves external Kubernetes volume sources (ConfigMap, Secret, PVC, Projected)
// into a concrete contracts.VolumeSpec without performing direct OS calls inside pkg/vk.
type VolumeResolver func(namespace string, vol corev1.Volume) (contracts.VolumeSpec, error)

// TranslatePod converts a Kubernetes Pod specification into a contracts.PodSandboxSpec.
func TranslatePod(pod *corev1.Pod, clusterDNS netip.Addr, clusterDomain string, resolveVol VolumeResolver) (contracts.PodSandboxSpec, error) {
	if pod == nil {
		return contracts.PodSandboxSpec{}, wrapCodedErr(contracts.NewError(contracts.ErrInvalidSpec, "pod is nil", nil))
	}
	if clusterDomain == "" {
		clusterDomain = "cluster.local"
	}

	rc := contracts.RuntimeClassFreeBSD
	if pod.Spec.RuntimeClassName != nil && *pod.Spec.RuntimeClassName != "" {
		rc = contracts.RuntimeClassName(*pod.Spec.RuntimeClassName)
	}

	var grace int64 = 30
	if pod.Spec.TerminationGracePeriodSeconds != nil {
		grace = *pod.Spec.TerminationGracePeriodSeconds
	}

	var dnsServers []netip.Addr
	if clusterDNS.IsValid() {
		dnsServers = append(dnsServers, clusterDNS)
	}
	if pod.Spec.DNSConfig != nil {
		for _, ns := range pod.Spec.DNSConfig.Nameservers {
			if addr, err := netip.ParseAddr(ns); err == nil && addr != clusterDNS {
				dnsServers = append(dnsServers, addr)
			}
		}
	}

	dnsSearch := []string{
		pod.Namespace + ".svc." + clusterDomain,
		"svc." + clusterDomain,
		clusterDomain,
	}
	if pod.Spec.DNSConfig != nil && len(pod.Spec.DNSConfig.Searches) > 0 {
		dnsSearch = append(dnsSearch, pod.Spec.DNSConfig.Searches...)
	}

	spec := contracts.PodSandboxSpec{
		PodUID:                    string(pod.UID),
		Namespace:                 pod.Namespace,
		Name:                      pod.Name,
		Hostname:                  pod.Spec.Hostname,
		DNSServers:                dnsServers,
		DNSSearch:                 dnsSearch,
		RuntimeClass:              rc,
		HostNetwork:               pod.Spec.HostNetwork,
		TerminationGracePeriodSec: grace,
		Labels:                    copyStringMap(pod.Labels),
		Annotations:               copyStringMap(pod.Annotations),
	}

	for _, v := range pod.Spec.Volumes {
		switch {
		case v.EmptyDir != nil:
			vs := contracts.VolumeSpec{
				Name:         v.Name,
				Kind:         contracts.VolumeEmptyDir,
				MemoryBacked: v.EmptyDir.Medium == corev1.StorageMediumMemory,
			}
			if v.EmptyDir.SizeLimit != nil {
				vs.SizeLimitBytes = v.EmptyDir.SizeLimit.Value()
			}
			spec.Volumes = append(spec.Volumes, vs)

		case v.HostPath != nil:
			spec.Volumes = append(spec.Volumes, contracts.VolumeSpec{
				Name:           v.Name,
				Kind:           contracts.VolumeHostDirectory,
				HostSourcePath: v.HostPath.Path,
			})

		case v.DownwardAPI != nil && resolveVol == nil:
			spec.Volumes = append(spec.Volumes, buildDownwardAPIVolume(pod, v.Name, v.DownwardAPI.Items, v.DownwardAPI.DefaultMode))

		default:
			if resolveVol != nil {
				vs, err := resolveVol(pod.Namespace, v)
				if err != nil {
					return contracts.PodSandboxSpec{}, wrapCodedErr(err)
				}
				spec.Volumes = append(spec.Volumes, vs)
			}
		}
	}

	for _, ic := range pod.Spec.InitContainers {
		spec.InitContainers = append(spec.InitContainers, translateContainer(pod, ic))
	}
	for _, c := range pod.Spec.Containers {
		spec.Containers = append(spec.Containers, translateContainer(pod, c))
	}

	if err := spec.Validate(); err != nil {
		return contracts.PodSandboxSpec{}, wrapCodedErr(err)
	}
	return spec, nil
}

func translateContainer(pod *corev1.Pod, c corev1.Container) contracts.ContainerSpec {
	cs := contracts.ContainerSpec{
		Name:            c.Name,
		Image:           c.Image,
		ImagePullPolicy: string(c.ImagePullPolicy),
		Command:         append([]string(nil), c.Command...),
		Args:            append([]string(nil), c.Args...),
		WorkingDir:      c.WorkingDir,
		TTY:             c.TTY,
		Stdin:           c.Stdin,
		Env:             make(map[string]string, len(c.Env)),
	}
	if cs.ImagePullPolicy == "" {
		cs.ImagePullPolicy = string(corev1.PullIfNotPresent)
	}

	if pod.Spec.SecurityContext != nil {
		if pod.Spec.SecurityContext.RunAsUser != nil {
			uid := *pod.Spec.SecurityContext.RunAsUser
			cs.UID = &uid
		}
		if pod.Spec.SecurityContext.RunAsGroup != nil {
			gid := *pod.Spec.SecurityContext.RunAsGroup
			cs.GID = &gid
		}
	}
	if c.SecurityContext != nil {
		if c.SecurityContext.RunAsUser != nil {
			uid := *c.SecurityContext.RunAsUser
			cs.UID = &uid
		}
		if c.SecurityContext.RunAsGroup != nil {
			gid := *c.SecurityContext.RunAsGroup
			cs.GID = &gid
		}
	}

	for _, e := range c.Env {
		if e.Value != "" {
			cs.Env[e.Name] = e.Value
			continue
		}
		if e.ValueFrom != nil && e.ValueFrom.FieldRef != nil {
			if val := resolvePodFieldPath(pod, e.ValueFrom.FieldRef.FieldPath); val != "" {
				cs.Env[e.Name] = val
			}
		}
	}

	for _, vm := range c.VolumeMounts {
		cs.Mounts = append(cs.Mounts, contracts.VolumeMountSpec{
			Name:      vm.Name,
			MountPath: vm.MountPath,
			SubPath:   vm.SubPath,
			ReadOnly:  vm.ReadOnly,
		})
	}

	if cpuLim, ok := c.Resources.Limits[corev1.ResourceCPU]; ok {
		cs.Limits.MilliCPU = cpuLim.MilliValue()
	}
	if memLim, ok := c.Resources.Limits[corev1.ResourceMemory]; ok {
		cs.Limits.MemoryBytes = memLim.Value()
	}
	if ephLim, ok := c.Resources.Limits[corev1.ResourceEphemeralStorage]; ok {
		cs.Limits.EphemeralStorageBytes = ephLim.Value()
	}
	return cs
}

func buildDownwardAPIVolume(pod *corev1.Pod, name string, items []corev1.DownwardAPIVolumeFile, defaultMode *int32) contracts.VolumeSpec {
	files := make(map[string][]byte, len(items))
	modes := make(map[string]uint32, len(items))
	defMode := uint32(0o444)
	if defaultMode != nil {
		defMode = uint32(*defaultMode)
	}
	for _, item := range items {
		if item.FieldRef != nil {
			files[item.Path] = []byte(resolvePodFieldPath(pod, item.FieldRef.FieldPath))
		}
		mode := defMode
		if item.Mode != nil {
			mode = uint32(*item.Mode)
		}
		modes[item.Path] = mode
	}
	return contracts.VolumeSpec{
		Name:      name,
		Kind:      contracts.VolumeProjectedRO,
		Files:     files,
		FileModes: modes,
		ReadOnly:  true,
	}
}

func resolvePodFieldPath(pod *corev1.Pod, fieldPath string) string {
	switch fieldPath {
	case "metadata.name":
		return pod.Name
	case "metadata.namespace":
		return pod.Namespace
	case "metadata.uid":
		return string(pod.UID)
	case "spec.nodeName":
		return pod.Spec.NodeName
	case "spec.serviceAccountName":
		return pod.Spec.ServiceAccountName
	case "metadata.labels":
		return formatMapLines(pod.Labels)
	case "metadata.annotations":
		return formatMapLines(pod.Annotations)
	default:
		if strings.HasPrefix(fieldPath, "metadata.labels['") && strings.HasSuffix(fieldPath, "']") {
			k := strings.TrimSuffix(strings.TrimPrefix(fieldPath, "metadata.labels['"), "']")
			return pod.Labels[k]
		}
		if strings.HasPrefix(fieldPath, "metadata.annotations['") && strings.HasSuffix(fieldPath, "']") {
			k := strings.TrimSuffix(strings.TrimPrefix(fieldPath, "metadata.annotations['"), "']")
			return pod.Annotations[k]
		}
		return ""
	}
}

func formatMapLines(m map[string]string) string {
	if len(m) == 0 {
		return ""
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for i, k := range keys {
		if i > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "%s=%q", k, m[k])
	}
	return b.String()
}

func copyStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
