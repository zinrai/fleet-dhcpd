// Copyright 2018 Cybozu, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// This file is adapted from
// https://github.com/cybozu-go/sabakan (sabakan/dhcpd/release.go).

package dhcp

import (
	"context"

	"go.universe.tf/netboot/dhcp4"
)

func (h *Handler) handleRelease(ctx context.Context, req *request) (*dhcp4.Packet, error) {
	pkt := req.pkt
	serverAddr, err := getIPv4AddrForInterface(req.intf)
	if err != nil {
		return nil, err
	}

	serverIdentifier, err := pkt.Options.IP(dhcp4.OptServerIdentifier)
	if err != nil {
		return nil, err
	}

	if !serverAddr.Equal(serverIdentifier) {
		h.log.Warn("requested release with inconsistent server id",
			"chaddr", pkt.HardwareAddr.String(),
			"server_identifier", serverIdentifier.String(),
		)
		return nil, errNotChosen
	}

	if err := h.store.Release(ctx, req.scope, pkt.ClientAddr, pkt.HardwareAddr); err != nil {
		return nil, err
	}

	h.log.Info("released address",
		"chaddr", pkt.HardwareAddr.String(),
		"ciaddr", pkt.ClientAddr.String(),
	)
	return nil, errNoAction
}
