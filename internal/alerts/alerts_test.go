package alerts

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"
)

func serve(t *testing.T, f http.HandlerFunc) string {
	ts := httptest.NewServer(f)
	t.Cleanup(ts.Close)
	return ts.URL
}

func TestHooks(t *testing.T) {
	var body, sign string
	code, answer := 202, ""
	at := serve(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body, sign = string(b), r.Header.Get(SignatureHeader)
		w.WriteHeader(code)
		io.WriteString(w, answer)
	})
	c, ctx := NewClient(nil), context.Background()
	if err := Send(ctx, c, ToTeams(at+"/secret", "T", `a "b"`)); err != nil || !strings.Contains(body, `"text":"a \"b\""`) || !strings.Contains(body, "AdaptiveCard") {
		t.Error(err, body)
	}
	code, answer = 200, "Webhook message delivery failed with error: Microsoft Teams endpoint returned HTTP error 429"
	if err := Send(ctx, c, ToTeams(at, "T", "x")); err == nil || !strings.Contains(err.Error(), "429") {
		t.Error(err)
	}
	answer = ""
	if err := Send(ctx, c, ToWebhook(at, "k", Event{Event: "problem", Text: "x"})); err != nil || !strings.Contains(body, `"text":"x","content":"x"`) || !strings.HasPrefix(sign, "sha256=") || len(sign) != 71 {
		t.Error(err, body, sign)
	}
	code = 302 // isn't followed
	if Send(ctx, c, ToWebhook(at, "", Event{})) == nil {
		t.Error("a redirect counts as delivered")
	}
	err := Send(ctx, c, ToWebhook("http://127.0.0.1:1/very-secret", "", Event{}))
	if err == nil || strings.Contains(err.Error(), "secret") {
		t.Error("the error shows the address: ", err)
	}
}

func TestTelegram(t *testing.T) {
	old := TelegramURL
	t.Cleanup(func() { TelegramURL = old })
	var calls []string
	TelegramURL = serve(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		calls = append(calls, r.URL.Path+" "+string(b))
		switch r.URL.Path {
		case "/botT/getMe":
			io.WriteString(w, `{"ok":true,"result":{"username":"orch_bot"}}`)
		case "/botT/getUpdates":
			io.WriteString(w, `{"ok":true,"result":[{"update_id":7,"message":{"date":1798800000,"chat":{"id":-5,"title":"Office"},"text":"status"}},
				{"update_id":8,"callback_query":{"id":"q","data":"take:a1","message":{"date":1,"chat":{"id":99,"first_name":"Ann","last_name":"B"}}}},{"update_id":9}]}`)
		case "/botT/answerCallbackQuery":
			io.WriteString(w, `{"ok":true,"result":true}`)
		case "/botT/sendMessage":
			w.WriteHeader(403)
			io.WriteString(w, `{"ok":false,"description":"Forbidden: bot was blocked by the user"}`)
		default:
			w.WriteHeader(401)
			io.WriteString(w, `{"ok":false,"description":"Unauthorized"}`)
		}
	})
	c, ctx := NewClient(nil), context.Background()
	if n, err := TelegramName(ctx, c, "T"); n != "orch_bot" || err != nil {
		t.Error(n, err)
	}
	if _, err := TelegramName(ctx, c, "wrong"); err == nil || !strings.Contains(err.Error(), "token") {
		t.Error(err)
	}
	l, next, err := TelegramAnswers(ctx, c, "T", 3)
	if err != nil || next != 10 || len(l) != 2 || l[0].From != "-5" || l[0].Name != "Office" || l[0].Text != "status" || l[1].Button != "take:a1" || l[1].Name != "Ann B" {
		t.Errorf("%+v %d %v", l, next, err)
	}
	if err := Send(ctx, c, ToTelegram("T", "99", "hi", "take:a1")); err == nil || !strings.Contains(err.Error(), "blocked") || !strings.Contains(calls[len(calls)-1], `"callback_data":"take:a1"`) {
		t.Error(err, calls)
	}
}

func TestTwilio(t *testing.T) {
	old := TwilioURL
	t.Cleanup(func() { TwilioURL = old })
	now := time.Now()
	TwilioURL = serve(t, func(w http.ResponseWriter, r *http.Request) {
		if u, p, _ := r.BasicAuth(); u != "AC1" || p != "tok" || r.URL.Path != "/2010-04-01/Accounts/AC1/Messages.json" {
			w.WriteHeader(401)
			io.WriteString(w, `{"message":"Authenticate"}`)
			return
		}
		if r.Method == "POST" {
			if r.FormValue("To") != "+16045550123" || r.FormValue("From") != "+1778" || r.FormValue("Body") != "a & b" {
				t.Error(r.Form)
			}
			w.WriteHeader(201)
			return
		}
		m := func(sid, dir, body string, at time.Time) string {
			return `{"sid":"` + sid + `","direction":"` + dir + `","from":"+16045550123","body":"` + body + `","date_sent":"` + at.UTC().Format(time.RFC1123Z) + `"}`
		}
		io.WriteString(w, `{"messages":[`+strings.Join([]string{m("3", "inbound", "status", now), m("2", "inbound", "1", now), m("1", "outbound-api", "x", now), m("0", "inbound", "old", now.Add(-time.Hour))}, ",")+`]}`)
	})
	c, ctx, a := NewClient(nil), context.Background(), TwilioAccount{"AC1", "tok", "+1778"}
	if err := Send(ctx, c, a.Text("+16045550123", "a & b")); err != nil {
		t.Error(err)
	}
	seen := map[string]bool{}
	l, err := a.Answers(ctx, c, now.Add(-time.Minute), seen)
	if err != nil || len(l) != 2 || l[0].Text != "1" || l[1].Text != "status" {
		t.Error(l, err)
	}
	if l, _ = a.Answers(ctx, c, now.Add(-time.Minute), seen); len(l) != 0 {
		t.Error("read twice: ", l)
	}
	a.Token = "bad"
	if err := Send(ctx, c, a.Text("+1", "x")); err == nil || !strings.Contains(err.Error(), "Authenticate") {
		t.Error(err)
	}
}

// fakeMM plays ModemManager.
type fakeMM struct {
	info  string
	sms   map[string]string
	ran   []string
	sent  string
	broke bool
}

const mmPath = "/org/freedesktop/ModemManager1/"

func (f *fakeMM) run(name string, args ...string) (string, error) {
	line := strings.Join(args, " ")
	f.ran = append(f.ran, line)
	switch {
	case line == "-L -J":
		return `{"modem-list":["` + mmPath + `Modem/0"]}`, nil
	case line == "-m "+mmPath+"Modem/0 -J":
		return f.info, nil
	case strings.Contains(line, "--messaging-list-sms"):
		l := []string{}
		for p := range f.sms {
			l = append(l, `"`+mmPath+"SMS/"+p+`"`)
		}
		slices.Sort(l)
		return `{"modem.messaging.sms":[` + strings.Join(l, ",") + `]}`, nil
	case strings.HasPrefix(line, "-s ") && strings.HasSuffix(line, "-J"):
		return f.sms[strings.TrimPrefix(args[1], mmPath+"SMS/")], nil
	case strings.Contains(line, "--messaging-delete-sms="):
		delete(f.sms, line[strings.LastIndex(line, "/")+1:])
	case strings.Contains(line, "--messaging-create-sms=number="):
		b, _ := os.ReadFile(line[strings.Index(line, "-with-text=")+11:])
		f.sent = string(b)
		return "Successfully created new SMS: " + mmPath + "SMS/9\n", nil
	case strings.Contains(line, "--send") && f.broke:
		return "", errors.New("mmcli -s x: exit status 1: error: couldn't send the SMS: 'GDBus.Error:org.freedesktop.ModemManager1.Error.Core.Failed: no service'")
	}
	return "", nil
}

func mmInfo(state, more string) string {
	return `{"modem":{"3gpp":{"operator-name":"TELUS","registration-state":"home"},"generic":{"state":"` + state + `","manufacturer":"Quectel","model":"EG25-G","own-numbers":[],"access-technologies":["lte"],"signal-quality":{"recent":"yes","value":"71"},"sim":"` + mmPath + `SIM/0","supported-modes":["allowed: 4g; preferred: none","allowed: 3g, 4g; preferred: 4g"],` + more + `}}}`
}

func TestModem(t *testing.T) {
	f := &fakeMM{sms: map[string]string{}}
	m := &Modem{Run: f.run}
	ran := func(s string) bool {
		return slices.ContainsFunc(f.ran, func(l string) bool { return strings.Contains(l, s) })
	}
	if m.Send("+1", "x") == nil {
		t.Error("sent before the modem was ready")
	}
	f.info = mmInfo("locked", `"unlock-required":"sim-pin","unlock-retries":["sim-pin (2)","sim-puk (10)"]`)
	if st := m.Check("1234"); st.Ready || ran("--pin") || !strings.Contains(st.Problem, "wrong before") {
		t.Error("a PIN was tried although one was wrong: ", st)
	}
	f.info = strings.Replace(f.info, `"sim-pin (2)",`, "", 1)
	if st := m.Check("1234"); ran("--pin") || !strings.Contains(st.Problem, "how often") {
		t.Error("a PIN was tried although the number of tries is not known: ", st)
	}
	f.info = strings.Replace(f.info, `"sim-puk`, `"sim-pin (3)","sim-puk`, 1)
	if m.Check("1234"); !ran("SIM/0 --pin=1234") {
		t.Error("no PIN", f.ran)
	}
	f.info = mmInfo("registered", `"current-modes":"allowed: 3g, 4g; preferred: 4g"`)
	st := m.Check("")
	if !st.Ready || st.Operator != "TELUS" || st.Signal != 71 || st.Tech != "LTE" || st.Model != "Quectel EG25-G" || !ran("--set-allowed-modes=4g") {
		t.Errorf("%+v %v", st, f.ran)
	}
	if err := m.Send("+16045550123", "it's \"bad\", really"); err != nil || f.sent != "it's \"bad\", really" {
		t.Error(err, f.sent)
	}
	f.broke = true
	if err := m.Send("+16045550123", "x"); err == nil || !strings.HasSuffix(err.Error(), "no service") || strings.Contains(err.Error(), "mmcli") {
		t.Error(err)
	}
	f.sms["1"] = `{"sms":{"content":{"number":"+16045550123","text":"Status"},"properties":{"state":"received","timestamp":"2027-01-02T10:00:00-08"}}}`
	f.sms["2"] = `{"sms":{"content":{"number":"+1","text":"--"},"properties":{"state":"receiving"}}}`
	l, err := m.Answers()
	if err != nil || len(l) != 1 || l[0].Text != "Status" || l[0].At.UTC().Hour() != 18 || len(f.sms) != 1 {
		t.Error(l, err, f.sms)
	}
}

// TestRealModem needs ModemManager and a modem. ORCH_MODEM is the number to
// write to. It waits for an answer.
func TestRealModem(t *testing.T) {
	to := os.Getenv("ORCH_MODEM")
	if to == "" {
		t.Skip("no modem")
	}
	m := &Modem{Run: func(name string, args ...string) (string, error) {
		b, err := exec.Command(name, args...).CombinedOutput()
		if err != nil {
			err = fmt.Errorf("%s %v: %w: %s", name, args, err, b)
			t.Log(err)
		}
		return string(b), err
	}}
	pin := os.Getenv("ORCH_MODEM_PIN")
	st, last := ModemStatus{}, ModemStatus{}
	for range 60 {
		if st = m.Check(pin); st != last {
			t.Logf("%+v", st)
			last = st
		}
		if st.Ready {
			break
		}
		time.Sleep(2 * time.Second)
	}
	if err := m.Send(to, `Test, with "quotes", a comma and it's.`); err != nil {
		t.Fatal(err)
	}
	for range 30 {
		if l, err := m.Answers(); len(l) > 0 {
			t.Logf("%+v %v", l, err)
			return
		}
		time.Sleep(time.Second)
	}
	t.Error("no answer came")
}
