package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

// Instance is one line of the result of GET /deployments/:name/instances?format=full.
type Instance struct {
	Deployment string    `json:"-"`
	AgentID    string    `json:"agent_id"`
	JobName    string    `json:"job_name"`
	ID         string    `json:"id"`
	Index      *int      `json:"index"`
	AZ         string    `json:"az"`
	IPs        []string  `json:"ips"`
	VMCID      string    `json:"vm_cid"`
	JobState   string    `json:"job_state"`
	State      string    `json:"state"` // desired state: started, stopped, detached
	Active     *bool     `json:"active"`
	Ignore     bool      `json:"ignore"`
	Processes  []Process `json:"processes"`
	Vitals     Vitals    `json:"vitals"`
}

type Process struct {
	Name  string `json:"name"`
	State string `json:"state"`
}

type DiskVitals struct {
	Percent      string `json:"percent"`
	InodePercent string `json:"inode_percent"`
}

type Vitals struct {
	CPU struct {
		Sys  string `json:"sys"`
		User string `json:"user"`
		Wait string `json:"wait"`
	} `json:"cpu"`
	Mem struct {
		KB      string `json:"kb"`
		Percent string `json:"percent"`
	} `json:"mem"`
	Swap struct {
		KB      string `json:"kb"`
		Percent string `json:"percent"`
	} `json:"swap"`
	// Keyed by disk name: system, ephemeral, persistent.
	Disk map[string]DiskVitals `json:"disk"`
}

// Name is the "group/guid" form the bosh CLI prints.
func (i Instance) Name() string {
	return i.JobName + "/" + i.ID
}

// ResurrectionRule is a rule from a BOSH resurrection config with enabled: false.
type ResurrectionRule struct {
	ConfigName string
	Scope      string // human readable description of include/exclude
}

type BOSHClient struct {
	cfg  BOSHConfig
	http *http.Client

	mu          sync.Mutex
	uaaURL      string
	token       string
	tokenExpiry time.Time

	taskTimeout  time.Duration
	pollInterval time.Duration
}

func NewBOSHClient(cfg BOSHConfig) (*BOSHClient, error) {
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if cfg.CACertFile != "" {
		pem, err := os.ReadFile(cfg.CACertFile)
		if err != nil {
			return nil, fmt.Errorf("reading BOSH CA cert: %w", err)
		}
		if len(bytes.TrimSpace(pem)) > 0 && !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("no certificates found in %s", cfg.CACertFile)
		}
	}
	return &BOSHClient{
		cfg: cfg,
		http: &http.Client{
			Timeout:   60 * time.Second,
			Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}},
			// The director answers instances?format=full with a redirect to the
			// task; we follow it ourselves so we can poll.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		taskTimeout:  3 * time.Minute,
		pollInterval: 2 * time.Second,
	}, nil
}

func (c *BOSHClient) authToken(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token != "" && time.Now().Before(c.tokenExpiry) {
		return c.token, nil
	}
	if c.uaaURL == "" {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, c.cfg.URL+"/info", nil)
		var info struct {
			UserAuthentication struct {
				Type    string `json:"type"`
				Options struct {
					URL string `json:"url"`
				} `json:"options"`
			} `json:"user_authentication"`
		}
		if err := doJSON(c.http, req, &info); err != nil {
			return "", fmt.Errorf("fetching director info: %w", err)
		}
		if info.UserAuthentication.Options.URL == "" {
			return "", fmt.Errorf("director does not use UAA authentication (type %q)", info.UserAuthentication.Type)
		}
		c.uaaURL = strings.TrimRight(info.UserAuthentication.Options.URL, "/")
	}
	tok, expiresIn, err := fetchToken(ctx, c.http, c.uaaURL+"/oauth/token", c.cfg.ClientID, c.cfg.ClientSecret,
		url.Values{"grant_type": {"client_credentials"}})
	if err != nil {
		return "", fmt.Errorf("authenticating to BOSH UAA: %w", err)
	}
	c.token = tok
	c.tokenExpiry = time.Now().Add(time.Duration(expiresIn)*time.Second - 30*time.Second)
	return tok, nil
}

func (c *BOSHClient) get(ctx context.Context, path string) (*http.Response, error) {
	tok, err := c.authToken(ctx)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.cfg.URL+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		// Token may have been revoked; force a refresh next time.
		c.mu.Lock()
		c.token = ""
		c.mu.Unlock()
	}
	return resp, nil
}

func (c *BOSHClient) getJSON(ctx context.Context, path string, out any) error {
	resp, err := c.get(ctx, path)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return httpError(resp)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func (c *BOSHClient) Deployments(ctx context.Context) ([]string, error) {
	var deps []struct {
		Name string `json:"name"`
	}
	if err := c.getJSON(ctx, "/deployments", &deps); err != nil {
		return nil, fmt.Errorf("listing deployments: %w", err)
	}
	names := make([]string, 0, len(deps))
	for _, d := range deps {
		names = append(names, d.Name)
	}
	return names, nil
}

// Instances returns every instance of a deployment with process state and
// vitals (the same data as `bosh instances --ps --vitals`). The director
// collects this through a task, which we wait for.
func (c *BOSHClient) Instances(ctx context.Context, deployment string) ([]Instance, error) {
	resp, err := c.get(ctx, "/deployments/"+url.PathEscape(deployment)+"/instances?format=full")
	if err != nil {
		return nil, err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound && resp.StatusCode != http.StatusSeeOther {
		return nil, fmt.Errorf("requesting instance details: unexpected status %s", resp.Status)
	}
	loc, err := url.Parse(resp.Header.Get("Location"))
	if err != nil || !strings.Contains(loc.Path, "/tasks/") {
		return nil, fmt.Errorf("requesting instance details: unexpected redirect %q", resp.Header.Get("Location"))
	}
	taskPath := loc.Path[strings.Index(loc.Path, "/tasks/"):]

	deadline := time.Now().Add(c.taskTimeout)
	for {
		var task struct {
			State  string `json:"state"`
			Result string `json:"result"`
		}
		if err := c.getJSON(ctx, taskPath, &task); err != nil {
			return nil, fmt.Errorf("polling %s: %w", taskPath, err)
		}
		switch task.State {
		case "done":
			return c.instanceResult(ctx, deployment, taskPath)
		case "error", "cancelled", "timeout":
			return nil, fmt.Errorf("director task %s ended in state %q: %s", taskPath, task.State, task.Result)
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("timed out waiting for director task %s (state %q)", taskPath, task.State)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(c.pollInterval):
		}
	}
}

func (c *BOSHClient) instanceResult(ctx context.Context, deployment, taskPath string) ([]Instance, error) {
	resp, err := c.get(ctx, taskPath+"/output?type=result")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, httpError(resp)
	}
	var out []Instance
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var inst Instance
		if err := json.Unmarshal(line, &inst); err != nil {
			return nil, fmt.Errorf("parsing instance details: %w", err)
		}
		inst.Deployment = deployment
		out = append(out, inst)
	}
	return out, sc.Err()
}

// ErrNotPermitted means the BOSH client lacks the scope for an endpoint.
var ErrNotPermitted = errors.New("not permitted")

// ResurrectionEnabled reads the Director-wide resurrection switch, the same
// value as `bosh curl /resurrection` (set by `bosh update-resurrection`).
func (c *BOSHClient) ResurrectionEnabled(ctx context.Context) (bool, error) {
	resp, err := c.get(ctx, "/resurrection")
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return false, ErrNotPermitted
	}
	if resp.StatusCode != http.StatusOK {
		return false, httpError(resp)
	}
	var body struct {
		Resurrection *bool `json:"resurrection"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return false, fmt.Errorf("parsing /resurrection: %w", err)
	}
	if body.Resurrection == nil {
		return false, fmt.Errorf("/resurrection response did not include a resurrection field")
	}
	return *body.Resurrection, nil
}

// DisabledResurrectionRules returns the rules of the latest BOSH resurrection
// configs (`bosh update-config --type resurrection`) that turn resurrection off.
func (c *BOSHClient) DisabledResurrectionRules(ctx context.Context) ([]ResurrectionRule, error) {
	var configs []struct {
		Name    string `json:"name"`
		Content string `json:"content"`
	}
	if err := c.getJSON(ctx, "/configs?type=resurrection&latest=true", &configs); err != nil {
		return nil, fmt.Errorf("listing resurrection configs: %w", err)
	}
	var out []ResurrectionRule
	for _, cfg := range configs {
		var doc struct {
			Rules []struct {
				Enabled *bool          `yaml:"enabled"`
				Include map[string]any `yaml:"include"`
				Exclude map[string]any `yaml:"exclude"`
			} `yaml:"rules"`
		}
		if err := yaml.Unmarshal([]byte(cfg.Content), &doc); err != nil {
			return nil, fmt.Errorf("parsing resurrection config %q: %w", cfg.Name, err)
		}
		for _, r := range doc.Rules {
			if r.Enabled == nil || *r.Enabled {
				continue
			}
			out = append(out, ResurrectionRule{ConfigName: cfg.Name, Scope: describeScope(r.Include, r.Exclude)})
		}
	}
	return out, nil
}

func describeScope(include, exclude map[string]any) string {
	if len(include) == 0 && len(exclude) == 0 {
		return "all deployments"
	}
	var parts []string
	if len(include) > 0 {
		parts = append(parts, "include "+compactYAML(include))
	}
	if len(exclude) > 0 {
		parts = append(parts, "exclude "+compactYAML(exclude))
	}
	return strings.Join(parts, ", ")
}

func compactYAML(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(b)
}

// --- shared HTTP helpers ---

func fetchToken(ctx context.Context, hc *http.Client, tokenURL, clientID, clientSecret string, form url.Values) (string, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", 0, err
	}
	req.SetBasicAuth(url.QueryEscape(clientID), url.QueryEscape(clientSecret))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	var tok struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := doJSON(hc, req, &tok); err != nil {
		return "", 0, err
	}
	if tok.AccessToken == "" {
		return "", 0, fmt.Errorf("token response contained no access_token")
	}
	if tok.ExpiresIn <= 0 {
		tok.ExpiresIn = 60
	}
	return tok.AccessToken, tok.ExpiresIn, nil
}

func doJSON(hc *http.Client, req *http.Request, out any) error {
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return httpError(resp)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func httpError(resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	return fmt.Errorf("%s %s: %s: %s", resp.Request.Method, resp.Request.URL.Path, resp.Status, strings.TrimSpace(string(body)))
}
