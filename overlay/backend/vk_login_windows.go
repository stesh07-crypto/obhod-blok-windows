//go:build windows

package backend

import (
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/wailsapp/go-webview2/pkg/edge"
	"golang.org/x/sys/windows"
)

// Native VK login window.
//
// Wails does not expose the WebView2 cookie manager of its main window, and
// go-webview2 strips WEBVIEW2_ADDITIONAL_BROWSER_ARGUMENTS during init, so CDP
// is not an option. Instead we create a small dedicated Win32 window with its
// own WebView2 profile (separate DataPath), let the user log in to VK, and read
// the session cookies through ICoreWebView2CookieManager on the same thread.

const (
	vkLoginWindowClass = "OBhoDVKLoginWindow"
	vkLoginTimerID     = 1
	vkLoginWindowTitle = "Вход в VK — OBhoD"
)

const (
	wmDestroy  = 0x0002
	wmSize     = 0x0005
	wmClose    = 0x0010
	wmTimer    = 0x0113
	wmNCCreate = 0x0081
)

var (
	vkLoginMu sync.Mutex

	user32DLL   = windows.NewLazySystemDLL("user32.dll")
	kernel32DLL = windows.NewLazySystemDLL("kernel32.dll")
	ole32DLL    = windows.NewLazySystemDLL("ole32.dll")

	procRegisterClassExW    = user32DLL.NewProc("RegisterClassExW")
	procCreateWindowExW     = user32DLL.NewProc("CreateWindowExW")
	procDefWindowProcW      = user32DLL.NewProc("DefWindowProcW")
	procGetMessageW         = user32DLL.NewProc("GetMessageW")
	procTranslateMessage    = user32DLL.NewProc("TranslateMessage")
	procDispatchMessageW    = user32DLL.NewProc("DispatchMessageW")
	procPostQuitMessage     = user32DLL.NewProc("PostQuitMessage")
	procDestroyWindow       = user32DLL.NewProc("DestroyWindow")
	procPostMessageW        = user32DLL.NewProc("PostMessageW")
	procSetTimer            = user32DLL.NewProc("SetTimer")
	procKillTimer           = user32DLL.NewProc("KillTimer")
	procLoadCursorW         = user32DLL.NewProc("LoadCursorW")
	procShowWindow          = user32DLL.NewProc("ShowWindow")
	procUpdateWindow        = user32DLL.NewProc("UpdateWindow")
	procSetForegroundWindow = user32DLL.NewProc("SetForegroundWindow")
	procGetModuleHandleW    = kernel32DLL.NewProc("GetModuleHandleW")
	procCoInitializeEx      = ole32DLL.NewProc("CoInitializeEx")
	procCoUninitialize      = ole32DLL.NewProc("CoUninitialize")

	vkWindows sync.Map // hwnd -> *vkLoginState
)

var vkWindowProcCallback = windows.NewCallback(vkWindowProc)

type wndClassExW struct {
	cbSize        uint32
	style         uint32
	lpfnWndProc   uintptr
	cbClsExtra    int32
	cbWndExtra    int32
	hInstance     windows.Handle
	hIcon         windows.Handle
	hCursor       windows.Handle
	hbrBackground windows.Handle
	lpszMenuName  *uint16
	lpszClassName *uint16
	hIconSm       windows.Handle
}

type createstruct struct {
	lpCreateParams uintptr
	hInstance      windows.Handle
	hMenu          windows.Handle
	hwndParent     windows.Handle
	cy             int32
	cx             int32
	y              int32
	x              int32
	style          int32
	lpszName       *uint16
	lpszClass      *uint16
	dwExStyle      uint32
}

type point struct {
	x int32
	y int32
}

type msgStruct struct {
	hwnd     windows.Handle
	message  uint32
	wParam   uintptr
	lParam   uintptr
	time     uint32
	pt       point
	lPrivate uint32
}

type vkLoginResult struct {
	cookies string
	err     error
}

type vkLoginState struct {
	mu sync.Mutex

	hwnd        windows.Handle
	chromium    *edge.Chromium
	cookiesPath string
	resultCh    chan vkLoginResult
	once        sync.Once
	ready       bool
	finished    bool

	cookieManager *edge.ICoreWebView2CookieManager
	cookies       map[string]string
}

func (s *vkLoginState) setHWND(hwnd windows.Handle) {
	s.mu.Lock()
	s.hwnd = hwnd
	s.mu.Unlock()
}

func (s *vkLoginState) getHWND() windows.Handle {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hwnd
}

func (s *vkLoginState) finish(cookies string, err error) {
	s.once.Do(func() {
		s.mu.Lock()
		s.finished = true
		s.mu.Unlock()
		s.resultCh <- vkLoginResult{cookies: cookies, err: err}
	})
}

var errVKLoginCancelled = errors.New("вход в VK отменён")

// runVKLoginWindow opens the native login window and waits for its result.
func runVKLoginWindow(cookiesPath string) (string, error) {
	vkLoginMu.Lock()
	defer vkLoginMu.Unlock()

	state := &vkLoginState{
		cookiesPath: cookiesPath,
		resultCh:    make(chan vkLoginResult, 1),
		cookies:     make(map[string]string),
	}

	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		vkLoginLoop(state)
	}()

	select {
	case res := <-state.resultCh:
		return res.cookies, res.err
	case <-time.After(10 * time.Minute):
		if hwnd := state.getHWND(); hwnd != 0 {
			procPostMessageW.Call(uintptr(hwnd), wmClose, 0, 0)
		}
		select {
		case res := <-state.resultCh:
			return res.cookies, res.err
		case <-time.After(5 * time.Second):
			return "", fmt.Errorf("время ожидания входа в VK истекло")
		}
	}
}

func vkLoginLoop(state *vkLoginState) {
	procCoInitializeEx.Call(0, 2) // COINIT_APARTMENTTHREADED
	defer procCoUninitialize.Call()

	hInstance, _, _ := procGetModuleHandleW.Call(0)
	className, err := windows.UTF16PtrFromString(vkLoginWindowClass)
	if err != nil {
		state.finish("", err)
		return
	}
	title, err := windows.UTF16PtrFromString(vkLoginWindowTitle)
	if err != nil {
		state.finish("", err)
		return
	}
	cursor, _, _ := procLoadCursorW.Call(0, 32512) // IDC_ARROW

	wc := wndClassExW{
		cbSize:        uint32(unsafe.Sizeof(wndClassExW{})),
		lpfnWndProc:   vkWindowProcCallback,
		hInstance:     windows.Handle(hInstance),
		hCursor:       windows.Handle(cursor),
		hbrBackground: windows.Handle(6), // COLOR_WINDOW + 1
		lpszClassName: className,
	}
	if r, _, callErr := procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc))); r == 0 {
		if errno, ok := callErr.(syscall.Errno); !ok || errno != 1410 { // ERROR_CLASS_ALREADY_EXISTS
			state.finish("", fmt.Errorf("RegisterClassExW: %w", callErr))
			return
		}
	}

	hwnd, _, callErr := procCreateWindowExW.Call(
		0,
		uintptr(unsafe.Pointer(className)),
		uintptr(unsafe.Pointer(title)),
		0x10CF0000, // WS_OVERLAPPEDWINDOW | WS_VISIBLE
		0x80000000, // CW_USEDEFAULT
		0x80000000,
		480,
		760,
		0,
		0,
		hInstance,
		uintptr(unsafe.Pointer(state)),
	)
	if hwnd == 0 {
		state.finish("", fmt.Errorf("CreateWindowExW: %w", callErr))
		return
	}
	state.setHWND(windows.Handle(hwnd))
	procShowWindow.Call(hwnd, 5) // SW_SHOW
	procUpdateWindow.Call(hwnd)
	procSetForegroundWindow.Call(hwnd)

	chromium := edge.NewChromium()
	chromium.DataPath = filepath.Join(filepath.Dir(state.cookiesPath), "vk-webview")
	state.mu.Lock()
	state.chromium = chromium
	state.mu.Unlock()

	if !chromium.Embed(hwnd) {
		state.finish("", fmt.Errorf("не удалось инициализировать WebView2 для входа в VK"))
		procDestroyWindow.Call(hwnd)
		return
	}
	state.mu.Lock()
	state.ready = true
	state.mu.Unlock()

	chromium.Navigate("https://m.vk.ru/")
	procSetTimer.Call(hwnd, vkLoginTimerID, 1500, 0)

	var msg msgStruct
	for {
		r, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
		if int32(r) == 0 || int32(r) == -1 {
			break
		}
		procTranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
		procDispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
	}
	state.finish("", errVKLoginCancelled)
}

func vkWindowProc(hwnd windows.Handle, msg uint32, wParam, lParam uintptr) uintptr {
	switch msg {
	case wmNCCreate:
		cs := (*createstruct)(unsafe.Pointer(lParam))
		if cs != nil && cs.lpCreateParams != 0 {
			state := (*vkLoginState)(unsafe.Pointer(cs.lpCreateParams))
			state.setHWND(hwnd)
			vkWindows.Store(hwnd, state)
		}
		return 1
	}

	value, ok := vkWindows.Load(hwnd)
	if !ok {
		r, _, _ := procDefWindowProcW.Call(uintptr(hwnd), uintptr(msg), wParam, lParam)
		return r
	}
	state := value.(*vkLoginState)

	switch msg {
	case wmSize:
		state.mu.Lock()
		ready := state.ready
		chromium := state.chromium
		state.mu.Unlock()
		if ready && chromium != nil {
			chromium.Resize()
		}
		return 0
	case wmTimer:
		if wParam == vkLoginTimerID {
			state.checkCookies()
			return 0
		}
	case wmClose:
		procDestroyWindow.Call(uintptr(hwnd))
		return 0
	case wmDestroy:
		vkWindows.Delete(hwnd)
		procKillTimer.Call(uintptr(hwnd), vkLoginTimerID)
		state.finish("", errVKLoginCancelled)
		procPostQuitMessage.Call(0)
		return 0
	}

	r, _, _ := procDefWindowProcW.Call(uintptr(hwnd), uintptr(msg), wParam, lParam)
	return r
}

func (s *vkLoginState) checkCookies() {
	s.mu.Lock()
	skip := !s.ready || s.chromium == nil || s.finished
	s.mu.Unlock()
	if skip {
		return
	}
	s.readCookies("https://vk.ru/")
}

// readCookies fetches cookies for host through the synchronous
// ICoreWebView2CookieManager API. Runs entirely on the window thread, so the
// COM objects stay referenced for the duration of the call — no handler, no
// GC window between Invoke and window destruction.
func (s *vkLoginState) readCookies(host string) {
	s.mu.Lock()
	manager := s.cookieManager
	chromium := s.chromium
	ready := s.ready
	s.mu.Unlock()
	if !ready || chromium == nil {
		return
	}
	if manager == nil {
		m, err := chromium.GetCookieManager()
		if err != nil {
			log.Printf("[VK Login] cookie manager: %v", err)
			return
		}
		s.mu.Lock()
		s.cookieManager = m
		manager = s.cookieManager
		s.mu.Unlock()
	}

	list, err := manager.GetCookies(host)
	if err != nil {
		log.Printf("[VK Login] GetCookies(%s) failed: %v", host, err)
		return
	}
	defer list.Release()

	count, err := list.GetCount()
	if err != nil {
		log.Printf("[VK Login] GetCount(%s) failed: %v", host, err)
		return
	}

	found := make(map[string]string, count)
	for i := uint32(0); i < count; i++ {
		cookie, err := list.GetItem(i)
		if err != nil || cookie == nil {
			continue
		}
		name, _ := cookie.GetName()
		value, _ := cookie.GetValue()
		cookie.Release()
		if name != "" && value != "" {
			found[name] = value
		}
	}

	s.mu.Lock()
	for name, value := range found {
		s.cookies[name] = value
	}
	finished := s.finished
	raw := cookieHeader(s.cookies)
	s.mu.Unlock()
	if finished {
		return
	}

	if hasRemixsid(raw) {
		s.finish(raw, nil)
		if hwnd := s.getHWND(); hwnd != 0 {
			procPostMessageW.Call(uintptr(hwnd), wmClose, 0, 0)
		}
		return
	}

	// Session cookies can live on either vk.ru or vk.com depending on where
	// the user completed the login flow.
	if host == "https://vk.ru/" {
		s.readCookies("https://vk.com/")
	}
}

func cookieHeader(cookies map[string]string) string {
	if len(cookies) == 0 {
		return ""
	}
	names := make([]string, 0, len(cookies))
	for name := range cookies {
		names = append(names, name)
	}
	sort.Strings(names)
	var b strings.Builder
	for i, name := range names {
		if i > 0 {
			b.WriteString("; ")
		}
		b.WriteString(name)
		b.WriteByte('=')
		b.WriteString(cookies[name])
	}
	return b.String()
}

