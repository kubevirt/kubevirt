# go-libvirt

A pure-Go client for the libvirt remote protocol procedures that a
virt-launcher uses. It dials the virtqemud Unix socket in the VM pod,
speaks the documented RPC framing, and stops there.

This module does not use cgo and does not import
`github.com/digitalocean/go-libvirt`. The cgo bindings published by the
libvirt project link `libvirt.so`. This client exists so virt-launcher
does not have to.

## Where it should live

The module path is `github.com/vladikr/go-libvirt` until the repository moves to
`github.com/kubevirt/libvirt-go`. `github.com/vladikr/libvirt-go` is an existing
mirror of the cgo bindings, so this client does not replace that repository.
The intended home is a repository in the kubevirt organization, so the libvirt
developers can help keep the procedure numbers and payloads aligned with virtqemud.
If the libvirt project would rather publish the pure-Go client itself,
this package is small enough to move. It has no KubeVirt imports.

## What is included

Connection handshake, domain lifecycle, devices, migration, jobs, guest
and block info, backup and snapshot XML, launch security, screenshots,
file-descriptor association, and the events virt-launcher registers.
Everything else in the remote protocol is left out. Adding a procedure
means adding its number and its XDR fields, with a test against a fake
server.

## License

Apache-2.0, so KubeVirt can import it.
