// Package db manages the internal database store for connections and users.
package db

import (
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/anveesa/nias/config"
	"github.com/go-sql-driver/mysql"
	_ "github.com/lib/pq"
	_ "github.com/mattn/go-sqlite3"
	"golang.org/x/crypto/bcrypt"
)

var DB *sql.DB
var dbDriver string

func Init(cfg *config.Config) error {
	var db *sql.DB
	var err error

	dbDriver = cfg.DBDriver

	switch cfg.DBDriver {
	case "sqlite":
		db, err = sql.Open("sqlite3", cfg.DBURL)
		if err != nil {
			return fmt.Errorf("open sqlite: %w", err)
		}

		db.SetMaxOpenConns(1)
		db.SetMaxIdleConns(1)
		db.SetConnMaxLifetime(0)

		if err := db.Ping(); err != nil {
			return fmt.Errorf("ping sqlite: %w", err)
		}

	case "postgres":
		// PostgreSQL (including AWS RDS PostgreSQL)
		db, err = sql.Open("postgres", cfg.DBURL)
		if err != nil {
			return fmt.Errorf("open postgres: %w", err)
		}

		// Configure connection pool for PostgreSQL
		db.SetMaxOpenConns(25)
		db.SetMaxIdleConns(5)
		db.SetConnMaxLifetime(5 * time.Minute)

		// Test connection
		if err := db.Ping(); err != nil {
			return fmt.Errorf("ping postgres: %w", err)
		}

	case "mysql":
		// MySQL/MariaDB (including AWS RDS MySQL/MariaDB)
		// Register TLS config if SSL is enabled
		if cfg.DBSSLMode != "disable" && cfg.DBSSLRootCert != "" {
			if err := registerMySQLTLS(cfg.DBSSLRootCert); err != nil {
				return fmt.Errorf("register MySQL TLS: %w", err)
			}
		}

		db, err = sql.Open("mysql", cfg.DBURL)
		if err != nil {
			return fmt.Errorf("open mysql: %w", err)
		}

		// Configure connection pool for MySQL
		db.SetMaxOpenConns(25)
		db.SetMaxIdleConns(5)
		db.SetConnMaxLifetime(3 * time.Minute)

		// Test connection
		if err := db.Ping(); err != nil {
			return fmt.Errorf("ping mysql: %w", err)
		}

	default:
		return fmt.Errorf("unsupported database driver: %s", cfg.DBDriver)
	}

	DB = db
	if err := migrate(); err != nil {
		return err
	}
	return seedDefaultAdmin()
}

// registerMySQLTLS registers TLS configuration for MySQL (for RDS SSL)
func registerMySQLTLS(certPath string) error {
	rootCertPool := x509.NewCertPool()
	pem, err := os.ReadFile(certPath)
	if err != nil {
		return fmt.Errorf("read cert file: %w", err)
	}
	if ok := rootCertPool.AppendCertsFromPEM(pem); !ok {
		return fmt.Errorf("failed to append PEM")
	}

	return mysql.RegisterTLSConfig("custom", &tls.Config{
		RootCAs: rootCertPool,
	})
}

// IsPostgreSQL returns true if using PostgreSQL
func IsPostgreSQL() bool {
	return dbDriver == "postgres"
}

// IsMySQL returns true if using MySQL/MariaDB
func IsMySQL() bool {
	return dbDriver == "mysql"
}

// ConvertQuery converts SQLite ? placeholders to PostgreSQL/MySQL $1, $2, ... if needed
func ConvertQuery(query string) string {
	if !IsPostgreSQL() && !IsMySQL() {
		return query // SQLite uses ?, no conversion needed
	}

	// Handle INSERT OR IGNORE (SQLite-specific)
	hasInsertOrIgnore := strings.Contains(query, "INSERT OR IGNORE")
	if hasInsertOrIgnore {
		query = strings.Replace(query, "INSERT OR IGNORE", "INSERT", 1)
	}

	// Convert ? to $1, $2, $3, etc.
	var buf strings.Builder
	buf.Grow(len(query))
	paramCount := 1
	inQuote := false
	quoteChar := byte(0)

	for i := 0; i < len(query); i++ {
		ch := query[i]

		// Track if we're inside a string literal
		if (ch == '\'' || ch == '"') && (i == 0 || query[i-1] != '\\') {
			if !inQuote {
				inQuote = true
				quoteChar = ch
			} else if ch == quoteChar {
				inQuote = false
			}
		}

		// Only replace ? outside of string literals
		if ch == '?' && !inQuote {
			buf.WriteByte('$')
			buf.WriteString(strconv.Itoa(paramCount))
			paramCount++
		} else {
			buf.WriteByte(ch)
		}
	}
	result := buf.String()

	// Add ON CONFLICT DO NOTHING for PostgreSQL/MySQL if original had INSERT OR IGNORE
	if hasInsertOrIgnore && (IsPostgreSQL() || IsMySQL()) {
		result += " ON CONFLICT DO NOTHING"
	}

	return result
}

// convertSQL converts SQLite SQL to PostgreSQL/MySQL SQL if needed
func convertSQL(stmt string) string {
	if IsPostgreSQL() {
		// PostgreSQL conversions
		stmt = strings.ReplaceAll(stmt, "INTEGER PRIMARY KEY AUTOINCREMENT", "SERIAL PRIMARY KEY")
		stmt = strings.ReplaceAll(stmt, "AUTOINCREMENT", "")
		stmt = strings.ReplaceAll(stmt, "DATETIME", "TIMESTAMP")

		// Handle INSERT OR IGNORE for migrations
		if strings.Contains(stmt, "INSERT OR IGNORE") {
			// Convert to INSERT ... ON CONFLICT DO NOTHING
			// For roles table, add unique constraint handling
			stmt = strings.Replace(stmt, "INSERT OR IGNORE", "INSERT", 1)
			if strings.Contains(stmt, "INTO roles") {
				// Add ON CONFLICT for roles table (unique on name)
				stmt = strings.TrimSuffix(stmt, ";")
				stmt += " ON CONFLICT (name) DO NOTHING"
			} else {
				// Generic ON CONFLICT for other tables
				stmt += " ON CONFLICT DO NOTHING"
			}
		}

		// Handle ON DELETE CASCADE for foreign keys
		// PostgreSQL is stricter about REFERENCES syntax
		return stmt

	} else if IsMySQL() {
		// MySQL/MariaDB conversions (for RDS MySQL/MariaDB)
		stmt = strings.ReplaceAll(stmt, "INTEGER PRIMARY KEY AUTOINCREMENT", "INT PRIMARY KEY AUTO_INCREMENT")
		stmt = strings.ReplaceAll(stmt, "AUTOINCREMENT", "AUTO_INCREMENT")
		stmt = strings.ReplaceAll(stmt, "DATETIME", "DATETIME")

		// Handle INSERT OR IGNORE for MySQL
		if strings.Contains(stmt, "INSERT OR IGNORE") {
			stmt = strings.Replace(stmt, "INSERT OR IGNORE", "INSERT IGNORE", 1)
		}

		// MySQL uses different check constraint syntax (5.7 doesn't support CHECK)
		// For compatibility, we'll keep CHECK but it may be ignored in older MySQL
		return stmt
	}

	// SQLite - no conversion needed
	return stmt
}

func migrate() error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS users (
			id         INTEGER PRIMARY KEY AUTOINCREMENT,
			username   TEXT UNIQUE NOT NULL,
			password   TEXT NOT NULL,
			role       TEXT NOT NULL DEFAULT 'user',
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS connections (
			id         INTEGER PRIMARY KEY AUTOINCREMENT,
			name       TEXT NOT NULL,
			driver     TEXT NOT NULL,
			host       TEXT,
			port       INTEGER,
			database   TEXT NOT NULL,
			username   TEXT,
			password   TEXT,
			ssl        INTEGER DEFAULT 0,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS query_history (
			id          INTEGER PRIMARY KEY AUTOINCREMENT,
			conn_id     INTEGER NOT NULL,
			sql         TEXT NOT NULL,
			duration_ms INTEGER NOT NULL DEFAULT 0,
			row_count   INTEGER NOT NULL DEFAULT 0,
			error       TEXT,
			executed_at DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_query_history_conn ON query_history(conn_id, executed_at DESC)`,
		`ALTER TABLE connections ADD COLUMN tags TEXT DEFAULT ''`,
		`ALTER TABLE connections ADD COLUMN ssh_host TEXT DEFAULT ''`,
		`ALTER TABLE connections ADD COLUMN ssh_port INTEGER DEFAULT 22`,
		`ALTER TABLE connections ADD COLUMN ssh_user TEXT DEFAULT ''`,
		`ALTER TABLE connections ADD COLUMN ssh_password TEXT DEFAULT ''`,
		`ALTER TABLE connections ADD COLUMN ssh_key TEXT DEFAULT ''`,
		`CREATE TABLE IF NOT EXISTS audit_log (
			id          INTEGER PRIMARY KEY AUTOINCREMENT,
			event_type  TEXT NOT NULL DEFAULT 'query_execution',
			action      TEXT NOT NULL DEFAULT '',
			target      TEXT NOT NULL DEFAULT '',
			details     TEXT NOT NULL DEFAULT '',
			username    TEXT NOT NULL DEFAULT '',
			conn_id     INTEGER,
			conn_name   TEXT NOT NULL DEFAULT '',
			sql         TEXT NOT NULL,
			duration_ms INTEGER NOT NULL DEFAULT 0,
			row_count   INTEGER NOT NULL DEFAULT 0,
			error       TEXT DEFAULT '',
			executed_at DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`ALTER TABLE audit_log ADD COLUMN event_type TEXT NOT NULL DEFAULT 'query_execution'`,
		`ALTER TABLE audit_log ADD COLUMN action TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE audit_log ADD COLUMN target TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE audit_log ADD COLUMN details TEXT NOT NULL DEFAULT ''`,
		`CREATE INDEX IF NOT EXISTS idx_audit_log_time ON audit_log(executed_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_audit_log_type_time ON audit_log(event_type, executed_at DESC)`,
		`CREATE TABLE IF NOT EXISTS schedules (
			id              INTEGER PRIMARY KEY AUTOINCREMENT,
			name            TEXT NOT NULL,
			conn_id         INTEGER NOT NULL,
			sql             TEXT NOT NULL,
			kind            TEXT NOT NULL DEFAULT 'query',
			ai_prompt       TEXT NOT NULL DEFAULT '',
			created_by      INTEGER NOT NULL DEFAULT 0,
			interval_min    INTEGER NOT NULL DEFAULT 60,
			alert_condition TEXT DEFAULT '',
			alert_threshold REAL DEFAULT 0,
			enabled         INTEGER NOT NULL DEFAULT 1,
			last_run_at     DATETIME,
			next_run_at     DATETIME,
			created_at      DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS schedule_runs (
			id          INTEGER PRIMARY KEY AUTOINCREMENT,
			schedule_id INTEGER NOT NULL,
			row_count   INTEGER DEFAULT 0,
			summary     TEXT DEFAULT '',
			error       TEXT DEFAULT '',
			alerted     INTEGER DEFAULT 0,
			ran_at      DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS notifications (
			id         INTEGER PRIMARY KEY AUTOINCREMENT,
			type       TEXT NOT NULL DEFAULT 'info',
			title      TEXT NOT NULL,
			message    TEXT NOT NULL,
			read       INTEGER DEFAULT 0,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS notification_events (
			id             INTEGER PRIMARY KEY AUTOINCREMENT,
			event_type     TEXT NOT NULL DEFAULT '',
			category       TEXT NOT NULL DEFAULT 'system',
			severity       TEXT NOT NULL DEFAULT 'info',
			title          TEXT NOT NULL DEFAULT '',
			message        TEXT NOT NULL DEFAULT '',
			entity_type    TEXT NOT NULL DEFAULT '',
			entity_id      INTEGER NOT NULL DEFAULT 0,
			connection_id  INTEGER NOT NULL DEFAULT 0,
			actor_user_id  INTEGER NOT NULL DEFAULT 0,
			payload        TEXT NOT NULL DEFAULT '{}',
			created_at     DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`ALTER TABLE notifications ADD COLUMN event_id INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE notifications ADD COLUMN target_user_id INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE notifications ADD COLUMN event_type TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE notifications ADD COLUMN severity TEXT NOT NULL DEFAULT 'info'`,
		`ALTER TABLE notifications ADD COLUMN entity_type TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE notifications ADD COLUMN entity_id INTEGER NOT NULL DEFAULT 0`,
		`CREATE INDEX IF NOT EXISTS idx_notifications_target_read ON notifications(target_user_id, read, created_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_notifications_event ON notifications(event_id)`,
		`CREATE TABLE IF NOT EXISTS notification_targets (
			id          INTEGER PRIMARY KEY AUTOINCREMENT,
			name        TEXT NOT NULL,
			type        TEXT NOT NULL,
			description TEXT NOT NULL DEFAULT '',
			config_json TEXT NOT NULL DEFAULT '{}',
			secret_enc  TEXT NOT NULL DEFAULT '',
			secondary_secret_enc TEXT NOT NULL DEFAULT '',
			is_active   INTEGER NOT NULL DEFAULT 1,
			created_by  INTEGER NOT NULL DEFAULT 0,
			created_at  DATETIME DEFAULT CURRENT_TIMESTAMP,
			updated_at  DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`ALTER TABLE notification_targets ADD COLUMN secondary_secret_enc TEXT NOT NULL DEFAULT ''`,
		`CREATE TABLE IF NOT EXISTS notification_rules (
			id             INTEGER PRIMARY KEY AUTOINCREMENT,
			name           TEXT NOT NULL,
			description    TEXT NOT NULL DEFAULT '',
			event_type     TEXT NOT NULL DEFAULT '*',
			severity       TEXT NOT NULL DEFAULT '',
			entity_type    TEXT NOT NULL DEFAULT '',
			connection_id  INTEGER NOT NULL DEFAULT 0,
			actor_user_id  INTEGER NOT NULL DEFAULT 0,
			title_template TEXT NOT NULL DEFAULT '',
			message_template TEXT NOT NULL DEFAULT '',
			target_id      INTEGER NOT NULL DEFAULT 0,
			is_active      INTEGER NOT NULL DEFAULT 1,
			created_by     INTEGER NOT NULL DEFAULT 0,
			created_at     DATETIME DEFAULT CURRENT_TIMESTAMP,
			updated_at     DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`ALTER TABLE notification_rules ADD COLUMN entity_type TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE notification_rules ADD COLUMN actor_user_id INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE notification_rules ADD COLUMN title_template TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE notification_rules ADD COLUMN message_template TEXT NOT NULL DEFAULT ''`,
		`CREATE INDEX IF NOT EXISTS idx_notification_rules_match ON notification_rules(is_active, event_type, connection_id)`,
		`CREATE TABLE IF NOT EXISTS notification_deliveries (
			id                 INTEGER PRIMARY KEY AUTOINCREMENT,
			event_id           INTEGER NOT NULL,
			target_id          INTEGER NOT NULL,
			channel            TEXT NOT NULL,
			status             TEXT NOT NULL DEFAULT 'pending',
			attempts           INTEGER NOT NULL DEFAULT 0,
			last_error         TEXT NOT NULL DEFAULT '',
			last_response_code INTEGER NOT NULL DEFAULT 0,
			payload_json       TEXT NOT NULL DEFAULT '{}',
			next_attempt_at    DATETIME DEFAULT CURRENT_TIMESTAMP,
			last_attempt_at    DATETIME DEFAULT NULL,
			created_at         DATETIME DEFAULT CURRENT_TIMESTAMP,
			updated_at         DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_notification_deliveries_pending ON notification_deliveries(status, next_attempt_at, created_at)`,
		`CREATE INDEX IF NOT EXISTS idx_notification_deliveries_event ON notification_deliveries(event_id, created_at DESC)`,
		`CREATE TABLE IF NOT EXISTS laravel_queue_profiles (
			id            INTEGER PRIMARY KEY AUTOINCREMENT,
			conn_id       INTEGER NOT NULL,
			environment   TEXT NOT NULL DEFAULT 'default',
			settings_json TEXT NOT NULL DEFAULT '{}',
			created_by    INTEGER NOT NULL DEFAULT 0,
			updated_by    INTEGER NOT NULL DEFAULT 0,
			created_at    DATETIME DEFAULT CURRENT_TIMESTAMP,
			updated_at    DATETIME DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(conn_id, environment)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_laravel_queue_profiles_conn ON laravel_queue_profiles(conn_id, environment)`,
		`CREATE TABLE IF NOT EXISTS laravel_queue_audit (
			id             INTEGER PRIMARY KEY AUTOINCREMENT,
			conn_id        INTEGER NOT NULL DEFAULT 0,
			failed_conn_id INTEGER NOT NULL DEFAULT 0,
			user_id        INTEGER NOT NULL DEFAULT 0,
			username       TEXT NOT NULL DEFAULT '',
			action         TEXT NOT NULL DEFAULT '',
			queue          TEXT NOT NULL DEFAULT '',
			target_queue   TEXT NOT NULL DEFAULT '',
			job_uuid       TEXT NOT NULL DEFAULT '',
			failed_job_id  INTEGER NOT NULL DEFAULT 0,
			payload_edited INTEGER NOT NULL DEFAULT 0,
			status         TEXT NOT NULL DEFAULT 'success',
			error          TEXT NOT NULL DEFAULT '',
			details_json   TEXT NOT NULL DEFAULT '{}',
			created_at     DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_laravel_queue_audit_conn_time ON laravel_queue_audit(conn_id, created_at DESC)`,
		`CREATE TABLE IF NOT EXISTS laravel_queue_quarantine (
			id             INTEGER PRIMARY KEY AUTOINCREMENT,
			conn_id        INTEGER NOT NULL DEFAULT 0,
			failed_conn_id INTEGER NOT NULL DEFAULT 0,
			failed_job_id  INTEGER NOT NULL DEFAULT 0,
			uuid           TEXT NOT NULL DEFAULT '',
			queue          TEXT NOT NULL DEFAULT '',
			job_name       TEXT NOT NULL DEFAULT '',
			payload        TEXT NOT NULL DEFAULT '',
			exception      TEXT NOT NULL DEFAULT '',
			reason         TEXT NOT NULL DEFAULT '',
			status         TEXT NOT NULL DEFAULT 'quarantined',
			created_by     INTEGER NOT NULL DEFAULT 0,
			created_at     DATETIME DEFAULT CURRENT_TIMESTAMP,
			updated_at     DATETIME DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(conn_id, failed_conn_id, failed_job_id)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_laravel_queue_quarantine_conn ON laravel_queue_quarantine(conn_id, status, created_at DESC)`,
		`CREATE TABLE IF NOT EXISTS auth_sessions (
			id           INTEGER PRIMARY KEY AUTOINCREMENT,
			user_id      INTEGER NOT NULL,
			token_id     TEXT NOT NULL UNIQUE,
			ip_address   TEXT DEFAULT '',
			user_agent   TEXT DEFAULT '',
			last_seen_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			expires_at   DATETIME NOT NULL,
			revoked_at   DATETIME DEFAULT NULL,
			created_at   DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_auth_sessions_user ON auth_sessions(user_id, created_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_auth_sessions_token ON auth_sessions(token_id)`,
		`CREATE TABLE IF NOT EXISTS login_events (
			id             INTEGER PRIMARY KEY AUTOINCREMENT,
			user_id        INTEGER DEFAULT NULL,
			username       TEXT NOT NULL DEFAULT '',
			ip_address     TEXT DEFAULT '',
			user_agent     TEXT DEFAULT '',
			success        INTEGER NOT NULL DEFAULT 0,
			failure_reason TEXT DEFAULT '',
			created_at     DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_login_events_user_time ON login_events(user_id, created_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_login_events_username_time ON login_events(username, created_at DESC)`,
		`CREATE TABLE IF NOT EXISTS row_changes (
			id          INTEGER PRIMARY KEY AUTOINCREMENT,
			conn_id     INTEGER NOT NULL,
			database    TEXT DEFAULT '',
			table_name  TEXT NOT NULL,
			operation   TEXT NOT NULL,
			pk_column   TEXT DEFAULT '',
			pk_value    TEXT DEFAULT '',
			before_data TEXT DEFAULT '',
			after_data  TEXT DEFAULT '',
			username    TEXT DEFAULT '',
			changed_at  DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_row_changes_table ON row_changes(conn_id, table_name)`,
		`CREATE TABLE IF NOT EXISTS permissions (
			id       INTEGER PRIMARY KEY AUTOINCREMENT,
			user_id  INTEGER NOT NULL,
			conn_id  INTEGER NOT NULL DEFAULT -1,
			level    TEXT NOT NULL DEFAULT 'readonly',
			UNIQUE(user_id, conn_id)
		)`,
		`CREATE TABLE IF NOT EXISTS settings (
			key   TEXT PRIMARY KEY,
			value TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE TABLE IF NOT EXISTS user_ai_settings (
			id         INTEGER PRIMARY KEY AUTOINCREMENT,
			user_id    INTEGER NOT NULL UNIQUE REFERENCES users(id) ON DELETE CASCADE,
			api_key    TEXT NOT NULL DEFAULT '',
			base_url   TEXT NOT NULL DEFAULT 'https://api.openai.com/v1',
			model      TEXT NOT NULL DEFAULT 'gpt-4o-mini',
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_user_ai_settings_user_id ON user_ai_settings(user_id)`,
		`CREATE TABLE IF NOT EXISTS ai_reports (
			id           INTEGER PRIMARY KEY AUTOINCREMENT,
			user_id      INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			conn_id      INTEGER NOT NULL DEFAULT 0,
			title        TEXT NOT NULL DEFAULT '',
			question     TEXT NOT NULL DEFAULT '',
			summary      TEXT NOT NULL DEFAULT '',
			chart_type   TEXT NOT NULL DEFAULT 'table',
			sql_text     TEXT NOT NULL DEFAULT '',
			columns_json TEXT NOT NULL DEFAULT '[]',
			rows_json    TEXT NOT NULL DEFAULT '[]',
			report_cards TEXT NOT NULL DEFAULT '[]',
			follow_ups   TEXT NOT NULL DEFAULT '[]',
			created_at   DATETIME DEFAULT CURRENT_TIMESTAMP,
			updated_at   DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_ai_reports_user_time ON ai_reports(user_id, created_at DESC)`,
		`CREATE TABLE IF NOT EXISTS snippets (
			id          INTEGER PRIMARY KEY AUTOINCREMENT,
			name        TEXT NOT NULL,
			description TEXT DEFAULT '',
			sql         TEXT NOT NULL DEFAULT '',
			tags        TEXT DEFAULT '',
			created_at  DATETIME DEFAULT CURRENT_TIMESTAMP,
			updated_at  DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS saved_queries (
			id          INTEGER PRIMARY KEY AUTOINCREMENT,
			name        TEXT NOT NULL,
			conn_id     INTEGER,
			sql         TEXT NOT NULL,
			description TEXT DEFAULT '',
			created_at  DATETIME DEFAULT CURRENT_TIMESTAMP,
			updated_at  DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`ALTER TABLE saved_queries ADD COLUMN user_id INTEGER DEFAULT NULL`,
		`CREATE TABLE IF NOT EXISTS analytics_dashboards (
			id          INTEGER PRIMARY KEY AUTOINCREMENT,
			name        TEXT NOT NULL,
			description TEXT DEFAULT '',
			user_id     INTEGER DEFAULT NULL REFERENCES users(id) ON DELETE CASCADE,
			visibility  TEXT NOT NULL DEFAULT 'private',
			share_token TEXT DEFAULT '',
			presets_json TEXT DEFAULT '[]',
			default_preset TEXT DEFAULT '',
			created_at  DATETIME DEFAULT CURRENT_TIMESTAMP,
			updated_at  DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`ALTER TABLE analytics_dashboards ADD COLUMN visibility TEXT NOT NULL DEFAULT 'private'`,
		`ALTER TABLE analytics_dashboards ADD COLUMN share_token TEXT DEFAULT ''`,
		`ALTER TABLE analytics_dashboards ADD COLUMN presets_json TEXT DEFAULT '[]'`,
		`ALTER TABLE analytics_dashboards ADD COLUMN default_preset TEXT DEFAULT ''`,
		`CREATE INDEX IF NOT EXISTS idx_analytics_dashboards_visibility_owner ON analytics_dashboards(visibility, user_id)`,
		`CREATE INDEX IF NOT EXISTS idx_analytics_dashboards_share_token ON analytics_dashboards(share_token)`,
		`CREATE TABLE IF NOT EXISTS analytics_dashboard_access (
			id             INTEGER PRIMARY KEY AUTOINCREMENT,
			dashboard_id   INTEGER NOT NULL REFERENCES analytics_dashboards(id) ON DELETE CASCADE,
			user_id        INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			access_level   TEXT NOT NULL DEFAULT 'viewer',
			created_at     DATETIME DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(dashboard_id, user_id)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_analytics_dashboard_access_dash ON analytics_dashboard_access(dashboard_id, access_level)`,
		`CREATE INDEX IF NOT EXISTS idx_analytics_dashboard_access_user ON analytics_dashboard_access(user_id, dashboard_id)`,
		`CREATE TABLE IF NOT EXISTS analytics_dashboard_blocks (
			id             INTEGER PRIMARY KEY AUTOINCREMENT,
			dashboard_id   INTEGER NOT NULL REFERENCES analytics_dashboards(id) ON DELETE CASCADE,
			saved_query_id INTEGER NOT NULL REFERENCES saved_queries(id) ON DELETE CASCADE,
			title          TEXT DEFAULT '',
			chart_type     TEXT NOT NULL DEFAULT 'table',
			x_key          TEXT DEFAULT '',
			y_key          TEXT DEFAULT '',
			column_span    INTEGER DEFAULT 1,
			row_span       INTEGER DEFAULT 2,
			params_json    TEXT DEFAULT '[]',
			sort_order     INTEGER DEFAULT 0,
			created_at     DATETIME DEFAULT CURRENT_TIMESTAMP,
			updated_at     DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`ALTER TABLE analytics_dashboard_blocks ADD COLUMN column_span INTEGER DEFAULT 1`,
		`ALTER TABLE analytics_dashboard_blocks ADD COLUMN row_span INTEGER DEFAULT 2`,
		`ALTER TABLE analytics_dashboard_blocks ADD COLUMN params_json TEXT DEFAULT '[]'`,
		`CREATE INDEX IF NOT EXISTS idx_analytics_dashboards_user_time ON analytics_dashboards(user_id, updated_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_analytics_dashboard_blocks_dash_order ON analytics_dashboard_blocks(dashboard_id, sort_order ASC, id ASC)`,
		`ALTER TABLE schedules ADD COLUMN dashboard_id INTEGER DEFAULT 0`,
		`ALTER TABLE users ADD COLUMN totp_secret TEXT DEFAULT NULL`,
		`ALTER TABLE users ADD COLUMN totp_enabled INTEGER DEFAULT 0`,
		`ALTER TABLE users ADD COLUMN backup_codes TEXT DEFAULT NULL`,
		// Lets a specific user bypass org-wide MFA enforcement — set
		// automatically when an admin resets their MFA (so the account isn't
		// immediately walled off again before they've had a chance to
		// re-enroll), and clearable by an admin, or automatically once the
		// user sets MFA up again themselves.
		`ALTER TABLE users ADD COLUMN mfa_exempt INTEGER NOT NULL DEFAULT 0`,
		`CREATE TABLE IF NOT EXISTS connection_folders (
			id          INTEGER PRIMARY KEY AUTOINCREMENT,
			name        TEXT NOT NULL,
			parent_id   INTEGER DEFAULT NULL,
			owner_id    INTEGER DEFAULT 0,
			visibility  TEXT NOT NULL DEFAULT 'private',
			color       TEXT DEFAULT '#4f9cf9',
			sort_order  INTEGER DEFAULT 0,
			created_at  DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`ALTER TABLE connections ADD COLUMN folder_id INTEGER DEFAULT NULL`,
		`ALTER TABLE connections ADD COLUMN visibility TEXT NOT NULL DEFAULT 'shared'`,
		`ALTER TABLE connections ADD COLUMN owner_id INTEGER DEFAULT 0`,
		`ALTER TABLE connection_folders ADD COLUMN sort_order INTEGER DEFAULT 0`,
		`ALTER TABLE connection_folders ADD COLUMN owner_id INTEGER DEFAULT 0`,
		`ALTER TABLE connection_folders ADD COLUMN parent_id INTEGER DEFAULT NULL`,
		`ALTER TABLE connection_folders ADD COLUMN visibility TEXT NOT NULL DEFAULT 'private'`,
		`ALTER TABLE connection_folders ADD COLUMN color TEXT DEFAULT '#4f9cf9'`,

		// ── Phase 1: Enhanced Database Operation Permissions ──
		`ALTER TABLE permissions ADD COLUMN db_permissions TEXT DEFAULT '["select","insert","update","delete","create","alter","drop"]'`,
		`ALTER TABLE permissions ADD COLUMN database_filter TEXT DEFAULT ''`,
		`ALTER TABLE permissions ADD COLUMN is_active INTEGER DEFAULT 1`,
		`ALTER TABLE connections ADD COLUMN environment TEXT DEFAULT 'development'`,

		// ── Phase 2: Access Groups (Folder Extensions) ──
		`ALTER TABLE connection_folders ADD COLUMN role_restrict TEXT DEFAULT ''`,
		`ALTER TABLE connection_folders ADD COLUMN is_active INTEGER DEFAULT 1`,

		// Folder members (group membership)
		`CREATE TABLE IF NOT EXISTS folder_members (
			folder_id INTEGER NOT NULL REFERENCES connection_folders(id) ON DELETE CASCADE,
			user_id   INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			PRIMARY KEY (folder_id, user_id)
		)`,

		// Folder connections (connections in folders with permissions)
		`CREATE TABLE IF NOT EXISTS folder_connections (
			folder_id   INTEGER NOT NULL REFERENCES connection_folders(id) ON DELETE CASCADE,
			conn_id     INTEGER NOT NULL REFERENCES connections(id) ON DELETE CASCADE,
			permissions TEXT DEFAULT '["select","insert","update","delete","create","alter","drop"]',
			PRIMARY KEY (folder_id, conn_id)
		)`,

		// Direct user-connection assignments
		`CREATE TABLE IF NOT EXISTS user_connections (
			user_id     INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			conn_id     INTEGER NOT NULL REFERENCES connections(id) ON DELETE CASCADE,
			permissions TEXT DEFAULT '["select","insert","update","delete","create","alter","drop"]',
			PRIMARY KEY (user_id, conn_id)
		)`,

		// Per-user native DB credentials: lets a user connect to the target
		// database as their own DB login (native per-user enforcement) instead of
		// the connection's shared login. db_password is AES-encrypted at rest.
		`CREATE TABLE IF NOT EXISTS user_connection_credentials (
			user_id     INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			conn_id     INTEGER NOT NULL REFERENCES connections(id) ON DELETE CASCADE,
			db_username TEXT NOT NULL,
			db_password TEXT NOT NULL DEFAULT '',
			updated_at  DATETIME DEFAULT CURRENT_TIMESTAMP,
			PRIMARY KEY (user_id, conn_id)
		)`,
		// auth_mode: 'shared' (default, existing behaviour) or 'per_user'
		// (each user must supply their own DB login before they can query).
		`ALTER TABLE connections ADD COLUMN auth_mode TEXT DEFAULT 'shared'`,

		// ── Approval Workflows ──
		`CREATE TABLE IF NOT EXISTS approval_workflow (
			id                     INTEGER PRIMARY KEY AUTOINCREMENT,
			name                   TEXT NOT NULL UNIQUE,
			description            TEXT NOT NULL DEFAULT '',
			is_active              INTEGER NOT NULL DEFAULT 1,
			assign_all_groups      INTEGER NOT NULL DEFAULT 0,
			assign_all_connections INTEGER NOT NULL DEFAULT 0,
			created_at             DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at             DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS workflow_step (
			id                 INTEGER PRIMARY KEY AUTOINCREMENT,
			workflow_id        INTEGER NOT NULL REFERENCES approval_workflow(id) ON DELETE CASCADE,
			step_order         INTEGER NOT NULL DEFAULT 1,
			name               TEXT NOT NULL DEFAULT '',
			required_approvals INTEGER NOT NULL DEFAULT 1,
			created_at         DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS step_approver (
			id            INTEGER PRIMARY KEY AUTOINCREMENT,
			step_id       INTEGER NOT NULL REFERENCES workflow_step(id) ON DELETE CASCADE,
			approver_type TEXT NOT NULL CHECK(approver_type IN ('role', 'user')),
			approver_id   INTEGER NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS workflow_folder (
			workflow_id INTEGER NOT NULL REFERENCES approval_workflow(id) ON DELETE CASCADE,
			folder_id   INTEGER NOT NULL REFERENCES connection_folders(id) ON DELETE CASCADE,
			PRIMARY KEY (workflow_id, folder_id)
		)`,
		`CREATE TABLE IF NOT EXISTS workflow_connection (
			workflow_id INTEGER NOT NULL REFERENCES approval_workflow(id) ON DELETE CASCADE,
			conn_id     INTEGER NOT NULL REFERENCES connections(id) ON DELETE CASCADE,
			PRIMARY KEY (workflow_id, conn_id)
		)`,
		`CREATE TABLE IF NOT EXISTS query_approval_request (
			id           INTEGER PRIMARY KEY AUTOINCREMENT,
			title        TEXT NOT NULL,
			description  TEXT NOT NULL DEFAULT '',
			conn_id      INTEGER NOT NULL REFERENCES connections(id) ON DELETE CASCADE,
			database_name TEXT NOT NULL DEFAULT '',
			statement    TEXT NOT NULL,
			status       TEXT NOT NULL DEFAULT 'draft' CHECK(status IN ('draft','pending_review','approved','rejected','executing','done','failed')),
			creator_id   INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			reviewer_id  INTEGER REFERENCES users(id) ON DELETE SET NULL,
			review_note  TEXT NOT NULL DEFAULT '',
			workflow_id  INTEGER NOT NULL REFERENCES approval_workflow(id) ON DELETE CASCADE,
			current_step INTEGER NOT NULL DEFAULT 0,
			revision     INTEGER NOT NULL DEFAULT 1,
			execute_error TEXT NOT NULL DEFAULT '',
			executed_at  DATETIME NULL,
			created_at   DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at   DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS query_approval (
			id         INTEGER PRIMARY KEY AUTOINCREMENT,
			request_id INTEGER NOT NULL REFERENCES query_approval_request(id) ON DELETE CASCADE,
			step_id    INTEGER NOT NULL REFERENCES workflow_step(id),
			revision   INTEGER NOT NULL DEFAULT 1,
			user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			username   TEXT NOT NULL DEFAULT '',
			action     TEXT NOT NULL CHECK(action IN ('approved', 'rejected')),
			note       TEXT NOT NULL DEFAULT '',
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_query_approval_request_status ON query_approval_request(status, created_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_query_approval_request_conn ON query_approval_request(conn_id, created_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_query_approval_request_creator ON query_approval_request(creator_id, created_at DESC)`,
		`CREATE TABLE IF NOT EXISTS change_sets (
			id                INTEGER PRIMARY KEY AUTOINCREMENT,
			title             TEXT NOT NULL,
			description       TEXT NOT NULL DEFAULT '',
			conn_id           INTEGER NOT NULL REFERENCES connections(id) ON DELETE CASCADE,
			database_name     TEXT NOT NULL DEFAULT '',
			statement         TEXT NOT NULL,
			rollback_sql      TEXT NOT NULL DEFAULT '',
			impact_summary    TEXT NOT NULL DEFAULT '',
			status            TEXT NOT NULL DEFAULT 'draft' CHECK(status IN ('draft','pending_review','approved','rejected','executing','done','failed')),
			creator_id        INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			reviewer_id       INTEGER REFERENCES users(id) ON DELETE SET NULL,
			review_note       TEXT NOT NULL DEFAULT '',
			workflow_id       INTEGER REFERENCES approval_workflow(id) ON DELETE SET NULL,
			current_step      INTEGER NOT NULL DEFAULT 0,
			revision          INTEGER NOT NULL DEFAULT 1,
			validation_status TEXT NOT NULL DEFAULT 'pending' CHECK(validation_status IN ('pending','passed','failed')),
			validation_message TEXT NOT NULL DEFAULT '',
			validated_at      DATETIME NULL,
			execute_error     TEXT NOT NULL DEFAULT '',
			executed_at       DATETIME NULL,
			created_at        DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at        DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS change_set_approval (
			id         INTEGER PRIMARY KEY AUTOINCREMENT,
			change_set_id INTEGER NOT NULL REFERENCES change_sets(id) ON DELETE CASCADE,
			step_id    INTEGER NOT NULL REFERENCES workflow_step(id),
			revision   INTEGER NOT NULL DEFAULT 1,
			user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			username   TEXT NOT NULL DEFAULT '',
			action     TEXT NOT NULL CHECK(action IN ('approved', 'rejected')),
			note       TEXT NOT NULL DEFAULT '',
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_change_sets_status ON change_sets(status, created_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_change_sets_conn ON change_sets(conn_id, created_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_change_sets_creator ON change_sets(creator_id, created_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_change_set_approval_change_set ON change_set_approval(change_set_id, revision)`,
		`CREATE TABLE IF NOT EXISTS data_scripts (
			id          INTEGER PRIMARY KEY AUTOINCREMENT,
			name        TEXT NOT NULL,
			description TEXT NOT NULL DEFAULT '',
			language    TEXT NOT NULL DEFAULT 'javascript',
			created_by  INTEGER NOT NULL DEFAULT 0,
			is_active   INTEGER NOT NULL DEFAULT 1,
			created_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS data_script_versions (
			id            INTEGER PRIMARY KEY AUTOINCREMENT,
			script_id     INTEGER NOT NULL REFERENCES data_scripts(id) ON DELETE CASCADE,
			version_no    INTEGER NOT NULL DEFAULT 1,
			source_code   TEXT NOT NULL DEFAULT '',
			params_schema TEXT NOT NULL DEFAULT '{}',
			sdk_version   TEXT NOT NULL DEFAULT 'v1',
			created_by    INTEGER NOT NULL DEFAULT 0,
			created_at    DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS data_change_plans (
			id                INTEGER PRIMARY KEY AUTOINCREMENT,
			script_id         INTEGER NOT NULL REFERENCES data_scripts(id) ON DELETE CASCADE,
			script_version_id INTEGER NOT NULL REFERENCES data_script_versions(id) ON DELETE CASCADE,
			conn_id           INTEGER NOT NULL REFERENCES connections(id) ON DELETE CASCADE,
			database_name     TEXT NOT NULL DEFAULT '',
			status            TEXT NOT NULL DEFAULT 'draft' CHECK(status IN ('draft','pending_review','approved','rejected','executing','done','failed')),
			summary_json      TEXT NOT NULL DEFAULT '{}',
			risk_json         TEXT NOT NULL DEFAULT '{}',
			creator_id        INTEGER NOT NULL DEFAULT 0,
			reviewer_id       INTEGER DEFAULT NULL,
			review_note       TEXT NOT NULL DEFAULT '',
			workflow_id       INTEGER REFERENCES approval_workflow(id) ON DELETE SET NULL,
			current_step      INTEGER NOT NULL DEFAULT 0,
			revision          INTEGER NOT NULL DEFAULT 1,
			execute_error     TEXT NOT NULL DEFAULT '',
			executed_at       DATETIME DEFAULT NULL,
			created_at        DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at        DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS data_change_plan_approval (
			id         INTEGER PRIMARY KEY AUTOINCREMENT,
			plan_id     INTEGER NOT NULL REFERENCES data_change_plans(id) ON DELETE CASCADE,
			step_id     INTEGER NOT NULL REFERENCES workflow_step(id),
			revision    INTEGER NOT NULL DEFAULT 1,
			user_id     INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			username    TEXT NOT NULL DEFAULT '',
			action      TEXT NOT NULL CHECK(action IN ('approved','rejected')),
			note        TEXT NOT NULL DEFAULT '',
			created_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS data_change_plan_items (
			id         INTEGER PRIMARY KEY AUTOINCREMENT,
			plan_id     INTEGER NOT NULL REFERENCES data_change_plans(id) ON DELETE CASCADE,
			seq_no      INTEGER NOT NULL DEFAULT 1,
			op_type     TEXT NOT NULL CHECK(op_type IN ('insert','update','delete')),
			table_name  TEXT NOT NULL,
			pk_json     TEXT NOT NULL DEFAULT '{}',
			before_json TEXT NOT NULL DEFAULT '{}',
			after_json  TEXT NOT NULL DEFAULT '{}',
			created_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS backup_download_requests (
			id             INTEGER PRIMARY KEY AUTOINCREMENT,
			title          TEXT NOT NULL,
			description    TEXT NOT NULL DEFAULT '',
			conn_id        INTEGER NOT NULL REFERENCES connections(id) ON DELETE CASCADE,
			database_name  TEXT NOT NULL DEFAULT '',
			status         TEXT NOT NULL DEFAULT 'pending_review' CHECK(status IN ('draft','pending_review','approved','rejected','executing','done','failed')),
			creator_id     INTEGER NOT NULL DEFAULT 0,
			reviewer_id    INTEGER DEFAULT NULL,
			review_note    TEXT NOT NULL DEFAULT '',
			workflow_id    INTEGER REFERENCES approval_workflow(id) ON DELETE SET NULL,
			current_step   INTEGER NOT NULL DEFAULT 1,
			revision       INTEGER NOT NULL DEFAULT 1,
			execute_error  TEXT NOT NULL DEFAULT '',
			executed_at    DATETIME DEFAULT NULL,
			created_at     DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at     DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS backup_download_approval (
			id         INTEGER PRIMARY KEY AUTOINCREMENT,
			request_id INTEGER NOT NULL REFERENCES backup_download_requests(id) ON DELETE CASCADE,
			step_id    INTEGER NOT NULL REFERENCES workflow_step(id),
			revision   INTEGER NOT NULL DEFAULT 1,
			user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			username   TEXT NOT NULL DEFAULT '',
			action     TEXT NOT NULL CHECK(action IN ('approved','rejected')),
			note       TEXT NOT NULL DEFAULT '',
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_data_scripts_created_by ON data_scripts(created_by, updated_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_data_script_versions_script_id ON data_script_versions(script_id, version_no DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_data_change_plans_script_id ON data_change_plans(script_id, created_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_data_change_plans_status ON data_change_plans(status, created_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_data_change_plan_approval_plan ON data_change_plan_approval(plan_id, revision)`,
		`CREATE INDEX IF NOT EXISTS idx_data_change_plan_items_plan_id ON data_change_plan_items(plan_id, seq_no ASC)`,
		`CREATE INDEX IF NOT EXISTS idx_backup_download_requests_status ON backup_download_requests(status, created_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_backup_download_requests_creator ON backup_download_requests(creator_id, created_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_backup_download_requests_conn ON backup_download_requests(conn_id, created_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_backup_download_approval_request ON backup_download_approval(request_id, revision)`,
		`ALTER TABLE data_scripts ADD COLUMN description TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE data_scripts ADD COLUMN language TEXT NOT NULL DEFAULT 'javascript'`,
		`ALTER TABLE data_scripts ADD COLUMN created_by INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE data_scripts ADD COLUMN is_active INTEGER NOT NULL DEFAULT 1`,
		`ALTER TABLE data_scripts ADD COLUMN updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP`,
		`ALTER TABLE data_script_versions ADD COLUMN params_schema TEXT NOT NULL DEFAULT '{}'`,
		`ALTER TABLE data_script_versions ADD COLUMN sdk_version TEXT NOT NULL DEFAULT 'v1'`,
		`ALTER TABLE data_script_versions ADD COLUMN created_by INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE data_change_plans ADD COLUMN database_name TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE data_change_plans ADD COLUMN status TEXT NOT NULL DEFAULT 'draft'`,
		`ALTER TABLE data_change_plans ADD COLUMN summary_json TEXT NOT NULL DEFAULT '{}'`,
		`ALTER TABLE data_change_plans ADD COLUMN risk_json TEXT NOT NULL DEFAULT '{}'`,
		`ALTER TABLE data_change_plans ADD COLUMN creator_id INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE data_change_plans ADD COLUMN reviewer_id INTEGER DEFAULT NULL`,
		`ALTER TABLE data_change_plans ADD COLUMN review_note TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE data_change_plans ADD COLUMN workflow_id INTEGER DEFAULT NULL`,
		`ALTER TABLE data_change_plans ADD COLUMN current_step INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE data_change_plans ADD COLUMN revision INTEGER NOT NULL DEFAULT 1`,
		`ALTER TABLE data_change_plans ADD COLUMN execute_error TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE data_change_plans ADD COLUMN executed_at DATETIME DEFAULT NULL`,
		`ALTER TABLE data_change_plans ADD COLUMN updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP`,
		`ALTER TABLE data_change_plan_approval ADD COLUMN revision INTEGER NOT NULL DEFAULT 1`,
		`ALTER TABLE data_change_plan_approval ADD COLUMN username TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE data_change_plan_approval ADD COLUMN note TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE data_change_plan_items ADD COLUMN pk_json TEXT NOT NULL DEFAULT '{}'`,
		`ALTER TABLE data_change_plan_items ADD COLUMN before_json TEXT NOT NULL DEFAULT '{}'`,
		`ALTER TABLE data_change_plan_items ADD COLUMN after_json TEXT NOT NULL DEFAULT '{}'`,
		`ALTER TABLE backup_download_requests ADD COLUMN title TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE backup_download_requests ADD COLUMN description TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE backup_download_requests ADD COLUMN database_name TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE backup_download_requests ADD COLUMN status TEXT NOT NULL DEFAULT 'pending_review'`,
		`ALTER TABLE backup_download_requests ADD COLUMN creator_id INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE backup_download_requests ADD COLUMN reviewer_id INTEGER DEFAULT NULL`,
		`ALTER TABLE backup_download_requests ADD COLUMN review_note TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE backup_download_requests ADD COLUMN workflow_id INTEGER DEFAULT NULL`,
		`ALTER TABLE backup_download_requests ADD COLUMN current_step INTEGER NOT NULL DEFAULT 1`,
		`ALTER TABLE backup_download_requests ADD COLUMN revision INTEGER NOT NULL DEFAULT 1`,
		`ALTER TABLE backup_download_requests ADD COLUMN execute_error TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE backup_download_requests ADD COLUMN executed_at DATETIME DEFAULT NULL`,
		`ALTER TABLE backup_download_requests ADD COLUMN updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP`,
		`ALTER TABLE backup_download_approval ADD COLUMN revision INTEGER NOT NULL DEFAULT 1`,
		`ALTER TABLE backup_download_approval ADD COLUMN username TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE backup_download_approval ADD COLUMN note TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE schedules ADD COLUMN kind TEXT NOT NULL DEFAULT 'query'`,
		`ALTER TABLE schedules ADD COLUMN ai_prompt TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE schedules ADD COLUMN created_by INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE schedule_runs ADD COLUMN summary TEXT NOT NULL DEFAULT ''`,
		`CREATE INDEX IF NOT EXISTS idx_workflow_step_workflow ON workflow_step(workflow_id, step_order)`,
		`CREATE INDEX IF NOT EXISTS idx_step_approver_step ON step_approver(step_id)`,
		`CREATE INDEX IF NOT EXISTS idx_step_approver_type_id ON step_approver(approver_type, approver_id)`,
		`CREATE INDEX IF NOT EXISTS idx_connections_folder ON connections(folder_id)`,
		`CREATE INDEX IF NOT EXISTS idx_connections_visibility_owner ON connections(visibility, owner_id)`,
		`CREATE INDEX IF NOT EXISTS idx_user_connections_user ON user_connections(user_id)`,
		`CREATE INDEX IF NOT EXISTS idx_user_connections_conn ON user_connections(conn_id)`,
		`CREATE INDEX IF NOT EXISTS idx_folder_members_user ON folder_members(user_id)`,
		`CREATE INDEX IF NOT EXISTS idx_folder_members_folder ON folder_members(folder_id)`,
		`CREATE INDEX IF NOT EXISTS idx_connection_folders_owner ON connection_folders(owner_id)`,

		// ── Phase 3: Application-Level Role Permissions ──
		`CREATE TABLE IF NOT EXISTS roles (
			id          INTEGER PRIMARY KEY AUTOINCREMENT,
			name        TEXT UNIQUE NOT NULL,
			description TEXT DEFAULT '',
			permissions TEXT DEFAULT '[]',
			is_system   INTEGER DEFAULT 0,
			is_active   INTEGER DEFAULT 1,
			created_at  DATETIME DEFAULT CURRENT_TIMESTAMP,
			updated_at  DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,

		// Seed system roles
		`INSERT OR IGNORE INTO roles (name, description, permissions, is_system) VALUES
			('admin', 'Full system access',
			 '["connections.view","connections.create","connections.edit","connections.delete","analytics.view","dashboards.manage","query.execute","query.approve","sqlstudio.access","savedqueries.manage","snippets.manage","schema.browse","schema.diff.view","er.view","redis.view","queues.view","kafka.view","kafka.produce","kafka.manage","mongodb.view","mongodb.write","mongodb.admin","mongodb.export","mongodb.import","cassandra.view","audit.view","operations.view","performance.view","databaseaudit.view","watchers.manage","ai.use","ai.manage","security.self","notifications.view","notifications.manage","backups.manage","schedules.manage","health.view","rowhistory.view","approvals.view","changesets.manage","datascripts.manage","scriptrequests.view","users.manage","folders.manage","roles.manage","workflows.manage","docker.view","docker.manage","docker.exec","sftp.access","sftp.manage","data.export","data.import","dbusers.manage","discover.view","observability.view","uptime.view","pipelines.view","pipelines.manage","pipelines.run","settings.alerts"]',
			 1),
			('poweruser', 'Non-admin full access for testing',
			 '["connections.view","connections.create","connections.edit","connections.delete","analytics.view","dashboards.manage","query.execute","query.approve","sqlstudio.access","savedqueries.manage","snippets.manage","schema.browse","schema.diff.view","er.view","redis.view","queues.view","kafka.view","kafka.produce","kafka.manage","mongodb.view","mongodb.write","mongodb.admin","mongodb.export","mongodb.import","cassandra.view","audit.view","operations.view","performance.view","databaseaudit.view","watchers.manage","ai.use","ai.manage","security.self","notifications.view","notifications.manage","backups.manage","schedules.manage","health.view","rowhistory.view","approvals.view","changesets.manage","datascripts.manage","scriptrequests.view","users.manage","folders.manage","roles.manage","workflows.manage","docker.view","docker.manage","docker.exec","sftp.access","sftp.manage","data.export","data.import","dbusers.manage","discover.view","observability.view","uptime.view","pipelines.view","pipelines.manage","pipelines.run","settings.alerts"]',
			 1),
			('user', 'Standard user access',
			 '["connections.view","analytics.view","dashboards.manage","query.execute","sqlstudio.access","savedqueries.manage","snippets.manage","schema.browse","er.view","redis.view","queues.view","mongodb.view","mongodb.export","cassandra.view","operations.view","watchers.manage","ai.use","security.self","notifications.view","approvals.view","changesets.manage","datascripts.manage","scriptrequests.view"]',
			 1)`,

		// Add role_id and per-user permission overrides
		`ALTER TABLE users ADD COLUMN role_id INTEGER REFERENCES roles(id) DEFAULT 2`,
		`ALTER TABLE users ADD COLUMN permissions TEXT DEFAULT '[]'`,
		`ALTER TABLE users ADD COLUMN is_active INTEGER DEFAULT 1`,

		// Set existing users to active
		`UPDATE users SET is_active = 1 WHERE is_active IS NULL`,
		`UPDATE roles SET permissions = '["connections.view","connections.create","connections.edit","connections.delete","analytics.view","dashboards.manage","query.execute","query.approve","sqlstudio.access","savedqueries.manage","snippets.manage","schema.browse","schema.diff.view","er.view","redis.view","queues.view","kafka.view","kafka.produce","kafka.manage","mongodb.view","mongodb.write","mongodb.admin","mongodb.export","mongodb.import","cassandra.view","audit.view","operations.view","performance.view","databaseaudit.view","watchers.manage","ai.use","ai.manage","security.self","notifications.view","notifications.manage","backups.manage","schedules.manage","health.view","rowhistory.view","approvals.view","changesets.manage","datascripts.manage","scriptrequests.view","users.manage","folders.manage","roles.manage","workflows.manage","docker.view","docker.manage","docker.exec","sftp.access","sftp.manage","data.export","data.import","dbusers.manage","discover.view","observability.view","uptime.view","pipelines.view","pipelines.manage","pipelines.run","settings.alerts"]' WHERE name = 'admin'`,
		`UPDATE roles SET permissions = '["connections.view","connections.create","connections.edit","connections.delete","analytics.view","dashboards.manage","query.execute","query.approve","sqlstudio.access","savedqueries.manage","snippets.manage","schema.browse","schema.diff.view","er.view","redis.view","queues.view","kafka.view","kafka.produce","kafka.manage","mongodb.view","mongodb.write","mongodb.admin","mongodb.export","mongodb.import","cassandra.view","audit.view","operations.view","performance.view","databaseaudit.view","watchers.manage","ai.use","ai.manage","security.self","notifications.view","notifications.manage","backups.manage","schedules.manage","health.view","rowhistory.view","approvals.view","changesets.manage","datascripts.manage","scriptrequests.view","users.manage","folders.manage","roles.manage","workflows.manage","docker.view","docker.manage","docker.exec","sftp.access","sftp.manage","data.export","data.import","dbusers.manage","discover.view","observability.view","uptime.view","pipelines.view","pipelines.manage","pipelines.run","settings.alerts"]' WHERE name = 'poweruser'`,
		`UPDATE roles SET permissions = '["connections.view","analytics.view","dashboards.manage","query.execute","sqlstudio.access","savedqueries.manage","snippets.manage","schema.browse","er.view","redis.view","queues.view","mongodb.view","mongodb.export","cassandra.view","operations.view","watchers.manage","ai.use","security.self","notifications.view","approvals.view","changesets.manage","datascripts.manage","scriptrequests.view"]' WHERE name = 'user'`,
		`ALTER TABLE query_approval_request ADD COLUMN revision INTEGER NOT NULL DEFAULT 1`,
		`ALTER TABLE query_approval ADD COLUMN revision INTEGER NOT NULL DEFAULT 1`,
		`ALTER TABLE connections ADD COLUMN disconnected INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE analytics_dashboards ADD COLUMN connection_id INTEGER NOT NULL DEFAULT 0`,
		`CREATE TABLE IF NOT EXISTS search_app_policies (
			id              INTEGER PRIMARY KEY AUTOINCREMENT,
			conn_id         INTEGER NOT NULL,
			name            TEXT NOT NULL,
			type            TEXT NOT NULL DEFAULT 'size_alert',
			threshold_value REAL NOT NULL DEFAULT 0,
			threshold_unit  TEXT NOT NULL DEFAULT 'GB',
			action          TEXT NOT NULL DEFAULT 'alert',
			enabled         INTEGER NOT NULL DEFAULT 1,
			last_run_at     DATETIME,
			last_result     TEXT DEFAULT '',
			created_at      DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_search_app_policies_conn ON search_app_policies(conn_id)`,

		// ── Data Pipelines ────────────────────────────────────────────
		`CREATE TABLE IF NOT EXISTS pipelines (
			id          INTEGER PRIMARY KEY AUTOINCREMENT,
			name        TEXT NOT NULL,
			description TEXT NOT NULL DEFAULT '',
			pipeline_type TEXT NOT NULL DEFAULT 'custom',
			created_by  INTEGER REFERENCES users(id),
			status      TEXT NOT NULL DEFAULT 'draft',
			schedule    TEXT,
			api_enabled INTEGER NOT NULL DEFAULT 0,
			last_run_at DATETIME,
			created_at  DATETIME DEFAULT CURRENT_TIMESTAMP,
			updated_at  DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS pipeline_nodes (
			id            INTEGER PRIMARY KEY AUTOINCREMENT,
			pipeline_id   INTEGER NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
			node_type     TEXT NOT NULL,
			connection_id INTEGER REFERENCES connections(id) ON DELETE SET NULL,
			config        TEXT NOT NULL DEFAULT '{}',
			position_x    REAL NOT NULL DEFAULT 0,
			position_y    REAL NOT NULL DEFAULT 0,
			label         TEXT NOT NULL DEFAULT '',
			created_at    DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS pipeline_edges (
			id             INTEGER PRIMARY KEY AUTOINCREMENT,
			pipeline_id    INTEGER NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
			source_node_id INTEGER NOT NULL REFERENCES pipeline_nodes(id) ON DELETE CASCADE,
			target_node_id INTEGER NOT NULL REFERENCES pipeline_nodes(id) ON DELETE CASCADE
		)`,
		`CREATE TABLE IF NOT EXISTS pipeline_runs (
			id             INTEGER PRIMARY KEY AUTOINCREMENT,
			pipeline_id    INTEGER NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
			triggered_by   TEXT NOT NULL DEFAULT 'manual',
			status         TEXT NOT NULL DEFAULT 'running',
			business_date  TEXT NOT NULL DEFAULT '',
			run_params     TEXT NOT NULL DEFAULT '{}',
			parent_run_id  INTEGER DEFAULT NULL,
			return_payload TEXT NOT NULL DEFAULT '{}',
			started_at     DATETIME DEFAULT CURRENT_TIMESTAMP,
			finished_at    DATETIME,
			rows_processed INTEGER NOT NULL DEFAULT 0,
			error_message  TEXT
		)`,
		`CREATE TABLE IF NOT EXISTS pipeline_run_logs (
			id            INTEGER PRIMARY KEY AUTOINCREMENT,
			run_id        INTEGER NOT NULL REFERENCES pipeline_runs(id) ON DELETE CASCADE,
			node_id       INTEGER REFERENCES pipeline_nodes(id),
			node_label    TEXT NOT NULL DEFAULT '',
			message       TEXT NOT NULL DEFAULT '',
			rows_affected INTEGER NOT NULL DEFAULT 0,
			duration_ms   INTEGER NOT NULL DEFAULT 0,
			logged_at     DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_pipeline_nodes_pipeline ON pipeline_nodes(pipeline_id)`,
		`CREATE INDEX IF NOT EXISTS idx_pipeline_edges_pipeline ON pipeline_edges(pipeline_id)`,
		`CREATE INDEX IF NOT EXISTS idx_pipeline_runs_pipeline ON pipeline_runs(pipeline_id, started_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_pipeline_run_logs_run ON pipeline_run_logs(run_id)`,
		`ALTER TABLE pipelines ADD COLUMN pipeline_type TEXT NOT NULL DEFAULT 'custom'`,
		`ALTER TABLE pipelines ADD COLUMN api_enabled INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE pipeline_runs ADD COLUMN business_date TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE pipeline_runs ADD COLUMN run_params TEXT NOT NULL DEFAULT '{}'`,
		`ALTER TABLE pipeline_runs ADD COLUMN parent_run_id INTEGER DEFAULT NULL`,
		`ALTER TABLE pipeline_runs ADD COLUMN return_payload TEXT NOT NULL DEFAULT '{}'`,

		// Grant pipeline permissions to admin/poweruser roles
		`UPDATE roles SET permissions = SUBSTR(permissions, 1, LENGTH(permissions)-1) || ',"pipelines.view"]' WHERE (name = 'admin' OR name = 'poweruser') AND permissions NOT LIKE '%pipelines.view%'`,
		`UPDATE roles SET permissions = SUBSTR(permissions, 1, LENGTH(permissions)-1) || ',"pipelines.manage"]' WHERE (name = 'admin' OR name = 'poweruser') AND permissions NOT LIKE '%pipelines.manage%'`,
		`UPDATE roles SET permissions = SUBSTR(permissions, 1, LENGTH(permissions)-1) || ',"pipelines.run"]' WHERE (name = 'admin' OR name = 'poweruser') AND permissions NOT LIKE '%pipelines.run%'`,
		`UPDATE roles SET permissions = SUBSTR(permissions, 1, LENGTH(permissions)-1) || ',"observability.view"]' WHERE (name = 'admin' OR name = 'poweruser') AND permissions NOT LIKE '%observability.view%'`,
		`UPDATE roles SET permissions = SUBSTR(permissions, 1, LENGTH(permissions)-1) || ',"discover.view"]' WHERE (name = 'admin' OR name = 'poweruser') AND permissions NOT LIKE '%discover.view%'`,
		`UPDATE roles SET permissions = SUBSTR(permissions, 1, LENGTH(permissions)-1) || ',"uptime.view"]' WHERE (name = 'admin' OR name = 'poweruser') AND permissions NOT LIKE '%uptime.view%'`,
		`UPDATE roles SET permissions = SUBSTR(permissions, 1, LENGTH(permissions)-1) || ',"data.export"]' WHERE (name = 'admin' OR name = 'poweruser') AND permissions NOT LIKE '%data.export%'`,
		`UPDATE roles SET permissions = SUBSTR(permissions, 1, LENGTH(permissions)-1) || ',"data.import"]' WHERE (name = 'admin' OR name = 'poweruser') AND permissions NOT LIKE '%data.import%'`,
		// Grant Kubernetes permissions to admin/poweruser roles
		`UPDATE roles SET permissions = SUBSTR(permissions, 1, LENGTH(permissions)-1) || ',"kube.view"]' WHERE (name = 'admin' OR name = 'poweruser') AND permissions NOT LIKE '%kube.view%'`,
		`UPDATE roles SET permissions = SUBSTR(permissions, 1, LENGTH(permissions)-1) || ',"kube.manage"]' WHERE (name = 'admin' OR name = 'poweruser') AND permissions NOT LIKE '%kube.manage%'`,
		`UPDATE roles SET permissions = SUBSTR(permissions, 1, LENGTH(permissions)-1) || ',"kube.exec"]' WHERE name = 'admin' AND permissions NOT LIKE '%kube.exec%'`,

		// ── Cloud Provider Configs (Huawei RDS, AWS RDS log integration) ──
		`CREATE TABLE IF NOT EXISTS cloud_provider_configs (
			id           INTEGER PRIMARY KEY AUTOINCREMENT,
			conn_id      INTEGER NOT NULL UNIQUE REFERENCES connections(id) ON DELETE CASCADE,
			provider     TEXT NOT NULL DEFAULT 'huawei',
			region       TEXT NOT NULL DEFAULT '',
			project_id   TEXT NOT NULL DEFAULT '',
			instance_id  TEXT NOT NULL DEFAULT '',
			access_key   TEXT NOT NULL DEFAULT '',
			secret_key   TEXT NOT NULL DEFAULT '',
			created_at   DATETIME DEFAULT CURRENT_TIMESTAMP,
			updated_at   DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_cloud_provider_configs_conn ON cloud_provider_configs(conn_id)`,
		`CREATE TABLE IF NOT EXISTS cloud_provider_instances (
			id           INTEGER PRIMARY KEY AUTOINCREMENT,
			conn_id      INTEGER NOT NULL REFERENCES connections(id) ON DELETE CASCADE,
			name         TEXT NOT NULL DEFAULT '',
			provider     TEXT NOT NULL DEFAULT 'huawei',
			region       TEXT NOT NULL DEFAULT '',
			project_id   TEXT NOT NULL DEFAULT '',
			instance_id  TEXT NOT NULL DEFAULT '',
			access_key   TEXT NOT NULL DEFAULT '',
			secret_key   TEXT NOT NULL DEFAULT '',
			is_active    INTEGER NOT NULL DEFAULT 0,
			created_at   DATETIME DEFAULT CURRENT_TIMESTAMP,
			updated_at   DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_cloud_provider_instances_conn ON cloud_provider_instances(conn_id, is_active)`,
		`CREATE TABLE IF NOT EXISTS infra_alert_rules (
			id         INTEGER PRIMARY KEY AUTOINCREMENT,
			conn_id    INTEGER NOT NULL REFERENCES connections(id) ON DELETE CASCADE,
			name       TEXT NOT NULL,
			metric_field TEXT NOT NULL,
			group_field  TEXT NOT NULL DEFAULT 'host.name',
			index_pattern TEXT NOT NULL DEFAULT 'metricbeat-*',
			threshold    REAL NOT NULL,
			comparison   TEXT NOT NULL DEFAULT 'gt',
			duration_min INTEGER NOT NULL DEFAULT 5,
			enabled      INTEGER NOT NULL DEFAULT 1,
			created_by   INTEGER REFERENCES users(id) ON DELETE SET NULL,
			created_at   DATETIME DEFAULT CURRENT_TIMESTAMP,
			updated_at   DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_infra_alert_rules_conn ON infra_alert_rules(conn_id)`,
		`CREATE TABLE IF NOT EXISTS infra_annotations (
			id          INTEGER PRIMARY KEY AUTOINCREMENT,
			conn_id     INTEGER NOT NULL REFERENCES connections(id) ON DELETE CASCADE,
			title       TEXT NOT NULL,
			description TEXT NOT NULL DEFAULT '',
			color       TEXT NOT NULL DEFAULT '#6366f1',
			event_time  DATETIME NOT NULL,
			created_by  INTEGER REFERENCES users(id) ON DELETE SET NULL,
			created_at  DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_infra_annotations_conn ON infra_annotations(conn_id, event_time DESC)`,
		`CREATE TABLE IF NOT EXISTS alert_log (
			id           INTEGER PRIMARY KEY AUTOINCREMENT,
			channel      TEXT NOT NULL DEFAULT '',
			target_name  TEXT NOT NULL DEFAULT '',
			status       TEXT NOT NULL DEFAULT 'ok',
			error_msg    TEXT NOT NULL DEFAULT '',
			triggered_by TEXT NOT NULL DEFAULT 'manual',
			created_at   DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_alert_log_created ON alert_log(created_at DESC)`,
		`CREATE TABLE IF NOT EXISTS laravel_failed_job_alerts (
			id                INTEGER PRIMARY KEY AUTOINCREMENT,
			conn_id           INTEGER NOT NULL UNIQUE REFERENCES connections(id) ON DELETE CASCADE,
			enabled           INTEGER NOT NULL DEFAULT 0,
			last_seen_id      INTEGER NOT NULL DEFAULT 0,
			poll_interval_min INTEGER NOT NULL DEFAULT 5,
			queues_filter     TEXT NOT NULL DEFAULT '',
			updated_at        DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,

		// Fix pipeline_run_logs.node_id FK to cascade SET NULL on node deletion
		`ALTER TABLE pipeline_run_logs DROP CONSTRAINT IF EXISTS pipeline_run_logs_node_id_fkey`,
		`ALTER TABLE pipeline_run_logs ADD CONSTRAINT pipeline_run_logs_node_id_fkey FOREIGN KEY (node_id) REFERENCES pipeline_nodes(id) ON DELETE SET NULL`,

		// Docker hosts — reached over SSH; credentials AES-encrypted at rest
		`CREATE TABLE IF NOT EXISTS docker_hosts (
			id           INTEGER PRIMARY KEY AUTOINCREMENT,
			name         TEXT NOT NULL,
			ssh_host     TEXT NOT NULL,
			ssh_port     INTEGER NOT NULL DEFAULT 22,
			ssh_user     TEXT NOT NULL,
			ssh_password TEXT DEFAULT '',
			ssh_key      TEXT DEFAULT '',
			socket_path  TEXT NOT NULL DEFAULT '/var/run/docker.sock',
			owner_id     INTEGER,
			created_at   DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		// Optional bastion: when set, connections to this host are dialed
		// through another saved host's SSH session instead of directly —
		// for targets only reachable from inside that host's network.
		`ALTER TABLE docker_hosts ADD COLUMN jump_host_id INTEGER`,

		// 'shared' (default, today's behavior) means visible to anyone who
		// holds the coarse docker.view/docker.manage/sftp.access/etc role
		// permission, same as before this column existed. 'private' means
		// only the owner, an admin, or a user listed in docker_host_access
		// may see or use it — narrowing access among role-permitted users,
		// never granting access to someone who lacks the role permission.
		`ALTER TABLE docker_hosts ADD COLUMN visibility TEXT NOT NULL DEFAULT 'shared'`,
		`CREATE TABLE IF NOT EXISTS docker_host_access (
			id           INTEGER PRIMARY KEY AUTOINCREMENT,
			host_id      INTEGER NOT NULL REFERENCES docker_hosts(id) ON DELETE CASCADE,
			user_id      INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			access_level TEXT NOT NULL DEFAULT 'viewer',
			created_at   DATETIME DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(host_id, user_id)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_docker_host_access_host ON docker_host_access(host_id, access_level)`,
		`CREATE INDEX IF NOT EXISTS idx_docker_host_access_user ON docker_host_access(user_id, host_id)`,

		// Per-host nginx UI settings — remembers sudo/paths/binary per docker host
		`CREATE TABLE IF NOT EXISTS nginx_host_settings (
			host_id     INTEGER PRIMARY KEY,
			use_sudo    INTEGER NOT NULL DEFAULT 0,
			config_root TEXT NOT NULL DEFAULT '',
			log_dir     TEXT NOT NULL DEFAULT '',
			bin         TEXT NOT NULL DEFAULT 'nginx',
			updated_at  DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		// When nginx runs inside a Docker container (log_dir isn't a path on the
		// SSH host's own filesystem at all), log operations run via
		// `docker exec <log_container> ...` instead of directly over SSH/SFTP.
		`ALTER TABLE nginx_host_settings ADD COLUMN log_container TEXT NOT NULL DEFAULT ''`,

		// Connection templates — reusable host/port/database presets (no credentials)
		`CREATE TABLE IF NOT EXISTS connection_templates (
			id          INTEGER PRIMARY KEY AUTOINCREMENT,
			name        TEXT NOT NULL,
			driver      TEXT NOT NULL,
			host        TEXT NOT NULL DEFAULT '',
			port        INTEGER NOT NULL DEFAULT 0,
			database    TEXT NOT NULL DEFAULT '',
			ssl         INTEGER NOT NULL DEFAULT 0,
			tags        TEXT NOT NULL DEFAULT '',
			ssh_host    TEXT NOT NULL DEFAULT '',
			ssh_port    INTEGER NOT NULL DEFAULT 22,
			ssh_user    TEXT NOT NULL DEFAULT '',
			description TEXT NOT NULL DEFAULT '',
			visibility  TEXT NOT NULL DEFAULT 'shared',
			owner_id    INTEGER NOT NULL DEFAULT 0,
			created_at  DATETIME DEFAULT CURRENT_TIMESTAMP,
			updated_at  DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_connection_templates_owner ON connection_templates(owner_id)`,

		// Kubernetes clusters — connected via kubeconfig (AES-encrypted at rest).
		// Works for Alibaba ACK, Huawei CCE, or any standard kubeconfig. The
		// provider field is informational (labels/icons) and lets us layer
		// cloud-API cluster discovery on later without a schema change.
		`CREATE TABLE IF NOT EXISTS kube_clusters (
			id          INTEGER PRIMARY KEY AUTOINCREMENT,
			name        TEXT NOT NULL,
			provider    TEXT NOT NULL DEFAULT 'other',
			kubeconfig  TEXT NOT NULL DEFAULT '',
			context     TEXT NOT NULL DEFAULT '',
			owner_id    INTEGER,
			created_at  DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_kube_clusters_owner ON kube_clusters(owner_id)`,

		// Public tunnels — a TCP forwarder exposing a connection on a public
		// port. status is 'active' or 'revoked'; active rows are re-bound on
		// startup by handlers.RestoreActivePublicTunnels.
		`CREATE TABLE IF NOT EXISTS connection_public_tunnels (
			id            INTEGER PRIMARY KEY AUTOINCREMENT,
			connection_id INTEGER NOT NULL,
			port          INTEGER NOT NULL,
			token         TEXT NOT NULL,
			status        TEXT NOT NULL DEFAULT 'active',
			created_by    TEXT NOT NULL DEFAULT '',
			created_at    DATETIME DEFAULT CURRENT_TIMESTAMP,
			revoked_at    DATETIME
		)`,
		`CREATE INDEX IF NOT EXISTS idx_connection_public_tunnels_conn ON connection_public_tunnels(connection_id)`,

		// Cron scheduler manages each host's *native* crontab live over SSH
		// (crontab -l / crontab -), so no cron tables are stored here.

		// Postgres logical replication links — bookkeeping only. Postgres
		// itself has no concept of a Nias connection id (a subscription just
		// stores a raw libpq connection string), so this table is what lets
		// the UI show "connection A's publication X -> connection B's
		// subscription Y" as one row instead of the user having to
		// correlate host/port strings by hand.
		`CREATE TABLE IF NOT EXISTS pg_replication_links (
			id                  INTEGER PRIMARY KEY AUTOINCREMENT,
			source_connection_id INTEGER NOT NULL,
			target_connection_id INTEGER NOT NULL,
			publication_name    TEXT NOT NULL,
			subscription_name   TEXT NOT NULL,
			created_by          TEXT NOT NULL DEFAULT '',
			created_at          DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_pg_replication_links_target ON pg_replication_links(target_connection_id)`,
		`CREATE INDEX IF NOT EXISTS idx_pg_replication_links_source ON pg_replication_links(source_connection_id)`,

		// Table Access — users request table privileges (R C U D) for their own
		// DB login; admins review them. Privileges themselves are never stored
		// here: the database catalog is the source of truth. status:
		// pending | in_approval | granted | rejected | cancelled | failed.
		// approval_request_ids lists query_approval_request ids (comma
		// separated) when the grant went through an approval workflow.
		`CREATE TABLE IF NOT EXISTS table_access_request (
			id                   INTEGER PRIMARY KEY AUTOINCREMENT,
			conn_id              INTEGER NOT NULL,
			database_name        TEXT NOT NULL DEFAULT '',
			requester_id         INTEGER NOT NULL,
			requester_name       TEXT NOT NULL DEFAULT '',
			grantee              TEXT NOT NULL DEFAULT '',
			reason               TEXT NOT NULL DEFAULT '',
			status               TEXT NOT NULL DEFAULT 'pending',
			granted_to           TEXT NOT NULL DEFAULT '',
			decided_by           TEXT NOT NULL DEFAULT '',
			decision_note        TEXT NOT NULL DEFAULT '',
			approval_request_ids TEXT NOT NULL DEFAULT '',
			error                TEXT NOT NULL DEFAULT '',
			created_at           DATETIME DEFAULT CURRENT_TIMESTAMP,
			updated_at           DATETIME DEFAULT CURRENT_TIMESTAMP,
			decided_at           DATETIME
		)`,
		`CREATE INDEX IF NOT EXISTS idx_table_access_request_conn ON table_access_request(conn_id, status)`,
		`CREATE INDEX IF NOT EXISTS idx_table_access_request_requester ON table_access_request(requester_id)`,
		`CREATE TABLE IF NOT EXISTS table_access_request_item (
			id                 INTEGER PRIMARY KEY AUTOINCREMENT,
			request_id         INTEGER NOT NULL,
			schema_name        TEXT NOT NULL DEFAULT '',
			table_name         TEXT NOT NULL,
			privileges         TEXT NOT NULL DEFAULT '[]',
			granted_privileges TEXT NOT NULL DEFAULT '[]'
		)`,
		`CREATE INDEX IF NOT EXISTS idx_table_access_request_item_req ON table_access_request_item(request_id)`,
		// Snapshot of the tables seen per connection/database, used to spot
		// tables added by migrations. state: baseline (present when the
		// connection was first scanned) | new | assigned | dismissed.
		`CREATE TABLE IF NOT EXISTS table_access_snapshot (
			id            INTEGER PRIMARY KEY AUTOINCREMENT,
			conn_id       INTEGER NOT NULL,
			database_name VARCHAR(190) NOT NULL DEFAULT '',
			schema_name   VARCHAR(190) NOT NULL DEFAULT '',
			table_name    VARCHAR(190) NOT NULL,
			table_oid     BIGINT NOT NULL DEFAULT 0,
			state         TEXT NOT NULL DEFAULT 'baseline',
			resolved_by   TEXT NOT NULL DEFAULT '',
			first_seen_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			updated_at    DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_table_access_snapshot_key ON table_access_snapshot(conn_id, database_name, schema_name, table_name)`,
	}
	for _, s := range stmts {
		convertedSQL := convertSQL(s)
		if _, err := DB.Exec(convertedSQL); err != nil {
			// Ignore errors for ALTER TABLE ADD COLUMN (duplicate column)
			// PostgreSQL: "column already exists"
			// SQLite: "duplicate column name"
			// MySQL: "Duplicate column name"
			errMsg := strings.ToLower(err.Error())
			if isAlterAdd(s) && (strings.Contains(errMsg, "duplicate column") ||
				strings.Contains(errMsg, "already exists")) {
				continue
			}
			// Ignore table/index already exists
			// PostgreSQL: "already exists"
			// MySQL: "already exists" or "table 'name' already exists"
			if strings.Contains(errMsg, "already exists") {
				continue
			}
			// For non-critical errors, log and continue
			if !strings.Contains(s, "CREATE TABLE") {
				fmt.Printf("Warning: migration error (non-fatal): %v\n", err)
				continue
			}
			return fmt.Errorf("migrate: %w", err)
		}
	}
	return nil
}

func isAlterAdd(s string) bool {
	return strings.HasPrefix(s, "ALTER")
}

// Ping checks if the database is accessible
func Ping() error {
	if DB == nil {
		return fmt.Errorf("database not initialized")
	}
	return DB.Ping()
}

// Close closes the database connection
func Close() error {
	if DB == nil {
		return nil
	}
	return DB.Close()
}

// seedDefaultAdmin creates a default admin account if no users exist
func seedDefaultAdmin() error {
	// Check if any users exist
	var count int
	if err := DB.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&count); err != nil {
		return fmt.Errorf("check users count: %w", err)
	}

	// If users already exist, skip seeding
	if count > 0 {
		return nil
	}

	// Ensure admin role exists (id=1)
	var roleCount int
	DB.QueryRow(`SELECT COUNT(*) FROM roles WHERE id = 1`).Scan(&roleCount)
	if roleCount == 0 {
		if _, err := DB.Exec(ConvertQuery(`INSERT INTO roles (id, name, description, is_system) VALUES (?, 'Admin', 'Full system access', 1)`), 1); err != nil {
			fmt.Printf("Warning: could not create admin role: %v\n", err)
		}
	}

	// Get default credentials from environment
	username := getEnvOrDefault("DEFAULT_ADMIN_USERNAME", "admin")
	password := getEnvOrDefault("DEFAULT_ADMIN_PASSWORD", "admin123")

	// Skip if using default insecure password in production
	env := getEnvOrDefault("NIAS_ENV", "development")
	if env == "production" && password == "admin123" {
		return fmt.Errorf("DEFAULT_ADMIN_PASSWORD must be set in production")
	}

	// Hash the password (using bcrypt cost 12 same as auth.go)
	hash, err := hashPassword(password)
	if err != nil {
		return fmt.Errorf("hash password: %w", err)
	}

	// Create the admin user (use $1, $2 for PostgreSQL/MySQL, ? for SQLite)
	var query string
	if IsPostgreSQL() || IsMySQL() {
		query = `INSERT INTO users (username, password, role, role_id, is_active) VALUES ($1, $2, 'admin', 1, 1)`
	} else {
		query = `INSERT INTO users (username, password, role, role_id, is_active) VALUES (?, ?, 'admin', 1, 1)`
	}

	_, err = DB.Exec(query, username, hash)
	if err != nil {
		return fmt.Errorf("create default admin: %w", err)
	}

	fmt.Printf("✓ Default admin account created: %s\n", username)
	fmt.Printf("  Username: %s\n", username)
	if password == "admin123" {
		fmt.Printf("  Password: %s (CHANGE THIS IMMEDIATELY!)\n", password)
	} else {
		fmt.Printf("  Password: %s\n", password)
	}
	fmt.Println("  Please change the password after first login!")

	return nil
}

// hashPassword hashes a password using bcrypt (same as auth.go)
func hashPassword(password string) (string, error) {
	hash, err := bcrypt.GenerateFromPassword([]byte(password), 12)
	if err != nil {
		return "", err
	}
	return string(hash), nil
}

// getEnvOrDefault returns environment variable or default value
func getEnvOrDefault(key, defaultValue string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return defaultValue
}
