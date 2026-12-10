# fleet-dhcpd

An HA DHCP server for physical server provisioning over UEFI HTTP Boot.
Multiple instances share lease state through Consul KV, so any single
instance can be restarted without service interruption. One cluster
serves many networks: each network's DHCP relay forwards to it.

The motivation was to have a production DHCP server that can be
restarted at any time. The architecture of sabakan fit this requirement,
so fleet-dhcpd is built on it.

The architecture of fleet-dhcpd is derived from [sabakan][sabakan]:
multiple DHCP instances share lease state through a consensus-backed
key-value store, with no instance-level state. The DHCP handler in
`internal/dhcp/` is adapted from sabakan's `dhcpd/` package. Lease state
is shared through Consul KV (sabakan uses etcd).

```mermaid
flowchart LR
    Client[DHCP client]

    subgraph Fleet["fleet-dhcpd cluster"]
        D1[fleet-dhcpd]
        D2[fleet-dhcpd]
        D3[fleet-dhcpd]
    end

    subgraph Consul["Consul cluster"]
        KV[(KV store)]
    end

    Client -. broadcast .-> D1
    Client -. broadcast .-> D2
    Client -. broadcast .-> D3

    D1 <--> KV
    D2 <--> KV
    D3 <--> KV
```

[sabakan]: https://github.com/cybozu-go/sabakan

## Scope

- DHCPv4 message handling: DISCOVER, REQUEST, DECLINE, RELEASE, INFORM
- UEFI HTTP Boot client detection (Option 60 Vendor Class `HTTPClient`)
- For such a client, the configured URL as BootFilename, and the Vendor
  Class `HTTPClient` the firmware requires in the answer
- Any number of subnets, a request answered from the one it came from:
  through a DHCP relay, or on a network an instance is attached to
- Shared lease state in Consul KV with CAS-based concurrency control,
  the leases of each subnet in a key of their own
- A lease with more than half of its time left is answered without a
  write, and the client is told the time left
- At most 128 requests handled at once; a request beyond that is dropped,
  and the client sends it again
- Configuration in Consul KV, read on startup and watched for changes

## Bootstrap

Write the configuration into Consul KV. See `config.json.example` for the
schema.

    consul kv put fleet-dhcpd/clusters/provisioning/config @config.json

## Run

    sudo fleet-dhcpd -kv-prefix fleet-dhcpd/clusters/provisioning

`-kv-prefix` is the Consul KV prefix that holds the `config` key and the
leases. It is required, and the only setting on the command line.

Required capabilities: `CAP_NET_BIND_SERVICE` (UDP port 67) and
`CAP_NET_RAW` (raw socket for DHCP packet I/O).

fleet-dhcpd listens on UDP port 67 of every address the host has. A DHCP
request is broadcast, to no address of the server's, so there is no
address to listen on that would select the requests. Which requests are
answered is decided by the configured subnets (see
[Subnets and relays](#subnets-and-relays)); where a request must not come
from at all, such as an interface facing outside, drop it with a firewall.

Consul connection follows standard Consul environment variables:
`CONSUL_HTTP_ADDR`, `CONSUL_HTTP_TOKEN`, etc. Defaults to
`localhost:8500`.

## Configuration schema

JSON written to `<kv-prefix>/config`:

| Field | Type | Required | Description |
|---|---|---|---|
| `subnets` | []object | yes | The networks to lease addresses on, at least one; they must not overlap |
| `subnets[].subnet` | string | yes | Subnet in CIDR notation |
| `subnets[].range_start` | string | yes | First IP in the offer range, within the subnet |
| `subnets[].range_end` | string | yes | Last IP in the offer range, within the subnet |
| `subnets[].router` | string | yes | Default gateway offered to clients, within the subnet |
| `dns` | []string | no | DNS servers offered to clients |
| `domain_name` | string | no | Domain name offered to clients |
| `lease_time` | string | no | Duration string, default `1h` |
| `boot_url` | string | no | URL of the EFI binary a UEFI HTTP Boot client fetches and starts, at most 127 bytes |

Everything outside `subnets` is the same for every subnet.

Configuration is reloaded automatically when the Consul KV value changes.
Invalid updates are logged and ignored; the previous valid configuration
continues in effect. To serve one more network, add its subnet to the
list.

## Subnets and relays

A request is answered from the subnet that contains, in this order:

1. the client's own address, when the request carries one (a renewal,
   a release)
2. the address a DECLINE refuses
3. the relay's address (`giaddr`), when the request came through a relay
4. an address of the interface the request arrived on

A request that belongs to no configured subnet is not answered, and is
logged.

On a network other than the instances' own, point the DHCP relay at the
instances. The relay's address has to be in the clients' subnet, since it
is what selects the subnet. Either form works:

- every instance's address: all of them answer, and the client takes one
- one address shared by the instances and held by one of them at a time:
  whichever holds it answers, from the same leases as the others

The instances need a route to each subnet: an answer goes to the relay,
and a client renews with an instance directly.

## Operations

Rolling restart for maintenance:

    # On host A
    systemctl stop fleet-dhcpd
    # ... apply update ...
    systemctl start fleet-dhcpd
    # On host B (after host A is back)
    systemctl stop fleet-dhcpd
    systemctl start fleet-dhcpd

Update configuration cluster-wide:

    consul kv put fleet-dhcpd/clusters/provisioning/config @new-config.json

All instances detect the change via blocking query and reload.

Decommission:

    systemctl stop fleet-dhcpd
    consul kv delete -recurse fleet-dhcpd/clusters/provisioning

## License

Apache License 2.0. See [LICENSE](./LICENSE) and [NOTICE](./NOTICE).

DHCP handler code is adapted from [sabakan][sabakan] (Apache 2.0).
