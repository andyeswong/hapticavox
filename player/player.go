// Package player turns a MIDI song into two monophonic lines (one per
// trackpad actuator) and plays them in real time.
//
// Arrangement ("skyline"): at every instant the highest sounding note goes to
// the right actuator (melody) and the lowest to the left (bass). Each line is
// transposed by whole octaves towards the range where the actuators are loud
// (measured 2026-12-07: 850-1350 Hz loudest; nothing real above ~2037 Hz
// because the firmware synthesises at ~4075 Hz and folds higher tones back).
package player

import (
	"context"
	"math"
	"sort"
	"time"

	"deckhaptics/haptic"
	"deckhaptics/midi"
)

const (
	MaxHz = 2000.0 // above this the firmware aliases
	MinHz = 100.0
	// gap inserted when the same key is struck again, so it is heard twice
	retrigger = 25 * time.Millisecond
	// actuator hold margin: if we die mid-note the tone still ends soon
	holdMargin = 150 * time.Millisecond
)

type Options struct {
	MelodyHz  float64 // octave target for the melody line (default 1100)
	BassHz    float64 // octave target for the bass line (default 600)
	Transpose *int    // fixed semitones for both lines, overrides the targets
	Gain      int     // dB, <= 0
	Mono      bool    // melody only, on both actuators
	Swap      bool    // melody left, bass right
	Channels  map[int]bool
}

type Cmd struct {
	At   time.Duration
	Side haptic.Side
	Hz   float64 // 0 = stop
	Dur  time.Duration
	Key  int
}

type Plan struct {
	Cmds           []Cmd
	Len            time.Duration
	ShiftMelody    int
	ShiftBass      int
	MelodyNotes    int
	BassNotes      int
	SkippedDrums   int
	FoldedOctaves  int
	MelodyChannels []int
}

func KeyHz(k int) float64 { return 440 * math.Pow(2, float64(k-69)/12) }

type seg struct {
	start, end time.Duration
	key, id    int
}

func Arrange(s *midi.Song, o Options) *Plan {
	if o.MelodyHz == 0 {
		o.MelodyHz = 1100
	}
	if o.BassHz == 0 {
		o.BassHz = 600
	}
	p := &Plan{Len: s.Len}

	var notes []midi.Note
	for _, n := range s.Notes {
		if n.Channel == 9 {
			p.SkippedDrums++
			continue
		}
		if o.Channels != nil && !o.Channels[n.Channel] {
			continue
		}
		if n.End > n.Start {
			notes = append(notes, n)
		}
	}

	// Split instruments into a melody group and a bass group: sort channels by
	// median key and cut at the widest gap. With a single channel every note is
	// in both groups and the plain skyline applies (highest / lowest).
	melCh := splitChannels(notes)
	p.MelodyChannels = nil
	for ch := range melCh {
		p.MelodyChannels = append(p.MelodyChannels, ch)
	}
	sort.Ints(p.MelodyChannels)
	inMel := func(n midi.Note) bool { return melCh == nil || melCh[n.Channel] }
	inBas := func(n midi.Note) bool { return melCh == nil || !melCh[n.Channel] }

	// time slices between every start/end
	var bounds []time.Duration
	for _, n := range notes {
		bounds = append(bounds, n.Start, n.End)
	}
	sort.Slice(bounds, func(i, j int) bool { return bounds[i] < bounds[j] })
	bounds = uniq(bounds)

	var top, bot []seg
	add := func(line *[]seg, a, b time.Duration, key, id int) {
		l := *line
		if len(l) > 0 && l[len(l)-1].id == id && l[len(l)-1].end == a {
			l[len(l)-1].end = b
		} else {
			l = append(l, seg{a, b, key, id})
		}
		*line = l
	}
	// sweep with an active set; notes sorted by start
	sort.SliceStable(notes, func(i, j int) bool { return notes[i].Start < notes[j].Start })
	ni := 0
	active := map[int]midi.Note{}
	for bi := 0; bi+1 < len(bounds); bi++ {
		a, b := bounds[bi], bounds[bi+1]
		for id, n := range active {
			if n.End <= a {
				delete(active, id)
			}
		}
		for ni < len(notes) && notes[ni].Start <= a {
			if notes[ni].End > a {
				active[ni] = notes[ni]
			}
			ni++
		}
		if len(active) == 0 {
			continue
		}
		hiID, loID := -1, -1
		for id, n := range active {
			if inMel(n) && (hiID < 0 || n.Key > active[hiID].Key || (n.Key == active[hiID].Key && id > hiID)) {
				hiID = id
			}
			if inBas(n) && (loID < 0 || n.Key < active[loID].Key || (n.Key == active[loID].Key && id < loID)) {
				loID = id
			}
		}
		if hiID >= 0 {
			add(&top, a, b, active[hiID].Key, hiID)
		}
		if loID >= 0 && loID != hiID && (melCh != nil || active[loID].Key != active[hiID].Key) {
			add(&bot, a, b, active[loID].Key, loID)
		}
	}

	shift := func(line []seg, target float64) int {
		if o.Transpose != nil {
			return *o.Transpose
		}
		med := weightedMedianKey(line)
		if med < 0 {
			return 0
		}
		tk := 69 + 12*math.Log2(target/440)
		return int(math.Round((tk-float64(med))/12)) * 12
	}
	p.ShiftMelody = shift(top, o.MelodyHz)
	p.ShiftBass = shift(bot, o.BassHz)
	p.MelodyNotes, p.BassNotes = len(top), len(bot)

	melSide, basSide := haptic.Right, haptic.Left
	if o.Swap {
		melSide, basSide = basSide, melSide
	}
	p.Cmds = append(p.Cmds, p.line(top, p.ShiftMelody, melSide)...)
	if o.Mono {
		p.Cmds = append(p.Cmds, p.line(top, p.ShiftMelody, basSide)...)
	} else {
		p.Cmds = append(p.Cmds, p.line(bot, p.ShiftBass, basSide)...)
	}
	sort.SliceStable(p.Cmds, func(i, j int) bool { return p.Cmds[i].At < p.Cmds[j].At })
	return p
}

func (p *Plan) line(l []seg, shift int, side haptic.Side) []Cmd {
	var out []Cmd
	var prevEnd time.Duration = -1
	prevKey := -1
	for _, s := range l {
		k := s.key + shift
		for KeyHz(k) > MaxHz {
			k -= 12
			p.FoldedOctaves++
		}
		for KeyHz(k) < MinHz {
			k += 12
			p.FoldedOctaves++
		}
		start := s.start
		if prevEnd == s.start && prevKey == k && s.end-s.start > 2*retrigger {
			// same pitch struck again with no rest: cut briefly so it is heard
			out = append(out, Cmd{At: start, Side: side, Hz: 0})
			start += retrigger
		}
		out = append(out, Cmd{At: start, Side: side, Hz: KeyHz(k), Dur: s.end - start + holdMargin, Key: k})
		// stop at the end unless the next segment starts right there
		out = append(out, Cmd{At: s.end, Side: side, Hz: 0})
		prevEnd, prevKey = s.end, k
	}
	// drop a stop that coincides with the next note on the same side
	var clean []Cmd
	for i, c := range out {
		if c.Hz == 0 && i+1 < len(out) && out[i+1].At == c.At && out[i+1].Hz > 0 {
			continue
		}
		clean = append(clean, c)
	}
	return clean
}

// splitChannels returns the set of melody channels, or nil when the song has
// a single pitched channel.
func splitChannels(notes []midi.Note) map[int]bool {
	keys := map[int][]int{}
	for _, n := range notes {
		keys[n.Channel] = append(keys[n.Channel], n.Key)
	}
	if len(keys) < 2 {
		return nil
	}
	type cm struct{ ch, med int }
	var v []cm
	for ch, k := range keys {
		sort.Ints(k)
		v = append(v, cm{ch, k[len(k)/2]})
	}
	sort.Slice(v, func(i, j int) bool { return v[i].med < v[j].med })
	cut, gap := 1, -1
	for i := 1; i < len(v); i++ {
		if g := v[i].med - v[i-1].med; g > gap {
			cut, gap = i, g
		}
	}
	if gap < 5 { // all instruments in the same register: plain skyline
		return nil
	}
	mel := map[int]bool{}
	for _, x := range v[cut:] {
		mel[x.ch] = true
	}
	return mel
}

func weightedMedianKey(l []seg) int {
	if len(l) == 0 {
		return -1
	}
	type kw struct {
		k int
		w time.Duration
	}
	var v []kw
	var tot time.Duration
	for _, s := range l {
		v = append(v, kw{s.key, s.end - s.start})
		tot += s.end - s.start
	}
	sort.Slice(v, func(i, j int) bool { return v[i].k < v[j].k })
	var acc time.Duration
	for _, x := range v {
		acc += x.w
		if acc*2 >= tot {
			return x.k
		}
	}
	return v[len(v)-1].k
}

func uniq(t []time.Duration) []time.Duration {
	out := t[:0]
	for i, x := range t {
		if i == 0 || x != t[i-1] {
			out = append(out, x)
		}
	}
	return out
}

// Play sends the plan to the device in real time. It returns when the song
// ends or ctx is cancelled; both actuators are silenced on return.
// onCmd, if set, is called after each command (for progress output).
func Play(ctx context.Context, d *haptic.Device, p *Plan, gain int, onCmd func(Cmd)) error {
	defer d.StopAll()
	start := time.Now()
	for _, c := range p.Cmds {
		if wait := c.At - time.Since(start); wait > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(wait):
			}
		} else if ctx.Err() != nil {
			return ctx.Err()
		}
		var err error
		if c.Hz == 0 {
			err = d.Stop(c.Side)
		} else {
			// The duration field is not verified yet (only 0x7FFF is proven),
			// so hold and rely on the explicit stop that follows each note.
			err = d.Tone(c.Side, c.Hz, gain, haptic.Hold)
		}
		if err != nil {
			return err
		}
		if onCmd != nil {
			onCmd(c)
		}
	}
	return nil
}
