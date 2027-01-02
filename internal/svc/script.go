package svc

import (
	"embed"
	"fmt"
	"maps"
	"slices"
	"strings"
)

//go:embed data data/wiki data/home/__init__.py
var data embed.FS

func file(name string) string {
	b, err := data.ReadFile("data/" + name)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// Vars are the variables of a script. They go in over its input, so that no
// list of processes shows a password.
type Vars map[string]string

// Script puts the named parts together for /bin/sh. All of it is read before
// the first line runs, because programs in it would read the rest as their input.
func Script(v Vars, parts ...string) string {
	var b strings.Builder
	b.WriteString("main() {\n")
	for _, k := range slices.Sorted(maps.Keys(v)) {
		fmt.Fprintf(&b, "%s='%s'\n", k, strings.ReplaceAll(v[k], "'", `'\''`))
	}
	b.WriteString(file("lib.sh"))
	for _, p := range parts {
		b.WriteString(file(p + ".sh"))
	}
	b.WriteString("}\nmain </dev/null\n")
	return b.String()
}

// Schema is for the directory: accounts and groups of Linux.
func Schema() string { return file("rfc2307bis.ldif") }

// Exception is a rule of the benchmark that a container doesn't follow.
type Exception struct {
	Rules string `json:"rules"`
	Why   string `json:"why"`
}

// LeftOut are the Level 1 rules that don't fit a container.
var LeftOut = []Exception{
	{"1.1.1, 3.2: Kernel modules", "A container has no kernel of its own. Modules belong to the server."},
	{"1.1.2: Separate partitions", "The container has one disk. /tmp and /dev/shm get the required options."},
	{"1.3: AppArmor", "The server confines the whole container. Profiles inside of it would need rights that it doesn't have."},
	{"1.4: Boot loader password", "There is no boot loader."},
	{"1.5: Settings of the kernel", "Only the server can change them. Those for the network are set."},
	{"2.3: Time synchronization", "The container uses the clock of the server."},
	{"4.1: ufw", "nftables does the same job directly, because ufw needs kernel modules that it can't load here. Only the ports of the service and SSH are open."},
	{"5.4.1: Expiry of the saved local login", "It is the way in when LDAP is down, so it must not expire."},
	{"6.1.2: Log of the kernel", "It belongs to the server."},
}

// WazuhSetup is the program that sets up Wazuh from the inside.
func WazuhSetup() string { return file("wazuh-setup.py") }

// WazuhAgent is a script of its own for a computer with Linux, or with Windows.
// Its variables are the same for both, see there.
func WazuhAgent(linux bool, v Vars) string {
	var b strings.Builder
	for _, k := range slices.Sorted(maps.Keys(v)) {
		if linux {
			fmt.Fprintf(&b, "%s='%s'\n", k, strings.ReplaceAll(v[k], "'", `'\''`))
		} else {
			fmt.Fprintf(&b, "$%s = '%s'\n", k, strings.ReplaceAll(v[k], "'", "''"))
		}
	}
	if linux {
		return b.String() + file("wazuh-agent.sh")
	}
	return b.String() + file("wazuh-agent.ps1")
}

// WazuhCEF is the program that gives Wazuh the decoders for the CEF format.
func WazuhCEF() string { return file("wazuh-syslog.py") }

// WikiFiles are the files of the wiki's own extension and its settings, for wiki.sh.
func WikiFiles() Vars {
	v := Vars{}
	for k, n := range map[string]string{"EXTENSION": "extension.json", "MESSAGES": "en.json", "DIRECTORY": "Directory.php", "SIGNIN": "SignIn.php", "PAGES": "pages.php", "SETUP": "setup.php", "SYNC": "sync.php", "COPY": "copy.php", "SETTINGS": "settings.php"} {
		v[k] = file("wiki/" + n)
	}
	return v
}

// NodeREDFiles are the settings of Node-RED and a program that talks with it.
func NodeREDFiles() Vars {
	return Vars{"SETTINGS": file("nodered/settings.js"), "TALK": file("nodered/talk.js")}
}

// HomeFiles are what Home Assistant gets from this server.
func HomeFiles() Vars {
	return Vars{"TALK": file("home/talk.py"), "CA_TOOL": file("home/ca.py"), "COMPONENT": file("home/__init__.py"), "MANIFEST": file("home/manifest.json")}
}

// GLPISetup is the program that sets up GLPI from the inside.
func GLPISetup() string { return file("glpi-setup.php") }
