// Package libvirt is a pure-Go client for the small part of the libvirt
// remote protocol that a virt-launcher needs.
//
// It speaks the documented RPC framing to a local virtqemud socket. It does
// not use cgo, and it does not import github.com/digitalocean/go-libvirt.
// Procedures that virt-launcher does not call are absent on purpose.
package libvirt
