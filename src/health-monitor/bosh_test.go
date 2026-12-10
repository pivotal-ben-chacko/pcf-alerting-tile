package main

import (
	"context"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// fakeDirector serves the slice of the Director + UAA API the client uses.
func fakeDirector(t *testing.T) (*BOSHClient, *int) {
	t.Helper()
	polls := 0
	mux := http.NewServeMux()
	var srv *httptest.Server
	authed := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer tok" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			h(w, r)
		}
	}
	mux.HandleFunc("/info", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"user_authentication":{"type":"uaa","options":{"url":%q}}}`, srv.URL+"/uaa")
	})
	mux.HandleFunc("/uaa/oauth/token", func(w http.ResponseWriter, r *http.Request) {
		if u, p, _ := r.BasicAuth(); u != "monitor" || p != "s3cret" || r.FormValue("grant_type") != "client_credentials" {
			http.Error(w, "bad client", http.StatusUnauthorized)
			return
		}
		fmt.Fprint(w, `{"access_token":"tok","expires_in":3600}`)
	})
	mux.HandleFunc("/deployments", authed(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `[{"name":"cf"},{"name":"p-bosh-dns"}]`)
	}))
	mux.HandleFunc("/deployments/cf/instances", authed(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("format") != "full" {
			http.Error(w, "want format=full", http.StatusBadRequest)
			return
		}
		http.Redirect(w, r, srv.URL+"/tasks/42", http.StatusFound)
	}))
	mux.HandleFunc("/tasks/42", authed(func(w http.ResponseWriter, r *http.Request) {
		polls++
		state := "processing"
		if polls >= 2 {
			state = "done"
		}
		fmt.Fprintf(w, `{"id":42,"state":%q}`, state)
	}))
	mux.HandleFunc("/tasks/42/output", authed(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, `{"job_name":"router","id":"r1","index":0,"az":"az1","ips":["10.0.1.5"],"vm_cid":"vm-1","job_state":"running","state":"started","active":true,"processes":[{"name":"gorouter","state":"running"}],"vitals":{"cpu":{"sys":"1.2","user":"3.4","wait":"0.1"},"mem":{"kb":"1024","percent":"37"},"swap":{"kb":"0","percent":"4"},"disk":{"system":{"percent":"41","inode_percent":"33"},"persistent":{"percent":"7","inode_percent":"1"}}}}`)
		fmt.Fprintln(w, `{"job_name":"diego_cell","id":"d1","index":1,"ips":["10.0.1.6"],"vm_cid":"vm-2","job_state":"unresponsive agent","state":"started","processes":[],"vitals":null}`)
	}))
	mux.HandleFunc("/resurrection", authed(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"resurrection":false}`)
	}))
	mux.HandleFunc("/configs", authed(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `[{"name":"default","type":"resurrection","content":"rules:\n- enabled: false\n  include:\n    deployments: [cf]\n- enabled: true\n"}]`)
	}))
	srv = httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)

	caFile := filepath.Join(t.TempDir(), "ca.pem")
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(caFile, pemBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := NewBOSHClient(BOSHConfig{URL: srv.URL, CACertFile: caFile, ClientID: "monitor", ClientSecret: "s3cret"})
	if err != nil {
		t.Fatal(err)
	}
	c.pollInterval = time.Millisecond
	return c, &polls
}

func TestBOSHClient(t *testing.T) {
	c, polls := fakeDirector(t)
	ctx := context.Background()

	deps, err := c.Deployments(ctx)
	if err != nil || len(deps) != 2 || deps[0] != "cf" {
		t.Fatalf("Deployments = %v, %v", deps, err)
	}

	insts, err := c.Instances(ctx, "cf")
	if err != nil {
		t.Fatal(err)
	}
	if *polls < 2 {
		t.Fatalf("expected the task to be polled until done, polled %d time(s)", *polls)
	}
	if len(insts) != 2 {
		t.Fatalf("got %d instances", len(insts))
	}
	r := insts[0]
	if r.Deployment != "cf" || r.Name() != "router/r1" || r.VMCID != "vm-1" || r.IPs[0] != "10.0.1.5" || r.Vitals.Mem.Percent != "37" || r.Vitals.CPU.User != "3.4" ||
		r.Vitals.Swap.Percent != "4" || r.Vitals.Disk["system"].InodePercent != "33" || r.Vitals.Disk["persistent"].Percent != "7" {
		t.Fatalf("unexpected instance: %+v", r)
	}
	if insts[1].JobState != "unresponsive agent" {
		t.Fatalf("unexpected instance: %+v", insts[1])
	}

	if on, err := c.ResurrectionEnabled(ctx); err != nil || on {
		t.Fatalf("ResurrectionEnabled = %v, %v; want false, nil", on, err)
	}

	rules, err := c.DisabledResurrectionRules(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rules) != 1 || rules[0].ConfigName != "default" || rules[0].Scope != `include {"deployments":["cf"]}` {
		t.Fatalf("rules = %+v", rules)
	}
}
