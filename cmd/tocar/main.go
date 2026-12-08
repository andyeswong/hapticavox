// tocar: plays a MIDI file on the Steam Deck trackpad actuators.
//
//	tocar [-info] [-gain 0] [-t N] [-mono] [-swap] [-canales 0,1,3] cancion.mid
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"deckhaptics/haptic"
	"deckhaptics/midi"
	"deckhaptics/player"
)

var names = []string{"C", "C#", "D", "D#", "E", "F", "F#", "G", "G#", "A", "A#", "B"}

func keyName(k int) string { return fmt.Sprintf("%s%d", names[k%12], k/12-1) }

func main() {
	info := flag.Bool("info", false, "solo mostrar el analisis, no tocar")
	gain := flag.Int("gain", 0, "ganancia en dB (maximo 0)")
	tr := flag.String("t", "auto", "transposicion en semitonos para las dos voces, o auto")
	mono := flag.Bool("mono", false, "solo melodia, en los dos motores")
	swap := flag.Bool("swap", false, "melodia en el izquierdo, bajo en el derecho")
	canales := flag.String("canales", "", "solo estos canales MIDI (0-15), separados por coma")
	melHz := flag.Float64("melodia", 1100, "frecuencia objetivo de la melodia")
	bajoHz := flag.Float64("bajo", 600, "frecuencia objetivo del bajo")
	flag.Parse()
	if flag.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "uso: tocar [flags] cancion.mid")
		os.Exit(2)
	}

	song, err := midi.Load(flag.Arg(0))
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	o := player.Options{MelodyHz: *melHz, BassHz: *bajoHz, Gain: *gain, Mono: *mono, Swap: *swap}
	if *tr != "auto" {
		n, err := strconv.Atoi(*tr)
		if err != nil {
			fmt.Fprintln(os.Stderr, "-t: numero o auto")
			os.Exit(2)
		}
		o.Transpose = &n
	}
	if *canales != "" {
		o.Channels = map[int]bool{}
		for _, c := range strings.Split(*canales, ",") {
			n, _ := strconv.Atoi(strings.TrimSpace(c))
			o.Channels[n] = true
		}
	}

	// channel summary
	type cs struct{ n, lo, hi int }
	chs := map[int]*cs{}
	for _, n := range song.Notes {
		c := chs[n.Channel]
		if c == nil {
			c = &cs{lo: 127}
			chs[n.Channel] = c
		}
		c.n++
		c.lo, c.hi = min(c.lo, n.Key), max(c.hi, n.Key)
	}
	var ids []int
	for id := range chs {
		ids = append(ids, id)
	}
	sort.Ints(ids)
	fmt.Printf("%s: %d notas, %s\n", flag.Arg(0), len(song.Notes), song.Len.Round(time.Second))
	for _, id := range ids {
		c := chs[id]
		tag := ""
		if id == 9 {
			tag = " (percusion, se omite)"
		}
		fmt.Printf("  canal %2d: %4d notas, %s a %s%s\n", id, c.n, keyName(c.lo), keyName(c.hi), tag)
	}

	p := player.Arrange(song, o)
	fmt.Printf("canales de melodia: %v (vacio = reparto por altura)\n", p.MelodyChannels)
	fmt.Printf("melodia: %d tramos, %+d semitonos | bajo: %d tramos, %+d semitonos | octavas plegadas: %d | %d comandos\n",
		p.MelodyNotes, p.ShiftMelody, p.BassNotes, p.ShiftBass, p.FoldedOctaves, len(p.Cmds))
	if *info {
		return
	}

	d, err := haptic.Open()
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	defer d.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	cur := map[haptic.Side]string{haptic.Left: "--", haptic.Right: "--"}
	err = player.Play(ctx, d, p, *gain, func(c player.Cmd) {
		if c.Hz == 0 {
			cur[c.Side] = "--"
		} else {
			cur[c.Side] = keyName(c.Key)
		}
		fmt.Printf("\r  IZQ %-4s  DER %-4s  ", cur[haptic.Left], cur[haptic.Right])
	})
	fmt.Println()
	if err != nil && err != context.Canceled {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}
