package autoupdate

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"
)

// A night the network check holds back starts nothing, writes no attempt, keeps the rest of that
// night from trying again, and counts; the third night in a row is told once; a night the check
// lets through starts the update and the count anew.
func TestTheNetworkCheckHoldsTheNightBackAndTellsTheThirdInARow(t *testing.T) {
	a, b := newBox(t)
	saveState(t, a, on())
	var told []string
	a.Notify = func(result, version string) { told = append(told, result+" "+version) }
	var checked []string
	netErr := errors.New("github.com does not answer: no answer in 10s")
	a.NetworkCheck = func(_ context.Context, release string) error { checked = append(checked, release); return netErr }

	night := func(day string) {
		t.Helper()
		for _, clock := range []string{"03:30", "04:30"} { // two passes in one window
			a.Now = func() time.Time { return local(day + " " + clock) }
			a.Check(context.Background())
		}
	}

	night("2026-09-24")
	if len(b.started) != 0 || a.load().Last != nil {
		t.Fatalf("started %v, last %+v: a night held back is no attempt", b.started, a.load().Last)
	}
	if got := a.load().NetworkSkips; got == nil || got.Count != 1 {
		t.Fatalf("network skips = %+v after one night, want 1", got)
	}
	if !reflect.DeepEqual(checked, []string{"v0.5.8"}) {
		t.Fatalf("checked %v: the second pass of the night must not check again", checked)
	}
	if next := a.Status().Next; next == nil || !next.NotBefore.Equal(local("2026-09-25 03:00")) {
		t.Fatalf("next = %+v, want the next night", next)
	}

	night("2026-09-25")
	night("2026-09-26")
	night("2026-09-27")
	if got := a.load().NetworkSkips.Count; got != 4 {
		t.Fatalf("network skips = %d after four nights, want 4", got)
	}
	if !reflect.DeepEqual(told, []string{"network v0.5.8"}) {
		t.Fatalf("told %v, want the third night once", told)
	}

	// a good night: the update starts and the count is gone
	a.NetworkCheck = func(context.Context, string) error { return nil }
	night("2026-09-28")
	if !reflect.DeepEqual(b.started, []string{"v0.5.8"}) || a.load().NetworkSkips != nil {
		t.Fatalf("started %v, skips %+v: a good night starts the update and resets the count", b.started, a.load().NetworkSkips)
	}
}

// The count is of nights in a row: a good night between two bad ones starts it again.
func TestAGoodNightResetsTheNetworkCount(t *testing.T) {
	a, b := newBox(t)
	saveState(t, a, on())
	told := 0
	a.Notify = func(result, _ string) {
		if result == resultNetwork {
			told++
		}
	}
	bad := true
	a.NetworkCheck = func(context.Context, string) error {
		if bad {
			return errors.New("slow")
		}
		return nil
	}
	b.startErr = ErrBusy // the update does not start: the next night checks again
	for i, day := range []string{"2026-09-24", "2026-09-25", "2026-09-26", "2026-09-27", "2026-09-28"} {
		bad = i != 2
		a.Now = func() time.Time { return local(day + " 03:30") }
		a.Check(context.Background())
	}
	if got := a.load().NetworkSkips; got == nil || got.Count != 2 || told != 0 {
		t.Fatalf("skips %+v, told %d: bad, bad, good, bad, bad is two in a row, never three", got, told)
	}
}

// Without a network check, nothing changes.
func TestNoNetworkCheckStartsAsBefore(t *testing.T) {
	a, b := newBox(t)
	saveState(t, a, on())
	a.Check(context.Background())
	if !reflect.DeepEqual(b.started, []string{"v0.5.8"}) || a.load().NetworkSkips != nil {
		t.Fatalf("started %v, skips %+v", b.started, a.load().NetworkSkips)
	}
}
