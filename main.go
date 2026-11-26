//go:build windows

// Command YAClipboard is "yet another clipboard": a tiny clipboard history
// manager for Windows, written in Go with no dependencies beyond Win32 and an
// embedded SQLite.
//
// It runs elevated (so the global hotkey also works with elevated windows),
// sits in the tray and shows the last 100 copied values on Ctrl+`. Text, rich
// text (HTML/RTF), images and file lists are captured, deduplicated and can be
// pinned. The database never grows past the configured window: 100 unpinned
// entries plus whatever is pinned.
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dvygolov/yaclipboard/internal/store"
	"github.com/dvygolov/yaclipboard/internal/win"
)

const (
	appName     = "YAClipboard"
	windowClass = "YAClipboardWnd"
	mutexName   = `Local\YAClipboardSingleInstance`
	taskName    = "YAClipboard"
	repoURL     = "https://github.com/dvygolov/YAClipboard"

	umTray      = win.WM_APP + 1
	umToggle    = win.WM_APP + 3
	umHide      = win.WM_APP + 5
	umKey       = win.WM_APP + 6
	umClickAway = win.WM_APP + 7
	umRefresh   = win.WM_APP + 8
	umChar      = win.WM_APP + 9

	timerTray = 1

	cmdShow      = 101
	cmdAutostart = 102
	cmdWidth     = 103
	cmdClear     = 104
	cmdFolder    = 105
	cmdConfig    = 106
	cmdLog       = 107
	cmdAbout     = 108
	cmdExit      = 109
)

var version = "0.0.0-dev"

// debugHotkey traces every key the low level hook sees.
var debugHotkey bool

type clipJob struct {
	clip *Clip
	seq  uint32
}

// App is the whole program: one hidden window that owns the tray icon, the
// hooks and the clipboard listener, plus the history window.
type App struct {
	hwnd  win.HWND
	tray  *win.Tray
	ui    *UI
	cfg   Config
	cfgMu sync.Mutex

	hk     Hotkey
	mods   modifierState
	hkDown bool
	hkLast time.Time

	store *store.Store

	clipJobs  chan clipJob
	ignoreSeq atomic.Uint32
	lastSeen  atomic.Uint32

	keysToUI       atomic.Bool
	lastForeground win.HWND
	instanceMutex  win.HANDLE
	firstRun       bool
	taskbarMsg     uint32
	promoteTries   int
	startedAt      time.Time
}

func main() {
	// The hooks and the message loop must live on one OS thread.
	runtime.LockOSThread()

	for _, arg := range os.Args[1:] {
		switch strings.ToLower(arg) {
		case "--version", "-v", "/version":
			win.MessageBox(appName+" "+version, appName, win.MB_OK|win.MB_ICONINFORMATION)
			return
		case "--help", "-h", "/?":
			win.MessageBox(helpText(), appName, win.MB_OK|win.MB_ICONINFORMATION)
			return
		case "--debug-hotkey":
			debugHotkey = true
		case "--start-task":
			// Logon flavour of autostart: ask Task Scheduler for the elevated
			// instance, then leave before any elevation prompt could appear.
			if err := startLogonTask(); err != nil {
				logf("start: %v", err)
			}
			return
		}
	}

	win.PanicLog = logf
	win.SetPerMonitorAware()
	logf("start: pid=%d args=%v elevated=%v", os.Getpid(), os.Args[1:], win.IsElevated())

	// The low level keyboard hook only sees keystrokes sent to elevated
	// windows when this process is elevated: relaunch as administrator.
	if !win.IsElevated() && !hasArg(os.Args[1:], "--no-elevate") {
		exe := win.ExePath()
		if exe != "" && win.ShellExecute("runas", exe, "", filepath.Dir(exe), win.SW_SHOWNORMAL) {
			logf("start: relaunched as administrator")
			return
		}
		logf("start: elevation was cancelled, continuing without admin rights")
	}

	initClipboardFormats()
	cfg, firstRun := loadConfig()
	logf("start: %s %s (pid=%d, exe=%s)", appName, version, os.Getpid(), win.ExePath())
	logf("config: hotkey=%s width=%d autostart=%v", cfg.Hotkey, cfg.WindowWidth, cfg.Autostart)

	if hwnd := win.FindWindow(windowClass); hwnd != 0 {
		win.PostMessage(hwnd, umToggle, 0, 0)
		logf("start: another instance is running, asked it to show")
		return
	}
	mutex, ok := win.CreateInstanceMutex(mutexName)
	if ok {
		logf("start: another instance holds the single instance mutex")
		return
	}

	hk, err := ParseHotkey(cfg.Hotkey)
	if err != nil {
		logf("hotkey: %v, falling back to ctrl+`", err)
		cfg.Hotkey = "ctrl+`"
		hk, _ = ParseHotkey(cfg.Hotkey)
	}

	st, err := store.Open(dbPath())
	if err != nil {
		logf("store: open failed: %v", err)
		win.MessageBox("Could not open the history database.\n"+err.Error()+"\n\nPath: "+dbPath(),
			appName, win.MB_OK|win.MB_ICONERROR)
		return
	}

	app := &App{cfg: cfg, hk: hk, firstRun: firstRun, instanceMutex: mutex, store: st,
		clipJobs: make(chan clipJob, 32), startedAt: time.Now()}
	defer st.Close()
	app.run()
	closeLog()
}

func hasArg(args []string, name string) bool {
	for _, a := range args {
		if strings.EqualFold(a, name) {
			return true
		}
	}
	return false
}

func (a *App) run() {
	icon := win.LoadIconFromICO(iconData, win.SmallIconSize())
	if err := win.RegisterClass(windowClass, icon); err != nil {
		logf("window: RegisterClass failed: %v", err)
	}
	a.hwnd = win.CreateWindow(windowClass, appName, 0, 0, 0, 0, 0, 0, a.wndProc)
	if a.hwnd == 0 {
		logf("window: CreateWindowEx failed")
		win.MessageBox("Could not create the application window.\nDetails: "+logPath(),
			appName, win.MB_OK|win.MB_ICONWARNING)
		return
	}
	a.taskbarMsg = win.RegisterWindowMessage("TaskbarCreated")

	a.ui = newUI(a)
	if err := a.ui.create(icon); err != nil {
		logf("history window: %v", err)
	} else {
		logf("history window: created")
	}

	a.tray = win.NewTray(a.hwnd, icon, a.trayTip(), umTray)
	a.installHotkey()
	if err := win.InstallMouseHook(a.onMouse); err != nil {
		logf("hook: WH_MOUSE_LL failed: %v", err)
	}
	if !win.AddClipboardListener(a.hwnd) {
		logf("clipboard: AddClipboardFormatListener failed")
	}
	a.syncAutostart()
	cleanupOldBinary()

	go a.clipWorker()

	win.SetTimer(a.hwnd, timerTray, 1500)
	if n, err := a.store.Count(); err == nil {
		logf("store: %d entries", n)
	}
	if a.firstRun {
		a.balloon("YAClipboard is running",
			"Press "+prettifyHotkey(a.hk.Name)+" to open the clipboard history.",
			win.NIIF_INFO)
	}

	win.RunMessageLoop()
}

// ---- messages --------------------------------------------------------------

func (a *App) wndProc(h win.HWND, msg uint32, wp, lp uintptr) uintptr {
	switch msg {
	case a.taskbarMsg:
		if a.tray != nil {
			a.tray.Add()
			a.tray.SetTip(a.trayTip())
		}
		return 0
	case win.WM_CLIPBOARDUPDATE:
		a.onClipboardChanged()
		return 0
	case umTray:
		ev := uint32(lp) & 0xFFFF
		switch ev {
		case win.WM_LBUTTONUP, win.WM_LBUTTONDBLCLK:
			a.showHistory()
		case win.WM_RBUTTONUP, win.WM_CONTEXTMENU:
			a.showMenu()
		}
		return 0
	case umToggle:
		if a.ui != nil {
			a.ui.toggle()
		}
		return 0
	case umHide:
		logf("msg: hide")
		if a.ui != nil {
			a.ui.hide()
		}
		return 0
	case umKey:
		if a.ui != nil {
			vk := uint32(wp & 0xFFFF)
			scan := uint32((wp >> 16) & 0xFFFF)
			a.ui.onKey(vk, scan, lp&1 != 0, lp&4 != 0, lp&2 != 0)
		}
		return 0
	case umClickAway:
		a.clickAway(int32(uint32(wp)), int32(uint32(wp>>32)))
		return 0
	case umChar:
		if a.ui != nil {
			a.ui.onChar(rune(wp))
		}
		return 0
	case umRefresh:
		if a.ui != nil && a.keysToUI.Load() {
			a.ui.reload(a.ui.currentID())
			a.ui.resizeToContent()
			win.InvalidateRect(a.ui.hwnd, nil, false)
		}
		return 0
	case win.WM_TIMER:
		if wp == timerTray {
			a.promoteTrayIcon()
		}
		return 0
	case win.WM_CLOSE:
		win.DestroyWindow(h)
		return 0
	case win.WM_DESTROY:
		win.RemoveClipboardListener(h)
		win.RemoveMouseHook()
		win.RemoveKeyboardHook()
		win.KillTimer(h, timerTray)
		if a.tray != nil {
			a.tray.Remove()
		}
		if a.instanceMutex != 0 {
			win.CloseHandle(a.instanceMutex)
			a.instanceMutex = 0
		}
		win.PostQuitMessage(0)
		return 0
	}
	return win.DefWindowProc(h, msg, wp, lp)
}

func (a *App) post(msg uint32, wp, lp uintptr) {
	if a.hwnd != 0 {
		win.PostMessage(a.hwnd, msg, wp, lp)
	}
}

// ---- clipboard -------------------------------------------------------------

func (a *App) onClipboardChanged() {
	seq := win.ClipboardSequence()
	if seq != 0 && seq == a.ignoreSeq.Load() {
		return
	}
	if seq != 0 && seq == a.lastSeen.Swap(seq) {
		return
	}
	clip, s := readClipboard()
	if clip == nil {
		return
	}
	if s != 0 {
		a.lastSeen.Store(s)
	}
	select {
	case a.clipJobs <- clipJob{clip: clip, seq: s}:
	default:
		logf("clipboard: queue full, dropped a change")
	}
}

func (a *App) clipWorker() {
	for job := range a.clipJobs {
		c := job.clip
		if c == nil {
			continue
		}
		if job.seq != 0 && job.seq == a.ignoreSeq.Load() {
			continue
		}
		if !c.finishImage() {
			logf("clip: failed to decode an image")
			continue
		}
		it := &store.Item{
			Kind: c.Kind, Text: c.Text, HTML: c.HTML, RTF: c.RTF,
			Image: c.Image, Files: c.Files, Width: c.Width, Height: c.Height,
			CreatedAt: time.Now(),
		}
		if _, err := a.store.Add(it); err != nil {
			logf("store: add failed: %v", err)
			continue
		}
		logf("clip: stored %s (%d bytes)", c.Kind, len(c.Text)+len(c.Image))
		a.post(umRefresh, 0, 0)
	}
}

// copyToClipboard puts an entry back and closes the history. When paste is
// true the previous foreground window is focused again and Ctrl+V is sent, so
// Enter and a click really paste the entry where the user was working.
func (a *App) copyToClipboard(m store.Meta, paste bool) {
	it, err := a.store.Get(m.ID)
	if err != nil {
		logf("store: get %d failed: %v", m.ID, err)
		if a.ui != nil {
			a.ui.flash("Could not read the entry")
		}
		return
	}
	if !writeClipboard(it) {
		logf("clipboard: write failed for %d", m.ID)
		if a.ui != nil {
			a.ui.flash("Could not write to the clipboard")
		}
		return
	}
	a.ignoreSeq.Store(win.ClipboardSequence())
	target := a.lastForeground
	if a.ui != nil {
		a.ui.hide()
	}
	if paste {
		go a.pasteInto(target)
	}
	go func() {
		it.CreatedAt = time.Now()
		if _, err := a.store.Add(it); err == nil {
			a.post(umRefresh, 0, 0)
		}
	}()
}

// pasteInto restores the window the user came from and sends Ctrl+V. A short
// delay lets the popup finish hiding and the clipboard settle.
func (a *App) pasteInto(target win.HWND) {
	time.Sleep(110 * time.Millisecond)
	if target == 0 || target == a.hwnd || (a.ui != nil && target == a.ui.hwnd) || !win.IsWindow(target) {
		logf("paste: no previous window, entry left on the clipboard")
		return
	}
	for i := 0; i < 3; i++ {
		if win.GetForegroundWindow() == target {
			break
		}
		win.EnterForeground(target)
		time.Sleep(45 * time.Millisecond)
	}
	time.Sleep(30 * time.Millisecond)
	if win.SendPaste() {
		logf("paste: sent to %d", target)
	} else {
		logf("paste: SendInput failed")
	}
}

func (a *App) setPinned(id int64, pinned bool) {
	if err := a.store.SetPinned(id, pinned); err != nil {
		logf("store: pin %d failed: %v", id, err)
	}
}

// ---- hotkey ----------------------------------------------------------------

func (a *App) installHotkey() {
	win.Hotkey = a.onHotkey
	if err := win.InstallKeyboardHook(nil); err != nil {
		logf("hook: WH_KEYBOARD_LL failed: %v", err)
		a.balloon("Hotkey unavailable",
			"The system rejected the keyboard hook. Try running the app as administrator.",
			win.NIIF_WARNING)
		return
	}
	logf("hook: installed, hotkey=%s", a.hk.Name)
}

func (a *App) onHotkey(ev win.KeyEvent) bool {
	if ev.Ours {
		return false
	}
	a.mods = modifierStateFrom(ev.VK, ev.Down, a.mods)
	if debugHotkey {
		logf("debug: hook vk=%#x down=%v ctrl=%v alt=%v shift=%v win=%v", ev.VK, ev.Down, a.mods.ctrl, a.mods.alt, a.mods.shift, a.mods.win)
	}
	if !ev.Down {
		if ev.VK == uint32(a.hk.VK) {
			a.hkDown = false
		}
		return false
	}
	if a.hk.matches(ev, a.mods) {
		// Windows (and some keyboard drivers) can report the same hotkey
		// press more than once: the second event would toggle the window
		// straight back shut. Ignore a repeat until the key is released or a
		// short interval passes.
		if a.hkDown && time.Since(a.hkLast) < 400*time.Millisecond {
			return true
		}
		if fg := win.GetForegroundWindow(); fg != 0 && fg != a.hwnd && (a.ui == nil || fg != a.ui.hwnd) {
			a.lastForeground = fg
		}
		a.hkDown = true
		a.hkLast = time.Now()
		a.post(umToggle, 0, 0)
		return true
	}
	if !a.keysToUI.Load() {
		return false
	}
	if isModifier(ev.VK) {
		return false
	}
	if a.mods.ctrl {
		if ev.VK == 'P' {
			a.post(umKey, uintptr(ev.VK)|uintptr(ev.Scan)<<16, keyMods(a.mods))
			return true
		}
		return false
	}
	// Alt+Tab, Alt+F4, Win+D, AltGr characters: Windows owns them.
	if a.mods.alt || a.mods.win {
		return false
	}
	// Printable keys go through WM_CHAR when the popup has the real focus,
	// which keeps the user's keyboard layout (Cyrillic included) and IME
	// working. When focus could not be taken, translate with the layout that
	// was active before the window opened.
	if isPrintableKey(ev.VK) {
		if a.ui != nil && a.ui.hwnd != 0 && win.GetFocus() == a.ui.hwnd {
			return false
		}
		if a.ui != nil {
			if r, ok := win.KeyToUnicode(ev.VK, ev.Scan, a.mods.shift, a.ui.layout); ok {
				a.post(umChar, uintptr(r), 0)
				return true
			}
		}
		return false
	}
	if !handlesKey(ev.VK, false) {
		return false
	}
	a.post(umKey, uintptr(ev.VK)|uintptr(ev.Scan)<<16, keyMods(a.mods))
	return true
}

func keyMods(m modifierState) uintptr {
	var v uintptr
	if m.ctrl {
		v |= 1
	}
	if m.alt {
		v |= 2
	}
	if m.shift {
		v |= 4
	}
	return v
}

func (a *App) onMouse(ev win.MouseEvent) {
	if !a.keysToUI.Load() || !ev.Down {
		return
	}
	a.post(umClickAway, uintptr(uint32(ev.X))|uintptr(uint32(ev.Y))<<32, 0)
}

func (a *App) clickAway(x, y int32) {
	if a.ui == nil || a.ui.hwnd == 0 {
		return
	}
	r := win.GetWindowRectOf(a.ui.hwnd)
	if x >= r.Left && x < r.Right && y >= r.Top && y < r.Bottom {
		return
	}
	a.ui.hide()
}

// ---- config ----------------------------------------------------------------

func (a *App) windowWidth() int {
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	return a.cfg.WindowWidth
}

func (a *App) saveConfig() {
	a.cfgMu.Lock()
	cfg := a.cfg
	a.cfgMu.Unlock()
	if err := cfg.save(); err != nil {
		logf("config: save failed: %v", err)
	}
}

// ---- tray ------------------------------------------------------------------

func (a *App) trayTip() string {
	n, _ := a.store.Count()
	return fmt.Sprintf("%s %s\n%s — clipboard history\nEntries: %d", appName, version,
		prettifyHotkey(a.hk.Name), n)
}

func (a *App) balloon(title, text string, flags uint32) {
	if a.tray != nil {
		a.tray.Balloon(title, text, flags)
	}
}

func (a *App) promoteTrayIcon() {
	if a.promoteTries >= 5 {
		return
	}
	a.promoteTries++
	if win.PromoteTrayIcon(win.ExePath()) {
		a.promoteTries = 5
		if a.tray != nil {
			a.tray.Add()
		}
		logf("tray: icon promoted to the taskbar")
	}
}

func (a *App) showMenu() {
	a.cfgMu.Lock()
	cfg := a.cfg
	a.cfgMu.Unlock()
	n, _ := a.store.Count()

	m := win.NewPopupMenu()
	defer m.Destroy()
	m.AddInfo(fmt.Sprintf("%s %s", appName, version))
	m.AddInfo(fmt.Sprintf("Entries: %d", n))
	m.Add(cmdShow, "Open history ("+prettifyHotkey(a.hk.Name)+")", false)
	m.Separator()
	m.Add(cmdAutostart, "Run at Windows startup", cfg.Autostart)
	m.Add(cmdWidth, fmt.Sprintf("Window width: %d px", cfg.WindowWidth), false)
	m.Separator()
	m.Add(cmdClear, "Clear history…", false)
	m.Add(cmdFolder, "Open data folder", false)
	m.Add(cmdConfig, "Open config", false)
	m.Add(cmdLog, "Open log", false)
	m.Add(cmdAbout, "About", false)
	m.Separator()
	m.Default(cmdShow)
	m.Add(cmdExit, "Exit", false)
	a.handleCommand(m.Track(a.hwnd))
}

func (a *App) handleCommand(id uint32) {
	switch id {
	case cmdShow:
		a.showHistory()
	case cmdAutostart:
		a.cfgMu.Lock()
		a.cfg.Autostart = !a.cfg.Autostart
		on := a.cfg.Autostart
		a.cfgMu.Unlock()
		a.saveConfig()
		a.syncAutostart()
		if on {
			a.balloon("Autostart enabled", "The app will start when you sign in to Windows.", win.NIIF_INFO)
		} else {
			a.balloon("Autostart disabled", "", win.NIIF_INFO)
		}
	case cmdWidth:
		a.cycleWidth()
	case cmdClear:
		if win.MessageBox("Clear the whole history? Pinned entries will be kept.",
			appName, win.MB_YESNO|win.MB_ICONQUESTION) != win.IDYES {
			return
		}
		if err := a.store.Clear(true); err != nil {
			a.balloon("History", err.Error(), win.NIIF_WARNING)
			return
		}
		go a.store.Vacuum()
		a.balloon("History cleared", "Pinned entries were kept.", win.NIIF_INFO)
		if a.ui != nil {
			a.ui.reload(0)
			if a.keysToUI.Load() {
				a.ui.resizeToContent()
				win.InvalidateRect(a.ui.hwnd, nil, false)
			}
		}
	case cmdFolder:
		win.Open(dataDir(), "", "")
	case cmdConfig:
		win.Open(configPath(), "", "")
	case cmdLog:
		win.Open(logPath(), "", "")
	case cmdAbout:
		win.MessageBox(a.aboutText(), appName+" "+version, win.MB_OK|win.MB_ICONINFORMATION)
	case cmdExit:
		win.PostMessage(a.hwnd, win.WM_CLOSE, 0, 0)
	}
}

func (a *App) cycleWidth() {
	presets := []int{480, 560, 640, 760, 900}
	a.cfgMu.Lock()
	cur := a.cfg.WindowWidth
	next := presets[0]
	for i, p := range presets {
		if p == cur && i+1 < len(presets) {
			next = presets[i+1]
			break
		}
		if p > cur {
			next = p
			break
		}
	}
	a.cfg.WindowWidth = next
	a.cfgMu.Unlock()
	a.saveConfig()
	if a.ui != nil {
		a.ui.applyWidth()
		a.ui.resizeToContent()
		win.InvalidateRect(a.ui.hwnd, nil, false)
	}
	a.balloon("Window width", fmt.Sprintf("%d px", next), win.NIIF_INFO)
}

func (a *App) showHistory() {
	if a.ui == nil || !win.IsWindow(a.ui.hwnd) {
		return
	}
	// Remember where to paste. On the hotkey path this is still the app the
	// user was typing in; when the window is opened from the tray the
	// foreground is the shell, and pasting somewhere stale would be worse than
	// leaving the entry on the clipboard.
	if fg := win.GetForegroundWindow(); isRealAppWindow(fg, a) {
		a.lastForeground = fg
	} else {
		a.lastForeground = 0
	}
	a.ui.show()
	a.keysToUI.Store(true)
}

// isRealAppWindow filters out our own windows and the taskbar, so a tray click
// does not make "paste" target the shell.
func isRealAppWindow(h win.HWND, a *App) bool {
	if h == 0 || h == a.hwnd || (a.ui != nil && h == a.ui.hwnd) {
		return false
	}
	class := win.WindowClass(h)
	switch class {
	case "Shell_TrayWnd", "Shell_SecondaryTrayWnd", "NotifyIconOverflowWindow", "Windows.UI.Core.CoreWindow":
		return false
	}
	return class != ""
}

func (a *App) aboutText() string {
	a.cfgMu.Lock()
	cfg := a.cfg
	a.cfgMu.Unlock()
	n, _ := a.store.Count()
	return fmt.Sprintf(`%s %s
Yet another clipboard

Hotkey: %s
Entries: %d (max %d unpinned)
Window width: %d px
Autostart: %s
Database: %s

History window:
  Enter / click   paste into the previous window
  Del             delete the entry
  Ctrl+P          pin / unpin
  arrows, wheel   navigate
  typing          filter by content
  Esc             close

Config: %s
Log:    %s

%s`, appName, version, prettifyHotkey(a.hk.Name), n, store.MaxItems,
		cfg.WindowWidth, autostartText(cfg), dbPath(), configPath(), logPath(), repoURL)
}

func autostartText(cfg Config) string {
	if cfg.Autostart {
		return "enabled"
	}
	return "disabled"
}

func prettifyHotkey(s string) string {
	parts := strings.Split(s, "+")
	for i, p := range parts {
		switch p {
		case "ctrl":
			parts[i] = "Ctrl"
		case "alt":
			parts[i] = "Alt"
		case "shift":
			parts[i] = "Shift"
		case "win":
			parts[i] = "Win"
		case "space":
			parts[i] = "Space"
		default:
			if len(p) > 0 {
				parts[i] = strings.ToUpper(p[:1]) + p[1:]
			}
		}
	}
	return strings.Join(parts, "+")
}

func helpText() string {
	return appName + ` ` + version + `
Yet another clipboard: clipboard history on a global hotkey.

Ctrl+` + "`" + ` opens the last copied values on top of all windows.
Text, rich text (HTML/RTF), images and file lists are supported. The newest
100 entries live in SQLite, pinned entries are kept in addition.

Flags:
  --version     show the version
  --help        this message
  --no-elevate  do not relaunch as administrator

Config: ` + configPath() + `
Log:    ` + logPath()
}
