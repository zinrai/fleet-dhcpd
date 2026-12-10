// Package store defines the lease persistence interface. A Consul
// KV-backed implementation is provided in this package.
package store

import (
	"context"
	"net"
	"time"

	"github.com/zinrai/fleet-dhcpd/internal/config"
)

// Scope is what a lease operation acts within: the subnet the request came
// from and the lease time in force. The handler chooses it once per
// request, so the store and the reply are built from the same
// configuration even while a new one is being loaded.
type Scope struct {
	Subnet    *config.Subnet
	LeaseTime time.Duration
}

// LeaseStore abstracts persistent lease state. Implementations must
// handle concurrent access from multiple fleet-dhcpd instances; the
// bundled ConsulStore uses Consul KV CAS transactions to serialize
// writes. Leases of different subnets are independent of each other.
type LeaseStore interface {
	// Allocate returns an IP address for the given hardware address and
	// the time its lease expires. If the client already has a binding in
	// the subnet, the same IP is returned. Otherwise a new IP is chosen
	// from the subnet's range.
	Allocate(ctx context.Context, scope Scope, hwaddr net.HardwareAddr) (net.IP, time.Time, error)

	// Renew confirms an existing lease for hwaddr on ip. It returns an
	// error if no matching lease exists.
	Renew(ctx context.Context, scope Scope, ip net.IP, hwaddr net.HardwareAddr) error

	// Release removes the lease for hwaddr on ip.
	Release(ctx context.Context, scope Scope, ip net.IP, hwaddr net.HardwareAddr) error

	// Decline marks ip as unusable, preventing it from being offered to
	// other clients.
	Decline(ctx context.Context, scope Scope, ip net.IP, hwaddr net.HardwareAddr) error
}
