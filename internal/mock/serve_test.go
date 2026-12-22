package mock

import (
	"fmt"
	"os"
	"testing"
	"time"
)

// Run with MOCK_SERVE=1 to check the pretend phone against another client.
func TestServe(t *testing.T) {
	if os.Getenv("MOCK_SERVE") == "" {
		t.Skip()
	}
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	p.Add("DCIM/100APPLE/IMG_0001.HEIC", File{Size: 3_000_000})
	p.TrustAfter = 2
	os.WriteFile("/tmp/mk/addr", []byte(p.Address()), 0o644)
	fmt.Println(p.Address())
	time.Sleep(40 * time.Second)
}
