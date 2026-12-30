# k3freebsd Documentation Hub

Welcome to the `k3freebsd` documentation index. Use the guides below based on your role and task.

---

## Core Documentation

| Document | Audience | Summary |
| :--- | :--- | :--- |
| [Purpose & Scope](purpose.md) | Everyone | Project goals, non-goals, and FreeBSD-native Kubernetes rationale |
| [Architecture](architecture.md) | Operators, Contributors | Subsystem architecture, ADRs (`k3lo0`, `pf` anchors, `ocijail`, ZFS `ChainID`), and data flows |
| [User Guide](user-guide.md) | Kubernetes Users, FreeBSD Admins | How Kubernetes objects map to FreeBSD primitives, `RuntimeClass`es, storage, networking, DNS, metrics, and `k9s` |
| [Running & Operations](running.md) | Operators | Prerequisites, cross-compilation, server flags, filesystem layout, health checks, and shutdown |
| [How-To Recipes](how-to.md) | Operators, Developers | 7 step-by-step recipes (Pods, PVCs, Services, `k9s`, UFS/sparse ZFS, kernel inspection, teardown) + troubleshooting matrix |
| [Developer Guide](developer-guide.md) | Contributors | Package structure, `pkg/execseam` testing model, cross-OS compile gates, and `scripts/verify.sh` |
| [AI Agent Guide](ai-agent-guide.md) | Coding Agents | Repo conventions, disjoint ownership rules, local verification gates, and safety constraints |
| [Diagrams](diagrams/README.md) | Everyone | Visual architecture, networking, storage lifecycle, and teardown sequence diagrams |

---

## Engineering Context & Plans

| Document | Summary |
| :--- | :--- |
| [Master Architecture & Contracts](plans/00-MASTER-ARCHITECTURE-AND-CONTRACTS.md) | Frozen cross-track interfaces (`pkg/contracts`, `pkg/execseam`), milestone exit gates (`M1`/`M2`), and threat model |
| [Track A Plan](plans/01-TRACK-A-CONTROL-PLANE-AND-CLI.md) | CLI, config, PKI, process supervisor, DNS resolver, bootstrap manifests, and `doctor` |
| [Track B Plan](plans/02-TRACK-B-RUNTIME-OCIJAIL-ZFS-RCTL.md) | OCI image puller, ZFS/UFS snapshotter, `rctl`, `ocijail` bundle/PTY console, and 6-step teardown |
| [Track C Plan](plans/03-TRACK-C-FREEBSD-NET-VNET-PF.md) | Pod IPAM, `k3fbsd0` bridge, `k3lo0` loopback clone, VNET `epair`, and `pf` anchor compiler |
| [Track D Plan](plans/04-TRACK-D-VKPROVIDER-STREAMING-AND-ALPHA-HARNESS.md) | Virtual-Kubelet provider, SPDY/WebSocket streams, `/stats/summary`, `zfs-local` PVC controller, and Alpha E2E |
| [Track E Plan (M2 Roadmap)](plans/05-TRACK-E-MVP-MESH-NETPOL-MULTI-RUNTIME.md) | Multi-node `agent` + `if_wg` mesh, `pf` `NetworkPolicy` + `HelmChart` + `rc.d`, and `linux`/`vm` runtimes |
| [Research Report](RESEARCH_REPORT.md) | Kernel & upstream compatibility audit for FreeBSD 14.3/15.x, `ocijail`, `kine`, and `pf` |
| [Checkpoint](CHECKPOINT.md) | Current implementation status and verification history |
