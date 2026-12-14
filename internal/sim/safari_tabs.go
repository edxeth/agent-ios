package sim

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Closing every Safari tab of the simulator through Safari's own controls:
// the tab overview's Done button, long pressed, offers "Close All N Tabs"
// ("Close Tab" for one), which Safari confirms in a sheet. A page script
// cannot close a tab that the user opened once it navigated
// (window.close(), docs/known-limits.md), but this closes all of them, so
// no tab needs to be told apart from another.
//
// Only Safari's own controls are touched: each is found by its native
// accessibility identifier or, for the menu item that has none, by its
// label in the menu that the long press opened, never in a page's content
// (the subtree of a tab's document, where a page sets labels and
// identifiers, and the overview's tab cards, which show page titles).
// Anything unexpected (an alert or sheet, a menu that was already open, a
// missing control) stops it before the next touch.

// Safari's accessibility identifiers and labels (iOS 26).
const (
	safariApp          = "Safari"
	safariWindowID     = "SafariWindow"        // prefix of the window's identifier
	tabDocumentID      = "TabDocument"         // prefix: a tab's document, page content
	webViewID          = "WebView"             // a tab's page content
	overviewItemID     = "TabOverviewItemView" // prefix: a tab card of the overview
	moreButtonID       = "MoreMenuButton"      // the toolbar's More button
	overviewButtonID   = "TabOverviewButton"   // All Tabs in the More menu
	doneButtonID       = "DoneButton"          // the tab overview's Done button
	confirmSheetID     = "ConfirmCloseAllTabsAlert"
	confirmButtonID    = "CloseAllTabsButton"
	safariLongPress    = "0.8" // seconds of the long press on Done
	safariTabsRelisted = 300 * time.Millisecond
)

// closeAllItem is the label of the item that closes every tab, in the menu
// of a long press on the overview's Done button.
var closeAllItem = regexp.MustCompile(`^Close (?:All ([0-9]+) Tabs|Tab)$`)

// ErrSafariBlocked is the error of CloseAllTabs when Safari shows an alert,
// a sheet or a menu that it did not open itself.
var ErrSafariBlocked = errors.New("an alert, a sheet or a menu is up in Safari")

// control is an element of Safari's screen with its frame in points.
type control struct {
	label, id  string
	button     bool
	sheet      string // identifier of the sheet that holds it ("" for none)
	x, y, w, h float64
}

// safariScreen is the screen as describe-ui reports it: Safari's controls
// in its window (outside page content), the elements outside the window
// (menus, popovers, confirmation sheets), and the sheets anywhere, page
// content included (a page's alert() is a sheet in its web view).
type safariScreen struct {
	app     string
	windows int
	window  []control
	overlay []control
	sheets  []string
}

func readSafariScreen(out []byte) (safariScreen, error) {
	var roots []uiNode
	if err := json.Unmarshal(out, &roots); err != nil {
		return safariScreen{}, fmt.Errorf("reading axe describe-ui: %w", err)
	}
	var sc safariScreen
	if len(roots) > 0 && roots[0].Type == "Application" {
		sc.app = scalarText(roots[0].Label)
	}
	var walk func(n uiNode, depth int, inWindow, inPage bool, sheet string)
	walk = func(n uiNode, depth int, inWindow, inPage bool, sheet string) {
		id := scalarText(n.ID)
		if strings.HasPrefix(id, safariWindowID) {
			sc.windows++
			inWindow = true
		}
		if n.Type == "Sheet" {
			sc.sheets = append(sc.sheets, id)
			sheet = id
		}
		if id == webViewID || strings.HasPrefix(id, tabDocumentID) || strings.HasPrefix(id, overviewItemID) {
			inPage = true
		}
		label := scalarText(n.Label)
		if depth > 0 && !inPage && (label != "" || id != "") {
			c := control{label: label, id: id, button: n.Type == "Button", sheet: sheet, x: n.Frame.X, y: n.Frame.Y, w: n.Frame.Width, h: n.Frame.Height}
			if inWindow {
				sc.window = append(sc.window, c)
			} else {
				sc.overlay = append(sc.overlay, c)
			}
		}
		for _, ch := range n.Children {
			walk(ch, depth+1, inWindow, inPage, sheet)
		}
	}
	for _, r := range roots {
		walk(r, 0, false, false, "")
	}
	return sc, nil
}

// find returns the first button of cs with identifier id.
func find(cs []control, id string) (control, bool) {
	for _, c := range cs {
		if c.button && c.id == id {
			return c, true
		}
	}
	return control{}, false
}

// usable fails when Safari's screen is not one window, or shows a sheet
// other than allow, or elements outside its window that allow does not
// account for (a menu or popover that was open before).
func (sc safariScreen) usable(allowOverlay bool, allowSheet string) error {
	if sc.app != safariApp {
		return fmt.Errorf("the screen shows %q, not Safari", sc.app)
	}
	if sc.windows != 1 {
		return fmt.Errorf("the screen shows %d Safari windows, not 1", sc.windows)
	}
	for _, s := range sc.sheets {
		if s != allowSheet || allowSheet == "" {
			return ErrSafariBlocked
		}
	}
	if !allowOverlay && len(sc.overlay) > 0 {
		return ErrSafariBlocked
	}
	return nil
}

// CloseAllTabs closes every Safari tab of the simulator through Safari's
// Close All Tabs (see above) and returns how many Safari closed: the N of
// its "Close All N Tabs". With no tab open but an empty one (iwdp lists
// none with a URL) it closes nothing and returns 0, also when Safari does
// not run. Its touches stop at the first unexpected screen; then, and when
// iwdp still lists a tab with a URL afterwards, it fails. It needs AXe
// (ErrNoAXe) and honors ctx's deadline.
func (s *Sim) CloseAllTabs(ctx context.Context) (int, error) {
	if s.Cfg.AXe == "" {
		return 0, ErrNoAXe
	}
	open, err := s.openTabs(ctx)
	if err != nil || open == 0 {
		return 0, err
	}
	d, err := s.Booted(ctx, "")
	if err != nil {
		return 0, err
	}
	sc, err := s.safariScreen(ctx, d.UDID)
	if err != nil {
		return 0, err
	}
	if sc.app != safariApp {
		if err := s.Mac.LaunchSafari(ctx, d.UDID); err != nil {
			return 0, err
		}
		if sc, err = s.safariScreen(ctx, d.UDID); err != nil {
			return 0, err
		}
	}
	if err := sc.usable(false, ""); err != nil {
		return 0, err
	}
	done, ok := find(sc.window, doneButtonID)
	if !ok {
		more, ok := find(sc.window, moreButtonID)
		if !ok {
			return 0, errors.New("the screen shows neither Safari's tab overview nor its More button")
		}
		if err := s.safariTap(ctx, d.UDID, more); err != nil {
			return 0, err
		}
		all, err := s.safariNext(ctx, d.UDID, "All Tabs in Safari's More menu", true, "", func(sc safariScreen) (control, bool) {
			return find(sc.overlay, overviewButtonID)
		})
		if err != nil {
			return 0, err
		}
		if err := s.safariTap(ctx, d.UDID, all); err != nil {
			return 0, err
		}
		if done, err = s.safariNext(ctx, d.UDID, "the Done button of Safari's tab overview", true, "", func(sc safariScreen) (control, bool) {
			return find(sc.window, doneButtonID)
		}); err != nil {
			return 0, err
		}
	}
	x, y := center(done)
	if _, err := s.Mac.AXe(ctx, d.UDID, "touch", []string{"-x", x, "-y", y, "--down", "--up", "--delay", safariLongPress}); err != nil {
		return 0, err
	}
	n := 0
	item, err := s.safariNext(ctx, d.UDID, "Close All Tabs in the menu of Safari's Done button", true, "", func(sc safariScreen) (control, bool) {
		var found []control
		for _, c := range sc.overlay {
			if c.button && c.id == "" && closeAllItem.MatchString(c.label) {
				found = append(found, c)
			}
		}
		if len(found) != 1 {
			return control{}, false
		}
		n = 1
		if m := closeAllItem.FindStringSubmatch(found[0].label); m[1] != "" {
			n, _ = strconv.Atoi(m[1])
		}
		return found[0], true
	})
	if err != nil {
		return 0, err
	}
	if err := s.safariTap(ctx, d.UDID, item); err != nil {
		return 0, err
	}
	confirm, err := s.safariNext(ctx, d.UDID, "the confirmation of Close All Tabs", true, confirmSheetID, func(sc safariScreen) (control, bool) {
		c, ok := find(sc.overlay, confirmButtonID)
		return c, ok && c.sheet == confirmSheetID
	})
	if err != nil {
		return 0, err
	}
	if err := s.safariTap(ctx, d.UDID, confirm); err != nil {
		return 0, err
	}
	for {
		left, err := s.openTabs(ctx)
		if err != nil {
			return 0, err
		}
		if left == 0 {
			return n, nil
		}
		select {
		case <-ctx.Done():
			return 0, fmt.Errorf("ios_webkit_debug_proxy still lists %d Safari tab(s) after Close All Tabs: %w", left, ctx.Err())
		case <-time.After(safariTabsRelisted):
		}
	}
}

// openTabs counts the simulator's tabs that iwdp lists with a URL.
func (s *Sim) openTabs(ctx context.Context) (int, error) {
	pages, err := s.IWDP.SimulatorPages(ctx)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, p := range pages {
		if !emptyURL(p.URL) {
			n++
		}
	}
	return n, nil
}

func (s *Sim) safariScreen(ctx context.Context, udid string) (safariScreen, error) {
	// The keys that readSafariScreen reads, and faster (AXe 2.1).
	out, err := s.Mac.AXe(ctx, udid, "describe-ui", []string{"--minimal-keys"})
	if err != nil {
		return safariScreen{}, err
	}
	return readSafariScreen(out)
}

// safariNext reads the screen after a touch until want finds its control,
// twice at most (a describe-ui takes about a second, longer than Safari's
// animations): a screen that is not usable, or a second miss, fails.
func (s *Sim) safariNext(ctx context.Context, udid, what string, overlay bool, sheet string, want func(safariScreen) (control, bool)) (control, error) {
	for range 2 {
		sc, err := s.safariScreen(ctx, udid)
		if err != nil {
			return control{}, err
		}
		if err := sc.usable(overlay, sheet); err != nil {
			return control{}, err
		}
		if c, ok := want(sc); ok {
			return c, nil
		}
	}
	return control{}, fmt.Errorf("the screen shows no %s", what)
}

func (s *Sim) safariTap(ctx context.Context, udid string, c control) error {
	x, y := center(c)
	_, err := s.Mac.AXe(ctx, udid, "tap", []string{"-x", x, "-y", y})
	return err
}

func center(c control) (string, string) {
	f := func(v float64) string { return strconv.FormatFloat(v, 'f', 1, 64) }
	return f(c.x + c.w/2), f(c.y + c.h/2)
}
