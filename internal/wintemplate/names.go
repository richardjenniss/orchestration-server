package wintemplate

import "strings"

// Accounts are saved by name: ".\anna" on the server itself, "CORP\anna" in a
// domain. Those that every Windows has are saved as their SID, because their
// names depend on the language.
var wellKnown = map[string]string{
	"S-1-1-0": "Everyone", "S-1-3-0": "the owner", "S-1-5-2": "Network", "S-1-5-4": "People at the computer", "S-1-5-6": "Services", "S-1-5-7": "Anonymous", "S-1-5-9": "Domain controllers",
	"S-1-5-11": "Everybody who is signed in", "S-1-5-13": "Terminal server users", "S-1-5-18": "System", "S-1-5-19": "Local service", "S-1-5-20": "Network service",
	"S-1-5-32-544": "Administrators", "S-1-5-32-545": "Users", "S-1-5-32-546": "Guests", "S-1-5-32-547": "Power users", "S-1-5-32-548": "Account operators", "S-1-5-32-549": "Server operators",
	"S-1-5-32-550": "Print operators", "S-1-5-32-551": "Backup operators", "S-1-5-32-552": "Replicators", "S-1-5-32-555": "Remote desktop users", "S-1-5-32-556": "Network configuration operators",
	"S-1-5-32-558": "Performance monitor users", "S-1-5-32-559": "Performance log users", "S-1-5-32-568": "IIS users", "S-1-5-32-573": "Event log readers", "S-1-5-32-578": "Hyper-V administrators", "S-1-5-32-580": "Remote management users",
}

func who(a string) string {
	if n := wellKnown[a]; n != "" {
		return n
	}
	return strings.TrimPrefix(a, `.\`)
}

func whoAll(l []string) string {
	out := make([]string, len(l))
	for i, a := range l {
		out[i] = who(a)
	}
	return strings.Join(sorted(out), ", ")
}
