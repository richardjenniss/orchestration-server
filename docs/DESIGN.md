# Design

## How a client boots

1. The iPXE drive asks for an address. Kea answers and names the server.
2. iPXE loads `boot.ipxe` from TFTP. That script tries `clients/uuid-<uuid>.ipxe`, then
   `clients/mac-<mac>.ipxe`, then `inventory.ipxe`. The drive itself never needs an update.
3. Both the inventory and the hypervisor are the same Debian image with a different `orch.mode`. The kernel
   and file system come over HTTP and run from memory, so a client keeps running while the server restarts.
4. `orch-agent` connects to the server and sends the inventory. The server saves it and, for a hypervisor,
   can now send commands.

The server rewrites the boot files whenever something changes. Some boards ship with a placeholder UUID, or
two boards share one. Those clients are identified by MAC address instead.

## Connections

The agent always dials the server, never the other way round. Commands, status and the VNC screen all use
that TLS connection, so a client has no open control port. The boot file carries the fingerprint of the
server's certificate and a key for the client.

QEMU runs in its own systemd unit. It survives a restart of the agent, the server or the connection.

## Networking on the client

The boot adapter becomes a port of the bridge `br0`, which carries the client's own address and any virtual
adapter that shares it. Every other adapter gets a bridge of its own when a VM uses it, and the hypervisor
takes no address there.

## ISO storage

USB drives are mounted read-only and shared over NFS. Some file systems, exFAT among them, can't be shared
that way, and a NAS may be on a network the clients can't reach. In both cases the server relays the ISO over
HTTP, with a signed link for that one file, and QEMU reads from it directly.

## The server's USB drive

The system partition is read-only. The last partition is the save area. It grows to fill the drive on the
first start and holds the settings (one JSON file, replaced atomically) and the DHCP leases.

## Security limits

- Everything rests on the client network being isolated. TFTP and the boot images are not encrypted, so
  anyone on that network could read a client's boot file, including its key, or run a rival DHCP server.
- A VM with an adapter on the client network is on that network too.
- Passwords of Windows shares are stored readable in the save area and in backups. Clients that mount such a
  share directly receive its password.
