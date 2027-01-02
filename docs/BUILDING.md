# Building the images

GitHub Actions builds both images: run the **Build images** workflow. To also publish them, create a release with a
new tag such as `v1.0.0` on GitHub's release page, or push the tag. The images are added to the release when the
build is done.

To build on your own Debian 13 or Ubuntu 24.04 machine, with about 5 GB of free space:

```sh
sudo apt install mmdebstrap debian-archive-keyring squashfs-tools rsync mtools dosfstools xorriso kmod \
  grub-pc-bin grub-common liblzma-dev build-essential curl xz-utils python3-virt-firmware golang
sudo image/build.sh      # results in dist/
```

Go must be at least the version named in `go.mod`. After changing only the Go code or the web interface,
`sudo image/40-assemble.sh` is enough.

| Path | Content |
|---|---|
| `cmd/orchd`, `internal/server` | The server: web interface, API, DHCP/DNS/TFTP configuration, console dialog |
| `cmd/orch-agent`, `internal/agent` | The client's agent: hardware list, status, QEMU, hardware tests, backup and restore |
| `cmd/orch-winagent`, `internal/winagent` | The agent for Windows PCs, built with `GOOS=windows` and handed out by the server |
| `cmd/orch-signin`, `internal/signin` | Checks people with the LDAP server for programs in the containers of services that can't do that |
| `cmd/orch-linuxagent`, `internal/debinst` | The agent for Linux, and what it does inside the Debian installer |
| `internal/image` | What a drive backup looks like, for both sides |
| `internal/glpi`, `internal/netscan` | Writes assets to GLPI, reads network devices over SNMP |
| `internal/label` | Draws asset labels and prints them on a Brother PT-E550W |
| `internal/svc` | What runs in the containers of the server's own services (LDAP, GLPI, MediaWiki, Wazuh, NetFlow, MQTT, Node-RED, Home Assistant), certificates, LDAP directory |
| `internal/nettest`, `internal/netflow`, `internal/rawnet` | Network tests, NetFlow reports, and reading frames from an adapter |
| `internal/switches` | Sets VLANs on the ports of switches: SNMP, MikroTik, UniFi |
| `internal/vulns` | The lists of known vulnerabilities and ends of support, and the comparison of a machine with them |
| `internal/winread`, `internal/regf` | Read a Windows installation from its files |
| `internal/unattend` | Makes `autounattend.xml` files |
| `internal/proto` | Messages between the two |
| `web/static` | The web interface, plain JavaScript without a build step |
| `image` | The scripts and files that make the two ISO images |

`go test ./...` runs the tests. To run the server without changing your machine:

```sh
go run ./cmd/orchd serve -dev -root /tmp/orch/root -data /tmp/orch/data -tftp /tmp/orch/tftp \
  -storage /tmp/orch/storage -socket /tmp/orch/sock -http :8080 -https :8443
```
