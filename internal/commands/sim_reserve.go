package commands

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/edxeth/agent-ios/internal/core"
	"github.com/edxeth/agent-ios/internal/logsafe"
	"github.com/edxeth/agent-ios/internal/sim"
)

// Taking turns on the simulator. Several agents share one simulator, and
// Safari answers only for its visible tab, so they use it one at a time:
// sim reserve takes the simulator's reservation for an owner (waiting
// while another owner holds it), sim release closes the session and gives
// it back (in the daemon, which holds the page leases). While an owner
// holds it, other owners' page commands on the simulator are refused, its
// tabs are hidden from them, and their sim commands that act on the screen
// or the simulator are refused. Without any reservation the simulator is
// free for all, as before.

// SimReservations returns the reservations store; the daemon package sets
// it to the daemon's reservations directory.
var SimReservations = func() (*core.Reservations, error) {
	return nil, errors.New("sim: no reservations store in this build")
}

// simReservePoll is the interval between attempts of a waiting sim reserve.
var simReservePoll = 2 * time.Second

// minSimTTL is the shortest --ttl of sim reserve. Two renewals keep a turn
// that is in use: the daemon's sweep renews it every 5 s
// (core.DefaultSweepEvery) while the owner holds a page lease, and a
// running sim command every simHoldEvery (1 s). Each renews only a live
// reservation, so a TTL near those intervals ends the turn between two of
// them whenever a sweep runs late, as on a loaded host (a page release in
// the sweep can take 5 s). 30 s outlasts six sweep intervals.
const minSimTTL = 30 * time.Second

// simHoldEvery is the interval at which a running sim command renews its
// owner's reservation, or checks that nobody took the free simulator.
var simHoldEvery = time.Second

// simHintOut takes the waiting line of sim reserve --json (stdout holds
// only the JSON result).
var simHintOut io.Writer = os.Stderr

func init() {
	owner := Flag{Name: "owner", Type: FlagString, Help: "reservation owner; default --reservation (AGENT_IOS_DEVICE_RESERVATION), else the session"}
	Register(&Command{
		Name: "sim reserve", Local: true, Timeout: 11 * time.Minute,
		Summary: "Reserve the simulator for an owner, waiting up to --wait while another owner holds it; renews the owner's own reservation. " +
			"While an owner holds it, other owners' page commands on the simulator fail (exit 6), its tabs are hidden from them, and their sim commands that act on it fail. " +
			"Exit 3 when the wait ends first: the simulator is still another owner's; run the same command again (do not use the simulator meanwhile). " +
			"The reservation ends with sim release, or --ttl (2m) after the owner's last use (sim commands renew it, and an open page lease keeps renewing it). The owner must be your own name: the default session and qa-login, the name of the guides' examples, are refused.",
		Flags: []Flag{
			owner,
			{Name: "ttl", Type: FlagDuration, Default: "2m", Help: "lifetime after the owner's last use, at least 30s (a running sim command renews it, and an open page lease keeps renewing it)"},
			{Name: "wait", Type: FlagDuration, Default: "50s", Help: "how long to wait for another owner's reservation to end, at most 10m (keep it under your tool's timeout)"},
		},
		Check: func(in Input) error {
			if w, _ := in.Flags["wait"].(time.Duration); w < 0 || w > 10*time.Minute {
				return usagef("sim reserve: --wait %s must be between 0 and 10m", w)
			}
			if ttl, _ := in.Flags["ttl"].(time.Duration); ttl < minSimTTL {
				return usagef("sim reserve: --ttl %s is shorter than %s: the reservation would end between two of the renewals that keep a turn in use", ttl, minSimTTL)
			}
			return nil
		},
		Run: runSimReserve,
	})
	Register(&Command{
		Name: "sim release", Timeout: 30 * time.Second,
		Summary: "End your turn on the simulator: close this session (release its page leases, as close does), close every Safari tab of the simulator through Safari's own Close All Tabs (AXe; in a turn that the owner still holds), and release the owner's reservation of the simulator. " +
			"When the tabs cannot be closed (no axe in the configuration, an alert in front, " + simReleaseTabsWait.String() + " passed), it says so in one line and releases anyway. Releasing no reservation is not an error; another owner's is refused.",
		Flags: []Flag{owner},
		Run: func(ctx context.Context, env Env, in Input) (Result, error) {
			rs, err := reservationsOf(env)
			if err != nil {
				return Result{}, err
			}
			m, err := managerOf(env)
			if err != nil {
				return Result{}, err
			}
			o := reservationOwner(in)
			mine, other, err := rs.Check(core.SimulatorDevice, o)
			if err != nil {
				return Result{}, err
			}
			if mine == nil && other != nil {
				return Result{}, &core.CodedError{Code: ExitReservation, Err: fmt.Errorf("%w: the simulator is reserved by %q, not %q", core.ErrReserved, other.Owner, o)}
			}
			revokeCDP(env, in.Global.Session)
			n, err := releaseSession(ctx, m, in.Global.Session)
			if err != nil {
				return Result{}, fmt.Errorf("closing session %q: %w", in.Global.Session, err)
			}
			// The tabs close while the turn is still the owner's: no other
			// owner acts on the simulator until the release below.
			tabs, closed := "", 0
			if mine != nil {
				tabs, closed = closeSafariTabs(ctx, env, rs, o, mine)
			}
			if err := rs.Release(core.SimulatorDevice, o); err != nil {
				return Result{}, err
			}
			text := fmt.Sprintf("Simulator reservation of %q released; session %q closed (%d page lease(s) released).", o, in.Global.Session, n)
			if tabs != "" {
				text += "\n" + tabs
			}
			return Result{
				Text: text,
				Data: map[string]any{"released": true, "leases": n, "safariTabsClosed": closed},
			}, nil
		},
	})
}

// simReleaseTabsWait bounds sim release's closing of Safari's tabs: up to
// eleven AXe calls, each 1 to 2 s on the Mac (AXe's own start and the
// simulator's accessibility tree; live run, 2026-12-14: 19 s from a page,
// 10 s from the tab overview). The closing also leaves the release
// simReleaseTabsMargin of the command's deadline.
var simReleaseTabsWait = 25 * time.Second

const simReleaseTabsMargin = 3 * time.Second

// simCloseAllTabs closes every Safari tab of the simulator
// (sim.Sim.CloseAllTabs) and returns how many Safari closed.
var simCloseAllTabs = func(ctx context.Context, env Env) (int, error) {
	s, err := newSim(env)
	if err != nil {
		return 0, err
	}
	return s.CloseAllTabs(ctx)
}

// closeSafariTabs closes the simulator's Safari tabs for sim release in
// owner's turn, within simReleaseTabsWait. It never fails: it returns the
// line that says what it did ("" when there was no tab to close) and the
// number of closed tabs.
func closeSafariTabs(ctx context.Context, env Env, rs *core.Reservations, owner string, turn *core.Reservation) (string, int) {
	const left = "warning: Safari's tabs stayed open: "
	// Renewed, the turn (TTL 30s at least) outlasts the closing.
	if err := simTurnHeld(rs, owner, turn); err != nil {
		return left + err.Error(), 0
	}
	wait := simReleaseTabsWait
	if dl, ok := ctx.Deadline(); ok {
		wait = min(wait, time.Until(dl)-simReleaseTabsMargin)
	}
	if wait <= 0 {
		return left + "the command's deadline left no time to close them", 0
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	n, err := simCloseAllTabs(ctx, env)
	switch {
	case errors.Is(err, sim.ErrNoAXe), errors.Is(err, sim.ErrNoConfig):
		return "note: Safari's tabs were not closed: " + err.Error(), 0
	case err != nil && ctx.Err() != nil:
		took := wait
		if took >= time.Second {
			took = took.Round(time.Second)
		}
		return left + "closing them took longer than " + took.String() + ": " + err.Error(), 0
	case err != nil:
		return left + err.Error(), 0
	case n == 0:
		return "", 0
	}
	return fmt.Sprintf("closed %d Safari tab(s)", n), n
}

// releaseSession releases every lease of session with its cleanup, as
// core.Manager.ReleaseSession does, except that a lease whose page is gone
// (closedPageGone: its tab closed, by hand or through sim release's Close
// All Tabs) ends without its page-side cleanup, as tab close treats it: a
// daemon log line, not an error.
func releaseSession(ctx context.Context, m *core.Manager, session string) (int, error) {
	n := 0
	var firstErr error
	for _, p := range m.Status() {
		if p.Session != session {
			continue
		}
		n++
		err := m.Release(ctx, session, p.Key)
		if err != nil && (closedPageGone(err) || errors.Is(err, core.ErrNoPage)) {
			m.Logf("releasing session %s: its lease on a closed page ended without its page-side cleanup: %v", logsafe.ID(session), logsafe.Error(err))
			err = nil
		}
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return n, firstErr
}

// simReservation is the data of sim reserve.
type simReservation struct {
	Reserved bool      `json:"reserved"`
	Owner    string    `json:"owner"`
	Expires  time.Time `json:"expires"`
	Waited   string    `json:"waited"`
}

func runSimReserve(ctx context.Context, env Env, in Input) (Result, error) {
	rs, err := SimReservations()
	if err != nil {
		return Result{}, err
	}
	o := reservationOwner(in)
	if o == "" || o == "default" || o == "qa-login" {
		// Every agent that sets no session is "default": two of them would
		// share one turn, and one that forgets its release holds the
		// simulator for the others (live run, 2026-11-24). qa-login is the
		// session of the guides' examples, which agents copy unchanged.
		return Result{}, usagef("sim reserve: set AGENT_IOS_SESSION (or --owner) to a name of your own; the default session is every agent's, and qa-login is the name of the guides' examples")
	}
	ttl := in.Flags["ttl"].(time.Duration)
	wait := in.Flags["wait"].(time.Duration)
	start := time.Now()
	deadline := start.Add(wait)
	said := false
	for {
		r, err := rs.Reserve(core.SimulatorDevice, o, ttl)
		if err == nil {
			waited := time.Since(start).Round(time.Second)
			return Result{
				Text: fmt.Sprintf("Simulator reserved by %q until %s (waited %s). Release it with agent-ios sim release when your run ends.", o, r.Expires.Format(time.RFC3339), waited),
				Data: simReservation{Reserved: true, Owner: o, Expires: r.Expires, Waited: waited.String()},
			}, nil
		}
		if !errors.Is(err, core.ErrReserved) {
			return Result{}, err
		}
		if !said && env != nil {
			// At once: an agent whose tool call ends before the wait still
			// reads why (live run, 2026-11-24: a 10 s tool timeout cut the
			// command, and the agent stopped). The line names no owner, so
			// it is safe in private mode. It goes on stdout, except with
			// --json, whose stdout is the JSON result alone: then on
			// stderr, and in private mode, whose stderr is the one status
			// line, nowhere (that line of exit 3 says to run it again).
			line := fmt.Sprintf("waiting: the simulator is in another agent's turn; this waits up to %s. If it is cut off (a tool timeout), run 'agent-ios sim reserve' again: waiting is normal", wait)
			switch {
			case !in.Global.JSON:
				env.Emit(line)
			case !in.Global.Private:
				_, _ = fmt.Fprintln(simHintOut, line)
			}
			said = true
		}
		if !time.Now().Before(deadline) {
			_, other, _ := rs.Check(core.SimulatorDevice, o)
			holder := "another owner"
			if other != nil {
				holder = fmt.Sprintf("%q (last used %s ago; it ends by %s at the latest)", other.Owner, time.Since(other.Expires.Add(-other.TTL)).Round(time.Second), other.Expires.Format(time.RFC3339))
			}
			return Result{}, &core.CodedError{Code: ExitWaitTimeout, Err: fmt.Errorf(
				"the simulator is still reserved by %s after waiting %s: another agent is using it. Run 'agent-ios sim reserve' again to keep waiting, and do not use the simulator or its pages meanwhile",
				holder, time.Since(start).Round(time.Second))}
		}
		select {
		case <-ctx.Done():
			return Result{}, ctx.Err()
		case <-time.After(min(simReservePoll, time.Until(deadline)+time.Millisecond)):
		}
	}
}

// simGate admits a sim command that acts on the simulator, for its whole
// run: it fails (exit 6) while another owner reserves the simulator, and
// otherwise returns the context that the command runs under and the
// function that ends its turn, which the command defers on its error
// (end(&err)).
//
// While the command runs, every simHoldEvery, it renews the owner's
// reservation (a sim up can run 15 minutes, longer than the reservation's
// TTL), or, admitted on a free simulator, checks that it is still free.
// When the reservation ended (released, expired) or another owner reserved
// the simulator, the context ends and the command stops acting; end then
// makes its error the exit 6 that says so, also when the command itself
// returned nil. A command that returned nil before the goroutine saw the
// end checks its turn once more in end (final review F4): a lost turn
// there is the same exit 6, and it renews only the command's own turn
// (its ID), never a later one. A reservation that cannot be read ends the
// command too.
// The command holds the turn it started in (the reservation's ID): when
// its owner releases the simulator and reserves it again, that is a new
// turn, and the command stops.
func simGate(ctx context.Context, in Input) (context.Context, func(*error), error) {
	rs, err := SimReservations()
	if err != nil {
		return nil, nil, err
	}
	o := reservationOwner(in)
	mine, other, err := rs.Check(core.SimulatorDevice, o)
	if err != nil {
		return nil, nil, &core.CodedError{Code: ExitReservation, Err: err}
	}
	if mine == nil && other != nil {
		return nil, nil, &core.CodedError{Code: ExitReservation, Err: fmt.Errorf(
			"%w: the simulator is reserved by %q until %s at the latest: another agent is using it. Run 'agent-ios sim reserve' (it waits), then this command",
			core.ErrReserved, other.Owner, other.Expires.Format(time.RFC3339))}
	}
	var turn *core.Reservation // nil: admitted on a free simulator
	if mine != nil {
		turn = mine
		if err := simTurnHeld(rs, o, turn); err != nil {
			return nil, nil, err
		}
	}
	ctx, cancel := context.WithCancelCause(ctx)
	stopped, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(simHoldEvery)
		defer t.Stop()
		for {
			select {
			case <-stopped:
				return
			case <-ctx.Done():
				return
			case <-t.C:
			}
			if err := simTurnHeld(rs, o, turn); err != nil {
				cancel(err)
				return
			}
		}
	}()
	end := func(err *error) {
		close(stopped)
		<-done
		// A lost turn decides the result: the command may have returned
		// nil because its context ended.
		if lost := context.Cause(ctx); lost != nil && errors.Is(lost, errSimTurnLost) {
			*err = lost
		} else if *err == nil {
			*err = simTurnHeld(rs, o, turn)
		}
		cancel(nil)
	}
	return ctx, end, nil
}

// errSimTurnLost is in the error of a sim command that stopped because its
// turn on the simulator ended while it ran (simGate).
var errSimTurnLost = errors.New("the simulator's turn ended while the command ran")

// simTurnHeld renews owner's reservation of the simulator in turn (the one
// with turn's ID) or, when turn is nil, checks that the simulator is still
// free; its error says why the command must stop.
func simTurnHeld(rs *core.Reservations, owner string, turn *core.Reservation) error {
	if turn != nil {
		ok, err := rs.RenewTurn(owner, core.SimulatorDevice, turn.ID)
		switch {
		case err != nil:
			return &core.CodedError{Code: ExitReservation, Err: fmt.Errorf("%w: renewing the reservation: %w", errSimTurnLost, err)}
		case !ok:
			return &core.CodedError{Code: ExitReservation, Err: fmt.Errorf("%w: the reservation of %q that the command started in was released or expired, so the command stopped; run 'agent-ios sim reserve' (it waits), then this command", errSimTurnLost, owner)}
		}
		return nil
	}
	_, other, err := rs.Check(core.SimulatorDevice, owner)
	switch {
	case err != nil:
		return &core.CodedError{Code: ExitReservation, Err: fmt.Errorf("%w: reading the reservation: %w", errSimTurnLost, err)}
	case other != nil:
		return &core.CodedError{Code: ExitReservation, Err: fmt.Errorf("%w: %w: %q reserved the simulator, so the command stopped; run 'agent-ios sim reserve' (it waits), then this command", errSimTurnLost, core.ErrReserved, other.Owner)}
	}
	return nil
}
