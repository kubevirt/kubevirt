# NVIDIA VFIO GPU DRA for KubeVirt e2e

Configures a `kind-*` cluster on a GPU host and installs
[dra-driver-nvidia-gpu](https://github.com/kubernetes-sigs/dra-driver-nvidia-gpu)
with `PassthroughSupport` and `DeviceMetadata` enabled so KubeVirt's
`DRA-VFIO-GPU` e2e tests (`vfio.gpu.nvidia.com` `DeviceClass`) can run against
real physical NVIDIA GPUs.

## Contents

| File | Purpose |
| ---- | ------- |
| `setup_nvidia_runtime.sh` | Sourced by `kind/common.sh` during `cluster-up`/`cluster-down`: configures an isolated `nvidia-container-runtime` for podman (never modifying `/etc/nvidia-container-runtime/config.toml`), appends GPU/host/VFIO `extraMounts` to `kind.yaml`, snapshots initial NVIDIA PCI driver bindings, and restores all host state on `cluster-down` |
| `install_dra_driver_nvidia_gpu.sh` | Invoked by `cluster-up/up.sh`: prepares kind nodes for VFIO (`/sys` rw, `/dev/vfio/vfio`), labels GPU nodes, detects `nvidiaDriverRoot`, installs the Helm chart, and waits for `vfio.gpu.nvidia.com` and VFIO `ResourceSlices` |

## Prerequisites

- A bare-metal host with at least one physical NVIDIA GPU, IOMMU enabled, and
  the NVIDIA driver installed (directly on the host or via GPU Operator under
  `/run/nvidia/driver`).
- Inside a privileged CI container, mount the host root filesystem at `/host`
  (or set `HOST_ROOT`) and `/dev/vfio` if present.
- Kubernetes 1.35+ `kind-*` provider (`kind-1.36`, `kind-1.37`, etc.) where
  `resource.k8s.io/v1` DRA is enabled by default.
- Host tools: `podman` or `docker`, `curl`, and `helm` (downloaded on demand by
  `hack/ensure_helm.sh` if missing).

## Running with `cluster-up`

```bash
export KUBEVIRT_PROVIDER=kind-1.37
export KUBEVIRT_NUM_NODES=1
export KUBEVIRT_USE_DRA_VFIO_GPU=true

make cluster-up
```

`KUBEVIRT_USE_DRA_VFIO_GPU=true` is the single switch:

1. `cluster-up/cluster/kind/common.sh` appends `/var/run/nvidia-container-devices/all`,
   `/host`, and `/dev/vfio` to `kind.yaml` and configures podman's NVIDIA
   container runtime before `kind create cluster` (falling back cleanly to the
   default OCI runtime if the runtime smoke test fails).
2. `cluster-up/up.sh` runs `install_dra_driver_nvidia_gpu.sh` after the provider
   and registry proxy are ready, remounts `/sys` read-write in the kind node,
   labels GPU nodes with `nvidia.com/gpu.present=true`, auto-detects
   `nvidiaDriverRoot`, installs `dra-driver-nvidia-gpu`, and waits until VFIO
   devices are published in `gpu.nvidia.com` `ResourceSlices`.
3. `make cluster-down` deletes any remaining VMIs and `ResourceClaims` before
   deleting the cluster, rebinds any NVIDIA GPU left on `vfio-pci` back to its
   original host driver, and removes the isolated `.dra-vfio-gpu` state
   directory.

## Configuration

| Variable | Default | Purpose |
| -------- | ------- | ------- |
| `KUBEVIRT_USE_DRA_VFIO_GPU` | `false` | Enables GPU runtime/mount setup and installs `dra-driver-nvidia-gpu` during `make cluster-up` |
| `HOST_ROOT` | `/host` (if present, else `/`) | Host root filesystem path used to detect host NVIDIA driver libraries and mounted read-only at `/host` inside kind nodes |
| `GPU_NODES` | all cluster nodes | Space-separated node names to prepare for VFIO and label with `nvidia.com/gpu.present=true` |
| `DRA_DRIVER_CHART` | `oci://registry.k8s.io/dra-driver-nvidia/charts/dra-driver-nvidia-gpu` | Helm chart reference |
| `DRA_DRIVER_REPO_URL` | `""` | Helm repo URL (only for non-OCI charts) |
| `DRA_DRIVER_VERSION` | `0.5.1` | Helm chart version (empty for latest) |
| `DRA_DRIVER_RELEASE` | `dra-driver-nvidia-gpu` | Helm release name |
| `DRA_DRIVER_NAMESPACE` | `dra-driver-nvidia-gpu` | Namespace for the DRA driver |
| `DRA_DRIVER_ROOT` | auto-detected | `nvidiaDriverRoot` value as seen from inside the node (`/`, `/host`, `/host/run/nvidia/driver`, etc.) |
| `DRA_DRIVER_NAME` | `gpu.nvidia.com` | DRA driver name (`spec.driver`) to wait for in `ResourceSlices` |
| `DRA_DEVICE_CLASS` | `vfio.gpu.nvidia.com` | VFIO GPU `DeviceClass` expected from the chart |
| `DRA_DRIVER_HELM_ARGS` | `--set featureGates.PassthroughSupport=true --set featureGates.DeviceMetadata=true` | Extra arguments appended to `helm upgrade --install` |
| `GPU_RESOURCES_OVERRIDE` | `auto` | Controls `--set gpuResourcesEnabledOverride=true` (`auto` sets it when no NVIDIA device plugin is detected; `true`/`false` force it) |
| `RESOURCESLICE_TIMEOUT` | `300` | Seconds to wait for VFIO `ResourceSlices` to be published |
