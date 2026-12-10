//go:build windows

// SessionLights is an always-on-top strip showing the state of every live
// Claude Code session: one box per session, coloured by what it is doing.
//
// `sessionlights hook` is the other half: Claude Code runs it on session
// events and it writes the light files the strip reads (see hook.go).
//
// It reads one JSON "light" file per session (see README) and redraws only
// when one changes. Given -vd (MScholtes VirtualDesktop.exe) it runs as one
// strip pinned to every desktop, badging the desktop in front and restoring
// the position saved for it on each switch. Without -vd one instance runs per
// virtual desktop. Either way a second launch that would duplicate a strip
// exits straight away.
//
// Drag the grip on the left to move it. Click a session to jump to its
// terminal; drag a session sideways to reorder it within its desktop.
// Right-click to close.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"image"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gioui.org/app"
	"gioui.org/io/system"
	"gioui.org/op"
	"gioui.org/unit"
	"github.com/fsnotify/fsnotify"
)

// slowTick catches what no file change announces: a session process dying,
// a terminal being moved to another desktop.
const slowTick = 5 * time.Second

// A strip let go within snapPx of the top of its monitor snaps flush to it.
// followTick is how often the position is checked for a finished drag.
const (
	snapPx     = 24
	followTick = 250 * time.Millisecond
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "hook" {
		runHookMain(winProbe{})
		return
	}
	// Default: where `sessionlights hook` writes. Any producer works.
	dir := flag.String("dir", lightsDir(), "light files directory")
	logFile := flag.String("log", "", "write a debug log (frame count, events) to this file")
	vd := flag.String("vd", "", "MScholtes VirtualDesktop.exe for this Windows build: pin one strip to every desktop")
	once := flag.Duration("once", 0, "print one stats sample taken over this interval and exit")
	flag.Parse()

	if *once > 0 { // same line as the Linux bar's -once
		smp := newSampler()
		smp.Sample(time.Now())
		time.Sleep(*once)
		st := smp.Sample(time.Now())
		fmt.Printf("cpu=%.1f gpu=%.1f mem_used=%d mem_total=%d rx_bps=%.0f tx_bps=%.0f\n",
			st.CPU, st.GPU, st.MemUsed, st.MemTotal, st.RxBps, st.TxBps)
		return
	}

	log.SetOutput(os.Stderr)
	if *logFile != "" {
		if f, err := os.Create(*logFile); err == nil {
			log.SetOutput(f)
		}
	}

	desks := newDesktops()
	pinned := *vd != ""
	if pinned {
		if _, err := os.Stat(*vd); err != nil {
			log.Printf("-vd %s: %v; running one strip per desktop", *vd, err)
			pinned = false
		}
	}
	if stripAlreadyHere(desks, pinned) {
		log.Print("a strip already shows; exiting")
		return
	}

	// Saved positions sit beside the lights directory, never inside it, so
	// they are not mistaken for light files.
	s := &strip{dir: *dir, stateDir: filepath.Dir(*dir), desks: desks, proc: winProc{}}
	if pinned {
		s.vd = vdExe(*vd)
	}
	go func() {
		w := new(app.Window)
		// Not app.TopMost: see setTopmost.
		w.Option(app.Title(stripTitle), app.Decorated(false), app.Size(unit.Dp(160), unit.Dp(32)))
		s.w = w
		if err := s.run(); err != nil {
			log.Fatal(err)
		}
		os.Exit(0)
	}()
	app.Main()
}

type strip struct {
	dir, stateDir string
	desks         *vdm
	proc          Proc
	w             *app.Window
	vd            vdExe // set: pinned to every desktop

	view    atomic.Pointer[View]
	frames  atomic.Int64
	stats   atomic.Pointer[Stats]
	gpuOK   atomic.Bool // the GPU has been read at least once
	tip     tooltip     // hover text; touched on the window thread only
	tipMu   sync.Mutex
	tipFor  string // the box the hover text is for, "" when hidden
	tipText string
	// wantSize is the latest window size the layout asked for, in px.
	wantSize atomic.Pointer[image.Point]

	mu      sync.Mutex
	hwnd    uintptr
	deskID  string
	posFile string
	lastPos [2]int
}

func (s *strip) run() error {
	s.view.Store(&View{})
	ui := newUI(s)
	var ops op.Ops
	started := false
	for {
		switch e := s.w.Event().(type) {
		case app.DestroyEvent:
			return e.Err
		case app.Win32ViewEvent:
			if e.Valid() && !started {
				started = true
				go s.attach(e.HWND)
			}
		case app.FrameEvent:
			s.frames.Add(1)
			gtx := app.NewContext(&ops, e)
			ui.layout(gtx)
			e.Frame(gtx.Ops)
		}
	}
}

// attach does the once-per-window setup that needs the native handle, then
// starts watching for changes.
func (s *strip) attach(hwnd uintptr) {
	s.mu.Lock()
	s.hwnd = hwnd
	s.mu.Unlock()

	id := s.desks.DesktopID(hwnd)
	// A tool window has no taskbar button and shows on every desktop, so
	// there is nothing left to pin (VirtualDesktop.exe cannot see it anyway).
	s.w.Run(func() { hideFromTaskbar(hwnd) })
	if s.vd != "" {
		// "Here" is the desktop in front.
		id = currentDesktop()
	}
	log.Printf("desktop=%q pinned=%v", id, s.vd != "")
	s.w.Run(func() { setTopmost(hwnd) })
	s.arrive(id)

	go s.watch()
	go s.tick()
	go s.follow()
	go s.clock()
	go s.sample()
	if s.vd != "" {
		go onDesktopSwitch(func() { s.arrive(currentDesktop()) })
	}
}

// arrive makes desktop id "here": the badge and rings follow it. A pinned
// strip arrives on every switch but keeps one position for all desktops, so
// it never moves when you switch; an unpinned one arrives once, at start, and
// takes the position saved for its own desktop.
func (s *strip) arrive(id string) {
	s.mu.Lock()
	first := s.posFile == ""
	s.deskID = id
	if first {
		key := id
		if s.vd != "" {
			key = "pinned"
		} else if key == "" {
			key = "default"
		}
		s.posFile = filepath.Join(s.stateDir, "session-lights-go-"+key+".json")
	}
	hwnd := s.hwnd
	s.mu.Unlock()

	if first {
		s.w.Run(func() {
			x, y, ok := s.loadPos()
			if !ok && s.vd != "" && id != "" {
				// First pinned start: begin where this desktop's strip was.
				x, y, ok = loadPosFile(filepath.Join(s.stateDir, "session-lights-go-"+id+".json"))
			}
			if ok {
				moveWindow(hwnd, x, y)
				log.Printf("restore %d,%d", x, y)
			}
			s.lastPos[0], s.lastPos[1], _ = windowPos(hwnd)
		})
	}
	s.refresh()
}

// refresh rebuilds the view and redraws only if it changed.
func (s *strip) refresh() {
	s.mu.Lock()
	here := s.deskID
	s.mu.Unlock()
	v := BuildView(LoadLights(s.dir), s.proc, s.desks, readDesks(), here, s.loadOrder(), time.Now())
	if old := s.view.Load(); old != nil && old.Equal(v) {
		return
	}
	s.view.Store(&v)
	s.w.Invalidate()
}

func (s *strip) watch() {
	wt, err := fsnotify.NewWatcher()
	if err != nil {
		log.Printf("watcher: %v (falling back to the slow tick)", err)
		return
	}
	defer wt.Close()
	if err := wt.Add(s.dir); err != nil {
		log.Printf("watch %s: %v (falling back to the slow tick)", s.dir, err)
		return
	}
	// A hook writes a file in a few quick steps; wait for it to settle.
	var debounce <-chan time.Time
	for {
		select {
		case _, ok := <-wt.Events:
			if !ok {
				return
			}
			debounce = time.After(100 * time.Millisecond)
		case err, ok := <-wt.Errors:
			if !ok {
				return
			}
			log.Printf("watch error: %v", err)
		case <-debounce:
			debounce = nil
			s.refresh()
		}
	}
}

func (s *strip) tick() {
	last := int64(0)
	for range time.Tick(slowTick) {
		s.refresh()
		if n := s.frames.Load(); n != last {
			log.Printf("frames=%d", n)
			last = n
		}
	}
}

// follow notices the end of a drag: the position changed, then held still for
// one beat. GetWindowRect sends no message, so polling it off the window
// thread is safe; the snap itself reads and moves on that thread.
func (s *strip) follow() {
	var last [2]int
	moving := true // a restored position near the top snaps too
	for range time.Tick(followTick) {
		s.mu.Lock()
		hwnd := s.hwnd
		s.mu.Unlock()
		x, y, ok := windowPos(hwnd)
		if !ok {
			continue
		}
		if p := [2]int{x, y}; p != last {
			last, moving = p, true
			continue
		}
		if !moving {
			continue
		}
		moving = false
		// The test above runs in this goroutine's coordinates, which Windows
		// scales down when the display is over 100% (only Gio's window thread
		// is DPI-aware). The move re-reads both numbers on that thread, or the
		// snap would also slide the strip left by the scale factor.
		s.w.Run(func() {
			x, y, ok := windowPos(hwnd)
			if top, okTop := monitorTop(hwnd); ok && okTop && y != top && y-top > -snapPx && y-top < snapPx {
				moveWindow(hwnd, x, top)
			}
		})
		if x, y, ok := windowPos(hwnd); ok {
			last = [2]int{x, y}
		}
		s.savePosIfMoved()
	}
}

// clock redraws when the minute turns, so the time on the strip stays right.
// It wakes at least every slowTick rather than sleeping a whole minute, so a
// machine waking from sleep does not show a stale time for long.
func (s *strip) clock() {
	shown := time.Now().Format("15:04")
	for {
		now := time.Now()
		time.Sleep(min(now.Truncate(time.Minute).Add(time.Minute).Sub(now), slowTick))
		if t := time.Now().Format("15:04"); t != shown {
			shown = t
			s.w.Invalidate()
		}
	}
}

// statTick is how often the stats are sampled, as on the Linux bar.
const statTick = 2 * time.Second

// sample reads the stats every statTick and redraws only when what the
// strip shows changed, so an idle machine with steady numbers stays still.
func (s *strip) sample() {
	smp := newSampler()
	smp.Sample(time.Now())
	shown := ""
	for range time.Tick(statTick) {
		st := smp.Sample(time.Now())
		if st.GPU >= 0 {
			s.gpuOK.Store(true)
		}
		var key strings.Builder
		for _, seg := range statOrder(st, s.gpuOK.Load()) {
			key.WriteString(seg.key())
		}
		if k := key.String(); k != shown {
			shown = k
			s.stats.Store(&st)
			s.w.Invalidate()
		}
	}
}

// ---- actions from the UI (called off the event goroutine) --------------------

// tipKey is the box whose hover text is showing, "" for none.
func (s *strip) tipKey() string {
	s.tipMu.Lock()
	defer s.tipMu.Unlock()
	return s.tipFor
}

// tipShowing is the key and text of the hover text, "" when hidden.
func (s *strip) tipShowing() string {
	s.tipMu.Lock()
	defer s.tipMu.Unlock()
	if s.tipFor == "" {
		return ""
	}
	return s.tipFor + "\x00" + s.tipText
}

// hover shows box key's text just under the strip, left-aligned with the box
// that starts slotX pixels into the window.
func (s *strip) hover(key, text string, slotX int) {
	s.mu.Lock()
	hwnd := s.hwnd
	s.mu.Unlock()
	if hwnd == 0 || text == "" {
		return
	}
	s.tipMu.Lock()
	if s.tipFor == key && s.tipText == text {
		s.tipMu.Unlock()
		return
	}
	watching := s.tipFor != ""
	s.tipFor, s.tipText = key, text
	s.tipMu.Unlock()
	// Measured on the window thread: Gio makes that thread DPI-aware, but
	// not the process, so GetWindowRect from any other goroutine returns
	// scaled-down coordinates at anything over 100%. Shown only if it is
	// still the wanted text: a hide queued after this one may have run first.
	s.w.Run(func() {
		if s.tipShowing() != key+"\x00"+text {
			return
		}
		if l, _, _, b, ok := windowRect(hwnd); ok {
			s.tip.show(hwnd, l+slotX, b+2, text)
		}
	})
	if !watching {
		go s.watchTipLeave(hwnd)
	}
}

// unhover hides the text if it belongs to key; "" hides whatever shows.
func (s *strip) unhover(key string) {
	s.tipMu.Lock()
	if s.tipFor == "" || key != "" && s.tipFor != key {
		s.tipMu.Unlock()
		return
	}
	s.tipFor, s.tipText = "", ""
	s.tipMu.Unlock()
	s.w.Run(func() {
		if s.tipKey() == "" { // a newer hover may have queued its show first
			s.tip.hide()
		}
	})
}

// watchTipLeave hides the text once the cursor is off the strip. Gio on
// Windows sends no Leave when the pointer exits the window (it handles no
// WM_POINTERLEAVE), so without this a tip would stay up. It polls only
// while a tip shows.
func (s *strip) watchTipLeave(hwnd uintptr) {
	for range time.Tick(150 * time.Millisecond) {
		if s.tipKey() == "" {
			return
		}
		// Both read on this goroutine, so both are in the same (possibly
		// scaled) coordinates and compare correctly.
		l, t, r, b, ok := windowRect(hwnd)
		x, y, okc := cursorPos()
		if !ok || !okc || x < l || x >= r || y < t || y >= b {
			s.unhover("")
			return
		}
	}
}

func (s *strip) focus(hwnd int64) {
	// Switching first makes the jump reliable: SetForegroundWindow alone is
	// often refused, and then the desktop never changes.
	if s.vd != "" {
		if err := s.vd.switchTo(hwnd); err != nil {
			log.Printf("switch to %d: %v", hwnd, err)
		}
	}
	s.w.Run(func() { activate(hwnd) })
}

// openAttach runs `ca <id>` in a new Windows Terminal tab, for a background
// session no terminal is attached to. The wrapper registers its own window, so
// the box moves to this desktop on the next tick.
func (s *strip) openAttach(id string) {
	if !attachIDRe.MatchString(id) {
		return
	}
	ca := filepath.Join(s.stateDir, "..", "..", "TOOLS", "ClaudeAttach.cmd")
	if _, err := os.Stat(ca); err != nil {
		log.Printf("attach %s: %v", id, err)
		return
	}
	if err := exec.Command("wt.exe", "-w", "0", "nt", "cmd", "/c", ca, id).Start(); err != nil {
		log.Printf("attach %s: %v", id, err)
	}
}

func (s *strip) close() {
	s.savePosIfMoved()
	s.w.Perform(system.ActionClose)
}

// ---- session order, shared by every strip ----------------------------------

// orderFile holds the session ids in the order you dragged them. Every strip
// reads it, so a reorder shows on the other desktops within the slow tick.
func (s *strip) orderFile() string {
	return filepath.Join(s.stateDir, "session-lights-order.json")
}

func (s *strip) loadOrder() []string {
	b, err := os.ReadFile(s.orderFile())
	if err != nil {
		return nil
	}
	var keys []string
	if json.Unmarshal(b, &keys) != nil {
		return nil
	}
	return keys
}

// setOrder saves the strip's new order. Only live sessions are written, so
// ended sessions drop out of the file on the next reorder.
func (s *strip) setOrder(keys []string) {
	b, _ := json.Marshal(keys)
	if err := os.WriteFile(s.orderFile(), b, 0o644); err != nil {
		log.Printf("save order: %v", err)
	}
	s.refresh()
	s.w.Invalidate()
}

// ---- position: one for a pinned strip, else one per desktop -----------------

type pos struct{ X, Y int }

func (s *strip) loadPos() (int, int, bool) { return loadPosFile(s.posFile) }

func loadPosFile(file string) (int, int, bool) {
	b, err := os.ReadFile(file)
	if err != nil {
		return 0, 0, false
	}
	var p pos
	if json.Unmarshal(b, &p) != nil {
		return 0, 0, false
	}
	return p.X, p.Y, true
}

func (s *strip) savePosIfMoved() {
	s.mu.Lock()
	hwnd := s.hwnd
	s.mu.Unlock()
	if hwnd == 0 || s.posFile == "" {
		return
	}
	var x, y int
	var ok bool
	s.w.Run(func() { x, y, ok = windowPos(hwnd) })
	if !ok || (x == s.lastPos[0] && y == s.lastPos[1]) {
		return
	}
	s.lastPos = [2]int{x, y}
	b, _ := json.Marshal(pos{x, y})
	if err := os.WriteFile(s.posFile, b, 0o644); err != nil {
		log.Printf("save position: %v", err)
	}
}
