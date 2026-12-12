package services

import (
	"bytes"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/smtp"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/pghba-manager/backend/internal/config"
	"gorm.io/gorm"
)

type Notifier struct {
	cfg    *config.Config
	db     *gorm.DB
	crypto *CryptoService
}

func NewNotifier(cfg *config.Config, db *gorm.DB, crypto *CryptoService) *Notifier {
	return &Notifier{cfg: cfg, db: db, crypto: crypto}
}

type TempAccessAlert struct {
	IPAddress     string
	Database      string
	DBUser        string
	InstanceLabel string
	HostName      string
	GrantedBy     string
	ExpiresAt     time.Time
	MinutesLeft   int
	Reason        string
}

// effectiveChannels resolves which channels/events are active right now.
// Settings saved on the Settings page (DB-backed) take priority; when
// nothing has been saved yet it falls back to the .env-based config.Config
// exactly as before, so existing env-only deployments keep working unchanged.
type effectiveChannels struct {
	usingDB bool

	telegramEnabled bool
	telegramToken   string
	telegramChatID  string

	emailEnabled bool
	smtpHost     string
	smtpPort     int
	smtpFrom     string
	smtpTo       string

	waEnabled bool
	waToken   string
	waPhone   string

	eventTempExpire  bool
	eventTempWarning bool
	eventHostOffline bool
	eventRestore     bool
	eventLoginFailed bool
}

func (n *Notifier) effective() effectiveChannels {
	var ec effectiveChannels

	if n.db != nil {
		if saved, err := LoadNotificationSettings(n.db, n.crypto); err == nil && saved != nil {
			ec.usingDB = true
			ec.telegramEnabled = saved.Telegram.Enabled && saved.Telegram.Token != "" && saved.Telegram.ChatID != ""
			ec.telegramToken = saved.Telegram.Token
			ec.telegramChatID = saved.Telegram.ChatID
			ec.emailEnabled = saved.Email.Enabled && saved.Email.Host != ""
			ec.smtpHost = saved.Email.Host
			ec.smtpPort = saved.Email.Port
			ec.smtpFrom = saved.Email.From
			ec.smtpTo = saved.Email.To
			ec.waEnabled = saved.WhatsApp.Enabled && saved.WhatsApp.FonnteToken != "" && saved.WhatsApp.Phone != ""
			ec.waToken = saved.WhatsApp.FonnteToken
			ec.waPhone = saved.WhatsApp.Phone
			ec.eventTempExpire = saved.Events.TempExpire
			ec.eventTempWarning = saved.Events.TempWarning
			ec.eventHostOffline = saved.Events.HostOffline
			ec.eventRestore = saved.Events.Restore
			ec.eventLoginFailed = saved.Events.LoginFailed
			return ec
		}
	}

	// Fallback: no settings saved via the UI yet — behave exactly like
	// before the Settings page was wired to the backend.
	ec.telegramEnabled = n.cfg.TelegramToken != "" && n.cfg.TelegramChatID != ""
	ec.telegramToken = n.cfg.TelegramToken
	ec.telegramChatID = n.cfg.TelegramChatID
	ec.emailEnabled = n.cfg.SMTPEnabled && n.cfg.SMTPHost != ""
	ec.smtpHost = n.cfg.SMTPHost
	ec.smtpPort = n.cfg.SMTPPort
	ec.smtpFrom = n.cfg.SMTPFrom
	ec.smtpTo = n.cfg.SMTPTo
	ec.eventTempExpire = true
	ec.eventTempWarning = true
	ec.eventHostOffline = true
	ec.eventRestore = true
	ec.eventLoginFailed = true
	return ec
}

func (n *Notifier) SendTempAccessWarning(alerts []TempAccessAlert) {
	if len(alerts) == 0 {
		return
	}
	ec := n.effective()
	if !ec.usingDB && !n.cfg.NotifyEnabled {
		return
	}
	if !ec.eventTempWarning {
		return
	}

	subject := fmt.Sprintf("[PGHBA Manager] ⚠️ %d Temporary Access Expiring Soon", len(alerts))
	body := buildEmailBody(alerts)

	if ec.emailEnabled {
		go func() {
			if err := n.sendEmail(ec, subject, body); err != nil {
				log.Printf("[notifier] email failed: %v", err)
			} else {
				log.Printf("[notifier] email sent for %d expiring temp access", len(alerts))
			}
		}()
	}

	if ec.telegramEnabled {
		go func() {
			msg := buildTelegramMsg(alerts)
			if err := n.sendTelegram(ec, msg); err != nil {
				log.Printf("[notifier] telegram failed: %v", err)
			}
		}()
	}

	if ec.waEnabled {
		go func() {
			msg := buildWhatsAppMsg(alerts)
			if err := n.sendFonnte(ec, msg); err != nil {
				log.Printf("[notifier] whatsapp failed: %v", err)
			}
		}()
	}
}

func (n *Notifier) SendTempAccessExpired(alerts []TempAccessAlert) {
	if len(alerts) == 0 {
		return
	}
	ec := n.effective()
	if !ec.usingDB && !n.cfg.NotifyEnabled {
		return
	}
	if !ec.eventTempExpire {
		return
	}

	subject := fmt.Sprintf("[PGHBA Manager] 🔒 %d Temporary Access Expired", len(alerts))
	body := buildExpiredEmailBody(alerts)

	if ec.emailEnabled {
		go func() {
			if err := n.sendEmail(ec, subject, body); err != nil {
				log.Printf("[notifier] expired email failed: %v", err)
			}
		}()
	}

	if ec.telegramEnabled {
		go func() {
			msg := buildExpiredTelegramMsg(alerts)
			n.sendTelegram(ec, msg)
		}()
	}

	if ec.waEnabled {
		go func() {
			msg := buildExpiredWhatsAppMsg(alerts)
			if err := n.sendFonnte(ec, msg); err != nil {
				log.Printf("[notifier] expired whatsapp failed: %v", err)
			}
		}()
	}
}

// SendBackupRestored notifies that a pg_hba.conf backup was restored —
// gated by the "Backup restored" event toggle on the Settings page.
func (n *Notifier) SendBackupRestored(instanceLabel, filename, username string, imported, failed int) {
	ec := n.effective()
	if !ec.usingDB && !n.cfg.NotifyEnabled {
		return
	}
	if !ec.eventRestore {
		return
	}

	msg := fmt.Sprintf(
		"♻️ <b>PGHBA Manager — Backup Restored</b>\n\nInstance: <code>%s</code>\nFile: %s\nBy: %s\nRules imported: %d%s",
		instanceLabel, filename, username, imported,
		func() string {
			if failed > 0 {
				return fmt.Sprintf(" (%d failed)", failed)
			}
			return ""
		}(),
	)

	if ec.telegramEnabled {
		go n.sendTelegram(ec, msg)
	}
	if ec.waEnabled {
		go n.sendFonnte(ec, strings.NewReplacer("<b>", "", "</b>", "", "<code>", "", "</code>", "").Replace(msg))
	}
}

// SendLoginFailed notifies about a failed login attempt — gated by the
// "Login failed (brute force)" event toggle on the Settings page.
func (n *Notifier) SendLoginFailed(username, clientIP string) {
	ec := n.effective()
	if !ec.usingDB && !n.cfg.NotifyEnabled {
		return
	}
	if !ec.eventLoginFailed {
		return
	}

	msg := fmt.Sprintf(
		"🔴 <b>PGHBA Manager — Login Failed</b>\n\nUsername: <code>%s</code>\nFrom IP: <code>%s</code>\nTime: %s",
		username, clientIP, time.Now().Format("2006-01-02 15:04:05"),
	)

	if ec.telegramEnabled {
		go n.sendTelegram(ec, msg)
	}
}

func (n *Notifier) sendEmail(ec effectiveChannels, subject, body string) error {
	addr := net.JoinHostPort(ec.smtpHost, strconv.Itoa(ec.smtpPort))
	var auth smtp.Auth
	if n.cfg.SMTPUser != "" {
		auth = smtp.PlainAuth("", n.cfg.SMTPUser, n.cfg.SMTPPass, ec.smtpHost)
	}

	msg := []byte(fmt.Sprintf(
		"From: %s\r\nTo: %s\r\nSubject: %s\r\nMIME-Version: 1.0\r\nContent-Type: text/html; charset=utf-8\r\n\r\n%s",
		ec.smtpFrom, ec.smtpTo, subject, body,
	))

	return smtp.SendMail(addr, auth, ec.smtpFrom, strings.Split(ec.smtpTo, ","), msg)
}

func (n *Notifier) sendTelegram(ec effectiveChannels, msg string) error {
	url := fmt.Sprintf("https://api.telegram.org/bot%s/sendMessage", ec.telegramToken)
	payload := fmt.Sprintf(`{"chat_id":"%s","text":"%s","parse_mode":"HTML"}`,
		ec.telegramChatID,
		strings.ReplaceAll(msg, `"`, `\"`))
	resp, err := http.Post(url, "application/json", bytes.NewBufferString(payload))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

// sendFonnte sends a WhatsApp message via the Fonnte API
// (https://fonnte.com/) — the same provider the Settings page's test send
// used to hit directly from the browser.
func (n *Notifier) sendFonnte(ec effectiveChannels, msg string) error {
	form := url.Values{}
	form.Set("target", ec.waPhone)
	form.Set("message", msg)

	req, err := http.NewRequest(http.MethodPost, "https://api.fonnte.com/send", strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Authorization", ec.waToken)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("fonnte returned status %d", resp.StatusCode)
	}
	return nil
}

func buildEmailBody(alerts []TempAccessAlert) string {
	var sb strings.Builder
	sb.WriteString(`<html><body style="font-family:monospace;background:#0d1117;color:#e6edf3;padding:20px">`)
	sb.WriteString(`<h2 style="color:#f0883e">⚠️ Temporary Access Expiring Soon</h2>`)
	sb.WriteString(`<table style="border-collapse:collapse;width:100%">`)
	sb.WriteString(`<tr style="background:#161b22"><th style="padding:8px;text-align:left;border:1px solid #30363d">IP Address</th><th style="padding:8px;border:1px solid #30363d">Instance</th><th style="padding:8px;border:1px solid #30363d">Expires In</th><th style="padding:8px;border:1px solid #30363d">Granted By</th></tr>`)

	for _, a := range alerts {
		color := "#f0883e"
		if a.MinutesLeft <= 5 {
			color = "#ff7b72"
		}
		sb.WriteString(fmt.Sprintf(
			`<tr><td style="padding:8px;border:1px solid #30363d;color:#58a6ff">%s</td><td style="padding:8px;border:1px solid #30363d">%s</td><td style="padding:8px;border:1px solid #30363d;color:%s;font-weight:bold">%d minutes</td><td style="padding:8px;border:1px solid #30363d">%s</td></tr>`,
			a.IPAddress, a.InstanceLabel, color, a.MinutesLeft, a.GrantedBy,
		))
	}
	sb.WriteString(`</table>`)
	sb.WriteString(`<p style="color:#8b949e;margin-top:16px">PGHBA Manager — PostgreSQL HBA Centralized Management</p>`)
	sb.WriteString(`</body></html>`)
	return sb.String()
}

func buildExpiredEmailBody(alerts []TempAccessAlert) string {
	var sb strings.Builder
	sb.WriteString(`<html><body style="font-family:monospace;background:#0d1117;color:#e6edf3;padding:20px">`)
	sb.WriteString(`<h2 style="color:#3fb950">🔒 Temporary Access Expired</h2>`)
	for _, a := range alerts {
		sb.WriteString(fmt.Sprintf(`<p>✅ <strong>%s</strong> → %s (granted by %s) has expired</p>`, a.IPAddress, a.InstanceLabel, a.GrantedBy))
	}
	sb.WriteString(`</body></html>`)
	return sb.String()
}

func buildTelegramMsg(alerts []TempAccessAlert) string {
	var sb strings.Builder
	sb.WriteString("⚠️ <b>PGHBA Manager — Temp Access Expiring</b>\n\n")
	for _, a := range alerts {
		emoji := "🟡"
		if a.MinutesLeft <= 5 {
			emoji = "🔴"
		}
		sb.WriteString(fmt.Sprintf("%s <code>%s</code> → %s\nExpires in <b>%dm</b> | By: %s\n\n",
			emoji, a.IPAddress, a.InstanceLabel, a.MinutesLeft, a.GrantedBy))
	}
	return sb.String()
}

func buildExpiredTelegramMsg(alerts []TempAccessAlert) string {
	var sb strings.Builder
	sb.WriteString("🔒 <b>PGHBA Manager — Temp Access Expired</b>\n\n")
	for _, a := range alerts {
		sb.WriteString(fmt.Sprintf("✅ <code>%s</code> → %s (by %s)\n", a.IPAddress, a.InstanceLabel, a.GrantedBy))
	}
	return sb.String()
}

func buildWhatsAppMsg(alerts []TempAccessAlert) string {
	var sb strings.Builder
	sb.WriteString("⚠️ PGHBA Manager — Temp Access Expiring\n\n")
	for _, a := range alerts {
		sb.WriteString(fmt.Sprintf("%s → %s\nExpires in %dm | By: %s\n\n", a.IPAddress, a.InstanceLabel, a.MinutesLeft, a.GrantedBy))
	}
	return sb.String()
}

func buildExpiredWhatsAppMsg(alerts []TempAccessAlert) string {
	var sb strings.Builder
	sb.WriteString("🔒 PGHBA Manager — Temp Access Expired\n\n")
	for _, a := range alerts {
		sb.WriteString(fmt.Sprintf("%s → %s (by %s)\n", a.IPAddress, a.InstanceLabel, a.GrantedBy))
	}
	return sb.String()
}

// SendRaw sends a raw Telegram message for alerts that aren't tied to one
// of the Settings page's per-event toggles (e.g. a pg_hba.conf write-back
// failing even after retry) — only the master enable/channel gates apply.
func (n *Notifier) SendRaw(msg string) {
	ec := n.effective()
	if !ec.usingDB && !n.cfg.NotifyEnabled {
		return
	}
	if !ec.telegramEnabled {
		return
	}
	go func() {
		if err := n.sendTelegram(ec, msg); err != nil {
			log.Printf("[notifier] SendRaw failed: %v", err)
		}
	}()
}

// SendHostOffline notifies that a host went offline — gated by the "Host
// goes offline" event toggle on the Settings page.
func (n *Notifier) SendHostOffline(msg string) {
	ec := n.effective()
	if !ec.usingDB && !n.cfg.NotifyEnabled {
		return
	}
	if !ec.eventHostOffline || !ec.telegramEnabled {
		return
	}
	go func() {
		if err := n.sendTelegram(ec, msg); err != nil {
			log.Printf("[notifier] SendHostOffline failed: %v", err)
		}
	}()
}
