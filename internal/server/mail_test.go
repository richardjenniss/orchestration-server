package server

import (
	"bufio"
	"context"
	"io"
	"mime/quotedprintable"
	"net"
	"strings"
	"testing"
	"time"
)

// fakeSMTP accepts messages and hands them to the channel.
func fakeSMTP(t *testing.T) (port int, got chan string) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	got = make(chan string, 20)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				r, say := bufio.NewReader(c), func(s string) { io.WriteString(c, s+"\r\n") }
				say("220 hi")
				var all strings.Builder
				data := false
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					all.WriteString(line)
					switch up := strings.ToUpper(line); {
					case data && line == ".\r\n":
						data = false
						say("250 ok")
						got <- all.String()
					case data:
					case strings.HasPrefix(up, "EHLO"):
						say("250-hi\r\n250 AUTH LOGIN PLAIN")
					case strings.HasPrefix(up, "AUTH"):
						say("235 ok")
					case strings.HasPrefix(up, "RCPT") && strings.Contains(line, "nobody"):
						say("550 who")
					case strings.HasPrefix(up, "DATA"):
						data = true
						say("354 go")
					default:
						say("250 ok")
					}
				}
			}()
		}
	}()
	return l.Addr().(*net.TCPAddr).Port, got
}

func TestAlerts(t *testing.T) {
	s, _ := testServer(t)
	port, got := fakeSMTP(t)
	m := &MailSettings{Server: "127.0.0.1", Port: port, Security: MailPlain, User: "u", Password: "secret", From: "a@b.example", To: []string{"c@d.example"}, Events: []string{AlertBackup, "nonsense"}, StorageLimit: 90}
	if err := m.validate(); err != nil || len(m.Events) != 1 {
		t.Fatal(err, m.Events)
	}
	s.alert(AlertBackup, "", 0, "before", "x") // no email yet
	s.store.Update(func(st *State) error { st.Mail, st.TimeZone = m, "Europe/Berlin"; return nil })
	s.alert(AlertBackup, "k", 0, "Backup of \"Büro\" failed\r\nBcc: x@y", "Line\n.\nEnd ä")
	s.alert(AlertBackup, "k", 0, "again", "x")
	s.alert(AlertVirus, "k", 0, "not wanted", "x")
	select {
	case msg := <-got:
		head, body, _ := strings.Cut(msg, "\r\n\r\n")
		if strings.Contains(head, "\nBcc:") || !strings.Contains(head, "Subject: =?utf-8?q?") || !strings.Contains(head, "RCPT TO:<c@d.example>") {
			t.Error(head)
		}
		b, _ := io.ReadAll(quotedprintable.NewReader(strings.NewReader(body)))
		if !strings.Contains(string(b), "End ä") || !strings.Contains(string(b), "https://10.77.0.1") {
			t.Errorf("%s", b)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no email")
	}
	s.alertOver(AlertBackup, "k")
	s.alert(AlertBackup, "k", 0, "third", "x")
	if msg := <-got; !strings.Contains(msg, "Subject: third") {
		t.Error(msg)
	}
	select {
	case msg := <-got:
		t.Error("too many emails", msg)
	case <-time.After(100 * time.Millisecond):
	}
	m.To = []string{"nobody@d.example"}
	if err := sendMail(context.Background(), m, []byte("x")); err == nil || !strings.Contains(err.Error(), "nobody@d.example") {
		t.Error(err)
	}
	if v := m.view(); v.Password != "" || !v.HasPassword || m.Password == "" {
		t.Error("the password is shown")
	}
}

func TestMailSettings(t *testing.T) {
	for _, bad := range []func(*MailSettings){
		func(m *MailSettings) { m.Server = "a b" }, func(m *MailSettings) { m.From = "A <a@b.c>" }, func(m *MailSettings) { m.To = nil },
		func(m *MailSettings) { m.To = []string{"a@b.c\r\nX: y"} }, func(m *MailSettings) { m.Port = 0 }, func(m *MailSettings) { m.Security = "" }, func(m *MailSettings) { m.StorageLimit = 0 },
	} {
		m := MailSettings{Server: "mail.example", Port: 25, Security: MailPlain, From: "a@b.c", To: []string{"d@e.f"}, StorageLimit: 90}
		if err := m.validate(); err != nil {
			t.Fatal(err)
		}
		bad(&m)
		if m.validate() == nil {
			t.Errorf("accepted: %+v", m)
		}
	}
}
