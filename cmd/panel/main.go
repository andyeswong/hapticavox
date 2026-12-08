// panel: web page + HTTP API served from the Deck to drive the trackpad actuators.
//
//	panel -addr :8484 -midi ~/haptic/midi
//
// Everything that plays goes through one runner (a new request cuts the
// previous one) and one status record, so the page shows whatever is playing,
// whether it was started from the page or from the API.
package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"mime"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"deckhaptics/haptic"
	"deckhaptics/midi"
	"deckhaptics/player"
	"deckhaptics/voz"
)

//go:embed index.html
var page []byte

var midiDir string

// ---------- API token ----------
//
// Reading (status, song list) is open so the monitor works anywhere; anything
// that makes the actuators move needs "Authorization: Bearer <token>" (or
// ?token=). The first token can be created by anyone while none exists;
// replacing it requires the current one. It lives in a 0600 file.

type tokenStore struct {
	mu   sync.Mutex
	path string
	tok  string
}

func (t *tokenStore) load() {
	b, err := os.ReadFile(t.path)
	if err == nil {
		t.tok = strings.TrimSpace(string(b))
	}
}

func (t *tokenStore) exists() bool { t.mu.Lock(); defer t.mu.Unlock(); return t.tok != "" }

func (t *tokenStore) valid(got string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.tok != "" && subtle.ConstantTimeCompare([]byte(got), []byte(t.tok)) == 1
}

func (t *tokenStore) generate() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	tok := "hx_" + hex.EncodeToString(b)
	if err := os.MkdirAll(filepath.Dir(t.path), 0o700); err != nil {
		return "", err
	}
	if err := os.WriteFile(t.path, []byte(tok+"\n"), 0o600); err != nil {
		return "", err
	}
	t.mu.Lock()
	t.tok = tok
	t.mu.Unlock()
	return tok, nil
}

var tokens tokenStore

func requestToken(r *http.Request) string {
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		return strings.TrimSpace(strings.TrimPrefix(h, "Bearer "))
	}
	return r.URL.Query().Get("token")
}

// ---------- runner: one thing plays at a time ----------

type runner struct {
	mu     sync.Mutex
	d      *haptic.Device
	cancel context.CancelFunc
	done   chan struct{}
}

// run stops whatever is playing and starts fn in the background.
// The returned channel closes when fn ends.
func (p *runner) run(fn func(ctx context.Context, d *haptic.Device)) <-chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cancel != nil {
		p.cancel()
		<-p.done
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	p.cancel, p.done = cancel, done
	go func() {
		defer close(done)
		defer p.d.StopAll()
		defer st.clear()
		fn(ctx, p.d)
	}()
	return done
}

func (p *runner) stop() { <-p.run(func(context.Context, *haptic.Device) {}) }

func sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// ---------- status shown by the page ----------

type estado struct {
	Tipo   string  `json:"tipo"`   // midi | voz | latido | prueba | "" (idle)
	Titulo string  `json:"titulo"` // song name, spoken text, ...
	Origen string  `json:"origen"` // panel | api <ip>
	Pos    float64 `json:"pos"`    // seconds
	Len    float64 `json:"len"`    // seconds, 0 = open ended
	Izq    string  `json:"izq"`
	Der    string  `json:"der"`
}

type status struct {
	mu sync.Mutex
	e  estado
}

func (s *status) set(fn func(*estado)) { s.mu.Lock(); fn(&s.e); s.mu.Unlock() }
func (s *status) clear()               { s.set(func(e *estado) { *e = estado{} }) }
func (s *status) get() estado          { s.mu.Lock(); defer s.mu.Unlock(); return s.e }

var st status

// ---------- helpers ----------

var (
	safeName = regexp.MustCompile(`[^a-z0-9_-]+`)
	voiceRe  = regexp.MustCompile(`^[a-z]{2,3}(-[a-z0-9]{2,8})?(\+[a-z0-9]{1,12})?$`)
)

var noteNames = []string{"C", "C#", "D", "D#", "E", "F", "F#", "G", "G#", "A", "A#", "B"}

func keyName(k int) string { return fmt.Sprintf("%s%d", noteNames[k%12], k/12-1) }

func hzLabel(f float64) string {
	if f == 0 {
		return "--"
	}
	return fmt.Sprintf("%.0f", f)
}

func cleanName(s string) string {
	n := strings.Trim(safeName.ReplaceAllString(strings.ToLower(s), "-"), "-")
	if len(n) > 60 {
		n = n[:60]
	}
	return n
}

func origin(r *http.Request) string {
	if r.Header.Get("X-Origen") == "panel" {
		return "panel"
	}
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	return "api " + host
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]any{"ok": false, "error": msg})
}

func qInt(r *http.Request, k string, def int) int {
	if v, err := strconv.Atoi(r.URL.Query().Get(k)); err == nil {
		return v
	}
	return def
}

func qBool(r *http.Request, k string) bool {
	v := r.URL.Query().Get(k)
	return v == "1" || v == "true" || v == "si"
}

// started answers a play request; with ?esperar=1 it waits for the end.
func started(w http.ResponseWriter, r *http.Request, done <-chan struct{}, info map[string]any) {
	info["ok"] = true
	if qBool(r, "esperar") {
		select {
		case <-done:
			info["terminado"] = true
		case <-r.Context().Done():
			return
		}
	}
	writeJSON(w, 200, info)
}

// ---------- the things that play ----------

func playMidi(p *runner, title string, s *midi.Song, o player.Options, origen string) (<-chan struct{}, *player.Plan) {
	plan := player.Arrange(s, o)
	done := p.run(func(ctx context.Context, d *haptic.Device) {
		st.set(func(e *estado) {
			*e = estado{Tipo: "midi", Titulo: title, Origen: origen, Len: plan.Len.Seconds(), Izq: "--", Der: "--"}
		})
		start := time.Now()
		player.Play(ctx, d, plan, o.Gain, func(c player.Cmd) {
			st.set(func(e *estado) {
				e.Pos = time.Since(start).Seconds()
				n := "--"
				if c.Hz > 0 {
					n = keyName(c.Key)
				}
				if c.Side == haptic.Left {
					e.Izq = n
				} else {
					e.Der = n
				}
			})
		})
	})
	return done, plan
}

type vozReq struct {
	Texto string `json:"texto"`
	Voz   string `json:"voz"`
	Vel   int    `json:"vel"`
	Gain  int    `json:"gain"`
}

func playVoz(ctx context.Context, p *runner, q vozReq, origen string) (<-chan struct{}, float64, error) {
	q.Texto = strings.TrimSpace(q.Texto)
	if q.Texto == "" || len([]rune(q.Texto)) > 400 {
		return nil, 0, errors.New("texto vacio o de mas de 400 caracteres")
	}
	if !voiceRe.MatchString(q.Voz) {
		q.Voz = "es-419"
	}
	if q.Vel < 80 || q.Vel > 300 {
		q.Vel = 140
	}
	x, rate, err := voz.Speak(ctx, q.Texto, voz.Options{Voice: q.Voz, Speed: q.Vel})
	if err != nil {
		return nil, 0, err
	}
	fr := voz.Analyze(x, rate, min(q.Gain, 0))
	dur := float64(len(fr)) / 100
	done := p.run(func(ctx context.Context, d *haptic.Device) {
		st.set(func(e *estado) {
			*e = estado{Tipo: "voz", Titulo: q.Texto, Origen: origen, Len: dur, Izq: "--", Der: "--"}
		})
		voz.Play(ctx, d, fr, func(i int, f voz.Frame) {
			if i%3 != 0 {
				return
			}
			st.set(func(e *estado) {
				e.Pos = float64(i) / 100
				e.Izq, e.Der = hzLabel(f.F1), hzLabel(f.F2)
			})
		})
	})
	return done, dur, nil
}

type latidoReq struct {
	Bpm  int     `json:"bpm"`
	Hz   float64 `json:"hz"`
	Gain int     `json:"gain"`
	Seg  float64 `json:"seg"` // 0 = until stopped
}

func playLatido(p *runner, q latidoReq, origen string) <-chan struct{} {
	if q.Bpm < 30 || q.Bpm > 200 {
		q.Bpm = 70
	}
	if q.Hz < 40 || q.Hz > 400 {
		q.Hz = 150
	}
	if q.Seg < 0 || q.Seg > 3600 {
		q.Seg = 0
	}
	gain := min(q.Gain, haptic.MaxGain)
	beat := time.Minute / time.Duration(q.Bpm)
	return p.run(func(ctx context.Context, d *haptic.Device) {
		st.set(func(e *estado) {
			*e = estado{Tipo: "latido", Titulo: fmt.Sprintf("%d lpm", q.Bpm), Origen: origen, Len: q.Seg, Izq: "--", Der: "--"}
		})
		both := func(hz float64, g int) {
			d.Tone(haptic.Left, hz, g, haptic.Hold)
			d.Tone(haptic.Right, hz, g, haptic.Hold)
		}
		lbl := hzLabel(q.Hz)
		start := time.Now()
		next := start
		for q.Seg == 0 || time.Since(start).Seconds() < q.Seg {
			st.set(func(e *estado) { e.Pos = time.Since(start).Seconds(); e.Izq, e.Der = lbl, lbl })
			both(q.Hz, gain) // lub
			if !sleep(ctx, 90*time.Millisecond) {
				return
			}
			d.StopAll()
			st.set(func(e *estado) { e.Izq, e.Der = "--", "--" })
			if !sleep(ctx, 110*time.Millisecond) {
				return
			}
			both(q.Hz*1.15, gain-4) // dub: a little higher and softer
			if !sleep(ctx, 70*time.Millisecond) {
				return
			}
			d.StopAll()
			next = next.Add(beat)
			if !sleep(ctx, time.Until(next)) {
				return
			}
		}
	})
}

// readMidiBody accepts a raw MIDI body or a multipart form with field "archivo".
func readMidiBody(r *http.Request) ([]byte, string, error) {
	ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if ct == "multipart/form-data" {
		f, hdr, err := r.FormFile("archivo")
		if err != nil {
			return nil, "", errors.New(`falta el campo "archivo"`)
		}
		defer f.Close()
		b, err := io.ReadAll(f)
		return b, strings.TrimSuffix(hdr.Filename, filepath.Ext(hdr.Filename)), err
	}
	b, err := io.ReadAll(r.Body)
	return b, "", err
}

// ---------- main ----------

func main() {
	addr := flag.String("addr", ":8484", "listen address")
	flag.StringVar(&midiDir, "midi", "midi", "carpeta de canciones .mid")
	home, _ := os.UserHomeDir()
	flag.StringVar(&tokens.path, "token", filepath.Join(home, ".config", "hapticos", "token"), "archivo del token de la API")
	flag.Parse()
	tokens.load()
	ajustes.path = filepath.Join(filepath.Dir(tokens.path), "ajustes.json")
	ajustes.load()
	os.MkdirAll(midiDir, 0o755)

	d, err := haptic.Open()
	if err != nil {
		log.Fatal(err)
	}
	defer d.Close()
	d.StopAll()
	p := &runner{d: d}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(page)
	})

	// ---- token ----
	mux.HandleFunc("GET /api/v1/token", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"existe": tokens.exists(), "valido": tokens.valid(requestToken(r))})
	})
	mux.HandleFunc("POST /api/v1/token", func(w http.ResponseWriter, r *http.Request) {
		if tokens.exists() && !tokens.valid(requestToken(r)) {
			fail(w, 403, "ya hay un token; para cambiarlo manda el actual")
			return
		}
		tok, err := tokens.generate()
		if err != nil {
			fail(w, 500, err.Error())
			return
		}
		log.Printf("token nuevo generado desde %s", origin(r))
		writeJSON(w, 200, map[string]any{"ok": true, "token": tok})
	})

	// ---- status and library ----
	mux.HandleFunc("GET /api/v1/estado", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, struct {
			estado
			Pantalla bool `json:"pantalla"` // the Deck's screen shows messages
		}{st.get(), ajustes.get().Pantalla})
	})
	registerAjustes(mux)

	mux.HandleFunc("GET /api/v1/canciones", func(w http.ResponseWriter, r *http.Request) {
		type item struct {
			Nombre string  `json:"nombre"`
			Seg    float64 `json:"seg"`
		}
		out := []item{}
		files, _ := filepath.Glob(filepath.Join(midiDir, "*.mid"))
		sort.Strings(files)
		for _, f := range files {
			if s, err := midi.Load(f); err == nil {
				out = append(out, item{strings.TrimSuffix(filepath.Base(f), ".mid"), math.Round(s.Len.Seconds()*10) / 10})
			}
		}
		writeJSON(w, 200, out)
	})

	// save a MIDI into the library without playing it
	mux.HandleFunc("POST /api/v1/canciones", func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
		b, fname, err := readMidiBody(r)
		if err != nil {
			fail(w, 400, err.Error())
			return
		}
		if _, err := midi.Parse(b); err != nil {
			fail(w, 400, "no es un MIDI valido: "+err.Error())
			return
		}
		name := cleanName(r.URL.Query().Get("nombre"))
		if name == "" {
			name = cleanName(fname)
		}
		if name == "" {
			name = "cancion-" + time.Now().Format("150405")
		}
		if err := os.WriteFile(filepath.Join(midiDir, name+".mid"), b, 0o644); err != nil {
			fail(w, 500, err.Error())
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "nombre": name})
	})

	// ---- play ----
	mux.HandleFunc("POST /api/v1/tocar", func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			Nombre string `json:"nombre"`
			Gain   int    `json:"gain"`
			Mono   bool   `json:"mono"`
		}
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			fail(w, 400, "JSON invalido: "+err.Error())
			return
		}
		name := cleanName(q.Nombre)
		s, err := midi.Load(filepath.Join(midiDir, name+".mid"))
		if err != nil {
			fail(w, 404, "no existe la cancion "+strconv.Quote(q.Nombre))
			return
		}
		done, plan := playMidi(p, name, s, player.Options{Gain: min(q.Gain, 0), Mono: q.Mono}, origin(r))
		started(w, r, done, map[string]any{"tipo": "midi", "titulo": name, "duracion_s": math.Round(plan.Len.Seconds()*10) / 10})
	})

	mux.HandleFunc("POST /api/v1/midi", func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
		b, fname, err := readMidiBody(r)
		if err != nil {
			fail(w, 400, err.Error())
			return
		}
		s, err := midi.Parse(b)
		if err != nil {
			fail(w, 400, "no es un MIDI valido: "+err.Error())
			return
		}
		title := cleanName(r.URL.Query().Get("nombre"))
		if title == "" {
			title = cleanName(fname)
		}
		if title == "" {
			title = "midi-api"
		}
		info := map[string]any{"tipo": "midi", "titulo": title}
		if qBool(r, "guardar") {
			if err := os.WriteFile(filepath.Join(midiDir, title+".mid"), b, 0o644); err != nil {
				fail(w, 500, err.Error())
				return
			}
			info["guardada"] = true
		}
		o := player.Options{Gain: min(qInt(r, "gain", 0), 0), Mono: qBool(r, "mono")}
		done, plan := playMidi(p, title, s, o, origin(r))
		info["duracion_s"] = math.Round(plan.Len.Seconds()*10) / 10
		info["notas"] = len(s.Notes)
		started(w, r, done, info)
	})

	mux.HandleFunc("POST /api/v1/decir", func(w http.ResponseWriter, r *http.Request) {
		var q vozReq
		ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if ct == "application/json" {
			if err := json.NewDecoder(io.LimitReader(r.Body, 8<<10)).Decode(&q); err != nil {
				fail(w, 400, "JSON invalido: "+err.Error())
				return
			}
		} else {
			// plain text body; options in the query string
			b, _ := io.ReadAll(io.LimitReader(r.Body, 8<<10))
			q = vozReq{Texto: string(b), Voz: r.URL.Query().Get("voz"), Vel: qInt(r, "vel", 0), Gain: qInt(r, "gain", 0)}
		}
		done, dur, err := playVoz(r.Context(), p, q, origin(r))
		if err != nil {
			fail(w, 400, err.Error())
			return
		}
		started(w, r, done, map[string]any{"tipo": "voz", "titulo": strings.TrimSpace(q.Texto), "duracion_s": dur})
	})

	mux.HandleFunc("POST /api/v1/latido", func(w http.ResponseWriter, r *http.Request) {
		var q latidoReq
		if r.ContentLength != 0 {
			if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
				fail(w, 400, "JSON invalido: "+err.Error())
				return
			}
		}
		done := playLatido(p, q, origin(r))
		started(w, r, done, map[string]any{"tipo": "latido"})
	})

	mux.HandleFunc("POST /api/v1/detener", func(w http.ResponseWriter, r *http.Request) {
		p.stop()
		writeJSON(w, 200, map[string]any{"ok": true})
	})

	// one short note, for live input (keyboard, pads...): shows in the monitor as "nota"
	mux.HandleFunc("POST /api/v1/nota", func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			Nota     int     `json:"nota"` // MIDI key, 60 = C4
			Hz       float64 `json:"hz"`   // alternative to nota
			Ms       int     `json:"ms"`
			Lado     *int    `json:"lado"` // 0 izq, 1 der, ausente = los dos
			Gain     int     `json:"gain"`
			Etiqueta string  `json:"etiqueta"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&q); err != nil {
			fail(w, 400, "JSON invalido: "+err.Error())
			return
		}
		hz, label := q.Hz, hzLabel(q.Hz)
		if q.Nota > 0 {
			k := q.Nota
			for player.KeyHz(k) > player.MaxHz {
				k -= 12
			}
			for player.KeyHz(k) < player.MinHz {
				k += 12
			}
			hz, label = player.KeyHz(k), keyName(k)
		}
		if hz <= 0 || hz > player.MaxHz {
			fail(w, 400, "nota o hz fuera de rango (100-2000 Hz)")
			return
		}
		if q.Ms <= 0 || q.Ms > 3000 {
			q.Ms = 180
		}
		gain := min(q.Gain, haptic.MaxGain)
		sides := []haptic.Side{haptic.Left, haptic.Right}
		if q.Lado != nil {
			sides = []haptic.Side{haptic.Side(min(max(*q.Lado, 0), 1))}
		}
		title := strings.TrimSpace(q.Etiqueta)
		if len([]rune(title)) > 40 {
			title = string([]rune(title)[:40])
		}
		if title == "" {
			title = label
		}
		org := origin(r)
		done := p.run(func(ctx context.Context, d *haptic.Device) {
			st.set(func(e *estado) {
				*e = estado{Tipo: "nota", Titulo: title, Origen: org, Izq: "--", Der: "--"}
				for _, s := range sides {
					if s == haptic.Left {
						e.Izq = label
					} else {
						e.Der = label
					}
				}
			})
			for _, s := range sides {
				d.Tone(s, hz, gain, haptic.Hold)
			}
			sleep(ctx, time.Duration(q.Ms)*time.Millisecond)
		})
		started(w, r, done, map[string]any{"tipo": "nota", "titulo": title, "hz": math.Round(hz)})
	})

	// ---- lab tests (used by the page) ----
	type prueba struct {
		Lado  int     `json:"lado"`
		Hz    float64 `json:"hz"`
		Gain  int     `json:"gain"`
		Ms    int     `json:"ms"`
		Paso  int     `json:"paso"`
		Desde float64 `json:"desde"`
		Hasta float64 `json:"hasta"`
	}
	lab := func(name string, fn func(q prueba, ctx context.Context, d *haptic.Device)) {
		mux.HandleFunc("POST /api/v1/prueba/"+name, func(w http.ResponseWriter, r *http.Request) {
			q := prueba{Gain: -6}
			if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
				fail(w, 400, "JSON invalido: "+err.Error())
				return
			}
			q.Gain = min(q.Gain, haptic.MaxGain)
			if q.Lado != 1 {
				q.Lado = 0
			}
			org := origin(r)
			done := p.run(func(ctx context.Context, d *haptic.Device) {
				st.set(func(e *estado) { *e = estado{Tipo: "prueba", Titulo: name, Origen: org, Izq: "--", Der: "--"} })
				fn(q, ctx, d)
			})
			started(w, r, done, map[string]any{"tipo": "prueba", "titulo": name})
		})
	}
	show := func(side haptic.Side, f float64) {
		st.set(func(e *estado) {
			if side == haptic.Left {
				e.Izq = hzLabel(f)
			} else {
				e.Der = hzLabel(f)
			}
		})
	}
	lab("tono", func(q prueba, ctx context.Context, d *haptic.Device) {
		if q.Ms <= 0 || q.Ms > 10000 {
			q.Ms = 1000
		}
		if q.Hz <= 0 || q.Hz > player.MaxHz {
			q.Hz = 660
		}
		d.Tone(haptic.Side(q.Lado), q.Hz, q.Gain, haptic.Hold)
		show(haptic.Side(q.Lado), q.Hz)
		sleep(ctx, time.Duration(q.Ms)*time.Millisecond)
	})
	lab("ambos", func(q prueba, ctx context.Context, d *haptic.Device) {
		d.Tone(haptic.Left, 660, q.Gain, haptic.Hold)
		d.Tone(haptic.Right, 660, q.Gain, haptic.Hold)
		show(haptic.Left, 660)
		show(haptic.Right, 660)
		sleep(ctx, time.Second)
	})
	lab("barrido", func(q prueba, ctx context.Context, d *haptic.Device) {
		if q.Desde <= 0 {
			q.Desde = 100
		}
		if q.Hasta <= q.Desde || q.Hasta > player.MaxHz {
			q.Hasta = player.MaxHz
		}
		n := int(math.Round(12 * math.Log2(q.Hasta/q.Desde)))
		for i := 0; i <= n; i++ {
			f := q.Desde * math.Pow(2, float64(i)/12)
			d.Tone(haptic.Side(q.Lado), f, q.Gain, haptic.Hold)
			show(haptic.Side(q.Lado), f)
			if !sleep(ctx, 180*time.Millisecond) {
				return
			}
		}
	})
	lab("sirena", func(q prueba, ctx context.Context, d *haptic.Device) {
		if q.Paso < 2 || q.Paso > 500 {
			q.Paso = 10
		}
		start := time.Now()
		tick := time.NewTicker(time.Duration(q.Paso) * time.Millisecond)
		defer tick.Stop()
		for time.Since(start) < 3*time.Second {
			f := 900 + 300*math.Sin(2*math.Pi*3*time.Since(start).Seconds())
			d.Tone(haptic.Side(q.Lado), f, q.Gain, haptic.Hold)
			show(haptic.Side(q.Lado), f)
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
	})

	registerMCP(mux, p)

	// CORS: the API is meant to be called from other pages and agents on the LAN/tailnet.
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, X-Origen, Authorization")
		if r.Method == http.MethodOptions {
			w.WriteHeader(204)
			return
		}
		// every POST except the token route itself moves the actuators or writes files
		if r.Method == http.MethodPost && r.URL.Path != "/api/v1/token" && !tokens.valid(requestToken(r)) {
			fail(w, 401, "falta el token: Authorization: Bearer <token>")
			return
		}
		mux.ServeHTTP(w, r)
	})

	srv := &http.Server{Addr: *addr, Handler: handler}
	go func() {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
		<-sig
		p.stop()
		srv.Close()
	}()
	log.Printf("panel en %s (%s)", *addr, d.Path)
	if err := srv.ListenAndServe(); err != http.ErrServerClosed {
		log.Fatal(err)
	}
}
