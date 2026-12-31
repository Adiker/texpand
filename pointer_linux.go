package main

import (
	"encoding/binary"
	"io"
	"os"
	"runtime"
	"slices"
	"sync"
	"syscall"
	"unsafe"

	evdev "github.com/holoplot/go-evdev"
)

// A press can move the caret without a new KWin activation. Treat every
// such press as a boundary, without trying to identify the target field.
var pointerButtons = []evdev.EvCode{evdev.BTN_LEFT, evdev.BTN_RIGHT, evdev.BTN_MIDDLE, evdev.BTN_TOUCH}

func hasPointerButtons(codes []evdev.EvCode) bool {
	for _, code := range pointerButtons {
		if slices.Contains(codes, code) {
			return true
		}
	}
	return false
}

// Linux EVIOCSMASK (_IOW('E', 0x93, struct input_mask)) only affects
// this open file. Type zero masks event types. Keep EV_KEY, then only
// the buttons we need. No motion, coordinates, wheel or keyboard stream.
func setEventMask(f *os.File, typ evdev.EvType, codes ...evdev.EvCode) error {
	const setMask = 1<<30 | unsafe.Sizeof(evdev.InputMask{})<<16 | 'E'<<8 | 0x93
	var bitmap [(evdev.KEY_CNT + 63) / 64]uint64
	for _, code := range codes {
		bitmap[code/64] |= 1 << (code % 64)
	}
	var pin runtime.Pinner
	pin.Pin(&bitmap)
	defer pin.Unpin()
	m := evdev.InputMask{Type: uint32(typ), CodesSize: uint32(unsafe.Sizeof(bitmap)), CodesPtr: uint64(uintptr(unsafe.Pointer(&bitmap)))}
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), setMask, uintptr(unsafe.Pointer(&m)))
	if errno != 0 {
		return errno
	}
	return nil
}

type pointerMonitors struct {
	files     sync.Map // device path -> *os.File
	interrupt func()
}

// The main loop discovers devices at startup and on keyboard rescans.
// Unplugged devices return a read error and can be reopened on the next scan.
func (p *pointerMonitors) watch(paths []string) {
	for _, path := range paths {
		if _, ok := p.files.Load(path); ok {
			continue
		}
		f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			continue
		}
		if setEventMask(f, 0, evdev.EV_KEY) != nil || setEventMask(f, evdev.EV_KEY, pointerButtons...) != nil {
			// Do not fall back to reading an unfiltered device.
			f.Close()
			dbg("pointer event filtering unavailable")
			continue
		}
		p.files.Store(path, f)
		go func() {
			defer p.files.Delete(path)
			defer f.Close()
			readPointerButtons(f, p.interrupt)
		}()
	}
}

func (p *pointerMonitors) close() {
	p.files.Range(func(_, file any) bool {
		file.(*os.File).Close()
		return true
	})
}

func readPointerButtons(r io.Reader, interrupt func()) {
	var ev evdev.InputEvent
	for binary.Read(r, binary.NativeEndian, &ev) == nil {
		if (ev.Type == evdev.EV_KEY && ev.Value == 1 && slices.Contains(pointerButtons, ev.Code)) ||
			(ev.Type == evdev.EV_SYN && ev.Code == evdev.SYN_DROPPED) {
			interrupt()
		}
	}
}
