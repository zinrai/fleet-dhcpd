// Copyright 2018 Cybozu, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// This file is adapted from
// https://github.com/cybozu-go/sabakan (sabakan/dhcpd/discover.go).
// The iPXE detection branch (Option 77 User Class) has been removed;
// only UEFI HTTP Boot detection (Option 60 Vendor Class) is retained.

package dhcp

import (
	"context"
	"strings"
	"time"

	"go.universe.tf/netboot/dhcp4"
)

// httpClientClass is the Vendor Class Identifier (Option 60) of UEFI HTTP
// Boot. The firmware sends it with a suffix, "HTTPClient:Arch:00016:...".
const httpClientClass = "HTTPClient"

// A prefix match, not an exact one: the architecture and UNDI version
// that follow differ per machine, and the answer does not depend on them.
func isHTTPBoot(pkt *dhcp4.Packet) bool {
	vcls, err := pkt.Options.String(dhcp4.OptVendorIdentifier)
	if err != nil {
		return false
	}
	return strings.HasPrefix(vcls, httpClientClass)
}

func (h *Handler) handleDiscover(ctx context.Context, pkt *dhcp4.Packet, intf netIface) (*dhcp4.Packet, error) {
	serverAddr, err := getIPv4AddrForInterface(intf)
	if err != nil {
		return nil, err
	}

	yourip, expiresAt, err := h.store.Allocate(ctx, pkt.HardwareAddr)
	if err != nil {
		return nil, err
	}

	opts, err := h.makeOptions()
	if err != nil {
		return nil, err
	}
	opts[dhcp4.OptServerIdentifier] = serverAddr
	// The time the lease has left, not the configured lease time: a lease
	// that is not renewed on this request expires sooner, and a client
	// told more would keep the address after another client can get it.
	opts[dhcp4.OptLeaseTime] = leaseTimeOption(time.Until(expiresAt))

	resp := &dhcp4.Packet{
		Type:          dhcp4.MsgOffer,
		TransactionID: pkt.TransactionID,
		Broadcast:     pkt.Broadcast,
		HardwareAddr:  pkt.HardwareAddr,
		YourAddr:      yourip,
		ServerAddr:    serverAddr,
		RelayAddr:     pkt.RelayAddr,
		Options:       opts,
	}

	if !isHTTPBoot(pkt) {
		return resp, nil
	}
	cfg := h.config.Get()
	if cfg == nil || cfg.BootURL == "" {
		return resp, nil
	}

	h.log.Info("HTTP Boot client; setting boot URL",
		"chaddr", pkt.HardwareAddr.String(),
		"yiaddr", yourip.String(),
		"boot_url", cfg.BootURL,
	)
	resp.BootFilename = cfg.BootURL
	// Not the URL alone: the firmware takes an offer for an HTTP Boot one
	// only when it carries this class back, and ignores it otherwise.
	opts[dhcp4.OptVendorIdentifier] = []byte(httpClientClass)

	return resp, nil
}
