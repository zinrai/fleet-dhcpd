// Copyright 2018 Cybozu, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// The lease-tracking design (single key holding all leases, CAS retry
// loop, declined entries stored alongside live leases) is adapted from
// https://github.com/cybozu-go/sabakan (sabakan/models/etcd/dhcp.go).
// The persistence layer has been rewritten for Consul KV CAS.

package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"path"
	"time"

	"github.com/hashicorp/consul/api"

	"github.com/zinrai/fleet-dhcpd/internal/config"
)

// declinedPrefix is the prefix used to record declined IPs alongside live
// leases. A real MAC address never starts with these bytes, so it cannot
// collide with a valid lease key.
const declinedPrefix = "declined:"

// maxCASRetries bounds the CAS retry loop. With healthy Consul and modest
// concurrency, completion in 1-2 attempts is typical. The bound prevents
// pathological busy loops when Consul is unreachable or the lease set is
// being thrashed.
const maxCASRetries = 32

// leaseRecord is the per-lease JSON entry stored inside the leases key.
type leaseRecord struct {
	IP        string    `json:"ip"`
	ExpiresAt time.Time `json:"expires_at"`
}

// leaseSet is the full set of leases serialized into a single Consul KV
// value. The map key is either a MAC address string (live lease) or a
// "declined:<ip>" pseudo-key.
type leaseSet map[string]leaseRecord

func (ls leaseSet) inUse(ip net.IP, now time.Time) bool {
	target := ip.To4().String()
	for _, l := range ls {
		if l.IP != target {
			continue
		}
		if now.Before(l.ExpiresAt) {
			return true
		}
	}
	return false
}

func (ls leaseSet) gc(now time.Time) {
	for k, l := range ls {
		if !now.Before(l.ExpiresAt) {
			delete(ls, k)
		}
	}
}

// ConsulStore is a LeaseStore that keeps state in Consul KV. The leases
// of one subnet live in a single key and are updated via CAS to serialize
// concurrent writes across instances.
type ConsulStore struct {
	client   *api.Client
	kvPrefix string
	log      *slog.Logger
}

// NewConsulStore returns a ConsulStore that uses the given Consul client
// and KV prefix.
func NewConsulStore(client *api.Client, kvPrefix string, log *slog.Logger) *ConsulStore {
	return &ConsulStore{
		client:   client,
		kvPrefix: kvPrefix,
		log:      log,
	}
}

// A key per subnet, not one for the cluster: clients booting in one subnet
// then contend for writes with that subnet alone, and a value holds no
// more leases than the subnet has addresses.
func (s *ConsulStore) leasesKey(subnet *config.Subnet) string {
	return path.Join(s.kvPrefix, "leases", subnet.Key())
}

// readLeases fetches the current leaseSet from Consul along with its
// ModifyIndex. An empty result is returned with index 0 when the key
// does not exist yet.
func (s *ConsulStore) readLeases(ctx context.Context, key string) (leaseSet, uint64, error) {
	pair, _, err := s.client.KV().Get(key, (&api.QueryOptions{}).WithContext(ctx))
	if err != nil {
		return nil, 0, fmt.Errorf("consul get %s: %w", key, err)
	}
	if pair == nil {
		return make(leaseSet), 0, nil
	}
	var ls leaseSet
	if err := json.Unmarshal(pair.Value, &ls); err != nil {
		return nil, 0, fmt.Errorf("decode leases: %w", err)
	}
	if ls == nil {
		ls = make(leaseSet)
	}
	return ls, pair.ModifyIndex, nil
}

func (s *ConsulStore) writeLeasesCAS(ctx context.Context, key string, ls leaseSet, modifyIndex uint64) (bool, error) {
	data, err := json.Marshal(ls)
	if err != nil {
		return false, fmt.Errorf("encode leases: %w", err)
	}
	pair := &api.KVPair{
		Key:         key,
		Value:       data,
		ModifyIndex: modifyIndex,
	}
	ok, _, err := s.client.KV().CAS(pair, (&api.WriteOptions{}).WithContext(ctx))
	if err != nil {
		return false, fmt.Errorf("consul cas: %w", err)
	}
	return ok, nil
}

func (s *ConsulStore) Allocate(ctx context.Context, scope Scope, hwaddr net.HardwareAddr) (net.IP, time.Time, error) {
	leasesKey := s.leasesKey(scope.Subnet)
	key := hwaddr.String()

	for attempt := 0; attempt < maxCASRetries; attempt++ {
		ls, idx, err := s.readLeases(ctx, leasesKey)
		if err != nil {
			return nil, time.Time{}, err
		}

		now := time.Now()
		ls.gc(now)

		existing, held := ls[key]
		// Returned as it is, not renewed: one boot asks several times
		// within minutes, and every instance hears each DISCOVER, so a
		// write per request makes all of them contend for the leases
		// key. Half, as a client renews at half of the time it was
		// given.
		if held && existing.ExpiresAt.Sub(now) >= scope.LeaseTime/2 {
			return net.ParseIP(existing.IP).To4(), existing.ExpiresAt, nil
		}

		var chosen net.IP
		if held {
			chosen = net.ParseIP(existing.IP).To4()
		} else {
			chosen = firstFreeIP(ls, scope.Subnet, now)
		}
		if chosen == nil {
			return nil, time.Time{}, errors.New("no IP available in pool")
		}

		expiresAt := now.Add(scope.LeaseTime)
		ls[key] = leaseRecord{
			IP:        chosen.String(),
			ExpiresAt: expiresAt,
		}

		ok, err := s.writeLeasesCAS(ctx, leasesKey, ls, idx)
		if err != nil {
			return nil, time.Time{}, err
		}
		if ok {
			return chosen, expiresAt, nil
		}
		s.log.Debug("CAS retry on Allocate", "attempt", attempt+1, "chaddr", key)
	}
	return nil, time.Time{}, fmt.Errorf("CAS retries exhausted on Allocate")
}

func firstFreeIP(ls leaseSet, subnet *config.Subnet, now time.Time) net.IP {
	start := ipToUint32(subnet.RangeStart)
	end := ipToUint32(subnet.RangeEnd)
	for n := start; n <= end; n++ {
		ip := uint32ToIP(n)
		if !ls.inUse(ip, now) {
			return ip
		}
	}
	return nil
}

func (s *ConsulStore) Renew(ctx context.Context, scope Scope, ip net.IP, hwaddr net.HardwareAddr) error {
	leasesKey := s.leasesKey(scope.Subnet)
	key := hwaddr.String()
	target := ip.To4().String()

	for attempt := 0; attempt < maxCASRetries; attempt++ {
		ls, idx, err := s.readLeases(ctx, leasesKey)
		if err != nil {
			return err
		}

		existing, ok := ls[key]
		if !ok {
			return errors.New("no lease for " + key)
		}
		if existing.IP != target {
			return fmt.Errorf("lease IP mismatch for %s: have %s, requested %s", key, existing.IP, target)
		}

		existing.ExpiresAt = time.Now().Add(scope.LeaseTime)
		ls[key] = existing

		ok, err = s.writeLeasesCAS(ctx, leasesKey, ls, idx)
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
		s.log.Debug("CAS retry on Renew", "attempt", attempt+1, "chaddr", key)
	}
	return fmt.Errorf("CAS retries exhausted on Renew")
}

func (s *ConsulStore) Release(ctx context.Context, scope Scope, ip net.IP, hwaddr net.HardwareAddr) error {
	leasesKey := s.leasesKey(scope.Subnet)
	key := hwaddr.String()
	target := ip.To4().String()

	for attempt := 0; attempt < maxCASRetries; attempt++ {
		ls, idx, err := s.readLeases(ctx, leasesKey)
		if err != nil {
			return err
		}

		existing, ok := ls[key]
		if !ok {
			return nil
		}
		if existing.IP != target {
			return fmt.Errorf("lease IP mismatch on release: have %s, requested %s", existing.IP, target)
		}

		delete(ls, key)

		ok, err = s.writeLeasesCAS(ctx, leasesKey, ls, idx)
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
		s.log.Debug("CAS retry on Release", "attempt", attempt+1, "chaddr", key)
	}
	return fmt.Errorf("CAS retries exhausted on Release")
}

func (s *ConsulStore) Decline(ctx context.Context, scope Scope, ip net.IP, hwaddr net.HardwareAddr) error {
	leasesKey := s.leasesKey(scope.Subnet)
	key := hwaddr.String()
	declinedKey := declinedPrefix + ip.To4().String()

	for attempt := 0; attempt < maxCASRetries; attempt++ {
		ls, idx, err := s.readLeases(ctx, leasesKey)
		if err != nil {
			return err
		}

		// Drop any live lease for this MAC.
		delete(ls, key)

		ls[declinedKey] = leaseRecord{
			IP:        ip.To4().String(),
			ExpiresAt: time.Now().Add(24 * time.Hour),
		}

		ok, err := s.writeLeasesCAS(ctx, leasesKey, ls, idx)
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
		s.log.Debug("CAS retry on Decline", "attempt", attempt+1, "chaddr", key)
	}
	return fmt.Errorf("CAS retries exhausted on Decline")
}
