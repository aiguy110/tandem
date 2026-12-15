package browser

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/maphash"
	"image"
	"image/jpeg"
	"io"
	"log"
	"math"
	"net"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/xproto"
	"github.com/jezek/xgb/xtest"
)

func init() {
	// xgb logs connection chatter to stderr; failures surface as errors here.
	xgb.Logger = log.New(io.Discard, "", 0)
}

// displayDriver is implemented by drivers whose browsers render on a private
// X display the whole-screen view can show and drive.
type displayDriver interface {
	Display(id string) (display string, cookie []byte, ok bool)
}

// DisplaySurface is the browser_view surface showing a browser's entire
// private display, including Chrome's native dialogs and file pickers.
const DisplaySurface = "display"

// displayFrameInterval paces whole-display captures; unchanged frames are
// skipped, so an idle screen costs one capture and hash per tick.
const displayFrameInterval = 250 * time.Millisecond

// X core event types used with XTEST FakeInput.
const (
	xKeyPress      = 2
	xKeyRelease    = 3
	xButtonPress   = 4
	xButtonRelease = 5
	xMotionNotify  = 6
)

// Keysyms of the modifiers synthesized around a key.
const (
	keysymShiftL   = 0xffe1
	keysymControlL = 0xffe3
	keysymAltL     = 0xffe9
)

// wheelStep is the delta that makes one X scroll-button click. Browsers
// report a mouse wheel notch as roughly 100 pixels; smaller trackpad deltas
// accumulate until they reach it.
const wheelStep = 50

var namedKeysyms = map[string]xproto.Keysym{
	"Enter": 0xff0d, "Tab": 0xff09, "Backspace": 0xff08, "Escape": 0xff1b, "Delete": 0xffff,
	"Home": 0xff50, "ArrowLeft": 0xff51, "ArrowUp": 0xff52, "ArrowRight": 0xff53, "ArrowDown": 0xff54,
	"PageUp": 0xff55, "PageDown": 0xff56, "End": 0xff57, "Insert": 0xff63, "ContextMenu": 0xff67,
	"F1": 0xffbe, "F2": 0xffbf, "F3": 0xffc0, "F4": 0xffc1, "F5": 0xffc2, "F6": 0xffc3,
	"F7": 0xffc4, "F8": 0xffc5, "F9": 0xffc6, "F10": 0xffc7, "F11": 0xffc8, "F12": 0xffc9,
}

// keysymForKey maps a DOM KeyboardEvent.key to an X keysym. Modifier keys
// return false: modifiers are synthesized from each key's bitmask instead, so
// a lost keyup can never leave one stuck.
func keysymForKey(key string) (xproto.Keysym, bool) {
	if sym, ok := namedKeysyms[key]; ok {
		return sym, true
	}
	r := []rune(key)
	if len(r) != 1 || !unicode.IsPrint(r[0]) {
		return 0, false
	}
	return keysymForRune(r[0]), true
}

func keysymForRune(r rune) xproto.Keysym {
	if r == '\n' || r == '\r' {
		return 0xff0d
	}
	if (r >= 0x20 && r <= 0x7e) || (r >= 0xa0 && r <= 0xff) {
		return xproto.Keysym(r)
	}
	return xproto.Keysym(0x01000000 | r)
}

// xDisplay is one authorized client connection to a browser's private X
// server, used both to capture the screen and to inject input via XTEST.
type xDisplay struct {
	display string
	cookie  []byte
	conn    *xgb.Conn
	root    xproto.Window
	width   uint16
	height  uint16
	lsb     bool

	mu        sync.Mutex
	minKey    xproto.Keycode
	perCode   int
	keysyms   []xproto.Keysym
	spare     xproto.Keycode // keycode remapped on demand for unmapped keysyms
	pressed   map[string]xproto.Keycode
	wheelX    float64
	wheelY    float64
	hashSeed  maphash.Seed
	lastHash  uint64
	lastFrame *ScreencastFrame
}

func dialXDisplay(display string, cookie []byte) (*xDisplay, error) {
	number, _, _ := strings.Cut(strings.TrimPrefix(display, ":"), ".")
	if number == "" {
		return nil, fmt.Errorf("invalid X display %q", display)
	}
	// Prefer the Linux abstract socket, as libxcb does: another X server
	// probing for a free display with -displayfd unlinks and rebinds the
	// socket file of one already in use, but cannot take its abstract name.
	path := "/tmp/.X11-unix/X" + number
	netConn, err := net.DialTimeout("unix", "@"+path, 3*time.Second)
	if err != nil {
		if netConn, err = net.DialTimeout("unix", path, 3*time.Second); err != nil {
			return nil, err
		}
	}
	conn, err := xgb.NewConnNetWithCookieHex(netConn, hex.EncodeToString(cookie))
	if err != nil {
		_ = netConn.Close()
		return nil, fmt.Errorf("connect to X display %s: %w", display, err)
	}
	x := &xDisplay{display: display, cookie: cookie, conn: conn, pressed: make(map[string]xproto.Keycode), hashSeed: maphash.MakeSeed()}
	if err := x.init(); err != nil {
		conn.Close()
		return nil, err
	}
	return x, nil
}

func (x *xDisplay) init() error {
	if err := xtest.Init(x.conn); err != nil {
		return fmt.Errorf("X display %s lacks XTEST: %w", x.display, err)
	}
	setup := xproto.Setup(x.conn)
	if len(setup.Roots) == 0 {
		return errors.New("X display has no screens")
	}
	screen := setup.Roots[0]
	x.root, x.width, x.height = screen.Root, screen.WidthInPixels, screen.HeightInPixels
	x.lsb = setup.ImageByteOrder == xproto.ImageOrderLSBFirst
	bpp := 0
	for _, format := range setup.PixmapFormats {
		if format.Depth == screen.RootDepth {
			bpp = int(format.BitsPerPixel)
		}
	}
	if screen.RootDepth != 24 || bpp != 32 {
		return fmt.Errorf("unsupported X display format: depth %d, %d bits per pixel", screen.RootDepth, bpp)
	}
	x.minKey = setup.MinKeycode
	count := int(setup.MaxKeycode) - int(setup.MinKeycode) + 1
	mapping, err := xproto.GetKeyboardMapping(x.conn, setup.MinKeycode, byte(count)).Reply()
	if err != nil {
		return fmt.Errorf("read X keyboard mapping: %w", err)
	}
	x.perCode, x.keysyms = int(mapping.KeysymsPerKeycode), mapping.Keysyms
	// The highest keycode with no symbols is borrowed for characters the
	// keymap lacks (non-Latin text typed into a file name, for example).
	for code := count - 1; code >= 0; code-- {
		empty := true
		for _, sym := range x.keysyms[code*x.perCode : (code+1)*x.perCode] {
			empty = empty && sym == 0
		}
		if empty {
			x.spare = xproto.Keycode(code) + x.minKey
			break
		}
	}
	return nil
}

func (x *xDisplay) Close() { x.conn.Close() }

// serves reports whether x is connected to display as authorized by cookie;
// a relaunched browser may reuse a display number with a new server.
func (x *xDisplay) serves(display string, cookie []byte) bool {
	return x != nil && x.display == display && bytes.Equal(x.cookie, cookie)
}

// capture grabs the root window. It returns nil when the screen is unchanged
// since the previous capture.
func (x *xDisplay) capture() (*ScreencastFrame, error) {
	reply, err := xproto.GetImage(x.conn, xproto.ImageFormatZPixmap, xproto.Drawable(x.root), 0, 0, x.width, x.height, math.MaxUint32).Reply()
	if err != nil {
		return nil, err
	}
	pix := reply.Data
	if len(pix) < int(x.width)*int(x.height)*4 {
		return nil, fmt.Errorf("short X image: %d bytes", len(pix))
	}
	sum := maphash.Bytes(x.hashSeed, pix)
	x.mu.Lock()
	unchanged := x.lastFrame != nil && sum == x.lastHash
	x.mu.Unlock()
	if unchanged {
		return nil, nil
	}
	// Convert the 32-bit TrueColor pixels in place to RGBA.
	for i := 0; i+3 < len(pix); i += 4 {
		if x.lsb {
			pix[i], pix[i+2] = pix[i+2], pix[i]
		} else {
			pix[i], pix[i+1], pix[i+2] = pix[i+1], pix[i+2], pix[i+3]
		}
		pix[i+3] = 0xff
	}
	img := &image.RGBA{Pix: pix, Stride: int(x.width) * 4, Rect: image.Rect(0, 0, int(x.width), int(x.height))}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 75}); err != nil {
		return nil, err
	}
	frame := &ScreencastFrame{
		DataB64: base64.StdEncoding.EncodeToString(buf.Bytes()),
		Meta: ScreencastMetadata{
			DeviceWidth:  float64(x.width),
			DeviceHeight: float64(x.height),
			Timestamp:    float64(time.Now().UnixMilli()) / 1000,
		},
	}
	x.mu.Lock()
	x.lastHash, x.lastFrame = sum, frame
	x.mu.Unlock()
	return frame, nil
}

// latest returns the most recent captured frame, if any.
func (x *xDisplay) latest() *ScreencastFrame {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.lastFrame
}

func (x *xDisplay) fake(kind byte, detail byte, px, py int16) {
	xtest.FakeInput(x.conn, kind, detail, 0, x.root, px, py, 0)
}

func (x *xDisplay) point(event BrowserInputEvent) (int16, int16) {
	clamp := func(v float64, limit uint16) int16 {
		return int16(math.Max(0, math.Min(math.Round(v), float64(limit)-1)))
	}
	return clamp(event.X, x.width), clamp(event.Y, x.height)
}

func xButton(name string) byte {
	switch name {
	case "middle":
		return 2
	case "right":
		return 3
	}
	return 1
}

// Input injects one normalized pane event into the display.
func (x *xDisplay) Input(event BrowserInputEvent) error {
	x.mu.Lock()
	defer x.mu.Unlock()
	switch event.Kind {
	case "mousemove":
		px, py := x.point(event)
		x.fake(xMotionNotify, 0, px, py)
	case "mousedown", "mouseup", "click":
		px, py := x.point(event)
		x.fake(xMotionNotify, 0, px, py)
		button := xButton(event.Button)
		if event.Kind != "mouseup" {
			x.fake(xButtonPress, button, 0, 0)
		}
		if event.Kind != "mousedown" {
			x.fake(xButtonRelease, button, 0, 0)
		}
	case "wheel":
		px, py := x.point(event)
		x.fake(xMotionNotify, 0, px, py)
		x.wheelX += event.DeltaX
		x.wheelY += event.DeltaY
		x.scroll(&x.wheelY, 4, 5)
		x.scroll(&x.wheelX, 6, 7)
	case "keydown":
		return x.keyDown(event)
	case "keyup":
		id := event.Code + "\x00" + event.Key
		if code, ok := x.pressed[id]; ok {
			delete(x.pressed, id)
			x.fake(xKeyRelease, byte(code), 0, 0)
		}
	case "text":
		for _, r := range event.Text {
			if err := x.tap(keysymForRune(r), 0); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("browser input kind %q is not supported on the whole screen", event.Kind)
	}
	return x.sync()
}

// scroll turns an accumulated wheel delta into X scroll-button clicks.
func (x *xDisplay) scroll(acc *float64, negative, positive byte) {
	for clicks := 0; math.Abs(*acc) >= wheelStep && clicks < 10; clicks++ {
		button := positive
		if *acc < 0 {
			button = negative
			*acc += wheelStep
		} else {
			*acc -= wheelStep
		}
		x.fake(xButtonPress, button, 0, 0)
		x.fake(xButtonRelease, button, 0, 0)
	}
	if math.Abs(*acc) >= wheelStep {
		*acc = 0
	}
}

func (x *xDisplay) keyDown(event BrowserInputEvent) error {
	sym, ok := keysymForKey(event.Key)
	if !ok {
		return nil
	}
	code, shift, err := x.keycode(sym)
	if err != nil {
		return err
	}
	mods := keyModifiers(event.Modifiers)
	// A character key already reflects Shift (and AltGr) in its key value; a
	// typed character carries no shortcut modifiers.
	if _, named := namedKeysyms[event.Key]; !named {
		mods &^= 8
		if event.Text != "" {
			mods = 0
		}
	}
	held := x.modifierCodes(mods, shift)
	for _, mod := range held {
		x.fake(xKeyPress, byte(mod), 0, 0)
	}
	x.fake(xKeyPress, byte(code), 0, 0)
	for i := len(held) - 1; i >= 0; i-- {
		x.fake(xKeyRelease, byte(held[i]), 0, 0)
	}
	x.pressed[event.Code+"\x00"+event.Key] = code
	return x.sync()
}

// tap presses and releases a keysym with the given CDP modifier bitmask.
func (x *xDisplay) tap(sym xproto.Keysym, mods int) error {
	code, shift, err := x.keycode(sym)
	if err != nil {
		return err
	}
	held := x.modifierCodes(mods, shift)
	for _, mod := range held {
		x.fake(xKeyPress, byte(mod), 0, 0)
	}
	x.fake(xKeyPress, byte(code), 0, 0)
	x.fake(xKeyRelease, byte(code), 0, 0)
	for i := len(held) - 1; i >= 0; i-- {
		x.fake(xKeyRelease, byte(held[i]), 0, 0)
	}
	return nil
}

func (x *xDisplay) modifierCodes(mods int, shift bool) []xproto.Keycode {
	var codes []xproto.Keycode
	add := func(sym xproto.Keysym) {
		if code, _, err := x.keycode(sym); err == nil {
			codes = append(codes, code)
		}
	}
	if mods&modCtrl != 0 {
		add(keysymControlL)
	}
	if mods&1 != 0 {
		add(keysymAltL)
	}
	if shift || mods&8 != 0 {
		add(keysymShiftL)
	}
	return codes
}

// keycode finds the key producing sym and whether Shift selects it. A keysym
// the keymap lacks is bound to the spare keycode.
func (x *xDisplay) keycode(sym xproto.Keysym) (xproto.Keycode, bool, error) {
	if code, shift, ok := lookupKeycode(x.keysyms, x.perCode, x.minKey, sym); ok {
		return code, shift, nil
	}
	if x.spare == 0 {
		return 0, false, fmt.Errorf("no X keycode for keysym %#x", uint32(sym))
	}
	syms := make([]xproto.Keysym, x.perCode)
	for i := range syms {
		syms[i] = sym
	}
	if err := xproto.ChangeKeyboardMappingChecked(x.conn, 1, x.spare, byte(x.perCode), syms).Check(); err != nil {
		return 0, false, fmt.Errorf("remap X keycode: %w", err)
	}
	start := int(x.spare-x.minKey) * x.perCode
	copy(x.keysyms[start:start+x.perCode], syms)
	return x.spare, false, nil
}

func lookupKeycode(keysyms []xproto.Keysym, perCode int, minKey xproto.Keycode, sym xproto.Keysym) (xproto.Keycode, bool, bool) {
	if perCode == 0 {
		return 0, false, false
	}
	for column := 0; column < 2 && column < perCode; column++ {
		for i := column; i < len(keysyms); i += perCode {
			if keysyms[i] == sym {
				return minKey + xproto.Keycode(i/perCode), column == 1, true
			}
		}
	}
	return 0, false, false
}

// sync waits for the server to process queued requests, so injection errors
// and ordering against later captures are observed.
func (x *xDisplay) sync() error {
	_, err := xproto.GetInputFocus(x.conn).Reply()
	return err
}
