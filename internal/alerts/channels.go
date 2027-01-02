package alerts

// Telegram and ntfy. Both take a small JSON body. What needs care is the secrets: a
// bot's token is part of Telegram's address, and Go puts the address of a failed
// request into the error, so no error leaves this file without going through reason.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"servergate/internal/store"
)

const (
	channelTimeout = 15 * time.Second
	telegramMax    = 4096 // characters in one message, counted in UTF-16 units as Telegram counts them
	ntfyMax        = 4096 // bytes; ntfy turns a longer message into an attachment
	ntfyTitleMax   = 200  // bytes; ntfy allows 1 KB, a phone shows far less
)

var (
	telegramAPI = "https://api.telegram.org" // replaced in tests

	telegramTokenRe = regexp.MustCompile(`^[0-9]{3,20}:[A-Za-z0-9_-]{20,100}$`)
	telegramChatRe  = regexp.MustCompile(`^(-?[1-9][0-9]{0,17}|@[A-Za-z][A-Za-z0-9_]{3,31})$`)
	ntfyTopicRe     = regexp.MustCompile(`^[-_A-Za-z0-9]{1,64}$`)
	ntfyTokenRe     = regexp.MustCompile(`^[!-~]{1,200}$`)
)

// A redirect is an error, not something to follow: following one would send the token
// to an address nobody typed in (Go also puts the old address in the Referer header).
var channelClient = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}}

// Channels names the channels an alert goes to with these settings.
func Channels(a store.AlertSettings) []string {
	var out []string
	if a.WebhookURL != "" {
		out = append(out, "webhook")
	}
	if a.SMTPHost != "" && a.SMTPTo != "" {
		out = append(out, "email")
	}
	if hasTelegram(a) {
		out = append(out, "Telegram")
	}
	if a.NtfyURL != "" {
		out = append(out, "ntfy")
	}
	return out
}

func hasTelegram(a store.AlertSettings) bool { return a.TelegramToken != "" && a.TelegramChat != "" }

// CheckChannels says what is wrong with the Telegram and ntfy settings, without
// repeating any token.
func CheckChannels(a store.AlertSettings) error {
	if a.TelegramToken != "" || a.TelegramChat != "" {
		if err := checkTelegram(a.TelegramToken, a.TelegramChat); err != nil {
			return err
		}
	}
	if a.NtfyURL == "" {
		if a.NtfyToken != "" {
			return errors.New("enter the ntfy topic URL its access token is for")
		}
		return nil
	}
	return checkNtfy(a.NtfyURL, a.NtfyToken)
}

func checkNtfy(topicURL, token string) error {
	if _, _, err := splitNtfy(topicURL); err != nil {
		return err
	}
	if token == "" {
		return nil
	}
	if !ntfyTokenRe.MatchString(token) {
		return errors.New("the ntfy access token must be one word without spaces, like tk_…")
	}
	if u, _ := url.Parse(topicURL); u.Scheme == "http" && !onLocalNetwork(u.Hostname()) {
		return errors.New("an ntfy access token is sent only over https://, or over http:// to an IP address of this machine or the local network")
	}
	return nil
}

// onLocalNetwork reports whether host is an address that does not cross the internet:
// there a token may go over http://, as to an ntfy next to the gate.
func onLocalNetwork(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && (ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast())
}

func checkTelegram(token, chat string) error {
	switch {
	case token == "":
		return errors.New("enter the Telegram bot token")
	case !telegramTokenRe.MatchString(token):
		return errors.New("the Telegram bot token must look like 123456789:ABC…, as @BotFather shows it")
	case chat == "":
		return errors.New("enter the Telegram chat ID")
	case !telegramChatRe.MatchString(chat):
		return errors.New("the Telegram chat ID must be a number (a group's starts with a minus sign) or a public @name")
	}
	return nil
}

// splitNtfy takes a topic's address apart: JSON messages go to the server's root, with
// the topic in the body. What comes before the topic is kept, for an ntfy under a path.
func splitNtfy(raw string) (root, topic string, err error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" {
		return "", "", errors.New("the ntfy topic URL must look like https://ntfy.sh/your-topic")
	}
	if u.User != nil {
		return "", "", errors.New("the ntfy topic URL must not hold a username or password: use an access token")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", "", errors.New("the ntfy topic URL must end with the topic, without ? or #")
	}
	path := strings.TrimSuffix(u.EscapedPath(), "/")
	i := strings.LastIndex(path, "/")
	if topic = path[i+1:]; !ntfyTopicRe.MatchString(topic) {
		return "", "", errors.New("the ntfy topic URL must end with a topic of letters, digits, - and _, like https://ntfy.sh/your-topic")
	}
	return u.Scheme + "://" + u.Host + path[:max(i, 0)] + "/", topic, nil
}

// SameNtfyServer reports whether two topic URLs are on the same server, reached the
// same way: a token given for one may be used for the other.
func SameNtfyServer(a, b string) bool {
	origin := func(raw string) string {
		u, err := url.Parse(raw)
		if err != nil || u.Hostname() == "" {
			return ""
		}
		port := u.Port()
		if port == "" {
			port = map[string]string{"https": "443", "http": "80"}[u.Scheme]
		}
		return u.Scheme + "://" + strings.ToLower(net.JoinHostPort(u.Hostname(), port))
	}
	o := origin(a)
	return o != "" && o == origin(b)
}

// notifyChats sends one event to Telegram and ntfy, whichever are set. They go out
// together, so that both fit in what a slow webhook and mail server left of the time.
func notifyChats(ctx context.Context, a store.AlertSettings, host, text string, e Event) (tried bool, errs []error) {
	var tg, nt error
	var wg sync.WaitGroup
	if hasTelegram(a) {
		tried = true
		markup := telegramButtons(a.TelegramChat, e)
		wg.Go(func() { tg = telegram(ctx, a.TelegramToken, a.TelegramChat, text, markup) })
	}
	if a.NtfyURL != "" {
		tried = true
		wg.Go(func() { nt = ntfy(ctx, a.NtfyURL, a.NtfyToken, host, e) })
	}
	wg.Wait()
	if tg != nil {
		errs = append(errs, fmt.Errorf("Telegram: %w", tg))
	}
	if nt != nil {
		errs = append(errs, fmt.Errorf("ntfy: %w", nt))
	}
	return tried, errs
}

func telegram(ctx context.Context, token, chat, text string, markup ...any) error {
	// Settings restored from a file did not pass the form's checks.
	if err := checkTelegram(token, chat); err != nil {
		return err
	}
	var id any = chat
	if n, err := strconv.ParseInt(chat, 10, 64); err == nil {
		id = n
	}
	// No parse_mode: a message holds names and output that would be read as markup.
	msg := map[string]any{
		"chat_id":              id,
		"text":                 shorten(text, telegramMax, utf16.RuneLen),
		"link_preview_options": map[string]any{"is_disabled": true},
	}
	if len(markup) > 0 && markup[0] != nil {
		msg["reply_markup"] = markup[0]
	}
	status, body, err := postJSON(ctx, telegramAPI+"/bot"+token+"/sendMessage", "", msg)
	if err != nil {
		return errors.New(reason(err, token))
	}
	var r struct {
		OK          bool   `json:"ok"`
		Description string `json:"description"`
		Parameters  struct {
			MigrateTo int64 `json:"migrate_to_chat_id"`
		} `json:"parameters"`
	}
	_ = json.Unmarshal(body, &r)
	if r.OK && status == http.StatusOK {
		return nil
	}
	why := said(r.Description, status, token)
	switch {
	case status == http.StatusUnauthorized || status == http.StatusNotFound: // 404: no bot has a token like this
		why += ": check the bot token"
	case r.Parameters.MigrateTo != 0:
		why += fmt.Sprintf(": the group's chat ID is now %d", r.Parameters.MigrateTo)
	case status == http.StatusForbidden || strings.Contains(why, "chat not found"):
		why += ": check the chat ID, and that you sent the bot /start or added it to the chat"
	}
	return errors.New(why)
}

func ntfy(ctx context.Context, topicURL, token, host string, e Event) error {
	// Settings restored from a file did not pass the form's checks.
	if err := checkNtfy(topicURL, token); err != nil {
		return err
	}
	root, topic, err := splitNtfy(topicURL)
	if err != nil {
		return err
	}
	priority, tag := 4, "rotating_light" // the tag shows as an emoji before the title
	if e.State == "resolved" {
		priority, tag = 3, "white_check_mark"
	}
	// As JSON and not as headers, which cannot carry a title in every language.
	status, body, err := postJSON(ctx, root, token, map[string]any{
		"topic":    topic,
		"title":    shorten(firstLine(host), ntfyTitleMax, utf8.RuneLen),
		"message":  shorten(e.Message, ntfyMax, utf8.RuneLen),
		"priority": priority,
		"tags":     []string{tag},
	})
	if err != nil {
		return errors.New(reason(err, token))
	}
	var r struct {
		ID    string `json:"id"`
		Error string `json:"error"`
	}
	_ = json.Unmarshal(body, &r)
	switch {
	case status == http.StatusOK && r.ID != "":
		return nil
	case status == http.StatusOK:
		return errors.New("this address does not answer like an ntfy server: check the topic URL")
	case status >= 300 && status < 400:
		return fmt.Errorf("the server redirects to another address (HTTP %d): enter that one, often the same with https://", status)
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return fmt.Errorf("%s: check the access token, and that it may write to this topic", said(r.Error, status, token))
	}
	return errors.New(said(r.Error, status, token))
}

// postJSON posts v and returns the answer's status and the start of its body. Its error
// can hold the address: callers pass it through reason.
func postJSON(ctx context.Context, addr, bearer string, v any) (int, []byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false) // \u003c is six bytes for one, and ntfy limits the whole body
	if err := enc.Encode(v); err != nil {
		return 0, nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, channelTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, addr, &buf)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := channelClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	return resp.StatusCode, body, err
}

// reason is a failed request's cause without its address, and never with the secret.
func reason(err error, secret string) string {
	var ue *url.Error
	for errors.As(err, &ue) {
		err = ue.Err
	}
	var ne net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()) {
		return "no answer in time"
	}
	return hide(err.Error(), secret)
}

// said is the service's own explanation of a failure, made fit for a log line.
func said(msg string, status int, secret string) string {
	msg = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, hide(msg, secret))
	if msg = strings.TrimSpace(msg); msg == "" {
		return fmt.Sprintf("HTTP %d", status)
	}
	return fmt.Sprintf("%s (HTTP %d)", shorten(msg, 300, utf8.RuneLen), status)
}

func hide(s, secret string) string {
	if secret == "" {
		return s
	}
	return strings.ReplaceAll(s, secret, "***")
}

// shorten cuts s to at most limit, measured by size, and never inside a character.
func shorten(s string, limit int, size func(rune) int) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	const more = '…'
	n, cut := 0, 0 // cut: how much of s fits together with the sign that it was cut
	for i, r := range s {
		if n+size(more) <= limit {
			cut = i
		}
		if n += size(r); n > limit {
			return s[:cut] + string(more)
		}
	}
	return s
}
