package debinst

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// Options are the answers to what the installer would ask.
type Options struct {
	Hostname     string
	Domain       string
	DNS          []string // as DHCP hands them out
	Address      string   // fixed, such as 10.77.0.20/24. Empty for DHCP
	Gateway      string   // with a fixed address, optional
	User         string
	PasswordHash string // for /etc/shadow
	GrubPassword string // the installer's own script needs it readable
	// Removable also puts the boot loader where a UEFI without entries looks for
	// it, as that of a VM after the installation.
	Removable bool
}

var (
	hostRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	userRE = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
	hashRE = regexp.MustCompile(`^\$6\$[A-Za-z0-9./]{1,16}\$[A-Za-z0-9./]{86}$`)
)

// The installer refuses these names, and the hardening makes the last two groups.
var reserved = strings.Fields(`root daemon bin sys sync games man lp mail news uucp proxy www-data backup list irc gnats
	nobody adm tty disk kmem dialout fax voice cdrom floppy tape sudo audio dip operator src shadow utmp video sasl plugdev
	staff users nogroup netplan ftn mysql tac-plus alias qmail qmaild qmails qmailr qmailq qmaill qmailp asterisk vpopmail
	vchkpw slurm hacluster haclient ceph opensrf libvirt-qemu admin bind crontab cupsys dcc dhcp dictd dnsmasq dovecot
	fetchmail firebird ftp fuse gdm haldaemon hplilp identd input jwhois klog kvm lpadmin messagebus mythtv netdev powerdev
	radvd render saned sbuild scanner slocate ssh sshd ssl-cert sslwrap statd syslog telnetd tftpd sshusers sugroup`)

func CheckHostname(n string) error {
	if !hostRE.MatchString(n) {
		return errors.New("the hostname can use small letters, digits and dashes, up to 63 of them")
	}
	return nil
}

func CheckUser(n string) error {
	if !userRE.MatchString(n) {
		return errors.New("the user name must start with a small letter, and can use small letters, digits, dashes and underscores")
	}
	if slices.Contains(reserved, n) || strings.HasPrefix(n, "systemd-") {
		return fmt.Errorf("the user name %q is reserved by Debian. Choose another", n)
	}
	return nil
}

// CheckPassword asks for what the hardened system itself demands later.
func CheckPassword(p string) error {
	n, kinds := len([]rune(p)), map[int]bool{}
	for _, r := range p {
		switch {
		case unicode.IsControl(r):
			return errors.New("the password can't contain control characters")
		case unicode.IsUpper(r):
			kinds[0] = true
		case unicode.IsLower(r):
			kinds[1] = true
		case unicode.IsDigit(r):
			kinds[2] = true
		default:
			kinds[3] = true
		}
	}
	if n < 14 || len(kinds) < 3 {
		return errors.New("the password needs at least 14 characters, with three of these: capital letters, small letters, digits, other characters")
	}
	if len(p) > 128 {
		return errors.New("the password is too long")
	}
	return nil
}

// CheckGrubPassword allows what passes through the installer unchanged and can
// be typed in the boot loader, which knows only the US keyboard.
func CheckGrubPassword(p string) error {
	if len(p) < 14 {
		return errors.New("the boot loader password needs at least 14 characters")
	}
	if len(p) > 128 || strings.ContainsFunc(p, func(r rune) bool { return r <= ' ' || r > '~' || r == '\\' }) {
		return errors.New(`the boot loader password can use letters, digits and common symbols, but no spaces, no \ and no accents`)
	}
	return nil
}

func (o *Options) check() error {
	if err := errors.Join(CheckHostname(o.Hostname), CheckUser(o.User), CheckGrubPassword(o.GrubPassword)); err != nil {
		return err
	}
	if !hashRE.MatchString(o.PasswordHash) {
		return errors.New("the password was not prepared")
	}
	if strings.ContainsAny(o.Domain, " \t\r\n\\") {
		return errors.New("the domain is not valid")
	}
	for _, d := range o.DNS {
		if _, err := netip.ParseAddr(d); err != nil {
			return fmt.Errorf("%q is not the address of a name server", d)
		}
	}
	if len(o.DNS) == 0 {
		return errors.New("the address of a name server is missing")
	}
	if o.Address != "" {
		if p, err := netip.ParsePrefix(o.Address); err != nil || !p.Addr().Is4() {
			return errors.New("the fixed address is not valid")
		}
		if _, err := netip.ParseAddr(o.Gateway); o.Gateway != "" && err != nil {
			return errors.New("the address of the router is not valid")
		}
	}
	return nil
}

// preseed adds our answers to those on the disc.
func preseed(disc string, o *Options) (string, error) {
	if err := o.check(); err != nil {
		return "", err
	}
	type answer struct{ key, kind, value string }
	ours := []answer{
		{"netcfg/hostname", "string", o.Hostname},
		{"netcfg/get_hostname", "string", o.Hostname},
		{"netcfg/get_domain", "string", o.Domain},
		// With several adapters it takes the one the client started from, which is in BOOTIF.
		{"netcfg/choose_interface", "select", "auto"},
		// Without a router in the server's settings there is no way to the internet, and none is needed.
		{"netcfg/no_default_route", "boolean", "true"},
		// The installer's DHCP script then stops before it notes the name servers.
		{"netcfg/get_nameservers", "string", strings.Join(o.DNS[:min(len(o.DNS), 3)], " ")},
		// Some switches need up to half a minute before they let traffic through.
		{"netcfg/link_wait_timeout", "string", "30"},
		{"netcfg/dhcp_timeout", "string", "60"},
		{"passwd/user-fullname", "string", o.User},
		{"passwd/username", "string", o.User},
		{"passwd/user-password-crypted", "password", o.PasswordHash},
		{"cis/grub-password", "password", o.GrubPassword},
		// The drive was confirmed in the web interface, and orch-disk picks only that one.
		{"partman-lvm/confirm", "boolean", "true"},
		{"partman-lvm/confirm_nooverwrite", "boolean", "true"},
		{"partman-efi/non_efi_system", "boolean", "true"},
		{"cdrom-detect/eject", "boolean", "false"},
		// The disc is a directory, so it can't be unmounted and mounted elsewhere.
		{"cdrom-detect/hybrid", "boolean", "true"},
		{"preseed/early_command", "string", "sh /orch/early.sh"},
		{"preseed/late_command", "string", "sh /orch/late.sh"},
	}
	if o.Removable {
		ours = append(ours, answer{"grub-installer/force-efi-extra-removable", "boolean", "true"})
	}
	if o.Address != "" {
		p := netip.MustParsePrefix(o.Address)
		ours = append(ours, answer{"netcfg/disable_autoconfig", "boolean", "true"},
			answer{"netcfg/get_ipaddress", "string", p.Addr().String()},
			answer{"netcfg/get_netmask", "string", net.IP(net.CIDRMask(p.Bits(), 32)).String()},
			answer{"netcfg/get_gateway", "string", cmp.Or(o.Gateway, "none")},
			answer{"netcfg/confirm_static", "boolean", "true"})
	}
	var b strings.Builder
	// An answer can go over several lines, each but the last ending in \.
	skip, inside := false, false
	for _, line := range strings.Split(strings.ReplaceAll(disc, "\r\n", "\n"), "\n") {
		if !inside {
			f := strings.Fields(line)
			skip = len(f) > 1 && slices.ContainsFunc(ours, func(a answer) bool { return a.key == f[1] })
		}
		inside = strings.HasSuffix(line, `\`) && (inside || !strings.HasPrefix(strings.TrimSpace(line), "#"))
		if !skip {
			b.WriteString(line + "\n")
		}
	}
	b.WriteString("\n### From the orchestration server\n")
	for _, a := range ours {
		b.WriteString(strings.TrimRight("d-i "+a.key+" "+a.kind+" "+a.value, " ") + "\n")
	}
	return b.String(), nil
}

const earlySh = `#!/bin/sh
# Runs before the installer does anything. The watcher must not keep the pipes
# of debconf open, or the installer waits for it.
/orch/` + proto.LinuxAgentFile + ` installer watch >/dev/null 2>/var/log/orch.log </dev/null 3>&- 4>&- 5>&- 6>&- 7>&- 8>&- 9>&- &
set -e
sh /cdrom/cis/early.sh
# The installer finds the disc in place and skips its search, and with that
# these two parts, which make the disc a source of packages.
anna-install apt-mirror-setup
anna-install apt-cdrom-setup
cp /orch/disk.sh /lib/partman/init.d/00orch_disk
chmod 755 /lib/partman/init.d/00orch_disk
`

// The disc's own script after this one leaves the choice of the drive alone
// when there is one already.
const diskSh = `#!/bin/sh
. /usr/share/debconf/confmodule
d=$(/orch/` + proto.LinuxAgentFile + ` installer disk 2>>/var/log/orch.log)
if [ -z "$d" ]; then
	# The server was told why. Never go on, or the installer would offer other drives.
	while :; do sleep 60; done
fi
db_set partman-auto/disk "$d"
db_set grub-installer/bootdev "$d"
exit 0
`

const lateSh = `#!/bin/sh
if ! sh /cdrom/cis/late.sh; then
	echo "the CIS hardening failed" >/orch/failed
	exit 1
fi
/orch/` + proto.LinuxAgentFile + ` installer finish 2>>/var/log/orch.log
`

// Answers is the archive that goes on top of the installer's own first file
// system. program is the agent for Linux.
func Answers(disc string, o *Options, c *proto.LinuxSetup, program []byte) ([]Entry, error) {
	p, err := preseed(disc, o)
	if err != nil {
		return nil, err
	}
	b, err := json.Marshal(c)
	if err != nil {
		return nil, err
	}
	return []Entry{
		{Name: "preseed.cfg", Mode: 0o600, Body: []byte(p)},
		{Name: "orch", Mode: fs.ModeDir | 0o700},
		{Name: "orch/setup.json", Mode: 0o600, Body: b},
		{Name: "orch/early.sh", Mode: 0o700, Body: []byte(earlySh)},
		{Name: "orch/disk.sh", Mode: 0o700, Body: []byte(diskSh)},
		{Name: "orch/late.sh", Mode: 0o700, Body: []byte(lateSh)},
		{Name: "orch/" + proto.LinuxAgentFile, Mode: 0o755, Body: program},
	}, nil
}
