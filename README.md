# PCF Alerting tile

An Ops Manager tile that deploys one small VM which periodically checks the health of the foundation and emails when it is unhealthy.

## What triggers an alert

| Condition | How it is detected |
|---|---|
| A VM is unresponsive | The BOSH Director reports `unresponsive agent` for the instance |
| A VM has a failing job | The instance, or any of its processes, is `failing` |
| The BOSH resurrector is off | The Director reports `{"resurrection": false}` at `/resurrection` (`bosh curl /resurrection`), "Enable VM Resurrector Plugin" is off in the BOSH Director tile, or a BOSH resurrection config has an `enabled: false` rule |
| CPU pressure | A VM's CPU usage (user + system) exceeds the threshold (default 90%) |
| Memory pressure | A VM's memory usage exceeds the threshold (default 90%) |
| Swap pressure | A VM's swap usage exceeds the threshold (default 90%) |
| Disk pressure | Space used on a VM's system, ephemeral or persistent disk exceeds the threshold (default 90%) |
| Inode pressure | Inodes used on a VM's system, ephemeral or persistent disk exceed the threshold (default 90%) |
| The check itself fails | The Director or Ops Manager cannot be reached or rejects the credentials |

Every BOSH deployment on the Director is checked: TAS, other tiles, and on-demand service instances.

Each email has a summary line per issue plus the deployment, instance (`group/guid` and index), VM ID (CID), IP address and AZ of the affected VM. An issue is emailed when it first appears, again every reminder interval while it persists, and once when it clears.

## Build

Requires Go, Ruby, the [bosh CLI](https://bosh.io/docs/cli-v2-install/) and [kiln](https://github.com/pivotal-cf/kiln):

```bash
brew install cloudfoundry/tap/bosh-cli
brew tap pivotal-cf/kiln https://github.com/pivotal-cf/kiln && brew install kiln

scripts/build.sh            # -> build/pcf-alerting-<VERSION>.pivotal
```

kiln only bakes from a git repository with at least one commit.

The tile targets `ubuntu-jammy` stemcells; change `tile/Kilnfile.lock` to target another stemcell line.

## Install

1. Upload `pcf-alerting-<version>.pivotal` to Ops Manager and add it to the Installation Dashboard.
2. Configure the tile:
   - **Assign AZs and Networks** – the network must be able to reach the Director (25555, 8443), Ops Manager (443) and the SMTP relay.
   - **Alert Settings** – foundation name (required; every email subject starts with `[Alert] Tanzu <foundation name>:`), check interval, thresholds, reminder interval.
   - **Email (SMTP)** – relay, sender, recipients, and authentication if the relay needs it.
   - **BOSH Director** and **Ops Manager** – optional overrides, see below.
3. Apply Changes.

### Credentials

Nothing has to be created by hand. The tile sets `bosh_read_creds: true`, so Ops Manager creates a read-only BOSH UAA client for it, and it uses the restricted-view API client that Ops Manager hands to tiles to read the Director tile's resurrector setting.

Override them on the tile's forms if needed:

- **BOSH Director** – a UAA client of your own with the `bosh.read` authority:

  ```bash
  uaac target https://<director-ip>:8443 --ca-cert /var/tempest/workspaces/default/root_ca_certificate
  uaac token owner get login -s <Uaa Login Client Credentials>     # user: admin / <Uaa Admin User Credentials>
  uaac client add pcf-alerting --authorized_grant_types client_credentials --authorities bosh.read --secret <secret>
  ```

- **Ops Manager** – URL plus either a user or a UAA client. Use this (or tick "Skip TLS verification") if alerts report that the resurrector setting could not be read, for example because Ops Manager has a self-signed certificate.

## Operate

```bash
bosh -d pcf-alerting-<guid> ssh health-monitor
tail -f /var/vcap/sys/log/health-monitor/health-monitor.stderr.log

# send a test email with the deployed settings
/var/vcap/packages/health-monitor/bin/health-monitor \
  -config /var/vcap/jobs/health-monitor/config/config.json -test-email
```

### Alert log and turning email off

Every check writes a short block to `health-monitor.stderr.log`, whether or not email is enabled:

```
check finished in 1m51s: 8 issue(s) detected, 8 new, 0 ongoing, 0 resolved
  issue: [unresponsive_vm] VM is unresponsive: router/5dde2580-... in deployment cf-...
  issue: [memory_pressure] Memory pressure: clock_global/5934d200-... in deployment cf-... is at 95.0% memory
  resolved: [failing_job] VM has a failing job: ...
```

Each issue that is still present is listed on every check; an issue is listed once as `resolved` when it clears. VM ID, IP address and AZ are in the email and in `/var/vcap/data/health-monitor/state.json`, not in the log.

Untick **Send email alerts** on the Email (SMTP) form to stop email while keeping the checks and the log. The SMTP fields may then be left blank. Issues that were logged while email was off are not emailed as new when it is switched back on; they are included in the next reminder.

Notes:

- Alert history lives on the VM's ephemeral disk. If the VM is recreated, issues that are still active are emailed again as new.
- Each check starts one short "retrieve vm-stats" task per deployment on the Director, so they show up in `bosh tasks --recent`.
- CPU and memory figures are the instantaneous values the BOSH agent reports. Use "Consecutive checks before a resource alert" to ignore short spikes.
- Jobs are briefly `failing` while a deployment is being updated, so an Apply Changes can produce alerts that resolve by themselves.
- SMTP authentication uses AUTH PLAIN and requires STARTTLS or implicit TLS.
