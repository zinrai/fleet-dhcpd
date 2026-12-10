// Package config holds the runtime DHCP configuration and loads it
// from Consul KV. The configuration is read-only from the server's
// perspective; updates are pushed by writing to the configured KV key.
package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"sync/atomic"
	"time"
)

// maxBootURLLength is what the DHCP header's 128-byte file field holds
// next to its terminating NUL. The boot URL is sent in that field.
const maxBootURLLength = 127

// raw is the on-KV JSON representation.
type raw struct {
	Subnets    []rawSubnet `json:"subnets"`
	DNS        []string    `json:"dns"`
	DomainName string      `json:"domain_name"`
	LeaseTime  string      `json:"lease_time"`
	BootURL    string      `json:"boot_url"`
}

type rawSubnet struct {
	Subnet     string `json:"subnet"`
	RangeStart string `json:"range_start"`
	RangeEnd   string `json:"range_end"`
	Router     string `json:"router"`
}

// Subnet is one network the cluster leases addresses on: what is a fact of
// that network, and nothing that is the same for every network.
type Subnet struct {
	Net        *net.IPNet
	RangeStart net.IP
	RangeEnd   net.IP
	Router     net.IP
}

// Key names the subnet in a KV key, "10.0.10.0-24". Not the CIDR
// notation: its slash would read as one more level of the key.
func (s *Subnet) Key() string {
	ones, _ := s.Net.Mask.Size()
	return fmt.Sprintf("%s-%d", s.Net.IP, ones)
}

// Config is the validated runtime configuration.
type Config struct {
	Subnets    []*Subnet
	DNS        []net.IP
	DomainName string
	LeaseTime  time.Duration
	BootURL    string
}

// SubnetFor returns the subnet that contains ip, or nil when none does.
// Subnets do not overlap, so at most one contains it.
func (c *Config) SubnetFor(ip net.IP) *Subnet {
	for _, s := range c.Subnets {
		if s.Net.Contains(ip) {
			return s
		}
	}
	return nil
}

// Parse validates JSON bytes and returns a runtime Config.
func Parse(data []byte) (*Config, error) {
	var r raw
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}

	subnets, err := parseSubnets(r.Subnets)
	if err != nil {
		return nil, err
	}

	var dns []net.IP
	for _, s := range r.DNS {
		ip, err := parseIPv4("dns", s)
		if err != nil {
			return nil, err
		}
		dns = append(dns, ip)
	}

	leaseTime := time.Hour
	if r.LeaseTime != "" {
		d, err := time.ParseDuration(r.LeaseTime)
		if err != nil {
			return nil, fmt.Errorf("invalid lease_time %q: %w", r.LeaseTime, err)
		}
		if d <= 0 {
			return nil, fmt.Errorf("lease_time must be positive")
		}
		leaseTime = d
	}

	// Rejected here, not when a packet is built: a longer name overruns
	// the file field and every answer to a booting client is malformed,
	// which the client shows only as a boot file it could not get.
	if len(r.BootURL) > maxBootURLLength {
		return nil, fmt.Errorf("boot_url is %d bytes, more than the %d the DHCP file field holds", len(r.BootURL), maxBootURLLength)
	}

	if _, err := url.Parse(r.BootURL); err != nil {
		return nil, fmt.Errorf("invalid boot_url %q: %w", r.BootURL, err)
	}

	return &Config{
		Subnets:    subnets,
		DNS:        dns,
		DomainName: r.DomainName,
		LeaseTime:  leaseTime,
		BootURL:    r.BootURL,
	}, nil
}

func parseSubnets(raws []rawSubnet) ([]*Subnet, error) {
	if len(raws) == 0 {
		return nil, fmt.Errorf("subnets: at least one subnet is required")
	}
	var subnets []*Subnet
	for _, r := range raws {
		s, err := parseSubnet(r)
		if err != nil {
			return nil, err
		}
		// Rejected, not resolved by order: a request from an address in
		// both would be answered from whichever is listed first.
		for _, other := range subnets {
			if other.Net.Contains(s.Net.IP) || s.Net.Contains(other.Net.IP) {
				return nil, fmt.Errorf("subnets %s and %s overlap", other.Net, s.Net)
			}
		}
		subnets = append(subnets, s)
	}
	return subnets, nil
}

func parseSubnet(r rawSubnet) (*Subnet, error) {
	_, network, err := net.ParseCIDR(r.Subnet)
	if err != nil {
		return nil, fmt.Errorf("invalid subnet %q: %w", r.Subnet, err)
	}
	if network.IP.To4() == nil {
		return nil, fmt.Errorf("subnet %q is not IPv4", r.Subnet)
	}

	rangeStart, err := parseIPv4("range_start", r.RangeStart)
	if err != nil {
		return nil, err
	}
	rangeEnd, err := parseIPv4("range_end", r.RangeEnd)
	if err != nil {
		return nil, err
	}
	if !network.Contains(rangeStart) || !network.Contains(rangeEnd) {
		return nil, fmt.Errorf("range %s-%s must be within subnet %s", rangeStart, rangeEnd, network)
	}
	if ipLess(rangeEnd, rangeStart) {
		return nil, fmt.Errorf("subnet %s: range_start > range_end", network)
	}

	router, err := parseIPv4("router", r.Router)
	if err != nil {
		return nil, err
	}
	if !network.Contains(router) {
		return nil, fmt.Errorf("router %s must be within subnet %s", router, network)
	}

	return &Subnet{
		Net:        network,
		RangeStart: rangeStart,
		RangeEnd:   rangeEnd,
		Router:     router,
	}, nil
}

func parseIPv4(field, value string) (net.IP, error) {
	ip := net.ParseIP(value)
	if ip == nil || ip.To4() == nil {
		return nil, fmt.Errorf("invalid %s %q", field, value)
	}
	return ip.To4(), nil
}

// Holder holds the current Config atomically, allowing it to be
// updated by a watcher goroutine while readers fetch the current value
// without locking.
type Holder struct {
	v atomic.Value // *Config
}

// NewHolder returns a Holder seeded with c.
func NewHolder(c *Config) *Holder {
	h := &Holder{}
	h.v.Store(c)
	return h
}

// Get returns the current Config. May return nil if the holder has not
// been initialized.
func (h *Holder) Get() *Config {
	v := h.v.Load()
	if v == nil {
		return nil
	}
	return v.(*Config)
}

// Set atomically replaces the held Config.
func (h *Holder) Set(c *Config) {
	h.v.Store(c)
}

// ipLess reports whether a is strictly less than b as 4-byte IPv4.
func ipLess(a, b net.IP) bool {
	a4 := a.To4()
	b4 := b.To4()
	for i := 0; i < 4; i++ {
		if a4[i] != b4[i] {
			return a4[i] < b4[i]
		}
	}
	return false
}
