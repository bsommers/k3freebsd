package oci

import (
	"context"
	"encoding/base64"
	"io"
	"strings"

	"github.com/bsommers/k3freebsd/pkg/contracts"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

type PulledLayer struct {
	DiffID  string
	ChainID string
	Open    func() (io.ReadCloser, error)
}

type PulledImage struct {
	Reference  string
	Digest     string
	OS         string
	Arch       string
	Entrypoint []string
	Cmd        []string
	Env        []string
	WorkingDir string
	Layers     []PulledLayer
}

type ImagePuller interface {
	Pull(ctx context.Context, refStr, targetOS, targetArch string, secrets []contracts.RegistryAuth) (*PulledImage, error)
}

type RegistryPuller struct {
	extraRemoteOpts []remote.Option
	refOpts         []name.Option
}

func NewRegistryPuller() *RegistryPuller { return &RegistryPuller{} }

func NewRegistryPullerWithOptions(refOpts []name.Option, remoteOpts ...remote.Option) *RegistryPuller {
	return &RegistryPuller{
		extraRemoteOpts: remoteOpts,
		refOpts:         refOpts,
	}
}

func selectAuthenticator(registryHost string, secrets []contracts.RegistryAuth) authn.Authenticator {
	normalize := func(s string) string {
		s = strings.TrimSpace(s)
		s = strings.TrimPrefix(s, "https://")
		s = strings.TrimPrefix(s, "http://")
		if idx := strings.IndexByte(s, '/'); idx >= 0 {
			s = s[:idx]
		}
		return s
	}
	toBasic := func(sec contracts.RegistryAuth) authn.Authenticator {
		if sec.Username != "" {
			return &authn.Basic{Username: sec.Username, Password: sec.Password}
		}
		if sec.Auth != "" {
			if raw, err := base64.StdEncoding.DecodeString(sec.Auth); err == nil {
				if u, p, ok := strings.Cut(string(raw), ":"); ok {
					return &authn.Basic{Username: u, Password: p}
				}
			}
		}
		return nil
	}

	var fallback authn.Authenticator
	for _, sec := range secrets {
		auth := toBasic(sec)
		if auth == nil {
			continue
		}
		if sec.Server != "" && normalize(sec.Server) == normalize(registryHost) {
			return auth
		}
		if fallback == nil {
			fallback = auth
		}
	}
	return fallback
}

func (p *RegistryPuller) Pull(ctx context.Context, refStr, targetOS, targetArch string, secrets []contracts.RegistryAuth) (*PulledImage, error) {
	if strings.TrimSpace(refStr) == "" {
		return nil, contracts.NewError(contracts.ErrInvalidSpec, "image reference is required", nil)
	}
	ref, err := name.ParseReference(refStr, p.refOpts...)
	if err != nil {
		return nil, contracts.NewError(contracts.ErrInvalidSpec, "invalid image reference "+refStr, err)
	}
	opts := []remote.Option{
		remote.WithContext(ctx),
		remote.WithPlatform(v1.Platform{OS: targetOS, Architecture: targetArch}),
	}
	if auth := selectAuthenticator(ref.Context().RegistryStr(), secrets); auth != nil {
		opts = append(opts, remote.WithAuth(auth))
	}
	opts = append(opts, p.extraRemoteOpts...)

	img, err := remote.Image(ref, opts...)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "no child with platform") {
			return nil, contracts.NewError(contracts.ErrPlatformMismatch, "no manifest matching "+targetOS+"/"+targetArch, err)
		}
		return nil, contracts.NewError(contracts.ErrImagePull, "failed pulling "+refStr, err)
	}
	cfgFile, err := img.ConfigFile()
	if err != nil {
		return nil, contracts.NewError(contracts.ErrImagePull, "failed reading image config", err)
	}
	if targetOS != "" && cfgFile.OS != "" && cfgFile.OS != targetOS {
		return nil, contracts.NewError(contracts.ErrPlatformMismatch, "image OS "+cfgFile.OS+" does not match "+targetOS, nil)
	}
	if targetArch != "" && cfgFile.Architecture != "" && cfgFile.Architecture != targetArch {
		return nil, contracts.NewError(contracts.ErrPlatformMismatch, "image arch "+cfgFile.Architecture+" does not match "+targetArch, nil)
	}
	digest, err := img.Digest()
	if err != nil {
		return nil, contracts.NewError(contracts.ErrImagePull, "failed reading digest", err)
	}
	layers, err := img.Layers()
	if err != nil {
		return nil, contracts.NewError(contracts.ErrImagePull, "failed listing layers", err)
	}
	diffIDs := make([]string, len(layers))
	for i, l := range layers {
		d, err := l.DiffID()
		if err != nil {
			return nil, contracts.NewError(contracts.ErrImagePull, "layer diffID error", err)
		}
		diffIDs[i] = d.String()
	}
	chainIDs := ChainIDs(diffIDs)
	pulledLayers := make([]PulledLayer, len(layers))
	for i, l := range layers {
		layer := l
		pulledLayers[i] = PulledLayer{
			DiffID:  diffIDs[i],
			ChainID: chainIDs[i],
			Open:    layer.Uncompressed,
		}
	}
	return &PulledImage{
		Reference:  refStr,
		Digest:     digest.String(),
		OS:         cfgFile.OS,
		Arch:       cfgFile.Architecture,
		Entrypoint: cfgFile.Config.Entrypoint,
		Cmd:        cfgFile.Config.Cmd,
		Env:        cfgFile.Config.Env,
		WorkingDir: cfgFile.Config.WorkingDir,
		Layers:     pulledLayers,
	}, nil
}
