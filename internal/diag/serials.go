package diag

import (
	"regexp"
	"strings"
)

// NoSerial takes the place of a serial number.
const NoSerial = "(serial)"

var serialREs = []struct {
	re *regexp.Regexp
	to string
}{
	{regexp.MustCompile(`(?i)(\bserial ?(?:number|no\.?|num)?["']?\s*[:=]\s*)["']?[^\s,;"']*\d[^\s,;"']*["']?`), "${1}" + NoSerial},
	{regexp.MustCompile(`(?i)(\bUSB(?:STOR)?\\[^\\\s]+\\)[^\s\\,;)'"]+`), "${1}" + NoSerial}, // how Windows names a device
	{regexp.MustCompile(`(?i)\b(wwn-0x|eui\.|naa\.|nvme\.)[0-9a-f-]{12,}`), "${1}" + NoSerial},
	{regexp.MustCompile(`(/dev/disk/by-id/|\b)((?:ata|usb|scsi-S[A-Za-z]+|nvme)-[^\s/]*_)[A-Za-z0-9.:-]{5,}`), "${1}${2}" + NoSerial},
}

// HideSerials takes out the given serial numbers, and what looks like one.
func HideSerials(t string, serials []string) string {
	for _, x := range serials {
		if len(x) < 5 || !strings.ContainsAny(x, "0123456789") {
			continue // "None", "To be filled by O.E.M."
		}
		for _, y := range []string{x, strings.ReplaceAll(x, " ", "_"), strings.ToUpper(x), strings.ToLower(x)} {
			t = strings.ReplaceAll(t, y, NoSerial)
		}
	}
	for _, x := range serialREs {
		t = x.re.ReplaceAllString(t, x.to)
	}
	return t
}
