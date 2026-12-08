package main

// Persistent settings shared by everyone who uses the panel (not per browser).
// Today only one: whether the Deck's own screen shows incoming messages
// (fondo-vivo reads it from /api/v1/estado before drawing its banner).

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sync"
)

type ajustesT struct {
	Pantalla bool `json:"pantalla"`
}

type ajustesStore struct {
	mu   sync.Mutex
	path string
	a    ajustesT
}

var ajustes = &ajustesStore{a: ajustesT{Pantalla: true}}

func (s *ajustesStore) load() {
	if b, err := os.ReadFile(s.path); err == nil {
		json.Unmarshal(b, &s.a)
	}
}

func (s *ajustesStore) get() ajustesT { s.mu.Lock(); defer s.mu.Unlock(); return s.a }

func (s *ajustesStore) set(fn func(*ajustesT)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(&s.a)
	b, _ := json.MarshalIndent(s.a, "", "  ")
	os.MkdirAll(filepath.Dir(s.path), 0o700)
	return os.WriteFile(s.path, b, 0o600)
}

func registerAjustes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/pantalla", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"mostrar": ajustes.get().Pantalla})
	})
	mux.HandleFunc("POST /api/v1/pantalla", func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			Mostrar *bool `json:"mostrar"`
		}
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil || q.Mostrar == nil {
			fail(w, 400, `manda {"mostrar": true|false}`)
			return
		}
		if err := ajustes.set(func(a *ajustesT) { a.Pantalla = *q.Mostrar }); err != nil {
			fail(w, 500, err.Error())
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "mostrar": *q.Mostrar})
	})
}
