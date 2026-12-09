package dhcp

import (
	"context"
	"io"
	"log/slog"
	"net"
	"testing"
	"time"

	"go.universe.tf/netboot/dhcp4"

	"github.com/zinrai/fleet-dhcpd/internal/config"
)

const (
	testBootURL    = "http://boot.example.com/ipxe.efi"
	testServerAddr = "192.168.10.2"
	testLeasedAddr = "192.168.10.100"

	// What OVMF sends, and what iPXE sends once the firmware has started it.
	classHTTPBoot = "HTTPClient:Arch:00016:UNDI:003000"
	classPXE      = "PXEClient:Arch:00007:UNDI:003010"
	userClassIPXE = "iPXE"
)

// A store whose lease has leaseLeft to run, whatever the configured lease
// time is.
type fixedStore struct {
	leaseLeft time.Duration
}

func (s fixedStore) Allocate(context.Context, net.HardwareAddr) (net.IP, time.Time, error) {
	return net.ParseIP(testLeasedAddr).To4(), time.Now().Add(s.leaseLeft), nil
}
func (fixedStore) Renew(context.Context, net.IP, net.HardwareAddr) error   { return nil }
func (fixedStore) Release(context.Context, net.IP, net.HardwareAddr) error { return nil }
func (fixedStore) Decline(context.Context, net.IP, net.HardwareAddr) error { return nil }

type fixedIface struct{}

func (fixedIface) Name() string { return "test0" }
func (fixedIface) Addrs() ([]net.Addr, error) {
	return []net.Addr{&net.IPNet{
		IP:   net.ParseIP(testServerAddr),
		Mask: net.CIDRMask(24, 32),
	}}, nil
}

func newTestHandler(t *testing.T, store fixedStore) *Handler {
	t.Helper()
	cfg, err := config.Parse([]byte(`{
  "subnet": "192.168.10.0/24",
  "range_start": "192.168.10.100",
  "range_end": "192.168.10.200",
  "router": "192.168.10.1",
  "boot_url": "` + testBootURL + `"
}`))
	if err != nil {
		t.Fatalf("parse config: %v", err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	return NewHandler(store, config.NewHolder(cfg), log)
}

func request(typ dhcp4.MessageType, options dhcp4.Options) *dhcp4.Packet {
	return &dhcp4.Packet{
		Type:          typ,
		TransactionID: []byte{1, 2, 3, 4},
		HardwareAddr:  net.HardwareAddr{0x52, 0x54, 0x00, 0xaa, 0xbb, 0xcc},
		Options:       options,
	}
}

func discoverFrom(vendorClass string) *dhcp4.Packet {
	return request(dhcp4.MsgDiscover, dhcp4.Options{
		dhcp4.OptVendorIdentifier: []byte(vendorClass),
	})
}

// The REQUEST of a client that selected this server's offer.
func selectingRequestFrom(vendorClass string) *dhcp4.Packet {
	return request(dhcp4.MsgRequest, dhcp4.Options{
		dhcp4.OptVendorIdentifier: []byte(vendorClass),
		dhcp4.OptServerIdentifier: net.ParseIP(testServerAddr).To4(),
	})
}

func serve(t *testing.T, pkt *dhcp4.Packet) *dhcp4.Packet {
	t.Helper()
	return serveWith(t, fixedStore{leaseLeft: time.Hour}, pkt)
}

func serveWith(t *testing.T, store fixedStore, pkt *dhcp4.Packet) *dhcp4.Packet {
	t.Helper()
	resp, err := newTestHandler(t, store).ServeDHCP(context.Background(), pkt, fixedIface{})
	if err != nil {
		t.Fatalf("ServeDHCP: %v", err)
	}
	return resp
}

func vendorClassOf(resp *dhcp4.Packet) string {
	vcls, err := resp.Options.String(dhcp4.OptVendorIdentifier)
	if err != nil {
		return ""
	}
	return vcls
}

func assertHTTPBootAnswer(t *testing.T, resp *dhcp4.Packet, typ dhcp4.MessageType) {
	t.Helper()
	if resp.Type != typ {
		t.Errorf("type: got %s, want %s", resp.Type, typ)
	}
	if resp.BootFilename != testBootURL {
		t.Errorf("boot filename: got %q, want %q", resp.BootFilename, testBootURL)
	}
	if got := vendorClassOf(resp); got != "HTTPClient" {
		t.Errorf("vendor class: got %q, want %q", got, "HTTPClient")
	}
}

func assertNoBootAnswer(t *testing.T, resp *dhcp4.Packet) {
	t.Helper()
	if resp.BootFilename != "" {
		t.Errorf("boot filename: got %q, want none", resp.BootFilename)
	}
	if got := vendorClassOf(resp); got != "" {
		t.Errorf("vendor class: got %q, want none", got)
	}
}

func TestHTTPBootClientIsOfferedTheBootURL(t *testing.T) {
	resp := serve(t, discoverFrom(classHTTPBoot))

	assertHTTPBootAnswer(t, resp, dhcp4.MsgOffer)
}

func TestHTTPBootClientIsAcknowledgedWithTheBootURL(t *testing.T) {
	resp := serve(t, selectingRequestFrom(classHTTPBoot))

	assertHTTPBootAnswer(t, resp, dhcp4.MsgAck)
}

func TestPXEClientGetsAnAddressOnly(t *testing.T) {
	resp := serve(t, discoverFrom(classPXE))

	assertNoBootAnswer(t, resp)
}

func TestIPXEGetsAnAddressOnly(t *testing.T) {
	pkt := discoverFrom(classPXE)
	pkt.Options[dhcp4.Option(77)] = []byte(userClassIPXE)

	resp := serve(t, pkt)

	assertNoBootAnswer(t, resp)
}

func leaseTimeOf(t *testing.T, resp *dhcp4.Packet) time.Duration {
	t.Helper()
	secs, err := resp.Options.Uint32(dhcp4.OptLeaseTime)
	if err != nil {
		t.Fatalf("lease time: %v", err)
	}
	return time.Duration(secs) * time.Second
}

// The configured lease time is one hour.
func TestClientIsToldTheTimeItsLeaseHasLeft(t *testing.T) {
	store := fixedStore{leaseLeft: 40 * time.Minute}

	resp := serveWith(t, store, discoverFrom(classPXE))

	got := leaseTimeOf(t, resp)
	if got > 40*time.Minute || got < 39*time.Minute {
		t.Errorf("lease time: got %s, want the 40m the lease has left", got)
	}
}
