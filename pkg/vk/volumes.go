package vk

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"

	"github.com/bsommers/k3freebsd/pkg/contracts"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// NewK8sVolumeResolver resolves ConfigMap, Secret, Projected, and Local PVC volumes via client-go.
func NewK8sVolumeResolver(ctx context.Context, client kubernetes.Interface, pod *corev1.Pod) VolumeResolver {
	return func(namespace string, vol corev1.Volume) (contracts.VolumeSpec, error) {
		if client == nil {
			return contracts.VolumeSpec{}, contracts.NewError(contracts.ErrPrerequisite, "kubernetes client required to resolve volume "+vol.Name, nil)
		}
		switch {
		case vol.ConfigMap != nil:
			return resolveConfigMapVolume(ctx, client, namespace, vol.Name, vol.ConfigMap)
		case vol.Secret != nil:
			return resolveSecretVolume(ctx, client, namespace, vol.Name, vol.Secret)
		case vol.DownwardAPI != nil && pod != nil:
			return buildDownwardAPIVolume(pod, vol.Name, vol.DownwardAPI.Items, vol.DownwardAPI.DefaultMode), nil
		case vol.Projected != nil:
			return resolveProjectedVolume(ctx, client, pod, namespace, vol.Name, vol.Projected)
		case vol.PersistentVolumeClaim != nil:
			return resolvePVCVolume(ctx, client, namespace, vol.Name, vol.PersistentVolumeClaim)
		default:
			return contracts.VolumeSpec{}, contracts.NewError(contracts.ErrUnsupported, "unsupported volume source for "+vol.Name, nil)
		}
	}
}

func resolveConfigMapVolume(ctx context.Context, client kubernetes.Interface, namespace, volName string, src *corev1.ConfigMapVolumeSource) (contracts.VolumeSpec, error) {
	optional := src.Optional != nil && *src.Optional
	cm, err := client.CoreV1().ConfigMaps(namespace).Get(ctx, src.Name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) && optional {
			return contracts.VolumeSpec{
				Name:     volName,
				Kind:     contracts.VolumeProjectedRO,
				Files:    map[string][]byte{},
				ReadOnly: true,
			}, nil
		}
		return contracts.VolumeSpec{}, contracts.NewError(contracts.ErrNotFound, "configmap "+src.Name+" not found", err)
	}

	defMode := uint32(0o444)
	if src.DefaultMode != nil {
		defMode = uint32(*src.DefaultMode)
	}
	files, modes, err := projectKeyItems(cm.Data, cm.BinaryData, src.Items, defMode, optional)
	if err != nil {
		return contracts.VolumeSpec{}, err
	}
	return contracts.VolumeSpec{
		Name:      volName,
		Kind:      contracts.VolumeProjectedRO,
		Files:     files,
		FileModes: modes,
		ReadOnly:  true,
	}, nil
}

func resolveSecretVolume(ctx context.Context, client kubernetes.Interface, namespace, volName string, src *corev1.SecretVolumeSource) (contracts.VolumeSpec, error) {
	optional := src.Optional != nil && *src.Optional
	sec, err := client.CoreV1().Secrets(namespace).Get(ctx, src.SecretName, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) && optional {
			return contracts.VolumeSpec{
				Name:         volName,
				Kind:         contracts.VolumeProjectedRO,
				Files:        map[string][]byte{},
				ReadOnly:     true,
				MemoryBacked: true,
			}, nil
		}
		return contracts.VolumeSpec{}, contracts.NewError(contracts.ErrNotFound, "secret "+src.SecretName+" not found", err)
	}

	defMode := uint32(0o400)
	if src.DefaultMode != nil {
		defMode = uint32(*src.DefaultMode)
	}
	files, modes, err := projectKeyItems(sec.StringData, sec.Data, src.Items, defMode, optional)
	if err != nil {
		return contracts.VolumeSpec{}, err
	}
	return contracts.VolumeSpec{
		Name:         volName,
		Kind:         contracts.VolumeProjectedRO,
		Files:        files,
		FileModes:    modes,
		ReadOnly:     true,
		MemoryBacked: true,
	}, nil
}

func resolveProjectedVolume(ctx context.Context, client kubernetes.Interface, pod *corev1.Pod, namespace, volName string, src *corev1.ProjectedVolumeSource) (contracts.VolumeSpec, error) {
	defMode := uint32(0o444)
	if src.DefaultMode != nil {
		defMode = uint32(*src.DefaultMode)
	}
	files := make(map[string][]byte)
	modes := make(map[string]uint32)
	memBacked := false

	for _, p := range src.Sources {
		switch {
		case p.ConfigMap != nil:
			optional := p.ConfigMap.Optional != nil && *p.ConfigMap.Optional
			cm, err := client.CoreV1().ConfigMaps(namespace).Get(ctx, p.ConfigMap.Name, metav1.GetOptions{})
			if err != nil {
				if apierrors.IsNotFound(err) && optional {
					continue
				}
				return contracts.VolumeSpec{}, contracts.NewError(contracts.ErrNotFound, "projected configmap "+p.ConfigMap.Name+" not found", err)
			}
			f, m, err := projectKeyItems(cm.Data, cm.BinaryData, p.ConfigMap.Items, defMode, optional)
			if err != nil {
				return contracts.VolumeSpec{}, err
			}
			for k, v := range f {
				files[k] = v
				modes[k] = m[k]
			}

		case p.Secret != nil:
			memBacked = true
			optional := p.Secret.Optional != nil && *p.Secret.Optional
			sec, err := client.CoreV1().Secrets(namespace).Get(ctx, p.Secret.Name, metav1.GetOptions{})
			if err != nil {
				if apierrors.IsNotFound(err) && optional {
					continue
				}
				return contracts.VolumeSpec{}, contracts.NewError(contracts.ErrNotFound, "projected secret "+p.Secret.Name+" not found", err)
			}
			f, m, err := projectKeyItems(sec.StringData, sec.Data, p.Secret.Items, defMode, optional)
			if err != nil {
				return contracts.VolumeSpec{}, err
			}
			for k, v := range f {
				files[k] = v
				modes[k] = m[k]
			}

		case p.DownwardAPI != nil && pod != nil:
			d := buildDownwardAPIVolume(pod, volName, p.DownwardAPI.Items, src.DefaultMode)
			for k, v := range d.Files {
				files[k] = v
				modes[k] = d.FileModes[k]
			}
		}
	}

	return contracts.VolumeSpec{
		Name:         volName,
		Kind:         contracts.VolumeProjectedRO,
		Files:        files,
		FileModes:    modes,
		ReadOnly:     true,
		MemoryBacked: memBacked,
	}, nil
}

func resolvePVCVolume(ctx context.Context, client kubernetes.Interface, namespace, volName string, src *corev1.PersistentVolumeClaimVolumeSource) (contracts.VolumeSpec, error) {
	pvc, err := client.CoreV1().PersistentVolumeClaims(namespace).Get(ctx, src.ClaimName, metav1.GetOptions{})
	if err != nil {
		return contracts.VolumeSpec{}, contracts.NewError(contracts.ErrNotFound, "pvc "+src.ClaimName+" not found", err)
	}
	if pvc.Spec.VolumeName == "" {
		return contracts.VolumeSpec{}, contracts.NewError(contracts.ErrStorageSetup, "pvc "+src.ClaimName+" is not bound to a PersistentVolume", nil)
	}
	pv, err := client.CoreV1().PersistentVolumes().Get(ctx, pvc.Spec.VolumeName, metav1.GetOptions{})
	if err != nil {
		return contracts.VolumeSpec{}, contracts.NewError(contracts.ErrNotFound, "pv "+pvc.Spec.VolumeName+" not found", err)
	}

	var hostPath string
	switch {
	case pv.Spec.Local != nil:
		hostPath = pv.Spec.Local.Path
	case pv.Spec.HostPath != nil:
		hostPath = pv.Spec.HostPath.Path
	default:
		return contracts.VolumeSpec{}, contracts.NewError(contracts.ErrUnsupported, "pv "+pv.Name+" has neither Local nor HostPath volume source", nil)
	}

	var capBytes int64
	if qty, ok := pv.Spec.Capacity[corev1.ResourceStorage]; ok {
		capBytes = qty.Value()
	}
	return contracts.VolumeSpec{
		Name:           volName,
		Kind:           contracts.VolumeZFSLocalPVC,
		HostSourcePath: hostPath,
		SizeLimitBytes: capBytes,
		ReadOnly:       src.ReadOnly,
	}, nil
}

func projectKeyItems(strData map[string]string, binData map[string][]byte, items []corev1.KeyToPath, defMode uint32, optional bool) (map[string][]byte, map[string]uint32, error) {
	combined := make(map[string][]byte, len(strData)+len(binData))
	for k, v := range binData {
		cp := make([]byte, len(v))
		copy(cp, v)
		combined[k] = cp
	}
	for k, v := range strData {
		combined[k] = []byte(v)
	}

	files := make(map[string][]byte)
	modes := make(map[string]uint32)
	if len(items) == 0 {
		for k, v := range combined {
			files[k] = v
			modes[k] = defMode
		}
		return files, modes, nil
	}

	for _, item := range items {
		val, ok := combined[item.Key]
		if !ok {
			if optional {
				continue
			}
			return nil, nil, contracts.NewError(contracts.ErrInvalidSpec, "missing key "+item.Key+" in projected volume", nil)
		}
		mode := defMode
		if item.Mode != nil {
			mode = uint32(*item.Mode)
		}
		files[item.Path] = val
		modes[item.Path] = mode
	}
	return files, modes, nil
}

type dockerConfigJSON struct {
	Auths map[string]dockerAuthEntry `json:"auths"`
}

type dockerAuthEntry struct {
	Username string `json:"username"`
	Password string `json:"password"`
	Auth     string `json:"auth"`
}

// ResolvePullSecrets extracts OCI registry credentials from a Pod's imagePullSecrets.
func ResolvePullSecrets(ctx context.Context, client kubernetes.Interface, pod *corev1.Pod) ([]contracts.RegistryAuth, error) {
	if client == nil || pod == nil || len(pod.Spec.ImagePullSecrets) == 0 {
		return nil, nil
	}
	var out []contracts.RegistryAuth
	for _, ref := range pod.Spec.ImagePullSecrets {
		if ref.Name == "" {
			continue
		}
		sec, err := client.CoreV1().Secrets(pod.Namespace).Get(ctx, ref.Name, metav1.GetOptions{})
		if err != nil {
			return nil, contracts.NewError(contracts.ErrNotFound, "imagePullSecret "+ref.Name+" not found", err)
		}
		if raw, ok := sec.Data[corev1.DockerConfigJsonKey]; ok {
			var parsed dockerConfigJSON
			if err := json.Unmarshal(raw, &parsed); err != nil {
				return nil, contracts.NewError(contracts.ErrInvalidSpec, "invalid dockerconfigjson in secret "+ref.Name, err)
			}
			out = append(out, decodeDockerAuthMap(parsed.Auths)...)
			continue
		}
		if raw, ok := sec.Data[corev1.DockerConfigKey]; ok {
			var auths map[string]dockerAuthEntry
			if err := json.Unmarshal(raw, &auths); err != nil {
				return nil, contracts.NewError(contracts.ErrInvalidSpec, "invalid dockercfg in secret "+ref.Name, err)
			}
			out = append(out, decodeDockerAuthMap(auths)...)
		}
	}
	return out, nil
}

func decodeDockerAuthMap(auths map[string]dockerAuthEntry) []contracts.RegistryAuth {
	out := make([]contracts.RegistryAuth, 0, len(auths))
	for server, entry := range auths {
		user := entry.Username
		pass := entry.Password
		if user == "" && pass == "" && entry.Auth != "" {
			if decoded, err := base64.StdEncoding.DecodeString(entry.Auth); err == nil {
				if u, p, ok := strings.Cut(string(decoded), ":"); ok {
					user = u
					pass = p
				}
			}
		}
		out = append(out, contracts.RegistryAuth{
			Server:   server,
			Username: user,
			Password: pass,
			Auth:     entry.Auth,
		})
	}
	return out
}
