//go:build windows

// teclado-deck: every key pressed on this Windows machine makes the Steam Deck
// trackpads sound, through the panel API on the Deck. Lives in the system tray
// (build with -ldflags -H=windowsgui so no console opens).
//
//	modo "nota":  the keyboard is a G major piano inside the actuators' loud
//	              band (784-1976 Hz), both pads; each row starts a step higher.
//	modo "decir": the Deck says the name of the key.
//
// Tray: left click pauses/resumes; right click opens the menu.
// Hotkeys: Ctrl+Alt+K pause/resume · Ctrl+Alt+M switch mode · Ctrl+Alt+Q quit.
// Config: teclado-deck.json next to the exe: {"url": "...", "token": "...", "modo": "nota"}.
// Keys are never written to disk.
package main

import (
	"bytes"
	_ "embed"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

//go:embed ico/activo.ico
var icoActivo []byte

//go:embed ico/pausa.ico
var icoPausa []byte

var (
	user32   = syscall.NewLazyDLL("user32.dll")
	kernel32 = syscall.NewLazyDLL("kernel32.dll")
	shell32  = syscall.NewLazyDLL("shell32.dll")
	advapi32 = syscall.NewLazyDLL("advapi32.dll")

	setWindowsHookEx    = user32.NewProc("SetWindowsHookExW")
	callNextHookEx      = user32.NewProc("CallNextHookEx")
	getMessage          = user32.NewProc("GetMessageW")
	translateMessage    = user32.NewProc("TranslateMessage")
	dispatchMessage     = user32.NewProc("DispatchMessageW")
	getAsyncKeyState    = user32.NewProc("GetAsyncKeyState")
	postMessage         = user32.NewProc("PostMessageW")
	postQuitMessage     = user32.NewProc("PostQuitMessage")
	registerClassEx     = user32.NewProc("RegisterClassExW")
	createWindowEx      = user32.NewProc("CreateWindowExW")
	defWindowProc       = user32.NewProc("DefWindowProcW")
	createPopupMenu     = user32.NewProc("CreatePopupMenu")
	appendMenu          = user32.NewProc("AppendMenuW")
	trackPopupMenu      = user32.NewProc("TrackPopupMenu")
	destroyMenu         = user32.NewProc("DestroyMenu")
	getCursorPos        = user32.NewProc("GetCursorPos")
	setForegroundWindow = user32.NewProc("SetForegroundWindow")
	messageBox          = user32.NewProc("MessageBoxW")
	lookupIconID        = user32.NewProc("LookupIconIdFromDirectoryEx")
	createIconFromRes   = user32.NewProc("CreateIconFromResourceEx")
	getModuleHandle     = kernel32.NewProc("GetModuleHandleW")
	shellNotifyIcon     = shell32.NewProc("Shell_NotifyIconW")
	shellExecute        = shell32.NewProc("ShellExecuteW")
	regOpenKeyEx        = advapi32.NewProc("RegOpenKeyExW")
	regSetValueEx       = advapi32.NewProc("RegSetValueExW")
	regDeleteValue      = advapi32.NewProc("RegDeleteValueW")
	regQueryValueEx     = advapi32.NewProc("RegQueryValueExW")
	regCloseKey         = advapi32.NewProc("RegCloseKey")
)

const (
	whKeyboardLL = 13
	wmKeyDown    = 0x0100
	wmKeyUp      = 0x0101
	wmSysKeyDown = 0x0104
	wmSysKeyUp   = 0x0105
	wmCommand    = 0x0111
	wmDestroy    = 0x0002
	wmLButtonUp  = 0x0202
	wmRButtonUp  = 0x0205
	wmApp        = 0x8000
	wmTray       = wmApp + 1
	wmRefresh    = wmApp + 2
	llkhfInject  = 0x10
	vkControl    = 0x11
	vkMenu       = 0x12

	nimAdd, nimModify, nimDelete = 0, 1, 2
	nifMessage, nifIcon, nifTip  = 1, 2, 4

	mfString, mfSeparator, mfChecked, mfGrayed = 0x0, 0x800, 0x8, 0x1
	tpmRightButton, tpmReturnCmd               = 0x2, 0x100

	hkcu      = 0x80000001
	keyAll    = 0xF003F
	regSz     = 1
	runKey    = `Software\Microsoft\Windows\CurrentVersion\Run`
	runValue  = "TecladoDeck"
	idPausa   = 1
	idNota    = 2
	idDecir   = 3
	idPanel   = 4
	idInicio  = 5
	idSalir   = 6
	appTitulo = "Teclado -> Deck"
)

type kbdllhookstruct struct {
	VkCode, ScanCode, Flags, Time uint32
	ExtraInfo                     uintptr
}

type msgT struct {
	Hwnd    uintptr
	Message uint32
	WParam  uintptr
	LParam  uintptr
	Time    uint32
	Pt      struct{ X, Y int32 }
	_       uint32
}

type wndClassEx struct {
	Size       uint32
	Style      uint32
	WndProc    uintptr
	ClsExtra   int32
	WndExtra   int32
	Instance   uintptr
	Icon       uintptr
	Cursor     uintptr
	Background uintptr
	MenuName   *uint16
	ClassName  *uint16
	IconSm     uintptr
}

type notifyIconData struct {
	Size            uint32
	Wnd             uintptr
	ID              uint32
	Flags           uint32
	CallbackMessage uint32
	Icon            uintptr
	Tip             [128]uint16
	State           uint32
	StateMask       uint32
	Info            [256]uint16
	Version         uint32
	InfoTitle       [64]uint16
	InfoFlags       uint32
	GUIDItem        [16]byte
	BalloonIcon     uintptr
}

type config struct {
	URL   string `json:"url"`
	Token string `json:"token"`
	Modo  string `json:"modo"`
}

var (
	cfg      config
	paused   atomic.Bool
	modoVoz  atomic.Bool
	down     = map[uint32]bool{} // only touched on the UI thread
	events   = make(chan uint32, 16)
	hwnd     uintptr
	hIconOn  uintptr
	hIconOff uintptr
	lastMu   sync.Mutex
	lastMsg  = "listo"
)

func u16(s string) *uint16 { p, _ := syscall.UTF16PtrFromString(s); return p }

// ---- key layout ----

// Every key sits in the loud band of the actuators (measured 2026-12-07:
// 850-1350 Hz loudest, a dead zone at 220-500 Hz): G major from G5 (784 Hz)
// to B6 (1976 Hz), on both pads. Each row starts one step higher.
var scale = []int{79, 81, 83, 84, 86, 88, 90, 91, 93, 95} // G5 A5 B5 C6 D6 E6 F#6 G6 A6 B6

type keyInfo struct {
	nota int
	name string
}

var layout = map[uint32]keyInfo{}

func init() {
	rows := []struct {
		keys string
		off  int
	}{
		{"ZXCVBNM", 0},
		{"ASDFGHJKL", 1},
		{"QWERTYUIOP", 2},
		{"1234567890", 3},
	}
	for _, r := range rows {
		for i, c := range r.keys {
			layout[uint32(c)] = keyInfo{scale[min(r.off+i, len(scale)-1)], strings.ToLower(string(c))}
		}
	}
	extra := map[uint32]keyInfo{
		0x20: {79, "espacio"},
		0x0D: {86, "enter"},
		0x08: {55, "borrar"}, // G3: low, shakes the whole chassis
		0x09: {81, "tab"},
		0x1B: {84, "escape"},
		0xBC: {88, "coma"},
		0xBE: {91, "punto"},
		0xBD: {93, "guion"},
		0xC0: {90, "eñe"}, // VK_OEM_3 is Ñ on a Spanish layout
	}
	for k, v := range extra {
		layout[k] = v
	}
}

// ---- keyboard hook ----

func pressed(vk uintptr) bool {
	r, _, _ := getAsyncKeyState.Call(vk)
	return r&0x8000 != 0
}

func hook(nCode int, wParam uintptr, lParam uintptr) uintptr {
	if nCode == 0 {
		k := (*kbdllhookstruct)(unsafe.Pointer(lParam))
		switch wParam {
		case wmKeyDown, wmSysKeyDown:
			if k.Flags&llkhfInject == 0 && !down[k.VkCode] {
				down[k.VkCode] = true
				if pressed(vkControl) && pressed(vkMenu) {
					switch k.VkCode {
					case 'K':
						postMessage.Call(hwnd, wmCommand, idPausa, 0)
					case 'M':
						next := uintptr(idDecir)
						if modoVoz.Load() {
							next = idNota
						}
						postMessage.Call(hwnd, wmCommand, next, 0)
					case 'Q':
						postMessage.Call(hwnd, wmCommand, idSalir, 0)
					}
				} else if !paused.Load() {
					select {
					case events <- k.VkCode:
					default: // Deck busy: drop rather than lag behind the fingers
					}
				}
			}
		case wmKeyUp, wmSysKeyUp:
			delete(down, k.VkCode)
		}
	}
	r, _, _ := callNextHookEx.Call(0, uintptr(nCode), wParam, lParam)
	return r
}

// ---- sender ----

var client = &http.Client{Timeout: 3 * time.Second}

func post(path string, body any) error {
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", strings.TrimRight(cfg.URL, "/")+"/api/v1/"+path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+cfg.Token)
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		var e struct{ Error string }
		json.NewDecoder(resp.Body).Decode(&e)
		return fmt.Errorf("%d %s", resp.StatusCode, e.Error)
	}
	return nil
}

func setLast(s string) {
	lastMu.Lock()
	lastMsg = s
	lastMu.Unlock()
	postMessage.Call(hwnd, wmRefresh, 0, 0)
}

func sender() {
	for vk := range events {
		ki, ok := layout[vk]
		if !ok {
			continue // modifiers, arrows, F-keys...
		}
		var err error
		t0 := time.Now()
		if modoVoz.Load() {
			err = post("decir", map[string]any{"texto": ki.name, "vel": 180})
		} else {
			err = post("nota", map[string]any{"nota": ki.nota, "ms": 250, "etiqueta": "tecla " + strings.ToUpper(ki.name)})
		}
		if err != nil {
			setLast("ERROR " + err.Error())
		} else {
			setLast(fmt.Sprintf("ok · %d ms", time.Since(t0).Milliseconds()))
		}
	}
}

// ---- tray ----

// loadIcon picks the 16x16 image out of an .ico file.
func loadIcon(ico []byte) uintptr {
	off, _, _ := lookupIconID.Call(uintptr(unsafe.Pointer(&ico[0])), 1, 16, 16, 0)
	if off == 0 || int(off) >= len(ico) {
		return 0
	}
	n := int(binary.LittleEndian.Uint16(ico[4:6]))
	size := len(ico) - int(off)
	for i := 0; i < n; i++ {
		e := ico[6+16*i:]
		if int(binary.LittleEndian.Uint32(e[12:16])) == int(off) {
			size = int(binary.LittleEndian.Uint32(e[8:12]))
		}
	}
	h, _, _ := createIconFromRes.Call(uintptr(unsafe.Pointer(&ico[off])), uintptr(size), 1, 0x00030000, 16, 16, 0)
	return h
}

func trayData() *notifyIconData {
	nid := &notifyIconData{Wnd: hwnd, ID: 1, Flags: nifMessage | nifIcon | nifTip, CallbackMessage: wmTray}
	nid.Size = uint32(unsafe.Sizeof(*nid))
	nid.Icon = hIconOn
	estado := "activo"
	if paused.Load() {
		nid.Icon, estado = hIconOff, "en pausa"
	}
	modo := "nota"
	if modoVoz.Load() {
		modo = "decir"
	}
	lastMu.Lock()
	tip := fmt.Sprintf("%s · %s · modo %s\n%s", appTitulo, estado, modo, lastMsg)
	lastMu.Unlock()
	t, _ := syscall.UTF16FromString(tip)
	copy(nid.Tip[:len(nid.Tip)-1], t)
	return nid
}

func trayUpdate(op uintptr) { shellNotifyIcon.Call(op, uintptr(unsafe.Pointer(trayData()))) }

func openRun() (uintptr, bool) {
	var k uintptr
	r, _, _ := regOpenKeyEx.Call(hkcu, uintptr(unsafe.Pointer(u16(runKey))), 0, keyAll, uintptr(unsafe.Pointer(&k)))
	return k, r == 0
}

func autostart() bool {
	k, ok := openRun()
	if !ok {
		return false
	}
	defer regCloseKey.Call(k)
	r, _, _ := regQueryValueEx.Call(k, uintptr(unsafe.Pointer(u16(runValue))), 0, 0, 0, 0)
	return r == 0
}

func setAutostart(on bool) {
	k, ok := openRun()
	if !ok {
		return
	}
	defer regCloseKey.Call(k)
	if !on {
		regDeleteValue.Call(k, uintptr(unsafe.Pointer(u16(runValue))))
		return
	}
	exe, _ := os.Executable()
	v, _ := syscall.UTF16FromString(`"` + exe + `"`)
	regSetValueEx.Call(k, uintptr(unsafe.Pointer(u16(runValue))), 0, regSz, uintptr(unsafe.Pointer(&v[0])), uintptr(len(v)*2))
}

func showMenu() {
	m, _, _ := createPopupMenu.Call()
	defer destroyMenu.Call(m)
	add := func(flags uintptr, id uintptr, text string) {
		appendMenu.Call(m, flags, id, uintptr(unsafe.Pointer(u16(text))))
	}
	chk := func(b bool) uintptr {
		if b {
			return mfChecked
		}
		return 0
	}
	lastMu.Lock()
	info := lastMsg
	lastMu.Unlock()
	add(mfString|mfGrayed, 0, appTitulo+" · "+info)
	add(mfSeparator, 0, "")
	if paused.Load() {
		add(mfString, idPausa, "Reanudar\tCtrl+Alt+K")
	} else {
		add(mfString, idPausa, "Pausar\tCtrl+Alt+K")
	}
	add(mfString|chk(!modoVoz.Load()), idNota, "Modo nota (piano)\tCtrl+Alt+M")
	add(mfString|chk(modoVoz.Load()), idDecir, "Modo decir (voz)")
	add(mfSeparator, 0, "")
	add(mfString, idPanel, "Abrir el panel del Deck")
	add(mfString|chk(autostart()), idInicio, "Iniciar con Windows")
	add(mfSeparator, 0, "")
	add(mfString, idSalir, "Salir\tCtrl+Alt+Q")

	var pt struct{ X, Y int32 }
	getCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	setForegroundWindow.Call(hwnd)
	id, _, _ := trackPopupMenu.Call(m, tpmRightButton|tpmReturnCmd, uintptr(pt.X), uintptr(pt.Y), 0, hwnd, 0)
	if id != 0 {
		command(id)
	}
}

func command(id uintptr) {
	switch id {
	case idPausa:
		paused.Store(!paused.Load())
		if paused.Load() {
			go post("detener", map[string]any{})
		}
	case idNota:
		modoVoz.Store(false)
	case idDecir:
		modoVoz.Store(true)
	case idPanel:
		shellExecute.Call(0, uintptr(unsafe.Pointer(u16("open"))), uintptr(unsafe.Pointer(u16(cfg.URL))), 0, 0, 1)
	case idInicio:
		setAutostart(!autostart())
	case idSalir:
		trayUpdate(nimDelete)
		post("detener", map[string]any{})
		postQuitMessage.Call(0)
		return
	}
	trayUpdate(nimModify)
}

func wndProc(h uintptr, msg uint32, wParam, lParam uintptr) uintptr {
	switch msg {
	case wmTray:
		switch lParam & 0xFFFF {
		case wmLButtonUp:
			command(idPausa)
		case wmRButtonUp:
			showMenu()
		}
		return 0
	case wmCommand:
		command(wParam & 0xFFFF)
		return 0
	case wmRefresh:
		trayUpdate(nimModify)
		return 0
	case wmDestroy:
		trayUpdate(nimDelete)
		postQuitMessage.Call(0)
		return 0
	}
	r, _, _ := defWindowProc.Call(h, uintptr(msg), wParam, lParam)
	return r
}

func fatal(text string) {
	messageBox.Call(0, uintptr(unsafe.Pointer(u16(text))), uintptr(unsafe.Pointer(u16(appTitulo))), 0x10)
	os.Exit(1)
}

func main() {
	exe, _ := os.Executable()
	path := filepath.Join(filepath.Dir(exe), "teclado-deck.json")
	b, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(b, &cfg)
	}
	if err != nil || cfg.URL == "" || cfg.Token == "" {
		fatal("Falta " + path + "\ncon {\"url\":\"http://IP-DEL-DECK:8484\",\"token\":\"hx_...\",\"modo\":\"nota\"}")
	}
	modoVoz.Store(cfg.Modo == "decir")

	// window, tray and hook all live on this thread and its message loop
	runtime.LockOSThread()
	inst, _, _ := getModuleHandle.Call(0)
	hIconOn, hIconOff = loadIcon(icoActivo), loadIcon(icoPausa)
	wc := wndClassEx{WndProc: syscall.NewCallback(wndProc), Instance: inst, ClassName: u16("TecladoDeckTray")}
	wc.Size = uint32(unsafe.Sizeof(wc))
	registerClassEx.Call(uintptr(unsafe.Pointer(&wc)))
	hwnd, _, _ = createWindowEx.Call(0, uintptr(unsafe.Pointer(wc.ClassName)), uintptr(unsafe.Pointer(u16(appTitulo))),
		0, 0, 0, 0, 0, 0, 0, inst, 0)
	if hwnd == 0 {
		fatal("no pude crear la ventana de la bandeja")
	}
	trayUpdate(nimAdd)

	if h, _, err := setWindowsHookEx.Call(whKeyboardLL, syscall.NewCallback(hook), inst, 0); h == 0 {
		trayUpdate(nimDelete)
		fatal("no pude instalar el hook de teclado: " + err.Error())
	}
	go sender()

	var m msgT
	for {
		r, _, _ := getMessage.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if r == 0 || int32(r) == -1 {
			break
		}
		translateMessage.Call(uintptr(unsafe.Pointer(&m)))
		dispatchMessage.Call(uintptr(unsafe.Pointer(&m)))
	}
}
