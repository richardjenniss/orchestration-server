package server

import (
	"strings"
	"testing"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

const (
	testKey   = "235818-357951-253979-013365-241120-245575-342914-591910"
	testKeyID = "64311dea-4587-4029-924a-ba299647998e"
)

func TestParseRecoveryKey(t *testing.T) {
	for _, s := range []string{testKey, strings.ReplaceAll(testKey, "-", ""), " " + strings.ReplaceAll(testKey, "-", " - ") + "\n"} {
		if k, err := parseRecoveryKey(s); err != nil || k != testKey {
			t.Errorf("%q: %q %v", s, k, err)
		}
	}
	for _, s := range []string{"", testKey[:54], testKey + "1", strings.Replace(testKey, "235818", "235819", 1), strings.Replace(testKey, "235818", "999999", 1), strings.Replace(testKey, "2", "x", 1)} {
		if _, err := parseRecoveryKey(s); err == nil {
			t.Errorf("%q was accepted", s)
		}
	}
}

func withKey(st *State) *Client {
	h := hello(uuidA, proto.ModeHypervisor, macA)
	h.Inventory.Disks[0].Partitions = []proto.Partition{{Name: "sda3", BitLocker: &proto.BitLocker{KeyIDs: []string{testKeyID}}}}
	r, err := register(st, h, "", "", time.Now())
	if err != nil {
		panic(err)
	}
	st.BitLocker = []*BitLockerKey{{KeyIDs: []string{testKeyID}, Key: testKey, Client: r.id, Drive: "X"}}
	return st.client(r.id)
}

func TestBitLockerKeysStayPrivate(t *testing.T) {
	a, _ := testServer(t)
	b, _ := testServer(t)
	la, lb := a.localOnly(a.api()), b.localOnly(b.api())
	if err := a.store.Update(func(st *State) error { withKey(st); return nil }); err != nil {
		t.Fatal(err)
	}
	has := func(body string) bool { return strings.Contains(body, testKey) }
	if v := do(t, la, "GET", "/api/state", "").Body.String(); has(v) || !strings.Contains(v, testKeyID) {
		t.Error("the state must name the key ID, but not the key")
	}
	if v := do(t, la, "POST", "/api/bitlocker/"+testKeyID+"/show", "{}").Body.String(); !has(v) {
		t.Error("the key can't be shown")
	}
	plain := do(t, la, "GET", "/api/backup", "").Body.String()
	if has(plain) {
		t.Error("a backup without a password contains the key")
	}
	if w := do(t, la, "POST", "/api/backup", `{"password":"short"}`); w.Code != 400 {
		t.Errorf("short password: %d", w.Code)
	}
	sealed := do(t, la, "POST", "/api/backup", `{"password":"long enough"}`).Body.String()
	if has(sealed) || strings.Contains(sealed, uuidA) {
		t.Error("the protected backup is readable")
	}
	if w := do(t, lb, "POST", "/api/restore", sealed); w.Code != 403 {
		t.Errorf("without its password: %d", w.Code)
	}
	if w := do(t, lb, "POST", "/api/restore", `{"password":"wrong one","backup":`+sealed+`}`); w.Code != 403 {
		t.Errorf("wrong password: %d", w.Code)
	}
	if w := do(t, lb, "POST", "/api/restore", `{"password":"long enough","backup":`+sealed+`}`); w.Code != 200 {
		t.Fatal(w.Body)
	}
	if k := b.store.Get().BitLocker; len(k) != 1 || k[0].Key != testKey {
		t.Fatalf("restored keys: %+v", k)
	}
	if w := do(t, lb, "POST", "/api/restore", plain); w.Code != 200 {
		t.Fatal(w.Body)
	}
	if len(b.store.Get().BitLocker) != 1 {
		t.Error("restoring a backup without keys lost the saved ones")
	}
}

func TestBitLockerKeyFollowsDrive(t *testing.T) {
	st := newState()
	c := withKey(st)
	drive := c.Inventory.Disks[0]
	if k := st.bitLockerKey(drive.Partitions[0]); k == nil || k.Key != testKey {
		t.Fatal("the key is not found")
	}
	h := hello("", proto.ModeHypervisor, macB)
	h.Inventory.Disks = []proto.Disk{drive}
	other := st.client(reg(t, st, h, "").id)
	c.Inventory.Disks = nil
	if v := st.bitLockerKeys(other); len(v) != 1 || !v[0].Here {
		t.Errorf("the new client lacks the key: %+v", v)
	}
	st.dropBitLockerKeys(c.ID)
	if len(st.BitLocker) != 1 {
		t.Error("deleting the old client lost the key of a drive that moved")
	}
	st.dropBitLockerKeys(other.ID)
	if len(st.BitLocker) != 0 {
		t.Error("the key outlived its client")
	}
}
