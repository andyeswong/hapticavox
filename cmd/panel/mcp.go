package main

// MCP server (streamable HTTP transport, JSON responses only) so any agent of
// the fleet can talk to Andres through the Deck's trackpads.
//
//	claude mcp add --transport http --scope user deck http://100.114.119.32:8484/mcp \
//	  --header "Authorization: Bearer hx_..."
//
// Agent messages queue behind each other (they never cut one another); the
// page still cuts whatever is playing, as before.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"deckhaptics/haptic"
	"deckhaptics/midi"
	"deckhaptics/player"
)

const mcpInstructions = `Este servidor es el Steam Deck "vigia" de la casa de Andres: hace sonar sus dos trackpads hapticos (no tiene bocina; suena el vidrio).
Usalo para DECIRLE algo a Andres en voz alta cuando importa que se entere aunque no este viendo la pantalla: termino una tarea larga, algo fallo, necesitas su decision.
- decir: una frase corta en español (idealmente menos de 15 palabras; suena robotica y se entiende mejor si es breve). Pon tu nombre de agente en "de".
- aviso: un sonido sin palabras (exito, error, atencion, pregunta) cuando basta con llamar su atencion.
No lo uses para charlar ni para cada paso: es una notificacion fisica en su casa. Los mensajes de varios agentes hacen cola.`

type rpcReq struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcErr struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type tool struct {
	Name        string         `json:"name"`
	Title       string         `json:"title,omitempty"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

func obj(props map[string]any, required ...string) map[string]any {
	m := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		m["required"] = required
	}
	return m
}

var deProp = map[string]any{"type": "string", "description": "Tu nombre de agente (p. ej. SHALLAN, MAIA). Sale en el monitor del Deck."}

var mcpTools = []tool{
	{Name: "decir", Title: "Decir en voz alta por el Steam Deck",
		Description: "Le dice una frase a Andres en voz alta con los trackpads del Steam Deck (voz robotica, max 400 caracteres; mejor < 15 palabras). Espera a que termine de sonar (y a los mensajes de otros agentes que esten antes en la cola).",
		InputSchema: obj(map[string]any{
			"texto": map[string]any{"type": "string", "description": "La frase, en español salvo que se indique otra voz."},
			"de":    deProp,
			"voz":   map[string]any{"type": "string", "description": "Voz de espeak-ng: es-419 (defecto), es, en-us."},
			"vel":   map[string]any{"type": "integer", "description": "Palabras por minuto, 80-220 (defecto 130)."},
		}, "texto", "de")},
	{Name: "aviso", Title: "Sonido de aviso",
		Description: "Un sonido corto sin palabras para llamar la atencion de Andres: exito (arpegio que sube), error (baja y termina en un golpe grave), atencion (tres toques), pregunta (dos notas que suben).",
		InputSchema: obj(map[string]any{
			"tipo": map[string]any{"type": "string", "enum": []string{"exito", "error", "atencion", "pregunta"}},
			"de":   deProp,
		}, "tipo", "de")},
	{Name: "tocar_cancion", Title: "Tocar una cancion MIDI",
		Description: "Toca una cancion de la lista del Deck (ver listar_canciones). No espera a que termine; corta lo que este sonando.",
		InputSchema: obj(map[string]any{"nombre": map[string]any{"type": "string"}, "de": deProp}, "nombre")},
	{Name: "listar_canciones", Title: "Listar canciones", Description: "Las canciones MIDI guardadas en el Deck, con su duracion.",
		InputSchema: obj(map[string]any{})},
	{Name: "latido", Title: "Latido", Description: "Un latido (lub-dub) en los dos trackpads durante unos segundos.",
		InputSchema: obj(map[string]any{
			"bpm": map[string]any{"type": "integer", "description": "30-200, defecto 70"},
			"seg": map[string]any{"type": "number", "description": "Duracion en segundos, 1-60, defecto 5"},
			"de":  deProp,
		})},
	{Name: "estado", Title: "Que suena ahora", Description: "Que esta sonando en el Deck en este momento y quien lo mando.",
		InputSchema: obj(map[string]any{})},
	{Name: "detener", Title: "Detener", Description: "Corta lo que este sonando en el Deck.",
		InputSchema: obj(map[string]any{})},
}

// agents queue behind each other
var mcpQueue sync.Mutex

func agentName(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "agente"
	}
	if len([]rune(s)) > 24 {
		s = string([]rune(s)[:24])
	}
	return s
}

// cue plays a short sequence of {hz, ms} steps on both pads (hz 0 = rest).
func playCue(p *runner, name string, steps [][2]float64, origen string) <-chan struct{} {
	return p.run(func(ctx context.Context, d *haptic.Device) {
		st.set(func(e *estado) { *e = estado{Tipo: "aviso", Titulo: name, Origen: origen, Izq: "--", Der: "--"} })
		for _, s := range steps {
			if s[0] > 0 {
				d.Tone(haptic.Left, s[0], 0, haptic.Hold)
				d.Tone(haptic.Right, s[0], 0, haptic.Hold)
				l := hzLabel(s[0])
				st.set(func(e *estado) { e.Izq, e.Der = l, l })
			} else {
				d.StopAll()
				st.set(func(e *estado) { e.Izq, e.Der = "--", "--" })
			}
			if !sleep(ctx, time.Duration(s[1])*time.Millisecond) {
				return
			}
		}
	})
}

var cues = map[string][][2]float64{
	// all in the loud band (850-1350 Hz) except the final thump of "error" (G3, shakes the chassis)
	"exito":    {{784, 90}, {988, 90}, {1175, 90}, {1568, 260}},
	"error":    {{1175, 140}, {0, 40}, {880, 160}, {0, 40}, {196, 380}},
	"atencion": {{1319, 120}, {0, 90}, {1319, 120}, {0, 90}, {1319, 200}},
	"pregunta": {{988, 150}, {0, 50}, {1319, 260}},
}

func registerMCP(mux *http.ServeMux, p *runner) {
	mux.HandleFunc("GET /mcp", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Allow", "POST")
		http.Error(w, "este servidor MCP no usa SSE: solo POST", http.StatusMethodNotAllowed)
	})
	mux.HandleFunc("DELETE /mcp", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })

	mux.HandleFunc("POST /mcp", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		// a single message or a batch
		var reqs []rpcReq
		batch := len(body) > 0 && strings.TrimSpace(string(body))[0] == '['
		if batch {
			err = json.Unmarshal(body, &reqs)
		} else {
			var one rpcReq
			err = json.Unmarshal(body, &one)
			reqs = []rpcReq{one}
		}
		if err != nil {
			writeJSON(w, 200, map[string]any{"jsonrpc": "2.0", "id": nil, "error": rpcErr{-32700, "parse error"}})
			return
		}
		var out []map[string]any
		for _, q := range reqs {
			if len(q.ID) == 0 { // notification
				continue
			}
			res, e := mcpHandle(r, p, q)
			m := map[string]any{"jsonrpc": "2.0", "id": q.ID}
			if e != nil {
				m["error"] = e
			} else {
				m["result"] = res
			}
			out = append(out, m)
		}
		if len(out) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		if batch {
			writeJSON(w, 200, out)
		} else {
			writeJSON(w, 200, out[0])
		}
	})
}

func textResult(isErr bool, format string, a ...any) map[string]any {
	return map[string]any{"content": []map[string]any{{"type": "text", "text": fmt.Sprintf(format, a...)}}, "isError": isErr}
}

func mcpHandle(r *http.Request, p *runner, q rpcReq) (any, *rpcErr) {
	switch q.Method {
	case "initialize":
		var ip struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		json.Unmarshal(q.Params, &ip)
		ver := ip.ProtocolVersion
		if ver == "" {
			ver = "2025-06-18"
		}
		return map[string]any{
			"protocolVersion": ver,
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo":      map[string]any{"name": "deck-hapticos", "title": "Steam Deck vigia (hapticos)", "version": "1.0.0"},
			"instructions":    mcpInstructions,
		}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		return map[string]any{"tools": mcpTools}, nil
	case "tools/call":
		var c struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(q.Params, &c); err != nil {
			return nil, &rpcErr{-32602, "params invalidos"}
		}
		return mcpCall(r, p, c.Name, c.Arguments), nil
	}
	return nil, &rpcErr{-32601, "metodo no soportado: " + q.Method}
}

func waitDone(ctx context.Context, done <-chan struct{}, max time.Duration) bool {
	select {
	case <-done:
		return true
	case <-ctx.Done():
	case <-time.After(max):
	}
	return false
}

func mcpCall(r *http.Request, p *runner, name string, raw json.RawMessage) map[string]any {
	var a struct {
		Texto  string  `json:"texto"`
		De     string  `json:"de"`
		Voz    string  `json:"voz"`
		Vel    int     `json:"vel"`
		Tipo   string  `json:"tipo"`
		Nombre string  `json:"nombre"`
		Bpm    int     `json:"bpm"`
		Seg    float64 `json:"seg"`
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &a); err != nil {
			return textResult(true, "argumentos invalidos: %v", err)
		}
	}
	who := agentName(a.De)
	origen := who + " (mcp)"
	ctx := r.Context()

	switch name {
	case "decir":
		if a.Vel == 0 {
			a.Vel = 130
		}
		t0 := time.Now()
		mcpQueue.Lock()
		defer mcpQueue.Unlock()
		done, dur, err := playVoz(ctx, p, vozReq{Texto: a.Texto, Voz: a.Voz, Vel: a.Vel}, origen)
		if err != nil {
			return textResult(true, "no se pudo decir: %v", err)
		}
		if !waitDone(ctx, done, time.Duration(dur*float64(time.Second))+10*time.Second) {
			return textResult(false, "Se empezo a decir (%.1f s) pero no confirme el final.", dur)
		}
		return textResult(false, "Dicho en el Steam Deck: %q (%.1f s de voz, %.1f s en total contando la cola).", strings.TrimSpace(a.Texto), dur, time.Since(t0).Seconds())

	case "aviso":
		steps, ok := cues[a.Tipo]
		if !ok {
			return textResult(true, "tipo de aviso desconocido %q: usa exito, error, atencion o pregunta", a.Tipo)
		}
		mcpQueue.Lock()
		defer mcpQueue.Unlock()
		waitDone(ctx, playCue(p, a.Tipo, steps, origen), 10*time.Second)
		return textResult(false, "Aviso %q sonado en el Steam Deck.", a.Tipo)

	case "tocar_cancion":
		n := cleanName(a.Nombre)
		s, err := midi.Load(filepath.Join(midiDir, n+".mid"))
		if err != nil {
			return textResult(true, "no existe la cancion %q (usa listar_canciones)", a.Nombre)
		}
		_, plan := playMidi(p, n, s, player.Options{}, origen)
		return textResult(false, "Tocando %q (%.0f s).", n, plan.Len.Seconds())

	case "listar_canciones":
		files, _ := filepath.Glob(filepath.Join(midiDir, "*.mid"))
		sort.Strings(files)
		var b strings.Builder
		for _, f := range files {
			if s, err := midi.Load(f); err == nil {
				fmt.Fprintf(&b, "- %s (%d:%02d)\n", strings.TrimSuffix(filepath.Base(f), ".mid"), int(s.Len.Seconds())/60, int(s.Len.Seconds())%60)
			}
		}
		if b.Len() == 0 {
			return textResult(false, "No hay canciones.")
		}
		return textResult(false, "%s", b.String())

	case "latido":
		if a.Seg <= 0 || a.Seg > 60 {
			a.Seg = 5
		}
		playLatido(p, latidoReq{Bpm: a.Bpm, Seg: a.Seg}, origen)
		return textResult(false, "Latiendo %.0f s.", a.Seg)

	case "estado":
		e := st.get()
		if e.Tipo == "" {
			return textResult(false, "En silencio.")
		}
		return textResult(false, "Suena: %s %q, de %s, %.0f/%.0f s.", e.Tipo, e.Titulo, e.Origen, math.Round(e.Pos), math.Round(e.Len))

	case "detener":
		p.stop()
		return textResult(false, "Detenido.")
	}
	return textResult(true, "herramienta desconocida: %s", name)
}
