// Package winagent is the agent inside Windows. It keeps a connection to the
// orchestration server, reports how the PC is doing, and installs software and
// updates, runs commands and restarts the PC when the server says so.
package winagent

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// Version is set at build time.
var Version = "dev"

// The server adds the configuration to the end of the program it hands out:
// the JSON, its length in four bytes, and this mark.
const trailerMark = "ORCH-AGENT-CONFIG"

// AppendConfig makes the program that sets itself up for one server.
func AppendConfig(program []byte, c proto.WinAgentConfig) ([]byte, error) {
	b, err := json.Marshal(c)
	if err != nil {
		return nil, err
	}
	out := append(bytes.Clone(program), b...)
	out = binary.LittleEndian.AppendUint32(out, uint32(len(b)))
	return append(out, trailerMark...), nil
}

// splitConfig is the reverse. The configuration is nil when there is none.
func splitConfig(file []byte) (program []byte, c *proto.WinAgentConfig, err error) {
	rest, ok := bytes.CutSuffix(file, []byte(trailerMark))
	if !ok {
		return file, nil, nil
	}
	if len(rest) < 4 {
		return nil, nil, errors.New("the program is damaged")
	}
	n := int(binary.LittleEndian.Uint32(rest[len(rest)-4:]))
	rest = rest[:len(rest)-4]
	if n > len(rest) {
		return nil, nil, errors.New("the program is damaged")
	}
	c = &proto.WinAgentConfig{}
	if err := json.Unmarshal(rest[len(rest)-n:], c); err != nil {
		return nil, nil, fmt.Errorf("the program is damaged: %w", err)
	}
	return rest[:len(rest)-n], c, nil
}

func checkConfig(c *proto.WinAgentConfig) error {
	if b, err := hex.DecodeString(c.Fingerprint); err != nil || len(b) != sha256.Size || c.Server == "" {
		return errors.New("the configuration names no server")
	}
	return nil
}

func readConfig(path string) (*proto.WinAgentConfig, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	c := &proto.WinAgentConfig{}
	if err := json.Unmarshal(bytes.TrimPrefix(b, []byte("\ufeff")), c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return c, checkConfig(c)
}

// writeJSON replaces a file in one step, because a PC can lose power any time.
func writeJSON(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	tmp := path + ".new"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func hashFile(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return Hash(b)
}

// Hash identifies a version of the program.
func Hash(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func configPath(dir string) string { return filepath.Join(dir, "config.json") }

// smbiosUUID finds the machine's UUID in the firmware's SMBIOS table, in the
// form that iPXE and Linux show it.
func smbiosUUID(t []byte) string {
	for len(t) >= 4 {
		kind, n := t[0], int(t[1])
		if n < 4 || n > len(t) {
			return ""
		}
		if kind == 1 && n >= 0x18 {
			u := bytes.Clone(t[8:24])
			for _, r := range [][2]int{{0, 3}, {1, 2}, {4, 5}, {6, 7}} {
				u[r[0]], u[r[1]] = u[r[1]], u[r[0]]
			}
			h := hex.EncodeToString(u)
			return strings.Join([]string{h[:8], h[8:12], h[12:16], h[16:20], h[20:]}, "-")
		}
		end := bytes.Index(t[n:], []byte{0, 0}) // the strings of this entry
		if end < 0 {
			return ""
		}
		t = t[n+end+2:]
	}
	return ""
}
