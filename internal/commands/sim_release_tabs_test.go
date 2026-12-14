package commands

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/edxeth/agent-ios/internal/core"
	"github.com/edxeth/agent-ios/internal/sim"
	"github.com/edxeth/agent-ios/internal/transport"
	"github.com/edxeth/agent-ios/internal/webkit/testutil/fakewebkit"
)

// sim release closes every Safari tab of the simulator (Safari's Close
// All Tabs through AXe, sim.Sim.CloseAllTabs) in the turn of the owner
// that releases, before the reservation ends; any failure of that step
// leaves the release as it was, with one line that says why the tabs
// stayed open.

// fakeCloseAllTabs replaces sim release's closing of Safari's tabs with fn
// for the test.
func fakeCloseAllTabs(t *testing.T, fn func(ctx context.Context) (int, error)) {
	t.Helper()
	prev := simCloseAllTabs
	simCloseAllTabs = func(ctx context.Context, _ Env) (int, error) { return fn(ctx) }
	t.Cleanup(func() { simCloseAllTabs = prev })
}

// simRelease runs sim release for session as the daemon does.
func simRelease(t *testing.T, m *core.Manager, res *core.Reservations, session string) (Result, error) {
	t.Helper()
	return simReleaseCtx(t, context.Background(), m, res, session)
}

// simReleaseCtx is simRelease under ctx, the command's context.
func simReleaseCtx(t *testing.T, ctx context.Context, m *core.Manager, res *core.Reservations, session string) (Result, error) {
	t.Helper()
	inv, err := Parse([]string{"sim", "release"}, func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	inv.Input.Global.Session = session
	return inv.Cmd.Run(ctx, &resEnv{&mgrEnv{m: m}, res}, inv.Input)
}

// The tabs close while the releasing owner still holds its turn, and the
// output and data say how many closed.
func TestSimReleaseClosesSafarisTabsInItsTurn(t *testing.T) {
	res := &core.Reservations{Dir: t.TempDir()}
	m, _ := newTabManagerWith(t, res)
	if _, err := res.Reserve(core.SimulatorDevice, "a", time.Minute); err != nil {
		t.Fatal(err)
	}
	calls := 0
	fakeCloseAllTabs(t, func(context.Context) (int, error) {
		calls++
		if mine, _, err := res.Check(core.SimulatorDevice, "a"); err != nil || mine == nil {
			t.Errorf("the tabs closed outside a's turn: %v, %v", mine, err)
		}
		return 3, nil
	})
	r, err := simRelease(t, m, res, "a")
	if err != nil || calls != 1 || !strings.Contains(r.Text, "\nclosed 3 Safari tab(s)") || r.Data.(map[string]any)["safariTabsClosed"] != 3 {
		t.Fatalf("sim release = %q, %v, %v (%d closings)", r.Text, r.Data, err, calls)
	}
	if mine, other, _ := res.Check(core.SimulatorDevice, "a"); mine != nil || other != nil {
		t.Fatal("the reservation outlived sim release")
	}
}

// Without a turn (a free simulator) nothing fences the simulator against
// other agents, so sim release closes no tab.
func TestSimReleaseWithoutATurnClosesNoTab(t *testing.T) {
	res := &core.Reservations{Dir: t.TempDir()}
	m, _ := newTabManagerWith(t, res)
	fakeCloseAllTabs(t, func(context.Context) (int, error) {
		t.Error("sim release closed tabs without a turn")
		return 0, nil
	})
	if r, err := simRelease(t, m, res, "a"); err != nil || strings.Contains(r.Text, "Safari") {
		t.Fatalf("sim release = %q, %v", r.Text, err)
	}
}

// Every failure of the closing (no axe, an alert in front, a missing
// control) leaves the release as before: exit 0, the reservation released,
// and one line that says why the tabs stayed open.
func TestSimReleaseReleasesWhenSafarisTabsStayOpen(t *testing.T) {
	for _, tc := range []struct {
		err  error
		line string
	}{
		{sim.ErrNoAXe, "\nnote: Safari's tabs were not closed: " + sim.ErrNoAXe.Error()},
		{sim.ErrSafariBlocked, "\nwarning: Safari's tabs stayed open: " + sim.ErrSafariBlocked.Error()},
		{errors.New("the screen shows no Close All Tabs"), "\nwarning: Safari's tabs stayed open: the screen shows no Close All Tabs"},
	} {
		res := &core.Reservations{Dir: t.TempDir()}
		m, _ := newTabManagerWith(t, res)
		if _, err := res.Reserve(core.SimulatorDevice, "a", time.Minute); err != nil {
			t.Fatal(err)
		}
		fakeCloseAllTabs(t, func(context.Context) (int, error) { return 0, tc.err })
		r, err := simRelease(t, m, res, "a")
		if err != nil || !strings.HasSuffix(r.Text, tc.line) || strings.Count(r.Text, "\n") != 1 || r.Data.(map[string]any)["released"] != true {
			t.Fatalf("%v: sim release = %q, %v; want the line %q", tc.err, r.Text, err, tc.line)
		}
		if mine, _, _ := res.Check(core.SimulatorDevice, "a"); mine != nil {
			t.Fatalf("%v: the reservation outlived sim release", tc.err)
		}
	}
}

// The closing gets simReleaseTabsWait at most: a step that does not end
// is cut off at that deadline, and the release goes on.
func TestSimReleaseBoundsTheClosingOfTabs(t *testing.T) {
	res := &core.Reservations{Dir: t.TempDir()}
	m, _ := newTabManagerWith(t, res)
	if _, err := res.Reserve(core.SimulatorDevice, "a", time.Minute); err != nil {
		t.Fatal(err)
	}
	prev := simReleaseTabsWait
	simReleaseTabsWait = 50 * time.Millisecond
	t.Cleanup(func() { simReleaseTabsWait = prev })
	fakeCloseAllTabs(t, func(ctx context.Context) (int, error) {
		if dl, ok := ctx.Deadline(); !ok || time.Until(dl) > simReleaseTabsWait {
			t.Errorf("the closing runs without its deadline (%v, %v)", dl, ok)
		}
		<-ctx.Done()
		return 0, ctx.Err()
	})
	r, err := simRelease(t, m, res, "a")
	if err != nil || !strings.Contains(r.Text, "\nwarning: Safari's tabs stayed open: closing them took longer than") {
		t.Fatalf("sim release = %q, %v", r.Text, err)
	}
	if mine, _, _ := res.Check(core.SimulatorDevice, "a"); mine != nil {
		t.Fatal("the reservation outlived sim release")
	}
}

// The closing leaves the release simReleaseTabsMargin of the command's
// own deadline (sim release --timeout, 30s by default).
func TestSimReleaseClosesTabsWithinItsDeadline(t *testing.T) {
	res := &core.Reservations{Dir: t.TempDir()}
	m, _ := newTabManagerWith(t, res)
	if _, err := res.Reserve(core.SimulatorDevice, "a", time.Minute); err != nil {
		t.Fatal(err)
	}
	var left time.Duration
	fakeCloseAllTabs(t, func(ctx context.Context) (int, error) {
		dl, _ := ctx.Deadline()
		left = time.Until(dl)
		return 1, nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), simReleaseTabsMargin+2*time.Second)
	defer cancel()
	if _, err := simReleaseCtx(t, ctx, m, res, "a"); err != nil || left <= 0 || left > 2*time.Second {
		t.Fatalf("sim release: %v; the closing had %s of a command with %s left", err, left, simReleaseTabsMargin+2*time.Second)
	}
}

// A lease on a tab that closed (by hand, or by an earlier sim release of
// the same owner's other session) ends without its page-side cleanup, as
// tab close treats it, instead of failing the release (live run,
// 2026-12-14: "Console.disable: connection to page closed", and the
// reservation stayed).
func TestSimReleaseEndsLeasesOnClosedTabs(t *testing.T) {
	res := &core.Reservations{Dir: t.TempDir()}
	m, f := newTabManagerWith(t, res)
	f.kind, f.device = transport.KindIWDP, core.SimulatorDevice
	s := f.add("Shop", "http://10.0.2.2:18080/")
	if _, err := res.Reserve(core.SimulatorDevice, "a", time.Hour); err != nil {
		t.Fatal(err)
	}
	mustIn(t, m, "a", "tab", "list")
	// As in the daemon, the lease starts the session's console and network
	// captures, whose release a closed page cannot answer.
	if _, err := runInCtx(t, core.WithLeaseHooks(context.Background()), m, "a", "eval", "--page", "t1", "1+1"); err != nil {
		t.Fatal(err)
	}
	fakeCloseAllTabs(t, func(context.Context) (int, error) { return 0, nil })
	f.mu.Lock()
	f.pages = nil
	f.mu.Unlock()
	// iwdp ends the connection of a page that is gone when the daemon next
	// writes to it: here the release's cleanup.
	gone := func(fakewebkit.Call) (any, *fakewebkit.Error) {
		s.CloseConnectionsWith(1001, "Page 9224/1 not found")
		return nil, nil
	}
	for _, method := range []string{"Console.disable", "Network.disable", "Runtime.disable", "Page.disable"} {
		s.Handle(method, gone)
	}
	r, err := simRelease(t, m, res, "a")
	if err != nil || r.Data.(map[string]any)["leases"] != 1 {
		t.Fatalf("sim release after the tab closed = %+v, %v", r, err)
	}
	if len(sessionPages(m, "a")) != 0 {
		t.Fatal("a's lease outlived sim release")
	}
	if mine, _, _ := res.Check(core.SimulatorDevice, "a"); mine != nil {
		t.Fatal("the reservation outlived sim release")
	}
}
