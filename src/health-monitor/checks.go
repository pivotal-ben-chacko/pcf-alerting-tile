package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"
)

const (
	TypeUnresponsive   = "unresponsive_vm"
	TypeFailingJob     = "failing_job"
	TypeResurrectorOff = "resurrector_off"
	TypeCPUPressure    = "cpu_pressure"
	TypeMemoryPressure = "memory_pressure"
	TypeSwapPressure   = "swap_pressure"
	TypeDiskPressure   = "disk_pressure"
	TypeInodePressure  = "inode_pressure"
	TypeMonitorError   = "monitor_error"
)

// Sources identify which data source an issue was derived from, so that a
// failed lookup does not make the issues from that source look "resolved".
const (
	SourceBOSHDeploymentPrefix = "bosh:deployment:"
	SourceBOSHConfigs          = "bosh:configs"
	SourceBOSHResurrection     = "bosh:resurrection"
	SourceOpsMan               = "opsman"
	SourceMonitor              = "monitor"
)

// Issue is one unhealthy condition. Key is stable across checks for the same
// condition on the same VM, which is what alert de-duplication hangs off.
type Issue struct {
	Key     string `json:"key"`
	Type    string `json:"type"`
	Source  string `json:"source"`
	Summary string `json:"summary"`
	Detail  string `json:"detail,omitempty"`

	Deployment string   `json:"deployment,omitempty"`
	Instance   string   `json:"instance,omitempty"`
	Index      string   `json:"index,omitempty"`
	AZ         string   `json:"az,omitempty"`
	VMCID      string   `json:"vm_cid,omitempty"`
	IPs        []string `json:"ips,omitempty"`

	// Sustained issues (all resource pressure types) only alert after
	// pressure_consecutive_checks sightings.
	Sustained bool `json:"sustained,omitempty"`
}

// CheckResult is the outcome of one pass over the foundation.
type CheckResult struct {
	Issues []Issue
	// Sources that could not be queried this pass.
	FailedSources map[string]bool
	// True when the deployment list itself could not be fetched.
	BOSHUnavailable bool
}

// Unverified reports whether issues from the given source could not be
// re-evaluated this pass.
func (r *CheckResult) Unverified(source string) bool {
	if r.BOSHUnavailable && strings.HasPrefix(source, "bosh:") {
		return true
	}
	return r.FailedSources[source]
}

type boshAPI interface {
	Deployments(ctx context.Context) ([]string, error)
	Instances(ctx context.Context, deployment string) ([]Instance, error)
	ResurrectionEnabled(ctx context.Context) (bool, error)
	DisabledResurrectionRules(ctx context.Context) ([]ResurrectionRule, error)
}

type opsmanAPI interface {
	ResurrectorEnabled(ctx context.Context) (bool, error)
}

type Checker struct {
	cfg    *Config
	bosh   boshAPI
	opsman opsmanAPI // nil when Ops Manager is not configured
}

func (c *Checker) Run(ctx context.Context) *CheckResult {
	res := &CheckResult{FailedSources: map[string]bool{}}
	fail := func(source, what string, err error) {
		log.Printf("ERROR %s: %v", what, err)
		res.FailedSources[source] = true
		res.Issues = append(res.Issues, Issue{
			Key:     TypeMonitorError + "|" + source,
			Type:    TypeMonitorError,
			Source:  SourceMonitor,
			Summary: "Health check could not complete: " + what,
			Detail:  err.Error(),
		})
	}

	if c.opsman != nil {
		enabled, err := c.opsman.ResurrectorEnabled(ctx)
		switch {
		case err != nil:
			fail(SourceOpsMan, "reading the resurrector setting from Ops Manager", err)
		case !enabled:
			res.Issues = append(res.Issues, Issue{
				Key:     TypeResurrectorOff + "|opsman",
				Type:    TypeResurrectorOff,
				Source:  SourceOpsMan,
				Summary: "BOSH Resurrector is disabled in the BOSH Director tile",
				Detail:  `"Enable VM Resurrector Plugin" is turned off in Ops Manager (BOSH Director tile > Director Config). Failed VMs will not be recreated automatically.`,
			})
		}
	}

	deployments, err := c.bosh.Deployments(ctx)
	if err != nil {
		res.BOSHUnavailable = true
		fail("bosh", "querying the BOSH Director", err)
		return res
	}

	enabled, err := c.bosh.ResurrectionEnabled(ctx)
	switch {
	case errors.Is(err, ErrNotPermitted):
		// Not alerted on: a read-only client may simply lack the scope, and
		// the other resurrector checks still run.
		log.Printf("WARN the BOSH client is not permitted to read /resurrection; skipping that check")
	case err != nil:
		fail(SourceBOSHResurrection, "reading the BOSH Director resurrection switch", err)
	case !enabled:
		res.Issues = append(res.Issues, Issue{
			Key:     TypeResurrectorOff + "|director",
			Type:    TypeResurrectorOff,
			Source:  SourceBOSHResurrection,
			Summary: "BOSH resurrection is turned off on the Director",
			Detail:  `The Director reports {"resurrection": false} at /resurrection (bosh curl /resurrection). Failed VMs will not be recreated automatically. Re-enable with: bosh update-resurrection on`,
		})
	}

	rules, err := c.bosh.DisabledResurrectionRules(ctx)
	if err != nil {
		fail(SourceBOSHConfigs, "reading BOSH resurrection configs", err)
	}
	for _, r := range rules {
		res.Issues = append(res.Issues, Issue{
			Key:     TypeResurrectorOff + "|config|" + r.ConfigName + "|" + r.Scope,
			Type:    TypeResurrectorOff,
			Source:  SourceBOSHConfigs,
			Summary: fmt.Sprintf("BOSH resurrection is disabled by resurrection config %q (%s)", r.ConfigName, r.Scope),
			Detail:  "A rule with enabled: false exists in a BOSH resurrection config. Inspect with: bosh configs --type=resurrection",
		})
	}

	sort.Strings(deployments)
	for _, d := range deployments {
		source := SourceBOSHDeploymentPrefix + d
		instances, err := c.bosh.Instances(ctx, d)
		if err != nil {
			fail(source, "fetching instance health for deployment "+d, err)
			continue
		}
		res.Issues = append(res.Issues, EvaluateInstances(c.cfg, d, instances)...)
	}
	return res
}

// EvaluateInstances turns the director's view of one deployment into issues.
func EvaluateInstances(cfg *Config, deployment string, instances []Instance) []Issue {
	source := SourceBOSHDeploymentPrefix + deployment
	var issues []Issue

	for _, inst := range instances {
		// Instances without a VM are errands that are not currently running,
		// or instances the operator detached. Nothing to assess.
		if inst.VMCID == "" {
			continue
		}
		base := Issue{
			Source:     source,
			Deployment: deployment,
			Instance:   inst.Name(),
			AZ:         inst.AZ,
			VMCID:      inst.VMCID,
			IPs:        inst.IPs,
		}
		if inst.Index != nil {
			base.Index = strconv.Itoa(*inst.Index)
		}
		keyFor := func(t string) string { return t + "|" + deployment + "|" + inst.Name() }

		if inst.JobState == "unresponsive agent" {
			i := base
			i.Key, i.Type = keyFor(TypeUnresponsive), TypeUnresponsive
			i.Summary = fmt.Sprintf("VM is unresponsive: %s in deployment %s", inst.Name(), deployment)
			i.Detail = "The BOSH agent on this VM is not responding to the Director."
			issues = append(issues, i)
			continue // no process or vitals data for an unresponsive VM
		}

		// Only judge job health when the operator wants the instance running.
		if inst.State == "" || inst.State == "started" {
			var failing []string
			for _, p := range inst.Processes {
				if p.State == "failing" {
					failing = append(failing, p.Name)
				}
			}
			if inst.JobState == "failing" || len(failing) > 0 {
				// When the VM is failing but no process says "failing", list
				// whatever is not running to give the reader a lead.
				if len(failing) == 0 {
					for _, p := range inst.Processes {
						if p.State != "running" {
							failing = append(failing, fmt.Sprintf("%s (%s)", p.Name, p.State))
						}
					}
				}
				i := base
				i.Key, i.Type = keyFor(TypeFailingJob), TypeFailingJob
				i.Summary = fmt.Sprintf("VM has a failing job: %s in deployment %s", inst.Name(), deployment)
				if len(failing) > 0 {
					i.Detail = "Failing processes: " + strings.Join(failing, ", ")
				} else {
					i.Detail = "Instance state reported by the Director: " + inst.JobState
				}
				issues = append(issues, i)
			}
		}

		if cpu, ok := cpuPercent(inst.Vitals); ok && cpu > cfg.CPUThresholdPercent {
			i := base
			i.Key, i.Type, i.Sustained = keyFor(TypeCPUPressure), TypeCPUPressure, true
			i.Summary = fmt.Sprintf("CPU pressure: %s in deployment %s is at %.1f%% CPU", inst.Name(), deployment, cpu)
			i.Detail = fmt.Sprintf("CPU usage %.1f%% (user %s%% + sys %s%%, iowait %s%%) exceeds the %.0f%% threshold.",
				cpu, orDash(inst.Vitals.CPU.User), orDash(inst.Vitals.CPU.Sys), orDash(inst.Vitals.CPU.Wait), cfg.CPUThresholdPercent)
			issues = append(issues, i)
		}
		if mem, ok := parsePercent(inst.Vitals.Mem.Percent); ok && mem > cfg.MemoryThresholdPercent {
			i := base
			i.Key, i.Type, i.Sustained = keyFor(TypeMemoryPressure), TypeMemoryPressure, true
			i.Summary = fmt.Sprintf("Memory pressure: %s in deployment %s is at %.1f%% memory", inst.Name(), deployment, mem)
			i.Detail = fmt.Sprintf("Memory usage %.1f%% exceeds the %.0f%% threshold.", mem, cfg.MemoryThresholdPercent)
			issues = append(issues, i)
		}
		if swap, ok := parsePercent(inst.Vitals.Swap.Percent); ok && swap > cfg.SwapThresholdPercent {
			i := base
			i.Key, i.Type, i.Sustained = keyFor(TypeSwapPressure), TypeSwapPressure, true
			i.Summary = fmt.Sprintf("Swap pressure: %s in deployment %s is at %.1f%% swap", inst.Name(), deployment, swap)
			i.Detail = fmt.Sprintf("Swap usage %.1f%% exceeds the %.0f%% threshold.", swap, cfg.SwapThresholdPercent)
			issues = append(issues, i)
		}
		// One issue per VM for space and one for inodes, naming every disk
		// that is over, so a second disk filling up does not change the key.
		if over := disksOver(inst.Vitals.Disk, cfg.DiskThresholdPercent, func(d DiskVitals) string { return d.Percent }); len(over) > 0 {
			i := base
			i.Key, i.Type, i.Sustained = keyFor(TypeDiskPressure), TypeDiskPressure, true
			i.Summary = fmt.Sprintf("Disk pressure: %s in deployment %s: %s", inst.Name(), deployment, strings.Join(over, ", "))
			i.Detail = fmt.Sprintf("Disk space used exceeds the %.0f%% threshold on: %s.", cfg.DiskThresholdPercent, strings.Join(over, ", "))
			issues = append(issues, i)
		}
		if over := disksOver(inst.Vitals.Disk, cfg.InodeThresholdPercent, func(d DiskVitals) string { return d.InodePercent }); len(over) > 0 {
			i := base
			i.Key, i.Type, i.Sustained = keyFor(TypeInodePressure), TypeInodePressure, true
			i.Summary = fmt.Sprintf("Inode pressure: %s in deployment %s: %s", inst.Name(), deployment, strings.Join(over, ", "))
			i.Detail = fmt.Sprintf("Inodes used exceed the %.0f%% threshold on: %s. A disk with no free inodes cannot create files even if it has free space.", cfg.InodeThresholdPercent, strings.Join(over, ", "))
			issues = append(issues, i)
		}
	}

	return issues
}

// disksOver lists the disks whose chosen figure exceeds the threshold, as
// "persistent disk at 95%", in a stable order.
func disksOver(disks map[string]DiskVitals, threshold float64, figure func(DiskVitals) string) []string {
	names := make([]string, 0, len(disks))
	for name := range disks {
		names = append(names, name)
	}
	sort.Strings(names)
	var over []string
	for _, name := range names {
		if pct, ok := parsePercent(figure(disks[name])); ok && pct > threshold {
			over = append(over, fmt.Sprintf("%s disk at %.0f%%", name, pct))
		}
	}
	return over
}

// cpuPercent is user + system time. I/O wait is reported but not counted:
// a VM waiting on disk is not short of CPU.
func cpuPercent(v Vitals) (float64, bool) {
	user, okU := parsePercent(v.CPU.User)
	sys, okS := parsePercent(v.CPU.Sys)
	if !okU && !okS {
		return 0, false
	}
	return user + sys, true
}

func parsePercent(s string) (float64, bool) {
	s = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(s), "%"))
	if s == "" {
		return 0, false
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, false
	}
	return f, true
}

func orDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}
