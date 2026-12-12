package handlers

import (
	"fmt"
	"log"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pghba-manager/backend/internal/middleware"
	"github.com/pghba-manager/backend/internal/models"
	"github.com/pghba-manager/backend/internal/services"
	"gorm.io/gorm"
)

type RuleHandler struct {
	db     *gorm.DB
	audit  *services.AuditService
	hba    *services.HBAService
	writer *services.HBAWriter
}

func NewRuleHandler(db *gorm.DB, audit *services.AuditService, hba *services.HBAService, crypto *services.CryptoService) *RuleHandler {
	return &RuleHandler{db: db, audit: audit, hba: hba, writer: services.NewHBAWriter(db, audit, crypto)}
}

func (h *RuleHandler) List(c *gin.Context) {
	var rules []models.HBARule
	q := h.db.Preload("Instance").Preload("Instance.Host")
	if iid := c.Query("instance_id"); iid != "" {
		q = q.Where("instance_id = ?", iid)
	}
	q.Order("rule_order ASC, created_at ASC").Find(&rules)
	c.JSON(http.StatusOK, rules)
}

type createRuleReq struct {
	InstanceID string            `json:"instance_id"  binding:"required"`
	RuleType   models.RuleType   `json:"rule_type"`
	Database   string            `json:"database"`
	DBUser     string            `json:"db_user"`
	Address    string            `json:"address"`
	AuthMethod models.AuthMethod `json:"auth_method"`
	Comment    string            `json:"comment"`
	RuleOrder  int               `json:"rule_order"`
}

func (h *RuleHandler) Create(c *gin.Context) {
	var req createRuleReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	claims := middleware.GetClaims(c)
	uid := claims.UserID
	iid, _ := uuid.Parse(req.InstanceID)

	rule := &models.HBARule{
		InstanceID:  iid,
		RuleType:    req.RuleType,
		Database:    req.Database,
		DBUser:      req.DBUser,
		Address:     req.Address,
		AuthMethod:  req.AuthMethod,
		Comment:     req.Comment,
		RuleOrder:   req.RuleOrder,
		Enabled:     true,
		CreatedByID: &uid,
	}
	if err := h.db.Create(rule).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to create rule: " + err.Error()})
		return
	}

	// Write-back immediately — a rule that only exists in the database but
	// was never pushed to the live pg_hba.conf looks "Enabled" in the UI
	// while real connections to the server are still rejected.
	if err := h.writer.WriteAndReload(iid, &uid, claims.Username, c.ClientIP()); err != nil {
		h.db.Delete(rule)
		c.JSON(http.StatusBadGateway, gin.H{"error": "failed to sync new rule to pg_hba.conf on the server: " + err.Error()})
		return
	}

	h.db.Preload("Instance").Preload("Instance.Host").First(rule, "id = ?", rule.ID)

	h.audit.Log(&uid, claims.Username, models.EventAddRule,
		rule.Address, &iid,
		rule.Instance.InstanceName+":"+fmt.Sprint(rule.Instance.Port), c.ClientIP(),
		map[string]interface{}{"rule_type": rule.RuleType, "method": rule.AuthMethod})

	c.JSON(http.StatusCreated, rule)
}

func (h *RuleHandler) Update(c *gin.Context) {
	id, _ := uuid.Parse(c.Param("id"))
	var rule models.HBARule
	if err := h.db.Preload("Instance").First(&rule, "id = ?", id).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "rule not found"})
		return
	}
	var req createRuleReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	h.hba.CreateBackup(rule.InstanceID, "before_edit", "auto-backup before edit rule", nil)

	previous := map[string]interface{}{
		"rule_type":   rule.RuleType,
		"database":    rule.Database,
		"db_user":     rule.DBUser,
		"address":     rule.Address,
		"auth_method": rule.AuthMethod,
		"comment":     rule.Comment,
		"rule_order":  rule.RuleOrder,
	}
	if err := h.db.Model(&rule).Updates(map[string]interface{}{
		"rule_type":   req.RuleType,
		"database":    req.Database,
		"db_user":     req.DBUser,
		"address":     req.Address,
		"auth_method": req.AuthMethod,
		"comment":     req.Comment,
		"rule_order":  req.RuleOrder,
	}).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to update rule: " + err.Error()})
		return
	}
	claims := middleware.GetClaims(c)

	// Write-back immediately so an edited rule's effect on the server
	// matches what the UI shows right away, same as Create.
	if err := h.writer.WriteAndReload(rule.InstanceID, &claims.UserID, claims.Username, c.ClientIP()); err != nil {
		h.db.Model(&rule).Updates(previous)
		c.JSON(http.StatusBadGateway, gin.H{"error": "update reverted — failed to sync to pg_hba.conf on the server: " + err.Error()})
		return
	}

	h.audit.Log(&claims.UserID, claims.Username, models.EventEditRule, rule.Address, &rule.InstanceID, "", c.ClientIP(), nil)
	c.JSON(http.StatusOK, rule)
}

func (h *RuleHandler) Delete(c *gin.Context) {
	id, _ := uuid.Parse(c.Param("id"))
	var rule models.HBARule
	if err := h.db.First(&rule, "id = ?", id).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "rule not found"})
		return
	}
	h.hba.CreateBackup(rule.InstanceID, "before_delete", "auto-backup before delete rule", nil)
	if err := h.db.Delete(&rule).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to delete rule: " + err.Error()})
		return
	}
	claims := middleware.GetClaims(c)
	h.audit.Log(&claims.UserID, claims.Username, models.EventDeleteRule, rule.Address, &rule.InstanceID, "", c.ClientIP(), nil)

	// The row is already gone from the DB — this is a "revoke"-shaped write-
	// back failure, not a "grant" one: honor the delete (don't resurrect the
	// row) but surface loudly that the rule may still be physically present
	// on the server until this is retried.
	if err := h.writer.WriteAndReload(rule.InstanceID, &claims.UserID, claims.Username, c.ClientIP()); err != nil {
		log.Printf("[rules] write-back failed after delete for instance %s: %v", rule.InstanceID, err)
		c.JSON(http.StatusOK, gin.H{
			"message":           "rule deleted in database, but failed to sync pg_hba.conf on the server",
			"write_back_failed": true,
			"warning":           "The deleted rule may still be physically active on the server until this is retried: " + err.Error(),
		})
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "rule deleted"})
}

func (h *RuleHandler) Enable(c *gin.Context) {
	id, _ := uuid.Parse(c.Param("id"))
	var rule models.HBARule
	if err := h.db.First(&rule, "id = ?", id).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "rule not found"})
		return
	}
	if err := h.db.Model(&rule).Update("enabled", true).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to enable rule: " + err.Error()})
		return
	}
	claims := middleware.GetClaims(c)

	// Enabling is "grant"-shaped: if the write-back fails, roll back to
	// disabled rather than leave the UI showing "Enabled" for a rule that
	// was never actually pushed to the server's pg_hba.conf.
	if err := h.writer.WriteAndReload(rule.InstanceID, &claims.UserID, claims.Username, c.ClientIP()); err != nil {
		h.db.Model(&rule).Update("enabled", false)
		c.JSON(http.StatusBadGateway, gin.H{"error": "rule reverted — failed to sync to pg_hba.conf on the server: " + err.Error()})
		return
	}

	h.audit.Log(&claims.UserID, claims.Username, models.EventEnableRule, rule.Address, &rule.InstanceID, "", c.ClientIP(), nil)
	c.JSON(http.StatusOK, gin.H{"enabled": true})
}

func (h *RuleHandler) Disable(c *gin.Context) {
	id, _ := uuid.Parse(c.Param("id"))
	var rule models.HBARule
	if err := h.db.First(&rule, "id = ?", id).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "rule not found"})
		return
	}
	if err := h.db.Model(&rule).Update("enabled", false).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to disable rule: " + err.Error()})
		return
	}
	claims := middleware.GetClaims(c)
	h.audit.Log(&claims.UserID, claims.Username, models.EventDisableRule, rule.Address, &rule.InstanceID, "", c.ClientIP(), nil)

	// Disabling is "revoke"-shaped: honor the DB intent even if write-back
	// fails, but surface it loudly — the rule may still be physically live.
	if err := h.writer.WriteAndReload(rule.InstanceID, &claims.UserID, claims.Username, c.ClientIP()); err != nil {
		log.Printf("[rules] write-back failed after disable for instance %s: %v", rule.InstanceID, err)
		c.JSON(http.StatusOK, gin.H{
			"enabled":           false,
			"write_back_failed": true,
			"warning":           "Access may still be physically active on the server until this is retried: " + err.Error(),
		})
		return
	}
	c.JSON(http.StatusOK, gin.H{"enabled": false})
}

// SetTemporary — set existing rule as temporary with expiry time
type setTempReq struct {
	DurationValue int                     `json:"duration_value" binding:"required,min=1"`
	DurationUnit  models.TempDurationUnit `json:"duration_unit"  binding:"required"`
	Reason        string                  `json:"reason"`
}

func (h *RuleHandler) SetTemporary(c *gin.Context) {
	id, _ := uuid.Parse(c.Param("id"))
	var rule models.HBARule
	if err := h.db.Preload("Instance").First(&rule, "id = ?", id).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "rule not found"})
		return
	}

	var req setTempReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	claims := middleware.GetClaims(c)
	uid := claims.UserID

	// Calculate expiry
	expiresAt := calcRuleExpiry(req.DurationValue, req.DurationUnit)

	// Mark rule as temporary
	previousComment := rule.Comment
	previousEnabled := rule.Enabled
	comment := fmt.Sprintf("Temporary access — expires %s", expiresAt.UTC().Format(time.RFC3339))
	if err := h.db.Model(&rule).Updates(map[string]interface{}{
		"is_temporary": true,
		"comment":      comment,
		"enabled":      true,
	}).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to mark rule as temporary: " + err.Error()})
		return
	}

	// Create temp_access record to track expiry
	ta := &models.TempAccess{
		RuleID:        rule.ID,
		InstanceID:    rule.InstanceID,
		GrantedByID:   uid,
		DurationValue: req.DurationValue,
		DurationUnit:  req.DurationUnit,
		ExpiresAt:     expiresAt,
		Reason:        req.Reason,
	}
	if err := h.db.Create(ta).Error; err != nil {
		// Without this row the expiry scheduler has nothing to find —
		// roll the rule back to permanent instead of leaving it flagged
		// is_temporary with no tracked expiry.
		h.db.Model(&rule).Updates(map[string]interface{}{"is_temporary": false, "comment": previousComment, "enabled": previousEnabled})
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to create temp access tracking: " + err.Error()})
		return
	}

	// This forces enabled=true like Enable() does — same "grant"-shaped
	// rollback if the write-back fails, so the UI never shows a rule as
	// temporary-and-enabled when it was never actually pushed to the server.
	if err := h.writer.WriteAndReload(rule.InstanceID, &uid, claims.Username, c.ClientIP()); err != nil {
		h.db.Delete(ta)
		h.db.Model(&rule).Updates(map[string]interface{}{"is_temporary": false, "comment": previousComment, "enabled": previousEnabled})
		c.JSON(http.StatusBadGateway, gin.H{"error": "set-temporary reverted — failed to sync to pg_hba.conf on the server: " + err.Error()})
		return
	}

	h.audit.Log(&uid, claims.Username, models.EventGrantTempAccess,
		rule.Address, &rule.InstanceID,
		fmt.Sprintf("%s:%d", rule.Instance.InstanceName, rule.Instance.Port),
		c.ClientIP(),
		map[string]interface{}{
			"duration":   req.DurationValue,
			"unit":       req.DurationUnit,
			"expires_at": expiresAt,
			"reason":     req.Reason,
		})

	c.JSON(http.StatusOK, gin.H{
		"message":    "rule set as temporary",
		"rule_id":    rule.ID,
		"expires_at": expiresAt,
		"reason":     req.Reason,
	})
}

func calcRuleExpiry(value int, unit models.TempDurationUnit) time.Time {
	now := time.Now()
	switch unit {
	case models.DurMinutes:
		return now.Add(time.Duration(value) * time.Minute)
	case models.DurHours:
		return now.Add(time.Duration(value) * time.Hour)
	case models.DurDays:
		return now.AddDate(0, 0, value)
	case models.DurWeeks:
		return now.AddDate(0, 0, value*7)
	case models.DurMonths:
		return now.AddDate(0, value, 0)
	default:
		return now.Add(time.Duration(value) * time.Hour)
	}
}

// Reorder — update rule_order for multiple rules at once
func (h *RuleHandler) Reorder(c *gin.Context) {
	type reorderItem struct {
		ID    string `json:"id"`
		Order int    `json:"order"`
	}
	type reorderReq struct {
		Rules []reorderItem `json:"rules" binding:"required"`
	}
	var req reorderReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	claims := middleware.GetClaims(c)

	failed := 0
	for _, item := range req.Rules {
		if err := h.db.Model(&models.HBARule{}).Where("id = ?", item.ID).
			Update("rule_order", item.Order).Error; err != nil {
			failed++
			log.Printf("[rules] reorder: failed to update rule_order for rule %s: %v", item.ID, err)
		}
	}

	// Get instance_id from first rule for write-back
	if len(req.Rules) > 0 {
		var rule models.HBARule
		if err := h.db.First(&rule, "id = ?", req.Rules[0].ID).Error; err == nil {
			uid := claims.UserID
			instanceID := rule.InstanceID
			go func() {
				if err := h.writer.WriteAndReload(instanceID, &uid, claims.Username, c.ClientIP()); err != nil {
					log.Printf("[rules] reorder: write-back to pg_hba.conf failed for instance %s: %v", instanceID, err)
				}
			}()
		}
	}

	h.audit.Log(&claims.UserID, claims.Username, models.EventEditRule,
		"reorder rules", nil, "", c.ClientIP(),
		map[string]interface{}{"count": len(req.Rules), "failed": failed})

	c.JSON(http.StatusOK, gin.H{"message": "rules reordered", "count": len(req.Rules), "failed": failed})
}

// CloneRules — copy rules dari instance A ke instance B
func (h *RuleHandler) CloneRules(c *gin.Context) {
	type cloneReq struct {
		SourceInstanceID  string `json:"source_instance_id" binding:"required"`
		TargetInstanceID  string `json:"target_instance_id" binding:"required"`
		OverwriteExisting bool   `json:"overwrite_existing"`
		WriteBack         bool   `json:"write_back"`
	}
	var req cloneReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	claims := middleware.GetClaims(c)
	uid := claims.UserID

	srcID, _ := uuid.Parse(req.SourceInstanceID)
	dstID, _ := uuid.Parse(req.TargetInstanceID)

	if srcID == dstID {
		c.JSON(http.StatusBadRequest, gin.H{"error": "source and target must be different"})
		return
	}

	// Verify both instances exist
	var src, dst models.PGInstance
	if err := h.db.Preload("Host").First(&src, "id = ?", srcID).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "source instance not found"})
		return
	}
	if err := h.db.Preload("Host").First(&dst, "id = ?", dstID).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "target instance not found"})
		return
	}

	// Load source rules (non-temporary only)
	var srcRules []models.HBARule
	h.db.Where("instance_id = ? AND is_temporary = false", srcID).
		Order("rule_order ASC").Find(&srcRules)

	if len(srcRules) == 0 {
		c.JSON(http.StatusOK, gin.H{
			"message": "no rules to clone",
			"cloned":  0, "skipped": 0,
		})
		return
	}

	// Backup target before clone
	h.hba.CreateBackup(dstID, "before_clone",
		fmt.Sprintf("auto-backup before clone from %s:%d", src.InstanceName, src.Port), &uid)

	// If overwrite: delete existing non-temporary rules in target
	if req.OverwriteExisting {
		if err := h.db.Where("instance_id = ? AND is_temporary = false", dstID).Delete(&models.HBARule{}).Error; err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to clear existing rules on target: " + err.Error()})
			return
		}
	}

	cloned := 0
	skipped := 0

	for _, rule := range srcRules {
		// Check for duplicate
		if !req.OverwriteExisting {
			var existing models.HBARule
			err := h.db.Where(
				"instance_id = ? AND rule_type = ? AND database = ? AND db_user = ? AND address = ?",
				dstID, rule.RuleType, rule.Database, rule.DBUser, rule.Address,
			).First(&existing).Error
			if err == nil {
				skipped++
				continue
			}
		}

		newRule := models.HBARule{
			InstanceID:  dstID,
			RuleType:    rule.RuleType,
			Database:    rule.Database,
			DBUser:      rule.DBUser,
			Address:     rule.Address,
			AuthMethod:  rule.AuthMethod,
			Comment:     rule.Comment,
			RuleOrder:   rule.RuleOrder,
			Enabled:     rule.Enabled,
			IsTemporary: false,
			CreatedByID: &uid,
		}

		if err := h.db.Create(&newRule).Error; err == nil {
			cloned++
		}
	}

	// Write-back if requested
	if req.WriteBack && cloned > 0 {
		go func() {
			if err := h.writer.WriteAndReload(dstID, &uid, claims.Username, c.ClientIP()); err != nil {
				log.Printf("[rules] clone: write-back to pg_hba.conf failed for instance %s: %v", dstID, err)
			}
		}()
	}

	h.audit.Log(&uid, claims.Username, models.EventAddRule,
		fmt.Sprintf("clone from %s:%d to %s:%d", src.InstanceName, src.Port, dst.InstanceName, dst.Port),
		&dstID, fmt.Sprintf("%s:%d", dst.InstanceName, dst.Port), c.ClientIP(),
		map[string]interface{}{
			"source":    fmt.Sprintf("%s:%d", src.InstanceName, src.Port),
			"target":    fmt.Sprintf("%s:%d", dst.InstanceName, dst.Port),
			"cloned":    cloned,
			"skipped":   skipped,
			"overwrite": req.OverwriteExisting,
		})

	c.JSON(http.StatusOK, gin.H{
		"message":    "clone complete",
		"source":     fmt.Sprintf("%s:%d @ %s", src.InstanceName, src.Port, src.Host.Name),
		"target":     fmt.Sprintf("%s:%d @ %s", dst.InstanceName, dst.Port, dst.Host.Name),
		"cloned":     cloned,
		"skipped":    skipped,
		"write_back": req.WriteBack && cloned > 0,
	})
}
