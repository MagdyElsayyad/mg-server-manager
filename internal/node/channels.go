package node

import (
	"strings"

	"servergate/internal/alerts"
	"servergate/internal/store"
)

// viewAlerts is what the panel gets of the alert settings: for each secret, only whether
// there is one.
func viewAlerts(a store.AlertSettings) alertView {
	return alertView{AlertSettings: a, SMTPHasPass: a.SMTPPass != "",
		TelegramHasToken: a.TelegramToken != "", NtfyHasToken: a.NtfyToken != ""}
}

// channelError is a mistake in the Telegram or ntfy settings, for the person to fix.
type channelError string

func (e channelError) Error() string { return string(e) }

// keepTokens fills in the tokens the panel left empty because they did not change, and
// checks the result. Emptying the chat ID or the topic URL also drops its token.
func keepTokens(in *store.AlertSettings, old store.AlertSettings, forgetNtfy bool) error {
	for _, s := range []*string{&in.TelegramToken, &in.TelegramChat, &in.NtfyURL, &in.NtfyToken} {
		*s = strings.TrimSpace(*s)
	}
	if in.TelegramToken == "" && in.TelegramChat != "" {
		in.TelegramToken = old.TelegramToken
	}
	if in.NtfyToken == "" && in.NtfyURL != "" && old.NtfyToken != "" && !forgetNtfy {
		// A token goes only to the server it was entered for.
		if !alerts.SameNtfyServer(in.NtfyURL, old.NtfyURL) {
			return channelError(`the ntfy server changed: enter its access token, or tick "Forget the saved token"`)
		}
		in.NtfyToken = old.NtfyToken
	}
	if err := alerts.CheckChannels(*in); err != nil {
		return channelError(err.Error())
	}
	return nil
}
