# Orchestration Server

A Linux you boot from a USB drive. It turns a machine into a server that network-boots other machines and
runs a virtual machine and Linux containers on each of them, installs Windows on them, starts their own systems or turns them into
iSCSI storage, all controlled from one web interface.

```
 Server ───────── network switch ───────── Client
   │              (one isolated VLAN)         │
 USB: orchestration-server.iso      network boot, or USB: orchestration-client-ipxe.iso
```

## Getting started

1. Get the two images from the repository's **Releases** page, or [build them](docs/BUILDING.md).
2. Write `orchestration-server.iso` to a USB drive of 4 GB or more. Clients that can't boot from the network
   need a USB drive with `orchestration-client-ipxe.iso`. [balenaEtcher](https://etcher.balena.io) works, and so does [Rufus](https://rufus.ie). If
   Rufus asks for a mode, choose **DD image**. **This erases the USB drive.**
3. Start the server from its drive. The screen asks which network adapter the clients are on and for an
   administrator password. Then it shows the address of the web interface, `https://10.77.0.1` by default.
4. Connect your own computer to the same network and open that address. The browser warns about the
   certificate once, because the server made it itself.
5. In the client's BIOS setup, turn Secure Boot off, turn network boot (PXE) on and put it first in the boot
   order. Or put the USB drive first. Start the client. It appears in the list with its hardware and runs the QEMU hypervisor.
6. Under **Storage**, format a drive in the server, or add a drive, NAS or Windows share that already holds your ISO files.
   **Upload** copies ISO files there from your browser.
7. Open the client on the left and choose **Deploy new VM** under **Hypervisor**. The new VM is
   then below its client. Open its **Hardware** to insert a disc into the CD/DVD drive or add a hard disk. Press **Start**, then **Console**. It opens in a window of its own.

To install Windows on a client's own drive instead:

1. Put a Windows 10 or 11 ISO (64-bit, for Intel and AMD) on the storage.
2. On the server, open **Deployments**, **Windows**, **Windows 11** and make an answer file. The wizard asks for the edition, language, accounts,
   privacy, looks, apps to remove, your own scripts and more.
3. On the client, open **Boot menu** under **This PC**, choose **Windows** under **Deployments**, then the answer file and the drive, and confirm. **The drive is erased.**

The wizard can include the **VirtIO drivers**, which the server downloads, so that the same Windows also runs in the
client's VM with fast VirtIO drives. It can add drivers from other ISO files, or **pause before the drive is erased** so
that you choose them then. A client with an Intel RST or VMD storage controller needs this.

**Windows Server 2025** has a wizard of its own, under **Deployments**, **Windows**, **Server**: Standard or Datacenter, with a desktop or as Server Core, a fixed address,
Active Directory (a new domain, an extra domain controller, or a member), and roles with their settings: certificate
authority, NPS, DHCP, DNS, file server, IIS, print server, Hyper-V, WSUS and Remote Desktop. Every other role and feature
can be ticked in a list. You can add and remove roles later on the client's page **Manage Windows** or, for a VM, **OS in this VM** under its **Summary**. An installation can run on
the machine itself or in a VM of the client.

**A server as a template.** On the Windows page of a server with our agent, **Save as template** reads what it is set up to do:
roles and features, Active Directory, accounts, shared folders, DNS, DHCP, websites, scheduled tasks, firewall rules, printers
and RADIUS clients. That changes nothing on the server, which can be Windows Server 2016 or newer. Look at the list under
**Deployments**, **Windows**, **Server templates**, untick what you don't want, and choose the template when you install a new
Windows Server 2025, or on the Windows page of a server that runs. Afterwards **Compare** shows what is different. A schedule can do that
regularly and tell you what somebody changed. Passwords, private keys, files and the settings of programs are not in a template.

To move an existing Windows in a client's VM from SATA to VirtIO, use **Prepare for VirtIO** on the VM's page
**OS in this VM**. It installs the drivers, tries them with a small temporary drive, and then changes the VM. If you install Windows by
hand in the VM, add a second CD/DVD drive with the `virtio-win` ISO and use **Load driver** in Windows Setup.

The client then starts Windows from its own drive each time, until you choose something else in its boot menu.
**Download** in the list of answer files gives you the `autounattend.xml` for use on other installation media.
That copy asks which drive to erase.

To add machines to GLPI, open **GLPI** on the server and enter its address and an account. In GLPI, the REST API
has to be on, with "Enable login with credentials" (both under **Setup > General > API**). Then tick the clients, VMs and
containers and press **Preview and send**. Windows is read from a drive while the VM is off, or by our agent in a running VM,
otherwise only the hardware is sent. A GLPI outside the client
network is reached through the router or second adapter under **Network**.

The server hands out network addresses, so only connect it to a network that has no other DHCP server. Clients
in another network can use it too, see [Clients in another network](#clients-in-another-network).
Turn off Secure Boot on the clients (iPXE is not signed) and turn on VT-x or AMD-V. Clients need at least
2 GB of memory for the hypervisor alone, since it runs entirely from memory.

### Installing Linux on a client

On the client, open **Boot menu** under **This PC** and choose **Linux** under **Deployments**. The server offers
[Debian Server 13 with kernel 7.3, hardened to CIS Level 1](https://github.com/richardjenniss/Debian_Server_Trixie_Kernel7.3_CIS_L1).

1. On the server, open **Deployments**, **Linux**, **Debian 13 CIS L1**. Get the installer onto a storage: **Download** takes the newest release from GitHub and checks its checksum. Without
   internet on the server, download the ISO elsewhere and use **Upload ISO**.
2. Optional: make a **profile** there with the administrator, the passwords, the network, the packages and the agent. Then you only
   enter the name and the drive for each client.
3. In the boot menu of the client, choose the profile or enter everything, choose the drive, and confirm. **The drive is erased.**

The client restarts, loads the installer over the network and installs without questions. The page shows the progress.
Afterwards the client starts Linux each time, until you choose something else in its boot menu. It needs 3 GB of memory
and a drive of 20 GB that is not a USB drive.

The **Linux agent** is ticked by default: restart, shut down, usage, updates, packages and shell commands from the server. It
connects out to the server and opens no port. To remove it later, run `sudo orch-linux-agent uninstall` on the computer.

**Deployments**, **Linux** on the server lists all PCs with the agent, for updates, packages and commands on several at once.
**Set up another PC** shows a command that adds a PC with Linux on it already.

### Canceling an installation

**Cancel installation** is on the client's page for the installation, and under **Deployments**, **Windows** or **Linux** for one or several clients.
It works at every step, and says first what was erased already. **Install again** repeats the installation with the same answers.

### Managing PCs that run Windows

Windows that the server installs has the **Windows agent**. For other PCs on the client network, open **Deployments**, **Windows** on the server,
press **Set up another PC** and run the command shown there on that PC. Under **Windows**, **Software** you then add winget packages,
such as `7zip.7zip`, group them into package lists, and install them on any of these PCs. You can also install Windows
updates and run your own PowerShell commands. Jobs for a PC that is off wait until its Windows starts.

winget packages and Windows Update need the internet, so set a router under **Network** first. A package can also be a
**file from a storage**: a downloaded Windows update (`.msu`, `.cab`) or an installer (`.msi`, `.exe`). The PC loads it
from this server, so a big update is downloaded from Microsoft only once. If Microsoft's
update catalog offers several files for one update, put them all into one package, the oldest first. For an `.exe` you type the option that makes it silent, such as `/S`.

The step **Updates and software** of the Windows wizard installs update files, then Windows updates (with optional
updates and drivers if you want them), then a package list, all by itself once Windows is ready.

Under **Saved commands** the server comes with commands that harden Windows 10 and 11 on a stand-alone PC along the lines
of CIS Level 1. They can also only check, they list each setting, and each has a command that undoes it. Try them on one
PC first. They leave out Secure Boot, BitLocker, TPM and what would stop the agent, winget or Windows Update. The
sign-in rules (passwords of 14 characters, lockout, screen lock) are a command of their own. They are not made or checked
by the Center for Internet Security, and are no proof of compliance.

### Drives of clients and of the server

The **Hardware** page of each client, and the one of the server, has buttons beside every drive: **Back up**, **Restore**,
**Virus scan**, **Test** and **Share**, and **BitLocker** for a locked drive. A grey button says what uses the drive now. A VM
may keep running if it uses another drive.

**Share** gives a drive to other computers on the network:

| What | How | Protected by |
|---|---|---|
| Files of a partition or folder | Windows share (SMB) | User name and password |
| Files of a partition or folder | NFS | Allowed addresses |
| The whole drive | iSCSI or NVMe over TCP | Name and password or key |
| The whole drive | NBD | Allowed addresses |

It is read only unless you choose otherwise. **How to connect** shows the address and the commands. With **Use on this server**
a client's share becomes a storage for ISO files or backups. Nothing that is shared is encrypted on its way.

The drive that the server runs from can only be tested and scanned. To share a whole drive that is in use under **Storage**, remove it
there first. Its files can be shared without that.

The **Used** column shows how full each drive is, yellow over 85% and red over 95% for a partition. **Partitions** shows what is on a drive, to scale and
as a table, and how much a partition grew in the last month. **Biggest folders** finds out what takes the space. VMs' virtual drives have the same button
on the VM's **Hardware** page. This only looks: partitions can't be changed here. For BitLocker, save the recovery key first.

### Sharing USB devices and printers

The **Hardware** page of a client shows its USB devices and what uses them. **Share** there gives a device to a VM or
container of this client or another one. From the other side: press **Connect shared USB**. It lists the devices of all machines and who uses them,
and is in the drawer of the console, on the **Hardware** pages of the VM, the client and the server, and for a container under **Edit**. In the console,
a device is connected only until the VM stops, unless you tick **Connect it at every start**. **Take over** takes it from whoever has it now.

On the **Hardware** page of a client or the server, a USB drive can also go to that machine itself. It then shows up under **Drives** like one of its own,
for backups, shares and, on the server, as a storage. Disconnect it before you unplug it.

A VM profile can have devices too. The VM starts without the device if it is missing, and
gets it as soon as it is plugged in. **USB and printers** on the server shows every device and who uses it. The client with the
device has to run our Linux, and so does the one with the VM. Webcams and sound devices usually don't work over the network. USB drives and network adapters work
only in VMs, not in containers.

To share a printer, press **Share** beside it on the **Hardware** page or under **USB and printers**. **How to print** shows the address and the commands for
Windows and Linux. The computers need the printer maker's driver. Everyone on the client network can print.

### Printing reports

**Settings**, **Printer** sets up printers for the server itself: a USB printer on the server or a client, or one in the network. Choose the model if
the printer needs a driver, and print a test page. **Print** and **PDF** are on the pages for hardware, health, tests, virus scan, schedules and the
network map. Under **Notifications**, tick **Print** beside each problem that should come out on paper, and under **Printer** set up a regular
summary. If the printer is off, the documents wait for it. The same printer can also be shared with everyone.

### Printing asset labels

Plug a **Brother PT-E550W** into a USB port of the server and turn it on. It needs no setup. A tape of 24 mm is best, 12 mm is the smallest that works.

**Print label** is on the **Summary** page of each client and of the server, and on the **GLPI** page for network devices and for several clients at once. The label has a QR code
with the asset's address in GLPI, followed by its name. Scan it with a phone to open the asset, where you can add a ticket, problem or change. If the asset is not in GLPI yet, it is sent there first.

The labels need a name for GLPI, such as `glpi.orch.lan`. A GLPI that this server deployed has one. For another GLPI, enter it on the **GLPI** page under **Change**, **Name for people**, and tick
the box to add it to the server's DNS. The phone has to find that name, so its network has to use this server's DNS or know the name itself.

### Pictures of assets

**Take picture** is on the **Summary** or **Overview** page of each client and of the server, and for network devices on the **GLPI** page and the network map. On a phone it opens the
camera. On a PC, scan the code in the window with a phone, or choose files. Say what each picture shows, add a note if you like, and press **Send to GLPI**. The pictures are then
documents of the asset in GLPI, with its name and the date, and without the place where they were taken. The asset has to be in GLPI first.

To get there from an asset label, press **Add the link to GLPI** on the **GLPI** page once. Every computer, network device, monitor, printer, peripheral and phone in
GLPI then has **Take picture** under **Links**, also those that this server doesn't know. The phone has to reach this server.

## What it does

| Part | How |
|---|---|
| Addresses and names | Kea (DHCP) and BIND (DNS). Clients get names such as `client-100.orch.lan`. **Show leases** under **Network** lists who has which address. There you can free an address, or always give a machine the same one. |
| Internet and DNS check | Under **Network** and on the Summary: whether the internet works through your router, and each DNS server with its answer time. Checked every minute, by connecting to a well-known address such as 1.1.1.1. |
| Boot files | One per client in the TFTP directory, `clients/uuid-….ipxe`, or `clients/mac-….ipxe` for machines without a usable UUID. |
| New clients | Start the QEMU hypervisor and report their hardware. |
| Groups | Named sets of clients, such as a classroom, made under **Clients**. A client can be in several. Wherever you choose clients, one click chooses a group. |
| Many clients at once | Tick clients or a group under **Clients** and press **Command**: choose what they boot, such as each client's own system, for the next or every start. Or restart, shut down, turn on, start or stop the VMs. You see a summary first, then a result per client with **Retry failed**. |
| Screens | All clients' VM screens in one window, renewed every few seconds. Filter by group, state or name, click a picture for the full console, or tick pictures and send a command. Full screen spreads them over pages that can change by themselves. PCs that run Windows directly only show their state, unless you allow pictures in a group's settings. Whoever sits at such a PC then sees a notice while you look. |
| Network map | The switch, with a line and the Mbps to each client and to this server. Lines turn amber from 70% and red from 90%, which you can change. The clients report their own traffic, so this works with every switch. Add a switch or router over SNMP to see its ports, errors, other devices and, once you choose the port to your router, the internet traffic. |
| Hardware list | Everything Linux finds on a client, and the Windows product key built into the PC, if it has one. It updates when a device is plugged in or pulled, and with a button. |
| Hardware tests | Processor, memory, drives, network adapters and logged errors, each with passed or failed. Quick or thorough. Nothing is written to the drives. |
| Drive backup | A client's drive, or a disk of its VM that is a file or on a SAN, to a USB drive, NAS or Windows share, with qemu-img (a VHDX file), partclone or dd. The command can be edited. |
| Drive restore | A backup back to a drive of the same or another client, after you confirm the drive. |
| Schedules | Backs up the drives and the disks of VMs and containers of chosen clients or groups, the root images and container templates, or this server's settings, every day, week or month. Turns clients on for it and off again, checks every backup, and keeps as many as you choose. |
| Virus scan | ClamAV checks the drives of clients from our Linux, where a virus can't hide, or Microsoft Defender checks them in the running Windows. At once or regularly. Infected files are reported, or put into quarantine or deleted by themselves if you choose that. |
| Health | The server and each client are checked for known flaws in the firmware and processor, weak BIOS settings, failing drives, memory errors and heat: **Good**, **Needs attention** or **Act now**. Firmware updates from fwupd.org are shown and installed only when you press **Install**. |
| Vulnerabilities | The systems and programs of clients, VMs, containers, network devices and this server are compared with the public lists of known vulnerabilities, and with the ends of support of software and hardware. At once or regularly, with a report, an alert and a ticket in GLPI. See [below](#known-vulnerabilities-and-ends-of-support). |
| Boot menu | What a client starts, every time or only the next time: the hypervisor, one of its own drives, an entry of its UEFI firmware, a USB drive, or iSCSI storage. If its own system can't be started, the hypervisor starts instead. |
| Network boot | BIOS and UEFI clients, without a USB drive. The iPXE USB drive works too. |
| Wake-on-LAN | Turns a client on from the web interface, if its BIOS and network adapter allow it. |
| iSCSI storage | Exports a client's drives to other computers, one target per drive, with a password. One computer at a time per drive, unless you allow more. Set it up with **Setup iSCSI** in the boot menu. |
| BitLocker | The recovery key of each encrypted drive, tested on the drive when you save it, shown again only with your password, and typed in for you when a VM starts Windows from that drive. |
| Windows | A wizard makes an answer file (`autounattend.xml`), and the server installs Windows with it on a client's own drive, without questions. |
| Linux | The server installs Debian Server 13 with CIS Level 1 hardening on a client's own drive over the network, without questions, with an agent for restart, shut down, usage, updates, packages and commands. Profiles keep the answers for the next client. |
| Windows agent | Restart, shut down, usage, software, updates and commands for PCs that run Windows. Installed by the wizard, or set up on existing PCs. |
| Software | winget packages, files from a storage (`.msu`, `.cab`, `.msi`, `.exe`) and package lists, installed silently on one or more PCs, with a result for each package. |
| Hardening | Ready-made commands that check, apply and undo up to 270 Windows settings along the lines of CIS Level 1. |
| Windows updates | From the server, with optional updates and drivers if you want them, and a choice of when to restart. |
| GLPI | Sends a client's hardware, Windows details, product key and software to your GLPI server, after a preview. VMs and Linux containers become computers of their own and are listed at their client. The key built into the PC comes first, then the one of the installed Windows. Scans switches and routers over SNMP with their ports, sockets and VLANs, and adds patch panel templates. |
| Notifications | A text message, Telegram, Teams, a webhook, email or a printed page about failed scheduled backups, virus findings, failing drives, firmware problems, full storages, overloaded network links, and the internet or DNS being down. You choose which goes where, who is told first and who next, and quiet hours. Text messages go through a USB modem with a SIM card, which needs no internet, or Twilio. A client can tell you when the server itself is down. |
| Sensors and rooms | Doors, windows, motion, buttons and readers for badges, by Zigbee, WiFi or Bluetooth over the MQTT broker, or by USB on any client. They send a notice, turn on PCs, play a sound or open a GLPI ticket, only at certain times if you want. The page **Rooms** shows which room is occupied and, by badge or Bluetooth tag, who is there. Names are deleted after 30 days, and only administrators see them. |
| Starting over | Delete a client, and it comes back as a new one the next time it starts. |
| QEMU hypervisor | Debian 13 with the version 7 kernel from backports, running from memory. |
| VM control | Start, shut down, pause, resume, reset, stop, start with the PC. VNC console in the browser. |
| Start on another client | Under **More** of a VM that is off. It keeps its name, network addresses and virtual TPM. Drives on a storage, NAS or SAN connect by themselves. A drive inside the PC is shared with the other client over an encrypted connection, or copied there for good. **Return to its own client** brings the VM back, **Keep it here** makes it a VM of the other one. |
| Console | Scaled to fit the page, or in actual size. On-screen keyboard with Ctrl+Alt+Del and other combinations, also for tablets and phones. Pasted text is typed into the VM, in 16 keyboard layouts. |
| Console window | A live picture on the client's **Summary** page. A click opens it in a window without the browser's tabs and menus, which can fill the whole screen. The buttons are in a drawer that stays out of the way. For the PC it shows the same as its monitor: the VM that is displayed locally, or the client's own screen. |
| Files | Drop files or folders on the screen of a client, and **Get file** brings some back. With our agent in Windows they go into the folder below the pointer. A VM without the agent gets them on a small extra drive, also during an installation. |
| At the client | The VM's screen on the client's own monitor, with its keyboard, mouse and sound. **Ctrl+Alt+F12** switches to the status screen and back. Can be turned off per client. |
| Hidden start | The client's monitor stays black, or shows your own picture, until the VM starts, so that it looks like an ordinary PC. **F12** shows the client's text and menu while no VM runs. As an option, the PC turns off when Windows in its VM is shut down. |
| USB devices | Give a VM or a container a USB device that is plugged into its client, another client or the server, such as a serial port, scanner or printer. **Connect shared USB** in the console and on the Hardware pages connects one while the VM runs, for now or at every start. Clients and the server can use USB drives of other machines themselves. One machine at a time uses a device. |
| Partitions | What is on each drive, how full it is, how much it grew, and its biggest folders, also for VMs' virtual drives. |
| Shared drives | A drive of a client or the server, as files (Windows share, NFS) or whole (iSCSI, NVMe over TCP, NBD), read only or writable. |
| Shared printers | A USB printer on a client or the server becomes a network printer for everyone, including PCs that run Windows directly. |
| Pictures of assets | Takes pictures of clients, servers and network devices with a phone and attaches them to the asset in GLPI, without the place where they were taken. |
| Asset labels | Prints a QR code with the asset's address in GLPI and its name, for clients, the server and network devices, on a Brother PT-E550W at the server. |
| Reports | Hardware, health, tests, virus findings, backups, the network map and a summary, printed by the server or saved as a PDF. Problems and a regular summary can be printed automatically. |
| VM hardware | Cores, memory, screen size that follows the monitor or is fixed, from 640 x 480 to 3840 x 2160, BIOS or UEFI, network adapters bridged to any of the client's adapters, including the one it booted from. |
| TPM and Secure Boot | A virtual TPM 2.0 and Secure Boot for VMs that start with UEFI, as Windows 11 wants them. On by default for new Windows 11 and Windows Server VMs. Each VM and each copy of a root image has a TPM of its own. Or, as an experiment, the client's own TPM. |
| Graphics card for a VM | Experimental and off by default. A VM gets a graphics card of its client for itself, for games and 3D programs. The picture is on the monitor at that card. |
| VLANs | Each network adapter of a VM or container can be in a VLAN of your switch, also while it runs. The system inside sees a normal network and can't change the VLAN. With **Set up the switch**, this server also sets the switch port of the client: switches with SNMP, MikroTik and UniFi. |
| Several VMs | A client can have several VMs and runs one at a time, or several at once when you allow it on its Hypervisor page. Each has its own line in the boot menu, its own console and its own start box. Deploy new VM makes one from an ISO file, a root image or a VM profile. |
| VM profiles | A VM set up once on the server for many clients. Each client can get a disk of its own. |
| Menu at the client | Whoever sits at a client chooses the VM, a remote terminal or the client's own system. After a countdown the usual one starts. Off by default, set per client under **Boot menu**. |
| Remote terminals | A client shows another computer on its own monitor, as a thin client, while its VMs run in the background: RDP, VNC, SPICE, VMs on Proxmox, X11, X2Go, SSH or a web page. A dot shows whether it answers, and a button tests the sign-in. |
| Tree of machines | The server with its services, and each client with its VMs and containers, on the left with their state. A right click starts, restarts or shuts one down. The left side and the task list are drawers that can be closed and resized. |
| Power of the PC | A right click on a client or the server starts, restarts or shuts it down, on a touch screen a long press. VMs and containers have the same menu. Its VMs and containers are shut down properly first. |
| Buttons on the Summary | Start, shut down, reset and stop each VM and container from the client's **Summary** page. |
| VMs below their client | Every VM and container has its own pages, settings and agent. **Display locally** puts one VM or a remote terminal on the PC's own monitor, **Start with the PC** starts it by itself. |
| Windows or Linux in a VM | Each installation asks whether it goes on the PC itself or in a VM. A new VM can be set up on the way, without losing what was entered. |
| Root images | Windows installed and prepared once, then a copy for each client that is ready at once and saves only what is different. New versions, **Start fresh** per client, and a wizard that deploys it to many clients. |
| Linux containers | Small Linux systems (LXC) on a client, several at the same time and also beside the VM. Each starts and stops on its own, with a terminal in the browser. Templates are downloaded from linuxcontainers.org or Proxmox, uploaded, or made from a container. |
| Containers with a desktop | A light desktop (XFCE) in a container with Debian or Ubuntu: in the browser, on the **Screens** page and on the client's own monitor. |
| Container profiles | A container set up once for many clients, with a disk of its own for each of them. |
| VM drives | Hard disks and CD/DVD drives in the order you choose: whole local drives, files (QCOW2, raw, VHDX) on a storage or on the client, iSCSI, NVMe over TCP, Ceph. Discs can be changed while the VM runs. |
| NAS and SAN | A connection is set up once and works for all clients: `{id}` in a name leads each client to a disk of its own. With a preview, a test and exceptions. |
| Dashboard | Processor, memory, swap, drives and network of the client and its VM, with graphs of the last hour. |
| Storage | For ISO files, packages and backups: a drive in the server, NFS or Windows share. Partitions and formats drives (NTFS, ext4, FAT32, LVM thin storage for VM disks) and finds them again in any port. Upload and delete files in the browser. The server can relay a share that clients can't reach. |
| Internet for clients | Off, unless you set a router under **Network**. |
| Network of a client | Under **Network** on a client: what DHCP gave it, a static address, its DNS servers, the addresses of its VMs, and a test of the connection to this server. |
| Network tests | Between two clients, or a client and the server: RFC 2544, Y.1564 (EtherSAM), bit errors (EtherBERT), a quick test, a cable and a path check. A client can also be the loopback end for a real tester. With a live graph, a comparison, and a report to print or send to GLPI. |
| NetFlow | Clients report who talks to whom, how much and when, to the NetFlow server on this server or to others: for the PC, for single VMs, or for a whole network through a mirror port. |
| Clients in another network | Another network or VLAN of your own can start its clients from this server, through the DHCP relay of its router. |
| LDAP, GLPI and a wiki on the server | Deploys an LDAP server, GLPI and MediaWiki on this server, each with an address, a name in the DNS, a certificate and the CIS Level 1 rules. People then sign in to all of them, and to this web interface, with one account. |
| Wazuh on the server | Deploys Wazuh 5 the same way. Its agent is then among the software for Windows and Linux, and joins it by itself. |
| NetFlow server | Deploys nfsen-ng with nfdump the same way. Clients find it by themselves, and a MikroTik router can be told to report to it. |
| Zabbix on the server | Deploys Zabbix 7.0 the same way. It measures your network devices over SNMP, keeps the numbers of sensors, clients and this server for years, and its alarms go out through the notifications of this server. |
| Syslog server | Deploys rsyslog the same way. Switches, routers, access points and all services of this server send their logs to it. You search them in the web interface, get an alert when a device falls silent, and Wazuh gets what the devices send, with decoders for the CEF format of UniFi and MikroTik. |
| MQTT, Node-RED and Home Assistant | Deploys an MQTT broker for sensors and buttons, with a login for each device, and Node-RED and Home Assistant that are connected to it by themselves. People sign in with their LDAP accounts. |
| Server | Usage of the last hour, services, all hardware, and sending the server itself to GLPI. |
| Power | Reads UPSs by USB, on the server or a client, and by network card (SNMP). In a long power cut it shuts the clients and itself down in order, and starts the clients when the power is back. |
| Measured values | Temperature, humidity, voltage and any other number that an SNMP device has, with graphs, limits and alerts. |
| Timeline and incident reports | Power, sensors, PCs, problems and tasks in one list. A report explains a stretch of time later, as a PDF, on paper or as a document in GLPI. |
| Time | The server gives the time to the clients' network, so that all logs agree. |
| Memory | A new VM gets about half of the client's memory. A VM that leaves too little for the client itself gets a warning with a button that corrects it. |
| Diagnostics | Text about the server, clients, Windows and Linux machines, to copy or save when something doesn't work. |
| Saved data | On the server's boot USB or local drive, with download and restore under **Administration**. |

A paused VM's memory is not saved to disk. See
[docs/DESIGN.md](docs/DESIGN.md) for how the parts fit together and its security limits.

## Adding a switch to the network map

Open **Network map**, press **Add switch** and choose its kind. For **SNMP**, enter the switch's address and how to sign in to it. Reading is
enough, and nothing is changed on it. On a MikroTik, SNMP is off at first. Turn it on under **IP > SNMP**, and limit the
community to this server's address. Then click the switch on the map and choose the **Port to the internet**.

Some switches leave out what their chip moves by itself. The map compares the switch's numbers with those of the clients,
and tells you when that happens. To try it, copy a large file between two clients while the map is open.

## A static address for a client

Open **Network** under **This PC** of the client. **Automatic** is the usual choice, and **Always give this client the same address** is enough in most
cases. For a static address, choose **Static address** and enter it with the length of the network, such as `10.77.0.20/24`.

- **Right away**: the client tries the address for a minute. If it can't reach this server with it, or another machine has the address, it goes back to the old
  one and the page says so. This needs all VMs and containers of the client to be off.
- **From the next start on**: if the client can't reach this server within a minute after that start, it asks DHCP instead, and the page says so.

The client still asks DHCP when it starts from the network, because that can't do without. The server keeps the address for it, so it is the same one.
This is about our Linux on the client. Windows or Linux on the client's own drive has its own network settings.

## Testing the network

Open **Network tests** below **Network** in the menu of a client. Choose the test and the **far end**: another client that is on, or this server.

- Start with the **Quick test**. It takes 20 seconds and shows the speed each way, the delay and lost frames.
- **RFC 2544** and **Y.1564** are for accepting a line or a cable. With the settings as they come, RFC 2544 takes from about 15 minutes to an hour. Fewer frame sizes make it shorter.
- **Bit errors** is for a cable, plug or fiber module that fails now and then. Let it run for hours or overnight. You can close the page meanwhile.
- **Smart loopback** is for a real tester, such as an EXFO: the client sends back what the tester sends. Enter the client's MAC address in the tester as the far end.

A test fills the network. Enter a **speed limit** under **More settings** while others work. If VMs or a backup run on one of the two machines, you are asked first. The results
follow the standards, but two PCs measured them and not a certified tester. Above 1 Gbit/s a PC can be the limit. The result then says so.

Tick two earlier tests of the same kind and press **Compare** to see what a new cable or switch changed.

## Seeing the traffic

1. Deploy the **NetFlow server** under **Server services**. It needs 2 GB of memory and 40 GB on the storage for about a month.
2. Open **NetFlow** below **Network** in the menu of a client, tick what it should watch, and **Report the traffic of this client**. Press **Send a test** after saving.
3. Open the page of the NetFlow server. The first graph appears after about 10 minutes.

A client only sees its own traffic and that of its VMs. To see the whole network, either let the router report (on the page **Who reports** of the NetFlow server, with one click for a MikroTik
router that is on the network map), or mirror the router's port of the switch to a second adapter of a client and tick **Only listens** there. A hEX reports what it routes, not what its switch chip moves from port to port.

## All logs in one place

1. Deploy the **Syslog server** under **Server services**. It needs 1 GB of memory and up to 60 GB on the storage. Choose how many days and how many GB of messages it keeps, and which networks may send to it.
2. The other services of this server send their logs to it by themselves, also those that you deploy later. While the syslog server is off they keep up to 500 MB each, and send it afterwards.
3. Open **Devices** on its page and set up what else should send:
   - **MikroTik:** one click for a router whose login is on the **Network map**, otherwise the commands for its terminal.
   - **UniFi:** in UniFi Network, **Settings**, **Control Plane**, **Integrations**, **Activity Logging**, **SIEM Server**, with the address of the syslog server and port 514.
   - **Everything else:** port 514 with UDP or TCP, or port 6514 with TLS for devices that can encrypt. Those need the certificate of this server, from **Server services**.
4. Search under **Logs**: by time, device, severity and words. A click on a message shows it as it came, and **Download** gives up to 100,000 of them as a file.

A device that sends nothing for 24 hours raises the alert "A device stopped sending to the syslog server". Change the time under **Options**, or tick **It may be silent for a long time** for a single device. Who is told is under **Notifications**.

With **Wazuh** on this server, both find each other, in any order. Wazuh then gets the messages of all devices, and decoders for the CEF format of UniFi and MikroTik, so its own rules report failed logins, blocked attacks and
changed settings. Services with the Wazuh agent report there by themselves, so the syslog server keeps their messages but doesn't hand them on a second time. Wazuh shows only messages that it understands. All of them stay on the syslog server.
If you have unpublished changes of your own in Wazuh's decoders, publish or discard them first. Until then the decoders can't be added, and the page of Wazuh says so.

## Measuring over years

1. Deploy **Zabbix** under **Server services**. It needs 4 GB of memory and up to 80 GB on the storage, which is enough for about 100 devices.
2. Enter your switches, routers, printers and UPS with SNMP on the **GLPI** page of the server or on the **Network map**, if they are not there yet. Within a few minutes each one is in Zabbix, with the
   template that fits it. SNMP v1 and v2c have no encryption, so use v3 where the device has it.
3. Open **What is measured** on the page of Zabbix. It shows who answers, the problems of now, and the history of each value. **Change** chooses another template for a device, or leaves it out.

Every value is kept for 31 days, and the lowest, average and highest of each hour for 5 years. Both can be changed, as well as from which severity on a problem raises an alarm, and
whether it opens a ticket in GLPI. Who gets the alarms is under **Notifications**, as "Zabbix finds a problem".

Your own dashboards, hosts and alarms belong in Zabbix itself, behind **Open in Zabbix**. This server only changes the hosts that it has added. While Zabbix is off, this server keeps the values of
sensors and clients, up to 100,000 of them, and hands them over later. What Zabbix asks by SNMP has a gap then.

## Sensors, buttons and automations

1. Under **Server services**, deploy the **LDAP server** if you have none yet, then the **MQTT broker**. After that, deploy **Node-RED**, **Home Assistant** or both. They find the broker by themselves, also when you deploy it later.
2. Open the page **Devices** of the MQTT broker and press **Add a device**. Enter the server, port, user and password that it shows in the sensor. A device that announces itself under `homeassistant/`, as many do, then appears in Home Assistant.
3. In Home Assistant, enter where you are under **Settings > System > General**, so that sunrise and weather are right.
4. In Node-RED, drag **mqtt in** into a flow and choose **MQTT broker of the server**. The topic `#` shows every message.

A Zigbee stick needs a program such as Zigbee2MQTT on another machine, which then reports to the broker. Give it a login with the topics `zigbee2mqtt/#` and `homeassistant/#`.
Home Assistant needs the router under **Network** to load what many devices need, and about 700 MB for each new version.

## Clients in another network

This is for your own networks that a router or a switch connects, such as another VLAN or floor. Don't do it over the internet: the start of a client
is not encrypted.

1. Under **Server**, **Settings**, **Network**, press **Add network** in **Other networks**. Enter the network, its router, the addresses that this server may give out there, and
   the router in the client network that leads there.
2. Turn on the **DHCP relay** (or "DHCP helper") on the router of that network, with this server as the destination. The page has the commands for MikroTik, Cisco and
   OPNsense. Turn off the DHCP server that was there.
3. The routers need to know the way in both directions. If a firewall is between the networks, allow the ports that the page lists.
4. Press **Test**. It checks the routers, the relay, and the services of this server once a client is connected there.
5. Start a client there from the network. It appears like any other one.

Wake-on-LAN doesn't cross routers by itself. The server asks another connected client in that network to wake the PC. Without one it sends
the signal to the whole network, which most routers drop unless you allow it ("directed broadcast").

If the other network has to keep its own DHCP server, set these there instead of the relay, and add the network here as well, so that the storages of this
server and the names work for it. The addresses to give out are then not used. This way is not tested.

| Setting | Value |
|---|---|
| Next server (option 66) | The address of this server |
| Boot file (option 67), BIOS | `ipxe/undionly.kpxe` |
| Boot file (option 67), UEFI (client type 7 or 9) | `ipxe/snponly.efi` |
| Boot file when the user class is `orchestration` | None, or the client loads the same file forever |

## Drives on a NAS or SAN

1. Make the disks on the NAS or SAN, one for each client. Put the client's storage ID into the name of the target or image. Each
   client shows its own under **Hardware**.
2. Open **Storage** on the server and press **Add connection**. Write `{id}` where the storage ID goes, such as
   `iqn.2005-10.org.freenas.ctl:{id}`. **Show what each client gets** lists the result and warns if two clients get the same disk.
3. Allow the shown name of each client (initiator) on the storage, if it asks for one.
4. Press **Clients and test**, then **Test** beside a client. This changes nothing on the disk.
5. Under **Hardware** of the client's VM, press **Add**, **Hard disk** and choose the connection.

A VM whose storage doesn't answer is halted after about 30 seconds and goes on by itself when the storage is back. For VM disks as files on a
drive in the server, format that drive with ext4.

## One VM for many clients

1. Open **Server**, **VM profiles** and press **Add VM profile**. Or open a client whose VM is already right, then **Hardware** of that VM, and press **Save as VM profile** at the top.
2. Add the drives. Keep {id} in the name of a disk file, so that each client gets a disk of its own.
3. Press **Clients** beside the profile and choose who gets it.
4. Choose the VM in each client's **Boot menu**. For many at once, tick them on the **Clients** page, press **Command** and choose what they boot.

To start the VM right away on clients that already run the QEMU hypervisor, choose **Start VM** as the command and then the profile. Clients that don't have the profile yet get it.

A change to the profile reaches all its clients, at the next start of the VM.

## TPM and Secure Boot for a VM

Open **Hardware** of the VM, or the VM profile. Both need UEFI as the firmware, and count from the next start of the VM.

- **Virtual TPM 2.0** is the right choice for Windows 11. The server keeps its contents encrypted, because clients run from
  memory. A backup of the VM's drive includes them, and the restore offers to put them back. A settings backup includes them only
  when it has a password. That backup also holds the key, so keep one: another server can't use the TPM from a drive backup without it.
- **The client's own TPM** is experimental. One running VM at a time can have it, and the VM can clear it. Save the BitLocker
  recovery keys of the client's drives first. The server asks for that.
- **Secure Boot** is only about the system in the VM. Secure Boot of the client itself stays off.

Leave the TPM off for a VM that starts the Windows on the PC's own drive, if that Windows uses BitLocker with the PC's TPM.
It would meet another TPM whenever it changes between the PC and the VM, and ask for the recovery key.

If you choose **None** later, the server keeps the contents, and **Virtual TPM 2.0** brings the same TPM back. They are deleted with the VM.

## A graphics card for a VM (experimental)

A VM can have a real graphics card of its client for itself. For everyday use, Windows installed directly on the PC is
the better choice: a card can stop working until the client restarts, or freeze the whole client.

1. In the client's BIOS setup, turn on **VT-d** (Intel) or **IOMMU** (AMD). For an Intel Arc, also turn on **Resizable BAR**
   and **Above 4G decoding**. An AMD Radeon may work better with Resizable BAR turned off.
2. Install the system in the VM first, without the card. The VM needs UEFI.
3. Under **Hardware** of the VM, choose the card under **Graphics card**. Cards that a VM can't have are listed with the reason.
4. Restart the client once, so that it keeps the card free for the VM. This is not possible for the card that shows the client's own screen.
5. Connect a monitor to the card, start the VM, and install the maker's driver in it.

The client's keyboard and mouse belong to the VM while it runs. **Ctrl+Alt+F12** takes them away and gives them back. The VM sees
a second, simple monitor, which the web console shows. You can turn that off once the card works.

If the client has only this card, its own screen and menu go dark when the VM starts. Expect to restart the client before they
come back: they return by themselves only when the client has a working driver of its own for the card. Use the web interface meanwhile.

With graphics built into the processor as well, connect a second monitor or cable to the mainboard, and choose the built-in graphics
as the primary display in the BIOS setup. The client then keeps its own screen there while the VM runs.

What to expect, from reports of other people. None of these cards was tested by us:

- **Intel Arc B580**: the picture works for most. The sound over HDMI or DisplayPort often does not, so use the client's normal
  sound output. Some clients freeze after hours.
- **AMD Radeon RX 7900 XTX**: often works once, and then not again until the client restarts.
- **NVIDIA RTX 5090**: can hang when the VM stops. Turn off the sound of the card for the first try. A laptop's card can also refuse to
  work in a VM, and its own display is usually connected to the other graphics chip, so use an external monitor.

Shut the VM down from inside. **Stop** and **Reset** are harder on the card. Graphics chips that are built into the processor or the
mainboard can't be given to a VM.

## A client that looks like an ordinary PC

People at a client see only the system in its VM. This is on by default. The settings are under **Boot menu**, in
**The client's own monitor**:

- **Hide the start and this client's own text**: the monitor stays black until the VM starts. **Start picture** puts your
  own picture there, for all clients. Press **F12** while no VM runs to see the client's text and its menu, and again to hide them.
- **Turn this client off when the system in its VM is shut down there**: off by default. It stays on while other VMs, containers, backups
  or shares use it, and after **Shut down** or **Stop** on the website.
- **Fill the whole monitor** and **Size of the monitor** are for a client whose graphics chip has no driver. The client's **Hardware**
  page tells when that is so, and why.
- In the menu on the client's monitor, **Only after F12** hides the menu too. Its countdown goes on.

Give the VM the screen size **Automatic**, so that it fits the monitor exactly. Windows needs our agent for that. The agent
changes the desktop's size once after the monitor's size changed, and turns off Fast Startup.

Not hidden are the logo of the PC's own BIOS, the lines of the network start after it, and the first text of a VM that starts with BIOS
instead of UEFI. Turn the option off to use the boot menu of a VM's firmware (Esc), or to see why a client doesn't start.
Until then, Ctrl+Alt+F3 shows the messages of the client's start.

## VLANs for VMs and containers

1. Set the switch port of the client: the VLAN **tagged**, and the client network **untagged** as before. Or let this server do it, see below.
2. Give the VLAN a name under **Server**, **Settings**, **Network**, if you like.
3. Choose it beside the network adapter of the VM or container, or in the profile. This works at once, also while it runs.

A VLAN is a number from 2 to 4094. VLAN 1 is what switches call the network without a tag, so leave the field at **No VLAN** for it. This server
stays in the client network: in another VLAN something else has to give out addresses, and the agent in the VM needs a router
to reach this server. The console always works. If nothing ever comes back from a VLAN, the VM's or container's page says so.

An adapter drops frames that the VM or container tags itself, also without a VLAN. So a VM can't be a router for several VLANs
over one adapter. Give it one adapter for each.

### Let the server set the switch

1. Under **Network map**, press **Add switch**:
   - **UniFi**: the address of the controller, and an API key or a local administrator. Its switches appear by themselves. UniFi has no official
     way for this, so an update of UniFi can break it.
   - **MikroTik**: the address and a user of its own with the rights `read,write,api`. The window shows the two commands that make one.
   - **SNMP**: add the switch, click it on the map and press **Allow changes**. It needs write access over SNMP and the standard VLAN table.
   **Test** tells whether it works and changes nothing.
2. Beside the VLAN of a VM or container, tick **Set up the switch**. The port of the client is shown there. Tick **Also on the way to the router** if the
   ports between the switches and to the router should carry the VLAN too. For that, choose the **Port to the internet** of the switch at the router, on the map.
3. Press **Save**. You see what changes on which port before anything happens.

The server adds the VLAN with its tag and leaves the network without a tag alone. Then it watches for a minute, and takes the change back if the client
or the switch stops answering. The box stays ticked: another VLAN, or the client on another port, is set by itself. In a profile it counts for every client.
When nothing needs a VLAN on a port any more, the network map offers to take it off.

## A client as a thin client

1. Allow the connection on the other computer: Remote Desktop on Windows, Screen Sharing on a Mac, or SSH, VNC, xrdp or the package `x2goserver` on Linux.
2. Open **Server**, **Remote terminals** and press **Add remote terminal**. Choose the type, enter its name or address, and press **Test**. It signs in once and says what is wrong.
3. Open the client's **Overview** page, press **Change** beside **Displayed locally** and choose the remote terminal. The client's VMs keep running in the background.

A PC that only is a thin client can have the remote terminal as its choice in the **Boot menu** instead. Then no VM starts. Or turn on the menu on the
client's own monitor there, so that the person can choose.

| Type | For |
|---|---|
| RDP | Windows, and Linux with xrdp. With sound, microphone, several monitors, USB drives and printers |
| VNC | Macs, Linux and KVM switches. Turn on SSH if the computer has it, because VNC is often not encrypted |
| SPICE | VMs on a Proxmox server, by the number of the VM, and other servers with QEMU |
| X11 | One program or a desktop of Linux over SSH, or the login screen of an older Unix (XDMCP, not encrypted) |
| X2Go | A Linux desktop that goes on where you left it, also over a slow line |
| SSH | A text terminal, for switches and servers |
| Web page | One page on the whole screen, like a dashboard |

The dot in the list is green when the service answers this server. The client asks for the password on its monitor, or connects by itself if you saved it. It loads the programs from the
server at the first connection after each start, about 150 MB, and as much again for a web page. Signing out brings the sign-in form or the menu back. If the connection
breaks and everything is saved, it connects again by itself. Ctrl+Alt+F12 switches to our own screen and back.
An administrator can end the connection on the client's page.

If a computer outside the client network can't be reached, set the router under **Network**. If the monitor stays black,
turn on the simple picture in the client's **Boot menu**. Copy and paste works inside the remote terminal, but not between it and the client, which
has no programs of its own. Sign-in with SSH keys is not possible. X2Go and VNC play no sound.

Printing over RDP needs a driver on the Windows computer. Windows has one for PostScript printers, which is used if you enter no other. Windows
Server lists no microphone in an administrator's ordinary connection. It probably needs the role Remote Desktop Session Host for that.

## Linux containers

1. Open **Server**, **Deployments**, **Linux**, **LXC containers** and press **Download**. Or press **Upload** for a template file that you have, such as a
   system template from a Proxmox server. Templates are kept on a storage.
2. Open **Hypervisor**, **Containers** on a client that runs the QEMU hypervisor and press **Add container**. Choose the template and a disk.
   Without a disk, the container starts fresh from its template each time.
3. Press **Start**, then **Console**.

Each container gets an address of its own from this server. To have one container on many clients, add a container profile
under **Server**, **LXC containers**, and press **Clients** beside it. To start it on many of them at once, use **Start container**
under **Command** on the **Clients** page.

**With desktop** and extra packages need Debian or Ubuntu as the template, and the internet: set a router under **Network**
first. The first start then takes several minutes. Afterwards **Save as template** keeps everything, so that other containers
start with it at once. The client's monitor shows the VM while one runs, otherwise the container that started last. On the
container's page you can choose another one. At the client, **Ctrl+Alt+F12** switches between a desktop and the status screen. For a
container without a desktop these are **Ctrl+Alt+F8** and **Ctrl+Alt+F1**.

Containers share the kernel of the client. So they only run Linux, and can't use the client's real graphics chip.

## LDAP, GLPI and a wiki on the server

The server can run an LDAP server, GLPI and a wiki by itself, each in a Linux container. It needs a storage drive that is not formatted with FAT32, about 4 GB of
free memory for LDAP and GLPI and 2 GB for the wiki, and the internet while it deploys them: set a router under **Network** first. Start with LDAP.

1. Open **Server**, **Deployments**, **Server services** and press **Deploy** beside the LDAP server. Choose its name, its address and your
   own account, which becomes the first administrator.
2. Do the same for GLPI. At the end, people sign in to GLPI with their accounts of the LDAP server, and the **GLPI** page of this server is filled in.
   GLPI starts empty. If you deployed GLPI first, it is connected when the LDAP server comes.
3. Add people under **Settings**, **Users and groups**. The group **administrators** may do everything, **readonly** may look, and
   **technicians** may only fill in maintenance forms. **users** only matter for GLPI and the wiki. Which group gets which rights there is in the settings of each.
4. Deploy **MediaWiki** for notes, guides and an internal start page. **users** can read and write, **readonly** can read, and **administrators** manage it.
   Nobody reads it without signing in, unless you tick that in its settings. The main page links to GLPI and this server, and machines in GLPI link to their
   page in the wiki. **Make a readable copy** on its page gives you all pages in a ZIP file that opens without the wiki.

From then on this web interface asks for your LDAP account too. Tick **Local login** to sign in with the password from the first start.
It is ticked by itself when the LDAP server doesn't answer.

Each service has a page to start, stop, update, back up and restore it, and a terminal. Its **Settings** have the name, address, memory and certificate,
and the **Notes** with two local logins: one of the Linux in the container and one of the program. They show after you enter your password.
**Change password** changes the login and the note together. For regular backups, press **New service backup** under **Protection**, **Schedules**.

The name works for every machine that uses this server as its DNS. Phones and PCs elsewhere need it in their own DNS. Browsers warn about the
certificate until you install the one under **Certificate authority** on them, or upload a certificate of your own.

### Wazuh

**Deploy** beside Wazuh, on the same page, makes a container with Wazuh 5 on Ubuntu 24.04. It is meant for up to 25 machines with 4 processor cores,
8 GB of memory and 120 GB on the storage. Besides the internet for the deployment, Wazuh needs the router under **Network** later on, because it loads its rules and the list of known security holes from its maker.

- Members of **administrators** may do everything in Wazuh, those of **readonly** may look. Change that under **Edit**.
- The local login `admin` and the Linux login are in the **Notes** of the service, each with **Change password**.
- The **Wazuh agent** appears under **Software** for Windows and for Linux. Install it on single PCs, put it into a package list, or name `wazuh-agent` in a
  Linux profile. It comes from this server and joins your Wazuh by itself. On Linux it needs Debian, Ubuntu or a relative.
- The LDAP server and GLPI get the agent by themselves, unless you turn that off under **Edit**.
- **Update** brings a newer Wazuh 5, and the machines with the agent from here follow. **Delete** asks whether the agents should go, too.

## One Windows for many clients

1. Install Windows in the VM of one client, with everything that all clients need. Install the Windows agent in it too, from
   **Server**, **Deployments**, **Windows**.
2. Open **Hardware** of that VM and press **Make root image** beside the drive. Windows is prepared with sysprep and shuts down, and its disk
   is copied. Without the agent, run `C:\Windows\System32\Sysprep\sysprep.exe /generalize /oobe /shutdown` in the VM first.
3. Open **Server**, **Deployments**, **Windows**, **Root images** and press **Deploy to clients**. Choose the saved Windows answers and a computer name, tick the
   clients, and press **Deploy**. Each gets its own copy, and the VMs start one after the other.

The PC where you ran sysprep starts as a new Windows the next time. Keep a copy of its disk if you want to go on working in it.

| Where the image and its copies are | How the clients reach them | Copies |
|---|---|---|
| A storage: a drive in the server, NFS or Windows share | NFS or SMB, as QCOW2 files | Only the differences. Works everywhere. |
| LVM thin storage on a drive in the server | iSCSI or NVMe over TCP | Only the differences, with less work for the server. |
| A Ceph connection | Ceph | Only the differences. |
| Another SAN | iSCSI or NVMe over TCP | A full copy to the disk that you made there for each client. Takes longer. |

- **New version:** change the original VM and make a root image again, under the same name. Copies stay on their version until
  you press **Start fresh**, which deletes what was changed on that client.
- **Backup:** a schedule of the kind **Back up root images and container templates** keeps a checked copy of each version on another drive or a NAS. If the
  drive with the root images is lost, press **Put back** and choose where the root image goes.
- **New clients:** under **Root images** you can choose a VM that every new client gets and starts by itself, to replace many PCs
  quickly. This is off at first. Drives of the clients themselves are never touched.
- All copies depend on the server and its drive. Use a fast SSD, and 10 Gbit/s for many clients. Format a drive that holds the files
  with ext4.
- A thin storage can promise more room than it has. You get a warning when it fills up, and new copies are refused from 90%.
- Every copy of Windows needs a license.

## Backing up and restoring drives

Press **Back up** or **Restore** beside the drive on the **Hardware** page of the client, the VM or the server. A VM that uses the drive must be stopped, except for a disk of the VM that is a file or on a SAN: that one
can be backed up while the VM runs, and the copy is like the disk after a power cut. The disk of a container only needs that container to be stopped, for a backup
and for a restore.

On a PC that runs Windows with the agent, this works too: the server restarts it into the hypervisor, starts the
backup or restore, and restarts it into Windows when that is done. People who are signed in have one minute to save
their work. The PC must start from the network or its iPXE drive first. If a restore is not finished, the PC stays in
the hypervisor, so that you can try again. The backup can't be on a drive in the PC itself when you start a restore
this way.

| Method | Result | Good for |
|---|---|---|
| `qemu-img` | One VHDX file without the empty space | Windows PCs, and drives you want to open in Windows or Hyper-V. Preselected for drives with Windows partitions. |
| `partclone` | A folder with the partition table and one compressed file per partition, used space only | Fast and small backups. Preselected for other drives. |
| `dd` | One compressed file with every byte | Exact copies, unusual or damaged drives |

To restore, choose the backup and a drive that is at least as large as the original. **Everything on that drive is
erased.** The backup can come from another client, so you can also copy a prepared PC. VHDX files from version 1.1
and 1.2 work too. The copy has the same identifiers as the original, so don't start a PC with both drives in it.

**Before you attach a VHDX file in Hyper-V or Windows**, run this in an administrator Command Prompt on the PC where
the file is stored:

```
fsutil sparse setflag "C:\path\to\file.vhdx" 0
```

Otherwise you may get the error "The requested operation could not be completed due to a virtual disk system
limitation. Virtual hard disk files must be uncompressed and unencrypted and must not be sparse". The backup avoids
that flag where it can, but copying the file can set it again.

In Hyper-V, choose a Generation 2 virtual machine for a drive that starts with UEFI, and Generation 1 for one that
starts with BIOS. The web interface shows the right one next to the backup.

### Regularly

Under **Schedules** on the server, choose the clients or groups, the storage and the time. At that time the server

1. turns on the clients that are off, restarts PCs that run Windows or Linux into the hypervisor, and shuts VMs down,
2. copies the drives, a few clients at once, and reads each copy again to check it,
3. deletes the oldest copies beyond the number you want to keep, and
4. leaves each client as it was: off, in its own system, or with its VM and containers running.

Disks of VMs and containers in files or on a SAN are included if you tick the box for them. A container is stopped only while its own
disk is copied. That disk holds only the differences from its template, so make a schedule for root images and container templates
too. If a template is lost, press **Put back** beside it under **Server**, **LXC containers**.

PCs are restarted only while nobody is signed in. Waking a client needs Wake-on-LAN in its BIOS setup. Choose your time
zone at the bottom of the page first. Under **Notifications** the server can email you when a backup fails. **Run now** starts a
schedule right away.

### Testing backups

A backup is only good if it can be restored. Under **Server**, **Schedules** press **New backup test**. Choose the storage with the backups, a client that
runs the tests, and where it restores to: a drive in that client is much faster than the storage. The client needs about 3 GB of free memory.

Each run takes the newest backups of a few drives, those first that were not tested for the longest time. The client restores a backup into a file, reads a sample of
its files and starts a VM from it, without a network. The test is passed when the system starts and turns itself off when the VM's power button is pressed. Then the
file is deleted. **Tested backups** on the same page shows each result with a picture of the VM's screen and how long restoring took.

- Of drives without an operating system, disks of containers, services and root images, only the files are read. Settings backups are opened by the server as for a restore.
- A drive with BitLocker needs its saved recovery key.
- When a test fails, you get a notice under **A scheduled backup failed**, and GLPI gets a ticket if it is set up. Look at the picture first: a system that is set to ignore
  its power button fails too.
- A test can't tell whether your programs still work. Once or twice a year, restore one by hand and sign in. There is a ready-made routine for that under **Maintenance**.

## Known vulnerabilities and ends of support

Open **Protection > Vulnerabilities** on the server and press **Check all now**. The server reads which system and programs each
machine has, and compares the versions with public lists. It never tries out a flaw, and nothing about your machines is sent to anybody.

- **Clients:** through our agent while Windows or Linux runs, or from the drives while the client runs our Linux. Locked BitLocker
  drives need their saved key. **VMs and containers** are read too, also when they are off. **Network devices** are those on the GLPI
  page, read over SNMP.
- **Programs to update now** have a flaw that is used in attacks, or a critical one with a fix. Click a machine to see them, with the
  version that has the fixes. **Confirmed** means that the list names exactly this program and version. **Possible** means that the name
  is similar, or that only some models or settings have the flaw.
- **Updates** tells until when the system and its programs get updates. **Hardware support** is known for Cisco devices when you enter
  your access to Cisco's list under **Settings**, and for everything whose date you enter under **End of support of hardware**. You can
  paste the table from the maker's page. Everything else is shown as unknown, because there is no public list for all makers.
- **Regularly:** under **Schedules**, press **New vulnerability check**. The lists are loaded every day, and machines are compared again
  even when they are off. You are told once about each new urgent flaw, see **Notifications**. Under **Settings** you can have a ticket
  in GLPI for each machine.

**Without a way to the internet:** under **Lists of known vulnerabilities**, open **Without a way to the internet** and save the script. Run it
on any Windows PC with internet, copy its folder to a USB drive, plug that into the server and choose **From a storage**. Or press **Save for
another server** on an orchestration server with internet, and upload that file.

A clean result is no proof that a machine is safe: flaws that nobody has published, settings, and programs without an installer are not seen.

## Maintenance: forms, routines and batteries

**Server**, **Maintenance** keeps what people read off and do: fuel level and oil pressure of a generator, filters, batteries. GLPI holds the job, and this server the numbers.

1. Press **Add equipment** and give it a name, a kind and a room. For batteries, enter the strings with their number of batteries.
2. Open it and press **Add routine**: take one from the library and change it, or build your own form. Each reading has a name, a unit and limits. Choose how often it is due, by date or by running
   hours. With **ticket**, GLPI gets a ticket when it is due, with a link to the form.
3. Press **Print labels** and stick the QR codes on. Scanning one with a phone opens the equipment and its forms, which show the last values.

Saving a form solves its ticket. If a value is outside its limits, the ticket stays open and says so, and the next good check solves it. Entries are never deleted. A correction
needs a reason and keeps the old value. Everything is on the timeline too, and a table can be downloaded or printed.

**Technicians**: put people into the group **technicians** under **Settings**, **Users and groups**. They sign in with their own account and see only the
maintenance pages. Their name is on each entry. Somebody who is in several groups has the rights of all of them, and administrators can fill in forms too.

**Without a connection**: open the form before you go where there is no network, and leave the page open. What you save is kept on the phone and sent when the connection is back. The phone may
be locked meanwhile, and even a closed page sends it once it is opened again with a connection. The page itself can't be opened without one.

**Batteries**: enter conductance (siemens) or resistance (milliohms), voltage and temperature for each battery, or import the file of your tester (CSV). The first readings of a string are its reference.
You are warned at 80% of it and told to replace at 60%, and both can be changed, as the limits of your batteries' maker come first. A warm battery together with a rising float current is a sign of
thermal runaway and is reported at once. After **Batteries replaced**, a battery starts a new history. A UPS of this server can test its own battery each month with the routine for that.

## Sensors and who is in a room

1. For Zigbee, WiFi or Bluetooth sensors, deploy the MQTT broker under **Server services**. Zigbee also needs a Zigbee stick with Zigbee2MQTT, and Bluetooth tags need receivers with ESPresense. USB sensors need none of this.
2. Under **Monitoring**, **Sensors**, press **Add** beside a device that was found, or **Use a USB device** for a card reader, a button or a serial device that is plugged into the server or a client.
3. Choose its room, and under **What happens** when you want a notice. Who gets notices is set under **Notifications**.
4. For badges, open **Rooms**, hold a new badge to the reader, and press **Give to a person**.

Tell people before you record where they are. Don't use this as your only burglar or fire alarm.

## Alerts by text message and chat

1. On the server, open **Settings**, **Notifications**, **Ways to send**. Turn on what you want to use and save:
   - **A modem** for text messages: a USB cellular modem that Linux knows, with a SIM card whose plan has text messages. The page says whether the modem can be kept on 4G, which matters once 3G is switched off.
   - **Twilio** for text messages without a modem, or for when the modem fails.
   - **Telegram**, **Teams** or a **webhook**. The page says how to get the token or address.
2. Under **Notifications**, add the people in the order in which they are to be told, and press **Test text** or **Test Telegram** beside each.
3. Tick what goes where. Tick **Urgent** for what may wake somebody.

Urgent alerts go to the next person when nobody has answered within 10 minutes. Answer a text message with **1** for "I've got it", or press the
button in Telegram. **STATUS** gets a short summary. Only the people on the list get an answer, and nothing else can be done by message.

Under **If this server fails**, choose a client that tells you when the server is down. It sends over the internet, so the server needs the
**Router** setting, and a modem in the server is no help then.

## Power cuts and sensors

Everything here is on the server under **Monitoring**.

1. Plug the UPS into the server or a client by USB, or its network card into the switch. Open **Power**. A UPS on USB appears by itself: press
   **Set up**. For a network card press **Add UPS with a network card** and enter its address and its SNMP access. Reading is enough.
   A UPS with both needs only one of them here. USB is the better one: it works without the switch, and only then can the UPS turn its output
   off and on again after the server. The card's own web page works beside it.
2. Enter the **Circuit** that feeds it. With UPSs on two circuits, a report can tell a power cut of the building from a blown fuse.
3. Tick **Shut down in order before the battery is empty**, choose what is plugged into this UPS, and when it shuts down. The switch needs the UPS too.
4. In the BIOS of the server, set it to turn on when the power returns, and Wake-on-LAN on the clients.
5. Try it once: pull the plug of the UPS, with a limit of 1 minute.

**CyberPower RMCARD205:** the card knows SNMP v3 and v1, not v2c, and newer firmware has both turned off. On the card's web page open **System**,
**Network Service**, **SNMPv3 Service**. Set **Allow Access** to **Enable**, and open one of the users: a name, **SHA** with a password and **AES** with another
password, each of 16 to 31 characters, and this server's address as **IP Address**. Enter the same here, with AES-128. For v1, give a community of your own
the access type **Read Only**, and set the others to **Forbidden**. The **Test battery** button needs **Write/Read** with v1.

Choose the limits by how long the battery lasts at your load, which the page **Power** shows. Shutting down can take 8 minutes, so a small battery needs a
limit of 1 or 2 minutes, or fewer machines on it.

Under **Measured values**, **Add a device** reads the temperature sensor of a network card, a switch or any other SNMP device. Click a value for its
graph and to enter limits.

**Timeline** shows what happened when. Press **Report** beside a power cut, or **Make a report** for any stretch of time. Add what you know, such as what the
power provider said, then print it, save the PDF or send it to GLPI. The report keeps its own copy of everything.

Smoke, gas and water sensors here only give more information. **They don't replace approved smoke alarms.**

## Installing the server on a local drive

The server can move from its USB drive to a drive inside the machine. Choose **Install on a local drive** in the start
menu or in the menu on the server's screen, and confirm the drive. **Everything on it is erased.** It needs at least
18 GB, and the rest can become storage for ISO files and backups. The settings move along. Take the USB drive out
afterwards and keep it: the same menu entry can **repair** the installed server later, and its settings and storage stay.

When the server started from something that can't be written to, such as a disc or a remote console's virtual drive, its
settings are gone after a restart. A red warning on every page then says why, with **Download backup** and **Install on a
local drive**. In the web interface the installation asks for your password again.

## Diagnostics

**Diagnostics** on the Summary of the server and of each client, and on the page of its Windows or Linux, collects text that helps to find a
fault: versions, hardware, memory by program, drives, network, VM settings, errors and the last tasks. Tick the machines, press
**Collect**, look through the text, then copy it or save it as a file. There is a short version for a chat, and names and
addresses can be left out. Passwords, keys and serial numbers are always left out.

For a Windows or Linux machine without our agent, the same window has one command to run on that machine.

## The server's own screen

**Open the web interface on this screen** in the menu shows the web interface full screen, so you can work at the server
itself. **Text menu** at the top, or Ctrl+Alt+F1, goes back. It signs out after 10 minutes without use. Files can't be
saved or chosen there. Under **Administration** you can have it open at each start.

## Updating the server

Download a backup under **Administration** first.

**Installed on a local drive:** open **Administration**, press **Look for a new version** and download it, or upload the
new `orchestration-server.iso`. The new version starts when you restart the server. If it doesn't start properly, the
server goes back to the version before by itself, with the settings from before the update. You can also go back with a button.

**On a USB drive:** write the new ISO to the same USB drive. The server normally
finds its settings again. If it asks the first questions instead, restore the backup in the web interface.
Coming from version 1.0, always restore the backup, because the drive's layout has changed.

Restart the clients afterwards, so that they get the new version too.
