package main

import (
	"context"
	"crypto/tls"
	"fmt"
	"net/http"
	"net/url"
	"time"
)

// OpsManClient reads the "Enable VM Resurrector Plugin" setting of the BOSH
// Director tile. That switch configures the BOSH Health Monitor and is not
// visible through the BOSH Director API.
type OpsManClient struct {
	cfg  OpsManConfig
	http *http.Client
}

func NewOpsManClient(cfg OpsManConfig) *OpsManClient {
	return &OpsManClient{
		cfg: cfg,
		http: &http.Client{
			Timeout:   60 * time.Second,
			Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: cfg.SkipSSLValidation}},
		},
	}
}

func (c *OpsManClient) token(ctx context.Context) (string, error) {
	tokenURL := c.cfg.URL + "/uaa/oauth/token"
	if c.cfg.ClientID != "" {
		tok, _, err := fetchToken(ctx, c.http, tokenURL, c.cfg.ClientID, c.cfg.ClientSecret,
			url.Values{"grant_type": {"client_credentials"}})
		return tok, err
	}
	tok, _, err := fetchToken(ctx, c.http, tokenURL, "opsman", "",
		url.Values{"grant_type": {"password"}, "username": {c.cfg.Username}, "password": {c.cfg.Password}})
	return tok, err
}

// ResurrectorEnabled reports the resurrector setting of the BOSH Director tile.
func (c *OpsManClient) ResurrectorEnabled(ctx context.Context) (bool, error) {
	tok, err := c.token(ctx)
	if err != nil {
		return false, fmt.Errorf("authenticating to Ops Manager: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.cfg.URL+"/api/v0/staged/director/properties", nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	var props struct {
		DirectorConfiguration struct {
			ResurrectorEnabled *bool `json:"resurrector_enabled"`
		} `json:"director_configuration"`
	}
	if err := doJSON(c.http, req, &props); err != nil {
		return false, fmt.Errorf("reading director properties from Ops Manager: %w", err)
	}
	if props.DirectorConfiguration.ResurrectorEnabled == nil {
		return false, fmt.Errorf("Ops Manager response did not include director_configuration.resurrector_enabled")
	}
	return *props.DirectorConfiguration.ResurrectorEnabled, nil
}
