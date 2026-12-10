package main

import (
	"crypto/tls"
	"fmt"
	"mime"
	"net"
	"net/smtp"
	"os"
	"strconv"
	"strings"
	"time"
)

var typeLabels = map[string]string{
	TypeUnresponsive:   "Unresponsive VM",
	TypeFailingJob:     "Failing job",
	TypeResurrectorOff: "Resurrector off",
	TypeCPUPressure:    "CPU pressure",
	TypeMemoryPressure: "Memory pressure",
	TypeSwapPressure:   "Swap pressure",
	TypeDiskPressure:   "Disk pressure",
	TypeInodePressure:  "Inode pressure",
	TypeMonitorError:   "Health check error",
}

// SubjectPrefix starts every email the monitor sends, so one mail rule
// matches them all: "[Alert] Tanzu <foundation name>: ".
func SubjectPrefix(cfg *Config) string {
	return fmt.Sprintf("[Alert] Tanzu %s: ", cfg.FoundationName)
}

func Subject(cfg *Config, n *Notification) string {
	prefix := SubjectPrefix(cfg)
	active := len(n.New) + len(n.Active)
	if active == 0 {
		return fmt.Sprintf("%sRESOLVED - all %d issue(s) cleared", prefix, len(n.Resolved))
	}
	// Put the single new issue in the subject so it can be triaged from the inbox.
	if len(n.New) == 1 && len(n.Resolved) == 0 && len(n.Active) == 0 {
		return prefix + n.New[0].Issue.Summary
	}
	var parts []string
	if len(n.New) > 0 {
		parts = append(parts, fmt.Sprintf("%d new", len(n.New)))
	}
	if len(n.Resolved) > 0 {
		parts = append(parts, fmt.Sprintf("%d resolved", len(n.Resolved)))
	}
	if len(n.Active) > 0 {
		parts = append(parts, fmt.Sprintf("%d ongoing", len(n.Active)))
	}
	if len(n.New) == 0 && len(n.Resolved) == 0 {
		return prefix + "REMINDER - " + strings.Join(parts, ", ")
	}
	return prefix + strings.Join(parts, ", ")
}

func Body(cfg *Config, n *Notification) string {
	var b strings.Builder
	active := len(n.New) + len(n.Active)
	fmt.Fprintf(&b, "Foundation : %s\n", cfg.FoundationName)
	fmt.Fprintf(&b, "Checked at : %s\n", n.Time.UTC().Format("2006-01-02 15:04:05 MST"))
	if active == 0 {
		fmt.Fprintf(&b, "Status     : HEALTHY - all previously reported issues have cleared\n")
	} else {
		fmt.Fprintf(&b, "Status     : UNHEALTHY - %d active issue(s)\n", active)
	}

	section := func(title string, items []*Tracked, resolved bool) {
		if len(items) == 0 {
			return
		}
		heading := fmt.Sprintf("%s (%d)", title, len(items))
		fmt.Fprintf(&b, "\n%s\n%s\n", heading, strings.Repeat("=", len(heading)))
		for i, t := range items {
			is := t.Issue
			fmt.Fprintf(&b, "\n%d. %s\n", i+1, is.Summary)
			field := func(name, value string) {
				if value != "" {
					fmt.Fprintf(&b, "   %-11s: %s\n", name, value)
				}
			}
			field("Type", typeLabels[is.Type])
			field("Deployment", is.Deployment)
			inst := is.Instance
			if inst != "" && is.Index != "" {
				inst += " (index " + is.Index + ")"
			}
			field("Instance", inst)
			field("VM ID", is.VMCID)
			field("IP address", strings.Join(is.IPs, ", "))
			field("AZ", is.AZ)
			field("Detail", is.Detail)
			field("First seen", t.FirstSeen.UTC().Format("2006-01-02 15:04:05 MST"))
			if resolved {
				field("Resolved", "no longer detected at "+n.Time.UTC().Format("2006-01-02 15:04:05 MST"))
			}
		}
	}
	section("NEW ISSUES", n.New, false)
	section("ONGOING ISSUES", n.Active, false)
	section("RESOLVED ISSUES", n.Resolved, true)

	fmt.Fprintf(&b, "\n--\nSent by the PCF Alerting tile health monitor. Checks run every %s;\n", cfg.CheckInterval())
	if r := cfg.ReminderInterval(); r > 0 {
		fmt.Fprintf(&b, "ongoing issues are re-sent every %s until they clear.\n", r)
	} else {
		fmt.Fprintf(&b, "ongoing issues are not re-sent.\n")
	}
	return b.String()
}

// BuildMessage renders the RFC 5322 message.
func BuildMessage(cfg SMTPConfig, subject, body string, now time.Time) []byte {
	host, _ := os.Hostname()
	if host == "" {
		host = "pcf-alerting"
	}
	var m strings.Builder
	fmt.Fprintf(&m, "From: %s\r\n", cfg.From)
	fmt.Fprintf(&m, "To: %s\r\n", strings.Join(cfg.Recipients(), ", "))
	fmt.Fprintf(&m, "Subject: %s\r\n", mime.QEncoding.Encode("utf-8", subject))
	fmt.Fprintf(&m, "Date: %s\r\n", now.Format(time.RFC1123Z))
	fmt.Fprintf(&m, "Message-ID: <%d.pcf-alerting@%s>\r\n", now.UnixNano(), host)
	m.WriteString("MIME-Version: 1.0\r\n")
	m.WriteString("Content-Type: text/plain; charset=utf-8\r\n")
	m.WriteString("Content-Transfer-Encoding: 8bit\r\n")
	m.WriteString("\r\n")
	m.WriteString(strings.ReplaceAll(strings.ReplaceAll(body, "\r\n", "\n"), "\n", "\r\n"))
	return []byte(m.String())
}

// SendMail delivers msg through the configured relay.
func SendMail(cfg SMTPConfig, msg []byte) error {
	addr := net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))
	tlsCfg := &tls.Config{ServerName: cfg.Host, InsecureSkipVerify: cfg.SkipSSLValidation}
	dialer := &net.Dialer{Timeout: 30 * time.Second}

	var conn net.Conn
	var err error
	if cfg.TLSMode == "tls" {
		conn, err = tls.DialWithDialer(dialer, "tcp", addr, tlsCfg)
	} else {
		conn, err = dialer.Dial("tcp", addr)
	}
	if err != nil {
		return fmt.Errorf("connecting to SMTP server %s: %w", addr, err)
	}
	_ = conn.SetDeadline(time.Now().Add(2 * time.Minute))

	c, err := smtp.NewClient(conn, cfg.Host)
	if err != nil {
		conn.Close()
		return fmt.Errorf("SMTP greeting from %s: %w", addr, err)
	}
	defer c.Close()

	if cfg.TLSMode == "starttls" {
		if ok, _ := c.Extension("STARTTLS"); !ok {
			return fmt.Errorf("SMTP server %s does not offer STARTTLS (set the TLS mode to none to send unencrypted)", addr)
		}
		if err := c.StartTLS(tlsCfg); err != nil {
			return fmt.Errorf("STARTTLS with %s: %w", addr, err)
		}
	}
	if cfg.Username != "" {
		// net/smtp refuses PLAIN auth over an unencrypted connection.
		if err := c.Auth(smtp.PlainAuth("", cfg.Username, cfg.Password, cfg.Host)); err != nil {
			return fmt.Errorf("SMTP authentication: %w", err)
		}
	}
	if err := c.Mail(bareAddress(cfg.From)); err != nil {
		return fmt.Errorf("SMTP MAIL FROM: %w", err)
	}
	for _, rcpt := range cfg.Recipients() {
		if err := c.Rcpt(bareAddress(rcpt)); err != nil {
			return fmt.Errorf("SMTP RCPT TO %s: %w", rcpt, err)
		}
	}
	w, err := c.Data()
	if err != nil {
		return fmt.Errorf("SMTP DATA: %w", err)
	}
	if _, err := w.Write(msg); err != nil {
		return fmt.Errorf("writing message: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("SMTP server rejected the message: %w", err)
	}
	return c.Quit()
}

// bareAddress extracts addr from `Name <addr>`.
func bareAddress(s string) string {
	if i, j := strings.LastIndex(s, "<"), strings.LastIndex(s, ">"); i >= 0 && j > i {
		return strings.TrimSpace(s[i+1 : j])
	}
	return strings.TrimSpace(s)
}
