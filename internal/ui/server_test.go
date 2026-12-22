package ui

import (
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
