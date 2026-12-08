// hablar: says a phrase through the Steam Deck trackpad actuators.
//
//	hablar [-voz es-419] [-vel 140] [-info] "hola andres"
//	hablar -wav grabacion.wav
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"deckhaptics/haptic"
	"deckhaptics/voz"
)

func main() {
	vz := flag.String("voz", "es-419", "voz de espeak-ng")
	vel := flag.Int("vel", 140, "palabras por minuto")
	tono := flag.Int("tono", 0, "tono de espeak 1-99 (0 = el de la voz)")
	gain := flag.Int("gain", 0, "ajuste de volumen en dB (maximo 0)")
	wav := flag.String("wav", "", "analizar este WAV en vez de sintetizar")
	info := flag.Bool("info", false, "mostrar el analisis sin tocar")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var x []float64
	var rate int
	var err error
	if *wav != "" {
		b, e := os.ReadFile(*wav)
		if e != nil {
			fail(e)
		}
		x, rate, err = voz.ReadWAV(b)
	} else {
		if flag.NArg() == 0 {
			fmt.Fprintln(os.Stderr, `uso: hablar [flags] "texto"`)
			os.Exit(2)
		}
		x, rate, err = voz.Speak(ctx, strings.Join(flag.Args(), " "), voz.Options{Voice: *vz, Speed: *vel, Pitch: *tono})
	}
	if err != nil {
		fail(err)
	}
	fr := voz.Analyze(x, rate, min(*gain, 0))
	var nv, nf int
	for _, f := range fr {
		switch f.Kind {
		case 'v':
			nv++
		case 'f':
			nf++
		}
	}
	fmt.Printf("%d muestras a %d Hz, %d cuadros de 10 ms: %d con voz, %d sibilantes, %d silencio\n",
		len(x), rate, len(fr), nv, nf, len(fr)-nv-nf)
	if *info {
		for i, f := range fr {
			if i%5 == 0 && f.Kind != 0 {
				fmt.Printf("  %4d ms %c  F1 %4.0f Hz %3d dB   F2 %4.0f Hz %3d dB\n", i*10, f.Kind, f.F1, f.G1, f.F2, f.G2)
			}
		}
		return
	}

	d, err := haptic.Open()
	if err != nil {
		fail(err)
	}
	defer d.Close()
	if err := voz.Play(ctx, d, fr, nil); err != nil && err != context.Canceled {
		fail(err)
	}
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "error:", err)
	os.Exit(1)
}
