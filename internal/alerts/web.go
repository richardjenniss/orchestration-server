// Package alerts sends short messages: over Telegram, to Teams, to a webhook,
// and as text messages through Twilio or a cellular modem. It also reads the
// answers.
package alerts

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/richardjenniss/orchestration-server/internal/proto"
)

// Where the services are. Tests have their own.
var (
	TelegramURL = "https://api.telegram.org"
	TwilioURL   = "https://api.twilio.com"
)

// The ways a message can go.
const (
	Text     = "text"
	Telegram = "telegram"
	Teams    = "teams"
	Webhook  = "webhook"
)

// NewClient is for the services. It follows no redirect, because addresses and
// headers hold secrets. dns replaces the system's name servers, if given.
func NewClient(dns []string) *http.Client {
	d := &net.Dialer{Timeout: 15 * time.Second}
	if len(dns) > 0 {
		n := 0
		d.Resolver = &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			n++
			return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, net.JoinHostPort(dns[n%len(dns)], "53"))
		}}
	}
	return &http.Client{
		Transport:     &http.Transport{DialContext: d.DialContext, TLSHandshakeTimeout: 15 * time.Second, IdleConnTimeout: time.Minute},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// do sends a request. Its errors name no address, as that can be a secret.
func do(c *http.Client, r *http.Request) (int, []byte, error) {
	res, err := c.Do(r)
	if err != nil {
		return 0, nil, netError(err, r.URL.Hostname())
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if err != nil {
		return 0, nil, netError(err, r.URL.Hostname())
	}
	return res.StatusCode, b, nil
}

func netError(err error, host string) error {
	var u *url.Error
	if errors.As(err, &u) {
		err = u.Err
	}
	var dns *net.DNSError
	switch {
	case errors.As(err, &dns):
		return fmt.Errorf("the name %s was not found. This needs a way to the internet", host)
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("%s does not answer", host)
	}
	return fmt.Errorf("%s can't be reached: %w", host, err)
}

// Send delivers a message that one of the functions below has made.
func Send(ctx context.Context, c *http.Client, m proto.WebRequest) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, m.URL, bytes.NewReader(m.Body))
	if err != nil {
		return errors.New("the address is not valid")
	}
	for k, v := range m.Header {
		r.Header.Set(k, v)
	}
	code, b, err := do(c, r)
	if err != nil {
		return err
	}
	if m.Way == Teams && bytes.Contains(b, []byte("returned HTTP error")) { // this comes with code 200
		return fmt.Errorf("Teams refused the message: %s", short(b))
	}
	if code/100 == 2 {
		return nil
	}
	return refused(m.Way, code, b)
}

func refused(way string, code int, b []byte) error {
	var x struct {
		Description string `json:"description"` // Telegram
		Message     string `json:"message"`     // Twilio
	}
	json.Unmarshal(b, &x)
	why := x.Description + x.Message
	if why == "" {
		why = short(b)
	}
	name := map[string]string{Telegram: "Telegram", Text: "Twilio", Teams: "Teams"}[way]
	if name == "" {
		name = "the webhook"
	}
	if why == "" {
		return fmt.Errorf("%s refused the message with code %d", name, code)
	}
	return fmt.Errorf("%s refused the message with code %d: %s", name, code, why)
}

func short(b []byte) string {
	s := strings.Join(strings.Fields(strings.ToValidUTF8(string(b), "")), " ")
	if r := []rune(s); len(r) > 200 {
		s = string(r[:200])
	}
	return s
}

func jsonRequest(way, to string, body any) proto.WebRequest {
	b, _ := json.Marshal(body)
	return proto.WebRequest{Way: way, URL: to, Header: map[string]string{"Content-Type": "application/json"}, Body: b}
}

// ---- Teams and webhooks ----

// ToTeams posts a card to the address of a Teams workflow.
func ToTeams(hook, title, text string) proto.WebRequest {
	type m = map[string]any
	return jsonRequest(Teams, hook, m{"type": "message", "attachments": []m{{
		"contentType": "application/vnd.microsoft.card.adaptive", "contentUrl": nil,
		"content": m{"$schema": "http://adaptivecards.io/schemas/adaptive-card.json", "type": "AdaptiveCard", "version": "1.2", "body": []m{
			{"type": "TextBlock", "text": title, "weight": "bolder", "wrap": true},
			{"type": "TextBlock", "text": text, "wrap": true},
		}},
	}}})
}

// Event is what a webhook gets.
type Event struct {
	Event  string    `json:"event"` // problem, over or test
	ID     string    `json:"id"`
	Kind   string    `json:"kind"`
	Urgent bool      `json:"urgent"`
	Time   time.Time `json:"time"`
	// The same text twice: Slack reads "text" and Discord "content".
	Text    string `json:"text"`
	Content string `json:"content"`
}

// SignatureHeader carries the HMAC-SHA256 of the body, if a secret is set.
const SignatureHeader = "X-Orchestration-Signature"

func ToWebhook(hook, secret string, e Event) proto.WebRequest {
	e.Content = e.Text
	r := jsonRequest(Webhook, hook, e)
	if secret != "" {
		h := hmac.New(sha256.New, []byte(secret))
		h.Write(r.Body)
		r.Header[SignatureHeader] = "sha256=" + hex.EncodeToString(h.Sum(nil))
	}
	return r
}

// ---- Telegram ----

// ToTelegram writes to a chat. With button, that is the data of a button
// "I've got it".
func ToTelegram(token, chat, text, button string) proto.WebRequest {
	m := map[string]any{"chat_id": chat, "text": text}
	if button != "" {
		m["reply_markup"] = map[string]any{"inline_keyboard": [][]map[string]string{{{"text": "I've got it", "callback_data": button}}}}
	}
	return jsonRequest(Telegram, TelegramURL+"/bot"+token+"/sendMessage", m)
}

// Answer is what somebody wrote or pressed.
type Answer struct {
	From   string // a chat or a phone number
	Name   string
	Text   string
	Button string // its data
	At     time.Time
}

func telegram(ctx context.Context, c *http.Client, token, method string, in, out any) error {
	b, _ := json.Marshal(in)
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, TelegramURL+"/bot"+token+"/"+method, bytes.NewReader(b))
	if err != nil {
		return errors.New("the token is not valid")
	}
	r.Header.Set("Content-Type", "application/json")
	code, b, err := do(c, r)
	if err != nil {
		return err
	}
	var x struct {
		OK     bool            `json:"ok"`
		Result json.RawMessage `json:"result"`
	}
	if json.Unmarshal(b, &x) != nil || !x.OK {
		if code == http.StatusUnauthorized || code == http.StatusNotFound {
			return errors.New("Telegram does not know this token")
		}
		return refused(Telegram, code, b)
	}
	return json.Unmarshal(x.Result, out)
}

// TelegramName is the name of the bot, without the @.
func TelegramName(ctx context.Context, c *http.Client, token string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var x struct {
		Username string `json:"username"`
	}
	err := telegram(ctx, c, token, "getMe", struct{}{}, &x)
	return x.Username, err
}

// TelegramAnswers waits up to 50 seconds for answers. next is the offset of the
// following call.
func TelegramAnswers(ctx context.Context, c *http.Client, token string, offset int64) (l []Answer, next int64, err error) {
	ctx, cancel := context.WithTimeout(ctx, 70*time.Second)
	defer cancel()
	type chat struct {
		ID    int64  `json:"id"`
		Title string `json:"title"`
		First string `json:"first_name"`
		Last  string `json:"last_name"`
	}
	type message struct {
		Date int64  `json:"date"`
		Chat chat   `json:"chat"`
		Text string `json:"text"`
	}
	var up []struct {
		ID       int64    `json:"update_id"`
		Message  *message `json:"message"`
		Callback *struct {
			ID      string   `json:"id"`
			Data    string   `json:"data"`
			Message *message `json:"message"`
		} `json:"callback_query"`
	}
	in := map[string]any{"offset": offset, "timeout": 50, "allowed_updates": []string{"message", "callback_query"}}
	if err := telegram(ctx, c, token, "getUpdates", in, &up); err != nil {
		return nil, offset, err
	}
	for _, u := range up {
		offset = max(offset, u.ID+1)
		m, button := u.Message, ""
		at := time.Now()
		if u.Callback != nil {
			m, button = u.Callback.Message, u.Callback.Data
			var ok bool // the button stops spinning
			telegram(ctx, c, token, "answerCallbackQuery", map[string]string{"callback_query_id": u.Callback.ID}, &ok)
		} else if m != nil {
			at = time.Unix(m.Date, 0)
		}
		if m == nil {
			continue
		}
		name := strings.TrimSpace(m.Chat.Title + m.Chat.First + " " + m.Chat.Last)
		a := Answer{From: strconv.FormatInt(m.Chat.ID, 10), Name: name, Button: button, At: at}
		if button == "" {
			a.Text = m.Text
		}
		l = append(l, a)
	}
	return l, offset, nil
}

// ---- Twilio ----

// TwilioAccount is where text messages go without a modem.
type TwilioAccount struct {
	SID, Token, From string
}

func (a TwilioAccount) messages() string {
	return TwilioURL + "/2010-04-01/Accounts/" + url.PathEscape(a.SID) + "/Messages.json"
}

func (a TwilioAccount) auth() string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(a.SID+":"+a.Token))
}

func (a TwilioAccount) Text(to, text string) proto.WebRequest {
	return proto.WebRequest{Way: Text, URL: a.messages(), Body: []byte(url.Values{"To": {to}, "From": {a.From}, "Body": {text}}.Encode()),
		Header: map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Authorization": a.auth()}}
}

// Answers are the text messages that came in after a time, oldest first. seen
// are the ones that were read already.
func (a TwilioAccount) Answers(ctx context.Context, c *http.Client, since time.Time, seen map[string]bool) ([]Answer, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	q := url.Values{"To": {a.From}, "PageSize": {"50"}, "DateSent>": {since.UTC().Format("2006-01-02")}}
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, a.messages()+"?"+q.Encode(), nil)
	if err != nil {
		return nil, errors.New("the account is not valid")
	}
	r.Header.Set("Authorization", a.auth())
	code, b, err := do(c, r)
	if err != nil {
		return nil, err
	}
	if code != http.StatusOK {
		return nil, refused(Text, code, b)
	}
	var x struct {
		Messages []struct {
			SID       string `json:"sid"`
			Direction string `json:"direction"`
			From      string `json:"from"`
			Body      string `json:"body"`
			Sent      string `json:"date_sent"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(b, &x); err != nil {
		return nil, errors.New("Twilio gave no usable answer")
	}
	var l []Answer
	for i := len(x.Messages) - 1; i >= 0; i-- {
		m := x.Messages[i]
		at, err := time.Parse(time.RFC1123Z, m.Sent)
		if m.Direction != "inbound" || seen[m.SID] || err != nil || at.Before(since) {
			continue
		}
		seen[m.SID] = true
		l = append(l, Answer{From: m.From, Text: m.Body, At: at})
	}
	return l, nil
}
