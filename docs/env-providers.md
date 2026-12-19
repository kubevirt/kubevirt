# Development and Testing Environment Providers

All following providers allow a common workflow:

 * `make cluster-up` to create the environment
 * `make cluster-down` to stop the environment
 * `make cluster-build` to build
 * `make cluster-deploy` to (re)deploy the code (no provider support needed)
 * `make cluster-sync` to build and (re)deploy the code
 * `make functest` to run the functional tests against KubeVirt
 * `kubevirtci/cluster-up/kubectl.sh` to talk to the k8s installation

It is recommended to export the `KUBEVIRT_PROVIDER` variable as part of your `.bashrc`
file.

## Dockerized k8s clusters

Allows provisioning k8s cluster based on kubeadm. Supports an arbitrary amount
of nodes.

Requires:
 * A working go installation
 * Nested virtualization enabled
 * A running docker or podman daemon

Usage:

```bash
export KUBEVIRT_PROVIDER=k8s-1.36 # choose a provider from kubevirtci/cluster-up/cluster/
export KUBEVIRT_NUM_NODES=3 # control-plane + two nodes
make cluster-up
```

## Other providers

Additionally, kind-based (`kind-*`) and `minikube` providers are available. Run
`ls kubevirtci/cluster-up/cluster/` for the full list of providers.

## External

Uses an existing (external) Kubernetes cluster.

Requires:
 * A working Kubernetes cluster with properly configured worker nodes.
 * A `KUBECONFIG` pointing to the cluster
 * A running docker or podman daemon

Usage:

```bash
export KUBEVIRT_PROVIDER=external # choose this provider
make cluster-up
```
## New Providers

First add your provider in the [kubevirtci](https://github.com/kubevirt/kubevirtci) repository.
After this provider is merged, update our copy of this repository with the following command:

```bash
make bump-kubevirtci
```
