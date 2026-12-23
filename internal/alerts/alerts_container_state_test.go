//go:build testing

package alerts_test

import (
	"encoding/json"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/henrygd/beszel/internal/alerts"
	"github.com/henrygd/beszel/internal/entities/container"
	"github.com/henrygd/beszel/internal/entities/system"
	beszelTests "github.com/henrygd/beszel/internal/tests"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newContainerStateAlertTestFixture(t *testing.T, min int) *containerAlertTestFixture {
	t.Helper()

	hub, user := beszelTests.GetHubWithUser(t)
	systems, err := beszelTests.CreateSystems(hub, 1, user.Id, "up")
	require.NoError(t, err)

	userSettings, err := hub.FindFirstRecordByFilter("user_settings", "user={:user}", map[string]any{"user": user.Id})
	require.NoError(t, err)
	userSettings.Set("settings", `{"emails":["test@example.com"],"webhooks":[]}`)
	require.NoError(t, hub.Save(userSettings))

	alertRecord, err := beszelTests.CreateRecord(hub, "alerts", map[string]any{
		"name":   "ContainerState",
		"system": systems[0].Id,
		"user":   user.Id,
		"min":    min,
	})
	require.NoError(t, err)

	return &containerAlertTestFixture{
		hub:          hub,
		am:           alerts.NewTestAlertManagerWithoutWorker(hub),
		alertID:      alertRecord.Id,
		systemRecord: systems[0],
	}
}

func ctrState(name, status string) *container.Stats {
	return &container.Stats{Name: name, Id: name + "-id", Status: status}
}

func TestContainerStateAlertExitedAndRecovered(t *testing.T) {
	f := newContainerStateAlertTestFixture(t, 1)
	defer f.cleanup()

	synctest.Test(t, func(t *testing.T) {
		running := []*container.Stats{ctrState("web", "Up 3 hours"), ctrState("db", "Up 3 hours")}
		f.submit(t, running, nil)
		f.assertTriggered(t, false, "Running containers should not trigger")
		assert.Equal(t, 0, f.hub.TestMailer.TotalSend())

		f.submit(t, []*container.Stats{ctrState("web", "Exited (1) 5 seconds ago"), ctrState("db", "Up 3 hours")}, func(string) (string, error) {
			return "starting\nERROR: config missing\n", nil
		})
		f.assertTriggered(t, true, "An exited container should trigger a one-minute alert at once")
		require.Equal(t, 1, f.hub.TestMailer.TotalSend())
		msg := f.hub.TestMailer.LastMessage()
		assert.Contains(t, msg.Subject, "web")
		assert.Contains(t, msg.Subject, "exited (1)")
		assert.Contains(t, msg.Text, "web: Exited (1)")
		assert.Contains(t, msg.Text, "ERROR: config missing")

		// No repeat while it stays exited.
		f.submit(t, []*container.Stats{ctrState("web", "Exited (1) 2 minutes ago"), ctrState("db", "Up 3 hours")}, nil)
		assert.Equal(t, 1, f.hub.TestMailer.TotalSend())

		// Unknown container data changes nothing.
		require.NoError(t, f.am.HandleContainerAlerts(f.systemRecord, &system.CombinedData{}, nil))
		f.assertTriggered(t, true, "Unknown data should not resolve")

		f.submit(t, running, nil)
		waitForContainerAlert(time.Second)
		f.assertTriggered(t, false, "Alert should resolve when the container runs again")
		require.Equal(t, 2, f.hub.TestMailer.TotalSend())
		assert.Contains(t, f.hub.TestMailer.LastMessage().Subject, "web is running again")
	})
}

func TestContainerStateAlertMissingContainer(t *testing.T) {
	f := newContainerStateAlertTestFixture(t, 1)
	defer f.cleanup()

	synctest.Test(t, func(t *testing.T) {
		f.submit(t, []*container.Stats{ctrState("web", "Up 1 hour"), ctrState("db", "Up 1 hour")}, nil)
		// db disappears from the list (stopped while the agent lists only running containers)
		f.submit(t, []*container.Stats{ctrState("web", "Up 1 hour")}, nil)
		f.assertTriggered(t, true, "A container that disappears should trigger")
		require.Equal(t, 1, f.hub.TestMailer.TotalSend())
		assert.Contains(t, f.hub.TestMailer.LastMessage().Subject, "Container db stopped")

		// Removed for good: forgotten after a day, without another notification.
		waitForContainerAlert(25 * time.Hour)
		f.submit(t, []*container.Stats{ctrState("web", "Up 1 day")}, nil)
		f.assertTriggered(t, false, "A long-gone container should be forgotten")
		assert.Equal(t, 1, f.hub.TestMailer.TotalSend())
	})
}

func TestContainerStateAlertIgnoresAlreadyStopped(t *testing.T) {
	f := newContainerStateAlertTestFixture(t, 1)
	defer f.cleanup()

	synctest.Test(t, func(t *testing.T) {
		f.submit(t, []*container.Stats{ctrState("web", "Up 1 hour"), ctrState("old", "Exited (0) 3 days ago")}, nil)
		f.assertTriggered(t, false, "Containers already stopped are ignored")
		assert.Equal(t, 0, f.hub.TestMailer.TotalSend())

		f.submit(t, []*container.Stats{ctrState("web", "Up 1 hour"), ctrState("old", "Up 2 seconds")}, nil)
		f.assertTriggered(t, false, "")
		assert.Equal(t, 0, f.hub.TestMailer.TotalSend(), "Starting an ignored container sends nothing")

		f.submit(t, []*container.Stats{ctrState("web", "Up 1 hour"), ctrState("old", "Exited (0) 1 second ago")}, nil)
		f.assertTriggered(t, true, "")
		assert.Equal(t, 1, f.hub.TestMailer.TotalSend(), "It is reported once it stops again")
	})
}

func TestContainerStateAlertWaitsForDuration(t *testing.T) {
	f := newContainerStateAlertTestFixture(t, 5)
	defer f.cleanup()

	synctest.Test(t, func(t *testing.T) {
		f.submit(t, []*container.Stats{ctrState("web", "Up 1 hour"), ctrState("api", "Up 1 hour")}, nil)

		// A brief restart (compose recreate) shouldn't notify.
		f.submit(t, []*container.Stats{ctrState("web", "Restarting (1) 2 seconds ago"), ctrState("api", "Up 1 hour")}, nil)
		waitForContainerAlert(time.Minute)
		f.submit(t, []*container.Stats{ctrState("web", "Up 3 seconds"), ctrState("api", "Up 1 hour")}, nil)
		f.assertTriggered(t, false, "")
		assert.Equal(t, 0, f.hub.TestMailer.TotalSend())

		// Stuck restarting, then exited: one notification after 5 minutes.
		f.submit(t, []*container.Stats{ctrState("web", "Restarting (1) 1 second ago"), ctrState("api", "Up 1 hour (Paused)")}, nil)
		waitForContainerAlert(3 * time.Minute)
		f.submit(t, []*container.Stats{ctrState("web", "Exited (1) 1 second ago"), ctrState("api", "Up 1 hour (Paused)")}, nil)
		assert.Equal(t, 0, f.hub.TestMailer.TotalSend())
		waitForContainerAlert(2 * time.Minute)
		f.submit(t, []*container.Stats{ctrState("web", "Exited (1) 2 minutes ago"), ctrState("api", "Up 1 hour (Paused)")}, nil)
		require.Equal(t, 1, f.hub.TestMailer.TotalSend())
		msg := f.hub.TestMailer.LastMessage()
		assert.Contains(t, msg.Subject, "2 containers")
		assert.Contains(t, msg.Text, "api: Paused")
		assert.Contains(t, msg.Text, "web: Exited (1)")
		f.assertTriggered(t, true, "")
	})
}

func TestContainerStateAlertStatePersists(t *testing.T) {
	f := newContainerStateAlertTestFixture(t, 1)
	defer f.cleanup()

	synctest.Test(t, func(t *testing.T) {
		f.submit(t, []*container.Stats{ctrState("web", "Up 1 hour")}, nil)
		record, err := f.hub.FindRecordById("alerts", f.alertID)
		require.NoError(t, err)
		raw, err := json.Marshal(record.Get("state"))
		require.NoError(t, err)
		assert.True(t, strings.Contains(string(raw), `"web"`), "state should list the container: %s", raw)

		// A fresh alert manager (hub restart) keeps the baseline and still detects the stop.
		am := alerts.NewTestAlertManagerWithoutWorker(f.hub)
		require.NoError(t, am.HandleContainerAlerts(f.systemRecord, &system.CombinedData{Containers: []*container.Stats{}}, nil))
		assert.Equal(t, 1, f.hub.TestMailer.TotalSend())
	})
}
