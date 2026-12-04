package telemetry

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"math/rand/v2"
	"os"
	"time"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// Run checks once after a random delay of up to an hour, which spreads the
// boxes an update restarted together, then every hour until ctx is done.
func (t *Telemetry) Run(ctx context.Context) {
	delay := time.NewTimer(startDelay())
	defer delay.Stop()
	select {
	case <-delay.C:
	case <-ctx.Done():
		return
	}
	hourly := time.NewTicker(time.Hour)
	defer hourly.Stop()
	for {
		t.Check(ctx)
		select {
		case <-hourly.C:
		case <-ctx.Done():
			return
		}
	}
}

// heartbeatEvery is how often a box says it is running. Every three hours rather
// than once a day: the count of boxes follows the day instead of lagging a day
// behind it, for eight small events a day per box.
const heartbeatEvery = 3 * time.Hour

// startDelay is random, from 0 to 60 minutes, unless the install check sets
// CASAOS_TELEMETRY_START_DELAY (a Go duration).
func startDelay() time.Duration {
	if delay, err := time.ParseDuration(os.Getenv(startDelayEnv)); err == nil && delay >= 0 {
		return delay
	}
	return rand.N(time.Hour)
}

// Check is one hourly pass:
//  1. statistics off: delete upgraded-from and the failure markers, build nothing, send nothing;
//  2. upgraded-from present: send version_changed, delete the file only once sent
//     (a value equal to the running release, a repair re-run or an upgrade that
//     failed before the copy, is deleted unsent: nothing changed);
//  3. a failure marker there (update-failed, then module-failed/<name>): send it, delete
//     it once sent (statistics off, step 1 deletes them unsent);
//  4. last_sent absent or heartbeatEvery old: send heartbeat, record last_sent only
//     once sent.
//
// A failure is logged and waits for the next check: nothing is retried sooner
// or queued.
func (t *Telemetry) Check(ctx context.Context) {
	// One clock reading for the whole pass: last_sent then marks when the box
	// was counted, not when the send returned, so the hourly check three hours
	// later is due and the cadence does not slip to four hours.
	now := t.Now()
	upgradedFrom := t.path(upgradedFromFile)
	state := t.load()
	if !state.Enabled {
		if err := os.Remove(upgradedFrom); err != nil && !errors.Is(err, fs.ErrNotExist) {
			logger.Info("telemetry: cannot delete upgraded-from", zap.Error(err))
		}
		t.dropFailures()
		return
	}

	_, err := os.Stat(upgradedFrom)
	changed := err == nil
	// Absent or at least heartbeatEvery old. A last_sent a little in the future
	// waits for the clock; heartbeatEvery or more ahead (a clock that was once
	// far off) is due, or the box would drop out of the count until then.
	age := now.Sub(state.LastSent)
	due := state.LastSent.IsZero() || age >= heartbeatEvery || age <= -heartbeatEvery
	if !changed && !due && !t.failuresPending() {
		return
	}

	if state.ID == "" {
		// Made on first use and kept before it is sent: an id that could not be
		// kept would count the box again at every check.
		if state, err = t.modify(func(s *State) {
			if s.ID == "" {
				s.ID = uuid.NewString()
			}
		}); err != nil {
			logger.Info("telemetry: cannot save telemetry.json", zap.Error(err))
			return
		}
		if !state.Enabled {
			return // turned off in the meantime
		}
	}

	properties := t.Properties()
	if previous := t.fileValue(upgradedFromFile); changed && previous == properties["distribution"] {
		if err := os.Remove(upgradedFrom); err != nil {
			logger.Info("telemetry: cannot delete upgraded-from", zap.Error(err))
		}
	} else if changed {
		event := maps.Clone(properties)
		event["previous_distribution"] = previous
		if err := t.send(ctx, "version_changed", state.ID, event); err != nil {
			logger.Info("telemetry: send failed", zap.String("event", "version_changed"), zap.Error(err))
		} else if err := os.Remove(upgradedFrom); err != nil {
			logger.Info("telemetry: cannot delete upgraded-from", zap.Error(err))
		}
	}
	t.sendUpdateFailed(ctx, state.ID, properties)
	t.sendModulesFailed(ctx, state.ID, properties)
	if due {
		if err := t.send(ctx, "heartbeat", state.ID, properties); err != nil {
			logger.Info("telemetry: send failed", zap.String("event", "heartbeat"), zap.Error(err))
		} else if _, err := t.modify(func(s *State) { s.LastSent = now.UTC().Truncate(time.Second) }); err != nil {
			logger.Info("telemetry: cannot save telemetry.json", zap.Error(err))
		}
	}
}
