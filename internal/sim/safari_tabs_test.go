package sim

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Tests of CloseAllTabs (sim release's closing of Safari's tabs) against
// a fake Safari that shows the screens that axe describe-ui reported on
// the iOS 26.5 simulator (testdata/safari, tab UUIDs zeroed) and moves
// between them only on a touch inside the control that moved the real
// Safari: the frames below come from those screens.

// safariMove is a touch (axe tap or touch) inside a frame that takes the
// fake Safari from one screen to the next.
type safariMove struct {
	sub        string
	x, y, w, h float64
	next       string
}

// safariMoves are the real Safari's moves on the way to Close All Tabs.
func safariMoves() map[string]safariMove {
	return map[string]safariMove{
		"browse":     {"tap", 320, 792, 48, 48, "more-menu"},    // More (MoreMenuButton)
		"more-menu":  {"tap", 243, 763, 117, 77, "overview"},    // All Tabs (TabOverviewButton)
		"overview":   {"touch", 316, 788, 48, 48, "close-menu"}, // a long press on Done (DoneButton)
		"close-menu": {"tap", 122.67, 788, 250, 42, "confirm"},  // Close All 3 Tabs
		"confirm":    {"tap", 168, 766, 208, 48, "closed"},      // Close All 3 Tabs (CloseAllTabsButton)
		"home":       {"launch", 0, 0, 0, 0, "browse"},          // xcrun simctl launch
	}
}

// fakeSafari is the simulator's Safari as axe sees it.
type fakeSafari struct {
	t       *testing.T
	screen  string                // the shown screen: a file of testdata/safari, or "home"
	screens map[string][]byte     // replaced screens
	moves   map[string]safariMove // by screen
	iw      *fakeIWDP
	fm      *fakeMac
	touches []string // the taps and touches, as "tap x y"
}

func (s *fakeSafari) load(name string) []byte {
	if b, ok := s.screens[name]; ok {
		return b
	}
	if name == "home" {
		return []byte(`[{"type":"Application","AXLabel":"Home screen","frame":{"x":0,"y":0,"width":402,"height":874},"children":[]}]`)
	}
	b, err := os.ReadFile("testdata/safari/" + name + ".json")
	if err != nil {
		s.t.Fatalf("fake Safari: %v", err)
	}
	return b
}

// axe answers an axe call: describe-ui shows the screen, a tap or touch
// inside the screen's move frame moves on, and any other touch does
// nothing (it is recorded).
func (s *fakeSafari) axe(_ context.Context, script string) ([]byte, error) {
	var w []string
	for _, f := range strings.Fields(script) {
		w = append(w, strings.Trim(f, "'"))
	}
	sub := w[2]
	if sub == "describe-ui" {
		// xcrun simctl launch brings Safari to the front (fakeMac.run
		// holds its lock while it calls this).
		if s.screen == "home" && slices.ContainsFunc(s.fm.calls, func(c string) bool { return strings.HasPrefix(c, "xcrun simctl launch") }) {
			s.screen = s.moves["home"].next
		}
		return s.load(s.screen), nil
	}
	x, _ := strconv.ParseFloat(w[slices.Index(w, "-x")+1], 64)
	y, _ := strconv.ParseFloat(w[slices.Index(w, "-y")+1], 64)
	s.touches = append(s.touches, fmt.Sprintf("%s %g %g", sub, x, y))
	if sub == "touch" && !slices.Contains(w, "--delay") {
		return nil, fmt.Errorf("fake Safari: a touch without --delay is no long press: %q", script)
	}
	if m, ok := s.moves[s.screen]; ok && m.sub == sub && x >= m.x && x <= m.x+m.w && y >= m.y && y <= m.y+m.h {
		s.screen = m.next
		if m.next == "closed" {
			s.iw.pages = []Page{{ID: "p9", URL: "about:blank"}}
		}
	}
	return []byte("✓ Tap completed successfully\n"), nil
}

// safariSim is a Sim whose simulator shows screen, with three tabs open.
func safariSim(t *testing.T, screen string) (*Sim, *fakeMac, *fakeSafari) {
	t.Helper()
	fm := readyMac()
	iw := &fakeIWDP{st: IWDPState{Running: true, Own: true, Listed: true}, pages: []Page{
		{ID: "p1", URL: "https://excalidraw.com/"}, {ID: "p2", URL: "https://example.com/"}, {ID: "p3", URL: "https://example.org/"},
	}}
	sf := &fakeSafari{t: t, screen: screen, moves: safariMoves(), iw: iw, fm: fm}
	fm.axeRun = sf.axe
	s, _ := newTestSim(t, fm, iw, Config{SSH: "mac", Device: udidA, AXe: "/opt/axe dir/axe"})
	return s, fm, sf
}

func testCtx(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// From the page or from the tab overview, CloseAllTabs reaches Safari's
// Close All N Tabs, confirms it, and returns N once iwdp lists no tab with
// a URL; Safari's new empty tab stays.
func TestCloseAllTabsThroughSafarisOwnControls(t *testing.T) {
	for _, tc := range []struct {
		start   string
		touches []string
	}{
		{"browse", []string{"tap 344 816", "tap 301.5 801.5", "touch 340 812", "tap 247.7 809", "tap 272 790.3"}},
		{"overview", []string{"touch 340 812", "tap 247.7 809", "tap 272 790.3"}},
		{"home", []string{"tap 344 816", "tap 301.5 801.5", "touch 340 812", "tap 247.7 809", "tap 272 790.3"}},
	} {
		s, fm, sf := safariSim(t, tc.start)
		fm.opened = nil
		n, err := s.CloseAllTabs(testCtx(t))
		if err != nil || n != 3 || sf.screen != "closed" || !slices.Equal(sf.touches, tc.touches) {
			t.Fatalf("from %s: CloseAllTabs = %d, %v; screen %s, touches %q, want %q", tc.start, n, err, sf.screen, sf.touches, tc.touches)
		}
		if launched := fm.count("xcrun simctl launch") > 0; launched != (tc.start == "home") {
			t.Fatalf("from %s: Safari launched: %v", tc.start, launched)
		}
	}
}

// With one tab, Safari's item is "Close Tab" and its confirmation too.
func TestCloseAllTabsClosesASingleTab(t *testing.T) {
	s, _, sf := safariSim(t, "overview")
	sf.moves["overview"] = safariMove{"touch", 316, 788, 48, 48, "close-menu-one"}
	sf.moves["close-menu-one"] = safariMove{"tap", 122.67, 788, 250, 42, "confirm-one"}
	sf.moves["confirm-one"] = safariMove{"tap", 168, 766, 208, 48, "closed"}
	if n, err := s.CloseAllTabs(testCtx(t)); err != nil || n != 1 || sf.screen != "closed" {
		t.Fatalf("CloseAllTabs = %d, %v; screen %s, touches %q", n, err, sf.screen, sf.touches)
	}
}

// Without axe, and with no tab that has a URL (Safari's empty tab, or no
// Safari), nothing touches the simulator.
func TestCloseAllTabsWithoutAXeOrTabs(t *testing.T) {
	s, fm, _ := safariSim(t, "browse")
	s.Cfg.AXe = ""
	if n, err := s.CloseAllTabs(testCtx(t)); !errors.Is(err, ErrNoAXe) || n != 0 || len(fm.axe) != 0 {
		t.Fatalf("no axe: %d, %v, axe calls %q", n, err, fm.axe)
	}
	s, fm, sf := safariSim(t, "browse")
	sf.iw.pages = []Page{{ID: "p1", URL: "about:blank"}}
	if n, err := s.CloseAllTabs(testCtx(t)); err != nil || n != 0 || len(fm.axe) != 0 {
		t.Fatalf("no tab with a URL: %d, %v, axe calls %q", n, err, fm.axe)
	}
}

// An alert (a page's alert() is a sheet in its web view) or a menu that
// was open before stops CloseAllTabs before its first touch.
func TestCloseAllTabsStopsAtAnAlertOrMenu(t *testing.T) {
	for _, start := range []string{"alert", "more-menu", "close-menu", "confirm"} {
		s, _, sf := safariSim(t, start)
		if n, err := s.CloseAllTabs(testCtx(t)); !errors.Is(err, ErrSafariBlocked) || n != 0 || len(sf.touches) != 0 {
			t.Fatalf("from %s: CloseAllTabs = %d, %v; touches %q", start, n, err, sf.touches)
		}
	}
}

// A control that does not appear stops CloseAllTabs after the touch that
// should have shown it: no further touch.
func TestCloseAllTabsStopsWhenAControlIsMissing(t *testing.T) {
	s, _, sf := safariSim(t, "browse")
	delete(sf.moves, "browse") // More opens no menu
	_, err := s.CloseAllTabs(testCtx(t))
	if err == nil || !strings.Contains(err.Error(), "All Tabs") || !slices.Equal(sf.touches, []string{"tap 344 816"}) {
		t.Fatalf("CloseAllTabs = %v; touches %q", err, sf.touches)
	}
	s, _, sf = safariSim(t, "overview")
	delete(sf.moves, "close-menu") // Close All N Tabs asks for no confirmation
	_, err = s.CloseAllTabs(testCtx(t))
	if err == nil || !strings.Contains(err.Error(), "confirmation") || len(sf.touches) != 2 {
		t.Fatalf("CloseAllTabs = %v; touches %q", err, sf.touches)
	}
}

// A page sets the labels and identifiers of its content: a control there
// (here Safari's own More button moved into the web view, and a button
// labeled "Close All 9 Tabs") is never touched.
func TestCloseAllTabsTouchesNoPageContent(t *testing.T) {
	s, _, sf := safariSim(t, "browse")
	var roots []any
	if err := json.Unmarshal(sf.load("browse"), &roots); err != nil {
		t.Fatal(err)
	}
	var more, web map[string]any
	var walk func(n map[string]any)
	walk = func(n map[string]any) {
		kids, _ := n["children"].([]any)
		for i, k := range kids {
			k := k.(map[string]any)
			if k["AXUniqueId"] == moreButtonID {
				more = k
				n["children"] = append(kids[:i:i], kids[i+1:]...)
				return
			}
			walk(k)
		}
		if n["AXUniqueId"] == webViewID {
			web = n
		}
	}
	walk(roots[0].(map[string]any))
	if more == nil || web == nil {
		t.Fatal("the browse screen has no More button or no web view")
	}
	fake := map[string]any{"type": "Button", "AXLabel": "Close All 9 Tabs", "frame": map[string]any{"x": 0, "y": 0, "width": 100, "height": 40}}
	web["children"] = append(web["children"].([]any), more, fake)
	b, err := json.Marshal(roots)
	if err != nil {
		t.Fatal(err)
	}
	sf.screens = map[string][]byte{"browse": b}
	if _, err := s.CloseAllTabs(testCtx(t)); err == nil || len(sf.touches) != 0 {
		t.Fatalf("CloseAllTabs = %v; touches %q", err, sf.touches)
	}
}

// CloseAllTabs ends at its context's deadline: an axe call that does not
// answer is cut off there, and nothing is touched after it.
func TestCloseAllTabsEndsAtItsDeadline(t *testing.T) {
	s, fm, sf := safariSim(t, "browse")
	fm.axeRun = func(ctx context.Context, script string) ([]byte, error) {
		if strings.Contains(script, "describe-ui") && len(sf.touches) == 1 {
			<-ctx.Done() // the screen after More never comes
			return nil, ctx.Err()
		}
		return sf.axe(ctx, script)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := s.CloseAllTabs(ctx)
	if !errors.Is(err, context.DeadlineExceeded) || len(sf.touches) != 1 {
		t.Fatalf("CloseAllTabs = %v; touches %q", err, sf.touches)
	}
}

// A tab that iwdp still lists after the confirmation fails CloseAllTabs
// at its deadline.
func TestCloseAllTabsChecksTheListing(t *testing.T) {
	s, _, sf := safariSim(t, "overview")
	sf.moves["confirm"] = safariMove{"tap", 168, 766, 208, 48, "browse"} // the tabs stay listed
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if n, err := s.CloseAllTabs(ctx); err == nil || !strings.Contains(err.Error(), "still lists 3") || n != 0 {
		t.Fatalf("CloseAllTabs = %d, %v", n, err)
	}
}
