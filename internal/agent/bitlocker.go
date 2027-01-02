package agent

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
	"github.com/richardjenniss/orchestration-server/internal/trace"
)

// readBitLocker reads which keys open a BitLocker partition. This part of it
// is not encrypted.
func readBitLocker(dev string) *proto.BitLocker {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out, _ := trace.Command(ctx, "cryptsetup", "bitlkDump", dev).Output()
	return parseBitLocker(string(out))
}

func parseBitLocker(s string) *proto.BitLocker {
	b := &proto.BitLocker{KeyIDs: []string{}}
	_, slots, _ := strings.Cut(s, "\nKeyslots:")
	id := ""
	for _, l := range strings.Split(slots, "\n") {
		k, v, _ := strings.Cut(strings.TrimSpace(l), ":")
		v = strings.TrimSpace(v)
		switch {
		case k == "GUID":
			id = strings.ToLower(v)
		case k == "Protection" && strings.HasSuffix(v, "with recovery passphrase"):
			b.KeyIDs = append(b.KeyIDs, id)
		case k == "Protection" && strings.HasSuffix(v, "with clear key"):
			b.ClearKey = true
		}
	}
	return b
}

// testBitLocker tries a recovery key. It only reads from the drive, so it also
// works while the VM runs. The key goes in as a file, never as an argument that
// other programs could see.
func testBitLocker(ctx context.Context, dev, key string) error {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	cmd := trace.Command(ctx, "cryptsetup", "open", "--type", "bitlk", "--test-passphrase", "--readonly", "--key-file", "-", dev)
	cmd.Stdin = strings.NewReader(key)
	out, err := cmd.CombinedOutput()
	if err == nil {
		return nil
	}
	// For a well-formed key that is wrong, cryptsetup ends with 1 and says nothing.
	msg := strings.TrimSpace(string(out))
	var x *exec.ExitError
	if errors.As(err, &x) && (x.ExitCode() == 2 || x.ExitCode() == 1 && msg == "") {
		return errors.New("this recovery key does not open the drive")
	}
	if msg == "" {
		msg = err.Error()
	}
	return fmt.Errorf("the key could not be tested: %s", msg)
}
