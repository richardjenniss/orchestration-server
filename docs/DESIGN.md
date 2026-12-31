# Design

## How a client boots

1. The iPXE drive asks for an address. Kea answers and names the server.
2. iPXE loads `boot.ipxe` from TFTP. That script tries `clients/uuid-<uuid>.ipxe`, then
   `clients/mac-<mac>.ipxe`, then `new-client.ipxe`. The drive itself never needs an update.
3. A new client starts the default orchestration, the QEMU hypervisor. A client without an orchestration
   starts the same Debian image with a different `orch.mode` and waits. The kernel and file system come over
   HTTP and run from memory, so a client keeps running while the server restarts.
4. `orch-agent` connects to the server and sends the hardware inventory. The server saves it, gives a new
   client its key, and can now send commands.

Deleting a client removes its record and its boot file. The machine then takes step 2 as a new client.

The server rewrites the boot files whenever something changes. Some boards ship with a placeholder UUID, or
two boards share one. Those clients are identified by MAC address instead.

## Connections

The agent always dials the server, never the other way round. Commands, status and the VNC screen all use
that TLS connection, so a client has no open control port. The boot file carries the fingerprint of the
server's certificate and a key for the client.

QEMU runs in its own systemd unit. It survives a restart of the agent, the server or the connection.

## Hardware changes

The agent listens to the kernel's device events and sends a new inventory a moment after something was plugged
in or pulled. The refresh button also makes the SATA and PCI controllers look again, for devices that don't
announce themselves.

## Hardware tests

Tests and VMs exclude each other. The processor and memory tests use stress-ng, or memtester for the thorough
memory test. Drives are only read: their health report and self-test (smartctl), then samples across the
drive or every sector. Network adapters are checked for a link, their own self-test, damaged packets and, on
the client network, the download speed from the server. If a client crashes during a test, the server reports
that test as failed.

## Drive backups

The agent mounts the target, runs the command from the web interface in a shell, and removes the incomplete
file if it fails or is canceled. It refuses to overwrite a file. The VM has to be stopped, because a copy of a
drive that is being written to would be damaged.

Clients mount a NAS or Windows share directly. A USB drive in the server, or a share that only the server
reaches, is normally read-only. For the time of a backup the server makes it writable and shares it with that
client through Samba, with a password made for this purpose.

## BitLocker keys

A client reads the IDs of a BitLocker drive's recovery keys with `cryptsetup`. A recovery key that you enter is
tested on the drive first, then saved on the server under those IDs, so it is found again when the drive moves to
another client. The list of clients in the web interface never contains a key, only a request for that one key
returns it. The log doesn't contain any.

## Windows on a client's own drive

The wizard's choices are saved as they are, and `internal/unattend` makes the `autounattend.xml` from them when
it is needed. It follows the approach of
[unattend-generator](https://github.com/cschneegans/unattend-generator) by Christoph Schneegans and contains
scripts and lists from it (MIT license, in `internal/unattend/data`). Not taken over: AppLocker, tools for
virtual machines, your own disk layouts, your own XML components and the import of an existing file.

An installation has two halves:

1. **Copying.** The client runs as a hypervisor and starts Windows Setup in a temporary VM. The VM has the chosen
   drive, the ISO and a small CD with the answer file, and no network. Setup's first phase runs a script that
   partitions the drive, applies the edition with DISM and writes the boot files. Nothing in this phase depends on
   the machine, so Setup needs no network or storage drivers for it. The script then
   turns the VM off, and a restart ends QEMU too: a second start from the ISO would erase the drive again. The
   agent checks a marker file on the drive, because only that proves that all went well.
2. **Finishing.** The server changes the client's boot file so that iPXE starts the drive, and restarts the
   client. Windows now finds the real hardware and finishes its setup. If the answer file signs in once by
   itself, Windows then calls the server at `/windows/<key>/ready`.

With UEFI, iPXE finds the drive by the identifier of its EFI partition. With BIOS it uses the drive number that
the BIOS reported while Linux ran, or tries the second and then the first drive. The agent also adds Windows to
the UEFI boot menu, in the last place, so that the iPXE drive stays first and the server keeps control.

If the client loses power while Windows is copied, the installation counts as failed and does not start again
by itself.

Limits:

- The drive needs 32 GB or more. Drives behind Intel VMD (RST or RAID mode) are refused, because Windows has no
  driver for them on its ISO. Turn VMD off in the BIOS setup.
- The script replaces Setup's own pages, so Microsoft's hardware requirements (TPM, processor) are not checked.
- While Windows runs, the server has no console for that client.

## The Windows agent

`orch-agent.exe` is a Windows service. Like the Linux agent it dials the server and trusts only the certificate it was
told, so the PC needs no open port and the server no Windows password. It reaches the server by address, and after the
address was changed by the name `server.<domain>`. When the server has another version of it, the agent replaces itself
as soon as no job runs.

- **Windows from the wizard:** the agent is on the CD with the answer file, together with a key for this client. It is
  set up before the first sign-in and needs no network for that.
- **Other PCs:** the server hands out the program with its address, its certificate's fingerprint and an enrollment key
  attached. The PC becomes the client with the same UUID and network adapter, or a new one.

The server keeps the jobs of each PC in line and hands over one at a time. The agent writes each job and its progress to
disk, so the outcome survives a restart, and the same job never runs twice. After a restart in the middle of a package
list the agent goes on with the next package. Other jobs then count as failed.

**winget** is made for people who are signed in, and the command does not exist for a service. The agent starts the
program from its folder instead, with the libraries it needs on the path. Microsoft does not support winget in this way,
though it is widely used. If winget is missing or too old, the agent installs the current one from Microsoft's GitHub
releases. The agent asks for an installer for the whole PC first. If the package does not say what its installer does, it
runs without that question, and the agent then checks that the program did not end up in the system account, where nobody
could use it. In that case the package counts as failed. Packages that only install for one person can't be installed.

**Windows updates** go through the Windows Update Agent, one update at a time. After a restart that the server
arranged, it searches again, up to three more times.

Commands run in Windows PowerShell as the system account.

## Networking on the client

The boot adapter becomes a port of the bridge `br0`, which carries the client's own address and any virtual
adapter that shares it. Every other adapter gets a bridge of its own when a VM uses it, and the hypervisor
takes no address there.

## ISO files

USB drives are mounted read-only and shared over NFS. Some file systems, exFAT among them, can't be shared
that way, and a NAS may be on a network the clients can't reach. In both cases the server relays the ISO over
HTTP, with a signed link for that one file, and QEMU reads from it directly.

## The server's USB drive

Both images are ISO files that also start when they are written to a USB drive. An ISO can't be changed, so
the server keeps its save area behind it: up to 1 GB that starts 2 GB into the drive, made on the first start.
It holds the settings (one JSON file, replaced atomically) and the DHCP leases. Writing a newer ISO to the
same drive normally leaves that area alone, and the server finds its settings again.

`orch-setup` looks for a place in this order:

1. Behind the ISO on the boot drive.
2. In a file `orch-data.img`, when a tool copied the files of the ISO to a normal USB drive (Rufus calls this
   ISO mode).
3. On any drive with an ext4 file system named `ORCH-DATA`. This is for a server that starts from a disc.
4. Nowhere. The server works, but says on its screen and in the web interface that it forgets everything at a
   restart.

## Security limits

- Everything rests on the client network being isolated. TFTP and the boot images are not encrypted, so
  anyone on that network could read a client's boot file, including its key, or run a rival DHCP server.
- A VM with an adapter on the client network is on that network too.
- An administrator can run any command as root on a client, through the backup command.
- An administrator can also run anything on a PC with the Windows agent. The saved keys in the state and in backups let
  their holder connect as such a PC, and the enrollment key lets a machine register as one. The program for other PCs
  contains that key. It is loaded without encryption, but the command that loads it checks its checksum.
- Windows answer files hold the passwords of the new accounts, the Wi-Fi password and the product key. They are
  stored readable in the save area and in backups, and Windows itself needs them that way in the file. The script
  that ends the setup removes the file from the new computer.
- BitLocker recovery keys are stored readable in the save area, because the server uses them without anyone there.
  A settings backup contains them only when it has a password, which encrypts the whole file (AES-256-GCM, with a
  key made by Argon2id). Deleting a client deletes the keys of its drives.
- Passwords of Windows shares are stored readable in the save area and in backups without a password. Clients that mount such a
  share directly receive its password.
