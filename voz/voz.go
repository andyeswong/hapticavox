// Package voz turns speech into two tones per 10 ms frame, one per actuator:
// the first formant (F1) on the left and the second (F2) on the right, the
// same idea nospeaker uses on the MacBook trackpad, but with one resonance per
// motor so neither has to split its strength.
//
// Pipeline: espeak-ng -> 16-bit WAV -> per frame: energy, voicing, LPC
// envelope -> strongest peak in the F1 band and in the F2 band.
// F2 is clamped below 2 kHz: the Deck's haptic firmware synthesises at
// ~4075 Hz and anything higher folds back to a wrong pitch.
package voz

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os/exec"
	"sort"
	"time"

	"deckhaptics/haptic"
)

const (
	Hop    = 10 * time.Millisecond
	f2Max  = 1990.0
	floorD = -38.0 // frames quieter than this (dB below the loudest) are silent
	quietG = -8.0  // gain of the quietest frame still played: the pads are weak, so speech is levelled
)

type Frame struct {
	F1, F2 float64 // Hz; 0 = silent on that side
	G1, G2 int     // dB for the actuator, <= 0
	Kind   byte    // 'v' voiced, 'f' fricative, ' ' silence
}

type Options struct {
	Voice string // espeak-ng voice, default es-419
	Speed int    // words per minute, default 140
	Pitch int    // espeak pitch 0-99
	Gain  int    // overall gain offset in dB (<= 0)
}

// Speak runs espeak-ng and returns mono samples and their rate.
func Speak(ctx context.Context, text string, o Options) ([]float64, int, error) {
	if o.Voice == "" {
		o.Voice = "es-419"
	}
	if o.Speed == 0 {
		o.Speed = 140
	}
	args := []string{"-v", o.Voice, "-s", fmt.Sprint(o.Speed), "--stdout"}
	if o.Pitch > 0 {
		args = append(args, "-p", fmt.Sprint(o.Pitch))
	}
	args = append(args, "--", text)
	out, err := exec.CommandContext(ctx, "espeak-ng", args...).Output()
	if err != nil {
		return nil, 0, fmt.Errorf("espeak-ng: %w", err)
	}
	return ReadWAV(out)
}

// ReadWAV decodes a PCM 16-bit WAV (mono or the first channel).
func ReadWAV(b []byte) ([]float64, int, error) {
	if len(b) < 12 || string(b[:4]) != "RIFF" || string(b[8:12]) != "WAVE" {
		return nil, 0, errors.New("not a WAV")
	}
	var rate, ch, bits int
	p := 12
	for p+8 <= len(b) {
		id, n := string(b[p:p+4]), int(binary.LittleEndian.Uint32(b[p+4:p+8]))
		body := b[p+8:]
		if n > len(body) || n < 0 || n == 0x7FFFFFFF || n == -1 {
			n = len(body) // espeak writes an "unknown" size when streaming
		}
		switch id {
		case "fmt ":
			ch = int(binary.LittleEndian.Uint16(body[2:4]))
			rate = int(binary.LittleEndian.Uint32(body[4:8]))
			bits = int(binary.LittleEndian.Uint16(body[14:16]))
		case "data":
			if bits != 16 || ch < 1 {
				return nil, 0, fmt.Errorf("unsupported WAV: %d bits, %d channels", bits, ch)
			}
			var s []float64
			r := bytes.NewReader(body[:n-n%(2*ch)])
			v := make([]int16, ch)
			for binary.Read(r, binary.LittleEndian, v) == nil {
				s = append(s, float64(v[0])/32768)
			}
			return s, rate, nil
		}
		p += 8 + n + n%2
	}
	return nil, 0, errors.New("WAV without data")
}

// Analyze computes one Frame per Hop.
func Analyze(x []float64, rate int, gain int) []Frame {
	hop := rate * int(Hop/time.Millisecond) / 1000
	win := rate * 25 / 1000
	order := 2 + rate/1000
	if order > 24 {
		order = 24
	}
	// pre-emphasis flattens the spectral tilt so F2 is not drowned by F1
	pe := make([]float64, len(x))
	for i := range x {
		if i == 0 {
			pe[i] = x[i]
		} else {
			pe[i] = x[i] - 0.97*x[i-1]
		}
	}
	ham := make([]float64, win)
	for i := range ham {
		ham[i] = 0.54 - 0.46*math.Cos(2*math.Pi*float64(i)/float64(win-1))
	}

	type raw struct {
		db, f1, f2, p1, p2, zcr, vc float64
	}
	var rs []raw
	maxDB := -200.0
	for start := 0; start+win <= len(x); start += hop {
		seg := make([]float64, win)
		var e float64
		var zc int
		for i := 0; i < win; i++ {
			seg[i] = pe[start+i] * ham[i]
			e += x[start+i] * x[start+i]
			if i > 0 && (x[start+i] >= 0) != (x[start+i-1] >= 0) {
				zc++
			}
		}
		db := 10 * math.Log10(e/float64(win)+1e-12)
		if db > maxDB {
			maxDB = db
		}
		r := raw{db: db, zcr: float64(zc) / float64(win) * float64(rate) / 2, vc: voicing(x[start:start+win], rate)}
		if a := lpc(seg, order); a != nil {
			r.f1, r.p1, r.f2, r.p2 = formants(a, rate)
		}
		rs = append(rs, r)
	}

	// One shouted syllable must not push the rest of the phrase down: levels are
	// measured from a typically loud frame, and whatever is louder is simply at full.
	var heard []float64
	for _, r := range rs {
		if r.f1 != 0 && r.db-maxDB >= floorD {
			heard = append(heard, r.db)
		}
	}
	ref := maxDB
	if len(heard) > 0 {
		sort.Float64s(heard)
		ref = heard[len(heard)*7/10]
	}

	fr := make([]Frame, len(rs))
	for i, r := range rs {
		rel := r.db - maxDB
		if rel < floorD || r.f1 == 0 {
			continue
		}
		// map the loudness range down to floorD onto actuator gain [quietG, 0]
		lvl := int(math.Round(math.Min(r.db-ref, 0)*quietG/floorD)) + gain
		switch {
		case r.vc > 0.35:
			fr[i].Kind = 'v'
			fr[i].F1, fr[i].G1 = r.f1, clampGain(lvl)
			// F2 is usually weaker than F1; keep it within 5 dB so it stays audible
			d := math.Max(r.p2-r.p1, -5)
			fr[i].F2, fr[i].G2 = math.Min(r.f2, f2Max), clampGain(lvl+int(math.Round(d)))
		case r.zcr > 1800:
			// hiss (s, f, j): a burst of high tone on the right only
			fr[i].Kind = 'f'
			fr[i].F2, fr[i].G2 = 1900, clampGain(lvl-4)
		default:
			// weak unvoiced or transition: keep the envelope, quieter
			fr[i].Kind = 'v'
			fr[i].F1, fr[i].G1 = r.f1, clampGain(lvl-5)
			fr[i].F2, fr[i].G2 = math.Min(r.f2, f2Max), clampGain(lvl-5)
		}
	}
	smooth(fr)
	return fr
}

func clampGain(g int) int { return max(min(g, haptic.MaxGain), -40) }

// median of 3 on formant tracks removes single-frame jumps
func smooth(fr []Frame) {
	m3 := func(a, b, c float64) float64 {
		v := []float64{a, b, c}
		sort.Float64s(v)
		return v[1]
	}
	f1 := make([]float64, len(fr))
	f2 := make([]float64, len(fr))
	for i := range fr {
		f1[i], f2[i] = fr[i].F1, fr[i].F2
	}
	for i := 1; i+1 < len(fr); i++ {
		if fr[i].F1 > 0 && fr[i-1].F1 > 0 && fr[i+1].F1 > 0 {
			fr[i].F1 = m3(f1[i-1], f1[i], f1[i+1])
		}
		if fr[i].Kind == 'v' && fr[i-1].F2 > 0 && fr[i+1].F2 > 0 {
			fr[i].F2 = m3(f2[i-1], f2[i], f2[i+1])
		}
	}
}

// voicing: normalised autocorrelation peak for pitch 70-400 Hz.
func voicing(s []float64, rate int) float64 {
	var e0 float64
	for _, v := range s {
		e0 += v * v
	}
	if e0 == 0 {
		return 0
	}
	best := 0.0
	for lag := rate / 400; lag <= rate/70 && lag < len(s); lag++ {
		var c, e1 float64
		for i := 0; i+lag < len(s); i++ {
			c += s[i] * s[i+lag]
			e1 += s[i+lag] * s[i+lag]
		}
		if v := c / math.Sqrt(e0*e1+1e-12); v > best {
			best = v
		}
	}
	return best
}

// lpc by autocorrelation + Levinson-Durbin; returns a[0..p] with a[0] = 1.
func lpc(s []float64, p int) []float64 {
	r := make([]float64, p+1)
	for k := 0; k <= p; k++ {
		for i := 0; i+k < len(s); i++ {
			r[k] += s[i] * s[i+k]
		}
	}
	if r[0] <= 1e-10 {
		return nil
	}
	r[0] *= 1.0001 // a touch of white noise keeps it stable
	a := make([]float64, p+1)
	a[0] = 1
	e := r[0]
	for i := 1; i <= p; i++ {
		acc := r[i]
		for j := 1; j < i; j++ {
			acc += a[j] * r[i-j]
		}
		k := -acc / e
		prev := append([]float64(nil), a...)
		for j := 1; j < i; j++ {
			a[j] = prev[j] + k*prev[i-j]
		}
		a[i] = k
		e *= 1 - k*k
		if e <= 0 {
			return nil
		}
	}
	return a
}

// formants returns the two lowest significant peaks of the LPC envelope
// 1/|A| between 200 and 2600 Hz (F1 below 1000 Hz). A peak counts if it is
// within 25 dB of the strongest one; that skips ripples.
func formants(a []float64, rate int) (f1, p1, f2, p2 float64) {
	type pk struct{ f, db float64 }
	var pks []pk
	prev, prev2, prevF := -1e9, -1e9, 0.0
	maxDB := -1e9
	for f := 200.0; f <= 2600; f += 10 {
		w := 2 * math.Pi * f / float64(rate)
		var re, im float64
		for k, ak := range a {
			re += ak * math.Cos(w*float64(k))
			im -= ak * math.Sin(w*float64(k))
		}
		db := -10 * math.Log10(re*re+im*im+1e-18)
		if prev > prev2 && prev >= db && prevF > 200 {
			pks = append(pks, pk{prevF, prev})
			maxDB = math.Max(maxDB, prev)
		}
		prev2, prev, prevF = prev, db, f
	}
	var keep []pk
	for _, p := range pks {
		if p.db > maxDB-25 {
			keep = append(keep, p)
		}
	}
	if len(keep) == 0 || keep[0].f > 1000 {
		return 0, 0, 0, 0
	}
	f1, p1 = keep[0].f, keep[0].db
	if len(keep) > 1 {
		f2, p2 = keep[1].f, keep[1].db
	} else {
		f2, p2 = math.Min(f1*2.2, f2Max), p1-12
	}
	return
}

// Play sends the frames to the actuators, skipping redundant updates.
func Play(ctx context.Context, d *haptic.Device, fr []Frame, onFrame func(int, Frame)) error {
	defer d.StopAll()
	type st struct {
		hz float64
		g  int
	}
	last := map[haptic.Side]st{haptic.Left: {-1, 0}, haptic.Right: {-1, 0}}
	send := func(s haptic.Side, hz float64, g int) error {
		l := last[s]
		if hz == 0 {
			if l.hz == 0 {
				return nil
			}
			last[s] = st{0, 0}
			return d.Stop(s)
		}
		if l.hz > 0 && math.Abs(hz-l.hz) < l.hz*0.01 && g == l.g {
			return nil
		}
		last[s] = st{hz, g}
		return d.Tone(s, hz, g, haptic.Hold)
	}
	start := time.Now()
	for i, f := range fr {
		if wait := time.Duration(i)*Hop - time.Since(start); wait > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(wait):
			}
		}
		if err := send(haptic.Left, f.F1, f.G1); err != nil {
			return err
		}
		if err := send(haptic.Right, f.F2, f.G2); err != nil {
			return err
		}
		if onFrame != nil {
			onFrame(i, f)
		}
	}
	return nil
}
