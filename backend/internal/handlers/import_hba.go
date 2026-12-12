package handlers

import (
	"fmt"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pghba-manager/backend/internal/middleware"
	"github.com/pghba-manager/backend/internal/models"
	"github.com/pghba-manager/backend/internal/services"
	"gorm.io/gorm"
)

// ImportHBA — baca pg_hba.conf dari server via SSH, parse dan import ke DB
func (h *InstanceHandler) ImportHBA(c *gin.Context) {
	id, _ := uuid.Parse(c.Param("id"))
	var inst models.PGInstance
	if err := h.db.Preload("Host").First(&inst, "id = ?", id).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "instance not found"})
		return
	}

	if inst.Host.SSHKey == "" {
		c.JSON(http.StatusBadRequest, gin.H{
			"error": "SSH key belum dikonfigurasi. Edit host dan tambahkan SSH private key.",
		})
		return
	}

	result, err := importHBAForInstance(h.db, h.crypto, h.audit, &inst, c.ClientIP())
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}

	claims := middleware.GetClaims(c)
	h.audit.Log(
		&claims.UserID, claims.Username,
		models.EventAddRule,
		fmt.Sprintf("import %s", inst.HBAPath),
		&inst.ID,
		fmt.Sprintf("%s:%d", inst.InstanceName, inst.Port),
		c.ClientIP(),
		map[string]interface{}{
			"action":   "import_hba",
			"imported": result["imported"],
			"skipped":  result["skipped"],
			"failed":   result["failed"],
			"path":     inst.HBAPath,
		},
	)

	c.JSON(http.StatusOK, gin.H{
		"message":  "import complete",
		"instance": inst.InstanceName,
		"port":     inst.Port,
		"path":     inst.HBAPath,
		"imported": result["imported"],
		"skipped":  result["skipped"],
		"failed":   result["failed"],
		"rules":    result["rules"],
	})
}

// BulkImportHBA — import pg_hba.conf dari semua instances sekaligus.
// Instance-instance pada host yang sama berbagi SATU koneksi SSH (lihat
// importHBAWithClient) — dengan fleet yang punya puluhan instance per host,
// membuka koneksi terpisah untuk tiap instance (perilaku lama) membuat bulk
// import lambat dan gampang kena timeout di sisi klien/proxy.
func (h *InstanceHandler) BulkImportHBA(c *gin.Context) {
	type BulkReq struct {
		HostID string `json:"host_id"` // optional — filter by host
	}
	var req BulkReq
	c.ShouldBindJSON(&req)

	// Load instances
	var instances []models.PGInstance
	q := h.db.Preload("Host")
	if req.HostID != "" {
		q = q.Where("host_id = ?", req.HostID)
	}
	q.Find(&instances)

	claims := middleware.GetClaims(c)

	type InstanceResult struct {
		InstanceName string `json:"instance"`
		Port         int    `json:"port"`
		HostName     string `json:"host"`
		HBAPath      string `json:"hba_path"`
		Imported     int    `json:"imported"`
		Skipped      int    `json:"skipped"`
		Failed       int    `json:"failed"`
		Error        string `json:"error,omitempty"`
		Status       string `json:"status"`
	}

	results := []InstanceResult{}
	totalImported := 0
	totalSkipped := 0
	totalFailed := 0
	totalErrors := 0

	// Kelompokkan per host, urutan stabil (biar hasil deterministik).
	var hostOrder []uuid.UUID
	byHost := map[uuid.UUID][]models.PGInstance{}
	for _, inst := range instances {
		if _, seen := byHost[inst.HostID]; !seen {
			hostOrder = append(hostOrder, inst.HostID)
		}
		byHost[inst.HostID] = append(byHost[inst.HostID], inst)
	}

	logInstance := func(inst models.PGInstance, r InstanceResult) {
		h.audit.Log(
			&claims.UserID, claims.Username,
			models.EventAddRule,
			fmt.Sprintf("bulk-import %s", inst.HBAPath),
			&inst.ID,
			fmt.Sprintf("%s:%d", inst.InstanceName, inst.Port),
			c.ClientIP(),
			map[string]interface{}{"imported": r.Imported, "skipped": r.Skipped, "failed": r.Failed},
		)
	}

	for _, hostID := range hostOrder {
		hostInstances := byHost[hostID]
		host := hostInstances[0].Host

		if host.SSHKey == "" {
			for _, inst := range hostInstances {
				r := InstanceResult{InstanceName: inst.InstanceName, Port: inst.Port, HostName: host.Name, HBAPath: inst.HBAPath, Error: "no SSH key", Status: "skipped"}
				totalErrors++
				results = append(results, r)
			}
			continue
		}

		privateKey, err := h.crypto.Decrypt(host.SSHKey)
		if err != nil {
			for _, inst := range hostInstances {
				r := InstanceResult{InstanceName: inst.InstanceName, Port: inst.Port, HostName: host.Name, HBAPath: inst.HBAPath, Error: "failed to decrypt SSH key", Status: "error"}
				totalErrors++
				results = append(results, r)
			}
			continue
		}

		sshClient, err := services.ConnectToHost(h.db, host.ID, host.IPAddress, host.SSHPort, host.SSHUser, privateKey, host.SSHHostKeyFingerprint)
		if err != nil {
			for _, inst := range hostInstances {
				r := InstanceResult{InstanceName: inst.InstanceName, Port: inst.Port, HostName: host.Name, HBAPath: inst.HBAPath, Error: "SSH connection failed: " + err.Error(), Status: "error"}
				totalErrors++
				results = append(results, r)
			}
			continue
		}

		if perr := sshClient.RequireNonPostgresUser(); perr != nil {
			for _, inst := range hostInstances {
				r := InstanceResult{InstanceName: inst.InstanceName, Port: inst.Port, HostName: host.Name, HBAPath: inst.HBAPath, Error: perr.Error(), Status: "error"}
				totalErrors++
				results = append(results, r)
			}
			sshClient.Close()
			continue
		}

		for _, inst := range hostInstances {
			r := InstanceResult{InstanceName: inst.InstanceName, Port: inst.Port, HostName: host.Name, HBAPath: inst.HBAPath}

			result, err := importHBAWithClient(h.db, sshClient, &inst)
			if err != nil {
				r.Error = err.Error()
				r.Status = "error"
				totalErrors++
			} else {
				r.Imported = result["imported"].(int)
				r.Skipped = result["skipped"].(int)
				r.Failed = result["failed"].(int)
				r.Status = "success"
				totalImported += r.Imported
				totalSkipped += r.Skipped
				totalFailed += r.Failed
			}

			results = append(results, r)
			logInstance(inst, r)
		}

		sshClient.Close()
	}

	c.JSON(http.StatusOK, gin.H{
		"message":         "bulk import complete",
		"total_imported":  totalImported,
		"total_skipped":   totalSkipped,
		"total_failed":    totalFailed,
		"total_errors":    totalErrors,
		"total_instances": len(instances),
		"results":         results,
	})
}

// importHBAForInstance — import satu instance, membuka (dan menutup) koneksi
// SSH-nya sendiri. Dipakai oleh endpoint single-instance Import.
func importHBAForInstance(
	db *gorm.DB,
	crypto *services.CryptoService,
	audit *services.AuditService,
	inst *models.PGInstance,
	clientIP string,
) (map[string]interface{}, error) {
	privateKey, err := crypto.Decrypt(inst.Host.SSHKey)
	if err != nil {
		return nil, fmt.Errorf("failed to decrypt SSH key")
	}

	sshClient, err := services.ConnectToHost(db, inst.Host.ID, inst.Host.IPAddress, inst.Host.SSHPort, inst.Host.SSHUser, privateKey, inst.Host.SSHHostKeyFingerprint)
	if err != nil {
		return nil, fmt.Errorf("SSH connection failed: %w", err)
	}
	defer sshClient.Close()
	// Baca pg_hba.conf milik postgres — wajib user non-postgres;
	// sesi postgres + RemoveIPC=yes = IPC/shm disapu saat logout.
	if perr := sshClient.RequireNonPostgresUser(); perr != nil {
		return nil, perr
	}

	return importHBAWithClient(db, sshClient, inst)
}

// importHBAWithClient — logika baca+parse+insert yang sama, tapi memakai
// koneksi SSH yang SUDAH terbuka (tidak membuat atau menutup koneksi
// sendiri). Dipakai oleh BulkImportHBA agar instance-instance pada host yang
// sama berbagi satu koneksi SSH, bukan satu koneksi per instance — dengan
// puluhan instance per host (umum di fleet ini), itu bisa memangkas jumlah
// handshake SSH sampai puluhan kali lipat, yang sebelumnya membuat bulk
// import lambat dan gampang kena timeout.
func importHBAWithClient(
	db *gorm.DB,
	sshClient *services.SSHClient,
	inst *models.PGInstance,
) (map[string]interface{}, error) {
	// cat via sudo agar jalan dari user non-postgres.
	content, err := sshClient.RunAsPostgres("cat " + services.ShellQuotePath(inst.HBAPath))
	if err != nil {
		return nil, fmt.Errorf("failed to read pg_hba.conf: %w", err)
	}

	if content == "" {
		return map[string]interface{}{
			"imported": 0, "skipped": 0, "failed": 0, "rules": []interface{}{},
		}, nil
	}

	rules := services.ParseHBAContent(content, inst.ID)
	imported := 0
	skipped := 0
	failed := 0
	var ruleResults []gin.H

	for _, rule := range rules {
		var existing models.HBARule
		err := db.Where(
			"instance_id = ? AND rule_type = ? AND database = ? AND db_user = ? AND address = ?",
			inst.ID, rule.RuleType, rule.Database, rule.DBUser, rule.Address,
		).First(&existing).Error

		if err == gorm.ErrRecordNotFound {
			newRule := rule
			if createErr := db.Create(&newRule).Error; createErr == nil {
				imported++
				ruleResults = append(ruleResults, gin.H{
					"action":  "imported",
					"type":    rule.RuleType,
					"db":      rule.Database,
					"user":    rule.DBUser,
					"address": rule.Address,
					"method":  rule.AuthMethod,
				})
			} else {
				// Previously silently dropped — a line that parses fine but
				// fails to insert (e.g. a schema mismatch) used to vanish
				// with no trace, leaving "imported" rules permanently out of
				// sync with what's actually on the server.
				failed++
				ruleResults = append(ruleResults, gin.H{
					"action":  "failed",
					"type":    rule.RuleType,
					"db":      rule.Database,
					"user":    rule.DBUser,
					"address": rule.Address,
					"method":  rule.AuthMethod,
					"error":   createErr.Error(),
				})
			}
		} else if err == nil {
			skipped++
		}
	}

	return map[string]interface{}{
		"imported": imported,
		"skipped":  skipped,
		"failed":   failed,
		"rules":    ruleResults,
	}, nil
}
