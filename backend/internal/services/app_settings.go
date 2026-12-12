package services

import (
	"encoding/json"
	"errors"
	"time"

	"github.com/pghba-manager/backend/internal/models"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	settingKeyNotifications   = "notifications"
	settingKeyBackupRetention = "backup_retention"
)

// NotificationSettings mirrors SettingsView.vue's notification panel —
// three channels plus the per-event toggles.
type NotificationSettings struct {
	Telegram struct {
		Enabled bool   `json:"enabled"`
		Token   string `json:"token"`
		ChatID  string `json:"chat_id"`
	} `json:"telegram"`
	Email struct {
		Enabled bool   `json:"enabled"`
		Host    string `json:"smtp_host"`
		Port    int    `json:"smtp_port"`
		From    string `json:"smtp_from"`
		To      string `json:"smtp_to"`
	} `json:"email"`
	WhatsApp struct {
		Enabled     bool   `json:"enabled"`
		FonnteToken string `json:"fonnte_token"`
		Phone       string `json:"phone"`
	} `json:"whatsapp"`
	Events struct {
		TempExpire  bool `json:"temp_expire"`
		TempWarning bool `json:"temp_warning"`
		HostOffline bool `json:"host_offline"`
		Restore     bool `json:"restore"`
		LoginFailed bool `json:"login_failed"`
	} `json:"events"`
}

// BackupRetentionSettings mirrors the "Backup Retention (per instance)" field.
type BackupRetentionSettings struct {
	KeepPerInstance int `json:"keep_per_instance"`
}

func loadSetting(db *gorm.DB, key string, out interface{}) (bool, error) {
	var row models.AppSetting
	err := db.Where("key = ?", key).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := json.Unmarshal([]byte(row.Value), out); err != nil {
		return false, err
	}
	return true, nil
}

func saveSetting(db *gorm.DB, key string, value interface{}) error {
	b, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "key"}},
		DoUpdates: clause.AssignmentColumns([]string{"value", "updated_at"}),
	}).Create(&models.AppSetting{Key: key, Value: string(b), UpdatedAt: time.Now()}).Error
}

// LoadNotificationSettings reads the persisted notification settings with
// secrets decrypted. Returns (nil, nil) when nothing has been saved yet, so
// callers fall back to the .env-based config.Config.
func LoadNotificationSettings(db *gorm.DB, crypto *CryptoService) (*NotificationSettings, error) {
	var s NotificationSettings
	found, err := loadSetting(db, settingKeyNotifications, &s)
	if err != nil || !found {
		return nil, err
	}
	if s.Telegram.Token != "" {
		if dec, derr := crypto.Decrypt(s.Telegram.Token); derr == nil {
			s.Telegram.Token = dec
		}
	}
	if s.WhatsApp.FonnteToken != "" {
		if dec, derr := crypto.Decrypt(s.WhatsApp.FonnteToken); derr == nil {
			s.WhatsApp.FonnteToken = dec
		}
	}
	return &s, nil
}

// SaveNotificationSettings persists settings with secrets encrypted at rest.
func SaveNotificationSettings(db *gorm.DB, crypto *CryptoService, s NotificationSettings) error {
	if s.Telegram.Token != "" {
		enc, err := crypto.Encrypt(s.Telegram.Token)
		if err != nil {
			return err
		}
		s.Telegram.Token = enc
	}
	if s.WhatsApp.FonnteToken != "" {
		enc, err := crypto.Encrypt(s.WhatsApp.FonnteToken)
		if err != nil {
			return err
		}
		s.WhatsApp.FonnteToken = enc
	}
	return saveSetting(db, settingKeyNotifications, s)
}

// LoadBackupRetention reads the persisted backup-retention policy. Returns
// (nil, nil) when nothing has been saved yet.
func LoadBackupRetention(db *gorm.DB) (*BackupRetentionSettings, error) {
	var s BackupRetentionSettings
	found, err := loadSetting(db, settingKeyBackupRetention, &s)
	if err != nil || !found {
		return nil, err
	}
	return &s, nil
}

func SaveBackupRetention(db *gorm.DB, s BackupRetentionSettings) error {
	return saveSetting(db, settingKeyBackupRetention, s)
}

// DefaultKeepPerInstance is used whenever no retention policy has been
// saved yet, matching the Settings page's own default input value.
const DefaultKeepPerInstance = 50

// PurgeOldBackups deletes hba_backups rows beyond the N most recent per
// instance. Shared by the manual "Purge Backups" button and the scheduler's
// nightly enforcement of the saved retention policy.
func PurgeOldBackups(db *gorm.DB, keepPerInstance int) (int64, error) {
	if keepPerInstance <= 0 {
		keepPerInstance = DefaultKeepPerInstance
	}
	result := db.Exec(`
		DELETE FROM hba_backups
		WHERE id IN (
			SELECT id FROM (
				SELECT id, ROW_NUMBER() OVER (PARTITION BY instance_id ORDER BY created_at DESC) AS rn
				FROM hba_backups
			) ranked
			WHERE ranked.rn > ?
		)
	`, keepPerInstance)
	return result.RowsAffected, result.Error
}
