package handlers

import (
	"io"
	"net/http"
	"runtime"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/pghba-manager/backend/internal/config"
	"github.com/pghba-manager/backend/internal/models"
	"github.com/pghba-manager/backend/internal/services"
	"gorm.io/gorm"
)

type SettingsHandler struct {
	db        *gorm.DB
	cfg       *config.Config
	crypto    *services.CryptoService
	startTime time.Time
}

func NewSettingsHandler(db *gorm.DB, cfg *config.Config, crypto *services.CryptoService) *SettingsHandler {
	return &SettingsHandler{db: db, cfg: cfg, crypto: crypto, startTime: time.Now()}
}

func (h *SettingsHandler) GetSystemInfo(c *gin.Context) {
	// Count stats
	var totalHosts, totalInstances, totalRules, totalUsers, totalBackups, totalAuditLogs int64
	h.db.Model(&models.DBHost{}).Count(&totalHosts)
	h.db.Model(&models.PGInstance{}).Count(&totalInstances)
	h.db.Model(&models.HBARule{}).Count(&totalRules)
	h.db.Model(&models.User{}).Count(&totalUsers)
	h.db.Model(&models.HBABackup{}).Count(&totalBackups)
	h.db.Model(&models.AuditLog{}).Count(&totalAuditLogs)

	// DB size
	var dbSize string
	h.db.Raw("SELECT pg_size_pretty(pg_database_size(current_database()))").Scan(&dbSize)

	uptime := time.Since(h.startTime)
	hours := int(uptime.Hours())
	minutes := int(uptime.Minutes()) % 60

	c.JSON(http.StatusOK, gin.H{
		"version":             "1.0.0",
		"go_version":          runtime.Version(),
		"go_os":               runtime.GOOS,
		"go_arch":             runtime.GOARCH,
		"uptime_seconds":      int(uptime.Seconds()),
		"uptime_label":        formatUptime(hours, minutes),
		"scheduler_interval":  h.cfg.SchedulerIntervalMin,
		"temp_access_action":  h.cfg.TempAccessAction,
		"auto_backup_enabled": h.cfg.AutoBackupEnabled,
		"auto_backup_cron":    h.cfg.AutoBackupCron,
		"auto_backup_target":  h.cfg.AutoBackupTarget,
		"stats": gin.H{
			"hosts":      totalHosts,
			"instances":  totalInstances,
			"rules":      totalRules,
			"users":      totalUsers,
			"backups":    totalBackups,
			"audit_logs": totalAuditLogs,
			"db_size":    dbSize,
		},
	})
}

func (h *SettingsHandler) PurgeAuditLog(c *gin.Context) {
	type req struct {
		OlderThanDays int `json:"older_than_days"`
	}
	var r req
	if err := c.ShouldBindJSON(&r); err != nil && err != io.EOF {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body: " + err.Error()})
		return
	}
	if r.OlderThanDays == 0 {
		r.OlderThanDays = 90
	}

	cutoff := time.Now().AddDate(0, 0, -r.OlderThanDays)
	result := h.db.Where("created_at < ?", cutoff).Delete(&models.AuditLog{})
	if result.Error != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to purge audit log: " + result.Error.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"message":    "audit log purged",
		"deleted":    result.RowsAffected,
		"older_than": cutoff.Format("2006-01-02"),
		"days":       r.OlderThanDays,
	})
}

// PurgeBackups deletes old pg_hba.conf backups, keeping only the N most
// recent backups per instance. Previously the frontend's "Purge Backups"
// button called /settings/purge-audit instead (a copy-paste leftover),
// which deleted audit log entries while leaving backups untouched and
// reporting false success — this is the endpoint that button should have
// always been calling.
func (h *SettingsHandler) PurgeBackups(c *gin.Context) {
	type req struct {
		KeepPerInstance int `json:"keep_per_instance"`
	}
	var r req
	if err := c.ShouldBindJSON(&r); err != nil && err != io.EOF {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body: " + err.Error()})
		return
	}
	if r.KeepPerInstance <= 0 {
		if saved, err := services.LoadBackupRetention(h.db); err == nil && saved != nil && saved.KeepPerInstance > 0 {
			r.KeepPerInstance = saved.KeepPerInstance
		} else {
			r.KeepPerInstance = services.DefaultKeepPerInstance
		}
	}

	deleted, err := services.PurgeOldBackups(h.db, r.KeepPerInstance)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to purge backups: " + err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"message":           "old backups purged",
		"deleted":           deleted,
		"keep_per_instance": r.KeepPerInstance,
	})
}

// GetBackupRetention returns the saved backup-retention policy, or the
// Settings page's own default if none has been saved yet.
func (h *SettingsHandler) GetBackupRetention(c *gin.Context) {
	saved, err := services.LoadBackupRetention(h.db)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to load retention settings: " + err.Error()})
		return
	}
	keep := services.DefaultKeepPerInstance
	if saved != nil && saved.KeepPerInstance > 0 {
		keep = saved.KeepPerInstance
	}
	c.JSON(http.StatusOK, gin.H{"keep_per_instance": keep})
}

// SaveBackupRetention persists the backup-retention policy. The scheduler's
// nightly job (and the manual Purge Backups button, when it isn't given an
// explicit value) enforce whatever is saved here.
func (h *SettingsHandler) SaveBackupRetention(c *gin.Context) {
	var r services.BackupRetentionSettings
	if err := c.ShouldBindJSON(&r); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if r.KeepPerInstance <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "keep_per_instance must be positive"})
		return
	}
	if err := services.SaveBackupRetention(h.db, r); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to save retention settings: " + err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "retention settings saved", "keep_per_instance": r.KeepPerInstance})
}

// GetNotificationSettings returns the saved notification-channel settings
// with secrets decrypted, so the Settings page can populate its form.
func (h *SettingsHandler) GetNotificationSettings(c *gin.Context) {
	saved, err := services.LoadNotificationSettings(h.db, h.crypto)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to load notification settings: " + err.Error()})
		return
	}
	if saved == nil {
		saved = &services.NotificationSettings{}
		saved.Events.TempExpire = true
		saved.Events.TempWarning = true
		saved.Events.Restore = true
		saved.Events.LoginFailed = true
	}
	c.JSON(http.StatusOK, saved)
}

// SaveNotificationSettings persists the notification-channel settings,
// encrypting secrets (bot/API tokens) at rest the same way SSH keys are.
func (h *SettingsHandler) SaveNotificationSettings(c *gin.Context) {
	var r services.NotificationSettings
	if err := c.ShouldBindJSON(&r); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if err := services.SaveNotificationSettings(h.db, h.crypto, r); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to save notification settings: " + err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "notification settings saved"})
}

func formatUptime(h, m int) string {
	if h == 0 {
		return "< 1 hour"
	}
	days := h / 24
	hrs := h % 24
	if days > 0 {
		return itoa(days) + "d " + itoa(hrs) + "h " + itoa(m) + "m"
	}
	return itoa(hrs) + "h " + itoa(m) + "m"
}

// GetEOLStatus — return EOL status for all PG versions in use
func (h *SettingsHandler) GetEOLStatus(c *gin.Context) {
	pgEOLMap := map[string]string{
		"9.5": "2021-02-11", "9.6": "2021-11-11",
		"10": "2022-11-10", "11": "2023-11-09",
		"12": "2024-11-14", "13": "2025-11-13",
		"14": "2026-11-12", "15": "2027-11-11",
		"16": "2028-11-09", "17": "2029-11-08",
	}

	type VersionInfo struct {
		Version      string `json:"version"`
		EOLDate      string `json:"eol_date"`
		IsEOL        bool   `json:"is_eol"`
		DaysUntilEOL int    `json:"days_until_eol"`
		Instances    int64  `json:"instances"`
	}

	// Get all PG versions in use
	type Row struct {
		PgVersion string
		Count     int64
	}
	var rows []Row
	h.db.Raw(`SELECT pg_version, COUNT(*) as count FROM pg_instances GROUP BY pg_version`).Scan(&rows)

	var versions []VersionInfo
	for _, row := range rows {
		eolDate := pgEOLMap[row.PgVersion]
		isEOL := false
		days := 0
		if eolDate != "" {
			t, _ := time.Parse("2006-01-02", eolDate)
			diff := time.Until(t)
			days = int(diff.Hours() / 24)
			isEOL = diff < 0
		}
		versions = append(versions, VersionInfo{
			Version:      row.PgVersion,
			EOLDate:      eolDate,
			IsEOL:        isEOL,
			DaysUntilEOL: days,
			Instances:    row.Count,
		})
	}

	// Count EOL instances
	eolCount := 0
	for _, v := range versions {
		if v.IsEOL {
			eolCount += int(v.Instances)
		}
	}

	c.JSON(http.StatusOK, gin.H{
		"versions":  versions,
		"eol_count": eolCount,
		"has_eol":   eolCount > 0,
	})
}
