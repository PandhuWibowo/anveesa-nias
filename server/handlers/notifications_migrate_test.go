package handlers

import (
	"encoding/json"
	"testing"

	appdb "github.com/anveesa/nias/db"
)

// Channels from the old Settings › Alert channels page become notification
// targets with a rule for Laravel failed-job alerts, exactly once.
func TestMigrateAlertSettingsToNotifications(t *testing.T) {
	initAccessTestDB(t)
	SetEncryptionKey("0123456789abcdef0123456789abcdef")

	tok, _ := encryptCredential("123:bot-token")
	hook, _ := encryptCredential("https://hooks.slack.test/x")
	put := func(key string, v any) {
		b, _ := json.Marshal(v)
		if _, err := appdb.DB.Exec(appdb.ConvertQuery(`INSERT INTO settings (key, value) VALUES (?, ?)`), key, string(b)); err != nil {
			t.Fatal(err)
		}
	}
	put("alert_telegram", alertTelegramStored{Enabled: true, Targets: []alertTelegramTargetStored{{Name: "Ops", BotTokenEnc: tok, ChatID: "-100", TopicID: "7"}}})
	put("alert_slack", alertSlackStored{Enabled: false, Targets: []alertSlackTargetStored{{Name: "Dev", WebhookURLEnc: hook, Channel: "#dev"}}})

	MigrateAlertSettingsToNotifications()
	MigrateAlertSettingsToNotifications() // second run must not duplicate

	var targets, rules, active int
	appdb.DB.QueryRow(`SELECT COUNT(*) FROM notification_targets`).Scan(&targets)
	appdb.DB.QueryRow(appdb.ConvertQuery(`SELECT COUNT(*) FROM notification_rules WHERE event_type = ?`), failedJobEventType).Scan(&rules)
	appdb.DB.QueryRow(`SELECT COUNT(*) FROM notification_targets WHERE is_active = 1`).Scan(&active)
	if targets != 2 || rules != 2 || active != 1 {
		t.Fatalf("targets=%d rules=%d active=%d, want 2/2/1", targets, rules, active)
	}
	var cfg, secretEnc string
	appdb.DB.QueryRow(appdb.ConvertQuery(`SELECT config_json, secret_enc FROM notification_targets WHERE type = ?`), "telegram").Scan(&cfg, &secretEnc)
	if secret, _ := decryptCredential(secretEnc); secret != "123:bot-token" {
		t.Fatalf("telegram token not carried over: %q", secret)
	}
	var conf map[string]any
	json.Unmarshal([]byte(cfg), &conf)
	if conf["chat_id"] != "-100" || conf["topic_id"] != "7" {
		t.Fatalf("telegram config: %v", conf)
	}
	if !hasActiveNotificationRule(failedJobEventType) {
		t.Fatalf("an active failed-job rule should exist")
	}
}
