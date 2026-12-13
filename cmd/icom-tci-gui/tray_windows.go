//go:build windows

package main

import (
	"encoding/binary"
	"os"
	"runtime"
	"syscall"
	"unsafe"
)

var (
	user32   = syscall.NewLazyDLL("user32.dll")
	shell32  = syscall.NewLazyDLL("shell32.dll")
	kernel32 = syscall.NewLazyDLL("kernel32.dll")

	procGetModuleHandleW        = kernel32.NewProc("GetModuleHandleW")
	procRegisterClassExW        = user32.NewProc("RegisterClassExW")
	procCreateWindowExW         = user32.NewProc("CreateWindowExW")
	procDefWindowProcW          = user32.NewProc("DefWindowProcW")
	procDestroyWindow           = user32.NewProc("DestroyWindow")
	procPostQuitMessage         = user32.NewProc("PostQuitMessage")
	procGetMessageW             = user32.NewProc("GetMessageW")
	procTranslateMessage        = user32.NewProc("TranslateMessage")
	procDispatchMessageW        = user32.NewProc("DispatchMessageW")
	procLoadIconW               = user32.NewProc("LoadIconW")
	procCreateIconFromResEx     = user32.NewProc("CreateIconFromResourceEx")
	procDestroyIcon             = user32.NewProc("DestroyIcon")
	procCreatePopupMenu         = user32.NewProc("CreatePopupMenu")
	procAppendMenuW             = user32.NewProc("AppendMenuW")
	procDestroyMenu             = user32.NewProc("DestroyMenu")
	procTrackPopupMenu          = user32.NewProc("TrackPopupMenu")
	procSetForegroundWindow     = user32.NewProc("SetForegroundWindow")
	procGetCursorPos            = user32.NewProc("GetCursorPos")
	procPostMessageW            = user32.NewProc("PostMessageW")
	procMessageBoxW             = user32.NewProc("MessageBoxW")
	procShellNotifyIconW        = shell32.NewProc("Shell_NotifyIconW")
)

const (
	wmDestroy     = 0x0002
	wmCommand     = 0x0111
	wmUser        = 0x0400
	wmTray        = wmUser + 1
	wmLButtonUp   = 0x0202
	wmLButtonDbl  = 0x0203
	wmRButtonUp   = 0x0205
	wmNull        = 0x0000

	nimAdd    = 0x00000000
	nimDelete = 0x00000002

	nifMessage = 0x00000001
	nifIcon    = 0x00000002
	nifTip     = 0x00000004

	mfString    = 0x00000000
	mfSeparator = 0x00000800

	tpmRightAlign  = 0x0008
	tpmBottomAlign = 0x0020
	tpmReturnCmd   = 0x0100

	idiApplication = 32512
	mbIconError    = 0x00000010

	cmdOpenWindow  = 1001
	cmdOpenBrowser = 1002
	cmdOpenConfig  = 1003
	cmdPTTOffAll   = 1004
	cmdExit        = 1005
)

type wndClassExW struct {
	cbSize        uint32
	style         uint32
	lpfnWndProc   uintptr
	cbClsExtra    int32
	cbWndExtra    int32
	hInstance     uintptr
	hIcon         uintptr
	hCursor       uintptr
	hbrBackground uintptr
	lpszMenuName  *uint16
	lpszClassName *uint16
	hIconSm       uintptr
}

type point struct {
	x int32
	y int32
}

type msgStruct struct {
	hwnd    uintptr
	message uint32
	wParam  uintptr
	lParam  uintptr
	time    uint32
	pt      point
}

type notifyIconDataW struct {
	cbSize           uint32
	hWnd             uintptr
	uID              uint32
	uFlags           uint32
	uCallbackMessage uint32
	hIcon            uintptr
	szTip            [128]uint16
	dwState          uint32
	dwStateMask      uint32
	szInfo           [256]uint16
	uTimeout         uint32
	szInfoTitle      [64]uint16
	dwInfoFlags      uint32
	guidItem         [16]byte
	hBalloonIcon     uintptr
}

type trayCallbacks struct {
	onOpenWindow      func()
	onOpenBrowser     func()
	onOpenConfigDir   func()
	onEmergencyPTTOff func()
}

func showErrorBox(title, text string) {
	tPtr, _ := syscall.UTF16PtrFromString(title)
	mPtr, _ := syscall.UTF16PtrFromString(text)
	_, _, _ = procMessageBoxW.Call(0, uintptr(unsafe.Pointer(mPtr)), uintptr(unsafe.Pointer(tPtr)), mbIconError)
}

func createTrayIconHandle(ico []byte) (uintptr, bool) {
	// Parse ICO directory to find a 32x32 uncompressed DIB (w > 0 && w <= 48)
	if len(ico) >= 6 {
		count := int(binary.LittleEndian.Uint16(ico[4:6]))
		var bestOff, bestSize uint32
		var bestW int
		for i := 0; i < count; i++ {
			off := 6 + i*16
			if off+16 > len(ico) {
				break
			}
			w := int(ico[off])
			if w == 0 {
				w = 256
			}
			size := binary.LittleEndian.Uint32(ico[off+8 : off+12])
			imgOff := binary.LittleEndian.Uint32(ico[off+12 : off+16])
			if int(imgOff+size) <= len(ico) && w <= 48 && w > bestW {
				bestW = w
				bestOff = imgOff
				bestSize = size
			}
		}
		if bestSize > 0 {
			slice := ico[bestOff : bestOff+bestSize]
			h, _, _ := procCreateIconFromResEx.Call(
				uintptr(unsafe.Pointer(&slice[0])),
				uintptr(bestSize),
				1,
				0x00030000,
				32,
				32,
				0,
			)
			if h != 0 {
				return h, true
			}
		}
	}
	h, _, _ := procLoadIconW.Call(0, uintptr(idiApplication))
	return h, false
}

func runTray(ico []byte, cb trayCallbacks) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	hInst, _, _ := procGetModuleHandleW.Call(0)
	className, _ := syscall.UTF16PtrFromString("IcomTciBridgeTrayClass")
	winName, _ := syscall.UTF16PtrFromString("基阳桥接器")

	hIcon, ownIcon := createTrayIconHandle(ico)
	if ownIcon && hIcon != 0 {
		defer procDestroyIcon.Call(hIcon)
	}

	var hwnd uintptr
	wndProc := syscall.NewCallback(func(hWnd uintptr, msg uint32, wParam, lParam uintptr) uintptr {
		switch msg {
		case wmTray:
			switch uint32(lParam) {
			case wmLButtonDbl, wmLButtonUp:
				if cb.onOpenWindow != nil {
					cb.onOpenWindow()
				}
			case wmRButtonUp:
				showTrayMenu(hWnd, cb)
			}
			return 0
		case wmCommand:
			handleMenuCommand(uint32(wParam&0xFFFF), hWnd, cb)
			return 0
		case wmDestroy:
			_, _, _ = procPostQuitMessage.Call(0)
			return 0
		}
		ret, _, _ := procDefWindowProcW.Call(hWnd, uintptr(msg), wParam, lParam)
		return ret
	})

	wc := wndClassExW{
		cbSize:        uint32(unsafe.Sizeof(wndClassExW{})),
		lpfnWndProc:   wndProc,
		hInstance:     hInst,
		hIcon:         hIcon,
		lpszClassName: className,
		hIconSm:       hIcon,
	}
	_, _, _ = procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))

	hwnd, _, _ = procCreateWindowExW.Call(
		0,
		uintptr(unsafe.Pointer(className)),
		uintptr(unsafe.Pointer(winName)),
		0,
		0, 0, 0, 0,
		0, 0, hInst, 0,
	)
	if hwnd == 0 {
		os.Exit(1)
	}

	var nid notifyIconDataW
	nid.cbSize = uint32(unsafe.Sizeof(nid))
	nid.hWnd = hwnd
	nid.uID = 1
	nid.uFlags = nifMessage | nifIcon | nifTip
	nid.uCallbackMessage = wmTray
	nid.hIcon = hIcon
	tip, _ := syscall.UTF16FromString("基阳桥接器 (IC-7300MK2 / IC-705)")
	copy(nid.szTip[:], tip)

	_, _, _ = procShellNotifyIconW.Call(nimAdd, uintptr(unsafe.Pointer(&nid)))
	defer procShellNotifyIconW.Call(nimDelete, uintptr(unsafe.Pointer(&nid)))

	var m msgStruct
	for {
		ret, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(ret) <= 0 {
			break
		}
		_, _, _ = procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		_, _, _ = procDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
	}
}

func showTrayMenu(hwnd uintptr, cb trayCallbacks) {
	menu, _, _ := procCreatePopupMenu.Call()
	if menu == 0 {
		return
	}
	defer procDestroyMenu.Call(menu)

	appendMenuItem := func(id uintptr, label string) {
		p, _ := syscall.UTF16PtrFromString(label)
		_, _, _ = procAppendMenuW.Call(menu, mfString, id, uintptr(unsafe.Pointer(p)))
	}
	appendSep := func() {
		_, _, _ = procAppendMenuW.Call(menu, mfSeparator, 0, 0)
	}

	appendMenuItem(cmdOpenWindow, "打开主界面 (桌面窗口)")
	appendMenuItem(cmdOpenBrowser, "在浏览器中打开")
	appendMenuItem(cmdOpenConfig, "打开配置目录")
	appendSep()
	appendMenuItem(cmdPTTOffAll, "紧急释放全部 PTT")
	appendSep()
	appendMenuItem(cmdExit, "退出程序")

	var pt point
	_, _, _ = procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	_, _, _ = procSetForegroundWindow.Call(hwnd)

	cmd, _, _ := procTrackPopupMenu.Call(
		menu,
		tpmRightAlign|tpmBottomAlign|tpmReturnCmd,
		uintptr(pt.x),
		uintptr(pt.y),
		0,
		hwnd,
		0,
	)
	_, _, _ = procPostMessageW.Call(hwnd, wmNull, 0, 0)
	if cmd != 0 {
		handleMenuCommand(uint32(cmd), hwnd, cb)
	}
}

func handleMenuCommand(cmd uint32, hwnd uintptr, cb trayCallbacks) {
	switch cmd {
	case cmdOpenWindow:
		if cb.onOpenWindow != nil {
			cb.onOpenWindow()
		}
	case cmdOpenBrowser:
		if cb.onOpenBrowser != nil {
			cb.onOpenBrowser()
		}
	case cmdOpenConfig:
		if cb.onOpenConfigDir != nil {
			cb.onOpenConfigDir()
		}
	case cmdPTTOffAll:
		if cb.onEmergencyPTTOff != nil {
			cb.onEmergencyPTTOff()
		}
	case cmdExit:
		_, _, _ = procDestroyWindow.Call(hwnd)
	}
}
