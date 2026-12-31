package ui

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestOnlyTheWindowGetsIn(t *testing.T) {
	a := &App{Parent: t.TempDir(), Config: t.TempDir()}
	t.Setenv(address, "127.0.0.1:1")
	urls, done := make(chan string, 1), make(chan error, 1)
	go func() { done <- a.Serve(func(u string) { urls <- u }) }()
	url := <-urls
	status := func(method, url, host string) int {
		r, _ := http.NewRequest(method, url, nil)
		if host != "" {
			r.Host = host
		}
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	base, key, _ := strings.Cut(url, "?")
	for _, c := range []struct {
		method, url, host string
		want              int
	}{
		{"GET", url, "", 200},
		{"GET", base, "", 403},
		{"GET", base + "?k=wrong", "", 403},
		{"GET", url, "evil.example", 403},
		{"POST", base + "do/copy", "", 403},
		{"GET", base + "album", "", 403},
		{"GET", base + "album?" + key, "", 200},
		{"GET", base + "state", "", 403},
		{"GET", base + "state?" + key, "", 200},
		{"GET", base + "do/copy?" + key, "", 405},
		{"POST", base + "do/nothing?" + key, "", 404},
	} {
		if got := status(c.method, c.url, c.host); got != c.want {
			t.Errorf("%s %s host %q: %d, want %d", c.method, c.url, c.host, got, c.want)
		}
	}
	if _, err := os.Stat(filepath.Join(a.Config, "window")); err != nil {
		t.Error(err)
	}
	res, err := http.Get(base + "events?" + key)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 200)
	res.Body.Read(buf)
	if !strings.Contains(string(buf), `"phase":"driver"`) && !strings.Contains(string(buf), `"phase":"plug"`) {
		t.Errorf("event %s", buf)
	}
	res.Body.Close()
	status("POST", base+"do/bye?"+key, "")
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Error("closing the window did not end the app")
	}
}

func TestSupportLink(t *testing.T) {
	old := support
	defer func() { support = old }()
	for _, link := range support {
		if link != "" && !strings.HasPrefix(link, "https://") {
			t.Errorf("support link %q is not https", link)
		}
	}
	support = map[string]string{"zh": "", "en": ""}
	if got := supportLink("zh"); got != "" {
		t.Errorf("no link set, got %q", got)
	}
	support = map[string]string{"zh": "https://example.com/zh", "en": "javascript:alert(1)"}
	if got := supportLink("en"); got != "https://example.com/zh" {
		t.Errorf("got %q", got)
	}
}

func TestDemoEndToEndTelemetry(t *testing.T) {
	a := &App{Parent: t.TempDir(), Config: t.TempDir()}
	if err := a.Demo(false); err != nil {
		t.Fatal(err)
	}
	urls, done := make(chan string, 1), make(chan error, 1)
	go func() { done <- a.Serve(func(u string) { urls <- u }) }()
	url := <-urls
	base, key, _ := strings.Cut(url, "?")
	defer func() {
		req, _ := http.NewRequest("POST", base+"do/bye?"+key, nil)
		http.DefaultClient.Do(req)
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("app did not stop")
		}
	}()

	// Verify HTML serves updated telemetry & precautions elements.
	res, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(res.Body)
	res.Body.Close()
	for _, id := range []string{`id="meter"`, `id="spark"`, `id="scan"`, `id="tipbox"`, `id="motion"`, `id="m-slots"`, `id="ms0"`, `id="ms1"`, `etaHours:`, `peakRate:`} {
		if !strings.Contains(string(page), id) {
			t.Fatalf("page missing %s", id)
		}
	}

	// Verify SSE sets anti-buffering header.
	sse, err := http.Get(base + "events?" + key)
	if err != nil {
		t.Fatal(err)
	}
	if sse.Header.Get("X-Accel-Buffering") != "no" {
		t.Errorf("X-Accel-Buffering = %q", sse.Header.Get("X-Accel-Buffering"))
	}
	sse.Body.Close()

	getState := func() map[string]any {
		r, err := http.Get(base + "state?" + key)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		var out map[string]any
		if err := json.NewDecoder(r.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	// Wait for demo scan to reach ready.
	for i := 0; i < 200; i++ {
		if getState()["phase"] == "ready" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if st := getState(); st["phase"] != "ready" {
		t.Fatalf("expected ready, got %v", st["phase"])
	}

	// Start export and confirm live speed & byte telemetry appear during copy.
	req, _ := http.NewRequest("POST", base+"do/copy?"+key, strings.NewReader("zh"))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	sawSpeed := false
	for i := 0; i < 400; i++ {
		st := getState()
		if sp, _ := st["speed"].(float64); sp > 0 {
			sawSpeed = true
		}
		if st["phase"] == "done" {
			if int(st["arrived"].(float64)) != 1279 {
				t.Fatalf("arrived = %v, want 1279", st["arrived"])
			}
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !sawSpeed {
		t.Error("never observed live transfer speed > 0 during demo copy")
	}
}
