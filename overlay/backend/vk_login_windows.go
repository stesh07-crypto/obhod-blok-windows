//go:build windows

package backend

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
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
	// vkLoginURL — страница входа. id.vk.ru/auth отдаёт серверную форму VK ID
	// (Next.js, форма входа по номеру/почте), в отличие от m.vk.ru/login,
	// который рендерится только на клиенте и в свежих профилях WebView2 даёт
	// пустую белую страницу.
	vkLoginURL = "https://id.vk.ru/auth"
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

	cookieManager  *edge.ICoreWebView2CookieManager
	cookieHandler  *vkGetCookiesHandler
	cookieInFlight bool
	cookies        map[string]string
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

func (s *vkLoginState) logPanic(where string, r any) {
	path := filepath.Join(filepath.Dir(s.cookiesPath), "vk_login_error.log")
	data := []byte(fmt.Sprintf("%s PANIC in %s: %v\n%s\n",
		time.Now().Format("2006-01-02 15:04:05"), where, r, debug.Stack()))
	_ = os.WriteFile(path, data, 0644)
	log.Printf("[VK Login] panic in %s: %v", where, r)
}

// ICoreWebView2GetCookiesCompletedHandler.
//
// go-webview2 v1.0.22 declares ICoreWebView2CookieManager.GetCookies as a
// synchronous method with an out-list parameter. In the real WebView2 API it
// is asynchronous and takes a completion handler as its third argument, so
// the wrapper hands an invalid COM pointer to WebView2 and the process dies
// with an access violation at the first timer tick. We call the real method
// ourselves with a proper handler below.
type vkGetCookiesHandlerVtbl struct {
	queryInterface edge.ComProc
	addRef         edge.ComProc
	release        edge.ComProc
	invoke         edge.ComProc
}

type vkGetCookiesHandler struct {
	vtbl  *vkGetCookiesHandlerVtbl
	refs  int32
	state *vkLoginState
	host  string
}

func vkGetCookiesQueryInterface(this, riid, obj uintptr) uintptr {
	if obj != 0 {
		*(*uintptr)(unsafe.Pointer(obj)) = this
	}
	h := (*vkGetCookiesHandler)(unsafe.Pointer(this))
	atomic.AddInt32(&h.refs, 1)
	return 0 // S_OK
}

func vkGetCookiesAddRef(this uintptr) uintptr {
	h := (*vkGetCookiesHandler)(unsafe.Pointer(this))
	return uintptr(atomic.AddInt32(&h.refs, 1))
}

func vkGetCookiesRelease(this uintptr) uintptr {
	h := (*vkGetCookiesHandler)(unsafe.Pointer(this))
	return uintptr(atomic.AddInt32(&h.refs, -1))
}

// Invoke matches ICoreWebView2GetCookiesCompletedHandler::Invoke:
// (errorCode, cookieList). Unlike most WebView2 handlers it has no sender.
func vkGetCookiesInvoke(this, errorCode, list uintptr) (ret uintptr) {
	defer func() {
		if r := recover(); r != nil {
			h := (*vkGetCookiesHandler)(unsafe.Pointer(this))
			h.state.logPanic("GetCookies.Invoke", r)
			h.state.mu.Lock()
			h.state.cookieInFlight = false
			h.state.mu.Unlock()
			ret = 0x80004005 // E_FAIL
		}
	}()
	h := (*vkGetCookiesHandler)(unsafe.Pointer(this))
	h.state.completeCookies(h.host, errorCode, list)
	return 0
}

var vkGetCookiesHandlerVtblData *vkGetCookiesHandlerVtbl

func init() {
	// Assigned in init to avoid a Go initialization cycle between this
	// vtable and requestCookies (reachable through the Invoke callback).
	vkGetCookiesHandlerVtblData = &vkGetCookiesHandlerVtbl{
		queryInterface: edge.NewComProc(vkGetCookiesQueryInterface),
		addRef:         edge.NewComProc(vkGetCookiesAddRef),
		release:        edge.NewComProc(vkGetCookiesRelease),
		invoke:         edge.NewComProc(vkGetCookiesInvoke),
	}
}

// vkCookieManagerVtbl mirrors the real ICoreWebView2CookieManager vtable
// order (IUnknown, then the nine cookie methods).
type vkCookieManagerVtbl struct {
	queryInterface                 edge.ComProc
	addRef                         edge.ComProc
	release                        edge.ComProc
	createCookie                   edge.ComProc
	copyCookie                     edge.ComProc
	getCookies                     edge.ComProc
	addOrUpdateCookie              edge.ComProc
	deleteCookie                   edge.ComProc
	deleteCookies                  edge.ComProc
	deleteCookiesWithDomainAndPath edge.ComProc
	deleteAllCookies               edge.ComProc
}

// getCookiesAsync calls the real (asynchronous) GetCookies method. The
// handler must stay referenced by the caller until Invoke runs.
func getCookiesAsync(manager *edge.ICoreWebView2CookieManager, uri string, handler unsafe.Pointer) error {
	if manager == nil {
		return errors.New("nil cookie manager")
	}
	uriPtr, err := windows.UTF16PtrFromString(uri)
	if err != nil {
		return err
	}
	// The COM interface pointer points at a struct whose first word is the
	// vtable pointer; the Go wrapper has the same single-field layout.
	vtblPtr := *(*uintptr)(unsafe.Pointer(manager))
	vtbl := (*vkCookieManagerVtbl)(unsafe.Pointer(vtblPtr))
	hr, _, _ := vtbl.getCookies.Call(
		uintptr(unsafe.Pointer(manager)),
		uintptr(unsafe.Pointer(uriPtr)),
		uintptr(handler),
	)
	if int32(hr) < 0 {
		return syscall.Errno(hr)
	}
	return nil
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
	defer func() {
		if r := recover(); r != nil {
			state.logPanic("vkLoginLoop", r)
			state.finish("", fmt.Errorf("окно входа в VK аварийно завершилось: %v", r))
		}
	}()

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
	dataPath := filepath.Join(filepath.Dir(state.cookiesPath), "vk-webview")
	// A half-written WebView2 profile from an interrupted run renders an empty
	// white page forever. Clear it before every login attempt so the window
	// always starts from a fresh profile.
	os.RemoveAll(dataPath)
	chromium.DataPath = dataPath
	// The main Wails window needs --disable-gpu on this machine to render at
	// all; a dedicated WebView2 profile has the same failure mode (blank white
	// page) on Windows 10 with software rendering. Only --disable-gpu is safe:
	// --use-angle=swiftshader combined with --disable-software-rasterizer leaves
	// the compositor with no usable backend, so the page never paints.
	chromium.AdditionalBrowserArgs = append(chromium.AdditionalBrowserArgs,
		"--disable-gpu",
	)

	// go-webview2's default error handler calls os.Exit(1) on the first COM
	// error, silently killing the whole process. Log the real error to a file
	// first (stdout is invisible in a GUI app).
	errorLogPath := filepath.Join(filepath.Dir(state.cookiesPath), "vk_login_error.log")
	chromium.SetErrorCallback(func(err error) {
		now := time.Now().Format("2006-01-02 15:04:05")
		data := []byte(fmt.Sprintf("%s VK WEBVIEW ERROR: %v\n%s\n", now, err, debug.Stack()))
		if werr := os.WriteFile(errorLogPath, data, 0644); werr != nil {
			fmt.Fprintln(os.Stderr, "vk error log:", werr)
		}
		log.Printf("[VK Login] webview error: %v", err)
	})
	// Diagnostic log: record every navigation result so a blank page can be
	// told apart from a failed or missing WebView2 runtime.
	diagPath := filepath.Join(filepath.Dir(state.cookiesPath), "vk_login_diag.log")
	appendDiag := func(format string, args ...any) {
		line := fmt.Sprintf(format, args...)
		f, err := os.OpenFile(diagPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
		if err != nil {
			return
		}
		defer f.Close()
		fmt.Fprintln(f, time.Now().Format("2006-01-02 15:04:05"), line)
	}
	appendDiag("window created, embedding webview")
	chromium.NavigationCompletedCallback = func(sender *edge.ICoreWebView2, args *edge.ICoreWebView2NavigationCompletedEventArgs) {
		source, _ := sender.GetSource()
		ok, _ := vkNavIsSuccess(args)
		appendDiag("navigation completed: success=%v url=%s", ok, source)
		// Render-level probe: navigation may report success while the page
		// stays blank (GPU compositing failure). Record what actually got
		// painted into the DOM. Note: the index is passed in Go so the JS
		// itself stays self-contained (no undefined variables in the page).
		for i := 0; i < 3; i++ {
			time.Sleep(time.Duration(i*300) * time.Millisecond)
			script := fmt.Sprintf(`(function(){try{var b=document.body;var h=document.head||{};var s=document.querySelectorAll('script').length;var pm=(window.chrome&&window.chrome.webview&&window.chrome.webview.postMessage);var r="probe%d: body="+(b?("kids="+b.children.length+" len="+b.innerHTML.length):"none")+" head="+(h.children?h.children.length:"?")+" scripts="+s+" pm="+(pm?1:0)+" ua="+navigator.userAgent.slice(0,40);if(pm){window.chrome.webview.postMessage(r);}else{document.title=r;}}catch(e){var r2="probe%d err: "+e;if(window.chrome&&window.chrome.webview&&window.chrome.webview.postMessage){window.chrome.webview.postMessage(r2);}else{document.title=r2;}}})();`, i, i)
			chromium.Eval(script)
		}
	}
	chromium.ProcessFailedCallback = func(sender *edge.ICoreWebView2, args *edge.ICoreWebView2ProcessFailedEventArgs) {
		kind, _ := args.GetProcessFailedKind()
		appendDiag("webview process failed: kind=%d", kind)
	}
	chromium.MessageCallback = func(message string, sender *edge.ICoreWebView2, args *edge.ICoreWebView2WebMessageReceivedEventArgs) {
		appendDiag("page probe: %s", message)
	}
	state.mu.Lock()
	state.chromium = chromium
	state.mu.Unlock()

	if !chromium.Embed(hwnd) {
		appendDiag("Embed returned false")
		state.finish("", fmt.Errorf("не удалось инициализировать WebView2 для входа в VK"))
		procDestroyWindow.Call(hwnd)
		return
	}
	// Set a desktop-like User-Agent. The default WebView2 UA contains "Edg"
	// which VK may treat as a browser extension / bot and return an empty page.
	if settings, err := chromium.GetSettings(); err == nil && settings != nil {
		ua := "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
		if err := settings.PutUserAgent(ua); err != nil {
			appendDiag("SetUserAgent failed: %v", err)
		} else {
			appendDiag("UserAgent set to Chrome 131")
		}
	} else {
		appendDiag("GetSettings failed: %v", err)
	}
	state.mu.Lock()
	state.ready = true
	state.mu.Unlock()

	appendDiag("navigating to %s", vkLoginURL)
	chromium.Navigate(vkLoginURL)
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

func vkWindowProc(hwnd windows.Handle, msg uint32, wParam, lParam uintptr) (ret uintptr) {
	defer func() {
		if r := recover(); r != nil {
			if value, ok := vkWindows.Load(hwnd); ok {
				if state, ok := value.(*vkLoginState); ok {
					state.logPanic("vkWindowProc", r)
					state.mu.Lock()
					state.cookieInFlight = false
					state.mu.Unlock()
				}
			} else {
				log.Printf("[VK Login] panic in window proc: %v", r)
			}
			ret = 0
		}
	}()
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
	skip := !s.ready || s.chromium == nil || s.finished || s.cookieInFlight
	s.mu.Unlock()
	if skip {
		return
	}
	s.requestCookies("https://vk.ru/")
}

// requestCookies starts an asynchronous ICoreWebView2CookieManager.GetCookies
// call. The result arrives in vkGetCookiesInvoke on the window thread.
func (s *vkLoginState) requestCookies(host string) {
	s.mu.Lock()
	if !s.ready || s.chromium == nil || s.finished || s.cookieInFlight {
		s.mu.Unlock()
		return
	}
	chromium := s.chromium
	manager := s.cookieManager
	handler := s.cookieHandler
	s.mu.Unlock()

	if manager == nil {
		m, err := chromium.GetCookieManager()
		if err != nil {
			log.Printf("[VK Login] cookie manager: %v", err)
			return
		}
		s.mu.Lock()
		s.cookieManager = m
		manager = m
		s.mu.Unlock()
	}
	if handler == nil {
		handler = &vkGetCookiesHandler{
			vtbl:  vkGetCookiesHandlerVtblData,
			refs:  1,
			state: s,
		}
		s.mu.Lock()
		s.cookieHandler = handler
		s.mu.Unlock()
	}
	handler.host = host

	s.mu.Lock()
	s.cookieInFlight = true
	s.mu.Unlock()

	if err := getCookiesAsync(manager, host, unsafe.Pointer(handler)); err != nil {
		s.mu.Lock()
		s.cookieInFlight = false
		s.mu.Unlock()
		log.Printf("[VK Login] GetCookies(%s) failed: %v", host, err)
	}
}

// completeCookies is called from the WebView2 completion handler. The list
// reference is owned by the handler, so it is released here.
func (s *vkLoginState) completeCookies(host string, errorCode, listPtr uintptr) {
	s.mu.Lock()
	s.cookieInFlight = false
	finished := s.finished
	s.mu.Unlock()
	if finished {
		return
	}
	if int32(errorCode) < 0 {
		log.Printf("[VK Login] GetCookies(%s) completed with HRESULT 0x%08x", host, uint32(errorCode))
		return
	}
	if listPtr == 0 {
		log.Printf("[VK Login] GetCookies(%s): empty result", host)
		return
	}
	list := (*edge.ICoreWebView2CookieList)(unsafe.Pointer(listPtr))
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
	raw := cookieHeader(s.cookies)
	s.mu.Unlock()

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
		s.requestCookies("https://vk.com/")
	}
}

// vkNavIsSuccess читает булев IsSuccess из аргументов NavigationCompleted.
// У go-webview2 нет готовой обёртки, а vtbl-структура _IUnknownVtbl не
// экспортируется, поэтому индексируем vtbl как массив указателей на COM-функции:
// QueryInterface, AddRef, Release, GetIsSuccess, GetWebErrorStatus, GetNavigationId.
func vkNavIsSuccess(args *edge.ICoreWebView2NavigationCompletedEventArgs) (bool, error) {
	if args == nil {
		return false, errors.New("nil args")
	}
	vtbl := *(**[6]uintptr)(unsafe.Pointer(args))
	var success int32
	hr, _, _ := edge.ComProc(vtbl[3]).Call(uintptr(unsafe.Pointer(args)), uintptr(unsafe.Pointer(&success)))
	if windows.Handle(hr) != windows.S_OK {
		return false, syscall.Errno(hr)
	}
	return success != 0, nil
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
