package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func testConfig() *Config {
	c := &Config{FoundationName: "test", SendResolved: true, ReminderIntervalMinutes: 60, StateFile: "x"}
	c.applyDefaults()
	return c
}

func healthy(job, id string) Instance {
	inst := Instance{JobName: job, ID: id, VMCID: "vm-" + id, IPs: []string{"10.0.0.1"}, JobState: "running", State: "started",
		Processes: []Process{{Name: "a", State: "running"}}}
	inst.Vitals.CPU.User, inst.Vitals.CPU.Sys, inst.Vitals.Mem.Percent = "10.0", "5.0", "40"
	return inst
}

func issueTypes(issues []Issue) string {
	var ts []string
	for _, i := range issues {
		ts = append(ts, i.Type)
	}
	return strings.Join(ts, ",")
}

func TestEvaluateInstances(t *testing.T) {
	cfg := testConfig()

	unresponsive := healthy("router", "u1")
	unresponsive.JobState = "unresponsive agent"
	unresponsive.Vitals.Mem.Percent = "99" // stale vitals must be ignored

	failing := healthy("diego_cell", "f1")
	failing.JobState = "failing"
	failing.Processes = []Process{{Name: "rep", State: "failing"}, {Name: "garden", State: "running"}}

	stopped := healthy("diego_cell", "s1") // operator ran `bosh stop`
	stopped.State, stopped.JobState = "stopped", "stopped"
	stopped.Processes = []Process{{Name: "rep", State: "unknown"}}

	hotCPU := healthy("uaa", "c1")
	hotCPU.Vitals.CPU.User, hotCPU.Vitals.CPU.Sys = "80.5", "10.1"

	atThreshold := healthy("uaa", "c2") // exactly 90 does not exceed 90
	atThreshold.Vitals.CPU.User, atThreshold.Vitals.CPU.Sys = "80", "10"
	atThreshold.Vitals.Mem.Percent = "90"

	hotMem := healthy("mysql", "m1")
	hotMem.Vitals.Mem.Percent = "93"

	fullDisk := healthy("mysql", "d1")
	fullDisk.Vitals.Disk = map[string]DiskVitals{
		"system":     {Percent: "40", InodePercent: "10"},
		"ephemeral":  {Percent: "91", InodePercent: "12"},
		"persistent": {Percent: "97", InodePercent: "30"},
	}

	noInodes := healthy("blobstore", "i1")
	noInodes.Vitals.Disk = map[string]DiskVitals{"persistent": {Percent: "50", InodePercent: "99"}}

	swapping := healthy("uaa", "w1")
	swapping.Vitals.Swap.Percent = "95"

	okDisk := healthy("router", "k1") // at, not over, the thresholds
	okDisk.Vitals.Disk = map[string]DiskVitals{"system": {Percent: "90", InodePercent: "90"}}
	okDisk.Vitals.Swap.Percent = "90"

	errand := Instance{JobName: "smoke_tests", ID: "e1", State: "started"} // no VM

	cases := []struct {
		name string
		inst Instance
		want string
	}{
		{"healthy", healthy("router", "h1"), ""},
		{"unresponsive", unresponsive, TypeUnresponsive},
		{"failing", failing, TypeFailingJob},
		{"stopped by operator", stopped, ""},
		{"cpu", hotCPU, TypeCPUPressure},
		{"at threshold", atThreshold, ""},
		{"memory", hotMem, TypeMemoryPressure},
		{"disk space", fullDisk, TypeDiskPressure},
		{"inodes", noInodes, TypeInodePressure},
		{"swap", swapping, TypeSwapPressure},
		{"disk and swap at threshold", okDisk, ""},
		{"errand without vm", errand, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := EvaluateInstances(cfg, "cf", []Instance{tc.inst})
			if issueTypes(got) != tc.want {
				t.Fatalf("got %q, want %q", issueTypes(got), tc.want)
			}
		})
	}

	disk := EvaluateInstances(cfg, "cf", []Instance{fullDisk})[0]
	if !strings.Contains(disk.Summary, "ephemeral disk at 91%, persistent disk at 97%") || strings.Contains(disk.Summary, "system") {
		t.Fatalf("disk summary should name exactly the disks over the threshold: %q", disk.Summary)
	}

	got := EvaluateInstances(cfg, "cf", []Instance{failing})[0]
	if got.Deployment != "cf" || got.Instance != "diego_cell/f1" || got.VMCID != "vm-f1" || got.IPs[0] != "10.0.0.1" {
		t.Fatalf("issue is missing VM identification: %+v", got)
	}
	if !strings.Contains(got.Detail, "rep") || strings.Contains(got.Detail, "garden") {
		t.Fatalf("detail should name only the failing process: %q", got.Detail)
	}
}

type fakeBOSH struct {
	deployments []string
	depErr      error
	instances   map[string][]Instance
	instErr     map[string]error
	rules       []ResurrectionRule
	paused      bool  // Director-wide resurrection switch is off
	resErr      error // error from GET /resurrection
}

func (f *fakeBOSH) ResurrectionEnabled(context.Context) (bool, error) { return !f.paused, f.resErr }

func (f *fakeBOSH) Deployments(context.Context) ([]string, error) { return f.deployments, f.depErr }
func (f *fakeBOSH) Instances(_ context.Context, d string) ([]Instance, error) {
	return f.instances[d], f.instErr[d]
}
func (f *fakeBOSH) DisabledResurrectionRules(context.Context) ([]ResurrectionRule, error) {
	return f.rules, nil
}

type fakeOpsMan struct{ enabled bool }

func (f fakeOpsMan) ResurrectorEnabled(context.Context) (bool, error) { return f.enabled, nil }

func TestCheckerResurrectorSources(t *testing.T) {
	b := &fakeBOSH{deployments: []string{"cf"}, instances: map[string][]Instance{"cf": {healthy("router", "h1")}},
		rules: []ResurrectionRule{{ConfigName: "default", Scope: "all deployments"}}}
	res := (&Checker{cfg: testConfig(), bosh: b, opsman: fakeOpsMan{enabled: false}}).Run(context.Background())
	if issueTypes(res.Issues) != TypeResurrectorOff+","+TypeResurrectorOff {
		t.Fatalf("expected an Ops Manager and a config resurrector issue, got %q", issueTypes(res.Issues))
	}

	// The Director-wide switch (`bosh curl /resurrection`) is a third signal.
	b.paused = true
	res = (&Checker{cfg: testConfig(), bosh: b}).Run(context.Background())
	if issueTypes(res.Issues) != TypeResurrectorOff+","+TypeResurrectorOff {
		t.Fatalf("expected a director and a config resurrector issue, got %q", issueTypes(res.Issues))
	}

	// A client without the scope for /resurrection must not raise an alert.
	b.paused, b.rules, b.resErr = false, nil, ErrNotPermitted
	res = (&Checker{cfg: testConfig(), bosh: b}).Run(context.Background())
	if len(res.Issues) != 0 {
		t.Fatalf("expected no issues when /resurrection is not permitted, got %q", issueTypes(res.Issues))
	}
}

// The alert lifecycle: new -> silent -> reminder -> resolved, with a failed
// lookup in between that must not be mistaken for recovery.
func TestAlertLifecycle(t *testing.T) {
	cfg := testConfig()
	failing := healthy("diego_cell", "f1")
	failing.JobState = "failing"
	b := &fakeBOSH{deployments: []string{"cf"}, instances: map[string][]Instance{"cf": {failing}}, instErr: map[string]error{}}
	checker := &Checker{cfg: cfg, bosh: b}
	state := &State{Issues: map[string]*Tracked{}}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	pass := func() *Notification {
		now = now.Add(5 * time.Minute)
		return state.Plan(cfg, checker.Run(context.Background()), now)
	}

	n := pass()
	if len(n.New) != 1 || !n.ShouldSend() {
		t.Fatalf("first sighting should alert: %+v", n)
	}
	// Email failed (no Commit): the same alert must be offered again.
	if n = pass(); len(n.New) != 1 {
		t.Fatalf("unsent alert should be retried: %+v", n)
	}
	state.Commit(n)

	if n = pass(); n.ShouldSend() || len(n.Active) != 1 {
		t.Fatalf("known issue should stay quiet: %+v", n)
	}

	// Director task fails for the deployment: issue is unverified, not resolved.
	b.instErr["cf"] = errors.New("boom")
	n = pass()
	if len(n.Resolved) != 0 {
		t.Fatalf("issue must not resolve when its deployment could not be checked")
	}
	if len(n.New) != 1 || n.New[0].Issue.Type != TypeMonitorError {
		t.Fatalf("expected a monitor error alert, got %+v", n.New)
	}
	state.Commit(n)
	delete(b.instErr, "cf")

	now = now.Add(time.Hour)
	if n = pass(); !n.Reminder || !n.ShouldSend() {
		t.Fatalf("expected a reminder after the reminder interval: %+v", n)
	}
	state.Commit(n)

	b.instances["cf"] = []Instance{healthy("diego_cell", "f1")}
	n = pass()
	if len(n.Resolved) != 1 || len(n.New)+len(n.Active) != 0 {
		t.Fatalf("expected the issue to resolve: %+v", n)
	}
	if s := Subject(cfg, n); !strings.HasPrefix(s, "[Alert] Tanzu test: RESOLVED") {
		t.Fatalf("subject = %q", s)
	}
	state.Commit(n)
	if len(state.Issues) != 0 {
		t.Fatalf("state should be empty, has %d", len(state.Issues))
	}
}

func TestPressureNeedsConsecutiveChecks(t *testing.T) {
	cfg := testConfig()
	cfg.PressureConsecutiveChecks = 3
	hot := healthy("uaa", "c1")
	hot.Vitals.CPU.User = "95"
	b := &fakeBOSH{deployments: []string{"cf"}, instances: map[string][]Instance{"cf": {hot}}}
	checker := &Checker{cfg: cfg, bosh: b}
	state := &State{Issues: map[string]*Tracked{}}
	now := time.Now()

	for i := 1; i <= 3; i++ {
		n := state.Plan(cfg, checker.Run(context.Background()), now)
		if got, want := n.ShouldSend(), i == 3; got != want {
			t.Fatalf("pass %d: ShouldSend = %v, want %v", i, got, want)
		}
	}
	// A dip below the threshold resets the count.
	b.instances["cf"] = []Instance{healthy("uaa", "c1")}
	state.Plan(cfg, checker.Run(context.Background()), now)
	b.instances["cf"] = []Instance{hot}
	if n := state.Plan(cfg, checker.Run(context.Background()), now); n.ShouldSend() {
		t.Fatalf("count should have reset after recovery")
	}
}

func TestEmailBodyIdentifiesVM(t *testing.T) {
	cfg := testConfig()
	cfg.FoundationName = "prod"
	idx := 2
	inst := healthy("diego_cell", "abc-123")
	inst.Index, inst.AZ, inst.JobState = &idx, "az1", "unresponsive agent"
	state := &State{Issues: map[string]*Tracked{}}
	n := state.Plan(cfg, &CheckResult{Issues: EvaluateInstances(cfg, "cf-9f1", []Instance{inst})}, time.Now())
	body := Body(cfg, n)
	for _, want := range []string{"prod", "cf-9f1", "diego_cell/abc-123", "index 2", "vm-abc-123", "10.0.0.1", "az1"} {
		if !strings.Contains(body, want) {
			t.Errorf("body is missing %q:\n%s", want, body)
		}
	}
	if s := Subject(cfg, n); !strings.HasPrefix(s, "[Alert] Tanzu prod: VM is unresponsive") {
		t.Errorf("single-issue subject should carry the summary, got %q", s)
	}
}
