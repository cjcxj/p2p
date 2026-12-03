//go:build windows

package main

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const wintunDownloadURL = "https://www.wintun.net/builds/wintun-0.14.1.zip"

var (
	user32   = windows.NewLazySystemDLL("user32.dll")
	shell32  = windows.NewLazySystemDLL("shell32.dll")
	kernel32 = windows.NewLazySystemDLL("kernel32.dll")

	procShellExecuteW          = shell32.NewProc("ShellExecuteW")
	procShellNotifyIconW       = shell32.NewProc("Shell_NotifyIconW")
	procRegisterClassExW       = user32.NewProc("RegisterClassExW")
	procCreateWindowExW        = user32.NewProc("CreateWindowExW")
	procDefWindowProcW         = user32.NewProc("DefWindowProcW")
	procDestroyWindow          = user32.NewProc("DestroyWindow")
	procGetMessageW            = user32.NewProc("GetMessageW")
	procTranslateMessage       = user32.NewProc("TranslateMessage")
	procDispatchMessageW       = user32.NewProc("DispatchMessageW")
	procPostQuitMessage        = user32.NewProc("PostQuitMessage")
	procPostMessageW           = user32.NewProc("PostMessageW")
	procLoadIconW              = user32.NewProc("LoadIconW")
	procCreateIconFromResEx    = user32.NewProc("CreateIconFromResourceEx")
	procDestroyIcon            = user32.NewProc("DestroyIcon")
	procCreatePopupMenu        = user32.NewProc("CreatePopupMenu")
	procAppendMenuW            = user32.NewProc("AppendMenuW")
	procDestroyMenu            = user32.NewProc("DestroyMenu")
	procTrackPopupMenuEx       = user32.NewProc("TrackPopupMenuEx")
	procGetCursorPos           = user32.NewProc("GetCursorPos")
	procSetForegroundWindow    = user32.NewProc("SetForegroundWindow")
	procGetModuleHandleW       = kernel32.NewProc("GetModuleHandleW")
)

const (
	wmClose        = 0x0010
	wmDestroy      = 0x0002
	wmUser         = 0x0400
	wmTrayCallback = wmUser + 1
	wmLButtonUp    = 0x0202
	wmLButtonDbl   = 0x0203
	wmRButtonUp    = 0x0205

	nimAdd    = 0x00000000
	nimModify = 0x00000001
	nimDelete = 0x00000002

	nifMessage = 0x00000001
	nifIcon    = 0x00000002
	nifTip     = 0x00000004

	mfString    = 0x00000000
	mfSeparator = 0x00000800

	tpmRightButton = 0x0002
	tpmReturnCmd   = 0x0100
	tpmNoNotify    = 0x0080
	tpmBottomAlign = 0x0020

	idiApplication = 32512

	menuOpen = 1001 + iota
	menuConnect
	menuDisconnect
	menuToggleTUN
	menuElevate
	menuQuit
)

type winPoint struct {
	X int32
	Y int32
}

type winMsg struct {
	HWnd    uintptr
	Message uint32
	WParam  uintptr
	LParam  uintptr
	Time    uint32
	Pt      winPoint
}

type wndClassExW struct {
	CbSize        uint32
	Style         uint32
	LpfnWndProc   uintptr
	CbClsExtra    int32
	CbWndExtra    int32
	HInstance     uintptr
	HIcon         uintptr
	HCursor       uintptr
	HbrBackground uintptr
	LpszMenuName  *uint16
	LpszClassName *uint16
	HIconSm       uintptr
}

type notifyIconDataW struct {
	CbSize           uint32
	HWnd             uintptr
	UID              uint32
	UFlags           uint32
	UCallbackMessage uint32
	HIcon            uintptr
	SzTip            [128]uint16
	DwState          uint32
	DwStateMask      uint32
	SzInfo           [256]uint16
	UVersion         uint32
	SzInfoTitle      [64]uint16
	DwInfoFlags      uint32
	GuidItem         [16]byte
	HBalloonIcon     uintptr
}

// Compile-time checks for amd64 Win32 struct sizes.
var (
	_ [80]byte  = [unsafe.Sizeof(wndClassExW{})]byte{}
	_ [48]byte  = [unsafe.Sizeof(winMsg{})]byte{}
	_ [976]byte = [unsafe.Sizeof(notifyIconDataW{})]byte{}
)

func HideCommandWindow(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: 0x08000000, // CREATE_NO_WINDOW
	}
}

func isWindowsAdmin() bool {
	return windows.GetCurrentProcessToken().IsElevated()
}

func findWintunPath() string {
	var candidates []string
	if exe, err := os.Executable(); err == nil {
		candidates = append(candidates, filepath.Join(filepath.Dir(exe), "wintun.dll"))
	}
	if wd, err := os.Getwd(); err == nil {
		candidates = append(candidates, filepath.Join(wd, "wintun.dll"))
	}
	if sysRoot := os.Getenv("SystemRoot"); sysRoot != "" {
		candidates = append(candidates, filepath.Join(sysRoot, "System32", "wintun.dll"))
	}
	for _, p := range candidates {
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return p
		}
	}
	return ""
}

const (
	autoStartRunKey = `Software\Microsoft\Windows\CurrentVersion\Run`
	autoStartValue  = "p2p-gui"
)

// autoStartEnabled reports whether the HKCU Run entry exists.
func autoStartEnabled() bool {
	k, err := registry.OpenKey(registry.CURRENT_USER, autoStartRunKey, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	defer k.Close()
	v, _, err := k.GetStringValue(autoStartValue)
	return err == nil && strings.TrimSpace(v) != ""
}

// setAutoStart registers or removes the login entry. The registered command
// runs the client in tray mode (no window) and reconnects to the last room
// when the saved config is valid.
func setAutoStart(enable bool) error {
	k, err := registry.OpenKey(registry.CURRENT_USER, autoStartRunKey, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	if !enable {
		if err := k.DeleteValue(autoStartValue); err != nil && !errors.Is(err, registry.ErrNotExist) {
			return err
		}
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	return k.SetStringValue(autoStartValue, fmt.Sprintf("\"%s\" -no-browser -connect", exe))
}

func ProbePlatformStatus() PlatformStatus {
	wtPath := findWintunPath()
	appMode := "browser"
	if findBrowserExecutable() != "" {
		appMode = "app-window"
	}
	return PlatformStatus{
		OS:           runtime.GOOS,
		Arch:         runtime.GOARCH,
		IsAdmin:      isWindowsAdmin(),
		CanElevate:   true,
		WintunReady:  wtPath != "",
		WintunPath:   wtPath,
		SupportsTray: true,
		AppMode:      appMode,
		AutoStart:    autoStartEnabled(),
	}
}

// relaunchElevatedWith starts another instance of this executable elevated,
// passing args (one-shot service install/uninstall).
func relaunchElevatedWith(args string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	verb, _ := windows.UTF16PtrFromString("runas")
	file, _ := windows.UTF16PtrFromString(exe)
	dir, _ := windows.UTF16PtrFromString(filepath.Dir(exe))
	var argsPtr *uint16
	if args != "" {
		argsPtr, _ = windows.UTF16PtrFromString(args)
	}
	r, _, callErr := procShellExecuteW.Call(
		0,
		uintptr(unsafe.Pointer(verb)),
		uintptr(unsafe.Pointer(file)),
		uintptr(unsafe.Pointer(argsPtr)),
		uintptr(unsafe.Pointer(dir)),
		1,
	)
	if r <= 32 {
		if callErr != nil && !errors.Is(callErr, syscall.Errno(0)) {
			return fmt.Errorf("UAC 提权请求被拒绝或失败：%w", callErr)
		}
		return fmt.Errorf("UAC 提权请求失败 (code=%d)", r)
	}
	return nil
}

func RelaunchAsAdmin() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	verb, _ := windows.UTF16PtrFromString("runas")
	file, _ := windows.UTF16PtrFromString(exe)
	dir, _ := windows.UTF16PtrFromString(filepath.Dir(exe))
	var argsPtr *uint16
	if len(os.Args) > 1 {
		argsPtr, _ = windows.UTF16PtrFromString(strings.Join(os.Args[1:], " "))
	}
	r, _, callErr := procShellExecuteW.Call(
		0,
		uintptr(unsafe.Pointer(verb)),
		uintptr(unsafe.Pointer(file)),
		uintptr(unsafe.Pointer(argsPtr)),
		uintptr(unsafe.Pointer(dir)),
		1, // SW_SHOWNORMAL
	)
	if r <= 32 {
		if callErr != nil && !errors.Is(callErr, syscall.Errno(0)) {
			return fmt.Errorf("UAC 提权请求被拒绝或失败：%w", callErr)
		}
		return fmt.Errorf("UAC 提权请求失败 (code=%d)", r)
	}
	return nil
}

func EnsureWintunDLL() (string, error) {
	if existing := findWintunPath(); existing != "" {
		return existing, nil
	}
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	dest := filepath.Join(filepath.Dir(exe), "wintun.dll")

	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Get(wintunDownloadURL)
	if err != nil {
		return "", fmt.Errorf("下载 wintun 失败：%w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("下载 wintun 返回异常状态码：%s", resp.Status)
	}
	zipData, err := io.ReadAll(io.LimitReader(resp.Body, 12<<20))
	if err != nil {
		return "", fmt.Errorf("读取 wintun 压缩包失败：%w", err)
	}
	zr, err := zip.NewReader(bytes.NewReader(zipData), int64(len(zipData)))
	if err != nil {
		return "", fmt.Errorf("解析 wintun.zip 失败：%w", err)
	}

	archDir := "amd64"
	switch runtime.GOARCH {
	case "arm64":
		archDir = "arm64"
	case "386":
		archDir = "x86"
	}
	wantSuffix := "wintun/bin/" + archDir + "/wintun.dll"

	var dllBytes []byte
	for _, f := range zr.File {
		norm := filepath.ToSlash(filepath.Clean(f.Name))
		if strings.Contains(norm, "..") {
			continue
		}
		if strings.EqualFold(norm, wantSuffix) {
			rc, err := f.Open()
			if err != nil {
				return "", err
			}
			dllBytes, err = io.ReadAll(io.LimitReader(rc, 4<<20))
			rc.Close()
			if err != nil {
				return "", err
			}
			break
		}
	}
	if len(dllBytes) == 0 {
		return "", fmt.Errorf("压缩包内未找到 %s", wantSuffix)
	}

	tmp := dest + ".tmp"
	if err := os.WriteFile(tmp, dllBytes, 0o755); err != nil {
		return "", fmt.Errorf("写入 %s 失败（若位于 Program Files 等受保护目录，请先以管理员身份运行）：%w", dest, err)
	}
	if err := os.Rename(tmp, dest); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	return dest, nil
}

func findBrowserExecutable() string {
	candidates := []string{}
	for _, rootKey := range []registry.Key{registry.CURRENT_USER, registry.LOCAL_MACHINE} {
		for _, exeName := range []string{"msedge.exe", "chrome.exe"} {
			k, err := registry.OpenKey(rootKey, `SOFTWARE\Microsoft\Windows\CurrentVersion\App Paths\`+exeName, registry.QUERY_VALUE)
			if err == nil {
				if val, _, err := k.GetStringValue(""); err == nil && val != "" {
					candidates = append(candidates, val)
				}
				k.Close()
			}
		}
	}
	pf := os.Getenv("ProgramFiles")
	pf86 := os.Getenv("ProgramFiles(x86)")
	localApp := os.Getenv("LocalAppData")
	candidates = append(candidates,
		filepath.Join(pf86, "Microsoft", "Edge", "Application", "msedge.exe"),
		filepath.Join(pf, "Microsoft", "Edge", "Application", "msedge.exe"),
		filepath.Join(pf, "Google", "Chrome", "Application", "chrome.exe"),
		filepath.Join(pf86, "Google", "Chrome", "Application", "chrome.exe"),
		filepath.Join(localApp, "Google", "Chrome", "Application", "chrome.exe"),
	)
	for _, p := range candidates {
		if p == "" {
			continue
		}
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return p
		}
	}
	return ""
}

func OpenDesktopWindow(targetURL string) (string, error) {
	if browser := findBrowserExecutable(); browser != "" {
		profileDir := filepath.Join(os.TempDir(), "p2p-gui-app-profile")
		if localApp := os.Getenv("LocalAppData"); localApp != "" {
			profileDir = filepath.Join(localApp, "p2p-gui", "web-profile")
		}
		_ = os.MkdirAll(profileDir, 0o755)
		cmd := exec.Command(
			browser,
			"--app="+targetURL,
			"--user-data-dir="+profileDir,
			"--window-size=1140,780",
			"--no-first-run",
			"--no-default-browser-check",
		)
		if err := cmd.Start(); err == nil {
			return "app-window", nil
		}
	}

	verb, _ := windows.UTF16PtrFromString("open")
	urlPtr, _ := windows.UTF16PtrFromString(targetURL)
	r, _, callErr := procShellExecuteW.Call(
		0,
		uintptr(unsafe.Pointer(verb)),
		uintptr(unsafe.Pointer(urlPtr)),
		0,
		0,
		1,
	)
	if r <= 32 {
		return "browser", callErr
	}
	return "browser", nil
}

// ---- Windows System Tray --------------------------------------------------

type winTray struct {
	mu      sync.Mutex
	hwnd    uintptr
	hIcon   uintptr
	ownIcon bool
	cb      TrayCallbacks
	closed  bool
}

var (
	activeTrayMu sync.Mutex
	activeTray   *winTray
)

func setTrayTip(nid *notifyIconDataW, tip string) {
	u16, err := windows.UTF16FromString(tip)
	if err != nil {
		return
	}
	for i := range nid.SzTip {
		nid.SzTip[i] = 0
	}
	copy(nid.SzTip[:len(nid.SzTip)-1], u16)
}

// buildEmeraldTrayIcon synthesizes a crisp 32x32 BGRA icon bitmap in memory.
func buildEmeraldTrayIcon() (uintptr, bool) {
	const w, h = 32, 32
	const hdrSize = 40
	const xorSize = w * h * 4
	const andSize = (w / 8) * h // 128 bytes
	buf := make([]byte, hdrSize+xorSize+andSize)

	binary.LittleEndian.PutUint32(buf[0:4], hdrSize)
	binary.LittleEndian.PutUint32(buf[4:8], w)
	binary.LittleEndian.PutUint32(buf[8:12], h*2) // XOR + AND height
	binary.LittleEndian.PutUint16(buf[12:14], 1)
	binary.LittleEndian.PutUint16(buf[14:16], 32)
	binary.LittleEndian.PutUint32(buf[16:20], 0) // BI_RGB

	setPixel := func(x, y int, r, g, b, a uint8) {
		if x < 0 || x >= w || y < 0 || y >= h {
			return
		}
		// Bottom-up DIB row order
		row := (h - 1 - y)
		off := hdrSize + (row*w+x)*4
		buf[off+0] = b
		buf[off+1] = g
		buf[off+2] = r
		buf[off+3] = a
	}

	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			dx := float64(x) - 15.5
			dy := float64(y) - 15.5
			// Rounded squircle card
			ax := dx
			if ax < 0 {
				ax = -ax
			}
			ay := dy
			if ay < 0 {
				ay = -ay
			}
			inCard := (ax <= 14 && ay <= 14) && !((ax > 9) && (ay > 9) && ((ax-9)*(ax-9)+(ay-9)*(ay-9) > 25))
			if !inCard {
				continue
			}
			// Emerald gradient (#0F3D34 -> #0B7A5C)
			t := float64(x+y) / 62.0
			cr := uint8(15 - t*4)
			cg := uint8(61 + t*61)
			cb := uint8(52 + t*40)

			// Draw 3 connected mesh nodes inside badge
			d1 := (dx+5)*(dx+5) + (dy+4)*(dy+4)
			d2 := (dx-5)*(dx-5) + (dy+4)*(dy+4)
			d3 := dx*dx + (dy-6)*(dy-6)
			onNode := d1 <= 7.5 || d2 <= 7.5 || d3 <= 7.5
			onLine := (dy >= -4.8 && dy <= -3.2 && dx >= -5 && dx <= 5) ||
				(dy >= -4 && dy <= 6 && ((2*dx+dy-6) >= -1.8 && (2*dx+dy-6) <= 1.8) && dx >= -5 && dx <= 0) ||
				(dy >= -4 && dy <= 6 && ((-2*dx+dy-6) >= -1.8 && (-2*dx+dy-6) <= 1.8) && dx >= 0 && dx <= 5)
			if onNode || onLine {
				setPixel(x, y, 255, 255, 255, 255)
			} else {
				setPixel(x, y, cr, cg, cb, 255)
			}
		}
	}

	hIcon, _, _ := procCreateIconFromResEx.Call(
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(len(buf)),
		1,          // TRUE = icon
		0x00030000, // version
		w,
		h,
		0,
	)
	if hIcon != 0 {
		return hIcon, true
	}
	fallback, _, _ := procLoadIconW.Call(0, uintptr(idiApplication))
	return fallback, false
}

func StartTray(cb TrayCallbacks) TrayHandle {
	t := &winTray{cb: cb}
	ready := make(chan struct{})
	go t.runLoop(ready)
	<-ready
	return t
}

func (t *winTray) runLoop(ready chan<- struct{}) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	activeTrayMu.Lock()
	activeTray = t
	activeTrayMu.Unlock()

	hInst, _, _ := procGetModuleHandleW.Call(0)
	clsName, _ := windows.UTF16PtrFromString("P2PWinGuiTrayClass")
	hIcon, own := buildEmeraldTrayIcon()

	t.mu.Lock()
	t.hIcon = hIcon
	t.ownIcon = own
	t.mu.Unlock()

	wndProc := syscall.NewCallback(trayWndProc)
	wc := wndClassExW{
		CbSize:        uint32(unsafe.Sizeof(wndClassExW{})),
		LpfnWndProc:   wndProc,
		HInstance:     hInst,
		LpszClassName: clsName,
	}
	_, _, _ = procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))

	hwnd, _, _ := procCreateWindowExW.Call(
		0,
		uintptr(unsafe.Pointer(clsName)),
		uintptr(unsafe.Pointer(clsName)),
		0,
		0, 0, 0, 0,
		0, 0, hInst, 0,
	)
	t.mu.Lock()
	t.hwnd = hwnd
	t.mu.Unlock()

	if hwnd != 0 {
		nid := notifyIconDataW{
			CbSize:           uint32(unsafe.Sizeof(notifyIconDataW{})),
			HWnd:             hwnd,
			UID:              1,
			UFlags:           nifMessage | nifIcon | nifTip,
			UCallbackMessage: wmTrayCallback,
			HIcon:            hIcon,
		}
		setTrayTip(&nid, "P2P 组网 · 点击打开控制台")
		_, _, _ = procShellNotifyIconW.Call(nimAdd, uintptr(unsafe.Pointer(&nid)))
	}
	close(ready)

	if hwnd == 0 {
		return
	}
	var msg winMsg
	for {
		ret, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
		if int32(ret) <= 0 {
			break
		}
		_, _, _ = procTranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
		_, _, _ = procDispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
	}

	nid := notifyIconDataW{
		CbSize: uint32(unsafe.Sizeof(notifyIconDataW{})),
		HWnd:   hwnd,
		UID:    1,
	}
	_, _, _ = procShellNotifyIconW.Call(nimDelete, uintptr(unsafe.Pointer(&nid)))
	if own && hIcon != 0 {
		_, _, _ = procDestroyIcon.Call(hIcon)
	}
}

func trayWndProc(hwnd uintptr, msg uint32, wParam, lParam uintptr) uintptr {
	switch msg {
	case wmTrayCallback:
		switch uint32(lParam) {
		case wmLButtonDbl, wmLButtonUp:
			activeTrayMu.Lock()
			t := activeTray
			activeTrayMu.Unlock()
			if t != nil && t.cb.OnOpen != nil {
				go t.cb.OnOpen()
			}
		case wmRButtonUp:
			activeTrayMu.Lock()
			t := activeTray
			activeTrayMu.Unlock()
			if t != nil {
				t.showMenu(hwnd)
			}
		}
		return 0
	case wmClose:
		_, _, _ = procDestroyWindow.Call(hwnd)
		return 0
	case wmDestroy:
		_, _, _ = procPostQuitMessage.Call(0)
		return 0
	}
	ret, _, _ := procDefWindowProcW.Call(hwnd, uintptr(msg), wParam, lParam)
	return ret
}

func (t *winTray) showMenu(hwnd uintptr) {
	menu, _, _ := procCreatePopupMenu.Call()
	if menu == 0 {
		return
	}
	defer procDestroyMenu.Call(menu)

	appendStr := func(id uintptr, label string) {
		p, _ := windows.UTF16PtrFromString(label)
		_, _, _ = procAppendMenuW.Call(menu, mfString, id, uintptr(unsafe.Pointer(p)))
	}
	appendSep := func() {
		_, _, _ = procAppendMenuW.Call(menu, mfSeparator, 0, 0)
	}

	appendStr(menuOpen, "打开 P2P 控制台")
	appendSep()
	appendStr(menuConnect, "接入 / 重连房间")
	appendStr(menuDisconnect, "离开房间")
	appendStr(menuToggleTUN, "开关 WireGuard 虚拟网卡")
	if !isWindowsAdmin() {
		appendStr(menuElevate, "以管理员身份重启 (UAC)")
	}
	appendSep()
	appendStr(menuQuit, "退出 P2P 组网")

	var pt winPoint
	_, _, _ = procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	_, _, _ = procSetForegroundWindow.Call(hwnd)
	cmd, _, _ := procTrackPopupMenuEx.Call(
		menu,
		tpmRightButton|tpmReturnCmd|tpmNoNotify|tpmBottomAlign,
		uintptr(pt.X),
		uintptr(pt.Y),
		hwnd,
		0,
	)
	switch int(cmd) {
	case menuOpen:
		if t.cb.OnOpen != nil {
			go t.cb.OnOpen()
		}
	case menuConnect:
		if t.cb.OnConnect != nil {
			go t.cb.OnConnect()
		}
	case menuDisconnect:
		if t.cb.OnDisconnect != nil {
			go t.cb.OnDisconnect()
		}
	case menuToggleTUN:
		if t.cb.OnToggleTUN != nil {
			go t.cb.OnToggleTUN()
		}
	case menuElevate:
		if t.cb.OnElevate != nil {
			go t.cb.OnElevate()
		}
	case menuQuit:
		if t.cb.OnQuit != nil {
			go t.cb.OnQuit()
		}
	}
}

func (t *winTray) UpdateTooltip(text string) {
	t.mu.Lock()
	hwnd := t.hwnd
	hIcon := t.hIcon
	closed := t.closed
	t.mu.Unlock()
	if closed || hwnd == 0 {
		return
	}
	nid := notifyIconDataW{
		CbSize: uint32(unsafe.Sizeof(notifyIconDataW{})),
		HWnd:   hwnd,
		UID:    1,
		UFlags: nifTip | nifIcon,
		HIcon:  hIcon,
	}
	setTrayTip(&nid, text)
	_, _, _ = procShellNotifyIconW.Call(nimModify, uintptr(unsafe.Pointer(&nid)))
}

func (t *winTray) Close() {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return
	}
	t.closed = true
	hwnd := t.hwnd
	t.mu.Unlock()
	if hwnd != 0 {
		_, _, _ = procPostMessageW.Call(hwnd, wmClose, 0, 0)
	}
}
