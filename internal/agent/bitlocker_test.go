package agent

import (
	"slices"
	"testing"
)

func TestParseBitLocker(t *testing.T) {
	b := parseBitLocker(`Info for BITLK device /dev/sda3.
Version:      	2
GUID:         	316a9dd0-5d5d-48fb-a2e8-0a02bb08701c

Keyslots:
 0: VMK
	GUID:       	2a9089bc-1e0f-4db4-ab28-323d58789d4b
	Protection: 	VMK protected with TPM
 1: VMK
	Name: 		DiskPassword
	GUID:       	E7e48bae-ff13-4f14-8222-971d469fae0d
	Protection: 	VMK protected with recovery passphrase
 2: VMK
	GUID:       	91bb4a99-433d-4979-b9ac-75f47baf6a5e
	Protection: 	VMK protected with recovery passphrase
 3: FVEK
	Key data size:	44 [bytes]

Metadata segments:
`)
	if !slices.Equal(b.KeyIDs, []string{"e7e48bae-ff13-4f14-8222-971d469fae0d", "91bb4a99-433d-4979-b9ac-75f47baf6a5e"}) || b.ClearKey {
		t.Errorf("%+v", b)
	}
	if b := parseBitLocker("\nKeyslots:\n 0: VMK\n\tGUID: x\n\tProtection: \tVMK protected with clear key\n"); !b.ClearKey || len(b.KeyIDs) != 0 {
		t.Errorf("%+v", b)
	}
	if b := parseBitLocker(""); b.KeyIDs == nil {
		t.Error("the list must not be null in JSON")
	}
}
