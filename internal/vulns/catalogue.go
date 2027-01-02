package vulns

import (
	"cmp"
	"fmt"
	"regexp"
	"strings"
)

// known is a program whose name in the lists we know for sure. Everything else
// is looked for by its name, and such a result is only possible, not confirmed.
type known struct {
	name    *regexp.Regexp // as Windows lists it, in lower case
	title   string         // for a group of entries that belong together
	in      []string       // vendor:product in the lists
	version *regexp.Regexp // of the name, when the version field has something else
	life    string         // the product at endoflife.date
	cycle   func(version, name string) string
	edition string         // only rules for this edition, unless the maker wrote them
	upTo    bool           // the maker lists only the newest version with the flaw, so older ones have it too
	skip    *regexp.Regexp // fixed versions that are about something else with the same name
	guess   bool           // the version that Windows shows is not always the real one
}

func k(name string, in ...string) *known {
	return &known{name: regexp.MustCompile(name), in: keys(in)}
}

// keys writes them as in the lists.
func keys(in []string) (out []string) {
	for _, s := range in {
		v, p, _ := strings.Cut(s, ":")
		out = append(out, Key(v)+":"+Key(p))
	}
	return out
}
func (k *known) called(t string) *known { k.title = t; return k }
func (k *known) from(re string) *known  { k.version = regexp.MustCompile(re); return k }
func (k *known) lives(slug string, f func(version, name string) string) *known {
	k.life, k.cycle = slug, f
	return k
}

func (k *known) without(re string) *known { k.skip = regexp.MustCompile(re); return k }

func byVersion(v, _ string) string { return v }
func firstPart(v, _ string) string { return major(v) }

var yearRE = regexp.MustCompile(`\b20\d\d\b`)

func byYear(_, name string) string { return yearRE.FindString(name) }

var javaRE = regexp.MustCompile(`^1\.(\d+)\.0(?:[ _]update_?(\d+)|_(\d+))?$`)

// windowsPrograms is the catalogue for Windows.
var windowsPrograms = []*known{
	k(`^google chrome$`, "google:chrome"),
	k(`^microsoft edge$`, "microsoft:edge_chromium", "microsoft:edge"),
	k(`^brave$`, "brave:brave"),
	{name: regexp.MustCompile(`^mozilla firefox .*\besr\b`), in: keys([]string{"mozilla:firefox_esr", "mozilla:firefox"}), edition: "esr"},
	k(`^mozilla firefox\b`, "mozilla:firefox"),
	{name: regexp.MustCompile(`^mozilla thunderbird .*\besr\b`), in: keys([]string{"mozilla:thunderbird_esr", "mozilla:thunderbird"}), edition: "esr"},
	k(`^mozilla thunderbird\b`, "mozilla:thunderbird"),
	k(`^adobe acrobat (reader )?20(15|17|20|24)\b`, "adobe:acrobat", "adobe:acrobat_reader", "adobe:acrobat_2024", "adobe:acrobat_2020"),
	k(`^adobe acrobat\b`, "adobe:acrobat_dc", "adobe:acrobat_reader_dc", "adobe:acrobat_reader", "adobe:acrobat"),
	k(`^7-zip\b`, "7-zip:7-zip"),
	k(`^winrar\b`, "rarlab:winrar"),
	k(`^notepad\+\+`, "notepad-plus-plus:notepad++", "notepad-plus-plus:notepad-plus-plus", "notepad++:notepad++"),
	k(`^vlc media player`, "videolan:vlc_media_player", "videolan:vlc"),
	k(`^putty\b`, "putty:putty").from(`release (\d+\.\d+)`),
	k(`^winscp\b`, "winscp:winscp"),
	k(`^filezilla (client )?[\d.]+$|^filezilla$`, "filezilla-project:filezilla_client"),
	k(`^filezilla server`, "filezilla-project:filezilla_server"),
	k(`^git$|^git version`, "git-scm:git", "git:git"),
	k(`^tortoisegit\b`, "tortoisegit:tortoisegit"),
	k(`^python \d+\.\d+\.\d+.*\((64-bit|32-bit|arm64)\)$`, "python:python", "python:cpython", "python_software_foundation:cpython").called("Python").from(`^python (\d+\.\d+\.\d+\w*)`).lives("python", byVersion),
	k(`^node\.js$`, "nodejs:node.js", "nodejs:node").lives("nodejs", firstPart),
	{name: regexp.MustCompile(`^java \d+ update \d+|^java\(tm\) se (development kit|runtime environment) \d+|^java se development kit \d+`), title: "Oracle Java", in: keys([]string{"oracle:jdk", "oracle:jre", "oracle:java_se", "oracle_corporation:java_se", "oracle_corporation:jdk"}), upTo: true, life: "oracle-jdk", cycle: func(v, _ string) string { return regexp.MustCompile(`^\d+`).FindString(v) }},
	k(`^libreoffice [\d.]+|^libreoffice$`, "libreoffice:libreoffice", "the_document_foundation:libreoffice").lives("libreoffice", byVersion),
	k(`^openvpn [\d.]+`, "openvpn:openvpn").from(`^openvpn ([\d.]+)`),
	k(`^wireshark\b`, "wireshark:wireshark", "wireshark_foundation:wireshark").lives("wireshark", byVersion),
	k(`^gimp\b`, "gimp:gimp"),
	k(`^oracle (vm )?virtualbox`, "oracle:vm_virtualbox", "oracle_corporation:vm_virtualbox", "oracle_corporation:virtualbox").lives("virtualbox", byVersion),
	k(`^vmware workstation`, "vmware:workstation", "vmware:workstation_pro"),
	k(`^vmware tools$`, "vmware:tools", "vmware:vmware_tools"),
	k(`^docker desktop`, "docker:desktop", "docker:docker_desktop"),
	k(`^teamviewer$|^teamviewer \d+$`, "teamviewer:teamviewer"),
	k(`^teamviewer host`, "teamviewer:teamviewer_host", "teamviewer:teamviewer"),
	k(`^anydesk$`, "anydesk:anydesk"),
	k(`^keepass password safe`, "keepass:keepass"),
	k(`^keepassxc$`, "keepassxc:keepassxc"),
	k(`^irfanview\b`, "irfanview:irfanview"),
	k(`^foxit (pdf )?reader`, "foxitsoftware:foxit_reader", "foxit:pdf_reader", "foxitsoftware:pdf_reader", "foxit_software_inc.:foxit_pdf_reader"),
	k(`^foxit (pdf editor|phantompdf)`, "foxitsoftware:phantompdf", "foxitsoftware:pdf_editor", "foxit_software_inc.:foxit_pdf_editor"),
	k(`^gpl ghostscript`, "artifex:ghostscript"),
	k(`^imagemagick\b`, "imagemagick:imagemagick"),
	k(`^ultravnc`, "uvnc:ultravnc", "ultravnc:ultravnc"),
	k(`^tightvnc`, "tightvnc:tightvnc"),
	k(`^tigervnc`, "tigervnc:tigervnc"),
	k(`^greenshot`, "getgreenshot:greenshot", "greenshot:greenshot"),
	k(`^itunes$`, "apple:itunes"),
	k(`^powershell 7`, "microsoft:powershell", "microsoft:powershell_7.4", "microsoft:powershell_7.5").lives("powershell", byVersion),
	k(`^microsoft visual studio code`, "microsoft:visual_studio_code"),
	k(`^visual studio .*2019`, "microsoft:visual_studio_2019", "microsoft:microsoft_visual_studio_2019_version_16.11").lives("visual-studio", firstPart),
	k(`^visual studio .*2022`, "microsoft:visual_studio_2022", "microsoft:visual_studio_2022_version_17.14", "microsoft:visual_studio_2022_version_17.12").lives("visual-studio", byVersion),
	k(`^microsoft \.net (runtime|sdk) - |^microsoft \.net (runtime|sdk) \d`, "microsoft:.net", "microsoft:.net_6.0", "microsoft:.net_8.0", "microsoft:.net_9.0", "microsoft:.net_10.0", "microsoft:.net_11.0",
		"microsoft:.net_8.0_installed_on_windows", "microsoft:.net_9.0_installed_on_windows", "microsoft:.net_10.0_installed_on_windows", "microsoft:.net_11.0_installed_on_windows").called("Microsoft .NET Runtime").from(`runtime -? ?(\d+\.\d+\.\d+)`).lives("dotnet", firstPart).without(`\.\d{3}$`),
	k(`^microsoft asp\.net core \d+\.\d+\.\d+`, "microsoft:asp.net_core", "microsoft:asp.net_core_8.0", "microsoft:asp.net_core_9.0", "microsoft:asp.net_core_10.0").called("Microsoft ASP.NET Core").from(`core (\d+\.\d+\.\d+)`).lives("dotnet", firstPart),
	k(`^microsoft teams$`, "microsoft:teams", "microsoft:teams_for_desktop"),
	k(`^microsoft onedrive$`, "microsoft:onedrive"),
	k(`^microsoft office .*\b(2010|2013|2016|2019|2021|2024)\b`).lives("office", byYear),
	k(`^microsoft sql server 20\d\d( \(64-bit\))?$`).lives("mssqlserver", func(_, n string) string {
		return map[string]string{"2012": "11.0", "2014": "12.0", "2016": "13.0", "2017": "14.0", "2019": "15.0", "2022": "16.0", "2025": "17.0"}[yearRE.FindString(n)]
	}),
	k(`^microsoft exchange server 20\d\d`).lives("msexchange", byYear),
	k(`^microsoft sharepoint .*20\d\d`).lives("sharepoint", byYear),
	k(`^mysql server`, "oracle:mysql", "oracle:mysql_server", "oracle_corporation:mysql_server").lives("mysql", byVersion),
	k(`^mysql workbench`, "oracle:mysql_workbench"),
	k(`^mariadb [\d.]+`, "mariadb:mariadb").lives("mariadb", byVersion),
	k(`^postgresql \d+`, "postgresql:postgresql").lives("postgresql", firstPart),
	k(`^apache tomcat`, "apache:tomcat", "apache_software_foundation:tomcat").lives("tomcat", byVersion),
	k(`^forticlient`, "fortinet:forticlient", "fortinet:forticlientwindows"),
	k(`^globalprotect$`, "paloaltonetworks:globalprotect", "palo_alto_networks:globalprotect_app"),
	k(`^cisco anyconnect secure mobility client`, "cisco:anyconnect_secure_mobility_client"),
	k(`^cisco secure client - anyconnect`, "cisco:secure_client", "cisco:anyconnect_secure_mobility_client"),
	k(`^wazuh agent`, "wazuh:wazuh"),
	k(`^dell command \| update`, "dell:command_update", "dell:dell_command_update_dcu"),
	k(`^dell supportassist$`, "dell:supportassist_for_home_pcs", "dell:supportassist_for_business_pcs"),
	k(`^lenovo vantage`, "lenovo:vantage"),
	k(`^obs studio`, "obsproject:obs_studio"),
	k(`^audacity\b`, "audacityteam:audacity"),
	k(`^blender$`, "blender:blender"),
	k(`^inkscape\b`, "inkscape:inkscape"),
	k(`^veeam backup & replication`, "veeam:backup_replication", "veeam:veeam_backup_replication").lives("veeam-backup-and-replication", byVersion),
	{name: regexp.MustCompile(`^zoom( workplace)?( \(64-bit\)|\b)`), in: keys([]string{"zoom:zoom", "zoom:workplace_desktop", "zoom:meeting_sdk", "zoom_communications:zoom_workplace"}), guess: true},
	k(`^openssl \d`, "openssl:openssl").from(`^openssl (\d+\.\d+\.\d+[a-z]*)`).lives("openssl", byVersion),
}

// chromium are browsers that are built from Chrome, and have its flaws up to the same first number.
var chromium = regexp.MustCompile(`^(microsoft edge|brave)$`)

// linuxPrograms are packages that come from the maker and not from the distribution.
var linuxPrograms = []*known{
	k(`^google-chrome-(stable|beta)$`, "google:chrome").called("Google Chrome"),
	k(`^microsoft-edge-stable$`, "microsoft:edge_chromium", "microsoft:edge").called("Microsoft Edge"),
	k(`^brave-browser$`, "brave:brave").called("Brave"),
	k(`^code$`, "microsoft:visual_studio_code").called("Visual Studio Code"),
	k(`^docker-ce$`, "docker:docker", "docker:engine", "mobyproject:moby", "moby:moby").called("Docker Engine").lives("docker-engine", byVersion),
	k(`^containerd\.io$`, "linuxfoundation:containerd", "containerd:containerd").called("containerd").lives("containerd", byVersion),
	k(`^teamviewer$`, "teamviewer:teamviewer").called("TeamViewer"),
	k(`^anydesk$`, "anydesk:anydesk").called("AnyDesk"),
	k(`^wazuh-(agent|manager)$`, "wazuh:wazuh").called("Wazuh"),
	k(`^zabbix-server-`, "zabbix:zabbix", "zabbix:zabbix_server").called("Zabbix server").lives("zabbix", byVersion),
	k(`^grafana$`, "grafana:grafana", "grafana:grafana_oss").called("Grafana").lives("grafana", byVersion),
	k(`^gitlab-[ce]e$`, "gitlab:gitlab").called("GitLab").lives("gitlab", byVersion),
	k(`^jenkins$`, "jenkins:jenkins").called("Jenkins").lives("jenkins", byVersion),
	k(`^elasticsearch$`, "elastic:elasticsearch").called("Elasticsearch").lives("elasticsearch", byVersion),
	k(`^mongodb-org-server$`, "mongodb:mongodb", "mongodb:mongodb_server").called("MongoDB").lives("mongodb", byVersion),
	k(`^pve-manager$`).called("Proxmox VE").lives("proxmox-ve", firstPart),
}

// find returns the entry for a program.
func find(l []*known, name string) *known {
	name = strings.ToLower(name)
	for _, k := range l {
		if k.name.MatchString(name) {
			return k
		}
	}
	return nil
}

var (
	javaOld = regexp.MustCompile(`update (\d+)`)
	trailRE = regexp.MustCompile(`[-+~].*$`)
)

// installed is the version to compare, from what the system shows.
func (k *known) installed(name, version string) string {
	name = strings.ToLower(name)
	if k.upTo { // Java: "Java 8 Update 471" has the version 8.0.4710.9
		if m := javaOld.FindStringSubmatch(name); m != nil {
			return major(version) + "u" + m[1]
		}
		return version
	}
	if k.version != nil {
		if m := k.version.FindStringSubmatch(name); m != nil {
			return m[1]
		}
		return ""
	}
	return version
}

// javaVersion writes 1.8.0 update471, 1.8.0_471 and 8u471 in one way.
func javaVersion(s string) string {
	if m := javaRE.FindStringSubmatch(strings.ToLower(s)); m != nil {
		u := m[2] + m[3]
		if u == "" {
			return m[1]
		}
		return fmt.Sprintf("%su%s", m[1], u)
	}
	return s
}

var (
	nameNoiseRE = regexp.MustCompile(`(?i)\b(x64|x86|amd64|arm64|64-?bit|32-?bit|en-us|en|de|version|release|stable|edition)\b`)
	langRE      = regexp.MustCompile(` - [a-z]{2}-[a-z]{2,4}$`)
	archRE      = regexp.MustCompile(`(?i)\b(x64|x86|64-?bit|32-?bit|release)\b`)
	nameVerRE   = regexp.MustCompile(`\b[vr]?\d+(?:\.\d+)+\w*\b`)
)

// plainTitle is the name without the version and the language.
func plainTitle(s string) string {
	t := strings.TrimSuffix(nameVerRE.ReplaceAllString(bracketRE.ReplaceAllString(langRE.ReplaceAllString(s, ""), " "), " "), " ")
	t = strings.Join(strings.Fields(archRE.ReplaceAllString(t, " ")), " ")
	return cmp.Or(strings.TrimRight(t, " -"), s)
}

// guesses are the names that a program could have in the lists.
func guesses(name, publisher string) (keys []string, maker string) {
	n := nameVerRE.ReplaceAllString(bracketRE.ReplaceAllString(name, " "), " ")
	key := strings.Trim(Key(nameNoiseRE.ReplaceAllString(n, " ")), "_-")
	maker = Key(publisher)
	if len(key) < 3 || strings.Trim(key, "0123456789_.") == "" {
		return nil, maker
	}
	keys = []string{key}
	if s := short(maker, key); s != key && len(s) >= 3 {
		keys = append(keys, s)
	}
	return keys, maker
}

// fits reports whether the maker in a rule can be the publisher of the program.
func fits(vendor, product, maker string) bool {
	if vendor == "" {
		return false
	}
	first, _, _ := strings.Cut(maker, "_")
	return vendor == product && len(product) >= 4 || len(first) >= 3 && (strings.HasPrefix(vendor, first) || strings.HasPrefix(maker, vendor) && len(vendor) >= 3)
}
