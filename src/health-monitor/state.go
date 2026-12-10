package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// Tracked is an issue we have seen, with its notification history.
type Tracked struct {
	Issue        Issue     `json:"issue"`
	FirstSeen    time.Time `json:"first_seen"`
	LastNotified time.Time `json:"last_notified"` // zero until an email went out
	Count        int       `json:"count"`         // consecutive checks it was present
}

func (t *Tracked) notified() bool { return !t.LastNotified.IsZero() }

// State is persisted between checks so that an issue is emailed once when it
// appears, again as a reminder, and once more when it clears - not every pass.
type State struct {
	Issues map[string]*Tracked `json:"issues"`
}

func LoadState(path string) (*State, error) {
	s := &State{Issues: map[string]*Tracked{}}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	if err := json.Unmarshal(raw, s); err != nil {
		// A corrupt state file must not stop monitoring; start clean.
		return &State{Issues: map[string]*Tracked{}}, err
	}
	if s.Issues == nil {
		s.Issues = map[string]*Tracked{}
	}
	return s, nil
}

func (s *State) Save(path string) error {
	raw, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Notification is what one email should contain.
type Notification struct {
	Time     time.Time
	New      []*Tracked // first time we tell anyone
	Reminder bool       // sent because the reminder interval elapsed
	Active   []*Tracked // already-notified issues that are still present
	Resolved []*Tracked // previously notified, now gone
}

func (n *Notification) ShouldSend() bool {
	return len(n.New) > 0 || len(n.Resolved) > 0 || (n.Reminder && len(n.Active) > 0)
}

// Plan folds the latest check into the state and works out what, if anything,
// should be emailed. Call Commit only after the email was sent successfully;
// if it was not, the next Plan produces the same notification again.
func (s *State) Plan(cfg *Config, res *CheckResult, now time.Time) *Notification {
	n := &Notification{Time: now}
	seen := map[string]bool{}

	for _, issue := range res.Issues {
		if seen[issue.Key] {
			continue
		}
		seen[issue.Key] = true
		t, ok := s.Issues[issue.Key]
		if !ok {
			t = &Tracked{FirstSeen: now}
			s.Issues[issue.Key] = t
		}
		t.Issue = issue // refresh details (current CPU %, IPs, ...)
		t.Count++

		switch {
		case t.notified():
			n.Active = append(n.Active, t)
			if r := cfg.ReminderInterval(); r > 0 && now.Sub(t.LastNotified) >= r {
				n.Reminder = true
			}
		case !issue.Sustained || t.Count >= cfg.PressureConsecutiveChecks:
			n.New = append(n.New, t)
		}
	}

	for key, t := range s.Issues {
		if seen[key] {
			continue
		}
		if res.Unverified(t.Issue.Source) {
			// We could not look this time; it is neither present nor resolved.
			if t.notified() {
				n.Active = append(n.Active, t)
			}
			continue
		}
		if t.notified() && cfg.SendResolved {
			n.Resolved = append(n.Resolved, t)
		} else {
			delete(s.Issues, key)
		}
	}

	sortTracked(n.New)
	sortTracked(n.Active)
	sortTracked(n.Resolved)
	return n
}

// Commit records that the notification was delivered.
func (s *State) Commit(n *Notification) {
	for _, t := range n.New {
		t.LastNotified = n.Time
	}
	if n.Reminder {
		for _, t := range n.Active {
			t.LastNotified = n.Time
		}
	}
	for _, t := range n.Resolved {
		delete(s.Issues, t.Issue.Key)
	}
}

func sortTracked(ts []*Tracked) {
	sort.Slice(ts, func(i, j int) bool {
		a, b := ts[i].Issue, ts[j].Issue
		if a.Type != b.Type {
			return typeRank(a.Type) < typeRank(b.Type)
		}
		return a.Key < b.Key
	})
}

func typeRank(t string) int {
	switch t {
	case TypeMonitorError:
		return 0
	case TypeUnresponsive:
		return 1
	case TypeFailingJob:
		return 2
	case TypeResurrectorOff:
		return 3
	case TypeCPUPressure:
		return 4
	case TypeMemoryPressure:
		return 5
	case TypeDiskPressure:
		return 6
	case TypeInodePressure:
		return 7
	case TypeSwapPressure:
		return 8
	}
	return 9
}
