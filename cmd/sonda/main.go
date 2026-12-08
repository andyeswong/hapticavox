// sonda: measures what the Steam Deck trackpad actuators can do.
//
//	sonda lados                       side 0 then side 1, to tell which is which
//	sonda tono   -lado 0 -hz 440 -ms 1000 -gain 0
//	sonda barrido -lado 0 -desde 100 -hasta 4000 -nota 180ms
//	sonda rapido -lado 0 -paso 10ms -seg 3       vibrato updated every paso
//	sonda duracion -lado 0 -ms 150               one report with a finite duration, no stop
package main

import (
	"flag"
	"fmt"
	"math"
	"os"
	"os/signal"
	"syscall"
	"time"

	"deckhaptics/haptic"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "uso: sonda lados|tono|barrido|rapido|duracion [flags]")
		os.Exit(2)
	}
	cmd, args := os.Args[1], os.Args[2:]
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	lado := fs.Int("lado", 0, "actuador: 0 o 1")
	hz := fs.Float64("hz", 440, "frecuencia")
	ms := fs.Int("ms", 1000, "duracion en ms")
	gain := fs.Int("gain", -6, "ganancia en dB (0 = maximo normal)")
	desde := fs.Float64("desde", 100, "barrido: frecuencia inicial")
	hasta := fs.Float64("hasta", 4000, "barrido: frecuencia final")
	nota := fs.Duration("nota", 180*time.Millisecond, "barrido: tiempo por semitono")
	paso := fs.Duration("paso", 10*time.Millisecond, "rapido: intervalo entre cambios")
	seg := fs.Float64("seg", 3, "rapido: segundos")
	fs.Parse(args)

	d, err := haptic.Open()
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	defer d.Close()
	fmt.Println("dispositivo:", d.Path)

	// Never leave an actuator humming: stop on Ctrl-C and on exit.
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	go func() { <-sig; d.StopAll(); fmt.Println("\ndetenido"); os.Exit(130) }()
	defer d.StopAll()

	side := haptic.Side(*lado)
	must := func(err error) {
		if err != nil {
			d.StopAll()
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
	}

	switch cmd {
	case "lados":
		for _, s := range []haptic.Side{0, 1} {
			fmt.Printf("lado %d: 660 Hz, 1 s\n", s)
			must(d.Tone(s, 660, *gain, haptic.Hold))
			time.Sleep(time.Second)
			must(d.Stop(s))
			time.Sleep(600 * time.Millisecond)
		}

	case "tono":
		fmt.Printf("lado %d: %.0f Hz, %d ms, %d dB\n", side, *hz, *ms, *gain)
		must(d.Tone(side, *hz, *gain, haptic.Hold))
		time.Sleep(time.Duration(*ms) * time.Millisecond)

	case "barrido":
		n := int(math.Round(12 * math.Log2(*hasta / *desde)))
		for i := 0; i <= n; i++ {
			f := *desde * math.Pow(2, float64(i)/12)
			fmt.Printf("\r%5.0f Hz  (%d/%d)   ", f, i, n)
			must(d.Tone(side, f, *gain, haptic.Hold))
			time.Sleep(*nota)
		}
		fmt.Println()

	case "rapido":
		// 600-1200 Hz vibrato at 3 Hz, resent every paso. If the actuator keeps up
		// it glides smoothly; if it lags, it sounds stepped or stuck.
		start := time.Now()
		var calls int
		var spent time.Duration
		var worst time.Duration
		tick := time.NewTicker(*paso)
		defer tick.Stop()
		for t := time.Since(start); t.Seconds() < *seg; t = time.Since(start) {
			f := 900 + 300*math.Sin(2*math.Pi*3*t.Seconds())
			t0 := time.Now()
			must(d.Tone(side, f, *gain, haptic.Hold))
			el := time.Since(t0)
			calls++
			spent += el
			if el > worst {
				worst = el
			}
			<-tick.C
		}
		fmt.Printf("paso %v: %d envios en %.1f s, ioctl medio %v, peor %v\n",
			*paso, calls, *seg, spent/time.Duration(calls), worst)

	case "duracion":
		fmt.Printf("lado %d: 660 Hz con duracion %d ms y SIN stop; espero 2 s\n", side, *ms)
		must(d.Tone(side, 660, *gain, *ms))
		time.Sleep(2 * time.Second)

	default:
		fmt.Fprintln(os.Stderr, "comando desconocido:", cmd)
		os.Exit(2)
	}
}
