package ocijail

import "encoding/json"

type MountEntry struct {
	Destination string   `json:"destination"`
	Type        string   `json:"type"`
	Source      string   `json:"source"`
	Options     []string `json:"options,omitempty"`
	ReadOnly    bool     `json:"-"`
}

type HookEntry struct {
	Path    string   `json:"path"`
	Args    []string `json:"args,omitempty"`
	Env     []string `json:"env,omitempty"`
	Timeout int      `json:"timeout,omitempty"`
}

type HooksConfig struct {
	CreateRuntime []HookEntry `json:"createRuntime,omitempty"`
	Poststop      []HookEntry `json:"poststop,omitempty"`
}

type BundleInput struct {
	Hostname    string
	RootfsPath  string
	ReadonlyFS  bool
	Terminal    bool
	Cwd         string
	UID         int64
	GID         int64
	Args        []string
	Env         []string
	VNetNew     bool
	ParentJail  string
	LinuxABI    bool
	ExtraMounts []MountEntry
	Hooks       *HooksConfig
}

func BuildBundleConfig(in BundleInput) ([]byte, error) {
	cwd := in.Cwd
	if cwd == "" {
		cwd = "/"
	}
	mounts := []MountEntry{
		{
			Destination: "/dev",
			Type:        "devfs",
			Source:      "devfs",
			Options:     []string{"ruleset=4", "rule=path shm unhide mode 1777"},
		},
		{
			Destination: "/dev/fd",
			Type:        "fdescfs",
			Source:      "fdesc",
		},
		{
			Destination: "/tmp",
			Type:        "tmpfs",
			Source:      "tmpfs",
		},
	}
	if in.LinuxABI {
		mounts = append(mounts,
			MountEntry{Destination: "/proc", Type: "linprocfs", Source: "proc"},
			MountEntry{Destination: "/sys", Type: "linsysfs", Source: "sys"},
			MountEntry{Destination: "/dev/shm", Type: "tmpfs", Source: "shm"},
		)
	}
	for _, m := range in.ExtraMounts {
		entryType := m.Type
		if entryType == "" {
			entryType = "nullfs"
		}
		entry := MountEntry{
			Destination: m.Destination,
			Type:        entryType,
			Source:      m.Source,
			Options:     append([]string(nil), m.Options...),
		}
		if m.ReadOnly {
			entry.Options = append(entry.Options, "ro")
		}
		mounts = append(mounts, entry)
	}

	annotations := map[string]string{
		"org.freebsd.jail.allow.raw_sockets": "true",
	}
	if in.VNetNew {
		annotations["org.freebsd.jail.vnet"] = "new"
	} else {
		annotations["org.freebsd.jail.vnet"] = "inherit"
	}
	if in.ParentJail != "" {
		annotations["org.freebsd.parentJail"] = in.ParentJail
	}

	doc := map[string]any{
		"ociVersion": "1.0.2",
		"hostname":   in.Hostname,
		"root": map[string]any{
			"path":     in.RootfsPath,
			"readonly": in.ReadonlyFS,
		},
		"process": map[string]any{
			"terminal": in.Terminal,
			"user": map[string]any{
				"uid": in.UID,
				"gid": in.GID,
			},
			"args": in.Args,
			"env":  in.Env,
			"cwd":  cwd,
		},
		"mounts":      mounts,
		"annotations": annotations,
	}
	if in.Hooks != nil && (len(in.Hooks.CreateRuntime) > 0 || len(in.Hooks.Poststop) > 0) {
		doc["hooks"] = in.Hooks
	}
	return json.MarshalIndent(doc, "", "  ")
}
