package dhcp

import (
	"context"
	"net"
	"testing"
	"time"

	"go.universe.tf/netboot/dhcp4"
)

// The handler under test knows two subnets, 192.168.10.0/24 and
// 192.168.20.0/24, and receives on an interface in the first.
const (
	relayInSecondSubnet = "192.168.20.1"
	relayInNoSubnet     = "172.16.0.1"
	clientInSecond      = "192.168.20.150"
)

func ip4(s string) net.IP {
	return net.ParseIP(s).To4()
}

func relayedBy(pkt *dhcp4.Packet, relay string) *dhcp4.Packet {
	pkt.RelayAddr = ip4(relay)
	return pkt
}

func assertAnsweredFrom(t *testing.T, resp *dhcp4.Packet, addr, mask, router string) {
	t.Helper()
	if !resp.YourAddr.Equal(ip4(addr)) {
		t.Errorf("address: got %s, want %s", resp.YourAddr, addr)
	}
	gotMask, err := resp.Options.IPMask(dhcp4.OptSubnetMask)
	if err != nil || net.IP(gotMask).String() != mask {
		t.Errorf("subnet mask: got %s (%v), want %s", net.IP(gotMask), err, mask)
	}
	gotRouter, err := resp.Options.IP(dhcp4.OptRouters)
	if err != nil || !gotRouter.Equal(ip4(router)) {
		t.Errorf("router: got %s (%v), want %s", gotRouter, err, router)
	}
}

func assertAsked(t *testing.T, s fixedStore, want string) {
	t.Helper()
	if len(*s.asked) != 1 || (*s.asked)[0] != want {
		t.Errorf("store was asked %v, want [%s]", *s.asked, want)
	}
}

func TestRelayedRequestIsAnsweredFromTheRelaysSubnet(t *testing.T) {
	resp := serve(t, relayedBy(discoverFrom(classHTTPBoot), relayInSecondSubnet))

	assertAnsweredFrom(t, resp, "192.168.20.100", "255.255.255.0", "192.168.20.1")
}

func TestUnrelayedRequestIsAnsweredFromTheInterfacesSubnet(t *testing.T) {
	resp := serve(t, discoverFrom(classHTTPBoot))

	assertAnsweredFrom(t, resp, "192.168.10.100", "255.255.255.0", "192.168.10.1")
}

func TestRequestFromNoConfiguredSubnetIsNotAnswered(t *testing.T) {
	s := newFixedStore(time.Hour)
	pkt := relayedBy(discoverFrom(classHTTPBoot), relayInNoSubnet)

	resp, err := newTestHandler(t, s).ServeDHCP(context.Background(), pkt, fixedIface{})

	if err != errNoSubnet || resp != nil {
		t.Errorf("got response %v, error %v; want none and errNoSubnet", resp, err)
	}
	if len(*s.asked) != 0 {
		t.Errorf("store was asked %v, want nothing", *s.asked)
	}
}

// A renewal comes straight from the client, through no relay, and arrives
// on an interface that is not in the client's subnet.
func TestRenewalIsServedInTheSubnetOfTheClientsAddress(t *testing.T) {
	s := newFixedStore(time.Hour)
	pkt := message(dhcp4.MsgRequest, dhcp4.Options{})
	pkt.ClientAddr = ip4(clientInSecond)

	serveWith(t, s, pkt)

	assertAsked(t, s, "renew 192.168.20.0/24")
}

func TestDeclineIsRecordedInTheSubnetOfTheDeclinedAddress(t *testing.T) {
	s := newFixedStore(time.Hour)
	pkt := message(dhcp4.MsgDecline, dhcp4.Options{
		dhcp4.OptServerIdentifier: ip4(testServerAddr),
		dhcp4.OptRequestedIP:      ip4(clientInSecond),
	})

	newTestHandler(t, s).ServeDHCP(context.Background(), pkt, fixedIface{})

	assertAsked(t, s, "decline 192.168.20.0/24")
}

// An interface whose first address is in no configured subnet and whose
// second is in one, as with a shared address added to an instance.
type twoAddressIface struct{}

func (twoAddressIface) Name() string { return "test0" }
func (twoAddressIface) Addrs() ([]net.Addr, error) {
	return []net.Addr{
		&net.IPNet{IP: net.ParseIP("172.16.0.2"), Mask: net.CIDRMask(24, 32)},
		&net.IPNet{IP: net.ParseIP("192.168.20.2"), Mask: net.CIDRMask(24, 32)},
	}, nil
}

func TestUnrelayedRequestUsesWhicheverInterfaceAddressIsInASubnet(t *testing.T) {
	s := newFixedStore(time.Hour)

	resp, err := newTestHandler(t, s).ServeDHCP(context.Background(), discoverFrom(classHTTPBoot), twoAddressIface{})

	if err != nil {
		t.Fatalf("ServeDHCP: %v", err)
	}
	assertAnsweredFrom(t, resp, "192.168.20.100", "255.255.255.0", "192.168.20.1")
}
