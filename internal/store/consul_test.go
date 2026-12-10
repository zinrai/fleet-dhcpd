package store

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/consul/api"

	"github.com/zinrai/fleet-dhcpd/internal/config"
)

// scopeOf is a scope of the /24 around rangeStart, as the handler would
// pass it.
func scopeOf(rangeStart, rangeEnd string, leaseTime time.Duration) Scope {
	start := net.ParseIP(rangeStart).To4()
	network := &net.IPNet{IP: start.Mask(net.CIDRMask(24, 32)), Mask: net.CIDRMask(24, 32)}
	return Scope{
		Subnet: &config.Subnet{
			Net:        network,
			RangeStart: start,
			RangeEnd:   net.ParseIP(rangeEnd).To4(),
		},
		LeaseTime: leaseTime,
	}
}

// The scope most tests work in: 192.168.10.0/24 with an hour's lease.
var scope = scopeOf("192.168.10.100", "192.168.10.200", time.Hour)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// requireConsul returns a Consul API client if Consul is reachable.
// If Consul is not available the test is skipped.
//
// If CONSUL_HTTP_ADDR is unset and the default 'localhost' resolves to
// both IPv4 and IPv6, the Go resolver may pick IPv6 first and fail when
// Consul binds only to 127.0.0.1. Pin to 127.0.0.1 to avoid this in
// local development; CI and operators can override with CONSUL_HTTP_ADDR.
func requireConsul(t *testing.T) *api.Client {
	t.Helper()
	cfg := api.DefaultConfig()
	if os.Getenv("CONSUL_HTTP_ADDR") == "" {
		cfg.Address = "127.0.0.1:8500"
	}
	client, err := api.NewClient(cfg)
	if err != nil {
		t.Skipf("Consul not available: %v", err)
	}
	if _, err := client.Status().Leader(); err != nil {
		t.Skipf("Consul not reachable: %v", err)
	}
	return client
}

func newTestPrefix(t *testing.T) string {
	t.Helper()
	return path.Join("fleet-dhcpd-test", t.Name(), fmt.Sprintf("%d", time.Now().UnixNano()))
}

func cleanupPrefix(t *testing.T, client *api.Client, prefix string) {
	t.Helper()
	_, err := client.KV().DeleteTree(prefix, nil)
	if err != nil {
		t.Logf("cleanup of %s failed: %v", prefix, err)
	}
}

func newTestStore(t *testing.T) (*ConsulStore, *api.Client, string) {
	t.Helper()
	client := requireConsul(t)
	prefix := newTestPrefix(t)
	t.Cleanup(func() { cleanupPrefix(t, client, prefix) })

	return NewConsulStore(client, prefix, discardLogger()), client, prefix
}

func TestConsulStoreAllocate(t *testing.T) {
	s, _, _ := newTestStore(t)
	ctx := context.Background()

	hw, _ := net.ParseMAC("52:54:00:11:11:11")
	ip, _, err := s.Allocate(ctx, scope, hw)
	if err != nil {
		t.Fatalf("Allocate: %v", err)
	}
	if !ip.Equal(net.IPv4(192, 168, 10, 100)) {
		t.Errorf("first IP: got %s, want 192.168.10.100", ip)
	}
}

func TestConsulStoreAllocateStickyAcrossClients(t *testing.T) {
	client := requireConsul(t)
	prefix := newTestPrefix(t)
	t.Cleanup(func() { cleanupPrefix(t, client, prefix) })

	s1 := NewConsulStore(client, prefix, discardLogger())
	s2 := NewConsulStore(client, prefix, discardLogger())
	ctx := context.Background()

	hw, _ := net.ParseMAC("52:54:00:11:11:11")
	ip1, _, err := s1.Allocate(ctx, scope, hw)
	if err != nil {
		t.Fatalf("s1.Allocate: %v", err)
	}
	ip2, _, err := s2.Allocate(ctx, scope, hw)
	if err != nil {
		t.Fatalf("s2.Allocate: %v", err)
	}
	if !ip1.Equal(ip2) {
		t.Errorf("same MAC got different IPs across instances: %s vs %s", ip1, ip2)
	}
}

func TestConsulStoreConcurrentAllocate(t *testing.T) {
	s, _, _ := newTestStore(t)
	ctx := context.Background()

	const N = 10
	results := make([]net.IP, N)
	errs := make([]error, N)
	var wg sync.WaitGroup

	for i := 0; i < N; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			hw := net.HardwareAddr{0x52, 0x54, 0x00, 0x00, 0x00, byte(i)}
			results[i], _, errs[i] = s.Allocate(ctx, scope, hw)
		}(i)
	}
	wg.Wait()

	seen := make(map[string]int)
	for i := 0; i < N; i++ {
		if errs[i] != nil {
			t.Errorf("client %d: %v", i, errs[i])
			continue
		}
		key := results[i].String()
		if prev, ok := seen[key]; ok {
			t.Errorf("clients %d and %d both got %s", prev, i, key)
		}
		seen[key] = i
	}
	if t.Failed() {
		return
	}
	if len(seen) != N {
		t.Errorf("got %d distinct IPs, want %d", len(seen), N)
	}
}

func TestConsulStoreRenew(t *testing.T) {
	s, _, _ := newTestStore(t)
	ctx := context.Background()

	hw, _ := net.ParseMAC("52:54:00:11:11:11")
	ip, _, _ := s.Allocate(ctx, scope, hw)

	if err := s.Renew(ctx, scope, ip, hw); err != nil {
		t.Errorf("Renew: %v", err)
	}
}

func TestConsulStoreRenewMismatchFails(t *testing.T) {
	s, _, _ := newTestStore(t)
	ctx := context.Background()

	hw, _ := net.ParseMAC("52:54:00:11:11:11")
	s.Allocate(ctx, scope, hw)

	wrong := net.IPv4(192, 168, 10, 250)
	if err := s.Renew(ctx, scope, wrong, hw); err == nil {
		t.Error("expected error on IP mismatch")
	}
}

func TestConsulStoreRelease(t *testing.T) {
	s, _, _ := newTestStore(t)
	ctx := context.Background()

	hw, _ := net.ParseMAC("52:54:00:11:11:11")
	ip, _, _ := s.Allocate(ctx, scope, hw)
	if err := s.Release(ctx, scope, ip, hw); err != nil {
		t.Fatalf("Release: %v", err)
	}

	ip2, _, _ := s.Allocate(ctx, scope, hw)
	if !ip2.Equal(net.IPv4(192, 168, 10, 100)) {
		t.Errorf("after release, got %s; expected 192.168.10.100", ip2)
	}
}

func TestConsulStoreDeclineBlocksIP(t *testing.T) {
	s, _, _ := newTestStore(t)
	ctx := context.Background()

	hw1, _ := net.ParseMAC("52:54:00:11:11:11")
	ip1, _, _ := s.Allocate(ctx, scope, hw1)
	if err := s.Decline(ctx, scope, ip1, hw1); err != nil {
		t.Fatalf("Decline: %v", err)
	}

	hw2, _ := net.ParseMAC("52:54:00:22:22:22")
	ip2, _, _ := s.Allocate(ctx, scope, hw2)
	if ip2.Equal(ip1) {
		t.Errorf("declined IP %s was reoffered to another client", ip1)
	}
}

func TestConsulStorePoolExhausted(t *testing.T) {
	s, _, _ := newTestStore(t)
	scope := scopeOf("192.168.10.100", "192.168.10.101", time.Hour)
	ctx := context.Background()

	hw1, _ := net.ParseMAC("52:54:00:00:00:01")
	hw2, _ := net.ParseMAC("52:54:00:00:00:02")
	hw3, _ := net.ParseMAC("52:54:00:00:00:03")

	if _, _, err := s.Allocate(ctx, scope, hw1); err != nil {
		t.Fatalf("hw1: %v", err)
	}
	if _, _, err := s.Allocate(ctx, scope, hw2); err != nil {
		t.Fatalf("hw2: %v", err)
	}
	if _, _, err := s.Allocate(ctx, scope, hw3); err == nil {
		t.Fatal("expected exhaustion error on 3rd Allocate")
	}
}

// leasesIndex is the ModifyIndex of the scope's leases key: it changes with
// every write.
func leasesIndex(t *testing.T, client *api.Client, prefix string, scope Scope) uint64 {
	t.Helper()
	pair, _, err := client.KV().Get(path.Join(prefix, "leases", scope.Subnet.Key()), nil)
	if err != nil {
		t.Fatalf("get leases: %v", err)
	}
	if pair == nil {
		t.Fatal("leases key does not exist")
	}
	return pair.ModifyIndex
}

func TestConsulStoreAllocateWritesNothingForAFreshLease(t *testing.T) {
	s, client, prefix := newTestStore(t)
	ctx := context.Background()
	hw, _ := net.ParseMAC("52:54:00:11:11:11")

	ip1, expires1, err := s.Allocate(ctx, scope, hw)
	if err != nil {
		t.Fatalf("first Allocate: %v", err)
	}
	written := leasesIndex(t, client, prefix, scope)
	ip2, expires2, err := s.Allocate(ctx, scope, hw)
	if err != nil {
		t.Fatalf("second Allocate: %v", err)
	}

	if got := leasesIndex(t, client, prefix, scope); got != written {
		t.Errorf("leases key was written again: index %d, then %d", written, got)
	}
	if !ip2.Equal(ip1) {
		t.Errorf("IP: got %s, want the first one, %s", ip2, ip1)
	}
	if !expires2.Equal(expires1) {
		t.Errorf("expiry: got %s, want the first one, %s", expires2, expires1)
	}
}

func TestConsulStoreAllocateRenewsALeasePastItsHalf(t *testing.T) {
	s, client, prefix := newTestStore(t)
	scope := scopeOf("192.168.10.100", "192.168.10.200", 2*time.Second)
	ctx := context.Background()
	hw, _ := net.ParseMAC("52:54:00:11:11:11")

	ip1, expires1, err := s.Allocate(ctx, scope, hw)
	if err != nil {
		t.Fatalf("first Allocate: %v", err)
	}
	written := leasesIndex(t, client, prefix, scope)
	time.Sleep(1100 * time.Millisecond)
	ip2, expires2, err := s.Allocate(ctx, scope, hw)
	if err != nil {
		t.Fatalf("second Allocate: %v", err)
	}

	if got := leasesIndex(t, client, prefix, scope); got == written {
		t.Error("leases key was not written again")
	}
	if !ip2.Equal(ip1) {
		t.Errorf("IP: got %s, want the first one, %s", ip2, ip1)
	}
	if !expires2.After(expires1) {
		t.Errorf("expiry: got %s, want later than the first one, %s", expires2, expires1)
	}
}

// Two subnets whose ranges are the same host numbers, so that a store
// mixing them up would be seen to.
var (
	subnetA = scopeOf("192.168.10.100", "192.168.10.101", time.Hour)
	subnetB = scopeOf("192.168.20.100", "192.168.20.101", time.Hour)
)

func mustAllocate(t *testing.T, s *ConsulStore, scope Scope, mac string) net.IP {
	t.Helper()
	hw, err := net.ParseMAC(mac)
	if err != nil {
		t.Fatalf("ParseMAC: %v", err)
	}
	ip, _, err := s.Allocate(context.Background(), scope, hw)
	if err != nil {
		t.Fatalf("Allocate for %s in %s: %v", mac, scope.Subnet.Net, err)
	}
	return ip
}

func TestConsulStoreLeasesAnAddressOfTheSubnetAskedFor(t *testing.T) {
	s, _, _ := newTestStore(t)

	a := mustAllocate(t, s, subnetA, "52:54:00:00:00:01")
	b := mustAllocate(t, s, subnetB, "52:54:00:00:00:02")

	if !a.Equal(net.IPv4(192, 168, 10, 100)) {
		t.Errorf("first subnet: got %s, want 192.168.10.100", a)
	}
	if !b.Equal(net.IPv4(192, 168, 20, 100)) {
		t.Errorf("second subnet: got %s, want 192.168.20.100", b)
	}
}

// Each subnet has two addresses. Filling one must leave the other's free.
func TestConsulStoreAFullSubnetLeavesAnotherItsAddresses(t *testing.T) {
	s, _, _ := newTestStore(t)
	mustAllocate(t, s, subnetA, "52:54:00:00:00:01")
	mustAllocate(t, s, subnetA, "52:54:00:00:00:02")

	mustAllocate(t, s, subnetB, "52:54:00:00:00:03")
	mustAllocate(t, s, subnetB, "52:54:00:00:00:04")
}

func TestConsulStoreAClientSeenInAnotherSubnetIsLeasedAnAddressThere(t *testing.T) {
	s, _, _ := newTestStore(t)
	mustAllocate(t, s, subnetA, "52:54:00:00:00:01")

	moved := mustAllocate(t, s, subnetB, "52:54:00:00:00:01")

	if !moved.Equal(net.IPv4(192, 168, 20, 100)) {
		t.Errorf("got %s, want 192.168.20.100", moved)
	}
}
