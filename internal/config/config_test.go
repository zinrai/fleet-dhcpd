package config

import (
	"net"
	"strings"
	"testing"
	"time"
)

const firstSubnet = `{"subnet": "192.168.10.0/24", "range_start": "192.168.10.100", "range_end": "192.168.10.200", "router": "192.168.10.1"}`
const secondSubnet = `{"subnet": "192.168.20.0/24", "range_start": "192.168.20.100", "range_end": "192.168.20.200", "router": "192.168.20.1"}`

const validConfigJSON = `{
  "subnets": [` + firstSubnet + `, ` + secondSubnet + `],
  "dns": ["1.1.1.1", "8.8.8.8"],
  "domain_name": "lab.local",
  "lease_time": "1h",
  "boot_url": "http://boot.example.com/ipxe"
}`

func configWithSubnets(subnets ...string) []byte {
	return []byte(`{"subnets": [` + strings.Join(subnets, ", ") + `]}`)
}

func mustParse(t *testing.T, data []byte) *Config {
	t.Helper()
	cfg, err := Parse(data)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return cfg
}

func assertRejected(t *testing.T, data []byte, what string) {
	t.Helper()
	if _, err := Parse(data); err == nil {
		t.Errorf("expected error for %s", what)
	}
}

func TestParseValid(t *testing.T) {
	cfg := mustParse(t, []byte(validConfigJSON))

	if len(cfg.Subnets) != 2 {
		t.Fatalf("subnets: got %d, want 2", len(cfg.Subnets))
	}
	second := cfg.Subnets[1]
	if second.Net.String() != "192.168.20.0/24" {
		t.Errorf("subnet: got %s", second.Net)
	}
	if second.RangeStart.String() != "192.168.20.100" {
		t.Errorf("range_start: got %s", second.RangeStart)
	}
	if second.RangeEnd.String() != "192.168.20.200" {
		t.Errorf("range_end: got %s", second.RangeEnd)
	}
	if second.Router.String() != "192.168.20.1" {
		t.Errorf("router: got %s", second.Router)
	}
	if len(cfg.DNS) != 2 {
		t.Errorf("dns count: got %d, want 2", len(cfg.DNS))
	}
	if cfg.LeaseTime != time.Hour {
		t.Errorf("lease_time: got %v, want 1h", cfg.LeaseTime)
	}
	if cfg.BootURL != "http://boot.example.com/ipxe" {
		t.Errorf("boot_url: got %s", cfg.BootURL)
	}
}

func TestSubnetForFindsTheSubnetAnAddressIsIn(t *testing.T) {
	cfg := mustParse(t, []byte(validConfigJSON))

	got := cfg.SubnetFor(net.ParseIP("192.168.20.1"))

	if got != cfg.Subnets[1] {
		t.Errorf("got %v, want the second subnet", got)
	}
}

func TestSubnetForFindsNoneForAnAddressOutsideEverySubnet(t *testing.T) {
	cfg := mustParse(t, []byte(validConfigJSON))

	if got := cfg.SubnetFor(net.ParseIP("172.16.0.1")); got != nil {
		t.Errorf("got %s, want none", got.Net)
	}
}

func TestSubnetKeyHasNoSlash(t *testing.T) {
	cfg := mustParse(t, []byte(validConfigJSON))

	if got := cfg.Subnets[0].Key(); got != "192.168.10.0-24" {
		t.Errorf("got %q, want %q", got, "192.168.10.0-24")
	}
}

func TestParseRejectsNoSubnets(t *testing.T) {
	assertRejected(t, configWithSubnets(), "a configuration without subnets")
}

func TestParseRejectsOverlappingSubnets(t *testing.T) {
	inside := `{"subnet": "192.168.10.128/25", "range_start": "192.168.10.130", "range_end": "192.168.10.140", "router": "192.168.10.129"}`

	assertRejected(t, configWithSubnets(firstSubnet, inside), "a subnet inside another")
	assertRejected(t, configWithSubnets(inside, firstSubnet), "a subnet that contains an earlier one")
}

func TestParseRejectsRangeOutsideSubnet(t *testing.T) {
	bad := `{"subnet": "192.168.10.0/24", "range_start": "192.168.11.100", "range_end": "192.168.11.200", "router": "192.168.10.1"}`

	assertRejected(t, configWithSubnets(bad), "a range outside its subnet")
}

func TestParseRejectsReversedRange(t *testing.T) {
	bad := `{"subnet": "192.168.10.0/24", "range_start": "192.168.10.200", "range_end": "192.168.10.100", "router": "192.168.10.1"}`

	assertRejected(t, configWithSubnets(bad), "a reversed range")
}

func TestParseRejectsRouterOutsideSubnet(t *testing.T) {
	bad := `{"subnet": "192.168.10.0/24", "range_start": "192.168.10.100", "range_end": "192.168.10.200", "router": "192.168.20.1"}`

	assertRejected(t, configWithSubnets(bad), "a router outside its subnet")
}

func TestParseRejectsInvalidLeaseTime(t *testing.T) {
	bad := `{"subnets": [` + firstSubnet + `], "lease_time": "not-a-duration"}`

	assertRejected(t, []byte(bad), "an invalid lease_time")
}

func configWithBootURLOfLength(n int) []byte {
	prefix := "http://boot.example.com/"
	bootURL := prefix + strings.Repeat("a", n-len(prefix))
	return []byte(`{"subnets": [` + firstSubnet + `], "boot_url": "` + bootURL + `"}`)
}

func TestParseAcceptsBootURLThatFillsTheDHCPFileField(t *testing.T) {
	mustParse(t, configWithBootURLOfLength(127))
}

func TestParseRejectsBootURLThatOverrunsTheDHCPFileField(t *testing.T) {
	assertRejected(t, configWithBootURLOfLength(128), "a boot_url of 128 bytes")
}

func TestHolderAtomicUpdate(t *testing.T) {
	c1 := mustParse(t, []byte(validConfigJSON))
	h := NewHolder(c1)

	if h.Get() != c1 {
		t.Errorf("Get returned different pointer than stored")
	}

	c2 := mustParse(t, []byte(validConfigJSON))
	h.Set(c2)

	if h.Get() != c2 {
		t.Errorf("Get did not return updated value")
	}
}
