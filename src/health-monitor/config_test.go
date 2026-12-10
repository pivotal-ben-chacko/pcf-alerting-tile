package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// SMTP settings are only mandatory while email alerting is switched on.
func TestEmailToggleValidation(t *testing.T) {
	base := `"foundation_name":"prod","state_file":"s","bosh":{"url":"https://d:25555","client_id":"a","client_secret":"b"}`

	cfg, err := LoadConfig(writeConfig(t, `{`+base+`,"email_enabled":false}`))
	if err != nil {
		t.Fatalf("config without SMTP settings should load when email is disabled: %v", err)
	}
	if cfg.EmailOn() {
		t.Fatal("EmailOn should be false")
	}

	_, err = LoadConfig(writeConfig(t, `{`+base+`,"email_enabled":true}`))
	if err == nil || !strings.Contains(err.Error(), "smtp.host") {
		t.Fatalf("expected an smtp.host error when email is enabled, got %v", err)
	}

	// The foundation name is part of every subject, so it is mandatory.
	_, err = LoadConfig(writeConfig(t, `{"state_file":"s","email_enabled":false,"bosh":{"url":"https://d:25555","client_id":"a","client_secret":"b"}}`))
	if err == nil || !strings.Contains(err.Error(), "foundation_name") {
		t.Fatalf("expected a foundation_name error, got %v", err)
	}

	// Absent means enabled, so a config that predates the switch keeps emailing.
	_, err = LoadConfig(writeConfig(t, `{`+base+`}`))
	if err == nil {
		t.Fatal("email should default to enabled and therefore require SMTP settings")
	}
}
