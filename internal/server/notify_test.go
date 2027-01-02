package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/alerts"
)

const testBot = "123456:ABCDEFGHIJKLMNOPQRSTUVWX"

func notifyState1() *State {
	n := defaultNotify
	n.Telegram = TelegramSettings{On: true, Token: testBot}
	n.Twilio = TwilioSettings{On: true, SID: "AC" + strings.Repeat("0", 32), Token: "t", From: "+17785550100"}
	n.Teams = HookSettings{On: true, Hook: "https://teams.example/x"}
	n.People = []*Person{{Name: "Ann", Phone: "604 555-0101"}, {Name: "Bob Müller", Phone: "+49 170 1234567", Chat: "99"}}
	n.Rules = map[string]AlertRule{AlertDrive: {Urgent: true, Ways: []string{"text", "teams"}}, AlertStorage: {Ways: []string{"text", "nonsense"}}, "nonsense": {Urgent: true}}
	return &State{Notify: &n}
}

// tell lists what waits or went: way, person and what.
func (a *Alarm) list(n NotifySettings, state string) string {
	var l []string
	for _, t := range a.Told {
		if t.State == state {
			who := ""
			if p := n.person(t.Person); p != nil {
				who = p.Name[:3]
			}
			l = append(l, t.Way+" "+who+" "+t.What)
		}
	}
	return strings.Join(l, ", ")
}

func TestNotifySettings(t *testing.T) {
	st := notifyState1()
	n := st.Notify
	if err := n.validate(); err != nil {
		t.Fatal(err)
	}
	if n.People[0].Phone != "+16045550101" || n.People[1].Phone != "+491701234567" || n.People[0].ID == "" || len(n.Rules) != 2 || len(n.Rules[AlertStorage].Ways) != 1 {
		t.Errorf("%+v %+v", n.People[0], n.Rules)
	}
	for i, bad := range []func(*NotifySettings){
		func(n *NotifySettings) { n.Telegram.Token = "x" }, func(n *NotifySettings) { n.Teams.Hook = "http://teams.example" }, func(n *NotifySettings) { n.Twilio.SID = "../x" },
		func(n *NotifySettings) { n.Quiet.From = "24:00" }, func(n *NotifySettings) { n.People = []*Person{{Name: "x"}} }, func(n *NotifySettings) { n.People = []*Person{{Name: "x", Phone: "911"}} },
		func(n *NotifySettings) { n.Modem.SIMPIN = "1 --x" }, func(n *NotifySettings) { n.Escalate = -1 }, func(n *NotifySettings) { n.Guard.Minutes = 1 },
	} {
		x := *n
		if bad(&x); x.validate() == nil {
			t.Error("accepted", i)
		}
	}
	x := NotifySettings{Telegram: TelegramSettings{On: true}, Webhook: HookSettings{On: true, Hook: "https://new"}, Twilio: TwilioSettings{On: true, SID: "other"}}
	n.Webhook = HookSettings{On: true, Hook: "https://old", Secret: "s"}
	if x.keep(n); x.Telegram.Token != testBot || x.Webhook.Secret != "" || x.Twilio.Token != "" {
		t.Errorf("%+v", x)
	}
}

func TestQuietHours(t *testing.T) {
	z, _ := time.LoadLocation("America/Vancouver")
	at := func(s string) time.Time { x, _ := time.ParseInLocation("2006-01-02 15:04", s, z); return x }
	night := QuietHours{On: true, From: "22:00", To: "07:00"}
	for now, want := range map[string]string{"2027-01-31 23:10": "2027-02-01 07:00", "2027-01-02 03:00": "2027-01-02 07:00", "2027-01-02 07:00": "2027-01-02 07:00", "2027-01-02 21:59": "2027-01-02 21:59", "2027-03-13 23:00": "2027-03-14 07:00"} {
		if got := night.until(at(now)); !got.Equal(at(want)) {
			t.Error(now, got)
		}
	}
	day := QuietHours{On: true, From: "12:00", To: "13:00"}
	if got := day.until(at("2027-01-02 12:30")); !got.Equal(at("2027-01-02 13:00")) {
		t.Error(got)
	}
}

func TestAlarmEscalates(t *testing.T) {
	st := notifyState1()
	st.Notify.validate()
	n, t0 := *st.Notify, time.Date(2027, 1, 2, 23, 0, 0, 0, time.UTC)
	for i := range 3 { // one power cut, one message
		st.raise(AlertDrive, "", 101+i, "pc: a drive has a problem", t0, t0.Add(time.Duration(i)*time.Second))
	}
	if st.raise(AlertVirus, "", 0, "x", t0, t0) != errNothingDue || len(st.Alarms) != 1 {
		t.Fatal("alarms: ", len(st.Alarms))
	}
	a := st.Alarms[0]
	if st.due(t0.Add(20*time.Second)) || a.Sent {
		t.Error("too early")
	}
	now := t0.Add(31 * time.Second)
	if st.due(now); a.list(n, tellWaiting) != "teams  problem, text Ann problem" {
		t.Error(a.list(n, tellWaiting))
	}
	if s := a.text(tellProblem, false, time.UTC); s != "URGENT: 3 drives or machines with drives have a problem (clients 101, 102, 103), Jan 2 23:00." {
		t.Error(s)
	}
	for _, x := range slices.Clone(a.Told) {
		st.told(a.ID, x.ID, "", nil, now)
	}
	if st.due(now.Add(9 * time.Minute)) {
		t.Error("the next person is told too early")
	}
	st.due(now.Add(10 * time.Minute))
	if a.list(n, tellWaiting) != "text Bob problem" {
		t.Error(a.list(n, tellWaiting))
	}
	st.told(a.ID, a.Told[2].ID, "", nil, now)
	if st.due(now.Add(time.Hour)); len(a.Told) != 3 && a.NextAt.IsZero() {
		t.Error("nobody is left", len(a.Told))
	}
	// More of the same waits for a while.
	st.raise(AlertDrive, "", 104, "y", now, now.Add(time.Minute))
	if b := st.Alarms[1]; !b.Send.Equal(a.Send.Add(alertPause)) {
		t.Error(b.Send)
	}
	a.take(n.People[1].ID, "Bob", now)
	if a.list(n, tellWaiting) != "text Ann taken" || a.open() {
		t.Error(a.list(n, tellWaiting))
	}
}

func TestAlarmFallsBackAndEnds(t *testing.T) {
	st := notifyState1()
	st.Notify.Rules[AlertStorage] = AlertRule{Ways: []string{"text"}}
	st.Notify.Quiet.On = true
	st.Notify.validate()
	n, t0 := *st.Notify, time.Date(2027, 1, 2, 23, 0, 0, 0, time.UTC)
	st.Notify.People = st.Notify.People[1:]
	st.raise(AlertStorage, "s1", 0, "Storage a is nearly full", t0, t0)
	a := st.Alarms[0]
	if !a.Send.Equal(t0.Add(8 * time.Hour)) {
		t.Error("not urgent, but at night: ", a.Send)
	}
	now := a.Send
	st.due(now)
	first := a.Told[0]
	st.told(a.ID, first.ID, "", io.EOF, now)
	if a.list(n, tellWaiting) != "text Bob problem, telegram Bob problem" {
		t.Error(a.list(n, tellWaiting))
	}
	st.told(a.ID, a.Told[1].ID, "", nil, now)
	if first.State != tellCanceled {
		t.Error("the text message still comes")
	}
	if !st.settled("storage:s1", now.Add(time.Hour)) || a.open() {
		t.Error("not over")
	}
	if got := a.list(n, tellWaiting); got != "text Bob over, telegram Bob over" {
		t.Error(got)
	}
	if s := a.text(tellOver, true, time.UTC); s != "Over: Storage a is nearly full. It lasted from Jan 2 23:00 to Jan 3 08:00." {
		t.Error(s)
	}
	// What is over before its message was due isn't mentioned.
	st.raise(AlertStorage, "s2", 0, "b", now, now)
	st.settled("storage:s2", now)
	if b := st.Alarms[1]; st.due(now.Add(time.Hour)) || len(b.Told) != 0 {
		t.Error("told")
	}
}

func TestSMSText(t *testing.T) {
	if s := smsText("Büro é ł \"x\" [a]", 160); s != `Buero e ? "x" ?a?` {
		t.Error(s)
	}
	if s := smsText(strings.Repeat("ab", 200), 160); len(s) != 160 || !strings.HasSuffix(s, "...") {
		t.Error(len(s), s)
	}
}

// TestAlertsOverTelegram goes all the way: a problem, the message, the button,
// and a question.
func TestAlertsOverTelegram(t *testing.T) {
	old := alerts.TelegramURL
	defer func() { alerts.TelegramURL = old }()
	var mu sync.Mutex
	var sent []string
	asked := make(chan string, 5)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		switch {
		case strings.HasSuffix(r.URL.Path, "/getMe"):
			io.WriteString(w, `{"ok":true,"result":{"username":"b"}}`)
		case strings.HasSuffix(r.URL.Path, "/getUpdates"):
			select {
			case u := <-asked:
				io.WriteString(w, `{"ok":true,"result":[`+u+`]}`)
			case <-time.After(50 * time.Millisecond):
				io.WriteString(w, `{"ok":true,"result":[]}`)
			case <-r.Context().Done():
			}
		default:
			if strings.HasSuffix(r.URL.Path, "/sendMessage") {
				mu.Lock()
				sent = append(sent, string(b))
				mu.Unlock()
			}
			io.WriteString(w, `{"ok":true,"result":true}`)
		}
	}))
	defer ts.Close()
	alerts.TelegramURL = ts.URL
	s, _ := testServer(t)
	local := s.localOnly(s.api())
	if w := do(t, local, "PUT", "/api/notify", `{"telegram":{"on":true,"token":"`+testBot+`"},"people":[{"name":"Ann","chat":"5"}],"rules":{"backup":{"urgent":true,"ways":["telegram"]}},"quiet":{"from":"22:00","to":"07:00"},"escalate":10,"maxTexts":30,"guard":{"minutes":10}}`); w.Code != 200 {
		t.Fatal(w.Body)
	}
	if b, _ := json.Marshal(s.view().Notify); strings.Contains(string(b), testBot) || !strings.Contains(string(b), `"hasBot":true`) {
		t.Error(string(b))
	}
	go s.watchTelegram()
	wait := func(what string, f func() bool) {
		t.Helper()
		for range 200 {
			if f() {
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatal(what)
	}
	got := func(part string) func() bool {
		return func() bool {
			mu.Lock()
			defer mu.Unlock()
			return slices.ContainsFunc(sent, func(x string) bool { return strings.Contains(x, part) })
		}
	}
	s.alert(AlertBackup, "", 0, "Backup Secret-Name failed", "x")
	s.stepAlarms(time.Now().Add(time.Minute))
	id := s.store.Get().Alarms[0].ID
	wait("no message", got(`take:`+id))
	if got("Secret-Name")() {
		t.Error("the message has a name")
	}
	wait("not recorded", func() bool { return s.store.Get().Alarms[0].Told[0].State == tellSent })
	asked <- `{"update_id":1,"callback_query":{"id":"q","data":"take:` + id + `","message":{"chat":{"id":5}}}}`
	wait("not taken", func() bool { return s.store.Get().Alarms[0].TakenBy == "Ann" })
	wait("no answer", got("Thank you"))
	now := time.Now().Unix()
	ask := func(n, chat, text string) {
		b, _ := json.Marshal(map[string]any{"update_id": json.Number(n), "message": map[string]any{"date": now, "chat": map[string]any{"id": json.Number(chat), "first_name": "X"}, "text": text}})
		asked <- string(b)
	}
	ask("2", "5", "Status")
	wait("no status", got("0 of 0 clients are connected. No open problems."))
	mu.Lock()
	n := len(sent)
	mu.Unlock()
	ask("3", "6", "status") // a stranger
	wait("not listed", func() bool { return len(s.view().Notify.Chats) == 1 })
	mu.Lock()
	defer mu.Unlock()
	if len(sent) != n {
		t.Error("a stranger got an answer")
	}
}

func TestGuardOrders(t *testing.T) {
	st := notifyState1()
	st.Notify.Guard.Client = 101
	st.Notify.validate()
	st.Settings = defaultSettings()
	st.Settings.Router = "10.77.0.254"
	g := st.guardFor(101)
	if st.guardFor(102) != nil || g == nil || len(g.Lost) != 3 || len(g.Back) != 3 || g.After != 600 || !slices.Equal(g.DNS, []string{"10.77.0.254"}) {
		t.Fatalf("%+v", g)
	}
	if !strings.Contains(string(g.Lost[1].Body), "has not answered for 10 minutes") || g.Lost[0].Way != "text" || g.Lost[1].Way != "telegram" {
		t.Error(string(g.Lost[1].Body))
	}
}

func TestBackupWithoutAlertSecrets(t *testing.T) {
	s, _ := testServer(t)
	n := notifyState1().Notify
	n.Modem = ModemSettings{On: true, SIMPIN: "4711"}
	if err := n.validate(); err != nil {
		t.Fatal(err)
	}
	s.store.Update(func(st *State) error { st.Notify = n; return nil })
	b, err := s.settingsBackup("")
	// The PIN with its quotation marks, because random keys and times can have the same digits.
	if err != nil || strings.Contains(string(b), testBot) || strings.Contains(string(b), `"4711"`) || strings.Contains(string(b), "teams.example") || !strings.Contains(string(b), "+16045550101") {
		t.Error(err, "a secret is in the backup, or the people are not")
	}
	var in State
	json.Unmarshal(b, &in)
	in.Notify.restore(s.store.Get().Notify)
	if in.Notify.Telegram.Token != testBot || in.Notify.Modem.SIMPIN != "4711" || !in.Notify.Teams.On {
		t.Errorf("%+v", in.Notify)
	}
}
