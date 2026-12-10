package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

// Config is rendered by the BOSH job template (config.json.erb).
type Config struct {
	FoundationName string `json:"foundation_name"`

	CheckIntervalSeconds int `json:"check_interval_seconds"`
	// A resource threshold breach must be seen on this many consecutive checks before alerting.
	PressureConsecutiveChecks int     `json:"pressure_consecutive_checks"`
	CPUThresholdPercent       float64 `json:"cpu_threshold_percent"`
	MemoryThresholdPercent    float64 `json:"memory_threshold_percent"`
	SwapThresholdPercent      float64 `json:"swap_threshold_percent"`
	DiskThresholdPercent      float64 `json:"disk_threshold_percent"`
	InodeThresholdPercent     float64 `json:"inode_threshold_percent"`
	// Re-send still-active issues after this long. 0 disables reminders.
	ReminderIntervalMinutes int  `json:"reminder_interval_minutes"`
	SendResolved            bool `json:"send_resolved"`
	// When false no email is sent; alerts are only logged. Defaults to true.
	EmailEnabled *bool `json:"email_enabled"`

	StateFile string `json:"state_file"`

	BOSH   BOSHConfig   `json:"bosh"`
	OpsMan OpsManConfig `json:"opsman"`
	SMTP   SMTPConfig   `json:"smtp"`
}

type BOSHConfig struct {
	URL          string `json:"url"` // https://director:25555
	CACertFile   string `json:"ca_cert_file"`
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
}

// OpsManConfig is optional. When URL is empty the global resurrector
// setting in the BOSH Director tile is not checked.
type OpsManConfig struct {
	URL               string `json:"url"`
	Username          string `json:"username"`
	Password          string `json:"password"`
	ClientID          string `json:"client_id"`
	ClientSecret      string `json:"client_secret"`
	SkipSSLValidation bool   `json:"skip_ssl_validation"`
}

type SMTPConfig struct {
	Host     string `json:"host"`
	Port     int    `json:"port"`
	From     string `json:"from"`
	To       string `json:"to"` // comma separated
	Username string `json:"username"`
	Password string `json:"password"`
	// "starttls" (required upgrade), "tls" (implicit TLS), or "none".
	TLSMode           string `json:"tls_mode"`
	SkipSSLValidation bool   `json:"skip_ssl_validation"`
}

func (s SMTPConfig) Recipients() []string {
	var out []string
	for _, r := range strings.FieldsFunc(s.To, func(c rune) bool { return c == ',' || c == ';' || c == ' ' || c == '\n' }) {
		if r = strings.TrimSpace(r); r != "" {
			out = append(out, r)
		}
	}
	return out
}

func (c *Config) EmailOn() bool { return c.EmailEnabled == nil || *c.EmailEnabled }

func (c *Config) CheckInterval() time.Duration {
	return time.Duration(c.CheckIntervalSeconds) * time.Second
}

func (c *Config) ReminderInterval() time.Duration {
	return time.Duration(c.ReminderIntervalMinutes) * time.Minute
}

func LoadConfig(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	cfg := &Config{}
	if err := json.Unmarshal(raw, cfg); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", path, err)
	}
	cfg.applyDefaults()
	return cfg, cfg.validate()
}

func (c *Config) applyDefaults() {
	if c.CheckIntervalSeconds <= 0 {
		c.CheckIntervalSeconds = 300
	}
	if c.PressureConsecutiveChecks <= 0 {
		c.PressureConsecutiveChecks = 1
	}
	if c.CPUThresholdPercent <= 0 {
		c.CPUThresholdPercent = 90
	}
	if c.MemoryThresholdPercent <= 0 {
		c.MemoryThresholdPercent = 90
	}
	if c.SwapThresholdPercent <= 0 {
		c.SwapThresholdPercent = 90
	}
	if c.DiskThresholdPercent <= 0 {
		c.DiskThresholdPercent = 90
	}
	if c.InodeThresholdPercent <= 0 {
		c.InodeThresholdPercent = 90
	}
	if c.SMTP.Port == 0 {
		c.SMTP.Port = 25
	}
	if c.SMTP.TLSMode == "" {
		c.SMTP.TLSMode = "starttls"
	}
	c.BOSH.URL = strings.TrimRight(c.BOSH.URL, "/")
	c.OpsMan.URL = strings.TrimRight(c.OpsMan.URL, "/")
	if c.OpsMan.URL != "" && !strings.Contains(c.OpsMan.URL, "://") {
		c.OpsMan.URL = "https://" + c.OpsMan.URL
	}
}

func (c *Config) validate() error {
	var problems []string
	if strings.TrimSpace(c.FoundationName) == "" {
		problems = append(problems, "foundation_name is required")
	}
	if c.BOSH.URL == "" {
		problems = append(problems, "bosh.url is required")
	}
	if c.BOSH.ClientID == "" || c.BOSH.ClientSecret == "" {
		problems = append(problems, "bosh.client_id and bosh.client_secret are required")
	}
	if c.EmailOn() {
		if c.SMTP.Host == "" {
			problems = append(problems, "smtp.host is required when email alerts are enabled")
		}
		if c.SMTP.From == "" {
			problems = append(problems, "smtp.from is required when email alerts are enabled")
		}
		if len(c.SMTP.Recipients()) == 0 {
			problems = append(problems, "smtp.to must contain at least one recipient when email alerts are enabled")
		}
	}
	switch c.SMTP.TLSMode {
	case "starttls", "tls", "none":
	default:
		problems = append(problems, `smtp.tls_mode must be "starttls", "tls" or "none"`)
	}
	if c.OpsMan.URL != "" {
		hasUser := c.OpsMan.Username != "" && c.OpsMan.Password != ""
		hasClient := c.OpsMan.ClientID != "" && c.OpsMan.ClientSecret != ""
		if !hasUser && !hasClient {
			problems = append(problems, "opsman.url is set but neither username/password nor client_id/client_secret were provided")
		}
	}
	if c.StateFile == "" {
		problems = append(problems, "state_file is required")
	}
	if len(problems) > 0 {
		return errors.New("invalid config: " + strings.Join(problems, "; "))
	}
	return nil
}
