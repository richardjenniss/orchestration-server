package server

import (
	"errors"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func fileServer(t *testing.T) (*Server, string) {
	s, _ := testServer(t)
	dir := filepath.Join(s.cfg.StorageDir, "s00000001")
	os.MkdirAll(dir, 0o755)
	s.store.Update(func(st *State) error {
		st.Storages = []*Storage{{ID: "s00000001", Name: "x", Kind: "usb", FSUUID: "1234-ABCD"}}
		return nil
	})
	s.storage.live["s00000001"] = &StorageLive{Online: true}
	return s, dir
}

const filesURL = "/api/storages/s00000001/files"

func TestUploadListDelete(t *testing.T) {
	s, dir := fileServer(t)
	h := s.localOnly(s.api())
	if w := do(t, h, "PUT", filesURL+"?path=win/KB1.msu", "one"); w.Code != 200 {
		t.Fatal(w.Body)
	}
	// Another spelling is the same file, as on Windows.
	if w := do(t, h, "PUT", filesURL+"?path=WIN/kb1.MSU", "two"); w.Code != 409 {
		t.Errorf("an existing file was overwritten: %d", w.Code)
	}
	if w := do(t, h, "POST", "/api/storages/s00000001/upload-check", `{"path":"win/kb1.msu","size":3}`); w.Body.String() != "{\"exists\":true}\n" {
		t.Error(w.Body)
	}
	if w := do(t, h, "PUT", filesURL+"?path=WIN/kb1.MSU&replace=1", "two"); w.Code != 200 {
		t.Error(w.Body)
	}
	if b, _ := os.ReadFile(dir + "/win/KB1.msu"); string(b) != "two" {
		t.Errorf("got %q", b)
	}
	os.WriteFile(dir+"/b.iso", nil, 0o644)
	os.WriteFile(dir+"/.hidden", nil, 0o644)
	os.Mkdir(dir+"/System Volume Information", 0o755)
	os.Symlink("/etc", dir+"/etc")
	w := do(t, h, "GET", filesURL, "")
	if b := w.Body.String(); !strings.Contains(b, `"path":""`) || strings.Count(b, `"name"`) != 2 || strings.Index(b, `"win"`) > strings.Index(b, `"b.iso"`) {
		t.Error(b)
	}
	for _, p := range []string{"..", "etc", "../data", "nothing", ".hidden"} {
		if w := do(t, h, "GET", filesURL+"?path="+p, ""); w.Code == 200 {
			t.Errorf("folder %q was listed", p)
		}
		if w := do(t, h, "DELETE", filesURL+"?path="+p, ""); w.Code == 200 && p != "etc" {
			t.Errorf("%q was deleted", p)
		}
	}
	if w := do(t, h, "DELETE", filesURL+"?path=win", ""); w.Code == 200 {
		t.Error("a folder with files was deleted")
	}
	if w := do(t, h, "DELETE", filesURL+"?path=win/KB1.msu", ""); w.Code != 200 {
		t.Error(w.Body)
	}
	if s.storage.held("s00000001") {
		t.Error("the storage stays writable")
	}
}

func TestUploadBroken(t *testing.T) {
	s, dir := fileServer(t)
	r := httptest.NewRequest("PUT", "https://srv"+filesURL+"?path=a/b.iso", io.MultiReader(strings.NewReader("half"), failing{}))
	w := httptest.NewRecorder()
	s.localOnly(s.api()).ServeHTTP(w, r)
	if w.Code == 200 {
		t.Error("half a file was accepted")
	}
	if l, _ := os.ReadDir(dir + "/a"); len(l) != 0 || s.storage.held("s00000001") {
		t.Errorf("left behind: %v", l)
	}
}

type failing struct{}

func (failing) Read([]byte) (int, error) { return 0, errors.New("gone") }

func TestFilePath(t *testing.T) {
	for _, p := range []string{"a.iso", "Windows 11 (25H2)/x y.msu", "ä.iso", "console.iso", "com.iso"} {
		if err := checkFilePath(p); err != nil {
			t.Errorf("%q: %v", p, err)
		}
	}
	for _, p := range []string{"", ".", "/a", "../a", "a/../b", "a//b", ".a", "$x", "a:b", "a?", "a\\b", "a.", "a ", "nul.iso", "com1", "a\nb", "a/", strings.Repeat("x", 201)} {
		if checkFilePath(p) == nil {
			t.Errorf("%q was accepted", p)
		}
	}
}

func TestHold(t *testing.T) {
	s, _ := fileServer(t)
	st := s.store.Get().storage("s00000001")
	s.storage.hold(st)
	w, err := s.createFile(st.ID, "a", 0, false)
	if err != nil {
		t.Fatal(err)
	}
	w.Commit()
	w.Abort()
	if !s.storage.held(st.ID) {
		t.Error("an upload ended the hold of a backup")
	}
	s.storage.release(st)
	if s.storage.held(st.ID) {
		t.Error("still held")
	}
}
