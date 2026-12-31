// Package ui serves the app's window. Only this computer can reach it, and only
// with the random key that is in the window's address.
package ui

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"rollcall/internal/engine"
	"rollcall/internal/mock"
	"rollcall/internal/win"
)

//go:embed web/index.html
var web embed.FS

type App struct {
	Parent string // where photos go unless the user picks another folder
	Config string // folder for settings and the log

	LogFile string // where the log goes instead, if set

	mu      sync.Mutex
	engine  *engine.Engine
	cancel  context.CancelFunc
	demo    *mock.Phone
	demoDir string
	key     string
	host    string
	windows int
	seen    time.Time // last time a window was connected
	bye     bool      // the last window said it was closing
	opened  bool
}

func (a *App) Log() string {
	if a.LogFile != "" {
		return a.LogFile
	}
	return filepath.Join(a.Config, "log.txt")
}

func (a *App) folders() map[string]string {
	all := map[string]string{}
	if data, err := os.ReadFile(filepath.Join(a.Config, "folders.json")); err == nil {
		json.Unmarshal(data, &all)
	}
	return all
}

func (a *App) remember(udid, folder string) {
	all := a.folders()
	all[udid] = folder
	if data, err := json.MarshalIndent(all, "", "  "); err == nil {
		os.WriteFile(filepath.Join(a.Config, "folders.json"), data, 0o600)
	}
}

// look starts over: find the phone and count. fresh does not rely on an earlier count.
func (a *App) look(fresh bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.cancel != nil {
		a.cancel()
	}
	parent := a.Parent
	if a.demo != nil {
		parent = a.demoDir
	}
	e := engine.New(parent)
	e.NoCache = fresh
	if a.demo == nil {
		e.Cache = a.Config
		e.Recall = func(udid string) string { return a.folders()[udid] }
		e.Remember = a.remember
	}
	ctx, cancel := context.WithCancel(context.Background())
	a.engine, a.cancel = e, cancel
	go e.Run(ctx)
}

const address = "USBMUXD_SOCKET_ADDRESS"

// Demo swaps the cable for a pretend iPhone and a temporary folder.
func (a *App) Demo(complete bool) error {
	p, err := demoPhone(complete)
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "RollCall demo")
	if err != nil {
		return err
	}
	a.mu.Lock()
	a.demo, a.demoDir = p, dir
	a.mu.Unlock()
	os.Setenv(address, p.Address())
	a.look(false)
	return nil
}

func (a *App) endDemo() {
	a.mu.Lock()
	p, dir, e := a.demo, a.demoDir, a.engine
	a.demo, a.demoDir = nil, ""
	a.mu.Unlock()
	if p == nil {
		return
	}
	stop(e)
	os.Unsetenv(address)
	p.Close()
	os.RemoveAll(dir)
}

func stop(e *engine.Engine) {
	e.Stop()
	for i := 0; i < 100 && e.Busy(); i++ {
		time.Sleep(50 * time.Millisecond)
	}
}

func (a *App) current() (*engine.Engine, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.engine, a.demo != nil
}

func (a *App) allowed(r *http.Request) bool {
	return r.Host == a.host && subtle.ConstantTimeCompare([]byte(r.URL.Query().Get("k")), []byte(a.key)) == 1
}

// Serve shows the window and returns when the user is done with it.
func (a *App) Serve(show func(url string)) error {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	secret := make([]byte, 16)
	rand.Read(secret)
	a.key, a.host, a.seen = hex.EncodeToString(secret), l.Addr().String(), time.Now()
	if e, _ := a.current(); e == nil {
		a.look(false)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		page, _ := web.ReadFile("web/index.html")
		h := w.Header()
		h.Set("Content-Type", "text/html; charset=utf-8")
		h.Set("Cache-Control", "no-store")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src data:; connect-src 'self'; frame-ancestors 'none'")
		w.Write(page)
	})
	mux.HandleFunc("GET /events", a.events)
	mux.HandleFunc("GET /state", a.state)
	mux.HandleFunc("GET /album", func(w http.ResponseWriter, r *http.Request) {
		e, _ := a.current()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		json.NewEncoder(w).Encode(e.Album(time.Now()))
	})
	mux.HandleFunc("POST /do/{what}", a.do)
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !a.allowed(r) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		mux.ServeHTTP(w, r)
	})}
	go server.Serve(l)
	url := fmt.Sprintf("http://%s/?k=%s", a.host, a.key)
	os.WriteFile(filepath.Join(a.Config, "window"), []byte(url), 0o600)
	if a.LogFile != "" { // a test run: whoever reads the log may open the window too
		log.Print("window: ", url)
	}
	show(url)
	for !a.finished() {
		time.Sleep(500 * time.Millisecond)
	}
	os.Remove(filepath.Join(a.Config, "window"))
	e, _ := a.current()
	stop(e)
	a.endDemo()
	return nil
}

// finished: a closed window ends the app. A window that only went quiet (the
// browser puts idle windows to sleep) does not, and never interrupts a copy.
func (a *App) finished() bool {
	e, _ := a.current()
	busy := e.Busy()
	a.mu.Lock()
	defer a.mu.Unlock()
	quiet := time.Since(a.seen)
	switch {
	case a.windows > 0:
		return false
	case a.bye:
		return quiet > 3*time.Second
	case !a.opened:
		return quiet > 3*time.Minute
	}
	return !busy && quiet > 30*time.Minute
}

func (a *App) snapshot() ([]byte, error) {
	e, demo := a.current()
	return json.Marshal(struct {
		engine.State
		Demo    bool `json:"demo"`
		Support bool `json:"support"`
	}{e.State(), demo, supportLink("") != ""})
}

func (a *App) state(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	a.opened, a.bye = true, false
	a.seen = time.Now()
	a.mu.Unlock()
	data, err := a.snapshot()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Write(data)
}

func (a *App) events(w http.ResponseWriter, r *http.Request) {
	flush, ok := w.(http.Flusher)
	if !ok {
		return
	}
	a.mu.Lock()
	a.windows++
	a.opened, a.bye = true, false
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		a.windows--
		a.seen = time.Now()
		a.mu.Unlock()
	}()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.Header().Set("Connection", "keep-alive")
	last, sent := "", time.Time{}
	for {
		data, err := a.snapshot()
		if err == nil && (string(data) != last || time.Since(sent) > time.Second) {
			if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
				return
			}
			flush.Flush()
			last, sent = string(data), time.Now()
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func (a *App) do(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1000))
	text := string(body) // the window's language, or the folder dialog's title
	e, demo := a.current()
	switch r.PathValue("what") {
	case "copy":
		go e.Copy(text)
	case "check":
		go e.Check(text)
	case "stop":
		e.Stop()
	case "choose":
		if !demo {
			e.Choose(win.ChooseFolder(text, e.Folder()))
		}
	case "look":
		if !e.Busy() {
			a.look(true)
		}
	case "folder":
		win.Open(e.Folder())
	case "report":
		if f := e.ReportFile(); f != "" {
			win.Open(f)
		}
	case "log":
		win.Open(a.Log())
	case "store":
		win.OpenStore()
	case "support":
		if link := supportLink(text); link != "" {
			win.Open(link)
		}
	case "demo":
		if !demo && !e.Busy() {
			if err := a.Demo(false); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		}
	case "leave":
		if demo {
			a.endDemo()
			a.look(false)
		}
	case "bye":
		a.mu.Lock()
		a.bye = true
		a.mu.Unlock()
	default:
		http.NotFound(w, r)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
