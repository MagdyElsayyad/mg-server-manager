package alerts

// What the Telegram bot needs of the Bot API (package tgbot), and the button it adds
// under a disk alert.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"sync"
)

// BotError is Telegram's refusal of a call.
type BotError struct {
	Status int
	msg    string
}

func (e *BotError) Error() string { return e.msg }

// maxBotAnswer holds far more than the updates one getUpdates may ask for.
const maxBotAnswer = 4 << 20

// BotCall calls a Bot API method and decodes its "result" into out, which may be nil.
// ctx sets the time limit: a long poll outlasts the limit of the other messages.
// Its errors never hold the token, which is part of the address.
func BotCall(ctx context.Context, token, method string, params, out any) error {
	if !telegramTokenRe.MatchString(token) {
		return errors.New("the Telegram bot token is not valid")
	}
	body, err := json.Marshal(params)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, telegramAPI+"/bot"+token+"/"+method, bytes.NewReader(body))
	if err != nil {
		return errors.New(reason(err, token))
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := channelClient.Do(req)
	if err != nil {
		return errors.New(reason(err, token))
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBotAnswer+1))
	if err != nil {
		return errors.New(reason(err, token))
	}
	if len(b) > maxBotAnswer {
		return errors.New("Telegram's answer is too large to read")
	}
	var r struct {
		OK          bool            `json:"ok"`
		Description string          `json:"description"`
		Result      json.RawMessage `json:"result"`
	}
	_ = json.Unmarshal(b, &r)
	if !r.OK || resp.StatusCode != http.StatusOK {
		return &BotError{Status: resp.StatusCode, msg: said(r.Description, resp.StatusCode, token)}
	}
	if out != nil {
		return json.Unmarshal(r.Result, out)
	}
	return nil
}

// ChatID is the number of a private chat. A group's number is negative and a channel
// may be a name: there anyone could press a button, so the bot does not answer there.
func ChatID(chat string) (int64, bool) {
	n, err := strconv.ParseInt(chat, 10, 64)
	return n, err == nil && n > 0
}

var buttons struct {
	sync.RWMutex
	fn func(chat string, e Event) any
}

// SetTelegramButtons lets the bot put buttons under a Telegram alert: fn returns the
// message's reply_markup, or nil for none.
func SetTelegramButtons(fn func(chat string, e Event) any) {
	buttons.Lock()
	buttons.fn = fn
	buttons.Unlock()
}

func telegramButtons(chat string, e Event) any {
	buttons.RLock()
	fn := buttons.fn
	buttons.RUnlock()
	if fn == nil {
		return nil
	}
	return fn(chat, e)
}
