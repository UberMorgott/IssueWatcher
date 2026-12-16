package notify

import (
	"runtime"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	procGetWindowTextW    = user32.NewProc("GetWindowTextW")
	procIsIconic          = user32.NewProc("IsIconic")
	procShowWindow        = user32.NewProc("ShowWindow")
	procBringWindowToTop  = user32.NewProc("BringWindowToTop")
	procAttachThreadInput = user32.NewProc("AttachThreadInput")

	procAllowSetForegroundWindow = user32.NewProc("AllowSetForegroundWindow")
)

const (
	swRestore = 9
	asfwAny   = 0xFFFFFFFF // ASFW_ANY: (DWORD)-1
)

// allowForeground lets any process take the foreground, so the browser that
// opens a new dashboard tab can raise its window. It only works while this
// process holds that right, i.e. right after the user clicked one of its
// windows (a popup card never activates, so the right is not used otherwise).
func allowForeground() {
	_, _, _ = procAllowSetForegroundWindow.Call(asfwAny)
}

// The EnumWindows callback is created once: Go never frees callbacks and caps
// how many a process may create. focusMu guards the search result.
var (
	focusMu    sync.Mutex
	focusHwnd  windows.HWND
	focusTitle string
	focusPID   uint32
	focusEnum  = syscall.NewCallback(func(hwnd windows.HWND, _ uintptr) uintptr {
		if !windows.IsWindowVisible(hwnd) {
			return 1
		}
		if focusPID != 0 {
			var pid uint32
			_, _ = windows.GetWindowThreadProcessId(hwnd, &pid)
			if pid != focusPID {
				return 1
			}
		}
		if t := windowText(hwnd); (focusPID != 0 && t != "") || IsDashboardTitle(t) {
			focusHwnd, focusTitle = hwnd, t
			return 0 // stop
		}
		return 1
	})
)

// FocusDashboard brings the browser window whose active tab is the dashboard to
// the front (restoring it when minimised) and returns its title. It only works
// while this process may set the foreground window, i.e. right after the user
// clicked the tray icon, its menu or a notification. ok is false when no such
// window exists (dashboard not the active tab, or no tab open).
func FocusDashboard() (title string, ok bool) {
	return focusWindow(0)
}

// FocusProcessWindow restores and raises the visible window of a launched browser.
// Windows may deny foreground activation even when the window is visible.
func FocusProcessWindow(pid uint32) (visible, foreground bool) {
	if pid == 0 {
		return false, false
	}
	title, ok := focusWindow(pid)
	return title != "", ok
}

func focusWindow(pid uint32) (title string, ok bool) {
	runtime.LockOSThread() // AttachThreadInput below is per OS thread
	defer runtime.UnlockOSThread()
	focusMu.Lock()
	focusHwnd, focusTitle, focusPID = 0, "", pid
	_ = windows.EnumWindows(focusEnum, nil) // reports an error when the callback stops early
	found, title := focusHwnd, focusTitle
	focusMu.Unlock()
	if found == 0 {
		return "", false
	}
	if r, _, _ := procIsIconic.Call(uintptr(found)); r != 0 {
		_, _, _ = procShowWindow.Call(uintptr(found), swRestore)
	}
	if r, _, _ := procSetForegroundWindow.Call(uintptr(found)); r != 0 {
		return title, true
	}
	// Foreground lock: borrow the input queue of the current foreground thread.
	fgThread, _ := windows.GetWindowThreadProcessId(windows.GetForegroundWindow(), nil)
	self := windows.GetCurrentThreadId()
	if fgThread != 0 && fgThread != self {
		_, _, _ = procAttachThreadInput.Call(uintptr(self), uintptr(fgThread), 1)
		defer func() { _, _, _ = procAttachThreadInput.Call(uintptr(self), uintptr(fgThread), 0) }()
	}
	_, _, _ = procBringWindowToTop.Call(uintptr(found))
	r, _, _ := procSetForegroundWindow.Call(uintptr(found))
	return title, r != 0
}

// DashboardInFront reports whether the foreground window is a browser window
// whose active tab is the dashboard: the user is looking at it, and its in-app
// toast already tells what a popup card would.
func DashboardInFront() bool {
	fg := windows.GetForegroundWindow()
	return fg != 0 && IsDashboardTitle(windowText(fg))
}

func windowText(hwnd windows.HWND) string {
	buf := make([]uint16, 512)
	n, _, _ := procGetWindowTextW.Call(uintptr(hwnd), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	return windows.UTF16ToString(buf[:n])
}
