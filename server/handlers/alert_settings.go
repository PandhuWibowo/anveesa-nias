package handlers

// Old "Settings › Alert channels" storage. The page is gone: channels now live
// in Notifications (targets + rules). This file only reads the old settings
// rows so MigrateAlertSettingsToNotifications can copy them over once.

import (
	"encoding/json"
	"fmt"

	appdb "github.com/anveesa/nias/db"
)

// ── Public API types (used by HTTP layer) ─────────────────────────────────────

type AlertChannelConfig struct {
	Telegram AlertTelegramConfig `json:"telegram"`
	Discord  AlertDiscordConfig  `json:"discord"`
	Slack    AlertSlackConfig    `json:"slack"`
	Webhook  AlertWebhookConfig  `json:"webhook"`
}

type AlertTelegramConfig struct {
	Enabled bool                  `json:"enabled"`
	Targets []AlertTelegramTarget `json:"targets"`
}

type AlertTelegramTarget struct {
	Name                string `json:"name"`
	BotToken            string `json:"bot_token"`
	ChatID              string `json:"chat_id"`
	TopicID             string `json:"topic_id"`
	DisableNotification bool   `json:"disable_notification"`
}

type AlertDiscordConfig struct {
	Enabled bool                 `json:"enabled"`
	Targets []AlertDiscordTarget `json:"targets"`
}

type AlertDiscordTarget struct {
	Name       string `json:"name"`
	WebhookURL string `json:"webhook_url"`
	Username   string `json:"username"`
	AvatarURL  string `json:"avatar_url"`
	FooterText string `json:"footer_text"`
}

type AlertSlackConfig struct {
	Enabled bool               `json:"enabled"`
	Targets []AlertSlackTarget `json:"targets"`
}

type AlertSlackTarget struct {
	Name       string `json:"name"`
	WebhookURL string `json:"webhook_url"`
	Channel    string `json:"channel"`
	Username   string `json:"username"`
	IconEmoji  string `json:"icon_emoji"`
}

type AlertWebhookConfig struct {
	Enabled    bool   `json:"enabled"`
	URL        string `json:"url"`
	AuthHeader string `json:"auth_header"`
}

// ── Stored types (persisted in settings table with encrypted secrets) ─────────

type alertTelegramStored struct {
	Enabled bool                        `json:"enabled"`
	Targets []alertTelegramTargetStored `json:"targets"`
}

type alertTelegramTargetStored struct {
	Name                string `json:"name"`
	BotTokenEnc         string `json:"bot_token_enc"`
	ChatID              string `json:"chat_id"`
	TopicID             string `json:"topic_id"`
	DisableNotification bool   `json:"disable_notification"`
}

type alertDiscordStored struct {
	Enabled bool                        `json:"enabled"`
	Targets []alertDiscordTargetStored  `json:"targets"`
}

type alertDiscordTargetStored struct {
	Name          string `json:"name"`
	WebhookURLEnc string `json:"webhook_url_enc"`
	Username      string `json:"username"`
	AvatarURL     string `json:"avatar_url"`
	FooterText    string `json:"footer_text"`
}

type alertSlackStored struct {
	Enabled bool                     `json:"enabled"`
	Targets []alertSlackTargetStored `json:"targets"`
}

type alertSlackTargetStored struct {
	Name          string `json:"name"`
	WebhookURLEnc string `json:"webhook_url_enc"`
	Channel       string `json:"channel"`
	Username      string `json:"username"`
	IconEmoji     string `json:"icon_emoji"`
}

type alertWebhookStored struct {
	Enabled       bool   `json:"enabled"`
	URLEnc        string `json:"url_enc"`
	AuthHeaderEnc string `json:"auth_header_enc"`
}

// ReadAlertSettings returns decrypted configs for internal use (scheduler, infra alerts, etc.).
func ReadAlertSettings() AlertChannelConfig {
	var tg alertTelegramStored
	loadAlertSetting("alert_telegram", &tg)
	var dc alertDiscordStored
	loadAlertSetting("alert_discord", &dc)
	var sl alertSlackStored
	loadAlertSetting("alert_slack", &sl)
	var wh alertWebhookStored
	loadAlertSetting("alert_webhook", &wh)

	tgTargets := make([]AlertTelegramTarget, 0, len(tg.Targets))
	for _, t := range tg.Targets {
		botToken, _ := decryptCredential(t.BotTokenEnc)
		tgTargets = append(tgTargets, AlertTelegramTarget{
			Name:                t.Name,
			BotToken:            botToken,
			ChatID:              t.ChatID,
			TopicID:             t.TopicID,
			DisableNotification: t.DisableNotification,
		})
	}

	dcTargets := make([]AlertDiscordTarget, 0, len(dc.Targets))
	for _, t := range dc.Targets {
		u, _ := decryptCredential(t.WebhookURLEnc)
		dcTargets = append(dcTargets, AlertDiscordTarget{
			Name: t.Name, WebhookURL: u,
			Username: t.Username, AvatarURL: t.AvatarURL, FooterText: t.FooterText,
		})
	}

	slTargets := make([]AlertSlackTarget, 0, len(sl.Targets))
	for _, t := range sl.Targets {
		u, _ := decryptCredential(t.WebhookURLEnc)
		slTargets = append(slTargets, AlertSlackTarget{
			Name: t.Name, WebhookURL: u,
			Channel: t.Channel, Username: t.Username, IconEmoji: t.IconEmoji,
		})
	}

	webhookURL, _ := decryptCredential(wh.URLEnc)
	authHeader, _ := decryptCredential(wh.AuthHeaderEnc)

	return AlertChannelConfig{
		Telegram: AlertTelegramConfig{Enabled: tg.Enabled, Targets: tgTargets},
		Discord:  AlertDiscordConfig{Enabled: dc.Enabled, Targets: dcTargets},
		Slack:    AlertSlackConfig{Enabled: sl.Enabled, Targets: slTargets},
		Webhook:  AlertWebhookConfig{Enabled: wh.Enabled, URL: webhookURL, AuthHeader: authHeader},
	}
}

// ── DB helpers ────────────────────────────────────────────────────────────────

func loadAlertSetting(key string, dest any) {
	var raw string
	err := appdb.DB.QueryRow(appdb.ConvertQuery(`SELECT value FROM settings WHERE key = ?`), key).Scan(&raw)
	if err != nil {
		// ErrNoRows is normal — key simply hasn't been saved yet
		if err.Error() != "sql: no rows in result set" {
			fmt.Printf("[alert_settings] load error key=%s: %v\n", key, err)
		}
		return
	}
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), dest); err != nil {
			fmt.Printf("[alert_settings] unmarshal error key=%s: %v\n", key, err)
		}
	}
}
