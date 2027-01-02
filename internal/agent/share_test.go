package agent

import (
	"testing"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// A share that arrives during a job must not open the drive that the job reads.
func TestShareHoldsDrive(t *testing.T) {
	m := newShares(t.TempDir(), func() {})
	back, err := m.hold(t.Context(), []string{"/dev/sdb"})
	if err != nil {
		t.Fatal(err)
	}
	if !m.isPaused("/dev/sdb") || m.isPaused("/dev/sdc") {
		t.Error("only the drive of the job should wait")
	}
	all, err := m.hold(t.Context(), nil)
	if err != nil || !m.isPaused("/dev/sdc") {
		t.Error("a job without drives needs all of them")
	}
	all()
	back()
	if m.isPaused("/dev/sdb") || m.isPaused("/dev/sdc") {
		t.Error("the drives should be free again")
	}
}

func TestCheckShare(t *testing.T) {
	good := proto.Share{ID: "h00000001", What: proto.ShareFiles, Name: "films", Folder: "a/b", Allow: []string{"10.77.0.5", "10.77.0.0/24"}}
	if err := checkShare(&good); err != nil {
		t.Error(err)
	}
	for name, f := range map[string]func(*proto.Share){
		"folder outside": func(s *proto.Share) { s.Folder = "../etc" },
		"line in folder": func(s *proto.Share) { s.Folder = "a\nroot preexec = x" },
		"name":           func(s *proto.Share) { s.Name = "a]\n[b" },
		"address":        func(s *proto.Share) { s.Allow = []string{"*(rw,no_root_squash)"} },
		"password":       func(s *proto.Share) { s.Password = "a\nb" },
	} {
		s := good
		if f(&s); checkShare(&s) == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestSMBUsers(t *testing.T) {
	l := smbUsers([]byte(`{"sessions":{"1":{"username":"share-h1","remote_machine":"10.77.0.5","hostname":"ipv4:10.77.0.5:51022"}},
		"tcons":{"9":{"service":"Films","session_id":"1","machine":"10.77.0.5"},"10":{"service":"films","session_id":"1","machine":"10.77.0.5"}}}`))
	if len(l["films"]) != 1 || l["films"][0] != (proto.ShareUser{Address: "10.77.0.5", Via: "smb"}) {
		t.Errorf("%+v", l)
	}
}
