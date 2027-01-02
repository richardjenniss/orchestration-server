package wintemplate

import (
	_ "embed"
	"strings"
)

//go:embed data/read.ps1
var readScript string

// ReadScript reads the settings of a server. orch is the address of the
// orchestration server, which shows what the server's main adapter is.
func ReadScript(orch string) string {
	return "$Server = '" + strings.ReplaceAll(orch, "'", "''") + "'\n" + readScript
}
