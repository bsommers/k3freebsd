# `k3freebsd` Visual Diagram Catalog

This directory contains multi-format architecture, execution-flow, lifecycle, storage, and networking diagrams for `k3freebsd`.

## Diagram Inventory

| Format | File | Scope |
| :--- | :--- | :--- |
| **ASCII Plain Text** | [ascii_architecture.txt](ascii_architecture.txt) | (a) Full Node & Control Plane Stack, (b) FreeBSD `pf` + `k3lo0` + `k3fbsd0` VNET Packet Paths (`Pod->ClusterIP`, `Host->ClusterIP`, `Hairpin`, `NodePort`), (c) ZFS `ChainID` CoW Layer & PVC Dataset Hierarchy |
| **Mermaid Flowchart** | [architecture.mmd](architecture.mmd) | End-to-end component topology across `cmd/k3freebsd` and `pkg/` subsystems |
| **Mermaid Sequence** | [execution_flow.mmd](execution_flow.mmd) | Pod creation, `ocijail` + `VNET` + `rctl` wiring, `Service`/`EndpointSlice` reconciliation, and 6-step panic-safe teardown |
| **Mermaid State** | [pod_vnet_lifecycle.mmd](pod_vnet_lifecycle.mmd) | Pod sandbox, `VNET` `epair`, and `rctl`/ZFS lifecycle state transitions |
| **draw.io XML** | [architecture.drawio](architecture.drawio) | Swimlane component architecture (`Clients`, `Control Plane & VK`, `Runtime & Storage`, `FreeBSD Kernel & Network`) |
| **draw.io XML** | [execution_flow.drawio](execution_flow.drawio) | Swimlane request/reconciliation flows for Pod scheduling, K8s API streaming (`:10250`), and `ClusterIP`/`NodePort` reconciliation |
| **draw.io XML** | [storage_and_network.drawio](storage_and_network.drawio) | Dual-domain diagram detailing ZFS `ChainID` CoW + PVC datasets and `pf`/`k3lo0`/`k3fbsd0` packet paths |

---

## Viewing & Rendering Instructions

### 1. ASCII Schematics (`.txt`)
View directly in any terminal or pager:
```sh
cat docs/diagrams/ascii_architecture.txt
```

### 2. Mermaid Diagrams (`.mmd`)
- Rendered natively in GitHub/GitLab Markdown previews and Mermaid-enabled editors.
- Render locally to SVG/PNG with `@mermaid-js/mermaid-cli`:
```sh
npx @mermaid-js/mermaid-cli -i docs/diagrams/architecture.mmd -o architecture.svg
```

### 3. Native draw.io Diagrams (`.drawio`)
- Open directly in **draw.io Desktop**, **diagrams.net** (`File -> Open from -> Device`), or the **VS Code Draw.io Integration** extension.
- Validate XML well-formedness locally:
```sh
python3 -c "import xml.etree.ElementTree as ET, glob; [ET.parse(f) for f in glob.glob('docs/diagrams/*.drawio')]"
```
