# KubeVirt Networking: From VM Spec to libvirt

This document explains how networking works in KubeVirt end to end: how a VM's
networking request in the spec becomes a running, connected network interface
inside the guest. It follows the request as it moves from the
`VirtualMachine`/`VirtualMachineInstance` (VMI) spec, into the pod that runs the
VM, through the in-pod network setup (the *binding*), and finally into the
hypervisor (libvirt/QEMU) configuration.

It is meant to orient a new contributor (human or AI) on the overall model and
the responsibilities of each component. It describes *behavior*, not code. For
the detailed mechanics of individual bindings, see
[network-binding-mechanisms.md](network-binding-mechanisms.md); for the plugin
framework, see [network-binding-plugin.md](network-binding-plugin.md); for
SR-IOV, see [sriov.md](sriov.md).

## What it looks like inside the pod

Before the details, here is the end state this whole document is building toward.
The example shows the **bridge** binding on the primary pod network: the guest's
NIC is wired, through a tap device and an in-pod bridge, to the original pod
interface that the CNI set up.

![Bridge binding topology](bridge-binding.svg)

Reading the diagram:

- Inside the pod's **compute container**, the libvirt daemon (virtqemud) defines
  and manages the VM while **qemu** runs the guest. Neither moves packets itself;
  the guest sees a virtio NIC that qemu backs with the host-side **tap0** device.
- **tap0 → k6t-eth0 → eth0-nic** is the data path: the tap and `eth0-nic` are both
  ports on the in-pod bridge. `eth0-nic` is the interface the CNI originally
  created (renamed out of the way), and it reaches the node — via a veth pair to
  `cni0` — and then the cluster.
- **eth0 (dummy)** holds the original IP and MAC so the pod still looks correctly
  configured to CNI, even though the real address now lives on the guest.
- The in-pod **DHCP server** (run by virt-launcher) is what hands that address to
  the guest; **virt-handler** is what built the bridge, tap, and dummy in the
  first place.

**Why all of this exists.** The entire goal of KubeVirt networking is to give the
guest a working NIC, and the hypervisor realizes that by attaching the guest to
exactly **one concrete host-side thing**: a tap device (as above), a vhostuser
socket, or a passed-through PCI function. Everything upstream — the binding, the
in-pod setup, the pod definition, and ultimately the VM spec — exists only to
produce that attachment and connect it to the outside world. Keep that end goal in
mind: the rest of this document works forward from the spec, but each step is
there to build toward this picture.

## Pod networking basics (the foundation)

A KubeVirt VM runs inside an ordinary Kubernetes pod, called the *virt-launcher*
pod. The VM therefore inherits that pod's networking. Understanding the pod layer
first makes everything else easier to follow.

### How a pod gets networking: CNI

Kubernetes does not configure pod networking by itself. When a pod is created,
the container runtime sets up the pod's network namespace and delegates the
actual network configuration to a **CNI (Container Network Interface)** plugin.
The CNI plugin creates an interface inside the pod's network namespace, gives it
an IP address, routes, and an MTU, and connects it to the cluster network.

- CNI spec and overview: <https://www.cni.dev/> and
  <https://github.com/containernetworking/cni/blob/main/SPEC.md>
- Kubernetes cluster networking model:
  <https://kubernetes.io/docs/concepts/cluster-administration/networking/>

For KubeVirt, this is a black box. **By the time KubeVirt configures the VM, a
fully configured network interface already exists in the pod.** KubeVirt's job is
to take that pod interface and *bind* it to the guest (described from Stage 2
onward).

### The primary pod network

Every pod has one default (primary) interface, conventionally named `eth0`, set
up by the cluster's default CNI. In the VMI spec this is the **`pod`** network
source. A VM may have **at most one** pod network, and it is the usual choice for
general cluster connectivity.

```yaml
networks:
- name: default
  pod: {}            # the primary cluster network (eth0)
```

### Secondary networks through Multus

To attach a pod to *additional* networks, KubeVirt relies on
[Multus](https://github.com/k8snetworkplumbingwg/multus-cni), a CNI "meta
plugin" that can invoke several CNI plugins for a single pod. Each additional
network is described by a `NetworkAttachmentDefinition` (NAD) resource, and a pod
requests attachments by listing them in a standard annotation
(`k8s.v1.cni.cncf.io/networks`). This follows the Kubernetes Network Plumbing
Working Group multi-network specification.

- Multus: <https://github.com/k8snetworkplumbingwg/multus-cni>
- NPWG multi-network spec (NAD + annotation):
  <https://github.com/k8snetworkplumbingwg/multi-net-spec>

In the VMI spec a secondary network uses the **`multus`** source and references a
NAD by name (optionally `namespace/name`):

```yaml
networks:
- name: blue
  multus:
    networkName: default/blue-net     # a NetworkAttachmentDefinition
```

KubeVirt translates each secondary `multus` network into an entry in the pod's
network-attachment annotation. Multus then calls the referenced CNI when the pod
is created and plugs the extra interface into the pod. A `multus` network can also
be marked as the default, in which case it replaces the cluster default as the
pod's primary network.

### DRA-backed networks

The newest option is **Dynamic Resource Allocation (DRA)**, where a network
device is requested as a Kubernetes *ResourceClaim* and allocated by a
scheduler-aware DRA driver, rather than being wired up purely at CNI time. In
KubeVirt this is a beta capability enabled by the `NetworkDevicesWithDRA` feature
gate.

- Kubernetes DRA:
  <https://kubernetes.io/docs/concepts/scheduling-eviction/dynamic-resource-allocation/>

A DRA network uses the **`resourceClaim`** source, pointing at an entry in the
VM's `spec.resourceClaims[]` (which in turn references a `ResourceClaim` or
`ResourceClaimTemplate`):

```yaml
networks:
- name: dra-net
  resourceClaim:
    claimName: my-claim        # an entry in spec.resourceClaims[]
    requestName: nic           # a request within that claim
```

When the pod is created, KubeVirt attaches the matching resource claim to it; the
DRA driver prepares the device and the allocation is made available to the pod.
The device still reaches the guest through a binding, typically as a passthrough
device (see Stage 3).

> **In short:** `pod` is the single primary cluster network; `multus` adds extra
> networks via NADs; `resourceClaim` requests DRA-allocated network devices. All
> three ultimately present an interface (or a passthrough device) inside the pod,
> which KubeVirt then *binds* to the guest.

## The big picture

```
┌─────────────────────────────────────────────────────────────────────────────┐
│ VM / VMI spec                                                                 │
│   spec.networks[]            (pod | multus | resourceClaim)                   │
│   spec.domain.devices.interfaces[]  (bridge | masquerade | sriov | binding…) │
└───────────────────────────────────┬─────────────────────────────────────────┘
                                     │  virt-controller builds the virt-launcher pod
                                     ▼
┌─────────────────────────────────────────────────────────────────────────────┐
│ virt-launcher POD                                                             │
│   annotations:  requested network attachments, default network, istio, …     │
│   resources:    tun / vhost-net device plugins; SR-IOV (via injector); …     │
│   containers:   compute + any binding-plugin sidecars                        │
└───────────────────────────────────┬─────────────────────────────────────────┘
                                     │  CNI / Multus plug interfaces into the pod
                                     ▼
┌─────────────────────────────────────────────────────────────────────────────┐
│ IN-POD NETWORK SETUP (the "binding")                                         │
│   Phase 1 (privileged, virt-handler, inside the pod's net namespace):         │
│     discover the pod interface → save its details → build in-pod plumbing      │
│   Phase 2 (unprivileged, virt-launcher):                                       │
│     read the saved details → shape the domain config → start in-pod DHCP       │
└───────────────────────────────────┬─────────────────────────────────────────┘
                                     │  domain config (+ optional sidecar edits)
                                     ▼
┌─────────────────────────────────────────────────────────────────────────────┐
│ libvirt / QEMU DOMAIN                                                         │
│   a vNIC (ethernet/tap or vhostuser) or a passed-through PCI device           │
└─────────────────────────────────────────────────────────────────────────────┘
```

## The two lists in the spec

Networking in a VM is described by two lists that are correlated by name:

- **`spec.networks[]`** says *which Kubernetes network backend* provides the
  connectivity. Each entry picks one source: `pod` (the cluster's default CNI),
  `multus` (a NAD-defined secondary network), or `resourceClaim` (a DRA-allocated
  device) — the three described above.
- **`spec.domain.devices.interfaces[]`** says *how* that connectivity is wired to
  the guest — the **binding**. Each entry names a network (matching a
  `networks[]` entry) and chooses a binding: `bridge`, `masquerade`, `sriov`,
  `passtBinding`, or a named binding *plugin*. The interface entry also carries
  per-interface settings such as MAC address, model, boot order, ports, and link
  state.

A simple full example:

```yaml
spec:
  domain:
    devices:
      interfaces:
      - name: default
        masquerade: {}
  networks:
  - name: default
    pod: {}
```

The request is validated when the VM is created (for example, only one pod
network is allowed, and each network must use exactly one source).

---

## Stage 1: From VM spec to the pod

When a VM starts, the **virt-controller** builds the virt-launcher pod that will
host it. The networking parts of the spec influence three aspects of that pod:
its annotations, its resource requests, and its containers.

**Annotations.** For every Multus-backed network, virt-controller adds an
entry to the pod's Multus **network selection annotation**
(`k8s.v1.cni.cncf.io/networks`). Each entry is a *network selection element* that
names the NAD to attach and, importantly, the in-pod interface name and MAC
address KubeVirt wants that attachment to use — so the resulting interface name is
predictable (see "Interface naming" below). If an interface uses a binding
*plugin* that comes with its own CNI, a second selection element is added for the
binding's own NAD, carrying an argument that tells that CNI which logical network
it is responsible for. Other networking annotations may be set too: which network
is the pod's default (`v1.multus-cni.io/default-network`), Istio integration hints
when masquerade is in use, and device-info for passthrough and plugin interfaces.

**Interface naming.** Because interface names inside the pod must be short and
predictable, KubeVirt derives them from the logical network name. The primary
network is always `eth0`. Multus-backed networks get a stable hashed name of the
form `pod<hash>`. Both KubeVirt and any binding CNI compute the same name from the
network name, so they agree on which interface is which.

**Resources.** Some networking features add requests to the virt-launcher pod:

- **Device plugins (the most common).** virt-handler advertises
  [Kubernetes device plugins](https://kubernetes.io/docs/concepts/extend-kubernetes/compute-storage-net/device-plugins/)
  on every node for `/dev/net/tun` and `/dev/vhost-net` (alongside the hypervisor
  device such as KVM), as the extended resources `devices.kubevirt.io/tun` and
  `devices.kubevirt.io/vhost-net`. virt-controller requests `tun` whenever the VM
  has an interface (it is needed to create the in-pod tap devices) and `vhost-net`
  for an accelerated virtio NIC (without it, libvirt falls back to slower QEMU
  userland NIC emulation).
- **Overheads.** Binding plugins may declare a memory overhead, and the passt
  binding adds a fixed memory overhead.
- **DRA.** DRA networks add their resource claims to the pod.
- **SR-IOV.** KubeVirt does **not** request the SR-IOV device itself. The
  [network-resources-injector](https://github.com/k8snetworkplumbingwg/network-resources-injector)
  (an NPWG mutating webhook deployed alongside Multus) reads each referenced NAD,
  finds its resource-name annotation (`k8s.v1.cni.cncf.io/resourceName`), and
  injects the matching device request. So KubeVirt only adds the Multus annotation
  for an SR-IOV network; the device request follows automatically.

**Containers.** If an interface uses a binding plugin that provides a *sidecar*,
virt-controller adds that sidecar container to the pod. The sidecar runs
alongside the main virtualization container and can customize the VM's domain
configuration later (see Stage 3). One sidecar image can serve several plugin
registrations, so each is told which binding name it is handling.

Once the pod is defined, Kubernetes schedules it and the CNI layer (including
Multus) plugs all the requested interfaces into the pod's network namespace.

---

## Stage 2: Binding the pod interface to the guest

At this point the pod has one or more configured interfaces, but nothing connects
them to the VM yet. Making that connection is the **binding**. KubeVirt performs
it in **two phases**, deliberately split so that privileged work is minimized.
(The per-binding details and diagrams live in
[network-binding-mechanisms.md](network-binding-mechanisms.md).)

### Phase 1 — privileged setup (virt-handler)

**virt-handler** is a trusted, privileged component running on each node. It
enters the virt-launcher pod's network namespace and builds whatever in-pod
plumbing the chosen binding needs. In order, it:

1. **Discovers** the pod interface: reads its IP address(es) and MTU, plus — for
   bridge binding — its MAC address, routes, and gateway (masquerade uses its own
   CIDR and gateway, so it does not need them).
2. **Saves** those details to small on-disk caches so the later, unprivileged
   phase (and VM status reporting) can use them without needing privileges.
3. **Builds the plumbing** required by the binding, for example an in-pod bridge
   and a tap device, and for masquerade the NAT rules.

This phase is idempotent: it tracks per-network progress so that restarts do not
repeat completed work.

What each binding sets up:

| Binding | What Phase 1 builds in the pod |
|---|---|
| **bridge** | An in-pod bridge. The pod interface is renamed and attached to the bridge (its IP is moved off it), a tap device is created for the VM, and a dummy interface takes over the original pod interface's name/MAC/IP so the IP is preserved for CNI checks. |
| **masquerade** | An in-pod bridge that acts as the VM's gateway (with an address from the VM subnet), a tap device, and NAT rules that forward traffic between the pod interface and the VM. Works for IPv4 and IPv6. |
| **passtBinding** | No in-pod plumbing — only small kernel settings. Connectivity is handled by the passt user-space process. |
| **binding plugin (managed tap)** | The same shape as bridge: KubeVirt creates the bridge and tap on the plugin's behalf. |
| **binding plugin (other)** | Nothing here — a binding CNI and/or the plugin's sidecar does the work. |
| **SR-IOV** | Nothing — the device is passed straight through to the VM (see Stage 3). |

### Phase 2 — unprivileged setup (virt-launcher)

**virt-launcher** is the untrusted container that wraps the hypervisor, so it runs
with minimal privileges. Using the details saved in Phase 1, it:

- **Shapes the VM's domain configuration** for each interface — filling in the
  tap device to connect to, the MTU, and the MAC address — so the hypervisor will
  attach the VM to the plumbing Phase 1 created.
- **Starts an in-pod DHCP server** when needed, to hand the guest its addressing
  transparently. For bridge binding it advertises the real pod IP (so the guest
  ends up with the pod's address); for masquerade it hands out an address on the
  internal VM subnet, with NAT bridging to the pod IP. When there is no IP, or
  IPAM is disabled, no DHCP server is started.

The handoff between phases is simply those saved caches: Phase 1 (privileged)
writes what it discovered and built; Phase 2 (unprivileged) reads them.

---

## Stage 3: Producing the hypervisor (libvirt) configuration

The final step is turning all of the above into the domain configuration that
libvirt gives to QEMU. This happens in virt-launcher and comes together in three
parts:

1. **From the spec.** KubeVirt first produces a base virtual NIC for each
   interface, based on the VMI spec: its model (usually virtio), MAC address, PCI
   address, boot order, and so on. The binding determines the *kind* of vNIC:
   bridge, masquerade, and tap-style bindings become an ordinary ethernet/tap
   vNIC; the passt binding becomes a vhostuser vNIC backed by the passt process.
   SR-IOV interfaces are *not* produced as vNICs here — they take the passthrough
   path instead.

2. **From the pod.** The base vNIC intentionally leaves out the things that are
   only known inside the running pod — which tap device to attach to and the MTU.
   Phase 2 fills those in from what Phase 1 discovered. This is the moment the
   static spec and the live pod state are merged.

3. **Sidecar adjustments.** Just before the configuration is handed to libvirt,
   binding-plugin **sidecars** get a chance to modify it. A sidecar receives the
   domain configuration and the VM spec and returns an adjusted configuration —
   this is how plugin bindings add or tweak the guest's device. See
   [network-binding-plugin.md](network-binding-plugin.md) for the sidecar model.

Every network device in the domain is tagged with an **alias** that carries its
logical network name, so the device can always be traced back to the network it
belongs to (SR-IOV devices use a distinct alias prefix).

### Passthrough devices (SR-IOV, GPU, DRA)

Some devices are not represented as vNICs at all; they are handed to the VM as
**passed-through PCI devices**. SR-IOV virtual functions are the classic
networking example: instead of an emulated or tap-based interface, the physical
function's VF is assigned directly to the guest for near-native performance. The
VF's PCI address is learned from the device information the CNI/device plugin
populated, and the device is added to the domain as a host device rather than an
interface. GPU and generic/DRA passthrough devices follow the same pattern.

---

## End-to-end example (bridge binding on the primary network)

1. **Spec:** one `pod` network named `default`, one interface `default` with
   `bridge: {}`.
2. **Pod:** virt-controller builds the virt-launcher pod. The primary network
   needs no attachment annotation, no extra sidecar, and no special resources.
3. **CNI:** the cluster CNI plugs `eth0` into the pod.
4. **Phase 1 (virt-handler):** reads `eth0`'s IP/MAC/routes/MTU and saves them;
   creates an in-pod bridge, moves `eth0` onto the bridge (renaming it and
   stripping its IP), creates a tap device, and adds a dummy `eth0` that keeps the
   original address.
5. **Phase 2 (virt-launcher):** points the VM's vNIC at the tap device and sets
   the MTU/MAC; starts an in-pod DHCP server that will give the guest the original
   pod IP.
6. **libvirt/QEMU:** the VM boots with a virtio NIC attached to the tap on the
   in-pod bridge. From inside the guest it looks like it simply *is* the pod on
   the cluster network.

---

## Where to go next

- [network-binding-mechanisms.md](network-binding-mechanisms.md) — in-depth look
  at bridge and masquerade, including the NAT rules and IPv6.
- [network-binding-plugin.md](network-binding-plugin.md) — how to author a
  binding plugin (domain-attachment-only, sidecar, binding CNI, migration).
- [sriov.md](sriov.md) — SR-IOV specifics.
- KubeVirt user guide (network):
  <https://kubevirt.io/user-guide/network/interfaces_and_networks/>
