# Design

## How a client boots

1. The machine boots from the network, or from the iPXE drive. For network boot, Kea hands out
   `ipxe/undionly.kpxe` (BIOS) or `ipxe/snponly.efi` (UEFI) by the type of firmware. Our iPXE marks itself
   with the user class `orchestration` and gets no boot file, or it would load itself forever. Many adapters and
   VMs have another iPXE built in, and those do get the file. A VM on a client gets none.
   iPXE then asks for an address, and the answer names the server.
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

## The boot menu

A client has one choice for every start and, if set, one for the next start. The hypervisor, iSCSI storage and
"none" are the same Linux with a different `orch.mode`. For the client's own systems the boot file asks the server
at `/start/<token>/<id>`, which uses up the one-time choice and records the start. If the server doesn't answer,
the choice for every start is in the boot file too.

iPXE finds a drive by its identifier (GPT) or its signature (MBR), not by its number, because numbers change when
a USB drive is plugged in. `image/ipxe/find-drive.patch` adds this. iPXE drives made before this patch load
the newer iPXE from the server first. On UEFI the file that the firmware's own entry names is tried first, then
the usual ones of Windows and the large Linux distributions, then `BOOTX64.EFI`.

If nothing starts, the boot file continues to the hypervisor and the web interface says so. That can't work when
a BIOS drive has boot code that starts and then hangs.

**Deployments** in the boot menu are no choices that are saved. They show the form that installs Windows or Linux. While the
system is copied, the boot file leads to the installation and the choice can't be changed. When the system is on the drive,
the server makes that drive the choice by itself (`installReport`, `linuxDone`), so that the installation goes on after each
restart. `TestWindowsBootSettingAndCancel` and `TestLinuxBootSettingAndCancel` follow this from the request to the end.

The entry for remote terminals is always there, like iSCSI storage. It lists all connections of the server, and choosing one
allows it for the client (`addDesktop`, `keepDesktops`). Saving it before there is a connection opens the form for one.

**The boot menu of a VM** (`web/static/vmboot.js`) is on every VM. It starts this VM with the PC, at every start or at the next one only,
or installs Windows or Linux on a drive of it. "Save and start now" shuts down the VM that runs and starts this one, with the command
`vm-start` for many clients (`bulk.go`), so the browser can be closed meanwhile.

## iSCSI storage

The kernel's own target (LIO) exports the drives, and the agent sets it up through configfs. The server sends the
list each time the client connects, so the export starts by itself after a restart. Only confirmed drives are
exported, never the iPXE drive. Exported drives can't be tested or backed up, and Windows can't be installed while a computer is connected.

LIO has no limit of one computer per target. The agent looks once a second: while a computer is connected, no new
one may log in. Two computers that connect within the same second can both get in. After a computer lost its power,
the drive is locked until LIO notices, which can take about half a minute.

## Storage on the server

A drive is found by the identifier of its file system (UUID), so its port and its letter don't matter. Every storage
is mounted read-only under `/srv/storage/<id>`. Whoever writes, an upload or a backup, calls `hold`, which makes it
writable until the last one calls `release`. So a power cut or a pulled plug does no harm most of the time.

If it happens while something is written, NTFS refuses to be writable until it is checked. **Check** runs `ntfsfix`,
`e2fsck` or `fsck.vfat`. A half-written upload never shows up: it has a hidden name until it is complete, and the
next upload to that folder removes it.

Before a drive is changed, the server compares model, serial number and size with what the administrator saw. It
never changes the drive it runs from, iPXE drives, and drives with something mounted that is not a storage.
New drives get a GPT. Partitions that are added to an older drive keep its kind of table.

## Connections

The agent always dials the server, never the other way round. Commands, status and the VNC screen all use
that TLS connection, so a client has no open control port. The boot file carries the fingerprint of the
server's certificate and a key for the client.

QEMU runs in its own systemd unit. It survives a restart of the agent, the server or the connection.

## Sharing drives

**Share** in a drive's row is for a client's drives and for those in the server. `shares.go` keeps the shares: on the client, or in
`State.Host` for the server. The agent's `shareManager` (`internal/agent/share.go`) gets the whole list and makes it so, so
the shares come back after a restart. A drive is shared either as files or whole, never both.

- **Files**: one partition, or a folder on it, is mounted once and given out by Samba, NFS or both. Every share has its own
  Samba account. NFS knows only addresses. The root of our Linux is an overlay, which NFS can't export, so clients have to use
  NFS version 3. A BitLocker partition is opened with its saved key.
- **Whole drive**: iSCSI (LIO), NVMe over TCP (nvmet) or NBD. iSCSI has a password (CHAP). NVMe has a key and a host name that only
  the right computer knows. NBD has neither, only the allowed addresses. Read only is enforced by the kernel's target.
- The client that starts as iSCSI storage (above) is separate from this, and both use the same code for LIO.
- A test or backup pauses the shares of its drive and is refused while somebody is connected. Afterwards they come back.
- **Use on this server** makes a storage from a share, with its address and password filled in.

## The server's own drives

The server's Hardware page has the same buttons. For that, the server runs the agent's code inside itself as a client with the
number -1 (`hostdrives.go`, `internal/agent/owndrives.go`). It has no connection and no VM, and isn't in the list of clients.

- The drive that the server runs from can only be tested and scanned. A storage partition on it can be shared as files.
- A drive in **Storage** can be shared as files. As a whole it can't, until it is removed there, and nothing is restored to it.
- While such a drive is backed up, its storage is unmounted (`storage.pause`), which is refused while something uses it.
- Formatting is refused while a drive is shared or a job uses it.

## What is on a drive

The **Used** column and the **Partitions** window only look (`internal/agent/layout.go`, `internal/server/usage.go`). Nothing there
changes a drive.

- The order of the partitions and the gaps between them come from `lsblk`. Gaps under 2 MB are left out.
- A mounted file system says how full it is. All others are read from their own tables (`internal/fsusage`) without mounting them:
  ext2 to ext4, NTFS, FAT, exFAT, XFS and Btrfs. So nothing is written, and no journal is replayed.
- A BitLocker partition is opened read-only with its saved key. Without one the window says so.
- While a VM uses a drive, the numbers are what it has written so far. A VM's virtual drive is read through QEMU while the VM
  runs (an NBD export, read only), and through `qemu-nbd` while it's off.
- While a PC runs its own system, its agent tells how full the partitions are. They are matched to the last known layout.
- LVM volumes are shown on the server, which makes them for VMs. Thin volumes show what was really written.
- The server keeps an answer for five minutes, and one reading a day for 400 days in `usage.json`. From that comes how much
  a partition grew since a month ago.
- **Biggest folders** mounts the partition read-only and adds up every file, three folders deep. It ends after nine minutes
  and then says that the numbers are too low.

## Hardware changes

The agent listens to the kernel's device events and sends a new inventory a moment after something was plugged
in or pulled. The refresh button also makes the SATA and PCI controllers look again, for devices that don't
announce themselves.

## Hardware tests

Tests and VMs exclude each other, except that a drive can be tested, scanned or backed up beside a VM that uses other drives. The processor and memory tests use stress-ng, or memtester for the thorough
memory test. Drives are only read: their health report and self-test (smartctl), then samples across the
drive or every sector. Network adapters are checked for a link, their own self-test, damaged packets and, on
the client network, the download speed from the server. If a client crashes during a test, the server reports
that test as failed.

## Drive backups

The agent mounts the target, runs the command from the web interface in a shell, and removes the incomplete
backup if it fails or is canceled. It refuses to overwrite a file. VMs that use the drive have to be stopped, because a copy of a
drive that is being written to would be damaged. The progress comes from the command's own output.

The standard partclone command calls `drive-image`, which is the agent's program under another name. It makes a
folder with `partitions.sfdisk` (the partition table), `start.bin` (the boot code before the first partition), one
file per partition and `drive.json`, which describes them and is written last. partclone reads the file systems it
knows. Anything else, such as BitLocker, LUKS, LVM and file systems that were not closed cleanly, is copied in
full, and swap is only noted down. The other two methods get a description next to the file, `<name>.json`. A VHDX
file works without one, because its own header tells the drive's size and its first block how the drive starts.

A restore checks the size and the sector size, and that the drive is still the one that was confirmed, before
anything is written. After qemu-img or dd wrote to a larger drive, the second copy of the GPT is moved to its end.

Clients mount a NAS or Windows share directly. A USB drive in the server, or a share that only the server
reaches, is normally read-only. For the time of a backup the server makes it writable and shares it with that
client through Samba, with a password made for this purpose. For a restore the share is read-only.

Windows refuses to attach a VHDX file with the sparse flag. The client therefore mounts Windows shares with
`nosparse`, and writes to NTFS drives with the kernel's own driver and `disable_sparse`, because ntfs-3g sets the
flag on growing files.

### Disks of the VM

A disk of the VM that is a file or on a SAN (`vm:disk0` in a request) is attached as `/dev/nbd0` with `qemu-nbd` for the
time of a backup or restore, so the same commands and methods work (`internal/agent/diskcopy.go`). While the VM is
off, the server reserves the disk as for a start of the VM, so that nobody else writes to it.

A backup also works while the VM runs. The agent asks QEMU to keep what the VM overwrites (`blockdev-backup` with
`sync=none` into a temporary QCOW2 file beside the backup), and reads the state of that moment from QEMU over
NBD. It is like the disk after a power cut: file systems with a journal recover, but what programs had only in memory is missing.
If QEMU drops that job, because the VM ended or the target is full, newer data would show through, so the backup fails. A
whole drive of the client still needs the VM to be off.

### From Windows and back

A backup or restore for a PC that runs Windows is checked right away, saved with the client (`Waiting`), and the next
start is set to the hypervisor. Then the Windows agent restarts the PC. When it connects as the hypervisor, the request
is checked again against the hardware that is there now, and started. The server gives up when Windows comes back
instead, when Windows is still running after ten minutes, or after an hour, because Windows may install updates while
it restarts. A settings backup never brings a waiting request back.

What the PC ran before is remembered too (`Back`). After the job the server restarts the PC into it. After a restore
it first asks for the hardware again, because the boot file names the partitions, and those are new. When a
restore ended after it began to write, the PC stays in the hypervisor until a restore succeeds or somebody
restarts it.

## BitLocker keys

A client reads the IDs of a BitLocker drive's recovery keys with `cryptsetup`. A recovery key that you enter is
tested on the drive first, then saved on the server under those IDs, so it is found again when the drive moves to
another client. The list of clients in the web interface never contains a key, only a request for that one key
returns it, after you enter the password of the web interface. The log says who looked at which key, but contains no key.

When a VM starts from such a drive, the client gets the key with the start command and keeps it in memory-backed
storage only, readable by root. For ten minutes after each start or restart of the VM, the agent takes a
screenshot every 1.5 seconds and looks for the recovery screen that shows this key's ID. It doesn't read the
text. It looks for a line in the form of a key ID and compares its characters with each other: those that are
equal in the ID have to look alike, the others different. That works in every language and in both styles of the
screen. Then it types the digits with F1 to F10, which Windows accepts there on any keyboard layout, once. The
client's own monitor is black meanwhile. If the recovery screen is still there half a minute later, the agent empties the field, and the web
interface says so and nothing more is typed until the VM restarts.

A drive that asks for a password at startup shows its recovery screen only after Esc. Press it in the console, and
the key is typed then.

## The VM's screen at the client

The agent shows it, there is no graphics system on the client. It connects to QEMU's VNC server like the web
console does and draws into the Linux framebuffer, scaled if the sizes differ. It reads the keyboard, mouse and touchpad from `/dev/input` and sends them to QEMU. While the VM is on
the monitor, the agent holds these devices alone, so nothing typed for the VM reaches the client's Linux.

With a kernel driver for the graphics chip, the agent sets the monitor's best mode itself (`internal/agent/kms.go`). The
drivers of Intel and AMD chips and their firmware are in images of their own, `graphics-intel.squashfs` and
`graphics-amd.squashfs`, about 60 MB together, so that other clients don't keep them in memory. They are in the server's
own system, in `/usr/local/share/orchestration/client`, with the programs for remote terminals. Until version 1.15 they were beside the clients' boot files on the
ISO, where a server on a local drive left them out, and an update is done by the old version. A client loads the one
it needs once after its start (`graphics.go`). NVIDIA chips, and chips whose driver fails, keep the simple picture with
the resolution that the firmware set. There is no graphics acceleration and no video card passthrough. The VM's sound goes to the client's speakers or headphones through ALSA. Sound over HDMI or
DisplayPort may stay silent, and the microphone is not connected.

## The size of the VM's screen

QEMU's standard graphics card tells the VM about a monitor (EDID) whose best size is the one chosen on the Hardware
page. UEFI firmware and Linux follow it. The card reads the size only when QEMU starts, so a change waits for the VM's
next start, and a restart inside the VM doesn't apply it. The system in the VM can still choose another size. The
card's widths are multiples of 8, which makes 1366 x 768 a picture of 1360 x 768. The agent asks QEMU every few seconds
for the size in use. The web console scales the picture with noVNC, which also converts the mouse position.

`screen` of a VM or a container desktop is a fixed size, `auto` or `full` (`internal/proto/screen.go`). The last two follow the
monitor, and the server turns them into a size at each start:

- The client reads the monitors from the kernel (EDID) and saves name, best size and inches in its inventory. The
  largest one comes first and counts. `Client.LastMonitor` keeps its size for a start without a monitor. Before one was ever
  seen, it is 1280 x 1024.
- `auto` is the best size of the monitor. From 2160 lines on, it is half of it, so a 4K monitor gets 1920 x 1080 and every pixel becomes
  exactly four. `full` doesn't halve.
- `auto` is the default for new VMs and profiles. Those from before keep their size.
- A VM or container from a profile can have its own size on one client (`ClientVM.Screen`, `ClientCT.Screen`).
- `Client.Own.Size` is set by hand and comes before all of that, for a monitor whose size can't be found. The client also
  sets its graphics chip to it where the monitor has such a mode.

Windows remembers the size of its desktop and doesn't follow a new one by itself. So the server tells the agent in the VM
the size of the VM's monitor (`WinWelcome.Screen`), and the agent sets the desktop to it, as the person at the console
(`internal/winagent/resolution.go`). It does so once for each new size, so a size that somebody picks later stays. It
also turns off Fast Startup in VMs. With that, Windows goes on after a start with the rows of the old size, and the
picture is scrambled.

Without a driver for the graphics chip, the client only has the picture of its firmware, often 800 x 600, and the
monitor stretches it. `Inventory.GraphicsProblem` says so on the Hardware page. `Own.Fill` lets the picture fill the
monitor then. When `Own.Size` is set, the client knows how much the monitor stretches and evens it out.
`image/check-drivers.sh` stops the build when a module that a graphics or sound driver needs is not in the image,
because nothing else tells before a real PC does.

## A start that nobody sees

`internal/server/ownmonitor.go`, `internal/agent/own.go`, `menu.go`. Whoever sits at a client should only see the system in the
VM, so the start is hidden unless `Client.Own.ShowStart` is on.

- The client's boot file makes iPXE write black on black. If our Linux can't be loaded, the colors come back first. The
  kernel and the start of the system write to the third terminal (Ctrl+Alt+F3). `orch.quiet=1` tells the agent.
- The agent leaves the screen empty while no VM runs. F12 shows its text and the menu, and hides them again. Text also
  appears when the server doesn't answer for 45 seconds, after Ctrl+Alt+F12, and for the sign-in to a remote terminal. During
  jobs, and after a minute in which nothing runs, one neutral line says so.
- `LocalMenu.Hidden` keeps the menu back until F12. Its countdown goes on meanwhile.
- One start picture for all clients (`State.StartPicture`, at most 1920 x 1080, JPEG) can take the place of the black
  screen. The client gets it with its own key and shows it from the moment its graphics driver is ready until
  something else wants the monitor.
- `image/quiet-firmware.py` changes the VMs' UEFI firmware in the image: the logo is black, and the lines about loading and
  starting a boot entry are empty. Error messages stay. The firmware's boot menu and its bar are off (`-boot menu=off`).
  Notes that QEMU puts into the picture while the VM draws nothing are kept from the monitor (`hold` in `screen.go`).
- The logo of the PC's own firmware, and what iPXE writes before it has the client's boot file, can't be hidden. A VM with BIOS still shows the text of SeaBIOS.

`Own.PowerOff` turns the client off once the system in its VM was shut down there. QEMU says who ended a VM: the guest
itself, or a command. The agent passes on only the first (`MsgVMOff`), and not after the server asked the VM to shut
down. The server leaves the client on while anything else needs it: other VMs, containers, jobs, shares, or a root image
that is being made.

## The console window

`web/static/console.js`, `console.html`, `conwindow.js`. Every console is the same `consolePane`: in a page of the
client, or alone in a window that `openConsole` opens without the browser's tabs and menus. The browser keeps its title
bar, and the address under it, because no page may hide them outside of full screen. Where windows are blocked, and on the server's own
screen, the console opens in the page.

- `resolve` decides what a console shows. `main` is what the client's monitor shows: the VM that is displayed locally
  while it runs, and the client's own screen otherwise.
  The pane asks for the state every two seconds and connects again when the answer changes. The other targets are one VM, or the
  desktop or terminal of one container.
- In the window and in full screen the buttons are in a drawer. Its handle can be dragged along all four edges, and
  the browser remembers the place. Buttons that only make sense for a VM are greyed out on other screens.
- The window takes the size of the picture, also when that changes, until somebody gives it another size.
- The preview on the Summary page uses the pictures of the **Screens** page (`?console=1`), one about every three seconds while the
  page is in view.

**The client's own screen** (`internal/agent/ownscreen.go`) is a text console. The agent reads its characters, colors and font
from the kernel (`/dev/vcsa`, `KDFONTOP`), draws the picture itself and serves it as a small VNC server, only while
somebody looks. Keys go into the terminal with `TIOCSTI`, as if typed there. So the menu on the client works
from the browser, but Ctrl+Alt+Del and switching terminals don't. While a remote terminal is open on
the client, there is no picture, because what its user sees is private.

## Files to and from a client

`internal/files` is the protocol: one tunnel (`openTunnel`) for each request, a line of JSON and then the content in pieces with
a SHA-256 at the end. A file gets its name only when it has arrived complete, until then it ends in `.orch-part`. A folder comes back as
a ZIP file. The browser sends each file in a request of its own (`web/static/transfer.js`), and the server passes it on without keeping it.
Each transfer is a task with the names and the folder, which can be stopped there too.

| Where | How | Whose file |
|---|---|---|
| Windows with our agent | A helper in the session of whoever is signed in, with that person's rights. It finds the folder window or the desktop below the pointer. When it finds none, the page asks. | the person's |
| Linux with our agent | A helper that gives up root for the person at the screen | the person's |
| Container | The client's agent opens the folders with `openat2` inside the container's root, so links can't lead out | as the folder |
| VM without our agent | An extra drive | |
| The client's own screen | It keeps no files. The page offers the upload to a storage of the server. | |

**The extra drive** is a FAT32 image in the client's memory, which appears in the VM as a USB drive named FILES. Windows setup sees it too. Only one
side has it at a time: the agent takes it out of the VM before it writes or reads, and puts it back afterwards. A file on it can have up to
4 GB, all of them half of the client's free memory. It goes away when the VM stops.

The server doesn't trust names from either side. All paths are opened below a folder that is already open (`os.Root`), and names
that Windows can't store are refused there.

## Typing text

Pasted text goes to the agent, which turns it into key presses for the keyboard layout that Windows uses in the VM.
The console says before it starts which characters that layout doesn't have. The tables in `internal/keyboard` are
generated from the X keyboard data with `gen.py`. The text may be a password, so it is never logged.

## USB devices for the VM

QEMU opens the device directly (`usb-host`). The drive or network adapter that the client started from, drives in
use and hubs are refused. The hand-over ends when the VM stops or the device is pulled out.

Devices can also be part of a VM's or profile's settings (`VMConfig.USB`), and they can be plugged into another client
or into the server. A device is recognized by its maker, product and serial number. Without a serial number, the port
tells devices of the same kind apart. Every three seconds, and after each change, the server compares what running VMs
should have with what is plugged in and connected (`syncUSB`), and connects or disconnects the rest. So the VM starts
without a device that is missing, and gets it when it appears. The VM that asks first keeps the device until it stops.
After a refusal the server waits 20 seconds before the next try. A client's own device that somebody takes back in the
console stays out until the VM's next start.

**Connect shared USB** (`usbconnect.go`, `web/static/usbconnect.js`) is the same window in the console and on the Hardware pages. It
adds a device to the settings, or only to a list in memory that is dropped when the VM or container stops. Taking over first
removes the device from whoever has it, settings included, and for a minute the one who was chosen comes before the others
who wait. A device that belongs to a profile is taken away only in the profile.

### From another machine

This uses USB/IP of the Linux kernel, without its tools. The agent binds the device to `usbip-host` on one client and
opens a port of `vhci-hcd` on the other. Each kernel gets one end of a local socket pair, and the agent carries the other
end through a tunnel that it opened to the server, which joins both. So no client opens a port, the traffic is encrypted
between each client and the server, and only machines with a client key take part. A device on the server itself skips
the first tunnel. On the client with the VM the device then looks like a local one, and QEMU takes it with `usb-host`.
Drives, adapters and devices that arrive this way are left out of that client's hardware list.

A drive can also go to a machine's own Linux, a client's or the server's (`Client.USB`, `internal/agent/usbdrive.go`). It is then listed
with that machine's drives, marked as borrowed, so that backups, shares, VMs and the server's storages can have it. It can't be lent on, and nothing
is installed on it. It connects again after a restart. Disconnecting is refused while something there uses it. If the
network breaks, that is like pulling the drive out while it is in use.

When a tunnel ends, the lending client binds the device to its usual driver again. `usbip-host` gives up a device that
is pulled out, and takes it again when it returns to the same port, so the agent watches the port and releases it.

Each USB request makes the round trip through the server. That suits serial ports, scanners, printers, keys and drives.
Webcams and sound need steady timing and are likely to fail. A PC that runs its own system can neither lend nor borrow.

### In a container

The client's kernel has the drivers, so nothing is handed over. The container gets the files in `/dev` that belong to the
device: its own one below `/dev/bus/usb`, and those of a driver, such as `/dev/ttyUSB0`. An unprivileged container can't
make such files. They are in a small file system of the client (`internal/agent/ctusb.go`), which the container sees as
`/dev/orch-usb`, with links from their usual places. Everybody in the container may use them. The agent compares them with
`/sys` every two seconds, because a device gets a new file when it is plugged in again. Files of drives and input devices
are left out, and a device that is only a drive or a network adapter is refused.

A client's own devices arrive as a list (`ct.usb`), which replaces the one before. To take one back, the agent also
switches the device off and on (`authorized`), because a program may still have it open. Devices of other machines come
through the same tunnels as for VMs.

### Shared printers

A shared printer is a USB printer on a client that runs our Linux, or on the server. Each gets a port between 9100 and
9199 at the server's address on the client network, where it behaves like a network printer with "raw" or "JetDirect"
printing. The address stays when the printer is plugged into another machine and chosen again. The server passes the
data on unchanged to `/dev/usb/lp…` through a tunnel, so the computer that prints needs the maker's driver. There is no
print queue on the server: one job prints at a time, and other computers wait in their own queue. If the printer is not
there or the connection breaks, the server closes the connection, so that the computer tries again.
A printer that takes nothing, such as without paper, holds its job until it does.

Printers that need their firmware loaded by the driver at each start, and printers that only work with the maker's own
USB software, can't be shared this way. Give those to a VM instead.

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

The drive becomes the client's choice for every start (see "The boot menu"). The agent also adds Windows to
the UEFI boot menu, in the last place, so that network boot or the iPXE drive stays first and the server keeps control.

If the client loses power while Windows is copied, the installation counts as failed and does not start again
by itself.

Limits:

- The drive needs 32 GB or more. Drives behind Intel VMD (RST or RAID mode) are refused unless the answer file adds
  drivers, because Windows has none for them on its ISO.
- The script replaces Setup's own pages, so Microsoft's hardware requirements (TPM, processor) are not checked.
- While Windows runs, the server has no console for that client.

### Canceling an installation

`internal/server/cancel.go` cancels an installation of Windows or Linux. The web interface sends the stage that the
administrator saw, and the server refuses when it has moved on, because the question named the consequences of that stage.

| Stage | What happens |
|---|---|
| Waiting, or paused for drivers | Nothing was erased. The boot choice and the record of the old system stay. |
| Copying | Windows: the temporary VM is stopped. Linux: the installer is told with the answer to its next report, every five seconds, and restarts the client. The client starts the hypervisor if its choice was a drive. |
| Finishing its setup on the PC | The server stops waiting and the client starts the hypervisor next time. A running Windows Setup can't be reached, so it may need a restart by hand. A Windows in a VM is stopped. |
| Updates and software | The running job is finished, because an interrupted update can damage the system. The jobs behind it are dropped, and the drive stays the boot choice. |

A client that was not connected at that moment is stopped when it reports the canceled Setup (`stopCanceled`). Reports that
come in late change nothing. The passwords for the installation are dropped, so a repetition asks for them again, unless they
are in an answer file or a profile.

### Drafts of answer files

An unfinished wizard stays in the browser while other pages are open, and in the list beside the finished ones. **Save as
draft** stores it on the server without checking it. A draft can't be installed or downloaded, and a storage or package that it
names can be removed. A finished answer file never turns into a draft.

### Drivers

Setup runs in a VM, so a driver is not loaded there. It is added to the new Windows with DISM, before its first start on
the real hardware. That needs drivers with an `.inf` file. The agent reads the chosen folders of the driver ISOs over
the network, and puts them on a second CD together with the answer file. Each driver's result is read from DISM's log. One
that Windows refuses is reported and does not stop the installation.

The VirtIO drivers come from the `virtio-win` ISO of the Fedora project. The server downloads it to a storage once, and
takes only the folders for the Windows version that is installed.

With **the pause**, Setup's script waits before it touches the drive, until a certain file appears on a CD. When the
administrator continues, the agent changes the CD of the running VM for one with the chosen drivers and this file.

**Prepare for VirtIO** is for a Windows that was installed without these drivers and runs in the VM from a SATA drive:

1. The Windows agent installs the drivers with `pnputil`.
2. The client's agent plugs an empty VirtIO drive of 64 MB into the VM. Windows then sets up the storage driver for
   it, which makes it start early. The PC reports when that is the case. The test drive has the same device ID as
   the VM's real drives (1af4:1001), because Windows only starts from a kind of device that it has used before.
3. The test drive is removed, and the server changes the drives of the VM to VirtIO. That counts from its next start.

If a step fails, the VM stays on SATA. An agent that is set up in a Windows inside the VM belongs to that client,
because the firmware of the VM reports the UUID from the VM's settings.

### Windows Server

`internal/winserver` has the options, checks and PowerShell scripts for roles. Windows gets its roles after it has set
itself up, from the Windows agent in up to three jobs: the features, the domain, and the settings of the roles. The server
restarts in between. A script asks for that by ending with exit code 3010. Each step can run again without harm, and reports
what it did. One that fails doesn't stop the others.

- **Passwords** for the domain, for repairs and for RADIUS are entered for each installation and are not in the answer
  file. The server keeps them until the last job has ended, in its state. They reach the PC in the environment of the
  job, so they are in no script, log or file there.
- **DNS.** A new domain controller is its own DNS server. BIND on this server forwards questions about the domain to it, so
  that every client finds it, and keeps a list of these domains under **Network**.
- **DHCP** is refused on the client network, where this server does it. The role is only bound to the chosen other adapter.
- **The feature list** in `internal/winserver/data/features.json` comes from the package descriptions
  (`Windows\servicing\Packages\*.mum`) in the ISO of Windows Server 2025. Those that only the edition with a desktop
  has are marked.
- **More roles later.** The Windows agent reports the domain that the server is in. Roles that are entered in the domain
  then need an account of a domain administrator, because the server's own account has no rights for that.
- **NPS** gets its RADIUS clients and is registered in the domain. No policy is made that lets anyone in. In a test,
  Server 2025 build 26100.1742 without updates accepted MS-CHAP v2 sign-ins with a wrong password, with its own policies too.
- The hardening commands are for Windows 10 and 11 and are refused on servers.

### A server's settings as a template

The tool that reads the settings also lists the hardware: computer, board, firmware, processors, memory, drives, cards and TPM. That is for the
inventory. Another server never gets it, and it is no difference in a comparison.

`internal/wintemplate` has the format, the script that reads a server (`data/read.ps1`), and the comparison.
`internal/winserver/data/template.ps1` gives the settings to another server. `internal/server/srvtemplates.go` keeps the templates.

- **Reading** is a job of the agent that only reads. It writes lines of JSON, one for each item, to a file that the agent sends
  to the server (`WinJob.Output`). The server checks every item, because its names and values end up in commands. What it
  can't use becomes a note, and so does a part that Windows could not read. The last line says "end", so a cut file is refused.
- **Accounts** that every Windows has are saved as SIDs, since their names depend on the language. Others are `.\anna` for the
  server itself and `CORP\anna` for a domain.
- **Not in a template:** passwords, private keys, files, and the settings of programs. Programs are only listed. Passwords that
  somebody typed into the command of a task can't be recognized for sure: such tasks are marked and not ticked at first.
- **Using it** adds the needed features, the RADIUS clients and network printers to the options for the roles. The rest is a fourth
  job, after the roles. It gets the ticked items from the server (`WinJob.Input`), already changed for the new domain, drives and
  addresses (`Mapping`). Then the server is read again, for the comparison.
- **What exists stays as it is.** Only single values are set: time zone, Remote Desktop, firewall profiles, DNS forwarders,
  DHCP options, password rules, and the settings of websites with the same name. New users are turned off and have a random password.
  Tasks that ran with a saved password are turned off.
- **DHCP** serves no adapter until one is chosen, and never the client network. In a domain it also has to be allowed there.
- **Comparing** is by kind and name of an item, and by its properties as they are shown. The schedule "Compare Windows Servers with
  their templates" reads each server that belongs to a template, and reports the differences when they are not the same
  as last time. For the server that the template came from, new things count as well.
- Templates are in the state, compressed, at most 30 of 2 MB each. They hold names of people, folders and computers, so only
  administrators can open them.

### Installing on a VM's own disk

**Where the system goes** (`placement` in `web/static/deploy.js`) is asked in every installation: on the PC itself, or as a VM. For a VM one
chooses a VM of the client or a VM profile. Without one, or with **Make a new VM**, the form for its hardware takes the place
of the installation's form, which stays in the page with all its answers and comes back with the new VM chosen. If no VM of the
client is displayed locally yet, the form also asks whether this one is (`DeployVM.Local`).

Windows and Linux can also go on a disk of a VM that is a file or block storage, from the boot menu of the client or of that VM
(`internal/server/deployvm.go`, `Deploy.VM`). Whole drives of the client and copies of root images are refused.

1. The installer runs in a temporary VM that has only this disk, and the UUID and firmware of the real one. Windows Setup works as
   above. Debian's installer is the one for real clients: the client loads kernel and archives from the server and hands them to
   QEMU (`Install.Linux`). `LinuxSetup.Only` tells our program there that it takes the only drive, and refuses when there is another.
   The client knows it as `proto.InstallVM`, and for the web interface it stands for the VM that gets the system (`runsAs` in `several.go`).
2. The temporary VM ends when the installer restarts. The server believes that Linux is finished only when the installer has
   said so before (`DeployVM.Done`).
3. `startsDeployed` puts the disk first, turns on Start with the PC and, if that was chosen, Display locally, and clears its UEFI variables and TPM.
   The new UEFI variables have no entries, so Debian also gets its boot loader at the usual place (`Options.Removable`). Then the VM starts.

VMs from a VM profile keep their settings, so there the disk must be the first already. The disk stays reserved for the client
during all of this, and the VM can't be started. The installer for Linux runs from memory and needs a client with 6 GB.

## Linux on a client's own drive

`internal/server/linux.go` installs it, `linuxiso.go` gets the ISO, and `internal/debinst` holds what runs in the
Debian installer. The list `linuxSystems` has one entry today. Others based on the same kind of ISO can be added there.

- The client starts the Debian installer itself over the network, without the hypervisor or a temporary VM.
- The installer's kernel can't mount an ISO from the network. So the server sends the ISO's content as a cpio archive that
  the kernel unpacks to `/cdrom`, and a second one with our answers and our program. `rootfstype=ramfs` is needed because
  the kernel otherwise limits the first file system to half of the memory.
- The ISO stays as it is. Our `preseed.cfg` is the ISO's own plus the answers from the web interface.
- The installer is handed out once per request. A client that restarts in the middle gets the hypervisor, and the
  installation counts as failed. So nothing is ever erased a second time by itself.
- Our program in the installer finds the confirmed drive again by its identifier and size, or its serial number. When it
  is not sure, it stops and nothing is erased. It also follows the installer's log and reports progress over HTTPS with the
  server's pinned certificate. After a failure it reports the last lines of the log and restarts the client.
- At the end it reports the new partition table, and the drive becomes the client's choice for every start. On UEFI,
  the entry that the client started from goes first and Debian's own goes last, so that the client still asks the server.
- USB drives are refused, because the hardening turns USB storage off.
- A **profile** (`linuxprofiles.go`) holds the answers that many clients share: administrator, passwords, network, packages and
  agent. Name, drive and, if the profile wants one, the fixed address are asked for each client. An installation copies the
  answers, so later changes to the profile don't reach it. The web interface never gets the passwords of a profile back.
- A fixed address must be in the client network, outside of the range for DHCP, and not in use by another client we know.
- Updates and packages are jobs for the agent after the first start, as with Windows.

The Linux agent is the Windows agent's code with another `machine` (`machine_linux.go`), as the service
`orch-linux-agent`. It runs as root. Commands run in bash.

- **Updates and packages** (`apt_linux.go`) use `apt-get`, so they need Debian or a system based on it. Updates are `upgrade
  --with-new-pkgs`: new kernels come along and nothing is removed. Changed configuration files stay. Canceling stops a
  download, but never an installation that runs. One package source that does not answer is no error as long as another does.
- A restart counts as needed when Debian says so, or when a kernel was installed after the start that is not the running one.
- **Existing PCs** run a command from the web interface. It loads the agent with the server's address and enrollment key over
  HTTP, compares its checksum, and starts it with `install`. The PC needs systemd and an x86-64 processor.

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

**Files from a storage** reach the PC through this server, which needs no access of the PC to the storage. The agent asks
for them over its usual connection's address and key, and the server hands out only the files of the job that this PC
runs now. A broken download goes on where it stopped. An `.msi` runs through `msiexec` for the whole PC, an `.exe` with the
options from the administrator. Updates go through DISM, or `wusa` before Windows 11, which can't take an `.msu` there.
All updates of one package are put into one folder and installed in their order, as newer ones can build on a checkpoint
update. Windows says "done" for an update that it has already or that is for another PC, so the agent looks at the name and
compares the list of installed updates.

**After an installation** the server puts up to three jobs in line: update files, Windows Update, software. Here it
searches again after each round, up to eight times, and restarts without asking. What fails is noted on the client's page,
and the next step still runs. An agent of another version first replaces itself, before it gets any of this.

Commands run in Windows PowerShell as the system account.

### Hardening

`internal/server/data/harden.ps1` is the script, and `harden-main.txt` and `harden-signin.txt` are its lists. They come
from the server, so a PC always gets the current ones. Registry keys and values were taken from
[HardeningKitty](https://github.com/scipag/HardeningKitty) (MIT License, see `data/LICENSE-HardeningKitty.txt`) and the
levels from [Windows-11-CIS](https://github.com/ansible-lockdown/Windows-11-CIS) (MIT License). The CIS Benchmark itself
may not be copied into a product, so names and texts are our own, and nothing claims compliance.

- Before it changes anything, the script writes the old values to a file in the agent's folder, which only
  administrators can read. Run twice, the first old value counts. Undo puts a value back only if it is still the one the
  script set, and then removes the file.
- Settings of users go into every profile on the PC and into the default one, for users to come.
- Left out on purpose, and listed so in each result: Secure Boot, TPM, Credential Guard, BitLocker, turning winget or
  optional updates off, the proxy discovery service, encryption for every file share, and new names for the built-in
  accounts.
- Left alone if they are in use: optional services such as SSH or the web server, and Microsoft accounts.

The choice of settings was compared with the titles of the CIS benchmark for stand-alone Windows 11, version 5.0.1, Level 1
([list at Tenable](https://www.tenable.com/audits/CIS_Microsoft_Windows_11_Stand-alone_v5.0.1_L1)). That version has no
settings for Microsoft Defender Antivirus, so these lists have none either.

## Groups of clients

A group is a name and a list of clients (`internal/server/groups.go`). What an administrator does once, such as installing
software, goes to the clients that were ticked. Settings that are kept, such as a schedule, save `Targets`, which names groups
and single clients, and ask `State.targets` for the clients each time. So a client that joins the group later is included.
Deleted groups and clients simply drop out. In the web interface `targetPicker` in `groups.js` chooses such targets.

### Commands for many clients

`internal/server/bulk.go`. First the summary: the server says for each client what would happen, or why it can't. Then every
client goes its own way, a few seconds after the one before it, and gets its own result.

- A VM is shut down properly first. If that takes longer than three minutes, the client is left alone, unless the
  administrator allowed to stop it. Installations, tests, backups, restores and iSCSI connections are never interrupted.
- People who are signed in to a PC with an agent get the usual minute.
- "Done" means that the client was seen again: it connected, or it asked this server for the start of its own system and did not
  come back as the hypervisor within 90 seconds. Without a sign of life for 15 minutes it counts as failed. When the command
  also starts a VM, "done" means that this VM runs.
- **Start VM** starts the usual VM of each client, or that of a VM profile. That needs no restart and leaves the boot choice
  alone. Clients without the profile get it, and another VM that runs shuts down first.
- "Its own system" is the client's main local drive. That is set in its boot menu, or found: what it starts anyway, what was
  installed from here, or the only drive with a system.
- The list of commands is kept in memory. A restart of the server ends a command between two clients.

## Screens

`internal/server/screens.go`, `web/static/screens.js`. The page asks for each picture that is in view, about every three
seconds and a few at a time. The server asks the client only then, and keeps the answer for 1.5 seconds so that several
viewers cause no extra work. Without a viewer, no pictures are made.

- On our Linux, the client's agent takes QEMU's `screendump`, makes it smaller and sends a JPEG. While it types a BitLocker
  recovery key it refuses, because the digits are on the screen.
- A PC that runs Windows directly shows a card. Pictures need `agentScreens` in one of its groups, which the server checks
  for every picture. A service can't see a desktop, so the agent starts itself once more in the session of the person who is
  signed in, with that person's rights. That copy shows a notice at the top of the screen before the first picture, and ends 20
  seconds after the last one. The sign-in screen and a locked PC can't be seen.
- What a client sends is checked to be a small JPEG before it goes to the browser.

- A client that runs several VMs has one tile for each. The command buttons still count per client.

## The network map

`internal/server/network.go`, `internal/netscan/traffic.go`, `web/static/network.js`. Every ten seconds the server puts the
links together and keeps an hour of them in memory.

- The numbers come from the machine itself where possible: our Linux on the client, the agent in Windows or Linux, and this
  server. Only without these does the port of the switch count. Each link says its source.
- Devices on the map are those of the GLPI page with `onMap`, and the switches of a UniFi controller or MikroTik that was added there
  (`SwitchLogin.Found`), which are read through their own API. Reading uses IF-MIB, and BRIDGE-MIB or Q-BRIDGE-MIB for the
  addresses behind each port. A machine is on the port with the fewest other addresses, because all switches on the way know it.
  Two switches are connected if they see each other and no third one is between them.
- RouterOS may count what the switch chip moves only in `mtxrInterfaceStatsTable`. For each port the larger number is used.
  When a switch still counts less than a quarter of what a machine reports, three times in a row, the map says so.
- Cisco switches that show their addresses only per VLAN give no ports for the clients. Their traffic is still shown.
- A link that is red for three minutes sends the "network" notification. It can come again after five minutes without red.

## Internet, DNS and leases

`internal/server/reach.go` checks the internet and DNS every minute, and as soon as saved network settings are in effect. A result
belongs to the settings it was measured with, so after a change the page shows "Checking..." and never the old state.

- **Internet.** Any one of these has to accept a connection: 1.1.1.1, 8.8.8.8 or 9.9.9.9 on port 443, and if none does,
  `deb.debian.org` or `github.com`. Nothing is sent over it. The connection is bound to the client network adapter, so it goes
  through the clients' router even when the server has a better way out on its second adapter. Without a connection, an ARP
  request tells a router that is off from one without internet, because routers may ignore a ping.
- **DNS.** Each server under "Forward to" is asked by itself, and then our own at the address the clients use. The question is a
  random name below `example.com`. No cache knows it, so even "no such name" proves that the lookup went all the way.
- **Email.** A problem of three minutes is reported as "internet", and its end after two good checks. When the internet is down,
  DNS isn't reported as well. The second email names both times, because the first one often can't be sent. A first one that is
  still waiting when the problem ends is dropped.

`internal/server/leases.go` reads the leases over Kea's control socket, with its library for lease commands. "Always this address" is a
host reservation by MAC address. Kea accepts one entry per machine, so it shares that with the client's own DNS servers. A reservation
that doesn't fit the network any more stays in the list but isn't given to Kea. Kea only knows when a lease was last renewed,
not when it was first given out. The makers come from the hardware database of systemd. An address in use by a connected client can't be released.

## GLPI

The server talks to GLPI through its legacy REST API (`apirest.php`), the clients never do. `internal/glpi`
writes the entries, `internal/netscan` reads network devices, `internal/winread` and `internal/regf` read Windows. They
follow [glpi-boot-cd](https://github.com/richardjenniss/glpi-boot-cd), and what they write was compared with it.

Nothing is sent without a person pressing a button. A client reads its own hardware (dmidecode, lspci, lsblk) and,
while its drives are not in use by a VM, test, backup, restore or iSCSI, the Windows registry files on its drives. Each partition goes through a read-only
loop device and is mounted read-only for a moment, so the drive can't change. A BitLocker drive is opened with the
saved recovery key, or one typed for this time.

The product key comes from the PC's firmware (the ACPI table `MSDM`). Only if there is none, or a generic one, the key
in the registry of the installed Windows comes first. The preview names the source and offers the others.

An existing computer is found by its serial number or UUID, a network device by its serial number or name. The
server looks again right before it writes, and stops if GLPI changed since the preview. An update brings parts,
ports, volumes and software in line one by one. What GLPI has and the machine doesn't is reported and stays, unless
you choose to remove it. An entry that GLPI refuses is reported while the rest goes through.

A VM or container (`glpiguest.go`) is a computer of its own in GLPI, recognized by its UUID. That of a container is
made from its client's storage key and its ID. Its hardware comes from the settings, and the sizes and addresses from the client, the DHCP
server and our agent. What is installed in it is an extra, and a note says why when it is missing:

- A running VM: our agent in it answers `windows.record`, in Windows from the live registry (`winread.ReadLive`), in Linux through `internal/linread`.
- A VM that is off: the client opens its disks read-only (`recordguest.go`) and reads Windows like on its own drives. Nothing can start the VM
  meanwhile, and disks that were never made are left out. Linux on a VM's disk is not read.
- A container: its files are read from outside, whether it runs or not, and the template when it has no disk or never started.
  `internal/linread` trusts nothing in there, because whoever is root in the container can change it. Only the list of an
  RPM system needs a program, `rpm`, which runs inside the container, so that list needs a running container.

The computer of the client lists its VMs and containers in the tab "Virtualization" (`ItemVirtualMachine`, before GLPI 11 `ComputerVirtualMachine`).
Sending either side brings that list up to date, for those that GLPI already has, and takes a VM that moved off its old
client. Transfers run one after the other in the order of their start, so a client comes before its VMs.

SNMP doesn't tell what kind of socket a port has. The [NetBox device type
library](https://github.com/netbox-community/devicetype-library) (CC0) does. The server looks a model up on GitHub and
uses the built-in copy (`internal/netscan/library.json.gz`) when it can't be reached.

`TestLive` in `internal/glpi` sends a saved record to a real GLPI server; the file says how.

## Schedules

`schedule.go` decides when something runs. Each time makes a `Run` with one item per client, and then one per drive.
It is saved at every step, so a run goes on after a restart of the server: a backup that is being written continues on
the client, and the server finds it again by the ID of the job. A time that the server missed by more than ten minutes
is reported instead of made up for, because a late start would shut down VMs while people work.

`visit.go` borrows a client and gives it back. It turns the client on, or restarts it from its own system into the
hypervisor once nobody is signed in, waits for other jobs, and shuts the VM down properly. It never forces
anything. What it did is kept in `Visit`, and undone in the end: off again, back into its own system, or the VM started
again. Disks of the running VM that are files or on a SAN come first, and the VM is shut down only if drives of the
client or disks of its other VMs follow. While the visit lasts the client is held (`held`): its VM doesn't start by itself, and nothing else sends the client back.

The disk of a container is copied while the container is stopped, because nothing can take a snapshot of it, and the container
starts again as soon as its own copy is done. The VM and the other containers go on. Containers with their disk in a file on a drive of
the client are also stopped when that drive is copied or scanned, until the end of the visit.

A scheduled backup is read again before it counts. The client drops the file from its memory first, so that it
comes from the storage. VHDX and dd files are compared with the drive, and the partition
files of partclone are compared with the checksums that were made while they were written. Only then does the server delete the oldest
backups that the same schedule made of that drive. The description of a backup holds the schedule, the client and the drive, so
backups made by hand are never deleted.

## Virus scans

Every scan is a run as above, either of a schedule or of a `Plan` that is used once. Actions on findings are runs too, because the
drives have to be free for them.

With ClamAV, the agent (`scan.go`) loads the definitions from the server into memory and starts `clamd`, which runs as an
unprivileged user. The agent mounts each partition read-only through a read-only loop device and hands `clamd` one open file after the
other, so the scanner never sees a drive. BitLocker drives are opened with the saved recovery key. LVM, LUKS and RAID are not
scanned, and neither are files over 200 MB. The result says so.

Quarantine is a folder on the same volume. The file is moved there and every bit is flipped, so that it can't run and other scanners leave it
alone. Before anything is done to a file, its checksum is compared with the one from the scan. `SystemFile` decides which files a system
may need to start. Those are only removed when the administrator asks for it.

With Microsoft Defender, the Windows agent runs a built-in PowerShell command, and the server reads the findings from its output.

The server keeps the definitions in its save area (`clamav`, about 300 MB). `freshclam` updates them once a day while a scan is scheduled.
They are signed by ClamAV, and `clamd` checks that.

## Firmware and hardware check

- The server checks itself at each start. A client tells its BIOS and mainboard when it connects, and the server asks for
  a check only if it has no result for them. Drives (SMART), ECC errors and temperatures are read at each start and daily.
  **Check again** checks everything. If a client is off, its next start does.
- The firmware part comes from `fwupdtool security`, `get-devices` and `hwids`, and the processor's flaws from the kernel.
  The machine reports facts, and the server judges them (`judge` in `internal/server/health.go`), so a new rule or a
  new firmware update also counts for clients that are off.
- The server loads the list of LVFS with `fwupdtool refresh` every day, which checks its signature, and compares it with the saved
  versions. Updates that need a certain mainboard are only offered when the machine has it.
- An update is installed only when somebody presses **Install**. The server loads the file, compares its checksum with the
  signed list, and the client does the same. fwupd checks the file again before it writes it.
- A BIOS version that changed without an installation from here is reported until the next **Check again**.

## Known vulnerabilities and ends of support

`internal/vulns` has the lists and the comparison, `vulndata.go` loads the lists, and `vulncheck.go` reads the machines and saves the results.
Only versions are compared. No machine is attacked or scanned for open ports.

**Sources.** Everything is compared on the server, so a source learns only that somebody loads its list. Cisco is asked about the model
numbers of Cisco devices, and only with the customer's own access.

| List | From | Terms |
|---|---|---|
| Known vulnerabilities | NVD's yearly files and its list of changes | Public domain. The web page and the reports have the notice that NVD asks for |
| Flaws used in attacks | CISA's KEV list, or its copy on GitHub | Public domain (CC0) |
| Packages of Linux distributions | OSV.dev, with the data of Debian, Ubuntu, Alpine, Red Hat, Rocky, AlmaLinux and openSUSE | Debian, Red Hat and openSUSE CC BY 4.0, Ubuntu and Alpine CC BY-SA 4.0, AlmaLinux MIT, Rocky BSD |
| Ends of support | endoflife.date | MIT |
| Hardware of Cisco | EoX API, with the customer's access | Cisco's terms for its customers |

- The lists are turned into short lines that fit on a USB drive (45 MB instead of more than 1 GB). `info.json` keeps how new each file is.
  Every day only NVD's changes are loaded, and they count more than the files of the years. After a break of a week, or every two months, the
  years that have another checksum are loaded again. Of a distribution's zip file only the parts that matter are read, by HTTP range.
- **Windows** is compared by its build with the builds that Microsoft names for each flaw. **Linux packages** are compared with the
  distribution's own data, because distributions fix old versions: the version of the maker says nothing there. Packages are found by
  their source package where the distribution lists it that way. **Other programs** are found with a catalogue of names
  (`catalogue.go`), or by a guess that counts only as Possible. **Network devices** are compared by the operating system and version in
  their SNMP description.
- Ubuntu and the distributions with RPM packages list only flaws that have a fix. Debian and Alpine also list those without.
- All machines are compared in one pass over the lists: about two seconds for 14 machines.
- A machine has a file in `vulns/results` with its hardware, systems, programs, findings, ends of support and the counts of each day. A later
  assessment of a whole network can be made from these files. Product keys and owners are left out. The files are not in the settings
  backup, because the next check makes them again. What was known stays when a machine can't be read.
- After new lists came, saved machines are compared again without being asked, so a flaw that becomes known today is reported for a PC
  that is off.
- Urgent is a confirmed flaw that is used in attacks, or that is critical and has a fix. `Told` in the file makes sure that each is
  reported once. Ends of support are reported 90 days before and when they are over.
- Reading Linux from a client's own drives uses a read-only loop device, so that a file system with an open journal is not changed. LVM and
  LUKS are not opened, and a note says so.

## Notifications and the clock

`alert` in `internal/server/mail.go` is the only way to report a problem, by email, on paper and as an alarm (see below). A problem has a key and is mailed once,
until `alertOver` says that it is gone. What was reported is saved, so a restart doesn't mail it again. A message that
can't be delivered is tried four more times within about three hours.

The server runs in UTC. Schedules and emails use the time zone that was chosen in the web interface. With a way to the
internet the clock follows `chrony`. Without one, the web interface compares it with the browser's and can set it.

`clock.go` writes chrony's settings. It asks the usual servers, or those entered under **Time servers**, and answers every network of
the clients. DHCP tells the clients about it (option 42), which Windows ignores. Without internet chrony gives out this server's own clock as
stratum 10, because PCs that agree on a wrong time still make logs that can be compared. Our own Linux on a client doesn't use it.

### Text messages, Telegram, Teams and webhooks

`internal/alerts` sends messages and reads answers, `notify.go` decides who is told when, and `web/static/notify.js` has the pages. To add a kind of
problem, add it to `alertKinds`, to `alarmTexts` and to `kinds` in `notify.js`, and call `alert`, with a key if `alertOver` will report its end.

- An `Alarm` holds all problems of a kind that come within 30 seconds. More of the same kind wait until 10 minutes after the last message.
- A `Telling` is one message to one person or channel. After a first failure another way is tried, email last. The first one is repeated up to four
  times, unless the person was reached in the meantime. Both are in the state, so a restart loses nothing.
- Only urgent alarms go on to the next person. What isn't urgent goes to the first one and waits for the end of the quiet hours.
- When all problems of an alarm are over, everybody who was told hears of it. What is over before its first message was due is not mentioned.
  Problems without a key, such as a failed backup, have no end. Somebody takes them.
- Messages have no names unless the administrator wants them, and a text message has only characters of which 160 fit into one.
- Answers: `1`, `status` and Telegram's button. Twilio is asked for answers, because it can't reach a server in an isolated network.
- ModemManager runs only while the modem is used, because it looks at other serial devices too. We talk to it with `mmcli`. It keeps the modem on 4G:
  Canada's networks turn 3G off, and a modem that sends its text messages over 3G would go silent that day. The PIN is entered only while
  the SIM card still allows three tries, so a wrong one can't lock it.
- `guard.go`: one client gets finished messages (`proto.Guard`) and sends them when it has lost the server for the set time, and again when the server is back. It asks
  the forwarders of our DNS server directly, as our DNS is gone then. Shutting down the server in the web interface calls this off first. The client keeps the
  messages only in memory.
- `ORCH_MODEM=+16045550123 go test -v -run RealModem ./internal/alerts` tries a real modem. Without one, `dummy_hcd` with two `acm` functions
  and Quectel's USB ID (2c7c:0125) is a modem for ModemManager, if a program answers its AT commands.

## Sensors and who is in a room

`sensors.go` has the sensors and what they say, `sensormqtt.go` the way over MQTT, `sensorrules.go` what follows, `presence.go` the rooms and
people, and `sensorapi.go` the addresses. The pages are in `web/static/sensors.js`, and `internal/mqtt` is the MQTT 3.1.1 client.

**Where a sensor is connected.** Each has one source:

- **Found over MQTT.** The server reads `zigbee2mqtt/bridge/devices` and the announcements for Home Assistant below `homeassistant/`. Of Home
  Assistant's templates it understands only plain ones, such as `{{ value_json.a.b }}`. A device with another one has to be entered by hand.
- **An MQTT topic** that was entered, with a field in JSON and the texts for on and off.
- **A USB device** of the server or a client that runs our hypervisor (`internal/agent/sensor.go`). Readers and buttons that act as a keyboard are taken with EVIOCGRAB, so
  that nothing they type reaches a VM or the screen. Serial devices send lines. A plain switch can sit between DTR and CTS or DSR of a serial
  adapter. While it is a sensor, the device can't go to a VM. What happens while the server is away is kept, and sent later with its age, as the clock of a client can be wrong.
  Readers that need a PC/SC driver, such as the ACR122U, don't work.

The connection to the broker asks `mqttBroker` for the address and account before each attempt.

**Rules** belong to a sensor. A notice goes through the alerts of the kinds `door`, `motion`, `button` and `badge`, and is over when the door
closes. `sensor` is for a sensor that is gone or has a weak battery. A rule can also turn on PCs, play a sound on clients, open a GLPI ticket and send an MQTT message.
Times are in the server's time zone. For a time over midnight, the day on which it began counts.

**Who is there.** A badge at a reader means in, out, or both in turn. Of Bluetooth tags (`espresense/devices/<tag>/<room>`), the nearest receiver wins, and a
new one has to be clearly nearer. A room is occupied while one of these people is there, while a sensor notices somebody, and for some minutes after the last
motion. Somebody who leaves without the badge is gone after 12 hours. This is kept in `presence.json` over a restart.

**Names** are only in the timeline's field `Person`, which is deleted after 30 days, and on the page Rooms. Texts, alerts, the task list and MQTT never have them. Who is where is at
`/api/presence`, which the group Read only can't open. `/api/sensors` has no names.

**What the server publishes**, retained unless noted. It takes no commands over MQTT.

| Topic | Content |
| --- | --- |
| `orchestration/status` | `online` or `offline` |
| `orchestration/sensors/<ID>` | a USB sensor, and below it `/event` for a press or a badge, not retained and without its number |
| `orchestration/rooms/<name>` | `occupied` or `empty`, and how many known people |
| `orchestration/clients/<number>` | whether a PC is on, and its VM |
| `homeassistant/binary_sensor/orchestration/...` | announces all of these to Home Assistant |

## Power, measured values and the timeline

These parts answer later why something went wrong. They are under **Monitoring** on the server.

### The timeline

`timeline.go` keeps what happened: power, limits, PCs that went off, this server's own starts, problems and notes. There is a file for each month in
`timeline/`, with a line for each change, synced at once, because the power may be gone a moment later. The last line with an ID counts.

- `s.timeline.add(Moment{...})` adds something. With a `Key` it lasts until `s.timeline.over(key, at, detail)`, and the same key is not added twice until then.
- `Text` must not hold the name of a person. `Person` is for that: only administrators see it, and it is deleted when `Forget` comes.
- Whatever `alert` reports is added by itself, except the kinds in `ownMoments` (`history.go`), whose code adds its own entries.
- Tasks are not in these files. The page and the reports add them from the task list.
- `timeline/alive.json` is written every 5 minutes, and every minute while a UPS is on battery. At the next start it shows how long the server was off
  and whether it was shut down properly.
- Entries stay until they fill a tenth of the drive, then the oldest months go first. Only notes can be deleted by hand.

### Measured values

Everything that is measured goes through `s.sensorReading` or `s.measured` in `readings.go`, and `s.readings.latest()` has the last values.
Keys are `<source>:<id>/<value>`, for example `ups:<id>/...`, `probe:<id>/<OID>` and `sensor:<id>/temperature`.

- Memory has a point every 10 seconds for an hour. The drive gets one every 5 minutes with mean, lowest and highest.
  When something happens, `closeLook` also saves the fine ones, from 10 minutes before.
- They are kept for 90 days, which can be changed, and never fill more than a tenth of the drive. When days are missing, `historyOf` asks Zabbix, if there is one.
- `limits.go` reports a value that is outside its limits for some minutes. Smoke, gas and water need no limit.
- `probes.go` asks any SNMP device for numbers every minute. **Look for sensors** reads the standard sensor table (ENTITY-SENSOR-MIB) and some
  tables of makers, and any other OID can be entered.

### UPSs

`internal/ups` runs the drivers of Network UPS Tools as the user `nut` and talks to their sockets. The services of that package (`upsd`, `upsmon`) are
masked. The same code runs in the agent, so a UPS can be plugged into a client by USB. A network card is asked by the server, with `snmp-ups`.

- A UPS on battery is reported after 15 seconds, and one that says nothing after 2 minutes. The timeline has the exact time in any case.
- An agent without a connection keeps the changes and delivers them later with their own time.
- UPSs have a circuit. When several on different circuits lose power at the same time, an incident report says that this points to
  the supply of the building.
- CyberPower's network card starts the battery test with `test.battery.start`, others with `test.battery.start.quick`. `testCommand` picks one.

### A long power cut

`powercut.go` follows the plan of each UPS: minutes on battery, charge, or minutes that are left, whichever comes first. A nearly empty battery always counts.

- The limits for charge and time left count after 30 seconds on battery, so that a flicker doesn't turn off everything on a small battery.
- Old values never shut anything down. A UPS that stops answering counts as on battery for up to 10 more minutes, for the minutes limit only.
- A machine on two UPSs goes down only when both are at their limit.
- Clients shut down side by side, each with its VMs first (3 minutes) and then the PC, which is turned off after 6 minutes. The client that reads the UPS and this server go last.
- What was on is saved in the state (`PowerCut`) before anything shuts down, so it starts again after a restart of the server too: when the
  mains is back and the battery has the charge of the plan. Clients start by Wake-on-LAN.
- This server itself needs its BIOS setting to start when power returns. If the power comes back while it shuts down, it would stay off. A UPS that is plugged
  into this server by USB can turn its output off and on again for that (`shutdown.return`). Network cards can't, because they use a delay of their own.

### Incident reports

`incidents.go` copies the timeline, the tasks, the values and the state of the clock for a stretch of time into `incidents/<id>.json`. That copy never changes, only the
title and the explanation do. `summarize` writes the facts, and never claims a cause beyond what was measured. The report goes through `reports.go` to the
printer, a PDF or GLPI, which gets it as a document linked to the PCs that were affected. Names of people are left out unless an administrator asks for them.

## Maintenance and the logbook

GLPI has the ticket, this server has the numbers, because GLPI has no fields that can be drawn over time.

- `maintenance.go`: `Equipment` and `Routine` are in the state. A routine has at most one open `RoutineJob`. Due dates are counted from the first one, so a late check doesn't move
  the next ones. A routine that also goes by running hours counts from the day it was done. Running hours come from a reading that is marked as such, whichever routine has it.
- `maintainlog.go`: the logbook is `maintenance/<year>.jsonl`, one line for each version of an entry, and the last one with an ID counts. Nothing is rewritten. Each entry has the names,
  units and limits of its time, so changing a form never changes what was judged. Settings backups contain it, without the pictures.
- `maintainwork.go`: what GLPI should learn is a queue in the state (`logTodo`) and is tried until it works. A ticket with a bad value stays open (`Routine.Left`) until a check is good.
- The browser makes the ID of an entry and a key for each picture, so what the outbox sends twice counts once.
- `fillin.js` is the form, `outbox.js` keeps entries in IndexedDB. There is no service worker: browsers refuse one for a page with a certificate that they don't know, which ours is by default. So the page
  has to stay open where there is no network.
- Battery values are compared with the first ones of the same battery since it was replaced. 80% and 60% are defaults, not a standard of this project. Thermal runaway is suspected
  when a battery is 10 degrees warmer than the room and the float current is at least a quarter higher than the last time.
- The label leads to `/m/<id>` at the server's DNS name, which the web interface turns into the page.

## Tests of backups

A schedule of the kind `test` (`internal/server/backuptest.go`) takes the newest backup for each drive on a storage and has one client test it (`internal/agent/backuptest.go`, `job.backuptest`).

- The client restores with the standard command into a QCOW2 file that `qemu-nbd` shows as `/dev/nbd0`, in the folder `.orchestration-test-<client>` beside the backups or on a drive of its own.
- All file systems are mounted through read-only loop devices, files are counted, and 400 chosen by chance are read. Only damage counts, not files that just Windows can open.
- The VM is a `vmManager` outside of `vmSet`, so the server never sees it as a VM of the client. It has no network adapter, no sound and no place on the monitor, and its drive is SATA. That suits Windows and Linux from nearly any PC.
- A system is up when it has read something, and then does little on its drive for 45 seconds, at least 90 seconds after its last restart. Proof is that it turns itself off (`guest-shutdown`) when the power button is pressed. More
  than 5 restarts, or nothing read in 4 minutes, is a failure.
- The TPM of the VM goes along when the backup has it. Otherwise Windows asks for the BitLocker key, which is typed as in any VM. The client gets only the keys of the PC that the drive was in.
- A new failure makes one ticket. It makes no second one until a test has passed.
- `ORCH_TEST_DISKS=<folder> go test -v -run RealBackupVM ./internal/agent` starts three disks in QEMU, see the test. Without systemd, put a `systemd-run` that only starts the command into the PATH.

## Reports and the server's printer

`reports.go` collects what a report says as a `Document`, a title and sections with facts, a table or text. `report.html` lays it out.
Kinds: hardware, health, tests, virus, backups, network and summary. A report holds no passwords, keys or BitLocker keys, and no names of users.
Chromium, which is there for the server's own screen, turns the page into a PDF. It runs as `orchgui`, without a network, and in a mount
namespace that hides the policies of the server's own screen, because those forbid printing and opening files.

`paper.go` prints. CUPS's service does not run, only its parts: `cups-driverd` and `driverless` give the PPD, `cupsfilter` turns the PDF into what
the printer understands, and the `ipp` backend talks to network printers that need no driver. All of them run as `orchgui`. Other network printers
get the data on port 9100. A USB printer goes the way of a shared one (see "Shared printers"), so it can be plugged into a client, and documents of
everybody take turns.

- The list of documents is `paper.json` in the data folder. A document waits while its printer is off or unplugged. Printed ones lose their contents.
- `alert` in `mail.go` calls `printEvent` for the kinds in `PaperRules.Events`, also without a mail server. Events that come within two minutes, or while the page waits, share a document.
- The HP LaserJet P1102w uses foo2zjs. It may show up as a CD drive first (03f0:002a). The udev rules of usb-modeswitch switch it.
- To see what a page looks like without the printer, give the data to `zjsdecode -d`. `dummy_hcd` with the configfs function `printer` is a USB printer for Linux, and `ippeveprinter` one in the network.

## Asset labels

`internal/label` draws a label, a QR code with the address of the asset in GLPI and its name, and speaks Brother's raster commands for the PT-E550W.
The PT-P750W and PT-P710BT share its command reference and are accepted too, but none of the three was tested with a real device here. `labels.go` in the server
finds the asset in GLPI and puts labels on the list of `paper.go`, where they wait like documents.

- The printer needs no setup. The first one with a USB number of `label.Models` on this server is used, over the way of `agent.OpenPrinter`.
- The printer says which tape is in it. Labels need 12 mm or more, because a square of the QR code must not be smaller than 2 dots (0.28 mm). One that doesn't say it needs the width in the settings.
- The PT-E550W cuts only if the data is compressed.
- A label waits while the printer is off, open or without tape. Once data was sent, it is never printed a second time by itself.
- The address on a label has GLPI's name and never an IP address (`labelBase`). That is `Login.Link`, or the address that was entered if it has a name. Our own GLPI service fills it in.
- It never has a port either (`withoutPort`), so that GLPI can move to another server and port. Our own GLPI answers on 80 and 443. For another one on its own port, the connection test and the preview compare both addresses (`lostPort`) and show the redirect that is missing.
- For another GLPI, `LinkDNS` adds the name to BIND: a record in our own domain, or a zone for just that one name (`glpiRecord`).
- To test the USB part, `dummy_hcd` with the configfs function `printer` and the numbers 04f9:2060 is such a printer for Linux. It has to answer `ESC i S` with 32 bytes.

## Pictures of assets

**Take picture** (`web/static/pictures.js`, `pictures.go`) attaches pictures from a phone to an asset in GLPI, as documents. This server keeps none of them.

- The browser turns a picture upright and makes it smaller, so that it is sent quickly. The server then draws it once more (`internal/photo`), whatever the
  browser did. Only the dots are taken over, so the GPS position and everything else in the file is gone. The result is a JPEG with at most 2560 dots on a side.
- Each picture is a request of its own. When the connection breaks, those that were not sent stay on the page.
- The document gets the entity of its asset, a name such as `reception-pc, front, 2027-01-02 15:42`, and the note as its comment.
- `#picture/Computer/12` is the page for any asset that GLPI has, known to this server or not. The QR code beside the button and the links in GLPI lead there.
- A label leads to GLPI, not to this server. So **Add the link to GLPI** puts "Take picture" under Links of the assets there (`PictureLinks`), except racks, which have no links in GLPI. GLPI 11 and later
  write the number of the asset as `{{ ID }}`, older ones as `[ID]`.
- To use pictures elsewhere, such as in a form: `pictureInput` takes and shows them, `sendPicture` sends one, and `readPicture` in the server returns the clean JPEG.
- GLPI's API takes the word "all" for entity 0, which is the root alone. To see all entities, `activate` leaves the entity out.

## Networking on the client

The boot adapter becomes a port of the bridge `br0`, which carries the client's own address and any virtual
adapter that shares it. Every other adapter gets a bridge of its own when a VM uses it, and the hypervisor
takes no address there.

### The client's address

`internal/agent/ownnet.go` (client), `internal/server/clientnet.go` (server), `web/static/clientnet.js` (page). Another part adds its panel to the
page through `sections` in that file.

`Client.Static` is the static address. It gets into the boot file as `orch.ip` and `orch.gw`. iPXE and the start of the image always use DHCP, so the same address
is reserved in Kea for the boot adapter. The agent then writes `10-br0.network` for systemd-networkd in `/run` and lets it read that again.
networkd checks for another machine with the address first (ARP).

- **A change while it runs** (`net.try`) is a trial. The agent answers, changes the address, drops its connection and connects again with the number of the trial. Only then
  does the server save the address and confirm it (`Welcome.KeepNet`). Without that within a minute, the agent goes back to what it had and reports the
  failure at its next connection. So nothing that doesn't work is ever saved. It is refused while a VM or container runs, as the bridge loses its address for a moment.
- **At a start**, the agent waits a minute for the server, then asks DHCP. The status says `fallback`. What is saved stays.
- **Lease details** come from networkd's lease file and `networkctl`. Its file has times such as `12h` in newer versions, and seconds in older ones.

### Other networks

`internal/server/subnets.go`. `Settings.Subnets` holds networks behind a router, `lans()` is the client network and all of them, and `lanFor(client)` the one
that a client is in. Everything that used to take the client network's router or length for a client asks that function.

- Each is a `subnet4` of its own in Kea, chosen by the relay's address. Kea's raw socket also takes relayed requests. Its number is made from the network's address, so that leases stay with it.
- The server gets a route to each (systemd-networkd), BIND answers them, and the NFS exports allow them.
- **Wake-on-LAN** goes through another connected client there (`net.wake`), else as a directed broadcast.
- **The test** pings the routers, looks whether a machine there has an address from Kea (then the relay works), and lets a connected client there try each port (`net.reach`).

Only for own networks: the boot files and images are sent without encryption.

### VLANs

`internal/vlan` uses the VLAN filter of the Linux bridge. The client's end of an adapter (the tap of a VM, the veth of a container) is an
access port: what comes in gets the VLAN, what goes out loses the tag, and frames that carry a tag already are dropped. The real
adapter carries exactly the VLANs that are in use on that bridge, tagged, and VLAN 1, the bridge's own number for frames without a tag.
That is why 1 can't be chosen. A bridge starts to filter when its first VM or container starts.

A change while the machine runs (`vm.net`, `ct.net`) moves the port and pulls the virtual cable for two seconds, so that the system inside asks
for an address again. A container that restarts itself gets a new veth from LXC, which doesn't know about the change. So LXC runs a small
script for each adapter, written anew at each change.

The client counts the packets of each adapter in a VLAN. When it sent at least five within 30 seconds and none came back, the web interface asks to
check the switch port. Names of VLANs exist only on the server (`State.VLANs`).

### VLANs on the switch

`internal/server/switches.go` (what to do), `switchesapi.go`, `internal/switches` (how each kind of switch is changed), `web/static/switchports.js`.

An adapter of a VM or container with `switch: "port"` wants its VLAN, tagged, on the switch port of its client. With `"router"` it also wants it on
both ends of every cable up to the device whose port to the internet is set on the map, and on that port, or on the router itself when that is the
device. The server compares what is wanted with what the switches say: after each change of settings, and every ten seconds. So a client that
moves to another port, a new client of a profile and a switch that forgot its settings are all handled by the same code.

- **Finding the port**: the network map's own rule (`where`), first with the address of the client's adapter, then with that of the VM. A client that
  is off keeps the port it had.
- **One change** is a task: read, change, read again, watch for a minute, and undo if the client (25 seconds) or the switch stops answering.
  Ports that carry the VLAN already are left alone, without a task. What failed waits for **Try again**, a new access, or the switch coming back.
- **Undo** takes back only what was really done (`switches.Done`). `State.PortVLANs` keeps it, so that the web interface can offer to take a VLAN
  off when nothing needs it any more. This never happens by itself.
- The network without a tag of a port is never changed. A VLAN that is that network is refused.

How each kind is changed:

- **SNMP**: the standard table of Q-BRIDGE-MIB. There is no standard way to save the running configuration, so a switch may forget the change at its
  restart. The server sees that and sets it again. The test writes one value that is there already. Many Cisco models don't have that table.
- **MikroTik**: RouterOS can't change VLANs over SNMP (only the name, scripts and a restart), so the server speaks its API. Entries that we add under
  Bridge > VLANs have the comment "Orchestration Server". An entry for several VLANs is not touched, because the port would get all of them. A bridge
  without `vlan-filtering` passes every tag, so there is nothing to change, and the server never turns the filter on. VLANs in the old menu of the
  switch chip are reported, not changed.
- **UniFi**: the official API (as of 10.3) has no VLANs of ports. The server uses the same addresses as UniFi's web page. A new VLAN becomes a
  network "VLAN only". Ports that allow all VLANs get it at once. The controller adds it to the exceptions of the other ports a moment later,
  so the driver waits two seconds before it changes a port. A port with a port profile is not changed, because others may share the profile. UniFi
  allows VLANs up to 4018.

`TestLive` in `internal/switches` changes a real switch and changes it back. Its comment says how to run it.

### Network tests

`internal/nettest` measures, `internal/server/nettests.go` decides who measures with whom and keeps the results (`nettests/` in the save area, the
last 200), `web/static/nettest.js` shows them. A test runs between two clients, or a client and this server, and never with anything else.
The near end leads and tells the far end what to do, in frames between the parts of the test that are signed with a key that only the two have. It
goes on without this server and reports afterwards. When one end is silent, the other one stops by itself.

Both ends send and count Ethernet frames themselves (`AF_PACKET`), below the bridge and the firewall. In one network the frames carry addresses made for
such tests (198.18.0.1 and .2). Through a router they carry the real ones. Receiving uses several rings, and `guard` keeps the frames away from the bridge with nftables.

| Test | What it does |
|---|---|
| Quick | Delay, full speed each way and both ways at once, 20 seconds |
| RFC 2544 | Throughput (search to 0.5 %), latency, frame loss in steps of 10 %, back-to-back, for each frame size |
| Y.1564 | Each service at 25, 50, 75 and 100 % of its committed rate, with its excess rate and above that, then all of them together |
| Bit errors | Pseudo-random bits of ITU-T O.150 in every frame. Counts wrong bits, lost frames and the adapter's checksum errors, because adapters drop damaged frames |
| Smart loopback | Sends every UDP test frame back with the addresses and ports the other way round, for a real tester at the other end |
| Cable | Speed, duplex, error counters, and lengths and faults of the pairs when the adapter can measure them (`ethtool --cable-test`) |
| Path | `mtr`, and a search for the largest packet |

- **What the results are worth.** They follow the standards but are not certified: two PCs measure, not a tester. Every report says so. When a PC was too slow, or
  frames got lost inside one, the test says that the PC was the limit and doesn't blame the network. Delays are there and back, as the clocks of two PCs don't agree well enough for one way.
- **Safety.** One test at a time on each machine. When a VM, a backup or an iSCSI connection runs on either, the server asks first. A speed limit holds for both ends, and
  the far end refuses orders above it. A test ends by itself after at most the time that was entered.
- **Report.** The result is one structure of tables (`NetResult`), which the page, the printed report and the comparison of two tests share. It can be attached to the machines in GLPI as a PDF.

### NetFlow

`internal/netflow` watches adapters and reports flows as NetFlow 5, NetFlow 9 or IPFIX. The agent runs it with what `Client.NetFlow` says. `followFlows`
(`internal/server/netflow.go`) works out the targets every few seconds, so a client follows when the NetFlow server here is deployed, moves or goes away.

- A source is an adapter of the client, the adapter of a VM (its tap device, found by the MAC address in the VM), or an adapter that **only listens** at a mirror port: it
  then takes everything in and gets no address. An adapter that is missing is looked for again every few seconds.
- A flow is reported 15 seconds after its last packet, at its end, and every minute while it goes on. NetFlow 5 has no IPv6, so that is left out there.
- Frames that come faster than they can be counted are shown as missed. Sampling lowers the load.
- NetFlow has no answers. **Send a test** therefore looks into the NetFlow server here whether something arrived. Of another server it can only say that it didn't refuse.
- Network tests are traffic too, and appear between 198.18.0.1 and 198.18.0.2.

## TPM and Secure Boot of a VM

**Virtual TPM.** `swtpm` runs as a systemd unit beside the VM and ends with it. The client compares its file with the last copy when
it polls the VM, and sends changes to the server (`vmstore`), before the message that the VM has stopped. The server
encrypts the contents with a key of its own (`State.TPMKey`, AES-256-GCM) and hands them back at the next start. The TPM belongs to one VM of
one client, so a VM profile gives each client a TPM of its own, and **Start fresh** of a copy makes a new one. If a client loses power, changes
since the last poll are lost.

A drive backup writes the encrypted contents into its description file. So they open only on a server that has the same key, which
a settings backup with a password contains. Restoring settings keeps the contents that the server has for the same VM, as they are newer.

**The client's own TPM** goes through QEMU's passthrough, without PPI, to one running VM. BitLocker must have a saved recovery key on every
encrypted drive of the client, because the VM can clear the chip. The measurements in it are those of the client's start, not of the VM's.

**Secure Boot** uses OVMF's build with SMM and Microsoft's keys. Debian's file of variables has only the keys of 2011, so the image
build adds those of 2023 (`image/secure-boot`). The server keeps a VM's UEFI
variables with Secure Boot apart from those without, and the first start with it begins with that file.

## Graphics card for a VM

`internal/agent/gpu.go` gives a graphics card to a VM through VFIO. Experimental: only tested with emulated cards.

**Which cards.** The inventory lists every graphics chip (`Inventory.Cards`) with the reason if a VM can't have it: no IOMMU, built in, in an IOMMU
group with devices that are not part of the card, or no answer, which is how a card looks that hangs. A card is all functions of its device. Intel's
Arc cards have a PCIe switch with the chip behind one port and the sound behind another, so the sound is looked for there too.

**Handing over.** Before the client loads its graphics drivers, it binds the cards that its VMs want to `vfio-pci` (`Welcome.Cards`). So no
driver ever has to let go of them, which is where many hang. The card that the firmware started with is left alone, because the client's own screen
is on it. That one, and a card that was chosen after the start, loses its driver when the VM starts and gets it back when the VM has
stopped. A write to the kernel that doesn't return within 30 seconds counts as failed, and only a restart helps then. `vfio-pci` runs with
`disable_idle_d3`, because several cards don't wake up from the deepest sleep.

**In the VM.** The card sits behind root ports of its own, which come after all other devices, so that these keep their places. Besides it the VM has
QEMU's VGA card for the web console, unless that is turned off. With KVM the processor gets Hyper-V's enlightenments and a vendor name of our own,
which drivers of AMD want according to reports. Its addresses are no longer than the IOMMU's, or the VM could put the card's memory where the IOMMU can't
reach. A VM with a card needs UEFI, because the firmware must place up to 32 GB of card memory.

**Keyboard and mouse.** Nothing is drawn on the client's monitor, and the agent only passes on the input. The mouse is a relative one, as the VM may have two
monitors and the agent doesn't know where they are. The tablet with absolute positions is tied to the screen of the web console. The lights of the keyboard
are not updated.

**Profiles** name no card. Each client gives its first one that a VM can have.

## Drives of the VM

A VM has a list of hard disks and CD/DVD drives (`proto.VMDisk`), in its boot order. Each has an ID that never
changes, and QEMU's block node is called after it. A disk is one of these:

| Kind | How the client opens it |
|---|---|
| Whole drive of the client | The device itself |
| File on a storage | NFS or SMB. Directly from a NAS when the clients reach it, otherwise from the server |
| File on a drive of the client | The client mounts that file system |
| iSCSI | QEMU's own initiator |
| NVMe over TCP | The kernel's initiator, because QEMU has none |
| Ceph RBD | QEMU's own client |

`internal/server/vmdisks.go` checks the list, opens the disks for a start and keeps the reservations.
`internal/agent/vmdisks.go` mounts, connects and turns them into options for QEMU.

- **One VM for each disk.** The server reserves a disk for the client that starts a VM with it, in `Client.Uses`, and
  releases it when the client reports that the VM ended or that it has just booted. A client that disappears keeps its
  disks, because its VM may still run. The administrator can release them on its page. Storage that other
  servers use too isn't protected by this.
- **Writing to a storage.** The share stays read-only for everybody else. Only the clients with a running VM that has a
  disk there may write, and only for that time.
- **When storage is away**, requests fail after about 30 seconds, and QEMU halts the VM instead of passing the error to its
  system. The agent lets it go on every 10 seconds until that works. This also covers a restart of the server.
- **Discs** can be changed and ejected while the VM runs. Other changes wait for its next start.
- A name with a placeholder, such as `vm/{id}.qcow2`, is a file that the server makes at the first start. It makes it only
  once. If it is missing later, the start fails instead of continuing with an empty disk.

### Several VMs and VM profiles

A client can have up to 20 VMs, or none, and runs one at a time, unless several are allowed (see below). They are in `Client.VMs`, and
all are equal: each has its own UUID, MAC addresses, UEFI variables, TPM, agent and settings, and each can be deleted. The client's boot choice
for all of them is `qemu-hypervisor`. Only the choice for the next start can name one, as `vm:<ID>`.
`internal/server/profiles.go` has all of this.

Two settings belong to each VM on its client, also to one from a VM profile (`PUT /api/clients/{id}/vm-options`):

- **Display locally** (`ClientVM.Local`). The VM is shown on the PC's own monitor and gets the keyboard, mouse and sound there. At most one VM of
  a client has it, and `showLocally` takes it from the others. Without one, the monitor shows the status screen.
  A remote terminal can take its place, see "Remote terminals".
- **Start with the PC** (`VMConfig.AutoStart`). With one VM at a time, `startWithPC` takes it from the others.

Somebody at the client can start another VM in its local menu. `Client.Picked` then shows that one until the next change, without changing the setting.

**From before v1.17.0** a client had one fixed VM, `Client.VM`, and more in `MoreVMs`. `migrate.go` turns saved data and backups of
version 1 into version 2: the fixed VM joins the list with everything it had, and keeps the empty ID, so that its drives, backups and
addresses stay right. The VM that the client's boot choice started is displayed locally, unless another one was on the monitor. A fixed VM that was never
used is left out. An older server refuses version 2, so go back only with a backup from before.

A **VM profile** is a VM on the server that many clients can have. Every client gets a full copy of its settings, made
by `derive`. The copy is made again when the profile or the client's hardware changes. These differ on each client:

- The UUID, MAC addresses, UEFI variables, Display locally and Start with the PC, which stay when the profile changes.
- Processor cores and memory, which are limited to what the client has.
- The network adapters. A profile only says "the client network" or "another adapter".
- The disks, through {id} and the other placeholders in their names. A profile can't use drives of a client.
- A disc that was inserted on one client, until the profile is edited.

Deleting a VM or a profile keeps its disk files unless the administrator ticks the box. A file that another VM still
uses is never deleted.

### Memory for the client itself

`maxVMMemory` is the limit that a VM can't go beyond. `goodVMMemory` is less: it leaves an eighth of the memory to the client, at
least 1.5 GB and at most 4 GB, for its Linux, QEMU itself and the cache. A new VM gets half of the memory (`newVMMemory`). VMs from a profile
are cut to the good value by themselves. For others the Summary shows a warning with a button. The VM keeps its memory until its next start.

### Several VMs at the same time

`Client.Several` is a switch on the client's Hypervisor page and off by default. `internal/server/several.go` has the rules, and
`internal/agent/vmset.go` keeps one runner for each VM on the client. Each has its own systemd unit, sockets, TPM and
directory, so a restart of the agent finds all of them again.

- **Status.** `Status.VMs` lists the VMs that run. `Status.VM` is still there and is the first of them, or the stopped one. Commands name their VM, and
  requests from the web interface have `?vm=` or `vm`. Without it, they mean the one that is shown.
- **Memory.** A start that doesn't fit beside the running VMs is refused, and the administrator can insist. A VM that
  starts by itself is then not started, and the log says so.
- **Drives.** Each VM reserves its own disks (`DiskUse.Owner` is its UUID). A whole drive belongs to one running VM,
  also against files on that drive. Two VMs can have different files on the same partition.
- **Start with the PC.** Every VM with this setting starts. With the switch off, only one VM can have it.
- **The client's monitor** shows the VM that is displayed locally, and no other one in its place while it is off. An installer is always shown.
  Keyboard, mouse and sound belong to the VM on the monitor.
- **Backups** need only the VM of that disk to be off. Backups of a whole drive, virus scans, a restart into another system,
  hardware tests and root images need all of them to be off. A schedule shuts down all that are in its way and starts the same ones again.
- **The Windows or Linux agent.** The PC's own system and each VM have an agent of their own (`Client.Windows`, `ClientVM.Windows`). A `sysID`
  names one of them, and is `101` or `101:v00000001` in the web interface. The server knows which VM an agent is in by the VM's UUID.
  Jobs, software, updates and sysprep are for one such system, and lists for many clients show each of them.

**Deploy new VM** (`newVMPage` in `hypervisor.js`) asks for the hardware and an ISO file, a root image or a profile. Saved as a
profile, the VM is made from that profile on this client too. A new disk has a placeholder in its name, so the server makes it at the first start.

### A VM on another client

A VM that is off can start on another client (`internal/server/away.go`, `awayapi.go`, and `vmaway.js` in the web interface). It is a
**guest** there: an entry in `VMs` with `Home`. Name, UUID, MAC addresses, UEFI variables and virtual TPM stay the same.

- **Settings** belong to the VM at home. `followGuests` copies them to the guest after every change and fits them to the other client (`guestConfig`): less
  memory or fewer cores where it has less, its own network adapters, no graphics card, and a virtual TPM in place of the PC's own. `fitNotes` tells the administrator.
- **One place only.** While a guest exists, the VM at home can't start. Nor can the guest while the client at home still has the disks in use
  (`runsElsewhere`), such as after a power cut in the middle of a run. A VM is sent, returned or kept only while it is off.
- **Disks on a storage, NAS or SAN** are opened by the other client like at home. File names and connections with placeholders keep the values of the
  client at home (`namesFor`), also after the VM was kept (`SANNames`).
- **Disks that only the client at home has** become `DiskLent` in the guest. The client at home lends them with one `qemu-nbd` for each disk
  (`internal/agent/lend.go`), from port 10900 on. Every start makes a new key for each disk, and the connection is encrypted with it (TLS with a shared key).
  Without the key, nobody gets in. The server sends each client the whole list of what it lends (`lend.apply`) and repeats it after a restart.
- **The client at home has to stay on** while it lends. It is turned on first when it is off, it can't be restarted from here, its jobs and other VMs don't get
  the disks, and a start of its own boots the hypervisor, so that the system on a lent drive never runs twice.
- **When the network drops**, the connection ends after about 13 seconds (`tcp_retries2`), and QEMU tries again for 10 more. Then the VM pauses, before the system in it gives up
  the drive. The agent lets it go on once the disk is back.
- **Return** takes the firmware variables and TPM home and removes the guest.
- **Keep** makes it a VM of the other client, and the VM at home goes away. Local disks are copied first, one after another (`moveNext`), to a file on a storage or a drive
  of that client. The old files and drives stay. If a copy fails, the VM is where it was before.

A running VM can't move. Backups and root images are made at home while the guest is off.

### Root images and copies

A **root image** is a disk that never changes again. A **copy** is a client's own disk that starts from it. In a VM's drives a
copy is `{"kind": "clone", "image": "i..."}`, and it is made when the VM starts for the first time (`State.Copies`). Each image
has versions, and a copy stays on its version until somebody starts it fresh. The code is in `internal/server/images.go`,
`volumes.go`, `thin.go` and `deploy_vms.go`, and in `internal/agent/copy.go`.

| Place | Image | Copy |
|---|---|---|
| Storage | `root-images/<ID>-v1.qcow2`, read-only | QCOW2 file in `vm-copies/` with the image as its backing file, by a relative path |
| LVM thin storage | thin volume | thin snapshot |
| Ceph | RBD image with a protected snapshot | RBD clone |
| Other SAN, or not the same place | | full copy, made by the client's `qemu-img` |

**Where the buttons are.** On the Hardware page of a VM, beside each of its drives: Make root image, or for a copy its image and
version with Start fresh (`rootImage` in `drives.js`).

**Making an image.** The server asks the Windows agent in the VM to run sysprep, or trusts that somebody did. When the VM has
shut down, the client copies the disk. It opens the disk read-only first and looks at Windows' own `State.ini`: an image that was
not generalized is refused, because all copies would be the same computer.

**The first start of a copy.** Before QEMU starts, the client opens the copy through the kernel's NBD and writes the answer file to
`Windows\Panther\unattend.xml`. It comes from the saved Windows answers, without the parts for WinPE, or holds only the computer
name. The client also removes the token of the Windows agent, so the copy signs up again, as the Windows in the VM of its client. This happens once for each copy.

**LVM thin storage.** Erase and format, LVM, makes one volume group with one pool on a partition. The server gives each volume to
the one client that needs it, through the kernel's iSCSI or NVMe target, and takes it back when the VM has stopped. With iSCSI the
client has an own password. NVMe has no password here: the name that a client has to give contains a secret key, which goes over the
network in the clear. The kernel offers a volume only once, so a client that reads an image gets a snapshot of it.

When the pool is full, writes fail at once and the VMs halt, instead of losing data. The server reads the use every 15 seconds,
writes an email, and refuses new copies from 90%.

**Backups.** A schedule of the kind `images` copies each finished version once, because it never changes, and only checks that
copy later (`imagebackup.go`). The server reads the image itself: with `qemu-img` into a VHDX file, and from Ceph as a compressed
stream. **Put back** makes a lost volume again under its old name, so the copies that build on it work again. It refuses while the
volume is there, and gives the new one its name only when it is complete.

The same schedule copies the templates of containers (`templatebackup.go`), because the disk of a container is worth nothing without
its template. The copy is the same squashfs file, and is compared with the template each time.

**Deploying to many.** The wizard saves a VM profile and runs the command "deploy" on the chosen clients. It works like the
other commands for many clients. With "new clients", a computer that the server has never seen gets the profile when it signs up.

### The menu on the client's own monitor

It is set per client and off by default. The server sends the agent a list of entries (`proto.Menu`) when the client
connects and when something changes. Each entry has an ID that means nothing to the agent: it sends the ID of the
chosen one back, and the server does the rest. So new kinds of entries need no change in the agent.

- The countdown to the usual VM only runs when the client has just started. Any key stops it.
- The agent shows the menu only while it is connected and no VM, test, backup or installation runs.
- Whoever sits at the client can start its VMs and its own system, restart it and turn it off. They can't change any settings.

### Remote terminals

A client can show another computer on its own monitor. A connection is saved on the server with the clients and groups that may
use it (`internal/server/terminal.go`, `internal/proto/terminal.go`). The interface still calls it `desktops` and `rdp:<ID>`, as
when RDP was the only type, so that saved ones carry over. There are two ways to use one:

- **Display locally** (`Client.Terminal`, `internal/server/localdisplay.go`) says what the monitor shows: a VM, a remote terminal or our
  status screen. VMs run in the background, start with the PC and can be managed meanwhile.
- The boot choice `rdp:<ID>` starts no VM. It is also an entry of the menu above.

| Type | Program at the client | Sign-in |
|---|---|---|
| RDP | FreeRDP | Account |
| VNC | TigerVNC, also through SSH | Password, or none |
| SPICE | remote-viewer, directly or for a VM on Proxmox through its API | Password, or an account or API token of Proxmox |
| X11 | A program over SSH, or the login screen of the other computer (XDMCP) | Account of SSH, or there |
| X2Go | nxproxy over SSH, driven by `terminal_x2go.sh` | Account of SSH |
| SSH | xterm | Account of SSH |
| Web page | Chromium on the whole screen, with nothing saved | On the page |

- They need an X server and the drivers of graphics chips. Those would take memory on every client, so they are in images of their own,
  made by `image/25-remote-desktop.sh`: `remote-desktop.squashfs`, and `web-page.squashfs` with the browser on top of it. The agent loads
  them from the server at the first use and lays them over `/usr`, read-only. They contain only what the client image lacks, so all
  are always made together.
- The agent draws the sign-in form on the text console. X starts only for a session and ends with it. The program runs as
  a user of its own without rights, and gets passwords through a pipe, a file of its own or `SSH_ASKPASS`, so none is in the list of processes.
- Ctrl+Alt+F12 belongs to the client in every type. Other keys go to the other computer.
- NVIDIA's firmware is not included, because it is large. Those chips use the simple picture of the firmware, on one monitor.
  The setting for a simple picture does the same for other chips that make trouble.
- The first certificate or SSH key that a computer shows is saved with the connection on the server, for all clients. Another one
  is refused until an administrator forgets the old one. FreeRDP 3.15 mixes up its messages for a new and a changed
  certificate, so the agent compares with the list itself.
- When everything for the sign-in is saved, a client connects by itself after its start, and tries again every 15 seconds while the
  computer can't be reached. After a wrong password it waits, so that the account is not locked.
- X2Go's own client for Python is not used, because it fails with the Python of Debian 13. The script does the same steps with `ssh`. A session stays on the other
  computer when the client disconnects, and goes on at the next sign-in. The server there needs `libencode-locale-perl` for that.
- While a remote terminal is used, the client is restarted only if the administrator insists. Backups and virus scans may run.
- The clipboard is not shared, because there is nothing beside the session to copy from or to.

**Does it answer.** The web interface asks `GET /api/desktops/checks` while somebody looks at the list. The server then talks to each service
just far enough to know that it is the right one (`CheckTerminal` in `internal/agent/terminal_check.go`), and never signs in, so that no account is locked. An open port
alone is not enough for the green dot. Answers are kept for 45 seconds, and for 10 minutes for VNC, whose servers turn away a computer that connects too often.

**Test.** `TestTerminal` signs in once with what is in the form. SSH and VNC are spoken by our own code. For RDP the server runs FreeRDP with
`+auth-only` in the client image, which it mounts for that moment. XDMCP and the accounts of a web page can't be tested, and the answer says so.
Both look from the server. A client in another network can see something else.

### Connections to a NAS or SAN

A connection is saved once on the server, with placeholders in the names of the target, the image and the client
(`internal/server/connections.go`). `{id}` is the UUID of the client, or its MAC address when the UUID is missing or shared with
another client. It is saved when the client is first seen, and can be changed, so that a new PC takes over the disks of the one
it replaces. The name of the client towards the storage (initiator, host NQN) contains `{id}` by default, because much storage
allows one initiator for each target. Exceptions replace single values for single clients. The disks themselves are
made on the storage.

## Linux containers

A client that runs the hypervisor can run up to 30 containers (`Client.Containers`), several at a time and beside its VM. LXC runs
them. `internal/server/containers.go` and `templates.go` are the server's part, `internal/agent/containers.go`, `ctinside.go` and
`ctscreen.go` the client's. In the boot menu a container is `ct:<ID>`: the hypervisor starts, and with it this container. A container
with the start box ticked starts at every start of the hypervisor.

**Templates.** The server turns whatever it gets into a squashfs file in `containers/templates/` on a storage. Downloads come from
the lists of linuxcontainers.org and Proxmox over HTTPS, and have to match the checksum in the list. The client mounts the file over the network,
read-only, so that many containers share it.

**Files of a container.** Its root is an overlay: the template below, and the container's disk above, which holds only the
differences. The disk is a file on a storage, a file on the client, or block storage, as for a VM, and is opened through `qemu-nbd` with ext4
on it. Without a disk, a tmpfs takes its place. The server reserves the disk in `Client.Uses` with the owner `ct:<ID>`.
`orchestration.json` on the disk says which template it belongs to, because the differences make no sense with another one.
A backup or restore names this disk `ct:<ID>` and opens it as `/dev/nbd0`, like the disk of a VM. Meanwhile it stays reserved, and the
container doesn't start (`Client.copiesCT`).

**User IDs.** A container is unprivileged by default: its root is an ordinary user of the client without rights. Each has its own range of 65536 IDs,
kept on its disk. Only the template is mounted with shifted IDs, as the kernel can't write to an overlay whose upper part is shifted. So
the files on the disk have the shifted IDs, and a saved template gets the plain ones back. AppArmor and seccomp limit containers further.

**Life.** Each container is a systemd unit `orch-ct-<ID>`, and its `qemu-nbd` another one. So both go on when the agent
restarts, and the agent finds them again. Before the client restarts or turns off, the containers are shut down.

**Inside.** Before a start the client writes the host name and, unless the system has its own settings, DHCP for `eth0`. After it, the agent
runs `ctsetup.sh` in the container, which sets the passwords and installs the packages and the desktop. Programs of the agent enter the
container with `lxc-attach`. Sockets in it are opened with `openat2`, so that a link in the container can't lead to a file of the client.

**Terminal and desktop.** The browser's terminal (xterm.js) and noVNC reach the client through the same tunnel as the VM's console. The terminal
is a shell of root in the container. The desktop is XFCE on TigerVNC's X server, which listens only on a socket in the container.

**Restart from the inside.** LXC restarts a container on its own, but fails when its console was in use on the client's monitor. A hook
notes the restart, and then the agent starts LXC again on the same mounted files.

**The client's monitor** shows the VM while one runs, unless somebody picked a container since. Otherwise it shows the container that started
last: its desktop, or its text console on the eighth terminal of the client. The agent draws the desktop itself from VNC
and passes the keyboard and mouse on, as it does for the VM.

Not possible: the client's real graphics chip in a container, because the client's image has no drivers for graphics chips.

## Services of the server

The server itself can run services in Linux containers: an LDAP server, GLPI, MediaWiki, Wazuh, a NetFlow server, a syslog server, Zabbix, an MQTT broker, Node-RED and Home Assistant. `internal/server/services_*.go` decide what has to be
done, `internal/svc` has what runs in the containers, and `agent.Host` starts them with the same code that runs containers on clients.

**A new kind of service** needs an entry in `serviceKinds` (`services_state.go`), its program step in `installProgram`
(`services_deploy.go`), a script in `internal/svc/data`, and its text in `web/static/services.js`. What the LDAP groups may do in it is
in `Profiles` and `Rights` of the same entry. The container, address, name,
certificate, hardening, logins, notes, backups and updates are the same for all.

**Deployment** (`services_deploy.go`). One task with a step for each part: network, Debian template, container, updates, program,
hardening, file check, restart as a test, and a real sign-in at the end. GLPI also gets a test record through its API, which is removed
again. A deployment that failed stays in the list with its reason, and **Try again** starts over with an empty disk.

**What belongs into a container** is worked out from the settings, in parts (`wanted`): network, DNS names, sign-in, certificate, connection
to LDAP, and the program's settings. `Service.Applied` holds a checksum of each part that was brought in. Every five seconds the
server compares them (`lookAtServices`) and brings in what differs. So changes may happen in any order, also while a service is off: GLPI
deployed before LDAP is connected once the LDAP server is there, and a restored container gets today's address and passwords.

**Network.** With the first service, the adapter of the client network becomes a port of the bridge `br0` (`Settings.Bridge`), which takes
over its MAC address and address. The network stops for a few seconds then. A service has a fixed address outside the range of the DHCP server and a name in
BIND. There is no VLAN for a service: this server has no address in a VLAN, so it could not reach the service, nor the service its DNS.

**Packages** come through a small proxy in the server (`svc.Proxy`), so the client network needs no router. It is open only for the
container of a running deployment or update, and only to the package servers of its system (and those of Wazuh). GLPI's own package is loaded by the server
and compared with the checksum that GitHub gives, or uploaded.

**Certificates.** The server is a certificate authority for its services (`svc/ca.go`). Certificates are renewed by themselves 60 days
before they end. An own certificate takes the place of one for a service with a web page.

**Hardening.** `data/harden.sh` applies the rules of the CIS benchmark for Debian 13, Level 1, as far as they make sense in a container.
`svc.LeftOut` lists those left out with the reason, and the web interface shows that list. AIDE records the files at the end.

**The wiki** (`services_wiki.go`, `data/wiki.sh`, `data/wiki/`) is the MediaWiki 1.43 LTS of Debian, so **Update** brings its security fixes together with those of Debian.
`LocalSettings.php` belongs to this server and is replaced with each update. `own-settings.php` beside it is for the administrator and is never changed.
- *Sign-in.* A small extension of ours (`SignIn.php`, `Directory.php`) checks the password with the LDAP server and gives the account the wiki's groups reader, editor and sysop. There is one form for everybody,
  and `Localadmin` is the only account with a password in the wiki. Every five minutes `sync.php` looks again, so whoever is switched off or leaves a group loses the rights
  and is signed out. While the LDAP server is down, everybody keeps them.
- *Reading* needs a sign-in unless the settings say otherwise. Uploaded files go through `img_auth.php`, which asks the same.
- *Links.* `Template:Server services` and `Template:GLPI address` are written by this server when addresses change. All other starting pages are written once. GLPI gets a link from each machine to its page in the wiki.
- *Readable copy.* `copy.php` writes all pages as plain web pages into one ZIP file, which stays in the container until the next one.
- *MariaDB* runs with `innodb_snapshot_isolation = OFF`, because MediaWiki fails with error 1020 otherwise.

**The NetFlow server** (`netflow.go`, `data/netflow*.sh`) is nfsen-ng with nfdump. Debian has no nfsen-ng and no OpenSwoole for PHP, and its nfdump lacks
fixes for damaged reports, so the image build makes all three from fixed commits (`image/15-nfsen-ng.sh`) and the server brings them along.
**Update** therefore brings Debian's fixes, and a new nfsen-ng and nfdump only with a new version of this server.
- *Parts.* `nfcapd` receives on UDP port 9995 and gives each sender a folder. `nfsen-ng` listens only inside the container. Apache in front of it has the certificate and the sign-in.
- *Sign-in.* nfsen-ng has no accounts. Apache asks for the local login or an LDAP account in one of the allowed groups. Everybody who gets in sees everything.
- *Names.* Every minute `netflow-sources` gives nfsen-ng the list of senders, with the names of the clients and network devices that this server knows.
- *Space.* Every hour `netflow-clean` deletes what is older than the chosen days, then the oldest until the rest fits into the chosen size.
- *Routers.* `switches.FlowReporter` turns on Traffic Flow in a MikroTik router with the login from the network map. Other targets in the router stay.

**Zabbix** (`zabbix.go`, `zabbixsync.go`, `zabbixdata.go`, `internal/zabbix`, `data/zabbix*.sh`) is the 7.0 LTS of Debian with PostgreSQL and Apache, so **Update** brings its fixes together with those of Debian.
Zabbix keeps numbers. Events, such as a power cut, belong to this server.
- *Parts.* The database listens only on its socket and knows the programs by their Linux users. Zabbix's own port is open only inside the container, so nothing but the web page on port 443 can be reached from outside.
- *Accounts.* `zabbix-setup.sh` sets the passwords of `localadmin` and of this server's own account in the database. Everything else goes through the API (`setUpZabbix`): the sign-in with LDAP, where Zabbix makes an account at the
  first sign-in and gives it the role of its group, and how long values are kept, which counts for all templates.
- *Whose is what.* A host that this server made has the tag `orchestration` with its source, such as `net:n1a2b3c4` or `client:100`, and a technical name that never changes. Only those are changed. Templates, macros, tags and
  items that somebody added to them in Zabbix stay.
- *Network devices.* Each entry of the GLPI page and the network map becomes a host. This server first asks it over SNMP who made it (`templateFor`), and adds it only once it has answered. Communities and passwords are in
  secret macros, which Zabbix never shows. A digest per host in `zabbixService.Hosts` says what was written last, so that nothing is written when nothing changed. A port without a link is no problem unless the settings say so, because PCs are turned off at night.
- *Values from here.* Once a minute `zabbixRound` takes everything from `readings.go` and the load of clients and the server into a queue, and sends it with `history.push`, each value with its own time. The key
  in Zabbix is `orch["<our key>"]`. Zabbix only knows a new item after some seconds, so a refused value is tried again in the next rounds. While Zabbix is away the queue is saved every 15 minutes. `zabbixHistory` reads values back: single ones, or hours when they are old or many.
- *Alarms.* Each round reads the open problems. Those of the chosen severity go through `s.alert` with the kind `zabbix`, and end there when they end in Zabbix. Problems that another one explains are left out. Tickets in GLPI are opened once per
  problem, and get a note when it is over. When Zabbix itself can't be reached for 10 minutes, that is an alarm too.
- *Gone.* A device or client that was deleted here is turned off in Zabbix, and its values stay until somebody deletes them on the page.

**The syslog server** (`syslog.go`, `data/syslog*.sh`) is Debian's rsyslog.
- *Ports.* 514 with UDP and TCP, 6514 with TLS, for the networks in the settings or all that this server knows (`logNets`). 2514 with RELP is open only for the other services of this server (`openPorts`). Plain TCP loses the first lines when
  the other side goes away, and RELP confirms each message.
- *Files.* Each address has a folder in `/var/log/remote`, with a file for each day. A line is the time of arrival in UTC, severity, facility, and the message as it came. `syslog-clean` packs earlier days, and deletes what is older than the chosen days, then the
  oldest until the rest fits. It is a service that stays, because each run of a timer would be a message.
- *The other services* send their journal, and the files of programs that don't use it (`logFiles`). That is the part `syslog` in `serviceParts`. `syslog-client.sh` needs only rsyslog, an address and the list of files, so it fits into any container with Debian or Ubuntu, and a new kind
  of service gets it without further work. What can't be sent waits on the disk. A line is lost only if the sender is switched off hard while it is on its way.
- *Search.* `syslog-search.sh` goes through the files from the newest day back and stops after some seconds, and the page then says how far it came. There is no index, so a search over months for a rare word is slow. Times are compared as text.
- *Silence.* Every minute `syslog-devices.sh` tells when each address wrote last. `lookForSilence` raises the alert `logs`, unless the service is turned off or the device may be silent. After a start of the syslog server each device has the whole time again, because nobody could send before.
- *MikroTik.* `switches.LogReporter` adds an action named `orchestration` and its rules. It tries CEF over TCP first, and plain syslog when the router's version doesn't know that.

**The syslog server and Wazuh.** The container of the syslog server gets the Wazuh agent even when the others don't. It reads two files that rsyslog writes for it: `cef.log` and `syslog.log`. Messages of services that have an agent are left out (`LOCAL`), so nothing comes twice.
`wazuh-syslog.py` adds our decoders to Wazuh's custom space, as the part `cef` of Wazuh. They read CEF, and name the actions of UniFi and MikroTik as Wazuh's own rules expect it (`authentication-failure`, `config-modified` and so on), so no rules of ours are needed.
- The custom space has a root decoder of its own (`orchestration-root`). It sits in an integration with the category `unclassified`, which Wazuh doesn't store. In any other category each event would be stored twice.
- Wazuh takes changes only through a draft and a test. It refuses them while somebody's own integration waits in the draft. The script then says so, and this server tries again later. Only our own entries are ever changed.

**The MQTT broker** (`mqtt.go`, `data/mqtt*.sh`) is Debian's Mosquitto. Its accounts belong to this server and are written as a whole into its password and rights files, which it reads again without a restart.
- *Accounts.* Each device has its own, limited to the topics that are entered for it. Node-RED, Home Assistant and this server (`mqttBroker`) have one each, and the local login sees everything. LDAP accounts can't sign in: a device can't change its password every few months.
- *Ports.* 8883 with TLS for everybody, and 1883 without, if that is ticked, for the accounts of devices only. So the passwords that open every topic never cross the network in the clear.
- *Who is there.* `readVisits` reads the log of the broker for the page **Devices**: who is connected from where, and who was turned away.
- *Backups.* A description without passwords still has the hashes of the devices' passwords, so devices go on working after a restore. Only their passwords can't be shown any more.

**The connection with the broker** is a part of its own (`mqtt` in `serviceParts`). It comes in when both services are there, in any order, and again when the passwords change. A service whose administrator chose another broker, or removed ours, is left alone.

**Node-RED** (`nodered.go`, `data/nodered*.sh`, `data/nodered/`) comes with this server, because Debian has none and its Node.js is too old. `image/16-node-red.sh` packs it with FlowFuse's dashboard and a Node.js.
**Update** brings a new one only with a new version of this server. Nodes that somebody added stay.
- *Sign-in.* Node-RED can't ask an LDAP server, so `settings.js` runs `orch-signin`. The sessions are our own (`tokens`) and only name the person. The rights are looked up again each minute, so a change or a switched-off account counts at once. **Viewer** sees the flows, **Editor** changes them. An editor can run any program as the user `node-red` in the container.
- *Pages of flows*, such as a dashboard, are protected by Apache with the same accounts, unless the settings open them for everybody.
- *Settings.* `settings.js` is replaced with each change. `/etc/node-red/own-settings.js` is for the administrator. The broker is in the flows as `${MQTT_HOST}` and so on, with the values in `/etc/node-red/env`, so a new password needs no change of the flows.

**Home Assistant** (`home.go`, `data/home*.sh`, `data/home/`) is the official container image, without Docker. This server loads the image from ghcr.io, or from Docker Hub when that does not work, checks each part with its checksum, and streams it into the container, where the layers are unpacked over each other.
A unit of systemd runs its Python with that folder as the root directory and without root rights. An update replaces the folder, and `/var/lib/home-assistant/config` stays.
- *First start.* `talk.py` goes through the first steps with the local login, sets the time zone and the address, and lets Home Assistant listen only for Apache in front of it. It uses the same API as the web page. If the local login has another password, as after a restore, it is set while Home Assistant is off.
- *Sign-in.* LDAP accounts come in through Home Assistant's `command_line` provider, which runs `orch-signin`. Home Assistant gives rights only at the first sign-in, so a small integration of ours (`data/home/__init__.py`) compares them every five minutes and switches people off who may not sign in any more.
- *Certificates.* Home Assistant trusts the list that comes with Python's `certifi`. `ca.py` adds our authority to it before each start.
- *Versions.* The newest one is used unless the settings name one. `homeTested` is the one that this was tested with. The setup depends on the API, so test it again with a newer one from time to time.
- *Left out.* Apps (add-ons) need Home Assistant OS. USB sticks and Bluetooth of the server are not given to the container.

`cmd/orch-signin` (`internal/signin`) checks a name and password with the LDAP server for programs that can't, looks somebody up, or lists everybody with their rights. It reads a file that this server writes, and runs as the user of the program.

**Sign-in.** People come from the LDAP directory (`svc/directory.go`), also on the console and over SSH in the container of a service: only the group
`administrators` gets in, with `sudo`. Each container has two local logins that work without LDAP, one of its Linux and one of its program. They are
in its **Notes**. The LDAP container has only local logins, because it must work when LDAP does not.

Once LDAP is there and an administrator has signed in to it as a test, the web interface of this server asks for a name and password
of the directory too (`signin.go`). `administrators` may do everything. `readonly` may look: `readOnlyRoute` lists what
they can't even read, such as backups, keys and consoles. A session ends when its person is changed in the directory. **Local login** is
the first administrator's password, and it is ticked when the directory doesn't answer. The text menu on the server's own
screen always uses that one.

**Backups** are in `services/` on a storage: a compressed copy of the disk, a description without passwords, and the template
that the disk needs. The service is off meanwhile, for the same reason as other containers. A backup from elsewhere is refused
when its disk refers to another file (`plainQcow2`), because it would be read as root.

**Wazuh** (`wazuh.go`) runs the indexer, the manager and the dashboard in one container with Ubuntu 24.04, because Wazuh supports no Debian.
The hardening is the same script as for Debian. `wazuh.sh` installs the packages, holds them, so that only an update of the service changes
them, and lets them make their own certificates and passwords. `wazuh-setup.py` then sets the local administrator, the LDAP sign-in of the
indexer, and the rights by group: **Administrator** and **Read only**, each in the indexer and in the manager. What somebody set up in Wazuh itself stays.
The server raises `vm.max_map_count` of its kernel for the indexer. The key of Wazuh's packages is loaded by the server over HTTPS, not by the container.

**The Wazuh agent** is offered like a package (`wazuh.agent` for Windows, `wazuh-agent` for Linux) as long as there is a Wazuh here. Its
installers lie next to the disk of the service, were checked against Wazuh's checksum, and always have the version of the service. `splitWazuh` takes the
agent out of a list and makes a job of its own, which runs `wazuh-agent.ps1` or `wazuh-agent.sh`. The script is only written when the PC gets
the job, with a key that lets one agent join within two hours. The PC compares the installer with the checksum in the script.
An agent is known by the name of its computer. `wazuh-setup.sh` lets a computer take the place of an agent with its name that is not connected,
so installing it again works at once. Wazuh itself makes it wait for an hour.
`WinPC.Wazuh` remembers the version, for updates and removal. The other services get the agent as one of their parts (`wazuh` in `serviceParts`).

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

## The server on a local drive

The drive gets a GPT with a partition for GRUB in BIOS mode, an EFI partition, 12 GB for the system (`ORCH-LOCAL`), a
save area of 4 GB (`ORCH-SAVE`) and, if wanted, a storage in the rest. It always starts in both modes. The loaders for
UEFI are the ones that Debian signed. A repair makes the EFI and the system partition anew and leaves the others alone.

After copying the settings, the server on the USB drive saves nothing any more, so that no change gets lost
between the two. Only the server that was started is in charge: the other drive's settings are not touched.

The system stays what it is on the ISO, a read-only file that live-boot puts into memory as needed. Each version is in a
folder `system-<random>` with its kernel, the files for clients and its kernel options. An update copies the
new one beside the old one, reads everything back, and notes it in GRUB's environment file as the one to try:

1. GRUB removes that note before it starts the new version. So if that hangs or crashes, the next start is the old one.
2. A kernel panic restarts after 30 seconds. `orch-fallback.timer` restarts the server if the new version has not
   confirmed itself after 10 minutes.
3. The server confirms the new version when it has run for a minute, and keeps the old one to go back to.

The new version copies the settings before it reads them. When the old version is back, it takes that copy.

Downloads come from the releases on GitHub and have to match the release's `SHA256SUMS`. An uploaded ISO is only
checked for being one of ours.

## The server's own screen in full

`orch-gui.service` starts cage, which shows one program in full screen, with Chromium, as a user without rights.
Chromium draws with the processor, so Mesa's drivers are not in the image. Its policies allow only the
server's own address and no downloads, file dialogs or developer tools. It trusts the server's self-made certificate by its
key. The page runs in full screen mode so that it gets the shortcuts for new windows and tabs, and ignores them.

The web interface knows this browser by its address, 127.0.0.1. It shows the button for the text menu only there. After 10
minutes without use the page signs out, except on the pages with the clients' screens and the network map: there
the session loses every right but to look at them. The next key or click asks for the password.

## The menus of the web interface

The page has three parts: the tree of machines at the left (`web/static/tree.js`), the menu of what is selected there
(`web/static/menu.js`) and the page itself. `drawFrame` in `app.js` puts them together.

**Parts.** What can be selected in the tree is a part: the server, a service, a client, a VM or a container. `partOf` in
`client.js` and `servicePart` in `tree.js` find the one for an address. `look` in `tree.js` gives its icon, its dot and its state in
words, `controls` its buttons. The line above the page and the right-click menu both come from `controls`. All VMs and
containers are below their client, and the one that is displayed locally has a small monitor beside its name. The client itself shows only This PC. Its
Overview says which VM is displayed locally, and changes it. `leadOf` says what a client shows first.

**The menu of a part** opens with a right click on its row in the tree, or a long press on a touch screen, also in the strip of icons (`openMenu`
and `longPress`). It starts with the name and state. The server and each PC have their power buttons there, and on the line above the page under **Actions**.

**To add a page**, write an object with `open(el, ctx)` in the file of its subject, and add one line to the right list. The comment at
the top of `menu.js` lists what an entry can have.

| The page is about | The list |
| --- | --- |
| the PC itself, such as its network | `clientMenu` in `client.js`, after `{ group: 'This PC' }` |
| every VM | `vmPages` in `client.js` |
| every container of a client | `containerPages` in `containers.js` |
| every service | `servicePages` in `services.js` |
| the server | `serverMenu` in `server.js` |

For example, `{ id: 'network', name: 'Network', ...networkPage }` under "This PC" is the page `#client/101/network`, and
`kids: [{ id: 'network/tests', name: 'Tests', ...networkTests }]` puts another one below it.

- What a page does to a whole VM, container or PC, such as starting it elsewhere, belongs in `controls` in `tree.js`. It is then under **More** and
  in the right-click menu too. What changes the PC's power is in `power.js`.
- The `id` is the address after `#server/` or `#client/101/`. What follows it goes to the page as `ctx.sub`. IDs stay when an
  entry moves, and `clientAddress` translates the addresses from before, such as `#client/101/console`.
- The pages of a VM are `vm/<ID>/summary`, `/console`, `/hardware`, `/boot`, `/settings` (Options), `/backup` and `/history`, and get its
  ID as `ctx.vm`. The first VM has an empty ID and the address `vm/first`. `vm/main` leads to the VM that is displayed locally on
  whichever client is open.
- `#client/101` is always the first page. The page "Overview" of the PC has the address `summary`, as before.
- The state is new every 2 seconds, and `swap` keeps elements that look the same. Handlers must therefore look up the client again by its ID
  instead of using the one they were made with.
- `hidden` entries, such as the installation of Windows, are opened from another page and are in the menu only meanwhile.
- Choosing iSCSI storage in the boot menu before it is set up opens its setup. The boot choice is saved only after the
  setup was, so canceling changes nothing.
- The browser remembers which sections and machines are open (`localStorage`).
- "OS in this VM" is under the Summary of each VM, and "Manage Windows" or "Manage Linux" under "OS on this PC", while our agent in that
  system is connected. The address always works, so the page stays open when the VM stops and says so.
- The icons on the Overview (`guests.js`) follow the same rules as the buttons at the top, from `vmActions` in `client.js`.
- `modal()` in `ui.js` gives every window its X. Windows with fields ask before they throw input away, others also close
  with a click beside them. `confirmBox` closes as "no".

**Drawers.** `drawer` in `drawers.js` makes the tree and the task list into drawers, with a handle, an edge to drag and a size that the browser
remembers. They start closed on small screens. The closed tree is a strip of icons. On a phone the **Menu** button opens it over the page instead.

**Restart and shut down.** `internal/server/power.go` restarts a VM by shutting it down and starting it again, so that new hardware settings
count. It restarts or turns off a PC after its VMs and containers have shut down. These run as tasks that can be stopped. A VM that is
still on after 3 minutes stops them, unless the administrator allowed to turn it off. While a job such as a backup runs on the client, the server refuses.
"Restart at once" and "Power off at once" on the client's Settings don't wait for anything.

## The top bar and its lamps

`web/static/topbar.js` draws the top bar as a drawer that slides away; the browser remembers it. While it is hidden, the handle
shows the worst yellow or red lamp. `internal/server/lamps.go` works out the lamps for the internet, DNS, saving the settings, the power and
the storage. A check returns a `finding`, and `lampMemory` turns it into a color from what happened before: yellow for a fault
that is new or was not long ago, red for one that lasts, or for something that has not worked once since the server started.
Settings that can't be saved and a missing or failing drive are red at once, a network share only when the fault lasts. To add
a lamp, call `set` in `lamps()` and add an icon to `kinds`.

The bar also has the power buttons of the PC that is open, or of the server (`web/static/power.js`), in one border with its name and state.

When the lamp for saving is red, `web/static/saving.js` puts a warning above every page. `orch-setup` writes the reason to `/run/orch-save-why`.

## Diagnostics

`internal/diag` has one script for Linux (the server, clients and other machines) and one for Windows. They print
sections that start with `@@ first 12 Name` or `@@ last 12 Name`: which lines the short version keeps, and how many. Each
command has a time limit, and a part that fails says so without stopping the rest. Programs are listed without arguments.

`CmdDiagnose` asks an agent to run its script. `internal/server/diag.go` adds what only the server knows, such as settings of VMs, lamps, tasks and
failed jobs, also for machines that are off. Everything then goes through the same filter:

1. `trace.Mask` takes out the secrets of the settings and everything that looks like one.
2. `hideSerials` takes out the serial numbers and UUIDs from all inventories, and patterns such as Windows' names of USB devices.
3. On request, `nameless` replaces names and addresses with numbers, the same one for the same name. It knows the names in
   the settings and in paths such as `C:\Users\name`. A name that only appears in some log line can remain, and the window says so.

The commands for machines without an agent load the script over HTTP and check its SHA-256, which came over HTTPS. Their
output doesn't pass the server, so steps 2 and 3 don't apply.

## The task list

Everything that somebody or the server does is a task, with its steps and the exact commands. `internal/server/tasks.go` keeps
them, `internal/trace` records commands, and `web/static/tasks.js` shows them.

- The list is a drawer at the bottom. Closed, it is one line with the latest task, which turns red when one failed that nobody has seen yet.
- `Task.Guest` names the VM, container or service that a task is about (`about` in `power.go`), so that its page **Task history** can show
  only those: `/api/tasks?client=101&guest=vm:<ID>`. Tasks from earlier versions don't have it. New commands for a VM should set it.
- The context says who does something and which task it belongs to. `s.events.begin(ctx, client, name)` starts a task, or a
  step when `ctx` belongs to a task that runs. `plan` names steps that are still to come, `hide` keeps secrets out, `stopWith`
  allows the Stop button, `end(err)` says how it went. `s.events.add` is for what is over at once.
- `trace.Command(ctx, ...)` takes the place of `exec.CommandContext` and records the command line, output, result and time.
  `s.sys.with(ctx).run` does the same. Commands that only look at something every now and then have no task and aren't kept.
- What a request runs before its task has a name goes to that task. A request that changed settings and named no task gets
  one, and the first task of a request lists what changed from and to.
- Work that outlives a request uses `values(s.ctx, r.Context())`. What a client or an installer does goes on without us:
  `follow("job:<ID>")`, `deploy:`, `win:` or `run:` ties it to the task, also after a restart of the server.
- Agents send their commands as `proto.Trace` messages, with the key of the server's command, job or installation. They keep up
  to 500 of them while the connection is gone. An agent of an earlier version sends none.
- Debian's installer doesn't tell what it runs, so its own steps and log lines stand in for commands.
- Secrets are replaced by dots before anything is saved: all secrets in the settings, by the names of their fields
  (`isSecretKey` in `taskchanges.go`), those given to `hide`, and everything that looks like a password, a key or a token.
- Tasks are in the save area, in `tasks/`: one file with lines for each day and a compressed file for the details of a task.
  They are kept for 90 days and 200 MB unless set otherwise, and never use more than a fifth of the drive. A task that runs is
  saved every 20 seconds at most, to spare a USB drive.

## Security limits

- Whoever is at the server can install, erase, change the password and shut down in its text menu, without a password.
- An administrator can also start the installation on a local drive in the web interface, which asks for the password again.
- Pictures of assets go to GLPI without the place where they were taken, but what they show is up to you: a nameplate has serial numbers, and a note on a monitor can be a password.
- Diagnostics are for administrators only. The two scripts can be downloaded by anyone on the network. They hold nothing secret.
- Everything rests on the client network being isolated. TFTP and the boot images are not encrypted, so
  anyone on that network could read a client's boot file, including its key, or run a rival DHCP server.
- Shared drives are not encrypted on their way, whichever kind of sharing you choose. Their passwords are stored readable in the save area
  and in backups without a password, and the web interface shows them to whoever is signed in. NFS and NBD have no password: they
  trust the addresses that you allow.
- iSCSI traffic is not encrypted. The password (CHAP) keeps other computers out but does not hide the data.
- iSCSI, NVMe, Ceph, NFS and SMB traffic of VM drives is not encrypted either. Passwords of connections are stored readable
  in the save area and in backups without a password, and a client gets the one of its disk when its VM starts. The web
  interface never shows them.
- A client that runs a VM of another client can read and change the drives that are lent to it, as long as it runs. Their keys are in the save area until the VM stops.
- While a VM has a disk on a storage of the server, its client can write to that whole storage. NFS recognizes the
  client only by its address. Keep files that matter to others, such as ISO files, on another one.
- A VM with an adapter on the client network is on that network too.
- The access to change switches is stored readable in the save area. Whoever has it can change the network, so give this server a user of its own with no
  more rights than needed. A settings backup without a password leaves it out. SNMP v1 and v2c and the API of a MikroTik without TLS
  send it in the clear. The certificate of a UniFi controller or router is trusted when it is first seen, and another one is refused later.
- The tokens and addresses for alerts are stored readable in the save area. A settings backup without a password leaves them out. The client that watches the
  server gets those it needs. A text message's sender can be forged, but all that an answer can do is stop an alert from going to the next person.
- Containers share the kernel of the client. A flaw in it can let a container out. A **privileged** container can take over the client, so leave
  that off for anything you don't trust. Templates from elsewhere are programs of others: use sources that you trust.
- Everybody who is signed in to the web interface is root in every container. The passwords of containers are saved as bcrypt hashes.
- Services of the server share its kernel. Their containers are unprivileged, but a flaw in the kernel can let one out, and then it has
  the server. The passwords, keys and notes of services are encrypted in the save area, but the key is there too. This protects
  settings backups without a password, which don't contain them, not a stolen drive of the server.
- The installers of the Wazuh agent are given to everybody in the client network, as they are public. The key for joining Wazuh is not: it goes
  over the encrypted connection of our agent, works once, and ends after two hours.
- NetFlow has no encryption and no sign-in: whoever is in the client network can read the reports on their way and send false ones. The container takes UDP port 9995 from everybody
  there. Who talks to whom can be personal. Keep it only as long as you need it, and check what your rules for employees say.
- Syslog on port 514 has no encryption and no sign-in: whoever is in an allowed network can read messages on their way, and send false ones in the name of another device. Port 6514 encrypts, but doesn't ask the device for a certificate either.
- Logs can hold names, addresses and now and then a password that was typed into the wrong field. Only administrators can search them here. A backup of the syslog server holds all of them.
- The messages between the services of this server and the syslog server are not encrypted. They stay on the bridge inside the server.
- On port 1883, MQTT has no encryption: whoever is in the client network can read the passwords and messages of devices there. Such an account opens only its own topics. Turn the port off when all devices can do TLS.
- Whoever may edit flows in Node-RED, or manages Home Assistant, can run programs in that container and read the passwords in it, among them the one of its account in the LDAP server, which can read names and groups but no passwords.
- Home Assistant loads parts for many devices from the internet by itself, and integrations from elsewhere are programs of others.
- Sensors and automations here are a convenience. They don't replace an approved fire or burglar alarm.
- A network test fills the network for its time. Frames of a test between two clients go through the switches like any others, so others there notice it, unless there is a speed limit.
- Smart loopback answers anyone who sends UDP to the client while it runs, unless the address of the tester is entered. Ports that the client itself uses are left alone.
- A backup of a service is not encrypted. It holds everything the service knows, such as GLPI's data or the directory with
  hashed passwords.
- Smoke, gas and water sensors only give more information. They don't replace approved smoke alarms, a fire alarm system or the alarm of an insurer.
- The communities and passwords for the SNMP of UPSs and sensors are stored readable in the save area. A settings backup without a password leaves them out.
  SNMP v1 and v2c send them, and all values, in the clear. Whoever can send false answers in that network could fake a power cut and so shut down the machines
  of a plan. Use SNMP v3 where the card has it.
- An incident report is a record, not a proof against this server's own administrator, who can change files on its drive.
- The time that this server gives to its network is not signed.
- Whoever is in the LDAP group `administrators` can do everything here, in GLPI and as root in the service containers.
- Shared printers take jobs from everyone on the client network, without a password and without encryption, as network
  printers do. Borrowed USB devices are encrypted on their way, but their data passes through the server in the clear.
- A USB device that a VM or container gets from another client can attack that client and the VM just like one that is plugged in there.
- A virus scan finds what its scanner knows. It can't prove that a PC is clean.
- The firmware check finds known flaws, weak settings and changed versions. A firmware that was manipulated well can lie about itself.
- The password of a scheduled settings backup is stored readable in the save area, because the server needs it at night.
- An administrator can run any command as root on a client, through the backup and restore commands.
- An administrator can also run anything on a PC with the Windows agent. The saved keys in the state and in backups let
  their holder connect as such a PC, and the enrollment key lets a machine register as one. The program for other PCs
  contains that key. It is loaded without encryption, but the command that loads it checks its checksum.
- Update files and installers from a storage run as the system account on the PCs. Who can write to the storage can
  therefore run anything there. Windows checks the signature of updates, but nobody checks installers.
- Windows answer files hold the passwords of the new accounts, the Wi-Fi password and the product key. They are
  stored readable in the save area and in backups, and Windows itself needs them that way in the file. The script
  that ends the setup removes the file from the new computer.
- The answers for a Linux installation go to the client without encryption: the administrator's password as a hash, and
  the boot loader password readable, because the installer's own script needs it that way. They are served only under a
  random address while the installation runs, and removed from the server's save area when it ends. A saved profile keeps both
  in the save area and in backups: the first as a hash, the second readable.
- An administrator can run anything as root on a computer with the Linux agent. When the agent updates itself, the
  hardening's file check (AIDE) reports the changed program.
- BitLocker recovery keys are stored readable in the save area, because the server uses them without anyone there.
  A settings backup contains them only when it has a password, which encrypts the whole file (AES-256-GCM, with a
  key made by Argon2id). Deleting a client deletes the keys of its drives.
- The product key built into a PC is stored readable with its hardware list. The web interface gets it only when
  somebody presses **Show key** or sends the client to GLPI, and a settings backup contains it only when it has a password.
- Whoever is signed in to the web interface can read and write the files of a PC with our agent, with the rights of the person who is signed in
  there, and all files of containers. Each transfer is in the task list.
- A client reads the file system of the extra drive after a VM has written to it. A VM that you don't trust could attack the client that way, so don't get files from such a VM.
- The contents of virtual TPMs are encrypted in the save area and in drive backups, but the key is in the save area too. This
  protects the backups, not a stolen drive of the server. A running VM's client has them readable in its memory.
- A VM with a graphics card controls real hardware. The IOMMU keeps it away from the memory of the client and of other VMs, but it could change
  the firmware of the card, which stays after the VM is gone. Give a card only to VMs that you trust.
- A VLAN keeps a VM or container away from other networks only as well as the client does. Whoever controls the client reaches every VLAN that its
  switch port carries, so let the port carry only those you need.
- Anyone at the client can use the VM on its monitor and keyboard. Turn that off under **Monitor and sound** in the
  client's console if they shouldn't.
- Saved passwords of remote terminals are stored readable in the save area, and a client gets the one it uses. A settings backup
  contains them only when it has a password. Anyone at a client with a saved password is signed in at once.
- The certificate or SSH key of a remote terminal is trusted when it is first seen. Whoever pretends to be that computer at that moment is believed.
- Passwords of Windows shares are stored readable in the save area and in backups without a password. Clients that mount such a
  share directly receive its password.
- The password of the mail account is stored readable in the save area and in backups without a password.
- The password of the GLPI account, its application token and the SNMP communities and passwords are stored
  readable in the save area and in backups without a password. Use a GLPI account that may only add and change
  assets, and SNMP access that may only read. The GLPI password is sent without encryption only after you agree to
  it. BitLocker recovery keys are never sent to GLPI.
- Sensors are not a burglar or fire alarm: radio can be jammed, batteries run out, and the server or its network can be off.
- The number of a badge is all that a reader sees, and simple cards can be copied, so a badge shows who probably came and must not open anything important. The numbers
  are stored readable in the save area. A settings backup without a password leaves them out.
- Whoever has an account at the MQTT broker for all topics can see which rooms are occupied, and can send false messages of sensors. Give each device its own account and topics.
- Technicians reach only the maintenance pages and their reports, checked on the server for each request (`technicianRE`, `technicianWrites`). They can add entries and change their own, never delete one.
- Names of people are in the logbook, in tickets that it writes to GLPI, and in settings backups. Nothing deletes them by itself. Entries that wait on a phone are stored readable in its browser.
- During a test of a backup, a copy of the whole drive is in the place where it restores to. A drive with BitLocker stays encrypted there. After a crash of the client, that file stays until the next test. The system in the
  VM runs programs of the backed up PC, but has no network.
