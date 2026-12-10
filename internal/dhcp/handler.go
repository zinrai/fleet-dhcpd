// Copyright 2018 Cybozu, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// This file is adapted from
// https://github.com/cybozu-go/sabakan (sabakan/dhcpd/handler.go).
// The IPAM-driven makeOptions has been replaced with a direct read from
// configuration. Logging migrated to log/slog.

package dhcp

import (
	"context"
	"encoding/binary"
	"errors"
	"log/slog"
	"net"
	"time"

	"go.universe.tf/netboot/dhcp4"

	"github.com/zinrai/fleet-dhcpd/internal/config"
	"github.com/zinrai/fleet-dhcpd/internal/store"
)

// Handler is the DHCP message dispatcher.
type Handler struct {
	store  store.LeaseStore
	config *config.Holder
	log    *slog.Logger
}

// NewHandler returns a Handler bound to the given LeaseStore and config.
func NewHandler(s store.LeaseStore, cfg *config.Holder, log *slog.Logger) *Handler {
	return &Handler{store: s, config: cfg, log: log}
}

// request is one DHCP message with what was decided about it on arrival:
// the configuration in force and the subnet it belongs to. Every handler
// works from these, so a reply's options and its lease come from the same
// configuration even while a new one is being loaded.
type request struct {
	pkt   *dhcp4.Packet
	intf  netIface
	cfg   *config.Config
	scope store.Scope
}

// ServeDHCP dispatches based on DHCP message type.
func (h *Handler) ServeDHCP(ctx context.Context, pkt *dhcp4.Packet, intf netIface) (*dhcp4.Packet, error) {
	cfg := h.config.Get()
	if cfg == nil {
		return nil, errors.New("no configuration available")
	}
	subnet, addr, err := subnetOf(cfg, pkt, intf)
	if err != nil {
		return nil, err
	}
	if subnet == nil {
		h.log.Warn("ignored: the request belongs to no configured subnet",
			"type", pkt.Type.String(),
			"chaddr", pkt.HardwareAddr.String(),
			"addr", addr.String(),
		)
		return nil, errNoSubnet
	}
	req := &request{
		pkt:   pkt,
		intf:  intf,
		cfg:   cfg,
		scope: store.Scope{Subnet: subnet, LeaseTime: cfg.LeaseTime},
	}

	switch pkt.Type {
	case dhcp4.MsgDiscover:
		return h.handleDiscover(ctx, req)
	case dhcp4.MsgRequest:
		return h.handleRequest(ctx, req)
	case dhcp4.MsgDecline:
		return h.handleDecline(ctx, req)
	case dhcp4.MsgRelease:
		return h.handleRelease(ctx, req)
	case dhcp4.MsgInform:
		return h.handleInform(ctx, req)
	default:
		h.log.Error("unexpected DHCP message type", "type", pkt.Type.String())
	}
	return nil, errUnknownMsgType
}

func isSet(ip net.IP) bool {
	return ip != nil && !ip.IsUnspecified()
}

// subnetOf returns the subnet a request belongs to and the address that
// decided it. The subnet is nil when that address is in none.
//
// The client's own address when it has one, then the relay's, then the
// receiving interface's: a client renewing by unicast comes through no
// relay, and a relayed request arrives on an interface that is not in the
// client's subnet.
func subnetOf(cfg *config.Config, pkt *dhcp4.Packet, intf netIface) (*config.Subnet, net.IP, error) {
	if isSet(pkt.ClientAddr) {
		return cfg.SubnetFor(pkt.ClientAddr), pkt.ClientAddr, nil
	}
	// A DECLINE carries no client address: the address it refuses is the
	// one that says where the client is.
	if declined, err := pkt.Options.IP(dhcp4.OptRequestedIP); pkt.Type == dhcp4.MsgDecline && err == nil {
		return cfg.SubnetFor(declined), declined, nil
	}
	if isSet(pkt.RelayAddr) {
		return cfg.SubnetFor(pkt.RelayAddr), pkt.RelayAddr, nil
	}
	return subnetOfInterface(cfg, intf)
}

// Any address of the interface, not the first: an interface can carry
// more than one, and the one in a configured subnet need not come first.
func subnetOfInterface(cfg *config.Config, intf netIface) (*config.Subnet, net.IP, error) {
	addrs, err := intf.Addrs()
	if err != nil {
		return nil, nil, err
	}
	var first net.IP
	for _, addr := range addrs {
		ipnet, ok := addr.(*net.IPNet)
		if !ok || ipnet.IP.To4() == nil {
			continue
		}
		if first == nil {
			first = ipnet.IP.To4()
		}
		if subnet := cfg.SubnetFor(ipnet.IP); subnet != nil {
			return subnet, ipnet.IP.To4(), nil
		}
	}
	if first == nil {
		return nil, nil, errors.New("no IPv4 address for " + intf.Name())
	}
	return nil, first, nil
}

func getIPv4AddrForInterface(intf netIface) (net.IP, error) {
	addrs, err := intf.Addrs()
	if err != nil {
		return nil, err
	}
	for _, addr := range addrs {
		ipaddr, ok := addr.(*net.IPNet)
		if !ok {
			continue
		}
		ipaddr4 := ipaddr.IP.To4()
		if ipaddr4 != nil {
			return ipaddr4, nil
		}
	}
	return nil, errors.New("no IPv4 address for " + intf.Name())
}

func flattenIPv4s(ips []net.IP) []byte {
	buf := make([]byte, 0, 4*len(ips))
	for _, ip := range ips {
		v4 := ip.To4()
		if v4 == nil {
			continue
		}
		buf = append(buf, v4...)
	}
	return buf
}

// makeOptions returns dhcp4.Options that includes the common DHCP options
// derived from the request's configuration and subnet:
//
//   - Subnet Mask (1)
//   - Router (3)
//   - Domain Name Server (6)
//   - Domain Name (15)
//   - Lease Time (51)
//
// The Server Identifier (54) is set by callers.
func (req *request) makeOptions() dhcp4.Options {
	cfg := req.cfg
	opts := make(dhcp4.Options)

	opts[dhcp4.OptSubnetMask] = req.scope.Subnet.Net.Mask
	opts[dhcp4.OptRouters] = req.scope.Subnet.Router.To4()

	if len(cfg.DNS) > 0 {
		opts[dhcp4.OptDNSServers] = flattenIPv4s(cfg.DNS)
	}

	if cfg.DomainName != "" {
		opts[dhcp4.OptDomainName] = []byte(cfg.DomainName)
	}

	opts[dhcp4.OptLeaseTime] = leaseTimeOption(cfg.LeaseTime)

	return opts
}

func leaseTimeOption(d time.Duration) []byte {
	buf := make([]byte, 4)
	binary.BigEndian.PutUint32(buf, uint32(d.Seconds()))
	return buf
}
