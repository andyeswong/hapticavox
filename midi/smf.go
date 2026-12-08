// Package midi reads Standard MIDI Files into a flat list of notes with
// absolute times. Only what the player needs: note on/off and tempo.
package midi

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"time"
)

type Note struct {
	Start, End time.Duration
	Key        int // MIDI note number, 60 = middle C
	Vel        int
	Channel    int // 0-15; 9 is percussion
	Track      int
}

type Song struct {
	Notes []Note
	Len   time.Duration
}

type rawEvent struct {
	tick    uint64
	order   int // stable order inside a tick
	track   int
	kind    byte // 0x80 off, 0x90 on, 0xFF tempo
	channel int
	key     int
	vel     int
	tempo   uint32 // microseconds per quarter note
}

func Load(path string) (*Song, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(b)
}

func Parse(b []byte) (*Song, error) {
	r := bytes.NewReader(b)
	id, body, err := chunk(r)
	if err != nil || id != "MThd" || len(body) < 6 {
		return nil, errors.New("not a MIDI file (no MThd)")
	}
	ntrk := int(binary.BigEndian.Uint16(body[2:4]))
	div := binary.BigEndian.Uint16(body[4:6])
	if div&0x8000 != 0 {
		return nil, errors.New("SMPTE time division not supported")
	}
	ppq := uint64(div)

	var evs []rawEvent
	order := 0
	for t := 0; t < ntrk; t++ {
		id, body, err := chunk(r)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if id != "MTrk" {
			t--
			continue
		}
		te, err := track(body, t, &order)
		if err != nil {
			return nil, fmt.Errorf("track %d: %w", t, err)
		}
		evs = append(evs, te...)
	}
	sort.SliceStable(evs, func(i, j int) bool {
		if evs[i].tick != evs[j].tick {
			return evs[i].tick < evs[j].tick
		}
		// tempo first, then note-offs before note-ons at the same tick
		pri := func(e rawEvent) int {
			switch e.kind {
			case 0xFF:
				return 0
			case 0x80:
				return 1
			}
			return 2
		}
		if pri(evs[i]) != pri(evs[j]) {
			return pri(evs[i]) < pri(evs[j])
		}
		return evs[i].order < evs[j].order
	})

	// ticks -> time, honouring tempo changes
	tempo := uint64(500000)
	var lastTick uint64
	var now time.Duration
	at := func(tick uint64) time.Duration {
		return now + time.Duration((tick-lastTick)*tempo/ppq)*time.Microsecond
	}
	type key struct{ ch, k int }
	open := map[key][]int{} // indexes into notes, FIFO per key
	s := &Song{}
	for _, e := range evs {
		t := at(e.tick)
		switch e.kind {
		case 0xFF:
			now, lastTick, tempo = t, e.tick, uint64(e.tempo)
		case 0x90:
			s.Notes = append(s.Notes, Note{Start: t, End: -1, Key: e.key, Vel: e.vel, Channel: e.channel, Track: e.track})
			k := key{e.channel, e.key}
			open[k] = append(open[k], len(s.Notes)-1)
		case 0x80:
			k := key{e.channel, e.key}
			if q := open[k]; len(q) > 0 {
				s.Notes[q[0]].End = t
				open[k] = q[1:]
			}
		}
		if t > s.Len {
			s.Len = t
		}
	}
	for i := range s.Notes {
		if s.Notes[i].End < 0 {
			s.Notes[i].End = s.Len
		}
	}
	return s, nil
}

func chunk(r *bytes.Reader) (string, []byte, error) {
	var hdr [8]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return "", nil, io.EOF
	}
	n := binary.BigEndian.Uint32(hdr[4:])
	if int64(n) > int64(r.Len()) {
		n = uint32(r.Len())
	}
	body := make([]byte, n)
	_, err := io.ReadFull(r, body)
	return string(hdr[:4]), body, err
}

func vlq(r *bufio.Reader) (uint64, error) {
	var v uint64
	for i := 0; i < 4; i++ {
		c, err := r.ReadByte()
		if err != nil {
			return 0, err
		}
		v = v<<7 | uint64(c&0x7F)
		if c&0x80 == 0 {
			return v, nil
		}
	}
	return v, nil
}

func track(body []byte, tn int, order *int) ([]rawEvent, error) {
	r := bufio.NewReader(bytes.NewReader(body))
	var out []rawEvent
	var tick uint64
	var status byte
	for {
		d, err := vlq(r)
		if err != nil {
			return out, nil
		}
		tick += d
		c, err := r.ReadByte()
		if err != nil {
			return out, nil
		}
		if c&0x80 != 0 {
			if c < 0xF0 {
				status = c
			}
		} else {
			// running status: c is the first data byte
			r.UnreadByte()
			c = status
		}
		switch {
		case c == 0xFF:
			typ, _ := r.ReadByte()
			n, _ := vlq(r)
			data := make([]byte, n)
			io.ReadFull(r, data)
			if typ == 0x51 && n == 3 {
				out = append(out, rawEvent{tick: tick, order: *order, track: tn, kind: 0xFF,
					tempo: uint32(data[0])<<16 | uint32(data[1])<<8 | uint32(data[2])})
				*order++
			}
			if typ == 0x2F {
				return out, nil
			}
		case c == 0xF0 || c == 0xF7:
			n, _ := vlq(r)
			r.Discard(int(n))
		case c >= 0x80 && c < 0xF0:
			hi, ch := c&0xF0, int(c&0x0F)
			a, _ := r.ReadByte()
			var b byte
			if hi != 0xC0 && hi != 0xD0 {
				b, _ = r.ReadByte()
			}
			switch {
			case hi == 0x90 && b > 0:
				out = append(out, rawEvent{tick: tick, order: *order, track: tn, kind: 0x90, channel: ch, key: int(a), vel: int(b)})
			case hi == 0x80 || (hi == 0x90 && b == 0):
				out = append(out, rawEvent{tick: tick, order: *order, track: tn, kind: 0x80, channel: ch, key: int(a)})
			}
			*order++
		default:
			return out, fmt.Errorf("unexpected byte 0x%02x", c)
		}
	}
}
