package unattend

import (
	"bytes"
	"encoding/xml"
	"strings"
)

// Commands lists what Windows Setup runs because of an answer file, and the
// scripts that come with it, for people to read.
func Commands(answer []byte) string {
	d := xml.NewDecoder(bytes.NewReader(answer))
	var b strings.Builder
	var in, file string
	var text strings.Builder
	for {
		t, err := d.Token()
		if err != nil {
			break
		}
		switch t := t.(type) {
		case xml.StartElement:
			in, file = t.Name.Local, ""
			text.Reset()
			for _, a := range t.Attr {
				if in == "File" && a.Name.Local == "path" {
					file = a.Value
				}
			}
		case xml.CharData:
			text.Write(t)
		case xml.EndElement:
			s := strings.TrimSpace(text.String())
			if t.Name.Local == in && s != "" {
				switch in {
				case "Path", "CommandLine":
					b.WriteString(s + "\n")
				case "File":
					b.WriteString("\n----- " + file + " -----\n" + s + "\n")
				}
			}
			in = ""
		}
	}
	return strings.TrimSpace(b.String())
}
