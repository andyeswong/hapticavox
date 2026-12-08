// Package haptic drives the Steam Deck trackpad actuators through hidraw.
//
// The Deck controller (Valve 28de:1205) exposes a vendor HID interface
// (interface 2, usage page 0xFFFF) that accepts 64-byte feature reports.
// Command 0xEA plays a tone on one actuator:
//
//	[0]   0xEA       haptic command
//	[1]   length     (left 0, the firmware accepts it)
//	[2]   side       0 = left, 1 = right (checked by hand on a Deck LCD)
//	[3]   0x03       tone
//	[4]   intensity  (unused here)
//	[5]   gain       int8 dB, 0 = normal maximum, -128 (0x80) = silence
//	[6:8] freq       uint16 little-endian, Hz
//	[8:10] duration  uint16 little-endian, ms (0x7FFF = hold)
package haptic

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"
)

type Side byte

const (
	Left  Side = 0
	Right Side = 1
)

func (s Side) String() string {
	if s == Left {
		return "L"
	}
	return "R"
}

const (
	reportLen = 64
	cmdHaptic = 0xEA
	typeTone  = 0x03
	Hold      = 0x7FFF
	Silence   = -128
	// MaxGain is the firmware's normal maximum; we never go above it.
	MaxGain = 0
)

type Device struct {
	f    *os.File
	Path string
}

// Find locates the vendor hidraw node of the Deck controller (interface 1.2).
func Find() (string, error) {
	nodes, _ := filepath.Glob("/sys/class/hidraw/hidraw*")
	for _, n := range nodes {
		ue, err := os.ReadFile(filepath.Join(n, "device", "uevent"))
		if err != nil || !strings.Contains(strings.ToUpper(string(ue)), "000028DE:00001205") {
			continue
		}
		real, err := filepath.EvalSymlinks(filepath.Join(n, "device"))
		if err != nil {
			continue
		}
		// .../3-3:1.2/0003:28DE:1205.0003 -> parent ends in ":1.2"
		if strings.HasSuffix(filepath.Dir(real), ":1.2") {
			return "/dev/" + filepath.Base(n), nil
		}
	}
	return "", errors.New("steam deck controller (28de:1205, interface 2) not found")
}

func Open() (*Device, error) {
	p, err := Find()
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(p, os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	return &Device{f: f, Path: p}, nil
}

func (d *Device) Close() error { return d.f.Close() }

// hidiocsfeature = _IOWR('H', 0x06, len)
func hidiocsfeature(n int) uintptr {
	return uintptr(3<<30 | n<<16 | 'H'<<8 | 0x06)
}

func (d *Device) sendFeature(report []byte) error {
	// hidraw wants the report number first; this interface has none, so 0.
	buf := make([]byte, 1+reportLen)
	copy(buf[1:], report)
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, d.f.Fd(), hidiocsfeature(len(buf)), uintptr(unsafe.Pointer(&buf[0])))
	if errno != 0 {
		return fmt.Errorf("HIDIOCSFEATURE: %w", errno)
	}
	return nil
}

// Tone plays freq Hz on one actuator at gain dB for durMs (Hold = until changed).
func (d *Device) Tone(s Side, freq float64, gain int, durMs int) error {
	if gain > MaxGain {
		gain = MaxGain
	}
	if gain < Silence {
		gain = Silence
	}
	if freq < 0 {
		freq = 0
	}
	if freq > 65535 {
		freq = 65535
	}
	if durMs < 0 || durMs > Hold {
		durMs = Hold
	}
	r := make([]byte, reportLen)
	r[0] = cmdHaptic
	r[2] = byte(s)
	r[3] = typeTone
	r[5] = byte(int8(gain))
	binary.LittleEndian.PutUint16(r[6:8], uint16(freq+0.5))
	binary.LittleEndian.PutUint16(r[8:10], uint16(durMs))
	return d.sendFeature(r)
}

// Stop silences one actuator.
func (d *Device) Stop(s Side) error {
	r := make([]byte, reportLen)
	r[0] = cmdHaptic
	r[2] = byte(s)
	r[3] = typeTone
	r[5] = 0x80
	r[9] = 0x80
	return d.sendFeature(r)
}

func (d *Device) StopAll() {
	_ = d.Stop(Left)
	_ = d.Stop(Right)
}
