package config_test

import (
	"context"
	"testing"

	"github.com/bsommers/k3freebsd/pkg/config"
	"github.com/bsommers/k3freebsd/pkg/contracts"
	"github.com/bsommers/k3freebsd/pkg/execseam"
)

func TestDefaultServerConfigValidates(t *testing.T) {
	cfg := config.DefaultServerConfig()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("default config invalid: %v", err)
	}
	if cfg.APIServerPort != 6444 || cfg.KinePort != 2379 || cfg.KubeletPort != 10250 {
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

func TestServerConfigBoundariesAndNegatives(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(*config.ServerConfig)
		wantOK  bool
		errCode contracts.ErrorCode
	}{
		{
			name: "min and max port boundaries",
			mutate: func(c *config.ServerConfig) {
				c.APIServerPort = 1
				c.KinePort = 65535
				c.KubeletPort = 10250
			},
			wantOK: true,
		},
		{
			name: "explicit zfs and ufs storage drivers",
			mutate: func(c *config.ServerConfig) {
				c.StorageDriver = "zfs"
			},
			wantOK: true,
		},
		{
			name: "empty data-dir",
			mutate: func(c *config.ServerConfig) {
				c.DataDir = "   "
			},
			errCode: contracts.ErrInvalidSpec,
		},
		{
			name: "empty payload-bin-dir",
			mutate: func(c *config.ServerConfig) {
				c.PayloadBinDir = ""
			},
			errCode: contracts.ErrInvalidSpec,
		},
		{
			name: "invalid cluster-domain with slash",
			mutate: func(c *config.ServerConfig) {
				c.ClusterDomain = "bad/domain"
			},
			errCode: contracts.ErrInvalidSpec,
		},
		{
			name: "invalid bind-address",
			mutate: func(c *config.ServerConfig) {
				c.BindAddress = "not-an-ip"
			},
			errCode: contracts.ErrInvalidSpec,
		},
		{
			name: "invalid node-ip",
			mutate: func(c *config.ServerConfig) {
				c.NodeIP = "999.999.999.999"
			},
			errCode: contracts.ErrInvalidSpec,
		},
		{
			name: "port zero rejected",
			mutate: func(c *config.ServerConfig) {
				c.APIServerPort = 0
			},
			errCode: contracts.ErrInvalidSpec,
		},
		{
			name: "port > 65535 rejected",
			mutate: func(c *config.ServerConfig) {
				c.KinePort = 70000
			},
			errCode: contracts.ErrInvalidSpec,
		},
		{
			name: "duplicate ports rejected",
			mutate: func(c *config.ServerConfig) {
				c.KinePort = c.APIServerPort
			},
			errCode: contracts.ErrInvalidSpec,
		},
		{
			name: "invalid pod-cidr",
			mutate: func(c *config.ServerConfig) {
				c.PodCIDR = "10.42.0.0"
			},
			errCode: contracts.ErrInvalidSpec,
		},
		{
			name: "node-pod-cidr outside pod-cidr",
			mutate: func(c *config.ServerConfig) {
				c.NodePodCIDR = "192.168.1.0/24"
			},
			errCode: contracts.ErrInvalidSpec,
		},
		{
			name: "node-pod-cidr broader than pod-cidr",
			mutate: func(c *config.ServerConfig) {
				c.PodCIDR = "10.42.0.0/24"
				c.NodePodCIDR = "10.42.0.0/16"
			},
			errCode: contracts.ErrInvalidSpec,
		},
		{
			name: "invalid service-cidr",
			mutate: func(c *config.ServerConfig) {
				c.ServiceCIDR = "garbage"
			},
			errCode: contracts.ErrInvalidSpec,
		},
		{
			name: "cluster-dns outside service-cidr",
			mutate: func(c *config.ServerConfig) {
				c.ClusterDNS = "10.44.0.10"
			},
			errCode: contracts.ErrInvalidSpec,
		},
		{
			name: "unsupported storage-driver",
			mutate: func(c *config.ServerConfig) {
				c.StorageDriver = "btrfs"
			},
			errCode: contracts.ErrInvalidSpec,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.DefaultServerConfig()
			tc.mutate(&cfg)
			err := cfg.Validate()
			if tc.wantOK {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if !contracts.HasCode(err, tc.errCode) {
				t.Fatalf("got err=%v, want code %s", err, tc.errCode)
			}
		})
	}
}

func TestResolveNetworkDefaultsAutoDetectsExtIfAndNodeIP(t *testing.T) {
	fake := execseam.NewFakeRunner()
	fake.On("route", []string{"-n", "get", "default"}, execseam.Result{
		Stdout: "   route to: 0.0.0.0\n  interface: vtnet0\n",
	})
	fake.On("ifconfig", []string{"vtnet0", "inet"}, execseam.Result{
		Stdout: "\tinet 10.0.2.15 netmask 0xffffff00 broadcast 10.0.2.255\n",
	})

	cfg := config.DefaultServerConfig()
	config.ResolveNetworkDefaults(context.Background(), fake, &cfg)
	if cfg.ExtInterface != "vtnet0" || cfg.NodeIP != "10.0.2.15" {
		t.Fatalf("got extIf=%q nodeIP=%q, want vtnet0 / 10.0.2.15", cfg.ExtInterface, cfg.NodeIP)
	}
}
