package alerts

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Modem sends and reads text messages with a cellular modem. ModemManager does
// the work, and mmcli is how we talk to it.
type Modem struct {
	// Run runs a program and gives back its output.
	Run func(name string, args ...string) (string, error)

	mu sync.Mutex // one thing at a time
	st ModemStatus
	sm sync.Mutex // for st
}

// ModemStatus is for the web interface.
type ModemStatus struct {
	Found    bool   `json:"found"`
	Ready    bool   `json:"ready"` // can send
	Model    string `json:"model,omitempty"`
	Operator string `json:"operator,omitempty"`
	Tech     string `json:"tech,omitempty"` // such as LTE
	Signal   int    `json:"signal"`         // percent
	Only4G   bool   `json:"only4G"`         // it can't fall back to 3G
	Number   string `json:"number,omitempty"`
	Problem  string `json:"problem,omitempty"`
}

func (m *Modem) Status() ModemStatus {
	m.sm.Lock()
	defer m.sm.Unlock()
	return m.st
}

func (m *Modem) set(st ModemStatus) ModemStatus {
	m.sm.Lock()
	defer m.sm.Unlock()
	m.st = st
	return st
}

type modemInfo struct {
	Modem struct {
		GPP struct {
			Operator     string `json:"operator-name"`
			Registration string `json:"registration-state"`
		} `json:"3gpp"`
		Generic struct {
			State    string   `json:"state"`
			Failed   string   `json:"state-failed-reason"`
			Maker    string   `json:"manufacturer"`
			Model    string   `json:"model"`
			Numbers  []string `json:"own-numbers"`
			Tech     []string `json:"access-technologies"`
			Modes    string   `json:"current-modes"`
			AllModes []string `json:"supported-modes"`
			SIM      string   `json:"sim"`
			Lock     string   `json:"unlock-required"`
			Retries  []string `json:"unlock-retries"`
			Signal   struct {
				Value string `json:"value"`
			} `json:"signal-quality"`
		} `json:"generic"`
	} `json:"modem"`
}

var (
	pathRE    = regexp.MustCompile(`^/org/freedesktop/ModemManager1/(Modem|SIM|SMS)/[0-9]+$`)
	retriesRE = regexp.MustCompile(`^sim-pin \(([0-9]+)\)$`)
)

func (m *Modem) ask(out any, args ...string) error {
	s, err := m.Run("mmcli", append(args, "-J")...)
	if err != nil {
		return err
	}
	if err := json.Unmarshal([]byte(s), out); err != nil {
		return fmt.Errorf("ModemManager gave no usable answer: %w", err)
	}
	return nil
}

func (m *Modem) first() (string, error) {
	var l struct {
		Modems []string `json:"modem-list"`
	}
	if err := m.ask(&l, "-L"); err != nil {
		return "", err
	}
	for _, p := range l.Modems {
		if pathRE.MatchString(p) {
			return p, nil
		}
	}
	return "", nil
}

// Check finds the modem, makes it ready and says how it is.
func (m *Modem) Check(pin string) ModemStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, err := m.first()
	if err != nil {
		return m.set(ModemStatus{Problem: "the modem service does not answer"})
	}
	if p == "" {
		return m.set(ModemStatus{Problem: "no modem was found. After plugging it in, it takes up to a minute"})
	}
	var i modemInfo
	if err := m.ask(&i, "-m", p); err != nil {
		return m.set(ModemStatus{Problem: "the modem does not answer"})
	}
	g := i.Modem.Generic
	st := ModemStatus{Found: true, Only4G: strings.Contains(g.Modes, only4G), Model: strings.TrimSpace(known(g.Maker) + " " + known(g.Model)), Operator: known(i.Modem.GPP.Operator), Tech: strings.ToUpper(strings.Join(g.Tech, ", "))}
	st.Signal, _ = strconv.Atoi(g.Signal.Value)
	if len(g.Numbers) > 0 {
		st.Number = g.Numbers[0]
	}
	switch {
	case g.State == "failed" && g.Failed == "sim-missing":
		st.Problem = "there is no SIM card in the modem, or it can't be read"
	case g.State == "failed":
		st.Problem = "the modem has failed: " + known(g.Failed)
	case g.State == "locked":
		st.Problem = m.unlock(g.SIM, g.Lock, g.Retries, pin)
	case g.State == "disabled":
		m.onlyLTE(p, g.Modes, g.AllModes)
		if _, err := m.Run("mmcli", "-m", p, "-e"); err != nil {
			st.Problem = "the modem can't be switched on: " + last(err)
		} else {
			st.Problem = "the modem is looking for its network"
		}
	case slices.Contains([]string{"registered", "connecting", "connected"}, g.State):
		st.Ready = true
		m.onlyLTE(p, g.Modes, g.AllModes)
	case i.Modem.GPP.Registration == "denied":
		st.Problem = "the phone company refuses this modem or SIM card"
	default:
		st.Problem = "the modem is looking for its network"
	}
	return m.set(st)
}

const only4G = "allowed: 4g;" // as ModemManager writes it

// onlyLTE keeps the modem off 3G. Canada's networks turn that off, and a modem
// that sends its text messages over 3G would go silent that day.
func (m *Modem) onlyLTE(p, now string, all []string) {
	if strings.Contains(now, only4G) || !slices.ContainsFunc(all, func(s string) bool { return strings.Contains(s, only4G) }) {
		return
	}
	m.Run("mmcli", "-m", p, "--set-allowed-modes=4g")
}

// unlock enters the PIN, but never when a wrong one could lock the SIM card:
// after a first failure a person has to look.
func (m *Modem) unlock(sim, lock string, retries []string, pin string) string {
	if lock != "sim-pin" {
		return "the SIM card is locked (" + known(lock) + "). Unlock it in a phone"
	}
	if pin == "" {
		return "the SIM card needs its PIN"
	}
	left := -1
	for _, r := range retries {
		if x := retriesRE.FindStringSubmatch(r); x != nil {
			left, _ = strconv.Atoi(x[1])
		}
	}
	if left < 0 {
		return "the modem doesn't say how often the PIN may be tried, so it isn't entered. Turn the PIN off in a phone"
	}
	if left < 3 {
		return "the PIN of the SIM card was wrong before. To protect the card it isn't tried again. Enter the right PIN in a phone once"
	}
	if !pathRE.MatchString(sim) {
		return "the SIM card can't be read"
	}
	if _, err := m.Run("mmcli", "-i", sim, "--pin="+pin); err != nil {
		return "the PIN of the SIM card is wrong"
	}
	return "the modem is starting"
}

// Send sends one text message.
func (m *Modem) Send(to, text string) error {
	if st := m.Status(); !st.Ready {
		if st.Problem == "" {
			return errors.New("the modem is not ready")
		}
		return errors.New(st.Problem)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	p, err := m.first()
	if err != nil || p == "" {
		return errors.New("the modem is gone")
	}
	f, err := os.CreateTemp("", "text-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.WriteString(text)
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	out, err := m.Run("mmcli", "-m", p, "--messaging-create-sms=number="+to, "--messaging-create-sms-with-text="+f.Name())
	sms := ""
	for _, w := range strings.Fields(out) {
		if pathRE.MatchString(w) {
			sms = w
		}
	}
	if err != nil || sms == "" {
		return fmt.Errorf("the modem refused the text message: %s", last(err))
	}
	_, err = m.Run("mmcli", "-s", sms, "--send", "--timeout=50")
	m.Run("mmcli", "-m", p, "--messaging-delete-sms="+sms)
	if err != nil {
		return fmt.Errorf("the text message was not sent: %s", last(err))
	}
	return nil
}

// Answers takes the text messages that came in off the modem.
func (m *Modem) Answers() ([]Answer, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, err := m.first()
	if err != nil || p == "" {
		return nil, err
	}
	var l struct {
		Paths []string `json:"modem.messaging.sms"`
	}
	if err := m.ask(&l, "-m", p, "--messaging-list-sms"); err != nil {
		return nil, err
	}
	var out []Answer
	for _, s := range l.Paths {
		if !pathRE.MatchString(s) {
			continue
		}
		var x struct {
			SMS struct {
				Content struct {
					Number string `json:"number"`
					Text   string `json:"text"`
				} `json:"content"`
				Properties struct {
					State string `json:"state"`
					Time  string `json:"timestamp"`
				} `json:"properties"`
			} `json:"sms"`
		}
		if m.ask(&x, "-s", s) != nil || x.SMS.Properties.State == "receiving" {
			continue // a long one whose parts are still coming
		}
		if x.SMS.Properties.State == "received" {
			out = append(out, Answer{From: known(x.SMS.Content.Number), Text: known(x.SMS.Content.Text), At: smsTime(x.SMS.Properties.Time)})
		}
		m.Run("mmcli", "-m", p, "--messaging-delete-sms="+s) // a SIM card holds only a few
	}
	return out, nil
}

// smsTime reads 2027-01-02T10:00:00-08, whose zone has no minutes.
func smsTime(s string) time.Time {
	for _, f := range []string{time.RFC3339, "2006-01-02T15:04:05Z07"} {
		if t, err := time.Parse(f, s); err == nil {
			return t
		}
	}
	return time.Now()
}

func known(s string) string {
	if s == "--" {
		return ""
	}
	return s
}

// last is the end of an error of mmcli, without the command.
func last(err error) string {
	if err == nil {
		return "no reason given"
	}
	s := strings.TrimSpace(err.Error())
	for _, sep := range []string{"GDBus.Error:", "error: "} {
		if i := strings.LastIndex(s, sep); i >= 0 {
			s = s[i+len(sep):]
			break
		}
	}
	return strings.Trim(s, "' \n")
}
