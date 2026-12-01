package handlers

import (
	"encoding/json"
	"log"
	"strings"
	"time"

	appdb "github.com/anveesa/nias/db"
)

// alertsMigratedKey marks (in the settings table) that the old Alert Settings
// channels were copied into Notifications.
const alertsMigratedKey = "alerts_migrated_to_notifications"

// MigrateAlertSettingsToNotifications copies the channels configured on the
// old Settings › Alert channels page (Telegram, Discord, Slack, webhook) into
// notification targets, each with a rule for Laravel failed-job alerts — the
// only feature that sent through them. It runs once at startup; the old
// settings rows are left in place untouched.
func MigrateAlertSettingsToNotifications() {
	var done string
	if appdb.DB.QueryRow(appdb.ConvertQuery(`SELECT value FROM settings WHERE key = ?`), alertsMigratedKey).Scan(&done) == nil && done != "" {
		return
	}
	cfg := ReadAlertSettings()
	now := time.Now().UTC().Format("2006-01-02 15:04:05")
	created := 0

	add := func(name, typ string, enabled bool, config map[string]any, secret, secondary string) {
		if strings.TrimSpace(secret) == "" {
			return
		}
		secretEnc, err := encryptCredential(secret)
		if err != nil {
			return
		}
		secondaryEnc := ""
		if secondary != "" {
			if secondaryEnc, err = encryptCredential(secondary); err != nil {
				return
			}
		}
		if strings.TrimSpace(name) == "" {
			name = strings.ToUpper(typ[:1]) + typ[1:]
		}
		configJSON, _ := json.Marshal(config)
		targetID, err := insertRowReturningID(appdb.ConvertQuery(`
			INSERT INTO notification_targets
				(name, type, description, config_json, secret_enc, secondary_secret_enc, is_active, created_by, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, 0, ?, ?)`),
			name, typ, "Moved from Settings › Alert channels", string(configJSON), secretEnc, secondaryEnc, boolToInt(enabled), now, now)
		if err != nil {
			log.Printf("[notifications] migrate alert channel %q: %v", name, err)
			return
		}
		_, err = insertRowReturningID(appdb.ConvertQuery(`
			INSERT INTO notification_rules
				(name, description, event_type, severity, entity_type, connection_id, actor_user_id, title_template, message_template, target_id, is_active, created_by, created_at, updated_at)
			VALUES (?, ?, ?, '', '', 0, 0, '', '', ?, ?, 0, ?, ?)`),
			"Laravel failed jobs → "+name, "Moved from Settings › Alert channels", failedJobEventType, targetID, boolToInt(enabled), now, now)
		if err != nil {
			log.Printf("[notifications] migrate alert rule for %q: %v", name, err)
			return
		}
		created++
	}

	for _, t := range cfg.Telegram.Targets {
		conf := map[string]any{"chat_id": t.ChatID, "disable_notification": t.DisableNotification}
		if t.TopicID != "" {
			conf["topic_id"] = t.TopicID
		}
		add(t.Name, "telegram", cfg.Telegram.Enabled, conf, t.BotToken, "")
	}
	for _, t := range cfg.Discord.Targets {
		conf := map[string]any{}
		if t.Username != "" {
			conf["username"] = t.Username
		}
		if t.AvatarURL != "" {
			conf["avatar_url"] = t.AvatarURL
		}
		if t.FooterText != "" {
			conf["footer_text"] = t.FooterText
		}
		add(t.Name, "discord", cfg.Discord.Enabled, conf, t.WebhookURL, "")
	}
	for _, t := range cfg.Slack.Targets {
		conf := map[string]any{}
		for k, v := range map[string]string{"channel": t.Channel, "username": t.Username, "icon_emoji": t.IconEmoji} {
			if v != "" {
				conf[k] = v
			}
		}
		add(t.Name, "slack", cfg.Slack.Enabled, conf, t.WebhookURL, "")
	}
	if cfg.Webhook.URL != "" {
		conf := map[string]any{}
		if cfg.Webhook.AuthHeader != "" {
			conf["headers"] = map[string]string{"Authorization": cfg.Webhook.AuthHeader}
		}
		add("Webhook", "webhook", cfg.Webhook.Enabled, conf, cfg.Webhook.URL, "")
	}

	_, _ = appdb.DB.Exec(appdb.ConvertQuery(`DELETE FROM settings WHERE key = ?`), alertsMigratedKey)
	_, _ = appdb.DB.Exec(appdb.ConvertQuery(`INSERT INTO settings (key, value) VALUES (?, ?)`), alertsMigratedKey, now)
	if created > 0 {
		log.Printf("[notifications] moved %d alert channel(s) from Alert Settings into Notifications", created)
	}
}
