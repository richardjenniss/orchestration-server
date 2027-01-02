package trace

import (
	"context"
	"strings"
	"testing"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

func TestCommand(t *testing.T) {
	var got []proto.TaskCommand
	ctx := Hide(Step(With(t.Context(), func(c proto.TaskCommand) { got = append(got, c) }), "Look"), "hunter2")
	out, err := Command(ctx, "sh", "-c", "echo it is hunter2; exit 3").CombinedOutput()
	if err == nil || !strings.Contains(string(out), "hunter2") {
		t.Fatalf("the caller gets everything: %q %v", out, err)
	}
	if len(got) != 2 || got[0].ID != got[1].ID || got[0].Done || !got[1].Done {
		t.Fatalf("%+v", got)
	}
	c := got[1]
	if c.Line != "sh -c 'echo it is "+Hidden+"; exit 3'" || c.Output != "it is "+Hidden || c.Error != "exit status 3" || c.Step != "Look" {
		t.Errorf("%+v", c)
	}
	// Without a task nothing is recorded.
	if err := Command(context.Background(), "true").Run(); err != nil || len(got) != 2 {
		t.Error(err, len(got))
	}
}

func TestProgressLines(t *testing.T) {
	var last proto.TaskCommand
	r := Begin(With(t.Context(), func(c proto.TaskCommand) { last = c }), "copy")
	r.Line("start")
	r.Line("10%\r")
	r.Line("90%\r")
	r.Line("done")
	r.End(nil)
	if last.Output != "start\ndone" {
		t.Errorf("%q", last.Output)
	}
}

func TestMask(t *testing.T) {
	for in, want := range map[string]string{
		`mount -o username=rich,password=abc,vers=3`:                  `mount -o username=rich,password=` + Hidden + `,vers=3`,
		`{"id":"x","password":"a b","n":1}`:                           `{"id":"x","password":` + Hidden + `,"n":1}`,
		"key 111111-222222-333333-444444-555555-666666-777777-888888": "key " + Hidden,
		"curl http://10.77.0.1/iso/0123456789abcdef0123/s1/a.iso":     "curl http://10.77.0.1/iso/" + Hidden + "/s1/a.iso",
		"cryptsetup open --key-file - /dev/sda3":                      "cryptsetup open --key-file - /dev/sda3",
		"rsync ftp://me:pw@host/x":                                    "rsync ftp://me:" + Hidden + "@host/x",
	} {
		if got := Mask(in, nil); got != want {
			t.Errorf("%s\n got %s", in, got)
		}
	}
	if got := Mask("a secret1 and secret12", []string{"secret1", "secret12"}); got != "a "+Hidden+" and "+Hidden {
		t.Error(got)
	}
}
