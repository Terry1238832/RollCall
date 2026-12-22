// RollCall copies the photos on an iPhone to a Windows PC and says, for certain,
// whether every one of them arrived.
package main

import (
	"flag"
	"log"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"

	"rollcall/internal/ui"
	"rollcall/internal/win"
)

var version = "dev"

func main() {
	demo := flag.String("demo", "", "use a pretend iPhone: `missing` or complete")
	logFile := flag.String("log", "", "write the log to this `file`")
	flag.Parse()
	base, err := os.UserConfigDir()
	if err != nil {
		base = os.TempDir()
	}
	app := &ui.App{Parent: win.Pictures(), Config: filepath.Join(base, "RollCall")}
	if err := os.MkdirAll(app.Config, 0o700); err != nil {
		win.Alert(err.Error())
		return
	}
	if !win.Only() {
		if url, err := os.ReadFile(filepath.Join(app.Config, "window")); err == nil && strings.HasPrefix(string(url), "http://127.0.0.1:") {
			win.Window(string(url))
		}
		return
	}
	app.LogFile = *logFile
	if f, err := os.Create(app.Log()); err == nil {
		log.SetOutput(f)
		debug.SetCrashOutput(f, debug.CrashOptions{})
	}
	log.Print("RollCall ", version)
	if *demo != "" {
		if err := app.Demo(*demo == "complete"); err != nil {
			win.Alert(err.Error())
			return
		}
	}
	if err := app.Serve(win.Window); err != nil {
		win.Alert(err.Error())
	}
}
