# Orchestration Server

A Linux you boot from a USB drive. It turns a machine into a server that network-boots other machines and
runs a virtual machine on each of them, or installs Windows on them, all controlled from one web interface.

```
 Server ───────── network switch ───────── Client
   │              (one isolated VLAN)         │
 USB: orchestration-server.iso      USB: orchestration-client-ipxe.iso
```

## Getting started

1. Get the two images from the repository's **Releases** page, or [build them](docs/BUILDING.md).
2. Write `orchestration-server.iso` to a USB drive of 4 GB or more, and `orchestration-client-ipxe.iso` to one
   for each client. [balenaEtcher](https://etcher.balena.io) works, and so does [Rufus](https://rufus.ie). If
   Rufus asks for a mode, choose **DD image**. **This erases the USB drive.**
3. Start the server from its drive. The screen asks which network adapter the clients are on and for an
   administrator password. Then it shows the address of the web interface, `https://10.77.0.1` by default.
4. Connect your own computer to the same network and open that address. The browser warns about the
   certificate once, because the server made it itself.
5. Start a client from its iPXE drive. It appears in the list with its hardware and runs the QEMU hypervisor.
6. Under **Storage**, add the USB drive, NAS or Windows share that holds your ISO files.
7. Open the client. Under **Hardware**, choose an ISO or a local drive to boot from. Press **Start**, then
   **Console**.

To install Windows on a client's own drive instead:

1. Put a Windows 10 or 11 ISO (64-bit, for Intel and AMD) on the storage.
2. Open **Windows** on the server and make an answer file. The wizard asks for the edition, language, accounts,
   privacy, looks, apps to remove, your own scripts and more.
3. Open **Windows** on the client, choose the answer file and the drive, and confirm. **The drive is erased.**

The client then starts Windows from its own drive each time, until you give it another orchestration.
**Download** in the list of answer files gives you the `autounattend.xml` for use on other installation media.
That copy asks which drive to erase.

### Managing PCs that run Windows

Windows that the server installs has the **Windows agent**. For other PCs on the client network, open **Software**,
press **Set up another PC** and run the command shown there on that PC. Under **Software** you then add winget packages,
such as `7zip.7zip`, group them into package lists, and install them on any of these PCs. You can also install Windows
updates and run your own PowerShell commands. Jobs for a PC that is off wait until its Windows starts. The Windows wizard
can install a package list at the end of the setup.

Software and updates come from the internet, so set a router under **Network** first.

The server hands out network addresses, so only connect it to a network that has no other DHCP server.
Turn off Secure Boot on the clients (iPXE is not signed) and turn on VT-x or AMD-V. Clients need at least
2 GB of memory for the hypervisor alone, since it runs entirely from memory.

## What it does

| Part | How |
|---|---|
| Addresses and names | Kea (DHCP) and BIND (DNS). Clients get names such as `client-100.orch.lan`. |
| Boot files | One per client in the TFTP directory, `clients/uuid-….ipxe`, or `clients/mac-….ipxe` for machines without a usable UUID. |
| New clients | Start the QEMU hypervisor and report their hardware. |
| Hardware list | Everything Linux finds on a client. It updates when a device is plugged in or pulled, and with a button. |
| Hardware tests | Processor, memory, drives, network adapters and logged errors, each with passed or failed. Quick or thorough. Nothing is written to the drives. |
| Drive backup | A client's drive to a VHDX file on a USB drive, NAS or Windows share. The `qemu-img` command can be edited. |
| BitLocker | The recovery key of each encrypted drive, tested on the drive when you save it. |
| Windows | A wizard makes an answer file (`autounattend.xml`), and the server installs Windows with it on a client's own drive, without questions. |
| Windows agent | Restart, shut down, usage, software, updates and commands for PCs that run Windows. Installed by the wizard, or set up on existing PCs. |
| Software | winget packages and package lists, installed silently on one or more PCs, with a result for each package. |
| Windows updates | From the server, with optional updates and drivers if you want them, and a choice of when to restart. |
| Starting over | Delete a client, and it comes back as a new one the next time it starts. |
| QEMU hypervisor | Debian 13 with the version 7 kernel from backports, running from memory. |
| VM control | Start, shut down, pause, resume, reset, stop, start with the client. VNC console in the browser. |
| VM hardware | Cores, memory, BIOS or UEFI, whole local drives, an ISO, network adapters bridged to any of the client's adapters, including the one it booted from. |
| Dashboard | Processor, memory, swap, drives and network of the client and its VM, with graphs of the last hour. |
| Storage | For ISO files and backups: USB drive in the server, NFS or Windows share. The server can relay a share that clients can't reach. |
| Internet for clients | Off, unless you set a router under **Network**. |
| Saved data | On the server's boot USB, with download and restore under **Administration**. |

A paused VM's memory is not saved to disk. See
[docs/DESIGN.md](docs/DESIGN.md) for how the parts fit together and its security limits.

## Updating the server

Download a backup under **Administration**, then write the new ISO to the same USB drive. The server normally
finds its settings again. If it asks the first questions instead, restore the backup in the web interface.
Coming from version 1.0, always restore the backup, because the drive's layout has changed.
