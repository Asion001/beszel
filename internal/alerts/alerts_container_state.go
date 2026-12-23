package alerts

import (
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/henrygd/beszel/internal/entities/container"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

const (
	// containerStateAlertName is the value stored in the alerts.name field for
	// alerts on containers that stop, exit, restart, pause or disappear.
	containerStateAlertName = "ContainerState"
	// containerStateMissingStatus describes a container that was running and is
	// no longer reported by the agent (stopped or removed while the agent only
	// lists running containers).
	containerStateMissingStatus = "Stopped"
	// containerStateForgetAfter is how long a missing container that was already
	// reported stays tracked, so a removed container doesn't keep the alert active forever.
	containerStateForgetAfter = 24 * time.Hour
)

// containerStateAlertState is the persisted runtime state of a ContainerState alert,
// stored in the alert's hidden "state" field so it survives hub restarts.
type containerStateAlertState struct {
	// Containers maps container names to their last observed state. Names are used
	// instead of IDs so a container recreated by compose is tracked as the same one.
	Containers map[string]*containerStateEntry `json:"containers"`
}

type containerStateEntry struct {
	Id string `json:"id,omitempty"`
	// Status is the bad state description (empty while the container runs normally).
	Status string `json:"status,omitempty"`
	// Since is when the container entered its bad state (Unix milliseconds).
	Since int64 `json:"since,omitempty"`
	// Notified is true once a notification was sent for the current bad state.
	Notified bool `json:"notified,omitempty"`
	// Ignored is true for a bad state that already existed when the container was
	// first seen. It is neither reported nor counted as active.
	Ignored bool `json:"ignored,omitempty"`
	// Missing is true when the container is no longer reported by the agent.
	Missing bool `json:"missing,omitempty"`
}

func (e *containerStateEntry) bad() bool {
	return e.Status != ""
}

// containerBadState returns a short description of a container's state if it is
// not running normally, or "" if it is running. It works on the status text the
// agent sends, e.g. "Up 3 hours", "Up 2 days (Paused)", "Exited (1) 5 minutes ago",
// "Restarting (1) 10 seconds ago" or "Dead".
func containerBadState(status string) string {
	s := strings.ToLower(strings.TrimSpace(status))
	if s == "" {
		return ""
	}
	switch {
	case strings.HasPrefix(s, "exited"):
		return trimDockerStatusAgo(status)
	case strings.HasPrefix(s, "restarting"):
		return "Restarting"
	case strings.HasPrefix(s, "dead"):
		return "Dead"
	case strings.HasPrefix(s, "removing"):
		return "Removing"
	case strings.HasPrefix(s, "paused"), strings.Contains(s, "(paused)"):
		return "Paused"
	}
	return ""
}

// trimDockerStatusAgo turns "Exited (1) 5 minutes ago" into "Exited (1)".
func trimDockerStatusAgo(status string) string {
	status = strings.TrimSpace(status)
	if idx := strings.Index(status, ")"); idx != -1 {
		return status[:idx+1]
	}
	return status
}

// containerStateChange is a container whose notification state changed in this update.
type containerStateChange struct {
	name   string
	id     string
	status string
}

// HandleContainerStateAlerts checks configured "ContainerState" alerts for a
// system against the container list in the latest agent update. It notifies
// when a container that was running stops, exits, restarts, is paused or is no
// longer reported, once it has stayed that way for the configured duration, and
// again when it runs normally again. Containers already in a bad state when the
// alert is created are treated as known and are only reported after they recover
// and fail again.
func (am *AlertManager) HandleContainerStateAlerts(systemRecord *core.Record, containers []*container.Stats, fetchLogs FetchContainerLogsFunc) error {
	if containers == nil {
		// Unknown Docker state: never treat it as all containers stopping.
		return nil
	}
	alerts := am.alertsCache.GetAlertsByName(systemRecord.Id, containerStateAlertName)
	if len(alerts) == 0 {
		return nil
	}

	// Reduce the agent data to name -> (id, bad state) before touching the database.
	current := make(map[string]containerStateChange, len(containers))
	for _, c := range containers {
		if c == nil || c.Name == "" {
			continue
		}
		current[c.Name] = containerStateChange{name: c.Name, id: c.Id, status: containerBadState(c.Status)}
	}

	systemName := systemRecord.GetString("name")
	now := time.Now().UTC()
	var firstErr error
	for _, alertData := range alerts {
		if err := am.evaluateContainerStateAlert(alertData, systemName, current, now, fetchLogs); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (am *AlertManager) evaluateContainerStateAlert(alertData CachedAlertData, systemName string, current map[string]containerStateChange, now time.Time, fetchLogs FetchContainerLogsFunc) error {
	record, err := am.hub.FindRecordById("alerts", alertData.Id)
	if err != nil {
		return err
	}
	var state containerStateAlertState
	_ = record.UnmarshalJSONField("state", &state)
	if state.Containers == nil {
		state.Containers = make(map[string]*containerStateEntry, len(current))
	}

	minMinutes := max(1, record.GetInt("min"))
	minDuration := time.Duration(minMinutes) * time.Minute
	nowMs := now.UnixMilli()
	changed := false
	var failed, recovered []containerStateChange

	// Containers reported by the agent.
	for name, c := range current {
		entry, known := state.Containers[name]
		if !known {
			entry = &containerStateEntry{Id: c.id}
			state.Containers[name] = entry
			changed = true
			if c.status != "" {
				entry.Status, entry.Since = c.status, nowMs
				// A container first seen in a bad state is known, not a new failure.
				entry.Ignored = true
			}
			continue
		}
		if entry.Id != c.id {
			entry.Id = c.id
			changed = true
		}
		if c.status == "" {
			if entry.bad() {
				if entry.Notified {
					recovered = append(recovered, containerStateChange{name: name, id: c.id})
				}
				*entry = containerStateEntry{Id: c.id}
				changed = true
			}
			continue
		}
		if !entry.bad() || entry.Missing || entry.Status != c.status {
			// Entered a bad state, or moved from one bad state to another
			// (e.g. restarting -> exited). Keep the original start time and
			// notification status so a single outage notifies once.
			if !entry.bad() {
				entry.Since, entry.Notified = nowMs, false
			}
			entry.Status, entry.Missing = c.status, false
			changed = true
		}
	}

	// Containers the agent no longer reports.
	for name, entry := range state.Containers {
		if _, ok := current[name]; ok {
			continue
		}
		switch {
		case !entry.bad():
			entry.Status, entry.Since, entry.Notified, entry.Missing = containerStateMissingStatus, nowMs, false, true
			changed = true
		case (entry.Notified || entry.Ignored) && now.Sub(time.UnixMilli(entry.Since)) > containerStateForgetAfter:
			delete(state.Containers, name)
			changed = true
		}
	}

	// Containers that have been in a bad state long enough.
	for name, entry := range state.Containers {
		if !entry.bad() || entry.Notified || entry.Ignored {
			continue
		}
		// Like ContainerHealth, a one-minute alert fires on the first bad update.
		if minMinutes > 1 && now.Before(time.UnixMilli(entry.Since).Add(minDuration)) {
			continue
		}
		entry.Notified = true
		changed = true
		failed = append(failed, containerStateChange{name: name, id: entry.Id, status: entry.Status})
	}

	if !changed {
		return nil
	}

	triggered := false
	for _, entry := range state.Containers {
		if entry.bad() && entry.Notified {
			triggered = true
			break
		}
	}
	record.Set("state", state)
	record.Set("triggered", triggered)
	if err := am.hub.Save(record); err != nil {
		return err
	}

	link := am.hub.MakeLink("system", alertData.SystemID)
	linkText := "View " + systemName
	if len(failed) > 0 {
		sortContainerStateChanges(failed)
		title, message := am.containerStateFailedMessage(systemName, failed, fetchLogs)
		if err := am.SendAlert(AlertMessageData{
			UserID:   alertData.UserID,
			SystemID: alertData.SystemID,
			Title:    title,
			Message:  message,
			Link:     link,
			LinkText: linkText,
		}); err != nil {
			return err
		}
	}
	if len(recovered) > 0 {
		sortContainerStateChanges(recovered)
		var title string
		if len(recovered) == 1 {
			title = fmt.Sprintf("Container %s is running again on %s ✅", recovered[0].name, systemName)
		} else {
			title = fmt.Sprintf("%d containers are running again on %s ✅", len(recovered), systemName)
		}
		names := make([]string, len(recovered))
		for i, c := range recovered {
			names[i] = c.name
		}
		return am.SendAlert(AlertMessageData{
			UserID:   alertData.UserID,
			SystemID: alertData.SystemID,
			Title:    title,
			Message:  "Running again: " + strings.Join(names, ", "),
			Link:     link,
			LinkText: linkText,
		})
	}
	return nil
}

func sortContainerStateChanges(changes []containerStateChange) {
	slices.SortFunc(changes, func(a, b containerStateChange) int { return strings.Compare(a.name, b.name) })
}

func (am *AlertManager) containerStateFailedMessage(systemName string, failed []containerStateChange, fetchLogs FetchContainerLogsFunc) (title, message string) {
	if len(failed) == 1 {
		title = fmt.Sprintf("Container %s %s on %s \U0001F534", failed[0].name, containerStateVerb(failed[0].status), systemName)
	} else {
		title = fmt.Sprintf("%d containers stopped or restarting on %s \U0001F534", len(failed), systemName)
	}

	var body strings.Builder
	targets := make([]containerAlertTarget, 0, len(failed))
	for i, c := range failed {
		if i > 0 {
			body.WriteString("\n")
		}
		fmt.Fprintf(&body, "%s: %s", c.name, c.status)
		if c.id != "" {
			targets = append(targets, containerAlertTarget{id: c.id, name: c.name})
		}
	}
	body.WriteString(am.buildContainerLogsSection(targets, fetchLogs))

	message = body.String()
	if len(message) > containerAlertMessageMaxChars {
		cut := containerAlertMessageMaxChars
		for i := 0; i < utf8.UTFMax-1 && !utf8.RuneStart(message[cut]); i++ {
			cut--
		}
		message = message[:cut] + "\n…(truncated)"
	}
	return title, message
}

// containerStateVerb phrases a bad state for a notification title.
func containerStateVerb(status string) string {
	s := strings.ToLower(status)
	switch {
	case strings.HasPrefix(s, "exited"):
		return "exited " + strings.TrimSpace(strings.TrimPrefix(status, status[:len("exited")]))
	case s == "restarting":
		return "is restarting"
	case s == "paused":
		return "is paused"
	case s == "dead":
		return "is dead"
	case s == "removing":
		return "is being removed"
	}
	return "stopped"
}
