// Package store defines the lease persistence interface. A Consul
// KV-backed implementation is provided in this package.
package store

import (
	"context"
	"net"
	"time"
)

// LeaseStore abstracts persistent lease state. Implementations must
// handle concurrent access from multiple fleet-dhcpd instances; the
// bundled ConsulStore uses Consul KV CAS transactions to serialize
// writes.
type LeaseStore interface {
	// Allocate returns an IP address for the given hardware address and
	// the time its lease expires. If the client already has a binding,
	// the same IP is returned. Otherwise a new IP is chosen from the
	// configured range.
	Allocate(ctx context.Context, hwaddr net.HardwareAddr) (net.IP, time.Time, error)

	// Renew confirms an existing lease for hwaddr on ip. It returns an
	// error if no matching lease exists.
	Renew(ctx context.Context, ip net.IP, hwaddr net.HardwareAddr) error

	// Release removes the lease for hwaddr on ip.
	Release(ctx context.Context, ip net.IP, hwaddr net.HardwareAddr) error

	// Decline marks ip as unusable, preventing it from being offered to
	// other clients.
	Decline(ctx context.Context, ip net.IP, hwaddr net.HardwareAddr) error
}
